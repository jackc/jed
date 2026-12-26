package jed

// Plan-time constant folding (spec/design/planner.md §3.7). A resolved expression's maximal
// closed subtrees — an admitted interior node whose every operand is already a constant — are
// evaluated once, when the expression is resolved, and replaced by the constant they produce. The
// boolean connectives additionally drop a constant operand whose value cannot change the result.
//
// The pass is results-identical and never raises: an evaluation that fails (an error, the fold
// meter's ceiling) leaves its subtree as written, so the error still surfaces only where execution
// reaches it. It reads no row, parameter, session setting, clock, entropy, or catalog state: the
// admitted node kinds and value domain below exclude every kernel that could.

// foldCostLimit bounds one fold attempt's evaluation work (planner.md §3.7). An attempt that
// reaches it leaves its subtree unfolded.
const foldCostLimit = 10000

// foldConstants folds e in place and returns it (nil stays nil).
func foldConstants(s *scope, e *rExpr) *rExpr {
	if e == nil {
		return nil
	}
	foldNode(s.catalog, e)
	return e
}

// foldNode folds e's children first (bottom-up), then e itself.
func foldNode(db *engine, e *rExpr) {
	switch e.kind {
	case reSubquery, reInitPlan:
		// A subquery body is resolved — and folded — by its own planning; its IN operand is not.
		if e.lhs != nil {
			foldNode(db, e.lhs)
		}
		return
	}
	if e.operand != nil {
		foldNode(db, e.operand)
	}
	if e.lhs != nil {
		foldNode(db, e.lhs)
	}
	if e.rhs != nil {
		foldNode(db, e.rhs)
	}
	for _, a := range e.sargs {
		foldNode(db, a)
	}
	for _, arm := range e.caseArms {
		foldNode(db, arm.cond)
		foldNode(db, arm.result)
	}
	if e.caseEls != nil {
		foldNode(db, e.caseEls)
	}
	for _, b := range subscriptBounds(e) {
		foldNode(db, b)
	}
	if e.kind == reInList {
		foldInList(db, e)
		return
	}
	foldSelf(db, e)
}

// foldSelf folds e itself, its children already folded.
func foldSelf(db *engine, e *rExpr) {
	if !foldAdmitted(db, e) {
		return
	}
	if foldOperandsConstant(e) {
		env := &evalEnv{exec: db}
		m := newMeterWithLimit(foldCostLimit)
		// A prepared host call charges its prepare at its first evaluation (host_prepare.go): a fold
		// that leaves the call as written gives that first evaluation back to execution.
		var prep *hostPrepared
		if e.kind == reHostFunc && e.hostInfo != nil {
			prep = e.hostInfo.prep
		}
		charged := prep != nil && prep.charged
		v, err := e.eval(nil, env, m)
		if err == nil && !foldReservedScalar(m) && foldValueInDomain(v) && foldSizeOK(e, v) {
			c := valueToRExpr(v)
			if c.kind == reConstInt {
				c.result = foldedIntType(e)
			}
			*e = *c
			return
		}
		if prep != nil {
			prep.charged = charged
		}
	}
	foldConnective(e)
	pruneArms(e)
}

// foldedIntType is the type of the integer constant e folds to, where the node or its operands carry
// it, else scalarNone. CASE, COALESCE and GREATEST / LEAST take the widest of their operands'.
func foldedIntType(e *rExpr) scalarType {
	switch e.kind {
	case reCast, reNeg, reArith, reScalarFunc:
		return e.result
	case reCase:
		operands := []*rExpr{e.caseEls}
		for _, arm := range e.caseArms {
			operands = append(operands, arm.result)
		}
		return widestIntType(operands)
	case reCoalesce, reGreatestLeast:
		return widestIntType(e.sargs)
	}
	return scalarNone
}

func widestIntType(operands []*rExpr) scalarType {
	widest := scalarNone
	for _, o := range operands {
		if o == nil || o.kind != reConstInt || o.result == scalarNone {
			continue
		}
		if widest == scalarNone || o.result.Rank() > widest.Rank() {
			widest = o.result
		}
	}
	return widest
}

