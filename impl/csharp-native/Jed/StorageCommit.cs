using System.Buffers.Binary;

namespace Jed;

internal sealed record StorageWrite(uint Page, byte[] Bytes);
internal sealed record StorageCommitPlan(StorageRecovered Before, StorageMeta Meta,
    StorageWrite[] Body, StorageWrite[] Manifest, byte[] MetaBytes,
    SortedSet<uint> FreePages, HashSet<uint> FreeListPages, HashSet<uint> ProtectedPages)
{
    internal StorageEncryptedMeta? Encrypted { get; init; }
    internal uint? LastReclamationLive { get; init; }
    internal ulong? ReclamationTransactionId { get; init; }
    internal HashSet<uint> HeldOrphans { get; init; } = [];
    internal long? DeadlineMicroseconds { get; init; }
}

// The relational storage serializer owns reachability and passes exact live-page
// deltas/reclaimed identities. This allocator knows only pages already safe for
// reuse; newly orphaned pages are persisted for the NEXT transaction, never reused
// by the transaction that first orphans them.
internal sealed class StorageAllocation
{
    private readonly StorageRecovered before;
    private readonly SortedSet<uint> safe;
    private readonly SortedSet<uint> remaining;
    private readonly SortedDictionary<uint, byte[]> body = [];
    private readonly Dictionary<uint, byte[]>? tags;
    private uint high;
    private readonly StoragePageCodec? codec;
    private readonly bool eagerReclaim;
    private readonly HashSet<uint> held = [];
    private uint? lastReclamationLive;
    private ulong freeGeneration;

    internal StorageAllocation(StorageRecovered before, IReadOnlySet<uint>? reuseGrant = null, StoragePageCodec? codec = null, bool eagerReclaim = true)
    {
        this.before = before; this.codec = codec; this.eagerReclaim = eagerReclaim; lastReclamationLive = before.ReclamationLive; freeGeneration = before.FreeGeneration;
        tags = codec is null ? null : [];
        if ((before.Encrypted is not null) != (codec is not null)) throw new ArgumentException("storage codec differs from recovered variant");
        remaining = new(before.FreePages);
        safe = new(before.FreePages.Where(id => reuseGrant is null || reuseGrant.Contains(id)));
        if (before.Batch is { } batch)
        {
            safe.IntersectWith(batch.FloorFree);
            remaining.ExceptWith(batch.Pending.Select(entry => entry.Page));
            safe.ExceptWith(batch.Pending.Select(entry => entry.Page));
        }
        // Housekeeping chains become unreachable when the alternate meta is
        // published. Persist them as retired, but never allocate from them in
        // this commit: the current recovery candidate still depends on them.
        if (eagerReclaim)
        {
            foreach (var page in before.FreeListPages) Retire(page);
            if (before.IncrementalKnown) foreach (var page in before.ManifestPages) Retire(page);
            foreach (var page in before.HeldOrphans) Retire(page);
        }
        if (before.Batch is { } pendingBatch) remaining.ExceptWith(pendingBatch.Pending.Select(entry => entry.Page));
        high = before.Meta.PageCount;
    }

    internal uint AddPage(ReadOnlySpan<byte> page)
    {
        if (page.Length != before.Meta.PageSize) throw new ArgumentException("wrong encoded page size");
        var header = StorageFormat.ParsePage(page);
        if (header.Type is 7 or 8) throw new ArgumentException("allocator owns free-list and manifest pages");
        var id = ReservePage();
        body[id] = SealBody(id, page);
        return id;
    }

    internal uint ReservePage()
    {
        var id = Draw(safe, remaining, ref high); body.Add(id, []); return id;
    }

    internal void SetPage(uint id, ReadOnlySpan<byte> page)
    {
        if (!body.ContainsKey(id) || page.Length != before.Meta.PageSize) throw new ArgumentException("page was not reserved or has wrong size");
        var header = StorageFormat.ParsePage(page);
        if (header.Type is 7 or 8) throw new ArgumentException("allocator owns free-list and manifest pages");
        body[id] = SealBody(id, page);
    }

