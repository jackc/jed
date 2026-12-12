package jed_test

// The host-type registration surface and the host-value seams the corpus cannot reach
// (spec/design/host-types.md §2–§7, CLAUDE.md §7): registration errors, parameter binding, the
// checked kernel result, the version-mismatch verdict and the GiST bound size limit.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/layouts"
)

// blob is a toy host type: its body is its text, its GiST leaf key the whole body.
func blobType(version uint32) *jed.HostType {
	return jed.NewHostType("blob", "test/blob", func(s string) ([]byte, error) {
		if strings.HasPrefix(s, "!") {
			return nil, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: "bad blob"}
		}
		return []byte(s), nil
	}, func(b []byte) string { return string(b) }).WithVersion(version)
}

func stateOf(err error) string {
	var ee *jed.EngineError
	if errors.As(err, &ee) {
		return ee.State.Code()
	}
	if err == nil {
		return ""
	}
	return "?" + err.Error()
}

func TestHostTypeRegistrationErrors(t *testing.T) {
	b := jed.NewEnvironmentBuilder()
	in := func(string) ([]byte, error) { return nil, nil }
	out := func([]byte) string { return "" }
	for _, c := range []struct {
		t    *jed.HostType
		want string
	}{
		{jed.NewHostType("Blob", "c", in, out), "42602"},
		{jed.NewHostType("9x", "c", in, out), "42602"},
		{jed.NewHostType("text", "c", in, out), "42710"},
		{jed.NewHostType("int4", "c", in, out), "42710"},
		{jed.NewHostType("record", "c", in, out), "42710"},
		{jed.NewHostType("ok", "", in, out), "22023"},
		{jed.NewHostType("ok", "c", nil, out), "22023"},
	} {
		if got := stateOf(b.RegisterType(c.t)); got != c.want {
			t.Errorf("RegisterType(%v): got %s, want %s", c.t, got, c.want)
		}
	}
	if err := b.RegisterType(blobType(0)); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(b.RegisterType(blobType(0))); got != "42710" {
		t.Errorf("duplicate type: got %s", got)
	}
	ident := func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) { return a[0], nil }
	both := func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) { return jed.BoolValue(true), nil }
	for _, f := range []*jed.HostFunction{
		jed.NewHostFunction("blob_text", []string{"blob"}, "text", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
			return jed.TextValue(string(a[0].HostBody())), nil
		}),
		jed.NewHostFunction("blob_id", []string{"blob"}, "blob", ident),
		jed.NewHostFunction("blob_has", []string{"blob", "blob"}, "bool", both),
		jed.NewHostFunction("blob_bad", []string{"blob"}, "blob", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) { return jed.TextValue("x"), nil }),
		jed.NewHostFunction("bytea_cat", []string{"bytea", "bytea"}, "bytea", ident),
		jed.NewHostFunction("bytea_has", []string{"bytea", "bytea"}, "bool", both),
		jed.NewHostFunction("i32_add", []string{"i32", "i32"}, "i32", ident),
		jed.NewHostFunction("text_cat", []string{"text", "text"}, "text", ident),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		src, dst, fn string
		want         string
	}{
		{"nope", "text", "blob_text", "42704"},
		// A cast between two built-in types is refused, before its function is looked up: the
		// registering component owns neither type (builtin-registration.md D1).
		{"i32", "text", "blob_text", "42501"},
		{"blob", "blob", "blob_id", "42P17"},
		{"blob", "text", "missing", "42883"},
		{"blob", "text", "blob_text", ""},
		{"blob", "text", "blob_text", "42710"},
	} {
		if got := stateOf(b.RegisterCast(jed.NewHostCast(c.src, c.dst, c.fn, jed.CastExplicit))); got != c.want {
			t.Errorf("RegisterCast(%s, %s, %s): got %s, want %s", c.src, c.dst, c.fn, got, c.want)
		}
	}
	for _, c := range []struct {
		sym, fn, l, r string
		want          string
	}{
		// A symbol must lex as exactly one operator token (grammar.md §4).
		{"", "blob_has", "blob", "blob", "42601"},
		{"a", "blob_has", "blob", "blob", "42601"},
		{" <->", "blob_has", "blob", "blob", "42601"},
		{"<->-", "blob_has", "blob", "blob", "42601"},
		{"=>", "blob_has", "blob", "blob", "42601"},
		{"--", "blob_has", "blob", "blob", "42601"},
		{"/*", "blob_has", "blob", "blob", "42601"},
		{strings.Repeat("@", 64), "blob_has", "blob", "blob", "42601"},
		// The closed comparison and pattern symbols and the host predicate exception (D8).
		{"=", "blob_has", "blob", "blob", "0A000"},
		{"!=", "blob_has", "blob", "blob", "0A000"},
		{"~", "blob_has", "blob", "blob", ""},
		{"~", "text_cat", "text", "text", "0A000"},
		{"~", "bytea_has", "bytea", "bytea", "0A000"},
		{"!~*", "blob_has", "blob", "blob", "0A000"},
		{"~~", "blob_has", "blob", "blob", ""},
		{"~~", "text_cat", "text", "text", "0A000"},
		{"~~", "bytea_has", "bytea", "bytea", "0A000"},
		// A generic operator: any other symbol (D11).
		{"&", "blob_has", "blob", "blob", ""},
		{"<->", "blob_has", "blob", "blob", ""},
		{"@-", "blob_has", "blob", "blob", ""},
		{strings.Repeat("@", 63), "blob_has", "blob", "blob", ""},
		// `^` is ranked on its own rung but has no built-in meaning.
		{"^", "blob_has", "blob", "blob", ""},
		{"<->", "blob_has", "blob", "blob", "42723"},
		{"@>", "blob_has", "blob", "nope", "42704"},
		{"@>", "missing", "blob", "blob", "42883"},
		{"@>", "blob_has", "blob", "blob", ""},
		{"@>", "blob_has", "blob", "blob", "42723"},
		// A pair a built-in operator already accepts (extensibility.md §4.2.2), a preloaded type's
		// included; a symbol the built-ins do not define over the pair is free.
		{"||", "bytea_cat", "bytea", "bytea", "42723"},
		{"||", "text_cat", "text", "text", "42723"},
		{"+", "i32_add", "i32", "i32", "42723"},
		{"@>", "bytea_has", "bytea", "bytea", ""},
	} {
		if got := stateOf(b.RegisterOperator(jed.NewHostOperator(c.sym, c.fn, c.l, c.r))); got != c.want {
			t.Errorf("RegisterOperator(%s, %s, %s, %s): got %s, want %s", c.sym, c.fn, c.l, c.r, got, c.want)
		}
	}
	union := func(a, b []byte) []byte { return a }
	cons := func([]byte, string, jed.Value) bool { return true }
	for _, c := range []struct {
		typ  string
		op   *jed.HostGistOpclass
		want string
	}{
		{"nope", &jed.HostGistOpclass{Name: "x", Union: union, Consistent: cons}, "42704"},
		{"blob", &jed.HostGistOpclass{Name: "", Union: union, Consistent: cons}, "42602"},
		{"blob", &jed.HostGistOpclass{Name: "x", Consistent: cons}, "22023"},
		{"blob", &jed.HostGistOpclass{Name: "x", Union: union, Consistent: cons, Operators: []jed.HostGistOperator{{Symbol: "&&", Right: "blob"}}}, "42883"},
		{"blob", &jed.HostGistOpclass{Name: "blob_ops", Union: union, Consistent: cons, Operators: []jed.HostGistOperator{{Symbol: "@>", Right: "blob"}}}, ""},
		{"blob", &jed.HostGistOpclass{Name: "y", Union: union, Consistent: cons}, "42710"},
	} {
		if got := stateOf(b.RegisterGistOpclass(c.typ, c.op)); got != c.want {
			t.Errorf("RegisterGistOpclass(%s, %+v): got %s, want %s", c.typ, c.op.Name, got, c.want)
		}
	}

	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	exec := func(sql string, args ...any) error {
		rows, err := db.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
		}
		rows.Close()
		return rows.Err()
	}
	if err := exec("CREATE TABLE t (id i32 PRIMARY KEY, v blob)"); err != nil {
		t.Fatal(err)
	}
	if err := exec("CREATE INDEX t_v ON t USING gist (v)"); err != nil {
		t.Fatal(err)
	}
	// Parameters: a host value of the type, or text through the input; another type is the store
	// mismatch 42804 (layout-classes.md §13.1).
	for _, c := range []struct {
		arg  any
		want string
	}{
		{jed.HostValue("blob", []byte("a")), ""},
		{"b", ""},
		{"!b", "22P02"},
		{jed.HostValue("other", []byte("c")), "42804"},
	} {
		if got := stateOf(exec("INSERT INTO t VALUES ((SELECT count(*) FROM t)::i32 + 1, $1)", c.arg)); got != c.want {
			t.Errorf("bind %v: got %s, want %s", c.arg, got, c.want)
		}
	}
	// A kernel result of another type is 22000 (the checked-result rule).
	if got := stateOf(exec("SELECT blob_bad(v) FROM t")); got != "22000" {
		t.Errorf("blob_bad: got %s", got)
	}
	// A table in an attached database may use a host type (layout-classes.md §13.8 item 8): each file
	// resolves its own type directory against the handle's one registry.
	if err := db.Attach(ctx, "aux", jed.AttachMemory(), jed.AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"CREATE TABLE aux.t (v blob)", "CREATE TABLE aux.u (v blob[])", "CREATE TABLE aux.w (id i32)", "ALTER TABLE aux.w ADD COLUMN v blob"} {
		if got := stateOf(exec(sql)); got != "" {
			t.Errorf("%s: got %s, want success", sql, got)
		}
	}
	// A leaf bound over 1024 bytes is 54000 at the write.
	if got := stateOf(exec("INSERT INTO t VALUES (99, $1)", strings.Repeat("x", 1025))); got != "54000" {
		t.Errorf("long bound: got %s", got)
	}
	if got := stateOf(exec("INSERT INTO t VALUES (99, $1)", strings.Repeat("x", 1024))); got != "" {
		t.Errorf("1024-byte bound: got %s", got)
	}
}

