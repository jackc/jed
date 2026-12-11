package jed

import (
	"fmt"
	"math"
)

// Host types of the float32, float64, decimal, interval and jsonb layout classes
// (spec/design/builtin-registration.md §7 step 6c item 6d, decision C1; host-types.md §2.1). A type
// of one of these classes is stored, keyed, compared, hashed, metered and analyzed exactly as the
// built-in type of its class is (f32, f64, decimal, interval, jsonb), and its input, output and
// kernels see the class's lane value: a float64 (a float32-class value rounds to binary32 where it
// enters), a [Decimal], an [Interval] or a [JSONNode]. It is never the built-in type of its class: it
// takes no part in that type's functions, operators, casts or literal rules.
//
// Inside the engine a value of these classes is a ValHost value holding its class's form beside its
// type (a hostFloat in ref and the float64's bits in num; or the type's interned id in num and the
// *Decimal, Interval or *JSONNode in ref), so it allocates nothing beyond what the built-in value of
// its class does. hostCarried returns the built-in value of its class (its carrier), which every
// byte rule — the codec, the key, comparison, hashing, statistics — reads exactly as it reads the
// built-in type's.

// HostFloatClass is the layout class of a float host type: the width its values are stored in.
type HostFloatClass uint8

const (
	// HostFloat64 stores IEEE 754 binary64 values in eight bytes, as f64 does.
	HostFloat64 HostFloatClass = iota
	// HostFloat32 stores IEEE 754 binary32 values in four bytes, as f32 does: a value rounds to the
	// nearest binary32 where it enters the engine.
	HostFloat32
)

// HostFloatInput parses a float-class host type's text form into its value (host-types.md §2.1).
// It must be a pure function of text. Errors are raised as for [HostTypeInput].
type HostFloatInput func(text string) (float64, error)

// HostFloatOutput renders a float-class host type's value as text. It must be a pure function of v.
type HostFloatOutput func(v float64) string

// HostDecimalInput parses a decimal-class host type's text form into its value. It must be a pure
// function of text. Errors are raised as for [HostTypeInput]; a value beyond the decimal class's
// limits is SQLSTATE 22003.
type HostDecimalInput func(text string) (Decimal, error)

// HostDecimalOutput renders a decimal-class host type's value as text. It must be a pure function
// of v.
type HostDecimalOutput func(v Decimal) string

// HostIntervalInput parses an interval-class host type's text form into its value. It must be a
// pure function of text. Errors are raised as for [HostTypeInput].
type HostIntervalInput func(text string) (Interval, error)

// HostIntervalOutput renders an interval-class host type's value as text. It must be a pure
// function of v.
type HostIntervalOutput func(v Interval) string

// HostJSONBInput parses a jsonb-class host type's text form into its value, which should be
// canonical as [JSONBValue]'s argument is. It must be a pure function of text. Errors are raised as
// for [HostTypeInput].
type HostJSONBInput func(text string) (JSONNode, error)

// HostJSONBOutput renders a jsonb-class host type's value as text. It must be a pure function of v.
type HostJSONBOutput func(v JSONNode) string

// NewHostFloatType returns a host type whose values are floats of the given class
// (builtin-registration.md §7 step 6c item 6d; host-types.md §2.1). Its values are stored, keyed,
// indexed and compared as f64 (or f32) values are — PostgreSQL's total order, -0 equal to +0, one
// NaN, above every other value — but it is not f64: no arithmetic, function or cast of f64 applies
// to it. Build values with [HostType.FloatValue] or [HostFloatValue] and read them with
// [Value.HostFloat].
func NewHostFloatType(name, componentID string, class HostFloatClass, input HostFloatInput, output HostFloatOutput) *HostType {
	lc := layoutFloat64
	if class == HostFloat32 {
		lc = layoutFloat32
	}
	t := &HostType{name: name, componentID: componentID, class: lc, nameEntry: nameOnlyHostType(name), category: 'U'}
	if input != nil {
		f32 := lc == layoutFloat32
		t.classInput = func(text string) (Value, error) {
			f, err := input(text)
			if err != nil {
				return Value{}, err
			}
			return floatCarrier(f, f32), nil
		}
	}
	if output != nil {
		t.classOutput = func(c Value) string { return output(c.asF64()) }
	}
	return t
}

