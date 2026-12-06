package jed

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Host types, host casts, host operators and host GiST opclasses (spec/design/host-types.md).
//
// A host type is a name plus a text input and a text output. Its value is a CANONICAL BODY — the
// byte string the input produces — and equality and order are the body's bytes (host-types.md §1),
// so the engine never calls host code to compare, hash or key a value. On disk the body is a bytea
// for every byte rule (§8); only the type descriptor (code 25) is new. A host value carries its
// registered type, so it renders itself (Value.String) through the type's output.

// HostTypeInput parses a host type's text form into its canonical body. It must be a pure function
// of text. A returned *EngineError is raised as is; any other error is raised as SQLSTATE 22P02
// (invalid input syntax for type NAME).
type HostTypeInput func(text string) ([]byte, error)

// HostTypeOutput renders a host type's canonical body as text. It must be a pure function of body.
type HostTypeOutput func(body []byte) string

// HostType describes a scalar type written in Go that SQL can store, compare, index and cast.
// Create one with [NewHostType] and register it with [EnvironmentBuilder.RegisterType] before the
// functions, casts and operators that name it.
//
// A host type's values are byte strings (bodies) its input produces. Two values are equal when
// their bodies are equal, and they sort by their bodies' bytes, so design the body to sort the way
// the type should. The database records the type's name, component identity and version wherever
// it stores the type; a database whose recorded identity no longer matches the registered type
// treats the type as unavailable (SQLSTATE XX002 for statements that touch it).
type HostType struct {
	name        string
	componentID string
	version     uint32
	input       HostTypeInput
	output      HostTypeOutput
	// valueID is the interned id of the name-only entry a value built by Value carries, resolved
	// once here so building a value takes no lock and looks nothing up (host-types.md §3 "Building a
	// value").
	valueID int64
}

// NewHostType returns a host type named name (a lowercase SQL identifier) with the given component
// identity — a stable string naming the implementation, such as "com.example/inet" — and text
// input and output. Its version starts at 0.
func NewHostType(name, componentID string, input HostTypeInput, output HostTypeOutput) *HostType {
	return &HostType{name: name, componentID: componentID, input: input, output: output, valueID: nameOnlyHostType(name).internID()}
}

// Value builds a value of this type with the given canonical body, to return from a host function
// or bind as a parameter. It builds the same value as [HostValue] with the type's name, but resolves
// nothing per call, so a kernel that returns many values should build them this way. The body is
// taken as canonical: it is not run through the type's input.
func (t *HostType) Value(body []byte) Value {
	return Value{kind: ValHost, num: t.valueID, ref: string(body)}
}

// WithVersion sets the type's version (default 0) and returns t. Increase it whenever a change to
// the body format or its byte order would make stored values or index entries wrong.
func (t *HostType) WithVersion(v uint32) *HostType { t.version = v; return t }

// HostGistOperator is one operator a [HostGistOpclass] accelerates: a host operator registered
// with this symbol, the opclass's type on the left, and Right on the right.
type HostGistOperator struct {
	Symbol string
	Right  string
}

// HostGistOpclass is a GiST operator class for a host type (spec/design/host-types.md §7). The
// index stores a bound for every row (LeafKey of its body) and, for every subtree, a bound covering
// its rows (Union). A query `col SYMBOL q` descends only into subtrees whose bound is Consistent
// with q, and every row found is rechecked by evaluating the operator.
type HostGistOpclass struct {
	// Name is the opclass name, accepted after the column in CREATE INDEX … USING gist (col name).
	Name string
	// Operators lists the operators the index can accelerate.
	Operators []HostGistOperator
	// LeafKey returns the bound of one value. nil means the body itself.
	LeafKey func(body []byte) []byte
	// Union returns a bound covering both bounds.
	Union func(a, b []byte) []byte
	// Consistent reports whether a row whose value lies under bound could satisfy
	// `value SYMBOL query`. It may answer true too often (the row is rechecked), never false
	// wrongly.
	Consistent func(bound []byte, symbol string, query Value) bool
}

// CastContext says where a registered host cast applies (spec/design/host-types.md §5.2).
type CastContext int

