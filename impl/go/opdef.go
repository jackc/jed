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
	// MSFunc, MInvFunc and MSType are the moving-aggregate implementation's transition, inverse
	// transition (each taking (MSType, Args…) and returning MSType) and state type, all "" for none;
	// MFinalFunc its final function ("" for none) and MInitCond its initial state's text.
	MSFunc, MInvFunc, MSType, MFinalFunc string
	MInitCond                            *string
	// CombineFunc names the combine function, taking (SType, SType) and returning SType, "" for
	// none: recorded and checked, never called (jed combines no partial states).
	CombineFunc string
	// OrderedSet marks an ordered-set aggregate, name(direct ORDER BY aggregated): Args' first
	// NumDirect entries are its direct arguments, the rest its aggregated ones; SFunc takes (SType,
	// aggregated…) and FinalFunc (SType, direct…). Hypothetical marks a hypothetical-set one.
	OrderedSet   bool
	NumDirect    int
	Hypothetical bool
	// FinalExtra is FINALFUNC_EXTRA: FinalFunc also takes the aggregated arguments (every argument
	// of a plain aggregate), passed as NULLs — (SType, Args…).
	FinalExtra bool
	// Kernel names the engine aggregate kernel computing the whole aggregate (CREATE AGGREGATE …
	// (KERNEL = 'k'), builtin-registration.md §8 item 12 (a)), "" for none. A kernel aggregate has
	// no other attribute: SFunc and SType are "", and its result is the kernel's.
	Kernel string
}

func (d *aggDef) key() string { return funcDefKey(d.Name, d.Args) }

func (d *aggDef) display() string { return d.Name + "(" + d.argList() + ")" }

// kind is the aggregate's function kind (D10).
func (d *aggDef) kind() funcKind {
	if d.OrderedSet {
		return funcKindOrderedSet
	}
	return funcKindAggregate
}

// finalArgs is what the final function takes: the state, then the direct arguments of an ordered-set
// aggregate, or with FINALFUNC_EXTRA every argument.
func (d *aggDef) finalArgs(state defType, args []defType) []defType {
	out := []defType{state}
	if d.FinalExtra {
		return append(out, args...)
	}
	if d.OrderedSet {
		return append(out, args[:d.NumDirect]...)
	}
	return out
}

// finalExtras is how many NULLs follow the state and the direct arguments in a call of the final
// function (FINALFUNC_EXTRA's aggregated arguments).
func (d *aggDef) finalExtras() int {
	if !d.FinalExtra {
		return 0
	}
	return len(d.Args) - d.NumDirect
}

// argList spells the argument types, "*" for an aggregate of none, and an ordered-set aggregate's as
// PostgreSQL does: "direct ORDER BY aggregated", or "ORDER BY aggregated" without direct ones.
func (d *aggDef) argList() string {
	if len(d.Args) == 0 {
		return "*"
	}
	if d.OrderedSet {
		agg := "ORDER BY " + strings.Join(d.Args[d.NumDirect:], ", ")
		if d.NumDirect == 0 {
			return agg
		}
		return strings.Join(d.Args[:d.NumDirect], ", ") + " " + agg
	}
	return strings.Join(d.Args, ", ")
}