    private byte[] SealBody(uint id, ReadOnlySpan<byte> page)
    {
        var stamped = page.ToArray(); StorageFormat.Stamp(stamped, checked(before.Meta.TransactionId + 1));
        if (codec is null) return stamped;
        var stored = codec.SealBody(id, stamped);
        // Committed shapes retain tags after these commit buffers are released.
        // A slice would retain the entire ciphertext page outside the pager.
        tags![id] = stored.AsSpan(PageSize - 16, 16).ToArray();
        return stored;
    }
    internal StorageDeferral? Deferral { get; set; }
    internal bool RequireBodyWrite { get; init; }
    internal int WrittenPages => body.Count;
    // The page the allocator would hand out next (format.md *Deferral* step 5).
    internal uint NextPage => safe.Count > 0 ? safe.Min : high;
    internal int PageSize => before.Meta.PageSize;
    internal bool Encrypted => codec is not null;
    internal int PayloadCapacity => PageSize - 16 - (Encrypted ? StoragePageCodec.Reserve : 0);
    internal ReadOnlyMemory<byte> Tag(uint page) => !Encrypted ? default : page == 0 ? new byte[16] : tags!.TryGetValue(page, out var tag) ? tag : page == before.Meta.Root ? before.Encrypted!.RootTag : throw new InvalidOperationException("unknown retained page tag");

    internal void Reclaim(uint id)
    {
        if (id < (Encrypted ? 4 : 2) || id >= before.Meta.PageCount || body.ContainsKey(id))
            throw new ArgumentException("invalid reclaimed page");
        if (eagerReclaim) Retire(id);
    }

    internal void ReclaimWholesale(uint id)
    {
        if (before.IncrementalKnown) Reclaim(id);
    }

    private void Retire(uint id)
    {
        if (Pending(id)) held.Add(id);
        else remaining.Add(id);
    }

    internal uint PageCount => high;
    internal long OffFreeListCount => (long)high - remaining.Count;
    internal StoragePager ReadView(StoragePager source) => new(new StoragePlannedView(source.Store, PageSize, high, body), PageSize, codec: codec);
    internal StorageEncryptedMeta? PlannedEncryption(StorageMeta meta) => codec is null ? null : new(meta, Tag(meta.Root).ToArray(), new byte[16]);
    internal void CollectUnreachable(IReadOnlySet<uint> reachable, CancellationToken token)
    {
        remaining.Clear();
        for (uint page = Encrypted ? 4U : 2U; page < high; page++)
        {
            if ((page & 1023) == 0) token.ThrowIfCancellationRequested();
            if (!reachable.Contains(page) && !body.ContainsKey(page) && !Pending(page)) remaining.Add(page);
        }
        // Earlier relaxed-batch writes stay protected until the barrier, but
        // are not live for the next reclamation threshold. Count the new graph
        // and this commit's writes before retaining those older dependencies.
        lastReclamationLive = checked((uint)reachable.Count + (uint)body.Keys.Count(page => !reachable.Contains(page)));
        freeGeneration = checked(before.Meta.TransactionId + 1);
    }

    internal StorageCommitPlan PrepareMemory(uint root, uint livePages)
    {
        if (body.Values.Any(page => page.Length != PageSize))
            throw new ArgumentException("incomplete memory commit pages");
        // Memory domains retain the free identities in the handle. They do not
        // reserve physical pages for durable free-list or manifest chains.
        var meta = new StorageMeta(PageSize, checked(before.Meta.TransactionId + 1), root, high, 0, livePages) { Remap = Deferral?.Entries ?? [] };
        StorageEncryptedMeta? encrypted = null; byte[] bytes;
        if (codec is null) bytes = StorageFormat.EncodeMeta(meta);
        else
        {
            encrypted = new(meta, Tag(root).ToArray(), new byte[16]);
            bytes = codec.SealMeta((uint)(1 - before.FloorSlot), StorageCryptoMeta.Encode(meta, encrypted.RootTag, encrypted.FreeListTag, []), []);
        }
        return new(before, meta, body.Select(page => new StorageWrite(page.Key, page.Value)).ToArray(), [], bytes,
            new(remaining), [], new(body.Keys)) { Encrypted = encrypted, LastReclamationLive = lastReclamationLive, ReclamationTransactionId = freeGeneration, HeldOrphans = new(held) };
    }

