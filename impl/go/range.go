package jed

import (
	"math"
	"strings"
	"sync"
)

// Range types (spec/design/ranges.md): the six built-in PostgreSQL range types as a structural
// container over a scalar element. This file holds the parts the cores hand-write (CLAUDE.md §5,
// the codec/comparator/text-I/O are not codegen'd): the Ranges descriptor lookup, the text
// input/output (rangeIn/rangeOut), and the canonicalization / empty-normalization / order check
// that produce a CANONICAL stored value (§4). The type-set facts come from the codegen'd Ranges
// table (ranges_gen.go). The value model is RangeVal; bounds are element Values.

// rangeByName looks up a range type by name (exact name), matching the canonical id or any
// alias (int4range → i32range). The second result is false if name is not one of the six ranges.
func rangeByName(name string) (rangeDesc, bool) {
	lname := name
	for _, r := range ranges {
		if r.ID == lname {
			return r, true
		}
		for _, a := range r.Aliases {
			if a == lname {
				return r, true
			}
		}
	}
	return rangeDesc{}, false
}

// rangeElem names a range's element by its range: the index of the range's descriptor in ranges
// (ranges.toml order). The element is the built-in type its descriptor names — a scalar, or the
// entry of a built-in with no scalar member — so no path keys a range by an element scalar
// (builtin-registration.md §7 step 6c item 5).
type rangeElem uint8

// rangeElemInfo is a range element's type in each of its forms.
type rangeElemInfo struct {
	dt  dataType
	col colType
	rt  resolvedType
}

var (
	rangeElemOnce  sync.Once
	rangeElemInfos []rangeElemInfo
)

// rangeElemTable resolves each range's element type once, by its descriptor's name.
func rangeElemTable() []rangeElemInfo {
	rangeElemOnce.Do(func() {
		infos := make([]rangeElemInfo, len(ranges))
		for i, r := range ranges {
			dt, ok := builtinTypeNamed(r.Element)
			if !ok {
				panic("BUG: a range element that names no built-in: " + r.Element)
			}
			col := scalarColType(dt.Scalar)
			if dt.Host != nil {
				col = hostColType(dt.Host.entry)
			}
			infos[i] = rangeElemInfo{dt: dt, col: col, rt: resolvedOfParamType(col)}
		}
		rangeElemInfos = infos
	})
	return rangeElemInfos
}

// coerce coerces v to the element assignment-style (storeValue's coercions: an integer range-checks,
// an int→decimal widens, a text→temporal parses; label names the value in an error).
func (r rangeElem) coerce(v Value, label string, iz *inputZone) (Value, error) {
	c := r.col()
	if c.Host == nil {
		return storeValue(v, c.Scalar, typmod{}, false, label, iz)
	}
	return coerceForStore(v, *c, typmod{}, false, label, iz)
}

// readText reads a range literal's bound text as an element value.
func (r rangeElem) readText(text string, iz *inputZone) (Value, error) {
	c := r.col()
	if c.Host == nil {
		return coerceStringLiteralToValue(text, c.Scalar, iz)
	}
	return storeHost(TextValue(text), c.Host, false, "range bound", iz)
}

// hint is the scalar context a range's element offers a bound or element operand (a literal or $N
// adapts to it); ok=false for an element with no scalar member.
func (r rangeElem) hint() (scalarType, bool) {
	c := r.col()
	return c.Scalar, c.Host == nil
}

// desc is the element's range descriptor.
func (r rangeElem) desc() rangeDesc { return ranges[r] }

// name is the element type's canonical name (i32range → i32).
func (r rangeElem) name() string { return ranges[r].Element }

// rangeName is the range type's canonical name (i32 → i32range).
func (r rangeElem) rangeName() string { return ranges[r].ID }

// dataType is the element's type (i32range → i32).
func (r rangeElem) dataType() dataType { return rangeElemTable()[r].dt }

// col is the element's column type: the type each bound is coerced to, stored and decoded as.
func (r rangeElem) col() *colType { return &rangeElemTable()[r].col }

// resolved is the element's resolved type.
func (r rangeElem) resolved() resolvedType { return rangeElemTable()[r].rt }

// rangeElemOf is the element of the range desc describes.
func rangeElemOf(desc rangeDesc) rangeElem {
	for i, r := range ranges {
		if r.ID == desc.ID {
			return rangeElem(i)
		}
	}
	panic("BUG: a range descriptor not in ranges: " + desc.ID)
}

