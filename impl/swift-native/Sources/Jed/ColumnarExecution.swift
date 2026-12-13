/// Packed-table lanes retain only the values they gather. Under cost ceilings,
/// safe attempts rewind on failure and preserve the scalar abort schedule.
internal enum ColumnarExecution {
    static func enabled(_ plan: SelectPlan, _ context: ExpressionContext) -> Bool {
        !context.columnarDisabled && plan.store != nil && plan.relation == nil && plan.scan.pointSets.isEmpty && !plan.scan.contradiction
            && plan.chosenAccess?.intervals == nil && plan.chosenAccess?.orderedDefinition == nil
            && plan.chosenAccess?.gin == nil && plan.chosenAccess?.gist == nil
            && context.executionProfile == nil
    }
    static func projection(_ plan: SelectPlan, _ context: ExpressionContext) -> Bool {
        enabled(plan, context) && (context.meter.limit == 0 && context.meter.lifetimeLimit == 0 || plan.predicate.map { discardSafe($0) } ?? true) && !plan.materializeSource && plan.aggregation == nil && plan.window == nil
            && !plan.distinct && plan.order.isEmpty && plan.limit == nil && plan.offset == 0
            && !plan.projections.isEmpty && plan.projections.allSatisfy { if case .column = $0.node { return true }; return false }
    }
    static func aggregation(_ plan: SelectPlan, _ aggregate: AggregateQueryPlan, _ context: ExpressionContext) -> Bool {
        guard enabled(plan, context), !plan.distinct, plan.productionCharge, plan.window == nil, plan.distinctOn == nil,
              aggregate.sets.count == 1, aggregate.grouping.isEmpty,
              aggregate.keys.count <= 1, aggregate.sets[0].count == aggregate.keys.count,
              !aggregate.calls.isEmpty else { return false }
        // One integer key: a bare column, or one grouping expression on the
        // safe-to-discard allowlist (memory.md §5.4).
        for (key, column) in zip(aggregate.keys, aggregate.keyColumns) {
            // An integer layout class: the integers, date, time, timestamp
            // and timestamptz (layout-classes.md §3).
            switch key.type?.type {
            case .scalar(let scalar):
                guard ["int16", "int32", "int64"].compactMap(LayoutClass.code).contains(LayoutClass.of(scalar).code) else { return false }
            case .host(let reference):
                // A bare host column stores in its use class's carrier
                // (layout-classes.md §13.7), so an integer class keys the
                // lane as a built-in integer does; a host expression key does not.
                guard case .column = key.node, column < aggregate.sourceWidth else { return false }
                switch reference.useClass(typmod: key.type?.hostTypmod) {
                case .int16, .int32, .int64: continue
                default: return false
                }
            default: return false
            }
            if case .column = key.node, column < aggregate.sourceWidth { continue }
            guard column >= aggregate.sourceWidth, discardSafe(key, foldedSubqueries: context.eagerSubqueries) else { return false }
        }
        if attempts(aggregate, context),
           !(plan.predicate.map { discardSafe($0, foldedSubqueries: context.eagerSubqueries) } ?? true)
            || !plan.order.allSatisfy({ discardSafe($0.expression, foldedSubqueries: context.eagerSubqueries) })
            || !(aggregate.having.map { discardSafe($0, foldedSubqueries: context.eagerSubqueries) } ?? true) { return false }
        return aggregate.calls.allSatisfy { call in
            guard !call.distinct, call.filter == nil, call.order.isEmpty, call.direct.isEmpty, call.plan.withinGroup.isEmpty else { return false }
            if call.plan.name == "count_star" { return call.arguments.isEmpty }
            guard call.arguments.count == 1, discardSafe(call.arguments[0], foldedSubqueries: context.eagerSubqueries) else { return false }
            if ["count", "min", "max"].contains(call.plan.name) { return true }
            // Engine aliases bind a host integer class to the accumulator's
            // carrier. Inspect that bound slot just as the fold does.
            guard let type = call.plan.inputTypes.first?.type else { return false }
            return ["sum", "avg"].contains(call.plan.name) && [.scalar(.i16), .scalar(.i32), .scalar(.i64), .scalar(.decimal), .scalar(.f32), .scalar(.f64)].contains(type)
        }
    }

