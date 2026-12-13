package org.jed;

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.*;

/** Shared malformed-image reports including every identity field and prefix truncation. */
final class IntegrityCheckTest {
    private static long number(JsonNode node) { return Long.parseLong(node.number().toString()); }
    private static String text(JsonNode node) { return node.kind() == JsonNode.Kind.NULL ? null : node.string(); }
    private static void same(Object expected, Object got) {
        if (!Objects.equals(expected, got)) throw new AssertionError("expected " + expected + ", got " + got);
    }
    private static void verify(JsonNode want, IntegrityReport actual) {
        List<JsonNode> findings = want.get("findings").elements();
        same(findings.size(), actual.findings().size());
        for (int i = 0; i < findings.size(); i++) {
            var item = findings.get(i); var got = actual.findings().get(i);
            same(text(item.get("kind")), got.kind()); same(text(item.get("database")), got.database());
            same(text(item.get("object")), got.object());
            same(item.get("page").kind() == JsonNode.Kind.NULL ? null : number(item.get("page")), got.page());
            same(text(item.get("key")), got.key() == null ? null : HexFormat.of().formatHex(got.key()));
        }
        var skips = want.get("skipped").elements().stream().map(item -> new IntegrityReport.Skip(text(item.get("object")), text(item.get("reason")))).toList();
        same(skips, actual.skipped()); same(want.get("truncated").booleanValue(), actual.truncated());
        same(number(want.get("pages")), actual.pages()); same(number(want.get("rows")), actual.rows());
    }
    static void run(Path spec) throws Exception {
        Path root = spec.resolve("fileformat/integrity"), scratch = Files.createTempDirectory("jed-integrity-");
        int attempts = 0, failed = 0;
        try (var paths = Files.list(root)) {
            for (Path file : paths.filter(p -> p.toString().endsWith(".json")).sorted().toList()) {
                var fixture = JsonNode.parse(Files.readString(file), true);
                String name = text(fixture.get("fixture")); Path copy = scratch.resolve(name);
                Files.copy(root.resolve(name), copy);
                try (var db = Database.openExclusive(copy, 0)) {
                    for (var test : fixture.get("runs").elements()) {
                        attempts++;
                        var level = IntegrityCheckOptions.Level.valueOf(text(test.get("level")).toUpperCase(Locale.ROOT));
                        boolean constraints = test.get("constraints") != null && test.get("constraints").booleanValue();
                        var options = new IntegrityCheckOptions(level, constraints, (int) number(test.get("max_findings")));
                        var report = db.integrityCheck("main", options);
                        try { verify(test.get("report"), report); }
                        catch (AssertionError bad) {
                            failed++;
                            System.err.println(name + " " + options + " " + bad.getMessage() + " " + report);
                        }
                    }
                } catch (RuntimeException failure) { failed++; System.err.println(name + " " + failure); failure.printStackTrace(); }

            }
        } finally {
            try (var files = Files.walk(scratch)) {
                for (Path file : files.sorted(Comparator.reverseOrder()).toList()) Files.deleteIfExists(file);
            }
        }
        if (attempts == 0 || failed != 0) throw new AssertionError(failed + " integrity failures over " + attempts + " runs");
        try (var db = Database.memory()) {
            db.execute("CREATE TABLE t(k i32 PRIMARY KEY)");
            db.execute("INSERT INTO t VALUES (1),(2)");
            same(true, db.integrityCheck("main").ok()); same(2L, db.integrityCheck("main").rows());
            var token = new Cancellation(); token.cancel();
            try { db.integrityCheck("main", new IntegrityCheckOptions(), token); throw new AssertionError("canceled check ran"); }
            catch (SqlException expected) { same("57014", expected.sqlState()); }
        }
        System.out.println("IntegrityCheckTest passed (" + attempts + " shared fixture runs)");
    }
}
