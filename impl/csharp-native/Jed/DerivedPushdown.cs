namespace Jed;

internal static class DerivedPushdown
{
    internal static (Resolved? Pushed, Resolved? Residual) Split(SelectPlan body, Resolved filter)
    {
        // planner.md §3.2: into a DISTINCT ON body only a conjunct over bare ON keys moves.
        var onKeys = body.DistinctOnCount == 0 ? null : (body.StreamDistinctOn ?? body.Order ?? []).Take(body.DistinctOnCount).Select(key => key.Expression).ToArray();
        Resolved? Output(int slot)
        {
            if ((uint)slot >= body.Projections.Length) return null;
            var value = body.Projections[slot].Expression;
            if (value.Op != "column") return null;
            if (onKeys is not null && !onKeys.Any(key => key.Op == "column" && Resolve.Equivalent(key, value))) return null;
            if (body.Windows is { } windows && windows.Plans.Any(window => !window.Partition.Any(key => Resolve.Equivalent(key, value)))) return null;
            if (body.Group is not { } group) return value;
            if (group.Keys.Length == 0 || group.Sets is { Length: > 1 } || (uint)value.Slot >= group.Keys.Length) return null;
            var key = group.Keys[value.Slot];
            return key.Op == "column" ? key : null;
        }
        Resolved Rewrite(Resolved value) => value.Op == "column" ? Output(value.Slot)! : value with { Args = value.Args.Select(Rewrite).ToArray() };
        var pushed = new List<Resolved>(); var residual = new List<Resolved>();
        foreach (var term in PredicatePlan.Conjuncts(filter))
        {
            var slots = PredicatePlan.Slots(term);
            if (PredicatePlan.Safe(term) && (!(body.Distinct || body.Group is not null || body.Windows is not null) || PredicatePlan.PreservesEquality(term)) && slots.Count > 0 && slots.All(slot => Output(slot) is not null)) pushed.Add(Rewrite(term));
            else residual.Add(term);
        }
        return (PredicatePlan.Combine(pushed), PredicatePlan.Combine(residual));
    }
}
