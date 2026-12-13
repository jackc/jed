/// One runtime per statement, shared by every nested block. Uncorrelated
/// results remain live for the statement; correlated results release after use.
internal final class SubqueryExecution {
    private final class Result {
        let rows: [[SQLValue]]
        let account: QueryMemoryAccount
        var bytes: Int64
        init(rows: [[SQLValue]], account: QueryMemoryAccount, bytes: Int64) {
            self.rows = rows; self.account = account; self.bytes = bytes
        }
        deinit { account.release(bytes) }
    }
    private var folded: [ObjectIdentifier: Result] = [:]

    /// A discarded lane attempt leaves no trace: results folded during it are
    /// forgotten (the meter's rewind already returned their reservation), so
    /// the path that replaces it folds them again on first use.
    func mark() -> () -> Void {
        let before = Set(folded.keys)
        return { [self] in
            for key in folded.keys where !before.contains(key) {
                folded[key]?.bytes = 0
                folded[key] = nil
            }
        }
    }

    func values(_ query: ResolvedSubquery) -> [[SQLValue]]? { folded[ObjectIdentifier(query)]?.rows }

    /// The key-bound sources among `predicate`'s roots: an uncorrelated
    /// `col IN / = ANY (SELECT …)` reached through AND / OR alone. These run
    /// when their block is set up; every other uncorrelated subquery runs on
    /// first use (grammar.md §26, cost.md §3).
    static func keyBound(_ predicates: [ResolvedExpression]) -> [ResolvedExpression] {
        var pending = Array(predicates.reversed()), result: [ResolvedExpression] = []
        while let expression = pending.popLast() {
            switch expression.node {
            case .binary("and", let a, let b, _), .binary("or", let a, let b, _): pending.append(b); pending.append(a)
            case .inList(let items): pending.append(contentsOf: items.reversed())
            case .subquery(let query):
                if !query.correlated, query.rowArity == nil, case .membership("=", false, false, _, let operand) = query.kind {
                    var inner = operand
                    while case .convert(let value, _) = inner.node { inner = value }
                    if case .column = inner.node { result.append(expression) }
                }
            default: break
            }
        }
        return result
    }
    /// Block setup runs only the key-bound sources; every other uncorrelated
    /// subquery runs on first use (an initplan, grammar.md §26).
    func prepare(_ expressions: [ResolvedExpression], context: ExpressionContext) throws {
        try fold(Self.keyBound(expressions), context: context)
    }
    /// Fold every uncorrelated subquery the expressions reach, against the
    /// caller's (statement) meter — for a site that then evaluates them with
    /// an unmetered scratch meter (an ordered-set direct argument).
    func foldReached(_ expressions: [ResolvedExpression], context: ExpressionContext) throws {
        try fold(expressions, context: context)
    }
    private func fold(_ expressions: [ResolvedExpression], context: ExpressionContext) throws {
        var pending = Array(expressions.reversed())
        while let expression = pending.popLast() {
            if case .subquery(let query) = expression.node {
                if !query.repeated(in: context), folded[ObjectIdentifier(query)] == nil {
                    let result = try execute(query, context: context)
                    if case .scalar = query.kind, result.rows.count > 1 { throw JedError("21000", "more than one row returned by a subquery used as an expression") }
                    folded[ObjectIdentifier(query)] = result
                }
            } else { pending.append(contentsOf: StoredExpressionDependencies.children(expression).reversed()) }
        }
    }

