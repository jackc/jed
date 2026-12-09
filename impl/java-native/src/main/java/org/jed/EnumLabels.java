package org.jed;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashMap;
import java.util.List;
import java.util.Map;

/**
 * An enum type's label table (enum.md §3): its labels in ascending sort-key order (= declaration
 * order), each with the immutable sort key that orders it. Immutable: ADD VALUE builds a new table
 * that shares the existing labels.
 */
final class EnumLabels {
    static final int MAX_LABEL_BYTES = 63, MAX_SORT_KEY = 255;

    /** One label: its text and its sort key. Equality and hashing are by sort key alone. */
    static final class Label implements Comparable<Label> {
        final String text; private final byte[] key;
        Label(String text, byte[] key) { this.text = text; this.key = key.clone(); }
        byte[] key() { return key.clone(); }
        int keyLength() { return key.length; }
        @Override public int compareTo(Label other) { return Arrays.compareUnsigned(key, other.key); }
        @Override public boolean equals(Object other) { return other instanceof Label label && Arrays.equals(key, label.key); }
        @Override public int hashCode() { return Arrays.hashCode(key); }
        @Override public String toString() { return text; }
    }

    final List<Label> labels;
    private final Map<String, Integer> byText = new HashMap<>();

    EnumLabels(List<Label> labels) {
        this.labels = List.copyOf(labels);
        for (int i = 0; i < this.labels.size(); i++) byText.put(this.labels.get(i).text, i);
    }

    /** CREATE TYPE … AS ENUM: k₀ = [0x80], kᵢ₊₁ = after(kᵢ). The caller has validated the labels. */
    static EnumLabels create(List<String> texts) {
        List<Label> out = new ArrayList<>(); byte[] previous = null;
        for (String text : texts) { byte[] key = between(previous, null); out.add(new Label(text, key)); previous = key; }
        return new EnumLabels(out);
    }

    int size() { return labels.size(); }
    Label get(int index) { return labels.get(index); }
    int position(String text) { Integer i = byText.get(text); return i == null ? -1 : i; }

    /** The index of the label whose sort key is {@code key}, or −1. */
    int indexOfKey(byte[] key) {
        int lo = 0, hi = labels.size();
        while (lo < hi) {
            int mid = (lo + hi) >>> 1, order = Arrays.compareUnsigned(labels.get(mid).key, key);
            if (order == 0) return mid;
            if (order < 0) lo = mid + 1; else hi = mid;
        }
        return -1;
    }
    Label byKey(byte[] key) { int i = indexOfKey(key); return i < 0 ? null : labels.get(i); }

    /** enum_in: an exact label, else 22P02. */
    Label parse(String typeName, String text) {
        Integer i = byText.get(text);
        if (i == null) throw new SqlException("22P02", "invalid input value for enum " + typeName + ": \"" + text + "\"");
        return labels.get(i);
    }

    /** A copy with {@code text} inserted at index {@code at}; 54000 when its key would exceed 255 bytes. */
    EnumLabels with(String typeName, String text, int at) {
        byte[] lo = at > 0 ? labels.get(at - 1).key : null, hi = at < labels.size() ? labels.get(at).key : null;
        byte[] key = between(lo, hi);
        if (key.length > MAX_SORT_KEY) throw new SqlException("54000", "enum \"" + typeName + "\" has no room for a new label here");
        List<Label> next = new ArrayList<>(labels); next.add(at, new Label(text, key));
        return new EnumLabels(next);
    }

    static void checkLabel(String label) {
        if (SqlText.encode(label).length > MAX_LABEL_BYTES) throw new SqlException("42602", "invalid enum label \"" + label + "\"");
    }

    /** A well-formed sort key: 1 to 255 bytes, each 01 … FF, the last not 01. */
    static boolean validKey(byte[] key) {
        if (key.length == 0 || key.length > MAX_SORT_KEY || key[key.length - 1] == 1) return false;
        for (byte b : key) if (b == 0) return false;
        return true;
    }

    /** key_between (enum.md §3, a compatibility pin). The result may exceed 255 bytes; the caller bounds it. */
    static byte[] between(byte[] lo, byte[] hi) {
        if (lo == null && hi == null) return new byte[] {(byte) 0x80};
        if (hi == null) return after(lo, 0);
        if (lo == null) return before(hi);
        return midpoint(lo, hi);
    }
    private static byte[] after(byte[] k, int from) {
        java.io.ByteArrayOutputStream out = new java.io.ByteArrayOutputStream();
        for (int i = from; ; i++) {
            int b = k[i] & 255;
            if (b < 0xFF) { out.write(b + 1); return out.toByteArray(); }
            out.write(0xFF);
            if (i + 1 >= k.length) { out.write(0x80); return out.toByteArray(); }
        }
    }
    private static byte[] before(byte[] k) {
        java.io.ByteArrayOutputStream out = new java.io.ByteArrayOutputStream();
        for (int i = 0; ; i++) {
            int b = k[i] & 255;
            if (b >= 3) { out.write(b - 1); return out.toByteArray(); }
            if (b == 2) { out.write(1); out.write(0x80); return out.toByteArray(); }
            out.write(1);
        }
    }
    private static byte[] midpoint(byte[] lo, byte[] hi) {
        int n = 0;
        while (pad(lo, n) == (hi[n] & 255)) n++;
        int a = pad(lo, n), b = hi[n] & 255;
        java.io.ByteArrayOutputStream out = new java.io.ByteArrayOutputStream();
        out.write(hi, 0, n);
        if (b - a >= 2) out.write((a + b) / 2);
        else if (hi.length > n + 1) out.write(b);
        else {
            out.write(a);
            if (n + 1 < lo.length) out.writeBytes(after(lo, n + 1)); else out.write(0x80);
        }
        return out.toByteArray();
    }
    private static int pad(byte[] lo, int i) { return i < lo.length ? lo[i] & 255 : 1; }
}
