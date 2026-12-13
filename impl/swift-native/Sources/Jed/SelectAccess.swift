extension SelectPlan {
    /// Candidate pricing and execution share one retained identity. Binding a
    /// parameter may change the winner; no row or callback is read to price it.
    func selectAccess(parameters: [SQLValue]?, context: ExpressionContext) throws -> SelectPlan {
        if chosenJoin == nil, chosenNWay == nil,
           let candidate = try NWayAccessPlan.resolve(self, parameters: parameters, context: context) {
            var plan = self; plan.chosenNWay = candidate
            plan.orderedByScan = candidate.providesOrder; plan.descending = false
            return plan
        }
        if chosenJoin == nil, chosenNWay == nil, relation != nil,
           let candidates = try JoinAccessPlan.candidates(self, parameters: parameters, context: context) {
            var winner: SelectPlan?, best: Int64 = .max
            for candidate in candidates {
                var plan = self; plan.chosenJoin = candidate
                plan.orderedByScan = candidate.providesOrder(plan); plan.descending = false
                let source = try candidate.estimate(plan: plan, parameters: parameters, context: context).total
                let cost = try candidate.kind == "left" ? source.cost :
                    SelectEstimate.estimate(plan: plan, source: source, parameters: parameters, context: context).cost
                if winner == nil || cost < best { winner = plan; best = cost }
            }
            return winner ?? self
        }
        guard chosenAccess == nil, let candidates = accessCandidates, !candidates.isEmpty else { return self }
        var winner: SelectPlan?, best: Int64 = .max, winnerEmpty = false
        for candidate in candidates {
            var plan = self
            plan.chosenAccess = candidate
            if !candidate.tableOrder {
                let direction = aggregation == nil && (distinctOn == nil || window == nil) ? candidate.orderDirection(order) : nil
                plan.orderedByScan = direction != nil
                // An ordered-index candidate's backward walk (indexes.md §11.1).
                plan.descending = direction ?? false
            }
            let source = try candidate.estimate(parameters: parameters, context: context)
            let total = try SelectEstimate.estimate(plan: plan, source: source, parameters: parameters, context: context)
            // On an exact tie a provably empty candidate wins (estimator.md §9.1).
            if winner == nil || total.cost < best || total.cost == best && source.empty && !winnerEmpty {
                winner = plan; best = total.cost; winnerEmpty = source.empty
            }
        }
        return winner ?? self
    }
}
