package jed

import (
	"fmt"
	"slices"
	"strings"
)

// CREATE / DROP OPERATOR, AGGREGATE and CAST (builtin-registration.md D12 item 7, step D12b). The
// checks follow PostgreSQL's DefineOperator, DefineAggregate and CreateCast where they have them,
// and RegisterOperator, RegisterAggregate and RegisterCast (the preloaded tier's) where jed is
// stricter. A definition needs allow_ddl only: the functions it names already passed the kernel gate
// at CREATE FUNCTION, or are the environment's own preloaded functions.

// executeDefinitionStmt runs an operator, aggregate or cast definition statement.
func (db *engine) executeDefinitionStmt(stmt statement) (outcome, error) {
	var err error
	switch {
	case stmt.CreateOperator != nil:
		err = db.executeCreateOperator(stmt.CreateOperator)
	case stmt.DropOperator != nil:
		err = db.executeDropOperator(stmt.DropOperator)
	case stmt.CreateAggregate != nil:
		err = db.executeCreateAggregate(stmt.CreateAggregate)
	case stmt.DropAggregate != nil:
		err = db.executeDropAggregate(stmt.DropAggregate)
	case stmt.CreateCast != nil:
		err = db.executeCreateCast(stmt.CreateCast)
	case stmt.DropCast != nil:
		err = db.executeDropCast(stmt.DropCast)
	}
	if err != nil {
		return outcome{}, err
	}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// sigDisplay renders signature types for a message: (a, b).
func sigDisplay(sigs []hostSigType) string {
	parts := make([]string, len(sigs))
	for i, t := range sigs {
		parts[i] = t.CanonicalName()
	}
	return strings.Join(parts, ", ")
}

// isBoolSig reports the boolean signature type.
func isBoolSig(t hostSigType) bool { return t.host == nil && t.scalar == scalarBool }

// selectivityNamed is the selectivity class RESTRICT names.
func selectivityNamed(name string) (Selectivity, bool) {
	switch toLowerASCII(name) {
	case "opaque":
		return SelectivityOpaque, true
	case "match":
		return SelectivityMatch, true
	case "matching":
		return SelectivityMatching, true
	}
	return 0, false
}

// ---- CREATE OPERATOR --------------------------------------------------------------------------------

// effectiveCommutator is operator entry o's commutator in a view, or the one its definition declares
// when that names an operator not created yet (PostgreSQL's shell).
func effectiveLink(linked string, d *operDef, commutator bool) string {
	if linked != "" || d == nil {
		return linked
	}
	if commutator {
		return d.Commutator
	}
	return d.Negator
}

func (db *engine) executeCreateOperator(co *createOperator) error {
	sym := co.Name
	if !isOperatorSymbol(sym) {
		return newError(SyntaxError, "\""+sym+"\" is not an operator")
	}
	if co.Left != nil && !overloadableSymbol(sym) {
		// Binary comparison and pattern operators are closed (D8); their prefix forms are not
		// those operators (builtin-registration.md §3.4 item 2).
		return newError(FeatureNotSupported, fmt.Sprintf("operator %s cannot be overloaded", sym))
	}
	if !co.HasFunction {
		return newError(InvalidFunctionDefinition, "operator function must be specified")
	}
	if co.Right == nil {
		if co.Left != nil {
			return newError(InvalidFunctionDefinition, "operator right argument type must be specified").
				withDetail("Postfix operators are not supported.")
		}
		return newError(InvalidFunctionDefinition, "operator argument types must be specified")
	}
	prefix := co.Left == nil
	if prefix && !prefixSymbol(sym) {
		return newError(FeatureNotSupported, fmt.Sprintf("a prefix operator %s is not supported: the grammar parses no prefix form of %s", sym, sym))
	}
	snap := db.readSnap()
	d := &operDef{Name: sym, Function: co.Function, Commutator: co.Commutator, Negator: co.Negator}
	var lt, rt defType
	var err error
	if !prefix {
		if lt, err = snap.declaredDefType("an operator", *co.Left); err != nil {
			return err
		}
		d.Left = lt.sp
	}
	if rt, err = snap.declaredDefType("an operator", *co.Right); err != nil {
		return err
	}
	d.Right = rt.sp
	args := []defType{rt}
	if !prefix {
		args = []defType{lt, rt}
	}
	reg := db.hostRegistry()
	fn, ok := snap.defFunction(reg, co.Function, args)
	if !ok {
		return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) does not exist", co.Function, defTypesDisplay(args)))
	}
	if snap.operators[d.key()] != nil || operatorIndex(reg.operators, sym, lt, rt, prefix) >= 0 ||
		(!prefix && builtinOperatorAcceptsDef(sym, lt, rt)) || (prefix && builtinPrefixAccepts(sym, rt.rt())) {
		return newError(DuplicateFunction, fmt.Sprintf("operator %s already exists", sym))
	}
	res, _ := snap.functionResult(reg.function(fn))
	boolean := res.kind == rtBool
	if co.HasRestrict {
		sel, ok := selectivityNamed(co.Restrict)
		if !ok {
			return newError(InvalidParameterValue, fmt.Sprintf("operator %s: unknown selectivity class \"%s\" (RESTRICT takes match, matching or opaque)", sym, co.Restrict))
		}
		if !boolean {
			return newError(InvalidFunctionDefinition, "only boolean operators can have restriction selectivity")
		}
		d.Restrict = sel
	}
	if d.Negator != "" && !boolean {
		return newError(InvalidFunctionDefinition, "only boolean operators can have negators")
	}
	if d.Commutator != "" && prefix {
		return newError(InvalidFunctionDefinition, "only binary operators can have commutators")
	}
	if d.Negator == sym {
		return newError(InvalidFunctionDefinition, "operator cannot be its own negator")
	}
	// The partners: one that exists must not be linked to another operator (PostgreSQL's
	// OperatorUpd), and a negator must return boolean.
	ops := reg.operators
	if d.Commutator != "" && !(d.Commutator == sym && lt.same(rt)) {
		if j := operatorIndex(ops, d.Commutator, rt, lt, false); j >= 0 {
			if c := effectiveLink(ops[j].commutator, ops[j].def, true); c != "" && c != sym {
				return newError(InvalidFunctionDefinition, fmt.Sprintf("commutator operator %s is already the commutator of operator %s", d.Commutator, c))
			}
		}
	}
	if d.Negator != "" {
		if j := operatorIndex(ops, d.Negator, lt, rt, prefix); j >= 0 {
			if pr, _ := snap.functionResult(reg.function(ops[j].fn)); pr.kind != rtBool {
				return newError(InvalidFunctionDefinition, "only boolean operators can have negators")
			}
			if n := effectiveLink(ops[j].negator, ops[j].def, false); n != "" && n != sym {
				return newError(InvalidFunctionDefinition, fmt.Sprintf("negator operator %s is already the negator of operator %s", d.Negator, n))
			}
		}
	}
	// A database operator that declared this one as its partner before it existed (PostgreSQL's
	// shell): the link fills in.
	for _, o := range snap.operatorsSorted() {
		if !prefix && !o.prefix() && o.Commutator == sym && o.Left == d.Right && o.Right == d.Left && o.key() != d.key() {
			if d.Commutator == "" {
				d.Commutator = o.Name
			} else if d.Commutator != o.Name {
				return newError(InvalidFunctionDefinition, fmt.Sprintf("operator %s is already the commutator of operator %s", sym, o.Name))
			}
		}
		if o.Negator == sym && o.Left == d.Left && o.Right == d.Right {
			if d.Negator == "" {
				d.Negator = o.Name
			} else if d.Negator != o.Name {
				return newError(InvalidFunctionDefinition, fmt.Sprintf("operator %s is already the negator of operator %s", sym, o.Name))
			}
		}
	}
	w := db.working()
	w.putOperator(d)
	// The later of a pair links both: a database partner records this operator as its own.
	if d.Commutator != "" {
		if p := w.operators[operDefKey(d.Commutator, d.Right, d.Left)]; p != nil && p != d && p.Commutator == "" {
			np := *p
			np.Commutator = sym
			w.putOperator(&np)
		}
	}
	if d.Negator != "" {
		if p := w.operators[operDefKey(d.Negator, d.Left, d.Right)]; p != nil && p.Negator == "" {
			np := *p
			np.Negator = sym
			w.putOperator(&np)
		}
	}
	return nil
}