// rangeElemNamed is the range element whose type's canonical name is name, ok=false when no range
// has that element.
func rangeElemNamed(name string) (rangeElem, bool) {
	for i, r := range ranges {
		if r.Element == name {
			return rangeElem(i), true
		}
	}
	return 0, false
}

// rangeElemOfType is the range element of type t (i32 → i32range's), ok=false when t has no range.
func rangeElemOfType(t dataType) (rangeElem, bool) {
	switch {
	case t.Host != nil:
		if t.Host.entry == nil {
			return 0, false
		}
		return rangeElemNamed(t.Host.entry.name)
	case t.Comp != nil || t.Array != nil || t.Range != nil || t.Record != nil || t.Enum != nil:
		return 0, false
	}
	return rangeElemNamed(t.Scalar.CanonicalName())
}

// rangeElemOfCol is the range element of column type ct, ok=false when ct has no range.
func rangeElemOfCol(ct colType) (rangeElem, bool) {
	switch {
	case ct.Composite || ct.Elem != nil || ct.RangeElem != nil || ct.Enum != nil:
		return 0, false
	case ct.Host != nil:
		return rangeElemNamed(ct.Host.name)
	}
	return rangeElemNamed(ct.Scalar.CanonicalName())
}

// rangeElemOfResolved is the range element of resolved type t, ok=false when t has no range.
func rangeElemOfResolved(t *resolvedType) (rangeElem, bool) {
	switch t.kind {
	case rtHost:
		return rangeElemNamed(t.host.name)
	case rtInt:
		return rangeElemNamed(t.intTy.CanonicalName())
	case rtDecimal:
		return rangeElemNamed(scalarDecimal.CanonicalName())
	case rtTimestamp:
		return rangeElemNamed(scalarTimestamp.CanonicalName())
	case rtTimestamptz:
		return rangeElemNamed(scalarTimestamptz.CanonicalName())
	case rtDate:
		return rangeElemNamed(scalarDate.CanonicalName())
	}
	return 0, false
}

// --- text input ------------------------------------------------------------

// parsedRange is a range literal parsed lexically (before element coercion): the bracket
// inclusivity, the two bound texts (nil = an empty/omitted bound = infinite), and the empty flag.
type parsedRange struct {
	empty    bool
	lower    *string
	upper    *string
	lowerInc bool
	upperInc bool
}

// malformedRange is 22P02 `malformed range literal: "{input}"` with PostgreSQL's range_in Detail
// (spec/design/error-fields.md §9.9.1).
func malformedRange(input, detail string) error {
	return newError(InvalidTextRepresentation, "malformed range literal: \""+input+"\"").withDetail(detail)
}

// parseRangeText parses a range text literal into its lexical parts — PostgreSQL's range_parse step
// for step (spec/design/ranges.md §5, error-fields.md §9.9.1): optional surrounding whitespace;
// `empty` (case-insensitive); or [/( lower , upper )/]. Each bound's text is kept untrimmed for the
// element input; an absent bound is infinite. A malformed literal is 22P02 with the Detail naming
// where the scan stopped.
func parseRangeText(input string) (parsedRange, error) {
	s := input
	pos := 0
	for pos < len(s) && asciiSpace(s[pos]) {
		pos++
	}
	if len(s)-pos >= 5 && strings.EqualFold(s[pos:pos+5], "empty") {
		pos += 5
		for pos < len(s) && asciiSpace(s[pos]) {
			pos++
		}
		if pos != len(s) {
			return parsedRange{}, malformedRange(input, `Junk after "empty" key word.`)
		}
		return parsedRange{empty: true}, nil
	}
	var lowerInc bool
	switch {
	case pos < len(s) && s[pos] == '[':
		lowerInc = true
	case pos < len(s) && s[pos] == '(':
		lowerInc = false
	default:
		return parsedRange{}, malformedRange(input, "Missing left parenthesis or bracket.")
	}
	pos++
	lower, pos, err := scanRangeBound(input, pos)
	if err != nil {
		return parsedRange{}, err
	}
	if pos >= len(s) || s[pos] != ',' {
		return parsedRange{}, malformedRange(input, "Missing comma after lower bound.")
	}
	pos++ // the comma
	upper, pos, err := scanRangeBound(input, pos)
	if err != nil {
		return parsedRange{}, err
	}
	var upperInc bool
	switch s[pos] { // the bound scan stops only at , ) ]
	case ']':
		upperInc = true
	case ')':
		upperInc = false
	default:
		return parsedRange{}, malformedRange(input, "Too many commas.")
	}
	pos++
	for pos < len(s) && asciiSpace(s[pos]) {
		pos++
	}
	if pos != len(s) {
		return parsedRange{}, malformedRange(input, "Junk after right parenthesis or bracket.")
	}
	return parsedRange{empty: false, lower: lower, upper: upper, lowerInc: lowerInc, upperInc: upperInc}, nil
}

