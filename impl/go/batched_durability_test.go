package jed

// Batched durability under synchronous = off (spec/design/validated-cow.md §4): host-API and byte-level
// assertions the corpus cannot express — barrier counts, meta-slot placement, the batch cap, close's
// flush, byte identity between the background and inline cap flush, and the time-based flush (§4.1) on
// a manual clock. Crash recovery under relaxed mode is the simulator's
// (spec/design/simulation-testing.md, the relaxed profile).

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// relaxedDB is a relaxed database with no time-based flush, so wall time never moves a flush.
func relaxedDB(t *testing.T, path string, pageSize uint32, inline bool) *Database {
	t.Helper()
	return relaxedDBTimed(t, path, pageSize, inline, 0, nil)
}

// relaxedDBTimed is a relaxed database whose batches end intervalMs after they start on env's clock.
func relaxedDBTimed(t *testing.T, path string, pageSize uint32, inline bool, intervalMs uint64, env *Environment) *Database {
	t.Helper()
	interval := millisDuration(intervalMs)
	db, err := Create(path, CreateOptions{PageSize: pageSize, Open: OpenOptions{Synchronous: SynchronousOff, FlushInterval: &interval, Environment: env}})
	if err != nil {
		t.Fatal(err)
	}
	st := db.core.storage
	st.mu.Lock()
	st.inlineFlush = inline
	st.mu.Unlock()
	return db
}

func metaTxidAt(t *testing.T, path string, slot int) uint64 {
	t.Helper()
	img, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ps := int(binary.BigEndian.Uint32(img[8:12]))
	return binary.BigEndian.Uint64(img[slot*ps+12 : slot*ps+20])
}

func TestRelaxedCommitsDeferTheBarrier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relaxed.jed")
	db := relaxedDB(t, path, 0, false)
	mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v text)")
	count := countCommitIO(t, db.core.storage)
	for i := 1; i <= 10; i++ {
		mustExecDB(t, db, "INSERT INTO t VALUES ("+strconv.Itoa(i)+", 'x')")
	}
	if count.syncs != 0 {
		t.Fatalf("relaxed commits issued %d barriers below the batch cap, want 0", count.syncs)
	}
	// Every pending commit writes the slot that does not hold the floor (create's txid 1 in slot 1).
	if got := metaTxidAt(t, path, 0); got != db.txid() {
		t.Fatalf("slot 0 holds txid %d, want the newest pending commit %d", got, db.txid())
	}
	if got := metaTxidAt(t, path, 1); got != 1 {
		t.Fatalf("slot 1 holds txid %d, want the floor (txid 1)", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if count.syncs != 1 {
		t.Fatalf("close issued %d barriers, want the one flush", count.syncs)
	}
	reopened, err := Open(path, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	rows := queryInts(t, reopened, "SELECT count(*) FROM t")
	if rows != 10 {
		t.Fatalf("reopened database has %d rows, want 10", rows)
	}
}

func TestRelaxedBatchCapFlushesInBackgroundWithSameBytes(t *testing.T) {
	dir := t.TempDir()
	images := map[bool][]byte{}
	barriers := map[bool]int{}
	for _, inline := range []bool{false, true} {
		path := filepath.Join(dir, "cap"+strconv.FormatBool(inline)+".jed")
		db := relaxedDB(t, path, 256, inline)
		mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v text)")
		mustExecDB(t, db, "CREATE INDEX t_v ON t (v)")
		count := countCommitIO(t, db.core.storage)
		for i := 1; i <= 120; i++ {
			mustExecDB(t, db, "INSERT INTO t VALUES ("+strconv.Itoa(i)+", repeat('v', "+strconv.Itoa(i%40)+"))")
			if i%7 == 0 {
				mustExecDB(t, db, "DELETE FROM t WHERE id = "+strconv.Itoa(i-3))
			}
		}
		st := db.core.storage
		st.mu.Lock()
		_ = st.awaitFlush()
		st.mu.Unlock()
		barriers[inline] = count.syncs
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		img, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		images[inline] = img
	}
	if barriers[true] == 0 || barriers[true] != barriers[false] {
		t.Fatalf("cap flushes: inline %d, background %d — want equal and nonzero", barriers[true], barriers[false])
	}
	if !bytes.Equal(images[true], images[false]) {
		t.Fatal("background and inline cap flushes wrote different files")
	}
}

// TestRelaxedBatchReusesOnlyTheFloorsFreePages churns updates through several batches: a commit inside
// a batch may reuse only pages free at the floor, never one freed during the batch, and no free list
// may hold a pending page (validated-cow.md §4 rules 3 and 4). The file must also stop growing: each
// batch's orphans become reusable once a flush moves the floor past them.
func TestRelaxedBatchReusesOnlyTheFloorsFreePages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reuse.jed")
	db := relaxedDB(t, path, 256, true)
	defer db.Close()
	mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v text)")
	for i := 1; i <= 40; i++ {
		mustExecDB(t, db, "INSERT INTO t VALUES ("+strconv.Itoa(i)+", repeat('v', 30))")
	}
	st := db.core.storage
	state := func() (pending map[uint32]uint64, free []uint32, floorFree map[uint32]bool, pageCount uint32) {
		st.mu.Lock()
		defer st.mu.Unlock()
		_ = st.paging.withPager(func(p *pager) error {
			pending = make(map[uint32]uint64, len(p.pending))
			for k, v := range p.pending {
				pending[k] = v
			}
			return nil
		})
		return pending, append([]uint32(nil), st.freePages...), st.floorFree, st.pageCount
	}
	var midway uint32
	for i := 0; i < 400; i++ {
		before, _, floorFree, highWater := state()
		mustExecDB(t, db, "UPDATE t SET v = repeat('"+string(rune('a'+i%26))+"', 30) WHERE id = "+strconv.Itoa(1+i%40))
		after, free, _, _ := state()
		for _, f := range free {
			if _, ok := after[f]; ok {
				t.Fatalf("update %d: the free list holds pending page %d", i, f)
			}
		}
		if i == 200 {
			midway = st.pageCount
		}
		if len(before) == 0 || len(after) == 0 {
			continue // the batch's first commit plans as under synchronous = on; or a cap flush followed
		}
		for pg := range after {
			if _, old := before[pg]; old || pg >= highWater {
				continue
			}
			if !floorFree[pg] {
				t.Fatalf("update %d reused page %d, which was not free at the floor", i, pg)
			}
		}
	}
	if st.pageCount > midway+uint32(manifestInlineCapacity(256, plainCap(256)))*2 {
		t.Logf("pages at 200: %d, at 400: %d", midway, st.pageCount)
		t.Fatalf("the file kept growing under relaxed churn: %d pages at update 200, %d at 400", midway, st.pageCount)
	}
}

