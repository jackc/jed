package jed

import (
	"slices"
	"sort"
	"strings"
)

// Operator, aggregate and cast definitions (spec/design/builtin-registration.md D12 item 7, step
// D12b): CREATE OPERATOR, CREATE AGGREGATE and CREATE CAST bind a database's operator, aggregate or
// cast to functions — a database's function definitions (funcdef.go) or the environment's preloaded
// functions — as RegisterOperator, RegisterAggregate and RegisterCast bind the preloaded tier's. A
// definition is a catalog object written to the file (format.md *Operator entry*, *Aggregate entry*,
// *Cast entry*). Its operand, argument, state and cast types are signature types: built-in scalars
// and host types, as the preloaded tier's are (0A000 for a database's own types and for arrays).
// A database's view of the host registry (snapshot.funcRegistry) appends its operators, aggregates
// and casts after the preloaded ones, bound to the functions they name; one whose function or types
// the environment does not provide is left out, and SQL then finds no such operator, aggregate or
// cast.

// operDef is an operator definition (CREATE OPERATOR).
type operDef struct {
	// Name is the operator's symbol.
	Name string
	// Left is the left operand's type spelling, "" for a prefix operator; Right the right operand's.
	Left, Right string
	// Function names the function computing the operator, taking (Left, Right), or (Right) for a
	// prefix operator: its signature is implied, as PostgreSQL's CREATE OPERATOR implies it.
	Function string
	// Commutator and Negator are the declared partner symbols ("" for none): the commutator is the
	// operator of the symbol over (Right, Left), the negator the one over (Left, Right). A partner
	// that does not exist yet is PostgreSQL's shell operator: the link holds once it is created.
	Commutator, Negator string
	// Restrict is the declared selectivity class (RESTRICT = match | matching | opaque).
	Restrict Selectivity
}

// prefix reports a prefix operator (no left operand).
func (d *operDef) prefix() bool { return d.Left == "" }

// key is the definition's catalog key: symbol(left,right), the left spelling empty for a prefix
// operator.
func (d *operDef) key() string { return operDefKey(d.Name, d.Left, d.Right) }

func operDefKey(sym, left, right string) string { return sym + "(" + left + "," + right + ")" }

// display is the operator as messages name it: sym(left, right), NONE for a prefix operator's left.
func (d *operDef) display() string {
	l := d.Left
	if l == "" {
		l = "NONE"
	}
	return d.Name + "(" + l + ", " + d.Right + ")"
}

// argTypes are the spellings of the operator function's parameters.
func (d *operDef) argTypes() []string {
	if d.prefix() {
		return []string{d.Right}
	}
	return []string{d.Left, d.Right}
}

// createStatement is a CREATE OPERATOR statement that recreates the definition (jed_operators'
// definition column, introspection.md §5.7).
func (d *operDef) createStatement() string {
	var b strings.Builder
	b.WriteString("CREATE OPERATOR " + d.Name + " (FUNCTION = " + d.Function)
	if !d.prefix() {
		b.WriteString(", LEFTARG = " + d.Left)
	}
	b.WriteString(", RIGHTARG = " + d.Right)
	if d.Commutator != "" {
		b.WriteString(", COMMUTATOR = " + d.Commutator)
	}
	if d.Negator != "" {
		b.WriteString(", NEGATOR = " + d.Negator)
	}
	if d.Restrict != SelectivityOpaque {
		b.WriteString(", RESTRICT = " + d.Restrict.class())
	}
	b.WriteString(")")
	return b.String()
}

// aggDef is an aggregate definition (CREATE AGGREGATE).
type aggDef struct {
	Name string
	// Args are the argument types' spellings (at least one).
	Args []string
	// SFunc names the transition function, taking (SType, Args…) and returning SType.
	SFunc string
	SType string
	// FinalFunc names the final function, taking (SType), or "" for none: the result is then the
	// state.
	FinalFunc string
	// InitCond is the initial state's text (nil: none, a NULL initial state).
	InitCond *string
}

func (d *aggDef) key() string { return funcDefKey(d.Name, d.Args) }

func (d *aggDef) display() string { return d.Name + "(" + strings.Join(d.Args, ", ") + ")" }

