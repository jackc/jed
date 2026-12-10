package jed

// Function definitions over named kernels (builtin-registration.md D12, step D12a) on the host-API
// surface the corpus cannot express (CLAUDE.md §7): RegisterKernel's own errors, the
// allow_host_kernels envelope, a file opened without a definition's kernel or with another version
// of it, and the function entry's corruption checks. The SQL surface is in the corpus
// (ddl/create_function_jed.test, types/create_function_kernels_jed.test); the entry's bytes are the
// function_table.jed golden.

import (
	"bytes"
	"strings"
	"testing"
)

// queryJoinedInternal renders a query's rows as "v|v; v|v".
func queryJoinedInternal(t *testing.T, db dbHandle, sql string) string {
	t.Helper()
	var b strings.Builder
	for i, row := range query(t, db, sql) {
		if i > 0 {
			b.WriteString("; ")
		}
		for j, v := range row {
			if j > 0 {
				b.WriteByte('|')
			}
			b.WriteString(v.String())
		}
	}
	return b.String()
}

func negKernel(version uint32) *Kernel {
	return NewKernel("t.example/k.neg", []KernelSlot{KernelType("i64")}, KernelType("i64"),
		func(_ *HostContext, args []Value) (Value, error) {
			var n int64
			_ = args[0].Scan(&n)
			return IntValue(-n), nil
		}).WithVolatility(VolatilityImmutable).WithTraps(false).WithVersion(version)
}

func kernelEnv(t *testing.T, kernels ...*Kernel) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	for _, k := range kernels {
		if err := b.RegisterKernel(k); err != nil {
			t.Fatal(err)
		}
	}
	return b.Build()
}

// TestRegisterKernelErrors: a kernel's name is qualified by a component (22023) and unique (42710);
// its slots name known types and classes (42704); its result is no "any" and is polymorphic only
// over a polymorphic argument (42P13); its cost is non-negative and it has a callback (22023).
func TestRegisterKernelErrors(t *testing.T) {
	t.Parallel()
	id := func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }
	cases := []struct {
		what string
		k    *Kernel
		code string
	}{
		{"an unqualified name", NewKernel("neg", []KernelSlot{KernelType("i64")}, KernelType("i64"), id), "22023"},
		{"an unknown type", NewKernel("t.example/k.f", []KernelSlot{KernelType("nosuch")}, KernelType("i64"), id), "42704"},
		{"an unknown class", NewKernel("t.example/k.f", []KernelSlot{KernelClass("nosuch")}, KernelType("i64"), id), "42704"},
		{"an any result", NewKernel("t.example/k.f", []KernelSlot{KernelType("any")}, KernelType("any"), id), "42P13"},
		{"a polymorphic result over no polymorphic argument", NewKernel("t.example/k.f", []KernelSlot{KernelType("i64")}, KernelType("anyelement"), id), "42P13"},
		{"a negative cost", NewKernel("t.example/k.f", []KernelSlot{KernelType("i64")}, KernelType("i64"), id).WithCost(-1), "22023"},
		{"no callback", NewKernel("t.example/k.f", []KernelSlot{KernelType("i64")}, KernelType("i64"), nil), "22023"},
		{"a valid kernel", NewKernel("t.example/k.f", []KernelSlot{KernelEnum("a", "b")}, KernelType("text"), id), ""},
	}
	for _, c := range cases {
		err := NewEnvironmentBuilder().RegisterKernel(c.k)
		if got := errCodeOf(err); got != c.code {
			t.Errorf("%s: got %q (%v), want %q", c.what, got, err, c.code)
		}
	}
	b := NewEnvironmentBuilder()
	if err := b.RegisterKernel(negKernel(0)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterKernel(negKernel(1)); errCodeOf(err) != "42710" {
		t.Fatalf("a duplicate kernel: got %v, want 42710", err)
	}
}

// TestAllowHostKernels: binding a host kernel needs allow_host_kernels, which defaults to
// allow_ddl's value; binding one of jed's kernels needs only allow_ddl; calling a defined function
// needs neither.
func TestAllowHostKernels(t *testing.T) {
	t.Parallel()
	env := kernelEnv(t, negKernel(0))
	off := false
	db := newInMemoryWithPageSize(goldenPageSize, env)
	s := mustSession(db, SessionOptions{AllowHostKernels: &off})
	if s.AllowHostKernels() {
		t.Fatal("AllowHostKernels: want false")
	}
	if code := paramErrCode(t, s, "CREATE FUNCTION neg(i64) RETURNS i64 LANGUAGE internal AS 't.example/k.neg'"); code != "42501" {
		t.Fatalf("host kernel with allow_host_kernels off: got %s, want 42501", code)
	}
	run(t, s, "CREATE FUNCTION eneg(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'")
	s.SetAllowHostKernels(true)
	run(t, s, "CREATE FUNCTION neg(i64) RETURNS i64 LANGUAGE internal AS 't.example/k.neg'")
	s.SetAllowHostKernels(false)
	if got := queryJoinedInternal(t, s, "SELECT neg(4), eneg(5)"); got != "-4|-5" {
		t.Fatalf("calls: got %s", got)
	}
	// Unset, it follows allow_ddl.
	noDDL := false
	s2 := mustSession(db, SessionOptions{AllowDDL: &noDDL})
	if s2.AllowHostKernels() {
		t.Fatal("AllowHostKernels with allow_ddl off: want false")
	}
	if s3 := mustSession(db, SessionOptions{}); !s3.AllowHostKernels() {
		t.Fatal("AllowHostKernels by default: want true")
	}
}

