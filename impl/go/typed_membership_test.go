package jed

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

// Count readers, not just successful probes. In particular a point
// source and a residual predicate must share the same subquery result.
func TestLeafTypedMembership(t *testing.T) {
	for _, file := range []string{"membership.jed", ""} {
		s := distinctSession(t, file)
		tools := s.engine.session.lane
		for _, tc := range []struct {
			sql     string
			readers uint64
		}{
			{"SELECT id FROM t WHERE id IN (SELECT k FROM t) ORDER BY id", 1},
			{"SELECT id FROM t WHERE id = ANY(SELECT k FROM t) ORDER BY id", 1},
			{"SELECT count(*) FROM t WHERE id<=32 AND k IN (SELECT k FROM t)", 1},
			{"SELECT count(*) FROM t WHERE id<=32 AND k = ANY(SELECT k FROM t)", 1},
			{"SELECT 9::i64 NOT IN (SELECT k FROM t), NULL::i32 = ANY(SELECT k FROM t WHERE id<0)", 2},
			{"SELECT 9.1::numeric IN (SELECT k FROM t), 9.1::numeric < ANY(SELECT k FROM t)", 2},
			{"SELECT CASE WHEN id=1 THEN NULL ELSE id::numeric END IN (SELECT k FROM t) FROM t WHERE id<=3 ORDER BY id", 1},
			{"SELECT 'NaN'::f32 IN (SELECT x FROM t), '-0'::f64 = ANY(SELECT x FROM t)", 2},
			{"SELECT true IN (SELECT flag FROM t),false <> ALL(SELECT flag FROM t)", 2},
			{"SELECT '' IN (SELECT tag FROM t), '東' < ANY(SELECT tag FROM t)", 2},
			{"SELECT a.id,a.k IN (SELECT b.k FROM t b WHERE b.id<=a.id),a.k = ANY(SELECT b.k FROM t b WHERE b.id<=a.id) FROM t a WHERE a.id<=4 ORDER BY a.id", 8},
			{"SELECT CASE WHEN false THEN 0 IN (SELECT 1/(id-3) FROM t) ELSE true END", 0},
			{"SELECT (1,2) IN (SELECT id,k FROM t), 2 = ANY(ARRAY[1,2,3])", 0},
			{"SELECT 1::f64 IN (SELECT k FROM t)", 0},
		} {
			tools.typed = executionPaths{}
			got, cost := laneMeteredOutcome(s, tc.sql)
			paths := tools.typed
			tools.relationsOff = true
			want, wcost := laneMeteredOutcome(s, tc.sql)
			tools.relationsOff = false
			if !strings.HasPrefix(got, "cost ") || got != want || cost != wcost || paths.membership != tc.readers {
				t.Errorf("%q %s: %.120s (%d), want %.120s (%d), paths %+v", file, tc.sql, got, cost, want, wcost, paths)
			}
		}
	}
}

func membershipFixture(n int) relationBuffer {
	r := &typedRelation{types: []colType{{Scalar: scalarInt32}}}
	for i := 1; i <= n; i++ {
		v := IntValue(int64(i))
		if i%19 == 0 {
			v = NullValue()
		}
		r.appendRow(storedRow{v})
	}
	return relationBuffer{native: r}
}

// A charge exactly at the first match must still trip the guard. Compare
// accrued cost, lifetime cost, error and poll phase at block boundaries.
func TestLeafTypedMembershipCheckpoints(t *testing.T) {
	r := membershipFixture(521)
	native, flat := membershipList{native: r.native}, membershipList{flat: r.values(false)}
	indexed := membershipList{native: r.native, budget: 1 << 20, walked: 8 * r.native.n}
	if _, err := indexed.probe(&rExpr{subKind: sqIn}, IntValue(522), newMeter()); err != nil || indexed.index == nil || indexed.index.rows != r.native.n {
		t.Fatalf("index build: %v, %v", indexed.index, err)
	}
	open, closed := make(chan struct{}), make(chan struct{})
	close(closed)
	type outcome struct {
		value             Value
		err               error
		accrued, lifetime int64
		phase             uint8
	}
	for _, e := range []*rExpr{
		{subKind: sqIn},
		{subKind: sqIn, negated: true},
		{subKind: sqQuantified, op: opEq},
		{subKind: sqQuantified, op: opNe, quantAll: true},
	} {
		for _, lhs := range []Value{NullValue(), IntValue(1), IntValue(255), IntValue(256), IntValue(257), IntValue(521), IntValue(522)} {
			for _, limits := range [][2]int64{{}, {1, 0}, {0, 2}, {255, 257}, {256, 256}, {258, 257}, {521, 0}, {0, 522}} {
				for _, cancel := range []<-chan struct{}{nil, open, closed} {
					run := func(l membershipList) outcome {
						var o outcome
						m := costMeter{Limit: limits[0], lifetimeTotal: &o.lifetime, lifetimeLimit: limits[1], cancel: cancel, cancelSteps: 1}
						o.value, o.err = l.probe(e, lhs, &m)
						o.accrued, o.phase = m.Accrued, m.cancelSteps
						return o
					}
					for _, list := range []membershipList{native, indexed} {
						if got, want := run(list), run(flat); !reflect.DeepEqual(got, want) {
							t.Fatalf("kind %d indexed %v lhs %v limit %d: got %+v, want %+v", e.subKind, list.index != nil, lhs, limits, got, want)
						}
					}
				}
			}
		}
	}
}

