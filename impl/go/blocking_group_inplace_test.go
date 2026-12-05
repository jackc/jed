package jed

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
)

// inPlaceGroupQueries cover every packed shape the grouped fold writes in place or replaces: fixed
// and growing tuples, collations, retained inputs, DISTINCT, FILTER, in-aggregate ORDER BY, grouping
// sets, and the whole-table group.
var inPlaceGroupQueries = []string{
	"SELECT g, h, count(*), count(v), sum(v), sum(d), avg(d), min(h), max(d), bool_and(b), bit_or(v) FROM t GROUP BY g, h ORDER BY 1, 2",
	"SELECT g % 7, string_agg(h, ',' ORDER BY id), json_agg(v), count(DISTINCT v), sum(v) FILTER (WHERE b), array_agg(id ORDER BY id DESC) FROM t GROUP BY g % 7 ORDER BY 1",
	"SELECT g, h, sum(d), max(h) FROM t GROUP BY ROLLUP (g, h) ORDER BY 1, 2",
	"SELECT g, var_samp(d), stddev_pop(v::float8), corr(v, g), sum(v::float8), regr_count(v, g) FROM t GROUP BY g ORDER BY g",
	"SELECT count(*), sum(d), min(h), max(v) FROM t",
	"SELECT h, count(*) FROM t WHERE v > 0 GROUP BY h HAVING sum(d) > 0 ORDER BY h",
}

// TestGroupedFoldInPlaceMatchesLoadAndPut: folding the resident group state map in place is
// indistinguishable from loading and putting each state (memory.md §6.6.2) — the same rows, cost,
// error, and query-memory peak at every work_mem (so the map spills at the same row) and under budgets
// around each statement's peak (so the same reservation is rejected).
func TestGroupedFoldInPlaceMatchesLoadAndPut(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "inplace.jed"), CreateOptions{Open: OpenOptions{SkipFsync: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.setSpillDirForTest(dir)
	s := mustSession(db, SessionOptions{})
	defer s.Close()
	mustExec(t, s, "CREATE TABLE t (id i32 PRIMARY KEY, g i32, h text, d decimal, v i32, b bool)")
	rng := rand.New(rand.NewSource(7))
	var values []string
	for id := 1; id <= 600; id++ {
		h := "NULL"
		if rng.Intn(9) != 0 {
			h = fmt.Sprintf("'%s'", strings.Repeat(string(rune('a'+rng.Intn(5))), 1+rng.Intn(40)))
		}
		// Decimals of growing magnitude and scale, so a sum's digit groups change as it folds.
		d := fmt.Sprintf("%d.%0*d", rng.Intn(1+id*id*10), rng.Intn(6), rng.Intn(1000))
		if strings.HasSuffix(d, ".") {
			d = d[:len(d)-1]
		}
		values = append(values, fmt.Sprintf("(%d, %d, %s, %s, %d, %v)", id, rng.Intn(25), h, d, rng.Intn(200)-50, rng.Intn(3) != 0))
	}
	mustExec(t, s, "INSERT INTO t VALUES "+strings.Join(values, ", "))

	type result struct {
		rows string
		cost int64
		err  string
		peak int64
	}
	run := func(sql string, workMem int, budget int64, loadAndPut bool) result {
		loadAndPutGroupsForTest = loadAndPut
		defer func() { loadAndPutGroupsForTest = false }()
		s.setWorkMemRaw(workMem)
		s.setMaxQueryMemoryBytesRaw(budget)
		resetQueryMemoryPeak()
		out, err := queryOutcome(s, sql, nil)
		r := result{peak: queryMemoryPeakForTooling()}
		if err != nil {
			r.err = err.Error()
			return r
		}
		var b strings.Builder
		for _, row := range out.Rows {
			for _, v := range row {
				b.WriteString(v.String())
				b.WriteByte('|')
			}
			b.WriteByte('\n')
		}
		r.rows, r.cost = b.String(), out.Cost
		return r
	}
	for _, sql := range inPlaceGroupQueries {
		if r := run(sql, 1<<30, 0, false); r.err != "" || r.rows == "" {
			t.Fatalf("%s: %+v", sql, r)
		}
		for _, workMem := range []int{0, 256, 1024, 4096, 16384, 1 << 30} {
			// The unlimited account, a huge active one, then budgets around the statement's peak.
			budgets := []int64{0, 1 << 40}
			peak := run(sql, workMem, 1<<40, true).peak
			for _, b := range []int64{peak, peak - 1, peak * 3 / 4, peak / 2, peak / 4} {
				if b > 0 {
					budgets = append(budgets, b)
				}
			}
			for _, budget := range budgets {
				got, want := run(sql, workMem, budget, false), run(sql, workMem, budget, true)
				if got != want {
					t.Fatalf("%s\nwork_mem %d budget %d:\nin place  %+v\nload/put  %+v", sql, workMem, budget, got, want)
				}
			}
		}
	}
}

// TestPackedFixedSizeHolds: an aggregate packedFixedSize names keeps its packed tuple's measure
// through every fold, so the in-place fold may skip measuring it (memory.md §6.6.2).
func TestPackedFixedSizeHolds(t *testing.T) {
	zone := newSession(NewEnvironment()).timeZone
	inputs := func(plan aggPlan) []Value {
		switch plan {
		case planSumFloat32, planAvgFloat32:
			return []Value{NullValue(), Float32Value(1.5), Float32Value(-3e38), Float32Value(3e38)}
		case planSumFloat64, planAvgFloat64, planVarPopFloat, planVarSampFloat, planStddevSampFloat, planStddevPopFloat:
			return []Value{NullValue(), Float64Value(2.25), Float64Value(-1e300), Float64Value(7)}
		case planRegrCount, planCovarPop, planCovarSamp, planCorr, planRegrAvgx, planRegrAvgy, planRegrSxx, planRegrSyy, planRegrSxy, planRegrSlope, planRegrIntercept, planRegrR2:
			return []Value{
				CompositeValue([]Value{NullValue(), Float64Value(1)}),
				CompositeValue([]Value{Float64Value(3), Float64Value(-2)}),
				CompositeValue([]Value{Float64Value(1e10), Float64Value(5)}),
			}
		default:
			return []Value{NullValue(), IntValue(5), IntValue(-1 << 40), IntValue(1 << 50)}
		}
	}
	for plan := aggPlan(0); plan <= planHypoCumeDist; plan++ {
		spec := aggSpec{plan: plan}
		if !packedFixedSize(spec) {
			continue
		}
		a := newAccFromSpec(spec, zone)
		want := memValueBytes(CompositeValue(blockingAccRow(a)))
		for _, v := range inputs(plan) {
			if err := a.fold(v, &costMeter{}); err != nil {
				continue // an overflow leaves the tuple as it was
			}
			if got := memValueBytes(CompositeValue(blockingAccRow(a))); got != want {
				t.Fatalf("plan %v: packed tuple measures %d after folding %v, %d fresh", plan, got, v, want)
			}
		}
	}
}