// createStatement is a CREATE AGGREGATE statement that recreates the definition (jed_aggregates'
// definition column, introspection.md §5.8).
func (d *aggDef) createStatement() string {
	var b strings.Builder
	b.WriteString("CREATE AGGREGATE " + d.Name + "(" + strings.Join(d.Args, ", ") + ") (SFUNC = " + d.SFunc + ", STYPE = " + d.SType)
	if d.FinalFunc != "" {
		b.WriteString(", FINALFUNC = " + d.FinalFunc)
	}
	if d.InitCond != nil {
		b.WriteString(", INITCOND = '" + strings.ReplaceAll(*d.InitCond, "'", "''") + "'")
	}
	b.WriteString(")")
	return b.String()
}

// castDef is a cast definition (CREATE CAST … WITH FUNCTION).
type castDef struct {
	Source, Target string
	// Function names the cast function, taking (Source) and returning Target.
	Function string
	Context  CastContext
}

// key is the definition's catalog key: source,target.
func (d *castDef) key() string { return castDefKey(d.Source, d.Target) }

func castDefKey(source, target string) string { return source + "," + target }

func (d *castDef) display() string { return "cast from type " + d.Source + " to type " + d.Target }

// contextWord is the cast's context as jed_casts and the definition spell it.
func (d *castDef) contextWord() string {
	switch d.Context {
	case CastImplicit:
		return "implicit"
	case CastAssignment:
		return "assignment"
	}
	return "explicit"
}

// createStatement is a CREATE CAST statement that recreates the definition (jed_casts' definition
// column, introspection.md §5.9).
func (d *castDef) createStatement() string {
	s := "CREATE CAST (" + d.Source + " AS " + d.Target + ") WITH FUNCTION " + d.Function + "(" + d.Source + ")"
	switch d.Context {
	case CastImplicit:
		s += " AS IMPLICIT"
	case CastAssignment:
		s += " AS ASSIGNMENT"
	}
	return s
}

// ---- the snapshot's maps --------------------------------------------------------------------------

// sortedDefs is m's values in ascending key byte order (CLAUDE.md §8).
func sortedDefs[T any](m map[string]*T) []*T {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*T, len(keys))
	for i, k := range keys {
		out[i] = m[k]
	}
	return out
}

// cloneDefs copies a definition map shallowly (a definition is never mutated in place); nil stays nil.
func cloneDefs[T any](m map[string]*T) map[string]*T {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]*T, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (s *snapshot) putOperator(d *operDef) {
	s.bumpCatGen()
	if s.operators == nil {
		s.operators = map[string]*operDef{}
	}
	s.operators[d.key()] = d
}

func (s *snapshot) removeOperator(key string) {
	s.bumpCatGen()
	delete(s.operators, key)
}

func (s *snapshot) operatorsSorted() []*operDef { return sortedDefs(s.operators) }

func (s *snapshot) putAggregate(d *aggDef) {
	s.bumpCatGen()
	if s.aggregates == nil {
		s.aggregates = map[string]*aggDef{}
	}
	s.aggregates[d.key()] = d
}

func (s *snapshot) removeAggregate(key string) {
	s.bumpCatGen()
	delete(s.aggregates, key)
}

func (s *snapshot) aggregatesSorted() []*aggDef { return sortedDefs(s.aggregates) }

func (s *snapshot) putCast(d *castDef) {
	s.bumpCatGen()
	if s.casts == nil {
		s.casts = map[string]*castDef{}
	}
	s.casts[d.key()] = d
}

func (s *snapshot) removeCast(key string) {
	s.bumpCatGen()
	delete(s.casts, key)
}

func (s *snapshot) castsSorted() []*castDef { return sortedDefs(s.casts) }

// hasDefinitions reports any function, operator, aggregate or cast definition.
func (s *snapshot) hasDefinitions() bool {
	return len(s.functions)+len(s.operators)+len(s.aggregates)+len(s.casts) > 0
}

// aggregateNamed reports a definition of an aggregate named name.
func (s *snapshot) aggregateNamed(name string) bool {
	for _, d := range s.aggregates {
		if d.Name == name {
			return true
		}
	}
	return false
}

