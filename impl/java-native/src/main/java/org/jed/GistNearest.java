package org.jed;

import java.io.IOException;
import java.util.ArrayDeque;
import java.util.Arrays;
import java.util.Comparator;
import java.util.List;
import java.util.PriorityQueue;
import java.util.function.BooleanSupplier;

/** Bounded nearest-neighbor scan, with a storage-order tail for NULL distances (gist.md §6.2). */
record GistNearest(Engine.Index index, HostGistOpclass.Distance distance, ScalarPlan.Expression operand, SqlType target) {
    static GistNearest choose(SqlParser.Select query, Engine.Table table, List<String> names, String alias,
                              List<SqlParser.Expr> syntax, List<ScalarPlan.Expression> keys, ScalarPlan.Resolver resolver, CostMeter meter) {
        if (syntax.isEmpty() || !(syntax.getFirst() instanceof SqlParser.Binary binary)
                || !(keys.getFirst().eval() instanceof HostFunctions.Call call)
                || query.order().getFirst().descending() || Boolean.TRUE.equals(query.order().getFirst().nullsFirst())
                || !call.function.strict() || call.function.volatility() != HostFunction.Volatility.IMMUTABLE
                || call.function.result() != SqlType.F64 || call.arguments.size() != 2) return null;
        long take = TableExplanation.boundEstimate(query.limit(), Long.MAX_VALUE, resolver, meter);
        long skip = TableExplanation.boundEstimate(query.offset(), 0, resolver, meter);
        if (take <= 0 || take == Long.MAX_VALUE || skip < 0 || take > Long.MAX_VALUE - skip) return null;
        if (resolver.provenContradiction(query.where()) || !GistAccess.safeOthers(query.where(), null, resolver)) return null;
        for (int i = 1; i < syntax.size(); i++) {
            if (i > table.primaryKey().length || query.order().get(i).descending()) return null;
            int column = table.primaryKey()[i - 1];
            if (!IndexAccess.normalize(syntax.get(i), names, alias).equals(new SqlParser.ColumnSlot(column))
                    || !keys.get(i).collation().require().equals(table.columns().get(column).collation())) return null;
        }
        if (query.where() != null) {
            var paths = AccessCandidate.inventory(table, names, alias, query.where(), resolver, meter, false);
            long full = paths.stream().filter(p -> p.kind() == AccessCandidate.FULL).mapToLong(AccessCandidate::scanCost).min().orElse(Long.MAX_VALUE);
            if (paths.stream().anyMatch(p -> p.kind() != AccessCandidate.FULL && p.scanCost() <= full)) return null;
        }
        for (var index : table.indexes().stream().filter(i -> i.kind() == 2 && i.keys().size() == 1 && i.predicate() == null)
                .sorted((a, b) -> SqlText.compare(a.name(), b.name())).toList()) {
            var key = index.keys().getFirst(); var opclass = GistTree.opclass(key);
            if (opclass == null || opclass.orderings().isEmpty() || !StoredDefinitions.parsed(index)
                    || !GistIndex.current(index) || !IndexDependencies.matches(index.timezoneDependencies(), meter.environment())
                    || !HostDependencies.matches(index.hostDependencies(), meter)
                    || !HostDependencies.inferred(index, table, resolver.queryEnvironment())) continue;
            var expected = GistAccess.normalizedKey(table, key);
            for (int pos = 0; pos < 2; pos++) {
                var match = pos == 0 ? binary.left() : binary.right();
                if (!IndexAccess.normalize(match, names, alias).equals(expected) || call.arguments.get(pos).eval() instanceof HostCasts.CastEval) continue;
                var operand = call.arguments.get(1 - pos);
                var expr = pos == 0 ? binary.right() : binary.left();
                if (expr instanceof SqlParser.Name) {
                    if (FilterRules.belongs(expr, resolver.metadataBindings())) continue;
                } else if (!operand.constant() || !FilterRules.safe(expr, resolver)) continue;
                var type = call.function.arguments().get(1 - pos);
                for (var op : HostCasts.registry(resolver).operators) if (op.symbol().equals(binary.op()) && op.function() == call.function) {
                    String symbol = pos == 0 ? binary.op() : op.commutator();
                    for (var ordering : opclass.orderings())
                        if (ordering.symbol().equals(symbol) && ordering.right().equals(TypeDirectory.name(type)))
                            return new GistNearest(index, ordering.distance(), operand, type);
                }
            }
        }
        return null;
    }
    @FunctionalInterface interface Open { TableScan open() throws IOException; }
    private record Winner(double distance, byte[] key, List<SqlValue> values, long bytes) {}
    private static final Comparator<Winner> ORDER = Comparator.comparingDouble(Winner::distance)
            .thenComparing(Winner::key, Arrays::compareUnsigned);
    static final class Results implements AutoCloseable {
        final ArrayDeque<Winner> rows = new ArrayDeque<>();
        final CostMeter meter;
        long bytes;
        Results(CostMeter meter) { this.meter = meter; }
        void reserve(long size) { meter.memory().reserve(size); bytes += size; }
        void release(long size) { meter.memory().release(size); bytes -= size; }
        List<SqlValue> next() {
            var row = rows.pollFirst(); if (row == null) return null;
            release(row.bytes); return row.values;
        }
        public void close() { release(bytes); rows.clear(); }
    }
    Results search(Engine.Table table, boolean[] touched, ScalarPlan.Frame frame, ScalarPlan.Expression exact,
                   long take, long skip, BooleanSupplier filter, Open open, CostMeter meter, PlanMetrics metrics) throws IOException {
        long before = meter.cost(), excluded = metrics.phase("Filter"), k = take + skip;
        Results result = new Results(meter);
        try {
            var probe = meter.unmetered(() -> SqlCasts.cast(operand.run(meter), target, meter));
            if (!probe.isNull()) {
                GistTree tree = index.gist() == null ? GistTree.build(index.keys(), index.entries(), null) : index.gist();
                var heap = new PriorityQueue<>(ORDER.reversed());
                tree.nearest(distance.prepare(probe), meter, new GistTree.Nearest() {
                    public double cutoff() { return heap.size() < k ? Double.NaN : heap.element().distance; }
                    public void visit(byte[] key) throws IOException {
                        meter.charge(table.rows().pointPageCount(key) * Costs.PAGE_READ + Costs.INDEX_FETCH); meter.guard();
                        var entry = table.rows().getEntry(key);
                        if (entry == null) throw Encoding.corrupt("GiST entry references a missing row");
                        var read = Encoding.readCost(entry, table.types(), touched, table.rows().layout());
                        meter.charge(read.pages() * Costs.PAGE_READ + read.decompressions() * Costs.VALUE_DECOMPRESS); meter.guard();
                        meter.charge(Costs.STORAGE_ROW_READ); meter.guard();
                        frame.values = Encoding.row(entry, table.types());
                        if (!filter.getAsBoolean()) return;
                        var value = exact.run(meter);
                        if (value.isNull()) return;
                        var candidate = new Winner(value.asFloat(), key, frame.values, 0);
                        if (heap.size() >= k) {
                            if (ORDER.compare(candidate, heap.element()) >= 0) return;
                            result.release(heap.remove().bytes);
                        }
                        long bytes = winnerSize(key, frame.values, touched);
                        result.reserve(bytes); heap.add(new Winner(candidate.distance, key, frame.values, bytes));
                    }
                });
                while (!heap.isEmpty()) result.rows.addFirst(heap.remove());
                while (skip > 0 && !result.rows.isEmpty()) { result.next(); skip--; }
            }
            if (result.rows.size() < take) try (TableScan scan = open.open()) {
                while (result.rows.size() < take) {
                    var entry = scan.next(); if (entry == null) break;
                    meter.charge(Costs.STORAGE_ROW_READ); meter.guard();
                    frame.values = Encoding.row(entry, table.types());
                    if (!filter.getAsBoolean() || !probe.isNull() && !exact.run(meter).isNull()) continue;
                    if (skip > 0) { skip--; continue; }
                    long bytes = winnerSize(entry.key(), frame.values, touched);
                    result.reserve(bytes); result.rows.addLast(new Winner(0, entry.key(), frame.values, bytes));
                }
            }
            return result;
        } catch (IOException | RuntimeException error) { result.close(); throw error; }
        finally { metrics.addUnits("Scan", meter.cost() - before - (metrics.phase("Filter") - excluded)); }
    }
    private static long winnerSize(byte[] key, List<SqlValue> values, boolean[] touched) {
        long bytes = MemorySchedule.ENTRY + key.length + MemorySchedule.ROW;
        for (int i = 0; i < touched.length; i++) if (touched[i]) bytes = MemoryAccount.add(bytes, MemoryAccount.value(values.get(i)));
        return bytes;
    }
}
