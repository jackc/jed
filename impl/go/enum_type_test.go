package jed

// Enum types (spec/design/enum.md): what the corpus cannot express — the sort-key assignment pin and
// the enum-sortkey-terminated key against spec/encoding/enum.toml, ALTER TYPE … ADD VALUE over a
// demand-paged file whose leaves were faulted under the old label table, across a reopen, inside a
// rolled-back transaction, against a prepared plan cached before the label existed, and the sort-key
// exhaustion bound (54000) after well over a thousand insertions at one position.

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// enumTomlCase is one inline-table case row of spec/encoding/enum.toml: the fields present, as raw
// unquoted strings.
type enumTomlCase map[string]string

// enumTomlGroup is one [[section]] of spec/encoding/enum.toml: its scalar keys and its case rows.
type enumTomlGroup struct {
	section string
	keys    map[string]string
	cases   []enumTomlCase
}

// readEnumToml scans spec/encoding/enum.toml: each [[section]] header opens a group, a `key = value`
// line is a group key (a string array kept raw), and each `{ … }` line is a case row. Test-only.
func readEnumToml(t *testing.T) []enumTomlGroup {
	t.Helper()
	data, err := os.ReadFile(specPath(t, "encoding/enum.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var out []enumTomlGroup
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(stripComment(raw))
		switch {
		case line == "":
		case strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]]"):
			out = append(out, enumTomlGroup{section: strings.Trim(line, "[]"), keys: map[string]string{}})
		case len(out) == 0:
		case strings.HasPrefix(line, "{"):
			inner := strings.TrimSuffix(strings.TrimSpace(strings.TrimSuffix(line, ",")), "}")
			inner = strings.TrimPrefix(inner, "{")
			c := enumTomlCase{}
			for _, part := range strings.Split(inner, ",") {
				k, v, ok := strings.Cut(part, "=")
				if ok {
					c[strings.TrimSpace(k)] = unquote(strings.TrimSpace(v))
				}
			}
			g := &out[len(out)-1]
			g.cases = append(g.cases, c)
		default:
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) != "cases" {
				out[len(out)-1].keys[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	return out
}

// enumTomlStrings parses a one-line TOML string array (`["80", "81"]`).
func enumTomlStrings(raw string) []string {
	raw = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(raw), "["), "]")
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, unquote(p))
		}
	}
	return out
}

func mustUnhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

