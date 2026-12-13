package jed

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ValueKind identifies the SQL type of a [Value]. [Value.Kind] reports it; a NULL of any type
// reports ValNull.
type ValueKind int

// The value kinds. Each comment names the SQL types of that kind and the Go type [Value.Scan]
// produces for it.
const (
	// ValNull is SQL NULL. It is the zero ValueKind, so a zero Value is NULL. Scan into *any
	// yields nil; scanning into a plain pointer fails (use *Null[T], *any, *Value or a Scanner).
	ValNull ValueKind = iota
	// ValInt is an integer of any width (i16, i32 or i64). Scan produces int64, and also accepts
	// *int, *int32, *int16 (failing on overflow) and *float64.
	ValInt
	// ValBool is a boolean. Scan produces bool.
	ValBool
	// ValText is text. Scan produces string.
	ValText
	// ValDecimal is an exact decimal (numeric). Scan produces [Decimal].
	ValDecimal
	// ValBytea is a byte string (bytea). Scan produces []byte.
	ValBytea
	// ValUUID is a uuid. Scan into *[]byte produces its 16 raw bytes; Scan into *any produces its
	// canonical 8-4-4-4-12 lowercase hex string. A uuid never equals a bytea, even with the same
	// bytes.
	ValUUID
	// ValTimestamp is a timestamp without time zone. Scan produces a UTC [time.Time] holding the
	// wall-clock reading; ±infinity cannot be scanned into time.Time (*any yields the Value).
	ValTimestamp
	// ValTimestamptz is a timestamp with time zone, an absolute instant. Scan produces a UTC
	// [time.Time]; ±infinity cannot be scanned into time.Time (*any yields the Value).
	ValTimestamptz
	// ValInterval is an interval. Scan produces [Interval]. Intervals compare by their total span
	// (1 day equals 24 hours), not field by field.
	ValInterval
	// ValFloat32 is a single-precision float (f32, PostgreSQL's real). Scan produces float32 or
	// float64. A stored -0 keeps its sign.
	ValFloat32
	// ValFloat64 is a double-precision float (f64, PostgreSQL's double precision). Scan produces
	// float64 or float32.
	ValFloat64
	// ValDate is a calendar date. Scan produces a [time.Time] at UTC midnight of that date;
	// ±infinity cannot be scanned into time.Time (*any yields the Value).
	ValDate
	// ValComposite is a composite (row) value, an ordered list of field values that may
	// themselves be composites. Scan into *[]Value produces a copy of the fields.
	ValComposite
	// ValArray is an array. Scan into *[ArrayVal] produces a copy of its shape and elements.
	// Arrays compare with NULL elements equal to each other, as PostgreSQL's btree ordering does.
	ValArray
	// valUnfetched is an unfetched large-value reference (spec/design/large-values.md §14): a
	// stored external/compressed value loaded as its on-disk pointer instead of being
	// materialized; Unf holds the pointer fields. Internal to the storage/scan layers — the scan
	// layer resolves every column a query touches before the evaluator sees the row, so this kind
	// must never reach a comparison, render, or encode. It is POISONED: those paths panic loudly
	// (an engine bug), never read it as NULL.
	valUnfetched
	// ValRange is a range (int4range, tsrange, a user-defined range, …). Scan into *[RangeVal]
	// produces its bounds. Ranges over discrete types are always in canonical [) form.
	ValRange
	// ValJSON is a json value: the original text kept verbatim, including whitespace, key order
	// and duplicate keys. json values are not comparable (a comparison fails with SQLSTATE
	// 42883). [Value.String] returns the text.
	ValJSON
	// ValJSONB is a jsonb value: parsed JSON with exact decimal numbers and object keys
	// deduplicated (the last duplicate wins) and sorted. Scan into *[JSONNode] produces a copy of
	// the tree.
	ValJSONB
	// ValJSONPath is a jsonpath value, held as its normalized text. jsonpath values are not
	// comparable (a comparison fails with SQLSTATE 42883). [Value.String] returns the text.
	ValJSONPath
	// ValEnum is a value of a user-defined enum type (CREATE TYPE … AS ENUM): its label, ordered by
	// the type's declaration order. [Value.String] returns the label, and Scan into *string reads it.
	ValEnum
	// ValBpchar is a blank-padded character value (char(n), character(n), bpchar): the string with
	// its padding, so a char(n) value is exactly n code points. Its equality and ordering ignore
	// trailing spaces ('a' equals 'a  '). Scan produces string, the padded text.
	ValBpchar
	// ValTime is a time of day (time, time without time zone): microseconds since midnight, from
	// 00:00:00 through 24:00:00 inclusive. Scan produces a [time.Duration] since midnight.
	ValTime
	// ValHost is a value of a host type (spec/design/host-types.md): its type name and canonical
	// body. [Value.String] returns the type's text output; [Value.HostTypeName] and
	// [Value.HostBody] read it; Scan into *string reads the output text. Build one with [HostValue].
	ValHost
)

// unfetchedValue is the on-disk form of a lazily-loaded value (spec/design/large-values.md §14,
// generalized to every variable-length value by lazy-record.md §5a/L3) — exactly the record's
// pointer fields (or, for the inline form, a view onto its body bytes), so the scan layer can
// resolve it through the pager (and the cost walk can count its chain pages / decompress slabs)
// without reading the value. Form is the presence tag: 0x00 inline-deferred (an inline-plain value
// whose decode is deferred — Comp is the span after the 0x00 tag, kept as a SLICE of the shared
// faulted page block, FORM (a), zero-copy §5a: a Go slice keeps that one block alive under GC, so a
// leaf's deferred values share its bytes rather than each owning a copy — resident leaf memory ≈
// pageSize, §9), tagExternal / tagInlineComp / tagExternalComp the large-value forms.
// FirstPage/StoredLen describe the chain for the external forms (the payload for plain, the LZ4
// block for compressed); RawLen is the decompressed length for the compressed forms; Comp holds the
// resident LZ4 block for inline-compressed, or the body span for inline-deferred. (A value read
// back from a spill run file owns a fresh copy in Comp — a degenerate form (a), since its page
// block is long gone — spill.go.)
//
// Since B4 (bplus-reshape.md §5) a deferred value is SELF-RESOLVING: it carries its column type
// (the store's shared column-type slice + this value's ordinal) and — for the external forms — the
// database's shared paging context, so a value the static touched set missed is resolved ON DEMAND
// at the evaluator's column access (resolveUnfetchedSelf, the demand-fault backstop) instead of
// being read as NULL or poisoning. The handles are resolution plumbing, NOT stored identity: an
// unfetchedValue only ever rides a Value behind a *unfetchedValue pointer (never compared or hashed by
// contents — the comparison/render/encode paths stay poisoned), so equality remains pointer
// identity and the handles never leak into results. A value reloaded from a spill run file carries
// the nil sentinel (types == nil): it rides the sort output unread by contract (spill.md §4), and
// touching one stays the loud pre-B4 poison panic.
type unfetchedValue struct {
	Form      byte
	FirstPage uint32
	// firstTag is the tag FirstPage's pointer binds in an encrypted file (spec/fileformat/encrypted.md
	// §2); zero in a plaintext file.
	firstTag  pageTag
	StoredLen uint32
	RawLen    uint32
	Comp      []byte
	// bare marks an inline-deferred (Form 0x00) string whose Comp is the content payload alone, read
	// from a value stored without its u16 length (leaf_narrow.go).
	bare bool
	// types is the store's shared resolved column-type slice and typeIdx this value's column
	// ordinal (one slice-header copy per deferred value, no per-value colType clone);
	// resolveUnfetchedSelf reads types[typeIdx]. nil types is the spill-run-file sentinel.
	types   []colType
	typeIdx int
	// paging is the database's shared pager for the external forms (a plain pointer — GC, so no
	// Rust-style weak ref is needed); nil for the inline forms (they own their bytes) and for a
	// handle that must never resolve (the open-time reachability walk, the spill sentinel).
	paging *sharedPaging
	// buffered marks a touched value an eager-lane relation buffer holds by reference instead of
	// resolved (large-values.md §16): every read is an expression's, which resolves it, and query
	// memory charges it at its resolved size (memValueBytes). Always a text, bytea, or json value
	// stored out of line or compressed.
	buffered bool
	// lazy, when set, makes this an inline-deferred (Form 0x00) value of a symbol-table or typed-array
	// leaf region (leaf_sym.go): Comp is unset and the body is value lazyIdx of the region, which is
	// rebuilt the first time any of its values is read. The value itself is never written to, so it
	// may be shared.
	lazy    *lazyRegion
	lazyIdx int
}

// bufferedPayloadLen is a buffered value's resolved payload length — the length of its string.
func (u *unfetchedValue) bufferedPayloadLen() int64 {
	if u.Form == tagExternal {
		return int64(u.StoredLen)
	}
	return int64(u.RawLen)
}

// Value is one SQL value of any jed type, including NULL. The zero Value is NULL.
//
// Values arrive from [Rows.Value], [Rows.Row] and as host function arguments. Read one with
// [Value.Scan], which converts to Go types the way [Rows.Scan] does, or with [Value.String] for
// its canonical text. Build one with the constructors ([IntValue], [TextValue], …) to return from
// a host function or to bind as a parameter. [Value.Kind] reports which type the value has.
//
// Compare Values with SQL, not with ==: == on two Values does not implement SQL equality for
// decimals, intervals, arrays and the other structured kinds.
type Value struct {
	// num holds every scalar that reduces to an i64, stored INLINE with no allocation — the hot
	// path: integers (any int* width), a boolean (0/1 — the old Bool field folded in), timestamp /
	// timestamptz / date microsecond/day instants, and the verbatim IEEE bits of a float
	// (math.Float{32,64}bits, see Float{32,64}Value). Kind disambiguates which.
	num int64
	// ref holds every NON-scalar payload behind a single interface word, so the whole struct is
	// exactly 32 bytes (Int 8 + ref 16 + Kind 8) — two Values per cache line, no straddling. The
	// six former pointer fields (Dec/Unf/Comp/Array/Range/Json) collapse here at ZERO added cost
	// (they were already heap pointers, which sit in the interface data word directly); the former
	// inline Iv (interval) and Str (text/bytea/uuid/json/jsonpath) box into it — a small header
	// allocation for the string kinds, but the underlying bytes stay shared/zero-copy. The concrete
	// dynamic type per Kind:
	//   ValText/ValBpchar/ValJSON/ValJSONPath → string (accessor str())
	//   ValHost (a body: bytea, uuid, a bytes-class host type; the type's interned id in num — Kind
	//   reports the preloaded bytea and uuid as ValBytea and ValUUID) → string (accessor str())
	//   ValHost (an integer-class host type; the integer in num) → *hostTypeEntry
	//   ValDecimal                                    → *Decimal  (accessor decimal())
	//   ValInterval                                   → Interval  (accessor interval())
	//   ValComposite                                  → *[]Value  (accessor composite())
	//   ValArray                                      → *ArrayVal (accessor arrayVal())
	//   ValRange                                      → *RangeVal (accessor rangeVal())
	//   ValJSONB                                      → *JSONNode (accessor jsonb())
	//   ValUnfetched                                  → *unfetchedValue (accessor unfetched())
	//   ValEnum                                       → *enumLabel (accessor enumLabel())
	// Value stays ==-comparable: an interface holding a pointer (or a comparable value like
	// Interval/string) compares by that, exactly as the old pointer/inline fields did — but VALUE
	// equality for decimal/interval/composite/array/range/jsonb is scale-/span-/structure-sensitive
	// and MUST route through Eq3 / CmpValue / the DISTINCT value-canonical key, never raw `==` on
	// ref (that compares pointers/headers). See spec/design/{decimal,interval,composite,array,
	// ranges,json}.md. (A ValJSON value's verbatim text lives in ref as a string, like text/bytea.)
	ref any
	// kind tags which of the above the value is. A zero Value is ValNull. Kept a full ValueKind
	// (its 8 bytes are free padding — narrowing to uint8 would not shrink the 32-byte struct), so no
	// kind call site changes.
	kind ValueKind
}

