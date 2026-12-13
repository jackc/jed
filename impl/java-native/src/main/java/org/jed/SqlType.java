package org.jed;

import java.util.List;
import java.util.Locale;
import java.util.Objects;

/** Immutable type descriptor. Container types retain their recursively declared types. */
public final class SqlType {
    public enum Kind {
        BOOLEAN, I16, I32, I64, F32, F64, TEXT, DECIMAL, BYTEA, UUID,
        DATE, TIMESTAMP, TIMESTAMPTZ, INTERVAL, JSON, JSONB, JSONPATH,
        TIME, BPCHAR, ARRAY, COMPOSITE, RANGE, UNKNOWN, RECORD,
        /** A user-defined enum (enum.md): {@link #name()} and its label table. */
        ENUM,
        /** A domain's catalog definition (domain.md); never an expression's type. */
        DOMAIN,
        /** A host-registered type (host-types.md); {@link #name()} and {@link #hostType()}. */
        HOST
    }

    /**
     * A composite field. {@code type} is always erased (domain.md §2); {@code domainType} keeps the
     * declared domain use when there is one, and is not part of equality.
     */
    public record Field(String name, SqlType type, boolean notNull, SqlType domainType) {
        public Field(String name, SqlType type) { this(name, type, false); }
        public Field(String name, SqlType type, boolean notNull) { this(name, type, notNull, null); }
        public Field {
            SqlText.validate(name); Objects.requireNonNull(type, "type");
            if (domainType == null && type.hasDomain()) domainType = type;
            if (domainType != null && !domainType.hasDomain()) domainType = null;
            if (domainType != null) type = domainType.erased();
        }
        /** The declared type: the domain use when there is one, else the type. */
        SqlType declaredType() { return domainType == null ? type : domainType; }
        @Override public boolean equals(Object other) { return other instanceof Field f && name.equals(f.name) && type.equals(f.type) && notNull == f.notNull; }
        @Override public int hashCode() { return Objects.hash(name, type, notNull); }
    }

    public static final SqlType UNKNOWN = scalar(Kind.UNKNOWN);
    public static final SqlType BOOLEAN = scalar(Kind.BOOLEAN);
    public static final SqlType I16 = scalar(Kind.I16);
    public static final SqlType I32 = scalar(Kind.I32);
    public static final SqlType I64 = scalar(Kind.I64);
    public static final SqlType F32 = scalar(Kind.F32);
    public static final SqlType F64 = scalar(Kind.F64);
    public static final SqlType TEXT = scalar(Kind.TEXT);
    public static final SqlType DECIMAL = scalar(Kind.DECIMAL);
    public static final SqlType BYTEA = scalar(Kind.BYTEA);
    public static final SqlType UUID = scalar(Kind.UUID);
    public static final SqlType DATE = scalar(Kind.DATE);
    public static final SqlType TIMESTAMP = scalar(Kind.TIMESTAMP);
    public static final SqlType TIME = scalar(Kind.TIME);
    public static final SqlType BPCHAR = scalar(Kind.BPCHAR);
    public static final SqlType TIMESTAMPTZ = scalar(Kind.TIMESTAMPTZ);
    public static final SqlType INTERVAL = scalar(Kind.INTERVAL);
    public static final SqlType JSON = scalar(Kind.JSON);
    public static final SqlType JSONB = scalar(Kind.JSONB);
    public static final SqlType JSONPATH = scalar(Kind.JSONPATH);

    private final Kind kind;
    private final int precision;
    private final int scale;
    private final int maxLength;
    private final SqlType element;
    private final String name;
    private final List<Field> fields;
    /** An enum's label table; not part of equality (an ADD VALUE keeps the type). */
    private final EnumLabels labels;
    /** A domain use's outermost domain name (domain.md §2); an annotation, not part of equality. */
    private final String domain;
    /** A DOMAIN catalog entry's definition. */
    private final DomainDefinition definition;
    /** For an annotated type, the same type without its top-level annotation (kept canonical for identity tests). */
    private final SqlType bare;
    private final HostType host;

