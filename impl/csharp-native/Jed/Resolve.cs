using System.Globalization;

namespace Jed;

internal sealed record Resolved(string Op, SqlType Type, SqlValue Constant, Resolved[] Args, string Text = "", TypeSpec? Target = null, FunctionFact? Function = null, int Slot = -1, SubqueryCell? Subquery = null, OuterBinding? Outer = null, Resolved[]? GrowthOperands = null, JsonSqlSpec? Json = null, CollationDerivation? Collation = null, RegexCall? Regex = null, SimilarCall? Similar = null, bool ArrayArguments = false, bool SessionDependent = false, int ParameterIndex = 0, bool ParameterUnbound = false, bool BoundSource = false, HostFunction? HostFunction = null)
{
    // types.md §5: a constant read from a bare string literal, which a common-type site adapts.
    internal bool BareLiteral { get; init; }
    // host-types.md §5.2: a "host" call that is a registered cast (EXPLAIN renders it as a cast).
    internal bool HostCast { get; init; }
    // extensibility.md §4.2.2: the symbol a "host" call was resolved from, when it is an operator.
    internal string? HostOperator { get; init; }
    internal HostOperator? OperatorFacts { get; init; }
    // host-types.md §2.5: the typmod of a host-typed column reference or typmod cast.
    internal int? HostTypmod { get; init; }
    internal bool ArrayOperator { get; init; }
    internal bool NeedsAsync { get; init; } = Op is "column" or "outer" or "correlated" or "in_correlated" or "quantified_correlated" or "in_init" or "quantified_init" || Args.Any(argument => argument.NeedsAsync);
}
internal sealed record Projection(Resolved Expression, string Name);
internal sealed record SortPlan(Resolved Expression, bool Descending, bool NullsFirst)
{
    internal int? OutputIndex { get; init; }
    internal static int? Column(Resolved expression)
    {
        while (expression.Op == "collate") expression = expression.Args[0];
        return expression.Op == "column" ? expression.Slot : null;
    }
}
internal sealed record SelectPlan(Projection[] Projections, Resolved? Filter, long? Limit, long Offset, bool Empty,
    SortPlan[]? Order = null, bool Distinct = false, GroupPlan? Group = null, bool StreamDistinct = false, bool ChargeRows = true, WindowStage? Windows = null, bool WindowPrefix = false, bool AggregateLane = false, int DistinctOnCount = 0, ExplainStages? Observation = null, SortPlan[]? StreamDistinctOn = null, AccessPlan? Access = null, bool ColumnarProjection = false, SpillPolicy? Spill = null, bool ScanReverse = false, Func<ValueTask>? BeforeZeroLimit = null, bool AccessOrdering = false, PackedAggregateInput? PackedAggregate = null)
{
    // Runtime plan rewrites retain this identity; each invocation supplies its
    // own scoped read-ahead state, including nested/correlated invocations.
    internal object HostBatchIdentity { get; } = new();
    internal PackedSelectInput? PackedSelect { get; init; }
}
internal sealed record BoundColumn(string Name, SqlType Type, string? Qualifier = null, bool Hidden = false, OuterBinding? Outer = null, int Level = 0, Resolved? Projection = null, object? BaseSource = null, bool PrimaryKey = false, CollationDerivation? Collation = null,
    string? RowName = null, bool NotNull = false, bool NullExtended = false, bool WholeRow = true, bool ScalarRelation = false, bool RecursiveHidden = false, bool LateralForbidden = false)
{
    // types.md §5: the output column is a bare string literal (a set operation adapts it).
    internal Resolved? Literal { get; init; }
    // host-types.md §2.5: a host-type table column's typmod.
    internal int? Typmod { get; init; }
    // generated-columns.md §5: a virtual generated column, expanded wherever it binds.
    internal VirtualColumn? Virtual { get; init; }
}

internal static partial class Resolve
{
    internal static Resolved Constant(SqlValue value) => new("constant", value.Type, value, []);
    private static Resolved Node(string op, SqlType type, params Resolved[] args) => new(op, type, default, args);
    private static bool BareLeaves(Expression expression) => expression.Op is not ("array" or "row") ||
        expression.Args.All(arg => arg.Op is "integer" or "decimal" or "text" or "null" or "parameter" || arg.Op is "array" or "row" && BareLeaves(arg));
    internal static bool Adaptable(Expression expression) => expression.Op is "integer" or "decimal" or "text" or "null" or "array" or "row" or "parameter";

    internal static SelectPlan Select(SelectSyntax syntax, BoundColumn[]? columns = null)
    {
        syntax = QueryCounts.Resolve(syntax);
        columns ??= [];
        if (syntax.SetQuery && syntax.Order is { } setOrder)
            foreach (var key in setOrder)
            {
                var expression = key.Expression;
                while (expression.Op == "collate") expression = expression.Args[0];
                if (expression.Op == "name" && expression.Text.Contains('.')) throw new SqlException(SqlStates.UndefinedTable, "set result has no relation qualifier");
                if (expression.Op is not ("integer" or "name")) throw Errors.Unsupported("set ORDER BY requires result column names");
            }
        var expanded = new List<SelectItem>();
        foreach (var item in syntax.Items)
        {
if (item.Expression.Op == "field_star")
{
    if (item.Alias is not null) throw Errors.Syntax("record expansion cannot have an alias");
    var source = Bind(item.Expression.Args[0], columns);
    var type = Expr(source).Type;
    if (type.Kind != SqlKind.Composite) throw Errors.Type("record expansion requires a composite value");
    foreach (var field in type.Fields) expanded.Add(new(new("field", field.Name, [source]), field.Name));
    continue;
}
if (item.Expression.Op != "star") { expanded.Add(item); continue; }
if (item.Alias is not null) throw Errors.Syntax("star expansion cannot have an alias");
            if (columns.Length == 0) throw Errors.Syntax("SELECT * with no tables specified");
            if (item.Expression.Text.Length != 0 && !columns.Any(column => column.Outer is null && column.Qualifier == item.Expression.Text))
                throw new SqlException(SqlStates.UndefinedTable, "relation qualifier does not exist");
            for (var slot = 0; slot < columns.Length; slot++)
            {
                var column = columns[slot];
                if (column.Outer is null && !column.RecursiveHidden && (item.Expression.Text.Length == 0 ? !column.Hidden : item.Expression.Text == column.Qualifier))
                {
                    // host-types.md §9: expanding a column of an unavailable host type is XX002.
                    if (HostType.UnavailableIn(column.Type) is { } unavailable) throw unavailable.UnavailableError();
                }
                if (column.Outer is null && !column.RecursiveHidden && (item.Expression.Text.Length == 0 ? !column.Hidden : item.Expression.Text == column.Qualifier))
                    expanded.Add(new(new("bound", column.Name, [], Binding: column.Virtual is not null ? ExpandVirtual(columns, slot, item.Expression.Context) :
                        column.Projection is { } projection ? projection with { Collation = column.Collation } : new("column", column.Type, default, [], Slot: slot, Collation: column.Collation) { HostTypmod = column.Typmod }), null));
            }
        }
        syntax = syntax with { Items = expanded.Select(i => i with { Expression = Bind(i.Expression, columns) }).ToArray(),
            Filter = syntax.Filter is null ? null : Bind(syntax.Filter, columns) };
        syntax = WindowResolve.Expand(syntax, columns);
        var grouping = AggregateResolve.Prepare(syntax, columns);
        var windows = WindowResolve.Prepare(grouping.Syntax, columns, grouping.Plan);
        syntax = windows.Syntax;
        var projections = syntax.Items.Select(item => new Projection(ConstantFold.Fold(Expr(item.Expression))!, item.Alias ?? OutputName(item.Expression))).ToArray();
        var filter = syntax.Filter is null ? null : PredicatePlan.Order(ConstantFold.Fold(Expr(syntax.Filter)));
        if (filter is not null && !filter.Type.IsBooleanContext())
            throw Errors.Type("WHERE requires boolean");
        var order = (syntax.Order ?? []).Select(item =>
        {
            Resolved expression;
            if (item.Expression.Op == "integer")
            {
                if (!int.TryParse(item.Expression.Text, out var ordinal) || ordinal < 1 || ordinal > projections.Length)
                    throw new SqlException(SqlStates.InvalidColumnReference, "ORDER BY position outside select list");
                expression = projections[ordinal - 1].Expression;
            }
            else
            {
                var named = item.Expression.Op == "name" ? projections.Where(p => p.Name == item.Expression.Text).ToArray() : [];
                if (named.Length > 1 && named.Skip(1).Any(p => !Equivalent(p.Expression, named[0].Expression))) throw new SqlException(SqlStates.AmbiguousColumn, "ambiguous ORDER BY name");
                expression = named.Length > 0 ? named[0].Expression : Expr(Bind(item.Expression, columns));
            }
            RequireOrderable(expression.Type);
            CollationRules.Require(expression, true);
            return new SortPlan(expression, item.Descending, item.NullsFirst ?? item.Descending) { OutputIndex = item.OutputIndex };
        }).ToArray();
        if (syntax.Distinct && syntax.DistinctOn is null && order.Any(key => key.OutputIndex is null && !projections.Any(p => Equivalent(p.Expression, key.Expression))))
            throw new SqlException(SqlStates.InvalidColumnReference, "DISTINCT ORDER BY expression must appear in select list");
        var distinctOnCount = 0;
        if (syntax.DistinctOn is { } on) (order, distinctOnCount) = DistinctOnResolve.Prepare(on, order, projections, columns);
        if (syntax.Distinct && syntax.DistinctOn is null) foreach (var projection in projections) { RequireOrderable(projection.Expression.Type); CollationRules.Require(projection.Expression, true); }
        // planner.md §3.7: sort keys fold after resolution has matched them.
        order = order.Select(key => key with { Expression = ConstantFold.Fold(key.Expression)! }).ToArray();
        return new(projections, filter, syntax.Limit, syntax.Offset, filter is not null && EmptyFilter(filter), order, syntax.Distinct, grouping.Plan, ChargeRows: !syntax.SetQuery, Windows: windows.Stage, DistinctOnCount: distinctOnCount);
    }
    internal static bool NotComparable(SqlType type) => type.Host is { IsNotComparable: true } || type.Element is { } element && NotComparable(element) || type.Fields.Any(field => NotComparable(field.Type));
    internal static void RequireOrderable(SqlType type)
    {
        if (type.Kind is SqlKind.Json or SqlKind.Jsonpath) throw new SqlException(SqlStates.UndefinedFunction, "type has no ordering or equality operator");
        if (type.Host is { IsNotComparable: true }) throw new SqlException(SqlStates.UndefinedFunction, $"could not identify an equality operator for type {type.Name()}");
        if (type.Element is { } element) RequireOrderable(element);
        foreach (var field in type.Fields) RequireOrderable(field.Type);
    }
    internal static bool Equivalent(Resolved left, Resolved right) => left.Op == right.Op && left.Type == right.Type &&
        left.Slot == right.Slot && left.Outer == right.Outer && left.Collation == right.Collation &&
        (ReferenceEquals(left.Subquery, right.Subquery) || left.Op == "initplan" && left.Text.Length != 0 && left.Subquery is { IsCorrelated: false } && right.Subquery is { IsCorrelated: false }) &&
        left.Text == right.Text && (left.Op != "constant" || left.Constant.ToString() == right.Constant.ToString()) &&
        left.Args.Length == right.Args.Length && left.Args.Zip(right.Args).All(pair => Equivalent(pair.First, pair.Second));

