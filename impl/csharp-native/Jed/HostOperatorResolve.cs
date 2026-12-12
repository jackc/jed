namespace Jed;

/// <summary>Host operator resolution (extensibility.md §4.2.2, host-types.md §6).</summary>
internal static partial class HostOperatorResolve
{
    /// <summary>Whether the built-in resolution of <paramref name="symbol"/> accepts (left, right).</summary>
    internal static bool BuiltinAccepts(string symbol, SqlType left, SqlType right)
    {
        if (left.IsHost || right.IsHost || Lexer.GenericOperator(symbol)) return false;
        try
        {
            var expression = new Expression(symbol, symbol, [Typed(left), Typed(right)]);
            _ = Resolve.Expr(expression);
            return true;
        }
        catch (SqlException) { return false; }
    }
    private static Expression Typed(SqlType type) => new("cast", "", [new("null", "", [])], Type: new TypeSpec(type));
}

internal static partial class HostOperatorResolve
{
    private static bool Unknown(Expression syntax) => syntax.Op is "text" or "null" or "parameter";

    internal static Resolved Prefix(Expression expression, string symbol, Resolved? argument)
    {
        var syntax = expression.Args[0];
        var candidates = (expression.Context?.Environment?.Hosts.Operators ?? [])
            .Where(op => op.Symbol == symbol && op.Left == SqlType.Unknown)
            .Select(op => (Operator: op, Cost: Cost(syntax, argument, op.Right)))
            .Where(item => item.Cost is not null).Select(item => (item.Operator, item.Cost!.Value)).ToList();
        if (candidates.Count == 0)
            throw new SqlException(SqlStates.UndefinedFunction, $"operator does not exist: {symbol} {argument?.Type.Name() ?? "unknown"}");
        var winners = expression.Context!.Environment!.Components.Winners(candidates, argument is null);
        if (winners.Count > 1) throw Ambiguous(expression);
        var chosen = winners[0];
        var operand = Convert(syntax, argument, chosen.Right);
        return new("host", chosen.Function.Result, default, [operand], chosen.Function.Name, HostFunction: chosen.Function) { HostOperator = symbol };
    }

    /// <summary>Resolves a binary symbol with host operators registered for it, or null to leave it
    /// to the built-in resolution alone (extensibility.md §4.2.2).</summary>
    internal static Resolved? TryResolve(Expression expression, Func<Expression, Resolved> builtin)
    {
        var generic = Lexer.GenericOperator(expression.Op);
        var predicate = FunctionCatalog.HostPredicates.Contains(expression.Op);
        if (expression.Args.Length != 2 || !generic && !predicate && !FunctionCatalog.OverloadableOperators.Contains(expression.Op)) return null;
        var operators = expression.Context?.Environment?.Hosts.Operators.Where(op => op.Symbol == expression.Op && op.Left != SqlType.Unknown).ToArray() ?? [];
        if (operators.Length == 0)
        {
            if (generic || expression.Op == "~~") throw NoOperator(expression, Resolve.Expr(expression.Args[0]), Resolve.Expr(expression.Args[1]));
            return null;
        }
        var raw = expression.Args.Select(argument => Unknown(argument) ? null : Resolve.Expr(argument)).ToArray();
        // Do not bind a nested operator again after probing an overload. Literals and
        // container constructors still need the selected operator's type hints.
        Resolved Builtin() => builtin(expression with
        {
            Args = expression.Args.Select((arg, i) => Resolve.Adaptable(arg) ? arg : new Expression("bound", "", [], Binding: raw[i])).ToArray()
        });
        if (predicate)
        {
            if (raw.Any(value => value?.Type.IsHost == true) && Host(expression, operators, raw) is { } match)
                return match;
            if (expression.Op == "~~") throw NoOperator(expression, raw[0], raw[1]);
            return Builtin();
        }
        if (raw.Any(value => value is not null && value.Type.IsHost) || generic)
            return Host(expression, operators, raw) ?? throw NoOperator(expression, raw[0], raw[1]);
        // host-types.md §6.2: with every operand unknown the built-in operators are candidates too.
        if (raw.All(value => value is null)) return Host(expression, operators, raw) ?? Builtin();
        SqlException failure;
        try { return Builtin(); }
        catch (SqlException error) { failure = error; }
        if (Host(expression, operators, raw) is { } resolved) return resolved;
        System.Runtime.ExceptionServices.ExceptionDispatchInfo.Throw(failure);
        return null;
    }
    private static SqlException NoOperator(Expression expression, Resolved? left, Resolved? right) =>
        new(SqlStates.UndefinedFunction, $"operator does not exist: {left?.Type.Name() ?? "unknown"} {expression.Op} {right?.Type.Name() ?? "unknown"}");

