package org.jed;

import static org.jed.IntegrityFacts.*;

import java.io.IOException;
import java.nio.ByteBuffer;
import java.util.*;
import org.jed.storage.*;

/** Bounded walk of one live generation. See integrity-check.md §§3–5. */
final class IntegrityCheck {
    record Images(Pager pager, long high, PagePointer catalog, PlaintextRecovery.Selected selected,
                  long[] free, FileDatabase owner) {}
    private final String name;
    private final IntegrityCheckOptions options;
    private final Cancellation cancellation;
    private final Engine.Snapshot snapshot;
    private final Images image;
    private final Pager pager;
    private final PageLayout layout;
    private final List<IntegrityReport.Finding> findings = new ArrayList<>();
    private final List<IntegrityReport.Skip> skipped = new ArrayList<>();
    // Segmentation keeps the bitmap addressable through the full u32 page range.
    private static final class Pages {
        private final BitSet[] chunks = new BitSet[4096];
        boolean contains(long id) {
            var chunk = chunks[(int)(id >>> 20)];
            return chunk != null && chunk.get((int)(id & 0xfffff));
        }
        boolean add(long id) {
            if (contains(id)) return false;
            int part = (int)(id >>> 20);
            if (chunks[part] == null) chunks[part] = new BitSet();
            chunks[part].set((int)(id & 0xfffff)); return true;
        }
    }
    private final Pages live = new Pages();
    private final Set<String> unreadable = new HashSet<>(), badIndexes = new HashSet<>();
    private boolean incomplete;
    private long pages, rows, freePages;
    private QueryEnvironment environment;
    private CostMeter meter;
    private static final class Stop extends RuntimeException { private static final long serialVersionUID = 1L; }
    IntegrityCheck(String name, IntegrityCheckOptions options, Cancellation cancellation, Engine.Snapshot snapshot, Images image) {
        this.name = name; this.options = Objects.requireNonNull(options); this.cancellation = Objects.requireNonNull(cancellation);
        this.snapshot = snapshot; this.image = image; pager = image.pager; layout = pager.layout();
    }
    IntegrityReport run(Session session) throws IOException {
        poll(); boolean truncated = false;
        var previous = HostTypes.CURRENT.get(); var outer = SqlAggregates.CURRENT.get();
        meter = new CostMeter(session, cancellation);
        meter.routines = snapshot.routines(); meter.collations(snapshot.collations());
        HostTypes.CURRENT.set(meter.environment()); SqlAggregates.CURRENT.set(meter);
        try (var context = new QueryEnvironment(null, new SqlValue[0], meter)) {
            environment = context; environment.readRoot = snapshot; environment.namedTypes(snapshot.types());
            generation();
            var tables = CatalogCodec.ordered(snapshot);
            for (var table : tables) {
                var walk = new Walk(table, null);
                walk.start(new PagePointer(table.rows().rootPage(), table.rows().rootTag()));
                if (walk.failed) unreadable.add(table.name());
                else if (walk.count != table.rows().size()) finding(ROW_COUNT_MISMATCH, table.name(), null, null);
                for (var index : table.indexes().stream().sorted((a,b) -> SqlText.compare(a.name(), b.name())).toList()) {
                    int before = findings.size();
                    var scan = new Walk(table, index); scan.start(index.rootPointer());
                    if (before != findings.size()) badIndexes.add(index.name());
                    if (options.level() == IntegrityCheckOptions.Level.FULL) agreement(table, index, scan.count);
                }
            }
            if (options.constraints()) for (var table : tables) constraints(table);
            freeList();
        } catch (Stop stop) { truncated = true; }
        finally { HostTypes.CURRENT.set(previous); SqlAggregates.CURRENT.set(outer); }
        return new IntegrityReport(findings, truncated, skipped, pages + freePages, rows);
    }
    private void poll() { if (cancellation.isCancelled()) throw new SqlException("57014", "integrity check canceled"); }
    private void finding(String kind, String object, Long page, byte[] key) {
        if (options.maxFindings() != 0 && findings.size() >= options.maxFindings()) throw new Stop();
        findings.add(new IntegrityReport.Finding(kind, name, object, page, key, detail(kind)));
    }
    private void skip(String object, String reason) { skipped.add(new IntegrityReport.Skip(object, reason)); }
    private boolean range(long id) { return id >= layout.firstBody() && id < image.high; }
    private boolean reach(long id, String object, byte[] key) {
        poll();
        if (range(id) && live.add(id)) { pages++; return true; }
        finding(object == null ? CATALOG_PAGE_CORRUPT : range(id) ? PAGE_REACHED_TWICE : PAGE_OUT_OF_RANGE, object, id, key);
        return false;
    }
    private void generation() throws IOException {
        if (image.selected != null) {
            var meta = image.selected.meta(); int slot = image.selected.slot();
            try {
                var current = PlaintextRecovery.parseMeta(pager.readRaw(slot));
                if (current.txid() != meta.txid()) {
                    // A subsequent commit may already have reused this slot. Inspect the pinned generation.
                    current = meta;
                }
                manifest(current, slot);
            } catch (CorruptStorageException e) { finding(META_INVALID, null, (long)slot, null); }
            int mismatch = image.owner.keyBlockMismatch();
            if (mismatch != 0) finding(KEY_BLOCK_MISMATCH, null, (long)mismatch, null);
        }
        var roots = new HashMap<String, PagePointer>();
        for (var table : snapshot.tables().values()) roots.put(table.name(), new PagePointer(table.rows().rootPage(), table.rows().rootTag()));
        var walk = new Walk(null, null); walk.catalog = CatalogTree.entries(snapshot, roots, layout.tagBytes());
        walk.start(image.catalog);
        if (!walk.failed && !walk.catalog.isEmpty() && !walk.mismatch) finding(CATALOG_MISMATCH, null, image.catalog.page(), null);
        for (var sequence : CatalogCodec.orderedSequences(snapshot))
            if (sequence.last() < sequence.minimum() || sequence.last() > sequence.maximum())
                finding(SEQUENCE_OUT_OF_RANGE, sequence.name(), null, null);
    }
    private void manifest(PlaintextRecovery.Meta meta, int slot) throws IOException {
        long width = 65536;
        try {
            long floor = PlaintextRecovery.parseMeta(pager.readRaw(slot ^ 1)).txid();
            if (Long.compareUnsigned(floor, meta.txid()) < 0 && Long.compareUnsigned(meta.txid()-floor, width) < 0)
                width = meta.txid()-floor;
        } catch (CorruptStorageException ignored) { /* No floor. */ }
        byte[] bytes = meta.encoded(); long next = meta.manifestHead(), remaining = meta.manifestEntries();
        int count = (int)Math.min(remaining, layout.inlineManifestCapacity()), start = layout.inlineManifestStart();
        for (long ordinal = 0;; ordinal++) {
            for (int i = 0; i < count; i++) {
                poll(); long page = PageFormat.u32(bytes, start+i*8), crc = PageFormat.u32(bytes, start+i*8+4);
                if (!range(page)) { finding(MANIFEST_PAGE_MISMATCH, null, page, null); continue; }
                byte[] body = pager.readRaw(page); boolean valid;
                if (layout.encrypted()) {
                    var sum = new java.util.zip.CRC32(); sum.update(body); valid = sum.getValue() == crc;
                } else valid = PageFormat.u32(body, 12) == crc && PageFormat.bodyCrc(body) == crc
                        && ((meta.txid()-PageFormat.u16(body, 2)) & 65535) < width;
                if (!valid) finding(MANIFEST_PAGE_MISMATCH, null, page, null);
            }
            remaining -= count; if (remaining == 0) break;
            poll(); count = (int)Math.min(remaining, layout.overflowManifestCapacity()); start = 32;
            try {
                if (!range(next) || ordinal >= meta.manifestPages()) throw new CorruptStorageException("manifest chain");
                bytes = pager.readRaw(next); var h = PageFormat.parseBody(bytes);
                if (h.type() != 8 || h.count() != count || PageFormat.u64(bytes, 16) != meta.txid()
                        || PageFormat.u32(bytes, 24) != ordinal) throw new CorruptStorageException("manifest link");
                next = h.next();
            } catch (CorruptStorageException e) { finding(MANIFEST_PAGE_MISMATCH, null, next, null); break; }
        }
    }
    private final class Walk {
        final Engine.Table table;
        final Engine.Index index;
        final String object;
        final TableLeafCodec codec;
        NavigableMap<byte[], byte[]> catalog;
        RowCheck action;
        boolean failed, mismatch;
        int leafDepth = -1;
        long count;
        Walk(Engine.Table table, Engine.Index index) {
            this.table = table; this.index = index;
            object = table == null ? null : index == null ? table.name() : index.name();
            codec = table == null ? CatalogTree.codec(pager, image.high) : index == null
                    ? new TableLeafCodec(table.types(), table.primaryKey(), pager, image.high) : TableLeafCodec.index();
        }
        void start(PagePointer root) throws IOException { if (root.page() != 0) visit(root, 0, null, null, null); }
        void fail() { failed = true; incomplete = true; }
        void report(String kind, long page, byte[] key) {
            if (table == null) kind = CATALOG_PAGE_CORRUPT;
            finding(kind, object, page, key);
        }
        void leaf(int depth, long id) {
            if (leafDepth == -1) leafDepth = depth;
            else if (leafDepth != depth) report(TREE_DEPTH_UNEVEN, id, null);
        }
        void visit(PagePointer pointer, int depth, byte[] lower, byte[] upper, List<GistTree.Component> parent) throws IOException {
            long id = pointer.page();
            poll();
            if (action == null && !reach(id, object, null)) { fail(); return; }
            try {
                if (depth >= 256) throw new CorruptStorageException("tree depth");
                var page = table == null ? pager.inspectBody(id, pointer.tag()) : pager.readBody(id, pointer.tag());
                int kind = page.header().type();
                boolean gist = index != null && index.kind() == 2;
                if (gist ? kind != 5 && kind != 6 : kind != 2 && kind != 3) { report(PAGE_TYPE_WRONG, id, null); fail(); return; }
                if (gist) {
                    var node = index.gist().inspect(pager, pointer, image.high);
                    if (node.leaf()) leaf(depth, id);
                    if (parent != null && node.entries().stream().anyMatch(e -> !GistTree.couldContain(parent, e.bound())))
                        report(GIST_BOUNDS_VIOLATION, id, null);
                    if (node.leaf()) count += node.entries().size();
                    else for (var entry : node.entries()) visit(GistTree.childPointer(entry), depth+1, null, null, entry.bound());
                    return;
                }
                if (page.header().next() != 0 || page.header().count() > layout.capacity()) throw new CorruptStorageException("node header");
                int n = (int)page.header().count();
                ByteBuffer payload = page.buffer().slice(16, layout.capacity());
                if (kind == 2) {
                    var records = codec.decode(payload, n, false);
                    if (action != null) {
                        for (var record : records) {
                            poll();
                            var row = StoredRow.of(record, table.types());
                            var saved = meter.checkpoint();
                            try { action.apply(row.cells.stream().map(cell -> cell.value(true)).toList(), record.key()); }
                            finally { meter.restore(saved); }
                        }
                        return;
                    }
                    leaf(depth, id);
                    order(records.stream().map(PersistentTree.Entry::key).toList(), lower, upper, id);
                    if (table != null) {
                        byte[] encoded = codec.canonicalPayload(records);
                        if (encoded.length > payload.remaining() || !payload.slice(0, encoded.length).equals(ByteBuffer.wrap(encoded)))
                            report(LEAF_NOT_CANONICAL, id, null);
                    }
                    for (var record : records) record(record, id);
                } else interior(payload, n, id, depth, lower, upper);
            } catch (CorruptStorageException e) { report(PAGE_CORRUPT, id, null); fail(); }
            catch (SqlException e) {
                if (!e.sqlState().equals("XX001")) throw e;
                report(PAGE_CORRUPT, id, null); fail();
            }
        }
        void order(List<byte[]> keys, byte[] lower, byte[] upper, long id) {
            byte[] previous = null; boolean unordered = false, outside = false;
            for (byte[] key : keys) {
                unordered |= previous != null && Arrays.compareUnsigned(previous, key) >= 0;
                outside |= lower != null && Arrays.compareUnsigned(key, lower) < 0 || upper != null && Arrays.compareUnsigned(key, upper) >= 0;
                previous = key;
            }
            if (unordered) report(KEYS_UNORDERED, id, null);
            if (outside) report(SEPARATOR_VIOLATION, id, null);
        }
        void interior(ByteBuffer bytes, int n, long id, int depth, byte[] lower, byte[] upper) throws IOException {
            int width = layout.pointerBytes(), directory = (n+1)*width, blob = directory+n*4;
            if (blob > bytes.limit()) throw new CorruptStorageException("interior count");
            List<byte[]> keys = new ArrayList<>(); int end = 0;
            for (int i = 0; i < n; i++) {
                int next = bytes.getInt(directory + i*4);
                if (next < end || next > bytes.limit() - blob) throw new CorruptStorageException("separator extent");
                byte[] key = new byte[next-end]; bytes.get(blob+end, key); keys.add(key); end = next;
            }
            for (int i = blob+end; i < bytes.limit(); i++) if (bytes.get(i) != 0) throw new CorruptStorageException("interior padding");
            if (action == null) order(keys, lower, upper, id);
            for (int i = 0; i <= n; i++) {
                long target = Integer.toUnsignedLong(bytes.getInt(i*width));
                byte[] tag = new byte[layout.tagBytes()]; bytes.get(i*width+4, tag);
                if (image.selected != null) for (var remap : image.selected.meta().remaps())
                    if (remap.parent() == id && remap.slot() == i) { target = remap.page(); tag = remap.tag(); }
                visit(new PagePointer(target, tag), depth+1, i == 0 ? lower : keys.get(i-1), i == n ? upper : keys.get(i), null);
            }
        }
        void record(PersistentTree.Entry record, long page) throws IOException {
            poll();
            if (index != null) { count += index.kind() == 1 ? GinPostingRuns.count(record.key()) : 1; return; }
            if (table != null) { rows++; count++; }
            byte[] key = record.key();
            var row = StoredRow.of(record, table == null ? List.of(SqlType.BYTEA) : table.types());
            var values = new ArrayList<SqlValue>();
            for (int i = 0; i < row.cells.size(); i++) {
                var cell = row.cells.get(i);
                try {
                    if (cell.external()) try (var chain = OverflowChain.cursor(pager, cell.firstPage, cell.storedLength, image.high, cell.chainTag)) {
                        while (chain.nextPage() != 0) {
                            if (!reach(chain.nextPage(), object, table == null ? null : key)) { fail(); return; }
                            chain.next();
                        }
                    }
                    values.add(cell.value(true));
                } catch (CorruptStorageException e) { report(OVERFLOW_CHAIN_CORRUPT, page, key); fail(); return; }
                catch (SqlException e) {
                    if (e.sqlState().equals("58030") || e.sqlState().equals("08006")) throw e;
                    report(cell.external() ? OVERFLOW_CHAIN_CORRUPT : VALUE_UNDECODABLE, page, key); fail(); return;
                }
            }
            if (table == null) {
                byte[] expected = catalog.remove(key);
                if (!mismatch && (values.getFirst().isNull() || !Arrays.equals(expected, values.getFirst().asBytes()))) {
                    mismatch = true; finding(CATALOG_MISMATCH, null, page, null);
                }
            } else if (table.primaryKey().length > 0 && !Arrays.equals(key, Engine.key(table, values, 0, meter.environment())))
                report(ROW_KEY_NOT_PRIMARY_KEY, page, key);
        }
    }
    private void freeList() throws IOException {
        Pages free = new Pages();
        if (image.selected == null) {
            for (long id : image.free) freeEntry(id, free);
            return;
        }
        var meta = image.selected.meta();
        long id = meta.freeListHead(); byte[] tag = meta.freeTag();
        while (id != 0) {
            poll();
            try {
                if (!range(id) || !free.add(id)) throw new CorruptStorageException("free-list link");
                var page = pager.readBody(id, tag);
                if (page.header().type() != 7 || page.header().count() > layout.chainCapacity()/4) throw new CorruptStorageException("free-list shape");
                freePages++;
                if (live.contains(id)) finding(FREE_PAGE_LIVE, null, id, null);
                var bytes = page.buffer();
                for (int i = 0; i < page.header().count(); i++) freeEntry(Integer.toUnsignedLong(bytes.getInt(16+tag.length+i*4)), free);
                id = page.header().next(); bytes.get(16, tag);
            } catch (CorruptStorageException e) { finding(FREE_LIST_CORRUPT, null, id, null); break; }
        }
        if (!incomplete && pages != meta.livePages()) finding(LIVE_COUNT_MISMATCH, null, null, null);
    }
    private void freeEntry(long id, Pages free) {
        if (!range(id)) finding(FREE_PAGE_OUT_OF_RANGE, null, id, null);
        else if (!free.add(id)) finding(FREE_PAGE_DUPLICATE, null, id, null);
        else if (live.contains(id)) finding(FREE_PAGE_LIVE, null, id, null);
        else if (image.selected != null && image.selected.protectedPages().contains(id)) finding(FREE_PAGE_MANIFEST_DEPENDENCY, null, id, null);
    }
    @FunctionalInterface private interface RowCheck { void apply(List<SqlValue> row, byte[] key) throws IOException; }
    private void scan(Engine.Table table, RowCheck check) throws IOException {
        // A readable but unordered table must still contribute rows. Only this traversal can
        // decode such leaves without weakening the production cursor's order validation.
        var walk = new Walk(table, null); walk.action = check;
        walk.start(new PagePointer(table.rows().rootPage(), table.rows().rootTag()));
    }
    private String definition(Engine.Index index) {
        if (!StoredDefinitions.parsed(index)) return UNPARSABLE_DEFINITION;
        if (index.hostDependencies().stream().anyMatch(dep -> !HostDependencies.available(dep, meter.environment()))) return MISSING_HOST_TYPE;
        if (!HostDependencies.matches(index.hostDependencies(), meter)) return MISSING_HOST_FUNCTION;
        if (index.kind() == 2 && !GistIndex.current(index)) return MISSING_HOST_TYPE;
        for (var key : index.keys()) if (key.type().isHost() && key.type().hostType().unavailable != null) return MISSING_HOST_TYPE;
        if (!IndexDependencies.matches(index.timezoneDependencies(), meter.environment()) || !CollationCompatibility.index(index, meter))
            return MISSING_LOADED_DATA;
        return null;
    }
    private String unavailable(SqlException error) {
        return switch (error.sqlState()) {
            case "XX003" -> UNPARSABLE_DEFINITION;
            case "42883", "42704" -> MISSING_HOST_FUNCTION;
            case "XX002" -> MISSING_LOADED_DATA;
            default -> throw error;
        };
    }
    private static void propagate(SqlException error) {
        switch (error.sqlState()) {
            case "57014", "08006", "58030" -> throw error;
        }
    }
    private void agreement(Engine.Table table, Engine.Index index, long entries) throws IOException {
        String reason = definition(index);
        if (reason == null && unreadable.contains(table.name())) reason = TABLE_UNREADABLE;
        if (reason == null && badIndexes.contains(index.name())) reason = INDEX_UNREADABLE;
        if (reason != null) { skip(index.name(), reason); return; }
        Indexes.Evaluator eval;
        try { eval = index.kind() == 1 ? null : new Indexes.Evaluator(index, table, environment); }
        catch (SqlException e) { skip(index.name(), unavailable(e)); return; }
        long[] found = {0};
        scan(table, (row, key) -> {
            try {
                if (index.kind() == 1) {
                    for (byte[] term : GinIndex.postings(index, row)) {
                        if (GinPostingRuns.contains(index.entries(), term, key)) found[0]++;
                        else finding(INDEX_ENTRY_MISSING, index.name(), null, key);
                    }
                } else {
                    var derived = eval.key(row, key, meter);
                    if (derived == null) return;
                    if (index.kind() == 2 ? index.gist().containsEntry(derived.entry()) : index.entries().getEntry(derived.entry()) != null) found[0]++;
                    else finding(INDEX_ENTRY_MISSING, index.name(), null, key);
                }
            } catch (SqlException error) { propagate(error); finding(INDEX_ENTRY_ERROR, index.name(), null, key); }
        });
        if (entries != found[0]) finding(INDEX_ENTRY_COUNT_MISMATCH, index.name(), null, null);
    }
    @FunctionalInterface private interface Task { void run() throws IOException; }
    private record Constraint(String name, Task task) {}
    private void constraints(Engine.Table table) throws IOException {
        boolean missing = unreadable.contains(table.name());
        if (missing) skip(table.name(), TABLE_UNREADABLE); else columns(table);
        List<Constraint> checks = new ArrayList<>();
        for (var check : table.checks()) checks.add(new Constraint(check.name(), () -> check(table, check)));
        for (var index : table.indexes()) if (index.unique()) checks.add(new Constraint(index.name(), () -> unique(index)));
        for (var key : table.foreignKeys()) checks.add(new Constraint(key.name(), () -> foreign(table, key)));
        for (var exclusion : table.exclusions()) checks.add(new Constraint(exclusion.name(), () -> exclusion(table, exclusion)));
        checks.sort((a,b) -> SqlText.compare(a.name(), b.name()));
        for (var check : checks) {
            if (missing) skip(check.name, TABLE_UNREADABLE); else check.task.run();
        }
    }
    private void columns(Engine.Table table) throws IOException {
        var columns = table.columns();
        var domains = new DomainChecks.Plan[columns.size()];
        for (int i = 0; i < columns.size(); i++) {
            var column = columns.get(i);
            if (column.isVirtual()) continue;
            try { domains[i] = DomainChecks.plan(column.declaredType(), environment); }
            catch (SqlException e) { skip(table.name()+"."+column.name(), e.sqlState().equals("XX002") ? MISSING_HOST_FUNCTION : unavailable(e)); }
        }
        scan(table, (row, key) -> {
            for (int i = 0; i < columns.size(); i++) {
                var column = columns.get(i); if (column.isVirtual()) continue;
                var value = row.get(i);
                String failure = null;
                if (nullViolation(value, column.type(), column.notNull())) failure = NOT_NULL_VIOLATION;
                else if (typmod(value, column.type())) failure = TYPMOD_VIOLATION;
                else if (domains[i] != null) {
                    var saved = meter.checkpoint();
                    try { domains[i].apply(value, meter); }
                    catch (SqlException e) { propagate(e); failure = e.sqlState().equals("23502") || e.sqlState().equals("23514") ? DOMAIN_VIOLATION : DOMAIN_CHECK_ERROR; }
                    finally { meter.restore(saved); }
                }
                if (failure != null) finding(failure, table.name(), null, key);
            }
        });
    }
    private boolean nullViolation(SqlValue value, SqlType type, boolean required) {
        if (value.isNull()) return required;
        if (type.isComposite()) {
            for (int i = 0; i < type.fields().size(); i++) {
                var field = type.fields().get(i);
                if (nullViolation(value.asComposite().get(i), field.type(), field.notNull())) return true;
            }
        } else if (type.kind() == SqlType.Kind.ARRAY)
            for (var element : value.asArray().elements()) if (nullViolation(element, type.element(), false)) return true;
        return false;
    }
    private boolean typmod(SqlValue value, SqlType type) {
        if (value.isNull()) return false;
        if (type.isComposite()) {
            for (int i = 0; i < type.fields().size(); i++) if (typmod(value.asComposite().get(i), type.fields().get(i).type())) return true;
            return false;
        }
        if (type.kind() == SqlType.Kind.ARRAY) {
            for (var element : value.asArray().elements()) if (typmod(element, type.element())) return true;
            return false;
        }
        if (type.isHost() && type.hostType().unavailable != null) return false;
        try { return !Arrays.equals(Encoding.value(value), Encoding.value(SqlCasts.assign(value, type, meter))); }
        catch (SqlException e) { propagate(e); return true; }
    }
    private void check(Engine.Table table, Engine.Check check) throws IOException {
        if (!StoredDefinitions.parsed(check.expression())) { skip(check.name(), UNPARSABLE_DEFINITION); return; }
        if (!HostDependencies.matches(check.hostDependencies(), meter)) { skip(check.name(), MISSING_HOST_FUNCTION); return; }
        var frame = new ScalarPlan.Frame();
        ScalarPlan.Expression eval;
        try {
            var resolver = environment.resolver(table.bindings(null), frame).pinned(check.hostDependencies());
            eval = resolver.resolve(ConstantFolding.stored(check.expression(), environment), SqlType.BOOLEAN);
        } catch (SqlException e) { skip(check.name(), unavailable(e)); return; }
        scan(table, (row, key) -> {
            frame.values = row;
            try {
                var result = eval.run(meter);
                if (!result.isNull() && !result.asBoolean()) finding(CHECK_VIOLATION, check.name(), null, key);
            } catch (SqlException e) { propagate(e); finding(CHECK_ERROR, check.name(), null, key); }
        });
    }
    private void unique(Engine.Index index) throws IOException {
        if (index.keys().stream().anyMatch(k -> k.expression() != null)) {
            var reason = definition(index); if (reason != null) { skip(index.name(), reason); return; }
        }
        if (badIndexes.contains(index.name())) { skip(index.name(), INDEX_UNREADABLE); return; }
        try (var cursor = index.entries().cursor()) {
            byte[] previous = null;
            for (PersistentTree.Entry entry; (entry = cursor.next()) != null;) {
                poll(); var bytes = entry.key();
                byte[] suffix;
                try { suffix = IndexKeyReader.primaryKey(bytes, index.keys(), true); }
                catch (SqlException e) { propagate(e); previous = null; continue; }
                if (suffix == null) { previous = null; continue; }
                byte[] prefix = Arrays.copyOf(bytes, bytes.length-suffix.length);
                if (Arrays.equals(previous, prefix)) finding(UNIQUE_VIOLATION, index.name(), null, suffix);
                previous = prefix;
            }
        }
    }
    private void foreign(Engine.Table table, Engine.ForeignKey foreign) throws IOException {
        var parent = snapshot.tables().get(foreign.parent());
        for (int c : foreign.referenced()) if (!CollationCompatibility.matches(parent.columns().get(c).collation(), meter.collations(), meter.environment())) {
            skip(foreign.name(), MISSING_LOADED_DATA); return;
        }
        if (unreadable.contains(parent.name())) { skip(foreign.name(), TABLE_UNREADABLE); return; }
        var index = ForeignKeys.unique(parent, foreign.referenced());
        if (index != null && badIndexes.contains(index.name())) { skip(foreign.name(), INDEX_UNREADABLE); return; }
        scan(table, (row, key) -> {
            var tuple = foreign.local().stream().map(row::get).toList();
            long nulls = tuple.stream().filter(SqlValue::isNull).count();
            if (nulls > 0 && (!foreign.matchFull() || nulls == tuple.size())) return;
            if (nulls > 0 || !ForeignKeys.exists(parent, foreign.referenced(), tuple, meter)) finding(FOREIGN_KEY_VIOLATION, foreign.name(), null, key);
        });
    }
    private void exclusion(Engine.Table table, Engine.Exclusion exclusion) throws IOException {
        var index = table.indexes().stream().filter(i -> i.name().equals(exclusion.index())).findFirst().orElseThrow();
        String reason = definition(index);
        if (reason == null && badIndexes.contains(index.name())) reason = INDEX_UNREADABLE;
        if (reason != null) { skip(exclusion.name(), reason); return; }
        var eval = new Indexes.Evaluator(index, table, environment);
        scan(table, (row, key) -> {
            if (exclusion.columns().stream().anyMatch(i -> row.get(i).isNull())) return;
            Indexes.Key derived;
            try { derived = eval.key(row, key, meter); }
            catch (SqlException e) { propagate(e); return; }
            if (derived == null) return;
            boolean conflict;
            if (index.kind() == 2) conflict = index.gist().earlierConflict(derived.entry(), exclusion.operators());
            else {
                var prefix = Arrays.copyOf(derived.entry(), derived.entry().length-key.length);
                try (var cursor = index.entries().cursor(prefix, true, derived.entry(), false)) { conflict = cursor.next() != null; }
            }
            if (conflict) finding(EXCLUSION_VIOLATION, exclusion.name(), null, key);
        });
    }
}
