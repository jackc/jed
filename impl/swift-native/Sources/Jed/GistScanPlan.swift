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
                        types: [TypeDescriptor], allowOuter: Bool = false, subqueryOperands: Bool = false,
                        partial: ResolvedExpression? = nil, implied: (ResolvedExpression) -> Bool = { _ in false }) -> GistScanPlan? {
        guard index.kind == 2, !index.keys.isEmpty, !allowOuter || index.keys.count == 1 else { return nil }
        var components: [Component] = []
        for key in index.keys {
            guard case .column(let column) = key, types.indices.contains(column),
                  let opclass = try? GistOpclass(type: types[column]),
                  let component = match(column: column, opclass: opclass, predicate: predicate,
                                        allowOuter: allowOuter, subqueryOperands: subqueryOperands) else { return nil }
            components.append(component)
        }
        var conjuncts: [ResolvedExpression] = []
        if index.predicate != nil {
            guard let partial, implied(partial) else { return nil }
            let keyColumns = Set(components.map(\.column))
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

    private static func match(column: Int, opclass: GistOpclass, predicate: ResolvedExpression?,
                              allowOuter: Bool, subqueryOperands: Bool) -> Component? {
        func isKey(_ expression: ResolvedExpression) -> Bool {
            if case .column(let ordinal) = representationOperand(expression).node { return ordinal == column }; return false
        }
        func isSource(_ expression: ResolvedExpression) -> Bool {
            if allowOuter { if case .outerColumn = representationOperand(expression).node { return true }; return false }
            return FunctionResolver.isConstant(expression, subqueries: subqueryOperands)
        }
        func result(_ source: ResolvedExpression, _ strategy: GistStrategy) -> Component? {
            guard isSource(source) else { return nil }
            // Range-element containment has no scan strategy in this slice.
            if opclass.isRange, source.type?.type != opclass.type.type { return nil }
            return Component(column: column, opclass: opclass, operand: source, strategy: strategy)
        }
        for conjunct in QueryEstimate.conjuncts(predicate) {
            switch conjunct.node {
            case .rangeOperation(let operation, let a, let b, _) where opclass.isRange:
                if operation == "&&" {
                    if isKey(a), let plan = result(b, .overlaps) { return plan }
                    if isKey(b), let plan = result(a, .overlaps) { return plan }
                } else if operation == "@>", isKey(a), let plan = result(b, .contains) { return plan }
            case .call(let function) where opclass.isHost && function.hostOperator && function.arguments.count == 2:
                // `col SYMBOL q`, col uncast, over a listed (symbol, right type) (host-types.md §7.2).
                guard case .column(let ordinal) = function.arguments[0].node, ordinal == column,
                      function.arguments[0].type?.type == opclass.type.type,
                      let right = function.arguments[1].type?.type.name,
                      opclass.host!.operators.contains(where: { $0.symbol == function.name && $0.right == right }),
                      isSource(function.arguments[1]) else { continue }
                return Component(column: column, opclass: opclass, operand: function.arguments[1], strategy: .host(function.name))
            case .binary("=", let a, let b, _) where opclass.isHost:
                guard opclass.host?.operators.contains(where: { $0.symbol == "=" && $0.right == opclass.type.type.name }) == true else { continue }
                if isKey(a), let plan = result(b, .host("=")) { return plan }
                if isKey(b), let plan = result(a, .host("=")) { return plan }
            case .binary("=", let a, let b, _) where !opclass.isRange && !opclass.isHost:
                if isKey(a), let plan = result(b, .equal) { return plan }
                if isKey(b), let plan = result(a, .equal) { return plan }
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
        try context.subqueries.foldReached([operand], context: context)
        unmetered.subqueries = context.subqueries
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
