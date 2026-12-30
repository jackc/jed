// bench-jed benchmarks the Go jed core (spec/design/benchmarks.md §6/§7).
package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
	"github.com/jackc/jed/impl/go/hostext/layouts"

	"jed-bench/internal/bench"
)

// Read the run profile once, outside measured opens.
var instrumentation = os.Getenv("JED_BENCH_INSTRUMENTATION")

var limits = jed.SessionOptions{
	CapturePlan:         instrumentation == "plan" || instrumentation == "plan_paths",
	CapturePaths:        instrumentation == "paths" || instrumentation == "plan_paths",
	MaxCost:             benchLimit("MAX_COST"),
	LifetimeMaxCost:     benchLimit("LIFETIME_MAX_COST"),
	MaxQueryMemoryBytes: benchLimit("MAX_QUERY_MEMORY_BYTES"),
}

func benchLimit(key string) int64 {
	s := os.Getenv("JED_BENCH_" + key)
	if s == "" {
		return 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		panic("invalid benchmark limit " + key)
	}
	return n
}

func main() {
	bench.Main(bench.Config{
		Engine: "jed", Lang: "go", Variant: "core", Open: open, OpenRelaxed: openRelaxed,
		OpenCache: func(dataDir, dataset string, cacheBytes int) (bench.Engine, error) {
			return openWith(dataDir, dataset, cacheBytes)
		},
	})
}

// openRelaxed creates a fresh scratch database under synchronous = off (spec/design/validated-cow.md
// §4): commits batch their durable barrier.
func openRelaxed(dataDir string) (bench.Engine, error) {
	return openScratch(dataDir, jed.SynchronousOff)
}

func openScratch(dataDir string, synchronous jed.Synchronous) (bench.Engine, error) {
	e := &engine{dataDir: dataDir, dataset: "scratch"}
	env, err := benchEnvironment()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(dataDir, "scratch-")
	if err != nil {
		return nil, err
	}
	e.scratch = dir
	db, err := jed.Create(filepath.Join(dir, "scratch.jed"), jed.CreateOptions{Open: jed.OpenOptions{Environment: env, Synchronous: synchronous}})
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	e.db = db
	e.sess, err = db.Session(limits)
	if err != nil {
		db.Close()
		return nil, err
	}
	return e, nil
}

type engine struct {
	db      *jed.Database
	sess    *jed.Session // the persistent connection the bench drives (BEGIN/COMMIT span calls)
	dataDir string
	dataset string
	scratch string // temp dir holding the scratch file ("" otherwise)
}

func open(dataDir, dataset string) (bench.Engine, error) {
	if dataset == "scratch" {
		return openScratch(dataDir, jed.SynchronousOn)
	}
	return openWith(dataDir, dataset, 0)
}

// openWith opens a dataset file with a page-cache budget of cacheBytes (0 = the default).
func openWith(dataDir, dataset string, cacheBytes int) (bench.Engine, error) {
	e := &engine{dataDir: dataDir, dataset: dataset}
	env, err := benchEnvironment()
	if err != nil {
		return nil, err
	}
	db, err := jed.Open(filepath.Join(dataDir, dataset+".jed"), jed.OpenOptions{Environment: env, CacheBytes: cacheBytes})
	if err != nil {
		return nil, err
	}
	e.db = db
	e.sess, err = db.Session(limits)
	if err != nil {
		db.Close()
		return nil, err
	}
	return e, nil
}

// benchMix is the bench host functions' arithmetic (benchmarks.md §8.2) — cheap on purpose, so the
// timings expose per-call overhead.
func benchMix(v jed.Value) jed.Value {
	var n int64
	_ = v.Scan(&n) // a strict kernel's argument is never NULL, and the signature makes it an integer
	return jed.IntValue(n * 2654435761 % 1000003)
}

// benchValueType is the bench host type (benchmarks.md §8.2): its body is a signed 64-bit integer,
// 8 bytes big-endian, and its text form that integer in decimal. The bench_value_* kernels build their
// results from it (HostType.Value), so binding a host-typed result is on the measured path.
var benchValueType = jed.NewHostType("bench_value", "jed.bench/bench_value",
	func(text string) ([]byte, error) {
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, err
		}
		return binary.BigEndian.AppendUint64(nil, uint64(n)), nil
	},
	func(body []byte) string {
		return strconv.FormatInt(int64(binary.BigEndian.Uint64(body)), 10)
	})

