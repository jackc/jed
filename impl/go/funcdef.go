package jed

import (
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
)

// Function definitions (spec/design/builtin-registration.md D12, step D12a): CREATE FUNCTION …
// LANGUAGE internal AS 'kernel' binds a SQL signature in a database to a kernel of the environment
// (kernel_registry.go). A definition is a catalog object written to the file (format.md *Function
// entry*); its kernel is code and is not. A database's view of the host registry is the
// environment's preloaded functions followed by its definitions, bound to their kernels
// (snapshot.funcRegistry): the preloaded tier resolves first, and a definition changes how a call
// resolves only by a strictly cheaper match (D1, D12 item 4).

// funcParam is one parameter of a function definition.
type funcParam struct {
	// Name is the parameter's name ("" for none).
	Name string
	// Type is the parameter's type as the definition stores it: jed's canonical spelling of a
	// built-in type (i64, text[], i32range), a database type's name (an enum, composite or domain),
	// or a pseudo-type (anyelement, any). A type modifier is not part of a signature.
	Type     string
	Variadic bool
	// Default is the DEFAULT expression (nil: none): its text persists, and it is evaluated where a
	// call omits the argument.
	Default *defaultDef
}

// funcDef is a function definition (the catalog object).
type funcDef struct {
	Name   string
	Params []funcParam
	// Result is the result type's stored spelling: the type, or the type a set is of (SETOF t,
	// "record" for SETOF record); "" for RETURNS TABLE, whose Columns hold the row.
	Result string
	// Set marks a set-returning definition (RETURNS SETOF t or TABLE(…), host_srf.go); Columns are
	// a RETURNS TABLE definition's columns, each a name and a type's stored spelling.
	Set     bool
	Columns []funcParam
	// Window marks a window function (CREATE FUNCTION … WINDOW, host_window.go), bound to a window
	// kernel.
	Window bool
	// Kernel is the kernel's name: "int64_add" for one of jed's, "myapp.status_label" for a host's.
	Kernel string
	// Version is the kernel's version when the definition was created (D5): a host kernel registered
	// at another version leaves the function uncallable.
	Version uint32
}

// identity is the definition's argument types, comma-separated: with the name, what makes it
// unique (PostgreSQL's identity arguments).
func (d *funcDef) identity() string {
	parts := make([]string, len(d.Params))
	for i, p := range d.Params {
		parts[i] = p.Type
	}
	return strings.Join(parts, ",")
}

// key is the definition's catalog key: name(identity).
func (d *funcDef) key() string { return d.Name + "(" + d.identity() + ")" }

// display is the definition as messages name it: name(type, type).
func (d *funcDef) display() string {
	parts := make([]string, len(d.Params))
	for i, p := range d.Params {
		parts[i] = p.Type
	}
	return d.Name + "(" + strings.Join(parts, ", ") + ")"
}

// arguments is the parameter list as CREATE FUNCTION writes it: [VARIADIC] [name] type
// [DEFAULT expr], comma-separated.
func (d *funcDef) arguments() string {
	parts := make([]string, len(d.Params))
	for i, p := range d.Params {
		var b strings.Builder
		if p.Variadic {
			b.WriteString("VARIADIC ")
		}
		if p.Name != "" {
			b.WriteString(p.Name)
			b.WriteByte(' ')
		}
		b.WriteString(p.Type)
		if p.Default != nil {
			b.WriteString(" DEFAULT ")
			b.WriteString(p.Default.Text)
		}
		parts[i] = b.String()
	}
	return strings.Join(parts, ", ")
}

// returns is the result as CREATE FUNCTION writes it after RETURNS: the type, SETOF the type, or
// TABLE(name type, …).
func (d *funcDef) returns() string {
	switch {
	case d.Columns != nil:
		parts := make([]string, len(d.Columns))
		for i, c := range d.Columns {
			parts[i] = c.Name + " " + c.Type
		}
		return "TABLE(" + strings.Join(parts, ", ") + ")"
	case d.Set:
		return "SETOF " + d.Result
	}
	return d.Result
}

