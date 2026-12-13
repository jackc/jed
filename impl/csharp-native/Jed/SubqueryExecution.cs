using System.Runtime.CompilerServices;

namespace Jed;

internal sealed class SubqueryCell(PreparedRelation source, string mode, OuterFrame frame, int[] referencedSlots, Meter meter, bool rowValued = false)
{
    internal ExplainNode? Plan => source.Plan;
    internal bool PerRow { get; private set; }
    internal void DeferMembership() { if (mode == "set") PerRow = true; }
    internal bool OrderEvaluation { get; private set; }
    internal void DeferOrderScalar() { if (mode == "scalar") { PerRow = true; OrderEvaluation = true; } }
    private long heldBytes;
    internal void ReleaseConsumed() { if (IsCorrelated || PerRow) { meter.Memory.Release(heldBytes); heldBytes = 0; Values.Clear(); } }
    private int[]? groupedSlots;
    internal void Group(Resolved[] keys)
    {
        if (referencedSlots.Length == 0) return;
        groupedSlots = Enumerable.Repeat(-1, frame.RowTypes.Length).ToArray();
        foreach (var slot in referencedSlots)
        {
            var key = Array.FindIndex(keys, key => key.Op == "column" && key.Slot == slot);
            if (key < 0) throw new SqlException(SqlStates.GroupingError, "subquery uses an ungrouped outer column");
            groupedSlots[slot] = key;
        }
    }
    internal IReadOnlyList<int> ReferencedSlots => referencedSlots;
    internal SqlType RowType { get; } = !rowValued && source.Columns.Length == 1 ? source.Columns[0].Type : SqlType.Record(source.Columns.Select((column, index) => new SqlField($"f{index + 1}", column.Type)));
    internal SqlType ResultType => mode switch
    {
        "array" => SqlType.Array(RowType == SqlType.Unknown ? SqlType.Text : RowType),
        "exists" => SqlType.Boolean,
        _ => RowType
    };
    internal SqlValue Value { get; private set; }
    internal List<SqlValue> Values { get; } = [];
    internal OuterFrame[] Dependencies => source.Dependencies ?? [];
    internal bool IsCorrelated => Dependencies.Length != 0;
    internal bool Initialized { get; private set; }
    // grammar.md §26: an uncorrelated subquery runs at most once, on first use. A key-bound
    // source (col IN / = ANY (SELECT …) reached from a WHERE or ON root through AND / OR) runs
    // when its block is set up, since a key bound reads its values.
    internal bool KeyBound { get; set; }
    internal bool Lazy => !IsCorrelated && !PerRow && !KeyBound;
    internal bool AttemptSafe { get; init; }
    // cost.md §6.1: a discarded lane attempt forgets a subquery it ran.
    internal void Forget()
    {
        if (!Initialized || !Lazy) return;
        meter.Memory.Release(heldBytes); heldBytes = 0; Values.Clear(); Value = default; Initialized = false;
    }
    internal async ValueTask Initialize()
    {
        if (Initialized || Lazy) return;
        if (source.InitializeConstants is { } constants) await constants().ConfigureAwait(false);
        if (IsCorrelated || PerRow) return;
        await Read().ConfigureAwait(false); Initialized = true;
    }
    internal async ValueTask EnsureAsync()
    {
        if (Initialized || IsCorrelated || PerRow) return;
        await Read().ConfigureAwait(false); Initialized = true;
    }
    internal void Ensure()
    {
        if (Initialized || IsCorrelated || PerRow) return;
        var pending = EnsureAsync();
        if (!pending.IsCompleted) pending.AsTask().GetAwaiter().GetResult(); else pending.GetAwaiter().GetResult();
    }
    internal async ValueTask Execute(SqlValue[]? row)
    {
        if (groupedSlots is not null)
        {
            var values = frame.RowTypes.Select(SqlValue.Null).ToArray();
            for (var i = 0; i < groupedSlots.Length; i++) if (groupedSlots[i] >= 0) values[i] = row![groupedSlots[i]];
            frame.Assign(values);
        }
        else frame.Assign(row);
        await Read().ConfigureAwait(false);
    }
    private async ValueTask Read()
    {
        using var budget = meter.BeginSubquery();
        meter.Memory.Release(heldBytes); heldBytes = 0; Values.Clear();
        if (source.Initialize is { } initialize) await initialize().ConfigureAwait(false);
        await foreach (var row in source.Rows.ConfigureAwait(false))
        {
            if (meter.Memory.Enabled)
            {
                var bytes = MemorySize.RowBytes(row); if (!source.MemoryOutput) meter.Memory.Reserve(bytes);
                heldBytes = Meter.Add(heldBytes, bytes);
            }
            if (mode == "array") GroupExecution.ValidateArrayInput(RowType, Values, row[0]);
            Values.Add(!rowValued && row.Length == 1 ? row[0] : SqlValue.Composite(new(RowType, row)));
        }
        if (mode == "scalar" && Values.Count > 1) throw new SqlException(SqlStates.CardinalityViolation, "scalar subquery returned more than one row");
        Value = mode == "array" ? GroupExecution.CollectArray(ResultType, RowType, Values)
            : mode == "exists" ? SqlValue.Boolean(Values.Count > 0) : Values.Count == 0 ? SqlValue.Null(RowType) : Values[0];
    }
}

