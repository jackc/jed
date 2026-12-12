package org.jed;

import java.nio.file.Path;
import java.util.List;
import org.jed.storage.*;

/** Primitive catalog entries and B+tree reads against shared canonical images. */
public final class CatalogCodecTest {
    public static void main(String[] args) throws Exception {
        Path fixtures = Path.of(args.length == 0 ? "spec/fileformat/fixtures" : args[0]);
        List<String> names = List.of("gist_expression_table", "hostfunc_generated_table", "hostfunc_generic_index_table", "function_table", "set_function_table", "window_function_table", "unparsable_definitions", "generated_virtual_table", "matview_table", "statistics_table", "statistics_terms_table", "statistics_decimal_table", "hostfunc_index_table", "hostfunc_check_table", "gist_exclude_table", "exclude_followon_table", "gist_range_table", "gist_scalar_table", "fk_table", "collation_table", "collation_pk_table", "collation_array_table", "timezone_index_table", "gin_array_table", "gin_float_table", "gin_uuid_table", "gin_text_table", "gin_interval_table", "gin_decimal_bytea_table", "gin_jsonb_table", "gin_multi_table", "index_table", "unique_table", "expr_index_table", "partial_index_table", "ordered_index_table", "identity_table", "sequence_table", "serial_table", "view_table", "view_options_table", "check_table", "default_table", "default_expr_table", "pk_table", "nopk_table", "one_table_empty", "bool_table", "bool_pk_table",
            "text_table", "text_pk_table", "bytea_table", "bytea_pk_table", "decimal_table", "decimal_pk_table", "decimal_fixed_table",
            "float32_table", "float32_pk_table", "float64_table", "float64_pk_table", "composite_pk_table", "varchar_table", "uuid_table", "date_table", "timestamp_table", "timestamptz_table", "interval_table", "interval_pk_table", "array_table", "array_pk_table",
            "composite_type_table", "composite_key_table", "array_composite_table", "composite_array_field_table", "nested_composite_table", "temporal_typmod_table", "json_table", "jsonb_table", "jsonpath_table", "compact_leaf_table", "range_table", "range_pk_table", "composite_range_field_table");
        for (String name : names) {
            try (var store = FileBlockStore.open(fixtures.resolve(name + ".jed"), false)) {
                var selected = PlaintextRecovery.recover(store);
                try (var pager = new Pager(store, selected.meta().pageSize(), 512, false)) {
                    var loaded = CatalogCodec.load(pager, selected.meta()); var snapshot = loaded.snapshot();
                    var roots = new java.util.HashMap<String, PagePointer>();
                    for (var table : snapshot.tables().values()) {
                        roots.put(table.name(), new PagePointer(table.rows().rootPage(), table.rows().rootTag()));
                        for (var index : table.indexes()) roots.put(index.name(), index.rootPointer());
                    }
                    var want = CatalogTree.entries(snapshot, roots, pager.layout().tagBytes());
                    check(want.size() == loaded.entries().size() && want.entrySet().stream().allMatch(entry -> java.util.Arrays.equals(entry.getValue(), loaded.entries().get(entry.getKey()))), name + " catalog bytes differ");
                    var edit = CatalogTree.edit(loaded.tree(), loaded.entries(), want, pager.layout());
                    check(!edit.changed() && !edit.tree().dirty(), name + " catalog edit is not empty");
                    for (var table : snapshot.tables().values()) {
                        long count = 0;
                        try (var cursor = table.rows().cursor()) {
                            PersistentTree.Entry entry;
                            while ((entry = cursor.next()) != null) { var row = Encoding.row(entry, table.types()); for (var value : row) { /* Materialize each requested field. */ } count++; }
                        }
                        check(count == table.rows().size(), name + " persisted row count differs");
                        for (Engine.Index index : table.indexes()) {
                            if (index.kind() == 1) checkGin(table, index);
                            if (index.kind() == 2) {
                                var leafKeys = new java.util.ArrayList<byte[]>();
                                index.gist().forEachLeaf(leafKeys::add);
                                var leaves = index.entries();
                                for (var leaf : leafKeys) leaves = leaves.put(leaf, new byte[0]);
                                var rebuilt = GistTree.build(index.keys(), leaves, null);
                                var plan = rebuilt.prepare(new PageAllocator(selected.meta().pageCount(), index.physicalPages().stream().mapToLong(Long::longValue).sorted().toArray()), selected.meta().txid(), pager.layout(), pager.codec());
                                check(plan.root().equals(index.rootPointer()), name + " canonical GiST root differs");
                                for (var write : plan.writes()) check(java.util.Arrays.equals(write.bytes(), pager.readRaw(write.page())), name + " GiST node bytes differ");
                            }
                            try (var cursor = index.entries().cursor()) { while (cursor.next() != null) { } }
                            for (long page : index.entries().physicalPages()) {
                                { var lease = pager.readBody(page);
                                    if (lease.header().type() != 2) continue;
                                    var payload = lease.buffer().slice(16, pager.layout().capacity());
                                    var codec = TableLeafCodec.index(); var rows = codec.decode(payload, (int) lease.header().count());
                                    byte[] encoded = codec.encode(rows), actual = new byte[encoded.length]; payload.get(actual);
                                    check(java.util.Arrays.equals(encoded, actual), name + " index leaf encoding differs");
                                }
                            }
                        }
                    }
                }
            }
        }
        invalidDefinitions();
        typeDirectory();
        System.out.println("CatalogCodecTest: passed " + names.size() + " shared catalogs and trees; dangling and cyclic type references and malformed type directories rejected");
    }
    /** v74 type directory: a composite field `x` naming a directory entry, valid and in each malformed form. */
    private static void typeDirectory() throws Exception {
        byte[] i32 = TypeDirectory.body(TypeDirectory.preloadedIdentity(TypeDirectory.preloaded("i32")), List.of());
        byte[] i64 = TypeDirectory.body(TypeDirectory.preloadedIdentity(TypeDirectory.preloaded("i64")), List.of());
        byte[] f64Version2 = TypeDirectory.body(new TypeDirectory.Identity("f64", "", 2, 6, 0, 0), List.of());
        java.util.function.Function<byte[], byte[]> field = reference -> {
            Encoding.Sink out = new Encoding.Sink(); out.u16(1); out.sized(SqlText.encode("x")); out.raw(reference); out.u8(0); return out.bytes();
        };
        byte[] valid = {26, 0, 0, -1, -1, -1, -1};
        record Case(String name, byte[] body, java.util.Map<String, byte[]> directory, String state) { }
        for (Case c : List.of(
                new Case("valid", field.apply(valid), java.util.Map.of("i32", i32), null),
                new Case("unused entry", field.apply(valid), java.util.Map.of("i32", i32, "i64", i64), "XX001"),
                new Case("index past the directory", field.apply(new byte[] {26, 0, 1, -1, -1, -1, -1}), java.util.Map.of("i32", i32), "XX001"),
                new Case("retired scalar code", field.apply(new byte[] {2}), java.util.Map.of(), "XX001"),
                new Case("typmod i32 does not pack", field.apply(new byte[] {26, 0, 0, 0, 0, 0, 4}), java.util.Map.of("i32", i32), "XX001"),
                new Case("typmod below -1", field.apply(new byte[] {26, 0, 0, -1, -1, -1, -2}), java.util.Map.of("i32", i32), "XX001"),
                new Case("trailing entry bytes", field.apply(valid), java.util.Map.of("i32", java.util.Arrays.copyOf(i32, i32.length + 1)), "XX001"),
                new Case("unknown class", field.apply(valid), java.util.Map.of("i32", new byte[] {0, 0, 0, 0, 0, 1, 11, 0}), "XX001"),
                new Case("preloaded float of another version", field.apply(valid), java.util.Map.of("f64", f64Version2), "XX002"))) {
            var entries = CatalogTree.newEntries(); entries.put(new byte[] {0}, new byte[0]);
            entries.put(CatalogTree.key(1, "a"), c.body());
            c.directory().forEach((name, body) -> entries.put(CatalogTree.key(TypeDirectory.GROUP, name), body));
            var written = new java.util.ArrayList<ManifestEncoder.Write>();
            var catalog = CatalogTree.build(entries, 256, PageCodec.PLAINTEXT).writeImage(new PageAllocator(2, new long[0]), 1, PageCodec.PLAINTEXT, (page, bytes) -> written.add(new ManifestEncoder.Write(page, bytes)));
            try (var store = new MemoryBlockStore(256)) {
                for (var write : written) store.writeAt(write.page() * 256, write.bytes());
                byte[] encoded = ManifestEncoder.encode(256, 1, catalog.root(), catalog.allocator().highWater(), 0, written.size(), List.of(), new long[0], List.of()).meta();
                try (var pager = new Pager(store, 256, 256, false)) {
                    try {
                        var snapshot = CatalogCodec.read(pager, PlaintextRecovery.parseMeta(encoded));
                        if ("XX002".equals(c.state())) {
                            // v83 admits unavailable preloaded classes and rejects access to their values.
                            SqlType fieldType = snapshot.types().get("a").fields().getFirst().type();
                            check(fieldType.kind() == SqlType.Kind.HOST, "expected an unavailable placeholder");
                            fieldType.hostType().requireAvailable();
                        }
                        check(c.state() == null, c.name() + ": accepted");
                        check(snapshot.types().get("a").fields().getFirst().type().equals(SqlType.I32), c.name() + ": field type");
                        check(java.util.Arrays.equals(CatalogTree.entries(snapshot, java.util.Map.of(), 0).get(CatalogTree.key(1, "a")), c.body()), c.name() + ": re-encoded body");
                    } catch (SqlException failure) { check(failure.sqlState().equals(c.state()), c.name() + ": " + failure.sqlState() + " " + failure.getMessage()); }
                }
            }
        }
    }
    private static void checkGin(Engine.Table table, Engine.Index index) throws Exception {
        var postings = new java.util.TreeMap<byte[], java.util.List<byte[]>>(java.util.Arrays::compareUnsigned);
        check(index.predicate() == null, "GIN fixture predicate needs explicit test evaluator");
        try (var cursor = table.rows().cursor()) {
            PersistentTree.Entry entry;
            while ((entry = cursor.next()) != null) {
                var row = Encoding.row(entry, table.types());
                for (byte[] term : GinIndex.postings(index, row)) postings.computeIfAbsent(term, ignored -> new java.util.ArrayList<>()).add(entry.key());
            }
        }
        long expectedCount = 0;
        for (var posting : postings.entrySet()) {
            try (var cursor = new org.jed.storage.GinPostingRuns.Cursor(index.entries(), posting.getKey())) {
                for (byte[] key : posting.getValue()) { check(java.util.Arrays.equals(cursor.next(), key), "GIN extracted term differs from canonical posting"); expectedCount++; }
                check(cursor.next() == null, "GIN posting has unexpected key");
            }
        }
        long actualCount = 0;
        try (var cursor = index.entries().cursor()) {
            PersistentTree.Entry entry;
            while ((entry = cursor.next()) != null) {
                var term = postings.floorEntry(entry.key()); check(term != null, "GIN run has unknown term");
                var keys = org.jed.storage.GinPostingRuns.decode(entry.key(), term.getKey()); actualCount += keys.size();
                check(java.util.Arrays.equals(org.jed.storage.GinPostingRuns.encode(term.getKey(), keys), entry.key()), "GIN run re-encoding differs");
            }
        }
        check(expectedCount == actualCount, "GIN posting count differs");
    }
    private static void invalidDefinitions() throws Exception {
        SqlType a = SqlType.composite("a", List.of()), b = SqlType.composite("b", List.of());
        for (var definitions : List.of(
                List.of(SqlType.composite("a", List.of(new SqlType.Field("value", b)))),
                List.of(SqlType.composite("a", List.of(new SqlType.Field("value", a)))),
                List.of(SqlType.composite("a", List.of(new SqlType.Field("values", SqlType.array(b)))), SqlType.composite("b", List.of(new SqlType.Field("parent", a)))))) {
            var entries = CatalogTree.newEntries(); entries.put(new byte[] {0}, new byte[0]);
            for (var definition : definitions) { byte[] entry = CatalogCodec.definition(definition); var in = new Encoding.Reader(entry); in.u8(); byte[] name = in.sized(); entries.put(CatalogTree.key(1, name, new byte[0]), in.raw(in.remaining())); }
            var written = new java.util.ArrayList<ManifestEncoder.Write>();
            var catalog = CatalogTree.build(entries, 256, PageCodec.PLAINTEXT).writeImage(new PageAllocator(2, new long[0]), 1, PageCodec.PLAINTEXT, (page, bytes) -> written.add(new ManifestEncoder.Write(page, bytes)));
            try (var store = new MemoryBlockStore(256)) {
                for (var write : written) store.writeAt(write.page() * 256, write.bytes());
                byte[] encoded = ManifestEncoder.encode(256, 1, catalog.root(), catalog.allocator().highWater(), 0, written.size(), List.of(), new long[0], List.of()).meta();
                try (var pager = new Pager(store, 256, 256, false)) {
                    try { CatalogCodec.read(pager, PlaintextRecovery.parseMeta(encoded)); throw new AssertionError("invalid type graph accepted"); }
                    catch (SqlException failure) { check(failure.sqlState().equals("XX001"), "type graph error classification"); }
                }
            }
        }
    }
    private static void check(boolean value, String message) { if (!value) throw new AssertionError(message); }
}
