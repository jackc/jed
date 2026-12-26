package jed

// The per-file type directory (format v74; spec/fileformat/format.md *Type directory entry* and
// *Type reference*; spec/design/layout-classes.md §13.8). Catalog group 10 holds one entry per scalar
// type the catalog's references name, preloaded or registered, keyed by the type's name; a reference
// is code 26 ‖ u16 index ‖ i32 typmod, the index the entry's rank in name order. The directory is a
// function of the catalog: the encoder collects it from the references (a first pass of the entry
// encoders that writes nothing), and the loader resolves it against the registry once per open.

import (
	"bytes"
	"fmt"
	"sort"
)

// typeRefScalar is the type reference code of a scalar type: u16 directory index ‖ i32 typmod
// (format.md *Type reference*).
const typeRefScalar byte = 26

// preloadedTypeVersion is the version every preloaded type records (layout-classes.md §13.8 item 3).
const preloadedTypeVersion uint32 = 1

// typeDirFlagPairs is a directory entry's flags bit 5: class-rule pairs follow (§13.8 item 6).
const typeDirFlagPairs = 0x20

// typeDirIdent is the identity a directory entry records: everything but its pairs.
type typeDirIdent struct {
	name        string
	componentID string
	version     uint32
	classCode   uint8
	width       uint8 // bytes(n)'s n; 0 for every other class
	flags       uint8 // bits 0–4 the kind (host-types.md §2.3), bit 6 the type's own GiST opclass, bit 7 decimal_io's typmod packing
}

// typeDirPair is one class-rule pair: a typmod the file's references use whose class is not the
// entry's (layout-classes.md §13.8 item 6).
type typeDirPair struct {
	typmod    int32
	classCode uint8
	width     uint8
}

// dirWidth is a class's recorded width: n for bytes(n), 0 for any other class.
func dirWidth(code, width uint8) uint8 {
	if hostClassOfCode[code] == layoutBytes {
		return width
	}
	return 0
}

// preloadedDirIdent is a preloaded type's directory identity: the reserved empty component id,
// version 1, its class and its scalars.toml rules as flags (§13.8 item 3).
func preloadedDirIdent(e *hostTypeEntry) typeDirIdent {
	return typeDirIdent{name: e.name, version: preloadedTypeVersion, classCode: e.classCode, width: dirWidth(e.classCode, e.width), flags: e.dirFlags}
}

// entryDirIdent is a host entry's directory identity (a registered type, a placeholder, or a persisted
// signature's detached entry): its name, component, version, registered class, kind and GiST flag.
func entryDirIdent(e *hostTypeEntry) typeDirIdent {
	if e.preloaded() {
		return preloadedDirIdent(e)
	}
	flags := e.kind
	if e.ownGist() {
		flags |= hostFlagGist
	}
	if e.decPack {
		flags |= hostFlagDecPack
	}
	return typeDirIdent{name: e.name, componentID: e.componentID, version: e.version, classCode: e.classCode, width: dirWidth(e.classCode, e.width), flags: flags}
}

// preloadedFlags are a preloaded type's directory flags from its scalars.toml rules (§13.8 item 3):
// bits 0–2 for a custom equality, order and key, bits 3–4 for no equality and no order.
func preloadedFlags(row scalarLayoutRow) uint8 {
	var f uint8
	if row.equality == ruleCustom {
		f |= 0x01
	}
	if row.order == ruleCustom {
		f |= 0x02
	}
	if row.key == ruleCustom {
		f |= 0x04
	}
	if row.equality == ruleNone {
		f |= 0x08
	}
	if row.order == ruleNone {
		f |= 0x10
	}
	return f
}

// ---- typmod packings of the preloaded types (§13.8 item 5) --------------------------------------

// The preloaded types that take a typmod pack it into the reference's i32 and back. Each entry carries
// its own pair (hostTypeEntry.packTypmod, unpackTypmod), from its type codec's typmod
// (spec/functions/kernels.toml [[codec]], engine_codec.go); an entry without one takes no typmod.

