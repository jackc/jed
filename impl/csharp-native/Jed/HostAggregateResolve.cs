namespace Jed;

/// <summary>Host aggregate resolution (extensibility.md §4.2.3): a host function's matching, after
/// the built-in aggregates are tried.</summary>
internal static class HostAggregateResolve
{
    internal sealed record Call(HostAggregate Aggregate, Resolved[] Arguments);

    internal static bool HasDefinition(Expression expression) =>
        expression.Declarations?.Definitions.OfType<CatalogAggregate>().Any(item => item.Name == expression.Text) == true ||
        expression.Context?.Environment?.EngineAggregates.Any(item => item.Name == expression.Text) == true;
    private static IEnumerable<CatalogAggregate> Definitions(Expression expression) =>
        (expression.Context?.Environment?.EngineAggregates ?? []).Concat((expression.Declarations?.Definitions ?? []).OfType<CatalogAggregate>())
            .Where(item => item.Name == expression.Text && item.Direct is null);
    internal static Expression? EngineCall(Expression expression)
    {
        var args = expression.Args is [{ Op: "star" }] ? [] : expression.Args;
        var options = Definitions(expression).Where(item => item.Kernel is not null && item.Arguments.Length == args.Length).ToArray();
        if (options.Length == 0) return null;
        if (expression.Args.Length == 0) throw new SqlException(SqlStates.WrongObjectType, "zero-argument aggregate requires *");
        var catalog = expression.Declarations ?? new Catalog { BoundEnvironment = expression.Context?.Environment };
        var raw = args.Select(HostGenericResolve.Operand).ToArray();
        foreach (var option in options)
        {
            var kernel = EngineKernel.Find(option.Kernel!);
            var converted = args.ToArray();
            var match = true;
            for (var i = 0; i < args.Length; i++)
            {
                if (kernel.Arguments[i].Polymorphic != "") continue;
                var type = DefinitionFunctions.Spec(catalog, option.Arguments[i]).Type;
                if (raw[i] is not null && type != raw[i]) { match = false; break; }
                if (type.Host is { } host && kernel.Arguments[i].Classes.Length != 0)
                {
                    var operand = Jed.Resolve.Expr(args[i], type);
                    converted[i] = new("bound", "", [], Binding: new("carrier", HostCarrier.Type(host.Class), default, [operand]));
                }
            }
            if (!match) continue;
            expression.Context?.DefinitionUses?.Add(option.Key);
            return expression with { Text = kernel.Builtin == "count_star" ? "count" : kernel.Builtin, Args = args.Length == 0 ? expression.Args : converted };
        }
        return null;
    }
    private static IEnumerable<HostAggregate> OrderedCandidates(Expression expression, int arity)
    {
        foreach (var host in expression.Context?.Environment?.Aggregates ?? [])
            if (host.Name == expression.Text && host.DirectArguments is { } direct && direct.Count + host.Arguments.Count == arity)
                yield return host;
        foreach (var item in (expression.Declarations?.Definitions ?? []).OfType<CatalogAggregate>())
            if (item.Name == expression.Text && item.Direct is not null && item.Arguments.Length == arity)
                yield return AggregateDefinitions.Bind(expression.Declarations!, item, context: expression.Context);
    }
    internal static AggregatePlan? Ordered(Expression expression, Func<Expression, Expression> rewrite)
    {
        var order = expression.AggregateOrder ?? [];
        var directArgs = expression.Args.Where(arg => arg.Op != "star").ToArray();
        foreach (var candidate in OrderedCandidates(expression, directArgs.Length + order.Length))
        {
            if (candidate.DirectArguments!.Count != directArgs.Length) continue;
            var aggregate = candidate.Specialize?.Invoke(HostGenericResolve.Operand(order[0].Expression) ?? SqlType.Text) ?? candidate;
            Resolved Convert(Expression arg, SqlType target)
            {
                var value = Jed.Resolve.Expr(arg, target);
                if (value.Type == target) return value;
                if (HostFunctionResolve.Coercion(arg, value, target) is null)
                    throw new SqlException(SqlStates.UndefinedFunction, "no matching ordered-set aggregate");
                return HostCasts.Reconcile(value, target);
            }
            var direct = directArgs.Select((arg, i) => Convert(rewrite(arg), aggregate.DirectArguments![i])).ToArray();
            var keys = order.Select((key, i) => new SortPlan(Convert(key.Expression, aggregate.Arguments[i]), key.Descending, key.NullsFirst ?? key.Descending)).ToArray();
            foreach (var key in keys) { Jed.Resolve.RequireOrderable(key.Expression.Type); CollationRules.Require(key.Expression, true); }
            var filter = expression.Predicate is null ? null : Jed.Resolve.Expr(expression.Predicate);
            if (filter is not null && !filter.Type.IsBooleanContext()) throw Errors.Type("aggregate FILTER requires boolean");
            if (aggregate.Definition is { } definition) expression.Context?.DefinitionUses?.Add(definition.Key);
            return new AggregatePlan(expression.Text, keys[0].Expression, aggregate.Result, false, filter,
                keys.Skip(1).Select(key => key.Expression).ToArray(), keys, Direct: direct) { Host = aggregate };
        }
        if (OrderedCandidates(expression, directArgs.Length + order.Length).Any())
            throw new SqlException(SqlStates.UndefinedFunction, "ordered-set direct argument count mismatch");
        return null;
    }
    private static IEnumerable<HostAggregate> Candidates(Expression expression, int count)
    {
        foreach (var host in expression.Context?.Environment?.Aggregates ?? [])
            if (host.Name == expression.Text && host.Arguments.Count == count && host.DirectArguments is null)
                yield return host.Specialize?.Invoke(HostGenericResolve.Operand(expression.Args[0]) ?? SqlType.Text) ?? host;
        foreach (var item in Definitions(expression))
        {
            if (item.Kernel is not null || item.Arguments.Length != count) continue;
            SqlType? element = null;
            if (item.Arguments.Any(arg => arg.StartsWith("any", StringComparison.Ordinal)))
            {
                element = HostGenericResolve.Operand(expression.Args[0]);
                if (element is null && item.Arguments[0].StartsWith("anycompatible", StringComparison.Ordinal)) element = SqlType.Text;
                if (element is null) throw Errors.Type("could not determine polymorphic input type");
            }
            yield return AggregateDefinitions.Bind(expression.Declarations!, item, element, expression.Context);
        }
    }
    internal static Call? Resolve(Expression expression)
    {
        if (OrderedCandidates(expression, expression.Args.Length).Any())
            throw new SqlException(SqlStates.WrongObjectType, "WITHIN GROUP is required for an ordered-set aggregate");
        if (expression.Args.Length == 0 || expression.Args is [{ Op: "star" }])
        {
            var zero = Candidates(expression, 0).FirstOrDefault();
            if (zero is null) return null;
            if (expression.Args.Length == 0) throw new SqlException(SqlStates.WrongObjectType, "zero-argument aggregate must use star");
            if (zero.Definition is { } zeroDef) expression.Context?.DefinitionUses?.Add(zeroDef.Key);
            return new(zero, []);
        }
        var candidates = Candidates(expression, expression.Args.Length).ToArray();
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
                int? cost = value.Type == slot ? 0 : HostRegistry.Find(value.Type, slot, HostCastContext.Implicit) is { } cast ? cast.Cost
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
        if (chosen.Definition is { } definition) expression.Context?.DefinitionUses?.Add(definition.Key);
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
