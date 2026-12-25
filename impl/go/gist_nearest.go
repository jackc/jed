package jed

import (
	"bytes"
	"cmp"
	"container/heap"
	"fmt"
	"math"
	"slices"
)

// HostGistOrder registers a strict immutable binary f64 operator for GiST distance ordering.
// Prepare receives the non-NULL right operand once per scan. The returned function must give
// a lower bound on the exact operator for *every* value represented by a leaf or union bound.
// A bound that could contain an error must return negative infinity. NaN or a nil callback
// means unknown and also forces descent. Exact NULL distances sort after all numeric values.
type HostGistOrder struct {
	Symbol  string
	Right   string
	Prepare func(query Value) func(bound []byte) float64
}

type gistOrderEntry struct {
	HostGistOrder
	fn int
}

func (b *EnvironmentBuilder) resolveGistOrdering(e *hostTypeEntry, g *hostGistEntry, orders []HostGistOrder) error {
	for _, o := range orders {
		right, err := b.operandSlot(o.Right)
		if err != nil {
			return err
		}
		i := b.hostOperatorIndex(o.Symbol, hostSlot{sig: hostSig(e)}, right, false)
		if i < 0 || b.operators[i].reserved {
			return newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s %s", e.name, o.Symbol, right.name()))
		}
		id := b.operators[i].fn
		f := &b.functions[id]
		if f.component != e.component {
			return newError(InsufficientPrivilege, "GiST ordering function must belong to the indexed type's component")
		}
		if !f.strict || f.variadic || f.volatility != VolatilityImmutable || !f.result.equal(scalarSig(scalarFloat64)) ||
			slices.ContainsFunc(g.ordering, func(d gistOrderEntry) bool { return d.Symbol == o.Symbol && d.fn == id }) {
			return newError(InvalidParameterValue, "GiST ordering requires a unique strict immutable f64 operator")
		}
		if o.Prepare == nil {
			return newError(InvalidParameterValue, "GiST ordering requires prepare")
		}
		o.Right = right.name()
		g.ordering = append(g.ordering, gistOrderEntry{o, id})
	}
	return nil
}

type gistNearestPlan struct {
	name     string
	k        int64
	probeArg int
	order    HostGistOrder
}

func (db *engine) ruleGistNearest(p *selectPlan, rels []scopeRel) {
	if len(rels) != 1 || rels[0].base == nil || rels[0].isAttachment() ||
		p.phys.topK == nil || *p.phys.topK == 0 || p.distinctOn != 0 || p.whereContradiction() ||
		len(p.orderExprs) != 1 || len(p.order) == 0 || p.order[0].idx != p.rels[0].colCount ||
		p.order[0].descending || p.order[0].nullsFirst || p.phys.relBounds[0] != nil ||
		(p.filter != nil && !pushdownSafe(p.filter)) {
		return
	}
	rel := rels[0]
	table := rel.catalogTable()
	if len(p.order) > 1 {
		if ok, reverse := db.orderSatisfiedByPK(table, rel.offset, p.order[1:]); !ok || reverse {
			return
		}
	}
	expr := p.orderExprs[0]
	if expr.kind != reHostFunc || !expr.hostOp || len(expr.sargs) != 2 || len(expr.hostArgs) != 2 || expr.hostOperator == nil ||
		expr.hostFn == nil || !expr.hostFn.strict || expr.hostFn.volatility != VolatilityImmutable ||
		!expr.hostFn.result.equal(scalarSig(scalarFloat64)) {
		return
	}
	for _, idx := range table.Indexes {
		if idx.Kind != indexGist || len(idx.Keys) != 1 || idx.Predicate != nil {
			continue
		}
		// Resolve against catalog names and check the stored class and expression dependencies.
		ri, err := db.resolveIndex(table, idx)
		if err != nil {
			continue
		}
		g := ri.GistOps[0].host
		if !g.usable() || len(g.ordering) == 0 || idx.Keys[0].gistType(table.Columns).Host.entry.unavailable != "" {
			continue
		}
		k := ri.Keys[0]
		key := columnMatch(rel.offset + k.Col)
		if k.Expr != nil {
			key = exprMatch(k.Expr, rel.offset)
		}
		for i, arg := range expr.sargs {
			if !key.matches(arg) || !gistNearestProbe(expr.sargs[1-i]) {
				continue
			}
			for _, o := range g.ordering {
				if i == 0 && (o.Symbol != expr.cText || o.fn != expr.index) {
					continue
				}
				if i == 1 && (o.Symbol != expr.hostOperator.commutator || o.Right != expr.hostOperator.left.name()) {
					continue
				}
				p.phys.nearest = &gistNearestPlan{name: idx.Name, k: *p.phys.topK, probeArg: 1 - i, order: o.HostGistOrder}
				p.phys.topK = nil
				return
			}
		}
	}
}

