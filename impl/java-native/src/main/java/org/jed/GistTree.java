package org.jed;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashSet;
import java.util.List;
import java.util.Set;
import java.util.function.Consumer;
import org.jed.storage.*;

/** Demand-paged GiST bounding tree, as specified by gist.md §4.1. */
final class GistTree {
    private static final int FANOUT = 4;
    /** One key column's bound: a range, a scalar [min, max] key blob, or a host opclass's bound bytes (host-types.md §7.1). */
    record Component(SqlRange range, byte[] minimum, byte[] maximum, byte[] host, HostGistOpclass opclass) {
        Component(SqlRange range, byte[] minimum, byte[] maximum) { this(range, minimum, maximum, null, null); }
    }
    /** The host GiST opclass a key type carries, or null for the built-in opclasses. */
    static HostGistOpclass opclass(SqlType type) { return type.kind() == SqlType.Kind.HOST && type.hostType().hasGist() ? type.hostType().gist : null; }
    static HostGistOpclass opclass(Engine.IndexKey key) {
        if (key.opclass() == null) return null;
        return key.type().hostType().gistClasses.get(key.opclass().name());
    }
    static final int MAX_HOST_BOUND = 1024;
    /** A key of a type with its own opclass bounds as host bytes, an unavailable one's too (it keeps its recorded tree, host-types.md §9). */
    static boolean hostBounds(SqlType type) {
        return opclass(type) != null || type.kind() == SqlType.Kind.HOST && type.hostType().unavailable != null && (type.hostType().unavailable.flags() & TypeDirectory.FLAG_OWN_GIST) != 0;
    }
    record Entry(List<Component> bound, byte[] key, Node child) {}
    private record Disk(Pager pager, PagePointer pointer, long pageCount) {}
    private static final class Node {
        final boolean leaf;
        final List<Entry> entries = new ArrayList<>();
        final Disk reference;
        Disk predecessor;
        Node(boolean leaf) { this.leaf = leaf; reference = null; }
        Node(Disk reference) { this.reference = reference; leaf = false; }
    }
    record Loaded(PersistentTree entries, GistTree tree) {}
    record Prepared(PageAllocator allocator, List<ManifestEncoder.Write> writes, PagePointer root, Set<Long> retired) {}
    private final List<Engine.IndexKey> keyDefs;
    private final Node root;
    private final PagePointer physicalRoot;
    private final Set<Long> retired;
    private final boolean dirty;
    private GistTree(List<Engine.IndexKey> keyDefs, Node root, PagePointer pointer, Set<Long> pages, boolean dirty) {
        this.keyDefs = List.copyOf(keyDefs); this.root = root; physicalRoot = pointer; retired = Set.copyOf(pages); this.dirty = dirty;
    }
    PagePointer pointer() { return physicalRoot; }
    boolean empty() { return root.reference == null && root.entries.isEmpty(); }
    Set<Long> physicalPages() {
        var pages = new HashSet<>(retired);
        walk(root, pages, 0, null);
        return pages;
    }
    void forEachLeaf(Consumer<byte[]> leaf) { walk(root, new HashSet<>(), 0, leaf); }
    private void walk(Node ref, Set<Long> pages, int depth, Consumer<byte[]> leaf) {
        Node node = load(ref, pages, depth);
        for (Entry entry : node.entries) {
            if (!node.leaf) walk(entry.child, pages, depth + 1, leaf);
            else if (leaf != null) {
                Encoding.Sink out = new Encoding.Sink(); out.raw(encode(keyDefs, entry.bound)); out.raw(entry.key);
                leaf.accept(out.bytes());
            }
        }
    }
    boolean dirty() { return dirty; }
    PersistentTree.StructuralFacts structuralFacts() {
        if (empty()) return new PersistentTree.StructuralFacts(0, 0, 0);
        record Pending(Node node, int depth) {}
        var pending = new java.util.ArrayDeque<Pending>(); pending.push(new Pending(root, 1));
        Set<Long> visited = new HashSet<>();
        long nodes = 0, leaves = 0; int height = 0;
        while (!pending.isEmpty()) {
            var item = pending.pop(); nodes++; height = Math.max(height, item.depth());
            Node node = load(item.node(), visited, item.depth() - 1);
            if (node.leaf) leaves++;
            else for (Entry entry : node.entries) pending.push(new Pending(entry.child(), item.depth() + 1));
        }
        return new PersistentTree.StructuralFacts(nodes, leaves, height);
    }
    static byte[] leafKey(List<Engine.IndexKey> keys, List<SqlValue> values, byte[] storageKey) {
        Encoding.Sink out = new Encoding.Sink();
        for (int i = 0; i < values.size(); i++) {
            SqlValue value = values.get(i);
            HostGistOpclass gist = opclass(keys.get(i));
            if (value.isNull()) return null;
            if (value.type().kind() == SqlType.Kind.RANGE) Encoding.body(out, value);
            else if (gist != null) {
                byte[] bound = gist.leaf(value.type().hostStorageClass().bytesLane() ? value.hostBody() : Encoding.key(value));
                if (bound.length > MAX_HOST_BOUND) throw new SqlException("54000", "index row size " + bound.length + " exceeds maximum " + MAX_HOST_BOUND + " for index");
                out.u16(bound.length); out.raw(bound);
            } else { byte[] key = Encoding.key(value); out.u16(key.length); out.raw(key); out.u16(key.length); out.raw(key); }
        }
        out.raw(storageKey); return out.bytes();
    }
    static GistTree build(List<Engine.IndexKey> keyDefs, PersistentTree store, GistTree previous) throws IOException {
        var entries = new ArrayList<Entry>();
        try (var cursor = store.cursor()) {
            PersistentTree.Entry entry;
            while ((entry = cursor.next()) != null) {
                Encoding.Reader in = new Encoding.Reader(entry.key()); List<Component> bound = decode(keyDefs, in);
                byte[] key = in.raw(in.remaining()); if (key.length == 0) throw corrupt("empty GiST storage key");
                entries.add(new Entry(bound, key, null));
            }
        }
        entries.sort(GistTree::compare);
        Node root = new Node(true);
        for (Entry entry : entries) {
            Node sibling = insert(keyDefs, root, entry);
            if (sibling != null) { Node next = new Node(false); next.entries.add(branch(root)); next.entries.add(branch(sibling)); next.entries.sort(GistTree::compare); root = next; }
        }
        return new GistTree(keyDefs, root, previous == null ? new PagePointer(0, new byte[store.layout().tagBytes()]) : previous.physicalRoot,
            previous == null ? Set.of() : previous.physicalPages(), true);
    }
    private static Node insert(List<Engine.IndexKey> keyDefs, Node node, Entry entry) {
        if (node.leaf) node.entries.add(entry);
        else {
            int best = choose(keyDefs, node, entry);
            Node child = node.entries.get(best).child, sibling = insert(keyDefs, child, entry);
            node.entries.set(best, branch(child)); if (sibling != null) node.entries.add(branch(sibling));
        }
        node.entries.sort(GistTree::compare);
        return split(node);
    }
    private static int choose(List<Engine.IndexKey> keyDefs, Node node, Entry entry) {
        int best = 0; byte[] bestBytes = null;
        for (int i = 0; i < node.entries.size(); i++) {
            byte[] merged = encode(keyDefs, union(node.entries.get(i).bound, entry.bound));
            if (bestBytes == null || Arrays.compareUnsigned(merged, bestBytes) < 0) { best = i; bestBytes = merged; }
        }
        return best;
    }
    private static Node split(Node node) {
        if (node.entries.size() <= FANOUT) return null;
        int middle = (node.entries.size() + 1) / 2; Node right = new Node(node.leaf);
        right.entries.addAll(node.entries.subList(middle, node.entries.size())); node.entries.subList(middle, node.entries.size()).clear(); return right;
    }
    /** Statement-local path copying. A failed visit never publishes the partially edited root. */
    GistTree edit(byte[] raw, boolean inserting, CostMeter meter, int capacity) {
        Encoding.Reader in = new Encoding.Reader(raw);
        Entry item = new Entry(decode(keyDefs, in), in.raw(in.remaining()), null);
        Node next;
        Set<Long> replaced = new HashSet<>(retired);
        try (Edit visits = new Edit(meter, capacity)) {
            next = visits.change(root, item, inserting, 0, replaced);
            if (next == null) throw corrupt("GiST leaf entry missing");
            Node sibling = split(next);
            if (sibling != null) {
                Node parent = new Node(false);
                parent.entries.add(branch(next)); parent.entries.add(branch(sibling));
                sortInterior(parent);
                next = parent;
            }
        }
        if (!inserting) {
            try (Edit visits = new Edit(meter, capacity)) {
                Node current = next;
                int depth = 0;
                while (!current.leaf && current.entries.size() == 1) {
                    if (current.predecessor != null) replaced.add(current.predecessor.pointer.page());
                    next = current.entries.getFirst().child;
                    current = visits.enter(next, ++depth);
                    if (meter != null) meter.memory().release(capacity);
                }
                if (current.entries.isEmpty()) next = new Node(true);
            }
        }
        return new GistTree(keyDefs, next, physicalRoot, replaced, true);
    }
    private static void sortInterior(Node node) {
        // Unlike a fresh build, incremental interior ties retain slot order.
        node.entries.sort((a, b) -> compareBounds(a.bound, b.bound));
    }
    private final class Edit implements AutoCloseable {
        final CostMeter meter;
        final int payload;
        long visited;
        final Set<Long> pages = new HashSet<>();
        Edit(CostMeter meter, int payload) { this.meter = meter; this.payload = payload; }
        Node enter(Node ref, int depth) {
            if (meter == null) return load(ref, pages, depth);
            meter.charge(Costs.PAGE_READ); meter.guard();
            meter.memory().reserve(payload);
            try {
                meter.memory().reserve(MemorySchedule.ENTRY + 4);
                visited += MemorySchedule.ENTRY + 4;
                Node node = load(ref, pages, depth);
                if (!node.leaf) { meter.charge(Costs.GIST_DESCENT); meter.guard(); }
                return node;
            } catch (RuntimeException failure) { meter.memory().release(payload); throw failure; }
        }
        @Override public void close() { if (meter != null) meter.memory().release(visited); }
        Node copy(Node node, Set<Long> replaced) {
            Node changed = new Node(node.leaf);
            changed.predecessor = node.predecessor;
            if (node.predecessor != null) replaced.add(node.predecessor.pointer.page());
            changed.entries.addAll(node.entries);
            return changed;
        }
        Node change(Node ref, Entry item, boolean inserting, int depth, Set<Long> replaced) {
            Node node = enter(ref, depth);
            try {
                if (node.leaf) {
                    int slot = java.util.Collections.binarySearch(node.entries, item, GistTree::compare);
                    if (slot < 0 && !inserting) return null;
                    if (slot >= 0 && inserting) throw corrupt("duplicate GiST leaf entry");
                    Node changed = copy(node, replaced);
                    if (inserting) changed.entries.add(-slot-1, item); else changed.entries.remove(slot);
                    return changed;
                }
                int first = inserting ? choose(keyDefs, node, item) : 0;
                for (int i = first; i < node.entries.size(); i++) {
                    Entry entry = node.entries.get(i);
                    if (!inserting && !couldContain(entry.bound, item.bound)) continue;
                    Node updated = change(entry.child, item, inserting, depth + 1, replaced);
                    if (updated == null) continue;
                    Node changed = copy(node, replaced);
                    Node sibling = split(updated);
                    if (updated.entries.isEmpty()) changed.entries.remove(i);
                    else changed.entries.set(i, branch(updated));
                    if (sibling != null) changed.entries.add(branch(sibling));
                    sortInterior(changed);
                    return changed;
                }
                return null;
            } finally { if (meter != null) meter.memory().release(payload); }
        }
    }
    record CheckedNode(boolean leaf, List<Entry> entries) {}
    CheckedNode inspect(Pager pager, PagePointer pointer, long high) throws IOException {
        var node = read(pager, pointer, high, keyDefs, new HashSet<>());
        return new CheckedNode(node.leaf, node.entries);
    }
    static PagePointer childPointer(Entry entry) { return entry.child.reference.pointer; }
    boolean containsEntry(byte[] key) {
        var in = new Encoding.Reader(key);
        var query = decode(keyDefs, in);
        return containsEntry(root, query, in.raw(in.remaining()), 0);
    }
    private boolean containsEntry(Node ref, List<Component> query, byte[] key, int depth) {
        Node node = load(ref, new HashSet<>(), depth);
        for (Entry entry : node.entries) {
            if (node.leaf) {
                if (Arrays.equals(entry.key, key) && Arrays.equals(encode(keyDefs, entry.bound), encode(keyDefs, query))) return true;
            } else if (couldContain(entry.bound, query) && containsEntry(entry.child, query, key, depth + 1)) return true;
        }
        return false;
    }
    static boolean couldContain(List<Component> cover, List<Component> leaf) {
        for (int i = 0; i < cover.size(); i++) {
            Component parent = cover.get(i), value = leaf.get(i);
            if (parent.range != null && !parent.range.contains(value.range)) return false;
            if (parent.minimum != null && (Arrays.compareUnsigned(parent.minimum, value.minimum) > 0 || Arrays.compareUnsigned(parent.maximum, value.maximum) < 0)) return false;
        }
        for (int i = 0; i < cover.size(); i++) {
            Component parent = cover.get(i);
            if (parent.host != null && parent.host.length != 0 && parent.opclass != null && parent.opclass.canonicalUnion()
                && !Arrays.equals(hostUnion(parent, leaf.get(i)), parent.host)) return false;
        }
        return true;
    }
    private static Entry branch(Node child) {
        List<Component> bound = child.entries.getFirst().bound; byte[] minimum = child.entries.getFirst().key;
        for (int i = 1; i < child.entries.size(); i++) { Entry entry = child.entries.get(i); bound = union(bound, entry.bound); if (Arrays.compareUnsigned(entry.key, minimum) < 0) minimum = entry.key; }
        return new Entry(bound, minimum, child);
    }
    private static int compare(Entry a, Entry b) { int c = compareBounds(a.bound, b.bound); return c != 0 ? c : Arrays.compareUnsigned(a.key, b.key); }
    private static int compareBounds(List<Component> a, List<Component> b) {
        for (int i = 0; i < a.size(); i++) {
            Component x = a.get(i), y = b.get(i); int c;
            if (x.range != null) c = x.range.compare(y.range);
            else if (x.host != null) c = Arrays.compareUnsigned(x.host, y.host);
            else { c = Arrays.compareUnsigned(x.minimum, y.minimum); if (c == 0) c = Arrays.compareUnsigned(x.maximum, y.maximum); }
            if (c != 0) return c;
        }
        return 0;
    }
    private static List<Component> union(List<Component> a, List<Component> b) {
        List<Component> result = new ArrayList<>(a.size());
        for (int i = 0; i < a.size(); i++) { Component x = a.get(i), y = b.get(i);
            result.add(x.range != null ? new Component(x.range.union(y.range, false), null, null)
                : x.host != null ? new Component(null, null, null, hostUnion(x, y), x.opclass)
                : new Component(null, Arrays.compareUnsigned(x.minimum, y.minimum) <= 0 ? x.minimum : y.minimum,
                    Arrays.compareUnsigned(x.maximum, y.maximum) >= 0 ? x.maximum : y.maximum)); }
        return List.copyOf(result);
    }
    private static byte[] hostUnion(Component x, Component y) {
        // An unavailable type's placeholder opclass has no routines: its union is empty, as in every core (host-types.md §9).
        if (x.opclass == null) return new byte[0];
        byte[] merged = x.opclass.union().union(x.host.clone(), y.host.clone());
        if (merged == null) throw new SqlException("22000", "GiST union returned no bound");
        return merged;
    }
    private static byte[] encode(List<Engine.IndexKey> keyDefs, List<Component> bound) {
        Encoding.Sink out = new Encoding.Sink();
        for (int i = 0; i < keyDefs.size(); i++) { Component c = bound.get(i);
            if (c.range != null) Encoding.body(out, SqlValue.ofRange(keyDefs.get(i).type(), c.range));
            else if (c.host != null) { out.u16(c.host.length); out.raw(c.host); }
            else { out.u16(c.minimum.length); out.raw(c.minimum); out.u16(c.maximum.length); out.raw(c.maximum); } }
        return out.bytes();
    }
    private static List<Component> decode(List<Engine.IndexKey> keyDefs, Encoding.Reader in) {
        List<Component> result = new ArrayList<>(keyDefs.size());
        for (var key : keyDefs) {
            SqlType type = key.type();
            if (type.kind() == SqlType.Kind.RANGE) result.add(new Component(Encoding.readBody(in, type).asRange(), null, null));
            else if (hostBounds(type)) result.add(new Component(null, null, null, in.raw(in.u16()), opclass(key)));
            else { byte[] min = in.raw(in.u16()), max = in.raw(in.u16());
                if (min.length == 0 || max.length != min.length || Arrays.compareUnsigned(min, max) > 0) throw corrupt("invalid scalar GiST bound");
                result.add(new Component(null, min, max)); }
        }
        return List.copyOf(result);
    }
    interface Nearest {
        double cutoff();
        void visit(byte[] key) throws IOException;
    }
    /** Open a page only when its lower bound reaches the front of the queue (gist.md §6.2). */
    void nearest(java.util.function.ToDoubleFunction<byte[]> distance, CostMeter meter, Nearest candidates) throws IOException {
        if (empty()) return;
        record Item(double distance, Node node, byte[] key, int depth, long serial) {
            long bytes() { return MemorySchedule.ENTRY + (key == null ? 0 : key.length); }
        }
        var frontier = new java.util.PriorityQueue<Item>((a, b) -> {
            int cmp = Double.compare(a.distance, b.distance);
            if (cmp != 0) return cmp;
            if (a.node != null) return b.node == null ? -1 : Long.compare(a.serial, b.serial);
            return b.node != null ? 1 : Arrays.compareUnsigned(a.key, b.key);
        });
        long serial = 0, bytes = 0;
        try (Edit visits = new Edit(meter, 0)) {
            meter.memory().reserve(MemorySchedule.ENTRY); bytes += MemorySchedule.ENTRY;
            frontier.add(new Item(Double.NEGATIVE_INFINITY, root, null, 0, serial++));
            while (!frontier.isEmpty() && Double.compare(frontier.peek().distance, candidates.cutoff()) <= 0) {
                meter.guard();
                var item = frontier.remove();
                bytes -= item.bytes(); meter.memory().release(item.bytes());
                if (item.node == null) { candidates.visit(item.key); continue; }
                var node = visits.enter(item.node, item.depth);
                for (var entry : node.entries) {
                    byte[] bound = entry.bound.getFirst().host;
                    double lower = Double.NEGATIVE_INFINITY;
                    if (node.leaf || bound.length != 0) {
                        meter.charge(Costs.OPERATOR_EVAL);
                        if (distance != null) {
                            double value = distance.applyAsDouble(bound.clone());
                            if (!Double.isNaN(value)) lower = value == 0 ? 0 : value;
                        }
                    }
                    var next = new Item(lower, entry.child, node.leaf ? entry.key : null, item.depth + 1, serial++);
                    meter.memory().reserve(next.bytes()); bytes += next.bytes(); frontier.add(next);
                }
                meter.guard();
            }
        } finally { meter.memory().release(bytes); }
    }
    /** Charges the complete conservative descent before yielding storage-ordered candidates. */
    void search(List<SqlValue> query, List<String> strategies, CostMeter meter, Consumer<byte[]> candidate) {
        search(query, strategies, java.util.Collections.nCopies(query.size(), null), meter, candidate);
    }
    void search(List<SqlValue> query, List<String> strategies, List<java.util.function.Predicate<byte[]>> tests,
                CostMeter meter, Consumer<byte[]> candidate) {
        if (empty()) return;
        try (Edit visits = new Edit(meter, 0)) {
            search(root, query, strategies, tests, visits, candidate, 0);
        }
    }
    private void search(Node ref, List<SqlValue> query, List<String> strategies, List<java.util.function.Predicate<byte[]>> tests, Edit visits, Consumer<byte[]> candidate, int depth) {
        Node node = visits.enter(ref, depth);
        for (Entry entry : node.entries) {
            boolean matches = true;
            for (int i = 0; i < query.size(); i++) { Component bound = entry.bound.get(i); SqlValue value = query.get(i); String strategy = strategies.get(i);
                if ("any".equals(strategy)) continue;
                if (value.isNull()) { matches = false; break; }
                if (bound.range != null) {
                    SqlRange range = value.asRange(); matches = node.leaf && strategy.equals("@>") ? bound.range.contains(range) : bound.range.overlaps(range);
                } else if (bound.host != null) matches = !node.leaf && bound.host.length == 0 || (tests.get(i) != null ? tests.get(i).test(bound.host.clone()) : consistent(bound, strategy, value));
                else { byte[] key = Encoding.key(value); matches = node.leaf ? Arrays.equals(bound.minimum, key) : Arrays.compareUnsigned(bound.minimum, key) <= 0 && Arrays.compareUnsigned(key, bound.maximum) <= 0; }
                if (!matches) break;
            }
            if (matches) { if (node.leaf) candidate.accept(entry.key); else search(entry.child, query, strategies, tests, visits, candidate, depth + 1); }
        }
    }
    private static boolean consistent(Component bound, String symbol, SqlValue query) {
        try { return bound.opclass.consistent().consistent(bound.host.clone(), symbol, query); }
        catch (SqlException failure) { throw failure; }
        catch (RuntimeException failure) { throw new SqlException("38000", "host GiST consistent failed: " + failure.getClass().getSimpleName() + ": " + failure.getMessage()); }
    }
    boolean conflicts(byte[] leafKey, List<String> strategies) { return conflicts(leafKey, strategies, true); }
    boolean conflicts(byte[] leafKey, List<String> strategies, boolean ignoreSelf) {
        Encoding.Reader in = new Encoding.Reader(leafKey); List<Component> query = decode(keyDefs, in); byte[] ignored = in.raw(in.remaining());
        return conflicts(root, query, strategies, ignoreSelf ? ignored : null, false, new HashSet<>(), 0);
    }
    boolean earlierConflict(byte[] leafKey, List<String> strategies) {
        var in = new Encoding.Reader(leafKey); var query = decode(keyDefs, in);
        return conflicts(root, query, strategies, in.raw(in.remaining()), true, new HashSet<>(), 0);
    }
    private boolean conflicts(Node ref, List<Component> query, List<String> strategies, byte[] ignored, boolean earlier, Set<Long> pages, int depth) {
        Node node = load(ref, pages, depth);
        for (Entry entry : node.entries) {
            boolean matches = true;
            for (int i = 0; i < query.size(); i++) { Component bound = entry.bound.get(i), value = query.get(i);
                if (bound.range != null) matches = bound.range.overlaps(value.range);
                else if (bound.host != null) matches = !node.leaf || Arrays.equals(bound.host, value.host);
                else matches = node.leaf ? Arrays.equals(bound.minimum, value.minimum) : Arrays.compareUnsigned(bound.minimum, value.minimum) <= 0 && Arrays.compareUnsigned(value.minimum, bound.maximum) <= 0;
                if (!matches) break;
            }
            if (matches && (node.leaf ? (earlier ? Arrays.compareUnsigned(entry.key, ignored) < 0 : !Arrays.equals(entry.key, ignored))
                    : conflicts(entry.child, query, strategies, ignored, earlier, pages, depth + 1))) return true;
        }
        return false;
    }
    Prepared prepare(PageAllocator input, long txid, PageLayout layout, PageCodec codec) throws IOException {
        if (!dirty) return new Prepared(input, List.of(), physicalRoot, Set.of());
        PageAllocator allocator = input.copy(); List<ManifestEncoder.Write> writes = new ArrayList<>();
        Set<Long> replaced = new HashSet<>(retired);
        PagePointer pointer = empty() ? new PagePointer(0, new byte[layout.tagBytes()]) : serialize(root, allocator, txid, layout, codec,
            (page, bytes) -> writes.add(new ManifestEncoder.Write(page, bytes)), replaced, null, 0);
        return new Prepared(allocator, List.copyOf(writes), pointer, replaced);
    }
    Prepared writeImage(PageAllocator input, long txid, PageLayout layout, PageCodec codec, PersistentTree.ImageSink sink) throws IOException {
        PageAllocator allocator = input.copy();
        PagePointer pointer = empty() ? new PagePointer(0, new byte[layout.tagBytes()]) : serialize(root, allocator, txid, layout, codec, sink, null, new HashSet<>(), 0);
        return new Prepared(allocator, List.of(), pointer, Set.of());
    }
    private PagePointer serialize(Node ref, PageAllocator allocator, long txid, PageLayout layout, PageCodec codec, PersistentTree.ImageSink sink,
                                  Set<Long> replaced, Set<Long> imagePages, int depth) throws IOException {
        if (replaced != null && ref.reference != null) return ref.reference.pointer;
        Node node = imagePages == null ? ref : load(ref, imagePages, depth);
        List<PagePointer> children = new ArrayList<>();
        if (!node.leaf) for (Entry entry : node.entries) children.add(serialize(entry.child, allocator, txid, layout, codec, sink, replaced, imagePages, depth + 1));
        Encoding.Sink out = new Encoding.Sink(); int at = 0;
        for (Entry entry : node.entries) { byte[] bound = encode(keyDefs, entry.bound); out.u16(bound.length); out.raw(bound);
            if (node.leaf) { out.u16(entry.key.length); out.raw(entry.key); }
            else { PagePointer pointer = children.get(at++); out.unsigned(pointer.page(), 4); out.raw(pointer.tag()); } }
        byte[] payload = out.bytes(); if (payload.length > layout.capacity()) throw corrupt("GiST node exceeds page capacity");
        // An edit followed by its inverse may restore the original page, including its child tags.
        if (replaced != null && node.predecessor != null) {
            Disk old = node.predecessor;
            var page = old.pager.readBody(old.pointer.page(), old.pointer.tag());
            if (page.header().type() == (node.leaf ? 5 : 6) && page.header().count() == node.entries.size()
                && page.buffer().slice(16, payload.length).equals(java.nio.ByteBuffer.wrap(payload))) {
                replaced.remove(old.pointer.page());
                return old.pointer;
            }
        }
        long page = allocator.allocate(); byte[] bytes = new byte[layout.pageSize()]; bytes[0] = (byte)(node.leaf ? 5 : 6);
        PageFormat.put16(bytes, 2, (int)(txid & 65535)); PageFormat.put32(bytes, 4, node.entries.size()); System.arraycopy(payload, 0, bytes, 16, payload.length);
        bytes = codec.sealBody(page, bytes); sink.write(page, bytes); return new PagePointer(page, codec.bodyTag(bytes));
    }
    static Loaded open(Pager pager, PagePointer root, long pageCount, List<Engine.IndexKey> keyDefs) throws IOException {
        Node node = root.page() == 0 ? new Node(true) : new Node(new Disk(pager, root, pageCount));
        // The staging tree records pending writes only. A committed index has no flat copy.
        PersistentTree store = PersistentTree.empty(pager.pageSize(), TableLeafCodec.index(), pager.codec());
        return new Loaded(store.committed(), new GistTree(keyDefs, node, root, Set.of(), false));
    }
    private Node load(Node ref, Set<Long> pages, int depth) {
        if (depth >= 64) throw corrupt("excessive GiST depth");
        if (ref.reference == null) return ref;
        Disk disk = ref.reference;
        try {
            Node node = read(disk.pager, disk.pointer, disk.pageCount, keyDefs, pages);
            node.predecessor = disk;
            return node;
        } catch (IOException failure) { throw Engine.storageError(failure); }
    }
    private static Node read(Pager pager, PagePointer pointer, long pageCount, List<Engine.IndexKey> keyDefs, Set<Long> pages) throws IOException {
        if (pointer.page() < pager.layout().firstBody() || pointer.page() >= pageCount || !pages.add(pointer.page())) throw corrupt("invalid GiST child graph");
        var page = pager.readBody(pointer.page(), pointer.tag()); int kind = page.header().type(); long count = page.header().count();
        if ((kind != 5 && kind != 6) || count < 1 || count > FANOUT || page.header().next() != 0) throw corrupt("invalid GiST node header");
        byte[] payload = new byte[pager.layout().capacity()]; page.buffer().slice(16, payload.length).get(payload); Encoding.Reader in = new Encoding.Reader(payload);
        Node node = new Node(kind == 5);
        List<Component> previous = null; byte[] previousKey = null;
        for (int i = 0; i < count; i++) { byte[] boundBytes = in.raw(in.u16()); Encoding.Reader bounds = new Encoding.Reader(boundBytes); List<Component> bound = decode(keyDefs, bounds);
            if (bounds.remaining() != 0 || previous != null && compareBounds(previous, bound) > 0) throw corrupt("invalid GiST node bound order");
            if (kind == 5) { byte[] key = in.raw(in.u16()); if (key.length == 0 || previous != null && compareBounds(previous, bound) == 0 && Arrays.compareUnsigned(previousKey, key) >= 0) throw corrupt("invalid GiST leaf order");
                node.entries.add(new Entry(bound, key, null));
                previousKey = key;
            } else { long child = in.unsigned(4); byte[] tag = in.raw(pager.layout().tagBytes());
                node.entries.add(new Entry(bound, new byte[0], new Node(new Disk(pager, new PagePointer(child, tag), pageCount)))); }
            previous = bound;
        }
        while (in.remaining() != 0) if (in.u8() != 0) throw corrupt("nonzero GiST node padding");
        return node;
    }
    private static SqlException corrupt(String message) { return new SqlException("XX001", message); }
}
