package jed

import (
	"fmt"
	"path/filepath"
	"testing"
)

// A virtual column of a NULL-extended row keeps its declared type in the typed file path, which the
// corpus runners do not reach (generated-columns.md §5.3; query/virtual_column_outer_join.test).
func TestVirtualColumnOuterJoinTypedPath(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "virtual.jed"), CreateOptions{Open: OpenOptions{SkipFsync: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, sql := range []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, g i32, k i32)",
		"CREATE TABLE u (id i32 PRIMARY KEY, j i32, a i32, v i32 GENERATED ALWAYS AS (coalesce(a, 100000)) VIRTUAL, w i64 GENERATED ALWAYS AS (coalesce(a::i64, 5000000000)) VIRTUAL)",
		"INSERT INTO t SELECT i, i % 5, i % 40 FROM generate_series(1, 3000) AS g(i)",
		"INSERT INTO u (id, j, a) SELECT i, i, CASE WHEN i % 3 = 0 THEN NULL ELSE i * 7000 END FROM generate_series(1, 30) AS g(i)",
		"ANALYZE t",
		"ANALYZE u",
	} {
		mustExec(t, db, sql)
	}
	for _, c := range []struct{ sql, want string }{
		{"SELECT sum(u.v), min(u.w) FROM t LEFT JOIN u ON t.k = u.j", "[[232500000 7000]]"},
		{"SELECT u.v, count(*) FROM t LEFT JOIN u ON t.k = u.j WHERE u.v > 200000 GROUP BY u.v ORDER BY u.v LIMIT 1", "[[203000 75]]"},
		{"SELECT t.g, min(u.v), max(u.v) FROM t LEFT JOIN u ON t.k = u.j GROUP BY t.g ORDER BY t.g LIMIT 1", "[[0 35000 175000]]"},
	} {
		var got [][]string
		for _, row := range queryRows(t, db, c.sql) {
			var r []string
			for _, v := range row {
				r = append(r, v.String())
			}
			got = append(got, r)
		}
		if s := fmt.Sprint(got); s != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.sql, s, c.want)
		}
	}
}
