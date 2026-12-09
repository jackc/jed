package org.jed;

import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.TreeSet;
import java.util.function.Consumer;

/**
 * A handle's change-notification state (change-notifications.md §4): the hook, the queue that
 * orders its events, per database the newest txid reported ({@code seen}), and main's watch.
 * One lock; a handle without a hook tests one volatile flag.
 */
final class CommitNotifier {
    /** A local commit's event before its txid is known. */
    record Pending(String database, List<String> tables, boolean schemaChanged) {
        Pending { tables = List.copyOf(tables); }
        /** commit_end / commit_notice flags (pageservice README §3.5). */
        int flags() { return schemaChanged ? 1 : 0; }
        /** The wire form; unknown when its notice would exceed max_frame_length. */
        org.jed.host.PageProtocol.CommitEnd wire() {
            long size = 1 + 4 + 8 + 1 + 4;
            for (String table : tables) size += 4 + SqlText.encode(table).length;
            if (size > org.jed.host.PageProtocol.MAX_FRAME) return org.jed.host.PageProtocol.CommitEnd.unknown();
            return new org.jed.host.PageProtocol.CommitEnd(flags(), tables);
        }
    }

    private volatile boolean on;
    private Consumer<CommitEvent> hook;
    private final ArrayDeque<CommitEvent> queue = new ArrayDeque<>();
    private boolean delivering;
    private final Map<String, Long> seen = new HashMap<>();
    /** The page connection whose watch covers main (0: none). */
    private Object watcher;

    boolean enabled() { return on; }

    synchronized void setHook(Consumer<CommitEvent> value, Map<String, Long> current) {
        queue.clear(); seen.clear(); watcher = null;
        if (value != null) seen.putAll(current);
        hook = value; on = value != null;
    }
    synchronized void attached(String name, long txid) { if (on) seen.put(name, txid); }
    synchronized void detached(String name) { if (on) seen.remove(name); }
    /** A commit the hook is not told of (a maintenance commit) moved database to txid. */
    synchronized void advanced(String database, long txid) {
        if (!on) return;
        if (Long.compareUnsigned(txid, seen.getOrDefault(database, 0L)) > 0) seen.put(database, txid);
    }
    /** A durable local commit, queued before its root is visible; dropped when already reported. */
    synchronized void committed(Pending event, long txid) {
        if (!on || hook == null) return;
        if (Long.compareUnsigned(txid, seen.getOrDefault(event.database(), 0L)) <= 0) return;
        seen.put(event.database(), txid);
        queue.addLast(new CommitEvent(event.database(), txid, event.tables(), event.schemaChanged()));
    }
    /** Another process's commit: an owner's client commit or a watcher's commit notice. */
    synchronized void foreign(String database, long txid, List<String> tables, boolean known, boolean schemaChanged) {
        if (!on || hook == null) return;
        if (Long.compareUnsigned(txid, seen.getOrDefault(database, 0L)) <= 0) return;
        seen.put(database, txid);
        queue.addLast(new CommitEvent(database, txid, known ? tables : null, schemaChanged || !known));
    }
    /** main's watch took effect at txid; with reportGap the unreported commits fold into one event. */
    synchronized void watchStarted(long txid, boolean reportGap, Object connection) {
        if (!on || hook == null) return;
        watcher = connection;
        if (Long.compareUnsigned(txid, seen.getOrDefault("main", 0L)) <= 0) return;
        seen.put("main", txid);
        if (reportGap) queue.addLast(new CommitEvent("main", txid, null, true));
    }
    synchronized void watchEnded() { watcher = null; }
    synchronized boolean watching(Object connection) { return watcher != null && watcher == connection; }
    /** A begin pinned these databases (main first, then attachments by name). */
    synchronized void observed(List<Map.Entry<String, Long>> pinned, boolean mainWatched) {
        if (!on || hook == null) return;
        for (var entry : pinned) {
            String database = entry.getKey(); long txid = entry.getValue();
            if (mainWatched && database.equals("main")) continue;
            Long previous = seen.get(database);
            if (previous == null) { seen.put(database, txid); continue; }
            if (Long.compareUnsigned(txid, previous) <= 0) continue;
            seen.put(database, txid);
            queue.addLast(new CommitEvent(database, txid, null, true));
        }
    }
    /** Delivers on a thread of its own the events no call is there to deliver. */
    void deliverAsync() {
        if (!on) return;
        synchronized (this) { if (delivering || queue.isEmpty() || hook == null) return; }
        Thread.ofVirtual().name("jed-commit-hook").start(() -> {
            try { deliver(); } catch (RuntimeException | Error ignored) { /* No call receives it; the events after it stay queued. */ }
        });
    }
    /** One event at a time, no lock held; a running delivery delivers events queued meanwhile. */
    void deliver() {
        if (!on) return;
        synchronized (this) { if (delivering || queue.isEmpty()) return; delivering = true; }
        boolean finished = false;
        try {
            while (true) {
                Consumer<CommitEvent> current; CommitEvent event;
                synchronized (this) {
                    current = hook;
                    if (current == null || queue.isEmpty()) { queue.clear(); delivering = false; finished = true; return; }
                    event = queue.removeFirst();
                }
                current.accept(event);
            }
        } finally { if (!finished) synchronized (this) { delivering = false; } }
    }

