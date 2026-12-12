package org.jed;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;

/**
 * The per-file type directory (format v74; format.md *Type directory entry* and *Type reference*,
 * layout-classes.md §13.8). Catalog group 10 holds one entry per scalar type the catalog's references
 * name, keyed by the type's name; a reference is code 26 ‖ u16 index ‖ i32 typmod, the index the
 * entry's rank in name order. The directory is a function of the catalog: a writer collects it from
 * the catalog's types before encoding any entry, and the loader resolves it once per open, before any
 * table or composite type is built.
 *
 * <p>An entry's identity is a host type descriptor less its name and typmod (component id, version,
 * class, {@code bytes(n)}'s width, flags), plus the class-rule pairs. Every preloaded type has the
 * empty component, version 1 and no pairs ({@link LayoutCatalog#PRELOADED}). Host types fit the same
 * shape: {@link #identity} and {@link #name} are the two places a registered type joins in.
 */
final class TypeDirectory {
    private TypeDirectory() { }

    /** The type reference code of a scalar type. */
    static final int SCALAR = 26;
    static final int GROUP = 10;
    static final int FLAG_PAIRS = 0x20, FLAG_OWN_GIST = 0x40, FLAG_DECIMAL_TYPMOD = 0x80, KIND_MASK = 0x1F;
    static final int KIND_CLASS = 0, KIND_CUSTOM = 0x07, KIND_NONE = 0x18;
    static final long PRELOADED_VERSION = 1;
    static final int MAX_LENGTH = 10_485_760;

    /** A directory entry's identity: everything but its pairs. {@code width} is 0 for a class other than bytes. */
    record Identity(String name, String component, long version, int classCode, int width, int flags) { }
    /** A class-rule pair: a typmod whose uses store in another class than the entry's. */
    record Pair(int typmod, int classCode, int width) { }

    static LayoutCatalog.LayoutClass layoutClass(int code) {
        for (var c : LayoutCatalog.CLASSES) if (c.code() == code) return c;
        return null;
    }
    private static boolean bytesClass(int code) { var c = layoutClass(code); return c != null && c.id().equals("bytes"); }
    private static boolean varbytesClass(int code) { var c = layoutClass(code); return c != null && c.id().equals("varbytes"); }
    private static boolean boolClass(int code) { var c = layoutClass(code); return c != null && c.id().equals("bool"); }
    static LayoutCatalog.Preloaded preloaded(String name) {
        for (var p : LayoutCatalog.PRELOADED) if (p.id().equals(name)) return p;
        return null;
    }
    static Identity preloadedIdentity(LayoutCatalog.Preloaded p) {
        return new Identity(p.id(), "", PRELOADED_VERSION, p.classCode(), p.width(), p.directoryFlags());
    }

    /** The directory name of a scalar type: a preloaded type's scalars.toml id. */
    /** The environment a file is being opened under: its host registry resolves the directory (host-types.md §9). */
    static final ThreadLocal<Environment> OPENING = new ThreadLocal<>();

    static String name(SqlType type) {
        return switch (type.kind()) {
            case HOST -> type.hostType().name();
            case ARRAY, COMPOSITE, RANGE, RECORD, UNKNOWN -> throw new IllegalArgumentException("not a scalar type: " + type);
            default -> type.kind().name().toLowerCase(Locale.ROOT);
        };
    }
    static boolean scalar(SqlType type) {
        return switch (type.kind()) { case ARRAY, COMPOSITE, RANGE, RECORD, UNKNOWN -> false; default -> true; };
    }
    static Identity identity(SqlType type) {
        if (type.kind() == SqlType.Kind.HOST) return hostIdentity(type.hostType());
        LayoutCatalog.Preloaded p = preloaded(name(type));
        if (p == null) throw new IllegalStateException("a scalar type with no preloaded entry: " + type);
        return preloadedIdentity(p);
    }

