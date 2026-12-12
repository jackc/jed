using System.Buffers.Binary;
using System.Runtime.CompilerServices;

namespace Jed;

internal sealed record GistEntry(GistBounds Bound, byte[] Key, GistNode? Child = null);
internal sealed record GistNode(GistEntry[] Entries)
{
    internal StoragePageReference Reference { get; init; }
    internal GistNode? Original { get; init; }
    internal GistNode Changed(GistEntry[] entries) => new(entries) { Original = Reference.Page == 0 ? Original : this };
    internal bool Leaf => Entries[0].Child is null;
    internal GistBounds Bound => Entries.Skip(1).Aggregate(Entries[0].Bound, (bound, entry) => bound.Union(entry.Bound));
    internal static GistNode ReferenceOnly(StoragePageReference reference) => new([]) { Reference = reference };
}
internal sealed record GistTree(StorageTree Leaves, GistNode? Root)
{
    private static readonly ConditionalWeakTable<StorageTree, GistTree> Cache = new();
    internal static bool IsEmpty(StorageTree staging) =>
        Cache.TryGetValue(staging, out var tree) ? tree.Root is null : staging.IsEmpty;
    internal static StorageTree CopyAttachment(StorageTree source, StorageTree copy)
    {
        if (Cache.TryGetValue(source, out var tree)) Cache.Add(copy, tree with { Leaves = copy });
        return copy;
    }

    internal static byte[] LeafKey(GistBounds bound, byte[] key)
    {
        var bytes = bound.Encode(); var writer = new WireWriter(); writer.U16(checked((ushort)bytes.Length)); writer.Bytes(bytes); writer.Bytes(key); return writer.ToArray();
    }
    internal static GistEntry LeafEntry(byte[] bytes, TypeSpec[] types)
    {
        var reader = new WireReader(bytes); var bound = GistBounds.Decode(reader.Bytes(reader.U16()), types); var key = reader.Bytes(reader.Remaining).ToArray();
        if (key.Length == 0) throw StorageFormat.Corrupt("empty GiST row key");
        return new(bound, key);
    }
    internal static async ValueTask<GistTree> BuildAsync(StorageTree leaves, TypeSpec[] types, CancellationToken token)
    {
        if (Cache.TryGetValue(leaves, out var cached)) return cached;
        var entries = new List<GistEntry>();
        await foreach (var row in leaves.ScanAsync(token).ConfigureAwait(false)) entries.Add(LeafEntry(row.Key, types));
        entries.Sort(CompareEntries); GistNode? root = null;
        var build = new GistTree(leaves, null);
        foreach (var entry in entries)
        {
            token.ThrowIfCancellationRequested();
            var split = root is null ? new[] { new GistNode([entry]) } : await build.Insert(root, entry, null, 0, token).ConfigureAwait(false);
            root = split.Length == 1 ? split[0] : new(split.Select(child => new GistEntry(child.Bound, [], child))
                .OrderBy(item => item.Bound, Comparer<GistBounds>.Create((a, b) => a.CompareTo(b))).ThenBy(item => MinKey(item.Child!), Comparer<byte[]>.Create((a, b) => a.AsSpan().SequenceCompareTo(b))).ToArray());
        }
        var result = build with { Root = root }; return Cache.GetValue(leaves, _ => result);
    }
    // An edit retains immutable references to untouched children. The statement
    // owns its visited set and releases each active frame on the way back up.
    private sealed class Edit(Meter meter, int payload) : IDisposable
    {
        private long visited;
        internal readonly HashSet<uint> Seen = [];
        internal readonly struct Frame(Meter meter, int size) : IDisposable
        {
            public void Dispose() => meter.Memory.Release(size);
        }
        internal Frame Enter(GistNode? node)
        {
            meter.Charge(Costs.PageRead); meter.Checkpoint();
            meter.Memory.Reserve(payload);
            try
            {
                meter.Memory.Reserve(MemorySchedule.Entry + 4);
                visited += MemorySchedule.Entry + 4;
                if (node is { Leaf: false }) { meter.Charge(Costs.GistDescent); meter.Checkpoint(); }
                return new(meter, payload);
            }
            catch { meter.Memory.Release(payload); throw; }
        }
        public void Dispose() { meter.Memory.Release(visited); visited = 0; }
    }

