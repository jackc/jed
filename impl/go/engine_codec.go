package jed

import (
	"fmt"
	"strconv"
)

// Type codecs (spec/functions/kernels.toml [[codec]]; spec/design/builtin-registration.md §3.6
// item 1): the named engine kernels that supply a scalar type's text input and output and, for a
// type that takes one, its type modifier's packing. Every built-in scalar type names its codec when
// registerBuiltins registers it through RegisterType; a host type may name one whose row says
// `host` (NewHostCodecType). The rows (name, type, class, typmod, session input, host flag) are
// generated (kernels_gen.go); the binding of a name to its code is this file, hand-written
// (CLAUDE.md §5), and TestEngineCodecsBound checks that every row has a binder.

// engineCodec is a codec's bound code: the input and output of every value form it serves.
type engineCodec struct {
	row *engineCodecRow
	// The host forms — a body (varbytes, bytes(n)), an integer or a boolean: what a host type
	// naming the codec takes, and what a body-held built-in (uuid, bytea) runs on.
	input        HostTypeInput
	output       HostTypeOutput
	outputString func(body string) string
	intInput     HostIntInput
	intOutput    HostIntOutput
	boolInput    HostBoolInput
	boolOutput   HostBoolOutput
	// The inline forms of the built-in types whose values are not host values (layout-classes.md
	// §13.7): no host type takes them (the classes are not a host's to claim yet, or the codec has a
	// typmod or a session input).
	floatInput   func(text string) (float64, error)
	floatOutput  func(v float64) string
	stringInput  func(text string) (string, error)
	stringOutput func(v string) string
	// valueKind is the value kind an inline-only codec's values take (ValText, ValBpchar, ValJSON,
	// ValJSONPath for the string-valued ones, ValJSONB): its inline value form, which the type's
	// values keep, a string-valued one's held and stored as the varbytes class's body
	// (layout-classes.md §13.7 7g, 7j; builtin-registration.md §3.6 item 5).
	valueKind ValueKind
	// sessionInput and castIdentityBare are a codec's cast rules (builtin-registration.md
	// §3.6 item 5), its entry's, which the host cast branch and every literal read take.
	// sessionInput is the input a cast or a literal reads under the session: jsonpath_in compiles
	// under the session's casing table (jsonpath.md §2.3), and a per-row cast passes its meter, which
	// the compile charges (§7); nil reads stringInput. It reads no time zone, so the row's
	// session_input (timestamptz_in's) stays false.
	sessionInput func(text string, prop *propertyTable, m *costMeter) (string, error)
	// zoneInput is the input a literal, a store, a cast from text or a bound parameter reads under
	// the session's time zone: timestamptz_in reads an offset-less wall clock in zone and reports the
	// consult (timezones.md §9.3) — the row's session_input, which the type-level input (intInput,
	// UTC) does not read; nil for every other codec. It takes the zone by value, so the caller's
	// inputZone (recording the consult) never escapes through the call.
	zoneInput func(text string, zone zoneRef) (n int64, consulted bool, err error)
	// castIdentityBare: a cast of a value of the type into the type is its operand, with no cast node
	// (PostgreSQL's), where an inline built-in's otherwise keeps its node (its cost).
	castIdentityBare bool
	// selectLiteral: a bare string literal an INSERT ... SELECT list projects adapts to a column of
	// the type, read by its input when the statement is analyzed (grammar.md §24) — the datetime
	// codecs'. A built-in type whose codec does not say so takes the literal as text (42804) when
	// its values are inline (a number, a boolean, json), as PostgreSQL's unknown literal does not.
	selectLiteral bool
	// storedValid is the range a stored integer-class body of a built-in's inline values must hold,
	// checked on read (XX001): time's 0 ..= 24:00:00 (time.md §5); nil for every other codec.
	storedValid func(v int64) bool
	// inlineTypmod applies a declared typmod to a built-in's inline value: time(p) rounds to the
	// precision (time.md §4), a qualified interval is cut to its qualifier and precision
	// (interval.md §6.1); nil for every other codec.
	inlineTypmod func(v Value, tm typmod) (Value, error)
	// typmodInput reads text under a declared typmod, where that is not reading it and then applying
	// the typmod: an interval literal or stored string is read under its qualifier (`'5'` is 5 hours
	// under HOUR, interval.md §6.1). nil for a codec whose typmod applies after the input.
	typmodInput func(text string, tm typmod) (Value, error)
	// clockLiteral classifies a literal of the type that names the transaction clock rather than a
	// value: date's 'today', 'now', 'tomorrow' and 'yesterday' (offsetDays from the clock's day in
	// the session zone) and its constant 'epoch' (date.md §6), which a literal read takes ahead of
	// the input (a STABLE node, never a folded constant); nil for every other codec.
	clockLiteral   func(text string) (offsetDays int32, epoch, ok bool)
	jsonbInput     func(text string) (JSONNode, error)
	jsonbOutput    func(v *JSONNode) string
	decimalInput   func(text string) (Decimal, error)
	decimalOutput  func(v Decimal) string
	intervalInput  func(text string) (Interval, error)
	intervalOutput func(v Interval) string
	// widthOfTypmod is the codec's rule from a typmod to a table column's slot width (decimal's,
	// layout-classes.md §14 item 11); nil for every other codec.
	widthOfTypmod func(tm typmod) uint8
	// packTypmod and unpackTypmod are the codec's typmod packing into a type reference's i32 and
	// back (format.md *Type reference*, the row's typmod); nil for a codec with none.
	packTypmod   func(tm typmod) int32
	unpackTypmod func(v int32) (typmod, bool)
	// declTypmod validates a declared typmod of a built-in with no scalar member (time(p)) by the
	// codec's typmod rule; nil for a codec whose types read theirs elsewhere.
	declTypmod func(tm *typeMod) (typmod, error)
	// hostTypmodIn, hostTypmodOut and hostIntTypmodApply are the codec's typmod rules as a host
	// type naming it takes them (host-types.md §2.5, builtin-registration.md §7 step 6c item 6c):
	// the precision rule's typmod_in (0 … 6, a larger one taken as 6), `(p)`, and the rounding of an
	// integer-class value to p fractional digits (timestamp.md §8). nil for a codec with another
	// typmod or none.
	hostTypmodIn       HostTypmodIn
	hostTypmodOut      HostTypmodOut
	hostIntTypmodApply HostIntTypmodApply
	// hostClassInput and hostClassOutput are a float, decimal, interval or jsonb codec's input and
	// output as a host type naming it takes them (§7 step 6c item 6d): over the class's built-in
	// carrier value. hostClassTypmodApply and hostClassTypmodInput are decimal_io's numeric(p,s) and
	// interval_io's precision as typmod_apply over that value, and interval_io's typmod input (a
	// string read under the precision). nil for every other codec.
	hostClassInput       func(text string) (Value, error)
	hostClassOutput      func(c Value) string
	hostClassTypmodApply func(c Value, tm int32, explicit bool) (Value, error)
	hostClassTypmodInput func(text string, tm int32) (Value, error)
}

