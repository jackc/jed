package jed

import (
	"context"
	"math"
	"path/filepath"
	"testing"
)

// Include rejected work in the timing. A second scan on a cost failure
// shows up in both time and allocations, even if successful queries are fast.
func BenchmarkCostCheckpoints(b *testing.B) {
	db, err := Create(filepath.Join(b.TempDir(), "cost.jed"), CreateOptions{Open: OpenOptions{SkipFsync: true}})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	for _, sql := range []string{
		"CREATE TABLE zones (id integer PRIMARY KEY, region integer)",
		"CREATE TABLE trips (id integer PRIMARY KEY, zone integer)",
		"INSERT INTO zones SELECT g,g%8 FROM generate_series(1,256) g",
		"INSERT INTO trips SELECT g,g%256+1 FROM generate_series(1,100000) g",
		"ANALYZE zones",
		"ANALYZE trips",
	} {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			b.Fatal(err)
		}
	}
	for _, q := range []struct{ name, sql string }{
		{"count", "SELECT count(*) FROM trips WHERE zone > 10"},
		{"grouped_join", "SELECT z.region,count(*) FROM trips t JOIN zones z ON z.id=t.zone GROUP BY z.region"},
	} {
		for _, mode := range []struct {
			name  string
			limit int64
			stop  bool
		}{
			{"complete", 100000000, false},
			{"stop", 50000, true},
		} {
			b.Run(q.name+"/"+mode.name, func(b *testing.B) {
				s := mustSession(db, SessionOptions{MaxCost: mode.limit, LifetimeMaxCost: math.MaxInt64})
				defer s.Close()
				for b.Loop() {
					_, err := queryOutcome(s, q.sql, nil)
					if mode.stop {
						if e, ok := err.(*EngineError); !ok || e.State != CostLimitExceeded {
							b.Fatalf("expected cost exhaustion, got %v", err)
						}
					} else if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
