package jed

// ScalarType is a storable scalar type (CLAUDE.md §4): the three signed integers, text,
// and boolean. Hand-written per CLAUDE.md §5, cross-checked against spec/types/scalars.toml
// in tests so the two never drift. The integer-only accessors (WidthBytes/Min/Max/Rank/
// InRange) return their zero value for Text/Bool; callers route those through their own
// paths (the value codec, the comparators), never these.
type scalarType uint8

const (
	// Int16 is i16 / smallint (PG byte-shorthand alias int2).
	scalarInt16 scalarType = iota
	// Int32 is i32 / int / integer (PG byte-shorthand alias int4).
	scalarInt32
	// Int64 is i64 / bigint (PG byte-shorthand alias int8).
	scalarInt64
	// Text is text / varchar / string: variable-width UTF-8, collation C (byte /
	// code-point order — spec/design/types.md §11).
	scalarText
	// Bool is boolean / bool: false/true stored as the value codec's 1-byte bool-byte
	// (spec/design/types.md §9).
	scalarBool
	// DecimalType is the exact base-10 decimal / numeric (spec/design/decimal.md). Variable-
	// width and non-integer; the per-column typmod (precision/scale) lives on the Column, not
	// here. (Named DecimalType, not Decimal, because Decimal is the value struct.)
	scalarDecimal
	// Timestamp is the zoneless wall clock, i64 microseconds since the Unix epoch
	// (spec/design/timestamp.md).
	scalarTimestamp
	// Timestamptz is the UTC instant, i64 microseconds since the Unix epoch.
	scalarTimestamptz
	// IntervalType is a span of time — three independent fields (months/days/micros), compared
	// by the canonical 128-bit span (spec/design/interval.md). Not a key this slice; not
	// serialized through the fixed-width integer codec. (Named IntervalType, not Interval,
	// because Interval is the value struct.)
	scalarInterval
	// Float32 is IEEE 754 binary32 / real (spec/design/float.md): the lower rung of the float
	// promotion tower (rank 1, 4 bytes). Approximate, admits NaN/±Infinity, compared by the PG
	// total order (NOT raw IEEE). Storable; never a key (float PRIMARY KEY → 0A000).
	scalarFloat32
	// Float64 is IEEE 754 binary64 / double precision / float (rank 2, 8 bytes). Same family as
	// f32; a mixed-width float op promotes to f64 (the only implicit float edge).
	scalarFloat64
	// Date is a calendar date — i32 days since the Unix epoch, no time/zone
	// (spec/design/date.md). Reuses timestamp's calendar core; stored as a 4-byte order-preserving
	// i32 body (type code 16). A key this slice (the i32 key encoding is exercised).
	scalarDate
	// Json is JSON text stored VERBATIM (spec/design/json.md §4): validated well-formed, the original
	// bytes preserved (whitespace, key order, duplicate keys). On-disk type code 18. Variable-width,
	// NOT comparable (PG ships no btree/hash opclass — §5), never a key.
	scalarJson
	// Jsonb is canonicalized binary JSON (spec/design/json.md §2): parsed to a tagged-node tree
	// (numbers exact Decimal, object keys deduped last-wins + sorted), stored compactly. On-disk type
	// code 19. Variable-width; comparable by PG's total btree order (§5); not a key this slice.
	scalarJsonb
	// JsonPathType is a compiled SQL/JSON path (spec/design/jsonpath.md, slice P1a): a first-class
	// scalar (reserved on-disk type code 20), built from a '…'::jsonpath literal. NOT comparable (PG
	// ships no opclass — 42883), and storable from format v75 (jsonpath.md §1): the value, held and
	// stored, is the canonical normalized source text, compiled per evaluation. (Named
	// JsonPathType, not JsonPath, because JsonPath is the compiled-path struct in jsonpath.go.)
	scalarJsonPath
	// Bpchar is the blank-padded character type `bpchar` — `char(n)` / `character(n)`
	// (spec/design/bpchar.md). A text-shaped value (the same codec, leaf layout and length typmod
	// slot as Text, on-disk type code 23) whose trailing spaces are insignificant to comparison,
	// hashing and keys. The `char(n)` length lives in the column's varchar length, as `varchar(n)`'s
	// does.
	scalarBpchar
	// Time is a time of day — i64 microseconds since midnight, 0 ..= 24:00:00
	// (spec/design/time.md). A timestamp for every byte rule (on-disk type code 24, the 8-byte body,
	// the precision typmod slot, the i64 key encoding), but its own family.
	scalarTime
	// carrierBytes is no type: it is the storage carrier of the bytes(n) layout class (host-types.md
	// §8: n raw bytes, compared by unsigned byte order), the Scalar of a colType whose use stores in
	// that class — the preloaded uuid's (uuidHostType, whose values are host bodies) or a host type's
	// (builtin-registration.md §3.6 item 5). It names no type, family or catalog token, no value
	// is of it, and no name resolves to it: its layout row is the class's own (layout.go), answering
	// bytes(16)'s widths, and a use of another width takes n from colType.hostWidth.
	carrierBytes
	// carrierVarbytes is no type: it is the storage carrier of the varbytes layout class
	// (host-types.md §8: variable-width raw bytes, compared by unsigned byte order), the Scalar of a
	// colType whose use stores in that class — the preloaded bytea's (byteaHostType) or a host
	// type's (builtin-registration.md §3.6 item 5). As carrierBytes, it names no type and no name
	// resolves to it; its layout row is the class's own (layout.go).
	carrierVarbytes
)

