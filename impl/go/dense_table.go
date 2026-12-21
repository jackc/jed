package jed

// Dense ordinals address the same positions in the key, accumulator and
// statistics columns. Only a row prefix or a live fold needs accumulators.
type denseBlock struct {
	key    batchColumn
	values []Value // single key without a native column representation
	tuples [][]Value
	accs   [][]*acc
}

func (p *groupFold) appendDense(g laneGroup) {
	d := p.dense
	at := d.n % typedBatchRows
	if at == 0 {
		b := &denseBlock{}
		switch {
		case p.text != nil:
			b.key = batchColumn{class: layoutVarbytes, text: p.text.blocks[d.n/typedBatchRows]}
		case p.wordKey:
			b.key.init(p.wordClass)
		case g.tuple != nil:
			b.tuples = make([][]Value, typedBatchRows)
		default:
			b.values = make([]Value, typedBatchRows)
		}
		d.blocks = append(d.blocks, b)
	}
	b := d.blocks[d.n/typedBatchRows]
	switch {
	case p.text != nil:
		// Interning already placed this span, including any NULL.
		if b.key.text[at] == nil {
			b.key.put(at, NullValue())
		}
	case p.wordKey:
		b.key.put(at, g.key)
	case b.tuples != nil:
		b.tuples[at] = g.tuple
	default:
		b.values[at] = g.key
	}
	if g.accs != nil {
		if b.accs == nil {
			b.accs = make([][]*acc, typedBatchRows)
		}
		b.accs[at] = g.accs
	}
	d.n++
}

// The hash and dictionary can already contain provisional entries. Publish
// their ordinals only after the entire batch has passed admission.
func (p *groupFold) commitGroups(zone zoneRef) {
	for j := range p.added {
		g := p.pendingGroup(j)
		if p.dense.liveAccs {
			g.accs = newAccsForSpecs(p.specs, zone)
		}
		p.appendDense(g)
	}
}

func (d *denseGroups) live(i int) []*acc {
	return d.blocks[i/typedBatchRows].accs[i%typedBatchRows]
}

// Hash rebuilds read only single fixed-width keys. Keep the original float
// bits until constructing the equality word, including the sign of zero.
func (d *denseGroups) keyAt(i int) Value {
	b, at := d.blocks[i/typedBatchRows], i%typedBatchRows
	if b.values != nil {
		return b.values[at]
	}
	return b.key.value(at)
}

// Reconstruct at most the requested representative. A typed result that
// takes the key column directly only needs the accumulator references.
func (d *denseGroups) groupAt(i int, needKey bool) laneGroup {
	b, at := d.blocks[i/typedBatchRows], i%typedBatchRows
	var g laneGroup
	if b.accs != nil {
		g.accs = b.accs[at]
	}
	if needKey {
		if b.tuples != nil {
			g.tuple = b.tuples[at]
		} else {
			g.key = d.keyAt(i)
		}
	}
	return g
}