// packLengthTypmod is text's, varchar's and bpchar's: the length n.
func packLengthTypmod(tm typmod) int32 {
	if tm.VarcharLen == nil {
		return -1
	}
	return int32(*tm.VarcharLen)
}

func unpackLengthTypmod(v int32) (typmod, bool) {
	if v < 1 || uint64(v) > maxVarcharLen {
		return typmod{}, false
	}
	n := uint32(v)
	return typmod{VarcharLen: &n}, true
}

// packDecimalTypmod is decimal's: p << 16 | (s & 0xFFFF), s as an i16.
func packDecimalTypmod(tm typmod) int32 {
	if tm.Decimal == nil {
		return -1
	}
	return int32(uint32(tm.Decimal.Precision)<<16 | uint32(uint16(tm.Decimal.Scale)))
}

func unpackDecimalTypmod(v int32) (typmod, bool) {
	p := uint16(uint32(v) >> 16)
	s := int16(uint16(uint32(v)))
	if v < 0 || p < 1 || p > maxPrecision || s < -maxPrecision || s > maxPrecision {
		return typmod{}, false
	}
	return typmod{Decimal: &decimalTypmod{Precision: p, Scale: s}}, true
}

// packPrecisionTypmod is timestamp's, timestamptz's and time's: the fractional-second precision.
func packPrecisionTypmod(tm typmod) int32 {
	if tm.Temporal == nil || tm.Temporal.Precision == noTemporalPrecision {
		return -1
	}
	return int32(tm.Temporal.Precision)
}

func unpackPrecisionTypmod(v int32) (typmod, bool) {
	if v < 0 || v > maxTimestampPrecision {
		return typmod{}, false
	}
	return typmod{Temporal: &temporalTypmod{Precision: uint8(v)}}, true
}

// intervalNoPrecision is the low half of interval's typmod when it has no precision.
const intervalNoPrecision = 0xFFFF

// packIntervalTypmod is interval's: fields << 16 | precision, the fields its datetime_units.toml
// qualifier code (0 for none) and 0xFFFF for no precision; neither is −1.
func packIntervalTypmod(tm typmod) int32 {
	t := tm.Temporal
	if t == nil {
		return -1
	}
	prec := uint32(intervalNoPrecision)
	if t.Precision != noTemporalPrecision {
		prec = uint32(t.Precision)
	}
	if t.Fields == 0 && prec == intervalNoPrecision {
		return -1
	}
	return int32(uint32(t.Fields)<<16 | prec)
}

func unpackIntervalTypmod(v int32) (typmod, bool) {
	if v < 0 {
		return typmod{}, false
	}
	fields, prec := uint32(v)>>16, uint32(v)&0xFFFF
	if fields > 0xFF || (prec != intervalNoPrecision && prec > maxTimestampPrecision) || (fields == 0 && prec == intervalNoPrecision) {
		return typmod{}, false
	}
	if fields != 0 {
		q, ok := intervalQualifierByCode(uint8(fields))
		if !ok || (prec != intervalNoPrecision && q.least != "second") {
			return typmod{}, false
		}
	}
	p := noTemporalPrecision
	if prec != intervalNoPrecision {
		p = uint8(prec)
	}
	return typmod{Temporal: &temporalTypmod{Fields: uint8(fields), Precision: p}}, true
}

// typmodOf is the reference typmod of a preloaded type's use declared with tm: −1 for a type that
// takes none.
func (e *hostTypeEntry) typmodOf(tm typmod) int32 {
	if e.packTypmod == nil {
		return -1
	}
	return e.packTypmod(tm)
}

// ---- encoding -------------------------------------------------------------------------------------

// typeDirWriter writes the catalog's type references. A collecting writer (newTypeDirCollector)
// records each reference's type and the typmods it uses, and writes index 0; the writer it builds
// (build) writes each reference's directory index.
type typeDirWriter struct {
	collect bool
	uses    map[string]*typeDirUse
	index   map[string]uint16
	err     error
}

// typeDirUse is one type a collecting writer met: its identity and its class-rule pairs.
type typeDirUse struct {
	ident typeDirIdent
	pairs map[int32]typeDirPair
}

