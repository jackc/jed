using System.Buffers.Binary;
using static Jed.IntegrityKinds;

namespace Jed;

internal sealed partial class IntegrityWalk
{
    private void Keys(string obj, uint page, IReadOnlyList<byte[]> keys, byte[]? lower, byte[]? upper)
    {
        for (var i = 1; i < keys.Count; i++)
            if (keys[i - 1].AsSpan().SequenceCompareTo(keys[i]) >= 0)
            { Report(KeysUnordered, obj, page); break; }
        if (keys.Any(key => lower is not null && key.AsSpan().SequenceCompareTo(lower) < 0 ||
                            upper is not null && key.AsSpan().SequenceCompareTo(upper) >= 0))
            Report(SeparatorViolation, obj, page);
    }

    private async Task<long> Tree(CatalogTable table, CatalogIndex? index)
    {
        var obj = index?.Name ?? table.Name;
        var schema = index is null ? table.LeafSchema() : new StorageLeafSchema([]);
        var tree = database.Tree(table, null, snapshot);
        int? leafDepth = null;
        long count = 0;
        async ValueTask Visit(StoragePageReference reference, int depth, byte[]? lower, byte[]? upper)
        {
            var page = reference.Page;
            if (!Reach(obj, page)) return;
            try
            {
                if (depth >= 256) throw StorageFormat.Corrupt("tree depth limit exceeded");
                var bytes = await Pager.ReadPageAsync(reference, token).ConfigureAwait(false);
                var header = StorageFormat.ParsePage(bytes.Span, !Pager.Encrypted);
                if (header.Type == 3)
                {
                    var node = StorageInterior.Parse(bytes.Span, Meta.PageCount, Pager.Encrypted, page, Meta.Remap);
                    Keys(obj, page, node.Separators, lower, upper);
                    for (var i = 0; i < node.Children.Length; i++)
                        await Visit(new(node.Children[i], node.Tags?[i] ?? default), depth + 1,
                            i == 0 ? lower : node.Separators[i - 1], i >= node.Separators.Length ? upper : node.Separators[i]).ConfigureAwait(false);
                    return;
                }
                if (header.Type != 2) { Report(PageTypeWrong, obj, page); unreadable.Add(obj); return; }
                var leaf = StorageLeaf.Inspect(bytes, schema, Pager.Encrypted);
                leafDepth ??= depth;
                if (depth != leafDepth) Report(TreeDepthUneven, obj, page);
                var records = Enumerable.Range(0, leaf.Count).Select(leaf.Record).ToArray();
                Keys(obj, page, records.Select(row => row.Key).ToArray(), lower, upper);
                var width = (bytes.Span[16] & 1) == 0 ? 0 : BinaryPrimitives.ReadUInt16BigEndian(bytes.Span[17..]);
                if (!StorageLeaf.IsCanonical(schema with { FixedKeyWidth = width }, records, bytes.Span.Slice(16, Pager.PayloadCapacity)))
                    Report(LeafNotCanonical, obj, page);
                foreach (var record in records)
                {
                    token.ThrowIfCancellationRequested();
                    count += index?.Kind == 1 ? GinRuns.PostingCount(record.Key) : 1;
                    if (index is not null) continue;
                    rows++;
                    var chain = false;
                    try
                    {
                        for (var i = 0; i < record.Cells.Length; i++)
                            if (schema.Columns[i].Width == 0 && StorageLargeValues.External(record.Cells[i]))
                            {
                                chain = true;
                                await StorageLargeValues.WalkChainAsync(record.Cells[i]!, Pager, Meta.PageCount,
                                    (id, _) => Reach(obj, id, record.Key), token).ConfigureAwait(false);
                            }
                        var stored = await tree.MaterializeRecordAsync(record, token).ConfigureAwait(false);
                        chain = false;
                        var values = table.DecodeRow(stored);
                        if (table.PrimaryKey.Length > 0 && !table.Columns.Any(column => column.Type.Type.Host?.MissingKey == true) &&
                            !table.PrimaryKey.SelectMany(i => KeyEncoding.Encode(values[i], collation: table.Columns[i].CollationData, use: table.Columns[i].Type)).SequenceEqual(record.Key))
                            Report(RowKeyNotPrimaryKey, obj, page, record.Key);
                    }
                    catch (SqlException error) when (error.SqlState != SqlStates.IoError && error.SqlState != SqlStates.QueryCanceled)
                    { unreadable.Add(obj); Report(chain ? OverflowChainCorrupt : ValueUndecodable, obj, page, record.Key, error.Message); }
                }
            }
            catch (SqlException error) when (error.SqlState == SqlStates.DataCorrupted)
            { Report(PageCorrupt, obj, page, detail: error.Message); unreadable.Add(obj); }
        }
        var root = index?.Root ?? table.Root;
        if (root != 0) await Visit(new(root, index?.RootTag ?? table.RootTag), 0, null, null).ConfigureAwait(false);
        return count;
    }

    private async Task<long> Gist(CatalogTable table, CatalogIndex index)
    {
        if (index.Root == 0) return 0;
        var tree = GistTree.Open(Pager, table, index, Meta.PageCount)!;
        long count = 0;
        int? leafDepth = null;
        var path = new HashSet<uint>();
        async ValueTask Visit(GistNode node, int depth, GistBounds? parent)
        {
            var page = node.Reference.Page;
            if (!Reach(index.Name, page)) return;
            try
            {
                node = await tree.ReadAsync(node, path, depth, token).ConfigureAwait(false);
                if (node.Leaf)
                {
                    leafDepth ??= depth;
                    if (depth != leafDepth) Report(TreeDepthUneven, index.Name, page);
                    count += node.Entries.Length;
                }
                if (parent is not null && node.Entries.Any(entry => !parent.Covers(entry.Bound)))
                    Report(GistBoundsViolation, index.Name, page);
                foreach (var entry in node.Entries)
                    if (entry.Child is { } child) await Visit(child, depth + 1, entry.Bound).ConfigureAwait(false);
            }
            catch (SqlException error) when (error.SqlState == SqlStates.DataCorrupted)
            { Report(PageCorrupt, index.Name, page, detail: error.Message); unreadable.Add(index.Name); }
            finally { path.Remove(page); }
        }
        await Visit(tree.Root!, 0, null).ConfigureAwait(false);
        return count;
    }
}