    /** A host type's directory identity: its component, version, registered class and kind/GiST flags. */
    static Identity hostIdentity(HostType host) {
        if (host.unavailable != null) return host.unavailable;
        HostType.HostClass c = host.hostClass();
        int flags = switch (host.comparison()) { case CLASS -> KIND_CLASS; case CUSTOM_KEY -> KIND_CUSTOM; case NONE -> KIND_NONE; } | (host.hasGist() ? FLAG_OWN_GIST : 0) | (host.decimalTypmod() ? FLAG_DECIMAL_TYPMOD : 0);
        return new Identity(host.name(), host.componentId(), host.version(), c.code(), c.isBytes() ? c.width() : 0, flags);
    }

    /** The reference typmod of a preloaded type's use (format.md *Type reference*, "Typmods"): −1 for none. */
    static int typmod(SqlType type) {
        return switch (type.kind()) {
            case HOST -> type.hostTypmod();
            case TEXT, BPCHAR -> type.maxLength() > 0 ? type.maxLength() : -1;
            case TIME -> type.precision() < 0 ? -1 : type.precision();
            case DECIMAL -> type.precision() < 0 ? -1 : type.precision() << 16 | (type.scale() & 0xFFFF);
            case TIMESTAMP, TIMESTAMPTZ -> type.precision() < 0 ? -1 : type.precision();
            case INTERVAL -> {
                int fields = type.intervalFields(), precision = type.precision() < 0 ? 0xFFFF : type.precision();
                yield fields == 0 && precision == 0xFFFF ? -1 : fields << 16 | precision;
            }
            default -> -1;
        };
    }

    /** The type a preloaded type's reference with {@code typmod} names; XX001 for a typmod its type does not pack. */
    static SqlType unpack(String name, int typmod) {
        SqlType base = preloadedType(name);
        if (typmod == -1) return base;
        switch (base.kind()) {
            case TEXT -> {
                if (typmod < 1 || typmod > MAX_LENGTH) throw corrupt("invalid type modifier for type " + name);
                return SqlType.varchar(typmod);
            }
            case BPCHAR -> {
                if (typmod < 1 || typmod > MAX_LENGTH) throw corrupt("invalid type modifier for type " + name);
                return SqlType.bpchar(typmod);
            }
            case TIME -> {
                if (typmod < 0 || typmod > 6) throw corrupt("invalid type modifier for type " + name);
                return SqlType.time(typmod);
            }
            case DECIMAL -> {
                int precision = typmod >>> 16, scale = (short) (typmod & 0xFFFF);
                if (typmod < 0 || precision < 1 || precision > 1000 || scale < -1000 || scale > 1000) throw corrupt("invalid type modifier for type " + name);
                return SqlType.decimal(precision, scale);
            }
            case TIMESTAMP, TIMESTAMPTZ -> {
                if (typmod < 0 || typmod > 6) throw corrupt("invalid type modifier for type " + name);
                return SqlType.timestamp(base.kind() == SqlType.Kind.TIMESTAMPTZ, typmod);
            }
            case INTERVAL -> {
                int fields = typmod >>> 16, precision = typmod & 0xFFFF;
                if (typmod < 0 || precision != 0xFFFF && precision > 6 || fields == 0 && precision == 0xFFFF) throw corrupt("invalid type modifier for type " + name);
                if (fields != 0) {
                    DatetimeUnits.Qualifier qualifier = null;
                    for (var q : DatetimeUnits.QUALIFIERS) if (q.code() == fields) qualifier = q;
                    if (qualifier == null || precision != 0xFFFF && !qualifier.least().equals("second")) throw corrupt("invalid type modifier for type " + name);
                }
                return SqlType.interval(fields, precision == 0xFFFF ? -1 : precision);
            }
            default -> throw corrupt("invalid type modifier for type " + name);
        }
    }
    /** The Java type of an available preloaded entry; 0A000 for a preloaded type this core does not model yet. */
    private static SqlType preloadedType(String name) {
        try { SqlType.Kind.valueOf(name.toUpperCase(Locale.ROOT)); }
        catch (IllegalArgumentException missing) { throw unsupported("type " + name); }
        try { return SqlType.named(name); }
        catch (IllegalStateException | IllegalArgumentException missing) { throw unsupported("type " + name); }
    }

