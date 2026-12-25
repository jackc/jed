package jed

import (
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func distinctSession(t *testing.T, file string) *Session {
	t.Helper()
	return laneSession(t, file, []string{
		"CREATE TABLE t(id i32 PRIMARY KEY,k i32,tag text,flag boolean,x f64)",
		"INSERT INTO t SELECT g,CASE WHEN g%11=0 THEN NULL ELSE g%37 END,CASE WHEN g%7=0 THEN NULL WHEN g%5=0 THEN '' WHEN g%3=0 THEN '東京' ELSE repeat('x',170) END,CASE WHEN g%13=0 THEN NULL ELSE g%2=0 END,CASE WHEN g%5=0 THEN 'NaN'::f64 WHEN g%3=0 THEN '-0'::f64 ELSE 0::f64 END FROM generate_series(1,1103) g",
	})
}

func TestLeafTypedDistinct(t *testing.T) {
	for _, file := range []string{"distinct.jed", ""} {
		s := distinctSession(t, file)
		tools := s.engine.session.lane
		const cte = "WITH c AS MATERIALIZED (SELECT id,k,tag,flag,x FROM t) "
		const shared = cte + "SELECT (SELECT count(*) FROM (SELECT DISTINCT k FROM c) d), (SELECT count(*) FROM c)"
		for _, tc := range []struct {
			sql  string
			path bool
		}{
			{cte + "SELECT DISTINCT k FROM c", true},
			{cte + "SELECT DISTINCT k FROM c LIMIT 16 OFFSET 9", true},
			{shared, true},
			{cte + "SELECT DISTINCT tag,flag,x FROM c ORDER BY flag DESC NULLS LAST,tag NULLS FIRST,x", true},
			{cte + "SELECT DISTINCT k,tag,k FROM c WHERE flag OR flag IS NULL ORDER BY k LIMIT 390 OFFSET 32", true},
			{cte + "SELECT DISTINCT k,tag FROM c ORDER BY tag DESC,k OFFSET 3000", true},
			{cte + "SELECT DISTINCT x FROM c WHERE id<0", true},
			{cte + "SELECT DISTINCT x FROM c ORDER BY x", true},
			{cte + "SELECT DISTINCT flag FROM c WHERE k IS NULL", true},
			{cte + "SELECT DISTINCT tag FROM c ORDER BY tag", true},
			{cte + "SELECT DISTINCT tag,k,tag FROM c WHERE flag ORDER BY k", true},
			{cte + "SELECT DISTINCT id FROM c ORDER BY id DESC LIMIT 10 OFFSET 998", true},
			{cte + "SELECT count(*),count(k) FROM (SELECT DISTINCT k FROM c) d", true},
			{cte + "SELECT count(k) FROM (SELECT DISTINCT k FROM c ORDER BY k) d", true},
			{cte + "SELECT DISTINCT k FROM c WHERE 1/(id-600)>0", false},
			{"SELECT DISTINCT v FROM (SELECT k AS v FROM t LIMIT 1003) d ORDER BY v", true},
			{"SELECT DISTINCT k,tag FROM t WHERE id>=29 ORDER BY k,tag", true},
			{"SELECT DISTINCT flag,x FROM t", true},
			{cte + "SELECT DISTINCT k+1 FROM c", false},
			{cte + "SELECT DISTINCT ON (k) k,id FROM c ORDER BY k,id", false},
		} {
			tools.typed = executionPaths{}
			got, cost := laneMeteredOutcome(s, tc.sql)
			paths := tools.typed
			tools.relationsOff = true
			want, wcost := laneMeteredOutcome(s, tc.sql)
			tools.relationsOff = false
			prefix := "cost "
			if strings.Contains(tc.sql, "1/(id") {
				prefix = "22012"
			}
			if !strings.HasPrefix(got, prefix) || got != want || cost != wcost || (paths.distinct > 0) != tc.path {
				t.Errorf("%q %s: %.120s (%d), want %.120s (%d), paths %+v", file, tc.sql, got, cost, want, wcost, paths)
			}
			var wantRows uint64
			if tc.sql == shared {
				wantRows = 2 // Each scalar subquery materializes its one count.
			}
			if tc.path && (paths.materializedRows != wantRows || (paths.ordered > 0) != strings.Contains(tc.sql, "ORDER BY")) {
				t.Errorf("%q %s: unexpected materialization or ordering: %+v", file, tc.sql, paths)
			}
		}
	}
}

func TestLeafTypedCountDistinct(t *testing.T) {
	for _, file := range []string{"counts.jed", ""} {
		s := distinctSession(t, file)
		tools := s.engine.session.lane
		const cte = "WITH c AS MATERIALIZED (SELECT id,k,tag,flag,x FROM t) "
		for _, tc := range []struct {
			sql  string
			path bool
		}{
			{"SELECT count(DISTINCT k) FROM t", true},
			{"SELECT count(DISTINCT tag) FROM t WHERE id>=253", true},
			{"SELECT count(DISTINCT id) FROM t WHERE id<0", true},
			{"SELECT count(DISTINCT k) FROM (SELECT k FROM t LIMIT 1027) d", true},
			{cte + "SELECT count(DISTINCT x) FROM c", true},
			{cte + "SELECT count(DISTINCT tag) FROM c WHERE flag", true},
			{cte + "SELECT count(DISTINCT flag) FROM c", true},
			{cte + "SELECT count(DISTINCT k) FROM c WHERE k IS NULL", true},
			{cte + "SELECT count(DISTINCT id) FROM c WHERE id<0", true},
			{cte + "SELECT (SELECT count(DISTINCT k) FROM c),(SELECT count(*) FROM c)", true},
			{cte + "SELECT count(DISTINCT k+0) FROM c", false},
			{cte + "SELECT count(DISTINCT k),count(*) FROM c", false},
			{cte + "SELECT count(DISTINCT k) FILTER (WHERE flag) FROM c", false},
			{cte + "SELECT count(DISTINCT k) FROM c GROUP BY flag ORDER BY flag", false},
			{cte + "SELECT sum(DISTINCT k) FROM c", false},
		} {
			tools.typed = executionPaths{}
			got, cost := laneMeteredOutcome(s, tc.sql)
			paths := tools.typed
			tools.relationsOff = true
			want, wcost := laneMeteredOutcome(s, tc.sql)
			tools.relationsOff = false
			if !strings.HasPrefix(got, "cost ") || got != want || cost != wcost || (paths.countDistinct > 0) != tc.path {
				t.Errorf("%q %s: %.120s (%d), want %.120s (%d), paths %+v", file, tc.sql, got, cost, want, wcost, paths)
			}
		}
	}
}

// Compare exact first-occurrence masks and charges, including samples that
// SQL cannot distinguish on output (NaN payloads and the sign of zero).
func TestLeafTypedDistinctKeys(t *testing.T) {
	src := &typedRelation{types: []colType{
		{Scalar: scalarInt16},
		{Scalar: scalarInt32},
		{Scalar: scalarInt64},
		{Scalar: scalarBool},
		{Scalar: scalarFloat32},
		{Scalar: scalarFloat64},
		{Scalar: scalarText},
		{Scalar: scalarText},
	}}
	floats := []float64{math.Copysign(0, -1), 0, math.NaN(), math.Float64frombits(0xfff8000000000123), math.Inf(-1), math.Inf(1), -3.25}
	texts := []Value{NullValue(), TextValue(""), TextValue("a|b"), TextValue("a"), TextValue(strings.Repeat("東", 50))}
	tails := []Value{TextValue(""), NullValue(), TextValue("c"), TextValue("b|c"), TextValue("|")}
	for i := range 3*typedBatchRows + 17 {
		f := floats[i%len(floats)]
		j := i % len(texts)
		row := storedRow{
			IntValue(math.MinInt16 + int64(i%3)), IntValue(math.MaxInt32 - int64(i%7)), IntValue(math.MinInt64 + int64(i%9)),
			BoolValue(i%2 == 0), Float32Value(float32(f)), Float64Value(f), texts[j], tails[j],
		}
		if i%11 == 0 {
			clear(row)
		}
		src.appendRow(row)
	}
	for _, cols := range [][]int{{0}, {1}, {2}, {3}, {4}, {5}, {6}, {6, 7}, {6, 5, 3, 6}, {0, 1, 2, 3, 4, 5, 6, 7}} {
		r := typedReader{source: src, plan: &selectPlan{}, selected: make([][4]uint64, len(src.blocks))}
		for _, j := range cols {
			r.plan.projections = append(r.plan.projections, &rExpr{kind: reColumn, index: j})
		}
		want := make([][4]uint64, len(src.blocks))
		seen := make(map[string]bool)
		key := make(storedRow, len(cols))
		ref := newMeter()
		for pos := range src.n {
			k, i := pos/typedBatchRows, pos%typedBatchRows
			if k == 1 || pos%13 == 0 {
				continue
			}
			bit := uint64(1) << (63 - i%64)
			r.selected[k][i/64] |= bit
			r.count++
			for j, col := range cols {
				key[j] = src.blocks[k].columns[col].value(i)
			}
			if err := chargeHashKeys(ref, key); err != nil {
				t.Fatal(err)
			}
			if s := distinctRowKey(key); !seen[s] {
				ref.Charge(costs.StateEntry)
				seen[s] = true
				want[k][i/64] |= bit
			}
		}
		m := newMeter()
		if err := r.deduplicate(m, nil); err != nil {
			t.Fatal(err)
		}
		if r.count != len(seen) || !slices.Equal(r.selected, want) || m.Accrued != ref.Accrued {
			t.Errorf("slots %v: got %d keys, cost %d, mask %x, want %d, %d, %x", cols, r.count, m.Accrued, r.selected, len(seen), ref.Accrued, want)
		}
	}
}

// Compare spill transitions and serialized spool rows. A masked text
// slot must not contribute to the sort size or appear in a replay.
func TestLeafTypedDistinctSpill(t *testing.T) {
	s := laneSession(t, "distinct_spill.jed", []string{
		"CREATE TABLE t(id i32 PRIMARY KEY,k i32,tag text)",
		"INSERT INTO t SELECT g,g%31,CASE WHEN g%2=0 THEN '東京' ELSE NULL END FROM generate_series(1,1000) g",
	})
	tools := s.engine.session.lane
	const one = "WITH c AS MATERIALIZED (SELECT id,k,tag FROM t) SELECT DISTINCT k FROM c ORDER BY k"
	const tags = "WITH c AS MATERIALIZED (SELECT k,tag FROM t) SELECT DISTINCT tag FROM c ORDER BY tag"
	const dup = "WITH c AS MATERIALIZED (SELECT id FROM t) SELECT DISTINCT id,id FROM c ORDER BY id DESC"
	const counted = "WITH c AS MATERIALIZED (SELECT id FROM t) SELECT count(DISTINCT id) FROM c"
	const countedText = "WITH c AS MATERIALIZED (SELECT tag FROM t) SELECT count(DISTINCT tag) FROM c"
	run := func(sql string, off bool) (string, int64, *joinTestSpill) {
		tools.typed = executionPaths{}
		tools.relationsOff = off
		files := &joinTestSpill{}
		s.engine.spill = files
		out, cost := laneMeteredOutcome(s, sql)
		return out, cost, files
	}
	for _, tc := range []struct {
		sql           string
		work          int
		memory, limit int64
		typed         bool
	}{
		{one, 128000, 0, 0, true},
		{one, 127999, 0, 0, false},
		{tags, 99000, 0, 0, true},
		{tags, 98999, 0, 0, false},
		{dup, 96000, 0, 0, true},
		{dup, 95999, 0, 0, false},
		{one, 200000, 200000, 0, false},
		{one, 128000, 1 << 26, 0, true},
		{dup, 96000, 1 << 26, 0, true},
		{dup, 95999, 1 << 26, 0, false},
		{counted, 128000, 1 << 26, 0, true},
		{counted, 127999, 1 << 26, 0, false},
		// Only two text values occur. Their survivors and membership
		// fit even though the all-unique upper bounds exceed work_mem.
		{countedText, 67000, 1 << 26, 0, true},
		{"WITH c AS MATERIALIZED (SELECT tag FROM t) SELECT DISTINCT tag,tag FROM c ORDER BY tag", 67000, 1 << 26, 0, true},
		{one, 200000, 0, 1800, false},
		{"SELECT DISTINCT k FROM t ORDER BY k", 4096, 0, 0, false},
		{counted, 128000, 0, 0, true},
		{counted, 127999, 0, 0, false},
		{countedText, 131000, 0, 0, true},
		{countedText, 67000, 0, 0, true},
		{countedText, 67000, 1 << 26, 1 << 24, true},
		{dup, 95999, 1 << 26, 1 << 24, false},
		{counted, 127999, 1 << 26, 1 << 24, false},
		{counted, 200000, 200000, 0, false},
		{counted, 200000, 0, 1800, false},
		{"SELECT count(DISTINCT id) FROM t", 4096, 0, 0, false},
	} {
		s.setWorkMemRaw(tc.work)
		s.setMaxQueryMemoryBytesRaw(tc.memory)
		s.setMaxCostRaw(tc.limit)
		want, wcost, wfiles := run(tc.sql, true)
		got, cost, files := run(tc.sql, false)
		if got != want || cost != wcost || !reflect.DeepEqual(files, wfiles) || (tools.typed.distinct+tools.typed.countDistinct > 0) != tc.typed {
			t.Errorf("%+v: %.100s (%d %v), want %.100s (%d %v), paths %+v", tc, got, cost, files.kinds, want, wcost, wfiles.kinds, tools.typed)
		}
	}
}

// Time the two operators on the same prepared blocks, outside the SQL
// driver, producer and output conversion. Neither benchmark times the other.
func BenchmarkTypedDistinct(b *testing.B) {
	db := memDB()
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	s.engine.spill = &joinTestSpill{}
	s.setWorkMemRaw(1 << 24)
	p := &selectPlan{distinct: true, projections: []*rExpr{{kind: reColumn, index: 1}}, order: []orderSlot{{idx: 1}}}
	r := &typedReader{env: &evalEnv{exec: s.engine}, plan: p, source: &typedRelation{types: []colType{
		{Scalar: scalarInt32}, {Scalar: scalarInt32}, {Scalar: scalarText}, {Scalar: scalarFloat64},
	}}}
	tags := []Value{NullValue(), TextValue(""), TextValue("東京"), TextValue(strings.Repeat("x", 170))}
	unique := make([]storedRow, 10000)
	for i := 1; i <= 10000; i++ {
		v := IntValue(int64(i%101 - 50))
		if i%19 == 0 {
			v = NullValue()
		}
		id := IntValue(int64(i))
		unique[i-1] = storedRow{id}
		r.source.appendRow(storedRow{id, v, tags[i%len(tags)], Float64Value(float64(i%101) / 7)})
	}
	r.count = r.source.n
	m := newMeter()
	if err := r.selectRows(m); err != nil {
		b.Fatal(err)
	}
	benchSort := func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			order, err := r.orderPositions(m)
			if err != nil || len(order) != r.count {
				b.Fatalf("sort: %d %v", len(order), err)
			}
		}
	}
	b.Run("SortAll", benchSort)
	all := slices.Clone(r.selected)
	reset := func() {
		copy(r.selected, all)
		r.count = r.source.n
	}
	benchKeys := func(name string, want int, slots ...int) {
		p.projections = nil
		for _, slot := range slots {
			p.projections = append(p.projections, &rExpr{kind: reColumn, index: slot})
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				reset()
				if err := r.deduplicate(m, nil); err != nil || r.count != want {
					b.Fatalf("distinct: %d, want %d, err %v", r.count, want, err)
				}
			}
		})
	}
	benchKeys("Unique", 10000, 0)
	benchKeys("Text", 4, 2)
	benchKeys("Float", 101, 3)
	benchKeys("Tuple", 102*4, 1, 2)
	benchKeys("Dedup", 102, 1)
	reset()
	if err := r.deduplicate(m, nil); err != nil || r.count != 102 {
		b.Fatalf("distinct: %d %v", r.count, err)
	}
	b.Run("SortSurvivors", benchSort)
	// Isolate membership on the ordinary row path before its first spill.
	b.Run("RowUnique", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			seen := newStateMap(s.engine)
			for _, row := range unique {
				if ok, err := seen.insert(row); err != nil || !ok {
					b.Fatalf("insert: %t %v", ok, err)
				}
			}
			seen.close()
		}
	})
}

