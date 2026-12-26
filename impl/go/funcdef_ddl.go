package jed

import (
	"fmt"
	"slices"
	"strings"
)

// CREATE / DROP / ALTER FUNCTION … LANGUAGE internal (builtin-registration.md D12 item 2, step
// D12a). The checks run in this order: the session's allow_host_kernels for a host kernel (42501),
// the name's kind (42723), the types (42704), the signature's uniqueness (42723) or OR REPLACE's
// rules (42P13), the result and parameter list (42P13), the kernel (42883), the contract (22023),
// the restated facts (22023) and the defaults.

// executeCreateFunction runs CREATE [OR REPLACE] FUNCTION.
func (db *engine) executeCreateFunction(cf *createFunction) (outcome, error) {
	done := outcome{Kind: outcomeStatement, Cost: 0}
	if err := checkReservedName("function", cf.Name); err != nil {
		return outcome{}, err
	}
	base := db.session.env.hosts
	if kernelComponent(cf.Kernel) != "" && !db.session.allowHostKernels {
		return outcome{}, newError(InsufficientPrivilege,
			"permission denied: binding host kernel "+cf.Kernel+" is not permitted in this session")
	}
	// One kind per name (D10): a built-in or preloaded aggregate, window, or set-returning name for a
	// scalar definition (a scalar name for a set-returning one).
	want := funcKindScalar
	switch {
	case cf.Window && cf.Set:
		// PostgreSQL accepts the definition and fails its every call (42P13); no kernel could
		// return a set of rows per window row, so jed refuses it here.
		return outcome{}, newError(InvalidFunctionDefinition, "window functions cannot return sets")
	case cf.Set:
		want = funcKindSetReturning
	case cf.Window:
		want = funcKindWindow
	}
	if k := base.reservedTier().kind(cf.Name); k != funcKindNone && k != want {
		return outcome{}, newError(DuplicateFunction, "function "+cf.Name+": a built-in "+k.describe()+" has this name")
	}
	if base.isAggregate(cf.Name) {
		return outcome{}, newError(DuplicateFunction, "function "+cf.Name+": a host aggregate has this name")
	}
	if db.readSnap().aggregateNamed(cf.Name) {
		return outcome{}, newError(DuplicateFunction, "function "+cf.Name+": an aggregate has this name")
	}
	snap := db.readSnap()
	d := &funcDef{Name: cf.Name, Window: cf.Window}
	for _, p := range cf.Params {
		t, err := snap.funcTypeSpelling(p.TypeName, p.Array)
		if err != nil {
			return outcome{}, positionError(err, p.TypePos)
		}
		d.Params = append(d.Params, funcParam{Name: p.Name, Type: t, Variadic: p.Variadic, Default: p.Default})
	}
	if err := db.defineResult(cf, d); err != nil {
		return outcome{}, err
	}
	args, result, err := snap.boundSignature(d)
	if err != nil {
		return outcome{}, err
	}
	if err := db.checkDefinitionKind(d, want); err != nil {
		return outcome{}, err
	}
	// ROWS (PostgreSQL's compute_function_attributes, then CreateFunction): positive, and only on a
	// set-returning definition (22023).
	if cf.Rows != nil {
		if *cf.Rows < 1 {
			return outcome{}, newError(InvalidParameterValue, "ROWS must be positive")
		}
		if !d.Set {
			return outcome{}, newError(InvalidParameterValue, "ROWS is not applicable when function does not return a set")
		}
	}
	// The signature's uniqueness, or OR REPLACE's rules, before the kernel, as PostgreSQL's
	// ProcedureCreate runs before the language's validator.
	if old := snap.functions[d.key()]; old != nil {
		if !cf.OrReplace {
			return outcome{}, newError(DuplicateFunction, "function "+old.display()+" already exists with same argument types")
		}
		if err := checkReplaceable(old, d); err != nil {
			return outcome{}, err
		}
	}
	// A polymorphic result needs a polymorphic argument (42P13), checked before the kernel as
	// PostgreSQL's ProcedureCreate does.
	if result.pseudo {
		slots := make([]hostSlot, len(args))
		for i, a := range args {
			slots[i] = a.slot()
		}
		if _, err := (&EnvironmentBuilder{types: base.types}).parseHostResult(d.Name, result.text, slots); err != nil {
			return outcome{}, err
		}
	}
	if err := checkFuncParams(d); err != nil {
		return outcome{}, err
	}
	k := lookupKernel(base, cf.Kernel)
	if k.engine == nil && k.host == nil {
		if ek, ok := engineKernelNamed(cf.Kernel); ok && !ek.host && kernelComponent(cf.Kernel) == "" {
			return outcome{}, ek.notOffered("function " + d.Name)
		}
		if kernelComponent(cf.Kernel) == "" {
			return outcome{}, newError(UndefinedFunction, fmt.Sprintf("there is no built-in function named \"%s\"", cf.Kernel))
		}
		return outcome{}, newError(UndefinedFunction, fmt.Sprintf("there is no kernel named \"%s\"", cf.Kernel))
	}
	d.Kernel, d.Version = cf.Kernel, k.version()
	if err := k.checkContract(d.Name, args, result, d.Window); err != nil {
		return outcome{}, err
	}
	if err := checkRestatedFacts(cf, k); err != nil {
		return outcome{}, err
	}
	reg := db.hostRegistry()
	entry, err := funcEntryOf(base, d, args, result, k, "")
	if err != nil {
		return outcome{}, err
	}
	// OR REPLACE keeps what an aggregate or cast needs of its function (opdef.go).
	if old := snap.functions[d.key()]; old != nil {
		deps := snap.definitionsUsing(old)
		why := ""
		if len(deps.aggs) > 0 {
			why = aggFunctionUsable(&entry)
		}
		if why == "" && len(deps.casts) > 0 {
			why = castFunctionUsable(&entry)
		}
		if why != "" {
			return outcome{}, newError(FeatureNotSupported, "cannot replace function "+old.display()+": an aggregate or cast uses it, and "+why)
		}
	}
	for i, p := range d.Params {
		if p.Default == nil {
			continue
		}
		if err := db.checkFuncDefault(reg, &entry, i, args[i]); err != nil {
			return outcome{}, err
		}
	}
	// A new call form can redirect a stored call to another overload
	// already used in the same expression (extensibility.md §8.0).
	if old := snap.functions[d.key()]; old != nil && !sameCallForms(old, d) &&
		slices.ContainsFunc(db.funcUses(old, nil), func(u funcUse) bool { return u.pinned }) {
		return outcome{}, newError(DependentObjectsStillExist, "cannot change call forms of function "+old.display()+" because stored expressions depend on it")
	}
	db.working().putFunction(d)
	return done, nil
}

