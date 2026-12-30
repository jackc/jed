package jed

import "fmt"

// The reserved component's operators registered through the public path (builtin-registration.md §7
// step 6c item 3): every catalog.toml operator row with a symbol is registered once per type tuple it
// runs at (reservedOperatorRows, generated from catalog.toml and kernels.toml) as a host registers an
// operator — a function naming the row's engine kernel (NewEngineKernelFunction) and the operator
// naming that function (RegisterOperator) — under the reserved component, while the reserved tier's
// builder seeds. The comparison and pattern rows register closed (D8): their symbols take no host
// operator. Built once per process on first use and shared by every environment.

// reservedOperatorRow is one generated operator registration: symbol over (left, right) — left ""
// for a prefix operator — computed by the function of kernel's name at those types, returning result
// (a type or a polymorphic pseudo-type).
type reservedOperatorRow struct {
	symbol, kernel, left, right, result string
}

// registerReservedOperators registers jed's operators (reservedOperatorRows) through the public
// registrations a host makes: each row's function (the kernel's name at the row's types, once per
// distinct signature) and then its operator.
func registerReservedOperators(b *EnvironmentBuilder) {
	for i := range reservedOperatorRows {
		o := &reservedOperatorRows[i]
		args := []string{o.left, o.right}
		if o.left == "" {
			args = args[1:]
		}
		if b.namedFunction(o.kernel, args) < 0 {
			if err := b.RegisterFunction(NewEngineKernelFunction(o.kernel, args, o.result, o.kernel)); err != nil {
				panic("BUG: registering a reserved operator's function: " + err.Error())
			}
		}
		op := NewHostOperator(o.symbol, o.kernel, o.left, o.right)
		if o.left == "" {
			op = NewHostPrefixOperator(o.symbol, o.kernel, o.right)
		}
		if err := b.RegisterOperator(op); err != nil {
			panic("BUG: registering a reserved operator: " + err.Error())
		}
	}
}

// Operators use the same slots as named functions. A fixed array has a
// concrete element type, even though calling it uses the generic machinery.
func (sl hostSlot) operatorType() bool {
	return sl.kind == slotExact && (sl.ctype == nil || sl.ctype.kind == rtArray)
}

func (b *EnvironmentBuilder) operandSlot(name string) (hostSlot, error) {
	sl, err := b.parseHostSlot(name)
	if err != nil {
		return hostSlot{}, err
	}
	if !sl.operatorType() && !(b.seeding && sl.polymorphic()) {
		return hostSlot{}, newError(UndefinedObject, fmt.Sprintf("type \"%s\" does not exist", name))
	}
	return sl, nil
}

// operatorFunction requires the declared parameter slots in order and a
// fixed result. Only the reserved tier can bind polymorphic operators.
func (b *EnvironmentBuilder) operatorFunction(name string, slots ...hostSlot) int {
	for i := range b.functions {
		f := &b.functions[i]
		if f.name != name || !f.scalar() || len(f.argTypes) != len(slots) {
			continue
		}
		if !b.seeding && f.generic() && (f.rule.kind != resultFixed || !f.rule.fixed.operatorType()) {
			continue
		}
		if sameSlots(f.signatureSlots(), slots) {
			return i
		}
	}
	return -1
}

// namedFunction is the index of the builder's scalar function of name whose declared argument types
// are spelled names, -1 when none.
func (b *EnvironmentBuilder) namedFunction(name string, names []string) int {
	for i := range b.functions {
		f := &b.functions[i]
		if f.name != name || !f.scalar() || len(f.argTypes) != len(names) {
			continue
		}
		slots := f.signatureSlots()
		match := true
		for j, sl := range slots {
			match = match && sl.name() == names[j]
		}
		if match {
			return i
		}
	}
	return -1
}

// The reserved resolver matches pseudo-types by the same slots that
// identify the function. A fixed operand contributes no pseudo-type.
func (o *hostOperatorEntry) polymorphicSlots() [2]string {
	return [2]string{polymorphicSlotName(o.left.kind), polymorphicSlotName(o.right.kind)}
}