// NewHostDecimalType returns a host type whose values are decimals (the decimal class): stored,
// keyed, indexed and compared as decimal values are (1.5 equals 1.50), but not decimal. Build values
// with [HostType.DecimalValue] or [HostDecimalValue] and read them with [Value.HostDecimal].
func NewHostDecimalType(name, componentID string, input HostDecimalInput, output HostDecimalOutput) *HostType {
	t := &HostType{name: name, componentID: componentID, class: layoutDecimal, valueID: nameOnlyHostType(name).internID(), category: 'U'}
	if input != nil {
		t.classInput = func(text string) (Value, error) {
			d, err := input(text)
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(d), nil
		}
	}
	if output != nil {
		t.classOutput = func(c Value) string { return output(*c.decimal()) }
	}
	return t
}

// NewHostIntervalType returns a host type whose values are intervals (the interval class): stored,
// keyed, indexed and compared as interval values are ('1 day' equals '24 hours'), but not interval.
// Build values with [HostType.IntervalValue] or [HostIntervalValue] and read them with
// [Value.HostInterval].
func NewHostIntervalType(name, componentID string, input HostIntervalInput, output HostIntervalOutput) *HostType {
	t := &HostType{name: name, componentID: componentID, class: layoutInterval, valueID: nameOnlyHostType(name).internID(), category: 'U'}
	if input != nil {
		t.classInput = func(text string) (Value, error) {
			iv, err := input(text)
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		}
	}
	if output != nil {
		t.classOutput = func(c Value) string { return output(c.interval()) }
	}
	return t
}

// NewHostJSONBType returns a host type whose values are jsonb documents (the jsonb class): stored
// and compared as jsonb values are, but not jsonb — no jsonb operator, function or cast applies to
// it, and it is not a key (SQLSTATE 0A000, as jsonb is not) nor a GIN column. Build values with
// [HostType.JSONBValue] or [HostJSONBValue] and read them with [Value.HostJSONB].
func NewHostJSONBType(name, componentID string, input HostJSONBInput, output HostJSONBOutput) *HostType {
	t := &HostType{name: name, componentID: componentID, class: layoutJsonb, valueID: nameOnlyHostType(name).internID(), category: 'U'}
	if input != nil {
		t.classInput = func(text string) (Value, error) {
			n, err := input(text)
			if err != nil {
				return Value{}, err
			}
			return JSONBValue(n), nil
		}
	}
	if output != nil {
		t.classOutput = func(c Value) string { return output(*c.jsonb()) }
	}
	return t
}

// HostFloatTypmodApply is [HostTypmodApply] for a float-class type: it takes and returns the value.
type HostFloatTypmodApply func(v float64, typmod int32, explicit bool) (float64, error)

// HostDecimalTypmodApply is [HostTypmodApply] for a decimal-class type.
type HostDecimalTypmodApply func(v Decimal, typmod int32, explicit bool) (Decimal, error)

// HostIntervalTypmodApply is [HostTypmodApply] for an interval-class type.
type HostIntervalTypmodApply func(v Interval, typmod int32, explicit bool) (Interval, error)

// HostJSONBTypmodApply is [HostTypmodApply] for a jsonb-class type.
type HostJSONBTypmodApply func(v JSONNode, typmod int32, explicit bool) (JSONNode, error)

// WithFloatTypmod is [HostType.WithTypmod] for a float-class type, whose apply takes and returns the
// value. RegisterType rejects it on another class (SQLSTATE 22023).
func (t *HostType) WithFloatTypmod(in HostTypmodIn, out HostTypmodOut, apply HostFloatTypmodApply) *HostType {
	t.typmodIn, t.typmodOut, t.classLane = in, out, "float"
	t.classTypmodApply = nil
	if apply != nil {
		f32 := t.class == layoutFloat32
		t.classTypmodApply = func(c Value, tm int32, explicit bool) (Value, error) {
			f, err := apply(c.asF64(), tm, explicit)
			if err != nil {
				return Value{}, err
			}
			return floatCarrier(f, f32), nil
		}
	}
	return t
}

// WithDecimalTypmod is [HostType.WithTypmod] for a decimal-class type. RegisterType rejects it on
// another class (SQLSTATE 22023).
func (t *HostType) WithDecimalTypmod(in HostTypmodIn, out HostTypmodOut, apply HostDecimalTypmodApply) *HostType {
	t.typmodIn, t.typmodOut, t.classLane = in, out, "decimal"
	t.classTypmodApply = nil
	if apply != nil {
		t.classTypmodApply = func(c Value, tm int32, explicit bool) (Value, error) {
			d, err := apply(*c.decimal(), tm, explicit)
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(d), nil
		}
	}
	return t
}