// foldInList folds a reInList (its operands already folded) exactly as its left-deep OR chain folds
// bottom-up (cost.md §7f). While the folded prefix is a single operand, the next chain node
// `prefix OR o` is folded as a reOr is — evaluated when both are constants, else reduced by
// foldConnective. Once the prefix is a chain it is no constant, so a node only drops a FALSE right
// operand. A list left with one operand becomes it.
func foldInList(db *engine, e *rExpr) {
	operands := e.sargs
	acc := make([]*rExpr, 0, len(operands))
	acc = append(acc, operands[0])
	for _, r := range operands[1:] {
		if len(acc) == 1 {
			node := &rExpr{kind: reOr, lhs: acc[0], rhs: r}
			foldSelf(db, node)
			if node.kind == reOr {
				acc = append(acc[:0], node.lhs, node.rhs)
			} else {
				acc = append(acc[:0], node)
			}
		} else if r.kind != reConstBool || r.cBool {
			acc = append(acc, r)
		}
	}
	if len(acc) == 1 {
		*e = *acc[0]
		return
	}
	e.sargs = acc
}

// foldConnective drops a constant operand of AND/OR that cannot change the value (planner.md §3.7):
// a left operand that decides the connective replaces it (the right operand is never evaluated, at
// run time either); a left operand that does not decide it leaves the right operand; a right
// operand that is the identity leaves the left. Each is exact under three-valued logic.
func foldConnective(e *rExpr) {
	if e.kind != reAnd && e.kind != reOr {
		return
	}
	decides := e.kind == reOr // TRUE decides OR, FALSE decides AND
	if e.lhs.kind == reConstBool {
		if e.lhs.cBool == decides {
			*e = rExpr{kind: reConstBool, cBool: decides}
		} else {
			*e = *e.rhs
		}
		return
	}
	if e.rhs.kind == reConstBool && e.rhs.cBool != decides {
		*e = *e.lhs
	}
}

// pruneArms prunes a CASE's or COALESCE's constant arms (planner.md §3.7), its operands already
// folded. CASE drops each arm whose condition is a constant FALSE or NULL; the first arm whose
// condition is a constant TRUE ends it, its result becoming the ELSE. COALESCE drops each constant
// NULL argument; the first non-NULL constant ends it. A CASE left with no arm becomes its ELSE, a
// COALESCE left with one argument becomes it and with none becomes NULL. A node whose type is
// decimal is left as written: it widens integer results, which its bare result would not.
func pruneArms(e *rExpr) {
	if e.caseDecimal {
		return
	}
	switch e.kind {
	case reCase:
		kept := make([]rCaseArm, 0, len(e.caseArms))
		for _, arm := range e.caseArms {
			if arm.cond.kind == reConstNull || (arm.cond.kind == reConstBool && !arm.cond.cBool) {
				continue
			}
			if arm.cond.kind == reConstBool && arm.cond.cBool {
				e.caseEls = arm.result
				break
			}
			kept = append(kept, arm)
		}
		if len(kept) == 0 {
			*e = *e.caseEls
			return
		}
		e.caseArms = kept
	case reCoalesce:
		kept := make([]*rExpr, 0, len(e.sargs))
		for _, a := range e.sargs {
			if a.kind == reConstNull {
				continue
			}
			kept = append(kept, a)
			if foldConstant(a) {
				break
			}
		}
		switch len(kept) {
		case 0:
			*e = rExpr{kind: reConstNull}
		case 1:
			*e = *kept[0]
		default:
			e.sargs = kept
		}
	}
}

// foldAdmitted is the admitted interior node set (planner.md §3.7).
func foldAdmitted(db *engine, e *rExpr) bool {
	switch e.kind {
	case reCast, reNeg, reNot, reArith, reCompare, reAnd, reOr, reIsNull, reDistinct,
		reCase, reCoalesce, reGreatestLeast, reArray, reLike, reCasing:
		return true
	case reScalarFunc, reArrayFunc, reVariadic, reWidthBucketArray, reDateTrunc:
		// A built-in function call whose registration is immutable (builtin-registration.md D7),
		// recorded at resolve; an array operator's reArrayFunc never is.
		return e.immutableCall
	case reHostFunc:
		// A host function, host operator or registered host cast whose function is declared
		// immutable (planner.md §3.7, layout-classes.md §4).
		reg := foldHostRegistry(db)
		// A set-returning function's call is a row source, never a value (host_srf.go).
		return reg != nil && e.hostEntry(reg).volatility == VolatilityImmutable && e.hostEntry(reg).scalar()
	case reCompositeCast:
		return hostIOCast(e)
	case reHostTypmod:
		// A host type's typmod coercion: typmod_apply is pure (host-types.md §2.5), and so is a typmod
		// input unless it reads the session (§5.1).
		return !e.hostTypmodEntry().typmodReadsSession
	}
	return false
}

