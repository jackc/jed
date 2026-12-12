package jed

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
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

// HostIntInput parses an integer-class host type's text form into its value (spec/design/host-types.md
// §2.1). It must be a pure function of text. Errors are raised as for [HostTypeInput]; a value
// outside the class's range is SQLSTATE 22003.
type HostIntInput func(text string) (int64, error)

// HostIntOutput renders an integer-class host type's value as text. It must be a pure function of v.
type HostIntOutput func(v int64) string

// HostBoolInput parses a bool-class host type's text form into its value (spec/design/host-types.md
// §2.1). It must be a pure function of text. Errors are raised as for [HostTypeInput].
type HostBoolInput func(text string) (bool, error)

// HostBoolOutput renders a bool-class host type's value as text. It must be a pure function of v.
type HostBoolOutput func(v bool) string

// HostIntClass is the layout class of an integer host type: the width its values are stored in.
type HostIntClass uint8

const (
	// HostInt16 stores values from -32768 to 32767 in two bytes.
	HostInt16 HostIntClass = iota
	// HostInt32 stores values from -2147483648 to 2147483647 in four bytes.
	HostInt32
	// HostInt64 stores any int64 in eight bytes.
	HostInt64
)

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
	// class and width are the type's layout class (spec/design/host-types.md §2.1): varbytes unless
	// built by NewHostBytesType (bytes, width n), NewHostIntType or NewHostBoolType. width is an int
	// so RegisterType can reject one outside 1…255.
	class      layoutClass
	width      int
	intInput   HostIntInput
	intOutput  HostIntOutput
	boolInput  HostBoolInput
	boolOutput HostBoolOutput
	// classInput and classOutput are the input and output of a type of the float32, float64,
	// decimal, interval or jsonb class (NewHostFloatType, …; host_class_lanes.go), over the class's
	// built-in carrier value; classTypmodApply is its typmod_apply in that form, and classLane the
	// lane its typmod was registered in ("" for none).
	classInput       func(text string) (Value, error)
	classOutput      func(c Value) string
	classTypmodApply func(c Value, tm int32, explicit bool) (Value, error)
	classLane        string
	// storedRange is an integer-class type's stored-range check (WithStoredRange, A-3): a decoded
	// value it rejects is XX001.
	storedRange func(v int64) bool
	// nameEntry is the name-only entry an integer value built by IntValue, or a boolean value built
	// by BoolValue, carries.
	nameEntry *hostTypeEntry
	// valueID is the interned id of the name-only entry a value built by Value carries, resolved
	// once here so building a value takes no lock and looks nothing up (host-types.md §3 "Building a
	// value").
	valueID int64
	// key is a custom key (WithKey) and notComparable a non-comparable type (NotComparable),
	// host-types.md §2.3; RegisterType rejects both together or either off varbytes.
	key           HostTypeKey
	notComparable bool
	// category and preferred are PostgreSQL's typcategory and typispreferred (host-types.md §2.4):
	// 'U' and false unless WithCategory / Preferred set them.
	category  byte
	preferred bool
	// typmodIn, typmodOut and typmodApply (or intTypmodApply for an integer class) are the type's
	// type modifier (WithTypmod / WithTextTypmod / WithIntTypmod, host-types.md §2.5); nil when it takes none.
	typmodIn       func(*typeMod) (int32, error)
	typmodOut      HostTypmodOut
	typmodApply    HostTypmodApply
	intTypmodApply HostIntTypmodApply
	// classRule is the type's class rule (WithClassRule, layout-classes.md §13.7 7i): the class a
	// use with a typmod takes; nil when every use takes the registered class.
	classRule HostClassRule
	// typmodInput or intTypmodInput is the type's typmod-aware input (WithTypmodInput,
	// WithSessionTypmodInput, …; host-types.md §2.5, builtin-registration.md §7 step 6c item 6c), in
	// its class's lane form and taking the session context (nil unless typmodReadsSession); nil when
	// the type has none.
	typmodInput        HostSessionTypmodInput
	intTypmodInput     HostIntSessionTypmodInput
	typmodReadsSession bool
	// sessionInput or intSessionInput is the type's session-reading input (WithSessionInput,
	// WithIntSessionInput; host-types.md §5.1, C2), which replaces input / intInput wherever text is
	// read; nil when the type's input reads no session.
	sessionInput    HostSessionInput
	intSessionInput HostIntSessionInput
	// codec is the named type codec (spec/functions/kernels.toml [[codec]]) the type's input and
	// output come from — NewHostCodecType's, or a built-in type's (builtin-registration.md §3.6
	// item 1); "" for a type with its own callbacks.
	codec string
	// builtin is the scalars.toml row of one of jed's own types, registered by registerBuiltins under
	// the reserved component (builtin-registration.md §3.6, D5, D6); nil for a host type. Its role
	// (with a role type's family group) and its inline value form are fields a host type does not
	// set (§5); a non-role type's family is the type alone (§7 step 6c item 6b).
	builtin *scalarLayoutRow
	// interned is a built-in type's one process-wide entry (§3.6 item 2): RegisterType registers it
	// in every environment, so a built-in's id is constant and interning is process-wide.
	interned *hostTypeEntry
}

// NewHostCodecType returns a host type whose text input and output are the named engine type codec
// (spec/functions/kernels.toml [[codec]], builtin-registration.md §3.6 item 1): its layout class is
// the codec's, and its values are of that class's host form — a body for bytes(n) and varbytes, an
// integer for an integer class, a boolean for bool. [EngineCodecs] lists the codecs offered; naming
// one that does not exist is SQLSTATE 42883 at registration, and one not offered to a host type
// (its class not yet a host's, or it has a type modifier or reads the session) 0A000.
func NewHostCodecType(name, componentID, codec string) *HostType {
	t := &HostType{name: name, componentID: componentID, class: layoutVarbytes, codec: codec, category: 'U'}
	if c := engineCodecNamed(codec); c != nil {
		t.class, t.width = c.row.class, int(c.row.param)
	}
	switch {
	case t.class == layoutBool:
		t.nameEntry = nameOnlyBoolHostType(name)
	case layoutClasses[t.class].integer, t.class == layoutFloat32, t.class == layoutFloat64:
		t.nameEntry = nameOnlyHostType(name)
	default:
		t.valueID = nameOnlyHostType(name).internID()
	}
	return t
}

// HostClass is a layout class a class rule names (spec/design/host-types.md §2.1, §2.5): build
// one with [HostClassOfInt], [HostClassOfBytes], [HostClassVarbytes] or [HostClassBool]. The zero
// value names no class.
type HostClass struct {
	class layoutClass
	width int
	set   bool
}

// HostClassOfInt is the integer class c.
func HostClassOfInt(c HostIntClass) HostClass {
	switch c {
	case HostInt16:
		return HostClass{class: layoutInt16, set: true}
	case HostInt32:
		return HostClass{class: layoutInt32, set: true}
	}
	return HostClass{class: layoutInt64, set: true}
}

// HostClassOfBytes is the class bytes(n), whose values are exactly n bytes (1 ≤ n ≤ 255).
func HostClassOfBytes(n int) HostClass { return HostClass{class: layoutBytes, width: n, set: true} }

// HostClassVarbytes is the class varbytes, whose values are bytes of any length.
func HostClassVarbytes() HostClass { return HostClass{class: layoutVarbytes, set: true} }

// HostClassBool is the class bool. No class rule may name it (a bool-class type takes no type
// modifier, and a rule names only its registered class's value form).
func HostClassBool() HostClass { return HostClass{class: layoutBool, set: true} }

// String names the class as jed's messages do: int16, bytes(3), varbytes, ….
func (c HostClass) String() string {
	switch {
	case !c.set:
		return "none"
	case c.class == layoutBytes:
		return fmt.Sprintf("bytes(%d)", c.width)
	}
	return layoutClasses[c.class].name
}

// HostClassRule is a type's class rule (spec/design/host-types.md §2.5; layout-classes.md §13.7
// 7i): the layout class a use declared with typmod stores in. It must be a pure function of typmod
// and may name only a class of the registered class's value form — int16, int32 or int64 for an
// integer type, bytes(n) or varbytes for a bytes type.
type HostClassRule func(typmod int32) HostClass

// WithClassRule gives a type that takes a type modifier a class rule (spec/design/host-types.md
// §2.5): a use declared with a typmod — a column, composite field, array element or domain base
// written `t(3)` — stores, keys and indexes its values in rule(3)'s class, while its values keep the
// registered class's form, equality and order everywhere else. RegisterType rejects it on a type
// with no type modifier, a custom key or not comparable (SQLSTATE 22023), and RegisterGistOpclass on
// a type that has one.
func (t *HostType) WithClassRule(rule HostClassRule) *HostType { t.classRule = rule; return t }

// HostTypmodIn turns the integer modifiers written after a type's name (`bounded(3)`: [3]) into its
// typmod, a non-negative int32, or fails (spec/design/host-types.md §2.5). A returned *EngineError
// is raised as is; any other error as SQLSTATE 22023. It must be a pure function of mods.
type HostTypmodIn func(mods []int64) (int32, error)

// HostTextTypmodIn receives a bytes-class type's one or two identifier or integer modifiers.
// Unquoted identifiers are folded and integers are formatted in decimal. Its result and error
// contract are those of [HostTypmodIn].
type HostTextTypmodIn func(mods []string) (int32, error)

// HostTypmodOut renders a typmod as the text that follows the type's name (`(3)`). It must be a
// pure function of typmod.
type HostTypmodOut func(typmod int32) string

// HostTypmodApply coerces a bytes-class value's body to a typmod: explicit is true for a cast or
// typed literal, false for a store into a column, field, domain or array element declared with it
// (spec/design/host-types.md §2.5). It must be a pure function of its arguments.
type HostTypmodApply func(body []byte, typmod int32, explicit bool) ([]byte, error)

// HostIntTypmodApply is [HostTypmodApply] for an integer-class type: it takes and returns the value.
type HostIntTypmodApply func(v int64, typmod int32, explicit bool) (int64, error)

// setTypmod replaces the whole declaration. An earlier apply routine from
// another lane cannot satisfy or mask this registration.
func (t *HostType) setTypmod(lane string, in func(*typeMod) (int32, error), out HostTypmodOut) {
	t.classLane, t.typmodIn, t.typmodOut = lane, in, out
	t.typmodApply, t.intTypmodApply, t.classTypmodApply = nil, nil, nil
}

// WithTypmod gives a bytes-class type (varbytes or bytes(n)) a type modifier, as varchar(n) has one
// (spec/design/host-types.md §2.5): in reads the modifiers written after the name, out renders a
// typmod after the name, and apply coerces a value to a typmod wherever one is declared or cast to.
// RegisterType rejects it on an integer class (SQLSTATE 22023; use WithIntTypmod).
func (t *HostType) WithTypmod(in HostTypmodIn, out HostTypmodOut, apply HostTypmodApply) *HostType {
	t.setTypmod("bytes", integerTypmodReader(in), out)
	t.typmodApply = apply
	return t
}

// WithTextTypmod is [HostType.WithTypmod] with support for identifier arguments,
// as in shape(Point,4326). The stored modifier remains a nonnegative int32.
func (t *HostType) WithTextTypmod(in HostTextTypmodIn, out HostTypmodOut, apply HostTypmodApply) *HostType {
	t.setTypmod("bytes", nil, out)
	t.typmodApply = apply
	if in != nil {
		t.typmodIn = func(tm *typeMod) (int32, error) { return in(tm.modifierText(false)) }
	}
	return t
}

// WithIntTypmod is [HostType.WithTypmod] for an integer-class type, whose apply takes and returns the
// value. RegisterType rejects it on a bytes class (SQLSTATE 22023).
func (t *HostType) WithIntTypmod(in HostTypmodIn, out HostTypmodOut, apply HostIntTypmodApply) *HostType {
	t.setTypmod("int", integerTypmodReader(in), out)
	t.intTypmodApply = apply
	return t
}

// HostTypmodInput reads a bytes-class type's text under a declared typmod (spec/design/host-types.md
// §2.5), PostgreSQL's typinput(text, typioparam, typmod): it replaces the input followed by
// typmod_apply wherever text is read into a use declared with a typmod. It must be a pure function
// of its arguments. Its errors are raised as the input's are ([HostTypeInput]).
type HostTypmodInput func(text string, typmod int32) ([]byte, error)

// HostIntTypmodInput is [HostTypmodInput] for an integer-class type: it returns the value.
type HostIntTypmodInput func(text string, typmod int32) (int64, error)

// HostSessionInput is a bytes-class type's session-reading input (spec/design/host-types.md §5.1):
// it reads text as [HostTypeInput] does, and may read the session time zone, the input collation and
// the transaction clock through ctx ([HostContext.TimeZoneOffset], [HostContext.Collation],
// [HostContext.TransactionTime]), which makes the type's input STABLE, as timestamptz's is. It must
// be a pure function of its arguments and what it reads through ctx; the random source is not
// readable (SQLSTATE 38004). ctx is valid only during the call.
type HostSessionInput func(ctx *HostContext, text string) ([]byte, error)

// HostIntSessionInput is [HostSessionInput] for an integer-class type: it returns the value.
type HostIntSessionInput func(ctx *HostContext, text string) (int64, error)

// HostSessionTypmodInput is a bytes-class type's typmod-aware input that reads the session: a
// [HostTypmodInput] taking the context of a [HostSessionInput].
type HostSessionTypmodInput func(ctx *HostContext, text string, typmod int32) ([]byte, error)

// HostIntSessionTypmodInput is [HostSessionTypmodInput] for an integer-class type.
type HostIntSessionTypmodInput func(ctx *HostContext, text string, typmod int32) (int64, error)

// WithTypmodInput gives a bytes-class type with a type modifier a typmod-aware input
// (spec/design/host-types.md §2.5): a typed or cast literal `H(3) '…'`, a cast of text to `H(3)`, a
// store of text into an `H(3)` use and a record or array text read under a declared typmod read the
// text with it, in place of the input followed by typmod_apply. A value that is not text still takes
// typmod_apply. RegisterType rejects it on a type with no type modifier or of an integer class
// (SQLSTATE 22023; use WithIntTypmodInput).
func (t *HostType) WithTypmodInput(in HostTypmodInput) *HostType {
	t.typmodInput, t.intTypmodInput, t.typmodReadsSession = nil, nil, false
	if in != nil {
		t.typmodInput = func(_ *HostContext, text string, tm int32) ([]byte, error) { return in(text, tm) }
	}
	return t
}

// WithIntTypmodInput is [HostType.WithTypmodInput] for an integer-class type. RegisterType rejects it
// on a bytes class (SQLSTATE 22023).
func (t *HostType) WithIntTypmodInput(in HostIntTypmodInput) *HostType {
	t.typmodInput, t.intTypmodInput, t.typmodReadsSession = nil, nil, false
	if in != nil {
		t.intTypmodInput = func(_ *HostContext, text string, tm int32) (int64, error) { return in(text, tm) }
	}
	return t
}

// WithSessionTypmodInput is [HostType.WithTypmodInput] with an input that reads the session through
// its context, as [HostType.WithSessionInput]'s does; it makes the type's input STABLE.
func (t *HostType) WithSessionTypmodInput(in HostSessionTypmodInput) *HostType {
	t.typmodInput, t.intTypmodInput, t.typmodReadsSession = in, nil, in != nil
	return t
}

// WithIntSessionTypmodInput is [HostType.WithSessionTypmodInput] for an integer-class type.
func (t *HostType) WithIntSessionTypmodInput(in HostIntSessionTypmodInput) *HostType {
	t.typmodInput, t.intTypmodInput, t.typmodReadsSession = nil, in, in != nil
	return t
}

// WithSessionInput gives a bytes-class type a session-reading input (spec/design/host-types.md §5.1,
// builtin-registration.md §4 C2) in place of the input it was built with, which may then be nil:
// every cast, literal, store and bound parameter reads text with it, passing the session context. Its
// input is STABLE, as timestamptz's is: a literal whose read consulted the session (a context read of
// the time zone, the input collation or the transaction clock) is not folded into a cached plan and
// is not admitted in an index expression or predicate or a generated column (SQLSTATE 42P17), and a
// cast of text to the type is STABLE; a literal that read nothing stays immutable. The output stays
// pure. RegisterType rejects it on an integer or bool class (SQLSTATE 22023; use
// WithIntSessionInput).
func (t *HostType) WithSessionInput(in HostSessionInput) *HostType {
	t.sessionInput, t.intSessionInput = in, nil
	return t
}

// WithIntSessionInput is [HostType.WithSessionInput] for an integer-class type, in place of its
// integer input. RegisterType rejects it on a bytes or bool class (SQLSTATE 22023).
func (t *HostType) WithIntSessionInput(in HostIntSessionInput) *HostType {
	t.sessionInput, t.intSessionInput = nil, in
	return t
}

// WithCategory sets the type's category (spec/design/host-types.md §2.4), PostgreSQL's
// typcategory: one printable ASCII character, 'U' (user-defined) by default. The upper-case
// letters are PostgreSQL's own categories (N numeric, S string, I network, …), and a type may claim
// one to join it. The category steers which host candidate an unknown argument selects and how
// the type unifies with others in CASE, COALESCE, VALUES and set operations. RegisterType rejects
// a character outside 0x20–0x7E (SQLSTATE 22023).
func (t *HostType) WithCategory(c byte) *HostType { t.category = c; return t }

// Preferred marks the type as a preferred type of its category (spec/design/host-types.md §2.4),
// PostgreSQL's typispreferred, as text is among the string types.
func (t *HostType) Preferred() *HostType { t.preferred = true; return t }

// HostTypeKey is a host type's custom key (spec/design/host-types.md §2.3): a total function of a
// value's body whose bytes order and equate the type's values. It cannot fail.
type HostTypeKey func(body []byte) []byte

// WithKey makes the type compare by a custom key instead of its body (host-types.md §2.3): two
// values are equal iff their keys are equal, and one sorts before another iff its key is bytewise
// smaller. A varbytes type only.
func (t *HostType) WithKey(key HostTypeKey) *HostType { t.key = key; return t }

// NotComparable makes the type have no equality or order, as json has none (host-types.md §2.3):
// comparisons, DISTINCT, GROUP BY, ORDER BY and keys over it are errors. A varbytes type only.
func (t *HostType) NotComparable() *HostType { t.notComparable = true; return t }

// NewHostType returns a host type named name (a lowercase SQL identifier) with the given component
// identity — a stable string naming the implementation, such as "com.example/inet" — and text
// input and output. Its version starts at 0.
func NewHostType(name, componentID string, input HostTypeInput, output HostTypeOutput) *HostType {
	return &HostType{name: name, componentID: componentID, class: layoutVarbytes, input: input, output: output, valueID: nameOnlyHostType(name).internID(), category: 'U'}
}

// NewHostBytesType returns a host type whose values are exactly n bytes (layout class bytes(n),
// 1 ≤ n ≤ 255; spec/design/host-types.md §2.1). Its values are stored, keyed and indexed as a
// fixed-width column, as uuid's 16 bytes are; they compare bytewise. input must return n bytes.
func NewHostBytesType(name, componentID string, n int, input HostTypeInput, output HostTypeOutput) *HostType {
	t := NewHostType(name, componentID, input, output)
	t.class, t.width = layoutBytes, n
	return t
}