// sameCallForms compares versions of a definition with the same identity arguments.
func sameCallForms(old, next *funcDef) bool {
	for i, p := range old.Params {
		q := next.Params[i]
		if p.Name != q.Name || p.Variadic != q.Variadic || (p.Default == nil) != (q.Default == nil) {
			return false
		}
		if p.Default != nil && p.Default.Text != q.Default.Text {
			return false
		}
	}
	return true
}

// checkRestatedFacts compares the facts a definition restates with its kernel's (22023): a
// definition's facts are its kernel's (D12 item 2), so a clause is a check.
func checkRestatedFacts(cf *createFunction, k funcKernel) error {
	vol, strict, traps, _, cost := k.facts()
	kname := cf.Kernel
	mismatch := func(fact, kernel, declared string) error {
		return newError(InvalidParameterValue, fmt.Sprintf("function %s: kernel %s is %s; the definition declares %s", cf.Name, kname, kernel, declared)).
			withDetail("A function's " + fact + " is its kernel's: a definition may restate it, not change it.")
	}
	if cf.Volatility != nil && *cf.Volatility != vol {
		return mismatch("volatility", volatilityKeyword(vol), volatilityKeyword(*cf.Volatility))
	}
	if cf.Strict != nil && *cf.Strict != strict {
		word := func(b bool) string {
			if b {
				return "STRICT"
			}
			return "CALLED ON NULL INPUT"
		}
		return mismatch("strictness", word(strict), word(*cf.Strict))
	}
	if cf.Leakproof != nil && *cf.Leakproof != !traps {
		word := func(lp bool) string {
			if lp {
				return "LEAKPROOF"
			}
			return "NOT LEAKPROOF"
		}
		return mismatch("leakproofness", word(!traps), word(*cf.Leakproof))
	}
	if cf.Cost != nil && *cf.Cost != cost {
		return mismatch("cost", "COST "+funcCostText(cost), "COST "+funcCostText(*cf.Cost))
	}
	if cf.Rows != nil && k.host != nil && *cf.Rows != k.host.rows {
		return mismatch("row estimate", "ROWS "+funcCostText(k.host.rows), "ROWS "+funcCostText(*cf.Rows))
	}
	return nil
}

