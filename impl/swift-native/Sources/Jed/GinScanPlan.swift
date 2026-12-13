/// One frozen GIN predicate shape. Query extraction is separate from gathering,
/// so a full-scan fallback is known before any posting list is read.
internal struct GinPredicate {
    let column: Int
    let opclass: GinOpclass
    let operand: ResolvedExpression
    let strategy: GinStrategy?
    let pathMatch: Bool?
    let isArrayEquality: Bool

    static func match(_ expression: ResolvedExpression, columns: [Int], types: [TypeDescriptor],
                      allowOuter: Bool = false, subqueryOperands: Bool = false) -> GinPredicate? {
        func column(_ expression: ResolvedExpression) -> Int? {
            if case .column(let ordinal) = expression.node, columns.contains(ordinal), types.indices.contains(ordinal) { return ordinal }
            return nil
        }
        func source(_ expression: ResolvedExpression) -> Bool {
            // A join probe's operand is an expression over earlier siblings that
            // reads at least one of them (gin.md §6.1); otherwise an operand may
            // read an enclosing query's columns, fixed per execution (§6).
            if allowOuter {
                var reads = false
                StoredExpressionDependencies.walk([expression]) { if case .outerColumn = $0.node { reads = true } }
                return reads && FunctionResolver.isConstant(expression, subqueries: false, outer: true)
            }
            return FunctionResolver.isConstant(expression, subqueries: subqueryOperands, outer: true)
        }
        func result(_ key: ResolvedExpression, _ value: ResolvedExpression, operation: String, member: Bool = false, hostCall: Bool = false) -> GinPredicate? {
            guard let ordinal = column(key), source(value), let opclass = try? GinOpclass(type: types[ordinal]) else { return nil }
            let strategy: GinStrategy?, path: Bool?
            if let host = opclass.host {
                guard hostCall, host.operators.contains(where: { $0.symbol == operation && $0.right == value.type?.type.name }) else { return nil }
                path = nil; strategy = .host(operation)
            } else if hostCall { return nil }
            else if opclass.isJSON {
                switch operation {
                case "@>": strategy = .jsonContains; path = nil
                case "?": strategy = .jsonHasKey; path = nil
                case "?|": strategy = .jsonHasAnyKey; path = nil
                case "?&": strategy = .jsonHasAllKeys; path = nil
                case "@?": strategy = nil; path = false
                case "@@": strategy = nil; path = true
                default: return nil
                }
            } else {
                path = nil
                if member { strategy = .member }
                else {
                    switch operation {
                    case "@>": strategy = .contains
                    case "<@": strategy = .contained
                    case "&&": strategy = .overlaps
                    case "=": strategy = .equal
                    default: return nil
                    }
                }
            }
            return GinPredicate(column: ordinal, opclass: opclass, operand: value, strategy: strategy,
                pathMatch: path, isArrayEquality: strategy == .equal)
        }
        switch expression.node {
        case .quantified("=", false, let value, let key, _): return result(key, value, operation: "=", member: true)
        case .binary("=", let a, let b, _): return result(a, b, operation: "=") ?? result(b, a, operation: "=")
        case .call(let call) where call.hostOperator && call.arguments.count == 2:
            // Test the invoked operator before commuting it (host-types.md §7.4).
            guard call.nullBehavior == "propagates",
                  FunctionResolver.text(call.metadata.metadata, "volatility") != "volatile" else { return nil }
            let a = call.arguments[0], b = call.arguments[1]
            if let bound = result(a, b, operation: call.name, hostCall: true) { return bound }
            guard let symbol = GistScanPlan.commutator(call) else { return nil }
            return result(b, a, operation: symbol, hostCall: true)
        case .call(let call) where call.hostID == nil && call.arguments.count == 2:
            let a = call.arguments[0], b = call.arguments[1]
            if call.name == "<@", a.type?.type == .scalar(.jsonb) { return result(b, a, operation: "@>") }
            if call.name == "&&" { return result(a, b, operation: call.name) ?? result(b, a, operation: call.name) }
            if call.name == "@>" { return result(a, b, operation: "@>") ?? result(b, a, operation: "<@") }
            if call.name == "<@" { return result(a, b, operation: "<@") ?? result(b, a, operation: "@>") }
            return result(a, b, operation: call.name)
        default: return nil
        }
    }
    private func extracted(_ value: SQLValue) throws -> GinQuery {
        if value.isNull { return .empty }
        if let pathMatch {
            guard case .jsonpath(let path) = value else { throw JedError("42804", "GIN path operand is not jsonpath") }
            guard let tree = try GinJSONPath.extract(JSONPathProgram.compile(path), match: pathMatch) else { return .fullScan }
            return .gather(tree)
        }
        guard let strategy else { throw JedError("XX000", "GIN predicate has no strategy") }
        return try opclass.query(value, strategy: strategy)
    }
    func knownQuery(parameters: [SQLValue]?, planningProbe: PlanningProbe? = nil) throws -> GinQuery? {
        func literal(_ expression: ResolvedExpression) -> SQLValue? {
            switch expression.node {
            case .constant(let value): return value
            case .parameter(let ordinal):
                return PlanningProbe.parameter(ordinal, parameters: parameters, probe: planningProbe)
            default: return nil
            }
        }
        if case .array(let children, false) = operand.node {
            var elements: [SQLValue] = []
            for child in children {
                guard let value = literal(child) else { return nil }
                elements.append(value)
            }
            return try extracted(.array(SQLArray(elements: elements)))
        }
        guard let value = literal(operand) else { return nil }
        return try extracted(value)
    }
    func query(_ context: ExpressionContext) throws -> GinQuery {
        let meter = CostMeter(resources: context.meter.resources, cancellation: context.meter.cancellation)
        var unmetered = ExpressionContext(meter: meter, timezone: context.scalar.timezone,
            parameters: context.parameters, column: context.column)
        unmetered.outerRows = context.outerRows
        unmetered.functions = context.functions
        unmetered.collatedKey = context.collatedKey
        // A subquery in the operand first runs here, charged to the statement.
        try context.subqueries.foldReached([operand], context: context)
        unmetered.subqueries = context.subqueries
        return try extracted(unmetered.evaluate(operand))
    }
}

