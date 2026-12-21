package jed

import "testing"

// Keep parsing and row production out of the measurement. Include the
// final conversion to an immutable SQL value, once per 10,000 additions.
func BenchmarkDecimalSum(b *testing.B) {
	for _, tc := range []struct {
		name  string
		terms []string
	}{
		{"Fixed", []string{"723184.12", "105.93", "-985.74"}},
		{"Mixed", []string{"-12.5", "12345678.00004", "-12345678", "0.000000012"}},
		{"Wide", []string{"-99999999999999999999.9999", "1.0000"}},
		{"Beyond128", []string{"1234567890123456789012345678901234567890123.00", "-0.01"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			input := make([]Decimal, len(tc.terms))
			for i, text := range tc.terms {
				d, err := ParseDecimal(text)
				if err != nil {
					b.Fatal(err)
				}
				input[i] = d
			}
			b.ReportAllocs()
			for b.Loop() {
				a := acc{plan: planSumDecimal}
				m := newMeter()
				for i := range 10000 {
					if err := a.addDecimal(input[i%len(input)], m); err != nil {
						b.Fatal(err)
					}
				}
				if _, err := a.finalize(m); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Cost and memory change at exact digit boundaries. Exercise both ends
// of every bit length and both sides of every decimal power.
func TestDecimalSumPrecision(t *testing.T) {
	check := func(v u128) {
		t.Helper()
		s := decimalSum{mag: v}
		if got, want := s.precision(), magDigitCount(u128ToMag(v)); got != want {
			t.Fatalf("digits of %v: got %d, want %d", v, got, want)
		}
	}
	one := u128{lo: 1}
	for _, v := range pow10U128 {
		check(v)
		check(subU128(v, one))
	}
	for i := range 128 {
		v := u128{lo: uint64(1) << i}
		if i >= 64 {
			v.hi = uint64(1) << (i - 64)
		}
		check(v)
		check(subU128(v, one))
	}
	check(u128{hi: ^uint64(0), lo: ^uint64(0)})
}

// Compare every prefix with uncapped limb arithmetic, including the
// independent state retained by window clones and packed group rows.
func TestDecimalSumPrefixes(t *testing.T) {
	var inputs []Decimal
	for _, text := range []string{
		"340282366920938463463374607431768211", "0.455", "0.001",
		"-340282366920938463463374607431768211", "-0.456", "-1", "0.00000000000000000000000000000000000000001", "1",
	} {
		d, err := ParseDecimal(text)
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, d)
	}
	inputs = append(inputs, smallTestValues()...)
	for _, plan := range []aggPlan{planSumDecimal, planAvg} {
		a := newAcc(plan)
		m := newMeter()
		var ref Decimal
		var cost int64
		var scratch acc
		for i, in := range inputs {
			saved := a.clone()
			packed := blockingAccRow(a)
			scale := max(ref.scale, in.scale)
			digits := max(ref.precision()+scale-ref.scale, in.precision()+scale-in.scale)
			cost += costs.DecimalWork * (decGroups(digits) - 1)
			if err := a.addDecimal(in, m); err != nil {
				t.Fatal(err)
			}
			sameDecimal(t, "clone", saved.sumDec.decimal(), ref)
			blockingAccInto(&scratch, aggSpec{plan: plan}, packed, zoneRef{})
			sameDecimal(t, "packed prefix", scratch.sumDec.decimal(), ref)
			if err := scratch.addDecimal(in, newMeter()); err != nil {
				t.Fatal(err)
			}
			blockingAccStore(&scratch, packed)
			ref = ref.addLimbs(in)
			sameDecimal(t, "running", a.sumDec.decimal(), ref)
			sameDecimal(t, "resumed", *packed[0].decimal(), ref)
			if m.Accrued != cost || accVariableBytes(a) != int64(ref.codecGroupCount())*memoryDecimalGroup {
				t.Fatalf("prefix %d: cost %d, want %d, bytes %d, groups %d", i, m.Accrued, cost, accVariableBytes(a), ref.codecGroupCount())
			}
			if plan == planAvg && a.count != int64(i+1) || plan == planSumDecimal && !a.seen {
				t.Fatalf("prefix %d: count %d, seen %v", i, a.count, a.seen)
			}
		}
	}
}

func TestDecimalSumResidentGroups(t *testing.T) {
	for _, plan := range []aggPlan{planSumDecimal, planAvg} {
		template := blockingAccRow(newAcc(plan))
		left := append(storedRow(nil), template...)
		right := append(storedRow(nil), template...)
		fold := func(row storedRow, x int64) {
			t.Helper()
			var a acc
			blockingAccInto(&a, aggSpec{plan: plan}, row, zoneRef{})
			if err := a.addDecimal(decimalFromInt64(x), newMeter()); err != nil {
				t.Fatal(err)
			}
			blockingAccStore(&a, row)
		}
		fold(left, 1)
		first := left[0].decimal()
		saved := blockingAccFromRow(aggSpec{plan: plan}, left, zoneRef{})
		fold(right, -2)
		fold(left, 1000000000)
		if left[0].decimal() != first {
			t.Fatal("resident group lost its private short buffer")
		}
		sameDecimal(t, "two limbs", *first, decimalFromInt64(1000000001))
		fold(left, -1000000001)
		sameDecimal(t, "cancellation", *left[0].decimal(), Decimal{})
		sameDecimal(t, "saved", saved.sumDec.decimal(), decimalFromInt64(1))
		sameDecimal(t, "other group", *right[0].decimal(), decimalFromInt64(-2))
		sameDecimal(t, "template", *template[0].decimal(), Decimal{})
	}
}

func TestDecimalSumAbort(t *testing.T) {
	done := make(chan struct{})
	close(done)
	for _, plan := range []aggPlan{planSumDecimal, planAvg} {
		a := newAcc(plan)
		if err := a.addDecimal(decimalFromInt64(10000), newMeter()); err != nil {
			t.Fatal(err)
		}
		before, n := a.sumDec, a.count
		for _, code := range []string{"54P01", "57014"} {
			m := newMeter()
			m.Limit = costs.DecimalWork
			if code == "57014" {
				m.cancel = done
			}
			err := a.addDecimal(decimalFromInt64(-10000), m)
			if cancelCode(t, err) != code || m.Accrued != costs.DecimalWork || a.sumDec != before || a.count != n {
				t.Fatalf("want %s before cancellation to zero, got %v, cost %d", code, err, m.Accrued)
			}
		}
	}
}

// Measure the final division and result construction separately from scanning,
// sorting and the additions that formed the uncapped total.
func BenchmarkDecimalAvgFinalize(b *testing.B) {
	for _, tc := range []struct {
		name, total string
		count       int64
	}{
		{"Fixed", "-123.45", 7},
		{"Wide", "12345678901234567890.1234", 13},
		{"Beyond128", "1234567890123456789012345678901234567890123.00", 3},
		{"LargeCount", "98765432109876543210.987654321", 9223372036854775807},
	} {
		b.Run(tc.name, func(b *testing.B) {
			d, err := ParseDecimal(tc.total)
			if err != nil {
				b.Fatal(err)
			}
			a := acc{plan: planAvg, sumDec: unpackDecimalSum(&d), count: tc.count}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := a.finalize(nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// A zero shift still needs private quotient storage. A negative shift
// moves digits to the denominator and can widen it beyond one word.
func TestDecimalAverageSnapshots(t *testing.T) {
	for _, scale := range []uint32{0, 2, 20, 1000, 1001, 1021} {
		for _, digits := range []string{"0", "5", "199999999999999999999", "340282366920938463463374607431768211455", "12345678901234567890123456789012345678901234567890"} {
			for _, count := range []int64{1, 2, 7, 1<<63 - 1} {
				d := decimalFromDigitsScale(true, digits, scale)
				s := unpackDecimalSum(&d)
				want := decimalFromDigitsScale(true, digits, scale)
				den := decimalFromInt64(count)
				target := selectDivScale(want, den)
				n, b := want.limbs, den.limbs
				if target >= scale {
					n = magMulPow10(n, target-scale)
				} else {
					b = magMulPow10(b, scale-target)
				}
				q, r := magDivMod(n, b)
				if magCmp(magAdd(r, r), b) >= 0 {
					q = magAdd(q, []uint32{1})
				}
				got, err := s.average(count, nil)
				if err != nil {
					t.Fatal(err)
				}
				sameDecimal(t, "average", got, newDecimal(true, target, q))
				sameDecimal(t, "saved total", s.decimal(), want)
			}
		}
	}
}

// Results outlive the aggregate scratch. Retain both a sum and a quotient
// across chunk boundaries and compare every scale and digit with scalar output.
func TestDecimalGroupDigits(t *testing.T) {
	var digits decimalDigits
	var saved, reference []Decimal
	for i := 1; i <= 900; i++ {
		s := decimalSum{mag: u128{hi: uint64(i % 7), lo: uint64(i) * 10000000007}, scale: uint32(i % 26), neg: i%2 == 0}
		for _, plan := range []aggPlan{planAvg, planSumDecimal} {
			got, err := s.finalize(plan, int64(i), &digits)
			if err != nil {
				t.Fatal(err)
			}
			want, err := s.finalize(plan, int64(i), nil)
			if err != nil {
				t.Fatal(err)
			}
			saved = append(saved, got)
			reference = append(reference, want)
		}
	}
	for i, d := range saved {
		sameDecimal(t, "retained coefficient", d, reference[i])
	}
}
