package jed

import (
	"math"
	"math/bits"
	"unicode/utf8"
)

// A shared source stays in physical row order. Only private compact
// lanes are handed to callbacks. Values are decoded on first sparse use.
type hostPackedColumn struct {
	rows    int
	nulls   [4]uint64
	values  batchColumn
	decoded bool
}

// Intern ordered argument prefixes once per fold, so even interleaved
// calls need neither a search per window nor pairwise comparisons.
// Raw columns can be shared even when compact selections differ.
func linkPackedInputs(slots []hostBatchSlot, ext *hostRegistry) []*hostPackedColumn {
	type source struct {
		prefix       int
		kind         rExprKind
		index, level int
		sig          hostSigType
		form         laneForm
		bits         uint64
		text         string
		other        *rExpr
	}
	type result struct {
		input      int
		fn         *hostFuncEntry
		typ        scalarType
		cast, op   bool
		operator   *hostOperatorEntry
		collatable bool
		coll       hostInputColl
	}
	type column struct {
		index int
		sig   hostSigType
		form  laneForm
	}
	type use struct {
		slot *hostBatchSlot
		arg  int
	}
	var shared []*hostPackedColumn
	columns := make(map[column]use)
	ids := make(map[source]int)
	last := make(map[int]*hostBatchSlot)
	results := make(map[result]*hostBatchSlot)
	for i := range slots {
		slot := &slots[i]
		call := slot.node
		hf := call.hostEntry(ext)
		if hf.laneKernel == nil {
			continue
		}
		// Distinct roots for strict and CALLED ON NULL INPUT.
		id := 0
		if call.hostStrict(hf) {
			id = 1
		}
		// Only calls within the same filtered operand have the same
		// guaranteed compact positions. Raw column caches remain shared.
		if slot.filtered {
			id -= 2 * (slot.operand + 1)
		}
		for j, arg := range call.sargs {
			key := source{prefix: id, kind: arg.kind, sig: call.hostArgs()[j], form: hf.laneArgs[j]}
			switch arg.kind {
			case reColumn, reParam, reOuterColumn:
				key.index, key.level = arg.index, arg.level
			case reConstNull:
			case reConstInt:
				key.bits = uint64(arg.cInt)
			case reConstBool:
				if arg.cBool {
					key.bits = 1
				}
			case reConstFloat32, reConstFloat64:
				key.bits = math.Float64bits(arg.cFloat)
			case reConstText, reConstBpchar:
				key.text = arg.cText
			default:
				key.other = arg // require the very same bound expression
			}
			id = ids[key]
			if id == 0 {
				id = len(ids) + 2
				ids[key] = id
			}
		}
		// Only concrete calls with the registration's own signature
		// and no site-specific state can use a checked result. Skip
		// their input copies. On a miss they gather for themselves.
		if slot.typed != nil && (hf.laneResult.class == layoutFloat32 || hf.laneResult.class == layoutFloat64) &&
			hf.volatility == VolatilityImmutable && hf.perByte == 0 && hf.prepare == nil &&
			call.hostInfo == hf.static && call.writtenArgs() == nil && call.hostRes == nil {
			key := result{input: id, fn: hf, typ: call.result, cast: call.hostCast, op: call.hostOp, operator: call.hostOperator}
			if call.hostColl != nil {
				key.collatable, key.coll = true, *call.hostColl
			}
			if src := results[key]; src != nil {
				slot.repeated = src
				continue
			}
			results[key] = slot
		}
		if prev := last[id]; prev != nil {
			prev.nextInput = slot
		} else if call.hostStrict(hf) {
			// Only distinct argument tuples can need separate gathers.
			for j, arg := range call.sargs {
				form := hf.laneArgs[j]
				if arg.kind != reColumn || !(layoutClasses[form.class].integer || form.class == layoutFloat32 || form.class == layoutFloat64) {
					continue
				}
				key := column{arg.index, call.hostArgs()[j], form}
				prev, found := columns[key]
				if !found {
					columns[key] = use{slot, j}
					continue
				}
				if prev.slot.shared == nil {
					prev.slot.shared = make([]*hostPackedColumn, len(prev.slot.node.sargs))
				}
				if prev.slot.shared[prev.arg] == nil {
					c := &hostPackedColumn{}
					shared = append(shared, c)
					prev.slot.shared[prev.arg] = c
				}
				if slot.shared == nil {
					slot.shared = make([]*hostPackedColumn, len(call.sargs))
				}
				slot.shared[j] = prev.slot.shared[prev.arg]
			}
		}
		slot.needSizes = hf.perByte > 0
		last[id] = slot
	}
	for i := len(slots) - 1; i >= 0; i-- {
		if next := slots[i].nextInput; next != nil && next.needSizes {
			slots[i].needSizes = true
		}
	}
	return shared
}

