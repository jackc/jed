using static Jed.IntegrityKinds;

namespace Jed;

public enum IntegrityLevel { Full, Quick }
public sealed record IntegrityCheckOptions(IntegrityLevel Level = IntegrityLevel.Full, bool Constraints = false, int MaxFindings = 100);
public sealed record IntegrityFinding(string Kind, string Database, string? Object, uint? Page, byte[]? Key, string Detail);
public sealed record IntegritySkip(string Object, string Reason);
public sealed record IntegrityReport(IReadOnlyList<IntegrityFinding> Findings, bool Truncated, IReadOnlyList<IntegritySkip> Skipped, long Pages, long Rows)
{
    public bool Ok => Findings.Count == 0 && !Truncated;
}

public sealed partial class Database
{
    /// <summary>Walk the named database's pinned committed snapshot (integrity-check.md).</summary>
    public Task<IntegrityReport> IntegrityCheckAsync(string name = "main", IntegrityCheckOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        ArgumentNullException.ThrowIfNull(name);
        options ??= new();
        ArgumentOutOfRangeException.ThrowIfNegative(options.MaxFindings);
        return name == "main" ? CheckSnapshot(name, options, cancellationToken) :
            WithAttachmentAsync(name, false, target => target.CheckSnapshot(name, options, cancellationToken));
    }

    private async Task<IntegrityReport> CheckSnapshot(string name, IntegrityCheckOptions options, CancellationToken token)
    {
        try
        {
            for (var attempt = 0; attempt < 10; attempt++)
            {
                await using var pin = await PinAsync(token).ConfigureAwait(false);
                var snapshot = pin.Snapshot;
                StorageRecovered? storage;
                lock (gate)
                {
                    Check();
                    storage = committer.Current;
                    if (fileState?.Client is not null) storage = null;
                    if (storage is not null && storage.Meta.TransactionId != snapshot.Meta.TransactionId) continue;
                    snapshot = snapshot with { Pager = snapshot.Pager ?? pager };
                }
                await using var session = CreateSession();
                var catalog = snapshot.Catalog.BindCollations(Environment.UnicodeData, Environment.TimeZones, Environment);
                var check = new IntegrityWalk(this, name, snapshot with { Catalog = catalog }, storage, ephemeral, options, session, token);
                return await check.Run().ConfigureAwait(false);
            }
            throw new SqlException(SqlStates.ObjectInUse, "database changed repeatedly during integrity check");
        }
        catch (OperationCanceledException) { throw new SqlException(SqlStates.QueryCanceled, "integrity check canceled"); }
        catch (IOException error) { throw new SqlException(SqlStates.IoError, error.Message); }
    }
}

