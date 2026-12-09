package org.jed;

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Arrays;
import java.util.Map;
import java.util.TreeMap;

/**
 * Physical large-value chain keeping (large-values.md §15.2), the Go chain_sharing_test.go cases:
 * page numbers are pinned across cores, so every core keeps the same chains.
 */
public final class ChainSharingTest {
    private ChainSharingTest() {}
    private static final int PAGE = 256;
    public static void main(String[] args) throws Exception {
        Path directory = Files.createTempDirectory("jed-chain-sharing-");
        // Every commit recounts its live pages by a reachability walk, as Go's setVerifyLivePages does.
        FileDatabase.verifyLiveForTesting = true;
        try {
            rootLeafKeepsInSessionChains(directory.resolve("root.jed"));
            upsertAndRewriteKeepChains(directory.resolve("upsert.jed"));
        } finally {
            FileDatabase.verifyLiveForTesting = false;
            try (var walk = Files.walk(directory)) { for (var file : walk.sorted(java.util.Comparator.reverseOrder()).toList()) Files.deleteIfExists(file); }
        }
    }

    /** A single root leaf is re-read from the page its commit wrote, so a row written in this session keeps its chain. */
    private static void rootLeafKeepsInSessionChains(Path path) throws Exception {
        try (Database database = Database.create(path, FileOptions.builder().pageSize(PAGE).build()); Session session = database.session()) {
            session.execute("CREATE TABLE r (id i32 PRIMARY KEY, body text, n i32)");
            session.execute("INSERT INTO r VALUES (1, '" + filler(600) + "', 1)");
            Map<Integer, byte[]> before = overflowPages(path);
            check(before.size() == 3, "expected 3 overflow pages, got " + before.size());
            session.execute("INSERT INTO r VALUES (2, 'small', 2)");
            session.execute("UPDATE r SET n = n + 10");
            check(same(before, overflowPages(path)), "a chain page was written");
            try (Rows rows = session.query("SELECT length(body), n FROM r ORDER BY id")) {
                Row first = rows.next(), second = rows.next();
                check(first.values().get(0).asInteger() == 600 && first.values().get(1).asInteger() == 11
                    && second.values().get(0).asInteger() == 5 && second.values().get(1).asInteger() == 12, "root leaf rows");
            }
        }
    }

    /**
     * ON CONFLICT DO UPDATE and a table rewrite keep an unwritten large value's chain, as UPDATE does:
     * no overflow page is written or changed. (Go's version corrupts the chains to prove they are not
     * read either; a Java leaf rewrite walks its kept chains to list their pages, a read that changes
     * no page number, so this checks the pages instead.)
     */
    private static void upsertAndRewriteKeepChains(Path path) throws Exception {
        try (Database database = Database.create(path, FileOptions.builder().pageSize(PAGE).build()); Session session = database.session()) {
            session.execute("CREATE TABLE t (id i32 PRIMARY KEY, body text, n i32)");
            StringBuilder small = new StringBuilder();
            for (int g = 4; g <= 12; g++) small.append(g == 4 ? "" : ", ").append("(").append(g).append(", 'small ").append(g).append("', ").append(g).append(")");
            session.execute("INSERT INTO t VALUES (1, '" + filler(600) + "', 1), (2, '" + filler(200) + "y".repeat(200) + "', 2), (3, '" + "x".repeat(600) + "', 3), " + small);
        }
        Map<Integer, byte[]> before = overflowPages(path);
        check(before.size() >= 4, "expected several overflow pages, got " + before.size());
        try (Database database = Database.open(path); Session session = database.session()) {
            session.execute("INSERT INTO t VALUES (1, 'a', 0), (2, 'b', 0) ON CONFLICT (id) DO UPDATE SET n = t.n + 100");
            check(same(before, overflowPages(path)), "ON CONFLICT DO UPDATE wrote a chain page");
            session.execute("ALTER TABLE t ADD COLUMN extra i32 DEFAULT 7");
            check(same(before, overflowPages(path)), "ALTER TABLE ADD COLUMN wrote a chain page");
            session.execute("ALTER TABLE t DROP COLUMN extra");
            check(same(before, overflowPages(path)), "ALTER TABLE DROP COLUMN wrote a chain page");
            try (Rows rows = session.query("SELECT sum(n), sum(length(body)) FROM t")) { Row row = rows.next(); check(row.values().get(0).asInteger() == 278 && row.values().get(1).asInteger() == 1666, "rows after rewrites: " + row.values()); }
        }
    }

    private static Map<Integer, byte[]> overflowPages(Path path) throws Exception {
        byte[] file = Files.readAllBytes(path); Map<Integer, byte[]> pages = new TreeMap<>();
        for (int i = 2; (i + 1) * PAGE <= file.length; i++) if (file[i * PAGE] == 4) pages.put(i, Arrays.copyOfRange(file, i * PAGE, (i + 1) * PAGE));
        return pages;
    }
    private static boolean same(Map<Integer, byte[]> left, Map<Integer, byte[]> right) {
        if (!left.keySet().equals(right.keySet())) return false;
        for (var entry : left.entrySet()) if (!Arrays.equals(entry.getValue(), right.get(entry.getKey()))) return false;
        return true;
    }
    /** The shared deterministic filler (Go fileformat_golden_test.go fillerText): incompressible base64 letters. */
    static String filler(int length) {
        String alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
        int x = 0x4A454442; StringBuilder out = new StringBuilder(length);
        for (int i = 0; i < length; i++) { x ^= x << 13; x ^= x >>> 17; x ^= x << 5; out.append(alphabet.charAt(Integer.remainderUnsigned(x, 64))); }
        return out.toString();
    }
    private static void check(boolean value, String message) { if (!value) throw new AssertionError(message); }
}