const (
	// CastExplicit applies only to CAST(x AS T) and x::T.
	CastExplicit CastContext = iota
	// CastAssignment also applies when storing into a column, field or domain of the target type.
	CastAssignment
	// CastImplicit also reconciles comparison operands and host function and operator arguments.
	CastImplicit
)

// hostTypeEntry is a registered host type, or a placeholder for a persisted identity the
// environment does not provide (unavailable non-empty).
type hostTypeEntry struct {
	name        string
	componentID string
	version     uint32
	input       HostTypeInput
	output      HostTypeOutput
	gist        *hostGistEntry
	// unavailable is the reason the type cannot be used ("" for a registered type).
	unavailable string
	// nameOnly marks the shared entry of a value built by name alone (HostValue), not yet bound.
	nameOnly bool
	// id is the interned id a Value carries (0 until first used; internID).
	id atomic.Int64
}

// clone copies an entry's registration (not its interned id).
func (e *hostTypeEntry) clone() *hostTypeEntry {
	return &hostTypeEntry{
		name: e.name, componentID: e.componentID, version: e.version, input: e.input,
		output: e.output, gist: e.gist, unavailable: e.unavailable, nameOnly: e.nameOnly,
	}
}

// hostGistEntry is a resolved host GiST opclass.
type hostGistEntry struct {
	name       string
	ops        []hostGistOp
	leafKey    func(body []byte) []byte
	union      func(a, b []byte) []byte
	consistent func(bound []byte, symbol string, query Value) bool
}

// hostGistOp is one (symbol, right type) pair a host opclass accelerates.
type hostGistOp struct {
	symbol string
	right  hostSigType
}

// accelerates reports whether the opclass serves `col symbol right`.
func (g *hostGistEntry) accelerates(symbol string, right hostSigType) bool {
	if g == nil {
		return false
	}
	for _, op := range g.ops {
		if op.symbol == symbol && op.right.equal(right) {
			return true
		}
	}
	return false
}

// leaf is the bound of one stored body.
func (g *hostGistEntry) leaf(body []byte) []byte {
	if g.leafKey == nil {
		return append([]byte(nil), body...)
	}
	return g.leafKey(body)
}

// hostSigType is one declared type of a host function, cast or operator: a built-in scalar, or a
// host type (host != nil).
type hostSigType struct {
	scalar scalarType
	host   *hostTypeEntry
}

func scalarSig(s scalarType) hostSigType   { return hostSigType{scalar: s} }
func hostSig(e *hostTypeEntry) hostSigType { return hostSigType{scalar: scalarNone, host: e} }
func (t hostSigType) isHost() bool         { return t.host != nil }
func (t hostSigType) equal(o hostSigType) bool {
	if t.host != nil || o.host != nil {
		return t.host != nil && o.host != nil && t.host.name == o.host.name
	}
	return t.scalar == o.scalar
}

// CanonicalName is the type's name for messages and EXPLAIN.
func (t hostSigType) CanonicalName() string {
	if t.host != nil {
		return t.host.name
	}
	return t.scalar.CanonicalName()
}

// resolved is the type as a resolved expression type.
func (t hostSigType) resolved() resolvedType {
	if t.host != nil {
		return resolvedType{kind: rtHost, host: t.host}
	}
	return resolvedTypeOf(t.scalar)
}

// colType is the type as a storage type.
func (t hostSigType) colType() colType {
	if t.host != nil {
		return hostColType(t.host)
	}
	return scalarColType(t.scalar)
}

// dataType is the type as a catalog type.
func (t hostSigType) dataType() dataType {
	if t.host != nil {
		return hostT(t.host)
	}
	return scalarT(t.scalar)
}

func sameSig(a, b []hostSigType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].equal(b[i]) {
			return false
		}
	}
	return true
}

// sigOfResolved maps a resolved type to a host signature type; ok=false for a container, NULL or
// any type no host signature can name.
func sigOfResolved(t resolvedType) (hostSigType, bool) {
	if t.kind == rtHost {
		return hostSig(t.host), true
	}
	st, ok := resolvedToScalar(t)
	if !ok {
		return hostSigType{}, false
	}
	return scalarSig(st), true
}