// TestHostTypeOnAttachedFile: a host-typed column on a file-backed attachment's table persists in that
// file's own type directory (layout-classes.md §13.8 item 8, attached-databases.md §8): it reads back
// through the attachment and standalone, and the type's availability is decided per file — the
// attachment of the file to a handle without the type, or with another version, opens, and its
// host-typed columns are XX002. A composite, enum or domain column there stays 0A000.
func TestHostTypeOnAttachedFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	env := func(v uint32) *jed.Environment {
		b := jed.NewEnvironmentBuilder()
		if v != 0 {
			if err := b.RegisterType(blobType(v)); err != nil {
				t.Fatal(err)
			}
		}
		return b.Build()
	}
	auxPath := filepath.Join(dir, "aux.jed")
	aux, err := jed.Create(auxPath, jed.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	aux.Close()
	attached := func(v uint32) *jed.Database {
		db, err := jed.CreateMemory(jed.MemoryOptions{Environment: env(v)})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Attach(ctx, "aux", jed.AttachFile(auxPath, jed.AttachFileOptions{}), jed.AttachOptions{}); err != nil {
			t.Fatal(err)
		}
		return db
	}

	db := attached(1)
	for _, sql := range []string{
		"CREATE TABLE aux.t (id i32 PRIMARY KEY, v blob, vs blob[], n varchar(4))",
		"INSERT INTO aux.t VALUES (1, 'one', '{a,b}', 'x'), (2, NULL, NULL, NULL)",
		"CREATE INDEX t_v ON aux.t (v)",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, sql := range []string{"CREATE TYPE pr AS (a i32)", "CREATE TYPE mood AS ENUM ('a')", "CREATE DOMAIN dm AS blob"} {
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, sql := range []string{"CREATE TABLE aux.c (p pr)", "CREATE TABLE aux.e (m mood)", "CREATE TABLE aux.d (d dm)"} {
		if _, err := db.Exec(ctx, sql); stateOf(err) != "0A000" {
			t.Errorf("%s: %v, want 0A000", sql, err)
		}
	}
	if got := queryJoined(t, db, "SELECT id, v, vs, n FROM aux.t ORDER BY id"); got != "1|one|{a,b}|x; 2|NULL|NULL|NULL" {
		t.Errorf("attached rows: %s", got)
	}
	if err := db.Detach("aux"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// Standalone, with the type registered: the rows and the column types read back.
	alone, err := jed.Open(auxPath, jed.OpenOptions{Environment: env(1)})
	if err != nil {
		t.Fatal(err)
	}
	if got := queryJoined(t, alone, "SELECT name, type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"); got != "id|i32; v|blob; vs|blob[]; n|varchar(4)" {
		t.Errorf("columns: %s", got)
	}
	if got := queryJoined(t, alone, "SELECT id FROM t WHERE v = 'one'"); got != "1" {
		t.Errorf("index read: %s", got)
	}
	alone.Close()

	// Attached to a handle without the type, or with another version: the attachment opens, its blob
	// columns are XX002, and the others read.
	for _, v := range []uint32{0, 2} {
		db := attached(v)
		for _, sql := range []string{"SELECT v FROM aux.t", "SELECT vs FROM aux.t"} {
			_, err := db.Query(ctx, sql)
			if stateOf(err) != "XX002" {
				t.Errorf("version %d: %s: %v, want XX002", v, sql, err)
			}
		}
		if got := queryJoined(t, db, "SELECT id, n FROM aux.t ORDER BY id"); got != "1|x; 2|NULL" {
			t.Errorf("version %d: other columns: %s", v, got)
		}
		if err := db.Detach("aux"); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
}

// TestHostTypeVersionMismatch: a file reopened with a different version of a host type is XX002 for
// the column, naming both identities (host-types.md §9).
func TestHostTypeVersionMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.jed")
	env := func(v uint32) *jed.Environment {
		b := jed.NewEnvironmentBuilder()
		if err := b.RegisterType(blobType(v)); err != nil {
			t.Fatal(err)
		}
		return b.Build()
	}
	db, err := jed.Create(path, jed.CreateOptions{Open: jed.OpenOptions{Environment: env(1)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"CREATE TABLE t (id i32 PRIMARY KEY, v blob)", "INSERT INTO t VALUES (1, 'a')"} {
		rows, err := db.Query(context.Background(), sql)
		if err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	db.Close()
	db, err = jed.Open(path, jed.OpenOptions{Environment: env(2)})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Query(context.Background(), "SELECT v FROM t")
	var ee *jed.EngineError
	if !errors.As(err, &ee) || ee.State.Code() != "XX002" || !strings.Contains(ee.Message, `component "test/blob" version 1, but component "test/blob" version 2 is registered`) {
		t.Fatalf("got %v", err)
	}
}

// TestHostTypeLayoutMismatch: a file reopened with the same identity but another layout class is
// XX002 for the column, naming both layouts (host-types.md §9); the file still opens.
func TestHostTypeLayoutMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.jed")
	in := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	out := func(v int64) string { return strconv.FormatInt(v, 10) }
	env := func(ty *jed.HostType) *jed.Environment {
		b := jed.NewEnvironmentBuilder()
		if err := b.RegisterType(ty); err != nil {
			t.Fatal(err)
		}
		return b.Build()
	}
	db, err := jed.Create(path, jed.CreateOptions{Open: jed.OpenOptions{Environment: env(jed.NewHostIntType("num", "test/num", jed.HostInt32, in, out))}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"CREATE TABLE t (id i32 PRIMARY KEY, v num)", "INSERT INTO t VALUES (1, '7')"} {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	db, err = jed.Open(path, jed.OpenOptions{Environment: env(jed.NewHostIntType("num", "test/num", jed.HostInt64, in, out))})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Query(context.Background(), "SELECT v FROM t")
	var ee *jed.EngineError
	if !errors.As(err, &ee) || ee.State.Code() != "XX002" || !strings.Contains(ee.Message, "written with layout int32, but layout int64 is registered") {
		t.Fatalf("got %v", err)
	}
	// The table's other columns stay readable.
	rows, err := db.Query(context.Background(), "SELECT id FROM t")
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
}

// TestHostTypeClassRegistration: the class-specific registration errors and value checks
// (host-types.md §2.1, §7).
func TestHostTypeClassRegistration(t *testing.T) {
	hexIn := func(s string) ([]byte, error) { return []byte(s), nil }
	hexOut := func(b []byte) string { return string(b) }
	in := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	out := func(v int64) string { return strconv.FormatInt(v, 10) }
	state := func(err error) string {
		var ee *jed.EngineError
		if errors.As(err, &ee) {
			return ee.State.Code()
		}
		return fmt.Sprint(err)
	}
	for _, n := range []int{0, 256} {
		b := jed.NewEnvironmentBuilder()
		if err := b.RegisterType(jed.NewHostBytesType("w", "test/w", n, hexIn, hexOut)); state(err) != "22023" {
			t.Errorf("bytes(%d): %v, want 22023", n, err)
		}
	}
	// An integer-class type may register a GiST opclass, whose routines see its key bytes
	// (builtin-registration.md §7 step 7c).
	b := jed.NewEnvironmentBuilder()
	if err := b.RegisterType(jed.NewHostIntType("num", "test/num", jed.HostInt16, in, out)); err != nil {
		t.Fatal(err)
	}
	op := &jed.HostGistOpclass{
		Name: "num_ops", LeafKey: func(b []byte) []byte { return b },
		Union: func(a, b []byte) []byte { return a }, Consistent: func([]byte, string, jed.Value) bool { return true },
	}
	if err := b.RegisterGistOpclass("num", op); err != nil {
		t.Errorf("RegisterGistOpclass on int16: %v", err)
	}
	// Values the class cannot hold.
	ty := jed.NewHostIntType("n16", "test/n16", jed.HostInt16, in, out)
	if err := b.RegisterType(ty); err != nil {
		t.Fatal(err)
	}
	db := jed.NewInMemoryWithPageSizeForTest(256, b.Build())
	defer db.Close()
	if _, err := db.Exec(context.Background(), "CREATE TABLE t (v n16)"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		v    jed.Value
		want string
	}{
		{ty.IntValue(40000), "22003"},
		{jed.HostValue("n16", []byte{1, 2}), "22000"},
	} {
		if _, err := db.Exec(context.Background(), "INSERT INTO t VALUES ($1)", c.v); state(err) != c.want {
			t.Errorf("bind %v: %v, want %s", c.v, err, c.want)
		}
	}
	if _, err := db.Exec(context.Background(), "INSERT INTO t VALUES ($1)", ty.IntValue(-32768)); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(context.Background(), "SELECT v FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("no row")
	}
	if n, ok := rows.Row()[0].HostInt(); !ok || n != -32768 {
		t.Fatalf("HostInt = %d, %v", n, ok)
	}
}

// TestHostBytesWideKey: a bytes(n) type wider than any built-in fixed slot (n = 20, and the widest,
// 255) as an elided primary key whose leaves share a key prefix the key straddles, beside a nullable
// column of the same type, through a file that is reopened (lazy leaves) and rewritten.
func TestHostBytesWideKey(t *testing.T) {
	for _, n := range []int{20, 255} {
		t.Run(strconv.Itoa(n), func(t *testing.T) { testHostBytesWideKey(t, n) })
	}
}

func testHostBytesWideKey(t *testing.T, n int) {
	in := func(s string) ([]byte, error) {
		if len(s) != n {
			return nil, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: "wrong width"}
		}
		return []byte(s), nil
	}
	name := fmt.Sprintf("w%d", n)
	ty := jed.NewHostBytesType(name, "test/"+name, n, in, func(b []byte) string { return string(b) })
	env := func() *jed.Environment {
		b := jed.NewEnvironmentBuilder()
		if err := b.RegisterType(ty); err != nil {
			t.Fatal(err)
		}
		return b.Build()
	}
	// Keys share all but their last 8 bytes, so a leaf's shared prefix ends inside the key.
	key := func(i int) string { return "sharedprefix" + strings.Repeat("_", n-20) + fmt.Sprintf("%08d", i) }
	value := func(i int) string { return "value-" + fmt.Sprintf("%0*d", n-6, i) }
	path := filepath.Join(t.TempDir(), "w.jed")
	db, err := jed.Create(path, jed.CreateOptions{Open: jed.OpenOptions{Environment: env()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(context.Background(), fmt.Sprintf("CREATE TABLE t (k %s PRIMARY KEY, v %s, n i32)", name, name)); err != nil {
		t.Fatal(err)
	}
	for i := range 300 {
		v := "NULL"
		if i%3 != 0 {
			v = "'" + value(i) + "'"
		}
		if _, err := db.Exec(context.Background(), fmt.Sprintf("INSERT INTO t VALUES ('%s', %s, %d)", key(i), v, i)); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	db, err = jed.Open(path, jed.OpenOptions{Environment: env()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got, want := queryJoined(t, db, "SELECT k, v, n FROM t WHERE k = '"+key(7)+"'"), key(7)+"|"+value(7)+"|7"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got, want := queryJoined(t, db, "SELECT count(*), count(v), min(k), max(v) FROM t"), "300|200|"+key(0)+"|"+value(299); got != want {
		t.Fatalf("aggregate: %q, want %q", got, want)
	}
	// Rewrite rows in place (the leaf re-encodes records it holds lazily).
	if _, err := db.Exec(context.Background(), "UPDATE t SET n = n + 1 WHERE n % 5 = 0"); err != nil {
		t.Fatal(err)
	}
	if got := queryJoined(t, db, "SELECT count(*) FROM t WHERE v IS NULL AND n % 5 = 1"); got != "40" {
		t.Fatalf("after update: %q", got)
	}
}

// TestHostTypeKeyKinds: the custom-key and not-comparable registration errors, and a reopen under a
// registration of a different kind (host-types.md §2.3, §9): the recorded kind is part of the layout,
// so a mismatch makes the type unavailable while the table's other columns stay readable.
func TestHostTypeKeyKinds(t *testing.T) {
	in := func(s string) ([]byte, error) { return []byte(s), nil }
	out := func(b []byte) string { return string(b) }
	lower := func(b []byte) []byte { return []byte(strings.ToLower(string(b))) }
	iin := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	iout := func(v int64) string { return strconv.FormatInt(v, 10) }
	for _, c := range []struct {
		ty   *jed.HostType
		want string
	}{
		{jed.NewHostType("k", "test/k", in, out).WithKey(lower).NotComparable(), "a custom key and not comparable cannot be combined"},
		{jed.NewHostBytesType("k", "test/k", 4, in, out).WithKey(lower), "needs layout class varbytes"},
		{jed.NewHostIntType("k", "test/k", jed.HostInt32, iin, iout).NotComparable(), "needs layout class varbytes"},
	} {
		err := jed.NewEnvironmentBuilder().RegisterType(c.ty)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "22023" || !strings.Contains(ee.Message, c.want) {
			t.Errorf("got %v, want 22023 %q", err, c.want)
		}
	}

	path := filepath.Join(t.TempDir(), "k.jed")
	env := func(ty *jed.HostType) *jed.Environment {
		b := jed.NewEnvironmentBuilder()
		if err := b.RegisterType(ty); err != nil {
			t.Fatal(err)
		}
		return b.Build()
	}
	keyed := func() *jed.HostType { return jed.NewHostType("ci", "test/ci", in, out).WithKey(lower) }
	db, err := jed.Create(path, jed.CreateOptions{Open: jed.OpenOptions{Environment: env(keyed())}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"CREATE TABLE t (id i32 PRIMARY KEY, v ci)", "INSERT INTO t VALUES (1, 'A'), (2, 'b')"} {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	for _, c := range []struct {
		ty   *jed.HostType
		want string
	}{
		{jed.NewHostType("ci", "test/ci", in, out), "written with layout varbytes with a custom key, but layout varbytes is registered"},
		{jed.NewHostType("ci", "test/ci", in, out).NotComparable(), "written with layout varbytes with a custom key, but layout varbytes, not comparable is registered"},
	} {
		db, err := jed.Open(path, jed.OpenOptions{Environment: env(c.ty)})
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Query(context.Background(), "SELECT v FROM t")
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "XX002" || !strings.Contains(ee.Message, c.want) {
			t.Errorf("got %v, want XX002 %q", err, c.want)
		}
		rows, err := db.Query(context.Background(), "SELECT id FROM t")
		if err != nil {
			t.Fatal(err)
		}
		rows.Close()
		db.Close()
	}
	// The matching registration reads the key's order back.
	db, err = jed.Open(path, jed.OpenOptions{Environment: env(keyed())})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(context.Background(), "SELECT id FROM t WHERE v = 'a'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() || rows.Row()[0].String() != "1" {
		t.Fatalf("lookup by key: %v", rows.Err())
	}
}

// TestHostTypeCategory covers a type's category registration (host-types.md §2.4) and a host
// argument in a built-in function's slot (§5.2): it fits through the one registered implicit cast
// into a member type of the slot's family, and casts reaching two member types admit neither.
func TestHostTypeCategory(t *testing.T) {
	in := func(s string) ([]byte, error) { return []byte(s), nil }
	out := func(b []byte) string { return string(b) }
	for _, c := range []byte{0, 0x1F, 0x7F, 0x80} {
		err := jed.NewEnvironmentBuilder().RegisterType(jed.NewHostType("k", "test/k", in, out).WithCategory(c))
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "22023" || !strings.Contains(ee.Message, "category") {
			t.Errorf("category %#x: got %v, want 22023", c, err)
		}
	}
	for _, c := range []byte{' ', 'N', '~'} {
		if err := jed.NewEnvironmentBuilder().RegisterType(jed.NewHostType("k", "test/k", in, out).WithCategory(c).Preferred()); err != nil {
			t.Errorf("category %q: %v", c, err)
		}
	}

	// one casts implicitly to i64 only; two to i32 and i64. repeat's integer family slot admits
	// neither of two's casts (42883); abs is registered per integer type, as PostgreSQL's abs(int2),
	// abs(int4) and abs(int8) are, so two reaches abs(i32) and abs(i64) at one cost: 42725
	// (arg-coercion.md §4).
	b := jed.NewEnvironmentBuilder()
	for _, name := range []string{"one", "two", "other"} {
		if err := b.RegisterType(jed.NewHostType(name, "test/"+name, in, out)); err != nil {
			t.Fatal(err)
		}
	}
	toInt := func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
		n, err := strconv.ParseInt(string(args[0].HostBody()), 10, 64)
		return jed.IntValue(n), err
	}
	for _, f := range []struct{ name, arg, result string }{
		{"one_i64", "one", "i64"}, {"two_i32", "two", "i32"}, {"two_i64", "two", "i64"}, {"abs", "other", "i64"},
	} {
		if err := b.RegisterFunction(jed.NewHostFunction(f.name, []string{f.arg}, f.result, toInt)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ source, target, fn string }{{"one", "i64", "one_i64"}, {"two", "i32", "two_i32"}, {"two", "i64", "two_i64"}} {
		if err := b.RegisterCast(jed.NewHostCast(c.source, c.target, c.fn, jed.CastImplicit)); err != nil {
			t.Fatal(err)
		}
	}
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, sql := range []string{
		"CREATE TABLE t (a one, b two)",
		"INSERT INTO t VALUES ('3', '3')",
	} {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ sql, want string }{
		// repeat's resolution, and abs's argument-coercion pass beside the host abs(other).
		{"SELECT repeat('x', a), abs(a) FROM t", "xxx|3"},
		{"SELECT repeat('x', b) FROM t", "42883"},
		{"SELECT abs(b) FROM t", "42725"},
	} {
		got := ""
		rows, err := db.Query(context.Background(), c.sql)
		if err != nil {
			got = stateOf(err)
		} else {
			for rows.Next() {
				var cells []string
				for _, v := range rows.Row() {
					cells = append(cells, v.String())
				}
				got = strings.Join(cells, "|")
			}
			if err := rows.Err(); err != nil {
				got = stateOf(err)
			}
			rows.Close()
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.sql, got, c.want)
		}
	}
}

// limType is a toy varbytes type taking varchar(n)'s typmod (host-types.md §2.5): one modifier n in
// 1 … 100, a value of more than n bytes cut to n by an explicit cast and refused (22001) by a store.
// typmod_in fails with a plain error for 0 and returns -1 for 99, to reach the engine's own errors.
func limType(withTypmod bool) *jed.HostType {
	ty := jed.NewHostType("lim", "test/lim", func(s string) ([]byte, error) { return []byte(s), nil },
		func(b []byte) string { return string(b) })
	if !withTypmod {
		return ty
	}
	return ty.WithTypmod(func(mods []int64) (int32, error) {
		switch {
		case len(mods) == 1 && mods[0] == 0:
			return 0, errors.New("zero")
		case len(mods) == 1 && mods[0] == 99:
			return -1, nil
		case len(mods) != 1 || mods[0] < 1 || mods[0] > 100:
			return 0, &jed.EngineError{State: jed.InvalidParameterValue, Message: "bad lim"}
		}
		return int32(mods[0]), nil
	}, func(tm int32) string { return "(" + strconv.Itoa(int(tm)) + ")" },
		func(body []byte, tm int32, explicit bool) ([]byte, error) {
			if len(body) <= int(tm) {
				return body, nil
			}
			if !explicit {
				return nil, &jed.EngineError{State: jed.StringDataRightTruncation, Message: "too long for lim"}
			}
			return body[:tm], nil
		})
}

// TestHostTypeTypmod covers what the corpus cannot reach of a host typmod (host-types.md §2.5, §8,
// §9): the registration errors, typmod_in's error mapping, the descriptor's typmod surviving a
// reopen, and a use recorded with a typmod reopened under a registration without one.
func TestHostTypeTypmod(t *testing.T) {
	in := func(s string) ([]byte, error) { return []byte(s), nil }
	out := func(b []byte) string { return string(b) }
	iin := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	iout := func(v int64) string { return strconv.FormatInt(v, 10) }
	tmIn := func([]int64) (int32, error) { return 1, nil }
	tmOut := func(int32) string { return "(1)" }
	apply := func(b []byte, _ int32, _ bool) ([]byte, error) { return b, nil }
	intApply := func(v int64, _ int32, _ bool) (int64, error) { return v, nil }
	for _, c := range []struct {
		ty   *jed.HostType
		want string
	}{
		{jed.NewHostIntType("m", "test/m", jed.HostInt32, iin, iout).WithTypmod(tmIn, tmOut, apply), "WithIntTypmod"},
		{jed.NewHostType("m", "test/m", in, out).WithIntTypmod(tmIn, tmOut, intApply), "WithTypmod"},
		{jed.NewHostBytesType("m", "test/m", 4, in, out).WithIntTypmod(tmIn, tmOut, intApply), "WithTypmod"},
		{jed.NewHostType("m", "test/m", in, out).WithTypmod(nil, tmOut, apply), "required together"},
		{jed.NewHostType("m", "test/m", in, out).WithTypmod(tmIn, nil, apply), "required together"},
		{jed.NewHostType("m", "test/m", in, out).WithTypmod(tmIn, tmOut, nil), "required together"},
		{jed.NewHostType("m", "test/m", in, out).WithTextTypmod(nil, tmOut, apply), "required together"},
		{jed.NewHostIntType("m", "test/m", jed.HostInt32, iin, iout).WithTextTypmod(func([]string) (int32, error) { return 1, nil }, tmOut, apply), "WithIntTypmod"},
		{jed.NewHostIntType("m", "test/m", jed.HostInt32, iin, iout).
			WithIntTypmod(tmIn, tmOut, intApply).
			WithTextTypmod(func([]string) (int32, error) { return 1, nil }, tmOut, apply), "WithIntTypmod"},
	} {
		err := jed.NewEnvironmentBuilder().RegisterType(c.ty)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "22023" || !strings.Contains(ee.Message, c.want) {
			t.Errorf("got %v, want 22023 %q", err, c.want)
		}
	}
	// Both apply forms register on their own class.
	for _, ty := range []*jed.HostType{
		jed.NewHostIntType("m", "test/m", jed.HostInt16, iin, iout).WithIntTypmod(tmIn, tmOut, intApply),
		jed.NewHostBytesType("m", "test/m", 4, in, out).WithTypmod(tmIn, tmOut, apply),
		jed.NewHostType("m", "test/m", in, out).
			WithIntTypmod(tmIn, tmOut, intApply).
			WithTextTypmod(func([]string) (int32, error) { return 1, nil }, tmOut, apply),
	} {
		if err := jed.NewEnvironmentBuilder().RegisterType(ty); err != nil {
			t.Errorf("register: %v", err)
		}
	}

	path := filepath.Join(t.TempDir(), "tm.jed")
	env := func(ty *jed.HostType) *jed.Environment {
		b := jed.NewEnvironmentBuilder()
		if err := b.RegisterType(ty); err != nil {
			t.Fatal(err)
		}
		return b.Build()
	}
	db, err := jed.Create(path, jed.CreateOptions{Open: jed.OpenOptions{Environment: env(limType(true))}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// typmod_in's errors: its own as is, a plain one 22023, a negative typmod 22023.
	for _, c := range []struct{ sql, state, msg string }{
		{"SELECT 'x'::lim(101)", "22023", "bad lim"},
		{"SELECT 'x'::lim(0)", "22023", "invalid type modifier for type lim"},
		{"CREATE TABLE z (v lim(99))", "22023", "typmod_in for type lim returned a negative typmod"},
	} {
		_, err := db.Exec(ctx, c.sql)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != c.state || !strings.Contains(ee.Message, c.msg) {
			t.Errorf("%s: got %v, want %s %q", c.sql, err, c.state, c.msg)
		}
	}
	for _, sql := range []string{
		"CREATE TYPE pr AS (x lim(2))",
		"CREATE DOMAIN dl AS lim(2)",
		"CREATE TABLE t (id i32 PRIMARY KEY, v lim(3), vs lim(2)[], p pr, d dl, w lim)",
		"INSERT INTO t VALUES (1, 'abc', '{ab}', ROW('xy'), 'de', 'unbounded')",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	db.Close()

	// The same registration reads every typmod back from the descriptors and still applies it.
	db, err = jed.Open(path, jed.OpenOptions{Environment: env(limType(true))})
	if err != nil {
		t.Fatal(err)
	}
	if got := queryJoined(t, db, "SELECT name, type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"); got != "id|i32; v|lim(3); vs|lim(2)[]; p|pr; d|dl; w|lim" {
		t.Errorf("columns: %s", got)
	}
	if got := queryJoined(t, db, "SELECT name, type FROM jed_type_fields"); got != "x|lim(2)" {
		t.Errorf("fields: %s", got)
	}
	for _, sql := range []string{
		"INSERT INTO t (id, v) VALUES (2, 'abcd')",
		"INSERT INTO t (id, vs) VALUES (2, '{abc}')",
		"INSERT INTO t (id, p) VALUES (2, ROW('abc'))",
		"INSERT INTO t (id, d) VALUES (2, 'abc')",
	} {
		if _, err := db.Exec(ctx, sql); stateOf(err) != "22001" {
			t.Errorf("%s: %v, want 22001", sql, err)
		}
	}
	db.Close()

	// A registration without the typmod: the file's directory entry for lim is unavailable, so every
	// use of it is (XX002) — the column of the same type without a typmod too (layout-classes.md
	// §13.8 item 7: availability is per directory entry).
	db, err = jed.Open(path, jed.OpenOptions{Environment: env(limType(false))})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, sql := range []string{"SELECT v FROM t", "SELECT vs FROM t", "SELECT * FROM t", "SELECT w FROM t"} {
		_, err = db.Query(ctx, sql)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "XX002" ||
			!strings.Contains(ee.Message, `type "lim" is not available: the database was written with a type modifier, but the registered type takes none`) {
			t.Errorf("%s: got %v", sql, err)
		}
	}
	// The table's other columns stay readable.
	if got := queryJoined(t, db, "SELECT id FROM t"); got != "1" {
		t.Errorf("id: %s", got)
	}
}

// TestHostTypeBoolClass: a bool-class type's registration errors, value forms and parameter binding
// (host-types.md §2.1, §3; layout-classes.md §13.7 7d), which the corpus cannot reach.
func TestHostTypeBoolClass(t *testing.T) {
	in := func(s string) (bool, error) { return strconv.ParseBool(s) }
	out := func(v bool) string { return strconv.FormatBool(v) }
	intIn := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	intOut := func(v int64) string { return strconv.FormatInt(v, 10) }
	tmIn := func([]int64) (int32, error) { return 0, nil }
	tmOut := func(int32) string { return "" }
	// A bool type takes no typmod, by either form.
	for _, ty := range []*jed.HostType{
		jed.NewHostBoolType("tb", "test/tb", in, out).WithTypmod(tmIn, tmOut, func(b []byte, _ int32, _ bool) ([]byte, error) { return b, nil }),
		jed.NewHostBoolType("tb", "test/tb", in, out).WithIntTypmod(tmIn, tmOut, func(v int64, _ int32, _ bool) (int64, error) { return v, nil }),
	} {
		if err := jed.NewEnvironmentBuilder().RegisterType(ty); stateOf(err) != "22023" {
			t.Errorf("a bool type with a typmod: %v, want 22023", err)
		}
	}
	if err := jed.NewEnvironmentBuilder().RegisterType(jed.NewHostBoolType("tb", "test/tb", nil, out)); stateOf(err) != "22023" {
		t.Errorf("a bool type without an input: %v, want 22023", err)
	}
	for _, name := range []string{"bool", "boolean"} {
		if err := jed.NewEnvironmentBuilder().RegisterType(jed.NewHostBoolType(name, "test/b", in, out)); stateOf(err) != "42710" {
			t.Errorf("RegisterType(%s): %v, want 42710", name, err)
		}
	}
	b := jed.NewEnvironmentBuilder()
	ty := jed.NewHostBoolType("tb", "test/tb", in, out)
	if err := b.RegisterType(ty); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterType(jed.NewHostIntType("ti", "test/ti", jed.HostInt64, intIn, intOut)); err != nil {
		t.Fatal(err)
	}
	// A bool-class type may register a GiST opclass, as an integer-class one may (§7 step 7c).
	op := &jed.HostGistOpclass{
		Name: "tb_ops", LeafKey: func(b []byte) []byte { return b },
		Union: func(a, b []byte) []byte { return a }, Consistent: func([]byte, string, jed.Value) bool { return true },
	}
	if err := b.RegisterGistOpclass("tb", op); err != nil {
		t.Errorf("RegisterGistOpclass on bool: %v", err)
	}
	db := jed.NewInMemoryWithPageSizeForTest(256, b.Build())
	defer db.Close()
	if _, err := db.Exec(context.Background(), "CREATE TABLE t (id i32 PRIMARY KEY, v tb, w ti)"); err != nil {
		t.Fatal(err)
	}
	// A bound parameter: a value of the type in its form, by the type or by name, or a text value the
	// input reads; a value in another class's form is 22000; any other value is 42804.
	for i, c := range []struct {
		v    jed.Value
		want string
	}{
		{ty.BoolValue(true), ""},
		{jed.HostBoolValue("tb", false), ""},
		{jed.TextValue("true"), ""},
		{jed.TextValue("maybe"), "22P02"},
		{jed.HostIntValue("tb", 1), "22000"},
		{jed.HostValue("tb", []byte{1}), "22000"},
		{jed.BoolValue(true), "42804"},
		{jed.HostBoolValue("ti", true), "42804"},
	} {
		_, err := db.Exec(context.Background(), "INSERT INTO t (id, v) VALUES ($1, $2)", jed.IntValue(int64(i)), c.v)
		if stateOf(err) != c.want {
			t.Errorf("bind %d (%v): %v, want %q", i, c.v, err, c.want)
		}
	}
	// A boolean bound for an integer-class type is 22000 (built in another class's form).
	if _, err := db.Exec(context.Background(), "INSERT INTO t (id, w) VALUES (9, $1)", jed.HostBoolValue("ti", true)); stateOf(err) != "22000" {
		t.Errorf("a boolean for ti: %v, want 22000", err)
	}
	rows, err := db.Query(context.Background(), "SELECT v FROM t WHERE v IS NOT NULL ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		v := rows.Row()[0]
		bv, ok := v.HostBool()
		if _, isInt := v.HostInt(); !ok || isInt || v.HostBody() != nil || v.HostTypeName() != "tb" || v.String() != strconv.FormatBool(bv) {
			t.Fatalf("value %v: HostBool %v %v, HostInt %v, body %v, type %q", v, bv, ok, isInt, v.HostBody(), v.HostTypeName())
		}
		got = append(got, v.String())
	}
	if strings.Join(got, " ") != "true false true" {
		t.Fatalf("rows = %v", got)
	}
	if _, ok := jed.BoolValue(true).HostBool(); ok {
		t.Fatal("a boolean answers HostBool")
	}
	if _, ok := ty.BoolValue(true).HostInt(); ok {
		t.Fatal("a bool-class value answers HostInt")
	}
}

// crType is a varbytes test type whose typmod is its one modifier and whose class rule (when rule is
// non-nil) names a class per typmod; its typmod_apply leaves the body unchanged, so a stored body of
// another width reaches the use's class check (host-types.md §2.5; layout-classes.md §13.7 7i).
func crType(rule jed.HostClassRule) *jed.HostType {
	ty := jed.NewHostType("cr", "test/cr", func(s string) ([]byte, error) { return []byte(s), nil },
		func(b []byte) string { return string(b) }).
		WithTypmod(func(mods []int64) (int32, error) { return int32(mods[0]), nil },
			func(tm int32) string { return "(" + strconv.Itoa(int(tm)) + ")" },
			func(body []byte, _ int32, _ bool) ([]byte, error) { return body, nil })
	if rule != nil {
		ty = ty.WithClassRule(rule)
	}
	return ty
}

// crRule names bytes(n) for typmods 1 … 99 and, past that, the classes a rule may not name for a
// bytes type: bool (100), bytes(0) (101), no class (102), int16 (103); varbytes otherwise.
func crRule(tm int32) jed.HostClass {
	switch {
	case tm >= 1 && tm <= 99:
		return jed.HostClassOfBytes(int(tm))
	case tm == 100:
		return jed.HostClassBool()
	case tm == 101:
		return jed.HostClassOfBytes(0)
	case tm == 102:
		return jed.HostClass{}
	case tm == 103:
		return jed.HostClassOfInt(jed.HostInt16)
	}
	return jed.HostClassVarbytes()
}

// TestHostTypeClassRule: a class rule's registration errors, the result-class errors where a typmod
// is resolved, the use's class check (22000, which the layouts extension's tag cannot reach), and the
// reopen verdict when the rule changes (host-types.md §2.5, §9; layout-classes.md §13.7 7i).
func TestHostTypeClassRule(t *testing.T) {
	in := func(s string) ([]byte, error) { return []byte(s), nil }
	out := func(b []byte) string { return string(b) }
	tmIn := func([]int64) (int32, error) { return 1, nil }
	tmOut := func(int32) string { return "(1)" }
	apply := func(b []byte, _ int32, _ bool) ([]byte, error) { return b, nil }
	rule := func(int32) jed.HostClass { return jed.HostClassOfBytes(1) }
	for _, c := range []struct {
		ty   *jed.HostType
		want string
	}{
		{jed.NewHostType("m", "test/m", in, out).WithClassRule(rule), "a class rule needs a type modifier"},
		{
			jed.NewHostType("m", "test/m", in, out).WithTypmod(tmIn, tmOut, apply).WithKey(func(b []byte) []byte { return b }).WithClassRule(rule),
			"a class rule needs the class's own equality, order and key",
		},
		{
			jed.NewHostType("m", "test/m", in, out).WithTypmod(tmIn, tmOut, apply).NotComparable().WithClassRule(rule),
			"a class rule needs the class's own equality, order and key",
		},
	} {
		err := jed.NewEnvironmentBuilder().RegisterType(c.ty)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "22023" || !strings.Contains(ee.Message, c.want) {
			t.Errorf("got %v, want 22023 %q", err, c.want)
		}
	}
	// A type with a class rule takes no GiST opclass of its own.
	b := jed.NewEnvironmentBuilder()
	if err := b.RegisterType(crType(crRule)); err != nil {
		t.Fatal(err)
	}
	op := &jed.HostGistOpclass{Name: "cr_ops", Union: func(a, _ []byte) []byte { return a }, Consistent: func([]byte, string, jed.Value) bool { return true }}
	if err := b.RegisterGistOpclass("cr", op); stateOf(err) != "22023" || !strings.Contains(err.Error(), "a type with a class rule takes no GiST operator class") {
		t.Errorf("RegisterGistOpclass: %v, want 22023", err)
	}

	path := filepath.Join(t.TempDir(), "cr.jed")
	env := func(ty *jed.HostType) *jed.Environment {
		b := jed.NewEnvironmentBuilder()
		if err := b.RegisterType(ty); err != nil {
			t.Fatal(err)
		}
		return b.Build()
	}
	db, err := jed.Create(path, jed.CreateOptions{Open: jed.OpenOptions{Environment: env(crType(crRule))}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// A rule naming a class outside the type's lane value is 22023 where the typmod is resolved.
	for _, c := range []struct{ sql, msg string }{
		{"SELECT 'x'::cr(100)", "class rule for type cr returned class bool"},
		{"SELECT 'x'::cr(101)", "class rule for type cr returned class bytes(0)"},
		{"CREATE TABLE z (v cr(102))", "class rule for type cr returned class none"},
		{"CREATE TABLE z (v cr(103)[])", "class rule for type cr returned class int16"},
	} {
		_, err := db.Exec(ctx, c.sql)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "22023" || !strings.Contains(ee.Message, c.msg) {
			t.Errorf("%s: got %v, want 22023 %q", c.sql, err, c.msg)
		}
	}
	for _, sql := range []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, v cr(3), w cr(200), u cr)",
		"INSERT INTO t VALUES (1, 'abc', 'any length', 'free')",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// typmod_apply's result must fit the use's class: 22000 for a bytes(3) body of another width.
	for _, sql := range []string{
		"INSERT INTO t (id, v) VALUES (2, 'ab')",
		"UPDATE t SET v = 'abcd'",
	} {
		_, err := db.Exec(ctx, sql)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "22000" || !strings.Contains(ee.Message, "a value of host type cr must be 3 bytes") {
			t.Errorf("%s: got %v, want 22000", sql, err)
		}
	}
	db.Close()

	// The same rule reads every use back.
	db, err = jed.Open(path, jed.OpenOptions{Environment: env(crType(crRule))})
	if err != nil {
		t.Fatal(err)
	}
	if got := queryJoined(t, db, "SELECT v, w, u FROM t"); got != "abc|any length|free" {
		t.Errorf("rows: %s", got)
	}
	db.Close()

	// A rule that names another class for a recorded typmod, or no rule at all, makes the type
	// unavailable for that handle (XX002 naming both layouts).
	for _, c := range []struct {
		rule jed.HostClassRule
		msg  string
	}{
		{func(int32) jed.HostClass { return jed.HostClassVarbytes() }, "written with layout bytes(3), but layout varbytes is registered"},
		{nil, "written with layout bytes(3), but layout varbytes is registered"},
		{func(int32) jed.HostClass { return jed.HostClassOfBytes(4) }, "written with layout bytes(3), but layout bytes(4) is registered"},
	} {
		db, err = jed.Open(path, jed.OpenOptions{Environment: env(crType(c.rule))})
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Query(ctx, "SELECT v FROM t")
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "XX002" || !strings.Contains(ee.Message, c.msg) {
			t.Errorf("got %v, want XX002 %q", err, c.msg)
		}
		if got := queryJoined(t, db, "SELECT id FROM t"); got != "1" {
			t.Errorf("id: %s", got)
		}
		db.Close()
	}
}

// The original predicate was a regex through label's implicit cast. A new
// host overload is visible to fresh queries, including on the same table.
func TestHostInfixRegexReopen(t *testing.T) {
	t.Parallel()
	b := jed.NewEnvironmentBuilder()
	if err := layouts.Register(b); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "regex.jed")
	db, err := jed.Create(path, jed.CreateOptions{Open: jed.OpenOptions{Environment: b.Build()}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"CREATE TABLE rx (id i64 PRIMARY KEY, v label, n i64)",
		"CREATE UNIQUE INDEX rx_key ON rx(n) WHERE v ~ '^a'::text",
		"INSERT INTO rx VALUES (1,'abc',1)",
	} {
		if _, err := db.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	const matches = "SELECT id FROM rx WHERE v ~ '^a'::text"
	if got := queryJoined(t, db, matches); got != "1" {
		t.Fatalf("initial match = %q, want 1", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	fn := jed.NewHostFunction("label_match", []string{"label", "text"}, "boolean",
		func(*jed.HostContext, []jed.Value) (jed.Value, error) { return jed.BoolValue(false), nil }).
		WithVolatility(jed.VolatilityImmutable).WithComponentID("test/label_match")
	if err := b.RegisterFunction(fn); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterOperator(jed.NewHostOperator("~", "label_match", "label", "text")); err != nil {
		t.Fatal(err)
	}
	db, err = jed.Open(path, jed.OpenOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := queryJoined(t, db, matches); got != "" {
		t.Fatalf("expected the new host predicate to reject all rows, got %s", got)
	}
	checkDuplicate := func() {
		t.Helper()
		if _, err := db.Exec(t.Context(), "INSERT INTO rx VALUES (2,'abc',1)"); stateOf(err) != "23505" {
			t.Fatalf("expected a duplicate in the original regex index, got %v", err)
		}
	}
	checkDuplicate()
	if _, err := db.Exec(t.Context(), "REINDEX INDEX rx_key"); err != nil {
		t.Fatal(err)
	}
	checkDuplicate()
	report, err := db.IntegrityCheck(t.Context(), "main", jed.IntegrityCheckOptions{Level: jed.IntegrityFull, MaxFindings: jed.Unlimited})
	if err != nil || !report.OK() || len(report.Skipped) != 0 {
		t.Fatalf("integrity: %+v, err %v", report, err)
	}
}