// returnType is PostgreSQL's prorettype of the definition, which OR REPLACE keeps: the result type
// (the type a set is of), a one-column TABLE's column type, or "record" for a wider TABLE.
func (d *funcDef) returnType() string {
	switch {
	case len(d.Columns) == 1:
		return d.Columns[0].Type
	case d.Columns != nil:
		return "record"
	}
	return d.Result
}

// createStatement is a CREATE FUNCTION statement that recreates the definition (jed_functions'
// definition column, introspection.md §5.6).
func (d *funcDef) createStatement() string {
	window := ""
	if d.Window {
		window = " WINDOW"
	}
	return "CREATE FUNCTION " + d.Name + "(" + d.arguments() + ") RETURNS " + d.returns() +
		" LANGUAGE internal" + window + " AS '" + strings.ReplaceAll(d.Kernel, "'", "''") + "'"
}

// kind is the definition's kind (D10): set-returning, a window function, or scalar.
func (d *funcDef) kind() funcKind {
	switch {
	case d.Set:
		return funcKindSetReturning
	case d.Window:
		return funcKindWindow
	}
	return funcKindScalar
}

// funcDefKey is the catalog key of a definition of name over types.
func funcDefKey(name string, types []string) string {
	return name + "(" + strings.Join(types, ",") + ")"
}

// putFunction adds or replaces a function definition.
func (s *snapshot) putFunction(d *funcDef) {
	s.bumpCatGen()
	if s.functions == nil {
		s.functions = map[string]*funcDef{}
	}
	s.functions[d.key()] = d
}

// removeFunction removes the function definition of key.
func (s *snapshot) removeFunction(key string) {
	s.bumpCatGen()
	delete(s.functions, key)
}

// functionsSorted is every function definition in ascending key byte order (CLAUDE.md §8).
func (s *snapshot) functionsSorted() []*funcDef {
	keys := make([]string, 0, len(s.functions))
	for k := range s.functions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*funcDef, len(keys))
	for i, k := range keys {
		out[i] = s.functions[k]
	}
	return out
}

// functionsNamed is the definitions of name, in key order.
func (s *snapshot) functionsNamed(name string) []*funcDef {
	var out []*funcDef
	for _, d := range s.functionsSorted() {
		if d.Name == name {
			out = append(out, d)
		}
	}
	return out
}

// ---- types --------------------------------------------------------------------------------------

// funcBoundType is one type of a definition's signature, resolved against the database.
type funcBoundType struct {
	// text is the stored spelling (funcParam.Type).
	text string
	// pseudo marks a polymorphic pseudo-type or "any", poly its slot kind.
	pseudo bool
	poly   hostSlotKind
	// rt is a concrete type (a domain's erased base).
	rt resolvedType
	// domain is the domain the type names (or, with domainArray, the element domain of the array it
	// names), or "".
	domain      string
	domainArray bool
	// table is the table whose row type the type names (D12 item 1: a table's row type is a
	// composite of its columns), or "".
	table string
	// dt is the concrete type's declaration (a domain's base), for reading a value of it from text.
	dt dataType
	// set marks a set-returning definition's result (host_srf.go): of the type above (SETOF t), of
	// record (SETOF record; record), or of the named columns (RETURNS TABLE; columns, colNames).
	set      bool
	record   bool
	columns  []funcBoundType
	colNames []string
}

// class is the layout class of a concrete scalar or host type.
func (t funcBoundType) class() (layoutClass, bool) {
	if t.pseudo {
		return 0, false
	}
	if t.rt.kind == rtHost && t.rt.host != nil {
		return t.rt.host.class(), true
	}
	if st, ok := resolvedToScalar(t.rt); ok {
		if row, ok := st.layout(); ok {
			return row.class, true
		}
	}
	return 0, false
}

// slot is the type as a host signature slot: a pseudo-type's slot, one scalar or host type, or a
// container or database type (exact, matched by resolvedTypeEqual).
func (t funcBoundType) slot() hostSlot {
	if t.pseudo {
		return hostSlot{kind: t.poly}
	}
	if sig, ok := sigOfResolved(t.rt); ok {
		return hostSlot{kind: slotExact, sig: sig}
	}
	rt := t.rt
	return hostSlot{kind: slotExact, ctype: &rt}
}