func newTypeDirCollector() *typeDirWriter {
	return &typeDirWriter{collect: true, uses: map[string]*typeDirUse{}}
}

// ref appends one scalar type reference: code 26 ‖ u16 index ‖ i32 typmod. useCode and useWidth are
// the class this use stores in (a class rule's at a typmod, layout-classes.md §13.7 7i).
func (w *typeDirWriter) ref(out []byte, id typeDirIdent, tm int32, useCode, useWidth uint8) []byte {
	out = append(out, typeRefScalar)
	if !w.collect {
		i, ok := w.index[id.name]
		if !ok {
			panic("BUG: a type reference the directory did not collect: " + id.name)
		}
		out = appendU16(out, i)
		return appendU32(out, uint32(tm))
	}
	u := w.uses[id.name]
	if u == nil {
		u = &typeDirUse{ident: id}
		w.uses[id.name] = u
	} else if u.ident != id && w.err == nil {
		// One file records one identity per name (layout-classes.md §13.8 item 2): a statement that
		// adds a use of a registered type while the file holds an unavailable one of that name fails.
		w.err = newError(CollationVersionMismatch, fmt.Sprintf("type \"%s\" is not available: the database records another component, version or layout for it", id.name))
	}
	useWidth = dirWidth(useCode, useWidth)
	if tm >= 0 && (useCode != id.classCode || useWidth != id.width) {
		if u.pairs == nil {
			u.pairs = map[int32]typeDirPair{}
		}
		p := typeDirPair{typmod: tm, classCode: useCode, width: useWidth}
		if prev, ok := u.pairs[tm]; ok && prev != p && w.err == nil {
			w.err = newError(CollationVersionMismatch, fmt.Sprintf("type \"%s\" is not available: the database records two classes for one type modifier", id.name))
		}
		u.pairs[tm] = p
	}
	out = appendU16(out, 0)
	return appendU32(out, uint32(tm))
}

// typeRef appends the reference of a scalar type t (an inline preloaded type, a body-held preloaded
// type, or a host type) declared with typmod tm.
func (w *typeDirWriter) typeRef(out []byte, t dataType, tm typmod) []byte {
	if t.Scalar != scalarNone {
		e := preloadedOfScalar(t.Scalar)
		if e == nil {
			panic("BUG: a scalar with no preloaded type: " + t.Scalar.CanonicalName())
		}
		return w.ref(out, preloadedDirIdent(e), e.typmodOf(tm), e.classCode, e.width)
	}
	h := t.Host
	if h == nil {
		panic("BUG: a type reference to a non-scalar type")
	}
	if h.preloaded() {
		e := h.entry
		return w.ref(out, preloadedDirIdent(e), e.typmodOf(tm), e.classCode, e.width)
	}
	var id typeDirIdent
	if h.entry != nil {
		id = entryDirIdent(h.entry)
	} else {
		flags := h.Kind
		if h.Gist {
			flags |= hostFlagGist
		}
		if h.DecPack {
			flags |= hostFlagDecPack
		}
		id = typeDirIdent{name: h.Name, componentID: h.ComponentID, version: h.Version, classCode: h.ClassCode, width: dirWidth(h.ClassCode, h.Width), flags: flags}
	}
	tmv := int32(-1)
	if h.Typmod != nil {
		tmv = *h.Typmod
	}
	return w.ref(out, id, tmv, h.ClassCode, h.Width)
}

// sigRef appends a persisted function signature's type: a reference with no typmod.
func (w *typeDirWriter) sigRef(out []byte, t hostSigType) []byte {
	if t.host != nil {
		return w.ref(out, entryDirIdent(t.host), -1, t.host.classCode, t.host.width)
	}
	e := preloadedOfScalar(t.scalar)
	if e == nil {
		panic("BUG: a signature scalar with no preloaded type: " + t.scalar.CanonicalName())
	}
	return w.ref(out, preloadedDirIdent(e), -1, e.classCode, e.width)
}