// registerOperators registers the reserved component's operators (registerReservedOperators) through
// a builder that seeds with this tier as its reserved one, and keeps their functions and entries in
// the tier, indexed by symbol: the process-wide registrations every environment shares.
func (t *reservedTier) registerOperators() {
	b := &EnvironmentBuilder{reserved: t, seeding: true}
	registerReservedOperators(b)
	t.opFns = b.functions
	t.ops = b.operators
	t.opsBySymbol = indexByKey(len(t.ops), func(i int) string { return t.ops[i].symbol })
}

// operatorRegistrations is the reserved operators and their functions, registered on first use.
func (t *reservedTier) operatorRegistrations() ([]hostOperatorEntry, []hostFuncEntry) {
	t.opOnce.Do(t.registerOperators)
	return t.ops, t.opFns
}

// operatorsSpelled is the ids (indexes into operatorRegistrations' entries) of the reserved
// operators of symbol, binary and prefix, in registration order.
func (t *reservedTier) operatorsSpelled(symbol string) []int {
	t.opOnce.Do(t.registerOperators)
	return t.opsBySymbol[symbol]
}

// operatorFunctionOf is reserved operator o's function.
func (t *reservedTier) operatorFunctionOf(o *hostOperatorEntry) *hostFuncEntry {
	if !o.reserved {
		panic("BUG: operatorFunctionOf on a host operator")
	}
	_, fns := t.operatorRegistrations()
	return &fns[o.fn]
}

// resolveArithmeticOperator chooses and binds an arithmetic operator (`+ - * / %`, a bitwise operator
// or shift, a range set operation) over resolved operands through the operator matcher: no operator is
// 42883, several equally good 42725, either naming the operand types named (lt and rt, but for the
// bitwise operators the types as written).
func resolveArithmeticOperator(s *scope, op binaryOp, rl *rExpr, lt resolvedType, rr *rExpr, rt resolvedType, named [2]resolvedType, params *paramTypes) (*rExpr, resolvedType, error) {
	sym := binaryOpSymbol(op)
	ch, m := reservedOf(s).matchBinaryOperator(sym, lt, rt)
	params.operatorCost = ch.cost
	switch m {
	case operatorNone:
		if (op == opAdd || op == opSub || op == opMul) && (lt.kind == rtRange || rt.kind == rtRange) {
			return nil, resolvedType{}, noSetOpOverload()
		}
		return nil, resolvedType{}, noOperator(sym, named[0], named[1])
	case operatorAmbiguous:
		return nil, resolvedType{}, newError(AmbiguousFunction, fmt.Sprintf("operator is not unique: %s %s %s", rtName(named[0]), sym, rtName(named[1])))
	}
	// An integer or decimal operand of a float operator takes its implicit cast to the operator's
	// float type (builtin-registration.md §8 item 19), the hand path's cast node.
	rl, rr = floatSlotOperand(rl, lt, ch.at[0]), floatSlotOperand(rr, rt, ch.at[1])
	node, ty := bindReservedOperator(ch, rl, rr)
	// timestamptz ± interval shifts in the session zone (interval.md §5), so it depends on the
	// session zone — nonimmutable (42P17 in an index expression) — unless the interval is a constant
	// pure time-of-day span (index-dependencies.md).
	if ty.isTimestamptz() && !zonelessIntervalShift(rl, rr) {
		params.nonimmutable = true
	}
	return node, ty, nil
}

// resolveShift resolves an integer shift `<<` / `>>` (functions.md §2.1) over operands already
// resolved with no hint (fl, fr), neither a range. The count is an i32, so an untyped count (a string
// literal, NULL or $N) is read as one, as PostgreSQL's only candidates take it; an untyped left
// operand assumes the count's own type, which an operator takes only when that is i32. An error names
// the operand types as written, an untyped one unknown.
func resolveShift(s *scope, op binaryOp, lhs, rhs exprNode, fl, fr firstPass, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	sym := binaryOpSymbol(op)
	lUnknown := isUnknownLiteral(lhs) || lhs.Kind == exprParam
	rUnknown := isUnknownLiteral(rhs) || rhs.Kind == exprParam
	// Two untyped operands are 42725, as `+`'s are, a subquery's untyped column included.
	if (lUnknown || fl.ty.kind == rtNull) && (rUnknown || fr.ty.kind == rtNull) {
		return nil, resolvedType{}, ambiguousOperator(sym, true)
	}
	rl, lt, rr, rt := fl.node, fl.ty, fr.node, fr.ty
	named := [2]resolvedType{lt, rt}
	if lUnknown {
		named[0] = resolvedType{kind: rtNull}
	}
	if rUnknown {
		named[1] = resolvedType{kind: rtNull}
	}
	i32 := scalarInt32
	var err error
	switch {
	case rUnknown && lt.kind == rtInt:
		rr, rt, err = resolve(s, rhs, &i32, ag, params)
	case lUnknown && rt.kind == rtInt && rt.intTy == scalarInt32:
		rl, lt, err = resolve(s, lhs, &i32, ag, params)
	case lUnknown && rt.kind == rtInt:
		lt = resolvedType{kind: rtNull}
	}
	if err != nil {
		return nil, resolvedType{}, err
	}
	if lt.kind != rtInt && rt.kind != rtInt {
		// The symbol's other operators take ranges, which neither operand is.
		return nil, resolvedType{}, noOperator(sym, named[0], named[1])
	}
	return resolveArithmeticOperator(s, op, rl, lt, rr, rt, named, params)
}