internal struct GinScanPlan {
    /// One arm of a multi-arm bound resolved to its own (index, key column)
    /// (gin.md §6.3 "Across indexes and columns").
    struct Part {
        let index: CatalogIndex
        let store: TableStore
        let column: Int
        let keyOrdinal: Int
        let arm: GinPredicate
    }
    let index: CatalogIndex
    let store: TableStore
    let column: Int
    let keyOrdinal: Int
    let arms: [GinPredicate]
    /// Non-nil for a multi-arm bound across indexes or key columns, or for a
    /// combined multi-column AND bound when `combined` (gin.md §4.4/§6.3).
    var parts: [Part]? = nil
    var combined = false
    var columns: [Int] { Self.keyColumns(index) }
    static func keyColumns(_ index: CatalogIndex) -> [Int] {
        index.keys.compactMap { if case .column(let ordinal) = $0 { return ordinal }; return nil }
    }
    /// The distinct index names in first-arm order (the EXPLAIN name).
    var indexNames: [SQLText] {
        guard let parts else { return [index.name] }
        var names: [SQLText] = []
        for part in parts where !names.contains(part.index.name) { names.append(part.index.name) }
        return names
    }

    init(index: CatalogIndex, store: TableStore, column: Int, keyOrdinal: Int, arms: [GinPredicate]) {
        self.index = index; self.store = store; self.column = column; self.keyOrdinal = keyOrdinal; self.arms = arms
    }
    init(parts: [Part]) {
        self.init(index: parts[0].index, store: parts[0].store, column: parts[0].column,
                  keyOrdinal: parts[0].keyOrdinal, arms: parts.map(\.arm))
        self.parts = parts
    }

    /// The multi-arm bound: the first OR conjunct whose every disjunct resolves
    /// to the first (index, key column) accepting it, indexes in name order.
    static func resolveAcross(indexes: [(CatalogIndex, TableStore)], predicate: ResolvedExpression?,
                              types: [TypeDescriptor], subqueryOperands: Bool = false) -> GinScanPlan? {
        guard let predicate else { return nil }
        let usable = indexes.filter { $0.0.kind == 1 && keyColumns($0.0).count == $0.0.keys.count }
        for conjunct in QueryEstimate.conjuncts(predicate) {
            guard conjunct.disjunctionParts != nil else { continue }
            var pending = [conjunct], disjuncts: [ResolvedExpression] = []
            while let item = pending.popLast() {
                if let parts = item.disjunctionParts { pending.append(contentsOf: parts.reversed()) }
                else { disjuncts.append(item) }
            }
            var parts: [Part] = []
            disjunct: for disjunct in disjuncts {
                for (index, store) in usable {
                    let columns = keyColumns(index)
                    for ordinal in columns.indices {
                        if let arm = QueryEstimate.conjuncts(disjunct).lazy.compactMap({
                            GinPredicate.match($0, columns: [columns[ordinal]], types: types, subqueryOperands: subqueryOperands)
                        }).first {
                            parts.append(Part(index: index, store: store, column: columns[ordinal], keyOrdinal: ordinal, arm: arm))
                            continue disjunct
                        }
                    }
                }
                parts = []; break
            }
            if !parts.isEmpty { return GinScanPlan(parts: parts) }
        }
        return nil
    }

