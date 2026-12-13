package org.jed;

import java.io.IOException;
import java.nio.ByteBuffer;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import org.jed.storage.LeafCodec;
import org.jed.storage.PersistentTree;

/** Format-v53 PAX leaf payloads; internal row bytes use the canonical single-value codec. */
final class TableLeafCodec implements LeafCodec {
    private final List<SqlType> types;
    private final int[] keyOffsets;
    private final int[] keyColumns;
    private final int fixedKeyWidth;
    private final org.jed.storage.Pager pager;
    private final long highWater;

    @Override public long recordBytes(PersistentTree.Entry entry) {
        long bytes = entry.key().length;
        StoredRow row = StoredRow.of(entry, types);
        for (int c = 0; c < types.size(); c++) if (keyOffsets[c] < 0) {
            StoredRow.Cell cell = row.cells.get(c); bytes = Math.addExact(bytes, cell.weight());
            if (cell.external()) bytes = Math.addExact(bytes, cell.storedLength);
        }
        return bytes;
    }
    TableLeafCodec(List<SqlType> types, int[] primaryKey) { this(types, primaryKey, null, 0); }
    TableLeafCodec(List<SqlType> types, int[] primaryKey, org.jed.storage.Pager pager, long highWater) { this(types, primaryKey, pager, highWater, false); }
    /** This codec over re-resolved column types of the same storage shape. */
    TableLeafCodec retyped(List<SqlType> replacement) { return new TableLeafCodec(replacement, keyColumns, pager, highWater, false); }
    static TableLeafCodec index() { return new TableLeafCodec(List.of(), new int[0], null, 0, true); }
    /** v56 catalog tree: raw entry keys (never fixed-key, nothing elided) and one bytea body column. */
    static TableLeafCodec catalog(org.jed.storage.Pager pager, long highWater) { return new TableLeafCodec(List.of(SqlType.BYTEA), new int[0], pager, highWater, true); }
    private TableLeafCodec(List<SqlType> types, int[] primaryKey, org.jed.storage.Pager pager, long highWater, boolean index) {
        this.pager = pager; this.highWater = highWater; this.keyColumns = primaryKey.clone();
        this.types = List.copyOf(types);
        keyOffsets = new int[types.size()]; Arrays.fill(keyOffsets, -1);
        int keyWidth = primaryKey.length == 0 ? 8 : 0;
        boolean fixed = true, eliding = true;
        for (int ordinal : primaryKey) {
            SqlType type = types.get(ordinal);
            boolean derivable = HostTypes.bytesClass(type) || switch (HostTypes.layoutKind(type)) {
                case I16, I32, I64, BOOLEAN, UUID, DATE, TIMESTAMP, TIMESTAMPTZ, TIME -> true;
                default -> false;
            };
            if (eliding && derivable) keyOffsets[ordinal] = keyWidth;
            else eliding = false;
            int width = HostTypes.layoutKind(type) == SqlType.Kind.DECIMAL ? 0 : Encoding.fixedWidth(type);
            if (width == 0) fixed = false;
            keyWidth += width;
        }
        fixedKeyWidth = !index && fixed && keyWidth <= 65535 ? keyWidth : 0;
    }

    // Every candidate region size is monotone: adding records grows directories/bitmaps,
    // cannot shrink numeric spans or shared-key suffixes, and cannot remove dictionary
    // entries. Choosing the smallest eligible encoding preserves this property; adding
    // an ineligible record only removes a packed candidate. Elided regions stay zero.
    @Override public boolean monotoneSliceSizes() { return true; }
    @Override public long payloadSize(List<PersistentTree.Entry> records) { return layout(records, true).size(); }

    @Override public byte[] encode(List<PersistentTree.Entry> records) { return layout(records, false).bytes(); }

    @Override public LeafCodec.Prepared prepare(List<PersistentTree.Entry> entries, org.jed.storage.PageAllocator input, long txid, int pageSize) throws IOException {
        return prepare(entries, input, txid, pageSize, org.jed.storage.PageCodec.PLAINTEXT);
    }
    @Override public LeafCodec.Prepared prepare(List<PersistentTree.Entry> entries, org.jed.storage.PageAllocator input, long txid, int pageSize, org.jed.storage.PageCodec pageCodec) throws IOException {
        var allocator = input.copy();
        List<org.jed.storage.ManifestEncoder.Write> writes = new ArrayList<>();
        List<PersistentTree.Entry> encoded = new ArrayList<>(entries.size());
        for (var entry : entries) {
            StoredRow row = StoredRow.of(entry, types);
            List<StoredRow.Cell> cells = new ArrayList<>(row.cells);
            for (int c = 0; c < cells.size(); c++) {
                StoredRow.Cell cell = cells.get(c);
                if (cell.external() && cell.firstPage == 0) {
                    var chain = org.jed.storage.OverflowChain.prepare(pageSize, cell.stored, allocator, txid, pageCodec);
                    allocator = chain.allocator(); writes.addAll(chain.writes()); cells.set(c, cell.allocated(chain.firstPage(), chain.tag()));
                }
            }
            encoded.add(new PersistentTree.Entry(entry.key(), new StoredRow(cells)));
        }
        return new LeafCodec.Prepared(encode(encoded), allocator, writes);
    }

