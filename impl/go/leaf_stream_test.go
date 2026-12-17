package jed

import (
	"fmt"
	"reflect"
	"testing"
)

// Compare each pull to the same cursor with bitmap skipping disabled.
// In particular a partial drain must leave the meter and cancellation
// sampling phase at the last row returned, even mid-word on a reverse walk.
func TestLeafStreamPulls(t *testing.T) {
	s := laneSession(t, "stream.jed", []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, k i32, s text)",
		"INSERT INTO t SELECT g, CASE WHEN g%7=0 THEN NULL ELSE g%101 END, CASE WHEN g%11=0 THEN NULL WHEN g%3=0 THEN '東京' ELSE 'a' END FROM generate_series(1,4101) g",
	})
	open := func(sql string, bitmap bool, limit int64) *Rows {
		t.Helper()
		r, err := s.queryValues(sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		c, ok := r.cursor.(*streamingCursor)
		if !ok || !c.trySelection {
			t.Fatalf("missing streaming filter for %q (%T)", sql, r.cursor)
		}
		c.trySelection = bitmap
		c.meter.cancel = make(chan struct{})
		c.meter.lifetimeTotal = new(int64)
		if limit > 0 {
			c.meter.Limit = c.meter.Accrued + limit
		}
		if limit < 0 {
			c.meter.lifetimeLimit = -limit
		}
		return r
	}
	for _, sql := range []string{
		"SELECT id,k FROM t WHERE k >= 0 ORDER BY id LIMIT 90 OFFSET 511",
		"SELECT id,k FROM t WHERE k >= 0 ORDER BY id DESC LIMIT 72 OFFSET 253",
		"SELECT id,k FROM t WHERE k = 42 LIMIT 10 OFFSET 19",
		"SELECT id,s,k+1 FROM t WHERE id >= 13 AND id < 3980 AND (s >= '東京駅' OR k IS NULL) ORDER BY id DESC LIMIT 23 OFFSET 131",
		"SELECT id,s FROM t WHERE NOT (s LIKE '東%' AND k > 31) ORDER BY id LIMIT 10 OFFSET 1400",
		"SELECT id,s FROM t WHERE k = 42 ORDER BY id DESC OFFSET 19",
		"SELECT id FROM t WHERE k < 0 ORDER BY id LIMIT 1",
		"SELECT id FROM t WHERE k > 0 ORDER BY id OFFSET 9223372036854775807",
	} {
		for _, limit := range []int64{0, 1, 2, 127, 511, 512, 513, 1201, -1027, -4097} {
			a, b := open(sql, true, limit), open(sql, false, limit)
			x, y := a.cursor.(*streamingCursor), b.cursor.(*streamingCursor)
			for {
				hit, want := a.Next(), b.Next()
				if hit != want || a.Cost() != b.Cost() || x.meter.cancelSteps != y.meter.cancelSteps ||
					x.passed != y.passed || fmt.Sprint(a.Err()) != fmt.Sprint(b.Err()) ||
					hit && !reflect.DeepEqual(a.Row(), b.Row()) {
					t.Fatalf("%q budget %d: got %v cost %d passed %d err %v, want %v cost %d passed %d err %v", sql, limit, hit, a.Cost(), x.passed, a.Err(), want, b.Cost(), y.passed, b.Err())
				}
				if !hit {
					break
				}
			}
			_ = a.Close()
			_ = b.Close()
		}
	}
}

type streamLeafReads struct {
	leafSource
	reads int
}

func (s *streamLeafReads) loadLeaf(page pageRef) (*pnode, error) {
	s.reads++
	return s.leafSource.loadLeaf(page)
}

// A full window and an abandoned cursor must both leave the remaining
// positions on the current leaf untouched, even with another leaf to read.
func TestLeafStreamStop(t *testing.T) {
	s := laneSession(t, "stop.jed", []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, k i32)",
		"INSERT INTO t SELECT g, g%2 FROM generate_series(1,20001) g",
	})
	for _, order := range []string{"ASC", "DESC"} {
		for _, limit := range []int{0, 1, 10000} {
			sql := fmt.Sprintf("SELECT id FROM t WHERE k = 1 ORDER BY id %s LIMIT %d OFFSET 2", order, limit)
			r, err := s.queryValues(sql, nil)
			if err != nil {
				t.Fatal(err)
			}
			c := r.cursor.(*streamingCursor)
			if limit == 0 {
				if c.scan != nil || r.Next() || r.Err() != nil {
					t.Fatal("LIMIT 0 started a scan")
				}
				_ = r.Close()
				continue
			}
			cur := c.scan.cur
			src := &streamLeafReads{leafSource: cur.src}
			cur.src = src
			start := r.Cost()
			want := int64(5)
			if order == "DESC" {
				want = 19997
			}
			if !r.Next() || r.Row()[0].num != want || src.reads != 1 || c.selection == nil || !c.selection.bound {
				t.Fatalf("%q: expected one leaf and a bitmap, reads %d err %v", sql, src.reads, r.Err())
			}
			fr := &cur.stack[len(cur.stack)-1]
			if fr.win1-fr.win0-(fr.hi-fr.lo) != 5 || r.Cost()-start != 11 {
				t.Fatalf("%q advanced past match, cost %d", sql, r.Cost()-start)
			}
			if limit == 1 && (r.Next() || r.Err() != nil) {
				t.Fatal("LIMIT failed to stop")
			}
			_ = r.Close()
			if r.Next() || src.reads != 1 || r.Cost()-start != 11 {
				t.Fatal("scan resumed after close")
			}
		}
	}
}
