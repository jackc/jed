using System.Runtime.CompilerServices;

namespace Jed;

internal sealed record CteSyntax(string Name, string[]? Columns, SelectSyntax Query, bool? Materialized, StatementSyntax? Mutation = null, SearchSyntax? Search = null, CycleSyntax? Cycle = null);
internal sealed record WithStatementSyntax(CteSyntax[] Definitions, bool Recursive, StatementSyntax Body) : StatementSyntax;
internal sealed class QueryScope(QueryScope? parent = null, OuterFrame? frame = null, bool sameLevel = false, bool forbidden = false)
{
    // cost.md "Subqueries": inside a nested WITH node (any WITH but the statement's own
    // leading one) an uncorrelated subquery runs with its body, per run.
    internal bool NestedWith { get; init; } = parent?.NestedWith ?? false;
    internal BoundColumn[] OuterColumns { get; } = Columns(parent, frame, sameLevel, forbidden);
    private static BoundColumn[] Columns(QueryScope? parent, OuterFrame? frame, bool sameLevel, bool forbidden)
    {
        if (frame is null) return parent?.OuterColumns ?? [];
        var current = frame.Columns.Select((column, slot) => column with
        {
            Outer = new(frame, slot), Level = 1, LateralForbidden = forbidden || column.LateralForbidden,
            Projection = column.Projection is { } projection ? frame.Lift(projection) : null
        });
        var inherited = parent?.OuterColumns ?? [];
        return sameLevel ? inherited.Concat(current).ToArray() :
            current.Concat(inherited.Select(column => column with { Level = column.Level + 1 })).ToArray();
    }
    private readonly Dictionary<string, PreparedRelation> relations = new(StringComparer.Ordinal);
    internal bool TryGet(string name, out PreparedRelation relation)
    {
        if (relations.TryGetValue(name, out relation!)) return true;
        if (parent is not null) return parent.TryGet(name, out relation);
        relation = null!; return false;
    }
    internal void Add(string name, PreparedRelation relation) => relations.Add(name, relation);
}

internal sealed class CteBuffer(PreparedRelation source, Meter meter)
{
    internal ValueTask InitializeConstants() => source.InitializeConstants?.Invoke() ?? ValueTask.CompletedTask;
    internal OuterFrame[] Dependencies => source.Dependencies ?? [];
    private List<SqlValue[]>? rows;
    private long[]? versions;
    private long heldBytes;
    internal void Release() { meter.Memory.Release(heldBytes); heldBytes = 0; rows = null; versions = null; }
    internal async ValueTask Materialize(CancellationToken cancellationToken)
    {
        var current = (source.Dependencies ?? []).Select(frame => frame.Version).ToArray();
        if (rows is not null && versions is not null && versions.SequenceEqual(current)) return;
        Release();
        var collected = new List<SqlValue[]>();
        await foreach (var row in source.Rows.WithCancellation(cancellationToken).ConfigureAwait(false))
        {
            if (meter.Memory.Enabled)
            {
                var bytes = MemorySize.RowBytes(row); if (!source.MemoryOutput) meter.Memory.Reserve(bytes);
                heldBytes = Meter.Add(heldBytes, bytes);
            }
            collected.Add(row);
        }
        rows = collected; versions = current;
    }
    internal async IAsyncEnumerable<SqlValue[]> Read([EnumeratorCancellation] CancellationToken cancellationToken)
    {
        await Materialize(cancellationToken).ConfigureAwait(false);
        foreach (var row in rows!) { meter.Charge(Costs.CteScanRow); meter.Checkpoint(cancellationToken); meter.Memory.ReserveRow(row); yield return row.ToArray(); }
    }
    internal static async IAsyncEnumerable<SqlValue[]> DisposeAfter(IReadOnlyList<CteBuffer> buffers, IAsyncEnumerable<SqlValue[]> source,
        [EnumeratorCancellation] CancellationToken cancellationToken)
    {
        try { await foreach (var row in source.WithCancellation(cancellationToken).ConfigureAwait(false)) yield return row; }
        finally { foreach (var buffer in buffers) buffer.Release(); }
    }
    internal static async IAsyncEnumerable<SqlValue[]> Initialize(CteBuffer[] buffers, IAsyncEnumerable<SqlValue[]> source,
        [EnumeratorCancellation] CancellationToken cancellationToken)
    {
        foreach (var buffer in buffers) await buffer.Materialize(cancellationToken).ConfigureAwait(false);
        await foreach (var row in source.WithCancellation(cancellationToken).ConfigureAwait(false)) yield return row;
    }
    internal static int References(SelectSyntax query, string name)
    {
        int Source(RelationSyntax? relation) => relation switch
        {
            LateralRelation lateral => Source(lateral.Source),
            AliasedRelation aliased => Source(aliased.Source),
            TableRelation named => named.Name == name ? 1 : 0,
            DerivedRelation derived => References(derived.Query, name),
            GroupedRelation group => Source(group.Source),
            JoinedRelation join => Source(join.Left) + Source(join.Right) + ExpressionReferences(join.On),
            FunctionRelation function => ExpressionReferences(function.Function),
            ValuesRelation values => values.Values.Sum(row => row.Sum(ExpressionReferences)),
            SetRelation set => References(set.Left, name) + References(set.Right, name),
            _ => 0
        };
        var definitions = 0; var shadowed = false;
        foreach (var local in query.With ?? [])
        {
            if (query.Recursive && local.Name == name) shadowed = true;
            if (!shadowed) definitions += References(local.Query, name);
            if (local.Name == name) shadowed = true;
        }
        if (shadowed) return definitions;
        int ExpressionReferences(Expression? expression) => expression is null ? 0 : ReferencesInExpression(expression, name);
        return Source(query.Relation) + Clauses(query).Sum(ExpressionReferences) + definitions;
    }
    internal static int ReferencesInExpression(Expression expression, string name) =>
        (expression.Query is null ? 0 : References(expression.Query, name)) +
        Children(expression).Sum(child => ReferencesInExpression(child, name));
    internal static IEnumerable<Expression> Clauses(SelectSyntax query)
    {
        foreach (var item in query.Items) yield return item.Expression;
        if (query.Filter is { } filter) yield return filter;
        if (query.Having is { } having) yield return having;
        foreach (var expression in query.DistinctOn ?? []) yield return expression;
        foreach (var expression in query.GroupBy ?? []) yield return expression;
        foreach (var key in query.Order ?? []) yield return key.Expression;
        foreach (var window in query.Windows?.Values.AsEnumerable() ?? [])
            foreach (var expression in Window(window)) yield return expression;
        if (query.LimitExpression is { } limit) yield return limit;
        if (query.OffsetExpression is { } offset) yield return offset;
    }
    internal static IEnumerable<Expression> Children(Expression expression)
    {
        foreach (var child in expression.Args) yield return child;
        if (expression.Predicate is { } predicate) yield return predicate;
        foreach (var key in expression.AggregateOrder ?? []) yield return key.Expression;
        if (expression.Window is { } window)
            foreach (var child in Window(window)) yield return child;
    }
    private static IEnumerable<Expression> Window(WindowSyntax window)
    {
        foreach (var expression in window.Partition) yield return expression;
        foreach (var key in window.Order) yield return key.Expression;
        if (window.Frame?.Start.Offset is { } start) yield return start;
        if (window.Frame?.End.Offset is { } end) yield return end;
    }
}

