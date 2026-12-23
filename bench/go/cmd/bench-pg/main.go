// bench-pg benchmarks PostgreSQL via pgx (spec/design/benchmarks.md §6/§7). Connection
// settings come from the standard PG* env, which mise loads from .dev/ — PGHOST is this
// checkout's cluster socket. Benchmark data lives in the jed_bench_<dataset> databases
// created by bench-setup.
package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"jed-bench/internal/bench"
)

func main() {
	bench.Main(bench.Config{Engine: "postgres", Lang: "go", Variant: "pgx", Open: open})
}

type engine struct {
	conn    *pgx.Conn
	dataset string
	n       int // prepared-statement name counter
}

func open(_, dataset string) (bench.Engine, error) {
	conn, err := pgx.Connect(context.Background(), "dbname=jed_bench_"+dataset)
	if err != nil {
		return nil, err
	}
	if dataset == "scratch" {
		// bench-setup created the empty scratch database once; reset it per run.
		if _, err := conn.Exec(context.Background(), "DROP TABLE IF EXISTS scratch"); err != nil {
			conn.Close(context.Background())
			return nil, err
		}
	}
	return &engine{conn: conn, dataset: dataset}, nil
}

func (e *engine) Exec(sql string) error {
	_, err := e.conn.Exec(context.Background(), sql)
	return err
}

func (e *engine) QueryInt(sql string) (int64, error) {
	var n int64
	err := e.conn.QueryRow(context.Background(), sql).Scan(&n)
	return n, err
}

func (e *engine) StoredFingerprint() (string, error) {
	var fp string
	err := e.conn.QueryRow(context.Background(),
		"SELECT value FROM _bench_meta WHERE key = 'fingerprint'").Scan(&fp)
	if err != nil {
		return "", nil // absent table/row reads as no fingerprint → stale
	}
	return fp, nil
}

func (e *engine) Close() error { return e.conn.Close(context.Background()) }

// ArrayParams reports that pgx binds an int_array parameter ([]int64) as a bigint[] (benchmarks.md §3).
func (e *engine) ArrayParams() bool { return true }

func (e *engine) Prepare(sql string) (bench.Stmt, error) {
	e.n++
	name := fmt.Sprintf("bench_%d", e.n)
	if _, err := e.conn.Prepare(context.Background(), name, sql); err != nil {
		return nil, err
	}
	return &pgStmt{conn: e.conn, name: name}, nil
}

type pgStmt struct {
	conn *pgx.Conn
	name string
}

func (s *pgStmt) Exec(args []any) error {
	_, err := s.conn.Exec(context.Background(), s.name, args...)
	return err
}

func (s *pgStmt) Query(args []any, sum *bench.Checksum) (int, error) {
	rows, err := s.conn.Query(context.Background(), s.name, args...)
	if err != nil {
		return 0, err
	}
	return foldRows(rows, sum)
}

// foldRows consumes rows, folding each into sum (nil folds nothing), and returns the count.
func foldRows(rows pgx.Rows, sum *bench.Checksum) (int, error) {
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
		if sum == nil {
			continue
		}
		vals, err := rows.Values()
		if err != nil {
			return n, err
		}
		for _, v := range vals {
			switch x := v.(type) {
			case nil:
				sum.Null()
			case int16:
				sum.Int(int64(x))
			case int32:
				sum.Int(int64(x))
			case int64:
				sum.Int(x)
			case string:
				sum.Text(x)
			default:
				return n, fmt.Errorf("unexpected result type %T", v)
			}
		}
		sum.EndRow()
	}
	return n, rows.Err()
}

func (s *pgStmt) Close() error { return nil }

// NewReaderPool opens n connections to the dataset's database, the cross-engine side of the
// concurrent_read kind (spec/design/benchmarks.md §8.1): n server backends serve the readers in
// parallel. Each reader runs inside a REPEATABLE READ, READ ONLY transaction, so it reads one
// snapshot, as a jed reader Session's read-only transaction does. pgx's statement cache prepares
// each SQL text once per connection.
func (e *engine) NewReaderPool(n int) (bench.ReaderPool, error) {
	p := &pgPool{}
	for i := 0; i < n; i++ {
		conn, err := pgx.Connect(context.Background(), "dbname=jed_bench_"+e.dataset)
		if err != nil {
			p.Close()
			return nil, err
		}
		p.conns = append(p.conns, conn)
		if _, err := conn.Exec(context.Background(), "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
			p.Close()
			return nil, err
		}
	}
	return p, nil
}

type pgPool struct{ conns []*pgx.Conn }

func (p *pgPool) Reader(i int) bench.Reader { return pgReader{conn: p.conns[i]} }

func (p *pgPool) Close() error {
	for _, c := range p.conns {
		c.Exec(context.Background(), "COMMIT")
		c.Close(context.Background())
	}
	return nil
}

type pgReader struct{ conn *pgx.Conn }

func (r pgReader) Query(sql string, args []any, sum *bench.Checksum) (int, error) {
	rows, err := r.conn.Query(context.Background(), sql, args...)
	if err != nil {
		return 0, err
	}
	return foldRows(rows, sum)
}

func (e *engine) ObserveInt(sqlText string) (int64, error) {
	conn, err := pgx.Connect(context.Background(), "dbname=jed_bench_"+e.dataset)
	if err != nil {
		return 0, err
	}
	defer conn.Close(context.Background())
	var n int64
	err = conn.QueryRow(context.Background(), sqlText).Scan(&n)
	return n, err
}