// ---- DROP OPERATOR ----------------------------------------------------------------------------------

// isMissingType reports the 42704 of a type that does not exist.
func isMissingType(err error) bool { return errState(err) == UndefinedObject }

func (db *engine) executeDropOperator(do *dropOperator) error {
	snap := db.readSnap()
	base := db.session.env.hosts
	var set defSet
	for _, r := range do.Ops {
		left, right := "", ""
		var lt, rt defType
		var err error
		if r.Left != nil {
			if left, err = snap.funcTypeSpelling(r.Left.TypeName, r.Left.Array); err != nil {
				if do.IfExists && isMissingType(err) {
					continue
				}
				return err
			}
			lt, _ = snap.defTypeOf(left)
		}
		if right, err = snap.funcTypeSpelling(r.Right.TypeName, r.Right.Array); err != nil {
			if do.IfExists && isMissingType(err) {
				continue
			}
			return err
		}
		rt, _ = snap.defTypeOf(right)
		d := snap.operators[operDefKey(r.Name, left, right)]
		if d == nil {
			prefix := r.Left == nil
			if operatorIndex(base.operators, r.Name, lt, rt, prefix) >= 0 ||
				(!prefix && overloadableSymbol(r.Name) && builtinOperatorAcceptsDef(r.Name, lt, rt)) {
				return newError(DependentObjectsStillExist, fmt.Sprintf("cannot drop operator %s because it is required by the database system", r.Name))
			}
			if do.IfExists {
				continue
			}
			if prefix {
				return newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s", r.Name, right))
			}
			return newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s %s", left, r.Name, right))
		}
		if !slices.Contains(set.ops, d) {
			set.ops = append(set.ops, d)
		}
	}
	return db.dropDefinitions(set, do.Cascade)
}

// ---- CREATE AGGREGATE -------------------------------------------------------------------------------