// carrierBytesWidth is the width carrierBytes's layout row answers (bytes(16)): a bytes(n) use of
// any other width reads its n from colType.hostWidth (hostBytesWidth), and a key bound seeks a
// bytes(n) host type by the carrier only at this width (hostTypeRef.keyScalar).
const carrierBytesWidth = 16

// scalarNone is the Scalar field of a non-scalar type that has no other discriminant field set
// beside its own pointer — an enum (dataType.Enum / colType.Enum): every scalar predicate answers
// false for it, so a path that tests "scalar" by the absence of the composite/array/range arms
// never reads an enum as the zero scalar (i16). Never a real type.
const scalarNone scalarType = 0xFF

// DecimalTypmod is a decimal column's numeric(precision, scale) type modifier. Precision >= 1;
// an unconstrained numeric column carries no typmod (spec/design/decimal.md §2). Validated at
// resolve (1 <= precision <= 1000, -1000 <= scale <= 1000 independently — PostgreSQL 15+; else 22023).
type decimalTypmod struct {
	Precision uint16
	Scale     int16
}

// BtreeOpclass is the PostgreSQL name of the type's default B-tree operator class (btree_opclass in
// spec/types/scalars.toml) — the class every jed B-tree key over the type uses, matched by an ON
// CONFLICT inference decoration (spec/design/upsert.md §2). "" for a type with no B-tree class
// (json, jsonpath).
func (t scalarType) BtreeOpclass() string {
	switch t {
	case scalarInt16:
		return "int2_ops"
	case scalarInt32:
		return "int4_ops"
	case scalarInt64:
		return "int8_ops"
	case scalarText:
		return "text_ops"
	case scalarBool:
		return "bool_ops"
	case scalarDecimal:
		return "numeric_ops"

	case scalarTimestamp:
		return "timestamp_ops"
	case scalarTimestamptz:
		return "timestamptz_ops"
	case scalarInterval:
		return "interval_ops"
	case scalarFloat32:
		return "float4_ops"
	case scalarFloat64:
		return "float8_ops"
	case scalarDate:
		return "date_ops"
	case scalarJsonb:
		return "jsonb_ops"
	case scalarBpchar:
		return "bpchar_ops"
	case scalarTime:
		return "time_ops"
	}
	return ""
}

// noTemporalPrecision is the "no precision" value of temporalTypmod.Precision — also the on-disk
// "none" byte of the temporal typmod slot (format.md v43).
const noTemporalPrecision uint8 = 0xFF

// temporalTypmod is a timestamp(p) / timestamptz(p) / interval type modifier
// (spec/design/timestamp.md §8, interval.md §6.1). A timestamp always carries a precision and no
// qualifier; an interval carries a field qualifier (`interval DAY TO SECOND`), a precision
// (`interval(3)`), or both (`interval DAY TO SECOND(3)`). An unmodified column carries nil instead.
type temporalTypmod struct {
	// Fields is the interval field qualifier's stable code (spec/types/datetime_units.toml
	// interval_qualifier, 1..=13), or 0 for none — always 0 for a timestamp.
	Fields uint8
	// Precision is the fractional-second precision, 0..=6, or noTemporalPrecision for full
	// (microsecond) precision.
	Precision uint8
}

