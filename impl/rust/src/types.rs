//! Scalar types (CLAUDE.md §4). Storable: the three signed integers + `text` + `boolean`
//! + `decimal` + `bytea` + `uuid`.
//!
//! Hand-written per CLAUDE.md §5 (the parser/types are irreducibly per-language),
//! but cross-checked against the canonical spec/types/scalars.toml in tests so the
//! two never drift.

/// The storable scalar types: three signed integers, `text`, `boolean`, `decimal`, and
/// `bytea`. Canonical integer names state width in bits (i16/i32/i64); SQL-standard names
/// (smallint/integer/bigint) are accepted aliases. `text` is variable-width UTF-8 with one
/// collation, `C` (byte / code-point order) — spec/design/types.md §11. `boolean` (alias
/// `bool`) stores false/true behind the value codec's 1-byte `bool-byte` body (types.md §9).
/// `decimal` (aliases `numeric`/`dec`) is the exact base-10 numeric (decimal.md). `bytea` is a
/// variable-width binary string (raw bytes), compared by unsigned byte order — §13. The
/// integer accessors `min`/`max`/`rank`/`in_range` panic on the non-integer types; `width_bytes`
/// covers every fixed-width KEYABLE type (the integers, `uuid` → 16, `boolean` → 1, the i64
/// timestamps, the floats, `interval` → 16) but panics on the variable-width / non-key `Text`/
/// `Decimal`/`Bytea`. Callers route the panicking cases through their own paths (the value codec, the
/// comparators), never these, so the panic is an internal-invariant guard.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum ScalarType {
    Int16,
    Int32,
    Int64,
    Text,
    Bool,
    /// Exact base-10 `decimal` / `numeric` (spec/design/decimal.md). Variable-width and
    /// non-integer; the per-column typmod (precision/scale) lives on the `Column`, not here.
    Decimal,
    /// Zoneless wall clock, i64 microseconds since the Unix epoch (spec/design/timestamp.md).
    Timestamp,
    /// UTC instant, i64 microseconds since the Unix epoch (spec/design/timestamp.md).
    Timestamptz,
    /// A span of time — three independent fields (months/days/micros), compared by the canonical
    /// 128-bit span (spec/design/interval.md). Not a key this slice; not fixed-width through the
    /// integer codec.
    Interval,
    /// IEEE 754 binary32 (single precision), `real` (spec/design/float.md). Rank 1 of the float
    /// promotion tower; stored as 4 big-endian IEEE bytes (type code 13). Not a key this slice.
    Float32,
    /// IEEE 754 binary64 (double precision), `double precision` / `float` (spec/design/float.md).
    /// Rank 2 of the float promotion tower; stored as 8 big-endian IEEE bytes (type code 12).
    /// Not a key this slice.
    Float64,
    /// A calendar date — i32 days since the Unix epoch, no time/zone (spec/design/date.md).
    /// Reuses timestamp's calendar core; stored as a 4-byte order-preserving i32 body (type
    /// code 16). A key this slice (the i32 key encoding is exercised, like timestamp).
    Date,
    /// JSON text stored VERBATIM (spec/design/json.md §4): validated well-formed, the original
    /// bytes preserved (whitespace, key order, duplicate keys). On-disk type code 18. Variable-
    /// width, NOT comparable (PG ships no btree/hash opclass — §5), never a key.
    Json,
    /// Canonicalized binary JSON (spec/design/json.md §2): parsed to a tagged-node tree (numbers
    /// exact `Decimal`, object keys deduped last-wins + sorted), stored compactly. On-disk type
    /// code 19. Variable-width; comparable by PG's total btree order (§5); not a key this slice.
    Jsonb,
    /// A compiled SQL/JSON path (spec/design/jsonpath.md, slice P1a): a first-class scalar
    /// (reserved type code 20), built from a `'…'::jsonpath` literal. NOT comparable (PG ships no
    /// opclass — `42883`), and storable from format v75 (jsonpath.md §1): the value, held and stored,
    /// is the canonical normalized source text, compiled per evaluation.
    JsonPath,
    /// The blank-padded character type `bpchar` — `char(n)` / `character(n)` (spec/design/bpchar.md).
    /// A text-shaped value (the same codec, leaf layout and length typmod slot as `Text`, on-disk
    /// type code 23) whose trailing spaces are insignificant to comparison, hashing and keys. The
    /// `char(n)` length lives in the column's `varchar_len`, as `varchar(n)`'s does.
    Bpchar,
    /// A time of day — i64 microseconds since midnight, `0 ..= 24:00:00` (spec/design/time.md). A
    /// `timestamp` for every byte rule (on-disk type code 24, the 8-byte body, the precision typmod
    /// slot, the i64 key encoding), but its own family.
    Time,
    /// No type: the storage carrier of the `bytes(n)` layout class (host-types.md §8: n raw bytes,
    /// compared by unsigned byte order), the scalar a use stores through when it stores in that
    /// class — the preloaded `uuid`'s or a host type's (builtin-registration.md §3.6 item 5). It
    /// names no type, family or catalog token, no value is of it, and no name resolves to it: its
    /// layout row is the class's own (layout.rs), answering `bytes(16)`'s widths
    /// ([`CARRIER_BYTES_WIDTH`]); a use of another width takes `n` from its host layout.
    #[doc(hidden)]
    CarrierBytes,
    /// No type: the storage carrier of the `varbytes` layout class (host-types.md §8:
    /// variable-width raw bytes, compared by unsigned byte order) — the preloaded `bytea`'s or a
    /// host type's. As [`ScalarType::CarrierBytes`], it names no type and no name resolves to it;
    /// its layout row is the class's own (layout.rs).
    #[doc(hidden)]
    CarrierVarbytes,
}

