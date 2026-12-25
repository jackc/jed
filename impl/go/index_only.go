package jed

// Rebuild from WHERE itself. Access predicates may include derived facts.
// With distinct bare keys, a comparison can supply at most one bound term,
// so matching the conjunct count proves that there is no residual.
func (db *engine) exactAggregateBound(p *selectPlan, rel scopeRel, name string) *indexBoundPlan {
	if !p.isAgg || p.hasWindow || p.distinct || p.distinctOn != 0 || len(p.groupKeys) != 0 || len(p.groupSets) != 1 || len(p.groupingSpecs) != 0 || len(p.aggSpecs) == 0 || p.filter == nil {
		return nil
	}
	var sumColumn *int
	for _, a := range p.aggSpecs {
		if a.distinct || a.filter != nil || a.order != nil {
			return nil
		}
		if a.plan == planCountStar {
			continue
		}
		if len(p.aggSpecs) != 1 || a.plan != planSumInt || a.operand == nil || a.operand.kind != reColumn {
			return nil
		}
		c := a.operand.index
		if !rel.table.Columns[c].Type.IsInteger() {
			return nil
		}
		sumColumn = &c
	}
	for _, idx := range rel.table.Indexes {
		if idx.Name != name || idx.Predicate != nil {
			continue
		}
		cols := idx.columnOrdinals()
		if len(cols) == 0 {
			return nil
		}
		b := db.buildIndexAccessPredicate(p.filter, rel, idx, nil)
		if b == nil {
			return nil
		}
		n := len(b.eqCols)
		if len(b.rangeTerms) > 0 {
			n++
		}
		seen := make(map[int]bool, n)
		for _, c := range cols[:n] {
			if seen[c] || !rel.table.Columns[c].Type.IsInteger() {
				return nil
			}
			seen[c] = true
		}
		terms := len(b.rangeTerms)
		for _, ec := range b.eqCols {
			terms += len(ec.srcs)
		}
		if terms != len(flattenConjuncts(p.filter)) {
			return nil
		}
		b.countOnly, b.sumColumn = sumColumn == nil, sumColumn
		return b
	}
	return nil
}

// A range endpoint outside the key domain can be dropped by buildIndexBound.
// Such a superset needs the ordinary residual. Equality misses are exact.
func exactEndpoints(b *indexBoundPlan, env *evalEnv) bool {
	for _, t := range b.rangeTerms {
		if _, _, null, ok := termProbeKey(b.rangeType, nil, t.op, t.src, env.params, env.outer, nil, nil); !null && !ok {
			return false
		}
	}
	return true
}

func (db *engine) execIndexAggregate(p *selectPlan, ib *indexBoundPlan, env *evalEnv, m *costMeter) (emitter, error) {
	var count int64
	accumulate := costs.AggregateAccumulate * int64(len(p.aggSpecs))
	rel := p.rels[0]
	sum := acc{plan: planSumInt}
	if b, prefix, empty := db.buildIndexBound(ib, env.params, env.outer, nil); !empty {
		snap := db.relationSnap(rel.db, rel.tableName)
		store, table := snap.indexStore(ib.nameKey), snap.store(rel.tableName)
		src := table.leafSrc()
		fetch := int64(table.Height())*costs.PageRead + costs.IndexFetch
		visit := func(leaf *pnode, first, last int) (int, error) {
			if ib.countOnly {
				if err := m.Checkpoint(); err != nil {
					return 0, err
				}
				n := int64(last - first)
				before := (count + 31) / 32
				count += n
				m.Charge(((count+31)/32 - before) * (costs.StorageRowRead + accumulate))
				return last - first, nil
			}
			var keys keyChunk
			for i := first; i < last; i++ {
				if (i-first)%32 == 0 {
					if err := m.Checkpoint(); err != nil {
						return 0, err
					}
				}
				key := indexEntryRowKey(keys.at(leaf, i, first, last, false), prefix, ib.suffix)
				node, slot, _, err := table.rows.pointSlot(key, src)
				if err != nil {
					return 0, err
				}
				if slot < 0 {
					return 0, newError(DataCorrupted, "an index entry references a stored row")
				}
				value, err := node.colAt(slot, *ib.sumColumn)
				if err != nil {
					return 0, err
				}
				if err := sum.fold(value, m); err != nil {
					return 0, err
				}
				count++
				m.Charge(fetch + costs.StorageRowRead + accumulate)
			}
			return last - first, nil
		}
		_, nodes, err := store.rows.foldScanWithLeaf(b, store.scanSrc(), visit, nil)
		if err != nil {
			return emitter{}, err
		}
		m.Charge(costs.PageRead * int64(nodes))
	}
	if db.explainActual != nil {
		billed := count
		if ib.countOnly {
			billed = (count + 31) / 32
		}
		db.explainActual.record(selectActualRelNode(rel), m.Accrued-billed*accumulate)
		db.explainActual.recordParent("Filter", m.Accrued-billed*accumulate)
	}
	row := make(storedRow, len(p.aggSpecs))
	if ib.countOnly {
		for i := range row {
			row[i] = IntValue(count)
		}
	} else if sum.seen {
		row[0] = IntValue(sum.sumInt)
	} else {
		row[0] = NullValue()
	}
	rows := []storedRow{row}
	if err := admitAggRows(rows, m); err != nil {
		return emitter{}, err
	}
	return orderAggSyntheticRows(p, rows, env, m)
}