// defineResult sets definition d's result from CREATE FUNCTION's RETURNS: a type, SETOF a type
// (record included), or TABLE(name type, …), whose names are distinct (42P13). A set of a composite
// or table row type, which PostgreSQL expands into its fields, and a TABLE column of a pseudo-type
// are 0A000.
func (db *engine) defineResult(cf *createFunction, d *funcDef) error {
	snap := db.readSnap()
	d.Set = cf.Set
	if cf.Columns != nil {
		d.Columns = []funcParam{}
		for i, c := range cf.Columns {
			for _, p := range cf.Columns[:i] {
				if p.Name == c.Name {
					return positionError(newError(InvalidFunctionDefinition, fmt.Sprintf("parameter name \"%s\" used more than once", c.Name)), c.TypePos)
				}
			}
			t, err := snap.funcTypeSpelling(c.TypeName, c.Array)
			if err != nil {
				return positionError(err, c.TypePos)
			}
			if bt, err := snap.funcType(t); err == nil && bt.pseudo {
				return positionError(newError(FeatureNotSupported, "a RETURNS TABLE column of type "+t+" is not supported"), c.TypePos)
			}
			d.Columns = append(d.Columns, funcParam{Name: c.Name, Type: t})
		}
		return nil
	}
	if cf.Set && cf.Result == "record" && !cf.ResultArray {
		d.Result = "record"
		return nil
	}
	res, err := snap.funcTypeSpelling(cf.Result, cf.ResultArray)
	if err != nil {
		return positionError(err, cf.ResultPos)
	}
	d.Result = res
	if cf.Set {
		if bt, err := snap.funcType(res); err == nil && !bt.pseudo && bt.rt.kind == rtComposite {
			return positionError(newError(FeatureNotSupported, "RETURNS SETOF "+res+" is not supported: declare its columns with RETURNS TABLE"), cf.ResultPos)
		}
	}
	return nil
}

// checkDefinitionKind applies D10 among a name's registrations: a set-returning definition beside a
// preloaded or defined scalar function of its name, or the reverse, is 42723 (the definition it
// replaces aside).
func (db *engine) checkDefinitionKind(d *funcDef, want funcKind) error {
	base := db.session.env.hosts
	if base != nil {
		for i := range base.functions[:base.fileBase] {
			if f := &base.functions[i]; f.name == d.Name && f.funcKind() != want {
				return newError(DuplicateFunction, "function "+d.Name+": a host "+f.funcKind().describe()+" has this name")
			}
		}
	}
	for _, o := range db.readSnap().functionsNamed(d.Name) {
		if o.key() == d.key() {
			continue
		}
		if k := o.kind(); k != want {
			return newError(DuplicateFunction, "function "+d.Name+": a "+k.describe()+" has this name")
		}
	}
	return nil
}

// volatilityKeyword is a volatility's SQL keyword.
func volatilityKeyword(v Volatility) string {
	switch v {
	case VolatilityImmutable:
		return "IMMUTABLE"
	case VolatilityStable:
		return "STABLE"
	}
	return "VOLATILE"
}

// checkFuncParams checks a parameter list as PostgreSQL does (42P13): a VARIADIC parameter is the
// last; a parameter after one with a default has one; a name is used once.
func checkFuncParams(d *funcDef) error {
	invalid := func(msg string) error { return newError(InvalidFunctionDefinition, msg) }
	seenDefault := false
	for i, p := range d.Params {
		if p.Variadic && i != len(d.Params)-1 {
			return invalid("VARIADIC parameter must be the last input parameter")
		}
		if p.Default != nil {
			seenDefault = true
		} else if seenDefault {
			return invalid("input parameters after one with a default value must also have defaults")
		}
		if p.Name != "" {
			for _, q := range d.Params[:i] {
				if q.Name == p.Name {
					return invalid(fmt.Sprintf("parameter name \"%s\" used more than once", p.Name))
				}
			}
		}
	}
	return nil
}

