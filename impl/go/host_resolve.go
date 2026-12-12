package jed

import (
	"fmt"
	"slices"
	"strings"
)

// Host-call matching over host types (spec/design/host-types.md §6.2) and host-operator resolution
// (spec/design/extensibility.md §4.2.2).

// hostRegistryOf is the statement's frozen host registry (nil without a session).
func hostRegistryOf(s *scope) *hostRegistry {
	if s == nil || s.catalog == nil {
		return nil
	}
	if s.bindings != nil {
		return s.bindings
	}
	return s.catalog.hostRegistry()
}

// hostRegistry is the handle's frozen host registry (nil without an environment) — what the
// syntactic aggregate checks consult for host aggregates (isAggregateCall).
func (db *engine) hostRegistry() *hostRegistry {
	if db == nil || db.session.env == nil {
		return nil
	}
	// The database's function definitions follow the preloaded functions (funcdef.go).
	return db.readSnap().funcRegistry(db.session.env.hosts)
}

// hostCallNode builds the call node of host function id: a function call named label, or (op) a
// host operator spelled label. A function naming an engine kernel binds to the kernel's built-in
// node (engineKernelCallNode).
func hostCallNode(reg *hostRegistry, id int, label string, rargs []*rExpr, op bool) (*rExpr, resolvedType) {
	fn := reg.function(id)
	if fn.ekernel != nil {
		// A function naming an engine kernel is the built-in node that runs the kernel.
		return engineKernelCallNode(reg, id, label, rargs, op)
	}
	if fn.generic() {
		// A generic function matched exactly has only concrete scalar argument slots, so its rule
		// is a fixed (container) type or the type of one of them (extensibility.md §4.2.6).
		var result resolvedType
		if fn.rule.kind == resultSameAs {
			result = fn.argTypes[fn.rule.arg].resolved()
		} else {
			result, _ = genericResult(fn, genericBinding{}, nil)
		}
		args := make([]resolvedType, len(fn.argTypes))
		for i, t := range fn.argTypes {
			args[i] = t.resolved()
		}
		return genericHostCallNode(reg, id, label, rargs, fn.argTypes, args, result)
	}
	node := &rExpr{
		kind: reHostFunc, index: id, cText: label, sargs: rargs, result: fn.result.scalar, hostOp: op, hostArgs: fn.argTypes,
		hostVolatile: fn.volatility == VolatilityVolatile, trap: hostTrapClass(fn), hostCost: fn.cost, hostInfo: fn.static, hostFn: fn,
	}
	if op {
		node.hostOperator = reg.operatorOf(label, id)
	}
	return node, fn.result.resolved()
}

// genericHostCallNode builds the call node of generic host function id (extensibility.md §4.2.6) for
// one call: argSigs are the per-call types its arguments convert to, argTypes the types its kernel
// receives them as (HostContext.ArgType), and result the type its rule decided, which the kernel's
// result is checked against.
func genericHostCallNode(reg *hostRegistry, id int, label string, rargs []*rExpr, argSigs []hostSigType, argTypes []resolvedType, result resolvedType) (*rExpr, resolvedType) {
	fn := reg.function(id)
	if fn.ekernel != nil {
		// A generic function naming an engine kernel (family slots, builtin-registration.md §7 step
		// 6c item 3) is the built-in node running the kernel at the call's types.
		sig, _ := sigOfResolved(result)
		return engineKernelNode(fn, id, label, rargs, argTypes, sig, false), result
	}
	scalar := scalarNone
	if sig, ok := sigOfResolved(result); ok && sig.host == nil {
		scalar = sig.scalar
	}
	res := result
	node := &rExpr{
		kind: reHostFunc, index: id, cText: label, sargs: rargs, result: scalar, hostArgs: argSigs, hostRes: &res,
		hostVolatile: fn.volatility == VolatilityVolatile, trap: hostTrapClass(fn), hostCost: fn.cost,
		hostInfo: callInfoOf(argTypes, result), hostFn: fn,
	}
	return node, result
}

// noteViewCall records the selected catalog signature before a kernel can erase it from the
// plan. An operator depends on its implementation separately. Nested view traces are suspended.
func noteViewCall(s *scope, params *paramTypes, reg *hostRegistry, id int, name string, op bool) {
	if params == nil || params.viewCalls == nil || !s.catalog.viewTracing() {
		return
	}
	if op {
		if o := reg.operatorOf(name, id); o != nil && o.def != nil {
			params.viewCalls = append(params.viewCalls, "operator "+o.def.key())
		}
	} else if d := reg.function(id).def; d != nil {
		params.viewCalls = append(params.viewCalls, "function "+d.key())
	}
}

// noteHostCall records, on the statement being resolved, what a call of host function id implies
// for a lane attempt: a volatile function's effect cannot be taken back by a discarded attempt, so
// a subquery body that calls one is not attempt-safe (cost.md §6.1); a non-volatile one is, as a
// non-volatile built-in is (builtin-registration.md §3.3 item 4).
func noteHostCall(params *paramTypes, reg *hostRegistry, id int) {
	if params == nil {
		return
	}
	fn := reg.function(id)
	if fn.volatility == VolatilityVolatile {
		params.attemptUnsafe = true
	}
	if fn.def != nil && fn.volatility != VolatilityImmutable {
		// A database's function is a built-in's peer: one not immutable keeps its call out of an
		// index or generation expression by PostgreSQL's rule (42P17), where a preloaded host
		// function's own rule speaks (collectHostDeps).
		params.nonimmutable = true
	}
}

// hostCastNode wraps arg in the registered cast's function call, which is strict whatever the
// function declares (HostFunction.WithStrict).
func hostCastNode(reg *hostRegistry, c *hostCastEntry, arg *rExpr) *rExpr {
	if c.dstRT != nil {
		fn := reg.function(c.fn)
		n, _ := genericHostCallNode(reg, c.fn, fn.name, []*rExpr{arg}, fn.argTypes, []resolvedType{*c.srcRT}, *c.dstRT)
		n.hostCast = true
		return n
	}
	label := reg.function(c.fn).name
	if f := reg.function(c.fn); f.castKernel {
		label = f.ekernel.name
	}
	n, _ := hostCallNode(reg, c.fn, label, []*rExpr{arg}, false)
	n.hostCast = true
	return n
}

// hostStrict reports whether host call node e returns NULL for a NULL argument without calling
// function hf: a strict function, or a registered cast's call.
func (e *rExpr) hostStrict(hf *hostFuncEntry) bool { return hf.strict || e.hostCast }

// completeHostCall finishes host call node r of a call or operator whose arguments are args as
// written: its input collation, then its prepare hook (host_prepare.go), which may read it.
func completeHostCall(s *scope, params *paramTypes, r *rExpr, args []*exprNode) error {
	if err := noteHostInputCollation(s, r, args); err != nil {
		return err
	}
	prepareHostCall(s, params, r)
	return nil
}

// noteHostInputCollation records host call node r's input collation (HostContext.Collation): the
// derivation its collatable arguments combine to, as a built-in call's (collation.md §1). An explicit
// conflict is the derivation's own error; two implicit collations are recorded indeterminate, an
// error only when the kernel reads it (PostgreSQL's rule for a function's input collation).
func noteHostInputCollation(s *scope, r *rExpr, args []*exprNode) error {
	if r == nil || r.kind != reHostFunc {
		return nil
	}
	sigs := r.hostArgs
	if r.hostCallSigs != nil {
		sigs = r.hostCallSigs
	}
	if len(args) != len(sigs) {
		return nil
	}
	coll, err := hostInputCollation(s, sigs, args)
	r.hostColl = coll
	return err
}

// hostInputCollation is the input collation a host call's collatable arguments (of types sigs)
// derive, nil when none is collatable (noteHostInputCollation; a host aggregate's call too).
func hostInputCollation(s *scope, sigs []hostSigType, args []*exprNode) (*hostInputColl, error) {
	collatable := false
	d := deriv{}
	for i := range args {
		if !sigs[i].collatable() {
			continue
		}
		collatable = true
		ad, err := deriveCollation(s, *args[i])
		if err != nil {
			return nil, err
		}
		if d, err = combineDeriv(d, ad); err != nil {
			return nil, err
		}
	}
	if !collatable {
		return nil, nil
	}
	switch d.kind {
	case derivIndeterminate, derivConflicted:
		return &hostInputColl{indeterminate: true}, nil
	case derivImplicit, derivExplicit:
		return &hostInputColl{name: d.name}, nil
	}
	return &hostInputColl{name: "C"}, nil
}

// hostExactMatch is the first host candidate whose declared types equal the argument types exactly.
func hostExactMatch(reg *hostRegistry, ids []int, tys []resolvedType) (int, bool) {
	return hostExactSigMatch(func(id int) []hostSigType { return reg.function(id).argTypes }, ids, tys)
}

// hostExactSigMatch is hostExactMatch over candidates whose argument types sigOf reads (a host
// function's or a host aggregate's).
func hostExactSigMatch(sigOf hostSigsOf, ids []int, tys []resolvedType) (int, bool) {
	if len(ids) == 0 {
		return 0, false
	}
	var buf [8]hostSigType
	sigs := buf[:0]
	for _, t := range tys {
		sig, ok := sigOfResolved(t)
		if !ok {
			return 0, false
		}
		sigs = append(sigs, sig)
	}
	for _, id := range ids {
		if sameSig(sigOf(id), sigs) {
			return id, true
		}
	}
	return 0, false
}