    static func attempts(_ aggregate: AggregateQueryPlan, _ context: ExpressionContext) -> Bool {
        context.meter.limit > 0 || context.meter.lifetimeLimit > 0 || aggregate.calls.contains {
            $0.arguments.contains { if case .column = $0.node { return false }; return true }
        } || aggregate.keyColumns.contains { $0 >= aggregate.sourceWidth }
    }
    /// The lane's group key values for one surviving record: a stored column
    /// is read, an expression key is evaluated (after the WHERE, before the
    /// aggregates' operands).
    static func keys(_ aggregate: AggregateQueryPlan, read: (Int) throws -> SQLValue,
                     context: ExpressionContext) throws -> [SQLValue] {
        try zip(aggregate.keyColumns, aggregate.keys).map { column, expression in
            column < aggregate.sourceWidth ? try read(column) : try context.evaluate(expression)
        }
    }
    /// The shared safe-to-discard allowlist (cost.md §6.1). In particular,
    /// host calls, volatile built-ins, subqueries and regex state cannot replay.
    /// With `foldedSubqueries`, an uncorrelated subquery the query driver
    /// folds before the scan (an initplan) is a constant to the lane; a
    /// membership test over it is safe only when its operand and column types
    /// differ (an exact-type membership keeps the eager path).
    static func discardSafe(_ expression: ResolvedExpression, foldedSubqueries: Bool = false) -> Bool {
        func scalar(_ type: SQLType?) -> Bool {
            // A host type is a scalar: its I/O casts are plain scalar casts, while
            // a registered cast resolves to a host call, rejected below.
            if case .host = type { return true }
            guard case .scalar(let value) = type else { return false }
            return ![.json, .jsonb, .jsonpath].contains(value)
        }
        switch expression.node {
        case .constant(let value):
            switch value {
            case .array, .composite, .range, .json, .jsonb, .jsonpath: return false
            default: return true
            }
        case .column, .parameter, .currentTimestamp, .currentDate, .dateInput: return true
        case .cast(let child, let target, _), .convert(let child, let target):
            guard scalar(child.type?.type), scalar(target.type) else { return false }
        case .binary(_, _, _, let type): guard scalar(type.type) else { return false }
        case .unary, .isNull, .distinct, .conditional, .coalesce, .extreme, .nullif, .inList: break
        case .call(let call):
            guard call.hostID == nil, call.regex == nil,
                  scalar(call.resultType.type), call.arguments.allSatisfy({ $0.type == nil || scalar($0.type?.type) }),
                  FunctionResolver.text(call.metadata.metadata, "volatility") != "volatile" else { return false }
        case .pattern(let pattern): guard pattern.like else { return false }
        case .subquery(let query):
            guard foldedSubqueries, !query.correlated else { return false }
            switch query.kind {
            case .scalar: return true
            case .membership(_, _, _, _, let operand):
                // A folded list that is a key's point source keeps the eager
                // path: the same type, either pair of float widths, or both of
                // the integer/decimal family (memory.md §5.4).
                guard let column = query.plan.columns.first?.type?.type else { return discardSafe(operand, foldedSubqueries: true) }
                if let left = operand.type?.type {
                    func numeric(_ type: SQLType) -> Bool {
                        if case .scalar(let scalar) = type { return scalar.integerWidth != nil || scalar == .decimal }
                        return false
                    }
                    guard left != column, !(numeric(left) && numeric(column)) else { return false }
                    if case .scalar(let a) = left, case .scalar(let b) = column,
                       TypeRules.family(a) == "float" && TypeRules.family(b) == "float" { return false }
                }
                return discardSafe(operand, foldedSubqueries: true)
            case .exists, .array: return false
            }
        default: return false
        }
        return StoredExpressionDependencies.children(expression).allSatisfy { discardSafe($0, foldedSubqueries: foldedSubqueries) }
    }

    /// The existing lane admits packed operands, filters, and its one integer
    /// group key. Only sources with no materialization owner use the direct
    /// reader; every other lane keeps its original admission schedule.
    static func packedAggregation(_ plan: SelectPlan, _ aggregate: AggregateQueryPlan, _ context: ExpressionContext) -> Bool {
        aggregation(plan, aggregate, context) && !plan.materializeSource
            && plan.chosenJoin == nil && plan.chosenNWay == nil
    }
}

internal final class ColumnarProjectionExecution {
    private let plan: SelectPlan
    private let context: ExpressionContext
    private var lanes: [[SQLValue]] = []
    private var outputLanes: [Int] = []
    private var position = 0
    private var count = 0
    private var reserved: Int64 = 0
    private var started = false
    init(plan: SelectPlan, context: ExpressionContext) { self.plan = plan; self.context = context }
    func next() throws -> [SQLValue]? {
        if !started { try prepare(); started = true }
        guard position < count else { return nil }
        if plan.productionCharge { context.meter.charge(1); try context.meter.guardCost() }
        let row = outputLanes.map { lanes[$0][position] }; position += 1
        return row
    }
    func prime() throws { if !started { try prepare(); started = true } }
    private func prepare() throws {
        let columns = Array(Set(plan.projections.compactMap { expression -> Int? in
            if case .column(let index) = expression.node { return index }; return nil
        })).sorted()
        outputLanes = plan.projections.map { expression in
            if case .column(let index) = expression.node { return columns.firstIndex(of: index)! }
            preconditionFailure("columnar projection contains an expression")
        }
        lanes = Array(repeating: [], count: columns.count)
        let input = try PackedLaneInput(plan: plan, context: context); defer { input.close() }
        let row = input.row
        var current = context; current.column = { try row.value($0) }
        let filter = PackedLaneFilter(predicate: plan.predicate, types: plan.store!.tree.types,
            touched: plan.touched, context: current)
        while try input.next() {
            guard try filter.keep(row, context: current) else { continue }
            for (lane, column) in columns.enumerated() { lanes[lane].append(try row.value(column)) }
            count += 1
        }
        let bytes = lanes.reduce(Int64(0)) { total, lane in lane.reduce(total) { saturatingAdd($0, MemorySizes.value($1)) } }
        try context.meter.reserveQuery(bytes); reserved = bytes
    }
    func close() { lanes = []; context.meter.resources.query.release(reserved); reserved = 0 }
    deinit { close() }
}