    internal static async ValueTask EditAsync(StorageTree before, StorageTree after, CatalogTable table, CatalogIndex index,
        byte[] key, bool insert, Meter meter, CancellationToken token)
    {
        var types = index.Keys.Select(key => key.GistType(table)).ToArray();
        var old = await BuildAsync(before, types, token).ConfigureAwait(false);
        var entry = LeafEntry(key, types);
        var root = old.Root;
        using var edit = new Edit(meter, before.PayloadCapacity);
        if (insert)
        {
            if (root is null) { using var frame = edit.Enter(null); root = new([entry]); }
            else
            {
                var children = await old.Insert(root, entry, edit, 0, token).ConfigureAwait(false);
                root = children.Length == 1 ? children[0] : new(Sort(children.Select(child => new GistEntry(child.Bound, [], child))));
            }
        }
        else
        {
            if (root is null) throw StorageFormat.Corrupt("missing GiST entry");
            var updated = await old.Remove(root, entry, edit, 0, token).ConfigureAwait(false);
            if (ReferenceEquals(root, updated)) throw StorageFormat.Corrupt("missing GiST entry");
            root = updated;
            // Collapse starts a fresh walk. A noncanonical host bound may
            // have made the delete visit the surviving child already.
            edit.Dispose();
            edit.Seen.Clear();
            var depth = 0;
            while (root is { Entries.Length: 1, Leaf: false })
            {
                root = await old.ReadAsync(root.Entries[0].Child!, edit.Seen, ++depth, token).ConfigureAwait(false);
                using var frame = edit.Enter(root);
            }
        }
        Cache.Add(after, old with { Leaves = after, Root = root });
    }

    private async ValueTask<GistNode?> Remove(GistNode original, GistEntry entry, Edit edit, int depth, CancellationToken token)
    {
        var node = await ReadAsync(original, edit.Seen, depth, token).ConfigureAwait(false);
        using var frame = edit.Enter(node);
        for (var i = 0; i < node.Entries.Length; i++)
        {
            var old = node.Entries[i]; GistNode? child = null;
            if (old.Child is { } subtree)
            {
                if (!old.Bound.Covers(entry.Bound)) continue;
                child = await Remove(subtree, entry, edit, depth + 1, token).ConfigureAwait(false);
                if (ReferenceEquals(child, subtree)) continue;
            }
            else if (CompareEntries(old, entry) != 0) continue;
            var entries = node.Entries.ToList();
            if (child is null) entries.RemoveAt(i);
            else entries[i] = new(child.Bound, [], child);
            return entries.Count == 0 ? null : node.Changed(Sort(entries));
        }
        return original;
    }

    private static GistEntry[] Sort(IEnumerable<GistEntry> entries) => entries.OrderBy(item => item,
        Comparer<GistEntry>.Create(CompareEntries)).ToArray();

