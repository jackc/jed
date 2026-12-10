package jed

import (
	"strings"
	"testing"
)

// Typed kernels, prepare hooks and VARIADIC "any" (builtin-registration.md §3.2 items 3–4, §3.1
// item 4; extensibility.md §4.2.8): what the corpus (types/host_typed_kernels_jed.test) cannot
// express — the registration's rejections, the TypeInfo surface itself, a prepare hook's run count,
// constants and refused context methods, and the kernel call's allocation.

// typeKernel renders each argument's type name, joined by ',', then "->" and the result type's.
func typeKernel(ctx *HostContext, _ []Value) (Value, error) {
	parts := make([]string, ctx.NumArgs())
	for i := range parts {
		parts[i] = ctx.ArgType(i).Name()
	}
	return TextValue(strings.Join(parts, ",") + "->" + ctx.ResultType().Name()), nil
}

func TestTypedKernelRegistrationErrors(t *testing.T) {
	t.Parallel()
	prep := func(*HostContext) (any, error) { return nil, nil }
	for _, c := range []struct {
		f       *HostFunction
		code    string
		message string
	}{
		{NewHostFunction("f", []string{"any"}, "any", typeKernel), "42P13", `"any"`},
		{NewHostFunction("f", []string{"any"}, "same_as_input", typeKernel).WithVariadic(), "42P13", "VARIADIC"},
		{NewHostFunction("f", []string{"any"}, "text", typeKernel).WithDefaults(IntValue(1)), "0A000", "any"},
		{NewEngineKernelFunction("f", []string{"i64", "i64"}, "i64", "int64_add").WithPrepare(prep), "22023", "prepare"},
	} {
		err := NewEnvironmentBuilder().RegisterFunction(c.f)
		wantCode(t, err, c.code)
		if !strings.Contains(err.Error(), c.message) {
			t.Fatalf("%s%v: message %q, want it to contain %q", c.f.name, c.f.argTypeNames, err.Error(), c.message)
		}
	}
	// "any" is a pseudo-type's name, which no host type may take.
	wantCode(t, NewEnvironmentBuilder().RegisterType(NewHostType("any", "x", nil, nil)), "42710")
	// A registered cast's function runs per value with no call to prepare.
	b := kernelTypesBuilder(t)
	if err := b.RegisterFunction(NewHostFunction("to_text", []string{"money"}, "text", typeKernel).WithPrepare(prep)); err != nil {
		t.Fatal(err)
	}
	wantCode(t, b.RegisterCast(NewHostCast("money", "text", "to_text", CastExplicit)), "0A000")
}

// The TypeInfo surface: kinds, names, containers and component identities, as a kernel reads them.
func TestTypeInfoDescribesCallTypes(t *testing.T) {
	t.Parallel()
	var got TypeInfo
	capture := func(ctx *HostContext, _ []Value) (Value, error) {
		got = ctx.ArgType(0)
		return TextValue(""), nil
	}
	s := dbExt(t, envWith(t,
		NewHostFunction("cap", []string{"anyelement"}, "text", capture).WithStrict(false),
	),
		"CREATE TYPE mood AS ENUM ('sad', 'ok')",
		"CREATE TYPE pt AS (x i32, tags text[])",
	)
	oneVal(t, s, "SELECT cap(ROW(1, ARRAY['a'])::pt)")
	if got.Kind() != TypeKindComposite || got.Name() != "pt" || got.NumFields() != 2 || got.ComponentID() != "" {
		t.Fatalf("composite: %v %q %d", got.Kind(), got.Name(), got.NumFields())
	}
	if got.FieldName(1) != "tags" || got.FieldType(1).Kind() != TypeKindArray || got.FieldType(1).Elem().Name() != "text" {
		t.Fatalf("composite field: %q %q", got.FieldName(1), got.FieldType(1).Name())
	}
	// A preloaded type is jed's own: its component identity is "", not the reserved component's name.
	oneVal(t, s, "SELECT cap('00000000-0000-0000-0000-000000000000'::uuid)")
	if got.Kind() != TypeKindScalar || got.Name() != "uuid" || got.ComponentID() != "" {
		t.Fatalf("uuid: %v %q component %q", got.Kind(), got.Name(), got.ComponentID())
	}
	oneVal(t, s, "SELECT cap('ok'::mood)")
	if got.Kind() != TypeKindEnum || got.NumLabels() != 2 || got.Label(0) != "sad" || got.Label(1) != "ok" {
		t.Fatalf("enum: %v %d", got.Kind(), got.NumLabels())
	}
	oneVal(t, s, "SELECT cap(i64range(1, 2))")
	if got.Kind() != TypeKindRange || got.Name() != "i64range" || got.Elem().Name() != "i64" {
		t.Fatalf("range: %v %q", got.Kind(), got.Name())
	}
	oneVal(t, s, "SELECT cap('x'::text)")
	if got.Kind() != TypeKindScalar || got.Elem().Kind() != TypeKindUnknown || got.NumFields() != 0 || got.NumLabels() != 0 {
		t.Fatalf("scalar: %v", got.Kind())
	}
	// The zero TypeInfo describes no type.
	var zero TypeInfo
	if zero.Kind() != TypeKindUnknown || zero.Name() != "unknown" || zero.Elem().Kind() != TypeKindUnknown {
		t.Fatalf("zero TypeInfo: %v %q", zero.Kind(), zero.Name())
	}
	// A concrete function's types are its declared ones; a domain is its base type.
	s2 := dbExt(t, envWith(t, NewHostFunction("ty", []string{"i32", "text[]"}, "text", typeKernel)))
	if v := oneVal(t, s2, "SELECT ty(1, ARRAY['a'])"); v.String() != "i32,text[]->text" {
		t.Fatalf("concrete function's types: %q", v.String())
	}
}

