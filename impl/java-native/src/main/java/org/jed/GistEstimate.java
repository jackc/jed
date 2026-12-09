package org.jed;

import java.io.IOException;
import java.util.List;

/** GiST access candidates priced from resident tree facts. */
final class GistEstimate {
    record Selection(GistAccess.Bound bound, long rows, long pages, long entries, long cost) {}
    private GistEstimate() {}
    static Selection select(Engine.Table table, List<String> names, String alias, SqlParser.Expr predicate,
                            ScalarPlan.Resolver constants, CostMeter meter, long incumbent) throws IOException {
        return select(table, names, alias, predicate, constants, meter, incumbent, false);
    }
    static Selection select(Engine.Table table, List<String> names, String alias, SqlParser.Expr predicate,
                            ScalarPlan.Resolver constants, CostMeter meter, long incumbent, boolean allowTie) throws IOException {
        return select(table, names, alias, predicate, constants, meter, incumbent, allowTie, false);
    }
    /** {@code evaluate}: the scan is opening and its operand may run (see GistAccess.find). */
    static Selection select(Engine.Table table, List<String> names, String alias, SqlParser.Expr predicate,
                            ScalarPlan.Resolver constants, CostMeter meter, long incumbent, boolean allowTie, boolean evaluate) throws IOException {
        Selection selected = null;
        for (Engine.Index index : table.indexes().stream().filter(value -> value.kind() == 2).sorted((a, b) -> SqlText.compare(a.name(), b.name())).toList()) {
            GistAccess.Bound bound;
            try { bound = GistAccess.find(table.withIndexes(List.of(index)), names, alias, predicate, constants, meter, evaluate); }
            catch (SqlException failure) { if (failure.sqlState().equals("42P02")) continue; throw failure; }
            if (bound == null) continue;
            // The frozen estimator admits the table skeleton for GiST descent pricing.
            var facts = table.rows().structuralFacts();
            var fraction = index.keys().getFirst().type().kind() == SqlType.Kind.RANGE ? EstimatorFacts.MATCHING : EstimatorFacts.EQUALITY;
            // A partial bound ANDs each predicate conjunct off the key column (gist.md §5.1, estimator.md §7).
            long rows = IndexAccess.partialRows(index, new SqlParser.ColumnSlot(index.keys().getFirst().column()), names, alias, table, PlanEstimate.scale(table.rows().size(), fraction));
            long entries = rows == 0 ? 0 : Math.min(facts.nodeCount(), Math.max(facts.height(), PlanEstimate.scale(facts.nodeCount(), fraction)));
            long pages = PlanEstimate.add(entries, PlanEstimate.mul(rows, table.rows().structuralFacts().height()));
            long cost = PlanEstimate.add(entries, PlanEstimate.add(pages, PlanEstimate.mul(rows, 1 + Costs.INDEX_FETCH + PlanEstimate.operations(predicate, constants, meter))));
            if (cost < incumbent || selected == null && allowTie && cost == incumbent) { selected = new Selection(bound, rows, pages, entries, cost); incumbent = cost; }
        }
        return selected;
    }
}
