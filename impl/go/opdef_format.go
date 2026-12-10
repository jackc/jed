package jed

import "sort"

// The operator, aggregate and cast entries (spec/fileformat/format.md *Operator entry*, *Aggregate
// entry*, *Cast entry*, format v77): an operator definition (opdef.go) is a catalog tree entry of
// group 12 keyed symbol(left,right), an aggregate definition one of group 13 keyed name(arguments),
// and a cast definition one of group 14 keyed source,target; each body holds the definition.

const (
	catGroupOperator  byte = 12
	catGroupAggregate byte = 13
	catGroupCast      byte = 14
)

// catGroupMax is the highest catalog group (format v77).
const catGroupMax = catGroupCast

// The aggregate entry's flag bits (format v78; v81 bits 4-6; v82 bit 7).
const (
	aggHasInitCond  = 1 << 0
	aggHasMoving    = 1 << 1 // msfunc, minvfunc, mstype, mfinalfunc follow
	aggHasMInitCond = 1 << 2 // minitcond follows (needs aggHasMoving)
	aggHasCombine   = 1 << 3 // combinefunc follows
	aggOrderedSet   = 1 << 4 // an ordered-set aggregate: u16 direct_count follows, last
	aggHypothetical = 1 << 5 // HYPOTHETICAL (needs aggOrderedSet)
	aggFinalExtra   = 1 << 6 // FINALFUNC_EXTRA
	aggKernel       = 1 << 7 // KERNEL: the kernel's name follows, the only part (sfunc, stype, finalfunc empty)
)

// operEntryBody is an operator entry's body: the symbol, the left operand type ("" for a prefix
// operator), the right operand type, the function's name, the commutator and negator symbols (""
// for none) and the restriction selectivity class (u8: 0 opaque, 1 match, 2 matching).
func operEntryBody(d *operDef) []byte {
	out := appendString(nil, d.Name)
	out = appendString(out, d.Left)
	out = appendString(out, d.Right)
	out = appendString(out, d.Function)
	out = appendString(out, d.Commutator)
	out = appendString(out, d.Negator)
	return append(out, byte(d.Restrict))
}

// aggEntryBody is an aggregate entry's body: the name, the argument count (0 for name(*)) and types,
// the transition function's name, the state type, the final function's name ("" for none), a flags
// byte (bit0 has_initcond, bit1 has_moving, bit2 has_minitcond, bit3 has_combinefunc, bit4
// ordered_set, bit5 hypothetical, bit6 finalfunc_extra, bit7 kernel) and, in this order, each part its bit
// announces: the initial condition's text (u32 length); the moving transition, inverse transition,
// moving state type and moving final function ("" for none); the moving initial condition's text
// (u32 length); the combine function's name; an ordered-set aggregate's direct argument count (u16).
// A kernel aggregate (v82) has empty sfunc, stype and finalfunc, flags bit 7 alone, and the kernel's
// name after the flags.
func aggEntryBody(d *aggDef) []byte {
	out := appendString(nil, d.Name)
	out = appendU16(out, uint16(len(d.Args)))
	for _, a := range d.Args {
		out = appendString(out, a)
	}
	if d.Kernel != "" {
		out = appendString(out, "")
		out = appendString(out, "")
		out = appendString(out, "")
		out = append(out, aggKernel)
		return appendString(out, d.Kernel)
	}
	out = appendString(out, d.SFunc)
	out = appendString(out, d.SType)
	out = appendString(out, d.FinalFunc)
	var flags byte
	if d.InitCond != nil {
		flags |= aggHasInitCond
	}
	if d.MSFunc != "" {
		flags |= aggHasMoving
	}
	if d.MInitCond != nil {
		flags |= aggHasMInitCond
	}
	if d.CombineFunc != "" {
		flags |= aggHasCombine
	}
	if d.OrderedSet {
		flags |= aggOrderedSet
	}
	if d.Hypothetical {
		flags |= aggHypothetical
	}
	if d.FinalExtra {
		flags |= aggFinalExtra
	}
	out = append(out, flags)
	if d.InitCond != nil {
		out = appendU32(out, uint32(len(*d.InitCond)))
		out = append(out, *d.InitCond...)
	}
	if d.MSFunc != "" {
		for _, s := range []string{d.MSFunc, d.MInvFunc, d.MSType, d.MFinalFunc} {
			out = appendString(out, s)
		}
	}
	if d.MInitCond != nil {
		out = appendU32(out, uint32(len(*d.MInitCond)))
		out = append(out, *d.MInitCond...)
	}
	if d.CombineFunc != "" {
		out = appendString(out, d.CombineFunc)
	}
	if d.OrderedSet {
		out = appendU16(out, uint16(d.NumDirect))
	}
	return out
}

