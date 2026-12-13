namespace Jed;

// Align named arguments before ranking overloads. Omitted defaults take no
// part in the score and bind only once the selected signature is known.
internal static class HostNotation
{
    private sealed record Candidate(HostFunction Function, Expression?[] Arguments, int Score, bool Expanded);
    [ThreadStatic] private static int recursion;
    internal static Resolved? TryCall(Expression call, HostFunction[] functions)
    {
        if (call.Args.Any(arg => arg.Op == "star")) return null;
        var named = false; var labels = new HashSet<string>(StringComparer.Ordinal);
        foreach (var argument in call.Args)
        {
            if (argument.Op == "named")
            {
                named = true;
                if (!labels.Add(argument.Text)) throw Errors.Syntax("duplicate argument name");
            }
            else if (named) throw Errors.Syntax("positional argument follows named argument");
        }
        var candidates = new List<Candidate>();
        foreach (var function in functions)
        {
            var candidate = Match(call, function);
            if (candidate is not null) candidates.Add(candidate);
        }
        if (candidates.Count == 0) return null;
        var best = candidates.Min(item => (item.Score, item.Expanded));
        var winners = candidates.Where(item => (item.Score, item.Expanded) == best).ToArray();
        if (winners.Length != 1) throw new SqlException(SqlStates.AmbiguousFunction, "function call is ambiguous");
        var selected = winners[0]; var chosen = selected.Function;
        var operands = new Resolved[selected.Arguments.Length];
        if (recursion >= 64) throw new SqlException(SqlStates.ProgramLimitExceeded, "function default nesting limit");
        recursion++;
        try
        {
            for (var i = 0; i < operands.Length; i++)
            {
                var arg = selected.Arguments[i];
                if (arg is null)
                {
                    var parsed = Parser.ParseExpression(chosen.Parameters![i].Default!);
                    arg = Resolve.BindTypes(parsed, call.Declarations ?? new Catalog(), call.Context);
                }
                var target = chosen.Arguments[i];
                var value = Resolve.Expr(arg, target);
                operands[i] = value.Type == target ? value :
                    Resolve.HostRegistryOf(call).Cast(value.Type, target, HostCastContext.Implicit) is { } cast ? HostCasts.Node(cast, value)
                    : new("promote", target, default, [value]);
            }
        }
        finally { recursion--; }
        return new("host", chosen.Result, default, operands, chosen.Name, HostFunction: chosen);
    }

    private static Candidate? Match(Expression call, HostFunction function)
    {
        var parameters = function.Parameters;
        var args = new Expression?[function.Arguments.Count];
        var variadic = parameters is [.., { Variadic: true }];
        var expanded = variadic && !call.Args.Any(arg => arg.Op == "variadic");
        if (!expanded && call.Args.Length > args.Length || expanded && call.Args.Length < args.Length) return null;
        var score = 0;
        for (var i = 0; i < call.Args.Length; i++)
        {
            var arg = call.Args[i]; var slot = i;
            if (arg.Op == "named")
            {
                if (parameters is null) return null;
                slot = Array.FindIndex(parameters, item => item.Name == arg.Text);
                if (slot < 0 || expanded && slot == args.Length - 1) return null;
                arg = arg.Args[0];
            }
            else if (arg.Op == "variadic")
            {
                if (!variadic || i != args.Length - 1) return null;
                arg = arg.Args[0];
            }
            if (expanded && slot >= args.Length - 1)
            {
                args[^1] = new("array", "", call.Args.Skip(i).ToArray(), Context: call.Context);
                break;
            }
            if (slot >= args.Length || args[slot] is not null) return null;
            args[slot] = arg;
        }
        for (var i = 0; i < args.Length; i++)
        {
            if (args[i] is not { } arg)
            {
                if (parameters?[i].Default is null) return null;
                continue;
            }
            var target = function.Arguments[i];
            if (arg.Op == "text") { score += target == SqlType.Text ? 0 : 1; continue; }
            if (arg.Op is "null" or "parameter") continue;
            var value = Resolve.Expr(arg);
            if (value.Type == SqlType.Unknown) continue;
            if (target.Kind == SqlKind.Array && value.Type.Kind == SqlKind.Array && value.Type.Element!.IsInteger() && target.Element!.IsInteger())
            {
                if (expanded)
                {
                    foreach (var item in arg.Args)
                    {
                        if (item.Op == "null") continue;
                        if (HostFunctionResolve.Coercion(item, Resolve.Expr(item), target.Element!) is not { } itemScore) return null;
                        score += itemScore;
                    }
                }
                continue;
            }
            var cost = Resolve.HostRegistryOf(call).Cast(value.Type, target, HostCastContext.Implicit)?.Cost ??
                HostFunctionResolve.Coercion(arg, value, target);
            if (cost is null) return null;
            score += cost.Value;
        }
        return new(function, args, score, expanded);
    }
}
