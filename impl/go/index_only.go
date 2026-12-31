package jed

import "unicode/utf8"

// Rebuild from WHERE itself. Access predicates may include derived facts.
// With distinct bare keys, a comparison can supply at most one bound term,
// so matching the conjunct count proves that there is no residual.
func (db *engine) exactAggregateBound(p *selectPlan, rel scopeRel, name string) *indexBoundPlan {
	if !p.isAgg || p.hasWindow || p.distinct || p.distinctOn != 0 || len(p.groupKeys) != 0 || len(p.groupSets) != 1 || len(p.groupingSpecs) != 0 || len(p.aggSpecs) == 0 || p.filter == nil {
		return nil
	}
	var foldColumn *int
	for _, a := range p.aggSpecs {
		if a.distinct || a.filter != nil || a.order != nil {
			return nil
		}
		switch a.plan {
		case planCountStar:
			continue
		case planMin, planMax, planCount, planSumInt, planSumDecimal:
		default:
			return nil
		}
		if a.operand == nil || a.operand.kind != reColumn {
			return nil
		}
		c := a.operand.index
		if c >= len(rel.table.Columns) || !rel.table.Columns[c].Type.IsInteger() || foldColumn != nil && *foldColumn != c {
			return nil
		}
		if foldColumn == nil {
			foldColumn = &c
		}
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
			text := foldColumn != nil && key.Type.IsText() && key.Collation == ""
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
		b.countOnly, b.foldColumn = foldColumn == nil, foldColumn
		// Schema and the touched mask belong to this plan. The same
		// layout proves coverage for pricing and decodes every binding.
		if foldColumn != nil {
			if parts := integerCover(rel.table, name, p.relMasks[0]); parts != nil {
				operand := bindCoveredOperand(parts, n, *foldColumn)
				b.foldOperand = &operand
			}
		}
		return b
	}
	return nil
}

// A range endpoint with no key in the domain can be dropped by buildIndexBound.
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

// When the complete fixed-width storage key falls in the unshared
// tail, borrow it without rebuilding the leading indexed value.
func (ib *indexBoundPlan) packedRowKey(leaf *pnode, i, prefix, width int) []byte {
	if width > 0 && leaf.packed != nil {
		d := leaf.packed.dirs
		tail := d.suffix(i)
		if len(tail) >= width && len(tail)+len(d.keyPrefix) >= prefix+len(ib.suffix)+width {
			return tail[len(tail)-width:]
		}
	}
	return nil
}

// Reuse a previous leaf only after an exact key match, within one
// snapshot. Every entry pays the logical descent.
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

// Nearby primary keys can be interleaved in secondary order. A hint
// predicts a dense slot from the low key bytes. Verify the entire key
// before using it, including for sparse and composite storage keys.
type indexLeafHint struct {
	leaf *pnode
	base int
}

func (t *tableStore) integerIndexSlots(width int) func([]byte) (*pnode, int, error) {
	locate := t.rows.indexSlots(t.leafSrc())
	if width < 2 || t.paging == nil {
		return locate
	}
	const hints = 128
	maxBytes := t.paging.capacity() / 16 / hints
	if maxBytes < int(t.paging.pgr.pageSize) {
		return locate
	}
	var recent [hints]indexLeafHint
	misses := 0
	return func(key []byte) (*pnode, int, error) {
		if misses >= 64 || len(key) != width {
			return locate(key)
		}
		word := int(key[width-2])<<8 | int(key[width-1])
		h := &recent[(word>>5)&(hints-1)]
		if n := h.leaf; n != nil {
			at := word - h.base
			if uint(at) < uint(n.keyLen()) && n.compareKeyAt(at, key) == 0 {
				misses = 0
				return n, at, nil
			}
		}
		misses++
		n, i, err := locate(key)
		if err == nil && n.packed != nil && n.packed.held <= maxBytes {
			h.leaf, h.base = n, word-i
		}
		return n, i, err
	}
}

// A bare integer fold needs only the null bit and the sign-unbiased slot.
// The fallback includes a writer's private rows in a partially edited leaf.
func (n *pnode) indexInteger(i, c int) (int64, bool) {
	p, at := n.stored(i)
	return n.storedInteger(p, at, c, nil)
}