internal static class SubqueryExecution
{
    // cost.md §3 "Key-bound sources run when the block is set up": an uncorrelated
    // col IN / = ANY (SELECT …) over a bare column with point-capable types, reached from a
    // WHERE or ON root through AND / OR alone.
    internal static Resolved? MarkKeyBound(Resolved? root)
    {
        if (root is null) return root;
        if (root.Op is "and" or "or") { foreach (var argument in root.Args) MarkKeyBound(argument); return root; }
        if (!(root.Op == "in_init" && root.Text != "not" || root.Op == "quantified_init" && root.Text == "= any")) return root;
        var left = root.Args[0].Op == "collate" ? root.Args[0].Args[0] : root.Args[0];
        if (left.Op != "column" || root.Subquery is not { IsCorrelated: false } cell || !PointCapable(left.Type, cell.RowType)) return root;
        cell.KeyBound = true;
        return root;
    }
    // cost.md "Subqueries": a subquery an unmetered evaluation (an ordered-set direct
    // argument) reaches still charges the statement, so it runs before the suppression.
    internal static async ValueTask EnsureLazy(Resolved expression)
    {
        if (expression.Subquery is { Lazy: true } cell) await cell.EnsureAsync().ConfigureAwait(false);
        foreach (var argument in expression.Args) await EnsureLazy(argument).ConfigureAwait(false);
    }
    // memory.md §5.4 "Folded membership lists".
    private static bool PointCapable(SqlType left, SqlType right)
    {
        static bool Scalar(SqlType type) => type.Kind is not (SqlKind.Array or SqlKind.Composite or SqlKind.Range or SqlKind.Unknown);
        static bool Numeric(SqlType type) => type.IsInteger() || type == SqlType.Decimal;
        return Scalar(left) && Scalar(right) && (left.Kind == right.Kind || left.IsFloat() && right.IsFloat() || Numeric(left) && Numeric(right) && !(left == SqlType.Decimal && right == SqlType.Decimal));
    }
    internal static Expression Bind(Expression expression, OuterFrame frame, Database database, DatabaseSnapshot snapshot, PendingDatabase? pending,
        Catalog catalog, Meter meter, CancellationToken cancellationToken, QueryScope? scope, List<SubqueryCell> cells)
    {
        if (expression.Query is { } body)
        {
            var referenced = frame.StartCapture(); PreparedRelation source;
            try { source = RelationExecution.Query(body, database, snapshot, pending, catalog, meter, cancellationToken, scope: new(scope, frame)); }
            finally { frame.EndCapture(referenced); }
            var rowValued = expression.Text.StartsWith("row:", StringComparison.Ordinal);
            var arity = rowValued ? int.Parse(expression.Text[4..], System.Globalization.CultureInfo.InvariantCulture) : 1;
            if (expression.Op != "exists" && source.Columns.Length != arity) throw Errors.Syntax("subquery column count does not match operand");
            var mode = expression.Op == "array_subquery" ? "array" : expression.Op == "exists" ? "exists" : expression.Op == "subquery_set" ? "set" : "scalar";
            var cell = new SubqueryCell(source, mode, frame, referenced.ToArray(), meter, rowValued) { AttemptSafe = AttemptSafety.Safe(body) }; cells.Add(cell);
            return expression with { Op = "initplan", Binding = new(cell.IsCorrelated ? "correlated" : "initplan", cell.ResultType, default, [],
                Text: expression.Text.StartsWith("query:", StringComparison.Ordinal) ? expression.Text : "", Subquery: cell,
                Collation: mode != "exists" && !rowValued && source.Columns.Length == 1 ? source.Columns[0].Collation?.Implicit() : null), Query = null };
        }
        if (expression.Args.Length == 2 && expression.Args[0].Op == "row" && expression.Args[1].Query is not null &&
            expression.Op is "=" or "<>" or "!=" or "<" or "<=" or ">" or ">=" or "in_subquery" or "quantified_subquery")
            expression = expression with { Args = [expression.Args[0], expression.Args[1] with { Text = "row:" + expression.Args[0].Args.Length }] };
        return expression with
        {
            Args = expression.Args.Select(arg => Bind(arg, frame, database, snapshot, pending, catalog, meter, cancellationToken, scope, cells)).ToArray(),
            Predicate = expression.Predicate is null ? null : Bind(expression.Predicate, frame, database, snapshot, pending, catalog, meter, cancellationToken, scope, cells),
            AggregateOrder = expression.AggregateOrder?.Select(key => key with { Expression = Bind(key.Expression, frame, database, snapshot, pending, catalog, meter, cancellationToken, scope, cells) }).ToArray(),
            Window = expression.Window is null ? null : expression.Window with
            {
                Partition = expression.Window.Partition.Select(key => Bind(key, frame, database, snapshot, pending, catalog, meter, cancellationToken, scope, cells)).ToArray(),
                Order = expression.Window.Order.Select(key => key with { Expression = Bind(key.Expression, frame, database, snapshot, pending, catalog, meter, cancellationToken, scope, cells) }).ToArray()
            }

        };
    }
    internal static SelectSyntax Bind(SelectSyntax query, OuterFrame frame, Database database, DatabaseSnapshot snapshot, PendingDatabase? pending,
        Catalog catalog, Meter meter, CancellationToken cancellationToken, QueryScope? scope, List<SubqueryCell> cells)
    {
        Expression BindExpression(Expression expression) => Bind(expression, frame, database, snapshot, pending, catalog, meter, cancellationToken, scope, cells);
        // Every clause's uncorrelated subqueries fold once at plan setup, an ORDER BY
        // key's included, initialized in cost.md "Subqueries"'s order: WHERE, HAVING,
        // GROUP BY keys, window keys, the select list (aggregates and window calls),
        // DISTINCT ON and ORDER BY keys.
        var filter = query.Filter is null ? null : BindExpression(query.Filter);
        var having = query.Having is null ? null : BindExpression(query.Having);
        var groupBy = query.GroupBy?.Select(BindExpression).ToArray();
        var windows = query.Windows?.ToDictionary(pair => pair.Key, pair => pair.Value with
        {
            Partition = pair.Value.Partition.Select(BindExpression).ToArray(),
            Order = pair.Value.Order.Select(key => key with { Expression = BindExpression(key.Expression) }).ToArray()
        }, StringComparer.Ordinal);
        var items = query.Items.Select(item => item with { Expression = BindExpression(item.Expression) }).ToArray();
        var distinctOn = query.DistinctOn?.Select(BindExpression).ToArray();
        // A VALUES body's ORDER BY inside a nested WITH node: its scalar subquery runs per row.
        Expression BindValuesOrder(Expression expression)
        {
            Resolved PerRow(Resolved value)
            {
                if (value.Op == "initplan" && value.Subquery is { } cell)
                {
                    cell.DeferOrderScalar();
                    if (cell.PerRow) value = value with { Op = "correlated", NeedsAsync = true };
                }
                var arguments = value.Args.Select(PerRow).ToArray();
                return value with { Args = arguments, NeedsAsync = value.NeedsAsync || arguments.Any(argument => argument.NeedsAsync) };
            }
            Expression Visit(Expression node) => node with { Binding = node.Binding is null ? null : PerRow(node.Binding), Args = node.Args.Select(Visit).ToArray() };
            return Visit(BindExpression(expression));
        }
        // cost.md "Subqueries": only inside a nested WITH node does it run per row.
        var order = query.Order?.Select(key => key with { Expression = query.ValuesQuery && scope?.NestedWith == true ? BindValuesOrder(key.Expression) : BindExpression(key.Expression) }).ToArray();
        return query with { DistinctOn = distinctOn, Items = items, Windows = windows, Filter = filter, Order = order, GroupBy = groupBy, Having = having };
    }
    internal static async IAsyncEnumerable<SqlValue[]> Initialized(Func<ValueTask> initialize, IAsyncEnumerable<SqlValue[]> source,
        [EnumeratorCancellation] CancellationToken cancellationToken)
    {
        await initialize().ConfigureAwait(false);
        await foreach (var row in source.WithCancellation(cancellationToken).ConfigureAwait(false)) yield return row;
    }
    internal static SqlValue In(Resolved expression, Meter meter, SqlValue[]? row)
    {
        expression.Subquery!.Ensure();
        meter.Charge(Costs.OperatorEval);
        return Negate(Membership(Evaluate.Expr(expression.Args[0], meter, row: row), expression.Subquery!.Values, meter), expression.Text == "not");
    }
    internal static async ValueTask<SqlValue> InAsync(Resolved expression, Meter meter, SqlValue[]? row, bool correlated = false)
    {
        var cell = expression.Subquery!;
        if (!correlated) await cell.EnsureAsync().ConfigureAwait(false);
        if (!correlated) meter.Charge(Costs.OperatorEval);
        try
        {
            if (cell.PerRow && !correlated) await cell.Execute(row).ConfigureAwait(false);
            return Negate(Membership(await Evaluate.ExprAsync(expression.Args[0], meter, row: row).ConfigureAwait(false), cell.Values, meter), expression.Text == "not");
        }
        finally { if (cell.PerRow) cell.ReleaseConsumed(); }
    }
    private static SqlValue Negate(SqlValue value, bool negate) => negate && !value.IsNull ? SqlValue.Boolean(!value.AsBoolean()) : value;
    private static SqlValue Membership(SqlValue left, IEnumerable<SqlValue> values, Meter meter)
    {
        var unknown = false; var matched = false;
        foreach (var value in values)
        {
            meter.Charge(Costs.OperatorEval); meter.Guard();
            var equal = Equal(left, value, meter);
            if (equal.IsNull) unknown = true; else if (equal.AsBoolean()) matched = true;
        }
        return matched ? SqlValue.Boolean(true) : unknown ? SqlValue.Null(SqlType.Boolean) : SqlValue.Boolean(false);
    }
    private static SqlValue Equal(SqlValue left, SqlValue right, Meter meter) => left.IsNull || right.IsNull ? SqlValue.Null(SqlType.Boolean) :
        left.Type.Kind == SqlKind.Composite ? OpenExpression.Compare("=", left, right)
        // cost.md "varlen_compare": the per-element walk charges decimal_work, never varlen_compare.
        : SqlValue.Boolean(Evaluate.Compare(left, right, left.Type == SqlType.Decimal || right.Type == SqlType.Decimal ? meter : null) == 0);
}

