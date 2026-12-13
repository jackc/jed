namespace Jed;

// Plan-time constant folding (planner.md §3.7). An admitted node whose every
// operand is a constant of the fold domain is evaluated once by the ordinary
// evaluator under a fresh 10,000-unit meter and replaced by its value. A failed
// evaluation, or a value outside the domain, leaves the node as written, so its
// error surfaces only where execution reaches it. AND/OR then drop a constant
// operand that cannot change the result. The pass reads no row, parameter,
// session setting, clock, entropy or catalog state.
internal static class ConstantFold
{
    internal const long CostLimit = 10000;
    [ThreadStatic] private static Session? foldSession;
    [ThreadStatic] private static UnicodeData? foldUnicode;
    // The handle's immutable casing tables (planner.md §3.7), as the statement's meter carries them.
    internal static readonly AsyncLocal<UnicodeData?> Unicode = new();

    internal static Resolved? Fold(Resolved? expression) => expression is null ? null : Node(expression);

    private static Resolved Node(Resolved expression)
    {
        if (expression.Args.Length != 0)
        {
            Resolved[]? args = null;
            for (var i = 0; i < expression.Args.Length; i++)
            {
                var folded = Node(expression.Args[i]);
                if (ReferenceEquals(folded, expression.Args[i])) continue;
                args ??= (Resolved[])expression.Args.Clone();
                args[i] = folded;
            }
            if (args is not null) expression = expression with { Args = args };
        }
        if (expression.Op == "json_sql") return JsonDefaults(expression);
        // planner.md §3.7: these operators only read UTC microseconds, even
        // though conversion and rendering of instants may consult the session.
        var instants = expression.Op is "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" or "distinct" or "not_distinct" or "-"
            && expression.Args.Length == 2 && expression.Args.All(arg => arg.Type == SqlType.Timestamptz &&
                arg is { Op: "constant", ParameterIndex: 0, ParameterUnbound: false, BoundSource: false });
        if (!instants && !Admitted(expression)) return expression;
        if ((instants || expression.Args.All(Operand)) && !ClockCast(expression) && Evaluate(expression) is { } value
            && (expression.Function is null && expression.Op is not ("host" or "||") || OpenValue.PayloadBytes(value) <= MaxCallBytes))
            return new Resolved("constant", expression.Type, value, [], Collation: expression.Collation);
        return PruneArms(Connective(expression));
    }
    // planner.md §3.7: the largest folded function-call value, in payload bytes.
    private const long MaxCallBytes = 1024;
    // Text → date / timestamp / interval parses the clock-relative specials (date.md §6).
    private static bool ClockCast(Resolved expression) => expression.Op is "cast" or "promote" &&
        expression.Args[0].Type.Kind is SqlKind.Text or SqlKind.Bpchar or SqlKind.Unknown && expression.Type.Kind is SqlKind.Date or SqlKind.Timestamp or SqlKind.Interval;

    // planner.md §3.7 CASE and COALESCE arm pruning; a decimal node widens integer results and stays as written.
    private static Resolved PruneArms(Resolved expression)
    {
        if (expression.Type == SqlType.Decimal) return expression;
        if (expression.Op == "case")
        {
            var kept = new List<Resolved>(); var otherwise = expression.Args[^1];
            for (var i = 0; i < expression.Args.Length - 1; i += 2)
            {
                var condition = expression.Args[i];
                if (Literal(condition) && (condition.Constant.IsNull || condition.Type == SqlType.Boolean && !condition.Constant.AsBoolean())) continue;
                if (Literal(condition) && condition.Type == SqlType.Boolean && condition.Constant.AsBoolean()) { otherwise = expression.Args[i + 1]; break; }
                kept.Add(condition); kept.Add(expression.Args[i + 1]);
            }
            if (kept.Count == 0) return otherwise.Type == expression.Type ? otherwise : expression;
            if (kept.Count == expression.Args.Length - 1 && ReferenceEquals(otherwise, expression.Args[^1])) return expression;
            return expression with { Args = [.. kept, otherwise] };
        }
        if (expression.Op == "coalesce")
        {
            var kept = new List<Resolved>();
            foreach (var argument in expression.Args)
            {
                if (Literal(argument) && argument.Constant.IsNull) continue;
                kept.Add(argument);
                if (Literal(argument)) break;
            }
            if (kept.Count == 0) return new Resolved("constant", expression.Type, SqlValue.Null(expression.Type), [], Collation: expression.Collation);
            if (kept.Count == 1) return kept[0].Type == expression.Type ? kept[0] : expression;
            return kept.Count == expression.Args.Length ? expression : expression with { Args = kept.ToArray() };
        }
        return expression;
    }

    private static SqlValue? Evaluate(Resolved expression)
    {
        try
        {
            var unicode = Unicode.Value;
            if (foldSession is null || !ReferenceEquals(foldUnicode, unicode)) { foldSession = new Session(new SessionOptions { UnicodeData = unicode }); foldUnicode = unicode; }
            var meter = new Meter(foldSession, CostLimit, CancellationToken.None);
            var value = Jed.Evaluate.Expr(expression, meter);
            if (meter.ReservedScalar) return null;
            if (value.IsNull) return SqlValue.Null(expression.Type);
            return InDomain(value) ? value : (SqlValue?)null;
        }
        catch (SqlException) { return null; }
        catch (InvalidOperationException) { return null; }
        catch (ArithmeticException) { return null; }
    }