// TestRelaxedNewestMetaVouchesForTheWholeBatch crashes a two-commit batch so that only the second
// commit's writes (its body pages and meta) landed: the first commit's pages, which the second
// commit's tree still references, are missing. The second meta's cumulative manifest lists them, so
// recovery must reject it and fall back to the floor — never accept a root whose dependencies did not
// land (validated-cow.md §4 rule 2).
func TestRelaxedNewestMetaVouchesForTheWholeBatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vouch.jed")
	db := relaxedDB(t, path, 256, true)
	mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v text)")
	mustExecDB(t, db, "INSERT INTO t SELECT g, repeat('a', 20) FROM generate_series(1, 60) g")
	if err := db.Close(); err != nil { // the floor: every row 'a'
		t.Fatal(err)
	}
	prior, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	zero := time.Duration(0)
	reopened, err := Open(path, OpenOptions{Synchronous: SynchronousOff, FlushInterval: &zero})
	if err != nil {
		t.Fatal(err)
	}
	reopened.core.storage.inlineFlush = true
	// The first commit after an open stabilizes the adopted generation with a barrier (validated-cow.md
	// §3); it then starts the batch.
	mustExecDB(t, reopened, "UPDATE t SET v = repeat('w', 20) WHERE id = 30")
	var rec *recordingStore
	_ = reopened.core.storage.paging.withPager(func(p *pager) error {
		rec = &recordingStore{base: p.store}
		p.store = rec
		return nil
	})
	mustExecDB(t, reopened, "UPDATE t SET v = repeat('b', 20) WHERE id = 1") // leaf A
	first := len(rec.ops)
	mustExecDB(t, reopened, "UPDATE t SET v = repeat('c', 20) WHERE id = 60") // leaf B
	for _, op := range rec.ops {
		if op.kind == opSync {
			t.Fatal("the two-commit batch reached a barrier; the test needs it pending")
		}
	}
	// Power loss: the floor, plus every op of the second commit, and none of the first commit's writes.
	img := append([]byte(nil), prior...)
	for _, op := range rec.ops[first:] {
		switch op.kind {
		case opWrite:
			if end := op.off + int64(len(op.data)); end > int64(len(img)) {
				img = append(img, make([]byte, end-int64(len(img)))...)
			}
			copy(img[op.off:], op.data)
		case opSetSize:
			if op.n > int64(len(img)) {
				img = append(img, make([]byte, op.n-int64(len(img)))...)
			}
		}
	}
	rows, err := guardedQuery(img, "SELECT v FROM t WHERE id IN (1, 60) ORDER BY id")
	if err != nil {
		t.Fatalf("recovery over a half-landed batch failed: %v", err)
	}
	if len(rows) != 2 || rows[0][0].String() != "aaaaaaaaaaaaaaaaaaaa" || rows[1][0].String() != "aaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("recovery over a half-landed batch returned %v, want the floor's rows", rows)
	}
	_ = reopened.Close()
}

// TestRelaxedBackgroundFlushWithConcurrentReaders runs readers on their own goroutines while a writer
// commits across many background cap flushes (run under -race): readers fault pages while a flush
// holds the pager, and every reader sees a consistent snapshot.
func TestRelaxedBackgroundFlushWithConcurrentReaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "readers.jed")
	db := relaxedDB(t, path, 256, false)
	mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i64)")
	mustExecDB(t, db, "INSERT INTO t SELECT g, 0 FROM generate_series(1, 200) g")
	done := make(chan struct{})
	errs := make(chan error, 4)
	for r := 0; r < 4; r++ {
		go func() {
			for {
				select {
				case <-done:
					errs <- nil
					return
				default:
				}
				s := db.readSession()
				rows, err := s.queryValues("SELECT count(*), min(v), max(v) FROM t", nil)
				if err != nil {
					s.Close()
					errs <- err
					return
				}
				rows.Next()
				var n, lo, hi int64
				if err := rows.Scan(&n, &lo, &hi); err != nil || n != 200 || lo != hi {
					rows.Close()
					s.Close()
					errs <- fmt.Errorf("reader saw count %d, v from %d to %d (%v)", n, lo, hi, err)
					return
				}
				rows.Close()
				s.Close()
			}
		}()
	}
	for i := 0; i < 150; i++ {
		mustExecDB(t, db, "UPDATE t SET v = v + 1")
	}
	close(done)
	for r := 0; r < 4; r++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := queryInts(t, reopened, "SELECT count(*) FROM t WHERE v = 150"); got != 200 {
		t.Fatalf("reopened with %d rows at v = 150, want all 200", got)
	}
}

// failingSyncStore fails every barrier, as a dying device would.
type failingSyncStore struct{ blockStore }