    static func resolve(index: CatalogIndex, store: TableStore, predicate: ResolvedExpression?,
                        types: [TypeDescriptor], allowOuter: Bool = false, subqueryOperands: Bool = false) -> GinScanPlan? {
        guard index.kind == 1, let predicate else { return nil }
        let columns = index.keys.compactMap { if case .column(let ordinal) = $0 { return ordinal }; return nil }
        guard columns.count == index.keys.count else { return nil }
        let conjuncts = QueryEstimate.conjuncts(predicate)
        // Every key column's first accelerable conjunct, in key order: one is the
        // ordinary bound, two or more one combined gather (gin.md §4.4). A sibling
        // probe tries each key column alone.
        var matched: [Part] = []
        for ordinal in columns.indices {
            for conjunct in conjuncts {
                if let arm = GinPredicate.match(conjunct, columns: [columns[ordinal]], types: types, allowOuter: allowOuter, subqueryOperands: subqueryOperands) {
                    if allowOuter { return GinScanPlan(index: index, store: store, column: columns[ordinal], keyOrdinal: ordinal, arms: [arm]) }
                    matched.append(Part(index: index, store: store, column: columns[ordinal], keyOrdinal: ordinal, arm: arm))
                    break
                }
            }
        }
        if matched.count == 1 {
            return GinScanPlan(index: index, store: store, column: matched[0].column, keyOrdinal: matched[0].keyOrdinal, arms: [matched[0].arm])
        }
        if matched.count > 1 {
            var plan = GinScanPlan(parts: matched); plan.combined = true
            return plan
        }
        guard !allowOuter else { return nil } // sibling disjunctions are outside the frozen INL grammar
        for ordinal in columns.indices {
            for conjunct in conjuncts {
                guard conjunct.disjunctionParts != nil else { continue }
                var pending = [conjunct], disjuncts: [ResolvedExpression] = []
                while let item = pending.popLast() {
                    if let parts = item.disjunctionParts { pending.append(contentsOf: parts.reversed()) }
                    else { disjuncts.append(item) }
                }
                var arms: [GinPredicate] = []
                for disjunct in disjuncts {
                    let matched = QueryEstimate.conjuncts(disjunct).compactMap {
                        GinPredicate.match($0, columns: [columns[ordinal]], types: types, subqueryOperands: subqueryOperands)
                    }.first
                    guard let matched else { arms = []; break }
                    arms.append(matched)
                }
                if !arms.isEmpty { return GinScanPlan(index: index, store: store, column: columns[ordinal], keyOrdinal: ordinal, arms: arms) }
            }
        }
        return nil
    }
    /// Each arm's query tagged under its own index's column tag, with its index.
    func gatherArms(_ context: ExpressionContext) throws -> [(GinQuery, GinIndex)] {
        guard let parts else {
            let index = try GinIndex(tree: store.tree)
            return try queries(context).map { ($0, index) }
        }
        if combined {
            // Each column's terms in key order: a provably-empty column empties the
            // bound, a full-scan column bounds nothing; the rest join under one AND.
            var trees: [GinQueryTree] = [], empty = false
            for part in parts {
                switch try part.arm.query(context) {
                case .empty: empty = true
                case .fullScan: continue
                case .gather(let tree): trees.append(try tree.tagged(column: part.keyOrdinal, columnCount: part.index.keys.count))
                }
            }
            let index = try GinIndex(tree: store.tree)
            if empty { return [(.empty, index)] }
            guard !trees.isEmpty else { return [(.fullScan, index)] }
            guard let tree = GinQueryTree.all(trees).normalized() else { return [(.empty, index)] }
            return [(.gather(tree), index)]
        }
        var result: [(GinQuery, GinIndex)] = []
        for part in parts {
            let query = try part.arm.query(context), index = try GinIndex(tree: part.store.tree)
            if case .gather(let tree) = query {
                result.append((.gather(try tree.tagged(column: part.keyOrdinal, columnCount: part.index.keys.count)), index))
            } else { result.append((query, index)) }
        }
        return result
    }
    func queries(_ context: ExpressionContext) throws -> [GinQuery] {
        try arms.map { arm in
            let query = try arm.query(context)
            if case .gather(let tree) = query { return .gather(try tree.tagged(column: keyOrdinal, columnCount: index.keys.count)) }
            return query
        }
    }

