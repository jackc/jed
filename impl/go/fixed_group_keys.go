package jed

import "math/bits"

// The index belongs to a single grouping list. Words 0..2 hold normalized
// values, word 3 marks NULL positions. A decimal's high word uses slot 2.
type fixedGroupKey [4]uint64

// An ordinal hint for repeated pairs. Always verify both complete words,
// including when a key has the same low bits as another page's keys.
type pairHint struct {
	a, b    uint64
	ordinal int
}

type fixedGroupIndex struct {
	recent   *[256]pairHint
	pairs    map[uint64]int
	twoWords map[[2]uint64]int
	// A triple can pack two narrow components into the first word.
	// Keep the source positions so the SQL tuple stays in declaration order.
	order   [3]int
	triple  bool
	wide    map[fixedGroupKey]int
	decimal int
}

func newFixedGroupIndex(classes []layoutClass) *fixedGroupIndex {
	if len(classes) < 2 || len(classes) > 3 {
		return nil
	}
	decimal := -1
	var order [3]int
	narrow := 0
	for j, class := range classes {
		switch {
		case class == layoutDecimal:
			if decimal >= 0 || len(classes) > 2 {
				return nil
			}
			decimal = j
		case class == layoutFloat32 || class == layoutFloat64:
			// Float32 is already normalized as a float64 order word.
		case class == layoutBool || layoutClasses[class].integer:
			if layoutClasses[class].bodyWidth <= 4 {
				order[narrow] = j
				narrow++
			}
		default:
			return nil
		}
	}
	f := &fixedGroupIndex{decimal: decimal, order: order}
	switch {
	case f.decimal >= 0:
		// Two coefficient words and one other component.
	case len(classes) == 2 && narrow == 2:
		f.recent = new([256]pairHint)
		f.pairs = make(map[uint64]int)
	case len(classes) == 2:
		f.recent = new([256]pairHint)
		f.twoWords = make(map[[2]uint64]int)
	case narrow >= 2:
		f.triple = true
		// The three source positions are a permutation of 0, 1, 2.
		f.order[2] = 3 - f.order[0] - f.order[1]
		f.twoWords = make(map[[2]uint64]int)
	}
	return f
}

// Truncating a sign-extended or order-biased narrow integer preserves
// equality. The packed and typed readers each use their own bias at seed.
func (f *fixedGroupIndex) pair(a, b uint64, next int) int {
	word := a<<32 | uint64(uint32(b))
	// Small Cartesian products revisit the same pairs in each window.
	// Consult the hint only while the group set can fit in it.
	var hint *pairHint
	if next <= len(f.recent) {
		hint = &f.recent[byte(a*17^b)]
		if hint.ordinal != 0 && hint.a == word {
			return hint.ordinal - 1
		}
	}
	id, ok := f.pairs[word]
	if !ok {
		id = next
		f.pairs[word] = id
	}
	if hint != nil {
		*hint = pairHint{a: word, ordinal: id + 1}
	}
	return id
}

func (f *fixedGroupIndex) two(a, b, c uint64, next int) int {
	k := [2]uint64{a, b}
	if f.triple {
		words := [3]uint64{a, b, c}
		k[0] = words[f.order[0]]<<32 | uint64(uint32(words[f.order[1]]))
		k[1] = words[f.order[2]]
	}
	var hint *pairHint
	if f.recent != nil {
		hint = &f.recent[byte(a*31^b)]
		if hint.ordinal != 0 && hint.a == a && hint.b == b {
			return hint.ordinal - 1
		}
	}
	id, ok := f.twoWords[k]
	if !ok {
		id = next
		f.twoWords[k] = id
	}
	if hint != nil {
		*hint = pairHint{a, b, id + 1}
	}
	return id
}

func (f *fixedGroupIndex) intern(key fixedGroupKey, next int) int {
	if key[3] == 0 {
		if f.pairs != nil {
			return f.pair(key[0], key[1], next)
		}
		if f.twoWords != nil {
			return f.two(key[0], key[1], key[2], next)
		}
	}
	if id, ok := f.wide[key]; ok {
		return id
	}
	if f.wide == nil {
		f.wide = make(map[fixedGroupKey]int)
	}
	f.wide[key] = next
	return next
}

// Both sources have already filled the normalized words in each part.
// A nil leaf denotes typed columns. Ignore stale words in missing slots.
func (p *groupFold) probeFixedTuple(l *paxLeaf, first, base int) bool {
	t := p.tuple
	f := t.fixed
	d := p.dense
	var positions [typedBatchRows]uint16
	for j, selected := range d.selected {
		if selected == 0 {
			continue
		}
		var missing [3]uint64
		for q, c := range t.cols {
			if l == nil {
				missing[q] = leafBitmapWord(t.parts[q].column.nulls[:], j*64)
			} else {
				missing[q] = leafBitmapWord(l.regions[c].bitmap, first+j*64)
			}
		}
		for live := bits.Reverse64(selected); live != 0; live &= live - 1 {
			b := bits.TrailingZeros64(live)
			i := j*64 + b
			bit := uint64(1) << 63 >> b
			next := base + p.added
			// Probe present compact keys without constructing the
			// four-word key used for NULLs and full-width tuples.
			present := (missing[0]|missing[1]|missing[2])&bit == 0
			var id int
			switch {
			case present && f.pairs != nil:
				id = f.pair(t.parts[0].words[i], t.parts[1].words[i], next)
			case present && f.twoWords != nil:
				var third uint64
				if f.triple {
					third = t.parts[2].words[i]
				}
				id = f.two(t.parts[0].words[i], t.parts[1].words[i], third, next)
			default:
				var key fixedGroupKey
				var size int64
				for q := range t.parts {
					if missing[q]&bit != 0 {
						key[3] |= 1 << q
					} else if q == f.decimal {
						c := t.parts[q].column
						words := c.words(i)
						key[q], key[2] = words.lo, words.hi
						size = c.decimalBytes(i)
					} else {
						key[q] = t.parts[q].words[i]
					}
				}
				id = f.intern(key, next)
				p.hashCharge += hashWork(size) * costs.HashKey
				if id == next {
					p.keyBytes += size
				}
			}
			if id == next {
				positions[p.added] = uint16(i)
				p.added++
			}
			d.ids[i] = id
		}
	}
	if p.added == 0 {
		return true
	}
	// Allocate only for actual misses. Each group owns a disjoint,
	// capacity-limited slice, including through spill handover.
	width := len(t.cols)
	keys := make([]Value, p.added*width)
	for j, pos := range positions[:p.added] {
		row := keys[:width:width]
		keys = keys[width:]
		if l == nil {
			for q := range row {
				row[q] = t.parts[q].column.value(int(pos))
			}
		} else if !t.representative(l, first, int(pos), p.types[:len(l.regions)], row) {
			return false
		}
		t.pending[j] = row
	}
	return true
}
