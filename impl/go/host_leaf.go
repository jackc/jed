package jed

import (
	"math"
	"unicode/utf8"
)

// Intern ordered argument prefixes once per fold, so even interleaved
// calls need neither a search per window nor pairwise comparisons.
// The leaf, selection and bindings are common to one setInput call.
func linkPackedInputs(slots []hostBatchSlot, ext *hostRegistry) {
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
		for j, arg := range call.sargs {
			key := source{prefix: id, kind: arg.kind, sig: call.hostArgs[j], form: hf.laneArgs[j]}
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
			call.hostInfo == hf.static && call.hostCallSigs == nil && call.hostRes == nil {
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
		}
		slot.needSizes = hf.perByte > 0
		last[id] = slot
	}
	for i := len(slots) - 1; i >= 0; i-- {
		if next := slots[i].nextInput; next != nil && next.needSizes {
			slots[i].needSizes = true
		}
	}
}

// The source's replacement output, if any, has already been checked and
// copied into engine storage. Keep independent positions and an owned
// prefix so either consumer can refill its writable buffers on fallback.
func (s *hostBatchSlot) copyPackedResult(src *hostBatchSlot) {
	s.origin = src
	s.valid, s.answered, s.strictPacked = src.valid, src.answered, src.strictPacked
	s.err = nil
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

// gatherPacked fills a lane call from a direct fold's current window.
// A decline is still speculative. No host code has run, so gatherValues
// can handle any conversion, deferred body or fallible decoder as usual.
func (s *hostBatchSlot) gatherPacked(p *packedLeaf, hf *hostFuncEntry, strict bool, env *evalEnv, scratch *costMeter, filter *typedScan) (int, bool) {
	first, n := s.base, len(s.member)
	if n > typedBatchRows {
		return 0, false
	}
	args := s.node.sargs
	// A strict call needs the intersection of all columns' present rows.
	// The common all-present case only needs a bitmap check per column.
	// Produce compact positions in the same pass as the selection.
	// Renumber only if a strict argument suppressed further rows.
	rows := n
	if filter == nil {
		for i := range s.member {
			s.member[i] = int32(i)
		}
	} else {
		rows = 0
		for i := range s.member {
			if filter.selectedAt(first + i) {
				s.member[i] = int32(rows)
				rows++
			} else {
				s.member[i] = -1
			}
		}
	}
	selected := rows
	if strict {
		for _, a := range args {
			if a.kind != reColumn {
				continue
			}
			r := &p.dirs.regions[a.index]
			if r.lazy != nil {
				return 0, false
			}
			if r.width > 0 && countFixed(r.bitmap, first, first+n) == n {
				continue
			}
			for i := range s.member {
				if p.dirs.isNull(a.index, first+i) && s.member[i] >= 0 {
					s.member[i] = -1
					rows--
				}
			}
		}
	}
	if rows == 0 {
		return 0, true
	}
	if rows != selected {
		var dest int32
		for i, m := range s.member {
			if m >= 0 {
				s.member[i] = dest
				dest++
			}
		}
	}
	if hf.perByte > 0 || s.needSizes {
		s.sizes = zeroed(s.sizes, rows)
	}
	s.lanes.prepareArgs(len(args))
	for j, a := range args {
		l, form, nulls := &s.lanes.args[j], hf.laneArgs[j], &s.lanes.nulls[j]
		l.reset()
		l.Stride = form.stride
		if a.kind == reColumn {
			if !s.gatherColumn(p, a.index, j, form, rows, strict) {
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
		v, _ = coerceSigArg(s.node.hostArgs[j], v)
		for range rows {
			l.appendNullable(form, v)
		}
	}
	return rows, true
}

// The column's use (including its typmod) determines how to decode it.
// The callback signature determines the destination lane.
func (s *hostBatchSlot) gatherColumn(p *packedLeaf, c, j int, form laneForm, rows int, strict bool) bool {
	first, member := s.base, s.member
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
	return l.gatherNumeric(p.dirs, r, form.class, first, member, rows)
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

// Reuse the projection decoders, pointing their output directly at
// the lane. Numeric slots, including FOR exceptions, need no Values.
func (l *Lane) gatherNumeric(p *paxLeaf, r *paxRegion, class layoutClass, first int, member []int32, rows int) bool {
	n := len(member)
	b := batchColumn{class: class}
	switch class {
	case layoutInt16:
		b.i16 = zeroed(l.Int16, n)
	case layoutInt32:
		b.i32 = zeroed(l.Int32, n)
	case layoutInt64:
		b.i64 = zeroed(l.Int64, n)
	case layoutFloat32:
		v := zeroed(l.Float32, n)
		r.unpackReal(first, v)
		l.Float32 = compactLane(v, member, rows, l.Nulls)
		return true
	case layoutFloat64:
		v := zeroed(l.Float64, n)
		r.unpackFloats(first, v)
		l.Float64 = compactLane(v, member, rows, l.Nulls)
		return true
	default:
		return false
	}
	b.loadFixed(p, r, first, 0, n)
	l.Int16 = compactLane(b.i16, member, rows, l.Nulls)
	l.Int32 = compactLane(b.i32, member, rows, l.Nulls)
	l.Int64 = compactLane(b.i64, member, rows, l.Nulls)
	return true
}

// Strict calls compact in order (destination never exceeds source).
// Both kinds skip rejected rows. Non-strict calls zero the NULL placeholders.
func compactLane[T any](v []T, member []int32, rows int, nulls []bool) []T {
	if len(v) == 0 {
		return nil
	}
	if rows != len(member) {
		for i, m := range member {
			if m >= 0 {
				v[m] = v[i]
			}
		}
	}
	if nulls != nil {
		var zero T
		for i, null := range nulls {
			if null {
				v[i] = zero
			}
		}
	}
	return v[:rows]
}