// An exact table lookup already has the complete key. Read elided
// components from it instead of reconstructing a compressed key per
// column. A scan without a key still uses the ordinary slot decoder.
func (n *pnode) storedInteger(p *packedLeaf, at, c int, key []byte) (int64, bool) {
	if p != nil {
		d := p.dirs
		r := &d.regions[c]
		var word uint64
		if r.elided && key != nil {
			start := int(r.keyAt)
			word = beUint(key[start : start+r.width])
		} else if d.isNull(c, at) {
			return 0, false
		} else {
			word = d.fixedU64(r, at)
		}
		shift := uint(64 - 8*r.width)
		return (int64(word<<shift) ^ (-1 << 63)) >> shift, true
	}
	v := n.vals[at][c]
	return v.num, !v.IsNull()
}

// Primary probes and secondary fetches consume the same physical slots.
// Payloads have already been staged for admission. Integer layouts can
// transfer their words directly, including registered integer carriers.
func (n *pnode) gatherFixed(slot int, key []byte, touched []bool, cols []batchColumn, at int) error {
	p, physical := n.stored(slot)
	for j, want := range touched {
		if !want {
			continue
		}
		c := &cols[j]
		switch c.class {
		case layoutVarbytes, layoutDecimal:
			continue
		case layoutInt16, layoutInt32, layoutInt64:
			word, present := n.storedInteger(p, physical, j, key)
			if !present {
				c.nulls[at/8] |= 0x80 >> (at % 8)
			} else if c.class == layoutInt16 {
				c.i16[at] = int16(word)
			} else if c.class == layoutInt32 {
				c.i32[at] = int32(word)
			} else {
				c.i64[at] = word
			}
		default:
			v, err := n.colAtResolved(slot, j)
			if err != nil {
				return err
			}
			c.put(at, v)
		}
	}
	return nil
}

// All non-star arguments name the same integer column. Keep one transition
// per requested operation, even if HAVING repeats an aggregate.
type indexIntegerFold struct {
	wantMin, wantMax bool
	present, lo, hi  int64
	sum              acc
	decimalUnit      int64
}

func (f *indexIntegerFold) add(x int64) (int64, error) {
	if f.wantMin && (f.present == 0 || x < f.lo) {
		f.lo = x
	}
	if f.wantMax && (f.present == 0 || x > f.hi) {
		f.hi = x
	}
	f.present++
	switch f.sum.plan {
	case planSumDecimal:
		groups, _ := f.sum.sumDec.addInteger(x)
		return groups * f.decimalUnit, nil
	case planSumInt:
		total := f.sum.sumInt + x
		if x > 0 && total < f.sum.sumInt || x < 0 && total > f.sum.sumInt {
			return 0, overflowErr(scalarInt64)
		}
		f.sum.sumInt = total
	}
	return 0, nil
}

func (db *engine) execIndexAggregate(p *selectPlan, ib *indexBoundPlan, env *evalEnv, m *costMeter) (emitter, error) {
	var count, extra int64
	accumulate := costs.AggregateAccumulate * int64(len(p.aggSpecs))
	rel := p.rels[0]
	var fold indexIntegerFold
	for _, a := range p.aggSpecs {
		switch a.plan {
		case planMin:
			fold.wantMin = true
		case planMax:
			fold.wantMax = true
		case planSumInt, planSumDecimal:
			fold.sum.plan = a.plan
			if a.plan == planSumDecimal {
				fold.decimalUnit += costs.DecimalWork
			}
		}
	}
	operand := ib.foldOperand
	if b, prefix, empty := db.buildIndexBound(ib, env.params, env.outer, nil); !empty {
		snap := db.relationSnap(rel.db, rel.tableName)
		store := snap.indexStore(ib.nameKey)
		read := costs.IndexCover
		var width int
		var locate func([]byte) (*pnode, int, error)
		if !ib.countOnly && operand == nil {
			table := snap.store(rel.tableName)
			width = table.shape.keyLen
			locate = table.integerIndexSlots(width)
			read = int64(table.Height())*costs.PageRead + costs.IndexFetch
		}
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
			c := *ib.foldColumn
			unit := read + costs.StorageRowRead + accumulate
			for start := first; start < last; start += 32 {
				if err := m.Checkpoint(); err != nil {
					return 0, err
				}
				stop := min(start+32, last)
				var work int64
				for i := start; i < stop; i++ {
					var x int64
					var present bool
					var err error
					if operand != nil {
						x, present, err = operand.read(leaf, i)
					} else {
						key := ib.packedRowKey(leaf, i, prefix, width)
						if key == nil {
							key = ib.gatherKey(keys.at(leaf, i, first, last, false), prefix, width)
						}
						var node *pnode
						var slot int
						node, slot, err = locate(key)
						if err == nil {
							x, present = node.indexInteger(slot, c)
						}
					}
					if present {
						var delta int64
						delta, err = fold.add(x)
						work += delta
					}
					if err != nil {
						m.Charge(int64(i-start)*unit + work)
						return 0, err
					}
				}
				extra += work
				hits := int64(stop - start)
				count += hits
				m.Charge(hits*unit + work)
			}
			return last - first, nil
		}
		_, nodes, err := store.rows.foldScanWithLeaf(b, store.integerFoldSrc(nil), visit, nil)
		if err != nil {
			return emitter{}, err
		}
		m.Charge(costs.PageRead * int64(nodes))
	}
	if ib.countOnly {
		db.paths.add("scan/covering", count, 0, 0)
	} else if operand != nil {
		db.paths.add("scan/covering", count, 0, -1)
	} else {
		db.paths.add("scan/index", count, 0, -1)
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
	sum := NullValue()
	if fold.present > 0 && (fold.sum.plan == planSumInt || fold.sum.plan == planSumDecimal) {
		fold.sum.seen = true
		value, err := fold.sum.finalize(m)
		if err != nil {
			return emitter{}, err
		}
		sum = value
	}
	for i, a := range p.aggSpecs {
		switch a.plan {
		case planCountStar:
			row[i] = IntValue(count)
		case planCount:
			row[i] = IntValue(fold.present)
		case planMin, planMax:
			if fold.present == 0 {
				row[i] = NullValue()
			} else if a.plan == planMin {
				row[i] = IntValue(fold.lo)
			} else {
				row[i] = IntValue(fold.hi)
			}
		case planSumInt, planSumDecimal:
			row[i] = sum
		}
	}
	rows := []storedRow{row}
	if err := admitAggRows(rows, m); err != nil {
		return emitter{}, err
	}
	return orderAggSyntheticRows(p, rows, env, m)
}