// hostTypeRef is a persisted reference to a host type: its identity as the file records it
// (host-types.md §8), bound to the environment's entry (or an unavailable placeholder) when the
// catalog is loaded or the type is named in DDL.
type hostTypeRef struct {
	Name        string
	ComponentID string
	Version     uint32
	entry       *hostTypeEntry
}

// hostT builds a host Type from a registered entry.
func hostT(e *hostTypeEntry) dataType {
	return dataType{Host: &hostTypeRef{Name: e.name, ComponentID: e.componentID, Version: e.version, entry: e}, Scalar: scalarNone}
}

// hostColType is a host type's storage type: a bytea for every byte rule (host-types.md §8), with
// the entry the codec wraps decoded bodies in.
func hostColType(e *hostTypeEntry) colType {
	return colType{Scalar: scalarBytea, Host: e, Name: e.name}
}

// IsHost reports whether this is a host type.
func (t dataType) IsHost() bool { return t.Host != nil }

// hostEntry returns the bound entry of a host type ref (nil for a non-host type).
func (t dataType) hostEntry() *hostTypeEntry {
	if t.Host == nil {
		return nil
	}
	return t.Host.entry
}

// unavailableHost returns the first unavailable host type this type is or contains (an array
// element, a composite field, transitively), or nil. comp looks up a composite by name.
func (t dataType) unavailableHost(comp func(string) *compositeType) *hostTypeEntry {
	switch {
	case t.Host != nil:
		if t.Host.entry == nil || t.Host.entry.unavailable != "" {
			if t.Host.entry == nil {
				return &hostTypeEntry{name: t.Host.Name, unavailable: "it is not registered"}
			}
			return t.Host.entry
		}
	case t.Array != nil:
		return t.Array.unavailableHost(comp)
	case t.Comp != nil && comp != nil:
		if ct := comp(t.Comp.Name); ct != nil {
			for _, f := range ct.Fields {
				if e := f.Type.unavailableHost(comp); e != nil {
					return e
				}
			}
		}
	}
	return nil
}

// unavailableErr is the XX002 a statement touching an unavailable host type raises
// (host-types.md §9).
func (e *hostTypeEntry) unavailableErr() error {
	return newError(CollationVersionMismatch, fmt.Sprintf("type %q is not available: %s", e.name, e.unavailable))
}

// ---- values ----------------------------------------------------------------------------------

// A ValHost value holds its canonical body in ref (a string, as a bytea's bytes are, so every byte
// path — the codec, keys, comparison, hashing — treats it as a bytea) and its type's interned id
// in num (hostTypeByID). A value a host built with HostValue carries a name-only entry until the
// engine binds it to the declared type (bindHost).

// hostTypeTable interns host type entries so a Value can carry its type in its integer word.
var hostTypeTable struct {
	mu       sync.Mutex
	entries  atomic.Pointer[[]*hostTypeEntry]
	nameOnly map[string]*hostTypeEntry
}

// internID returns e's interned id, assigning one on first use.
func (e *hostTypeEntry) internID() int64 {
	if id := e.id.Load(); id != 0 {
		return id
	}
	hostTypeTable.mu.Lock()
	defer hostTypeTable.mu.Unlock()
	if id := e.id.Load(); id != 0 {
		return id
	}
	var cur []*hostTypeEntry
	if p := hostTypeTable.entries.Load(); p != nil {
		cur = *p
	}
	next := make([]*hostTypeEntry, len(cur), len(cur)+1)
	copy(next, cur)
	next = append(next, e)
	hostTypeTable.entries.Store(&next)
	id := int64(len(next)) // ids start at 1
	e.id.Store(id)
	return id
}

// hostTypeByID is the entry an interned id names.
func hostTypeByID(id int64) *hostTypeEntry { return (*hostTypeTable.entries.Load())[id-1] }

// nameOnlyHostType is the shared entry of a host value built by name alone (HostValue).
func nameOnlyHostType(name string) *hostTypeEntry {
	hostTypeTable.mu.Lock()
	e := hostTypeTable.nameOnly[name]
	if e == nil {
		if hostTypeTable.nameOnly == nil {
			hostTypeTable.nameOnly = map[string]*hostTypeEntry{}
		}
		e = &hostTypeEntry{name: name, nameOnly: true}
		hostTypeTable.nameOnly[name] = e
	}
	hostTypeTable.mu.Unlock()
	return e
}