    @Override public LeafCodec.Prepared prepareImage(List<PersistentTree.Entry> entries, org.jed.storage.PageAllocator allocator, long txid, int pageSize, org.jed.storage.PageCodec codec) throws IOException {
        List<PersistentTree.Entry> copied = new ArrayList<>(entries.size());
        for (var entry : entries) {
            List<StoredRow.Cell> cells = new ArrayList<>();
            for (var cell : StoredRow.of(entry, types).cells) cells.add(cell.imageCopy());
            copied.add(new PersistentTree.Entry(entry.key(), new StoredRow(cells)));
        }
        return prepare(copied, allocator, txid, pageSize, codec);
    }

    @Override public List<PersistentTree.Entry> committedRecords(List<PersistentTree.Entry> entries) {
        // A row of a variable-width column may hold a value this commit stored in a fresh chain.
        if (mayReferencePages()) return null;
        List<PersistentTree.Entry> committed = new ArrayList<>(entries.size());
        for (var entry : entries) {
            StoredRow row = StoredRow.of(entry, types);
            // As the other cores do (Go storage.go demoteCleanLeaves): a root that may hold an external
            // value is re-read from the page just written (above), so each one, including a value this
            // commit wrote to a fresh chain, becomes the stored reference a later rewrite of the leaf
            // keeps (large-values.md §15.2). A fixed-width row is the same either way.
            committed.add(new PersistentTree.Entry(entry.key(), new StoredRow(row.cells)));
        }
        return committed;
    }
    @Override public boolean mayReferencePages() { return types.stream().anyMatch(type -> Encoding.fixedWidth(type) == 0); }
    @Override public java.util.Set<Long> referencedPages(List<PersistentTree.Entry> entries) throws IOException {
        java.util.Set<Long> pages = new java.util.HashSet<>();
        for (var entry : entries) for (var cell : StoredRow.of(entry, types).cells) {
            for (long id : cell.referencedPages()) if (!pages.add(id)) throw new org.jed.storage.CorruptStorageException("shared overflow chain inside leaf");
        }
        return pages;
    }
    private record Region(byte[] bytes, int size) {
        static Region measured(int size) { return new Region(null, size); }
        static Region encoded(byte[] bytes) { return new Region(bytes, bytes.length); }
    }
    byte[] canonicalPayload(List<PersistentTree.Entry> records) { return layout(records, false, false).bytes(); }
    private Region layout(List<PersistentTree.Entry> records, boolean sizing) {
        return layout(records, sizing, true);
    }
    private Region layout(List<PersistentTree.Entry> records, boolean sizing, boolean requireOrder) {
        int count = records.size();
        if (count == 0) throw new IllegalArgumentException("empty committed leaf");
        byte[][] keys = new byte[count][];
        List<StoredRow> rows = new ArrayList<>(count);
        for (int i = 0; i < count; i++) {
            keys[i] = records.get(i).key();
            if (keys[i].length == 0 || fixedKeyWidth != 0 && keys[i].length != fixedKeyWidth) throw new IllegalArgumentException("invalid key width");
            if (requireOrder && i > 0 && Arrays.compareUnsigned(keys[i - 1], keys[i]) >= 0) throw new IllegalArgumentException("unordered leaf");
            rows.add(StoredRow.of(records.get(i), types));
        }
        int prefix = 0;
        byte[] first = keys[0], last = keys[count - 1];
        while (prefix < Math.min(65535, Math.min(first.length, last.length)) && first[prefix] == last[prefix]) prefix++;
        if (!requireOrder) for (byte[] key : keys) {
            int length = 0;
            while (length < prefix && length < key.length && first[length] == key[length]) length++;
            prefix = length;
        }
        if (count < 2 || (long) count * prefix <= prefix + 2L) prefix = 0;
        int headSize = 1 + (fixedKeyWidth == 0 ? 2 * count : 2) + (prefix == 0 ? 0 : prefix + 2);
        for (byte[] key : keys) headSize += key.length - prefix;
        Encoding.Sink head = sizing ? null : new Encoding.Sink(false);
        if (!sizing) {
            head.u8((fixedKeyWidth == 0 ? 0 : 1) | (prefix == 0 ? 0 : 2));
            if (fixedKeyWidth != 0) head.u16(fixedKeyWidth);
            if (prefix != 0) { head.u16(prefix); head.raw(Arrays.copyOf(first, prefix)); }
            if (fixedKeyWidth == 0) {
                int offset = 0;
                for (byte[] key : keys) { offset += key.length - prefix; head.u16(offset); }
            }
            for (byte[] key : keys) head.raw(Arrays.copyOfRange(key, prefix, key.length));
        }
        List<Region> regions = new ArrayList<>(types.size());
        for (int c = 0; c < types.size(); c++) {
            SqlType type = types.get(c);
            if (keyOffsets[c] >= 0) {
                for (int i = 0; i < count; i++) {
                    SqlValue value = rows.get(i).cells.get(c).value();
                    if (value.isNull() || !Arrays.equals(Encoding.key(value), Arrays.copyOfRange(keys[i], keyOffsets[c], keyOffsets[c] + Encoding.fixedWidth(type)))) {
                        throw new IllegalArgumentException("elided value differs from key");
                    }
                }
                regions.add(sizing ? Region.measured(0) : Region.encoded(new byte[0])); continue;
            }
            byte[][] cells = new byte[count][];
            int width = Encoding.fixedWidth(type);
            for (int i = 0; i < count; i++) {
                StoredRow.Cell cell = rows.get(i).cells.get(c);
                if (width == 0) { cells[i] = cell.leafBytes(); continue; }
                SqlValue value = cell.value();
                if (value.isNull()) cells[i] = null;
                else if (width > 0) {
                    Encoding.Sink body = new Encoding.Sink();
                    if (HostTypes.layoutKind(type) == SqlType.Kind.DECIMAL) {
                        SqlType numeric = HostTypes.decimalType(type);
                        Decimal decimal = (type.isHost() ? value.codecValue() : value).asDecimal();
                        // An integrity check compares the stored slot before applying its typmod.
                        if (requireOrder) decimal = decimal.constrain(numeric.precision(), numeric.scale());
                        java.math.BigInteger unscaled = new java.math.BigInteger((decimal.negative() ? "-" : "") + decimal.coefficientDigits());
                        if (numeric.scale() < 0) unscaled = unscaled.divide(java.math.BigInteger.TEN.pow(-numeric.scale()));
                        body.raw(slot(unscaled, width));
                    } else Encoding.body(body, value);
                    cells[i] = body.bytes();
                } else if (shortText(type)) {
                    byte[] content = type.kind() == SqlType.Kind.BYTEA ? value.asBytes() : type.kind() == SqlType.Kind.HOST ? value.hostBody() : SqlText.encode(value.asText());
                    cells[i] = new byte[content.length + 1]; cells[i][0] = 5;
                    System.arraycopy(content, 0, cells[i], 1, content.length);
                } else cells[i] = Encoding.value(value);
            }
            regions.add(width > 0 ? boolClass(type) && count >= 2 ? bitRegion(cells, sizing) : fixedRegion(type, cells, width, sizing) : variableRegion(type, cells, sizing));
        }
        int offset = headSize + 2 * (types.size() + 1);
        for (Region region : regions) { if (!sizing) head.u16(offset); offset += region.size(); }
        if (sizing) return Region.measured(offset);
        head.u16(offset);
        for (Region region : regions) head.raw(region.bytes());
        if (head.size() > 65535) throw new SqlException("0A000", "leaf payload exceeds maximum page");
        return Region.encoded(head.bytes());
    }