// hostIOCast reports whether e is a host type's I/O cast (host-types.md §5.1): text → host runs the
// type's input, host → text its output; both immutable.
func hostIOCast(e *rExpr) bool {
	if e.kind != reCompositeCast {
		return false
	}
	if e.castElem != nil {
		// text → host runs the input, STABLE when it reads the session (host-types.md §5.1).
		return e.castElem.Host != nil && !e.castElem.Host.stableInput()
	}
	return e.operand.kind == reConstHost
}

// foldHostRegistry is the environment's host registry the fold calls host code through, or nil.
func foldHostRegistry(db *engine) *hostRegistry {
	if db == nil || db.session.env == nil {
		return nil
	}
	return db.hostRegistry()
}

// foldReservedScalar reports whether a fold evaluation reserved against the scalar-byte allowance
// (memory.md §3, max_scalar_bytes): an amplifying kernel (repeat, lpad, replace, a decimal
// transcendental, …). Such an evaluation is not folded: the allowance is a session setting, so its
// 54P04 must surface where execution reaches the call, under the session that runs it
// (planner.md §3.7).
func foldReservedScalar(m *costMeter) bool {
	return m.scalarBytes != nil && *m.scalarBytes > 0
}

// foldMaxCallBytes is the largest folded function-call value (planner.md §3.7), in payload bytes.
const foldMaxCallBytes = 1024

// foldSizeOK is the output-size bound on a folded function call (planner.md §3.7): a built-in
// call (|| included), and a host call or I/O cast (host code; a host value's payload is its body).
func foldSizeOK(e *rExpr, v Value) bool {
	switch e.kind {
	case reScalarFunc, reCasing, reArrayFunc, reVariadic, reWidthBucketArray, reDateTrunc,
		reHostFunc, reCompositeCast, reHostTypmod:
		return memPayloadBytes(v) <= foldMaxCallBytes
	}
	return true
}

// foldOperandsConstant reports whether every operand of an admitted node is a constant in the
// fold value domain.
func foldOperandsConstant(e *rExpr) bool {
	// Comparing or subtracting two resolved instants reads only their UTC microseconds.
	// Keep every other use of timestamptz outside the fold domain (planner.md §3.7).
	if (e.kind == reCompare || e.kind == reDistinct || e.kind == reArith && e.op == opSub) &&
		e.lhs.kind == reConstTimestamptz && e.rhs.kind == reConstTimestamptz {
		return true
	}
	// Text → date / timestamp / interval parses the clock-relative specials (date.md §6).
	if e.kind == reCast && (e.operand.kind == reConstText || e.operand.kind == reConstBpchar) &&
		(e.result.IsInterval() || (e.castElem != nil && e.castElem.Host == timestampHostType)) {
		return false
	}
	for _, c := range []*rExpr{e.operand, e.lhs, e.rhs, e.caseEls} {
		if c != nil && !foldConstant(c) {
			return false
		}
	}
	for _, a := range e.sargs {
		if !foldConstant(a) {
			return false
		}
	}
	for _, arm := range e.caseArms {
		if !foldConstant(arm.cond) || !foldConstant(arm.result) {
			return false
		}
	}
	return true
}

// foldConstant reports whether e is a constant node in the fold value domain.
func foldConstant(e *rExpr) bool {
	switch e.kind {
	case reConstNull, reConstInt, reConstBool, reConstText, reConstBpchar, reConstDecimal,
		reConstFloat32, reConstFloat64, reConstDate, reConstTimestamp, reConstInterval:
		return true
	case reConstHost:
		// A constant of a host type naming timestamptz_io is out, as a timestamptz constant is.
		return !e.cHost.zoneRendered()
	case reConstArray:
		return foldArrayInDomain(e.cArray)
	}
	return false
}

// foldValueInDomain is the fold value domain (planner.md §3.7): NULL, the integers, decimal,
// f32/f64, boolean, text, bytea, uuid, date, timestamp, interval, a host value, and arrays of those.
// timestamptz is out: nearly every operation over it reads the session time zone. So is a value of a
// host type naming timestamptz_io, whose render reads the zone as timestamptz's does (STABLE;
// builtin-registration.md §7 step 6c item 6c).
func foldValueInDomain(v Value) bool {
	switch v.kind {
	case ValNull, ValInt, ValBool, ValText, ValDecimal, ValFloat32, ValFloat64,
		ValDate, ValTimestamp, ValInterval:
		return true
	case ValHost:
		return !v.zoneRendered()
	case ValArray:
		return foldArrayInDomain(v.arrayVal())
	}
	return false
}

func foldArrayInDomain(a *ArrayVal) bool {
	for _, el := range a.Elements {
		if el.kind == ValArray || !foldValueInDomain(el) {
			return false
		}
	}
	return true
}