// temporalTypmodEqual reports whether two optional temporal typmods are the same (by value).
func temporalTypmodEqual(a, b *temporalTypmod) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// CanonicalName is the single name used in all output (determinism — CLAUDE.md §10).
func (t scalarType) CanonicalName() string {
	switch t {
	case scalarInt16:
		return "i16"
	case scalarInt32:
		return "i32"
	case scalarInt64:
		return "i64"
	case scalarText:
		return "text"
	case scalarBool:
		return "boolean"
	case scalarDecimal:
		return "decimal"
	case carrierVarbytes:
		// The varbytes class carrier is no type; its name is its class's.
		return "varbytes"
	case scalarTimestamp:
		return "timestamp"
	case scalarTimestamptz:
		return "timestamptz"
	case scalarInterval:
		return "interval"
	case scalarFloat32:
		return "f32"
	case scalarFloat64:
		return "f64"
	case scalarDate:
		return "date"
	case scalarJson:
		return "json"
	case scalarJsonb:
		return "jsonb"
	case scalarJsonPath:
		return "jsonpath"
	case scalarBpchar:
		return "bpchar"
	case scalarTime:
		return "time"
	case carrierBytes:
		// The bytes(n) class carrier is no type; its name is its class's.
		return "bytes"
	default:
		return "?"
	}
}

// ScalarTypeFromName resolves a type name (canonical or alias) by exact name.
// Canonical names state width in bits under the i/f prefix (i16/i32/i64, f32/f64 — the
// Rust/Zig convention). Accepted aliases: the SQL-standard words (smallint/int/integer/
// bigint, real/double precision/float) AND PG's byte-shorthand (int2/int4/int8, float4/
// float8). The byte-shorthand is safe to accept BECAUSE of the i/f prefix: jed's
// bit-namespace (i8…i64) is lexically disjoint from PG's byte-namespace (int2…int8), so
// int8 → i64 with no collision and a future 8-bit i8 stays free (types.md §11; §1/§4). The
// two-word "character varying" alias is recognized, though this slice's parser only
// produces single-word type names (a documented narrowing — spec/design/types.md §11).
func scalarTypeFromName(name string) (scalarType, bool) {
	switch name {
	case "i16", "smallint", "int2":
		return scalarInt16, true
	case "i32", "int", "integer", "int4":
		return scalarInt32, true
	case "i64", "bigint", "int8":
		return scalarInt64, true
	case "text", "varchar", "string", "character varying":
		return scalarText, true
	case "boolean", "bool":
		return scalarBool, true
	case "decimal", "numeric", "dec":
		return scalarDecimal, true

	case "timestamp", "timestamp without time zone":
		return scalarTimestamp, true
	case "timestamptz", "timestamp with time zone":
		return scalarTimestamptz, true
	case "interval":
		return scalarInterval, true
	case "f32", "real", "float4":
		// f32 / real / float4 (binary32). A bare `float` (no precision) is double precision in
		// PG, so it maps to f64 below — NOT here (spec/design/float.md §2).
		return scalarFloat32, true
	case "f64", "double precision", "float", "float8":
		// f64 / double precision / float / float8. A bare `float` (no precision) is double
		// precision in PG — NOT 32-bit. The `float(p)` typmod is not accepted (float.md §2).
		// "double precision" is a two-word alias; this slice's parser only emits single-word type
		// names, so it is reachable only via a future multi-word parse (a documented narrowing).
		return scalarFloat64, true
	case "date":
		return scalarDate, true
	case "json":
		return scalarJson, true
	case "jsonb":
		return scalarJsonb, true
	case "jsonpath":
		return scalarJsonPath, true
	case "bpchar":
		// The unbounded blank-padded type (bpchar.md §1). The `char` / `character` / `nchar`
		// spellings are type-grammar keywords the parser turns into `bpchar` with a length, so a
		// quoted "char" reaches here as an unknown name.
		return scalarBpchar, true
	case "time", "time without time zone":
		// The time-of-day type (time.md). `time with time zone` / `timetz` are not implemented (a
		// maintainer decision) — the parser reports them 0A000.
		return scalarTime, true
	default:
		return 0, false
	}
}

// IsText reports whether this is the variable-width text type (vs a fixed-width integer).
func (t scalarType) IsText() bool { return t == scalarText }

// IsBpchar reports whether this is the blank-padded bpchar type (spec/design/bpchar.md).
func (t scalarType) IsBpchar() bool { return t == scalarBpchar }

// IsTextLike reports whether this type stores a text-shaped value — text or bpchar: the same value
// codec, leaf regions, large-value forms and length typmod slot (spec/fileformat/format.md v60).
// Only the key and the comparison differ (bpchar.md §4).
func (t scalarType) IsTextLike() bool { return t == scalarText || t == scalarBpchar }

// IsBool reports whether this is the boolean type.
func (t scalarType) IsBool() bool { return t == scalarBool }

// IsDecimal reports whether this is the exact decimal type.
func (t scalarType) IsDecimal() bool { return t == scalarDecimal }

