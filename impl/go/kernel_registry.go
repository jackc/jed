package jed

import (
	"fmt"
	"slices"
	"strings"
)

// The kernel registry (spec/design/builtin-registration.md D12 item 1, step D12a): an environment
// registers KERNELS — code with a contract and facts — under component-qualified names, and a
// database binds SQL signatures to them with CREATE FUNCTION … LANGUAGE internal AS 'kernel'
// (funcdef.go). jed's engine kernels (kernels.toml, engine_kernel.go) are the same catalog under
// the reserved component, named without a qualifier. A kernel is code, so it lives on the
// environment and is never written to a file; a definition records its name and version.

// kernelSlotKind is what one slot of a kernel's contract admits.
type kernelSlotKind uint8

const (
	// kernelSlotType admits by a type spelling a host function accepts: one type (a built-in or host
	// scalar, an array or range of one), a family, a polymorphic pseudo-type or "any".
	kernelSlotType kernelSlotKind = iota
	// kernelSlotClass admits every type of one layout class, built-in or host.
	kernelSlotClass
	// kernelSlotEnum admits an enum type with exactly the declared labels, in order.
	kernelSlotEnum
	// kernelSlotComposite admits a composite type with exactly the declared fields, by name and type,
	// in order.
	kernelSlotComposite
	// kernelSlotDomain admits a domain whose base type is the declared one.
	kernelSlotDomain
)

// KernelSlot is one slot of a kernel's contract: what an argument or the result of a SQL definition
// naming the kernel may be. Build one with [KernelType], [KernelClass], [KernelEnum],
// [KernelComposite] or [KernelDomain].
type KernelSlot struct {
	kind     kernelSlotKind
	spelling string
	labels   []string
	fields   []KernelField
}

// KernelField is one field of a composite shape ([KernelComposite]): its name and its type, spelled
// as a host function names a type.
type KernelField struct {
	Name string
	Type string
}

// KernelType is a slot admitting the types spelling names, in the vocabulary of a host function's
// signature ([NewHostFunction], [HostFunction] families and pseudo-types): one type such as "text",
// "int8", "uuid", a host type's name or "int8[]"; a family "family:integer", admitting each member; a
// polymorphic pseudo-type "anyelement", "anyarray", "anycompatible", "anycompatiblearray",
// "anyrange" or "anyenum", admitting that pseudo-type or a type it could bind; or "any", admitting
// every type.
func KernelType(spelling string) KernelSlot {
	return KernelSlot{kind: kernelSlotType, spelling: spelling}
}

// KernelClass is a slot admitting every type of the layout class named class ("int64", "varbytes",
// …; layout-classes.md), built-in or host: the slot an engine kernel's contract uses.
func KernelClass(class string) KernelSlot {
	return KernelSlot{kind: kernelSlotClass, spelling: class}
}

// KernelEnum is a slot admitting an enum type whose labels are exactly labels, in this order: the
// shape a kernel that knows every label of a database's enum declares.
func KernelEnum(labels ...string) KernelSlot {
	return KernelSlot{kind: kernelSlotEnum, labels: append([]string{}, labels...)}
}

// KernelComposite is a slot admitting a composite type whose fields are exactly fields, by name and
// type, in this order.
func KernelComposite(fields ...KernelField) KernelSlot {
	return KernelSlot{kind: kernelSlotComposite, fields: append([]KernelField{}, fields...)}
}

// KernelDomain is a slot admitting a domain over the type base (spelled as [KernelType] spells one
// type).
func KernelDomain(base string) KernelSlot {
	return KernelSlot{kind: kernelSlotDomain, spelling: base}
}