// funcTypeSpelling is the stored spelling of a declared type: the canonical name of a built-in
// type, a database type's own name, or a pseudo-type's; arrays take one [] whatever their declared
// dimensions, as PostgreSQL's do. A modifier is dropped, as PostgreSQL drops it from a signature.
// An unknown name is 42704.
func (s *snapshot) funcTypeSpelling(name string, array bool) (string, error) {
	for {
		b, ok := cutArraySuffix(name)
		if !ok {
			break
		}
		name, array = b, true
	}
	if name == "any" || isPolymorphicTypeName(name) {
		if array {
			return "", newError(UndefinedObject, fmt.Sprintf("type %s[] does not exist", name))
		}
		return name, nil
	}
	suffix := ""
	if array {
		suffix = "[]"
	}
	if s.domains[name] != nil {
		return name + suffix, nil
	}
	if st, ok := scalarTypeFromName(name); ok {
		return rtName(resolvedTypeOf(st)) + suffix, nil
	}
	if e := scalarlessBuiltinNamed(name); e != nil {
		return e.name + suffix, nil
	}
	if _, ok := rangeByName(name); ok {
		return name + suffix, nil
	}
	if _, ok := s.userType(name); ok {
		return name + suffix, nil
	}
	if _, ok := s.table(name); ok {
		// A table's row type (D12 item 1), a composite of the table's columns.
		if array {
			return "", newError(FeatureNotSupported, "an array of table "+name+"'s row type in a function signature is not supported")
		}
		return name, nil
	}
	return "", newError(UndefinedObject, fmt.Sprintf("type %s does not exist", name))
}

// tableRowType is the row type of table t: an anonymous record of its columns, by name and type,
// as a whole-row reference of t is typed (composite.md §10.4).
func tableRowType(t *catTable) dataType {
	fields := make([]recordField, len(t.Columns))
	for i, c := range t.Columns {
		fields[i] = recordField{Name: c.Name, Type: c.Type}
	}
	return recordT(fields)
}

// funcType resolves a stored spelling against the database (42704 for a type that no longer
// exists).
func (s *snapshot) funcType(text string) (funcBoundType, error) {
	out := funcBoundType{text: text}
	if text == "any" {
		out.pseudo, out.poly = true, slotAny
		return out, nil
	}
	if k, ok := polymorphicSlotKind(text); ok {
		out.pseudo, out.poly = true, k
		return out, nil
	}
	base, array := cutArraySuffix(text)
	missing := newError(UndefinedObject, fmt.Sprintf("type %s does not exist", base))
	var dt dataType
	if d := s.domains[base]; d != nil {
		out.domain, out.domainArray = base, array
		dt = d.Type
	} else if bt, ok := builtinTypeNamed(base); ok {
		dt = bt
	} else if r, ok := rangeByName(base); ok {
		dt = rangeT(scalarT(elementScalar(r)))
	} else if ut, ok := s.userType(base); ok {
		dt = ut
	} else if t, ok := s.table(base); ok && !array {
		out.table = base
		dt = tableRowType(t)
	} else {
		return out, missing
	}
	if array {
		dt = arrayT(dt)
	}
	out.dt = dt
	out.rt = resolvedTypeOfCol(dt, s)
	return out, nil
}

// ---- binding a definition to its kernel ---------------------------------------------------------

// funcKernel is the kernel a definition names: one of jed's engine kernels or a registered host
// kernel. Both nil when the environment has none of the name.
type funcKernel struct {
	engine *engineKernelRow
	host   *kernelEntry
}

// lookupKernel finds kernel name: an unqualified name is jed's (kernels.toml, a kernel offered to a
// registration), a qualified one a host's (RegisterKernel).
func lookupKernel(reg *hostRegistry, name string) funcKernel {
	if kernelComponent(name) == "" {
		// An aggregate kernel is no function's (PostgreSQL has no internal function of an
		// aggregate's name): a definition naming one finds no function.
		if k, ok := engineKernelNamed(name); ok && k.host && !k.aggregate {
			return funcKernel{engine: k}
		}
		return funcKernel{}
	}
	return funcKernel{host: reg.kernel(name)}
}

// version is the kernel's version (an engine kernel's is 0).
func (k funcKernel) version() uint32 {
	if k.host != nil {
		return k.host.version
	}
	return 0
}