    private static Region fixedRegion(SqlType type, byte[][] cells, int width, boolean sizing) {
        int count = cells.length;
        byte[] bitmap = sizing ? null : new byte[(count + 7) / 8];
        long smallest = 0, largest = 0; boolean any = false;
        for (int i = 0; i < count; i++) {
            if (cells[i] == null) { if (!sizing) bitmap[i / 8] |= (byte) (128 >>> (i % 8)); }
            else if (width <= 8) {
                long value = new Encoding.Reader(cells[i]).unsigned(width);
                if (!any || Long.compareUnsigned(value, smallest) < 0) smallest = value;
                if (!any || Long.compareUnsigned(value, largest) > 0) largest = value;
                any = true;
            }
        }
        boolean offsettable = offsettable(type, width);
        long delta = largest - smallest;
        int offsetWidth = delta == 0 ? 0 : Long.compareUnsigned(delta, 255) <= 0 ? 1 : Long.compareUnsigned(delta, 65535) <= 0 ? 2 : Long.compareUnsigned(delta, 0xffffffffL) <= 0 ? 4 : 8;
        boolean compressed = offsettable && offsetWidth < width && (long) count * (width - offsetWidth) > width + 1;
        long kind1Saving = compressed ? (long) count * (width - offsetWidth) - (width + 1) : 0;
        Exceptions exceptions = offsettable && any ? exceptions(cells, width, Math.min(offsetWidth, width)) : null;
        long kind6Saving = exceptions == null ? 0 : (long) count * (width - exceptions.offsetWidth) - (long) (exceptions.rows.length + 1) * (width + 2);
        if (kind6Saving > 0 && kind6Saving > kind1Saving) {
            int size = 1 + (count + 7) / 8 + count * width - (int) kind6Saving;
            if (sizing) return Region.measured(size);
            Encoding.Sink out = new Encoding.Sink(); out.u8(6); out.raw(bitmap);
            out.unsigned(exceptions.base, width); out.u8(exceptions.offsetWidth); out.u8(exceptions.rows.length);
            for (int row : exceptions.rows) out.u16(row);
            for (int row : exceptions.rows) out.raw(cells[row]);
            int next = 0;
            for (int i = 0; i < count; i++) {
                boolean excepted = next < exceptions.rows.length && exceptions.rows[next] == i;
                if (excepted) next++;
                out.unsigned(cells[i] == null || excepted ? 0 : new Encoding.Reader(cells[i]).unsigned(width) - exceptions.base, exceptions.offsetWidth);
            }
            return Region.encoded(out.bytes());
        }
        int size = 1 + (count + 7) / 8 + (compressed ? width + 1 + count * offsetWidth : count * width);
        if (sizing) return Region.measured(size);
        Encoding.Sink out = new Encoding.Sink(); out.u8(compressed ? 1 : 0); out.raw(bitmap);
        if (compressed) {
            out.unsigned(smallest, width); out.u8(offsetWidth);
            for (byte[] cell : cells) out.unsigned(cell == null ? 0 : new Encoding.Reader(cell).unsigned(width) - smallest, offsetWidth);
        } else for (byte[] cell : cells) out.raw(cell == null ? new byte[width] : cell);
        return Region.encoded(out.bytes());
    }