// scanRangeBound scans one bound starting at byte offset start (PostgreSQL's range_parse_bound),
// returning the bound text (nil for an absent, infinite bound) and the offset of the , ) or ] that
// ended it. Outside quotes a \ copies the next character; a " opens or closes quoting, and inside
// quotes "" is one literal ". The end of input is `Unexpected end of input.`
func scanRangeBound(s string, start int) (*string, int, error) {
	if start < len(s) && (s[start] == ',' || s[start] == ')' || s[start] == ']') {
		return nil, start, nil
	}
	var out strings.Builder
	inQuote := false
	i := start
	for {
		if i >= len(s) {
			return nil, 0, malformedRange(s, "Unexpected end of input.")
		}
		ch := s[i]
		if !inQuote && (ch == ',' || ch == ')' || ch == ']') {
			break
		}
		i++
		switch {
		case ch == '\\':
			if i >= len(s) {
				return nil, 0, malformedRange(s, "Unexpected end of input.")
			}
			out.WriteByte(s[i])
			i++
		case ch == '"':
			if !inQuote {
				inQuote = true
			} else if i < len(s) && s[i] == '"' {
				out.WriteByte('"')
				i++
			} else {
				inQuote = false
			}
		default:
			out.WriteByte(ch)
		}
	}
	v := out.String()
	return &v, i, nil
}

// --- canonicalization ------------------------------------------------------

// rangeElemCmp compares two element bound values of the same range element type (-1/0/1). The six
// element types all store their orderable value in Int (integers/date/timestamps) or Dec (decimal).
func rangeElemCmp(a, b Value) int {
	if a.kind == ValDecimal {
		return a.decimal().Cmp(*b.decimal())
	}
	switch {
	case a.num < b.num:
		return -1
	case a.num > b.num:
		return 1
	default:
		return 0
	}
}

// elemMaxFinite returns the inclusive maximum finite value a discrete bound v's underlying integer
// may hold (canonicalization steps up by one; exceeding traps 22003): its element class's integer
// maximum, read from the element's carrier width. For a date, i32::MAX is the +infinity sentinel,
// so the finite max is one below it.
func elemMaxFinite(v Value, elem rangeElem) int64 {
	if v.kind == ValDate {
		return math.MaxInt32 - 1
	}
	switch elem.col().Scalar.WidthBytes() {
	case 2:
		return math.MaxInt16
	case 4:
		return math.MaxInt32
	default:
		return math.MaxInt64
	}
}

// isInfiniteDateBound reports whether a discrete bound value is the date ±infinity sentinel
// (dateNegInfinity / datePosInfinity). PG's daterange_canonical skips such a bound: it keeps the
// inclusivity it was given rather than stepping the sentinel (ranges.md §4).
func isInfiniteDateBound(v Value) bool {
	return v.kind == ValDate && (v.num == int64(dateNegInfinity) || v.num == int64(datePosInfinity))
}

// incrementDiscrete steps a discrete bound value up by one unit (the canonicalization +1): an
// integer +1 or a date +1 day. A step past the element domain traps 22003.
func incrementDiscrete(v Value, elem rangeElem) (Value, error) {
	max := elemMaxFinite(v, elem)
	if v.num >= max {
		return Value{}, newError(NumericValueOutOfRange,
			"value out of range for type "+elem.name()).withDataType(elem.name())
	}
	out := v
	out.num = v.num + 1
	return out, nil
}