// The source's replacement output, if any, has already been checked and
// copied into engine storage. Keep independent positions and an owned
// prefix so either consumer can refill its writable buffers on fallback.
func (s *hostBatchSlot) copyPackedResult(src *hostBatchSlot) {
	s.member = append(s.member[:0], src.member...)
	dst, from := &s.lanes.out, &src.lanes.out
	if s.typed.laneResult.class == layoutFloat64 {
		dst.Float64 = append(dst.Float64[:0], from.Float64[:s.answered]...)
	} else {
		dst.Float32 = append(dst.Float32[:0], from.Float32[:s.answered]...)
	}
}

// Copy forward once, before the source's kernel can overwrite anything.
// Each slot owns its row map, writable input storage and output prefix.
// Nothing is retained beyond the buffers already needed by the calls.
func (s *hostBatchSlot) stagePacked(src *hostBatchSlot, forms []laneForm, rows int) {
	s.staged, s.stagedN = true, rows
	s.member = append(s.member[:0], src.member...)
	s.sizes = append(s.sizes[:0], src.sizes...)
	if rows == 0 {
		return
	}
	s.lanes.prepareArgs(len(forms))
	for j, form := range forms {
		dst, from := &s.lanes.args[j], &src.lanes.args[j]
		dst.reset()
		if from.Nulls != nil {
			s.lanes.nulls[j] = append(s.lanes.nulls[j][:0], from.Nulls...)
			dst.Nulls = s.lanes.nulls[j]
		}
		switch form.class {
		case layoutBool:
			dst.Bool = append(dst.Bool, from.Bool...)
		case layoutInt16:
			dst.Int16 = append(dst.Int16, from.Int16...)
		case layoutInt32:
			dst.Int32 = append(dst.Int32, from.Int32...)
		case layoutInt64:
			dst.Int64 = append(dst.Int64, from.Int64...)
		case layoutFloat32:
			dst.Float32 = append(dst.Float32, from.Float32...)
		case layoutFloat64:
			dst.Float64 = append(dst.Float64, from.Float64...)
		case layoutBytes, layoutVarbytes:
			dst.Stride = from.Stride
			dst.Bytes = append(dst.Bytes, from.Bytes...)
			dst.Ends = append(dst.Ends, from.Ends...)
		}
	}
}

// Intersect WHERE with all strict arguments before numbering any rows.
// The visitor needs the forward map. Numeric gathers also use its inverse
// to visit just the surviving source positions, without a branch per row.
func (s *hostBatchSlot) packedPositions(p *paxLeaf, strict bool, filter hostInputMask, positions *[typedBatchRows]uint8) (int, bool) {
	first, n := s.base, len(s.member)
	var active [4]uint64
	selectionWords(&active, nil, n, false)
	if filter.words != nil {
		// A refill after a partial answer can start inside the selection.
		for j := 0; j < n; j += 64 {
			at := first + j - filter.first
			word, shift := at/64, at%64
			mask := filter.words[word] << shift
			if shift != 0 && word+1 < len(active) {
				mask |= filter.words[word+1] >> (64 - shift)
			}
			active[j/64] &= mask
		}
	}
	if strict {
		for j, a := range s.node.sargs {
			if a.kind != reColumn {
				continue
			}
			r := &p.regions[a.index]
			if r.lazy != nil {
				return 0, false
			}
			if r.width == 0 {
				// A variable region encodes NULLs as empty spans.
				for i := range s.member {
					if p.isNull(a.index, first+i) {
						active[i/64] &^= 1 << (63 - i%64)
					}
				}
			} else if s.shared != nil && s.shared[j] != nil {
				c := s.shared[j]
				if c.rows != n {
					c.rows, c.decoded = n, false
					if len(r.bitmap) != 0 {
						for i := 0; i < n; i += 64 {
							c.nulls[i/64] = leafBitmapWord(r.bitmap, first+i)
						}
					} else {
						clear(c.nulls[:]) // elided primary key
					}
				}
				for i := range active {
					active[i] &^= c.nulls[i]
				}
			} else if len(r.bitmap) != 0 {
				for i := 0; i < n; i += 64 {
					active[i/64] &^= leafBitmapWord(r.bitmap, first+i)
				}
			}
		}
	}
	return s.numberPositions(active, positions), true
}

// Map compact callback results back to physical positions. Dense
// windows use an identity mapping and need no gather list.
func (s *hostBatchSlot) numberPositions(active [4]uint64, positions *[typedBatchRows]uint8) int {
	n := len(s.member)
	if selectedCount(&active) == n {
		for i := range s.member {
			s.member[i] = int32(i)
		}
		return n
	}
	for i := range s.member {
		s.member[i] = -1
	}
	rows := 0
	for j, word := range active {
		for mask := bits.Reverse64(word); mask != 0; mask &= mask - 1 {
			i := 64*j + bits.TrailingZeros64(mask)
			positions[rows] = uint8(i)
			s.member[i] = int32(rows)
			rows++
		}
	}
	return rows
}

