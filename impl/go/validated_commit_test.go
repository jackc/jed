package jed

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"testing"
)

type growthRecorder struct {
	*recordingStore
	full int
}

func (r *growthRecorder) stageSlack(off int64, n int) error {
	return r.writeAt(off, make([]byte, n))
}

func (r *growthRecorder) syncGrowth() error {
	r.full++
	return r.sync()
}

func TestCommitGrowthWritesOnlySlack(t *testing.T) {
	const ps = 256
	image, err := newSnapshot(NewEnvironment()).ToImage(ps, 1)
	if err != nil {
		t.Fatal(err)
	}
	db, rec, base := recordedCommitEngine(t, image)
	r := &growthRecorder{recordingStore: rec}
	if err := db.paging.withPager(func(p *pager) error {
		p.store = r
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Compare the entire file, including preallocated bytes, to a host
	// that reserves space separately. Exercise both manifest forms.
	ref, _, expected := recordedCommitEngine(t, image)
	for i, sql := range []string{
		"CREATE TABLE t (id bigint PRIMARY KEY, v text)",
		"INSERT INTO t VALUES (0, 'a')",
		"INSERT INTO t SELECT g, 'abcdefghijklmnopqrstuv' || g::text FROM generate_series(1,3000) g",
	} {
		prior := base.image()
		rec.ops, r.full = nil, 0
		mustExec(t, ref, sql)
		mustExec(t, db, sql)
		got := base.image()
		if !bytes.Equal(got, expected.image()) {
			t.Fatalf("step %d: staged growth changed bytes", i)
		}
		meta, err := selectMeta(got, ps)
		if err != nil {
			t.Fatal(err)
		}
		high := int64(meta.pageCount) * ps
		syncs, slack := 0, 0
		for _, op := range rec.ops {
			switch op.kind {
			case opSetSize:
				t.Fatal("redundant reserve during file commit")
			case opSync:
				syncs++
			case opWrite:
				if op.off >= high {
					slack += len(op.data)
					if op.off != high || !bytes.Equal(op.data, make([]byte, len(op.data))) {
						t.Fatal("incorrect tail fill")
					}
				} else if len(op.data) != ps {
					t.Fatal("extra write in page range")
				}
			}
		}
		wantFull, wantSlack := 0, 0
		if len(got) > len(prior) {
			wantFull, wantSlack = 1, len(got)-int(high)
		}
		if syncs != 1 || r.full != wantFull || slack != wantSlack || rec.ops[len(rec.ops)-1].kind != opSync {
			t.Fatalf("step %d: syncs %d, full %d/%d, slack %d/%d", i, syncs, r.full, wantFull, slack, wantSlack)
		}
		if i == 2 && (meta.manifestPages == 0 || wantFull == 0) {
			t.Fatal("expected growing file with overflow manifest")
		}
	}
}

func TestCompleteManifestWithSelfFreeingDependenciesIsCorrupt(t *testing.T) {
	image, err := os.ReadFile("../../spec/fileformat/fixtures/cow_invalid_free_list.jed")
	if err != nil {
		t.Fatal(err)
	}
	_, err = loadEngine(image, NewEnvironment())
	engineErr, ok := err.(*EngineError)
	if !ok || engineErr.Code() != "XX001" {
		t.Fatalf("complete manifest with corrupt free-list must fail after selection: %v", err)
	}
}

func TestCommitCRC64ECMA182Vector(t *testing.T) {
	if got := commitCRC64(0, []byte("123456789")); got != 0x6C40DF5F0B497347 {
		t.Fatalf("CRC64/ECMA-182: %016x", got)
	}
}

func recordedCommitEngine(t *testing.T, image []byte) (*engine, *recordingStore, *memoryBlockStore) {
	t.Helper()
	base := newMemoryBlockStore(image)
	rec := &recordingStore{base: base}
	p, err := pagerFromStore(rec)
	if err != nil {
		t.Fatal(err)
	}
	db, err := loadEnginePaged(p, cacheBudget(defaultCacheBytes), NewEnvironment())
	if err != nil {
		t.Fatal(err)
	}
	db.path = "recorded-validated-commit.jed"
	return db, rec, base
}

func TestIncompleteEqualTxidSiblingCannotBecomeDurabilityFloor(t *testing.T) {
	for _, txid := range []uint64{1, 2} {
		t.Run(fmt.Sprintf("txid=%d", txid), func(t *testing.T) {
			const pageSize = 256
			image, err := newSnapshot(NewEnvironment()).ToImage(pageSize, txid)
			if err != nil {
				t.Fatal(err)
			}
			// Make the parity slot header-valid but incomplete. The opposite slot is the
			// only complete generation, so the next commit must preserve it.
			badSlot := int(txid & 1)
			goodSlot := badSlot ^ 1
			bad := image[badSlot*pageSize : (badSlot+1)*pageSize]
			root := binary.BigEndian.Uint32(bad[20:24])
			binary.BigEndian.PutUint32(bad[40:44], 1)
			binary.BigEndian.PutUint32(bad[64:68], root)
			digest := binary.BigEndian.Uint32(image[int(root)*pageSize+12:])
			binary.BigEndian.PutUint32(bad[68:72], digest^1)
			binary.BigEndian.PutUint32(bad[32:36], metaCRC(bad))
			if _, ok := parseMeta(bad); !ok {
				t.Fatal("crafted sibling must pass header validation")
			}
			good := append([]byte(nil), image[goodSlot*pageSize:(goodSlot+1)*pageSize]...)
			db, rec, base := recordedCommitEngine(t, image)
			mustExec(t, db, "CREATE TABLE after_recovery (id i32 PRIMARY KEY)")
			metaWrites := 0
			for _, op := range rec.ops {
				if op.kind == opWrite && op.off < 2*pageSize {
					metaWrites++
					if op.off != int64(badSlot*pageSize) {
						t.Fatalf("overwrote only complete fallback in slot %d", goodSlot)
					}
				}
			}
			if metaWrites != 1 {
				t.Fatalf("meta writes = %d, want one", metaWrites)
			}
			if string(base.image()[goodSlot*pageSize:(goodSlot+1)*pageSize]) != string(good) {
				t.Fatal("complete fallback changed")
			}
			// All body writes survive, but the successor meta is torn beyond its header.
			crashed := base.image()
			clear(crashed[badSlot*pageSize+32 : (badSlot+1)*pageSize])
			recovered, err := loadEngine(crashed, NewEnvironment())
			if err != nil || recovered.committed.txid != txid {
				t.Fatalf("torn successor failed to recover txid %d: %v", txid, err)
			}
		})
	}
}

func TestValidatedCommitUsesOneBarrierAndPoisonsFailedWriter(t *testing.T) {
	image, err := newSnapshot(NewEnvironment()).ToImage(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	db, rec, base := recordedCommitEngine(t, image)
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	rec.ops = nil
	mustExec(t, db, "INSERT INTO t VALUES (1)")
	syncs := 0
	for _, op := range rec.ops {
		if op.kind == opSync {
			syncs++
		}
	}
	if syncs != 1 {
		t.Fatalf("steady commit barriers = %d, want one", syncs)
	}
	m, err := selectMeta(base.image(), 256)
	if err != nil || m.dirtyCount == 0 || m.manifestPages != 0 {
		t.Fatalf("small commit should use inline manifest: %+v %v", m, err)
	}
	armCommitFault(t, db, commitFault{point: faultSync, n: 1, tearBytes: -1})
	if _, err := execute(db, "INSERT INTO t VALUES (2)"); err == nil {
		t.Fatal("expected sync fault")
	}
	n := len(rec.ops)
	if _, err := execute(db, "INSERT INTO t VALUES (3)"); err == nil {
		t.Fatal("failed writer accepted another commit")
	}
	if len(rec.ops) != n {
		t.Fatal("poisoned writer issued more storage operations")
	}
	recovered, recoveryLog, _ := recordedCommitEngine(t, base.image())
	mustExec(t, recovered, "INSERT INTO t VALUES (4)")
	if len(recoveryLog.ops) == 0 || recoveryLog.ops[0].kind != opSync {
		t.Fatal("adopted manifest must sync before first new write")
	}
	recoveryLog.ops = nil
	mustExec(t, recovered, "INSERT INTO t VALUES (5)")
	if recoveryLog.ops[0].kind == opSync {
		t.Fatal("recovery barrier repeated for locally acknowledged generation")
	}
}

func TestSerializationErrorLeavesWriterUsable(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovered=%v", recovered), func(t *testing.T) {
			image, err := newSnapshot(NewEnvironment()).ToImage(256, 1)
			if err != nil {
				t.Fatal(err)
			}
			db, rec, base := recordedCommitEngine(t, image)
			mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
			if recovered {
				db, rec, _ = recordedCommitEngine(t, base.image())
			}
			rec.ops = nil
			// A CHECK text longer than its u16 length field cannot be serialized (0A000).
			long := strings.Repeat("x", 70_000)
			_, err = execute(db, "CREATE TABLE wide (c text CHECK (c <> '"+long+"'))")
			if e, ok := err.(*EngineError); !ok || e.Code() != "0A000" {
				t.Fatalf("expected serialization size error, got %v", err)
			}
			if len(rec.ops) != 0 {
				t.Fatalf("serialization failure mutated storage: %v", rec.ops)
			}
			mustExec(t, db, "INSERT INTO t VALUES (1)")
			if recovered && rec.ops[0].kind != opSync {
				t.Fatal("successful successor must still stabilize the adopted generation first")
			}
		})
	}
}