func (s failingSyncStore) sync() error { return newError(IOError, "injected sync failure") }

func TestRelaxedCloseReportsAFailedFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flushfail.jed")
	db := relaxedDB(t, path, 0, false)
	mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	mustExecDB(t, db, "INSERT INTO t VALUES (1)")
	_ = db.core.storage.paging.withPager(func(p *pager) error {
		p.store = failingSyncStore{p.store}
		return nil
	})
	err := db.Close()
	var engine *EngineError
	if !errors.As(err, &engine) || engine.Code() != "58030" {
		t.Fatalf("close with a failing flush returned %v, want 58030", err)
	}
}

func TestSynchronousOnKeepsTxidParitySlots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "on.jed")
	db, err := Create(path, CreateOptions{Open: OpenOptions{SkipFsync: true}})
	if err != nil {
		t.Fatal(err)
	}
	mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	for i := 1; i <= 5; i++ {
		mustExecDB(t, db, "INSERT INTO t VALUES ("+strconv.Itoa(i)+")")
		v := db.txid()
		if got := metaTxidAt(t, path, int(v&1)); got != v {
			t.Fatalf("txid %d not in slot %d (holds %d)", v, v&1, got)
		}
	}
	_ = db.Close()
}

func mustExecDB(t *testing.T, db *Database, sql string) {
	t.Helper()
	if _, err := db.ExecuteScript(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func queryInts(t *testing.T, db *Database, sql string) int64 {
	t.Helper()
	rows, err := db.queryValues(sql, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("%s: no row", sql)
	}
	var n int64
	if err := rows.Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// manualEnv is a manual clock and an environment that reads it.
func manualEnv() (*ManualClock, *Environment) {
	clock := NewManualClock(0)
	b := NewEnvironmentBuilder()
	b.SetClockSource(clock)
	return clock, b.Build()
}

// storagePending reports whether st holds a relaxed batch pending.
func storagePending(st *storage) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	_ = st.paging.withPager(func(p *pager) error { n = len(p.pending); return nil })
	return n > 0
}

// syncsOf reads count's barriers under st.mu, which the idle flusher holds while it flushes.
func syncsOf(st *storage, count *commitCountingStore) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return count.syncs
}

// eventually waits up to five seconds for cond.
func eventually(cond func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// TestRelaxedDeadlineFlushesBeforeTheNextCommit: a commit that reads the clock at or past its batch's
// deadline flushes the batch before it plans (validated-cow.md §4.1 rule 3), and starts the next batch
// itself.
func TestRelaxedDeadlineFlushesBeforeTheNextCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deadline.jed")
	clock, env := manualEnv()
	db := relaxedDBTimed(t, path, 0, true, 1000, env)
	defer db.Close()
	st := db.core.storage
	mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	count := countCommitIO(t, st)
	mustExecDB(t, db, "INSERT INTO t VALUES (1)")
	clock.Advance(999_999)
	mustExecDB(t, db, "INSERT INTO t VALUES (2)")
	if count.syncs != 0 {
		t.Fatal("a commit before the deadline flushed")
	}
	clock.Advance(1)
	before := db.txid()
	mustExecDB(t, db, "INSERT INTO t VALUES (3)")
	if count.syncs != 1 {
		t.Fatalf("the commit at the deadline issued %d barriers, want the one flush first", count.syncs)
	}
	// The flush made before the floor, so the new commit wrote the other slot and is pending.
	if got := metaTxidAt(t, path, int(before&1)); got != before {
		t.Fatalf("slot %d holds txid %d, want the flushed floor %d", before&1, got, before)
	}
	if got := metaTxidAt(t, path, int(before&1^1)); got != db.txid() {
		t.Fatalf("slot %d holds txid %d, want the new pending commit %d", before&1^1, got, db.txid())
	}
	if !storagePending(st) {
		t.Fatal("the commit after the flush is not pending")
	}
	// Its batch started at the reading of the flushing commit: the next deadline is a whole interval on.
	clock.Advance(999_999)
	mustExecDB(t, db, "INSERT INTO t VALUES (4)")
	if count.syncs != 1 {
		t.Fatal("the new batch ended early")
	}
}

// TestRelaxedIdleFlusherWaitsForTheClock: the idle flusher flushes a batch no commit follows once the
// clock passes its deadline, and never before (validated-cow.md §4.1 rule 5).
func TestRelaxedIdleFlusherWaitsForTheClock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idle.jed")
	clock, env := manualEnv()
	db := relaxedDBTimed(t, path, 0, false, 20, env)
	defer db.Close()
	st := db.core.storage
	mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	st.mu.Lock()
	count := countCommitIO(t, st)
	st.mu.Unlock()
	mustExecDB(t, db, "INSERT INTO t VALUES (1)")
	time.Sleep(150 * time.Millisecond)
	if syncsOf(st, count) != 0 {
		t.Fatal("the flusher flushed before the clock passed the deadline")
	}
	if !storagePending(st) {
		t.Fatal("the batch is not pending")
	}
	clock.Advance(20_000)
	if !eventually(func() bool { return !storagePending(st) }) {
		t.Fatal("the idle flusher never flushed the batch")
	}
	if n := syncsOf(st, count); n != 1 {
		t.Fatalf("the idle flush issued %d barriers, want 1", n)
	}
}

