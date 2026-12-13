package org.jed;

import java.util.ArrayList;
import java.util.List;

/** Host aggregates in the engine (extensibility.md §4.2.3): resolution and the strict-transition fold. */
final class HostAggregates {
    private HostAggregates() { }

    /** The host aggregates of a name in the statement's environment; empty without one. */
    static List<HostAggregate> named(String name) {
        Environment environment = HostTypes.CURRENT.get();
        if (environment == null || environment.hosts() == null || environment.hosts().aggregates.isEmpty()) return List.of();
        List<HostAggregate> result = new ArrayList<>();
        for (HostAggregate aggregate : environment.hosts().aggregates) if (aggregate.name().equals(name)) result.add(aggregate);
        return result;
    }

    record Resolved(HostAggregate aggregate, ScalarPlan.Expression operand) {}

    /** Resolves a call against the host aggregates of its name and arity, by a host function's rules; 42883 for none. */
    static Resolved resolve(SqlParser.Call call, ScalarPlan.Resolver input, List<HostAggregate> candidates) {
        if (call.withinGroup() || call.args().stream().anyMatch(arg ->
                arg instanceof SqlParser.NamedArgument || arg instanceof SqlParser.Unary unary && unary.op().equals("variadic"))) throw new SqlException("42883", "function " + call.name() + " does not exist");
        List<ScalarPlan.Expression> arguments = new ArrayList<>();
        for (SqlParser.Expr arg : call.args()) arguments.add(input.resolve(arg, null));
        HostRegistry registry = HostCasts.registry(input);
        boolean[] unknown = new boolean[arguments.size()];
        for (int i = 0; i < unknown.length; i++) unknown[i] = HostFunctions.unknownSlot(call.args().get(i));
        HostAggregate selected = null; int best = Integer.MAX_VALUE;
        for (HostAggregate candidate : candidates) {
            if (candidate.arguments().size() != arguments.size()) continue;
            int score = 0;
            for (int i = 0; i < arguments.size(); i++) {
                SqlType slot = candidate.arguments().get(i);
                int cost = unknown[i] ? 0 : HostFunctions.conversion(arguments.get(i).type(), slot, HostFunctions.origin(call.args().get(i)), registry);
                if (cost == Integer.MAX_VALUE) { score = cost; break; } score += cost;
            }
            if (score < best) { best = score; selected = candidate; }
        }
        if (selected == null) throw new SqlException("42883", "function " + call.name() + " does not exist");
        if (arguments.isEmpty() && !call.star()) throw new SqlException("42809", "aggregate requires *");
        for (int i = 0; i < arguments.size(); i++) {
            SqlType slot = selected.arguments().get(i), from = arguments.get(i).type();
            if (unknown[i]) arguments.set(i, input.resolve(call.args().get(i), slot));
            else if (!HostCasts.base(from).equals(HostCasts.base(slot)) && (from.kind() == SqlType.Kind.HOST || slot.kind() == SqlType.Kind.HOST)) {
                HostRegistry.Cast cast = HostCasts.find(registry, from, slot, HostRegistry.CastContext.IMPLICIT);
                if (cast != null) arguments.set(i, HostCasts.call(arguments.get(i), cast, slot, false));
            }
        }
        if (call.distinct()) for (SqlType type : selected.arguments())
            if (type == SqlType.JSON || !HostTypes.comparable(type)) throw new SqlException("42883", "could not identify an equality operator for type " + type);
        HostAggregate aggregate = selected;
        List<ScalarPlan.Expression> args = List.copyOf(arguments);
        boolean constant = args.stream().allMatch(ScalarPlan.Expression::constant);
        ScalarPlan.Expression operand;
        if (args.isEmpty()) operand = null;
        else if (args.size() == 1) {
            ScalarPlan.Expression only = args.getFirst(); SqlType slot = aggregate.arguments().getFirst();
            operand = new ScalarPlan.Expression(slot, meter -> coerce(only.run(meter), slot, meter), constant, only.collation());
        } else {
            List<SqlType.Field> fields = new ArrayList<>();
            for (int i = 0; i < args.size(); i++) fields.add(new SqlType.Field("a" + i, aggregate.arguments().get(i)));
            SqlType tuple = SqlType.record(fields);
            operand = new ScalarPlan.Expression(tuple, meter -> {
                meter.operation(); List<SqlValue> values = new ArrayList<>();
                for (int i = 0; i < args.size(); i++) values.add(coerce(args.get(i).run(meter), aggregate.arguments().get(i), meter));
                return SqlValue.ofComposite(tuple, values);
            }, constant);
        }
        return new Resolved(aggregate, operand);
    }
    private static SqlValue coerce(SqlValue value, SqlType slot, CostMeter meter) {
        if (value.isNull()) return SqlValue.nullValue(slot);
        if (value.type().equals(slot)) return value;
        if (value.type().isInteger() && slot.isInteger()) return SqlValue.ofInteger(slot, value.asInteger());
        return SqlCasts.cast(value, slot, meter);
    }

