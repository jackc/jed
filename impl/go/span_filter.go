package jed

// Encoded-span predicates for the columnar lanes (spec/design/packed-leaf.md §11 Track A4).
//
// A columnar lane (aggColumnar / projectColumnar) evaluates its WHERE per stored record while it walks
// the tree. compileSpanPred turns the predicate into a tree that mirrors rExpr.evalFilter exactly —
// each AND node keeps its Guard + `and` charge on entry and its left-then-right short-circuit — whose
// leaves are either a span atom, evaluated on the leaf page's stored bytes without building a value,
// or a generic predicate evaluated by the ordinary evaluator over a reusable scratch row. An atom
// charges exactly what the evaluator charges for its subtree, and whenever its column's bytes are not
// available in place (a Decoded leaf, an out-of-line or compressed value, a body that is not exactly
// well-formed) it evaluates through the ordinary evaluator instead — so results, charges, and errors
// are the evaluator's by construction. Mirrors impl/rust/src/executor/span_filter.rs.

import (
	"bytes"
	"encoding/binary"
	"math"
	"unicode/utf8"
)

// scratchRow is the row a lane feeds the ordinary evaluator: column c holds record i's resolved value
// once ensure filled it for the current record; a predicate is evaluated only after every column it
// reads was filled. A stamp per column makes a fill happen at most once per record however many
// predicates read the column.
type scratchRow struct {
	vals       storedRow
	stamp      []uint64
	generation uint64
}

func newScratchRow(width int) *scratchRow {
	return &scratchRow{vals: make(storedRow, width), stamp: make([]uint64, width), generation: 1}
}

// nextRecord starts a new record: every column's fill becomes stale.
func (s *scratchRow) nextRecord() { s.generation++ }

// ensure resolves column c of record i into the scratch row, once per record — the inline decode,
// chain read, or decompression the row path's resolveColumns performs.
func (s *scratchRow) ensure(n *pnode, i, c int) error {
	if s.stamp[c] == s.generation {
		return nil
	}
	v, err := n.colAtResolved(i, c)
	if err != nil {
		return err
	}
	s.vals[c] = v
	s.stamp[c] = s.generation
	return nil
}

// shared keeps the first read available to subsequent consumers, even
// when the predicate did not need this column.
func (s *scratchRow) shared(n *pnode, i, c int) (Value, error) {
	if err := s.ensure(n, i, c); err != nil {
		return Value{}, err
	}
	return s.vals[c], nil
}

// read returns record i's resolved column c: the value a predicate already resolved for this record,
// else read straight from the leaf (not stored). Callers use it only for a variable-width column read
// beside a predicate — where reusing the predicate's decode pays — and readLeafColumn otherwise.
func (s *scratchRow) read(n *pnode, i, c int) (Value, error) {
	if s.stamp[c] == s.generation {
		return s.vals[c], nil
	}
	return readLeafColumn(n, i, c)
}

// readLeafColumn returns record i's column c read straight from the leaf, a deferred value resolved.
func readLeafColumn(n *pnode, i, c int) (Value, error) {
	return n.colAtResolved(i, c)
}

// laneReuse reports, per column, whether a lane should reuse the value its filter resolved (a
// variable-width column beside a filter) rather than read the leaf again (a fixed-width slot decodes
// cheaper than the reuse costs). A fixed-width decimal slot (format.md v51) is reused like a
// variable-width value: decoding it builds a decimal, which costs more than the reuse.
func laneReuse(colTypes []colType, filtered bool) []bool {
	reuse := make([]bool, len(colTypes))
	for c, ty := range colTypes {
		_, fixed := fixedValueWidth(ty)
		reuse[c] = filtered && (!fixed || ty.DecSlot != 0)
	}
	return reuse
}

// laneFilter is a lane's compiled WHERE: the span evaluator when the predicate has at least one span
// atom, else the original lane filter — the predicate's own columns resolved into the scratch row,
// then rExpr.evalFilter — which is cheaper for a predicate the span compiler cannot help with. cols is
// the predicate's own collectTouched set: a touched column only something else reads (an aggregate
// operand, a projected column) is left to that reader, which reads it for survivors alone. The fill
// resolves every value it reads, as the row path's resolveColumns does for the touched set (an
// unmetered fetch, so cost is unchanged) — so a correlated subquery, which takes the scratch row as
// its outer row and whose key/index bound encodes an outer value directly, never sees a deferred one
// (its outer reads are in cols: collectTouched follows correlated references).
type laneFilter struct {
	span  *spanPred
	plain *rExpr
	cols  []int
}

