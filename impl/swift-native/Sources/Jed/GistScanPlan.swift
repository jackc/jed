/// GiST scan admission is a structural pass. Neither inventory nor estimates
/// evaluate the query operand or inspect table leaves.
internal struct GistScanPlan {
    /// One key column's part of the bound (gist.md §5.2): its accelerable
    /// conjunct's constant operand and strategy.
    struct Component {
        let column: Int
        let opclass: GistOpclass
        let operand: ResolvedExpression
        let strategy: GistStrategy
        var additional: [ResolvedExpression] = []
        var predicate: HostGistOpclass.Predicate?
        var position = 0
        var conjunct = 0
        var operands: [ResolvedExpression] { [operand] + additional }
    }
    let index: CatalogIndex
    let tree: GistTree
    let components: [Component]
    /// The partial predicate's conjuncts that read no key column, which narrow
    /// the estimate (gist.md §5.1).
    var partialConjuncts: [ResolvedExpression] = []
    /// The resolved partial predicate (an INL sibling bound checks it by the join rule).
    var partialPredicate: ResolvedExpression?
    var column: Int { components[0].column }
    var opclass: GistOpclass { components[0].opclass }
    var operand: ResolvedExpression { components[0].operand }
    var strategy: GistStrategy { components[0].strategy }

    init(index: CatalogIndex, tree: GistTree, components: [Component], partialConjuncts: [ResolvedExpression] = []) {
        self.index = index; self.tree = tree; self.components = components; self.partialConjuncts = partialConjuncts
    }
    init(index: CatalogIndex, tree: GistTree, column: Int, opclass: GistOpclass, operand: ResolvedExpression, strategy: GistStrategy) {
        self.init(index: index, tree: tree, components: [Component(column: column, opclass: opclass, operand: operand, strategy: strategy)])
    }

    private static func representationOperand(_ expression: ResolvedExpression) -> ResolvedExpression {
        var result = expression
        while case .convert(let child, let target) = result.node,
              case .scalar(let source) = child.type?.type, case .scalar(let destination) = target.type,
              source.integerWidth != nil, destination.integerWidth != nil {
            result = child
        }
        return result
    }
    var usesOuter: Bool {
        components.contains { if case .outerColumn = Self.representationOperand($0.operand).node { return true }; return false }
    }

    /// The bound needs an accelerable conjunct on every key column; a partial
    /// index also needs the WHERE to imply its predicate (gist.md §5.1/§5.2).
    /// `partial` is the resolved index predicate, `implied` the prover.
    static func resolve(index: CatalogIndex, tree: GistTree, predicate: ResolvedExpression?,
                        keys: [ResolvedExpression], allowOuter: Bool = false, subqueryOperands: Bool = false,
                        partial: ResolvedExpression? = nil, implied: (ResolvedExpression) -> Bool = { _ in false }) -> GistScanPlan? {
        guard index.kind == 2, !index.keys.isEmpty, !allowOuter || index.keys.count == 1 else { return nil }
        var components: [Component] = []
        let terms = QueryEstimate.conjuncts(predicate)
        guard keys.count == tree.opclasses.count else { return nil }
        for (key, opclass) in zip(keys, tree.opclasses) {
            guard let component = match(key: key, opclass: opclass, terms: terms,
                                        allowOuter: allowOuter, subqueryOperands: subqueryOperands) else { return nil }
            components.append(component)
        }
        if components.contains(where: { $0.opclass.isHost }) {
            for (ordinal, term) in terms.enumerated() where !components.contains(where: { $0.conjunct == ordinal }) {
                guard safe(term, outer: allowOuter) else { return nil }
            }
        }
        var conjuncts: [ResolvedExpression] = []
        if index.predicate != nil {
            guard let partial, implied(partial) else { return nil }
            var keyColumns = Set<Int>()
            StoredExpressionDependencies.walk(keys) { if case .column(let column) = $0.node { keyColumns.insert(column) } }
            conjuncts = QueryEstimate.conjuncts(partial).filter { conjunct in
                var found = false
                StoredExpressionDependencies.walk([conjunct]) { if case .column(let ordinal) = $0.node, keyColumns.contains(ordinal) { found = true } }
                return !found
            }
        }
        var plan = GistScanPlan(index: index, tree: tree, components: components, partialConjuncts: conjuncts)
        plan.partialPredicate = partial
        return plan
    }

