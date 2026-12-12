package org.jed;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import org.jed.storage.PersistentTree;

/** Exclusion schema and final-state probes over their ordinary or GiST backing indexes. */
final class Exclusions {
    private Exclusions() {}
    static Engine.Table define(Engine.Table table, SqlParser.Constraint syntax, Engine.Snapshot snapshot, QueryEnvironment environment, Database database) {
        String method = syntax.method();
        if (!List.of("btree", "gist").contains(method)) throw new SqlException(method.equals("gin") ? "0A000" : "42704", "access method does not support exclusions: " + method);
        List<Integer> columns = new ArrayList<>(); List<String> operators = new ArrayList<>(); List<Engine.IndexKey> keys = new ArrayList<>();
        for (SqlParser.ExcludeElement element : syntax.excludeElements()) {
            var expression = DefaultExpression.unwrap(element.expression());
            if (!(expression instanceof SqlParser.Name ref)) throw new SqlException("0A000", "exclusion expressions are not supported");
            if (ref.parts().size() != 1) throw new SqlException("42601", "qualified exclusion column");
            int ordinal = table.column(ref.parts().getLast()); SqlType type = table.columns().get(ordinal).type(); String operator = element.operator();
            GistIndex.Binding opclass = null;
            if (method.equals("gist")) {
                if (columns.contains(ordinal)) throw new SqlException("42701", "duplicate GiST exclusion column");
                opclass = GistIndex.Binding.current(type, element.opclass());
                if (opclass != null) {
                    if (!operator.equals("=")) hostOperator(type, operator);
                    if (!type.hostType().gistClasses.get(opclass.name()).accelerates(operator, TypeDirectory.name(HostCasts.base(type))))
                        throw new SqlException("42809", "operator is not a member of the GiST operator class");
                } else {
                    if (element.opclass() != null && !(type.kind() == SqlType.Kind.RANGE && element.opclass().equals("range_ops"))) throw new SqlException("42704", "unknown GiST operator class");
                    if (!List.of("&&", "=").contains(operator)) throw new SqlException("0A000", "unsupported GiST exclusion strategy");
                    if (operator.equals("&&") && type.kind() != SqlType.Kind.RANGE || operator.equals("=") && type.kind() == SqlType.Kind.RANGE) throw new SqlException("42704", "exclusion operator has no operator class");
                }
                GistIndex.validateType(type);
            } else {
                if (element.opclass() != null) throw new SqlException("42704", "unknown B-tree operator class");
                if (!operator.equals("=")) throw new SqlException("42809", "B-tree exclusions require equality");
                if (!Indexes.keyable(type)) throw new SqlException("42704", "exclusion type has no operator class");
            }
            columns.add(ordinal); operators.add(operator); keys.add(new Engine.IndexKey(ordinal, null, type, false, false, table.columns().get(ordinal).collation(), opclass));
        }
        var predicate = (SqlParser.StoredExpression)syntax.expression();
        if (predicate != null) {
            var resolver = environment.resolver(table.bindings(null), new ScalarPlan.Frame()).persisted(); Indexes.validateExpression(predicate, resolver);
            if (resolver.resolve(predicate, SqlType.BOOLEAN).type() != SqlType.BOOLEAN) throw SqlException.typeMismatch("exclusion predicate requires boolean");
        }
        String name = syntax.name();
        if (name == null) name = Sequences.autoName(snapshot.put(table), table.name(), String.join("_", columns.stream().map(i -> table.columns().get(i).name()).toList()), "excl");
        else {
            if (ForeignKeys.nameTaken(table, name)) throw new SqlException("42710", "constraint already exists: " + name);
            String candidate = name;
            if (snapshot.tables().containsKey(name) || snapshot.views().containsKey(name) || snapshot.sequences().containsKey(name) || table.indexes().stream().anyMatch(index -> index.name().equals(candidate)) || snapshot.tables().values().stream().flatMap(other -> other.indexes().stream()).anyMatch(index -> index.name().equals(candidate))) throw new SqlException("42P07", "relation already exists: " + name);
        }
        if (syntax.name() != null && name.startsWith("jed_")) throw new SqlException("42939", "reserved index name");
        var index = new Engine.Index(name, keys, false, false, predicate, method.equals("gist") ? 2 : 0, PersistentTree.empty(database.pageSize(), TableLeafCodec.index(), database.pageCodec()));
        var exclusions = new ArrayList<>(table.exclusions()); exclusions.add(new Engine.Exclusion(name, name, columns, operators)); exclusions.sort((a,b) -> SqlText.compare(a.name(),b.name()));
        var constrained = table.withExclusions(exclusions);
        index = new Engine.Index(name, keys, false, false, predicate, index.kind(), index.entries(), IndexDependencies.forIndex(index, table, environment), null, HostDependencies.forIndex(index, constrained, environment));
        var indexes = new ArrayList<>(table.indexes()); indexes.add(index); indexes.sort((a,b) -> SqlText.compare(a.name(),b.name()));
        return constrained.withIndexes(indexes);
    }
    static HostFunction hostOperator(SqlType type, String symbol) {
        SqlType base = HostCasts.base(type);
        for (var operator : type.hostType().registry.operators) {
            if (!operator.symbol().equals(symbol) || !operator.left().equals(base) || !operator.right().equals(base)) continue;
            var function = operator.function();
            if (!symbol.equals(operator.commutator()) || function.result() != SqlType.BOOLEAN || !function.strict() || function.volatility() != HostFunction.Volatility.IMMUTABLE)
                throw new SqlException("42809", "invalid operator for exclusion");
            return function;
        }
        throw new SqlException("42883", "exclusion operator does not exist: " + symbol);
    }
    static void validateAlter(Engine.Table table, QueryEnvironment environment) throws IOException {
        for (Engine.Exclusion exclusion : table.exclusions()) {
            Engine.Index index = table.indexes().stream().filter(value -> value.name().equals(exclusion.index())).findFirst().orElseThrow();
            Indexes.Evaluator evaluator = new Indexes.Evaluator(index, table, environment);
            try (var left = table.rows().cursor()) {
                PersistentTree.Entry a;
                while ((a = left.next()) != null) {
                    List<SqlValue> rowA = Encoding.row(a, table.types());
                    if (!admitted(evaluator, rowA, a.key(), environment.meter())) continue;
                    try (var right = table.rows().cursor(a.key(), false, null, false)) {
                        PersistentTree.Entry b;
                        while ((b = right.next()) != null) {
                            List<SqlValue> rowB = Encoding.row(b, table.types());
                            if (!admitted(evaluator, rowB, b.key(), environment.meter())) continue;
                            environment.meter().charge(Costs.CONSTRAINT_CHECK); environment.meter().guard();
                            if (conflict(exclusion, rowA, rowB)) throw violation(exclusion);
                        }
                    }
                }
            }
        }
    }
    private static boolean admitted(Indexes.Evaluator evaluator, List<SqlValue> row, byte[] key, CostMeter meter) {
        // NULL values are admitted by the predicate but cannot make a strict WITH comparison true.
        if (evaluator.predicate == null) return true;
        evaluator.frame.values = row;
        return meter.unmetered(() -> { SqlValue result = evaluator.predicate.run(meter); return !result.isNull() && result.asBoolean(); });
    }
    static boolean conflict(Engine.Exclusion exclusion, List<SqlValue> left, List<SqlValue> right) {
        for (int i = 0; i < exclusion.columns().size(); i++) { int ordinal = exclusion.columns().get(i); SqlValue a = left.get(ordinal), b = right.get(ordinal);
            if (a.isNull() || b.isNull()) return false;
            if (a.type().kind() == SqlType.Kind.HOST && !exclusion.operators().get(i).equals("=")) {
                var function = hostOperator(a.type(), exclusion.operators().get(i));
                var result = HostFunctions.invoke(function, List.of(List.of(a), List.of(b)), 1);
                if (result.error() != null) throw result.error();
                SqlValue match = HostFunctions.checked(function, result.values().getFirst());
                if (match.isNull() || !match.asBoolean()) return false;
            } else if (exclusion.operators().get(i).equals("&&") ? !a.asRange().overlaps(b.asRange()) : ScalarPlan.compare(a, b, null) != 0) return false;
        }
        return true;
    }
    static Engine.Exclusion forIndex(Engine.Table table, String name) { return table.exclusions().stream().filter(exclusion -> exclusion.index().equals(name)).findFirst().orElse(null); }
    static void check(Engine.Table table, Engine.Index index, byte[] entry, byte[] storageKey) throws IOException {
        Engine.Exclusion exclusion = forIndex(table, index.name()); if (exclusion == null) return;
        if (index.kind() == 2) {
            if (index.keys().stream().anyMatch(key -> key.opclass() != null)) {
                var row = Encoding.row(table.rows().getEntry(storageKey), table.types());
                if (hostConflict(table, index, exclusion, row, storageKey)) throw violation(exclusion);
            } else if (index.gist().conflicts(entry, exclusion.operators())) throw violation(exclusion);
        } else {
            byte[] prefix = Arrays.copyOf(entry, entry.length - storageKey.length);
            // Every component uses the ordinary nullable key slot; NULL exempts the row.
            // Caller omits exempt keys before staging probes through participates().
            try (var cursor = index.entries().cursor(prefix, true, Indexes.after(prefix), false)) {
                PersistentTree.Entry candidate;
                while ((candidate = cursor.next()) != null) if (!Arrays.equals(candidate.key(), entry)) throw violation(exclusion);
            }
        }
    }
    static boolean hostConflict(Engine.Table table, Engine.Index index, Engine.Exclusion exclusion, List<SqlValue> row, byte[] ignore) {
        if (index.gist() == null) return false;
        List<SqlValue> query = exclusion.columns().stream().map(row::get).toList();
        boolean[] found = {false};
        index.gist().search(query, exclusion.operators(), null, key -> {
            if (found[0] || Arrays.equals(key, ignore)) return;
            try {
                var candidate = table.rows().getEntry(key);
                if (candidate == null) throw new SqlException("XX001", "GiST exclusion entry without row");
                found[0] = conflict(exclusion, row, Encoding.row(candidate, table.types()));
            } catch (IOException failure) { throw Engine.storageError(failure); }
        });
        return found[0];
    }
    static boolean hasConflict(Engine.Index index, byte[] entry, byte[] storageKey) throws IOException {
        if (index.kind() == 2) {
            GistTree tree = index.gist();
            if (tree == null) tree = GistTree.build(index.keys(), index.entries(), null);
            return tree.conflicts(entry, index.keys().stream().map(key -> key.type().kind() == SqlType.Kind.RANGE ? "&&" : "=").toList(), false);
        }
        byte[] prefix = Arrays.copyOf(entry, entry.length - storageKey.length);
        try (var cursor = index.entries().cursor(prefix, true, Indexes.after(prefix), false)) { return cursor.next() != null; }
    }
    static boolean participates(Engine.Exclusion exclusion, List<SqlValue> row) {
        for (int i = 0; i < exclusion.columns().size(); i++) { SqlValue value = row.get(exclusion.columns().get(i));
            if (value.isNull() || value.type().kind() == SqlType.Kind.RANGE && exclusion.operators().get(i).equals("&&") && value.asRange().isEmpty()) return false; }
        return true;
    }
    static SqlException violation(Engine.Exclusion exclusion) { return new SqlException("23P01", "conflicting key value violates exclusion constraint: " + exclusion.name()); }
}