/// The width [`ScalarType::CarrierBytes`]'s layout row answers (`bytes(16)`): a `bytes(n)` use of
/// any other width reads its `n` from its host layout, and a key bound seeks a `bytes(n)` host type
/// by the carrier only at this width ([`crate::host_type::HostLayout::key_scalar`]).
pub(crate) const CARRIER_BYTES_WIDTH: usize = 16;

impl ScalarType {
    /// The single canonical name used in all output (determinism — CLAUDE.md §10).
    pub const fn canonical_name(self) -> &'static str {
        match self {
            ScalarType::Int16 => "i16",
            ScalarType::Int32 => "i32",
            ScalarType::Int64 => "i64",
            ScalarType::Text => "text",
            ScalarType::Bool => "boolean",
            ScalarType::Decimal => "decimal",
            ScalarType::Timestamp => "timestamp",
            ScalarType::Timestamptz => "timestamptz",
            ScalarType::Interval => "interval",
            ScalarType::Float32 => "f32",
            ScalarType::Float64 => "f64",
            ScalarType::Date => "date",
            ScalarType::Json => "json",
            ScalarType::Jsonb => "jsonb",
            ScalarType::JsonPath => "jsonpath",
            ScalarType::Bpchar => "bpchar",
            ScalarType::Time => "time",
            // A class carrier is no type; its name is its class's.
            ScalarType::CarrierBytes => "bytes",
            ScalarType::CarrierVarbytes => "varbytes",
        }
    }

    /// The PostgreSQL name of the type's default B-tree operator class (`btree_opclass` in
    /// spec/types/scalars.toml) — the class every jed B-tree key over the type uses, matched by an
    /// `ON CONFLICT` inference decoration (spec/design/upsert.md §2). `None` for a type with no
    /// B-tree class (json, jsonpath).
    pub fn btree_opclass(self) -> Option<&'static str> {
        Some(match self {
            ScalarType::Int16 => "int2_ops",
            ScalarType::Int32 => "int4_ops",
            ScalarType::Int64 => "int8_ops",
            ScalarType::Text => "text_ops",
            ScalarType::Bool => "bool_ops",
            ScalarType::Decimal => "numeric_ops",
            ScalarType::Timestamp => "timestamp_ops",
            ScalarType::Timestamptz => "timestamptz_ops",
            ScalarType::Interval => "interval_ops",
            ScalarType::Float32 => "float4_ops",
            ScalarType::Float64 => "float8_ops",
            ScalarType::Date => "date_ops",
            ScalarType::Jsonb => "jsonb_ops",
            ScalarType::Bpchar => "bpchar_ops",
            ScalarType::Time => "time_ops",
            // A class carrier names no type and so no class; `uuid_ops` and `bytea_ops` are named
            // by the scalarless types themselves (builtin-registration.md §3.6 item 5).
            ScalarType::Json
            | ScalarType::JsonPath
            | ScalarType::CarrierBytes
            | ScalarType::CarrierVarbytes => return None,
        })
    }

    /// Resolve a type name (canonical or alias) to a type, by exact (folded) name (grammar.md §3).
    /// Returns None for an unknown name. Canonical names state width in bits under the
    /// `i`/`f` prefix (i16/i32/i64, f32/f64 — the Rust/Zig convention). Accepted aliases:
    /// the SQL-standard words (smallint/int/integer/bigint, real/double precision/float)
    /// AND PG's byte-shorthand (int2/int4/int8, float4/float8). The byte-shorthand is safe
    /// to accept precisely BECAUSE of the `i`/`f` prefix: jed's bit-namespace (`i8`…`i64`)
    /// is lexically disjoint from PG's byte-namespace (`int2`…`int8`), so `int8` → i64 with
    /// no collision and a future 8-bit `i8` stays free (spec/design/types.md §11; CLAUDE.md
    /// §1/§4). The two-word `character varying` alias is recognized here, though this slice's
    /// parser only produces single-word type names (a documented narrowing — types.md §11).
    pub fn from_name(name: &str) -> Option<ScalarType> {
        match name {
            "i16" | "smallint" | "int2" => Some(ScalarType::Int16),
            "i32" | "int" | "integer" | "int4" => Some(ScalarType::Int32),
            "i64" | "bigint" | "int8" => Some(ScalarType::Int64),
            "text" | "varchar" | "string" | "character varying" => Some(ScalarType::Text),
            "boolean" | "bool" => Some(ScalarType::Bool),
            "decimal" | "numeric" | "dec" => Some(ScalarType::Decimal),
            "timestamp" | "timestamp without time zone" => Some(ScalarType::Timestamp),
            "timestamptz" | "timestamp with time zone" => Some(ScalarType::Timestamptz),
            "interval" => Some(ScalarType::Interval),
            // Float promotion tower (spec/design/float.md §2). Canonical ids state width in bits
            // (f32/f64); the SQL-standard names (real, double precision, float) and PG's
            // byte-shorthand (float4/float8) are aliases. A bare `float` (no precision) is double
            // precision in PG — NOT 32-bit. The `float(p)` precision typmod is not accepted.
            "f32" | "real" | "float4" => Some(ScalarType::Float32),
            "f64" | "double precision" | "float" | "float8" => Some(ScalarType::Float64),
            "date" => Some(ScalarType::Date),
            "json" => Some(ScalarType::Json),
            "jsonb" => Some(ScalarType::Jsonb),
            "jsonpath" => Some(ScalarType::JsonPath),
            // The unbounded blank-padded type (bpchar.md §1). The `char` / `character` / `nchar`
            // spellings are type-grammar keywords the parser turns into `bpchar` with a length, so
            // a quoted "char" reaches here as an unknown name.
            "bpchar" => Some(ScalarType::Bpchar),
            // The time-of-day type (time.md). `time with time zone` / `timetz` are not implemented
            // (a maintainer decision) — the type-name resolver reports them 0A000.
            "time" | "time without time zone" => Some(ScalarType::Time),
            _ => None,
        }
    }

    /// Whether this is the variable-width `text` type (vs. a fixed-width integer).
    pub fn is_text(self) -> bool {
        matches!(self, ScalarType::Text)
    }

    /// Whether this is the blank-padded `bpchar` type (spec/design/bpchar.md).
    pub fn is_bpchar(self) -> bool {
        matches!(self, ScalarType::Bpchar)
    }

    /// Whether this type stores a `text`-shaped value — `text` or `bpchar`: the same value codec,
    /// leaf regions, large-value forms and length typmod slot (spec/fileformat/format.md v60). Only
    /// the key and the comparison differ (bpchar.md §4).
    pub fn is_text_like(self) -> bool {
        matches!(self, ScalarType::Text | ScalarType::Bpchar)
    }

    /// Whether this is the `boolean` type.
    pub fn is_bool(self) -> bool {
        matches!(self, ScalarType::Bool)
    }

    /// Whether this is the exact `decimal` type.
    pub fn is_decimal(self) -> bool {
        matches!(self, ScalarType::Decimal)
    }

    /// Whether this type's values are text that must be UTF-8 (`text`/`varchar`, `bpchar`, `json`,
    /// `jsonpath`): a host lane result of one is UTF-8 checked (layout-classes.md §13.7 item 5,
    /// extensibility.md §4.2.1).
    pub(crate) fn output_is_utf8_text(self) -> bool {
        matches!(
            self,
            ScalarType::Text | ScalarType::Bpchar | ScalarType::Json | ScalarType::JsonPath
        )
    }

    /// Whether this is the `varbytes` class's storage carrier: a `bytea` or `varbytes` host use's
    /// scalar (builtin-registration.md §3.6 item 5).
    pub(crate) fn is_varbytes_carrier(self) -> bool {
        matches!(self, ScalarType::CarrierVarbytes)
    }

    /// Whether this is a layout class's storage carrier, which names no type (builtin-registration.md
    /// §3.6 item 5).
    pub(crate) fn is_carrier(self) -> bool {
        matches!(self, ScalarType::CarrierBytes | ScalarType::CarrierVarbytes)
    }

    /// Whether this is the zoneless `timestamp` type.
    pub fn is_timestamp(self) -> bool {
        matches!(self, ScalarType::Timestamp)
    }

    /// Whether this is the UTC-instant `timestamptz` type.
    pub fn is_timestamptz(self) -> bool {
        matches!(self, ScalarType::Timestamptz)
    }

    /// Whether this is the `interval` (span) type.
    pub fn is_interval(self) -> bool {
        matches!(self, ScalarType::Interval)
    }

    /// Whether this is the `date` (calendar date) type.
    pub fn is_date(self) -> bool {
        matches!(self, ScalarType::Date)
    }

    /// Whether this is the `time` (time of day) type.
    pub fn is_time(self) -> bool {
        matches!(self, ScalarType::Time)
    }

    /// Whether this is the verbatim-text `json` type.
    pub fn is_json(self) -> bool {
        matches!(self, ScalarType::Json)
    }

    /// Whether this is the canonicalized-binary `jsonb` type.
    pub fn is_jsonb(self) -> bool {
        matches!(self, ScalarType::Jsonb)
    }

    /// Whether this is the compiled SQL/JSON path type `jsonpath`.
    pub fn is_jsonpath(self) -> bool {
        matches!(self, ScalarType::JsonPath)
    }

    /// Whether this scalar has an order-preserving **key** encoding (spec/design/encoding.md §2): a
    /// scalar with an equality (`json` and `jsonpath` have none and so no key, layout-classes.md
    /// §13.3 item 4), except `jsonb`, whose key is authored but deferred (§2.13) — kept by name
    /// (layout-classes.md §13.7 7j item 3). Used by the composite key gate (§2.15) and the
    /// container-element gates — a composite field or an array element of a non-keyable scalar
    /// makes the whole key `0A000`. Mirrors the `Type`-level
    /// [`is_keyable_scalar`](crate::executor::is_keyable_scalar).
    pub fn is_keyable(self) -> bool {
        self.has_equality() && self != ScalarType::Jsonb
    }

    /// Whether this is the `f32` (binary32) type.
    pub fn is_float32(self) -> bool {
        matches!(self, ScalarType::Float32)
    }

    /// Whether this is the `f64` (binary64) type.
    pub fn is_float64(self) -> bool {
        matches!(self, ScalarType::Float64)
    }

    /// Whether this is one of the two float (binary) types — the float family
    /// (spec/design/float.md §2).
    pub fn is_float(self) -> bool {
        matches!(self, ScalarType::Float32 | ScalarType::Float64)
    }

    /// Whether this is one of the fixed-width signed integer types.
    pub fn is_integer(self) -> bool {
        matches!(
            self,
            ScalarType::Int16 | ScalarType::Int32 | ScalarType::Int64
        )
    }

    /// Fixed storage width in bytes — the KEY-encoding width, the bare key body, no presence tag —
    /// of a type whose layout class has a constant key width (layout-classes.md §3): bool 1, int16
    /// 2, int32 4, int64 8 (the integers, date, time and the two timestamps), float32 4, float64 8,
    /// bytes(n) n (uuid 16), interval 16. Used by the index tail-slot skip (each self-delimiting
    /// component is `0x01` NULL or `0x00` + this many bytes) and the fixed-width value codecs. Its
    /// planner consumers (the tail-slot skip, the table-key peel, the foreign-key reverse tail, the
    /// adjacency merge of key intervals, the estimator's key width, the streaming top-k) only skip,
    /// compare or count key bytes. A float, bytes(n) or interval body is not an integer: callers
    /// branch on the type before the integer decode path (and interval's key is a lossy span, never
    /// decoded). Calling it on a type without such a width (a variable-width class) is a bug.
    pub fn width_bytes(self) -> usize {
        match self.class_key_width() {
            0 => unreachable!(
                "{} has no fixed key width (variable-width class)",
                self.canonical_name()
            ),
            w => w,
        }
    }

    /// Whether this scalar has a fixed KEY-encoding width — exactly the types `width_bytes` returns
    /// a value for. These two MUST agree: any caller that skips a key component by `width_bytes`
    /// (the index tail-slot skip, executor.rs) is sound only when this returns true, so the
    /// index-bound pushdown gates on it (a variable-width tail column ⇒ no pushdown, full scan
    /// instead).
    pub fn is_fixed_width(self) -> bool {
        self.class_key_width() > 0
    }

    /// Inclusive minimum value (integer-only).
    pub fn min(self) -> i64 {
        match self {
            ScalarType::Int16 => i16::MIN as i64,
            ScalarType::Int32 => i32::MIN as i64,
            ScalarType::Int64 => i64::MIN,
            ScalarType::Text
            | ScalarType::Bpchar
            | ScalarType::Bool
            | ScalarType::Decimal
            | ScalarType::CarrierVarbytes
            | ScalarType::CarrierBytes
            | ScalarType::Timestamp
            | ScalarType::Timestamptz
            | ScalarType::Interval
            | ScalarType::Float32
            | ScalarType::Float64
            | ScalarType::Date
            | ScalarType::Time
            | ScalarType::Json
            | ScalarType::Jsonb
            | ScalarType::JsonPath => {
                unreachable!(
                    "text/boolean/decimal/bytea/uuid/timestamp/interval/float/date/json/jsonb have no integer range"
                )
            }
        }
    }

    /// Inclusive maximum value (integer-only).
    pub fn max(self) -> i64 {
        match self {
            ScalarType::Int16 => i16::MAX as i64,
            ScalarType::Int32 => i32::MAX as i64,
            ScalarType::Int64 => i64::MAX,
            ScalarType::Text
            | ScalarType::Bpchar
            | ScalarType::Bool
            | ScalarType::Decimal
            | ScalarType::CarrierVarbytes
            | ScalarType::CarrierBytes
            | ScalarType::Timestamp
            | ScalarType::Timestamptz
            | ScalarType::Interval
            | ScalarType::Float32
            | ScalarType::Float64
            | ScalarType::Date
            | ScalarType::Time
            | ScalarType::Json
            | ScalarType::Jsonb
            | ScalarType::JsonPath => {
                unreachable!(
                    "text/boolean/decimal/bytea/uuid/timestamp/interval/float/date/json/jsonb have no integer range"
                )
            }
        }
    }

    /// Promotion-tower rank within a family (spec/types/compare.toml, spec/design/float.md §2):
    /// the integer tower i16(1) < i32(2) < i64(3), and the *separate* float tower
    /// f32(1) < f64(2). The two towers never mix — `promote` only ever compares ranks
    /// among types of one family — so the float values reuse the small-integer slots safely.
    /// Non-tower types (text/boolean/decimal/bytea/uuid/timestamp/interval) have no rank.
    pub fn rank(self) -> u8 {
        match self {
            ScalarType::Int16 => 1,
            ScalarType::Int32 => 2,
            ScalarType::Int64 => 3,
            // The float tower (independent of the integer tower above).
            ScalarType::Float32 => 1,
            ScalarType::Float64 => 2,
            ScalarType::Text
            | ScalarType::Bpchar
            | ScalarType::Bool
            | ScalarType::Decimal
            | ScalarType::CarrierVarbytes
            | ScalarType::CarrierBytes
            | ScalarType::Timestamp
            | ScalarType::Timestamptz
            | ScalarType::Interval
            | ScalarType::Date
            | ScalarType::Time
            | ScalarType::Json
            | ScalarType::Jsonb
            | ScalarType::JsonPath => {
                unreachable!(
                    "text/boolean/decimal/bytea/uuid/timestamp/interval/date/json/jsonb have no promotion rank"
                )
            }
        }
    }

    /// Whether `v` fits in this type's inclusive range (integer-only).
    pub fn in_range(self, v: i64) -> bool {
        v >= self.min() && v <= self.max()
    }

    /// Every scalar member (no class carrier), for exhaustive iteration.
    pub const fn all() -> [ScalarType; 17] {
        [
            ScalarType::Int16,
            ScalarType::Int32,
            ScalarType::Int64,
            ScalarType::Text,
            ScalarType::Bool,
            ScalarType::Decimal,
            ScalarType::Timestamp,
            ScalarType::Timestamptz,
            ScalarType::Interval,
            ScalarType::Float32,
            ScalarType::Float64,
            ScalarType::Date,
            ScalarType::Json,
            ScalarType::Jsonb,
            ScalarType::JsonPath,
            ScalarType::Bpchar,
            ScalarType::Time,
        ]
    }

    /// How many scalars there are, the class carriers included: the size of a table indexed by
    /// discriminant (the carriers are last).
    pub(crate) const COUNT: usize = ScalarType::all().len() + 2;
}

