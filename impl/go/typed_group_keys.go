package jed

import "math/bits"

// A packed scan owns its key inputs. Pipeline keys share the reader's
// input slots with the aggregate operands.
type packedGroupKeys struct {
	typedExpressions
	keys typedGroupKeys
}

func bindPackedGroupKeys(plan *selectPlan, types []colType, env *evalEnv) *packedGroupKeys {
	k := &packedGroupKeys{}
	k.nativeInputs = true
	if !k.keys.bind(&k.typedExpressions, plan, types, env) {
		return nil
	}
	return k
}

type typedGroupKeys struct {
	text  *groupTextProgram
	roots []*typedExpr
	cost  int64
}

// Bind in master key order. A synthetic input index addresses the
// expression list, independently of the aggregate operand slots.
func (k *typedGroupKeys) bind(program *typedExpressions, plan *selectPlan, types []colType, env *evalEnv) bool {
	for _, col := range plan.groupKeys {
		var expr *rExpr
		if col < len(types) {
			expr = &rExpr{kind: reColumn, index: col}
		} else {
			expr = plan.groupExprs[col-len(types)]
		}
		var x *typedExpr
		if groupTextExpression(expr) {
			if k.text == nil {
				k.text = &groupTextProgram{}
			}
			x = k.text.bind(program, expr, types, env)
			if x != nil {
				k.text.steps[len(k.text.steps)-1].key = true
			}
		} else {
			x = program.bindProjection(expr, types, env)
		}
		if x == nil {
			return false
		}
		k.roots = append(k.roots, x)
		k.cost += x.cost
	}
	return true
}

func (p *groupFold) initBatchIndex(k *typedGroupKeys, b *typedBatch, cols []int) {
	class := b.columns[k.roots[0].slot].class
	if len(cols) > 1 || class == layoutDecimal {
		t := &tupleGroups{cols: cols}
		t.parts = make([]tuplePart, len(cols))
		var classes [3]layoutClass
		if len(cols) <= len(classes) {
			for j, x := range k.roots {
				classes[j] = b.columns[x.slot].class
			}
			t.fixed = newFixedGroupIndex(classes[:len(cols)])
		}
		if t.fixed == nil {
			t.index = make(map[string]int)
		}
		p.tuple = t
	} else if class == layoutVarbytes {
		p.text = &textGroups{index: make(map[string]int)}
	}
}

func (k *typedGroupKeys) evaluate(b *typedBatch, active *[4]uint64, leaf *paxLeaf, first int) bool {
	if k.text != nil && !k.text.evaluate(b, active, leaf, first) {
		return false
	}
	for _, x := range k.roots {
		if x.eval(b, active) == nil {
			return false
		}
	}
	return true
}

// Both readers publish the pending representatives only after the
// complete window fits. The index is retired on a rejected probe.
func (p *groupFold) probeBatchKeys(k *typedGroupKeys, b *typedBatch, groups []laneGroup) bool {
	d := p.dense
	if t := p.tuple; t != nil {
		for j, x := range k.roots {
			t.parts[j].loadColumn(&b.columns[x.slot], b.rows)
		}
		if t.fixed != nil {
			return p.probeFixedTuple(nil, 0, len(groups))
		}
		for j, w := range d.selected {
			for mask := bits.Reverse64(w); mask != 0; mask &= mask - 1 {
				i := j*64 + bits.TrailingZeros64(mask)
				size := t.encodeBatch(i)
				p.hashCharge += size * costs.HashKey
				id, found := t.index[string(t.scratch)]
				if !found {
					// A lone decimal also uses tuple encoding, but needs
					// only the ordinary single-key representative.
					keys := d.pending[p.added : p.added+1]
					if len(k.roots) > 1 {
						keys = make([]Value, len(k.roots))
					}
					for j, x := range k.roots {
						keys[j] = b.columns[x.slot].value(i)
					}
					id = len(groups) + p.added
					t.index[string(t.scratch)] = id
					t.pending[p.added] = keys
					p.added++
					p.keyBytes += size
				}
				d.ids[i] = id
			}
		}
		return true
	}
	key := &b.columns[k.roots[0].slot]
	if p.text != nil {
		for j, w := range d.selected {
			for mask := bits.Reverse64(w); mask != 0; mask &= mask - 1 {
				i := j*64 + bits.TrailingZeros64(mask)
				group := p.internText(key.text[i], len(groups))
				d.ids[i] = group.id - 1
				p.hashCharge += int64(group.size) * costs.HashKey
			}
		}
		return true
	}
	var words [typedBatchRows]uint64
	key.groupWords(b.rows, &words)
	return assignGroupOrdinals(p, key.nulls[:], 0, 8, groups, words[:b.rows], func(i int, _ uint64) (Value, error) {
		return key.value(i), nil
	})
}