// The typed accessors below are the single home for reading a non-scalar payload out of ref: each
// asserts the concrete type its Kind promises. Callers must have already checked Kind — the
// assertions panic on a mismatch (an engine bug, like the old ValUnfetched poison). Value-receiver
// methods, so reading never allocates.

// str returns the string body of a text/bytea/uuid/json/jsonpath value.
func (v Value) str() string { return v.ref.(string) }

// boolVal returns the boolean of a ValBool value (false/true stored as Int 0/1).
func (v Value) boolVal() bool { return v.num != 0 }

// decimal returns the *Decimal of a ValDecimal value.
func (v Value) decimal() *Decimal { return v.ref.(*Decimal) }

// unfetched returns the *unfetchedValue of a ValUnfetched value (internal to the storage/scan layers).
func (v Value) unfetched() *unfetchedValue { return v.ref.(*unfetchedValue) }

// interval returns the Interval of a ValInterval value (a copy — Interval is a small value struct).
func (v Value) interval() Interval { return v.ref.(Interval) }

// composite returns the field-list pointer of a ValComposite value.
func (v Value) composite() *[]Value { return v.ref.(*[]Value) }

// arrayVal returns the *ArrayVal of a ValArray value.
func (v Value) arrayVal() *ArrayVal { return v.ref.(*ArrayVal) }

// rangeVal returns the *RangeVal of a ValRange value.
func (v Value) rangeVal() *RangeVal { return v.ref.(*RangeVal) }

// jsonb returns the *JSONNode of a ValJSONB value.
func (v Value) jsonb() *JSONNode { return v.ref.(*JSONNode) }

// enumLabel returns the shared label entry of a ValEnum value (spec/design/enum.md §3).
func (v Value) enumLabel() *enumLabel { return v.ref.(*enumLabel) }

// enumValue builds an enum value from its type's shared label entry.
func enumValue(e *enumLabel) Value { return Value{kind: ValEnum, ref: e} }

// RangeVal is the content of a range value. It is either the empty range (Empty is true and both
// bounds are nil) or a non-empty range whose Lower and Upper bounds are optional element values.
// The element type comes from the range's SQL type and is not stored here.
//
// Ranges the engine produces are in canonical form: a range over a discrete type (int4range,
// int8range, daterange) is always inclusive-lower, exclusive-upper ("[1,5)"), and any range with
// no points is the empty range. Two canonical RangeVals are equal exactly when their fields are.
type RangeVal struct {
	// Empty reports the empty range. When it is true the other fields are zero.
	Empty bool
	// Lower is the lower bound, or nil when the range is unbounded below.
	Lower *Value
	// Upper is the upper bound, or nil when the range is unbounded above.
	Upper *Value
	// LowerInc reports whether Lower is included in the range. It is false when Lower is nil.
	LowerInc bool
	// UpperInc reports whether Upper is included in the range. It is false when Upper is nil.
	UpperInc bool
}

// EmptyRangeVal returns the empty range (the canonical representation: no bounds, no inclusivity).
func emptyRangeVal() *RangeVal { return &RangeVal{Empty: true} }

// RangeValue returns a range Value with content r. The Value shares r, so r must not be modified
// afterward.
func RangeValue(r *RangeVal) Value { return Value{kind: ValRange, ref: r} }

// ArrayVal is the content of an array value, possibly multidimensional. The shape is part of the
// value: as in PostgreSQL, '[2:4]={1,2,3}' and '{1,2,3}' hold the same elements but are different
// arrays. The empty array '{}' has zero dimensions, and Dims, Lbounds and Elements are empty.
type ArrayVal struct {
	// Dims holds the length of each dimension, outermost first.
	Dims []int
	// Lbounds holds the lower bound (first subscript) of each dimension; it has the same length
	// as Dims. The default lower bound is 1.
	Lbounds []int32
	// Elements holds the elements in row-major order; its length is the product of Dims. A NULL
	// element is a NULL Value.
	Elements []Value
}

// Ndim returns the number of dimensions, 0 for the empty array.
func (a *ArrayVal) Ndim() int { return len(a.Dims) }

// Ubound returns the upper bound (last subscript) of dimension d, counting from 0: its lower
// bound plus its length minus 1. It panics if d is out of range.
func (a *ArrayVal) Ubound(d int) int64 { return int64(a.Lbounds[d]) + int64(a.Dims[d]) - 1 }

const (
	arrayMaxDim  = 6
	arrayMaxSize = 134217727 // PostgreSQL MaxArraySize

	// New bounds must leave room for lb + len. A value inherited from
	// array_prepend can already use the last i32 subscript (array.md §4).
	arrayNewUpper      int64 = math.MaxInt32 - 1
	arrayExistingUpper int64 = math.MaxInt32
)

func checkArrayRank(rank int) error {
	if rank > arrayMaxDim {
		return newError(ProgramLimitExceeded, fmt.Sprintf(
			"number of array dimensions (%d) exceeds the maximum allowed (%d)", rank, arrayMaxDim))
	}
	return nil
}

func arraySizeError() error {
	return newError(ProgramLimitExceeded, "array size exceeds the maximum allowed ("+strconv.Itoa(arrayMaxSize)+")")
}

func checkArraySize(n int) error {
	if n > arrayMaxSize {
		return arraySizeError()
	}
	return nil
}

// checkArrayShape validates metadata without multiplying untrusted lengths
// or walking elements. A nonempty shape must account for every element.
func checkArrayShape(dims []int, lbounds []int32, n int, maxUpper int64) error {
	if err := checkArrayRank(len(dims)); err != nil {
		return err
	}
	if len(lbounds) != len(dims) {
		return arraySubscriptErr("array dimensions and lower bounds do not match")
	}
	if len(dims) == 0 && n == 0 {
		return nil
	}
	const mismatch = "array dimensions and element count do not match"
	remaining := n
	for _, dim := range dims {
		if dim <= 0 || remaining%dim != 0 {
			return arraySubscriptErr(mismatch)
		}
		remaining /= dim
	}
	if len(dims) == 0 || remaining != 1 {
		return arraySubscriptErr(mismatch)
	}
	if err := checkArraySize(n); err != nil {
		return err
	}
	for d := range dims {
		if int64(lbounds[d])+int64(dims[d])-1 > maxUpper {
			return newError(ProgramLimitExceeded, "array lower bound is too large: "+strconv.FormatInt(int64(lbounds[d]), 10))
		}
	}
	return nil
}

// EmptyArray is the empty array `{}` (ndim 0). Elements is a non-nil empty slice (matching the
// store path's make([]Value, 0)) so an empty array read from disk is reflect.DeepEqual to one built
// in memory (nil != [] in DeepEqual — the golden round-trip test).
func emptyArray() *ArrayVal { return &ArrayVal{Elements: []Value{}} }

// OneDimArray builds a 1-D array with the default lower bound 1; an empty slice is the empty array.
func oneDimArray(elems []Value) *ArrayVal {
	if len(elems) == 0 {
		return &ArrayVal{}
	}
	return &ArrayVal{Dims: []int{len(elems)}, Lbounds: []int32{1}, Elements: elems}
}

// IntValue returns an integer Value.
func IntValue(n int64) Value { return Value{kind: ValInt, num: n} }

// NullValue returns a NULL Value, the same as the zero Value.
func NullValue() Value { return Value{kind: ValNull} }

// BoolValue returns a boolean Value.
func BoolValue(b bool) Value {
	var i int64
	if b {
		i = 1
	}
	return Value{kind: ValBool, num: i}
}

// TextValue returns a text Value. s should be valid UTF-8.
func TextValue(s string) Value { return Value{kind: ValText, ref: s} }

// bpcharValue returns a bpchar Value holding s WITH its padding (spec/design/bpchar.md §2).
func bpcharValue(s string) Value { return Value{kind: ValBpchar, ref: s} }

// bpcharTrim is a bpchar string with its trailing U+0020 spaces removed — the string bpchar
// equality, hashing, ordering and keys use (spec/design/bpchar.md §2/§4). Only the ASCII space is
// stripped: a tab, newline or no-break space is significant.
func bpcharTrim(s string) string { return strings.TrimRight(s, " ") }

// isStringKind reports whether v is a text or bpchar value — the kinds stringView reads.
func (v Value) isStringKind() bool { return v.kind == ValText || v.kind == ValBpchar }

// stringView is the string a text or bpchar value compares as — a text value's own string, a
// bpchar value's stripped one (bpchar.md §4/§5). Callers check isStringKind first.
func (v Value) stringView() string {
	if v.kind == ValBpchar {
		return bpcharTrim(v.str())
	}
	return v.str()
}

// stringPair is the pair of strings two text / bpchar values compare as (stringView), ok=false when
// either is another kind — the collated comparison paths' text test (bpchar.md §4).
func stringPair(a, b Value) (string, string, bool) {
	if a.isStringKind() && b.isStringKind() {
		return a.stringView(), b.stringView(), true
	}
	return "", "", false
}

// DecimalValue returns a decimal (numeric) Value.
func DecimalValue(d Decimal) Value { return Value{kind: ValDecimal, ref: &d} }

// ByteaValue returns a bytea Value holding a copy of b.
// The engine holds it as a value of the preloaded bytea type (layout-classes.md §13.7): ValBytea is
// the API's name for that kind, never a kind the engine stores.
func ByteaValue(b []byte) Value { return Value{kind: ValHost, num: byteaHostID, ref: string(b)} }