    // A SQL/JSON DEFAULT behavior is cast to the RETURNING type; that cast of a
    // constant folds like any other cast.
    private static Resolved JsonDefaults(Resolved expression)
    {
        if (expression.Json is not { } spec || expression.Target is null) return expression;
        Resolved[]? args = null;
        foreach (var index in new[] { spec.EmptyIndex, spec.ErrorIndex })
        {
            if (index < 0 || index >= expression.Args.Length) continue;
            var argument = (args ?? expression.Args)[index];
            if (!Literal(argument) || argument.Type == expression.Type || argument.Type.Kind is SqlKind.Boolean or SqlKind.Jsonb or SqlKind.Json) continue;
            if (expression.Type.Kind is SqlKind.Array or SqlKind.Composite or SqlKind.Range) continue;
            if (Evaluate(new Resolved("cast", expression.Type, default, [argument], Target: expression.Target)) is not { } value) continue;
            args ??= (Resolved[])expression.Args.Clone();
            args[index] = new Resolved("constant", expression.Type, value, []);
        }
        return args is null ? expression : expression with { Args = args };
    }

    private static Resolved Connective(Resolved expression)
    {
        if (expression.Op is not ("and" or "or")) return expression;
        var decides = expression.Op == "or"; // TRUE decides OR, FALSE decides AND
        if (BooleanConstant(expression.Args[0]) is { } left)
            return left == decides ? new Resolved("constant", SqlType.Boolean, SqlValue.Boolean(decides), []) : expression.Args[1];
        if (BooleanConstant(expression.Args[1]) is { } right && right != decides) return expression.Args[0];
        return expression;
    }

    private static bool? BooleanConstant(Resolved expression) =>
        Literal(expression) && expression.Type == SqlType.Boolean && !expression.Constant.IsNull ? expression.Constant.AsBoolean() : null;

    private static bool Admitted(Resolved expression) => expression.Op switch
    {
        // An array cast (from or to a container) is never folded.
        "cast" or "promote" => expression.Type.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range) &&
            expression.Args[0].Type.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range) &&
            expression.Type.Host?.Codec?.SessionInput != true && expression.Args[0].Type.Host?.Codec?.SessionInput != true,
        "float_widen" or "neg" or "not" or "and" or "or" or "is_null" or "is_not_null" or "distinct" or "not_distinct" or
            "case" or "coalesce" or "greatest" or "least" or "array" or "like" or "ilike" or "not_like" or "not_ilike" => true,
        "+" or "-" or "*" or "/" or "%" => Scalar(expression.Type) && expression.Type.Kind is not (SqlKind.Text or SqlKind.Bpchar or SqlKind.Bytea) && expression.Args.All(arg => Scalar(arg.Type)),
        "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" => true,
        // planner.md §3.7: host code declared immutable (a call, an operator, a registered cast).
        "host" => expression.HostFunction is { Volatility: FunctionVolatility.Immutable },
        "||" => expression.Type == SqlType.Text || expression.Type == SqlType.Bytea,
        "call" when expression.Text == "date_trunc" => expression.Type != SqlType.Timestamptz,
        "call" when expression.Text is "div" or "gcd" or "lcm" or "width_bucket" => true,
        _ when expression.ArrayOperator || expression.Regex is not null || expression.Similar is not null => false,
        _ => expression.Function is { Volatility: "immutable" } && expression.HostFunction is null
    };

    // A constant operand: a literal of the fold domain, seen through an explicit COLLATE.
    private static bool Operand(Resolved expression) => expression.Op == "collate" ? Operand(expression.Args[0]) : Literal(expression);

    private static bool Literal(Resolved expression) => expression.Op == "constant" && expression.ParameterIndex == 0 &&
        !expression.ParameterUnbound && !expression.BoundSource && !expression.SessionDependent && (expression.Constant.IsNull || InDomain(expression.Constant));

    private static bool Scalar(SqlType type) => type.Host is { } host ? host.Unavailable is null && host.Codec?.SessionInput != true : type.Kind is SqlKind.Unknown or SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or SqlKind.Boolean or
        SqlKind.Text or SqlKind.Decimal or SqlKind.Bytea or SqlKind.Uuid or SqlKind.F32 or SqlKind.F64 or
        SqlKind.Date or SqlKind.Timestamp or SqlKind.Interval;

    private static bool InDomain(SqlValue value)
    {
        if (value.IsNull) return true;
        if (value.Type.Kind == SqlKind.Array)
            return value.Type.Element is { } element && element.Kind != SqlKind.Array && Scalar(element) &&
                value.AsArray().Values.All(item => item.IsNull || item.Type.Kind != SqlKind.Array && Scalar(item.Type));
        return value.Type.Kind != SqlKind.Unknown && Scalar(value.Type);
    }
}
