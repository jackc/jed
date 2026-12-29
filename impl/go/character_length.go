package jed

import "unicode/utf8"

// Each UTF-8 scalar has one leading byte. The remaining bytes price
// multibyte traversal without a second scan (cost.md §Calibration).
func characterWork(size int, scalars int64) int64 {
	bytes := int64(size)
	return costs.ValueBlock * (bytes/characterBytesPerBlock + (bytes-scalars)/characterContinuationsPerBlock)
}

// Share only the count and the uncompressed size within one record.
// An aggregate needing the text itself keeps the usual shared body
// (large-values.md §§19, 21).
type characterLength struct {
	col        int
	handle     unfetchedValue
	generation uint64
	value      Value
	work       int64
}

func characterLengthReaders(specs []aggSpec, types []colType, mask []bool) []*characterLength {
	var readers, byCol []*characterLength
	for s := range specs {
		op := specs[s].operand
		if op == nil || op.kind != reScalarFunc || op.sfunc != sfLength {
			continue
		}
		arg := op.metadataArg()
		if arg == nil || arg.level != 0 || arg.index < 0 || arg.index >= len(types) ||
			arg.index >= len(mask) || !mask[arg.index] || !leafTextKey(&types[arg.index]) {
			continue
		}
		if readers == nil {
			readers = make([]*characterLength, len(specs))
			byCol = make([]*characterLength, len(types))
		}
		if byCol[arg.index] == nil {
			byCol[arg.index] = &characterLength{col: arg.index}
		}
		readers[s] = byCol[arg.index]
	}
	if readers != nil && len(specs) > 1 {
		reads := newColumnReads(types)
		for s := range specs {
			op := specs[s].operand
			if readers[s] == nil && op != nil && !(specs[s].plan == planCount && op.kind == reColumn) {
				reads.collect(op)
			}
		}
		for s, r := range readers {
			if r != nil && reads.body[r.col] {
				readers[s] = nil
			}
		}
	}
	return readers
}

func (r *characterLength) read(n *pnode, i int, scratch *scratchRow, m *costMeter) (Value, error) {
	if err := guardLength(m); err != nil {
		return Value{}, err
	}
	if r.generation != scratch.generation {
		v, size, err := r.measure(n, i, scratch)
		if err != nil {
			return Value{}, err
		}
		r.value, r.work = v, characterWork(size, v.num)
		r.generation = scratch.generation
	}
	m.Charge(r.work)
	return r.value, nil
}

func (r *characterLength) measure(n *pnode, i int, scratch *scratchRow) (Value, int, error) {
	var v Value
	if scratch.stamp[r.col] == scratch.generation {
		v = scratch.vals[r.col] // the filter or grouping key read the full value
	} else if p, at := n.stored(i); p != nil {
		var err error
		v, err = p.valueInto(r.col, at, &r.handle)
		if err != nil {
			return Value{}, 0, err
		}
	} else {
		v = n.vals[at][r.col]
	}
	if v.kind == valUnfetched {
		u := v.unfetched()
		if u.Form != 0 || u.bare {
			return u.characterCount()
		}
		var err error
		v, err = resolveUnfetchedSelf(u)
		if err != nil {
			return Value{}, 0, err
		}
	}
	if v.IsNull() {
		return v, 0, nil
	}
	body := v.str()
	return IntValue(int64(textLength(body))), len(body), nil
}

func textLength(body string) int {
	if len(body) >= 64 && utf8.ValidString(body) {
		return textCodePoints([]byte(body))
	}
	return utf8.RuneCountInString(body)
}

// Validate the prefix including the source period, then count every
// whole copy from that period. A partial copy and the following bytes
// can share a scalar, so validate and count them together (lz4.md §3).
func (r lz4Repetition) characterCount(body []byte) (int, bool) {
	source := r.start - r.period
	if r.period == 0 || !utf8.RuneStart(body[source]) || !utf8.Valid(body[:r.start]) {
		return 0, false
	}
	copies := r.length / r.period
	tail := body[r.start+copies*r.period:]
	if !utf8.Valid(tail) {
		return 0, false
	}
	period := textCodePoints(body[source:r.start])
	return textCodePoints(body[:source]) + (1+copies)*period + textCodePoints(tail), true
}

// Count characters before returning the borrowed span or scratch.
// An unsuccessful ASCII proof uses the same bytes for normal decode,
// including the entire validated overflow chain.
func (u *unfetchedValue) characterCount() (Value, int, error) {
	body := u.Comp
	var err error
	var buf *compressedScratch
	if u.Form != 0 && u.StoredLen <= decodePreallocCap && u.RawLen <= decodePreallocCap {
		buf = compressedScratchPool.Get().(*compressedScratch)
		defer compressedScratchPool.Put(buf)
	}
	switch u.Form {
	case 0:
		body, err = u.bodyErr()
	case tagExternal, tagExternalComp:
		reader := u.paging.overflowReader()
		body, err = u.readChain(reader.fetch, u.paging.cap(), buf)
		reader.release()
	case tagInlineComp:
	default:
		return Value{}, 0, newError(DataCorrupted, "invalid unfetched value form")
	}
	if err != nil {
		return Value{}, 0, err
	}
	if u.Form == tagInlineComp || u.Form == tagExternalComp {
		if lz4ASCII(body, int(u.RawLen)) {
			return IntValue(int64(u.RawLen)), int(u.RawLen), nil
		}
		var dst []byte
		if buf != nil {
			dst = buf.raw
		}
		var run lz4Repetition
		body, err = lz4DecodeBlock(dst, body, int(u.RawLen), &run)
		if err != nil {
			return Value{}, 0, err
		}
		if buf != nil {
			buf.raw = body
		}
		if count, ok := run.characterCount(body); ok {
			return IntValue(int64(count)), len(body), nil
		}
		// A match can begin inside a scalar in valid UTF-8. Fall
		// through to validation of the already decoded bytes.
	} else if allASCII(body) {
		return IntValue(int64(len(body))), len(body), nil
	}
	if !utf8.Valid(body) {
		return Value{}, 0, newError(DataCorrupted, "non-UTF-8 text value")
	}
	return IntValue(int64(textCodePoints(body))), len(body), nil
}
