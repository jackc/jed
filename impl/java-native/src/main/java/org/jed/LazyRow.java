package org.jed;

import java.util.AbstractList;
import java.util.ArrayList;
import java.util.List;

/**
 * A table rewrite's working row (ALTER TABLE; large-values.md §15.2): a mutable row whose copied
 * values stay references into the row as stored until something reads them, so a large value the
 * rewrite copies unchanged keeps its stored form and chain. {@link #origin} names the stored column a
 * slot still copies, or -1 for a value a step replaced.
 */
final class LazyRow extends AbstractList<SqlValue> {
    private final List<SqlValue> source;
    private final ArrayList<Object> slots;
    private LazyRow(List<SqlValue> source, ArrayList<Object> slots) { this.source = source; this.slots = slots; }
    /** A working row over the stored row {@code stored}, every slot still a reference. */
    static LazyRow over(List<SqlValue> stored) {
        ArrayList<Object> slots = new ArrayList<>(stored.size());
        for (int c = 0; c < stored.size(); c++) slots.add(c);
        return new LazyRow(stored, slots);
    }
    /** An independent copy that keeps every unread reference; any other list is copied by value. */
    static List<SqlValue> copy(List<SqlValue> row) {
        return row instanceof LazyRow lazy ? new LazyRow(lazy.source, new ArrayList<>(lazy.slots)) : new ArrayList<>(row);
    }
    /** The stored column slot {@code index} copies unchanged, or -1. */
    int origin(int index) { return slots.get(index) instanceof Integer column ? column : -1; }
    @Override public SqlValue get(int index) { Object slot = slots.get(index); return slot instanceof Integer column ? source.get(column) : (SqlValue) slot; }
    @Override public int size() { return slots.size(); }
    /** Replaces a slot; returns null rather than reading the value it replaces. */
    @Override public SqlValue set(int index, SqlValue value) { slots.set(index, java.util.Objects.requireNonNull(value)); return null; }
    @Override public void add(int index, SqlValue value) { slots.add(index, java.util.Objects.requireNonNull(value)); }
    /** Removes a slot; returns null rather than reading the value it removes. */
    @Override public SqlValue remove(int index) { slots.remove(index); return null; }
}