// byteaOf is a bytea value over body as held (no copy).
func byteaOf(body string) Value { return Value{kind: ValHost, num: byteaHostID, ref: body} }

// UUIDValue returns a uuid Value from its 16 raw bytes, copying them. b must be exactly 16 bytes
// long.
// The engine holds it as a value of the preloaded uuid type (host-types.md §2.2): ValUUID is the
// API's name for that kind, never a kind the engine stores.
func UUIDValue(b []byte) Value { return Value{kind: ValHost, num: uuidHostID, ref: string(b)} }

// TimestampValue returns a timestamp (without time zone) Value. m is the wall-clock reading in
// microseconds since 1970-01-01 00:00:00; [math.MinInt64] and [math.MaxInt64] are -infinity and
// infinity.
func TimestampValue(m int64) Value { return Value{kind: ValTimestamp, num: m} }

// TimestamptzValue returns a timestamptz Value. m is the instant in microseconds since the Unix
// epoch (1970-01-01 00:00:00 UTC); [math.MinInt64] and [math.MaxInt64] are -infinity and
// infinity.
func TimestamptzValue(m int64) Value { return Value{kind: ValTimestamptz, num: m} }

// IntervalValue returns an interval Value.
func IntervalValue(iv Interval) Value { return Value{kind: ValInterval, ref: iv} }

// DateValue returns a date Value. d is the number of days since 1970-01-01; [math.MinInt32] and
// [math.MaxInt32] are -infinity and infinity.
func DateValue(d int32) Value { return Value{kind: ValDate, num: int64(d)} }

// TimeValue returns a time (of day) Value. micros is the number of microseconds since midnight,
// from 0 through 86_400_000_000 (24:00:00) inclusive.
func TimeValue(micros int64) Value { return Value{kind: ValTime, num: micros} }

// JSONValue returns a json Value holding s verbatim. s is not validated here; it should be valid
// JSON text.
func JSONValue(s string) Value { return Value{kind: ValJSON, ref: s} }

// JSONBValue returns a jsonb Value holding the tree n. n should be canonical, as the engine's
// own jsonb values are: object members sorted by key with no duplicate keys (see [JSONNode]).
func JSONBValue(n JSONNode) Value { return Value{kind: ValJSONB, ref: &n} }

// JSONPathValue returns a jsonpath Value holding s, which should be the normalized text of a
// jsonpath.
func JSONPathValue(s string) Value { return Value{kind: ValJSONPath, ref: s} }

// CompositeValue returns a composite (row) Value with the given field values, in field order.
// The Value shares fields, so its elements must not be modified afterward.
func CompositeValue(fields []Value) Value { return Value{kind: ValComposite, ref: &fields} }

// ArrayValue returns a one-dimensional array Value with lower bound 1 holding elems. An empty
// elems gives the empty array '{}'. The Value shares elems, so its elements must not be modified
// afterward.
func ArrayValue(elems []Value) Value { return Value{kind: ValArray, ref: oneDimArray(elems)} }

// Value builds an array with explicit dimensions and lower bounds. It checks
// the shape, leaving element types to the parameter or function result.
// The returned Value shares all three slices. Do not modify them afterward.
func (a ArrayVal) Value() (Value, error) {
	if err := checkArrayShape(a.Dims, a.Lbounds, len(a.Elements), arrayNewUpper); err != nil {
		return Value{}, err
	}
	if a.Ndim() == 0 {
		return arrayValueOf(emptyArray()), nil
	}
	return arrayValueOf(&a), nil
}

// arrayValueOf wraps a valid shape, including shape-preserving transformations.
func arrayValueOf(a *ArrayVal) Value { return Value{kind: ValArray, ref: a} }

// Float32Value returns an f32 Value. -0 and the infinities are kept as given; a NaN is
// stored as the single canonical NaN. In comparisons -0 equals 0, and NaN equals NaN and sorts
// above every other value, as in PostgreSQL.
func Float32Value(f float32) Value {
	return Value{kind: ValFloat32, num: int64(math.Float32bits(f))}
}

// Float64Value returns an f64 Value. -0, infinities and NaN behave as
// with [Float32Value].
func Float64Value(f float64) Value {
	return Value{kind: ValFloat64, num: int64(math.Float64bits(f))}
}

// f32 returns the Go f32 of a ValFloat32 value (the inverse of Float32Value).
func (v Value) f32() float32 { return math.Float32frombits(uint32(v.num)) }

// f64 returns the Go f64 of a ValFloat64 value (the inverse of Float64Value).
func (v Value) f64() float64 { return math.Float64frombits(uint64(v.num)) }

// asF64 returns a float value (either width) as a f64 — f32 widens losslessly (the
// implicit-cast / total-order path; spec/design/float.md §2). Caller guarantees a float kind.
func (v Value) asF64() float64 {
	if v.kind == ValFloat32 {
		return float64(v.f32())
	}
	return v.f64()
}

// isFloat reports whether the value is one of the two float widths.
func (v Value) isFloat() bool { return v.kind == ValFloat32 || v.kind == ValFloat64 }

// parseByteaHex decodes a bytea literal from its hex input form (spec/design/types.md §13):
// a `\x` prefix followed by hexadecimal digit pairs (case-insensitive), each pair one byte, with
// whitespace allowed between pairs (decodeHexPairs); `\x` alone is the empty byte string. The
// inverse of the bytea render form, so a value round-trips. On success the reason is ""; on
// malformed input the bytes are nil and the reason is PostgreSQL's message (the caller raises it
// as a 22P02). decodeByteaLiteral routes here only a string that begins with `\x`; any other
// string is the traditional escape input form, decoded by decode(s, 'escape')'s kernel instead.
func parseByteaHex(s string) (b []byte, reason string) {
	if len(s) < 2 || s[0] != '\\' || s[1] != 'x' {
		return nil, "bytea hex input must begin with \\x"
	}
	return decodeHexPairs([]byte(s[2:]))
}

// decodeHexPairs is PostgreSQL's hex_decode_safe (encode.c), shared by bytea hex input and
// decode(s, 'hex'): hexadecimal digit pairs (case-insensitive), each pair one byte. A space, tab,
// newline, or carriage return is skipped *between* pairs only — inside a pair it is an invalid
// digit. The scan is left to right, so the first failure wins: a non-hex byte is `invalid
// hexadecimal digit: "<c>"` (the whole UTF-8 character starting there, as pg_mblen_range takes it),
// and a final lone digit is `invalid hexadecimal data: odd number of digits`. On failure the bytes
// are nil and the reason is PostgreSQL's message; each caller picks the SQLSTATE.
func decodeHexPairs(bytes []byte) (b []byte, reason string) {
	out := make([]byte, 0, len(bytes)/2)
	i := 0
	for i < len(bytes) {
		if c := bytes[i]; c == ' ' || c == '\n' || c == '\t' || c == '\r' {
			i++
			continue
		}
		hi, ok := hexVal(bytes[i])
		if !ok {
			return nil, invalidHexDigit(bytes, i)
		}
		i++
		if i >= len(bytes) {
			return nil, "invalid hexadecimal data: odd number of digits"
		}
		lo, ok := hexVal(bytes[i])
		if !ok {
			return nil, invalidHexDigit(bytes, i)
		}
		i++
		out = append(out, hi<<4|lo)
	}
	return out, ""
}

// invalidHexDigit is PostgreSQL's `invalid hexadecimal digit: "<c>"` message for the character
// starting at bytes[i]: its UTF-8 sequence length by lead byte (pg_utf_mblen), clamped to the
// input's end (pg_mblen_range).
func invalidHexDigit(bytes []byte, i int) string {
	lead := bytes[i]
	n := 1
	switch {
	case lead&0xe0 == 0xc0:
		n = 2
	case lead&0xf0 == 0xe0:
		n = 3
	case lead&0xf8 == 0xf0:
		n = 4
	}
	end := min(i+n, len(bytes))
	return `invalid hexadecimal digit: "` + string(bytes[i:end]) + `"`
}

// hexVal returns one hex digit's value (0–15) and ok, or (0, false) if b is not [0-9a-fA-F].
func hexVal(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

// ParseUUID decodes a uuid literal replicating PostgreSQL's uuid_in (spec/design/types.md §14):
// an optional surrounding `{ }`, then 16 bytes as two hex digits each (case-insensitive), with an
// optional hyphen consumed only after a whole pair of bytes (odd byte index, never the last) — so
// the canonical 8-4-4-4-12 form, a hyphen-less 32-hex run, and the every-4-digit grouping all
// parse, while a hyphen elsewhere is rejected (PG's exact algorithm, not a looser strip-all). On
// success the reason is ""; on malformed input the bytes are nil and the reason explains why (the
// caller raises it as a 22P02). The inverse of renderUUID for the canonical form, so it round-trips.
func parseUUID(s string) (b []byte, reason string) {
	pos := 0
	braces := len(s) > 0 && s[0] == '{'
	if braces {
		pos = 1
	}
	out := make([]byte, 16)
	for i := 0; i < 16; i++ {
		if pos+1 >= len(s) {
			return nil, "invalid uuid: too few hexadecimal digits"
		}
		hi, okHi := hexVal(s[pos])
		lo, okLo := hexVal(s[pos+1])
		if !okHi || !okLo {
			return nil, "invalid hexadecimal digit in uuid"
		}
		out[i] = hi<<4 | lo
		pos += 2
		// A hyphen is consumed only after a whole pair of bytes (odd byte index) and never
		// after the last byte — exactly PostgreSQL's string_to_uuid rule.
		if i%2 == 1 && i < 15 && pos < len(s) && s[pos] == '-' {
			pos++
		}
	}
	if braces {
		if pos >= len(s) || s[pos] != '}' {
			return nil, "invalid uuid: missing or misplaced closing brace"
		}
		pos++
	}
	if pos != len(s) {
		return nil, "invalid uuid: trailing characters after the 16 bytes"
	}
	return out, ""
}

// renderUUID formats 16 bytes as the canonical RFC 4122 text form: 32 lowercase hex digits in
// the 8-4-4-4-12 grouping joined by hyphens (PostgreSQL uuid_out). Byte-identical across cores
// (CLAUDE.md §8), so case and grouping are fixed here.
func renderUUID(b []byte) string {
	const hexd = "0123456789abcdef"
	out := make([]byte, 0, 36)
	for i, by := range b {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out = append(out, '-')
		}
		out = append(out, hexd[by>>4], hexd[by&0x0f])
	}
	return string(out)
}