// castEntryBody is a cast entry's body: the source and target types, the function's name and the
// context (u8: 0 explicit, 1 assignment, 2 implicit).
func castEntryBody(d *castDef) []byte {
	out := appendString(nil, d.Source)
	out = appendString(out, d.Target)
	out = appendString(out, d.Function)
	return append(out, byte(d.Context))
}

// defEntryEnd is XX001 unless the body was read to its end and the key is the definition's.
func defEntryEnd(what string, body []byte, pos int, key, want string) error {
	if pos != len(body) {
		return newError(DataCorrupted, "a "+what+" entry's body is not the length its fields give")
	}
	if key != want {
		return newError(DataCorrupted, "a "+what+" entry's key is not its definition's")
	}
	return nil
}

// readStrings reads n u16-length strings.
func readStrings(body []byte, pos *int, n int) ([]string, error) {
	out := make([]string, n)
	for i := range out {
		s, err := readString(body, pos)
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

// decodeOperEntry decodes the operator entry keyed key (XX001 for a body that does not decode, an
// empty symbol, right type or function, a selectivity class past 2, or a key that is not the
// definition's).
func decodeOperEntry(key string, body []byte) (*operDef, error) {
	pos := 0
	f, err := readStrings(body, &pos, 6)
	if err != nil {
		return nil, err
	}
	restrict, err := readU8(body, &pos)
	if err != nil {
		return nil, err
	}
	d := &operDef{Name: f[0], Left: f[1], Right: f[2], Function: f[3], Commutator: f[4], Negator: f[5], Restrict: Selectivity(restrict)}
	if d.Name == "" || d.Right == "" || d.Function == "" {
		return nil, newError(DataCorrupted, "an operator entry has an empty symbol, operand type or function")
	}
	if restrict > byte(SelectivityMatching) {
		return nil, newError(DataCorrupted, "an operator entry's selectivity class is unknown")
	}
	return d, defEntryEnd("operator", body, pos, key, d.key())
}

// decodeAggEntry decodes the aggregate entry keyed key (XX001 for a body that does not decode, no
// arguments, an empty name, transition function or state type, unknown flag bits, or a key that is
// not the definition's; v81: an ordered-set aggregate without an aggregated argument or with a moving
// implementation, or a hypothetical one that is not ordered-set or whose last direct arguments are
// not its aggregated ones' types; v82: a kernel aggregate with another part or an empty kernel).
func decodeAggEntry(key string, body []byte) (*aggDef, error) {
	pos := 0
	d := &aggDef{}
	var err error
	if d.Name, err = readString(body, &pos); err != nil {
		return nil, err
	}
	n, err := readU16(body, &pos)
	if err != nil {
		return nil, err
	}
	if d.Args, err = readStrings(body, &pos, int(n)); err != nil {
		return nil, err
	}
	f, err := readStrings(body, &pos, 3)
	if err != nil {
		return nil, err
	}
	d.SFunc, d.SType, d.FinalFunc = f[0], f[1], f[2]
	flags, err := readU8(body, &pos)
	if err != nil {
		return nil, err
	}
	if flags&aggKernel != 0 {
		// A kernel aggregate (v82): the kernel's name is its only part.
		if flags != aggKernel || d.SFunc != "" || d.SType != "" || d.FinalFunc != "" {
			return nil, newError(DataCorrupted, "a kernel aggregate entry has another part")
		}
		if d.Kernel, err = readString(body, &pos); err != nil {
			return nil, err
		}
		if d.Name == "" || d.Kernel == "" {
			return nil, newError(DataCorrupted, "an aggregate entry has an empty name or kernel")
		}
		return d, defEntryEnd("aggregate", body, pos, key, d.key())
	}
	if flags&aggHasMInitCond != 0 && flags&aggHasMoving == 0 {
		return nil, newError(DataCorrupted, "an aggregate entry has a moving initial condition without a moving implementation")
	}
	if flags&aggHasInitCond != 0 {
		s, err := readLongString(body, &pos, "aggregate initial condition")
		if err != nil {
			return nil, err
		}
		d.InitCond = &s
	}
	if flags&aggHasMoving != 0 {
		m, err := readStrings(body, &pos, 4)
		if err != nil {
			return nil, err
		}
		d.MSFunc, d.MInvFunc, d.MSType, d.MFinalFunc = m[0], m[1], m[2], m[3]
		if d.MSFunc == "" || d.MInvFunc == "" || d.MSType == "" {
			return nil, newError(DataCorrupted, "an aggregate entry has an empty moving transition, inverse transition or moving state type")
		}
	}
	if flags&aggHasMInitCond != 0 {
		s, err := readLongString(body, &pos, "aggregate moving initial condition")
		if err != nil {
			return nil, err
		}
		d.MInitCond = &s
	}
	if flags&aggHasCombine != 0 {
		if d.CombineFunc, err = readString(body, &pos); err != nil {
			return nil, err
		}
		if d.CombineFunc == "" {
			return nil, newError(DataCorrupted, "an aggregate entry has an empty combine function")
		}
	}
	d.Hypothetical, d.FinalExtra = flags&aggHypothetical != 0, flags&aggFinalExtra != 0
	if flags&aggOrderedSet != 0 {
		nd, err := readU16(body, &pos)
		if err != nil {
			return nil, err
		}
		d.OrderedSet, d.NumDirect = true, int(nd)
		if d.NumDirect >= len(d.Args) {
			return nil, newError(DataCorrupted, "an ordered-set aggregate entry has no aggregated argument")
		}
		if flags&aggHasMoving != 0 {
			return nil, newError(DataCorrupted, "an ordered-set aggregate entry has a moving implementation")
		}
	}
	if d.Hypothetical {
		nagg := len(d.Args) - d.NumDirect
		ok := d.OrderedSet && d.NumDirect >= nagg
		for i := 0; ok && i < nagg; i++ {
			ok = d.Args[d.NumDirect-nagg+i] == d.Args[d.NumDirect+i]
		}
		if !ok {
			return nil, newError(DataCorrupted, "a hypothetical-set aggregate entry's direct arguments do not match its aggregated arguments")
		}
	}
	if d.Name == "" || d.SFunc == "" || d.SType == "" {
		return nil, newError(DataCorrupted, "an aggregate entry has an empty name, transition function or state type")
	}
	return d, defEntryEnd("aggregate", body, pos, key, d.key())
}

// decodeCastEntry decodes the cast entry keyed key (XX001 for a body that does not decode, an empty
// type or function, a context past 2, or a key that is not the definition's).
func decodeCastEntry(key string, body []byte) (*castDef, error) {
	pos := 0
	f, err := readStrings(body, &pos, 3)
	if err != nil {
		return nil, err
	}
	ctx, err := readU8(body, &pos)
	if err != nil {
		return nil, err
	}
	d := &castDef{Source: f[0], Target: f[1], Function: f[2], Context: CastContext(ctx)}
	if d.Source == "" || d.Target == "" || d.Function == "" {
		return nil, newError(DataCorrupted, "a cast entry has an empty type or function")
	}
	if ctx > byte(CastImplicit) {
		return nil, newError(DataCorrupted, "a cast entry's context is unknown")
	}
	return d, defEntryEnd("cast", body, pos, key, d.key())
}

// installLoadedDefinitions adds the operator, aggregate and cast definitions a load read, after the
// function definitions: each type a definition names must exist in the file or the environment
// (XX001 otherwise). The functions are not looked for — a definition whose function the environment
// lacks is left out of the database's registry view, as a function whose kernel is missing is
// unavailable (builtin-registration.md D12 item 7).
func installLoadedDefinitions(snap *snapshot, entries []catEntry) error {
	known := func(what string, types ...string) error {
		for _, t := range types {
			if t == "" {
				continue
			}
			if _, err := snap.funcType(t); err != nil {
				return newError(DataCorrupted, what+" names a type the file does not hold: "+t)
			}
		}
		return nil
	}
	for _, e := range entries {
		group, key, _, err := catSplitKey(e.key)
		if err != nil {
			return err
		}
		switch group {
		case catGroupOperator:
			d, err := decodeOperEntry(key, e.body)
			if err != nil {
				return err
			}
			if err := known("operator "+d.display(), d.Left, d.Right); err != nil {
				return err
			}
			if snap.operators == nil {
				snap.operators = map[string]*operDef{}
			}
			snap.operators[key] = d
		case catGroupAggregate:
			d, err := decodeAggEntry(key, e.body)
			if err != nil {
				return err
			}
			if err := known("aggregate "+d.display(), append([]string{d.SType}, d.Args...)...); err != nil {
				return err
			}
			if snap.aggregates == nil {
				snap.aggregates = map[string]*aggDef{}
			}
			snap.aggregates[key] = d
		case catGroupCast:
			d, err := decodeCastEntry(key, e.body)
			if err != nil {
				return err
			}
			if err := known(d.display(), d.Source, d.Target); err != nil {
				return err
			}
			if snap.casts == nil {
				snap.casts = map[string]*castDef{}
			}
			snap.casts[key] = d
		}
	}
	return nil
}

// catDefEntries are the operator, aggregate and cast entries of a full catalog write.
func (s *snapshot) catDefEntries() []catEntry {
	var out []catEntry
	for _, d := range s.operatorsSorted() {
		out = append(out, catEntry{key: catKey(catGroupOperator, d.key()), body: operEntryBody(d)})
	}
	for _, d := range s.aggregatesSorted() {
		out = append(out, catEntry{key: catKey(catGroupAggregate, d.key()), body: aggEntryBody(d)})
	}
	for _, d := range s.castsSorted() {
		out = append(out, catEntry{key: catKey(catGroupCast, d.key()), body: castEntryBody(d)})
	}
	return out
}

// syncDefs writes the edits that bring a tree holding have (keyed as group's entries) to want: a put
// for each new or changed definition, a delete for each removed one. It reports a change.
func syncDefs[T any](group byte, have, want map[string]*T, body func(*T) []byte, one func(group byte, name string, present bool, body func() []byte) error) (bool, error) {
	changed := len(have) != len(want)
	for _, key := range sortedKeys(want) {
		d := want[key]
		if have[key] != d {
			changed = true
			if err := one(group, key, true, func() []byte { return body(d) }); err != nil {
				return false, err
			}
		}
	}
	for _, key := range sortedKeys(have) {
		if want[key] == nil {
			changed = true
			if err := one(group, key, false, nil); err != nil {
				return false, err
			}
		}
	}
	return changed, nil
}

// sortedKeys is m's keys in ascending byte order.
func sortedKeys[T any](m map[string]*T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
