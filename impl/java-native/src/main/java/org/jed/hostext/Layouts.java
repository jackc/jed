package org.jed.hostext;

import java.nio.ByteBuffer;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

import org.jed.Decimal;
import org.jed.Environment;
import org.jed.HostAggregate;
import org.jed.HostFunction;
import org.jed.HostGistOpclass;
import org.jed.HostGinOpclass;
import org.jed.HostLane;
import org.jed.HostType;
import org.jed.JsonNode;
import org.jed.SqlException;
import org.jed.SqlType;
import org.jed.SqlValue;

/**
 * jed's test extension for host layout classes (spec/design/host-types.md §11.1): one host type of
 * each class a host may claim besides varbytes — ord16, ord32 and ord64 (the integer classes) and
 * hex3, hex8 and hex16 (bytes(n)) — two varbytes types of the other kinds (icase, a custom key;
 * opaque, not comparable), label, a varbytes type of the string category with an implicit cast to
 * text, two types with a type modifier — bounded (varbytes, a length) and step64 (int64, a step),
 * flag (the bool class), and tag and scaled, whose class follows their typmod — with functions,
 * casts, an operator, lane-kernel functions and aggregates. A port of impl/go/hostext/layouts.
 */
public final class Layouts {
    /** The component identity recorded for every type and function. */
    public static final String COMPONENT_ID = "jed.example/layouts";

    // Fresh per registration: a HostType is mutable until registered and must not be shared across
    // environments.
    private final HostType wide16, wide32, wide64, twin16, ord16, ord32, ord64, band64, hex3, hex8, hex16, icase, opaque, label, bounded, step64, flag, tag, scaled;

    private Layouts() {
        wide16 = HostType.integer("wide16", COMPONENT_ID, HostType.HostClass.int16(), Layouts::ordInput, Layouts::ordOutput);
        wide32 = HostType.integer("wide32", COMPONENT_ID, HostType.HostClass.int32(), Layouts::ordInput, Layouts::ordOutput);
        wide64 = HostType.integer("wide64", COMPONENT_ID, HostType.HostClass.int64(), Layouts::ordInput, Layouts::ordOutput);
        twin16 = HostType.integer("twin16", COMPONENT_ID, HostType.HostClass.int16(), Layouts::ordInput, Layouts::ordOutput);
        ord16 = HostType.integer("ord16", COMPONENT_ID, HostType.HostClass.int16(), Layouts::ordInput, Layouts::ordOutput);
        ord32 = HostType.integer("ord32", COMPONENT_ID, HostType.HostClass.int32(), Layouts::ordInput, Layouts::ordOutput);
        ord64 = HostType.integer("ord64", COMPONENT_ID, HostType.HostClass.int64(), Layouts::ordInput, Layouts::ordOutput);
        band64 = HostType.integer("band64", COMPONENT_ID, HostType.HostClass.int64(), Layouts::ordInput, Layouts::ordOutput);
        hex3 = HostType.bytes("hex3", COMPONENT_ID, 3, hexInput(3), Layouts::hexOutput);
        hex8 = HostType.bytes("hex8", COMPONENT_ID, 8, hexInput(8), Layouts::hexOutput);
        hex16 = HostType.bytes("hex16", COMPONENT_ID, 16, hexInput(16), Layouts::hexOutput);
        // icase and opaque are varbytes types of the two kinds of host-types.md §2.3: icase compares
        // by a custom key (its text with ASCII letters lowered), opaque is not comparable.
        icase = HostType.of("icase", COMPONENT_ID, Layouts::textInput, Layouts::textOutput).withKey(Layouts::icaseKey);
        opaque = HostType.of("opaque", COMPONENT_ID, Layouts::textInput, Layouts::textOutput).notComparable();
        // label is a varbytes type of PostgreSQL's string category S, not preferred, with an
        // implicit cast to text.
        label = HostType.of("label", COMPONENT_ID, Layouts::textInput, Layouts::textOutput).withCategory('S');
        // bounded is varchar(n) as a host type: any text, whose typmod n (1 … 1000) bounds its
        // length in characters — an explicit cast truncates, a store raises 22001.
        bounded = HostType.of("bounded", COMPONENT_ID, Layouts::textInput, Layouts::textOutput)
            .withTypmod(Layouts::boundedTypmodIn, Layouts::parenTypmodOut, Layouts::boundedApply);
        // step64 is an int64 whose typmod n (1 … 1000000) rounds a value toward zero to a multiple
        // of n in every context.
        step64 = HostType.integer("step64", COMPONENT_ID, HostType.HostClass.int64(), Layouts::ordInput, Layouts::ordOutput)
            .withIntTypmod(Layouts::step64TypmodIn, Layouts::parenTypmodOut, Layouts::step64Apply);
        // flag is a host type of the bool class: `yes` or `no`.
        flag = HostType.bool("flag", COMPONENT_ID, Layouts::flagInput, Layouts::flagOutput);
        // tag and scaled are types whose class follows their typmod (layout-classes.md §13.7 7i).
        tag = HostType.of("tag", COMPONENT_ID, Layouts::tagInput, Layouts::textOutput)
            .withTypmod(Layouts::tagTypmodIn, Layouts::parenTypmodOut, Layouts::tagApply)
            .withClassRule(n -> HostType.HostClass.bytes(n));
        scaled = HostType.integer("scaled", COMPONENT_ID, HostType.HostClass.int64(), Layouts::ordInput, Layouts::ordOutput)
            .withIntTypmod(Layouts::scaledTypmodIn, Layouts::parenTypmodOut, Layouts::scaledApply)
            .withClassRule(Layouts::scaledClass);
    }

    // ---- type callbacks ------------------------------------------------------------------------

    /** Makes the engine raise its 22P02 for the text. */
    private static IllegalArgumentException errInput() { return new IllegalArgumentException("invalid input"); }

    /** Keeps printable ASCII text (0x20–0x7E) as written, so a byte is a character. */
    static byte[] tagInput(String text) {
        for (int i = 0; i < text.length(); i++) {
            char c = text.charAt(i);
            if (c < 0x20 || c > 0x7E) throw errInput();
        }
        return text.getBytes(StandardCharsets.UTF_8);
    }

    static int tagTypmodIn(long[] mods) {
        return oneModifier(mods, 1, 255, "length for type tag must be between 1 and 255");
    }

