package org.jed;

import java.util.ArrayList;
import java.util.List;
import java.util.Objects;
import java.util.function.Function;

/** Ordered-set signatures split direct and sorted inputs after overload resolution (§4.2.11). */
public record HostOrderedSet(String name, List<String> slots, int direct, boolean hypothetical,
                             Function<List<SqlType>,HostAggregate> binder) {
    public HostOrderedSet {
        slots = List.copyOf(slots); Objects.requireNonNull(binder);
        if (direct < 0 || direct >= slots.size()) throw new SqlException("22023", "ordered set requires a sort key");
        int n = slots.size() - direct;
        if (hypothetical && (direct < n || !slots.subList(direct - n, direct).equals(slots.subList(direct, slots.size()))))
            throw new SqlException("42P13", "hypothetical arguments do not match");
    }
    static boolean named(String name, CostMeter meter) {
        if (meter == null) return false;
        if (meter.environment().hosts().ordered.stream().anyMatch(f -> f.name.equals(name))) return true;
        return meter.routines.stream().anyMatch(d -> d instanceof RoutineCatalog.Aggregate a && a.direct() >= 0 && a.name().equals(name));
    }
    private static SqlException missing(String name) { return new SqlException("42883", "no matching ordered-set aggregate " + name); }
    static AggregatePlan.Fold resolve(SqlParser.Call call, ScalarPlan.Resolver input, ScalarPlan.Resolver grouped,
                                      List<SqlParser.Expr> directSyntax) {
        var meter = input.meter();
        if (call.distinct() && call.withinGroup()) throw new SqlException("42601", "DISTINCT is not allowed with WITHIN GROUP");
        var args = new ArrayList<>(call.args());
        if (call.withinGroup()) for (var key : call.order()) {
            if (AggregatePlan.contains(key.expression()) || WindowSyntax.contains(key.expression()))
                throw new SqlException("42803", "nested aggregate in sort key");
            args.add(key.expression());
        }
        var candidates = new ArrayList<>(meter.environment().hosts().ordered);
        for (var d : meter.routines) if (d instanceof RoutineCatalog.Aggregate a && a.direct() >= 0 && a.name().equals(call.name())) {
            candidates.add(new HostOrderedSet(a.name(), a.args(), a.direct(), (a.flags() & 32) != 0, types -> {
                var env = input.environment();
                if (env != null && env.selectedFunctions != null) env.selectedFunctions.add(a.key());
                return SqlAggregates.callbacks(a, input, types.getLast());
            }));
        }
        int best = Integer.MAX_VALUE;
        HostOrderedSet chosen = null;
        List<SqlType> types = null;
        for (var candidate : candidates) {
            if (!candidate.name.equals(call.name()) || candidate.slots.size() != args.size()) continue;
            var slots = new ArrayList<SqlType>();
            int score = 0;
            for (int i = 0; i < args.size(); i++) {
                var arg = args.get(i);
                var type = SqlFunctions.type(candidate.slots.get(i), input);
                if (type == SqlType.UNKNOWN) {
                    type = input.resolve(arg, null).type();
                    if (type == SqlType.UNKNOWN) type = SqlType.TEXT;
                    score += 100;
                } else if (!HostFunctions.unknownSlot(arg)) {
                    int cost = HostFunctions.conversion(input.resolve(arg, null).type(), type, HostFunctions.origin(arg), HostCasts.registry(input));
                    if (cost == Integer.MAX_VALUE) { score = cost; break; }
                    score += cost;
                }
                slots.add(type);
            }
            if (score < best) { chosen = candidate; types = slots; best = score; }
        }
        if (chosen == null) throw missing(call.name());
        if (!call.withinGroup()) throw new SqlException("42809", "ordered-set aggregate requires WITHIN GROUP");
        if (chosen.direct != directSyntax.size()) throw missing(call.name());
        var host = chosen.binder.apply(List.copyOf(types));
        var keys = new ArrayList<ScalarPlan.Expression>();
        var direct = new ArrayList<ScalarPlan.Expression>();
        for (int i = 0; i < chosen.direct; i++) direct.add(Engine.assignment(grouped, directSyntax.get(i), types.get(i)));
        for (int i = chosen.direct; i < args.size(); i++) {
            var arg = args.get(i);
            var type = types.get(i);
            var key = input.resolve(arg, type);
            if (!type.equals(key.type())) key = Engine.assignment(input, arg, type);
            ScalarPlan.requireComparable(key.type()); CollationDerivation.requireSort(key, arg);
            keys.add(key);
        }
        var filter = call.filter() == null ? null : input.predicate(call.filter());
        return OrderedSet.fold(call, direct, keys, host.result(), filter, host);
    }
}
