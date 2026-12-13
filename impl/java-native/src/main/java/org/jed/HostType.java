package org.jed;

import java.util.Arrays;
import java.util.List;
import java.util.Objects;

/**
 * A host-registered scalar type (host-types.md §2): a name, an input and output, an identity, and a
 * layout class (§2.1) that fixes its bytes. Configure it with the {@code with…} methods before
 * registering it on an {@link Environment.Builder}; a registered type must not change.
 */
public final class HostType {
    /** A layout class a host type may claim (layout_classes.toml rows with host = true). */
    public record HostClass(String id, int width) {
        public static HostClass varbytes() { return new HostClass("varbytes", 0); }
        public static HostClass bool() { return new HostClass("bool", 1); }
        public static HostClass int16() { return new HostClass("int16", 2); }
        public static HostClass int32() { return new HostClass("int32", 4); }
        public static HostClass int64() { return new HostClass("int64", 8); }
        public static HostClass bytes(int n) { return new HostClass("bytes", n); }
        public boolean integer() { return id.equals("int16") || id.equals("int32") || id.equals("int64"); }
        public boolean isBytes() { return id.equals("bytes"); }
        public boolean isVarbytes() { return id.equals("varbytes"); }
        public boolean isBool() { return id.equals("bool"); }
        /** A bytes-lane class: varbytes or bytes(n). */
        public boolean bytesLane() { return isBytes() || isVarbytes(); }
        public int code() {
            for (var c : LayoutCatalog.CLASSES) if (c.id().equals(id)) return c.code();
            throw new IllegalStateException("unknown layout class " + id);
        }
        /** The fixed body width: 0 for varbytes. */
        public int fixedWidth() { return isVarbytes() ? 0 : width; }
        long min() { return id.equals("int16") ? Short.MIN_VALUE : id.equals("int32") ? Integer.MIN_VALUE : Long.MIN_VALUE; }
        long max() { return id.equals("int16") ? Short.MAX_VALUE : id.equals("int32") ? Integer.MAX_VALUE : Long.MAX_VALUE; }
        @Override public String toString() { return isBytes() ? "bytes(" + width + ")" : id; }
    }

    @FunctionalInterface public interface BytesInput { byte[] parse(String text); }
    @FunctionalInterface public interface BytesOutput { String render(byte[] body); }
    @FunctionalInterface public interface IntInput { long parse(String text); }
    @FunctionalInterface public interface IntOutput { String render(long value); }
    @FunctionalInterface public interface BoolInput { boolean parse(String text); }
    @FunctionalInterface public interface BoolOutput { String render(boolean value); }
    @FunctionalInterface public interface Key { byte[] key(byte[] body); }
    @FunctionalInterface public interface TextTypmodIn { int apply(List<String> modifiers); }
    @FunctionalInterface public interface TypmodIntInput { long parse(String text, int typmod); }
    @FunctionalInterface public interface SessionIntInput { long parse(InputContext context, String text); }
    public static final class InputContext {
        private CostMeter meter;
        private boolean closed;
        private InputContext(CostMeter meter) { this.meter = meter; }
        private CostMeter session() {
            if (closed) throw new SqlException("38004", "host input context closed");
            if (meter == null || meter.immutableInput()) throw new SqlException("42P17", "host input reads the session");
            return meter;
        }
        public long transactionTime() { return session().transactionTime(); }
        public int timeZoneOffset(long micros) {
            var m = session(); m.charge(Costs.TIMEZONE); m.guard(); return m.zone().offsetAt(micros).seconds();
        }
        public String collation() { session(); return "C"; }
        private void close() { closed = true; meter = null; }
    }
    @FunctionalInterface public interface TypmodIn { int apply(long[] modifiers); }
    @FunctionalInterface public interface TypmodOut { String render(int typmod); }
    @FunctionalInterface public interface BytesApply { byte[] apply(byte[] body, int typmod, boolean explicit); }
    @FunctionalInterface public interface IntApply { long apply(long value, int typmod, boolean explicit); }
    @FunctionalInterface public interface ClassRule { HostClass classOf(int typmod); }