// Walks keep the current path, a reachability bitmap, and the entries of one row.
// The full and constraints passes stream the pinned table again in storage order.
internal sealed partial class IntegrityWalk(Database database, string name, DatabaseSnapshot snapshot,
    StorageRecovered? storage, bool ephemeral, IntegrityCheckOptions options, Session session, CancellationToken token)
{
    private sealed class LimitReached : Exception;
    private readonly List<IntegrityFinding> findings = [];
    private readonly List<IntegritySkip> skipped = [];
    private readonly HashSet<string> unreadable = new(StringComparer.Ordinal);
    private readonly HashSet<string> damaged = new(StringComparer.Ordinal);
    private readonly byte[] reached = new byte[(snapshot.Meta.PageCount + 7L) / 8];
    private readonly PendingDatabase pending = new(snapshot);
    private long pages, rows;
    private StoragePager Pager => snapshot.Pager!;
    private Catalog Catalog => snapshot.Catalog;
    private StorageMeta Meta => snapshot.Meta;
    private Meter Meter() => new(session, 0, token);

    private void Report(string kind, string? obj = null, uint? page = null, byte[]? key = null, string? detail = null)
    {
        if (options.MaxFindings != 0 && findings.Count == options.MaxFindings) throw new LimitReached();
        findings.Add(new(kind, name, obj, page, key, detail ?? kind.Replace('_', ' ')));
    }
    private bool Live(uint page) => (reached[page >> 3] & (1 << (int)(page & 7))) != 0;
    private bool Reach(string obj, uint page, byte[]? key = null)
    {
        token.ThrowIfCancellationRequested();
        if (page < (Pager.Encrypted ? 4 : 2) || page >= Meta.PageCount)
            Report(PageOutOfRange, obj, page, key);
        else if (Live(page)) Report(PageReachedTwice, obj, page, key);
        else
        {
            reached[page >> 3] |= (byte)(1 << (int)(page & 7)); pages++;
            return true;
        }
        unreadable.Add(obj);
        return false;
    }
    internal async Task<IntegrityReport> Run()
    {
        var truncated = false;
        try
        {
            token.ThrowIfCancellationRequested();
            await Generation().ConfigureAwait(false);
            var tables = Catalog.Tables.OrderBy(t => t.Name, Utf8NameComparer.Instance);
            foreach (var table in tables)
            {
                var count = await Tree(table, null).ConfigureAwait(false);
                if (count != table.RowCount && !unreadable.Contains(table.Name)) Report(RowCountMismatch, table.Name);
                foreach (var index in (table.Indexes ?? []).OrderBy(i => i.Name, Utf8NameComparer.Instance))
                {
                    var before = findings.Count;
                    var entries = index.Kind == 2 ? await Gist(table, index).ConfigureAwait(false) : await Tree(table, index).ConfigureAwait(false);
                    if (findings.Count != before) damaged.Add(index.Name);
                    if (options.Level == IntegrityLevel.Full) await Agreement(table, index, entries).ConfigureAwait(false);
                }
            }
            if (options.Constraints)
                foreach (var table in tables) await Constraints(table).ConfigureAwait(false);
            await Space().ConfigureAwait(false);
        }
        catch (LimitReached) { truncated = true; }
        return new(findings, truncated, skipped, pages, rows);
    }
    private async Task Generation()
    {
        var fresh = new StoragePager(Pager.Store, Pager.PageSize, 0, Pager.Codec);
        if (!ephemeral && !Pager.Encrypted && storage is not null)
        {
            var raw = new byte[Meta.PageSize];
            await Pager.Store.ReadAsync((long)storage.Slot * raw.Length, raw, token).ConfigureAwait(false);
            var length = await Pager.Store.GetLengthAsync(token).ConfigureAwait(false);
            var meta = StorageFormat.ParseMeta(raw, length);
            if (meta is null) Report(MetaInvalid, page: (uint)storage.Slot);
            else if (meta.TransactionId == Meta.TransactionId && meta.ManifestEntries != 0 &&
                await StorageRecovery.ValidateManifestAsync(Pager.Store, meta, raw, token).ConfigureAwait(false) is null)
                Report(ManifestPageMismatch, page: meta.ManifestHead);
        }
        try
        {
            var (shape, entries) = await CatalogTree.ReadAsync(fresh, Meta, snapshot.Encrypted?.RootTag ?? default, token).ConfigureAwait(false);
            var tree = new StorageTree(fresh, CatalogTree.Schema, Meta.Root, Meta.PageCount, snapshot.Encrypted?.RootTag ?? default, shape);
            foreach (var page in await tree.PagesAsync(token).ConfigureAwait(false)) Reach("catalog", page);
            var encoded = Catalog.Entries(Pager.Encrypted);
            if (entries.Length != encoded.Count || !entries.Zip(encoded).All(pair =>
                pair.First.Key.AsSpan().SequenceEqual(pair.Second.Key) && pair.First.Body.AsSpan().SequenceEqual(pair.Second.Body)))
                Report(CatalogMismatch, page: Meta.Root);
        }
        catch (SqlException error) when (error.SqlState == SqlStates.DataCorrupted)
        { unreadable.Add("catalog"); Report(CatalogPageCorrupt, page: Meta.Root, detail: error.Message); }
        foreach (var sequence in Catalog.Sequences ?? [])
            if (sequence.LastValue < sequence.Minimum || sequence.LastValue > sequence.Maximum)
                Report(SequenceOutOfRange, sequence.Name);
    }
    private async Task Space()
    {
        var count = pages;
        if (storage is not null && !ephemeral)
        {
            IEnumerable<uint> free = storage.FreePages, chain = storage.FreeListPages;
            if (!Pager.Encrypted)
            {
                try { (free, chain) = await StorageRecovery.ReadFreeListAsync(Pager.Store, Meta, [], token).ConfigureAwait(false); }
                catch (SqlException error) when (error.SqlState == SqlStates.DataCorrupted)
                { Report(FreeListCorrupt, page: Meta.FreeListHead, detail: error.Message); free = []; chain = []; }
            }
            foreach (var page in chain)
            {
                token.ThrowIfCancellationRequested(); pages++;
                if (Live(page)) Report(FreePageLive, page: page);
            }
            foreach (var page in free)
            {
                token.ThrowIfCancellationRequested();
                if (page < (Pager.Encrypted ? 4 : 2) || page >= Meta.PageCount) Report(FreePageOutOfRange, page: page);
                else if (Live(page)) Report(FreePageLive, page: page);
                else if (storage.ProtectedPages.Contains(page)) Report(FreePageManifestDependency, page: page);
            }
        }
        if (!ephemeral && count != Meta.LivePages && unreadable.Count == 0) Report(LiveCountMismatch);
    }
}