// Kernel is host code a database may bind SQL functions to by name: CREATE FUNCTION f(…) RETURNS …
// LANGUAGE internal AS 'myapp.f'. Create one with [NewKernel], [NewBatchKernel] or [NewLaneKernel],
// adjust it with the With methods, and register it with [EnvironmentBuilder.RegisterKernel].
//
// A kernel carries a contract — the types each argument and the result of a definition naming it
// may have — and its facts: volatility, strictness, whether it may raise an error, whether it
// preserves equality, and its cost. A definition's facts are its kernel's: CREATE FUNCTION may
// restate them (IMMUTABLE, STRICT, LEAKPROOF, COST n) but a restated fact that differs fails with
// SQLSTATE 22023. The defaults are a host function's: volatile, strict, cost 1, may raise, does not
// preserve equality, version 0.
type Kernel struct {
	name              string
	args              []KernelSlot
	result            KernelSlot
	version           uint32
	volatility        Volatility
	strict            bool
	traps             bool
	preservesEquality bool
	keepsInputs       bool
	cost              int64
	perByte           int64
	kernel            HostKernel
	batchKernel       HostBatchKernel
	laneKernel        HostLaneKernel
	prepare           HostPrepare
	// setKernel is a set-returning kernel's row producer (NewSetKernel), rows its row estimate
	// (WithRows; rowsDeclared when set).
	setKernel    HostSetKernel
	rows         int64
	rowsDeclared bool
	// windowKernel is a window kernel's code (NewWindowKernel), frameSensitive its declared frame
	// sensitivity (WithFrameSensitive; frameDeclared when set).
	windowKernel   HostWindowKernel
	frameSensitive bool
	frameDeclared  bool
}

// NewKernel returns a kernel named name — component-qualified, "myapp.status_label" — whose contract
// takes arguments args and returns result, computing each row with fn. A function bound to it
// receives its arguments as [NewHostFunction]'s kernel does, and reads the types its definition
// bound through its context ([HostContext.ArgType]).
func NewKernel(name string, args []KernelSlot, result KernelSlot, fn HostKernel) *Kernel {
	return &Kernel{name: name, args: append([]KernelSlot{}, args...), result: result, volatility: VolatilityVolatile, strict: true, traps: true, cost: 1, kernel: fn}
}

// NewBatchKernel is like [NewKernel] but takes a batch kernel, as [NewHostBatchFunction] does.
func NewBatchKernel(name string, args []KernelSlot, result KernelSlot, fn HostBatchKernel) *Kernel {
	return &Kernel{name: name, args: append([]KernelSlot{}, args...), result: result, volatility: VolatilityVolatile, strict: true, traps: true, cost: 1, batchKernel: fn}
}

// NewLaneKernel is like [NewKernel] but takes a lane kernel, as [NewHostLaneFunction] does. A
// definition naming it must bind types with a lane form (SQLSTATE 22023 at CREATE FUNCTION
// otherwise).
func NewLaneKernel(name string, args []KernelSlot, result KernelSlot, fn HostLaneKernel) *Kernel {
	return &Kernel{name: name, args: append([]KernelSlot{}, args...), result: result, volatility: VolatilityVolatile, strict: true, traps: true, cost: 1, laneKernel: fn}
}

// NewSetKernel is like [NewKernel] for a set-returning kernel, as [NewHostSetFunction] is for a host
// function: fn starts each call's row stream ([HostSetKernel]). Its result is what a definition naming
// it returns a set of — KernelType(t) for RETURNS SETOF t, KernelComposite(fields…) for RETURNS
// TABLE(…) with exactly those column names and types, or KernelType("record") for RETURNS SETOF
// record. Its cost is charged per row, and its row estimate (ROWS) starts at 1000 ([Kernel.WithRows]).
func NewSetKernel(name string, args []KernelSlot, result KernelSlot, fn HostSetKernel) *Kernel {
	return &Kernel{name: name, args: append([]KernelSlot{}, args...), result: result, volatility: VolatilityVolatile, strict: true, traps: true, cost: 1, setKernel: fn, rows: defaultSRFRows}
}

// WithRows sets a set-returning kernel's row estimate, PostgreSQL's ROWS (default 1000), and returns
// k: a definition naming the kernel takes it, and may restate it. It must be positive, and only a set
// kernel declares it (SQLSTATE 22023 at registration).
func (k *Kernel) WithRows(n int64) *Kernel { k.rows, k.rowsDeclared = n, true; return k }

// WithVolatility sets the kernel's volatility (default VolatilityVolatile) and returns k.
func (k *Kernel) WithVolatility(v Volatility) *Kernel { k.volatility = v; return k }

// WithStrict sets whether the kernel is strict (default true) and returns k, as
// [HostFunction.WithStrict].
func (k *Kernel) WithStrict(strict bool) *Kernel { k.strict = strict; return k }

// WithTraps declares whether the kernel may raise an error (default true) and returns k, as
// [HostFunction.WithTraps]. SQL spells traps = false LEAKPROOF.
func (k *Kernel) WithTraps(traps bool) *Kernel { k.traps = traps; return k }