/// A decimal column's type modifier — `numeric(precision, scale)`. `precision >= 1`; an
/// unconstrained `numeric` column carries `None` (spec/design/decimal.md §2). Validated at
/// resolve (1 <= precision <= 1000, -1000 <= scale <= 1000; else 22023).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub struct DecimalTypmod {
    pub precision: u16,
    /// `-1000 ..= 1000`, independent of the precision (PostgreSQL 15+; decimal.md §2).
    pub scale: i16,
}

/// A `timestamp(p)` / `timestamptz(p)` / interval type modifier (spec/design/timestamp.md §8,
/// interval.md §6.1). A timestamp always carries a precision and no qualifier; an interval carries
/// a field qualifier (`interval DAY TO SECOND`), a precision (`interval(3)`), or both
/// (`interval DAY TO SECOND(3)`). An unmodified column carries `None` instead of this struct.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub struct TemporalTypmod {
    /// The interval field qualifier's stable code (spec/types/datetime_units.toml
    /// `interval_qualifier`, 1..=13), or 0 for none — always 0 for a timestamp.
    pub fields: u8,
    /// The fractional-second precision, 0..=6, or `None` for full (microsecond) precision.
    pub precision: Option<u8>,
}

/// A column / value type: either a built-in `ScalarType` or a reference to a user-defined
/// **composite** (row) type (spec/design/composite.md). This is the *open* wrapper above the
/// closed `ScalarType` enum (CLAUDE.md §4): the scalar set stays a fixed compiled-in enum, but a
/// column type can now also name a composite living in the database's type catalog. Referenced by
/// name (byte-exactly, like a table) — the resolved field list lives once in the catalog
/// (S2+), not inline here. Not `Copy` (it carries a name); scalar-only paths call `scalar()`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum Type {
    Scalar(ScalarType),
    Composite(CompositeRef),
    /// A **structural** array type over an element type (spec/design/array.md): `i32[]`. The
    /// element type is carried inline (not a catalog reference like `Composite`) — `T[]` exists for
    /// every element type with no DDL and no catalog object. The element is a scalar or composite,
    /// never another array (multidimensionality is a value property, not array-of-array — §2).
    Array(Box<Type>),
    /// A **structural** range type over a scalar element/subtype (spec/design/ranges.md): the six
    /// built-in PostgreSQL range types. Like `Array`, the element `Type` is carried inline (not a
    /// catalog reference); unlike array, the element is restricted to the six scalar subtypes that
    /// have a range (i32/i64/decimal/timestamp/timestamptz/date — `ranges.toml`), never a composite,
    /// array, or another range. The canonical name comes from `ranges.toml` (`i32` → `i32range`).
    Range(Box<Type>),
    /// An **anonymous** composite — PostgreSQL's `record`, the type of a `ROW(…)` result — carrying
    /// its `(field name, field type)` list inline (spec/design/composite.md §1). Structural like
    /// `Array`: two records are the same type iff their field lists are equal. Only a derived
    /// relation's synthetic column (a CTE, derived table, `VALUES` list, or view output) has this
    /// type; it is never stored — no table, composite field, or file carries it.
    Record(Vec<(String, Type)>),
    /// A reference to a user-defined **enum** type in the database's type catalog
    /// (spec/design/enum.md) — by name, like `Composite`; the label table lives once in the catalog.
    Enum(EnumRef),
    /// A **host type** registered on the environment (spec/design/host-types.md): its persisted
    /// identity, bound to the environment's entry. A `bytea` for every byte rule (§8).
    Host(crate::host_type::HostTypeRef),
}