// facts are the kernel's facts.
func (k funcKernel) facts() (vol Volatility, strict, traps, preserves bool, cost int64) {
	if k.engine != nil {
		return k.engine.volatility, k.engine.strict, k.engine.traps, k.engine.preservesEquality, k.engine.cost
	}
	h := k.host
	return h.volatility, h.strict, h.traps, h.preservesEquality, h.cost
}

// checkContract checks a definition's bound types against the kernel's contract (22023); window
// is the definition's WINDOW.
func (k funcKernel) checkContract(name string, args []funcBoundType, result funcBoundType, window bool) error {
	kname := ""
	if k.engine != nil {
		kname = k.engine.name
	} else {
		kname = k.host.name
	}
	fail := func(format string, a ...any) error {
		return newError(InvalidParameterValue, fmt.Sprintf("function %s: kernel %s ", name, kname)+fmt.Sprintf(format, a...))
	}
	// A set-returning definition binds a set-returning kernel, and only it (host_srf.go).
	kset := k.host != nil && k.host.setKernel != nil
	if result.set != kset {
		if kset {
			return fail("returns a set: the definition is RETURNS SETOF or RETURNS TABLE")
		}
		return fail("does not return a set")
	}
	// A window definition binds a window kernel, and only it (host_window.go).
	if kwin := k.host != nil && k.host.windowKernel != nil; window != kwin {
		if kwin {
			return fail("is a window kernel: the definition is WINDOW")
		}
		return fail("is not a window kernel")
	}
	if k.engine != nil {
		if len(args) != len(k.engine.args) {
			return fail("takes %d arguments, not %d", len(k.engine.args), len(args))
		}
		sigOf := func(t funcBoundType) (hostSigType, bool) {
			if t.pseudo {
				return hostSigType{}, false
			}
			return sigOfResolved(t.rt)
		}
		for i, t := range args {
			sig, ok := sigOf(t)
			if !ok || !k.engine.args[i].admits(sig) {
				return fail("does not accept %s as argument %d (it takes %s)", t.text, i+1, k.engine.args[i].describe())
			}
		}
		sig, ok := sigOf(result)
		if !ok || !k.engine.result.admits(sig) {
			return fail("does not return %s (it returns %s)", result.text, k.engine.result.describe())
		}
		return nil
	}
	if len(args) != len(k.host.args) {
		return fail("takes %d arguments, not %d", len(k.host.args), len(args))
	}
	for i, t := range args {
		if !k.host.args[i].admits(t) {
			return fail("does not accept %s as argument %d (it takes %s)", t.text, i+1, k.host.args[i].describe())
		}
	}
	if result.set {
		return k.checkSetResult(result, fail)
	}
	if !k.host.result.admits(result) {
		return fail("does not return %s (it returns %s)", result.text, k.host.result.describe())
	}
	return nil
}

// checkSetResult checks a set-returning definition's output against its kernel's: SETOF t a type the
// kernel's result admits, SETOF record a record kernel, TABLE(…) a composite kernel result with
// exactly those column names and types.
func (k funcKernel) checkSetResult(result funcBoundType, fail func(string, ...any) error) error {
	h := k.host
	kernelSays := func() string {
		if h.setRecord {
			return "SETOF record"
		}
		if h.result.kind == kernelSlotComposite {
			parts := make([]string, len(h.result.fields))
			for i, f := range h.result.fields {
				parts[i] = f.name + " " + f.slot.name()
			}
			return "TABLE(" + strings.Join(parts, ", ") + ")"
		}
		return "SETOF " + h.result.describe()
	}
	switch result.setForm() {
	case hostSetRecord:
		if h.setRecord {
			return nil
		}
		return fail("does not return SETOF record (it returns %s)", kernelSays())
	case hostSetTable:
		ok := !h.setRecord && h.result.kind == kernelSlotComposite && len(h.result.fields) == len(result.columns)
		for i := 0; ok && i < len(result.columns); i++ {
			c := result.columns[i]
			ok = !c.pseudo && h.result.fields[i].name == result.colNames[i] && resolvedTypeEqual(c.rt, slotType(h.result.fields[i].slot))
		}
		if !ok {
			parts := make([]string, len(result.columns))
			for i, c := range result.columns {
				parts[i] = result.colNames[i] + " " + c.text
			}
			return fail("does not return TABLE(%s) (it returns %s)", strings.Join(parts, ", "), kernelSays())
		}
		return nil
	}
	if h.setRecord || h.result.kind == kernelSlotComposite || !h.result.admits(result) {
		return fail("does not return SETOF %s (it returns %s)", result.text, kernelSays())
	}
	return nil
}