    func estimate(parameters: [SQLValue]?, table: CatalogTable, snapshot: DomainSnapshot, planningProbe: PlanningProbe? = nil) throws -> PlanEstimate {
        if let parts, combined { return try Self.estimateCombined(parts, parameters: parameters, table: table, snapshot: snapshot, planningProbe: planningProbe) }
        if let parts { return try Self.estimateAcross(parts, parameters: parameters, table: table, snapshot: snapshot, planningProbe: planningProbe) }
        let nodes = Int64(store.tree.nodeCount), height = Int64(store.tree.height)
        let tableHeight = Int64(snapshot.tables[table.name]?.tree.height ?? 0)
        var known: [GinQuery] = []
        if snapshot.catalog.statistics.contains(where: { $0.table == table.name && $0.column == column && $0.termEligible && $0.analyzed > 0 }) {
            for arm in arms {
                guard let query = try arm.knownQuery(parameters: parameters, planningProbe: planningProbe) else { known = []; break }
                known.append(query)
            }
        }
        let statistics = known.isEmpty ? nil : GinEstimate.disjunction(known, column: column, table: table, snapshot: snapshot)
        func structural(_ population: Int64) -> Int64 {
            min(population, QueryEstimate.multiply(QueryEstimate.fraction("matching", rows: population), Int64(arms.count)))
        }
        let rows = statistics?.rows ?? structural(table.rowCount)
        let entries = statistics?.entries ?? rows
        let pages: Int64
        if let statistics {
            pages = statistics.pages(indexNodes: nodes, indexHeight: height,
                totalEntries: GinEstimate.totalEntries(columns: columns, table: table, snapshot: snapshot))
        } else { pages = rows == 0 ? 0 : min(nodes, max(height, structural(nodes))) }
        let gather = saturatingAdd(pages, entries)
        let work = CandidateEstimate(kind: .gin, scanRows: rows, outputRows: rows,
            accessPages: pages, tableHeight: tableHeight, accessWork: entries)
        return PlanEstimate(rows: rows, cost: work.cost,
            logicalRows: table.rowCount, prefix: .init(scanPages: gather, minimumScanPages: height,
                pointFetchPagesPerRow: tableHeight, pagePolicy: .retained))
    }

    /// gin.md §4.4: the AND fold of the columns' classes in key order, or with
    /// term statistics on every column their estimates folded like an AND node.
    private static func estimateCombined(_ parts: [Part], parameters: [SQLValue]?, table: CatalogTable,
                                         snapshot: DomainSnapshot, planningProbe: PlanningProbe?) throws -> PlanEstimate {
        let store = parts[0].store, index = parts[0].index
        let nodes = Int64(store.tree.nodeCount), height = Int64(store.tree.height)
        let tableHeight = Int64(snapshot.tables[table.name]?.tree.height ?? 0)
        func structural(_ population: Int64) -> Int64 {
            parts.reduce(population) { rows, _ in QueryEstimate.fraction("matching", rows: rows) }
        }
        var folded: (rows: Int64, entries: Int64)?
        for part in parts {
            guard snapshot.catalog.statistics.contains(where: { $0.table == table.name && $0.column == part.column && $0.termEligible && $0.analyzed > 0 }),
                  let query = try part.arm.knownQuery(parameters: parameters, planningProbe: planningProbe),
                  let value = GinEstimate.resolve(query, column: part.column, table: table, snapshot: snapshot) else { folded = nil; break }
            if let current = folded {
                folded = (QueryEstimate.scale(current.rows, numerator: value.rows, denominator: table.rowCount),
                          saturatingAdd(current.entries, value.entries))
            } else { folded = (value.rows, value.entries) }
        }
        let rows: Int64, entries: Int64, pages: Int64
        if let folded {
            rows = folded.rows; entries = folded.entries
            let total = GinEstimate.totalEntries(columns: keyColumns(index), table: table, snapshot: snapshot)
            pages = min(nodes, max(height, QueryEstimate.scale(nodes, numerator: entries, denominator: max(1, total))))
        } else {
            rows = structural(table.rowCount); entries = rows
            pages = rows == 0 ? 0 : min(nodes, max(height, structural(nodes)))
        }
        let gather = saturatingAdd(pages, entries)
        let work = CandidateEstimate(kind: .gin, scanRows: rows, outputRows: rows,
            accessPages: pages, tableHeight: tableHeight, accessWork: entries)
        return PlanEstimate(rows: rows, cost: work.cost,
            logicalRows: table.rowCount, prefix: .init(scanPages: gather, minimumScanPages: height,
                pointFetchPagesPerRow: tableHeight, pagePolicy: .retained))
    }