// renderByteaString is byteaout (types.md §13): `\x` and the body's lowercase hex, rendered from the
// body as held. The hex is built a stack chunk at a time and written whole: one allocation (the
// result), and no per-byte Builder call on this per-row path.
func renderByteaString(b string) string {
	const hexd = "0123456789abcdef"
	var sb strings.Builder
	sb.Grow(2 + 2*len(b))
	sb.WriteString(`\x`)
	var chunk [128]byte
	for len(b) > 0 {
		n := min(len(b), len(chunk)/2)
		for i := 0; i < n; i++ {
			chunk[2*i], chunk[2*i+1] = hexd[b[i]>>4], hexd[b[i]&0x0f]
		}
		sb.Write(chunk[:2*n])
		b = b[n:]
	}
	return sb.String()
}

// renderUUIDString is renderUUID over the 16 bytes held as a string.
func renderUUIDString(b string) string {
	const hexd = "0123456789abcdef"
	var out [36]byte
	n := 0
	for i := 0; i < len(b); i++ {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out[n] = '-'
			n++
		}
		out[n], out[n+1] = hexd[b[i]>>4], hexd[b[i]&0x0f]
		n += 2
	}
	return string(out[:n])
}

// IsNull reports whether the value is SQL NULL.
func (v Value) IsNull() bool { return v.kind == ValNull }

// Kind reports the value's type. A NULL of any type is ValNull.
func (v Value) Kind() ValueKind {
	if v.kind == ValHost {
		if _, ok := v.ref.(string); ok {
			switch v.num {
			case uuidHostID:
				return ValUUID
			case byteaHostID:
				return ValBytea
			}
		}
	}
	return v.kind
}

// isNullTest evaluates `IS NULL` (negated=false) / `IS NOT NULL` (negated=true) for this value.
// For a composite the rule is PG's all-fields rule and is **NON-recursive** (the empirically-probed
// PG 18 behavior — the differential oracle): a field counts as "null" only if it is itself SQL-NULL;
// a *composite-valued* field is a non-null value, so it counts as PRESENT and is not descended into.
// `IS NULL` is TRUE iff this value is SQL-NULL or every immediate field is SQL-NULL; `IS NOT NULL`
// is TRUE iff this value is non-NULL and every immediate field is non-SQL-NULL. So `ROW(1, NULL)`
// is FALSE for both, and `ROW(ROW(NULL,NULL), ROW(NULL,NULL)) IS NULL` is FALSE (the inner rows are
// non-null values). A scalar follows the ordinary rule. Always definite (never UNKNOWN).
func (v Value) isNullTest(negated bool) bool {
	switch v.kind {
	case ValComposite:
		fields := *v.composite()
		if negated {
			// IS NOT NULL: every immediate field is a non-(SQL-)NULL value.
			for _, f := range fields {
				if f.kind == ValNull {
					return false
				}
			}
			return true
		}
		// IS NULL: every immediate field is SQL-NULL (a composite-valued field is NOT).
		for _, f := range fields {
			if f.kind != ValNull {
				return false
			}
		}
		return true
	case ValNull:
		// A whole-value NULL: IS NULL → true, IS NOT NULL → false.
		return !negated
	default:
		// Any present scalar: IS NULL → false, IS NOT NULL → true.
		return negated
	}
}

// isTrue reports whether the value is boolean TRUE: a WHERE expression keeps a row
// only when it is TRUE; FALSE and NULL/unknown both reject (CLAUDE.md §4, Kleene).
func (v Value) isTrue() bool { return v.kind == ValBool && v.boolVal() }

// threeValued is the result of a three-valued comparison (CLAUDE.md §4):
// TRUE / FALSE / UNKNOWN. UNKNOWN arises whenever a NULL participates.
type threeValued int

const (
	// tvTrue comparison result.
	tvTrue threeValued = iota
	// tvFalse comparison result.
	tvFalse
	// tvUnknown comparison result (a NULL participated).
	tvUnknown
)

// isTrue reports whether a WHERE predicate selects a row: only TRUE selects;
// UNKNOWN (NULL) and FALSE both reject (CLAUDE.md §4).
func (t threeValued) isTrue() bool { return t == tvTrue }

// sqlLiteral renders v as a SQL literal that re-parses to v when assigned to a column of its type
// (introspection.md §5 column_default): an integer, decimal, or boolean renders bare by Render; every
// other value renders its canonical text quoted, ' doubled. NULL renders NULL.
func (v Value) sqlLiteral() string {
	switch v.kind {
	case ValNull, ValInt, ValBool, ValDecimal:
		return v.String()
	}
	return "'" + strings.ReplaceAll(v.String(), "'", "''") + "'"
}

// String returns the value's canonical text: PostgreSQL's output format for its type (booleans
// as "true"/"false", bytea as "\x…" hex, arrays as "{…}", json verbatim, and so on), and "NULL"
// for NULL. A timestamptz, at any depth, renders in UTC ("+00"), so the text means the same
// instant under any session time zone; [Session.Render] renders in the session's time zone
// instead, as PostgreSQL shows a result column.
func (v Value) String() string {
	switch v.kind {
	case ValNull:
		return "NULL"
	case ValBool:
		if v.boolVal() {
			return "true"
		}
		return "false"
	case ValText:
		return v.str()
	case ValBpchar:
		// A bpchar renders with its padding (bpchar.md §2).
		return v.str()
	case ValDecimal:
		// Decimal renders as its canonical base-10 string, preserving display scale
		// (the D tag — spec/design/decimal.md §6).
		return v.decimal().String()
	case ValTimestamp:
		return renderTimestamp(v.num)
	case ValTimestamptz:
		// The zone-free canonical render (UTC, +00); renderIn renders in a session zone.
		return renderTimestamptz(v.num)
	case ValDate:
		return renderDate(int32(v.num))
	case ValTime:
		return renderTime(v.num)
	case ValInterval:
		return renderInterval(v.interval())
	case ValFloat32:
		// PostgreSQL's float4out / float8out text (spec/design/float.md §9).
		return renderFloatPG(float64(v.f32()), 32)
	case ValFloat64:
		return renderFloatPG(v.f64(), 64)
	case ValComposite:
		// A composite renders as PG record_out: `(f1,f2,…)` with per-field quoting
		// (spec/design/composite.md §8). The renderer recurses (a composite field's text is itself
		// quoted because it contains parens/commas).
		return recordOut(*v.composite())
	case ValArray:
		// An array renders as PG array_out: `{e1,e2,…}` (nested braces for a multidim value, an
		// optional `[l:u]=` prefix when any lower bound ≠ 1), with per-element quoting and an
		// unquoted `NULL` for a null element (spec/design/array.md §7).
		return arrayOut(v.arrayVal())
	case ValRange:
		// A range renders as PG range_out: `empty`, or `[lo,hi)` with bracket/inclusivity, an
		// omitted bound for infinite, and per-bound quoting where the element text has special
		// chars (e.g. a tsrange bound's space — spec/design/ranges.md §5).
		return rangeOut(v.rangeVal())
	case ValJSON:
		// json renders its stored bytes verbatim (json_out — the identity, §4).
		return v.str()
	case ValJSONB:
		// jsonb renders the canonical PG text (jsonb_out — §6.2).
		return jsonbOut(v.jsonb())
	case ValJSONPath:
		// jsonpath renders its canonical normalized text (the stored Str).
		return v.str()
	case ValEnum:
		// An enum renders its label (enum_out, spec/design/enum.md §2).
		return v.enumLabel().Label
	case ValHost:
		// A host value renders through its type's output (host-types.md §3).
		return hostOutput(v)
	case valUnfetched:
		panic("BUG: unfetched large value escaped the storage layer")
	default:
		return strconv.FormatInt(v.num, 10)
	}
}

// renderIn renders as PostgreSQL shows a result column in a session zone (timezones.md §9.5):
// exactly Render, except every timestamptz — at any depth inside an array, composite, or range —
// renders in zone (+HH / +HH:MM / +HH:MM:SS; ±infinity bare). Fails 22008 only for a finite instant
// whose local reading leaves the i64 range (timezones.md §6).
func (v Value) renderIn(zone zoneRef) (string, error) {
	return v.renderZoned(&zone)
}

// renderZoned is the shared body of Render (zone == nil, the canonical UTC render, infallible) and
// renderIn (zone != nil).
func (v Value) renderZoned(zone *zoneRef) (string, error) {
	switch v.kind {
	case ValTimestamptz:
		if zone != nil {
			return renderTimestamptzIn(v.num, *zone)
		}
	case ValHost:
		if zone != nil && v.zoneRendered() {
			// A host type naming timestamptz_io renders in the zone as timestamptz does
			// (builtin-registration.md §7 step 6c item 6c).
			return renderTimestamptzIn(v.num, *zone)
		}
	case ValComposite:
		return recordOutZoned(*v.composite(), zone)
	case ValArray:
		return arrayOutZoned(v.arrayVal(), zone)
	case ValRange:
		return rangeOutZoned(v.rangeVal(), zone)
	}
	return v.String(), nil
}

// zoneRenderCount reports how many finite timestamptz values a session-zone render of v converts —
// each one timezone cost unit when the engine renders it (the array → text cast, timezones.md
// §9.5). NULL and ±infinity count nothing; containers are walked at every depth.
func (v Value) zoneRenderCount() int64 {
	switch v.kind {
	case ValTimestamptz:
		if v.num != negInfinity && v.num != posInfinity {
			return 1
		}
	case ValHost:
		if v.zoneRendered() && v.num != negInfinity && v.num != posInfinity {
			return 1
		}
	case ValComposite:
		var n int64
		for _, f := range *v.composite() {
			n += f.zoneRenderCount()
		}
		return n
	case ValArray:
		var n int64
		for _, e := range v.arrayVal().Elements {
			n += e.zoneRenderCount()
		}
		return n
	case ValRange:
		r := v.rangeVal()
		var n int64
		if r.Lower != nil {
			n += r.Lower.zoneRenderCount()
		}
		if r.Upper != nil {
			n += r.Upper.zoneRenderCount()
		}
		return n
	}
	return 0
}

func bool3(b bool) threeValued {
	if b {
		return tvTrue
	}
	return tvFalse
}

