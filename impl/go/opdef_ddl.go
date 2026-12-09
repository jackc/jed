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
	if !overloadableSymbol(sym) {
		// Comparison and pattern operators are closed (D8).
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
	if _, ok := prefixOperatorSymbol(operatorToken(sym)); prefix && !ok {
		return newError(FeatureNotSupported, fmt.Sprintf("a prefix operator %s is not supported: the grammar parses no prefix form of %s", sym, sym))
	}
	snap := db.readSnap()
	d := &operDef{Name: sym, Function: co.Function, Commutator: co.Commutator, Negator: co.Negator}
	var lsig, rsig hostSigType
	var err error
	if !prefix {
		if d.Left, lsig, err = snap.defSigType("an operator", *co.Left); err != nil {
			return err
		}
	}
	if d.Right, rsig, err = snap.defSigType("an operator", *co.Right); err != nil {
		return err
	}
	args := []hostSigType{rsig}
	if !prefix {
		args = []hostSigType{lsig, rsig}
	}
	reg := db.hostRegistry()
	fn, ok := reg.exactFunction(co.Function, args)
	if !ok {
		return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) does not exist", co.Function, sigDisplay(args)))
	}
	if snap.operators[d.key()] != nil || operatorIndex(reg.operators, sym, lsig, rsig, prefix) >= 0 ||
		(!prefix && builtinOperatorAccepts(symbolBinaryOperator(sym), lsig, rsig)) {
		return newError(DuplicateFunction, fmt.Sprintf("operator %s already exists", sym))
	}
	boolean := isBoolSig(reg.function(fn).result)
	if co.HasRestrict {
		sel, ok := selectivityNamed(co.Restrict)
		if !ok {
			return newError(InvalidParameterValue, fmt.Sprintf("operator %s: unknown selectivity class %q (RESTRICT takes match, matching or opaque)", sym, co.Restrict))
		}
		if prefix {
			return newError(InvalidFunctionDefinition, "only binary operators can have restriction selectivity")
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
	if d.Commutator != "" && !(d.Commutator == sym && lsig.equal(rsig)) {
		if j := operatorIndex(ops, d.Commutator, rsig, lsig, false); j >= 0 {
			if c := effectiveLink(ops[j].commutator, ops[j].def, true); c != "" && c != sym {
				return newError(InvalidFunctionDefinition, fmt.Sprintf("commutator operator %s is already the commutator of operator %s", d.Commutator, c))
			}
		}
	}
	if d.Negator != "" {
		if j := operatorIndex(ops, d.Negator, lsig, rsig, prefix); j >= 0 {
			if !isBoolSig(reg.function(ops[j].fn).result) {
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
		var lsig, rsig hostSigType
		var err error
		if r.Left != nil {
			if left, err = snap.funcTypeSpelling(r.Left.TypeName, r.Left.Array); err != nil {
				if do.IfExists && isMissingType(err) {
					continue
				}
				return err
			}
			lsig, _ = snap.sigOfSpelling(left)
		}
		if right, err = snap.funcTypeSpelling(r.Right.TypeName, r.Right.Array); err != nil {
			if do.IfExists && isMissingType(err) {
				continue
			}
			return err
		}
		rsig, _ = snap.sigOfSpelling(right)
		d := snap.operators[operDefKey(r.Name, left, right)]
		if d == nil {
			prefix := r.Left == nil
			if operatorIndex(base.operators, r.Name, lsig, rsig, prefix) >= 0 ||
				(!prefix && overloadableSymbol(r.Name) && builtinOperatorAccepts(symbolBinaryOperator(r.Name), lsig, rsig)) {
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
	// One kind per name (D10): a built-in or preloaded name of another kind, or a function.
	if k := builtinFuncKind(ca.Name); k != funcKindNone && k != funcKindAggregate {
		return newError(DuplicateFunction, "aggregate "+ca.Name+": a built-in "+k.describe()+" has this name")
	}
	reg := db.hostRegistry()
	for i := range reg.functions {
		if reg.functions[i].name == ca.Name {
			return newError(DuplicateFunction, "aggregate "+ca.Name+": a function has this name")
		}
	}
	if ca.SType == nil {
		return newError(InvalidFunctionDefinition, "aggregate stype must be specified")
	}
	if ca.SFunc == "" {
		return newError(InvalidFunctionDefinition, "aggregate sfunc must be specified")
	}
	if len(ca.Args) == 0 {
		return newError(FeatureNotSupported, "an aggregate without arguments is not supported")
	}
	snap := db.readSnap()
	d := &aggDef{Name: ca.Name, SFunc: ca.SFunc, FinalFunc: ca.FinalFunc, InitCond: ca.InitCond}
	args := make([]hostSigType, len(ca.Args))
	for i, a := range ca.Args {
		sp, sig, err := snap.defSigType("an aggregate", a)
		if err != nil {
			return err
		}
		d.Args = append(d.Args, sp)
		args[i] = sig
	}
	sp, state, err := snap.defSigType("an aggregate", *ca.SType)
	if err != nil {
		return err
	}
	d.SType = sp
	stepArgs := append([]hostSigType{state}, args...)
	sf, ok := reg.exactFunction(ca.SFunc, stepArgs)
	if !ok {
		return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) does not exist", ca.SFunc, sigDisplay(stepArgs)))
	}
	sfn := reg.function(sf)
	if !sfn.result.equal(state) {
		return newError(DatatypeMismatch, fmt.Sprintf("return type of transition function %s is not %s", ca.SFunc, state.CanonicalName()))
	}
	if why := aggFunctionUsable(sfn); why != "" {
		return newError(FeatureNotSupported, fmt.Sprintf("function %s cannot be an aggregate's transition function: %s", ca.SFunc, why))
	}
	if ca.FinalFunc != "" {
		ff, ok := reg.exactFunction(ca.FinalFunc, []hostSigType{state})
		if !ok {
			return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) does not exist", ca.FinalFunc, state.CanonicalName()))
		}
		if why := aggFunctionUsable(reg.function(ff)); why != "" {
			return newError(FeatureNotSupported, fmt.Sprintf("function %s cannot be an aggregate's final function: %s", ca.FinalFunc, why))
		}
	}
	if ca.InitCond != nil {
		if _, err := parseSigText(state, *ca.InitCond); err != nil {
			return err
		}
	} else if !args[0].equal(state) {
		return newError(InvalidFunctionDefinition, "must not omit initial value when transition function is strict and transition type is not compatible with input type")
	}
	dup := snap.aggregates[d.key()] != nil
	for i := range reg.aggregates {
		if reg.aggregates[i].name == d.Name && sameSig(reg.aggregates[i].argTypes, args) {
			dup = true
		}
	}
	if dup {
		return newError(DuplicateFunction, fmt.Sprintf("function %q already exists with same argument types", d.Name))
	}
	db.working().putAggregate(d)
	return nil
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
			sigs, ok := snap.sigsOfSpellings(types)
			if isAggregateName(r.Name) {
				return newError(DependentObjectsStillExist, fmt.Sprintf("cannot drop function %s(%s) because it is required by the database system", r.Name, strings.Join(types, ", ")))
			}
			for i := range base.aggregates {
				if ok && base.aggregates[i].name == r.Name && sameSig(base.aggregates[i].argTypes, sigs) {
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
	srcSp, src, err := snap.defSigType("a cast", cc.Source)
	if err != nil {
		return err
	}
	dstSp, dst, err := snap.defSigType("a cast", cc.Target)
	if err != nil {
		return err
	}
	if src.equal(dst) {
		return newError(InvalidObjectDefinition, "source data type and target data type are the same")
	}
	reg := db.hostRegistry()
	fn := -1
	if cc.HasArgs {
		if len(cc.FuncArgs) != 1 {
			return newError(FeatureNotSupported, fmt.Sprintf("a cast function taking %d arguments is not supported: it takes the source value alone", len(cc.FuncArgs)))
		}
		_, sig, err := snap.defSigType("a cast function", cc.FuncArgs[0])
		if err != nil {
			return err
		}
		id, ok := reg.exactFunction(cc.Function, []hostSigType{sig})
		if !ok {
			return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) does not exist", cc.Function, sig.CanonicalName()))
		}
		fn = id
	} else {
		var ids []int
		for i := range reg.functions {
			if reg.functions[i].name == cc.Function {
				ids = append(ids, i)
			}
		}
		switch len(ids) {
		case 0:
			return newError(UndefinedFunction, fmt.Sprintf("could not find a function named %q", cc.Function))
		case 1:
			fn = ids[0]
		default:
			return newError(AmbiguousFunction, fmt.Sprintf("function name %q is not unique", cc.Function)).
				withHint("Specify the argument list to select the function unambiguously.")
		}
	}
	f := reg.function(fn)
	if f.generic() || len(f.argTypes) != 1 {
		return newError(FeatureNotSupported, fmt.Sprintf("function %s cannot back a cast: it takes the source value alone, of a built-in or host type", cc.Function))
	}
	if !f.argTypes[0].equal(src) {
		return newError(InvalidObjectDefinition, "argument of cast function must match or be binary-coercible from source data type")
	}
	if !f.result.equal(dst) {
		return newError(InvalidObjectDefinition, "return data type of cast function must match or be binary-coercible to target data type")
	}
	if why := castFunctionUsable(f); why != "" {
		return newError(FeatureNotSupported, fmt.Sprintf("function %s cannot back a cast: %s", cc.Function, why))
	}
	d := &castDef{Source: srcSp, Target: dstSp, Function: cc.Function, Context: cc.Context}
	if _, ok := reg.lookupCast(src, dst); ok || snap.casts[d.key()] != nil {
		return newError(DuplicateObject, fmt.Sprintf("cast from type %s to type %s already exists", src.CanonicalName(), dst.CanonicalName()))
	}
	if cc.Context == CastImplicit && isBuiltinCastSig(src) && isBuiltinCastSig(dst) {
		return newError(FeatureNotSupported, "an implicit cast between two built-in types is not supported")
	}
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
		s, ok1 := snap.sigOfSpelling(src)
		t, ok2 := snap.sigOfSpelling(dst)
		if ok1 && ok2 {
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

// planPrint renders a view body's verbose plan (fingerprint's form for a view).
func (db *engine) planPrint(body *queryExpr) string {
	plan, _, err := db.traceViewBody(body)
	if err != nil {
		return fingerprint(err)
	}
	r := &explainRender{verbose: true}
	if err := db.renderQueryPlan(r, plan, 0); err != nil {
		return fingerprint(err)
	}
	var b strings.Builder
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
				r, _, err := resolve(singleScope(db, t), ck.Expr, nil, &aggCtx{collecting: false}, &paramTypes{})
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
		if names(d.SFunc, append([]string{d.SType}, d.Args...)) || (d.FinalFunc != "" && names(d.FinalFunc, []string{d.SType})) {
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