// finalizeRange builds a CANONICAL RangeVal from coerced bound values (spec/design/ranges.md §4):
// the order check (lower > upper → 22000), discrete canonicalization to `[)` (trapping 22003 on a
// step past the domain), and empty normalization (lower == upper not-both-inclusive → empty). A nil
// bound is infinite.
func finalizeRange(desc rangeDesc, lower, upper *Value, lowerInc, upperInc bool) (*RangeVal, error) {
	elem := rangeElemOf(desc)
	// Order check: two finite bounds must be lower ≤ upper.
	if lower != nil && upper != nil && rangeElemCmp(*lower, *upper) > 0 {
		return nil, newError(DataException,
			"range lower bound must be less than or equal to range upper bound")
	}
	if desc.Discrete {
		// Canonical `[)`: an exclusive finite lower steps up to inclusive; an inclusive finite upper
		// steps up to exclusive. Infinite bounds stay exclusive.
		switch {
		case lower != nil && !lowerInc && !isInfiniteDateBound(*lower):
			nv, err := incrementDiscrete(*lower, elem)
			if err != nil {
				return nil, err
			}
			lower = &nv
			lowerInc = true
		case lower == nil:
			lowerInc = false
		}
		switch {
		case upper != nil && upperInc && !isInfiniteDateBound(*upper):
			nv, err := incrementDiscrete(*upper, elem)
			if err != nil {
				return nil, err
			}
			upper = &nv
			upperInc = false
		case upper == nil:
			upperInc = false
		}
	} else {
		if lower == nil {
			lowerInc = false
		}
		if upper == nil {
			upperInc = false
		}
	}
	// Empty normalization: equal finite bounds that are not both inclusive contain no points. For
	// discrete ranges the canonical `[)` form already makes a one-point range `[x,x)` land here.
	if lower != nil && upper != nil && rangeElemCmp(*lower, *upper) == 0 && !(lowerInc && upperInc) {
		return emptyRangeVal(), nil
	}
	return &RangeVal{Empty: false, Lower: lower, Upper: upper, LowerInc: lowerInc, UpperInc: upperInc}, nil
}

// parseBoundFlags parses a 2-character range-constructor bounds-flags string (`'[]'`/`'[)'`/`'(]'`/
// `'()'`) into (lowerInc, upperInc) — the 3-arg constructor's third argument
// (spec/design/range-functions.md §2). The lower character is `[` (inclusive) or `(` (exclusive);
// the upper is `]` (inclusive) or `)` (exclusive). Any other string traps 42601 (PG "invalid range
// bound flags"). The caller handles a NULL flags argument separately (22000, before this is reached).
func parseBoundFlags(s string) (lowerInc, upperInc bool, err error) {
	switch s {
	case "[]":
		return true, true, nil
	case "[)":
		return true, false, nil
	case "(]":
		return false, true, nil
	case "()":
		return false, false, nil
	default:
		return false, false, newError(SyntaxError, "invalid range bound flags")
	}
}

// --- comparison ------------------------------------------------------------

// rangeTotalCmp is the PG range_cmp total order over two CANONICAL range values
// (spec/design/ranges.md §6): `empty` sorts below every non-empty range, then by lower bound, then
// by upper bound. Each bound comparison (cmpBound) accounts for infinity and inclusivity. A total
// order (always a definite result, never 3-valued — unlike composite), and consistent with the
// structural RangeVal equality (two canonical ranges are equal iff rangeTotalCmp is 0). Shared by
// value.Lt3/Gt3 and executor.valueCmp so `<` and `ORDER BY` never disagree.
func rangeTotalCmp(a, b *RangeVal) int {
	switch {
	case a.Empty && b.Empty:
		return 0
	case a.Empty && !b.Empty:
		return -1
	case !a.Empty && b.Empty:
		return 1
	}
	if c := cmpBound(a.Lower, a.LowerInc, b.Lower, b.LowerInc, true); c != 0 {
		return c
	}
	return cmpBound(a.Upper, a.UpperInc, b.Upper, b.UpperInc, false)
}

// cmpBound compares two range bounds on the SAME side (lower-vs-lower or upper-vs-upper), PG
// range_cmp_bounds. The same-side specialization of cmpBounds (both bounds carry the same isLower),
// used by the total order; a nil value is the unbounded/infinite bound.
func cmpBound(v1 *Value, inc1 bool, v2 *Value, inc2 bool, isLower bool) int {
	return cmpBounds(v1, inc1, isLower, v2, inc2, isLower)
}