// numericCmp compares two numeric values by value, promoting an integer operand to decimal
// when its sibling is decimal (the integer↔decimal cross-family rule — spec/types/compare.toml).
// ok=false for any non-numeric pair (text, boolean, NULL), which callers treat as UNKNOWN.
func numericCmp(a, b Value) (int, bool) {
	switch {
	case a.kind == ValInt && b.kind == ValInt:
		switch {
		case a.num < b.num:
			return -1, true
		case a.num > b.num:
			return 1, true
		default:
			return 0, true
		}
	case a.kind == ValDecimal && b.kind == ValDecimal:
		return a.decimal().Cmp(*b.decimal()), true
	case a.kind == ValInt && b.kind == ValDecimal:
		var buf [3]uint32 // the widened integer is read by the compare and dropped
		return decimalFromInt64Buf(a.num, &buf).Cmp(*b.decimal()), true
	case a.kind == ValDecimal && b.kind == ValInt:
		var buf [3]uint32
		return a.decimal().Cmp(decimalFromInt64Buf(b.num, &buf)), true
	case a.isFloat() && (b.kind == ValInt || b.kind == ValDecimal):
		return floatTotalCmp(a.asF64(), numericAsF64(b)), true
	case (a.kind == ValInt || a.kind == ValDecimal) && b.isFloat():
		return floatTotalCmp(numericAsF64(a), b.asF64()), true
	default:
		return 0, false
	}
}

// numericAsF64 is an integer or decimal value converted to f64 for a comparison with a float inside
// a row or record (float.md §6: the integer or decimal side takes its implicit cast to f64). The
// value-order fallback only: a resolved comparison converts such a field first (reRowFloat,
// rowFloatConvs), raising 22003 for a decimal outside the f64 range, so none reaches here.
func numericAsF64(v Value) float64 {
	if v.kind == ValInt {
		return float64(v.num)
	}
	f, _ := strconv.ParseFloat(v.decimal().String(), 64)
	return f
}

// eq3 is three-valued equality. NULL compared with anything (including NULL) is
// UNKNOWN — equality is not reflexive across NULL (CLAUDE.md §4). Integers compare by
// value (all integer types promote losslessly into i64); text compares by the C
// collation — raw UTF-8 bytes, which for UTF-8 equals code-point order
// (spec/design/types.md §11). Go string == / < / > already compare by byte order;
// booleans compare by value (false < true). A mixed cross-family pair never reaches here
// — the resolver rejects it (42804).
func (v Value) eq3(o Value) threeValued {
	// Poisoned (large-values.md §14): an unfetched value must never be compared — falling
	// through to UNKNOWN would silently read it as NULL.
	if v.kind == valUnfetched || o.kind == valUnfetched {
		panic("BUG: unfetched large value escaped the storage layer")
	}
	if v.kind == ValNull || o.kind == ValNull {
		return tvUnknown
	}
	if c, ok := numericCmp(v, o); ok {
		return bool3(c == 0)
	}
	if v.isFloat() && o.isFloat() {
		// The PG float8 TOTAL order (NOT raw IEEE): -0 = +0, NaN = NaN, NaN largest. So
		// NaN = NaN is TRUE (spec/design/float.md §3). Mixed widths promote to f64.
		return bool3(floatTotalCmp(v.asF64(), o.asF64()) == 0)
	}
	if v.kind == ValText && o.kind == ValText {
		return bool3(v.str() == o.str())
	}
	// A bpchar compares its stripped value, and meets text as text: only the bpchar side is
	// stripped (bpchar.md §4/§5).
	if v.isStringKind() && o.isStringKind() {
		return bool3(v.stringView() == o.stringView())
	}
	if v.kind == ValBool || o.kind == ValBool {
		return bool3(v.boolVal() == o.boolVal())
	}
	// Host values (uuid and bytea among them, host-types.md §2.2) compare by their class's order (§1).
	if v.kind == ValHost && o.kind == ValHost {
		return bool3(hostEq(v, o))
	}
	// Timestamps compare by the i64 instant (infinity is just an extreme value).
	if v.kind == ValTimestamp && o.kind == ValTimestamp {
		return bool3(v.num == o.num)
	}
	if v.kind == ValTimestamptz && o.kind == ValTimestamptz {
		return bool3(v.num == o.num)
	}
	// Dates compare by the i32 day count (infinity is just an extreme value).
	if v.kind == ValDate && o.kind == ValDate {
		return bool3(v.num == o.num)
	}
	if v.kind == ValTime && o.kind == ValTime {
		return bool3(v.num == o.num)
	}
	// Intervals compare by the canonical 128-bit span (spec/design/interval.md §2).
	if v.kind == ValInterval && o.kind == ValInterval {
		return bool3(v.interval().spanCmp(o.interval()) == 0)
	}
	// Enums compare by sort key (spec/design/enum.md §3).
	if v.kind == ValEnum && o.kind == ValEnum {
		return bool3(bytes.Equal(v.enumLabel().SortKey, o.enumLabel().SortKey))
	}
	// Composite `=` is element-wise 3VL (PG row comparison, spec/design/composite.md §5): FALSE if
	// any field is FALSE; else UNKNOWN if any field is UNKNOWN; else TRUE. So a FALSE field
	// dominates a NULL field. Arity matches (the resolver only compares two composites of the same
	// type). The recursion bottoms out in the field comparators.
	if v.kind == ValComposite && o.kind == ValComposite {
		a, b := *v.composite(), *o.composite()
		anyUnknown := false
		for i := range a {
			switch a[i].eq3(b[i]) {
			case tvFalse:
				return tvFalse
			case tvUnknown:
				anyUnknown = true
			}
		}
		if anyUnknown {
			return tvUnknown
		}
		return tvTrue
	}
	// Array `=` uses PG btree semantics (spec/design/array.md §5), NOT the composite 3VL rule: same
	// length and every element pair equal-or-both-NULL → TRUE, else FALSE. NULL elements are
	// comparable and mutually equal, so the result is ALWAYS definite (never UNKNOWN).
	if v.kind == ValArray && o.kind == ValArray {
		return bool3(arrayEqual(v.arrayVal(), o.arrayVal()))
	}
	// Range `=` is structural over the canonical form (PG range btree, NOT 3VL): two ranges are equal
	// iff their canonical (empty + bounds + inclusivity) forms match — always definite
	// (spec/design/ranges.md §6). rangeTotalCmp == 0 agrees with this structural equality (the stored
	// form is canonical).
	if v.kind == ValRange && o.kind == ValRange {
		return bool3(rangeTotalCmp(v.rangeVal(), o.rangeVal()) == 0)
	}
	// jsonb `=` is structural over the canonical tree — always definite (PG btree, not 3VL; no SQL
	// NULLs inside a document, §5). Consistent with JSONNode.Cmp == 0. (json never reaches here — the
	// resolver maps any json comparison to 42883; jsonb comparison resolves in J2.)
	if v.kind == ValJSONB && o.kind == ValJSONB {
		return bool3(jsonbValueEqual(v.jsonb(), o.jsonb()))
	}
	return tvUnknown
}

// arrayEqual is PG array_eq (spec/design/array.md §5): same dimensionality AND lower bounds AND
// every element pair equal, where two NULL elements are mutually equal (NOT 3VL). So [2:4]={1,2,3}
// and {1,2,3} are not equal. Always definite.
func arrayEqual(a, b *ArrayVal) bool {
	if !intSliceEqual(a.Dims, b.Dims) || !int32SliceEqual(a.Lbounds, b.Lbounds) {
		return false
	}
	for i := range a.Elements {
		// btree NULL semantics: an element pair is equal iff its total order is 0 — NULL elements
		// are comparable and mutually equal, and a composite element recurses through the composite
		// total order (NULLs-last per field), NOT the 3VL Eq3 (which is UNKNOWN for a NULL field).
		// This is the array-of-composite fix (spec/design/array.md §5).
		if elemTotalCmp(a.Elements[i], b.Elements[i]) != 0 {
			return false
		}
	}
	return true
}

func intSliceEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func int32SliceEqual(a, b []int32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// lt3 is the three-valued ordering predicate v < o (numerics by value with int↔decimal
// promotion; text by C collation = byte order; boolean by value, false < true).
func (v Value) lt3(o Value) threeValued {
	// Poisoned (large-values.md §14): an unfetched value must never be compared — falling
	// through to UNKNOWN would silently read it as NULL.
	if v.kind == valUnfetched || o.kind == valUnfetched {
		panic("BUG: unfetched large value escaped the storage layer")
	}
	if v.kind == ValNull || o.kind == ValNull {
		return tvUnknown
	}
	if c, ok := numericCmp(v, o); ok {
		return bool3(c < 0)
	}
	if v.isFloat() && o.isFloat() {
		return bool3(floatTotalCmp(v.asF64(), o.asF64()) < 0)
	}
	if v.kind == ValText && o.kind == ValText {
		return bool3(v.str() < o.str())
	}
	if v.isStringKind() && o.isStringKind() {
		return bool3(v.stringView() < o.stringView())
	}
	if v.kind == ValBool || o.kind == ValBool {
		return bool3(!v.boolVal() && o.boolVal())
	}
	// Host values (uuid and bytea among them, host-types.md §2.2) compare by their class's order (§1).
	if v.kind == ValHost && o.kind == ValHost {
		return bool3(hostCmp(v, o) < 0)
	}
	if v.kind == ValTimestamp && o.kind == ValTimestamp {
		return bool3(v.num < o.num)
	}
	if v.kind == ValTimestamptz && o.kind == ValTimestamptz {
		return bool3(v.num < o.num)
	}
	if v.kind == ValDate && o.kind == ValDate {
		return bool3(v.num < o.num)
	}
	if v.kind == ValTime && o.kind == ValTime {
		return bool3(v.num < o.num)
	}
	if v.kind == ValInterval && o.kind == ValInterval {
		return bool3(v.interval().spanCmp(o.interval()) < 0)
	}
	if v.kind == ValEnum && o.kind == ValEnum {
		return bool3(bytes.Compare(v.enumLabel().SortKey, o.enumLabel().SortKey) < 0)
	}
	// Composite `<` is lexicographic with PG row-comparison NULL propagation
	// (spec/design/composite.md §5): the first field that is not equal decides via its own `<`; a
	// field whose `=` is UNKNOWN (a NULL operand) makes the whole comparison UNKNOWN; all-equal rows
	// are not `<`.
	if v.kind == ValComposite && o.kind == ValComposite {
		return compositeOrder3(*v.composite(), *o.composite(), false)
	}
	// Array `<` uses the PG array_cmp total order (spec/design/array.md §5): element-wise, NULL
	// sorts after every non-NULL (NULLs mutually equal), shorter prefix first. Always definite.
	if v.kind == ValArray && o.kind == ValArray {
		return bool3(arrayTotalCmp(v.arrayVal(), o.arrayVal()) < 0)
	}
	// Range `<` uses the PG range_cmp total order (spec/design/ranges.md §6): `empty` below every
	// non-empty, then lower bound, then upper bound — accounting for infinity and inclusivity. Always
	// definite (the btree total order), never UNKNOWN.
	if v.kind == ValRange && o.kind == ValRange {
		return bool3(rangeTotalCmp(v.rangeVal(), o.rangeVal()) < 0)
	}
	// jsonb `<` uses PG's total btree order (spec/design/json.md §5): type rank, then per-kind
	// ordering (containers by count first). Always definite, never UNKNOWN.
	if v.kind == ValJSONB && o.kind == ValJSONB {
		return bool3(v.jsonb().cmp(o.jsonb()) < 0)
	}
	return tvUnknown
}

// gt3 is the three-valued ordering predicate v > o (numerics by value with int↔decimal
// promotion; text by C collation = byte order; boolean by value, false < true).
func (v Value) gt3(o Value) threeValued {
	// Poisoned (large-values.md §14): an unfetched value must never be compared — falling
	// through to UNKNOWN would silently read it as NULL.
	if v.kind == valUnfetched || o.kind == valUnfetched {
		panic("BUG: unfetched large value escaped the storage layer")
	}
	if v.kind == ValNull || o.kind == ValNull {
		return tvUnknown
	}
	if c, ok := numericCmp(v, o); ok {
		return bool3(c > 0)
	}
	if v.isFloat() && o.isFloat() {
		return bool3(floatTotalCmp(v.asF64(), o.asF64()) > 0)
	}
	if v.kind == ValText && o.kind == ValText {
		return bool3(v.str() > o.str())
	}
	if v.isStringKind() && o.isStringKind() {
		return bool3(v.stringView() > o.stringView())
	}
	if v.kind == ValBool || o.kind == ValBool {
		return bool3(v.boolVal() && !o.boolVal())
	}
	// Host values (uuid and bytea among them, host-types.md §2.2) compare by their class's order (§1).
	if v.kind == ValHost && o.kind == ValHost {
		return bool3(hostCmp(v, o) > 0)
	}
	if v.kind == ValTimestamp && o.kind == ValTimestamp {
		return bool3(v.num > o.num)
	}
	if v.kind == ValTimestamptz && o.kind == ValTimestamptz {
		return bool3(v.num > o.num)
	}
	if v.kind == ValDate && o.kind == ValDate {
		return bool3(v.num > o.num)
	}
	if v.kind == ValTime && o.kind == ValTime {
		return bool3(v.num > o.num)
	}
	if v.kind == ValInterval && o.kind == ValInterval {
		return bool3(v.interval().spanCmp(o.interval()) > 0)
	}
	if v.kind == ValEnum && o.kind == ValEnum {
		return bool3(bytes.Compare(v.enumLabel().SortKey, o.enumLabel().SortKey) > 0)
	}
	// Composite `>` — the lexicographic mirror of `<` (spec/design/composite.md §5).
	if v.kind == ValComposite && o.kind == ValComposite {
		return compositeOrder3(*v.composite(), *o.composite(), true)
	}
	// Array `>` — the total-order mirror of `<` (spec/design/array.md §5).
	if v.kind == ValArray && o.kind == ValArray {
		return bool3(arrayTotalCmp(v.arrayVal(), o.arrayVal()) > 0)
	}
	// Range `>` — the total-order mirror of `<` (spec/design/ranges.md §6).
	if v.kind == ValRange && o.kind == ValRange {
		return bool3(rangeTotalCmp(v.rangeVal(), o.rangeVal()) > 0)
	}
	// jsonb `>` — the total-order mirror of `<` (spec/design/json.md §5).
	if v.kind == ValJSONB && o.kind == ValJSONB {
		return bool3(v.jsonb().cmp(o.jsonb()) > 0)
	}
	return tvUnknown
}

// notDistinctFrom is NULL-safe equality — the `IS NOT DISTINCT FROM` primitive
// (CLAUDE.md §4, spec/design/functions.md §3). NULL is a comparable value, not a poison:
// two NULLs are "not distinct" (the same), a NULL and a present value are distinct, and
// two present integers compare by value. The answer is always definite — there is no
// UNKNOWN here, which is the whole point of the operator. `IS DISTINCT FROM` is the
// negation of this. (The resolver guarantees integer/NULL operands, so non-null values
// reduce to Eq3, which is definite when neither side is NULL.)
func (v Value) notDistinctFrom(o Value) bool {
	if v.kind == ValNull || o.kind == ValNull {
		return v.kind == ValNull && o.kind == ValNull
	}
	// Two composites are "not distinct" iff structurally equal — NULL-safe, so a NULL field equals a
	// NULL field (the value-level structural equality, not the 3VL Eq3).
	if v.kind == ValComposite && o.kind == ValComposite {
		return compositeValueEqual(*v.composite(), *o.composite())
	}
	// Two arrays are "not distinct" iff structurally equal (the same btree equality as `=`; NULL
	// elements are mutually equal — spec/design/array.md §5).
	if v.kind == ValArray && o.kind == ValArray {
		return arrayEqual(v.arrayVal(), o.arrayVal())
	}
	return v.eq3(o) == tvTrue
}

// compositeValueEqual is structural (value-level) equality over two composite field lists
// (spec/design/composite.md §2): same arity and every field NULL-safe-equal, recursing into nested
// composites. NULL fields are equal here (the DISTINCT/GROUP BY rule — Null == Null is true at the
// value level); the three-valued Eq3 differs (§5). Mirrors Rust's structural PartialEq.
func compositeValueEqual(a, b []Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].notDistinctFrom(b[i]) {
			return false
		}
	}
	return true
}

// compositeOrder3 is three-valued lexicographic row ordering (PG row comparison,
// spec/design/composite.md §5), shared by Lt3 (gt=false) and Gt3 (gt=true): walk fields; the first
// whose `=` is FALSE decides via that field's `<`/`>`; the first whose `=` is UNKNOWN (a NULL
// operand) makes the whole comparison UNKNOWN; all-equal rows are neither `<` nor `>` (FALSE).
// Arity matches (same composite type — the resolver's gate).
func compositeOrder3(a, b []Value, gt bool) threeValued {
	for i := range a {
		switch a[i].eq3(b[i]) {
		case tvTrue:
			continue
		case tvFalse:
			if gt {
				return a[i].gt3(b[i])
			}
			return a[i].lt3(b[i])
		case tvUnknown:
			return tvUnknown
		}
	}
	return tvFalse
}

// recordOut renders a composite's fields as PG record_out (spec/design/composite.md §8):
// `(f1,f2,…)`. A NULL field is the empty string between delimiters; every other field is rendered
// by its own Render and double-quoted iff it is empty or contains a delimiter / quote / backslash /
// whitespace. Inside the quotes PostgreSQL **doubles** an embedded `"` → `""` and an embedded
// `\` → `\\` (NOT backslash-escaping — parseRecordTokens / record_in is the exact inverse). Recurses
// naturally — a nested composite's text contains parens/commas, so it is quoted. The spelling must
// equal PG byte-for-byte (CLAUDE.md §8).
func recordOut(fields []Value) string {
	s, err := recordOutZoned(fields, nil)
	if err != nil {
		panic("BUG: the canonical render cannot fail")
	}
	return s
}

// recordOutZoned is recordOut with each field rendered by renderZoned — a timestamptz field in zone
// when one is given (timezones.md §9.5).
func recordOutZoned(fields []Value, zone *zoneRef) (string, error) {
	var b strings.Builder
	b.WriteByte('(')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		if f.kind == ValNull {
			continue // a NULL field is the empty string between delimiters (unquoted)
		}
		s, err := f.renderElementZoned(zone)
		if err != nil {
			return "", err
		}
		if recordFieldNeedsQuote(s) {
			b.WriteByte('"')
			for _, ch := range s {
				// PG doubles `"` and `\` (rowtypes.c record_out): emit the char twice.
				if ch == '"' || ch == '\\' {
					b.WriteRune(ch)
				}
				b.WriteRune(ch)
			}
			b.WriteByte('"')
		} else {
			b.WriteString(s)
		}
	}
	b.WriteByte(')')
	return b.String(), nil
}

// parseRecordTokens is the PG record_in tokenizer (spec/design/composite.md §8) — the exact inverse
// of recordOut. It splits the text of a composite literal `(f1,f2,…)` into its raw field tokens
// **without** type coercion: the caller (the executor) coerces each token to its field type. A field
// is either quoted (`"…"` with `""`→`"` and `\x`→`x` un-escaping) or unquoted (read literally up to
// the next top-level `,`/`)`, with `\x`→`x`); an **unquoted empty** field is SQL-NULL (a nil token),
// a quoted empty field is the empty string (a non-nil token ""). Surrounding ASCII whitespace around
// the whole literal is ignored; whitespace *inside* an unquoted token is preserved (PG leaves
// trimming to each field's input function). The second result is false on a malformed literal — the
// executor maps that to 22P02 (kept error-free so value need not depend on the error type).
func parseRecordTokens(input string) ([]*string, bool) {
	s := strings.TrimFunc(input, func(r rune) bool { return r <= 0x7F && asciiSpace(byte(r)) })
	runes := []rune(s)
	pos := 0
	peek := func() (rune, bool) {
		if pos < len(runes) {
			return runes[pos], true
		}
		return 0, false
	}
	next := func() (rune, bool) {
		if pos < len(runes) {
			r := runes[pos]
			pos++
			return r, true
		}
		return 0, false
	}
	if c, ok := next(); !ok || c != '(' {
		return nil, false
	}
	var fields []*string
	for {
		var buf strings.Builder
		quoted := false
		present := false
		if c, ok := peek(); ok && c == '"' {
			quoted = true
			present = true
			pos++ // opening quote
			for {
				c, ok := next()
				if !ok {
					return nil, false // unterminated quoted field
				}
				switch c {
				case '"':
					if p, ok := peek(); ok && p == '"' {
						pos++
						buf.WriteByte('"') // doubled quote → one quote
						continue
					}
					goto closedQuote // closing quote
				case '\\':
					e, ok := next()
					if !ok {
						return nil, false
					}
					buf.WriteRune(e)
				default:
					buf.WriteRune(c)
				}
			}
		closedQuote:
			// A quoted field may be followed by ASCII whitespace before the delimiter (PG).
			for {
				if c, ok := peek(); ok && c <= 0x7F && asciiSpace(byte(c)) {
					pos++
					continue
				}
				break
			}
		} else {
			// Unquoted: read literally until a top-level `,`/`)`, processing `\x`→`x`.
			for {
				c, ok := peek()
				if !ok {
					return nil, false // missing ')'
				}
				if c == ',' || c == ')' {
					break
				}
				if c == '\\' {
					pos++
					e, ok := next()
					if !ok {
						return nil, false
					}
					buf.WriteRune(e)
					present = true
					continue
				}
				buf.WriteRune(c)
				present = true
				pos++
			}
		}
		// An unquoted empty field is SQL-NULL; a quoted (even empty) field is the string.
		if present || quoted {
			str := buf.String()
			fields = append(fields, &str)
		} else {
			fields = append(fields, nil)
		}
		c, _ := next()
		switch c {
		case ',':
			continue
		case ')':
			goto done
		default:
			return nil, false
		}
	}
done:
	// Nothing but trailing nothing may follow the closing ')'.
	if pos != len(runes) {
		return nil, false
	}
	return fields, true
}

