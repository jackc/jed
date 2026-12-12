package jed

import (
	"bytes"
	"encoding/binary"
	"path/filepath"
	"slices"
	"testing"
)

// Count physical reads to GiST page offsets across the normal load and query paths.
// From-scratch images have an empty commit manifest, so a recovery checksum read
// cannot accidentally count as an index traversal.
type gistCountingStore struct {
	blockStore
	pageSize             uint32
	index                map[uint32]bool
	reads, writes, pages int
}

func (s *gistCountingStore) readAt(off int64, length int) ([]byte, error) {
	if off%int64(s.pageSize) == 0 && length == int(s.pageSize) && s.index[uint32(off/int64(s.pageSize))] {
		s.reads++
	}
	return s.blockStore.readAt(off, length)
}

func (s *gistCountingStore) writeAt(off int64, block []byte) error {
	if len(block) == int(s.pageSize) && (block[0] == pageGistLeaf || block[0] == pageGistInterior) {
		s.writes++
	}
	return s.blockStore.writeAt(off, block)
}

func openCountingGistImage(t *testing.T, img []byte, pageSize uint32, env *Environment) (*engine, *gistCountingStore) {
	t.Helper()
	store := &gistCountingStore{blockStore: newMemoryBlockStore(img), pageSize: pageSize, index: map[uint32]bool{}}
	for off := int(pageSize) * 2; off < len(img); off += int(pageSize) {
		if img[off] == pageGistLeaf || img[off] == pageGistInterior {
			store.index[uint32(off/int(pageSize))] = true
			store.pages++
		}
	}
	pgr, err := pagerFromStore(store)
	if err != nil {
		t.Fatal(err)
	}
	db, err := loadEnginePaged(pgr, int(pageSize)*2, env)
	if err != nil {
		t.Fatal(err)
	}
	if store.pages == 0 || store.reads != 0 {
		t.Fatalf("open read %d of %d GiST pages", store.reads, store.pages)
	}
	return db, store
}