// benchValue is benchMix's result as a bench_value.
func benchValue(v jed.Value) jed.Value {
	var n int64
	_ = v.Scan(&n)
	var body [8]byte
	binary.BigEndian.PutUint64(body[:], uint64(n*2654435761%1000003))
	return benchValueType.Value(body[:])
}

// benchEnvironment registers the same arithmetic as row, session, batch and lane kernels,
// plus variants returning the bench host type.
func benchEnvironment() (*jed.Environment, error) {
	b := jed.NewEnvironmentBuilder()
	if os.Getenv("JED_BENCH_KEY_EXTENSIONS") == "1" {
		if err := inet.Register(b); err != nil {
			return nil, err
		}
		if err := layouts.Register(b); err != nil {
			return nil, err
		}
	}
	if err := b.RegisterType(benchValueType); err != nil {
		return nil, err
	}
	err := b.RegisterFunction(jed.NewHostFunction("bench_mix_row", []string{"i32"}, "i64",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			return benchMix(args[0]), nil
		}).WithVolatility(jed.VolatilityImmutable))
	if err != nil {
		return nil, err
	}
	multiplier := jed.NewSessionKeyWithInitializer(func() int64 { return 2654435761 })
	err = b.RegisterFunction(jed.NewHostFunction("bench_mix_session", []string{"i32"}, "i64",
		func(ctx *jed.HostContext, args []jed.Value) (jed.Value, error) {
			m, _, err := multiplier.Get(ctx)
			if err != nil {
				return jed.Value{}, err
			}
			var n int64
			_ = args[0].Scan(&n)
			return jed.IntValue(n * m % 1000003), nil
		}).WithVolatility(jed.VolatilityStable))
	if err != nil {
		return nil, err
	}
	err = b.RegisterFunction(jed.NewHostBatchFunction("bench_mix_batch", []string{"i32"}, "i64",
		func(_ *jed.HostContext, args [][]jed.Value, out []jed.Value) ([]jed.Value, error) {
			for _, v := range args[0] {
				out = append(out, benchMix(v))
			}
			return out, nil
		}).WithVolatility(jed.VolatilityImmutable))
	if err != nil {
		return nil, err
	}
	err = b.RegisterFunction(jed.NewHostLaneFunction("bench_mix_lane", []string{"i32"}, "i64",
		func(_ *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
			for i, x := range args[0].Int32 {
				out.Int64[i] = int64(x) * 2654435761 % 1000003
			}
			return nil
		}).WithVolatility(jed.VolatilityImmutable))
	if err != nil {
		return nil, err
	}
	err = b.RegisterFunction(jed.NewHostFunction("bench_value_row", []string{"i32"}, "bench_value",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			return benchValue(args[0]), nil
		}).WithVolatility(jed.VolatilityImmutable))
	if err != nil {
		return nil, err
	}
	err = b.RegisterFunction(jed.NewHostBatchFunction("bench_value_batch", []string{"i32"}, "bench_value",
		func(_ *jed.HostContext, args [][]jed.Value, out []jed.Value) ([]jed.Value, error) {
			for _, v := range args[0] {
				out = append(out, benchValue(v))
			}
			return out, nil
		}).WithVolatility(jed.VolatilityImmutable))
	if err != nil {
		return nil, err
	}
	return b.Build(), nil
}

// HostFunctions reports that every handle carries the bench host functions (benchmarks.md §8.2).
func (e *engine) HostFunctions() bool { return true }

// ArrayParams reports that an int_array parameter binds as a bigint array (benchmarks.md §3).
func (e *engine) ArrayParams() bool { return true }

// jedArgs converts an int_array parameter ([]int64) to a one-dimensional jed array value; every other
// argument binds as itself.
func jedArgs(args []any) []any {
	for i, a := range args {
		if arr, ok := a.([]int64); ok {
			elems := make([]jed.Value, len(arr))
			for j, n := range arr {
				elems[j] = jed.IntValue(n)
			}
			args[i] = jed.ArrayValue(elems)
		}
	}
	return args
}

// drainExec runs a statement through the ergonomic Query seam to completion, discarding any rows — the
// bench equivalent of Exec (a write materializes at the call; Close releases the cursor).
func drainExec(rows *jed.Rows, err error) error {
	if err != nil {
		return err
	}
	for rows.Next() {
	}
	rows.Close()
	return rows.Err()
}

func (e *engine) Exec(sql string) error {
	return drainExec(e.sess.Query(context.Background(), sql))
}