// asciiSpace reports whether b is a C-locale whitespace byte (isspace): space, tab, newline,
// vertical tab, form feed, carriage return.
func asciiSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// recordFieldNeedsQuote reports whether a record_out field token must be double-quoted: the empty
// string, or any token containing a comma, parenthesis, double-quote, backslash, or whitespace
// (C-locale isspace: space, tab, newline, vertical tab, form feed, carriage return) — PostgreSQL's
// exact rule (spec/design/composite.md §8).
func recordFieldNeedsQuote(s string) bool {
	if s == "" {
		return true
	}
	for _, c := range s {
		switch c {
		case '"', '\\', '(', ')', ',', ' ', '\t', '\n', '\v', '\f', '\r':
			return true
		}
	}
	return false
}

// arrayTotalCmp is the PG array_cmp total order over two arrays (spec/design/array.md §5): walk the
// flattened element pairs (the first non-equal pair decides), then fewer total elements sorts first,
// then smaller ndim, then per dimension smaller length and smaller lower bound. NULL elements are
// comparable — NULL sorts AFTER every non-NULL and two NULLs are equal (the NULLs-last total order).
// Always total/definite.
func arrayTotalCmp(a, b *ArrayVal) int {
	n := len(a.Elements)
	if len(b.Elements) < n {
		n = len(b.Elements)
	}
	for i := 0; i < n; i++ {
		if c := elemTotalCmp(a.Elements[i], b.Elements[i]); c != 0 {
			return c
		}
	}
	return arrayShapeCmp(a, b)
}

// arrayShapeCmp is arrayTotalCmp's tail once every shared element pair compared equal: fewer total
// elements first, then smaller ndim, then per dimension smaller length and smaller lower bound.
func arrayShapeCmp(a, b *ArrayVal) int {
	if c := cmpInt(len(a.Elements), len(b.Elements)); c != 0 {
		return c
	}
	if c := cmpInt(a.Ndim(), b.Ndim()); c != 0 {
		return c
	}
	for d := 0; d < a.Ndim(); d++ {
		if c := cmpInt(a.Dims[d], b.Dims[d]); c != 0 {
			return c
		}
		if c := cmpInt(int(a.Lbounds[d]), int(b.Lbounds[d])); c != 0 {
			return c
		}
	}
	return 0
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// elemTotalCmp is a total order over two array elements with NULL the largest value (NULLs-last)
// and two NULLs equal. A composite element recurses through the composite total order (NULLs-last
// per field) and a nested array through arrayTotalCmp — NOT the composite 3VL Eq3/Lt3, which can be
// UNKNOWN for a NULL field and would break array comparison's "always a definite boolean" guarantee
// (spec/design/array.md §5 — the array-of-composite subtlety; this must agree with valueCmp, the
// ORDER BY path). A present scalar element uses its definite Eq3/Lt3.
func elemTotalCmp(x, y Value) int {
	xn, yn := x.kind == ValNull, y.kind == ValNull
	switch {
	case xn && yn:
		return 0
	case xn: // NULL sorts last
		return 1
	case yn:
		return -1
	case x.kind == ValComposite && y.kind == ValComposite:
		return compositeTotalCmp(*x.composite(), *y.composite())
	case x.kind == ValArray && y.kind == ValArray:
		return arrayTotalCmp(x.arrayVal(), y.arrayVal())
	}
	if x.eq3(y) == tvTrue {
		return 0
	}
	if x.lt3(y) == tvTrue {
		return -1
	}
	return 1
}

// compositeTotalCmp is the total order over two composite values of the same type: lexicographic
// over fields, each compared by elemTotalCmp (so a NULL field sorts last and two NULL fields are
// equal — the composite sort key, NOT the 3VL row comparison), with a field-count tiebreak for
// totality. Kept identical to the composite ORDER BY key (valueCmp's composite arm) so the array
// `<` operator and ORDER BY never disagree (spec/design/array.md §5).
func compositeTotalCmp(a, b []Value) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := elemTotalCmp(a[i], b[i]); c != 0 {
			return c
		}
	}
	return cmpInt(len(a), len(b))
}

// renderElementZoned renders v as an element of a container's text (an array element or a composite
// field): exactly renderZoned, except a boolean is PostgreSQL's boolout spelling t/f — the text
// array_out / record_out embed ({t,f}, (t,1)). The top-level result cell keeps the canonical
// true/false (conformance.md §1), and a bool -> text cast stays true/false as PostgreSQL's booltext
// (spec/design/array.md §7).
func (v Value) renderElementZoned(zone *zoneRef) (string, error) {
	if v.kind == ValBool {
		if v.boolVal() {
			return "t", nil
		}
		return "f", nil
	}
	return v.renderZoned(zone)
}

// arrayOut renders an array's elements as PG array_out (spec/design/array.md §7): `{e1,e2,…}`. A
// NULL element is the unquoted token `NULL`; every other element is rendered by its own Render and
// double-quoted iff it is empty, equals the literal `NULL` (case-insensitive), or contains a
// delimiter / brace / quote / backslash / whitespace. Inside the quotes PostgreSQL **backslash-
// escapes** an embedded `"` → `\"` and `\` → `\\` (the contrast with record_out, which doubles).
// The empty array renders `{}`. Equals PG byte-for-byte (CLAUDE.md §8).
func arrayOut(a *ArrayVal) string {
	s, err := arrayOutZoned(a, nil)
	if err != nil {
		panic("BUG: the canonical render cannot fail")
	}
	return s
}

// arrayOutZoned is arrayOut with each element rendered by renderZoned — a timestamptz at any depth
// in zone when one is given (the session render and the array → text cast, timezones.md §9.5).
func arrayOutZoned(a *ArrayVal, zone *zoneRef) (string, error) {
	if len(a.Elements) == 0 {
		return "{}", nil // the empty array (ndim 0)
	}
	var b strings.Builder
	prefix := false
	for _, lb := range a.Lbounds {
		if lb != 1 {
			prefix = true
			break
		}
	}
	if prefix {
		for d := 0; d < a.Ndim(); d++ {
			b.WriteByte('[')
			b.WriteString(strconv.FormatInt(int64(a.Lbounds[d]), 10))
			b.WriteByte(':')
			b.WriteString(strconv.FormatInt(a.Ubound(d), 10))
			b.WriteByte(']')
		}
		b.WriteByte('=')
	}
	cursor := 0
	if err := renderArrayDim(a, 0, &cursor, &b, zone); err != nil {
		return "", err
	}
	return b.String(), nil
}

// renderArrayDim renders the brace structure for dimension d of a, consuming flattened elements via
// cursor (the helper for arrayOut). The innermost dimension renders elements; outer dimensions recurse.
func renderArrayDim(a *ArrayVal, d int, cursor *int, b *strings.Builder, zone *zoneRef) error {
	b.WriteByte('{')
	for k := 0; k < a.Dims[d]; k++ {
		if k > 0 {
			b.WriteByte(',')
		}
		if d+1 == a.Ndim() {
			if err := renderArrayElem(a.Elements[*cursor], b, zone); err != nil {
				return err
			}
			*cursor++
		} else if err := renderArrayDim(a, d+1, cursor, b, zone); err != nil {
			return err
		}
	}
	b.WriteByte('}')
	return nil
}

// renderArrayElem renders one array element (PG array_out quoting; a NULL element is unquoted NULL).
func renderArrayElem(e Value, b *strings.Builder, zone *zoneRef) error {
	if e.kind == ValNull {
		b.WriteString("NULL")
		return nil
	}
	s, err := e.renderElementZoned(zone)
	if err != nil {
		return err
	}
	if arrayElemNeedsQuote(s) {
		b.WriteByte('"')
		for _, ch := range s {
			if ch == '"' || ch == '\\' {
				b.WriteByte('\\')
			}
			b.WriteRune(ch)
		}
		b.WriteByte('"')
	} else {
		b.WriteString(s)
	}
	return nil
}

// arrayElemNeedsQuote reports whether an array_out element token must be double-quoted: the empty
// string, the literal `NULL` (any case — else it would parse back as a NULL element), or any token
// containing a comma, brace, double-quote, backslash, or whitespace — PostgreSQL's exact rule.
func arrayElemNeedsQuote(s string) bool {
	if s == "" || strings.EqualFold(s, "NULL") {
		return true
	}
	for _, c := range s {
		switch c {
		case '"', '\\', '{', '}', ',', ' ', '\t', '\n', '\v', '\f', '\r':
			return true
		}
	}
	return false
}

// malformedArray is 22P02 `malformed array literal: "{input}"` with PostgreSQL's array_in Detail
// (spec/design/error-fields.md §9.9.2); "" leaves the Detail absent.
func malformedArray(input, detail string) error {
	return newError(InvalidTextRepresentation, "malformed array literal: \""+input+"\"").withDetail(detail)
}

// parsedArray is the shape parseArrayLiteral read: the dimension lengths and lower bounds (both empty
// for the empty array). The elements themselves go to the caller's convert callback as they are read.
type parsedArray struct {
	Dims    []int
	Lbounds []int32
}

// arrayTokenKind is one token of the array_in contents scan (PostgreSQL's ArrayToken).
type arrayTokenKind int

const (
	arrayTokLevelStart arrayTokenKind = iota // {
	arrayTokLevelEnd                         // }
	arrayTokDelim                            // ,
	arrayTokElem                             // an element (text in the token buffer)
	arrayTokElemNull                         // the unquoted NULL element
)