// The key_between sort-key assignment pin (enum.md §3): every core assigns exactly these bytes.
func TestEnumKeyBetweenMatchesVectors(t *testing.T) {
	t.Parallel()
	checked := 0
	for _, g := range readEnumToml(t) {
		switch g.section {
		case "key_between":
			for _, c := range g.cases {
				var lo, hi []byte
				if s, ok := c["lo"]; ok {
					lo = mustUnhex(t, s)
				}
				if s, ok := c["hi"]; ok {
					hi = mustUnhex(t, s)
				}
				got := enumKeyBetween(lo, hi)
				if hex.EncodeToString(got) != c["key"] {
					t.Errorf("key_between(%x, %x) = %x, want %s", lo, hi, got, c["key"])
				}
				if !enumValidSortKey(got) {
					t.Errorf("key_between(%x, %x) = %x is not a valid sort key", lo, hi, got)
				}
				checked++
			}
		case "create":
			n, err := strconv.Atoi(g.keys["labels"])
			if err != nil {
				t.Fatal(err)
			}
			labels := make([]string, n)
			for i := range labels {
				labels[i] = fmt.Sprintf("l%d", i)
			}
			et := createEnumType("e", labels)
			keys := make([]string, n)
			for i, l := range et.Labels() {
				keys[i] = hex.EncodeToString(l.SortKey)
			}
			if raw, ok := g.keys["keys"]; ok && !reflect.DeepEqual(keys, enumTomlStrings(raw)) {
				t.Errorf("create %d: keys %v, want %v", n, keys, enumTomlStrings(raw))
			}
			if raw, ok := g.keys["first"]; ok {
				want := enumTomlStrings(raw)
				if !reflect.DeepEqual(keys[:len(want)], want) {
					t.Errorf("create %d: first keys %v, want %v", n, keys[:len(want)], want)
				}
			}
			if raw, ok := g.keys["last"]; ok {
				want := enumTomlStrings(raw)
				if !reflect.DeepEqual(keys[len(keys)-len(want):], want) {
					t.Errorf("create %d: last keys %v, want %v", n, keys[len(keys)-len(want):], want)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no key_between vectors checked")
	}
}

// The enum-sortkey-terminated key (encoding.md §2.17): the bare body, the nullable slot, and the
// descending slot, each strictly ascending within its group.
func TestEnumKeyVectorsMatch(t *testing.T) {
	t.Parallel()
	body := func(c enumTomlCase) []byte {
		v := enumValue(&enumLabel{SortKey: mustUnhex(t, c["sort_key"])})
		got, err := encodeKeyValue(scalarText, v, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	nullable := func(c enumTomlCase) []byte {
		if c["null"] == "true" {
			return []byte{0x01}
		}
		return append([]byte{0x00}, body(c)...)
	}
	checked := 0
	for _, g := range readEnumToml(t) {
		var enc func(enumTomlCase) []byte
		switch g.section {
		case "bare":
			enc = body
		case "nullable":
			enc = nullable
		case "descending":
			enc = func(c enumTomlCase) []byte { return invertBytes(nullable(c)) }
		default:
			continue
		}
		var prev []byte
		for _, c := range g.cases {
			got := enc(c)
			if hex.EncodeToString(got) != c["bytes"] {
				t.Errorf("%s %v: got %x", g.section, c, got)
			}
			if prev != nil && bytes.Compare(prev, got) >= 0 {
				t.Errorf("%s: not strictly ascending at %v", g.section, c)
			}
			prev = got
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no key vectors checked")
	}
}

// CREATE TYPE assigns 80, 81, …, FF, then FF 80, FF 81 (enum.md §3).
func TestEnumCreateKeysAppend(t *testing.T) {
	t.Parallel()
	labels := make([]string, 130)
	for i := range labels {
		labels[i] = fmt.Sprintf("l%d", i)
	}
	et := createEnumType("e", labels)
	want := map[int][]byte{0: {0x80}, 127: {0xFF}, 128: {0xFF, 0x80}, 129: {0xFF, 0x81}}
	for i, k := range want {
		if !bytes.Equal(et.Labels()[i].SortKey, k) {
			t.Errorf("label %d key %x, want %x", i, et.Labels()[i].SortKey, k)
		}
	}
}

// Repeated insertion at one position exhausts the 255-byte key only after well over a thousand
// labels, and every key stays valid and strictly ascending.
func TestEnumRepeatedInsertionExhaustsAt255Bytes(t *testing.T) {
	t.Parallel()
	et := createEnumType("e", []string{"a", "b"})
	n := 0
	for {
		next, err := et.withLabel(fmt.Sprintf("x%d", n), 1)
		if err != nil {
			if code := errCodeOf(err); code != "54000" {
				t.Fatalf("got %s, want 54000", code)
			}
			break
		}
		et = next
		n++
	}
	if n <= 1000 {
		t.Fatalf("only %d insertions", n)
	}
	ls := et.Labels()
	for i := 1; i < len(ls); i++ {
		if bytes.Compare(ls[i-1].SortKey, ls[i].SortKey) >= 0 || !enumValidSortKey(ls[i].SortKey) {
			t.Fatalf("keys %x, %x out of order or malformed", ls[i-1].SortKey, ls[i].SortKey)
		}
	}
}

// enumRenderedRows runs a query and renders each value as text.
func enumRenderedRows(t *testing.T, db dbHandle, sql string, params ...Value) [][]string {
	t.Helper()
	rows := queryRows(t, db, sql, params...)
	out := make([][]string, len(rows))
	for i, r := range rows {
		out[i] = make([]string, len(r))
		for j, v := range r {
			out[i][j] = v.String()
		}
	}
	return out
}

func wantEnumRows(t *testing.T, db dbHandle, sql string, want [][]string) {
	t.Helper()
	got := enumRenderedRows(t, db, sql)
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s:\n got  %v\n want %v", sql, got, want)
	}
}

// A multi-leaf table of enum keys and values, faulted from disk under the original label table, takes
// a label added between two existing ones — in a key, a value, an array element, and a composite field
// — and reads back in declaration order, before and after a reopen.
func TestEnumAddValueOverDemandPagedFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "paged.jed")
	db, err := Create(path, CreateOptions{PageSize: 256, Open: OpenOptions{SkipFsync: true}})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')")
	mustExec(t, db, "CREATE TYPE note AS (m mood, n i32)")
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, m mood, ms mood[], nt note)")
	mustExec(t, db, "CREATE TABLE k (m mood PRIMARY KEY, id i32)")
	for i := 0; i < 60; i++ {
		m := []string{"sad", "ok", "happy"}[i%3]
		mustExec(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d, '%s', '{%s,sad}', ROW('%s', %d))", i, m, m, m, i))
	}
	mustExec(t, db, "INSERT INTO k VALUES ('sad', 1), ('ok', 2), ('happy', 3)")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	// Fault every leaf under the original label table.
	wantEnumRows(t, db, "SELECT count(*) FROM t WHERE m = 'ok'", [][]string{{"20"}})
	mustExec(t, db, "ALTER TYPE mood ADD VALUE 'meh' BEFORE 'ok'")
	mustExec(t, db, "INSERT INTO t VALUES (100, 'meh', '{meh,ok}', ROW('meh', 100))")
	mustExec(t, db, "INSERT INTO k VALUES ('meh', 4)")
	mustExec(t, db, "UPDATE t SET m = 'meh' WHERE id = 1")
	wantEnumRows(t, db, "SELECT m, id FROM k ORDER BY m",
		[][]string{{"sad", "1"}, {"meh", "4"}, {"ok", "2"}, {"happy", "3"}})
	wantEnumRows(t, db,
		"SELECT id, m, ms, nt FROM t WHERE m BETWEEN 'sad' AND 'meh' AND id IN (0, 1, 100) ORDER BY m, id",
		[][]string{{"0", "sad", "{sad,sad}", "(sad,0)"}, {"1", "meh", "{ok,sad}", "(ok,1)"}, {"100", "meh", "{meh,ok}", "(meh,100)"}})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wantEnumRows(t, db, "SELECT enum_range(NULL::mood)", [][]string{{"{sad,meh,ok,happy}"}})
	wantEnumRows(t, db, "SELECT count(*) FROM t WHERE m < 'ok'", [][]string{{"22"}})
	wantEnumRows(t, db, "SELECT ms FROM t WHERE id = 100", [][]string{{"{meh,ok}"}})
}

// ADD VALUE is transactional DDL: rolled back, the label is gone again; inside the transaction it is
// usable at once (enum.md §1.1, the ledgered divergence from PostgreSQL's 55P04).
func TestEnumAddValueRollsBack(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TYPE mood AS ENUM ('sad', 'happy')")
	mustExec(t, db, "CREATE TABLE t (m mood PRIMARY KEY)")
	mustExec(t, db, "BEGIN")
	mustExec(t, db, "ALTER TYPE mood ADD VALUE 'ok' AFTER 'sad'")
	mustExec(t, db, "INSERT INTO t VALUES ('ok'), ('happy')")
	wantEnumRows(t, db, "SELECT m FROM t ORDER BY m", [][]string{{"ok"}, {"happy"}})
	mustExec(t, db, "ROLLBACK")
	if code := errCode(t, db, "SELECT 'ok'::mood"); code != "22P02" {
		t.Fatalf("got %s, want 22P02", code)
	}
	wantEnumRows(t, db, "SELECT m FROM t", nil)
	wantEnumRows(t, db, "SELECT enum_range(NULL::mood)", [][]string{{"{sad,happy}"}})
}

// A prepared statement planned before ADD VALUE re-plans against the new label table: the catalog
// generation moved, and a bound text parameter reads by enum_in.
func TestEnumPreparedPlanSeesAnAddedLabel(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TYPE mood AS ENUM ('sad', 'happy')")
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, m mood)")
	ins, err := db.Prepare("INSERT INTO t VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	sel, err := db.Prepare("SELECT id FROM t WHERE m = $1 ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(db, ins, []Value{IntValue(1), TextValue("sad")}); err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(db, ins, []Value{IntValue(2), TextValue("ok")}); errCodeOf(err) != "22P02" {
		t.Fatalf("got %v, want 22P02", err)
	}
	mustExec(t, db, "ALTER TYPE mood ADD VALUE 'ok' BEFORE 'happy'")
	if _, err := prepOutcome(db, ins, []Value{IntValue(2), TextValue("ok")}); err != nil {
		t.Fatal(err)
	}
	out, err := prepOutcome(db, sel, []Value{TextValue("ok")})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Rows) != 1 || out.Rows[0][0].Kind() != ValInt || out.Rows[0][0].num != 2 {
		t.Fatalf("got %v", out.Rows)
	}
	// An enum result reads as its label through the ergonomic host surface (api.md §11.2).
	rows := queryRows(t, db, "SELECT m FROM t WHERE id = 2")
	var label string
	if err := rows[0][0].Scan(&label); err != nil {
		t.Fatal(err)
	}
	if label != "ok" || rows[0][0].Kind() != ValEnum {
		t.Fatalf("got %q (kind %v)", label, rows[0][0].Kind())
	}
}

// Repeated insertion at one position lengthens the new keys by about one byte per seven labels; past
// 255 bytes ADD VALUE is 54000 and changes nothing (enum.md §3).
func TestEnumSortKeyExhaustionIs54000(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TYPE e AS ENUM ('a', 'b')")
	added := 0
	for {
		_, err := queryOutcome(db, fmt.Sprintf("ALTER TYPE e ADD VALUE 'x%d' AFTER 'a'", added), nil)
		if err != nil {
			if code := errCodeOf(err); code != "54000" {
				t.Fatalf("got %s, want 54000", code)
			}
			break
		}
		added++
		if added >= 5000 {
			t.Fatal("the sort key never ran out")
		}
	}
	if added <= 1000 {
		t.Fatalf("only %d insertions fit", added)
	}
	// The rejected label was not added; the type still orders correctly.
	if code := errCode(t, db, fmt.Sprintf("SELECT 'x%d'::e", added)); code != "22P02" {
		t.Fatalf("got %s, want 22P02", code)
	}
	wantEnumRows(t, db, "SELECT enum_first(NULL::e), enum_last(NULL::e)", [][]string{{"a", "b"}})
	wantEnumRows(t, db, "SELECT 'x0'::e > 'x1'::e AND 'x1'::e > 'a'::e", [][]string{{"true"}})
}

// A view that outputs an enum depends on the type (enum.md §4, views.md §6): DROP TYPE is 2BP01, and
// CASCADE drops the view. A column retyped from text to an enum reads every value by enum_in and keeps
// its default as the label's expression default; retyped back, the labels render.
func TestEnumViewDependencyAndRetype(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')")
	mustExec(t, db, "CREATE VIEW v AS SELECT 'ok'::mood AS m")
	if code := errCode(t, db, "DROP TYPE mood"); code != "2BP01" {
		t.Fatalf("got %s, want 2BP01", code)
	}
	mustExec(t, db, "DROP TYPE mood CASCADE")
	if code := errCode(t, db, "SELECT * FROM v"); code != "42P01" {
		t.Fatalf("got %s, want 42P01", code)
	}

	mustExec(t, db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')")
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, m text DEFAULT 'ok')")
	mustExec(t, db, "INSERT INTO t VALUES (1, 'happy'), (2, 'sad')")
	mustExec(t, db, "ALTER TABLE t ALTER COLUMN m TYPE mood")
	mustExec(t, db, "INSERT INTO t (id) VALUES (3)")
	wantEnumRows(t, db, "SELECT id, m FROM t ORDER BY m", [][]string{{"2", "sad"}, {"3", "ok"}, {"1", "happy"}})
	wantEnumRows(t, db, "SELECT type, column_default FROM jed_columns WHERE table_name = 't' AND name = 'm'",
		[][]string{{"mood", "'ok'"}})
	if code := errCode(t, db, "INSERT INTO t VALUES (4, 'meh')"); code != "22P02" {
		t.Fatalf("got %s, want 22P02", code)
	}
	if code := errCode(t, db, "ALTER TABLE t ALTER COLUMN id TYPE mood"); code != "42846" {
		t.Fatalf("got %s, want 42846", code)
	}
	mustExec(t, db, "ALTER TABLE t ALTER COLUMN m TYPE text")
	wantEnumRows(t, db, "SELECT m FROM t ORDER BY m", [][]string{{"happy"}, {"ok"}, {"sad"}})
}