    private static int? Cost(Expression syntax, Resolved? value, SqlType slot)
    {
        if (value is null) return 0;
        if (value.Type == slot) return 0;
        if (HostRegistry.Find(value.Type, slot, HostCastContext.Implicit) is not null) return 10;
        if (value.Type.IsHost || slot.IsHost) return null;
        return HostFunctionResolve.Coercion(syntax, value, slot);
    }

    private static Resolved? Host(Expression expression, HostOperator[] operators, Resolved?[] raw)
    {
        var scored = new List<(HostOperator Operator, int Score)>();
        foreach (var candidate in operators)
        {
            var left = Cost(expression.Args[0], raw[0], candidate.Left);
            var right = Cost(expression.Args[1], raw[1], candidate.Right);
            if (left is null || right is null) continue;
            scored.Add((candidate, left.Value + right.Value));
        }
        if (scored.Count == 0) return null;
        if (raw.All(value => value is null) && !Lexer.GenericOperator(expression.Op))
            throw new SqlException(SqlStates.AmbiguousFunction, $"operator is not unique: unknown {expression.Op} unknown");
        var winners = expression.Context!.Environment!.Components.Winners(scored, raw.Any(value => value is null));
        // One unknown operand assumes the other's type in the winning component.
        if (raw.Count(value => value is null) == 1)
        {
            var known = (raw[0] ?? raw[1])!.Type;
            if (winners.FirstOrDefault(op => op.Left == known && op.Right == known) is { } same) winners = [same];
        }
        if (winners.Count > 1 && raw.Any(value => value is null))
            for (var position = 0; position < 2 && winners.Count > 1; position++)
            {
                if (raw[position] is not null) continue;
                SqlType Slot(HostOperator op) => position == 0 ? op.Left : op.Right;
                var categories = winners.Select(op => SqlTypes.Fact(Slot(op)).Category).Distinct().ToArray();
                var category = categories.Contains('S') ? 'S' : categories.Length == 1 ? categories[0]
                    : throw Ambiguous(expression);
                winners = winners.Where(op => SqlTypes.Fact(Slot(op)).Category == category).ToList();
                if (winners.Any(op => SqlTypes.Fact(Slot(op)).Preferred)) winners = winners.Where(op => SqlTypes.Fact(Slot(op)).Preferred).ToList();
            }
        if (winners.Count != 1) throw Ambiguous(expression);
        var chosen = winners[0];
        var operands = new[] { Convert(expression.Args[0], raw[0], chosen.Left), Convert(expression.Args[1], raw[1], chosen.Right) };
        return new("host", chosen.Function.Result, default, operands, chosen.Function.Name, HostFunction: chosen.Function) { HostOperator = expression.Op, OperatorFacts = chosen };
    }
    private static SqlException Ambiguous(Expression expression) =>
        new(SqlStates.AmbiguousFunction, $"operator is not unique: {expression.Op}");
    private static Resolved Convert(Expression syntax, Resolved? value, SqlType slot)
    {
        if (value is null) return Resolve.Expr(syntax, slot);
        if (value.Type == slot) return value;
        if (HostRegistry.Find(value.Type, slot, HostCastContext.Implicit) is { } cast) return HostCasts.Node(cast, value);
        if (syntax.Op is "integer" or "decimal" && slot != SqlType.Decimal) return Resolve.Expr(syntax, slot);
        return new("promote", slot, default, [value]);
    }
}