// WithPreservesEquality declares whether equal arguments give equal results (default false) and
// returns k, as [HostFunction.WithPreservesEquality]. It has no SQL spelling.
func (k *Kernel) WithPreservesEquality(preserves bool) *Kernel {
	k.preservesEquality = preserves
	return k
}

// WithKeepsInputs declares whether, as an aggregate's transition function (CREATE AGGREGATE …
// SFUNC naming a function bound to the kernel), the state the kernel returns retains the row's
// arguments (default false) and returns k: the aggregate then charges each added row's arguments to
// query memory, as array_agg's retained inputs are. The fact has no SQL spelling: a definition's
// facts are its kernel's (builtin-registration.md D12 sub-question c, §3.4 item 3).
func (k *Kernel) WithKeepsInputs(keeps bool) *Kernel { k.keepsInputs = keeps; return k }

// WithCost sets the cost charged per call (default 1) and returns k. A negative cost fails
// registration with SQLSTATE 22023.
func (k *Kernel) WithCost(c int64) *Kernel { k.cost = c; return k }

// WithSizeCost declares a cost per byte of the arguments and returns k, as
// [HostFunction.WithSizeCost].
func (k *Kernel) WithSizeCost(perByte int64) *Kernel { k.perByte = perByte; return k }

// WithPrepare gives the kernel a prepare hook and returns k, as [HostFunction.WithPrepare].
func (k *Kernel) WithPrepare(p HostPrepare) *Kernel { k.prepare = p; return k }

// WithVersion sets the kernel's semantic version (default 0) and returns k. A function definition
// records the version of the kernel it names; a database opened where the kernel is registered at
// another version cannot call the function (SQLSTATE XX002) until it is re-created.
func (k *Kernel) WithVersion(v uint32) *Kernel { k.version = v; return k }

// kernelContractSlot is a KernelSlot resolved at registration.
type kernelContractSlot struct {
	kind   kernelSlotKind
	slot   hostSlot // kernelSlotType; kernelSlotDomain: the base type
	class  layoutClass
	labels []string
	fields []kernelShapeField
}

// kernelShapeField is one field of a composite shape, its type resolved.
type kernelShapeField struct {
	name string
	slot hostSlot
}

// kernelEntry is a registered kernel (RegisterKernel).
type kernelEntry struct {
	name      string
	component string
	version   uint32
	args      []kernelContractSlot
	result    kernelContractSlot
	// The facts and the code, as a host function's (hostFuncEntry).
	volatility        Volatility
	strict            bool
	traps             bool
	preservesEquality bool
	keepsInputs       bool
	cost              int64
	perByte           int64
	kernel            HostKernel
	batchKernel       HostBatchKernel
	laneKernel        HostLaneKernel
	prepare           HostPrepare
	// setKernel, rows and setRecord are a set-returning kernel's (NewSetKernel): its row producer,
	// its row estimate, and whether it returns SETOF record (result is then unset).
	setKernel HostSetKernel
	rows      int64
	setRecord bool
	// windowKernel and frameSensitive are a window kernel's (NewWindowKernel; host_window.go).
	windowKernel   HostWindowKernel
	frameSensitive bool
}

// kernelComponent splits a kernel name into its component and local name: "myapp.status_label" is
// component "myapp". An unqualified name is the reserved component's (jed's engine kernels).
func kernelComponent(name string) string {
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return name[:i]
	}
	return ""
}

