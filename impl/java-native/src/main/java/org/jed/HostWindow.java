package org.jed;

import java.util.ArrayList;
import java.util.List;
import java.util.Objects;

/** Statement-bound window kernels, extensibility.md §4.2.10. */
public record HostWindow(String kernel, List<String> slots, String result, long cost, boolean frameSensitive, Callback callback) {
    @FunctionalInterface public interface Callback { SqlValue evaluate(Access row); }
    public enum Seek { CURRENT, HEAD, TAIL }
    public record Bounds(int start, int end) {}
    public interface Access {
        int size();
        int position();
        Bounds peerGroup();
        boolean peers(int a, int b);
        Bounds frameBounds();
        SqlValue current(int argument);
        SqlValue partition(int argument, long offset, Seek seek);
        SqlValue frame(int argument, long offset, Seek seek);
        Object state();
        void state(Object value);
    }
    public HostWindow {
        slots = List.copyOf(slots); Objects.requireNonNull(callback);
        if (kernel.isEmpty() || result.isEmpty() || cost < 0) throw new SqlException("22023", "invalid window registration");
    }
    void validate(RoutineCatalog.Function fn, SqlParser.CreateFunction command) {
        if (fn.returns() != 3 || !fn.result().equals(result) || !slots.equals(fn.parameters().stream().map(RoutineCatalog.Parameter::type).toList())
                || command.cost() != null && command.cost() != cost || command.rows() != null
                || command.volatility() != null && !command.volatility().equals("immutable"))
            throw new SqlException("22023", "window kernel contract mismatch");
    }
    record Binding(HostWindow function, List<ScalarPlan.Expression> arguments, SqlType result) {}
    static boolean named(String name, CostMeter meter) {
        if (meter == null) return false;
        if (meter.environment().hosts().windows.stream().anyMatch(f -> f.name().equals(name))) return true;
        return meter.routines.stream().anyMatch(d -> d instanceof RoutineCatalog.Function f && f.returns() == 3 && f.name().equals(name));
    }
    static Binding bind(SqlParser.Call syntax, ScalarPlan.Resolver resolver) {
        var meter = resolver.meter();
        if (!named(syntax.name(), meter)) return null;
        var registry = meter.environment().hosts();
        var match = SqlFunctions.nonScalar(syntax, resolver, registry.windows, 3);
        if (match == null) throw new SqlException("42883", "window argument types do not match");
        var kernel = registry.windowKernels.get(match.fn().kernel());
        if (kernel == null || match.fn().version() != 0) throw new SqlException("XX002","window kernel unavailable");
        var inputs = SqlFunctions.inputs(match, resolver);
        var output = SqlFunctions.type(match.fn().result(), resolver);
        if (output == SqlType.UNKNOWN) output = inputs.getFirst().type();
        return new Binding(kernel, inputs, output);
    }
}