    /** One row's fold (extensibility.md §4.2.3 "Folding"); returns the new state, {@code started} in started[0]. */
    static SqlValue fold(HostAggregate aggregate, SqlValue state, boolean[] started, SqlValue operand, CostMeter meter) {
        List<SqlValue> args = aggregate.arguments().isEmpty() ? List.of() : aggregate.arguments().size() == 1 ? List.of(operand) : operand.asComposite();
        return foldArguments(aggregate, state, started, args, meter);
    }
    static SqlValue foldArguments(HostAggregate aggregate, SqlValue state, boolean[] started, List<SqlValue> args, CostMeter meter) {
        if (aggregate.strict()) {
            for (SqlValue arg : args) if (arg.isNull()) return state;
            if (!started[0]) { started[0] = true; return args.getFirst(); }
            if (state.isNull()) return state;
        } else started[0] = true;
        meter.charge(aggregate.cost()); meter.guard();
        SqlValue next;
        try {
            if (aggregate.step() != null) next = aggregate.step().step(state, args);
            else {
                List<HostLane.Lane> lanes = new ArrayList<>();
                for (int i = 0; i < args.size(); i++) lanes.add(HostLane.lane(aggregate.arguments().get(i), List.of(args.get(i))));
                try { next = aggregate.laneStep().step(state, List.copyOf(lanes)); }
                catch (HostLane.LaneException failure) {
                    if (failure.row() != 0 || failure.error() == null) throw new SqlException("22000", "host aggregate " + aggregate.name() + " reported a failure at row " + failure.row() + " of a run of 1 row");
                    throw failure.error();
                }
            }
        } catch (SqlException failure) { throw failure; }
        catch (RuntimeException failure) { throw new SqlException("38000", "host aggregate " + aggregate.name() + " failed: " + failure.getClass().getSimpleName() + ": " + failure.getMessage()); }
        return checked(next, aggregate.stateType(), "host aggregate " + aggregate.name() + " returned a state not of its declared state type " + aggregate.stateType());
    }
    /** The result from the final state: NULL for a NULL state, else final(state) checked, or the state. */
    static SqlValue inverse(HostAggregate aggregate, SqlValue state, SqlValue operand, CostMeter meter) {
        var args = aggregate.arguments().isEmpty() ? List.<SqlValue>of() : aggregate.arguments().size() == 1 ? List.of(operand) : operand.asComposite();
        meter.charge(aggregate.cost()); meter.guard();
        try {
            return checked(aggregate.inverse().step(state, args), aggregate.stateType(), "invalid inverse aggregate result");
        } catch (SqlException failure) { throw failure; }
        catch (RuntimeException failure) { throw new SqlException("38000", "host aggregate inverse failed"); }
    }
    static SqlValue finish(HostAggregate aggregate, SqlValue state, ScalarPlan.Expression input) {
        if (state == null || state.isNull() && aggregate.strictFinal()) return SqlValue.nullValue(aggregate.result());
        if (aggregate.finalFn() == null && aggregate.collationFinal() == null) return state;
        SqlValue out;
        try { out = aggregate.collationFinal() == null ? aggregate.finalFn().finish(state) : aggregate.collationFinal().apply(state, input.collation().require()); }
        catch (SqlException failure) { throw failure; }
        catch (RuntimeException failure) { throw new SqlException("38000", "host aggregate " + aggregate.name() + " failed: " + failure.getClass().getSimpleName() + ": " + failure.getMessage()); }
        return checked(out, aggregate.result(), "host aggregate " + aggregate.name() + " returned a value not matching its declared result type " + aggregate.result());
    }
    private static SqlValue checked(SqlValue value, SqlType type, String message) {
        if (value == null) throw new SqlException("22000", message);
        if (value.isNull()) return SqlValue.nullValue(type);
        if (type.isInteger() && value.type().isInteger()) return SqlValue.ofInteger(type, value.asInteger());
        if (value.type().kind() != type.kind()) throw new SqlException("22000", message);
        if (type.kind() == SqlType.Kind.HOST) {
            if (!value.type().hostType().equals(type.hostType())) throw new SqlException("22000", message);
            return type.hostType().checkClass(value.relabelHost(type), type.hostType().hostClass());
        }
        return value.relabel(type);
    }
}