/// A by-name reference to an enum type in the database's type catalog (spec/design/enum.md).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct EnumRef {
    pub name: String,
}

/// A by-name reference to a composite type in the database's type catalog. The display name is
/// case-preserved; lookups lowercase it (the table-name convention).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CompositeRef {
    pub name: String,
}

impl Type {
    /// The inner scalar type. Scalar-only paths (the integer codec, the scalar value codec, the
    /// scalar resolver) call this; a composite column reaches those paths only after the caller
    /// has branched on `is_composite`, so a composite here is an engine-invariant violation.
    pub fn scalar(&self) -> ScalarType {
        match self {
            Type::Scalar(s) => *s,
            Type::Composite(r) => unreachable!(
                "composite type {} used where a scalar was expected; the composite path must \
                 branch before this point (spec/design/composite.md)",
                r.name
            ),
            Type::Array(_) => unreachable!(
                "array type used where a scalar was expected; the array path must branch before \
                 this point (spec/design/array.md)"
            ),
            Type::Range(_) => unreachable!(
                "range type used where a scalar was expected; the range path must branch before \
                 this point (spec/design/ranges.md)"
            ),
            Type::Record(_) => unreachable!(
                "record type used where a scalar was expected; the composite path must branch \
                 before this point (spec/design/composite.md)"
            ),
            Type::Enum(r) => unreachable!(
                "enum type {} used where a scalar was expected; the enum path must branch before \
                 this point (spec/design/enum.md)",
                r.name
            ),
            // A host type takes every byte rule of its class's carrier scalar
            // (spec/design/host-types.md §8).
            Type::Host(h) => h.layout.carrier(),
        }
    }

