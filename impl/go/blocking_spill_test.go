package jed

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestBlockingSpillMatchesResidentAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	db, err := create(filepath.Join(dir, "blocking.jed"), databaseOptions{PageSize: DefaultPageSize, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	db.spill = osSpillHost{dir: dir}
	mustExec(t, db, "CREATE TABLE a(id i32 PRIMARY KEY, k i32, v decimal, f f64)")
	mustExec(t, db, "CREATE TABLE b(id i32 PRIMARY KEY, k i32)")
	for i := 0; i < 80; i++ {
		k := fmt.Sprint(i % 9)
		if i%13 == 0 {
			k = "NULL"
		}
		mustExec(t, db, fmt.Sprintf("INSERT INTO a VALUES (%d,%s,%d.50,%d.25)", i, k, i, i))
		mustExec(t, db, fmt.Sprintf("INSERT INTO b VALUES (%d,%s)", i, k))
	}
	queries := []string{
		"SELECT a.id,b.id FROM a JOIN b ON a.k=b.k",
		"SELECT a.id,b.id FROM a LEFT JOIN b ON a.k=b.k ORDER BY a.id,b.id LIMIT 31 OFFSET 4",
		"SELECT count(*), sum(a.v), avg(a.f) FROM a JOIN b ON a.k=b.k",
		"SELECT k,count(*),sum(v),avg(v),sum(f),min(v),max(v) FROM a GROUP BY k",
		"SELECT k,sum(DISTINCT v),count(DISTINCT k) FROM a GROUP BY k ORDER BY sum(v)",
		"SELECT k,count(*) FROM a GROUP BY GROUPING SETS ((k),()) HAVING count(*)>0",
		"SELECT k+1,count(*) FROM a GROUP BY k+1 ORDER BY k+1",
		"SELECT DISTINCT k FROM a",
		"SELECT DISTINCT id FROM a ORDER BY id LIMIT 1",
		"SELECT DISTINCT k FROM a ORDER BY k DESC LIMIT 5 OFFSET 2",
		"SELECT DISTINCT count(*) FROM a GROUP BY k",
		"SELECT count(*),sum(v) FROM a WHERE id<0",
	}
	for _, q := range queries {
		t.Run(q, func(t *testing.T) {
			db.SetWorkMem(0)
			want, wc := runQuery(t, db, q)
			for _, budget := range []int{1 << 20, 128} {
				db.SetWorkMem(budget)
				got, gc := runQuery(t, db, q)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("budget %d rows differ\ngot %v\nwant %v", budget, got, want)
				}
				if gc != wc {
					t.Fatalf("budget %d cost got %d want %d", budget, gc, wc)
				}
				assertNoBlockingScratch(t, dir)
			}
		})
	}
}

func assertNoBlockingScratch(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "jed-spill-") {
			t.Fatalf("scratch leaked: %s", e.Name())
		}
	}
}

// A duplicate at the exact byte limit must not force a spill. Check that
// a segmented resident key is still found by its flat disk encoding.
func TestBlockingMembershipSpill(t *testing.T) {
	db := &engine{spill: osSpillHost{dir: t.TempDir()}, session: newSession(NewEnvironment())}
	a := storedRow{TextValue(strings.Repeat("a|b", 100)), Float64Value(math.Copysign(0, -1))}
	equal := storedRow{a[0], Float64Value(0)}
	b := storedRow{NullValue(), Float64Value(0)}
	c := storedRow{TextValue(""), Float64Value(0)}
	db.session.workMem = int(memEntryBytes(a))
	seen := newStateMap(db)
	defer seen.close()
	for i, key := range []storedRow{a, equal, b, equal, c, b, a, c} {
		added, err := seen.insert(key)
		if err != nil || added != (i == 0 || i == 2 || i == 4) {
			t.Fatalf("step %d: inserted %v, error %v", i, added, err)
		}
		if i < 2 && (seen.disk != nil || seen.bytes != memEntryBytes(a)) ||
			i >= 2 && (seen.disk == nil || seen.bytes != 0) {
			t.Fatalf("step %d: residency %d, spilled %v", i, seen.bytes, seen.disk != nil)
		}
	}
}