// A secondary key has tagged slots followed by the bare primary key.
type integerKeyPart struct {
	column int
	ty     scalarType
	order  keyOrder
	tagged bool
}

func integerCover(t *catTable, name string, mask []bool) []integerKeyPart {
	if len(mask) != len(t.Columns) || len(t.PK) == 0 {
		return nil
	}
	for _, idx := range t.Indexes {
		if idx.Name != name {
			continue
		}
		cols := idx.columnOrdinals()
		if len(cols) == 0 {
			return nil
		}
		covered := make([]bool, len(mask))
		parts := make([]integerKeyPart, 0, len(cols)+len(t.PK))
		for i, c := range append(cols, t.PK...) {
			ty := t.Columns[c].Type
			if !ty.IsInteger() {
				return nil
			}
			part := integerKeyPart{column: c, ty: ty.Scalar, tagged: i < len(cols)}
			if part.tagged {
				part.order = idx.keyOrder(i)
			}
			parts = append(parts, part)
			covered[c] = true
		}
		for c, want := range mask {
			if want && !covered[c] {
				return nil
			}
		}
		return parts
	}
	return nil
}

func decodeCoveredRow(key []byte, parts []integerKeyPart, width int) storedRow {
	row := make(storedRow, width)
	for _, p := range parts {
		if p.tagged {
			if len(key) == 0 {
				return nil
			}
			tag := key[0]
			key = key[1:]
			if tag == p.order.nullTag() {
				continue
			}
			if tag != p.order.presentTag() {
				return nil
			}
		}
		w := p.ty.WidthBytes()
		if len(key) < w {
			return nil
		}
		n := decodeInt(p.ty, key[:w])
		if p.order.Desc {
			n = ^n
		}
		row[p.column] = IntValue(n)
		key = key[w:]
	}
	if len(key) != 0 {
		return nil
	}
	return row
}

// Consume borrowed entry keys while the leaf is pinned. Admit each result
// directly into its relation buffer, with no intermediate key/row vectors.
func (db *engine) gatherIndexRows(rel planRel, ib *indexBoundPlan, env *evalEnv, m *costMeter, touched, mask, buffer []bool) ([]storedRow, error) {
	b, prefix, empty := db.buildIndexBound(ib, env.params, env.outer, nil)
	if empty {
		return nil, nil
	}
	snap := db.relationSnap(rel.db, rel.tableName)
	index, table := snap.indexStore(ib.nameKey), snap.store(rel.tableName)
	def, _ := db.lkpTableScoped(rel.db, rel.tableName)
	parts := integerCover(def, ib.nameKey, touched)
	height := table.Height()
	src := table.leafSrc()
	spillable := anySpillableMasked(table.colTypes, touched)
	m.Charge(int64(index.OverlapNodeCount(b)) * costs.PageRead)
	var out []storedRow
	err := index.ScanRange(b, func(key []byte, _ storedRow) (bool, error) {
		if err := m.Step(); err != nil {
			return false, err
		}
		pages, slabs := height, 0
		var row storedRow
		if parts != nil {
			row = decodeCoveredRow(key, parts, len(touched))
			if row == nil {
				return false, newError(DataCorrupted, "invalid covering index entry")
			}
		} else {
			var ok bool
			var err error
			rowKey := indexEntryRowKey(key, prefix, ib.suffix)
			if spillable {
				row, ok, pages, slabs, err = table.GetWithUnits(rowKey, touched)
			} else {
				row, ok, pages, _, err = table.rows.getCountedMasked(rowKey, src, touched)
			}
			if err != nil {
				return false, err
			}
			if !ok {
				return false, newError(DataCorrupted, "an index entry references a stored row")
			}
			row, err = table.resolveColumnsBuffering(row, touched, buffer)
			if err != nil {
				return false, err
			}
		}
		m.Charge(int64(pages)*costs.PageRead + int64(slabs)*costs.ValueDecompress + costs.IndexFetch + costs.StorageRowRead)
		if err := m.admitRowMasked(row, mask); err != nil {
			return false, err
		}
		out = append(out, row)
		return true, nil
	})
	return out, err
}