func TestValidatedManifestRejectsStaleChecksummedBodyAndBrokenChain(t *testing.T) {
	prior, ops, priorIDs, postIDs := recordFatCommit(t)
	complete := applyCrash(prior, ops, len(ops), -1, 0)
	m, err := selectMeta(complete, 256)
	if err != nil {
		t.Fatal(err)
	}
	if m.manifestPages == 0 {
		t.Fatal("fat commit must overflow the inline manifest")
	}
	slot := int(m.txid&1) * 256
	firstBody := binary.BigEndian.Uint32(complete[slot+64:])
	stale := append([]byte(nil), complete...)
	page := stale[int(firstBody)*256 : int(firstBody+1)*256]
	page[pageHeader] ^= 0x40
	binary.BigEndian.PutUint32(page[12:], pageCRC(page))
	ids, err := guardedScanIDs(stale)
	if err != nil || !equalIDs(ids, priorIDs) {
		t.Fatalf("internally valid wrong body must reject newest manifest: %v %v", ids, err)
	}
	for n := uint32(0); n < m.manifestPages; n++ {
		broken := append([]byte(nil), complete...)
		id := m.manifestHead
		for j := uint32(0); j < n; j++ {
			id = binary.BigEndian.Uint32(broken[int(id)*256+8:])
		}
		broken[int(id)*256+32] ^= 1
		ids, err := guardedScanIDs(broken)
		if err != nil || !equalIDs(ids, priorIDs) {
			t.Fatalf("broken manifest page %d must fall back: %v %v", n, ids, err)
		}
	}
	assertRecovers(t, complete, priorIDs, postIDs, "complete overflowing commit")
}