// cmpBounds is the general PG range_cmp_bounds: compare two range bounds that may be on DIFFERENT
// sides — each carries its own value (nil = infinite), inclusivity, and isLower flag (the boolean
// operators RF3 compare a lower against an upper). An infinite LOWER is below everything; an infinite
// UPPER is above everything. For equal finite values only a differing inclusivity breaks the tie: the
// exclusive bound sits just inside on its own side, so an exclusive LOWER sorts after (it starts
// later) and an exclusive UPPER sorts before (it ends earlier). cmpBound (same-side) is the
// lower1 == lower2 case.
func cmpBounds(v1 *Value, inc1 bool, lower1 bool, v2 *Value, inc2 bool, lower2 bool) int {
	switch {
	case v1 == nil && v2 == nil:
		switch {
		case lower1 == lower2:
			return 0
		case lower1:
			return -1
		default:
			return 1
		}
	case v1 == nil && v2 != nil:
		if lower1 {
			return -1
		}
		return 1
	case v1 != nil && v2 == nil:
		if lower2 {
			return 1
		}
		return -1
	}
	if c := rangeElemCmp(*v1, *v2); c != 0 {
		return c
	}
	// Equal values: the tie-break is PG range_cmp_bounds exactly. An exclusive bound sits just inside
	// its own side (an exclusive lower starts later, an exclusive upper ends earlier), so two bounds
	// of the same inclusivity on the SAME side are equal, while on DIFFERENT sides the lower bound
	// sorts after the upper when both are exclusive (`(5` is "> 5", `5)` is "< 5") and before it when
	// both are inclusive (`[5` and `5]` meet at 5). range-functions.md §3.
	switch {
	case !inc1 && !inc2:
		if lower1 == lower2 {
			return 0
		}
		if lower1 {
			return 1
		}
		return -1
	case !inc1:
		if lower1 {
			return 1
		}
		return -1
	case !inc2:
		if lower2 {
			return -1
		}
		return 1
	default:
		if lower1 == lower2 {
			return 0
		}
		if lower1 {
			return -1
		}
		return 1
	}
}

// --- key encoding (spec/design/encoding.md §2.11) --------------------------

// encodeRangeKey is the order-preserving storage-key bytes for a range value
// (spec/design/encoding.md §2.11) — the engine's first container key. It frames the range's shape
// and embeds each finite bound's element key, so that bytes.Compare over the bytes reproduces
// rangeTotalCmp: a leading empty/non-empty discriminator (0x00 empty sorts first, 0x01 non-empty),
// then the lower bound, then the upper bound. Each bound is either a single infinity marker (0x00 =
// −∞ on the lower side, 0x02 = +∞ on the upper — ordered −∞ < finite < +∞) or 0x01 ‖ the element's
// own order-preserving key ‖ an inclusivity byte. elem names the element (the integer codec needs its
// carrier's width). Keys never round-trip (the row body holds the full value), so this need only sort.
func encodeRangeKey(elem rangeElem, rv *RangeVal) []byte {
	if rv.Empty {
		return []byte{0x00} // the empty range sorts below every non-empty one; this is its whole key
	}
	out := []byte{0x01}
	out = pushRangeBound(out, elem, rv.Lower, rv.LowerInc, true)
	out = pushRangeBound(out, elem, rv.Upper, rv.UpperInc, false)
	return out
}

// pushRangeBound appends one bound of a non-empty range. An infinite bound is a single marker
// (−∞ = 0x00 lower, +∞ = 0x02 upper); a finite bound is 0x01 ‖ the element key ‖ a one-byte
// inclusivity tie-break (PG range_cmp_bounds): on the LOWER side an inclusive bound sorts before an
// exclusive one, on the UPPER side an exclusive bound sorts before an inclusive one — i.e. the byte
// is 0x00 when inc == isLower, else 0x01.
func pushRangeBound(out []byte, elem rangeElem, v *Value, inc bool, isLower bool) []byte {
	if v == nil {
		if isLower {
			return append(out, 0x00)
		}
		return append(out, 0x02)
	}
	out = append(out, 0x01)
	out = append(out, encodeRangeElem(elem, *v)...)
	if inc == isLower {
		return append(out, 0x00)
	}
	return append(out, 0x01)
}

// encodeRangeElem encodes one range bound value's element key. A range element is one of the six
// subtypes (i32/i64/decimal/date/timestamp/timestamptz); the decimal stores its value in Dec
// (decimal-order-preserving, §2.5), the rest in Int via the int-be-signflip / day / instant codec at
// the element carrier's width.
func encodeRangeElem(elem rangeElem, v Value) []byte {
	if v.kind == ValDecimal {
		return v.decimal().encodeKey()
	}
	return encodeInt(elem.col().Scalar, v.num)
}