    private SqlType(Kind kind, int precision, int scale, int maxLength,
                    SqlType element, String name, List<Field> fields) {
        this(kind, precision, scale, maxLength, element, name, fields, null, null, null);
    }
    private SqlType(Kind kind, int precision, int scale, int maxLength,
                    SqlType element, String name, List<Field> fields, EnumLabels labels, String domain, DomainDefinition definition) {
        this(kind, precision, scale, maxLength, element, name, fields, labels, domain, definition,
            domain == null ? null : new SqlType(kind, precision, scale, maxLength, element, name, fields, labels, null, definition, null));
    }
    private SqlType(Kind kind, int precision, int scale, int maxLength,
                    SqlType element, String name, List<Field> fields, EnumLabels labels, String domain, DomainDefinition definition, SqlType bare) {
        this(kind, precision, scale, maxLength, element, name, fields, labels, domain, definition, bare, null);
    }
    private SqlType(Kind kind, int precision, int scale, int maxLength,
                    SqlType element, String name, List<Field> fields, EnumLabels labels, String domain, DomainDefinition definition, SqlType bare, HostType host) {
        this.host = host;
        this.bare = bare;
        this.kind = kind;
        this.precision = precision;
        this.scale = scale;
        this.maxLength = maxLength;
        this.element = element;
        this.name = name;
        this.fields = List.copyOf(fields);
        this.labels = labels;
        this.domain = domain;
        this.definition = definition;
    }

    static SqlType enumType(String name, EnumLabels labels) {
        return new SqlType(Kind.ENUM, -1, -1, -1, null, SqlText.validate(name), List.of(), Objects.requireNonNull(labels), null, null);
    }
    static SqlType domainDefinition(DomainDefinition definition) {
        return new SqlType(Kind.DOMAIN, -1, -1, -1, null, definition.name(), List.of(), null, null, definition);
    }
    /** A by-name domain reference read from a catalog before the domains resolve. */
    static SqlType domainReference(String name) {
        return new SqlType(Kind.DOMAIN, -1, -1, -1, null, name, List.of(), null, null, null);
    }
    EnumLabels labels() { return labels; }
    public List<String> enumLabels() {
        if (kind != Kind.ENUM) throw SqlException.typeMismatch("expected an enum");
        return labels.labels.stream().map(Object::toString).toList();
    }
    public String domainName() { return domain; }
    DomainDefinition definition() { return definition; }
    /** The outermost domain of a Direct domain use, or null. */
    String domain() { return domain; }
    /** This type as a Direct use of domain {@code name}. */
    SqlType withDomain(String name) {
        if (kind == Kind.HOST) return new SqlType(kind, precision, scale, maxLength, element, this.name, fields, labels, name, definition, erased(), host);
        return new SqlType(kind, precision, scale, maxLength, element, this.name, fields, labels, name, definition, erased());
    }
    /** The type with every domain annotation removed at its top level and on array elements (domain.md §2). */
    SqlType erased() {
        if (domain != null) return bare;
        if (kind != Kind.ARRAY || !element.hasDomain()) return this;
        return array(element.erased());
    }
    /** This type with every use of enum {@code replacement}'s name re-resolved to it (enum.md §4). */
    SqlType replacingEnum(SqlType replacement) {
        switch (kind) {
            case ENUM -> { return name.equals(replacement.name()) ? (domain == null ? replacement : replacement.withDomain(domain)) : this; }
            case ARRAY -> {
                SqlType next = element.replacingEnum(replacement);
                return next == element ? this : new SqlType(kind, precision, scale, maxLength, next, name, fields, labels, domain, definition);
            }
            case COMPOSITE, RECORD -> {
                List<Field> next = new java.util.ArrayList<>(); boolean changed = false;
                for (Field field : fields) { SqlType type = field.declaredType().replacingEnum(replacement); changed |= type != field.declaredType(); next.add(new Field(field.name(), type, field.notNull())); }
                return changed ? new SqlType(kind, precision, scale, maxLength, element, name, next, labels, domain, definition) : this;
            }
            case DOMAIN -> {
                DomainDefinition d = definition; SqlType base = d.base().replacingEnum(replacement);
                return base == d.base() ? this : domainDefinition(new DomainDefinition(d.name(), base, d.notNullName(), d.defaultValue(), d.collation(), d.checks()));
            }
            default -> { return this; }
        }
    }
    /** This type with every reference to domain {@code from} renamed {@code to} (domain.md §5 RENAME TO). */
    SqlType renamingDomain(String from, String to) {
        if (domain != null) {
            SqlType inner = bare.renamingDomain(from, to);
            String renamed = domain.equals(from) ? to : domain;
            return inner == bare && renamed.equals(domain) ? this : inner.withDomain(renamed);
        }
        switch (kind) {
            case ARRAY -> { SqlType next = element.renamingDomain(from, to); return next == element ? this : array(next); }
            case COMPOSITE -> {
                List<Field> next = new java.util.ArrayList<>(); boolean changed = false;
                for (Field field : fields) { SqlType type = field.declaredType().renamingDomain(from, to); changed |= type != field.declaredType(); next.add(new Field(field.name(), type, field.notNull())); }
                return changed ? composite(name, next) : this;
            }
            case DOMAIN -> {
                DomainDefinition d = definition; SqlType base = d.base().renamingDomain(from, to);
                if (base == d.base() && !d.name().equals(from)) return this;
                return domainDefinition(new DomainDefinition(d.name().equals(from) ? to : d.name(), base, d.notNullName(), d.defaultValue(), d.collation(), d.checks()));
            }
            default -> { return this; }
        }
    }
    /** Whether this type or its array element carries a domain annotation. */
    boolean hasDomain() { return domain != null || kind == Kind.ARRAY && element.hasDomain(); }

