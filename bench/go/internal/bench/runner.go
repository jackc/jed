package bench

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// CostNode holds depth, estimated rows and cost, inclusive cost, name, detail and row counters.
type CostNode [7]any

// One untimed read's delivered rows, metered cost and physical path counters.
type Observation [3]any

// Engine is one open handle onto one dataset's database. Adapters in the cmd/bench-*
// binaries implement it per driver; everything else (param streams, timing, checksums,
// output) is shared here. Exec runs a bare statement (BEGIN/ROLLBACK/setup_sql);
// Prepare takes the corpus's $N SQL as authored — a driver that needs another
// placeholder form (SQLite ?N) rewrites it itself.
type Engine interface {
	Exec(sql string) error
	Prepare(sql string) (Stmt, error)
	// QueryInt runs a one-row, one-integer-column query (the post-run count(*) sanity
	// probe).
	QueryInt(sql string) (int64, error)
	// StoredFingerprint returns the fingerprint recorded by bench-setup for this
	// engine/dataset, or "" if none (the runner then aborts as stale). Scratch
	// databases are exempt (the runner never asks).
	StoredFingerprint() (string, error)
	Close() error
}

// Stmt is one prepared statement. Query folds each result row into sum (nil during
// warmup — rows are still fully consumed) and returns the row count; Exec is the
// no-result form for write benches.
type Stmt interface {
	Query(args []any, sum *Checksum) (int, error)
	Exec(args []any) error
	Close() error
}

// ConcurrentEngine is the OPTIONAL capability a driver implements to run the
// concurrent_read kind (spec/design/benchmarks.md §8.1): NewReaderPool opens `n`
// independent readers over the same committed data — for jed, one Database and `n` reader
// Sessions (the slice-7 convergence, session.md §2.4/§10). A driver that does not
// implement it (the Ruby gem, the wasm wrap) makes the runner SKIP the bench.
type ConcurrentEngine interface {
	NewReaderPool(n int) (ReaderPool, error)
}

// ReaderPool is a set of independent readers, one per concurrency slot. Reader(i) returns
// the i-th reader (0-based), each safe to drive from its own goroutine.
type ReaderPool interface {
	Reader(i int) Reader
	Close() error
}

// Reader runs one query at a time (re-parsing the SQL — the host session API has no
// prepared-statement form; benchmarks.md §8.1), folding rows into sum (nil during warmup).
type Reader interface {
	Query(sql string, args []any, sum *Checksum) (int, error)
}

// ConcurrentWriteEngine is the OPTIONAL capability a driver implements to run the
// concurrent_write kind (spec/design/benchmarks.md §8.1.1): NewWriterPool opens n independent
// writers on the bench's database. For jed these are n Sessions of one Database; local gives
// them commit_durability = local (validated-cow.md §4.2). A driver without it SKIPS the bench.
type ConcurrentWriteEngine interface {
	NewWriterPool(n int, local bool) (WriterPool, error)
}

// WriterPool is a set of independent writers, one per concurrency slot, each safe to drive
// from its own goroutine.
type WriterPool interface {
	Writer(i int) Writer
	Close() error
}

// Writer runs one statement as one commit.
type Writer interface {
	Exec(sql string, args []any) error
}

// HostFunctionEngine is the OPTIONAL capability of a driver that registered the bench host
// functions (bench_mix_row / bench_mix_batch / bench_mix_lane, spec/design/benchmarks.md §8.2). A
// driver without it makes the runner SKIP a host_functions bench.
type HostFunctionEngine interface {
	HostFunctions() bool
}

// ArrayParamEngine is the OPTIONAL capability of a driver that binds an int_array parameter (a
// []int64) as an array (spec/design/benchmarks.md §3). A driver without it SKIPS such a bench.
type ArrayParamEngine interface {
	ArrayParams() bool
}