    static func safe(_ term: ResolvedExpression, outer: Bool = false) -> Bool {
        if case .rangeOperation(let symbol, let a, let b, _) = term.node, ["&&", "@>", "<@"].contains(symbol) {
            return PushdownSafety.value(a, outer: outer) && PushdownSafety.value(b, outer: outer)
        }
        return PushdownSafety.predicate(term, outer: outer)
    }

    private static func sibling(_ value: ResolvedExpression) -> Bool {
        if case .outerColumn(let reference) = value.node { return reference.depth == 1 }
        if case .convert(let child, _) = value.node { return sibling(child) }
        return false
    }

    static func commutator(_ function: ResolvedFunction) -> String? {
        HostScope.registry?.operators(function.name).first(where: { $0.function == function.hostID })?.commutator
    }

    private static func match(key: ResolvedExpression, opclass: GistOpclass, terms: [ResolvedExpression],
                              allowOuter: Bool, subqueryOperands: Bool) -> Component? {
        let column: Int
        if case .column(let ordinal) = key.node { column = ordinal } else { column = -1 }
        func isKey(_ expression: ResolvedExpression) -> Bool {
            ExpressionIdentity.sameIndexKey(key, expression) || ExpressionIdentity.sameIndexKey(key, representationOperand(expression))
        }
        func isSource(_ expression: ResolvedExpression) -> Bool {
            if allowOuter { return sibling(expression) }
            return FunctionResolver.isConstant(expression, subqueries: subqueryOperands)
        }
        for (ordinal, conjunct) in terms.enumerated() {
            func result(_ source: ResolvedExpression, _ strategy: GistStrategy) -> Component? {
                guard isSource(source) else { return nil }
                if opclass.isRange, source.type?.type != opclass.type.type { return nil }
                return Component(column: column, opclass: opclass, operand: source, strategy: strategy, conjunct: ordinal)
            }
            switch conjunct.node {
            case .rangeOperation(let operation, let a, let b, _) where opclass.isRange:
                if operation == "&&" {
                    if isKey(a), let plan = result(b, .overlaps) { return plan }
                    if isKey(b), let plan = result(a, .overlaps) { return plan }
                } else if operation == "@>", isKey(a), let plan = result(b, .contains) { return plan }
                else if operation == "<@", isKey(b), let plan = result(a, .contains) { return plan }
            case .call(let function) where opclass.isHost:
                guard let host = opclass.host, function.nullBehavior == "propagates",
                      FunctionResolver.text(function.metadata.metadata, "volatility") != "volatile" else { continue }
                if function.hostOperator, function.arguments.count == 2 {
                    for i in 0...1 where isKey(function.arguments[i]) {
                        let source = function.arguments[1-i]
                        guard let symbol = i == 0 ? function.name : commutator(function),
                              host.operators.contains(where: { $0.symbol == symbol && $0.right == source.type?.type.name }),
                              let plan = result(source, .host(symbol)) else { continue }
                        return plan
                    }
                } else if !function.hostOperator {
                    for i in function.arguments.indices where isKey(function.arguments[i]) {
                        guard let entry = host.predicateBounds.first(where: { $0.function == function.hostID && $0.indexedArguments.contains(i) }) else { continue }
                        var operands = function.arguments
                        operands.remove(at: i)
                        guard let first = operands.first, !allowOuter || operands.contains(where: sibling),
                              operands.allSatisfy({ allowOuter && sibling($0) || FunctionResolver.isConstant($0) && PushdownSafety.value($0) }) else { continue }
                        return Component(column: column, opclass: opclass, operand: first, strategy: .host(function.name),
                            additional: Array(operands.dropFirst()), predicate: entry, position: i, conjunct: ordinal)
                    }
                }
            case .binary("=", let a, let b, _) where !opclass.isRange:
                if let host = opclass.host, !host.operators.contains(where: { $0.symbol == "=" && $0.right == opclass.type.type.name }) { continue }
                let strategy: GistStrategy = opclass.isHost ? .host("=") : .equal
                if isKey(a), let plan = result(b, strategy) { return plan }
                if isKey(b), let plan = result(a, strategy) { return plan }
            default: break
            }
        }
        return nil
    }