// boundSignature resolves a definition's types: its arguments' and its result's.
func (s *snapshot) boundSignature(d *funcDef) ([]funcBoundType, funcBoundType, error) {
	args := make([]funcBoundType, len(d.Params))
	for i, p := range d.Params {
		t, err := s.funcType(p.Type)
		if err != nil {
			return nil, funcBoundType{}, err
		}
		args[i] = t
	}
	if d.Columns != nil {
		res := funcBoundType{set: true}
		for _, c := range d.Columns {
			t, err := s.funcType(c.Type)
			if err != nil {
				return nil, funcBoundType{}, err
			}
			res.columns = append(res.columns, t)
			res.colNames = append(res.colNames, c.Name)
		}
		return args, res, nil
	}
	if d.Set && d.Result == "record" {
		return args, funcBoundType{text: "record", set: true, record: true}, nil
	}
	res, err := s.funcType(d.Result)
	res.set = d.Set
	return args, res, err
}

// setForm is a set-returning result's output shape.
func (t funcBoundType) setForm() hostSetForm {
	switch {
	case t.columns != nil:
		return hostSetTable
	case t.record:
		return hostSetRecord
	}
	return hostSetOf
}

// row is a RETURNS TABLE result's columns as an anonymous composite.
func (t funcBoundType) row() *resolvedType {
	comp := &compositeRType{fields: make([]compositeRField, len(t.columns))}
	for i, c := range t.columns {
		comp.fields[i] = compositeRField{name: t.colNames[i], ty: c.rt}
	}
	return &resolvedType{kind: rtComposite, comp: comp}
}