func compileLaneFilter(filter *rExpr, colTypes []colType, mask []bool, env *evalEnv) *laneFilter {
	if p := compileSpanPred(filter, colTypes, mask, env); p.hasAtom() {
		return &laneFilter{span: p}
	}
	f := &laneFilter{plain: filter}
	reads := make([]bool, len(mask))
	collectTouched(filter, 0, reads)
	for c := range mask {
		if mask[c] && reads[c] {
			f.cols = append(f.cols, c)
		}
	}
	return f
}

// keep reports whether record i of n passes, starting a new scratch record.
func (f *laneFilter) keep(n *pnode, i int, scratch *scratchRow, env *evalEnv, m *costMeter) (bool, error) {
	scratch.nextRecord()
	if f.span != nil {
		return f.span.evalFilter(n, i, scratch, env, m)
	}
	for _, c := range f.cols {
		if err := scratch.ensure(n, i, c); err != nil {
			return false, err
		}
	}
	return f.plain.evalFilter(scratch.vals, env, m)
}

type spanPredKind uint8

const (
	spanPredAnd spanPredKind = iota
	spanPredAtom
	spanPredGeneric
)

// spanPred is a compiled lane predicate (the file comment).
type spanPred struct {
	kind     spanPredKind
	lhs, rhs *spanPred // spanPredAnd
	atom     *spanAtom // spanPredAtom
	expr     *rExpr    // spanPredGeneric
	// cols are the touched columns a generic predicate reads (its collectTouched set — the same
	// analysis that built the lane's mask).
	cols []int
}

type spanAtomKind uint8

const (
	// atomNullTest: col IS [NOT] NULL over a non-composite column.
	atomNullTest spanAtomKind = iota
	// Byte equality, C text ordering, or a literal LIKE prefix.
	atomBytesEq
	atomBytesOrder
	atomLikePrefix
	// atomArrayOp: array containment / overlap against a constant array.
	atomArrayOp
)

type arrayOpKind uint8

const (
	arrayColContainsK arrayOpKind = iota // col @> k (or k <@ col)
	arrayKContainsCol                    // col <@ k (or k @> col)
	arrayOverlaps                        // col && k
)

// elemCodec delimits an array element body — the element types whose value equality is byte
// equality of their stored bodies (strict element equality over text/bytea is byte order; integers
// are a fixed-width bijective codec). width == 0 is a u16-length-prefixed body.
type elemCodec struct {
	width int  // > 0: a fixed-width int-be-signflip body (an integer layout class)
	text  bool // a text element (validated UTF-8)
}

// spanAtom is a predicate leaf evaluated on its column's stored bytes. expr is the original leaf,
// evaluated by the ordinary evaluator when the bytes are not available in place.
type spanAtom struct {
	expr    *rExpr
	col     int
	kind    spanAtomKind
	negated bool     // atomNullTest, atomBytesEq, atomLikePrefix
	cmp     binaryOp // atomBytesOrder, normalized to column on the left
	// k is the constant payload or literal prefix. kWidth is the varlen_compare width
	// (code points or bytes), zero for LIKE. For atomArrayOp, kElems holds
	// the constant's non-NULL element bodies (encoded exactly as
	// stored), kHasNull whether it has a NULL element. base is the operator charge plus the constant
	// operand's replayed charge.
	text     bool
	k        []byte
	kWidth   int
	kCount   int64
	op       arrayOpKind
	elem     elemCodec
	kElems   [][]byte
	kHasNull bool
	words    []uint64 // non-NULL packed query elements before subtracting the page base
	base     int64
	spans    [][2]int
}