// TestRelaxedIdleFlusherWritesTheSameBytes: the same commits and clock readings write the same file
// whether the idle flusher ran each flush or the next commit did (validated-cow.md §4.1).
func TestRelaxedIdleFlusherWritesTheSameBytes(t *testing.T) {
	dir := t.TempDir()
	images := map[bool][]byte{}
	for _, background := range []bool{true, false} {
		path := filepath.Join(dir, "idle"+strconv.FormatBool(background)+".jed")
		clock, env := manualEnv()
		db := relaxedDBTimed(t, path, 256, !background, 10, env)
		st := db.core.storage
		mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v text)")
		for i := 1; i <= 40; i++ {
			mustExecDB(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d, repeat('v', %d))", i, i%30))
			if i%6 == 0 {
				mustExecDB(t, db, fmt.Sprintf("DELETE FROM t WHERE id = %d", i-2))
			}
			if i%5 == 0 {
				clock.Advance(10_000)
				if background && !eventually(func() bool { return !storagePending(st) }) {
					t.Fatalf("the idle flusher never flushed after commit %d", i)
				}
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		img, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		images[background] = img
	}
	if !bytes.Equal(images[true], images[false]) {
		t.Fatal("the idle flusher changed the file's bytes")
	}
}

// TestRelaxedDeadlineIsPerDatabase: an attachment follows its handle's interval and clock but keeps its
// own batch and deadline.
func TestRelaxedDeadlineIsPerDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "main.jed")
	clock, env := manualEnv()
	db := relaxedDBTimed(t, path, 0, true, 1000, env)
	defer db.Close()
	other := filepath.Join(dir, "other.jed")
	created, err := Create(other, CreateOptions{Open: OpenOptions{Environment: env}})
	if err != nil {
		t.Fatal(err)
	}
	if err := created.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Attach(context.Background(), "o", AttachFile(other, AttachFileOptions{}), AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	attached := func() *storage {
		att := db.core.attachment("o")
		if att.svc != nil {
			return att.svc.core.storage
		}
		return att.storage
	}
	mustExecDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	clock.Advance(500_000)
	mustExecDB(t, db, "CREATE TABLE o.u (id i32 PRIMARY KEY)")
	clock.Advance(500_000)
	// Main's deadline has passed; the attachment's has not.
	mustExecDB(t, db, "INSERT INTO o.u VALUES (1)")
	if !storagePending(attached()) {
		t.Fatal("the attachment's batch ended at main's deadline")
	}
	if !storagePending(db.core.storage) {
		t.Fatal("main flushed without a commit of its own")
	}
	mustExecDB(t, db, "INSERT INTO t VALUES (1)")
	if !storagePending(attached()) {
		t.Fatal("main's commit ended the attachment's batch")
	}
}