// ---- types ------------------------------------------------------------------------------------------

// sigOfSpelling is the signature type a stored spelling names: a built-in scalar or a host type
// (ok=false for a database's own type, a pseudo-type or an array, and for a spelling no type of the
// database or the environment has).
func (s *snapshot) sigOfSpelling(text string) (hostSigType, bool) {
	t, err := s.funcType(text)
	if err != nil || t.pseudo || t.domain != "" || t.table != "" {
		return hostSigType{}, false
	}
	if t.rt.kind == rtArray || t.rt.kind == rtComposite || t.rt.kind == rtEnum {
		return hostSigType{}, false
	}
	return sigOfResolved(t.rt)
}

// defSigType resolves a declared type of an operator, aggregate or cast definition to its stored
// spelling and signature type: 42704 for a type that does not exist, 0A000 for one that is no
// signature type (a database's enum, composite, domain or table row type, a pseudo-type, an array).
func (s *snapshot) defSigType(what string, decl funcParamDecl) (string, hostSigType, error) {
	sp, err := s.funcTypeSpelling(decl.TypeName, decl.Array)
	if err != nil {
		return "", hostSigType{}, positionError(err, decl.TypePos)
	}
	sig, ok := s.sigOfSpelling(sp)
	if !ok {
		return "", hostSigType{}, positionError(newError(FeatureNotSupported,
			what+" over type "+sp+" is not supported: its types are built-in and host types"), decl.TypePos)
	}
	return sp, sig, nil
}

// sigsOfSpellings maps spellings to signature types (ok=false when one names none).
func (s *snapshot) sigsOfSpellings(texts []string) ([]hostSigType, bool) {
	out := make([]hostSigType, len(texts))
	for i, t := range texts {
		sig, ok := s.sigOfSpelling(t)
		if !ok {
			return nil, false
		}
		out[i] = sig
	}
	return out, true
}

// exactFunction is the id of the function named name taking exactly args (a concrete signature),
// preloaded functions first; ok=false for none.
func (r *hostRegistry) exactFunction(name string, args []hostSigType) (int, bool) {
	if r == nil {
		return -1, false
	}
	for i := range r.functions {
		f := &r.functions[i]
		if f.name == name && !f.generic() && sameSig(f.argTypes, args) {
			return i, true
		}
	}
	return -1, false
}

// ---- binding into the database's registry view ------------------------------------------------------

// bindDefinitions appends the database's operators, aggregates and casts to r, the database's view of
// the registry, whose functions already hold the database's function definitions.
func (s *snapshot) bindDefinitions(r *hostRegistry) {
	if len(s.operators) > 0 {
		s.bindOperators(r)
	}
	if len(s.aggregates) > 0 {
		s.bindAggregates(r)
	}
	if len(s.casts) > 0 {
		s.bindCasts(r)
	}
}

// operatorIndex is the index in ops of the binary (or, with prefix, prefix) operator symbol over
// (left, right), or -1.
func operatorIndex(ops []hostOperatorEntry, symbol string, left, right hostSigType, prefix bool) int {
	for i := range ops {
		o := &ops[i]
		if o.symbol == symbol && o.prefix == prefix && (prefix || o.left.equal(left)) && o.right.equal(right) {
			return i
		}
	}
	return -1
}