    // --- table sets (change-notifications.md §2.1) -------------------------------------------------

    /** The commit event of the change from base to next for one database. */
    static Pending pending(String database, Engine.Snapshot base, Engine.Snapshot next) {
        base = base.withoutDomains(); next = next.withoutDomains();
        var tables = new TreeSet<String>(SqlText::compare);
        boolean schema = false;
        for (var entry : next.tables().entrySet()) {
            Engine.Table before = base.tables().get(entry.getKey()), after = entry.getValue();
            if (before == null) { tables.add(entry.getKey()); schema = true; continue; }
            if (before == after) continue;
            if (before.rows() != after.rows() || before.nextRowId() != after.nextRowId()) tables.add(entry.getKey());
            if (!sameDefinition(before, after)) schema = true;
        }
        for (String name : base.tables().keySet()) if (!next.tables().containsKey(name)) { tables.add(name); schema = true; }
        if (!schema) schema = !Objects.equals(base.types(), next.types()) || !Objects.equals(base.views(), next.views())
            || !Objects.equals(base.collations(), next.collations()) || !sameSequences(base.sequences(), next.sequences());
        return new Pending(database, new ArrayList<>(tables), schema);
    }
    private static boolean sameSequences(Map<String, Engine.Sequence> left, Map<String, Engine.Sequence> right) {
        if (left == right) return true;
        if (!left.keySet().equals(right.keySet())) return false;
        for (var entry : left.entrySet()) {
            Engine.Sequence a = entry.getValue(), b = right.get(entry.getKey());
            if (a == b) continue;
            // Moving only the counter (nextval, setval, RESTART) is not a catalog change.
            if (!a.name().equals(b.name()) || a.increment() != b.increment() || a.minimum() != b.minimum() || a.maximum() != b.maximum()
                || a.start() != b.start() || a.cache() != b.cache() || a.cycle() != b.cycle()
                || !Objects.equals(a.owner(), b.owner()) || a.ownerColumn() != b.ownerColumn()) return false;
        }
        return true;
    }
    private static boolean sameDefinition(Engine.Table a, Engine.Table b) {
        if (!a.name().equals(b.name()) || !a.columns().equals(b.columns()) || !Arrays.equals(a.primaryKey(), b.primaryKey())
            || a.unique().size() != b.unique().size() || !a.checks().equals(b.checks()) || !a.foreignKeys().equals(b.foreignKeys())
            || !a.exclusions().equals(b.exclusions()) || a.indexes().size() != b.indexes().size()) return false;
        for (int i = 0; i < a.unique().size(); i++) if (!Arrays.equals(a.unique().get(i), b.unique().get(i))) return false;
        for (int i = 0; i < a.indexes().size(); i++) {
            Engine.Index x = a.indexes().get(i), y = b.indexes().get(i);
            if (x == y) continue;
            if (!x.name().equals(y.name()) || !x.keys().equals(y.keys()) || x.unique() != y.unique() || x.constraint() != y.constraint()
                || !Objects.equals(x.predicate(), y.predicate()) || x.kind() != y.kind()
                || !Objects.equals(x.timezoneDependencies(), y.timezoneDependencies()) || !x.hostDependencies().equals(y.hostDependencies())) return false;
        }
        return true;
    }
}
