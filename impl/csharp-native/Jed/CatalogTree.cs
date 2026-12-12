using System.Text;

namespace Jed;

internal sealed record CatalogEntry(byte[] Key, byte[] Body);

// Format v56: the catalog is one more copy-on-write table tree whose records
// are the catalog's entries (format.md *Catalog*, catalog-tree.md). A record's
// key is `group ‖ name_key ‖ suffix` used as the storage key as it is; its one
// value column is the entry body as a never-NULL bytea.
internal static class CatalogTree
{
    internal static readonly StorageLeafSchema Schema = new([new StorageColumn(Dictionary: true)]);
    internal static readonly byte[] DatabaseKey = [0];
    private static readonly UTF8Encoding StrictUtf8 = new(false, true);

    internal static byte[] Key(byte group, string name, int column = -1, byte kind = 0, int item = 0)
    {
        var bytes = TextEncoding.Utf8.GetBytes(name);
        var key = new List<byte>(bytes.Length + 8) { group };
        foreach (var value in bytes)
        {
            key.Add(value);
            if (value == 0) key.Add(0xFF);
        }
        key.Add(0); key.Add(1);
        if (column >= 0)
        {
            key.Add(unchecked((byte)(column >> 8))); key.Add(unchecked((byte)column)); key.Add(kind);
            key.Add(unchecked((byte)(item >> 8))); key.Add(unchecked((byte)item));
        }
        return key.ToArray();
    }

    // Returns the group, the exact name and the suffix; every malformed key is XX001.
    internal static (byte Group, string Name, byte[] Suffix) ParseKey(ReadOnlySpan<byte> key)
    {
        if (key.IsEmpty || key[0] > 14) throw StorageFormat.Corrupt("invalid catalog key group");
        var group = key[0];
        if (group == 0)
        {
            if (key.Length != 1) throw StorageFormat.Corrupt("invalid database entry key");
            return (0, "", []);
        }
        var name = new List<byte>(); var at = 1; var terminated = false;
        while (at < key.Length)
        {
            var value = key[at++];
            if (value != 0) { name.Add(value); continue; }
            if (at >= key.Length) break;
            var next = key[at++];
            if (next == 0xFF) { name.Add(0); continue; }
            if (next == 1) { terminated = true; break; }
            throw StorageFormat.Corrupt("malformed catalog name key");
        }
        if (!terminated) throw StorageFormat.Corrupt("unterminated catalog name key");
        var suffix = key[at..].ToArray();
        if (group == 6 ? suffix.Length != 5 : suffix.Length != 0) throw StorageFormat.Corrupt("invalid catalog key suffix");
        string text;
        try { text = StrictUtf8.GetString(name.ToArray()); }
        catch (DecoderFallbackException) { throw StorageFormat.Corrupt("catalog name is not UTF-8"); }
        if (text.Length == 0 || text.Contains('\0')) throw StorageFormat.Corrupt("invalid empty or NUL catalog name");
        return (group, text, suffix);
    }

    internal static StorageRecord Record(CatalogEntry entry)
    {
        var cell = new byte[entry.Body.Length + 1]; cell[0] = 5; entry.Body.CopyTo(cell, 1);
        return new(entry.Key, [cell]);
    }

    // The committed catalog tree of a snapshot. Its interiors are resolved
    // through the remap list once, at open, into the retained shape.
    internal static StorageTree Committed(StoragePager pager, DatabaseSnapshot snapshot) =>
        new(snapshot.Pager ?? pager, Schema, snapshot.Meta.Root, snapshot.Meta.PageCount,
            snapshot.Encrypted?.RootTag ?? default, snapshot.Catalog.TreeShape);

    internal static async ValueTask<(StorageTreeShape? Shape, CatalogEntry[] Entries)> ReadAsync(StoragePager pager, StorageMeta meta,
        ReadOnlyMemory<byte> rootTag, CancellationToken token)
    {
        if (!StorageFormat.BodyPointer(meta.Root, meta.PageCount)) throw StorageFormat.Corrupt("invalid catalog root");
        var shape = await new StorageTree(pager, Schema, meta.Root, meta.PageCount, rootTag).ValidateSpineAsync(token, meta.Remap).ConfigureAwait(false);
        var tree = new StorageTree(pager, Schema, meta.Root, meta.PageCount, rootTag, shape);
        var entries = new List<CatalogEntry>(); byte[]? prior = null;
        await foreach (var record in tree.ScanAsync(token).ConfigureAwait(false))
        {
            if (prior is not null && prior.AsSpan().SequenceCompareTo(record.Key) >= 0) throw StorageFormat.Corrupt("unordered catalog keys");
            var cell = await tree.MaterializeCellAsync(record, 0, token).ConfigureAwait(false);
            if (cell is not { Length: > 0 } || cell[0] != 5) throw StorageFormat.Corrupt("catalog body is NULL or malformed");
            entries.Add(new(record.Key, cell[1..])); prior = record.Key;
        }
        return (shape, entries.ToArray());
    }