// bindOperators appends the database's operators, then links each declared commutator and negator
// that exists, both ways (PostgreSQL's link fill-in: a preloaded partner with no link of its own
// takes the database operator as its partner in this view).
func (s *snapshot) bindOperators(r *hostRegistry) {
	ops := slices.Clone(r.operators)
	first := len(ops)
	for _, d := range s.operatorsSorted() {
		sigs, ok := s.sigsOfSpellings(d.argTypes())
		if !ok {
			continue
		}
		fn, ok := r.exactFunction(d.Function, sigs)
		if !ok {
			continue
		}
		e := hostOperatorEntry{symbol: d.Name, right: sigs[len(sigs)-1], fn: fn, selectivity: d.Restrict, prefix: d.prefix(), def: d}
		if !d.prefix() {
			e.left = sigs[0]
		}
		if operatorIndex(ops, e.symbol, e.left, e.right, e.prefix) >= 0 {
			continue // a preloaded operator of the same symbol and types masks it (D1)
		}
		ops = append(ops, e)
	}
	for i := first; i < len(ops); i++ {
		e := &ops[i]
		d := e.def
		if d.Commutator != "" && !e.prefix {
			if d.Commutator == d.Name && e.left.equal(e.right) {
				e.commutator = d.Name
			} else if j := operatorIndex(ops, d.Commutator, e.right, e.left, false); j >= 0 {
				e.commutator = d.Commutator
				if ops[j].commutator == "" {
					ops[j].commutator = d.Name
				}
			}
		}
		if d.Negator != "" {
			if j := operatorIndex(ops, d.Negator, e.left, e.right, e.prefix); j >= 0 {
				e.negator = d.Negator
				if ops[j].negator == "" {
					ops[j].negator = d.Name
				}
			}
		}
	}
	r.operators = ops
}

// aggFunctionUsable is why function fn cannot be an aggregate's transition or final function, or
// "": the aggregate calls it per row outside a call node, so not with a prepare hook; strict
// (PostgreSQL's strict transition, the only fold a host aggregate has) and immutable (an
// aggregate's step reads no session input, extensibility.md §4.2.3).
func aggFunctionUsable(fn *hostFuncEntry) string {
	switch {
	case fn.prepare != nil:
		return "it has a prepare hook"
	case !fn.strict:
		return "it is not STRICT"
	case fn.volatility != VolatilityImmutable:
		return "it is not IMMUTABLE"
	}
	return ""
}

// aggFunctionCall calls function id of r over one row's values for an aggregate's step or final,
// under the aggregate context's meter, charged as a call of it in SQL is: a callback's declared cost
// (a final's here; a step's is the aggregate's cost, which the fold charges) and size-scaled cost, its
// kernel, and its result checked against its declared type; an engine kernel's built-in node over the
// values as columns, charging what the node charges. env is the environment whose casing table a
// casing kernel reads.
func aggFunctionCall(env *Environment, r *hostRegistry, id int, final bool) func(ctx *HostContext, vals []Value) (Value, error) {
	fn := r.function(id)
	if fn.ekernel != nil {
		cols := make([]*rExpr, len(fn.argTypes))
		for i, t := range fn.argTypes {
			cols[i] = &rExpr{kind: reColumn, index: i, result: t.scalar}
		}
		node, _ := engineKernelCallNode(r, id, fn.name, cols, false)
		ev := &evalEnv{exec: &engine{session: sessionState{env: env}}}
		return func(ctx *HostContext, vals []Value) (Value, error) {
			return node.eval(storedRow(vals), ev, ctx.meter)
		}
	}
	return func(ctx *HostContext, vals []Value) (Value, error) {
		m := ctx.meter
		if final {
			m.Charge(fn.cost)
			if err := m.Checkpoint(); err != nil {
				return Value{}, err
			}
		}
		if err := fn.chargeSize(m, vals); err != nil {
			return Value{}, err
		}
		var sc hostCallScratch
		sc.ctx.bindFunc(fn, nil, nil, m, nil, fn.static, false)
		out, err := fn.callOneIn(&sc.ctx, &sc, vals, fn.argTypes)
		if err != nil {
			return Value{}, err
		}
		if out.IsNull() {
			return out, nil
		}
		return fn.checkResult(out)
	}
}

// aggFunctionCost is what the fold charges per step of transition function fn: a callback's declared
// cost; an engine kernel's node charges its own.
func aggFunctionCost(fn *hostFuncEntry) int64 {
	if fn.ekernel != nil {
		return 0
	}
	return fn.cost
}