// The max_storage_bytes precheck of a commit that also writes an in-memory attachment plans a pending
// batch's reuse restriction, while the commit itself may first flush the batch at its deadline
// (validated-cow.md §4.1) and plan without it. The answer cannot differ: the file form limits live
// pages (memory.md §8.7), which do not depend on which page ids a commit takes. Run the same
// transactions with no batching, with batches, and with a deadline flush before every commit: every
// 54P06 lands on the same transaction. Mirrors the Rust test.
func TestRelaxedStoragePrecheckIgnoresTheDeadline(t *testing.T) {
	dir := t.TempDir()
	var runs [][]string
	for k, mode := range []string{"on", "batched", "deadline"} {
		path := filepath.Join(dir, fmt.Sprintf("precheck%d.jed", k))
		clock, env := manualEnv()
		var db *Database
		if mode == "on" {
			var err error
			db, err = Create(path, CreateOptions{PageSize: 512, Open: OpenOptions{Environment: env}})
			if err != nil {
				t.Fatal(err)
			}
		} else {
			interval := uint64(0)
			if mode == "deadline" {
				interval = 1
			}
			db = relaxedDBTimed(t, path, 512, true, interval, env)
		}
		if err := db.Attach(context.Background(), "m", AttachMemory(), AttachOptions{}); err != nil {
			t.Fatal(err)
		}
		mustExecDB(t, db, "CREATE TABLE t (id i64 PRIMARY KEY, v text)")
		mustExecDB(t, db, "CREATE TABLE m.log (id i64 PRIMARY KEY)")
		if err := db.setMaxStorageBytesRaw("main", 40*512); err != nil {
			t.Fatal(err)
		}
		var outcomes []string
		tripped, admitted := false, false
		for i := int64(0); i < 120; i++ {
			var sql string
			switch i % 4 {
			case 0, 1:
				sql = fmt.Sprintf("INSERT INTO t SELECT g, md5(g::text) || md5((g + 1)::text) FROM generate_series(%d, %d) g", i*10, i*10+9)
			case 2:
				sql = fmt.Sprintf("DELETE FROM t WHERE id %% 50 = %d", i%50)
			default:
				sql = fmt.Sprintf("UPDATE t SET v = left(md5(v), %d) || v WHERE id %% 5 = 0", 1+i%20)
			}
			s := mustSession(db, SessionOptions{})
			err := s.beginBlockCtx(context.Background(), true)
			if err == nil {
				_, err = queryOutcome(s, sql, nil)
			}
			if err == nil {
				_, err = queryOutcome(s, "INSERT INTO m.log VALUES ("+strconv.FormatInt(i, 10)+")", nil)
			}
			if err == nil {
				err = s.commitBlock()
			}
			s.Close()
			code := ""
			if err != nil {
				code = errCodeOf(err)
				if code == "" {
					code = err.Error()
				}
			}
			tripped = tripped || code == "54P06"
			admitted = admitted || code == ""
			outcomes = append(outcomes, code)
			clock.Advance(1_000)
		}
		if !tripped || !admitted {
			t.Fatalf("%s: want both admitted and 54P06 commits, got %v", mode, outcomes)
		}
		runs = append(runs, outcomes)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for k, name := range []string{"", "batching", "the deadline flush"} {
		if k > 0 && fmt.Sprint(runs[k]) != fmt.Sprint(runs[0]) {
			t.Fatalf("%s moved a 54P06:\n on: %v\n got: %v", name, runs[0], runs[k])
		}
	}
}

// ---- The durable floor and waiting for it (validated-cow.md §4.2) ----

func localSession(t *testing.T, db *Database) *Session {
	t.Helper()
	s, err := db.Session(SessionOptions{CommitDurability: CommitLocal})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// floorAndCommitted reads the durable and the committed version of main.
func floorAndCommitted(t *testing.T, db *Database) (floor, committed uint64) {
	t.Helper()
	floor, err := db.DurableVersion("main")
	if err != nil {
		t.Fatal(err)
	}
	committed, err = db.DataVersion("main")
	if err != nil {
		t.Fatal(err)
	}
	return floor, committed
}

func requireDurable(t *testing.T, db *Database) {
	t.Helper()
	if floor, committed := floorAndCommitted(t, db); floor != committed {
		t.Fatalf("durable version %d, want the committed version %d", floor, committed)
	}
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var engine *EngineError
	if !errors.As(err, &engine) || engine.Code() != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}

func TestDurableVersionTrailsRelaxedCommitsUntilAFlush(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "floor.jed")
	db := relaxedDB(t, path, 0, false)
	defer db.Close()
	// Create made its image durable before it returned.
	requireDurable(t, db)
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	mustExec(t, db, "INSERT INTO t VALUES (1)")
	floor, committed := floorAndCommitted(t, db)
	if floor != committed-2 {
		t.Fatalf("durable version %d after two relaxed commits, want %d", floor, committed-2)
	}

	count := countCommitIO(t, db.core.storage)
	if err := db.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	requireDurable(t, db)
	if count.syncs != 1 {
		t.Fatalf("the flush issued %d barriers, want 1", count.syncs)
	}
	// Nothing pending: no barrier.
	if err := db.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if err := db.WaitDurable(ctx, "main", committed); err != nil {
		t.Fatal(err)
	}
	if count.syncs != 1 {
		t.Fatalf("a flush and a wait with nothing pending issued %d barriers, want none", count.syncs-1)
	}

	requireCode(t, db.WaitDurable(ctx, "main", committed+1), "22023")
	_, err := db.DurableVersion("temp")
	requireCode(t, err, "42704")
	_, err = db.DurableVersion("nope")
	requireCode(t, err, "42704")
	requireCode(t, db.Flush(ctx, "nope"), "42704")
}

func TestWaitDurableRunsTheFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wait.jed")
	db := relaxedDB(t, path, 0, false)
	defer db.Close()
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	count := countCommitIO(t, db.core.storage)
	mustExec(t, db, "INSERT INTO t VALUES (1)")
	_, first := floorAndCommitted(t, db)
	mustExec(t, db, "INSERT INTO t VALUES (2)")
	if count.syncs != 0 {
		t.Fatalf("relaxed commits issued %d barriers, want 0", count.syncs)
	}
	// One barrier covers both commits, so the later one needs none.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.WaitDurable(ctx, "main", first); err != nil {
		t.Fatal(err)
	}
	if count.syncs != 1 {
		t.Fatalf("the wait issued %d barriers, want 1", count.syncs)
	}
	if err := db.WaitDurable(ctx, "main", first+1); err != nil {
		t.Fatal(err)
	}
	if count.syncs != 1 {
		t.Fatalf("the wait for a covered commit issued %d more barriers, want none", count.syncs-1)
	}
	if floor, _ := floorAndCommitted(t, db); floor != first+1 {
		t.Fatalf("durable version %d, want %d", floor, first+1)
	}
}