    /**
     * Makes a value exactly n bytes, as char(n) does: a shorter one is padded with spaces; a longer
     * one is cut to n when explicit or when every byte past n is a space, else it raises 22001.
     */
    static byte[] tagApply(byte[] body, int n, boolean explicit) {
        if (body.length <= n) {
            byte[] out = Arrays.copyOf(body, n);
            for (int i = body.length; i < n; i++) out[i] = ' ';
            return out;
        }
        if (!explicit) {
            for (int i = n; i < body.length; i++) {
                if (body[i] != ' ') throw new SqlException("22001", "value too long for type tag(" + n + ")");
            }
        }
        return Arrays.copyOf(body, n);
    }

    static int scaledTypmodIn(long[] mods) {
        return oneModifier(mods, 1, 18, "precision for type scaled must be between 1 and 18");
    }

    /** Raises 22003 for a value of more than p decimal digits (|v| ≥ 10^p) in every context. */
    static long scaledApply(long v, int p, boolean explicit) {
        long lim = 1;
        for (int i = 0; i < p; i++) lim *= 10;
        if (v <= -lim || v >= lim) throw new SqlException("22003", "value out of range for type scaled(" + p + ")");
        return v;
    }

    /** scaled's class rule: int16 for p ≤ 4, int32 for p ≤ 9, int64 otherwise. */
    static HostType.HostClass scaledClass(int p) {
        if (p <= 4) return HostType.HostClass.int16();
        if (p <= 9) return HostType.HostClass.int32();
        return HostType.HostClass.int64();
    }

    /** Reads exactly `yes` or `no`. */
    static boolean flagInput(String text) {
        return switch (text) {
            case "yes" -> true;
            case "no" -> false;
            default -> throw errInput();
        };
    }

    static String flagOutput(boolean v) { return v ? "yes" : "no"; }

    /** A typmod of exactly one modifier in lo … hi, else 22023 with msg. */
    private static int oneModifier(long[] mods, long lo, long hi, String msg) {
        if (mods.length != 1 || mods[0] < lo || mods[0] > hi) throw new SqlException("22023", msg);
        return (int) mods[0];
    }

    static int boundedTypmodIn(long[] mods) {
        return oneModifier(mods, 1, 1000, "length for type bounded must be between 1 and 1000");
    }

    static int step64TypmodIn(long[] mods) {
        return oneModifier(mods, 1, 1000000, "step for type step64 must be between 1 and 1000000");
    }

    /** Renders a one-modifier typmod, `(n)`. */
    static String parenTypmodOut(int typmod) { return "(" + typmod + ")"; }

    /** Cuts a value longer than n characters to n when explicit, else raises 22001. */
    static byte[] boundedApply(byte[] body, int n, boolean explicit) {
        if (runeCount(body) <= n) return body;
        if (!explicit) throw new SqlException("22001", "value too long for type bounded(" + n + ")");
        int cut = 0, i = 0;
        while (cut < n) {
            i += runeSize(body, i);
            cut++;
        }
        return Arrays.copyOf(body, i);
    }

    /** The number of UTF-8 characters in a (well-formed) body. */
    private static int runeCount(byte[] body) {
        int count = 0;
        for (int i = 0; i < body.length; i += runeSize(body, i)) count++;
        return count;
    }

    /** The byte length of the (well-formed) UTF-8 character starting at i. */
    private static int runeSize(byte[] body, int i) {
        int c = body[i] & 0xFF;
        int size = c < 0x80 ? 1 : c >= 0xF0 ? 4 : c >= 0xE0 ? 3 : c >= 0xC0 ? 2 : 1;
        return Math.min(size, body.length - i);
    }

    /** Rounds v toward zero to a multiple of n (the remainder takes v's sign), which cannot overflow. */
    static long step64Apply(long v, int n, boolean explicit) { return v - v % n; }

    /** Keeps any text as written: the body is its UTF-8. */
    static byte[] textInput(String text) { return text.getBytes(StandardCharsets.UTF_8); }

    static String textOutput(byte[] body) { return new String(body, StandardCharsets.UTF_8); }

    /** The body with ASCII A–Z lowered. */
    static byte[] icaseKey(byte[] body) {
        byte[] k = new byte[body.length];
        for (int i = 0; i < body.length; i++) {
            byte c = body[i];
            if (c >= 'A' && c <= 'Z') c += 'a' - 'A';
            k[i] = c;
        }
        return k;
    }

    /** Reads `#` then an optional `-` and one or more ASCII digits as an i64. The class's range is the engine's check. */
    static long ordInput(String text) {
        if (!text.startsWith("#")) throw errInput();
        String rest = text.substring(1);
        String digits = rest.startsWith("-") ? rest.substring(1) : rest;
        if (digits.isEmpty()) throw errInput();
        for (int i = 0; i < digits.length(); i++) {
            char c = digits.charAt(i);
            if (c < '0' || c > '9') throw errInput();
        }
        try {
            return Long.parseLong(rest, 10);
        } catch (NumberFormatException overflow) {
            throw errInput();
        }
    }

    static String ordOutput(long v) { return "#" + v; }

    /** Reads exactly 2n hex digits, either case. */
    static HostType.BytesInput hexInput(int n) {
        return text -> {
            if (text.length() != 2 * n) throw errInput();
            byte[] b = new byte[n];
            for (int i = 0; i < n; i++) {
                int hi = hexDigit(text.charAt(2 * i)), lo = hexDigit(text.charAt(2 * i + 1));
                if (hi < 0 || lo < 0) throw errInput();
                b[i] = (byte) (hi << 4 | lo);
            }
            return b;
        };
    }

    private static int hexDigit(char c) {
        if (c >= '0' && c <= '9') return c - '0';
        if (c >= 'a' && c <= 'f') return c - 'a' + 10;
        if (c >= 'A' && c <= 'F') return c - 'A' + 10;
        return -1;
    }

    static String hexOutput(byte[] body) { return java.util.HexFormat.of().formatHex(body); }

    // ---- signatures ----------------------------------------------------------------------------