    internal StorageCommitPlan Prepare(uint root, uint livePages, bool truncate = false)
    {
        if (body.Values.Any(page => page.Length == 0)) throw new ArgumentException("reserved page has not been encoded");
        if (truncate && before.Batch is null)
            while (high > (Encrypted ? 4U : 2U) && safe.Remove(high - 1)) { remaining.Remove(--high); }
        var size = before.Meta.PageSize;
        var txid = checked(before.Meta.TransactionId + 1);
        // Monotone reservation: freeing a reserved page from the persisted list
        // may reduce the number of free-list pages, but never shrink M again.
        var reserved = 0;
        while (true)
        {
            var available = new SortedSet<uint>(safe);
            var persist = new SortedSet<uint>(remaining);
            var next = high;
            var manifests = new uint[reserved];
            for (var i = 0; i < manifests.Length; i++) manifests[i] = Draw(available, persist, ref next);
            var freeIds = new List<uint>();
            var per = (PayloadCapacity - (Encrypted ? 16 : 0)) / 4;
            // A one-page residue is deliberately retained only in memory: using
            // it to store itself cannot make useful reusable space. It is found
            // again by a later reclamation walk (the peer allocation contract).
            if (persist.Count >= 2)
                while ((persist.Count + per - 1) / per > freeIds.Count)
                    freeIds.Add(Draw(available, persist, ref next));
            var inlineCapacity = Encrypted ? StorageCryptoMeta.InlineCapacity(size) : StorageFormat.InlineCapacity(size);
            var overflowEntries = Math.Max(0, (before.Batch?.Pending.Length ?? 0) + body.Count + freeIds.Count - inlineCapacity);
            var required = (overflowEntries + StorageFormat.OverflowCapacity(size) - 1) / StorageFormat.OverflowCapacity(size);
            var pages = body.Select(pair => new StorageWrite(pair.Key, pair.Value)).ToList();
            var persisted = persist.ToArray();
            byte[] nextTag = new byte[16];
            // Allocate in chain order, seal in reverse order so each successor's
            // stored tag exists before its predecessor draws its own nonce.
            for (var i = freeIds.Count - 1; i >= 0; i--)
            {
                var from = Math.Min(i * per, persisted.Length);
                var count = Math.Min(per, persisted.Length - from);
                var contentOffset = Encrypted ? 16 : 0; var payload = new byte[contentOffset + count * 4];
                if (Encrypted) nextTag.CopyTo(payload, 0);
                for (var j = 0; j < count; j++) BinaryPrimitives.WriteUInt32BigEndian(payload.AsSpan(contentOffset + j * 4), persisted[from + j]);
                var encoded = StorageFormat.EncodePage(size, new(7, 0, (uint)count, i + 1 < freeIds.Count ? freeIds[i + 1] : 0), payload);
                StorageFormat.Stamp(encoded, txid);
                if (codec is not null) { encoded = codec.SealBody(freeIds[i], encoded); nextTag = encoded.AsSpan(size - 16).ToArray(); }
                pages.Add(new(freeIds[i], encoded));
            }
            // A reservation retry follows ordinary free-list serialization.
            // Encrypted attempts consume their seals even when this plan is
            // discarded, preserving the specified nonce stream across retries.
            if (required > reserved) { reserved = required; continue; }
            var entries = pages.Select(page => new StorageManifestEntry(page.Page, StorageFormat.ManifestDigest(page.Bytes, Encrypted)))
                .Concat(before.Batch?.Pending ?? []).OrderBy(entry => entry.Page).ToArray();
            if (entries.Select(entry => entry.Page).Distinct().Count() != entries.Length)
                throw new InvalidOperationException("pending body page was rewritten within a relaxed batch");
            var overflow = new StorageWrite[reserved];
            var consumed = Math.Min(entries.Length, inlineCapacity);
            uint chainDigest = 0;
            var idBytes = new byte[4];
            for (var i = 0; i < reserved; i++)
            {
                var count = Math.Min(StorageFormat.OverflowCapacity(size), entries.Length - consumed);
                var payload = new byte[16 + count * 8];
                BinaryPrimitives.WriteUInt64BigEndian(payload, txid);
                BinaryPrimitives.WriteUInt32BigEndian(payload.AsSpan(8), (uint)i);
                for (var j = 0; j < count; j++) StorageFormat.PutEntry(payload.AsSpan(16 + j * 8), entries[consumed + j]);
                var bytes = StorageFormat.EncodePage(size, new(8, 0, (uint)count, i + 1 < reserved ? manifests[i + 1] : 0), payload);
                StorageFormat.Stamp(bytes, txid);
                overflow[i] = new(manifests[i], bytes);
                BinaryPrimitives.WriteUInt32BigEndian(idBytes, manifests[i]);
                chainDigest = StorageFormat.Crc32(bytes, StorageFormat.Crc32(idBytes, chainDigest));
                consumed += count;
            }
            var meta = new StorageMeta(size, txid, root, next, freeIds.Count > 0 ? freeIds[0] : 0, livePages,
                reserved > 0 ? manifests[0] : 0, (uint)entries.Length, (uint)reserved, chainDigest) { Remap = Deferral?.Entries ?? [] };
            StorageEncryptedMeta? encryptedMeta = null;
            byte[] metaBytes;
            if (codec is null) metaBytes = StorageFormat.EncodeMeta(meta, entries.AsSpan(0, Math.Min(entries.Length, inlineCapacity)));
            else
            {
                encryptedMeta = new(meta, Tag(root).ToArray(), nextTag);
                var unsigned = StorageCryptoMeta.Encode(meta, encryptedMeta.RootTag, nextTag, entries.AsSpan(0, Math.Min(entries.Length, inlineCapacity)));
                metaBytes = codec.SealMeta((uint)(1 - before.FloorSlot), unsigned, overflow.Select(page => new StorageManifestPage(page.Page, page.Bytes)).ToArray());
            }
            var dependencies = new HashSet<uint>(entries.Select(entry => entry.Page));
            dependencies.UnionWith(manifests);
            if (persist.Overlaps(dependencies)) throw new InvalidOperationException("free list overlaps commit dependencies");
            return new(before, meta, pages.OrderBy(page => page.Page).ToArray(), overflow, metaBytes, persist, new(freeIds), dependencies) { Encrypted = encryptedMeta, LastReclamationLive = lastReclamationLive, ReclamationTransactionId = freeGeneration, HeldOrphans = new(held) };
        }
    }

