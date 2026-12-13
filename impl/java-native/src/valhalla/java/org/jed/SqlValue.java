package org.jed;

import java.util.Arrays;
import java.util.Objects;

/** Typed value with an unboxed primitive payload. SQL NULL is explicit and retains its type. */
public final value class SqlValue {
    private final SqlType type;
    private final boolean isNull;
    private final long bits;
    private final Object payload;

    private SqlValue(SqlType type, boolean isNull, long bits, Object payload) {
        this.type = Objects.requireNonNull(type, "type");
        this.isNull = isNull;
        this.bits = bits;
        this.payload = payload;
    }

    public static SqlValue nullValue(SqlType type) { return new SqlValue(type, true, 0, null); }
    public static SqlValue ofBoolean(boolean value) { return new SqlValue(SqlType.BOOLEAN, false, value ? 1 : 0, null); }
    public static SqlValue ofInteger(SqlType type, long value) {
        if (!type.isInteger()) throw SqlException.typeMismatch("expected integer type");
        if (!type.contains(value)) throw SqlException.numericOverflow();
        return new SqlValue(type, false, value, null);
    }
    public static SqlValue ofInteger(long value) { return ofInteger(SqlType.I64, value); }
    public static SqlValue ofText(String value) { return new SqlValue(SqlType.TEXT, false, 0, SqlText.validate(value)); }
    public static SqlValue ofText(SqlType type, String value) {
        if (type.kind() != SqlType.Kind.TEXT) throw SqlException.typeMismatch("expected text type");
        SqlText.validate(value);
        if (type.maxLength() >= 0 && SqlText.length(value) > type.maxLength()) {
            throw new SqlException("22001", "value too long for " + type);
        }
        return new SqlValue(type, false, 0, value);
    }
    /** A bpchar value exactly as given (its padding kept); the typmod rules are the caller's (bpchar.md §3). */
    public static SqlValue ofBpcharStored(SqlType type, String value) {
        if (type.kind() != SqlType.Kind.BPCHAR) throw SqlException.typeMismatch("expected bpchar type");
        return new SqlValue(type, false, 0, SqlText.validate(value));
    }
    public static SqlValue ofDecimal(Decimal value) {
        return new SqlValue(SqlType.DECIMAL, false, 0, Objects.requireNonNull(value, "value").checked());
    }
    public static SqlValue ofDecimal(SqlType type, Decimal value) {
        if (type.kind() != SqlType.Kind.DECIMAL) throw SqlException.typeMismatch("expected decimal type");
        return new SqlValue(type, false, 0,
            type.precision() < 0 ? value.checked() : value.constrain(type.precision(), type.scale()));
    }
    public static SqlValue ofFloat(SqlType type, double value) {
        if (!type.isFloat()) throw SqlException.typeMismatch("expected float type");
        if (type.kind() == SqlType.Kind.F32) {
            float narrowed = (float) value;
            if (Double.isFinite(value) && (!Float.isFinite(narrowed) || (value != 0 && narrowed == 0))) {
                throw SqlException.numericOverflow();
            }
            value = narrowed;
        }
        return new SqlValue(type, false, Double.doubleToRawLongBits(value), null);
    }
    public static SqlValue ofBytes(byte[] value) {
        return new SqlValue(SqlType.BYTEA, false, 0, value.clone());
    }

    /** A host value of a bytes-lane class (varbytes, bytes(n)); the class's width is the caller's check. */
    public static SqlValue ofHostBytes(SqlType type, byte[] body) {
        if (type.kind() != SqlType.Kind.HOST || !type.hostType().hostClass().bytesLane()) throw new SqlException("22000", "a value of host type " + type.name() + " must be built from " + form(type));
        return new SqlValue(type, false, 0, Objects.requireNonNull(body, "body").clone());
    }
    /** A host value of an integer class, checked against the registered class's range. */
    public static SqlValue ofHostInt(SqlType type, long value) {
        SqlValue v = ofHostIntUnchecked(type, value);
        return type.hostType().checkClass(v, type.hostType().hostClass());
    }
    static SqlValue ofHostIntUnchecked(SqlType type, long value) {
        if (type.kind() != SqlType.Kind.HOST || !type.hostType().hostClass().integer()) throw new SqlException("22000", "a value of host type " + type.name() + " must be built from " + form(type));
        return new SqlValue(type, false, value, null);
    }
    public static SqlValue ofHostBool(SqlType type, boolean value) {
        if (type.kind() != SqlType.Kind.HOST || !type.hostType().hostClass().isBool()) throw new SqlException("22000", "a value of host type " + type.name() + " must be built from " + form(type));
        return new SqlValue(type, false, value ? 1 : 0, null);
    }
    private static String form(SqlType type) {
        if (type.kind() != SqlType.Kind.HOST) return "its own form";
        HostType.HostClass c = type.hostType().hostClass();
        return c.integer() ? "an integer" : c.isBool() ? "a boolean" : "bytes";
    }
    /** The host value's body (a copy); a bytes-lane class only. */
    public byte[] hostBody() { return hostBodyUnsafe().clone(); }
    byte[] hostBodyUnsafe() {
        if (isNull) throw new SqlException("22004", "SQL NULL has no payload");
        if (type.kind() != SqlType.Kind.HOST || !(payload instanceof byte[] b)) throw SqlException.typeMismatch("expected a bytes host value, got " + type);
        return b;
    }
    public long hostInt() {
        if (isNull) throw new SqlException("22004", "SQL NULL has no payload");
        if (type.kind() != SqlType.Kind.HOST || !type.hostType().hostClass().integer()) throw SqlException.typeMismatch("expected an integer host value, got " + type);
        return bits;
    }
    public boolean hostBool() {
        if (isNull) throw new SqlException("22004", "SQL NULL has no payload");
        if (type.kind() != SqlType.Kind.HOST || !type.hostType().hostClass().isBool()) throw SqlException.typeMismatch("expected a bool host value, got " + type);
        return bits != 0;
    }
    /** Preserve the built-in lane while retaining the host type's distinct SQL identity. */
    static SqlValue fromCodec(SqlType type, SqlValue value) {
        if (type.kind() != SqlType.Kind.HOST || type.hostType().codec() == null || type.hostType().codec().kind() != value.type().kind())
            throw SqlException.typeMismatch("wrong codec for " + type);
        return new SqlValue(type, value.isNull, value.bits, value.payload);
    }
    public SqlValue codecValue() {
        if (type.kind() != SqlType.Kind.HOST || type.hostType().codec() == null)
            throw SqlException.typeMismatch("expected a host type with a codec");
        return new SqlValue(type.hostType().codec(), isNull, bits, payload);
    }
    /** The host type's name, or null for a value of another type. */
    public String hostTypeName() { return type.kind() == SqlType.Kind.HOST ? type.hostType().name() : null; }
    /** The same host value under another use of its type (another typmod). */
    SqlValue relabelHost(SqlType target) {
        if (target.kind() != SqlType.Kind.HOST || type.kind() != SqlType.Kind.HOST || !target.hostType().equals(type.hostType())) throw SqlException.typeMismatch("incompatible host relabel");
        return new SqlValue(target, isNull, bits, payload);
    }

    public static SqlValue ofDate(int days) { return new SqlValue(SqlType.DATE, false, days, null); }
    public int asDate() { require(SqlType.Kind.DATE); return (int) bits; }
    public static SqlValue ofTimestamp(SqlType type, long micros) {
        if (type.kind() != SqlType.Kind.TIMESTAMP && type.kind() != SqlType.Kind.TIMESTAMPTZ) throw SqlException.typeMismatch("expected timestamp type");
        return new SqlValue(type, false, type.precision() < 0 ? micros : Temporal.roundPrecision(micros, type.precision()), null);
    }
    public long asTimestamp() {
        if (isNull) throw new SqlException("22004", "SQL NULL has no payload");
        if (type.kind() != SqlType.Kind.TIMESTAMP && type.kind() != SqlType.Kind.TIMESTAMPTZ) throw SqlException.typeMismatch("expected timestamp type");
        return bits;
    }
    public static SqlValue ofTime(long micros) { return ofTime(SqlType.TIME, micros); }
    public static SqlValue ofTime(SqlType type, long micros) {
        if (type.kind() != SqlType.Kind.TIME) throw SqlException.typeMismatch("expected time type");
        return new SqlValue(type, false, type.precision() < 0 ? micros : TimeOfDay.round(micros, type.precision()), null);
    }
    public long asTime() { require(SqlType.Kind.TIME); return bits; }
    public static SqlValue ofInterval(SqlInterval value) { return new SqlValue(SqlType.INTERVAL, false, 0, Objects.requireNonNull(value, "value")); }
    public static SqlValue ofInterval(SqlType type, SqlInterval value) {
        if (type.kind() != SqlType.Kind.INTERVAL) throw SqlException.typeMismatch("expected interval type");
        return new SqlValue(type, false, 0, value.constrain(type));
    }
    public SqlInterval asInterval() { require(SqlType.Kind.INTERVAL); return (SqlInterval) payload; }
    public static SqlValue ofUuid(SqlUuid value) { return new SqlValue(SqlType.UUID, false, 0, Objects.requireNonNull(value, "value")); }
    public SqlUuid asUuid() { require(SqlType.Kind.UUID); return (SqlUuid) payload; }

    public static SqlValue ofArray(SqlType type, SqlArray value) {
        if (type.kind() != SqlType.Kind.ARRAY) throw SqlException.typeMismatch("expected array type");
        for (SqlValue element : value.elements()) if (!element.type().equals(type.element())) throw SqlException.typeMismatch("array element type mismatch");
        return new SqlValue(type, false, 0, value);
    }
    public SqlArray asArray() { require(SqlType.Kind.ARRAY); return (SqlArray) payload; }

    /** An enum value: the label (label text and sort key) from its type's table (enum.md §3). */
    static SqlValue ofEnum(SqlType type, EnumLabels.Label label) {
        if (type.kind() != SqlType.Kind.ENUM) throw SqlException.typeMismatch("expected enum type");
        return new SqlValue(type, false, 0, Objects.requireNonNull(label, "label"));
    }
    EnumLabels.Label asEnum() { require(SqlType.Kind.ENUM); return (EnumLabels.Label) payload; }

    public static SqlValue ofJsonPath(JsonPath path) { return new SqlValue(SqlType.JSONPATH, false, 0, java.util.Objects.requireNonNull(path)); }
    public JsonPath asJsonPath() { require(SqlType.Kind.JSONPATH); return (JsonPath) payload; }
    public static SqlValue ofJson(String text) { JsonNode.parse(text, false); return new SqlValue(SqlType.JSON, false, 0, text); }
    public String asJson() { require(SqlType.Kind.JSON); return (String) payload; }
    public static SqlValue ofJsonb(JsonNode node) { node.checkDepth(); return new SqlValue(SqlType.JSONB, false, 0, node.canonical()); }
    public JsonNode asJsonb() { require(SqlType.Kind.JSONB); return (JsonNode) payload; }

    public static SqlValue ofRange(SqlType type, SqlRange value) {
        if (type.kind() != SqlType.Kind.RANGE) throw SqlException.typeMismatch("expected range type");
        if (value.lower() != null && !value.lower().type().equals(type.element()) || value.upper() != null && !value.upper().type().equals(type.element())) throw SqlException.typeMismatch("range endpoint type mismatch");
        return new SqlValue(type, false, 0, Objects.requireNonNull(value, "value"));
    }
    public SqlRange asRange() { require(SqlType.Kind.RANGE); return (SqlRange) payload; }

    // Storage inspection must preserve invalid NULLs until the column constraint pass.
    static SqlValue inspectComposite(SqlType type, java.util.List<SqlValue> fields) {
        return new SqlValue(type, false, 0, java.util.List.copyOf(fields));
    }
    public static SqlValue ofComposite(SqlType type, java.util.List<SqlValue> fields) {
        if (!type.isComposite() || type.fields().size() != fields.size()) throw SqlException.typeMismatch("composite field count mismatch");
        for (int i = 0; i < fields.size(); i++) {
            if (!fields.get(i).type().equals(type.fields().get(i).type())) throw SqlException.typeMismatch("composite field type mismatch");
            if (fields.get(i).isNull() && type.fields().get(i).notNull()) throw new SqlException("23502", "NULL composite field");
        }
        return new SqlValue(type, false, 0, java.util.List.copyOf(fields));
    }
    @SuppressWarnings("unchecked")
    public java.util.List<SqlValue> asComposite() {
        if (isNull) throw new SqlException("22004", "SQL NULL has no payload");
        if (!type.isComposite()) throw SqlException.typeMismatch("expected composite type");
        return (java.util.List<SqlValue>) payload;
    }

    /** Binary-coercible output descriptors may carry unenforced scalar typmods. */
    SqlValue relabel(SqlType target) {
        if (type.kind() != target.kind()) throw SqlException.typeMismatch("incompatible value relabel");
        if (type.kind() == SqlType.Kind.ARRAY || type.isComposite() || type.kind() == SqlType.Kind.RANGE || type.isInteger()) {
            if (!type.equals(target)) throw SqlException.typeMismatch("structural value relabel requires identical type");
        }
        return new SqlValue(target, isNull, bits, payload);
    }
    public SqlType type() { return type; }
    public boolean isNull() { return isNull; }

    private void require(SqlType.Kind kind) {
        if (isNull) throw new SqlException("22004", "SQL NULL has no payload");
        if (type.kind() != kind) throw SqlException.typeMismatch("expected " + kind + ", got " + type);
    }
    public boolean asBoolean() { require(SqlType.Kind.BOOLEAN); return bits != 0; }
    public long asInteger() {
        if (isNull) throw new SqlException("22004", "SQL NULL has no payload");
        if (!type.isInteger()) throw SqlException.typeMismatch("expected integer, got " + type);
        return bits;
    }
    public String asText() {
        if (isNull) throw new SqlException("22004", "SQL NULL has no payload");
        // An enum value reads into a string as its label (api.md §11.2).
        if (type.kind() == SqlType.Kind.ENUM) return ((EnumLabels.Label) payload).text;
        if (type.kind() != SqlType.Kind.TEXT && type.kind() != SqlType.Kind.BPCHAR) throw SqlException.typeMismatch("expected TEXT, got " + type);
        return (String) payload;
    }
    public Decimal asDecimal() { require(SqlType.Kind.DECIMAL); return (Decimal) payload; }
    public double asFloat() {
        if (isNull) throw new SqlException("22004", "SQL NULL has no payload");
        if (!type.isFloat()) throw SqlException.typeMismatch("expected float, got " + type);
        return Double.longBitsToDouble(bits);
    }
    public byte[] asBytes() { require(SqlType.Kind.BYTEA); return ((byte[]) payload).clone(); }

    /** Host conversion boxes only when explicitly crossing the application boundary. */
    public Object toJava() {
        if (isNull) return null;
        return switch (type.kind()) {
            case BOOLEAN -> bits != 0;
            case I16 -> (short) bits;
            case I32 -> (int) bits;
            case I64, TIMESTAMP, TIMESTAMPTZ, TIME -> bits;
            case DATE -> (int) bits;
            case F32 -> (float) Double.longBitsToDouble(bits);
            case F64 -> Double.longBitsToDouble(bits);
            case BYTEA -> ((byte[]) payload).clone();
            case ENUM -> ((EnumLabels.Label) payload).text;
            case HOST -> this;
            default -> payload;
        };
    }

    @Override public String toString() {
        if (isNull) return "NULL";
        return switch (type.kind()) {
            case COMPOSITE, RECORD -> CompositeValues.render(this, null);
            case BOOLEAN -> bits != 0 ? "true" : "false";
            case I16, I32, I64 -> Long.toString(bits);
            case DATE -> Temporal.renderDate((int) bits);
            case TIME -> TimeOfDay.render(bits);
            case TIMESTAMP, TIMESTAMPTZ -> Temporal.renderTimestamp(bits, type.kind() == SqlType.Kind.TIMESTAMPTZ);
            case F32 -> SqlFloat.render(Double.longBitsToDouble(bits), true);
            case F64 -> SqlFloat.render(Double.longBitsToDouble(bits), false);
            case BYTEA -> "\\x" + java.util.HexFormat.of().formatHex((byte[]) payload);
            case HOST -> type.hostType().output(this);
            default -> payload.toString();
        };
    }

    @Override public boolean equals(Object other) {
        if (!(other instanceof SqlValue value) || !type.equals(value.type) || isNull != value.isNull) return false;
        if (isNull) return true;
        if (type.isFloat()) {
            double a = asFloat(), b = value.asFloat();
            return a == b || (Double.isNaN(a) && Double.isNaN(b));
        }
        if (type.kind() == SqlType.Kind.BYTEA) return Arrays.equals((byte[]) payload, (byte[]) value.payload);
        // A custom-key host type's equality is its key's (host-types.md §2.3).
        if (type.kind() == SqlType.Kind.HOST && payload instanceof byte[] mine) return Arrays.equals(type.hostType().compareBytes(mine), type.hostType().compareBytes((byte[]) value.payload));
        if (type.kind() == SqlType.Kind.BPCHAR) return Bpchar.strip((String) payload).equals(Bpchar.strip((String) value.payload));
        return bits == value.bits && Objects.equals(payload, value.payload);
    }

    @Override public int hashCode() {
        if (isNull) return type.hashCode();
        int payloadHash = type.kind() == SqlType.Kind.HOST && payload instanceof byte[] body ? Arrays.hashCode(type.hostType().compareBytes(body))
            : payload instanceof byte[] raw ? Arrays.hashCode(raw)
            : type.kind() == SqlType.Kind.BPCHAR ? Bpchar.strip((String) payload).hashCode() : Objects.hashCode(payload);
        long hashBits = bits;
        if (type.isFloat()) {
            double number = asFloat();
            hashBits = Double.doubleToLongBits(number == 0 ? 0 : number);
        }
        return 31 * (31 * type.hashCode() + Long.hashCode(hashBits)) + payloadHash;
    }
}