// --- boolean operators (RF3, spec/design/range-functions.md §3) -------------
// The eight PG range boolean operators, each a definite boolean over CANONICAL range values (never
// 3-valued — like the total order, unlike composite; a NULL operand is short-circuited by the
// evaluator before these are called). Containment/overlap/positional/adjacent, built on the general
// bound comparison cmpBounds. Empty-range edges follow PG: the empty range contains nothing and is
// contained by everything; it overlaps nothing and is neither before/after/adjacent to anything.

// rangeContainsElem reports whether range r contains element value e (PG range_contains_elem). e is
// already the range's element type (the resolver coerced it). The empty range contains nothing.
func rangeContainsElem(r *RangeVal, e Value) bool {
	if r.Empty {
		return false
	}
	if r.Lower != nil {
		switch rangeElemCmp(e, *r.Lower) {
		case -1:
			return false
		case 0:
			if !r.LowerInc {
				return false
			}
		}
	}
	if r.Upper != nil {
		switch rangeElemCmp(e, *r.Upper) {
		case 1:
			return false
		case 0:
			if !r.UpperInc {
				return false
			}
		}
	}
	return true
}

// rangeContains reports whether range a contains range b (PG range_contains): the empty range is
// contained by everything, and a non-empty b is contained only when a's lower bound is ≤ b's and a's
// upper bound is ≥ b's (each in the cmpBounds sense).
func rangeContains(a, b *RangeVal) bool {
	if b.Empty {
		return true
	}
	if a.Empty {
		return false
	}
	return cmpBounds(a.Lower, a.LowerInc, true, b.Lower, b.LowerInc, true) <= 0 &&
		cmpBounds(a.Upper, a.UpperInc, false, b.Upper, b.UpperInc, false) >= 0
}

// rangeOverlaps reports whether ranges a and b overlap, sharing at least one point (PG
// range_overlaps). The empty range overlaps nothing. They overlap iff one range's lower bound lies
// within the other.
func rangeOverlaps(a, b *RangeVal) bool {
	if a.Empty || b.Empty {
		return false
	}
	return lowerWithin(a, b) || lowerWithin(b, a)
}

// lowerWithin reports whether the lower bound of x lies within y (x.lower ≥ y.lower and x.lower ≤
// y.upper, in the cmpBounds sense) — the half-test of rangeOverlaps.
func lowerWithin(x, y *RangeVal) bool {
	return cmpBounds(x.Lower, x.LowerInc, true, y.Lower, y.LowerInc, true) >= 0 &&
		cmpBounds(x.Lower, x.LowerInc, true, y.Upper, y.UpperInc, false) <= 0
}

// rangeBefore reports whether a is strictly left of b, every point of a below every point of b (PG
// range_before): a's upper bound is below b's lower bound. The empty range is never strictly
// left/right of anything.
func rangeBefore(a, b *RangeVal) bool {
	if a.Empty || b.Empty {
		return false
	}
	return cmpBounds(a.Upper, a.UpperInc, false, b.Lower, b.LowerInc, true) < 0
}

// rangeAfter reports whether a is strictly right of b (PG range_after), i.e. b << a.
func rangeAfter(a, b *RangeVal) bool {
	return rangeBefore(b, a)
}

// rangeOverleft reports whether a does not extend to the right of b (a.upper ≤ b.upper; PG
// range_overleft).
func rangeOverleft(a, b *RangeVal) bool {
	if a.Empty || b.Empty {
		return false
	}
	return cmpBounds(a.Upper, a.UpperInc, false, b.Upper, b.UpperInc, false) <= 0
}

// rangeOverright reports whether a does not extend to the left of b (a.lower ≥ b.lower; PG
// range_overright).
func rangeOverright(a, b *RangeVal) bool {
	if a.Empty || b.Empty {
		return false
	}
	return cmpBounds(a.Lower, a.LowerInc, true, b.Lower, b.LowerInc, true) >= 0
}

// rangeAdjacent reports whether a and b are adjacent: they touch at exactly one boundary value with
// complementary inclusivity (no gap, no overlap; PG range_adjacent). Over the CANONICAL representation
// this is just "a's upper bound value equals b's lower bound value, exactly one inclusive, or vice
// versa" — the discrete [) canonicalization already folded the integer/date step into the bounds.
func rangeAdjacent(a, b *RangeVal) bool {
	if a.Empty || b.Empty {
		return false
	}
	return boundsTouch(a.Upper, a.UpperInc, b.Lower, b.LowerInc) ||
		boundsTouch(b.Upper, b.UpperInc, a.Lower, a.LowerInc)
}