    private static SqlType scalar(Kind kind) {
        return new SqlType(kind, -1, -1, -1, null, null, List.of());
    }

    public static SqlType decimal(int precision, int scale) {
        if (precision < 1 || precision > 1000) throw new SqlException("22023", "NUMERIC precision " + precision + " must be between 1 and 1000");
        if (scale < -1000 || scale > 1000) throw new SqlException("22023", "NUMERIC scale " + scale + " must be between -1000 and 1000");
        return new SqlType(Kind.DECIMAL, precision, scale, -1, null, null, List.of());
    }

    public static SqlType timestamp(boolean zoned, int precision) {
        if (precision < 0) throw new SqlException("42601", "timestamp precision must be non-negative");
        return new SqlType(zoned ? Kind.TIMESTAMPTZ : Kind.TIMESTAMP, Math.min(6, precision), -1, -1, null, null, List.of());
    }
    /** time(p); a declared precision above 6 is reduced to 6. */
    public static SqlType time(int precision) {
        if (precision < 0) throw new SqlException("42601", "time precision must be non-negative");
        return new SqlType(Kind.TIME, Math.min(6, precision), -1, -1, null, null, List.of());
    }
    /** bpchar(n), the blank-padded character type with a length typmod. */
    public static SqlType bpchar(int length) {
        if (length < 1) throw new SqlException("22023", "length for type char must be at least 1");
        if (length > 10_485_760) throw new SqlException("22023", "length for type char cannot exceed 10485760");
        return new SqlType(Kind.BPCHAR, -1, -1, length, null, null, List.of());
    }
    public boolean isString() { return kind == Kind.TEXT || kind == Kind.BPCHAR; }
    public static SqlType interval(int qualifier, int precision) {
        if (qualifier < 0 || qualifier > 13 || precision < -1) throw new SqlException("42601", "invalid interval modifier");
        if (qualifier == 0 && precision == -1) return INTERVAL;
        return new SqlType(Kind.INTERVAL, Math.min(6, precision), qualifier, -1, null, null, List.of());
    }
    public int intervalFields() { return kind == Kind.INTERVAL ? Math.max(0, scale) : 0; }

    public static SqlType varchar(int length) {
        if (length < 1 || length > 10_485_760) {
            throw new SqlException("22023", "invalid varchar length");
        }
        return new SqlType(Kind.TEXT, -1, -1, length, null, null, List.of());
    }