// bindAggregate is the registry entry of aggregate d over r's functions; ok=false when its types or
// functions are not all available.
func (s *snapshot) bindAggregate(r *hostRegistry, d *aggDef) (hostAggEntry, bool) {
	args, ok := s.sigsOfSpellings(d.Args)
	if !ok {
		return hostAggEntry{}, false
	}
	state, ok := s.sigOfSpelling(d.SType)
	if !ok {
		return hostAggEntry{}, false
	}
	sf, ok := r.exactFunction(d.SFunc, append([]hostSigType{state}, args...))
	if !ok {
		return hostAggEntry{}, false
	}
	sfn := r.function(sf)
	if !sfn.result.equal(state) || aggFunctionUsable(sfn) != "" {
		return hostAggEntry{}, false
	}
	call := aggFunctionCall(s.env, r, sf, false)
	e := hostAggEntry{
		name: d.Name, argTypes: args, state: state, result: state, cost: aggFunctionCost(sfn), def: d,
		step: func(ctx *HostContext, st Value, a []Value) (Value, error) {
			vals := make([]Value, 0, 1+len(a))
			vals = append(vals, st)
			return call(ctx, append(vals, a...))
		},
	}
	if d.FinalFunc != "" {
		ff, ok := r.exactFunction(d.FinalFunc, []hostSigType{state})
		if !ok {
			return hostAggEntry{}, false
		}
		ffn := r.function(ff)
		if aggFunctionUsable(ffn) != "" {
			return hostAggEntry{}, false
		}
		fcall := aggFunctionCall(s.env, r, ff, true)
		e.result = ffn.result
		e.final = func(ctx *HostContext, st Value) (Value, error) { return fcall(ctx, []Value{st}) }
	}
	if d.InitCond != nil {
		v, err := parseSigText(state, *d.InitCond)
		if err != nil {
			return hostAggEntry{}, false
		}
		e.initial, e.hasInitial = v, true
	}
	return e, true
}

// bindAggregates appends the database's aggregates.
func (s *snapshot) bindAggregates(r *hostRegistry) {
	aggs := slices.Clone(r.aggregates)
	for _, d := range s.aggregatesSorted() {
		e, ok := s.bindAggregate(r, d)
		if !ok {
			continue
		}
		masked := false
		for i := range aggs {
			if aggs[i].name == e.name && sameSig(aggs[i].argTypes, e.argTypes) {
				masked = true
			}
		}
		if !masked {
			aggs = append(aggs, e)
		}
	}
	r.aggregates = aggs
}

// castFunctionUsable is why function fn cannot back a cast, or "" (RegisterCast's rules): a cast's
// value loops call it per value, so not an engine kernel; it is applied where no call is resolved, so
// no prepare hook.
func castFunctionUsable(fn *hostFuncEntry) string {
	switch {
	case fn.ekernel != nil:
		return "it names an engine kernel, which cannot back a cast yet"
	case fn.prepare != nil:
		return "it has a prepare hook, which cannot back a cast"
	}
	return ""
}

// bindCasts appends the database's casts and rebuilds the view's cast index. A cast over a pair the
// preloaded registry already has is left out (D1: the preloaded tier first).
func (s *snapshot) bindCasts(r *hostRegistry) {
	casts := slices.Clone(r.casts)
	for _, d := range s.castsSorted() {
		src, ok1 := s.sigOfSpelling(d.Source)
		dst, ok2 := s.sigOfSpelling(d.Target)
		if !ok1 || !ok2 {
			continue
		}
		if _, ok := r.lookupCast(src, dst); ok {
			continue
		}
		fn, ok := r.exactFunction(d.Function, []hostSigType{src})
		if !ok || !r.function(fn).result.equal(dst) || castFunctionUsable(r.function(fn)) != "" {
			continue
		}
		casts = append(casts, hostCastEntry{source: src, target: dst, fn: fn, context: d.Context})
	}
	r.casts = casts
	r.castIndex, r.builtinCastTargets = nil, nil
	r.indexCasts()
}

// parseSigText reads text as a value of signature type t, as a string literal of the type is read
// (an aggregate's INITCOND): a host type's input, or a built-in type's literal input. A zone-less
// timestamptz text reads as UTC, so the state never depends on the session (PostgreSQL reads an
// INITCOND in the session's zone at execution).
func parseSigText(t hostSigType, text string) (Value, error) {
	if t.isHost() {
		return parseHost(t.host, text)
	}
	node, _, err := coerceStringLiteral(text, t.scalar, typmod{}, &inputZone{zone: zoneRef{Fixed: true}})
	if err != nil {
		return Value{}, err
	}
	return node.eval(nil, &evalEnv{}, newMeter())
}