// checkFuncDefault validates parameter i's DEFAULT (D12 item 2): the structural rules of a column
// default (no column, subquery, aggregate or parameter), a polymorphic parameter takes none
// (0A000, as a preloaded function's), and the expression converts to the parameter's type by
// assignment (42804).
func (db *engine) checkFuncDefault(reg *hostRegistry, entry *hostFuncEntry, i int, t funcBoundType) error {
	def := entry.def.Params[i].Default
	if err := rejectDefaultStructure(def.Expr, reg); err != nil {
		return err
	}
	if t.pseudo {
		return newError(FeatureNotSupported, fmt.Sprintf("function %s: a default for parameter %d of type %s is not supported (a call decides its type)", entry.name, i+1, t.text))
	}
	s := emptyScope(db)
	_, rt, err := resolve(s, def.Expr, nil, &aggCtx{collecting: false}, &paramTypes{})
	if err != nil {
		return err
	}
	if st, ok := resolvedToScalar(t.rt); ok && t.rt.kind != rtHost && rt.kind != rtNull {
		if !assignableTo(rt, st) {
			return newError(DatatypeMismatch, fmt.Sprintf("argument of DEFAULT must be type %s, not type %s", t.text, rtName(rt)))
		}
	}
	_, err = resolveFuncDefault(s, entry, i, def, &paramTypes{})
	return err
}

// resolveFuncDefault resolves definition fn's DEFAULT for parameter p where a call omits it: the
// expression converted to the parameter's type, in a scope of its own (no column is visible), into
// the calling statement's params (a volatile or stable default makes the call so).
func resolveFuncDefault(s *scope, fn *hostFuncEntry, p int, def *defaultDef, params *paramTypes) (*rExpr, error) {
	typ := fn.def.Params[p].Type
	name, array := cutArraySuffix(typ)
	if array {
		name += "[]"
	}
	cast := exprNode{Kind: exprCast, Cast: &castExpr{Inner: def.Expr, TypeName: name}}
	body := emptyScope(s.catalog)
	body.bindings = s.bindings
	r, _, err := resolve(body, cast, nil, &aggCtx{collecting: false}, params)
	return r, err
}

// checkReplaceable applies OR REPLACE's rules (PostgreSQL's ProcedureCreate): the result type, the
// input parameters' names and their defaults stay (42P13).
func checkReplaceable(old, d *funcDef) error {
	if old.Window != d.Window {
		detail := "is a function."
		if old.Window {
			detail = "is a window function."
		}
		return newError(WrongObjectType, "cannot change routine kind").
			withDetail(fmt.Sprintf("\"%s\" %s", old.Name, detail))
	}
	if old.Set != d.Set || old.returnType() != d.returnType() {
		return newError(InvalidFunctionDefinition, "cannot change return type of existing function").
			withHint("Use DROP FUNCTION " + old.display() + " first.")
	}
	if old.returnType() == "record" && old.returns() != d.returns() {
		// A row type of two or more columns keeps its names and types (PostgreSQL's equalRowTypes).
		return newError(InvalidFunctionDefinition, "cannot change return type of existing function").
			withDetail("Row type defined by OUT parameters is different.").
			withHint("Use DROP FUNCTION " + old.display() + " first.")
	}
	for i, p := range old.Params {
		if p.Name != "" && p.Name != d.Params[i].Name {
			return newError(InvalidFunctionDefinition, fmt.Sprintf("cannot change name of input parameter \"%s\"", p.Name)).
				withHint("Use DROP FUNCTION " + old.display() + " first.")
		}
	}
	countDefaults := func(f *funcDef) int {
		n := 0
		for _, p := range f.Params {
			if p.Default != nil {
				n++
			}
		}
		return n
	}
	if countDefaults(d) < countDefaults(old) {
		return newError(InvalidFunctionDefinition, "cannot remove parameter defaults from existing function").
			withHint("Use DROP FUNCTION " + old.display() + " first.")
	}
	return nil
}