    SqlType withoutModifiers() {
        return switch (kind) {
            case TEXT -> TEXT; case DECIMAL -> DECIMAL; case TIMESTAMP -> TIMESTAMP;
            case TIMESTAMPTZ -> TIMESTAMPTZ; case INTERVAL -> INTERVAL; case TIME -> TIME; case BPCHAR -> BPCHAR; case HOST -> hostBase();
            case ARRAY -> array(element.withoutModifiers()); default -> this;
        };
    }
    public static SqlType array(SqlType element) {
        if (element.kind() == Kind.ARRAY) return element;
        return new SqlType(Kind.ARRAY, -1, -1, -1,
            Objects.requireNonNull(element, "element"), null, List.of());
    }

    public static SqlType range(SqlType element) {
        Objects.requireNonNull(element, "element");
        if (!(element.kind == Kind.I32 || element.kind == Kind.I64 || element.kind == Kind.DECIMAL || element.kind == Kind.DATE
                || element.kind == Kind.TIMESTAMP || element.kind == Kind.TIMESTAMPTZ)) {
            throw new SqlException("42704", "range type does not exist for element: " + element);
        }
        return new SqlType(Kind.RANGE, -1, -1, -1, element, null, List.of());
    }

    public boolean isComposite() { return kind == Kind.COMPOSITE || kind == Kind.RECORD; }
    public static SqlType record(List<Field> fields) {
        return new SqlType(Kind.RECORD, -1, -1, -1, null, null, fields);
    }

    public static SqlType composite(String name, List<Field> fields) {
        return new SqlType(Kind.COMPOSITE, -1, -1, -1, null, SqlText.validate(name), fields);
    }

    /** A use of a host type; {@code typmod} −1 for none (host-types.md §2.5). */
    static SqlType host(HostType type, int typmod) {
        return new SqlType(Kind.HOST, -1, -1, typmod, null, type.name(), List.of(), null, null, null, null, type);
    }
    public boolean isHost() { return kind == Kind.HOST; }
    /** The registered host type of a host use. */
    public HostType hostType() { return host; }
    /** A host use's typmod, −1 for none. */
    int hostTypmod() { return kind == Kind.HOST ? maxLength : -1; }
    /** The class a host use stores in (its class rule's for a typmod). */
    HostType.HostClass hostStorageClass() { return host.useClass(maxLength); }
    /** A host use without its typmod. */
    SqlType hostBase() { return maxLength < 0 ? this : host.type(); }
    /** Whether this type is or contains a host-registered type. */
    boolean containsHost() {
        if (kind == Kind.HOST) return true;
        if (element != null) return element.containsHost();
        for (Field f : fields) if (f.type().containsHost()) return true;
        return false;
    }

    public static SqlType named(String name) {
        for (ScalarCatalog.Fact fact : ScalarCatalog.FACTS) {
            if (!fact.aliases().contains(name)) continue;
            Kind kind;
            // A catalog type this core does not implement (bpchar, time, ...) does not exist here.
            try { kind = Kind.valueOf(fact.id().toUpperCase(Locale.ROOT)); } catch (IllegalArgumentException missing) { throw new SqlException("42704", "type does not exist: " + name); }
            return switch (kind) {
                case BOOLEAN -> BOOLEAN;
                case I16 -> I16;
                case I32 -> I32;
                case I64 -> I64;
                case F32 -> F32;
                case F64 -> F64;
                case TEXT -> TEXT;
                case DECIMAL -> DECIMAL;
                case BYTEA -> BYTEA;
                case UUID -> UUID;
                case DATE -> DATE;
                case TIME -> TIME;
                case BPCHAR -> BPCHAR;
                case TIMESTAMP -> TIMESTAMP;
                case TIMESTAMPTZ -> TIMESTAMPTZ;
                case INTERVAL -> INTERVAL;
                case JSON -> JSON;
                case JSONB -> JSONB;
                case JSONPATH -> JSONPATH;
                default -> throw new IllegalStateException("scalar catalog contains container");
            };
        }
        for (RangeCatalog.Fact fact : RangeCatalog.FACTS) {
            if (fact.aliases().contains(name)) return range(named(fact.element()));
        }
        throw new SqlException("42704", "type does not exist: " + name);
    }