// build is the writer that writes the directory the collector met, and the directory's entries in
// key order. A directory past 65535 types is 0A000.
func (w *typeDirWriter) build() (*typeDirWriter, []catEntry, error) {
	if w.err != nil {
		return nil, nil, w.err
	}
	names := make([]string, 0, len(w.uses))
	for n := range w.uses {
		names = append(names, n)
	}
	// The group's key order is the names' byte order (name_key preserves it).
	sort.Strings(names)
	if len(names) > 0xFFFF {
		return nil, nil, newError(FeatureNotSupported, "a database may reference at most 65535 scalar types")
	}
	out := &typeDirWriter{index: make(map[string]uint16, len(names))}
	entries := make([]catEntry, len(names))
	for i, n := range names {
		u := w.uses[n]
		out.index[n] = uint16(i)
		pairs := make([]typeDirPair, 0, len(u.pairs))
		for _, p := range u.pairs {
			pairs = append(pairs, p)
		}
		sort.Slice(pairs, func(a, b int) bool { return pairs[a].typmod < pairs[b].typmod })
		entries[i] = catEntry{key: catKey(catGroupTypeDir, n), body: typeDirEntryBody(u.ident, pairs)}
	}
	return out, entries, nil
}

// writerOf is the writer of a directory whose entries are given (a loaded one): each name's index is
// its rank.
func typeDirWriterOf(entries []catEntry) *typeDirWriter {
	w := &typeDirWriter{index: make(map[string]uint16, len(entries))}
	for i, e := range entries {
		_, name, _, _ := catSplitKey(e.key)
		w.index[name] = uint16(i)
	}
	return w
}

// appendDirClass appends u8 class ‖ u8 n (class bytes only).
func appendDirClass(out []byte, code, width uint8) []byte {
	out = append(out, code)
	if hostClassOfCode[code] == layoutBytes {
		out = append(out, width)
	}
	return out
}

// typeDirEntryBody is a directory entry's body (format.md *Type directory entry*): u16 component_len ‖
// component_id ‖ u32 version ‖ u8 class ‖ u8 n (bytes only) ‖ u8 flags ‖ (bit 5) u16 pair_count ‖ per
// pair i32 typmod ‖ u8 class ‖ u8 n (bytes only).
func typeDirEntryBody(id typeDirIdent, pairs []typeDirPair) []byte {
	out := appendString(nil, id.componentID)
	out = appendU32(out, id.version)
	out = appendDirClass(out, id.classCode, id.width)
	flags := id.flags
	if len(pairs) > 0 {
		flags |= typeDirFlagPairs
	}
	out = append(out, flags)
	if len(pairs) == 0 {
		return out
	}
	out = appendU16(out, uint16(len(pairs)))
	for _, p := range pairs {
		out = appendU32(out, uint32(p.typmod))
		out = appendDirClass(out, p.classCode, p.width)
	}
	return out
}

// typeDirectory collects the directory of the snapshot's catalog: every scalar type its table
// definitions, composite types and domains reference. It returns the writer of that directory and
// its entries in key order.
func (s *snapshot) typeDirectory(pcap pageCap) (*typeDirWriter, []catEntry, error) {
	c := newTypeDirCollector()
	for _, ct := range s.compositeTypesSorted() {
		compositeTypeEntryBytes(ct, c)
	}
	for _, d := range s.domainsSorted() {
		domainEntryBody(d, c)
	}
	for _, t := range s.tables {
		tableEntryBytes(t, pcap, symChainRef{}, c)
	}
	return c.build()
}

// catEntriesEqual reports two entry lists with the same keys and bodies.
func catEntriesEqual(a, b []catEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i].key, b[i].key) || !bytes.Equal(a[i].body, b[i].body) {
			return false
		}
	}
	return true
}

// ---- loading --------------------------------------------------------------------------------------