// Compare first-occurrence charges, including the exact prefix on
// rejection and the bytes of the ordered scratch rows after replay.
func TestLeafTypedDistinctMemory(t *testing.T) {
	for _, file := range []string{"", "distinct-memory.jed"} {
		s := distinctSession(t, file)
		mustExec(t, s, "CREATE TABLE amounts(id i32 PRIMARY KEY,n numeric(38,2))")
		mustExec(t, s, "INSERT INTO amounts SELECT id,k*18446744073709551616.00 FROM t")
		run := blockingMemoryRun(t, s, file != "")
		const high = 1 << 27
		const cte = "WITH c AS MATERIALIZED (SELECT id,k,tag,flag,x FROM t) "
		for _, sql := range []string{
			"SELECT DISTINCT tag,k,tag FROM t WHERE id>=20 ORDER BY k,tag LIMIT 9 OFFSET 2",
			"SELECT DISTINCT k,flag FROM t",
			"SELECT count(DISTINCT tag) FROM t WHERE id>=20",
			"SELECT count(DISTINCT id) FROM t",
			cte + "SELECT DISTINCT tag FROM c",
			cte + "SELECT DISTINCT tag,tag,id FROM c ORDER BY id DESC LIMIT 19 OFFSET 7",
			cte + "SELECT DISTINCT flag,x,k FROM c WHERE tag IS NULL ORDER BY x,flag,k LIMIT 0",
			cte + "SELECT DISTINCT k FROM c WHERE id<0",
			cte + "SELECT count(DISTINCT x) FROM c WHERE flag",
			cte + "SELECT count(DISTINCT tag) FROM c WHERE tag IS NULL",
			cte + "SELECT count(DISTINCT id) FROM c",
			cte + "SELECT count(*) FROM (SELECT DISTINCT tag,k FROM c) d",
			cte + "SELECT k,count(tag) FROM (SELECT DISTINCT tag,k FROM c) d WHERE k<>2 GROUP BY k ORDER BY k",
			cte + "SELECT count(*) FROM (SELECT DISTINCT tag,k FROM c ORDER BY k,tag LIMIT 11 OFFSET 3) d",
			cte + "SELECT (SELECT count(DISTINCT k) FROM c),(SELECT count(*) FROM (SELECT DISTINCT k FROM c) d)",
			"WITH c AS MATERIALIZED (SELECT n FROM amounts) SELECT DISTINCT n,n FROM c ORDER BY n",
			"WITH c AS MATERIALIZED (SELECT n FROM amounts) SELECT count(DISTINCT n) FROM c",
		} {
			s.setWorkMemRaw(high)
			base := run(sql, true, high, 0)
			if !strings.HasPrefix(base.out, "cost ") {
				t.Fatalf("%s: %.120s", sql, base.out)
			}
			for _, mem := range []int64{high, base.peak, base.peak - 1, base.peak * 3 / 4, base.peak / 3} {
				for _, limit := range []int64{0, base.cost + 1} {
					want := run(sql, true, mem, limit)
					got := run(sql, false, mem, limit)
					paths := s.engine.session.lane.typed
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("%s %s limit %d: got %.80s cost %d peak %d, want %.80s cost %d peak %d, paths %+v", file, sql, mem, got.out, got.cost, got.peak, want.out, want.cost, want.peak, paths)
					}
					if (limit == 0 || strings.HasPrefix(sql, "WITH c")) && mem >= base.peak && paths.distinct+paths.countDistinct == 0 {
						t.Fatalf("%s %s memory %d cost %d: missed typed DISTINCT %+v", file, sql, mem, limit, paths)
					}
				}
			}
		}
	}
}

func TestLeafTypedDistinctMemoryPull(t *testing.T) {
	for _, file := range []string{"", "distinct-cursor.jed"} {
		s := distinctSession(t, file)
		s.setMaxQueryMemoryBytesRaw(1 << 27)
		const sql = "SELECT DISTINCT k,k FROM t ORDER BY k LIMIT 3 OFFSET 5"
		rows, err := s.queryValues(sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatal(rows.Err())
		}
		c := rows.cursor.(*bufferedScanCursor)
		const width = memoryRow + 2*memoryValue
		want := 38 * width // NULL and all 37 integers
		if file == "" {
			want -= width
		} // eager cursor transferred one row
		if c.em.typed == nil || *c.meter.query.used != want {
			t.Fatalf("%s: want typed buffer holding %d, got %d", file, want, *c.meter.query.used)
		}
		if err := rows.Close(); err != nil || *c.meter.query.used != 0 {
			t.Fatalf("close: %v, held %d", err, *c.meter.query.used)
		}
	}
}