internal sealed partial class Parser
{
    private SelectSyntax WithQuery() => WithStatement() as SelectSyntax ?? throw Errors.Unsupported("data-modifying WITH requires the statement top level");
    private Expression CycleConstant()
    {
        if (Is("+") || Is("-") || Is("cast") || Is("(")) throw Errors.Syntax("CYCLE mark requires an unsigned constant");
        var expression = Expr(100);
        if (expression.Op is not ("integer" or "decimal" or "text" or "boolean" or "null") &&
            !(expression.Op == "cast" && expression.Args.Length == 1 && expression.Args[0].Op == "text"))
            throw Errors.Syntax("CYCLE mark requires a constant");
        return expression;
    }
    private StatementSyntax WithStatement()
    {
        var primaryInto = intoAllowed; intoAllowed = false;
        var recursive = Eat("recursive"); var definitions = new List<CteSyntax>();
        do
        {
            var name = Name(); string[]? columns = null;
            if (definitions.Any(definition => definition.Name == name)) throw new SqlException(SqlStates.DuplicateAlias, "duplicate CTE name");
            if (Eat("(")) { var names = new List<string>(); do { names.Add(Name()); } while (Eat(",")); Expect(")"); columns = names.ToArray(); }
            Expect("as"); bool? materialized = Eat("materialized") ? true : null;
            if (Eat("not")) { Expect("materialized"); materialized = false; }
            Expect("("); nesting++; Depth(nesting);
            StatementSyntax body = Is("insert") || Is("update") || Is("delete") || Is("merge") ? OtherStatement() : Select();
            Expect(")"); nesting--;
            SearchSyntax? search = null; CycleSyntax? cycle = null;
            if (Eat("search"))
            {
                var breadth = Eat("breadth"); if (!breadth) Expect("depth"); Expect("first"); Expect("by");
                var keys = new List<string>(); do { keys.Add(Name()); } while (Eat(","));
                Expect("set"); search = new(breadth, keys.ToArray(), Name());
            }
            if (Eat("cycle"))
            {
                var keys = new List<string>(); do { keys.Add(Name()); } while (Eat(","));
                Expect("set"); var mark = Name(); Expression marked = new("boolean", "true", []), normal = new("boolean", "false", []);
                if (Eat("to")) { marked = CycleConstant(); Expect("default"); normal = CycleConstant(); }
                Expect("using"); cycle = new(keys.ToArray(), mark, marked, normal, Name());
            }
            if ((search is not null || cycle is not null) && (!recursive || body is not SelectSyntax)) throw Errors.Syntax("SEARCH/CYCLE requires a recursive query");
            definitions.Add(body is SelectSyntax query ? new(name, columns, query, materialized, Search: search, Cycle: cycle) : new(name, columns, new([], null, null, 0), materialized, body));
        } while (Eat(","));
        var mutation = Is("insert") || Is("update") || Is("delete") || Is("merge");
        intoAllowed = primaryInto && !mutation;
        StatementSyntax result = mutation ? OtherStatement() : Select();
        if (result is SelectSyntax { With.Length: > 0 }) throw Errors.Syntax("multiple WITH clauses");
        return result is SelectSyntax queryResult ? queryResult with { With = definitions.ToArray(), Recursive = recursive } : new WithStatementSyntax(definitions.ToArray(), recursive, result);
    }
}