func TestBlockingSpoolAndHashStateStayBounded(t *testing.T) {
	dir := t.TempDir()
	db := &engine{spill: osSpillHost{dir: dir}, session: newSession(NewEnvironment())}
	db.session.workMem = 128
	spool := newRowSpool(db)
	defer spool.close()
	state := newStateMap(db)
	defer state.close()
	for i := 0; i < 500; i++ {
		row := storedRow{IntValue(int64(i)), TextValue(strings.Repeat("x", 40))}
		if err := spool.push(row); err != nil {
			t.Fatal(err)
		}
		if err := state.put([]Value{IntValue(int64(i))}, row); err != nil {
			t.Fatal(err)
		}
		if spool.bytes > 128 || state.bytes > 128 {
			t.Fatal("resident state grew beyond budget")
		}
	}
	if spool.file == nil || state.disk == nil {
		t.Fatal("did not spill")
	}
	if len(spool.rows) != 0 || state.entries != nil {
		t.Fatal("spilled owners retained resident input")
	}
	for i := 0; i < 500; i++ {
		r, ok, err := state.get([]Value{IntValue(int64(i))})
		if err != nil || !ok || r[0].num != int64(i) {
			t.Fatalf("state %d: %v %v %v", i, r, ok, err)
		}
	}
}