    internal static Expression Bind(Expression expression, BoundColumn[] columns)
    {
        if (expression.Op == "name")
        {
            var dot = expression.Text.LastIndexOf('.');
            var name = dot < 0 ? expression.Text : expression.Text[(dot + 1)..];
            var qualifier = dot < 0 ? null : expression.Text[..dot];
            if (qualifier is not null)
            {
                var relations = columns.Where(column => column.Qualifier == qualifier).OrderBy(column => column.Level).ToArray();
                if (relations.Length != 0 && relations[0].LateralForbidden)
                    throw new SqlException(SqlStates.InvalidColumnReference, "LATERAL reference requires an inner or left join");
            }
            var matches = columns.Select((column, slot) => (column, slot)).Where(pair => pair.column.Name == name &&
                (qualifier is null ? !pair.column.Hidden : pair.column.Qualifier == qualifier)).ToArray();
            if (matches.Length > 0) { var level = matches.Min(match => match.column.Level); matches = matches.Where(match => match.column.Level == level).ToArray(); }
            if (qualifier is not null && !columns.Any(column => column.Qualifier == qualifier)) throw new SqlException(SqlStates.UndefinedTable, $"relation does not exist: {qualifier}");
            if (matches.Length == 0)
            {
                if (qualifier is null && WholeRow(expression, columns) is { } whole) return whole;
                throw new SqlException(SqlStates.UndefinedColumn, $"column does not exist: {expression.Text}");
            }
            if (matches[0].column.LateralForbidden) throw new SqlException(SqlStates.InvalidColumnReference, "LATERAL reference requires an inner or left join");
            if (matches.Length > 1) throw new SqlException(SqlStates.AmbiguousColumn, $"ambiguous column: {expression.Text}");
            var selected = matches[0];
            // host-types.md §9: a reference to a column of an unavailable host type is XX002.
            if (HostType.UnavailableIn(selected.column.Type) is { } unavailable) throw unavailable.UnavailableError();
            if (selected.column.Virtual is not null)
                return expression with { Op = "bound", Binding = ExpandVirtual(columns, selected.slot, expression.Context) };
            var binding = selected.column.Projection is { } projection ? projection with { Collation = selected.column.Collation } : (selected.column.Outer is { } outer
                ? new("outer", selected.column.Type, default, [], Outer: outer, Collation: selected.column.Collation)
                : new Resolved("column", selected.column.Type, default, [], Slot: selected.slot, Collation: selected.column.Collation) { HostTypmod = selected.column.Typmod });
            CaptureOuter(binding);
            return expression with { Op = "bound", Binding = binding };
        }
        // Missing generic operators are diagnosed after their own operands
        // bind, before binding the next operand of a lower-precedence operator.
        if (expression.Op == "prefix" || Lexer.GenericOperator(expression.Op))
        {
            var bound = expression with { Args = expression.Args.Select(arg => Bind(arg, columns)).ToArray() };
            if (HostRegistryOf(expression).Operators.Any(op => op.Symbol == (expression.Op == "prefix" ? expression.Text : expression.Op)) != true)
                _ = Expr(bound);
            return bound;
        }
        return expression with { Args = expression.Args.Select(arg => Bind(arg, columns)).ToArray(), Predicate = expression.Predicate is null ? null : Bind(expression.Predicate, columns), AggregateOrder = expression.AggregateOrder?.Select(order => order with { Expression = Bind(order.Expression, columns) }).ToArray() };
    }
    private static void CaptureOuter(Resolved expression)
    {
        if (expression.Outer is { } outer) outer.Frame.Reference(outer.Slot);
        foreach (var argument in expression.Args) CaptureOuter(argument);
    }

    private static string OutputName(Expression expression) => expression.Op switch
    {
        "call" or "field" or "whole_row" => expression.Text,
        "extract" => "extract",
        "case" when expression.Text.Length != 0 => expression.Text,
        "cast" or "subscript" => OutputName(expression.Args[0]),
        "name" or "bound" when expression.Text.Length != 0 => expression.Text.Split('.')[^1],
        _ => "?column?"
    };

    // planner.md §3: a literal FALSE/NULL conjunct proves the relation empty.
    // Resolve every operand before this rewrite so it cannot hide type errors.
    internal static bool EmptyFilter(Resolved expression) =>
        Contradiction.Proves(expression) ||
        expression.Op == "initplan" && expression.Subquery!.Initialized && (expression.Subquery.Value.IsNull || expression.Type == SqlType.Boolean && !expression.Subquery.Value.AsBoolean()) ||
        expression.Op == "in_init" && expression.Text != "not" && expression.Subquery!.Initialized && expression.Subquery.Values.Count == 0 ||
        expression.Op == "constant" && !expression.ParameterUnbound && (expression.Constant.IsNull || expression.Type == SqlType.Boolean && !expression.Constant.AsBoolean()) ||
        expression.Op == "and" && expression.Args.Any(EmptyFilter);