    /** §2.3's kinds. */
    public enum Comparison { CLASS, CUSTOM_KEY, NONE }

    private final String name, componentId;
    private final HostClass hostClass;
    private SqlType codec;
    private java.util.function.UnaryOperator<String> decodeText, encodeText;
    SqlType codec() { return codec; }
    private final BytesInput bytesInput; private final BytesOutput bytesOutput;
    private final IntInput intInput; private final IntOutput intOutput;
    private final BoolInput boolInput; private final BoolOutput boolOutput;
    private long version;
    private Key key;
    private boolean notComparable;
    private char category = 'U';
    private boolean preferred;
    private TextTypmodIn textTypmod; private TypmodIntInput inputWithTypmod; private SessionIntInput sessionInput;
    private TypmodIn typmodIn; private TypmodOut typmodOut; private BytesApply bytesApply; private IntApply intApply;
    private ClassRule classRule;
    private String error;
    private volatile SqlType type;
    /** A process-local identity for scratch files (spilled rows name their host types by it). */
    final int serial = SERIALS.incrementAndGet();
    private static final java.util.concurrent.atomic.AtomicInteger SERIALS = new java.util.concurrent.atomic.AtomicInteger();
    private static final java.util.Map<Integer, java.lang.ref.WeakReference<HostType>> BY_SERIAL = new java.util.concurrent.ConcurrentHashMap<>();
    static HostType bySerial(int serial) { var ref = BY_SERIAL.get(serial); return ref == null ? null : ref.get(); }
    { BY_SERIAL.put(serial, new java.lang.ref.WeakReference<>(this)); }
    /** For a placeholder of a file's unavailable entry (host-types.md §9): its recorded identity and why. */
    TypeDirectory.Identity unavailable;
    List<TypeDirectory.Pair> unavailablePairs;
    String unavailableReason;
    static HostClass classOf(int code, int width) {
        for (var lc : LayoutCatalog.CLASSES) if (lc.code() == code) return new HostClass(lc.id(), lc.id().equals("bytes") ? width : switch (lc.id()) { case "int16" -> 2; case "int32", "float32" -> 4; case "int64", "float64" -> 8; case "interval" -> 16; case "bool" -> 1; default -> 0; });
        return null;
    }
    static HostType unavailable(TypeDirectory.Identity identity, List<TypeDirectory.Pair> pairs, String reason) {
        HostClass c = classOf(identity.classCode(), identity.width());
        HostType t = new HostType(identity.name(), identity.component(), c, null, null, null, null, null, null);
        t.codec = switch (c.id()) {
            case "float32" -> SqlType.F32;
            case "float64" -> SqlType.F64;
            case "decimal" -> SqlType.DECIMAL;
            case "interval" -> SqlType.INTERVAL;
            case "jsonb" -> SqlType.JSONB;
            default -> null;
        };
        t.unavailable = identity; t.unavailablePairs = List.copyOf(pairs); t.unavailableReason = reason; t.registered = true;
        return t;
    }
    /** XX002 for any use of an unavailable type. */
    void requireAvailable() { if (unavailable != null) throw new SqlException("XX002", "type \"" + name + "\" is not available: " + unavailableReason); }
    // Registration state (set by the builder).
    HostGistOpclass gist;
    HostGinOpclass gin;
    final java.util.Map<String, HostGistOpclass> gistClasses = new java.util.HashMap<>();
    boolean registered;
    /** The registry this type was registered into: its casts reach unification and runtime conversion. */
    HostRegistry registry;

