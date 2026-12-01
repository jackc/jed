/// Walks retained query plans without borrowing the native call stack. The two
/// modes keep their distinct historic visitation orders; WITH folds begin only
/// after the execution has installed its binding layer.
internal enum QueryExpressions {
    enum Work {
        case query(SelectPlan), relation(RelationPlan), compound(CompoundQueryPlan)
        case binding(CTEBinding), items([ResolvedExpression])
    }
    static func collect(_ root: Work, folding: Bool) -> [ResolvedExpression] {
        var pending = [root], result: [ResolvedExpression] = []
        while let next = pending.popLast() {
            switch next {
            case .items(let expressions): result.append(contentsOf: expressions)
            case .query(let plan):
                if let withQuery = plan.withQuery {
                    if !folding {
                        pending.append(.query(withQuery.body))
                        for binding in withQuery.bindings.reversed() where binding.references > 0 { pending.append(.binding(binding)) }
                    }
                    continue
                }
                if folding {
                    // cost.md "Subqueries" fixes the plan-setup fold's order: ON,
                    // WHERE, HAVING, GROUP BY keys, aggregates, window keys, window
                    // functions, select list, ORDER BY keys, set-returning arguments.
                    var joins: [ResolvedExpression] = [], generators: [ResolvedExpression] = []
                    if let relation = plan.relation { relationFolds(relation, on: &joins, generators: &generators) }
                    result.append(contentsOf: joins)
                    if let predicate = plan.predicate { result.append(predicate) }
                    if let aggregate = plan.aggregation { result.append(contentsOf: aggregate.foldExpressions) }
                    result.append(contentsOf: plan.window?.expressions ?? [])
                    result.append(contentsOf: plan.projections)
                    if let aggregate = plan.aggregation { result.append(contentsOf: aggregate.projections) }
                    result.append(contentsOf: plan.order.map(\.expression))
                    result.append(contentsOf: generators)
                    if let compound = plan.compound { pending.append(.compound(compound)) }
                    continue
                }
                result.append(contentsOf: plan.projections)
                if let predicate = plan.predicate { result.append(predicate) }
                result.append(contentsOf: plan.order.map(\.expression))
                if let aggregate = plan.aggregation { result.append(contentsOf: aggregate.expressions) }
                if let window = plan.window { pending.append(.items(window.expressions)) }
                // The VALUES query wrapper follows the same derived-body
                // boundary as SELECT: its cell subqueries execute in that body.
                if let relation = plan.relation { pending.append(.relation(relation)) }
                if let compound = plan.compound { pending.append(.compound(compound)) }
            case .relation(let relation):
                switch relation.body {
                case .base, .cte, .system: break
                case .derived(let plan, _), .lateralDerived(let plan, _):
                    if !folding { pending.append(.query(plan)) }
                case .function(let function): result.append(contentsOf: function.expressions)
                case .jsonTable(let table): result.append(contentsOf: table.expressions)
                case .join(let left, let right, _, let predicate):
                    if let predicate { pending.append(.items([predicate])) }
                    pending.append(.relation(right)); pending.append(.relation(left))
                }
            case .compound(let compound):
                switch compound.body {
                case .set(_, _, let left, let right): pending.append(.query(right)); pending.append(.query(left))
                case .values(let rows, _): for row in rows { result.append(contentsOf: row) }
                case .nested(let child): pending.append(.query(child))
                }
            case .binding(let binding):
                if let recursive = binding.recursive {
                    if let extra = recursive.augmentation {
                        pending.append(.items(extra.anchor + extra.recursive + (extra.filter.map { [$0] } ?? [])))
                    }
                    pending.append(.query(recursive.term))
                }
                if let plan = binding.plan { pending.append(.query(plan)) }
                else if let schema = binding.mutationSchema { pending.append(.items(schema.expressions)) }
            }
        }
        return result
    }
    /// A FROM tree's join `ON` predicates (inner joins first, as written) and
    /// its set-returning and JSON_TABLE arguments, which fold at the two ends
    /// of a query block's fold. Derived bodies fold in their own execution.
    private static func relationFolds(_ root: RelationPlan, on: inout [ResolvedExpression],
                                      generators: inout [ResolvedExpression]) {
        enum Step { case relation(RelationPlan), predicate(ResolvedExpression) }
        var pending: [Step] = [.relation(root)]
        while let step = pending.popLast() {
            switch step {
            case .predicate(let expression): on.append(expression)
            case .relation(let relation):
                switch relation.body {
                case .base, .cte, .system, .derived, .lateralDerived: break
                case .function(let function): generators.append(contentsOf: function.expressions)
                case .jsonTable(let table): generators.append(contentsOf: table.expressions)
                case .join(let left, let right, _, let predicate):
                    if let predicate { pending.append(.predicate(predicate)) }
                    pending.append(.relation(right)); pending.append(.relation(left))
                }
            }
        }
    }
}