// outputIsUTF8Text reports a type whose values are text that must be UTF-8 (text, varchar, bpchar,
// json, jsonpath): a host lane result of one is UTF-8 checked (layout-classes.md §13.7 item 5,
// extensibility.md §4.2.1).
func (t scalarType) outputIsUTF8Text() bool {
	switch t {
	case scalarText, scalarBpchar, scalarJson, scalarJsonPath:
		return true
	}
	return false
}

// isVarbytesCarrier reports the varbytes class's storage carrier: a bytea or varbytes host
// column's Scalar.
func (t scalarType) isVarbytesCarrier() bool { return t == carrierVarbytes }

// IsTimestamp reports whether this is the zoneless timestamp type.
func (t scalarType) IsTimestamp() bool { return t == scalarTimestamp }

// IsTimestamptz reports whether this is the UTC-instant timestamptz type.
func (t scalarType) IsTimestamptz() bool { return t == scalarTimestamptz }

// IsInterval reports whether this is the interval (span) type.
func (t scalarType) IsInterval() bool { return t == scalarInterval }

// IsDate reports whether this is the date (calendar date) type.
func (t scalarType) IsDate() bool { return t == scalarDate }

// IsTime reports whether this is the time (time of day) type.
func (t scalarType) IsTime() bool { return t == scalarTime }

// IsJson reports whether this is the verbatim-text json type.
func (t scalarType) IsJson() bool { return t == scalarJson }

// IsJsonb reports whether this is the canonicalized-binary jsonb type.
func (t scalarType) IsJsonb() bool { return t == scalarJsonb }

// IsJsonPath reports whether this is the jsonpath type.
func (t scalarType) IsJsonPath() bool { return t == scalarJsonPath }

// IsKeyable reports whether this scalar has an order-preserving key encoding (encoding.md §2): a
// built-in scalar with an equality (json and jsonpath have none and so no key, layout-classes.md
// §13.3 item 4), except jsonb, whose key is authored but deferred (§2.13) — kept by name
// (layout-classes.md §13.7 7j item 3). False for scalarNone. Used by the composite key gate (§2.15)
// and the container element gates (isKeyableScalarType).
func (t scalarType) IsKeyable() bool {
	return t.hasEquality() && t != scalarJsonb
}

// IsFloat32 reports whether this is the binary32 float type (real).
func (t scalarType) IsFloat32() bool { return t == scalarFloat32 }

// IsFloat64 reports whether this is the binary64 float type (double precision).
func (t scalarType) IsFloat64() bool { return t == scalarFloat64 }

// IsFloat reports whether this is one of the two binary float types (the float family).
func (t scalarType) IsFloat() bool { return t == scalarFloat32 || t == scalarFloat64 }

// IsInteger reports whether this is one of the fixed-width signed integer types.
func (t scalarType) IsInteger() bool { return t == scalarInt16 || t == scalarInt32 || t == scalarInt64 }

// WidthBytes is the fixed KEY-encoding width in bytes — the bare key body, no presence tag — of a
// type whose layout class has a constant key width (layout-classes.md §3): bool 1, int16 2, int32 4,
// int64 8 (the integers, date, time and the two timestamps), float32 4, float64 8, bytes(n) n (uuid
// 16), interval 16. 0 for a variable-width class. Its consumers (the index tail-slot skip, the
// table-key peel, the foreign-key reverse tail, the adjacency merge of key intervals, the
// estimator's key width, top-k admission) only skip, compare or count key bytes. A float, bytes(n)
// or interval body is not an integer: callers branch on the class before the integer decode path,
// since DecodeInt would sign-flip it (and interval's key is a lossy span, never decoded). boolean's
// VALUE codec has its own 1-byte branch; this width is the key path only.
func (t scalarType) WidthBytes() int {
	return t.classKeyWidth()
}

// IsFixedWidth reports whether this scalar has a fixed KEY-encoding width — exactly the types
// WidthBytes returns a nonzero value for. These two MUST agree: any
// caller that skips a key component by WidthBytes (the index tail-slot skip, executor.go) is sound
// only when this returns true, so the index-bound pushdown gates on it (a variable-width tail column
// ⇒ no pushdown, full scan instead). Were the skip to run over a variable-width tail it would advance
// by WidthBytes()==0 and mis-parse the row's key.
func (t scalarType) IsFixedWidth() bool { return t.WidthBytes() > 0 }

// Min is the inclusive minimum value.
func (t scalarType) Min() int64 {
	switch t {
	case scalarInt16:
		return -32768
	case scalarInt32:
		return -2147483648
	case scalarInt64:
		return -9223372036854775808
	default:
		return 0
	}
}

// Max is the inclusive maximum value.
func (t scalarType) Max() int64 {
	switch t {
	case scalarInt16:
		return 32767
	case scalarInt32:
		return 2147483647
	case scalarInt64:
		return 9223372036854775807
	default:
		return 0
	}
}