    /** Byte order of names, the group's key order (name_key preserves it). */
    private static int order(String a, String b) { return Arrays.compareUnsigned(SqlText.encode(a), SqlText.encode(b)); }

    // ---- writing ----------------------------------------------------------------------------------

    /** Collects the scalar types a catalog references, then writes each reference's directory index. */
    static final class Writer {
        private final TreeMap<String, Identity> uses = new TreeMap<>(TypeDirectory::order);
        private final TreeMap<String, TreeMap<Integer, Pair>> pairs = new TreeMap<>(TypeDirectory::order);
        private Map<String, Integer> index;

        /** Records every scalar type {@code type} names (an array's or range's element; a composite only by name). */
        void collect(SqlType type) {
            if (type.domain() != null) return;
            switch (type.kind()) {
                case ARRAY, RANGE -> collect(type.element());
                case COMPOSITE, RECORD, UNKNOWN, ENUM, DOMAIN -> { }
                case HOST -> {
                    use(identity(type));
                    HostType host = type.hostType(); int typmod = type.hostTypmod();
                    if (typmod >= 0 && host.unavailable == null) {
                        HostType.HostClass use = host.useClass(typmod), registered = host.hostClass();
                        if (!use.equals(registered)) pairs.computeIfAbsent(host.name(), ignored -> new TreeMap<>()).put(typmod, new Pair(typmod, use.code(), use.isBytes() ? use.width() : 0));
                    } else if (typmod >= 0 && host.unavailablePairs != null) {
                        for (Pair pair : host.unavailablePairs) if (pair.typmod() == typmod) pairs.computeIfAbsent(host.name(), ignored -> new TreeMap<>()).put(typmod, pair);
                    }
                }
                default -> use(identity(type));
            }
        }
        private void use(Identity id) {
            if (index != null) throw new IllegalStateException("type directory already built");
            Identity previous = uses.putIfAbsent(id.name(), id);
            // One file records one identity per name (layout-classes.md §13.8 item 2).
            if (previous != null && !previous.equals(id)) throw new SqlException("XX002", "type \"" + id.name() + "\" is not available: the database records another component, version or layout for it");
        }
        /** Freezes the directory: each name's index is its rank. A catalog naming more than 65 535 types is 0A000. */
        Writer build() {
            if (uses.size() > 0xFFFF) throw new SqlException("0A000", "a database may reference at most 65535 scalar types");
            Map<String, Integer> ranks = new TreeMap<>(TypeDirectory::order); int rank = 0;
            for (String name : uses.keySet()) ranks.put(name, rank++);
            index = ranks; return this;
        }
        private int indexOf(String name) {
            Integer i = index == null ? null : index.get(name);
            if (i == null) throw new IllegalStateException("a type reference the directory did not collect: " + name);
            return i;
        }
        /** u16 index ‖ i32 typmod: the rest of a scalar reference after its code. */
        void rest(Encoding.Sink out, SqlType type) {
            out.u16(indexOf(identity(type).name())); out.unsigned(typmod(type) & 0xFFFFFFFFL, 4);
        }
        /** A whole type reference of a non-column use: code, then what follows it. */
        void reference(Encoding.Sink out, SqlType type) {
            if (type.domain() != null) { out.u8(22); out.sized(SqlText.encode(type.domain())); return; }
            switch (type.kind()) {
                case COMPOSITE -> { out.u8(14); out.sized(SqlText.encode(type.name())); }
                case ENUM -> { out.u8(21); out.sized(SqlText.encode(type.name())); }
                case ARRAY -> { out.u8(15); reference(out, type.element()); }
                case RANGE -> { out.u8(17); out.u8(SCALAR); out.u16(indexOf(identity(type.element()).name())); out.unsigned(0xFFFFFFFFL, 4); }
                default -> { out.u8(SCALAR); rest(out, type); }
            }
        }
        /** A persisted function signature's type: a scalar reference with no typmod. */
        void signature(Encoding.Sink out, SqlType type) {
            out.u8(SCALAR); out.u16(indexOf(identity(type).name())); out.unsigned(0xFFFFFFFFL, 4);
        }
        /** The directory's entries, keyed as catalog group 10. */
        void entries(Map<byte[], byte[]> out) {
            for (Identity id : uses.values()) out.put(CatalogTree.key(GROUP, id.name()), body(id, List.copyOf(pairs.getOrDefault(id.name(), new TreeMap<>()).values())));
        }
    }

