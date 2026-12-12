package org.jed;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.Map;
import java.util.NavigableMap;
import java.util.TreeMap;
import org.jed.storage.PageCodec;
import org.jed.storage.PageLayout;
import org.jed.storage.PagePointer;
import org.jed.storage.Pager;
import org.jed.storage.PersistentTree;
import org.jed.storage.PlaintextRecovery;

/**
 * Format-v56 catalog tree (format.md *Catalog*, catalog-tree.md): one more copy-on-write B+tree of
 * the table-tree page formats whose records are the catalog's entries, keyed by group and name, with
 * one bytea body column. A commit puts only the entries whose body bytes changed.
 */
final class CatalogTree {
    private CatalogTree() { }

    static final int DATABASE = 0, TYPE = 1, SEQUENCE = 2, COLLATION = 3, TABLE = 4, STATE = 5, STATISTICS = 6, VIEW = 7, ENUM = 8, DOMAIN = 9, DIRECTORY = TypeDirectory.GROUP;
    static final java.util.Comparator<byte[]> ORDER = Arrays::compareUnsigned;
    private static final byte[] DATABASE_KEY = {0};

    static TreeMap<byte[], byte[]> newEntries() { return new TreeMap<>(ORDER); }
    static TableLeafCodec codec(Pager pager, long highWater) { return TableLeafCodec.catalog(pager, highWater); }

    /** `group u8 ‖ name_key [‖ suffix]`; name_key is text-terminated-escape (00 → 00 FF, then 00 01). */
    static byte[] key(int group, byte[] name, byte[] suffix) {
        Encoding.Sink out = new Encoding.Sink(false); out.u8(group);
        for (byte b : name) { out.u8(b & 255); if (b == 0) out.u8(255); }
        out.u8(0); out.u8(1); out.raw(suffix);
        return out.bytes();
    }
    static byte[] key(int group, String name) { return key(group, SqlText.encode(name), new byte[0]); }

    record Split(int group, byte[] name, byte[] suffix) { }
    static Split split(byte[] key) {
        if (key.length == 0) throw corrupt("empty catalog key");
        int group = key[0] & 255;
        if (group > RoutineCatalog.CAST) throw corrupt("unknown catalog entry group");
        if (group == DATABASE) {
            if (key.length != 1) throw corrupt("the catalog's database entry has a key longer than its group");
            return new Split(group, new byte[0], new byte[0]);
        }
        java.io.ByteArrayOutputStream name = new java.io.ByteArrayOutputStream();
        int at = 1;
        while (true) {
            if (at >= key.length) throw corrupt("unterminated catalog key");
            int b = key[at] & 255;
            if (b != 0) { name.write(b); at++; continue; }
            if (at + 1 >= key.length) throw corrupt("unterminated catalog key");
            int next = key[at + 1] & 255;
            if (next == 1) { at += 2; break; }
            if (next != 255) throw corrupt("malformed catalog key");
            name.write(0); at += 2;
        }
        byte[] suffix = Arrays.copyOfRange(key, at, key.length);
        if (suffix.length != (group == STATISTICS ? 5 : 0)) throw corrupt("a catalog key's suffix has the wrong length for its group");
        byte[] bytes = name.toByteArray();
        try { SqlText.decode(bytes); } catch (SqlException failure) { throw corrupt("a catalog entry's name is not valid UTF-8"); }
        return new Split(group, bytes, suffix);
    }