func gistNearestProbe(q *rExpr) bool {
	// An outer column is fixed for one execution, like a parameter.
	return q.kind == reOuterColumn || (rexprIsConstant(q) && nonTrapping(q))
}

type gistNearestItem struct {
	distance float64
	node     *gistNode
	ordinal  uint64 // FIFO among equally distant nodes
	key      []byte
	row      storedRow // non-nil for a rechecked result
	bytes    int64
}

// The frontier is a min-heap of unopened bounds. Winners form a max-heap capped at
// OFFSET + LIMIT, so even completely overlapping bounds retain only K rechecked rows.
type gistNearestHeap struct {
	items      []gistNearestItem
	worstFirst bool
	charge     *stateCharge
}

func compareNearest(a, b gistNearestItem) int {
	if c := floatTotalCmp(a.distance, b.distance); c != 0 {
		return c
	}
	if a.node != nil {
		if b.node == nil {
			return -1
		}
		return cmp.Compare(a.ordinal, b.ordinal)
	}
	if b.node != nil {
		return 1
	}
	return bytes.Compare(a.key, b.key)
}

func (h gistNearestHeap) Len() int { return len(h.items) }
func (h gistNearestHeap) Less(i, j int) bool {
	c := compareNearest(h.items[i], h.items[j])
	if h.worstFirst {
		return c > 0
	}
	return c < 0
}
func (h gistNearestHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *gistNearestHeap) Push(v any)   { h.items = append(h.items, v.(gistNearestItem)) }
func (h *gistNearestHeap) Pop() any {
	n := len(h.items) - 1
	v := h.items[n]
	h.items[n] = gistNearestItem{}
	h.items = h.items[:n]
	return v
}

