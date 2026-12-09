package jed

// A json, jsonb or jsonpath value from the host — a bind parameter or a host function's result — is
// read through its type's input (api.md §5, extensibility.md §4.2, jsonpath.md §1): json_in checks a
// json text (22P02), jsonb_in rebuilds a jsonb value from its text, and jsonpath_in compiles a path
// and keeps its canonical text (42601 for a malformed one). These bind host value kinds the corpus's
// `# params:` directive does not spell (a json, jsonb or jsonpath Value) and host kernels the corpus
// cannot register; the text-parameter cases are in suites/types/host_json_args_jed.test.

import (
	"testing"
)

// TestHostJSONResultIsReadThroughJSONIn: a malformed json result of a host function — row, batch or
// lane kernel — is 22P02 at the call, so no malformed json reaches an operator (json's `->` walks the
// text assuming it well formed), a codec or a column.
func TestHostJSONResultIsReadThroughJSONIn(t *testing.T) {
	t.Parallel()
	doc := func(s string) string {
		if s == "bad" {
			return `{"a": `
		}
		return s
	}
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("row_doc", []string{"text"}, "json", func(_ *HostContext, args []Value) (Value, error) {
			return JSONValue(doc(args[0].String())), nil
		}),
		NewHostBatchFunction("batch_doc", []string{"text"}, "json", func(_ *HostContext, args [][]Value, out []Value) ([]Value, error) {
			for _, v := range args[0] {
				out = append(out, JSONValue(doc(v.String())))
			}
			return out, nil
		}),
		NewHostLaneFunction("lane_doc", []string{"text"}, "json", func(_ *HostContext, args []Lane, out *LaneOut) error {
			for i, v := range laneStrings(args[0]) {
				out.Var[i] = []byte(doc(v))
			}
			return nil
		}),
	} {
		if err := b.RegisterFunction(f.WithVolatility(VolatilityImmutable)); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build(), "CREATE TABLE d (id i32 PRIMARY KEY, src text)",
		`INSERT INTO d VALUES (1, '{"a": 1}'), (2, 'bad'), (3, '[2]')`, "CREATE TABLE j (id i32 PRIMARY KEY, j json)")
	for _, fn := range []string{"row_doc", "batch_doc", "lane_doc"} {
		if v := oneVal(t, s, "SELECT "+fn+`('{"a" :1}') -> 'a'`); v.String() != "1" {
			t.Fatalf("%s -> 'a' = %v, want 1", fn, v)
		}
		for _, q := range []string{
			"SELECT " + fn + "(src) -> 'a' FROM d ORDER BY id",
			"SELECT " + fn + "('bad')",
			"INSERT INTO j SELECT id, " + fn + "(src) FROM d",
		} {
			wantErr(t, s, q, "22P02")
		}
		if got := batchRun(s, "SELECT "+fn+"(src) FROM d ORDER BY id"); got != "error 22P02 invalid input syntax for type json" {
			t.Fatalf("%s: %s", fn, got)
		}
	}
	if rows := hostRows(t, s, "SELECT count(*) FROM j"); rows[0][0].num != 0 {
		t.Fatalf("a malformed json result was stored: %v", rows)
	}
}

// TestHostJSONPathResultIsCanonical: a host function's jsonpath result is compiled by jsonpath_in and
// replaced by its canonical text; a malformed one is 42601 at the call. Before format v75 Go returned
// the kernel's text as written ($ . a).
func TestHostJSONPathResultIsCanonical(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("row_path", []string{"text"}, "jsonpath", func(_ *HostContext, args []Value) (Value, error) {
			return JSONPathValue(args[0].String()), nil
		}),
		NewHostLaneFunction("lane_path", []string{"text"}, "jsonpath", func(_ *HostContext, args []Lane, out *LaneOut) error {
			for i, v := range laneStrings(args[0]) {
				out.Var[i] = []byte(v)
			}
			return nil
		}),
	} {
		if err := b.RegisterFunction(f.WithVolatility(VolatilityImmutable)); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build(), "CREATE TABLE p (id i32 PRIMARY KEY, p jsonpath)")
	for _, fn := range []string{"row_path", "lane_path"} {
		if v := oneVal(t, s, "SELECT "+fn+"('lax $ . a [*]')"); v.Kind() != ValJSONPath || v.String() != `$."a"[*]` {
			t.Fatalf("%s = %v (%v), want $.\"a\"[*]", fn, v, v.Kind())
		}
		if v := oneVal(t, s, "SELECT jsonb_path_query_first('{\"a\": [5]}', "+fn+"('$ . a[0]'))"); v.String() != "5" {
			t.Fatalf("%s in a path function = %v, want 5", fn, v)
		}
		wantErr(t, s, "SELECT "+fn+"('$.(')", "42601")
		run(t, s, "DELETE FROM p")
		run(t, s, "INSERT INTO p VALUES (1, "+fn+"('$ . b'))")
		if v := oneVal(t, s, "SELECT p FROM p"); v.String() != `$."b"` {
			t.Fatalf("%s stored %v, want $.\"b\"", fn, v)
		}
	}
}

