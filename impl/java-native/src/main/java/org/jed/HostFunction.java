package org.jed;

import java.util.ArrayList;
import java.util.List;
import java.util.Objects;

/** Trusted host code. Kernels must be safe for concurrent calls from independent sessions. */
public final class HostFunction {
    public enum Volatility { IMMUTABLE, STABLE, VOLATILE }
    @FunctionalInterface public interface ScalarKernel { SqlValue apply(List<SqlValue> arguments); }
    @FunctionalInterface public interface BatchKernel { void apply(List<List<SqlValue>> columns, List<SqlValue> output); }
    @FunctionalInterface public interface ContextKernel { SqlValue apply(Context context, List<SqlValue> arguments); }

    /** Only during a kernel call, with reads gated by its declared volatility. */
    public static final class Context {
        private CostMeter meter;
        private final Volatility volatility;
        Context(CostMeter meter, Volatility volatility) { this.meter = meter; this.volatility = volatility; }
        void close() { meter = null; }
        private CostMeter active() {
            if (meter == null) throw new SqlException("38004", "kernel context unavailable");
            return meter;
        }
        public void charge(long units) {
            if (units < 0) throw new SqlException("22023", "negative charge");
            active().charge(units); meter.guard();
        }
        public void reserveScalar(long bytes) { active().scalarReserve(bytes); }
        public int timeZoneOffset(long micros) {
            if (volatility == Volatility.IMMUTABLE) throw new SqlException("38004", "immutable kernel cannot read the session zone");
            charge(Costs.TIMEZONE); return active().zone().offsetAt(micros).seconds();
        }
        public void random(byte[] output) {
            if (volatility != Volatility.VOLATILE) throw new SqlException("38004", "random input requires a volatile kernel");
            active().random(output);
        }
    }
    record Contextual(ContextKernel callback) implements BatchKernel {
        public void apply(List<List<SqlValue>> columns, List<SqlValue> output) {
            throw new SqlException("38004", "context kernel needs a statement");
        }
    }
    public static HostFunction contextual(String name, List<SqlType> arguments, SqlType result, ContextKernel kernel) {
        return new HostFunction(name, arguments, result, new Contextual(Objects.requireNonNull(kernel)), false,
            1, Volatility.VOLATILE, false, null, 0, true);
    }
    private final String name, componentId;
    private final List<SqlType> arguments;
    private final SqlType result;
    private final BatchKernel kernel;
    private final boolean batched, crossCore, strict, traps, preservesEquality;
    private final long cost, semanticVersion;
    private final Volatility volatility;
    private HostFunction(String name, List<SqlType> arguments, SqlType result, BatchKernel kernel, boolean batched,
                         long cost, Volatility volatility, boolean crossCore, String componentId, long semanticVersion, boolean strict) {
        this(name, arguments, result, kernel, batched, cost, volatility, crossCore, componentId, semanticVersion, strict, true, false);
    }
    private HostFunction(String name, List<SqlType> arguments, SqlType result, BatchKernel kernel, boolean batched,
                         long cost, Volatility volatility, boolean crossCore, String componentId, long semanticVersion, boolean strict,
                         boolean traps, boolean preservesEquality) {
        this.traps = traps; this.preservesEquality = preservesEquality;
        SqlText.validate(name); this.name = name; this.arguments = List.copyOf(arguments); this.result = Objects.requireNonNull(result);
        if (!(kernel instanceof SqlBindings.Bound)) {
            for (SqlType type : arguments) scalarType(type); scalarType(result);
        }
        if (cost < 0 || semanticVersion < 0 || semanticVersion > 0xffff_ffffL) throw new SqlException("22023", "invalid host function cost or version");
        if (componentId != null) SqlText.validate(componentId);
        this.kernel = Objects.requireNonNull(kernel); this.batched = batched; this.cost = cost; this.volatility = Objects.requireNonNull(volatility);
        this.strict = strict; this.crossCore = crossCore; this.componentId = componentId; this.semanticVersion = semanticVersion;
    }
    /** Bind a kernel from the shared catalog, validating layout classes at registration. */
    public static HostFunction engine(String name, List<SqlType> arguments, SqlType result, String kernel) {
        KernelCatalog.Fact fact = SqlFunctions.kernel(kernel);
        if (fact == null) throw new SqlException("42883", "unknown engine kernel: " + kernel);
        if (!fact.available()) throw new SqlException("0A000", "kernel unavailable for registration: " + kernel);
        if (!fact.kind().equals("scalar") || arguments.size() != fact.args().size() || !SqlFunctions.meets(fact.result(), result))
            throw new SqlException("22023", "invalid engine kernel signature");
        for (int i = 0; i < arguments.size(); i++)
            if (!SqlFunctions.meets(fact.args().get(i), arguments.get(i))) throw new SqlException("22023", "invalid engine kernel argument");
        return new HostFunction(name, arguments, result, new EngineKernel(fact, result), false, 1,
            Volatility.valueOf(fact.volatility().toUpperCase(java.util.Locale.ROOT)), true, null, 0, fact.strict());
    }
    static HostFunction bound(SqlBindings.Bound body, List<SqlType> args, SqlType result) {
        var fact = body.fact();
        return new HostFunction(body.fn().name(), args, result, body, false, 1,
            Volatility.valueOf(fact.volatility().toUpperCase(java.util.Locale.ROOT)), true, body.fn().kernel(), body.fn().version(), fact.strict());
    }
    public static HostFunction scalar(String name, List<SqlType> arguments, SqlType result, ScalarKernel kernel) {
        Objects.requireNonNull(kernel);
        return new HostFunction(name, arguments, result, (columns, output) -> {
            int count = columns.isEmpty() ? 1 : columns.getFirst().size();
            for (int row = 0; row < count; row++) { var values = new ArrayList<SqlValue>(columns.size()); for (var column : columns) values.add(column.get(row)); output.add(kernel.apply(List.copyOf(values))); }
        }, false, 1, Volatility.VOLATILE, false, null, 0, true);
    }
    /** A function with a lane kernel only (extensibility.md §4.2.1 "Lane kernels"); it runs on the batch path. */
    public static HostFunction lane(String name, List<SqlType> arguments, SqlType result, HostLane.Kernel kernel) {
        for (SqlType type : arguments) HostLane.form(type);
        HostLane.form(result);
        return new HostFunction(name, arguments, result, HostLane.batch(List.copyOf(arguments), result, Objects.requireNonNull(kernel)), true, 1, Volatility.VOLATILE, false, null, 0, true);
    }
    public static HostFunction batched(String name, List<SqlType> arguments, SqlType result, BatchKernel kernel) { return new HostFunction(name, arguments, result, kernel, true, 1, Volatility.VOLATILE, false, null, 0, true); }
    public HostFunction cost(long value) { return copy(value, volatility, crossCore, componentId, semanticVersion); }
    public HostFunction volatility(Volatility value) { return copy(cost, value, crossCore, componentId, semanticVersion); }
    public HostFunction crossCore(boolean value) { return copy(cost, volatility, value, componentId, semanticVersion); }
    public HostFunction component(String identity, long version) { return copy(cost, volatility, crossCore, Objects.requireNonNull(identity), version); }
    private HostFunction copy(long weight, Volatility stability, boolean cross, String identity, long version) { return new HostFunction(name, arguments, result, kernel, batched, weight, stability, cross, identity, version, strict, traps, preservesEquality); }
    /** Strict functions return NULL without invoking the kernel when any argument is NULL. */
    public HostFunction strict(boolean value) { return new HostFunction(name, arguments, result, kernel, batched, cost, volatility, crossCore, componentId, semanticVersion, value, traps, preservesEquality); }
    public HostFunction plannerFacts(boolean traps, boolean preservesEquality) {
        return new HostFunction(name, arguments, result, kernel, batched, cost, volatility, crossCore, componentId, semanticVersion, strict, traps, preservesEquality);
    }
    public boolean traps() { return traps; }
    public boolean preservesEquality() { return preservesEquality; }
    public boolean strict() { return strict; }
    public String name() { return name; }
    public List<SqlType> arguments() { return arguments; }
    public SqlType result() { return result; }
    public long cost() { return cost; }
    public Volatility volatility() { return volatility; }
    public boolean crossCore() { return crossCore; }
    public String componentId() { return componentId; }
    public long semanticVersion() { return semanticVersion; }
    public boolean batched() { return batched; }
    BatchKernel kernel() { return kernel; }
    private static void scalarType(SqlType type) {
        if (type == null || type == SqlType.UNKNOWN || type.kind() == SqlType.Kind.ARRAY || type.kind() == SqlType.Kind.RANGE || type.isComposite()) throw new SqlException("0A000", "host functions require scalar argument and result types");
        if (type.kind() == SqlType.Kind.HOST) { if (type.hostTypmod() >= 0) throw new SqlException("0A000", "host function signatures do not carry type modifiers"); return; }
        SqlType bare = SqlType.named(type.kind().name().toLowerCase(java.util.Locale.ROOT));
        if (!bare.equals(type)) throw new SqlException("0A000", "host function signatures do not carry type modifiers");
    }
}