    private func execute(_ query: ResolvedSubquery, context: ExpressionContext, runtime: Bool = false) throws -> Result {
        var current = context
        // Correlated bodies keep their query-block counter while sharing the
        // lifetime and allocation accounts, then fold cost on successful return.
        if query.correlated || runtime {
            current.meter = CostMeter(limit: context.meter.limit, lifetime: context.meter.lifetime,
                resources: context.meter.resources, cancellation: context.meter.cancellation)
            current.scalar.meter = current.meter
            current.sequences?.install(into: &current)
        }
        current.outerRows = [context.column] + context.outerRows
        current.encloseHostBatchRow(from: context)
        // A nested uncorrelated subquery folds once for the statement, on
        // first use, even when this body runs per outer row.
        current.enterBlock()
        current.patterns = PatternExecution()
        StatementServices(settings: query.settings, meter: current.meter).install(into: &current)
        var plan = query.plan
        // Materialized query blocks retain their source while collecting the
        // projected result. Specialized aggregate and columnar lanes own theirs.
        if !plan.streamsComputedProjection, !ColumnarExecution.projection(plan, current) { plan.materializeSource = plan.aggregation == nil && plan.window == nil && plan.relation == nil && !plan.orderedByScan && plan.order.isEmpty && plan.limit == nil }
        let execution = SelectExecution(plan: plan, context: current)
        defer { execution.close() }
        var rows: [[SQLValue]] = [], bytes: Int64 = 0
        // ARRAY(query) owns the same inner-row reservations as any other
        // subquery. Assemble the final value as rows arrive, so no second
        // full copy of the projected rows is retained alongside the array.
        var elements: [SQLValue] = [], dimensions: [Int]?, lower: [Int32] = [], count = 0
        do {
            while let row = try execution.next() {
                let charge = MemorySizes.row(row)
                try current.meter.reserveQuery(charge)
                bytes = saturatingAdd(bytes, charge)
                if case .array = query.kind {
                    count += 1
                    if case .array = plan.columns[0].type?.type {
                        let slice = try SQLArray.stack(row[0], dimensions: &dimensions, lowerBounds: &lower)
                        elements.append(contentsOf: slice.elements)
                    } else { elements.append(row[0]) }
                } else { rows.append(row) }
            }
            if case .array = query.kind {
                let array: SQLArray
                if let dimensions {
                    array = try SQLArray(dimensions: [count] + dimensions, lowerBounds: [1] + lower, elements: elements)
                } else { array = try SQLArray(elements: elements) }
                rows = [[.array(array)]]
            }
        } catch { context.meter.resources.query.release(bytes); throw error }
        if query.correlated || runtime { context.meter.charge(current.meter.accrued) }
        return Result(rows: rows, account: context.meter.resources.query, bytes: bytes)
    }

    func evaluate(_ query: ResolvedSubquery, context: ExpressionContext) throws -> SQLValue {
        let result: Result
        let runtime = query.repeated(in: context)
        if runtime {
            context.meter.charge(1); try context.meter.step()
            result = try execute(query, context: context, runtime: true)
        } else {
            if folded[ObjectIdentifier(query)] == nil {
                // Standalone expression callers also use the same once-only
                // machinery; query drivers eagerly prepare before their scan.
                try fold([ResolvedExpression(type: query.type, node: .subquery(query), position: 0)], context: context)
            }
            result = folded[ObjectIdentifier(query)]!
        }
        switch query.kind {
        case .scalar:
            guard result.rows.count <= 1 else { throw JedError("21000", "more than one row returned by a subquery used as an expression") }
            guard let row = result.rows.first else { return .null }
            return query.rowArity == nil ? row[0] : .composite(row)
        case .array: return result.rows[0][0]
        case .exists: return .boolean(!result.rows.isEmpty)
        case .membership(let operation, let all, let negated, let membership, let operand):
            let rows = result.rows
            if !runtime { context.meter.charge(1); try context.meter.step() }
            let once = try context.evaluate(operand)
            var unknown = false, matched = false
            for row in rows {
                context.meter.charge(1); try context.meter.step()
                var left = once
                var right: SQLValue = query.rowArity == nil ? row[0] : .composite(row)
                let type = query.type ?? TypeDescriptor(.scalar(.text))
                if query.rowArity == nil {
                    left = try context.convert(left, from: operand.type?.type, to: type)
                    right = try context.convert(right, from: query.plan.columns[0].type?.type, to: type)
                }
                // IN charges a decimal pair's decimal_work alone (cost.md §3); ANY/ALL
                // charge as the comparison does.
                if !membership { try context.comparisonWork(operation, left, right, type: type) }
                else {
                    switch (left, right) {
                    case (.decimal, .decimal), (.integer, .decimal), (.decimal, .integer):
                        try context.comparisonWork(operation, left, right, type: type)
                    default: break
                    }
                }
                let comparison = try ValueComparison.sql(operation, left, right, type: type, collatedKey: context.collatedKey)
                if case .boolean(let value) = comparison, value != all {
                    if !membership { return .boolean(negated ? !value : value) }
                    matched = true
                }
                if comparison.isNull { unknown = true }
            }
            // The shared IN-subquery contract visits every result element;
            // ANY/ALL above short-circuit. A match dominates all NULLs.
            if matched { return .boolean(!negated) }
            return unknown ? .null : .boolean(negated ? !all : all)
        }
    }
}