// TestJSONParametersReadThroughInput: a json, jsonb or jsonpath parameter accepts the matching host
// value or its text form, read through the type's input (api.md §5): a text value binds to a jsonpath
// parameter (42804 before v75), a jsonpath value is canonicalized, a malformed json value is 22P02,
// and a jsonb value is rebuilt by jsonb_in. Containers are read element by element.
func TestJSONParametersReadThroughInput(t *testing.T) {
	t.Parallel()
	s := dbExt(t, NewEnvironment(),
		"CREATE TABLE p (id i32 PRIMARY KEY, p jsonpath, ps jsonpath[], j json, b jsonb)")
	doc := `{"a": [1, 2]}`
	for _, path := range []Value{TextValue("$ . a[*] ? (@ > 1)"), JSONPathValue("$ . a[*] ? (@ > 1)")} {
		if v := oneValP(t, s, "SELECT jsonb_path_exists('"+doc+"', $1)", path); !v.boolVal() {
			t.Fatalf("jsonb_path_exists with %v = %v, want true", path, v)
		}
		if v := oneValP(t, s, "SELECT '"+doc+"'::jsonb @? $1", path); !v.boolVal() {
			t.Fatalf("@? with %v = %v, want true", path, v)
		}
		if v := oneValP(t, s, "SELECT $1::jsonpath", path); v.Kind() != ValJSONPath || v.String() != `$."a"[*]?(@ > 1)` {
			t.Fatalf("$1::jsonpath with %v = %v (%v)", path, v, v.Kind())
		}
	}
	for _, bad := range []Value{TextValue("$.("), JSONPathValue("$.(")} {
		wantErrP(t, s, "SELECT jsonb_path_exists('{}', $1)", "42601", bad)
		wantErrP(t, s, "INSERT INTO p (id, p) VALUES (9, $1)", "42601", bad)
	}
	run(t, s, "DELETE FROM p")
	if _, err := queryOutcome(s, "INSERT INTO p VALUES (1, $1, $2, $3, $4)", []Value{
		JSONPathValue("$ . x"),
		ArrayValue([]Value{JSONPathValue("$ . y"), TextValue("strict $.z"), NullValue()}),
		JSONValue(`{"k" : 1, "k": 2}`),
		JSONBValue(JSONNode{Kind: JObject, Obj: []JSONMember{
			{Key: "z", Val: JSONNode{Kind: JNumber, Num: decimalFromInt64(1)}},
			{Key: "a", Val: JSONNode{Kind: JNumber, Num: decimalFromInt64(2)}},
			{Key: "a", Val: JSONNode{Kind: JNumber, Num: decimalFromInt64(3)}},
		}}),
	}); err != nil {
		t.Fatal(err)
	}
	rows := hostRows(t, s, "SELECT p, ps, j, b, b -> 'a' FROM p")
	got := []string{rows[0][0].String(), rows[0][1].String(), rows[0][2].String(), rows[0][3].String(), rows[0][4].String()}
	want := []string{`$."x"`, `{"$.\"y\"","strict $.\"z\"",NULL}`, `{"k" : 1, "k": 2}`, `{"a": 3, "z": 1}`, "3"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("column %d = %s, want %s", i, got[i], want[i])
		}
	}
	wantErrP(t, s, "INSERT INTO p (id, j) VALUES (2, $1)", "22P02", JSONValue(`{"a": `))
	wantErrP(t, s, "SELECT $1::json -> 'a'", "22P02", JSONValue(`{"a": `))
	wantErrP(t, s, "INSERT INTO p (id, ps) VALUES (2, $1)", "42601", ArrayValue([]Value{JSONPathValue("$.(")}))
}

// laneStrings is a varbytes lane's rows.
func laneStrings(l Lane) []string {
	out := make([]string, len(l.Ends))
	start := uint32(0)
	for i, end := range l.Ends {
		out[i] = string(l.Bytes[start:end])
		start = end
	}
	return out
}
