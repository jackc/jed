package org.jed;

import java.util.Arrays;

/**
 * The engine side of host types (host-types.md): name resolution with typmods, the class's bytes
 * (value codec, key image, widths), comparison by the class or the custom key.
 */
final class HostTypes {
    /** The environment of the statement being prepared on this thread: its host types shadow database types. */
    static final ThreadLocal<Environment> CURRENT = new ThreadLocal<>();
    /**
     * The built-in kind whose byte rules a type's layout class follows (format.md v68): a host type of
     * class varbytes is a bytea, int16/32/64 an i16/i32/i64, bool a boolean, bytes(16) a uuid; any other
     * bytes(n) stays HOST. A non-host type is its own kind.
     */
    static SqlType.Kind layoutKind(SqlType type) {
        if (type.kind() != SqlType.Kind.HOST) return type.kind();
        HostType.HostClass c = type.hostStorageClass();
        if (c.isVarbytes()) return SqlType.Kind.BYTEA;
        if (c.isBool()) return SqlType.Kind.BOOLEAN;
        if (c.integer()) return c.width() == 2 ? SqlType.Kind.I16 : c.width() == 4 ? SqlType.Kind.I32 : SqlType.Kind.I64;
        if (c.isBytes() && c.width() == 16) return SqlType.Kind.UUID;
        if (type.hostType().codec() != null) return type.hostType().codec().kind();
        return SqlType.Kind.HOST;
    }
    /** A host use of class bytes(n): fixed width n. */
    static boolean bytesClass(SqlType type) { return type.kind() == SqlType.Kind.HOST && type.hostStorageClass().isBytes(); }
    static HostType current(String name) {
        Environment environment = CURRENT.get();
        return environment == null ? null : environment.hostType(name);
    }
    private HostTypes() { }

    /** The use a type name declares: the host type with the typmod its modifiers give. */
    static SqlType use(HostType host, SqlParser.TypeName name) {
        if (name.intervalFields() != 0) throw new SqlException("42601", "syntax error at or near type modifier");
        if (name.precision() == -1 && name.modifiers() <= 0) return host.type();
        if (!host.hasTypmod()) throw new SqlException("0A000", "a type modifier is not supported for type " + host.name());
        if (!name.modifierText().isEmpty()) return SqlType.host(host, host.typmodIn(name.modifierText()));
        long[] mods = name.modifiers() == 2 ? new long[] {name.precision(), name.scale()} : new long[] {name.precision()};
        return SqlType.host(host, host.typmodIn(mods));
    }

    // ---- values ---------------------------------------------------------------------------------

    /** The text-input cast text → H(use), with the typmod applied as {@code explicit} says. */
    static SqlValue input(String text, SqlType use, boolean explicit) {
        return input(text, use, explicit, null);
    }
    static SqlValue input(String text, SqlType use, boolean explicit, CostMeter meter) {
        HostType host = use.hostType();
        if (host.readsTypmod()) return host.input(text, use, meter);
        SqlValue value = host.input(text, use.hostBase(), meter);
        return host.applyTypmod(value, use, explicit);
    }
    static String output(SqlValue value) { return value.type().hostType().output(value); }

    /** A value stored or cast into a host use: the same type, its typmod applied. */
    static SqlValue coerce(SqlValue value, SqlType use, boolean explicit) {
        if (value.isNull()) return SqlValue.nullValue(use);
        HostType host = use.hostType();
        if (value.type().kind() != SqlType.Kind.HOST || !value.type().hostType().equals(host)) throw SqlException.typeMismatch("cannot store a " + value.type() + " value in a " + use + " use");
        if (use.hostTypmod() < 0 || use.hostTypmod() == value.type().hostTypmod() && explicit) return value.relabelHost(use);
        return host.applyTypmod(value, use, explicit);
    }

    // ---- comparison -----------------------------------------------------------------------------

    static boolean comparable(SqlType type) { return type.kind() != SqlType.Kind.HOST || type.hostType().comparison() != HostType.Comparison.NONE; }

