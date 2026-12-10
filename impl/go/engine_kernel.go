package jed

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Engine kernels (spec/design/builtin-registration.md §2, §3.2 item 5, D2, D3; extensibility.md
// §4.2.5): code compiled into the core that a host registration names as its kernel instead of
// supplying a callback. The catalog — each kernel's name, contract and facts — is shared data
// (spec/functions/kernels.toml → kernels_gen.go); binding a kernel to the built-in node kind and
// evaluation arm that runs it is this file's, by name.
//
// A registration naming a kernel resolves to the built-in's own node (reArith for int64_add,
// reCasing for text_lower, …), so it is evaluated, charged, folded, planned, estimated and run in
// the lanes exactly as the built-in call is: it pays no callback path. What the registration adds
// rides on the node's kreg: its identity (a persisted expression's dependency, EXPLAIN's label), a
// host result type (an integer kernel over a host type of its class). Its facts are the kernel's,
// so the built-in node's own facts are the registration's (builtin-registration.md D12).

// EngineKernelSlot is one slot of an engine kernel's contract: the types an argument or the result
// of a registration naming the kernel may have. A host type meets it when its layout class is one
// of Classes; a built-in type when it is one of Types.
type EngineKernelSlot struct {
	// Classes are the layout classes ("int64", "varbytes", …) whose host types the slot admits,
	// empty when the kernel relies on a value invariant no class guarantees.
	Classes []string
	// Types are the built-in types the slot admits, by canonical name ("i64", "text").
	Types []string
}

// EngineKernelInfo describes one engine kernel, as [EngineKernels] lists it: the name a host
// function names it by ([NewEngineKernelFunction]), its contract and its facts, which a function
// naming it takes as its defaults.
type EngineKernelInfo struct {
	// Name is the kernel's public name, such as "int64_add" or "text_lower".
	Name string
	// Args holds one slot per argument; the kernel's arity is its length.
	Args []EngineKernelSlot
	// Result is the result's slot.
	Result EngineKernelSlot
	// Volatility is the kernel's own (every kernel listed today is VolatilityImmutable).
	Volatility Volatility
	// Strict reports that a NULL argument gives NULL without running the kernel.
	Strict bool
	// Traps reports that the kernel may raise an error; Errors lists the SQLSTATEs it may raise.
	Traps  bool
	Errors []string
	// PreservesEquality reports that equal arguments give equal results.
	PreservesEquality bool
	// KeepsInputs reports that, as an aggregate's transition function, the state the kernel returns
	// retains the row's arguments (charged to query memory per added row).
	KeepsInputs bool
	// Cost is the units the kernel charges to the statement's cost meter per call, before its
	// arguments; ResultByteCost the units per byte of a result it builds (0 when none).
	Cost           int64
	ResultByteCost int64
}

// EngineKernels returns every engine kernel a host function may name, in a fixed order. The names,
// contracts and facts are jed's public API: a name, once listed, is renamed or retired only as a
// compatibility change. The result is a fresh copy.
func EngineKernels() []EngineKernelInfo {
	out := make([]EngineKernelInfo, len(engineKernelRows))
	for i := range engineKernelRows {
		k := &engineKernelRows[i]
		args := make([]EngineKernelSlot, len(k.args))
		for j, s := range k.args {
			args[j] = s.info()
		}
		out[i] = EngineKernelInfo{
			Name: k.name, Args: args, Result: k.result.info(), Volatility: k.volatility, Strict: k.strict,
			Traps: k.traps, Errors: append([]string(nil), k.errors...), PreservesEquality: k.preservesEquality, KeepsInputs: k.keepsInputs,
			Cost: k.cost, ResultByteCost: k.resultByteCost,
		}
	}
	return out
}

func (s engineKernelSlot) info() EngineKernelSlot {
	classes := make([]string, len(s.classes))
	for i, c := range s.classes {
		classes[i] = layoutClasses[c].name
	}
	return EngineKernelSlot{Classes: classes, Types: append([]string(nil), s.builtins...)}
}

// describe is the slot's contract for a message: "a type of class int64", "text".
func (s engineKernelSlot) describe() string {
	var parts []string
	for _, c := range s.classes {
		parts = append(parts, "a type of class "+layoutClasses[c].name)
	}
	if len(s.classes) == 0 {
		parts = append(parts, s.builtins...)
	}
	return strings.Join(parts, " or ")
}

// admits reports whether signature type t meets the slot: a host type of one of its classes, or one
// of its built-in types.
func (s engineKernelSlot) admits(t hostSigType) bool {
	if t.isHost() {
		for _, c := range s.classes {
			if t.host.class() == c {
				return true
			}
		}
		return false
	}
	name := t.CanonicalName()
	for _, b := range s.builtins {
		if b == name {
			return true
		}
	}
	return false
}

// engineKernelNamed is the kernel catalog row named name.
func engineKernelNamed(name string) (*engineKernelRow, bool) {
	for i := range engineKernelRows {
		if engineKernelRows[i].name == name {
			return &engineKernelRows[i], true
		}
	}
	return nil, false
}

// kernelBinder builds the built-in node that runs a kernel over the resolved arguments; carrier is
// the integer scalar the result is computed and range-checked at (an integer kernel's class), and
// is unused by a kernel whose result is a built-in type of its own.
type kernelBinder func(args []*rExpr, carrier scalarType) *rExpr

// engineKernelBinders binds every kernel of kernels.toml by name. A test checks the two agree.
var engineKernelBinders = func() map[string]kernelBinder {
	arith := func(op binaryOp) kernelBinder {
		return func(a []*rExpr, carrier scalarType) *rExpr {
			return &rExpr{kind: reArith, op: op, lhs: a[0], rhs: a[1], result: carrier}
		}
	}
	scalar := func(sf scalarFunc, result scalarType) kernelBinder {
		return func(a []*rExpr, carrier scalarType) *rExpr {
			if result == scalarNone {
				result = carrier
			}
			return &rExpr{kind: reScalarFunc, sfunc: sf, sargs: a, result: result, immutableCall: true}
		}
	}
	casing := func(upper bool) kernelBinder {
		return func(a []*rExpr, _ scalarType) *rExpr {
			return &rExpr{kind: reCasing, operand: a[0], casingUpper: upper}
		}
	}
	m := map[string]kernelBinder{
		"text_lower":  casing(false),
		"text_upper":  casing(true),
		"text_length": scalar(sfLength, scalarInt32),
		"text_concat": scalar(sfTextConcat, scalarText),
		"text_btrim":  scalar(sfBtrim, scalarText),
		"text_ltrim":  scalar(sfLtrim, scalarText),
		"text_rtrim":  scalar(sfRtrim, scalarText),
		"text_substr": scalar(sfSubstr, scalarText),
	}
	for _, class := range []string{"int16", "int32", "int64"} {
		m[class+"_add"] = arith(opAdd)
		m[class+"_sub"] = arith(opSub)
		m[class+"_mul"] = arith(opMul)
		m[class+"_div"] = arith(opDiv)
		m[class+"_mod"] = arith(opMod)
		m[class+"_neg"] = func(a []*rExpr, carrier scalarType) *rExpr {
			return &rExpr{kind: reNeg, operand: a[0], result: carrier}
		}
		m[class+"_abs"] = scalar(sfAbs, scalarNone)
		for _, to := range []string{"int16", "int32", "int64"} {
			if to != class {
				// An integer conversion: a cast node at the target class's carrier, whose kernel
				// binding makes it a lane-value conversion (evalKernelIntConvert).
				m[class+"_to_"+to] = func(a []*rExpr, carrier scalarType) *rExpr {
					return &rExpr{kind: reCast, operand: a[0], result: carrier}
				}
			}
		}
	}
	return m
}()

// kernelBinding is what a host registration naming an engine kernel adds to the built-in node it
// binds to (rExpr.kreg).
type kernelBinding struct {
	// fn is the host function's id in the frozen registry: a persisted expression records it as a
	// dependency, and the index, CHECK and generation-expression rules read its declarations.
	fn int
	// label is the call's spelling — the function name, or an operator's symbol when op — which
	// EXPLAIN renders as it renders a callback's call.
	label string
	op    bool
	// hostResult is the declared result type when it is a host type: the node computes at the
	// class's carrier and binds the value to it, with the type's own out-of-range error.
	hostResult *hostTypeEntry
	// def marks the call of a database's function definition (funcdef.go): its persisted uses name
	// the definition and record no host dependency.
	def bool
	// castKernel marks the node of a cast computed directly by a kernel (NewEngineKernelCast), which
	// records no dependency.
	castKernel bool
}

// engineKernelCallNode binds a call of host function id, which names an engine kernel, to the
// built-in node that runs the kernel (hostCallNode's form for such a function).
func engineKernelCallNode(reg *hostRegistry, id int, label string, rargs []*rExpr, op bool) (*rExpr, resolvedType) {
	fn := reg.function(id)
	node := engineKernelNode(fn, id, label, rargs, op)
	return node, fn.result.resolved()
}

// engineKernelNode is the built-in node running function fn's engine kernel over rargs, bound as
// registration id (engineKernelCallNode).
func engineKernelNode(fn *hostFuncEntry, id int, label string, rargs []*rExpr, op bool) *rExpr {
	carrier := scalarNone
	if fn.result.isHost() {
		carrier = hostClassCarrier(fn.result.host.class())
	} else if fn.result.scalar.IsInteger() {
		carrier = fn.result.scalar
	}
	node := engineKernelBinders[fn.ekernel.name](rargs, carrier)
	k := &kernelBinding{fn: id, label: label, op: op, def: fn.def != nil, castKernel: fn.castKernel}
	if fn.result.isHost() {
		k.hostResult = fn.result.host
	}
	node.kreg = k
	return node
}

// callEngineKernel runs function fn's engine kernel on one row of argument values: the per-value
// call of a cast's function (an array's elements, a reconciled IN list or subquery, a set
// operation's column), whose loop has charged the kernel's cost, so the node runs on a scratch
// meter rather than charging it again.
func (fn *hostFuncEntry) callEngineKernel(ctx *HostContext, vals []Value) (Value, error) {
	cols := make([]*rExpr, len(fn.argTypes))
	for i, t := range fn.argTypes {
		cols[i] = &rExpr{kind: reColumn, index: i, result: t.scalar}
	}
	node := engineKernelNode(fn, -1, fn.ekernel.name, cols, false)
	db := ctx.db
	if db == nil {
		db = &engine{}
	}
	return node.eval(storedRow(vals), &evalEnv{exec: db, rng: ctx.rng}, db.session.scratchMeter())
}

// intResult is an integer kernel's result as the node's declared type: v itself for a built-in
// integer, else v's value bound to the host result type — whose own out-of-range error replaces
// the class carrier's (22003), as the type's class check reports it (host-types.md §2.1).
func (k *kernelBinding) intResult(v Value, err error) (Value, error) {
	if err != nil {
		var ee *EngineError
		if errors.As(err, &ee) && ee.State == NumericValueOutOfRange {
			return Value{}, k.hostResult.outOfRange()
		}
		return Value{}, err
	}
	return hostIntValueOf(k.hostResult, v.num), nil
}

// evalKernelIntConvert is an integer conversion kernel's evaluation (int16_to_int32 …, a reCast node
// bound from a registration): the source's lane value, checked against the target class's range
// (22003, the host result type's own error over one), bound to the declared result.
func (e *rExpr) evalKernelIntConvert(v Value) (Value, error) {
	n := v.num
	if !e.result.InRange(n) {
		if e.kreg.hostResult != nil {
			return e.kreg.intResult(Value{}, overflowErr(e.result))
		}
		return Value{}, overflowErr(e.result)
	}
	if e.kreg.hostResult != nil {
		return e.kreg.intResult(IntValue(n), nil)
	}
	return IntValue(n), nil
}

// kregEqual reports whether two nodes' kernel bindings are the same registration (or both absent),
// so an index expression over one host function's kernel call never matches another's.
func kregEqual(a, b *kernelBinding) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.fn == b.fn
}

