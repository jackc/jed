using static Jed.IntegrityKinds;

namespace Jed;

internal sealed partial class IntegrityWalk
{
    private async IAsyncEnumerable<(StorageRecord Record, SqlValue[] Values)> Rows(CatalogTable table)
    {
        var tree = database.Tree(table, null, snapshot);
        if (table.Shape is null) yield break;
        var pending = new Stack<StorageTreeShape>();
        pending.Push(table.Shape);
        var schema = table.LeafSchema();
        while (pending.TryPop(out var shape))
        {
            if (!shape.IsLeaf)
            {
                for (var i = shape.Children.Length - 1; i >= 0; i--) pending.Push(shape.Children[i]);
                continue;
            }
            var bytes = await Pager.ReadPageAsync(new StoragePageReference(shape.Page, shape.Tag), token).ConfigureAwait(false);
            var leaf = StorageLeaf.Inspect(bytes, schema, Pager.Encrypted);
            for (var i = 0; i < leaf.Count; i++)
            {
                token.ThrowIfCancellationRequested();
                var record = leaf.Record(i);
                yield return (record, table.DecodeRow(await tree.MaterializeRecordAsync(record, token).ConfigureAwait(false)));
            }
        }
    }

    private string? DefinitionSkip(CatalogTable table, CatalogIndex index)
    {
        try { StatementExecution.ParseIndexDefinitions(index); }
        catch (SqlException) { return UnparsableDefinition; }
        foreach (var pin in index.HostDependencies ?? [])
            foreach (var type in pin.Arguments.Append(pin.Result))
                if (type.Host is { } host && (Catalog.BoundEnvironment?.FindType(host.Name) is not { } current ||
                    !HostDependencies.SameIdentity(host, current))) return MissingHostType;
        foreach (var key in index.Keys)
        {
            if (key.Opclass is { } pin && (index.Kind == 1 ? CatalogOpclass.Gin(pin.Type) : CatalogOpclass.Resolve(pin.Type, pin.Name)) != pin)
                return MissingHostType;
            if (key.Expression is null && table.Columns[key.Column].Type.Type is { } type &&
                (type.Element ?? type).Host?.MissingKey == true) return MissingHostType;
        }
        try { StatementExecution.VerifyIndexHostDependencies(index, Catalog); }
        catch (SqlException) { return MissingHostFunction; }
        if (!StatementExecution.IndexDependenciesUsable(index, Catalog) ||
            index.Keys.Any(key => key.CollationSkew || key.Expression is null && table.Columns[key.Column].CollationSkew)) return MissingLoadedData;
        return null;
    }

    private async Task Agreement(CatalogTable table, CatalogIndex index, long count)
    {
        var skip = DefinitionSkip(table, index) ?? (unreadable.Contains(table.Name) ? TableUnreadable :
            damaged.Contains(index.Name) ? IndexUnreadable : null);
        if (skip is not null) { skipped.Add(new(index.Name, skip)); return; }

        var tree = database.IndexTree(index, null, snapshot);
        long found = 0;
        await foreach (var (record, values) in Rows(table).ConfigureAwait(false))
        {
            var meter = Meter();
            byte[][] entries;
            try
            {
                if (index.Kind == 1)
                    entries = StatementExecution.GinIncludes(table, index, values, meter, Catalog)
                        ? GinIndex.Terms(table, index, values).ToArray() : [];
                else
                    entries = StatementExecution.IndexRecord(table, index, record, values, meter, Catalog) is { } entry
                        ? [entry.Record.Key] : [];
            }
            catch (SqlException error) when (error.SqlState != SqlStates.QueryCanceled)
            { Report(IndexEntryError, index.Name, key: record.Key, detail: error.Message); continue; }
            foreach (var entry in entries)
            {
                var present = index.Kind switch
                {
                    1 => await Posting(tree, entry, record.Key).ConfigureAwait(false),
                    2 => await GistContains(index, table, entry).ConfigureAwait(false),
                    _ => await tree.FindAsync(entry, token).ConfigureAwait(false) is not null
                };
                if (present) found++;
                else Report(IndexEntryMissing, index.Name, key: record.Key);
            }
        }
        if (found != count) Report(IndexEntryCountMismatch, index.Name);
    }
    private async Task<bool> Posting(StorageTree tree, byte[] term, byte[] key)
    {
        await foreach (var run in tree.ScanRangeAsync([..term, ..key], true, null, false, cancellationToken: token).ConfigureAwait(false))
        {
            if (!run.Key.AsSpan().StartsWith(term)) return false;
            try { return GinRuns.Decode(run.Key, term.Length).Any(candidate => candidate.AsSpan().SequenceEqual(key)); }
            catch (SqlException error) when (error.SqlState == SqlStates.DataCorrupted) { return false; }
        }
        return false;
    }
    private async Task<bool> GistContains(CatalogIndex index, CatalogTable table, byte[] key)
    {
        var tree = index.Gist;
        if (tree?.Root is null) return false;
        var target = GistTree.LeafEntry(key, index.Keys.Select(element => element.GistType(table)).ToArray());
        var path = new HashSet<uint>();
        async Task<bool> Visit(GistNode node, int depth)
        {
            node = await tree.ReadAsync(node, path, depth, token).ConfigureAwait(false);
            foreach (var entry in node.Entries)
                if (entry.Child is { } child)
                {
                    if (entry.Bound.Covers(target.Bound) && await Visit(child, depth + 1).ConfigureAwait(false)) return true;
                }
                else if (entry.Key.AsSpan().SequenceEqual(target.Key) && entry.Bound.Encode().AsSpan().SequenceEqual(target.Bound.Encode())) return true;
            path.Remove(node.Reference.Page);
            return false;
        }
        return await Visit(tree.Root, 0).ConfigureAwait(false);
    }
}
