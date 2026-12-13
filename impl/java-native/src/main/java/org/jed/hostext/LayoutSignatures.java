package org.jed.hostext;

import java.util.ArrayList;
import java.util.List;
import java.util.stream.Collectors;
import org.jed.Decimal;
import org.jed.Environment;
import org.jed.HostFunction;
import org.jed.HostKernel;
import org.jed.HostSignature;
import org.jed.SqlArray;
import org.jed.SqlException;
import org.jed.SqlType;
import org.jed.SqlValue;

/** Polymorphic and named-notation examples (host-types.md §11.1). */
final class LayoutSignatures {
    private LayoutSignatures() {}
    private static SqlValue text(String s) { return SqlValue.ofText(s); }
    private static SqlValue total(List<SqlValue> args, SqlType result) {
        long n = 0;
        for (var v : args.getFirst().asArray().elements()) if (!v.isNull()) n += v.asInteger();
        return SqlValue.ofInteger(result, n);
    }
    private static SqlValue first(List<SqlValue> args, SqlType result) {
        var array = args.getFirst().asArray();
        return array.size() == 0 ? SqlValue.nullValue(result) : array.element(0);
    }
    private static SqlValue zero(SqlType type) {
        if (type.isInteger()) return SqlValue.ofInteger(type, 0);
        if (type.isFloat()) return SqlValue.ofFloat(type, 0);
        if (type == SqlType.BOOLEAN) return SqlValue.ofBoolean(false);
        if (type.kind() == SqlType.Kind.DECIMAL) return SqlValue.ofDecimal(type, Decimal.of(0));
        if (type.kind() == SqlType.Kind.TEXT) return SqlValue.ofText(type, "");
        throw new SqlException("0A000", "no zero of this type");
    }
    private static SqlValue words(String text, SqlType result) {
        var words = new ArrayList<SqlValue>();
        int start = 0;
        for (int i = 0; i <= text.length(); i++) {
            if (i != text.length()) {
                char c = text.charAt(i);
                if (!(c >= 9 && c <= 13 || c == 0x85 || Character.isSpaceChar(c))) continue;
            }
            if (start < i) words.add(text(text.substring(start, i)));
            start = i + 1;
        }
        return SqlValue.ofArray(result, SqlArray.vector(words));
    }
    private static HostSignature.Binder simple(HostKernel.Body body) {
        return (types, result, constants, spread) -> (context, args) -> body.call(args, result);
    }
    private static HostSignature signature(String name, List<String> slots, String result,
                                           List<String> names, List<SqlValue> defaults, boolean variadic,
                                           boolean strict, HostSignature.Binder binder) {
        String component = Layouts.COMPONENT_ID + "/" + name + "(" + String.join(",", slots) + ")";
        return new HostSignature(name, slots, result, names, defaults, variadic, strict, component, 0, binder);
    }
    private static void add(Environment.Builder b, String name, List<String> slots, String result, HostKernel.Body body) {
        b.registerSignature(signature(name, slots, result, List.of(), List.of(), false, true,
            simple(body)));
    }
    private static void named(Environment.Builder b, String name, List<String> slots, String result, List<String> names,
                              List<SqlValue> defaults, boolean variadic, HostKernel.Body body) {
        b.registerSignature(signature(name, slots, result, names, defaults, variadic, true,
            simple(body)));
    }
    static void register(Environment.Builder b) {
        add(b, "fam_double", List.of("family:integer"), "same_as_input", (a,r) -> {
            try { return SqlValue.ofInteger(r, Math.multiplyExact(2, a.getFirst().asInteger())); }
            catch (ArithmeticException overflow) { throw new SqlException("22003", "bigint out of range"); }
        });
        add(b, "fam_double", List.of("i32"), "text", (a,r) -> text("exact " + a.getFirst()));
        add(b, "fam_max", List.of("family:integer", "family:integer"), "promoted",
            (a,r) -> SqlValue.ofInteger(r, Math.max(a.getFirst().asInteger(), a.getLast().asInteger())));
        add(b, "same", List.of("anyelement"), "anyelement", (a,r) -> a.getFirst());
        add(b, "first_elem", List.of("anyarray"), "anyelement", LayoutSignatures::first);
        add(b, "pick", List.of("anycompatible", "anycompatible"), "anycompatible", (a,r) -> a.getFirst());
        add(b, "append_to", List.of("anycompatiblearray", "anycompatible"), "anycompatiblearray", (a,r) -> {
            var values = new ArrayList<>(a.getFirst().asArray().elements()); values.add(a.getLast());
            return SqlValue.ofArray(r, SqlArray.vector(values));
        });
        add(b, "range_lo", List.of("anyrange"), "anyelement", (a,r) -> {
            var lower = a.getFirst().asRange().lower(); return lower == null ? SqlValue.nullValue(r) : lower;
        });
        add(b, "enum_text", List.of("anyenum"), "text", (a,r) -> text(a.getFirst().toString()));
        add(b, "enum_first", List.of("anyenum", "anyenum"), "anyenum", (a,r) -> a.getFirst());
        add(b, "arr_total", List.of("i64[]"), "i64", LayoutSignatures::total);
        add(b, "span_len", List.of("i64range"), "i64", (a,r) -> {
            var range = a.getFirst().asRange();
            return range.lower() == null || range.upper() == null ? SqlValue.nullValue(r)
                : SqlValue.ofInteger(range.upper().asInteger() - range.lower().asInteger());
        });
        add(b, "words", List.of("text"), "text[]", (a,r) -> words(a.getFirst().asText(),r));
        named(b, "greet", List.of("text","text","text"), "text", List.of("name","greeting","punct"),
            List.of(text("hello"), text("!")), false, (a,r) -> text(a.get(1) + ", " + a.getFirst() + a.getLast()));
        named(b, "span_days", List.of("i32","i32"), "i64", List.of("weeks","days"),
            List.of(SqlValue.ofInteger(SqlType.I32,0),SqlValue.ofInteger(SqlType.I32,0)), false,
            (a,r) -> SqlValue.ofInteger(7 * a.getFirst().asInteger() + a.getLast().asInteger()));
        named(b, "dflt", List.of("i64"), "text", List.of(), List.of(), false, (a,r) -> text("one"));
        named(b, "dflt", List.of("i64","i64"), "text", List.of(), List.of(SqlValue.ofInteger(10)), false,
            (a,r) -> text("two " + a.getLast()));
        named(b, "total", List.of("i64[]"), "i64", List.of(), List.of(), true, LayoutSignatures::total);
        named(b, "joined", List.of("text","anyarray"), "text", List.of("sep","items"), List.of(), true,
            (a,r) -> text(a.getLast().asArray().elements().stream().filter(v -> !v.isNull())
                .map(SqlValue::toString).collect(Collectors.joining(a.getFirst().asText()))));
        named(b, "first_of", List.of("anycompatiblearray"), "anycompatible", List.of(), List.of(), true, LayoutSignatures::first);
        named(b, "one_or_many", List.of("i64"), "text", List.of(), List.of(), false, (a,r) -> text("one"));
        named(b, "one_or_many", List.of("i64[]"), "text", List.of(), List.of(), true,
            (a,r) -> text("many " + a.getFirst().asArray().size()));
        b.registerSignature(signature("describe", List.of("anyelement"), "text", List.of(), List.of(), false, false,
            simple((a,r) -> text(LayoutKernels.describe(a.getFirst().type())))));
        b.registerSignature(signature("zero_of", List.of("anyelement"), "anyelement", List.of(), List.of(), false, false,
            simple((a,r) -> zero(r))));
        b.registerSignature(signature("any_type", List.of("any"), "text", List.of(), List.of(), false, false,
            simple((a,r) -> text(a.getFirst().type().toString()))));
        b.registerSignature(signature("join_any", List.of("text","any"), "text", List.of("sep","items"), List.of(), true, false,
            (types, result, constants, spread) -> (ctx,a) -> {
                if (a.getFirst().isNull() || spread && a.getLast().isNull()) return SqlValue.nullValue(result);
                var items = spread ? a.getLast().asArray().elements() : a.subList(1, a.size());
                return text(items.stream().map(v -> (v.isNull() ? "NULL" : v.toString()) + "::" + v.type())
                    .collect(Collectors.joining(a.getFirst().asText())));
            }));
        b.registerSignature(signature("matches", List.of("text","text"), "boolean", List.of(), List.of(), false, true,
            (types, result, constants, spread) -> new Matcher(constants.getLast())));
    }

    private static final class Matcher implements HostSignature.Kernel {
        private final boolean fixed;
        private List<String> alternatives;
        Matcher(boolean fixed) { this.fixed = fixed; }
        @Override public SqlValue apply(HostFunction.Context context, List<SqlValue> values) {
            if (!fixed || alternatives == null) {
                context.charge(10);
                String pattern = values.getLast().asText();
                var parts = new ArrayList<String>();
                int start = 0;
                for (int i = 0; i <= pattern.length(); ++i) if (i == pattern.length() || pattern.charAt(i) == '|') {
                    if (i == start) throw new SqlException("2201B", "empty alternative");
                    parts.add(pattern.substring(start, i)); start = i + 1;
                }
                alternatives = parts;
            }
            return SqlValue.ofBoolean(alternatives.stream().anyMatch(values.getFirst().asText()::contains));
        }
    }
}
