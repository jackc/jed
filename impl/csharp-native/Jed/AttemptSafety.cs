namespace Jed;

// cost.md §6.1: a lane attempt may run an uncorrelated subquery whose body has no volatile
// built-in, host function or precompiled regex; a discarded attempt forgets its result.
internal static class AttemptSafety
{
    private static readonly HashSet<string> Known = FunctionCatalog.Facts.Select(fact => fact.Name).ToHashSet(StringComparer.Ordinal);
    private static readonly HashSet<string> Volatile = FunctionCatalog.Facts.Where(fact => fact.Volatility == "volatile").Select(fact => fact.Name).ToHashSet(StringComparer.Ordinal);

    internal static bool Safe(SelectSyntax query)
    {
        foreach (var item in query.Items) if (!Safe(item.Expression)) return false;
        foreach (var expression in new[] { query.Filter, query.Having, query.LimitExpression, query.OffsetExpression }) if (!Safe(expression)) return false;
        foreach (var expression in (query.GroupBy ?? []).Concat(query.DistinctOn ?? [])) if (!Safe(expression)) return false;
        foreach (var key in query.Order ?? []) if (!Safe(key.Expression)) return false;
        foreach (var window in query.Windows?.Values.AsEnumerable() ?? [])
            if (window.Partition.Any(key => !Safe(key)) || window.Order.Any(key => !Safe(key.Expression))) return false;
        foreach (var cte in query.With ?? []) if (cte.Mutation is not null || !Safe(cte.Query)) return false;
        return Safe(query.Relation);
    }
    private static bool Safe(RelationSyntax? relation) => relation switch
    {
        null or TableRelation => true,
        GroupedRelation grouped => Safe(grouped.Source),
        LateralRelation lateral => Safe(lateral.Source),
        AliasedRelation aliased => Safe(aliased.Source),
        SetRelation set => Safe(set.Left) && Safe(set.Right),
        ValuesRelation values => values.Values.All(row => row.All(Safe)),
        FunctionRelation function => Safe(function.Function),
        DerivedRelation derived => Safe(derived.Query),
        JoinedRelation joined => Safe(joined.Left) && Safe(joined.Right) && Safe(joined.On),
        _ => false
    };
    private static bool Safe(Expression? expression)
    {
        if (expression is null) return true;
        if (expression.Op is "~" or "~*" or "!~" or "!~*" or "similar" or "not_similar") return false;
        if (expression.Op is "call" or "call_distinct" && (!Known.Contains(expression.Text) || Volatile.Contains(expression.Text) || expression.Text.StartsWith("regexp_", StringComparison.Ordinal))) return false;
        if (expression.Query is { } query && !Safe(query)) return false;
        if (expression.Predicate is { } predicate && !Safe(predicate)) return false;
        foreach (var key in expression.AggregateOrder ?? []) if (!Safe(key.Expression)) return false;
        if (expression.Window is { } window && (window.Partition.Any(key => !Safe(key)) || window.Order.Any(key => !Safe(key.Expression)))) return false;
        return expression.Args.All(Safe);
    }
}