// HostValue builds a value of the host type named typeName with the given canonical body, to
// return from a host function or bind as a parameter. The body is taken as canonical: it is not run
// through the type's input.
func HostValue(typeName string, body []byte) Value {
	return hostValueOf(nameOnlyHostType(typeName), string(body))
}

// hostValueOf builds a value of a registered (or placeholder) host type from its body.
func hostValueOf(e *hostTypeEntry, body string) Value {
	return Value{kind: ValHost, num: e.internID(), ref: body}
}

// hostType returns the type entry of a ValHost value.
func (v Value) hostType() *hostTypeEntry { return hostTypeByID(v.num) }

// HostTypeName returns the type name of a host value ("" for any other kind).
func (v Value) HostTypeName() string {
	if v.kind != ValHost {
		return ""
	}
	return v.hostType().name
}

// HostBody returns the canonical body of a host value (nil for any other kind). The slice is a
// copy.
func (v Value) HostBody() []byte {
	if v.kind != ValHost {
		return nil
	}
	return []byte(v.str())
}

// hostOutput renders a host value through its type's output.
func hostOutput(v Value) string {
	e := v.hostType()
	if e.output == nil {
		// An unchecked or unavailable value is never rendered by the engine (§9); a host printing
		// its own unchecked value gets a neutral form.
		return e.name + ":\\x" + fmt.Sprintf("%x", v.str())
	}
	return e.output([]byte(v.str()))
}

// bindHost attaches a host value to the expected type entry: a value built with HostValue carries
// only a type name. A value of another type is 22000.
func bindHost(v Value, e *hostTypeEntry) (Value, error) {
	t := v.hostType()
	if t == e {
		return v, nil
	}
	if t.name != e.name {
		return Value{}, newError(DataException, fmt.Sprintf("a value of host type %s where %s was expected", t.name, e.name))
	}
	return hostValueOf(e, v.str()), nil
}

// parseHost runs a host type's input over text (the I/O cast, a literal, a text parameter): a host
// *EngineError passes through; any other error is 22P02.
func parseHost(e *hostTypeEntry, text string) (Value, error) {
	if e.unavailable != "" {
		return Value{}, e.unavailableErr()
	}
	body, err := e.input(text)
	if err != nil {
		var ee *EngineError
		if errors.As(err, &ee) {
			return Value{}, ee
		}
		return Value{}, newError(InvalidTextRepresentation, fmt.Sprintf("invalid input syntax for type %s: \"%s\"", e.name, text))
	}
	return hostValueOf(e, string(body)), nil
}

// ---- registration ----------------------------------------------------------------------------

// hostCastEntry is a registered cast (host-types.md §5.2).
type hostCastEntry struct {
	source, target hostSigType
	fn             int // the host function id
	context        CastContext
}

// hostOperatorEntry is a registered host operator (extensibility.md §4.2.2).
type hostOperatorEntry struct {
	symbol      string
	left, right hostSigType
	fn          int
}