// A secondary key has tagged slots followed by the bare primary key.
type indexEndpoint struct {
	reverse bool
	width   int // all indexed slots are present, excluding the storage key
	parts   []integerKeyPart
}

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

// split reads one tagged index or bare primary-key part. A nil body
// on a valid entry denotes SQL NULL.
func (p integerKeyPart) split(key []byte) (body, rest []byte, valid bool) {
	if p.tagged {
		if len(key) == 0 {
			return nil, nil, false
		}
		tag := key[0]
		key = key[1:]
		if tag == p.order.nullTag() {
			return nil, key, true
		}
		if tag != p.order.presentTag() {
			return nil, nil, false
		}
	}
	w := p.ty.WidthBytes()
	if len(key) < w {
		return nil, nil, false
	}
	return key[:w], key[w:], true
}

func (p integerKeyPart) integer(body []byte) int64 {
	n := decodeInt(p.ty, body)
	if p.order.Desc {
		n = ^n
	}
	return n
}

// An exact interval fixes the leading present slots. Only the remaining
// tagged slots have variable lengths. A PK operand always has a fixed
// offset within the bare suffix, even after a run of NULLs.
type coveredOperand struct {
	fixedBytes, pkBytes int
	nullable            []integerKeyPart
	offset, width       int // relative to the PK for a bare part, -1 until a nullable part is found
	part                integerKeyPart
}

func bindCoveredOperand(parts []integerKeyPart, fixed, col int) coveredOperand {
	var o coveredOperand
	end := fixed
	for i, p := range parts {
		w := p.ty.WidthBytes()
		at := -1
		switch {
		case i < fixed:
			at = o.fixedBytes + 1
			o.fixedBytes += 1 + w
		case p.tagged:
			end++
		default:
			at = o.pkBytes
			o.pkBytes += w
		}
		if p.column == col {
			o.part, o.offset, o.width = p, at, w
		}
	}
	o.nullable = parts[fixed:end]
	return o
}

