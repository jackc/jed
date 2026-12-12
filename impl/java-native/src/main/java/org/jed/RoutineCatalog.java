package org.jed;

import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import static org.jed.Encoding.corrupt;

/** Declarative catalog groups 11–14 (format.md v76–82). Resolve kernels only when binding a call. */
final class RoutineCatalog {
    private RoutineCatalog() {}
    static final int FUNCTION = 11, OPERATOR = 12, AGGREGATE = 13, CAST = 14;
    sealed interface Definition permits Function, Operator, Aggregate, Cast {
        int group();
        String key();
        void encode(Encoding.Sink out);
    }
    record Parameter(String name, String type, String defaultText, boolean variadic) { }
    record Field(String name, String type) { }
    record Function(String name, List<Parameter> parameters, String result, int returns, List<Field> fields,
                    String kernel, long version) implements Definition {
        Function { parameters = List.copyOf(parameters); fields = List.copyOf(fields); }
        public int group() { return FUNCTION; }
        public String key() { return signature(name, parameters.stream().map(Parameter::type).toList()); }
        public void encode(Encoding.Sink out) {
            put(out, name); out.u16(parameters.size());
            for (var p : parameters) {
                out.u8((p.variadic ? 1 : 0) | (p.name == null ? 0 : 2) | (p.defaultText == null ? 0 : 4));
                if (p.name != null) put(out, p.name);
                put(out, p.type);
                if (p.defaultText != null) put(out, p.defaultText);
            }
            put(out, result); out.u8(returns);
            if (returns == 2) {
                out.u16(fields.size());
                for (var field : fields) { put(out, field.name); put(out, field.type); }
            }
            put(out, kernel); out.unsigned(version, 4);
        }
    }
    record Operator(String symbol, String left, String right, String function, String commutator,
                    String negator, int restrict) implements Definition {
        public int group() { return OPERATOR; }
        public String key() { return signature(symbol, List.of(left, right)); }
        public void encode(Encoding.Sink out) {
            put(out, symbol); put(out, left); put(out, right); put(out, function); put(out, commutator); put(out, negator);
            out.u8(restrict);
        }
    }
    record Aggregate(String name, List<String> args, String step, String state, String finish, int flags,
                     String kernel, String initial, String movingStep, String inverse, String movingState,
                     String movingFinish, String movingInitial, String combine, int direct) implements Definition {
        Aggregate { args = List.copyOf(args); }
        public int group() { return AGGREGATE; }
        public String key() { return signature(name, args); }
        public void encode(Encoding.Sink out) {
            put(out, name); out.u16(args.size());
            for (var arg : args) put(out, arg);
            put(out, step); put(out, state); put(out, finish); out.u8(flags);
            if (kernel != null) { put(out, kernel); return; }
            if (initial != null) longText(out, initial);
            if (movingStep != null) { put(out, movingStep); put(out, inverse); put(out, movingState); put(out, movingFinish); }
            if (movingInitial != null) longText(out, movingInitial);
            if (combine != null) put(out, combine);
            if (direct >= 0) out.u16(direct);
        }
    }
    record Cast(String source, String target, String function, int context) implements Definition {
        public int group() { return CAST; }
        public String key() { return source + "," + target; }
        public void encode(Encoding.Sink out) { put(out, source); put(out, target); put(out, function); out.u8(context); }
    }
    static String signature(String name, List<String> types) { return name + "(" + String.join(",", types) + ")"; }
    private static void put(Encoding.Sink out, String value) { out.sized(SqlText.encode(value)); }
    private static void longText(Encoding.Sink out, String value) {
        byte[] bytes = SqlText.encode(value); out.unsigned(bytes.length, 4); out.raw(bytes);
    }
    private static String text(Encoding.Reader in) { return SqlText.decode(in.sized()); }
    private static String longText(Encoding.Reader in) { return SqlText.decode(in.raw((int)in.unsigned(4))); }
    private static String required(Encoding.Reader in) {
        String name = text(in);
        if (name.isEmpty()) throw corrupt("empty routine identifier");
        return name;
    }
    private static String type(Encoding.Reader in, Map<String,SqlType> types) { return type(required(in), types); }
    private static String type(String spelling, Map<String,SqlType> types) {
        String name = spelling.endsWith("[]") ? spelling.substring(0, spelling.length()-2) : spelling;
        var environment = TypeDirectory.OPENING.get();
        if (types.containsKey(name) || environment != null && environment.hostType(name) != null
                || List.of("any", "anyelement", "anyarray", "anycompatible", "anycompatiblearray", "anyrange", "anyenum", "record").contains(name)) return spelling;
        try { SqlType.named(name); } catch (SqlException e) { throw corrupt("unknown type in routine signature"); }
        return spelling;
    }
    static Definition read(int group, String key, byte[] body, Map<String,SqlType> types) {
        Encoding.Reader in = new Encoding.Reader(body);
        Definition result;
        try {
            String name = required(in);
            result = switch (group) {
                case FUNCTION -> {
                    List<Parameter> params = new ArrayList<>();
                    for (int n = in.u16(); n > 0; n--) {
                        int flags = in.u8();
                        if (flags > 7) throw corrupt("invalid function parameter flags");
                        params.add(new Parameter((flags & 2) != 0 ? required(in) : null, type(in, types),
                            (flags & 4) != 0 ? required(in) : null, (flags & 1) != 0));
                    }
                    String output = text(in); int returns = in.u8();
                    if (returns > 3 || (returns == 2) != output.isEmpty()) throw corrupt("invalid function result");
                    List<Field> fields = new ArrayList<>();
                    if (returns == 2) {
                        for (int n = in.u16(); n > 0; n--) fields.add(new Field(required(in), type(in, types)));
                        if (fields.isEmpty()) throw corrupt("empty function result columns");
                    } else type(output, types);
                    yield new Function(name, params, output, returns, fields, required(in), in.unsigned(4));
                }
                case OPERATOR -> {
                    String left = text(in);
                    if (!left.isEmpty()) type(left, types);
                    var op = new Operator(name, left, type(in, types), required(in), text(in), text(in), in.u8());
                    if (op.restrict > 2) throw corrupt("invalid operator selectivity");
                    yield op;
                }
                case AGGREGATE -> aggregate(name, in, types);
                case CAST -> {
                    var cast = new Cast(type(name, types), type(in, types), required(in), in.u8());
                    if (cast.context > 2) throw corrupt("invalid cast context");
                    yield cast;
                }
                default -> throw corrupt("unknown routine group");
            };
        } catch (SqlException failure) {
            if (failure.sqlState().equals("XX001")) throw failure;
            throw corrupt("invalid routine definition");
        }
        in.end();
        if (!result.key().equals(key)) throw corrupt("routine signature differs from key");
        return result;
    }
    private static Aggregate aggregate(String name, Encoding.Reader in, Map<String,SqlType> types) {
        List<String> args = new ArrayList<>();
        for (int n = in.u16(); n > 0; n--) args.add(type(in, types));
        String step = text(in), state = text(in), finish = text(in);
        int flags = in.u8();
        boolean moving = (flags & 2) != 0, ordered = (flags & 16) != 0, kernel = (flags & 128) != 0;
        if (kernel ? flags != 128 || !step.isEmpty() || !state.isEmpty() || !finish.isEmpty()
                : step.isEmpty() || state.isEmpty() || !moving && (flags & 4) != 0 || !ordered && (flags & 32) != 0 || moving && ordered)
            throw corrupt("invalid aggregate definition");
        if (!kernel) type(state, types);
        var agg = new Aggregate(name, args, step, state, finish, flags, kernel ? required(in) : null,
            (flags & 1) != 0 ? longText(in) : null, moving ? required(in) : null, moving ? required(in) : null,
            moving ? type(in, types) : null, moving ? text(in) : null, (flags & 4) != 0 ? longText(in) : null,
            (flags & 8) != 0 ? required(in) : null, ordered ? in.u16() : -1);
        if (ordered && agg.direct >= args.size()) throw corrupt("missing aggregated input");
        if ((flags & 32) != 0) {
            int start = agg.direct - (args.size() - agg.direct);
            if (start < 0 || !args.subList(start, agg.direct).equals(args.subList(agg.direct, args.size())))
                throw corrupt("mismatched hypothetical input");
        }
        return agg;
    }
}