// errSkip is the sentinel runOne returns when a bench does not apply to this driver (a
// concurrent_read on a driver without ConcurrentEngine). Run drops it and continues.
var errSkip = errors.New("bench skipped for this driver")

// Config is one binary's identity + driver: the Open hook receives the dataset name
// ("small" | "large" | "scratch") and returns a ready Engine — for "scratch" that means
// a fresh, empty database (file engines: new temp file; PG: jed_bench_scratch with any
// prior scratch table dropped).
type Config struct {
	Engine  string // jed | postgres | sqlite
	Lang    string // go | rust | ts
	Variant string // core | pgx | modernc | mattn-cgo | ...
	Open    func(dataDir, dataset string) (Engine, error)
	// OpenRelaxed opens a fresh scratch database under jed's synchronous = off, for a `relaxed`
	// bench (benchmarks.md §8). A jed driver without it skips such a bench; PostgreSQL and SQLite
	// switch modes through the bench's setup_sql_override instead.
	OpenRelaxed func(dataDir string) (Engine, error)
	// OpenCache opens a dataset with a jed page-cache budget of cacheBytes, for a bench that sets
	// `cache_bytes` (the larger-than-pool lanes, benchmarks.md §8.1). A jed driver without it skips
	// such a bench; the other engines ignore the field.
	OpenCache func(dataDir, dataset string, cacheBytes int) (Engine, error)
}

// Result is one JSONL line (spec/design/benchmarks.md §6); field order is the contract.
type Result struct {
	Schema      int     `json:"schema"`
	Bench       string  `json:"bench"`
	Dataset     string  `json:"dataset"`
	Engine      string  `json:"engine"`
	Lang        string  `json:"lang"`
	Variant     string  `json:"variant"`
	Iterations  int     `json:"iterations"`
	Warmup      int     `json:"warmup"`
	Readers     int     `json:"readers"` // concurrent_read: reader count; concurrent_write: writer count; 0 for the other kinds
	AllocsPerOp float64 `json:"allocs_per_op,omitempty"`
	BytesPerOp  float64 `json:"bytes_per_op,omitempty"`
	TotalNs     int64   `json:"total_ns"`
	NsPerOp     int64   `json:"ns_per_op"`
	MinNs       int64   `json:"min_ns"`
	P50Ns       int64   `json:"p50_ns"`
	P90Ns       int64   `json:"p90_ns"`
	P99Ns       int64   `json:"p99_ns"`
	RowsTotal   int64   `json:"rows_total"`
	Checksum    string  `json:"checksum"`
	Fingerprint string  `json:"fingerprint"`
	StartedAt   string  `json:"started_at"`
}

// Run executes every corpus bench that matches the filter and applies to cfg.Engine,
// emitting each verified result before starting the next benchmark.
func Run(cfg Config, corpusDir, dataDir, filter string, done []string, emit func(Result) error) error {
	corpus, err := LoadCorpus(corpusDir)
	if err != nil {
		return err
	}
	datasets, err := LoadDatasets(corpusDir)
	if err != nil {
		return err
	}
	want, err := CorpusFingerprint(corpusDir)
	if err != nil {
		return err
	}

	// A comma-separated list selects exact control names in corpus order.
	var names []string
	if strings.Contains(filter, ",") {
		names = strings.Split(filter, ",")
	}
	matched := 0
	for i := range corpus.Bench {
		b := &corpus.Bench[i]
		if len(names) > 0 && !slices.Contains(names, b.Name) || len(names) == 0 && !strings.Contains(b.Name, filter) {
			continue
		}
		if !b.RunsOn(cfg.Engine) || slices.Contains(done, b.Name) {
			continue
		}
		fmt.Fprintf(os.Stderr, "%s/%s/%s: %s (%s) ...\n", cfg.Engine, cfg.Lang, cfg.Variant, b.Name, b.Dataset)
		r, err := runOne(cfg, b, datasets, dataDir, want)
		if errors.Is(err, errSkip) {
			continue
		}
		if err != nil {
			return fmt.Errorf("bench %q: %w", b.Name, err)
		}
		if err := emit(r); err != nil {
			return err
		}
		matched++
	}
	if len(names) > 0 && matched != len(names) {
		return fmt.Errorf("wanted %d controls, ran %d", len(names), matched)
	}
	return nil
}