    /** The whole v56 catalog of a snapshot whose tree roots are known, in key order. */
    static TreeMap<byte[], byte[]> entries(Engine.Snapshot snapshot, Map<String, PagePointer> roots, int tagBytes) {
        TreeMap<byte[], byte[]> out = newEntries();
        out.put(DATABASE_KEY.clone(), new byte[0]);
        TypeDirectory.Writer directory = CatalogCodec.directory(snapshot);
        directory.entries(out);
        for (SqlType type : CatalogCodec.orderedTypes(snapshot)) named(out, TYPE, CatalogCodec.definition(type, directory), 1);
        for (Engine.Sequence sequence : CatalogCodec.orderedSequences(snapshot)) named(out, SEQUENCE, CatalogCodec.sequence(sequence), 1);
        for (Engine.CollationReference collation : CatalogCodec.orderedCollations(snapshot)) {
            byte[] entry = CatalogCodec.collation(collation); // 3, flags, name, rest
            Encoding.Reader in = new Encoding.Reader(entry); in.u8(); int flags = in.u8(); byte[] name = in.sized();
            byte[] rest = in.raw(in.remaining());
            byte[] body = new byte[rest.length + 1]; body[0] = (byte) flags; System.arraycopy(rest, 0, body, 1, rest.length);
            out.put(key(COLLATION, name, new byte[0]), body);
        }
        for (Engine.Table table : CatalogCodec.ordered(snapshot)) {
            out.put(key(TABLE, table.name()), CatalogCodec.tableDefinition(table, directory));
            out.put(key(STATE, table.name()), state(table, roots, tagBytes));
        }
        for (byte[] entry : CatalogCodec.statistics(snapshot)) {
            // 4, stats_kind, table name, column u16, [item u16], body
            Encoding.Reader in = new Encoding.Reader(entry); in.u8(); int kind = in.u8(); byte[] name = in.sized();
            int column = in.u16(), item = kind == 0 ? 0 : in.u16();
            byte[] suffix = {(byte) (column >>> 8), (byte) column, (byte) kind, (byte) (item >>> 8), (byte) item};
            out.put(key(STATISTICS, name, suffix), in.raw(in.remaining()));
        }
        for (Engine.View view : CatalogCodec.orderedViews(snapshot)) named(out, VIEW, CatalogCodec.view(view), 1);
        for (SqlType type : CatalogCodec.orderedTypes(snapshot, SqlType.Kind.ENUM)) out.put(key(ENUM, type.name()), CatalogCodec.enumDefinition(type));
        for (SqlType type : CatalogCodec.orderedTypes(snapshot, SqlType.Kind.DOMAIN)) out.put(key(DOMAIN, type.name()), CatalogCodec.domainDefinition(type.definition(), directory));
        for (var definition : snapshot.routines()) {
            Encoding.Sink body = new Encoding.Sink(false);
            definition.encode(body);
            out.put(key(definition.group(), definition.key()), body.bytes());
        }
        return out;
    }
    private static void named(TreeMap<byte[], byte[]> out, int group, byte[] entry, int skip) {
        Encoding.Reader in = new Encoding.Reader(entry); in.raw(skip); byte[] name = in.sized();
        out.put(key(group, name, new byte[0]), in.raw(in.remaining()));
    }

    /** Table state entry: root ‖ tag, row_count i64, then one root ‖ tag per index in definition order. */
    static byte[] state(Engine.Table table, Map<String, PagePointer> roots, int tagBytes) {
        Encoding.Sink out = new Encoding.Sink(false);
        PagePointer root = roots.get(table.name());
        pointer(out, root, tagBytes);
        out.unsigned(table.rows().size(), 8);
        for (Engine.Index index : CatalogCodec.orderedIndexes(table)) {
            PagePointer pointer = roots.get(index.name());
            pointer(out, pointer == null ? index.rootPointer() : pointer, tagBytes);
        }
        return out.bytes();
    }
    private static void pointer(Encoding.Sink out, PagePointer pointer, int tagBytes) {
        out.unsigned(pointer.page(), 4);
        byte[] tag = pointer.tag();
        if (tag.length == tagBytes) out.raw(tag);
        else if (tag.length == 0 || pointer.page() == 0) out.raw(new byte[tagBytes]);
        else throw new IllegalArgumentException("tree pointer tag width");
    }

