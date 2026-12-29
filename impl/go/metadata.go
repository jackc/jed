package jed

// Metadata-only expressions (large-values.md §20). Match the *bound* call:
// even an implicit cast between the column and the function can change its
// length. A host registration using an engine kernel retains its own rules.
func (e *rExpr) metadataArg() *rExpr {
	switch e.kind {
	case reIsNull:
		if e.operand.kind == reColumn {
			return e.operand
		}
	case reScalarFunc:
		switch e.sfunc {
		case sfLength, sfOctetLength, sfBitLength:
			if e.kreg == nil && len(e.sargs) == 1 && e.sargs[0].kind == reColumn {
				return e.sargs[0]
			}
		}
	}
	return nil
}

func (e *rExpr) readsMetadata(ty colType) bool {
	if e.kind == reIsNull {
		return !ty.Composite
	}
	return stringPayload(ty) && (e.sfunc != sfLength || ty.Host == byteaHostType)
}

// A bound, direct string length can use the same record header in a
// predicate and as an aggregate argument (large-values.md §20).
func (e *rExpr) storedLengthArg(types []colType, mask []bool) *rExpr {
	if e.kind != reScalarFunc {
		return nil
	}
	arg := e.metadataArg()
	if arg == nil || arg.level != 0 || arg.index < 0 || arg.index >= len(types) || arg.index >= len(mask) ||
		!mask[arg.index] || !e.readsMetadata(types[arg.index]) {
		return nil
	}
	return arg
}

func (e *rExpr) lengthFromBytes(n int64) Value {
	if n < 0 {
		return NullValue()
	}
	if e.sfunc == sfBitLength {
		n *= 8
	}
	return IntValue(n)
}

// Match the ordinary guards for both the call and its direct argument.
func guardLength(m *costMeter) error {
	if err := m.Guard(); err != nil {
		return err
	}
	m.Charge(costs.OperatorEval)
	return m.Guard()
}

// deferredMetadata runs after the parent's guard and operator charge. A
// reference is a present value; a NULL or resident value takes ordinary eval.
func (e *rExpr) deferredMetadata(v Value, m *costMeter) (Value, bool, error) {
	u := v.unfetched()
	if u.types == nil || !e.readsMetadata(u.types[u.typeIdx]) || e.kind != reIsNull && u.Form == 0 && !u.bare {
		return Value{}, false, nil
	}
	if err := m.Guard(); err != nil { // the column's guard
		return Value{}, true, err
	}
	if e.kind == reIsNull {
		return BoolValue(e.negated), true, nil
	}
	n := u.bufferedPayloadLen()
	if u.Form == 0 {
		body, err := u.bodyErr()
		if err != nil {
			return Value{}, true, err
		}
		n = int64(len(body))
	}
	return e.lengthFromBytes(n), true, nil
}

// Distinguish a direct metadata read from an ordinary column use, even
// inside another expression. Nested plans can use a correlated column as
// a raw key, so their outer reads always require a resolved value.
type columnReads struct {
	body, metadata []bool
	types          []colType
}

func newColumnReads(types []colType) columnReads {
	return columnReads{body: make([]bool, len(types)), types: types}
}

func (r *columnReads) collect(e *rExpr) {
	collectColumnReads(e, 0, r.body, r)
}

// Only the resolution step of a streaming scan uses this mask. The
// static touched set still governs cost, coverage and storage access.
func (p *selectPlan) streamBodyMask() []bool {
	if p.streamBodies != nil {
		return p.streamBodies
	}
	return p.relMasks[0]
}

// A scratch input can carry the original deferred value to the evaluator.
// Never mark that as a resolved body. Another consumer may call ensure on
// this column later in the same record.
type laneInputs struct {
	cols     []int
	deferred []*unfetchedValue // reusable handles for metadata-only columns
}

func (r *columnReads) inputs(mask []bool) laneInputs {
	var in laneInputs
	for c, touched := range mask {
		if !touched {
			continue
		}
		if r.body[c] || r.metadata != nil && r.metadata[c] {
			in.cols = append(in.cols, c)
		}
	}
	if r.metadata != nil {
		in.deferred = make([]*unfetchedValue, len(in.cols))
		for j, c := range in.cols {
			if !r.body[c] {
				in.deferred[j] = new(unfetchedValue)
			}
		}
	}
	return in
}

func (in laneInputs) fill(n *pnode, i int, s *scratchRow) error {
	for j, c := range in.cols {
		if in.deferred == nil || in.deferred[j] == nil {
			if err := s.ensure(n, i, c); err != nil {
				return err
			}
			continue
		}
		if s.stamp[c] == s.generation {
			continue
		}
		p, at := n.stored(i)
		if p == nil {
			s.vals[c] = n.vals[at][c]
			continue
		}
		v, err := p.valueInto(c, at, in.deferred[j])
		if err != nil {
			return err
		}
		s.vals[c] = v
	}
	return nil
}