func TestValidatedManifestDependenciesAreNotReusedUntilNextGeneration(t *testing.T) {
	image, err := newSnapshot(NewEnvironment()).ToImage(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	db, rec, base := recordedCommitEngine(t, image)
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, pad text)")
	var sql strings.Builder
	sql.WriteString("INSERT INTO t VALUES ")
	for i := 1; i <= 100; i++ {
		if i > 1 {
			sql.WriteString(",")
		}
		fmt.Fprintf(&sql, "(%d, 'a long enough string to make several leaf pages %d')", i, i)
	}
	mustExec(t, db, sql.String())
	for round := 0; round < 40; round++ {
		prior := base.image()
		previous, err := selectMeta(prior, 256)
		if err != nil {
			t.Fatal(err)
		}
		rec.ops = nil
		mustExec(t, db, fmt.Sprintf("UPDATE t SET pad='round %d with many dirty leaves and overflow manifest pages ' || id::text", round))
		current, err := selectMeta(base.image(), 256)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if current.manifestPages == 0 {
			t.Fatal("large update must retain overflowing manifest")
		}
		free := make(map[uint32]bool)
		for _, id := range db.freePages {
			free[id] = true
		}
		raw := base.image()[int(current.txid&1)*256:][:256]
		check := func(entries []byte, n uint32) {
			for i := uint32(0); i < n; i++ {
				if id := binary.BigEndian.Uint32(entries[int(i)*manifestEntrySize:]); free[id] {
					t.Fatalf("manifest dependency %d is reusable", id)
				}
			}
		}
		check(raw[64:], min(current.dirtyCount, uint32(manifestInlineCapacity(256, plainCap(256)))))
		for id := current.manifestHead; id != 0; {
			if free[id] {
				t.Fatalf("manifest page %d is reusable", id)
			}
			b := base.image()[int(id)*256:][:256]
			check(b[32:], binary.BigEndian.Uint32(b[4:]))
			id = binary.BigEndian.Uint32(b[8:])
		}
		crashed := applyCrash(prior, rec.ops, len(rec.ops)-1, -1, 1)
		fallback, err := selectMeta(crashed, 256)
		if err != nil || fallback.txid != previous.txid {
			t.Fatalf("reuse round %d lost fallback: %+v %v", round, fallback, err)
		}
	}
}