func (o *coveredOperand) read(leaf *pnode, i int) (int64, bool, error) {
	var head, tail []byte
	if page, slot := leaf.stored(i); page != nil {
		head, tail = page.dirs.keyPrefix, page.dirs.suffix(slot)
	} else {
		tail = leaf.keys[slot]
	}
	end := len(head) + len(tail) - o.pkBytes
	cursor, at := o.fixedBytes, o.offset
	for _, p := range o.nullable {
		if cursor >= end {
			return 0, false, newError(DataCorrupted, "invalid covering index entry")
		}
		var tag byte
		if cursor < len(head) {
			tag = head[cursor]
		} else {
			tag = tail[cursor-len(head)]
		}
		cursor++
		if tag == p.order.nullTag() {
			continue
		}
		if tag != p.order.presentTag() {
			return 0, false, newError(DataCorrupted, "invalid covering index entry")
		}
		if o.offset < 0 && p.column == o.part.column {
			at = cursor
		}
		cursor += p.ty.WidthBytes()
	}
	if cursor != end {
		return 0, false, newError(DataCorrupted, "invalid covering index entry")
	}
	if at < 0 {
		return 0, false, nil
	}
	if !o.part.tagged {
		at += end
	}
	// A leaf may share any number of leading bytes, including a prefix
	// ending inside this integer. Join just those bits in a register.
	var word uint64
	switch {
	case at >= len(head):
		word = beUintN(tail[at-len(head):], o.width)
	case at+o.width <= len(head):
		word = beUintN(head[at:], o.width)
	default:
		n := at + o.width - len(head)
		word = beUint(head[at:])<<(8*n) | beUintN(tail, n)
	}
	value := int64(word - (uint64(1) << (8*o.width - 1)))
	if o.part.order.Desc {
		value = ^value
	}
	return value, true, nil
}

func decodeCoveredRow(key []byte, parts []integerKeyPart, touched []bool, row storedRow) storedRow {
	if !decodeCovered(key, parts, touched, row, nil, 0) {
		return nil
	}
	return row
}

// Split each component once, writing either into a row or directly
// into the selected position of its destination column.
func decodeCovered(key []byte, parts []integerKeyPart, touched []bool, row storedRow, cols []batchColumn, at int) bool {
	for _, p := range parts {
		body, rest, valid := p.split(key)
		if !valid {
			return false
		}
		if touched[p.column] {
			v := NullValue()
			if body != nil {
				v = IntValue(p.integer(body))
			}
			if cols != nil {
				cols[p.column].put(at, v)
			} else {
				row[p.column] = v
			}
		}
		key = rest
	}
	return len(key) == 0
}

// Endpoints and the dedicated exact reduction keep their own readers.
func (p *selectPlan) aggregateRange() *indexBoundPlan {
	if !p.isAgg || len(p.rels) != 1 || len(p.phys.relBounds) != 1 || p.whereContradiction() ||
		len(p.phys.relINLBounds) != 0 && p.phys.relINLBounds[0] != nil {
		return nil
	}
	sb := p.phys.relBounds[0]
	if sb == nil || sb.index == nil || sb.index.endpoint != nil {
		return nil
	}
	return sb.index
}

type indexColumns struct {
	gather  indexGather
	spool   *rowSpool
	eager   *stateCharge
	width   int64
	first   []batchColumn // reusable first block for successive inner probes
	payload []indexPayload
	filter  *indexSelection
}

// A range driver and a sibling lookup differ only in who supplied the
// seek values. Bind their hit columns and local predicate identically.
func (dst *indexColumns) bind(p *selectPlan, ordinal int, env *evalEnv, types []colType, spool *rowSpool, reader *typedReader) bool {
	if _, pushed := p.pushedFilter(ordinal); pushed != nil {
		x := &indexSelection{env: env, expr: pushed}
		x.nativeInputs, x.borrowInputs = true, true
		x.on = x.predicate(pushed, types, p.relMasks[ordinal], env, true, &x.bound)
		if x.on == nil {
			return false
		}
		dst.filter = x
	}
	spool.startTyped(reader, types)
	dst.spool, dst.width = spool, reader.source.rowBytes()
	return true
}

// Wait until the complete chain has bound before reserving probe blocks.
func (dst *indexColumns) initColumns(storage *columnBuffers) bool {
	types := dst.spool.native.source.types
	if dst.first == nil {
		dst.first = make([]batchColumn, len(types))
		if !initBlockColumns(dst.first, types, true, storage) {
			return false
		}
	}
	for j, col := range dst.first {
		if col.class == layoutVarbytes || col.class == layoutDecimal {
			dst.payload = append(dst.payload, indexPayload{column: j, variable: col.class == layoutVarbytes})
		}
		if col.class == layoutVarbytes && col.text == nil {
			dst.first[j].text = storage.textHeaders()
		}
	}
	if x := dst.filter; x != nil {
		for j := range dst.payload {
			p := &dst.payload[j]
			x.staged[p.column] = p
		}
		if test := x.on.bytes; test != nil && test.atom.col >= 0 && x.staged[test.atom.col] != nil {
			x.literal = x.staged[test.atom.col]
			return true
		}
		x.mask = make([]bool, len(types))
		x.input = typedBlock{rows: 1, columns: make([]batchColumn, len(types))}
		for _, in := range x.inputs {
			j := in.column
			if !initBlockColumns(x.input.columns[j:j+1], types[j:j+1], false, storage) {
				return false
			}
			x.mask[j] = true
		}
	}
	return true
}