    /// The inner scalar type, or `None` for a composite/array/range.
    pub fn as_scalar(&self) -> Option<ScalarType> {
        match self {
            Type::Scalar(s) => Some(*s),
            Type::Composite(_)
            | Type::Array(_)
            | Type::Range(_)
            | Type::Record(_)
            | Type::Enum(_)
            | Type::Host(_) => None,
        }
    }

    /// The built-in scalar this type is: a scalar's own, or the scalar a preloaded host type's
    /// catalog family names (`uuid`, `bytea` — host-types.md §2.2), so a rule that reads a built-in
    /// type's scalar reads a preloaded type's as before it was preloaded. `None` for every other
    /// type.
    pub(crate) fn builtin_scalar(&self) -> Option<ScalarType> {
        match self {
            Type::Host(h) => h.entry.as_ref().and_then(|e| e.family_scalar()),
            _ => self.as_scalar(),
        }
    }

    /// Whether `self` and `other`, equal types, also record the same host uses: each host leaf's
    /// typmod and the class it stores in (host-types.md §2.5, §8; layout-classes.md §13.7 7i), which
    /// type equality ignores. A persisted catalog entry that differs only there must still be
    /// rewritten.
    pub(crate) fn same_host_uses(&self, other: &Type) -> bool {
        match (self, other) {
            (Type::Host(a), Type::Host(b)) => a.typmod == b.typmod && a.layout == b.layout,
            (Type::Array(a), Type::Array(b)) | (Type::Range(a), Type::Range(b)) => {
                a.same_host_uses(b)
            }
            (Type::Record(a), Type::Record(b)) => {
                a.len() == b.len() && a.iter().zip(b).all(|(x, y)| x.1.same_host_uses(&y.1))
            }
            _ => true,
        }
    }