// boundsTouch reports whether a finite upper bound and a finite lower bound meet at one point with
// complementary inclusivity (exactly one includes the shared value) — the adjacency condition. An
// infinite bound never touches.
func boundsTouch(upper *Value, upperInc bool, lower *Value, lowerInc bool) bool {
	if upper == nil || lower == nil {
		return false
	}
	return rangeElemCmp(*upper, *lower) == 0 && upperInc != lowerInc
}

// --- set operators (RF4, spec/design/range-functions.md §4) -----------------
// The three set operators `+`/`*`/`-` and `range_merge`, over CANONICAL range values (PG
// range_union/range_intersect/range_minus, rangetypes.c). They reuse the same cmpBound/cmpBounds
// bound comparison as the boolean operators above; the result bounds are taken from the operands'
// (already-canonical) bounds, so no re-canonicalization is needed — only makeRange's
// empty-normalization applies (PG's make_range minus the canonicalize step the operands satisfy).
// `+` and `-` raise 22000 when the result would not be a single contiguous range; `*` and
// range_merge never error.

// makeRange assembles a range from selected bounds (PG make_range, minus the discrete canonicalize
// step the operands already satisfy): force an infinite bound's inclusivity off, then collapse to
// `empty` when the bounds cross (lower > upper) or meet at one value without both being inclusive. A
// nil bound is infinite.
func makeRange(lower, upper *Value, lowerInc, upperInc bool) *RangeVal {
	if lower == nil {
		lowerInc = false
	}
	if upper == nil {
		upperInc = false
	}
	if lower != nil && upper != nil {
		switch c := rangeElemCmp(*lower, *upper); {
		case c > 0:
			return emptyRangeVal()
		case c == 0 && !(lowerInc && upperInc):
			return emptyRangeVal()
		}
	}
	return &RangeVal{Empty: false, Lower: lower, Upper: upper, LowerInc: lowerInc, UpperInc: upperInc}
}

// rangeUnion is `a + b` (union) and range_merge(a, b) — the smallest single range covering both (PG
// range_union_internal). With strict (the `+` operator) the two ranges must overlap or be adjacent,
// else the union would span a gap and is 22000; range_merge (strict == false) spans the gap silently.
// An empty operand yields the other unchanged.
func rangeUnion(a, b *RangeVal, strict bool) (*RangeVal, error) {
	if a.Empty {
		return b, nil
	}
	if b.Empty {
		return a, nil
	}
	if strict && !rangeOverlaps(a, b) && !rangeAdjacent(a, b) {
		return nil, newError(DataException, "result of range union would not be contiguous")
	}
	// result lower = the lesser lower bound; result upper = the greater upper bound.
	var lower *Value
	var lowerInc bool
	if cmpBound(a.Lower, a.LowerInc, b.Lower, b.LowerInc, true) < 0 {
		lower, lowerInc = a.Lower, a.LowerInc
	} else {
		lower, lowerInc = b.Lower, b.LowerInc
	}
	var upper *Value
	var upperInc bool
	if cmpBound(a.Upper, a.UpperInc, b.Upper, b.UpperInc, false) > 0 {
		upper, upperInc = a.Upper, a.UpperInc
	} else {
		upper, upperInc = b.Upper, b.UpperInc
	}
	return &RangeVal{Empty: false, Lower: lower, Upper: upper, LowerInc: lowerInc, UpperInc: upperInc}, nil
}

// rangeIntersect is `a * b` (intersection) — the overlap of two ranges (PG range_intersect_internal),
// or `empty` when they do not overlap (disjoint, merely adjacent, or either operand empty). Never
// errors.
func rangeIntersect(a, b *RangeVal) *RangeVal {
	if a.Empty || b.Empty || !rangeOverlaps(a, b) {
		return emptyRangeVal()
	}
	// result lower = the greater lower bound; result upper = the lesser upper bound.
	var lower *Value
	var lowerInc bool
	if cmpBound(a.Lower, a.LowerInc, b.Lower, b.LowerInc, true) >= 0 {
		lower, lowerInc = a.Lower, a.LowerInc
	} else {
		lower, lowerInc = b.Lower, b.LowerInc
	}
	var upper *Value
	var upperInc bool
	if cmpBound(a.Upper, a.UpperInc, b.Upper, b.UpperInc, false) <= 0 {
		upper, upperInc = a.Upper, a.UpperInc
	} else {
		upper, upperInc = b.Upper, b.UpperInc
	}
	return makeRange(lower, upper, lowerInc, upperInc)
}

