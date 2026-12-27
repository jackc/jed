package jed

import (
	"encoding/binary"
	"testing"
)

// Exercise the internal copy-on-write boundaries independently of SQL,
// including a caller reusing its key buffer and a present zero-byte value.
func TestStagedKeysSnapshots(t *testing.T) {
	var m stagedKeys
	var buf [8]byte
	key := func(i int) []byte { binary.BigEndian.PutUint64(buf[:], uint64(i)); return buf[:] }
	const n = 8192
	for i := range n {
		if m.update(key(i), int64(i), false) != 0 {
			t.Fatalf("insert %d displaced an entry", i)
		}
	}
	snap := m.clone()
	if snap.root != m.root || m.root.children == nil {
		t.Fatal("expected shared directory")
	}
	for i := range n {
		if old := snap.update(key(i+n), 0, true); old != 0 {
			t.Fatalf("spurious match %d", i)
		}
	}
	if snap.root != m.root {
		t.Fatal("a miss copied the directory")
	}
	for i := range n {
		if i%2 == 0 {
			if old := snap.update(key(i), int64(i+1), false); old != int64(i) {
				t.Fatalf("replacement %d displaced %d", i, old)
			}
		}
		if old := m.update(key(i), 0, true); old != int64(i) {
			t.Fatalf("original %d returned %d", i, old)
		}
	}
	if !m.isEmpty() {
		t.Fatal("empty directory retained")
	}
	for i := range n {
		if old := snap.update(key(i), 0, true); old != int64(i+1-i%2) {
			t.Fatalf("snapshot %d returned %d", i, old)
		}
	}
	if !snap.isEmpty() {
		t.Fatal("snapshot did not drain")
	}
}

func TestStagedKeysFullHashCollision(t *testing.T) {
	// Force the last level and identical routing bits, independent of seed.
	var m stagedKeys
	m.update(nil, 0, false)
	for i := range stagedBucketSize + 1 {
		m.root, _ = m.edit(m.root, []byte{byte(i)}, 0, 64, int64(i+1), false)
	}
	for i := range stagedBucketSize + 1 {
		var old int64
		m.root, old = m.edit(m.root, []byte{byte(i)}, 0, 64, 0, true)
		if old != int64(i+1) {
			t.Fatalf("colliding key %d returned %d", i, old)
		}
	}
	if m.isEmpty() {
		t.Fatal("zero-size key disappeared")
	}
	m.update(nil, 0, true)
	if !m.isEmpty() {
		t.Fatal("zero-size key survived removal")
	}
}