    private SqlType typeOf(String name) {
        return switch (name) {
            case "i16" -> SqlType.I16;
            case "i32" -> SqlType.I32;
            case "i64" -> SqlType.I64;
            case "f32" -> SqlType.F32;
            case "f64" -> SqlType.F64;
            case "bool" -> SqlType.BOOLEAN;
            case "text" -> SqlType.TEXT;
            case "bytea" -> SqlType.BYTEA;
            case "decimal" -> SqlType.DECIMAL;
            case "json" -> SqlType.JSON;
            case "jsonb" -> SqlType.JSONB;
            case "jsonpath" -> SqlType.JSONPATH;
            case "wide16" -> wide16.type();
            case "wide32" -> wide32.type();
            case "wide64" -> wide64.type();
            case "twin16" -> twin16.type();
            case "ord16" -> ord16.type();
            case "ord32" -> ord32.type();
            case "ord64" -> ord64.type();
            case "band64" -> band64.type();
            case "hex3" -> hex3.type();
            case "hex8" -> hex8.type();
            case "hex16" -> hex16.type();
            case "icase" -> icase.type();
            case "opaque" -> opaque.type();
            case "label" -> label.type();
            case "bounded" -> bounded.type();
            case "step64" -> step64.type();
            case "flag" -> flag.type();
            case "tag" -> tag.type();
            case "scaled" -> scaled.type();
            default -> throw new IllegalStateException("unknown type " + name);
        };
    }

    private List<SqlType> typesOf(String[] names) {
        List<SqlType> out = new ArrayList<>(names.length);
        for (String n : names) out.add(typeOf(n));
        return out;
    }

    /** A function's component identity: the extension's, its name and its argument types. */
    private static String componentOf(String name, String[] args) {
        return COMPONENT_ID + "/" + name + "(" + String.join(",", args) + ")";
    }

    // ---- functions -----------------------------------------------------------------------------

    private record Function(String name, String[] args, String result, HostFunction.ScalarKernel kernel) {}

    private static String[] a(String... names) { return names; }

    private static SqlValue i64(long n) { return SqlValue.ofInteger(SqlType.I64, n); }

    private static int utf8Length(String s) { return s.getBytes(StandardCharsets.UTF_8).length; }

    private void engine(Environment.Builder builder, String name, String kernel, String result, String... args) {
        builder.registerFunction(HostFunction.engine(name, typesOf(args), typeOf(result), kernel)
            .component(componentOf(name, args), 0));
    }

    private List<Function> functions() {
        List<Function> fs = new ArrayList<>();
        fs.add(new Function("lower", a("icase"), "icase", args -> icase.value(icaseKey(args.getFirst().hostBody()))));
        fs.add(new Function("mod", a("ord64", "ord64"), "ord64", args -> {
            long divisor = args.get(1).hostInt();
            if (divisor == 0) throw new SqlException("22012", "division by zero");
            return ord64.intValue(args.getFirst().hostInt() % divisor);
        }));
        HostType[] ords = {ord16, ord32, ord64};
        for (HostType t : ords) {
            String name = t.name();
            fs.add(new Function(name, a("i64"), name, args -> t.intValue(args.get(0).asInteger())));
            fs.add(new Function("ord_value", a(name), "i64", args -> i64(args.get(0).hostInt())));
        }
        fs.add(new Function("band64", a("i64"), "band64", args -> band64.intValue(args.getFirst().asInteger())));
        fs.add(new Function("band_has", a("band64", "i64"), "bool", args -> SqlValue.ofBoolean(Math.floorDiv(args.getFirst().hostInt(), 10) == args.getLast().asInteger())));
        fs.add(new Function("band_or_null", a("band64", "i64"), "bool", args -> SqlValue.ofBoolean(args.getFirst().isNull() || args.getLast().isNull() || Math.floorDiv(args.getFirst().hostInt(), 10) == args.getLast().asInteger())));
        fs.add(new Function("band_volatile", a("i64", "band64"), "bool", args -> SqlValue.ofBoolean(Math.floorDiv(args.getLast().hostInt(), 10) == args.getFirst().asInteger())));
        fs.add(new Function("band_near", a("band64", "band64", "f64"), "bool", args -> SqlValue.ofBoolean(Math.abs((double)args.getFirst().hostInt() - (double)args.get(1).hostInt()) <= args.getLast().asFloat())));
        fs.add(new Function("band_lt", a("band64", "band64"), "bool", args -> SqlValue.ofBoolean(args.getFirst().hostInt() < args.getLast().hostInt())));
        fs.add(new Function("band_distance", a("band64", "band64"), "f64", args -> SqlValue.ofFloat(SqlType.F64, Math.abs((double)args.getFirst().hostInt() - (double)args.getLast().hostInt()))));
        fs.add(new Function("band_nullable_distance", a("band64", "band64"), "f64", args -> {
            long x = args.getFirst().hostInt(), y = args.getLast().hostInt();
            return x == 0 || y == 0 ? SqlValue.nullValue(SqlType.F64) : SqlValue.ofFloat(SqlType.F64, Math.abs((double)x - (double)y));
        }));
        fs.add(new Function("ord_add", a("ord64", "i64"), "ord64", args -> {
            long x = args.get(0).hostInt();
            long y = args.get(1).asInteger();
            long s = x + y;
            if ((y > 0 && s < x) || (y < 0 && s > x) || (x == Long.MIN_VALUE && y == Long.MIN_VALUE)) {
                throw new SqlException("22003", "ord64 out of range");
            }
            return ord64.intValue(s);
        }));
        fs.add(new Function("ord_distance", a("ord64", "ord64"), "i64", args -> {
            try { return i64(Math.absExact(Math.subtractExact(args.get(0).hostInt(), args.get(1).hostInt()))); }
            catch (ArithmeticException overflow) { throw new SqlException("22003", "ord_distance out of range"); }
        }));
        fs.add(new Function("ord_neg", a("ord64"), "ord64", args -> {
            try { return ord64.intValue(Math.negateExact(args.getFirst().hostInt())); }
            catch (ArithmeticException overflow) { throw new SqlException("22003", "ord64 out of range"); }
        }));
        fs.add(new Function("hex_not", a("hex8"), "hex8", args -> {
            byte[] bytes = args.getFirst().hostBody().clone();
            for (int i = 0; i < bytes.length; i++) bytes[i] = (byte) ~bytes[i];
            return hex8.value(bytes);
        }));
        fs.add(new Function("flag_is", a("flag"), "bool", args -> SqlValue.ofBoolean(args.getFirst().hostBool())));
        fs.add(new Function("flag_isnt", a("flag"), "bool", args -> SqlValue.ofBoolean(!args.getFirst().hostBool())));
        HostType[] hexes = {hex3, hex8, hex16};
        for (HostType t : hexes) {
            String name = t.name();
            fs.add(new Function(name, a("bytea"), name, args -> t.value(args.get(0).asBytes())));
            fs.add(new Function("hex_bytes", a(name), "bytea", args -> SqlValue.ofBytes(args.get(0).hostBody())));
        }
        fs.add(new Function("label_text", a("label"), "text", args ->
            SqlValue.ofText(new String(args.get(0).hostBody(), StandardCharsets.UTF_8))));
        fs.add(new Function("step64", a("i64"), "step64", args -> step64.intValue(args.get(0).asInteger())));
        fs.add(new Function("step_value", a("step64"), "i64", args -> i64(args.get(0).hostInt())));
        fs.add(new Function("flag", a("bool"), "flag", args -> flag.boolValue(args.get(0).asBoolean())));
        fs.add(new Function("flag_value", a("flag"), "bool", args -> SqlValue.ofBoolean(args.get(0).hostBool())));
        // flag_from_int and ord_from_bool build their result in another class's form, so the
        // engine's 22000 applies (host-types.md §2.1). The public builders raise that 22000 at
        // construction.
        fs.add(new Function("flag_from_int", a("i64"), "flag", args -> flag.intValue(args.get(0).asInteger())));
        fs.add(new Function("ord_from_bool", a("bool"), "ord64", args -> ord64.boolValue(args.get(0).asBoolean())));
        for (String name : List.of("wide32", "wide64")) {
            String other = name.equals("wide32") ? "wide64" : "wide32";
            fs.add(new Function("widest", a(name), "text", args -> SqlValue.ofText(name)));
            fs.add(new Function("rung", a(name, other), "text", args -> SqlValue.ofText(name + "," + other)));
        }
        // json_size, jsonb_count and path_size take the json types (host-types.md §2.2, §11.1).
        // A json value's text, as stored: its length in bytes.
        fs.add(new Function("json_size", a("json"), "i64", args -> i64(utf8Length(args.get(0).asJson()))));
        fs.add(new Function("jsonb_count", a("jsonb"), "i64", args -> {
            JsonNode n = args.get(0).asJsonb();
            return switch (n.kind()) {
                case OBJECT -> i64(n.members().size());
                case ARRAY -> i64(n.elements().size());
                default -> i64(0);
            };
        }));
        fs.add(new Function("path_size", a("jsonpath"), "i64", args -> i64(utf8Length(args.get(0).toString()))));
        return fs;
    }

