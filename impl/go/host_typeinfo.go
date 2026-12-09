package jed

import "sync"

// Typed kernels (spec/design/builtin-registration.md §3.2 item 3; extensibility.md §4.2.8): a host
// kernel reads its call's resolved static argument and result types through its context
// (HostContext.ArgType, ResultType), as PostgreSQL's get_fn_expr_argtype and get_call_result_type
// read a call's. A call's types are described once, when the call is resolved — a concrete
// function's when it is registered, shared by every call — and the call node points at the
// description, so a kernel call reads them without allocating.

// TypeKind classifies a [TypeInfo].
type TypeKind uint8

// The kinds of type a [TypeInfo] describes.
const (
	// TypeKindUnknown is the zero TypeInfo's kind, and an argument whose type no context decided.
	TypeKindUnknown TypeKind = iota
	// TypeKindScalar is a scalar type: one of jed's own (i64, text, uuid, inet) or one a host
	// registered (RegisterType); ComponentID tells them apart.
	TypeKindScalar
	// TypeKindArray is an array type; Elem is its element type.
	TypeKindArray
	// TypeKindRange is a range type; Elem is its subtype.
	TypeKindRange
	// TypeKindComposite is a composite (row) type: a table's row type, a CREATE TYPE … AS (…) type,
	// or an anonymous ROW(…) (named "record"); NumFields, FieldName and FieldType read its fields.
	TypeKindComposite
	// TypeKindEnum is an enum type; NumLabels and Label read its labels in declaration order.
	TypeKindEnum
)

// TypeInfo describes one resolved SQL type, as a call's argument or result: its name, its kind and,
// for a container, what it contains. A domain is described as its base type, which is how every
// resolver sees a domain value. A type modifier (numeric(10,2), varchar(5)) is not part of it, as it
// is not part of PostgreSQL's get_fn_expr_argtype.
//
// A TypeInfo is a read-only value: its methods allocate nothing, and it stays valid after the call
// (it describes the call as resolved; an enum's labels are those of the statement's catalog). The
// zero TypeInfo describes no type: its kind is TypeKindUnknown and its name "unknown".
type TypeInfo struct {
	d *typeDesc
}

// typeDesc is a TypeInfo's description, built from a resolvedType when the call is resolved.
type typeDesc struct {
	kind        TypeKind
	name        string
	componentID string
	elem        *typeDesc
	fieldNames  []string
	fieldTypes  []*typeDesc
	labels      []string
}

// Kind is the type's kind.
func (t TypeInfo) Kind() TypeKind {
	if t.d == nil {
		return TypeKindUnknown
	}
	return t.d.kind
}

// Name is the type's name as jed spells it: a scalar's canonical name ("i64", "text", "boolean",
// "uuid", a host type's registered name), "T[]" for an array of T, a range type's name ("i64range"),
// an enum's or a named composite's name, "record" for an anonymous ROW(…), and "unknown" for the
// zero TypeInfo.
func (t TypeInfo) Name() string {
	if t.d == nil {
		return "unknown"
	}
	return t.d.name
}

// ComponentID is the component identity of the registration that defined a scalar type: the
// identity a host type was registered with, and "" for jed's own types (the reserved component).
// It is "" for every other kind.
func (t TypeInfo) ComponentID() string {
	if t.d == nil {
		return ""
	}
	return t.d.componentID
}

// Elem is an array's element type or a range's subtype; the zero TypeInfo for any other kind.
func (t TypeInfo) Elem() TypeInfo {
	if t.d == nil || t.d.elem == nil {
		return TypeInfo{}
	}
	return TypeInfo{d: t.d.elem}
}

// NumFields is a composite type's field count; 0 for any other kind.
func (t TypeInfo) NumFields() int {
	if t.d == nil {
		return 0
	}
	return len(t.d.fieldNames)
}

// FieldName is the name of a composite type's field i (0-based, in declaration order). It panics
// when i is out of range, as an index expression does.
func (t TypeInfo) FieldName(i int) string { return t.d.fieldNames[i] }

// FieldType is the type of a composite type's field i (0-based). It panics when i is out of range.
func (t TypeInfo) FieldType(i int) TypeInfo { return TypeInfo{d: t.d.fieldTypes[i]} }

// NumLabels is an enum type's label count; 0 for any other kind.
func (t TypeInfo) NumLabels() int {
	if t.d == nil {
		return 0
	}
	return len(t.d.labels)
}