    /** A stored column of layout class bool (format.md *Leaf node*, kind 7). */
    private static boolean boolClass(SqlType type) { return HostTypes.layoutKind(type) == SqlType.Kind.BOOLEAN; }
    /** Base plus offsets (kinds 1 and 6): integer-like slots of 2, 4 or 8 bytes, never v61's 16-byte decimal slot. */
    private static boolean offsettable(SqlType type, int width) {
        if (HostTypes.bytesClass(type)) return width == 2 || width == 4 || width == 8;
        return width <= 8 && switch (HostTypes.layoutKind(type)) { case I16, I32, I64, DATE, TIMESTAMP, TIMESTAMPTZ, TIME, DECIMAL -> true; default -> false; };
    }
    /** A decimal slot: the unscaled integer's two's-complement body at {@code width} bytes, sign bit flipped. */
    private static byte[] slot(java.math.BigInteger unscaled, int width) {
        byte[] raw = unscaled.toByteArray(), out = new byte[width];
        if (raw.length > width) throw new IllegalArgumentException("decimal slot overflow");
        java.util.Arrays.fill(out, 0, width - raw.length, (byte) (unscaled.signum() < 0 ? 0xFF : 0));
        System.arraycopy(raw, 0, out, width - raw.length, raw.length);
        out[0] ^= (byte) 0x80;
        return out;
    }
    private static java.math.BigInteger unscaled(byte[] slot) {
        byte[] raw = slot.clone(); raw[0] ^= (byte) 0x80;
        return new java.math.BigInteger(raw);
    }
    /** An array element of an integer layout class takes the packed element region (kind 4; temporal since v68). */
    private static boolean integerClass(SqlType type) {
        return switch (HostTypes.layoutKind(type)) { case I16, I32, I64, DATE, TIMESTAMP, TIMESTAMPTZ, TIME -> true; default -> false; };
    }

    /**
     * v72 kind 7: the null bitmap, then one value bit per record (set = true), MSB-first. Its saving
     * N − ceil(N/8) depends on N alone, so every bool-class column of a leaf of two or more records takes it.
     */
    private static Region bitRegion(byte[][] cells, boolean sizing) {
        int count = cells.length, bytes = (count + 7) / 8;
        if (sizing) return Region.measured(1 + 2 * bytes);
        byte[] out = new byte[1 + 2 * bytes]; out[0] = 7;
        for (int i = 0; i < count; i++) {
            if (cells[i] == null) out[1 + i / 8] |= (byte) (128 >>> (i % 8));
            else if (cells[i][0] != 0) out[1 + bytes + i / 8] |= (byte) (128 >>> (i % 8));
        }
        return Region.encoded(out);
    }

    private record Exceptions(long base, int offsetWidth, int[] rows) { }
    private static final int MAX_EXCEPTIONS = 16;