    private record LaneFunction(String name, String[] args, String result, HostLane.Kernel kernel) {}

    /** A lane kernel's failure at row i with SQLSTATE state. */
    private static HostLane.LaneException laneFail(int i, String state, String msg) {
        return new HostLane.LaneException(i, new SqlException(state, msg));
    }

    /** The functions registered with lane kernels only (host-types.md §11.1), one or more per lane form. */
    private static List<LaneFunction> laneFunctions() {
        return List.of(
            // lane_scale(i64, i32) → i64: the product; overflow fails at its row.
            new LaneFunction("lane_scale", a("i64", "i32"), "i64", (args, out) -> {
                long[] xs = args.get(0).longs;
                int[] ys = args.get(1).ints;
                for (int i = 0; i < xs.length; i++) {
                    long x = xs[i], y = ys[i];
                    long p = x * y;
                    if (x != 0 && p / x != y) throw laneFail(i, "22003", "lane_scale out of range");
                    out.longs[i] = p;
                }
            }),
            // lane_ord(ord16) → i16: the value negated; -32768 has no negation in an i16.
            new LaneFunction("lane_ord", a("ord16"), "i16", (args, out) -> {
                short[] vs = args.get(0).shorts;
                for (int i = 0; i < vs.length; i++) {
                    if (vs[i] == Short.MIN_VALUE) throw laneFail(i, "22003", "lane_ord out of range");
                    out.shorts[i] = (short) -vs[i];
                }
            }),
            // lane_flip(hex8) → hex8: the eight bytes in reverse order.
            new LaneFunction("lane_flip", a("hex8"), "hex8", (args, out) -> {
                byte[] in = args.get(0).bytes;
                int s = args.get(0).stride;
                for (int i = 0; i < in.length; i += s) {
                    for (int k = 0; k < s; k++) out.bytes[i + k] = in[i + s - 1 - k];
                }
            }),
            // lane_tag(label, bool) → label: ASCII letters raised when the flag is true, lowered when false.
            new LaneFunction("lane_tag", a("label", "bool"), "label", (args, out) -> {
                byte[] blob = args.get(0).bytes;
                int[] ends = args.get(0).ends;
                boolean[] flags = args.get(1).bools;
                int start = 0;
                for (int i = 0; i < ends.length; i++) {
                    int end = ends[i];
                    boolean upper = flags[i];
                    byte[] t = new byte[end - start];
                    for (int k = 0; k < t.length; k++) {
                        byte c = blob[start + k];
                        if (upper && c >= 'a' && c <= 'z') c -= 'a' - 'A';
                        else if (!upper && c >= 'A' && c <= 'Z') c += 'a' - 'A';
                        t[k] = c;
                    }
                    out.var[i] = t;
                    start = end;
                }
            }),
            // lane_flag_not(flag) → flag: the flag negated, over a bool lane.
            new LaneFunction("lane_flag_not", a("flag"), "flag", (args, out) -> {
                boolean[] vs = args.get(0).bools;
                for (int i = 0; i < vs.length; i++) out.bools[i] = !vs[i];
            }),
            // lane_ratio(f32, f64) → f64: the first divided by the second, in f64; a zero divisor fails.
            new LaneFunction("lane_ratio", a("f32", "f64"), "f64", (args, out) -> {
                float[] xs = args.get(0).floats;
                double[] ys = args.get(1).doubles;
                for (int i = 0; i < xs.length; i++) {
                    double y = ys[i];
                    if (y == 0) throw laneFail(i, "22012", "division by zero");
                    out.doubles[i] = (double) xs[i] / y;
                }
            }));
    }