func (db *engine) executeCreateAggregate(ca *createAggregate) error {
	if err := checkReservedName("function", ca.Name); err != nil {
		return err
	}
	// One kind per name (D10): a built-in or preloaded name of another kind, a function, or an
	// aggregate of the other kind (an ordered-set one beside a plain one, or the reverse — PostgreSQL
	// lets both overload a name).
	kind := funcKindAggregate
	if ca.OrderedSet {
		kind = funcKindOrderedSet
	}
	if k := db.hostRegistry().reservedTier().kind(ca.Name); k != funcKindNone && k != kind {
		return newError(DuplicateFunction, "aggregate "+ca.Name+": a built-in "+k.describe()+" has this name")
	}
	reg := db.hostRegistry()
	if len(reg.functionsNamed(ca.Name)) > 0 {
		return newError(DuplicateFunction, "aggregate "+ca.Name+": a function has this name")
	}
	for _, i := range reg.aggregatesNamed(ca.Name) {
		if a := &reg.aggregates[i]; a.kind() != kind {
			return newError(DuplicateFunction, "aggregate "+ca.Name+": an "+a.kind().describe()+" has this name")
		}
	}
	for _, a := range db.readSnap().aggregates {
		if a.Name == ca.Name && a.OrderedSet != ca.OrderedSet {
			return newError(DuplicateFunction, "aggregate "+ca.Name+": an "+a.kind().describe()+" has this name")
		}
	}
	if ca.Kernel != nil {
		return db.executeCreateKernelAggregate(ca)
	}
	if ca.Hypothetical && !ca.OrderedSet {
		return newError(InvalidFunctionDefinition, "only ordered-set aggregates can be hypothetical")
	}
	if ca.OrderedSet && (ca.MSType != nil || ca.MSFunc != "" || ca.MInvFunc != "" || ca.MFinalFunc != "" || ca.MInitCond != nil) {
		// PostgreSQL records and never uses one (an ordered-set aggregate is never a window function).
		return newError(FeatureNotSupported, "an ordered-set aggregate's moving-aggregate implementation is not supported")
	}
	if ca.SType == nil {
		return newError(InvalidFunctionDefinition, "aggregate stype must be specified")
	}
	if ca.SFunc == "" {
		return newError(InvalidFunctionDefinition, "aggregate sfunc must be specified")
	}
	// The moving-aggregate attributes come together, by PostgreSQL's DefineAggregate checks.
	if ca.MSType != nil {
		if ca.MSFunc == "" {
			return newError(InvalidFunctionDefinition, "aggregate msfunc must be specified when mstype is specified")
		}
		if ca.MInvFunc == "" {
			return newError(InvalidFunctionDefinition, "aggregate minvfunc must be specified when mstype is specified")
		}
	} else {
		for _, a := range []struct {
			attr string
			set  bool
		}{{"msfunc", ca.MSFunc != ""}, {"minvfunc", ca.MInvFunc != ""}, {"mfinalfunc", ca.MFinalFunc != ""}, {"minitcond", ca.MInitCond != nil}} {
			if a.set {
				return newError(InvalidFunctionDefinition, "aggregate "+a.attr+" must not be specified without mstype")
			}
		}
	}
	if len(ca.Args) == 0 && !ca.Star {
		// PostgreSQL's grammar takes name() only as DROP's spelling; CREATE writes name(*).
		return newError(SyntaxError, "syntax error at or near \")\"")
	}
	snap := db.readSnap()
	d := &aggDef{
		Name: ca.Name, SFunc: ca.SFunc, FinalFunc: ca.FinalFunc, InitCond: ca.InitCond,
		MSFunc: ca.MSFunc, MInvFunc: ca.MInvFunc, MFinalFunc: ca.MFinalFunc, MInitCond: ca.MInitCond, CombineFunc: ca.CombineFunc,
		OrderedSet: ca.OrderedSet, NumDirect: ca.NumDirect, Hypothetical: ca.Hypothetical, FinalExtra: ca.FinalExtra,
	}
	args := make([]defType, len(ca.Args))
	for i, a := range ca.Args {
		t, err := snap.declaredAggType(a)
		if err != nil {
			return err
		}
		d.Args = append(d.Args, t.sp)
		args[i] = t
	}
	if ca.Hypothetical {
		// The hypothetical row: the last direct arguments, one per aggregated argument, of its types
		// (PostgreSQL's AggregateCreate).
		nagg := len(args) - d.NumDirect
		match := d.NumDirect >= nagg
		for i := 0; match && i < nagg; i++ {
			match = sameDefType(args[d.NumDirect-nagg+i], args[d.NumDirect+i])
		}
		if !match {
			return newError(InvalidFunctionDefinition, "a hypothetical-set aggregate must have direct arguments matching its aggregated arguments")
		}
	}
	state, err := snap.declaredAggType(*ca.SType)
	if err != nil {
		return err
	}
	d.SType = state.sp
	// A polymorphic state or result needs an argument that determines it (PostgreSQL's
	// check_valid_polymorphic_signature, 42P13).
	poly := anyPoly(args)
	polyRule := func(t defType, what string) error {
		if !t.poly() {
			return nil
		}
		b := &EnvironmentBuilder{types: reg.types}
		if _, err := b.parseHostResult(ca.Name, t.sp, defSlots(args)); err != nil {
			if errState(err) == InvalidFunctionDefinition {
				return newError(InvalidFunctionDefinition, "cannot determine "+what+" data type")
			}
			return err
		}
		return nil
	}
	if err := polyRule(state, "transition"); err != nil {
		return err
	}
	if poly && ca.MSType != nil {
		return newError(FeatureNotSupported, "a polymorphic aggregate has no moving-aggregate implementation")
	}
	// transition looks a transition function up over (st, args…) — an ordered-set aggregate's
	// aggregated arguments only: it must return st and be usable.
	transition := func(name string, st defType, what string) (*hostFuncEntry, error) {
		stepArgs := append([]defType{st}, args[d.NumDirect:]...)
		f, ok := snap.defFunction(reg, name, stepArgs)
		if !ok {
			return nil, newError(UndefinedFunction, fmt.Sprintf("function %s(%s) does not exist", name, defTypesDisplay(stepArgs)))
		}
		fn := reg.function(f)
		if !snap.functionReturns(fn, st) {
			return nil, newError(DatatypeMismatch, fmt.Sprintf("return type of %s function %s is not %s", what, name, st.sp))
		}
		if why := aggFunctionUsable(fn); why != "" {
			return nil, newError(FeatureNotSupported, fmt.Sprintf("function %s cannot be an aggregate's %s function: %s", name, what, why))
		}
		return fn, nil
	}
	// A strict transition without an initial state adopts the first (aggregated) argument as the
	// state, so the state must be of its type (PostgreSQL's 42P13). PostgreSQL checks the first
	// argument of all, a direct one for an ordered-set aggregate; jed checks that one and the first
	// aggregated one, which is the value adopted.
	omitted := func(fn *hostFuncEntry, st defType, init *string) error {
		if fn.strict && init == nil && (len(args) == d.NumDirect || !sameDefType(args[0], st) || !sameDefType(args[d.NumDirect], st)) {
			return newError(InvalidFunctionDefinition, "must not omit initial value when transition function is strict and transition type is not compatible with input type")
		}
		return nil
	}
	sfn, err := transition(ca.SFunc, state, "transition")
	if err != nil {
		return err
	}
	if err := omitted(sfn, state, ca.InitCond); err != nil {
		return err
	}
	// The plain implementation's result: the final function's, or the state.
	result, resultSp := state.rt(), state.sp
	if ca.FinalFunc != "" {
		finalArgs := d.finalArgs(state, args)
		ff, ok := snap.defFunction(reg, ca.FinalFunc, finalArgs)
		if !ok {
			return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) does not exist", ca.FinalFunc, defTypesDisplay(finalArgs)))
		}
		if why := aggFunctionUsable(reg.function(ff)); why != "" {
			return newError(FeatureNotSupported, fmt.Sprintf("function %s cannot be an aggregate's final function: %s", ca.FinalFunc, why))
		}
		if ca.FinalExtra && reg.function(ff).strict {
			// The extra arguments are NULLs, which a strict function would never see.
			return newError(InvalidFunctionDefinition, "final function with extra arguments must not be declared STRICT")
		}
		result, resultSp = snap.functionResult(reg.function(ff))
		if rt, ok := snap.aggTypeOf(snap.functionResultSpelling(reg.function(ff))); ok {
			if err := polyRule(rt, "result"); err != nil {
				return err
			}
		}
	}
	if ca.MSType != nil {
		mstate, err := snap.declaredDefType("an aggregate", *ca.MSType)
		if err != nil {
			return err
		}
		d.MSType = mstate.sp
		mfn, err := transition(ca.MSFunc, mstate, "transition")
		if err != nil {
			return err
		}
		if err := omitted(mfn, mstate, ca.MInitCond); err != nil {
			return err
		}
		ifn, err := transition(ca.MInvFunc, mstate, "inverse transition")
		if err != nil {
			return err
		}
		if mfn.strict != ifn.strict {
			return newError(InvalidFunctionDefinition, "strictness of aggregate's forward and inverse transition functions must match")
		}
		mresult, mresultSp := mstate.rt(), mstate.sp
		if ca.MFinalFunc != "" {
			mf, ok := snap.defFunction(reg, ca.MFinalFunc, []defType{mstate})
			if !ok {
				return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) does not exist", ca.MFinalFunc, mstate.sp))
			}
			if why := aggFunctionUsable(reg.function(mf)); why != "" {
				return newError(FeatureNotSupported, fmt.Sprintf("function %s cannot be an aggregate's moving final function: %s", ca.MFinalFunc, why))
			}
			mresult, mresultSp = snap.functionResult(reg.function(mf))
		}
		if !resolvedTypeEqual(mresult, result) {
			return newError(InvalidFunctionDefinition, fmt.Sprintf("moving-aggregate implementation returns type %s, but plain implementation returns type %s", mresultSp, resultSp))
		}
		if ca.MInitCond != nil {
			if _, err := db.readInitCond(snap, mstate, *ca.MInitCond); err != nil {
				return err
			}
		}
	}
	if ca.CombineFunc != "" {
		// Recorded, never called: jed combines no partial states (memory.md §6.6.1).
		cf, ok := snap.defFunction(reg, ca.CombineFunc, []defType{state, state})
		if !ok {
			return newError(UndefinedFunction, fmt.Sprintf("function %s(%s, %s) does not exist", ca.CombineFunc, state.sp, state.sp))
		}
		if !snap.functionReturns(reg.function(cf), state) {
			return newError(DatatypeMismatch, fmt.Sprintf("return type of combine function %s is not %s", ca.CombineFunc, state.sp))
		}
	}
	if ca.InitCond != nil && !state.poly() {
		// A polymorphic state's initial condition is read at each call, as its bound type
		// (PostgreSQL reads it at run time).
		if _, err := db.readInitCond(snap, state, *ca.InitCond); err != nil {
			return err
		}
	}
	if err := snap.checkAggregateUnique(reg, d, args); err != nil {
		return err
	}
	db.working().putAggregate(d)
	return nil
}