func runOne(cfg Config, b *Bench, datasets *Datasets, dataDir, want string) (Result, error) {
	res := Result{
		Schema: 2, Bench: b.Name, Dataset: b.Dataset, Engine: cfg.Engine, Lang: cfg.Lang,
		Variant: cfg.Variant, Iterations: b.Iterations, Warmup: b.Warmup,
		Fingerprint: want, StartedAt: time.Now().UTC().Format(time.RFC3339),
	}

	open := cfg.Open
	if b.Relaxed && cfg.Engine == "jed" {
		if cfg.OpenRelaxed == nil {
			fmt.Fprintf(os.Stderr, "  skip: %s/%s/%s has no relaxed durability mode\n", cfg.Engine, cfg.Lang, cfg.Variant)
			return res, errSkip
		}
		open = func(dataDir, _ string) (Engine, error) { return cfg.OpenRelaxed(dataDir) }
	}
	if b.CacheBytes > 0 && cfg.Engine == "jed" {
		if cfg.OpenCache == nil {
			fmt.Fprintf(os.Stderr, "  skip: %s/%s/%s cannot set a page-cache budget\n", cfg.Engine, cfg.Lang, cfg.Variant)
			return res, errSkip
		}
		open = func(dataDir, dataset string) (Engine, error) { return cfg.OpenCache(dataDir, dataset, b.CacheBytes) }
	}
	eng, err := open(dataDir, b.Dataset)
	if err != nil {
		return res, err
	}

	if b.Dataset != "scratch" {
		stored, err := eng.StoredFingerprint()
		if err != nil {
			eng.Close()
			return res, err
		}
		if stored != want {
			eng.Close()
			return res, StaleErr(b.Dataset, cfg.Engine)
		}
	}
	if b.Kind == "cold_open" {
		// The fingerprint handle is closed before measuring, so every iteration opens a file no
		// handle in this process holds (benchmarks.md §8.3).
		if err := eng.Close(); err != nil {
			return res, err
		}
		return runColdOpen(cfg, b, dataDir, res)
	}
	defer eng.Close()

	for _, sql := range b.SetupSQLFor(cfg.Engine) {
		if err := eng.Exec(sql); err != nil {
			return res, fmt.Errorf("setup_sql %q: %w", sql, err)
		}
	}
	// A separate, untimed diagnostic manifest. Emit one complete sample set on
	// stdout and no timing line. The ordinary result/checksum protocol is unchanged.
	if b.Kind == "cost" {
		type profiler interface {
			CostProbe(string, []any, *[]Observation) ([]CostNode, error)
		}
		probes := make([]profiler, len(b.Step))
		for i, step := range b.Step {
			stmt, err := eng.Prepare(step.SQL)
			if err != nil {
				return res, err
			}
			defer stmt.Close()
			p, ok := stmt.(profiler)
			if !ok {
				return res, errors.New("cost profiling requires Jed")
			}
			probes[i] = p
		}
		stream := NewParamStream(b)
		for range b.Warmup {
			stream.Next()
		}
		nodes := []CostNode{}
		var observations []Observation
		for range b.Iterations {
			params := stream.Next()
			for i, step := range b.Step {
				args := make([]any, len(step.Args))
				for j, index := range step.Args {
					args[j] = params[index-1]
				}
				part, err := probes[i].CostProbe(step.SQL, args, &observations)
				if err != nil {
					return res, err
				}
				nodes = append(nodes, part...)
			}
		}
		record := []any{b.Name, nodes}
		if len(observations) > 0 {
			record = append(record, observations)
		}
		if err := json.NewEncoder(os.Stdout).Encode(record); err != nil {
			return res, err
		}
		return res, errSkip
	}
	// A scratch write table is built by setup_sql, so its expected post-run count starts from the
	// count observed now rather than a dataset spec row count (benchmarks.md §8).
	var scratchRows int64
	if (b.Kind == "write_rollback" || b.Kind == "write_durable") && b.Dataset == "scratch" {
		if scratchRows, err = eng.QueryInt("SELECT count(*) FROM " + writeTable(b.SQL)); err != nil {
			return res, err
		}
	}

	if b.Kind == "concurrent_read" {
		ce, ok := eng.(ConcurrentEngine)
		if !ok {
			fmt.Fprintf(os.Stderr, "  skip: %s/%s/%s has no concurrent_read support\n", cfg.Engine, cfg.Lang, cfg.Variant)
			return res, errSkip
		}
		return runConcurrent(cfg, b, ce, res)
	}

	if b.Kind == "concurrent_write" {
		we, ok := eng.(ConcurrentWriteEngine)
		if !ok {
			fmt.Fprintf(os.Stderr, "  skip: %s/%s/%s has no concurrent_write support\n", cfg.Engine, cfg.Lang, cfg.Variant)
			return res, errSkip
		}
		return runConcurrentWrite(cfg, b, eng, we, res)
	}

	if b.HostFunctions {
		if he, ok := eng.(HostFunctionEngine); !ok || !he.HostFunctions() {
			fmt.Fprintf(os.Stderr, "  skip: %s/%s/%s has no bench host functions\n", cfg.Engine, cfg.Lang, cfg.Variant)
			return res, errSkip
		}
	}
	if b.HasArrayParam() {
		if ae, ok := eng.(ArrayParamEngine); !ok || !ae.ArrayParams() {
			fmt.Fprintf(os.Stderr, "  skip: %s/%s/%s binds no array parameters\n", cfg.Engine, cfg.Lang, cfg.Variant)
			return res, errSkip
		}
	}

	var stmt Stmt
	var steps []Stmt
	if b.Kind == "transaction" {
		for _, step := range b.Step {
			prepared, err := eng.Prepare(step.SQL)
			if err != nil {
				return res, err
			}
			defer prepared.Close()
			steps = append(steps, prepared)
		}
	} else {
		stmt, err = eng.Prepare(b.SQLFor(cfg.Engine))
		if err != nil {
			return res, err
		}
		defer stmt.Close()
	}

	stream := NewParamStream(b)
	sum := NewChecksum()
	sum.unordered, sum.realText = b.UnorderedRows, b.RealText > 0
	elapsed := make([]int64, 0, b.Iterations)

	observerWant := int64(0)
	iter := func(measured bool) error {
		var s *Checksum
		if measured {
			s = sum
		}
		switch b.Kind {
		case "transaction":
			params := stream.Next()
			start := time.Now()
			if err := eng.Exec("BEGIN"); err != nil {
				return err
			}
			n := 0
			for i, step := range b.Step {
				args := make([]any, len(step.Args))
				for j, index := range step.Args {
					args[j] = params[index-1]
				}
				if step.Query {
					count, err := steps[i].Query(args, s)
					if err != nil {
						return err
					}
					n += count
				} else if err := steps[i].Exec(args); err != nil {
					return err
				}
			}
			if b.ObserverSQL != "" {
				observer, ok := eng.(interface{ ObserveInt(string) (int64, error) })
				if !ok {
					return errors.New("no independent observer")
				}
				seen, err := observer.ObserveInt(b.ObserverSQL)
				if err != nil {
					return err
				}
				if seen != observerWant {
					return fmt.Errorf("observer got %d, expected %d", seen, observerWant)
				}
				observerWant++
			}
			if err := eng.Exec("COMMIT"); err != nil {
				return err
			}
			if measured {
				elapsed = append(elapsed, time.Since(start).Nanoseconds())
				res.RowsTotal += int64(n)
			}
			if n != b.ExpectRowsPerIter {
				return fmt.Errorf("transaction returned %d rows, expected %d", n, b.ExpectRowsPerIter)
			}
		case "query":
			start := time.Now()
			n, err := stmt.Query(stream.Next(), s)
			d := time.Since(start)
			if err != nil {
				return err
			}
			if measured {
				elapsed = append(elapsed, d.Nanoseconds())
				res.RowsTotal += int64(n)
				if b.ExpectRowsPerIter > 0 && n != b.ExpectRowsPerIter {
					return fmt.Errorf("expected %d rows per iteration, got %d", b.ExpectRowsPerIter, n)
				}
			}
		case "write_rollback":
			start := time.Now()
			if err := eng.Exec("BEGIN"); err != nil {
				return err
			}
			for j := 0; j < b.Batch; j++ {
				if err := stmt.Exec(stream.Next()); err != nil {
					return err
				}
			}
			if err := eng.Exec("ROLLBACK"); err != nil {
				return err
			}
			if measured {
				elapsed = append(elapsed, time.Since(start).Nanoseconds())
			}
		case "write_durable":
			// batch > 1 commits that many statements as one durable transaction (the batch-size
			// sweep, benchmarks.md §8); otherwise each statement is its own autocommit.
			start := time.Now()
			if b.Batch > 1 {
				if err := eng.Exec("BEGIN"); err != nil {
					return err
				}
				for j := 0; j < b.Batch; j++ {
					if err := stmt.Exec(stream.Next()); err != nil {
						return err
					}
				}
				if err := eng.Exec("COMMIT"); err != nil {
					return err
				}
			} else if err := stmt.Exec(stream.Next()); err != nil {
				return err
			}
			if measured {
				elapsed = append(elapsed, time.Since(start).Nanoseconds())
			}
		}
		return nil
	}

	for i := 0; i < b.Warmup; i++ {
		if err := iter(false); err != nil {
			return res, fmt.Errorf("warmup: %w", err)
		}
	}
	measure := os.Getenv("JED_BENCH_ALLOCS") == "1"
	var before, after runtime.MemStats
	if measure {
		runtime.ReadMemStats(&before)
	}
	for i := 0; i < b.Iterations; i++ {
		if err := iter(true); err != nil {
			return res, err
		}
		res.TotalNs += elapsed[i]
		if b.TimeMS > 0 {
			// Keep hashing the rest of the timed reads, but compare only the shared prefix.
			if b.Kind == "query" && i+1 == b.CheckIterations {
				res.Checksum = sum.Hex()
			}
			if i+1 >= b.CheckIterations && res.TotalNs >= b.TimeMS*1_000_000 {
				break
			}
		}
	}
	res.Iterations = len(elapsed)

	if measure {
		runtime.ReadMemStats(&after)
		res.AllocsPerOp = float64(after.Mallocs-before.Mallocs) / float64(res.Iterations)
		res.BytesPerOp = float64(after.TotalAlloc-before.TotalAlloc) / float64(res.Iterations)
	}

	// Write kinds: the checksum is the post-run sanity count(*) (§6) — rollbacks held /
	// every durable commit landed — and it must also match the locally expected count.
	if b.Kind == "transaction" {
		ok, err := eng.QueryInt(b.VerifySQL)
		if err != nil {
			return res, err
		}
		if ok != 1 {
			return res, errors.New("transaction verification failed")
		}
	} else if b.Kind != "query" {
		table := writeTable(b.SQL)
		n, err := eng.QueryInt("SELECT count(*) FROM " + table)
		if err != nil {
			return res, err
		}
		var expect int64
		switch b.Kind {
		case "write_rollback":
			if b.Dataset == "scratch" {
				expect = scratchRows
				break
			}
			ds, err := datasets.Find(b.Dataset)
			if err != nil {
				return res, err
			}
			for _, t := range ds.Table {
				if t.Name == table {
					expect = int64(t.Rows)
				}
			}
		case "write_durable":
			expect = scratchRows
			if isInsert(b.SQL) {
				expect += int64(b.Warmup+b.Iterations) * int64(max(b.Batch, 1))
			}
		}
		if n != expect {
			return res, fmt.Errorf("post-run count(*) of %s: got %d, want %d", table, n, expect)
		}
		sum.Int(n)
		sum.EndRow()
	}

	slices.Sort(elapsed)
	res.NsPerOp = res.TotalNs / int64(res.Iterations)
	res.MinNs = elapsed[0]
	res.P50Ns = percentile(elapsed, 50)
	res.P90Ns = percentile(elapsed, 90)
	res.P99Ns = percentile(elapsed, 99)
	if res.Checksum == "" {
		res.Checksum = sum.Hex()
	}
	return res, nil
}

