package jed

import "fmt"

// Host-call matching over host types (spec/design/host-types.md §6.2) and host-operator resolution
// (spec/design/extensibility.md §4.2.2).

// hostRegistryOf is the statement's frozen host registry (nil without a session).
func hostRegistryOf(s *scope) *hostRegistry {
	if s == nil || s.catalog == nil || s.catalog.session.env == nil {
		return nil
	}
	return s.catalog.session.env.hosts
}

// hostCallNode builds the call node of host function id: a function call named label, or (op) a
// host operator spelled label.
func hostCallNode(reg *hostRegistry, id int, label string, rargs []*rExpr, op bool) (*rExpr, resolvedType) {
	fn := reg.function(id)
	return &rExpr{kind: reHostFunc, index: id, cText: label, sargs: rargs, result: fn.result.scalar, hostOp: op},
		fn.result.resolved()
}

// hostCastNode wraps arg in the registered cast's function call.
func hostCastNode(reg *hostRegistry, c *hostCastEntry, arg *rExpr) *rExpr {
	n, _ := hostCallNode(reg, c.fn, reg.function(c.fn).name, []*rExpr{arg}, false)
	return n
}

// hostExactMatch is the first host candidate whose declared types equal the argument types exactly.
func hostExactMatch(reg *hostRegistry, ids []int, tys []resolvedType) (int, bool) {
	sigs := make([]hostSigType, len(tys))
	for i, t := range tys {
		sig, ok := sigOfResolved(t)
		if !ok {
			return 0, false
		}
		sigs[i] = sig
	}
	for _, id := range ids {
		if sameSig(reg.function(id).argTypes, sigs) {
			return id, true
		}
	}
	return 0, false
}

// hostLiteralConst reads a bare string literal as a host type's input (a host-type constant).
func hostLiteralConst(e *hostTypeEntry, arg exprNode) (*rExpr, error) {
	v, err := parseHost(e, arg.Literal.Str)
	if err != nil {
		return nil, positionError(err, exprLocation(arg))
	}
	return &rExpr{kind: reConstHost, cHost: v}, nil
}

// adoptHostSlot types an unknown-typed argument (a bare string literal when literal, else a bare
// $N or NULL) as slot.
func adoptHostSlot(s *scope, arg exprNode, literal bool, slot hostSigType, r **rExpr, ag *aggCtx, params *paramTypes) (resolvedType, error) {
	if literal {
		if slot.host != nil {
			node, err := hostLiteralConst(slot.host, arg)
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
func resolveHostOperator(s *scope, b *binaryExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	reg := hostRegistryOf(s)
	sym := binaryOpSymbol(b.Op)
	var ids []int
	for _, o := range reg.operatorsFor(sym) {
		ids = append(ids, o.fn)
	}
	if len(ids) == 0 {
		return nil, resolvedType{}, false, nil
	}
	lhs, rhs := b.Lhs, b.Rhs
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
	if id, ok := hostExactMatch(reg, ids, tys); ok {
		params.attemptUnsafe = true
		r, t := hostCallNode(reg, id, sym, rargs, true)
		return r, t, true, nil
	}
	if r, t, ok, err := resolveCoercedHostCall(s, fc, ids, rargs, tys, true, ag, params); err != nil || ok {
		return r, t, ok, err
	}
	if literals := bareStringLiterals(fc.Args); literals != nil {
		return resolveHostLiteralCall(s, fc, ids, rargs, tys, literals, true, ag, params)
	}
	return nil, resolvedType{}, false, nil
}

// resolveBinary resolves a binary operator: the built-in resolution first, then, for an
// overloadable symbol with host operators registered, the host operators (extensibility.md
// §4.2.2). An operand of a host type skips straight to the host operators, since the built-ins
// accept none (except `||` beside text, which they keep when no host operator matches).
func resolveBinary(s *scope, b *binaryExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	reg := hostRegistryOf(s)
	if reg == nil || !overloadableOperator(b.Op) || len(reg.operatorsFor(binaryOpSymbol(b.Op))) == 0 {
		return resolveBuiltinBinary(s, b, ag, params)
	}
	hostOperand := false
	for _, e := range []exprNode{b.Lhs, b.Rhs} {
		if isAdaptableOperand(e) {
			continue
		}
		_, t, err := resolve(s, e, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if t.kind == rtHost {
			hostOperand = true
		}
	}
	var builtinErr error
	if !hostOperand {
		r, t, err := resolveBuiltinBinary(s, b, ag, params)
		if err == nil || !isOperatorMismatch(err) {
			return r, t, err
		}
		builtinErr = err
	}
	r, t, ok, err := resolveHostOperator(s, b, ag, params)
	if err != nil || ok {
		return r, t, err
	}
	if hostOperand {
		return resolveBuiltinBinary(s, b, ag, params)
	}
	return nil, resolvedType{}, builtinErr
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

// overloadableSymbols is the set of binary symbols a host may overload (extensibility.md §4.2.2,
// host-types.md §6.1), checked against catalog.toml's overloadable_operators.
var overloadableSymbols = []string{
	"+", "-", "*", "/", "%",
	"||", "@>", "<@", "&&",
	"<<", ">>", "&<", "&>", "-|-", "<<=", ">>=",
	"->", "->>", "#>", "#>>", "?", "?|", "?&", "#-", "@?", "@@",
}

// lexedBinarySymbols is every binary operator symbol jed lexes (the comparisons and regex operators
// included), for RegisterOperator's 42601-vs-0A000 split.
var lexedBinarySymbols = append([]string{"=", "<>", "!=", "<", ">", "<=", ">=", "~", "~*", "!~", "!~*"}, overloadableSymbols...)

// lexedBinaryOperator maps a symbol to its binary operator; ok=false for a symbol jed does not
// lex as a binary operator.
func lexedBinaryOperator(symbol string) (binaryOp, bool) {
	for op := opAdd; op <= opStrictlyRightEq; op++ {
		if op == opAnd || op == opOr {
			continue
		}
		if binaryOpSymbol(op) == symbol {
			return op, true
		}
	}
	for _, s := range lexedBinarySymbols {
		if s == symbol {
			return -1, true // a regex operator: lexed, not a binaryOp
		}
	}
	return 0, false
}

// overloadableOperator reports whether a host may bind op.
func overloadableOperator(op binaryOp) bool {
	if op < 0 {
		return false
	}
	switch op {
	case opEq, opNe, opLt, opGt, opLe, opGe, opAnd, opOr:
		return false
	}
	return true
}

// builtinOperatorAccepts reports whether the built-in resolution of op accepts operands of types
// left and right (extensibility.md §4.2.2: a registration it would always shadow is 42723). It runs
// the built-in resolution over two typed NULLs.
func builtinOperatorAccepts(op binaryOp, left, right hostSigType) (accepted bool) {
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
	defer func() {
		if recover() != nil {
			accepted = false
		}
	}()
	typed := func(st scalarType) exprNode {
		return exprNode{Kind: exprCast, Cast: &castExpr{Inner: exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalNull}}, TypeName: st.CanonicalName()}}
	}
	b := &binaryExpr{Op: op, Lhs: typed(left.scalar), Rhs: typed(right.scalar)}
	_, _, err := resolveBuiltinBinary(nil, b, nil, &paramTypes{})
	return err == nil
}

// hostOperatorText renders a host operator call for EXPLAIN.
func hostOperatorText(sym string, l, r string) string { return fmt.Sprintf("(%s %s %s)", l, sym, r) }