    private bool Pending(uint page) => before.Batch is { } batch &&
        Array.BinarySearch(batch.Pending, new StorageManifestEntry(page, 0), StorageBatch.PageComparer) >= 0;

    private static uint Draw(SortedSet<uint> safe, SortedSet<uint> persisted, ref uint high)
    {
        if (safe.Count > 0)
        {
            var result = safe.Min; safe.Remove(result); persisted.Remove(result); return result;
        }
        if (high == uint.MaxValue) throw new SqlException(SqlStates.ProgramLimitExceeded, "database page limit exceeded");
        return high++;
    }
}

// Callers own writer admission and the short publication lock. A relaxed
// publication retains the durable floor and cumulative body manifest until sync.
internal sealed partial class StorageCommitter
{
    private readonly StoragePager pager;
    private bool stabilize;
    private bool directoryPending = true;
    private int committing;

    internal StorageCommitter(StoragePager pager, StorageRecovered recovered)
    {
        this.pager = pager; Current = recovered; stabilize = recovered.RequiresStabilization;
    }

    internal StorageRecovered Current { get; private set; }
    internal bool IsPoisoned { get; private set; }

    internal void Adopt(StorageRecovered recovered, bool stabilized = false)
    {
        if (IsPoisoned || Volatile.Read(ref committing) != 0) throw new InvalidOperationException("cannot adopt into active or poisoned storage");
        Current = recovered; stabilize = !stabilized && recovered.RequiresStabilization;
    }

    // Read-only adoption is not a durability event. Writers call this immediately
    // before their first byte-device mutation, including a remote owner's delta.
    internal async ValueTask StabilizeAsync(CancellationToken token)
    {
        token.ThrowIfCancellationRequested();
        if (IsPoisoned) throw new SqlException(SqlStates.IoError, "storage handle failed; close and reopen");
        try
        {
            if (directoryPending && pager.Store is FileBlockStore file) file.SyncDirectory();
            directoryPending = false;
            if (stabilize) await pager.Store.SyncAsync(token).ConfigureAwait(false);
            stabilize = false;
        }
        catch { IsPoisoned = true; throw; }
    }

    internal async ValueTask StageMemoryAsync(StorageCommitPlan plan, CancellationToken token)
    {
        if (IsPoisoned || !ReferenceEquals(plan.Before, Current) || Volatile.Read(ref committing) != 0)
            throw new InvalidOperationException("cannot stage into active, stale or poisoned storage");
        // No meta write or barrier: readers continue from Current. An abandoned
        // stage is unreachable and can be overwritten by the next plan.
        foreach (var write in plan.Body.Concat(plan.Manifest))
        {
            pager.Invalidate(write.Page);
            await pager.Store.WriteAsync((long)write.Page * pager.PageSize, write.Bytes, token).ConfigureAwait(false);
        }
    }
    internal void AdoptStagedMemory(StorageCommitPlan plan)
    {
        Current = new(plan.Meta, 1 - plan.Before.FloorSlot, 1 - plan.Before.FloorSlot,
            plan.ProtectedPages, plan.FreePages, plan.FreeListPages)
        { ManifestPages = plan.Manifest.Select(page => page.Page).ToHashSet(), Encrypted = plan.Encrypted, LastReclamationLive = plan.LastReclamationLive, ReclamationTransactionId = plan.ReclamationTransactionId, HeldOrphans = plan.HeldOrphans };
        stabilize = false; directoryPending = false;
    }