    /** The committed catalog's edits toward a wanted catalog, applied in ascending key order. */
    record Edit(PersistentTree tree, boolean grew, boolean changed) { }
    static Edit edit(PersistentTree tree, NavigableMap<byte[], byte[]> have, NavigableMap<byte[], byte[]> want, PageLayout layout) throws IOException {
        List<byte[]> keys = new ArrayList<>(); List<byte[]> bodies = new ArrayList<>();
        boolean grew = false;
        var left = have.entrySet().iterator(); var right = want.entrySet().iterator();
        Map.Entry<byte[], byte[]> a = left.hasNext() ? left.next() : null, b = right.hasNext() ? right.next() : null;
        while (a != null || b != null) {
            int order = a == null ? 1 : b == null ? -1 : Arrays.compareUnsigned(a.getKey(), b.getKey());
            if (order < 0) { keys.add(a.getKey()); bodies.add(null); a = left.hasNext() ? left.next() : null; }
            else if (order > 0) { keys.add(b.getKey()); bodies.add(b.getValue()); grew = true; b = right.hasNext() ? right.next() : null; }
            else {
                if (!Arrays.equals(a.getValue(), b.getValue())) {
                    keys.add(b.getKey()); bodies.add(b.getValue());
                    grew |= b.getValue().length > a.getValue().length;
                }
                a = left.hasNext() ? left.next() : null; b = right.hasNext() ? right.next() : null;
            }
        }
        for (int i = 0; i < keys.size(); i++) tree = bodies.get(i) == null ? tree.remove(keys.get(i)) : put(tree, keys.get(i), bodies.get(i), layout);
        return new Edit(tree, grew, !keys.isEmpty());
    }
    static PersistentTree put(PersistentTree tree, byte[] key, byte[] body, PageLayout layout) throws IOException {
        return tree.put(StoredRow.plan(key, List.of(SqlValue.ofBytes(body)), null, null, layout, null, new int[0]));
    }
    /** catalog-tree.md §3.3: the must-write put of the database entry with its unchanged body. */
    static PersistentTree touchDatabase(PersistentTree tree, PageLayout layout) throws IOException {
        return put(tree, DATABASE_KEY, new byte[0], layout);
    }
    static PersistentTree empty(int pageSize, PageCodec codec) {
        return PersistentTree.empty(pageSize, codec(null, 0), codec);
    }

    /** A from-scratch catalog: every entry put in ascending key order into an empty tree. */
    static PersistentTree build(NavigableMap<byte[], byte[]> entries, int pageSize, PageCodec codec) throws IOException {
        PersistentTree tree = empty(pageSize, codec); PageLayout layout = new PageLayout(pageSize, codec.encrypted());
        for (var entry : entries.entrySet()) tree = put(tree, entry.getKey(), entry.getValue(), layout);
        return tree;
    }

    record Loaded(PersistentTree tree, TreeMap<byte[], byte[]> entries) { }
    static Loaded open(Pager pager, PlaintextRecovery.Meta meta) throws IOException {
        if (meta.root() == 0) throw corrupt("the catalog tree has no root");
        PersistentTree tree = PersistentTree.openIndex(pager, meta.root(), meta.pageCount(), meta.remaps(), codec(pager, meta.pageCount()), meta.rootTag());
        TreeMap<byte[], byte[]> entries = newEntries();
        try (var cursor = tree.cursor()) {
            PersistentTree.Entry entry;
            while ((entry = cursor.next()) != null) {
                SqlValue body = StoredRow.of(entry, List.of(SqlType.BYTEA)).values().get(0);
                if (body.isNull()) throw corrupt("NULL catalog entry body");
                entries.put(entry.key(), body.asBytes());
            }
        }
        return new Loaded(PersistentTree.open(pager, meta.root(), entries.size(), meta.pageCount(), meta.remaps(), codec(pager, meta.pageCount()), meta.rootTag()), entries);
    }
    /** Reopen a planned catalog tree on its published pages. */
    static PersistentTree published(Pager planned, PagePointer root, long count, long pageCount, List<PlaintextRecovery.Remap> remaps, Pager durable) throws IOException {
        return PersistentTree.open(planned, root.page(), count, pageCount, remaps, codec(durable, pageCount), root.tag()).publishedOn(durable);
    }

    private static SqlException corrupt(String message) { return Encoding.corrupt(message); }
}