// isHostTypeName reports whether name is a valid host type name: a lowercase identifier of at most
// 63 bytes.
func isHostTypeName(name string) bool {
	if name == "" || len(name) > 63 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// builtinTypeName reports whether name is a built-in type name or alias.
func builtinTypeName(name string) bool {
	if _, ok := scalarTypeFromName(name); ok {
		return true
	}
	switch name {
	case "record", "char", "character", "bpchar", "time", "varchar", "int4range", "int8range", "numrange",
		"tsrange", "tstzrange", "daterange", "i32range", "i64range":
		return true
	}
	return false
}

// RegisterType adds the host type t, usable from SQL by its name. It fails with SQLSTATE 42602
// for a name that is not a lowercase identifier, 42710 for a built-in type name or a host type
// already registered, and 22023 for an empty component identity or a missing input or output.
func (b *EnvironmentBuilder) RegisterType(t *HostType) error {
	if !isHostTypeName(t.name) {
		return newError(InvalidName, fmt.Sprintf("invalid host type name %q", t.name))
	}
	if builtinTypeName(t.name) || b.hostType(t.name) != nil {
		return newError(DuplicateObject, fmt.Sprintf("type %q already exists", t.name))
	}
	if t.componentID == "" {
		return newError(InvalidParameterValue, "host type "+t.name+": component identity must not be empty")
	}
	if t.input == nil || t.output == nil {
		return newError(InvalidParameterValue, "host type "+t.name+": input and output are required")
	}
	b.types = append(b.types, &hostTypeEntry{name: t.name, componentID: t.componentID, version: t.version, input: t.input, output: t.output})
	return nil
}

// RegisterGistOpclass gives the registered host type typeName a GiST operator class — its default
// one for USING gist (spec/design/host-types.md §7). Each listed operator must already be
// registered with RegisterOperator, with typeName on the left. It fails with SQLSTATE 42704 for an
// unknown type, 42710 when the type already has an opclass, 42602 for an empty name, 22023 for a
// missing Union or Consistent, and 42883 for an operator that is not registered.
func (b *EnvironmentBuilder) RegisterGistOpclass(typeName string, op *HostGistOpclass) error {
	e := b.hostType(typeName)
	if e == nil {
		return newError(UndefinedObject, fmt.Sprintf("type %q does not exist", typeName))
	}
	if e.gist != nil {
		return newError(DuplicateObject, fmt.Sprintf("type %q already has a GiST operator class", typeName))
	}
	g, err := b.resolveGist(e, op)
	if err != nil {
		return err
	}
	// The builder owns its entries; Build copies them, so an Environment built earlier never sees
	// this change.
	e.gist = g
	return nil
}

// resolveGist validates a host GiST opclass against the registered operators.
func (b *EnvironmentBuilder) resolveGist(e *hostTypeEntry, op *HostGistOpclass) (*hostGistEntry, error) {
	if op.Name == "" {
		return nil, newError(InvalidName, "host type "+e.name+": GiST opclass name must not be empty")
	}
	if op.Union == nil || op.Consistent == nil {
		return nil, newError(InvalidParameterValue, "host type "+e.name+": GiST opclass needs Union and Consistent")
	}
	g := &hostGistEntry{name: op.Name, leafKey: op.LeafKey, union: op.Union, consistent: op.Consistent}
	for _, o := range op.Operators {
		right, err := b.sigType(o.Right)
		if err != nil {
			return nil, err
		}
		found := false
		for _, ho := range b.operators {
			if ho.symbol == o.Symbol && ho.left.host == e && ho.right.equal(right) {
				found = true
				break
			}
		}
		if !found {
			return nil, newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s %s", e.name, o.Symbol, right.CanonicalName()))
		}
		g.ops = append(g.ops, hostGistOp{symbol: o.Symbol, right: right})
	}
	return g, nil
}

// hostType looks up a registered host type by name; nil if none.
func (b *EnvironmentBuilder) hostType(name string) *hostTypeEntry {
	for _, e := range b.types {
		if e.name == name {
			return e
		}
	}
	return nil
}

// sigType resolves a declared type name of a host function, cast or operator: a built-in scalar
// name or a registered host type (42704 otherwise).
func (b *EnvironmentBuilder) sigType(name string) (hostSigType, error) {
	if st, ok := scalarTypeFromName(name); ok {
		return scalarSig(st), nil
	}
	if e := b.hostType(strings.ToLower(name)); e != nil {
		return hostSig(e), nil
	}
	return hostSigType{}, newError(UndefinedObject, fmt.Sprintf("type %q does not exist", name))
}

// RegisterCast adds a cast from source to target, computed by the registered host function
// function (taking exactly source and returning target), applying in context
// (spec/design/host-types.md §5.2). At least one of the types must be a host type. A registered
// cast replaces the text input/output cast of the same pair. It fails with SQLSTATE 42704 for an
// unknown type, 0A000 when neither type is a host type, 42P17 when they are the same, 42883 when no
// such function is registered, and 42710 when the cast is already registered.
func (b *EnvironmentBuilder) RegisterCast(source, target, function string, context CastContext) error {
	src, err := b.sigType(source)
	if err != nil {
		return err
	}
	dst, err := b.sigType(target)
	if err != nil {
		return err
	}
	if !src.isHost() && !dst.isHost() {
		return newError(FeatureNotSupported, "a cast between two built-in types cannot be registered")
	}
	if src.equal(dst) {
		return newError(InvalidObjectDefinition, "source data type and target data type are the same")
	}
	fn := -1
	for i := range b.functions {
		f := &b.functions[i]
		if f.name == function && sameSig(f.argTypes, []hostSigType{src}) && f.result.equal(dst) {
			fn = i
			break
		}
	}
	if fn < 0 {
		return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) returning %s does not exist", function, src.CanonicalName(), dst.CanonicalName()))
	}
	for _, c := range b.casts {
		if c.source.equal(src) && c.target.equal(dst) {
			return newError(DuplicateObject, fmt.Sprintf("cast from type %s to type %s already exists", src.CanonicalName(), dst.CanonicalName()))
		}
	}
	b.casts = append(b.casts, hostCastEntry{source: src, target: dst, fn: fn, context: context})
	return nil
}