func TestLeafTypedMembershipIndex(t *testing.T) {
	db := distinctSession(t, "").engine
	for _, tc := range []struct {
		class                        scalarType
		first, duplicate, last, miss Value
	}{
		{scalarInt16, IntValue(-1), IntValue(-1), IntValue(3), IntValue(0)},
		{scalarInt64, IntValue(1 << 60), IntValue(1 << 60), IntValue(3), IntValue(1<<60 + 1)},
		{scalarFloat32, Float32Value(0), Float64Value(math.Copysign(0, -1)), Float32Value(float32(math.NaN())), Float64Value(1)},
		{scalarFloat64, Float64Value(math.NaN()), Float64Value(math.Float64frombits(0xfff8000000000001)), Float64Value(0), Float32Value(1)},
		{scalarText, TextValue(""), TextValue(""), TextValue("東"), TextValue("東 ")},
		{scalarBool, BoolValue(false), BoolValue(false), BoolValue(true), NullValue()},
	} {
		r := relationBuffer{native: &typedRelation{types: []colType{{Scalar: tc.class}}}}
		for i := 1; i <= 521; i++ {
			v := tc.first
			switch i {
			case 1:
				v = NullValue()
			case 3:
				v = tc.duplicate
			case 521:
				v = tc.last
			}
			r.native.appendRow(storedRow{v})
		}
		for _, e := range []*rExpr{
			{kind: reInitPlan, subKind: sqIn},
			{kind: reInitPlan, subKind: sqIn, negated: true},
			{kind: reInitPlan, subKind: sqQuantified, op: opEq},
			{kind: reInitPlan, subKind: sqQuantified, op: opNe, quantAll: true},
		} {
			list, _, err := r.membership(db, e)
			if err != nil {
				t.Fatal(err)
			}
			flat := membershipList{flat: r.values(false)}
			check := func(lhs Value, rows int) {
				t.Helper()
				m, ref := newMeter(), newMeter()
				got, err := list.probe(e, lhs, m)
				want, werr := flat.probe(e, lhs, ref)
				if err != nil || werr != nil || !reflect.DeepEqual(got, want) || m.Accrued != ref.Accrued {
					t.Fatalf("%v: got %v %v cost %d, want %v %v cost %d", tc.class, got, err, m.Accrued, want, werr, ref.Accrued)
				}
				n := 0
				if list.index != nil {
					n = list.index.rows
				}
				if n != rows {
					t.Fatalf("%v: indexed %d, want %d", tc.class, n, rows)
				}
			}
			for range 8 {
				check(tc.last, 0)
			}
			check(tc.duplicate, 2)
			check(NullValue(), 2)
			check(tc.last, 521)
			check(tc.miss, 521)
			check(tc.duplicate, 521)
			check(tc.last, 521)
		}
	}
}

func TestLeafTypedMembershipBudget(t *testing.T) {
	r := membershipFixture(521)
	e := &rExpr{kind: reInitPlan, subKind: sqIn}
	db := distinctSession(t, "").engine
	for _, limited := range []bool{true, false} {
		db.session.workMem = 1 << 20
		m := newMeter()
		if limited {
			db.SetMaxQueryMemoryBytes(1 << 20)
		} else {
			db.SetMaxQueryMemoryBytes(0)
			db.session.workMem = int(membershipEntry)
		}
		l, _, err := r.membership(db, e)
		if err != nil {
			t.Fatal(err)
		}
		for range 12 {
			got, err := l.probe(e, IntValue(521), m)
			if err != nil || !got.isTrue() || l.index != nil {
				t.Fatalf("limited %v: %v %v, index %v", limited, got, err, l.index)
			}
		}
		if !limited && l.budget >= 0 {
			t.Fatal("expected index to exhaust its budget")
		}
	}
}

// Prepare the SQL result once. Split the historical copy from the
// comparison loop, and use exactly the same inputs for both readers.
func BenchmarkMembership(b *testing.B) {
	r := membershipFixture(10000)
	flat := membershipList{flat: r.values(false)}
	native := membershipList{native: r.native}
	b.Run("Flatten", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if len(r.values(false)) != 10000 {
				b.Fatal("short result")
			}
		}
	})
	for _, tc := range []struct {
		name   string
		e      rExpr
		probes int
		cost   int64
	}{
		{"IN", rExpr{subKind: sqIn}, 32, 10509},
		{"ANY", rExpr{subKind: sqQuantified, op: opEq}, 32, 10509},
	} {
		for _, list := range []membershipList{flat, native} {
			kind := "Flat"
			if list.native != nil {
				kind = "Native"
			}
			b.Run(tc.name+"/"+kind, func(b *testing.B) {
				m := newMeter()
				b.ReportAllocs()
				for b.Loop() {
					m.Accrued = 0
					for i := 1; i <= tc.probes; i++ {
						v, err := list.probe(&tc.e, flat.flat[i-1], m)
						if err != nil || v.isTrue() != (i != 19) {
							b.Fatalf("probe %d: %v %v", i, v, err)
						}
					}
					if m.Accrued != tc.cost*costs.OperatorEval {
						b.Fatalf("unexpected charge %d", m.Accrued)
					}
				}
			})
		}
	}
}