// compileSpanPred compiles filter for a lane over a single base relation whose column types are
// colTypes and whose touched set is mask. Never fails: a leaf the span evaluator does not recognize
// stays a generic predicate.
func compileSpanPred(filter *rExpr, colTypes []colType, mask []bool, env *evalEnv) *spanPred {
	if filter.kind == reAnd {
		return &spanPred{
			kind: spanPredAnd,
			lhs:  compileSpanPred(filter.lhs, colTypes, mask, env),
			rhs:  compileSpanPred(filter.rhs, colTypes, mask, env),
		}
	}
	if a := compileSpanAtom(filter, colTypes, mask, env); a != nil {
		return &spanPred{kind: spanPredAtom, atom: a}
	}
	reads := make([]bool, len(mask))
	collectTouched(filter, 0, reads)
	var cols []int
	for c := range mask {
		if reads[c] && mask[c] {
			cols = append(cols, c)
		}
	}
	return &spanPred{kind: spanPredGeneric, expr: filter, cols: cols}
}

// hasAtom reports whether the predicate has at least one span atom.
func (p *spanPred) hasAtom() bool {
	switch p.kind {
	case spanPredAnd:
		return p.lhs.hasAtom() || p.rhs.hasAtom()
	case spanPredAtom:
		return true
	}
	return false
}

// evalFilter reports whether record i of n passes — rExpr.evalFilter over the record's row, with
// identical charges.
func (p *spanPred) evalFilter(n *pnode, i int, scratch *scratchRow, env *evalEnv, m *costMeter) (bool, error) {
	switch p.kind {
	case spanPredAnd:
		if err := m.Guard(); err != nil {
			return false, err
		}
		m.Charge(operatorCost("and"))
		keep, err := p.lhs.evalFilter(n, i, scratch, env, m)
		if err != nil || !keep {
			return false, err
		}
		return p.rhs.evalFilter(n, i, scratch, env, m)
	case spanPredAtom:
		keep, ok, err := p.atom.evalSpan(n, i, m)
		if err != nil || ok {
			return keep, err
		}
		if err := scratch.ensure(n, i, p.atom.col); err != nil {
			return false, err
		}
		v, err := p.atom.expr.eval(scratch.vals, env, m)
		return v.isTrue(), err
	default:
		for _, c := range p.cols {
			if err := scratch.ensure(n, i, c); err != nil {
				return false, err
			}
		}
		v, err := p.expr.eval(scratch.vals, env, m)
		return v.isTrue(), err
	}
}

// The record evaluator and packed selections use the same validation,
// equality and width rules. Only valid inline payloads reach the comparison.
func (a *spanAtom) inlineBytes(span []byte) ([]byte, bool) {
	payload, ok := inlineStringPayload(span)
	return payload, ok && (!a.text || utf8.Valid(payload))
}

func (a *spanAtom) lengthCost(payload []byte) int64 {
	if a.text {
		return a.textLengthCost(payload)
	}
	return costs.VarlenCompare * int64(max(0, min(len(payload), a.kWidth)-1))
}

func (a *spanAtom) textLengthCost(payload []byte) int64 {
	width := cappedTextWidth(payload, a.kWidth)
	return costs.VarlenCompare * int64(max(0, width-1))
}

func cappedTextWidth(payload []byte, width int) int {
	// A valid UTF-8 span holds at least one character per four bytes.
	// A width of zero or one never incurs an extra charge.
	if width > 1 && width > len(payload)/4 {
		width = min(width, textCodePoints(payload))
	}
	return width
}

func (a *spanAtom) matchesBytes(payload []byte) bool {
	// Keep byte equality small enough to inline in both consumers.
	if a.kind == atomBytesEq {
		return (string(payload) == string(a.k)) != a.negated
	}
	return a.matchesText(payload)
}

func (a *spanAtom) matchesText(payload []byte) bool {
	if a.kind == atomLikePrefix {
		return bytes.HasPrefix(payload, a.k) != a.negated
	}
	order := bytes.Compare(payload, a.k)
	switch a.cmp {
	case opLt:
		return order < 0
	case opLe:
		return order <= 0
	case opGt:
		return order > 0
	case opGe:
		return order >= 0
	}
	panic("BUG: invalid stored byte comparison")
}

