package jed

import (
	"fmt"
	"strconv"
	"strings"
)

// Host function signatures beyond one concrete scalar type per slot (spec/design/builtin-registration.md
// §3.1 items 1–2; extensibility.md §4.2.6): a FAMILY slot admitting every member of a scalars.toml
// family at no conversion cost, as a catalog row's slot does; PostgreSQL's POLYMORPHIC slots
// (anyelement, anyarray, anycompatible, anycompatiblearray, anyrange, anyenum) with its binding rule;
// CONTAINER fixed slots (an array or range type); and RESULT RULES (a fixed type, promoted,
// same_as_input, or a polymorphic result read back from the binding). A function whose signature uses
// none of these keeps the concrete path of extension.go unchanged: hostFuncEntry.slots is nil.

// hostSlotKind is what one declared argument slot of a generic host function admits.
type hostSlotKind uint8

const (
	// slotExact is one concrete type: sig (a scalar or host type) when ctype is nil, else ctype (an
	// array or range type).
	slotExact hostSlotKind = iota
	// slotFamily admits every member type of family at no cost (a multi-member family: integer,
	// float — a one-member family is canonicalized to slotExact of its type).
	slotFamily
	slotAnyElement
	slotAnyArray
	slotAnyCompatible
	slotAnyCompatibleArray
	slotAnyRange
	slotAnyEnum
	// slotAny is PostgreSQL's "any" (extensibility.md §4.2.8): one argument of any type, passed as
	// it is, bound to nothing; as a VARIADIC parameter, any number of them, each its own argument.
	slotAny
)

// familySlotPrefix spells a family slot: "family:integer". The family names are scalars.toml's; the
// prefix keeps them apart from the type names they share (integer is i32, float is f64).
const familySlotPrefix = "family:"

// sameAsInputRule spells the result rule "the type of argument n" (1-based): same_as_input is argument
// 1, same_as_input:N argument N — the catalog's aggregate code (functions.md §8) with an index.
const sameAsInputRule = "same_as_input"

// hostSlot is one declared argument slot of a generic host function.
type hostSlot struct {
	kind   hostSlotKind
	sig    hostSigType   // slotExact with ctype nil
	ctype  *resolvedType // slotExact: an array or range type
	family string        // slotFamily
}

// polymorphic reports a polymorphic slot.
func (sl hostSlot) polymorphic() bool { return sl.kind >= slotAnyElement }

// family1 reports a slot of PostgreSQL's first polymorphic family (one type variable bound exactly).
func (sl hostSlot) family1() bool {
	return sl.kind == slotAnyElement || sl.kind == slotAnyArray || sl.kind == slotAnyRange || sl.kind == slotAnyEnum
}

// family2 reports a slot of the anycompatible family (one type variable bound to a common type).
func (sl hostSlot) family2() bool {
	return sl.kind == slotAnyCompatible || sl.kind == slotAnyCompatibleArray
}

// concreteScalar reports a slot naming one scalar or host type (no container, family or polymorphism).
func (sl hostSlot) concreteScalar() bool { return sl.kind == slotExact && sl.ctype == nil }

// name is the slot's canonical spelling, for messages and the duplicate-signature check.
func (sl hostSlot) name() string {
	switch sl.kind {
	case slotExact:
		if sl.ctype != nil {
			return rtName(*sl.ctype)
		}
		return sl.sig.CanonicalName()
	case slotFamily:
		return familySlotPrefix + sl.family
	}
	return polymorphicSlotName(sl.kind)
}

// polymorphicSlotName is a polymorphic slot kind's PostgreSQL pseudo-type name.
func polymorphicSlotName(k hostSlotKind) string {
	switch k {
	case slotAnyElement:
		return "anyelement"
	case slotAnyArray:
		return "anyarray"
	case slotAnyCompatible:
		return "anycompatible"
	case slotAnyCompatibleArray:
		return "anycompatiblearray"
	case slotAnyRange:
		return "anyrange"
	case slotAnyEnum:
		return "anyenum"
	case slotAny:
		return "any"
	}
	return ""
}

// polymorphicSlotKind is the polymorphic slot kind a pseudo-type name spells; ok is false for any
// other name.
func polymorphicSlotKind(name string) (hostSlotKind, bool) {
	switch name {
	case "anyelement":
		return slotAnyElement, true
	case "anyarray":
		return slotAnyArray, true
	case "anycompatible":
		return slotAnyCompatible, true
	case "anycompatiblearray":
		return slotAnyCompatibleArray, true
	case "anyrange":
		return slotAnyRange, true
	case "anyenum":
		return slotAnyEnum, true
	case "any":
		return slotAny, true
	}
	return 0, false
}

// isPolymorphicTypeName reports a PostgreSQL polymorphic pseudo-type name a host signature reads as a
// polymorphic slot, so no host type may take it.
func isPolymorphicTypeName(name string) bool {
	_, ok := polymorphicSlotKind(name)
	return ok
}

// familyMembers lists the role types of a role group (integer, float, or a role type's own), in
// scalar order; nil for a name that is no role group.
func familyMembers(family string) []hostSigType {
	var out []hostSigType
	for _, st := range allScalarTypes() {
		if argFamily(resolvedTypeOf(st)) == family {
			out = append(out, scalarSig(st))
		}
	}
	return out
}

// hostResultKind is how a generic host function's result type is decided.
type hostResultKind uint8

const (
	// resultFixed is one declared type: fixed.sig, or fixed.ctype (an array or range).
	resultFixed hostResultKind = iota
	// resultPromoted is the common type of the family-slot arguments (functions.md §2's promoted).
	resultPromoted
	// resultSameAs is the type of argument arg.
	resultSameAs
	// resultPoly is the polymorphic type poly reads back from the binding (PostgreSQL's
	// enforce_generic_type_consistency result rules).
	resultPoly
)

// hostResultRule is a generic host function's declared result.
type hostResultRule struct {
	kind  hostResultKind
	fixed hostSlot     // resultFixed
	arg   int          // resultSameAs: 0-based
	poly  hostSlotKind // resultPoly
}