// checkAggregateUnique is 42723 when the database or the environment has an aggregate of d's name
// over the same argument types (args, d's bound): a polymorphic signature by its slots' spellings.
func (s *snapshot) checkAggregateUnique(reg *hostRegistry, d *aggDef, args []defType) error {
	poly := anyPoly(args)
	dup := s.aggregates[d.key()] != nil
	for _, i := range reg.aggregatesNamed(d.Name) {
		a := &reg.aggregates[i]
		if a.def != nil {
			continue
		}
		if poly {
			if a.gen != nil && len(a.gen.slots) == len(args) {
				same := true
				for j, sl := range a.gen.slots {
					same = same && sl.name() == args[j].b.slot().name()
				}
				dup = dup || same
			}
			continue
		}
		if a.gen == nil && resolvedTypesEqual(a.argResolved(), defRTs(args)) {
			dup = true
		}
	}
	if dup {
		return newError(DuplicateFunction, fmt.Sprintf("function \"%s\" already exists with same argument types", d.Name))
	}
	return nil
}

// executeCreateKernelAggregate runs CREATE AGGREGATE name(args) (KERNEL = 'k'), jed's spelling of an
// aggregate an engine aggregate kernel computes whole (builtin-registration.md §8 item 12 (a)): the
// SQL form of NewEngineKernelAggregate, checked as it is, with its codes and messages. The name's
// kind was checked (42723). KERNEL is the whole aggregate, so every other attribute is 42P13 beside
// it, as is an ordered-set argument list; name() is 42601. The argument types exist (42704); the
// kernel exists (42883), is offered to a registration (0A000) and is an aggregate kernel (22023); the
// arguments meet its contract (22023) — a type its slot admits, or exactly the pseudo-type a
// polymorphic slot names ("any" included); and the signature is new (42723). The result is the
// kernel's, a fixed type or one its polymorphic slot binds per call: no clause declares it.
func (db *engine) executeCreateKernelAggregate(ca *createAggregate) error {
	for _, a := range []struct {
		attr string
		set  bool
	}{
		{"sfunc", ca.SFunc != ""},
		{"stype", ca.SType != nil},
		{"finalfunc", ca.FinalFunc != ""},
		{"finalfunc_extra", ca.FinalExtra},
		{"initcond", ca.InitCond != nil},
		{"combinefunc", ca.CombineFunc != ""},
		{"msfunc", ca.MSFunc != ""},
		{"minvfunc", ca.MInvFunc != ""},
		{"mstype", ca.MSType != nil},
		{"mfinalfunc", ca.MFinalFunc != ""},
		{"minitcond", ca.MInitCond != nil},
		{"hypothetical", ca.Hypothetical},
	} {
		if a.set {
			return newError(InvalidFunctionDefinition, "aggregate "+a.attr+" must not be specified with kernel")
		}
	}
	if ca.OrderedSet {
		return newError(InvalidFunctionDefinition, "an ordered-set aggregate cannot be computed by a kernel")
	}
	if len(ca.Args) == 0 && !ca.Star {
		// PostgreSQL's grammar takes name() only as DROP's spelling; CREATE writes name(*).
		return newError(SyntaxError, "syntax error at or near \")\"")
	}
	snap := db.readSnap()
	d := &aggDef{Name: ca.Name, Kernel: *ca.Kernel}
	args := make([]defType, len(ca.Args))
	slots := make([]*hostSlot, len(ca.Args))
	for i, a := range ca.Args {
		sp, err := snap.funcTypeSpelling(a.TypeName, a.Array)
		if err != nil {
			return positionError(err, a.TypePos)
		}
		t, ok := snap.kernelAggTypeOf(sp)
		if !ok {
			return positionError(newError(UndefinedObject, "type "+sp+" does not exist"), a.TypePos)
		}
		d.Args = append(d.Args, sp)
		args[i] = t
		if t.poly() {
			sl := t.b.slot()
			slots[i] = &sl
		} else if sig, ok := t.sig(); ok {
			slots[i] = &hostSlot{kind: slotExact, sig: sig}
		}
	}
	subject := "aggregate " + d.Name
	k, err := engineAggregateKernel(subject, d.Kernel)
	if err != nil {
		return err
	}
	if err := checkEngineAggregateArgs(subject, k, slots, d.Args); err != nil {
		return err
	}
	reg := db.hostRegistry()
	if err := snap.checkAggregateUnique(reg, d, args); err != nil {
		return err
	}
	if _, ok := snap.bindKernelAggregate(reg, d); !ok {
		panic("BUG: a kernel aggregate meeting its kernel's contract does not bind")
	}
	db.working().putAggregate(d)
	return nil
}

