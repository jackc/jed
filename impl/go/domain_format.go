package jed

// The on-disk bytes of domains (format v58, spec/fileformat/format.md *Domain entry*,
// spec/design/domain.md §7). Mirrors impl/rust format.rs.

import "sort"

func domainCorrupt(msg string) error { return newError(DataCorrupted, msg) }

// pushDomainColumn appends a domain column's entry: a Direct use is type code 22, the flags, the
// domain's name, then the expression default (or generation expression) text and the collation
// name; an element use is an array column (15) whose element descriptor is 22 + name.
func pushDomainColumn(out []byte, col *catColumn) []byte {
	du := col.Domain
	var flags byte
	if col.NotNull {
		flags |= 0b10
	}
	if col.DefaultExpr != nil && !du.Element {
		flags |= 0b1000
	}
	if col.Collation != "" {
		flags |= 0b100_0000
	}
	if col.Generated != nil {
		flags |= 0b1000_1000
	}
	if du.Element {
		out = append(out, 15, flags)
		out = pushNamedType(out, 22, du.Name)
		out = pushGeneratedText(out, col)
	} else {
		out = append(out, 22, flags)
		out = appendU16(out, uint16(len(du.Name)))
		out = append(out, du.Name...)
		if de := col.exprTextSlot(); de != nil {
			out = appendU16(out, uint16(len(de.ExprText)))
			out = append(out, de.ExprText...)
		}
	}
	if col.Collation != "" {
		out = appendU16(out, uint16(len(col.Collation)))
		out = append(out, col.Collation...)
	}
	return out
}

// decodeDomainColumn decodes a code-22 domain column (the inverse of pushDomainColumn's Direct form).
// Its type is a placeholder until the loader erases the domain. Flags: bit1, bit3 (+ text), bit6
// (+ collation), bit7 with bit3; any other bit is XX001.
func decodeDomainColumn(buf []byte, pos *int, cname string) (catColumn, error) {
	flags, err := readU8(buf, pos)
	if err != nil {
		return catColumn{}, err
	}
	if flags&^0b1100_1010 != 0 {
		return catColumn{}, domainCorrupt("invalid domain column flags")
	}
	isGenerated, err := containerGeneratedFlag(flags)
	if err != nil {
		return catColumn{}, err
	}
	name, err := readString(buf, pos)
	if err != nil {
		return catColumn{}, err
	}
	var defaultExpr, generated *defaultExprDef
	if flags&0b1000 != 0 {
		if defaultExpr, err = readStoredExpr(buf, pos); err != nil {
			return catColumn{}, err
		}
	}
	if isGenerated {
		generated, defaultExpr = defaultExpr, nil
	}
	collation := ""
	if flags&0b100_0000 != 0 {
		if collation, err = readString(buf, pos); err != nil {
			return catColumn{}, err
		}
	}
	return catColumn{
		Name: cname, Type: scalarT(scalarInt32), NotNull: flags&0b10 != 0, DefaultExpr: defaultExpr,
		Generated: generated, Collation: collation, Domain: &domainUse{Name: name},
	}, nil
}