// parseHostSlot reads one declared argument type of a host function: a type name (a built-in or
// host scalar, an array T[] of one, a built-in range type), a family slot (family:integer), or a
// polymorphic pseudo-type. An unknown name is 42704.
func (b *EnvironmentBuilder) parseHostSlot(name string) (hostSlot, error) {
	if fam, ok := strings.CutPrefix(name, familySlotPrefix); ok {
		if e := typeSlotEntries[fam]; e != nil {
			// A non-role type's family is the type alone (builtin-registration.md §7 step 6c item
			// 6b): the slot is that type's.
			return hostSlot{kind: slotExact, sig: hostSig(e)}, nil
		}
		members := familyMembers(fam)
		switch len(members) {
		case 0:
			return hostSlot{}, newError(UndefinedObject, fmt.Sprintf("type family \"%s\" does not exist", fam))
		case 1:
			// A one-member family admits exactly its type: the slot is that type's.
			return hostSlot{kind: slotExact, sig: members[0]}, nil
		}
		return hostSlot{kind: slotFamily, family: fam}, nil
	}
	if k, ok := polymorphicSlotKind(name); ok {
		return hostSlot{kind: k}, nil
	}
	ct, err := b.containerType(name)
	if err != nil {
		return hostSlot{}, err
	}
	if ct != nil {
		return hostSlot{kind: slotExact, ctype: ct}, nil
	}
	sig, err := b.sigType(name)
	if err != nil {
		return hostSlot{}, err
	}
	return hostSlot{kind: slotExact, sig: sig}, nil
}

// containerType reads an array (T[], any number of [] pairs naming one array type, as in PostgreSQL)
// of a built-in or host scalar or a built-in range, or a built-in range type; nil for a name that is
// neither. An array of an unknown element type is 42704.
func (b *EnvironmentBuilder) containerType(name string) (*resolvedType, error) {
	base, array := cutArraySuffix(name)
	for array {
		var more bool
		if base, more = cutArraySuffix(base); !more {
			break
		}
	}
	if r, ok := rangeByName(base); ok {
		elem := rangeElemOf(r).resolved()
		rt := resolvedType{kind: rtRange, elem: &elem}
		if !array {
			return &rt, nil
		}
		return &resolvedType{kind: rtArray, elem: &rt}, nil
	}
	if !array {
		return nil, nil
	}
	sig, err := b.sigType(base)
	if err != nil {
		return nil, newError(UndefinedObject, fmt.Sprintf("type \"%s\" does not exist", name))
	}
	elem := sig.resolved()
	return &resolvedType{kind: rtArray, elem: &elem}, nil
}

// parseHostResult reads a host function's declared result against its slots: a fixed type, promoted,
// same_as_input[:N], or a polymorphic pseudo-type. A rule the slots cannot decide is 42P13, as
// PostgreSQL's CREATE FUNCTION rejects a polymorphic result with no polymorphic argument.
func (b *EnvironmentBuilder) parseHostResult(fn, name string, slots []hostSlot) (hostResultRule, error) {
	invalid := func(detail string) error {
		return newError(InvalidFunctionDefinition, "host function "+fn+": cannot determine result data type: "+detail)
	}
	switch {
	case name == "promoted":
		family := ""
		for _, sl := range slots {
			if sl.kind != slotFamily {
				continue
			}
			if family != "" && sl.family != family {
				return hostResultRule{}, invalid("a promoted result takes its family slots from one family")
			}
			family = sl.family
		}
		if family == "" {
			return hostResultRule{}, invalid("a promoted result requires at least one family slot")
		}
		return hostResultRule{kind: resultPromoted}, nil
	case name == sameAsInputRule || strings.HasPrefix(name, sameAsInputRule+":"):
		n := 1
		if rest, ok := strings.CutPrefix(name, sameAsInputRule+":"); ok {
			v, err := strconv.Atoi(rest)
			if err != nil || strconv.Itoa(v) != rest {
				return hostResultRule{}, invalid(fmt.Sprintf("\"%s\" names no argument", name))
			}
			n = v
		}
		if n < 1 || n > len(slots) {
			return hostResultRule{}, invalid(fmt.Sprintf("%s names argument %d of %d", name, n, len(slots)))
		}
		return hostResultRule{kind: resultSameAs, arg: n - 1}, nil
	case strings.HasPrefix(name, familySlotPrefix):
		return hostResultRule{}, invalid("a family is not a result type; declare promoted or same_as_input")
	case name == "any":
		return hostResultRule{}, invalid(`"any" is not a result type; declare same_as_input to return an "any" argument's type`)
	}
	if k, ok := polymorphicSlotKind(name); ok {
		has := func(pred func(hostSlot) bool) bool {
			for _, sl := range slots {
				if pred(sl) {
					return true
				}
			}
			return false
		}
		switch {
		case k == slotAnyRange:
			if !has(func(sl hostSlot) bool { return sl.kind == slotAnyRange }) {
				return hostResultRule{}, invalid("a result of type anyrange requires at least one input of type anyrange")
			}
		case k == slotAnyCompatible || k == slotAnyCompatibleArray:
			if !has(hostSlot.family2) {
				return hostResultRule{}, invalid(fmt.Sprintf("a result of type %s requires at least one input of type anycompatible or anycompatiblearray", name))
			}
		default:
			if !has(hostSlot.family1) {
				return hostResultRule{}, invalid(fmt.Sprintf("a result of type %s requires at least one input of type anyelement, anyarray, anyenum or anyrange", name))
			}
		}
		return hostResultRule{kind: resultPoly, poly: k}, nil
	}
	fixed, err := b.parseHostSlot(name)
	if err != nil {
		return hostResultRule{}, err
	}
	return hostResultRule{kind: resultFixed, fixed: fixed}, nil
}

// remapResolved returns t with every host type entry replaced through sig (freezeHosts' remap): a
// copy when t holds a host type, t itself otherwise.
func remapResolved(t *resolvedType, sig func(hostSigType) hostSigType) *resolvedType {
	if t == nil {
		return nil
	}
	switch t.kind {
	case rtHost:
		h := sig(hostSig(t.host))
		return &resolvedType{kind: rtHost, host: h.host}
	case rtArray, rtRange:
		cp := *t
		cp.elem = remapResolved(t.elem, sig)
		return &cp
	}
	return t
}

// remapSlot is remapResolved over one slot.
func remapSlot(sl hostSlot, sig func(hostSigType) hostSigType) hostSlot {
	sl.sig = sig(sl.sig)
	sl.ctype = remapResolved(sl.ctype, sig)
	return sl
}

// slotOfResolved is the exact signature slot of a known expression type.
func slotOfResolved(t resolvedType) hostSlot {
	if sig, ok := sigOfResolved(t); ok {
		return hostSlot{kind: slotExact, sig: sig}
	}
	return hostSlot{kind: slotExact, ctype: &t}
}