// funcEntryOf builds the host registry entry of definition d over its bound types and kernel k
// (nil-kernel when unavailable, with reason). It fails (42P13, 22023) for a signature the
// registry's call machinery cannot take, which CREATE FUNCTION reports.
func funcEntryOf(reg *hostRegistry, d *funcDef, args []funcBoundType, result funcBoundType, k funcKernel, reason string) (hostFuncEntry, error) {
	slots := make([]hostSlot, len(args))
	generic := false
	for i, t := range args {
		slots[i] = t.slot()
		generic = generic || !slots[i].concreteScalar()
	}
	var rule hostResultRule
	if result.set && result.setForm() != hostSetOf {
		// No one result type (host_srf.go).
		rule = hostResultRule{kind: resultFixed, fixed: hostSlot{kind: slotExact, sig: noSig}}
	} else if result.pseudo {
		b := &EnvironmentBuilder{types: reg.types}
		r, err := b.parseHostResult(d.Name, result.text, slots)
		if err != nil {
			return hostFuncEntry{}, err
		}
		rule = r
	} else {
		rule = hostResultRule{kind: resultFixed, fixed: result.slot()}
	}
	generic = generic || rule.kind != resultFixed || !rule.fixed.concreteScalar()
	entry := hostFuncEntry{name: d.Name, def: d}
	if result.set {
		entry.set = &hostSetInfo{form: result.setForm(), rows: defaultSRFRows}
		if entry.set.form == hostSetTable {
			entry.set.row = result.row()
		}
	}
	if d.Window {
		entry.window = &hostWindowInfo{}
	}
	entry.argTypes = make([]hostSigType, len(slots))
	for i, sl := range slots {
		if sl.concreteScalar() {
			entry.argTypes[i] = sl.sig
		} else {
			entry.argTypes[i] = noSig
		}
	}
	entry.result = noSig
	if rule.kind == resultFixed && rule.fixed.concreteScalar() {
		entry.result = rule.fixed.sig
	}
	if generic {
		entry.slots, entry.rule = slots, rule
	}
	switch {
	case reason != "":
		entry.unavailable = reason
		entry.volatility, entry.traps, entry.cost = VolatilityVolatile, true, 1
		msg := "function " + d.display() + " cannot be called: " + reason
		entry.kernel = func(*HostContext, []Value) (Value, error) {
			return Value{}, newError(CollationVersionMismatch, msg)
		}
		if entry.set != nil {
			entry.kernel = nil
			entry.set.kernel = func(*HostContext, []Value) (HostRows, error) {
				return nil, newError(CollationVersionMismatch, msg)
			}
		}
		if entry.window != nil {
			entry.kernel = nil
			entry.window.kernel = func(*HostContext, *HostWindow) (Value, error) {
				return Value{}, newError(CollationVersionMismatch, msg)
			}
		}
	case k.engine != nil:
		if generic {
			return hostFuncEntry{}, newError(InvalidParameterValue, "function "+d.Name+": an engine kernel takes concrete scalar argument and result types")
		}
		entry.volatility, entry.strict, entry.traps, entry.preservesEquality, entry.cost = k.facts()
		entry.keepsInputs = k.engine.keepsInputs
		entry.ekernel = k.engine
	default:
		h := k.host
		entry.volatility, entry.strict, entry.traps, entry.preservesEquality, entry.cost = k.facts()
		entry.keepsInputs = h.keepsInputs
		entry.perByte, entry.prepare = h.perByte, h.prepare
		entry.kernel, entry.batchKernel, entry.laneKernel = h.kernel, h.batchKernel, h.laneKernel
		if entry.set != nil {
			entry.set.kernel, entry.set.rows = h.setKernel, h.rows
		}
		if entry.window != nil {
			entry.window.kernel, entry.window.frameSensitive = h.windowKernel, h.frameSensitive
		}
		comp := h.component
		entry.componentID, entry.semanticVersion = &comp, h.version
		if h.laneKernel != nil {
			if generic {
				return hostFuncEntry{}, newError(InvalidParameterValue, "function "+d.Name+": kernel "+h.name+" is a lane kernel, which takes concrete scalar argument and result types")
			}
			la, lr, err := resolveLaneForms(d.Name, entry.argTypes, entry.result)
			if err != nil {
				return hostFuncEntry{}, err
			}
			entry.laneArgs, entry.laneResult = la, lr
		}
	}
	// The call notation: parameter names, VARIADIC, and the defaults, whose count the call forms
	// read (defaults holds placeholders; defaultExprs the expressions a call inserts).
	hf := &HostFunction{name: d.Name}
	named := false
	for _, p := range d.Params {
		named = named || p.Name != ""
	}
	if named {
		hf.paramNames = make([]string, len(d.Params))
		for i, p := range d.Params {
			hf.paramNames[i] = p.Name
		}
	}
	hf.variadic = len(d.Params) > 0 && d.Params[len(d.Params)-1].Variadic
	if err := resolveCallNotation(hf, &entry); err != nil {
		return hostFuncEntry{}, err
	}
	first := -1
	for i, p := range d.Params {
		if p.Default != nil && first < 0 {
			first = i
		}
	}
	if first >= 0 {
		for i := first; i < len(d.Params); i++ {
			entry.defaults = append(entry.defaults, Value{})
			entry.defaultExprs = append(entry.defaultExprs, d.Params[i].Default)
		}
	}
	entry.static = entry.staticCallInfo()
	return entry, nil
}

// bindFuncDef is definition d's registry entry in database s: bound to its kernel, or unavailable
// (a call fails with XX002) when the environment lacks the kernel or registers another version. ok
// is false when its types no longer resolve.
func (s *snapshot) bindFuncDef(reg *hostRegistry, d *funcDef) (hostFuncEntry, bool) {
	args, result, err := s.boundSignature(d)
	if err != nil {
		return hostFuncEntry{}, false
	}
	k := lookupKernel(reg, d.Kernel)
	reason := ""
	switch {
	case k.engine == nil && k.host == nil:
		reason = "kernel " + d.Kernel + " is not registered"
	case k.version() != d.Version:
		reason = fmt.Sprintf("the database was written with kernel %s version %d, but version %d is registered", d.Kernel, d.Version, k.version())
	case k.checkContract(d.Name, args, result, d.Window) != nil:
		reason = "the registered kernel " + d.Kernel + " no longer accepts its signature"
	}
	entry, err := funcEntryOf(reg, d, args, result, k, reason)
	if err != nil && reason == "" {
		entry, err = funcEntryOf(reg, d, args, result, k, err.Error())
	}
	return entry, err == nil
}

