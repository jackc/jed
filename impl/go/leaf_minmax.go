package jed

import "encoding/binary"

// minMaxColumn runs after vectorizedAggEligible and the operand bounds checks.
// Only one column with class order may feed the whole fold. In particular a
// stored-value validator must see every input, even one between the extrema.
func minMaxColumn(plan *selectPlan, types []colType) (int, bool) {
	if plan.filter != nil {
		return 0, false
	}
	col := -1
	for i := range plan.aggSpecs {
		s := &plan.aggSpecs[i]
		if (s.plan != planMin && s.plan != planMax) || s.operand == nil || s.operand.kind != reColumn {
			return 0, false
		}
		if col >= 0 && s.operand.index != col {
			return 0, false
		}
		col = s.operand.index
	}
	return col, col >= 0 && leafInt32Type(&types[col])
}

// A direct int32 fold may skip decoding only when the class defines the
// comparison and the codec has no per-value validation.
func leafInt32Type(t *colType) bool {
	if t.Composite || t.Elem != nil || t.RangeElem != nil || t.Enum != nil || t.DecSlot != 0 || t.keyAt != 0 {
		return false
	}
	layout, ok := t.Scalar.layout()
	if !ok || layout.class != layoutInt32 || layout.order != ruleClass {
		return false
	}
	h := t.Host
	return h == nil || h.comparable() && !h.customKey() && h.storedValid == nil
}

// foldMinMax32 reads the same sign-flipped unsigned words as the base-plus-
// offsets codec. Restore the type only for the winners. Integer comparisons
// charge no size-dependent work, and aggColumnar charges every input row.
func foldMinMax32(run *leafRun32, ty *colType, accs []*acc, m *costMeter) error {
	var lo, hi uint32
	if run.width == 4 {
		lo, hi = leafMinMax32(run.body)
	} else {
		lo, hi = run.offsetMinMax()
	}
	for _, a := range accs {
		u := lo
		if a.plan == planMax {
			u = hi
		}
		v, err := forValue(ty, 4, uint64(u))
		if err != nil {
			return err
		}
		if err := a.fold(v, m); err != nil {
			return err
		}
	}
	return nil
}

// scalarMinMax32 consumes a nonempty run of whole, non-NULL slots.
func scalarMinMax32(body []byte) (uint32, uint32) {
	lo := binary.BigEndian.Uint32(body)
	hi := lo
	for body = body[4:]; len(body) >= 4; body = body[4:] {
		x := binary.BigEndian.Uint32(body)
		lo = min(lo, x)
		hi = max(hi, x)
	}
	return lo, hi
}