    private HostType(String name, String componentId, HostClass hostClass, BytesInput bi, BytesOutput bo, IntInput ii, IntOutput io, BoolInput bli, BoolOutput blo) {
        this.name = Objects.requireNonNull(name); this.componentId = Objects.requireNonNull(componentId); this.hostClass = hostClass;
        bytesInput = bi; bytesOutput = bo; intInput = ii; intOutput = io; boolInput = bli; boolOutput = blo;
    }
    /** A host type sharing an engine codec, storage class and any precision modifiers. */
    public static HostType codec(String name, String componentId, SqlType codec) {
        return codec(name, componentId, codec, java.util.function.UnaryOperator.identity(), java.util.function.UnaryOperator.identity());
    }
    public static HostType codec(String name, String componentId, SqlType codec,
                                 java.util.function.UnaryOperator<String> decode, java.util.function.UnaryOperator<String> encode) {
        if (!codec.equals(codec.withoutModifiers()) || !switch (codec.kind()) {
            case F32, F64, DECIMAL, INTERVAL, JSONB, DATE, TIME, TIMESTAMP, TIMESTAMPTZ, BYTEA -> true;
            default -> false;
        }) throw new SqlException("22023", "unsupported engine codec");
        var layout = TypeDirectory.preloaded(TypeDirectory.name(codec));
        HostType host = new HostType(name, componentId, classOf(layout.classCode(), layout.width()), null, null, null, null, null, null);
        host.codec = codec; host.decodeText = Objects.requireNonNull(decode); host.encodeText = Objects.requireNonNull(encode);
        return host;
    }
    boolean decimalTypmod() { return unavailable == null ? codec == SqlType.DECIMAL : (unavailable.flags() & TypeDirectory.FLAG_DECIMAL_TYPMOD) != 0; }
    private boolean codecTypmod() {
        return codec == SqlType.DECIMAL || codec == SqlType.INTERVAL || codec == SqlType.TIME || codec == SqlType.TIMESTAMP || codec == SqlType.TIMESTAMPTZ;
    }
    /** A {@code varbytes} type. */
    public static HostType of(String name, String componentId, BytesInput input, BytesOutput output) {
        return new HostType(name, componentId, HostClass.varbytes(), Objects.requireNonNull(input), Objects.requireNonNull(output), null, null, null, null);
    }
    /** A {@code bytes(n)} type. */
    public static HostType bytes(String name, String componentId, int width, BytesInput input, BytesOutput output) {
        HostType t = new HostType(name, componentId, HostClass.bytes(width), Objects.requireNonNull(input), Objects.requireNonNull(output), null, null, null, null);
        if (width < 1 || width > 255) t.error = "host type " + name + ": a bytes(n) width must be between 1 and 255";
        return t;
    }
    /** An integer type of class int16, int32 or int64. */
    public static HostType integer(String name, String componentId, HostClass hostClass, IntInput input, IntOutput output) {
        if (!hostClass.integer()) throw new SqlException("22023", "host type " + name + ": not an integer class");
        return new HostType(name, componentId, hostClass, null, null, Objects.requireNonNull(input), Objects.requireNonNull(output), null, null);
    }
    /** A {@code bool}-class type. */
    public static HostType bool(String name, String componentId, BoolInput input, BoolOutput output) {
        return new HostType(name, componentId, HostClass.bool(), null, null, null, null, Objects.requireNonNull(input), Objects.requireNonNull(output));
    }
    private void mutable() { if (registered) throw new IllegalStateException("host type " + name + " is already registered"); }
    public HostType withVersion(long v) { mutable(); if (v < 0 || v > 0xFFFF_FFFFL) throw new SqlException("22023", "host type version out of range"); version = v; return this; }
    public HostType withKey(Key k) { mutable(); key = Objects.requireNonNull(k); return this; }
    public HostType notComparable() { mutable(); notComparable = true; return this; }
    public HostType withCategory(char c) { mutable(); category = c; return this; }
    public HostType preferred() { mutable(); preferred = true; return this; }
    public HostType withTypmod(TypmodIn in, TypmodOut out, BytesApply apply) {
        mutable();
        if (!hostClass.bytesLane()) error = "host type " + name + ": an integer-class type takes the integer typmod form";
        typmodIn = in; typmodOut = out; bytesApply = apply; return this;
    }
    public HostType withTextTypmod(TextTypmodIn in, TypmodOut out, BytesApply apply) {
        mutable(); textTypmod = Objects.requireNonNull(in);
        return withTypmod(values -> in.apply(java.util.Arrays.stream(values).mapToObj(Long::toString).toList()), out, apply);
    }
    public HostType withIntTypmodInput(TypmodIntInput reader) {
        mutable(); inputWithTypmod = Objects.requireNonNull(reader); return this;
    }
    public HostType withSessionIntInput(SessionIntInput reader) {
        mutable(); sessionInput = Objects.requireNonNull(reader); return this;
    }
    boolean readsTypmod() { return inputWithTypmod != null; }
    boolean readsSession() { return sessionInput != null; }
    public HostType withIntTypmod(TypmodIn in, TypmodOut out, IntApply apply) {
        mutable();
        if (!hostClass.integer()) error = "host type " + name + ": a bytes-class type takes the bytes typmod form";
        typmodIn = in; typmodOut = out; intApply = apply; return this;
    }
    public HostType withClassRule(ClassRule rule) { mutable(); classRule = Objects.requireNonNull(rule); return this; }

