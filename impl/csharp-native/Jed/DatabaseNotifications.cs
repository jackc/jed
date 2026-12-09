namespace Jed;

// change-notifications.md: data_version and the post-commit hook. A handle reports its own
// commits, its attachments' (each under its attachment name), its page-service clients' (as owner)
// and its owner's (as a watching page client).
public sealed partial class Database
{
    internal CommitNotifier Notifier { get; private set; } = new();
    internal string NotifyName { get; private set; } = "main";
    // An attachment reports to its parent handle's notifier under its name.
    internal void ReportTo(CommitNotifier notifier, string name) { Notifier = notifier; NotifyName = name; }
    private PageClientConnection? watchConnection;

    /// <summary>Install, replace or remove (<c>null</c>) this handle's one commit hook. A new hook
    /// is told of later commits only; a page client starts watching its owner.</summary>
    public async Task SetCommitHookAsync(Action<CommitEvent>? hook, CancellationToken cancellationToken = default)
    {
        List<(string, ulong)> current;
        lock (gate)
        {
            Check();
            current = [("main", current0())];
            foreach (var attached in attachments.Values) current.Add((attached.Name, attached.Database.Version));
        }
        Notifier.Install(hook, current);
        if (fileState is not null) await WatchAsync(cancellationToken).ConfigureAwait(false);
        ulong current0() => this.current.Meta.TransactionId;
    }

    /// <summary>The <c>txid</c> of the newest commit to <paramref name="name"/> (<c>main</c> or an
    /// attachment) this handle can see now, after catching up with other processes.</summary>
    public async Task<ulong> DataVersionAsync(string name = "main", CancellationToken cancellationToken = default)
    {
        ArgumentNullException.ThrowIfNull(name);
        Database target;
        if (name == "main") target = this;
        else lock (gate)
        {
            Check();
            target = attachments.TryGetValue(name, out var attached) ? attached.Database
                : throw new SqlException(SqlStates.UndefinedObject, $"database \"{name}\" is not attached");
        }
        ulong version;
        await using (var pin = await target.PinAsync(cancellationToken).ConfigureAwait(false)) version = pin.Snapshot.Meta.TransactionId;
        Notifier.Deliver();
        return version;
    }

    /// <summary>Deliver queued events on the calling thread (after its locks are released).</summary>
    internal void DeliverCommitEvents() => Notifier.Deliver();

    // §2.2: a database observed at a newer txid than any reported, and not watched, folds into one
    // unknown-tables event.
    internal void ObserveVersion(ulong transactionId)
    {
        if (Notifier.Installed) Notifier.Observe(NotifyName, transactionId);
    }

    // A page client with a hook watches its owner (README.md §3.8); without one it stops.
    private async ValueTask WatchAsync(CancellationToken cancellationToken)
    {
        PageClientConnection? client;
        lock (gate) client = fileState?.Client;
        if (client is null) { Notifier.WatchingMain = false; return; }
        Subscribe(client);
        var on = Notifier.Installed;
        var version = await client.WatchCommitsAsync(on, cancellationToken).ConfigureAwait(false);
        lock (gate) watchConnection = on ? client : null;
        Notifier.WatchingMain = on;
        if (on) Notifier.Observe(NotifyName, version, watched: true);
    }
    // A client that reconnects with a hook installed watches again on the new connection.
    private PageClientConnection? subscribed;
    private void Subscribe(PageClientConnection client)
    {
        lock (gate) { if (ReferenceEquals(subscribed, client)) return; subscribed = client; }
        client.CommitNotice += (transactionId, tables) => { Notifier.Commit(NotifyName, transactionId, tables); Notifier.DeliverDetached(); };
        // A connection that ends stops the watch it started, not a newer connection's.
        client.Closed += () =>
        {
            lock (gate) { if (!ReferenceEquals(watchConnection, client)) return; watchConnection = null; }
            Notifier.WatchingMain = false;
        };
    }
    internal void AttachWatch(PageClientConnection? client)
    {
        if (client is null || !Notifier.Installed) return;
        _ = Task.Run(async () =>
        {
            try { await WatchAsync(CancellationToken.None).ConfigureAwait(false); Notifier.DeliverDetached(); }
            catch (Exception error) when (error is SqlException or IOException or ObjectDisposedException) { }
        });
    }

    // §2.1, §4: the relations whose row stores differ from the committed ones, sorted by bytes, and
    // whether the catalog's definitions (not table state, statistics or sequence counters) differ.
    internal CommitTableSet? NotificationTableSet(PendingDatabase pending)
    {
        if (!Notifier.Installed && fileState is null) return null;
        var before = pending.Before.Catalog; var after = pending.Catalog;
        var names = new SortedSet<string>(Utf8NameComparer.Instance);
        var committed = before.Tables.ToDictionary(table => table.Name, StringComparer.Ordinal);
        var present = new HashSet<string>(StringComparer.Ordinal);
        foreach (var table in after.Tables)
        {
            present.Add(table.Name);
            if (!committed.TryGetValue(table.Name, out var old) || pending.Rewritten.Contains(table.Name) ||
                pending.Trees.TryGetValue(table.Name, out var tree) && tree.ChangedFrom(old.Root)) names.Add(table.Name);
        }
        foreach (var table in before.Tables) if (!present.Contains(table.Name)) names.Add(table.Name);
        return new(names.ToArray(), SchemaChanged(before, after));
    }
    private static bool SchemaChanged(Catalog before, Catalog after)
    {
        if (ReferenceEquals(before, after)) return false;
        try
        {
            var a = Definitions(before); var b = Definitions(after);
            if (a.Count != b.Count) return true;
            for (var i = 0; i < a.Count; i++)
                if (!a[i].Key.AsSpan().SequenceEqual(b[i].Key) || !a[i].Body.AsSpan().SequenceEqual(b[i].Body)) return true;
            return false;
        }
        catch (Exception error) when (error is SqlException or InvalidOperationException) { return true; }
    }
    // Catalog entries without table state (group 5), statistics (6), and with each sequence's
    // counter reset: what a schema change changes.
    private static List<CatalogEntry> Definitions(Catalog catalog)
    {
        var normalized = catalog with
        {
            Sequences = catalog.Sequences?.Select(sequence => sequence with { LastValue = 0, IsCalled = false }).ToArray(),
            // A pending catalog's roots are settled only at serialization: state is not schema.
            Tables = catalog.Tables.Select(table => table with { Root = 0, RowCount = 0, RootTag = default, Shape = null, ResidentRoot = null }).ToArray()
        };
        var entries = normalized.Entries(false).Where(entry => entry.Key.Length == 0 || entry.Key[0] is not (5 or 6)).ToList();
        entries.Sort((left, right) => left.Key.AsSpan().SequenceCompareTo(right.Key));
        return entries;
    }
}