// TestFunctionKernelMissingOnReopen: a file opens without a definition's kernel, or with another
// version of it; a call of that function is XX002 at the call, everything else works, and the
// definition can be dropped. With the kernel back at its version the call works again.
func TestFunctionKernelMissingOnReopen(t *testing.T) {
	t.Parallel()
	s := mustSession(newInMemoryWithPageSize(goldenPageSize, kernelEnv(t, negKernel(1))), SessionOptions{})
	run(t, s, "CREATE FUNCTION neg(i64) RETURNS i64 LANGUAGE internal AS 't.example/k.neg'")
	run(t, s, "CREATE FUNCTION eneg(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'")
	image, err := s.toImage(goldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what string
		env  *Environment
	}{
		{"no kernel", NewEnvironment()},
		{"another version", kernelEnv(t, negKernel(2))},
	} {
		e, err := loadEngine(image, c.env)
		if err != nil {
			t.Fatalf("%s: the file must open: %v", c.what, err)
		}
		if code := paramErrCode(t, e, "SELECT neg(1)"); code != "XX002" {
			t.Fatalf("%s: call: got %s, want XX002", c.what, code)
		}
		if got := queryJoinedInternal(t, e, "SELECT eneg(3)"); got != "-3" {
			t.Fatalf("%s: engine-kernel call: got %s", c.what, got)
		}
		run(t, e, "DROP FUNCTION neg")
		if code := paramErrCode(t, e, "SELECT neg(1)"); code != "42883" {
			t.Fatalf("%s: after DROP: got %s, want 42883", c.what, code)
		}
	}
	e, err := loadEngine(image, kernelEnv(t, negKernel(1)))
	if err != nil {
		t.Fatal(err)
	}
	if got := queryJoinedInternal(t, e, "SELECT neg(7)"); got != "-7" {
		t.Fatalf("with the kernel: got %s", got)
	}
}

// myAddEntry is the my_add(i64,i64) function entry body in function_table.jed (format.md *Function
// entry*): name, two unnamed i64 parameters (flags 0), result i64, returns byte 0, kernel int64_add,
// version 0.
var myAddEntry = []byte("\x00\x06my_add\x00\x02\x00\x00\x03i64\x00\x00\x03i64\x00\x03i64\x00\x00\x09int64_add\x00\x00\x00\x00")

// A corrupt function entry is XX001 at load: unknown flag bits, a body that ends early, a key that is
// not the definition's, or a type no catalog names.
func TestFunctionEntryCorruptionIsRejected(t *testing.T) {
	patched := func(patch map[int]byte) []byte {
		image := fixture(t, "function_table.jed")
		at := bytes.Index(image, myAddEntry)
		if at < 0 {
			t.Fatal("locate the my_add entry")
		}
		for offset, b := range patch {
			image[at+offset] = b
		}
		refreshGoldenPageCRC(image, at)
		return image
	}
	for _, c := range []struct {
		what  string
		patch map[int]byte
	}{
		{"an unknown parameter flag", map[int]byte{12: 0x08}},
		{"a parameter name flag with no name", map[int]byte{12: 0x02}},
		{"a parameter count past the body", map[int]byte{11: 0x09}},
		{"a key that is not the definition's", map[int]byte{4: 'x'}},
		{"an unknown parameter type", map[int]byte{15: 'x'}},
	} {
		_, err := loadEngine(patched(c.patch), goldenEnv())
		var ee *EngineError
		if err == nil || !asEngineError(err, &ee) || ee.Code() != "XX001" {
			t.Fatalf("%s: want XX001, got %v", c.what, err)
		}
	}
	e, err := loadEngine(patched(nil), goldenEnv())
	if err != nil {
		t.Fatalf("unpatched function_table.jed: %v", err)
	}
	if got := queryJoinedInternal(t, e, "SELECT my_add(1, 2), dbl(2), shout()"); got != "3|3|XY" {
		t.Fatalf("golden calls: got %s", got)
	}
}