// floatSlotOperand is operand node (of type t) as an operator slot of type at takes it: an integer
// or decimal in a float slot wrapped in its implicit cast to that float type (float.md §6), an f32
// in an f64 slot (interval * f64) widened, any other operand as it is.
func floatSlotOperand(node *rExpr, t, at resolvedType) *rExpr {
	if (isIntOrDecimalKind(t.kind) || (t.kind == rtFloat32 && at.kind == rtFloat64)) && isFloatKind(at.kind) {
		if st, ok := floatCommonType(at); ok {
			return castToFloat(node, t, st)
		}
	}
	return node
}

// comparisonOperatorNode is the node of a comparison (`= <> < > <= >=`) over a comparable operand
// pair (classifyComparable): the reserved operator the matcher chooses, bound; a pair of one type no
// operator takes as written, or no operator at all, compares by its type's own order (D8: a
// comparison never converts a type to another to compare it with itself).
func comparisonOperatorNode(s *scope, op binaryOp, rl *rExpr, lt resolvedType, rr *rExpr, rt resolvedType, params *paramTypes) *rExpr {
	ch, m := reservedOf(s).matchBinaryOperator(binaryOpSymbol(op), lt, rt)
	params.operatorCost = ch.cost
	a, b := operandOrSibling(lt, rt), operandOrSibling(rt, lt)
	oneType := resolvedTypeEqual(a, b)
	if m != operatorMatched || (oneType && !resolvedTypeEqual(ch.at[0], a)) {
		return &rExpr{kind: reCompare, op: op, lhs: rl, rhs: rr}
	}
	node, _ := bindReservedOperator(ch, rl, rr)
	return node
}

// distinctOperatorNode is the node of `IS [NOT] DISTINCT FROM` (the row name, negated for the NOT
// form) over a comparable operand pair: PostgreSQL resolves it through the `=` operator, so the `=`
// operator the matcher chooses gives the types its row's kernel runs at; a pair a comparison compares
// by its type's own order (comparisonOperatorNode's D8 rule) does the same here.
func distinctOperatorNode(s *scope, name string, negated bool, rl *rExpr, lt resolvedType, rr *rExpr, rt resolvedType) *rExpr {
	t := reservedOf(s)
	ch, m := t.matchBinaryOperator("=", lt, rt)
	a, b := operandOrSibling(lt, rt), operandOrSibling(rt, lt)
	if m == operatorMatched && (!resolvedTypeEqual(a, b) || resolvedTypeEqual(ch.at[0], a)) {
		for _, o := range t.byName[name] {
			if rk := o.kernelAt(ch.at[:]); rk != nil {
				return mustBindOperator(rk, rl, rr, scalarNone, 0)
			}
		}
	}
	return &rExpr{kind: reDistinct, lhs: rl, rhs: rr, negated: negated}
}

