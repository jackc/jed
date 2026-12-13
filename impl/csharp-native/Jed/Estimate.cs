namespace Jed;

internal static partial class Estimate
{
    internal static long Add(long a, long b) => a > long.MaxValue - b ? long.MaxValue : a + b;
    internal static long Multiply(long a, long b) => b != 0 && a > long.MaxValue / b ? long.MaxValue : a * b;
    // estimator.md §8.3: pass the first row of the requested key run
    // through the usual filtered prefix estimate. A missing run exhausts the scan.
    internal static long DistinctPull(long rows, long survivors, long groups, long needed, bool filtered)
    {
        if (needed == 0) return 0;
        if (needed > groups) return rows;
        return LimitPull(rows, survivors, Add(1, Scale(needed - 1, survivors, groups)), filtered);
    }
    // estimator.md §8.3: the rows a stream pulls to emit T of S survivors spread over N rows.
    internal static long LimitPull(long rows, long survivors, long needed, bool filtered)
    {
        if (!filtered) return Math.Min(rows, needed);
        if (survivors < needed) return rows;
        var numerator = (Int128)needed * Add(rows, 1); var denominator = (Int128)Add(survivors, 1);
        return (long)Int128.Min(rows, (numerator + denominator - 1) / denominator);
    }
    // estimator.md §7: canonically equal literals de-duplicate. An interval literal is its
    // fields, not its span, so '3 days' and '72:00:00' stay two entries.
    private static string LiteralIdentity(SqlValue value) => !value.IsNull && value.Type.Kind == SqlKind.Interval
        ? $"interval:{value.AsInterval().Months}:{value.AsInterval().Days}:{value.AsInterval().Micros}" : GroupExecution.Identity([value]);
    internal static long Scale(long count, long numerator, long denominator)
    {
        var value = (Int128)count * numerator;
        return (long)Int128.Min(long.MaxValue, (value + denominator - 1) / denominator);
    }
    internal static long Fraction(long count, string name)
    {
        var fact = PlannerFacts.Selectivities.First(item => item.Name == name);
        return Scale(count, fact.Numerator, fact.Denominator);
    }
    internal static long Rows(long count, Resolved? predicate)
    {
        if (count == 0 || predicate is null) return count;
        if (Contradiction.Proves(predicate)) return 0;
        if (predicate.Op == "constant" && !predicate.ParameterUnbound) return predicate.Constant.IsNull || predicate.Type == SqlType.Boolean && !predicate.Constant.AsBoolean() ? 0 : count;
        if (predicate.Op == "and")
        {
            var terms = PredicatePlan.Conjuncts(predicate).ToArray(); var used = new bool[terms.Length];
            for (var i = 0; i < terms.Length; i++)
            {
                if (used[i]) continue;
                var paired = false;
                if (RangeOperand(terms[i]) is { } first)
                    for (var j = i + 1; j < terms.Length; j++)
                        if (!used[j] && RangeOperand(terms[j]) is { } second && first.Lower != second.Lower && Resolve.Equivalent(first.Value, second.Value))
                        { used[j] = true; paired = true; break; }
                count = paired ? Fraction(count, "paired_range") : Rows(count, terms[i]);
            }
            return count;
        }
        if (predicate.Op == "or")
        {
            var left = Rows(count, predicate.Args[0]); var right = Rows(count, predicate.Args[1]);
            return Math.Min(count, Add(left, right));
        }
        if (predicate.Op == "in_list")
        {
            var seen = new HashSet<string>(StringComparer.Ordinal); long rows = 0;
            foreach (var value in predicate.Args.Skip(1))
            {
                if (value.Op == "constant" && !value.ParameterUnbound && value.Constant.IsNull) continue;
                var identity = value.ParameterIndex > 0 ? "$" + value.ParameterIndex : value.Op == "constant" ? LiteralIdentity(value.Constant) : null;
                if (identity is null || seen.Add(identity)) rows = Math.Min(count, Add(rows, Fraction(count, "equality")));
            }
            return rows;
        }
        if (predicate.Op == "not" && predicate.Args[0].Op == "in_list" &&
            predicate.Args[0].Args.Skip(1).Any(value => value.Op == "constant" && !value.ParameterUnbound && value.Constant.IsNull)) return 0;
        if (ArrayMembership(predicate, out var elements, out var complement, out var nullArray))
        {
            if (nullArray || complement && elements.Any(value => value.Op == "constant" && !value.ParameterUnbound && value.Constant.IsNull)) return 0;
            long rows = 0;
            foreach (var element in elements)
                if (element.Op != "constant" || element.ParameterUnbound || !element.Constant.IsNull)
                    rows = Math.Min(count, Add(rows, Fraction(count, "equality")));
            return complement ? count - rows : rows;
        }
        if (predicate.Op is "=" or "<>" or "<" or "<=" or ">" or ">=" && predicate.Args.Any(arg => arg.Op == "constant" && !arg.ParameterUnbound && arg.Constant.IsNull)) return 0;
        return predicate.Op switch
        {
            "=" => Fraction(count, "equality"), "<>" or "!=" => count - Fraction(count, "equality"),
            "<" or "<=" or ">" or ">=" => Fraction(count, "inequality"),
            "is_null" => Fraction(count, "null_test"), "is_not_null" => count - Fraction(count, "null_test"),
            "like" or "ilike" or "~" or "~*" or "similar" => Fraction(count, "match"),
            "!~" or "!~*" => count - Fraction(count, "match"),
            "regex" => predicate.Text.StartsWith('!') ? count - Fraction(count, "match") : Fraction(count, "match"),
            "not" => count - Rows(count, predicate.Args[0]),
            "host" when predicate.OperatorFacts is { } facts => Fraction(count, facts.Selectivity switch
            {
                HostSelectivity.Match => "match", HostSelectivity.Matching => "matching", HostSelectivity.Equality => "equality", HostSelectivity.Inequality => "inequality", _ => "opaque"
            }),
            "column" when predicate.Type == SqlType.Boolean => Fraction(count, "boolean"),
            _ => Fraction(count, "opaque")
        };
    }
    internal static bool ArrayMembership(Resolved predicate, out Resolved[] elements, out bool complement, out bool nullArray)
    {
        elements = []; complement = false; nullArray = false;
        if (predicate.Op is "in_init" or "quantified_init")
        {
            if (predicate.Op == "quantified_init" && predicate.Text is not ("= any" or "<> all")) return false;
            complement = predicate.Op == "in_init" ? predicate.Text == "not" : predicate.Text == "<> all";
            var cell = predicate.Subquery!;
            // estimator.md §7: before it runs, an uncorrelated scalar membership subquery has
            // default_array_elements unknown entries, NOT IN included.
            if (!cell.Initialized && (cell.IsCorrelated || predicate.Args[0].Type.Kind == SqlKind.Composite && predicate.Args[0].Op == "row")) return false;
            elements = cell.Initialized ? cell.Values.Select(value => new Resolved("constant", value.Type, value, [])).ToArray() :
                Enumerable.Repeat(new Resolved("constant", predicate.Args[0].Type, default, [], ParameterUnbound: true), (int)PlannerFacts.ArrayElements).ToArray();
            return true;
        }
        if (predicate.Op != "quantified" || predicate.Text is not ("= any" or "<> all")) return false;
        complement = predicate.Text == "<> all";
        var array = predicate.Args[1];
        static bool Unknown(Resolved value) => value.ParameterUnbound || value.Op == "outer" ||
            value.Op is "cast" or "promote" && Unknown(value.Args[0]);
        static bool NullLiteral(Resolved value) => value.Op == "constant" && !value.ParameterUnbound && value.Constant.IsNull ||
            value.Op is "cast" or "promote" && NullLiteral(value.Args[0]);
        if (array.Op == "array" && array.Text != "nested")
        {
            var items = new List<Resolved>();
            foreach (var argument in array.Args)
            {
                if (Unknown(argument)) items.Add(new("constant", array.Type.Element!, default, [], ParameterUnbound: true));
                else if (argument.Op == "constant") items.Add(argument);
                else if (NullLiteral(argument)) items.Add(new("constant", argument.Type, SqlValue.Null(argument.Type), []));
                else return false;
            }
            elements = items.ToArray(); return true;
        }
        if (Unknown(array))
        {
            elements = Enumerable.Repeat(new Resolved("constant", array.Type.Element!, default, [], ParameterUnbound: true), (int)PlannerFacts.ArrayElements).ToArray();
            return true;
        }
        // planner.md §3.7: an array cast is never folded, so it is no plan-time array.
        if (array.Op == "cast" || !GinQuery.Value(array, out var arrayValue) || arrayValue.Type.Kind != SqlKind.Array) return false;
        nullArray = arrayValue.IsNull;
        if (!nullArray) elements = arrayValue.AsArray().Values.Select(item => new Resolved("constant", item.Type, item, [])).ToArray();
        return true;
    }
    private static (Resolved Value, bool Lower)? RangeOperand(Resolved predicate)
    {
        if (predicate.Op is not ("<" or "<=" or ">" or ">=") || predicate.Args.Length != 2) return null;
        var left = predicate.Args[0]; var right = predicate.Args[1]; var lower = predicate.Op is ">" or ">=";
        if (left.Op == "constant") { (left, right) = (right, left); lower = !lower; }
        return right.Op == "constant" && left.Op != "constant" ? (left, lower) : null;
    }
    internal static long Pages(long nodes, int height, long rows, Resolved? predicate, bool unique = false)
    {
        if (rows == 0 || nodes == 0) return 0;
        return unique ? height : Math.Clamp(Rows(nodes, predicate), height, nodes);
    }

}
