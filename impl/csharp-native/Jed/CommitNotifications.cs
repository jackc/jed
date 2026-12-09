namespace Jed;

/// <summary>One commit's change to one database (change-notifications.md §2): its name, its
/// <c>txid</c> after the commit, the relations whose rows it changed sorted by bytes (<c>null</c> when
/// unknown), and whether it changed the database's catalog.</summary>
public sealed record CommitEvent(string Database, ulong Txid, IReadOnlyList<string>? Tables, bool SchemaChanged);

/// <summary>A commit's table set as a client sends it in <c>commit_end</c> and an owner in a
/// <c>commit_notice</c> (spec/pageservice/README.md §3.5, §3.8).</summary>
internal sealed record CommitTableSet(string[]? Tables, bool SchemaChanged)
{
    internal static CommitTableSet Unknown { get; } = new(null, true);
    internal byte Flags => (byte)((SchemaChanged || Tables is null ? 1 : 0) | (Tables is null ? 2 : 0));
    internal string[] WireTables => Tables ?? [];
    internal static CommitTableSet FromWire(byte flags, string[] tables) =>
        (flags & 2) != 0 ? Unknown : new(tables, (flags & 1) != 0);
    /// <summary>Check C's shape test: names strictly ascending by bytes, each non-empty, none
    /// when the set is unknown, and no undefined flag bit.</summary>
    internal static bool WellFormed(byte flags, string[] tables)
    {
        if ((flags & ~3) != 0 || (flags & 2) != 0 && tables.Length != 0) return false;
        for (var i = 0; i < tables.Length; i++)
            if (tables[i].Length == 0 || i > 0 && Utf8NameComparer.Instance.Compare(tables[i - 1], tables[i]) >= 0) return false;
        return true;
    }
}

/// <summary>A handle's notification state (change-notifications.md §4): the one hook, a queue of
/// events, a <c>delivering</c> flag, per database the newest reported <c>txid</c>, and whether main
/// is watched through the page service.</summary>
internal sealed class CommitNotifier
{
    private readonly object sync = new();
    private Action<CommitEvent>? hook;
    private readonly Queue<CommitEvent> queue = new();
    private readonly Dictionary<string, ulong> seen = new(StringComparer.Ordinal);
    private bool delivering;
    private volatile bool installed;
    internal bool Installed => installed;
    internal bool WatchingMain { get { lock (sync) return watchingMain; } set { lock (sync) watchingMain = value; } }
    private bool watchingMain;

    /// <summary>Install, replace (<paramref name="value"/>) or remove (<c>null</c>) the hook. A new
    /// hook starts from the handle's current committed <c>txid</c>s; removing discards the queue.</summary>
    internal void Install(Action<CommitEvent>? value, IEnumerable<(string Name, ulong Txid)> current)
    {
        lock (sync)
        {
            hook = value; installed = value is not null; queue.Clear(); seen.Clear();
            if (value is not null) foreach (var (name, txid) in current) seen[name] = txid;
        }
    }
    /// <summary>A commit this handle made or published (an owner's client commit, a watcher's
    /// notice): queue its event and raise <c>seen</c>.</summary>
    internal void Commit(string database, ulong txid, CommitTableSet set)
    {
        lock (sync)
        {
            if (hook is null || seen.TryGetValue(database, out var last) && txid <= last) return;
            seen[database] = txid;
            queue.Enqueue(new(database, txid, set.Tables, set.SchemaChanged || set.Tables is null));
        }
    }
    /// <summary>A database observed at <paramref name="txid"/> (a begin, <c>data_version</c>, a
    /// watch reply): newer than any reported, and not watched, folds into one unknown-tables event.
    /// A database never reported before starts from it (an attachment attached since install).</summary>
    internal void Observe(string database, ulong txid, bool watched = false)
    {
        lock (sync)
        {
            if (hook is null) return;
            if (database == "main" && watchingMain && !watched) return;
            if (!seen.TryGetValue(database, out var last)) { seen[database] = txid; return; }
            if (txid <= last) return;
            seen[database] = txid;
            queue.Enqueue(new(database, txid, null, true));
        }
    }
    /// <summary>Raise <c>seen</c> without an event (a watch that starts from its reply's
    /// <c>txid</c>).</summary>
    internal void Start(string database, ulong txid)
    {
        lock (sync) { if (hook is not null && (!seen.TryGetValue(database, out var last) || txid > last)) seen[database] = txid; }
    }
    internal void Forget(string database) { lock (sync) seen.Remove(database); }

    /// <summary>Deliver queued events one at a time (§2.3). A second deliverer (another thread, or
    /// a hook's own commit) leaves its events to the first. A hook's exception propagates; the
    /// events after it stay queued.</summary>
    internal void Deliver()
    {
        lock (sync) { if (delivering || hook is null || queue.Count == 0) return; delivering = true; }
        try
        {
            while (true)
            {
                CommitEvent next; Action<CommitEvent> run;
                lock (sync)
                {
                    if (hook is null || queue.Count == 0) { delivering = false; return; }
                    next = queue.Dequeue(); run = hook;
                }
                run(next);
            }
        }
        catch { lock (sync) delivering = false; throw; }
    }
    /// <summary>Events no host call is there to deliver (an owner's client commit, a watcher's
    /// notice) go to a delivery task that ends when the queue is empty; a hook's exception ends that
    /// delivery, not the process.</summary>
    internal void DeliverDetached()
    {
        lock (sync) { if (delivering || hook is null || queue.Count == 0) return; }
        _ = Task.Run(() => { try { Deliver(); } catch { } });
    }
}