// bindReservedOperator binds the chosen reserved operator's kernel over its operands (the function
// the operator names, at the types it runs at), as a registration naming the kernel is bound, and
// gives its result type: the function's, or a polymorphic result's binding (a range set operation's
// range type).
func bindReservedOperator(ch operatorChoice, rl, rr *rExpr) (*rExpr, resolvedType) {
	k := ch.fn.ekernel
	result, ty := scalarNone, ch.at[0]
	var elem rangeElem
	for _, a := range ch.at {
		if a.kind == rtRange {
			elem, _ = rangeElemOfResolved(a.elem)
			ty = a
			break
		}
	}
	switch {
	case !ch.fn.generic():
		result, ty = ch.fn.result.nodeScalar(), ch.fn.result.resolved()
	case ch.fn.rule.kind == resultFixed:
		ty = ch.fn.rule.fixed.sig.resolved()
	}
	node, err := engineKernelBinders[k.name](kernelCall{k: k, ops: [2]*rExpr{rl, rr}, result: result, elem: elem})
	if err != nil {
		panic("BUG: operator kernel " + k.name + " failed to bind: " + err.Error())
	}
	return node, ty
}

// polymorphicOperator is the reserved operator of symbol whose operands are the pseudo-types f0 and
// f1 (a containment or positional operator over arrays or ranges, the operand pair's binding already
// checked by its resolver), bound at the operand types a and b.
func (t *reservedTier) polymorphicOperator(symbol, f0, f1 string, a, b resolvedType) operatorChoice {
	ops, fns := t.operatorRegistrations()
	for _, id := range t.operatorsSpelled(symbol) {
		if o := &ops[id]; !o.prefix && o.polymorphicSlots() == [2]string{f0, f1} {
			return operatorChoice{id: id, op: o, fn: &fns[o.fn], at: [2]resolvedType{a, b}}
		}
	}
	panic("BUG: no reserved operator " + symbol + "(" + f0 + ", " + f1 + ")")
}

// concatOperator is the first polymorphic reserved `||` operator, in registration order, whose
// pseudo-types bind the operand types tys (matchPoly), with the element type it binds; ok=false when
// none does (the array concatenations; array-functions.md §8.1).
func (t *reservedTier) concatOperator(tys []resolvedType) (operatorChoice, *resolvedType, bool) {
	ops, fns := t.operatorRegistrations()
	for _, id := range t.operatorsSpelled("||") {
		o := &ops[id]
		if o.prefix || o.left.concreteScalar() && o.right.concreteScalar() {
			continue
		}
		slots := o.polymorphicSlots()
		if elem, ok := matchPoly(slots[:], tys); ok {
			return operatorChoice{op: o, fn: &fns[o.fn], at: [2]resolvedType{tys[0], tys[1]}}, elem, true
		}
	}
	return operatorChoice{}, nil, false
}

// prefixOperatorFor is the reserved prefix operator of symbol taking an operand of type t exactly;
// ok=false when none does.
func (t *reservedTier) prefixOperatorFor(symbol string, ty resolvedType) (operatorChoice, bool) {
	ops, fns := t.operatorRegistrations()
	own, ok := sigOfResolved(ty)
	if !ok {
		return operatorChoice{}, false
	}
	for _, id := range t.operatorsSpelled(symbol) {
		if o := &ops[id]; o.prefix && own.equal(o.right.sig) {
			return operatorChoice{op: o, fn: &fns[o.fn], at: [2]resolvedType{ty}}, true
		}
	}
	return operatorChoice{}, false
}

// operatorChoice is the operator matcher's choice for a binary call: the reserved operator, its
// function (naming the kernel) and the operand types the operator runs at — its operand types, a
// polymorphic operand's bound type.
type operatorChoice struct {
	id   int // op's index in operatorRegistrations
	cost int // the coercion pass's cost of the choice: 0 for an exact match
	op   *hostOperatorEntry
	fn   *hostFuncEntry
	at   [2]resolvedType
}

// operatorMatch is how the operator matcher answered: one operator, none, or several equally good.
type operatorMatch uint8

const (
	operatorMatched operatorMatch = iota
	operatorNone
	operatorAmbiguous
)

