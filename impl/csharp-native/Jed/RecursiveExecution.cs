using System.Runtime.CompilerServices;

namespace Jed;

internal static class RecursiveExecution
{
    internal static PreparedRelation Prepare(CteSyntax definition, Database database, DatabaseSnapshot snapshot,
        PendingDatabase? pending, Catalog catalog, Meter meter, CancellationToken cancellationToken, QueryScope scope)
    {
        var cycle = RecursiveDecoration.BindMarks(definition.Cycle, catalog, meter);
        var decorated = definition.Search is not null || cycle is not null;
        var body = definition.Query;
        if (body.Relation is not SetRelation { Operation: "union" } set)
            throw Invalid("recursive CTE requires an anchor UNION recursive term");
        if (body.Order is { Length: > 0 } || body.Limit is not null || body.Offset != 0) throw Errors.Unsupported("recursive body ordering or limit");
        WellFormed(set, definition.Name);
        if (decorated && set.Left.SetQuery) throw Errors.Unsupported("set operation in SEARCH/CYCLE anchor");
        if (decorated && set.Right.SetQuery) throw Errors.Syntax("set operation in SEARCH/CYCLE recursive term");
        StatementExecution.ValidateRecursiveModifiers(definition, set, catalog);
        var anchor = RelationExecution.Query(set.Left, database, snapshot, pending, catalog, meter, cancellationToken, scope: scope);
        var columns = RelationExecution.Alias(anchor.Columns, definition.Name, definition.Columns);
        var decoration = decorated ? RecursiveDecoration.Create(columns, definition.Search, cycle) : null;
        var working = new WorkingRows(meter);
        var stepScope = new QueryScope(scope);
        var workingColumns = decoration?.Columns.Select((column, index) => column with { RecursiveHidden = index >= columns.Length }).ToArray() ?? columns;
        stepScope.Add(definition.Name, new(workingColumns, working.Read(cancellationToken), MemoryOutput: true));
        var stepQuery = set.Right;
        if (decoration is not null)
        {
            string? Self(RelationSyntax? relation) => relation switch
            {
                TableRelation table when table.Name == definition.Name => table.Alias ?? table.Name,
                JoinedRelation join => Self(join.Left) ?? Self(join.Right),
                GroupedRelation group => Self(group.Source),
                _ => null
            };
            var alias = Self(stepQuery.Relation) ?? throw Errors.Unsupported("SEARCH/CYCLE self-reference must be a direct relation");
            stepQuery = stepQuery with { Items = [.. stepQuery.Items, .. decoration.Columns.Skip(columns.Length).Select(column => new SelectItem(new("name", alias + "." + column.Name, []), null))] };
        }
        var step = RelationExecution.Query(stepQuery, database, snapshot, pending, catalog, meter, cancellationToken, scope: stepScope);
        if (step.Columns.Length != workingColumns.Length) throw Errors.Syntax("recursive term has different column count");
        for (var i = 0; i < columns.Length; i++)
        {
            // recursive-cte.md §2: a bare string literal adapts to the anchor type, read once now.
            // recursive-cte.md §2: a bare anchor literal is read as the UNION's common type first, so a
            // malformed one is that type's input error; a well-formed one still changes the column (42804).
            if (columns[i].Literal is { } anchorLiteral && step.Columns[i].Literal is null && Resolve.AdaptsBareLiteral(step.Columns[i].Type) && step.Columns[i].Type != columns[i].Type)
                _ = Resolve.Cast(anchorLiteral.Constant, step.Columns[i].Type);
            if (step.Columns[i].Literal is { } literal && Resolve.AdaptsBareLiteral(columns[i].Type)) _ = Resolve.Cast(literal.Constant, columns[i].Type);
            else if (Resolve.UnifyCommon(columns[i].Type, step.Columns[i].Type) != columns[i].Type)
                throw Errors.Type("recursive term widens its anchor column type");
            if (!set.All) Resolve.RequireOrderable(columns[i].Type);
            var common = CollationRules.Merge(new[] { columns[i].Collation, step.Columns[i].Collation })?.Implicit();
            var anchorCollation = columns[i].Collation?.Implicit();
            if (common?.Name != anchorCollation?.Name || (common?.Conflict ?? false) != (anchorCollation?.Conflict ?? false))
                throw new SqlException("42P21", "recursive term changes its anchor collation");
        }
        async ValueTask Constants()
        {
            if (anchor.InitializeConstants is { } first) await first().ConfigureAwait(false);
            if (step.InitializeConstants is { } second) await second().ConfigureAwait(false);
        }
        var outputColumns = decoration?.Columns ?? columns;
        return new(outputColumns, Run(anchor, step, working, columns, set.All, meter, cancellationToken, decoration),
            Dependencies: (anchor.Dependencies ?? []).Concat(step.Dependencies ?? []).Distinct().ToArray(), InitializeConstants: Constants, MemoryOutput: true);
    }
    private sealed class WorkingRows(Meter meter)
    {
        internal List<SqlValue[]> Rows = [];
        internal async IAsyncEnumerable<SqlValue[]> Read([EnumeratorCancellation] CancellationToken cancellationToken)
        {
            await ValueTask.CompletedTask.ConfigureAwait(false);
            foreach (var row in Rows) { meter.Charge(Costs.CteScanRow); meter.Checkpoint(cancellationToken); meter.Memory.ReserveRow(row); yield return row.ToArray(); }
        }
    }
    private static async IAsyncEnumerable<SqlValue[]> Run(PreparedRelation anchor, PreparedRelation step, WorkingRows working,
        BoundColumn[] columns, bool all, Meter meter, [EnumeratorCancellation] CancellationToken cancellationToken, RecursiveDecoration? decoration)
    {
        var seen = new HashSet<byte[]>(ByteKeyComparer.Instance); long seenBytes = 0;
        async ValueTask<List<SqlValue[]>> Collect(PreparedRelation source)
        {
            var result = new List<SqlValue[]>(); var produced = new List<SqlValue[]>();
            if (source.Initialize is { } initialize) await initialize().ConfigureAwait(false);
            await foreach (var values in source.Rows.WithCancellation(cancellationToken).ConfigureAwait(false))
            {
                var hostCost = 0L;
                for (var i = 0; i < values.Length && i < columns.Length; i++) hostCost += HostCasts.ConversionCost(values[i], columns[i].Type);
                if (hostCost != 0) { meter.Charge(hostCost); meter.Guard(); }
                var row = values.Select((value, i) => i < columns.Length ? Resolve.Cast(value, columns[i].Type) : value).ToArray();
                if (decoration is not null)
                {
                    var initial = ReferenceEquals(source, anchor);
                    if (!initial && decoration.Keep is { } keep)
                    {
                        var accepted = Evaluate.Expr(keep, meter, filter: true, row: row);
                        if (accepted.IsNull || !accepted.AsBoolean())
                        { if (source.MemoryOutput && meter.Memory.Enabled) meter.Memory.Release(MemorySize.RowBytes(values)); continue; }
                    }
                    var expressions = initial ? decoration.Anchor : decoration.Step;
                    var added = expressions.Select(expression => Evaluate.Expr(expression, meter, row: row)).ToArray();
                    row = [.. row.Take(columns.Length), .. added]; meter.Checkpoint(cancellationToken);
                }
                // memory.md §5.3: the term's rows are charged as it produces them; the scan
                // copies it took are released when it finishes, before dedup runs below.
                if (meter.Memory.Enabled)
                {
                    var bytes = MemorySize.RowBytes(row);
                    if (!source.MemoryOutput) meter.Memory.Reserve(bytes);
                    else
                    {
                        var oldBytes = MemorySize.RowBytes(values);
                        if (bytes > oldBytes) meter.Memory.Reserve(bytes - oldBytes); else meter.Memory.Release(oldBytes - bytes);
                    }
                }
                produced.Add(row);
            }
            // Rows in the order the term produced them: a duplicate is released at once; a kept
            // row reserves its dedup entry, then its result copy, and is the next working table.
            foreach (var row in produced)
            {
                if (!all)
                {
                    foreach (var value in row) GroupExecution.ChargeKey(value, meter);
                    if (!seen.Add(GroupExecution.EncodedIdentity(row)))
                    { if (meter.Memory.Enabled) meter.Memory.Release(MemorySize.RowBytes(row)); continue; }
                    if (meter.Memory.Enabled) { var bytes = MemorySize.EntryBytes(row); meter.Memory.Reserve(bytes); seenBytes = Meter.Add(seenBytes, bytes); }
                }
                if (meter.Memory.Enabled) meter.Memory.Reserve(MemorySize.RowBytes(row));
                result.Add(row);
            }
            return result;
        }
        void ReleaseRows(IEnumerable<SqlValue[]> rows)
        {
            if (meter.Memory.Enabled) foreach (var row in rows) meter.Memory.Release(MemorySize.RowBytes(row));
        }
        try
        {
            working.Rows = await Collect(anchor).ConfigureAwait(false);
            while (working.Rows.Count != 0)
            {
                foreach (var row in working.Rows) yield return row.ToArray();
                meter.Checkpoint(cancellationToken);
                var next = await Collect(step).ConfigureAwait(false);
                ReleaseRows(working.Rows); working.Rows = next;
            }
        }
        finally { ReleaseRows(working.Rows); working.Rows = []; meter.Memory.Release(seenBytes); }
    }
    private enum Context { NonRecursive, Ok, Subquery, OuterJoin, Intersect, Except }
    // recursive-cte.md §6: PostgreSQL's checkWellFormedRecursion walk, one context per
    // position; the first offending reference is reported, then aggregates over it.
    private static void WellFormed(SetRelation set, string name)
    {
        var count = 0; var readers = new List<SelectSyntax>();
        void Query(SelectSyntax query, Context context)
        {
            var shadowed = false;
            foreach (var local in query.With ?? [])
            {
                if (query.Recursive && local.Name == name) shadowed = true;
                if (!shadowed) Query(local.Query, context);
                if (local.Name == name) shadowed = true;
            }
            if (shadowed) return;
            if (query.Relation is SetRelation operation && query.SetQuery)
            {
                var (left, right) = context != Context.Ok ? (context, context) : (operation.Operation, operation.All) switch
                {
                    ("intersect", true) => (Context.Intersect, Context.Intersect),
                    ("except", false) => (Context.Ok, Context.Except),
                    ("except", true) => (Context.Except, Context.Except),
                    _ => (Context.Ok, Context.Ok)
                };
                Query(operation.Left, left); Query(operation.Right, right);
                return;
            }
            foreach (var item in query.Items) Expression(item.Expression);
            if (query.Relation is null && query.Table == name) Reference(context, query);
            Relation(query.Relation, context, query);
            if (query.Filter is { } filter) Expression(filter);
            foreach (var key in query.GroupBy ?? []) Expression(key);
            if (query.Having is { } having) Expression(having);
        }
        void Relation(RelationSyntax? source, Context context, SelectSyntax owner)
        {
            switch (source)
            {
                case TableRelation table when table.Name == name: Reference(context, owner); break;
                case DerivedRelation derived: Query(derived.Query, context); break;
                case LateralRelation lateral: Relation(lateral.Source, context, owner); break;
                case AliasedRelation aliased: Relation(aliased.Source, context, owner); break;
                case GroupedRelation group: Relation(group.Source, context, owner); break;
                case SetRelation operation: Query(operation.Left, context); Query(operation.Right, context); break;
                case JoinedRelation join:
                    var ok = context == Context.Ok;
                    Relation(join.Left, ok && join.Kind is "right" or "full" ? Context.OuterJoin : context, owner);
                    Relation(join.Right, ok && join.Kind is "left" or "full" ? Context.OuterJoin : context, owner);
                    if (join.On is { } on) Expression(on);
                    break;
                case FunctionRelation function: Expression(function.Function); break;
                case ValuesRelation values: foreach (var row in values.Values) foreach (var value in row) Expression(value); break;
            }
        }
        // An expression reaches the CTE only through a sublink: within a subquery.
        void Expression(Expression expression)
        {
            if (expression.Query is { } nested) Query(nested, Context.Subquery);
            foreach (var child in expression.Args) Expression(child);
            if (expression.Predicate is { } predicate) Expression(predicate);
            foreach (var key in expression.AggregateOrder ?? []) Expression(key.Expression);
        }
        void Reference(Context context, SelectSyntax owner)
        {
            switch (context)
            {
                case Context.NonRecursive: throw Invalid($"recursive reference to query \"{name}\" must not appear within its non-recursive term");
                case Context.Subquery: throw Invalid($"recursive reference to query \"{name}\" must not appear within a subquery");
                case Context.OuterJoin: throw Invalid($"recursive reference to query \"{name}\" must not appear within an outer join");
                case Context.Intersect: throw Invalid($"recursive reference to query \"{name}\" must not appear within INTERSECT");
                case Context.Except: throw Invalid($"recursive reference to query \"{name}\" must not appear within EXCEPT");
            }
            if (++count > 1) throw Invalid($"recursive reference to query \"{name}\" must not appear more than once");
            readers.Add(owner);
        }
        Query(set.Left, Context.NonRecursive);
        Query(set.Right, Context.Ok);
        foreach (var reader in readers)
            if (reader.Items.Any(item => Aggregate(item.Expression)) || reader.Having is { } having && Aggregate(having))
                throw Invalid("aggregate functions are not allowed in a recursive query's recursive term");
        static bool Aggregate(Expression expression) => AggregateResolve.IsAggregate(expression) || expression.Args.Any(Aggregate);
    }
    // recursive-cte.md §3: a RECURSIVE list plans in PostgreSQL's TopologicalSort order;
    // a cycle between CTEs is mutual recursion (0A000).
    internal static CteSyntax[] DependencyOrder(CteSyntax[] definitions)
    {
        var order = definitions.ToArray();
        bool Reads(CteSyntax reader, CteSyntax target) => reader != target && CteBuffer.References(reader.Query, target.Name) > 0;
        for (var position = 0; position < order.Length; position++)
        {
            var found = -1;
            for (var candidate = position; candidate < order.Length && found < 0; candidate++)
                if (order.Skip(position).All(other => other == order[candidate] || !Reads(order[candidate], other))) found = candidate;
            if (found < 0) throw Errors.Unsupported("mutual recursion between WITH items is not implemented");
            (order[position], order[found]) = (order[found], order[position]);
        }
        return order;
    }
    private static SqlException Invalid(string message) => new(SqlStates.InvalidRecursion, message);
}