func TestALocalCommitReturnsDurable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "local.jed")
	db := relaxedDB(t, path, 0, false)
	defer db.Close()
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	count := countCommitIO(t, db.core.storage)
	plain := mustSession(db, SessionOptions{})
	defer plain.Close()
	if d := plain.CommitDurability(); d != CommitVisible {
		t.Fatalf("a default session has commit durability %d, want CommitVisible", d)
	}
	s := localSession(t, db)
	defer s.Close()
	if s.CommitDurability() != CommitLocal {
		t.Fatal("the session option did not set CommitLocal")
	}
	syncs := func(want int, what string) {
		t.Helper()
		if count.syncs != want {
			t.Fatalf("%s: %d barriers, want %d", what, count.syncs, want)
		}
	}
	// Autocommit, an explicit block, and a closure all wait.
	mustExec(t, s, "INSERT INTO t VALUES (1)")
	requireDurable(t, db)
	syncs(1, "an autocommit statement")
	mustExec(t, s, "BEGIN")
	mustExec(t, s, "INSERT INTO t VALUES (2)")
	syncs(1, "a statement inside a block")
	mustExec(t, s, "COMMIT")
	requireDurable(t, db)
	syncs(2, "COMMIT")
	if err := s.BeginFunc(ctx, TxOptions{}, func(tx *Transaction) error {
		_, err := tx.Exec(ctx, "INSERT INTO t VALUES (3)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	requireDurable(t, db)
	syncs(3, "a closure")
	// A commit that changes nothing has nothing to wait for; a rollback neither.
	mustExec(t, s, "BEGIN")
	mustExec(t, s, "ROLLBACK")
	mustExec(t, s, "DELETE FROM t WHERE id = 99")
	syncs(3, "an empty commit and a rollback")
	// The setting is per session: another session's commit stays pending.
	mustExec(t, db, "INSERT INTO t VALUES (4)")
	syncs(3, "another session's commit")
	if floor, committed := floorAndCommitted(t, db); floor >= committed {
		t.Fatalf("durable version %d is not below the committed version %d", floor, committed)
	}
	s.SetCommitDurability(CommitVisible)
	mustExec(t, s, "INSERT INTO t VALUES (5)")
	syncs(3, "a commit after SetCommitDurability(CommitVisible)")
}

func TestLocalChangesNothingInMemoryOrUnderSynchronousOn(t *testing.T) {
	ctx := context.Background()
	mem := memDB()
	defer mem.Close()
	ms := localSession(t, mem)
	defer ms.Close()
	mustExec(t, ms, "CREATE TABLE t (id i32 PRIMARY KEY)")
	mustExec(t, ms, "INSERT INTO t VALUES (1)")
	requireDurable(t, mem)
	_, committed := floorAndCommitted(t, mem)
	if err := mem.WaitDurable(ctx, "main", committed); err != nil {
		t.Fatal(err)
	}
	if err := mem.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}

	db, err := Create(filepath.Join(t.TempDir(), "on.jed"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := localSession(t, db)
	defer s.Close()
	mustExec(t, s, "CREATE TABLE t (id i32 PRIMARY KEY)")
	count := countCommitIO(t, db.core.storage)
	mustExec(t, s, "INSERT INTO t VALUES (1)")
	barriers := count.syncs
	requireDurable(t, db)
	if err := db.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if count.syncs != barriers {
		t.Fatalf("a flush under synchronous = on issued %d barriers, want none", count.syncs-barriers)
	}
}

func TestTheFloorIsUnknownAfterOpenUntilABarrier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reopen.jed")
	created := relaxedDB(t, path, 0, false)
	mustExec(t, created, "CREATE TABLE t (id i32 PRIMARY KEY)")
	if err := created.Close(); err != nil {
		t.Fatal(err)
	}
	interval := time.Duration(0)
	db, err := Open(path, OpenOptions{Synchronous: SynchronousOff, FlushInterval: &interval})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The opener cannot tell a clean close from a crashed process whose writes sit in the OS cache.
	floor, committed := floorAndCommitted(t, db)
	if floor != 0 {
		t.Fatalf("durable version %d right after open, want 0", floor)
	}
	if err := db.Flush(context.Background(), "main"); err != nil {
		t.Fatal(err)
	}
	if floor, _ := floorAndCommitted(t, db); floor != committed {
		t.Fatalf("durable version %d after the first barrier, want %d", floor, committed)
	}
}

func TestTheFloorNeverMovesBackAcrossCompaction(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "compact.jed")
	db := relaxedDB(t, path, 0, false)
	defer db.Close()
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	mustExec(t, db, "INSERT INTO t VALUES (1)")
	if err := db.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	floor, _ := floorAndCommitted(t, db)
	if err := db.Compact(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if after, _ := floorAndCommitted(t, db); after < floor {
		t.Fatalf("compaction moved the durable version back from %d to %d", floor, after)
	}
	mustExec(t, db, "INSERT INTO t VALUES (2)")
	if err := db.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	requireDurable(t, db)
}

func TestAFailedWaiterFlushReportsTheCommitAsPublished(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fail.jed")
	db := relaxedDB(t, path, 0, false)
	defer db.Close()
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	if err := db.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	_ = db.core.storage.paging.withPager(func(p *pager) error {
		p.store = failingSyncStore{p.store}
		return nil
	})
	s := localSession(t, db)
	defer s.Close()
	_, err := queryOutcome(s, "INSERT INTO t VALUES (1)", nil)
	requireCode(t, err, "58030")
	var engine *EngineError
	if errors.As(err, &engine); !strings.HasPrefix(engine.Message, "the commit was published, but it may not be durable: ") {
		t.Fatalf("the error does not say the commit was published: %v", err)
	}
	// The storage is revoked: reads, probes and waits fail until the database is reopened.
	_, err = db.DurableVersion("main")
	requireCode(t, err, "58030")
	requireCode(t, db.Flush(ctx, "main"), "58030")
	_, err = queryOutcome(s, "INSERT INTO t VALUES (2)", nil)
	requireCode(t, err, "58030")
}

// slowSyncStore is a store whose barrier takes a while, as a real one does, so concurrent committers
// queue.
type slowSyncStore struct {
	blockStore
	syncs *atomic.Int64
}

func (s slowSyncStore) sync() error {
	s.syncs.Add(1)
	time.Sleep(3 * time.Millisecond)
	return s.blockStore.sync()
}

// slowSync swaps in a store that counts barriers and makes each take a while.
func slowSync(db *Database) *atomic.Int64 {
	barriers := new(atomic.Int64)
	_ = db.core.storage.paging.withPager(func(p *pager) error {
		p.store = slowSyncStore{blockStore: p.store, syncs: barriers}
		return nil
	})
	return barriers
}

// setWaiterDelay replaces the waiter delay.
func (c *sharedCore) setWaiterDelay(delay time.Duration) {
	c.waiterDelayNanos.Store(int64(delay))
}

// writersWaiting is how many sessions wait for the in-process writer gate.
func (c *sharedCore) writersWaiting() int {
	c.writeMu.mu.Lock()
	defer c.writeMu.mu.Unlock()
	return c.writeMu.waiting
}

// TestQueuedLocalCommitsShareOneBarrier is the batching itself, without a clock: writers that queued
// behind a held gate all commit before any of them flushes (validated-cow.md §4.2 rule 3), so one
// barrier covers them and the commit they queued behind. The waiter delay is lengthened so that a
// loaded machine cannot cut the drain short.
func TestQueuedLocalCommitsShareOneBarrier(t *testing.T) {
	const writers = 4
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "queue.jed")
	db := relaxedDB(t, path, 0, false)
	defer db.Close()
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	if err := db.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	db.core.setWaiterDelay(120 * time.Second)
	barriers := slowSync(db)

	holder, err := db.Session(SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	mustExec(t, holder, "BEGIN")
	mustExec(t, holder, "INSERT INTO t VALUES (0)")
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for writer := 1; writer <= writers; writer++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := db.Session(SessionOptions{CommitDurability: CommitLocal})
			if err != nil {
				errs <- err
				return
			}
			defer s.Close()
			if _, err := s.Exec(ctx, "INSERT INTO t VALUES ("+strconv.Itoa(writer)+")"); err != nil {
				errs <- err
			}
		}()
	}
	for db.core.writersWaiting() < writers {
		time.Sleep(time.Millisecond)
	}
	mustExec(t, holder, "COMMIT")
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := barriers.Load(); got != 1 {
		t.Fatalf("%d barriers for %d queued commits, want 1", got, writers)
	}
	requireDurable(t, db)
}

