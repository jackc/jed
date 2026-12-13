package org.jed;

import java.util.List;
import java.util.Objects;

/**
 * A host aggregate (extensibility.md §4.2.3): PostgreSQL's CREATE AGGREGATE with a strict transition
 * function, registered in code.
 */
public final class HostAggregate {
    @FunctionalInterface public interface Step { SqlValue step(SqlValue state, List<SqlValue> arguments); }
    @FunctionalInterface public interface LaneStep { SqlValue step(SqlValue state, List<HostLane.Lane> arguments); }
    @FunctionalInterface public interface Final { SqlValue finish(SqlValue state); }

    private final String name;
    private final List<SqlType> arguments;
    private final SqlType state, result;
    private final Step step;
    private final LaneStep laneStep;
    private SqlValue initial;
    private Final finalFunction;
    private Step orderedFinal;
    public HostAggregate orderedFinal(Step function) { orderedFinal = Objects.requireNonNull(function); return this; }
    Step orderedFinal() { return orderedFinal; }
    private boolean orderDependent, keepsInputs;
    private java.util.function.BiFunction<SqlValue,String,SqlValue> collationFinal;
    public HostAggregate keepsInputs(boolean value) { keepsInputs = value; return this; }
    boolean keepsInputs() { return keepsInputs; }
    public HostAggregate collationFinal(java.util.function.BiFunction<SqlValue,String,SqlValue> function) {
        collationFinal = Objects.requireNonNull(function); return this;
    }
    java.util.function.BiFunction<SqlValue,String,SqlValue> collationFinal() { return collationFinal; }
    private boolean strict = true, strictFinal = true;
    private HostAggregate moving;
    private Step inverse;
    public HostAggregate strict(boolean value) { strict = value; strictFinal = value; return this; }
    public HostAggregate strictFinal(boolean value) { strictFinal = value; return this; }
    public boolean strict() { return strict; }
    public boolean strictFinal() { return strictFinal; }
    public HostAggregate moving(HostAggregate implementation, Step inverseStep) {
        if (!arguments.equals(implementation.arguments) || !result.equals(implementation.result))
            throw new SqlException("22023", "moving implementation signature mismatch");
        implementation.inverse = Objects.requireNonNull(inverseStep);
        moving = implementation; return this;
    }
    HostAggregate moving() { return moving; }
    Step inverse() { return inverse; }
    private long cost = 1;
    private String componentId;
    private long version;

    private HostAggregate(String name, List<SqlType> arguments, SqlType state, SqlType result, Step step, LaneStep laneStep) {
        this.name = Objects.requireNonNull(name); this.arguments = List.copyOf(arguments);
        this.state = Objects.requireNonNull(state); this.result = Objects.requireNonNull(result); this.step = step; this.laneStep = laneStep;
    }
    /** An aggregate with a row step. */
    public static HostAggregate of(String name, List<SqlType> arguments, SqlType state, SqlType result, Step step) {
        return new HostAggregate(name, arguments, state, result, Objects.requireNonNull(step), null);
    }
    /** An aggregate with a lane step. */
    public static HostAggregate lanes(String name, List<SqlType> arguments, SqlType state, SqlType result, LaneStep step) {
        return new HostAggregate(name, arguments, state, result, null, Objects.requireNonNull(step));
    }
    public HostAggregate initial(SqlValue value) { initial = value; return this; }
    public HostAggregate finalFunction(Final f) { finalFunction = Objects.requireNonNull(f); return this; }
    public HostAggregate orderDependent() { orderDependent = true; return this; }
    public HostAggregate cost(long c) { cost = c; return this; }
    public HostAggregate component(String id, long v) { componentId = Objects.requireNonNull(id); version = v; return this; }

    public String name() { return name; }
    public List<SqlType> arguments() { return arguments; }
    public SqlType stateType() { return state; }
    public SqlType result() { return result; }
    SqlValue initialState() { return initial; }
    Final finalFn() { return finalFunction; }
    Step step() { return step; }
    LaneStep laneStep() { return laneStep; }
    boolean isOrderDependent() { return orderDependent; }
    public long cost() { return cost; }
    public String componentId() { return componentId; }
    public long version() { return version; }
}
