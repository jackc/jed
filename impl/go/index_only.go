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
		if sumColumn != nil || a.plan != planSumInt && a.plan != planSumDecimal || a.operand == nil || a.operand.kind != reColumn {
			return nil
		}
		c := a.operand.index
		if c >= len(rel.table.Columns) || !rel.table.Columns[c].Type.IsInteger() {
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
			key := rel.table.Columns[c]
			text := sumColumn != nil && key.Type.IsText() && key.Collation == ""
			if seen[c] || !key.Type.IsInteger() && !text {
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

// When the PK has a fixed width, its suffix can be located without
// walking every variable-width slot of the secondary key.
func (ib *indexBoundPlan) gatherKey(entry []byte, prefix, width int) []byte {
	if width > 0 && len(entry) >= prefix+len(ib.suffix)+width {
		return entry[len(entry)-width:]
	}
	return indexEntryRowKey(entry, prefix, ib.suffix)
}

// Reuse a previous leaf only after an exact key match, within a single
// index walk on one snapshot. Every entry pays the logical descent.
func (m *pMap) indexSlots(src leafSource) func([]byte) (*pnode, int, error) {
	var prev *pnode
	var misses uint8
	return func(key []byte) (*pnode, int, error) {
		// After two misses wait for the next 32-entry window before
		// probing again. Scattered keys rarely reuse a leaf.
		if misses < 2 && prev != nil {
			if i, ok := prev.search(key); ok {
				misses = 0
				return prev, i, nil
			}
		}
		misses = (misses + 1) % 32
		n, i, _, err := m.pointSlot(key, src)
		if err != nil {
			return nil, 0, err
		}
		if i < 0 {
			return nil, 0, newError(DataCorrupted, "an index entry references a stored row")
		}
		prev = n
		return n, i, nil
	}
}

func (db *engine) execIndexAggregate(p *selectPlan, ib *indexBoundPlan, env *evalEnv, m *costMeter) (emitter, error) {
	var count int64
	accumulate := costs.AggregateAccumulate * int64(len(p.aggSpecs))
	rel := p.rels[0]
	var sum acc
	var extra int64
	for _, a := range p.aggSpecs {
		if a.plan != planCountStar {
			sum.plan = a.plan
		}
	}
	if b, prefix, empty := db.buildIndexBound(ib, env.params, env.outer, nil); !empty {
		snap := db.relationSnap(rel.db, rel.tableName)
		store, table := snap.indexStore(ib.nameKey), snap.store(rel.tableName)
		locate := table.rows.indexSlots(table.leafSrc())
		width := table.shape.keyLen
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
				entry := keys.at(leaf, i, first, last, false)
				key := ib.gatherKey(entry, prefix, width)
				node, slot, err := locate(key)
				if err != nil {
					return 0, err
				}
				value, err := node.colAt(slot, *ib.sumColumn)
				if err != nil {
					return 0, err
				}
				if sum.plan == planSumDecimal && !value.IsNull() {
					// Even MaxInt64 rows of i64 fit the 128-bit coefficient.
					neg, mag := signedWords(value.num).signedMagnitude()
					work := costs.DecimalWork * (decGroups(max(mag.digits(), sum.sumDec.precision())) - 1)
					if !sum.sumDec.addSmall(mag, neg, 0) {
						return 0, newError(NumericValueOutOfRange, "integer sum overflow")
					}
					sum.seen = true
					extra += work
					m.Charge(work)
				} else if err := sum.fold(value, m); err != nil {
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
		db.explainActual.selection(count, count)
		billed := count
		if ib.countOnly {
			billed = (count + 31) / 32
		}
		scan := max(0, m.Accrued-billed*accumulate-extra)
		db.explainActual.record(selectActualRelNode(rel), scan)
		db.explainActual.recordParent("Filter", scan)
	}
	row := make(storedRow, len(p.aggSpecs))
	for i, a := range p.aggSpecs {
		if a.plan == planCountStar {
			row[i] = IntValue(count)
		} else {
			value, err := sum.finalize(m)
			if err != nil {
				return emitter{}, err
			}
			row[i] = value
		}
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

func decodeCoveredRow(key []byte, parts []integerKeyPart, touched []bool, row storedRow) storedRow {
	for _, p := range parts {
		if p.tagged {
			if len(key) == 0 {
				return nil
			}
			tag := key[0]
			key = key[1:]
			if tag == p.order.nullTag() {
				row[p.column] = NullValue()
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
		if touched[p.column] {
			n := decodeInt(p.ty, key[:w])
			if p.order.Desc {
				n = ^n
			}
			row[p.column] = IntValue(n)
		}
		key = key[w:]
	}
	if len(key) != 0 {
		return nil
	}
	return row
}

// Consume borrowed entry keys while the leaf is pinned. Only the seek sees
// the sibling row. The pushed predicate reads relation-local column offsets.
func (db *engine) gatherIndexRows(plan *selectPlan, ri int, ib *indexBoundPlan, left storedRow, env *evalEnv, m *costMeter, buffer []bool, emit func(storedRow) error) error {
	b, prefix, empty := db.buildIndexBound(ib, env.params, env.outer, left)
	if empty {
		return nil
	}
	rel, touched := plan.rels[ri], plan.relMasks[ri]
	_, pushed := plan.pushedFilter(ri)
	snap := db.relationSnap(rel.db, rel.tableName)
	index, table := snap.indexStore(ib.nameKey), snap.store(rel.tableName)
	def, _ := db.lkpTableScoped(rel.db, rel.tableName)
	parts := integerCover(def, ib.nameKey, touched)
	height := table.Height()
	locate := table.rows.indexSlots(table.leafSrc())
	unitCols := spillUnitCols(table.colTypes, touched)
	m.Charge(int64(index.OverlapNodeCount(b)) * costs.PageRead)
	var rejected int64
	var scratch storedRow
	direct := len(plan.rels) > 1 && buffer == nil
	err := index.ScanRange(b, func(key []byte, _ storedRow) (bool, error) {
		if err := m.Step(); err != nil {
			return false, err
		}
		pages, slabs := height, 0
		if (parts != nil || direct) && scratch == nil {
			scratch = make(storedRow, len(touched))
		}
		row := scratch
		if parts != nil {
			row = decodeCoveredRow(key, parts, touched, row)
			if row == nil {
				return false, newError(DataCorrupted, "invalid covering index entry")
			}
		} else {
			rowKey := ib.gatherKey(key, prefix, table.shape.keyLen)
			node, slot, err := locate(rowKey)
			if err != nil {
				return false, err
			}
			if len(unitCols) != 0 {
				external, decompress := node.recordScanUnitsCols(slot, unitCols, table.colTypes, table.cap, touched)
				pages += external
				slabs = decompress
			}
			if direct {
				// Decode touched bodies straight into a private row. A rejected
				// row donates its allocation to the next hit of this interval.
				for c, want := range touched {
					if want {
						row[c], err = node.colAtResolved(slot, c)
						if err != nil {
							return false, err
						}
					}
				}
			} else {
				row, err = node.maskedRowAt(slot, touched)
				if err != nil {
					return false, err
				}
				row, err = table.resolveColumnsBuffering(row, touched, buffer)
				if err != nil {
					return false, err
				}
			}
		}
		m.Charge(int64(pages)*costs.PageRead + int64(slabs)*costs.ValueDecompress + costs.IndexFetch + costs.StorageRowRead)
		if pushed != nil {
			keep, err := pushed.evalFilter(row, env, m)
			if err != nil {
				return false, err
			}
			if !keep {
				rejected++
				return true, nil
			}
		}
		scratch = nil
		err := emit(row)
		return err == nil, err
	})
	db.explainActual.rejected(ri, rejected)
	return err
}
