package jed

import (
	"fmt"
	"testing"
)

func TestCTEPayloadConcurrentReaders(t *testing.T) {
	db := seededKV(t, 320)
	stmt, err := db.Prepare("WITH x AS MATERIALIZED (SELECT id,v FROM t WHERE id <= $1) " +
		"SELECT sum(v) FROM x GROUP BY id%2 ORDER BY id%2 LIMIT 1")
	if err != nil {
		t.Fatal(err)
	}
	for reader := range 8 {
		t.Run(fmt.Sprint(reader), func(t *testing.T) {
			t.Parallel()
			s := mustSession(db, SessionOptions{MaxCost: 1000000, LifetimeMaxCost: 100000000})
			defer s.Close()
			for i := range 16 {
				// Different sums on both sides of a block boundary.
				n := int64(228 + 8*reader + i)
				m := n / 2
				var sum int64
				if err := s.QueryRowPrepared(t.Context(), stmt, n).Scan(&sum); err != nil {
					t.Fatal(err)
				}
				if sum != 10*m*(m+1) {
					t.Fatalf("wrong sum %d for %d rows", sum, n)
				}
			}
		})
	}
}

func TestCTEPayloadReuse(t *testing.T) {
	// Use one local set so the test never depends on global cache hits.
	p := new(columnBuffers)
	schema := []colType{
		{Scalar: scalarInt16},
		{Scalar: scalarInt32},
		{Scalar: scalarInt64},
		{Scalar: scalarFloat32},
		{Scalar: scalarFloat64},
		{Scalar: scalarBool},
		{Scalar: scalarDecimal},
		{Scalar: scalarText},
	}
	r := &typedRelation{types: schema, storage: p}
	cols, _ := r.appendSlot()
	if p.used != 5 {
		t.Fatalf("expected only the five numeric payloads, got %d", p.used)
	}
	cols[0].i16[0], cols[1].i32[0], cols[2].i64[0] = 1, 2, 3
	cols[3].f32[0], cols[4].f64[typedBatchRows-1] = 4, 5
	cols[0].nulls[0] = 0xff
	cols[5].putBool(0, true)
	first := &cols[0].i16[0]
	p.reset()
	r = &typedRelation{types: schema, storage: p}
	cols, _ = r.appendSlot()
	if first != &cols[0].i16[0] || cols[0].missing(0) || cols[5].bit(0) != 0 {
		t.Fatal("expected reused numeric data with fresh NULL and truth maps")
	}
	if cols[0].i16[0] != 0 || cols[1].i32[0] != 0 || cols[2].i64[0] != 0 ||
		cols[3].f32[0] != 0 || cols[4].f64[typedBatchRows-1] != 0 {
		t.Fatal("previous contents survived reset")
	}
	p.reset()
	// A different projection replaces each slot, without accumulating
	// storage for each width. The overflow column must remain independent.
	for i := range len(p.lanes) + 1 {
		v := numericColumn[int64](p)
		v[0] = int64(i + 1)
	}
	if p.used != len(p.lanes) {
		t.Fatalf("used %d slots for %d lanes", p.used, len(p.lanes))
	}
	for i, slot := range p.lanes {
		if lane, ok := slot.(*numericLane[int64]); !ok || lane[0] != int64(i+1) {
			t.Fatalf("slot %d was not replaced or overlapped another column", i)
		}
	}
}

func TestCTEPayloadOwnership(t *testing.T) {
	// A nested WITH can hold both borrowed outer columns and private
	// local columns. Only the local producer's arrays may be recycled.
	typ := colType{Scalar: scalarInt32}
	outer := &typedRelation{types: []colType{typ}, storage: takeColumnBuffers()}
	cols, _, _ := outer.appendRun(typedBatchRows)
	cols[0].i32[0] = 19
	for range 2 {
		local := &typedRelation{types: []colType{typ, typ}, storage: takeColumnBuffers()}
		local.appendDense(outer, []int{0, 0})
		aliases := local.blocks[0].columns
		if &aliases[0].i32[0] != &cols[0].i32[0] || &aliases[1].i32[0] != &cols[0].i32[0] {
			t.Fatal("expected both local columns to alias the outer producer")
		}
		tail, _ := local.appendSlot()
		tail[0].i32[0], tail[1].i32[0] = 47, 53
		used := int64(local.n) * local.rowBytes()
		acct := queryAccount{used: &used, limit: used}
		releaseCteBuffers(acct, []relationBuffer{{native: local}})
		if local.storage != nil || used != 0 || cols[0].i32[0] != 19 {
			t.Fatal("releasing the local CTE damaged its parent or leaked a reservation")
		}
	}
	releaseCteBuffers(queryAccount{}, []relationBuffer{{native: outer}})
	if outer.storage != nil {
		t.Fatal("storage lifetime must not depend on query memory tracking")
	}
}