// RegisterOperator binds the binary operator symbol, for operands of types left and right, to the
// registered host function function taking exactly (left, right) (spec/design/extensibility.md
// §4.2.2). Built-in operators always resolve first: a host operator serves only operand types no
// built-in operator accepts. It fails with SQLSTATE 42601 for a symbol jed does not lex, 0A000 for
// a symbol that cannot be overloaded (a comparison or regular-expression operator), 42704 for an
// unknown type, 42883 when no such function is registered, and 42723 when the operator is already
// registered or a built-in operator already accepts the operand types.
func (b *EnvironmentBuilder) RegisterOperator(symbol, function, left, right string) error {
	op, ok := lexedBinaryOperator(symbol)
	if !ok {
		return newError(SyntaxError, fmt.Sprintf("%q is not an operator", symbol))
	}
	if !overloadableOperator(op) {
		return newError(FeatureNotSupported, fmt.Sprintf("operator %s cannot be overloaded", symbol))
	}
	l, err := b.sigType(left)
	if err != nil {
		return err
	}
	r, err := b.sigType(right)
	if err != nil {
		return err
	}
	fn := -1
	for i := range b.functions {
		f := &b.functions[i]
		if f.name == function && sameSig(f.argTypes, []hostSigType{l, r}) {
			fn = i
			break
		}
	}
	if fn < 0 {
		return newError(UndefinedFunction, fmt.Sprintf("function %s(%s, %s) does not exist", function, l.CanonicalName(), r.CanonicalName()))
	}
	for _, o := range b.operators {
		if o.symbol == symbol && o.left.equal(l) && o.right.equal(r) {
			return newError(DuplicateFunction, fmt.Sprintf("operator %s(%s, %s) already exists", symbol, l.CanonicalName(), r.CanonicalName()))
		}
	}
	if builtinOperatorAccepts(op, l, r) {
		return newError(DuplicateFunction, fmt.Sprintf("operator %s(%s, %s) already exists", symbol, l.CanonicalName(), r.CanonicalName()))
	}
	b.operators = append(b.operators, hostOperatorEntry{symbol: symbol, left: l, right: r, fn: fn})
	return nil
}

// ---- the frozen registry ---------------------------------------------------------------------

// hostType looks up a registered host type by name; nil if none. nil-safe.
func (r *hostRegistry) hostType(name string) *hostTypeEntry {
	if r == nil {
		return nil
	}
	return r.typesByName[name]
}

// bindType binds a persisted host type identity to this environment: the registered entry when the
// name, component and version match, else an unavailable placeholder naming the reason
// (host-types.md §9). Placeholders are cached so every reference to one identity shares one entry.
func (r *hostRegistry) bindType(ref *hostTypeRef) *hostTypeEntry {
	if r == nil {
		return &hostTypeEntry{name: ref.Name, componentID: ref.ComponentID, version: ref.Version, unavailable: "it is not registered"}
	}
	e := r.hostType(ref.Name)
	if e != nil && e.componentID == ref.ComponentID && e.version == ref.Version {
		return e
	}
	key := fmt.Sprintf("%s\x00%s\x00%d", ref.Name, ref.ComponentID, ref.Version)
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.placeholders[key]; p != nil {
		return p
	}
	reason := "it is not registered"
	if e != nil {
		reason = fmt.Sprintf("the database was written with component %q version %d, but component %q version %d is registered",
			ref.ComponentID, ref.Version, e.componentID, e.version)
	}
	p := &hostTypeEntry{name: ref.Name, componentID: ref.ComponentID, version: ref.Version, unavailable: reason}
	if r.placeholders == nil {
		r.placeholders = map[string]*hostTypeEntry{}
	}
	r.placeholders[key] = p
	return p
}