    // ---- aggregates ----------------------------------------------------------------------------

    /** The sum of two ord64 values, 22003 on overflow. */
    private static long ordSum(long x, long y) {
        long s = x + y;
        if ((y > 0 && s < x) || (y < 0 && s > x)) throw new SqlException("22003", "ord64 out of range");
        return s;
    }

    private HostAggregate row(String name, String[] args, String state, String result, HostAggregate.Step step) {
        return HostAggregate.of(name, typesOf(args), typeOf(state), typeOf(result), step).component(componentOf(name, args), 0);
    }

    private HostAggregate lane(String name, String[] args, String state, String result, HostAggregate.LaneStep step) {
        return HostAggregate.lanes(name, typesOf(args), typeOf(state), typeOf(result), step).component(componentOf(name, args), 0);
    }

    /** The extension's six aggregates (host-types.md §11.1). */
    private List<HostAggregate> aggregates() {
        HostAggregate.Step ordStep = (state, args) -> ord64.intValue(ordSum(state.hostInt(), args.get(0).hostInt()));
        return List.of(
            // ord_sum(ord64) → ord64: no initial state, so the first value is the state.
            row("ord_sum", a("ord64"), "ord64", "ord64", ordStep),
            // sum(ord32) → ord64: overloads the built-in sum; the state starts at #0.
            row("sum", a("ord32"), "ord64", "ord64", ordStep).initial(ord64.intValue(0)),
            // lane_sumsq(i64) → i64: the sum of squares over an int64 lane.
            lane("lane_sumsq", a("i64"), "i64", "i64", (state, args) -> {
                long acc = state.asInteger();
                long[] vs = args.get(0).longs;
                for (int i = 0; i < vs.length; i++) {
                    long v = vs[i];
                    long sq = v * v;
                    if (v != 0 && (sq / v != v || sq < 0)) throw laneFail(i, "22003", "lane_sumsq out of range");
                    long s = acc + sq;
                    if (s < acc) throw laneFail(i, "22003", "lane_sumsq out of range");
                    acc = s;
                }
                return i64(acc);
            }).initial(i64(0)),
            // hex_xor(hex8) → hex8: the bytewise XOR over a bytes(8) lane; the first value is the state.
            lane("hex_xor", a("hex8"), "hex8", "hex8", (state, args) -> {
                byte[] acc = state.hostBody();
                byte[] in = args.get(0).bytes;
                int n = args.get(0).stride;
                for (int i = 0; i < in.length; i += n) {
                    for (int k = 0; k < n; k++) acc[k] ^= in[i + k];
                }
                return hex8.value(acc);
            }),
            // label_join(label) → text: the labels joined with ',' in fold order, bracketed by the final.
            row("label_join", a("label"), "label", "text", (state, args) -> {
                byte[] acc = state.hostBody();
                byte[] next = args.get(0).hostBody();
                int sep = acc.length > 0 ? 1 : 0;
                byte[] joined = Arrays.copyOf(acc, acc.length + sep + next.length);
                if (sep == 1) joined[acc.length] = ',';
                System.arraycopy(next, 0, joined, acc.length + sep, next.length);
                return label.value(joined);
            }).initial(label.value(new byte[0]))
                .finalFunction(state -> SqlValue.ofText("[" + new String(state.hostBody(), StandardCharsets.UTF_8) + "]"))
                .orderDependent(),
            // sum_until_neg(i64) → i64: the sum, until a negative value makes the state NULL for good.
            row("sum_until_neg", a("i64"), "i64", "i64", (state, args) -> {
                long v = args.get(0).asInteger();
                if (v < 0) return SqlValue.nullValue(SqlType.I64);
                long acc = state.asInteger();
                long s = acc + v;
                if (s < acc) throw new SqlException("22003", "sum_until_neg out of range");
                return i64(s);
            }).initial(i64(0)));
    }

    // ---- registration --------------------------------------------------------------------------

    /**
     * Adds the fourteen types, their functions, json_size and jsonb_count, the i64/ord64,
     * i64/step64 and boolean/flag casts, the implicit label → text cast, the boolean → decimal and
     * i16 → boolean casts between built-in types, `ord64 + i64`, the six lane-kernel functions and
     * the six aggregates to builder.
     */
    public static void register(Environment.Builder builder) {
        new Layouts().registerOn(builder);
    }

