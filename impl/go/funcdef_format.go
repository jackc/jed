package jed

// The function entry (spec/fileformat/format.md *Function entry*, format v76, v79, v80): a function
// definition (funcdef.go) is a catalog tree entry of group 11, keyed by name(identity) — its name and
// its argument types' stored spellings, comma-separated — whose body holds the definition.

// catGroupFunction is the group of the function entries (format v76).
const catGroupFunction byte = 11

// funcParam flags.
const (
	funcParamVariadic   = 1 << 0
	funcParamNamed      = 1 << 1
	funcParamHasDefault = 1 << 2
)

// The returns byte of a function entry (v79): what the result field names.
const (
	funcReturnsValue = 0 // RETURNS type
	funcReturnsSetOf = 1 // RETURNS SETOF type (the result field may be "record")
	funcReturnsTable = 2 // RETURNS TABLE (…): the result field is empty, the columns follow
	// funcReturnsWindow is RETURNS type WINDOW (v80): a window function, bound to a window kernel.
	funcReturnsWindow = 3
)

// funcEntryBody is a function entry's body: the name, the parameter count, each parameter (a flags
// byte, its name when named, its type, its DEFAULT text when it has one), the result type, the
// returns byte (v79; v80 adds WINDOW) and, for RETURNS TABLE, the column count and each column's name and type, the
// kernel's name and the kernel's version.
func funcEntryBody(d *funcDef) []byte {
	out := appendString(nil, d.Name)
	out = appendU16(out, uint16(len(d.Params)))
	for _, p := range d.Params {
		var flags byte
		if p.Variadic {
			flags |= funcParamVariadic
		}
		if p.Name != "" {
			flags |= funcParamNamed
		}
		if p.Default != nil {
			flags |= funcParamHasDefault
		}
		out = append(out, flags)
		if p.Name != "" {
			out = appendString(out, p.Name)
		}
		out = appendString(out, p.Type)
		if p.Default != nil {
			out = appendString(out, p.Default.Text)
		}
	}
	out = appendString(out, d.Result)
	switch {
	case d.Columns != nil:
		out = append(out, funcReturnsTable)
		out = appendU16(out, uint16(len(d.Columns)))
		for _, c := range d.Columns {
			out = appendString(out, c.Name)
			out = appendString(out, c.Type)
		}
	case d.Set:
		out = append(out, funcReturnsSetOf)
	case d.Window:
		out = append(out, funcReturnsWindow)
	default:
		out = append(out, funcReturnsValue)
	}
	out = appendString(out, d.Kernel)
	return appendU32(out, d.Version)
}

// decodeFuncEntry decodes the function entry keyed key (XX001 for a body that does not decode,
// unknown flag bits, an empty parameter name, a default that does not parse, or a key that is not
// the definition's).
func decodeFuncEntry(key string, body []byte) (*funcDef, error) {
	bad := func(msg string) (*funcDef, error) { return nil, newError(DataCorrupted, msg) }
	pos := 0
	d := &funcDef{}
	var err error
	if d.Name, err = readString(body, &pos); err != nil {
		return nil, err
	}
	n, err := readU16(body, &pos)
	if err != nil {
		return nil, err
	}
	for range int(n) {
		flags, err := readU8(body, &pos)
		if err != nil {
			return nil, err
		}
		if flags&^byte(funcParamVariadic|funcParamNamed|funcParamHasDefault) != 0 {
			return bad("a function parameter has unknown flag bits")
		}
		var p funcParam
		p.Variadic = flags&funcParamVariadic != 0
		if flags&funcParamNamed != 0 {
			if p.Name, err = readString(body, &pos); err != nil {
				return nil, err
			}
			if p.Name == "" {
				return bad("a function parameter's name is empty")
			}
		}
		if p.Type, err = readString(body, &pos); err != nil {
			return nil, err
		}
		if flags&funcParamHasDefault != 0 {
			text, err := readString(body, &pos)
			if err != nil {
				return nil, err
			}
			expr, err := parseExpression(text)
			if err != nil {
				return bad("a function parameter's default does not parse")
			}
			p.Default = &defaultDef{Expr: expr, Text: text}
		}
		d.Params = append(d.Params, p)
	}
	if d.Result, err = readString(body, &pos); err != nil {
		return nil, err
	}
	returns, err := readU8(body, &pos)
	if err != nil {
		return nil, err
	}
	switch returns {
	case funcReturnsValue:
		if d.Result == "" {
			return bad("a function entry has no result type")
		}
	case funcReturnsSetOf:
		if d.Result == "" {
			return bad("a function entry has no result type")
		}
		d.Set = true
	case funcReturnsWindow:
		if d.Result == "" {
			return bad("a function entry has no result type")
		}
		d.Window = true
	case funcReturnsTable:
		if d.Result != "" {
			return bad("a RETURNS TABLE function entry names a result type")
		}
		nc, err := readU16(body, &pos)
		if err != nil {
			return nil, err
		}
		if nc == 0 {
			return bad("a RETURNS TABLE function entry has no column")
		}
		d.Set, d.Columns = true, []funcParam{}
		for range int(nc) {
			var c funcParam
			if c.Name, err = readString(body, &pos); err != nil {
				return nil, err
			}
			if c.Type, err = readString(body, &pos); err != nil {
				return nil, err
			}
			if c.Name == "" {
				return bad("a RETURNS TABLE column's name is empty")
			}
			d.Columns = append(d.Columns, c)
		}
	default:
		return bad("a function entry's returns byte is unknown")
	}
	if d.Kernel, err = readString(body, &pos); err != nil {
		return nil, err
	}
	if d.Version, err = readU32(body, &pos); err != nil {
		return nil, err
	}
	if pos != len(body) {
		return bad("a function entry's body is not the length its fields give")
	}
	if d.key() != key {
		return bad("a function entry's key is not its definition's name and argument types")
	}
	return d, nil
}

// installLoadedFunctions adds the function definitions a load read, once every type is: each type a
// signature names must exist (XX001 otherwise). The kernel is not looked for — a file opens without
// its kernels (builtin-registration.md D12 item 3).
func installLoadedFunctions(snap *snapshot, entries []catEntry) error {
	for _, e := range entries {
		_, key, _, err := catSplitKey(e.key)
		if err != nil {
			return err
		}
		d, err := decodeFuncEntry(key, e.body)
		if err != nil {
			return err
		}
		if _, _, err := snap.boundSignature(d); err != nil {
			return newError(DataCorrupted, "function "+d.display()+" names a type the file does not hold")
		}
		if snap.functions == nil {
			snap.functions = map[string]*funcDef{}
		}
		snap.functions[key] = d
	}
	return nil
}
