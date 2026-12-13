namespace Jed;

// materialized-views.md: a view entry flagged materialized (its definition and dependencies) plus a
// same-named table (its rows). Reading it reads the table; a fill empties the table and runs
// `INSERT INTO mv <body>`, so its rows, cost and errors are that INSERT's.
internal static partial class StatementExecution
{
    private static CatalogView? Matview(Catalog catalog, string name) =>
        (catalog.Views ?? []).FirstOrDefault(view => view.Name == name && view.Materialized);

    // §2 steps 2–4, shared with EXPLAIN CREATE MATERIALIZED VIEW: null when IF NOT EXISTS skips a taken name.
    internal static PreparedRelation? PrepareMatview(Database database, PendingDatabase pending, CreateViewSyntax create, Meter meter, CancellationToken token)
    {
        if (create.Name.StartsWith("jed_", StringComparison.Ordinal)) throw new SqlException(SqlStates.ReservedName, "reserved materialized view name");
        ViewLimits.Validate(create.Query, pending.Catalog, baseDepth: 1);
        _ = ViewDependencies(create.Query, pending.Catalog);
        if (WritableCteExecution.HasWrites(create.Query)) throw new SqlException(SqlStates.FeatureNotSupported, "materialized views must not use data-modifying statements in WITH");
        var query = RelationExecution.Query(create.Query, database, pending.Before, pending, pending.Catalog, meter, token);
        if (pending.Catalog.Scope is { } domains && domains.TryGet("temp", out var temp))
        {
            var dependencies = ViewDependencies(create.Query, domains.BindCatalog(domains.Get("main")));
            if (dependencies.Any(dependency => dependency.Kind switch
            {
                0 => temp.Catalog.Tables.Any(table => table.Name == dependency.Name),
                1 => (temp.Catalog.Views ?? []).Any(item => item.Name == dependency.Name),
                2 => (temp.Catalog.Sequences ?? []).Any(sequence => sequence.Name == dependency.Name), _ => false
            })) throw new SqlException(SqlStates.FeatureNotSupported, "materialized views must not use temporary tables or views");
        }
        if (RelationExistsAnywhere(pending.Catalog, create.Name) || CatalogRelations.IsCatalogName(create.Name))
        {
            if (create.IfNotExists) return null;
            throw new SqlException(SqlStates.DuplicateTable, $"relation \"{create.Name}\" already exists");
        }
        return query;
    }

    private static async ValueTask<StatementResult> CreateMatview(Database database, PendingDatabase pending, CreateViewSyntax create, Meter meter, CancellationToken token)
    {
        if (PrepareMatview(database, pending, create, meter, token) is not { } query) return new([], []);
        // 5. The columns, CREATE TABLE … AS's (create-table-as.md §2/§3).
        foreach (var column in query.Columns) if (CollationRules.Collatable(column.Type)) CollationRules.Require(column.Collation);
        if ((create.Columns?.Length ?? 0) > query.Columns.Length) throw Errors.Syntax("too many column names were specified");
        var columns = query.Columns.Select((column, i) => new CatalogColumn(create.Columns is { } names && i < names.Length ? names[i] : column.Name,
            QueryColumnType(create.Query, column, i, pending.Catalog) with { Domain = null, Plan = null })).ToArray();
        for (var i = 0; i < columns.Length; i++)
        {
            columns[i] = columns[i] with { IntervalFields = columns[i].Type.IntervalFields };
            columns[i] = ColumnCollation(pending, columns[i], query.Columns[i].Collation?.Name, meter);
        }
        if (columns.Select(column => column.Name).Distinct(StringComparer.Ordinal).Count() != columns.Length) throw new SqlException(SqlStates.DuplicateColumn, "duplicate column name");
        foreach (var column in columns)
        {
            var type = column.Type.Type;
            if (type.Identity == "record" || type.Element?.Identity == "record") throw new SqlException(SqlStates.InvalidTableDefinition, "column has pseudo-type record");
            if (type.Kind == SqlKind.Array && type.Element!.Kind is SqlKind.Array or SqlKind.Range) throw Errors.Unsupported("table column type");
        }
        if (columns.Length == 0) throw new SqlException(SqlStates.FeatureNotSupported, "a materialized view must have at least one column");
        // 6. Freeze every `*`.
        var definition = FreezeViewStars(create.Query, create.Definition, database, pending, meter, token);
        try { _ = RelationExecution.Query(new Parser(definition).Parse(), database, pending.Before, pending, pending.Catalog, meter, token); }
        catch (SqlException error) when (error.SqlState == SqlStates.AmbiguousColumn) { throw Errors.Unsupported("stored star expansion has ambiguous names"); }
        var dependencies = ViewDependencies(new Parser(definition).Parse(), pending.Catalog);
        // 7. The table half, then the view half.
        Put(pending, new CatalogTable(create.Name, columns, []));
        var view = new CatalogView(create.Name, columns.Select(column => new CatalogViewColumn(column.Name)).ToArray(), definition, dependencies) { Materialized = true, Populated = create.WithData };
        pending.Catalog = pending.Catalog with { Views = (pending.Catalog.Views ?? []).Append(view).ToArray() };
        if (!create.WithData) return new([], []);
        return await FillMatview(database, pending, create.Name, meter, token).ConfigureAwait(false);
    }