// NewHostIntType returns a host type whose values are integers of the given class
// (spec/design/host-types.md §2.1). Its values are stored, keyed and indexed as the built-in
// integer of that width is, and compare numerically. Build values with [HostType.IntValue] or
// [HostIntValue] and read them with [Value.HostInt].
func NewHostIntType(name, componentID string, class HostIntClass, input HostIntInput, output HostIntOutput) *HostType {
	lc := layoutInt64
	switch class {
	case HostInt16:
		lc = layoutInt16
	case HostInt32:
		lc = layoutInt32
	}
	return &HostType{name: name, componentID: componentID, class: lc, intInput: input, intOutput: output, nameEntry: nameOnlyHostType(name), category: 'U'}
}

// NewHostBoolType returns a host type whose values are booleans (layout class bool,
// spec/design/host-types.md §2.1). Its values are stored, keyed and indexed as the built-in boolean
// is, false before true, but it is not boolean: WHERE and the other places that need a boolean do
// not take it. Build values with [HostType.BoolValue] or [HostBoolValue] and read them with
// [Value.HostBool].
func NewHostBoolType(name, componentID string, input HostBoolInput, output HostBoolOutput) *HostType {
	return &HostType{name: name, componentID: componentID, class: layoutBool, boolInput: input, boolOutput: output, nameEntry: nameOnlyBoolHostType(name), category: 'U'}
}

// BoolValue builds a value of this bool-class type, to return from a host function or bind as a
// parameter. It resolves nothing per call.
func (t *HostType) BoolValue(v bool) Value {
	return Value{kind: ValHost, num: boolNum(v), ref: t.nameEntry}
}

