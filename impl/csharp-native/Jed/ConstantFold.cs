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
        if (!Admitted(expression)) return expression;
        if (expression.Args.All(Operand) && Evaluate(expression) is { } value)
            return new Resolved("constant", expression.Type, value, [], Collation: expression.Collation);
        return Connective(expression);
    }

    private static SqlValue? Evaluate(Resolved expression)
    {
        try
        {
            foldSession ??= new Session(new SessionOptions());
            var meter = new Meter(foldSession, CostLimit, CancellationToken.None);
            var value = Jed.Evaluate.Expr(expression, meter);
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
            expression.Args[0].Type.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range),
        "float_widen" or "neg" or "not" or "and" or "or" or "is_null" or "is_not_null" or "distinct" or "not_distinct" or
            "case" or "coalesce" or "greatest" or "least" or "array" => true,
        "+" or "-" or "*" or "/" or "%" => expression.Type.IsNumeric() && expression.Args.All(arg => arg.Type.IsNumeric() || arg.Type == SqlType.Unknown),
        "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" => true,
        _ => false
    };

    // A constant operand: a literal of the fold domain, seen through an explicit COLLATE.
    private static bool Operand(Resolved expression) => expression.Op == "collate" ? Operand(expression.Args[0]) : Literal(expression);

    private static bool Literal(Resolved expression) => expression.Op == "constant" && expression.ParameterIndex == 0 &&
        !expression.ParameterUnbound && !expression.BoundSource && !expression.SessionDependent && (expression.Constant.IsNull || InDomain(expression.Constant));

    private static bool Scalar(SqlType type) => type.Kind is SqlKind.Unknown or SqlKind.I16 or SqlKind.I32 or SqlKind.I64 or SqlKind.Boolean or
        SqlKind.Text or SqlKind.Decimal or SqlKind.Bytea or SqlKind.Uuid or SqlKind.F32 or SqlKind.F64;

    private static bool InDomain(SqlValue value)
    {
        if (value.IsNull) return true;
        if (value.Type.Kind == SqlKind.Array)
            return value.Type.Element is { } element && element.Kind != SqlKind.Array && Scalar(element) &&
                value.AsArray().Values.All(item => item.IsNull || item.Type.Kind != SqlKind.Array && Scalar(item.Type));
        return value.Type.Kind != SqlKind.Unknown && Scalar(value.Type);
    }
}