// WithIntervalTypmod is [HostType.WithTypmod] for an interval-class type. RegisterType rejects it on
// another class (SQLSTATE 22023).
func (t *HostType) WithIntervalTypmod(in HostTypmodIn, out HostTypmodOut, apply HostIntervalTypmodApply) *HostType {
	t.typmodIn, t.typmodOut, t.classLane = in, out, "interval"
	t.classTypmodApply = nil
	if apply != nil {
		t.classTypmodApply = func(c Value, tm int32, explicit bool) (Value, error) {
			iv, err := apply(c.interval(), tm, explicit)
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		}
	}
	return t
}

// WithJSONBTypmod is [HostType.WithTypmod] for a jsonb-class type. RegisterType rejects it on
// another class (SQLSTATE 22023).
func (t *HostType) WithJSONBTypmod(in HostTypmodIn, out HostTypmodOut, apply HostJSONBTypmodApply) *HostType {
	t.typmodIn, t.typmodOut, t.classLane = in, out, "jsonb"
	t.classTypmodApply = nil
	if apply != nil {
		t.classTypmodApply = func(c Value, tm int32, explicit bool) (Value, error) {
			n, err := apply(*c.jsonb(), tm, explicit)
			if err != nil {
				return Value{}, err
			}
			return JSONBValue(n), nil
		}
	}
	return t
}

// WithStoredRange gives an integer-class type a stored-range check (builtin-registration.md §7
// step 6c item 6d, A-3), as time's 0 … 24:00:00 is time_io's: a value decoded from storage that valid
// rejects is SQLSTATE XX001 (a corrupt file), never a value. It must be a pure function of v and
// accept every value the type's input and kernels produce. RegisterType rejects it on another class
// (SQLSTATE 22023).
func (t *HostType) WithStoredRange(valid func(v int64) bool) *HostType {
	t.storedRange = valid
	return t
}

// FloatValue builds a value of this float-class type. It resolves nothing per call; a float32-class
// value rounds to binary32 where the engine receives it.
func (t *HostType) FloatValue(f float64) Value {
	return Value{kind: ValHost, num: int64(math.Float64bits(f)), ref: hostFloat{t.nameEntry}}
}

// DecimalValue builds a value of this decimal-class type. It resolves nothing per call.
func (t *HostType) DecimalValue(d Decimal) Value {
	return Value{kind: ValHost, num: t.valueID, ref: &d}
}

// IntervalValue builds a value of this interval-class type. It resolves nothing per call.
func (t *HostType) IntervalValue(iv Interval) Value {
	return Value{kind: ValHost, num: t.valueID, ref: iv}
}

// JSONBValue builds a value of this jsonb-class type from a canonical tree, as [JSONBValue] takes
// one. It resolves nothing per call.
func (t *HostType) JSONBValue(n JSONNode) Value {
	return Value{kind: ValHost, num: t.valueID, ref: &n}
}

// HostFloatValue builds a value of the float-class host type named typeName.
func HostFloatValue(typeName string, f float64) Value {
	return Value{kind: ValHost, num: int64(math.Float64bits(f)), ref: hostFloat{nameOnlyHostType(typeName)}}
}

// HostDecimalValue builds a value of the decimal-class host type named typeName.
func HostDecimalValue(typeName string, d Decimal) Value {
	return Value{kind: ValHost, num: nameOnlyHostType(typeName).internID(), ref: &d}
}

// HostIntervalValue builds a value of the interval-class host type named typeName.
func HostIntervalValue(typeName string, iv Interval) Value {
	return Value{kind: ValHost, num: nameOnlyHostType(typeName).internID(), ref: iv}
}

// HostJSONBValue builds a value of the jsonb-class host type named typeName.
func HostJSONBValue(typeName string, n JSONNode) Value {
	return Value{kind: ValHost, num: nameOnlyHostType(typeName).internID(), ref: &n}
}