// resolveFuncRef finds the definition a DROP or ALTER names: by its argument types, or by name
// alone when it has one definition (42725 for several). nil, nil when there is none and missing
// is nil-able (IF EXISTS).
func (db *engine) resolveFuncRef(r funcRef) (*funcDef, error) {
	snap := db.readSnap()
	if r.HasArgs {
		types := make([]string, len(r.Args))
		for i, a := range r.Args {
			t, err := snap.funcTypeSpelling(a.TypeName, a.Array)
			if err != nil {
				return nil, positionError(err, a.TypePos)
			}
			types[i] = t
		}
		if d := snap.functions[funcDefKey(r.Name, types)]; d != nil {
			return d, nil
		}
		if snap.aggregates[funcDefKey(r.Name, types)] != nil {
			return nil, aggregateNotFunction(r.Name)
		}
		return nil, newError(UndefinedFunction, "function "+r.Name+"("+strings.Join(types, ", ")+") does not exist")
	}
	defs := snap.functionsNamed(r.Name)
	switch len(defs) {
	case 0:
		if snap.aggregateNamed(r.Name) {
			return nil, aggregateNotFunction(r.Name)
		}
		return nil, newError(UndefinedFunction, fmt.Sprintf("could not find a function named \"%s\"", r.Name))
	case 1:
		return defs[0], nil
	}
	return nil, newError(AmbiguousFunction, fmt.Sprintf("function name \"%s\" is not unique", r.Name)).
		withHint("Specify the argument list to select the function unambiguously.")
}

// aggregateNotFunction is DROP or ALTER FUNCTION naming an aggregate (PostgreSQL's 42809).
func aggregateNotFunction(name string) error {
	return newError(WrongObjectType, fmt.Sprintf("\"%s\" is an aggregate function", name)).
		withHint("Use DROP AGGREGATE to drop aggregate functions.")
}