// createStatement is a CREATE AGGREGATE statement that recreates the definition (jed_aggregates'
// definition column, introspection.md §5.8).
func (d *aggDef) createStatement() string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	if d.Kernel != "" {
		return "CREATE AGGREGATE " + d.Name + "(" + d.argList() + ") (KERNEL = " + quote(d.Kernel) + ")"
	}
	var b strings.Builder
	b.WriteString("CREATE AGGREGATE " + d.Name + "(" + d.argList() + ") (SFUNC = " + d.SFunc + ", STYPE = " + d.SType)
	if d.FinalFunc != "" {
		b.WriteString(", FINALFUNC = " + d.FinalFunc)
	}
	if d.FinalExtra {
		b.WriteString(", FINALFUNC_EXTRA")
	}
	if d.CombineFunc != "" {
		b.WriteString(", COMBINEFUNC = " + d.CombineFunc)
	}
	if d.InitCond != nil {
		b.WriteString(", INITCOND = " + quote(*d.InitCond))
	}
	if d.MSFunc != "" {
		b.WriteString(", MSFUNC = " + d.MSFunc + ", MINVFUNC = " + d.MInvFunc + ", MSTYPE = " + d.MSType)
		if d.MFinalFunc != "" {
			b.WriteString(", MFINALFUNC = " + d.MFinalFunc)
		}
		if d.MInitCond != nil {
			b.WriteString(", MINITCOND = " + quote(*d.MInitCond))
		}
	}
	if d.Hypothetical {
		b.WriteString(", HYPOTHETICAL")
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

// defType is a type an operator, aggregate or cast definition names: its stored spelling (a
// *Function entry* type spelling) and its binding in the database, as a function definition's
// parameter type is bound (funcType): a built-in or host type, a database's enum, composite or
// domain type, a table's row type, or an array of one.
type defType struct {
	sp string
	b  funcBoundType
}

// rt is the type's value type (a domain's base, as a definition's parameter takes it).
func (t defType) rt() resolvedType { return t.b.rt }

// sig is the type as a signature type: ok only for a built-in scalar or host type that is not a
// domain (a database type, an array or a range has none).
func (t defType) sig() (hostSigType, bool) {
	sl := t.operatorSlot()
	return sl.sig, sl.concreteScalar() && sl.sig != noSig
}

// Keep a domain or a table row distinct from its underlying value type.
func (t defType) operatorSlot() hostSlot {
	if t.b.domain != "" || t.b.table != "" {
		return hostSlot{sig: noSig}
	}
	return t.b.slot()
}

// same reports two definition types naming one type.
func (t defType) same(o defType) bool { return t.sp == o.sp }

// defTypeOf binds a stored spelling (ok=false when it no longer resolves, or names a pseudo-type).
func (s *snapshot) defTypeOf(text string) (defType, bool) {
	b, err := s.funcType(text)
	if err != nil || b.pseudo {
		return defType{}, false
	}
	return defType{sp: text, b: b}, true
}

// aggTypeOf binds a stored aggregate type spelling: a definition type, or a polymorphic pseudo-type
// (anyelement, anyarray, anycompatible, …; not "any"), which an aggregate's arguments, state and
// result may be (builtin-registration.md §3.4 item 3). ok=false when it does not resolve.
func (s *snapshot) aggTypeOf(text string) (defType, bool) {
	b, err := s.funcType(text)
	if err != nil || (b.pseudo && b.poly == slotAny) {
		return defType{}, false
	}
	return defType{sp: text, b: b}, true
}

// kernelAggTypeOf binds a stored type spelling of a kernel aggregate's argument: a definition type or
// any pseudo-type, "any" included (an aggregate kernel's slot may name it: any_count). ok=false when
// it does not resolve.
func (s *snapshot) kernelAggTypeOf(text string) (defType, bool) {
	b, err := s.funcType(text)
	if err != nil {
		return defType{}, false
	}
	return defType{sp: text, b: b}, true
}

// aggTypesOf is aggTypeOf over a list (ok=false when one does not resolve).
func (s *snapshot) aggTypesOf(texts []string) ([]defType, bool) {
	out := make([]defType, len(texts))
	for i, t := range texts {
		d, ok := s.aggTypeOf(t)
		if !ok {
			return nil, false
		}
		out[i] = d
	}
	return out, true
}

// poly reports a polymorphic pseudo-type.
func (t defType) poly() bool { return t.b.pseudo }

// sameDefType reports two definition types the same type: a pseudo-type by its spelling, a
// concrete type by its value type.
func sameDefType(a, b defType) bool {
	if a.poly() || b.poly() {
		return a.sp == b.sp
	}
	return resolvedTypeEqual(a.rt(), b.rt())
}

// anyPoly reports a polymorphic type among ts.
func anyPoly(ts []defType) bool {
	for _, t := range ts {
		if t.poly() {
			return true
		}
	}
	return false
}

// defSlots is ts as signature slots (a pseudo-type's polymorphic slot, a concrete type's exact one).
func defSlots(ts []defType) []hostSlot {
	out := make([]hostSlot, len(ts))
	for i, t := range ts {
		out[i] = t.b.slot()
	}
	return out
}

// defTypesOf binds stored spellings (ok=false when one does not resolve).
func (s *snapshot) defTypesOf(texts []string) ([]defType, bool) {
	out := make([]defType, len(texts))
	for i, t := range texts {
		d, ok := s.defTypeOf(t)
		if !ok {
			return nil, false
		}
		out[i] = d
	}
	return out, true
}

// declaredDefType resolves a declared type of an operator, aggregate or cast definition to its
// stored spelling and binding: 42704 for a type that does not exist, 0A000 for a pseudo-type (a
// definition's types are concrete, as a preloaded registration's are).
func (s *snapshot) declaredDefType(what string, decl funcParamDecl) (defType, error) {
	sp, err := s.funcTypeSpelling(decl.TypeName, decl.Array)
	if err != nil {
		return defType{}, positionError(err, decl.TypePos)
	}
	t, ok := s.defTypeOf(sp)
	if !ok {
		return defType{}, positionError(newError(FeatureNotSupported, what+" over pseudo-type "+sp+" is not supported"), decl.TypePos)
	}
	return t, nil
}

// defTypesDisplay is a type list for a message.
func defTypesDisplay(ts []defType) string {
	parts := make([]string, len(ts))
	for i, t := range ts {
		parts[i] = t.sp
	}
	return strings.Join(parts, ", ")
}

// defFunction is the id of the function named name taking exactly the types ts, PostgreSQL's
// LookupFuncName with the argument types given: a preloaded function over the same built-in or host
// types first, then the database's definition whose parameters are spelled ts (a domain, a database
// type or an array matches only a definition naming it). ok=false for none.
func (s *snapshot) defFunction(r *hostRegistry, name string, ts []defType) (int, bool) {
	return s.defFunctionWhere(r, name, ts, (*hostFuncEntry).scalar)
}

// defFunctionWhere is defFunction over the functions keep admits: the scalar ones, or another kind.
func (s *snapshot) defFunctionWhere(r *hostRegistry, name string, ts []defType, keep func(*hostFuncEntry) bool) (int, bool) {
	if r == nil {
		return -1, false
	}
	sigs := make([]hostSigType, len(ts))
	plain := true
	for i, t := range ts {
		sig, ok := t.sig()
		plain = plain && ok
		sigs[i] = sig
	}
	poly := anyPoly(ts)
	for _, i := range r.functionsNamed(name) {
		f := &r.functions[i]
		if !keep(f) {
			continue
		}
		if f.def == nil {
			if plain && !f.generic() && sameSig(f.argTypes, sigs) {
				return i, true
			}
			// A polymorphic signature names a preloaded generic function by its slots' spellings.
			if poly && f.generic() && len(f.slots) == len(ts) {
				match := true
				for j, sl := range f.slots {
					match = match && sl.name() == ts[j].b.slot().name()
				}
				if match {
					return i, true
				}
			}
			continue
		}
		if len(f.def.Params) != len(ts) {
			continue
		}
		match := true
		for j, p := range f.def.Params {
			match = match && p.Type == ts[j].sp
		}
		if match {
			return i, true
		}
	}
	return -1, false
}

// functionResult is function fn's result type: a definition's declared type (bound in s), a
// preloaded function's signature type.
func (s *snapshot) functionResult(fn *hostFuncEntry) (resolvedType, string) {
	if fn.def != nil {
		if t, ok := s.defTypeOf(fn.def.Result); ok {
			return t.rt(), t.sp
		}
	}
	return fn.result.resolved(), fn.result.CanonicalName()
}

// functionResultSpelling is function fn's declared result as a type spelling: a definition's stored
// one, a preloaded generic function's rule (a pseudo-type or a type), a preloaded function's type.
func (s *snapshot) functionResultSpelling(fn *hostFuncEntry) string {
	if fn.def != nil {
		return fn.def.Result
	}
	if fn.generic() && (fn.rule.kind == resultPoly || fn.rule.kind == resultFixed) {
		return aggRuleName(fn.rule)
	}
	return fn.result.CanonicalName()
}

// functionReturns reports function fn returning type t: by spelling for a polymorphic t or result,
// else by value type.
func (s *snapshot) functionReturns(fn *hostFuncEntry, t defType) bool {
	if t.poly() {
		return s.functionResultSpelling(fn) == t.sp
	}
	rt, _ := s.functionResult(fn)
	return resolvedTypeEqual(rt, t.rt())
}

// functionArgTypes is function fn's argument types as its kernel receives them.
func (s *snapshot) functionArgTypes(fn *hostFuncEntry) []resolvedType {
	out := make([]resolvedType, len(fn.argTypes))
	for i, a := range fn.argTypes {
		out[i] = a.resolved()
		if fn.def != nil && i < len(fn.def.Params) {
			if t, ok := s.defTypeOf(fn.def.Params[i].Type); ok {
				out[i] = t.rt()
			}
		}
	}
	return out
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
// (left, right), or -1. Both tiers use canonical names including array elements.
// Compare database types by spelling so a domain remains distinct from its base.
func operatorIndex(ops []hostOperatorEntry, symbol string, left, right defType, prefix bool) int {
	for i := range ops {
		o := &ops[i]
		if o.symbol != symbol || o.prefix != prefix {
			continue
		}
		if o.def != nil {
			if (prefix || o.def.Left == left.sp) && o.def.Right == right.sp {
				return i
			}
			continue
		}
		if (prefix || o.left.name() == left.sp) && o.right.name() == right.sp {
			return i
		}
	}
	return -1
}

// sigOrNone is t's signature type, or noSig for a type that has none.
func sigOrNone(t defType) hostSigType {
	if sig, ok := t.sig(); ok {
		return sig
	}
	return noSig
}

// bindOperators appends the database's operators, then links each declared commutator and negator
// that exists, both ways (PostgreSQL's link fill-in: a preloaded partner with no link of its own
// takes the database operator as its partner in this view).
func (s *snapshot) bindOperators(r *hostRegistry) {
	ops := slices.Clone(r.operators)
	first := len(ops)
	var types [][2]defType
	for _, d := range s.operatorsSorted() {
		ts, ok := s.defTypesOf(d.argTypes())
		if !ok {
			continue
		}
		fn, ok := s.defFunction(r, d.Function, ts)
		if !ok {
			continue
		}
		var left defType
		right := ts[len(ts)-1]
		if !d.prefix() {
			left = ts[0]
		}
		if operatorIndex(ops, d.Name, left, right, d.prefix()) >= 0 {
			continue // a preloaded operator of the same symbol and types masks it (D1)
		}
		e := hostOperatorEntry{symbol: d.Name, right: right.operatorSlot(), fn: fn, selectivity: d.Restrict, prefix: d.prefix(), def: d}
		if !d.prefix() {
			e.left = left.operatorSlot()
		}
		ops = append(ops, e)
		types = append(types, [2]defType{left, right})
	}
	for i := first; i < len(ops); i++ {
		e := &ops[i]
		d := e.def
		left, right := types[i-first][0], types[i-first][1]
		if d.Commutator != "" && !e.prefix {
			if d.Commutator == d.Name && left.same(right) {
				e.commutator = d.Name
			} else if j := operatorIndex(ops, d.Commutator, right, left, false); j >= 0 {
				e.commutator = d.Commutator
				if ops[j].commutator == "" {
					ops[j].commutator = d.Name
				}
			}
		}
		if d.Negator != "" {
			if j := operatorIndex(ops, d.Negator, left, right, e.prefix); j >= 0 {
				e.negator = d.Negator
				if ops[j].negator == "" {
					ops[j].negator = d.Name
				}
			}
		}
	}
	r.operators = ops
}

// aggFunctionUsable is why function fn cannot be one of an aggregate's functions (transition, final,
// moving, inverse), or "": the aggregate calls it per row outside a call node, so not with a prepare
// hook. Strictness and volatility are PostgreSQL's: a non-strict function sees NULLs, and a stable or
// volatile one reads its session inputs as in a call (builtin-registration.md §3.4 item 3).
func aggFunctionUsable(fn *hostFuncEntry) string {
	if fn.prepare != nil {
		return "it has a prepare hook"
	}
	return ""
}

// aggFunctionCall calls function id of r over one row's values for an aggregate's step or final,
// under the aggregate context's meter, charged as a call of it in SQL is: a callback's declared cost
// (a final's here; a step's is the aggregate's cost, which the fold charges) and size-scaled cost, its
// kernel, and its result checked against its type (args and result: the types a definition over a
// database type binds); an engine kernel's built-in node over the values as columns, charging what
// the node charges. env is the environment whose casing table a casing kernel reads.
func aggFunctionCall(env *Environment, r *hostRegistry, id int, final bool, args []resolvedType, result resolvedType) func(ctx *HostContext, vals []Value) (Value, error) {
	fn := r.function(id)
	if fn.ekernel != nil {
		cols := make([]*rExpr, len(fn.argTypes))
		for i, t := range fn.argTypes {
			cols[i] = &rExpr{kind: reColumn, index: i, result: t.scalar}
		}
		node, _ := engineKernelCallNode(r, id, fn.name, cols, false)
		ev := &evalEnv{exec: &engine{session: sessionState{env: env}}}
		return func(ctx *HostContext, vals []Value) (Value, error) {
			if ctx.db != nil {
				// The statement's session: a stable kernel reads its time zone and clock.
				return node.eval(storedRow(vals), &evalEnv{exec: ctx.db, rng: ctx.rng}, ctx.meter)
			}
			return node.eval(storedRow(vals), ev, ctx.meter)
		}
	}
	info := fn.static
	if fn.generic() {
		info = callInfoOf(args, result)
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
		sc.ctx.bindFunc(fn, ctx.db, ctx.rng, m, ctx.coll, info, false)
		out, err := fn.callOneIn(&sc.ctx, &sc, vals, fn.argTypes)
		if err != nil {
			return Value{}, err
		}
		if out.IsNull() {
			return out, nil
		}
		if fn.generic() {
			return checkGenericResult(fn, out, result)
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
	if d.Kernel != "" {
		return s.bindKernelAggregate(r, d)
	}
	args, ok := s.aggTypesOf(d.Args)
	if !ok {
		return hostAggEntry{}, false
	}
	if st, ok := s.aggTypeOf(d.SType); !ok {
		return hostAggEntry{}, false
	} else if anyPoly(args) || st.poly() {
		return s.bindGenericAggregate(r, d, args, st)
	}
	e, ok := s.bindAggImpl(r, d, args, d.SFunc, "", d.SType, d.FinalFunc, d.InitCond)
	if !ok {
		return hostAggEntry{}, false
	}
	if d.MSFunc != "" {
		m, ok := s.bindAggImpl(r, d, args, d.MSFunc, d.MInvFunc, d.MSType, d.MFinalFunc, d.MInitCond)
		if !ok || !resolvedTypeEqual(*m.resultRT, *e.resultRT) {
			return hostAggEntry{}, false
		}
		e.moving = &m
		if m.volatility > e.volatility {
			e.volatility = m.volatility
		}
	}
	e.combine = d.CombineFunc
	return e, true
}

// bindKernelAggregate binds aggregate d, which names an engine aggregate kernel, as the
// registration NewEngineKernelAggregate(d.Name, d.Args, the kernel's result, d.Kernel) binds: the
// kernel's accumulator and facts. ok=false when an argument type no longer resolves to one the
// kernel's contract admits (a host type the environment lacks), or the kernel is gone.
func (s *snapshot) bindKernelAggregate(r *hostRegistry, d *aggDef) (hostAggEntry, bool) {
	for _, a := range d.Args {
		if _, ok := s.kernelAggTypeOf(a); !ok {
			return hostAggEntry{}, false
		}
	}
	k, err := engineAggregateKernel("aggregate "+d.Name, d.Kernel)
	if err != nil {
		return hostAggEntry{}, false
	}
	b := &EnvironmentBuilder{types: r.types}
	e, err := b.resolveEngineAggregate(NewEngineKernelAggregate(d.Name, d.Args, engineAggregateResultName(k), d.Kernel))
	if err != nil {
		return hostAggEntry{}, false
	}
	e.def = d
	return e, true
}

// bindAggImpl binds one implementation of aggregate d: the plain one (sfunc, stype, final, init) or,
// with an inverse transition inv, the moving one. Its strictness is its functions' own, its
// volatility the most volatile of theirs.
func (s *snapshot) bindAggImpl(r *hostRegistry, d *aggDef, args []defType, sfunc, inv, stype, final string, init *string) (hostAggEntry, bool) {
	state, ok := s.defTypeOf(stype)
	if !ok {
		return hostAggEntry{}, false
	}
	step := func(name string) (*hostFuncEntry, func(*HostContext, []Value) (Value, error), bool) {
		f, ok := s.defFunction(r, name, append([]defType{state}, args[d.NumDirect:]...))
		if !ok {
			return nil, nil, false
		}
		fn := r.function(f)
		if rt, _ := s.functionResult(fn); !resolvedTypeEqual(rt, state.rt()) || aggFunctionUsable(fn) != "" {
			return nil, nil, false
		}
		return fn, aggFunctionCall(s.env, r, f, false, s.functionArgTypes(fn), state.rt()), true
	}
	sfn, call, ok := step(sfunc)
	if !ok {
		return hostAggEntry{}, false
	}
	wrap := func(call func(*HostContext, []Value) (Value, error)) HostAggregateStep {
		return func(ctx *HostContext, st Value, a []Value) (Value, error) {
			vals := make([]Value, 0, 1+len(a))
			vals = append(vals, st)
			return call(ctx, append(vals, a...))
		}
	}
	e := hostAggEntry{
		name: d.Name, state: sigOrNone(state), result: sigOrNone(state), cost: aggFunctionCost(sfn), def: d,
		step: wrap(call), stepStrict: sfn.strict, finalStrict: true, volatility: sfn.volatility,
		keepsInputs: sfn.keepsInputs, orderedSet: d.OrderedSet, numDirect: d.NumDirect, hypothetical: d.Hypothetical,
	}
	if inv != "" {
		ifn, icall, ok := step(inv)
		if !ok || ifn.strict != sfn.strict {
			return hostAggEntry{}, false
		}
		e.inverse, e.invStrict, e.isMoving = wrap(icall), ifn.strict, true
		e.volatility = max(e.volatility, ifn.volatility)
	}
	stateRT := state.rt()
	e.stateRT = &stateRT
	e.argTypes = make([]hostSigType, len(args))
	e.argRTs = make([]resolvedType, len(args))
	for i, a := range args {
		e.argTypes[i], e.argRTs[i] = sigOrNone(a), a.rt()
	}
	resultRT := state.rt()
	if final != "" {
		finalArgs := []defType{state}
		if inv == "" {
			finalArgs = d.finalArgs(state, args) // a moving final takes the state only
		}
		ff, ok := s.defFunction(r, final, finalArgs)
		if !ok {
			return hostAggEntry{}, false
		}
		ffn := r.function(ff)
		if aggFunctionUsable(ffn) != "" {
			return hostAggEntry{}, false
		}
		rt, _ := s.functionResult(ffn)
		fcall := aggFunctionCall(s.env, r, ff, true, s.functionArgTypes(ffn), rt)
		e.result = noSig
		if sig, ok := sigOfResolved(rt); ok && !ffn.generic() {
			e.result = sig
		}
		resultRT = rt
		extras := 0
		if inv == "" {
			extras = d.finalExtras()
		}
		e.final, e.osFinal = sqlFinal(d.OrderedSet, extras, fcall)
		e.finalStrict = ffn.strict
		e.volatility = max(e.volatility, ffn.volatility)
	}
	e.resultRT = &resultRT
	if init != nil {
		v, err := s.parseDefText(state, *init)
		if err != nil {
			return hostAggEntry{}, false
		}
		e.initial, e.hasInitial = v, true
	}
	return e, true
}

// bindGenericAggregate binds a polymorphic aggregate d (builtin-registration.md §3.4 item 3): its
// argument slots and its state and result rules make the synthetic entries a call binds through, as a
// polymorphic host aggregate's do (bindCall), and sqlBind builds the call's step, final and initial
// state over the bound types. A polymorphic aggregate has no moving implementation.
func (s *snapshot) bindGenericAggregate(r *hostRegistry, d *aggDef, args []defType, state defType) (hostAggEntry, bool) {
	if d.MSFunc != "" {
		return hostAggEntry{}, false
	}
	slots := defSlots(args)
	b := &EnvironmentBuilder{types: r.types}
	rule := func(t defType) (hostResultRule, bool) {
		if !t.poly() {
			return hostResultRule{kind: resultFixed, fixed: t.b.slot()}, true
		}
		rr, err := b.parseHostResult(d.Name, t.sp, slots)
		return rr, err == nil
	}
	stRule, ok := rule(state)
	if !ok {
		return hostAggEntry{}, false
	}
	sf, ok := s.defFunction(r, d.SFunc, append([]defType{state}, args[d.NumDirect:]...))
	if !ok {
		return hostAggEntry{}, false
	}
	sfn := r.function(sf)
	if !s.functionReturns(sfn, state) || aggFunctionUsable(sfn) != "" {
		return hostAggEntry{}, false
	}
	resRule, ff, finalStrict, vol := stRule, -1, true, sfn.volatility
	if d.FinalFunc != "" {
		if ff, ok = s.defFunction(r, d.FinalFunc, d.finalArgs(state, args)); !ok {
			return hostAggEntry{}, false
		}
		ffn := r.function(ff)
		if aggFunctionUsable(ffn) != "" {
			return hostAggEntry{}, false
		}
		res, ok := s.aggTypeOf(s.functionResultSpelling(ffn))
		if !ok {
			return hostAggEntry{}, false
		}
		if resRule, ok = rule(res); !ok {
			return hostAggEntry{}, false
		}
		finalStrict, vol = ffn.strict, max(vol, ffn.volatility)
	}
	argTypes := make([]hostSigType, len(slots))
	for i, sl := range slots {
		argTypes[i] = noSig
		if sl.concreteScalar() {
			argTypes[i] = sl.sig
		}
	}
	e := hostAggEntry{
		name: d.Name, argTypes: argTypes, state: noSig, result: noSig, cost: aggFunctionCost(sfn), def: d,
		stepStrict: sfn.strict, finalStrict: finalStrict, volatility: vol, keepsInputs: sfn.keepsInputs,
		hasInitial: d.InitCond != nil, combine: d.CombineFunc,
		orderedSet: d.OrderedSet, numDirect: d.NumDirect, hypothetical: d.Hypothetical,
		gen:      &hostFuncEntry{name: d.Name, argTypes: argTypes, result: noSig, slots: slots, rule: resRule},
		genState: &hostFuncEntry{name: d.Name, argTypes: argTypes, result: noSig, slots: slots, rule: stRule},
	}
	env := s.env
	e.sqlBind = func(c *hostAggEntry, ctys []resolvedType, st, result resolvedType) error {
		call := aggFunctionCall(env, r, sf, false, append([]resolvedType{st}, ctys[d.NumDirect:]...), st)
		c.step = func(ctx *HostContext, state Value, a []Value) (Value, error) {
			vals := make([]Value, 0, 1+len(a))
			vals = append(vals, state)
			return call(ctx, append(vals, a...))
		}
		if ff >= 0 {
			fargs := []resolvedType{st}
			switch {
			case d.FinalExtra:
				fargs = append(fargs, ctys...)
			case d.OrderedSet:
				fargs = append(fargs, ctys[:d.NumDirect]...)
			}
			fcall := aggFunctionCall(env, r, ff, true, fargs, result)
			c.final, c.osFinal = sqlFinal(d.OrderedSet, d.finalExtras(), fcall)
		}
		if d.InitCond != nil {
			// PostgreSQL reads a polymorphic state's initial condition at run time, as the bound type.
			v, err := parseResolvedText(st, *d.InitCond)
			if err != nil {
				return err
			}
			c.initial = v
		}
		return nil
	}
	return e, true
}

// sqlFinal adapts a definition's final function call to an aggregate entry's final: final(state) for a
// plain aggregate, or an ordered-set one's final(state, direct…); extras NULLs follow
// (FINALFUNC_EXTRA's aggregated arguments, PostgreSQL passes them as NULLs).
func sqlFinal(orderedSet bool, extras int, fcall func(*HostContext, []Value) (Value, error)) (func(*HostContext, Value) (Value, error), HostOrderedSetFinal) {
	vals := func(st Value, direct []Value) []Value {
		out := make([]Value, 0, 1+len(direct)+extras)
		out = append(append(out, st), direct...)
		for range extras {
			out = append(out, NullValue())
		}
		return out
	}
	if orderedSet {
		return nil, func(ctx *HostContext, st Value, direct []Value) (Value, error) { return fcall(ctx, vals(st, direct)) }
	}
	return func(ctx *HostContext, st Value) (Value, error) { return fcall(ctx, vals(st, nil)) }, nil
}

// parseResolvedText reads text as a value of type t (an initial condition read at a call): a scalar,
// host or enum type, or an array of one; 0A000 for another type.
func parseResolvedText(t resolvedType, text string) (Value, error) {
	if sig, ok := sigOfResolved(t); ok {
		return parseSigText(sig, text)
	}
	if ct, ok := plainColType(t); ok {
		return coerceArrayElementText(text, ct, &inputZone{zone: zoneRef{Fixed: true}})
	}
	return Value{}, newError(FeatureNotSupported, "an initial condition of type "+rtName(t)+" is not supported")
}

// plainColType is t as a column type when t is a scalar, host or enum type, or an array of one.
func plainColType(t resolvedType) (colType, bool) {
	switch {
	case t.kind == rtArray && t.elem != nil:
		e, ok := plainColType(*t.elem)
		if !ok || e.Elem != nil {
			return colType{}, false
		}
		return colType{Elem: &e}, true
	case t.kind == rtHost:
		return colType{Host: t.host}, true
	case t.kind == rtEnum:
		return colType{Enum: t.enum}, true
	}
	if st, ok := resolvedToScalar(t); ok {
		return colType{Scalar: st}, true
	}
	return colType{}, false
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
			if aggs[i].def == nil && aggs[i].gen == nil && aggs[i].name == e.name && sameSig(aggs[i].argTypes, e.argTypes) {
				masked = true
			}
		}
		if !masked {
			aggs = append(aggs, e)
		}
	}
	r.aggregates = aggs
}

// castFunctionUsable is why function fn cannot back a cast, or "" (RegisterCast's rules): a cast is
// applied where no call is resolved, so no prepare hook. A function naming an engine kernel backs
// one (builtin-registration.md §3.5 item 3): its per-value calls run the kernel's node.
func castFunctionUsable(fn *hostFuncEntry) string {
	if fn.prepare != nil {
		return "it has a prepare hook, which cannot back a cast"
	}
	return ""
}

// bindCasts appends the database's casts and rebuilds the view's cast index: a cast between two
// signature types to the registered casts (a pair the preloaded registry already has is left out, D1:
// the preloaded tier first), one over a catalog type to the catalog casts. A cast to or from a domain
// is kept but never applied, as PostgreSQL ignores one ("cast will be ignored because the source data
// type is a domain").
func (s *snapshot) bindCasts(r *hostRegistry) {
	casts := slices.Clone(r.casts)
	var catalog []hostCastEntry
	for _, d := range s.castsSorted() {
		src, ok1 := s.defTypeOf(d.Source)
		dst, ok2 := s.defTypeOf(d.Target)
		if !ok1 || !ok2 || src.b.domain != "" || dst.b.domain != "" {
			continue
		}
		if builtinCastType(src) && builtinCastType(dst) {
			// A cast between two of jed's types, which CREATE CAST refuses (cast ownership, D1, 42501),
			// in a file written before the rule: kept and never applied.
			continue
		}
		fn, ok := s.defFunction(r, d.Function, []defType{src})
		if !ok || castFunctionUsable(r.function(fn)) != "" {
			continue
		}
		if rt, _ := s.functionResult(r.function(fn)); !resolvedTypeEqual(rt, dst.rt()) {
			continue
		}
		ssig, sok := src.sig()
		dsig, dok := dst.sig()
		if !sok || !dok {
			srt, drt := src.rt(), dst.rt()
			catalog = append(catalog, hostCastEntry{source: noSig, target: noSig, fn: fn, context: d.Context, cost: DefaultCoercionCost, srcRT: &srt, dstRT: &drt})
			continue
		}
		if _, ok := r.lookupCast(ssig, dsig); ok {
			continue
		}
		casts = append(casts, hostCastEntry{source: ssig, target: dsig, fn: fn, context: d.Context, cost: DefaultCoercionCost})
	}
	r.casts = casts
	r.catalogCasts = catalog
	r.castIndex = nil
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

// parseDefText reads text as a value of definition type t (an aggregate's INITCOND): a signature
// type as parseSigText does, else by the type's input (enum_in, record_in, array_in, range_in), a
// domain by its base's, in UTC as parseSigText.
func (s *snapshot) parseDefText(t defType, text string) (Value, error) {
	if sig, ok := t.sig(); ok {
		return parseSigText(sig, text)
	}
	if t.b.domain != "" && !t.b.domainArray {
		if sig, ok := sigOfResolved(t.rt()); ok {
			return parseSigText(sig, text)
		}
	}
	iz := &inputZone{zone: zoneRef{Fixed: true}}
	if t.b.dt.IsRange() {
		et, _ := t.b.dt.RangeElement()
		elem, ok := rangeElemOfType(et)
		if !ok {
			return Value{}, newError(FeatureNotSupported, "an initial condition of type "+t.sp+" is not supported")
		}
		desc := elem.desc()
		node, _, err := coerceStringToRangeExpr(text, desc, iz)
		if err != nil {
			return Value{}, err
		}
		return node.eval(nil, &evalEnv{}, newMeter())
	}
	return coerceArrayElementText(text, resolveColType(t.b.dt, s.types, s.enums), iz)
}

// resolvedTypesEqual reports two type lists equal position by position.
func resolvedTypesEqual(a, b []resolvedType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !resolvedTypeEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}