// Rank is the promotion-tower rank within a family: i16 < i32 < i64, and (a SEPARATE
// tower) f32 < f64 (spec/types/compare.toml). Ranks are only compared within one family
// (an integer or decimal meets a float through its implicit cast to f64 instead, float.md §6).
func (t scalarType) Rank() int {
	switch t {
	case scalarInt16, scalarFloat32:
		return 1
	case scalarInt32, scalarFloat64:
		return 2
	case scalarInt64:
		return 3
	default:
		return 0
	}
}

// InRange reports whether v fits this type's inclusive range.
func (t scalarType) InRange(v int64) bool {
	return v >= t.Min() && v <= t.Max()
}

// AllScalarTypes returns every type, for exhaustive iteration in tests.
func allScalarTypes() []scalarType {
	return []scalarType{scalarInt16, scalarInt32, scalarInt64, scalarText, scalarBool, scalarDecimal, scalarTimestamp, scalarTimestamptz, scalarInterval, scalarFloat32, scalarFloat64, scalarDate, scalarJson, scalarJsonb, scalarJsonPath, scalarBpchar, scalarTime}
}

// Type is a column / value type: either a built-in ScalarType or a reference to a user-defined
// composite (row) type (spec/design/composite.md). This is the *open* wrapper above the closed
// ScalarType set (CLAUDE.md §4): the scalar set stays a fixed compiled-in set, but a column type
// can now also name a composite living in the database's type catalog, referenced by name
// (by exact name, like a table). The resolved field list lives once in the catalog (S2+),
// not inline here.
//
// Go has no sum types, so the composite arm is a nil-pointer discriminant — the same idiom Value
// uses for its slice-bearing arms (value.go): Comp == nil means scalar (read Scalar), Comp != nil
// means composite. A Type with a nil Comp is therefore ==-comparable like ScalarType; two
// composite Types compare their *pointers*, so equal-by-name composites would compare unequal —
// composite-aware equality must go through CanonicalName / an explicit helper, never ==. In S1 no
// composite is ever constructed, so this cannot bite yet (it is the §8 trap to watch in S2+).
// Scalar-only paths call ScalarTy(); the value codec / resolver branch on IsComposite (S2+).
type dataType struct {
	// Comp is the composite reference when this is a composite type, else nil (⇒ scalar). The
	// pointer is the discriminant (keeps Type ==-comparable for the scalar case).
	Comp *compositeRef
	// Array is the element type when this is a *structural* array type (`i32[]`), else nil
	// (spec/design/array.md §2). The element type is carried inline — no catalog object, unlike
	// Comp. The element is a scalar or composite, never another array (multidimensionality is a
	// value property, not array-of-array — §2). The pointer also breaks == like Comp.
	Array *dataType
	// Range is the element (subtype) when this is a *structural* range type (`i32range`), else nil
	// (spec/design/ranges.md §2). Like Array, the element is carried inline (no catalog object); it
	// is one of the six scalar subtypes that have a range, never a composite/array/range. The
	// pointer also breaks == like Comp/Array.
	Range *dataType
	// Record is the inline (field name, field type) list when this is an *anonymous* composite —
	// PostgreSQL's `record`, the type of a ROW(…) result — else nil (spec/design/composite.md §1).
	// Structural like Array: two records are the same type iff their field lists are equal. Only a
	// derived relation's synthetic column (a CTE, derived table, VALUES list, or view output) has this
	// type; it is never stored — no table, composite field, or file carries it.
	Record *[]recordField
	// Enum is the enum reference when this is a user-defined enum type (spec/design/enum.md), else
	// nil — by name, like Comp; the label table lives once in the catalog.
	Enum *enumRef
	// Host is the host type reference when this is a host type (spec/design/host-types.md), else
	// nil — its persisted identity, bound to the environment's entry.
	Host *hostTypeRef
	// Scalar is the inner scalar type when Comp, Array, Range, Record, Enum, and Host are all nil.
	// Meaningless otherwise.
	Scalar scalarType
}

// enumRef is a by-name reference to an enum type in the database's type catalog
// (spec/design/enum.md).
type enumRef struct {
	Name string
}

// enumT builds an enum Type referencing the named catalog type.
func enumT(name string) dataType { return dataType{Enum: &enumRef{Name: name}, Scalar: scalarNone} }

// IsEnum reports whether this is an enum type.
func (t dataType) IsEnum() bool { return t.Enum != nil }

