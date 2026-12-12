namespace Jed;

/// <summary>Host aggregate resolution (extensibility.md §4.2.3): a host function's matching, after
/// the built-in aggregates are tried.</summary>
internal static class HostAggregateResolve
{
    internal sealed record Call(HostAggregate Aggregate, Resolved[] Arguments);

    internal static Call? Resolve(Expression expression)
    {
        if (expression.Args.Length == 0 || expression.Args is [{ Op: "star" }])
        {
            var zero = expression.Context?.Environment?.Aggregates.FirstOrDefault(item => item.Name == expression.Text && item.Arguments.Count == 0);
            if (zero is null) return null;
            if (expression.Args.Length == 0) throw new SqlException(SqlStates.WrongObjectType, "zero-argument aggregate must use star");
            return new(zero, []);
        }
        var candidates = expression.Context?.Environment?.Aggregates.Where(aggregate => aggregate.Name == expression.Text && aggregate.Arguments.Count == expression.Args.Length).ToArray() ?? [];
        if (candidates.Length == 0 || expression.Args.Any(argument => argument.Op is "star" or "named" or "variadic")) return null;
        static bool IsUnknown(Expression argument) => argument.Op is "text" or "null" or "parameter";
        var raw = expression.Args.Select(argument => IsUnknown(argument) ? null : Jed.Resolve.Expr(argument)).ToArray();
        // The built-in aggregate wins over built-in argument types.
        if (AggregateResolve.IsBuiltinPlainAggregate(expression.Text) && raw.All(value => value is null || !Hosted(value.Type))) return null;
        var scored = new List<(HostAggregate Aggregate, int Score)>();
        foreach (var candidate in candidates)
        {
            var score = 0;
            for (var i = 0; i < raw.Length && score < int.MaxValue; i++)
            {
                if (raw[i] is not { } value) continue;
                var slot = candidate.Arguments[i];
                int? cost = value.Type == slot ? 0 : HostRegistry.Find(value.Type, slot, HostCastContext.Implicit) is not null ? 10
                    : value.Type.IsHost || slot.IsHost ? null : HostFunctionResolve.Coercion(expression.Args[i], value, slot);
                score = cost is null ? int.MaxValue : score + cost.Value;
            }
            if (score < int.MaxValue) scored.Add((candidate, score));
        }
        if (scored.Count == 0)
        {
            if (AggregateResolve.IsBuiltinPlainAggregate(expression.Text)) return null;
            throw new SqlException(SqlStates.UndefinedFunction, $"function {expression.Text} does not exist");
        }
        var winners = expression.Context!.Environment!.Components.Winners(scored, raw.Any(value => value is null));
        for (var position = 0; position < raw.Length && winners.Count > 1; position++)
        {
            if (raw[position] is not null) continue;
            var categories = winners.Select(aggregate => SqlTypes.Fact(aggregate.Arguments[position]).Category).Distinct().ToArray();
            var category = categories.Contains('S') ? 'S' : categories.Length == 1 ? categories[0]
                : throw new SqlException(SqlStates.AmbiguousFunction, $"function {expression.Text} is not unique");
            winners = winners.Where(aggregate => SqlTypes.Fact(aggregate.Arguments[position]).Category == category).ToList();
            if (winners.Any(aggregate => SqlTypes.Fact(aggregate.Arguments[position]).Preferred))
                winners = winners.Where(aggregate => SqlTypes.Fact(aggregate.Arguments[position]).Preferred).ToList();
        }
        if (winners.Count != 1) throw new SqlException(SqlStates.AmbiguousFunction, $"function {expression.Text} is not unique");
        var chosen = winners[0];
        var arguments = new Resolved[raw.Length];
        for (var i = 0; i < raw.Length; i++)
        {
            var slot = chosen.Arguments[i];
            arguments[i] = raw[i] is null || expression.Args[i].Op is "integer" or "decimal" && slot != SqlType.Decimal ? Jed.Resolve.Expr(expression.Args[i], slot)
                : HostCasts.Reconcile(raw[i]!, slot);
        }
        return new(chosen, arguments);
    }
    private static bool Hosted(SqlType type) => type.IsHost || type.Element is { } element && Hosted(element);
}