func TestBlockingSpillScratchFailure(t *testing.T) {
	dir := t.TempDir()
	db, err := create(filepath.Join(dir, "blocking.jed"), databaseOptions{PageSize: DefaultPageSize, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "CREATE TABLE a(id i32 PRIMARY KEY, k i32)")
	mustExec(t, db, "INSERT INTO a VALUES (1,1),(2,1),(3,2)")
	db.SetWorkMem(1)
	db.spill = osSpillHost{dir: filepath.Join(dir, "missing")}
	_, err = queryOutcome(db, "SELECT k,count(*) FROM a GROUP BY k", nil)
	if err == nil || !strings.Contains(err.Error(), "58030") {
		t.Fatalf("scratch failure: %v", err)
	}
}

func TestBlockingVariableAggregatesSpill(t *testing.T) {
	dir := t.TempDir()
	db := &engine{spill: osSpillHost{dir: dir}, session: newSession(NewEnvironment())}
	db.session.workMem = 128
	for _, plan := range []aggPlan{planPercentileDisc, planMode, planJsonbAgg, planJsonbObjectAgg} {
		t.Run(fmt.Sprint(plan), func(t *testing.T) {
			collections := newHashRows(db)
			defer collections.close()
			spec := aggSpec{plan: plan}
			switch plan {
			case planJsonbAgg:
				spec.jsonTypes = []resolvedType{{kind: rtInt, intTy: scalarInt64}}
			case planJsonbObjectAgg:
				spec.jsonTypes = []resolvedType{{kind: rtText}, {kind: rtInt, intTy: scalarInt64}}
			}
			zone := db.session.timeZone
			state := blockingAccRow(newAccFromSpec(spec, zone))
			for i := 0; i < 300; i++ {
				v := IntValue(int64(i))
				if plan == planJsonbObjectAgg {
					v = CompositeValue([]Value{TextValue(fmt.Sprint(i % 17)), v})
				}
				a := blockingAccFromRow(spec, state, zone)
				if err := a.fold(v, &costMeter{}); err != nil {
					t.Fatalf("fold: %v", err)
				}
				if err := blockingRetain(a, 0, collections); err != nil {
					t.Fatalf("retain: %v", err)
				}
				state = blockingAccRow(a)
			}
			if collections.disk == nil || len(collections.mem) != 0 {
				t.Fatal("one group retained its growing collection in memory")
			}
			a := blockingAccFromRow(spec, state, zone)
			var v Value
			var err error
			if plan == planPercentileDisc || plan == planMode {
				fraction := Float64Value(.5)
				v, err = db.blockingOrderedSet(a, &fraction, collections, 0)
			} else {
				v, err = db.finalizeSpilledAcc(a, spec, nil, collections, 0, &evalEnv{exec: db}, &costMeter{})
			}
			if err != nil {
				t.Fatal(err)
			}
			if plan == planPercentileDisc && v.num != 149 {
				t.Fatalf("percentile: %v", v)
			}
			if plan == planMode && v.num != 0 {
				t.Fatalf("stable mode: %v", v)
			}
			if plan == planJsonbObjectAgg && len(v.jsonb().Obj) != 17 {
				t.Fatalf("object members: %v", jsonbOut(v.jsonb()))
			}
			collections.close()
			assertNoBlockingScratch(t, dir)
		})
	}
}

func TestBlockingSpillFailuresAndEarlyCursorClose(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "cleanup.jed"), CreateOptions{Open: OpenOptions{SkipFsync: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.setSpillDirForTest(dir)
	s := mustSession(db, SessionOptions{})
	defer s.Close()
	mustExec(t, s, "CREATE TABLE a(id i32 PRIMARY KEY,k i32)")
	for i := 0; i < 100; i++ {
		mustExec(t, s, fmt.Sprintf("INSERT INTO a VALUES (%d,%d)", i, i%7))
	}
	s.setWorkMemRaw(128)
	for _, q := range []string{"SELECT DISTINCT id FROM a", "SELECT id,percentile_cont(.5) WITHIN GROUP (ORDER BY k) FROM a GROUP BY id", "SELECT id,rank(3) WITHIN GROUP (ORDER BY k) FROM a GROUP BY id", "SELECT id,jsonb_agg(k) FROM a GROUP BY id"} {
		rows, err := s.queryValues(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatalf("first row: %v", rows.Err())
		}
		files, err := filepath.Glob(filepath.Join(dir, "jed-spill-*"))
		if err != nil || len(files) == 0 {
			t.Fatalf("lazy result did not retain its spilling output: %v", err)
		}
		_ = rows.Close()
		assertNoBlockingScratch(t, dir)
	}
	// The PK-ordered DISTINCT cursor short-circuits correctly and independently
	// spills its growing membership set while the host pulls a prefix.
	ordered, err := s.queryValues("SELECT DISTINCT id FROM a ORDER BY id", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if !ordered.Next() {
			t.Fatalf("ordered DISTINCT prefix: %v", ordered.Err())
		}
	}
	files, err := filepath.Glob(filepath.Join(dir, "jed-spill-*"))
	if err != nil || len(files) == 0 {
		t.Fatal("streaming DISTINCT membership did not spill")
	}
	_ = ordered.Close()
	assertNoBlockingScratch(t, dir)
	for _, q := range []string{"SELECT DISTINCT id/(id-50) FROM a", "SELECT percentile_disc(2) WITHIN GROUP (ORDER BY k) FROM a", "SELECT jsonb_object_agg_unique(k,id) FROM a"} {
		_, err := queryOutcome(s, q, nil)
		if err == nil {
			t.Fatalf("expected evaluator error: %s", q)
		}
		assertNoBlockingScratch(t, dir)
	}
	limited := mustSession(db, SessionOptions{MaxCost: 50})
	defer limited.Close()
	limited.setWorkMemRaw(128)
	_, err = queryOutcome(limited, "SELECT DISTINCT id FROM a", nil)
	if err == nil || !strings.Contains(err.Error(), "54P01") {
		t.Fatalf("cost abort: %v", err)
	}
	assertNoBlockingScratch(t, dir)
}

func TestBlockingSortCompactsRunsAndSpillCollisionOrder(t *testing.T) {
	dir := t.TempDir()
	s := newSorter([]orderSlot{{idx: 0}}, 1, osSpillHost{dir: dir}, nil)
	defer s.close()
	for i := 0; i < 1000; i++ {
		if err := s.push(storedRow{IntValue(int64(i % 7)), IntValue(int64(i))}); err != nil {
			t.Fatal(err)
		}
		if len(s.runs) > 64 {
			t.Fatal("run metadata grew past fixed fan-in")
		}
	}
	rows, err := s.finish()
	if err != nil {
		t.Fatal(err)
	}
	defer rows.close()
	var previous int64 = -1
	key := int64(-1)
	for {
		r, ok, err := rows.next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if r[0].num == key && r[1].num < previous {
			t.Fatal("compaction broke stable ties")
		}
		key, previous = r[0].num, r[1].num
	}
	// Spilled hash rows keep each hash's insertion order, interleaved with other hashes.
	h := newHashRows(&engine{spill: osSpillHost{dir: dir}, session: newSession(NewEnvironment())})
	h.budget = 1
	const collision uint64 = 9
	for i := 0; i < 3000; i++ {
		hash := collision
		if i%3 != 0 {
			hash = uint64(i)
		}
		if err := h.push(hash, storedRow{IntValue(int64(i))}); err != nil {
			t.Fatal(err)
		}
	}
	if h.disk == nil {
		t.Fatal("hash rows did not spill")
	}
	var index int64
	if err := h.each(collision, func(r storedRow) error {
		if r[0].num != index {
			t.Fatalf("bucket order %v want %d", r, index)
		}
		index += 3
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if index != 3000 {
		t.Fatalf("bucket visited %d rows", index/3)
	}
	h.close()
	rows.close()
	s.close()
	assertNoBlockingScratch(t, dir)
}

// TestRejectedReservationsSpillInsteadOfFailing: an account well below work_mem makes each spill
// structure spill on its first rejected reservation instead of failing 54P05; the rejected element
// is uncharged, nothing stays charged once spilled, and every element is still readable
// (memory.md §6.6).
func TestRejectedReservationsSpillInsteadOfFailing(t *testing.T) {
	dir := t.TempDir()
	db := &engine{spill: osSpillHost{dir: dir}, session: newSession(NewEnvironment())}
	db.session.workMem = 1 << 30
	account := func() (queryAccount, *stateCharge) {
		acct := queryAccount{used: new(int64), limit: 200}
		return acct, newStateCharge(acct)
	}
	row := func(i int) storedRow { return storedRow{IntValue(int64(i)), TextValue(strings.Repeat("x", 40))} }

	acct, charge := account()
	spool := newRowSpool(db)
	spool.charge = charge
	defer spool.close()
	acct2, charge2 := account()
	state := newStateMapCharged(db, charge2)
	defer state.close()
	acct3, charge3 := account()
	rows := newHashRows(db)
	rows.charge = charge3
	defer rows.close()
	acct4, charge4 := account()
	sorter := newSorter([]orderSlot{{idx: 0}}, db.session.workMem, osSpillHost{dir: dir}, charge4)
	defer sorter.close()
	for i := 0; i < 100; i++ {
		if err := spool.push(row(i)); err != nil {
			t.Fatal(err)
		}
		if err := state.put([]Value{IntValue(int64(i))}, row(i)); err != nil {
			t.Fatal(err)
		}
		if err := rows.push(7, row(i)); err != nil {
			t.Fatal(err)
		}
		if err := sorter.push(storedRow{IntValue(int64(i % 7)), IntValue(int64(i))}); err != nil {
			t.Fatal(err)
		}
		if *acct4.used > acct4.limit {
			t.Fatal("sorter charge exceeded the account")
		}
	}
	if spool.file == nil || state.disk == nil || rows.disk == nil || len(sorter.runs) == 0 {
		t.Fatal("did not spill on rejection")
	}
	if *acct.used != 0 || *acct2.used != 0 || *acct3.used != 0 {
		t.Fatal("a spilled structure kept a charge")
	}
	var seen int
	if err := spool.each(func(r storedRow) error {
		if r[0].num != int64(seen) {
			t.Fatalf("spool order %v want %d", r, seen)
		}
		seen++
		return nil
	}); err != nil || seen != 100 {
		t.Fatalf("spool replay %d %v", seen, err)
	}
	if r, ok, err := state.get([]Value{IntValue(42)}); err != nil || !ok || r[0].num != 42 {
		t.Fatalf("state lookup %v %v %v", r, ok, err)
	}
	seen = 0
	if err := rows.each(7, func(r storedRow) error {
		if r[0].num != int64(seen) {
			t.Fatalf("hash rows order %v want %d", r, seen)
		}
		seen++
		return nil
	}); err != nil || seen != 100 {
		t.Fatalf("hash rows replay %d %v", seen, err)
	}
	sorted, err := sorter.finish()
	if err != nil {
		t.Fatal(err)
	}
	defer sorted.close()
	key, position, count := int64(-1), int64(-1), 0
	for {
		r, ok, err := sorted.next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if r[0].num < key || (r[0].num == key && r[1].num < position) {
			t.Fatal("rejection runs broke the stable sort")
		}
		key, position = r[0].num, r[1].num
		count++
	}
	if count != 100 {
		t.Fatalf("sorted %d rows", count)
	}
}

// TestSpillTableMatchesMap: a spilled table keeps every key's latest value through bucket splits,
// in-place rewrites, and values that outgrow their blocks, and its directory segments stay bounded.
func TestSpillTableMatchesMap(t *testing.T) {
	dir := t.TempDir()
	d, err := newSpillTable(osSpillHost{dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{}
	const keys = 40000
	for i := 0; i < 3*keys; i++ {
		k := fmt.Sprint(i * 7919 % keys)
		if i%5 == 0 {
			k = strings.Repeat(k, 1+i%(spillInlineKey/2)) // some keys too long to read inline
		}
		v := []byte(strings.Repeat("v", i%97) + fmt.Sprint(i))
		if _, _, err := d.get(k); err != nil {
			t.Fatal(err)
		}
		if err := d.set(k, v); err != nil {
			t.Fatal(err)
		}
		want[k] = v
	}
	if d.keys != uint64(len(want)) || len(d.segments) < 2 || len(d.segments) > spillMaxSegments {
		t.Fatalf("keys %d (want %d), segments %d", d.keys, len(want), len(d.segments))
	}
	for k, v := range want {
		got, ok, err := d.get(k)
		if err != nil || !ok || !bytes.Equal(got, v) {
			t.Fatalf("get %.20q = %q %v %v, want %q", k, got, ok, err, v)
		}
	}
	if _, ok, err := d.get("absent"); ok || err != nil {
		t.Fatalf("absent key %v %v", ok, err)
	}
	d.close()
	assertNoBlockingScratch(t, dir)
}