// HostFloat returns the value of a float-class host value; ok is false for any other value.
func (v Value) HostFloat() (f float64, ok bool) {
	if v.kind != ValHost {
		return 0, false
	}
	r, isFloat := v.ref.(hostFloat)
	if !isFloat {
		return 0, false
	}
	if r.e.class() == layoutFloat32 {
		return float64(math.Float32frombits(uint32(v.num))), true
	}
	return math.Float64frombits(uint64(v.num)), true
}

// HostDecimal returns the value of a decimal-class host value; ok is false for any other value.
func (v Value) HostDecimal() (d Decimal, ok bool) {
	if v.kind != ValHost {
		return Decimal{}, false
	}
	p, isDec := v.ref.(*Decimal)
	if !isDec {
		return Decimal{}, false
	}
	return *p, true
}

// HostInterval returns the value of an interval-class host value; ok is false for any other value.
func (v Value) HostInterval() (iv Interval, ok bool) {
	if v.kind != ValHost {
		return Interval{}, false
	}
	iv, ok = v.ref.(Interval)
	return iv, ok
}

// HostJSONB returns the value of a jsonb-class host value; ok is false for any other value. The tree
// is shared with the value: do not modify it.
func (v Value) HostJSONB() (n JSONNode, ok bool) {
	if v.kind != ValHost {
		return JSONNode{}, false
	}
	p, isNode := v.ref.(*JSONNode)
	if !isNode {
		return JSONNode{}, false
	}
	return *p, true
}

// hostFloat is the ref of a float-class host value: its type, and in num its carrier's bits — a
// float32 class's binary32 bits (as Float32Value holds them, so a lane reads them as f32's), a float64
// class's binary64 bits. A value built by name (a name-only entry, of no class yet) holds binary64
// bits until bindCarried re-forms it into its class.
type hostFloat struct{ e *hostTypeEntry }

// floatCarrier is the built-in value of a float class holding f: an f32 of f rounded to binary32 when
// f32, else an f64.
func floatCarrier(f float64, f32 bool) Value {
	if f32 {
		return Float32Value(float32(f))
	}
	return Float64Value(f)
}

// carriedClass reports whether layout class c's host values are held in its class's built-in form
// (hostCarried): the float32, float64, decimal, interval and jsonb classes.
// It is one load: the storage read path (readHostUse) asks it of every host use it decodes.
func carriedClass(c layoutClass) bool { return int(c) < len(carriedClasses) && carriedClasses[c] }

var carriedClasses = func() (t [len(layoutClasses)]bool) {
	for _, c := range []layoutClass{layoutFloat32, layoutFloat64, layoutDecimal, layoutInterval, layoutJsonb} {
		t[c] = true
	}
	return t
}()

// isCarried reports a ValHost value held in its class's built-in form (a float, decimal, interval
// or jsonb class's).
func (v Value) isCarried() bool {
	switch v.ref.(type) {
	case hostFloat, *Decimal, Interval, *JSONNode:
		return v.kind == ValHost
	}
	return false
}

// hostCarried is a ValHost value of a float, decimal, interval or jsonb class as the built-in value
// of its class (its carrier: Float64Value or Float32Value, DecimalValue, IntervalValue, JSONBValue),
// which every byte rule reads; ok is false for any other value. It allocates nothing.
func (v Value) hostCarried() (Value, bool) {
	if v.kind != ValHost {
		return Value{}, false
	}
	switch r := v.ref.(type) {
	case hostFloat:
		if r.e.class() == layoutFloat32 {
			return Value{kind: ValFloat32, num: v.num}, true
		}
		return Value{kind: ValFloat64, num: v.num}, true
	case *Decimal:
		return Value{kind: ValDecimal, ref: r}, true
	case Interval:
		return Value{kind: ValInterval, ref: r}, true
	case *JSONNode:
		return Value{kind: ValJSONB, ref: r}, true
	}
	return Value{}, false
}

// carrierOf is v's carrier when v is a carried host value (hostCarried), else v.
func carrierOf(v Value) Value {
	if c, ok := v.hostCarried(); ok {
		return c
	}
	return v
}

// hostClassValueOf is the value of host type e (of a float, decimal, interval or jsonb class) whose
// carrier is c, the built-in value of e's class; NULL stays NULL. It takes c's payload without a
// copy.
func hostClassValueOf(e *hostTypeEntry, c Value) Value {
	switch c.kind {
	case ValFloat32, ValFloat64:
		// The carrier's bits, its class's (hostFloat).
		return Value{kind: ValHost, num: c.num, ref: hostFloat{e}}
	case ValDecimal, ValInterval, ValJSONB:
		return Value{kind: ValHost, num: e.internID(), ref: c.ref}
	}
	return c
}