// runConcurrent runs a concurrent_read bench (spec/design/benchmarks.md §8.1): it opens
// `readers` independent reader Sessions over one shared Database and drives the point
// lookup `iterations` times, split into `readers` contiguous param blocks (one per
// reader), in parallel. The metric is THROUGHPUT — total_ns is the wall clock of the
// concurrent measured phase, so ns_per_op = wall/iterations falls as readers scale the
// §3 lock-free read path. The answer checksum is partition-folded (each reader hashes its
// block in order; blocks combine in reader-index order), so it is identical regardless of
// goroutine scheduling, and matches the Rust/TS cores running the identical partition.
func runConcurrent(cfg Config, b *Bench, ce ConcurrentEngine, res Result) (Result, error) {
	res.Readers = b.Readers
	sql := b.SQLFor(cfg.Engine)

	stream := NewParamStream(b)
	warm := make([][]any, b.Warmup)
	for i := range warm {
		warm[i] = stream.Next()
	}
	meas := make([][]any, b.Iterations)
	for i := range meas {
		meas[i] = stream.Next()
	}
	warmBlocks := partition(warm, b.Readers)
	measBlocks := partition(meas, b.Readers)

	pool, err := ce.NewReaderPool(b.Readers)
	if err != nil {
		return res, err
	}
	defer pool.Close()

	// pass runs every reader's block concurrently, one goroutine per reader; sums[r] is
	// nil during warmup. Returns the first error any reader hit.
	pass := func(blocks [][][]any, sums []*Checksum, elapsed [][]int64, rows []int64) error {
		errs := make([]error, b.Readers)
		var wg sync.WaitGroup
		for r := 0; r < b.Readers; r++ {
			wg.Add(1)
			go func(r int) {
				defer wg.Done()
				rd := pool.Reader(r)
				for _, args := range blocks[r] {
					var s *Checksum
					if sums != nil {
						s = sums[r]
					}
					var t0 time.Time
					if elapsed != nil {
						t0 = time.Now()
					}
					n, err := rd.Query(sql, args, s)
					if err != nil {
						errs[r] = err
						return
					}
					if elapsed != nil {
						elapsed[r] = append(elapsed[r], time.Since(t0).Nanoseconds())
						rows[r] += int64(n)
						if b.ExpectRowsPerIter > 0 && n != b.ExpectRowsPerIter {
							errs[r] = fmt.Errorf("expected %d rows per iteration, got %d", b.ExpectRowsPerIter, n)
							return
						}
					}
				}
			}(r)
		}
		wg.Wait()
		return errors.Join(errs...)
	}

	// Pass 1 — warmup, untimed: populate the shared buffer pool before measuring.
	if err := pass(warmBlocks, nil, nil, nil); err != nil {
		return res, fmt.Errorf("warmup: %w", err)
	}

	// Pass 2 — measured, timed by wall clock.
	sums := make([]*Checksum, b.Readers)
	for r := range sums {
		sums[r] = NewChecksum()
	}
	elapsed := make([][]int64, b.Readers)
	rows := make([]int64, b.Readers)
	start := time.Now()
	if err := pass(measBlocks, sums, elapsed, rows); err != nil {
		return res, err
	}
	wall := time.Since(start).Nanoseconds()

	combined := NewChecksum()
	var all []int64
	var rowsTotal int64
	for r := 0; r < b.Readers; r++ {
		combined.Text(sums[r].Hex())
		all = append(all, elapsed[r]...)
		rowsTotal += rows[r]
	}
	slices.Sort(all)
	res.TotalNs = wall
	res.NsPerOp = wall / int64(b.Iterations)
	res.MinNs = all[0]
	res.P50Ns = percentile(all, 50)
	res.P90Ns = percentile(all, 90)
	res.P99Ns = percentile(all, 99)
	res.RowsTotal = rowsTotal
	res.Checksum = combined.Hex()
	return res, nil
}