// matchBinaryOperator chooses the reserved binary operator of symbol for operands of types lt and rt
// (rtNull for an unknown-typed operand: a bare NULL), as PostgreSQL's oper_select_candidate chooses
// among the operators of a name (builtin-registration.md §7 step 6c item 3): an operator taking
// exactly the operand types; with one unknown operand, one taking the other operand's type for both
// (PostgreSQL's binary_oper_exact); then the implicit-coercion pass over the operators whose operands
// the arguments reach through their implicit casts (arg-coercion.md §3), the cheapest winning and,
// among equally cheap ones, the one with the most operands taken as written. A polymorphic operator
// binds its pseudo-types (two ranges of one element type for anyrange × anyrange).
func (t *reservedTier) matchBinaryOperator(symbol string, lt, rt resolvedType) (operatorChoice, operatorMatch) {
	key, ok := operatorMemoKeyOf(symbol, lt, rt)
	if !ok {
		return t.matchBinaryOperatorUncached(symbol, lt, rt)
	}
	if v, hit := t.opMemo.Load(key); hit {
		return v.(operatorMemo).choice(t, lt, rt)
	}
	ch, m := t.matchBinaryOperatorUncached(symbol, lt, rt)
	memo := operatorMemo{match: m, id: -1}
	if m == operatorMatched {
		memo.id, memo.cost = ch.id, ch.cost
		memo.asWritten = resolvedTypeEqual(ch.at[0], lt) && resolvedTypeEqual(ch.at[1], rt)
		if !memo.asWritten && (!resolvedTypeEqual(ch.at[0], slotType(ch.op.left)) || !resolvedTypeEqual(ch.at[1], slotType(ch.op.right))) {
			// An answer the memo cannot restate: not memoized.
			return ch, m
		}
	}
	t.opMemo.Store(key, memo)
	return ch, m
}

// operatorMemoKey is a memoized operator question: a symbol over two built-in operand types (a
// typmod aside, which an operator's choice never reads: the answer runs the operands as written or
// at the operator's own types). An operand of a built-in type with no scalar member (uuid, json, …;
// builtin-registration.md §3.6 item 5) is its preloaded entry's name, with scalarNone.
type operatorMemoKey struct {
	symbol string
	l, r   scalarType
	lb, rb string
}

// operatorMemo is a memoized answer: the operator's id in operatorRegistrations (-1 for none) and
// whether it runs the operands as written or at its own operand types.
type operatorMemo struct {
	match     operatorMatch
	id        int
	cost      int
	asWritten bool
}

// operatorMemoKeyOf is the memo key of symbol over operands of types lt and rt, when both are
// built-in types (a typed operand of a scalar or preloaded type): an unknown operand, a
// host-registered type, an enum, an array, a range or a composite (whose answer reads more than its
// scalar) is not memoized. The reserved operators are process-wide and immutable, and the matcher
// reads a host-path operand only by its type's name (hostSigType.equal), so the answer is a pure
// function of the key; a host operator of the symbol is matched after them, outside the memo.
func operatorMemoKeyOf(symbol string, lt, rt resolvedType) (operatorMemoKey, bool) {
	l, lb, lok := operatorMemoOperand(lt)
	r, rb, rok := operatorMemoOperand(rt)
	return operatorMemoKey{symbol: symbol, l: l, r: r, lb: lb, rb: rb}, lok && rok
}

// operatorMemoOperand is one operand's part of a memo key: its scalar, or, for a built-in type with
// no scalar member, its entry's name. A host-registered type has neither: its names are a host's,
// not a fixed set the process-wide memo may grow by.
func operatorMemoOperand(t resolvedType) (scalarType, string, bool) {
	if st, ok := resolvedToScalar(t); ok {
		return st, "", true
	}
	if t.kind == rtHost && t.host.isPreloaded && t.host.scalar == scalarNone {
		return scalarNone, t.host.name, true
	}
	return scalarNone, "", false
}

// choice restates a memoized answer over the operands lt and rt.
func (m operatorMemo) choice(t *reservedTier, lt, rt resolvedType) (operatorChoice, operatorMatch) {
	if m.match != operatorMatched {
		return operatorChoice{}, m.match
	}
	ops, fns := t.operatorRegistrations()
	o := &ops[m.id]
	at := [2]resolvedType{lt, rt}
	if !m.asWritten {
		at = [2]resolvedType{slotType(o.left), slotType(o.right)}
	}
	return operatorChoice{id: m.id, cost: m.cost, op: o, fn: &fns[o.fn], at: at}, operatorMatched
}