// A pushed lookup test precedes admission and ON. Only gather the
// predicate inputs. Variable values already resolved to measure the
// hit are reused for accepted rows and for a possible spill.
type indexSelection struct {
	typedMatches
	staged  [maxTypedSlots]*indexPayload
	literal *indexPayload
	mask    []bool
	env     *evalEnv
	expr    *rExpr
}

func (dst *indexColumns) testHit(node *pnode, slot int, key []byte, parts []integerKeyPart, m *costMeter) (bool, error) {
	keep, err := dst.filter.test(node, slot, key, parts, m)
	// A filter borrows the page only during evaluation. The admitting
	// path still needs the staged payload, including for a spill.
	for j := range dst.payload {
		p := &dst.payload[j]
		if !keep {
			p.value, p.span = Value{}, nil
		}
		if cols := dst.filter.input.columns; cols != nil && cols[p.column].text != nil {
			cols[p.column].text[0] = nil
		}
	}
	return keep, err
}

func (x *indexSelection) test(node *pnode, slot int, key []byte, parts []integerKeyPart, m *costMeter) (bool, error) {
	if err := m.Guard(); err != nil {
		return false, err
	}
	// The leaf test already accepts a span. Compare a single byte
	// operand in place, avoiding a copy of every rejected body.
	if p := x.literal; p != nil {
		data := p.span
		if data == nil && !p.value.IsNull() {
			data = []byte(p.value.str())
		}
		result := x.on.bytes.compare(data, data == nil)
		m.Charge(x.on.charge + result.extra)
		x.env.exec.paths.add("filter/typed", 1, 0, -1)
		return result.yes, nil
	}
	for _, in := range x.inputs {
		x.input.columns[in.column].nulls[0] = 0
	}
	if parts != nil {
		if !decodeCovered(key, parts, x.mask, nil, x.input.columns, 0) {
			return false, newError(DataCorrupted, "invalid covering index entry")
		}
	} else {
		for _, in := range x.inputs {
			j := in.column
			c := &x.input.columns[j]
			if p := x.staged[j]; p != nil {
				if p.span != nil {
					c.text[0] = p.span
				} else {
					c.put(0, p.value)
				}
			} else {
				v, err := node.colAtResolved(slot, j)
				if err != nil {
					return false, err
				}
				c.put(0, v)
			}
		}
	}
	keep, units, ok := x.selection()
	if !ok {
		x.env.exec.paths.add("fallback/filter", 1, 0, 0)
		x.env.exec.paths.add("filter/row", 1, 1, -1)
		row := make(storedRow, len(x.mask))
		for _, in := range x.inputs {
			row[in.column] = x.input.columns[in.column].value(0)
		}
		return x.expr.evalFilter(row, x.env, m)
	}
	m.Charge(units)
	x.env.exec.paths.add("filter/typed", 1, 0, -1)
	return keep[0] != 0, nil
}

// A fetched probe must know the actual logical width before admitting
// the hit. Stage only the variable columns. Fixed slots still go straight
// from the leaf to the block and a covering probe has no payload.
type indexPayload struct {
	column   int
	variable bool
	span     []byte
	value    Value
}

// Borrow just through the predicate and admission. A kept hit copies
// the body once to its relation. A present empty body is non-nil.
// Fixed typmods, deferred bodies and malformed spans use the decoder.
func (n *pnode) inlineProbeBody(i, c int) []byte {
	pk, at := n.stored(i)
	if pk == nil || pk.dirs.regions[c].width != 0 {
		return nil
	}
	if lazy := pk.dirs.regions[c].lazy; lazy != nil {
		if _, _, raw := lazy.peek(at); raw {
			return nil
		}
	}
	span, present := pk.valueSpan(c, at, nil)
	if !present {
		return nil
	}
	body, ok := inlineStringPayload(span)
	if !ok || pk.colTypes[c].Host == nil && !utf8.Valid(body) {
		return nil
	}
	return body
}