    /** u16 component_len ‖ component ‖ u32 version ‖ u8 class ‖ u8 n (bytes only) ‖ u8 flags ‖ (bit 5) pairs. */
    static byte[] body(Identity id, List<Pair> pairs) {
        Encoding.Sink out = new Encoding.Sink(false);
        out.sized(SqlText.encode(id.component())); out.unsigned(id.version(), 4);
        out.u8(id.classCode()); if (bytesClass(id.classCode())) out.u8(id.width());
        out.u8(id.flags() | (pairs.isEmpty() ? 0 : FLAG_PAIRS));
        if (!pairs.isEmpty()) {
            out.u16(pairs.size());
            for (Pair p : pairs) { out.unsigned(p.typmod() & 0xFFFFFFFFL, 4); out.u8(p.classCode()); if (bytesClass(p.classCode())) out.u8(p.width()); }
        }
        return out.bytes();
    }

    // ---- loading ----------------------------------------------------------------------------------

    /** One loaded entry, resolved against this core's preloaded types. */
    static final class Slot {
        final Identity identity; final List<Pair> pairs;
        final Set<Integer> typmods = new HashSet<>();
        boolean used;
        /** The registered host type this entry resolves to, or a placeholder carrying why it is unavailable. */
        HostType host;
        Slot(Identity identity, List<Pair> pairs) { this.identity = identity; this.pairs = pairs; }
    }

    /** A file's directory as the loader resolves it. */
    static final class Loaded {
        private final List<Slot> slots = new ArrayList<>();

        /** Decodes and resolves the group-10 entries, given in key order as (name, body). */
        static Loaded load(List<Map.Entry<String, byte[]>> entries) {
            Loaded loaded = new Loaded();
            for (var entry : entries) {
                Slot slot = decode(entry.getKey(), entry.getValue());
                resolve(slot);
                loaded.slots.add(slot);
            }
            return loaded;
        }
        int size() { return slots.size(); }

        private record Ref(Slot slot, int typmod) { }
        private Ref ref(Encoding.Reader in) {
            int i = in.u16(); int typmod = (int) in.unsigned(4);
            if (i >= slots.size()) throw corrupt("a type reference past the type directory");
            if (typmod < -1) throw corrupt("a negative type modifier");
            Slot slot = slots.get(i);
            if ((slot.identity.flags() & FLAG_DECIMAL_TYPMOD) != 0) unpack("decimal", typmod);
            slot.used = true; slot.typmods.add(typmod);
            return new Ref(slot, typmod);
        }
        /** A scalar reference (its code 26 already read): the type and typmod a column, field or element declares. */
        SqlType scalar(Encoding.Reader in) {
            Ref ref = ref(in);
            if (ref.slot().host != null) return hostUse(ref.slot(), ref.typmod());
            return unpack(ref.slot().identity.name(), ref.typmod());
        }
        /** A range's element reference (its code 26 already read): one of the six range subtypes, no typmod. */
        SqlType rangeElement(Encoding.Reader in) {
            Ref ref = ref(in);
            if (ref.typmod() != -1) throw corrupt("a range element with a type modifier");
            if (ref.slot().host != null) ref.slot().host.requireAvailable();
            SqlType element = unpack(ref.slot().identity.name(), -1);
            return switch (element.kind()) {
                case I32, I64, DECIMAL, DATE, TIMESTAMP, TIMESTAMPTZ -> element;
                default -> throw corrupt("type code is not a valid range element subtype");
            };
        }
        /** A persisted function signature's type reference, code included: a scalar with no typmod. */
        SqlType signature(Encoding.Reader in) {
            if (in.u8() != SCALAR) throw corrupt("invalid host-dep type reference");
            return signatureBody(in);
        }
        SqlType signatureBody(Encoding.Reader in) {
            Ref ref = ref(in);
            if (ref.typmod() != -1) throw corrupt("a type modifier in a function signature");
            if (ref.slot().host != null) return ref.slot().host.type();
            return unpack(ref.slot().identity.name(), -1);
        }
        /** Once every reference is read: an entry or a pair no reference uses is XX001. */
        void finish() {
            for (Slot slot : slots) {
                if (!slot.used) throw corrupt("type directory entry " + slot.identity.name() + ": no reference uses it");
                for (Pair pair : slot.pairs) if (!slot.typmods.contains(pair.typmod())) throw corrupt("type directory entry " + slot.identity.name() + ": a class-rule pair no reference uses");
            }
        }
    }

