namespace Jed;

public sealed partial class Database
{
    internal ValueTask<GistTree> GistAsync(CatalogTable table, CatalogIndex index, PendingDatabase? pending, DatabaseSnapshot snapshot, CancellationToken token)
    {
        if (index.Domain is { } domain) return domain.Database.GistAsync(table with { Domain = null }, index with { Domain = null }, domain.Pending, domain.Snapshot, token);
        return GistTree.BuildAsync(IndexTree(index, pending, snapshot), index.Keys.Select(key => table.Columns[key.Column].Type).ToArray(), token);
    }
}
internal static partial class StatementExecution
{
    private static IndexedRecord? GistRecord(CatalogTable table, CatalogIndex index, StorageRecord record, SqlValue[] values, Meter meter, Catalog catalog)
    {
        using var unmetered = meter.SuppressCost();
        if (ResolveIndexPredicate(table, index, catalog) is { } predicate && !QueryExecution.Keeps(predicate, values, meter)) return null;
        var bound = GistBounds.FromValues(index.Keys.Select(key => values[key.Column]).ToArray(), index.Keys.Select(key => table.Columns[key.Column].Type).ToArray());
        return bound is null ? null : new(new(GistTree.LeafKey(bound, record.Key), []), [], false);
    }
    private static async ValueTask<StatementResult> CreateGist(Database database, PendingDatabase pending, CatalogTable table,
        CreateIndexSyntax create, Meter meter, CancellationToken token)
    {
        var keys = new List<CatalogIndexKey>();
        foreach (var key in create.Keys)
        {
            var resolved = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(key.Expression, pending.Catalog, meter.Temporal), Columns(table)));
            if (resolved.Op != "column") throw Errors.Unsupported("GiST expression index");
            GistBounds.ValidateType(resolved.Type, table.Columns[resolved.Slot].Type);
            if (key.Ordered || key.Options != 0) throw Errors.Unsupported("GiST ordering options");
            keys.Add(new(resolved.Slot));
        }
        // gist.md §5.1/§5.2: no uniqueness; up to 32 key columns (54011); an optional partial predicate.
        if (create.Unique) throw new SqlException(SqlStates.FeatureNotSupported, "access method gist does not support unique indexes");
        if (keys.Count > 32) throw new SqlException(SqlStates.TooManyColumns, "cannot use more than 32 columns in an index");
        var dependencies = new List<Resolved>();
        if (create.Predicate is { } predicate)
        {
            ValidateStoredExpression(predicate, immutable: true); var resolved = Resolve.Expr(Resolve.Bind(Resolve.BindTypes(predicate, pending.Catalog, meter.Temporal), Columns(table)));
            if (!resolved.Type.IsBooleanContext()) throw Errors.Type("index predicate requires boolean");
            ValidateIndexDependencies(resolved); PinExpressionCollations(pending, resolved, meter); dependencies.Add(resolved);
        }
        if (create.Name is { } explicitName && (create.Attached ? RelationExists(pending.Catalog, explicitName) : RelationExistsAnywhere(pending.Catalog, explicitName)))
        { if (create.IfNotExists) return new([], []); throw new SqlException(SqlStates.DuplicateTable, "relation already exists"); }
        var parts = keys.Select(key => table.Columns[key.Column].Name).ToList(); var used = new HashSet<string>(StringComparer.Ordinal);
        for (var i = 0; i < parts.Count; i++)
        {
            var original = parts[i]; var suffix = 0;
            while (!used.Add(parts[i])) parts[i] = original + (++suffix).ToString(System.Globalization.CultureInfo.InvariantCulture);
        }
        var name = create.Name ?? GeneratedName(table.Name, string.Join('_', parts), "idx", candidate => RelationExists(pending.Catalog, candidate));
        var index = PinIndexDependencies(new CatalogIndex(name, keys.ToArray(), Kind: 2, Predicate: create.PredicateText), dependencies, meter);
        await BuildIndex(database, pending, table, index, meter, token).ConfigureAwait(false);
        Put(pending, table with { Indexes = (table.Indexes ?? []).Append(index).OrderBy(item => item.Name, Utf8NameComparer.Instance).ToArray() });
        return new([], []);
    }
}