// RegisterKernel adds kernel k, which SQL binds functions to by its name (CREATE FUNCTION … LANGUAGE
// internal AS 'myapp.f'). Only a kernel registered by name is visible to SQL: a function registered
// with [EnvironmentBuilder.RegisterFunction] has no kernel name. Defining a function over a host
// kernel also needs the session capability AllowHostKernels ([SessionOptions]).
//
// It fails with SQLSTATE 22023 for a name that is not component-qualified (a non-empty component, a
// dot, a non-empty local name: unqualified names are jed's engine kernels), a negative cost, or a
// kernel with no callback; 42710 when a kernel of the name is already registered; 42704 for an
// unknown type, family or layout class in its contract; and 42P13 for a polymorphic result with no
// polymorphic argument.
func (b *EnvironmentBuilder) RegisterKernel(k *Kernel) error {
	fail := func(format string, args ...any) error {
		return newError(InvalidParameterValue, "kernel "+k.name+": "+fmt.Sprintf(format, args...))
	}
	i := strings.LastIndexByte(k.name, '.')
	if i <= 0 || i == len(k.name)-1 {
		return fail("a host kernel's name is component-qualified (component.name)")
	}
	if k.cost < 0 || k.perByte < 0 {
		return fail("cost must be non-negative")
	}
	if k.kernel == nil && k.batchKernel == nil && k.laneKernel == nil && k.setKernel == nil && k.windowKernel == nil {
		return fail("no kernel")
	}
	if err := checkWindowKernel(k); err != nil {
		return err
	}
	if k.setKernel == nil && k.rowsDeclared {
		return fail("ROWS is not applicable when kernel does not return a set")
	}
	if k.setKernel != nil && k.rows < 1 {
		return fail("ROWS must be positive")
	}
	for _, e := range b.kernels {
		if e.name == k.name {
			return newError(DuplicateObject, "kernel "+k.name+" already registered")
		}
	}
	e := &kernelEntry{
		name: k.name, component: k.name[:i], version: k.version, volatility: k.volatility, strict: k.strict,
		traps: k.traps, preservesEquality: k.preservesEquality, keepsInputs: k.keepsInputs, cost: k.cost, perByte: k.perByte,
		kernel: k.kernel, batchKernel: k.batchKernel, laneKernel: k.laneKernel, prepare: k.prepare,
		setKernel: k.setKernel, rows: k.rows, windowKernel: k.windowKernel, frameSensitive: k.frameSensitive,
	}
	e.args = make([]kernelContractSlot, len(k.args))
	var slots []hostSlot
	for j, s := range k.args {
		cs, err := b.resolveKernelSlot(k.name, s)
		if err != nil {
			return err
		}
		e.args[j] = cs
		if cs.kind == kernelSlotType {
			slots = append(slots, cs.slot)
		}
	}
	if k.setKernel != nil && k.result.kind == kernelSlotType && k.result.spelling == "record" {
		// SETOF record: a call's column-definition list gives the row (host_srf.go).
		e.setRecord = true
		b.kernels = append(b.kernels, e)
		b.noteComponent()
		return nil
	}
	if k.setKernel == nil && k.result.kind == kernelSlotType && k.result.spelling == "record" {
		return newError(InvalidFunctionDefinition, "kernel "+k.name+": only a set-returning kernel returns record")
	}
	res, err := b.resolveKernelSlot(k.name, k.result)
	if err != nil {
		return err
	}
	if res.kind == kernelSlotType && res.slot.kind == slotAny {
		return newError(InvalidFunctionDefinition, "kernel "+k.name+`: "any" is not a result type`)
	}
	if res.kind == kernelSlotType && res.slot.polymorphic() {
		// A polymorphic result reads its type from a polymorphic argument, as PostgreSQL requires.
		if _, err := b.parseHostResult(k.name, res.slot.name(), slots); err != nil {
			return err
		}
	}
	e.result = res
	b.kernels = append(b.kernels, e)
	b.noteComponent()
	return nil
}

// resolveKernelSlot resolves one contract slot's type names against the builder (42704 unknown).
func (b *EnvironmentBuilder) resolveKernelSlot(kernel string, s KernelSlot) (kernelContractSlot, error) {
	unknown := func(what string) error {
		return newError(UndefinedObject, fmt.Sprintf("kernel %s: unknown %s", kernel, what))
	}
	out := kernelContractSlot{kind: s.kind}
	switch s.kind {
	case kernelSlotType, kernelSlotDomain:
		sl, err := b.parseHostSlot(s.spelling)
		if err != nil {
			return out, unknown("type " + s.spelling)
		}
		if s.kind == kernelSlotDomain && sl.kind != slotExact {
			return out, newError(InvalidParameterValue, "kernel "+kernel+": a domain's base is one type")
		}
		out.slot = sl
	case kernelSlotClass:
		c, ok := layoutClassByName(s.spelling)
		if !ok {
			return out, unknown("layout class " + s.spelling)
		}
		out.class = c
	case kernelSlotEnum:
		for j, l := range s.labels {
			if slices.Contains(s.labels[:j], l) {
				return out, newError(InvalidParameterValue, fmt.Sprintf("kernel %s: enum label %q is listed twice", kernel, l))
			}
		}
		out.labels = append([]string(nil), s.labels...)
	case kernelSlotComposite:
		for _, f := range s.fields {
			sl, err := b.parseHostSlot(f.Type)
			if err != nil || sl.kind != slotExact {
				return out, unknown("type " + f.Type)
			}
			out.fields = append(out.fields, kernelShapeField{name: f.Name, slot: sl})
		}
	}
	return out, nil
}