    // §3.1: empty the table half, mark the view populated, then `INSERT INTO mv <body>`.
    private static async ValueTask<StatementResult> FillMatview(Database database, PendingDatabase pending, string name, Meter meter, CancellationToken token)
    {
        var view = Matview(pending.Catalog, name)!;
        var body = ViewQuery(view);
        MatviewGate.CheckQuery(body, pending.Catalog);
        await EmptyMatview(database, pending, name, token).ConfigureAwait(false);
        SetPopulated(pending, name, true);
        return await ExecuteLocalCore(database, pending, new InsertSyntax(name, null, [], [], Source: body) { MatviewFill = true }, meter, token).ConfigureAwait(false);
    }

    private static void SetPopulated(PendingDatabase pending, string name, bool populated)
    {
        pending.Catalog = pending.Catalog with { Views = (pending.Catalog.Views ?? []).Select(view => view.Name == name ? view with { Populated = populated } : view).ToArray() };
        pending.Changed = true;
    }

    private static async ValueTask EmptyMatview(Database database, PendingDatabase pending, string name, CancellationToken token)
    {
        var table = Table(pending.Catalog, name);
        var cleared = await database.Tree(table, pending, pending.Before).ClearAsync(token).ConfigureAwait(false);
        pending.RetiredPages.UnionWith(cleared.RetiredPages);
        pending.Trees.Remove(name); pending.Rewritten.Add(name);
        var empty = table with { Root = 0, RowCount = 0 };
        Put(pending, empty, database.Tree(empty, null, pending.Before));
        var indexes = new List<CatalogIndex>();
        foreach (var index in table.Indexes ?? [])
        {
            var oldIndex = await database.IndexTree(index, pending, pending.Before).ClearAsync(token).ConfigureAwait(false);
            pending.RetiredPages.UnionWith(oldIndex.RetiredPages); if (index.Gist is { } gist) pending.RetiredPages.UnionWith(await gist.PagesAsync(token).ConfigureAwait(false));
            var reset = index with { Root = 0, RootTag = default, Shape = null, Gist = null };
            pending.IndexTrees[index.Name] = database.IndexTree(reset, null, pending.Before);
            indexes.Add(reset);
        }
        if (indexes.Count != 0) Put(pending, empty with { Indexes = indexes.ToArray() });
        StaleStatistics(pending, name);
    }

    // §3.2.
    private static async ValueTask<StatementResult> RefreshMatview(Database database, PendingDatabase pending, RefreshMatviewSyntax refresh, Meter meter, CancellationToken token)
    {
        var name = refresh.Name;
        if (Matview(pending.Catalog, name) is not { } view)
        {
            if (pending.Catalog.Tables.Any(table => table.Name == name)) throw new SqlException(SqlStates.FeatureNotSupported, $"\"{name}\" is not a materialized view");
            if (RelationExists(pending.Catalog, name) || CatalogRelations.IsCatalogName(name)) throw new SqlException(SqlStates.WrongObjectType, $"\"{name}\" is not a table or materialized view");
            throw new SqlException(SqlStates.UndefinedTable, $"relation \"{name}\" does not exist");
        }
        _ = ViewQuery(view);
        if (refresh.Concurrently)
        {
            if (!view.Populated) throw new SqlException(SqlStates.FeatureNotSupported, "CONCURRENTLY cannot be used when the materialized view is not populated");
            if (!refresh.WithData) throw Errors.Syntax("CONCURRENTLY and WITH NO DATA options cannot be used together");
            var table = Table(pending.Catalog, name);
            if (!(table.Indexes ?? []).Any(index => index.Unique && index.Kind == 0 && index.Predicate is null && index.Keys.All(key => key.Expression is null)))
                throw new SqlException(SqlStates.ObjectNotInPrerequisiteState, $"cannot refresh materialized view \"{name}\" concurrently");
        }
        if (!refresh.WithData)
        {
            await EmptyMatview(database, pending, name, token).ConfigureAwait(false);
            SetPopulated(pending, name, false);
            return new([], []);
        }
        _ = await FillMatview(database, pending, name, meter, token).ConfigureAwait(false);
        return new([], []);
    }
}