// declaredAggType resolves a declared type of an aggregate (an argument or a state type): a
// definition type, or a polymorphic pseudo-type (builtin-registration.md §3.4 item 3); "any" is
// 0A000.
func (s *snapshot) declaredAggType(decl funcParamDecl) (defType, error) {
	sp, err := s.funcTypeSpelling(decl.TypeName, decl.Array)
	if err != nil {
		return defType{}, positionError(err, decl.TypePos)
	}
	t, ok := s.aggTypeOf(sp)
	if !ok {
		return defType{}, positionError(newError(FeatureNotSupported, "an aggregate over pseudo-type "+sp+" is not supported"), decl.TypePos)
	}
	return t, nil
}

// readInitCond reads an aggregate's initial condition as state type t (22P02 for text it does not
// read), by a domain's input, its constraints included (23514), as PostgreSQL reads it.
func (db *engine) readInitCond(snap *snapshot, t defType, text string) (Value, error) {
	v, err := snap.parseDefText(t, text)
	if err != nil {
		return Value{}, err
	}
	if t.b.domain != "" {
		plan, err := db.domainPlanFor(dataType{}, &domainUse{Name: t.b.domain, Element: t.b.domainArray}, &paramTypes{})
		if err != nil {
			return Value{}, err
		}
		if err := db.applyDomainPlan(plan, v, nil, newMeter()); err != nil {
			return Value{}, err
		}
	}
	return v, nil
}

// ---- DROP AGGREGATE ---------------------------------------------------------------------------------

func (db *engine) executeDropAggregate(da *dropAggregate) error {
	snap := db.readSnap()
	base := db.session.env.hosts
	var set defSet
	for _, r := range da.Aggs {
		types := make([]string, len(r.Args))
		missing := false
		for i, a := range r.Args {
			t, err := snap.funcTypeSpelling(a.TypeName, a.Array)
			if err != nil {
				if da.IfExists && isMissingType(err) {
					missing = true
					break
				}
				return positionError(err, a.TypePos)
			}
			types[i] = t
		}
		if missing {
			continue
		}
		key := funcDefKey(r.Name, types)
		d := snap.aggregates[key]
		if d == nil {
			if f := snap.functions[key]; f != nil {
				return newError(WrongObjectType, "function "+f.display()+" is not an aggregate")
			}
			dts, ok := snap.defTypesOf(types)
			if base.reservedTier().isAggregateName(r.Name) {
				return newError(DependentObjectsStillExist, fmt.Sprintf("cannot drop function %s(%s) because it is required by the database system", r.Name, strings.Join(types, ", ")))
			}
			for _, i := range base.aggregatesNamed(r.Name) {
				if ok && resolvedTypesEqual(base.aggregates[i].argResolved(), defRTs(dts)) {
					return newError(DependentObjectsStillExist, fmt.Sprintf("cannot drop function %s(%s) because it is required by the database system", r.Name, strings.Join(types, ", ")))
				}
			}
			if da.IfExists {
				continue
			}
			return newError(UndefinedFunction, fmt.Sprintf("aggregate %s(%s) does not exist", r.Name, strings.Join(types, ", ")))
		}
		if !slices.Contains(set.aggs, d) {
			set.aggs = append(set.aggs, d)
		}
	}
	return db.dropDefinitions(set, da.Cascade)
}

// ---- CREATE CAST ------------------------------------------------------------------------------------