    private async ValueTask<GistNode[]> Insert(GistNode node, GistEntry entry, Edit? edit, int depth, CancellationToken token)
    {
        if (edit is not null) node = await ReadAsync(node, edit.Seen, depth, token).ConfigureAwait(false);
        using var frame = edit?.Enter(node);
        var entries = node.Entries.ToList();
        if (node.Leaf)
        {
            if (entries.Any(existing => CompareEntries(existing, entry) == 0)) throw StorageFormat.Corrupt("duplicate GiST entry");
            entries.Add(entry);
        }
        else
        {
            var selected = 0; var score = entries[0].Bound.Union(entry.Bound).Encode();
            for (var i = 1; i < entries.Count; i++)
            {
                var candidate = entries[i].Bound.Union(entry.Bound).Encode();
                if (candidate.AsSpan().SequenceCompareTo(score) < 0) { selected = i; score = candidate; }
            }
            var children = await Insert(entries[selected].Child!, entry, edit, depth + 1, token).ConfigureAwait(false);
            entries[selected] = new(children[0].Bound, [], children[0]);
            if (children.Length > 1) entries.Add(new(children[1].Bound, [], children[1]));
        }
        // Only the bulk build breaks interior ties by the smallest subtree key.
        var sorted = node.Leaf || edit is not null ? Sort(entries)
            : entries.OrderBy(item => item.Bound, Comparer<GistBounds>.Create((a, b) => a.CompareTo(b))).ThenBy(item => MinKey(item.Child!), Comparer<byte[]>.Create((a, b) => a.AsSpan().SequenceCompareTo(b))).ToArray();
        return sorted.Length <= 4 ? [node.Changed(sorted)] : [node.Changed(sorted[..3]), new(sorted[3..])];
    }
    private static byte[] MinKey(GistNode node)
    {
        if (node.Leaf) return node.Entries.Select(entry => entry.Key).Min(Comparer<byte[]>.Create((a, b) => a.AsSpan().SequenceCompareTo(b)))!;
        return node.Entries.Select(entry => MinKey(entry.Child!)).Min(Comparer<byte[]>.Create((a, b) => a.AsSpan().SequenceCompareTo(b)))!;
    }
    private static int CompareEntries(GistEntry a, GistEntry b)
    {
        var order = a.Bound.CompareTo(b.Bound); return order != 0 ? order : a.Key.AsSpan().SequenceCompareTo(b.Key);
    }
    internal async ValueTask<byte[][]> ProbeAsync(SqlValue[] queries, byte[] strategies, CancellationToken token, Meter? meter = null, string?[]? symbols = null, HostGistBoundTest?[]? tests = null)
    {
        if (Root is null || queries.Where((query, i) => strategies[i] != 3).Any(query => query.IsNull)) return [];
        var keys = new List<byte[]>(); long visited = 0;
        var seen = new HashSet<uint>();
        async ValueTask Visit(GistNode node, int depth)
        {
            node = await ReadAsync(node, seen, depth, token).ConfigureAwait(false);
            meter?.Charge(Costs.PageRead); meter?.Checkpoint();
            meter?.Memory.Reserve(MemorySchedule.Entry + 4);
            visited += MemorySchedule.Entry + 4;
            if (!node.Leaf) { meter?.Charge(Costs.GistDescent); meter?.Checkpoint(); }
            foreach (var entry in node.Entries)
                if (entry.Bound.Matches(queries, strategies, node.Leaf, symbols, tests))
                {
                    if (entry.Child is { } child) await Visit(child, depth + 1).ConfigureAwait(false); else keys.Add(entry.Key);
                }
        }
        try { await Visit(Root, 0).ConfigureAwait(false); } finally { meter?.Memory.Release(visited); }
        keys.Sort((a, b) => a.AsSpan().SequenceCompareTo(b)); return keys.ToArray();
    }
    internal async ValueTask<StoragePageReference> SerializeImageAsync(StorageImageWriter output, CancellationToken token)
    {
        var seen = new HashSet<uint>();
        async ValueTask<StoragePageReference> Write(GistNode node, int depth)
        {
            node = await ReadAsync(node, seen, depth, token).ConfigureAwait(false);
            var writer = new WireWriter();
            foreach (var entry in node.Entries)
            {
                var bound = entry.Bound.Encode(); writer.U16(checked((ushort)bound.Length)); writer.Bytes(bound);
                if (entry.Child is { } child)
                {
                    var reference = await Write(child, depth + 1).ConfigureAwait(false);
                    writer.U32(reference.Page); if (output.Encrypted) writer.Bytes(reference.Tag.Span);
                }
                else { writer.U16(checked((ushort)entry.Key.Length)); writer.Bytes(entry.Key); }
            }
            if (writer.Length > output.PayloadCapacity) throw Errors.Unsupported("GiST node exceeds target page payload");
            return await output.WriteAsync(output.Reserve(), StorageFormat.EncodePage(output.PageSize,
                new(node.Leaf ? (byte)5 : (byte)6, 0, (uint)node.Entries.Length, 0), writer.ToArray()), token).ConfigureAwait(false);
        }
        return Root is null ? new(0, output.Encrypted ? new byte[16] : default) : await Write(Root, 0).ConfigureAwait(false);
    }

    // Retain the old reference only if the chosen path encodes the same
    // entries after its children settle. Publish the new references in a
    // separate tree so an aborted commit cannot affect the pinned snapshot.
    internal (StoragePageReference Reference, int Written, HashSet<uint> Retained) Serialize(StorageAllocation allocation)
    {
        var retained = new HashSet<uint>(); var written = 0;
        GistNode Keep(GistNode node)
        {
            if (!retained.Add(node.Reference.Page)) throw StorageFormat.Corrupt("repeated retained GiST page");
            return node;
        }
        static bool Same(GistNode original, GistEntry[] entries)
        {
            if (original.Entries.Length != entries.Length) return false;
            for (var i = 0; i < entries.Length; i++)
            {
                var a = original.Entries[i]; var b = entries[i];
                if (a.Child?.Reference != b.Child?.Reference || CompareEntries(a, b) != 0) return false;
            }
            return true;
        }
        GistNode Write(GistNode node)
        {
            if (node.Reference.Page != 0) return Keep(node);
            var entries = node.Leaf ? node.Entries : node.Entries.Select(entry => entry with { Child = Write(entry.Child!) }).ToArray();
            if (node.Original is { } prior && Same(prior, entries)) return Keep(prior);
            var writer = new WireWriter();
            foreach (var entry in entries)
            {
                var bound = entry.Bound.Encode(); writer.U16(checked((ushort)bound.Length)); writer.Bytes(bound);
                if (entry.Child is { } child)
                {
                    writer.U32(child.Reference.Page);
                    if (allocation.Encrypted) writer.Bytes(child.Reference.Tag.Span);
                }
                else { writer.U16(checked((ushort)entry.Key.Length)); writer.Bytes(entry.Key); }
            }
            if (writer.Length > allocation.PayloadCapacity) throw StorageFormat.Corrupt("GiST node exceeds page payload");
            var id = allocation.ReservePage(); written++;
            allocation.SetPage(id, StorageFormat.EncodePage(allocation.PageSize, new(node.Leaf ? (byte)5 : (byte)6, 0,
                (uint)entries.Length, 0), writer.ToArray()));
            return new(entries) { Reference = new(id, allocation.Tag(id)) };
        }
        var root = Root is null ? null : Write(Root);
        return (root?.Reference ?? new StoragePageReference(0, allocation.Encrypted ? new byte[16] : default), written, retained);
    }

