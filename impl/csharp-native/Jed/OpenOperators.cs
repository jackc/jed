namespace Jed;

internal static class OpenOperators
{
    internal static bool TryResolve(Expression expression, Resolved left, Resolved right, out Resolved result)
    {
        result = null!;
        if (expression.Op is not ("||" or "@>" or "<@" or "&&" or "-|-" or "<<" or ">>" or "&<" or "&>" or "+" or "-" or "*")) return false;
        if (expression.Op == "||" && (left.Type.Kind == SqlKind.Array || right.Type.Kind == SqlKind.Array))
        {
            var name = left.Type.Kind == SqlKind.Array && right.Type.Kind == SqlKind.Array || left.Type.Kind == SqlKind.Array && right.Type == SqlType.Unknown || right.Type.Kind == SqlKind.Array && left.Type == SqlType.Unknown ? "array_cat" : left.Type.Kind == SqlKind.Array ? "array_append" : "array_prepend";
            var matched = OpenResolve.TryCall(expression with { Op = "call", Text = name, Args = [new("bound", "", [], Binding: left), new("bound", "", [], Binding: right)] }, out result);
            if (matched) result = result with { ArrayOperator = true };
            return matched;
        }
        if (left.Type.Kind == SqlKind.Range || right.Type.Kind == SqlKind.Range)
        {
            var range = left.Type.Kind == SqlKind.Range ? left.Type : right.Type;
            if (expression.Op is "+" or "-" or "*")
            {
                if (left.Type == SqlType.Unknown) left = new("constant", range, SqlValue.Null(range), []);
                if (right.Type == SqlType.Unknown) right = new("constant", range, SqlValue.Null(range), []);
                if (left.Type != range || right.Type != range) throw new SqlException(SqlStates.UndefinedFunction, "range operands must have the same type");
                result = new("range_set", range, default, [left, right], expression.Op); return true;
            }
            if (expression.Op is not ("@>" or "<@" or "&&" or "-|-" or "<<" or ">>" or "&<" or "&>")) return false;
            var elementRight = expression.Op == "@>" && right.Type.Kind != SqlKind.Range;
            var elementLeft = expression.Op == "<@" && left.Type.Kind != SqlKind.Range;
            left = Resolve.Adapt(expression.Args[0], left, elementLeft ? range.Element! : range);
            right = Resolve.Adapt(expression.Args[1], right, elementRight ? range.Element! : range);
            if (elementRight ? Resolve.Common(right.Type, range.Element!) != range.Element : right.Type != range && right.Type != SqlType.Unknown) throw Errors.Type("incompatible range operand");
            if (elementLeft ? Resolve.Common(left.Type, range.Element!) != range.Element : left.Type != range && left.Type != SqlType.Unknown) throw Errors.Type("incompatible range operand");
            result = new("open_predicate", SqlType.Boolean, default, [left, right], expression.Op); return true;
        }
        if (expression.Op is "@>" or "<@" or "&&")
        {
            if (left.Type.Kind != SqlKind.Array || right.Type.Kind != SqlKind.Array || left.Type != right.Type) throw new SqlException(SqlStates.UndefinedFunction, "array operands must have the same type");
            result = new("open_predicate", SqlType.Boolean, default, [left, right], expression.Op); return true;
        }
        return false;
    }
    internal static Resolved Quantified(Expression expression)
    {
        static bool BareElements(Expression value) => value.Op == "array" && value.Args.Length != 0 && value.Args.All(element => element.Op is "text" or "null" or "parameter" || BareElements(element)) && value.Args.Any(element => element.Op != "null");
        var hint = expression.Args[1].Parameter is not null || expression.Args[1].Op == "text" ? Resolve.Expr(expression.Args[0]).Type : SqlType.Unknown;
        // types.md §5: the bare string elements of an ARRAY[…] beside a string-read type take that type.
        if (hint == SqlType.Unknown && BareElements(expression.Args[1]) && Resolve.Expr(expression.Args[0]).Type is var left && Resolve.AdaptsBareLiteral(left)) hint = left;
        // params.md: parameter elements of an ARRAY[…] take the left operand's type, as `= ANY($1)` does.
        static bool ParameterElements(Expression value) => value.Op == "array" && value.Args.Length != 0 &&
            value.Args.All(element => element.Parameter is not null || element.Op == "null" || ParameterElements(element)) && value.Args.Any(element => element.Op != "null");
        if (hint == SqlType.Unknown && ParameterElements(expression.Args[1])) hint = Resolve.Expr(expression.Args[0]).Type;
        var array = Resolve.Expr(expression.Args[1], hint == SqlType.Unknown ? SqlType.Unknown : SqlType.Array(hint));
        if (array.Type.Kind != SqlKind.Array) throw new SqlException("42809", "ANY/ALL requires an array");
        var standalone = expression.Args[0].Op is "integer" or "decimal" or "row";
        var operand = Resolve.Expr(expression.Args[0], standalone ? SqlType.Unknown : array.Type.Element);
        if (operand.Type.Kind == SqlKind.Composite && array.Type.Element is { Kind: SqlKind.Composite } record)
        {
            CheckRecord(expression.Args[0], operand.Type, record);
            // Give an exact row the named element identity for GIN term encoding.
            if (operand.Op == "row" && record.Identity != "record") operand = operand with { Type = record };
        }
        if (array.Type.Element!.Kind is SqlKind.Json or SqlKind.Jsonpath)
            throw new SqlException(SqlStates.UndefinedFunction, "quantified operands are not comparable");
        SqlType common;
        // gin.md §4.6: an anonymous record against a composite element compares field by field.
        if (operand.Type.Kind == SqlKind.Composite && operand.Type.Identity == "record" && array.Type.Element is { Kind: SqlKind.Composite } element &&
            element.Identity != "record")
            return new("quantified", SqlType.Boolean, default, [operand, array], expression.Text);
        try { common = Resolve.Common(operand.Type, array.Type.Element!); }
        catch (SqlException error) when (error.SqlState == SqlStates.DatatypeMismatch) { throw new SqlException(SqlStates.UndefinedFunction, "quantified operands are not comparable"); }
        // host-types.md §5.2: the array's elements convert to the left operand's type, element-wise.
        if ((operand.Type.IsHost || array.Type.Element!.IsHost) && common.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range))
        {
            operand = HostCasts.Reconcile(operand, common);
            if (array.Type.Element != common) array = new("host_array_cast", SqlType.Array(common), default, [array]);
        }
        return new("quantified", SqlType.Boolean, default, [operand, array], expression.Text);
    }
    // composite.md §5: record comparison compares exact field types. An
    // uncast literal in a record constructor has no independently declared type.
    internal static void CheckRecord(Expression syntax, SqlType left, SqlType right)
    {
        if (left.Fields.Count != right.Fields.Count ||
            !left.Fields.Select(field => field.Type).SequenceEqual(right.Fields.Select(field => field.Type)) ||
            syntax.Op == "row" && syntax.Args.Any(arg => arg.Op is "text" or "null"))
            throw Errors.Type("cannot compare dissimilar column types");
    }
    internal static SqlValue QuantifiedValue(string text, SqlValue left, SqlValue right, Meter meter, CollationDerivation? collation = null)
    {
        if (right.IsNull) return SqlValue.Null(SqlType.Boolean);
        return QuantifiedValues(text, left, right.AsArray().Values, meter, collation);
    }
    internal static SqlValue QuantifiedValues(string text, SqlValue left, IEnumerable<SqlValue> values, Meter meter, CollationDerivation? collation = null)
    {
        var split = text.IndexOf(' '); var operation = text[..split]; var all = text[(split + 1)..] == "all"; var unknown = false;
        foreach (var element in values)
        {
            meter.Charge(Costs.OperatorEval); meter.Guard();
            if (left.IsNull || element.IsNull) { unknown = true; continue; }
            SqlValue comparison;
            if (left.Type.Kind == SqlKind.Composite && left.Type.Identity == "record") comparison = OpenExpression.Compare(operation, left, element);
            else
            {
                // Quantified comparisons are inside this node: each visited
                // element pays the comparison unit; byte scans are charged only
                // by standalone scalar comparison nodes. Decimal and named
                // collation work retain their own size-based contracts.
                var innerMeter = left.Type == SqlType.Decimal || element.Type == SqlType.Decimal || collation?.Table is not null ? meter : null;
                var order = operation is "=" or "<>" or "!=" ? Evaluate.Compare(left, element, left.Type == SqlType.Decimal || element.Type == SqlType.Decimal ? meter : null) : CollationRules.Compare(left, element, collation, innerMeter);
                comparison = SqlValue.Boolean(operation switch { "=" => order == 0, "<>" or "!=" => order != 0, "<" => order < 0, "<=" => order <= 0, ">" => order > 0, ">=" => order >= 0, _ => throw Errors.Type("invalid quantified comparison") });
            }
            if (comparison.IsNull) unknown = true;
            else if (comparison.AsBoolean() != all) return SqlValue.Boolean(!all);
        }
        return unknown ? SqlValue.Null(SqlType.Boolean) : SqlValue.Boolean(all);
    }
}