// A VARIADIC "any" kernel receives each spread argument as its own, of its own type, and the
// VARIADIC keyword's array as one argument with Variadic reporting it.
func TestVariadicAnyKernelArguments(t *testing.T) {
	t.Parallel()
	var variadic bool
	k := func(ctx *HostContext, args []Value) (Value, error) {
		variadic = ctx.Variadic()
		if len(args) != ctx.NumArgs() {
			t.Errorf("kernel received %d arguments, NumArgs %d", len(args), ctx.NumArgs())
		}
		return typeKernel(ctx, args)
	}
	s := dbExt(t, envWith(t,
		NewHostFunction("va", []string{"i64", "any"}, "text", k).WithVariadic().WithStrict(false),
		NewHostFunction("one", []string{"any", "i64"}, "text", k).WithStrict(false),
	))
	for _, c := range []struct{ sql, want string }{
		{"SELECT va(1, 'x', 2.5, true, NULL::i16)", "i64,text,decimal,boolean,i16->text"},
		{"SELECT va(1, 2)", "i64,i64->text"},
		{"SELECT va(1, VARIADIC ARRAY[1.5])", "i64,decimal[]->text"},
		// A non-variadic "any" slot, before a concrete one.
		{"SELECT one(ARRAY[true], 3)", "boolean[],i64->text"},
	} {
		if v := oneVal(t, s, c.sql); v.String() != c.want {
			t.Fatalf("%s: %q, want %q", c.sql, v.String(), c.want)
		}
		if want := strings.Contains(c.sql, "VARIADIC"); variadic != want {
			t.Fatalf("%s: Variadic %v", c.sql, variadic)
		}
	}
	// A typed bind parameter keeps its type; an untyped one stays undetermined.
	if out, err := queryOutcome(s, "SELECT va(1, $1::i32)", []Value{IntValue(4)}); err != nil || out.Rows[0][0].String() != "i64,i32->text" {
		t.Fatalf("typed parameter: %v %v", out.Rows, err)
	}
	_, err := queryOutcome(s, "SELECT va(1, $1)", []Value{IntValue(4)})
	wantCode(t, err, "42P18")
	// same_as_input returns a non-variadic "any" argument's own type.
	s2 := dbExt(t, envWith(t, NewHostFunction("echo", []string{"any"}, "same_as_input",
		func(_ *HostContext, a []Value) (Value, error) { return a[0], nil })))
	if v := oneVal(t, s2, "SELECT echo(ARRAY[2, 3])"); v.String() != "{2,3}" {
		t.Fatalf("echo: %q", v.String())
	}
}

// A prepare hook runs once per statement execution — never shared through the plan cache, so a
// prepared statement runs it on every execution — with the call's constant arguments, a column or
// bind parameter absent.
func TestPrepareHookRunsOncePerExecution(t *testing.T) {
	t.Parallel()
	runs := 0
	var consts []string
	prep := func(ctx *HostContext) (any, error) {
		runs++
		consts = consts[:0]
		for i := 0; i < ctx.NumArgs(); i++ {
			if v, ok := ctx.ConstArg(i); ok {
				consts = append(consts, v.String())
			} else {
				consts = append(consts, "?")
			}
		}
		return strings.Join(consts, "/"), nil
	}
	kernel := func(ctx *HostContext, _ []Value) (Value, error) {
		if _, ok := ctx.ConstArg(0); ok {
			t.Error("ConstArg reported a constant in a kernel call")
		}
		return TextValue(ctx.Prepared().(string)), nil
	}
	s := dbExt(t, envWith(t,
		NewHostFunction("pf", []string{"text", "i32", "i64"}, "text", kernel).WithDefaults(IntValue(9)).WithPrepare(prep),
	),
		"CREATE TABLE t (id i32 PRIMARY KEY)",
		"INSERT INTO t VALUES (1), (2), (3)",
	)
	rows := hostRows(t, s, "SELECT pf('a'::text, id) FROM t")
	if runs != 1 || len(rows) != 3 || rows[2][0].String() != "a/?/9" {
		t.Fatalf("runs %d, rows %v", runs, rows)
	}
	// The constant is converted to the parameter's type: an i64 literal into the i32 slot.
	if out, err := queryOutcome(s, "SELECT pf($1, 7)", []Value{TextValue("p")}); err != nil || out.Rows[0][0].String() != "?/7/9" || runs != 2 {
		t.Fatalf("bind parameter and literal: %v %v, runs %d", out.Rows, err, runs)
	}
	p, err := s.Prepare("SELECT pf('b', id) FROM t WHERE id = 1")
	if err != nil {
		t.Fatal(err)
	}
	before := runs
	for i := 0; i < 2; i++ {
		if _, err := prepOutcome(s, p, nil); err != nil {
			t.Fatal(err)
		}
	}
	if runs-before < 2 {
		t.Fatalf("a prepared statement's two executions ran the prepare %d times", runs-before)
	}
}