func (db *engine) execGistNearest(p *selectPlan, env *evalEnv, m *costMeter) (emitter, error) {
	var out emitter
	start := m.Accrued
	rel := p.rels[0]
	n := p.phys.nearest
	expr := p.orderExprs[0]
	probe, err := expr.sargs[n.probeArg].evalUnmetered(nil, env, m)
	if err != nil {
		return out, err
	}
	snap := db.relationSnap(rel.db, rel.tableName)
	store := snap.store(rel.tableName)
	tree := snap.gistTreeFor(n.name)
	mask := p.relMasks[0]
	remainingOffset := int64(0)
	if p.offset != nil {
		remainingOffset = *p.offset
	}
	emit := func(row storedRow) error {
		if remainingOffset > 0 {
			remainingOffset--
			return nil
		}
		if err := m.admitRowMasked(row, mask); err != nil {
			return err
		}
		out.src = append(out.src, row)
		out.end++
		return nil
	}
	var filterCost, read, rejected int64
	qualifies := func(row storedRow) (bool, error) {
		read++
		if p.filter == nil {
			return true, nil
		}
		before := m.Accrued
		ok, e := p.filter.evalFilter(row, env, m)
		filterCost += m.Accrued - before
		if !ok {
			rejected++
		}
		return ok, e
	}

	frontier := gistNearestHeap{charge: m.stateCharge()}
	winners := gistNearestHeap{worstFirst: true, charge: m.stateCharge()}
	defer frontier.charge.releaseAll()
	defer winners.charge.releaseAll()
	var nextOrdinal uint64
	push := func(h *gistNearestHeap, item gistNearestItem) error {
		if item.node != nil {
			item.ordinal = nextOrdinal
			nextOrdinal++
		}
		if h.charge.active() {
			item.bytes = memoryEntry + int64(len(item.key))
			if item.row != nil {
				item.bytes += memRowBytesMasked(item.row, mask)
			}
			if err := h.charge.reserve(m, item.bytes); err != nil {
				return err
			}
		}
		heap.Push(h, item)
		return nil
	}
	var bound func([]byte) float64
	if probe.kind != ValNull {
		probe, _ = coerceSigArg(expr.hostArgs[n.probeArg], probe)
		bound = n.order.Prepare(probe)
	}
	if probe.kind != ValNull && tree != nil && !tree.isEmpty() {
		if err := push(&frontier, gistNearestItem{node: tree.root, distance: math.Inf(-1)}); err != nil {
			return out, err
		}
	}
	lower := func(b []gistBound) float64 {
		m.Charge(costs.OperatorEval)
		if bound != nil {
			if v := bound(b[0].hb); !math.IsNaN(v) {
				return v
			}
		}
		return math.Inf(-1)
	}
	visited := newGistProbe(m)
	defer visited.charge.releaseAll()
	for frontier.Len() > 0 {
		if int64(winners.Len()) == n.k && floatTotalCmp(frontier.items[0].distance, winners.items[0].distance) > 0 {
			break
		}
		if err := m.Step(); err != nil {
			return out, err
		}
		item := heap.Pop(&frontier).(gistNearestItem)
		frontier.charge.release(item.bytes)
		if item.node != nil {
			node, err := visited.load(item.node)
			if err != nil {
				return out, err
			}
			m.Charge(costs.PageRead)
			if !node.leaf {
				m.Charge(costs.GistDescent)
			}
			for _, child := range node.children {
				distance := math.Inf(-1)
				if len(child.bound[0].hb) != 0 {
					distance = lower(child.bound)
				}
				if err := push(&frontier, gistNearestItem{distance: distance, node: child.node}); err != nil {
					return out, err
				}
			}
			for _, leaf := range node.entries {
				if err := push(&frontier, gistNearestItem{distance: lower(leaf.bound), key: leaf.skey}); err != nil {
					return out, err
				}
			}
			if err := m.Guard(); err != nil {
				return out, err
			}
			continue
		}
		row, ok, pages, slabs, e := store.GetWithUnits(item.key, mask)
		if e != nil {
			return out, e
		}
		if !ok {
			return out, newError(DataCorrupted, "a GiST entry references a stored row")
		}
		m.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs) + costs.IndexFetch + costs.StorageRowRead)
		row, e = store.resolveColumns(row, mask)
		if e != nil {
			return out, e
		}
		if ok, e := qualifies(row); e != nil {
			return out, e
		} else if !ok {
			continue
		}
		d, e := expr.eval(row, env, m)
		if e != nil {
			return out, e
		}
		if d.kind == ValNull {
			continue
		}
		result := gistNearestItem{distance: d.f64(), key: item.key, row: row}
		if int64(winners.Len()) == n.k {
			if compareNearest(result, winners.items[0]) >= 0 {
				continue
			}
			evicted := heap.Pop(&winners).(gistNearestItem)
			winners.charge.release(evicted.bytes)
		}
		if e := push(&winners, result); e != nil {
			return out, e
		}
	}
	// Release traversal state before transferring the ordered window to the emitter.
	frontier.items = nil
	frontier.charge.releaseAll()
	visited.charge.releaseAll()
	slices.SortFunc(winners.items, compareNearest)
	for i, item := range winners.items {
		winners.charge.release(item.bytes)
		winners.items[i] = gistNearestItem{}
		if e := emit(item.row); e != nil {
			return out, e
		}
	}
	winners.items = nil

	// A GiST index omits NULL keys. A strict operator may also return NULL on non-NULL
	// inputs. Once the numeric frontier is exhausted, merge both in stable storage order.
	if out.end < *p.limit {
		pages, slabs, e := store.OverlapScanUnits(unboundedBound(), mask)
		if e != nil {
			return out, e
		}
		m.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
		e = store.ScanRange(unboundedBound(), func(_ []byte, row storedRow) (bool, error) {
			if e := m.Step(); e != nil {
				return false, e
			}
			m.Charge(costs.StorageRowRead)
			row, e := store.resolveColumns(row, mask)
			if e != nil {
				return false, e
			}
			ok, e := qualifies(row)
			if e != nil {
				return false, e
			}
			if !ok {
				return true, nil
			}
			if probe.kind != ValNull {
				v, e := expr.eval(row, env, m)
				if e != nil {
					return false, e
				}
				if v.kind != ValNull {
					return true, nil
				}
			}
			if e := emit(row); e != nil {
				return false, e
			}
			return out.end < *p.limit, nil
		})
		if e != nil {
			return out, e
		}
	}
	db.explainActual.selection(read, read-rejected)
	db.explainActual.record(selectActualRelNode(rel), m.Accrued-start-filterCost)
	if p.filter != nil {
		db.explainActual.recordParent("Filter", m.Accrued-start)
	}
	return out, m.Guard()
}