// evalSpan evaluates on the stored bytes, charging exactly what the evaluator charges for this leaf;
// ok=false (charging nothing) when the bytes are not available in place, so the caller evaluates the
// leaf through the evaluator.
func (a *spanAtom) evalSpan(n *pnode, i int, m *costMeter) (keep, ok bool, err error) {
	if a.kind == atomNullTest {
		if err := m.Guard(); err != nil {
			return false, false, err
		}
		m.Charge(costs.OperatorEval)
		return n.colIsNull(i, a.col) != a.negated, true, nil
	}
	if a.words != nil {
		if pk, at := n.stored(i); pk != nil {
			if r := pk.dirs.regions[a.col].lazy; r != nil && r.kind == regionArr {
				if err := m.Guard(); err != nil {
					return false, false, err
				}
				count := r.raw[at]
				if count == 255 {
					m.Charge(a.base)
					return false, true, nil
				}
				m.Charge(a.base + arrayTraversal(int64(count), a.kCount))
				if err := m.Guard(); err != nil {
					return false, false, err
				}
				return a.matchesPacked(r, at, count), true, nil
			}
		}
	}
	var slot [16]byte
	span, present, packed := n.colSpan(i, a.col, &slot)
	if !packed {
		return false, false, nil
	}
	if !present {
		// A NULL operand: the operator is NULL (not TRUE) and charges no length work.
		if err := m.Guard(); err != nil {
			return false, false, err
		}
		m.Charge(a.base)
		return false, true, nil
	}
	if a.kind == atomBytesEq || a.kind == atomBytesOrder || a.kind == atomLikePrefix {
		payload, ok := a.inlineBytes(span)
		if !ok {
			return false, false, nil
		}
		if err := m.Guard(); err != nil {
			return false, false, err
		}
		m.Charge(a.base)
		if a.kind != atomLikePrefix {
			m.Charge(a.lengthCost(payload))
		}
		if err := m.Guard(); err != nil {
			return false, false, err
		}
		return a.matchesBytes(payload), true, nil
	}
	body, inline := inlinePlainBody(span)
	if !inline {
		return false, false, nil
	}
	cardinality, colHasNull, ok := arrayElementSpans(body, a.elem, &a.spans)
	if !ok {
		return false, false, nil
	}
	if err := m.Guard(); err != nil {
		return false, false, err
	}
	m.Charge(a.base + arrayTraversal(int64(cardinality), a.kCount))
	if err := m.Guard(); err != nil {
		return false, false, err
	}
	inCol := func(kb []byte) bool {
		for _, s := range a.spans {
			if bytes.Equal(body[s[0]:s[1]], kb) {
				return true
			}
		}
		return false
	}
	inK := func(s [2]int) bool {
		for _, kb := range a.kElems {
			if bytes.Equal(body[s[0]:s[1]], kb) {
				return true
			}
		}
		return false
	}
	switch a.op {
	case arrayColContainsK:
		// Every k element (a NULL one matches nothing) equals some column element.
		if a.kHasNull {
			return false, true, nil
		}
		for _, kb := range a.kElems {
			if !inCol(kb) {
				return false, true, nil
			}
		}
		return true, true, nil
	case arrayKContainsCol:
		// Every column element (a NULL one matches nothing) equals some k element.
		if colHasNull {
			return false, true, nil
		}
		for _, s := range a.spans {
			if !inK(s) {
				return false, true, nil
			}
		}
		return true, true, nil
	default:
		for _, s := range a.spans {
			if inK(s) {
				return true, true, nil
			}
		}
		return false, true, nil
	}
}

// len16Payload returns the payload of a u16-length-prefixed body (text / bytea), only when the body
// is exactly the prefix plus that many bytes.
func len16Payload(body []byte) ([]byte, bool) {
	if len(body) < 2 || len(body)-2 != int(binary.BigEndian.Uint16(body)) {
		return nil, false
	}
	return body[2:], true
}

// A stored element can bypass the decoder only if the body carries all
// validation and equality information needed by the operation.
func arraySpanCodec(t *colType) (elemCodec, bool) {
	if t == nil || t.Composite || t.Elem != nil || t.RangeElem != nil || t.Enum != nil || (t.Host != nil && t.Host.storedValid != nil) {
		return elemCodec{}, false
	}
	es := t.Scalar
	switch {
	case es.isClass(layoutVarbytes) && es.usesClassEquality():
		return elemCodec{text: es.IsText()}, true
	case es.classInteger() && es.usesClassEquality():
		return elemCodec{width: es.classBodyWidth()}, true
	}
	return elemCodec{}, false
}