    /// The scalar key form a bound detector seeks the type by (indexes.md §5.1): the type's own
    /// scalar, or a host type's class key scalar (host-types.md §8).
    /// `None` for a type no bound seeks (composite, array, range, record, enum). A host key never
    /// meets a bytea operand: a comparison pairs a host type only with itself (host-types.md §3).
    pub(crate) fn key_scalar(&self) -> Option<ScalarType> {
        match self {
            Type::Host(h) => Some(h.layout.key_scalar()),
            _ => self.as_scalar(),
        }
    }

    /// The type's constant key width for the planner's fixed-width key paths (the table-key peel,
    /// the foreign-key reverse tail, the adjacency merge, the estimator's key width, top-k
    /// admission): a scalar's [`ScalarType::width_bytes`], a host type's class key width
    /// (host-types.md §8). 0 for every other type. Every consumer only skips, compares or counts key
    /// bytes — none decodes a value from them, so interval's lossy span key (1 month and 30 days
    /// share it) is admitted.
    pub(crate) fn peel_width(&self) -> usize {
        match self {
            Type::Scalar(s) => s.class_key_width(),
            Type::Host(h) => h.layout.key_width(),
            _ => 0,
        }
    }

    /// Whether this is a host type (spec/design/host-types.md).
    pub fn is_host(&self) -> bool {
        matches!(self, Type::Host(_))
    }