    /** Two values of one host type compared by the class (or the custom key), charged as the class's built-in type. */
    static int compare(SqlValue a, SqlValue b, CostMeter meter) {
        HostType host = a.type().hostType();
        if (host.comparison() == HostType.Comparison.NONE) throw new SqlException("42883", "could not identify a comparison operator for type " + host.name());
        if (host.codec() != null) return ScalarPlan.compare(a.codecValue(), b.codecValue(), meter);
        HostType.HostClass c = host.hostClass();
        if (c.integer()) return Long.compare(a.hostInt(), b.hostInt());
        if (c.isBool()) return Boolean.compare(a.hostBool(), b.hostBool());
        byte[] x = a.hostBodyUnsafe(), y = b.hostBodyUnsafe();
        if (c.isVarbytes() && meter != null) { meter.charge(Math.max(0, Math.min(x.length, y.length) - 1L) * Costs.VARLEN_COMPARE); meter.guard(); }
        if (host.comparison() == HostType.Comparison.CUSTOM_KEY) return Arrays.compareUnsigned(host.compareBytes(x), host.compareBytes(y));
        return Arrays.compareUnsigned(x, y);
    }

    // ---- bytes ----------------------------------------------------------------------------------

    /** The fixed body width of a host use's class; 0 for varbytes. */
    static int fixedWidth(SqlType use) {
        return use.hostType().decimalTypmod() ? Encoding.fixedWidth(decimalType(use)) : use.hostStorageClass().fixedWidth();
    }
    static SqlType decimalType(SqlType type) {
        return type.kind() == SqlType.Kind.HOST ? TypeDirectory.unpack("decimal", type.hostType().decimalTypmod() ? type.hostTypmod() : -1) : type;
    }

    /** The key image of a host value in a use's class (host-types.md §8): unframed fixed bytes, or the bytea framing. */
    static void key(Encoding.Sink out, SqlValue value, SqlType use) {
        HostType host = value.type().hostType();
        if (host.codec() != null) { out.raw(Encoding.key(value.codecValue())); return; }
        HostType.HostClass c = use.hostStorageClass();
        if (c.integer()) out.signed(value.hostInt(), c.width());
        else if (c.isBool()) out.u8(value.hostBool() ? 1 : 0);
        else if (c.isBytes()) out.raw(value.hostBodyUnsafe());
        else Encoding.terminatedBytes(out, host.compareBytes(value.hostBodyUnsafe()));
    }
    /** The value-codec body in a use's class. */
    static void body(Encoding.Sink out, SqlValue value, SqlType use) {
        if (use.hostType().codec() != null) { Encoding.body(out, value.codecValue()); return; }
        HostType.HostClass c = use.hostStorageClass();
        if (c.integer()) out.signed(value.hostInt(), c.width());
        else if (c.isBool()) out.u8(value.hostBool() ? 1 : 0);
        else if (c.isBytes()) out.raw(value.hostBodyUnsafe());
        else out.sized(value.hostBodyUnsafe());
    }
    static SqlValue readBody(Encoding.Reader in, SqlType use) {
        HostType host = use.hostType();
        HostType.HostClass c = use.hostStorageClass();
        if (host.codec() != null) return SqlValue.fromCodec(use, Encoding.readBody(in, host.codec()));
        if (c.integer()) return SqlValue.ofHostIntUnchecked(use, in.signed(c.width()));
        if (c.isBool()) { int v = in.u8(); if (v > 1) throw Encoding.corrupt("invalid bool body"); return SqlValue.ofHostBool(use, v != 0); }
        if (c.isBytes()) return SqlValue.ofHostBytes(use, in.raw(c.width()));
        return SqlValue.ofHostBytes(use, in.sized());
    }
    /** The query-memory payload of a host value: its class's. */
    static long payload(SqlValue value) {
        if (value.type().hostType().codec() != null) return MemoryAccount.payload(value.codecValue());
        HostType.HostClass c = value.type().hostType().hostClass();
        return c.isVarbytes() ? value.hostBodyUnsafe().length : 0;
    }
}