// runColdOpen runs a cold_open bench (spec/design/benchmarks.md §8.3): every iteration opens a
// fresh handle onto the dataset through the driver's own Open, prepares the bench SQL, and runs it
// once — the time to a first answer. The handle is closed after the timed span, so close cost is not
// measured and no two handles are ever open at once.
func runColdOpen(cfg Config, b *Bench, dataDir string, res Result) (Result, error) {
	stream := NewParamStream(b)
	sum := NewChecksum()
	elapsed := make([]int64, 0, b.Iterations)
	sql := b.SQLFor(cfg.Engine)

	iter := func(measured bool) error {
		var s *Checksum
		if measured {
			s = sum
		}
		args := stream.Next()
		start := time.Now()
		eng, err := cfg.Open(dataDir, b.Dataset)
		if err != nil {
			return err
		}
		stmt, err := eng.Prepare(sql)
		if err != nil {
			eng.Close()
			return err
		}
		n, err := stmt.Query(args, s)
		d := time.Since(start)
		stmt.Close()
		if cerr := eng.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		if measured {
			elapsed = append(elapsed, d.Nanoseconds())
			res.RowsTotal += int64(n)
			if b.ExpectRowsPerIter > 0 && n != b.ExpectRowsPerIter {
				return fmt.Errorf("expected %d rows per iteration, got %d", b.ExpectRowsPerIter, n)
			}
		}
		return nil
	}

	for i := 0; i < b.Warmup; i++ {
		if err := iter(false); err != nil {
			return res, fmt.Errorf("warmup: %w", err)
		}
	}
	for i := 0; i < b.Iterations; i++ {
		if err := iter(true); err != nil {
			return res, err
		}
	}

	slices.Sort(elapsed)
	for _, d := range elapsed {
		res.TotalNs += d
	}
	res.NsPerOp = res.TotalNs / int64(b.Iterations)
	res.MinNs = elapsed[0]
	res.P50Ns = percentile(elapsed, 50)
	res.P90Ns = percentile(elapsed, 90)
	res.P99Ns = percentile(elapsed, 99)
	res.Checksum = sum.Hex()
	return res, nil
}