// typeDirSlot is one loaded directory entry, resolved against the handle's registry.
type typeDirSlot struct {
	typeDirIdent
	pairs []typeDirPair
	// entry is the resolved type: the preloaded entry (inline set when its values stay inline), the
	// registered entry, or an unavailable placeholder.
	entry     *hostTypeEntry
	preloaded bool
	// registered is the registered entry the identity and pairs matched, still subject to the checks
	// the references decide (finish); nil otherwise.
	registered *hostTypeEntry
	// typmods are the typmods the file's references use with the type; refs its host references, bound
	// to entry once the directory is final.
	typmods map[int32]bool
	refs    []*hostTypeRef
	// used is set by the first reference read through the slot; an entry no reference uses is XX001.
	used bool
}

// typeDirLoad is a file's directory as the loader resolves it.
type typeDirLoad struct {
	slots []*typeDirSlot
	reg   *hostRegistry
}

// preloadedByName is every preloaded type by its name (its scalars.toml id).
var preloadedByName = func() map[string]*hostTypeEntry {
	m := map[string]*hostTypeEntry{}
	for _, e := range preloadedEntries {
		m[e.name] = e
	}
	return m
}()

// readDirClass reads u8 class ‖ u8 n (bytes only); a class code no class has, or bytes(0), is XX001.
func readDirClass(buf []byte, pos *int) (code, width uint8, err error) {
	if code, err = readU8(buf, pos); err != nil {
		return 0, 0, err
	}
	if !layoutClassCodeKnown(code) {
		return 0, 0, newError(DataCorrupted, "a type directory entry names an unknown layout class")
	}
	if hostClassOfCode[code] == layoutBytes {
		if width, err = readU8(buf, pos); err != nil {
			return 0, 0, err
		}
		if width == 0 {
			return 0, 0, newError(DataCorrupted, "a type directory entry names bytes(0)")
		}
	}
	return code, width, nil
}

// layoutClassCodeKnown reports a code some layout class has.
func layoutClassCodeKnown(code uint8) bool {
	for _, c := range layoutClasses {
		if c.code == code {
			return true
		}
	}
	return false
}

// sameLane reports whether two classes hold one value form: both integer classes, or both bytes classes
// (bytes(n), varbytes) — the classes a class rule may name (layout-classes.md §13.7 7i item 2).
func sameLane(a, b uint8) bool {
	ca, cb := hostClassOfCode[a], hostClassOfCode[b]
	if layoutClasses[ca].integer {
		return layoutClasses[cb].integer
	}
	return (ca == layoutBytes || ca == layoutVarbytes) && (cb == layoutBytes || cb == layoutVarbytes)
}

// decodeTypeDirEntry decodes one directory entry's body, validating it as format.md *Type directory
// entry* says.
func decodeTypeDirEntry(name string, body []byte) (*typeDirSlot, error) {
	bad := func(msg string) (*typeDirSlot, error) {
		return nil, newError(DataCorrupted, "type directory entry "+name+": "+msg)
	}
	pos := 0
	comp, err := readString(body, &pos)
	if err != nil {
		return nil, err
	}
	version, err := readU32(body, &pos)
	if err != nil {
		return nil, err
	}
	code, width, err := readDirClass(body, &pos)
	if err != nil {
		return nil, err
	}
	flags, err := readU8(body, &pos)
	if err != nil {
		return nil, err
	}
	s := &typeDirSlot{typeDirIdent: typeDirIdent{name: name, componentID: comp, version: version, classCode: code, width: width, flags: flags &^ typeDirFlagPairs}, typmods: map[int32]bool{}}
	if !isHostTypeName(name) {
		return bad("not a type name")
	}
	if comp != "" && (builtinTypeName(name) || !hostClassCodeOK[code]) {
		return bad("a host type with a built-in name or a class a host may not claim")
	}
	kind := flags & hostKindMask
	if !hostKindOK(kind, code) || (flags&hostFlagGist != 0 && !hostGistClass(hostClassOfCode[code])) ||
		// Bit 7 (v89): a decimal-class host type naming decimal_io (builtin-registration.md §7 step 7f).
		(flags&hostFlagDecPack != 0 && (comp == "" || hostClassOfCode[code] != layoutDecimal)) {
		return bad("invalid flags")
	}
	if flags&typeDirFlagPairs != 0 {
		if kind != hostKindClass || flags&hostFlagGist != 0 {
			return bad("class-rule pairs on a type that takes no class rule")
		}
		n, err := readU16(body, &pos)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return bad("an empty class-rule pair list")
		}
		for i := uint16(0); i < n; i++ {
			raw, err := readU32(body, &pos)
			if err != nil {
				return nil, err
			}
			pc, pw, err := readDirClass(body, &pos)
			if err != nil {
				return nil, err
			}
			tm := int32(raw)
			if tm < 0 || (i > 0 && tm <= s.pairs[i-1].typmod) {
				return bad("class-rule pairs out of order")
			}
			if (pc == code && pw == width) || !sameLane(code, pc) || !hostClassCodeOK[pc] {
				return bad("a class-rule pair outside the type's value form")
			}
			s.pairs = append(s.pairs, typeDirPair{typmod: tm, classCode: pc, width: pw})
		}
	}
	if pos != len(body) {
		return bad("trailing bytes")
	}
	return s, nil
}