// Label is an enum type's label i (0-based, in declaration order). It panics when i is out of range.
func (t TypeInfo) Label(i int) string { return t.d.labels[i] }

// builtinDescs caches the descriptions of jed's own inline scalar types, which every call of a
// built-in-typed argument shares: built once, read-only after.
var (
	builtinDescsOnce sync.Once
	builtinDescs     map[resolvedType]*typeDesc
)

// describeType is t's description. A built-in inline scalar's is shared; every other is built here
// (at resolve or registration, never per call).
func describeType(t resolvedType) *typeDesc {
	switch t.kind {
	case rtNull:
		return &typeDesc{kind: TypeKindUnknown, name: "unknown"}
	case rtHost:
		comp := t.host.componentID
		if t.host.isPreloaded {
			comp = "" // jed's own types report the reserved component as "" (extensibility.md §4.2.8)
		}
		return &typeDesc{kind: TypeKindScalar, name: t.host.name, componentID: comp}
	case rtArray:
		d := &typeDesc{kind: TypeKindArray, name: rtName(t)}
		if t.elem != nil {
			d.elem = describeType(*t.elem)
		}
		return d
	case rtRange:
		d := &typeDesc{kind: TypeKindRange, name: rtName(t)}
		if t.elem != nil {
			d.elem = describeType(*t.elem)
		}
		return d
	case rtComposite:
		d := &typeDesc{kind: TypeKindComposite, name: rtName(t)}
		if t.comp != nil {
			d.fieldNames = make([]string, len(t.comp.fields))
			d.fieldTypes = make([]*typeDesc, len(t.comp.fields))
			for i, f := range t.comp.fields {
				d.fieldNames[i], d.fieldTypes[i] = f.name, describeType(f.ty)
			}
		}
		return d
	case rtEnum:
		d := &typeDesc{kind: TypeKindEnum, name: rtName(t)}
		if t.enum != nil {
			d.labels = make([]string, len(t.enum.labels))
			for i, l := range t.enum.labels {
				d.labels[i] = l.Label
			}
		}
		return d
	}
	builtinDescsOnce.Do(func() {
		builtinDescs = make(map[resolvedType]*typeDesc)
		for st := scalarInt16; st <= scalarTime; st++ {
			rt := resolvedTypeOf(st)
			if rt.kind == rtHost || rt.kind == rtNull {
				continue
			}
			if _, ok := builtinDescs[rt]; !ok {
				builtinDescs[rt] = &typeDesc{kind: TypeKindScalar, name: rtName(rt)}
			}
		}
	})
	if d, ok := builtinDescs[t]; ok {
		return d
	}
	return &typeDesc{kind: TypeKindScalar, name: rtName(t)}
}

// hostCallInfo is what a host call gives its kernel's context beyond the registration: the call's
// argument types (one per argument the kernel receives) and result type, whether the VARIADIC
// keyword passed the variadic parameter as an array, and the call's prepared state. A concrete
// function's calls share its registration's (hostFuncEntry.static); a generic call, a call through
// the VARIADIC keyword and a call with a prepare hook have their own, built at resolve.
type hostCallInfo struct {
	args     []*typeDesc
	result   *typeDesc
	variadic bool
	prep     *hostPrepared
}

// staticCallInfo describes a concrete function's declared types, which every call of it shares; nil
// for a generic function, whose calls each describe theirs.
func (f *hostFuncEntry) staticCallInfo() *hostCallInfo {
	if f.generic() {
		return nil
	}
	info := &hostCallInfo{args: make([]*typeDesc, len(f.argTypes)), result: describeType(f.result.resolved())}
	for i, t := range f.argTypes {
		info.args[i] = describeType(t.resolved())
	}
	return info
}

// callInfoOf describes a call whose kernel arguments are of types args and whose result is of type
// result.
func callInfoOf(args []resolvedType, result resolvedType) *hostCallInfo {
	info := &hostCallInfo{args: make([]*typeDesc, len(args)), result: describeType(result)}
	for i, t := range args {
		info.args[i] = describeType(t)
	}
	return info
}

// own returns info itself when it is the call node's own (not a registration's shared one), else a
// copy the node may change.
func (info *hostCallInfo) own(shared *hostCallInfo) *hostCallInfo {
	if info != shared {
		return info
	}
	cp := *info
	return &cp
}