// classForm names the form a value of carried class c is built in (host-types.md §2.1): "a float",
// "a decimal", "an interval", "a jsonb value".
func classForm(c layoutClass) string {
	switch c {
	case layoutFloat32, layoutFloat64:
		return "a float"
	case layoutDecimal:
		return "a decimal"
	case layoutInterval:
		return "an interval"
	}
	return "a jsonb value"
}

// carriedForm names the form a carried host value was built in.
func (v Value) carriedForm() string {
	switch v.ref.(type) {
	case hostFloat:
		return "a float"
	case *Decimal:
		return "a decimal"
	case Interval:
		return "an interval"
	}
	return "a jsonb value"
}

// bindCarried re-forms a carried value built for type e (its form already checked) into e's class:
// a float32 class rounds its float to binary32, and a decimal is checked against the decimal class's
// limits (22003).
func bindCarried(v Value, e *hostTypeEntry) (Value, error) {
	c, _ := v.hostCarried()
	switch e.class() {
	case layoutFloat32:
		c = Float32Value(float32(c.asF64()))
	case layoutFloat64:
		c = Float64Value(c.asF64())
	case layoutDecimal:
		d, err := c.decimal().checkCap()
		if err != nil {
			return Value{}, err
		}
		c = DecimalValue(d)
	}
	return hostClassValueOf(e, c), nil
}

// classLaneOf is the lane a type of class c registers its typmod in: "int", "bool", "bytes", or the
// carried class's ("float", "decimal", "interval", "jsonb").
func classLaneOf(c layoutClass) string {
	switch {
	case c == layoutBool:
		return "bool"
	case layoutClasses[c].integer:
		return "int"
	case c == layoutFloat32, c == layoutFloat64:
		return "float"
	case c == layoutDecimal:
		return "decimal"
	case c == layoutInterval:
		return "interval"
	case c == layoutJsonb:
		return "jsonb"
	}
	return "bytes"
}

// lanePhrase names lane's classes in RegisterType's messages: "an integer class", "a bytes class",
// "a float class", ….
func lanePhrase(lane string) string {
	switch lane {
	case "int":
		return "an integer class"
	case "interval":
		return "an interval class"
	}
	return "a " + lane + " class"
}

// laneTypmodForm is the registration method of lane's typmod (RegisterType's 22023 names it).
func laneTypmodForm(lane string) string {
	switch lane {
	case "int":
		return "WithIntTypmod"
	case "float":
		return "WithFloatTypmod"
	case "decimal":
		return "WithDecimalTypmod"
	case "interval":
		return "WithIntervalTypmod"
	case "jsonb":
		return "WithJSONBTypmod"
	}
	return "WithTypmod"
}

// checkClassLanes is RegisterType's check of a float, decimal, interval or jsonb class type
// (builtin-registration.md §7 step 6c item 6d): its input and output, and no form a carried class
// does not take — a session or typmod-aware input, a class rule (the class rule stays the integer
// and bytes lanes'), or a stored range (an integer class's) — each SQLSTATE 22023.
func (t *HostType) checkClassLanes() error {
	c := layoutClasses[t.class].name
	switch {
	case t.codec == "" && (t.classInput == nil || t.classOutput == nil):
		return newError(InvalidParameterValue, "host type "+t.name+": input and output are required")
	case t.sessionInput != nil || t.intSessionInput != nil:
		return newError(InvalidParameterValue, fmt.Sprintf("host type %s: a %s class takes no session input", t.name, c))
	case t.typmodInput != nil || t.intTypmodInput != nil:
		return newError(InvalidParameterValue, fmt.Sprintf("host type %s: a %s class takes no typmod input", t.name, c))
	case t.classRule != nil:
		return newError(InvalidParameterValue, "host type "+t.name+": a class rule needs an integer or bytes class")
	}
	return nil
}

// carriesClass reports a host type of a float, decimal, interval or jsonb class whose values are
// ValHost carrying its class's built-in value (hostCarried): every one but a built-in's own entry,
// whose values keep their inline kind. False for nil.
func (e *hostTypeEntry) carriesClass() bool {
	return e != nil && !e.isPreloaded && e.valueKind == 0 && carriedClass(e.class())
}