// hostLiteralConst reads a bare string literal as a host type's input (a host-type constant), in
// scope s's session (parseHostIn). A scalarless inline built-in's value (json's) is the constant of
// its inline kind; a literal naming the transaction clock (date's 'today') is its STABLE clock node
// (hostClockLiteral).
func hostLiteralConst(s *scope, e *hostTypeEntry, arg exprNode, params *paramTypes) (*rExpr, error) {
	if node, ok := hostClockLiteral(e, arg.Literal.Str, params); ok {
		return node, nil
	}
	iz := sessionZone(s, e)
	v, err := parseHostIn(e, arg.Literal.Str, iz)
	if err != nil {
		return nil, positionError(err, exprLocation(arg))
	}
	noteSessionZone(params, iz)
	if v.kind != ValHost {
		return valueToRExpr(v), nil
	}
	return &rExpr{kind: reConstHost, cHost: v}, nil
}

// hostConstNode is the constant node of a typed literal, a sibling's literal or a composite
// literal's field a host type's input read: its value held as read (reConstHost), but a jsonpath's,
// which is the compiled path's constant (reConstJsonPath) every path argument reads, and a date's, a
// time's or an interval's, its own constant (reConstDate, reConstTime, reConstInterval) as its
// scalar's was.
func hostConstNode(v Value) *rExpr {
	if v.kind == ValJSONPath || v.kind == ValTime || v.kind == ValInterval || v.kind == ValDate || v.kind == ValTimestamp ||
		v.kind == ValTimestamptz {
		return valueToRExpr(v)
	}
	return &rExpr{kind: reConstHost, cHost: v}
}

// hostClockLiteral is the node of a literal of e that names the transaction clock (its codec's
// clockLiteral: date's 'today', 'now', 'tomorrow', 'yesterday', date.md §6) — the STABLE reDateClock
// node, computed at evaluation and never folded, which flags the plan non-immutable (42P17 in an
// index expression) — or the constant of 'epoch'; ok=false for any other literal or type.
func hostClockLiteral(e *hostTypeEntry, text string, params *paramTypes) (*rExpr, bool) {
	if e.clockLiteral == nil {
		return nil, false
	}
	off, epoch, ok := e.clockLiteral(text)
	if !ok {
		return nil, false
	}
	if epoch {
		return &rExpr{kind: reConstDate, cInt: 0}, true
	}
	if params != nil {
		params.nonimmutable = true
	}
	return &rExpr{kind: reDateClock, cInt: int64(off)}, true
}

// izProp is the casing table of input zone iz, nil (the ASCII table) for none.
func izProp(iz *inputZone) *propertyTable {
	if iz == nil {
		return nil
	}
	return iz.prop
}