// One binder per expression input shape. The statement driver initializes independent
// subqueries once, then evaluates correlated nodes through the async expression driver.
internal sealed class SubqueryBinder(BoundColumn[] columns, Database database, DatabaseSnapshot snapshot,
    PendingDatabase? pending, Catalog catalog, Meter meter, CancellationToken cancellationToken, QueryScope? scope = null)
{
    private readonly OuterFrame frame = new(columns);
    private readonly List<SubqueryCell> cells = [];
    internal Expression Bind(Expression expression)
    {
        var bound = Resolve.Bind(SubqueryExecution.Bind(Resolve.BindTypes(expression, catalog, meter.Temporal), frame, database, snapshot, pending,
            catalog, meter, cancellationToken, scope, cells), columns.Concat(scope?.OuterColumns ?? []).ToArray());
        void ResolvedCells(Resolved node)
        {
            if (node.Subquery is { } cell && !cells.Contains(cell)) cells.Add(cell);
            foreach (var argument in node.Args) ResolvedCells(argument);
        }
        void ExpressionCells(Expression node)
        {
            if (node.Binding is { } binding) ResolvedCells(binding);
            foreach (var argument in node.Args) ExpressionCells(argument);
            if (node.Predicate is { } predicate) ExpressionCells(predicate);
        }
        ExpressionCells(bound);
        return bound;
    }
    internal int CellCount => cells.Count;
    // planner.md §3.7: an uncorrelated subquery in an operand that constant folding
    // dropped never runs. Forget the first `count` cells unless `kept` still reaches them.
    internal void Retain(int count, Resolved? kept)
    {
        var reachable = new HashSet<SubqueryCell>(ReferenceEqualityComparer.Instance);
        void Walk(Resolved node)
        {
            if (node.Subquery is { } cell) reachable.Add(cell);
            foreach (var argument in node.Args) Walk(argument);
        }
        if (kept is not null) Walk(kept);
        for (var i = count - 1; i >= 0; i--) if (!reachable.Contains(cells[i])) cells.RemoveAt(i);
    }
    internal async ValueTask Initialize()
    {
        foreach (var cell in cells) await cell.Initialize().ConfigureAwait(false);
    }
}