    internal static CatalogBuilder Parse(CatalogEntry[] entries, StorageMeta meta, bool encrypted, HostRegistry? hosts = null)
    {
        if (entries.Length == 0 || !entries[0].Key.AsSpan().SequenceEqual(DatabaseKey)) throw StorageFormat.Corrupt("missing catalog database entry");
        if (entries[0].Body.Length != 0) throw StorageFormat.Corrupt("nonempty catalog database entry");
        // format.md v74: the type directory (group 10) resolves first.
        var directory = TypeDirectory.Read(entries.Skip(1).Where(entry => entry.Key[0] == 10)
            .Select(entry => (ParseKey(entry.Key).Name, entry.Body)), hosts ?? HostRegistry.Current.Value);
        // host-types.md §9: a verdict the references decide binds a placeholder; read once more with it.
        while (true)
        {
            var parsed = Parse(entries, meta, encrypted, directory);
            if (!directory.ApplyUseVerdicts()) return parsed;
        }
    }
    private static CatalogBuilder Parse(CatalogEntry[] entries, StorageMeta meta, bool encrypted, TypeDirectory directory)
    {
        var builder = new CatalogBuilder();
        // Operator-class dependencies refer to the erased scalar of a domain.
        // Group 9 follows table definitions on disk, so read it first.
        var domains = new Dictionary<string, TypeSpec>(StringComparer.Ordinal);
        foreach (var entry in entries.Skip(1).Where(entry => entry.Key[0] == 9))
        {
            var name = ParseKey(entry.Key).Name;
            var reader = new WireReader(entry.Body);
            CatalogObjectCodec.Read(9, name, ref reader, builder, directory);
            domains.Add(name, builder.Domains[^1].Base);
        }
        var definitions = new List<CatalogTable>(); var states = new Dictionary<string, byte[]>(StringComparer.Ordinal);
        for (var i = 1; i < entries.Length; i++)
        {
            var (group, name, suffix) = ParseKey(entries[i].Key);
            var reader = new WireReader(entries[i].Body);
            switch (group)
            {
                case 0: throw StorageFormat.Corrupt("duplicate catalog database entry");
                case 9 or 10: continue;
                case 11 or 12 or 13 or 14: builder.Definitions.Add(CatalogDefinition.Read(group, name, ref reader)); break;
                case 4: definitions.Add(CatalogTableCodec.Read(name, ref reader, directory, domains)); break;
                case 5: states.Add(name, entries[i].Body); break;
                case 6:
                    builder.Statistics.Add(CatalogObjectCodec.ReadStatistic(name, (suffix[0] << 8) | suffix[1], suffix[2], (suffix[3] << 8) | suffix[4], ref reader));
                    break;
                default: CatalogObjectCodec.Read(group, name, ref reader, builder, directory); break;
            }
        }
        directory.VerifyUsed();
        if (states.Count != definitions.Count) throw StorageFormat.Corrupt("table state entry has no definition");
        foreach (var definition in definitions)
        {
            if (!states.TryGetValue(definition.Name, out var state)) throw StorageFormat.Corrupt("table definition has no state entry");
            builder.Tables.Add(CatalogTableCodec.ReadState(definition, state, meta, encrypted));
        }
        return builder;
    }

    // format.md *Catalog*, *Commit* step 1: delete each committed key the new
    // catalog lacks and put each new or changed body, in ascending key order.
    // Grew reports whether any edit added an entry or lengthened a body (the
    // storage limit's repair exemption, memory.md §8.3).
    internal static async ValueTask<(StorageTree Tree, bool Grew)> EditAsync(StorageTree tree, CatalogEntry[] committed,
        IReadOnlyList<CatalogEntry> next, CancellationToken token)
    {
        int i = 0, j = 0; var grew = false;
        while (i < committed.Length || j < next.Count)
        {
            var order = i == committed.Length ? 1 : j == next.Count ? -1 : committed[i].Key.AsSpan().SequenceCompareTo(next[j].Key);
            if (order < 0) { tree = await tree.DeleteAsync(committed[i].Key, token).ConfigureAwait(false); i++; continue; }
            if (order > 0) { tree = await tree.UpsertAsync(Record(next[j]), token).ConfigureAwait(false); grew = true; j++; continue; }
            if (!committed[i].Body.AsSpan().SequenceEqual(next[j].Body))
            {
                grew |= next[j].Body.Length > committed[i].Body.Length;
                tree = await tree.UpsertAsync(Record(next[j]), token).ConfigureAwait(false);
            }
            i++; j++;
        }
        return (tree, grew);
    }

    internal static byte[] EmptyRootPage(int pageSize, bool encrypted, ulong transactionId)
    {
        var page = StorageLeaf.Encode(pageSize, Schema, [Record(new(DatabaseKey, []))], encrypted);
        StorageFormat.Stamp(page, transactionId); return page;
    }
}

internal sealed partial class StorageTree
{
    // Every page a committed tree reaches: its nodes and its records' chains.
    internal async ValueTask<List<uint>> PagesAsync(CancellationToken token = default)
    {
        var pages = new List<uint>(); var path = new HashSet<uint>();
        async ValueTask Visit(Ref reference, int depth)
        {
            CheckPath(reference, path, depth);
            try
            {
                var node = await Load(reference, token).ConfigureAwait(false);
                pages.Add(reference.Page);
                if (!node.IsLeaf) { foreach (var child in node.Children!) await Visit(child, depth + 1).ConfigureAwait(false); return; }
                foreach (var row in node.Records())
                    for (var i = 0; i < row.Cells.Length; i++)
                        if (schema.Columns[i].Width == 0 && StorageLargeValues.External(row.Cells[i]))
                            await StorageLargeValues.WalkChainAsync(row.Cells[i]!, pager, pageCount, (page, _) => pages.Add(page), token).ConfigureAwait(false);
            }
            finally { if (reference.Page != 0) path.Remove(reference.Page); }
        }
        if (root is not null) await Visit(root, 0).ConfigureAwait(false);
        return pages;
    }
}