// layoutClassByName is the layout class named name ("int64", "varbytes", …).
func layoutClassByName(name string) (layoutClass, bool) {
	for i := range layoutClasses {
		if layoutClasses[i].name == name {
			return layoutClass(i), true
		}
	}
	return 0, false
}

// remapKernel is a kernel entry with its host types replaced through sig (freezeHosts).
func remapKernel(k *kernelEntry, sig func(hostSigType) hostSigType) *kernelEntry {
	cp := *k
	remap := func(c kernelContractSlot) kernelContractSlot {
		c.slot = remapSlot(c.slot, sig)
		if c.fields != nil {
			fs := make([]kernelShapeField, len(c.fields))
			for i, f := range c.fields {
				fs[i] = kernelShapeField{name: f.name, slot: remapSlot(f.slot, sig)}
			}
			c.fields = fs
		}
		return c
	}
	cp.args = make([]kernelContractSlot, len(k.args))
	for i, a := range k.args {
		cp.args[i] = remap(a)
	}
	cp.result = remap(k.result)
	return &cp
}

// kernel is the kernel registered under name, or nil. nil-safe.
func (r *hostRegistry) kernel(name string) *kernelEntry {
	if r == nil {
		return nil
	}
	return r.kernelsByName[name]
}

// describe is the slot's contract for a message.
func (c kernelContractSlot) describe() string {
	switch c.kind {
	case kernelSlotClass:
		return "a type of class " + layoutClasses[c.class].name
	case kernelSlotEnum:
		return "an enum with labels (" + strings.Join(c.labels, ", ") + ")"
	case kernelSlotComposite:
		parts := make([]string, len(c.fields))
		for i, f := range c.fields {
			parts[i] = f.name + " " + f.slot.name()
		}
		return "a composite type (" + strings.Join(parts, ", ") + ")"
	case kernelSlotDomain:
		return "a domain over " + c.slot.name()
	}
	return c.slot.name()
}

// admits reports whether a definition's bound type t meets the slot (builtin-registration.md D12
// item 2): a domain meets a slot its base meets, unless the slot is a domain shape.
func (c kernelContractSlot) admits(t funcBoundType) bool {
	switch c.kind {
	case kernelSlotType:
		return slotAdmitsBound(c.slot, t)
	case kernelSlotClass:
		cl, ok := t.class()
		return ok && cl == c.class
	case kernelSlotEnum:
		if t.pseudo || t.rt.kind != rtEnum || t.rt.enum == nil || len(t.rt.enum.labels) != len(c.labels) {
			return false
		}
		for i, l := range t.rt.enum.labels {
			if l.Label != c.labels[i] {
				return false
			}
		}
		return true
	case kernelSlotComposite:
		if t.pseudo || t.rt.kind != rtComposite || t.rt.comp == nil || (!t.rt.comp.named && t.table == "") || len(t.rt.comp.fields) != len(c.fields) {
			return false
		}
		for i, f := range t.rt.comp.fields {
			if f.name != c.fields[i].name || !resolvedTypeEqual(f.ty, slotType(c.fields[i].slot)) {
				return false
			}
		}
		return true
	case kernelSlotDomain:
		return t.domain != "" && !t.domainArray && !t.pseudo && resolvedTypeEqual(t.rt, slotType(c.slot))
	}
	return false
}

// slotAdmitsBound reports whether a contract type slot admits a definition's type: an exact slot
// the same type; a family slot a member; a polymorphic slot the same pseudo-type or a concrete type
// it could bind; "any" every type.
func slotAdmitsBound(sl hostSlot, t funcBoundType) bool {
	if sl.kind == slotAny {
		return true
	}
	if t.pseudo {
		return sl.kind == t.poly
	}
	switch sl.kind {
	case slotExact:
		return resolvedTypeEqual(t.rt, slotType(sl))
	case slotFamily:
		return familyMatches(sl.family, t.rt)
	case slotAnyElement, slotAnyCompatible:
		return true
	case slotAnyArray, slotAnyCompatibleArray:
		return t.rt.kind == rtArray
	case slotAnyRange:
		return t.rt.kind == rtRange
	case slotAnyEnum:
		return t.rt.kind == rtEnum
	}
	return false
}