func TestGistDiskProbe(t *testing.T) {
	s := gistScalarTableDB(t)
	defer s.Close()
	run(t, s, "INSERT INTO t SELECT i::i32, i::i32 FROM generate_series(100,399) AS s(i)")
	img, err := s.toImage(goldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	db, io := openCountingGistImage(t, img, goldenPageSize, goldenEnv())
	out, err := queryOutcome(db, "SELECT id FROM t WHERE room = 255 ORDER BY id", nil)
	if err != nil || len(out.Rows) != 1 || out.Rows[0][0].num != 255 {
		t.Fatalf("point probe: %v, %v", out, err)
	}
	if io.reads == 0 || io.reads >= io.pages/2 {
		t.Fatalf("point probe read %d of %d GiST pages", io.reads, io.pages)
	}
	// Damage a page that opening did not need. The access that faults it must
	// report the checksum error, even on a repeated probe on the same handle.
	root := db.readSnap().gistTreeFor("t_room_gist").root.disk.ref.page
	img[int(root)*goldenPageSize+pageHeader] ^= 1
	db, _ = openCountingGistImage(t, img, goldenPageSize, goldenEnv())
	for range 2 {
		if _, err := queryOutcome(db, "SELECT id FROM t WHERE room = 255", nil); !isCorruption(err) {
			t.Fatalf("corrupt GiST page: %v", err)
		}
	}
}

// A legal host union can add metadata each time it is called. Its containing
// bound must be recomputed from its child's entries, in their original order.
func TestGistDiskCoveringUnionWithMergeDepth(t *testing.T) {
	env := bandEnv(t, "band_ops", bandComponent, 0)
	op := env.hosts.hostType("band").gist
	previous := op.union
	op.union = func(a, b []byte) []byte {
		var da, db byte
		if len(a) > 16 {
			da = a[16]
		}
		if len(b) > 16 {
			db = b[16]
		}
		return append(previous(a[:16], b[:16]), max(da, db)+1)
	}
	db, err := CreateMemory(MemoryOptions{Environment: env})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wantHostOK(t, db, "CREATE TABLE b (id i64 PRIMARY KEY,v band)")
	wantHostOK(t, db, "INSERT INTO b SELECT i,(i * 10)::text::band FROM generate_series(1,96) s(i)")
	wantHostOK(t, db, "CREATE INDEX b_v ON b USING gist(v)")
	img, err := db.toImage(db.PageSize(), 1)
	if err != nil {
		t.Fatal(err)
	}
	disk, _ := openCountingGistImage(t, img, db.PageSize(), env)
	out, err := queryOutcome(disk, bandQuery, nil)
	if err != nil || len(out.Rows) != 1 || out.Rows[0][0].num != 1 {
		t.Fatalf("covering union probe: %v, %v", out, err)
	}
	var found []int64
	tree := disk.readSnap().gistTreeFor("b_v")
	if err := tree.root.walk(map[uint32]bool{}, nil, nil, func(e gistLeafEntry) error { found = append(found, decodeInt(scalarInt64, e.skey)); return nil }); err != nil {
		t.Fatal(err)
	}
	slices.Sort(found)
	if len(found) != 96 || found[0] != 1 || found[95] != 96 {
		t.Fatal(found)
	}
}

func TestGistDiskVisitedPageBudget(t *testing.T) {
	s := gistRangeTableDB(t)
	defer s.Close()
	img, err := s.toImage(goldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	db, _ := openCountingGistImage(t, img, goldenPageSize, goldenEnv())
	store := db.readSnap().indexStore("t_r_gist").clone()
	if err := store.restoreCanonicalGistStore(); err != nil {
		t.Fatal(err)
	}
	disk := db.readSnap().gistTreeFor("t_r_gist")
	resident, err := buildGistFromStore(disk.ops, store)
	if err != nil {
		t.Fatal(err)
	}
	for _, tree := range []*gistTree{disk, resident} {
		m := costMeter{query: queryAccount{used: new(int64), limit: memoryEntry + 4}}
		_, _, _, err = tree.search([]gistQuery{{any: true}}, []gistStrategy{gistOverlaps}, &m)
		if err == nil || err.(*EngineError).Code() != "54P05" || *m.query.used != 0 {
			t.Fatalf("visited-page memory: %v, held %d", err, *m.query.used)
		}
	}
}

// A stale opclass has the framing of a valid GiST key, but no usable
// callbacks. A full rewrite must keep every opaque interior and leaf bound.
func TestGistCopyStaleOpclass(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stale.jed")
	createBandFile(t, path)
	env := bandEnv(t, "band_ops", "", 2)
	env.hosts.hostType("band").gist.union = func(_, _ []byte) []byte {
		t.Fatal("replacement class saw stored bytes")
		return nil
	}
	db, err := Open(path, OpenOptions{SkipFsync: true, Environment: env, ScratchEncryption: ScratchEncryptionOn})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	before, err := db.toImage(db.PageSize(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Compact(t.Context(), "main"); err != nil {
		t.Fatal(err)
	}
	if err := db.Rekey(t.Context(), "main", KeyCredential([32]byte{7}), Argon2Params{}); err != nil {
		t.Fatal(err)
	}
	after, err := db.toImage(db.PageSize(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("opaque index changed across compaction and rekey")
	}
}

// The shared scalar fixture has equal-size entries, a two-level root and leaves
// containing multiple keys. Recompute CRCs to exercise the structural checks.
func TestGistCopyRejectsMalformedPages(t *testing.T) {
	s := gistScalarTableDB(t)
	defer s.Close()
	image, err := s.toImage(goldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		pageType byte
	}{
		{"repeated child", pageGistInterior}, {"unordered leaf", pageGistLeaf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := bytes.Clone(image)
			for off := goldenPageSize * 2; off < len(bad); off += goldenPageSize {
				pg, err := parsePage(bad[off : off+goldenPageSize])
				if err != nil {
					t.Fatal(err)
				}
				if pg.pageType != tc.pageType || pg.itemCount < 2 {
					continue
				}
				boundEnd := 2 + int(binary.BigEndian.Uint16(pg.payload))
				firstLen := boundEnd + 4 // unencrypted interior child ref
				if tc.pageType == pageGistLeaf {
					firstLen = boundEnd + 2 + int(binary.BigEndian.Uint16(pg.payload[boundEnd:]))
					first := bytes.Clone(pg.payload[:firstLen])
					copy(pg.payload[:firstLen], pg.payload[firstLen:firstLen*2])
					copy(pg.payload[firstLen:], first)
				} else {
					copy(pg.payload[firstLen:firstLen*2], pg.payload[:firstLen])
				}
				refreshGoldenPageCRC(bad, off)
				db, err := loadEngine(bad, goldenEnv())
				if err != nil {
					t.Fatalf("lazy open: %v", err)
				}
				if _, err = db.toImage(goldenPageSize, 2); !isCorruption(err) {
					t.Fatalf("copy returned %v; want XX001", err)
				}
				return
			}
			t.Fatal("fixture has no suitable GiST page")
		})
	}
}