    /** Decodes one entry's body, validating it as format.md *Type directory entry* says. */
    static Slot decode(String name, byte[] body) {
        Encoding.Reader in = new Encoding.Reader(body);
        String component = text(in.sized()); long version = in.unsigned(4);
        int code = in.u8(); var layout = layoutClass(code);
        if (layout == null) throw corrupt("type directory entry " + name + ": an unknown layout class");
        int width = 0;
        if (bytesClass(code)) { width = in.u8(); if (width == 0) throw corrupt("type directory entry " + name + ": bytes(0)"); }
        int flags = in.u8(), kind = flags & KIND_MASK;
        if (!lowercaseIdentifier(name)) throw corrupt("type directory entry " + name + ": not a type name");
        if (!component.isEmpty() && (builtinTypeName(name) || !layout.host())) throw corrupt("type directory entry " + name + ": a host type with a built-in name or a class a host may not claim");
        if ((flags & FLAG_DECIMAL_TYPMOD) != 0 && (component.isEmpty() || !layout.id().equals("decimal")) || kind != KIND_CLASS && kind != KIND_CUSTOM && kind != KIND_NONE || kind != KIND_CLASS && !varbytesClass(code)) throw corrupt("type directory entry " + name + ": invalid flags");
        List<Pair> pairs = new ArrayList<>();
        if ((flags & FLAG_PAIRS) != 0) {
            if (kind != KIND_CLASS || (flags & FLAG_OWN_GIST) != 0) throw corrupt("type directory entry " + name + ": class-rule pairs on a type that takes no class rule");
            int count = in.u16(); if (count == 0) throw corrupt("type directory entry " + name + ": an empty class-rule pair list");
            for (int i = 0; i < count; i++) {
                int typmod = (int) in.unsigned(4), pairCode = in.u8(); var pairLayout = layoutClass(pairCode);
                if (pairLayout == null) throw corrupt("type directory entry " + name + ": an unknown layout class");
                int pairWidth = 0;
                if (bytesClass(pairCode)) { pairWidth = in.u8(); if (pairWidth == 0) throw corrupt("type directory entry " + name + ": bytes(0)"); }
                if (typmod < 0 || !pairs.isEmpty() && typmod <= pairs.getLast().typmod()) throw corrupt("type directory entry " + name + ": class-rule pairs out of order");
                if (pairCode == code && pairWidth == width || !sameLane(code, pairCode) || !pairLayout.host()) throw corrupt("type directory entry " + name + ": a class-rule pair outside the type's value form");
                pairs.add(new Pair(typmod, pairCode, pairWidth));
            }
        }
        in.end();
        return new Slot(new Identity(name, component, version, code, width, flags & ~FLAG_PAIRS), List.copyOf(pairs));
    }
    /** Both integer classes, or both bytes classes (bytes(n), varbytes): the classes a class rule may name. */
    private static boolean sameLane(int a, int b) {
        var ca = layoutClass(a); var cb = layoutClass(b);
        if (ca.integer()) return cb.integer();
        return (bytesClass(a) || varbytesClass(a)) && (bytesClass(b) || varbytesClass(b));
    }
    private static boolean lowercaseIdentifier(String name) {
        byte[] bytes = SqlText.encode(name);
        if (bytes.length == 0 || bytes.length > 63) return false;
        for (int i = 0; i < bytes.length; i++) {
            int c = bytes[i] & 255;
            boolean letter = c >= 'a' && c <= 'z' || c == '_', digit = c >= '0' && c <= '9';
            if (!letter && !(i > 0 && digit)) return false;
        }
        return true;
    }
    private static boolean builtinTypeName(String name) {
        for (var fact : ScalarCatalog.FACTS) if (fact.aliases().contains(name)) return true;
        for (var fact : RangeCatalog.FACTS) if (fact.aliases().contains(name)) return true;
        return false;
    }

