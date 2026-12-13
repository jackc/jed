package org.jed;

import java.util.List;
import java.util.Objects;

/**
 * A host type's GiST operator class (host-types.md §7): the operators it accelerates and the three
 * routines over bounds. The tree, penalty and split are jed's.
 */
public final class HostGistOpclass {
    /** An accelerated operator {@code (symbol, this type, right)}. */
    public record Operator(String symbol, String right) {
        public Operator { Objects.requireNonNull(symbol); Objects.requireNonNull(right); }
    }
    @FunctionalInterface public interface LeafKey { byte[] key(byte[] body); }
    @FunctionalInterface public interface Union { byte[] union(byte[] a, byte[] b); }
    @FunctionalInterface public interface Consistent { boolean consistent(byte[] bound, String symbol, SqlValue query); }

    /** The indexed argument is omitted from the values supplied to prepare. */
    @FunctionalInterface public interface Prepare {
        java.util.function.Predicate<byte[]> prepare(int position, List<SqlValue> values);
    }
    public record Predicate(String function, List<String> arguments, int position, Prepare prepare) {
        public Predicate {
            arguments = List.copyOf(arguments); Objects.requireNonNull(prepare);
            if (position < 0 || position >= arguments.size()) throw new SqlException("22023", "invalid GiST predicate position");
        }
    }
    @FunctionalInterface public interface Distance {
        java.util.function.ToDoubleFunction<byte[]> prepare(SqlValue value);
    }
    public record Ordering(String symbol, String right, Distance distance) {}
    private List<Predicate> predicates = List.of();
    private List<Ordering> ordering = List.of();
    public HostGistOpclass predicates(Predicate... entries) { predicates = List.of(entries); return this; }
    public HostGistOpclass orderings(Ordering... entries) { ordering = List.of(entries); return this; }
    public List<Predicate> predicates() { return predicates; }
    public List<Ordering> orderings() { return ordering; }
    private final String name;
    private final List<Operator> operators;
    private final LeafKey leafKey;
    private final Union union;
    private final Consistent consistent;
    private final boolean canonicalUnion;

    public HostGistOpclass(String name, List<Operator> operators, LeafKey leafKey, Union union, Consistent consistent) {
        this(name, operators, leafKey, union, consistent, false);
    }
    /** Canonical union permits pruning a remove when union(cover, leaf) changes the cover. */
    public HostGistOpclass(String name, List<Operator> operators, LeafKey leafKey, Union union, Consistent consistent, boolean canonicalUnion) {
        this.canonicalUnion = canonicalUnion;
        this.name = name; this.operators = operators == null ? List.of() : List.copyOf(operators);
        this.leafKey = leafKey; this.union = union; this.consistent = consistent;
    }
    public boolean canonicalUnion() { return canonicalUnion; }
    public String name() { return name; }
    public List<Operator> operators() { return operators; }
    LeafKey leafKey() { return leafKey; }
    Union union() { return union; }
    Consistent consistent() { return consistent; }
    byte[] leaf(byte[] body) { return leafKey == null ? body.clone() : leafKey.key(body.clone()); }
    boolean accelerates(String symbol, String right) {
        for (Operator o : operators) if (o.symbol().equals(symbol) && o.right().equals(right)) return true;
        return false;
    }
}
