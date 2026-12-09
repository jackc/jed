package org.jed;

/**
 * A transaction's clock cell (entropy.md §1, transactions.md §7): created unresolved when the
 * transaction starts and resolved by its first clock read, whichever reader made it. Savepoints
 * neither capture nor restore it; a cursor keeps its statement's cell after the transaction ends.
 */
final class TransactionClock {
    private boolean resolved;
    private long instant;
    synchronized boolean resolved() { return resolved; }
    synchronized long instant() { return instant; }
    /** Resolves the cell to {@code now} unless an earlier read did; returns the resolved instant. */
    synchronized long resolve(long now) { if (!resolved) { resolved = true; instant = now; } return instant; }
}