// precisionTypmodIn is the precision rule as a host typmod_in: the written modifiers as
// declPrecisionTypmod reads them, its precision the typmod.
func precisionTypmodIn(mods []int64) (int32, error) {
	var tm typeMod
	if len(mods) > 0 {
		tm.Precision = &mods[0]
	}
	if len(mods) > 1 {
		tm.Scale = &mods[1]
	}
	t, err := validateTemporalTypmod(&tm)
	if err != nil {
		return 0, err
	}
	return int32(t.Precision), nil
}

// precisionTypmodOut renders a precision typmod, `(p)`.
func precisionTypmodOut(tm int32) string { return "(" + strconv.FormatInt(int64(tm), 10) + ")" }

// precisionTypmodApply rounds a timestamp's or timestamptz's microseconds to tm fractional digits
// (adjustTimestampTypmod), in every context.
func precisionTypmodApply(v int64, tm int32, _ bool) (int64, error) {
	return adjustTimestampTypmod(v, &temporalTypmod{Precision: uint8(tm)})
}

// timePrecisionTypmodApply rounds a time of day's microseconds to tm fractional digits
// (adjustTimeTypmod; time.md §4), in every context.
func timePrecisionTypmodApply(v int64, tm int32, _ bool) (int64, error) {
	return adjustTimeTypmod(v, &temporalTypmod{Precision: uint8(tm)}), nil
}