// arrayElementSpans walks an inline array body (spec/design/array.md §4) and returns its cardinality.
// When spans is supplied, collect non-NULL body offsets and report whether any element is NULL. ok=false
// unless the body is exactly well-formed — the header the decoder accepts, every element in bounds,
// text elements valid UTF-8, and no trailing bytes — so a malformed body falls back to the decoder,
// which reports it.
func arrayElementSpans(body []byte, elem elemCodec, spans *[][2]int) (count int, anyNull, ok bool) {
	if spans != nil {
		*spans = (*spans)[:0]
	}
	if len(body) < 2 {
		return 0, false, false
	}
	ndim, flags := int(body[0]), body[1]
	if flags&^0x01 != 0 {
		return 0, false, false
	}
	pos := 2
	if ndim == 0 {
		return 0, false, pos == len(body)
	}
	if ndim > 6 {
		return 0, false, false
	}
	n := 1
	for d := 0; d < ndim; d++ {
		if pos+8 > len(body) {
			return 0, false, false
		}
		dim := int64(binary.BigEndian.Uint32(body[pos:]))
		upper := int64(int32(binary.BigEndian.Uint32(body[pos+4:]))) + dim - 1
		if upper < math.MinInt32 || upper > math.MaxInt32 || int64(n)*dim > 1<<31 {
			return 0, false, false
		}
		n *= int(dim)
		pos += 8 // length + lower bound
	}
	hasNulls := flags&0x01 != 0
	if !hasNulls && spans == nil && elem.width > 0 {
		return n, false, int64(n)*int64(elem.width) == int64(len(body)-pos)
	}
	var bitmap []byte
	if hasNulls {
		nb := (n + 7) / 8
		if nb > len(body)-pos {
			return 0, false, false
		}
		bitmap = body[pos : pos+nb]
		pos += nb
	}
	for e := 0; e < n; e++ {
		if hasNulls && bitmap[e/8]&(0x80>>(e%8)) != 0 {
			anyNull = true
			continue
		}
		end := pos + elem.width
		if elem.width == 0 {
			if pos+2 > len(body) {
				return 0, false, false
			}
			end = pos + 2 + int(binary.BigEndian.Uint16(body[pos:]))
		}
		if end > len(body) {
			return 0, false, false
		}
		if elem.text && !utf8.Valid(body[pos+2:end]) {
			return 0, false, false
		}
		if spans != nil {
			*spans = append(*spans, [2]int{pos, end})
		}
		pos = end
	}
	return n, anyNull, pos == len(body)
}

// A packed region has no NULL elements. For contained-by and overlap,
// walk its elements just once. For contains, test each required term.
func (a *spanAtom) matchesPacked(r *lazyRegion, at int, count byte) bool {
	if a.op == arrayColContainsK {
		if a.kHasNull {
			return false
		}
		for _, word := range a.words {
			if !r.arrContainsWord(at, count, word) {
				return false
			}
		}
		return true
	}
	if a.op == arrayOverlaps && len(a.words) == 1 {
		return r.arrContainsWord(at, count, a.words[0])
	}
	w, base, bw, data, bit := r.arrElems(at)
	mask := ^uint64(0) >> (64 - 8*w)
	for range count {
		word := (base + getBits(data, bit, bw)) & mask
		found := false
		for _, k := range a.words {
			if word == k {
				found = true
				break
			}
		}
		if found && a.op == arrayOverlaps {
			return true
		}
		if !found && a.op == arrayKContainsCol {
			return false
		}
		bit += bw
	}
	return a.op == arrayKContainsCol
}

// An optional parameter frame allows the planner to check just the
// shape, without specializing a plan to the current bindings.
func simpleIntegerOperand(e *rExpr, params []Value) bool {
	if e.kind == reConstInt || e.kind == reConstNull {
		return true
	}
	if plainParameterCast(e) && e.result.IsInteger() {
		e = e.operand
	}
	return e.kind == reParam && (params == nil || e.index < len(params) &&
		(params[e.index].kind == ValInt || params[e.index].IsNull()))
}