    /// Whether this is a host-registered type or an array of one — the column types an
    /// attached-database table refuses (0A000, host-types.md §4). A preloaded type (`uuid`, `bytea`) is
    /// always available, so it is admitted (host-types.md §2.2).
    pub(crate) fn has_host(&self) -> bool {
        match self {
            Type::Array(e) => e.has_host(),
            Type::Host(h) => !h.preloaded(),
            _ => false,
        }
    }

    /// The `Type` of scalar `s`: the scalar, except that the scalars the `uuid` and `bytea` catalog
    /// families name are the preloaded `uuid` and `bytea` types (host-types.md §2.2,
    /// layout-classes.md §13.7). Every other built-in scalar's catalog type (an integer's, a
    /// temporal type's, `boolean`'s, a float's, a string type's, `decimal`'s, `interval`'s, a json
    /// type's) is its own scalar, which names its inline preloaded entry
    /// ([`crate::host_type::preloaded_of_scalar`]): its values stay inline, so it never runs on the
    /// host path (§13.7 7b–7j). `text`, `bpchar`, `json` and `jsonpath` share `bytea`'s class but
    /// not its body form.
    pub(crate) fn of_scalar(s: ScalarType) -> Type {
        Type::Scalar(s)
    }

    /// The built-in type `name` (canonical or alias) names: a scalar member's, or a scalarless
    /// built-in's entry (`uuid`, `bytea`: builtin-registration.md §3.6 item 5). `None` for any other
    /// name.
    pub(crate) fn builtin_named(name: &str) -> Option<Type> {
        if let Some(s) = ScalarType::from_name(name) {
            return Some(Type::Scalar(s));
        }
        crate::host_type::scalarless_builtin_named(name)
            .map(|e| Type::Host(crate::host_type::HostTypeRef::of_entry(e)))
    }

    /// The catalog type of host type entry `e`: the host path, except that an inline preloaded
    /// type's catalog type (every built-in scalar's but `uuid`'s and `bytea`'s) is its own scalar
    /// (never its class's carrier), bound to the entry (layout-classes.md §13.7 7b–7j).
    pub(crate) fn of_entry(e: &crate::host_type::HostEntry) -> Type {
        match e.inline_scalar() {
            Some(s) => Type::Scalar(s),
            None => Type::Host(crate::host_type::HostTypeRef::of_entry(e)),
        }
    }

    /// The preloaded `bytea` type (layout-classes.md §13.7).
    pub(crate) fn bytea() -> Type {
        Type::Host(crate::host_type::bytea_type_ref())
    }

    /// The preloaded `uuid` type (host-types.md §2.2, layout-classes.md §13.2).
    pub(crate) fn uuid() -> Type {
        Type::Host(crate::host_type::uuid_type_ref())
    }

    /// Whether this is the preloaded `uuid` type (host-types.md §2.2).
    pub(crate) fn is_uuid_type(&self) -> bool {
        matches!(self, Type::Host(h) if h.entry.as_ref().is_some_and(|e| e.is_uuid()))
    }

    /// Whether this is an enum type.
    pub fn is_enum(&self) -> bool {
        matches!(self, Type::Enum(_))
    }

    /// The enum type this type references, looking through **one** array level (`mood` for both
    /// `mood` and `mood[]`) — the enum mirror of [`Type::composite_ref`].
    pub fn enum_ref(&self) -> Option<&EnumRef> {
        match self {
            Type::Enum(r) => Some(r),
            Type::Array(elem) => elem.enum_ref(),
            _ => None,
        }
    }

    /// The user-defined type (composite or enum) this type names, looking through one array
    /// level — what `DROP TYPE` dependency tracking matches (composite.md §7, enum.md §1.2).
    pub fn user_type_name(&self) -> Option<&str> {
        self.composite_ref()
            .map(|r| r.name.as_str())
            .or_else(|| self.enum_ref().map(|r| r.name.as_str()))
    }

    /// Whether this is a composite (user-defined row) type.
    pub fn is_composite(&self) -> bool {
        matches!(self, Type::Composite(_))
    }

    /// Whether this is an array type.
    pub fn is_array(&self) -> bool {
        matches!(self, Type::Array(_))
    }

    /// The element type of an array, or `None` if not an array.
    pub fn array_element(&self) -> Option<&Type> {
        match self {
            Type::Array(elem) => Some(elem),
            _ => None,
        }
    }