// A prepare hook's error is raised where execution first reaches the call, and its charge reaches
// the statement there: once, however many rows the call sees, and not at all when no row does.
func TestPrepareHookChargeAndError(t *testing.T) {
	t.Parallel()
	prep := func(ctx *HostContext) (any, error) {
		v, ok := ctx.ConstArg(0)
		if !ok {
			return nil, nil
		}
		if err := ctx.Charge(50); err != nil {
			return nil, err
		}
		if v.String() == "bad" {
			return nil, newError(InvalidParameterValue, "bad constant")
		}
		return nil, nil
	}
	kernel := func(*HostContext, []Value) (Value, error) { return BoolValue(true), nil }
	db, err := CreateMemory(MemoryOptions{Environment: envWith(t,
		NewHostFunction("pc", []string{"text", "i32"}, "boolean", kernel).WithPrepare(prep),
		NewHostFunction("pn", []string{"text", "i32"}, "boolean", kernel),
	)})
	if err != nil {
		t.Fatal(err)
	}
	s := mustSession(db, SessionOptions{})
	for _, q := range []string{"CREATE TABLE t (id i32 PRIMARY KEY)", "INSERT INTO t VALUES (1), (2), (3)"} {
		if _, err := queryOutcome(s, q, nil); err != nil {
			t.Fatal(err)
		}
	}
	cost := func(sql string) int64 {
		out, err := queryOutcome(s, sql, nil)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return out.Cost
	}
	base := cost("SELECT pn('k', id) FROM t")
	if got := cost("SELECT pc('k', id) FROM t"); got != base+50 {
		t.Fatalf("prepared call cost %d, want %d", got, base+50)
	}
	if got := cost("SELECT pc('bad', id) FROM t WHERE id > 5"); got >= base+50 {
		t.Fatalf("a call no row reaches charged its prepare: %d", got)
	}
	_, err = queryOutcome(s, "SELECT pc('bad', id) FROM t", nil)
	wantCode(t, err, "22023")
	// The charge trips the statement's ceiling where it reaches the statement.
	limited := mustSession(db, SessionOptions{MaxCost: 20})
	_, err = queryOutcome(limited, "SELECT pc('k', id) FROM t", nil)
	wantCode(t, err, "54P01")
}

// A prepare hook reads types, constants, the collation and the time zone; reserving memory, reading
// the transaction time or drawing entropy would happen at resolve, and is refused (0A000) as the
// call's error.
func TestPrepareHookRefusedContextMethods(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		use  func(*HostContext) error
	}{
		{"reserve", func(ctx *HostContext) error { return ctx.ReserveScalar(8) }},
		{"clock", func(ctx *HostContext) error { _, err := ctx.TransactionTime(); return err }},
		{"random", func(ctx *HostContext) error { return ctx.RandomFill(make([]byte, 4)) }},
	} {
		use := c.use
		prep := func(ctx *HostContext) (any, error) { _ = use(ctx); return nil, nil }
		kernel := func(*HostContext, []Value) (Value, error) { return BoolValue(true), nil }
		s := dbExt(t, envWith(t, NewHostFunction("rf", []string{"i64"}, "boolean", kernel).
			WithVolatility(VolatilityVolatile).WithPrepare(prep)))
		_, err := queryOutcome(s, "SELECT rf(1)", nil)
		wantCode(t, err, "0A000")
	}
}

// Reading the call's types and prepared state adds no allocation to a kernel call.
func TestTypedKernelCallAllocatesNothing(t *testing.T) {
	e := envWith(t, NewHostFunction("ak", []string{"i64"}, "i64", func(ctx *HostContext, a []Value) (Value, error) {
		if ctx.ArgType(0).Name() != "i64" || ctx.ResultType().Kind() != TypeKindScalar || ctx.Prepared() != "s" {
			t.Error("unexpected call description")
		}
		return a[0], nil
	}).WithVolatility(VolatilityImmutable))
	hf := e.hosts.function(0)
	info := &hostCallInfo{args: hf.static.args, result: hf.static.result, prep: &hostPrepared{state: "s"}}
	m := newMeter()
	var sc hostCallScratch
	args := []Value{IntValue(7)}
	call := func() {
		sc.ctx.bindFunc(hf, nil, nil, m, nil, info, false)
		if _, err := hf.callOneIn(&sc.ctx, &sc, args, hf.argTypes); err != nil {
			t.Fatal(err)
		}
	}
	call()
	if allocs := testing.AllocsPerRun(200, call); allocs != 0 {
		t.Fatalf("typed kernel call allocated %v times", allocs)
	}
}