// resolveAdopting resolves e with t as its context, a slot's or a sibling's: a scalar's is resolve's
// hint; for a type with no scalar member (json, builtin-registration.md §3.6 item 5) an
// unknown-typed operand adopts the type as the host path adopts it — a bare string literal read by
// its input, a bare $N typed as it — and any other operand resolves with no context.
func resolveAdopting(s *scope, e exprNode, t hostSigType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if t.host == nil {
		st := t.scalar
		return resolve(s, e, &st, ag, params)
	}
	switch {
	case isBareStringLiteral(&e):
		node, err := hostLiteralConst(s, t.host, e, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return node, t.resolved(), nil
	case e.Kind == exprParam:
		var r *rExpr
		rt, err := adoptUnknownArg(s, e, t.colType(), &r, params)
		return r, rt, err
	}
	return resolve(s, e, nil, ag, params)
}

// adoptHostSlot types an unknown-typed argument (a bare string literal when literal, else a bare
// $N or NULL) as slot.
func adoptHostSlot(s *scope, arg exprNode, literal bool, slot hostSigType, r **rExpr, ag *aggCtx, params *paramTypes) (resolvedType, error) {
	if literal {
		if slot.host != nil {
			node, err := hostLiteralConst(s, slot.host, arg, params)
			if err != nil {
				return resolvedType{}, err
			}
			*r = node
			return slot.resolved(), nil
		}
		st := slot.scalar
		node, t, err := resolve(s, arg, &st, ag, params)
		if err != nil {
			return resolvedType{}, err
		}
		*r = node
		return t, nil
	}
	return adoptUnknownArg(s, arg, slot.colType(), r, params)
}

// resolveHostOperator resolves `lhs SYMBOL rhs` against the host operators registered for the
// symbol, as host functions are matched (extensibility.md §4.2.2 step 2). ok=false when none
// matches.
func resolveHostOperator(s *scope, sym string, lhs, rhs exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	r, t, ok, err := resolveHostOperatorCall(s, sym, lhs, rhs, ag, params)
	if ok && err == nil {
		err = noteHostInputCollation(s, r, []*exprNode{&lhs, &rhs})
	}
	return r, t, ok, err
}

// resolveHostOperatorCall is resolveHostOperator before the call's input collation is recorded.
func resolveHostOperatorCall(s *scope, sym string, lhs, rhs exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	reg := hostRegistryOf(s)
	ops := reg.operatorsFor(sym)
	if len(ops) == 0 {
		return nil, resolvedType{}, false, nil
	}
	var ids []int
	for _, o := range ops {
		ids = append(ids, o.fn)
	}
	forms := operatorForms(reg, ops)
	fc := &funcCallExpr{Name: sym, Args: []*exprNode{&lhs, &rhs}}
	rargs := make([]*rExpr, 2)
	tys := make([]resolvedType, 2)
	for i, a := range fc.Args {
		r, t, err := resolveArg(s, *a, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, false, err
		}
		rargs[i], tys[i] = r, t
	}
	// An infix host predicate needs a host operand as written, before
	// adopting unknown literals or inserting implicit casts (D8).
	if slices.Contains(hostPredicateOperators, sym) && !isHostRegistered(tys[0]) && !isHostRegistered(tys[1]) {
		return nil, resolvedType{}, false, nil
	}
	params.operatorCost = 0
	if id, ok := hostExactMatch(reg, ids, tys); ok {
		noteHostCall(params, reg, id)
		noteViewCall(s, params, reg, id, sym, true)
		if err := coerceDomainArgs(s, reg.function(id), rargs, params); err != nil {
			return nil, resolvedType{}, false, err
		}
		r, t := hostCallNode(reg, id, sym, rargs, true)
		return r, t, true, completeHostCall(s, params, r, fc.Args)
	}
	// PostgreSQL's operator rule: an unknown-typed operand (a bare string literal, NULL or $N) is
	// first assumed to have the other operand's type, and an exact match on that wins before any
	// implicit coercion is considered — PostgreSQL's exact-match step (host-types.md §6.2).
	literals := bareStringLiterals(fc.Args)
	for i := 0; i < 2; i++ {
		lit := literals != nil && literals[i]
		if !lit && tys[i].kind != rtNull {
			continue
		}
		known, ok := sigOfResolved(tys[1-i])
		if !ok || (literals != nil && literals[1-i]) || tys[1-i].kind == rtNull {
			continue
		}
		for _, id := range ids {
			if !sameSig(reg.function(id).argTypes, []hostSigType{known, known}) {
				continue
			}
			t, err := adoptHostSlot(s, *fc.Args[i], lit, known, &rargs[i], ag, params)
			if err != nil {
				return nil, resolvedType{}, false, err
			}
			tys[i] = t
			noteHostCall(params, reg, id)
			noteViewCall(s, params, reg, id, sym, true)
			if err := coerceDomainArgs(s, reg.function(id), rargs, params); err != nil {
				return nil, resolvedType{}, false, err
			}
			r, rt := hostCallNode(reg, id, sym, rargs, true)
			return r, rt, true, completeHostCall(s, params, r, fc.Args)
		}
	}
	if r, t, ok, err := resolveCoercedCallWith(s, fc, forms, true, rargs, tys, ag, params); err != nil || ok {
		return r, t, ok, err
	}
	if literals != nil {
		r, t, ok, err := resolveHostLiteralCall(s, fc, forms, rargs, tys, literals, true, ag, params)
		// The unknown-argument pass: no cost to rank (operatorUnknownPass).
		params.operatorCost = operatorUnknownPass
		return r, t, ok, err
	}
	return nil, resolvedType{}, false, nil
}

// operatorUnknownPass is paramTypes.operatorCost for an operator the unknown-argument pass chose,
// which ranks by tier alone (builtin-registration.md D1 item 3).
const operatorUnknownPass = -1

// resolveHostPrefixOperator resolves a prefix operator over a database's prefix operators of sym
// (CREATE OPERATOR without LEFTARG, builtin-registration.md D12 item 7) as a one-argument call of
// their functions: an exact match, then implicit coercion, then an unknown-typed operand's adoption
// (PostgreSQL's oper_select_candidate over the prefix candidates). ok=false when none applies.
func resolveHostPrefixOperator(s *scope, sym string, operand exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	reg := hostRegistryOf(s)
	ops := reg.prefixOperatorsFor(sym)
	var ids []int
	for _, o := range ops {
		ids = append(ids, o.fn)
	}
	forms := operatorForms(reg, ops)
	fc := &funcCallExpr{Name: sym, Args: []*exprNode{&operand}}
	r0, t0, err := resolveArg(s, operand, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, false, err
	}
	rargs, tys := []*rExpr{r0}, []resolvedType{t0}
	if id, ok := hostExactMatch(reg, ids, tys); ok {
		noteHostCall(params, reg, id)
		noteViewCall(s, params, reg, id, sym, true)
		if err := coerceDomainArgs(s, reg.function(id), rargs, params); err != nil {
			return nil, resolvedType{}, false, err
		}
		r, t := hostCallNode(reg, id, sym, rargs, true)
		return r, t, true, completeHostCall(s, params, r, fc.Args)
	}
	if r, t, ok, err := resolveCoercedCallWith(s, fc, forms, true, rargs, tys, ag, params); err != nil || ok {
		return r, t, ok, err
	}
	if literals := bareStringLiterals(fc.Args); literals != nil {
		return resolveHostLiteralCall(s, fc, forms, rargs, tys, literals, true, ag, params)
	}
	return nil, resolvedType{}, false, nil
}

// resolveBinary resolves a binary operator: the built-in resolution first, then, for an
// overloadable symbol with host operators registered, the host operators, then the built-in
// resolution over the host operands converted through their implicit casts (extensibility.md
// §4.2.2). An operand of a host type skips straight to the host operators, since the built-ins
// accept none (except `||` beside text, which they keep when no host operator matches).
func resolveBinary(s *scope, b *binaryExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if b.Op == opGeneric {
		return resolveGenericOperator(s, b.Sym, &b.Lhs, b.Rhs, ag, params)
	}
	reg := hostRegistryOf(s)
	if reg == nil || !overloadableOperator(b.Op) || len(reg.operatorsFor(binaryOpSymbol(b.Op))) == 0 {
		return resolveBuiltinBinaryStep(s, b, ag, params)
	}
	hostOperand := false
	for _, e := range []exprNode{b.Lhs, b.Rhs} {
		if isAdaptableOperand(e) {
			continue
		}
		// A probe of the operand's type: whichever path resolves the operator resolves the operand
		// again, so what the probe collected is dropped.
		m := markProbe(ag, params)
		_, t, err := resolve(s, e, nil, ag, params)
		rewindProbe(ag, params, m)
		if err != nil {
			return nil, resolvedType{}, err
		}
		// A preloaded type (bytea, uuid) is a built-in type: the built-in operators take it first.
		if isHostRegistered(t) {
			hostOperand = true
		}
	}
	// The reserved operators and the host operators of the symbol are ranked together (D1 items
	// 2–3, builtin-registration.md §7 step 6c item 3): an exact match first, the reserved one before
	// a host one; then the coercion pass's cheapest candidate, a tie going to the reserved tier;
	// then the unknown-argument pass tier by tier. Each attempt that falls through is discarded and
	// the next resolves the operands again, so what it collected is dropped first; a ranked loser
	// is resolved again only when it wins.
	sym := binaryOpSymbol(b.Op)
	m := markProbe(ag, params)
	if !hostOperand {
		// The reserved operators over the operands as written.
		r, t, err := resolveBuiltinBinary(s, b, ag, params)
		if err != nil && !isOperatorMismatch(err) {
			return r, t, err
		}
		builtinCost := builtinOperatorCost(b.Op, params)
		if err == nil && builtinCost == 0 {
			return r, t, nil
		}
		rewindProbe(ag, params, m)
		hr, ht, ok, herr := resolveHostOperator(s, sym, b.Lhs, b.Rhs, ag, params)
		hostCost := params.operatorCost
		switch {
		case err != nil && (herr != nil || ok):
			return hr, ht, herr // only the host operators take the operands
		case err != nil:
			return nil, resolvedType{}, err
		case herr == nil && ok && hostCost != operatorUnknownPass && hostCost < builtinCost:
			return hr, ht, nil // a strictly cheaper host operator (D1 item 2)
		}
		rewindProbe(ag, params, m)
		return resolveBuiltinBinary(s, b, ag, params)
	}
	// A host operand: the host operators over it as written, and the reserved operators over it
	// converted through its implicit cast (extensibility.md §4.2.2 step 3), ranked together.
	hr, ht, ok, herr := resolveHostOperator(s, sym, b.Lhs, b.Rhs, ag, params)
	if herr != nil {
		return nil, resolvedType{}, herr
	}
	hostCost := params.operatorCost
	if ok && hostCost == 0 {
		return hr, ht, nil
	}
	rewindProbe(ag, params, m)
	params.hostCastCost = 0
	r, t, err := resolveBuiltinBinaryStep(s, b, ag, params)
	builtinCost := builtinOperatorCost(b.Op, params) + params.hostCastCost
	switch {
	case !ok:
		return r, t, err
	case err != nil:
		if !isOperatorMismatch(err) {
			return nil, resolvedType{}, err
		}
	case hostCost == operatorUnknownPass || builtinCost <= hostCost:
		// The reserved tier decides an unknown-argument call first (D1 item 3), and takes a tie.
		return r, t, nil
	}
	rewindProbe(ag, params, m)
	r, t, _, err = resolveHostOperator(s, sym, b.Lhs, b.Rhs, ag, params)
	return r, t, err
}

// builtinOperatorCost is the coercion cost of the reserved operator the built-in resolution of op
// just chose (with a host operand's conversion, retryWithHostOperands): the matcher's, for the
// symbols it chooses among by cost; 0 for one an operand type alone selects (`||`, containment).
func builtinOperatorCost(op binaryOp, params *paramTypes) int {
	switch op {
	case opAdd, opSub, opMul, opDiv, opMod:
		return params.operatorCost
	}
	return 0
}

// resolveGenericOperator resolves a generic operator (grammar.md §4): `lhs SYMBOL rhs`, or the prefix
// form `SYMBOL rhs` when lhs is nil. No built-in operator uses a generic symbol, so an infix one
// resolves against the host operators registered for it (extensibility.md §4.2.2) and is otherwise
// PostgreSQL's 42883 naming the operand types; no registration names a prefix operator, so a prefix
// one is always 42883.
func resolveGenericOperator(s *scope, sym string, lhs *exprNode, rhs exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if lhs == nil {
		if reg := hostRegistryOf(s); reg != nil && len(reg.prefixOperatorsFor(sym)) > 0 {
			m := markProbe(ag, params)
			r, t, ok, err := resolveHostPrefixOperator(s, sym, rhs, ag, params)
			if err != nil || ok {
				return r, t, err
			}
			rewindProbe(ag, params, m)
		}
		_, t, err := resolve(s, rhs, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return nil, resolvedType{}, newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s", sym, rtName(t)))
	}
	if reg := hostRegistryOf(s); reg != nil && len(reg.operatorsFor(sym)) > 0 {
		m := markProbe(ag, params)
		r, t, ok, err := resolveHostOperator(s, sym, *lhs, rhs, ag, params)
		if err != nil || ok {
			return r, t, err
		}
		rewindProbe(ag, params, m)
	}
	_, lt, err := resolve(s, *lhs, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	_, rt, err := resolve(s, rhs, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	return nil, resolvedType{}, newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s %s", rtName(lt), sym, rtName(rt)))
}

// resolveBuiltinBinaryStep is the built-in resolution of a binary operator followed, when that
// declines, by extensibility.md §4.2.2's step 3 (hostOperandStep). A comparison keeps host-types.md
// §5.2's own rule.
func resolveBuiltinBinaryStep(s *scope, b *binaryExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if !overloadableOperator(b.Op) {
		r, t, err := resolveBuiltinBinary(s, b, ag, params)
		params.hostCastCost = 0
		return r, t, err
	}
	sym := binaryOpSymbol(b.Op)
	return hostOperandStep(s, b, []*exprNode{&b.Lhs, &b.Rhs},
		rowFamilies(reservedOf(s).symbolRows(sym), func(o *operatorDesc) bool { return o.Kind != "function" && o.Arity == 2 }),
		func(ops []exprNode) (*rExpr, resolvedType, error) {
			if ops == nil {
				// The operands as written: no conversion, whatever a nested operator's left.
				r, t, err := resolveBuiltinBinary(s, b, ag, params)
				params.hostCastCost = 0
				return r, t, err
			}
			return resolveBuiltinBinary(s, &binaryExpr{Op: b.Op, Lhs: ops[0], Rhs: ops[1]}, ag, params)
		}, ag, params)
}

// hostOperandStep resolves a built-in operator by resolveWith(nil), its operands as written, then,
// when that declines them (operandsDecline), by extensibility.md §4.2.2's step 3
// (retryWithHostOperands), raising the first error when that fails too. families is the family of
// each operand position (rowFamilies over the operator's catalog rows). key is the operator's AST node: its outcome is memoized per scope
// (s.hostOperandSteps), so a later resolution of the node takes the path the first took without
// resolving its operands for the other — nesting stays quadratic, not exponential.
func hostOperandStep(s *scope, key any, operands []*exprNode, families slotFamilies, resolveWith func(ops []exprNode) (*rExpr, resolvedType, error), ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if !hostRegistryOf(s).castsHostToBuiltin() {
		return resolveWith(nil)
	}
	converts, seen := s.hostOperandSteps[key]
	if seen && !converts {
		return resolveWith(nil)
	}
	if seen {
		// The operands as written declined before: step 3 directly.
		if r, t, ok := retryWithHostOperands(s, operands, families, resolveWith, ag, params); ok {
			return r, t, nil
		}
		return resolveWith(nil)
	}
	m := markProbe(ag, params)
	r, t, err := resolveWith(nil)
	if err == nil || !operandsDecline(err, operands) {
		return r, t, err
	}
	rewindProbe(ag, params, m)
	r, t, ok := retryWithHostOperands(s, operands, families, resolveWith, ag, params)
	if s.hostOperandSteps == nil {
		s.hostOperandSteps = map[any]bool{}
	}
	s.hostOperandSteps[key] = ok
	if ok {
		return r, t, nil
	}
	return nil, resolvedType{}, err
}

// operandsDecline reports whether err, from a built-in operator's resolution over operands as
// written, declines them (extensibility.md §4.2.2 step 1): an operator mismatch, or a bare string
// literal operand the other operand's type does not read (22P02) — the literal is the other
// operand's type only as written, and is read as the converted type's when step 3 converts it, as
// PostgreSQL reads an unknown literal as the operator's chosen type (host-types.md §5.2).
func operandsDecline(err error, operands []*exprNode) bool {
	if isOperatorMismatch(err) {
		return true
	}
	ee, ok := err.(*EngineError)
	if !ok || ee.State != InvalidTextRepresentation {
		return false
	}
	for _, a := range operands {
		if isStringLiteral(*a) {
			return true
		}
	}
	return false
}

// retryWithHostOperands runs a built-in operator's resolution once more (resolveWith) over its
// operands, each operand of a host-registered type written as a CAST through the registered
// implicit cast into its family (host-types.md §5.2 "A built-in operator's operand"):
// extensibility.md §4.2.2 step 3. families(pos) is the family of the operand at pos. ok=false when no operand converts or the resolution still
// fails, with what the attempt collected dropped: the caller raises its step-1 error.
func retryWithHostOperands(s *scope, operands []*exprNode, families slotFamilies, resolveWith func(ops []exprNode) (*rExpr, resolvedType, error), ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool) {
	reg := hostRegistryOf(s)
	if !reg.castsHostToBuiltin() {
		return nil, resolvedType{}, false
	}
	ops := make([]exprNode, len(operands))
	converted := false
	castCost := 0
	for i, a := range operands {
		ops[i] = *a
		if isAdaptableOperand(*a) || (a.Kind == exprLiteral && a.Literal != nil && a.Literal.Kind == literalNull) {
			continue
		}
		pr := probeHostArg(s, a, ag, params)
		if !pr.ok {
			// The operand itself fails to resolve: so would the retry.
			return nil, resolvedType{}, false
		}
		fams, known := families(i)
		c := hostFamiliesCast(reg, pr.t, fams, known)
		if c == nil {
			continue
		}
		ops[i] = exprNode{Kind: exprCast, Pos: a.Pos, Cast: &castExpr{Inner: *a, TypeName: c.target.CanonicalName(), CastPos: a.Pos}}
		converted = true
		castCost += c.cost
	}
	if !converted {
		return nil, resolvedType{}, false
	}
	m := markProbe(ag, params)
	r, t, err := resolveWith(ops)
	if err != nil {
		rewindProbe(ag, params, m)
		return nil, resolvedType{}, false
	}
	// The conversion's cost joins the operator's, for resolveBinary's ranking (D1 item 2).
	params.hostCastCost = castCost
	return r, t, true
}

// slotFamilies is the family of a built-in operator's operand or a resolver-routed function's
// argument at a position (host-types.md §5.2): the built-in families a host value there may
// convert into, or known=false for every built-in type.
type slotFamilies func(pos int) (fams []string, known bool)

// rowFamilies is the slot family read from the catalog rows of rows that keep selects
// (operatorFamilies).
func rowFamilies(rows []*operatorDesc, keep func(*operatorDesc) bool) slotFamilies {
	return func(pos int) ([]string, bool) { return operatorFamilies(rows, keep, pos) }
}

// resolveHandRoutedCall resolves a call of a resolver-routed built-in function (fc, after
// hostSlotArgs; orig is the call as parsed, the memo key) by its dedicated resolver over the
// arguments as written, then, when that declines them, by the host functions of the name
// (resolveFuncCallDispatch), then once more by the resolver with each host argument converted
// through its one implicit cast into a built-in type: host-types.md §5.2 "A resolver-routed
// function's argument" — the order of a built-in operator's steps (extensibility.md §4.2.2). Such a
// function has no catalog rows to name a family, so every built-in type is one; the first error
// stands when the retry fails too.
func resolveHandRoutedCall(s *scope, orig, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	return hostOperandStep(s, orig, fc.Args, anyBuiltinFamily,
		func(ops []exprNode) (*rExpr, resolvedType, error) {
			if ops == nil {
				return resolveFuncCallDispatch(s, fc, false, ag, params)
			}
			cp := *fc
			cp.Args = make([]*exprNode, len(ops))
			for i := range ops {
				cp.Args[i] = &ops[i]
			}
			return resolveFuncCallBuiltinFirst(s, &cp, false, ag, params)
		}, ag, params)
}

// resolveHostFunctionCall matches a call against the host functions of its name alone, as
// resolveScalarFunc matches its host half (extensibility.md §4.2): an exact signature, the
// argument-coercion pass, then the bare-string-literal retry, over the forms the call's notation
// gives them (named arguments, defaults, VARIADIC; extensibility.md §4.2.7). It serves a name a
// dedicated resolver owns once that resolver declines the call (resolveFuncCallDispatch), and a call
// only a host function can take (named notation or the VARIADIC keyword where no built-in row takes
// it). ok=false when none matches, and for `*`.
func resolveHostFunctionCall(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	if fc.Star {
		return nil, resolvedType{}, false, nil
	}
	if err := checkNamedCall(fc); err != nil {
		return nil, resolvedType{}, false, err
	}
	reg := hostRegistryOf(s)
	forms := reg.callForms(fc.Name, len(fc.Args), fc.ArgNames, fc.Variadic)
	if len(forms) == 0 {
		return nil, resolvedType{}, false, nil
	}
	rargs := make([]*rExpr, len(fc.Args))
	tys := make([]resolvedType, len(fc.Args))
	for i, a := range fc.Args {
		r, t, err := resolveArg(s, *a, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, false, err
		}
		rargs[i], tys[i] = r, t
	}
	if k, ok := hostExactSigMatch(formSigs(forms), formIndexes(forms), tys); ok {
		r, t, err := finishHostCall(s, fc, &forms[k], rargs, nil, false, params)
		return r, t, err == nil, err
	}
	if r, t, ok, err := resolveCoercedCallWith(s, fc, forms, false, rargs, tys, ag, params); err != nil || ok {
		return r, t, ok, err
	}
	if literals := bareStringLiterals(fc.Args); literals != nil {
		return resolveHostLiteralCall(s, fc, forms, rargs, tys, literals, false, ag, params)
	}
	return nil, resolvedType{}, false, nil
}

// anyBuiltinFamily is the slot family of a resolver-routed function's argument: every built-in type.
func anyBuiltinFamily(int) ([]string, bool) { return nil, false }

// setReturningFamilies is the slot family of a set-returning function's argument: the families of
// its [[set_returning]] rows at the position (a polymorphic slot taking none), or every built-in
// type when no row covers it.
func setReturningFamilies(t *reservedTier, name string) slotFamilies {
	return func(pos int) (fams []string, known bool) {
		for _, r := range t.setReturningRows(name) {
			if pos >= len(r.ArgFamilies) {
				continue
			}
			known = true
			if f := r.ArgFamilies[pos]; !polymorphicFamily(f) && !slices.Contains(fams, f) {
				fams = append(fams, f)
			}
		}
		return fams, known
	}
}

// operatorFamilies is the family of an operator's operand at position pos (host-types.md §5.2): the
// families of the slots at pos of the catalog rows of rows that keep selects, a polymorphic slot
// (anyelement, anyarray, anyrange, …) taking no conversion. known=false when the catalog has no row
// for the operator (the JSON operators): every built-in type is then its family.
func operatorFamilies(rows []*operatorDesc, keep func(*operatorDesc) bool, pos int) (fams []string, known bool) {
	for _, o := range rows {
		if !keep(o) || pos >= len(o.ArgFamilies) {
			continue
		}
		known = true
		if f := o.ArgFamilies[pos]; !polymorphicFamily(f) && !slices.Contains(fams, f) {
			fams = append(fams, f)
		}
	}
	return fams, known
}

// polymorphicFamily reports a catalog slot family that is polymorphic ("any", "anyelement",
// "anyarray", "anycompatible", "anyrange", …).
func polymorphicFamily(f string) bool { return strings.HasPrefix(f, "any") }

// hostFamiliesCast is the registered implicit cast converting a value of type t into one of the
// built-in families fams (host-types.md §5.2): the one implicit cast from t whose target is a
// member type of one of them, or, with known=false, any built-in type. nil when t is not
// host-registered, or no cast, or more than one, reaches them.
func hostFamiliesCast(reg *hostRegistry, t resolvedType, fams []string, known bool) *hostCastEntry {
	if reg == nil || !isHostRegistered(t) {
		return nil
	}
	src := hostSig(t.host)
	var found *hostCastEntry
	for i := range reg.casts {
		c := &reg.casts[i]
		if c.context != CastImplicit || !c.source.equal(src) || c.target.isHost() {
			continue
		}
		if known && !slices.ContainsFunc(fams, func(f string) bool { return slotMatches(f, c.target.resolved()) }) {
			continue
		}
		if found != nil {
			return nil
		}
		found = c
	}
	return found
}

// isOperatorMismatch reports whether a built-in resolution error says the operand types do not
// fit the operator (so a host operator may still match), not that an operand itself is wrong.
func isOperatorMismatch(err error) bool {
	ee, ok := err.(*EngineError)
	if !ok {
		return false
	}
	switch ee.State {
	case UndefinedFunction, DatatypeMismatch, AmbiguousFunction:
		return true
	}
	return false
}

// closedOperators are the comparison and pattern symbols SQL definitions may not bind
// (builtin-registration.md D8): their meaning comes from a type's equality and order, or is the
// regex / LIKE match. `~~` and its relatives are PostgreSQL's spellings of LIKE, which jed lexes as
// generic operators.
var closedOperators = []string{"=", "<>", "!=", "<", ">", "<=", ">=", "~", "~*", "!~", "!~*", "~~", "~~*", "!~~", "!~~*"}

// overloadableSymbol reports whether SQL may bind symbol (extensibility.md §4.2.2): a generic
// operator (a symbol the grammar does not rank), or a ranked symbol whose built-in meaning an
// overload extends (catalog.toml overloadable_operators) — never a closed comparison or pattern
// symbol.
func overloadableSymbol(symbol string) bool {
	if slices.Contains(closedOperators, symbol) {
		return false
	}
	return slices.Contains(overloadableOperators, symbol) || operatorToken(symbol).Kind == tokOp
}

// symbolBinaryOperator maps an overloadable symbol to its binary operator: the ranked operator it
// spells, else opGeneric.
func symbolBinaryOperator(symbol string) binaryOp {
	for op := opAdd; op < opGeneric; op++ {
		if op != opAnd && op != opOr && binaryOpSymbol(op) == symbol {
			return op
		}
	}
	return opGeneric
}

// overloadableOperator reports whether a host may bind op.
func overloadableOperator(op binaryOp) bool {
	switch op {
	case opEq, opNe, opLt, opGt, opLe, opGe, opAnd, opOr, opGeneric:
		return false
	}
	return true
}

// builtinOperatorAccepts reports whether the built-in resolution of op accepts operands of types
// left and right (extensibility.md §4.2.2: a registration it would always shadow is 42723). It runs
// the built-in resolution over two typed NULLs.
func builtinOperatorAccepts(op binaryOp, left, right hostSigType) bool {
	if op == opGeneric {
		return false // no built-in operator uses a generic symbol
	}
	if left.isHost() || right.isHost() {
		// The built-ins accept a host operand only in `||` beside text (host-types.md §3).
		if op != opConcat {
			return false
		}
		other := left
		if left.isHost() {
			other = right
		}
		return !other.isHost() && other.scalar.IsTextLike()
	}
	// A preloaded type (bytea, uuid) is named by its own name: its sig holds no scalar.
	typed := func(t hostSigType) exprNode {
		return exprNode{Kind: exprCast, Cast: &castExpr{Inner: exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalNull}}, TypeName: t.CanonicalName()}}
	}
	b := &binaryExpr{Op: op, Lhs: typed(left), Rhs: typed(right)}
	// Resolve against an empty database: the operands name built-in types only (a host type
	// returned above), so no catalog object can change the answer, but resolution reads the
	// catalog (types, enums) and needs one to read.
	_, _, err := resolveBuiltinBinary(emptyScope(newEngine()), b, nil, &paramTypes{})
	return err == nil
}

// hostOperatorText renders a host operator call for EXPLAIN.
func hostOperatorText(sym string, l, r string) string { return fmt.Sprintf("(%s %s %s)", l, sym, r) }

// resolveHostCast resolves a CAST whose target or operand is a host type (host-types.md §5):
// done=false leaves every other cast to the built-in resolution. A registered cast of the pair
// wins over the I/O casts.
func resolveHostCast(s *scope, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	// A database's cast over a catalog type (CREATE CAST, builtin-registration.md D12b).
	if r, t, done, err := resolveCatalogCast(s, e, ag, params); done {
		return r, t, true, err
	}
	reg := hostRegistryOf(s)
	c := e.Cast
	in := c.Inner
	if h := hostTypeNamed(reg, c.TypeName); h != nil {
		if h == timeHostType {
			// A cast into time is a datetime conversion (time.md §7), its typmod the codec's.
			r, t, err := resolveCastToTime(s, h, e, ag, params)
			return r, t, true, err
		}
		if h == timestampHostType {
			// A cast into timestamp (timestamp.md §3, timezones.md §9.3), its typmod the codec's.
			r, t, err := resolveCastToTimestamp(s, h, e, ag, params)
			return r, t, true, err
		}
		if h == timestamptzHostType {
			// A cast into timestamptz (timestamp.md §3, timezones.md §9.3), its typmod the codec's.
			r, t, err := resolveCastToTimestamptz(s, h, e, ag, params)
			return r, t, true, err
		}
		if h == dateHostType {
			// A cast into date (date.md §6).
			r, t, err := resolveCastToDate(s, h, e, ag, params)
			return r, t, true, err
		}
		if h == intervalHostType {
			// A cast into interval (interval.md §6), its typmod the codec's.
			r, t, err := resolveCastToInterval(s, h, e, ag, params)
			return r, t, true, err
		}
		if c.TypeMod == nil {
			return resolveCastToHost(s, reg, h, in, ag, params)
		}
		if h.preloaded() || !h.hasTypmod() {
			return nil, resolvedType{}, true, newError(FeatureNotSupported, "a type modifier is not supported for type "+h.name)
		}
		// A target written with a typmod (host-types.md §2.5): the cast, then typmod_apply under the
		// explicit rule — unless the operand already has that typmod.
		htm, err := hostTypmodIn(h, c.TypeMod)
		if err != nil {
			return nil, resolvedType{}, true, err
		}
		if h.hasTypmodInput() {
			// A type with a typmod input reads text under the typmod in place of the I/O cast and
			// typmod_apply (host-types.md §2.5, builtin-registration.md §7 step 6c item 6c).
			if node, t, ok, err := resolveTypmodInputCast(s, h, *htm, in, ag, params); ok {
				return node, t, true, err
			}
		}
		node, t, done, err := resolveCastToHost(s, reg, h, in, ag, params)
		if err != nil {
			return node, t, done, err
		}
		return hostTypmodNode(node, h, htm, deriveTypmod(s, in), false), t, done, nil
	}
	return resolveCastFromHost(s, reg, e, ag, params)
}

// resolveTypmodInputCast resolves a cast of text to host type h written with typmod tm, h having a
// typmod input (host-types.md §2.5): a string literal is read under the typmod at resolve — a
// constant, in the session when the input reads one, its consult noted — and runtime text (text or
// bpchar) is a reHostTypmod node reading it under the typmod at evaluation, STABLE when the input
// reads the session. ok is false for any other operand, which takes the I/O cast and typmod_apply.
func resolveTypmodInputCast(s *scope, h *hostTypeEntry, tm int32, in exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	target := resolvedType{kind: rtHost, host: h}
	if in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText {
		var iz *inputZone
		if h.typmodReadsSession && s != nil && s.catalog != nil {
			iz = s.catalog.inputZone()
		}
		v, err := h.readTypmodInput(in.Literal.Str, tm, iz)
		if err != nil {
			return nil, resolvedType{}, true, positionError(err, exprLocation(in))
		}
		noteSessionZone(params, iz)
		return &rExpr{kind: reConstHost, cHost: v}, target, true, nil
	}
	if in.Kind == exprLiteral || in.Kind == exprParam || isAdaptableOperand(in) {
		return nil, resolvedType{}, false, nil
	}
	m := markProbe(ag, params)
	rinner, ity, err := resolve(s, in, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, true, err
	}
	if ity.kind != rtText && ity.kind != rtBpchar {
		rewindProbe(ag, params, m)
		return nil, resolvedType{}, false, nil
	}
	params.nonimmutable = params.nonimmutable || h.typmodReadsSession
	return hostTypmodInputNode(rinner, h, tm), target, true, nil
}

// resolveCatalogCast resolves CAST(x AS T) by a database's catalog cast of the pair (a CREATE CAST
// whose source or target is an enum, composite or table row type, an array or a range,
// builtin-registration.md D12b): the cast function's call. As in PostgreSQL, a database cast of the
// pair wins over jed's own (an I/O cast, an element-wise array cast). done=false leaves the cast to
// the other resolutions: an untyped literal, NULL or parameter operand (read by the target's input,
// not cast), a target with a modifier or a domain target, or no catalog cast of the pair, rewinding
// what the probe collected.
func resolveCatalogCast(s *scope, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	reg := hostRegistryOf(s)
	if reg == nil || len(reg.catalogCasts) == 0 {
		return nil, resolvedType{}, false, nil
	}
	c := e.Cast
	if isAdaptableOperand(c.Inner) || c.Inner.Kind == exprParam || c.TypeMod != nil {
		return nil, resolvedType{}, false, nil
	}
	snap := s.catalog.readSnap()
	sp, err := snap.funcTypeSpelling(c.TypeName, false)
	if err != nil {
		return nil, resolvedType{}, false, nil
	}
	t, ok := snap.defTypeOf(sp)
	if !ok || t.b.domain != "" {
		return nil, resolvedType{}, false, nil
	}
	target := t.rt()
	into := false
	for i := range reg.catalogCasts {
		into = into || resolvedTypeEqual(*reg.catalogCasts[i].dstRT, target)
	}
	if !into {
		return nil, resolvedType{}, false, nil
	}
	pr := probeHostArg(s, &c.Inner, ag, params)
	if !pr.ok {
		return nil, resolvedType{}, false, nil
	}
	cc := reg.catalogCast(pr.t, target, CastExplicit)
	if cc == nil {
		return nil, resolvedType{}, false, nil
	}
	rinner, _, err := resolve(s, c.Inner, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, true, err
	}
	noteHostCall(params, reg, cc.fn)
	return hostCastNode(reg, cc, rinner), target, true, nil
}

// resolveCastToHost resolves a cast of in to host type h (host-types.md §5): a registered cast of
// the pair wins over the I/O casts.
func resolveCastToHost(s *scope, reg *hostRegistry, h *hostTypeEntry, in exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	target := resolvedType{kind: rtHost, host: h}
	switch {
	case in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText:
		node, err := hostLiteralConst(s, h, in, params)
		return node, target, true, err
	case in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalNull:
		return &rExpr{kind: reConstNull}, target, true, nil
	case in.Kind == exprParam:
		ct := hostColType(h)
		r, t, err := resolveParamNode(s, in, &ct, target, params)
		return r, t, true, err
	}
	rinner, ity, err := resolve(s, in, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, true, err
	}
	if ity.kind == rtHost && ity.host == h && h.inline && !h.castIdentityBare {
		// An inline built-in's identity cast keeps its node, as a scalar's does (its cost), unless
		// its codec's is bare (jsonpath's, as PostgreSQL's): then it is its operand, below.
		return inlineCastNode(h, rinner), target, true, nil
	}
	if ity.kind == rtNull || (ity.kind == rtHost && ity.host.name == h.name) {
		return rinner, target, true, nil
	}
	if src, ok := sigOfResolved(ity); ok {
		if hc := reg.cast(src, hostSig(h)); hc != nil {
			noteHostCall(params, reg, hc.fn)
			return hostCastNode(reg, hc, rinner), target, true, nil
		}
	}
	if h.inline {
		// A built-in type with no scalar member whose values are inline (json, jsonb, jsonpath):
		// casts.toml's casts into it (text, bpchar, jsonb → json) are I/O casts (castIntoEntry, json.md
		// §6.1; a codec's session input compiles a jsonpath per row, metered); any other source has
		// no cast (42846, as PostgreSQL).
		if src, ok := sigOfResolved(ity); ok {
			if _, ok := preloadedCasts[castKeyOf(src, hostSig(h))]; ok {
				return inlineCastNode(h, rinner), target, true, nil
			}
		}
		return nil, resolvedType{}, true, castMissingError(ity, h.name)
	}
	if ity.kind == rtText || ity.kind == rtBpchar {
		// The I/O cast runs the input, STABLE when it reads the session (host-types.md §5.1).
		params.nonimmutable = params.nonimmutable || h.stableInput()
		to := hostColType(h)
		return &rExpr{kind: reCompositeCast, operand: rinner, castElem: &to}, target, true, nil
	}
	if src, ok := sigOfResolved(ity); ok && ity.kind == rtHost && h.preloaded() {
		if ce, ok := reg.lookupCast(src, hostSig(h)); ok && ce.preloaded() {
			// A preloaded cast between the bytes(n) and varbytes classes' preloaded types (uuid ⇄
			// bytea, jed's intrinsic casts, host-types.md §2.2, types.md §14): the raw bytes,
			// 22P02 on another length into bytes(n) (castBetweenByteClasses). The target is its
			// entry (it has no scalar member): the node carries it as castElem.
			to := hostColType(h)
			return &rExpr{kind: reCast, operand: rinner, result: scalarNone, castElem: &to}, target, true, nil
		}
	}
	// No cast to the host type: 42846, as PostgreSQL and as for a built-in target
	// (builtin-registration.md §7 step 6c item 6, 6a; an integer to bytea is PostgreSQL 18's cast,
	// a deferral).
	return nil, resolvedType{}, true, castMissingError(ity, h.name)
}

// resolveCastFromHost resolves a cast of a host operand to a non-host target; done=false leaves the
// cast to the built-in resolution.
func resolveCastFromHost(s *scope, reg *hostRegistry, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	c := e.Cast
	in := c.Inner
	// A host operand to a non-host target: a registered cast, else the I/O cast to text, else the
	// built-in cast resolution reports it exactly as for a built-in island source (layout-classes.md
	// §13.1): no cast, 42846.
	if reg == nil || len(reg.types) == 0 || isAdaptableOperand(in) || in.Kind == exprParam {
		return nil, resolvedType{}, false, nil
	}
	if _, isArr := cutArraySuffix(c.TypeName); isArr {
		return nil, resolvedType{}, false, nil
	}
	// Cache only the source type. Rebuild the chosen cast's input for its
	// bindings and let a failed probe report its error in the real pass.
	if pr := probeHostArg(s, &c.Inner, ag, params); pr.ok && pr.t.kind != rtHost {
		return nil, resolvedType{}, false, nil
	}
	m := markProbe(ag, params)
	rinner, ity, err := resolve(s, in, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, true, err
	}
	if ity.kind != rtHost {
		// Not a host operand: the built-in cast resolves it again, so drop what this probe collected.
		rewindProbe(ag, params, m)
		return nil, resolvedType{}, false, nil
	}
	target, tm, err := resolveTypeAndTypmod(c.TypeName, c.TypeMod)
	if err != nil {
		return nil, resolvedType{}, true, err
	}
	if hc := reg.cast(hostSig(ity.host), scalarSig(target)); hc != nil {
		noteHostCall(params, reg, hc.fn)
		// A target with a type modifier coerces the cast function's result to it, as the built-in
		// cast to that modifier does (host-types.md §5.2): PostgreSQL's length-coercion step.
		node, err := registeredCastTypmod(hostCastNode(reg, hc, rinner), target, tm, params)
		return node, resolvedTypeOf(target), true, err
	}
	switch {
	case target.IsBpchar():
		node, err := castToBpchar(rinner, ity, tm.VarcharLen, params)
		return node, resolvedType{kind: rtBpchar}, true, err
	case target.IsText():
		node, err := castToText(rinner, ity, target, tm.VarcharLen, params)
		return node, resolvedType{kind: rtText}, true, err
	}
	rewindProbe(ag, params, m)
	return nil, resolvedType{}, false, nil
}

// hostAssignCast converts node (of type from) to the assignment target to by a registered
// assignment or implicit cast (host-types.md §5.2); ok=false when none applies.
func hostAssignCast(s *scope, node *rExpr, from, to resolvedType) (*rExpr, bool) {
	reg := hostRegistryOf(s)
	if c := reg.catalogCast(from, to, CastAssignment); c != nil {
		return hostCastNode(reg, c, node), true
	}
	src, ok1 := sigOfResolved(from)
	dst, ok2 := sigOfResolved(to)
	if reg == nil || !ok1 || !ok2 {
		return nil, false
	}
	c := reg.cast(src, dst)
	if c == nil || c.context == CastExplicit {
		return nil, false
	}
	return hostCastNode(reg, c, node), true
}

// hostAssignToScalar converts node, a host-typed value — or a built-in value of a pair with a
// registered cast between two built-in types (layout-classes.md §13.9) — stored into a built-in scalar
// target (a column, a composite field, or a domain over that type) by a registered assignment or
// implicit cast (host-types.md §5.2). The store then coerces the cast's result to the target's type
// modifier, as it does any assigned value of that type. ok=false (node and ty unchanged) when no such
// cast is registered: the caller's assignment gate then raises its 42804, as it does for an
// explicit-only cast.
func hostAssignToScalar(s *scope, node *rExpr, ty resolvedType, target scalarType, params *paramTypes) (*rExpr, resolvedType, bool) {
	to := resolvedTypeOf(target)
	var cast *rExpr
	if ty.kind == rtHost {
		c, ok := hostAssignCast(s, node, ty, to)
		if !ok {
			return node, ty, false
		}
		cast = c
	} else {
		// A catalog type's value stores through a database's catalog cast (D12b).
		reg := hostRegistryOf(s)
		hc := reg.catalogCast(ty, to, CastAssignment)
		if hc == nil {
			return node, ty, false
		}
		cast = hostCastNode(reg, hc, node)
	}
	noteHostCall(params, hostRegistryOf(s), cast.index)
	return cast, to, true
}

// reconcileHostComparison applies a registered implicit cast between the operands of a comparison
// whose types differ and include a host type (host-types.md §5.2): S → T when only that direction
// is implicit, T → S when only the reverse is. With neither or both, the operands are returned
// unchanged and classifyComparable rejects them (42804).
func reconcileHostComparison(s *scope, rl *rExpr, lt resolvedType, rr *rExpr, rt resolvedType, params *paramTypes) (*rExpr, resolvedType, *rExpr, resolvedType) {
	toR, toL := hostComparisonCasts(s, lt, rt)
	reg := hostRegistryOf(s)
	switch {
	case toR != nil:
		noteHostCall(params, reg, toR.fn)
		return hostCastNode(reg, toR, rl), toR.targetType(), rr, rt
	case toL != nil:
		noteHostCall(params, reg, toL.fn)
		return rl, lt, hostCastNode(reg, toL, rr), toL.targetType()
	}
	return rl, lt, rr, rt
}

// hostComparisonCasts is the implicit cast reconciling a comparison of a left operand of type lt
// with a right operand (or element) of type rt (host-types.md §5.2): toR casts the left operand to
// rt when only that direction is implicit, toL casts the right to lt when only the reverse is. With
// neither, a host operand beside an integer converts through its one implicit cast into the integer
// family, whose widths then compare (`amt_col = 5` through amt → i64, as PostgreSQL's int84eq): toR
// or toL then targets that integer type. Both nil when the types are equal, involve no host type, or
// no rule applies.
func hostComparisonCasts(s *scope, lt, rt resolvedType) (toR, toL *hostCastEntry) {
	if lt.kind != rtHost && rt.kind != rtHost {
		return nil, nil
	}
	reg := hostRegistryOf(s)
	ls, ok1 := sigOfResolved(lt)
	rs, ok2 := sigOfResolved(rt)
	if reg == nil || !ok1 || !ok2 || ls.equal(rs) {
		return nil, nil
	}
	r, l := reg.implicitCast(ls, rs), reg.implicitCast(rs, ls)
	switch {
	case r != nil && l == nil:
		return r, nil
	case l != nil && r == nil:
		return nil, l
	case r == nil && l == nil && lt.kind == rtHost && rt.kind == rtInt:
		return hostFamiliesCast(reg, lt, []string{"integer"}, true), nil
	case r == nil && l == nil && rt.kind == rtHost && lt.kind == rtInt:
		return nil, hostFamiliesCast(reg, rt, []string{"integer"}, true)
	}
	return nil, nil
}

// reconcileHostArrayComparison is reconcileHostComparison for `lhs op ANY/ALL (array)`, whose right
// type is the array's element type (host-types.md §5.2): the left operand is cast to the element
// type, or every element of the array to the left operand's type (an element-wise array cast).
func reconcileHostArrayComparison(s *scope, rl *rExpr, lt resolvedType, ra *rExpr, at resolvedType, params *paramTypes) (*rExpr, resolvedType, *rExpr, resolvedType) {
	if at.kind != rtArray || at.elem == nil {
		return rl, lt, ra, at
	}
	toR, toL := hostComparisonCasts(s, lt, *at.elem)
	reg := hostRegistryOf(s)
	switch {
	case toR != nil:
		noteHostCall(params, reg, toR.fn)
		return hostCastNode(reg, toR, rl), toR.targetType(), ra, at
	case toL != nil:
		noteHostCall(params, reg, toL.fn)
		// The cast's target is the left operand's type, a built-in one (label → text) or a host
		// one, or the integer type a host element reaches beside an integer left operand.
		elem := toL.target.colType()
		node := &rExpr{kind: reArrayCast, operand: ra, castElem: &elem, hostElemMode: hostElemCall, hostElemFn: toL.fn}
		e := toL.targetType()
		return rl, lt, node, resolvedType{kind: rtArray, elem: &e}
	}
	return rl, lt, ra, at
}

// reconcileHostMembership is reconcileHostComparison for `lhs IN (subquery)` and `lhs op ANY/ALL
// (subquery)`, whose right type is the body's single column elem (host-types.md §5.2): the left
// operand is cast to elem, or (elemFn ≥ 0) every value the body produces is converted by the cast
// function elemFn to the left operand's type, as an element-wise array cast converts each element.
func reconcileHostMembership(s *scope, rl *rExpr, lt, elem resolvedType, params *paramTypes) (*rExpr, resolvedType, resolvedType, int) {
	toR, toL := hostComparisonCasts(s, lt, elem)
	switch {
	case toR != nil:
		noteHostCall(params, hostRegistryOf(s), toR.fn)
		return hostCastNode(hostRegistryOf(s), toR, rl), toR.targetType(), elem, -1
	case toL != nil:
		noteHostCall(params, hostRegistryOf(s), toL.fn)
		return rl, lt, toL.targetType(), toL.fn
	}
	return rl, lt, elem, -1
}

// hostStoreCastAt is a registered assignment cast applied to one source column of INSERT … SELECT.
type hostStoreCastAt struct {
	pos  int
	cast *hostCastEntry
}

// inlineCastNode is a cast of operand into h, a built-in type with no scalar member whose values are
// inline (json, jsonb; builtin-registration.md §3.6 item 5): the reCast node castIntoEntry evaluates.
func inlineCastNode(h *hostTypeEntry, operand *rExpr) *rExpr {
	to := hostColType(h)
	return &rExpr{kind: reCast, operand: operand, result: scalarNone, castElem: &to}
}

// inlineAssignable reports a value of type from assignable to to, a built-in type with no scalar
// member whose values are inline (json), by a casts.toml assignment or implicit cast (jsonb → json,
// json.md §6.1): the value is assigned as is and the store converts it (storeInline), unmetered, as
// the store converts any assigned value.
func inlineAssignable(from, to resolvedType) bool {
	if to.kind != rtHost || !to.host.inline || to.host.scalar != scalarNone {
		return false
	}
	src, ok := sigOfResolved(from)
	if !ok {
		return false
	}
	e, ok := preloadedCasts[castKeyOf(src, hostSig(to.host))]
	return ok && e.appliesIn(CastAssignment)
}

// hostStoreCast returns the registered assignment-or-implicit cast storing a value of type from
// into a slot of type to, when they differ and at least one is a host type; nil otherwise.
func hostStoreCast(reg *hostRegistry, from, to resolvedType) *hostCastEntry {
	if reg == nil {
		return nil
	}
	if from.kind != rtHost && to.kind != rtHost {
		return nil // no host registers a cast between two built-in types (D1)
	}
	src, ok1 := sigOfResolved(from)
	dst, ok2 := sigOfResolved(to)
	if !ok1 || !ok2 || src.equal(dst) {
		return nil
	}
	c := reg.cast(src, dst)
	if c == nil || c.context == CastExplicit {
		return nil
	}
	return c
}

// applyHostStoreCasts runs each column's cast function over the materialized source rows, charging
// the function's declared cost per non-NULL value, as a call would. The rows are in hand, so each
// column's run prefetches in chunks (extensibility.md §4.2.1 "per-value cast loops").
func applyHostStoreCasts(db *engine, casts []hostStoreCastAt, rows [][]Value, m *costMeter) error {
	reg := db.hostRegistry()
	for _, c := range casts {
		hf := reg.function(c.cast.fn)
		run := newHostValueRun(hf, db)
		pos := c.pos
		at := func(k int) Value { return rows[k][pos] }
		for k, row := range rows {
			if row[pos].kind == ValNull {
				continue
			}
			m.Charge(hf.cost)
			if err := m.Checkpoint(); err != nil {
				return err
			}
			if err := hf.chargeSize(m, row[pos:pos+1]); err != nil {
				return err
			}
			out, err := run.call(k, len(rows), at, m, true)
			if err != nil {
				return err
			}
			row[pos] = out
		}
	}
	return nil
}

// convertMembershipValues converts the values a membership subquery's body produced to the left
// operand's type by the implicit cast reconciling them (reconcileHostMembership: e.hostElemFn when
// e.hostElemMode is hostElemCall), in place, prefetching the run in chunks (extensibility.md
// §4.2.1). Each non-NULL value charges the cast function's declared cost and size-scaled cost, and
// what its kernel charges through its context, all of which is returned. A node with no conversion
// returns 0.
func convertMembershipValues(db *engine, e *rExpr, vals []Value) (int64, error) {
	if e.floatConv != nil {
		for i, v := range vals {
			out, err := e.floatConv.apply(v)
			if err != nil {
				return 0, err
			}
			vals[i] = out
		}
		return 0, nil
	}
	if e.hostElemMode != hostElemCall {
		return 0, nil
	}
	hf := db.hostRegistry().function(e.hostElemFn)
	run := newHostValueRun(hf, db)
	at := func(k int) Value { return vals[k] }
	// The summed cost is charged by the caller, so nothing here can abort mid-run: the run's meter
	// has no ceiling, and a kernel's own charges accrue into it.
	m := db.session.scratchMeter()
	for i, v := range vals {
		if v.kind == ValNull {
			continue
		}
		m.Charge(hf.cost)
		m.Charge(hf.sizeCharge(vals[i : i+1]))
		out, err := run.call(i, len(vals), at, m, false)
		if err != nil {
			return m.Accrued, err
		}
		vals[i] = out
	}
	return m.Accrued, nil
}

// The element conversions of a host array cast (rExpr.hostElemMode).
const (
	hostElemCall uint8 = iota + 1
	hostElemInput
	hostElemOutput
)

// resolveHostArrayCast completes an element-wise array cast with a host element on either side:
// a registered cast of the element pair (any context — this is an explicit cast), else
// text[] → H[] by the input or H[] → text[] by the output, else no cast, 42846 (host-types.md §5).
func resolveHostArrayCast(s *scope, from resolvedType, elemCol colType, to resolvedType, node *rExpr, params *paramTypes) (*rExpr, error) {
	reg := hostRegistryOf(s)
	src, ok1 := sigOfResolved(from)
	dst, ok2 := sigOfResolved(to)
	if ok1 && ok2 {
		if c := reg.cast(src, dst); c != nil {
			setHostElemCall(node, reg, c.fn, params)
			return node, nil
		}
	}
	toTextLike := elemCol.Host == nil && elemCol.isScalar() && elemCol.Scalar.IsTextLike()
	switch {
	case (from.kind == rtText || from.kind == rtBpchar) && elemCol.Host != nil:
		// text / bpchar → host: the type's input per element (a bpchar element read padded, as by
		// every built-in input cast — bpchar.md §6).
		node.hostElemMode = hostElemInput
		// A STABLE input reads the session (host-types.md §5.1).
		params.nonimmutable = params.nonimmutable || elemCol.Host.stableInput()
		return node, nil
	case from.kind == rtHost && toTextLike:
		// host → text / bpchar: the type's output per element, as the scalar element cast renders —
		// in the session zone for a type naming timestamptz_io, STABLE then.
		node.hostElemMode = hostElemOutput
		params.nonimmutable = params.nonimmutable || from.rendersInZone()
		return node, nil
	case from.isBytea() && elemCol.Host == uuidHostType,
		from.kind == rtHost && from.host == uuidHostType && elemCol.Host == byteaHostType:
		// bytea ⇄ uuid, jed's intrinsic casts bound to the preloaded type (host-types.md §2.2): the
		// scalar element cast.
		return node, nil
	}
	return nil, castMissingError(resolvedType{kind: rtArray, elem: &from}, rtName(to)+"[]")
}

// setHostElemCall makes the element-wise array cast node convert each element by the registered
// cast function fn. The cast calls fn, which a lane attempt treats as it does the scalar cast
// (noteHostCall; cost.md §6.1, host-types.md §5.2).
func setHostElemCall(node *rExpr, reg *hostRegistry, fn int, params *paramTypes) {
	node.hostElemMode, node.hostElemFn = hostElemCall, fn
	noteHostCall(params, reg, fn)
}

// hostCallElements converts every present element of the (non-NULL) array v by the cast function
// hf, each charged hf's declared cost before its call (host-types.md §5.2); a NULL element stays
// NULL and the dimensions and bounds are kept. The elements are in hand, so the run prefetches them
// in chunks (extensibility.md §4.2.1).
func hostCallElements(db *engine, hf *hostFuncEntry, v Value, m *costMeter) (Value, error) {
	src := v.arrayVal()
	out := make([]Value, len(src.Elements))
	run := newHostValueRun(hf, db)
	at := func(k int) Value { return src.Elements[k] }
	for i, el := range src.Elements {
		if el.kind == ValNull {
			out[i] = el
			continue
		}
		m.Charge(hf.cost)
		if err := m.Checkpoint(); err != nil {
			return Value{}, err
		}
		if err := hf.chargeSize(m, src.Elements[i:i+1]); err != nil {
			return Value{}, err
		}
		r, err := run.call(i, len(src.Elements), at, m, true)
		if err != nil {
			return Value{}, err
		}
		out[i] = r
	}
	return arrayValueOf(&ArrayVal{Dims: src.Dims, Lbounds: src.Lbounds, Elements: out}), nil
}

// evalHostArrayCast converts every present element of an array by the node's host element mode.
func (e *rExpr) evalHostArrayCast(v Value, env *evalEnv, m *costMeter) (Value, error) {
	if e.hostElemMode == hostElemCall {
		return hostCallElements(env.exec, env.exec.hostRegistry().function(e.hostElemFn), v, m)
	}
	src := v.arrayVal()
	out := make([]Value, len(src.Elements))
	for i, el := range src.Elements {
		if el.kind == ValNull {
			out[i] = el
			continue
		}
		switch e.hostElemMode {
		case hostElemInput:
			var r Value
			var err error
			if h := e.castElem.Host; h.readsSession() {
				// A STABLE input reads the session (host-types.md §5.1).
				r, err = parseHostIn(h, el.str(), env.exec.meteredInputZone(m))
			} else {
				r, err = parseHost(h, el.str())
			}
			if err != nil {
				return Value{}, err
			}
			out[i] = r
		default:
			text := ""
			if el.zoneRendered() {
				var err error
				if text, err = scalarToText(el, env, m); err != nil {
					return Value{}, err
				}
			} else {
				text = hostOutput(el)
			}
			if e.castElem.Scalar == scalarBpchar {
				out[i] = bpcharValue(text)
			} else {
				out[i] = TextValue(text)
			}
		}
	}
	return arrayValueOf(&ArrayVal{Dims: src.Dims, Lbounds: src.Lbounds, Elements: out}), nil
}

// Range overlap and containment on already typed ranges are total. Preserve
// multicolumn host/range plans when both operands are safe.
func gistConjunctSafe(e *rExpr) bool {
	if e.kind == reAnd && e.kreg == nil {
		return gistConjunctSafe(e.lhs) && gistConjunctSafe(e.rhs)
	}
	if e.kind == reRangeOp && (e.rop == roOverlaps || e.rop == roContains || e.rop == roContainedBy) {
		return gistRangeOperandSafe(e.sargs[0]) && gistRangeOperandSafe(e.sargs[1])
	}
	return pushdownSafe(e)
}

func gistRangeOperandSafe(e *rExpr) bool {
	if e.kind != reRangeCtor {
		return nonTrapping(e)
	}
	// Text bounds can read the session zone. Check other literal constructors
	// for invalid flags, reversed bounds and overflow without raising at plan time.
	vals := make([]Value, len(e.sargs))
	for i, a := range e.sargs {
		if i < 2 && (a.kind == reConstText || a.kind == reConstBpchar) {
			return false
		}
		v, ok := constArgValue(nil, a)
		if !ok {
			return false
		}
		vals[i] = v
	}
	_, err := evalRangeCtor(e.relem, vals, nil)
	return err == nil
}

// hostGistProbe identifies the operator and right type, or the registered predicate
// and indexed argument. The plan stores the strategy and recovers its operands on execution.
type hostGistProbe struct {
	symbol    string
	right     hostSigType
	predicate *hostGistPredicate
}

// gistHostMatch finds the first eligible host strategy on the indexed key (host-types.md §7.2).
// At scan open (nil siblings) use constants. For an INL require a bare column
// from the physical left side, optionally alongside literal or parameter operands.
func gistHostMatch(filter *rExpr, key keyMatch, g *hostGistEntry, siblings columnRanges) (*rExpr, hostGistProbe, bool) {
	if filter == nil || g == nil {
		return nil, hostGistProbe{}, false
	}
	// Match a lowered engine-kernel call by its registration, before its
	// underlying comparison or connective could supply a different strategy.
	if k := filter.kreg; k != nil {
		if k.op || k.castKernel || k.def {
			return nil, hostGistProbe{}, false
		}
		filter = &rExpr{kind: reHostFunc, index: k.fn, sargs: kernelArgs(filter), hostArgs: filter.hostArgs}
	}
	if filter.kind == reAnd {
		// Either sibling can run on a row omitted by the probe, including a NULL key.
		if gistConjunctSafe(filter.rhs) {
			if q, probe, ok := gistHostMatch(filter.lhs, key, g, siblings); ok {
				return q, probe, true
			}
		}
		if gistConjunctSafe(filter.lhs) {
			return gistHostMatch(filter.rhs, key, g, siblings)
		}
		return nil, hostGistProbe{}, false
	}
	isSibling := func(q *rExpr) bool {
		return q.kind == reColumn && siblings.contains(q.index)
	}
	if filter.kind == reHostFunc && !filter.hostOp && len(filter.sargs) == len(filter.hostArgs) {
		for i, arg := range filter.sargs {
			p := g.predicates[hostGistPredicateKey{function: filter.index, indexedArg: i}]
			if p == nil || !key.gistMatches(arg) {
				continue
			}
			// A row holds the other arguments in SQL order. Preserve their
			// call signatures so Prepare sees the same values as the kernel.
			var inputs []*rExpr
			hasSibling := false
			for j, q := range filter.sargs {
				if j == i {
					continue
				}
				if isSibling(q) {
					hasSibling = true
				} else if !estimatorLiteral(q) {
					break
				}
				inputs = append(inputs, q)
			}
			if len(inputs) == len(filter.sargs)-1 && (siblings == nil || hasSibling) {
				slots := slices.Delete(slices.Clone(filter.hostArgs), i, i+1)
				return &rExpr{kind: reRow, sargs: inputs, hostArgs: slots}, hostGistProbe{predicate: p}, true
			}
		}
		return nil, hostGistProbe{}, false
	}
	queryOK := rexprIsConstant
	if siblings != nil {
		queryOK = isSibling
	}
	// The type's own `=`, when the opclass lists it (builtin-registration.md §7 step 7d): a
	// comparison of the indexed key with a probe, resolved to the type's equality.
	if filter.kind == reCompare && filter.op == opEq {
		right, ok := g.equalType()
		if !ok {
			return nil, hostGistProbe{}, false
		}
		if key.gistMatches(filter.lhs) && queryOK(filter.rhs) {
			return filter.rhs, hostGistProbe{symbol: "=", right: right}, true
		}
		if key.gistMatches(filter.rhs) && queryOK(filter.lhs) {
			return filter.lhs, hostGistProbe{symbol: "=", right: right}, true
		}
		return nil, hostGistProbe{}, false
	}
	if filter.kind != reHostFunc || !filter.hostOp || len(filter.sargs) != 2 || len(filter.hostArgs) != 2 {
		return nil, hostGistProbe{}, false
	}
	// GiST skips NULL keys and probes, and can skip calls on rejected rows.
	// Check the actual call even when using its commutator's strategy.
	if filter.hostFn == nil || !filter.hostFn.strict || filter.hostVolatile {
		return nil, hostGistProbe{}, false
	}
	if key.gistMatches(filter.sargs[0]) && queryOK(filter.sargs[1]) &&
		g.accelerates(filter.cText, filter.hostArgs[1]) {
		return filter.sargs[1], hostGistProbe{symbol: filter.cText, right: filter.hostArgs[1]}, true
	}
	// The commutator of `Q SYMBOL col` is registered over (col's type, Q's type), so the opclass is
	// asked for it with Q's type as its right operand.
	if o := filter.hostOperator; o != nil && o.commutator != "" && key.gistMatches(filter.sargs[1]) &&
		queryOK(filter.sargs[0]) && g.accelerates(o.commutator, filter.hostArgs[0]) {
		return filter.sargs[0], hostGistProbe{symbol: o.commutator, right: filter.hostArgs[0]}, true
	}
	return nil, hostGistProbe{}, false
}

// starColumnAvailable is the XX002 of expanding (`*`, `t.*`) a column whose type is or contains an
// unavailable host type (host-types.md §9).
func starColumnAvailable(s *scope, ty dataType) error {
	if s.catalog == nil {
		return nil
	}
	if e := ty.unavailableHost(s.catalog.readSnap().compositeType); e != nil {
		return e.unavailableErr()
	}
	return nil
}

// hostArrayCtor resolves a bare ARRAY[…] constructor beside an operand of host type t: each bare
// string literal element is read by the type's input, every other element resolves as it would
// alone, and the elements unify as in any constructor (array-functions.md §11.5 item 15).
func hostArrayCtor(s *scope, array exprNode, t resolvedType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if len(array.RowItems) == 0 {
		return resolve(s, array, nil, ag, params)
	}
	nodes := make([]*rExpr, len(array.RowItems))
	elemTypes := make([]resolvedType, len(array.RowItems))
	for i, item := range array.RowItems {
		if item.Kind == exprLiteral && item.Literal != nil && item.Literal.Kind == literalText {
			node, err := hostLiteralConst(s, t.host, item, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i], elemTypes[i] = node, t
			continue
		}
		if item.Kind == exprParam && t.host.isPreloaded {
			// A bare $N takes a built-in's type, as its scalar context gave it (builtin-registration.md
			// §3.6 item 5); a host-registered type's $N stays unknown, as before.
			node, ty, err := resolveUnder(s, item, t, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i], elemTypes[i] = node, ty
			continue
		}
		node, ty, err := resolve(s, item, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		nodes[i], elemTypes[i] = node, ty
	}
	return arrayCtorNode(s, array.RowItems, nodes, elemTypes, ag, params)
}