    /// The composite type this type references, looking through **one** array level — `addr` for
    /// both `addr` and `addr[]`, `None` for a scalar or a `scalar[]`. There can be at most one
    /// (arrays are over a single element; composites are referenced by name, never inlined), so the
    /// dependency-tracking (`DROP TYPE`) and two-pass-load validation paths use this to find a
    /// composite reference whether it is direct or wrapped in an array field/column
    /// (spec/design/array.md §12 — the array-of-composite nesting).
    pub fn composite_ref(&self) -> Option<&CompositeRef> {
        match self {
            Type::Composite(r) => Some(r),
            Type::Array(elem) => elem.composite_ref(),
            // A range's element is always a scalar subtype (never a composite), so a range never
            // carries a composite reference (spec/design/ranges.md §2).
            Type::Scalar(_) | Type::Range(_) | Type::Enum(_) | Type::Host(_) => None,
            // A record's fields come from a query, never from the catalog's dependency graph, so
            // a record never pins a composite against `DROP TYPE` (it is never stored).
            Type::Record(_) => None,
        }
    }

    /// Whether this is a range type.
    pub fn is_range(&self) -> bool {
        matches!(self, Type::Range(_))
    }

    /// The element (subtype) of a range, or `None` if not a range.
    pub fn range_element(&self) -> Option<&Type> {
        match self {
            Type::Range(elem) => Some(elem),
            _ => None,
        }
    }

    /// This type's canonical name for output / error messages — the scalar's canonical name, the
    /// composite's name, or `<elem>[]` for an array. Owned because an array name is computed
    /// structurally (spec/design/array.md §1: one canonical name per type, dimension-agnostic).
    pub fn canonical_name(&self) -> String {
        match self {
            Type::Scalar(s) => s.canonical_name().to_string(),
            Type::Composite(r) => r.name.clone(),
            Type::Enum(r) => r.name.clone(),
            Type::Host(h) => h.name.clone(),
            Type::Record(_) => "record".to_string(),
            Type::Array(elem) => format!("{}[]", elem.canonical_name()),
            // A range's canonical name comes from ranges.toml keyed by the element (i32 → i32range).
            Type::Range(elem) => crate::range::range_name_for_element(elem.scalar())
                .map(|n| n.to_string())
                .unwrap_or_else(|| format!("range<{}>", elem.canonical_name())),
        }
    }

    // Scalar-predicate delegates. A composite answers `false` to every scalar predicate — it is
    // none of these families — so keyability checks (`is_integer || is_uuid || …`) correctly
    // reject a composite (0A000), and family branches fall through to their composite handling.
    pub fn is_integer(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_integer())
    }
    pub fn is_decimal(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_decimal())
    }
    pub fn is_float(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_float())
    }
    pub fn is_bool(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_bool())
    }
    pub fn is_text(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_text())
    }
    /// Whether this is `text` or `bpchar` — a text-shaped scalar (spec/design/bpchar.md §8).
    pub fn is_text_like(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_text_like())
    }
    /// Whether this type carries a collation (spec/design/collation.md §1): text or bpchar, or an
    /// array of either (an array of a collatable type is itself collatable, PostgreSQL's rule).
    pub fn is_collatable(&self) -> bool {
        match self {
            Type::Array(e) => e.is_text_like(),
            _ => self.is_text_like(),
        }
    }
    /// Whether this is the `bytea` type, the preloaded host type (layout-classes.md §13.7).
    pub fn is_bytea(&self) -> bool {
        matches!(self, Type::Host(h) if h.entry.as_ref().is_some_and(|e| e.is_bytea()))
    }
    pub fn is_timestamp(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_timestamp())
    }
    pub fn is_timestamptz(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_timestamptz())
    }
    pub fn is_date(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_date())
    }
    pub fn is_time(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_time())
    }
    pub fn is_interval(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_interval())
    }
    pub fn is_json(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_json())
    }
    /// Whether this type has an equality, and so an order (layout-classes.md §13.3): false for a
    /// scalar whose scalars.toml row says `equality = "none"` (json, jsonpath) and a host type
    /// registered not comparable (host-types.md §2.3). A container is not looked into.
    pub(crate) fn equatable(&self) -> bool {
        match self {
            Type::Host(h) => h.layout.comparable(),
            Type::Scalar(s) => s.has_equality(),
            _ => true,
        }
    }
    /// Whether this is a host type, or an array of one, recorded with a custom key whose host code
    /// this environment lacks (host-types.md §2.3, §9): its keys cannot be derived.
    pub(crate) fn custom_key_unavailable(&self) -> bool {
        let h = match self {
            Type::Host(h) => h,
            Type::Array(e) => match &**e {
                Type::Host(h) => h,
                _ => return false,
            },
            _ => return false,
        };
        h.layout.custom_key() && h.entry.as_ref().is_none_or(|e| e.key.is_none())
    }
    pub fn is_jsonb(&self) -> bool {
        matches!(self, Type::Scalar(s) if s.is_jsonb())
    }
}