// The fact bits a HostFunction records as declared (HostFunction.declared), so a registration
// naming an engine kernel takes the kernel's value for each fact it leaves undeclared.
const (
	declVolatility uint8 = 1 << iota
	declTraps
	declPreservesEquality
	declStrict
	declCost
	declSizeCost
	declKeepsInputs
)

// volatilityName is a volatility as kernels.toml spells it, for a message.
func volatilityName(v Volatility) string {
	switch v {
	case VolatilityImmutable:
		return "immutable"
	case VolatilityStable:
		return "stable"
	}
	return "volatile"
}

// resolveEngineKernel checks host function f, which names an engine kernel, against the kernel's
// contract and facts and fills entry's facts from them (builtin-registration.md D2, D3, D12): an
// unknown kernel is 42883; an arity, argument or result type the contract does not admit, a fact
// declared other than the kernel's (weaker or stronger), or a declared cost is 22023. A fact left
// undeclared is the kernel's, so the registration's facts are always exactly the kernel's.
// argTypes and result are f's resolved types.
func resolveEngineKernel(f *HostFunction, entry *hostFuncEntry) error {
	k, ok := engineKernelNamed(f.engineKernel)
	if !ok {
		return newError(UndefinedFunction, fmt.Sprintf("host function %s: engine kernel %q does not exist", f.name, f.engineKernel))
	}
	fail := func(format string, args ...any) error {
		return newError(InvalidParameterValue, fmt.Sprintf("host function %s: engine kernel %s ", f.name, k.name)+fmt.Sprintf(format, args...))
	}
	if len(entry.argTypes) != len(k.args) {
		return fail("takes %d arguments, not %d", len(k.args), len(entry.argTypes))
	}
	for i, t := range entry.argTypes {
		if !k.args[i].admits(t) {
			return fail("does not accept %s as argument %d (it takes %s)", t.CanonicalName(), i+1, k.args[i].describe())
		}
	}
	if !k.result.admits(entry.result) {
		return fail("does not return %s (it returns %s)", entry.result.CanonicalName(), k.result.describe())
	}
	if f.declared&(declCost|declSizeCost) != 0 {
		return fail("charges its own cost; a function naming it declares none")
	}
	mismatch := func(fact, kernel, declared string) error {
		return fail("has %s = %s; the registration declares %s = %s", fact, kernel, fact, declared)
	}
	if f.declared&declVolatility != 0 && f.volatility != k.volatility {
		return mismatch("volatility", volatilityName(k.volatility), volatilityName(f.volatility))
	}
	if f.declared&declTraps != 0 && f.traps != k.traps {
		return mismatch("traps", strconv.FormatBool(k.traps), strconv.FormatBool(f.traps))
	}
	if f.declared&declPreservesEquality != 0 && f.preservesEquality != k.preservesEquality {
		return mismatch("preserves_equality", strconv.FormatBool(k.preservesEquality), strconv.FormatBool(f.preservesEquality))
	}
	if f.declared&declStrict != 0 && f.strict != k.strict {
		return mismatch("strict", strconv.FormatBool(k.strict), strconv.FormatBool(f.strict))
	}
	if f.declared&declKeepsInputs != 0 && f.keepsInputs != k.keepsInputs {
		return mismatch("keeps_inputs", strconv.FormatBool(k.keepsInputs), strconv.FormatBool(f.keepsInputs))
	}
	entry.volatility, entry.traps, entry.preservesEquality, entry.strict = k.volatility, k.traps, k.preservesEquality, k.strict
	entry.keepsInputs = k.keepsInputs
	entry.cost, entry.perByte = k.cost, 0
	entry.ekernel = k
	return nil
}

// kernelArgs is a kernel-bound node's arguments in call order: an operator node's operands, a
// unary node's operand, a function node's arguments.
func kernelArgs(e *rExpr) []*rExpr {
	switch {
	case e.lhs != nil:
		return []*rExpr{e.lhs, e.rhs}
	case e.operand != nil:
		return []*rExpr{e.operand}
	}
	return e.sargs
}