    /// Every component's query in key order, evaluated before any degenerate
    /// case is decided; nil when some component can match nothing.
    func queries(_ context: ExpressionContext) throws -> [GistQuery]? {
        var result: [GistQuery] = [], impossible = false
        for component in components {
            if let query = try query(component, context) { result.append(query) } else { impossible = true }
        }
        return impossible ? nil : result
    }

    func query(_ context: ExpressionContext) throws -> GistQuery? { try query(components[0], context) }
    private func query(_ component: Component, _ context: ExpressionContext) throws -> GistQuery? {
        let operand = component.operand, opclass = component.opclass
        let meter = CostMeter(resources: context.meter.resources, cancellation: context.meter.cancellation)
        var unmetered = ExpressionContext(meter: meter, timezone: context.scalar.timezone,
            parameters: context.parameters, column: context.column)
        unmetered.outerRows = context.outerRows
        unmetered.functions = context.functions
        unmetered.collatedKey = context.collatedKey
        try context.subqueries.foldReached(component.operands, context: context)
        unmetered.subqueries = context.subqueries
        if let predicate = component.predicate {
            let values = try component.operands.map { try unmetered.evaluate($0) }
            if values.contains(where: \.isNull) { return nil }
            return .test(predicate.prepare(component.position, values))
        }
        let value = try unmetered.evaluate(operand)
        // A wider integer probe outside the key type cannot equal any row.
        // Do not narrow it with a value cast (or wrap its key bytes).
        if case .integer(let number) = value {
            if opclass.type.type == .scalar(.i16), Int16(exactly: number) == nil { return nil }
            if opclass.type.type == .scalar(.i32), Int32(exactly: number) == nil { return nil }
        }
        return try opclass.query(value)
    }

    func estimate(table: CatalogTable, store: TableStore, partial: (ResolvedExpression, Int64) throws -> Int64 = { _, rows in rows }) throws -> PlanEstimate {
        // The frozen estimator uses the table skeleton for GiST's structural
        // fallback; only ordered/GIN paths substitute their index skeleton.
        let nodes = Int64(store.tree.nodeCount), height = Int64(store.tree.height)
        // The AND (key order) of each component's class — scalar `=` equality,
        // a range strategy matching — then each partial conjunct (gist.md §5.1/§5.2).
        func selected(_ population: Int64) throws -> Int64 {
            var rows = population
            for component in components {
                rows = QueryEstimate.fraction(component.opclass.isRange || component.opclass.isHost ? "matching" : "equality", rows: rows)
            }
            for conjunct in partialConjuncts { rows = try partial(conjunct, rows) }
            return rows
        }
        let rows = try selected(table.rowCount)
        let pages = rows == 0 ? 0 : min(nodes, max(height, try selected(nodes)))
        let gather = QueryEstimate.multiply(pages, 2)
        let work = CandidateEstimate(kind: .gist, scanRows: rows, outputRows: rows,
            accessPages: pages, tableHeight: height, accessWork: pages)
        return PlanEstimate(rows: rows, cost: work.cost,
            logicalRows: table.rowCount, prefix: .init(scanPages: gather, minimumScanPages: height,
                pointFetchPagesPerRow: height, pagePolicy: .retained))
    }
}