// loadTypeDirectory decodes the directory entries (in key order) and resolves each against reg once
// (layout-classes.md §13.8 item 7). The checks its references decide wait for finish.
func loadTypeDirectory(entries []catEntry, reg *hostRegistry) (*typeDirLoad, error) {
	ld := &typeDirLoad{reg: reg}
	for _, e := range entries {
		_, name, _, err := catSplitKey(e.key)
		if err != nil {
			return nil, err
		}
		s, err := decodeTypeDirEntry(name, e.body)
		if err != nil {
			return nil, err
		}
		if err := ld.resolve(s); err != nil {
			return nil, err
		}
		ld.slots = append(ld.slots, s)
	}
	return ld, nil
}

// resolve binds a slot to the preloaded type of its name, a registered type, or a placeholder.
func (ld *typeDirLoad) resolve(s *typeDirSlot) error {
	if s.componentID == "" {
		e := preloadedByName[s.name]
		if e != nil && s.typeDirIdent == preloadedDirIdent(e) && len(s.pairs) == 0 {
			s.entry, s.preloaded = e, true
			return nil
		}
		reason := "it is not a type of this version of jed"
		if e != nil && s.version != preloadedTypeVersion {
			reason = fmt.Sprintf("the database was written with version %d, but version %d is preloaded", s.version, preloadedTypeVersion)
		} else if e != nil {
			reason = fmt.Sprintf("the database was written with layout %s, but layout %s is preloaded",
				hostLayoutName(s.classCode, s.width, s.flags&hostFlagGist != 0, s.flags&hostKindMask)+decPackName(s.flags&hostFlagDecPack != 0), hostLayoutName(e.classCode, e.width, false, e.dirFlags&hostKindMask))
		}
		if !hostClassCodeOK[s.classCode] {
			// A placeholder holds a value form a host may claim (format.md *Load*); from format 83
			// a host may claim every class, so no entry reaches here.
			return newError(CollationVersionMismatch, fmt.Sprintf("type \"%s\" is not available: %s", s.name, reason))
		}
		s.entry = ld.placeholder(s, reason)
		return nil
	}
	e := ld.reg.hostType(s.name)
	switch {
	case e == nil:
		s.entry = ld.placeholder(s, "it is not registered")
	case e.componentID != s.componentID || e.version != s.version:
		s.entry = ld.placeholder(s, fmt.Sprintf("the database was written with component \"%s\" version %d, but component \"%s\" version %d is registered",
			s.componentID, s.version, e.componentID, e.version))
	case entryDirIdent(e) != s.typeDirIdent:
		s.entry = ld.placeholder(s, fmt.Sprintf("the database was written with layout %s, but layout %s is registered",
			hostLayoutName(s.classCode, s.width, s.flags&hostFlagGist != 0, s.flags&hostKindMask)+decPackName(s.flags&hostFlagDecPack != 0), hostLayoutName(e.classCode, e.width, e.ownGist(), e.kind)+decPackName(e.decPack)))
	default:
		for _, p := range s.pairs {
			if r := ld.useMismatch(e, p.typmod, p.classCode, p.width); r != "" {
				s.entry = ld.placeholder(s, r)
				return nil
			}
		}
		s.entry, s.registered = e, e
	}
	return nil
}

