namespace Jed;

internal sealed class StorageDeferral(StorageRemapEntry[] entries, HashSet<uint> retained, uint migration)
{
    private readonly SortedDictionary<(uint Parent, ushort Slot), StorageRemapEntry> remap =
        new(entries.ToDictionary(entry => (entry.Parent, entry.Slot)));
    internal HashSet<uint> Retained { get; } = retained;
    internal uint Migration { get; } = migration;
    internal StorageRemapEntry[] Entries => remap.Values.ToArray();
    internal void Set(uint parent, ushort slot, StoragePageReference target) => remap[(parent, slot)] = new(parent, slot, target.Page, target.Tag);
    internal void Drop(IReadOnlySet<uint> parents)
    {
        foreach (var key in remap.Keys.Where(key => parents.Contains(key.Parent)).ToArray()) remap.Remove(key);
    }
}

internal sealed partial class StorageTree
{
    private static Node Replacement(Ref reference, Node original, Node changed, bool sameKeys) => changed with
    {
        Origin = reference.Page != 0 ? reference.Page : original.Origin,
        OriginTag = reference.Page != 0 ? reference.Tag : original.OriginTag,
        SameKeys = sameKeys && (reference.Page != 0 || original.SameKeys)
    };
    private static bool Retainable(Node node, uint migration) => !node.IsLeaf && node.Origin != 0 && node.SameKeys && node.Origin != migration;

    internal static StorageDeferral? PlanDeferral(IEnumerable<StorageTree> trees, StorageRecovered before, IReadOnlySet<uint> retiredPages)
    {
        var all = trees.ToArray();
        var migration = MigrationPage(before);
        var retained = new HashSet<uint>(); var retired = new HashSet<uint>(retiredPages);
        var additions = new HashSet<(uint, ushort)>();
        bool Visit(Ref? reference)
        {
            if (reference?.Dirty is not { } node) return false;
            if (node.IsLeaf) return true;
            var moves = node.Children!.Select(Visit).ToArray();
            if (!Retainable(node, migration)) return true;
            retained.Add(node.Origin);
            for (var i = 0; i < moves.Length; i++) if (moves[i]) additions.Add((node.Origin, checked((ushort)i)));
            return false;
        }
        foreach (var tree in all) { retired.UnionWith(tree.retired); Visit(tree.root); }
        var entries = before.Meta.Remap.Where(entry => !retired.Contains(entry.Parent) || retained.Contains(entry.Parent)).ToArray();
        var keys = entries.Select(entry => (entry.Parent, entry.Slot)).ToHashSet(); keys.UnionWith(additions);
        return keys.Count <= StorageRemap.Capacity(before.Meta.PageSize, before.Encrypted is not null) ? new(entries, retained, migration) : null;
    }

    // The top page of the file when it is not free and some lower page is (§9.6).
    internal static uint MigrationPage(StorageRecovered before) =>
        before.FreePages.Count != 0 && !before.FreePages.Contains(before.Meta.PageCount - 1) ? before.Meta.PageCount - 1 : 0;

    internal bool IsDirty => root?.Dirty is not null;

    // format.md *Deferral* steps 6-7 for the catalog tree, after its edits:
    // retain its dirty interiors by the ordinary rule unless the list would
    // pass its cap, in which case it retains nothing in this commit.
    internal void PlanCatalogRetention(StorageDeferral deferral, StorageRecovered before)
    {
        var retained = new HashSet<uint>(); var additions = new HashSet<(uint, ushort)>();
        bool Visit(Ref? reference)
        {
            if (reference?.Dirty is not { } node) return false;
            if (node.IsLeaf) return true;
            var moves = node.Children!.Select(Visit).ToArray();
            if (!Retainable(node, deferral.Migration)) return true;
            retained.Add(node.Origin);
            for (var i = 0; i < moves.Length; i++) if (moves[i]) additions.Add((node.Origin, checked((ushort)i)));
            return false;
        }
        Visit(root);
        var dropped = retired.Where(page => !retained.Contains(page)).ToHashSet();
        var keys = deferral.Entries.Where(entry => !dropped.Contains(entry.Parent)).Select(entry => (entry.Parent, entry.Slot)).ToHashSet();
        keys.UnionWith(additions);
        if (keys.Count > StorageRemap.Capacity(before.Meta.PageSize, before.Encrypted is not null)) { deferral.Drop(retired); return; }
        deferral.Drop(dropped); deferral.Retained.UnionWith(retained);
    }

    // format.md *Deferral* step 5: write the clean node at `page` fresh with
    // its content unchanged; its ancestors are rewritten (and may be retained).
    internal async ValueTask<StorageTree> RewriteCleanNodeAsync(uint page, CancellationToken token)
    {
        if (root is null) return this;
        var dead = new HashSet<uint>(retired); var path = new HashSet<uint>();
        async ValueTask<Ref?> Visit(Ref reference, int depth)
        {
            if (reference.Dirty is null && reference.Page == page)
            {
                var found = await Load(reference, token).ConfigureAwait(false);
                if (found.Packed is { } packed) found = found with { Packed = packed.FreshCopy(pager.Encrypted) };
                dead.Add(page);
                return new(Dirty: Replacement(reference, found, found, true));
            }
            if (reference.Dirty is { IsLeaf: true } || reference.Shape is { IsLeaf: true }) return null;
            CheckPath(reference, path, depth);
            try
            {
                var node = await Load(reference, token).ConfigureAwait(false);
                if (node.IsLeaf) return null;
                for (var i = 0; i < node.Children!.Length; i++)
                {
                    if (await Visit(node.Children[i], depth + 1).ConfigureAwait(false) is not { } moved) continue;
                    var children = node.Children.ToArray(); children[i] = moved;
                    if (reference.Page != 0) dead.Add(reference.Page);
                    return new(Dirty: Replacement(reference, node, node with { Children = children }, true));
                }
                return null;
            }
            finally { if (reference.Page != 0) path.Remove(reference.Page); }
        }
        var updated = await Visit(root, 0).ConfigureAwait(false);
        return updated is null ? this : new(pager, schema, updated, pageCount, dead);
    }

    internal StorageTree FoldRemap(StorageRemapEntry[] entries)
    {
        var parents = entries.Select(entry => entry.Parent).ToHashSet(); var dead = new HashSet<uint>(retired);
        Ref? Fold(Ref? reference)
        {
            if (reference is null) return null;
            var node = reference.Dirty ?? (reference.Shape is { IsLeaf: false } shape ? ShapeNode(shape) : null);
            if (node is null || node.IsLeaf) return reference;
            var children = node.Children!.Select(child => Fold(child)!).ToArray();
            if (reference.Dirty is null && !parents.Contains(reference.Page) && children.SequenceEqual(node.Children)) return reference;
            if (reference.Page != 0) dead.Add(reference.Page);
            return new(Dirty: node with { Children = children, SameKeys = false });
        }
        return new(pager, schema, Fold(root), pageCount, dead);
    }
}
