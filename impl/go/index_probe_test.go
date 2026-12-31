package jed

import (
	"bytes"
	"testing"
)

// Compare the actual bytes against the general tuple builder, including
// a driver whose global column ordinals differ from its local slots.
func TestColumnPointKey(t *testing.T) {
	var db engine
	types := []colType{{}, {Scalar: scalarInt64}, {Scalar: scalarText}}
	pk := &pkBoundPlan{memberCount: 2, eqCols: []pkEqCol{
		{colType: scalarText, srcs: []*rExpr{{kind: reColumn, index: 2}}},
		{colType: scalarInt16, srcs: []*rExpr{{kind: reColumn, index: 1}}},
	}}
	x := typedLoop{base: 1, typedMatches: &typedMatches{}}
	x.touched[1], x.touched[2] = true, true
	b := typedBlock{columns: make([]batchColumn, 2)}
	if !initBlockColumns(b.columns, types[1:], false, nil) || !x.bindColumnPoint(pk, types) {
		t.Fatal("failed to bind mixed point key")
	}
	for i, row := range []storedRow{
		{NullValue(), IntValue(-32768), TextValue("")},
		{NullValue(), IntValue(32767), TextValue("longer than one word λ")},
		{NullValue(), IntValue(32768), TextValue("miss")},
		{NullValue(), NullValue(), TextValue("null")},
		{NullValue(), IntValue(1), NullValue()},
		{NullValue(), IntValue(-1), TextValue("next")},
	} {
		for j := range b.columns {
			b.columns[j].put(i, row[j+1])
		}
		want, _, _, empty := db.buildPKEqualityPrefix(pk, nil, nil, row, nil)
		got := x.pointKey(&b, i)
		if (got == nil) != empty || !bytes.Equal(got, want) {
			t.Fatalf("row %d: key %x, want %x, empty %t", i, got, want, empty)
		}
	}
	pk.eqCols[0].srcs = append(pk.eqCols[0].srcs, &rExpr{kind: reParam})
	if x.bindColumnPoint(pk, types) {
		t.Fatal("ignored a second equality constraint")
	}
}

// SQL cannot distinguish a verified one-leaf descent from a new walk.
// The first and last children here inherit an ancestor's separator.
func TestProbeLeafFences(t *testing.T) {
	leaf := func(s string) childRef {
		n := &pnode{}
		for _, c := range []byte(s) {
			n.keys = append(n.keys, []byte{c})
		}
		return residentRef(n)
	}
	branch := func(split string, l, r childRef) childRef {
		return residentRef(&pnode{keys: [][]byte{[]byte(split)}, children: []childRef{l, r}})
	}
	store := &tableStore{rows: pMap{root: branch("m", branch("e", leaf("ad"), leaf("fgk")), branch("s", leaf("mnr"), leaf("su"))).node}}
	tree := &store.rows
	var probe probeWindow
	key := []byte{0}
	for _, c := range []byte("aaddfkkllmmmqsurtzbab") {
		key[0] = c // mutate the same encoder scratch after each probe
		want, slot, pages, err := tree.pointSlot(key, nil)
		got, i, n, e := probe.point(tree, nil, key)
		if err != nil || e != nil || slot != i || n != pages || slot >= 0 && got != want {
			t.Fatalf("%q: point slot %d/%d pages %d/%d", key, i, slot, n, pages)
		}
	}
	var g indexGather
	g.index = store
	m := &costMeter{}
	check := func(b keyBound, prefix bool) {
		t.Helper()
		var want, got []byte
		_, nodes, err := tree.foldScan(b, nil, func(n *pnode, i int) error { want = append(want, n.keyAt(i)...); return nil })
		before := m.Accrued
		e := g.scan(b, true, prefix, m, func(k []byte) error { got = append(got, k...); return nil })
		if err != nil || e != nil || !bytes.Equal(got, want) || m.Accrued-before != int64(nodes)*costs.PageRead {
			t.Fatalf("%+v: got %q cost %d, want %q and %d pages", b, got, m.Accrued-before, want, nodes)
		}
	}
	for _, c := range []byte("aaefgllmmqrssuuzadc") {
		key[0] = c
		check(keyBound{lo: key, loInc: true, hi: []byte{c + 1}}, true)
	}
	for _, lo := range []byte("adefklmnrsuz") {
		for _, hi := range []byte("deklmnsuz") {
			if lo >= hi {
				continue
			}
			for flags := range 4 {
				check(keyBound{lo: []byte{lo}, loInc: flags&1 != 0, hi: []byte{hi}, hiInc: flags&2 != 0}, false)
			}
		}
	}
}