// EnumRefOf returns the enum type this type references, looking through one array level (mood for
// both mood and mood[]) — the enum mirror of CompositeRefOf.
func (t dataType) EnumRefOf() *enumRef {
	if t.Enum != nil {
		return t.Enum
	}
	if t.Array != nil {
		return t.Array.EnumRefOf()
	}
	return nil
}

// userTypeName is the user-defined type (composite or enum) this type names, looking through one
// array level — what DROP TYPE dependency tracking matches (composite.md §7, enum.md §1.2). "" for
// none.
func (t dataType) userTypeName() string {
	if r := t.CompositeRefOf(); r != nil {
		return r.Name
	}
	if r := t.EnumRefOf(); r != nil {
		return r.Name
	}
	return ""
}

// recordField is one field of an anonymous record type (dataType.Record).
type recordField struct {
	Name string
	Type dataType
}

// CompositeRef is a by-name reference to a composite type in the database's type catalog. The
// display name is case-preserved; lookups lowercase it (the table-name convention).
type compositeRef struct {
	Name string
}

// ScalarT wraps a ScalarType as a (scalar) Type. The scalar a preloaded type's catalog family names
// bytea and uuid have no scalar (byteaT, uuidT; builtin-registration.md §3.6 item 5). Every other built-in scalar (an
// integer, a temporal type, boolean, a float, a string type (text, bpchar), decimal, interval, json,
// jsonb, jsonpath) is bound to its preloaded entry and keeps its own scalar beside it
// (layout-classes.md §13.7 7b, 7c, 7d, 7f, 7g, 7h, 7j): its values stay inline, so it answers every
// scalar accessor as the scalar it is (isScalar).
func scalarT(s scalarType) dataType {
	switch s {
	case scalarInt16:
		return dataType{Host: i16HostRef, Scalar: s}
	case scalarInt32:
		return dataType{Host: i32HostRef, Scalar: s}
	case scalarInt64:
		return dataType{Host: i64HostRef, Scalar: s}
	case scalarDate:
		return dataType{Host: dateHostRef, Scalar: s}
	case scalarTime:
		return dataType{Host: timeHostRef, Scalar: s}
	case scalarTimestamp:
		return dataType{Host: timestampHostRef, Scalar: s}
	case scalarTimestamptz:
		return dataType{Host: timestamptzHostRef, Scalar: s}
	case scalarBool:
		return dataType{Host: boolHostRef, Scalar: s}
	case scalarFloat32:
		return dataType{Host: f32HostRef, Scalar: s}
	case scalarFloat64:
		return dataType{Host: f64HostRef, Scalar: s}
	case scalarText:
		return dataType{Host: textHostRef, Scalar: s}
	case scalarBpchar:
		return dataType{Host: bpcharHostRef, Scalar: s}
	case scalarDecimal:
		return dataType{Host: decimalHostRef, Scalar: s}
	case scalarInterval:
		return dataType{Host: intervalHostRef, Scalar: s}
	case scalarJson:
		return dataType{Host: jsonHostRef, Scalar: s}
	case scalarJsonb:
		return dataType{Host: jsonbHostRef, Scalar: s}
	case scalarJsonPath:
		return dataType{Host: jsonpathHostRef, Scalar: s}
	}
	return dataType{Scalar: s}
}

// uuidT is the preloaded uuid type (host-types.md §2.2), which has no scalar member: it is its
// registered entry (builtin-registration.md §3.6 item 5).
func uuidT() dataType { return dataType{Host: uuidHostRef, Scalar: scalarNone} }

// byteaT is the bytea type: its preloaded entry, with no scalar (builtin-registration.md §3.6
// item 5).
func byteaT() dataType { return dataType{Host: byteaHostRef, Scalar: scalarNone} }

// CompositeT builds a composite Type referencing the named catalog type. Unused in S1 (no
// composite is constructed yet); present so the wrapper is complete for later slices.
func compositeT(name string) dataType { return dataType{Comp: &compositeRef{Name: name}} }

// ArrayT builds a structural array Type over the given element type (spec/design/array.md §2).
func arrayT(elem dataType) dataType { return dataType{Array: &elem} }

// RangeT builds a structural range Type over the given scalar element (spec/design/ranges.md §2).
func rangeT(elem dataType) dataType { return dataType{Range: &elem} }

// RecordT builds an anonymous record Type over the given fields (spec/design/composite.md §1).
func recordT(fields []recordField) dataType { return dataType{Record: &fields} }

