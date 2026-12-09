package org.jed;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

/** GIN candidate prices from resident structural facts and bounded term statistics. */
final class GinEstimate {
    record Terms(long rows, long entries, long totalEntries, boolean statistics) {}
    record Selection(GinAccess.Bound bound, long rows, long pages, long entries, long scanCost, long cost) {}
    private GinEstimate() {}
    static Selection select(Engine.Table table, List<String> names, String alias, SqlParser.Expr predicate, ScalarPlan.Resolver constants, CostMeter meter, long incumbent) throws IOException {
        return select(table, names, alias, predicate, constants, meter, incumbent, false);
    }
    static Selection select(Engine.Table table, List<String> names, String alias, SqlParser.Expr predicate, ScalarPlan.Resolver constants, CostMeter meter, long incumbent, boolean dynamic) throws IOException {
        return select(table, names, alias, predicate, constants, meter, incumbent, dynamic, false);
    }
    static Selection select(Engine.Table table, List<String> names, String alias, SqlParser.Expr predicate, ScalarPlan.Resolver constants, CostMeter meter, long incumbent, boolean dynamic, boolean allowTie) throws IOException {
        Selection best = null; boolean found = false;
        for (Engine.Index index : table.indexes().stream().filter(value -> value.kind() == 1).sorted((a,b) -> SqlText.compare(a.name(), b.name())).toList()) {
            GinAccess.Bound bound;
            try { bound = GinAccess.find(table.withIndexes(List.of(index)), names, alias, predicate, constants, meter, !dynamic); }
            catch (SqlException unknown) { if (unknown.sqlState().equals("42P02")) continue; throw unknown; }
            if (bound == null) continue;
            found = true;
            boolean known = knownOperand(bound.predicate(), names, alias);
            // A combined multi-column bound's structural selectivity is the AND fold of its columns' classes (gin.md §4.4).
            int folds = Math.max(1, bound.columns().size());
            long n = table.rows().size(); long fallback = fold(n, folds); Terms terms = known ? terms(table, bound) : new Terms(fallback, fallback, 0, false); var facts = index.entries().structuralFacts();
            long pages = terms.rows() == 0 ? 0 : Math.min(facts.nodeCount(), Math.max(facts.height(), terms.statistics() && terms.totalEntries() > 0 ? StatisticsEstimate.scale(facts.nodeCount(), terms.entries(), terms.totalEntries()) : fold(facts.nodeCount(), folds)));
            pages = PlanEstimate.add(pages, PlanEstimate.mul(terms.rows(), table.rows().height()));
            long scan = PlanEstimate.add(pages, PlanEstimate.add(terms.entries(), PlanEstimate.mul(terms.rows(), 1 + Costs.INDEX_FETCH)));
            long cost = PlanEstimate.add(scan, PlanEstimate.mul(terms.rows(), PlanEstimate.operations(predicate, constants, meter)));
            if (cost < incumbent || best == null && allowTie && cost == incumbent) { best = new Selection(bound, terms.rows(), pages, terms.entries(), scan, cost); incumbent = cost; }
        }
        if (found) return best;
        // No single-index GIN candidate: the multi-arm bound across indexes and columns (gin.md §6.3).
        GinAccess.Bound bound;
        try { bound = GinAccess.multi(table, names, alias, predicate, constants, meter, !dynamic); }
        catch (SqlException unknown) { if (unknown.sqlState().equals("42P02")) return null; throw unknown; }
        if (bound == null) return null;
        Multi estimate = multi(table, names, alias, bound, knownOperand(bound.predicate(), names, alias));
        long pages = PlanEstimate.add(estimate.pages(), PlanEstimate.mul(estimate.rows(), table.rows().height()));
        long scan = PlanEstimate.add(pages, PlanEstimate.add(estimate.entries(), PlanEstimate.mul(estimate.rows(), 1 + Costs.INDEX_FETCH)));
        long cost = PlanEstimate.add(scan, PlanEstimate.mul(estimate.rows(), PlanEstimate.operations(predicate, constants, meter)));
        if (cost < incumbent || allowTie && cost == incumbent) return new Selection(bound, estimate.rows(), pages, estimate.entries(), scan, cost);
        return null;
    }
    private record Multi(long rows, long entries, long pages) {}
    /**
     * A multi-arm bound's estimate (gin.md §6.3): the OR fold of the arms' access classes, with structural pages
     * per distinct index summed; with term statistics on every arm's column, the arms' term estimates summed,
     * rows capped at the distinct arm columns' non-NULL rows (then the table's), and each index's pages scaled
     * from its own arms' entries over its own total term occurrences.
     */
    private static Multi multi(Engine.Table table, List<String> names, String alias, GinAccess.Bound bound, boolean known) throws IOException {
        long n = table.rows().size(); List<Engine.Index> indexes = bound.indexes();
        if (known) {
            long rows = 0; List<Integer> columns = new ArrayList<>(); long[] entries = new long[indexes.size()], totals = new long[indexes.size()]; boolean statistics = true;
            for (GinAccess.Bound arm : bound.arms()) {
                Terms terms = terms(table, arm); Integer column = armColumn(arm, names, alias);
                if (!terms.statistics() || column == null) { statistics = false; break; }
                rows = PlanEstimate.add(rows, terms.rows()); if (!columns.contains(column)) columns.add(column);
                int at = 0; while (!indexes.get(at).name().equals(arm.index().name())) at++;
                if (entries[at] == 0 && totals[at] == 0) {
                    long total = terms.totalEntries();
                    if (arm.index().keys().size() > 1) { total = 0; for (Engine.IndexKey key : arm.index().keys()) { ColumnStatistics fact = table.statistics().get(key.column()); if (fact != null && fact.terms() != null && fact.analyzedRows() != 0) total = PlanEstimate.add(total, StatisticsEstimate.scale(n, fact.terms().occurrences(), fact.analyzedRows())); } }
                    totals[at] = Math.max(1, total);
                }
                entries[at] = PlanEstimate.add(entries[at], terms.entries());
            }
            if (statistics) {
                long limit = 0;
                for (int column : columns) { ColumnStatistics fact = table.statistics().get(column); limit = PlanEstimate.add(limit, n - StatisticsEstimate.scale(n, fact.nullCount(), fact.analyzedRows())); }
                if (columns.size() > 1) limit = Math.min(limit, n);
                rows = Math.min(rows, limit); long entryTotal = 0, pages = 0;
                for (int i = 0; i < indexes.size(); i++) {
                    entryTotal = PlanEstimate.add(entryTotal, entries[i]); var facts = indexes.get(i).entries().structuralFacts();
                    pages = PlanEstimate.add(pages, clamp(StatisticsEstimate.scale(facts.nodeCount(), entries[i], totals[i]), facts.nodeCount(), facts.height()));
                }
                return new Multi(rows, entryTotal, pages);
            }
        }
        int arms = bound.arms().size(); long rows = Math.min(n, PlanEstimate.mul(arms, PlanEstimate.scale(n, EstimatorFacts.MATCHING))), pages = 0;
        for (Engine.Index index : indexes) { var facts = index.entries().structuralFacts(); pages = PlanEstimate.add(pages, clamp(Math.min(facts.nodeCount(), PlanEstimate.mul(arms, PlanEstimate.scale(facts.nodeCount(), EstimatorFacts.MATCHING))), facts.nodeCount(), facts.height())); }
        return new Multi(rows, rows, pages);
    }
    /** n under the AND fold of {@code folds} matching classes (estimator.md §7.1). */
    private static long fold(long n, int folds) { for (int i = 0; i < folds; i++) n = PlanEstimate.scale(n, EstimatorFacts.MATCHING); return n; }
    private static long clamp(long rows, long nodes, long height) { return rows == 0 || nodes == 0 ? 0 : Math.min(nodes, Math.max(height, rows)); }
    /** The table column an arm's matched conjunct reads among its index's key columns. */
    private static Integer armColumn(GinAccess.Bound arm, List<String> names, String alias) {
        for (Engine.IndexKey key : arm.index().keys()) if (mentions(arm.predicate(), names.get(key.column()), alias)) return key.column();
        return null;
    }
    private static boolean mentions(SqlParser.Expr expression, String name, String alias) {
        if (expression instanceof SqlParser.Name ref) return ref.parts().getLast().equals(name) && (ref.parts().size() == 1 || ref.parts().size() == 2 && ref.parts().getFirst().equals(alias));
        if (expression instanceof SqlParser.Binary binary) return mentions(binary.left(), name, alias) || mentions(binary.right(), name, alias);
        if (expression instanceof SqlParser.Quantified q) return mentions(q.array(), name, alias);
        return false;
    }
    static Long logical(Engine.Table table, List<String> names, String alias, SqlParser.Expr leaf, ScalarPlan.Resolver constants, CostMeter meter) {
        if (!knownOperand(leaf, names, alias) || leaf instanceof SqlParser.In || leaf instanceof SqlParser.Binary binary && binary.op().equals("=")) return null;
        GinAccess.Bound bound;
        try { bound = GinAccess.find(table, names, alias, leaf, constants, meter); }
        catch (SqlException unknown) { if (unknown.sqlState().equals("42P02")) return null; throw unknown; }
        if (bound == null) return null; Terms terms = terms(table, bound); return terms.statistics() ? terms.rows() : null;
    }
    static boolean knownOperand(SqlParser.Expr expression, List<String> names, String alias) {
        if (expression instanceof SqlParser.Binary binary && (binary.op().equals("and") || binary.op().equals("or"))) return knownOperand(binary.left(), names, alias) && knownOperand(binary.right(), names, alias);
        if (expression instanceof SqlParser.Binary binary) return column(binary.left(), names, alias) && StatisticsEstimate.literalSyntax(binary.right()) || column(binary.right(), names, alias) && StatisticsEstimate.literalSyntax(binary.left());
        if (expression instanceof SqlParser.In in && in.query() == null && !in.negated()) return column(in.subject(), names, alias) && in.values().stream().allMatch(StatisticsEstimate::literalSyntax);
        if (expression instanceof SqlParser.Quantified q) return column(q.array(), names, alias) && StatisticsEstimate.literalSyntax(q.subject());
        return false;
    }
    private static boolean column(SqlParser.Expr expression, List<String> names, String alias) { return expression instanceof SqlParser.Name name && names.contains(name.parts().getLast()) && (name.parts().size() == 1 || name.parts().size() == 2 && name.parts().getFirst().equals(alias)); }
    private static Terms terms(Engine.Table table, GinAccess.Bound bound) {
        long n = table.rows().size();
        if (!bound.columns().isEmpty()) {
            // A combined multi-column bound folds its columns' estimates in key order like an AND node; any column
            // without a term estimate keeps the structural default (gin.md §4.4, statistics.md §6.1).
            long rows = 0, entries = 0; boolean first = true;
            for (GinAccess.Bound column : bound.columns()) {
                Terms child = terms(table, column);
                if (!child.statistics()) { long fallback = fold(n, bound.columns().size()); return new Terms(fallback, fallback, 0, false); }
                if (first) { rows = child.rows(); entries = child.entries(); first = false; }
                else { rows = n == 0 ? 0 : StatisticsEstimate.scale(rows, child.rows(), n); entries = PlanEstimate.add(entries, child.entries()); }
            }
            long total = 0;
            for (Engine.IndexKey key : bound.index().keys()) { ColumnStatistics fact = table.statistics().get(key.column()); if (fact != null && fact.terms() != null && fact.analyzedRows() != 0) total = PlanEstimate.add(total, StatisticsEstimate.scale(n, fact.terms().occurrences(), fact.analyzedRows())); }
            return new Terms(rows, entries, Math.max(1, total), true);
        }
        if (bound.fullScan() || bound.emptyItem()) { long rows = PlanEstimate.scale(n, EstimatorFacts.MATCHING); return new Terms(rows, rows, 0, false); }
        List<Long> counts = new ArrayList<>(); long total = 0, nonnull = n; boolean statistics = true;
        for (byte[] encoded : bound.terms()) {
            boolean tagged = bound.index().keys().size() > 1; int key = tagged ? encoded[0] & 255 : 0;
            int skip = (tagged ? 1 : 0) + (bound.index().keys().get(key).type().kind() == SqlType.Kind.JSONB ? 0 : 1);
            byte[] term = Arrays.copyOfRange(encoded, skip, encoded.length);
            ColumnStatistics fact = table.statistics().get(bound.index().keys().get(key).column());
            if (fact == null || fact.terms() == null || fact.analyzedRows() == 0) { statistics = false; break; }
            nonnull = Math.min(nonnull, n - StatisticsEstimate.scale(n, fact.nullCount(), fact.analyzedRows()));
            total = Math.max(total, StatisticsEstimate.scale(n, fact.terms().occurrences(), fact.analyzedRows()));
            Long listed = null; for (ColumnStatistics.Term entry : fact.terms().entries()) if (Arrays.equals(term, entry.bytes())) { listed = entry.rows(); break; }
            long rows = listed != null ? Math.min(nonnull, StatisticsEstimate.scale(n, listed, fact.analyzedRows())) : !fact.stale() && fact.terms().untrackedRows() == 0 ? 0 : Math.max(1, Math.min(nonnull, StatisticsEstimate.scale(n, (fact.terms().untrackedRows() + 1) / 2, fact.analyzedRows())));
            counts.add(rows);
        }
        if (!statistics) { long rows = PlanEstimate.scale(n, EstimatorFacts.MATCHING); return new Terms(rows, rows, 0, false); }
        counts.sort(Long::compare); long rows = 0, entries = 0; boolean initialized = false;
        for (long count : counts) {
            if (!initialized || bound.any()) { rows = Math.min(nonnull, PlanEstimate.add(rows, count)); entries = PlanEstimate.add(entries, count); }
            else { entries = PlanEstimate.add(entries, rows); rows = n == 0 ? 0 : StatisticsEstimate.scale(rows, count, n); }
            initialized = true;
        }
        for (GinAccess.Bound arm : bound.arms()) {
            Terms child = terms(table, arm); statistics &= child.statistics(); total = Math.max(total, child.totalEntries()); entries = PlanEstimate.add(entries, child.entries());
            rows = !initialized || bound.any() ? Math.min(nonnull, PlanEstimate.add(rows, child.rows())) : n == 0 ? 0 : StatisticsEstimate.scale(rows, child.rows(), n); initialized = true;
        }
        return new Terms(rows, entries, total, statistics);
    }
}
