package org.jed;

import java.io.IOException;
import java.util.List;

/** GiST bounds (one component per key column), behind primary and ordered bounds and before GIN. */
final class GistAccess {
    /**
     * One query and strategy per key column. Strategy {@code any} leaves a column unconstrained (an empty
     * {@code @>} query in a multi-column bound, gist.md §5.2); a {@code null} query is an operand deferred
     * to first use at plan time.
     */
    record Bound(Engine.Index index, List<SqlValue> queries, List<String> strategies) {}
    private record Component(SqlValue query, String strategy) {}
    private GistAccess() {}
    static Bound find(Engine.Table table, List<String> names, String alias, SqlParser.Expr predicate, ScalarPlan.Resolver constants, CostMeter meter) {
        return find(table, names, alias, predicate, constants, meter, true);
    }
    /**
     * {@code evaluate} false is plan time: an operand holding an uncorrelated subquery is a constant the
     * statement runs on first use, so planning estimates it as an unknown value without running it.
     * A multi-column index is a candidate only when every key column has an accelerable conjunct, since
     * a row with a NULL key column has no leaf entry (gist.md §5.2).
     */
    static Bound find(Engine.Table table, List<String> names, String alias, SqlParser.Expr predicate, ScalarPlan.Resolver constants, CostMeter meter, boolean evaluate) {
        for (Engine.Index index : table.indexes().stream().filter(value -> StoredDefinitions.parsed(value) && value.kind() == 2).sorted((a, b) -> SqlText.compare(a.name(), b.name())).toList()) {
            if (!GistIndex.current(index) || !IndexDependencies.matches(index.timezoneDependencies(), meter.environment())
                || !HostDependencies.matches(index.hostDependencies(), meter)
                || !HostDependencies.inferred(index, table, constants.queryEnvironment())) continue;
            boolean multi = index.keys().size() > 1;
            java.util.ArrayList<SqlValue> queries = new java.util.ArrayList<>(); java.util.ArrayList<String> strategies = new java.util.ArrayList<>();
            for (Engine.IndexKey key : index.keys()) {
                Component component = component(table, key, names, alias, predicate, constants, meter, evaluate, multi);
                if (component == null) break;
                queries.add(component.query()); strategies.add(component.strategy());
            }
            if (queries.size() != index.keys().size()) continue;
            // A partial index holds only its qualifying rows: it serves only a WHERE implying its predicate (gist.md §5.1).
            if (!admits(table, index, names, alias, predicate, constants, meter)) continue;
            // A bound with no constrained column left falls back to the full scan.
            if (strategies.stream().allMatch("any"::equals)) continue;
            return new Bound(index, java.util.Collections.unmodifiableList(queries), List.copyOf(strategies));
        }
        return null;
    }
    /** The first AND-chain conjunct accelerating one key column, or null. */
    private static Component component(Engine.Table table, Engine.IndexKey key, List<String> names, String alias, SqlParser.Expr predicate, ScalarPlan.Resolver constants, CostMeter meter, boolean evaluate, boolean multi) {
        SqlParser.Expr expected = normalizedKey(table, key);
        boolean range = key.type().kind() == SqlType.Kind.RANGE;
        HostGistOpclass opclass = GistTree.opclass(key);
        for (SqlParser.Expr term : FilterRules.terms(predicate)) {
            if (!(term instanceof SqlParser.Binary binary)) continue;
            if (opclass != null && !binary.op().equals("=")) {
                // host-types.md §7.2: `col SYMBOL q`, resolved to one of the opclass's host operators, col uncast.
                boolean reverse = !IndexAccess.normalize(binary.left(), names, alias).equals(expected);
                if (reverse && !IndexAccess.normalize(binary.right(), names, alias).equals(expected)) continue;
                ScalarPlan.Expression resolved;
                try { resolved = constants.resolve(binary, null); }
                catch (SqlException failure) { if (List.of("42703", "42P01", "42883", "42804", "42725").contains(failure.sqlState())) continue; throw failure; }
                if (!(resolved.eval() instanceof HostFunctions.Call call) || call.function.arguments().size() != 2) continue;
                if (!call.function.strict() || call.function.volatility() != HostFunction.Volatility.IMMUTABLE) continue;
                int column = reverse ? 1 : 0;
                SqlType left = call.function.arguments().get(column), right = call.function.arguments().get(1 - column);
                if (left.kind() != SqlType.Kind.HOST || !left.hostType().equals(key.type().hostType()) || call.arguments.get(column).eval() instanceof HostCasts.CastEval) continue;
                String symbol = binary.op();
                if (reverse) {
                    symbol = null;
                    for (var op : HostCasts.registry(constants).operators)
                        if (op.symbol().equals(binary.op()) && op.function() == call.function) { symbol = op.commutator(); break; }
                }
                if (symbol == null || !opclass.accelerates(symbol, TypeDirectory.name(right))) continue;
                var syntax = reverse ? binary.left() : binary.right();
                ScalarPlan.Expression operand = call.arguments.get(1 - column);
                if (!operand.constant() && !(syntax instanceof SqlParser.Name)) continue;
                if (!evaluate && GinAccess.subquery(syntax)) return new Component(null, symbol);
                SqlValue query = meter.unmetered(() -> operand.run(meter));
                if (!query.isNull() && !HostCasts.base(query.type()).equals(HostCasts.base(right))) query = SqlCasts.cast(query, right, meter);
                return new Component(query, symbol);
            }
            if (opclass != null && !opclass.accelerates("=", TypeDirectory.name(key.type()))) continue;
            String strategy = binary.op(); SqlParser.Expr operand;
            if (IndexAccess.normalize(binary.left(), names, alias).equals(expected)) operand = binary.right();
            else if (IndexAccess.normalize(binary.right(), names, alias).equals(expected) && List.of("&&", "=", "<@").contains(strategy)) { operand = binary.left(); if (strategy.equals("<@")) strategy = "@>"; }
            else continue;
            if (range ? !List.of("&&", "@>").contains(strategy) : !strategy.equals("=")) continue;
            ScalarPlan.Expression expression;
            try { expression = constants.resolve(operand, key.type()); }
            catch (SqlException failure) { if (List.of("42703", "42P01").contains(failure.sqlState())) continue; throw failure; }
            if (!expression.constant() && !(operand instanceof SqlParser.Name)) continue;
            if (!evaluate && GinAccess.subquery(operand)) return new Component(null, strategy);
            SqlValue query = meter.unmetered(() -> expression.run(meter));
            if (range && !query.isNull() && query.type().kind() != SqlType.Kind.RANGE) continue;
            if (range && !query.isNull() && query.asRange().isEmpty() && strategy.equals("@>")) { if (multi) return new Component(query, "any"); continue; }
            if (!query.isNull() && !query.type().equals(key.type())) { try { query = SqlCasts.cast(query, key.type()); } catch (SqlException failure) { if (failure.sqlState().equals("22003")) continue; throw failure; } }
            return new Component(query, strategy);
        }
        return null;
    }
    /** Whether {@code filter} implies a partial index's predicate under the indexes.md §9.1 prover (always for a full index). */
    static boolean admits(Engine.Table table, Engine.Index index, List<String> names, String alias, SqlParser.Expr filter, ScalarPlan.Resolver constants, CostMeter meter) {
        if (index.predicate() == null) return true;
        return PredicateImplication.normalized(IndexAccess.normalize(filter, names, alias),
            IndexAccess.normalize(index.predicate(), table.columns().stream().map(Engine.Column::name).toList(), table.name()), constants, meter);
    }
    static SqlParser.Expr normalizedKey(Engine.Table table, Engine.IndexKey key) {
        return key.column() >= 0 ? new SqlParser.ColumnSlot(key.column())
            : IndexAccess.normalize(key.expression(), table.columns().stream().map(Engine.Column::name).toList(), table.name());
    }
    static GinAccess.Candidates gather(Bound bound, CostMeter meter) throws IOException {
        GinAccess.Candidates candidates = new GinAccess.Candidates(meter);
        try {
            // A NULL query, or an empty && query, in any component gathers nothing.
            for (int i = 0; i < bound.queries().size(); i++) { SqlValue query = bound.queries().get(i);
                if (bound.strategies().get(i).equals("any")) continue;
                if (query.isNull() || query.type().kind() == SqlType.Kind.RANGE && query.asRange().isEmpty()) return candidates; }
            Engine.Index index = bound.index(); GistTree tree = index.gist();
            if (tree == null) tree = GistTree.build(index.keys(), index.entries(), null);
            tree.search(bound.queries(), bound.strategies(), meter, candidates::add); return candidates;
        } catch (IOException | RuntimeException failure) { candidates.close(); throw failure; }
    }
}