func validRoot(stats jed.ExecutionStats) bool {
	return len(stats.Plan) != 0 && stats.Plan[0].ActualCost == stats.ActualCost &&
		stats.Plan[0].ActualRows == stats.ActualRows
}

// CostProbe samples the same prepared cursor as the regular driver. Materialized
// DML has no native plan, so its diagnostic step returns SQL plan rows.
func (s *jedStmt) CostProbe(sql string, args []any, observations *[]bench.Observation) ([]bench.CostNode, error) {
	rows, err := s.sess.QueryPrepared(context.Background(), s.stmt, jedArgs(args)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []bench.CostNode
	dml := strings.HasPrefix(sql, "EXPLAIN (ANALYZE, VERBOSE) ")
	for rows.Next() {
		if dml {
			var depth, n, est, actual int64
			var counts [6]int64
			var node, detail string
			if err := rows.Scan(&depth, &node, &detail, &n, &est, &actual,
				&counts[0], &counts[1], &counts[2], &counts[3], &counts[4], &counts[5]); err != nil {
				return nil, err
			}
			if depth > 0 {
				nodes = append(nodes, bench.CostNode{depth - 1, n, est, actual, node, detail, counts})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if dml {
		return nodes, nil
	}
	stats := rows.Stats()
	if strings.HasPrefix(sql, "ALTER ") {
		return []bench.CostNode{{0, -1, -1, stats.ActualCost, "Alter", "", [6]int64{-1, -1, -1, -1, -1, -1}}}, nil
	}
	if !stats.Complete || limits.CapturePlan && !validRoot(stats) {
		return nil, fmt.Errorf("missing or inconsistent native profile for %q", sql)
	}
	if limits.CapturePaths || instrumentation == "stats" {
		paths := make([][5]any, 0, len(stats.Paths))
		for _, p := range stats.Paths {
			paths = append(paths, [5]any{p.Path, p.Calls, p.Rows, p.MaterializedRows, p.DecodedBytes})
		}
		*observations = append(*observations, bench.Observation{stats.ActualRows, stats.ActualCost, paths})
	}
	for _, p := range stats.Plan {
		nodes = append(nodes, bench.CostNode{
			p.Depth, p.EstimatedRows, p.EstimatedCost, p.ActualCost, p.Node, p.Detail,
			[6]int64{p.ActualRows, p.InputRows, p.RowsRemoved, p.Loops, p.HashBuildRows, p.HashProbeRows},
		})
	}
	return nodes, nil
}

func (e *engine) QueryInt(sql string) (int64, error) {
	rows, err := e.sess.Query(context.Background(), sql)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("no row from %q", sql)
	}
	var n int64
	err = rows.Row()[0].Scan(&n)
	return n, err
}

func (e *engine) StoredFingerprint() (string, error) {
	return bench.ReadSidecar(e.dataDir, e.dataset, "jed"), nil
}

func (e *engine) Close() error {
	if e.sess != nil {
		e.sess.Close()
	}
	var err error
	if e.db != nil {
		err = e.db.Close()
	}
	if e.scratch != "" {
		os.RemoveAll(e.scratch)
	}
	return err
}

func (e *engine) Prepare(sql string) (bench.Stmt, error) {
	stmt, err := e.sess.Prepare(sql)
	if err != nil {
		return nil, err
	}
	// A PreparedStatement is a standalone value; the session passed at each execute supplies the
	// run's envelope (impl/go QueryPrepared), so the bench statement pairs it with the bench session.
	return &jedStmt{sess: e.sess, stmt: stmt}, nil
}

type jedStmt struct {
	sess *jed.Session
	stmt *jed.PreparedStatement
}

func (s *jedStmt) Exec(args []any) error {
	return drainExec(s.sess.QueryPrepared(context.Background(), s.stmt, jedArgs(args)...))
}

func (s *jedStmt) Query(args []any, sum *bench.Checksum) (int, error) {
	// The ergonomic QueryPrepared(ctx, stmt, args...) is the sole prepared query surface
	// (impl/go/ergonomic.go): it converts the native args to []Value and, with a background context,
	// arms no cancellation — the same work the old raw QueryValues path did, since args is already []any.
	rows, err := s.sess.QueryPrepared(context.Background(), s.stmt, jedArgs(args)...)
	if err != nil {
		return 0, err
	}
	n := 0
	for rows.Next() {
		n++
		if sum == nil {
			continue
		}
		for i, v := range rows.Row() {
			switch v.Kind() {
			case jed.ValNull:
				sum.Null()
			case jed.ValInt:
				x, _ := rows.Int(i)
				sum.Int(x)
			case jed.ValText:
				sum.Text(v.String())
			case jed.ValHost:
				// A host value (the bench_value results) hashes as its type's output text.
				sum.Text(v.String())
			default:
				return n, fmt.Errorf("unexpected result kind %d", v.Kind())
			}
		}
		sum.EndRow()
	}
	if instrumentation != "" && rows.Err() == nil {
		stats := rows.Stats()
		if !stats.Complete || stats.ActualRows != int64(n) || stats.ActualCost != rows.Cost() || limits.CapturePlan && !validRoot(stats) {
			return n, fmt.Errorf("invalid execution stats: %+v", stats)
		}
	}
	return n, rows.Err()
}

func (s *jedStmt) Close() error { return nil }

// NewReaderPool mints n reader Sessions from the Database already opened for this run — the
// slice-7 concurrent-session path (spec/design/benchmarks.md §8.1). Each Session shares the one
// Database's committed snapshot + buffer pool and reads without blocking (§3), so the
// concurrent_read bench measures how the lock-free read path scales with readers.
func (e *engine) NewReaderPool(n int) (bench.ReaderPool, error) {
	readers := make([]*jed.Session, n)
	for i := range readers {
		s, err := e.db.Session(limits)
		if err != nil {
			return nil, err
		}
		// A read-only transaction pins one committed snapshot for the reader's life.
		if _, err := s.Begin(context.Background(), jed.TxOptions{AccessMode: jed.ReadOnly}); err != nil {
			return nil, err
		}
		readers[i] = s
	}
	return &jedPool{readers: readers}, nil
}

// NewWriterPool mints n writer Sessions from the Database already opened for this run
// (spec/design/benchmarks.md §8.1.1). local gives each commit_durability = local, so on a
// synchronous = off database the commits that queue behind a barrier share the next one
// (spec/design/validated-cow.md §4.2).
func (e *engine) NewWriterPool(n int, local bool) (bench.WriterPool, error) {
	options := limits
	if local {
		options.CommitDurability = jed.CommitLocal
	}
	writers := make([]*jed.Session, n)
	for i := range writers {
		s, err := e.db.Session(options)
		if err != nil {
			return nil, err
		}
		writers[i] = s
	}
	return &jedWriters{writers: writers}, nil
}

type jedWriters struct {
	writers []*jed.Session
}

func (p *jedWriters) Writer(i int) bench.Writer { return jedWriter{s: p.writers[i]} }

func (p *jedWriters) Close() error {
	for _, s := range p.writers {
		s.Close()
	}
	return nil
}

// jedWriter runs one autocommit statement through a writer Session.
type jedWriter struct{ s *jed.Session }

func (w jedWriter) Exec(sql string, args []any) error {
	_, err := w.s.Exec(context.Background(), sql, args...)
	return err
}

type jedPool struct {
	readers []*jed.Session
}

func (p *jedPool) Reader(i int) bench.Reader { return jedReader{s: p.readers[i]} }

func (p *jedPool) Close() error {
	for _, s := range p.readers {
		s.Close()
	}
	return nil
}

// jedReader runs one query through a reader Session, re-parsing the SQL each call — deliberate
// (benchmarks.md §8.1): a constant per-query parse cost is included, uniform across the jed cores.
type jedReader struct{ s *jed.Session }

func (r jedReader) Query(sql string, args []any, sum *bench.Checksum) (int, error) {
	rows, err := r.s.Query(context.Background(), sql, args...)
	if err != nil {
		return 0, err
	}
	n := 0
	for rows.Next() {
		n++
		if sum == nil {
			continue
		}
		for i, v := range rows.Row() {
			switch v.Kind() {
			case jed.ValNull:
				sum.Null()
			case jed.ValInt:
				x, _ := rows.Int(i)
				sum.Int(x)
			case jed.ValText:
				sum.Text(v.String())
			default:
				return n, fmt.Errorf("unexpected result kind %d", v.Kind())
			}
		}
		sum.EndRow()
	}
	return n, rows.Err()
}

func (e *engine) ObserveInt(sqlText string) (int64, error) {
	s, err := e.db.Session(limits)
	if err != nil {
		return 0, err
	}
	defer s.Close()
	var n int64
	err = s.QueryRow(context.Background(), sqlText).Scan(&n)
	return n, err
}
