package jed

// Prepare hooks (spec/design/builtin-registration.md §3.2 item 4; extensibility.md §4.2.8):
// PostgreSQL's fn_extra, made deterministic. A host function may register a hook that runs once when
// a call of it is resolved, with the call's resolved types and its constant arguments, and returns
// an opaque state the kernel reads on every call (HostContext.Prepared) — a pattern compiled once, a
// path parsed once. The hook is the function's own code under the function's facts:
//
//   - it runs at resolve, once per statement execution (a statement that calls one is never served
//     from the plan cache), so its state is never shared between statements;
//   - its charges are counted while it runs and charged to the statement's meter once, when the
//     call is first evaluated (the precompiled regular expression's rule, regex.md §5); a call
//     never evaluated charges nothing;
//   - its error is the call's error where execution first reaches the call, never at resolve: a
//     raise is never folded or hoisted (D7), and a call no row reaches raises nothing, as
//     PostgreSQL's fn_extra set up on a function's first call;
//   - folding and EXPLAIN are unchanged: a folded call charges its prepare to the fold, and a call
//     whose prepare failed is left as written, failing where it runs.

// HostPrepare is a host function's prepare hook (see [HostFunction.WithPrepare]). It runs once when
// a call of the function is resolved, with ctx describing the call: [HostContext.NumArgs],
// [HostContext.ArgType] and [HostContext.ResultType] give its types and [HostContext.ConstArg] the
// arguments the call passes as constants. It returns the state every kernel call of this call reads
// through [HostContext.Prepared]. ctx is valid only during the hook.
type HostPrepare func(ctx *HostContext) (any, error)

// hostPrepared is one call's prepare outcome, kept on its call node (hostCallInfo.prep): the state,
// or the hook's error, the units the hook charged, and whether they were charged to the statement
// yet (the one-shot flag of the first evaluation, as a precompiled regex's rxCompileCharged).
type hostPrepared struct {
	state   any
	err     error
	units   int64
	charged bool
}

// hostPrepareCall is what a prepare hook's context reads beyond the call's types: the call's
// constant arguments (isConst false where an argument is computed per row).
type hostPrepareCall struct {
	consts  []Value
	isConst []bool
}

// notInPrepare is the error of a context method a prepare hook may not use: what it reads or reserves
// would happen at resolve instead of where the statement's evaluation reaches it.
func (c *HostContext) notInPrepare(what string) error {
	return newError(FeatureNotSupported, c.who()+": a prepare hook cannot "+what)
}

// prepareHostCall runs host call node r's prepare hook, when its function has one (resolve's last
// step for a call or operator, after its input collation is recorded): it marks the statement
// uncacheable (the prepared state and the one-shot charge are this execution's) and attempt-unsafe
// (a discarded lane attempt could not give the one-shot charge back), collects the constant
// arguments, and runs the hook under a meter counting its charges, recording its state or error.
func prepareHostCall(s *scope, params *paramTypes, r *rExpr) {
	if r == nil || r.kind != reHostFunc {
		return
	}
	reg := hostRegistryOf(s)
	if reg == nil {
		return
	}
	fn := reg.function(r.index)
	if fn.prepare == nil || (r.hostInfo != nil && r.hostInfo.prep != nil) {
		return
	}
	if params != nil {
		params.uncacheable = true
		params.attemptUnsafe = true
	}
	info := r.hostInfo.own(fn.static)
	prep := &hostPrepared{}
	info.prep = prep
	r.hostInfo = info
	call := &hostPrepareCall{consts: make([]Value, len(r.sargs)), isConst: make([]bool, len(r.sargs))}
	db := s.catalog
	for i, a := range r.sargs {
		v, ok := constArgValue(db, a)
		if !ok {
			continue
		}
		if i < len(r.hostArgs) {
			// The value as the kernel receives it: converted to its slot's type.
			v, _ = coerceSigArg(r.hostArgs[i], v)
		}
		call.consts[i], call.isConst[i] = v, true
	}
	m := prepareMeter(db)
	ctx := HostContext{meter: m, db: db, fn: fn, coll: r.hostColl, info: info, prep: call}
	state, err := fn.prepare(&ctx)
	if err == nil {
		err = ctx.failed
	}
	prep.units = m.Accrued
	if err != nil {
		prep.err = err
		return
	}
	prep.state = state
}

// constArgValue is a call argument's value when the resolved node is a constant: a literal, NULL, a
// constant array, range, enum or host value, or an omitted parameter's default (finishHostCall writes
// it as one). ok=false for anything computed per row.
func constArgValue(db *engine, a *rExpr) (Value, bool) {
	switch a.kind {
	case reConstInt, reConstBool, reConstText, reConstDecimal, reConstTimestamp, reConstTimestamptz,
		reConstDate, reConstTime, reConstInterval, reConstFloat32, reConstFloat64, reConstJson,
		reConstJsonb, reConstJsonPath, reConstNull, reConstArray, reConstRange, reConstEnum,
		reConstHost, reConstBpchar:
	default:
		return Value{}, false
	}
	v, err := a.eval(nil, &evalEnv{exec: db}, newMeter())
	if err != nil {
		return Value{}, false
	}
	return v, true
}

// prepareMeter is the meter a prepare hook charges at resolve: unattached to the session's totals
// (the units reach the statement's meter at the call's first evaluation), with the cancellation of
// the session and a ceiling the statement's own — max_cost, or the lifetime budget's remainder when
// smaller — so a hook that charges without end stops part-way. Its units then trip the statement's
// own ceiling where they are charged.
func prepareMeter(db *engine) *costMeter {
	m := newMeter()
	if db == nil {
		return m
	}
	sess := &db.session
	m.cancel = sess.cancel
	limit := sess.maxCost
	if sess.lifetimeMaxCost > 0 && sess.lifetimeTotal != nil {
		rest := max(sess.lifetimeMaxCost-*sess.lifetimeTotal, 1)
		if limit <= 0 || rest < limit {
			limit = rest
		}
	}
	m.Limit = limit
	return m
}

// settle charges a call's prepare to the statement's meter at the call's first evaluation, guards,
// and returns the prepare's error (every evaluation of a call whose prepare failed fails with it).
func (p *hostPrepared) settle(m *costMeter) error {
	if !p.charged {
		p.charged = true
		m.Charge(p.units)
		if err := m.Guard(); err != nil {
			return err
		}
	}
	return p.err
}