// cast returns the registered cast from source to target, or nil.
func (r *hostRegistry) cast(source, target hostSigType) *hostCastEntry {
	if r == nil {
		return nil
	}
	for i := range r.casts {
		if r.casts[i].source.equal(source) && r.casts[i].target.equal(target) {
			return &r.casts[i]
		}
	}
	return nil
}

// implicitCast returns the registered implicit cast from source to target, or nil.
func (r *hostRegistry) implicitCast(source, target hostSigType) *hostCastEntry {
	if c := r.cast(source, target); c != nil && c.context == CastImplicit {
		return c
	}
	return nil
}

// operatorsFor lists the host operators registered for symbol, in registration order.
func (r *hostRegistry) operatorsFor(symbol string) []*hostOperatorEntry {
	if r == nil {
		return nil
	}
	var out []*hostOperatorEntry
	for i := range r.operators {
		if r.operators[i].symbol == symbol {
			out = append(out, &r.operators[i])
		}
	}
	return out
}

// typeNames lists the registered host type names, sorted (for diagnostics).
func (r *hostRegistry) typeNames() []string {
	names := make([]string, 0, len(r.typesByName))
	for n := range r.typesByName {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ---- persisted signatures --------------------------------------------------------------------

// typeCodeHost is the stable type code of a host type (host-types.md §8, format v67).
const typeCodeHost byte = 25

// appendHostTypeDescriptor writes a host type's persisted identity (host-types.md §8):
// u16 name_len ‖ name ‖ u16 component_len ‖ component_id ‖ u32 version.
func appendHostTypeDescriptor(out []byte, name, componentID string, version uint32) []byte {
	out = appendString(out, name)
	out = appendString(out, componentID)
	return appendU32(out, version)
}

// readHostTypeDescriptor reads appendHostTypeDescriptor's bytes; a malformed name or an empty
// component is XX001.
func readHostTypeDescriptor(buf []byte, pos *int) (*hostTypeRef, error) {
	name, err := readString(buf, pos)
	if err != nil {
		return nil, err
	}
	comp, err := readString(buf, pos)
	if err != nil {
		return nil, err
	}
	v, err := readU32(buf, pos)
	if err != nil {
		return nil, err
	}
	if !isHostTypeName(name) || builtinTypeName(name) || comp == "" {
		return nil, newError(DataCorrupted, "invalid host type descriptor")
	}
	return &hostTypeRef{Name: name, ComponentID: comp, Version: v}, nil
}

// appendSigType writes one host-function dependency type: a scalar's type code, or code 25 and
// the host type's descriptor.
func appendSigType(out []byte, t hostSigType) []byte {
	if t.host != nil {
		out = append(out, typeCodeHost)
		return appendHostTypeDescriptor(out, t.host.name, t.host.componentID, t.host.version)
	}
	return append(out, typeCodeForScalar(t.scalar))
}

// readSigType reads appendSigType's bytes. A host type decodes to a detached entry carrying only
// its identity: a dependency matches a registration by name (the type's own identity is checked
// where it is used, §9).
func readSigType(buf []byte, pos *int) (hostSigType, error) {
	tc, err := readU8(buf, pos)
	if err != nil {
		return hostSigType{}, err
	}
	if tc == typeCodeHost {
		ref, err := readHostTypeDescriptor(buf, pos)
		if err != nil {
			return hostSigType{}, err
		}
		return hostSig(&hostTypeEntry{name: ref.Name, componentID: ref.ComponentID, version: ref.Version, unavailable: "a persisted signature"}), nil
	}
	st, ok := scalarForTypeCode(tc)
	if !ok {
		return hostSigType{}, newError(DataCorrupted, "invalid host-dep type code")
	}
	return scalarSig(st), nil
}

// bindDataType binds every persisted host type reference in t (an array element included) to this
// environment (host-types.md §9). A reference bound already is left as is.
func (r *hostRegistry) bindDataType(t dataType) {
	switch {
	case t.Host != nil:
		if t.Host.entry == nil {
			t.Host.entry = r.bindType(t.Host)
		}
	case t.Array != nil:
		r.bindDataType(*t.Array)
	}
}

// unavailableHostColumn is the XX002 of a table with a column whose type is or contains an
// unavailable host type (host-types.md §9), or nil.
func (s *snapshot) unavailableHostColumn(t *catTable) error {
	for _, c := range t.Columns {
		if e := c.Type.unavailableHost(s.compositeType); e != nil {
			return e.unavailableErr()
		}
	}
	return nil
}

// dataTypeHasHost reports whether ty is a host type or an array of one — the column types an
// attached-database table refuses (0A000, host-types.md §4).
func dataTypeHasHost(ty dataType) bool {
	if ty.Array != nil {
		return dataTypeHasHost(*ty.Array)
	}
	return ty.Host != nil
}

// alterHostGate is the XX002 of an ALTER TABLE on a table with a column of an unavailable host type
// (host-types.md §9), or nil: the one ALTER allowed there drops such columns and nothing else.
func (s *snapshot) alterHostGate(t *catTable, at *alterTable) error {
	err := s.unavailableHostColumn(t)
	if err == nil {
		return nil
	}
	if at.RenameTable != "" || at.RenameColumn != nil || at.RenameConstraint != nil || len(at.Actions) == 0 {
		return err
	}
	for _, a := range at.Actions {
		if a.DropColumn == nil {
			return err
		}
		dropsUnavailable := false
		for _, c := range t.Columns {
			if c.Name == a.DropColumn.Name && c.Type.unavailableHost(s.compositeType) != nil {
				dropsUnavailable = true
			}
		}
		if !dropsUnavailable {
			return err
		}
	}
	return nil
}

// maxHostGistBound is the longest host GiST bound a row may produce (host-types.md §7.1): a node of
// GIST_FANOUT entries must fit a page.
const maxHostGistBound = 1024

// leafBound is a row's GiST bound: LeafKey of its body, or the body itself when LeafKey is nil.
func (g *hostGistEntry) leafBound(body string) []byte {
	if g.leafKey == nil {
		return []byte(body)
	}
	return g.leafKey([]byte(body))
}

// missingHostGist is the opclass of a GiST index over a host type whose opclass this environment
// does not provide (an unavailable type, or one registered without an opclass): its bounds decode,
// but it has no routines, so no resident tree is built and the index is never used (§9). A commit
// still rewrites the R-tree from its unchanged leaf entries (gist.md §4.1), with every interior
// bound empty — the empty union.
var missingHostGist = &hostGistEntry{union: func(a, b []byte) []byte { return nil }}

// usable reports whether the opclass has its routines (not missingHostGist).
func (g *hostGistEntry) usable() bool { return g != nil && g != missingHostGist }

// gistOpsUsable reports whether every host opclass of a GiST index has its routines.
func gistOpsUsable(ops []gistOpclass) bool {
	for _, op := range ops {
		if op.host != nil && !op.host.usable() {
			return false
		}
	}
	return true
}

// missingGistErr is the XX002 of maintaining a GiST index over a host type whose opclass this
// environment does not provide.
func missingGistErr(h *hostTypeRef) error {
	if h.entry != nil && h.entry.unavailable != "" {
		return h.entry.unavailableErr()
	}
	return newError(CollationVersionMismatch, fmt.Sprintf("type %q is not available: it registers no GiST operator class", h.Name))
}

// opclassIsDefault reports whether a CREATE INDEX key's written opclass name is the default opclass
// the key already gets: only a host type's registered GiST opclass is accepted this slice
// (host-types.md §7.3). ci < 0 (an unknown column) answers false; the column error is raised later.
func opclassIsDefault(kind indexKind, columns []catColumn, ci int, name string) bool {
	if kind != indexGist || ci < 0 {
		return false
	}
	h := columns[ci].Type.Host
	return h != nil && h.entry != nil && h.entry.gist != nil && h.entry.gist.name == name
}
