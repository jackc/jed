package org.jed;

import java.nio.file.Files;
import java.util.ArrayList;
import java.util.List;

/** change-notifications.md §5: the per-core host-API cases (the cross-process case is the process corpus). */
public final class ChangeNotificationTest {
    private ChangeNotificationTest() { }
    public static void main(String[] args) throws Exception {
        tables(); sequences(); blocks(); attachments(); reentrant(); replacing(); throwing(); compaction();
        System.out.println("ChangeNotificationTest passed (table sets, sequences, blocks, attachments, reentrancy, hook lifecycle, compaction)");
    }
    private static final class Log implements java.util.function.Consumer<CommitEvent> {
        final List<String> events = new ArrayList<>();
        public synchronized void accept(CommitEvent event) { events.add(render(event)); }
        synchronized List<String> take() { var out = List.copyOf(events); events.clear(); return out; }
        synchronized int size() { return events.size(); }
    }
    static String render(CommitEvent event) {
        String tables = event.tables() == null ? "?" : event.tables().isEmpty() ? "-" : String.join(",", event.tables());
        return event.database() + " " + event.txid() + " " + tables + (event.schemaChanged() ? " schema" : "");
    }
    private static Log record(Database database) { Log log = new Log(); database.setCommitHook(log); return log; }
    private static void expect(List<String> got, String... want) {
        if (!got.equals(List.of(want))) throw new AssertionError("events " + got + ", want " + List.of(want));
    }
    private static void tables() {
        try (Database db = Database.memory()) {
            db.execute("CREATE TABLE t (id i64 PRIMARY KEY, v i64)");
            db.execute("CREATE TABLE u (id i64 PRIMARY KEY, t_id i64 REFERENCES t ON DELETE CASCADE)");
            db.execute("CREATE SEQUENCE s");
            long base = db.dataVersion("main");
            Log log = record(db);
            db.execute("INSERT INTO t VALUES (1, 1), (2, 2)");
            db.execute("INSERT INTO u VALUES (10, 1)");
            db.execute("DELETE FROM t WHERE id = 99");
            db.execute("UPDATE t SET v = v WHERE id = 2");
            db.execute("DELETE FROM t WHERE id = 1");
            db.execute("CREATE INDEX t_v ON t (v)");
            db.execute("SELECT nextval('s')");
            db.execute("ALTER TABLE u RENAME TO w");
            db.execute("DROP TABLE w");
            db.execute("DELETE FROM t");
            expect(log.take(), "main " + (base + 1) + " t", "main " + (base + 2) + " u", "main " + (base + 3) + " t",
                "main " + (base + 4) + " t,u", "main " + (base + 5) + " - schema", "main " + (base + 6) + " -",
                "main " + (base + 7) + " u,w schema", "main " + (base + 8) + " w schema", "main " + (base + 9) + " t");
            check(db.dataVersion("main") == base + 9, "data version after table commits");
        }
    }
    private static void sequences() {
        try (Database db = Database.memory()) {
            long base = db.dataVersion("main");
            Log log = record(db);
            for (String sql : List.of("CREATE SEQUENCE s", "SELECT nextval('s')", "SELECT setval('s', 10)", "ALTER SEQUENCE s RESTART",
                    "ALTER SEQUENCE s INCREMENT BY 2", "ALTER SEQUENCE s RENAME TO s2", "DROP SEQUENCE s2")) db.execute(sql);
            expect(log.take(), "main " + (base + 1) + " - schema", "main " + (base + 2) + " -", "main " + (base + 3) + " -",
                "main " + (base + 4) + " -", "main " + (base + 5) + " - schema", "main " + (base + 6) + " - schema", "main " + (base + 7) + " - schema");
        }
    }
    private static void blocks() {
        try (Database db = Database.memory()) {
            db.execute("CREATE TABLE b (id i64 PRIMARY KEY)");
            db.execute("CREATE TABLE a (id i64 PRIMARY KEY)");
            long base = db.dataVersion("main");
            Log log = record(db);
            try (Session s = db.session()) {
                s.execute("BEGIN");
                s.execute("INSERT INTO b VALUES (1)");
                s.execute("INSERT INTO a VALUES (1)");
                s.execute("CREATE TABLE c (id i64 PRIMARY KEY)");
                expect(log.take());
                s.execute("COMMIT");
                expect(log.take(), "main " + (base + 1) + " a,b,c schema");
                s.execute("BEGIN"); s.execute("INSERT INTO a VALUES (2)"); s.execute("ROLLBACK");
                s.execute("WITH x AS (INSERT INTO a VALUES (3) RETURNING id) INSERT INTO b SELECT id FROM x");
                s.execute("BEGIN"); s.execute("COMMIT");
                expect(log.take(), "main " + (base + 2) + " a,b");
            }
            check(db.dataVersion("main") == base + 2, "data version after a block");
        }
    }
    private static void attachments() {
        try (Database db = Database.memory()) {
            db.attach("aux", AttachSource.memory(), false);
            db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
            db.execute("CREATE TABLE aux.x (id i64 PRIMARY KEY)");
            long main = db.dataVersion("main"), aux = db.dataVersion("aux");
            Log log = record(db);
            try (Session s = db.session()) {
                s.execute("BEGIN"); s.execute("INSERT INTO aux.x VALUES (1)"); s.execute("INSERT INTO t VALUES (1)"); s.execute("COMMIT");
            }
            db.execute("INSERT INTO aux.x VALUES (2)");
            expect(log.take(), "main " + (main + 1) + " t", "aux " + (aux + 1) + " x", "aux " + (aux + 2) + " x");
            check(db.dataVersion("aux") == aux + 2, "attachment data version");
            for (String name : List.of("temp", "nope")) expectState("42704", () -> db.dataVersion(name));
            db.detach("aux");
            expectState("42704", () -> db.dataVersion("aux"));
        }
    }
    private static void reentrant() {
        try (Database db = Database.memory()) {
            db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
            db.execute("CREATE TABLE audit (n i64)");
            long base = db.dataVersion("main");
            Log log = new Log(); String[] failure = new String[1];
            db.setCommitHook(event -> {
                log.accept(event);
                if (List.of("t").equals(event.tables())) {
                    db.execute("INSERT INTO audit VALUES (1)");
                    if (log.size() != 1) failure[0] = "the hook's own commit was delivered inside it";
                }
            });
            db.execute("INSERT INTO t VALUES (1)");
            check(failure[0] == null, String.valueOf(failure[0]));
            expect(log.take(), "main " + (base + 1) + " t", "main " + (base + 2) + " audit");
        }
    }
    private static void replacing() {
        try (Database db = Database.memory()) {
            db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
            Log first = record(db);
            db.execute("INSERT INTO t VALUES (1)");
            Log second = record(db);
            db.execute("INSERT INTO t VALUES (2)");
            db.setCommitHook(null);
            db.execute("INSERT INTO t VALUES (3)");
            check(first.take().size() == 1 && second.take().size() == 1, "replaced and removed hooks");
        }
    }
    private static void throwing() {
        try (Database db = Database.memory()) {
            db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
            long base = db.dataVersion("main");
            Log log = new Log();
            db.setCommitHook(event -> { if (event.txid() == base + 1) throw new IllegalStateException("hook failure"); log.accept(event); });
            try { db.execute("INSERT INTO t VALUES (1)"); throw new AssertionError("hook failure swallowed"); }
            catch (IllegalStateException expected) { check(expected.getMessage().equals("hook failure"), "hook failure propagates"); }
            db.execute("INSERT INTO t VALUES (2)");
            expect(log.take(), "main " + (base + 2) + " t");
            check(db.dataVersion("main") == base + 2, "data version after a failing hook");
        }
    }
    private static void compaction() throws Exception {
        var directory = Files.createTempDirectory("jed-notify-");
        var path = directory.resolve("notify-compact.jed");
        try (Database db = Database.createExclusive(path, 4096, 1 << 20)) {
            db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
            long base = db.dataVersion("main");
            Log log = record(db);
            db.execute("INSERT INTO t VALUES (1)");
            db.compact("main");
            check(db.dataVersion("main") == base + 2, "compaction advances the data version");
            db.execute("INSERT INTO t VALUES (2)");
            expect(log.take(), "main " + (base + 1) + " t", "main " + (base + 3) + " t");
        } finally { try (var files = Files.walk(directory)) { for (var file : files.sorted(java.util.Comparator.reverseOrder()).toList()) Files.deleteIfExists(file); } }
    }
    private static void expectState(String state, Runnable action) {
        try { action.run(); } catch (SqlException failure) { check(failure.sqlState().equals(state), "state " + failure.sqlState() + ", want " + state); return; }
        throw new AssertionError("expected " + state);
    }
    private static void check(boolean value, String message) { if (!value) throw new AssertionError(message); }
}