// boolNum is a boolean's lane integer: 1 for true, 0 for false.
func boolNum(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

// IntValue builds a value of this integer-class type, to return from a host function or bind as a
// parameter. It resolves nothing per call. A value outside the class's range is SQLSTATE 22003
// where the engine receives it.
func (t *HostType) IntValue(v int64) Value {
	return Value{kind: ValHost, num: v, ref: t.nameEntry}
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

// HostGistPredicate describes one concrete scalar predicate with a lossy GiST bound.
type HostGistPredicate struct {
	Name string
	Args []string
	// IndexedArgs lists the zero-based argument positions that may supply the index key.
	IndexedArgs []int
	// Prepare receives the other, non-NULL arguments in SQL order once per probe. Its
	// test must retain every bound containing a possible match or error. A nil test
	// admits every bound. The executor evaluates the original predicate on each candidate.
	Prepare func(indexedArg int, args []Value) func(bound []byte) bool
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
	// PredicateBounds lists strict immutable boolean functions with prepared bounds.
	PredicateBounds []HostGistPredicate
	// Ordering lists operators whose distances have a lower bound on each GiST entry.
	Ordering []HostGistOrder
	// LeafKey returns the bound of one value. nil means the body itself.
	LeafKey func(body []byte) []byte
	// Union returns a bound covering both bounds.
	Union func(a, b []byte) []byte
	// CanonicalUnion lets removals skip unrelated subtrees. Enable it only
	// when Union(cover, leaf) returns cover byte for byte for every nonempty
	// subtree cover and every leaf below it, including singleton subtrees.
	CanonicalUnion bool
	// Consistent reports whether a row whose value lies under bound could satisfy
	// `value SYMBOL query`. It may answer true too often (the row is rechecked), never false
	// wrongly. Optional for classes with only ordering or predicate bounds.
	Consistent func(bound []byte, symbol string, query Value) bool
	// ComponentID and Version identify the opclass's routines, which a GiST index over it records
	// (builtin-registration.md §7 step 7c): a reopen under another identity or version makes the
	// index unusable until REINDEX. Empty and 0 take the type's own.
	ComponentID string
	Version     uint32
}

// GinSearchMode is how a host GIN opclass's query terms combine (builtin-registration.md §7 step
// 7e; PostgreSQL's GIN search modes).
type GinSearchMode int

const (
	// GinSearchAny: a row holding any of the terms is a candidate; no terms match nothing.
	GinSearchAny GinSearchMode = iota
	// GinSearchAll: a row holding every term is a candidate; no terms make every row one.
	GinSearchAll
	// GinSearchEverything: every row is a candidate (the index cannot narrow the query).
	GinSearchEverything
)

// HostGinOpclass is a GIN operator class for a host type that is not an array
// (builtin-registration.md §7 step 7e): the index holds, for every row, the terms ExtractValue
// yields from its value, and answers `col SYMBOL query` from the terms ExtractQuery yields. jed
// sorts and deduplicates terms by their bytes and rechecks every candidate row with the operator,
// so a term set that is too wide costs work, never a wrong row. A bytes-class type's routines see
// its body; an integer- or bool-class type's its key bytes, as a GiST opclass's do.
type HostGinOpclass struct {
	// Name is the opclass name, accepted after the column in CREATE INDEX … USING gin (col name).
	Name string
	// Operators lists the operators the index can accelerate: each a registered host operator
	// (Symbol, the type, Right).
	Operators []HostGistOperator
	// ExtractValue returns the terms of one stored value (in any order; duplicates are dropped).
	ExtractValue func(body []byte) [][]byte
	// ExtractQuery returns the terms a row must hold to satisfy `value SYMBOL query`, and how they
	// combine.
	ExtractQuery func(symbol string, query Value) ([][]byte, GinSearchMode)
	// ComponentID and Version identify the opclass's routines, which a GIN index over it records:
	// a reopen under another identity or version makes the index unusable until REINDEX. Empty and
	// 0 take the type's own.
	ComponentID string
	Version     uint32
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
	// component is the extension-level component that registered the type, which owns its casts
	// and GiST opclass (builtin-registration.md D1 item 5, component_order.go); distinct from
	// componentID, the type's persisted identity.
	component string
	version   uint32
	input     HostTypeInput
	output    HostTypeOutput
	// classCode and width are the layout class as its descriptor byte (host-types.md §8; 0 is
	// varbytes, so an entry built without one is varbytes) and, for bytes, its width. A placeholder
	// carries the class its descriptor records, so the bytes stay readable (§8).
	classCode uint8
	width     uint8
	// gistFlag is a placeholder's recorded descriptor bit 6 (the type registers its own GiST
	// opclass); a registered entry answers from gist (ownGist).
	gistFlag bool
	// decPack is the type directory's flags bit 7 (builtin-registration.md §7 step 7f): a decimal-class
	// host type that names decimal_io, so its typmod is numeric(p,s)'s packing and a table column
	// declared with one takes numeric(p,s)'s fixed-width slot (storeColType). A registered entry sets
	// it from its codec, a placeholder from its recorded descriptor, so the slot decodes without the
	// registration (host-types.md §9).
	decPack    bool
	intInput   HostIntInput
	intOutput  HostIntOutput
	boolInput  HostBoolInput
	boolOutput HostBoolOutput
	// floatInput and floatOutput are a preloaded float's input and output (layout-classes.md
	// §13.7 7f): no host type claims a float class, so they have no API type. An f32's value is
	// carried as the f64 of its binary32 value.
	floatInput  func(text string) (float64, error)
	floatOutput func(v float64) string
	// stringInput and stringOutput are the input and output of a preloaded type whose inline value
	// is a string (layout-classes.md §13.7 7g, 7j): text, bpchar, json and jsonpath. Their values stay
	// inline (ValText, ValBpchar, ValJSON, ValJSONPath), never bodies, so they have no API type.
	stringInput  func(text string) (string, error)
	stringOutput func(v string) string
	// valueKind is an inline-only preloaded type's value kind, its codec's (ValText, ValBpchar,
	// ValJSON, ValJSONPath, ValJSONB); 0 for every other entry.
	valueKind ValueKind
	// sessionInput and castIdentityBare are its codec's cast rules (engineCodec): jsonpath's
	// session-aware, metered compile and its node-free identity cast.
	sessionInput     func(text string, prop *propertyTable, m *costMeter) (string, error)
	castIdentityBare bool
	// zoneInput is its codec's input under the session's time zone (timestamptz's, engineCodec); nil
	// for every other entry.
	zoneInput func(text string, zone zoneRef) (n int64, consulted bool, err error)
	// selectLiteral and storedValid are its codec's (engineCodec): a bare string literal an INSERT
	// ... SELECT list projects adapts to it, and the range its stored integer-class body must hold.
	selectLiteral bool
	storedValid   func(v int64) bool
	// inlineTypmod is its codec's rule applying a declared typmod to an inline value (time(p)'s
	// rounding); nil for a type whose typmod is applied elsewhere or that takes none.
	inlineTypmod func(v Value, tm typmod) (Value, error)
	// declTypmodIn is its codec's declared-typmod rule (time(p)); nil for none.
	declTypmodIn func(tm *typeMod) (typmod, error)
	// typmodInput is its codec's input under a declared typmod (an interval read under its
	// qualifier); nil where the typmod applies after the input.
	typmodInput func(text string, tm typmod) (Value, error)
	// clockLiteral is its codec's classification of a literal naming the transaction clock (date's
	// 'today'); nil for none.
	clockLiteral func(text string) (offsetDays int32, epoch, ok bool)
	// jsonbInput and jsonbOutput are the preloaded jsonb's input and output (layout-classes.md §13.7
	// 7j): its values stay inline (ValJSONB), and no host type claims the class, so they have no API
	// type.
	jsonbInput  func(text string) (JSONNode, error)
	jsonbOutput func(v *JSONNode) string
	// decimalInput, decimalOutput, intervalInput and intervalOutput are the preloaded decimal's and
	// interval's input and output (layout-classes.md §13.7 7h): their values stay inline
	// (ValDecimal, ValInterval), and no host type claims either class, so they have no API type.
	decimalInput   func(text string) (Decimal, error)
	decimalOutput  func(v Decimal) string
	intervalInput  func(text string) (Interval, error)
	intervalOutput func(v Interval) string
	// widthOfTypmod is the type's rule from a declared typmod to the stored width of a table
	// column's slot (layout-classes.md §14 item 11; §13.7 7h item 2): 0 keeps the class's
	// variable-width codec. Read once per column when its stored type is built (storeColType), never
	// per value. Only the preloaded decimal has one; nil for every other type.
	widthOfTypmod func(tm typmod) uint8
	// classInput, classOutput, classTypmodApply and classTypmodInput are a host-registered type's of
	// the float32, float64, decimal, interval or jsonb class (builtin-registration.md §7 step 6c item
	// 6d; host_class_lanes.go), each over its class's built-in carrier value (Float64Value,
	// DecimalValue, IntervalValue, JSONBValue; Float32Value for float32): its input, output and
	// typmod_apply, and the typmod input interval_io brings. nil for every other entry.
	classInput       func(text string) (Value, error)
	classOutput      func(c Value) string
	classTypmodApply func(c Value, tm int32, explicit bool) (Value, error)
	classTypmodInput func(text string, tm int32) (Value, error)
	gist             *hostGistEntry
	namedGist        []*hostGistEntry
	// gin is the type's own GIN opclass (builtin-registration.md §7 step 7e), nil when none.
	gin *hostGinEntry
	// unavailable is the reason the type cannot be used ("" for a registered type).
	unavailable string
	// nameOnly marks the shared entry of a value built by name alone (HostValue), not yet bound.
	nameOnly bool
	// id is the interned id a Value carries (0 until first used; internID).
	id atomic.Int64
	// isPreloaded marks one of jed's own types (host-types.md §2.2), false for a host-registered
	// type or a placeholder. A non-role one's name is the catalog slot its intrinsic functions,
	// operators and casts name (builtin-registration.md §7 step 6c item 6b).
	isPreloaded bool
	// scalar is an inline preloaded type's own scalar; scalarNone for a host-registered type and for
	// the body-held preloaded types, uuid and bytea (builtin-registration.md §3.6 item 5).
	scalar scalarType
	// inline marks a preloaded type whose values keep their built-in inline form (every preloaded
	// type but uuid and bytea, layout-classes.md §13.7 7b item 6, 7c item 4, 7d item 4, 7f item 3,
	// 7g item 5, 7h item 5, 7j item 6): a value is never a host value, and the type's
	// catalog binding carries its own scalar, which every scalar accessor reads (dataType.isScalar).
	inline bool
	// outputString is a preloaded bytes-class type's output over the body as held, so rendering
	// copies no body (uuid_out); nil otherwise.
	outputString func(body string) string
	// kind is how the type compares (host-types.md §2.3), as its descriptor flags record it; key is
	// a registered custom-key type's key (nil on a placeholder, which never compares).
	kind uint8
	key  HostTypeKey
	// category and preferred are the type's typcategory and typispreferred (host-types.md §2.4);
	// category 0 (a placeholder or name-only entry) reads as 'U'.
	category  byte
	preferred bool
	// typmodIn, typmodOut, typmodApply and intTypmodApply are a registered type's type modifier
	// (host-types.md §2.5); nil when it takes none (and on a placeholder).
	typmodIn       func(*typeMod) (int32, error)
	typmodOut      HostTypmodOut
	typmodApply    HostTypmodApply
	intTypmodApply HostIntTypmodApply
	// classRule is a registered type's class rule (host-types.md §2.5; layout-classes.md §13.7 7i):
	// the class a use with a typmod stores in. nil when every use takes the registered class (and on
	// a placeholder, which carries the class its directory entry records).
	classRule HostClassRule
	// hostTypmodInput or hostIntTypmodInput is a registered type's typmod-aware input (host-types.md
	// §2.5, builtin-registration.md §7 step 6c item 6c, A-2), in its class's lane form; it takes the
	// session context when typmodReadsSession. nil for none.
	hostTypmodInput    HostSessionTypmodInput
	hostIntTypmodInput HostIntSessionTypmodInput
	typmodReadsSession bool
	// hostSessionInput or hostIntSessionInput is a registered type's session-reading input
	// (host-types.md §5.1, C2), which replaces input / intInput wherever text is read; nil for none.
	hostSessionInput    HostSessionInput
	hostIntSessionInput HostIntSessionInput
	// zoneOutput marks a type whose value renders in the session time zone wherever the engine
	// renders a timestamptz in it (timezones.md §9.5): a host type naming timestamptz_io, whose
	// codec's session output is timestamptz_out (§7 step 6c item 6c). Its output (hostOutput)
	// renders in UTC where no session is in scope.
	zoneOutput bool
	// dirFlags are a preloaded type's type-directory flags, its scalars.toml rules (layout-classes.md
	// §13.8 item 3); 0 for any other entry.
	dirFlags uint8
	// packTypmod and unpackTypmod are a preloaded type's typmod packing into a type reference's i32
	// and back (§13.8 item 5; format.md *Type reference*); nil for a type that takes no typmod.
	packTypmod   func(tm typmod) int32
	unpackTypmod func(v int32) (typmod, bool)
}

// hasTypmod reports a type that registers a type modifier (host-types.md §2.5).
func (e *hostTypeEntry) hasTypmod() bool { return e.typmodIn != nil }

// categoryPair is the type's (category, preferred) pair (host-types.md §2.4).
func (e *hostTypeEntry) categoryPair() (byte, bool) {
	if e.category == 0 {
		return 'U', false
	}
	return e.category, e.preferred
}

// A host type's kind (host-types.md §2.3) and its descriptor flags bits 0–4 (§8).
const (
	hostKindClass         uint8 = 0
	hostKindCustomKey     uint8 = 0x07 // custom equality, order and key
	hostKindNotComparable uint8 = 0x18 // not equatable, not orderable
	hostKindMask          uint8 = 0x1F
)

// customKey reports a type that compares by its custom key.
func (e *hostTypeEntry) customKey() bool { return e.kind == hostKindCustomKey }

// comparable reports a type with an equality and an order.
func (e *hostTypeEntry) comparable() bool { return e.kind != hostKindNotComparable }

// selectLiteralAdapts reports a type a bare string literal in an INSERT ... SELECT list adapts to
// (grammar.md §24): every host type and every built-in entry with a class codec, and an inline one
// whose codec says so (the datetime types); any other inline one (json, jsonb, jsonpath:
// builtin-registration.md §3.6 item 5) takes it as text and is 42804, as its scalar was.
func (e *hostTypeEntry) selectLiteralAdapts() bool { return !e.inline || e.selectLiteral }

// keyable reports a type with a key encoding: a comparable one, but not one of the jsonb class, which
// has an equality and no key yet — kept by name of the class (layout-classes.md §13.7 7j item 3).
func (e *hostTypeEntry) keyable() bool { return e.comparable() && e.class() != layoutJsonb }

// hostRefKeyable is keyable for a recorded host type use: its kind and class are the descriptor's.
func hostRefKeyable(r *hostTypeRef) bool {
	return r.Kind != hostKindNotComparable && hostClassOfCode[r.ClassCode] != layoutJsonb
}

// preloaded reports one of jed's own types entered through the host-type path (host-types.md §2.2):
// a built-in name, persisted in the type directory with an empty component, never a host value at
// the API.
func (e *hostTypeEntry) preloaded() bool { return e.isPreloaded }

// familyScalar is a role type's scalar member; ok is false for a host-registered type and for a
// non-role built-in (uuid, bytea, json: builtin-registration.md §3.6 item 5), which is its entry
// alone.
func (e *hostTypeEntry) familyScalar() (scalarType, bool) {
	return e.scalar, e.scalarMember()
}

// scalarMember reports a built-in type with a scalar member, which every scalar accessor reads (a
// role type, and each built-in not yet retired, §3.6 item 5).
func (e *hostTypeEntry) scalarMember() bool { return e.isPreloaded && e.scalar != scalarNone }

// The built-in scalar types are registrations (builtin-registration.md §3.6 items 1–2, D6): each is
// a HostType built from its scalars.toml row (builtinTypes) that names its type codec
// (spec/functions/kernels.toml [[codec]]), and registerBuiltins registers every one through
// RegisterType, the role types first. A built-in's entry is built once per process by the same
// conversion RegisterType applies to a host type (HostType.newEntry) and interned in a fixed order
// below, so every environment registers the same entry and its id is constant (§3.6 item 2): uuid
// first (id 1), then bytea, the integers, the temporal types, boolean, the floats, the string types,
// decimal, interval and the json types (host-types.md §2.2).
//
// uuid and bytea hold their values as host bodies (layout-classes.md §13.2, §13.7); every other
// built-in keeps its inline value form (ValInt, ValDate, ValText, ValJSONB, …: 7b item 6, 7c item 4,
// 7d item 4, 7f item 3, 7g item 5, 7h item 5, 7j item 6), its catalog binding carrying its own
// scalar, which every scalar accessor reads (dataType.isScalar). The type-level input and output
// are its codec's; the session-zone input and rendering of timestamptz, the typmods' application
// and every cast stay the engine's (7c item 3, 7g item 3, 7h item 3).
var (
	uuidHostType        = builtinEntry("uuid")
	byteaHostType       = builtinEntry("bytea")
	i16HostType         = builtinEntry("i16")
	i32HostType         = builtinEntry("i32")
	i64HostType         = builtinEntry("i64")
	dateHostType        = builtinEntry("date")
	timeHostType        = builtinEntry("time")
	timestampHostType   = builtinEntry("timestamp")
	timestamptzHostType = builtinEntry("timestamptz")
	boolHostType        = builtinEntry("boolean")
	f32HostType         = builtinEntry("f32")
	f64HostType         = builtinEntry("f64")
	textHostType        = builtinEntry("text")
	bpcharHostType      = builtinEntry("bpchar")
	decimalHostType     = builtinEntry("decimal")
	intervalHostType    = builtinEntry("interval")
	jsonHostType        = builtinEntry("json")
	jsonbHostType       = builtinEntry("jsonb")
	jsonpathHostType    = builtinEntry("jsonpath")
)

// builtinTypes is every built-in scalar type as a registration, in scalars.toml order
// (builtin-registration.md §3.6 item 1). Each names its codec, the codec row naming the type.
var builtinTypes = newBuiltinTypes()

// newBuiltinTypes builds builtinTypes from the generated scalars.toml rows. It builds no value entry
// (NewHostType's name-only entries would take interned ids ahead of the built-ins').
func newBuiltinTypes() []*HostType {
	out := make([]*HostType, 0, len(scalarLayouts))
	for i := range scalarLayouts {
		row := &scalarLayouts[i]
		codec := ""
		for _, c := range engineCodecRows {
			if c.builtin == row.id {
				codec = c.name
			}
		}
		out = append(out, &HostType{
			name: row.id, componentID: "", class: row.class, width: int(row.param),
			// A row whose equality and order are `none` (json, jsonpath) is a not-comparable type
			// (layout-classes.md §13.3 item 4, §13.7 7j item 3). bpchar's custom comparison stays the
			// engine's (7g item 3), so it keeps the class kind.
			notComparable: row.equality == ruleNone && row.order == ruleNone,
			category:      row.category, preferred: row.preferred, codec: codec, builtin: row,
		})
	}
	return out
}

// builtinEntry builds and interns the process-wide entry of the built-in type named name.
func builtinEntry(name string) *hostTypeEntry {
	for _, t := range builtinTypes {
		if t.name == name {
			kind := hostKindClass
			if t.notComparable {
				kind = hostKindNotComparable
			}
			e := t.newEntry(kind, t.width)
			e.internID()
			t.interned = e
			return e
		}
	}
	panic("BUG: no built-in type " + name)
}

// registerBuiltins registers jed's own scalar types through RegisterType, as a host registers its
// own (builtin-registration.md §2, §3.6, D6): the role types first, then every other built-in type,
// each group in scalars.toml order, under the reserved empty component, which only this routine may
// register under (§3.6 item 3), and then the catalog's functions, operators and aggregates as the
// reserved component's tier (§7 step 6a). NewEnvironmentBuilder calls it before the host's first
// call, so a host type reusing a built-in's name is 42710 like any duplicate (D6), and the built-in
// names' kinds are fixed before a host registers one (D10).
func registerBuiltins(b *EnvironmentBuilder) {
	b.seeding = true
	defer func() { b.seeding = false }()
	for _, role := range []bool{true, false} {
		for _, t := range builtinTypes {
			if t.builtin.role != role {
				continue
			}
			if err := b.RegisterType(t); err != nil {
				panic("BUG: registering the built-in type " + t.name + ": " + err.Error())
			}
		}
	}
	// Then jed's functions, operators and aggregates: the catalog rows, as the reserved
	// component's tier (builtin-registration.md §7 step 6a), built once per process.
	b.registerReservedTier(builtinTier())
}

// newEntry is the entry RegisterType registers for t (kind and width validated by it): t's own
// callbacks, or its codec's input and output in its class's value form. A built-in's entry also
// takes its codec's inline forms and typmod packing, a role type's scalar, its inline flag and its
// directory flags (builtin-registration.md §3.6 item 1).
func (t *HostType) newEntry(kind uint8, width int) *hostTypeEntry {
	e := &hostTypeEntry{
		name: t.name, componentID: t.componentID, version: t.version,
		input: t.input, output: t.output, intInput: t.intInput, intOutput: t.intOutput,
		boolInput: t.boolInput, boolOutput: t.boolOutput,
		classCode: layoutClasses[t.class].code, width: uint8(width), kind: kind, key: t.key,
		category: t.category, preferred: t.preferred,
		typmodIn: t.typmodIn, typmodOut: t.typmodOut, typmodApply: t.typmodApply, intTypmodApply: t.intTypmodApply,
		classRule:       t.classRule,
		hostTypmodInput: t.typmodInput, hostIntTypmodInput: t.intTypmodInput, typmodReadsSession: t.typmodReadsSession,
		hostSessionInput: t.sessionInput, hostIntSessionInput: t.intSessionInput,
		classInput: t.classInput, classOutput: t.classOutput, classTypmodApply: t.classTypmodApply,
		storedValid: t.storedRange,
	}
	c := engineCodecNamed(t.codec)
	if c == nil {
		return e
	}
	e.input, e.output, e.outputString = c.input, c.output, c.outputString
	e.intInput, e.intOutput, e.boolInput, e.boolOutput = c.intInput, c.intOutput, c.boolInput, c.boolOutput
	row := t.builtin
	if row == nil {
		// A host type naming a codec takes its typmod rules and session input as the host fields
		// express them (builtin-registration.md §7 step 6c items 6c, 6d): timestamp_io's,
		// timestamptz_io's and time_io's precision as typmod_in / typmod_out / typmod_apply,
		// timestamptz_io's zone input, and its session output, rendering in the session zone;
		// time_io's stored range (A-3); a float, decimal, interval or jsonb codec's input and output
		// in its class's lane, with decimal_io's numeric(p,s) and interval_io's precision (and its
		// typmod input, and decimal_io's slot width by typmod, decPack).
		// A codec without a modifier leaves the host's own modifier in place.
		if c.hostTypmodIn != nil {
			e.typmodIn, e.typmodOut, e.intTypmodApply = integerTypmodReader(c.hostTypmodIn), c.hostTypmodOut, c.hostIntTypmodApply
			e.classTypmodApply, e.classTypmodInput = c.hostClassTypmodApply, c.hostClassTypmodInput
		}
		if c.row.sessionInput {
			e.zoneInput, e.zoneOutput = c.zoneInput, true
		}
		if c.storedValid != nil {
			e.storedValid = c.storedValid
		}
		e.classInput, e.classOutput = c.hostClassInput, c.hostClassOutput
		// decimal_io's typmod is numeric(p,s)'s packing, recorded in the type directory (flags bit 7),
		// so a column declared with one takes numeric(p,s)'s fixed-width slot (§7 step 7f).
		e.decPack = c.row.typmod == "decimal"
		return e
	}
	e.floatInput, e.floatOutput = c.floatInput, c.floatOutput
	e.stringInput, e.stringOutput, e.valueKind = c.stringInput, c.stringOutput, c.valueKind
	e.jsonbInput, e.jsonbOutput = c.jsonbInput, c.jsonbOutput
	e.sessionInput, e.castIdentityBare = c.sessionInput, c.castIdentityBare
	e.zoneInput = c.zoneInput
	e.selectLiteral, e.storedValid, e.inlineTypmod = c.selectLiteral, c.storedValid, c.inlineTypmod
	e.declTypmodIn, e.typmodInput, e.clockLiteral = c.declTypmod, c.typmodInput, c.clockLiteral
	e.decimalInput, e.decimalOutput = c.decimalInput, c.decimalOutput
	e.intervalInput, e.intervalOutput = c.intervalInput, c.intervalOutput
	e.widthOfTypmod, e.packTypmod, e.unpackTypmod = c.widthOfTypmod, c.packTypmod, c.unpackTypmod
	e.isPreloaded = true
	// A built-in type with a scalar member keeps its inline value form and its scalar. One with
	// none is its entry alone (§3.6 item 5): its values are host bodies (uuid, bytea), or keep the
	// inline value form its codec gives them (json's ValJSON), which no host form shares.
	st, ok := scalarTypeFromName(row.id)
	e.scalar = scalarNone
	if ok {
		e.scalar = st
	}
	e.inline = ok || c.valueKind != 0
	e.dirFlags = preloadedFlags(*row)
	return e
}

// decimalWidthOfTypmod is decimal's rule from typmod to stored width (layout-classes.md §13.7 7h
// item 2; decimal.md §6a), its codec's: a numeric(p,s) table column takes a 2-byte slot for p <= 4,
// 4 for p <= 9, 8 for p <= 18 and 16 for p <= 38 (format.md "Fixed-width column slot"; v61 for 16);
// a wider precision or an unconstrained numeric keeps the variable-width codec (0). The class is
// decimal at every width (§14 item 10).
func decimalWidthOfTypmod(tm typmod) uint8 {
	if tm.Decimal == nil {
		return 0
	}
	switch p := tm.Decimal.Precision; {
	case p >= 1 && p <= 4:
		return 2
	case p >= 5 && p <= 9:
		return 4
	case p >= 10 && p <= 18:
		return 8
	case p >= 19 && p <= 38:
		return 16
	}
	return 0
}

// preloadedOfScalar is the preloaded type the catalog family of scalar st names (every built-in
// scalar's inline entry for its own), or nil. uuid and bytea have no scalar (builtin-registration.md
// §3.6 item 5).
func preloadedOfScalar(st scalarType) *hostTypeEntry {
	switch st {
	case scalarBool:
		return boolHostType
	case scalarInt16:
		return i16HostType
	case scalarInt32:
		return i32HostType
	case scalarInt64:
		return i64HostType
	case scalarFloat32:
		return f32HostType
	case scalarFloat64:
		return f64HostType
	case scalarText:
		return textHostType
	case scalarBpchar:
		return bpcharHostType
	case scalarDecimal:
		return decimalHostType
	}
	return nil
}

// preloadedNamed is the built-in type that name (its id or one of its scalars.toml aliases: `time
// without time zone`) names and that has no scalar member (uuid, bytea, json, jsonb, jsonpath,
// time), or nil. Every other built-in scalar (a role type, and each built-in not yet retired) is
// named through scalarTypeFromName (its aliases included) and answers as the built-in scalar there.
func preloadedNamed(name string) *hostTypeEntry { return scalarlessNames[name] }

// scalarlessNames maps each name of a built-in type with no scalar member (its id and its aliases) to
// its entry (preloadedNamed).
var scalarlessNames = func() map[string]*hostTypeEntry {
	m := map[string]*hostTypeEntry{}
	for _, e := range preloadedEntries {
		if e.scalar != scalarNone {
			continue
		}
		m[e.name] = e
		for i := range scalarLayouts {
			if scalarLayouts[i].id == e.name {
				for _, a := range scalarLayouts[i].aliases {
					m[a] = e
				}
			}
		}
	}
	return m
}()

// scalarlessBuiltinNamed is the built-in type named name that has no scalar member (uuid, bytea,
// json; builtin-registration.md §3.6 item 5), or nil: such a type is its registered entry alone, and
// every place a built-in type name resolves reads it as that entry.
func scalarlessBuiltinNamed(name string) *hostTypeEntry { return preloadedNamed(name) }

// builtinTypeNamed is the built-in type that name (canonical or alias) names: a scalar member's
// (scalarTypeFromName), or a scalarless built-in's entry (scalarlessBuiltinNamed). ok=false for any
// other name.
func builtinTypeNamed(name string) (dataType, bool) {
	if st, ok := scalarTypeFromName(name); ok {
		return scalarT(st), true
	}
	if e := scalarlessBuiltinNamed(name); e != nil {
		return hostT(e), true
	}
	return dataType{}, false
}

// builtinSigNamed is builtinTypeNamed as a signature type.
func builtinSigNamed(name string) (hostSigType, bool) {
	if st, ok := scalarTypeFromName(name); ok {
		return scalarSig(st), true
	}
	if e := scalarlessBuiltinNamed(name); e != nil {
		return hostSig(e), true
	}
	return hostSigType{}, false
}

// resolveBuiltinDecl is resolveTypeAndTypmod over builtinTypeNamed: the declared type and typmod of
// a built-in type name. A scalarless built-in takes no type modifier (0A000, as a scalar taking
// none).
func resolveBuiltinDecl(name string, tm *typeMod) (dataType, typmod, error) {
	if e := scalarlessBuiltinNamed(name); e != nil {
		if tm != nil {
			t, err := e.declTypmod(tm)
			if err != nil {
				return dataType{}, typmod{}, err
			}
			return hostT(e), t, nil
		}
		return hostT(e), typmod{}, nil
	}
	st, t, err := resolveTypeAndTypmod(name, tm)
	if err != nil {
		return dataType{}, typmod{}, err
	}
	return scalarT(st), t, nil
}

// hostTypeNamed is the type entry SQL finds by name on the host-type path: a body-held preloaded
// type, else a registered host type (host-types.md §2.2). nil-safe in reg.
func hostTypeNamed(reg *hostRegistry, name string) *hostTypeEntry {
	if e := preloadedNamed(name); e != nil {
		return e
	}
	return reg.hostType(name)
}

// uuidHostID is uuidHostType's interned id.
const uuidHostID = 1

// scalarlessRefs is the one persisted reference of a column, field or element type of each built-in
// type with no scalar member (uuid, bytea, json; builtin-registration.md §3.6 item 5): its entry,
// with its class and width.
var scalarlessRefs = func() map[*hostTypeEntry]*hostTypeRef {
	m := map[*hostTypeEntry]*hostTypeRef{}
	for _, e := range preloadedEntries {
		if e.scalar == scalarNone {
			m[e] = &hostTypeRef{Name: e.name, ClassCode: e.classCode, Width: e.width, Kind: e.kind, entry: e}
		}
	}
	return m
}()

// scalarlessRef is scalarlessRefs's reference of e, nil for any other type.
func scalarlessRef(e *hostTypeEntry) *hostTypeRef { return scalarlessRefs[e] }

// uuidHostRef is the one persisted reference of a uuid column, field or element type.
var uuidHostRef = scalarlessRefs[uuidHostType]

// uuidRT is uuid's resolved type.
var uuidRT = resolvedType{kind: rtHost, host: uuidHostType}

// The preloaded types' interned ids, in their order of entry (host-types.md §2.2); a
// host-registered (or placeholder) type's id is above jsonpathHostID. A ValHost value carries an id
// up to lastBodyPreloadedID only for a preloaded type held as a body (uuid, bytea): every other
// preloaded type's value is inline, so no value carries i16HostID…jsonpathHostID.
const (
	byteaHostID         = 2
	lastBodyPreloadedID = byteaHostID
	i16HostID           = 3
	i32HostID           = 4
	i64HostID           = 5
	dateHostID          = 6
	timeHostID          = 7
	timestampHostID     = 8
	timestamptzHostID   = 9
	boolHostID          = 10
	f32HostID           = 11
	f64HostID           = 12
	textHostID          = 13
	bpcharHostID        = 14
	decimalHostID       = 15
	intervalHostID      = 16
	jsonHostID          = 17
	jsonbHostID         = 18
	jsonpathHostID      = 19
)

// byteaHostRef is the one persisted reference of a bytea column, field or element type.
var byteaHostRef = scalarlessRefs[byteaHostType]

// intervalHostRef is the one persisted reference of an interval column, field or element type.
var intervalHostRef = scalarlessRefs[intervalHostType]

// dateHostRef is the one persisted reference of a date column, field or element type.
var dateHostRef = scalarlessRefs[dateHostType]

// timestampHostRef is the one persisted reference of a timestamp column, field or element type.
var timestampHostRef = scalarlessRefs[timestampHostType]

// timestamptzHostRef is the one persisted reference of a timestamptz column, field or element type.
var timestamptzHostRef = scalarlessRefs[timestamptzHostType]

// byteaRT is bytea's resolved type.
var byteaRT = resolvedType{kind: rtHost, host: byteaHostType}

// preloadedEntries is every preloaded type, in interning order (host-types.md §2.2).
var preloadedEntries = []*hostTypeEntry{
	uuidHostType, byteaHostType, i16HostType, i32HostType, i64HostType, dateHostType, timeHostType,
	timestampHostType, timestamptzHostType, boolHostType, f32HostType, f64HostType, textHostType,
	bpcharHostType, decimalHostType, intervalHostType, jsonHostType, jsonbHostType, jsonpathHostType,
}

func init() {
	for _, p := range []struct {
		e  *hostTypeEntry
		id int64
	}{
		{uuidHostType, uuidHostID},
		{byteaHostType, byteaHostID},
		{i16HostType, i16HostID},
		{i32HostType, i32HostID},
		{i64HostType, i64HostID},
		{dateHostType, dateHostID},
		{timeHostType, timeHostID},
		{timestampHostType, timestampHostID},
		{timestamptzHostType, timestamptzHostID},
		{boolHostType, boolHostID},
		{f32HostType, f32HostID},
		{f64HostType, f64HostID},
		{textHostType, textHostID},
		{bpcharHostType, bpcharHostID},
		{decimalHostType, decimalHostID},
		{intervalHostType, intervalHostID},
		{jsonHostType, jsonHostID},
		{jsonbHostType, jsonbHostID},
		{jsonpathHostType, jsonpathHostID},
	} {
		if p.e.internID() != p.id {
			panic("BUG: the preloaded type " + p.e.name + " is not interned in its place")
		}
	}
}

// The role types' persisted references: an integer, boolean, float, string or decimal column, field
// or element type is bound to its entry, its scalar carried beside it (dataType.Scalar), so every
// scalar accessor reads the entry's own type, never its class's carrier (f32 is never f64; text is
// never bpchar, nor either bytea). A varchar(n) or char(n) and a numeric(p,s) keep their typmods in
// the column's, as before: the reference is the type's alone. Every other built-in's is
// scalarlessRefs's (builtin-registration.md §3.6 item 5).
var (
	i16HostRef     = &hostTypeRef{Name: "i16", ClassCode: i16HostType.classCode, entry: i16HostType}
	i32HostRef     = &hostTypeRef{Name: "i32", ClassCode: i32HostType.classCode, entry: i32HostType}
	i64HostRef     = &hostTypeRef{Name: "i64", ClassCode: i64HostType.classCode, entry: i64HostType}
	boolHostRef    = &hostTypeRef{Name: "boolean", ClassCode: boolHostType.classCode, entry: boolHostType}
	f32HostRef     = &hostTypeRef{Name: "f32", ClassCode: f32HostType.classCode, entry: f32HostType}
	f64HostRef     = &hostTypeRef{Name: "f64", ClassCode: f64HostType.classCode, entry: f64HostType}
	textHostRef    = &hostTypeRef{Name: "text", ClassCode: textHostType.classCode, entry: textHostType}
	bpcharHostRef  = &hostTypeRef{Name: "bpchar", ClassCode: bpcharHostType.classCode, entry: bpcharHostType}
	decimalHostRef = &hostTypeRef{Name: "decimal", ClassCode: decimalHostType.classCode, entry: decimalHostType}
)

// clone copies an entry's registration (not its interned id).
func (e *hostTypeEntry) clone() *hostTypeEntry {
	return &hostTypeEntry{
		name: e.name, componentID: e.componentID, component: e.component, version: e.version, input: e.input,
		output: e.output, classCode: e.classCode, width: e.width, gistFlag: e.gistFlag, decPack: e.decPack, kind: e.kind, key: e.key, intInput: e.intInput, intOutput: e.intOutput,
		boolInput: e.boolInput, boolOutput: e.boolOutput, floatInput: e.floatInput, floatOutput: e.floatOutput,
		stringInput: e.stringInput, stringOutput: e.stringOutput, valueKind: e.valueKind, jsonbInput: e.jsonbInput, jsonbOutput: e.jsonbOutput,
		sessionInput: e.sessionInput, castIdentityBare: e.castIdentityBare,
		zoneInput:     e.zoneInput,
		selectLiteral: e.selectLiteral, storedValid: e.storedValid, inlineTypmod: e.inlineTypmod,
		declTypmodIn: e.declTypmodIn, typmodInput: e.typmodInput, clockLiteral: e.clockLiteral,
		decimalInput: e.decimalInput, decimalOutput: e.decimalOutput, intervalInput: e.intervalInput, intervalOutput: e.intervalOutput,
		widthOfTypmod: e.widthOfTypmod, gist: e.gist, namedGist: slices.Clone(e.namedGist), gin: e.gin, unavailable: e.unavailable, nameOnly: e.nameOnly, isPreloaded: e.isPreloaded,
		classInput: e.classInput, classOutput: e.classOutput, classTypmodApply: e.classTypmodApply, classTypmodInput: e.classTypmodInput,
		scalar: e.scalar, inline: e.inline,
		outputString: e.outputString, category: e.category, preferred: e.preferred,
		typmodIn: e.typmodIn, typmodOut: e.typmodOut, typmodApply: e.typmodApply, intTypmodApply: e.intTypmodApply,
		classRule: e.classRule, dirFlags: e.dirFlags, packTypmod: e.packTypmod, unpackTypmod: e.unpackTypmod,
		hostTypmodInput: e.hostTypmodInput, hostIntTypmodInput: e.hostIntTypmodInput, typmodReadsSession: e.typmodReadsSession,
		hostSessionInput: e.hostSessionInput, hostIntSessionInput: e.hostIntSessionInput, zoneOutput: e.zoneOutput,
	}
}

// hostGistEntry is a resolved host GiST opclass.
type hostGistEntry struct {
	name string
	// componentID and version are the opclass's identity, recorded by a GiST index over it
	// (builtin-registration.md §7 step 7c).
	componentID    string
	version        uint32
	ops            []hostGistOp
	predicates     map[hostGistPredicateKey]*hostGistPredicate
	ordering       []gistOrderEntry
	leafKey        func(body []byte) []byte
	union          func(a, b []byte) []byte
	canonicalUnion bool
	consistent     func(bound []byte, symbol string, query Value) bool
}

// A function ID identifies its exact overload in the frozen registry.
// Take the probe types from the resolved call so no builder type entries escape.
type hostGistPredicateKey struct {
	function, indexedArg int
}

type hostGistPredicate struct {
	indexedArg int
	prepare    func(int, []Value) func([]byte) bool
}

// hostGinEntry is a registered host GIN opclass (builtin-registration.md §7 step 7e).
type hostGinEntry struct {
	name         string
	componentID  string
	version      uint32
	ops          []hostGistOp
	extractValue func(body []byte) [][]byte
	extractQuery func(symbol string, query Value) ([][]byte, GinSearchMode)
}

// opIndex is the position of (symbol, right) in the opclass's operator list, or -1.
func (g *hostGinEntry) opIndex(symbol string, right hostSigType) int {
	if g == nil {
		return -1
	}
	for i, op := range g.ops {
		if op.symbol == symbol && op.right.equal(right) {
			return i
		}
	}
	return -1
}

// hostGistOp is one (symbol, right type) pair a host opclass accelerates.
type hostGistOp struct {
	symbol string
	right  hostSigType
}

// equalType gives the argument type of the opclass's own equality strategy, when listed.
func (g *hostGistEntry) equalType() (hostSigType, bool) {
	for _, op := range g.ops {
		if op.symbol == "=" {
			return op.right, true
		}
	}
	return noSig, false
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

// scalarSig is a built-in scalar's signature type: a role type's signature (an integer's,
// boolean's, a float's, a string type's, decimal's) is its scalar, which names its preloaded entry
// (preloadedOfScalar): its values reach a host function inline. Every other built-in has no scalar
// (builtin-registration.md §3.6 item 5); its signature is hostSig's.
func scalarSig(s scalarType) hostSigType {
	return hostSigType{scalar: s}
}

// hostSig is a host type's signature type. A preloaded type's also carries the scalar its family
// names (bytea, uuid), which a rule reading a built-in slot's scalar reads as before the type was
// preloaded (host-types.md §2.2); equality and naming go by the type.
func hostSig(e *hostTypeEntry) hostSigType {
	if e.scalarMember() {
		// An inline preloaded type's signature is its scalar (scalarSig).
		return hostSigType{scalar: e.scalar}
	}
	if e.preloaded() {
		return hostSigType{scalar: e.scalar, host: e}
	}
	return hostSigType{scalar: scalarNone, host: e}
}

// outputIsUTF8Text reports a type whose values are text that must be UTF-8 (text, varchar, bpchar,
// json, jsonpath: a type whose codec's value form is a string): a host lane result of one is UTF-8
// checked (layout-classes.md §13.7 item 5, extensibility.md §4.2.1).
func (t hostSigType) outputIsUTF8Text() bool {
	e := t.host
	if e == nil {
		e = preloadedOfScalar(t.scalar)
	}
	return e != nil && e.stringInput != nil
}

// isHost reports a host-registered type: a preloaded type answers as the built-in type it is
// (host-types.md §2.2).
func (t hostSigType) isHost() bool { return t.host != nil && !t.host.preloaded() }

// nodeScalar is the scalar a built-in node computing a value of this type runs at: its scalar
// member, or the class carrier of a built-in with none whose class the engine's arms compute in (the
// interval class's, builtin-registration.md §3.6 item 5); scalarNone for any other.
func (t hostSigType) nodeScalar() scalarType {
	if t.host != nil && t.host.preloaded() && t.host.class() == layoutInterval {
		return carrierInterval
	}
	return t.scalar
}

// collatable reports a signature type that carries a collation (text or bpchar, collation.md §1); a
// host type carries none.
func (t hostSigType) collatable() bool { return t.host == nil && t.scalar.IsTextLike() }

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

// sigOfResolved maps a resolved type to a host signature type, the type a registry entry (a host
// function's parameter or result, a cast's source or target) names: every preloaded type, the json
// types included (host-types.md §2.2), and every host type. ok=false for a container, NULL or any
// type no host signature can name (an enum, a composite). The json types are mapped here, not by
// resolvedToScalar, whose callers read a scalar for rules the json types take no part in.
func sigOfResolved(t resolvedType) (hostSigType, bool) {
	switch t.kind {
	case rtHost:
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
	// ClassCode and Width are the recorded layout class (its descriptor byte) and bytes width.
	ClassCode uint8
	Width     uint8
	// Gist is the descriptor's flags bit 6 (hostFlagGist): the type registers its own GiST opclass, so a GiST index
	// over it keeps the host bound codec rather than the scalar `=` opclass's (§7, §8).
	Gist bool
	// DecPack is the descriptor's flags bit 7 (hostFlagDecPack): a decimal-class type naming
	// decimal_io, whose typmod is numeric(p,s)'s packing (builtin-registration.md §7 step 7f).
	DecPack bool
	// Kind is the descriptor's flags bits 0–4 (hostKindClass, hostKindCustomKey or
	// hostKindNotComparable; host-types.md §2.3).
	Kind uint8
	// Typmod is this use's type modifier (host-types.md §2.5: a column, field, element or domain
	// base declared `bounded(3)`), nil for none — the descriptor's flags bit 5 and its i32 (§8,
	// format v70). It is part of the use, not of the type's identity: two refs of one type compare
	// equal whatever their typmods.
	Typmod *int32
	entry  *hostTypeEntry
}

// preloaded reports a reference to a preloaded type (host-types.md §2.2), persisted by its stable
// type code.
func (h *hostTypeRef) preloaded() bool { return h != nil && h.entry != nil && h.entry.preloaded() }

// gistScalar reports whether the scalar `=` GiST opclass serves a column of this host type: the type
// registers no opclass of its own and its recorded class has a constant key width (int*, bool,
// bytes(n), and interval, whose one type is the preloaded interval; host-types.md §4, gist.md §6).
func (h *hostTypeRef) gistScalar() bool {
	if h.Gist {
		return false
	}
	c := hostClassOfCode[h.ClassCode]
	return layoutClasses[c].integer || c == layoutBool || c == layoutBytes || c == layoutInterval ||
		c == layoutFloat32 || c == layoutFloat64
}

// hostT builds a host Type from a registered entry.
func hostT(e *hostTypeEntry) dataType {
	if e.scalarMember() {
		return scalarT(e.scalar)
	}
	if r := scalarlessRef(e); r != nil {
		return dataType{Host: r, Scalar: scalarNone}
	}
	return dataType{Host: &hostTypeRef{Name: e.name, ComponentID: e.componentID, Version: e.version, ClassCode: e.classCode, Width: e.width, Gist: e.ownGist(), DecPack: e.decPack, Kind: e.kind, entry: e}, Scalar: scalarNone}
}

// hostColType is a host type's storage type: its class's carrier scalar for every byte rule
// (host-types.md §8), with the entry the codec wraps decoded values in.
func hostColType(e *hostTypeEntry) colType {
	if e.scalarMember() {
		// An inline preloaded type (every built-in scalar but uuid and bytea) stores as its own
		// scalar (layout-classes.md §13.7).
		return colType{Scalar: e.scalar}
	}
	return colType{Scalar: e.carrier(), hostWidth: e.width, Host: e, Name: e.name}
}

// hostUseColType is the storage type of a use of host type e that stores in class code (with bytes
// width): the class's carrier scalar and width, with e (its registered form) for the values it
// decodes (layout-classes.md §13.7 7i item 3). The class is e's own except at a use whose typmod a
// class rule maps to another.
func hostUseColType(e *hostTypeEntry, code, width uint8) colType {
	if e.scalarMember() || !hostClassCodeOK[code] {
		return hostColType(e)
	}
	ct := colType{Scalar: hostClassCarrier(hostClassOfCode[code]), Host: e, Name: e.name}
	if hostClassOfCode[code] == layoutBytes {
		ct.hostWidth = width
	}
	return ct
}

// hostClass is the class a host column's use stores in (layout-classes.md §13.7 7i): the class its
// carrier scalar names, bytes(hostWidth) for carrierBytes. Meaningful only when ct.Host is set.
func (ct *colType) hostClass() layoutClass { return carrierClass(ct.Scalar) }

// carrierClass is the host class whose carrier is s (hostClassCarrier's inverse): varbytes for
// bytea and any other scalar.
func carrierClass(s scalarType) layoutClass {
	switch s {
	case scalarInt16:
		return layoutInt16
	case scalarInt32:
		return layoutInt32
	case scalarInt64:
		return layoutInt64
	case scalarBool:
		return layoutBool
	case carrierBytes:
		return layoutBytes
	case carrierJsonb:
		return layoutJsonb
	case carrierInterval:
		return layoutInterval
	case scalarFloat32:
		return layoutFloat32
	case scalarFloat64:
		return layoutFloat64
	case scalarDecimal:
		return layoutDecimal
	}
	return layoutVarbytes
}

// IsHost reports whether this is a type on the host path (hostPath): a host-registered type, uuid or
// bytea, not an inline preloaded type (every other built-in scalar).
func (t dataType) IsHost() bool { return t.hostPath() }

// hostEntry returns the bound entry of a type on the host path (nil for any other type, an inline
// preloaded type included).
func (t dataType) hostEntry() *hostTypeEntry {
	if !t.hostPath() {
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
				return &hostTypeEntry{name: t.Host.Name, classCode: t.Host.ClassCode, width: t.Host.Width, gistFlag: t.Host.Gist, decPack: t.Host.DecPack, kind: t.Host.Kind, unavailable: "it is not registered"}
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
	// nameOnlyBool holds the name-only entries of boolean values built by name (HostBoolValue,
	// HostType.BoolValue): of class bool, so the value's form is told from its entry (hostIsBool).
	nameOnlyBool map[string]*hostTypeEntry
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

// nameOnlyBoolHostType is the shared entry of a boolean host value built by name alone
// (HostBoolValue): a name-only entry of class bool.
func nameOnlyBoolHostType(name string) *hostTypeEntry {
	hostTypeTable.mu.Lock()
	e := hostTypeTable.nameOnlyBool[name]
	if e == nil {
		if hostTypeTable.nameOnlyBool == nil {
			hostTypeTable.nameOnlyBool = map[string]*hostTypeEntry{}
		}
		e = &hostTypeEntry{name: name, nameOnly: true, classCode: layoutClasses[layoutBool].code}
		hostTypeTable.nameOnlyBool[name] = e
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

// HostIntValue builds a value of the integer-class host type named typeName, to return from a host
// function or bind as a parameter.
func HostIntValue(typeName string, v int64) Value {
	return Value{kind: ValHost, num: v, ref: nameOnlyHostType(typeName)}
}

// HostBoolValue builds a value of the bool-class host type named typeName, to return from a host
// function or bind as a parameter.
func HostBoolValue(typeName string, v bool) Value {
	return Value{kind: ValHost, num: boolNum(v), ref: nameOnlyBoolHostType(typeName)}
}

// hostValueOf builds a value of a registered (or placeholder) host type of a bytes class (varbytes
// or bytes(n)) from its body: the type's interned id in num and the body in ref. A string-valued
// built-in's body (json's) is its value of its inline kind (builtin-registration.md §3.6 item 5).
func hostValueOf(e *hostTypeEntry, body string) Value {
	if e.stringInput != nil {
		return Value{kind: e.valueKind, ref: body}
	}
	return Value{kind: ValHost, num: e.internID(), ref: body}
}

// inlineEntryOf is the built-in type whose inline-only value kind v's is (ValJSONB's jsonb, ValJSON's
// json, …), nil for any other value.
func inlineEntryOf(v Value) *hostTypeEntry {
	for _, e := range preloadedEntries {
		if e.valueKind != 0 && e.valueKind == v.kind {
			return e
		}
	}
	return nil
}

// storedHostValue is hostValueOf over a body read from storage: a string-valued inline type's body
// (json's) must be UTF-8, as the scalar codec checked it (XX001, format.md *Value codec*).
func storedHostValue(e *hostTypeEntry, body string) (Value, error) {
	if e.stringInput != nil && !utf8.ValidString(body) {
		return Value{}, newError(DataCorrupted, "non-UTF-8 "+e.name+" value")
	}
	// Parse the stored canonical text once with the nesting guard (jsonpath.md §1).
	if e.valueKind == ValJSONPath {
		if _, err := parseJsonPath(body, nil); err != nil {
			return Value{}, newError(DataCorrupted, "invalid stored jsonpath value")
		}
	}
	return hostValueOf(e, body), nil
}

// hostIntValueOf builds a value of an integer- or bool-class host type: the integer (a boolean's 0
// or 1) in num, as an i64's or a boolean's is (layout-classes.md §6: no allocation per value), and
// the entry in ref.
func hostIntValueOf(e *hostTypeEntry, n int64) Value {
	if e.valueKind != 0 {
		// A built-in's inline value (time's ValTime): its kind, the integer in num
		// (builtin-registration.md §3.6 item 5).
		return Value{kind: e.valueKind, num: n}
	}
	return Value{kind: ValHost, num: n, ref: e}
}

// declTypmod validates a typmod declared on a built-in with no scalar member by its codec's rule
// (time(p): 0..6, 22023 otherwise); 0A000 for a type that takes none.
func (e *hostTypeEntry) declTypmod(tm *typeMod) (typmod, error) {
	if e.declTypmodIn == nil || e.inlineTypmod == nil {
		return typmod{}, newError(FeatureNotSupported, "a type modifier is not supported for type "+e.name)
	}
	return e.declTypmodIn(tm)
}

// clockRelative reports a literal of the type naming a moment of the transaction clock (date's
// 'today', 'now', 'tomorrow', 'yesterday'; not 'epoch', a constant — date.md §6).
func (e *hostTypeEntry) clockRelative(text string) bool {
	if e == nil || e.clockLiteral == nil {
		return false
	}
	_, epoch, ok := e.clockLiteral(text)
	return ok && !epoch
}

// clockSpecial reports a literal of the type naming the transaction clock or its constant 'epoch'
// (date.md §6).
func (e *hostTypeEntry) clockSpecial(text string) bool {
	if e == nil || e.clockLiteral == nil {
		return false
	}
	_, _, ok := e.clockLiteral(text)
	return ok
}

// readUnderTypmod reads text as a value of the type under declared typmod tm: its codec's typmod input
// where it has one (an interval under its qualifier, interval.md §6.1), else its input in session iz
// with the typmod then applied (timestamp(p) and time(p) round, timestamp.md §8).
func (e *hostTypeEntry) readUnderTypmod(text string, tm typmod, iz *inputZone) (Value, error) {
	if e.typmodInput != nil && tm != (typmod{}) {
		return e.typmodInput(text, tm)
	}
	if tm.Host != nil && e.hasTypmodInput() {
		// A host type's typmod input (host-types.md §2.5): in place of the input and typmod_apply.
		return e.readTypmodInput(text, *tm.Host, iz)
	}
	v, err := parseHostIn(e, text, iz)
	if err != nil {
		return Value{}, err
	}
	return e.applyInlineTypmod(v, tm)
}

// applyInlineTypmod applies a declared typmod tm to a built-in's inline value v by its codec's rule
// (time(p) rounds, time.md §4); v unchanged when the type has none or tm is empty.
func (e *hostTypeEntry) applyInlineTypmod(v Value, tm typmod) (Value, error) {
	if e.inlineTypmod == nil || tm == (typmod{}) {
		return v, nil
	}
	return e.inlineTypmod(v, tm)
}

// storedIntValueOf is hostIntValueOf over an integer read from storage: a built-in's stored body must
// hold its codec's range (time's, XX001 — time.md §5).
func storedIntValueOf(e *hostTypeEntry, n int64) (Value, error) {
	if e.storedValid != nil && !e.storedValid(n) {
		return Value{}, newError(DataCorrupted, e.name+" value out of range")
	}
	return hostIntValueOf(e, n), nil
}

// isUUID reports a value of the preloaded uuid type, which the API reports as ValUUID
// (host-types.md §2.2).
func (v Value) isUUID() bool {
	if v.kind != ValHost || v.num != uuidHostID {
		return false
	}
	_, ok := v.ref.(string)
	return ok
}

// isBytea reports a value of the preloaded bytea type, which the API reports as ValBytea
// (layout-classes.md §13.7).
func (v Value) isBytea() bool {
	if v.kind != ValHost || v.num != byteaHostID {
		return false
	}
	_, ok := v.ref.(string)
	return ok
}

// hostVarbytes reports a value of a varbytes-class type held as a body: bytea (the preloaded type)
// or a host type of that class.
func (v Value) hostVarbytes() bool {
	if v.kind != ValHost {
		return false
	}
	if _, ok := v.ref.(string); !ok {
		return false
	}
	return v.num == byteaHostID || (v.num != uuidHostID && hostTypeByID(v.num).class() == layoutVarbytes)
}

// byteaConst is a bytea constant node (the preloaded type's reConstHost).
func byteaConst(b []byte) *rExpr { return &rExpr{kind: reConstHost, cHost: ByteaValue(b)} }

// isPreloadedBody reports a value of a preloaded type held as a body (uuid, bytea): neither a
// host value at the API nor a type with a custom key.
func (v Value) isPreloadedBody() bool {
	if v.kind != ValHost || v.num > lastBodyPreloadedID || v.num < 1 {
		return false
	}
	_, ok := v.ref.(string)
	return ok
}

// zoneRendered reports a ValHost value of a type that renders in the session zone (zoneOutput: a
// host type naming timestamptz_io).
func (v Value) zoneRendered() bool {
	e, ok := v.ref.(*hostTypeEntry)
	return ok && e.zoneOutput
}

// hostInline reports a ValHost value in the inline form (hostIntValueOf): an integer-class or a
// bool-class value, its lane value in num.
func (v Value) hostInline() bool {
	_, ok := v.ref.(*hostTypeEntry)
	return ok
}

// hostIsBool reports a ValHost value of a bool-class type (or built as a boolean, HostBoolValue):
// the inline form whose entry is of class bool.
func (v Value) hostIsBool() bool {
	e, ok := v.ref.(*hostTypeEntry)
	return ok && e.class() == layoutBool
}

// hostIsInt reports a ValHost value of an integer-class type (or built as an integer): the inline
// form whose entry is not of class bool.
func (v Value) hostIsInt() bool {
	e, ok := v.ref.(*hostTypeEntry)
	return ok && e.class() != layoutBool
}

// hostType returns the type entry of a ValHost value.
func (v Value) hostType() *hostTypeEntry {
	switch r := v.ref.(type) {
	case *hostTypeEntry:
		return r
	case hostFloat:
		return r.e
	}
	return hostTypeByID(v.num)
}

// hostCarrier is a host value as the built-in value of its class (host-types.md §8): an integer
// class's as an i64 value, a bool class's as a boolean, a float, decimal, interval or jsonb class's
// as the built-in value of that class (hostCarried). A bytes(n) or varbytes value is its own
// carrier: no built-in scalar value has those classes (uuid and bytea are themselves host types,
// §2.2), so every codec reads a ValHost of bytes(n) as its n raw bytes and one of varbytes as a
// bytea body. The storage layer encodes by the column's carrier scalar (hostColType).
func (v Value) hostCarrier() Value {
	switch r := v.ref.(type) {
	case *hostTypeEntry:
		if r.class() == layoutBool {
			return Value{kind: ValBool, num: v.num}
		}
		return Value{kind: ValInt, num: v.num}
	case string:
		return v
	}
	if c, ok := v.hostCarried(); ok {
		return c
	}
	return v
}

// hostCmp orders two values of one host type by its class (host-types.md §1): an integer class
// numerically, a bytes class by its body's bytes, a float, decimal, interval or jsonb class as the
// built-in type of its class orders.
func hostCmp(a, b Value) int {
	switch ar := a.ref.(type) {
	case string:
		if a.num > lastBodyPreloadedID {
			if e := hostTypeByID(a.num); e.customKey() {
				return bytes.Compare(e.key([]byte(ar)), e.key([]byte(b.str())))
			}
		}
		return strings.Compare(ar, b.str())
	case *hostTypeEntry:
		return cmpInt64(a.num, b.num)
	}
	ac, _ := a.hostCarried()
	bc, _ := b.hostCarried()
	return valueCmp(ac, bc)
}

// hostEq is hostCmp(a, b) == 0.
func hostEq(a, b Value) bool {
	switch ar := a.ref.(type) {
	case string:
		if a.num > lastBodyPreloadedID {
			if e := hostTypeByID(a.num); e.customKey() {
				return bytes.Equal(e.key([]byte(ar)), e.key([]byte(b.str())))
			}
		}
		return ar == b.str()
	case *hostTypeEntry:
		return a.num == b.num
	}
	return hostCmp(a, b) == 0
}

// hostKeyBytes is a custom-key value's key (host-types.md §2.3); ok is false for any other value.
func hostKeyBytes(v Value) ([]byte, bool) {
	if v.kind != ValHost || v.isPreloadedBody() {
		return nil, false
	}
	body, ok := v.ref.(string)
	if !ok {
		return nil, false
	}
	e := hostTypeByID(v.num)
	if !e.customKey() {
		return nil, false
	}
	return e.key([]byte(body)), true
}

// retagHost is v, a value of a host type named as e is, carrying e: the form is kept and nothing is
// checked or allocated.
func retagHost(v Value, e *hostTypeEntry) Value {
	switch v.ref.(type) {
	case *hostTypeEntry:
		v.ref = e
	case hostFloat:
		v.ref = hostFloat{e}
	default:
		v.num = e.internID()
	}
	return v
}

// HostTypeName returns the type name of a host value ("" for any other kind).
func (v Value) HostTypeName() string {
	if v.kind != ValHost || v.isPreloadedBody() {
		return ""
	}
	return v.hostType().name
}

// HostBody returns the canonical body of a host value of a bytes class (nil for a host value of
// any other class and for any other kind). The slice is a copy.
func (v Value) HostBody() []byte {
	if v.kind != ValHost || v.isPreloadedBody() {
		return nil
	}
	body, ok := v.ref.(string)
	if !ok {
		return nil
	}
	return []byte(body)
}

// HostInt returns the value of an integer-class host value; ok is false for any other value.
func (v Value) HostInt() (n int64, ok bool) {
	if v.kind != ValHost || !v.hostIsInt() {
		return 0, false
	}
	return v.num, true
}

// HostBool returns the value of a bool-class host value; ok is false for any other value.
func (v Value) HostBool() (b, ok bool) {
	if v.kind != ValHost || !v.hostIsBool() {
		return false, false
	}
	return v.num != 0, true
}

// hostOutput renders a host value through its type's output.
func hostOutput(v Value) string {
	if v.isBytea() {
		return renderByteaString(v.str())
	}
	if v.isUUID() {
		return renderUUIDString(v.str())
	}
	e := v.hostType()
	if v.hostIsBool() {
		if e.boolOutput == nil {
			return e.name + ":" + strconv.FormatBool(v.num != 0)
		}
		return e.boolOutput(v.num != 0)
	}
	if v.hostInline() {
		if e.intOutput == nil {
			return e.name + ":" + strconv.FormatInt(v.num, 10)
		}
		return e.intOutput(v.num)
	}
	if c, ok := v.hostCarried(); ok {
		if e.classOutput == nil {
			// An unchecked or unavailable value renders in its class's built-in form (§9).
			return e.name + ":" + c.String()
		}
		return e.classOutput(c)
	}
	if e.output == nil {
		// An unchecked or unavailable value is never rendered by the engine (§9); a host printing
		// its own unchecked value gets a neutral form.
		return e.name + ":\\x" + fmt.Sprintf("%x", v.str())
	}
	if e.outputString != nil {
		return e.outputString(v.str())
	}
	return e.output([]byte(v.str()))
}

// bindHost attaches a host value to the expected type entry: a value built with HostValue,
// HostIntValue, HostBoolValue, HostFloatValue, HostDecimalValue, HostIntervalValue, HostJSONBValue
// or a HostType carries only a type name. A value of another type, or built in another form than its
// class's (bytes, an integer, a boolean, a float, a decimal, an interval or a jsonb value), is 22000;
// a value its class cannot hold is the class's error (host-types.md §2.1).
func bindHost(v Value, e *hostTypeEntry) (Value, error) {
	t := v.hostType()
	if t == e {
		return v, nil
	}
	if t.name != e.name {
		return Value{}, newError(DataException, fmt.Sprintf("a value of host type %s where %s was expected", t.name, e.name))
	}
	if vf, ef := v.hostForm(), e.valueForm(); vf != ef {
		return Value{}, newError(DataException, fmt.Sprintf("a value of host type %s must be built from %s", e.name, ef))
	}
	switch {
	case v.hostIsBool():
		// Every boolean is a value of the class.
	case v.hostIsInt():
		if err := e.checkInt(v.num); err != nil {
			return Value{}, err
		}
	case v.isCarried():
		// A float32 class rounds to binary32; a decimal is checked against its class's limits.
		return bindCarried(v, e)
	default:
		if err := e.checkBytes(len(v.str())); err != nil {
			return Value{}, err
		}
	}
	return retagHost(v, e), nil
}

// hostForm names the form a host value was built in (host-types.md §2.1): "bytes", "an integer",
// "a boolean", "a float", "a decimal", "an interval" or "a jsonb value", as valueForm names a
// class's.
func (v Value) hostForm() string {
	switch {
	case v.hostIsBool():
		return "a boolean"
	case v.hostInline():
		return "an integer"
	case v.isCarried():
		return v.carriedForm()
	}
	return "bytes"
}

// valueForm names the form a value of the entry's class is built in: "an integer" for an integer
// class, "a boolean" for bool, a float, decimal, interval or jsonb class's (classForm), "bytes" for
// bytes(n) and varbytes.
func (e *hostTypeEntry) valueForm() string {
	switch c := e.class(); {
	case c == layoutBool:
		return "a boolean"
	case e.isIntClass():
		return "an integer"
	case carriedClass(c):
		return classForm(c)
	}
	return "bytes"
}

// checkInt is the 22003 of an integer outside an integer class's range (host-types.md §2.1).
func (e *hostTypeEntry) checkInt(n int64) error {
	lo, hi := int64(math.MinInt64), int64(math.MaxInt64)
	switch e.class() {
	case layoutInt16:
		lo, hi = math.MinInt16, math.MaxInt16
	case layoutInt32:
		lo, hi = math.MinInt32, math.MaxInt32
	}
	if n < lo || n > hi {
		return e.outOfRange()
	}
	return nil
}

// outOfRange is the 22003 of an integer the type's class cannot hold (checkInt).
func (e *hostTypeEntry) outOfRange() error {
	return newError(NumericValueOutOfRange, "value out of range for type "+e.name)
}

// checkHostUse is the class error of a value of ct's host type that the class its use stores in
// cannot hold (layout-classes.md §13.7 7i item 5), as host-types.md §2.1 raises one for the type's
// own class: 22003 outside an integer class's range, 22000 for a bytes(n) body of another width. A
// use's class is of its type's value form, so no other mismatch can arise.
func (ct *colType) checkHostUse(v Value) error {
	if v.kind != ValHost {
		return nil
	}
	switch {
	case ct.Scalar.IsInteger():
		if !ct.Scalar.InRange(v.num) {
			return newError(NumericValueOutOfRange, "value out of range for type "+ct.Host.name)
		}
	case ct.Scalar == carrierBytes:
		if m := len(v.str()); m != int(ct.hostWidth) {
			return newError(DataException, fmt.Sprintf("a value of host type %s must be %d bytes, not %d", ct.Host.name, ct.hostWidth, m))
		}
	}
	return nil
}

// checkBytes is the 22000 of a bytes(n) value that is not n bytes long (host-types.md §2.1).
func (e *hostTypeEntry) checkBytes(m int) error {
	if e.class() == layoutBytes && m != int(e.width) {
		return newError(DataException, fmt.Sprintf("a value of host type %s must be %d bytes, not %d", e.name, e.width, m))
	}
	return nil
}

// parseHostIn is parseHost for a cast, a literal, a store or a bound parameter read in session iz
// (nil: none — the ASCII casing table, UTC): a type whose codec reads the session
// (builtin-registration.md §3.6 item 5) reads text under it — jsonpath's compile under iz's casing
// table, unmetered; timestamptz's offset-less wall clock in iz's zone, the consult recorded in iz
// (timezones.md §9.3); any other type is parseHost.
func parseHostIn(e *hostTypeEntry, text string, iz *inputZone) (Value, error) {
	switch {
	case e.hostSessionInput != nil || e.hostIntSessionInput != nil:
		return e.readSessionInput(text, iz)
	case e.zoneInput != nil && iz != nil:
		n, consulted, err := e.zoneInput(text, iz.zone)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		iz.consulted = iz.consulted || consulted
		return hostIntValueOf(e, n), nil
	case e.sessionInput != nil:
		s, err := e.sessionInput(text, izProp(iz), nil)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		return Value{kind: e.valueKind, ref: s}, nil
	}
	return parseHost(e, text)
}

// readsSession reports a type whose input reads the session (its casing table or its time zone):
// a codec with a session input or a zone input, or a host type with a session-reading input or
// typmod input (host-types.md §5.1, C2).
func (e *hostTypeEntry) readsSession() bool {
	return e.sessionInput != nil || e.zoneInput != nil || e.stableInput()
}

// stableInput reports a type whose input is STABLE (host-types.md §5.1, builtin-registration.md §4
// C2): a host type with a session-reading input or typmod input, or one naming timestamptz_io (its
// zone input). A cast of runtime text to it is then STABLE, never folded and not admitted where an
// immutable expression is required. jsonpath's codec reads the casing table but stays immutable, as
// PostgreSQL declares jsonpath_in (§7 step 6c item 6c records it for a decision).
func (e *hostTypeEntry) stableInput() bool {
	return e.hostSessionInput != nil || e.hostIntSessionInput != nil || e.typmodReadsSession || (e.zoneInput != nil && !e.isPreloaded)
}

// hasTypmodInput reports a host type with a typmod-aware input (host-types.md §2.5, A-2).
func (e *hostTypeEntry) hasTypmodInput() bool {
	return e.hostTypmodInput != nil || e.hostIntTypmodInput != nil || e.classTypmodInput != nil
}

// inputContext is the call context of host type e's input read in session iz (nil: none — the input
// reads UTC and the C collation, and the transaction clock is not available): the reads its stable
// input may make, each recorded in iz as a consult (inputZone.consulted).
func (e *hostTypeEntry) inputContext(iz *inputZone) *HostContext {
	c := &HostContext{input: e, inputZone: zoneRef{Fixed: true}, coll: &hostInputColl{name: "C"}}
	if iz != nil {
		c.inputZone, c.meter, c.db = iz.zone, iz.meter, iz.db
	}
	return c
}

// noteInputRead records an input call's session reads (HostContext.inputRead) in its session iz.
func noteInputRead(c *HostContext, iz *inputZone) {
	if c != nil && c.inputRead && iz != nil {
		iz.consulted = true
	}
}

// readSessionInput runs host type e's session-reading input over text in session iz (nil: none): a
// host *EngineError passes through, any other error is 22P02, and the result is checked against the
// class.
func (e *hostTypeEntry) readSessionInput(text string, iz *inputZone) (Value, error) {
	if e.unavailable != "" {
		return Value{}, e.unavailableErr()
	}
	c := e.inputContext(iz)
	if e.hostIntSessionInput != nil {
		n, err := e.hostIntSessionInput(c, text)
		noteInputRead(c, iz)
		if err == nil {
			err = c.unreported()
		}
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		if err := e.checkInt(n); err != nil {
			return Value{}, err
		}
		return hostIntValueOf(e, n), nil
	}
	body, err := e.hostSessionInput(c, text)
	noteInputRead(c, iz)
	if err == nil {
		err = c.unreported()
	}
	if err != nil {
		return Value{}, hostInputErr(e, text, err)
	}
	if err := e.checkBytes(len(body)); err != nil {
		return Value{}, err
	}
	return hostValueOf(e, string(body)), nil
}

// readTypmodInput runs host type e's typmod input over text under typmod tm in session iz (nil:
// none), in place of the input followed by typmod_apply (host-types.md §2.5, A-2): its errors are the
// input's, and its result is checked as typmod_apply's is, against the class the use declared with
// tm stores in (layout-classes.md §13.7 7i item 5).
func (e *hostTypeEntry) readTypmodInput(text string, tm int32, iz *inputZone) (Value, error) {
	if e.unavailable != "" {
		return Value{}, e.unavailableErr()
	}
	if e.classTypmodInput != nil {
		// A carried class's codec typmod input (interval_io's, §7 step 6c item 6d).
		cv, err := e.classTypmodInput(text, tm)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		return hostClassValueOf(e, cv), nil
	}
	var c *HostContext
	if e.typmodReadsSession {
		c = e.inputContext(iz)
	}
	var v Value
	if e.hostIntTypmodInput != nil {
		n, err := e.hostIntTypmodInput(c, text, tm)
		noteInputRead(c, iz)
		if err == nil && c != nil {
			err = c.unreported()
		}
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		if err := e.checkInt(n); err != nil {
			return Value{}, err
		}
		v = hostIntValueOf(e, n)
	} else {
		body, err := e.hostTypmodInput(c, text, tm)
		noteInputRead(c, iz)
		if err == nil && c != nil {
			err = c.unreported()
		}
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		if err := e.checkBytes(len(body)); err != nil {
			return Value{}, err
		}
		v = hostValueOf(e, string(body))
	}
	if e.classRule != nil {
		if code, width, ok := e.useClass(&tm); ok {
			ct := hostUseColType(e, code, width)
			if err := ct.checkHostUse(v); err != nil {
				return Value{}, err
			}
		}
	}
	return v, nil
}

// sessionZone is the session input context for a literal read of e in scope s, nil when e's input
// reads no session (only a codec with a session or a zone input reads it). A caller notes the zone
// consult it records (noteSessionZone).
func sessionZone(s *scope, e *hostTypeEntry) *inputZone {
	if !e.readsSession() || s == nil || s.catalog == nil {
		return nil
	}
	return s.catalog.inputZone()
}

// noteSessionZone records a literal read's zone consult in params (noteInputZone); nil-safe in both.
func noteSessionZone(params *paramTypes, iz *inputZone) {
	if params != nil && iz != nil {
		params.noteInputZone(iz)
	}
}

// parseHost runs a host type's input over text (the I/O cast, a literal, a text parameter): a host
// *EngineError passes through; any other error is 22P02. The result is checked against the class.
func parseHost(e *hostTypeEntry, text string) (Value, error) {
	if e.unavailable != "" {
		return Value{}, e.unavailableErr()
	}
	if e.hostSessionInput != nil || e.hostIntSessionInput != nil {
		// A session-reading input read where no session is in scope (an aggregate's INITCOND).
		return e.readSessionInput(text, nil)
	}
	if e.class() == layoutBool {
		b, err := e.boolInput(text)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		if e.inline {
			// The preloaded boolean's value is a boolean, never a host value (layout-classes.md
			// §13.7 7d).
			return BoolValue(b), nil
		}
		return hostIntValueOf(e, boolNum(b)), nil
	}
	if e.isIntClass() {
		n, err := e.intInput(text)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		if err := e.checkInt(n); err != nil {
			return Value{}, err
		}
		if e.inline && e.valueKind == 0 {
			// An inline preloaded integer's value is its own scalar's, never a host value
			// (layout-classes.md §13.7 7b).
			return IntValue(n), nil
		}
		// A host value, or a built-in's inline value of its codec's kind (time's ValTime).
		return hostIntValueOf(e, n), nil
	}
	if e.classInput != nil {
		// A host type of a float, decimal, interval or jsonb class (§7 step 6c item 6d): its input's
		// value in its class's built-in form, carried with the type.
		c, err := e.classInput(text)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		if c.kind == ValDecimal {
			d, err := c.decimal().checkCap()
			if err != nil {
				return Value{}, err
			}
			c = DecimalValue(d)
		}
		return hostClassValueOf(e, c), nil
	}
	if e.floatInput != nil {
		// A preloaded float's value is its own scalar's, never a host value (layout-classes.md
		// §13.7 7f); no host type claims a float class.
		f, err := e.floatInput(text)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		if e.scalar == scalarFloat32 {
			return Float32Value(float32(f)), nil
		}
		return Float64Value(f), nil
	}
	if e.stringInput != nil {
		// A preloaded string-valued type's value is its own scalar's, never a body
		// (layout-classes.md §13.7 7g, 7j): bytea shares the class, text, bpchar, json and jsonpath
		// do not share its form.
		s, err := e.stringInput(text)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		return Value{kind: e.valueKind, ref: s}, nil
	}
	if e.jsonbInput != nil {
		// The preloaded jsonb's value is its own scalar's, never a host value (layout-classes.md
		// §13.7 7j); no host type claims the class.
		n, err := e.jsonbInput(text)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		return JSONBValue(n), nil
	}
	if e.decimalInput != nil {
		// The preloaded decimal's value is its own scalar's, never a host value (layout-classes.md
		// §13.7 7h); no host type claims the class.
		d, err := e.decimalInput(text)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		return DecimalValue(d), nil
	}
	if e.intervalInput != nil {
		// Likewise the preloaded interval's (7h).
		iv, err := e.intervalInput(text)
		if err != nil {
			return Value{}, hostInputErr(e, text, err)
		}
		return IntervalValue(iv), nil
	}
	body, err := e.input(text)
	if err != nil {
		return Value{}, hostInputErr(e, text, err)
	}
	if err := e.checkBytes(len(body)); err != nil {
		return Value{}, err
	}
	return hostValueOf(e, string(body)), nil
}

// hostInputErr is a host input's error as raised: a host *EngineError as is, any other 22P02.
func hostInputErr(e *hostTypeEntry, text string, err error) error {
	var ee *EngineError
	if errors.As(err, &ee) {
		return ee
	}
	return newError(InvalidTextRepresentation, fmt.Sprintf("invalid input syntax for type %s: \"%s\"", e.name, text))
}

// class is the entry's layout class. Its code is one a host may claim (RegisterType and the
// descriptor reader check it), or a preloaded type's own class (the floats').
func (e *hostTypeEntry) class() layoutClass { return hostClassOfCode[e.classCode] }

// isIntClass reports an integer layout class.
func (e *hostTypeEntry) isIntClass() bool { return layoutClasses[e.class()].integer }

// useClass is the class (its descriptor code and bytes width) a use of the type declared with typmod
// tm stores in (layout-classes.md §13.7 7i): its class rule's for a use with a typmod, the
// registered class otherwise. ok is false when the rule names a class of another value form than the
// registered class's (item 2) — int16, int32 or int64 for an integer type, bytes(n) with
// 1 ≤ n ≤ 255 or varbytes for a bytes type — or no class at all.
func (e *hostTypeEntry) useClass(tm *int32) (code, width uint8, ok bool) {
	if tm == nil || e.classRule == nil {
		return e.classCode, e.width, true
	}
	c := e.classRule(*tm)
	if !c.set {
		return 0, 0, false
	}
	switch rc := e.class(); {
	case layoutClasses[rc].integer:
		ok = layoutClasses[c.class].integer
	case rc == layoutBytes || rc == layoutVarbytes:
		ok = c.class == layoutVarbytes || (c.class == layoutBytes && c.width >= 1 && c.width <= 255)
	}
	if !ok {
		return 0, 0, false
	}
	if c.class == layoutBytes {
		width = uint8(c.width)
	}
	return layoutClasses[c.class].code, width, true
}

// checkClassRule is the 22023 of a class rule naming a class outside the registered class's value
// form for typmod tm (layout-classes.md §13.7 7i item 2), raised where the typmod is resolved.
func (e *hostTypeEntry) checkClassRule(tm int32) error {
	if _, _, ok := e.useClass(&tm); ok {
		return nil
	}
	return newError(InvalidParameterValue, fmt.Sprintf("class rule for type %s returned class %s", e.name, e.classRule(tm)))
}

// carrier is the built-in scalar whose byte rules a column of this type takes (host-types.md §8):
// i16/i32/i64 for the integer classes, boolean for bool, uuid for bytes(n) (its width read from the
// entry wherever a width is taken), bytea for varbytes.
func (e *hostTypeEntry) carrier() scalarType { return hostClassCarrier(e.class()) }

// hostClassCarrier is the carrier scalar of a host layout class (hostTypeEntry.carrier).
func hostClassCarrier(c layoutClass) scalarType {
	switch c {
	case layoutInt16:
		return scalarInt16
	case layoutInt32:
		return scalarInt32
	case layoutInt64:
		return scalarInt64
	case layoutBool:
		return scalarBool
	case layoutBytes:
		return carrierBytes
	case layoutJsonb:
		return carrierJsonb
	case layoutInterval:
		return carrierInterval
	case layoutFloat32:
		return scalarFloat32
	case layoutFloat64:
		return scalarFloat64
	case layoutDecimal:
		return scalarDecimal
	}
	return carrierVarbytes
}

// sameLayout reports whether two entries record the same class, width and GiST flag (§9).
func (e *hostTypeEntry) sameLayout(o *hostTypeEntry) bool {
	return e.classCode == o.classCode && e.width == o.width && e.ownGist() == o.ownGist() && e.decPack == o.decPack
}

// ownGist reports whether the type registers its own GiST opclass: the descriptor's flags bit 6.
func (e *hostTypeEntry) ownGist() bool { return e.gist != nil || e.gistFlag }

// ---- registration ----------------------------------------------------------------------------

// hostCastEntry is a registered cast (host-types.md §5.2).
type hostCastEntry struct {
	source, target hostSigType
	fn             int // the host function id
	context        CastContext
	// cost is an implicit cast's coercion cost (HostCast.WithCost, builtin-registration.md D9).
	cost int
	// srcRT and dstRT are a catalog cast's source and target (hostRegistry.catalogCasts), whose
	// signature types are noSig; nil for a registered cast.
	srcRT, dstRT *resolvedType
}

// targetType is the type the cast converts to.
func (c *hostCastEntry) targetType() resolvedType {
	if c.dstRT != nil {
		return *c.dstRT
	}
	return c.target.resolved()
}

// catalogCast is a database's catalog cast from from to to that applies in context ctx (an
// assignment cast in an assignment, an implicit one anywhere), or nil (builtin-registration.md D12b).
func (r *hostRegistry) catalogCast(from, to resolvedType, ctx CastContext) *hostCastEntry {
	if r == nil {
		return nil
	}
	for i := range r.catalogCasts {
		c := &r.catalogCasts[i]
		if c.context >= ctx && resolvedTypeEqual(*c.srcRT, from) && resolvedTypeEqual(*c.dstRT, to) {
			return c
		}
	}
	return nil
}

// hostOperatorEntry is a registered host operator (extensibility.md §4.2.2) with its declared
// planner facts (builtin-registration.md §3.3 items 5, 6): the symbols of its commutator (an
// operator registered for (right, left)) and its negator (one registered for (left, right)), ""
// when it has none, and its estimator selectivity class.
type hostOperatorEntry struct {
	symbol      string
	left, right hostSigType
	fn          int
	commutator  string
	negator     string
	selectivity Selectivity
	// prefix marks a prefix operator (left unset): NewHostPrefixOperator, or a database's CREATE
	// OPERATOR without LEFTARG (builtin-registration.md §3.4 item 2, D12 item 7).
	prefix bool
	// def is the database's operator definition this entry binds (opdef.go), nil for a preloaded one.
	def *operDef
	// component is the extension-level component the operator was registered in, its D1 tier
	// (component_order.go).
	component string
	// reserved marks one of jed's own operators (registerReservedOperators): fn is then an id of the
	// reserved tier's operator functions (reservedTier.opFns), not of the host registry's — the
	// first level of an operator's two-level function id (builtin-registration.md §7 step 6c item 3).
	reserved bool
	// closed marks a reserved comparison or pattern operator (D8). Only the
	// host predicate exception can add other signatures to a closed symbol.
	closed bool
	// slots names a reserved polymorphic operator's operand pseudo-types (left, right; "" for a
	// concrete operand), whose left and right are then noSig.
	slots [2]string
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
	if _, ok := builtinTypeNamed(name); ok {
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
// already registered, 22023 for an empty component identity, a missing input or output, or a
// category outside printable ASCII, and, for a type naming a type codec ([NewHostCodecType]), 42883
// for an unknown codec and 0A000 for one not offered to a host type.
//
// jed's own types are registered through this path too, first, by the builder itself
// (builtin-registration.md §3.6): only they register under the reserved empty component.
func (b *EnvironmentBuilder) RegisterType(t *HostType) error {
	if !isHostTypeName(t.name) {
		return newError(InvalidName, fmt.Sprintf("invalid host type name %q", t.name))
	}
	reserved := t.builtin != nil && b.seeding
	if (!reserved && builtinTypeName(t.name)) || isPolymorphicTypeName(t.name) || b.hostType(t.name) != nil {
		return newError(DuplicateObject, fmt.Sprintf("type %q already exists", t.name))
	}
	if t.componentID == "" && !reserved {
		return newError(InvalidParameterValue, "host type "+t.name+": component identity must not be empty")
	}
	if t.codec != "" && !reserved {
		if err := hostCodecError(t.name, t.codec); err != nil {
			return err
		}
	}
	if t.codec != "" {
		// The codec supplies the input and output (bound for every row: TestEngineCodecsBound), and
		// its typmod rules and session input (builtin-registration.md §7 step 6c item 6c).
		if t.sessionInput != nil || t.intSessionInput != nil || t.typmodInput != nil || t.intTypmodInput != nil {
			return newError(InvalidParameterValue, "host type "+t.name+": a type naming a codec takes its input from the codec")
		}
		c := engineCodecNamed(t.codec)
		if c != nil && c.row.typmod != "none" && t.typmodIn != nil {
			return newError(InvalidParameterValue, "host type "+t.name+": type codec "+t.codec+" brings its own type modifier")
		}
		if c != nil && c.storedValid != nil && t.storedRange != nil {
			return newError(InvalidParameterValue, "host type "+t.name+": type codec "+t.codec+" brings its own stored range")
		}
	}
	switch {
	case carriedClass(t.class):
		// The lane's restrictions apply even when the codec supplies I/O.
		if err := t.checkClassLanes(); err != nil {
			return err
		}
	case t.codec != "":
		// Input and output are already supplied by the codec.
	case t.class == layoutBool:
		if t.boolInput == nil || t.boolOutput == nil {
			return newError(InvalidParameterValue, "host type "+t.name+": input and output are required")
		}
	case layoutClasses[t.class].integer:
		if (t.intInput == nil && t.intSessionInput == nil) || t.intOutput == nil {
			return newError(InvalidParameterValue, "host type "+t.name+": input and output are required")
		}
	case (t.input == nil && t.sessionInput == nil) || t.output == nil:
		return newError(InvalidParameterValue, "host type "+t.name+": input and output are required")
	}
	if err := t.checkInputForms(); err != nil {
		return err
	}
	width := 0
	if t.class == layoutBytes {
		if t.width < 1 || t.width > 255 {
			return newError(InvalidParameterValue, fmt.Sprintf("host type %s: a bytes width must be 1 to 255, not %d", t.name, t.width))
		}
		width = t.width
	}
	if t.category < 0x20 || t.category > 0x7E {
		return newError(InvalidParameterValue, fmt.Sprintf("host type %s: a category must be one printable ASCII character, not %d", t.name, t.category))
	}
	if t.typmodIn != nil || t.typmodOut != nil || t.typmodApply != nil || t.intTypmodApply != nil || t.classTypmodApply != nil {
		lane := classLaneOf(t.class)
		switch {
		case t.class == layoutBool:
			// A bool type takes no typmod (layout-classes.md §13.7 7d item 2).
			return newError(InvalidParameterValue, "host type "+t.name+": a bool class takes no type modifier")
		case t.typmodIn == nil || t.typmodOut == nil || (t.typmodApply == nil && t.intTypmodApply == nil && t.classTypmodApply == nil):
			return newError(InvalidParameterValue, "host type "+t.name+": typmod_in, typmod_out and typmod_apply are required together")
		case t.classLane != lane:
			return newError(InvalidParameterValue, fmt.Sprintf("host type %s: %s takes its typmod with %s", t.name, lanePhrase(lane), laneTypmodForm(lane)))
		}
	}
	if t.storedRange != nil && !layoutClasses[t.class].integer {
		// A stored range is an integer class's (A-3, builtin-registration.md §7 step 6c item 6d).
		return newError(InvalidParameterValue, "host type "+t.name+": a stored range needs an integer class")
	}
	if t.classRule != nil {
		// A class rule maps a typmod to a class, over the class's own equality, order and key
		// (layout-classes.md §13.7 7i item 1).
		switch {
		case t.typmodIn == nil:
			return newError(InvalidParameterValue, "host type "+t.name+": a class rule needs a type modifier")
		case t.key != nil || t.notComparable:
			return newError(InvalidParameterValue, "host type "+t.name+": a class rule needs the class's own equality, order and key")
		}
	}
	kind := hostKindClass
	switch {
	case t.key != nil && t.notComparable:
		return newError(InvalidParameterValue, "host type "+t.name+": a custom key and not comparable cannot be combined")
	case (t.key != nil || t.notComparable) && t.class != layoutVarbytes:
		return newError(InvalidParameterValue, "host type "+t.name+": a custom key or not comparable needs layout class varbytes")
	case t.key != nil:
		kind = hostKindCustomKey
	case t.notComparable:
		kind = hostKindNotComparable
	}
	if reserved {
		// A built-in's one process-wide entry, built by the same conversion (§3.6 item 2).
		b.types = append(b.types, t.interned)
		return nil
	}
	e := t.newEntry(kind, width)
	e.component = b.noteComponent()
	b.types = append(b.types, e)
	return nil
}

// checkInputForms is RegisterType's check of a type's typmod-aware and session-reading inputs
// (builtin-registration.md §7 step 6c item 6c): each in its class's lane form, a bool class taking
// neither, and a typmod input only on a type with a type modifier (SQLSTATE 22023).
func (t *HostType) checkInputForms() error {
	integer := layoutClasses[t.class].integer
	switch {
	case t.class == layoutBool && (t.sessionInput != nil || t.intSessionInput != nil):
		return newError(InvalidParameterValue, "host type "+t.name+": a bool class takes no session input")
	case integer && t.sessionInput != nil:
		return newError(InvalidParameterValue, "host type "+t.name+": an integer class takes its session input with WithIntSessionInput")
	case !integer && t.intSessionInput != nil:
		return newError(InvalidParameterValue, "host type "+t.name+": a bytes class takes its session input with WithSessionInput")
	}
	if t.typmodInput == nil && t.intTypmodInput == nil {
		return nil
	}
	switch {
	case t.typmodIn == nil:
		return newError(InvalidParameterValue, "host type "+t.name+": a typmod input needs a type modifier")
	case integer && t.typmodInput != nil:
		return newError(InvalidParameterValue, "host type "+t.name+": an integer class takes its typmod input with WithIntTypmodInput")
	case !integer && t.intTypmodInput != nil:
		return newError(InvalidParameterValue, "host type "+t.name+": a bytes class takes its typmod input with WithTypmodInput")
	}
	return nil
}

// RegisterGistOpclass gives the registered host type typeName a GiST operator class — its default
// one for USING gist (spec/design/host-types.md §7). Each listed operator must already be
// registered with RegisterOperator, with typeName on the left. It fails with SQLSTATE 42704 for an
// unknown type, 42501 for a type another component (or jed) registered, 42710 when the type
// already has an opclass, 42602 for an empty name, 22023 for an invalid or missing callback, and
// 42883 for an operator that is not registered.
func (b *EnvironmentBuilder) RegisterGistOpclass(typeName string, op *HostGistOpclass) error {
	return b.registerGist(typeName, op, false)
}

// RegisterNamedGistOpclass adds an explicitly selectable GiST class to a type that already
// has a default. CREATE INDEX selects it with USING gist (column class_name).
func (b *EnvironmentBuilder) RegisterNamedGistOpclass(typeName string, op *HostGistOpclass) error {
	return b.registerGist(typeName, op, true)
}

func (e *hostTypeEntry) gistNamed(name string) *hostGistEntry {
	if e == nil {
		return nil
	}
	if name == "" || (e.gist != nil && e.gist.name == name) {
		return e.gist
	}
	for _, g := range e.namedGist {
		if g.name == name {
			return g
		}
	}
	return nil
}

func (b *EnvironmentBuilder) registerGist(typeName string, op *HostGistOpclass, named bool) error {
	e := b.hostType(typeName)
	if e == nil {
		return newError(UndefinedObject, fmt.Sprintf("type %q does not exist", typeName))
	}
	if !b.ownsType(e) {
		// A type is its registering component's (builtin-registration.md D1 item 5's ownership, as
		// a cast's; jed's own types are the reserved component's): a component gives an opclass
		// only to a type it registered.
		return newError(InsufficientPrivilege, fmt.Sprintf("must be owner of type %s", typeName))
	}
	if op == nil {
		return newError(InvalidParameterValue, "nil GiST operator class")
	}
	if named && e.gist == nil {
		return newError(UndefinedObject, "register the default GiST operator class first")
	}
	if (!named && e.gist != nil) || (op.Name != "" && e.gistNamed(op.Name) != nil) {
		return newError(DuplicateObject, fmt.Sprintf("type %q already has a GiST operator class", typeName))
	}
	if e.classRule != nil {
		// A type whose class follows its typmod has the scalar `=` opclass of each use's class, if
		// any (layout-classes.md §13.7 7i item 1).
		return newError(InvalidParameterValue, "host type "+typeName+": a type with a class rule takes no GiST operator class")
	}
	if !hostGistClass(e.class()) {
		// A type of another class has the scalar `=` opclass of its class, if any, instead
		// (host-types.md §7): only the bytes, integer and bool classes take an opclass of their own.
		return newError(FeatureNotSupported, fmt.Sprintf("a GiST operator class on host type %q of class %s is not supported yet", typeName, hostLayoutName(e.classCode, e.width, false, e.kind)))
	}
	g, err := b.resolveGist(e, op)
	if err != nil {
		return err
	}
	// The builder owns its entries; Build copies them, so an Environment built earlier never sees
	// this change.
	if named {
		e.namedGist = append(e.namedGist, g)
	} else {
		e.gist = g
	}
	b.noteComponent()
	return nil
}

// RegisterGinOpclass gives a host type that is not an array a GIN operator class of its own
// (builtin-registration.md §7 step 7e), which CREATE INDEX … USING gin over a column of the type
// takes. The type must be of a bytes, integer or bool class, as for a GiST opclass.
func (b *EnvironmentBuilder) RegisterGinOpclass(typeName string, op *HostGinOpclass) error {
	e := b.hostType(typeName)
	if e == nil {
		return newError(UndefinedObject, fmt.Sprintf("type %q does not exist", typeName))
	}
	if !b.ownsType(e) {
		return newError(InsufficientPrivilege, fmt.Sprintf("must be owner of type %s", typeName))
	}
	if e.gin != nil {
		return newError(DuplicateObject, fmt.Sprintf("type %q already has a GIN operator class", typeName))
	}
	if e.classRule != nil {
		return newError(InvalidParameterValue, "host type "+typeName+": a type with a class rule takes no GIN operator class")
	}
	if !hostGistClass(e.class()) {
		return newError(FeatureNotSupported, fmt.Sprintf("a GIN operator class on host type %q of class %s is not supported yet", typeName, hostLayoutName(e.classCode, e.width, false, e.kind)))
	}
	if op.Name == "" {
		return newError(InvalidName, "host type "+typeName+": GIN opclass name must not be empty")
	}
	if op.ExtractValue == nil || op.ExtractQuery == nil {
		return newError(InvalidParameterValue, "host type "+typeName+": GIN opclass needs ExtractValue and ExtractQuery")
	}
	g := &hostGinEntry{name: op.Name, componentID: op.ComponentID, version: op.Version, extractValue: op.ExtractValue, extractQuery: op.ExtractQuery}
	if g.componentID == "" {
		g.componentID = e.componentID
	}
	if g.version == 0 {
		g.version = e.version
	}
	for _, o := range op.Operators {
		right, err := b.sigType(o.Right)
		if err != nil {
			return err
		}
		found := false
		for _, ho := range b.operators {
			if ho.symbol == o.Symbol && ho.left.host == e && ho.right.equal(right) {
				found = true
				break
			}
		}
		if !found {
			return newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s %s", e.name, o.Symbol, right.CanonicalName()))
		}
		g.ops = append(g.ops, hostGistOp{symbol: o.Symbol, right: right})
	}
	e.gin = g
	b.noteComponent()
	return nil
}

// hostGistClass reports a layout class whose host type may register its own GiST opclass
// (host-types.md §7; builtin-registration.md §7 step 7c): the bytes classes, whose routines see the
// stored body, and the integer and bool classes, whose routines see the class's key bytes.
func hostGistClass(c layoutClass) bool {
	return c == layoutVarbytes || c == layoutBytes || c == layoutBool || layoutClasses[c].integer
}

// resolveGist validates a host GiST opclass against the registered operators.
func (b *EnvironmentBuilder) resolveGist(e *hostTypeEntry, op *HostGistOpclass) (*hostGistEntry, error) {
	if op.Name == "" {
		return nil, newError(InvalidName, "host type "+e.name+": GiST opclass name must not be empty")
	}
	needsConsistent := len(op.Operators) != 0 || (len(op.PredicateBounds) == 0 && len(op.Ordering) == 0)
	if op.Union == nil || (op.Consistent == nil && needsConsistent) {
		return nil, newError(InvalidParameterValue, "host type "+e.name+": GiST opclass needs union and consistent")
	}
	g := &hostGistEntry{
		name: op.Name, componentID: op.ComponentID, version: op.Version,
		leafKey: op.LeafKey, union: op.Union, canonicalUnion: op.CanonicalUnion, consistent: op.Consistent,
	}
	if g.componentID == "" {
		g.componentID = e.componentID
	}
	if g.version == 0 {
		g.version = e.version
	}
	for _, o := range op.Operators {
		right, err := b.sigType(o.Right)
		if err != nil {
			return nil, err
		}
		if o.Symbol == "=" {
			// The type's own equality (D8, not an overload): listed over (type, type), on a type that
			// has one (builtin-registration.md §7 step 7d).
			if right.host != e || !e.comparable() {
				return nil, newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s = %s", e.name, right.CanonicalName()))
			}
			g.ops = append(g.ops, hostGistOp{symbol: o.Symbol, right: right})
			continue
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
	for _, p := range op.PredicateBounds {
		args := make([]hostSigType, len(p.Args))
		for i, t := range p.Args {
			var err error
			args[i], err = b.sigType(t)
			if err != nil {
				return nil, err
			}
		}
		id := b.operatorFunction(p.Name, nil, args)
		if id < 0 {
			return nil, newError(UndefinedFunction, "GiST predicate function does not exist: "+p.Name+"("+strings.Join(p.Args, ", ")+")")
		}
		f := &b.functions[id]
		if f.component != e.component {
			return nil, newError(InsufficientPrivilege, "GiST predicate must belong to the indexed type's component")
		}
		if !f.strict || f.volatility != VolatilityImmutable || !f.result.equal(scalarSig(scalarBool)) || f.variadic {
			return nil, newError(InvalidParameterValue, "GiST predicate must be a strict immutable boolean function")
		}
		if p.Prepare == nil || len(p.IndexedArgs) == 0 {
			return nil, newError(InvalidParameterValue, "GiST predicate requires Prepare and an indexed argument")
		}
		if g.predicates == nil {
			g.predicates = make(map[hostGistPredicateKey]*hostGistPredicate)
		}
		for _, pos := range p.IndexedArgs {
			key := hostGistPredicateKey{function: id, indexedArg: pos}
			if pos < 0 || pos >= len(args) || args[pos].host != e || g.predicates[key] != nil {
				return nil, newError(InvalidParameterValue, "invalid or repeated GiST predicate key position")
			}
			g.predicates[key] = &hostGistPredicate{indexedArg: pos, prepare: p.Prepare}
		}
	}
	if err := b.resolveGistOrdering(e, g, op.Ordering); err != nil {
		return nil, err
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
	if sig, ok := builtinSigNamed(name); ok {
		return sig, nil
	}
	if e := b.hostType(strings.ToLower(name)); e != nil {
		return hostSig(e), nil
	}
	return hostSigType{}, newError(UndefinedObject, fmt.Sprintf("type %q does not exist", name))
}

// DefaultCoercionCost is an implicit cast's coercion cost when its registration declares none
// ([HostCast.WithCost], builtin-registration.md D9).
const DefaultCoercionCost = 10

// HostCast is a cast a host registers (spec/design/host-types.md §5.2): from source to target, in a
// context, computed by a registered host function or directly by a named engine kernel. Create one
// with [NewHostCast] or [NewEngineKernelCast], declare an implicit cast's coercion cost with
// [HostCast.WithCost], and register it with [EnvironmentBuilder.RegisterCast].
type HostCast struct {
	source, target   string
	function, kernel string
	context          CastContext
	cost             int
	costSet          bool
}

// NewHostCast returns the cast from source to target computed by the registered host function
// function (taking exactly source and returning target), applying in context. An implicit cast's
// coercion cost starts at [DefaultCoercionCost].
func NewHostCast(source, target, function string, context CastContext) *HostCast {
	return &HostCast{source: source, target: target, function: function, context: context, cost: DefaultCoercionCost}
}

// NewEngineKernelCast returns the cast from source to target computed directly by the engine kernel
// kernel (spec/functions/kernels.toml, builtin-registration.md §3.5 item 3), applying in context: no
// SQL-callable function backs it. The kernel's contract must admit source as its one argument and
// target as its result, as for a function naming it ([NewEngineKernelFunction]).
func NewEngineKernelCast(source, target, kernel string, context CastContext) *HostCast {
	return &HostCast{source: source, target: target, kernel: kernel, context: context, cost: DefaultCoercionCost}
}

// WithCost declares an implicit cast's coercion cost (builtin-registration.md D9): what an argument
// converted through it adds to a candidate's cost when function and operator overloads are graded
// (arg-coercion.md §3). A positive number, [DefaultCoercionCost] when undeclared. jed's own implicit
// casts cost 1 or 2 inside a family and 3 leaving one, so a host's widening chain declares rising
// costs (1 for one step, 2 for two) to grade as jed's integers do. Only an implicit cast declares one.
func (c *HostCast) WithCost(cost int) *HostCast {
	c.cost, c.costSet = cost, true
	return c
}

// RegisterCast adds cast c (spec/design/host-types.md §5.2). A cast is registered by the component
// that owns its source or its target type (builtin-registration.md D1): one of them must be a host
// type this builder registered, so a cast between two built-in types is refused, explicit ones
// included, as is one over a type another component registered ([EnvironmentBuilder.Component]). A registered cast to or from text replaces the type's I/O cast of that pair (§5.1). It
// fails, checked in this order, with SQLSTATE 42704 for an unknown type, 42501 when neither type is
// a host type the current component registered, 42P17 when the types are the same, 22023 for a coercion cost
// declared on a cast that is not implicit or one below 1, 42883 when no such function (or engine
// kernel) exists, 22023 when the kernel's contract does not admit the types, 0A000 when the function
// has a prepare hook, and 42710 when the pair already has a registered cast.
func (b *EnvironmentBuilder) RegisterCast(c *HostCast) error {
	src, err := b.sigType(c.source)
	if err != nil {
		return err
	}
	dst, err := b.sigType(c.target)
	if err != nil {
		return err
	}
	if !b.ownsSig(src) && !b.ownsSig(dst) {
		// PostgreSQL's CREATE CAST check: "must be owner of type %s or type %s".
		return newError(InsufficientPrivilege, fmt.Sprintf("must be owner of type %s or type %s", src.CanonicalName(), dst.CanonicalName()))
	}
	if src.equal(dst) {
		return newError(InvalidObjectDefinition, "source data type and target data type are the same")
	}
	if c.costSet && c.context != CastImplicit {
		return newError(InvalidParameterValue, fmt.Sprintf("cast from type %s to type %s: only an implicit cast declares a coercion cost", src.CanonicalName(), dst.CanonicalName()))
	}
	if c.cost < 1 {
		return newError(InvalidParameterValue, fmt.Sprintf("cast from type %s to type %s: coercion cost %d must be positive", src.CanonicalName(), dst.CanonicalName(), c.cost))
	}
	fn := -1
	if c.kernel != "" {
		if fn, err = b.kernelCastFunction(c.kernel, src, dst); err != nil {
			return err
		}
	} else {
		for i := range b.functions {
			f := &b.functions[i]
			if f.name == c.function && f.scalar() && !f.generic() && sameSig(f.argTypes, []hostSigType{src}) && f.result.equal(dst) {
				fn = i
				break
			}
		}
		if fn < 0 {
			return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) returning %s does not exist", c.function, src.CanonicalName(), dst.CanonicalName()))
		}
		if b.functions[fn].prepare != nil {
			// A cast is applied where no call is resolved as a call (extensibility.md §4.2.8): its
			// prepare hook would have nowhere to run.
			return newError(FeatureNotSupported, fmt.Sprintf("function %s has a prepare hook, which cannot back a registered cast", c.function))
		}
	}
	for _, e := range b.casts {
		if e.source.equal(src) && e.target.equal(dst) {
			if c.kernel != "" {
				b.functions = b.functions[:fn]
			}
			return newError(DuplicateObject, fmt.Sprintf("cast from type %s to type %s already exists", src.CanonicalName(), dst.CanonicalName()))
		}
	}
	b.casts = append(b.casts, hostCastEntry{source: src, target: dst, fn: fn, context: c.context, cost: c.cost})
	b.noteComponent()
	return nil
}

// ownsSig reports whether t is a host type the current component registered: the types a cast
// registered in it may convert from or to (builtin-registration.md D1 item 5's ownership, by the
// extension-level component of EnvironmentBuilder.Component).
func (b *EnvironmentBuilder) ownsSig(t hostSigType) bool {
	return t.host != nil && b.ownsType(t.host)
}

// ownsType reports whether host type e was registered by the current component (D1 item 5).
func (b *EnvironmentBuilder) ownsType(e *hostTypeEntry) bool {
	return !e.preloaded() && b.hostType(e.name) == e && e.component == b.scope
}

// kernelCastFunction appends the function entry backing a cast computed directly by engine kernel
// name from src to dst and returns its id: an unnamed entry naming the kernel, which no SQL call
// reaches (no identifier is empty) and on which a persisted expression records no dependency (a
// kernel's behavior is public API, kernels.toml). 42883 for an unknown kernel, 22023 when its
// contract does not admit the types.
func (b *EnvironmentBuilder) kernelCastFunction(name string, src, dst hostSigType) (int, error) {
	k, ok := engineKernelNamed(name)
	if !ok {
		return 0, newError(UndefinedFunction, fmt.Sprintf("engine kernel %q does not exist", name))
	}
	if !k.host {
		return 0, k.notOffered(fmt.Sprintf("cast from type %s to type %s", src.CanonicalName(), dst.CanonicalName()))
	}
	fail := func(format string, args ...any) error {
		return newError(InvalidParameterValue, fmt.Sprintf("cast from type %s to type %s: engine kernel %s ", src.CanonicalName(), dst.CanonicalName(), k.name)+fmt.Sprintf(format, args...))
	}
	if k.aggregate {
		return 0, fail("is an aggregate kernel")
	}
	if len(k.args) != 1 {
		return 0, fail("takes %d arguments, not 1", len(k.args))
	}
	if !k.args[0].admits(src) {
		return 0, fail("does not accept %s (it takes %s)", src.CanonicalName(), k.args[0].describe())
	}
	if !k.result.admits(dst) {
		return 0, fail("does not return %s (it returns %s)", dst.CanonicalName(), k.result.describe())
	}
	entry := hostFuncEntry{argTypes: []hostSigType{src}, result: dst, castKernel: true, component: b.scope}
	entry.volatility, entry.traps, entry.preservesEquality, entry.strict = k.volatility, k.traps, k.preservesEquality, k.strict
	entry.cost = k.cost
	entry.ekernel = k
	b.functions = append(b.functions, entry)
	return len(b.functions) - 1, nil
}

// Selectivity is an operator's estimator selectivity class (spec/design/estimator.md §4): the
// fraction of a relation's rows the planner assumes a predicate `a OP b` keeps when it has no
// statistics for it. A built-in operator's comes from the function catalog; a host operator's is
// declared with [HostOperator.WithSelectivity] and trusted as declared.
type Selectivity int

const (
	// SelectivityOpaque is jed's fallback for a predicate it knows nothing about, 1/3 (the default).
	SelectivityOpaque Selectivity = iota
	// SelectivityMatch is PostgreSQL's DEFAULT_MATCH_SEL, 1/200: the class of LIKE and the regular
	// expression operators.
	SelectivityMatch
	// SelectivityMatching is PostgreSQL's DEFAULT_MATCHING_SEL, 1/100: another matching operator
	// (containment or overlap, for example).
	SelectivityMatching
)

// class is the selectivity's estimator.toml class id.
func (s Selectivity) class() string {
	switch s {
	case SelectivityMatch:
		return "match"
	case SelectivityMatching:
		return "matching"
	}
	return "opaque"
}

// HostOperator is a binary or prefix operator a host binds to one of its functions (spec/design/
// extensibility.md §4.2.2), with the planner facts PostgreSQL's CREATE OPERATOR declares. Create
// one with [NewHostOperator] or [NewHostPrefixOperator], declare its facts with the With methods,
// and register it with [EnvironmentBuilder.RegisterOperator].
type HostOperator struct {
	symbol, function, left, right string
	commutator, negator           string
	selectivity                   Selectivity
	// prefix marks a prefix operator (NewHostPrefixOperator): left is unset.
	prefix bool
}

// NewHostOperator returns the binary operator symbol over operands of types left and right,
// computed by the registered host function function taking exactly (left, right). It starts with
// no commutator, no negator and the opaque selectivity class.
func NewHostOperator(symbol, function, left, right string) *HostOperator {
	return &HostOperator{symbol: symbol, function: function, left: left, right: right}
}

// NewHostPrefixOperator returns the prefix operator symbol over an operand of type operand
// (PostgreSQL's CREATE OPERATOR without LEFTARG), computed by the registered host function function
// taking exactly (operand): `~ x`, `- x`. The symbol is unary minus or any symbol the grammar parses
// as a prefix operator (grammar.md §4) — not one it parses only as infix (`+`, `*`, `/`, `%`, `^`,
// a comparison). It starts with no negator and the opaque selectivity class; a prefix operator has
// no commutator.
func NewHostPrefixOperator(symbol, function, operand string) *HostOperator {
	return &HostOperator{symbol: symbol, function: function, right: operand, prefix: true}
}

// WithCommutator declares the operator's commutator (PostgreSQL's COMMUTATOR) and returns o: the
// operator symbol over (right, left) for which `a OP b` equals `b symbol a` for every a and b. The
// planner reads it to serve `constant OP column` as `column symbol constant` — a GiST operator class
// listing the commutator then bounds the scan. The commutator must already be registered when o is,
// unless it is o itself (symbol equals o's and left equals right); registering o then records o as
// the commutator's commutator too, so only the later of a pair declares it. jed trusts the
// declaration: a false one can make an index scan miss rows.
func (o *HostOperator) WithCommutator(symbol string) *HostOperator { o.commutator = symbol; return o }

// WithNegator declares the operator's negator (PostgreSQL's NEGATOR) and returns o: the operator
// symbol over (left, right) for which `NOT (a OP b)` equals `a symbol b` whenever both operands are
// non-NULL. Both operators must return boolean, and an operator cannot be its own negator. The
// negator must already be registered when o is; registering o records o as the negator's negator
// too. jed trusts the declaration.
func (o *HostOperator) WithNegator(symbol string) *HostOperator { o.negator = symbol; return o }

// WithSelectivity declares the operator's selectivity class (default SelectivityOpaque) and returns
// o: what fraction of rows the estimator assumes a predicate `a OP b` (or `OP b`) keeps. Only an
// operator that returns boolean may declare one other than SelectivityOpaque. The estimate picks
// plans; it never changes results.
func (o *HostOperator) WithSelectivity(s Selectivity) *HostOperator { o.selectivity = s; return o }

// RegisterOperator binds the binary or prefix operator o (spec/design/extensibility.md §4.2.2).
// Infix ~ and ~~ require a host-defined operand type and a boolean result. The built-in text
// patterns retain their meaning. Registration fails with SQLSTATE 42601 for a symbol jed does
// not lex, 0A000 for a symbol that cannot be overloaded for these operands (including comparisons
// and the remaining infix pattern symbols), 42704 for an unknown type, 42883 when no such
// function is registered or the declared commutator or negator is not registered, 42723 when the
// operator is already registered or a built-in operator already accepts the operand types, 42P13
// when a declared fact contradicts itself (an operator as its own negator, a negator or selectivity
// class on an operator that does not return boolean, a commutator on a prefix operator, a
// commutator or negator already linked to another operator), and 22023 for an unknown selectivity
// class.
func (b *EnvironmentBuilder) RegisterOperator(o *HostOperator) error {
	symbol := o.symbol
	if !isOperatorSymbol(symbol) {
		return newError(SyntaxError, "\""+symbol+"\" is not an operator")
	}
	if o.prefix {
		return b.registerPrefixOperator(o)
	}
	// The infix predicate exception belongs only to the host API. Reserved
	// operators still seed as closed and SQL definitions keep their own gate.
	predicate := !b.seeding && slices.Contains(hostPredicateOperators, symbol)
	closed := !overloadableSymbol(symbol) && !predicate
	if closed && !b.seeding {
		return newError(FeatureNotSupported, fmt.Sprintf("operator %s cannot be overloaded", symbol))
	}
	op := symbolBinaryOperator(symbol)
	l, err := b.operandSig(o.left)
	if err != nil {
		return err
	}
	r, err := b.operandSig(o.right)
	if err != nil {
		return err
	}
	if predicate && !l.isHost() && !r.isHost() {
		return newError(FeatureNotSupported, fmt.Sprintf("operator %s cannot be overloaded", symbol))
	}
	fn := b.operatorFunction(o.function, []string{o.left, o.right}, []hostSigType{l, r})
	if fn < 0 {
		return newError(UndefinedFunction, fmt.Sprintf("function %s(%s, %s) does not exist", o.function, l.CanonicalName(), r.CanonicalName()))
	}
	if !b.seeding && (b.hostOperatorIndex(symbol, l, r, false) >= 0 || builtinOperatorAccepts(op, l, r)) {
		return newError(DuplicateFunction, fmt.Sprintf("operator %s(%s, %s) already exists", symbol, l.CanonicalName(), r.CanonicalName()))
	}
	if o.selectivity < SelectivityOpaque || o.selectivity > SelectivityMatching {
		return newError(InvalidParameterValue, fmt.Sprintf("operator %s: unknown selectivity class %d", symbol, int(o.selectivity)))
	}
	boolResult := func(fn int) bool {
		res := b.functions[fn].result
		return res.host == nil && res.scalar == scalarBool
	}
	if !boolResult(fn) {
		if predicate {
			return newError(InvalidFunctionDefinition, "the infix "+symbol+" predicate must return boolean")
		}
		if o.negator != "" {
			return newError(InvalidFunctionDefinition, "only boolean operators can have negators")
		}
		if o.selectivity != SelectivityOpaque {
			return newError(InvalidFunctionDefinition, "only boolean operators can have restriction selectivity")
		}
	}
	entry := hostOperatorEntry{symbol: symbol, left: l, right: r, fn: fn, selectivity: o.selectivity, closed: closed}
	b.markReservedOperator(&entry, o.left, o.right)
	// The commutator and negator are validated before anything is recorded, so a failed registration
	// changes nothing (PostgreSQL's link fill-in, pg_operator.c OperatorUpd, without shell operators).
	com, neg := -1, -1
	if o.commutator != "" {
		self := o.commutator == symbol && l.equal(r)
		if !self {
			if com = b.hostOperatorIndex(o.commutator, r, l, false); com < 0 {
				return newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s %s", r.CanonicalName(), o.commutator, l.CanonicalName()))
			}
			if c := b.operators[com].commutator; c != "" {
				return newError(InvalidFunctionDefinition, fmt.Sprintf("commutator operator %s is already the commutator of operator %s", o.commutator, c))
			}
		}
		entry.commutator = o.commutator
	}
	if o.negator != "" {
		if o.negator == symbol {
			return newError(InvalidFunctionDefinition, "operator cannot be its own negator")
		}
		if neg = b.hostOperatorIndex(o.negator, l, r, false); neg < 0 {
			return newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s %s", l.CanonicalName(), o.negator, r.CanonicalName()))
		}
		if !boolResult(b.operators[neg].fn) {
			return newError(InvalidFunctionDefinition, "only boolean operators can have negators")
		}
		if n := b.operators[neg].negator; n != "" {
			return newError(InvalidFunctionDefinition, fmt.Sprintf("negator operator %s is already the negator of operator %s", o.negator, n))
		}
		entry.negator = o.negator
	}
	if com >= 0 {
		b.operators[com].commutator = symbol
	}
	if neg >= 0 {
		b.operators[neg].negator = symbol
	}
	entry.component = b.noteComponent()
	b.operators = append(b.operators, entry)
	return nil
}

// hostOperatorIndex is the index of the host operator symbol over (left, right) in b.operators — the
// prefix operator over (right) when prefix — or -1.
func (b *EnvironmentBuilder) hostOperatorIndex(symbol string, left, right hostSigType, prefix bool) int {
	for i := range b.operators {
		o := &b.operators[i]
		if o.symbol == symbol && o.prefix == prefix && (prefix || o.left.equal(left)) && o.right.equal(right) {
			return i
		}
	}
	return -1
}

// prefixSymbol reports whether symbol has a prefix form a host or a database may bind
// (builtin-registration.md §3.4 item 2): unary minus, or a symbol the grammar parses as a prefix
// operator (grammar.md §4) — a generic operator, or a symbol jed ranks at the "any other operator"
// or pattern rung. The closed comparison and pattern operators (D8) are infix forms: a prefix `~`
// is not the regular-expression match.
func prefixSymbol(symbol string) bool {
	if symbol == "-" {
		return true
	}
	_, ok := prefixOperatorSymbol(operatorToken(symbol))
	return ok
}

// builtinPrefixAccepts reports whether a built-in prefix operator accepts an operand of type t:
// unary minus over the numeric families and interval, the only built-in prefix operator.
func builtinPrefixAccepts(symbol string, t resolvedType) bool {
	if symbol != "-" || t.kind == rtHost {
		return false
	}
	_, _, err := negNode(&rExpr{kind: reConstNull}, t)
	return err == nil
}

// registerPrefixOperator is RegisterOperator for a prefix operator: PostgreSQL's CREATE OPERATOR
// without LEFTARG. It has no commutator; a negator (the prefix operator of the symbol over the same
// operand) and a selectivity class need a boolean result, as for a binary operator.
func (b *EnvironmentBuilder) registerPrefixOperator(o *HostOperator) error {
	symbol := o.symbol
	if !prefixSymbol(symbol) {
		return newError(FeatureNotSupported, fmt.Sprintf("a prefix operator %s is not supported: the grammar parses no prefix form of %s", symbol, symbol))
	}
	r, err := b.operandSig(o.right)
	if err != nil {
		return err
	}
	fn := b.operatorFunction(o.function, []string{o.right}, []hostSigType{r})
	if fn < 0 {
		return newError(UndefinedFunction, fmt.Sprintf("function %s(%s) does not exist", o.function, r.CanonicalName()))
	}
	if !b.seeding && (b.hostOperatorIndex(symbol, hostSigType{}, r, true) >= 0 || builtinPrefixAccepts(symbol, r.resolved())) {
		return newError(DuplicateFunction, fmt.Sprintf("operator %s(NONE, %s) already exists", symbol, r.CanonicalName()))
	}
	if o.selectivity < SelectivityOpaque || o.selectivity > SelectivityMatching {
		return newError(InvalidParameterValue, fmt.Sprintf("operator %s: unknown selectivity class %d", symbol, int(o.selectivity)))
	}
	if o.commutator != "" {
		return newError(InvalidFunctionDefinition, "only binary operators can have commutators")
	}
	boolResult := func(fn int) bool {
		res := b.functions[fn].result
		return res.host == nil && res.scalar == scalarBool
	}
	if !boolResult(fn) {
		if o.negator != "" {
			return newError(InvalidFunctionDefinition, "only boolean operators can have negators")
		}
		if o.selectivity != SelectivityOpaque {
			return newError(InvalidFunctionDefinition, "only boolean operators can have restriction selectivity")
		}
	}
	entry := hostOperatorEntry{symbol: symbol, right: r, fn: fn, selectivity: o.selectivity, prefix: true}
	b.markReservedOperator(&entry, "", o.right)
	neg := -1
	if o.negator != "" {
		if o.negator == symbol {
			return newError(InvalidFunctionDefinition, "operator cannot be its own negator")
		}
		if neg = b.hostOperatorIndex(o.negator, hostSigType{}, r, true); neg < 0 {
			return newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s", o.negator, r.CanonicalName()))
		}
		if !boolResult(b.operators[neg].fn) {
			return newError(InvalidFunctionDefinition, "only boolean operators can have negators")
		}
		if n := b.operators[neg].negator; n != "" {
			return newError(InvalidFunctionDefinition, fmt.Sprintf("negator operator %s is already the negator of operator %s", o.negator, n))
		}
		entry.negator = o.negator
	}
	if neg >= 0 {
		b.operators[neg].negator = symbol
	}
	entry.component = b.noteComponent()
	b.operators = append(b.operators, entry)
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
		return &hostTypeEntry{name: ref.Name, componentID: ref.ComponentID, version: ref.Version, classCode: ref.ClassCode, width: ref.Width, gistFlag: ref.Gist, decPack: ref.DecPack, kind: ref.Kind, unavailable: "it is not registered"}
	}
	e := r.hostType(ref.Name)
	// The class a use records is its typmod's under the type's class rule, else the registered class
	// (layout-classes.md §13.7 7i item 7); a use recorded with a typmod of a type now registered
	// without one is unavailable below, whatever its class.
	var useCode, useWidth uint8
	useOK := false
	if e != nil {
		tm := ref.Typmod
		if !e.hasTypmod() {
			tm = nil
		}
		useCode, useWidth, useOK = e.useClass(tm)
	}
	identical := e != nil && e.componentID == ref.ComponentID && e.version == ref.Version && useOK && useCode == ref.ClassCode && useWidth == ref.Width && e.ownGist() == ref.Gist && e.decPack == ref.DecPack && e.kind == ref.Kind
	if identical && (ref.Typmod == nil || e.hasTypmod()) {
		return e
	}
	key := fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%d\x00%t\x00%t\x00%d\x00%t", ref.Name, ref.ComponentID, ref.Version, ref.ClassCode, ref.Width, ref.Gist, ref.DecPack, ref.Kind, ref.Typmod != nil)
	r.ph.mu.Lock()
	defer r.ph.mu.Unlock()
	if p := r.ph.m[key]; p != nil {
		return p
	}
	reason := "it is not registered"
	if identical {
		// A use recorded with a typmod of a type now registered without one (host-types.md §9).
		reason = "the database was written with a type modifier, but the registered type takes none"
	} else if e != nil && e.componentID == ref.ComponentID && e.version == ref.Version {
		if !useOK {
			// The rule names no class of the registered value form for the recorded typmod.
			useCode, useWidth = e.classCode, e.width
		}
		reason = fmt.Sprintf("the database was written with layout %s, but layout %s is registered",
			hostLayoutName(ref.ClassCode, ref.Width, ref.Gist, ref.Kind)+decPackName(ref.DecPack), hostLayoutName(useCode, useWidth, e.ownGist(), e.kind)+decPackName(e.decPack))
	} else if e != nil {
		reason = fmt.Sprintf("the database was written with component %q version %d, but component %q version %d is registered",
			ref.ComponentID, ref.Version, e.componentID, e.version)
	}
	p := &hostTypeEntry{name: ref.Name, componentID: ref.ComponentID, version: ref.Version, classCode: ref.ClassCode, width: ref.Width, gistFlag: ref.Gist, decPack: ref.DecPack, kind: ref.Kind, unavailable: reason}
	if r.ph.m == nil {
		r.ph.m = map[string]*hostTypeEntry{}
	}
	r.ph.m[key] = p
	return p
}

// cast returns the registered cast from source to target, or nil: the cast registry's entry for the
// pair when it is a registered one (layout-classes.md §13.9).
func (r *hostRegistry) cast(source, target hostSigType) *hostCastEntry {
	if e, ok := r.lookupCast(source, target); ok {
		return e.host
	}
	return nil
}

// storesNonHostInto reports whether a registered assignment or implicit cast stores a non-host value
// into host type e (host-types.md §5.2).
func (r *hostRegistry) storesNonHostInto(e *hostTypeEntry) bool {
	if r == nil {
		return false
	}
	for i := range r.casts {
		c := &r.casts[i]
		if c.context != CastExplicit && c.source.host == nil && c.target.host != nil && c.target.host.name == e.name {
			return true
		}
	}
	return false
}

// implicitCast returns the registered implicit cast from source to target, or nil.
func (r *hostRegistry) implicitCast(source, target hostSigType) *hostCastEntry {
	if c := r.cast(source, target); c != nil && c.context == CastImplicit {
		return c
	}
	return nil
}

// operatorOf is the host operator symbol whose function is fn (within one symbol a function's exact
// signature names one operator), or nil. nil-safe.
func (r *hostRegistry) operatorOf(symbol string, fn int) *hostOperatorEntry {
	if r == nil {
		return nil
	}
	for _, i := range r.operatorsSpelled(symbol) {
		if o := &r.operators[i]; o.fn == fn {
			return o
		}
	}
	return nil
}

// operatorsFor lists the binary host operators registered for symbol, in registration order.
func (r *hostRegistry) operatorsFor(symbol string) []*hostOperatorEntry {
	return r.operatorsOfArity(symbol, false)
}

// prefixOperatorsFor lists the prefix operators of symbol (preloaded, then a database's), in order.
func (r *hostRegistry) prefixOperatorsFor(symbol string) []*hostOperatorEntry {
	return r.operatorsOfArity(symbol, true)
}

func (r *hostRegistry) operatorsOfArity(symbol string, prefix bool) []*hostOperatorEntry {
	if r == nil {
		return nil
	}
	var out []*hostOperatorEntry
	for _, i := range r.operatorsSpelled(symbol) {
		if r.operators[i].prefix == prefix {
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

// hostFlagGist is a type directory entry's flags bit 6: the type registers its own GiST opclass, so a
// GiST index over it uses the host bound codec, not the scalar `=` opclass's (layout-classes.md §9,
// host-types.md §8). Bits 0–4 are the kind (hostKindMask, §2.3), bit 5 the class-rule pairs, bit 7
// hostFlagDecPack.
const hostFlagGist = 0x40

// hostFlagDecPack is a type directory entry's flags bit 7 (format v89; builtin-registration.md §7 step
// 7f): a decimal-class host type naming decimal_io, so its typmod is numeric(p,s)'s packing and a table
// column declared with one stores in numeric(p,s)'s 2-, 4-, 8- or 16-byte slot. XX001 on any other
// class or on a preloaded entry.
const hostFlagDecPack = 0x80

// decPackName is the part of a recorded layout's message name bit 7 adds.
func decPackName(decPack bool) string {
	if decPack {
		return " with numeric(p,s) slots"
	}
	return ""
}

// hostKindOK reports a recorded kind legal on class code: class on any class, a custom key or not
// comparable on varbytes only (host-types.md §8).
func hostKindOK(kind, code uint8) bool {
	return kind == hostKindClass || (kind == hostKindCustomKey || kind == hostKindNotComparable) && hostClassOfCode[code] == layoutVarbytes
}

// hostLayoutName renders a recorded layout for a message: the class name, bytes(n) with its width,
// and whether the type has its own GiST opclass.
func hostLayoutName(classCode, width uint8, gist bool, kind uint8) string {
	c := hostClassOfCode[classCode]
	name := layoutClasses[c].name
	if c == layoutBytes {
		name = fmt.Sprintf("bytes(%d)", width)
	}
	switch kind {
	case hostKindCustomKey:
		name += " with a custom key"
	case hostKindNotComparable:
		name += ", not comparable"
	}
	if gist {
		name += " with a GiST operator class"
	}
	return name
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
// but it has no routines, so the index cannot be used (§9). Copies keep the stored bounds intact.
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

// gistOpclassDeps collects a GiST index's host opclass dependencies (builtin-registration.md §7 step
// 7c): one per key column whose type keys its own opclass, in key order. nil for any other index, or
// a GiST index of none.
func gistOpclassDeps(columns []catColumn, def *indexDef) []hostOpclassDep {
	if def.Kind == indexGin {
		return ginOpclassDeps(columns, def)
	}
	if def.Kind != indexGist {
		return nil
	}
	var deps []hostOpclassDep
	for _, k := range def.Keys {
		ty := k.gistType(columns)
		if !ty.hostPath() || ty.Host.gistScalar() || ty.Host.entry == nil {
			continue
		}
		g := ty.Host.entry.gistNamed(k.GistName)
		if !g.usable() {
			continue
		}
		deps = append(deps, hostOpclassDep{Type: hostSig(ty.Host.entry), Opclass: g.name, ComponentID: g.componentID, Version: g.version})
	}
	return deps
}

// ginOpclassDeps is a GIN index's host opclass dependencies (builtin-registration.md §7 step 7e): one
// per key column of a host type that is not an array and registers a GIN opclass, in key order.
func ginOpclassDeps(columns []catColumn, def *indexDef) []hostOpclassDep {
	var deps []hostOpclassDep
	for _, k := range def.Keys {
		ci, ok := k.asColumn()
		if !ok {
			continue
		}
		ty := columns[ci].Type
		if !ty.hostPath() || ty.Array != nil || ty.Host.entry == nil || ty.Host.entry.unavailable != "" || ty.Host.entry.gin == nil {
			continue
		}
		g := ty.Host.entry.gin
		deps = append(deps, hostOpclassDep{Type: hostSig(ty.Host.entry), Opclass: g.name, ComponentID: g.componentID, Version: g.version})
	}
	return deps
}

// opclassDepsCurrent reports whether an index's recorded host opclasses are still the ones its key
// columns' types register (verifyOpclassDeps without the error).
func opclassDepsCurrent(columns []catColumn, def *indexDef) bool {
	return verifyOpclassDeps(&catTable{Columns: columns}, def) == nil
}

// verifyOpclassDeps checks a GiST index's recorded host opclasses against the ones its key columns'
// types now register (builtin-registration.md §7 step 7c): another name, component identity or
// version, or none, is XX002 — the read path skips the index, a write that maintains it is refused,
// and REINDEX re-records them. Nil for an index that records none.
func verifyOpclassDeps(table *catTable, def *indexDef) error {
	if len(def.OpclassDeps) == 0 {
		return nil
	}
	cur := gistOpclassDeps(table.Columns, def)
	for i, dep := range def.OpclassDeps {
		if i < len(cur) && cur[i].Type.equal(dep.Type) && cur[i].Opclass == dep.Opclass &&
			cur[i].ComponentID == dep.ComponentID && cur[i].Version == dep.Version {
			continue
		}
		return newError(CollationVersionMismatch, fmt.Sprintf("index %s depends on %s operator class %s of type %s "+
			"whose registered component/version no longer matches the file; the index is unusable until it is rebuilt",
			def.Name, map[indexKind]string{indexGist: "GiST", indexGin: "GIN"}[def.Kind], dep.Opclass, dep.Type.CanonicalName()))
	}
	return nil
}

// hasIndexOpclass checks an explicit name on a CREATE INDEX or EXCLUDE key (§7.3).
func hasIndexOpclass(kind indexKind, columns []catColumn, ci int, name string) bool {
	if kind == indexGin && ci >= 0 {
		// A host type's own GIN opclass (builtin-registration.md §7 step 7e).
		h := columns[ci].Type.Host
		return h != nil && columns[ci].Type.Array == nil && h.entry != nil && h.entry.gin != nil && h.entry.gin.name == name
	}
	if kind != indexGist || ci < 0 {
		return false
	}
	return hasGistOpclass(columns[ci].Type, name)
}

func hasGistOpclass(ty dataType, name string) bool {
	return ty.hostPath() && ty.Host.entry.gistNamed(name).usable()
}