    /**
     * Binds an entry to this core: a preloaded entry must match the running jed's preloaded type
     * exactly. Since v83 every layout class can have an unavailable placeholder (host-types.md §9).
     */
    private static void resolve(Slot slot) {
        Identity id = slot.identity;
        if (id.component().isEmpty()) {
            LayoutCatalog.Preloaded p = preloaded(id.name());
            if (p != null && preloadedIdentity(p).equals(id) && slot.pairs.isEmpty()) return;
            String reason = p == null ? "it is not a type of this version of jed"
                : id.version() != PRELOADED_VERSION ? "the database was written with version " + id.version() + ", but version " + PRELOADED_VERSION + " is preloaded"
                : "the database was written with another layout than the preloaded one";
            slot.host = HostType.unavailable(id, slot.pairs, reason);
            return;
        }
        Environment environment = OPENING.get();
        HostType host = environment == null ? null : environment.hostType(id.name());
        String reason = null;
        if (host == null) reason = "it is not registered";
        else if (!host.componentId().equals(id.component()) || host.version() != id.version()) reason = "it is registered with a different component or version";
        else if (!hostIdentity(host).equals(id)) reason = "it is registered with a different layout";
        else for (Pair pair : slot.pairs) {
            HostType.HostClass expected;
            try { expected = host.hasTypmod() ? host.useClass(pair.typmod()) : null; } catch (SqlException failure) { expected = null; }
            if (expected == null || expected.code() != pair.classCode() || (expected.isBytes() ? expected.width() : 0) != pair.width()) { reason = "it is registered with a different layout"; break; }
        }
        slot.host = reason == null ? host : HostType.unavailable(id, slot.pairs, reason);
    }
    /** A host reference's use: unavailable when the recorded typmod's class is not the one the registration gives. */
    private static SqlType hostUse(Slot slot, int typmod) {
        HostType host = slot.host;
        if (host.unavailable == null && typmod >= 0) {
            String reason = null;
            if (!host.hasTypmod()) reason = "the database was written with a type modifier, but the registered type takes none";
            else {
                Pair recorded = null; for (Pair p : slot.pairs) if (p.typmod() == typmod) recorded = p;
                HostType.HostClass expected;
                try { expected = host.useClass(typmod); } catch (SqlException failure) { expected = null; }
                int code = recorded == null ? slot.identity.classCode() : recorded.classCode(), width = recorded == null ? slot.identity.width() : recorded.width();
                if (expected == null || expected.code() != code || (expected.isBytes() ? expected.width() : 0) != width) reason = "it is registered with a different layout";
            }
            if (reason != null) slot.host = host = HostType.unavailable(slot.identity, slot.pairs, reason);
        }
        return SqlType.host(host, typmod);
    }

    private static String text(byte[] bytes) {
        try { return SqlText.decode(bytes); } catch (SqlException failure) { throw corrupt("invalid UTF-8 catalog text"); }
    }
    private static SqlException corrupt(String message) { return Encoding.corrupt(message); }
    private static SqlException unsupported(String message) { return new SqlException("0A000", message + " is not implemented by the experimental Java catalog"); }
}