// ScalarTy returns the inner scalar type. Scalar-only paths (the integer codec, the scalar value
// codec, the scalar resolver) call this; a composite/array column reaches those paths only after
// the caller has branched on IsComposite/IsArray, so a non-scalar here is an engine-invariant
// violation (matches the Rust Type::scalar unreachable!).
func (t dataType) ScalarTy() scalarType {
	if t.Comp != nil {
		panic("BUG: composite type " + t.Comp.Name + " used where a scalar was expected; the " +
			"composite path must branch before this point (spec/design/composite.md)")
	}
	if t.Array != nil {
		panic("BUG: array type used where a scalar was expected (spec/design/array.md)")
	}
	if t.Range != nil {
		panic("BUG: range type used where a scalar was expected (spec/design/ranges.md)")
	}
	if t.Record != nil {
		panic("BUG: record type used where a scalar was expected (spec/design/composite.md)")
	}
	if t.Enum != nil {
		panic("BUG: enum type " + t.Enum.Name + " used where a scalar was expected; the enum " +
			"path must branch before this point (spec/design/enum.md)")
	}
	if t.Host != nil && t.Scalar == scalarNone {
		// A host type takes every byte rule of its class's carrier scalar (host-types.md §8): bytea
		// for varbytes, the integer of an integer class, the bytes(n) class carrier (carrierBytes)
		// for bytes(n). An inline preloaded type (every other built-in scalar) is its own scalar,
		// below.
		return hostClassCarrier(hostClassOfCode[t.Host.ClassCode])
	}
	return t.Scalar
}

// AsScalar returns the inner scalar type and true, or (0, false) for a composite/array/range.
func (t dataType) AsScalar() (scalarType, bool) {
	if !t.isScalar() {
		return 0, false
	}
	return t.Scalar, true
}

// keyScalar is the scalar key form a bound detector seeks the type by (indexes.md §5.1): the
// type's own scalar, or bytea for a host type, whose key is its body's bytea key (host-types.md
// §8). ok=false for a type no bound seeks (composite, array, range, record, enum). A host key never
// meets a bytea operand: a comparison pairs a host type only with itself (host-types.md §3).
func (t dataType) keyScalar() (scalarType, bool) {
	if t.hostPath() && t.Comp == nil && t.Array == nil && t.Range == nil && t.Record == nil && t.Enum == nil {
		return t.Host.keyScalar(), true
	}
	return t.AsScalar()
}

// IsComposite reports whether this is a composite (user-defined row) type.
func (t dataType) IsComposite() bool { return t.Comp != nil }

// IsArray reports whether this is an array type.
func (t dataType) IsArray() bool { return t.Array != nil }

// IsRange reports whether this is a range type.
func (t dataType) IsRange() bool { return t.Range != nil }

// IsRecord reports whether this is an anonymous record type.
func (t dataType) IsRecord() bool { return t.Record != nil }

// RangeElement returns the element (subtype) of a range type, or (zero, false) if not a range.
func (t dataType) RangeElement() (dataType, bool) {
	if t.Range != nil {
		return *t.Range, true
	}
	return dataType{}, false
}

// CompositeRefOf returns the composite type this type references, looking through one array level —
// the ref for both `addr` and `addr[]`, nil for a scalar or a `scalar[]`. There is at most one
// (arrays are over a single element; composites are referenced by name, never inlined), so the
// dependency-tracking (DROP TYPE) and two-pass-load validation paths use this to find a composite
// reference whether it is direct or wrapped in an array field/column (spec/design/array.md §12).
func (t dataType) CompositeRefOf() *compositeRef {
	if t.Comp != nil {
		return t.Comp
	}
	if t.Array != nil {
		return t.Array.CompositeRefOf()
	}
	return nil
}

// CanonicalName is this type's canonical name for output / error messages — the scalar's
// canonical name, the composite's name, or `<elem>[]` for an array.
func (t dataType) CanonicalName() string {
	if t.Comp != nil {
		return t.Comp.Name
	}
	if t.Enum != nil {
		return t.Enum.Name
	}
	if t.Host != nil {
		return t.Host.Name
	}
	if t.Record != nil {
		return "record"
	}
	if t.Array != nil {
		return t.Array.CanonicalName() + "[]"
	}
	if t.Range != nil {
		// A range's canonical name comes from ranges.toml keyed by the element (i32 → i32range).
		if name, ok := rangeNameForElement(t.Range.Scalar); ok {
			return name
		}
		return "range<" + t.Range.CanonicalName() + ">"
	}
	return t.Scalar.CanonicalName()
}

// Scalar-predicate delegates. A composite/array answers false to every scalar predicate — it is
// none of these families — so keyability checks (IsInteger || IsUuid || …) correctly reject them
// (0A000), and family branches fall through to their composite/array handling.

func (t dataType) isScalar() bool {
	return t.Comp == nil && t.Array == nil && t.Range == nil && t.Record == nil && t.Enum == nil && (t.Host == nil || t.Scalar != scalarNone)
}

