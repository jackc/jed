package jed

import (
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
					if got, want := run(native), run(flat); !reflect.DeepEqual(got, want) {
						t.Fatalf("kind %d lhs %v limit %d: got %+v, want %+v", e.subKind, lhs, limits, got, want)
					}
				}
			}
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
		{"IN", rExpr{subKind: sqIn}, 32, 320000},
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