// rangeMinus is `a - b` (difference) — the part of `a` not covered by `b` (PG range_minus_internal).
// 22000 when `b` lies strictly inside `a` and would split it into two pieces (a non-contiguous
// result). An empty operand, or a `b` disjoint from `a`, yields `a` unchanged.
func rangeMinus(a, b *RangeVal) (*RangeVal, error) {
	if a.Empty || b.Empty {
		return a, nil
	}
	cmpL1L2 := cmpBounds(a.Lower, a.LowerInc, true, b.Lower, b.LowerInc, true)
	cmpL1U2 := cmpBounds(a.Lower, a.LowerInc, true, b.Upper, b.UpperInc, false)
	cmpU1L2 := cmpBounds(a.Upper, a.UpperInc, false, b.Lower, b.LowerInc, true)
	cmpU1U2 := cmpBounds(a.Upper, a.UpperInc, false, b.Upper, b.UpperInc, false)

	// `b` strictly inside `a` (a.lower < b.lower and a.upper > b.upper): removing it leaves two
	// disjoint pieces — a non-contiguous result.
	if cmpL1L2 < 0 && cmpU1U2 > 0 {
		return nil, newError(DataException, "result of range difference would not be contiguous")
	}
	// `a` and `b` do not overlap: `a` is unchanged.
	if cmpL1U2 > 0 || cmpU1L2 < 0 {
		return a, nil
	}
	// `a` is wholly within `b`: nothing remains.
	if cmpL1L2 >= 0 && cmpU1U2 <= 0 {
		return emptyRangeVal(), nil
	}
	// `b` covers the right part of `a`: keep `[a.lower, b.lower)` — `b`'s lower bound becomes the
	// result's upper bound, so its inclusivity flips.
	if cmpL1L2 <= 0 && cmpU1L2 >= 0 && cmpU1U2 <= 0 {
		return makeRange(a.Lower, b.Lower, a.LowerInc, !b.LowerInc), nil
	}
	// `b` covers the left part of `a`: keep `[b.upper, a.upper)` — `b`'s upper bound becomes the
	// result's lower bound, so its inclusivity flips.
	if cmpL1L2 >= 0 && cmpU1U2 >= 0 && cmpL1U2 <= 0 {
		return makeRange(b.Upper, a.Upper, !b.UpperInc, a.UpperInc), nil
	}
	panic("unexpected case in rangeMinus")
}

// --- text output -----------------------------------------------------------

// rangeOut renders a range value as PG range_out (spec/design/ranges.md §5): `empty`, or
// [(lower,upper)] with the bound omitted for infinite and double-quoted where the element's text
// has a special character (so a tsrange bound's space is quoted, a daterange bound is bare).
func rangeOut(r *RangeVal) string {
	s, err := rangeOutZoned(r, nil)
	if err != nil {
		panic("BUG: the canonical render cannot fail")
	}
	return s
}

// rangeOutZoned is rangeOut with a tstzrange bound rendered in zone when one is given (the session
// render, timezones.md §9.5).
func rangeOutZoned(r *RangeVal, zone *zoneRef) (string, error) {
	if r.Empty {
		return "empty", nil
	}
	var b strings.Builder
	if r.LowerInc {
		b.WriteByte('[')
	} else {
		b.WriteByte('(')
	}
	if r.Lower != nil {
		s, err := r.Lower.renderZoned(zone)
		if err != nil {
			return "", err
		}
		b.WriteString(quoteRangeBound(s))
	}
	b.WriteByte(',')
	if r.Upper != nil {
		s, err := r.Upper.renderZoned(zone)
		if err != nil {
			return "", err
		}
		b.WriteString(quoteRangeBound(s))
	}
	if r.UpperInc {
		b.WriteByte(']')
	} else {
		b.WriteByte(')')
	}
	return b.String(), nil
}

// quoteRangeBound double-quotes a bound's rendered text if it needs it (PG range_out quoting):
// empty, or containing whitespace or any of , [ ] ( ) " \. Inside, " → "" and \ → \\.
func quoteRangeBound(text string) string {
	needs := text == "" || strings.ContainsAny(text, " \t\n\r\f\v,[]()\"\\")
	if !needs {
		return text
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range text {
		if c == '"' || c == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	b.WriteByte('"')
	return b.String()
}