    internal static Resolved Expr(Expression expression, SqlType? hint = null)
    {
        if (expression.Declarations is not null || HostRegistry.Current.Value?.Overlay == true && expression.Context is not null)
            HostRegistry.Current.Value = HostRegistryOf(expression);
        var result = CollationRules.Derive(ExprCore(expression, hint));
        if (expression.Context?.DefinitionUses is { } used && expression.Declarations is { } declarations)
        {
            if (result.HostOperator is { } symbol && result.HostFunction is { } function)
                foreach (var op in declarations.Definitions.OfType<CatalogOperator>().Where(item => item.Symbol == symbol && item.Function == function.Name &&
                    DefinitionRegistry.OperandTypes(item).Select(type => declarations.ParseType(type).Type).SequenceEqual(function.Arguments))) used.Add(op.Key);
            if (result.HostCast && result.HostFunction is { } cast)
                foreach (var item in declarations.Definitions.OfType<CatalogCast>().Where(item => item.Function == cast.Name &&
                    declarations.ParseType(item.Source).Type == cast.Arguments[0] && declarations.ParseType(item.Target).Type == cast.Result)) used.Add(item.Key);
        }
        return result;
    }
    private static Resolved ExprCore(Expression expression, SqlType? hint)
    {
        hint ??= SqlType.Unknown;
        switch (expression.Op)
        {
            case "collate":
            {
                var value = Expr(expression.Args[0], hint == SqlType.Unknown ? SqlType.Text : hint);
                if (!CollationRules.Collatable(value.Type)) throw Errors.Type("COLLATE requires a collatable type");
                var table = expression.Text == "C" ? null : expression.Context?.Unicode?.Resolve(expression.Text) ?? throw new SqlException("42704", "collation does not exist: " + expression.Text);
                return new("collate", value.Type, default, [value], expression.Text, Collation: new(expression.Text, Explicit: true, Table: table));
            }
            case "parameter": return expression.Parameter?.Resolve(hint) ?? throw new SqlException(SqlStates.UndefinedParameter, "unbound parameter");
            case "at_time_zone":
            {
                var source = Expr(expression.Args[0]); var zone = TextSlot(Expr(expression.Args[1], SqlType.Text));
                if (source.Type.Kind is not (SqlKind.Timestamp or SqlKind.Timestamptz) || zone.Type != SqlType.Text) throw new SqlException(SqlStates.UndefinedFunction, "AT TIME ZONE requires timestamp and text");
                return new("at_time_zone", source.Type == SqlType.Timestamp ? SqlType.Timestamptz : SqlType.Timestamp, default, [source, zone]);
            }
            case "quantified": return OpenOperators.Quantified(expression);
            case "array": case "row": case "subscript": case "field": return OpenExpression.Resolve(expression, hint);
            case "whole_row": return new("row", expression.Binding!.Type, default, expression.Args.Select(arg => Expr(arg)).ToArray(), Text: "whole_row");
            case "initplan": case "bound": return expression.Binding!;
            case "quantified_subquery":
            {
                var input = Expr(expression.Args[0]); var values = Expr(expression.Args[1]);
                try { _ = Common(input.Type, values.Type); }
                catch (SqlException) { throw new SqlException(SqlStates.UndefinedFunction, "quantified operands are not comparable"); }
                var collation = CollationRules.Require(CollationRules.Merge(new[] { input, values }));
                return new(values.Subquery!.IsCorrelated ? "quantified_correlated" : "quantified_init", SqlType.Boolean, default, [input], expression.Text, Subquery: values.Subquery, Collation: collation);
            }
            case "in_subquery":
            {
                var input = Expr(expression.Args[0]); var values = Expr(expression.Args[1]);
                try { _ = Common(input.Type, values.Type); }
                catch (SqlException e) when (e.SqlState == SqlStates.DatatypeMismatch)
                { throw new SqlException(SqlStates.UndefinedFunction, "membership operands are not comparable"); }
                var collation = CollationRules.Require(CollationRules.Merge(new[] { input, values }));
                return new(values.Subquery!.IsCorrelated ? "in_correlated" : "in_init", SqlType.Boolean, default, [input], Text: expression.Text, Subquery: values.Subquery, Collation: collation);
            }
            case "json_sql": case "is_json": return JsonSql.Resolve(expression);
            case "extract":
            {
                var source = Expr(expression.Args[0]);
                TemporalFunctions.ValidateExtract(expression.Text, source.Type);
                return new("extract", SqlType.Decimal, default, [source], expression.Text);
            }
            case "integer":
                if (hint.IsFloat()) return Constant(SqlValue.Float(FloatValue.Parse(expression.Text, hint == SqlType.F32), hint));
                if (!long.TryParse(expression.Text, NumberStyles.AllowLeadingSign, CultureInfo.InvariantCulture, out var integer))
                    return Constant(SqlValue.Decimal(ExactDecimal.Parse(expression.Text)));
                return Constant(hint == SqlType.Decimal ? SqlValue.Decimal(ExactDecimal.FromInt64(integer)) :
                    SqlValue.Integer(integer, hint.IsInteger() ? hint : integer is >= int.MinValue and <= int.MaxValue ? SqlType.I32 : SqlType.I64));
            case "decimal": return Constant(hint.IsFloat() ? SqlValue.Float(FloatValue.Parse(expression.Text, hint == SqlType.F32), hint) : SqlValue.Decimal(ExactDecimal.Parse(expression.Text)));
            case "boolean": return Constant(SqlValue.Boolean(expression.Text == "true"));
            case "text":
                if (hint == SqlType.Date && TemporalText.IsClockDate(expression.Text)) return new("stable_date", SqlType.Date, default, [Constant(SqlValue.Text(expression.Text))]);
                return ReadsStringLiteral(hint) ? LiteralConstant(expression.Text, hint, expression.Context) : Constant(SqlValue.Text(expression.Text)) with { BareLiteral = true };
            case "null": return Constant(SqlValue.Null(hint));
            case "star": case "field_star": throw Errors.Syntax("star expansion is only valid in a SELECT list");
            case "name": throw new SqlException(SqlStates.UndefinedColumn, $"column does not exist: {expression.Text}");
            case "cast":
            {
                var castTarget = expression.Type ?? SqlTypes.ParseSpec(expression.Text, host: name => expression.Context?.Environment?.Hosts.Find(name));
                var castResult = CastExpression(expression);
                return castTarget.Plan is null ? castResult : new("domain", castResult.Type, default, [castResult], castTarget.Domain is null ? "" : "labeled", Target: castTarget);
            }
            case "ordered_aggregate": case "call": case "call_distinct":
                if (AggregateResolve.IsAggregate(expression)) throw new SqlException(SqlStates.GroupingError, "aggregate outside grouping context");
                if (expression.Args is [{ Op: "star" }]) FunctionResolve.RejectStar(expression);
                if (expression.Op == "call_distinct" || expression.Predicate is not null || expression.AggregateOrder is { Length: > 0 }) throw new SqlException(SqlStates.WrongObjectType, "scalar function cannot have aggregate decorations");
                return FunctionResolve.Call(expression);
            case "case":
            {
                var args = new Resolved[expression.Args.Length];
                var results = new List<Expression>();
                for (var i = 0; i < args.Length - 1; i += 2)
                {
                    args[i] = Expr(expression.Args[i]); BooleanOperand(args[i]); results.Add(expression.Args[i + 1]);
                }
                results.Add(expression.Args[^1]);
                // bpchar.md §5: CASE considers its ELSE result first.
                var rotated = Unify(results.Skip(results.Count - 1).Concat(results.Take(results.Count - 1)).ToArray(), adaptFloatLiterals: false, commonSite: true);
                var unified = rotated.Skip(1).Append(rotated[0]).ToArray();
                for (var i = 0; i < unified.Length - 1; i++) args[i * 2 + 1] = unified[i];
                args[^1] = unified[^1];
                return Node("case", unified[0].Type, args);
            }
            case "prefix":
                return HostOperatorResolve.Prefix(expression, expression.Text, OperatorUnknown(expression.Args[0]) ? null : Expr(expression.Args[0]));
            case "||": return HostOperatorResolve.TryResolve(expression, TextConcat.Resolve) ?? TextConcat.Resolve(expression);
            case "similar": return SimilarFunctions.Resolve(expression);
            case "~": case "~*": case "!~": case "!~*":
                return HostOperatorResolve.TryResolve(expression, RegexResolve.Binary) ?? RegexResolve.Binary(expression);
            case "in":
            {
                // bpchar.md §5: a bpchar x reads each text element as bpchar.
                var bpcharSubject = expression.Args.Length > 1 && Expr(expression.Args[0]).Type == SqlType.Bpchar;
                var comparisons = expression.Args.Skip(1).Select(argument => Expr(new("=", "", [expression.Args[0],
                    bpcharSubject && argument.Op is not ("text" or "null" or "parameter") && Expr(argument).Type == SqlType.Text ? new Expression("cast", "bpchar", [argument], Type: new TypeSpec(SqlType.Bpchar)) : argument]))).ToArray();
                if (comparisons.Length != 0 && comparisons[0].Args[0].Op is "column" or "constant" && comparisons.All(item => item.Op == "=" && item.Args[1].Op == "constant" && Equivalent(item.Args[0], comparisons[0].Args[0])))
                    return new("in_list", SqlType.Boolean, default, new[] { comparisons[0].Args[0] }.Concat(comparisons.Select(item => item.Args[1])).ToArray(), Collation: comparisons[0].Collation);
                Resolved? combined = null;
                foreach (var equal in comparisons)
                {
                    combined = combined is null ? equal : Node("or", SqlType.Boolean, combined, equal);
                }
                return combined ?? throw Errors.Syntax("empty IN list");
            }
            case "is_boolean":
            {
                var inner = Expr(expression.Args[0]); BooleanOperand(inner);
                return new("is_boolean", SqlType.Boolean, default, [inner], expression.Text);
            }
            case "neg": case "pos":
            {
                if (OperatorUnknown(expression.Args[0]))
                    throw new SqlException(SqlStates.AmbiguousFunction, $"operator is not unique: {(expression.Op == "neg" ? "-" : "+")} unknown");
                var inner = Expr(expression.Args[0], hint);
                if (expression.Op == "neg" && (inner.Type.IsHost || HostRegistryOf(expression).Operators.Any(op => op.Symbol == "-" && op.Left == SqlType.Unknown && op.Right == inner.Type))) return HostOperatorResolve.Prefix(expression, "-", inner);
                if (!inner.Type.IsNumeric() && inner.Type != SqlType.Interval && inner.Type != SqlType.Unknown) throw new SqlException(SqlStates.UndefinedFunction, "unary arithmetic requires numeric input");
                return expression.Op == "pos" ? inner : Node("neg", inner.Type, inner);
            }
            case "not":
            {
                var inner = Expr(expression.Args[0]);
                BooleanOperand(inner);
                return Node("not", SqlType.Boolean, inner) with { Text = expression.Text };
            }
            case "is_null": case "is_not_null":
                return Node(expression.Op, SqlType.Boolean, Expr(expression.Args[0]));
            case "and": case "or":
            {
                var left = Expr(expression.Args[0], SqlType.Boolean);
                var right = Expr(expression.Args[1], SqlType.Boolean);
                BooleanOperand(left); BooleanOperand(right);
                return Node(expression.Op, SqlType.Boolean, left, right);
            }
            default:
            {
                if (HostOperatorResolve.TryResolve(expression, BuiltinBinary) is { } hostOperator) return hostOperator;
                return BuiltinBinary(expression);
            }
        }
    }
    private static bool OperatorUnknown(Expression value) => value.Op is "null" or "text" || value.Op == "parameter" && (value.Parameter?.Type ?? SqlType.Unknown) == SqlType.Unknown;
    internal static Resolved FloatOperand(Resolved value) => value.Type == SqlType.F64 ? value
        : value.Type == SqlType.F32 ? Node("float_widen", SqlType.F64, value)
        : new Resolved("cast", SqlType.F64, default, [value], Target: new(SqlType.F64));
    private static Resolved BuiltinBinary(Expression expression)
    {
            {
                if (expression.Args.Length != 2) throw new SqlException(SqlStates.UndefinedFunction, "invalid operator arguments");
                if (expression.Op is "+" or "-" or "*" or "/" or "%" && expression.Args.All(OperatorUnknown))
                    throw new SqlException(SqlStates.AmbiguousFunction, $"operator is not unique: unknown {expression.Op} unknown");
                Resolved left, right;
                try { (left, right) = Pair(expression.Args[0], expression.Args[1], expression.Op); }
                catch (SqlException error) when (error.SqlState == SqlStates.CannotCoerce && expression.Op is "=" or "<>" or "<" or "<=" or ">" or ">=" or "distinct" or "not_distinct" && expression.Args.Any(argument => argument.Op == "row"))
                { throw Errors.Type("incompatible row comparison fields"); }
                if (expression.Op is "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" or "distinct" or "not_distinct" && (NotComparable(left.Type) || NotComparable(right.Type)))
                    throw new SqlException(SqlStates.UndefinedFunction, $"operator does not exist: {left.Type.Name()} {expression.Op} {right.Type.Name()}");
                if (expression.Op == "+" && (expression.Args[0].Op is "null" or "parameter" && right.Type.Kind is SqlKind.Date or SqlKind.Time ||
                        expression.Args[1].Op is "null" or "parameter" && left.Type.Kind is SqlKind.Date or SqlKind.Time))
                    throw new SqlException(SqlStates.AmbiguousFunction, "operator is not unique");
                if (JsonResolve.TryBinary(expression, left, right, out var jsonOperator)) return jsonOperator;
                if (OpenOperators.TryResolve(expression, left, right, out var openOperator)) return openOperator;
                if (expression.Op is "*" or "/" && left.Type == SqlType.Interval && expression.Args[1].Op == "null") right = Constant(SqlValue.Null(SqlType.I64));
                if (expression.Op == "*" && right.Type == SqlType.Interval && expression.Args[0].Op == "null") left = Constant(SqlValue.Null(SqlType.I64));
                var arithmetic = expression.Op is "+" or "-" or "*" or "/" or "%" or "^";
                var temporalType = TemporalExpression.Result(expression.Op, left.Type, right.Type);
                if (temporalType is not null)
                {
                    if (expression.Op is "*" or "/")
                    {
                        if (left.Type != SqlType.Interval) left = FloatOperand(left);
                        if (right.Type != SqlType.Interval) right = FloatOperand(right);
                    }
                    return Node(expression.Op, temporalType, left, right);
                }
                if (expression.Op is "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" or "distinct" or "not_distinct" && left.Type.Kind == SqlKind.Array && right.Type.Kind == SqlKind.Array &&
                    left.Type.Element != right.Type.Element) throw new SqlException(SqlStates.UndefinedFunction, "incompatible array comparison types");
                if (left.Type != right.Type && (left.Type.Kind == SqlKind.Enum && right.Type != SqlType.Unknown || right.Type.Kind == SqlKind.Enum && left.Type != SqlType.Unknown))
                    throw new SqlException(SqlStates.UndefinedFunction, $"operator does not exist: {left.Type.Name()} {expression.Op} {right.Type.Name()}");
                // bpchar.md §5: bpchar against text compares as text, the bpchar side stripped;
                // a LIKE subject keeps its padding (bpcharlike), its pattern is a text slot.
                if (expression.Op is "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" or "distinct" or "not_distinct" && (left.Type == SqlType.Bpchar) != (right.Type == SqlType.Bpchar) && (left.Type == SqlType.Text || right.Type == SqlType.Text))
                { left = BpcharToText(left); right = BpcharToText(right); }
                if (expression.Op is "like" or "ilike")
                {
                    if (left.Type == SqlType.Bpchar) left = PaddedText(left);
                    left = TextSlot(left); right = TextSlot(BpcharToText(right));
                }
                SqlType common;
                try { common = Common(left.Type, right.Type); }
                catch (SqlException e) when (e.SqlState == SqlStates.DatatypeMismatch)
                {
                    var symbol = expression.Op switch { "like" => "~~", "ilike" => "~~*", "distinct" or "not_distinct" => "=", _ => expression.Op };
                    throw new SqlException(SqlStates.UndefinedFunction, $"operator does not exist: {left.Type.Name()} {symbol} {right.Type.Name()}");
                }
                // host-types.md §5.2: a comparison reconciles a host operand through its implicit cast.
                if ((left.Type.IsHost || right.Type.IsHost) && common.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range))
                { left = HostCasts.Reconcile(left, common); right = HostCasts.Reconcile(right, common); }
                if (common.Kind is SqlKind.Array or SqlKind.Composite)
                {
                    if (left.Type != common) left = Node("promote", common, left);
                    if (right.Type != common) right = Node("promote", common, right);
                }
                if (common == SqlType.F64 && !(left.Type.IsFloat() && right.Type.IsFloat()))
                {
                    if (!left.Type.IsFloat()) left = FloatOperand(left);
                    if (!right.Type.IsFloat()) right = FloatOperand(right);
                }
                if (arithmetic && !common.IsNumeric() && common != SqlType.Unknown)
                    throw new SqlException(SqlStates.UndefinedFunction, $"operator does not exist: {left.Type.Name()} {expression.Op} {right.Type.Name()}");
                if (expression.Op is "||" or "like" or "ilike" && (common.IsHost || common.Kind is not (SqlKind.Text or SqlKind.Bytea or SqlKind.Unknown)))
                    throw new SqlException(SqlStates.UndefinedFunction, "text operands required");
                return Node(expression.Op, arithmetic || expression.Op == "||" ? common : SqlType.Boolean, left, right);
            }
    }

    // types.md §5: a common type a bare string literal is read as at a common-type site.
    internal static bool AdaptsBareLiteral(SqlType type) => type.Kind is not SqlKind.Text && (ReadsStringLiteral(type) || type.Kind == SqlKind.Enum);
    private static Resolved CastExpression(Expression expression)
        {
            var targetSpec = expression.Type ?? SqlTypes.ParseSpec(expression.Text, host: name => expression.Context?.Environment?.Hosts.Find(name));
            var target = targetSpec.Type;
            var source = expression.Args[0];
            if (source.Op == "null" && target.Kind is SqlKind.Text or SqlKind.Array or SqlKind.Composite or SqlKind.Range) return Constant(SqlValue.Null(target));
            if (source.Op == "text" && target == SqlType.Date && TemporalText.IsClockDate(source.Text)) return new("stable_date", target, default, [Constant(SqlValue.Text(source.Text))]);
            if (source.Op == "text" && target == SqlType.Interval) return Constant(SqlValue.Interval(IntervalInput.Parse(source.Text, targetSpec.IntervalFields, targetSpec.Precision)));
            if (source.Op == "text" && target.Kind == SqlKind.Composite)
                return new("cast", target, default, [LiteralConstant(source.Text, target, expression.Context, targetSpec)], Target: targetSpec);
            if (source.Op == "text") return LiteralConstant(source.Text, target, expression.Context, targetSpec);
            // composite.md §8: an explicit ROW(…) → composite cast casts each field explicitly to
            // its declared type; the record itself takes the target type with no outer cast node.
            if (source.Op == "row" && target.Kind == SqlKind.Composite)
            {
                if (source.Args.Length != target.Fields.Count) throw new SqlException(SqlStates.CannotCoerce, "record field count mismatch");
                var fields = source.Args.Select((argument, index) =>
                {
                    var field = target.Fields[index];
                    Resolved value;
                    try { value = Expr(new Expression("cast", "", [argument], Type: field.Spec, Context: argument.Context ?? source.Context)); }
                    catch (SqlException error) when (error.SqlState == SqlStates.DatatypeMismatch && argument.Op is "row" or "array")
                    { throw new SqlException(SqlStates.CannotCoerce, "record field type mismatch"); }
                    if (argument.Op is "row" or "array" && value.Op == "cast" && !CanCast(value.Args[0].Type, field.Type))
                        throw new SqlException(SqlStates.CannotCoerce, "record field type mismatch");
                    return value;
                }).ToArray();
                return new("row", target, default, fields);
            }
            if (source.Op is "row" or "array")
            {
                if (source.Op == "array" && target.Kind != SqlKind.Array && target != SqlType.Text)
                    throw new SqlException(SqlStates.CannotCoerce, $"cannot cast array to type {target.Name()}");
                if (source.Op == "array" && source.Args.Length != 0 && target.Kind == SqlKind.Array)
                {
                    var inferred = Expr(source);
                    if (inferred.Type.Kind == SqlKind.Array && HostRegistryOf(expression).Cast(inferred.Type.Element!, target.Element!) is { } elementCast)
                        return new Resolved("host_array_cast", target, default, [inferred], HostFunction: elementCast.Function) { HostCast = true };
                    if (inferred.Type == target) return HasModifier(targetSpec) ? new("cast", target, default, [inferred], Target: targetSpec) : inferred;
                }
                var constructed = source.Op == "array" && source.Args.Length != 0 && target.Kind == SqlKind.Array && target.Element == SqlType.Text ? Expr(source) : CollationRules.Derive(OpenExpression.Resolve(source, target, explicitCast: true));
                return new("cast", target, default, [constructed], Target: targetSpec);
            }
            var inner = Expr(source, source.Op == "parameter" ? target : target.IsFloat() && source.Op is "integer" or "decimal" ? target : SqlType.Unknown);
            // host-types.md §2.5: a cast to the typmod its operand already has is no cast.
            if (inner.Type == target && targetSpec.Typmod is { } sameTypmod && inner.HostTypmod == sameTypmod) return inner;
            if (target.Kind is SqlKind.Range or SqlKind.Array && inner.Type == target) return HasModifier(targetSpec) ? new("cast", target, default, [inner], Target: targetSpec) : inner;
            // A parameter cast to a non-numeric scalar declares its type and is then the identity.
            if (source.Op == "parameter" && inner.Type == target && target.Kind is SqlKind.Bytea or SqlKind.Uuid or SqlKind.Json or SqlKind.Jsonb or SqlKind.Jsonpath or SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time or SqlKind.Interval && targetSpec.Precision is null && targetSpec.Scale is null && targetSpec.Length is null && targetSpec.IntervalFields == 0) return inner;
            // host-types.md §5.2: a registered cast replaces the I/O cast of its pair.
            if (inner.Type.Kind == SqlKind.Array && target.Kind == SqlKind.Array &&
                HostRegistryOf(expression).Cast(inner.Type.Element!, target.Element!) is { } arrayCast)
                return new Resolved("host_array_cast", target, default, [inner], HostFunction: arrayCast.Function) { HostCast = true };
            if (inner.Type != target && HostRegistryOf(expression).Cast(inner.Type, target) is { } hostCast)
                return HostCasts.Node(hostCast, inner, targetSpec);
            if (!CanCast(inner.Type, target))
            {
                if (inner.Type == SqlType.Bytea && target.IsInteger() || target == SqlType.Bytea && inner.Type.IsInteger() ||
                    inner.Type == SqlType.Jsonb && (target == SqlType.Boolean || target.IsNumeric()) ||
                    inner.Type == SqlType.Text && target.Kind == SqlKind.Range)
                    throw Errors.Unsupported($"casting from {inner.Type.Name()} to {target.Name()} is not supported yet");
                throw new SqlException(SqlStates.CannotCoerce, $"cannot cast type {inner.Type.Name()} to {target.Name()}");
            }
            // Text identity is folded; numeric casts remain runtime nodes even
            // for constants, preserving overflow timing and exact costs.
            if (target == SqlType.Text && inner.Type == SqlType.Text && targetSpec.Length is null) return inner;
            return new("cast", target, default, [inner], Target: targetSpec);
        }
    internal static bool ReadsStringLiteral(SqlType type) => type.IsHost || type.Kind is SqlKind.Text or SqlKind.Bpchar or SqlKind.Bytea or SqlKind.Uuid or SqlKind.Date or SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time or SqlKind.Interval or SqlKind.Json or SqlKind.Jsonb or SqlKind.Jsonpath or SqlKind.Array or SqlKind.Range or SqlKind.Enum;

    // bpchar.md §5, §11: the implicit bpchar → text cast (strips trailing spaces), one cast node.
    internal static Resolved TextSlot(Resolved value) => HostRegistry.Find(value.Type, SqlType.Text, HostCastContext.Implicit) is { } cast
        ? HostCasts.Node(cast, value) : value;
    internal static Resolved BpcharToText(Resolved value) => value.Type == SqlType.Bpchar ? CollationRules.Derive(new Resolved("cast", SqlType.Text, default, [value], Target: new(SqlType.Text))) : value;
    // A bpchar read as text with its padding kept (LIKE / regex subject): one cast charge.
    internal static Resolved PaddedText(Resolved value) => value.Type == SqlType.Bpchar ? CollationRules.Derive(new Resolved("bpchar_padded", SqlType.Text, default, [value])) : value;
    internal static Resolved Adapt(Expression source, Resolved resolved, SqlType hint)
    {
        if (source.Op is "integer" or "decimal" or "text" or "null" or "parameter") return Expr(source, hint);
        if (source.Op == "array" && hint.Kind == SqlKind.Array && resolved.Op == "array")
        {
            var args = source.Args.Select((argument, index) => Adapt(argument, resolved.Args[index], resolved.Text == "nested" ? hint : hint.Element!)).ToArray();
            foreach (var argument in args) _ = Common(argument.Type, resolved.Text == "nested" ? hint : hint.Element!);
            return resolved with { Type = hint, Args = args };
        }
        if (source.Op == "row" && hint.Kind == SqlKind.Composite && resolved.Op == "row" && source.Args.Length == hint.Fields.Count)
            return resolved with { Type = hint, Args = source.Args.Select((argument, index) => Adapt(argument, resolved.Args[index], hint.Fields[index].Type)).ToArray() };
        return resolved;
    }
    internal static (Resolved, Resolved) Pair(Expression left, Expression right, string? operation = null)
    {
        var comparison = operation is "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" or "distinct" or "not_distinct";
        // Types §6. An integer expression never narrows to a smaller operand.
        SqlType Hint(Expression value, SqlType target)
        {
            if (value.Op == "row" && comparison && target.Kind == SqlKind.Composite && target.Identity == "record")
                return SqlType.Unknown;
            if (value.Op == "array" && value.Args.Any(item => item.Op is "integer" or "decimal") && (comparison || operation is "@>" or "<@" or "&&"))
                return SqlType.Unknown;
            if (value.Op is "integer" or "decimal" && target.IsFloat()) return SqlType.F64;
            if (value.Op != "integer") return target;
            if (target == SqlType.Decimal && comparison || target.IsInteger() && target != SqlType.I64) return SqlType.Unknown;
            return target;
        }
        if (left.Op == "row" && right.Op == "row")
        {
            if (left.Args.Length != right.Args.Length) throw Errors.Type("row comparison widths differ");
            var pairs = left.Args.Select((argument, index) =>
            {
                var other = right.Args[index];
                if (comparison && argument.Op == "row" && other.Op == "row")
                {
                    var a = Expr(argument); var b = Expr(other);
                    OpenOperators.CheckRecord(argument, a.Type, b.Type);
                    OpenOperators.CheckRecord(other, b.Type, a.Type);
                    return (a, b);
                }
                var pair = Pair(argument, other, operation);
                if (comparison && pair.Item1.Type != pair.Item2.Type &&
                    (pair.Item1.Type.Kind == SqlKind.Enum || pair.Item2.Type.Kind == SqlKind.Enum))
                    throw new SqlException(SqlStates.UndefinedFunction, "incompatible enum comparison");
                return pair;
            }).ToArray();
            Resolved Row(IEnumerable<Resolved> fields)
            {
                var values = fields.ToArray();
                return new("row", SqlType.Record(values.Select((value, index) => new SqlField($"f{index + 1}", value.Type))), default, values);
            }
            return (Row(pairs.Select(pair => pair.Item1)), Row(pairs.Select(pair => pair.Item2)));
        }
        if (comparison && (left.Op == "row" || right.Op == "row"))
        {
            var syntax = left.Op == "row" ? left : right;
            var counterpart = Expr(left.Op == "row" ? right : left);
            if (counterpart.Type.Kind == SqlKind.Composite && counterpart.Type.Identity != "record")
            {
                var row = Expr(syntax);
                OpenOperators.CheckRecord(syntax, row.Type, counterpart.Type);
                var matched = row with { Type = counterpart.Type };
                return left.Op == "row" ? (matched, counterpart) : (counterpart, matched);
            }
        }
        if (operation is "@>" or "<@" or "&&" && left.Op == "array" && right.Op == "array") return (Expr(left), Expr(right));
        // array-functions.md §10.2 (pin): the element hint comes from the left operand whenever it is an array.
        if (operation is "@>" or "<@" or "&&" && left.Op == "array" && Expr(left) is { Type.Kind: SqlKind.Array } leftArray)
            return (leftArray, right.Op == "null" ? Expr(right) : Expr(right, leftArray.Type));
        if (operation is "like" or "ilike" or "~" or "~*" or "!~" or "!~*") return (Expr(left, SqlType.Text), Expr(right, SqlType.Text));
        if (operation == "||" && left.Op == "parameter" && right.Op == "parameter") return (Expr(left, SqlType.Text), Expr(right, SqlType.Text));
        if (left.Op == "parameter" && Adaptable(right))
        {
            var sibling = Expr(right); var target = right.Op == "parameter" || sibling.Type == SqlType.Unknown ? SqlType.I64 : sibling.Type;
            return (Expr(left, target), right.Op == "parameter" ? Expr(right, target) : sibling);
        }
        // Resolve a concrete sibling once, then adapt only literal operands.
        if (Adaptable(left) && (!Adaptable(right) || left.Op == "integer" && right.Op == "decimal"))
        {
            var resolvedRight = Expr(right);
            var target = JsonResolve.OperandHint(operation, resolvedRight.Type, true) ?? (operation == "+" && left.Op is "text" or "null" && resolvedRight.Type.Kind is SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time ? SqlType.Interval : resolvedRight.Type);
            return (Expr(left, Hint(left, target)), resolvedRight);
        }
        var resolvedLeft = Expr(left);
        var rightTarget = JsonResolve.OperandHint(operation, resolvedLeft.Type, false) ?? (operation == "+" && right.Op is "text" or "null" && resolvedLeft.Type.Kind is SqlKind.Timestamp or SqlKind.Timestamptz or SqlKind.Time ? SqlType.Interval : resolvedLeft.Type);
        return (resolvedLeft, Expr(right, Hint(right, rightTarget)));
    }
    internal static SqlType Common(SqlType left, SqlType right)
    {
        if (left == SqlType.Unknown) return right;
        if (right == SqlType.Unknown) return left;
        if (left == right) return left;
        // host-types.md §3, §5.2: two types meet only through an implicit registered cast.
        if ((left.IsHost || right.IsHost) && left.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range) && right.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range))
        {
            if (HostRegistry.Find(right, left, HostCastContext.Implicit) is not null) return left;
            if (HostRegistry.Find(left, right, HostCastContext.Implicit) is not null) return right;
            throw Errors.Type($"incompatible operands: {left.Name()} and {right.Name()}");
        }
        // bpchar.md §5: text and bpchar cast implicitly both ways; the first input's type wins.
        if (left.Kind is SqlKind.Text or SqlKind.Bpchar && right.Kind is SqlKind.Text or SqlKind.Bpchar) return left;
        if (left.Kind is SqlKind.Array or SqlKind.Composite or SqlKind.Range || right.Kind is SqlKind.Array or SqlKind.Composite or SqlKind.Range) return OpenValue.Common(left, right);
        if (left.IsInteger() && right.IsInteger()) return SqlTypes.Fact(left).Rank >= SqlTypes.Fact(right).Rank ? left : right;
        if (left == SqlType.Decimal && right.IsInteger() || right == SqlType.Decimal && left.IsInteger()) return SqlType.Decimal;
        if (left.IsFloat() && right.IsNumeric() || right.IsFloat() && left.IsNumeric()) return SqlType.F64;
        throw Errors.Type($"incompatible operands: {left.Name()} and {right.Name()}");
    }
    // host-types.md §5.3: at a unification site, two host-involved scalar types of one category
    // with no implicit cast either way cannot be converted (42846); other mismatches stay 42804.
    internal static SqlType UnifyCommon(SqlType left, SqlType right)
    {
        // types.md §4: two array types unify by their element types, each input converted element-wise;
        // elements that do not unify are 42846. An array of anonymous records keeps the record rule.
        if (left.Kind == SqlKind.Array && right.Kind == SqlKind.Array && left != right && !AnonymousRecords(left) && !AnonymousRecords(right))
        {
            try { return SqlType.Array(UnifyCommon(left.Element!, right.Element!)); }
            catch (SqlException error) when (error.SqlState is SqlStates.DatatypeMismatch or SqlStates.CannotCoerce)
            { throw new SqlException(SqlStates.CannotCoerce, $"could not convert type {right.Name()} to {left.Name()}"); }
        }
        if (left == SqlType.F32 && right.IsNumeric() && !right.IsFloat() || right == SqlType.F32 && left.IsNumeric() && !left.IsFloat())
            return SqlType.F32;
        try { return Common(left, right); }
        catch (SqlException error) when (error.SqlState == SqlStates.DatatypeMismatch && (left.IsHost || right.IsHost) &&
            left.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range or SqlKind.Unknown) && right.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range or SqlKind.Unknown) &&
            SqlTypes.Fact(left).Category == SqlTypes.Fact(right).Category)
        { throw new SqlException(SqlStates.CannotCoerce, $"could not convert type {right.Name()} to {left.Name()}"); }
    }
    internal static Resolved[] Unify(Expression[] expressions, bool adaptFloatLiterals = true, bool commonSite = false)
    {
        var cache = new Resolved?[expressions.Length];
        var common = SqlType.Unknown;
        for (var i = 0; i < expressions.Length; i++)
        {
            // types.md §5: a bare string literal takes no part in choosing the common type; nor does a
            // constructor of bare literals. One holding a typed element does (types.md §4).
            if (Adaptable(expressions[i]) && BareLeaves(expressions[i])) continue;
            cache[i] = Expr(expressions[i]);
        }
        // types.md §4: an array beside a non-array is a category mismatch (42804) before any
        // element conversion is tried.
        if (cache.Any(value => value?.Type.Kind == SqlKind.Array) &&
            (cache.Any(value => value is not null && value.Type != SqlType.Unknown && value.Type.Kind != SqlKind.Array) || commonSite && expressions.Any(expression => expression.Op is "integer" or "decimal")))
            throw Errors.Type("array beside a non-array at a common-type site");
        foreach (var value in cache) if (value is not null) common = UnifyCommon(common, value.Type);
        // At a common-type site an integer literal contributes its natural width.
        if (commonSite && (common == SqlType.Unknown || common.IsInteger() || common == SqlType.Decimal))
            foreach (var expression in expressions)
                if (NumericLiteral(expression) is { } natural) common = UnifyCommon(common, natural);
        // types.md §4: likewise a constructor of bare literals holding a decimal literal beside an
        // integer or decimal array is a decimal array (VALUES (ARRAY[1::i32]), (ARRAY[1.5])).
        static bool DecimalLeaf(Expression expression) => expression.Op == "decimal" || expression.Op == "array" && expression.Args.Any(DecimalLeaf);
        if (commonSite && common.Kind == SqlKind.Array && common.Element is { } leaf && (leaf.IsInteger() || leaf == SqlType.Decimal) &&
            expressions.Any(expression => expression.Op == "array" && BareLeaves(expression) && DecimalLeaf(expression)))
            common = UnifyCommon(common, SqlType.Array(SqlType.Decimal));
        // With no typed input, a bare constructor fixes the type a string literal beside it is read as.
        if (common == SqlType.Unknown && expressions.Any(expression => expression.Op == "text"))
            foreach (var expression in expressions)
                if (expression.Op is "array" or "row" && Expr(expression) is { Type: var natural } && natural != SqlType.Unknown) { common = UnifyCommon(common, natural); }
        if (common == SqlType.Unknown && expressions.Any(expression => expression.Op == "text")) common = SqlType.Text;
        var values = expressions.Select((expression, index) => cache[index] ?? Expr(expression, !adaptFloatLiterals && common.IsFloat() && expression.Op is "integer" or "decimal" ? SqlType.Unknown : common)).ToArray();
        common = values.Aggregate(common, (type, value) => UnifyCommon(type, value.Type));
        if (common == SqlType.Unknown) common = SqlType.Text;
        for (var i = 0; i < values.Length; i++) if (expressions[i].Op == "parameter" && common != SqlType.Unknown) values[i] = Expr(expressions[i], common);
        return values.Select(v => v.Type == common ? v : (HostCasts.Hosted(v.Type) || HostCasts.Hosted(common)) && v.Type != SqlType.Unknown ? HostCasts.Reconcile(v, common) :
            v.Type.Kind == SqlKind.Array && common.Kind == SqlKind.Array && !AnonymousRecords(common) ? ConvertArray(v, common) : v.Type.Kind is SqlKind.Text or SqlKind.Bpchar && common.Kind is SqlKind.Text or SqlKind.Bpchar
            ? CollationRules.Derive(new Resolved("cast", common, default, [v], Target: new(common)))
            : Node(v.Type == SqlType.F32 && common == SqlType.F64 ? "float_widen" : "promote", common, v)).ToArray();
    }
    private static bool AnonymousRecords(SqlType array) => array.Element is { } element && (element.Kind == SqlKind.Composite && element.Identity == "record" || element.Kind == SqlKind.Array && AnonymousRecords(element));
    // types.md §4: an array converts to the common array type element-wise when its values change
    // (integer to decimal, f32 to f64, bpchar and text); an integer-width difference changes none.
    internal static Resolved ConvertArray(Resolved value, SqlType common)
    {
        static SqlType Leaf(SqlType type) => type.Kind == SqlKind.Array ? Leaf(type.Element!) : type;
        var from = Leaf(value.Type); var to = Leaf(common);
        var changes = from.IsInteger() && to == SqlType.Decimal || from.IsNumeric() && to.IsFloat() && from != to ||
            from.Kind is SqlKind.Text or SqlKind.Bpchar && to.Kind is SqlKind.Text or SqlKind.Bpchar && from.Kind != to.Kind;
        return changes ? new Resolved("host_array_cast", common, default, [value]) : Node("promote", common, value);
    }
    private static SqlType? NumericLiteral(Expression expression) => expression.Op switch
    {
        "integer" => Expr(expression).Type, "decimal" => SqlType.Decimal,
        "neg" or "pos" when expression.Args.Length == 1 => NumericLiteral(expression.Args[0]),
        _ => null
    };
    private static void BooleanOperand(Resolved value)
    {
        if (!value.Type.IsBooleanContext() || value.Type.IsHost) throw Errors.Type("logical operation requires boolean operands");
    }
    internal static bool CanCast(SqlType from, SqlType to) => from == SqlType.Unknown || from == to ||
        // host-types.md §5.1: the I/O casts of a host type.
        to.IsHost && from.Kind is SqlKind.Text or SqlKind.Bpchar && !from.IsHost || from.IsHost && to.Kind is SqlKind.Text or SqlKind.Bpchar && !to.IsHost ||
        HostRegistry.Find(from, to, HostCastContext.Explicit) is not null ||
        from.Kind == SqlKind.Enum && to == SqlType.Text || to.Kind == SqlKind.Enum && from == SqlType.Text || from == SqlType.Text && to.Kind is SqlKind.Json or SqlKind.Jsonb or SqlKind.Jsonpath || from.Kind is SqlKind.Json or SqlKind.Jsonb && to.Kind is SqlKind.Json or SqlKind.Jsonb || CastCatalog.Pairs.Contains((from, to)) || OpenValue.CanCast(from, to);

    internal static Resolved LiteralConstant(string text, SqlType target, TemporalContext? context, TypeSpec? modifier = null)
    {
        var local = context?.LiteralContext() ?? new TemporalContext(static () => throw new InvalidOperationException("literal reads clock"), "UTC");
        var value = modifier is not null && OpenInput.HasInputModifier(modifier) ? OpenInput.Modified(text, modifier, local) : TemporalText.Parse(text, target, local);
        if (modifier is not null) value = ApplyModifier(value, modifier);
        return Constant(value) with { SessionDependent = local.UsesSessionZone };
    }
    internal static SqlValue ParseText(string text, SqlType target)
    {
        if (target.Host is { } host) return HostValues.Input(host, text);
        if (target == SqlType.Jsonpath) return SqlValue.Jsonpath(SqlJsonPath.Parse(text));
        if (target == SqlType.Bpchar) return SqlValue.Bpchar(text);
        if (target.Kind == SqlKind.Enum) return target.EnumLabels!.Parse(text);
        if (target.Kind is SqlKind.Array or SqlKind.Range or SqlKind.Composite) return OpenInput.Parse(text, target);
        if (target == SqlType.Json) return SqlValue.Json(text);
        if (target == SqlType.Jsonb) return SqlValue.Jsonb(JsonInput.Parse(text));
        if (target == SqlType.Text) return SqlValue.Text(text);
        if (target == SqlType.Decimal) return SqlValue.Decimal(ExactDecimal.Parse(text));
        if (target == SqlType.Date) return SqlValue.Date(TemporalInput.ParseDate(text));
        if (target.Kind is SqlKind.Timestamp or SqlKind.Timestamptz) return SqlValue.Timestamp(TemporalInput.ParseTimestamp(text, target == SqlType.Timestamptz), target == SqlType.Timestamptz);
        if (target == SqlType.Interval) return SqlValue.Interval(IntervalInput.Parse(text));
        if (target == SqlType.Time) return SqlValue.Time(TimeOfDay.Parse(text));
        if (target.IsFloat()) return SqlValue.Float(FloatValue.Parse(text, target == SqlType.F32), target);
        if (target == SqlType.Bytea) return SqlValue.OwnedBytes(Bytea.Parse(text));
        if (target == SqlType.Uuid) return SqlValue.OwnedBytes(Uuid.Parse(text), SqlType.Uuid);
        var input = text.Trim(' ', '\t', '\r', '\n', '\f', '\v');
        if (target.IsInteger())
        {
            return SqlValue.Integer(IntegerInput.ParseText(input, target), target);
        }
        if (target == SqlType.Boolean)
        {
            var lower = TextEncoding.FoldName(input);
            if (lower == "1") return SqlValue.Boolean(true);
            if (lower == "0") return SqlValue.Boolean(false);
            if (lower.Length > 0)
            {
                var yes = "true".StartsWith(lower, StringComparison.Ordinal) || "yes".StartsWith(lower, StringComparison.Ordinal) || "on".StartsWith(lower, StringComparison.Ordinal);
                var no = "false".StartsWith(lower, StringComparison.Ordinal) || "no".StartsWith(lower, StringComparison.Ordinal) || "off".StartsWith(lower, StringComparison.Ordinal);
                if (yes != no) return SqlValue.Boolean(yes);
            }
            throw new SqlException(SqlStates.InvalidTextRepresentation, "invalid boolean input");
        }
        throw Errors.Unsupported($"text input for {target.Name()}");
    }

    internal static SqlValue Cast(SqlValue value, SqlType target)
    {
        if (value.IsNull) return SqlValue.Null(target);
        if (value.Type == target) return value;
        if (HostRegistry.Find(value.Type, target, HostCastContext.Explicit) is { } hostCast)
            return HostFunctionExecution.CheckResult(hostCast.Function, HostFunctionExecution.InvokeSingle(hostCast.Function, [value]));
        if (value.Type == SqlType.Bpchar && target.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range))
            return target == SqlType.Text ? SqlValue.Text(value.ComparableText()) : Cast(SqlValue.Text(value.AsText()), target);
        if (target == SqlType.Bpchar && value.Type.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range)) return SqlValue.Bpchar(value.Type == SqlType.Text ? value.AsText() : value.ToString());
        if (value.Type.Kind is SqlKind.Array or SqlKind.Composite or SqlKind.Range || target.Kind is SqlKind.Array or SqlKind.Composite or SqlKind.Range) return OpenValue.Cast(value, target);
        if (target.Kind == SqlKind.Enum) return value.Type == SqlType.Text ? target.EnumLabels!.Parse(value.AsText()) : throw new SqlException(SqlStates.CannotCoerce, $"cannot cast type {value.Type.Name()} to {target.Name()}");
        if (value.Type == SqlType.Json && target == SqlType.Jsonb) return SqlValue.Jsonb(JsonInput.Parse(value.AsJsonText()));
        if (value.Type == SqlType.Jsonb && target == SqlType.Json) return SqlValue.Json(value.AsJsonb().ToString());
        if (target == SqlType.Text) return SqlValue.Text(value.ToString());
        if (value.Type == SqlType.Text) return ParseText(value.AsText(), target);
        if (value.Type == SqlType.Date && target.Kind is SqlKind.Timestamp or SqlKind.Timestamptz)
            return SqlValue.Timestamp(TemporalValue.DateToTimestamp(value.AsDate()), target == SqlType.Timestamptz);
        if (target == SqlType.Time)
        {
            if (value.Type == SqlType.Timestamp) return TemporalValue.IsInfinite(value.AsTimestamp()) ? SqlValue.Null(SqlType.Time) : SqlValue.Time(TimeOfDay.Wrap(value.AsTimestamp()));
            if (value.Type == SqlType.Interval) return SqlValue.Time(TimeOfDay.Wrap(value.AsInterval().Micros));
        }
        if (value.Type == SqlType.Time && target == SqlType.Interval) return SqlValue.Interval(new(0, 0, value.AsTime()));
        if (value.Type.Kind is SqlKind.Timestamp or SqlKind.Timestamptz)
        {
            if (target == SqlType.Date) return SqlValue.Date(TemporalValue.TimestampToDate(value.AsTimestamp()));
            if (target.Kind is SqlKind.Timestamp or SqlKind.Timestamptz) return SqlValue.Timestamp(value.AsTimestamp(), target == SqlType.Timestamptz);
        }
        if (target.IsFloat())
        {
            var floating = value.Type.IsFloat() ? value.AsFloat() : value.Type.IsInteger() ?
                FloatValue.FromInteger(value.AsInteger(), target == SqlType.F32) : FloatValue.Parse(value.AsDecimal().ToString(), target == SqlType.F32);
            return SqlValue.Float(floating, target);
        }
        if (value.Type.IsFloat())
        {
            if (target == SqlType.Decimal) return SqlValue.Decimal(FloatValue.ToDecimal(value.AsFloat()));
            if (target.IsInteger()) return SqlValue.Integer(FloatValue.ToInteger(value.AsFloat()), target);
        }
        if (value.Type.Kind is SqlKind.Bytea or SqlKind.Uuid && target.Kind is SqlKind.Bytea or SqlKind.Uuid)
        {
            if (target == SqlType.Uuid && value.ByteSpan.Length != 16) throw new SqlException(SqlStates.InvalidParameterValue, "UUID requires 16 bytes");
            return SqlValue.OwnedBytes(value.AsBytes(), target);
        }
        if (target == SqlType.Decimal && value.Type.IsInteger()) return SqlValue.Decimal(ExactDecimal.FromInt64(value.AsInteger()));
        if (value.Type == SqlType.Decimal && target.IsInteger()) return SqlValue.Integer(value.AsDecimal().ToInt64(), target);
        if (target == SqlType.Boolean) return SqlValue.Boolean(value.AsInteger() != 0);
        if (value.Type == SqlType.Boolean) return SqlValue.Integer(value.AsBoolean() ? 1 : 0, target);
        return SqlValue.Integer(value.AsInteger(), target);
    }
    // An assignment to varchar(n) (or varchar(n)[] per element) is 22001 unless the excess is spaces.
    internal static void CheckVarchar(SqlValue value, TypeSpec spec)
    {
        if (value.IsNull || spec.Length is not { } length) return;
        if (value.Type.Kind == SqlKind.Array) { foreach (var item in value.AsArray().Values) CheckVarchar(item, spec); return; }
        if (value.Type.Kind is SqlKind.Text or SqlKind.Bpchar && value.AsText().EnumerateRunes().Skip(length).Any(rune => rune.Value != 32))
            throw new SqlException(SqlStates.StringDataRightTruncation, "value exceeds varchar length");
    }
    internal static bool HasModifier(TypeSpec spec) => spec.Precision is not null || spec.Scale is not null || spec.Length is not null || spec.IntervalFields != 0 || spec.Typmod is not null;
    internal static HostRegistry HostRegistryOf(Expression expression) => expression.Declarations is not null
        ? DefinitionRegistry.Registry(expression.Declarations, expression.Context?.Environment ?? expression.Declarations.BoundEnvironment)
        : expression.Context?.Environment?.Hosts ?? HostRegistry.Current.Value ?? HostRegistry.Empty;
    // Separate so the element lambda's closure is not allocated on every scalar ApplyModifier.
    private static SqlValue ApplyElementModifier(SqlArray array, TypeSpec spec, bool explicitCast)
    {
        var element = spec with { Type = array.ElementType, Domain = null, Plan = null };
        return SqlValue.Array(new SqlArray(array.ElementType, array.Values.Select(item => ApplyModifier(item, element, explicitCast)), array.Dimensions, array.LowerBounds));
    }
    internal static SqlValue ApplyModifier(SqlValue value, TypeSpec spec, bool explicitCast = true)
    {
        if (value.IsNull) return value;
        if (value.Type.Kind == SqlKind.Array)
        {
            if (!HasModifier(spec)) return value;
            return ApplyElementModifier(value.AsArray(), spec, explicitCast);
        }
        if (value.Type.IsHost && spec.Typmod is { } typmod) return HostTypmods.Apply(value, typmod, explicitCast);
        if (value.Type == SqlType.Interval) return SqlValue.Interval(IntervalInput.Adjust(value.AsInterval(), spec.IntervalFields, spec.Precision));
        if (value.Type == SqlType.Time && spec.Precision is { } clockPrecision) return SqlValue.Time(TimeOfDay.Round(value.AsTime(), clockPrecision));
        if (value.Type.Kind is SqlKind.Timestamp or SqlKind.Timestamptz && spec.Precision is {} timePrecision)
            return SqlValue.Timestamp(TemporalValue.RoundTimestamp(value.AsTimestamp(), timePrecision), value.Type == SqlType.Timestamptz);
        if (value.Type == SqlType.Decimal && spec.Precision is {} precision)
            return SqlValue.Decimal(value.AsDecimal().Coerce(precision, spec.Scale ?? 0));
        if (value.Type == SqlType.Bpchar && spec.Length is {} width)
        {
            var runes = value.AsText().EnumerateRunes().Count();
            if (runes == width) return value;
            return SqlValue.Bpchar(runes > width ? string.Concat(value.AsText().EnumerateRunes().Take(width).Select(r => r.ToString())) : value.AsText() + new string(' ', width - runes));
        }
        if (value.Type == SqlType.Text && spec.Length is {} length)
            return SqlValue.Text(string.Concat(value.AsText().EnumerateRunes().Take(length).Select(r => r.ToString())));
        return value;
    }
}