// gatherPacked fills a lane call from a direct fold's current window.
// A decline is still speculative. No host code has run, so gatherValues
// can handle any conversion, deferred body or fallible decoder as usual.
func (s *hostBatchSlot) gatherPacked(p *packedLeaf, hf *hostFuncEntry, strict bool, env *evalEnv, scratch *costMeter, filter hostInputMask) (int, bool) {
	if len(s.member) > typedBatchRows {
		return 0, false
	}
	var positions [typedBatchRows]uint8
	rows, ok := s.packedPositions(p.dirs, strict, filter, &positions)
	if !ok || rows == 0 {
		return rows, ok
	}
	args := s.node.sargs
	if hf.perByte > 0 || s.needSizes {
		s.sizes = zeroed(s.sizes, rows)
	}
	s.lanes.prepareArgs(len(args))
	for j, a := range args {
		l, form, nulls := &s.lanes.args[j], hf.laneArgs[j], &s.lanes.nulls[j]
		l.reset()
		l.Stride = form.stride
		if a.kind == reColumn {
			if !s.gatherColumn(p, a.index, j, form, positions[:rows], strict) {
				return 0, false
			}
			continue
		}
		// Trivial non-column inputs are constant within the fold.
		if unfetchedArg(a, nil, env) {
			return 0, false
		}
		v, err := a.eval(nil, env, scratch)
		if err != nil {
			return 0, false
		}
		if v.kind == ValNull {
			if strict {
				for i := range s.member {
					s.member[i] = -1
				}
				return 0, true
			}
			*nulls = zeroed(*nulls, rows)
			l.Nulls = *nulls
			for i := range l.Nulls {
				l.Nulls[i] = true
			}
		}
		if len(s.sizes) != 0 {
			size := memPayloadBytes(v)
			for i := range s.sizes {
				s.sizes[i] = saturatingCostAdd(s.sizes[i], size)
			}
		}
		v, _ = coerceSigArg(s.node.hostArgs()[j], v)
		for range rows {
			l.appendNullable(form, v)
		}
	}
	return rows, true
}

// The column's use (including its typmod) determines how to decode it.
// The callback signature determines the destination lane.
func (s *hostBatchSlot) gatherColumn(p *packedLeaf, c, j int, form laneForm, positions []uint8, strict bool) bool {
	first, member := s.base, s.member
	rows := len(positions)
	l, nulls := &s.lanes.args[j], &s.lanes.nulls[j]
	t, r := &p.colTypes[c], &p.dirs.regions[c]
	src, ok := t.Scalar.layout()
	if !ok || t.Composite || t.Elem != nil || t.RangeElem != nil || t.Enum != nil || t.DecSlot != 0 || r.lazy != nil {
		return false
	}
	if t.Host != nil && (t.Host.storedValid != nil || t.Host.stringInput != nil) {
		return false // requires storage validation by the type
	}
	n := len(member)
	if !strict && (r.width == 0 || countFixed(r.bitmap, first, first+n) != n) {
		for i, m := range member {
			if m >= 0 && p.dirs.isNull(c, first+i) {
				if l.Nulls == nil {
					*nulls = zeroed(*nulls, rows)
					l.Nulls = *nulls
				}
				l.Nulls[m] = true
			}
		}
	}
	if form.class == layoutBytes || form.class == layoutVarbytes {
		if src.class != form.class || r.width != form.stride || t.Host != nil && t.Host.class() != form.class {
			return false
		}
		return s.gatherBytes(p, c, l)
	}
	if src.class == layoutBool && form.class == layoutBool {
		if r.width != 1 {
			return false
		}
		for i, m := range member {
			if m < 0 {
				continue
			}
			var bit uint64
			if l.Nulls == nil || !l.Nulls[m] {
				bit = p.dirs.fixedU64(r, first+i)
				if bit > 1 {
					return false
				}
			}
			l.Bool = append(l.Bool, bit != 0)
		}
		return true
	}
	if !p.dirs.acceptsTyped(c, src.class) {
		return false
	}
	if src.class != form.class {
		// A narrower integer carrier and a widened SQL argument both
		// require sign extension from the physical width.
		if layoutClasses[src.class].integer && layoutClasses[form.class].integer {
			for i, m := range member {
				if m < 0 {
					continue
				}
				var x int64
				if l.Nulls == nil || !l.Nulls[m] {
					x = int64(p.dirs.fixedU64(r, first+i) - uint64(1)<<(8*r.width-1))
				}
				switch form.class {
				case layoutInt16:
					l.Int16 = append(l.Int16, int16(x))
				case layoutInt32:
					l.Int32 = append(l.Int32, int32(x))
				case layoutInt64:
					l.Int64 = append(l.Int64, x)
				}
			}
			return true
		}
		if src.class != layoutFloat32 || form.class != layoutFloat64 {
			return false
		}
	}
	var shared *hostPackedColumn
	if rows < n && s.shared != nil {
		shared = s.shared[j]
	}
	return l.gatherNumeric(p.dirs, r, form.class, first, n, positions, shared)
}

