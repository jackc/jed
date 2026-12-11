package jed

import (
	"errors"
	"fmt"
	"slices"
)

// Aggregate- and window-function resolution (spec/design/aggregates.md). This file resolves the
// aggregate/window family of function calls against a scope: plain and DISTINCT/FILTER aggregates
// (resolveAggregate), ordered-set and hypothetical-set aggregates (resolveOrderedSetAggregate/
// resolveHypotheticalSetAggregate), GROUPING(), window calls and their OVER clause
// (resolveWindowCall/resolveWindowDef), and frame-bound resolution (resolveFrame/resolveIntBound/
// resolveRangeBound). Accumulation and detection live in aggregate.go.

// resolveAggregate resolves an aggregate call into a synthetic-row reference, collecting its
// aggSpec. Valid only in collect mode; in Forbidden mode (WHERE/ON/nested) it is 42803. The
// operand resolves in a fresh Forbidden sub-context (a nested aggregate is 42803; its columns
// resolve against the real row). The result type follows the PG widening (aggregates.md §3).
// rejectOuterLevelAggregate rejects an OUTER-LEVEL aggregate (spec/design/grammar.md §26): an aggregate
// inside a subquery whose aggregated arguments — operand, FILTER, in-aggregate ORDER BY keys,
// hypothetical-set WITHIN GROUP keys — read enclosing-query columns and none of the subquery's own.
// PostgreSQL evaluates such an aggregate in the enclosing query (`SELECT (SELECT max(t.a)) FROM t` is one
// row); jed does not, and aggregating it per subquery row would silently answer differently, so it is
// 42803. before is len(ag.specs) before the call: a reused (deduplicated) spec was checked when first
// collected. A nested subquery in the arguments is conservatively treated as reading the subquery's own
// level.
func rejectOuterLevelAggregate(ag *aggCtx, before int) error {
	if len(ag.specs) <= before {
		return nil
	}
	sp := &ag.specs[len(ag.specs)-1]
	var stack []*rExpr
	push := func(e *rExpr) {
		if e != nil {
			stack = append(stack, e)
		}
	}
	push(sp.operand)
	push(sp.filter)
	if sp.order != nil {
		for _, k := range sp.order.keys {
			push(k)
		}
	}
	if sp.hypo != nil {
		for _, k := range sp.hypo.keys {
			push(k)
		}
	}
	outer := false
	for len(stack) > 0 {
		e := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch e.kind {
		case reColumn, reSubquery:
			return nil
		case reOuterColumn:
			outer = true
		}
		for _, c := range rexprChildren(e) {
			push(c)
		}
	}
	if outer {
		return newError(GroupingError, "an aggregate whose arguments reference only outer-query columns (an outer-level aggregate) is not supported")
	}
	return nil
}

// aggregateMatcherPath routes a built-in aggregate's call through the aggregate matcher over its
// reserved registrations (resolveAggregateCall) instead of the catalog rows; the cross-check flips
// it (builtin-registration.md §7 step 6c item 3).
var aggregateMatcherPath = false

// reservedAggregatePlan is hostAggregatePlan for a call the aggregate matcher resolved, then a
// DISTINCT call's equality check over its argument types (42883 for json).
func reservedAggregatePlan(h *hostAggEntry, result resolvedType, distinct bool) (aggPlan, resolvedType, *hostAggEntry, []resolvedType, error) {
	plan, rt, host, jsonTypes, err := hostAggregatePlan(h, result)
	if err == nil && distinct {
		for _, t := range h.argResolved() {
			if err := rejectJSONDistinct(t); err != nil {
				return 0, resolvedType{}, nil, nil, err
			}
		}
	}
	return plan, rt, host, jsonTypes, err
}