// useMismatch is the reason a use of registered type e with typmod tm recorded in class code (width)
// makes the type unavailable, or "" when the registration gives that class (host-types.md §9).
func (ld *typeDirLoad) useMismatch(e *hostTypeEntry, tm int32, code, width uint8) string {
	if !e.hasTypmod() {
		return "the database was written with a type modifier, but the registered type takes none"
	}
	uc, uw, ok := e.useClass(&tm)
	if ok && uc == code && dirWidth(uc, uw) == width {
		return ""
	}
	if !ok {
		uc, uw = e.classCode, e.width
	}
	return fmt.Sprintf("the database was written with layout %s, but layout %s is registered",
		hostLayoutName(code, width, e.ownGist(), e.kind), hostLayoutName(uc, uw, e.ownGist(), e.kind))
}

// placeholder is the unavailable entry of a slot's identity, shared through the registry's cache.
func (ld *typeDirLoad) placeholder(s *typeDirSlot, reason string) *hostTypeEntry {
	mk := func() *hostTypeEntry {
		return &hostTypeEntry{
			name: s.name, componentID: s.componentID, version: s.version, classCode: s.classCode, width: s.width,
			gistFlag: s.flags&hostFlagGist != 0, decPack: s.flags&hostFlagDecPack != 0, kind: s.flags & hostKindMask, unavailable: reason,
		}
	}
	r := ld.reg
	if r == nil {
		return mk()
	}
	key := fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%d\x00%d\x00%s", s.name, s.componentID, s.version, s.classCode, s.width, s.flags, reason)
	r.ph.mu.Lock()
	defer r.ph.mu.Unlock()
	if p := r.ph.m[key]; p != nil {
		return p
	}
	p := mk()
	if r.ph.m == nil {
		r.ph.m = map[string]*hostTypeEntry{}
	}
	r.ph.m[key] = p
	return p
}

// readSlot reads a reference's u16 index ‖ i32 typmod (its code already read).
func (ld *typeDirLoad) readSlot(buf []byte, pos *int) (*typeDirSlot, int32, error) {
	i, err := readU16(buf, pos)
	if err != nil {
		return nil, 0, err
	}
	raw, err := readU32(buf, pos)
	if err != nil {
		return nil, 0, err
	}
	if int(i) >= len(ld.slots) {
		return nil, 0, newError(DataCorrupted, "a type reference past the type directory")
	}
	tm := int32(raw)
	if tm < -1 {
		return nil, 0, newError(DataCorrupted, "a negative type modifier")
	}
	ld.slots[i].used = true
	return ld.slots[i], tm, nil
}

// readType reads a scalar reference (its code 26 already read) as the type and typmod a column, field,
// array element or domain base declares.
func (ld *typeDirLoad) readType(buf []byte, pos *int) (dataType, typmod, error) {
	s, tm, err := ld.readSlot(buf, pos)
	if err != nil {
		return dataType{}, typmod{}, err
	}
	if s.preloaded {
		e := s.entry
		var t typmod
		if tm != -1 {
			ok := false
			if e.unpackTypmod != nil {
				t, ok = e.unpackTypmod(tm)
			}
			if !ok {
				return dataType{}, typmod{}, newError(DataCorrupted, "invalid type modifier for type "+e.name)
			}
		}
		return hostT(e), t, nil
	}
	code, width := s.classCode, s.width
	ref := &hostTypeRef{Name: s.name, ComponentID: s.componentID, Version: s.version, Gist: s.flags&hostFlagGist != 0, DecPack: s.flags&hostFlagDecPack != 0, Kind: s.flags & hostKindMask}
	if tm >= 0 && ref.DecPack {
		// A use of a decimal_io type records numeric(p,s)'s packing, which decides its slot (v89).
		if _, ok := unpackDecimalTypmod(tm); !ok {
			return dataType{}, typmod{}, newError(DataCorrupted, "invalid type modifier for type "+s.name)
		}
	}
	if tm >= 0 {
		v := tm
		ref.Typmod = &v
		s.typmods[tm] = true
		for _, p := range s.pairs {
			if p.typmod == tm {
				code, width = p.classCode, p.width
			}
		}
	}
	ref.ClassCode, ref.Width = code, width
	s.refs = append(s.refs, ref)
	return dataType{Host: ref, Scalar: scalarNone}, typmod{}, nil
}