    /// gin.md §6.3: structural OR fold over the arms with per-index pages, or
    /// per-arm term estimates summed when every arm's column has term facts.
    private static func estimateAcross(_ parts: [Part], parameters: [SQLValue]?, table: CatalogTable,
                                       snapshot: DomainSnapshot, planningProbe: PlanningProbe?) throws -> PlanEstimate {
        let tableHeight = Int64(snapshot.tables[table.name]?.tree.height ?? 0)
        var indexes: [(CatalogIndex, TableStore)] = []
        for part in parts where !indexes.contains(where: { $0.0.name == part.index.name }) { indexes.append((part.index, part.store)) }
        func structural(_ population: Int64) -> Int64 {
            min(population, QueryEstimate.multiply(QueryEstimate.fraction("matching", rows: population), Int64(parts.count)))
        }
        var estimates: [GinEstimate]? = []
        for part in parts {
            guard snapshot.catalog.statistics.contains(where: { $0.table == table.name && $0.column == part.column && $0.termEligible && $0.analyzed > 0 }),
                  let query = try part.arm.knownQuery(parameters: parameters, planningProbe: planningProbe),
                  let value = GinEstimate.resolve(query, column: part.column, table: table, snapshot: snapshot) else { estimates = nil; break }
            estimates?.append(value)
        }
        let rows: Int64, entries: Int64
        var pages: Int64 = 0
        if let estimates {
            var sumRows: Int64 = 0, sumEntries: Int64 = 0, cap: Int64 = 0, capped: [Int] = []
            for (offset, part) in parts.enumerated() {
                sumRows = saturatingAdd(sumRows, estimates[offset].rows); sumEntries = saturatingAdd(sumEntries, estimates[offset].entries)
                if !capped.contains(part.column) { capped.append(part.column); cap = saturatingAdd(cap, GinEstimate.nonnull(column: part.column, table: table, snapshot: snapshot)) }
            }
            rows = min(table.rowCount, min(cap, sumRows)); entries = sumEntries
            for (index, store) in indexes {
                var own: Int64 = 0
                for (offset, part) in parts.enumerated() where part.index.name == index.name { own = saturatingAdd(own, estimates[offset].entries) }
                let total = GinEstimate.totalEntries(columns: keyColumns(index), table: table, snapshot: snapshot)
                pages = saturatingAdd(pages, GinEstimate(rows: 0, entries: own, totalEntries: total)
                    .pages(indexNodes: Int64(store.tree.nodeCount), indexHeight: Int64(store.tree.height)))
            }
        } else {
            rows = structural(table.rowCount); entries = rows
            if rows > 0 {
                for (_, store) in indexes {
                    let nodes = Int64(store.tree.nodeCount)
                    pages = saturatingAdd(pages, min(nodes, max(Int64(store.tree.height), structural(nodes))))
                }
            }
        }
        let minimum = indexes.map { Int64($0.1.tree.height) }.max() ?? 0
        let gather = saturatingAdd(pages, entries)
        let work = CandidateEstimate(kind: .gin, scanRows: rows, outputRows: rows,
            accessPages: pages, tableHeight: tableHeight, accessWork: entries)
        return PlanEstimate(rows: rows, cost: work.cost,
            logicalRows: table.rowCount, prefix: .init(scanPages: gather, minimumScanPages: minimum,
                pointFetchPagesPerRow: tableHeight, pagePolicy: .retained))
    }
}