func (dst *indexColumns) stagePayload(node *pnode, slot int) (int64, error) {
	var size int64
	for j := range dst.payload {
		p := &dst.payload[j]
		if p.variable {
			p.span = node.inlineProbeBody(slot, p.column)
			if p.span != nil {
				size += int64(len(p.span))
				continue
			}
		}
		v, err := node.colAtResolved(slot, p.column)
		if err != nil {
			return 0, err
		}
		p.value = v
		size += memPayloadBytes(v)
	}
	return size, nil
}

func (dst *indexColumns) storePayload(cols []batchColumn, at int) {
	for j := range dst.payload {
		p := &dst.payload[j]
		r := dst.spool.native.source
		if p.span != nil {
			r.text.store(&cols[p.column], at, p.span)
			p.span = nil
		} else {
			r.put(&cols[p.column], at, p.value)
		}
		p.value = Value{}
	}
}

// A rejected admission can already have resolved large bodies. Use
// those same values for the spill row, including a present empty body.
func (n *pnode) fetchedRow(slot int, touched []bool, row storedRow, payload []indexPayload) error {
	for c, want := range touched {
		if !want {
			continue
		}
		if len(payload) != 0 && payload[0].column == c {
			p := &payload[0]
			if p.span != nil {
				pk, _ := n.stored(slot)
				v, err := valueFromPayload(pk.colTypes[c], p.span)
				if err != nil {
					return err
				}
				row[c] = v
				p.span = nil
			} else {
				row[c] = p.value
			}
			p.value = Value{}
			payload = payload[1:]
			continue
		}
		v, err := n.colAtResolved(slot, c)
		if err != nil {
			return err
		}
		row[c] = v
	}
	return nil
}

func (dst *indexColumns) appendSlot() ([]batchColumn, int) {
	r := dst.spool.native.source
	if r.n != 0 || dst.first == nil {
		return r.appendSlot()
	}
	for j := range dst.first {
		if r.types[j].Scalar != scalarNone {
			clear(dst.first[j].nulls[:])
		}
	}
	r.blocks = append(r.blocks, typedBlock{rows: 1, columns: dst.first})
	r.n++
	return dst.first, 0
}

// Index hits form a sealed input in index order. Keep the eager scan's
// row debit until the last hit, even if the physical spool spills early.
// A resident spool then takes ownership of that same charge.
func (db *engine) typedIndexRange(p *selectPlan, ib *indexBoundPlan, env *evalEnv, m *costMeter) (*rowSpool, error) {
	rel := &p.rels[0]
	if rel.srf != nil || rel.lateral || rel.derived != nil || rel.cte != nil || p.hasWindow || p.distinct ||
		db.laneTools().relationsOff || !typedConsumerShape(p, env, m) || !m.canBatchCosts() && !db.meteredRelationReader(p, env) {
		return nil, nil
	}
	if _, pushed := p.pushedFilter(0); pushed != nil {
		return nil, nil
	}
	t := db.lkpStoreScoped(rel.db, rel.tableName)
	mask := p.relMasks[0]
	if t == nil || len(t.colTypes) > maxTypedSlots || len(t.colTypes) != len(mask) {
		return nil, nil
	}
	types := make([]colType, len(t.colTypes))
	for j, want := range mask {
		if !want {
			types[j].Scalar = scalarNone
			continue
		}
		if !leafIntegerLayout(&t.colTypes[j]) {
			return nil, nil
		}
		types[j] = t.colTypes[j]
	}
	r := bindTypedReader(p, env, types)
	if r == nil || r.needsOrderedFilter(p.postJoinFilter()) {
		return nil, nil
	}
	out := newRowSpool(db)
	out.startTyped(r, types)
	dst := &indexColumns{spool: out, eager: out.charge, width: r.source.rowBytes()}
	out.charge = nil // the eager owner covers the entire scan
	emit := func(row storedRow) error { return out.push(topKPruneUntouched(row, mask)) }
	err := db.gatherIndex(p, 0, ib, nil, env, m, nil, emit, dst)
	out.charge = dst.eager
	if err != nil {
		out.close()
		return nil, err
	}
	if out.file != nil {
		out.charge.releaseAll()
	}
	db.explainActual.scan(0, out.count, out.count)
	return out, nil
}

// Share the slot lookup and logical descent charge between gathers and
// ordered scans. A packed leaf supplies external value charges from its
// tags without constructing values for untouched columns.
type indexTableLookup struct {
	table   *tableStore
	touched []bool
	spill   []int
	locate  func([]byte) (*pnode, int, error)
	base    int64
}

func (t *tableStore) indexLookup(touched []bool) indexTableLookup {
	return indexTableLookup{
		table: t, touched: touched, spill: spillUnitCols(t.colTypes, touched),
		locate: t.rows.indexSlots(t.leafSrc()),
		base:   int64(t.Height())*costs.PageRead + costs.IndexFetch,
	}
}