// parseArrayLiteral is PostgreSQL 18's array_in step for step (spec/design/array.md §7,
// error-fields.md §9.9.2): an optional dimension prefix (`[l:u]` or `[u]` items, then `=`), then the
// brace contents read as tokens. Each element is handed to convert as it is read (nil = a NULL
// element), so an element's own input error precedes a later structural error. A malformed literal is
// 22P02 with the Detail naming where the scan stopped; a declared u<l is 2202E; the dimension limits
// are 54000; a seventh dimension is jed's 22P02 with no Detail (§9.7).
func parseArrayLiteral(input string, convert func(tok *string) error) (*parsedArray, error) {
	s := input
	p := 0
	skipSpace := func() {
		for p < len(s) && asciiSpace(s[p]) {
			p++
		}
	}
	// readDimInt is ReadDimensionInt: an optional sign and decimal digits; ok is false when there is no
	// integer (p left unchanged).
	readDimInt := func() (int64, bool, error) {
		start := p
		q := p
		if q < len(s) && (s[q] == '+' || s[q] == '-') {
			q++
		}
		digitsStart := q
		for q < len(s) && s[q] >= '0' && s[q] <= '9' {
			q++
		}
		if q == digitsStart {
			return 0, false, nil
		}
		p = q
		n, err := strconv.ParseInt(s[start:q], 10, 64)
		if err != nil || n < math.MinInt32 || n > math.MaxInt32 {
			return 0, false, newError(ProgramLimitExceeded, "array bound is out of integer range")
		}
		return n, true, nil
	}

	// 1. Dimensions.
	var declLb []int32
	var declDims []int
	for {
		skipSpace()
		if p >= len(s) || s[p] != '[' {
			break
		}
		p++
		if len(declDims) >= arrayMaxDim {
			return nil, malformedArray(input, "") // jed's 22P02 (PostgreSQL's 54000), §9.7
		}
		first, ok, err := readDimInt()
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, malformedArray(input, `"[" must introduce explicitly-specified array dimensions.`)
		}
		lb, ub := int64(1), first
		if p < len(s) && s[p] == ':' {
			p++
			lb = first
			ub, ok, err = readDimInt()
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, malformedArray(input, "Missing array dimension value.")
			}
		}
		if p >= len(s) || s[p] != ']' {
			return nil, malformedArray(input, `Missing "]" after array dimensions.`)
		}
		p++
		// PG ReadArrayDimensions, in its order: an inverted bound, an upper bound of exactly
		// i32::MAX (disallowed so `lb + len` stays computable — ArrayCheckBounds), then a
		// dimension length that overflows an i32.
		if ub < lb {
			return nil, arraySubscriptErr("upper bound cannot be less than lower bound")
		}
		if ub == math.MaxInt32 {
			return nil, newError(ProgramLimitExceeded, "array upper bound is too large: "+strconv.FormatInt(math.MaxInt32, 10))
		}
		if ub-lb+1 > math.MaxInt32 {
			return nil, arraySizeError()
		}
		declLb = append(declLb, int32(lb))
		declDims = append(declDims, int(ub-lb+1))
	}

	// 2. The opening brace.
	if len(declDims) == 0 {
		if p >= len(s) || s[p] != '{' {
			return nil, malformedArray(input, `Array value must start with "{" or dimension information.`)
		}
	} else {
		if p >= len(s) || s[p] != '=' {
			return nil, malformedArray(input, `Missing "=" after array dimensions.`)
		}
		p++
		skipSpace()
		if p >= len(s) || s[p] != '{' {
			return nil, malformedArray(input, `Array contents must start with "{".`)
		}
	}

	// 3. The contents (ReadArrayStr).
	specified := len(declDims) != 0
	ndim := len(declDims)
	var dim [arrayMaxDim]int
	for i := range dim {
		dim[i] = -1
	}
	copy(dim[:], declDims)
	var nelems [arrayMaxDim]int
	nest := 0
	nitems := 0
	frozen := specified
	expectDelim := false
	dimensionError := func() error {
		if specified {
			return malformedArray(input, "Specified array dimensions do not match array contents.")
		}
		return malformedArray(input, "Multidimensional arrays must have sub-arrays with matching dimensions.")
	}
	var buf strings.Builder
	for {
		tok, next, err := readArrayToken(input, p, &buf)
		if err != nil {
			return nil, err
		}
		p = next
		switch tok {
		case arrayTokLevelStart:
			if expectDelim {
				return nil, malformedArray(input, `Unexpected "{" character.`)
			}
			if nest >= arrayMaxDim {
				return nil, malformedArray(input, "") // jed's 22P02 (PostgreSQL's 54000), §9.7
			}
			nelems[nest] = 0
			nest++
			if nest > ndim {
				if frozen {
					return nil, dimensionError()
				}
				ndim = nest
			}
		case arrayTokLevelEnd:
			if nelems[nest-1] > 0 && !expectDelim {
				return nil, malformedArray(input, `Unexpected "}" character.`)
			}
			nest--
			if nest > 0 {
				nelems[nest-1]++
			}
			if dim[nest] < 0 {
				dim[nest] = nelems[nest]
			} else if nelems[nest] != dim[nest] {
				return nil, dimensionError()
			}
			expectDelim = true
		case arrayTokDelim:
			if !expectDelim {
				return nil, malformedArray(input, `Unexpected "," character.`)
			}
			expectDelim = false
		case arrayTokElem, arrayTokElemNull:
			if expectDelim {
				return nil, malformedArray(input, "Unexpected array element.")
			}
			var text *string
			if tok == arrayTokElem {
				v := buf.String()
				text = &v
			}
			if err := convert(text); err != nil {
				return nil, err
			}
			nitems++
			frozen = true
			if nest != ndim {
				return nil, dimensionError()
			}
			nelems[nest-1]++
			expectDelim = true
		}
		if nest == 0 {
			break
		}
	}

	// 4. Trailing text.
	for ; p < len(s); p++ {
		if !asciiSpace(s[p]) {
			return nil, malformedArray(input, "Junk after closing right brace.")
		}
	}
	// 5. No elements: the empty array, however many empty braces nested.
	if nitems == 0 {
		return &parsedArray{}, nil
	}
	dims := append([]int(nil), dim[:ndim]...)
	lbounds := make([]int32, ndim)
	for i := range lbounds {
		lbounds[i] = 1
	}
	if specified {
		copy(lbounds, declLb)
	}
	if err := checkArrayShape(dims, lbounds, nitems, arrayNewUpper); err != nil {
		return nil, err
	}
	return &parsedArray{Dims: dims, Lbounds: lbounds}, nil
}

// readArrayToken reads one token of the array contents from offset p (PostgreSQL's ReadArrayToken),
// returning it and the offset after it. An element's de-escaped text is left in buf.
func readArrayToken(input string, p int, buf *strings.Builder) (arrayTokenKind, int, error) {
	s := input
	buf.Reset()
	for {
		if p >= len(s) {
			return 0, 0, malformedArray(input, "Unexpected end of input.")
		}
		switch c := s[p]; {
		case c == '{':
			return arrayTokLevelStart, p + 1, nil
		case c == '}':
			return arrayTokLevelEnd, p + 1, nil
		case c == ',':
			return arrayTokDelim, p + 1, nil
		case c == '"':
			return readQuotedArrayElement(input, p+1, buf)
		case asciiSpace(c):
			p++
			continue
		}
		break
	}
	// An unquoted element, up to the next , or }. Trailing whitespace is dropped unless escaped.
	dstLen := 0
	hasEscapes := false
	for {
		if p >= len(s) {
			return 0, 0, malformedArray(input, "Unexpected end of input.")
		}
		c := s[p]
		switch {
		case c == '{':
			return 0, 0, malformedArray(input, `Unexpected "{" character.`)
		case c == '"':
			return 0, 0, malformedArray(input, "Incorrectly quoted array element.")
		case c == '\\':
			p++
			if p >= len(s) {
				return 0, 0, malformedArray(input, "Unexpected end of input.")
			}
			buf.WriteByte(s[p])
			p++
			dstLen = buf.Len()
			hasEscapes = true
		case c == ',' || c == '}':
			text := buf.String()[:dstLen]
			buf.Reset()
			buf.WriteString(text)
			if !hasEscapes && strings.EqualFold(text, "NULL") {
				return arrayTokElemNull, p, nil
			}
			return arrayTokElem, p, nil
		default:
			buf.WriteByte(c)
			if !asciiSpace(c) {
				dstLen = buf.Len()
			}
			p++
		}
	}
}

// readQuotedArrayElement reads a quoted element's body from offset p (just past the opening quote):
// `\` copies the next character; after the closing quote only whitespace may precede the next , { or
// } (which ends the token and is read next).
func readQuotedArrayElement(input string, p int, buf *strings.Builder) (arrayTokenKind, int, error) {
	s := input
	for {
		if p >= len(s) {
			return 0, 0, malformedArray(input, "Unexpected end of input.")
		}
		c := s[p]
		switch c {
		case '\\':
			p++
			if p >= len(s) {
				return 0, 0, malformedArray(input, "Unexpected end of input.")
			}
			buf.WriteByte(s[p])
			p++
		case '"':
			for p++; p < len(s); p++ {
				if s[p] == ',' || s[p] == '}' || s[p] == '{' {
					return arrayTokElem, p, nil
				}
				if !asciiSpace(s[p]) {
					return 0, 0, malformedArray(input, "Incorrectly quoted array element.")
				}
			}
			return 0, 0, malformedArray(input, "Unexpected end of input.")
		default:
			buf.WriteByte(c)
			p++
		}
	}
}

// --- boolean Value <-> ThreeValued bridges, and the Kleene connectives ----------
// A boolean Value carries the three-valued domain directly: TRUE = BoolValue(true),
// FALSE = BoolValue(false), UNKNOWN = NULL. The comparison primitives (Eq3/Lt3/Gt3)
// speak ThreeValued; from3 lifts their result into a boolean Value, and to3 projects a
// Value back so the connectives can reuse or3 (in executor.go).

// from3 lifts a three-valued result into a boolean Value (UNKNOWN → NULL).
func from3(t threeValued) Value {
	switch t {
	case tvTrue:
		return BoolValue(true)
	case tvFalse:
		return BoolValue(false)
	default:
		return NullValue()
	}
}

// to3 projects a Value into the three-valued domain. A non-boolean Value is UNKNOWN.
func to3(v Value) threeValued {
	if v.kind != ValBool {
		return tvUnknown
	}
	return bool3(v.boolVal())
}

// boolAnd is Kleene AND: FALSE dominates (false AND unknown = false); TRUE only when
// both are TRUE; otherwise UNKNOWN (NULL). This is why AND is not plain propagation.
func boolAnd(a, b Value) Value {
	ta, tb := to3(a), to3(b)
	switch {
	case ta == tvFalse || tb == tvFalse:
		return BoolValue(false)
	case ta == tvTrue && tb == tvTrue:
		return BoolValue(true)
	default:
		return NullValue()
	}
}

// boolOr is Kleene OR: TRUE dominates (true OR unknown = true); built on or3.
func boolOr(a, b Value) Value { return from3(or3(to3(a), to3(b))) }

// boolNot is Kleene NOT: genuine propagation — NOT NULL = NULL.
func boolNot(a Value) Value {
	switch to3(a) {
	case tvTrue:
		return BoolValue(false)
	case tvFalse:
		return BoolValue(true)
	default:
		return NullValue()
	}
}

// first is the bound pointer to an external form's first chain page.
func (u *unfetchedValue) first() pageRef { return pageRef{page: u.FirstPage, tag: u.firstTag} }
