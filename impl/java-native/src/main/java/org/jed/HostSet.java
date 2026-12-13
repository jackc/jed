package org.jed;

import java.util.List;
import java.util.Objects;

/** Incremental, statement-bound set functions (extensibility.md §4.2.9). */
public record HostSet(String kernel, List<String> slots, String result, List<Field> fields,
                      long cost, long rows, boolean strict, Open open) {
    public record Field(String name, String type) {}
    @FunctionalInterface public interface Open {
        Cursor open(HostFunction.Context context, List<SqlValue> arguments, List<SqlType> outputs, List<Boolean> constants);
    }
    @FunctionalInterface public interface Cursor extends AutoCloseable {
        /** Return one complete row, or null when the stream is exhausted. */
        List<SqlValue> next(HostFunction.Context context);
        @Override default void close() {}
    }
    public HostSet {
        slots = List.copyOf(slots); fields = List.copyOf(fields); Objects.requireNonNull(open);
        if (rows <= 0 || cost < 0 || kernel.isEmpty() || fields.isEmpty() == result.isEmpty())
            throw new SqlException("22023", "invalid set function facts");
        if (fields.stream().map(Field::name).distinct().count() != fields.size() || fields.stream().anyMatch(f -> f.name().isEmpty()))
            throw new SqlException("42P13", "invalid set function column names");
    }
    RoutineCatalog.Function signature(String name, List<String> names, List<String> defaults) {
        var signature = SqlFunctions.hostSignature(name, slots, result, fields.isEmpty() ? 1 : 2, kernel, names, defaults);
        return new RoutineCatalog.Function(name, signature.parameters(), result, signature.returns(),
            fields.stream().map(f -> new RoutineCatalog.Field(f.name(), f.type())).toList(), kernel, 0);
    }
    void validate(RoutineCatalog.Function fn, SqlParser.CreateFunction command) {
        var expected = signature(fn.name(), List.of(), List.of());
        if (fn.returns() != expected.returns() || !fn.result().equals(result) || !fn.fields().equals(expected.fields())
                || !slots.equals(fn.parameters().stream().map(RoutineCatalog.Parameter::type).toList())
                || command.cost() != null && command.cost() != cost || command.rows() != null && command.rows() != rows
                || command.strict() != null && command.strict() != strict
                || command.volatility() != null && !command.volatility().equals("immutable"))
            throw new SqlException("22023", "set kernel contract mismatch");
    }
}
