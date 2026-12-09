package org.jed;

import java.util.List;

/**
 * One database's share of a commit, as a commit hook receives it (change-notifications.md §2).
 * {@code tables} is the sorted table set, or null when the handle could not learn it; then
 * {@code schemaChanged} is true.
 */
public record CommitEvent(String database, long txid, List<String> tables, boolean schemaChanged) {
    public CommitEvent { if (tables != null) tables = List.copyOf(tables); }
    public boolean tablesKnown() { return tables != null; }
}