// executeDropFunction runs DROP FUNCTION. A function some object uses is 2BP01 unless CASCADE, which
// drops the views and function definitions that use it; a CHECK, index, default or generated
// column using it is 0A000 under CASCADE, as DROP TYPE's (composite.md §7).
func (db *engine) executeDropFunction(df *dropFunction) (outcome, error) {
	var drop []*funcDef
	for _, r := range df.Funcs {
		d, err := db.resolveFuncRef(r)
		if err != nil {
			if df.IfExists && (isUndefinedFunction(err) || errState(err) == UndefinedObject) {
				continue
			}
			return outcome{}, err
		}
		if !slices.Contains(drop, d) {
			drop = append(drop, d)
		}
	}
	if err := db.dropFunctions(drop, df.Cascade); err != nil {
		return outcome{}, err
	}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// errState is err's SQLSTATE condition, or "".
func errState(err error) SQLState {
	if e, ok := err.(*EngineError); ok {
		return e.State
	}
	return SQLState(0)
}

// funcUse is an object that uses a function definition.
type funcUse struct {
	desc   string
	pinned bool // exact overload from a stored scalar dependency list
	// view names a view (dropped by CASCADE); def a definition whose DEFAULT calls the function
	// (dropped by CASCADE); neither for a stored expression (0A000 under CASCADE).
	view string
	def  *funcDef
	// set is an operator, aggregate or cast whose function this is (opdef.go), dropped by CASCADE.
	set defSet
}

// exprCallsName reports whether a stored expression calls a function named name (stored text this
// binary cannot parse falls back to the identifier-token scan).
func exprCallsName(text string, expr *exprNode, unparsed bool, name string) bool {
	if unparsed {
		return textNamesIdentifier(text, name)
	}
	req := &privReq{}
	collectExprPrivs(expr, req, nil)
	return slices.Contains(req.functions, name)
}

// funcUses finds uses of d. Indexed, constrained and generated expressions
// have exact bindings. At DROP a view uses its currently selected overload (views.md §6.3).
func (db *engine) funcUses(d *funcDef, dropping []*funcDef) []funcUse {
	name := d.Name
	var out []funcUse
	for _, snap := range []*snapshot{db.readSnap(), db.tempSnap()} {
		if snap == nil {
			continue
		}
		for _, t := range snap.tablesSorted() {
			for _, c := range t.Columns {
				if de := c.DefaultExpr; de != nil && exprCallsName(de.ExprText, &de.Expr, de.Unparsed, name) {
					out = append(out, funcUse{desc: depDefaultDesc(c.Name, "table", t.Name)})
				}
				if de := c.Generated; de != nil && usesDefinition(de.HostDeps, d) {
					out = append(out, funcUse{pinned: true, desc: "column " + c.Name + " of table " + quoteIdentifier(t.Name)})
				}
			}
			for i := range t.Checks {
				ck := &t.Checks[i]
				if usesDefinition(ck.HostDeps, d) {
					out = append(out, funcUse{pinned: true, desc: depConstraintDesc(ck.Name, t.Name)})
				}
			}
			for _, ix := range t.Indexes {
				if usesDefinition(ix.HostDeps, d) {
					out = append(out, funcUse{pinned: true, desc: "index " + quoteIdentifier(ix.Name)})
				}
			}
		}
	}
	for _, dm := range db.readSnap().domainsSorted() {
		if de := dm.Default; de != nil && exprCallsName(de.ExprText, &de.Expr, de.Unparsed, name) {
			out = append(out, funcUse{desc: "type " + dm.Name})
		}
		for i := range dm.Checks {
			ck := &dm.Checks[i]
			if usesDefinition(ck.HostDeps, d) {
				out = append(out, funcUse{pinned: true, desc: "constraint " + ck.Name + " on type " + dm.Name})
			}
		}
	}
	for _, v := range db.sessionViews() {
		if db.viewUsesFunction(v, d, len(dropping) > 0) {
			out = append(out, funcUse{desc: db.viewKindWord(v.Name) + " " + quoteIdentifier(v.Name), view: v.Name})
		}
	}
	// The operators, aggregates and casts this definition computes (by its exact signature).
	deps := db.readSnap().definitionsUsing(d)
	for _, o := range deps.ops {
		out = append(out, funcUse{desc: "operator " + o.display(), set: defSet{ops: []*operDef{o}}})
	}
	for _, a := range deps.aggs {
		out = append(out, funcUse{desc: "function " + a.display(), set: defSet{aggs: []*aggDef{a}}})
	}
	for _, c := range deps.casts {
		out = append(out, funcUse{desc: c.display(), set: defSet{casts: []*castDef{c}}})
	}
	for _, o := range db.readSnap().functionsSorted() {
		if o == d || slices.Contains(dropping, o) {
			continue
		}
		for _, p := range o.Params {
			if p.Default != nil && exprCallsName(p.Default.Text, &p.Default.Expr, false, name) {
				out = append(out, funcUse{desc: "function " + o.display(), def: o})
				break
			}
		}
	}
	return out
}

// Keep the conservative name check for RENAME and a body that cannot be planned.
func (db *engine) viewUsesFunction(v *viewDef, d *funcDef, dropping bool) bool {
	if v.Body == nil {
		return textNamesIdentifier(v.Definition, d.Name)
	}
	if dropping {
		if _, trace, err := db.traceViewBody(v.Body); err == nil {
			return slices.Contains(trace.calls, "function "+d.key())
		}
	}
	req := &privReq{}
	collectQueryPrivs(v.Body, req, nil)
	return slices.Contains(req.functions, d.Name)
}

// dropFunctions drops definitions, with their users under CASCADE.
func (db *engine) dropFunctions(drop []*funcDef, cascade bool) error {
	var views []string
	var defs defSet
	seen := map[*funcDef]bool{}
	for i := 0; i < len(drop); i++ {
		d := drop[i]
		if seen[d] {
			continue
		}
		seen[d] = true
		uses := db.funcUses(d, drop)
		if len(uses) == 0 {
			continue
		}
		if !cascade {
			lines := make([]string, len(uses))
			for j, u := range uses {
				lines[j] = u.desc + " depends on function " + d.display()
			}
			slices.Sort(lines)
			return newError(DependentObjectsStillExist, "cannot drop function "+d.display()+" because other objects depend on it").
				withDetail(strings.Join(lines, "\n")).hinted(hintDropCascade)
		}
		for _, u := range uses {
			switch {
			case u.view != "":
				views = append(views, u.view)
			case u.def != nil:
				drop = append(drop, u.def)
			case !u.set.empty():
				defs.ops = append(defs.ops, u.set.ops...)
				defs.aggs = append(defs.aggs, u.set.aggs...)
				defs.casts = append(defs.casts, u.set.casts...)
			default:
				return newError(FeatureNotSupported,
					"DROP FUNCTION ... CASCADE of a function a stored expression uses is not supported: "+u.desc)
			}
		}
	}
	if !defs.empty() {
		// The operators, aggregates and casts go first, with their own users (CASCADE).
		defs.dedupe()
		if err := db.dropDefinitions(defs, true); err != nil {
			return err
		}
	}
	if len(views) > 0 {
		for _, v := range db.viewDropClosureAny(views) {
			db.removeViewScoped(v)
		}
	}
	for _, d := range drop {
		db.working().removeFunction(d.key())
	}
	return nil
}

// functionsNamingType are the definitions whose signature names type name (or an array of it).
func (s *snapshot) functionsNamingType(name string) []*funcDef {
	var out []*funcDef
	names := func(t string) bool {
		b, _ := cutArraySuffix(t)
		return b == name
	}
	for _, d := range s.functionsSorted() {
		hit := names(d.Result)
		for _, p := range d.Params {
			hit = hit || names(p.Type)
		}
		for _, c := range d.Columns {
			hit = hit || names(c.Type)
		}
		if hit {
			out = append(out, d)
		}
	}
	return out
}

// dropTypeFunctions handles the function definitions naming a type a DROP TYPE or DROP DOMAIN
// drops: 2BP01 under RESTRICT, dropped with their users under CASCADE (D12 item 3).
func (db *engine) dropTypeFunctions(typeName string, cascade bool) error {
	snap := db.readSnap()
	defs := snap.functionsNamingType(typeName)
	set := snap.definitionsNamingType(typeName)
	if len(defs) == 0 && set.empty() {
		return nil
	}
	if !cascade {
		lines := make([]string, len(defs))
		for i, d := range defs {
			lines[i] = "function " + d.display() + " depends on type " + typeName
		}
		lines = append(lines, set.dependencyLines(typeName)...)
		return newError(DependentObjectsStillExist, "cannot drop type "+typeName+" because other objects depend on it").
			withDetail(strings.Join(lines, "\n")).hinted(hintDropCascade)
	}
	// The operators, aggregates and casts naming the type (D12b), then the functions with what
	// uses them.
	if err := db.dropDefinitions(set, true); err != nil {
		return err
	}
	if len(defs) == 0 {
		return nil
	}
	return db.dropFunctions(defs, true)
}

// tableRowTypeFunctions is the definitions naming table name's row type: those naming the name,
// when no type or domain of the name shadows the table (funcTypeSpelling's order).
func (s *snapshot) tableRowTypeFunctions(name string) []*funcDef {
	if _, ok := s.table(name); !ok || s.domains[name] != nil {
		return nil
	}
	if _, ok := s.userType(name); ok {
		return nil
	}
	return s.functionsNamingType(name)
}

// dropTableFunctions handles the definitions naming the row type of a table DROP TABLE drops:
// 2BP01 under RESTRICT, dropped with their users under CASCADE (PostgreSQL: "function f(t) depends
// on type t").
func (db *engine) dropTableFunctions(tables []string, cascade bool) error {
	var defs []*funcDef
	var lines []string
	var set defSet
	first := ""
	seen := map[string]bool{}
	for _, name := range tables {
		ts := db.readSnap().tableRowTypeDefinitions(name)
		if !ts.empty() && first == "" {
			first = name
		}
		set.ops, set.aggs, set.casts = append(set.ops, ts.ops...), append(set.aggs, ts.aggs...), append(set.casts, ts.casts...)
		lines = append(lines, ts.dependencyLines(name)...)
		for _, d := range db.readSnap().tableRowTypeFunctions(name) {
			if seen[d.key()] {
				continue
			}
			seen[d.key()] = true
			if first == "" {
				first = name
			}
			defs = append(defs, d)
			lines = append(lines, "function "+d.display()+" depends on type "+name)
		}
	}
	set.dedupe()
	if len(defs) == 0 && set.empty() {
		return nil
	}
	if !cascade {
		return newError(DependentObjectsStillExist, "cannot drop table "+first+" because other objects depend on it").
			withDetail(strings.Join(lines, "\n")).hinted(hintDropCascade)
	}
	if err := db.dropDefinitions(set, true); err != nil {
		return err
	}
	if len(defs) == 0 {
		return nil
	}
	return db.dropFunctions(defs, true)
}

// checkTableShapeUse refuses (2BP01) an ALTER TABLE that leaves table name's row type no longer
// meeting the contract of a definition's kernel naming it — a KernelComposite shape whose fields
// the table's columns no longer are (D12 item 3: an ALTER that breaks a declared shape). A
// definition whose kernel takes the row type through a polymorphic slot, or whose kernel the
// environment lacks, does not constrain the table.
func (db *engine) checkTableShapeUse(name string) error {
	snap := db.readSnap()
	base := db.session.env.hosts
	for _, d := range snap.tableRowTypeFunctions(name) {
		k := lookupKernel(base, d.Kernel)
		if k.host == nil {
			continue
		}
		args, result, err := snap.boundSignature(d)
		if err == nil {
			err = k.checkContract(d.Kernel, args, result, d.Window)
		}
		if err != nil {
			return newError(DependentObjectsStillExist, "cannot alter table "+name+" because function "+d.display()+" depends on its row type").
				withDetail("Kernel " + d.Kernel + " declares the fields of the composite it takes.")
		}
	}
	return nil
}

// checkEnumShapeUse refuses (2BP01) a change to enum typeName's labels while a definition's kernel
// declares the enum's labels as its shape (D12 item 3: an ALTER that breaks a declared shape).
func (db *engine) checkEnumShapeUse(typeName string) error {
	base := db.session.env.hosts
	for _, d := range db.readSnap().functionsNamingType(typeName) {
		k := lookupKernel(base, d.Kernel)
		if k.host == nil {
			continue
		}
		shaped := k.host.result.kind == kernelSlotEnum && strings.TrimSuffix(d.Result, "[]") == typeName
		for i, p := range d.Params {
			if i < len(k.host.args) && k.host.args[i].kind == kernelSlotEnum && p.Type == typeName {
				shaped = true
			}
		}
		if shaped {
			return newError(DependentObjectsStillExist, "cannot alter type "+typeName+" because function "+d.display()+" depends on its labels").
				withDetail("Kernel " + d.Kernel + " declares the labels of the enum it takes.")
		}
	}
	return nil
}

// executeAlterFunction runs ALTER FUNCTION … RENAME TO. A use of a function names it, so renaming
// one a stored expression, view or other definition uses is 0A000, as renaming a domain such a use
// names is (domain.md §5).
func (db *engine) executeAlterFunction(af *alterFunction) (outcome, error) {
	d, err := db.resolveFuncRef(af.Func)
	if err != nil {
		return outcome{}, err
	}
	if err := checkReservedName("function", af.NewName); err != nil {
		return outcome{}, err
	}
	want := d.kind()
	if k := db.session.env.hosts.reservedTier().kind(af.NewName); k != funcKindNone && k != want {
		return outcome{}, newError(DuplicateFunction, "function "+af.NewName+": a built-in "+k.describe()+" has this name")
	}
	if db.readSnap().aggregateNamed(af.NewName) || db.session.env.hosts.isAggregate(af.NewName) {
		return outcome{}, newError(DuplicateFunction, "function "+af.NewName+": an aggregate has this name")
	}
	nd := *d
	nd.Name = af.NewName
	if db.readSnap().functions[nd.key()] != nil {
		return outcome{}, newError(DuplicateFunction, "function "+nd.display()+" already exists")
	}
	if err := db.checkDefinitionKind(&nd, want); err != nil {
		return outcome{}, err
	}
	if uses := db.funcUses(d, nil); len(uses) > 0 {
		return outcome{}, newError(FeatureNotSupported,
			"renaming function "+d.display()+" is not supported while "+uses[0].desc+" uses it")
	}
	w := db.working()
	w.removeFunction(d.key())
	w.putFunction(&nd)
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}