func resolveAggregate(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if !ag.collecting {
		return nil, resolvedType{}, newError(GroupingError, "aggregate functions are not allowed here")
	}
	name := fc.Name
	sub := &aggCtx{collecting: false}
	var (
		plan      aggPlan
		operand   *rExpr
		result    resolvedType
		jsonTypes []resolvedType
	)
	// json[b]_object_agg[_unique] take TWO operands (key, value) — resolve both and encode as a Row
	// operand for the single-operand aggregate framework (the fold splits the composite back out).
	if reservedOf(s).isPlainHandAggregate(name) {
		if fc.Star || len(fc.Args) != 2 {
			return nil, resolvedType{}, noAggOverload(name)
		}
		rk, kt, err := resolve(s, *fc.Args[0], nil, sub, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		rv, vt, err := resolve(s, *fc.Args[1], nil, sub, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		// The name's aggregate kernel gives the accumulator plan and the result type
		// (builtin-registration.md §7 step 6c item 1 (c)).
		k := reservedOf(s).handAggregateKernel(name, []resolvedType{kt, vt})
		if k == nil {
			return nil, resolvedType{}, noAggOverload(name)
		}
		objPlan, result := k.bind(kt)
		// DISTINCT de-duplicates the (key, value) pair, so both need an equality (json has none).
		if fc.Distinct {
			if err := rejectJSONDistinct(kt); err != nil {
				return nil, resolvedType{}, err
			}
			if err := rejectJSONDistinct(vt); err != nil {
				return nil, resolvedType{}, err
			}
		}
		var order *aggOrder
		if fc.AggOrder != nil {
			if order, err = resolveAggOrder(s, fc.AggOrder, fc.Distinct, fc.Args, []*rExpr{rk, rv}, params); err != nil {
				return nil, resolvedType{}, err
			}
		}
		filter, err := resolveAggFilter(s, fc.Filter, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		// The key/value pair travels as one Row operand; DISTINCT dedups that pair, FILTER and the
		// in-aggregate ORDER BY apply as for any aggregate.
		operand := &rExpr{kind: reRow, sargs: []*rExpr{rk, rv}}
		slot := len(ag.groupKeys) + len(ag.specs)
		ag.specs = append(ag.specs, aggSpec{plan: objPlan, operand: operand, distinct: fc.Distinct, filter: filter, order: order, jsonTypes: []resolvedType{kt, vt}})
		return &rExpr{kind: reColumn, index: slot}, result, nil
	}
	var argNodes []*rExpr
	var host *hostAggEntry
	if aggregateMatcherPath && reservedOf(s).isAggregateName(name) {
		// A built-in aggregate: its reserved registrations and the host aggregates of its name,
		// through the aggregate matcher (builtin-registration.md §7 step 6c item 3).
		var err error
		if operand, argNodes, result, host, err = resolveAggregateCall(s, fc, sub, params, nil, nil, true); err != nil {
			return nil, resolvedType{}, err
		}
		if plan, result, host, jsonTypes, err = reservedAggregatePlan(host, result, fc.Distinct); err != nil {
			return nil, resolvedType{}, err
		}
	} else if fc.Star && !reservedOf(s).aggregateHasStar(name) && len(hostRegistryOf(s).aggregateOverloads(name, 0)) > 0 {
		// A host aggregate of no arguments, called as name(*) (count(*)'s form).
		var err error
		if operand, argNodes, result, host, err = resolveHostAggregate(s, fc, sub, params, nil, nil); err != nil {
			return nil, resolvedType{}, err
		}
		if plan, result, host, jsonTypes, err = hostAggregatePlan(host, result); err != nil {
			return nil, resolvedType{}, err
		}
	} else if fc.Star {
		// Only COUNT has a star overload (aggregates.md §5); SUM(*) is sum() with no argument, 42883.
		if !reservedOf(s).aggregateHasStar(name) {
			return nil, resolvedType{}, noZeroArgFunction(name)
		}
		plan, result = reservedOf(s).starAggregate(name).kernelAt(resolvedType{}).bind(resolvedType{})
	} else if !reservedOf(s).isAggregateName(name) {
		// A host aggregate's name alone (extensibility.md §4.2.3). As for a built-in, an argument may
		// not contain a window function (window.md §7).
		for _, a := range fc.Args {
			if exprHasWindow(*a) {
				return nil, resolvedType{}, newError(GroupingError, "aggregate function calls cannot contain window function calls")
			}
		}
		var err error
		if operand, argNodes, result, host, err = resolveHostAggregate(s, fc, sub, params, nil, nil); err != nil {
			return nil, resolvedType{}, err
		}
		if plan, result, host, jsonTypes, err = hostAggregatePlan(host, result); err != nil {
			return nil, resolvedType{}, err
		}
	} else if len(fc.Args) >= 2 {
		// A multi-argument aggregate (string_agg — aggregates.md §23): its arguments travel as one Row
		// operand, which the fold splits back out.
		args, tys, desc, err := resolveAggArgs(s, fc, sub, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if desc == nil {
			// No built-in overload: the host aggregates of the name (resolveAggArgs returns none
			// otherwise), then the built-in overloads over host arguments converted.
			if operand, argNodes, result, host, err = resolveHostAggregate(s, fc, sub, params, args, tys); err != nil {
				if !isUndefinedFunction(err) {
					return nil, resolvedType{}, err
				}
				cargs, ctys, cdesc, cerr := convertedAggArgs(s, fc, args, tys, sub, params)
				if cerr != nil {
					return nil, resolvedType{}, cerr
				}
				if cdesc == nil {
					return nil, resolvedType{}, err
				}
				args, tys, desc, host = cargs, ctys, cdesc, nil
			}
		}
		if desc == nil {
			if plan, result, host, jsonTypes, err = hostAggregatePlan(host, result); err != nil {
				return nil, resolvedType{}, err
			}
		} else {
			plan, result = desc.kernelAt(tys[0]).bind(tys[0])
			operand, argNodes = &rExpr{kind: reRow, sargs: args}, args
		}
		if fc.Distinct && host == nil {
			for _, t := range tys {
				if err := rejectJSONDistinct(t); err != nil {
					return nil, resolvedType{}, err
				}
			}
		}
	} else {
		// One operand, resolved in a fresh Forbidden sub-context. The registry validates the
		// (surface, operand-family) overload exists (else 42883) and yields its result code; the
		// plan + result type follow from it (the PG widening).
		arg, err := aggArg(fc)
		if err != nil {
			return nil, resolvedType{}, err
		}
		// An aggregate's argument may not contain a window function (PG 42803 — window.md §7): the
		// window stage runs AFTER aggregation, so a window result cannot be folded into an aggregate.
		if exprHasWindow(arg) {
			return nil, resolvedType{}, newError(GroupingError, "aggregate function calls cannot contain window function calls")
		}
		r, t, err := resolve(s, arg, nil, sub, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		desc := reservedOf(s).lookupAggregateOverload(name, t)
		var hostErr error
		if desc == nil && hostRegistryOf(s).isAggregate(name) {
			// No built-in overload: a host aggregate of the built-in name (sum over a host type).
			if operand, argNodes, result, host, err = resolveHostAggregate(s, fc, sub, params, []*rExpr{r}, []resolvedType{t}); err == nil {
				if plan, result, host, jsonTypes, err = hostAggregatePlan(host, result); err != nil {
					return nil, resolvedType{}, err
				}
				collation, err := minmaxCollation(s, plan, fc.Args, result)
				if err != nil {
					return nil, resolvedType{}, err
				}
				return collectAggSpec(s, fc, ag, params, aggSpec{plan: plan, operand: operand, distinct: fc.Distinct, collation: collation, jsonTypes: jsonTypes, host: host}, argNodes, result)
			} else if !isUndefinedFunction(err) {
				return nil, resolvedType{}, err
			}
			hostErr, host = err, nil
		}
		if desc == nil {
			// A host argument converted into the built-in overloads' family (host-types.md §5.2).
			desc, r, t = convertedAggOverload(s, name, r, t, params)
		}
		if desc == nil {
			if hostErr != nil {
				return nil, resolvedType{}, hostErr
			}
			return nil, resolvedType{}, noAggOverload(name)
		}
		if err := checkPolymorphicAggOperand(desc, t); err != nil {
			return nil, resolvedType{}, err
		}
		plan, result = desc.kernelAt(t).bind(t)
		// MIN/MAX need an order: a non-comparable type has none (json, jsonpath, a host type
		// registered not comparable — layout-classes.md §13.3), PostgreSQL's missing overload.
		if (plan == planMin || plan == planMax) && !t.equatable() {
			return nil, resolvedType{}, noAggOverload(name)
		}
		operand = r
		// A JSON aggregate converts each input by its static type (json-sql-functions.md §4).
		if isJSONAggPlan(plan) {
			jsonTypes = []resolvedType{t}
		}
		if fc.Distinct {
			if err := rejectJSONDistinct(t); err != nil {
				return nil, resolvedType{}, err
			}
		}
	}
	collation, err := minmaxCollation(s, plan, fc.Args, result)
	if err != nil {
		return nil, resolvedType{}, err
	}
	return collectAggSpec(s, fc, ag, params, aggSpec{plan: plan, operand: operand, distinct: fc.Distinct, collation: collation, jsonTypes: jsonTypes, host: host}, argNodes, result)
}

// collectAggSpec finishes an aggregate call whose plan and operand are resolved: its in-aggregate
// ORDER BY (aggregates.md §22 — resolved after the overload, like PG) and FILTER, then the spec is
// collected and the call resolves to its synthetic-row slot.
func collectAggSpec(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes, spec aggSpec, argNodes []*rExpr, result resolvedType) (*rExpr, resolvedType, error) {
	if fc.AggOrder != nil {
		if argNodes == nil && spec.operand != nil {
			argNodes = []*rExpr{spec.operand}
		}
		var err error
		if spec.order, err = resolveAggOrder(s, fc.AggOrder, fc.Distinct, fc.Args, argNodes, params); err != nil {
			return nil, resolvedType{}, err
		}
	}
	var err error
	if spec.filter, err = resolveAggFilter(s, fc.Filter, params); err != nil {
		return nil, resolvedType{}, err
	}
	// Aggregate results follow the group-key values in the synthetic row.
	slot := len(ag.groupKeys) + len(ag.specs)
	ag.specs = append(ag.specs, spec)
	return &rExpr{kind: reColumn, index: slot}, result, nil
}

// resolveHostAggregate resolves an aggregate call against the host aggregates of its name and arity
// (extensibility.md §4.2.3 "Resolution"), by a host function's rules: an exact match, the coercion
// pass (an unknown argument adopting its slot), then the bare string literals read as unknown. rargs
// and tys are the arguments as the built-in attempt resolved them, or nil to resolve them here, in
// sub. It returns the operand
// (the argument, or a Row of them), the argument nodes, the result type and the entry. DISTINCT needs
// equatable argument types (42883, as for a built-in); no match is 42883.
func resolveHostAggregate(s *scope, fc *funcCallExpr, sub *aggCtx, params *paramTypes, rargs []*rExpr, tys []resolvedType) (*rExpr, []*rExpr, resolvedType, *hostAggEntry, error) {
	return resolveAggregateCall(s, fc, sub, params, rargs, tys, false)
}

// resolveAggregateCall resolves an aggregate call against its candidates — with reserved, the
// reserved registrations of its name and arity (registerReservedAggregates, builtin-registration.md
// §7 step 6c item 3), then the host aggregates' — by a host function's rules (matchScalarCall's): a
// reserved registration matching exactly (each argument its slot's type, or a polymorphic slot over
// typed arguments), a host signature matching exactly, the coercion pass over every candidate (a tie
// going to the earliest tier, D1 item 2), then the bare string literals read as unknown. rargs and
// tys are the arguments already resolved, or nil to resolve them here, in sub, each refused when it
// holds a window function (window.md §7). It returns the operand (the argument, or a Row of them),
// the argument nodes, the result type and the entry. DISTINCT needs equatable argument types (42883,
// as for a built-in); no match is 42883.
func resolveAggregateCall(s *scope, fc *funcCallExpr, sub *aggCtx, params *paramTypes, rargs []*rExpr, tys []resolvedType, reserved bool) (*rExpr, []*rExpr, resolvedType, *hostAggEntry, error) {
	name := fc.Name
	reg := hostRegistryOf(s)
	var cands []*hostAggEntry
	if reserved {
		cands = reg.reservedTier().aggregateEntries(name, len(fc.Args))
	}
	nres := len(cands)
	hostIDs := reg.aggregateOverloads(name, len(fc.Args))
	for _, id := range hostIDs {
		cands = append(cands, reg.aggregate(id))
	}
	if reserved && !fc.Star && len(fc.Args) == 0 && len(cands) == 0 {
		_, err := aggArg(fc)
		return nil, nil, resolvedType{}, nil, err
	}
	if !fc.Star && len(fc.Args) == 0 && len(cands) > 0 {
		// PostgreSQL's 42809: a parameterless aggregate is called name(*).
		return nil, nil, resolvedType{}, nil, newError(WrongObjectType, name+"(*) must be used to call a parameterless aggregate function")
	}
	if rargs == nil {
		rargs = make([]*rExpr, len(fc.Args))
		tys = make([]resolvedType, len(fc.Args))
		for i, a := range fc.Args {
			if reserved && exprHasWindow(*a) {
				return nil, nil, resolvedType{}, nil, newError(GroupingError, "aggregate function calls cannot contain window function calls")
			}
			r, t, err := resolveArg(s, *a, nil, sub, params)
			if err != nil {
				return nil, nil, resolvedType{}, nil, err
			}
			rargs[i], tys[i] = r, t
		}
	}
	literals := bareStringLiterals(fc.Args)
	hostArg := false
	for _, t := range tys {
		hostArg = hostArg || isHostRegistered(t)
		if t.kind != rtNull {
			continue
		}
		for _, c := range cands[:nres] {
			if c.ekernel != nil && c.ekernel.result.polymorphic == "anyarray" {
				// array_agg is PostgreSQL's array_agg(anynonarray) and array_agg(anyarray): an
				// unknown argument matches both, 42725.
				return nil, nil, resolvedType{}, nil, ambiguousFuncOverload(name)
			}
		}
	}
	ids := make([]int, len(cands))
	for k := range ids {
		ids[k] = k
	}
	sigOf := func(k int) []hostSigType { return cands[k].argTypes }
	genOf := func(k int) *hostFuncEntry { return cands[k].gen }
	tierOf := func(k int) int {
		if k < nres {
			return reservedTierRank
		}
		return reg.aggregateTier(hostIDs[k-nres])
	}
	if nres == 0 {
		hostTiers := aggregateTiers(reg, hostIDs)
		tierOf = nil
		if hostTiers != nil {
			tierOf = func(k int) int { return hostTiers(hostIDs[k]) }
		}
	}
	concrete := func(from, to int) []int {
		var out []int
		for _, k := range ids[from:to] {
			if cands[k].gen == nil {
				out = append(out, k)
			}
		}
		return out
	}
	var call *genericCall
	// A reserved registration matching exactly: each argument its slot's type, or a polymorphic
	// registration (count, min, array_agg, json_agg), which takes its argument as resolved — an
	// unknown one too, as the built-in aggregates always have (min(NULL), json_agg('a')).
	id, ok := hostExactSigMatch(sigOf, concrete(0, nres), tys)
	asResolved := false
	for _, k := range ids[:nres] {
		if !ok && cands[k].gen != nil {
			id, ok, asResolved = k, true, true
		}
	}
	if !ok {
		// A host signature matching exactly; a generic entry (a container state or result) binds
		// through the coercion pass.
		id, ok = hostExactSigMatch(sigOf, concrete(nres, len(ids)), tys)
	}
	if !ok {
		// A database aggregate over a database type, an array or a range matches its arguments'
		// types exactly (builtin-registration.md D12b).
		for _, k := range ids[nres:] {
			if a := cands[k]; a.argRTs != nil && resolvedTypesEqual(a.argRTs, tys) {
				id, ok = k, true
				break
			}
		}
	}
	if !ok {
		chosen, _, matched, err := matchCoerced(s, fc, ids, sigOf, genOf, nil, false, rargs, tys, sub, params, tierOf)
		if err != nil {
			return nil, nil, resolvedType{}, nil, err
		}
		id, ok, call = chosen.host, matched, chosen.call
	}
	if !ok {
		if literals != nil {
			var err error
			if id, call, ok, err = matchHostLiteral(s, fc, ids, sigOf, genOf, nil, rargs, tys, literals, false, sub, params, tierOf); err != nil {
				return nil, nil, resolvedType{}, nil, err
			}
		}
	}
	if !ok {
		if fc.Star {
			// name(*) is a call of name() (aggregates.md §5).
			return nil, nil, resolvedType{}, nil, noZeroArgFunction(name)
		}
		return nil, nil, resolvedType{}, nil, noAggOverload(name)
	}
	// The call's own entry: a generic aggregate's types as the call bound them, and the call's types
	// and input collation for its context (HostContext.ArgType, Collation).
	h := cands[id]
	isReserved := id < nres
	// PostgreSQL's checks once the undivided argument list has chosen an aggregate (parse_func.c).
	if h.orderedSet && fc.WithinGroup == nil {
		return nil, nil, resolvedType{}, nil, newError(WrongObjectType, "WITHIN GROUP is required for ordered-set aggregate "+name)
	}
	if !h.orderedSet && fc.WithinGroup != nil {
		return nil, nil, resolvedType{}, nil, newError(WrongObjectType, name+" is not an ordered-set aggregate, so it cannot have WITHIN GROUP")
	}
	if asResolved {
		// The kernel decides the result over the arguments as resolved (hostAggregatePlan).
		c := *h
		_, rt := c.eagg.bind(tys[0])
		c.argRTs, c.resultRT = slices.Clone(tys), &rt
		h = &c
	} else if h.gen != nil {
		if call == nil {
			return nil, nil, resolvedType{}, nil, noAggOverload(name)
		}
		bound, err := h.bindCall(reg, call.ctys, call.result)
		if err != nil {
			return nil, nil, resolvedType{}, nil, err
		}
		h = bound
	} else {
		c := *h
		h = &c
	}
	// A reserved aggregate's kernel reads no call context: min and max take their collation from
	// minmaxCollation, as the built-in always has.
	if !isReserved {
		h.info = callInfoOf(h.argResolved(), h.resultType())
		sigs := make([]hostSigType, len(h.argTypes))
		for i, t := range h.argTypes {
			sigs[i] = t
			if t == noSig {
				sigs[i], _ = sigOfResolved(h.argResolved()[i])
			}
		}
		coll, err := hostInputCollation(s, sigs, fc.Args)
		if err != nil {
			return nil, nil, resolvedType{}, nil, err
		}
		h.coll = coll
		if h.moving != nil {
			m := *h.moving
			m.info, m.coll = h.info, h.coll
			h.moving = &m
		}
	}
	if fc.Distinct && !isReserved {
		// (A reserved aggregate's is checked once its plan is bound, reservedAggregatePlan: min
		// over json is 42883 first.)
		for _, t := range h.argResolved() {
			if err := rejectJSONDistinct(t); err != nil {
				return nil, nil, resolvedType{}, nil, err
			}
		}
	}
	if isReserved && hostArg && h.gen == nil {
		// A host argument converted through its registered implicit cast: the cast's host code
		// runs per row, which a discarded lane attempt cannot take back (cost.md §6.1).
		params.attemptUnsafe = true
	}
	// The host code runs per row: a discarded lane attempt cannot take it back (cost.md §6.1). An
	// engine kernel's accumulator is the built-in's, which runs none.
	if h.ekernel == nil {
		params.attemptUnsafe = true
	}
	var operand *rExpr
	switch {
	case len(rargs) == 1:
		operand = rargs[0]
	case len(rargs) > 1:
		operand = &rExpr{kind: reRow, sargs: rargs}
	}
	return operand, rargs, h.resultType(), h, nil
}

// resolveHostOrderedSet resolves a call of a host ordered-set aggregate, or a WITHIN GROUP call of a
// host aggregate's name (extensibility.md §4.2.11), by PostgreSQL's rules (parse_func.c): the call
// resolves on its direct arguments followed by its WITHIN GROUP keys, as one argument list, against
// the aggregates of the name; the chosen one decides the rest. An ordered-set aggregate called without
// WITHIN GROUP is 42809, and a plain one called with it is 42809 (a list that matches nothing is
// 42883 either way); a direct-argument count other than the declaration's is 42883; OVER is 0A000;
// DISTINCT is 42601. The direct arguments resolve in the grouped context — evaluated once per group,
// so a non-grouped column in one is 42803 and so is an aggregate — and the keys per input row; the
// call folds as an in-aggregate ORDER BY does, its order keys and operand both the aggregated
// arguments as the call converted them, sorted by each key's direction, NULL placement and collation.
func resolveHostOrderedSet(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	name := fc.Name
	sub := &aggCtx{collecting: false}
	if fc.WithinGroup == nil {
		// An ordered-set aggregate's name without WITHIN GROUP: 42809 when the arguments match one
		// (resolveHostAggregate), else 42883.
		if _, _, _, _, err := resolveHostAggregate(s, fc, sub, params, nil, nil); err != nil {
			return nil, resolvedType{}, err
		}
		return nil, resolvedType{}, newError(WrongObjectType, "WITHIN GROUP is required for ordered-set aggregate "+name)
	}
	if fc.Distinct {
		return nil, resolvedType{}, newError(SyntaxError, "cannot use DISTINCT with WITHIN GROUP")
	}
	nd := len(fc.Args)
	if fc.Star {
		nd = 0 // name(*) WITHIN GROUP (…): no direct argument, as PostgreSQL reads it
	}
	args := make([]*exprNode, 0, nd+len(fc.WithinGroup))
	rargs := make([]*rExpr, 0, nd+len(fc.WithinGroup))
	tys := make([]resolvedType, 0, nd+len(fc.WithinGroup))
	reg := hostRegistryOf(s)
	var grouped error // a direct argument's ungrouped column (42803), reported once the call resolves
	for _, a := range fc.Args[:nd] {
		// A direct argument is evaluated once per group, before the fold: an aggregate or a window
		// function inside one is 42803 (PostgreSQL), and it resolves in the grouped context.
		if exprHasAggregate(*a, reg) {
			return nil, resolvedType{}, newError(GroupingError, "aggregate function calls cannot be nested")
		}
		if exprHasWindow(*a) {
			return nil, resolvedType{}, newError(GroupingError, "aggregate function calls cannot contain window function calls")
		}
		r, t, err := resolveArg(s, *a, nil, ag, params)
		if err != nil && errState(err) == GroupingError && grouped == nil {
			// An ungrouped column: PostgreSQL resolves the call first and reports this after
			// (42883, 42809 and 0A000 take precedence), so type it per row for now.
			grouped = err
			r, t, err = resolveArg(s, *a, nil, sub, params)
		}
		if err != nil {
			return nil, resolvedType{}, err
		}
		args, rargs, tys = append(args, a), append(rargs, r), append(tys, t)
	}
	sorts := make([]keySort, len(fc.WithinGroup))
	for i := range fc.WithinGroup {
		key := &fc.WithinGroup[i]
		if key.Expr != nil && exprHasWindow(*key.Expr) {
			return nil, resolvedType{}, newError(GroupingError, "aggregate function calls cannot contain window function calls")
		}
		knode, ktype, ks, err := resolveAggSortKey(s, key, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		kexpr := aggSortKeyExpr(key)
		args, rargs, tys, sorts[i] = append(args, &kexpr), append(rargs, knode), append(tys, ktype), ks
	}
	call := *fc
	call.Args, call.Star = args, false
	if fc.ArgNames != nil {
		call.ArgNames = append(append([]*string(nil), fc.ArgNames[:nd]...), make([]*string, len(fc.WithinGroup))...)
	}
	_, argNodes, result, host, err := resolveHostAggregate(s, &call, sub, params, rargs, tys)
	if err != nil {
		return nil, resolvedType{}, err
	}
	if host.numDirect != nd {
		// PostgreSQL's check after resolving the undivided list: the division must be the declared one.
		return nil, resolvedType{}, noAggOverload(name)
	}
	if fc.Over != nil || fc.OverName != "" {
		return nil, resolvedType{}, newError(FeatureNotSupported, "OVER is not supported for ordered-set aggregate "+name)
	}
	if !ag.collecting {
		return nil, resolvedType{}, newError(GroupingError, "aggregate functions are not allowed here")
	}
	if grouped != nil {
		return nil, resolvedType{}, grouped
	}
	aggregated := argNodes[nd:]
	order := &aggOrder{keys: aggregated, sorts: sorts}
	for i, t := range host.argResolved()[nd:] {
		if !t.equatable() {
			return nil, resolvedType{}, newError(UndefinedFunction, "could not identify an ordering operator for type "+rtName(t)).
				hinted(hintNoOrderingOperator)
		}
		if !t.collatable() {
			order.sorts[i].collation = nil
		}
	}
	operand := aggregated[0]
	if len(aggregated) > 1 {
		operand = &rExpr{kind: reRow, sargs: aggregated}
	}
	filter, err := resolveAggFilter(s, fc.Filter, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	slot := len(ag.groupKeys) + len(ag.specs)
	ag.specs = append(ag.specs, aggSpec{plan: planHostAgg, operand: operand, filter: filter, order: order, host: host, direct: argNodes[:nd]})
	return &rExpr{kind: reColumn, index: slot}, result, nil
}

// rejectJSONDistinct: DISTINCT de-duplicates an aggregate's argument by equality, and json has none
// (PG ships no equality opclass — json.md §5), so a DISTINCT aggregate over a json argument is 42883,
// the same rule SELECT DISTINCT applies to a json output column.
func rejectJSONDistinct(t resolvedType) error {
	if !t.equatable() {
		return newError(UndefinedFunction, "could not identify an equality operator for type "+rtName(t)).noHint()
	}
	return nil
}

// resolveAggFilter resolves an aggregate's FILTER (WHERE cond) (aggregates.md §11): a per-row
// predicate over the input row with aggregates FORBIDDEN (an aggregate inside FILTER is 42803); a
// non-boolean condition (an untyped NULL is allowed — always unknown, folds no row) is 42804. nil
// when the call has no FILTER.
func resolveAggFilter(s *scope, filter *exprNode, params *paramTypes) (*rExpr, error) {
	if filter == nil {
		return nil, nil
	}
	fsub := &aggCtx{collecting: false}
	rf, ft, err := resolve(s, *filter, nil, fsub, params)
	if err != nil {
		return nil, err
	}
	if ft.kind != rtBool && ft.kind != rtNull {
		return nil, positionError(typeError("argument of FILTER must be type boolean"), exprLocation(*filter))
	}
	return rf, nil
}

// aggSortKeyExpr is the expression an aggregate sort key orders by: its general expression, or the
// (qualified) column reference a column key names.
func aggSortKeyExpr(key *orderKey) exprNode {
	if key.Expr != nil {
		return *key.Expr
	}
	if key.Qualifier != "" {
		return exprNode{Kind: exprQualifiedColumn, Qualifier: key.Qualifier, Column: key.Column, Pos: key.Pos}
	}
	return exprNode{Kind: exprColumn, Column: key.Column, Pos: key.Pos}
}

// resolveAggSortKey resolves one aggregate sort key — a WITHIN GROUP key of a hypothetical-set
// aggregate (aggregates.md §19) or an in-aggregate ORDER BY key (§22) — against the input row,
// aggregates forbidden (a nested aggregate is 42803). It returns the per-row key expression, its type,
// and its sort spec: direction, NULL placement, and collation (an explicit COLLATE — text only, else
// 42804 — or the key's derived collation, §13).
func resolveAggSortKey(s *scope, key *orderKey, params *paramTypes) (*rExpr, resolvedType, keySort, error) {
	sub := &aggCtx{collecting: false}
	knode, ktype, err := resolve(s, aggSortKeyExpr(key), nil, sub, params)
	if err != nil {
		return nil, resolvedType{}, keySort{}, err
	}
	var collation *compiledCollation
	if key.Collation != "" {
		if !ktype.collatable() && ktype.kind != rtNull {
			return nil, resolvedType{}, keySort{}, typeError(fmt.Sprintf("collations are not supported by type %s", rtName(ktype)))
		}
		if collation, err = resolveCollationName(s.catalog, key.Collation); err != nil {
			return nil, resolvedType{}, keySort{}, err
		}
	} else if ktype.collatable() {
		kd, err := orderKeyDeriv(s, key)
		if err != nil {
			return nil, resolvedType{}, keySort{}, err
		}
		if collation, err = sortTargetCollation(s.catalog, kd); err != nil {
			return nil, resolvedType{}, keySort{}, err
		}
	}
	return knode, ktype, keySort{desc: key.Descending, nullsFirst: key.NullsFirst, collation: collation}, nil
}

// resolveAggOrder resolves an in-aggregate ORDER BY (json_agg(x ORDER BY y DESC) — aggregates.md
// §22): each key is evaluated per passing input row and the group's rows are folded in key order. A
// json key is 42883 (no ordering operator, like the query ORDER BY). With DISTINCT every key must be
// one of the aggregate's arguments — structurally (the AST, positions ignored) or as the same input
// column — else 42P10, PostgreSQL's rule (the sort then never splits a de-duplicated value).
func resolveAggOrder(s *scope, keys []orderKey, distinct bool, args []*exprNode, argNodes []*rExpr, params *paramTypes) (*aggOrder, error) {
	order := &aggOrder{}
	for i := range keys {
		key := &keys[i]
		// Like an argument, a key may not contain a window function (PG 42803 — window.md §7).
		if key.Expr != nil && exprHasWindow(*key.Expr) {
			return nil, newError(GroupingError, "aggregate function calls cannot contain window function calls")
		}
		knode, ktype, ks, err := resolveAggSortKey(s, key, params)
		if err != nil {
			return nil, err
		}
		if !ktype.equatable() {
			return nil, newError(UndefinedFunction, "could not identify an ordering operator for type "+rtName(ktype)).
				hinted(hintNoOrderingOperator)
		}
		if distinct {
			kexpr := aggSortKeyExpr(key)
			found := false
			for _, a := range args {
				if exprEqual(*a, kexpr) {
					found = true
				}
			}
			for _, a := range argNodes {
				if a.kind == reColumn && knode.kind == reColumn && a.index == knode.index {
					found = true
				}
			}
			if !found {
				return nil, newError(InvalidColumnReference, "in an aggregate with DISTINCT, ORDER BY expressions must appear in argument list")
			}
		}
		order.keys = append(order.keys, knode)
		order.sorts = append(order.sorts, ks)
	}
	return order, nil
}

// minmaxCollation is the comparison collation of a text MIN/MAX (spec/design/collation.md §1
// "Aggregates and window functions"): the operand's own derivation, so a conflicted or indeterminate
// operand is 42P22 (PostgreSQL raises it once two values compare). nil for any other aggregate.
func minmaxCollation(s *scope, plan aggPlan, args []*exprNode, result resolvedType) (*compiledCollation, error) {
	if (plan != planMin && plan != planMax) || !result.collatable() || len(args) == 0 {
		return nil, nil
	}
	d, err := deriveCollation(s, *args[0])
	if err != nil {
		return nil, err
	}
	return resolveDeriv(s.catalog, d)
}

// resolveOrderedSetAggregate resolves agg(direct_args) WITHIN GROUP (ORDER BY key) — mode,
// percentile_cont, percentile_disc (spec/design/aggregates.md §13). Like resolveAggregate it is
// valid only in collect mode (else 42803) and folds into the same aggSpec list, returning a
// synthetic-row reference. The WITHIN GROUP key is the aggregate's operand (resolved with aggregates
// forbidden — a nested aggregate is 42803); the parenthesized Args are the per-group direct argument
// (the percentile fraction; empty for mode).
func resolveOrderedSetAggregate(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if !ag.collecting {
		return nil, resolvedType{}, newError(GroupingError, "aggregate functions are not allowed here")
	}
	// DISTINCT cannot decorate an ordered-set aggregate (PG: a 42601 syntax error).
	if fc.Distinct {
		return nil, resolvedType{}, newError(SyntaxError, "DISTINCT is not allowed with ordered-set aggregates")
	}
	name := fc.Name
	// Exactly one WITHIN GROUP sort key (PG models a second as a missing overload → 42883).
	if len(fc.WithinGroup) != 1 {
		return nil, resolvedType{}, noAggOverload(name)
	}
	key := fc.WithinGroup[0]
	// The aggregated argument: the WITHIN GROUP order key, resolved per row with aggregates FORBIDDEN
	// (a nested aggregate in the order key is 42803, matching PG). A general-expression key
	// (`ORDER BY a + b`) carries Expr; a bare/qualified column key carries Column (rebuilt here as an
	// Expr so both paths share one resolve).
	var keyExpr exprNode
	if key.Expr != nil {
		keyExpr = *key.Expr
	} else if key.Qualifier != "" {
		keyExpr = exprNode{Kind: exprQualifiedColumn, Qualifier: key.Qualifier, Column: key.Column, Pos: key.Pos}
	} else {
		keyExpr = exprNode{Kind: exprColumn, Column: key.Column, Pos: key.Pos}
	}
	sub := &aggCtx{collecting: false}
	operand, optype, err := resolve(s, keyExpr, nil, sub, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	// The WITHIN GROUP key's COLLATION drives the sort (aggregates.md §13): an explicit COLLATE on the
	// key (text operand only — else "collations are not supported by type T", like the query ORDER BY),
	// else the key's derived collation (collation.md §1 — a column key's frozen collation, an
	// expression key's derivation; an indeterminate key is 42P21, a sort target); otherwise the
	// default C (byte) order. Resolved to the loaded Collation (42704 if not loaded). The finalize
	// sort applies it (an unmapped code point → 0A000 there).
	var collation *compiledCollation
	if key.Collation != "" {
		if !optype.collatable() && optype.kind != rtNull {
			return nil, resolvedType{}, typeError(fmt.Sprintf("collations are not supported by type %s", rtName(optype)))
		}
		if collation, err = resolveCollationName(s.catalog, key.Collation); err != nil {
			return nil, resolvedType{}, err
		}
	} else if optype.collatable() {
		kd, err := orderKeyDeriv(s, &key)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if collation, err = sortTargetCollation(s.catalog, kd); err != nil {
			return nil, resolvedType{}, err
		}
	}
	// The direct argument: mode takes none (mode(x) matches no overload, 42883); percentile_disc and
	// percentile_cont one fraction, resolved before the kernel is chosen (matching Rust's order) so
	// an arity or type error on it is raised first.
	// call holds the kernel's argument types, (fraction,) key, on the stack.
	var (
		frac *rExpr
		call [2]resolvedType
		n    int
	)
	if name == "mode" {
		if len(fc.Args) != 0 {
			return nil, resolvedType{}, noAggOverload(name)
		}
	} else {
		f, ft, err := resolveOsaFraction(s, name, fc.Args, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		frac, call[0], n = f, ft, 1
	}
	// The name's aggregate kernel whose slots admit the fraction and the WITHIN GROUP key gives the
	// accumulator plan and the result type (builtin-registration.md §7 step 6c item 1 (c)):
	// percentile_disc returns the key's type, percentile_cont f64 over a numeric key (widened) and
	// interval over an interval (PG interval_lerp), each an array of them over an ARRAY fraction
	// (aggregates.md §18). A key no kernel takes (percentile_cont over text) matches no overload.
	call[n] = optype
	k := reservedOf(s).handAggregateKernel(name, call[:n+1])
	if k == nil {
		return nil, resolvedType{}, noAggOverload(name)
	}
	plan, result := k.bind(optype)
	// FILTER (WHERE cond): resolved per input row with aggregates forbidden, exactly as for an
	// ordinary aggregate (aggregates.md §11) — a non-boolean cond is 42804, a nested aggregate 42803.
	var filter *rExpr
	if fc.Filter != nil {
		fsub := &aggCtx{collecting: false}
		rf, ft, err := resolve(s, *fc.Filter, nil, fsub, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if ft.kind != rtBool && ft.kind != rtNull {
			return nil, resolvedType{}, positionError(typeError("argument of FILTER must be type boolean"), exprLocation(*fc.Filter))
		}
		filter = rf
	}
	slot := len(ag.groupKeys) + len(ag.specs)
	ag.specs = append(ag.specs, aggSpec{plan: plan, operand: operand, distinct: false, filter: filter, osaDesc: key.Descending, osaFrac: frac, osaCollation: collation})
	return &rExpr{kind: reColumn, index: slot}, result, nil
}

// resolveHypotheticalSetAggregate resolves a hypothetical-set aggregate f(direct_args) WITHIN GROUP
// (ORDER BY keys) — rank, dense_rank, percent_rank, cume_dist (spec/design/aggregates.md §19). The
// direct args are the hypothetical row; the WITHIN GROUP keys are the sort columns. Their counts
// must match (else 42883). Each key operand is buffered per row; each direct arg is evaluated per
// group (it may reference grouping columns) and coerced to the key's type. Like the other
// ordered-set aggregates, OVER is 0A000, DISTINCT is 42601, and it is valid only in a collecting
// context.
func resolveHypotheticalSetAggregate(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if !ag.collecting {
		return nil, resolvedType{}, newError(GroupingError, "aggregate functions are not allowed here")
	}
	if fc.Distinct {
		return nil, resolvedType{}, newError(SyntaxError, "DISTINCT is not allowed with ordered-set aggregates")
	}
	name := fc.Name
	// The number of hypothetical direct arguments must match the number of ordering columns (PG
	// models a mismatch as a missing overload → 42883).
	if len(fc.Args) == 0 || len(fc.Args) != len(fc.WithinGroup) {
		return nil, resolvedType{}, noAggOverload(name)
	}
	// Resolve each WITHIN GROUP key operand (per row, aggregates forbidden) + its sort spec, then the
	// matching direct argument (per group, in the grouped context so it may reference grouping
	// columns) coerced to the key's type.
	keyNodes := make([]*rExpr, 0, len(fc.WithinGroup))
	sorts := make([]keySort, 0, len(fc.WithinGroup))
	argNodes := make([]*rExpr, 0, len(fc.Args))
	// The argument types the kernel is matched against: the hypothetical row's, then the keys'.
	// (held on the stack for up to four keys).
	var argBuf [8]resolvedType
	argTypes := argBuf[:]
	if n := len(fc.Args) + len(fc.WithinGroup); n > len(argBuf) {
		argTypes = make([]resolvedType, n)
	} else {
		argTypes = argBuf[:n]
	}
	for i := range fc.WithinGroup {
		key := fc.WithinGroup[i]
		arg := fc.Args[i]
		// The WITHIN GROUP order key + its sort spec, resolved per row with aggregates FORBIDDEN (a
		// nested aggregate is 42803).
		knode, ktype, ks, err := resolveAggSortKey(s, &key, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		// The hypothetical direct arg, evaluated per group (grouped context); a literal adapts to the
		// key's scalar type via the hint. Its type must match the key's family (else 42883).
		var hint *scalarType
		if t, err := typeFromResolved(ktype); err == nil {
			if st, ok := t.AsScalar(); ok {
				hint = &st
			}
		}
		var anode *rExpr
		var atype resolvedType
		switch {
		case ktype.kind == rtHost && arg.Kind == exprLiteral && arg.Literal != nil && arg.Literal.Kind == literalText:
			// A bare string literal beside a host key is read by the key type's input, as a
			// built-in key's literal adapts to it (layout-classes.md §13.1).
			anode, err = hostLiteralConst(ktype.host, *arg)
			atype = ktype
		case ktype.kind == rtHost && arg.Kind == exprParam:
			// An untyped $N takes the host key's type.
			kt, terr := typeFromResolved(ktype)
			if terr != nil {
				return nil, resolvedType{}, terr
			}
			snap := s.catalog.readSnap()
			ct := resolveColType(kt, snap.types, snap.enums)
			anode, atype, err = resolveParamNode(s, *arg, &ct, ktype, params)
		default:
			anode, atype, err = resolve(s, *arg, hint, ag, params)
		}
		if err != nil {
			return nil, resolvedType{}, err
		}
		if !hypoArgCompatible(atype, ktype) {
			return nil, resolvedType{}, noAggOverload(name)
		}
		argTypes[i], argTypes[len(fc.Args)+i] = atype, ktype
		keyNodes = append(keyNodes, knode)
		sorts = append(sorts, ks)
		argNodes = append(argNodes, anode)
	}

	// FILTER (WHERE cond): per-input-row predicate (aggregates forbidden); restricts buffered rows.
	filter, err := resolveAggFilter(s, fc.Filter, params)
	if err != nil {
		return nil, resolvedType{}, err
	}

	// The name's aggregate kernel (PostgreSQL's VARIADIC "any" hypothetical-set aggregate) gives the
	// accumulator plan and the result type (builtin-registration.md §7 step 6c item 1 (c)).
	k := reservedOf(s).handAggregateKernel(name, argTypes)
	if k == nil {
		return nil, resolvedType{}, noAggOverload(name)
	}
	plan, result := k.bind(resolvedType{})
	slot := len(ag.groupKeys) + len(ag.specs)
	ag.specs = append(ag.specs, aggSpec{plan: plan, operand: nil, distinct: false, filter: filter, hypo: &hypoParams{args: argNodes, keys: keyNodes, sorts: sorts}})
	return &rExpr{kind: reColumn, index: slot}, result, nil
}

// hypoArgCompatible reports whether a hypothetical direct argument of type arg is comparable with the
// WITHIN GROUP key of type key (aggregates.md §19). A NULL arg is always allowed; otherwise the two
// must be the same scalar family (numeric Int/Decimal/Float each only match themselves, exactly as
// the value comparator orders them), so the buffered key tuple and the hypothetical row compare
// meaningfully.
func hypoArgCompatible(arg, key resolvedType) bool {
	if arg.kind == rtNull {
		return true
	}
	switch {
	case arg.kind == rtInt && key.kind == rtInt,
		arg.kind == rtDecimal && key.kind == rtDecimal,
		isFloatKind(arg.kind) && isFloatKind(key.kind),
		arg.kind == rtText && key.kind == rtText,
		arg.kind == rtBool && key.kind == rtBool,
		arg.kind == rtTimestamp && key.kind == rtTimestamp,
		arg.kind == rtTimestamptz && key.kind == rtTimestamptz,
		arg.kind == rtDate && key.kind == rtDate,
		arg.kind == rtInterval && key.kind == rtInterval,
		arg.kind == rtHost && key.kind == rtHost && arg.host.name == key.host.name:
		return true
	}
	return false
}

// resolveOsaFraction resolves an ordered-set aggregate's direct argument — the percentile fraction
// (aggregates.md §13/§17/§18). The fraction is evaluated **once per group**, so it may be any
// expression over **grouping columns** (resolved here in the grouped agg context, so a grouping
// column binds its synthetic key slot and a non-grouped column is 42803 — PG's "direct arguments …
// must use only grouped columns"; a constant folds the usual way). An aggregate inside the fraction
// is 42803 (PG forbids nesting). Resolved with a float hint so a bare numeric literal folds to f64.
// The returned node is stored and evaluated per group at finalize. Returns (node, type) — a
// NUMERIC array fraction (percentile_cont(ARRAY[…])) computes one percentile per element and returns
// an array (§18); an untyped NULL fraction is typed f64, the scalar form. A non-numeric fraction or a
// wrong argument count matches no overload (42883); a NULL fraction yields a NULL result at finalize.
func resolveOsaFraction(s *scope, name string, args []*exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if len(args) != 1 {
		return nil, resolvedType{}, noAggOverload(name) // wrong argument count
	}
	// The fraction is evaluated before the fold (it is a direct argument, not an aggregate operand),
	// so a nested aggregate is illegal — 42803, matching PG.
	if exprHasAggregate(*args[0], hostRegistryOf(s)) {
		return nil, resolvedType{}, newError(GroupingError, "aggregate function calls cannot be nested")
	}
	fl := scalarFloat64
	rarg, rtype, err := resolve(s, *args[0], &fl, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	switch rtype.kind {
	case rtNull:
		return rarg, resolvedType{kind: rtFloat64}, nil
	case rtFloat32, rtFloat64, rtInt, rtDecimal:
		return rarg, rtype, nil
	case rtArray:
		// A NUMERIC array fraction returns an array of percentiles, one per element (§18); a
		// non-numeric element matches no overload.
		switch rtype.elem.kind {
		case rtFloat32, rtFloat64, rtInt, rtDecimal:
			return rarg, rtype, nil
		default:
			return nil, resolvedType{}, noAggOverload(name)
		}
	default:
		return nil, resolvedType{}, noAggOverload(name) // a non-numeric fraction matches no overload
	}
}

// resolveGrouping resolves GROUPING(c1, …, ck) (spec/design/aggregates.md §12) — the grouping-sets
// membership function. Valid only in a grouped query's projection / HAVING (collecting); each
// argument must be one of the master grouping columns, else 42803 (matching PostgreSQL). Returns an
// integer (i32) whose bit (k-1-j) is 1 iff c_j is grouped away in the row's grouping set. The value
// is computed per group row at execution from the grouping set's mask, so the call resolves to the
// placeholder slot groupingGsBase+index (rebased to its real trailing synthetic slot afterwards).
func resolveGrouping(s *scope, fc *funcCallExpr, ag *aggCtx) (*rExpr, resolvedType, error) {
	if fc.Star {
		// GROUPING(*) — PG raises a syntax error; mirror the COUNT-only `*` message (42601).
		return nil, resolvedType{}, newError(SyntaxError, "* is only valid as the argument of COUNT")
	}
	if len(fc.Args) == 0 {
		// GROUPING() with no arguments — PG raises a syntax error (42601).
		return nil, resolvedType{}, newError(SyntaxError, "GROUPING requires at least one argument")
	}
	groupingArgErr := func() error {
		return newError(GroupingError, "arguments to GROUPING must be grouping expressions of the associated query level")
	}
	// GROUPING is meaningful only in a grouped query (ag.collecting) — including a grouped query that
	// ALSO has window functions (GROUPING SETS + window, aggregates.md §21); outside one its arguments
	// cannot be grouping expressions.
	if !ag.collecting {
		return nil, resolvedType{}, groupingArgErr()
	}
	positions := make([]int, 0, len(fc.Args))
	for _, arg := range fc.Args {
		var (
			r   resolved
			err error
		)
		switch arg.Kind {
		case exprColumn:
			r, err = s.resolveBareAt(arg.Column, arg.Pos)
		case exprQualifiedColumn:
			r, err = s.resolveQualifiedAt(arg.Qualifier, arg.Column, arg.Pos)
		default:
			// A non-column argument is never a grouping column (jed groups by columns only).
			return nil, resolvedType{}, groupingArgErr()
		}
		if err != nil {
			return nil, resolvedType{}, err
		}
		if r.level != 0 {
			return nil, resolvedType{}, groupingArgErr()
		}
		// A virtual generated column's key is the expression key that names it
		// (generated-columns.md §5.4).
		if !r.layered && isVirtualAt(s, r.index) {
			pos := -1
			for p, gk := range ag.groupKeyExprs {
				if gk != nil && groupKeyNames(s, gk.canon) == r.index {
					pos = p
					break
				}
			}
			if pos < 0 {
				return nil, resolvedType{}, groupingArgErr()
			}
			positions = append(positions, pos)
			continue
		}
		pos := -1
		for p, gk := range ag.groupKeys {
			if gk == r.index {
				pos = p
				break
			}
		}
		if pos < 0 {
			return nil, resolvedType{}, groupingArgErr()
		}
		positions = append(positions, pos)
	}
	slot := groupingGsBase + len(ag.groupingSpecs)
	ag.groupingSpecs = append(ag.groupingSpecs, positions)
	return &rExpr{kind: reColumn, index: slot}, resolvedType{kind: rtInt, intTy: scalarInt32}, nil
}

// resolveWindowCall resolves a window-function call `f(args) OVER (window_definition)`
// (spec/design/window.md §5.1). Valid only in a window query's projection (ag.windowing); anywhere
// else (WHERE / JOIN ON / HAVING / an aggregate query) it is 42P20. The call collects into a
// windowSpec and resolves to the synthetic slot windowBase+window_index. S0: only row_number().
//
// A host window function (host_window.go) is resolved by its name's window functions. One that
// overloads a built-in window function's name is reached when the built-in declines the call (42883
// or 42804), the built-in deciding first as jed's registrations precede a host's (D1); its error
// stands when no host window function takes the call either.
func resolveWindowCall(s *scope, fc *funcCallExpr, filter *exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if !hostRegistryOf(s).hasWindowFunction(fc.Name) {
		return resolveWindowCallWith(s, fc, filter, ag, params, false)
	}
	if !reservedOf(s).isWindowOnlyName(fc.Name) {
		return resolveWindowCallWith(s, fc, filter, ag, params, true)
	}
	mark := ag.mark()
	r, t, err := resolveWindowCallWith(s, fc, filter, ag, params, false)
	if err == nil || !(isUndefinedFunction(err) || errState(err) == DatatypeMismatch) {
		return r, t, err
	}
	ag.rewind(mark)
	hr, ht, herr := resolveWindowCallWith(s, fc, filter, ag, params, true)
	if herr != nil && isUndefinedFunction(herr) {
		return nil, resolvedType{}, err
	}
	return hr, ht, herr
}

// resolveWindowCallWith is resolveWindowCall over jed's window functions and aggregates, or with
// host over the host window functions of the name.
func resolveWindowCallWith(s *scope, fc *funcCallExpr, filter *exprNode, ag *aggCtx, params *paramTypes, host bool) (*rExpr, resolvedType, error) {
	name := fc.Name
	// The plan + result type from the function name. S0: only row_number(); an aggregate name with
	// OVER (a window aggregate, S3) resolves to planAgg carrying the aggregate plan in wagg; any
	// other name is 42883.
	var (
		plan   windowPlan
		result resolvedType
		wagg   aggPlan // the aggregate plan, valid only when plan == planAgg
		// aggColl is a text MIN/MAX window aggregate's comparison collation (minmaxCollation).
		aggColl *compiledCollation
		// aggJSONTypes is a JSON window aggregate's operand type (aggSpec.jsonTypes).
		aggJSONTypes []resolvedType
		// aggHost is a host window aggregate's entry (aggSpec.host).
		aggHost *hostAggEntry
		// hostCall is a host window function's call node (windowSpec.host).
		hostCall *rExpr
	)
	// The sub-context window ARGUMENTS resolve in (spec/design/window.md §5.1). In a grouped query
	// (ag.collecting) they resolve against the grouped row — a nested aggregate collects into the
	// query's SHARED specs and a bare column must be a grouping key (else 42803) — so `sub` is a
	// collecting context seeded with the running specs; a nested window is then 42P20 (sub is not
	// windowing). In a plain window query `sub` is Forbidden (no aggregate/window nesting). The grown
	// specs are written back into ag at the end so the next window's nested aggregates keep numbering.
	sub := &aggCtx{}
	if ag.collecting {
		// Seed with the running grouping specs too, so a GROUPING() nested in a window argument collects
		// into the query's shared grouping specs (GROUPING SETS + window, aggregates.md §21); written
		// back alongside specs below.
		sub = &aggCtx{collecting: true, groupKeys: ag.groupKeys, groupKeyExprs: ag.groupKeyExprs, specs: ag.specs, groupingSpecs: ag.groupingSpecs}
	}
	// `f(*)` calls a window function of no arguments (PostgreSQL); on a name that is neither a window
	// function nor an aggregate it is the scalar call's error (starNotAggregate).
	if fc.Star && !host && !isAggregateCall(name, hostRegistryOf(s)) {
		if !reservedOf(s).isWindowOnlyName(name) {
			return nil, resolvedType{}, starNotAggregate(s, name, params)
		}
		cp := *fc
		cp.Star = false
		fc = &cp
	}
	var wargs []*rExpr
	switch {
	case host:
		// A host window function (host_window.go): its arguments, in parameter order, are the
		// spec's; the call node keeps the function, the arguments' types and the input collation.
		r, t, ok, err := resolveHostWindowCall(s, fc, sub, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if !ok {
			return nil, resolvedType{}, hostWindowNoMatch(s, fc)
		}
		plan, result, hostCall = planHostWindow, t, r
		wargs, r.sargs = r.sargs, nil
	case len(reservedOf(s).windowRows(name)) > 0:
		// A catalog window function (window.md §4): its arguments typed by the row's shape, then the
		// kernel of the call form bound (builtin-registration.md §7 step 6c item 1 (c)).
		var err error
		if plan, result, wargs, err = resolveWindowRowCall(s, fc, reservedOf(s).windowRows(name)[0], sub, params); err != nil {
			return nil, resolvedType{}, err
		}
	case isAggregateCall(name, hostRegistryOf(s)):
		// An aggregate used as a window function (S3): reuse the aggregate overload resolution to
		// get the plan + result type; applyWindowStage folds it over the default frame (running
		// with a window ORDER BY, whole-partition without — spec/design/window.md §6).
		if aggregateMatcherPath && reservedOf(s).isAggregateName(name) {
			// A built-in aggregate, through the aggregate matcher (as resolveAggregate's).
			operand, _, rt, h, err := resolveAggregateCall(s, fc, sub, params, nil, nil, true)
			if err != nil {
				return nil, resolvedType{}, err
			}
			var perr error
			if wagg, result, aggHost, aggJSONTypes, perr = reservedAggregatePlan(h, rt, false); perr != nil {
				return nil, resolvedType{}, perr
			}
			if operand != nil {
				wargs = append(wargs, operand)
			}
		} else if fc.Star && !reservedOf(s).aggregateHasStar(name) && len(hostRegistryOf(s).aggregateOverloads(name, 0)) > 0 {
			// A host aggregate of no arguments (name(*)).
			_, _, rt, h, err := resolveHostAggregate(s, fc, sub, params, nil, nil)
			if err != nil {
				return nil, resolvedType{}, err
			}
			var perr error
			if wagg, result, aggHost, aggJSONTypes, perr = hostAggregatePlan(h, rt); perr != nil {
				return nil, resolvedType{}, perr
			}
		} else if fc.Star {
			// Only COUNT has a star overload; SUM(*) OVER () is sum() with no argument, 42883.
			if !reservedOf(s).aggregateHasStar(name) {
				return nil, resolvedType{}, noZeroArgFunction(name)
			}
			wagg, result = reservedOf(s).starAggregate(name).kernelAt(resolvedType{}).bind(resolvedType{})
		} else if !reservedOf(s).isAggregateName(name) {
			// A host aggregate's name alone (extensibility.md §4.2.3): recomputed from the frame's
			// start whenever it moves, as min/max are, unless it has a moving implementation.
			operand, _, rt, h, err := resolveHostAggregate(s, fc, sub, params, nil, nil)
			if err != nil {
				return nil, resolvedType{}, err
			}
			var perr error
			if wagg, result, aggHost, aggJSONTypes, perr = hostAggregatePlan(h, rt); perr != nil {
				return nil, resolvedType{}, perr
			}
			if operand != nil {
				wargs = append(wargs, operand)
			}
		} else if len(fc.Args) >= 2 {
			// A multi-argument aggregate's arguments travel as one Row operand (aggregates.md §23).
			args, tys, desc, err := resolveAggArgs(s, fc, sub, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			if desc == nil {
				operand, _, rt, h, err := resolveHostAggregate(s, fc, sub, params, args, tys)
				if err == nil {
					var perr error
					if wagg, result, aggHost, aggJSONTypes, perr = hostAggregatePlan(h, rt); perr != nil {
						return nil, resolvedType{}, perr
					}
					wargs = append(wargs, operand)
				} else {
					if !isUndefinedFunction(err) {
						return nil, resolvedType{}, err
					}
					cargs, ctys, cdesc, cerr := convertedAggArgs(s, fc, args, tys, sub, params)
					if cerr != nil {
						return nil, resolvedType{}, cerr
					}
					if cdesc == nil {
						return nil, resolvedType{}, err
					}
					args, tys, desc = cargs, ctys, cdesc
				}
			}
			if desc != nil {
				wagg, result = desc.kernelAt(tys[0]).bind(tys[0])
				wargs = append(wargs, &rExpr{kind: reRow, sargs: args})
			}
		} else {
			// One operand, resolved in a fresh Forbidden sub-context (no aggregate/window nesting
			// in a window aggregate's argument). The registry validates the (surface, operand-family)
			// overload exists (else 42883); the plan + result type follow the PG widening.
			arg, err := aggArg(fc)
			if err != nil {
				return nil, resolvedType{}, err
			}
			r, t, err := resolve(s, arg, nil, sub, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			desc := reservedOf(s).lookupAggregateOverload(name, t)
			var hostErr error
			if desc == nil && hostRegistryOf(s).isAggregate(name) {
				// A host aggregate of the built-in name (extensibility.md §4.2.3).
				operand, _, rt, h, err := resolveHostAggregate(s, fc, sub, params, []*rExpr{r}, []resolvedType{t})
				if err == nil {
					var perr error
					if wagg, result, aggHost, aggJSONTypes, perr = hostAggregatePlan(h, rt); perr != nil {
						return nil, resolvedType{}, perr
					}
					wargs = append(wargs, operand)
				} else if !isUndefinedFunction(err) {
					return nil, resolvedType{}, err
				} else {
					hostErr = err
				}
			}
			if desc == nil && aggHost == nil {
				// A host argument converted into the built-in overloads' family (host-types.md §5.2).
				desc, r, t = convertedAggOverload(s, name, r, t, params)
			}
			switch {
			case aggHost != nil:
			case desc == nil && hostErr != nil:
				return nil, resolvedType{}, hostErr
			case desc == nil:
				return nil, resolvedType{}, noAggOverload(name)
			default:
				if err := checkPolymorphicAggOperand(desc, t); err != nil {
					return nil, resolvedType{}, err
				}
				wagg, result = desc.kernelAt(t).bind(t)
				// MIN/MAX over a non-comparable type, as in the plain aggregate (layout-classes.md §13.3).
				if (wagg == planMin || wagg == planMax) && !t.equatable() {
					return nil, resolvedType{}, noAggOverload(name)
				}
				wargs = append(wargs, r) // the aggregate operand → args[0]
				if isJSONAggPlan(wagg) {
					aggJSONTypes = []resolvedType{t}
				}
			}
		}
		var err error
		if aggColl, err = minmaxCollation(s, wagg, fc.Args, result); err != nil {
			return nil, resolvedType{}, err
		}
		plan = planAgg
	default:
		// A known non-window function is PostgreSQL's 42809 (no hint); an unknown name is its
		// function-lookup failure (error-fields.md §11.7).
		err := newError(UndefinedFunction, name+" is not a window function")
		if reservedOf(s).isScalarFunc(name) || hostRegistryOf(s).hasFunction(name) {
			return nil, resolvedType{}, err.noHint()
		}
		return nil, resolvedType{}, err.hinted(hintFunctionNoMatch)
	}
	// Resolve the window definition (PARTITION BY / ORDER BY expressions → slots, explicit frame).
	// Keys resolve in `sub` (the grouped collecting ctx — a bare grouping column → its grouped-row
	// slot and an aggregate → an agg slot, else 42803; or plain Forbidden, columns → real input
	// slots); a non-column key materializes into ag.windowKeys at a windowKeyBase+k placeholder
	// (window.md §5.1).
	partition, order, frame, err := resolveWindowDef(s, fc.Over, sub, &ag.windowKeys, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	// FILTER (WHERE cond) on a window aggregate (aggregates.md §20): a per-frame-row boolean over the
	// INPUT row, resolved with aggregates forbidden (a nested aggregate is 42803, a non-boolean 42804)
	// — exactly the non-window FILTER rule (§11). The window stage folds only the frame rows it keeps.
	var rfilter *rExpr
	if filter != nil {
		fsub := &aggCtx{collecting: false}
		rf, ft, ferr := resolve(s, *filter, nil, fsub, params)
		if ferr != nil {
			return nil, resolvedType{}, ferr
		}
		if ft.kind != rtBool && ft.kind != rtNull {
			return nil, resolvedType{}, positionError(typeError("argument of FILTER must be type boolean"), exprLocation(*filter))
		}
		rfilter = rf
	}
	// A window function is allowed only in a window query's projection. In WHERE / a JOIN ON /
	// HAVING / an aggregate-only query ag is not windowing → 42P20 (window.md §7).
	if !ag.windowing {
		return nil, resolvedType{}, newError(WindowingError, "window functions are not allowed here")
	}
	// Write back the (possibly grown) aggregate specs collected from this call's arguments AND window
	// keys so the next window's nested aggregates continue the numbering (grouped query — window.md
	// §5.1).
	if ag.collecting {
		ag.specs = sub.specs
		ag.groupingSpecs = sub.groupingSpecs
	}
	// A host aggregate's moving-aggregate implementation serves a frame whose start can advance, by
	// PostgreSQL's rule (nodeWindowAgg.c): not one starting UNBOUNDED PRECEDING (the default frame
	// included), nor one whose arguments or FILTER call a volatile function or hold a subquery.
	if aggHost != nil && aggHost.moving != nil && frame != nil && frame.start.kind != boundUnboundedPreceding &&
		movingSafe(rfilter) && !slices.ContainsFunc(wargs, func(e *rExpr) bool { return !movingSafe(e) }) {
		aggHost = aggHost.moving
	}
	slot := ag.windowBase + len(ag.windowSpecs)
	ag.windowSpecs = append(ag.windowSpecs, windowSpec{plan: plan, partition: partition, order: order, args: wargs, aggPlan: wagg, frame: frame, filter: rfilter, aggCollation: aggColl, aggJSONTypes: aggJSONTypes, aggHost: aggHost, host: hostCall})
	return &rExpr{kind: reColumn, index: slot}, result, nil
}

// resolveWindowRowCall resolves a call of a catalog window function (window.md §4): its arguments,
// in sub (a fresh Forbidden or the grouped context, no window nesting), are typed by the row's args
// shape — none; one (ntile's integer bucket count, or first_value's and last_value's value); a
// value and an integer position (nth_value); a value, an integer offset and a default of the
// value's type (lag, lead) — and the call form's kernel gives the window plan and the result
// type (builtin-registration.md §7 step 6c item 1 (c)): a value function's is its value's type.
func resolveWindowRowCall(s *scope, fc *funcCallExpr, row *windowDesc, sub *aggCtx, params *paramTypes) (windowPlan, resolvedType, []*rExpr, error) {
	name := fc.Name
	fail := func(err error) (windowPlan, resolvedType, []*rExpr, error) { return 0, resolvedType{}, nil, err }
	var (
		wargs []*rExpr
		value resolvedType
	)
	switch {
	case row.Args == "none":
		if fc.Star || len(fc.Args) != 0 {
			return fail(newError(UndefinedFunction, name+" takes no arguments").hinted(hintFunctionNoMatch))
		}
	case row.Args == "one" && row.ArgFamilies[0] == "integer":
		// ntile(n): one integer bucket count.
		if fc.Star || len(fc.Args) != 1 {
			return fail(newError(UndefinedFunction, name+" takes exactly one argument").hinted(hintFunctionNoMatch))
		}
		anode, aty, err := resolve(s, *fc.Args[0], nil, sub, params)
		if err != nil {
			return fail(err)
		}
		if aty.kind != rtInt && aty.kind != rtNull {
			return fail(newError(DatatypeMismatch, "argument of "+name+" must be integer").hinted(hintFunctionNoMatch))
		}
		wargs = append(wargs, anode)
	case row.Args == "one" || row.Args == "value_n":
		// first_value(v), last_value(v), nth_value(v, n): frame-sensitive value pickers.
		if fc.Star {
			return fail(newError(SyntaxError, "* is only valid as the argument of COUNT"))
		}
		want := 1
		if row.Args == "value_n" {
			want = 2
		}
		if len(fc.Args) != want {
			return fail(newError(UndefinedFunction, fmt.Sprintf("%s takes %d argument(s)", name, want)).hinted(hintFunctionNoMatch))
		}
		vnode, vty, err := resolve(s, *fc.Args[0], nil, sub, params)
		if err != nil {
			return fail(err)
		}
		wargs, value = append(wargs, vnode), vty
		if want == 2 {
			nnode, nty, err := resolve(s, *fc.Args[1], nil, sub, params)
			if err != nil {
				return fail(err)
			}
			if nty.kind != rtInt && nty.kind != rtNull {
				return fail(newError(DatatypeMismatch, "position of "+name+" must be integer").hinted(hintFunctionNoMatch))
			}
			wargs = append(wargs, nnode)
		}
	default: // value_offset_default
		// lag/lead(value [, offset [, default]]): the offset is an integer (default 1); the default,
		// returned when the offset leaves the partition, must match the value type.
		if fc.Star || len(fc.Args) == 0 || len(fc.Args) > 3 {
			return fail(newError(UndefinedFunction, name+" takes 1 to 3 arguments").hinted(hintFunctionNoMatch))
		}
		vnode, vty, err := resolve(s, *fc.Args[0], nil, sub, params)
		if err != nil {
			return fail(err)
		}
		// The scalar hint for resolving the default literal: the value's scalar for an int/float
		// value type, else none (mirrors Rust's Int(s) | Float(s) => Some(*s)).
		var hint *scalarType
		switch vty.kind {
		case rtInt:
			h := vty.intTy
			hint = &h
		case rtFloat32:
			h := scalarFloat32
			hint = &h
		case rtFloat64:
			h := scalarFloat64
			hint = &h
		}
		wargs, value = append(wargs, vnode), vty
		if len(fc.Args) >= 2 {
			onode, oty, err := resolve(s, *fc.Args[1], nil, sub, params)
			if err != nil {
				return fail(err)
			}
			if oty.kind != rtInt && oty.kind != rtNull {
				return fail(newError(DatatypeMismatch, "offset of "+name+" must be integer").hinted(hintFunctionNoMatch))
			}
			wargs = append(wargs, onode)
		}
		if len(fc.Args) == 3 {
			dnode, dty, err := resolve(s, *fc.Args[2], hint, sub, params)
			if err != nil {
				return fail(err)
			}
			if dty.kind != rtNull && !resolvedTypeEqual(dty, vty) {
				return fail(newError(DatatypeMismatch, "default of "+name+" must match the value type").hinted(hintFunctionNoMatch))
			}
			wargs = append(wargs, dnode)
		}
	}
	plan, result := row.kernelAt(len(wargs)).bind(value)
	return plan, result, wargs, nil
}

// movingSafe reports an expression that calls no volatile function (a built-in's catalog
// volatility, a host function's declared one) and holds no subquery: a window aggregate over it may
// use its moving-aggregate implementation (PostgreSQL's contain_volatile_functions and
// contain_subplans test).
func movingSafe(e *rExpr) bool {
	if e == nil {
		return true
	}
	switch {
	case e.kind == reSubquery || e.kind == reInitPlan:
		return false
	case e.kind == reScalarFunc && e.volatileCall, e.kind == reHostFunc && e.hostVolatile:
		return false
	}
	for _, c := range []*rExpr{e.operand, e.lhs, e.rhs, e.caseEls} {
		if !movingSafe(c) {
			return false
		}
	}
	for _, arm := range e.caseArms {
		if !movingSafe(arm.cond) || !movingSafe(arm.result) {
			return false
		}
	}
	for _, a := range e.sargs {
		if !movingSafe(a) {
			return false
		}
	}
	for _, sb := range e.subs {
		if !movingSafe(sb.index) || !movingSafe(sb.lower) || !movingSafe(sb.upper) {
			return false
		}
	}
	return true
}

// windowKeySlot maps a resolved window-key expression to the slot the window stage indexes
// (spec/design/window.md §5.1). A bare column / aggregate (reColumn) keeps its real row slot — the
// input slot for a plain query, the grouped-row slot for a grouped one — so a column-only window is
// byte-identical to before. Any compound expression is materialized into *windowKeys at the
// placeholder slot windowKeyBase+k (rebased once the row layout is final). A key referencing an
// enclosing query (a correlated window — clause names it) is the deferred follow-on (0A000).
func windowKeySlot(rexpr *rExpr, clause string, windowKeys *[]*rExpr) (int, error) {
	if rexprReferencesOuter(rexpr, 0) {
		return 0, newError(FeatureNotSupported, clause+" may not reference an outer query column")
	}
	if rexpr.kind == reColumn {
		return rexpr.index, nil
	}
	k := len(*windowKeys)
	*windowKeys = append(*windowKeys, rexpr)
	return windowKeyBase + k, nil
}

// resolveWindowDef resolves the PARTITION BY and within-partition ORDER BY (→ sort keys) of an
// OVER (...) clause. Each key is a general expression (spec/design/window.md §5.1) resolved against
// keyCtx: a plain window query passes a Forbidden ctx (columns → real input slots, an aggregate is
// 42803), a grouped one passes a collecting ctx sharing the query's aggregate specs (a bare column →
// its grouping-column slot or 42803, an aggregate sum(x) collects → its agg slot). A bare-column /
// aggregate key (reColumn) keeps its real slot; any compound key is materialized into windowKeys at a
// windowKeyBase+k placeholder. A key referencing an enclosing-query column (a correlated window) is
// 0A000; a window function inside a key is rejected by keyCtx (42P20).
// validateWindowClause validates every resolved WINDOW-clause entry's keys and frame
// (spec/design/window.md §5.3), even an entry no OVER references — PostgreSQL's
// transformWindowDefinitions transforms the whole clause, so an unreferenced entry's unknown column
// (42703), nested window function (42P20), non-grouping column in a grouped query (42803), or bad
// frame is still an error. The keys resolve exactly as a referenced window's do (resolveWindowCall):
// under the query's collecting context when it groups, else Forbidden. The resolution is discarded —
// a scratch context and key list — so validation changes no plan, result, or cost. A negative frame
// offset (22013) is not an error here: PostgreSQL raises it only when an active window runs.
func validateWindowClause(s *scope, windows []namedWindow, ag *aggCtx, params *paramTypes) error {
	for i := range windows {
		var scratchKeys []*rExpr
		sub := &aggCtx{}
		if ag.collecting {
			specs := append([]aggSpec(nil), ag.specs...)
			groupingSpecs := append([][]int(nil), ag.groupingSpecs...)
			sub = &aggCtx{collecting: true, groupKeys: ag.groupKeys, groupKeyExprs: ag.groupKeyExprs, specs: specs, groupingSpecs: groupingSpecs}
		}
		if _, _, _, err := resolveWindowDef(s, &windows[i].Def, sub, &scratchKeys, params); err != nil {
			var ee *EngineError
			if errors.As(err, &ee) && ee.Code() == "22013" {
				continue
			}
			return err
		}
	}
	return nil
}

func resolveWindowDef(s *scope, wd *windowDef, keyCtx *aggCtx, windowKeys *[]*rExpr, params *paramTypes) ([]int, []orderSlot, *resolvedFrame, error) {
	partition := make([]int, 0, len(wd.Partition))
	for _, key := range wd.Partition {
		rexpr, ty, err := resolve(s, key, nil, keyCtx, params)
		if err != nil {
			return nil, nil, nil, err
		}
		// A non-comparable key (json, a host type registered not comparable) has no equality to
		// partition by (layout-classes.md §13.3; PostgreSQL's 42883).
		if !ty.equatable() {
			return nil, nil, nil, newError(UndefinedFunction, "could not identify an equality operator for type "+rtName(ty)).
				noHint().withPosition(int32(exprLocation(key)))
		}
		// Partitioning groups by byte equality, but an indeterminate key is still 42P21
		// (spec/design/collation.md §1 "A sort or grouping target").
		if ty.collatable() {
			d, derr := deriveCollation(s, key)
			if derr != nil {
				return nil, nil, nil, derr
			}
			if err := rejectIndeterminateTarget(d); err != nil {
				return nil, nil, nil, err
			}
		}
		slot, err := windowKeySlot(rexpr, "PARTITION BY", windowKeys)
		if err != nil {
			return nil, nil, nil, err
		}
		partition = append(partition, slot)
	}
	order := make([]orderSlot, 0, len(wd.Order))
	// The ORDER BY key types, captured in lockstep with order — a RANGE value-offset frame folds
	// key ± offset over the single ordering key, so it needs the key's type (§6).
	orderTypes := make([]dataType, 0, len(wd.Order))
	for _, key := range wd.Order {
		rexpr, ty, err := resolve(s, key.Expr, nil, keyCtx, params)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ty.equatable() {
			return nil, nil, nil, newError(UndefinedFunction, "could not identify an ordering operator for type "+rtName(ty)).
				hinted(hintNoOrderingOperator).withPosition(int32(exprLocation(key.Expr)))
		}
		// The sort-key collation. An explicit trailing COLLATE (rare — parseExpr usually absorbs a
		// COLLATE into the key expression) must be on a text key (42804); otherwise the collation is
		// DERIVED from the key expression (collation.md §1) — a COLLATE inside it is explicit, a bare
		// text column is its frozen implicit collation, any other text-valued node carries its inputs'
		// (an indeterminate key is 42P21, a sort target). A collated window ORDER BY honors the
		// collation in both the per-partition sort and peer determination (window.md §3/§5); COLLATE
		// "C" resolves to nil (the raw-byte fast path).
		var coll *compiledCollation
		if key.Collation != "" {
			if !ty.collatable() && ty.kind != rtNull {
				return nil, nil, nil, typeError(fmt.Sprintf("collations are not supported by type %s", rtName(ty)))
			}
			if coll, err = resolveCollationName(s.catalog, key.Collation); err != nil {
				return nil, nil, nil, err
			}
		} else {
			d, derr := deriveCollation(s, key.Expr)
			if derr != nil {
				return nil, nil, nil, derr
			}
			if coll, err = sortTargetCollation(s.catalog, d); err != nil {
				return nil, nil, nil, err
			}
		}
		slot, err := windowKeySlot(rexpr, "window ORDER BY", windowKeys)
		if err != nil {
			return nil, nil, nil, err
		}
		order = append(order, orderSlot{idx: slot, descending: key.Descending, nullsFirst: key.NullsFirst, collation: coll})
		kt, err := typeFromResolved(ty)
		if err != nil {
			return nil, nil, nil, err
		}
		orderTypes = append(orderTypes, kt)
	}
	// The explicit frame (window.md §6): ROWS / GROUPS integer-count offsets, RANGE value offsets.
	var frame *resolvedFrame
	if wd.Frame != nil {
		f, err := resolveFrame(wd.Frame, order, orderTypes)
		if err != nil {
			return nil, nil, nil, err
		}
		frame = f
	}
	return partition, order, frame, nil
}

// resolveFrame resolves an explicit frame clause (spec/design/window.md §6). GROUPS requires an
// ORDER BY (42P20); a RANGE value offset requires exactly one ORDER BY column (42P20) of an integer,
// decimal, or float type (a timestamp/date key is the deferred D4 follow-on, any other type is
// 0A000). A negative offset is 22013. Mirrors Rust's resolve_frame.
func resolveFrame(f *windowFrame, order []orderSlot, orderTypes []dataType) (*resolvedFrame, error) {
	if err := checkFrameExtent(f); err != nil {
		return nil, err
	}
	isOffset := func(b frameBound) bool { return b.Kind == framePreceding || b.Kind == frameFollowing }
	hasOffset := isOffset(f.Start) || isOffset(f.End)
	switch f.Mode {
	case frameRows:
		start, err := resolveIntBound(f.Start)
		if err != nil {
			return nil, err
		}
		end, err := resolveIntBound(f.End)
		if err != nil {
			return nil, err
		}
		return &resolvedFrame{mode: frameRows, start: start, end: end, exclude: f.Exclude}, nil
	case frameGroups:
		if len(order) == 0 {
			return nil, newError(WindowingError, "GROUPS mode requires an ORDER BY clause")
		}
		start, err := resolveIntBound(f.Start)
		if err != nil {
			return nil, err
		}
		end, err := resolveIntBound(f.End)
		if err != nil {
			return nil, err
		}
		return &resolvedFrame{mode: frameGroups, start: start, end: end, exclude: f.Exclude}, nil
	default: // FrameRange
		if hasOffset {
			if len(order) != 1 {
				return nil, newError(WindowingError,
					"RANGE with offset PRECEDING/FOLLOWING requires exactly one ORDER BY column")
			}
			kt := orderTypes[0]
			if !(kt.IsInteger() || kt.IsDecimal() || kt.IsFloat()) {
				return nil, newError(FeatureNotSupported, fmt.Sprintf(
					"RANGE with offset PRECEDING/FOLLOWING is not supported for column type %s", kt.CanonicalName(),
				))
			}
			start, err := resolveRangeBound(f.Start, kt)
			if err != nil {
				return nil, err
			}
			end, err := resolveRangeBound(f.End, kt)
			if err != nil {
				return nil, err
			}
			return &resolvedFrame{mode: frameRange, start: start, end: end, exclude: f.Exclude}, nil
		}
		// RANGE with only UNBOUNDED / CURRENT ROW bounds — peer/edge based, any number of ORDER BY
		// keys (or none); no key arithmetic, so it reuses the plain bound resolution.
		start, err := resolveIntBound(f.Start)
		if err != nil {
			return nil, err
		}
		end, err := resolveIntBound(f.End)
		if err != nil {
			return nil, err
		}
		return &resolvedFrame{mode: frameRange, start: start, end: end, exclude: f.Exclude}, nil
	}
}

// checkFrameExtent rejects a reversed or impossible frame extent (42P20) before any bound is
// resolved — PostgreSQL's parse-time checks (gram.y frame_extent), in PG's order and with PG's
// messages (spec/design/window.md §6). They apply to every mode (ROWS/RANGE/GROUPS) alike; the
// single-bound form (`ROWS n FOLLOWING`) is caught with its own message by the parser.
func checkFrameExtent(f *windowFrame) error {
	if f.Start.Kind == frameUnboundedFollowing {
		return newError(WindowingError, "frame start cannot be UNBOUNDED FOLLOWING")
	}
	if f.End.Kind == frameUnboundedPreceding {
		return newError(WindowingError, "frame end cannot be UNBOUNDED PRECEDING")
	}
	if f.Start.Kind == frameCurrentRow && f.End.Kind == framePreceding {
		return newError(WindowingError, "frame starting from current row cannot have preceding rows")
	}
	if f.Start.Kind == frameFollowing && (f.End.Kind == framePreceding || f.End.Kind == frameCurrentRow) {
		return newError(WindowingError, "frame starting from following row cannot have preceding rows")
	}
	return nil
}

// resolveIntBound resolves a ROWS/GROUPS frame bound: the offset of `n PRECEDING`/`n FOLLOWING` must
// be a non-negative integer literal (22013 if negative; a non-literal/non-integer offset is 0A000).
func resolveIntBound(b frameBound) (resolvedBound, error) {
	offset := func(e exprNode) (Value, error) {
		if e.Kind == exprLiteral && e.Literal != nil && e.Literal.Kind == literalInt {
			if e.Literal.Int >= 0 {
				return IntValue(e.Literal.Int), nil
			}
			return Value{}, newError(InvalidPrecedingOrFollowingSize,
				"frame starting or ending offset must not be negative")
		}
		return Value{}, newError(FeatureNotSupported, "frame offset must be a non-negative integer literal")
	}
	switch b.Kind {
	case frameUnboundedPreceding:
		return resolvedBound{kind: boundUnboundedPreceding}, nil
	case frameCurrentRow:
		return resolvedBound{kind: boundCurrentRow}, nil
	case frameUnboundedFollowing:
		return resolvedBound{kind: boundUnboundedFollowing}, nil
	case framePreceding:
		v, err := offset(b.Offset)
		if err != nil {
			return resolvedBound{}, err
		}
		return resolvedBound{kind: boundPreceding, offVal: v}, nil
	case frameFollowing:
		v, err := offset(b.Offset)
		if err != nil {
			return resolvedBound{}, err
		}
		return resolvedBound{kind: boundFollowing, offVal: v}, nil
	default:
		return resolvedBound{}, newError(FeatureNotSupported, "unsupported frame bound")
	}
}

// resolveRangeBound resolves a RANGE value-offset bound (window.md §6). The offset literal must be a
// non-negative numeric matching the ordering key type: an integer key takes an integer offset (a
// decimal offset is 0A000, matching PG); a decimal key takes an integer (widened) or decimal offset;
// a float key takes an integer or decimal offset converted to f64 (PG's in_range_float*_float8 — the
// offset is float8 for both f32 and f64 keys). The decimal→f64 conversion traps 22003 on overflow
// (jed's float-cast rule); an int offset is always finite.
func resolveRangeBound(b frameBound, kt dataType) (resolvedBound, error) {
	offset := func(e exprNode) (Value, error) {
		if e.Kind != exprLiteral || e.Literal == nil {
			return Value{}, newError(FeatureNotSupported, "frame offset must be a non-negative numeric literal")
		}
		switch e.Literal.Kind {
		case literalInt:
			if e.Literal.Int < 0 {
				return Value{}, newError(InvalidPrecedingOrFollowingSize,
					"frame starting or ending offset must not be negative")
			}
			if kt.IsFloat() {
				return Float64Value(float64(e.Literal.Int)), nil
			}
			if kt.IsDecimal() {
				return DecimalValue(decimalFromInt64(e.Literal.Int)), nil
			}
			return IntValue(e.Literal.Int), nil
		case literalDecimal:
			if e.Literal.Dec.neg && !e.Literal.Dec.IsZero() {
				return Value{}, newError(InvalidPrecedingOrFollowingSize,
					"frame starting or ending offset must not be negative")
			}
			if kt.IsFloat() {
				f, err := decimalToFloat64(e.Literal.Dec)
				if err != nil {
					return Value{}, err
				}
				return Float64Value(f), nil
			}
			if !kt.IsDecimal() {
				return Value{}, newError(FeatureNotSupported, fmt.Sprintf(
					"RANGE with offset PRECEDING/FOLLOWING is not supported for column type %s and offset type decimal",
					kt.CanonicalName(),
				))
			}
			return DecimalValue(e.Literal.Dec), nil
		default:
			return Value{}, newError(FeatureNotSupported, "frame offset must be a non-negative numeric literal")
		}
	}
	switch b.Kind {
	case frameUnboundedPreceding:
		return resolvedBound{kind: boundUnboundedPreceding}, nil
	case frameCurrentRow:
		return resolvedBound{kind: boundCurrentRow}, nil
	case frameUnboundedFollowing:
		return resolvedBound{kind: boundUnboundedFollowing}, nil
	case framePreceding:
		v, err := offset(b.Offset)
		if err != nil {
			return resolvedBound{}, err
		}
		return resolvedBound{kind: boundPreceding, offVal: v}, nil
	case frameFollowing:
		v, err := offset(b.Offset)
		if err != nil {
			return resolvedBound{}, err
		}
		return resolvedBound{kind: boundFollowing, offVal: v}, nil
	default:
		return resolvedBound{}, newError(FeatureNotSupported, "unsupported frame bound")
	}
}

// aggArg returns the single argument of a non-star aggregate call. Each aggregate takes
// exactly one argument; a different count matches no aggregate overload and is 42883 (PG).
func aggArg(fc *funcCallExpr) (exprNode, error) {
	if len(fc.Args) != 1 {
		return exprNode{}, newError(UndefinedFunction, "no aggregate function matches the given argument count").
			hinted(hintFunctionNoMatch)
	}
	return *fc.Args[0], nil
}

// resolveAggArgs resolves the arguments of a multi-argument aggregate call in sub (aggregates are
// forbidden in them) and selects its catalog overload (aggregates.md §23). The overload must match
// every argument's family; failing that, an untyped NULL or a bare string literal is unknown-typed and
// adopts its slot's family (the scalar functions' rule, functions.md §9.1): string_agg(b, ',') reads
// ',' as bytea when b is. An unknown argument is then re-resolved with that family's type. When no
// built-in overload matches and the name has host aggregates (extensibility.md §4.2.3), it returns the
// arguments as first resolved with a nil overload, for the caller to match against those.
func resolveAggArgs(s *scope, fc *funcCallExpr, sub *aggCtx, params *paramTypes) ([]*rExpr, []resolvedType, *aggregateDesc, error) {
	name := fc.Name
	args := make([]*rExpr, len(fc.Args))
	tys := make([]resolvedType, len(fc.Args))
	for i, a := range fc.Args {
		if exprHasWindow(*a) {
			return nil, nil, nil, newError(GroupingError, "aggregate function calls cannot contain window function calls")
		}
		r, t, err := resolveArg(s, *a, nil, sub, params)
		if err != nil {
			return nil, nil, nil, err
		}
		args[i], tys[i] = r, t
	}
	literals := bareStringLiterals(fc.Args)
	asResolved, asResolvedTys := slices.Clone(args), slices.Clone(tys)
	desc, err := reservedOf(s).selectAggregateOverload(name, tys, nil)
	// No overload takes a bpchar argument as written: read each through the implicit bpchar → text
	// cast (string_agg(bpchar, text) — bpchar.md §7) and try again.
	if err == nil && desc == nil && slices.ContainsFunc(tys, func(t resolvedType) bool { return t.kind == rtBpchar }) {
		for i := range tys {
			if tys[i].kind == rtBpchar {
				args[i], tys[i] = bpcharToText(args[i]), resolvedType{kind: rtText}
			}
		}
		desc, err = reservedOf(s).selectAggregateOverload(name, tys, nil)
	}
	if err == nil && desc == nil && literals != nil {
		desc, err = reservedOf(s).selectAggregateOverload(name, tys, literals)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if desc == nil {
		if hostRegistryOf(s).isAggregate(name) {
			// The host aggregates of the name come first, then convertedAggArgs (the caller's).
			return asResolved, asResolvedTys, nil, nil
		}
		if cargs, ctys, cdesc, err := convertedAggArgs(s, fc, asResolved, asResolvedTys, sub, params); err != nil || cdesc != nil {
			return cargs, ctys, cdesc, err
		}
		return nil, nil, nil, noAggOverload(name)
	}
	if err := adoptAggUnknowns(s, fc, desc, args, tys, literals, sub, params); err != nil {
		return nil, nil, nil, err
	}
	numericSlotsToFloat(desc, args, tys)
	return args, tys, desc, nil
}

// numericSlotsToFloat casts each integer or decimal argument in a "numeric" pseudo-family slot (the
// two-argument statistical aggregates, aggregates.md §23) to f64: PostgreSQL defines them over
// (float8, float8) only, and an integer or decimal reaches them by its implicit cast (float.md §6),
// a cast node evaluated and charged on each row the aggregate consumes.
func numericSlotsToFloat(desc *aggregateDesc, args []*rExpr, tys []resolvedType) {
	for i, fam := range desc.ArgFamilies {
		if fam == "numeric" && i < len(tys) && isIntOrDecimalKind(tys[i].kind) {
			args[i], tys[i] = castToFloat(args[i], tys[i], scalarFloat64), resolvedTypeOf(scalarFloat64)
		}
	}
}

// adoptAggUnknowns re-reads each unknown argument of a multi-argument aggregate call (an untyped
// NULL, a $N or a bare string literal) as its selected overload's slot family.
func adoptAggUnknowns(s *scope, fc *funcCallExpr, desc *aggregateDesc, args []*rExpr, tys []resolvedType, literals []bool, sub *aggCtx, params *paramTypes) error {
	for i := range tys {
		literal := literals != nil && literals[i]
		if tys[i].kind != rtNull && !literal {
			continue
		}
		st, ok := familyParamType(desc.ArgFamilies[i])
		if !ok {
			continue
		}
		if fc.Args[i].Kind == exprParam || literal {
			r, t, err := resolve(s, *fc.Args[i], &st, sub, params)
			if err != nil {
				return err
			}
			args[i], tys[i] = r, t
		} else {
			tys[i] = resolvedTypeOf(st)
		}
	}
	return nil
}

// convertedAggArgs selects a multi-argument built-in aggregate's overload over its arguments args
// (of types tys, as resolved) with each host-registered argument converted through the registered
// implicit cast into its slot's family (host-types.md §5.2 "A built-in function's slot"): the
// overload matching no argument as written, it is tried after the host aggregates of the name. A
// nil overload (and no error) when nothing converts or no overload matches the converted arguments.
func convertedAggArgs(s *scope, fc *funcCallExpr, args []*rExpr, tys []resolvedType, sub *aggCtx, params *paramTypes) ([]*rExpr, []resolvedType, *aggregateDesc, error) {
	cargs, ctys, ok := convertAggregateArgs(s, fc.Name, args, tys, params)
	if !ok {
		return nil, nil, nil, nil
	}
	literals := bareStringLiterals(fc.Args)
	desc, err := reservedOf(s).selectAggregateOverload(fc.Name, ctys, nil)
	if err == nil && desc == nil && literals != nil {
		desc, err = reservedOf(s).selectAggregateOverload(fc.Name, ctys, literals)
	}
	if err != nil || desc == nil {
		return nil, nil, nil, nil
	}
	if err := adoptAggUnknowns(s, fc, desc, cargs, ctys, literals, sub, params); err != nil {
		return nil, nil, nil, err
	}
	numericSlotsToFloat(desc, cargs, ctys)
	return cargs, ctys, desc, nil
}

// convertAggregateArgs converts each host-registered argument of a built-in aggregate call through
// the one registered implicit cast reaching its slot's family in the catalog rows of the call's name
// and arity (host-types.md §5.2): the cast wraps the argument, so it is evaluated, and charged as a
// call, on each row the aggregate consumes. ok=false when no argument converts.
func convertAggregateArgs(s *scope, name string, args []*rExpr, tys []resolvedType, params *paramTypes) ([]*rExpr, []resolvedType, bool) {
	reg := hostRegistryOf(s)
	if !reg.castsHostToBuiltin() {
		return nil, nil, false
	}
	var cargs []*rExpr
	var ctys []resolvedType
	for i, t := range tys {
		if !isHostRegistered(t) {
			continue
		}
		var fams []string
		for _, a := range reg.reservedTier().aggregateRows(name) {
			if a.Arg == "expr" && len(a.ArgFamilies) == len(tys) {
				if f := a.ArgFamilies[i]; !polymorphicFamily(f) && !slices.Contains(fams, f) {
					fams = append(fams, f)
				}
			}
		}
		c := hostFamiliesCast(reg, t, fams, true)
		if c == nil {
			continue
		}
		if cargs == nil {
			cargs, ctys = slices.Clone(args), slices.Clone(tys)
		}
		cargs[i], ctys[i] = hostCastNode(reg, c, args[i]), c.targetType()
	}
	if cargs == nil {
		return nil, nil, false
	}
	// The cast's host code runs per row: a discarded lane attempt cannot take it back (cost.md §6.1).
	params.attemptUnsafe = true
	return cargs, ctys, true
}

// convertedAggOverload is the single-argument built-in aggregate overload over argument r (of type
// t) converted by convertAggregateArgs, tried when no overload takes it as written; desc is nil
// when nothing converts or no overload takes the converted argument.
func convertedAggOverload(s *scope, name string, r *rExpr, t resolvedType, params *paramTypes) (*aggregateDesc, *rExpr, resolvedType) {
	cargs, ctys, ok := convertAggregateArgs(s, name, []*rExpr{r}, []resolvedType{t}, params)
	if !ok {
		return nil, r, t
	}
	desc := reservedOf(s).lookupAggregateOverload(name, ctys[0])
	if desc == nil {
		return nil, r, t
	}
	return desc, cargs[0], ctys[0]
}

// isUndefinedFunction reports a 42883: no overload of a name matches the arguments.
func isUndefinedFunction(err error) bool {
	ee, ok := err.(*EngineError)
	return ok && ee.State == UndefinedFunction
}

// selectAggregateOverload picks a multi-argument aggregate's overload. With literals nil only an
// untyped NULL is unknown (it matches any slot); otherwise a marked bare string literal is unknown
// too, matching the slots literalAdapts admits. Several candidates are narrowed as for a scalar
// function: at each unknown position text wins, else the family every candidate shares; any other
// disagreement is 42725.
func (t *reservedTier) selectAggregateOverload(name string, tys []resolvedType, literals []bool) (*aggregateDesc, error) {
	var candidates []*aggregateDesc
	for _, a := range t.aggregateRows(name) {
		if a.Arg != "expr" || len(a.ArgFamilies) != len(tys) {
			continue
		}
		match := true
		for j, slot := range a.ArgFamilies {
			switch {
			case literals != nil && literals[j]:
				match = literalAdapts(slot)
			case tys[j].kind == rtNull:
			default:
				match = familyMatches(slot, tys[j])
			}
			if !match {
				break
			}
		}
		if match {
			candidates = append(candidates, a)
		}
	}
	if len(candidates) <= 1 {
		if len(candidates) == 0 {
			return nil, nil
		}
		return candidates[0], nil
	}
	kept := candidates
	for i := range tys {
		if tys[i].kind != rtNull && !(literals != nil && literals[i]) {
			continue
		}
		pick, agree := "", true
		for _, a := range kept {
			if a.ArgFamilies[i] == "text" {
				pick = "text"
			}
			if a.ArgFamilies[i] != kept[0].ArgFamilies[i] {
				agree = false
			}
		}
		if pick == "" {
			if !agree {
				return nil, ambiguousFuncOverload(name)
			}
			continue
		}
		var next []*aggregateDesc
		for _, a := range kept {
			if a.ArgFamilies[i] == pick {
				next = append(next, a)
			}
		}
		kept = next
	}
	if len(kept) != 1 {
		return nil, ambiguousFuncOverload(name)
	}
	return kept[0], nil
}

// checkPolymorphicAggOperand rejects an untyped NULL operand of an aggregate whose result type is
// derived from it (array_agg — aggregates.md §23). PostgreSQL's 42725: array_agg has an element and
// an array overload, and an unknown argument matches both.
func checkPolymorphicAggOperand(desc *aggregateDesc, t resolvedType) error {
	if desc.Result == "array_of_input" && t.kind == rtNull {
		return ambiguousFuncOverload(toLowerASCII(desc.Surface))
	}
	return nil
}

// noAggOverload is 42883 — an aggregate over an operand family it has no overload for.
func noAggOverload(fn string) error {
	return newError(UndefinedFunction, "no "+fn+" aggregate for that argument type").hinted(hintFunctionNoMatch)
}

// noFuncOverload is 42883 — a scalar function over argument types it has no overload for.
func noFuncOverload(fn string) error {
	return newError(UndefinedFunction, "no "+fn+" function for those argument types").hinted(hintFunctionNoMatch)
}

// noZeroArgFunction is the 42883 of `f(*)` — read as f() — where f has no zero-argument form
// (PostgreSQL's "function f() does not exist", aggregates.md §5).
func noZeroArgFunction(fn string) error {
	return newError(UndefinedFunction, "function "+fn+"() does not exist").hinted(hintFunctionNoMatch)
}

// ambiguousFuncOverload is the 42725 raised when an unknown-typed argument leaves several overloads
// of fn standing (functions.md §9.1) — the caller writes a cast to choose one.
func ambiguousFuncOverload(fn string) error {
	return newError(AmbiguousFunction, "function "+fn+" is not unique for those argument types").
		hinted(hintFunctionAmbiguous)
}