// decimalHostTypmodIn is numeric(p,s)'s rule as a host typmod_in (decimal.md §2): the written
// modifiers as validateDecimalTypmod reads them (1 … 1000, a scale of −1000 … 1000), packed as a
// type reference packs decimal's (p << 16 | s as an i16), which is never negative.
func decimalHostTypmodIn(mods []int64) (int32, error) {
	var tm typeMod
	if len(mods) > 0 {
		tm.Precision = &mods[0]
	}
	if len(mods) > 1 {
		tm.Scale = &mods[1]
	}
	if len(mods) > 2 {
		return 0, newError(SyntaxError, "a numeric type takes at most a precision and a scale")
	}
	d, err := validateDecimalTypmod(&tm)
	if err != nil {
		return 0, err
	}
	return packDecimalTypmod(typmod{Decimal: d}), nil
}

// decimalHostTypmodOut renders a packed numeric(p,s) typmod, `(p,s)`.
func decimalHostTypmodOut(tm int32) string {
	t, ok := unpackDecimalTypmod(tm)
	if !ok {
		return "(" + strconv.FormatInt(int64(tm), 10) + ")"
	}
	return fmt.Sprintf("(%d,%d)", t.Decimal.Precision, t.Decimal.Scale)
}

// decimalHostTypmodApply rounds a decimal to a packed numeric(p,s) typmod's scale and checks its
// precision (22003), as a numeric(p,s) store or cast does (coerceDecimal), in every context.
func decimalHostTypmodApply(c Value, tm int32, _ bool) (Value, error) {
	t, ok := unpackDecimalTypmod(tm)
	if !ok {
		return c, nil
	}
	d, err := coerceDecimal(*c.decimal(), t.Decimal)
	if err != nil {
		return Value{}, err
	}
	return DecimalValue(d), nil
}

// intervalHostTypmodIn is interval(p)'s rule as a host typmod_in: the precision as
// validateTemporalTypmod reads it (0 … 6, a larger one taken as 6), the typmod. A host type name takes
// no field qualifier (the grammar's `interval DAY TO SECOND` is interval's own form).
func intervalHostTypmodIn(mods []int64) (int32, error) { return precisionTypmodIn(mods) }

// intervalHostTypmodApply rounds an interval to tm fractional digits (adjustIntervalTypmod;
// interval.md §6.1), in every context.
func intervalHostTypmodApply(c Value, tm int32, _ bool) (Value, error) {
	iv, err := adjustIntervalTypmod(c.interval(), &temporalTypmod{Precision: uint8(tm)})
	if err != nil {
		return Value{}, err
	}
	return IntervalValue(iv), nil
}

// intervalHostTypmodInput reads text as an interval under precision tm (parseIntervalTypmod;
// interval.md §6.1).
func intervalHostTypmodInput(text string, tm int32) (Value, error) {
	iv, err := parseIntervalTypmod(text, &temporalTypmod{Precision: uint8(tm)})
	if err != nil {
		return Value{}, err
	}
	return IntervalValue(iv), nil
}

// bindHostClassCodec gives a float, decimal, interval or jsonb codec its input and output as a host
// type naming it takes them (§7 step 6c item 6d): over the class's built-in carrier value, a
// float32_io value rounded to binary32 as f32's is.
func bindHostClassCodec(c *engineCodec) {
	switch {
	case c.floatInput != nil:
		f32 := c.row.class == layoutFloat32
		in, out := c.floatInput, c.floatOutput
		c.hostClassInput = func(text string) (Value, error) {
			f, err := in(text)
			if err != nil {
				return Value{}, err
			}
			if f32 {
				return Float32Value(float32(f)), nil
			}
			return Float64Value(f), nil
		}
		c.hostClassOutput = func(v Value) string { return out(v.asF64()) }
	case c.decimalInput != nil:
		in, out := c.decimalInput, c.decimalOutput
		c.hostClassInput = func(text string) (Value, error) {
			d, err := in(text)
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(d), nil
		}
		c.hostClassOutput = func(v Value) string { return out(*v.decimal()) }
	case c.intervalInput != nil:
		in, out := c.intervalInput, c.intervalOutput
		c.hostClassInput = func(text string) (Value, error) {
			iv, err := in(text)
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		}
		c.hostClassOutput = func(v Value) string { return out(v.interval()) }
	case c.jsonbInput != nil:
		in, out := c.jsonbInput, c.jsonbOutput
		c.hostClassInput = func(text string) (Value, error) {
			n, err := in(text)
			if err != nil {
				return Value{}, err
			}
			return JSONBValue(n), nil
		}
		c.hostClassOutput = func(v Value) string { return out(v.jsonb()) }
	}
}