    private static List<byte[]> words(byte[] body) {
        return Arrays.stream(textOutput(body).split(",")).filter(word -> !word.isEmpty()).map(Layouts::textInput).toList();
    }
    private static boolean wordMatch(List<SqlValue> args, boolean all) {
        var left = new java.util.TreeSet<byte[]>(Arrays::compareUnsigned);
        left.addAll(words(args.getFirst().hostBody()));
        var right = words(args.getLast().hostBody());
        return all ? left.containsAll(right) : right.stream().anyMatch(left::contains);
    }
    private static void registerWordset(Environment.Builder b) {
        var words = HostType.of("wordset", COMPONENT_ID, Layouts::textInput, Layouts::textOutput);
        b.registerType(words);
        var operators = new ArrayList<HostGinOpclass.Operator>();
        for (String symbol : List.of("@>", "&&", "&#", "&%")) {
            String function = switch (symbol) {
                case "@>" -> "wordset_contains";
                case "&&" -> "wordset_overlap";
                case "&#" -> "wordset_or_null";
                default -> "wordset_volatile";
            };
            b.registerFunction(HostFunction.scalar(function, List.of(words.type(), words.type()), SqlType.BOOLEAN, args ->
                    SqlValue.ofBoolean(args.getFirst().isNull() || args.getLast().isNull() || wordMatch(args, symbol.equals("@>"))))
                .strict(!symbol.equals("&#")).volatility(symbol.equals("&%") ? HostFunction.Volatility.VOLATILE : HostFunction.Volatility.IMMUTABLE)
                .component(componentOf(function, a("wordset", "wordset")), 0).crossCore(true));
            b.registerOperator(symbol, function, "wordset", "wordset", symbol.equals("@>") ? null : symbol);
            operators.add(new HostGinOpclass.Operator(symbol, "wordset"));
        }
        b.registerGinOpclass("wordset", new HostGinOpclass("wordset_ops", operators, Layouts::words,
            (symbol, query) -> new HostGinOpclass.Query(words(query.hostBody()), symbol.equals("@>") ? HostGinOpclass.Mode.ALL : HostGinOpclass.Mode.ANY)));
    }
    private static long seconds(String value) {
        int start = value.startsWith("-") ? 1 : 0;
        if (start == value.length()) throw new SqlException("22P02", "expected seconds");
        for (int i = start; i < value.length(); i++)
            if (value.charAt(i) < '0' || value.charAt(i) > '9') throw new SqlException("22P02", "expected seconds");
        try { return Long.parseLong(value); }
        catch (NumberFormatException overflow) { throw new SqlException("22003", "seconds out of range"); }
    }
    private static long stamp(HostType.InputContext context, String text) {
        if (text.equals("now")) return Math.floorDiv(context.transactionTime(), 1_000_000L);
        if (text.endsWith(" coll")) { context.collation(); return seconds(text.substring(0, text.length() - 5)); }
        if (!text.endsWith(" local")) return seconds(text);
        long local = seconds(text.substring(0, text.length() - 6));
        try {
            int first = context.timeZoneOffset(Math.multiplyExact(local, 1_000_000L));
            return local - context.timeZoneOffset(Math.multiplyExact(local - first, 1_000_000L));
        } catch (ArithmeticException overflow) { throw new SqlException("22003", "instant out of range"); }
    }
    private void registerOn(Environment.Builder b) {
        for (HostType t : new HostType[] {wide16, wide32, wide64, twin16, ord16, ord32, ord64, hex3, hex8, hex16, icase, opaque, label, bounded, step64, flag, tag, scaled, band64}) {
            b.registerType(t);
        }
        b.registerType(HostType.integer("ticks", COMPONENT_ID, HostType.HostClass.int64(), Layouts::seconds, n -> n + "s")
            .withIntTypmod(mods -> {
                if (mods.length != 1 || mods[0] < 1 || mods[0] > 86400)
                    throw new SqlException("22023", "unit for type ticks must be between 1 and 86400");
                return (int)mods[0];
            }, Layouts::parenTypmodOut, (value, unit, explicit) -> value / unit * unit)
            .withIntTypmodInput((text, unit) -> {
                try { return Math.multiplyExact(seconds(text), unit); }
                catch (ArithmeticException overflow) { throw new SqlException("22003", "value out of range for type ticks"); }
            }));
        b.registerType(HostType.integer("zstamp", COMPONENT_ID, HostType.HostClass.int64(), Layouts::seconds, n -> "@" + n)
            .withSessionIntInput(Layouts::stamp));
        b.registerType(HostType.codec("shape", COMPONENT_ID, SqlType.BYTEA).withTextTypmod(modifiers -> {
            if (modifiers.equals(List.of("point","-12")) || modifiers.equals(List.of("point", Long.toString(Long.MIN_VALUE)))
                    || modifiers.equals(List.of("123")) || modifiers.equals(List.of("1","Case"))) return 2;
            throw new SqlException("22023", "invalid shape modifier");
        }, n -> "(point,-12)", (body, n, explicit) -> {
            if (body.length <= n) return body;
            if (!explicit) throw new SqlException("22001", "value too long for type shape");
            return Arrays.copyOf(body, n);
        }));
        registerWordset(b);
        LayoutKernels.register(b);
        LayoutSignatures.register(b);
        LayoutWindows.register(b);
        LayoutSets.register(b);
        LayoutOrderedSets.register(b);
        b.registerType(HostType.codec("isodate", COMPONENT_ID, SqlType.DATE));
        b.registerType(HostType.codec("isots", COMPONENT_ID, SqlType.TIMESTAMP));
        b.registerType(HostType.codec("isotstz", COMPONENT_ID, SqlType.TIMESTAMPTZ));
        b.registerType(HostType.codec("rawbytes", COMPONENT_ID, SqlType.BYTEA)
            .withTypmod(Layouts::boundedTypmodIn, Layouts::parenTypmodOut, (body, n, explicit) -> {
                if (body.length <= n) return body;
                if (!explicit) throw new SqlException("22001", "value too long for type rawbytes");
                return Arrays.copyOf(body, n);
            }));
        b.registerType(HostType.codec("tod", COMPONENT_ID, SqlType.TIME));
        b.registerType(HostType.codec("celsius", COMPONENT_ID, SqlType.F64,
            text -> text.endsWith("C") ? text.substring(0, text.length()-1) : text, text -> text + "C"));
        b.registerType(HostType.codec("kelvin", COMPONENT_ID, SqlType.F32));
        b.registerType(HostType.codec("money2", COMPONENT_ID, SqlType.DECIMAL));
        b.registerType(HostType.codec("doc", COMPONENT_ID, SqlType.JSONB));
        b.registerType(HostType.codec("lapse", COMPONENT_ID, SqlType.INTERVAL));
        for (Function f : functions()) {
            b.registerFunction(HostFunction.scalar(f.name, typesOf(f.args), typeOf(f.result), f.kernel)
                .strict(!f.name.equals("band_or_null"))
                .plannerFacts(!List.of("ord_value", "flag_value", "band64", "band_near", "band_has", "band_lt", "band_distance", "band_nullable_distance").contains(f.name), f.name.equals("ord_value"))
                .volatility(f.name.equals("band_volatile") ? HostFunction.Volatility.VOLATILE : HostFunction.Volatility.IMMUTABLE)
                .crossCore(true)
                .component(componentOf(f.name, f.args), 0));
        }
        b.registerFunction(HostFunction.scalar("ord_or_zero", List.of(ord64.type()), ord64.type(),
            args -> args.getFirst().isNull() ? ord64.intValue(0) : args.getFirst()).strict(false)
            .volatility(HostFunction.Volatility.IMMUTABLE).component(componentOf("ord_or_zero", a("ord64")), 0).crossCore(true));
        b.registerFunction(HostFunction.contextual("ctx_burn", List.of(SqlType.I64), SqlType.I64, (ctx, args) -> {
            long n = args.getFirst().asInteger();
            for (long i = 0; i < n; i++) ctx.charge(1);
            return args.getFirst();
        }).volatility(HostFunction.Volatility.IMMUTABLE).component(componentOf("ctx_burn", a("i64")), 0).crossCore(true));
        b.registerFunction(HostFunction.contextual("ctx_reserve", List.of(SqlType.I64), SqlType.I64, (ctx, args) -> {
            ctx.reserveScalar(args.getFirst().asInteger()); return args.getFirst();
        }).volatility(HostFunction.Volatility.IMMUTABLE).component(componentOf("ctx_reserve", a("i64")), 0).crossCore(true));
        b.registerFunction(HostFunction.contextual("random_i64", List.of(), SqlType.I64, (ctx, args) -> {
            byte[] random = new byte[8]; ctx.random(random); return i64(ByteBuffer.wrap(random).getLong());
        }).component(componentOf("random_i64", a()), 0).crossCore(true));
        for (String name : List.of("zone_offset", "zone_offset_immutable")) {
            b.registerFunction(HostFunction.contextual(name, List.of(SqlType.TIMESTAMPTZ), SqlType.I64,
                (ctx, args) -> i64(ctx.timeZoneOffset(args.getFirst().asTimestamp())))
                .volatility(name.equals("zone_offset") ? HostFunction.Volatility.STABLE : HostFunction.Volatility.IMMUTABLE)
                .component(componentOf(name, a("timestamptz")), 0).crossCore(true));
        }
        b.registerFunction(HostFunction.contextual("sized_len", List.of(SqlType.TEXT), SqlType.I64, (ctx, args) -> {
            int bytes = utf8Length(args.getFirst().asText()); ctx.charge(bytes); return i64(bytes);
        }).volatility(HostFunction.Volatility.IMMUTABLE).component(componentOf("sized_len", a("text")), 0).crossCore(true));
        b.registerFunction(HostFunction.scalar("ord_near", List.of(ord64.type(), ord64.type()), SqlType.BOOLEAN, args -> {
            long x = args.getFirst().hostInt(), y = args.getLast().hostInt();
            return SqlValue.ofBoolean(x == y || x < y && x + 1 == y || y < x && y + 1 == x);
        }).volatility(HostFunction.Volatility.IMMUTABLE).component(componentOf("ord_near", a("ord64","ord64")), 0).crossCore(true));
        b.registerOperator("##", "ord_near", "ord64", "ord64", "##", "match");
        b.registerFunction(HostFunction.scalar("ord_heavy", List.of(ord64.type()), SqlType.I64, args -> i64(args.getFirst().hostInt()))
            .volatility(HostFunction.Volatility.IMMUTABLE).cost(25).plannerFacts(false, true).component(componentOf("ord_heavy", a("ord64")), 0).crossCore(true));
        HostAggregate.Step sum = (state, args) -> i64(ordSum(state.asInteger(), args.getFirst().asInteger()));
        HostAggregate.Step count = (state, args) -> i64(state.asInteger() + 1);
        HostAggregate.Step subtract = (state, args) -> i64(state.asInteger() - args.getFirst().asInteger());
        b.registerAggregate(row("win_sum", a("i64"), "i64", "i64", sum)
            .moving(row("win_sum", a("i64"), "i64", "i64", sum), (state, args) ->
                args.getFirst().asInteger() == 3 ? SqlValue.nullValue(SqlType.I64) : subtract.step(state, args)));
        b.registerAggregate(row("count_rows", a(), "i64", "i64", count).initial(i64(0))
            .moving(row("count_rows", a(), "i64", "i64", count).initial(i64(0)), (state,args) -> i64(state.asInteger() - 1)));
        b.registerCompatibleAggregate("collect", type -> {
            var array = SqlType.array(type);
            return HostAggregate.of("collect", List.of(type), array, array, (state,args) -> {
                var items = new ArrayList<SqlValue>();
                if (!state.isNull()) items.addAll(state.asArray().elements());
                items.add(args.getFirst()); return SqlValue.ofArray(array, org.jed.SqlArray.vector(items));
            }).strict(false).keepsInputs(true).orderDependent().component(COMPONENT_ID, 0);
        });
        b.registerAggregate(row("coll_of", a("text"), "text", "text", (state,args) -> state)
            .collationFinal((state,collation) -> SqlValue.ofText(collation)));
        b.registerAggregate(row("coll_of_imm", a("text"), "text", "text", (state,args) -> state)
            .collationFinal((state,collation) -> { throw new SqlException("38004", "immutable aggregate cannot read collation"); }));
        b.registerAggregate(row("null_moving", a("i64"), "i64", "i64", sum)
            .moving(row("null_moving", a("i64"), "i64", "i64", (state,args) -> args.getFirst().asInteger() < 0
                ? SqlValue.nullValue(SqlType.I64) : sum.step(state,args)), subtract));
        b.registerAggregate(HostAggregate.of("nn_count", List.of(SqlType.I64), SqlType.I64, SqlType.I64,
            (state, args) -> i64(state.asInteger() + 1)).initial(i64(0)).strict(false).component(COMPONENT_ID, 0));
        engine(b, "ord_plus", "int64_add", "ord64", "ord64", "ord64");
        engine(b, "ord_minus", "int64_sub", "ord64", "ord64", "ord64");
        engine(b, "ord_quot", "int64_div", "ord64", "ord64", "ord64");
        engine(b, "ord_negate", "int64_neg", "ord64", "ord64");
        engine(b, "ord_magnitude", "int64_abs", "ord64", "ord64");
        engine(b, "ord16_plus", "int16_add", "ord16", "ord16", "ord16");
        engine(b, "i64_plus", "int64_add", "i64", "i64", "i64");
        engine(b, "ord_from_sum", "int64_add", "ord64", "i64", "i64");
        engine(b, "shout", "text_upper", "text", "text");
        engine(b, "glue", "text_concat", "text", "text", "text");
        engine(b, "clip", "text_btrim", "text", "text");
        engine(b, "ord_plus_restated", "int64_add", "ord64", "ord64", "ord64");
        engine(b, "magnitude", "float_abs", "f32", "f32");
        engine(b, "magnitude", "float_abs", "f64", "f64");
        engine(b, "ord_sum", "int64_add", "ord64", "ord64", "ord64");
        b.registerOperator("+", "ord_plus", "ord64", "ord64", "+");
        b.registerOperator("+", "ord16_plus", "ord16", "ord16", "+");
        b.registerOperator("/", "ord_quot", "ord64", "ord64");
        b.registerCast("i64", "ord64", "ord64", "assignment");
        b.registerCast("ord64", "i64", "ord_value", "explicit");
        b.registerCast("label", "text", "label_text", "implicit");
        b.registerOperator("+", "ord_add", "ord64", "i64");
        b.registerOperator("<->", "ord_distance", "ord64", "ord64");
        b.registerOperator("^", "ord_distance", "ord64", "ord64");
        b.registerOperator("-", "ord_minus", "ord64", "ord64");
        b.registerPrefixOperator("-", "ord_neg", "ord64");
        b.registerPrefixOperator("~", "hex_not", "hex8");
        b.registerPrefixOperator("~", "flag_isnt", "flag");
        b.registerPrefixOperator("!!", "flag_is", "flag");
        b.registerCast("i64", "step64", "step64", "assignment");
        b.registerCast("step64", "i64", "step_value", "explicit");
        b.registerCast("bool", "flag", "flag", "assignment");
        b.registerCast("flag", "bool", "flag_value", "explicit");
        b.registerKernelCast("wide16", "wide32", "int16_to_int32", "implicit", 1);
        b.registerKernelCast("wide32", "wide64", "int32_to_int64", "implicit", 1);
        b.registerKernelCast("wide16", "wide64", "int16_to_int64", "implicit", 2);
        b.registerKernelCast("wide64", "wide16", "int64_to_int16", "assignment", 10);
        b.registerKernelCast("twin16", "i32", "int16_to_int32", "implicit", 10);
        b.registerKernelCast("twin16", "i64", "int16_to_int64", "implicit", 10);
        for (LaneFunction f : laneFunctions()) {
            b.registerFunction(HostFunction.lane(f.name, typesOf(f.args), typeOf(f.result), f.kernel)
                .volatility(HostFunction.Volatility.IMMUTABLE)
                .crossCore(true)
                .component(componentOf(f.name, f.args), 0));
        }
        for (HostAggregate agg : aggregates()) b.registerAggregate(agg);
        b.registerEngineAggregate("ksum", List.of("ord64"), "int64_sum");
        b.registerEngineAggregate("kspread", List.of("ord64"), "integer_var_pop");
        b.registerEngineAggregate("kcount", List.of(), "star_count");
        b.registerEngineAggregate("kcount", List.of("any"), "any_count");
        b.registerEngineAggregate("kmin", List.of("anyelement"), "any_min");
        b.registerEngineAggregate("kgather", List.of("anyelement"), "any_array_agg");
        b.registerEngineAggregate("kglue", List.of("text", "text"), "text_string_agg");
        b.registerCast("i64", "band64", "band64", "assignment");
        for (String symbol : List.of("~=", "~", "~~")) b.registerOperator(symbol, "band_has", "band64", "i64");
        b.registerOperator("~#", "band_or_null", "band64", "i64");
        b.registerOperator("~%", "band_volatile", "i64", "band64");
        b.registerOperator("<^>", "band_distance", "band64", "band64", "<^>");
        b.registerOperator("<#>", "band_nullable_distance", "band64", "band64", "<#>");
        var equality = new HostGistOpclass.Operator("=", "band64");
        var strategies = new ArrayList<HostGistOpclass.Operator>();
        strategies.add(equality);
        for (String symbol : List.of("~=", "~", "~~", "~#")) strategies.add(new HostGistOpclass.Operator(symbol, "i64"));
        HostGistOpclass.Prepare near = (position, values) -> {
            double q = values.getFirst().hostInt(), r = values.getLast().asFloat();
            return bound -> {
                var bytes = ByteBuffer.wrap(bound);
                double lo = bytes.getLong() ^ Long.MIN_VALUE, hi = bytes.getLong() ^ Long.MIN_VALUE;
                return lo - q <= r + 1 && q - hi <= r + 1;
            };
        };
        HostGistOpclass.Distance distance = value -> {
            double q = value.hostInt();
            return bound -> {
                var bytes = ByteBuffer.wrap(bound);
                double lo = bytes.getLong() ^ Long.MIN_VALUE, hi = bytes.getLong() ^ Long.MIN_VALUE;
                return Math.max(0, Math.max(lo - q, q - hi));
            };
        };
        b.registerGistOpclass("band64", new HostGistOpclass("band_ops", strategies,
            key -> ByteBuffer.allocate(16).put(key).put(key).array(),
            (left, right) -> ByteBuffer.allocate(16)
                .put(Arrays.compareUnsigned(left, 0, 8, right, 0, 8) <= 0 ? left : right, 0, 8)
                .put(Arrays.compareUnsigned(left, 8, 16, right, 8, 16) >= 0 ? left : right, 8, 8).array(),
            (bound, symbol, value) -> {
                var bytes = ByteBuffer.wrap(bound);
                long lo = bytes.getLong() ^ Long.MIN_VALUE, hi = bytes.getLong() ^ Long.MIN_VALUE;
                if (symbol.equals("=")) return lo <= value.hostInt() && value.hostInt() <= hi;
                return Math.floorDiv(lo, 10) <= value.asInteger() && value.asInteger() <= Math.floorDiv(hi, 10);
            }, true).predicates(
                new HostGistOpclass.Predicate("band_near", List.of("band64", "band64", "f64"), 0, near),
                new HostGistOpclass.Predicate("band_near", List.of("band64", "band64", "f64"), 1, near),
                new HostGistOpclass.Predicate("band_lt", List.of("band64", "band64"), 0, (position, values) ->
                    bound -> (ByteBuffer.wrap(bound).getLong() ^ Long.MIN_VALUE) < values.getFirst().hostInt()))
              .orderings(new HostGistOpclass.Ordering("<^>", "band64", distance),
                         new HostGistOpclass.Ordering("<#>", "band64", distance)));
        b.registerGistOpclass("band64", new HostGistOpclass("band_eq_ops", List.of(equality),
            key -> ByteBuffer.allocate(9).put((byte)1).put(key).array(),
            (left, right) -> new byte[]{0},
            (bound, symbol, value) -> bound[0] == 0 || (ByteBuffer.wrap(bound).getLong(1) ^ Long.MIN_VALUE) == value.hostInt())
                .orderings(new HostGistOpclass.Ordering("<^>", "band64", value -> null)));
    }
}