// funcRegCache is a snapshot's view of the host registry with its definitions, built for one
// catalog generation.
type funcRegCache struct {
	base *hostRegistry
	gen  uint64
	reg  *hostRegistry
}

// funcRegistry is the database's view of the host registry base: base itself when it has no
// definitions, else base's preloaded functions followed by its function definitions in key order
// (ids from base.fileBase), then its operator, aggregate and cast definitions bound after the
// preloaded ones (bindDefinitions), built once per catalog generation.
func (s *snapshot) funcRegistry(base *hostRegistry) *hostRegistry {
	if s == nil || base == nil || !s.hasDefinitions() {
		return base
	}
	if c := s.fnReg.Load(); c != nil && c.base == base && c.gen == s.catGen {
		return c.reg
	}
	r := *base
	r.functions = make([]hostFuncEntry, base.fileBase, base.fileBase+len(s.functions))
	copy(r.functions, base.functions[:base.fileBase])
	for _, d := range s.functionsSorted() {
		if e, ok := s.bindFuncDef(base, d); ok {
			r.functions = append(r.functions, e)
		}
	}
	// The operators, aggregates and casts follow, bound to the functions above (opdef.go), which
	// they find through the name indexes.
	r.indexNames()
	s.bindDefinitions(&r)
	r.indexNames()
	s.fnReg.Store(&funcRegCache{base: base, gen: s.catGen, reg: &r})
	return &r
}

// fnRegHolder holds a snapshot's funcRegCache; never copied by clone.
type fnRegHolder = atomic.Pointer[funcRegCache]

// coerceDomainArgs wraps each argument out[p] of a definition's domain-typed parameter p in the
// coercion to that domain (or, for an array of a domain, to each element's domain): the argument is
// converted to the domain's base, and the domain's NOT NULL and CHECKs applied, as PostgreSQL's
// coercion of a function argument to a domain parameter does (a literal 0 into posint is 23514).
// A domain-typed result is not checked: PostgreSQL does not check what an internal function
// returns (ExecInterpExpr's function call has no domain step). A nil out[p] is skipped.
func coerceDomainArgs(s *scope, fn *hostFuncEntry, out []*rExpr, params *paramTypes) error {
	if fn.def == nil {
		return nil
	}
	snap := s.catalog.readSnap()
	for p, a := range out {
		if a == nil || p >= len(fn.def.Params) {
			continue
		}
		base, array := cutArraySuffix(fn.def.Params[p].Type)
		d := snap.domains[base]
		if d == nil {
			continue
		}
		du := domainUse{Name: base, Element: array}
		plan, err := s.catalog.domainPlanFor(dataType{}, &du, params)
		if err != nil {
			return err
		}
		ty := d.Type
		tm := typmod{Decimal: d.Decimal, VarcharLen: d.VarcharLen, Temporal: d.Temporal, Host: hostTypmodOf(d.Type)}
		if array {
			ty = arrayT(d.Type)
		}
		ct := resolveColType(ty, snap.types, snap.enums)
		out[p] = &rExpr{kind: reDomainCoerce, operand: a, domPlan: plan, assignTy: &ct, assignTm: tm, result: a.result}
	}
	return nil
}

// fileDefCall reports whether call node n calls a function definition of the database (whose
// persisted uses name the definition, never record a host dependency).
func (n *rExpr) fileDefCall() bool {
	if n.hostFn != nil && n.hostFn.def != nil {
		return true
	}
	return n.kreg != nil && n.kreg.def
}

// hostEntry is host call node e's function: the entry the node was built from, else reg's id.
func (e *rExpr) hostEntry(reg *hostRegistry) *hostFuncEntry {
	if e.hostFn != nil {
		return e.hostFn
	}
	return reg.function(e.index)
}

// isFileTier reports whether function id of reg is a database's definition, not a preloaded
// function (D1's tiers).
func (r *hostRegistry) isFileTier(id int) bool { return r != nil && id >= r.fileBase }