    public String name() { return name; }
    public String componentId() { return componentId; }
    public long version() { return version; }
    public HostClass hostClass() { return hostClass; }
    public char category() { return category; }
    public boolean isPreferred() { return preferred; }
    public Comparison comparison() { return notComparable ? Comparison.NONE : key != null ? Comparison.CUSTOM_KEY : Comparison.CLASS; }
    public boolean hasTypmod() { return typmodIn != null || codecTypmod(); }
    public boolean hasClassRule() { return classRule != null; }
    public boolean hasGist() { return gist != null; }
    HostGistOpclass gistOpclass() { return gist; }

    /** The type without a typmod. */
    public SqlType type() {
        SqlType t = type;
        if (t == null) type = t = SqlType.host(this, -1);
        return t;
    }

    /** A value of this type from its body (a bytes-lane type). */
    public SqlValue value(byte[] body) { return SqlValue.ofHostBytes(type(), body); }
    /** A value of this integer-class type. */
    public SqlValue intValue(long value) { return SqlValue.ofHostInt(type(), value); }
    /** A value of this bool-class type. */
    public SqlValue boolValue(boolean value) { return SqlValue.ofHostBool(type(), value); }

    // ---- registration checks -------------------------------------------------------------------

    void validate() {
        if (!lowercaseIdentifier(name)) throw new SqlException("42602", "invalid host type name: " + name);
        if (name.equals("record") || builtinName(name)) throw new SqlException("42710", "type \"" + name + "\" already exists");
        if (componentId.isEmpty()) throw new SqlException("22023", "host type " + name + ": an empty component id");
        if (error != null) throw new SqlException("22023", error);
        if (category < 0x20 || category > 0x7E) throw new SqlException("22023", "host type " + name + ": invalid category");
        if (inputWithTypmod != null && (intInput == null || typmodIn == null) || sessionInput != null && intInput == null)
            throw new SqlException("22023", "invalid input callback");
        if (hostClass.isBool() && typmodIn != null) throw new SqlException("22023", "host type " + name + ": a bool class takes no type modifier");
        if ((key != null || notComparable) && !hostClass.isVarbytes()) throw new SqlException("22023", "host type " + name + ": a custom key or a non-comparable type needs the varbytes class");
        if (key != null && notComparable) throw new SqlException("22023", "host type " + name + ": a custom key and not comparable together");
        if (typmodIn != null && (typmodOut == null || bytesApply == null && intApply == null)) throw new SqlException("22023", "host type " + name + ": a type modifier needs three functions");
        if (classRule != null) {
            if (typmodIn == null) throw new SqlException("22023", "host type " + name + ": a class rule needs a type modifier");
            if (key != null || notComparable) throw new SqlException("22023", "host type " + name + ": a class rule needs the class's own equality, order and key");
        }
    }
    static boolean lowercaseIdentifier(String name) {
        byte[] bytes = SqlText.encode(name);
        if (bytes.length == 0 || bytes.length > 63) return false;
        for (int i = 0; i < bytes.length; i++) {
            int c = bytes[i] & 255;
            boolean letter = c >= 'a' && c <= 'z' || c == '_', digit = c >= '0' && c <= '9';
            if (!letter && !(i > 0 && digit)) return false;
        }
        return true;
    }
    static boolean builtinName(String name) {
        for (var fact : ScalarCatalog.FACTS) if (fact.aliases().contains(name) || fact.id().equals(name)) return true;
        for (var fact : RangeCatalog.FACTS) if (fact.aliases().contains(name)) return true;
        return List_BUILTIN_EXTRA.contains(name);
    }
    private static final java.util.Set<String> List_BUILTIN_EXTRA = java.util.Set.of("varchar", "character varying", "char", "character", "numeric", "dec", "int", "integer", "bigint", "smallint", "int2", "int4", "int8", "bool", "real", "float4", "float8", "float", "double precision", "string", "nchar");