// matchBinaryOperatorUncached is matchBinaryOperator without the memo.
func (t *reservedTier) matchBinaryOperatorUncached(symbol string, lt, rt resolvedType) (operatorChoice, operatorMatch) {
	ops, fns := t.operatorRegistrations()
	ids := t.operatorsSpelled(symbol)
	choice := func(id int, a, b resolvedType) operatorChoice {
		o := &ops[id]
		return operatorChoice{id: id, op: o, fn: &fns[o.fn], at: [2]resolvedType{a, b}}
	}
	exact := func(a, b resolvedType) (int, resolvedType, resolvedType, bool) {
		for _, id := range ids {
			o := &ops[id]
			if o.prefix {
				continue
			}
			if x, y, ok := operandsExactly(o, a, b); ok {
				return id, x, y, true
			}
		}
		return 0, resolvedType{}, resolvedType{}, false
	}
	lNull, rNull := lt.kind == rtNull, rt.kind == rtNull
	switch {
	case !lNull && !rNull:
		if id, a, b, ok := exact(lt, rt); ok {
			return choice(id, a, b), operatorMatched
		}
	case lNull && !rNull:
		if id, a, b, ok := exact(rt, rt); ok {
			return choice(id, a, b), operatorMatched
		}
	case rNull && !lNull:
		if id, a, b, ok := exact(lt, lt); ok {
			return choice(id, a, b), operatorMatched
		}
	}
	// The coercion pass.
	best, bestExact, found, tied := 0, 0, -1, false
	for _, id := range ids {
		o := &ops[id]
		if o.prefix || !o.left.concreteScalar() || !o.right.concreteScalar() {
			continue
		}
		cost, exactCount, ok := operandCoercion(lt, o.left.sig)
		if !ok {
			continue
		}
		c2, e2, ok := operandCoercion(rt, o.right.sig)
		if !ok {
			continue
		}
		cost += c2
		exactCount += e2
		switch {
		case found < 0 || cost < best || (cost == best && exactCount > bestExact):
			best, bestExact, found, tied = cost, exactCount, id, false
		case cost == best && exactCount == bestExact:
			tied = true
		}
	}
	switch {
	case found < 0:
		return operatorChoice{}, operatorNone
	case tied:
		return operatorChoice{}, operatorAmbiguous
	}
	o := &ops[found]
	ch := choice(found, slotType(o.left), slotType(o.right))
	ch.cost = best
	return ch, operatorMatched
}

// operandsExactly reports whether operator o takes operands of types a and b as they are, and the
// types it runs them at: its concrete operand types, or a polymorphic operator's bound ones.
func operandsExactly(o *hostOperatorEntry, a, b resolvedType) (resolvedType, resolvedType, bool) {
	if o.left.concreteScalar() && o.right.concreteScalar() {
		as, aok := sigOfResolved(a)
		bs, bok := sigOfResolved(b)
		return a, b, aok && bok && as.equal(o.left.sig) && bs.equal(o.right.sig)
	}
	if o.left.kind == slotAnyRange && o.right.kind == slotAnyRange && a.kind == rtRange && resolvedTypeEqual(a, b) {
		return a, b, true
	}
	return resolvedType{}, resolvedType{}, false
}

// operandCoercion is the cost of bringing an operand of type t to an operator's operand type to
// through an implicit cast (arg-coercion.md §3) and whether it is taken as written (1) or not (0);
// an unknown operand (rtNull) reaches any type at no cost. ok=false when no implicit cast reaches it.
func operandCoercion(t resolvedType, to hostSigType) (cost, exact int, ok bool) {
	if t.kind == rtNull {
		return 0, 0, true
	}
	own, ok := sigOfResolved(t)
	if !ok {
		return 0, 0, false
	}
	if own.equal(to) {
		return 0, 1, true
	}
	if own.isHost() || to.isHost() {
		return 0, 0, false
	}
	st, sok := resolvedToScalar(t)
	cost, _, ok = cheapestCoercion(argSource{kind: argTyped, scalar: st, scalarOK: sok, rt: t}, func(s scalarType) bool { return s == to.scalar })
	return cost, 0, ok
}

// zonelessIntervalShift reports whether a timestamptz ± interval pair (either order) never consults
// the session zone: its interval operand is a constant with zero months and days (a pure
// microsecond shift on the instant), so the expression depends on its arguments only
// (index-dependencies.md). A constant with a calendar field, or any non-constant interval, consults
// the session zone at eval (interval.md §5).
func zonelessIntervalShift(rl, rr *rExpr) bool {
	for _, e := range []*rExpr{rl, rr} {
		if e.kind == reConstInterval {
			if iv := e.literal.interval(); iv.Months == 0 && iv.Days == 0 {
				return true
			}
		}
	}
	return false
}
