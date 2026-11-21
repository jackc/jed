package jed

// EXPERIMENT (not part of the core's test contract). What a single-row commit writes, by page type,
// as the catalog grows: a schema of many analyzed tables beside the table being written. The
// measurements behind spec/design/catalog-tree.md §2, and with JED_CATALOG_TREE=1 its §9.
//
//	JED_FORMAT_EXP=1 go test -run TestCatalogCostExperiment -v .
//	JED_FORMAT_EXP=1 JED_CATALOG_TREE=1 go test -run TestCatalogCostExperiment -v .

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ccStore tallies the pages a commit writes by page type (format.md *Page header*; index < 2 is a meta).
type ccStore struct {
	blockStore
	pageSize int64
	byType   [9]int
	meta     int
	bytes    int64
}

func (s *ccStore) writeAt(off int64, b []byte) error {
	for o := int64(0); o < int64(len(b)); o += s.pageSize {
		if (off+o)/s.pageSize < 2 {
			s.meta++
		} else if t := b[o]; int(t) < len(s.byType) {
			s.byType[t]++
		}
	}
	s.bytes += int64(len(b))
	return s.blockStore.writeAt(off, b)
}

func (s *ccStore) reset() { *s = ccStore{blockStore: s.blockStore, pageSize: s.pageSize} }

func TestCatalogCostExperiment(t *testing.T) {
	if os.Getenv("JED_FORMAT_EXP") == "" {
		t.Skip("set JED_FORMAT_EXP=1")
	}
	ctx := context.Background()
	db, err := Create(CreateOptions{Path: filepath.Join(t.TempDir(), "cat.jed"), SkipFsync: true, Locking: LockingNone})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ex := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	ex("CREATE TABLE big (id bigint PRIMARY KEY, v integer)")
	ex("INSERT INTO big SELECT g, 0 FROM generate_series(1, 100000) g")
	ex("CREATE TABLE small (id bigint PRIMARY KEY, v integer)")
	ex("INSERT INTO small SELECT g, 0 FROM generate_series(1, 200) g")
	ex("CREATE SEQUENCE sq")

	var cc *ccStore
	st := db.core.storage
	if err := st.paging.withPager(func(p *pager) error {
		cc = &ccStore{blockStore: p.store, pageSize: int64(p.pageSize)}
		p.store = cc
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	const n = 200
	next := int64(1_000_000)
	lane := func(label string, commit func(i int)) {
		commit(-1) // the first commit after a schema change rewrites the catalog whatever the lane
		cc.reset()
		t0 := time.Now()
		for i := 0; i < n; i++ {
			commit(i)
		}
		us := float64(time.Since(t0).Microseconds()) / n
		per := func(c int) float64 { return float64(c) / n }
		fmt.Printf("  %-34s %7.0f us  %7.1f KiB | catalog %6.2f  leaf %5.2f  interior %5.2f  free-list %5.2f  manifest %5.2f  meta %4.2f\n",
			label, us, float64(cc.bytes)/n/1024, per(cc.byType[pageCatalog]), per(cc.byType[2]), per(cc.byType[3]), per(cc.byType[7]), per(cc.byType[8]), per(cc.meta))
	}
	lanes := func(title string) {
		if catTreeOn() {
			nodes := 0
			if cs := db.core.roots.Load().committed.stores[catStoreKey]; cs != nil {
				nodes = cs.NodeCount()
			}
			fmt.Printf("%s (catalog tree: %d nodes)\n", title, nodes)
		} else {
			var catPages uint32
			if st.paging.cat != nil {
				catPages = uint32(len(st.paging.cat.payloads))
			}
			fmt.Printf("%s (catalog chain: %d pages)\n", title, catPages)
		}
		lane("UPDATE big (interior root)", func(i int) { ex("UPDATE big SET v = $2 WHERE id = $1", int64((i+2)*397%100000+1), int32(i)) })
		lane("UPDATE small (root is a leaf)", func(i int) { ex("UPDATE small SET v = $2 WHERE id = $1", int64((i+2)*7%200+1), int32(i)) })
		lane("INSERT INTO big", func(i int) { next++; ex("INSERT INTO big (id, v) VALUES ($1, $2)", next, int32(i)) })
		lane("SELECT nextval('sq')", func(i int) { ex("SELECT nextval('sq')") })
	}

	lanes("3 objects")
	const tables = 40
	for i := 0; i < tables; i++ {
		ex(fmt.Sprintf("CREATE TABLE t%d (id bigint PRIMARY KEY, a text, b text, c text, d integer, e integer, f bigint, g text)", i))
		ex(fmt.Sprintf("INSERT INTO t%d SELECT g, md5(CAST(g AS text)), md5(CAST(g*7 AS text)), md5(CAST(g*13 AS text)), g, g*3, g*5, md5(CAST(g*17 AS text)) FROM generate_series(1, 2000) g", i))
	}
	lanes(fmt.Sprintf("+ %d tables of 8 columns, not analyzed", tables))
	for i := 0; i < tables; i++ {
		ex(fmt.Sprintf("ANALYZE t%d", i))
	}
	lanes(fmt.Sprintf("+ %d tables of 8 columns, analyzed", tables))
}