// constantOperand evaluates a row-independent constant operand once: its value and the charge the
// evaluator accrues evaluating it (replayed per row). Only literal shapes qualify — a text / bytea /
// host / numeric / NULL literal, a folded array constant, a bind parameter, or a flat ARRAY[...] of those —
// including an integer binding with a built-in cast and one integer addition or subtraction.
// Failed conversions or arithmetic stay on the row path.
func constantOperand(e *rExpr, env *evalEnv) (Value, int64, bool) {
	literal := func(e *rExpr) bool {
		switch e.kind {
		case reConstText, reConstBpchar, reConstHost, reConstInt, reConstFloat32, reConstFloat64, reConstNull, reConstArray, reParam:
			return true
		}
		return false
	}
	if e.kind == reArray {
		if e.nested {
			return Value{}, 0, false
		}
		for _, el := range e.sargs {
			if literal(el) || env != nil && simpleIntegerOperand(el, env.params) {
				continue
			}
			if env != nil && el.kind == reArith && el.kreg == nil &&
				el.result.IsInteger() && (el.op == opAdd || el.op == opSub) &&
				simpleIntegerOperand(el.lhs, env.params) && simpleIntegerOperand(el.rhs, env.params) {
				continue
			}
			return Value{}, 0, false
		}
	} else if !literal(e) {
		return Value{}, 0, false
	}
	m := newMeter()
	v, err := e.eval(nil, env, m)
	if err != nil {
		return Value{}, 0, false
	}
	return v, m.Accrued, true
}

// The resolver rewrites ESCAPE to the default backslash syntax. Only
// accept a literal followed by one or more wildcards matching any suffix.
// In particular, leave a dangling escape to likeMatch: it may never be reached.
func likePrefix(pattern string) ([]byte, bool) {
	if len(pattern) == 0 || pattern[len(pattern)-1] != '%' {
		return nil, false
	}
	var prefix []byte
	escaped, suffix := false, false
	for _, r := range pattern {
		switch {
		case escaped:
			escaped = false
		case r == '%':
			suffix = true
			continue
		case suffix || r == '_':
			return nil, false
		case r == '\\':
			escaped = true
			continue
		}
		prefix = utf8.AppendRune(prefix, r)
	}
	return prefix, suffix
}

