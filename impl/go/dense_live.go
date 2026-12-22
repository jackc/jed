package jed

// All reductions of a floating slot see the same non-NULL inputs in
// the same order. SUM already maintains the exact count needed by AVG.
type denseFloat struct {
	total  floatSumAcc
	lo, hi float64
}

type floatReductions struct {
	sum, min, max bool
	stats         denseVector[denseFloat]
}

// The mask or row prefix precedes every dense input. Import its total
// before the next add, including any flags and the original zero signs.
func (c *denseColumn) bindFloat(specs []aggSpec, groups []laneGroup) {
	f := &floatReductions{}
	c.floats = f
	if len(groups) != 0 {
		f.stats = f.stats.grow(len(groups))
	}
	for _, j := range c.specs {
		switch specs[j].plan {
		case planCount:
		case planMin:
			f.min = true
		case planMax:
			f.max = true
		default:
			f.sum = true
		}
	}
	for i := range groups {
		s := f.stats.at(i)
		for _, j := range c.specs {
			a := groups[i].accs[j]
			switch a.plan {
			case planCount:
				s.total.count = a.count
			case planMin, planMax:
				if a.hasCur {
					if a.plan == planMin {
						s.lo = a.cur.asF64()
					} else {
						s.hi = a.cur.asF64()
					}
					// Extrema alone need only distinguish empty groups.
					s.total.count = max(s.total.count, 1)
				}
			default:
				s.total = *a.floatSum
			}
		}
	}
}

func (s *denseFloat) extremum(plan aggPlan, width int) Value {
	if s.total.count == 0 {
		return NullValue()
	}
	v := s.lo
	if plan == planMax {
		v = s.hi
	}
	if width == 4 {
		return Float32Value(float32(v))
	}
	return Float64Value(v)
}

func (s *denseFloat) restore(a *acc, width int) {
	switch a.plan {
	case planCount:
		a.count = s.total.count
	case planMin, planMax:
		a.cur = s.extremum(a.plan, width)
		a.hasCur = !a.cur.IsNull()
	default:
		*a.floatSum = s.total
		// A NULL-only prefix has never run the scatter loop.
		a.floatSum.is32 = width == 4
	}
}

// One physical prefix can pay for multiple logical SUM and AVG calls.
type denseDecimal struct {
	spec  int
	extra int64 // additional logical copies of this prefix
	stats denseVector[decimalTotal]
}

type decimalTotal struct {
	sum   decimalSum
	count int64
}

func (v *decimalTotal) importAcc(a *acc) {
	v.sum, v.count = a.sumDec, a.count
	if a.seen {
		v.count = 1
	}
}

func (v *decimalTotal) restore(a *acc) {
	a.sumDec = v.sum
	if a.plan == planAvg {
		a.count = v.count
	} else {
		a.seen = v.count != 0
	}
}

// Interleave all fallible finalizers in aggregate order, even when
// several operations read the same column.
type denseResult struct {
	floating *denseColumn
	decimal  *denseDecimal
}

// Packed scans can start with ordinary groups. Pipelines start empty.
// Fixed integer reductions merge their deltas into the prefix at the end.
func (p *groupFold) bindLive(groups []laneGroup) {
	d := p.dense
	for j := range d.columns {
		c := &d.columns[j]
		if d.liveResults == nil && (c.floating && c.values || len(c.decimals) != 0) {
			d.liveResults = make([]denseResult, len(p.specs))
		}
		if c.floating && c.values {
			c.bindFloat(p.specs, groups)
			for _, slot := range c.specs {
				d.liveResults[slot].floating = c
			}
		}
		for k := range c.decimals {
			op := &c.decimals[k]
			op.extra = p.reuse.extra(op.spec)
			d.liveResults[op.spec].decimal = op
			if len(groups) == 0 {
				continue
			}
			op.stats = op.stats.grow(len(groups))
			for i := range groups {
				op.stats.at(i).importAcc(groups[i].accs[op.spec])
			}
		}
	}
	// The second finalizer reads the shared total in its original
	// position. Identical calls borrow the finished result instead.
	for j, slot := range p.reuse {
		if slot.fold != 0 && slot.result == 0 {
			d.liveResults[j] = d.liveResults[slot.fold-1]
		}
	}
	p.extrema = p.extrema.compact(p.reuse)
	if t := p.extrema; t != nil {
		for k := range t.ops {
			op := &t.ops[k]
			// Staged totals finalize in the same order as ordinary decimal
			// and floating totals, including when the input had no row prefix.
			if op.total != nil {
				if d.liveResults == nil {
					d.liveResults = make([]denseResult, len(p.specs))
				}
				d.liveResults[op.spec].decimal = &op.total.denseDecimal
			}
			if len(groups) == 0 {
				continue
			}
			op.grow(op.input(t), len(groups))
			for i := range groups {
				a := groups[i].accs[op.spec]
				if op.total != nil {
					op.total.stats.at(i).importAcc(a)
				} else if op.plan == planCount {
					*op.committed.at(i) = IntValue(a.count)
				} else if a.hasCur {
					if op.text != nil {
						op.text.at(i).store([]byte(a.cur.str()))
					} else {
						*op.committed.at(i) = a.cur
					}
				}
			}
		}
	}
}