// declPrecisionTypmod is the precision rule's declared typmod (time(p), timestamp(p)): 0..6; the
// interval rule's too (its qualifier and precision, interval.md §6.1).
func declPrecisionTypmod(tm *typeMod) (typmod, error) {
	t, err := validateTemporalTypmod(tm)
	if err != nil {
		return typmod{}, err
	}
	return typmod{Temporal: t}, nil
}

// engineCodecs is every bound codec, indexed like engineCodecRows.
var engineCodecs = bindEngineCodecs()

// engineCodecNamed is the codec named name, or nil.
func engineCodecNamed(name string) *engineCodec {
	for _, c := range engineCodecs {
		if c.row.name == name {
			return c
		}
	}
	return nil
}

// EngineCodecs lists the names of the type codecs a host type may name ([NewHostCodecType]), in
// catalog order (spec/functions/kernels.toml [[codec]] with host = true).
func EngineCodecs() []string {
	var out []string
	for _, c := range engineCodecs {
		if c.row.host {
			out = append(out, c.row.name)
		}
	}
	return out
}

// bindEngineCodecs binds every codec row to its code; a row with no binder is left with only its
// row (TestEngineCodecsBound fails on it).
func bindEngineCodecs() []*engineCodec {
	out := make([]*engineCodec, len(engineCodecRows))
	for i := range engineCodecRows {
		c := &engineCodec{row: &engineCodecRows[i]}
		bindEngineCodec(c)
		switch c.row.typmod {
		case "length":
			c.packTypmod, c.unpackTypmod = packLengthTypmod, unpackLengthTypmod
		case "decimal":
			c.packTypmod, c.unpackTypmod = packDecimalTypmod, unpackDecimalTypmod
			c.widthOfTypmod = decimalWidthOfTypmod
			c.hostTypmodIn, c.hostTypmodOut = decimalHostTypmodIn, decimalHostTypmodOut
			c.hostClassTypmodApply = decimalHostTypmodApply
		case "precision":
			c.packTypmod, c.unpackTypmod = packPrecisionTypmod, unpackPrecisionTypmod
			c.declTypmod = declPrecisionTypmod
			c.hostTypmodIn, c.hostTypmodOut, c.hostIntTypmodApply = precisionTypmodIn, precisionTypmodOut, precisionTypmodApply
			if c.row.name == "time_io" {
				// time(p) rounds a time of day (time.md §4); its stored range is the codec's (A-3, §7
				// step 6c item 6d).
				c.hostIntTypmodApply = timePrecisionTypmodApply
			}
		case "interval":
			c.packTypmod, c.unpackTypmod = packIntervalTypmod, unpackIntervalTypmod
			c.declTypmod = declPrecisionTypmod
			c.hostTypmodIn, c.hostTypmodOut = intervalHostTypmodIn, precisionTypmodOut
			c.hostClassTypmodApply, c.hostClassTypmodInput = intervalHostTypmodApply, intervalHostTypmodInput
		}
		bindHostClassCodec(c)
		out[i] = c
	}
	return out
}

// bound reports a codec with code for its class's value form.
func (c *engineCodec) bound() bool {
	return c.input != nil || c.intInput != nil || c.boolInput != nil || c.floatInput != nil ||
		c.stringInput != nil || c.jsonbInput != nil || c.decimalInput != nil || c.intervalInput != nil
}