// TestConcurrentLocalCommitsAreAllDurable: many sessions committing at once with the real waiter
// delay. How many commits a barrier covers here depends on the machine's load, so only the outcome is
// checked: every commit returned, and all of them are durable.
func TestConcurrentLocalCommitsAreAllDurable(t *testing.T) {
	const goroutines, commits = 8, 25
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "group.jed")
	db := relaxedDB(t, path, 0, false)
	defer db.Close()
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	if err := db.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	barriers := slowSync(db)
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := db.Session(SessionOptions{CommitDurability: CommitLocal})
			if err != nil {
				errs <- err
				return
			}
			defer s.Close()
			for i := 0; i < commits; i++ {
				if _, err := s.Exec(ctx, "INSERT INTO t VALUES ("+strconv.Itoa(g*1000+i)+")"); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	requireDurable(t, db)
	total := int64(goroutines * commits)
	if got := barriers.Load(); got > total {
		t.Fatalf("%d barriers for %d commits", got, total)
	}
	if got := queryInts(t, db, "SELECT count(*) FROM t"); got != total {
		t.Fatalf("%d rows, want %d", got, total)
	}
}

// TestWaitDurableEndsWithItsContext: a wait whose flush a planning page client holds back
// (validated-cow.md §4.2 rule 2) ends with its context, and the commit stays pending.
func TestWaitDurableEndsWithItsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "held.jed")
	db := relaxedDB(t, path, 0, false)
	defer db.Close()
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	st := db.core.storage
	count := countCommitIO(t, st)
	_, committed := floorAndCommitted(t, db)
	// Stand in for a page-service owner whose relaxed client holds the writer gate.
	var planning atomic.Bool
	planning.Store(true)
	st.mu.Lock()
	st.clientPlanning = planning.Load
	st.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	requireContextError(t, db.WaitDurable(ctx, "main", committed), context.DeadlineExceeded)
	requireContextError(t, db.Flush(ctx, "main"), context.DeadlineExceeded)
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	requireContextError(t, db.WaitDurable(canceled, "main", committed), context.Canceled)
	if count.syncs != 0 {
		t.Fatalf("a held-back wait issued %d barriers, want 0", count.syncs)
	}
	if floor, _ := floorAndCommitted(t, db); floor >= committed {
		t.Fatalf("durable version %d reached the commit %d the flush was held back from", floor, committed)
	}

	// Once the client ends its write, a waiter still waiting flushes.
	waited := make(chan error, 1)
	go func() { waited <- db.WaitDurable(context.Background(), "main", committed) }()
	time.Sleep(10 * time.Millisecond)
	planning.Store(false)
	if err := <-waited; err != nil {
		t.Fatal(err)
	}
	requireDurable(t, db)
}

