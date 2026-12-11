package jed

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Host functions naming engine kernels (builtin-registration.md §3.2 item 5, D2, D3; extensibility.md
// §4.2.5): what the corpus (types/host_engine_kernels_jed.test) cannot express — the registration's
// rejections, the public enumeration, the facts a registration takes from the catalog, and that the
// binding is the built-in's node.

// kernelTypesBuilder is a builder with two int64-class host types (money, cents) and one int16-class
// host type (small).
func kernelTypesBuilder(t *testing.T) *EnvironmentBuilder {
	t.Helper()
	b := NewEnvironmentBuilder()
	in := func(text string) (int64, error) { return strconv.ParseInt(strings.TrimPrefix(text, "$"), 10, 64) }
	out := func(v int64) string { return "$" + strconv.FormatInt(v, 10) }
	for _, ty := range []*HostType{
		NewHostIntType("money", "test/money", HostInt64, in, out),
		NewHostIntType("cents", "test/cents", HostInt64, in, out),
		NewHostIntType("small", "test/small", HostInt16, in, out),
	} {
		if err := b.RegisterType(ty); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

// The hand-written binders bind exactly the kernels the shared catalog lists: a window kernel by its
// window plan, an aggregate kernel by its accumulator plan, a set-returning kernel by its row
// source, every other kernel by a node binder.
func TestEngineKernelBindersMatchCatalog(t *testing.T) {
	t.Parallel()
	var catalog, bound []string
	for _, k := range engineKernelRows {
		catalog = append(catalog, k.name)
		_, node := engineKernelBinders[k.name]
		_, window := windowKernelPlans[k.name]
		_, agg := aggregateKernelPlans[k.name]
		_, set := setKernelBinders[k.name]
		n := 0
		for _, b := range []bool{node, window, agg, set} {
			if b {
				n++
			}
		}
		if n != 1 || window != k.window || agg != k.aggregate || set != k.setReturning {
			t.Errorf("kernel %s: node binder %v, window plan %v, accumulator plan %v, row source %v, window kernel %v, aggregate kernel %v, set kernel %v", k.name, node, window, agg, set, k.window, k.aggregate, k.setReturning)
		}
	}
	for name := range engineKernelBinders {
		bound = append(bound, name)
	}
	for name := range windowKernelPlans {
		bound = append(bound, name)
	}
	for name := range aggregateKernelPlans {
		bound = append(bound, name)
	}
	for name := range setKernelBinders {
		bound = append(bound, name)
	}
	slices.Sort(catalog)
	slices.Sort(bound)
	if !slices.Equal(catalog, bound) {
		t.Fatalf("binders %v, catalog %v", bound, catalog)
	}
}

// EngineKernels lists the generated catalog's offered kernels (host = true), row for row, as a fresh
// copy.
func TestEngineKernelsEnumeration(t *testing.T) {
	t.Parallel()
	list := EngineKernels()
	var offered []*engineKernelRow
	for i := range engineKernelRows {
		if engineKernelRows[i].host {
			offered = append(offered, &engineKernelRows[i])
		}
	}
	if len(list) != len(offered) {
		t.Fatalf("%d kernels listed, catalog offers %d", len(list), len(offered))
	}
	for i, info := range list {
		k := offered[i]
		if info.Name != k.name || len(info.Args) != len(k.args) || info.Volatility != k.volatility ||
			info.Strict != k.strict || info.Traps != k.traps || info.PreservesEquality != k.preservesEquality || info.KeepsInputs != k.keepsInputs ||
			info.Cost != k.cost || info.ResultByteCost != k.resultByteCost || !slices.Equal(info.Errors, k.errors) || info.Aggregate != k.aggregate {
			t.Fatalf("kernel %d: listed %+v, catalog %+v", i, info, *k)
		}
		for j, s := range append(slices.Clone(info.Args), info.Result) {
			want := k.result
			if j < len(k.args) {
				want = k.args[j]
			}
			if len(s.Classes) != len(want.classes) || !slices.Equal(s.Types, want.builtins) || s.Polymorphic != want.polymorphic {
				t.Fatalf("%s slot %d: listed %+v, catalog %+v", k.name, j, s, want)
			}
			for c, name := range s.Classes {
				if layoutClasses[want.classes[c]].name != name {
					t.Fatalf("%s slot %d: class %q, catalog %v", k.name, j, name, want.classes)
				}
			}
		}
	}
	byName := map[string]EngineKernelInfo{}
	for _, info := range list {
		byName[info.Name] = info
	}
	add := byName["int64_add"]
	if !slices.Equal(add.Args[0].Classes, []string{"int16", "int32", "int64"}) || !slices.Equal(add.Args[0].Types, []string{"i16", "i32", "i64"}) ||
		!add.Traps || add.PreservesEquality || add.Volatility != VolatilityImmutable || !add.Strict ||
		!slices.Equal(add.Errors, []string{"22003"}) || add.Cost != costs.OperatorEval {
		t.Fatalf("int64_add: %+v", add)
	}
	upper := byName["text_upper"]
	if len(upper.Args[0].Classes) != 0 || !slices.Equal(upper.Args[0].Types, []string{"text"}) || upper.Traps || !upper.PreservesEquality {
		t.Fatalf("text_upper: %+v", upper)
	}
	if min := byName["any_min"]; !min.Aggregate || min.Args[0].Polymorphic != "anyelement" || min.Result.Polymorphic != "anyelement" || min.Strict {
		t.Fatalf("any_min: %+v", min)
	}
	if byName["text_concat"].ResultByteCost != costs.ScalarByte {
		t.Fatalf("text_concat: %+v", byName["text_concat"])
	}
	// The list is a copy.
	list[0].Args[0].Types[0] = "mutated"
	list[0].Errors[0] = "mutated"
	if again := EngineKernels(); again[0].Args[0].Types[0] == "mutated" || again[0].Errors[0] == "mutated" {
		t.Fatal("EngineKernels shares the catalog's slices")
	}
}

// A registration's argument count, argument types and result type must meet the kernel's contract
// (22023 naming the kernel and the failing slot); an unknown kernel is 42883.
func TestEngineKernelContract(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args          []string
		result        string
		kernel        string
		code, message string
	}{
		{[]string{"text", "money"}, "money", "int64_add", "22023", "engine kernel int64_add does not accept text as argument 1 (it takes a type of class int16 or a type of class int32 or a type of class int64)"},
		{[]string{"small", "money"}, "i32", "int32_add", "22023", "engine kernel int32_add does not accept money as argument 2"},
		{[]string{"small", "i64"}, "i32", "int32_add", "22023", "does not accept i64 as argument 2"},
		{[]string{"money", "money"}, "i32", "int64_add", "22023", "engine kernel int64_add does not return i32 (it returns a type of class int64)"},
		{[]string{"money", "money"}, "text", "int64_add", "22023", "does not return text"},
		{[]string{"money"}, "money", "int64_add", "22023", "engine kernel int64_add takes 2 arguments, not 1"},
		{[]string{"money", "money"}, "i32", "int32_add", "22023", "does not accept money as argument 1"},
		{[]string{"money", "money", "money"}, "money", "int64_add", "22023", "takes 2 arguments, not 3"},
		{[]string{"money"}, "text", "text_upper", "22023", "engine kernel text_upper does not accept money as argument 1 (it takes text)"},
		{[]string{"text"}, "money", "text_upper", "22023", "engine kernel text_upper does not return money (it returns text)"},
		{[]string{"text"}, "i64", "text_length", "22023", "does not return i64 (it returns i32)"},
		{[]string{"money", "money"}, "money", "int64_plus", "42883", `engine kernel "int64_plus" does not exist`},
		{[]string{"money", "money"}, "money", "", "42883", `engine kernel "" does not exist`},
	} {
		b := kernelTypesBuilder(t)
		err := b.RegisterFunction(NewEngineKernelFunction("f", c.args, c.result, c.kernel))
		wantCode(t, err, c.code)
		if !strings.Contains(err.Error(), c.message) {
			t.Fatalf("%v → %s: message %q, want it to contain %q", c.args, c.result, err.Error(), c.message)
		}
	}
	// Each width's class contract: an int16 kernel takes an int16-class host type and i16, not
	// i64; the same kernel serves a built-in signature and a host one.
	b := kernelTypesBuilder(t)
	for _, f := range []*HostFunction{
		NewEngineKernelFunction("s_add", []string{"small", "small"}, "small", "int16_add"),
		NewEngineKernelFunction("s_add", []string{"i16", "i16"}, "i16", "int16_add"),
		NewEngineKernelFunction("m_from", []string{"i64", "money"}, "cents", "int64_add"),
		NewEngineKernelFunction("sub3", []string{"text", "i16", "i64"}, "text", "text_substr"),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatalf("%s: %v", f.name, err)
		}
	}
	wantCode(t, b.RegisterFunction(NewEngineKernelFunction("s_add", []string{"i64", "i64"}, "i64", "int16_add")), "22023")
}

// A catalog row's kernel that kernels.toml does not offer (host = false, builtin-registration.md
// §7 step 6c items 1 and 3: text_substring_regex needs a pattern compiled at resolve) is 0A000 wherever a registration could name it — a host function, a cast, a
// CREATE FUNCTION definition — and EngineKernels does not list it; an unknown name stays 42883.
func TestEngineKernelNotOffered(t *testing.T) {
	t.Parallel()
	k, ok := engineKernelNamed("text_substring_regex")
	if !ok || k.host {
		t.Fatalf("text_substring_regex: found %v, offered %v", ok, ok && k.host)
	}
	for _, info := range EngineKernels() {
		if info.Name == "text_substring_regex" {
			t.Fatal("EngineKernels lists an unoffered kernel")
		}
	}
	b := kernelTypesBuilder(t)
	err := b.RegisterFunction(NewEngineKernelFunction("pick", []string{"text", "text"}, "text", "text_substring_regex"))
	wantCode(t, err, "0A000")
	if !strings.Contains(err.Error(), "engine kernel text_substring_regex is not offered to a registration") {
		t.Fatalf("message %q", err.Error())
	}
	wantCode(t, b.RegisterCast(NewEngineKernelCast("money", "i64", "text_regex_match", CastExplicit)), "0A000")
	db, err := CreateMemory(MemoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(context.Background(), "CREATE FUNCTION pick(text, text) RETURNS text LANGUAGE internal AS 'text_substring_regex'")
	wantCode(t, err, "0A000")
	_, err = db.Exec(context.Background(), "CREATE FUNCTION root(decimal) RETURNS decimal LANGUAGE internal AS 'decimal_root'")
	wantCode(t, err, "42883")
}

// A registration takes the kernel's facts for every fact it does not declare.
func TestEngineKernelFactsDefaultFromCatalog(t *testing.T) {
	t.Parallel()
	b := kernelTypesBuilder(t)
	for _, f := range []*HostFunction{
		NewEngineKernelFunction("m_add", []string{"money", "money"}, "money", "int64_add"),
		NewEngineKernelFunction("shout", []string{"text"}, "text", "text_upper"),
		NewEngineKernelFunction("glue", []string{"text", "text"}, "text", "text_concat"),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	env := b.Build()
	for i, name := range []string{"int64_add", "text_upper", "text_concat"} {
		hf := env.hosts.function(i)
		k, _ := engineKernelNamed(name)
		if hf.ekernel != k || hf.volatility != k.volatility || hf.traps != k.traps ||
			hf.preservesEquality != k.preservesEquality || hf.strict != k.strict || hf.cost != k.cost || hf.perByte != 0 {
			t.Fatalf("%s: entry volatility %v traps %v preserves %v strict %v cost %d perByte %d, kernel %+v",
				name, hf.volatility, hf.traps, hf.preservesEquality, hf.strict, hf.cost, hf.perByte, *k)
		}
	}
}

// A declared fact must equal the kernel's: one that differs, weaker or stronger, is 22023, as is
// any declared cost (builtin-registration.md D12 sub-question c).
func TestEngineKernelDeclaredFacts(t *testing.T) {
	t.Parallel()
	m2 := []string{"money", "money"}
	for _, c := range []struct {
		f       *HostFunction
		message string
	}{
		{NewEngineKernelFunction("f", m2, "money", "int64_add").WithTraps(false), "host function f: engine kernel int64_add has traps = true; the registration declares traps = false"},
		{NewEngineKernelFunction("f", m2, "money", "int64_add").WithPreservesEquality(true), "has preserves_equality = false; the registration declares preserves_equality = true"},
		{NewEngineKernelFunction("f", m2, "money", "int64_add").WithStrict(false), "has strict = true; the registration declares strict = false"},
		{NewEngineKernelFunction("f", m2, "money", "int64_add").WithVolatility(VolatilityStable), "host function f: engine kernel int64_add has volatility = immutable; the registration declares volatility = stable"},
		{NewEngineKernelFunction("f", m2, "money", "int64_add").WithVolatility(VolatilityVolatile), "has volatility = immutable; the registration declares volatility = volatile"},
		{NewEngineKernelFunction("f", []string{"text"}, "text", "text_upper").WithTraps(true), "engine kernel text_upper has traps = false; the registration declares traps = true"},
		{NewEngineKernelFunction("f", []string{"text"}, "text", "text_upper").WithPreservesEquality(false), "has preserves_equality = true; the registration declares preserves_equality = false"},
		{NewEngineKernelFunction("f", m2, "money", "int64_add").WithKeepsInputs(true), "has keeps_inputs = false; the registration declares keeps_inputs = true"},
		{NewEngineKernelFunction("f", []string{"text", "text"}, "text", "text_concat").WithKeepsInputs(false), "has keeps_inputs = true; the registration declares keeps_inputs = false"},
		{NewEngineKernelFunction("f", m2, "money", "int64_add").WithCost(1), "charges its own cost"},
		{NewEngineKernelFunction("f", []string{"text"}, "text", "text_upper").WithSizeCost(1), "charges its own cost"},
	} {
		b := kernelTypesBuilder(t)
		err := b.RegisterFunction(c.f)
		wantCode(t, err, "22023")
		if !strings.Contains(err.Error(), c.message) {
			t.Fatalf("message %q, want it to contain %q", err.Error(), c.message)
		}
	}
	// Restating the kernel's own facts is accepted, and the call is the built-in's: it folds and
	// backs an index.
	b := kernelTypesBuilder(t)
	for _, f := range []*HostFunction{
		NewEngineKernelFunction("i_add", m2, "money", "int64_add").WithVolatility(VolatilityImmutable).WithTraps(true).WithStrict(true).WithPreservesEquality(false).WithComponentID("test/i_add"),
		NewEngineKernelFunction("t_upper", []string{"text"}, "text", "text_upper").WithTraps(false).WithPreservesEquality(true),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatalf("%s: %v", f.name, err)
		}
	}
	env := b.Build()
	for i, name := range []string{"int64_add", "text_upper"} {
		hf := env.hosts.function(i)
		k, _ := engineKernelNamed(name)
		if hf.volatility != k.volatility || hf.traps != k.traps || hf.preservesEquality != k.preservesEquality || hf.strict != k.strict {
			t.Fatalf("%s: entry facts differ from the kernel's", name)
		}
	}
	s := dbExt(t, env, "CREATE TABLE t (id i64 PRIMARY KEY, a money, s text)", "INSERT INTO t VALUES (1, '$2', 'x'), (2, '$3', 'y')")
	if got := explainText(t, s, "EXPLAIN (VERBOSE, COSTS FALSE) SELECT i_add('$1', '$2')"); !strings.Contains(got, "'$3'") {
		t.Fatalf("immutable kernel call not folded: %s", got)
	}
	if _, err := queryOutcome(s, "CREATE INDEX t_i ON t (i_add(a, a))", nil); err != nil {
		t.Fatal(err)
	}
	if v := oneVal(t, s, "SELECT i_add(a, a) FROM t WHERE id = 2"); v.String() != "$6" {
		t.Fatalf("i_add: %v", v)
	}
}

// explainText is an EXPLAIN's rows, one cell per line.
func explainText(t *testing.T, s *Session, sql string) string {
	t.Helper()
	var sb strings.Builder
	for _, row := range hostRows(t, s, sql) {
		for _, v := range row {
			sb.WriteString(v.String())
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

// A call binds to the built-in's own node, with the registration on its kreg; a call naming a
// callback does not.
func TestEngineKernelBindsBuiltinNode(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		kernel string
		args   []string
		result string
		kind   rExprKind
	}{
		{"int64_add", []string{"money", "money"}, "money", reArith},
		{"int64_add", []string{"i64", "i64"}, "i64", reArith},
		{"int64_neg", []string{"money"}, "money", reNeg},
		{"int64_abs", []string{"money"}, "money", reScalarFunc},
		{"text_upper", []string{"text"}, "text", reCasing},
		{"text_concat", []string{"text", "text"}, "text", reScalarFunc},
		// Operator row kernels, offered once their rows resolve through the public path
		// (builtin-registration.md §7 step 6c item 3).
		{"float_add", []string{"f64", "f64"}, "f64", reArith},
		{"interval_add", []string{"interval", "interval"}, "interval", reArith},
		{"text_like", []string{"text", "text"}, "boolean", reLike},
	} {
		b := kernelTypesBuilder(t)
		if err := b.RegisterFunction(NewEngineKernelFunction("f", c.args, c.result, c.kernel)); err != nil {
			t.Fatal(err)
		}
		env := b.Build()
		args := make([]*rExpr, len(c.args))
		for i := range args {
			args[i] = &rExpr{kind: reColumn, index: i}
		}
		node, ty := hostCallNode(env.hosts, 0, "f", args, false)
		if node.kind != c.kind || node.kreg == nil || node.kreg.fn != 0 || node.kreg.label != "f" {
			t.Fatalf("%s: node kind %v kreg %+v", c.kernel, node.kind, node.kreg)
		}
		// interval has no scalar member: its type is its entry (builtin-registration.md §3.6 item 5),
		// the node computing at its class's carrier with no host result to bind.
		if (node.kreg.hostResult != nil) != (c.result == "money") || (ty.kind == rtHost) != (c.result == "money" || c.result == "interval") {
			t.Fatalf("%s: host result %v, type %+v", c.kernel, node.kreg.hostResult, ty)
		}
	}
}

// Overflow over a host result is the result type's own 22003; over a built-in result, the
// built-in's.
func TestEngineKernelResultRange(t *testing.T) {
	t.Parallel()
	b := kernelTypesBuilder(t)
	for _, f := range []*HostFunction{
		NewEngineKernelFunction("m_add", []string{"money", "money"}, "money", "int64_add"),
		NewEngineKernelFunction("to_cents", []string{"i64", "i64"}, "cents", "int64_add"),
		NewEngineKernelFunction("s_add", []string{"small", "small"}, "small", "int16_add"),
		NewEngineKernelFunction("s_neg", []string{"small"}, "small", "int16_neg"),
		NewEngineKernelFunction("s_abs", []string{"small"}, "small", "int16_abs"),
		NewEngineKernelFunction("i_add", []string{"i16", "i16"}, "i16", "int16_add"),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build(), "CREATE TABLE t (id i64 PRIMARY KEY, m money, x i64, p small, q i16)",
		"INSERT INTO t VALUES (1, '$9223372036854775807', 9223372036854775807, '$32767', 32767), (2, '$1', 1, '$-32768', -32768)")
	for _, c := range []struct{ sql, message string }{
		{"SELECT m_add(m, m) FROM t WHERE id = 1", "value out of range for type money"},
		{"SELECT to_cents(x, x) FROM t WHERE id = 1", "value out of range for type cents"},
		{"SELECT s_add(p, p) FROM t WHERE id = 1", "value out of range for type small"},
		{"SELECT s_neg(p) FROM t WHERE id = 2", "value out of range for type small"},
		{"SELECT s_abs(p) FROM t WHERE id = 2", "value out of range for type small"},
		{"SELECT i_add(q, q) FROM t WHERE id = 1", "value out of range for type i16"},
	} {
		_, err := queryOutcome(s, c.sql, nil)
		wantCode(t, err, "22003")
		if err.Error() != c.message && !strings.HasSuffix(err.Error(), c.message) {
			t.Fatalf("%s: %q, want %q", c.sql, err.Error(), c.message)
		}
	}
	for _, c := range []struct{ sql, want string }{
		{"SELECT m_add(m, m) FROM t WHERE id = 2", "$2"},
		{"SELECT s_add(p, '$1') FROM t WHERE id = 2", "$-32767"},
		{"SELECT s_abs(s_add(p, '$1')) FROM t WHERE id = 2", "$32767"},
		{"SELECT s_neg(s_add(p, '$1')) FROM t WHERE id = 2", "$32767"},
	} {
		if v := oneVal(t, s, c.sql); v.String() != c.want {
			t.Fatalf("%s: %v, want %s", c.sql, v, c.want)
		}
	}
}

// Kernel casts (builtin-registration.md §3.5 item 3): a function naming an engine kernel backs a
// cast, and a cast names an integer conversion kernel directly with no function. Each runs as the
// kernel's built-in node, on one value and element-wise, with the result type's own range error.
func TestEngineKernelCasts(t *testing.T) {
	t.Parallel()
	b := kernelTypesBuilder(t)
	if err := b.RegisterFunction(NewEngineKernelFunction("m_abs", []string{"money"}, "cents", "int64_abs")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*HostCast{
		NewHostCast("money", "cents", "m_abs", CastExplicit),
		NewEngineKernelCast("small", "money", "int16_to_int64", CastImplicit).WithCost(2),
		NewEngineKernelCast("money", "small", "int64_to_int16", CastAssignment),
		NewEngineKernelCast("i32", "small", "int32_to_int16", CastExplicit),
	} {
		if err := b.RegisterCast(c); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build(), "CREATE TABLE t (id i64 PRIMARY KEY, m money, p small)",
		"INSERT INTO t VALUES (1, '$-5', '$7'), (2, '$40000', '$-3')")
	for _, c := range []struct{ sql, want string }{
		{"SELECT CAST(m AS cents) FROM t WHERE id = 1", "$5"},
		{"SELECT p::money FROM t WHERE id = 1", "$7"},
		{"SELECT CAST(12::i32 AS small)", "$12"},
		{"SELECT CAST('{$1,NULL,$-2}'::small[] AS money[])", "{$1,NULL,$-2}"},
		{"SELECT count(*) FROM t WHERE m = p", "0"},
	} {
		if v := oneVal(t, s, c.sql); v.String() != c.want {
			t.Fatalf("%s: %v, want %s", c.sql, v, c.want)
		}
	}
	for _, c := range []struct{ sql, message string }{
		{"SELECT m::small FROM t WHERE id = 2", "value out of range for type small"},
		{"SELECT CAST(40000::i32 AS small)", "value out of range for type small"},
	} {
		_, err := queryOutcome(s, c.sql, nil)
		wantCode(t, err, "22003")
		if !strings.HasSuffix(err.Error(), c.message) {
			t.Fatalf("%s: %q, want %q", c.sql, err.Error(), c.message)
		}
	}
	// The kernel cast's entry is no SQL-callable function.
	_, err := queryOutcome(s, `SELECT ""(p) FROM t`, nil)
	if err == nil {
		t.Fatal(`""(p): want an error`)
	}
}

// RegisterCast's errors (builtin-registration.md D1, D9, §3.5): ownership (42501, before the same-type
// check), a coercion cost on a non-implicit cast or below 1 (22023), an unknown kernel (42883), a
// kernel whose contract does not admit the pair (22023), and a duplicate pair (42710).
func TestRegisterCastErrors(t *testing.T) {
	t.Parallel()
	b := kernelTypesBuilder(t)
	if err := b.RegisterFunction(NewHostFunction("i_to_d", []string{"i32"}, "decimal", func(_ *HostContext, a []Value) (Value, error) { return DecimalValue(Decimal{}), nil })); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterCast(NewEngineKernelCast("small", "money", "int16_to_int64", CastImplicit)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		cast *HostCast
		want string
	}{
		{NewHostCast("i32", "decimal", "i_to_d", CastExplicit), "42501"},
		{NewHostCast("boolean", "numeric", "i_to_d", CastAssignment), "42501"},
		{NewEngineKernelCast("i32", "i64", "int32_to_int64", CastImplicit), "42501"},
		{NewHostCast("i32", "i32", "nosuch", CastExplicit), "42501"},
		{NewHostCast("nosuch", "money", "f", CastExplicit), "42704"},
		{NewHostCast("money", "money", "f", CastExplicit), "42P17"},
		{NewEngineKernelCast("money", "small", "int64_to_int16", CastExplicit).WithCost(1), "22023"},
		{NewEngineKernelCast("small", "cents", "int16_to_int64", CastImplicit).WithCost(0), "22023"},
		{NewEngineKernelCast("small", "cents", "nosuch", CastImplicit), "42883"},
		{NewEngineKernelCast("money", "cents", "int16_to_int64", CastImplicit), "22023"},
		{NewEngineKernelCast("small", "cents", "int16_add", CastImplicit), "22023"},
		{NewEngineKernelCast("small", "money", "int16_to_int64", CastExplicit), "42710"},
	} {
		wantCode(t, b.RegisterCast(c.cast), c.want)
	}
	// A refused kernel cast leaves no function entry behind.
	if n := len(b.functions); n != 2 {
		t.Fatalf("builder has %d function entries, want 2", n)
	}
}

// Every catalog operator row names its kernels (builtin-registration.md §7 step 6c item 1 (b)): a
// polymorphic row one whole-row kernel, a concrete row a kernel at each type tuple it runs at (the
// index is built with the tier, which panics on a gap); and the lookup a resolver uses picks the
// row a bare NULL operand's sibling and the call's result select.
// Every catalog window row binds a kernel at each of its call forms (builtin-registration.md §7 step
// 6c item 1 (c)), which gives the plan the window stage runs and the result type.
func TestWindowRowKernels(t *testing.T) {
	t.Parallel()
	tier := builtinTier()
	arities := map[string][]int{"none": {0}, "one": {1}, "value_n": {2}, "value_offset_default": {1, 2, 3}}
	for _, w := range tier.windows {
		want := arities[w.Args]
		if len(want) == 0 || len(w.kernels) != len(want) {
			t.Errorf("window %s (%s): %d kernels", w.Name, w.Args, len(w.kernels))
			continue
		}
		for _, n := range want {
			if wk := w.kernelAt(n); !wk.kernel.window || wk.kernel.frameSensitive != w.FrameSensitive {
				t.Errorf("window %s/%d: kernel %s is not a window kernel of the row's frame sensitivity", w.Name, n, wk.kernel.name)
			}
		}
	}
	text := resolvedType{kind: rtText}
	cases := []struct {
		name  string
		arity int
		plan  windowPlan
		res   resolvedType
	}{
		{"row_number", 0, planRowNumber, resolvedTypeOf(scalarInt64)},
		{"cume_dist", 0, planCumeDist, resolvedType{kind: rtFloat64}},
		{"ntile", 1, planNtile, resolvedTypeOf(scalarInt64)},
		{"lag", 3, planLag, text},
		{"lead", 2, planLead, text},
		{"nth_value", 2, planNthValue, text},
		{"last_value", 1, planLastValue, text},
	}
	for _, c := range cases {
		plan, res := tier.windowRows(c.name)[0].kernelAt(c.arity).bind(text)
		if plan != c.plan || !resolvedTypeEqual(res, c.res) {
			t.Errorf("%s/%d: plan %d result %s, want %d %s", c.name, c.arity, plan, rtName(res), c.plan, rtName(c.res))
		}
	}
}

// Every catalog aggregate row binds an aggregate kernel at each of its argument types
// (builtin-registration.md §7 step 6c item 1 (c), §8 item 12 (a)), which gives the accumulator plan
// and the result type: a widening sum's per width, a float row's per width, a polymorphic row's from
// its argument.
func TestAggregateRowKernels(t *testing.T) {
	t.Parallel()
	tier := builtinTier()
	for _, a := range tier.aggregates {
		if len(a.kernels) == 0 {
			t.Errorf("aggregate %s %v: no kernel", a.Name, a.ArgFamilies)
		}
		for _, k := range a.kernels {
			if !k.kernel.aggregate {
				t.Errorf("aggregate %s: kernel %s is not an aggregate kernel", a.Name, k.kernel.name)
			}
		}
	}
	row := func(name string, fams ...string) *aggregateDesc {
		for _, a := range tier.aggregates {
			if a.Name == name && slices.Equal(a.ArgFamilies, fams) {
				return a
			}
		}
		t.Fatalf("no aggregate row %s %v", name, fams)
		return nil
	}
	i16, i32, i64 := resolvedTypeOf(scalarInt16), resolvedTypeOf(scalarInt32), resolvedTypeOf(scalarInt64)
	dec, f32, f64 := resolvedType{kind: rtDecimal}, resolvedType{kind: rtFloat32}, resolvedType{kind: rtFloat64}
	text := resolvedType{kind: rtText}
	textArr := resolvedType{kind: rtArray, elem: &text}
	cases := []struct {
		row  *aggregateDesc
		arg  resolvedType
		plan aggPlan
		res  resolvedType
	}{
		{row("count_star"), resolvedType{}, planCountStar, i64},
		{row("count", "any"), text, planCount, i64},
		{row("sum", "integer"), i16, planSumInt, i64},
		{row("sum", "integer"), i32, planSumInt, i64},
		{row("sum", "integer"), i64, planSumDecimal, dec},
		{row("sum", "float"), f32, planSumFloat32, f32},
		{row("sum", "float"), f64, planSumFloat64, f64},
		{row("avg", "integer"), i16, planAvg, dec},
		{row("avg", "float"), f32, planAvgFloat32, f32},
		{row("min", "any"), text, planMin, text},
		{row("every", "boolean"), resolvedType{kind: rtBool}, planBoolAnd, resolvedType{kind: rtBool}},
		{row("bit_xor", "integer"), i32, planBitXor, i32},
		{row("string_agg", "bytea", "bytea"), byteaRT, planStringAgg, byteaRT},
		{row("variance", "decimal"), dec, planVarSamp, dec},
		{row("stddev", "float"), f32, planStddevSampFloat, f64},
		{row("regr_count", "numeric", "numeric"), i32, planRegrCount, i64},
		{row("corr", "numeric", "numeric"), dec, planCorr, f64},
		{row("array_agg", "any"), text, planArrayAgg, textArr},
		{row("array_agg", "any"), textArr, planArrayAggArray, textArr},
		{row("json_agg_strict", "any"), text, planJsonAggStrict, jsonRT},
	}
	for _, c := range cases {
		plan, res := c.row.kernelAt(c.arg).bind(c.arg)
		if plan != c.plan || !resolvedTypeEqual(res, c.res) {
			t.Errorf("%s %v at %s: plan %d result %s, want %d %s", c.row.Name, c.row.ArgFamilies, rtName(c.arg), plan, rtName(res), c.plan, rtName(c.res))
		}
	}
}

// Every hand-resolved aggregate (no [[aggregate]] row) binds the aggregate kernel of its name whose
// slots admit the call's argument types (builtin-registration.md §7 step 6c item 1 (c)): a fraction
// and its array form, a numeric and an interval key, a VARIADIC "any" hypothetical row.
func TestHandAggregateKernels(t *testing.T) {
	t.Parallel()
	tier := builtinTier()
	for _, name := range []string{
		"mode", "percentile_disc", "percentile_cont", "rank", "dense_rank", "percent_rank",
		"cume_dist", "json_object_agg", "jsonb_object_agg", "json_object_agg_unique", "jsonb_object_agg_unique",
	} {
		if len(tier.handAggregates[name]) == 0 {
			t.Errorf("hand-resolved aggregate %s: no kernel", name)
		}
	}
	if len(tier.handAggregates) != 11 {
		t.Errorf("%d hand-resolved aggregates have kernels, want 11", len(tier.handAggregates))
	}
	i32, f64 := resolvedTypeOf(scalarInt32), resolvedType{kind: rtFloat64}
	text, iv, dec := resolvedType{kind: rtText}, intervalRT, resolvedType{kind: rtDecimal}
	arr := func(e resolvedType) resolvedType { return resolvedType{kind: rtArray, elem: &e} }
	cases := []struct {
		name string
		args []resolvedType
		bind resolvedType
		plan aggPlan
		res  resolvedType
	}{
		{"mode", []resolvedType{text}, text, planMode, text},
		{"percentile_disc", []resolvedType{f64, text}, text, planPercentileDisc, text},
		{"percentile_disc", []resolvedType{arr(dec), text}, text, planPercentileDisc, arr(text)},
		{"percentile_disc", []resolvedType{f64, arr(text)}, arr(text), planPercentileDisc, arr(text)},
		{"percentile_disc", []resolvedType{arr(f64), arr(text)}, arr(text), planPercentileDisc, arr(arr(text))},
		{"percentile_cont", []resolvedType{i32, dec}, dec, planPercentileCont, f64},
		{"percentile_cont", []resolvedType{arr(f64), i32}, i32, planPercentileCont, arr(f64)},
		{"percentile_cont", []resolvedType{f64, iv}, iv, planPercentileContInterval, iv},
		{"percentile_cont", []resolvedType{arr(f64), iv}, iv, planPercentileContInterval, arr(iv)},
		{"rank", []resolvedType{i32, text, i32, text}, resolvedType{}, planHypoRank, resolvedTypeOf(scalarInt64)},
		{"cume_dist", []resolvedType{i32, i32}, resolvedType{}, planHypoCumeDist, f64},
		{"json_object_agg", []resolvedType{text, i32}, text, planJsonObjectAgg, jsonRT},
		{"jsonb_object_agg_unique", []resolvedType{text, i32}, text, planJsonbObjectAggUnique, jsonbRT},
	}
	for _, c := range cases {
		k := tier.handAggregateKernel(c.name, c.args)
		if k == nil {
			t.Errorf("%s %d args: no kernel", c.name, len(c.args))
			continue
		}
		plan, res := k.bind(c.bind)
		if plan != c.plan || !resolvedTypeEqual(res, c.res) {
			t.Errorf("%s via %s: plan %d result %s, want %d %s", c.name, k.kernel.name, plan, rtName(res), c.plan, rtName(c.res))
		}
	}
	for _, c := range []struct {
		name string
		args []resolvedType
	}{
		{"percentile_cont", []resolvedType{f64, text}},
		{"percentile_disc", []resolvedType{text, text}},
		{"mode", []resolvedType{f64, text}},
		{"rank", []resolvedType{i32, i32, i32}},
	} {
		if k := tier.handAggregateKernel(c.name, c.args); k != nil {
			t.Errorf("%s %d args: kernel %s, want none", c.name, len(c.args), k.kernel.name)
		}
	}
}

func TestOperatorRowKernels(t *testing.T) {
	t.Parallel()
	tier := builtinTier()
	for _, o := range tier.operators {
		if o.Kind == "function" {
			continue
		}
		if len(o.kernels) == 0 {
			t.Errorf("operator %s(%v) has no kernel", o.Name, o.ArgFamilies)
		}
		if isPolymorphicRow(o) && (len(o.kernels) != 1 || !o.kernels[0].whole) {
			t.Errorf("polymorphic operator %s(%v): want one whole-row kernel", o.Name, o.ArgFamilies)
		}
	}
	null := resolvedType{kind: rtNull}
	rt := resolvedTypeOf
	// The operator matcher's choice (builtin-registration.md §7 step 6c item 3), by its kernel: ""
	// for no operator, "ambiguous" for several equally good (PostgreSQL's oper_select_candidate).
	cases := []struct {
		sym  string
		a, b resolvedType
		want string
	}{
		{"+", rt(scalarInt32), rt(scalarInt32), "int32_add"},
		{"+", rt(scalarFloat32), rt(scalarFloat32), "float_add"},
		{"=", rt(scalarInt16), null, "integer_eq"},
		{"=", uuidRT, uuidRT, "uuid_eq"},
		{"-", timeRT, null, "time_sub"},
		{"+", null, timeRT, "ambiguous"},
		{"+", intervalRT, null, "interval_add"},
		{"*", intervalRT, null, "interval_mul"},
		{"*", intervalRT, rt(scalarInt32), "interval_mul"}, // the i32 factor's implicit cast to f64
		{"-", rt(scalarTimestamp), null, "timestamp_sub"},
		{"-", rt(scalarDate), null, "date_sub"},
		{"+", rt(scalarDate), null, "ambiguous"},
		{"=", null, null, "ambiguous"},
		{"+", rt(scalarBool), rt(scalarInt32), ""},
		{"+", rt(scalarInt16), rt(scalarInt64), "int64_add"}, // a per-pair operator (int28pl) runs at its pair
	}
	for _, c := range cases {
		ch, m := tier.matchBinaryOperator(c.sym, c.a, c.b)
		got := ""
		switch m {
		case operatorMatched:
			got = ch.fn.ekernel.name
		case operatorAmbiguous:
			got = "ambiguous"
		}
		if got != c.want {
			t.Errorf("%s %s %s: %q, want %q", rtName(c.a), c.sym, rtName(c.b), got, c.want)
		}
	}
	if ch, ok := tier.prefixOperatorFor("-", rt(scalarInt64)); !ok || ch.fn.ekernel.name != "int64_neg" {
		t.Errorf("- i64: %v %v, want int64_neg", ok, ch.fn)
	}
}