// bindEngineCodec sets c's code from its name. The inputs and outputs are PostgreSQL's typinput and
// typoutput as each type's design doc states them, with their error texts.
func bindEngineCodec(c *engineCodec) {
	switch c.row.name {
	case "int16_io":
		bindIntCodec(c, scalarInt16)
	case "int32_io":
		bindIntCodec(c, scalarInt32)
	case "int64_io":
		bindIntCodec(c, scalarInt64)
	case "bool_io":
		c.boolInput = parseBoolLiteral
		c.boolOutput = func(v bool) string {
			if v {
				return "t"
			}
			return "f"
		}
	case "text_io", "bpchar_io":
		// textin / bpcharin: valid UTF-8 without NUL (22021). bpchar's padding is its length
		// typmod's, applied where a use declares one (bpchar.md §3).
		c.stringInput = decodeUTF8Text
		c.stringOutput = func(v string) string { return v }
		c.valueKind = ValText
		if c.row.name == "bpchar_io" {
			c.valueKind = ValBpchar
		}
	case "decimal_io":
		// numeric_in with the value caps of an unconstrained numeric (decimal.md §6); numeric_out.
		c.decimalInput = func(text string) (Decimal, error) {
			d, err := parseDecimalLiteral(text)
			if err != nil {
				return Decimal{}, err
			}
			return d.checkCap()
		}
		c.decimalOutput = Decimal.String
	case "bytea_io":
		// byteain / byteaout (types.md §13).
		c.input = decodeByteaLiteral
		c.output = func(body []byte) string { return renderByteaString(string(body)) }
		c.outputString = renderByteaString
	case "uuid_io":
		c.input = func(text string) ([]byte, error) {
			b, reason := parseUUID(text)
			if reason != "" {
				return nil, newError(InvalidTextRepresentation, "invalid input syntax for type uuid: "+reason)
			}
			return b, nil
		}
		c.output = renderUUID
		c.outputString = renderUUIDString
	case "timestamp_io":
		// A built-in timestamp's values keep their inline kind (ValTimestamp), stored as the int64
		// class's body; timestamp(p) rounds a value (timestamp.md §8).
		c.intInput, c.intOutput = parseTimestamp, renderTimestamp
		c.valueKind, c.selectLiteral = ValTimestamp, true
		c.inlineTypmod = func(v Value, tm typmod) (Value, error) {
			if v.kind != ValTimestamp || tm.Temporal == nil {
				return v, nil
			}
			m, err := adjustTimestampTypmod(v.num, tm.Temporal)
			if err != nil {
				return Value{}, err
			}
			return TimestampValue(m), nil
		}
	case "timestamptz_io":
		// timestamptz_in / timestamptz_out at the type level read no environment, so they take the
		// instant in UTC (renderTimestamptz's canonical +00); a cast, a literal, a store and a bound
		// parameter read the session zone (zoneInput, the row's session_input, timestamp.md §3). A
		// built-in timestamptz's values keep their inline kind (ValTimestamptz), stored as the int64
		// class's body; timestamptz(p) rounds a value (timestamp.md §8).
		c.intInput = func(text string) (int64, error) { return parseTimestamptz(text, zoneRef{Fixed: true}) }
		c.intOutput = renderTimestamptz
		c.zoneInput = parseTimestamptzIn
		c.valueKind, c.selectLiteral = ValTimestamptz, true
		c.inlineTypmod = func(v Value, tm typmod) (Value, error) {
			if v.kind != ValTimestamptz || tm.Temporal == nil {
				return v, nil
			}
			m, err := adjustTimestampTypmod(v.num, tm.Temporal)
			if err != nil {
				return Value{}, err
			}
			return TimestamptzValue(m), nil
		}
	case "interval_io":
		// A built-in interval's values keep their inline kind (ValInterval), stored in the interval
		// class; a declared qualifier or precision cuts a value (inlineTypmod) and reads a string
		// under the qualifier (typmodInput, interval.md §6.1).
		c.intervalInput, c.intervalOutput = parseInterval, renderInterval
		c.valueKind, c.selectLiteral = ValInterval, true
		c.inlineTypmod = func(v Value, tm typmod) (Value, error) {
			if v.kind != ValInterval || tm.Temporal == nil {
				return v, nil
			}
			iv, err := adjustIntervalTypmod(v.interval(), tm.Temporal)
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		}
		c.typmodInput = func(text string, tm typmod) (Value, error) {
			iv, err := parseIntervalTypmod(text, tm.Temporal)
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		}
	case "float32_io":
		bindFloatCodec(c, scalarFloat32, 32)
	case "float64_io":
		bindFloatCodec(c, scalarFloat64, 64)
	case "date_io":
		c.intInput = func(text string) (int64, error) {
			d, err := parseDate(text)
			return int64(d), err
		}
		c.intOutput = func(v int64) string { return renderDate(int32(v)) }
		// A built-in date's values keep their inline kind (ValDate), stored as the int32 class's
		// body; a literal may name the transaction clock's day (date.md §6).
		c.valueKind, c.selectLiteral, c.clockLiteral = ValDate, true, dateClockSpecial
	case "time_io":
		// A built-in time's values keep their inline kind (ValTime), stored as the int64 class's
		// body, which must hold a time of day (time.md §5).
		c.intInput, c.intOutput = parseTime, renderTime
		c.valueKind, c.storedValid, c.selectLiteral = ValTime, isValidTime, true
		c.inlineTypmod = func(v Value, tm typmod) (Value, error) {
			if v.kind != ValTime || tm.Temporal == nil {
				return v, nil
			}
			return TimeValue(adjustTimeTypmod(v.num, tm.Temporal)), nil
		}
	case "json_io":
		// json_in keeps the text verbatim once it is well formed (json.md §4).
		c.stringInput = func(text string) (string, error) {
			if err := validateJSON(text); err != nil {
				return "", err
			}
			return text, nil
		}
		c.stringOutput = func(v string) string { return v }
		c.valueKind = ValJSON
	case "jsonb_io":
		c.jsonbInput, c.jsonbOutput = jsonbIn, jsonbOut
		c.valueKind = ValJSONB
	case "jsonpath_io":
		// jsonpath_in compiles under the ASCII casing table (the type-level input reads no
		// environment) and keeps the canonical render (jsonpath.md §2.3).
		c.stringInput = func(text string) (string, error) {
			jp, err := compile(text, nil)
			if err != nil {
				return "", err
			}
			return jp.Render(), nil
		}
		c.stringOutput = func(v string) string { return v }
		c.valueKind = ValJSONPath
		// A cast or a literal compiles under the session's casing table (its like_regex `i` flag
		// folds the pattern), and a cast's per-row compile is metered as jsonpath_compile (jsonpath.md
		// §7). As PostgreSQL's, an identity cast is its operand.
		c.sessionInput = jsonpathSessionInput
		c.castIdentityBare = true
	}
}