    // ---- calls into host code ------------------------------------------------------------------

    /** The class a use with {@code typmod} stores in (§2.5 class rule); 22023 for a class the rule may not name. */
    HostClass useClass(int typmod) {
        // An unavailable placeholder keeps each use's recorded class (format v73 pairs, host-types.md §9).
        if (typmod >= 0 && unavailablePairs != null) for (TypeDirectory.Pair pair : unavailablePairs) if (pair.typmod() == typmod) return classOf(pair.classCode(), pair.width());
        if (typmod < 0 || classRule == null) return hostClass;
        HostClass c;
        try { c = classRule.classOf(typmod); } catch (RuntimeException failure) { c = null; }
        boolean ok = c != null && (hostClass.integer() ? c.integer() : c.isVarbytes() || c.isBytes() && c.width() >= 1 && c.width() <= 255);
        if (!ok) throw new SqlException("22023", "class rule for type " + name + " returned class " + (c == null ? "none" : c.toString()));
        return c;
    }
    /** The type's input: a value in its registered lane form, checked against the use's class. */
    SqlValue input(String text, SqlType use, CostMeter meter) {
        requireAvailable();
        SqlValue result;
        try {
            if (codec != null) return SqlValue.fromCodec(use, SqlCasts.cast(SqlValue.ofText(decodeText.apply(text)), codec, meter));
            if (bytesInput != null) { byte[] b = bytesInput.parse(text); if (b == null) throw new IllegalStateException(); result = SqlValue.ofHostBytes(use, b); }
            else if (inputWithTypmod != null && use.hostTypmod() >= 0) result = SqlValue.ofHostIntUnchecked(use, inputWithTypmod.parse(text, use.hostTypmod()));
            else if (sessionInput != null) {
                var context = new InputContext(meter);
                try { result = SqlValue.ofHostIntUnchecked(use, sessionInput.parse(context, text)); }
                finally { context.close(); }
            }
            else if (intInput != null) result = SqlValue.ofHostIntUnchecked(use, intInput.parse(text));
            else result = SqlValue.ofHostBool(use, boolInput.parse(text));
        } catch (SqlException failure) { throw failure; }
        catch (RuntimeException failure) { throw new SqlException("22P02", "invalid input syntax for type " + name + ": \"" + text + "\""); }
        return checkClass(result, hostClass);
    }
    String output(SqlValue value) {
        requireAvailable();
        if (codec != null) return encodeText.apply(value.codecValue().toString());
        if (bytesOutput != null) return bytesOutput.render(value.hostBodyUnsafe());
        if (intOutput != null) return intOutput.render(value.hostInt());
        return boolOutput.render(value.hostBool());
    }
    /** The bytes jed compares, hashes and keys: the custom key or the body. */
    byte[] compareBytes(byte[] body) { return key == null ? body : key.key(body); }
    /** A value checked against a class: the range of an integer class, the width of bytes(n). */
    SqlValue checkClass(SqlValue value, HostClass c) {
        if (value.isNull()) return value;
        if (c.integer()) {
            long v = value.hostInt();
            if (v < c.min() || v > c.max()) throw new SqlException("22003", "value out of range for type " + name);
        } else if (c.isBytes()) {
            int n = value.hostBodyUnsafe().length;
            if (n != c.width()) throw new SqlException("22000", "a value of host type " + name + " must be " + c.width() + " bytes, not " + n);
        }
        return value;
    }
    int typmodIn(List<String> parts) {
        if (textTypmod != null) {
            int result = textTypmod.apply(parts);
            if (result < 0) throw new SqlException("22023", "invalid host type modifier");
            useClass(result); return result;
        }
        try { return typmodIn(parts.stream().mapToLong(Long::parseLong).toArray()); }
        catch (NumberFormatException invalid) { throw new SqlException("42601", "expected integer type modifier"); }
    }
    int typmodIn(long[] modifiers) {
        if (codecTypmod()) {
            if (modifiers.length != 1 && !(codec == SqlType.DECIMAL && modifiers.length == 2)) throw new SqlException("42601", "invalid type modifiers");
            if (codec == SqlType.DECIMAL) return TypeDirectory.typmod(SqlType.decimal((int)modifiers[0], modifiers.length == 2 ? (int)modifiers[1] : 0));
            if (modifiers[0] < 0) throw new SqlException("42601", "negative precision");
            return (int)Math.min(6, modifiers[0]);
        }
        int result;
        try { result = typmodIn.apply(modifiers.clone()); }
        catch (SqlException failure) { throw failure; }
        catch (RuntimeException failure) { throw new SqlException("22023", "invalid type modifier for type " + name); }
        if (result < 0) throw new SqlException("22023", "typmod_in for type " + name + " returned a negative typmod");
        useClass(result);
        return result;
    }
    String typmodOut(int typmod) {
        if (decimalTypmod()) return "(" + (typmod >>> 16) + "," + (short)typmod + ")";
        if (codecTypmod() || unavailable != null) return "(" + typmod + ")";
        return typmodOut.render(typmod);
    }
    /** typmod_apply: the value coerced to a use's typmod, checked against the use's class. */
    SqlValue applyTypmod(SqlValue value, SqlType use, boolean explicit) {
        int typmod = use.hostTypmod();
        if (!value.isNull() && typmod >= 0 && codecTypmod())
            return SqlValue.fromCodec(use, SqlCasts.cast(value.codecValue(), TypeDirectory.unpack(TypeDirectory.name(codec), typmod)));
        if (value.isNull() || typmod < 0 || typmodIn == null) return value.isNull() ? SqlValue.nullValue(use) : value.relabelHost(use);
        SqlValue result;
        try {
            if (bytesApply != null) { byte[] b = bytesApply.apply(value.hostBodyUnsafe().clone(), typmod, explicit); if (b == null) throw new IllegalStateException(); result = SqlValue.ofHostBytes(use, b); }
            else result = SqlValue.ofHostIntUnchecked(use, intApply.apply(value.hostInt(), typmod, explicit));
        } catch (SqlException failure) { throw failure; }
        catch (RuntimeException failure) { throw new SqlException("38000", "host type " + name + " typmod_apply failed: " + failure.getMessage()); }
        return checkClass(result, useClass(typmod));
    }

    @Override public String toString() { return name; }
    @Override public boolean equals(Object o) { return o instanceof HostType h && h.name.equals(name); }
    @Override public int hashCode() { return name.hashCode(); }
    static boolean sameBytes(byte[] a, byte[] b) { return Arrays.equals(a, b); }
}