func (db *engine) executeCreateCast(cc *createCast) error {
	snap := db.readSnap()
	src, err := snap.declaredDefType("a cast", cc.Source)
	if err != nil {
		return err
	}
	dst, err := snap.declaredDefType("a cast", cc.Target)
	if err != nil {
		return err
	}
	if builtinCastType(src) && builtinCastType(dst) {
		// Cast ownership (builtin-registration.md D1): a cast is registered only by the component
		// owning its source or target, and jed's own types are no database's (PostgreSQL's CREATE
		// CAST rule).
		return newError(InsufficientPrivilege, fmt.Sprintf("must be owner of type %s or type %s", src.sp, dst.sp))
	}
	if src.same(dst) {
		return newError(InvalidObjectDefinition, "source data type and target data type are the same")
	}
	reg := db.hostRegistry()
	fn := -1
	if cc.HasArgs {
		if len(cc.FuncArgs) != 1 {
			return newError(FeatureNotSupported, fmt.Sprintf("a cast function taking %d arguments is not supported: it takes the source value alone", len(cc.FuncArgs)))
		}
		t, err := snap.declaredDefType("a cast function", cc.FuncArgs[0])
		if err != nil {
			return err
		}
		id, ok := snap.defFunction(reg, cc.Function, []defType{t})
		if !ok {
			// A window function of the signature is not a normal function (PostgreSQL's 42P17).
			if _, w := snap.defFunctionWhere(reg, cc.Function, []defType{t}, func(f *hostFuncEntry) bool { return f.window != nil }); w {
				return newError(InvalidObjectDefinition, "cast function must be a normal function")
			}
			return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) does not exist", cc.Function, t.sp))
		}
		fn = id
	} else {
		var ids []int
		for _, i := range reg.functionsNamed(cc.Function) {
			if reg.functions[i].scalar() {
				ids = append(ids, i)
			}
		}
		switch len(ids) {
		case 0:
			return newError(UndefinedFunction, fmt.Sprintf("could not find a function named \"%s\"", cc.Function))
		case 1:
			fn = ids[0]
		default:
			return newError(AmbiguousFunction, fmt.Sprintf("function name \"%s\" is not unique", cc.Function)).
				withHint("Specify the argument list to select the function unambiguously.")
		}
	}
	f := reg.function(fn)
	args := snap.functionArgTypes(f)
	if len(args) != 1 || (f.generic() && f.def == nil) {
		return newError(FeatureNotSupported, fmt.Sprintf("function %s cannot back a cast: it takes the source value alone, of a concrete type", cc.Function))
	}
	// PostgreSQL's rule: the argument matches the source or is binary-coercible from it (a domain
	// is from its base), and the result matches the target or is binary-coercible to it.
	if !resolvedTypeEqual(args[0], src.rt()) {
		return newError(InvalidObjectDefinition, "argument of cast function must match or be binary-coercible from source data type")
	}
	if res, _ := snap.functionResult(f); !resolvedTypeEqual(res, dst.rt()) {
		return newError(InvalidObjectDefinition, "return data type of cast function must match or be binary-coercible to target data type")
	}
	if why := castFunctionUsable(f); why != "" {
		return newError(FeatureNotSupported, fmt.Sprintf("function %s cannot back a cast: %s", cc.Function, why))
	}
	d := &castDef{Source: src.sp, Target: dst.sp, Function: cc.Function, Context: cc.Context}
	ssig, sok := src.sig()
	dsig, dok := dst.sig()
	exists := snap.casts[d.key()] != nil
	if sok && dok {
		_, found := reg.lookupCast(ssig, dsig)
		exists = exists || found
	}
	if exists {
		return newError(DuplicateObject, fmt.Sprintf("cast from type %s to type %s already exists", src.sp, dst.sp))
	}
	// A cast to or from a domain is created and ignored, as in PostgreSQL ("cast will be ignored
	// because the source data type is a domain"): every cast applies to the domain's base.
	db.working().putCast(d)
	return nil
}

// ---- DROP CAST --------------------------------------------------------------------------------------

func (db *engine) executeDropCast(dc *dropCast) error {
	snap := db.readSnap()
	src, err := snap.funcTypeSpelling(dc.Source.TypeName, dc.Source.Array)
	if err != nil {
		if dc.IfExists && isMissingType(err) {
			return nil
		}
		return err
	}
	dst, err := snap.funcTypeSpelling(dc.Target.TypeName, dc.Target.Array)
	if err != nil {
		if dc.IfExists && isMissingType(err) {
			return nil
		}
		return err
	}
	d := snap.casts[castDefKey(src, dst)]
	if d == nil {
		st, ok1 := snap.defTypeOf(src)
		tt, ok2 := snap.defTypeOf(dst)
		s, ok3 := st.sig()
		t, ok4 := tt.sig()
		if ok1 && ok2 && ok3 && ok4 {
			if _, ok := db.session.env.hosts.lookupCast(s, t); ok {
				return newError(DependentObjectsStillExist, fmt.Sprintf("cannot drop cast from %s to %s because it is required by the database system", src, dst))
			}
		}
		if dc.IfExists {
			return nil
		}
		return newError(UndefinedObject, fmt.Sprintf("cast from type %s to type %s does not exist", src, dst))
	}
	return db.dropDefinitions(defSet{casts: []*castDef{d}}, dc.Cascade)
}

// ---- dependencies -----------------------------------------------------------------------------------

// defSet is a set of operator, aggregate and cast definitions dropped together.
type defSet struct {
	ops   []*operDef
	aggs  []*aggDef
	casts []*castDef
}

// dedupe removes repeated definitions, keeping first occurrences.
func (s *defSet) dedupe() {
	s.ops = dedupeDefs(s.ops)
	s.aggs = dedupeDefs(s.aggs)
	s.casts = dedupeDefs(s.casts)
}

