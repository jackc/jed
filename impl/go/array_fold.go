package jed

// Whole-table reductions over cardinality(column) (packed-leaf.md §11).
// All aggregates on the same column share one length per scratch record.
type arrayLength struct {
	col        int
	elem       elemCodec
	generation uint64
	value      Value
}

func cardinalityReader(op *rExpr, cols []colType, mask []bool) *arrayLength {
	if op == nil || op.kind != reArrayFunc || op.afunc != afCardinality || len(op.sargs) != 1 || op.sargs[0].kind != reColumn {
		return nil
	}
	arg := op.sargs[0]
	col := arg.index
	if arg.level != 0 || col < 0 || col >= len(cols) || !mask[col] {
		return nil
	}
	elem, ok := arraySpanCodec(cols[col].Elem)
	if !ok {
		return nil
	}
	return &arrayLength{col: col, elem: elem}
}

func cardinalityReaders(specs []aggSpec, cols []colType, mask []bool) []*arrayLength {
	var readers []*arrayLength
	for s, spec := range specs {
		switch spec.plan {
		case planCount, planSumInt, planMin, planMax:
		default:
			continue
		}
		reader := cardinalityReader(spec.operand, cols, mask)
		if reader == nil {
			continue
		}
		if readers == nil {
			readers = make([]*arrayLength, len(specs))
		}
		for _, r := range readers[:s] {
			if r != nil && r.col == reader.col {
				readers[s] = r
				break
			}
		}
		if readers[s] == nil {
			readers[s] = reader
		}
	}
	return readers
}

func (r *arrayLength) read(n *pnode, i int, scratch *scratchRow, m *costMeter) (Value, error) {
	if r.generation != scratch.generation {
		v, err := r.length(n, i, scratch)
		if err != nil {
			return Value{}, err
		}
		r.generation, r.value = scratch.generation, v
	}
	if err := m.Guard(); err != nil {
		return Value{}, err
	}
	m.Charge(costs.OperatorEval)
	if err := m.Guard(); err != nil {
		return Value{}, err
	}
	return r.value, nil
}

func (r *arrayLength) length(n *pnode, i int, scratch *scratchRow) (Value, error) {
	if pk, at := n.stored(i); pk != nil {
		if region := pk.dirs.regions[r.col].lazy; region != nil && region.kind == regionArr {
			if count := region.raw[at]; count != 255 {
				return IntValue(int64(count)), nil
			}
			return NullValue(), nil
		}
		var buf [16]byte
		span, present := pk.valueSpan(r.col, at, &buf)
		if !present {
			return NullValue(), nil
		}
		if body, ok := inlinePlainBody(span); ok {
			if count, _, valid := arrayElementSpans(body, r.elem, nil); valid {
				return IntValue(int64(count)), nil
			}
		}
	}
	// Compressed, external or suspect data goes through the normal decoder.
	if err := scratch.ensure(n, i, r.col); err != nil {
		return Value{}, err
	}
	v := scratch.vals[r.col]
	if v.IsNull() {
		return v, nil
	}
	return IntValue(int64(len(v.arrayVal().Elements))), nil
}

// A packed window must cover every operand, with no other columns to
// read or charge. COUNT(*) has no operand.
func packedCardinality(readers []*arrayLength, specs []aggSpec) (col, calls int) {
	for i, r := range readers {
		if specs[i].plan == planCountStar {
			continue
		}
		if r == nil || (calls != 0 && col != r.col) {
			return 0, 0
		}
		col = r.col
		calls++
	}
	return col, calls
}

// The region validator has already checked these count bytes against
// the element stream. Zero lengths contribute to every fold, 255 to none.
func foldArrayLengths(counts []byte, accs []*acc, m *costMeter) error {
	var sum, present int64
	lo, hi := byte(255), byte(0)
	for _, count := range counts {
		if count == 255 {
			continue
		}
		sum += int64(count)
		present++
		lo = min(lo, count)
		hi = max(hi, count)
	}
	for _, a := range accs {
		var value int64
		switch a.plan {
		case planCountStar:
			a.count += int64(len(counts))
			continue
		case planCount:
			a.count += present
			continue
		case planSumInt:
			value = sum
		case planMin:
			value = int64(lo)
		case planMax:
			value = int64(hi)
		}
		if present != 0 {
			if err := a.fold(IntValue(value), m); err != nil {
				return err
			}
		}
	}
	return nil
}