    internal async ValueTask CommitAsync(StorageCommitPlan plan, CancellationToken cancellationToken = default,
        bool synchronous = true, long? deadlineMicroseconds = null)
    {
        cancellationToken.ThrowIfCancellationRequested();
        if (IsPoisoned) throw new SqlException(SqlStates.IoError, "storage handle failed; close and reopen");
        if (!ReferenceEquals(plan.Before, Current)) throw new InvalidOperationException("stale storage commit plan");
        if (Interlocked.Exchange(ref committing, 1) != 0) throw new InvalidOperationException("overlapping storage commits");
        try
        {
            if (IsPoisoned) throw new SqlException(SqlStates.IoError, "storage handle failed; close and reopen");
            if (!ReferenceEquals(plan.Before, Current)) throw new InvalidOperationException("stale storage commit plan");
            // Preparation and all encoding checks happen before the guard. From
            // stabilization onward any failure must require recovery on reopen.
            try
            {
                await StabilizeAsync(cancellationToken).ConfigureAwait(false);
                var length = await pager.Store.GetLengthAsync(cancellationToken).ConfigureAwait(false);
                var needed = (long)plan.Meta.PageCount * pager.PageSize;
                if (needed > length)
                {
                    var allocation = StorageGrowth.Length(length, plan.Meta.PageCount, pager.PageSize);
                    await pager.Store.SetLengthAsync(allocation, cancellationToken).ConfigureAwait(false);
                }
                foreach (var write in plan.Body.Concat(plan.Manifest))
                {
                    pager.Invalidate(write.Page);
                    await pager.Store.WriteAsync((long)write.Page * pager.PageSize, write.Bytes, cancellationToken).ConfigureAwait(false);
                }
                var slot = 1 - Current.FloorSlot;
                await pager.Store.WriteAsync((long)slot * pager.PageSize, plan.MetaBytes, cancellationToken).ConfigureAwait(false);
                if (synchronous) await pager.Store.SyncAsync(cancellationToken).ConfigureAwait(false);
                var pending = plan.Body.Select(write => new StorageManifestEntry(write.Page, StorageFormat.ManifestDigest(write.Bytes, pager.Encrypted)))
                    .Concat(plan.Before.Batch?.Pending ?? []).OrderBy(entry => entry.Page).ToArray();
                var shrink = shrinkDeferred || plan.Meta.PageCount < plan.Before.Meta.PageCount || plan.Before.Batch?.ShrinkAfterFlush == true;
                var batch = synchronous ? null : new StorageBatch(
                    plan.Before.Batch?.FloorTransactionId ?? plan.Before.Meta.TransactionId,
                    plan.Before.Batch?.FloorFree ?? plan.Before.FreePages.ToArray(), pending,
                    plan.Before.Batch?.DeadlineMicroseconds ?? deadlineMicroseconds, shrink);
                Current = new(plan.Meta, slot, synchronous ? slot : plan.Before.FloorSlot, plan.ProtectedPages, plan.FreePages, plan.FreeListPages)
                {
                    ManifestPages = plan.Manifest.Select(page => page.Page).ToHashSet(), Encrypted = plan.Encrypted,
                    LastReclamationLive = plan.LastReclamationLive, ReclamationTransactionId = plan.ReclamationTransactionId, HeldOrphans = plan.HeldOrphans,
                    Batch = batch
                };
                if (synchronous && shrink) { await ShrinkAsync(plan.Meta.PageCount).ConfigureAwait(false); shrinkDeferred = false; }
                stabilize = false; directoryPending = false;
                var cap = pager.Encrypted ? StorageCryptoMeta.InlineCapacity(pager.PageSize) : StorageFormat.InlineCapacity(pager.PageSize);
                if (Current.Batch is { } pendingBatch && pendingBatch.Pending.Length >= cap)
                {
                    // The meta is already published. A failed cap flush revokes
                    // future reads/writes, but cannot fail this committed call.
                    try { await FlushAsync(token: CancellationToken.None).ConfigureAwait(false); }
                    catch (Exception error) when (error is IOException or SqlException or OperationCanceledException) { }
                }

            }
            catch { IsPoisoned = true; throw; }
        }
        finally { Volatile.Write(ref committing, 0); }
    }
}
