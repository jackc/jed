package jed

import (
	"math/bits"
	"slices"
)

// Direct keys already live in the group relation. Additional slots are
// ordered by their occurrence in ORDER BY, including repeated expressions.
type groupSortKeys struct {
	exprs   []*rExpr
	types   []colType
	scratch *typedRowScratch
}

// Use one program for the entire list. A scalar key can fail between
// native keys, so a mixed list takes the ordered walk from the start.
func (keys *groupSortKeys) bind(r *typedReader) *typedReader {
	program := &typedReader{}
	program.nativeInputs = true
	for j, e := range keys.exprs {
		x := program.bindProjection(e, r.source.types, r.env)
		if x == nil || x.left == nil && x.branch == nil {
			return nil
		}
		class, _ := typedLayout(&keys.types[j])
		if program.batch.columns[x.slot].class != class {
			return nil
		}
		program.roots = append(program.roots, x)
		program.cost += x.cost
	}
	return program
}

// The view only lives through sorting. Each key has the same physical
// positions as the original groups, even across empty HAVING blocks.
func (keys *groupSortKeys) decorate(r *typedReader, m *costMeter, bounded bool) (*typedRelation, error) {
	src := r.source
	view := &typedRelation{n: src.n, types: append(slices.Clip(src.types), keys.types...), blocks: make([]typedBlock, len(src.blocks))}
	program := keys.bind(r)
	poll := bounded && m.cancel != nil
	for k := range src.blocks {
		b := &src.blocks[k]
		cols := make([]batchColumn, len(view.types))
		copy(cols, b.columns)
		view.blocks[k] = typedBlock{rows: b.rows, columns: cols}
		dst := cols[len(src.types):]
		var active [4]uint64
		if r.selected == nil {
			selectionWords(&active, nil, b.rows, false)
		} else {
			active = r.selected[k]
		}
		n := selectedCount(&active)
		for j := range dst {
			class, _ := typedLayout(&keys.types[j])
			if n == 0 {
				dst[j].class = class
			} else {
				dst[j].init(class)
			}
		}
		if n == 0 {
			continue
		}
		if program != nil {
			if poll {
				for range n {
					if err := m.PollStep(); err != nil {
						return nil, err
					}
				}
			}
			program.loadBlock(b)
			complete := true
			for j, x := range program.roots {
				if x.evalInto(&program.batch, &active, &dst[j]) == nil {
					complete = false
					break
				}
			}
			if complete {
				m.Charge(int64(n)*program.cost + program.batch.extra)
				continue
			}
			// No speculative cost was published. Replay only this block, with
			// clean NULL bits and the polls already accounted for.
			r.env.exec.laneTools().typed.replayed++
			for j := range dst {
				clear(dst[j].nulls[:])
			}
		}
		if err := keys.evalOrdered(b, &active, dst, r.env, m, poll && program == nil); err != nil {
			return nil, err
		}
	}
	return view, nil
}

// Evaluate in group order and then key order, retaining only each key's
// result. A replay has already polled these positions in the native pass.
func (keys *groupSortKeys) evalOrdered(b *typedBlock, active *[4]uint64, dst []batchColumn, env *evalEnv, m *costMeter, poll bool) error {
	if keys.scratch == nil {
		touched := make([]bool, len(b.columns))
		for _, e := range keys.exprs {
			collectTouched(e, 0, touched)
		}
		s := newTypedRowScratch(touched)
		keys.scratch = &s
	}
	for j, w := range active {
		for live := bits.Reverse64(w); live != 0; live &= live - 1 {
			if poll {
				if err := m.PollStep(); err != nil {
					return err
				}
			}
			i := 64*j + bits.TrailingZeros64(live)
			row := keys.scratch.load(b, i)
			for t, e := range keys.exprs {
				v, err := e.eval(row, env, m)
				if err != nil {
					return err
				}
				dst[t].put(i, v)
			}
		}
	}
	return nil
}
