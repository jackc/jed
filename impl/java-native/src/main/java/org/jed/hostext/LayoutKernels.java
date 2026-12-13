package org.jed.hostext;

import java.util.ArrayList;
import java.util.List;
import org.jed.Environment;
import org.jed.HostFunction;
import org.jed.HostKernel;
import org.jed.SqlArray;
import org.jed.SqlException;
import org.jed.SqlType;
import org.jed.SqlValue;

import static org.jed.HostFunction.Volatility.*;

/** Named kernels of the conformance layouts component. */
final class LayoutKernels {
    private LayoutKernels() {}
    private static final String PREFIX = Layouts.COMPONENT_ID + ".";
    private static SqlValue integer(long value) { return SqlValue.ofInteger(SqlType.I64, value); }
    private static long add(long a, long b) {
        try { return Math.addExact(a, b); }
        catch (ArithmeticException overflow) { throw new SqlException("22003", "bigint out of range"); }
    }
    static String describe(SqlType type) {
        return switch (type.kind()) {
            case ENUM -> type + "{" + String.join(",", type.enumLabels()) + "}";
            case COMPOSITE, RECORD -> type + "(" + String.join(", ", type.fields().stream().map(f -> f.name() + " " + f.type()).toList()) + ")";
            case ARRAY, RANGE -> type + "<" + type.element() + ">";
            case HOST -> type + "@" + type.hostType().componentId();
            default -> type.toString();
        };
    }

    static void register(Environment.Builder b) {
        b.registerKernel(new HostKernel(PREFIX + "later", IMMUTABLE, true, false, 1,
            (a, r) -> a.equals(List.of(r,r)) && r.kind() == SqlType.Kind.ENUM,
            (a, r) -> r.enumLabels().indexOf(a.getFirst().toString()) > r.enumLabels().indexOf(a.getLast().toString()) ? a.getFirst() : a.getLast()));
        b.registerKernel(new HostKernel(PREFIX + "label_of", IMMUTABLE, true, false, 1,
            (a, r) -> a.size() == 1 && r == SqlType.TEXT && a.getFirst().kind() == SqlType.Kind.ENUM
                && a.getFirst().enumLabels().equals(List.of("sad","ok","happy")),
            (a, r) -> SqlValue.ofText("label:" + a.getFirst())));
        b.registerKernel(new HostKernel(PREFIX + "pair_text", IMMUTABLE, true, false, 1,
            (a, r) -> a.size() == 1 && r == SqlType.TEXT && a.getFirst().fields().equals(List.of(
                new SqlType.Field("x", SqlType.I32), new SqlType.Field("y", SqlType.TEXT))),
            (a, r) -> SqlValue.ofText(a.getFirst().toString())));
        b.registerKernel(new HostKernel(PREFIX + "twice", IMMUTABLE, true, true, 1,
            (a, r) -> a.size() == 1 && r == SqlType.I64 && a.getFirst().domainName() != null && a.getFirst().kind() == SqlType.Kind.I32,
            (a, r) -> integer(a.getFirst().asInteger() * 2)));
        b.registerKernel(new HostKernel(PREFIX + "describe", IMMUTABLE, false, false, 1,
            (a, r) -> a.size() == 1 && r == SqlType.TEXT, (a, r) -> SqlValue.ofText(describe(a.getFirst().type()))));
        b.registerKernel(new HostKernel(PREFIX + "int_sum", IMMUTABLE, true, true, 1,
            (a, r) -> a.size() == 2 && a.stream().allMatch(SqlType::isInteger) && r == SqlType.I64,
            (a, r) -> integer(add(a.getFirst().asInteger(), a.getLast().asInteger()))));
        b.registerKernel(new HostKernel(PREFIX + "sum_mark3", IMMUTABLE, false, true, 1,
            (a, r) -> a.equals(List.of(SqlType.I64, SqlType.I64, SqlType.I64)) && r == SqlType.I64,
            (a, r) -> a.getFirst().isNull() || a.get(1).isNull() ? SqlValue.nullValue(r)
                : integer(add(add(a.getFirst().asInteger(), a.get(1).asInteger()), a.getLast().isNull() ? 1000 : a.getLast().asInteger()))));
        b.registerKernel(new HostKernel("append_to", IMMUTABLE, true, true, 1,
            (a, r) -> a.size() == 2 && a.getFirst().equals(r) && r.kind() == SqlType.Kind.ARRAY && r.element().equals(a.getLast()),
            (a, r) -> {
                var items = new ArrayList<>(a.getFirst().asArray().elements()); items.add(a.getLast());
                return SqlValue.ofArray(r, SqlArray.vector(items));
            }));
        b.registerKernel(new HostKernel(PREFIX + "nn_sum", IMMUTABLE, false, true, 1,
            (a, r) -> a.equals(List.of(SqlType.I64, SqlType.I64)) && r == SqlType.I64,
            (a, r) -> integer(add(a.getFirst().isNull() ? 0 : a.getFirst().asInteger(), a.getLast().isNull() ? 0 : a.getLast().asInteger()))));
        b.registerKernel(new HostKernel(PREFIX + "prefix_all", IMMUTABLE, true, false, 1,
            (a, r) -> a.equals(List.of(SqlType.TEXT, SqlType.array(SqlType.TEXT))) && r == SqlType.TEXT,
            (a, r) -> SqlValue.ofText(a.getFirst().asText() + a.getLast())));
        b.registerKernel(new HostKernel(PREFIX + "echo", STABLE, true, false, 3,
            (a, r) -> a.equals(List.of(SqlType.TEXT)) && r == SqlType.TEXT, (a, r) -> a.getFirst()));
        b.registerKernel(new HostKernel(PREFIX + "versioned", IMMUTABLE, true, false, 1,
            (a, r) -> a.equals(List.of(SqlType.I64)) && r == SqlType.I64, (a, r) -> a.getFirst()));
        b.registerKernel(new HostKernel(PREFIX + "array_append", IMMUTABLE, false, true, 1,
            (a, r) -> a.size() == 2 && a.getFirst().equals(r) && (r == SqlType.UNKNOWN || r.kind() == SqlType.Kind.ARRAY && r.element().equals(a.getLast())),
            (a, r) -> {
                var items = new ArrayList<SqlValue>();
                if (!a.getFirst().isNull()) items.addAll(a.getFirst().asArray().elements());
                items.add(a.getLast()); return SqlValue.ofArray(r, SqlArray.vector(items));
            }, true));
        b.registerKernel(new HostKernel(PREFIX + "array_first", IMMUTABLE, true, false, 1,
            (a, r) -> a.size() == 1 && (r == SqlType.UNKNOWN || a.getFirst().kind() == SqlType.Kind.ARRAY && a.getFirst().element().equals(r)),
            (a, r) -> a.getFirst().asArray().size() == 0 ? SqlValue.nullValue(r) : a.getFirst().asArray().element(0)));
        b.registerFunction(HostFunction.scalar("twice", List.of(SqlType.TEXT), SqlType.TEXT,
            a -> SqlValue.ofText(a.getFirst().asText().repeat(2))).volatility(IMMUTABLE)
            .component(Layouts.COMPONENT_ID + "/twice(text)", 0).crossCore(true));
    }
}
