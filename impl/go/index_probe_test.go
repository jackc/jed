package jed

import (
	"bytes"
	"testing"
)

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