    public Kind kind() { return kind; }
    public int precision() { return precision; }
    public int scale() { return scale; }
    public int maxLength() { return maxLength; }
    public SqlType element() { return element; }
    public String name() { return name; }
    public List<Field> fields() { return fields; }
    public boolean isInteger() { return kind == Kind.I16 || kind == Kind.I32 || kind == Kind.I64; }
    public boolean isFloat() { return kind == Kind.F32 || kind == Kind.F64; }
    public boolean isNumeric() { return isInteger() || isFloat() || kind == Kind.DECIMAL; }

    private static final ScalarCatalog.Fact I16_BOUNDS = integerBounds("i16");
    private static final ScalarCatalog.Fact I32_BOUNDS = integerBounds("i32");
    private static final ScalarCatalog.Fact I64_BOUNDS = integerBounds("i64");

    private static ScalarCatalog.Fact integerBounds(String name) {
        for (ScalarCatalog.Fact fact : ScalarCatalog.FACTS) if (fact.id().equals(name)) return fact;
        throw new IllegalStateException("integer type missing from scalar catalog: " + name);
    }

    public boolean contains(long value) {
        ScalarCatalog.Fact bounds = switch (kind) {
            case I16 -> I16_BOUNDS;
            case I32 -> I32_BOUNDS;
            case I64 -> I64_BOUNDS;
            default -> null;
        };
        return bounds != null && value >= bounds.min() && value <= bounds.max();
    }

    @Override public String toString() {
        return switch (kind) {
            case DECIMAL -> precision < 0 ? "decimal" : "decimal(" + precision + "," + scale + ")";
            case TIMESTAMP, TIMESTAMPTZ -> kind.name().toLowerCase(Locale.ROOT) + (precision < 0 ? "" : "(" + precision + ")");
            case INTERVAL -> "interval" + (intervalFields() == 0 ? "" : " " + DatetimeUnits.QUALIFIERS.get(intervalFields() - 1).name()) + (precision < 0 ? "" : "(" + precision + ")");
            case TEXT -> maxLength < 0 ? "text" : "varchar(" + maxLength + ")";
            case BPCHAR -> maxLength < 0 ? "bpchar" : "bpchar(" + maxLength + ")";
            case TIME -> precision < 0 ? "time" : "time(" + precision + ")";
            case ARRAY -> element + "[]";
            case RANGE -> switch (element.kind) {
                case I32 -> "i32range";
                case I64 -> "i64range";
                case DECIMAL -> "numrange";
                case DATE -> "daterange";
                case TIMESTAMP -> "tsrange";
                case TIMESTAMPTZ -> "tstzrange";
                default -> throw new IllegalStateException("invalid range type");
            };
            case COMPOSITE, ENUM, DOMAIN -> name;
            case HOST -> maxLength < 0 ? name : name + host.typmodOut(maxLength);
            default -> kind.name().toLowerCase(Locale.ROOT);
        };
    }
    /** The declared spelling: a domain use renders by its domain's name (jed_columns.type). */
    String declared() {
        if (domain != null) return domain;
        if (kind == Kind.ARRAY && element.hasDomain()) return element.declared() + "[]";
        return toString();
    }

    @Override public boolean equals(Object other) {
        if (this == other) return true;
        if (!(other instanceof SqlType t)) return false;
        if (kind == Kind.ENUM || kind == Kind.DOMAIN) return kind == t.kind && name.equals(t.name);
        return kind == t.kind && precision == t.precision && scale == t.scale
            && maxLength == t.maxLength && Objects.equals(element, t.element)
            && Objects.equals(name, t.name) && fields.equals(t.fields);
    }

    @Override public int hashCode() {
        if (kind == Kind.ENUM || kind == Kind.DOMAIN) return Objects.hash(kind, name);
        return Objects.hash(kind, precision, scale, maxLength, element, name, fields);
    }
}