func compileSpanAtom(e *rExpr, colTypes []colType, mask []bool, env *evalEnv) *spanAtom {
	column := func(x *rExpr) (int, bool) {
		if x != nil && x.kind == reColumn && x.index >= 0 && x.index < len(mask) && mask[x.index] && x.index < len(colTypes) {
			return x.index, true
		}
		return 0, false
	}
	isScalar := func(t colType) bool { return !t.Composite && t.Elem == nil && t.RangeElem == nil }
	switch e.kind {
	case reIsNull:
		col, ok := column(e.operand)
		// A composite's IS NULL is the all-fields rule (composite.md §5) — not nullness.
		if !ok || colTypes[col].Composite {
			return nil
		}
		return &spanAtom{expr: e, col: col, kind: atomNullTest, negated: e.negated}
	case reLike:
		col, ok := column(e.lhs)
		if !ok || e.insensitive || e.collation != nil {
			return nil
		}
		t := colTypes[col]
		if !isScalar(t) || t.Host != nil || !t.Scalar.IsText() || !t.Scalar.isClass(layoutVarbytes) {
			return nil
		}
		return compilePrefixAtom(e, col, env)
	case reCompare:
		op := e.op
		col, other := 0, (*rExpr)(nil)
		if c, ok := column(e.lhs); ok {
			if _, ok2 := column(e.rhs); ok2 {
				return nil
			}
			col, other = c, e.rhs
		} else if c, ok := column(e.rhs); ok {
			col, other, op = c, e.lhs, flipCompare(op)
		} else {
			return nil
		}
		t := colTypes[col]
		builtinVarbytes := isScalar(t) && t.Host == nil && t.Scalar.isClass(layoutVarbytes) && t.Scalar.usesClassEquality()
		kind := atomBytesEq
		switch op {
		case opEq, opNe:
		case opLt, opLe, opGt, opGe:
			layout, ok := t.Scalar.layout()
			if e.collation != nil || !builtinVarbytes || !t.Scalar.IsText() || !ok || layout.order != ruleClass {
				return nil
			}
			kind = atomBytesOrder
		default:
			return nil
		}
		// A host column's stored bytes are a varbytes body only when its use stores in varbytes, and
		// its comparison is metered as varbytes only when its type is of that class (layout-classes.md
		// §13.7 7i items 3, 4): a class rule may make the two differ, and then there is no atom.
		hostVarbytes := t.Host != nil && t.Scalar == carrierVarbytes && t.Host.class() == layoutVarbytes && !t.Host.customKey()
		if !builtinVarbytes && !hostVarbytes {
			return nil
		}
		k, charge, ok := constantOperand(other, env)
		if !ok {
			return nil
		}
		a := &spanAtom{expr: e, col: col, kind: kind, cmp: op, negated: op == opNe, base: operatorCost(e.op.catalogName()) + charge}
		switch {
		// A varbytes type using its class's equality — byte identity (layout-classes.md §3): text (not
		// bpchar, whose equality is custom; not json, which has none).
		case builtinVarbytes && k.kind == ValText && t.Scalar.IsText():
			a.text, a.k, a.kWidth = true, []byte(k.str()), utf8.RuneCountInString(k.str())
		case hostVarbytes && k.kind == ValHost && k.hostType() == t.Host:
			// A host body (bytea's among them, the preloaded type) is stored as a bytea's and its
			// equality is byte identity (packed-leaf.md Track A4): the atom compares the body with
			// the constant's body.
			a.k, a.kWidth = []byte(k.str()), len(k.str())
		default:
			return nil
		}
		return a
	case reArrayFunc:
		if len(e.sargs) != 2 {
			return nil
		}
		var col int
		var other *rExpr
		colFirst := false
		if c, ok := column(e.sargs[0]); ok {
			if _, ok2 := column(e.sargs[1]); ok2 {
				return nil
			}
			col, other, colFirst = c, e.sargs[1], true
		} else if c, ok := column(e.sargs[1]); ok {
			col, other = c, e.sargs[0]
		} else {
			return nil
		}
		var op arrayOpKind
		switch {
		case (e.afunc == afContains && colFirst) || (e.afunc == afContainedBy && !colFirst):
			op = arrayColContainsK
		case (e.afunc == afContains && !colFirst) || (e.afunc == afContainedBy && colFirst):
			op = arrayKContainsCol
		case e.afunc == afOverlaps:
			op = arrayOverlaps
		default:
			return nil
		}
		t := colTypes[col]
		elem, ok := arraySpanCodec(t.Elem)
		if !ok {
			return nil
		}
		es := t.Elem.Scalar
		k, charge, ok := constantOperand(other, env)
		if !ok || k.kind != ValArray {
			return nil
		}
		a := &spanAtom{expr: e, col: col, kind: atomArrayOp, kCount: int64(len(k.arrayVal().Elements)), op: op, elem: elem, base: costs.OperatorEval + charge}
		for _, v := range k.arrayVal().Elements {
			var fits bool
			switch {
			case v.IsNull():
				a.kHasNull = true
				continue
			case es.IsText() && v.kind == ValText, es.isVarbytesCarrier() && v.isBytea():
				fits = len(v.str()) <= 0xFFFF
			case es.IsInteger() && v.kind == ValInt:
				fits = es.InRange(v.num)
			case t.Elem.Host != nil && t.Elem.Host.valueKind != 0 && v.kind == t.Elem.Host.valueKind:
				// A built-in's inline element of the column's own type (a date's, a timestamptz's,
				// builtin-registration.md §3.6 item 5): every value of it has a body.
				fits = true
			case es.IsInteger() && t.Elem.Host != nil && v.kind == ValHost && v.hostInline():
				// An integer-class host element: its lane value, encoded as its class's integer.
				fits = es.InRange(v.num)
			}
			if !fits {
				return nil
			}
			a.kElems = append(a.kElems, encodeValue(*t.Elem, v)[1:])
		}
		if arrElemWidthOf(t) != 0 {
			a.words = make([]uint64, len(a.kElems))
			for i, k := range a.kElems {
				a.words[i] = beUint(k)
			}
		}
		return a
	}
	return nil
}

func compilePrefixAtom(e *rExpr, col int, env *evalEnv) *spanAtom {
	k, charge, ok := constantOperand(e.rhs, env)
	if !ok || k.kind != ValText {
		return nil
	}
	prefix, ok := likePrefix(k.str())
	if !ok {
		return nil
	}
	return &spanAtom{
		expr: e, col: col, kind: atomLikePrefix, text: true, k: prefix,
		negated: e.negated, base: costs.OperatorEval + charge,
	}
}