    /** v54 kind 6: the admissible layout of least size, narrower width then lower base on a tie. */
    private static Exceptions exceptions(byte[][] cells, int width, int kind1Width) {
        int present = 0;
        for (byte[] cell : cells) if (cell != null) present++;
        long[] sorted = new long[present]; int at = 0;
        for (byte[] cell : cells) if (cell != null) sorted[at++] = new Encoding.Reader(cell).unsigned(width);
        // Unsigned sort: flip the sign bit, sort signed, flip back.
        for (int i = 0; i < present; i++) sorted[i] ^= Long.MIN_VALUE;
        Arrays.sort(sorted);
        for (int i = 0; i < present; i++) sorted[i] ^= Long.MIN_VALUE;
        long bestSize = Long.MAX_VALUE, bestBase = 0; int bestWidth = -1, bestCount = 0;
        for (int offsetWidth : new int[] {0, 1, 2, 4}) {
            if (offsetWidth >= kind1Width || offsetWidth >= width) continue;
            long span = offsetWidth == 0 ? 0 : offsetWidth == 4 ? 0xffffffffL : (1L << (8 * offsetWidth)) - 1;
            for (int first = 0; first < present && first <= MAX_EXCEPTIONS; first++) {
                if (first > 0 && sorted[first] == sorted[first - 1]) continue;
                long base = sorted[first], end = base + span;
                if (Long.compareUnsigned(end, base) < 0) end = -1L;
                int last = upperBound(sorted, end);
                int excepted = first + (present - last);
                if (excepted < 1 || excepted > MAX_EXCEPTIONS) continue;
                long size = (long) (excepted + 1) * (width + 2) + (long) cells.length * offsetWidth;
                if (size < bestSize) { bestSize = size; bestBase = base; bestWidth = offsetWidth; bestCount = excepted; }
            }
        }
        if (bestWidth < 0) return null;
        long end = bestBase + (bestWidth == 0 ? 0 : bestWidth == 4 ? 0xffffffffL : (1L << (8 * bestWidth)) - 1);
        if (Long.compareUnsigned(end, bestBase) < 0) end = -1L;
        int[] rows = new int[bestCount]; int k = 0;
        for (int i = 0; i < cells.length; i++) if (cells[i] != null) {
            long value = new Encoding.Reader(cells[i]).unsigned(width);
            if (Long.compareUnsigned(value, bestBase) < 0 || Long.compareUnsigned(value, end) > 0) rows[k++] = i;
        }
        if (k != bestCount) throw new IllegalStateException("kind 6 exception count");
        return new Exceptions(bestBase, bestWidth, rows);
    }
    private static int upperBound(long[] sorted, long value) {
        int low = 0, high = sorted.length;
        while (low < high) { int mid = (low + high) >>> 1; if (Long.compareUnsigned(sorted[mid], value) <= 0) low = mid + 1; else high = mid; }
        return low;
    }

    private static Region variableRegion(SqlType type, byte[][] cells, boolean sizing) {
        int plainSize = 1 + 2 * cells.length;
        for (byte[] cell : cells) if (cell != null) plainSize += cell.length;
        if (type.kind() == SqlType.Kind.ARRAY && integerClass(type.element())) {
            Region packed = packedArrays(type.element(), cells, sizing);
            if (packed != null && packed.size() < plainSize) return packed;
            return plainRegion(cells, plainSize, sizing);
        }
        if (!shortText(type)) return plainRegion(cells, plainSize, sizing);
        List<byte[]> dictionary = new ArrayList<>();
        byte[] codes = sizing ? null : new byte[cells.length];
        for (int i = 0; i < cells.length; i++) {
            byte[] cell = cells[i] == null ? new byte[0] : cells[i];
            int code = cell.length == 0 || cell[0] == 5 ? 0 : dictionary.size();
            while (code < dictionary.size() && !Arrays.equals(dictionary.get(code), cell)) code++;
            if (code == dictionary.size()) {
                if (code == 256) return plainRegion(cells, plainSize, sizing);
                dictionary.add(cell);
            }
            if (!sizing) codes[i] = (byte) code;
        }
        int packedSize = 3 + 2 * dictionary.size() + cells.length;
        for (byte[] cell : dictionary) packedSize += cell.length;
        if (packedSize >= plainSize) return plainRegion(cells, plainSize, sizing);
        if (sizing) return Region.measured(packedSize);
        Encoding.Sink packed = new Encoding.Sink(false); packed.u8(2); packed.u16(dictionary.size()); int offset = 0;
        for (byte[] cell : dictionary) { offset += cell.length; packed.u16(offset); }
        for (byte[] cell : dictionary) packed.raw(cell);
        packed.raw(codes);
        return Region.encoded(packed.bytes());
    }

    private static Region plainRegion(byte[][] cells, int size, boolean sizing) {
        if (sizing) return Region.measured(size);
        Encoding.Sink plain = new Encoding.Sink(false); plain.u8(0); int offset = 0;
        for (byte[] cell : cells) { if (cell != null) offset += cell.length; plain.u16(offset); }
        for (byte[] cell : cells) if (cell != null) plain.raw(cell);
        return Region.encoded(plain.bytes());
    }