func dedupeDefs[T any](in []*T) []*T {
	var out []*T
	for _, d := range in {
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

func (s defSet) empty() bool { return len(s.ops)+len(s.aggs)+len(s.casts) == 0 }

// definitionsNamingType are the operators, aggregates and casts whose own signature names type name
// (or an array of it): an operand, argument, state, source or target type (D12b).
func (s *snapshot) definitionsNamingType(name string) defSet {
	names := func(ts ...string) bool {
		for _, t := range ts {
			if b, _ := cutArraySuffix(t); b == name {
				return true
			}
		}
		return false
	}
	var set defSet
	for _, d := range s.operatorsSorted() {
		if names(d.Left, d.Right) {
			set.ops = append(set.ops, d)
		}
	}
	for _, d := range s.aggregatesSorted() {
		if names(append([]string{d.SType}, d.Args...)...) || (d.MSType != "" && names(d.MSType)) {
			set.aggs = append(set.aggs, d)
		}
	}
	for _, d := range s.castsSorted() {
		if names(d.Source, d.Target) {
			set.casts = append(set.casts, d)
		}
	}
	return set
}

// tableRowTypeDefinitions is definitionsNamingType for table name's row type, when no type or
// domain of the name shadows the table (tableRowTypeFunctions).
func (s *snapshot) tableRowTypeDefinitions(name string) defSet {
	if _, ok := s.table(name); !ok || s.domains[name] != nil {
		return defSet{}
	}
	if _, ok := s.userType(name); ok {
		return defSet{}
	}
	return s.definitionsNamingType(name)
}

// dependencyLines are the set's "… depends on type T" detail lines (PostgreSQL's).
func (s defSet) dependencyLines(typeName string) []string {
	var out []string
	for _, d := range s.ops {
		out = append(out, "operator "+d.display()+" depends on type "+typeName)
	}
	for _, d := range s.aggs {
		out = append(out, "function "+d.display()+" depends on type "+typeName)
	}
	for _, d := range s.casts {
		out = append(out, d.display()+" depends on type "+typeName)
	}
	return out
}

// firstDesc names the set's first object as a dependency message does.
func (s defSet) firstDesc() string {
	switch {
	case len(s.ops) > 0:
		return "operator " + s.ops[0].display()
	case len(s.aggs) > 0:
		return "function " + s.aggs[0].display()
	case len(s.casts) > 0:
		return s.casts[0].display()
	}
	return ""
}

func (s defSet) remove(w *snapshot) {
	for _, d := range s.ops {
		w.removeOperator(d.key())
	}
	for _, d := range s.aggs {
		w.removeAggregate(d.key())
	}
	for _, d := range s.casts {
		w.removeCast(d.key())
	}
}

func (s defSet) restore(w *snapshot) {
	for _, d := range s.ops {
		w.putOperator(d)
	}
	for _, d := range s.aggs {
		w.putAggregate(d)
	}
	for _, d := range s.casts {
		w.putCast(d)
	}
}

// defUse is a persisted use of a definition: a stored expression (desc only), a view (dropped by
// CASCADE), or a function definition whose DEFAULT uses it (dropped by CASCADE). print is how the
// use resolves: its resolved expression, or its body's verbose plan, as EXPLAIN renders them, or the
// error it fails with.
type defUse struct {
	desc  string
	view  string
	def   *funcDef
	print string
}

// fingerprint renders a resolution's outcome for useResolutions: the rendered expressions, or the
// error's SQLSTATE.
func fingerprint(err error, exprs ...*rExpr) string {
	if err != nil {
		return "!" + errState(err).Code()
	}
	var b strings.Builder
	for _, e := range exprs {
		if e != nil {
			b.WriteString(renderRExpr(e))
		}
		b.WriteByte(0)
	}
	return b.String()
}

// planPrint includes the selected signatures. EXPLAIN can render two overloads identically.
func (db *engine) planPrint(body *queryExpr) string {
	plan, trace, err := db.traceViewBody(body)
	if err != nil {
		return fingerprint(err)
	}
	r := &explainRender{verbose: true}
	if err := db.renderQueryPlan(r, plan, 0); err != nil {
		return fingerprint(err)
	}
	var b strings.Builder
	slices.Sort(trace.calls)
	for _, key := range slices.Compact(trace.calls) {
		b.WriteString(key)
		b.WriteByte(0)
	}
	for _, row := range r.rows {
		for _, v := range row[:3] {
			b.WriteString(v.String())
			b.WriteByte(0)
		}
	}
	return b.String()
}

// useResolutions re-resolves every persisted expression of the database — each table's CHECKs,
// column defaults, generation expressions and index keys and predicates, each domain's CHECKs, each
// view's body and each function definition's DEFAULTs — and renders how each resolves. An operator,
// aggregate or cast is named by no text a use could be matched by (an implicit cast is named by none
// at all), so its uses are found by resolution: a use that resolves otherwise without it — failing,
// or through another function or cast — depends on it (builtin-registration.md D12 item 7).
func (db *engine) useResolutions() []defUse {
	var out []defUse
	none := &paramTypes{}
	for _, snap := range []*snapshot{db.readSnap(), db.tempSnap()} {
		if snap == nil {
			continue
		}
		for _, t := range snap.tablesSorted() {
			for i := range t.Checks {
				ck := &t.Checks[i]
				if ck.Unparsed {
					continue
				}
				s := singleScope(db, t)
				var r *rExpr
				err := s.bindStored(ck.HostDeps)
				if err == nil {
					r, _, err = resolve(s, ck.Expr, nil, &aggCtx{collecting: false}, &paramTypes{})
				}
				out = append(out, defUse{desc: depConstraintDesc(ck.Name, t.Name), print: fingerprint(err, r)})
			}
			for i, c := range t.Columns {
				if c.Generated == nil && c.DefaultExpr == nil {
					continue
				}
				need := make([]bool, len(t.Columns))
				need[i] = true
				exprs, err := db.resolveDefaultExprsFor(t, need, &paramTypes{})
				desc := depDefaultDesc(c.Name, "table", t.Name)
				if c.Generated != nil {
					desc = "column " + c.Name + " of table " + quoteIdentifier(t.Name)
				}
				out = append(out, defUse{desc: desc, print: fingerprint(err, exprs...)})
			}
			for _, ix := range t.Indexes {
				if ix.unparsed() {
					continue
				}
				ri, err := db.resolveIndex(t, ix)
				exprs := []*rExpr{ri.Predicate}
				for _, k := range ri.Keys {
					exprs = append(exprs, k.Expr)
				}
				out = append(out, defUse{desc: "index " + quoteIdentifier(ix.Name), print: fingerprint(err, exprs...)})
			}
		}
	}
	for _, dm := range db.readSnap().domainsSorted() {
		for i := range dm.Checks {
			if dm.Checks[i].Unparsed {
				continue
			}
			r, err := db.compileDomainCheck(dm, &dm.Checks[i], none)
			out = append(out, defUse{desc: "constraint " + dm.Checks[i].Name + " on type " + dm.Name, print: fingerprint(err, r)})
		}
	}
	for _, v := range db.sessionViews() {
		if v.Unparsed || v.Body == nil {
			continue
		}
		out = append(out, defUse{desc: db.viewKindWord(v.Name) + " " + quoteIdentifier(v.Name), view: v.Name, print: db.planPrint(v.Body)})
	}
	for _, o := range db.readSnap().functionsSorted() {
		var exprs []*rExpr
		var err error
		for _, p := range o.Params {
			if p.Default == nil || err != nil {
				continue
			}
			name, array := cutArraySuffix(p.Type)
			if array {
				name += "[]"
			}
			cast := exprNode{Kind: exprCast, Cast: &castExpr{Inner: p.Default.Expr, TypeName: name}}
			var r *rExpr
			r, _, err = resolve(emptyScope(db), cast, nil, &aggCtx{collecting: false}, &paramTypes{})
			exprs = append(exprs, r)
		}
		if exprs != nil {
			out = append(out, defUse{desc: "function " + o.display(), def: o, print: fingerprint(err, exprs...)})
		}
	}
	return out
}

// dropDefinitions drops a set of operators, aggregates and casts. Their uses (the objects
// useResolutions resolves otherwise without them) make it 2BP01, or under CASCADE drop the views and
// function definitions among them; a stored expression is 0A000 under CASCADE (DROP FUNCTION's rule,
// D12a). A dropped operator's partners lose their link to it, as PostgreSQL's do.
func (db *engine) dropDefinitions(set defSet, cascade bool) error {
	if set.empty() {
		return nil
	}
	before := map[string]string{}
	for _, u := range db.useResolutions() {
		before[u.desc] = u.print
	}
	w := db.working()
	set.remove(w)
	var uses []defUse
	for _, u := range db.useResolutions() {
		if p, ok := before[u.desc]; ok && p != u.print {
			uses = append(uses, u)
		}
	}
	if len(uses) > 0 {
		var views []string
		var defs []*funcDef
		for _, u := range uses {
			switch {
			case !cascade:
				set.restore(w)
				lines := make([]string, len(uses))
				for j, u := range uses {
					lines[j] = u.desc + " depends on " + set.firstDesc()
				}
				slices.Sort(lines)
				return newError(DependentObjectsStillExist, "cannot drop "+set.firstDesc()+" because other objects depend on it").
					withDetail(strings.Join(lines, "\n")).hinted(hintDropCascade)
			case u.view != "":
				views = append(views, u.view)
			case u.def != nil:
				defs = append(defs, u.def)
			default:
				set.restore(w)
				return newError(FeatureNotSupported, "DROP ... CASCADE of "+set.firstDesc()+" is not supported while a stored expression uses it: "+u.desc)
			}
		}
		if len(defs) > 0 {
			if err := db.dropFunctions(defs, true); err != nil {
				set.restore(w)
				return err
			}
		}
		if len(views) > 0 {
			for _, v := range db.viewDropClosureAny(views) {
				db.removeViewScoped(v)
			}
		}
	}
	// A partner of a dropped operator loses its link (PostgreSQL's OperatorUpd on delete).
	for _, gone := range set.ops {
		for _, o := range w.operatorsSorted() {
			n := *o
			changed := false
			if o.Commutator == gone.Name && !o.prefix() && o.Left == gone.Right && o.Right == gone.Left {
				n.Commutator, changed = "", true
			}
			if o.Negator == gone.Name && o.Left == gone.Left && o.Right == gone.Right {
				n.Negator, changed = "", true
			}
			if changed {
				w.putOperator(&n)
			}
		}
	}
	return nil
}

// definitionsUsing is the operators, aggregates and casts whose function is definition f (by name
// and the signature each implies).
func (s *snapshot) definitionsUsing(f *funcDef) defSet {
	types := make([]string, len(f.Params))
	for i, p := range f.Params {
		types[i] = p.Type
	}
	names := func(name string, want []string) bool { return name == f.Name && slices.Equal(want, types) }
	var out defSet
	for _, d := range s.operatorsSorted() {
		if names(d.Function, d.argTypes()) {
			out.ops = append(out.ops, d)
		}
	}
	for _, d := range s.aggregatesSorted() {
		// The signatures the aggregate binds its functions with: an ordered-set step takes only the
		// aggregated arguments, and the final takes finalArgs (the direct ones, or every one with
		// FINALFUNC_EXTRA).
		final := []string{d.SType}
		if d.FinalExtra {
			final = append(final, d.Args...)
		} else if d.OrderedSet {
			final = append(final, d.Args[:d.NumDirect]...)
		}
		if names(d.SFunc, append([]string{d.SType}, d.Args[d.NumDirect:]...)) || (d.FinalFunc != "" && names(d.FinalFunc, final)) ||
			(d.MSFunc != "" && (names(d.MSFunc, append([]string{d.MSType}, d.Args...)) || names(d.MInvFunc, append([]string{d.MSType}, d.Args...)) ||
				(d.MFinalFunc != "" && names(d.MFinalFunc, []string{d.MSType})))) ||
			(d.CombineFunc != "" && names(d.CombineFunc, []string{d.SType, d.SType})) {
			out.aggs = append(out.aggs, d)
		}
	}
	for _, d := range s.castsSorted() {
		if names(d.Function, []string{d.Source}) {
			out.casts = append(out.casts, d)
		}
	}
	return out
}

// defRTs is the types of ts.
func defRTs(ts []defType) []resolvedType {
	out := make([]resolvedType, len(ts))
	for i, t := range ts {
		out[i] = t.rt()
	}
	return out
}

// builtinCastType reports a type made only of built-in types (a built-in scalar, or an array or
// range of one): jed owns it, so no database registers a cast between two of them (D1, 42501).
func builtinCastType(t defType) bool {
	if sig, ok := t.sig(); ok {
		return isBuiltinCastSig(sig)
	}
	if t.b.domain != "" || t.b.table != "" {
		return false
	}
	rt := t.rt()
	for rt.kind == rtArray && rt.elem != nil {
		rt = *rt.elem
	}
	if rt.kind == rtRange {
		return true
	}
	sig, ok := sigOfResolved(rt)
	return ok && isBuiltinCastSig(sig)
}

// builtinOperatorAcceptsDef reports whether a built-in operator of symbol sym accepts operands of
// types l and r (CREATE OPERATOR's 42723): the built-in resolution's answer over signature types; an
// array's || (array concatenation); nothing else over a database type, an array or a range.
func builtinOperatorAcceptsDef(sym string, l, r defType) bool {
	ls, lok := l.sig()
	rs, rok := r.sig()
	if lok && rok {
		return builtinOperatorAccepts(symbolBinaryOperator(sym), hostSlot{sig: ls}, hostSlot{sig: rs})
	}
	return sym == "||" && (l.rt().kind == rtArray || r.rt().kind == rtArray)
}