// percentile returns the lower sample percentile from an already-sorted, non-empty
// distribution. The index floor((n-1)*pct/100) keeps p50 identical to the historical
// lower median and is mirrored by every harness (benchmarks.md §6).
func percentile(sorted []int64, pct int) int64 {
	return sorted[(len(sorted)-1)*pct/100]
}

// partition tiles items into n contiguous blocks (the first len%n blocks get one extra),
// the deterministic per-reader split the concurrent checksum folds over.
// runConcurrentWrite runs a concurrent_write bench (spec/design/benchmarks.md §8.1.1): the param
// stream is split into `writers` contiguous blocks and each block commits on its own writer and
// goroutine, one statement per commit. total_ns is the wall clock of the measured phase, so
// ns_per_op is throughput latency; the percentiles are per-commit latencies as each writer saw
// them. The checksum is the post-run row count, as for every write kind.
func runConcurrentWrite(cfg Config, b *Bench, eng Engine, we ConcurrentWriteEngine, res Result) (Result, error) {
	res.Readers = b.Writers
	sql := b.SQLFor(cfg.Engine)
	count := "SELECT count(*) FROM " + writeTable(b.SQL)
	before, err := eng.QueryInt(count)
	if err != nil {
		return res, err
	}

	stream := NewParamStream(b)
	warm := make([][]any, b.Warmup)
	for i := range warm {
		warm[i] = stream.Next()
	}
	meas := make([][]any, b.Iterations)
	for i := range meas {
		meas[i] = stream.Next()
	}

	pool, err := we.NewWriterPool(b.Writers, b.CommitDurability == "local")
	if err != nil {
		return res, err
	}
	defer pool.Close()

	// pass runs every writer's block concurrently; elapsed is nil during warmup.
	pass := func(blocks [][][]any, elapsed [][]int64) error {
		errs := make([]error, b.Writers)
		var wg sync.WaitGroup
		for w := 0; w < b.Writers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				wr := pool.Writer(w)
				for _, args := range blocks[w] {
					t0 := time.Now()
					if err := wr.Exec(sql, args); err != nil {
						errs[w] = err
						return
					}
					if elapsed != nil {
						elapsed[w] = append(elapsed[w], time.Since(t0).Nanoseconds())
					}
				}
			}(w)
		}
		wg.Wait()
		return errors.Join(errs...)
	}

	if err := pass(partition(warm, b.Writers), nil); err != nil {
		return res, fmt.Errorf("warmup: %w", err)
	}
	elapsed := make([][]int64, b.Writers)
	start := time.Now()
	if err := pass(partition(meas, b.Writers), elapsed); err != nil {
		return res, err
	}
	wall := time.Since(start).Nanoseconds()

	n, err := eng.QueryInt(count)
	if err != nil {
		return res, err
	}
	if expect := before + int64(b.Warmup+b.Iterations); n != expect {
		return res, fmt.Errorf("post-run count(*): got %d, want %d", n, expect)
	}
	sum := NewChecksum()
	sum.Int(n)
	sum.EndRow()

	var all []int64
	for _, e := range elapsed {
		all = append(all, e...)
	}
	slices.Sort(all)
	res.TotalNs = wall
	res.NsPerOp = wall / int64(b.Iterations)
	res.MinNs = all[0]
	res.P50Ns = percentile(all, 50)
	res.P90Ns = percentile(all, 90)
	res.P99Ns = percentile(all, 99)
	res.Checksum = sum.Hex()
	return res, nil
}