    private static Region packedArrays(SqlType element, byte[][] cells, boolean sizing) {
        int width = Encoding.fixedWidth(element), total = 0;
        byte[] counts = new byte[cells.length]; long base = 0, largest = 0; boolean any = false;
        for (int i = 0; i < cells.length; i++) {
            byte[] cell = cells[i];
            if (cell == null || cell.length == 0) { counts[i] = (byte) 255; continue; }
            if (cell.length < 3 || cell[0] != 0 || cell[2] != 0) return null;
            if (cell[1] == 0) { if (cell.length != 3) return null; continue; }
            if (cell[1] != 1 || cell.length < 11) return null;
            Encoding.Reader in = new Encoding.Reader(Arrays.copyOfRange(cell, 3, cell.length));
            long count = in.unsigned(4), lower = in.unsigned(4);
            if (count < 1 || count > 254 || lower != 1 || in.remaining() != count * width) return null;
            counts[i] = (byte) count; total += (int) count;
            for (int j = 0; j < count; j++) {
                long value = in.unsigned(width);
                if (!any || Long.compareUnsigned(value, base) < 0) base = value;
                if (!any || Long.compareUnsigned(value, largest) > 0) largest = value;
                any = true;
            }
        }
        int bits = 64 - Long.numberOfLeadingZeros(largest - base);
        int packedSize = (int) (((long) total * bits + 7) / 8);
        if (sizing) return Region.measured(2 + cells.length + width + packedSize);
        byte[] packed = new byte[packedSize]; long bit = 0;
        for (int i = 0; i < cells.length; i++) {
            int count = counts[i] & 255; if (count == 0 || count == 255) continue;
            Encoding.Reader in = new Encoding.Reader(Arrays.copyOfRange(cells[i], 11, cells[i].length));
            for (int j = 0; j < count; j++) {
                long delta = in.unsigned(width) - base;
                for (int b = bits - 1; b >= 0; b--, bit++)
                    packed[(int) (bit / 8)] |= (byte) (((delta >>> b) & 1) << (7 - bit % 8));
            }
        }
        Encoding.Sink out = new Encoding.Sink(false); out.u8(4); out.raw(counts); out.unsigned(base, width); out.u8(bits); out.raw(packed);
        return Region.encoded(out.bytes());
    }

    @Override public List<PersistentTree.Entry> decode(ByteBuffer payload, int count) throws IOException {
        return decode(payload, count, true);
    }
    // Integrity checks report disorder separately so the rest of a readable leaf is checked.
    List<PersistentTree.Entry> decode(ByteBuffer payload, int count, boolean requireOrder) throws IOException {
        try {
            if (count <= 0 || count > payload.remaining()) throw Encoding.corrupt("invalid leaf count");
            byte[] bytes = new byte[payload.remaining()]; payload.duplicate().get(bytes);
            Encoding.Reader in = new Encoding.Reader(bytes);
            int flags = in.u8(); if ((flags & ~3) != 0) throw Encoding.corrupt("reserved leaf flags");
            int width = (flags & 1) != 0 ? in.u16() : 0;
            if (width != fixedKeyWidth) throw Encoding.corrupt("leaf key width disagrees with schema");
            if ((flags & 1) != 0 && width == 0) throw Encoding.corrupt("zero fixed key width");
            byte[] prefix = (flags & 2) != 0 ? in.raw(in.u16()) : new byte[0];
            if ((flags & 2) != 0 && prefix.length == 0 || width > 0 && prefix.length >= width) throw Encoding.corrupt("invalid key prefix");
            int[] ends = new int[count];
            for (int i = 0; i < count; i++) {
                long end = width > 0 ? (long) (i + 1) * (width - prefix.length) : in.u16();
                if (end > bytes.length || end <= (i == 0 ? 0 : ends[i - 1])) throw Encoding.corrupt("invalid key directory");
                ends[i] = (int) end;
            }
            byte[] blob = in.raw(ends[count - 1]);
            byte[][] keys = new byte[count][];
            for (int i = 0; i < count; i++) {
                int start = i == 0 ? 0 : ends[i - 1];
                keys[i] = Arrays.copyOf(prefix, prefix.length + ends[i] - start);
                System.arraycopy(blob, start, keys[i], prefix.length, ends[i] - start);
                if (requireOrder && i > 0 && Arrays.compareUnsigned(keys[i - 1], keys[i]) >= 0) throw Encoding.corrupt("unordered leaf keys");
            }
            int[] columns = new int[types.size() + 1];
            for (int c = 0; c < columns.length; c++) columns[c] = in.u16();
            if (columns[0] != in.position()) throw Encoding.corrupt("invalid first column offset");
            StoredRow.Cell[][] rows = new StoredRow.Cell[count][types.size()];
            for (int c = 0; c < types.size(); c++) {
                if (columns[c + 1] < columns[c] || columns[c + 1] > bytes.length) throw Encoding.corrupt("invalid column directory");
                byte[] region = Arrays.copyOfRange(bytes, columns[c], columns[c + 1]);
                if (keyOffsets[c] >= 0) {
                    if (region.length != 0) throw Encoding.corrupt("stored elided column");
                    for (int i = 0; i < count; i++) {
                        int end = keyOffsets[c] + Encoding.fixedWidth(types.get(c));
                        if (end > keys[i].length) throw Encoding.corrupt("truncated elided key");
                        rows[i][c] = StoredRow.Cell.plain(Encoding.readBody(new Encoding.Reader(Arrays.copyOfRange(keys[i], keyOffsets[c], end), !requireOrder), types.get(c)));
                    }
                } else decodeRegion(region, types.get(c), rows, c, !requireOrder);
            }
            for (int i = columns[types.size()]; i < bytes.length; i++) if (bytes[i] != 0) throw Encoding.corrupt("nonzero leaf tail");
            List<PersistentTree.Entry> entries = new ArrayList<>(count);
            for (int i = 0; i < count; i++) entries.add(new PersistentTree.Entry(keys[i], new StoredRow(Arrays.asList(rows[i]))));
            return entries;
        } catch (SqlException failure) {
            if (failure.sqlState().equals("0A000")) throw failure;
            throw new org.jed.storage.CorruptStorageException(failure.getMessage());
        }
    }

