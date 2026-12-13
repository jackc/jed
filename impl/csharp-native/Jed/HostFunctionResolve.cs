namespace Jed;

internal static class HostFunctionResolve
{
    internal static Resolved Call(Expression expression, Func<Expression, Resolved> builtin)
    {
        if (expression.Declarations is { } catalog)
        {
            var definitions = catalog.Definitions.OfType<CatalogFunction>().Where(function => function.Name == expression.Text && function.Returns == 0)
                .Select(function => DefinitionFunctions.Bind(catalog, function, expression)).ToArray();
            if (definitions.Length != 0 && HostNotation.TryCall(expression, definitions) is { } call)
            {
                var masked = expression.Context?.Environment?.Functions.FirstOrDefault(item => item.Name == expression.Text &&
                    call.HostFunction is { } selectedFunction && item.Arguments.SequenceEqual(selectedFunction.Arguments));
                if (masked is not null)
                    return call with { HostFunction = masked, Type = masked.Result };
                if (FunctionCatalog.Facts.Any(fact => fact.Name == expression.Text))
                {
                    try
                    {
                        var builtinMatch = builtin(expression);
                        var inputValues = expression.Args.Select(arg => Resolve.Expr(arg)).ToArray();
                        if (ScoreBuiltin(expression, inputValues, builtinMatch) == 0) return builtinMatch;
                    }
                    catch (SqlException error) when (error.SqlState is SqlStates.UndefinedFunction or SqlStates.DatatypeMismatch) { }
                }
                if (call.HostFunction?.Definition is { } selected) expression.Context?.DefinitionUses?.Add(selected.Key);
                return call;
            }
        }
        var environment = expression.Context?.Environment;
        var overloads = environment?.Functions.Where(function => function.Name == expression.Text).ToArray() ?? [];
        if (overloads.Any(function => function.Parameters is not null))
            return HostNotation.TryCall(expression, overloads) ?? builtin(expression);
        var functions = overloads.Where(function => function.Arguments.Count == expression.Args.Length).ToArray();
        if (environment is { GenericFunctions.Count: > 0 })
        {
            foreach (var generic in environment.GenericFunctions)
            {
                if (generic.Name != expression.Text) continue;
                if (functions.Any(function => function.Arguments.SequenceEqual(expression.Args.Select(HostGenericResolve.Operand)))) break;
                if (HostGenericResolve.Call(expression, generic) is { } call) return call;
            }
        }
        if (functions.Length == 0 || expression.Args.Any(argument => argument.Op is "named" or "variadic")) return builtin(expression);
        var operands = expression.Args.Select(argument => Resolve.Expr(argument)).ToArray();
        if (operands.Any(argument => argument.Type == SqlType.Unknown) ||
            !functions.Any(function => function.Arguments.SequenceEqual(operands.Select(value => value.Type))) && expression.Args.Select((argument, index) => (argument, index)).Any(item => item.argument.Op == "text" && functions.Any(function => function.Arguments[item.index] != SqlType.Text && Resolve.ReadsStringLiteral(function.Arguments[item.index]))))
            return UnknownArguments(expression, functions, builtin);
        Resolved? native = null; SqlException? nativeError = null;
        try { native = builtin(expression); }
        catch (SqlException error) when (error.SqlState is SqlStates.UndefinedFunction or SqlStates.DatatypeMismatch) { nativeError = error; }
        var nativeScore = native is null ? int.MaxValue : ScoreBuiltin(expression, operands, native);
        if (nativeScore == 0) return native!;
        var candidates = new List<(HostFunction Function, int Score)>();
        foreach (var function in functions)
        {
            var score = 0;
            for (var i = 0; i < operands.Length; i++)
            {
                var cost = Coercion(expression.Args[i], operands[i], function.Arguments[i]);
                if (cost is null) { score = int.MaxValue; break; }
                score += cost.Value;
            }
            if (score < int.MaxValue) candidates.Add((function, score));
        }
        var best = candidates.Count == 0 ? int.MaxValue : candidates.Min(candidate => candidate.Score);
        if (native is not null && nativeScore <= best) return native;
        if (best == int.MaxValue) throw nativeError ?? new SqlException(SqlStates.UndefinedFunction, "no matching host function");
        var winners = expression.Context!.Environment!.Components.Winners(candidates, unknown: false);
        if (winners.Count != 1) throw new SqlException(SqlStates.AmbiguousFunction, "ambiguous host function");
        var chosen = winners[0];
        for (var i = 0; i < operands.Length; i++)
        {
            var target = chosen.Arguments[i];
            if (expression.Args[i].Op is "integer" or "decimal" && target != SqlType.Decimal)
                operands[i] = Resolve.Expr(expression.Args[i], target);
            else if (operands[i].Type != target) operands[i] = HostRegistry.Find(operands[i].Type, target, HostCastContext.Implicit) is { } cast ? HostCasts.Node(cast, operands[i]) : new("promote", target, default, [operands[i]]);
        }
        return new("host", chosen.Result, default, operands, chosen.Name, HostFunction: chosen);
    }
    // host-types.md §6.2, functions.md §9.1: unknown arguments (a bare string literal, NULL, an
    // untyped $N) fill any slot; several host candidates narrow by category, then preference.
    private static Resolved UnknownArguments(Expression expression, HostFunction[] functions, Func<Expression, Resolved> builtin)
    {
        static bool IsUnknown(Expression argument) => argument.Op is "text" or "null" or "parameter";
        SqlException? nativeError = null;
        try { return builtin(expression); }
        catch (SqlException error) when (error.SqlState is SqlStates.UndefinedFunction or SqlStates.DatatypeMismatch) { nativeError = error; }
        var raw = expression.Args.Select(argument => IsUnknown(argument) ? null : Resolve.Expr(argument)).ToArray();
        var scored = new List<(HostFunction Function, int Score)>();
        foreach (var function in functions)
        {
            var score = 0;
            for (var i = 0; i < raw.Length && score < int.MaxValue; i++)
            {
                if (raw[i] is null) continue;
                var cost = raw[i]!.Type == function.Arguments[i] ? 0 : HostRegistry.Find(raw[i]!.Type, function.Arguments[i], HostCastContext.Implicit) is { } cast ? cast.Cost
                    : raw[i]!.Type.IsHost || function.Arguments[i].IsHost ? null : Coercion(expression.Args[i], raw[i]!, function.Arguments[i]);
                score = cost is null ? int.MaxValue : score + cost.Value;
            }
            if (score < int.MaxValue) scored.Add((function, score));
        }
        if (scored.Count == 0) throw nativeError!;
        var winners = expression.Context!.Environment!.Components.Winners(scored, unknown: true);
        for (var position = 0; position < raw.Length && winners.Count > 1; position++)
        {
            if (raw[position] is not null) continue;
            var categories = winners.Select(function => SqlTypes.Fact(function.Arguments[position]).Category).Distinct().ToArray();
            var category = categories.Contains('S') ? 'S' : categories.Length == 1 ? categories[0]
                : throw new SqlException(SqlStates.AmbiguousFunction, $"function {expression.Text} is not unique");
            winners = winners.Where(function => SqlTypes.Fact(function.Arguments[position]).Category == category).ToList();
            if (winners.Any(function => SqlTypes.Fact(function.Arguments[position]).Preferred))
                winners = winners.Where(function => SqlTypes.Fact(function.Arguments[position]).Preferred).ToList();
        }
        if (winners.Count != 1) throw new SqlException(SqlStates.AmbiguousFunction, $"function {expression.Text} is not unique");
        var chosen = winners[0];
        var operands = new Resolved[raw.Length];
        for (var i = 0; i < raw.Length; i++)
        {
            var target = chosen.Arguments[i];
            operands[i] = raw[i] is null || expression.Args[i].Op is "integer" or "decimal" && target != SqlType.Decimal ? Resolve.Expr(expression.Args[i], target)
                : raw[i]!.Type == target ? raw[i]! : HostRegistry.Find(raw[i]!.Type, target, HostCastContext.Implicit) is { } cast ? HostCasts.Node(cast, raw[i]!)
                : new("promote", target, default, [raw[i]!]);
        }
        return new("host", chosen.Result, default, operands, chosen.Name, HostFunction: chosen);
    }
    internal static int? Coercion(Expression syntax, Resolved value, SqlType target)
    {
        if (value.Type == target) return 0;
        if (HostRegistry.Find(value.Type, target, HostCastContext.Implicit) is { } implicitCast) return implicitCast.Cost;
        if (value.Type.IsHost || target.IsHost) return null;
        var literal = syntax.Op == "integer" ? "integer_literal" : syntax.Op == "decimal" ? "decimal_literal" : null;
        var scores = ArgCoercionFacts.Rows.Where(row => row.To == target && (row.From == value.Type.Name() || row.From == literal)).Select(row => row.Cost).ToArray();
        if (scores.Length == 0) return null;
        if (literal is not null && target != SqlType.Decimal)
        {
            try { _ = Resolve.Expr(syntax, target); }
            catch (SqlException error) when (error.SqlState == SqlStates.NumericValueOutOfRange) { return null; }
        }
        return scores.Min();
    }
    private static int ScoreBuiltin(Expression syntax, Resolved[] initial, Resolved native)
    {
        var score = 0;
        for (var i = 0; i < initial.Length; i++)
        {
            if (native.Function is { Families.Length: > 0 } fact && FunctionResolve.Matches(initial[i].Type, fact.Families[Math.Min(i, fact.Families.Length - 1)])) continue;
            if (i >= native.Args.Length) return 0;
            var cost = Coercion(syntax.Args[i], initial[i], native.Args[i].Type);
            if (cost is null) return 1000; // Existing bare-string fallback follows numeric/host candidates.
            score += cost.Value;
        }
        return score;
    }
}