func partition[T any](items []T, n int) [][]T {
	blocks := make([][]T, n)
	base, extra := len(items)/n, len(items)%n
	idx := 0
	for r := 0; r < n; r++ {
		size := base
		if r < extra {
			size++
		}
		blocks[r] = items[idx : idx+size]
		idx += size
	}
	return blocks
}

// isInsert reports whether a write bench's statement adds one row per iteration (an INSERT) rather
// than changing rows in place (an UPDATE).
func isInsert(sql string) bool {
	fields := strings.Fields(sql)
	return len(fields) > 0 && strings.EqualFold(fields[0], "INSERT")
}

// writeTable extracts the target table of a write statement — the word after INTO
// (INSERT), UPDATE, FROM (DELETE), or TABLE (ALTER TABLE) — for the post-run count.
func writeTable(sql string) string {
	fields := strings.Fields(sql)
	for i, f := range fields {
		if (strings.EqualFold(f, "INTO") || strings.EqualFold(f, "UPDATE") || strings.EqualFold(f, "FROM") || strings.EqualFold(f, "TABLE")) && i+1 < len(fields) {
			name, _, _ := strings.Cut(fields[i+1], "(")
			return name
		}
	}
	panic("write bench SQL has no INSERT / UPDATE / DELETE / ALTER TABLE target table: " + sql)
}
