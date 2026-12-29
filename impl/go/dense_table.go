package jed

// Dense ordinals address the same positions in the key, accumulator and
// statistics columns. Any earlier row accumulators stay in the row prefix.
type denseBlock struct {
	key    batchColumn
	spans  *textGroups // opaque bytes stay in their index until finalization or spill
	values []Value     // single key without a native column representation
	tuples [][]Value
}

func (p *groupFold) appendDense(g laneGroup) {
	d := p.dense
	at := d.n % typedBatchRows
	if at == 0 {
		b := &denseBlock{}
		switch {
		case p.text != nil && p.text.binary != nil:
			b.spans = p.text
		case p.text != nil:
			b.key = batchColumn{class: layoutVarbytes, text: p.text.blocks[d.n/typedBatchRows]}
		case p.wordKey:
			b.key.init(p.wordClass)
			b.key.host = p.wordHost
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
		if b.spans == nil && b.key.text[at] == nil {
			b.key.put(at, NullValue())
		}
	case p.wordKey:
		b.key.put(at, g.key)
	case b.tuples != nil:
		b.tuples[at] = g.tuple
	default:
		b.values[at] = g.key
	}
	d.n++
}

// The hash and dictionary can already contain provisional entries. Publish
// their ordinals only after the entire batch has passed admission.
func (p *groupFold) commitGroups() {
	for j := range p.added {
		p.appendDense(p.pendingGroup(j))
	}
}

// Hash rebuilds read only single fixed-width keys. Keep the original float
// bits until constructing the equality word, including the sign of zero.
func (d *denseGroups) keyAt(i int) Value {
	b, at := d.blocks[i/typedBatchRows], i%typedBatchRows
	if b.spans != nil {
		body := b.spans.at(i)
		if body == nil {
			return NullValue()
		}
		return hostValueOf(b.spans.binary.Host, string(body))
	}
	if b.values != nil {
		return b.values[at]
	}
	return b.key.value(at)
}

// Only replay or a result that cannot reuse the key column needs a row.
func (d *denseGroups) groupAt(i int) laneGroup {
	b := d.blocks[i/typedBatchRows]
	if b.tuples != nil {
		return laneGroup{tuple: b.tuples[i%typedBatchRows]}
	}
	return laneGroup{key: d.keyAt(i)}
}
