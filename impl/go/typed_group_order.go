package jed

import (
	"math/bits"
	"slices"
	"strconv"
)

// Direct keys already live in the group relation. Additional slots are
// ordered by their occurrence in ORDER BY, including repeated expressions.
type groupSortKeys struct {
	exprs       []*rExpr
	types       []colType
	scratch     *typedRowScratch
	boundedText bool
	remaining   int64
}

// Use one program for the entire list. A scalar key can fail between
// native keys, so a mixed list takes the ordered walk from the start.
func (keys *groupSortKeys) bind(r *typedReader) *typedReader {
	if keys.boundedText {
		return nil // observe a possible spill after each survivor
	}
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
// A nonnegative position ends a partial view requiring handover.
func (keys *groupSortKeys) decorate(r *typedReader, m *costMeter, bounded bool) (*typedRelation, int, error) {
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
						return nil, -1, err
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
		last, err := keys.evalOrdered(b, &active, dst, r.env, m, poll && program == nil)
		if err != nil {
			return nil, -1, err
		}
		if last >= 0 {
			return view, k*typedBatchRows + last, nil
		}
	}
	return view, -1, nil
}

// Evaluate in group order and then key order, retaining only each key's
// result. A replay has already polled these positions in the native pass.
// Return the first row exceeding the sort budget or -1 for a complete block.
func (keys *groupSortKeys) evalOrdered(b *typedBlock, active *[4]uint64, dst []batchColumn, env *evalEnv, m *costMeter, poll bool) (int, error) {
	if keys.scratch == nil {
		touched := make([]bool, len(b.columns))
		for _, e := range keys.exprs {
			collectTouched(e, 0, touched)
		}
		s := newTypedRowScratch(touched)
		keys.scratch = &s
	}
	var text groupOrderText
	for j, w := range active {
		for live := bits.Reverse64(w); live != 0; live &= live - 1 {
			if poll {
				if err := m.PollStep(); err != nil {
					return -1, err
				}
			}
			i := 64*j + bits.TrailingZeros64(live)
			row := keys.scratch.load(b, i)
			for t, e := range keys.exprs {
				if dst[t].class == layoutVarbytes {
					span, err := text.eval(e, row, env, m)
					if err != nil {
						return -1, err
					}
					dst[t].text[i] = span
					if span == nil {
						dst[t].put(i, NullValue())
					}
					if keys.boundedText {
						// One appended expression and one sorter key.
						keys.remaining -= 2 * int64(len(span))
					}
					continue
				}
				v, err := e.eval(row, env, m)
				if err != nil {
					return -1, err
				}
				dst[t].put(i, v)
			}
			if keys.remaining < 0 {
				return i, nil
			}
		}
	}
	return -1, nil
}

// The decorated prefix fits through the previous row. Restore it without
// repeating a poll or an expression, including any direct references that
// the typed view borrowed from the original group slots.
func resumeGroupOrder(r *typedReader, view *typedRelation, last int, m *costMeter) (emitter, error) {
	own := &blockingOwner{db: r.env.exec}
	var escaped *rowSpool
	defer func() { own.closeAll(escaped) }()
	decorated := own.spool()
	width := len(r.source.types)
	for pos := 0; pos < r.source.n; pos++ {
		if !r.selectedAt(pos) {
			continue
		}
		k, i := pos/typedBatchRows, pos%typedBatchRows
		if pos > last {
			if err := decorated.pushOrderRow(r.plan, r.source.blocks[k].row(i), r.env, m); err != nil {
				return emitter{}, m.costFirst(err)
			}
			continue
		}
		cols := view.blocks[k].columns
		row := make(storedRow, width+len(r.plan.orderExprs))
		for j := range width {
			row[j] = cols[j].value(i)
		}
		next := width
		for j, e := range r.plan.orderExprs {
			if e.kind == reColumn {
				row[width+j] = row[e.index]
			} else {
				row[width+j] = cols[next].value(i)
				next++
			}
		}
		if err := decorated.push(row); err != nil {
			return emitter{}, m.costFirst(err)
		}
	}
	sorted, err := r.env.exec.sortDecorated(r.plan, decorated, m, own)
	if err != nil {
		return emitter{}, m.costFirst(err)
	}
	return emitGroupWindow(r.plan, sorted, &escaped)
}

// Share small UTF-8 keys in a block. Published spans cannot grow into
// the next key. An empty result is a present, zero-length span.
type groupOrderText struct {
	free []byte
}

func (t *groupOrderText) reserve(n int) {
	if len(t.free) < n {
		t.free = make([]byte, max(n, 16*typedBatchRows))
	}
}

func (t *groupOrderText) take(n int) []byte {
	span := t.free[:n:n]
	t.free = t.free[n:]
	return span
}

func (t *groupOrderText) store(s string) []byte {
	if len(s) == 0 || len(s) > 1024 {
		return []byte(s)
	}
	t.reserve(len(s))
	b := t.take(len(s))
	copy(b, s)
	return b
}

func (t *groupOrderText) eval(e *rExpr, row storedRow, env *evalEnv, m *costMeter) ([]byte, error) {
	if e.kind == reCast && e.operand.kind == reColumn && e.kreg == nil && e.varchar == nil && e.result.IsText() {
		v := row[e.operand.index]
		if v.kind == ValInt {
			// An int64 occupies at most twenty bytes, including the sign.
			m.Charge(costs.OperatorEval)
			t.reserve(20)
			b := strconv.AppendInt(t.free[:0], v.num, 10)
			return t.take(len(b)), nil
		}
		if v.isFloat() {
			m.Charge(costs.OperatorEval)
			return t.store(v.String()), nil
		}
	}
	v, err := e.eval(row, env, m)
	if err != nil || v.IsNull() {
		return nil, err
	}
	return t.store(v.str()), nil
}
