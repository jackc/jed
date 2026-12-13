package org.jed;

import java.util.ArrayList;
import java.util.List;

/** One invocation, including a fresh argument vector and cursor for each lateral rescan. */
final class HostSetPlan implements RelationPlan {
    private final String name;
    private final HostSet function;
    private final List<ScalarPlan.Expression> arguments;
    private final List<ScalarPlan.Binding> bindings;
    private final List<DomainChecks.Plan> checks = new ArrayList<>();
    private final PlanMetrics metrics = new PlanMetrics();
    private final long argumentCost;
    private HostSet.Cursor cursor;
    private boolean done;

    static HostSetPlan bind(SqlParser.TableFunction syntax, QueryEnvironment env) {
        var call = syntax.call();
        var registry = env.meter().environment().hosts();
        if (registry.sets.isEmpty() && env.meter().routines.isEmpty()) return null;
        if (SetReturningCatalog.FACTS.stream().anyMatch(f -> f.name().equals(call.name()) && f.arity() == call.args().size())) return null;
        var resolver = env.resolver();
        var match = SqlFunctions.nonScalar(call, resolver, registry.sets, 1);
        if (match == null) return null;
        var kernel = registry.setFunctions.getOrDefault(match.fn(), registry.setKernels.get(match.fn().kernel()));
        if (kernel == null || match.fn().version() != 0) throw new SqlException("XX002", "set kernel unavailable");
        return new HostSetPlan(syntax, env, resolver, match, kernel);
    }

    private HostSetPlan(SqlParser.TableFunction syntax, QueryEnvironment env, ScalarPlan.Resolver resolver,
                        SqlFunctions.Candidate match, HostSet function) {
        this.name = syntax.call().name(); this.function = function;
        arguments = SqlFunctions.inputs(match, resolver);
        long work = 0;
        for (var arg : syntax.call().args()) work = PlanEstimate.add(work, PlanEstimate.operations(arg));
        argumentCost = work;
        var cols = new ArrayList<ScalarPlan.Binding>();
        var label = List.of(syntax.alias() == null ? name : syntax.alias());
        var fn = match.fn();
        boolean record = fn.result().equals("record");
        if (record == syntax.definitions().isEmpty())
            throw new SqlException("42601", record ? "column definition list required" : "column definition list requires record");
        if (record) {
            var seen = new java.util.HashSet<String>();
            for (var field : syntax.definitions()) {
                if (!seen.add(field.name())) throw new SqlException("42701", "duplicate record column");
                cols.add(new ScalarPlan.Binding(label, field.name(), resolver.declaredType(field.type())));
            }
        } else if (fn.returns() == 2) {
            for (var field : fn.fields())
                cols.add(new ScalarPlan.Binding(label, field.name(), SqlFunctions.type(field.type(), resolver)));
        } else {
            var result = SqlFunctions.type(fn.result(), resolver);
            if (result == SqlType.UNKNOWN) result = arguments.getFirst().type();
            cols.add(new ScalarPlan.Binding(label, label.getFirst(), result));
        }
        if (syntax.columns().size() > cols.size()) throw new SqlException("42P10", "too many column aliases");
        for (int i = 0; i < syntax.columns().size(); i++)
            cols.set(i, new ScalarPlan.Binding(label, syntax.columns().get(i), cols.get(i).declaredType()));
        bindings = List.copyOf(cols);
        for (var col : cols) checks.add(DomainChecks.plan(col.declaredType(), env));
    }
    @Override public List<ScalarPlan.Binding> bindings() { return bindings; }
    @Override public List<String> names() { return bindings.stream().map(ScalarPlan.Binding::name).toList(); }
    @Override public List<SqlType> types() { return bindings.stream().map(ScalarPlan.Binding::type).toList(); }
    @Override public void touch(boolean[] columns) {}
    @Override public void requireAnalyze() {}
    @Override public PlanNode actualPlan(boolean verbose) { return metrics.render(explain(verbose)); }
    @Override public PlanNode explain(boolean verbose) { return estimate(Long.MAX_VALUE); }
    PlanNode estimate(long cap) {
        long n = Math.min(function.rows(), cap);
        long work = PlanEstimate.add(argumentCost, PlanEstimate.mul(n, PlanEstimate.add(Costs.GENERATED_ROW, function.cost())));
        return new PlanNode("SRF " + name, "", n, work, List.of(), "buffered");
    }
    @Override public Row next(CostMeter meter) {
        if (done) return null;
        long before = meter.cost();
        var context = new HostFunction.Context(meter, HostFunction.Volatility.IMMUTABLE);
        try {
            if (cursor == null) {
                var values = arguments.stream().map(a -> a.run(meter)).toList();
                if (function.strict() && values.stream().anyMatch(SqlValue::isNull)) { done = true; return null; }
                cursor = function.open().open(context, values, types(), arguments.stream().map(ScalarPlan.Expression::constant).toList());
                if (cursor == null) throw new SqlException("22000", "invalid host cursor");
            }
            meter.guard();
            var row = cursor.next(context);
            if (row == null) { close(); return null; }
            meter.charge(Costs.GENERATED_ROW); meter.charge(function.cost()); meter.guard();
            if (row.size() != bindings.size()) throw new SqlException("22000", "invalid host row width");
            var values = new ArrayList<SqlValue>();
            for (int i = 0; i < row.size(); i++) {
                var value = HostFunctions.checked(bindings.get(i).type(), row.get(i));
                if (checks.get(i) != null) checks.get(i).apply(value, meter);
                values.add(value);
            }
            return new Row(names(), values);
        } catch (SqlException error) { throw error; }
        catch (RuntimeException error) { throw new SqlException("38000", "host set function " + name + " failed"); }
        finally { context.close(); metrics.total(before, meter); }
    }
    @Override public void close() {
        done = true;
        if (cursor != null) { var active = cursor; cursor = null; active.close(); }
    }
}