    private void decodeRegion(byte[] region, SqlType type, StoredRow.Cell[][] rows, int column, boolean inspect) {
        Encoding.Reader in = new Encoding.Reader(region);
        int kind = in.u8(), count = rows.length, width = Encoding.fixedWidth(type);
        if (kind == 7) {
            if (!boolClass(type)) throw Encoding.corrupt("bit region on a column that is not of class bool");
            int bytes = (count + 7) / 8;
            if (region.length != 1 + 2 * bytes) throw Encoding.corrupt("invalid bit region extent");
            byte[] nulls = in.raw(bytes), values = in.raw(bytes);
            for (int i = 0; i < bytes * 8; i++) {
                boolean set = (values[i / 8] & (128 >>> (i % 8))) != 0;
                if (i >= count) { if (set) throw Encoding.corrupt("a set value bit in the bit region's padding"); continue; }
                boolean isNull = (nulls[i / 8] & (128 >>> (i % 8))) != 0;
                if (isNull && set) throw Encoding.corrupt("a set value bit under a NULL");
                rows[i][column] = StoredRow.Cell.plain(isNull ? SqlValue.nullValue(type) : (type.kind() == SqlType.Kind.HOST ? SqlValue.ofHostBool(type, set) : SqlValue.ofBoolean(set)));
            }
            in.end(); return;
        }
        if (width != 0) {
            boolean offsettable = offsettable(type, width);
            if (kind != 0 && !((kind == 1 || kind == 6) && offsettable)) throw Encoding.corrupt("invalid fixed region kind");
            byte[] bitmap = in.raw((count + 7) / 8);
            long base = kind != 0 ? in.unsigned(width) : 0;
            int offsetWidth = kind != 0 ? in.u8() : width;
            if (kind != 0 && (offsetWidth != 0 && offsetWidth != 1 && offsetWidth != 2 && offsetWidth != 4 || offsetWidth >= width)) throw Encoding.corrupt("invalid base-offset width");
            int exceptionCount = kind == 6 ? in.u8() : 0;
            if (kind == 6 && (exceptionCount < 1 || exceptionCount > MAX_EXCEPTIONS)) throw Encoding.corrupt("invalid exception count");
            int[] exceptionRows = new int[exceptionCount];
            for (int k = 0; k < exceptionCount; k++) {
                exceptionRows[k] = in.u16();
                if (exceptionRows[k] >= count || k > 0 && exceptionRows[k] <= exceptionRows[k - 1]
                    || (bitmap[exceptionRows[k] / 8] & (128 >>> (exceptionRows[k] % 8))) != 0) throw Encoding.corrupt("invalid exception row");
            }
            byte[][] exceptionBodies = new byte[exceptionCount][];
            for (int k = 0; k < exceptionCount; k++) exceptionBodies[k] = in.raw(width);
            int nextException = 0;
            for (int i = 0; i < count; i++) {
                byte[] body;
                if (kind == 0) body = in.raw(width);
                else if (nextException < exceptionCount && exceptionRows[nextException] == i) {
                    if (in.unsigned(offsetWidth) != 0) throw Encoding.corrupt("nonzero exception offset");
                    body = exceptionBodies[nextException++];
                } else {
                    long offset = in.unsigned(offsetWidth), value = base + offset;
                    if (Long.compareUnsigned(value, base) < 0 || width < 8 && value >>> (width * 8) != 0) throw Encoding.corrupt("base-offset overflow");
                    Encoding.Sink sink = new Encoding.Sink(); sink.unsigned(value, width); body = sink.bytes();
                }
                if ((bitmap[i / 8] & (128 >>> (i % 8))) != 0) rows[i][column] = StoredRow.Cell.plain(SqlValue.nullValue(type));
                else if (HostTypes.layoutKind(type) == SqlType.Kind.DECIMAL) {
                    java.math.BigInteger coefficient = unscaled(body);
                    SqlValue decimal = SqlValue.ofDecimal(Decimal.parse(coefficient.toString() + "e" + (-HostTypes.decimalType(type).scale())));
                    rows[i][column] = StoredRow.Cell.plain(type.isHost() ? SqlValue.fromCodec(type, decimal) : decimal);
                } else if (type.kind() == SqlType.Kind.TIME || type.isHost() && type.hostType().codec() == SqlType.TIME) rows[i][column] = StoredRow.Cell.deferredFixed(type, body);
                else rows[i][column] = StoredRow.Cell.plain(Encoding.readBody(new Encoding.Reader(body, inspect), type));
            }
        } else if (kind == 4 && type.kind() == SqlType.Kind.ARRAY && integerClass(type.element())) {
            byte[] counts = in.raw(count); int elementWidth = Encoding.fixedWidth(type.element());
            long base = in.unsigned(elementWidth); int bits = in.u8();
            if (bits > elementWidth * 8) throw Encoding.corrupt("invalid packed array bit width");
            long total = 0;
            for (byte size : counts) if ((size & 255) != 255) total += size & 255;
            long bitCount = total * bits;
            if ((bitCount + 7) / 8 != in.remaining()) throw Encoding.corrupt("invalid packed array extent");
            byte[] packed = in.raw(in.remaining());
            if (bitCount % 8 != 0 && (packed[packed.length - 1] & ((1 << (8 - bitCount % 8)) - 1)) != 0) throw Encoding.corrupt("nonzero packed array padding");
            long bit = 0;
            for (int i = 0; i < count; i++) {
                int size = counts[i] & 255;
                if (size == 255) { rows[i][column] = StoredRow.Cell.plain(SqlValue.nullValue(type)); continue; }
                Encoding.Sink cell = new Encoding.Sink(); cell.u8(0); cell.u8(size == 0 ? 0 : 1); cell.u8(0);
                if (size != 0) { cell.unsigned(size, 4); cell.unsigned(1, 4); }
                for (int j = 0; j < size; j++) {
                    long delta = 0;
                    for (int b = 0; b < bits; b++, bit++) delta = (delta << 1) | ((packed[(int) (bit / 8)] >>> (7 - bit % 8)) & 1);
                    long value = base + delta;
                    if (Long.compareUnsigned(value, base) < 0 || elementWidth < 8 && value >>> (elementWidth * 8) != 0) throw Encoding.corrupt("packed array element overflow");
                    cell.unsigned(value, elementWidth);
                }
                rows[i][column] = StoredRow.Cell.encoded(type, cell.bytes(), pager, highWater);
            }
        } else {
            if (kind != 0 && !(kind == 2 && shortText(type))) throw Encoding.corrupt("invalid variable region kind");
            int size = kind == 2 ? in.u16() : count;
            if (kind == 2 && (size == 0 || size > 256)) throw Encoding.corrupt("invalid dictionary size");
            int[] ends = new int[size];
            for (int i = 0; i < size; i++) {
                ends[i] = in.u16();
                if (i > 0 && ends[i] < ends[i - 1]) throw Encoding.corrupt("invalid value directory");
            }
            byte[] blob = in.raw(ends[size - 1]);
            StoredRow.Cell[] values = new StoredRow.Cell[size];
            for (int i = 0; i < size; i++) {
                int start = i == 0 ? 0 : ends[i - 1], end = ends[i];
                values[i] = StoredRow.Cell.encoded(type, Arrays.copyOfRange(blob, start, end), pager, highWater);
            }
            boolean[] used = new boolean[size];
            for (int i = 0; i < count; i++) {
                int code = kind == 2 ? in.u8() : i;
                if (code >= size) throw Encoding.corrupt("dictionary code out of range");
                if (used[code] && (values[code].compressed() || values[code].external())) throw Encoding.corrupt("shared compressed/external dictionary entry");
                used[code] = true;
                rows[i][column] = values[code];
            }
        }
        in.end();
    }
    private static boolean shortText(SqlType type) { return HostTypes.layoutKind(type) == SqlType.Kind.BYTEA && type.kind() == SqlType.Kind.HOST || type.kind() == SqlType.Kind.TEXT || type.kind() == SqlType.Kind.BPCHAR || type.kind() == SqlType.Kind.BYTEA || type.kind() == SqlType.Kind.JSON || type.kind() == SqlType.Kind.JSONPATH; }
}