// domainEntryBody is a domain entry's body (format.md *Domain entry*, v58): the base type
// descriptor, the flags, the NOT NULL name, default text and collation as flagged, then the checks
// in name order.
func domainEntryBody(d *domainType) []byte {
	var out []byte
	putStr := func(s string) {
		out = appendU16(out, uint16(len(s)))
		out = append(out, s...)
	}
	switch {
	case d.BaseDomain != nil && d.BaseDomain.Element:
		out = append(out, 15)
		out = pushNamedType(out, 22, d.BaseDomain.Name)
	case d.BaseDomain != nil:
		out = pushNamedType(out, 22, d.BaseDomain.Name)
	case d.Type.Comp != nil:
		out = pushNamedType(out, 14, d.Type.Comp.Name)
	case d.Type.Enum != nil:
		out = pushNamedType(out, 21, d.Type.Enum.Name)
	case d.Type.Array != nil:
		out = append(out, 15)
		out = pushArrayElementType(out, *d.Type.Array, typmod{Decimal: d.Decimal, VarcharLen: d.VarcharLen, Temporal: d.Temporal})
	case d.Type.Range != nil:
		out = append(out, 17)
		out = pushRangeElementType(out, *d.Type.Range)
	default:
		s := d.Type.Scalar
		out = append(out, typeCodeForScalar(s))
		if s.IsDecimal() {
			var p, sc uint16
			if d.Decimal != nil {
				p, sc = d.Decimal.Precision, d.Decimal.Scale
			}
			out = appendU16(out, p)
			out = appendU16(out, sc)
		}
		if s.IsTextLike() {
			var n uint32
			if d.VarcharLen != nil {
				n = *d.VarcharLen
			}
			out = appendU32(out, n)
		}
		out = appendTemporalTypmod(out, s, d.Temporal)
	}
	var flags byte
	if d.NotNull {
		flags |= 0b1
	}
	if d.Default != nil {
		flags |= 0b10
	}
	if d.HasColl {
		flags |= 0b100
	}
	out = append(out, flags)
	if d.NotNull {
		putStr(d.NotNullName)
	}
	if d.Default != nil {
		putStr(d.Default.ExprText)
	}
	if d.HasColl {
		putStr(d.Collation)
	}
	out = appendU16(out, uint16(len(d.Checks)))
	for _, c := range d.Checks {
		putStr(c.Name)
		if c.NotValid {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
		putStr(c.ExprText)
	}
	return out
}

// decodeDomainEntry decodes a domain entry (the loader's kind-7 stream entry: the name, then the
// body). The erased base of a domain over a domain is a placeholder until resolveLoadedDomains.
func decodeDomainEntry(buf []byte, pos *int) (*domainType, error) {
	name, err := readString(buf, pos)
	if err != nil {
		return nil, err
	}
	code, err := readU8(buf, pos)
	if err != nil {
		return nil, err
	}
	d := &domainType{Name: name}
	switch code {
	case 22:
		n, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		d.Type, d.BaseDomain = scalarT(scalarInt32), &domainUse{Name: n}
	case 14:
		n, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		d.Type = compositeT(n)
	case 21:
		n, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		d.Type = enumT(n)
	case 15:
		elem, dn, tm, err := readArrayElementDecl(buf, pos)
		if err != nil {
			return nil, err
		}
		if dn != "" {
			d.Type, d.BaseDomain = scalarT(scalarInt32), &domainUse{Name: dn, Element: true}
		} else {
			d.Type = arrayT(elem)
			d.Decimal, d.VarcharLen, d.Temporal = tm.Decimal, tm.VarcharLen, tm.Temporal
		}
	case 17:
		elem, err := readRangeElementType(buf, pos)
		if err != nil {
			return nil, err
		}
		d.Type = rangeT(elem)
	default:
		s, ok := scalarForTypeCode(code)
		if !ok {
			return nil, domainCorrupt("unknown domain base type code")
		}
		d.Type = scalarT(s)
		if s.IsDecimal() {
			p, err := readU16(buf, pos)
			if err != nil {
				return nil, err
			}
			sc, err := readU16(buf, pos)
			if err != nil {
				return nil, err
			}
			if p != 0 && (p > maxPrecision || sc > p) {
				return nil, domainCorrupt("invalid decimal typmod")
			}
			if p != 0 {
				d.Decimal = &decimalTypmod{Precision: p, Scale: sc}
			}
		}
		if s.IsTextLike() {
			n, err := readU32(buf, pos)
			if err != nil {
				return nil, err
			}
			if n != 0 {
				d.VarcharLen = &n
			}
		}
		if d.Temporal, err = readTemporalTypmod(buf, pos, s); err != nil {
			return nil, err
		}
	}
	flags, err := readU8(buf, pos)
	if err != nil {
		return nil, err
	}
	if flags&^0b111 != 0 {
		return nil, domainCorrupt("reserved domain flag set")
	}
	if flags&0b1 != 0 {
		d.NotNull = true
		if d.NotNullName, err = readString(buf, pos); err != nil {
			return nil, err
		}
	}
	if flags&0b10 != 0 {
		if d.Default, err = readStoredExpr(buf, pos); err != nil {
			return nil, err
		}
	}
	if flags&0b100 != 0 {
		d.HasColl = true
		if d.Collation, err = readString(buf, pos); err != nil {
			return nil, err
		}
	}
	count, err := readU16(buf, pos)
	if err != nil {
		return nil, err
	}
	for i := uint16(0); i < count; i++ {
		cname, err := readString(buf, pos)
		if err != nil {
			return nil, err
		}
		cflags, err := readU8(buf, pos)
		if err != nil {
			return nil, err
		}
		if cflags&^0b1 != 0 {
			return nil, domainCorrupt("reserved domain check flag set")
		}
		e, err := readStoredExpr(buf, pos)
		if err != nil {
			return nil, err
		}
		if n := len(d.Checks); n > 0 && d.Checks[n-1].Name >= cname {
			return nil, domainCorrupt("domain check names are not strictly ascending")
		}
		if d.NotNull && d.NotNullName == cname {
			return nil, domainCorrupt("a domain check has the NOT NULL constraint's name")
		}
		d.Checks = append(d.Checks, domainCheck{Name: cname, ExprText: e.ExprText, Expr: e.Expr, Unparsed: e.Unparsed, NotValid: cflags&0b1 != 0})
	}
	return d, nil
}

// resolveLoadedDomains erases every loaded domain's base (domain.md §7), following each chain of
// domain bases to its innermost non-domain type, in dependency order. A dangling base name, a
// cycle, an element use of a domain over an array, a collation on a non-collatable base, or a name
// shared with an enum is XX001.
func resolveLoadedDomains(snap *snapshot, pending []*domainType) error {
	raw := make(map[string]*domainType, len(pending))
	for _, d := range pending {
		if snap.enums[d.Name] != nil {
			return domainCorrupt("type " + d.Name + " is both an enum and a domain")
		}
		raw[d.Name] = d
	}
	names := make([]string, 0, len(raw))
	for n := range raw {
		names = append(names, n)
	}
	sort.Strings(names)
	done := make(map[string]*domainType, len(raw))
	var erase func(name string, depth int) error
	erase = func(name string, depth int) error {
		if done[name] != nil {
			return nil
		}
		if depth > len(raw) {
			return domainCorrupt("a cycle of domain bases")
		}
		src := raw[name]
		if src == nil {
			return domainCorrupt("domain base " + name + " names no domain")
		}
		d := src.cloneDomain()
		if u := d.BaseDomain; u != nil {
			if err := erase(u.Name, depth+1); err != nil {
				return err
			}
			b := done[u.Name]
			if u.Element {
				// An array of a domain takes the base's typmod as its element typmod (v59).
				if b.Type.IsArray() {
					return domainCorrupt("an array of a domain over an array")
				}
				d.Type = arrayT(b.Type)
			} else {
				d.Type = b.Type
			}
			d.Decimal, d.VarcharLen, d.Temporal = b.Decimal, b.VarcharLen, b.Temporal
		}
		if d.HasColl && !d.Type.IsCollatable() {
			return domainCorrupt("a collation on a domain whose base is not collatable")
		}
		done[name] = d
		return nil
	}
	for _, n := range names {
		if err := erase(n, 0); err != nil {
			return err
		}
	}
	for _, n := range names {
		snap.putDomain(done[n])
	}
	return nil
}

// eraseLoadedDecl erases a loaded declaration's domain use (domain.md §7): the placeholder type
// becomes the domain's erased base and typmods. An element use of a domain over an array is XX001;
// one over a typmod'd base takes the typmod as the array's element typmod (v59, array.md §13).
func eraseLoadedDecl(snap *snapshot, du *domainUse) (dataType, *decimalTypmod, *uint32, *temporalTypmod, error) {
	d := snap.domains[du.Name]
	if d == nil {
		return dataType{}, nil, nil, nil, domainCorrupt("type code 22 names no domain " + du.Name)
	}
	if du.Element {
		if d.Type.IsArray() {
			return dataType{}, nil, nil, nil, domainCorrupt("an array of a domain over an array")
		}
		return arrayT(d.Type), d.Decimal, d.VarcharLen, d.Temporal, nil
	}
	return d.Type, d.Decimal, d.VarcharLen, d.Temporal, nil
}

// eraseLoadedFields erases the domain uses of a loaded composite type's fields.
func eraseLoadedFields(snap *snapshot, ct *compositeType) error {
	for i := range ct.Fields {
		f := &ct.Fields[i]
		if f.Domain == nil {
			continue
		}
		ty, dec, vl, tm, err := eraseLoadedDecl(snap, f.Domain)
		if err != nil {
			return err
		}
		f.Type, f.Decimal, f.VarcharLen, f.Temporal = ty, dec, vl, tm
	}
	return nil
}

// eraseLoadedColumns erases the domain uses of a loaded table's columns; a column collation on a
// base that is not collatable is XX001.
func eraseLoadedColumns(snap *snapshot, t *catTable) error {
	for i := range t.Columns {
		c := &t.Columns[i]
		if c.Domain == nil {
			continue
		}
		ty, dec, vl, tm, err := eraseLoadedDecl(snap, c.Domain)
		if err != nil {
			return err
		}
		if c.Collation != "" && !ty.IsCollatable() {
			return domainCorrupt("has_collation set on a domain column whose base is not text")
		}
		c.Type, c.Decimal, c.VarcharLen, c.Temporal = ty, dec, vl, tm
	}
	return nil
}