// equal compares fixed types by their full identity, including array elements.
func (sl hostSlot) equal(other hostSlot) bool {
	if sl.ctype != nil || other.ctype != nil {
		return sl.ctype != nil && other.ctype != nil && resolvedTypeEqual(*sl.ctype, *other.ctype)
	}
	if sl.concreteScalar() && other.concreteScalar() {
		return sl.sig.equal(other.sig)
	}
	return sl.name() == other.name()
}

// sameSlots reports two generic signatures equal slot by slot (the duplicate-signature check).
func sameSlots(a, b []hostSlot) bool {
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

// signatureSlots is a host function's signature as slots: its declared slots when generic, else one
// exact slot per concrete argument type.
func (f *hostFuncEntry) signatureSlots() []hostSlot {
	if f.slots != nil {
		return f.slots
	}
	out := make([]hostSlot, len(f.argTypes))
	for i, t := range f.argTypes {
		out[i] = hostSlot{kind: slotExact, sig: t}
	}
	return out
}

// generic reports a host function whose signature uses a family, polymorphic or container slot or a
// result rule (the slots of this file).
func (f *hostFuncEntry) generic() bool { return f.slots != nil }

// spelling is a result rule's canonical spelling, the form a persisted dependency records
// (builtin-registration.md §7 step 7b): promoted, same_as_input (argument 1) or same_as_input:N, a
// polymorphic pseudo-type, or a fixed slot's name.
func (r hostResultRule) spelling() string {
	switch r.kind {
	case resultPromoted:
		return "promoted"
	case resultSameAs:
		if r.arg == 0 {
			return sameAsInputRule
		}
		return sameAsInputRule + ":" + strconv.Itoa(r.arg+1)
	case resultPoly:
		return polymorphicSlotName(r.poly)
	}
	return r.fixed.name()
}

// depSpellings are a generic function's persisted signature spellings (format v85): per argument
// "" for a concrete scalar slot (recorded as a type reference), else the slot's canonical name; and
// the result rule's spelling, "" for a concrete scalar result. nil and "" for a concrete function.
func (f *hostFuncEntry) depSpellings() ([]string, string) {
	if f.slots == nil {
		return nil, ""
	}
	args := make([]string, len(f.slots))
	for i, sl := range f.slots {
		if !sl.concreteScalar() {
			args[i] = sl.name()
		}
	}
	result := ""
	if f.rule.kind != resultFixed || !f.rule.fixed.concreteScalar() {
		result = f.rule.spelling()
	}
	return args, result
}

// depArgName is a dependency's argument i as the list sorts it (format.md v31, v74, v85): a type
// reference's type name, or a slot's spelling.
func (d hostFuncDep) depArgName(i int) string {
	if d.ArgSpellings != nil && d.ArgSpellings[i] != "" {
		return d.ArgSpellings[i]
	}
	return d.ArgTypes[i].CanonicalName()
}

// depSigMatches reports whether a dependency names f's signature: its name, and per argument the same
// type (a concrete slot) or the same slot spelling (builtin-registration.md §7 step 7b).
func depSigMatches(d hostFuncDep, f *hostFuncEntry) bool {
	if d.File != (f.def != nil) || d.Name != f.name || len(d.ArgTypes) != len(f.argTypes) {
		return false
	}
	if f.def != nil {
		for i, p := range f.def.Params {
			if d.ArgSpellings == nil || d.ArgSpellings[i] != p.Type {
				return false
			}
		}
		return true
	}
	for i := range d.ArgTypes {
		want, have := "", ""
		if f.slots != nil && !f.slots[i].concreteScalar() {
			want = f.slots[i].name()
		}
		if d.ArgSpellings != nil {
			have = d.ArgSpellings[i]
		}
		if want != have {
			return false
		}
		if want == "" && !d.ArgTypes[i].equal(f.argTypes[i]) {
			return false
		}
	}
	return true
}

// noSig is the placeholder argument or result type of a generic function's non-scalar position: no
// argument's type equals it (so the exact-signature match never selects a generic function), and a
// value is never converted for it.
var noSig = hostSigType{scalar: scalarNone}

// resolveGenericSignature fills a generic host function's slots, result rule and placeholder types
// (resolveHostFunction): slots stays nil when every slot is one concrete scalar or host type and the
// result one fixed one, so such a function keeps the concrete path exactly.
func (b *EnvironmentBuilder) resolveGenericSignature(f *HostFunction, entry *hostFuncEntry) error {
	slots := make([]hostSlot, len(f.argTypeNames))
	generic := false
	for i, n := range f.argTypeNames {
		sl, err := b.parseHostSlot(n)
		if err != nil {
			return newError(UndefinedObject, "host function "+f.name+": unknown argument type "+n)
		}
		slots[i] = sl
		generic = generic || !sl.concreteScalar()
	}
	rule, err := b.parseHostResult(f.name, f.resultName, slots)
	if err != nil {
		if ee, ok := err.(*EngineError); ok && ee.State == UndefinedObject {
			return newError(UndefinedObject, "host function "+f.name+": unknown result type "+f.resultName)
		}
		return err
	}
	generic = generic || rule.kind != resultFixed || !rule.fixed.concreteScalar()
	entry.argTypes = make([]hostSigType, len(slots))
	for i, sl := range slots {
		if sl.concreteScalar() {
			entry.argTypes[i] = sl.sig
		} else {
			entry.argTypes[i] = noSig
		}
	}
	if rule.kind == resultFixed && rule.fixed.concreteScalar() {
		entry.result = rule.fixed.sig
	} else {
		entry.result = noSig
	}
	if !generic {
		return nil
	}
	if f.laneKernel != nil {
		return newError(InvalidParameterValue, "host function "+f.name+": a lane kernel"+
			" takes concrete scalar argument and result types, not a family, polymorphic or container signature")
	}
	if f.namesKernel && !engineKernelSignature(slots, rule, b.seeding) {
		// An engine kernel's contract slots name layout classes and built-in types, so a family slot
		// meets one when every member does (builtin-registration.md §7 step 6c item 3); a polymorphic
		// or container slot meets none a registration may name.
		return newError(InvalidParameterValue, "host function "+f.name+": an engine kernel takes concrete scalar or family"+
			" argument types and a concrete scalar, promoted or same_as_input result, not a polymorphic or container signature")
	}
	entry.slots, entry.rule = slots, rule
	return nil
}

// engineKernelSignature reports a generic signature an engine kernel may take: concrete scalar and
// family slots, and a concrete scalar, promoted or same_as_input result. While jed's own
// registrations seed (reserved: the polymorphic operator rows' functions, array_cat, range_union,
// …), a polymorphic slot and result are also taken, each meeting only the contract slot of the same
// pseudo-type, and a fixed container slot or result (jsonb_set's text[] path, string_to_array → text[]), meeting
// the contract slot naming that type (resolveEngineKernel); a host's function naming a kernel may
// not take one yet.
func engineKernelSignature(slots []hostSlot, rule hostResultRule, reserved bool) bool {
	for _, sl := range slots {
		if !sl.concreteScalar() && sl.kind != slotFamily && !(reserved && (sl.polymorphic() || sl.ctype != nil)) {
			return false
		}
	}
	if reserved && (rule.kind == resultPoly || (rule.kind == resultFixed && rule.fixed.ctype != nil)) {
		return true
	}
	return rule.kind == resultPromoted || rule.kind == resultSameAs || (rule.kind == resultFixed && rule.fixed.concreteScalar())
}

// ---- binding a generic candidate to a call (scoring) ----------------------------------------------

// genericBinding is a generic host candidate bound to one call's arguments: its score, each
// position's target type, and the polymorphic type variables.
type genericBinding struct {
	score int
	// target is each position's type after conversion; set[i] is false for an unknown argument in a
	// polymorphic slot, whose target the binding decides at adoption.
	target []resolvedType
	set    []bool
	// casts holds per position a registered implicit host cast converting the argument, or nil.
	casts []*hostCastEntry
	// exact counts the positions an argument fills with its own type, a polymorphic slot never
	// counting (PostgreSQL's func_select_candidate "most exact matches").
	exact int
	// elem is the family-1 type variable (anyelement / anyarray / anyrange / anyenum); rng the range
	// type an anyrange argument bound; compat the family-2 common type. nil when undetermined.
	elem, rng, compat *resolvedType
	// unknown marks a position whose argument is unknown-typed for this candidate (a bare NULL or $N,
	// or a bare string literal in a polymorphic slot, or any bare literal in the literal retry).
	unknown []bool
}

// bindingStoreArgs is the most arguments a bindingStore holds.
const bindingStoreArgs = 4

// bindingStore backs a genericBinding's per-position slices for a call of at most bindingStoreArgs
// arguments in one allocation, where four would be made apart.
type bindingStore struct {
	target       [bindingStoreArgs]resolvedType
	casts        [bindingStoreArgs]*hostCastEntry
	set, unknown [bindingStoreArgs]bool
}

// callArg is one call argument as the binding reads it.
type callArg struct {
	src     argSource
	ty      resolvedType
	literal bool // a bare string literal
}

// numericLiteral reports a bare integer or decimal constant, which adapts to its context's type.
func (a callArg) numericLiteral() bool {
	return a.src.kind == argIntLiteral || a.src.kind == argDecimalLiteral
}

// bindGeneric binds generic host function fn to the call's arguments (arg-coercion.md §4 extended,
// extensibility.md §4.2.6): ok=false when fn is not a candidate — a typed argument no slot conversion
// admits, or an inconsistent polymorphic binding (PostgreSQL's check_generic_type_consistency). When
// retry is set (the bare-string-literal retry, functions.md §9.1), every bare literal is unknown and
// a typed argument must fill its slot exactly.
func bindGeneric(reg *hostRegistry, fn *hostFuncEntry, args []callArg, retry bool) (genericBinding, bool) {
	n := len(args)
	var b genericBinding
	if n <= bindingStoreArgs {
		// The positions are bound over the stack first, so a candidate they reject allocates
		// nothing; an admitted one's are copied into one allocation.
		var tb [bindingStoreArgs]resolvedType
		var cb [bindingStoreArgs]*hostCastEntry
		var sb, ub [bindingStoreArgs]bool
		p := genericBinding{target: tb[:n], set: sb[:n], casts: cb[:n], unknown: ub[:n]}
		if !p.bindPositions(reg, fn, args, retry) {
			return genericBinding{}, false
		}
		st := &bindingStore{target: tb, casts: cb, set: sb, unknown: ub}
		b = genericBinding{score: p.score, exact: p.exact, target: st.target[:n:n], set: st.set[:n:n], casts: st.casts[:n:n], unknown: st.unknown[:n:n]}
	} else {
		b = genericBinding{target: make([]resolvedType, n), set: make([]bool, n), casts: make([]*hostCastEntry, n), unknown: make([]bool, n)}
		if !b.bindPositions(reg, fn, args, retry) {
			return genericBinding{}, false
		}
	}
	if !b.bindFamily1(fn.slots, args) || !b.bindFamily2(reg, fn.slots, args, retry) {
		return genericBinding{}, false
	}
	return b, true
}

// bindPositions is bindGeneric's binding of the concrete and family slots, position by position,
// into b's slices: false when an argument does not fit its slot.
func (b *genericBinding) bindPositions(reg *hostRegistry, fn *hostFuncEntry, args []callArg, retry bool) bool {
	for i, a := range args {
		sl := fn.slots[i]
		// A bare string literal is text to an "any" slot, as to jed's own concat (functions.md §9.1):
		// unknown only in the literal retry.
		b.unknown[i] = a.src.kind == argUnknown || (a.literal && (retry || (sl.polymorphic() && sl.kind != slotAny)))
	}
	for i, a := range args {
		sl := fn.slots[i]
		if sl.kind == slotAny && !b.unknown[i] {
			// "any" takes the argument as it is, at no cost, and never counts as an exact match.
			b.target[i], b.set[i] = a.ty, true
			continue
		}
		if sl.polymorphic() {
			continue
		}
		if b.unknown[i] {
			if a.literal && !literalFits(sl) {
				return false
			}
			continue
		}
		cost, target, cast, exact, ok := slotConversion(reg, sl, a)
		if !ok || (retry && cost != 0) {
			return false
		}
		b.score += cost
		b.target[i], b.set[i], b.casts[i] = target, true, cast
		if exact {
			b.exact++
		}
	}
	return true
}

// literalFits reports whether a bare string literal may be read as a value of a non-polymorphic slot
// in the literal retry (functions.md §9.1): a host or non-role built-in type's input, text's, or an
// array or range slot's input — '{a,b}' into text[], '[1,5)' into int8range, as PostgreSQL coerces an
// unknown literal to its slot's type (builtin-registration.md §3.1 item 5). A family slot (integer,
// float) reads none.
func literalFits(sl hostSlot) bool {
	switch {
	case sl.kind == slotFamily:
		return false
	case sl.ctype != nil:
		return true
	case sl.sig.isHost():
		return true
	}
	return literalAdapts(catalogSlotOf(sl.sig.resolved()))
}

// slotConversion prices a typed argument into a concrete, container or family slot: the cost, the
// type it takes, the registered implicit host cast converting it (or nil), whether it fills the slot
// with its own type, and ok=false when nothing admits it. The costs are arg-coercion.md §3's, as for a
// built-in family slot (a member type at 0) and a host exact slot (a registered implicit cast at
// its coercion cost).
func slotConversion(reg *hostRegistry, sl hostSlot, a callArg) (cost int, target resolvedType, cast *hostCastEntry, exact, ok bool) {
	switch {
	case sl.kind == slotFamily:
		if familyMatches(sl.family, a.ty) {
			return 0, a.ty, nil, true, true
		}
		if h := a.src.host; h != nil && !h.preloaded() {
			if hc := hostSlotCast(reg, h, sl.family); hc != nil {
				return hc.cost, hc.target.resolved(), hc, false, true
			}
			return 0, resolvedType{}, nil, false, false
		}
		c, to, found := cheapestCoercion(a.src, func(to scalarType) bool { return argFamily(resolvedTypeOf(to)) == sl.family })
		if !found {
			return 0, resolvedType{}, nil, false, false
		}
		return c, resolvedTypeOf(to), nil, false, true
	case sl.ctype != nil:
		if resolvedTypeEqual(a.ty, *sl.ctype) {
			return 0, a.ty, nil, true, true
		}
		// An array whose elements widen implicitly fills an array slot (PostgreSQL's implicit array
		// coercion over the element's implicit cast), at the element conversion's cost.
		if hc := reg.catalogCast(a.ty, *sl.ctype, CastImplicit); hc != nil {
			return hc.cost, *sl.ctype, hc, false, true
		}
		if sl.ctype.kind == rtArray && a.ty.kind == rtArray {
			if st, ok := resolvedToScalar(*a.ty.elem); ok {
				to, tok := resolvedToScalar(*sl.ctype.elem)
				if tok {
					if c, _, found := cheapestCoercion(argSource{kind: argTyped, scalar: st, scalarOK: true}, func(t scalarType) bool { return t == to }); found {
						return c, *sl.ctype, nil, false, true
					}
				}
			}
		}
		return 0, resolvedType{}, nil, false, false
	}
	own, ok := a.src.sig()
	if ok && own.equal(sl.sig) {
		return 0, sl.sig.resolved(), nil, true, true
	}
	if !ok && a.src.kind == argTyped && a.src.host == nil {
		// A built-in type with no scalar (json, jsonb, jsonpath) fills its own slot exactly, as in
		// scoreHost.
		if rs, rok := sigOfResolved(a.ty); rok && rs.equal(sl.sig) {
			return 0, sl.sig.resolved(), nil, true, true
		}
		if hc := reg.catalogCast(a.ty, sl.sig.resolved(), CastImplicit); hc != nil {
			return hc.cost, sl.sig.resolved(), hc, false, true
		}
		return 0, resolvedType{}, nil, false, false
	}
	if sl.sig.isHost() || a.src.host != nil {
		if !ok {
			return 0, resolvedType{}, nil, false, false
		}
		hc := reg.implicitCast(own, sl.sig)
		if hc == nil {
			return 0, resolvedType{}, nil, false, false
		}
		return hc.cost, sl.sig.resolved(), hc, false, true
	}
	c, _, found := cheapestCoercion(a.src, func(to scalarType) bool { return to == sl.sig.scalar })
	if !found {
		return 0, resolvedType{}, nil, false, false
	}
	return c, sl.sig.resolved(), nil, false, true
}

// bindFamily1 binds the anyelement / anyarray / anyrange / anyenum type variable (PostgreSQL's
// check_generic_type_consistency): every typed argument there must agree exactly — an anyarray
// argument by its element type, an anyrange one by its subtype — and an anyenum's type must be an
// enum. A bare numeric constant in an element slot adapts to the type the others bound (a literal is
// an untyped constant, types.md §6), at its arg-coercion cost; with none bound it binds its own type.
func (b *genericBinding) bindFamily1(slots []hostSlot, args []callArg) bool {
	bind := func(t resolvedType) bool {
		if b.elem == nil {
			cp := t
			b.elem = &cp
			return true
		}
		return resolvedTypeEqual(*b.elem, t)
	}
	enum := false
	for i, sl := range slots {
		if !sl.family1() || b.unknown[i] {
			enum = enum || sl.kind == slotAnyEnum
			continue
		}
		a := args[i]
		switch sl.kind {
		case slotAnyArray:
			if a.ty.kind != rtArray || !bind(*a.ty.elem) {
				return false
			}
			b.target[i], b.set[i] = a.ty, true
		case slotAnyRange:
			if a.ty.kind != rtRange || !bind(*a.ty.elem) {
				return false
			}
			if b.rng != nil && !resolvedTypeEqual(*b.rng, a.ty) {
				return false
			}
			cp := a.ty
			b.rng = &cp
			b.target[i], b.set[i] = a.ty, true
		default: // anyelement, anyenum
			enum = enum || sl.kind == slotAnyEnum
			if a.numericLiteral() {
				continue // adapts below, once the typed arguments have bound
			}
			if !bind(a.ty) {
				return false
			}
			b.target[i], b.set[i] = a.ty, true
		}
	}
	for i, sl := range slots {
		if !(sl.kind == slotAnyElement || sl.kind == slotAnyEnum) || b.unknown[i] || !args[i].numericLiteral() {
			continue
		}
		cost, ok := b.adaptLiteral(&b.elem, args[i])
		if !ok {
			return false
		}
		b.score += cost
		b.target[i], b.set[i] = *b.elem, true
	}
	return !enum || b.elem == nil || b.elem.kind == rtEnum
}

// adaptLiteral fits a bare numeric constant into the type variable *v: its own type binds an unbound
// variable; a bound one takes the literal when it is the literal's own type or one of the types the
// literal adapts to (arg-coercion.md §3's literal and value rows), at that row's cost.
func (b *genericBinding) adaptLiteral(v **resolvedType, a callArg) (int, bool) {
	if *v == nil {
		cp := a.ty
		*v = &cp
		return 0, true
	}
	if resolvedTypeEqual(**v, a.ty) {
		return 0, true
	}
	to, ok := resolvedToScalar(**v)
	if !ok {
		return 0, false
	}
	c, _, found := cheapestCoercion(a.src, func(t scalarType) bool { return t == to })
	return c, found
}

// bindFamily2 binds the anycompatible type variable to the common type of its typed arguments (an
// anycompatiblearray argument by its element type) — jed's common-type rule (commonType, grammar.md
// §25), PostgreSQL's select_common_type over implicit casts when a host-registered type is among them
// (host-types.md §5.3) — then fits the bare numeric constants as bindFamily1 does, widening the common
// type to one the constant needs (an integer with 2.5 is decimal). Each position costs the conversion
// of its argument to the common type. With every argument unknown the variable stays unbound (text at
// adoption).
func (b *genericBinding) bindFamily2(reg *hostRegistry, slots []hostSlot, args []callArg, retry bool) bool {
	var types []resolvedType
	var literalAt []int
	for i, sl := range slots {
		if !sl.family2() || b.unknown[i] {
			continue
		}
		a := args[i]
		switch {
		case sl.kind == slotAnyCompatibleArray:
			if a.ty.kind != rtArray {
				return false
			}
			types = append(types, *a.ty.elem)
		case a.numericLiteral():
			literalAt = append(literalAt, i)
		default:
			types = append(types, a.ty)
		}
	}
	var common *resolvedType
	if len(types) > 0 {
		c, ok := compatibleCommon(reg, types)
		if !ok {
			return false
		}
		common = &c
	}
	for _, i := range literalAt {
		if _, ok := b.adaptLiteral(&common, args[i]); ok {
			continue
		}
		c, ok := commonType(*common, args[i].ty)
		if !ok {
			return false
		}
		common = &c
	}
	if common == nil {
		return true
	}
	b.compat = common
	for i, sl := range slots {
		if !sl.family2() || b.unknown[i] {
			continue
		}
		a := args[i]
		from, to := a.ty, *common
		if sl.kind == slotAnyCompatibleArray {
			from = *a.ty.elem
		}
		cost, ok := compatibleCost(reg, a, from, to)
		if !ok || (retry && cost != 0) {
			return false
		}
		b.score += cost
		if sl.kind == slotAnyCompatibleArray {
			cp := to
			b.target[i] = resolvedType{kind: rtArray, elem: &cp}
		} else {
			b.target[i] = to
		}
		b.set[i] = true
	}
	return true
}

// compatibleCommon is the common type of types: PostgreSQL's select_common_type over implicit casts
// when a host-registered type (or an array of one) is among them, else jed's built-in rule folded
// left to right. ok=false when there is none.
func compatibleCommon(reg *hostRegistry, types []resolvedType) (resolvedType, bool) {
	if hostUnifyApplies(types, nil) {
		c, fail := selectHostCommonType(reg, types, nil, commonType)
		return c, fail == nil
	}
	common := types[0]
	for _, t := range types[1:] {
		c, ok := commonType(common, t)
		if !ok {
			return resolvedType{}, false
		}
		common = c
	}
	return common, true
}

// compatibleCost is the cost of converting an argument of type from (an anycompatible argument, or
// an anycompatiblearray argument's element type) to the common type to: 0 when equal, the
// arg-coercion row's cost when one converts it (a literal by its literal rows), the cast's coercion
// cost through a registered implicit cast, and 0 for the remaining conversions the common-type rule admits
// (bpchar and text). ok=false when nothing converts it.
func compatibleCost(reg *hostRegistry, a callArg, from, to resolvedType) (int, bool) {
	if resolvedTypeEqual(from, to) {
		return 0, true
	}
	if isHostRegistered(from) || isHostRegistered(to) {
		if hc := hostImplicitCast(reg, from, to); hc != nil {
			return hc.cost, true
		}
		return 0, false
	}
	st, sok := resolvedToScalar(from)
	tt, tok := resolvedToScalar(to)
	if sok && tok {
		src := argSource{kind: argTyped, scalar: st, scalarOK: true}
		if resolvedTypeEqual(from, a.ty) {
			src = a.src
		}
		if c, _, found := cheapestCoercion(src, func(t scalarType) bool { return t == tt }); found {
			return c, true
		}
	}
	return 0, true
}

// ---- adoption: the chosen candidate's conversions and result ---------------------------------------

// adoptGeneric applies the chosen generic candidate's binding to the call (PostgreSQL's
// enforce_generic_type_consistency): it settles an undetermined type variable (anycompatible takes
// text; anyelement and its family are 42804), converts or re-resolves each argument into its target
// (a registered implicit cast, an array's element conversion, a numeric constant re-resolved in its
// type, an unknown argument adopting the type its slot binds), and returns the argument types after
// conversion, the per-call types the kernel's values are converted to, and the result type.
func adoptGeneric(s *scope, fc *funcCallExpr, fn *hostFuncEntry, b genericBinding, args []callArg, rargs []*rExpr, tys []resolvedType, ag *aggCtx, params *paramTypes) ([]resolvedType, []hostSigType, resolvedType, error) {
	reg := hostRegistryOf(s)
	hasFamily1, hasFamily2 := false, false
	for _, sl := range fn.slots {
		hasFamily1 = hasFamily1 || sl.family1()
		hasFamily2 = hasFamily2 || sl.family2()
	}
	if hasFamily1 && b.elem == nil {
		return nil, nil, resolvedType{}, newError(DatatypeMismatch, "could not determine polymorphic type because input has type unknown")
	}
	if hasFamily2 && b.compat == nil {
		text := resolvedType{kind: rtText}
		b.compat = &text
	}
	ctys := append([]resolvedType(nil), tys...)
	for i, sl := range fn.slots {
		a := args[i]
		target, set := b.target[i], b.set[i]
		if !set {
			// An unknown argument in a polymorphic slot: the type its slot binds.
			switch sl.kind {
			case slotAnyElement, slotAnyEnum:
				target = *b.elem
			case slotAnyArray:
				t, err := arrayOfType(*b.elem)
				if err != nil {
					return nil, nil, resolvedType{}, err
				}
				target = t
			case slotAnyRange:
				if b.rng == nil {
					return nil, nil, resolvedType{}, newError(DatatypeMismatch, "could not determine polymorphic type anyrange because input has type unknown")
				}
				target = *b.rng
			case slotAnyCompatible:
				target = *b.compat
			case slotAnyCompatibleArray:
				t, err := arrayOfType(*b.compat)
				if err != nil {
					return nil, nil, resolvedType{}, err
				}
				target = t
			case slotAny:
				// An unknown argument in an "any" slot: a bare NULL (or string literal, in the literal
				// retry) is text, as jed's own concat reads one; a bare $N stays undetermined, 42P18
				// when the statement's parameter types are settled, as PostgreSQL leaves it.
				if fc.Args[i].Kind == exprParam {
					continue
				}
				target = resolvedType{kind: rtText}
			default:
				// An unknown argument in a concrete or family slot takes the slot's type, a family its
				// parameter type (functions.md §9.1).
				switch {
				case sl.kind == slotFamily:
					target, _ = familyParamType(sl.family)
				case sl.ctype != nil:
					target = *sl.ctype
				default:
					target = sl.sig.resolved()
				}
			}
		}
		switch {
		case b.unknown[i]:
			t, err := adoptUnknownTo(s, *fc.Args[i], a.literal, target, &rargs[i], ag, params)
			if err != nil {
				return nil, nil, resolvedType{}, err
			}
			ctys[i] = t
		case b.casts[i] != nil:
			rargs[i] = hostCastNode(reg, b.casts[i], rargs[i])
			ctys[i] = b.casts[i].targetType()
			noteHostCall(params, reg, b.casts[i].fn)
		case a.numericLiteral() && !resolvedTypeEqual(a.ty, target) && target.kind != rtDecimal:
			// A bare numeric constant is re-resolved in its target type (literal adaptation).
			st, ok := resolvedToScalar(target)
			if !ok {
				return nil, nil, resolvedType{}, noFuncOverload(fc.Name)
			}
			r, t, err := resolve(s, *fc.Args[i], &st, ag, params)
			if err != nil {
				return nil, nil, resolvedType{}, err
			}
			rargs[i], ctys[i] = r, t
		case resolvedTypeEqual(a.ty, target):
			ctys[i] = target
		case a.ty.kind == rtBpchar && target.kind == rtText:
			// bpchar → text strips the trailing spaces (bpchar.md §7), as a common type's conversion.
			rargs[i], ctys[i] = bpcharToText(rargs[i]), target
		case a.ty.kind == rtArray && target.kind == rtArray:
			// An array's elements convert to the target's element type: a registered implicit cast
			// per element (a host element), or the built-in element conversion, which charges nothing.
			node, _ := convertToCommon(reg, rargs[i], a.ty, target)
			rargs[i], ctys[i] = node, target
		case isHostRegistered(a.ty) || isHostRegistered(target):
			node, _ := convertToCommon(reg, rargs[i], a.ty, target)
			rargs[i], ctys[i] = node, target
		default:
			// A value converting inside the call (an integer to a wider integer or to decimal, an f32
			// to f64), as a concrete host slot converts it (arg-coercion.md §4 "Adoption").
			ctys[i] = target
		}
	}
	sigs := make([]hostSigType, len(ctys))
	for i, t := range ctys {
		if sig, ok := sigOfResolved(t); ok && t.kind != rtNull {
			sigs[i] = sig
		} else {
			sigs[i] = noSig
		}
	}
	result, err := genericResult(fn, b, ctys)
	if err != nil {
		return nil, nil, resolvedType{}, err
	}
	return ctys, sigs, result, nil
}

// arrayOfType is the array type over element type t. An array has no array type of its own (an array
// value carries its dimensions), so an array element is PostgreSQL's 42704.
func arrayOfType(t resolvedType) (resolvedType, error) {
	if t.kind == rtArray {
		return resolvedType{}, newError(UndefinedObject, "could not find array type for data type "+rtName(t))
	}
	cp := t
	return resolvedType{kind: rtArray, elem: &cp}, nil
}

// genericResult is the result type a generic function's rule decides for a call whose arguments
// converted to ctys.
func genericResult(fn *hostFuncEntry, b genericBinding, ctys []resolvedType) (resolvedType, error) {
	if k := fn.ekernel; k != nil && k.aggregate && k.result.polymorphic != "" {
		// An engine aggregate kernel's polymorphic result is the kernel's over the call's first
		// argument (array_agg stacks an array argument one dimension deeper, as PostgreSQL's
		// array_agg(anyarray) does).
		ak := newAggregateKernel(k)
		_, rt := ak.bind(ctys[0])
		return rt, nil
	}
	r := fn.rule
	switch r.kind {
	case resultFixed:
		if r.fixed.ctype != nil {
			return *r.fixed.ctype, nil
		}
		return r.fixed.sig.resolved(), nil
	case resultSameAs:
		return ctys[r.arg], nil
	case resultPromoted:
		var common *resolvedType
		for i, sl := range fn.slots {
			if sl.kind != slotFamily {
				continue
			}
			if common == nil {
				c := ctys[i]
				common = &c
				continue
			}
			c, ok := commonType(*common, ctys[i])
			if !ok {
				return resolvedType{}, newError(DatatypeMismatch, "host function "+fn.name+": its family arguments have no common type")
			}
			common = &c
		}
		return *common, nil
	}
	switch r.poly {
	case slotAnyElement, slotAnyEnum:
		return *b.elem, nil
	case slotAnyArray:
		return arrayOfType(*b.elem)
	case slotAnyRange:
		return *b.rng, nil
	case slotAnyCompatible:
		return *b.compat, nil
	}
	return arrayOfType(*b.compat)
}

// adoptUnknownTo types an unknown-typed argument as t (functions.md §9.1, PostgreSQL's polymorphic
// unknown rule): a bare string literal (literal) is read by t's input — a scalar's, a host type's, an
// array's, a range's or an enum's — a bare $N records the type, and a bare NULL becomes the NULL of
// t. A literal no input reads (an anonymous record) is 42804.
func adoptUnknownTo(s *scope, arg exprNode, literal bool, t resolvedType, r **rExpr, ag *aggCtx, params *paramTypes) (resolvedType, error) {
	if literal {
		if st, ok := scalarOfResolved(t); ok {
			node, rt, err := resolve(s, arg, &st, ag, params)
			if err != nil {
				return resolvedType{}, err
			}
			*r = node
			return rt, nil
		}
		node, rt, ok, err := adaptStringLiteralToContainer(s, arg.Literal.Str, arg.Pos, t, params)
		if err != nil {
			return resolvedType{}, err
		}
		if !ok {
			return resolvedType{}, newError(DatatypeMismatch, "cannot read an untyped literal as type "+rtName(t))
		}
		*r = node
		return rt, nil
	}
	var ct colType
	switch {
	case t.kind == rtHost:
		ct = hostColType(t.host)
	default:
		if st, ok := scalarOfResolved(t); ok {
			ct = scalarColType(st)
		} else if c, ok := containerParamType(s, t); ok {
			ct = c
		} else {
			if arg.Kind == exprParam {
				return resolvedType{}, newError(IndeterminateDatatype, fmt.Sprintf("could not determine data type of parameter $%d", arg.Param))
			}
			return t, nil
		}
	}
	if arg.Kind != exprParam {
		return t, nil
	}
	return adoptUnknownArg(s, arg, ct, r, params)
}

// scalarOfResolved is the built-in scalar of a resolved type, the json types included; ok=false for
// a host type, a container, an enum or NULL.
func scalarOfResolved(t resolvedType) (scalarType, bool) {
	switch t.kind {
	case rtHost:
		return t.host.familyScalar()
	}
	return resolvedToScalar(t)
}

// slotPairs is a host candidate's (category, preferred) pair per slot for the unknown-position
// narrowing (host-types.md §6.2, PostgreSQL's func_select_candidate): a concrete type's own pair, a
// family slot its parameter type's, an array or range slot its category (A, R), and a polymorphic
// slot PostgreSQL's pseudo-type category P.
func slotPairs(slots []hostSlot) []catPair {
	out := make([]catPair, len(slots))
	for i, sl := range slots {
		switch {
		case sl.polymorphic():
			out[i] = catPair{cat: 'P'}
		case sl.kind == slotFamily:
			ft, _ := familyParamType(sl.family)
			out[i].cat, out[i].pref = typeCategory(ft)
		case sl.ctype != nil:
			out[i].cat, out[i].pref = typeCategory(*sl.ctype)
		default:
			out[i].cat, out[i].pref = sigCategory(sl.sig)
		}
	}
	return out
}

// ---- the checked result of a generic call ----------------------------------------------------------

// checkGenericResult checks a generic call's kernel result against the type its rule decided for the
// call (extensibility.md §4.2 "A checked result"), recursively through an array's elements, a range's
// bounds and a composite's fields: a value of another kind is 22000, an integer outside its width
// 22003, a json or jsonpath text is read through its type's input, a host value is bound to its type's
// entry and an enum label to its type's. NULL is always valid.
func checkGenericResult(fn *hostFuncEntry, out Value, t resolvedType) (Value, error) {
	v, _, ok, err := checkValueOf(out, t)
	if err != nil {
		return Value{}, err
	}
	if !ok {
		return Value{}, newError(DataException, "host function "+fn.name+" returned a value not matching its result type "+rtName(t))
	}
	return v, nil
}

// checkValueOf is checkGenericResult's walk: the value to keep (changed when the check rewrote it: a
// host value rebound, an enum label made its type's, a jsonpath canonicalized, or a container holding
// one), and ok=false for a value not of type t.
func checkValueOf(v Value, t resolvedType) (out Value, changed, ok bool, err error) {
	if v.kind == ValNull {
		return v, false, true, nil
	}
	switch t.kind {
	case rtArray:
		if v.kind != ValArray {
			return v, false, false, nil
		}
		a := v.arrayVal()
		if err := checkArrayShape(a.Dims, a.Lbounds, len(a.Elements), arrayExistingUpper); err != nil {
			return v, false, false, err
		}
		var elems []Value
		for i, el := range a.Elements {
			c, ch, ok, err := checkValueOf(el, *t.elem)
			if err != nil || !ok {
				return v, false, ok, err
			}
			if ch {
				if elems == nil {
					elems = append([]Value(nil), a.Elements...)
				}
				elems[i] = c
			}
		}
		if elems == nil {
			return v, false, true, nil
		}
		return arrayValueOf(&ArrayVal{Dims: a.Dims, Lbounds: a.Lbounds, Elements: elems}), true, true, nil
	case rtRange:
		if v.kind != ValRange {
			return v, false, false, nil
		}
		r := v.rangeVal()
		// A range's bounds are of a built-in subtype, which no check rewrites.
		for _, bound := range []*Value{r.Lower, r.Upper} {
			if bound == nil {
				continue
			}
			if _, _, ok, err := checkValueOf(*bound, *t.elem); err != nil || !ok {
				return v, false, ok, err
			}
		}
		return v, false, true, nil
	case rtComposite:
		if v.kind != ValComposite || t.comp == nil {
			return v, false, false, nil
		}
		fields := *v.composite()
		if len(fields) != len(t.comp.fields) {
			return v, false, false, nil
		}
		var out []Value
		for i, f := range fields {
			c, ch, ok, err := checkValueOf(f, t.comp.fields[i].ty)
			if err != nil || !ok {
				return v, false, ok, err
			}
			if ch {
				if out == nil {
					out = append([]Value(nil), fields...)
				}
				out[i] = c
			}
		}
		if out == nil {
			return v, false, true, nil
		}
		return CompositeValue(out), true, true, nil
	case rtEnum:
		if v.kind != ValEnum {
			return v, false, false, nil
		}
		idx, ok := t.enum.byLabel[v.enumLabel().Label]
		if !ok {
			return v, false, false, nil
		}
		return enumValue(t.enum.labels[idx]), true, true, nil
	}
	sig, sok := sigOfResolved(t)
	if !sok {
		return v, false, false, nil
	}
	if v.kind == ValHost {
		if sig.host == nil || v.hostType().name != sig.host.name {
			return v, false, false, nil
		}
		c, err := bindHost(v, sig.host)
		return c, true, err == nil, err
	}
	if !valueMatchesResult(v, sig) {
		return v, false, false, nil
	}
	if v.kind == ValInt && !sig.scalar.InRange(v.num) {
		return v, false, false, overflowErr(sig.scalar)
	}
	c, err := readHostJSONValue(v, nil)
	return c, v.kind == ValJSONPath, err == nil, err
}
