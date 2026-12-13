package org.jed.hostext;

import java.util.ArrayList;
import java.util.List;
import java.util.function.LongFunction;
import org.jed.Environment;
import org.jed.HostSet;
import org.jed.SqlException;
import org.jed.SqlValue;

/** Streaming examples for the layouts component (extensibility.md §4.2.9). */
final class LayoutSets {
    private LayoutSets() {}
    private static HostSet.Cursor generate(long lo, long hi, LongFunction<List<SqlValue>> row) {
        return new HostSet.Cursor() {
            long i = lo;
            boolean done = lo > hi;
            public List<SqlValue> next(org.jed.HostFunction.Context context) {
                if (done) return null;
                done = i == hi;
                try { return row.apply(i++); }
                catch (ArithmeticException overflow) { throw new SqlException("22003", "integer out of range"); }
            }
        };
    }
    static void register(Environment.Builder b) {
        String prefix = Layouts.COMPONENT_ID + ".";
        List<String> one = List.of("i64");
        HostSet.Open series = (c, a, out, constants) -> generate(a.getFirst().asInteger(), a.getLast().asInteger(),
                i -> List.of(SqlValue.ofInteger(i)));
        HostSet.Open pairs = (c, a, out, constants) -> generate(1, a.getFirst().asInteger(),
                i -> List.of(SqlValue.ofInteger(i), SqlValue.ofText("#" + i)));
        var fields = List.of(new HostSet.Field("n", "i64"), new HostSet.Field("label", "text"));
        b.registerSet("series", new HostSet(prefix + "series", List.of("i64", "i64"), "i64", List.of(), 2, 1000, true, series));
        b.registerSetKernel(new HostSet(prefix + "series", List.of("i64", "i64"), "i64", List.of(), 2, 10, true, series));
        b.registerSet("pairs", new HostSet(prefix + "pairs", one, "", fields, 1, 5, true, pairs));
        b.registerSetKernel(new HostSet(prefix + "pairs", one, "", fields, 1, 1000, true, pairs));
        b.registerSet("squares", new HostSet(prefix + "squares", one, "", List.of(new HostSet.Field("sq", "i64")), 1, 1000, true,
            (c, a, out, constants) -> generate(1, a.getFirst().asInteger(), i -> List.of(SqlValue.ofInteger(Math.multiplyExact(i, i))))));
        var record = new HostSet(prefix + "rows_of", one, "record", List.of(), 1, 1000, true,
            (c, a, out, constants) -> generate(1, a.getFirst().asInteger(), i -> {
                var values = new ArrayList<SqlValue>();
                for (int j = 0; j < out.size(); j++) {
                    var type = out.get(j);
                    values.add(switch(type.kind()) {
                        case I16, I32, I64 -> SqlValue.ofInteger(Math.addExact(Math.multiplyExact(i, 10), j));
                        case TEXT -> SqlValue.ofText("r" + i + "c" + j);
                        case BOOLEAN -> SqlValue.ofBoolean((i + j) % 2 == 0);
                        default -> SqlValue.nullValue(type);
                    });
                }
                return values;
            }));
        b.registerSet("rows_of", record); b.registerSetKernel(record);
        b.registerSet("nullable_series", new HostSet(prefix + "nullable_series", one, "text", List.of(), 1, 1000, false,
            (c, a, out, constants) -> a.getFirst().isNull()
                ? generate(1, 1, i -> List.of(SqlValue.ofText("null")))
                : generate(1, a.getFirst().asInteger(), i -> List.of(SqlValue.ofText("v" + i)))));
        b.registerSet("repeat_elem", new HostSet(prefix + "repeat_elem", List.of("anyelement", "i64"), "anyelement", List.of(), 1, 1000, true,
            (c, a, out, constants) -> generate(1, a.getLast().asInteger(), i -> List.of(a.getFirst()))));
        b.registerSet("bad_rows", new HostSet(prefix + "bad_rows", one, "i16", List.of(), 1, 1000, true,
            (c, a, out, constants) -> generate(1, 2, i -> switch ((int)a.getFirst().asInteger()) {
                case 1 -> List.of();
                case 2 -> List.of(SqlValue.ofInteger(100000));
                case 3 -> List.of(SqlValue.ofText("invalid"));
                case 4 -> {
                    if (i > 1) throw new SqlException("22012", "division by zero");
                    yield List.of(SqlValue.ofInteger(i));
                }
                default -> null;
            })));
        b.registerSet("split_on", new HostSet(prefix + "split_on", List.of("text", "text"), "text", List.of(), 1, 1000, true,
            (c, a, out, constants) -> {
                String source = a.getFirst().asText(), separator = a.getLast().asText();
                if (constants.getLast()) c.charge(5);
                if (separator.isEmpty()) throw new SqlException("22023", "empty separator");
                return new HostSet.Cursor() {
                    int pos;
                    public List<SqlValue> next(org.jed.HostFunction.Context context) {
                        if (pos < 0) return null;
                        int end = source.indexOf(separator, pos);
                        String text = end < 0 ? source.substring(pos) : source.substring(pos, end);
                        pos = end < 0 ? -1 : end + separator.length();
                        return List.of(SqlValue.ofText(text));
                    }
                };
            }));
    }
}