    // Opening validates the catalog, not the reachable GiST pages. A reference
    // is decoded only when selected by a probe, edit, rekey or retirement walk.
    internal static GistTree Open(StoragePager pager, CatalogTable table, CatalogIndex index, uint pageCount)
    {
        var types = index.Keys.Select(key => key.GistType(table)).ToArray();
        var root = index.Root == 0 ? null : GistNode.ReferenceOnly(new(index.Root, index.RootTag));
        var tree = new GistTree(new(pager, new([])), root) { Pager = pager, PageCount = pageCount, Types = types };
        Cache.Add(tree.Leaves, tree);
        return tree;
    }

    // Image replacement and recovery can exchange the file handle without
    // changing any root numbers. Bind the new snapshot to its own live pager.
    internal static Catalog Rebind(Catalog catalog, StoragePager pager, uint pageCount)
    {
        if (!catalog.Tables.Any(table => (table.Indexes ?? []).Any(index => index.Kind == 2))) return catalog;
        return catalog with
        {
            Tables = catalog.Tables.Select(table => table with
            {
                Indexes = table.Indexes?.Select(index => index.Kind == 2
                    ? index with { Gist = Open(pager, table, index, pageCount) }
                    : index).ToArray()
            }).ToArray()
        };
    }

    private StoragePager? Pager { get; init; }
    private uint PageCount { get; init; }
    private TypeSpec[] Types { get; init; } = [];
    internal async ValueTask<GistNode> ReadAsync(GistNode node, HashSet<uint> seen, int depth, CancellationToken token)
    {
        if (depth > 128 || node.Reference.Page != 0 && !seen.Add(node.Reference.Page))
            throw StorageFormat.Corrupt("cyclic or repeated GiST page");
        if (node.Entries.Length != 0) return node;
        var pager = Pager ?? throw StorageFormat.Corrupt("missing GiST page source");
        var bytes = await pager.ReadPageAsync(node.Reference, token).ConfigureAwait(false);
        var parsed = StorageGistPage.Parse(bytes.Span, PageCount, pager.Encrypted);
        var entries = DecodePage(bytes.Span, parsed, Types, pager.Encrypted);
        for (var i = 0; i < parsed.Children.Length; i++)
            entries[i] = entries[i] with { Child = GistNode.ReferenceOnly(parsed.Children[i]) };
        return node with { Entries = entries };
    }

    // Reach only the part that ceased to be live. A retained clean child
    // represents its entire old subtree, even when the root has collapsed.
    internal async ValueTask<HashSet<uint>> PagesAsync(CancellationToken token, HashSet<uint>? retained = null)
    {
        var seen = new HashSet<uint>();
        async ValueTask Visit(GistNode node, int depth)
        {
            if (retained?.Contains(node.Reference.Page) == true) return;
            node = await ReadAsync(node, seen, depth, token).ConfigureAwait(false);
            foreach (var entry in node.Entries)
                if (entry.Child is { } child) await Visit(child, depth + 1).ConfigureAwait(false);
        }
        if (Root is not null) await Visit(Root, 0).ConfigureAwait(false);
        return seen;
    }

    private static GistEntry[] DecodePage(ReadOnlySpan<byte> bytes, StorageGistPage page, TypeSpec[] types, bool encrypted)
    {
        var reader = new WireReader(bytes.Slice(16, page.Used)); var entries = new GistEntry[page.Header.Count];
        for (var i = 0; i < entries.Length; i++)
        {
            var bound = GistBounds.Decode(reader.Bytes(reader.U16()), types);
            entries[i] = new(bound, page.Header.Type == 5 ? reader.Bytes(reader.U16()).ToArray() : []);
            if (page.Header.Type == 6) reader.Bytes(encrypted ? 20 : 4);
            if (i > 0 && CompareEntries(entries[i - 1], entries[i]) > 0) throw StorageFormat.Corrupt("unordered GiST entries");
        }
        reader.Finish(); return entries;
    }
}