// readRangeElement reads a range's element reference (its code 26 already read): one of the six range
// subtypes, available and with no typmod.
func (ld *typeDirLoad) readRangeElement(buf []byte, pos *int) (dataType, error) {
	s, tm, err := ld.readSlot(buf, pos)
	if err != nil {
		return dataType{}, err
	}
	if !s.preloaded {
		if s.componentID == "" && s.entry != nil && s.entry.unavailable != "" {
			// A range over an unavailable type cannot be represented (format.md *Load*).
			return dataType{}, s.entry.unavailableErr()
		}
		return dataType{}, newError(DataCorrupted, "a range element that is not a range subtype")
	}
	// The element is the range's element type, named by its entry (a scalar or a scalarless
	// built-in, builtin-registration.md §7 step 6c item 5).
	elem, ok := rangeElemNamed(s.entry.name)
	if tm != -1 || (!ok && !s.entry.scalarMember()) {
		return dataType{}, newError(DataCorrupted, "a range element with a type modifier or of no range subtype")
	}
	if !ok {
		return dataType{}, newError(DataCorrupted, "type code is not a valid range element subtype")
	}
	return elem.dataType(), nil
}

// readSig reads a persisted function signature's type reference (code 26 included): no typmod. A host
// type decodes to a detached entry. Its name selects the overload and
// its directory identity verifies the implementation (extensibility.md §8.0).
func (ld *typeDirLoad) readSig(buf []byte, pos *int) (hostSigType, error) {
	code, err := readU8(buf, pos)
	if err != nil {
		return hostSigType{}, err
	}
	if code != typeRefScalar {
		return hostSigType{}, newError(DataCorrupted, "invalid host-dep type reference")
	}
	s, tm, err := ld.readSlot(buf, pos)
	if err != nil {
		return hostSigType{}, err
	}
	if tm != -1 {
		return hostSigType{}, newError(DataCorrupted, "a type modifier in a function signature")
	}
	if s.preloaded {
		return hostSig(s.entry), nil
	}
	return hostSig(&hostTypeEntry{
		name: s.name, componentID: s.componentID, version: s.version, classCode: s.classCode, width: s.width,
		gistFlag: s.flags&hostFlagGist != 0, decPack: s.flags&hostFlagDecPack != 0, kind: s.flags & hostKindMask, unavailable: "a persisted signature",
	}), nil
}

// finish completes resolution once every reference is read: a registered type whose references use a
// typmod it takes none of, or a typmod its rule maps to another class than the entry's, is unavailable;
// an entry or a pair no reference uses is XX001. Then every host reference is bound to its slot's
// entry.
func (ld *typeDirLoad) finish() error {
	for _, s := range ld.slots {
		if !s.used {
			return newError(DataCorrupted, "type directory entry "+s.name+": no reference uses it")
		}
		for _, p := range s.pairs {
			if !s.typmods[p.typmod] {
				return newError(DataCorrupted, "type directory entry "+s.name+": a class-rule pair no reference uses")
			}
		}
		if e := s.registered; e != nil {
			tms := make([]int32, 0, len(s.typmods))
			for t := range s.typmods {
				tms = append(tms, t)
			}
			sort.Slice(tms, func(i, j int) bool { return tms[i] < tms[j] })
			for _, t := range tms {
				code, width := s.classCode, s.width
				for _, p := range s.pairs {
					if p.typmod == t {
						code, width = p.classCode, p.width
					}
				}
				if r := ld.useMismatch(e, t, code, width); r != "" {
					s.entry = ld.placeholder(s, r)
					break
				}
			}
		}
		for _, ref := range s.refs {
			ref.entry = s.entry
		}
	}
	return nil
}