func TestValidatedAllocatorRejectsPageHighWaterOverflow(t *testing.T) {
	_, err := newSnapshot(NewEnvironment()).incrementalImage(256, ^uint32(0), nil, true, nil)
	if e, ok := err.(*EngineError); !ok || e.Code() != "54000" {
		t.Fatalf("body high-water overflow: %v", err)
	}
	_, _, _, _, err = serializeFreeList([]uint32{2, 3}, nil, plainSealer(256), ^uint32(0))
	if e, ok := err.(*EngineError); !ok || e.Code() != "54000" {
		t.Fatalf("free-list high-water overflow: %v", err)
	}
}

// TestMetaReservedFieldRejected — bytes 60–63 of a meta slot are reserved zero (format.md *Meta
// page*), and slot selection validates the reserved fields, so a slot with a bit set there is not a
// valid candidate. Every implementation must agree: verify.rb and the TS core have always rejected
// one, and a core that accepted it would recover a different generation than the reference does from
// the same damaged file. Per-core because it is a byte-level loader check with no SQL-visible form
// (CLAUDE.md §10).
func TestMetaReservedFieldRejected(t *testing.T) {
	const pageSize = 256
	image, err := newSnapshot(NewEnvironment()).ToImage(pageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	slot := append([]byte(nil), image[:pageSize]...)
	if _, ok := parseMeta(slot); !ok {
		t.Fatal("the unmodified slot must validate")
	}
	for _, bits := range []uint32{1, 1 << 31, 0xFFFFFFFF} {
		binary.BigEndian.PutUint32(slot[60:64], bits)
		binary.BigEndian.PutUint32(slot[32:36], metaCRC(slot))
		if _, ok := parseMeta(slot); ok {
			t.Fatalf("a slot with reserved bytes %#08x accepted", bits)
		}
	}
	binary.BigEndian.PutUint32(slot[60:64], 0)
	binary.BigEndian.PutUint32(slot[32:36], metaCRC(slot))
	if _, ok := parseMeta(slot); !ok {
		t.Fatal("the restored slot must validate again")
	}
}
