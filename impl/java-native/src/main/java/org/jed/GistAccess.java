package org.jed;

import java.io.IOException;
import java.util.List;
import java.util.ArrayList;
import java.util.function.Predicate;

/** GiST bounds (one component per key column), behind primary and ordered bounds and before GIN. */
final class GistAccess {
    /**
     * One query and strategy per key column. Strategy {@code any} leaves a column unconstrained (an empty
     * {@code @>} query in a multi-column bound, gist.md §5.2); a {@code null} query is an operand deferred
     * to first use at plan time.
     */
    record Bound(Engine.Index index, List<SqlValue> queries, List<String> strategies, List<Predicate<byte[]>> tests) {}
    private record Component(SqlValue query, String strategy, Predicate<byte[]> test) {
        Component(SqlValue query, String strategy) { this(query, strategy, null); }
    }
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
            var tests = new ArrayList<Predicate<byte[]>>();
            java.util.ArrayList<SqlValue> queries = new java.util.ArrayList<>(); java.util.ArrayList<String> strategies = new java.util.ArrayList<>();
            for (Engine.IndexKey key : index.keys()) {
                Component component = component(table, key, names, alias, predicate, constants, meter, evaluate, multi);
                if (component == null) break;
                queries.add(component.query()); strategies.add(component.strategy()); tests.add(component.test());
            }
            if (queries.size() != index.keys().size()) continue;
            // A partial index holds only its qualifying rows: it serves only a WHERE implying its predicate (gist.md §5.1).
            if (!admits(table, index, names, alias, predicate, constants, meter)) continue;
            // A bound with no constrained column left falls back to the full scan.
            if (strategies.stream().allMatch("any"::equals)) continue;
            return new Bound(index, java.util.Collections.unmodifiableList(queries), List.copyOf(strategies), java.util.Collections.unmodifiableList(tests));
        }
        return null;
    }
    /** The first AND-chain conjunct accelerating one key column, or null. */
    private static Component component(Engine.Table table, Engine.IndexKey key, List<String> names, String alias, SqlParser.Expr predicate, ScalarPlan.Resolver constants, CostMeter meter, boolean evaluate, boolean multi) {
        SqlParser.Expr expected = normalizedKey(table, key);
        boolean range = key.type().kind() == SqlType.Kind.RANGE;
        HostGistOpclass opclass = GistTree.opclass(key);
        var local = constants;
        if (opclass != null && constants.queryEnvironment() != null) {
            var bindings = new ArrayList<ScalarPlan.Binding>();
            for (int i = 0; i < names.size(); i++) bindings.add(new ScalarPlan.Binding(List.of(alias == null ? table.name() : alias), names.get(i), table.columns().get(i).type()));
            local = constants.queryEnvironment().resolver(bindings, new ScalarPlan.Frame());
        }
        for (SqlParser.Expr term : FilterRules.terms(predicate)) {
            if (opclass != null) {
                if (!safeOthers(predicate, term, local)) continue;
                if (!(term instanceof SqlParser.Binary b && b.op().equals("="))) {
                    var found = hostComponent(opclass, key, expected, names, alias, term, local, meter, evaluate, null);
                    if (found != null) return found;
                    continue;
                }
            }
            if (!(term instanceof SqlParser.Binary binary)) continue;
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
    static boolean safeOthers(SqlParser.Expr predicate, SqlParser.Expr selected, ScalarPlan.Resolver local) {
        for (var term : FilterRules.terms(predicate)) if (term != selected) {
            try {
                if (FilterRules.safe(term, local)) continue;
                if (term instanceof SqlParser.Binary b && List.of("&&", "@>", "<@").contains(b.op())
                        && safeRange(b.left(), local) && safeRange(b.right(), local)) continue;
            } catch (SqlException failure) { return false; }
            return false;
        }
        return true;
    }
    private static boolean safeRange(SqlParser.Expr arg, ScalarPlan.Resolver resolver) {
        var value = resolver.resolve(arg, null);
        if (value.type().kind() != SqlType.Kind.RANGE) return false;
        if (FilterRules.safe(arg, resolver)) return true;
        if (!(arg instanceof SqlParser.Call call) || call.args().stream().anyMatch(a -> !(a instanceof SqlParser.Literal literal)
                || literal.kind() == Lexer.Kind.STRING)) return false;
        resolver.meter().unmetered(() -> value.run(resolver.meter()));
        return true;
    }
    static boolean sibling(Engine.Table table, Engine.IndexKey key, List<String> names, String alias, SqlParser.Expr term,
                           ScalarPlan.Resolver resolver, List<ScalarPlan.Binding> outer) {
        return hostComponent(GistTree.opclass(key), key, normalizedKey(table, key), names, alias, term,
                resolver, resolver.meter(), false, outer) != null;
    }
    private static Component hostComponent(HostGistOpclass opclass, Engine.IndexKey key, SqlParser.Expr expected,
                                           List<String> names, String alias, SqlParser.Expr term, ScalarPlan.Resolver local,
                                           CostMeter meter, boolean evaluate, List<ScalarPlan.Binding> outer) {
        List<SqlParser.Expr> syntax;
        if (term instanceof SqlParser.Call fn) syntax = fn.args();
        else if (term instanceof SqlParser.Binary b) syntax = List.of(b.left(), b.right());
        else return null;
        ScalarPlan.Expression resolved;
        try { resolved = local.resolve(term, null); }
        catch (SqlException failure) { return null; }
        if (!(resolved.eval() instanceof HostFunctions.Call call) || call.function.arguments().size() != syntax.size()
                || !call.function.strict() || call.function.volatility() != HostFunction.Volatility.IMMUTABLE) return null;
        var types = call.function.arguments();
        for (int column = 0; column < syntax.size(); column++) {
            if (!IndexAccess.normalize(syntax.get(column), names, alias).equals(expected)
                    || types.get(column).kind() != SqlType.Kind.HOST || !types.get(column).hostType().equals(key.type().hostType())
                    || call.arguments.get(column).eval() instanceof HostCasts.CastEval) continue;
            HostGistOpclass.Prepare prepare = null;
            String symbol;
            if (term instanceof SqlParser.Binary b) {
                symbol = b.op();
                if (column == 1) {
                    symbol = null;
                    for (var op : HostCasts.registry(local).operators) if (op.symbol().equals(b.op()) && op.function() == call.function) {
                        symbol = op.commutator(); break;
                    }
                }
                if (symbol == null || !opclass.accelerates(symbol, TypeDirectory.name(types.get(1 - column)))) continue;
            } else {
                symbol = call.function.name();
                for (var predicate : opclass.predicates()) if (predicate.position() == column && predicate.function().equals(symbol)
                        && predicate.arguments().equals(types.stream().map(TypeDirectory::name).toList())) {
                    prepare = predicate.prepare(); break;
                }
                if (prepare == null) continue;
            }
            boolean sawOuter = false, supported = true;
            for (int i = 0; i < syntax.size(); i++) if (i != column) {
                var arg = syntax.get(i);
                if (arg instanceof SqlParser.Name) {
                    if (outer != null ? !FilterRules.belongs(arg, outer) : FilterRules.belongs(arg, local.metadataBindings())) { supported = false; break; }
                    sawOuter = true;
                } else if (!call.arguments.get(i).constant()) { supported = false; break; }
            }
            if (!supported || outer != null && !sawOuter) continue;
            if (!evaluate) return new Component(null, symbol);
            var values = new ArrayList<SqlValue>();
            for (int i = 0; i < syntax.size(); i++) if (i != column) {
                int index = i;
                var value = meter.unmetered(() -> SqlCasts.cast(call.arguments.get(index).run(meter), types.get(index), meter));
                if (value.isNull()) return new Component(value, symbol);
                values.add(value);
            }
            if (prepare == null) return new Component(values.getFirst(), symbol);
            Predicate<byte[]> test = prepare.prepare(column, List.copyOf(values));
            return new Component(values.isEmpty() ? SqlValue.ofBoolean(true) : values.getFirst(), symbol, test == null ? bound -> true : test);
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
            tree.search(bound.queries(), bound.strategies(), bound.tests(), meter, candidates::add); return candidates;
        } catch (IOException | RuntimeException failure) { candidates.close(); throw failure; }
    }
}