func (l *indexTableLookup) hit(key []byte) (*pnode, int, int64, error) {
	n, i, err := l.locate(key)
	if err != nil {
		return nil, 0, 0, err
	}
	cost := l.base
	if len(l.spill) > 0 {
		pages, slabs := n.recordScanUnitsCols(i, l.spill, l.table.colTypes, l.table.cap, l.touched)
		cost += int64(pages)*costs.PageRead + int64(slabs)*costs.ValueDecompress
	}
	return n, i, cost, nil
}

// A dynamic edge probes one snapshot. Keep the cover decision, leaf
// sources and exact-key lookup hint local to that edge. Only the bounds
// and the logical descent charges are repeated for each sibling.
type indexGather struct {
	window       probeWindow
	seek         seekBuffers
	index, table *tableStore
	source       leafSource
	parts        []integerKeyPart
	lookup       indexTableLookup
	key          []byte
}

// The visitor decodes or looks up the key before returning. Unlike a
// general range reader this needs just one transient reconstructed key.
func (g *indexGather) scan(b keyBound, dynamic, equality bool, m *costMeter, visit func([]byte) error) error {
	entry := func(n *pnode, i int) error {
		if pk, at := n.stored(i); pk != nil && pk.dirs.keyPrefix != nil {
			g.key = append(g.key[:0], pk.dirs.keyPrefix...)
			g.key = append(g.key, pk.dirs.suffix(at)...)
			return visit(g.key)
		}
		return visit(n.keyAt(i))
	}
	if dynamic && g.index.gist == nil {
		w := &g.window
		previous := w.leaf
		pages, err := w.locate(&g.index.rows, g.source, b)
		if pages > 0 {
			m.Charge(int64(pages) * costs.PageRead)
			if err != nil {
				return err
			}
			if previous != w.leaf {
				w.length = 0
			}
			first, last := w.entries(b, equality)
			for i := first; i < last; i++ {
				if err := entry(w.leaf, i); err != nil {
					return err
				}
			}
			return nil
		}
	}
	m.Charge(int64(g.index.OverlapNodeCount(b)) * costs.PageRead)
	if g.index.gist != nil {
		return g.index.ScanRange(b, func(key []byte, _ storedRow) (bool, error) {
			return true, visit(key)
		})
	}
	_, _, err := g.index.rows.foldScan(b, g.source, entry)
	return err
}

// Consume borrowed entry keys while the leaf is pinned. Only the seek sees
// the sibling row. The pushed predicate reads relation-local column offsets.
func (db *engine) gatherIndexRows(plan *selectPlan, ri int, ib *indexBoundPlan, left storedRow, env *evalEnv, m *costMeter, buffer []bool, emit func(storedRow) error) error {
	return db.gatherIndex(plan, ri, ib, left, env, m, buffer, emit, nil)
}