// Copy into invocation-owned scratch. Never expose page bytes,
// dictionary entries or the key prefix to a writable lane.
func (s *hostBatchSlot) gatherBytes(p *packedLeaf, c int, l *Lane) bool {
	t, r := &p.colTypes[c], &p.dirs.regions[c]
	var buf [16]byte
	for i, m := range s.member {
		if m < 0 {
			continue
		}
		if l.Nulls != nil && l.Nulls[m] {
			for range l.Stride {
				l.Bytes = append(l.Bytes, 0)
			}
		} else if l.Stride > 0 {
			l.Bytes = append(l.Bytes, p.dirs.fixedSlot(r, s.base+i, &buf)...)
		} else {
			span, err := p.dirs.value(c, s.base+i, nil)
			if err != nil || len(span) == 0 || span[0] != tagInlineBare {
				return false
			}
			body := span[1:]
			if t.Scalar.IsTextLike() && !utf8.Valid(body) {
				return false
			}
			l.Bytes = append(l.Bytes, body...)
			if len(s.sizes) != 0 {
				s.sizes[m] = saturatingCostAdd(s.sizes[m], int64(len(body)))
			}
		}
		if l.Stride == 0 {
			l.Ends = append(l.Ends, uint32(len(l.Bytes)))
		}
	}
	return true
}

// A dense or single-use column decodes directly into writable lane
// storage. Sparse overlapping calls can read one private source vector
// through two different sets of compact positions.
func (l *Lane) gatherNumeric(p *paxLeaf, r *paxRegion, class layoutClass, first, n int, positions []uint8, shared *hostPackedColumn) bool {
	var local batchColumn
	b := &local
	if shared != nil {
		b = &shared.values
		if !shared.decoded {
			if b.class != class && !b.init(class) {
				return false
			}
			b.loadFixed(p, r, first, 0, n)
			shared.decoded = true
		}
	} else {
		b.class = class
		switch class {
		case layoutInt16:
			l.Int16 = laneBuffer(l.Int16, n)
			b.i16 = l.Int16
		case layoutInt32:
			l.Int32 = laneBuffer(l.Int32, n)
			b.i32 = l.Int32
		case layoutInt64:
			l.Int64 = laneBuffer(l.Int64, n)
			b.i64 = l.Int64
		case layoutFloat32:
			l.Float32 = laneBuffer(l.Float32, n)
			b.f32 = l.Float32
		case layoutFloat64:
			l.Float64 = laneBuffer(l.Float64, n)
			b.f64 = l.Float64
		default:
			return false
		}
		b.loadFixed(p, r, first, 0, n)
	}
	l.copyNumeric(b, n, positions)
	return true
}

func (l *Lane) copyNumeric(b *batchColumn, rows int, positions []uint8) {
	switch b.class {
	case layoutInt16:
		l.Int16 = compactLane(l.Int16, b.i16[:rows], positions, l.Nulls)
	case layoutInt32:
		l.Int32 = compactLane(l.Int32, b.i32[:rows], positions, l.Nulls)
	case layoutInt64:
		l.Int64 = compactLane(l.Int64, b.i64[:rows], positions, l.Nulls)
	case layoutFloat32:
		l.Float32 = compactLane(l.Float32, b.f32[:rows], positions, l.Nulls)
	case layoutFloat64:
		l.Float64 = compactLane(l.Float64, b.f64[:rows], positions, l.Nulls)
	}
}

// Every element is overwritten by the decoder or compact gather.
func laneBuffer[T any](dst []T, n int) []T {
	if cap(dst) < n {
		return make([]T, n)
	}
	return dst[:n]
}

// Strict calls compact in order (destination never exceeds source).
// Both kinds skip rejected rows. Non-strict calls zero the NULL placeholders.
func compactLane[T any](dst, src []T, positions []uint8, nulls []bool) []T {
	dst = laneBuffer(dst, len(positions))
	if len(positions) == len(src) {
		copy(dst, src)
	} else {
		for i, pos := range positions {
			dst[i] = src[pos]
		}
	}
	if nulls != nil {
		var zero T
		for i, null := range nulls {
			if null {
				dst[i] = zero
			}
		}
	}
	return dst
}