// bindIntCodec binds an integer's int2in/int4in/int8in (parseIntLiteral: types.md §5's 22P02 and
// 22003) and its decimal-digit output.
func bindIntCodec(c *engineCodec, st scalarType) {
	c.intInput = func(text string) (int64, error) { return parseIntLiteral(text, st) }
	c.intOutput = func(v int64) string { return strconv.FormatInt(v, 10) }
}

// bindFloatCodec binds float4in/float8in (parseFloatLiteral: float.md §4) and float4out/float8out
// (renderFloatPG: the shortest round trip, float.md §9). An f32's value is carried as the f64 of
// its binary32 value.
func bindFloatCodec(c *engineCodec, st scalarType, bits int) {
	c.floatInput = func(text string) (float64, error) { return parseFloatLiteral(text, st) }
	c.floatOutput = func(v float64) string { return renderFloatPG(v, bits) }
}

// hostCodecError is a host type's registration error for naming codec: 42883 for an unknown one,
// 0A000 for one the catalog does not offer a host type (its class not yet a host's to claim, a
// typmod or a session input: kernels.toml's host flag).
func hostCodecError(typeName, codec string) error {
	c := engineCodecNamed(codec)
	if c == nil {
		return newError(UndefinedFunction, fmt.Sprintf("host type %s: type codec %q does not exist", typeName, codec))
	}
	if !c.row.host {
		return newError(FeatureNotSupported, fmt.Sprintf("host type %s: type codec %s is not offered to a host type", typeName, codec))
	}
	return nil
}