func (db *engine) gatherIndex(plan *selectPlan, ri int, ib *indexBoundPlan, left storedRow, env *evalEnv, m *costMeter, buffer []bool, emit func(storedRow) error, dst *indexColumns) error {
	touched := plan.relMasks[ri]
	_, pushed := plan.pushedFilter(ri)
	var once indexGather
	g := &once
	if dst != nil {
		g = &dst.gather
	}
	b, prefix, empty := db.buildIndexBoundInto(ib, env.params, env.outer, left, &g.seek)
	if empty {
		return nil
	}
	if g.index == nil {
		rel := plan.rels[ri]
		snap := db.relationSnap(rel.db, rel.tableName)
		g.index, g.table = snap.indexStore(ib.nameKey), snap.store(rel.tableName)
		g.source = g.index.leafSrc()
		def, _ := db.lkpTableScoped(rel.db, rel.tableName)
		g.parts = integerCover(def, ib.nameKey, touched)
		if g.parts == nil {
			g.lookup = g.table.indexLookup(touched)
		}
	}
	table, parts := g.table, g.parts
	var rejected, visited, materialized int64
	var scratch storedRow
	direct := len(plan.rels) > 1 && buffer == nil
	err := g.scan(b, dst != nil && len(plan.rels) > 1, ib.rangeTerms == nil && ib.endpoint == nil, m, func(key []byte) error {
		if err := m.Step(); err != nil {
			return err
		}
		read := costs.IndexCover
		var node *pnode
		var slot int
		var rowKey []byte
		if parts == nil {
			rowKey = ib.gatherKey(key, prefix, table.shape.keyLen)
			var err error
			node, slot, read, err = g.lookup.hit(rowKey)
			if err != nil {
				return err
			}
		}
		var cols []batchColumn
		var at int
		var extra int64
		var staged []indexPayload
		tested := false
		if db.paths != nil {
			visited++
		}
		if dst != nil && dst.spool.native != nil {
			var err error
			extra, err = dst.stagePayload(node, slot)
			if err != nil {
				return err
			}
			if dst.filter != nil {
				m.Charge(read + costs.StorageRowRead)
				tested = true
				keep, err := dst.testHit(node, slot, key, parts, m)
				if err != nil {
					return err
				}
				if !keep {
					rejected++
					return nil
				}
			}
			ok, err := dst.spool.admitTyped(dst.width + extra)
			if err != nil {
				return err
			}
			if ok {
				cols, at = dst.appendSlot()
			} else {
				materialized += dst.spool.count // the prefix moved to scratch
				staged = dst.payload
			}
		}
		if cols == nil && (parts != nil || direct) && scratch == nil {
			scratch = make(storedRow, len(touched))
		}
		row := scratch
		if db.paths != nil {
			if cols == nil && (parts != nil || direct) {
				materialized++
			}
		}
		if parts != nil {
			if !decodeCovered(key, parts, touched, row, cols, at) {
				return newError(DataCorrupted, "invalid covering index entry")
			}
		} else {
			var err error
			if cols != nil {
				dst.storePayload(cols, at)
				if err := node.gatherFixed(slot, rowKey, touched, cols, at); err != nil {
					return err
				}
			} else if direct {
				// Decode touched bodies straight into a private row. A rejected
				// row donates its allocation to the next hit of this interval.
				if err := node.fetchedRow(slot, touched, row, staged); err != nil {
					return err
				}
			} else {
				if db.paths != nil {
					if pk, _ := node.stored(slot); pk != nil {
						materialized++
					}
				}
				row, err = node.maskedRowAt(slot, touched)
				if err != nil {
					return err
				}
				row, err = table.resolveColumnsBuffering(row, touched, buffer)
				if err != nil {
					return err
				}
			}
		}
		if !tested {
			m.Charge(read + costs.StorageRowRead)
		}
		if dst != nil {
			if err := dst.eager.reserve(m, dst.width+extra); err != nil {
				return err
			}
			if cols != nil {
				return nil
			}
		}
		if pushed != nil && !tested {
			keep, err := pushed.evalFilter(row, env, m)
			if err != nil {
				return err
			}
			if !keep {
				rejected++
				return nil
			}
		}
		scratch = nil
		return emit(row)
	})
	if parts != nil {
		db.paths.add("scan/covering", visited, materialized, -1)
	} else {
		db.paths.add("scan/index", visited, materialized, -1)
	}
	db.explainActual.rejected(ri, rejected)
	return err
}

// ginIntegerCover recognizes the entire predicate, not just one matched
// conjunct. An integer array's lossless posting set proves these three
// strategies, and a bare integer PK is the posting suffix (gin.md §6).
// Planning passes nil to price scalar parameters by their integer context
// without making the plan depend on the binding. Execution checks the value.
func ginIntegerCover(plan *selectPlan, t *catTable, gb *ginBoundPlan, q *rExpr, params []Value) bool {
	if q == nil || plan.distinct || plan.distinctOn != 0 || len(plan.projections) != 1 || len(t.PK) != 1 ||
		gb.jsonb || gb.host != nil || len(gb.orArms) != 0 || len(gb.andCols) != 0 || plan.filter.kind == reAnd {
		return false
	}
	pk := t.PK[0]
	elem := t.Columns[gb.colGlobal].Type.Array
	if !t.Columns[pk].Type.IsInteger() || !isColumn(plan.projections[0], pk) || elem == nil || !elem.IsInteger() {
		return false
	}
	// No other expression work may disappear along with the recheck.
	switch gb.strategy {
	case ginMember:
		return plan.filter.kind == reQuantified && simpleIntegerOperand(q, params)
	case ginContains, ginOverlaps:
		if plan.filter.kind != reArrayFunc {
			return false
		}
		if q.kind == reConstArray || q.kind == reParam {
			return true
		}
		if q.kind != reArray || q.nested {
			return false
		}
		for _, el := range q.sargs {
			if !simpleIntegerOperand(el, params) {
				return false
			}
		}
		return true
	}
	return false
}