// TestAFlushCoversAnOpenedImageWithNothingPending: a file nobody committed to after Create holds an
// image with no manifest, which needs no stabilization. Its opener still knows no floor, and a flush or
// a wait must run a barrier to reach one: with nothing pending, neither used to move the floor at all.
func TestAFlushCoversAnOpenedImageWithNothingPending(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bootstrap.jed")
	if err := relaxedDB(t, path, 0, false).Close(); err != nil {
		t.Fatal(err)
	}
	open := func() *Database {
		t.Helper()
		interval := time.Duration(0)
		db, err := Open(path, OpenOptions{Synchronous: SynchronousOff, FlushInterval: &interval})
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	floor, committed := floorAndCommitted(t, db)
	if floor != 0 {
		t.Fatalf("durable version %d right after open, want 0", floor)
	}
	if err := db.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	requireDurable(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db = open()
	defer db.Close()
	if floor, _ := floorAndCommitted(t, db); floor != 0 {
		t.Fatalf("durable version %d right after the second open, want 0", floor)
	}
	if err := db.WaitDurable(ctx, "main", committed); err != nil {
		t.Fatal(err)
	}
	requireDurable(t, db)
}

// TestAFlushEndsWithTheNewestGenerationAsTheFloor: a waiter flush with nothing pending and nothing to
// stabilize still runs the barrier that proves an adopted image durable (validated-cow.md §4.2) — a
// created file reopened before its first commit, and a compacted image. A read-only handle runs no
// barrier, so its floor stays unknown.
func TestAFlushEndsWithTheNewestGenerationAsTheFloor(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "adopted.jed")
	created := relaxedDB(t, path, 0, false)
	if err := created.Close(); err != nil {
		t.Fatal(err)
	}
	interval := time.Duration(0)
	relaxed := OpenOptions{Synchronous: SynchronousOff, FlushInterval: &interval}
	db, err := Open(path, relaxed)
	if err != nil {
		t.Fatal(err)
	}
	count := countCommitIO(t, db.core.storage)
	floor, committed := floorAndCommitted(t, db)
	if floor != 0 {
		t.Fatalf("durable version %d right after open, want 0", floor)
	}
	if err := db.WaitDurable(ctx, "main", committed); err != nil {
		t.Fatal(err)
	}
	requireDurable(t, db)
	if count.syncs != 1 {
		t.Fatalf("the wait issued %d barriers, want 1", count.syncs)
	}
	// The compacted image is adopted the same way: the floor stays until its first barrier.
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	if err := db.Compact(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if floor, committed := floorAndCommitted(t, db); floor >= committed {
		t.Fatalf("durable version %d reached the compacted version %d with no barrier of this handle", floor, committed)
	}
	if err := db.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	requireDurable(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	relaxed.ReadOnly = true
	ro, err := Open(path, relaxed)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := ro.Flush(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	floor, committed = floorAndCommitted(t, ro)
	if floor != 0 {
		t.Fatalf("a read-only handle reports durable version %d, want 0", floor)
	}
	requireCode(t, ro.WaitDurable(ctx, "main", committed), "25006")
}

// TestALocalCommitWaitsForTheAttachmentItChanged: each file domain has its own floor, and a local
// commit waits for the one it changed (validated-cow.md §4.2) — an attachment under the page service
// through its inner handle's gates, an uncoordinated one through the handle's own.
func TestALocalCommitWaitsForTheAttachmentItChanged(t *testing.T) {
	ctx := context.Background()
	for _, locking := range []Locking{LockingAuto, LockingNone} {
		dir := t.TempDir()
		side, err := Create(filepath.Join(dir, "side.jed"), CreateOptions{Open: OpenOptions{Locking: locking}})
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, side, "CREATE TABLE u (id i32 PRIMARY KEY)")
		if err := side.Close(); err != nil {
			t.Fatal(err)
		}
		interval := time.Duration(0)
		db, err := Create(filepath.Join(dir, "main.jed"), CreateOptions{Open: OpenOptions{Synchronous: SynchronousOff, FlushInterval: &interval, Locking: locking}})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Attach(ctx, "a1", AttachFile(filepath.Join(dir, "side.jed"), AttachFileOptions{Locking: locking}), AttachOptions{}); err != nil {
			t.Fatal(err)
		}
		versions := func() (floor, committed uint64) {
			t.Helper()
			floor, err := db.DurableVersion("a1")
			if err != nil {
				t.Fatal(err)
			}
			committed, err = db.DataVersion("a1")
			if err != nil {
				t.Fatal(err)
			}
			return floor, committed
		}
		// An attached file is adopted as an opened one is.
		if floor, _ := versions(); floor != 0 {
			t.Fatalf("locking %d: durable version %d right after attach, want 0", locking, floor)
		}
		mustExec(t, db, "INSERT INTO a1.u VALUES (1)")
		if floor, committed := versions(); floor >= committed {
			t.Fatalf("locking %d: durable version %d reached the relaxed commit %d", locking, floor, committed)
		}
		s := localSession(t, db)
		mustExec(t, s, "INSERT INTO a1.u VALUES (2)")
		if floor, committed := versions(); floor != committed {
			t.Fatalf("locking %d: durable version %d after a local commit, want %d", locking, floor, committed)
		}
		// Main was not changed: its floor is still the created image's.
		requireDurable(t, db)
		mustExec(t, db, "INSERT INTO a1.u VALUES (3)")
		_, committed := versions()
		if err := db.WaitDurable(ctx, "a1", committed); err != nil {
			t.Fatal(err)
		}
		if floor, _ := versions(); floor != committed {
			t.Fatalf("locking %d: durable version %d after the wait, want %d", locking, floor, committed)
		}
		_ = s.Close()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAPageClientCannotSeeTheFloor: a page client's pager records every commit as durable, so the
// floor calls are 0A000 there, and a CommitLocal session's write is refused up front under
// synchronous = off, at every place a session takes the writer gate, which it then releases
// (validated-cow.md §4.2). The storage is marked a page client's by hand: the refusal reads only that
// mark, and a real client needs a second process.
func TestAPageClientCannotSeeTheFloor(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "client.jed")
	db := relaxedDB(t, path, 0, false)
	defer db.Close()
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	_, committed := floorAndCommitted(t, db)
	st := db.core.storage
	asClient := func(client bool) {
		st.mu.Lock()
		st.serviceClient = client
		st.mu.Unlock()
	}
	asClient(true)
	_, err := db.DurableVersion("main")
	requireCode(t, err, "0A000")
	requireCode(t, db.WaitDurable(ctx, "main", committed), "0A000")
	requireCode(t, db.Flush(ctx, "main"), "0A000")
	s := localSession(t, db)
	defer s.Close()
	_, err = queryOutcome(s, "INSERT INTO t VALUES (1)", nil)
	requireCode(t, err, "0A000")
	_, err = queryOutcome(s, "BEGIN", nil)
	requireCode(t, err, "0A000")
	_, err = s.Begin(ctx, TxOptions{})
	requireCode(t, err, "0A000")
	requireCode(t, s.SetDefaultCollation(ctx, "C"), "0A000")
	_, err = s.UpgradeCollations(ctx)
	requireCode(t, err, "0A000")
	if s.InTransaction() {
		t.Fatal("a refused BEGIN left a transaction open")
	}
	// A read needs no floor, and a read-only block takes no gate.
	mustExec(t, s, "SELECT count(*) FROM t")
	mustExec(t, s, "BEGIN READ ONLY")
	mustExec(t, s, "COMMIT")
	asClient(false)
	// Every refusal released the gate it had taken: the next writer does not wait.
	if !db.core.writeMu.TryLock() {
		t.Fatal("a refused write kept the writer gate")
	}
	db.core.writeMu.Unlock()
	mustExec(t, s, "INSERT INTO t VALUES (1)")
	requireDurable(t, db)
}