// hostPath reports a type on the host-type path (host-types.md): a host-registered type, or a
// preloaded type whose values are host values (uuid, bytea). An inline preloaded type (every other
// built-in scalar, layout-classes.md §13.7 7b–7j) is bound to its entry but carries its own scalar,
// so it answers false here and true to isScalar: one field compare, no entry load. text, bpchar,
// json and jsonpath share bytea's class but never its body form.
func (t dataType) hostPath() bool { return t.Host != nil && t.Scalar == scalarNone }

// IsInteger reports whether this is a scalar integer type (false for a composite/array).
func (t dataType) IsInteger() bool { return t.isScalar() && t.Scalar.IsInteger() }

// IsDecimal reports whether this is the scalar decimal type (false for a composite/array).
func (t dataType) IsDecimal() bool { return t.isScalar() && t.Scalar.IsDecimal() }

// IsFloat reports whether this is one of the binary float types (false for a composite/array).
func (t dataType) IsFloat() bool { return t.isScalar() && t.Scalar.IsFloat() }

// IsBool reports whether this is the scalar boolean type (false for a composite/array).
func (t dataType) IsBool() bool { return t.isScalar() && t.Scalar.IsBool() }

// IsText reports whether this is the scalar text type (false for a composite/array).
func (t dataType) IsText() bool { return t.isScalar() && t.Scalar.IsText() }

// IsBpchar reports whether this is the scalar bpchar type (false for a composite/array).
func (t dataType) IsBpchar() bool { return t.isScalar() && t.Scalar.IsBpchar() }

// IsTextLike reports whether this is text or bpchar — a text-shaped scalar (spec/design/bpchar.md §8).
func (t dataType) IsTextLike() bool { return t.isScalar() && t.Scalar.IsTextLike() }

// IsCollatable reports whether this type carries a collation (spec/design/collation.md §1): text or
// bpchar, or an array of either (an array of a collatable type is itself collatable, PostgreSQL's
// rule).
func (t dataType) IsCollatable() bool {
	return t.IsTextLike() || (t.Array != nil && t.Array.IsTextLike())
}

// IsBytea reports whether this is the bytea type, the preloaded host type (false for a
// composite/array).
func (t dataType) IsBytea() bool {
	return t.Host != nil && t.Host.entry == byteaHostType && t.Comp == nil && t.Array == nil && t.Range == nil
}

// IsTimestamp reports whether this is the scalar timestamp type (false for a composite/array).
func (t dataType) IsTimestamp() bool { return t.isScalar() && t.Scalar.IsTimestamp() }

// IsTimestamptz reports whether this is the scalar timestamptz type (false for a composite/array).
func (t dataType) IsTimestamptz() bool { return t.isScalar() && t.Scalar.IsTimestamptz() }

// IsDate reports whether this is the scalar date type (false for a composite/array).
func (t dataType) IsDate() bool { return t.isScalar() && t.Scalar.IsDate() }

// IsTime reports whether this is the scalar time type (false for a composite/array).
func (t dataType) IsTime() bool { return t.isScalar() && t.Scalar.IsTime() }

// IsInterval reports whether this is the scalar interval type (false for a composite/array).
func (t dataType) IsInterval() bool { return t.isScalar() && t.Scalar.IsInterval() }

// IsJson reports whether this is the scalar json type (false for a composite/array).
func (t dataType) IsJson() bool { return t.isScalar() && t.Scalar.IsJson() }

// equatable reports a type with an equality, and so an order (layout-classes.md §13.3): false for
// a scalar whose scalars.toml row says `equality = "none"` (json, jsonpath) and a host type
// registered not comparable (host-types.md §2.3). A container is not looked into.
func (t dataType) equatable() bool {
	if t.hostPath() {
		return t.Host.Kind != hostKindNotComparable
	}
	return !t.isScalar() || t.Scalar.hasEquality()
}

// customKeyUnavailable reports a host type, or an array of one, recorded with a custom key whose host
// code this environment lacks (host-types.md §2.3, §9): its keys cannot be derived.
func (t dataType) customKeyUnavailable() bool {
	h := t.Host
	if t.Array != nil {
		h = t.Array.Host
	}
	return h != nil && h.Kind == hostKindCustomKey && (h.entry == nil || h.entry.key == nil)
}

// IsJsonb reports whether this is the scalar jsonb type (false for a composite/array).
func (t dataType) IsJsonb() bool { return t.isScalar() && t.Scalar.IsJsonb() }

// IsJsonPath reports whether this is the scalar jsonpath type (false for a composite/array).
func (t dataType) IsJsonPath() bool { return t.isScalar() && t.Scalar.IsJsonPath() }
