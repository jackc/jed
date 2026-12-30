package jed

// JSON document types (spec/design/json.md): `json` (validated, stored verbatim as text) and
// `jsonb` (parsed, canonicalized, stored as a compact tagged-node tree). Numbers are exact
// `Decimal` (PG `numeric`, never binary float — CLAUDE.md §8); strings are UTF-8 `text`; `jsonb`
// objects keep their keys in a canonical sorted order (length-then-bytewise) with duplicates
// resolved last-wins, so the in-memory tree and the on-disk bytes are a pure function of the value
// (no hashmap-iteration-order leak — §2.3).
//
// Hand-written per CLAUDE.md §5 (a recursive tree codec/comparator/parser is irreducibly
// per-language), cross-checked across cores by the conformance corpus + golden fixtures.

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// JSONNodeKind identifies the kind of a [JSONNode].
type JSONNodeKind int

// The JSON node kinds.
const (
	// JNull is JSON null. It is a value inside a jsonb document, distinct from a SQL NULL jsonb
	// value: 'null'::jsonb is a non-NULL Value whose node is JNull.
	JNull JSONNodeKind = iota
	// JBool is a JSON boolean, held in [JSONNode].B.
	JBool
	// JNumber is a JSON number, held exactly as a [Decimal] in [JSONNode].Num, never as a binary
	// float.
	JNumber
	// JString is a JSON string, held as decoded UTF-8 in [JSONNode].S.
	JString
	// JArray is a JSON array, with its elements in order in [JSONNode].Arr.
	JArray
	// JObject is a JSON object, with its members in [JSONNode].Obj.
	JObject
)

// JSONNode is one node of a parsed jsonb document. Kind selects which other field holds the
// node's content; the rest are zero.
//
// In a jsonb value, object members have unique keys (when the input repeats a key, the last
// occurrence wins) and are sorted with shorter keys first and keys of equal length in byte order.
// Two jsonb values built this way are equal exactly when their trees are.
type JSONNode struct {
	// Kind is the node's kind.
	Kind JSONNodeKind
	// B is the value of a JBool node.
	B bool
	// Num is the value of a JNumber node.
	Num Decimal
	// S is the value of a JString node.
	S string
	// Arr holds the elements of a JArray node.
	Arr []JSONNode
	// Obj holds the members of a JObject node.
	Obj []JSONMember
}

// JSONMember is one member of a JSON object.
type JSONMember struct {
	// Key is the member's key.
	Key string
	// Val is the member's value.
	Val JSONNode
}

// jsonTypeRank is the PG jsonb type-rank discriminator (spec/design/json.md §5): the outermost
// ordering key. Object > Array > Boolean > Number > String > Null.
func jsonTypeRank(n *JSONNode) int {
	switch n.Kind {
	case JNull:
		return 0
	case JString:
		return 1
	case JNumber:
		return 2
	case JBool:
		return 3
	case JArray:
		return 4
	default: // JObject
		return 5
	}
}

// cmp is the PG jsonb total btree order (spec/design/json.md §5) of two WHOLE documents. A definite
// ordering (no SQL NULLs inside a document), driving both `<` and `ORDER BY` from one comparator so
// they agree by construction. It is cmpNested plus PostgreSQL's one root-level quirk: a top-level
// scalar is stored as a one-element "raw scalar" pseudo-array, and compareJsonbContainers checks
// the element count AFTER the raw-scalar flag, so a scalar sorts after the empty array and before
// every non-empty array (`[]` < null < "a" < 1 < true < [1] < {}). Inside a container the ordinary
// type rank applies (`[null]` < `[[]]`).
func (n *JSONNode) cmp(other *JSONNode) int {
	ns, os := jsonIsScalar(n), jsonIsScalar(other)
	if ns && other.Kind == JArray {
		if len(other.Arr) == 0 {
			return 1
		}
		return -1
	}
	if os && n.Kind == JArray {
		if len(n.Arr) == 0 {
			return -1
		}
		return 1
	}
	return n.cmpNested(other)
}

// jsonIsScalar reports whether a node is a JSON scalar (null, boolean, number, string).
func jsonIsScalar(n *JSONNode) bool { return n.Kind != JArray && n.Kind != JObject }

// cmpNested is the PG jsonb order of two nodes BELOW the document root (json.md §5). Type rank
// first; within a type: booleans false<true, numbers by Decimal value, strings by collation-`C`
// UTF-8 byte order, arrays/objects by element/member COUNT first (PG compares container length
// before contents) then element-wise — an object's members pairwise in stored canonical key order,
// each key compared BYTEWISE (PG compares the key strings under the collation, not length-first).
func (n *JSONNode) cmpNested(other *JSONNode) int {
	ra, rb := jsonTypeRank(n), jsonTypeRank(other)
	if ra != rb {
		return cmpInt(ra, rb)
	}
	switch n.Kind {
	case JNull:
		return 0
	case JBool:
		// false < true.
		return cmpInt(boolRank(n.B), boolRank(other.B))
	case JNumber:
		return n.Num.Cmp(other.Num)
	case JString:
		return strings.Compare(n.S, other.S)
	case JArray:
		if c := cmpInt(len(n.Arr), len(other.Arr)); c != 0 {
			return c
		}
		for i := range n.Arr {
			if c := n.Arr[i].cmpNested(&other.Arr[i]); c != 0 {
				return c
			}
		}
		return 0
	default: // JObject
		if c := cmpInt(len(n.Obj), len(other.Obj)); c != 0 {
			return c
		}
		// Members are in canonical (length-first) key order in both; compare keys BYTEWISE then
		// values, pairwise. The storage order and the key comparison deliberately differ, as in
		// PostgreSQL: `{"b":1}` > `{"aa":1}` because "aa" < "b" bytewise (json.md §5).
		for i := range n.Obj {
			if c := strings.Compare(n.Obj[i].Key, other.Obj[i].Key); c != 0 {
				return c
			}
			if c := n.Obj[i].Val.cmpNested(&other.Obj[i].Val); c != 0 {
				return c
			}
		}
		return 0
	}
}

// writeJsonbDistinctKey appends a collision-free STRUCTURAL key of a jsonb node to a DISTINCT /
// GROUP BY / set-operation row key (exec_emit.go distinctRowKey): two nodes produce the same key iff
// Cmp == 0. A number keys on its value-canonical decimal string, exactly as a `decimal` column does
// (spec/design/decimal.md §5), so `1`, `1.0`, `1.00` and `1e0` share one bucket — the canonical
// render (jsonbOut) preserves scale and would split them. Strings are length-prefixed; containers
// frame their count and recurse; keys are length-prefixed in canonical order (json.md §2.3).
func writeJsonbDistinctKey(b *strings.Builder, n *JSONNode) {
	switch n.Kind {
	case JNull:
		b.WriteByte('n')
	case JBool:
		if n.B {
			b.WriteByte('t')
		} else {
			b.WriteByte('f')
		}
	case JNumber:
		b.WriteByte('d')
		b.WriteString(n.Num.canonicalString())
		b.WriteByte(';')
	case JString:
		b.WriteByte('s')
		b.WriteString(strconv.Itoa(len(n.S)))
		b.WriteByte(':')
		b.WriteString(n.S)
	case JArray:
		b.WriteByte('a')
		b.WriteString(strconv.Itoa(len(n.Arr)))
		b.WriteByte(':')
		for i := range n.Arr {
			writeJsonbDistinctKey(b, &n.Arr[i])
		}
	default: // JObject
		b.WriteByte('o')
		b.WriteString(strconv.Itoa(len(n.Obj)))
		b.WriteByte(':')
		for i := range n.Obj {
			b.WriteString(strconv.Itoa(len(n.Obj[i].Key)))
			b.WriteByte(':')
			b.WriteString(n.Obj[i].Key)
			writeJsonbDistinctKey(b, &n.Obj[i].Val)
		}
	}
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// jsonKeyCmp is the canonical object-key STORAGE order (spec/design/json.md §2.3): shorter key
// first, ties broken bytewise — PostgreSQL's jsonb key order. The canonicalizer sorts by this; the
// comparator walks members in this order but compares the keys themselves bytewise (§5).
func jsonKeyCmp(a, b string) int {
	if c := cmpInt(len(a), len(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

// jsonbValueEqual reports whether two jsonb nodes are value-equal (Cmp == 0). Because the canonical
// form makes structural equality the value equality (§5), this drives `=` (always definite — no SQL
// NULLs inside a document, PG btree not 3VL).
func jsonbValueEqual(a, b *JSONNode) bool { return a.cmp(b) == 0 }

// ---------------------------------------------------------------------------------------------
// Parsing (RFC 8259). `jsonbIn` canonicalizes; `validateJSON` validates and the caller stores
// verbatim.
// ---------------------------------------------------------------------------------------------

// maxJSONDepth is the maximum nesting depth of a `json`/`jsonb` document (spec/design/json.md §6.4):
// the largest number of containers (arrays/objects) on any root-to-leaf path — a scalar is depth 0,
// `[]` depth 1. Every producer (the text parser, the constructors, the on-disk decoder) enforces it,
// so every recursive walk over a node (compare, render, codec) is bounded by it. A fixed, cross-core
// constant sized for the weakest core's native stack; also bounds jsonpath nesting.
const maxJSONDepth = 256

// jsonTooDeep is `54001` statement_too_complex — a document (or constructor result) deeper than
// maxJSONDepth (spec/design/json.md §6.4).
func jsonTooDeep() error {
	return newError(StatementTooComplex,
		"json nesting depth exceeds the maximum of "+strconv.Itoa(maxJSONDepth))
}

// checkJSONDepth enforces maxJSONDepth on a constructed `jsonb` node — the constructor gate
// (json.md §6.4): an operation that nests existing values inside a new container checks its result.
// The walk stops one level past the limit, so it never recurses deeper than maxJSONDepth + 1.
func checkJSONDepth(node *JSONNode) error {
	if jsonExceedsDepth(node, maxJSONDepth) {
		return jsonTooDeep()
	}
	return nil
}

// jsonExceedsDepth reports whether node nests more than budget containers deep.
func jsonExceedsDepth(node *JSONNode, budget int) bool {
	switch node.Kind {
	case JArray:
		if budget == 0 {
			return true
		}
		for i := range node.Arr {
			if jsonExceedsDepth(&node.Arr[i], budget-1) {
				return true
			}
		}
	case JObject:
		if budget == 0 {
			return true
		}
		for i := range node.Obj {
			if jsonExceedsDepth(&node.Obj[i].Val, budget-1) {
				return true
			}
		}
	}
	return false
}

// checkJSONTextDepth enforces maxJSONDepth on a constructed textual `json` value (json.md §6.4) —
// a NON-recursive bracket scan of well-formed JSON text (brackets inside strings are skipped).
func checkJSONTextDepth(text string) error {
	depth := 0
	inString, escaped := false, false
	for i := 0; i < len(text); i++ {
		b := text[i]
		if inString {
			if escaped {
				escaped = false
			} else if b == '\\' {
				escaped = true
			} else if b == '"' {
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '[', '{':
			depth++
			if depth > maxJSONDepth {
				return jsonTooDeep()
			}
		case ']', '}':
			if depth > 0 {
				depth--
			}
		}
	}
	return nil
}

// jsonMalformed is malformed json / jsonb input: 22P02 `invalid input syntax for type json` with
// PostgreSQL's json_errdetail sentence as the Detail (spec/design/error-fields.md §9.9.3).
func jsonMalformed(detail string) error {
	return jsonEscapeSyntaxError("json", detail)
}

// jsonEscapeSyntaxError is PostgreSQL's 22P02 `invalid input syntax for type {typeName}` carrying one
// of its json_errdetail / jsonpath-scanner sentences as the Detail (error-fields.md §9.2) — the
// `\u`-escape family, whose text jed matches byte-for-byte.
func jsonEscapeSyntaxError(typeName, detail string) error {
	return newError(InvalidTextRepresentation, "invalid input syntax for type "+typeName).withDetail(detail)
}

// jsonEscapeFormatError is a `\u` escape not followed by four hex digits (PG
// JSON_UNICODE_ESCAPE_FORMAT).
func jsonEscapeFormatError() error {
	return jsonEscapeSyntaxError("json", `"\u" must be followed by four hexadecimal digits.`)
}

// jsonHighSurrogateDetail is the Detail of a high surrogate followed by another high surrogate (PG
// JSON_UNICODE_HIGH_SURROGATE, and the jsonpath scanner's same sentence).
const jsonHighSurrogateDetail = "Unicode high surrogate must not follow a high surrogate."

// jsonLowSurrogateDetail is the Detail of a low surrogate without a preceding high one, or a high
// surrogate not followed by a low one (PG JSON_UNICODE_LOW_SURROGATE, and the jsonpath scanner's).
const jsonLowSurrogateDetail = "Unicode low surrogate must follow a high surrogate."

// jsonUnicodeZeroError is 22P05 for a decoded `\u0000` (PG JSON_UNICODE_CODE_POINT_ZERO; the jsonpath
// scanner raises the same): text cannot hold the NUL character (json.md §6.2).
func jsonUnicodeZeroError() error {
	return newError(UntranslatableCharacter, "unsupported Unicode escape sequence").
		withDetail(`\u0000 cannot be converted to text.`)
}

// jsonbIn parses + canonicalizes JSON text into a jsonb node tree (`jsonb_in` — spec/design/json.md
// §6.2): numbers → Decimal, object keys deduped last-wins then sorted length-then-bytewise.
// Malformed input → 22P02; a `\u0000` escape → 22P05.
func jsonbIn(input string) (JSONNode, error) {
	p := &jsonParser{buf: []byte(input), canonicalize: true, needEscapes: true}
	return p.parseDocument()
}

// validateJSON validates JSON text well-formedness (`json_in` — spec/design/json.md §4); the caller
// stores the original bytes verbatim. Malformed input → 22P02. Like PostgreSQL's json_in this only
// lexes: a `\u` escape must have four hex digits, but `\u0000` and an unpaired surrogate are accepted
// (they fail later, in a function that de-escapes the string — json.md §4.2).
func validateJSON(input string) error {
	p := &jsonParser{buf: []byte(input)}
	_, err := p.parseDocument()
	return err
}

// parsePreservingJSON parses JSON text into a node tree WITHOUT canonicalizing (object key order +
// duplicates preserved) — the on-demand structural parse a `json` operator needs
// (spec/design/json.md §4). Strings are de-escaped, so a `\u0000` (22P05) or an unpaired surrogate
// (22P02) anywhere in the document raises (PG's need_escapes parse, json.md §4.2).
func parsePreservingJSON(input string) (JSONNode, error) {
	p := &jsonParser{buf: []byte(input), needEscapes: true}
	return p.parseDocument()
}

// parseShapeJSON is the node SHAPE of JSON text, for a consumer that never reads string contents
// (json_typeof, json_array_length, IS JSON without UNIQUE KEYS — PG lexes these without
// need_escapes): every string (member names included) is left EMPTY, and `\u` escapes are only
// lexed, never decoded or checked (json.md §4.2).
func parseShapeJSON(input string) (JSONNode, error) {
	p := &jsonParser{buf: []byte(input)}
	return p.parseDocument()
}

// parsePreservingJSONUnlessRoot is the node tree of a `json` argument to a de-escaping function that
// raises a kind error on a root container of the wrong kind (wrongRoot is '[' or '{'). PostgreSQL
// raises that error at the root's opening bracket, before lexing anything inside it, so such a root
// is returned as its parseShapeJSON (the caller raises the kind error and reads no string); any other
// root is parsePreservingJSON'd, its escapes checked first (json.md §4.2).
func parsePreservingJSONUnlessRoot(input string, wrongRoot byte) (JSONNode, error) {
	if start := skipJSONWS(input, 0); start < len(input) && input[start] == wrongRoot {
		return parseShapeJSON(input)
	}
	return parsePreservingJSON(input)
}

// checkJSONEscapes checks the escapes of every string token of well-formed JSON text the way a
// de-escaping parse would (PG lexes a `json` argument with need_escapes for every function that reads
// string contents): the first `\u0000` (22P05) or unpaired surrogate (22P02) in document order raises
// (json.md §4.2).
func checkJSONEscapes(text string) error {
	// Only a `\u` escape can fail the check, so a document without one skips the scan.
	if !strings.Contains(text, `\u`) {
		return nil
	}
	p := &jsonParser{buf: []byte(text), needEscapes: true}
	pos := 0
	for pos < len(text) {
		if text[pos] == '"' {
			p.pos = pos
			if _, err := p.parseString(); err != nil {
				return err
			}
			pos = p.pos
		} else {
			pos++
		}
	}
	return nil
}

// jsonTokKind is one token of PostgreSQL's JSON lexer (src/common/jsonapi.c JsonTokenType).
type jsonTokKind int

const (
	jtEnd jsonTokKind = iota
	jtObjStart
	jtObjEnd
	jtArrStart
	jtArrEnd
	jtComma
	jtColon
	jtString
	jtNumber
	jtTrue
	jtFalse
	jtNull
)

// jsonParser is PostgreSQL's recursive-descent JSON parser (pg_parse_json) over its lexer: the
// current token is lexed when the previous one is consumed, and a syntax error names the current
// token (spec/design/error-fields.md §9.9.3).
type jsonParser struct {
	buf []byte
	pos int
	// The current token: its kind, its byte span, and (for a string) its decoded content.
	tok      jsonTokKind
	tokStart int
	tokEnd   int
	tokStr   string
	// canonicalize: when true (jsonb), objects dedup last-wins and sort keys; when false (json
	// validation / on-demand parse), members are kept in input order with duplicates.
	canonicalize bool
	// needEscapes is PostgreSQL's need_escapes (json.md §4.2): when true, strings are de-escaped —
	// surrogate pairs combined, and `\u0000` (22P05) or an unpaired surrogate (22P02) rejected; when
	// false (json_in, parseShapeJSON), escapes are only lexed and strings are left empty.
	needEscapes bool
	// depth is the current container nesting depth (spec/design/json.md §6.4): entering the
	// maxJSONDepth+1-th `[`/`{` aborts 54001 before parsing anything inside it.
	depth int
}

// descend enters one container level, enforcing maxJSONDepth (json.md §6.4).
func (p *jsonParser) descend() error {
	p.depth++
	if p.depth > maxJSONDepth {
		return jsonTooDeep()
	}
	return nil
}

// jsonInvalidToken is PostgreSQL's JSON_INVALID_TOKEN: `Token "{text}" is invalid.`
func jsonInvalidToken(text []byte) error {
	return jsonMalformed(`Token "` + string(text) + `" is invalid.`)
}

// expected is PostgreSQL's report_parse_error: at the end of input `The input string ended
// unexpectedly.`, else the context's sentence naming the current token (format has one %s).
func (p *jsonParser) expected(format string) error {
	if p.tok == jtEnd {
		return jsonMalformed("The input string ended unexpectedly.")
	}
	return jsonMalformed(fmt.Sprintf(format, p.buf[p.tokStart:p.tokEnd]))
}

// isJSONAlnum is PostgreSQL's JSON_ALPHANUMERIC_CHAR: an ASCII letter or digit, `_`, or any
// non-ASCII byte.
func isJSONAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c >= 0x80
}

// lex reads the next token from p.pos (PostgreSQL's json_lex) into the current token.
func (p *jsonParser) lex() error {
	p.skipWS()
	s := p.pos
	p.tokStart = s
	p.tokStr = ""
	if s >= len(p.buf) {
		p.tok, p.tokEnd = jtEnd, s
		return nil
	}
	single := func(k jsonTokKind) error {
		p.tok, p.tokEnd = k, s+1
		p.pos = s + 1
		return nil
	}
	switch c := p.buf[s]; {
	case c == '{':
		return single(jtObjStart)
	case c == '}':
		return single(jtObjEnd)
	case c == '[':
		return single(jtArrStart)
	case c == ']':
		return single(jtArrEnd)
	case c == ',':
		return single(jtComma)
	case c == ':':
		return single(jtColon)
	case c == '"':
		str, err := p.parseString()
		if err != nil {
			return err
		}
		p.tok, p.tokEnd, p.tokStr = jtString, p.pos, str
		return nil
	case c == '-' || (c >= '0' && c <= '9'):
		return p.lexNumber()
	}
	e := s
	for e < len(p.buf) && isJSONAlnum(p.buf[e]) {
		e++
	}
	if e == s {
		return jsonInvalidToken(p.buf[s : s+1])
	}
	switch string(p.buf[s:e]) {
	case "true":
		p.tok = jtTrue
	case "false":
		p.tok = jtFalse
	case "null":
		p.tok = jtNull
	default:
		return jsonInvalidToken(p.buf[s:e])
	}
	p.tokEnd = e
	p.pos = e
	return nil
}

// lexNumber lexes a number token at p.pos (PostgreSQL's json_lex_number): `-`? then `0` or `1-9`
// digits, then optionally `.` digits, then optionally `e`/`E`, a sign, and digits. A missing digit
// sequence, or letters/digits/`_`/non-ASCII bytes following, make the whole run an invalid token.
func (p *jsonParser) lexNumber() error {
	b := p.buf
	start := p.pos
	s := start
	bad := false
	if b[s] == '-' {
		s++
	}
	switch {
	case s < len(b) && b[s] == '0':
		s++
	case s < len(b) && b[s] >= '1' && b[s] <= '9':
		for s < len(b) && b[s] >= '0' && b[s] <= '9' {
			s++
		}
	default:
		bad = true
	}
	if s < len(b) && b[s] == '.' {
		s++
		if s == len(b) || b[s] < '0' || b[s] > '9' {
			bad = true
		} else {
			for s < len(b) && b[s] >= '0' && b[s] <= '9' {
				s++
			}
		}
	}
	if s < len(b) && (b[s] == 'e' || b[s] == 'E') {
		s++
		if s < len(b) && (b[s] == '+' || b[s] == '-') {
			s++
		}
		if s == len(b) || b[s] < '0' || b[s] > '9' {
			bad = true
		} else {
			for s < len(b) && b[s] >= '0' && b[s] <= '9' {
				s++
			}
		}
	}
	for s < len(b) && isJSONAlnum(b[s]) {
		s++
		bad = true
	}
	if bad {
		return jsonInvalidToken(b[start:s])
	}
	p.tok, p.tokEnd, p.pos = jtNumber, s, s
	return nil
}

// parseDocument parses a full JSON document: one value, then the end of input.
func (p *jsonParser) parseDocument() (JSONNode, error) {
	if err := p.lex(); err != nil {
		return JSONNode{}, err
	}
	node, err := p.parseValue()
	if err != nil {
		return JSONNode{}, err
	}
	if p.tok != jtEnd {
		return JSONNode{}, p.expected(`Expected end of input, but found "%s".`)
	}
	return node, nil
}

func (p *jsonParser) skipWS() {
	for p.pos < len(p.buf) {
		switch p.buf[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

// parseValue parses the value the current token starts: an object, an array, or a scalar.
func (p *jsonParser) parseValue() (JSONNode, error) {
	switch p.tok {
	case jtObjStart:
		if err := p.descend(); err != nil {
			return JSONNode{}, err
		}
		node, err := p.parseObject()
		p.depth--
		return node, err
	case jtArrStart:
		if err := p.descend(); err != nil {
			return JSONNode{}, err
		}
		node, err := p.parseArray()
		p.depth--
		return node, err
	default:
		return p.parseScalar()
	}
}

// parseScalar is PostgreSQL's parse_scalar: a string, number, or keyword, consumed (the next token
// lexed) before a number is converted.
func (p *jsonParser) parseScalar() (JSONNode, error) {
	var node JSONNode
	var numText []byte
	switch p.tok {
	case jtString:
		node = JSONNode{Kind: JString, S: p.tokStr}
	case jtTrue:
		node = JSONNode{Kind: JBool, B: true}
	case jtFalse:
		node = JSONNode{Kind: JBool, B: false}
	case jtNull:
		node = JSONNode{Kind: JNull}
	case jtNumber:
		numText = p.buf[p.tokStart:p.tokEnd]
	default:
		return JSONNode{}, p.expected(`Expected JSON value, but found "%s".`)
	}
	if err := p.lex(); err != nil {
		return JSONNode{}, err
	}
	if numText != nil {
		return jsonNumberNode(numText)
	}
	return node, nil
}

// parseObject is PostgreSQL's parse_object; the current token is `{`.
func (p *jsonParser) parseObject() (JSONNode, error) {
	if err := p.lex(); err != nil {
		return JSONNode{}, err
	}
	var members []JSONMember
	switch p.tok {
	case jtString:
		for {
			m, err := p.parseObjectField()
			if err != nil {
				return JSONNode{}, err
			}
			members = append(members, m)
			if p.tok != jtComma {
				break
			}
			if err := p.lex(); err != nil {
				return JSONNode{}, err
			}
		}
	case jtObjEnd:
	default:
		return JSONNode{}, p.expected(`Expected string or "}", but found "%s".`)
	}
	if p.tok != jtObjEnd {
		return JSONNode{}, p.expected(`Expected "," or "}", but found "%s".`)
	}
	if err := p.lex(); err != nil {
		return JSONNode{}, err
	}
	if p.canonicalize {
		members = canonicalizeObject(members)
	}
	return JSONNode{Kind: JObject, Obj: members}, nil
}

// parseObjectField is PostgreSQL's parse_object_field: a string key, `:`, and a value.
func (p *jsonParser) parseObjectField() (JSONMember, error) {
	if p.tok != jtString {
		return JSONMember{}, p.expected(`Expected string, but found "%s".`)
	}
	key := p.tokStr
	if err := p.lex(); err != nil {
		return JSONMember{}, err
	}
	if p.tok != jtColon {
		return JSONMember{}, p.expected(`Expected ":", but found "%s".`)
	}
	if err := p.lex(); err != nil {
		return JSONMember{}, err
	}
	val, err := p.parseValue()
	if err != nil {
		return JSONMember{}, err
	}
	return JSONMember{Key: key, Val: val}, nil
}

// parseArray is PostgreSQL's parse_array; the current token is `[`.
func (p *jsonParser) parseArray() (JSONNode, error) {
	if err := p.lex(); err != nil {
		return JSONNode{}, err
	}
	var elems []JSONNode
	if p.tok != jtArrEnd {
		for {
			val, err := p.parseValue()
			if err != nil {
				return JSONNode{}, err
			}
			elems = append(elems, val)
			if p.tok != jtComma {
				break
			}
			if err := p.lex(); err != nil {
				return JSONNode{}, err
			}
		}
	}
	if p.tok != jtArrEnd {
		return JSONNode{}, p.expected(`Expected "," or "]", but found "%s".`)
	}
	if err := p.lex(); err != nil {
		return JSONNode{}, err
	}
	return JSONNode{Kind: JArray, Arr: elems}, nil
}

// parseString lexes a JSON string token (the leading `"` is at p.pos), leaving p.pos past its
// closing quote — a port of PostgreSQL's json_lex_string (src/common/jsonapi.c). RFC 8259:
// `\" \\ \/ \b \f \n \r \t` and `\uXXXX`; unescaped control characters (< 0x20) are rejected. The end
// of input inside it is an invalid token running to the end. With needEscapes the content is
// decoded: a high surrogate must be followed directly by a `\u` low surrogate (the pair combines),
// anything else after it — and a low surrogate without one — is 22P02 with PG's Detail, and a decoded
// `\u0000` is 22P05. Without it the content is not built (an empty string is returned).
func (p *jsonParser) parseString() (string, error) {
	start := p.pos
	p.pos++ // consume opening '"'
	var out strings.Builder
	// hiSurrogate is a pending high surrogate awaiting its low half (PG's hi_surrogate); -1 = none.
	hiSurrogate := -1
	for {
		c, ok := p.peek()
		if !ok {
			return "", jsonInvalidToken(p.buf[start:])
		}
		switch {
		case c == '"':
			if hiSurrogate != -1 {
				return "", jsonMalformed(jsonLowSurrogateDetail)
			}
			p.pos++
			return out.String(), nil
		case c == '\\':
			p.pos++
			e, ok := p.peek()
			if !ok {
				return "", jsonInvalidToken(p.buf[start:])
			}
			if e == 'u' {
				p.pos++
				ch, err := p.parseHex4(start)
				if err != nil {
					return "", err
				}
				if !p.needEscapes {
					continue
				}
				if ch >= 0xD800 && ch <= 0xDBFF {
					if hiSurrogate != -1 {
						return "", jsonMalformed(jsonHighSurrogateDetail)
					}
					hiSurrogate = ch
					continue
				} else if ch >= 0xDC00 && ch <= 0xDFFF {
					if hiSurrogate == -1 {
						return "", jsonMalformed(jsonLowSurrogateDetail)
					}
					ch = 0x10000 + (((hiSurrogate - 0xD800) << 10) | (ch - 0xDC00))
					hiSurrogate = -1
				}
				if hiSurrogate != -1 {
					return "", jsonMalformed(jsonLowSurrogateDetail)
				}
				if ch == 0 {
					return "", jsonUnicodeZeroError()
				}
				out.WriteRune(rune(ch))
				continue // parseHex4 already advanced pos past the 4 digits
			}
			if p.needEscapes && hiSurrogate != -1 {
				return "", jsonMalformed(jsonLowSurrogateDetail)
			}
			var decoded byte
			switch e {
			case '"', '\\', '/':
				decoded = e
			case 'b':
				decoded = '\b'
			case 'f':
				decoded = '\f'
			case 'n':
				decoded = '\n'
			case 'r':
				decoded = '\r'
			case 't':
				decoded = '\t'
			default:
				// The escaped character, whole (a multibyte one included).
				end := p.pos + utf8Len(e)
				if end > len(p.buf) {
					end = len(p.buf)
				}
				return "", jsonMalformed(`Escape sequence "\` + string(p.buf[p.pos:end]) + `" is invalid.`)
			}
			if p.needEscapes {
				out.WriteByte(decoded)
			}
			p.pos++
		case hiSurrogate != -1:
			return "", jsonMalformed(jsonLowSurrogateDetail)
		case c <= 0x1F:
			return "", jsonMalformed(fmt.Sprintf("Character with value 0x%02x must be escaped.", c))
		default:
			if p.needEscapes {
				out.WriteByte(c)
			}
			p.pos++
		}
	}
}

// parseHex4 reads exactly four hex digits as a code-unit (the cursor is just past `\u`). A non-hex
// digit is PG's JSON_UNICODE_ESCAPE_FORMAT (22P02 with its Detail); running out of input first is an
// invalid token from the string's opening quote (at start) to the end.
func (p *jsonParser) parseHex4(start int) (int, error) {
	v := 0
	for i := 0; i < 4; i++ {
		if p.pos+i >= len(p.buf) {
			return 0, jsonInvalidToken(p.buf[start:])
		}
		d := p.buf[p.pos+i]
		var nib int
		switch {
		case d >= '0' && d <= '9':
			nib = int(d - '0')
		case d >= 'a' && d <= 'f':
			nib = int(d-'a') + 10
		case d >= 'A' && d <= 'F':
			nib = int(d-'A') + 10
		default:
			return 0, jsonEscapeFormatError()
		}
		v = (v << 4) | nib
	}
	p.pos += 4
	return v, nil
}

// peek returns the current byte and ok (false at end of input).
func (p *jsonParser) peek() (byte, bool) {
	if p.pos < len(p.buf) {
		return p.buf[p.pos], true
	}
	return 0, false
}

// jsonNumberNode converts a lexed JSON number token (RFC 8259 grammar, already validated by
// lexNumber) into an exact Decimal, via the shared decimal-from-parts path so a jsonb number reads
// identically to a numeric literal (`1e2` → `100`, `1.50` keeps scale 2). An out-of-cap magnitude →
// 22003.
func jsonNumberNode(text []byte) (JSONNode, error) {
	i := 0
	neg := false
	if text[0] == '-' {
		neg = true
		i++
	}
	is := i
	for i < len(text) && text[i] >= '0' && text[i] <= '9' {
		i++
	}
	intPart := string(text[is:i])
	frac := ""
	if i < len(text) && text[i] == '.' {
		i++
		fs := i
		for i < len(text) && text[i] >= '0' && text[i] <= '9' {
			i++
		}
		frac = string(text[fs:i])
	}
	hasExp := false
	var exp int64
	if i < len(text) && (text[i] == 'e' || text[i] == 'E') {
		i++
		var esign int64 = 1
		if text[i] == '-' {
			esign = -1
			i++
		} else if text[i] == '+' {
			i++
		}
		var mag int64
		for ; i < len(text); i++ {
			// Clamp to the decimal exponent limit while scanning (decimal.go expLimit); an
			// exponent this large already drives the value past the caps → 22003.
			mag = saturatingClamp(mag*10+int64(text[i]-'0'), expLimit)
		}
		hasExp = true
		exp = esign * mag
	}
	digits, scale := decimalFromParts(intPart, frac, hasExp, exp)
	d, err := decimalFromDigitsScale(neg, digits, scale).checkCap()
	if err != nil {
		return JSONNode{}, err
	}
	return JSONNode{Kind: JNumber, Num: d}, nil
}

// saturatingClamp clamps v to [0, limit] (the exponent magnitude scan keeps the accumulation bounded
// and inside i64; an exponent past the caps still traps 22003 via CheckCap).
func saturatingClamp(v, limit int64) int64 {
	if v < 0 || v > limit {
		return limit
	}
	return v
}

// utf8Len is the UTF-8 lead-byte length (1..4). A continuation/invalid lead byte returns 1 so the
// copy path's decode check rejects it.
func utf8Len(lead byte) int {
	switch {
	case lead < 0x80:
		return 1
	case lead>>5 == 0b110:
		return 2
	case lead>>4 == 0b1110:
		return 3
	case lead>>3 == 0b11110:
		return 4
	default:
		return 1
	}
}

// canonicalizeObject canonicalizes object members (spec/design/json.md §2.3): drop duplicate keys
// keeping the LAST occurrence (PG jsonb last-wins), then sort the survivors length-then-bytewise.
// Done before sorting so the stored object has unique keys in canonical order — a pure function of
// input.
func canonicalizeObject(members []JSONMember) []JSONMember {
	// The sort is stable, so occurrences of one key stay in input order and the last of each run is
	// the last-wins survivor. Sorting first keeps this O(n log n) in the member count, which a caller
	// (an aggregate, a cast of long text) can make arbitrarily large.
	sorted := append([]JSONMember(nil), members...)
	slices.SortStableFunc(sorted, func(a, b JSONMember) int { return jsonKeyCmp(a.Key, b.Key) })
	out := make([]JSONMember, 0, len(sorted))
	for _, m := range sorted {
		if n := len(out); n > 0 && out[n-1].Key == m.Key {
			out[n-1] = m
		} else {
			out = append(out, m)
		}
	}
	return out
}

// makeObject builds a canonical `jsonb` object node from (key, value) members — last-wins dedup then
// the canonical key sort (json.md §2.3). The constructor for jsonb_build_object (the Rust json::make_object).
func makeObject(members []JSONMember) JSONNode {
	return JSONNode{Kind: JObject, Obj: canonicalizeObject(members)}
}

// hasDuplicateKeys detects a duplicate object key anywhere in the tree — for `IS JSON WITH UNIQUE
// KEYS` (json-sql-functions.md §5). The node must be parsed with parsePreservingJSON (which keeps
// duplicate keys); this walks every object (and recurses into member values and array elements).
func hasDuplicateKeys(node *JSONNode) bool {
	switch node.Kind {
	case JObject:
		// Membership only: the set is never iterated, so no map order leaks.
		seen := make(map[string]struct{}, len(node.Obj))
		for i := range node.Obj {
			if _, dup := seen[node.Obj[i].Key]; dup {
				return true
			}
			seen[node.Obj[i].Key] = struct{}{}
		}
		for i := range node.Obj {
			if hasDuplicateKeys(&node.Obj[i].Val) {
				return true
			}
		}
		return false
	case JArray:
		for i := range node.Arr {
			if hasDuplicateKeys(&node.Arr[i]) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// jsonPredKindMatches reports whether a parsed JSON node matches an `IS JSON [kind]` predicate's
// kind (json-sql-functions.md §5).
func jsonPredKindMatches(node *JSONNode, kind jsonPredicateKind) bool {
	switch kind {
	case jPKScalar:
		return node.Kind != JObject && node.Kind != JArray
	case jPKArray:
		return node.Kind == JArray
	case jPKObject:
		return node.Kind == JObject
	default: // JPKValue
		return true
	}
}

// ---------------------------------------------------------------------------------------------
// Output (`jsonbOut` — the canonical PG render). `json_out` is the stored verbatim text.
// ---------------------------------------------------------------------------------------------

// jsonbOut renders a jsonb node to the canonical PG text (spec/design/json.md §6.2): one space after
// each `:` and `,`, keys in canonical order, numbers via the Decimal renderer (scale preserved),
// strings JSON-escaped, `true`/`false`/`null` lowercase.
func jsonbOut(node *JSONNode) string {
	var b strings.Builder
	writeJSONNode(node, &b)
	return b.String()
}

func writeJSONNode(node *JSONNode, out *strings.Builder) {
	switch node.Kind {
	case JNull:
		out.WriteString("null")
	case JBool:
		if node.B {
			out.WriteString("true")
		} else {
			out.WriteString("false")
		}
	case JNumber:
		out.WriteString(node.Num.String())
	case JString:
		writeJSONString(node.S, out)
	case JArray:
		out.WriteByte('[')
		for i := range node.Arr {
			if i > 0 {
				out.WriteString(", ")
			}
			writeJSONNode(&node.Arr[i], out)
		}
		out.WriteByte(']')
	default: // JObject
		out.WriteByte('{')
		for i := range node.Obj {
			if i > 0 {
				out.WriteString(", ")
			}
			writeJSONString(node.Obj[i].Key, out)
			out.WriteString(": ")
			writeJSONNode(&node.Obj[i].Val, out)
		}
		out.WriteByte('}')
	}
}

// jsonCompactOut renders a node tree to COMPACT JSON text — no space after `:` or `,` — the form
// PG's `json` processing functions (`json_strip_nulls`, `to_json`, the json builders) emit (a `json`
// value's output style, distinct from `jsonb`'s spaced canonical form). Members render in their node
// order (the caller controls canonicalization; a `json`-on-demand parse keeps input order).
func jsonCompactOut(node *JSONNode) string {
	var b strings.Builder
	writeCompactJSON(node, &b)
	return b.String()
}

func writeCompactJSON(node *JSONNode, out *strings.Builder) {
	switch node.Kind {
	case JNull:
		out.WriteString("null")
	case JBool:
		if node.B {
			out.WriteString("true")
		} else {
			out.WriteString("false")
		}
	case JNumber:
		out.WriteString(node.Num.String())
	case JString:
		writeJSONString(node.S, out)
	case JArray:
		out.WriteByte('[')
		for i := range node.Arr {
			if i > 0 {
				out.WriteByte(',')
			}
			writeCompactJSON(&node.Arr[i], out)
		}
		out.WriteByte(']')
	default: // JObject
		out.WriteByte('{')
		for i := range node.Obj {
			if i > 0 {
				out.WriteByte(',')
			}
			writeJSONString(node.Obj[i].Key, out)
			out.WriteByte(':')
			writeCompactJSON(&node.Obj[i].Val, out)
		}
		out.WriteByte('}')
	}
}

// writeJSONString JSON-escapes a string the way PG escape_json does: quote, escape `"` and `\`, the
// short escapes for `\b \f \n \r \t`, other control chars (< 0x20) as `\u00XX`; `/` is NOT escaped
// and non-ASCII is emitted as raw UTF-8. Iterates by code point (the escape decision is per-rune)
// while sorting/comparison stays bytewise.
func writeJSONString(s string, out *strings.Builder) {
	out.WriteByte('"')
	for _, ch := range s {
		switch ch {
		case '"':
			out.WriteString("\\\"")
		case '\\':
			out.WriteString("\\\\")
		case '\b':
			out.WriteString("\\b")
		case '\f':
			out.WriteString("\\f")
		case '\n':
			out.WriteString("\\n")
		case '\r':
			out.WriteString("\\r")
		case '\t':
			out.WriteString("\\t")
		default:
			if ch < 0x20 {
				out.WriteString("\\u")
				h := strconv.FormatInt(int64(ch), 16)
				for k := len(h); k < 4; k++ {
					out.WriteByte('0')
				}
				out.WriteString(h)
			} else {
				out.WriteRune(ch)
			}
		}
	}
	out.WriteByte('"')
}

// ---------------------------------------------------------------------------------------------
// Accessor operators (`-> ->> #> #>>`, spec/design/json-sql-functions.md §1) — jsonb kernels over
// the canonical node tree. (The `json` overloads, which return verbatim sub-text, are the
// "Verbatim `json` navigation" section below — json.md §4.)
// ---------------------------------------------------------------------------------------------

// jsonGetField is `jsonb -> text`: an object field by key. nil (→ SQL NULL) if the node is not an
// object or the key is absent. A duplicate-key object cannot occur (jsonb is canonical, unique keys).
func jsonGetField(node *JSONNode, key string) *JSONNode {
	if node.Kind != JObject {
		return nil
	}
	for i := range node.Obj {
		if node.Obj[i].Key == key {
			return &node.Obj[i].Val
		}
	}
	return nil
}

// jsonGetIndex is `jsonb -> int`: an array element by index (a negative index counts from the end).
// nil (→ SQL NULL) if the node is not an array or the index is out of range.
func jsonGetIndex(node *JSONNode, idx int64) *JSONNode {
	if node.Kind != JArray {
		return nil
	}
	length := int64(len(node.Arr))
	i := idx
	if i < 0 {
		i = length + i
	}
	if i >= 0 && i < length {
		return &node.Arr[i]
	}
	return nil
}

// jsonGetRootIndex is `jsonb -> int` applied to a WHOLE document (json-sql-functions.md §1): an
// array element by index, or — PostgreSQL's raw-scalar quirk — the document itself when it is a
// top-level scalar and the index names its single pseudo-array element (0 or -1): `'"x"'::jsonb -> 0`
// is `"x"`. An object, or any other index, → nil (SQL NULL). Only the operator's root sees the
// pseudo-array; a `#>` path step over a nested scalar is a miss (jsonGetIndex).
func jsonGetRootIndex(node *JSONNode, idx int64) *JSONNode {
	if jsonIsScalar(node) {
		if idx == 0 || idx == -1 {
			return node
		}
		return nil
	}
	return jsonGetIndex(node, idx)
}

// jsonGetPath is `jsonb #> text[]`: navigate a path of text steps. At each step an object uses the
// step as a key; an array parses the step as an integer index (a non-integer or out-of-range step →
// nil). An empty path returns the whole node (PG). nil (→ SQL NULL) if any step fails.
func jsonGetPath(node *JSONNode, path []string) *JSONNode {
	cur := node
	for _, step := range path {
		switch cur.Kind {
		case JObject:
			next := jsonGetField(cur, step)
			if next == nil {
				return nil
			}
			cur = next
		case JArray:
			idx, ok := jsonPathStepIndex(step)
			if !ok {
				return nil
			}
			next := jsonGetIndex(cur, idx)
			if next == nil {
				return nil
			}
			cur = next
		default:
			return nil
		}
	}
	return cur
}

// jsonNodeToText is the `->>` / `#>>` text rendering of an accessed node: a STRING node yields its
// raw content (unescaped); a JSON `null` node yields SQL NULL (ok=false); every other node yields its
// canonical jsonb_out text.
func jsonNodeToText(node *JSONNode) (string, bool) {
	switch node.Kind {
	case JNull:
		return "", false
	case JString:
		return node.S, true
	default:
		return jsonbOut(node), true
	}
}

// jsonPathStepIndex parses a `#>` / `#>>` path step as an array index the way PostgreSQL does
// (`strtoint(step, 10)` in get_path_all / get_jsonb_path_all): optional leading C-locale whitespace,
// an optional sign, at least one digit, nothing trailing, and the value within i32. Anything else is
// ok=false — a step that never matches an array element (PG's INT_MIN sentinel; '1 ' and an
// out-of-i32 step miss).
func jsonPathStepIndex(step string) (int64, bool) {
	s := strings.TrimLeft(step, " \t\n\v\f\r")
	digits := s
	if len(digits) > 0 && (digits[0] == '+' || digits[0] == '-') {
		digits = digits[1:]
	}
	if digits == "" {
		return 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < math.MinInt32 || v > math.MaxInt32 {
		return 0, false
	}
	return v, true
}

// ---------------------------------------------------------------------------------------------
// Verbatim `json` navigation (spec/design/json.md §4, json-sql-functions.md §1/§3). A `json` value
// is its validated input text; its accessors and SRFs return SUB-TEXT spans of that text exactly as
// written (whitespace, key order, duplicate keys kept), mirroring PostgreSQL's streaming get_worker /
// each_worker / elements_worker (jsonfuncs.c). The text is already well-formed (json_in validated
// it), so the scanners below only skip, never re-validate.
// ---------------------------------------------------------------------------------------------

// verbatimStep is one step of a verbatim-json access path (PG's tpath[i] / ipath[i] pair): hasKey/key
// matches an object member by its de-escaped name; hasIndex/index an array element.
type verbatimStep struct {
	key      string
	hasKey   bool
	index    int64
	hasIndex bool
}

func isJSONWS(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

func skipJSONWS(b string, pos int) int {
	for pos < len(b) && isJSONWS(b[pos]) {
		pos++
	}
	return pos
}

// skipJSONString returns the end (exclusive) of the string token whose opening `"` is at pos.
func skipJSONString(b string, pos int) int {
	pos++
	for pos < len(b) {
		switch b[pos] {
		case '"':
			return pos + 1
		case '\\':
			pos += 2
		default:
			pos++
		}
	}
	return pos
}

// skipJSONValue returns the end (exclusive) of the well-formed value starting at pos (no leading
// whitespace).
func skipJSONValue(b string, pos int) int {
	switch b[pos] {
	case '"':
		return skipJSONString(b, pos)
	case '{', '[':
		depth := 0
		p := pos
		for p < len(b) {
			switch b[p] {
			case '"':
				p = skipJSONString(b, p)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return p + 1
				}
			}
			p++
		}
		return p
	default:
		// A number / true / false / null: runs to the next delimiter.
		p := pos
		for p < len(b) && !isJSONWS(b[p]) && b[p] != ',' && b[p] != ']' && b[p] != '}' {
			p++
		}
		return p
	}
}

// decodeJSONString decodes the string token at pos (its opening `"`) to its content, reusing the
// parser's escape decoding. Returns (content, end).
func decodeJSONString(b string, pos int) (string, int, error) {
	end := skipJSONString(b, pos)
	p := &jsonParser{buf: []byte(b[pos:end]), needEscapes: true}
	s, err := p.parseString()
	if err != nil {
		return "", 0, err
	}
	return s, end, nil
}

// forEachJSONMember visits the members of the object whose `{` is at pos: f(key, valueStart) must
// return the value's end. Returns the end of the object.
func forEachJSONMember(b string, pos int, f func(key string, start int) (int, error)) (int, error) {
	p := skipJSONWS(b, pos+1)
	if b[p] == '}' {
		return p + 1, nil
	}
	for {
		key, kend, err := decodeJSONString(b, p)
		if err != nil {
			return 0, err
		}
		p = skipJSONWS(b, kend) + 1 // past ':'
		p = skipJSONWS(b, p)
		end, err := f(key, p)
		if err != nil {
			return 0, err
		}
		p = skipJSONWS(b, end)
		if b[p] == ',' {
			p = skipJSONWS(b, p+1)
		} else {
			return p + 1, nil // past '}'
		}
	}
}

// forEachJSONElement visits the elements of the array whose `[` is at pos: f(ordinal, valueStart)
// must return the element's end. Returns the end of the array.
func forEachJSONElement(b string, pos int, f func(ord int64, start int) (int, error)) (int, error) {
	p := skipJSONWS(b, pos+1)
	if b[p] == ']' {
		return p + 1, nil
	}
	var i int64
	for {
		end, err := f(i, p)
		if err != nil {
			return 0, err
		}
		p = skipJSONWS(b, end)
		i++
		if b[p] == ',' {
			p = skipJSONWS(b, p+1)
		} else {
			return p + 1, nil // past ']'
		}
	}
}

// verbatimGet is the verbatim `json` access `-> ->> #> #>>` with a NON-empty path (PG get_worker):
// the sub-text of the LAST value, in document order, whose path matches steps — an object step
// matches EVERY member of that name (duplicate keys included, so a later duplicate overrides an
// earlier match), an array step the element at its index. A negative index is resolved PG's way: on
// entering ANY array at that depth (matched or not), if the index is negative and in range it is
// rebased onto that array's length, and the rebased index then carries to every later array at the
// same depth (an observable PG quirk, pinned by the oracle). ok=false → SQL NULL.
func verbatimGet(text string, steps []verbatimStep) (string, bool, error) {
	w := &verbatimWalk{b: text, steps: steps, index: make([]int64, len(steps)), hasIndex: make([]bool, len(steps)), resStart: -1}
	for i, s := range steps {
		w.index[i], w.hasIndex[i] = s.index, s.hasIndex
	}
	if _, err := w.walk(skipJSONWS(text, 0), 0, true); err != nil {
		return "", false, err
	}
	if w.resStart < 0 {
		return "", false, nil
	}
	return text[w.resStart:w.resEnd], true, nil
}

type verbatimWalk struct {
	b     string
	steps []verbatimStep
	// index / hasIndex: the per-depth array index, rebased in place on a negative subscript.
	index            []int64
	hasIndex         []bool
	resStart, resEnd int
}

// walk walks the value at pos (nested in depth containers); pathOK = the path matched down to here.
// Returns the value's end.
func (w *verbatimWalk) walk(pos, depth int, pathOK bool) (int, error) {
	n := len(w.steps)
	if depth >= n {
		return skipJSONValue(w.b, pos), nil
	}
	switch w.b[pos] {
	case '{':
		return forEachJSONMember(w.b, pos, func(key string, vstart int) (int, error) {
			matched := pathOK && w.steps[depth].hasKey && w.steps[depth].key == key
			vend, err := w.walk(vstart, depth+1, matched && depth+1 < n)
			if err != nil {
				return 0, err
			}
			if matched && depth+1 == n {
				w.resStart, w.resEnd = vstart, vend
			}
			return vend, nil
		})
	case '[':
		if w.hasIndex[depth] && w.index[depth] < 0 {
			var count int64
			if _, err := forEachJSONElement(w.b, pos, func(_ int64, s int) (int, error) {
				count++
				return skipJSONValue(w.b, s), nil
			}); err != nil {
				return 0, err
			}
			if i := w.index[depth]; i != math.MinInt64 && -i <= count {
				w.index[depth] = i + count
			}
		}
		return forEachJSONElement(w.b, pos, func(ord int64, vstart int) (int, error) {
			matched := pathOK && w.hasIndex[depth] && w.index[depth] == ord
			vend, err := w.walk(vstart, depth+1, matched && depth+1 < n)
			if err != nil {
				return 0, err
			}
			if matched && depth+1 == n {
				w.resStart, w.resEnd = vstart, vend
			}
			return vend, nil
		})
	default:
		return skipJSONValue(w.b, pos), nil
	}
}

// verbatimWhole is the verbatim `json #> '{}'` / `#>> '{}'` (an EMPTY path) span — the whole
// document as PG's get_worker returns it: an object/array without its surrounding whitespace, but a
// SCALAR from the very start of the text (keeping any leading whitespace) to the end of its token.
func verbatimWhole(text string) string {
	start := skipJSONWS(text, 0)
	end := skipJSONValue(text, start)
	if text[start] == '{' || text[start] == '[' {
		return text[start:end]
	}
	return text[:end]
}

// verbatimToText is the `->>` / `#>>` / `_text` render of a verbatim sub-text: a JSON string → its
// de-escaped content, a JSON null → SQL NULL (ok=false), anything else → the sub-text verbatim.
func verbatimToText(sub string) (string, bool, error) {
	start := skipJSONWS(sub, 0)
	switch sub[start] {
	case '"':
		s, _, err := decodeJSONString(sub, start)
		if err != nil {
			return "", false, err
		}
		return s, true, nil
	case 'n':
		return "", false, nil
	default:
		return sub, true, nil
	}
}

// verbatimArrayElements is json_array_elements[_text](json) (PG elements_worker): the verbatim
// sub-text of each top-level array element, in order. A non-array → 22023 with PG's message. The
// _text form (deEscape) lexes with need_escapes, so a `\u0000` / unpaired surrogate raises — but an
// object root's error comes first (PG raises it at the `{`), while a scalar root is lexed before its
// own error (json.md §4.2).
func verbatimArrayElements(text, fn string, deEscape bool) ([]string, error) {
	start := skipJSONWS(text, 0)
	if text[start] == '{' {
		return nil, newError(InvalidParameterValue, fmt.Sprintf("cannot call %s on a non-array", fn))
	}
	if deEscape {
		if err := checkJSONEscapes(text); err != nil {
			return nil, err
		}
	}
	if text[start] != '[' {
		return nil, newError(InvalidParameterValue, fmt.Sprintf("cannot call %s on a scalar", fn))
	}
	var out []string
	_, err := forEachJSONElement(text, start, func(_ int64, s int) (int, error) {
		e := skipJSONValue(text, s)
		out = append(out, text[s:e])
		return e, nil
	})
	return out, err
}

// verbatimMember is one json_each member: its de-escaped key and verbatim value sub-text.
type verbatimMember struct {
	key, value string
}

// verbatimObjectMembers is json_each[_text](json) (PG each_worker): each top-level object member as
// its de-escaped key and verbatim value sub-text, in INPUT order with duplicate keys kept. A
// non-object → 22023 with PG's message. Both forms lex with need_escapes, so a `\u0000` / unpaired
// surrogate raises — after an array root's error (PG raises it at the `[`), before a scalar root's
// (json.md §4.2).
func verbatimObjectMembers(text string) ([]verbatimMember, error) {
	start := skipJSONWS(text, 0)
	if text[start] == '[' {
		return nil, newError(InvalidParameterValue, "cannot deconstruct an array as an object")
	}
	if err := checkJSONEscapes(text); err != nil {
		return nil, err
	}
	if text[start] != '{' {
		return nil, newError(InvalidParameterValue, "cannot deconstruct a scalar")
	}
	var out []verbatimMember
	_, err := forEachJSONMember(text, start, func(key string, s int) (int, error) {
		e := skipJSONValue(text, s)
		out = append(out, verbatimMember{key: key, value: text[s:e]})
		return e, nil
	})
	return out, err
}

// ---------------------------------------------------------------------------------------------
// Containment / existence operators (`@> <@ ? ?| ?&`, spec/design/json-sql-functions.md §1, J5).
// ---------------------------------------------------------------------------------------------

// jsonContains is `a @> b` — does the jsonb document `a` deeply contain `b` (PG `jsonb_contains` /
// `JsonbDeepContains`, spec/design/json-sql-functions.md §1.2)? The rules, pinned against the
// postgres:18 oracle:
//   - top level: object @> object; array @> array; array @> a bare SCALAR that equals one of its
//     direct elements (PostgreSQL's raw-scalar pseudo-array); scalar @> an equal scalar. Every other
//     pairing (object vs non-object, scalar vs array) is false.
//   - below the top level a contained value must be the SAME kind (jsonContainsSameKind): the
//     bare-scalar-in-array rule is top-level only, so `{"x":["a"]} @> {"x":"a"}` is false.
func jsonContains(a, b *JSONNode) bool {
	if a.Kind == JArray && !jsonIsContainer(b) {
		// array @> a bare scalar (top level only): the scalar is a direct element of the array.
		for i := range a.Arr {
			if jsonbValueEqual(&a.Arr[i], b) {
				return true
			}
		}
		return false
	}
	return jsonContainsSameKind(a, b)
}

// jsonContainsSameKind is containment of two values of the same kind (PG `JsonbDeepContains` below the
// top level): object ⊇ object (every member of `b` has a member of `a` with the same key whose value
// contains it, same kind), array ⊇ array (every element of `b` is matched by an element of `a`), or two
// equal scalars. Any kind mismatch is false.
func jsonContainsSameKind(a, b *JSONNode) bool {
	switch {
	case a.Kind == JObject && b.Kind == JObject:
		for i := range b.Obj {
			va := jsonGetField(a, b.Obj[i].Key)
			if va == nil || !jsonContainsSameKind(va, &b.Obj[i].Val) {
				return false
			}
		}
		return true
	case a.Kind == JArray && b.Kind == JArray:
		for i := range b.Arr {
			if !jsonElementInArray(a.Arr, &b.Arr[i]) {
				return false
			}
		}
		return true
	case !jsonIsContainer(a) && !jsonIsContainer(b):
		// scalar = scalar: value equality (numbers by value, strings by bytes).
		return jsonbValueEqual(a, b)
	default:
		return false
	}
}

// jsonElementInArray reports whether `e` (an element of the right array) is "contained in" the left
// array `arr`: a scalar element must EQUAL a direct element of `arr`; an object/array element must be
// contained in some same-kind direct element of `arr`.
func jsonElementInArray(arr []JSONNode, e *JSONNode) bool {
	switch e.Kind {
	case JObject:
		for i := range arr {
			if arr[i].Kind == JObject && jsonContainsSameKind(&arr[i], e) {
				return true
			}
		}
		return false
	case JArray:
		for i := range arr {
			if arr[i].Kind == JArray && jsonContainsSameKind(&arr[i], e) {
				return true
			}
		}
		return false
	default: // scalar
		for i := range arr {
			if jsonbValueEqual(&arr[i], e) {
				return true
			}
		}
		return false
	}
}

// jsonIsContainer reports whether a node is a container (object or array) vs a scalar
// (null/bool/number/string).
func jsonIsContainer(n *JSONNode) bool {
	return n.Kind == JObject || n.Kind == JArray
}

// jsonHasKey is `jsonb ? text` — does the document have this top-level key? An object: the key is
// present; an array: the key is a string element; a string scalar: it equals the key; otherwise
// false (PG semantics, oracle-pinned).
func jsonHasKey(node *JSONNode, key string) bool {
	switch node.Kind {
	case JObject:
		for i := range node.Obj {
			if node.Obj[i].Key == key {
				return true
			}
		}
		return false
	case JArray:
		for i := range node.Arr {
			if node.Arr[i].Kind == JString && node.Arr[i].S == key {
				return true
			}
		}
		return false
	case JString:
		return node.S == key
	default:
		return false
	}
}

// ---------------------------------------------------------------------------------------------
// Mutation operators (`|| - #-`, spec/design/json-sql-functions.md §1, J6).
// ---------------------------------------------------------------------------------------------

// badNullValueTreatment is jsonb_set_lax's 22023 for a NULL or unrecognized null_value_treatment
// (PostgreSQL's exact text).
func badNullValueTreatment() *EngineError {
	return newError(InvalidParameterValue, `null_value_treatment must be "delete_key", "return_target", "use_json_null", or "raise_exception"`)
}

// nullValueRaised is jsonb_set_lax's 22004 for a SQL NULL value under null_value_treatment =>
// 'raise_exception', with PostgreSQL's Detail and Hint (error-fields.md §9.2, §11.4).
func nullValueRaised() *EngineError {
	return newError(NullValueNotAllowed, "JSON value must not be null").
		withDetail(`Exception was raised because null_value_treatment is "raise_exception".`).
		withHint("To avoid, either change the null_value_treatment argument or ensure that an SQL NULL is not passed.")
}

// cannotDelete builds the 22023 (invalid_parameter_value) error for an illegal delete target.
func cannotDelete(msg string) *EngineError {
	return newError(InvalidParameterValue, msg)
}

// jsonConcat is `a || b` — concatenate / shallow-merge (PG): two objects merge with the RIGHT side
// winning on a key conflict (result re-canonicalized); otherwise each operand is treated as an array
// (an array stays, a non-array becomes a one-element array) and the two are concatenated.
func jsonConcat(a, b *JSONNode) JSONNode {
	if a.Kind == JObject && b.Kind == JObject {
		out := make([]JSONMember, len(a.Obj))
		copy(out, a.Obj)
		for _, m := range b.Obj {
			found := false
			for i := range out {
				if out[i].Key == m.Key {
					out[i].Val = m.Val
					found = true
					break
				}
			}
			if !found {
				out = append(out, m)
			}
		}
		// Insertion sort by canonical key order (small objects; byte-identical across cores).
		for i := 1; i < len(out); i++ {
			for j := i; j > 0 && jsonKeyCmp(out[j].Key, out[j-1].Key) < 0; j-- {
				out[j], out[j-1] = out[j-1], out[j]
			}
		}
		return JSONNode{Kind: JObject, Obj: out}
	}
	elems := jsonToArrayElems(a)
	elems = append(elems, jsonToArrayElems(b)...)
	return JSONNode{Kind: JArray, Arr: elems}
}

// jsonToArrayElems treats a node as an array for `||`: an array contributes its elements, any other
// node becomes a single one-element list.
func jsonToArrayElems(n *JSONNode) []JSONNode {
	if n.Kind == JArray {
		out := make([]JSONNode, len(n.Arr))
		copy(out, n.Arr)
		return out
	}
	return []JSONNode{*n}
}

// jsonDeleteKey is `jsonb - text` — delete a key from an object, or delete every matching string
// element from an array; a scalar is `22023` ("cannot delete from scalar").
func jsonDeleteKey(node *JSONNode, key string) (JSONNode, error) {
	switch node.Kind {
	case JObject:
		out := make([]JSONMember, 0, len(node.Obj))
		for _, m := range node.Obj {
			if m.Key != key {
				out = append(out, m)
			}
		}
		return JSONNode{Kind: JObject, Obj: out}, nil
	case JArray:
		out := make([]JSONNode, 0, len(node.Arr))
		for i := range node.Arr {
			if node.Arr[i].Kind == JString && node.Arr[i].S == key {
				continue
			}
			out = append(out, node.Arr[i])
		}
		return JSONNode{Kind: JArray, Arr: out}, nil
	default:
		return JSONNode{}, cannotDelete("cannot delete from scalar")
	}
}

// jsonDeleteIndex is `jsonb - int` — delete the array element at an index (negative from the end;
// out of range is a no-op). An object is `22023` ("cannot delete from object using integer index");
// a scalar is `22023` ("cannot delete from scalar").
func jsonDeleteIndex(node *JSONNode, idx int64) (JSONNode, error) {
	switch node.Kind {
	case JArray:
		length := int64(len(node.Arr))
		i := idx
		if i < 0 {
			i = length + i
		}
		if i < 0 || i >= length {
			return *node, nil
		}
		out := make([]JSONNode, 0, len(node.Arr)-1)
		out = append(out, node.Arr[:i]...)
		out = append(out, node.Arr[i+1:]...)
		return JSONNode{Kind: JArray, Arr: out}, nil
	case JObject:
		return JSONNode{}, cannotDelete("cannot delete from object using integer index")
	default:
		return JSONNode{}, cannotDelete("cannot delete from scalar")
	}
}

// jsonRootCount is the element count of a container root (`JB_ROOT_COUNT`); a scalar counts as one.
func jsonRootCount(node *JSONNode) int {
	switch node.Kind {
	case JObject:
		return len(node.Obj)
	case JArray:
		return len(node.Arr)
	default:
		return 1
	}
}

// jsonTextPathArg extracts a jsonb mutator's text[] path / key-list argument, keeping NULL elements as
// nil (each kernel decides what one means: jsonb_set / jsonb_insert / #- raise 22004 when the walk
// reaches it, `- text[]` skips it). A multidimensional array is 2202E ("wrong number of array
// subscripts"), checked before anything else about the target (PG). The resolver guarantees a
// non-NULL text[] value.
func jsonTextPathArg(v Value) ([]*string, error) {
	arr := v.arrayVal()
	if arr.Ndim() > 1 {
		return nil, newError(ArraySubscriptError, "wrong number of array subscripts")
	}
	path := make([]*string, len(arr.Elements))
	for i, el := range arr.Elements {
		if el.kind == ValText {
			s := el.str()
			path[i] = &s
		}
	}
	return path, nil
}

// jsonDeleteKeys is `jsonb - text[]` (PG `jsonb_delete_array`) — delete every key (object) / matching
// string element (array) named by a non-NULL element of `keys`; a NULL (nil) element is skipped. A
// scalar root is 22023 ("cannot delete from scalar") even for empty `keys`; an empty container is
// returned unchanged.
func jsonDeleteKeys(node *JSONNode, keys []*string) (JSONNode, error) {
	if !jsonIsContainer(node) {
		return JSONNode{}, cannotDelete("cannot delete from scalar")
	}
	cur := *node
	for _, k := range keys {
		if k == nil {
			continue
		}
		next, err := jsonDeleteKey(&cur, *k)
		if err != nil {
			return JSONNode{}, err
		}
		cur = next
	}
	return cur, nil
}

// pathOp is the walk a path mutation performs — PostgreSQL's setPath op_type bits, restricted to the
// SQL functions (the subscript-assignment FILL_GAPS / CONSISTENT_POSITION bits never arise here).
type pathOp int

const (
	poReplace      pathOp = iota // jsonb_set(..., create_if_missing => false)
	poCreate                     // jsonb_set(..., create_if_missing => true)
	poInsertBefore               // jsonb_insert(..., insert_after => false)
	poInsertAfter                // jsonb_insert(..., insert_after => true)
	poDelete                     // #- / jsonb_set_lax(..., 'delete_key')
)

// addsMissing is JB_PATH_CREATE_OR_INSERT: whether a missing final key / index is added.
func (op pathOp) addsMissing() bool {
	return op == poCreate || op == poInsertBefore || op == poInsertAfter
}

// pathSetMode selects whether a path mutation REPLACES at the final step (`jsonb_set`) or INSERTS a
// new element (`jsonb_insert`). For Insert, the flag is `insert_after` (place after the array index,
// not before); for Set, the flag is `create_if_missing` (add a missing final key / out-of-range
// index).
type pathSetMode uint8

const (
	psSet pathSetMode = iota
	psInsert
)

// jsonDeletePath is `jsonb #- text[]` (PG `jsonb_delete_path`) — delete the element at a path. A
// scalar root is 22023 ("cannot delete path in scalar"), even for an empty path; an empty container
// or an empty path returns the target unchanged; otherwise the setPathWalk rules apply (a NULL path
// element reached → 22004, a non-integer step into an array → 22P02, a missing / out-of-range /
// scalar step → no-op).
func jsonDeletePath(node *JSONNode, path []*string) (JSONNode, error) {
	if !jsonIsContainer(node) {
		return JSONNode{}, cannotDelete("cannot delete path in scalar")
	}
	if jsonRootCount(node) == 0 || len(path) == 0 {
		return *node, nil
	}
	return setPathWalk(node, path, 0, &JSONNode{Kind: JNull}, poDelete)
}

// setPath is `jsonb_set(target, path, value[, create_if_missing])` (json-sql-functions.md §2, PG
// `jsonb_set`): set the value at `path` (a text[] of object keys / array indices). A scalar root is
// 22023 ("cannot set path in scalar"), even for an empty path; an empty container without `create`,
// or an empty path, returns the target unchanged. At the final step an existing element is REPLACED
// and a missing one is added only when `create` (an out-of-range index appends; one before the start
// prepends). See setPathWalk for the per-step rules.
func setPath(node *JSONNode, path []*string, value *JSONNode, create bool) (JSONNode, error) {
	if !jsonIsContainer(node) {
		return JSONNode{}, cannotDelete("cannot set path in scalar")
	}
	if (jsonRootCount(node) == 0 && !create) || len(path) == 0 {
		return *node, nil
	}
	op := poReplace
	if create {
		op = poCreate
	}
	return setPathWalk(node, path, 0, value, op)
}

// insertPath is `jsonb_insert(target, path, value[, insert_after])` (json-sql-functions.md §2, PG
// `jsonb_insert`): like setPath but the final step INSERTS — an existing object key is 22023 ("cannot
// replace existing key"); an array index inserts before it (or after, when `insert_after`). A scalar
// root is 22023 ("cannot set path in scalar"); an empty path returns the target unchanged (an empty
// container does NOT short-circuit).
func insertPath(node *JSONNode, path []*string, value *JSONNode, insertAfter bool) (JSONNode, error) {
	if !jsonIsContainer(node) {
		return JSONNode{}, cannotDelete("cannot set path in scalar")
	}
	if len(path) == 0 {
		return *node, nil
	}
	op := poInsertBefore
	if insertAfter {
		op = poInsertAfter
	}
	return setPathWalk(node, path, 0, value, op)
}

// pathStepInt32 is PostgreSQL's `strtoint(step, &end, 10)` acceptance for an array path step:
// optional leading C whitespace, an optional sign, then one or more ASCII digits to the end, within
// int32. ok is false for anything else (no digits, trailing characters, or out of int32 range).
func pathStepInt32(step string) (int32, bool) {
	s := strings.TrimLeft(step, " \t\n\v\f\r")
	neg := false
	if s != "" && (s[0] == '-' || s[0] == '+') {
		neg = s[0] == '-'
		s = s[1:]
	}
	if s == "" {
		return 0, false
	}
	var mag int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		mag = mag*10 + int64(c-'0')
		if mag > 1<<31 {
			return 0, false // beyond every int32 magnitude
		}
	}
	v := mag
	if neg {
		v = -mag
	}
	if v < math.MinInt32 || v > math.MaxInt32 {
		return 0, false
	}
	return int32(v), true
}

// setPathWalk is the recursive step of a path mutation (PG setPath / setPathObject / setPathArray), at
// path position `level` (< len(path)). A NULL step reached is 22004 ("path element at position N is
// null", 1-based) — checked before the node is inspected, so a NULL step under a scalar still raises,
// while one past a missing key / out-of-range index is never reached. A scalar node below the root is
// returned unchanged. Object: the key matching the step is replaced / deleted at the final step (an
// insert op on an existing key is 22023 "cannot replace existing key") or descended into; a missing
// final key is added by the adding ops. Array: the step must be an int32 (else 22P02 "path element at
// position N is not an integer"); a negative index counts from the end, one before the start becomes
// a prepend for the adding ops, one past the end clamps to the length (an append); a non-final
// missing index is a no-op.
func setPathWalk(node *JSONNode, path []*string, level int, value *JSONNode, op pathOp) (JSONNode, error) {
	if path[level] == nil {
		return JSONNode{}, newError(NullValueNotAllowed,
			"path element at position "+strconv.Itoa(level+1)+" is null")
	}
	step := *path[level]
	isFinal := level+1 == len(path)
	switch node.Kind {
	case JObject:
		out := make([]JSONMember, 0, len(node.Obj)+1)
		done := false
		for _, mem := range node.Obj {
			if !done && mem.Key == step {
				done = true
				if isFinal {
					if op == poInsertBefore || op == poInsertAfter {
						return JSONNode{}, cannotDelete("cannot replace existing key").
							withHint("Try using the function jsonb_set to replace key value.")
					}
					if op != poDelete {
						out = append(out, JSONMember{Key: mem.Key, Val: *value})
					}
				} else {
					child, err := setPathWalk(&mem.Val, path, level+1, value, op)
					if err != nil {
						return JSONNode{}, err
					}
					out = append(out, JSONMember{Key: mem.Key, Val: child})
				}
			} else {
				out = append(out, mem)
			}
		}
		if !done && isFinal && op.addsMissing() {
			// A missing final key is added, sorted into canonical place.
			out = canonicalizeObject(append(out, JSONMember{Key: step, Val: *value}))
		}
		return JSONNode{Kind: JObject, Obj: out}, nil
	case JArray:
		parsed, ok := pathStepInt32(step)
		if !ok {
			return JSONNode{}, newError(InvalidTextRepresentation,
				"path element at position "+strconv.Itoa(level+1)+" is not an integer: \""+step+"\"")
		}
		nelems := int64(len(node.Arr))
		// before is PG's INT_MIN sentinel: a negative index before the start (matches nothing; an
		// adding op prepends).
		idx := int64(parsed)
		before := false
		if parsed < 0 {
			if -int64(parsed) > nelems {
				before = true
			} else {
				idx = nelems + int64(parsed)
			}
		}
		if !before && idx > nelems {
			idx = nelems
		}
		out := make([]JSONNode, 0, len(node.Arr)+1)
		done := false
		if (before || nelems == 0) && isFinal && op.addsMissing() {
			out = append(out, *value)
			done = true
		}
		for i := range node.Arr {
			el := &node.Arr[i]
			if !before && idx == int64(i) {
				done = true
				if isFinal {
					if op == poInsertBefore || op == poCreate {
						out = append(out, *value)
					}
					if op == poInsertBefore || op == poInsertAfter {
						out = append(out, *el)
					}
					if op == poInsertAfter || op == poReplace {
						out = append(out, *value)
					}
				} else {
					child, err := setPathWalk(el, path, level+1, value, op)
					if err != nil {
						return JSONNode{}, err
					}
					out = append(out, child)
				}
			} else {
				out = append(out, *el)
			}
		}
		if !done && isFinal && op.addsMissing() {
			out = append(out, *value)
		}
		return JSONNode{Kind: JArray, Arr: out}, nil
	default:
		// A scalar below the root: the path cannot continue, so the value stays (PG).
		return *node, nil
	}
}

// ---------------------------------------------------------------------------------------------
// Processing / introspection functions (B1, spec/design/json-sql-functions.md §2).
// ---------------------------------------------------------------------------------------------

// jsonTypeofName is `json[b]_typeof` — the JSON type name of a node (PG): `object`/`array`/`string`/
// `number`/`boolean`/`null`.
func jsonTypeofName(node *JSONNode) string {
	switch node.Kind {
	case JNull:
		return "null"
	case JBool:
		return "boolean"
	case JNumber:
		return "number"
	case JString:
		return "string"
	case JArray:
		return "array"
	default: // JObject
		return "object"
	}
}

// jsonArrayLength is `json[b]_array_length` — the element count of an array node; a non-array is
// `22023`.
func jsonArrayLength(node *JSONNode) (int64, error) {
	if node.Kind != JArray {
		return 0, newError(InvalidParameterValue, "cannot get array length of a scalar")
	}
	return int64(len(node.Arr)), nil
}

// jsonStripNulls is `json[b]_strip_nulls` — recursively remove object members whose value is JSON
// `null` (array nulls are kept, PG). Objects re-canonicalize (the surviving members stay in canonical
// order; the input is already canonical for jsonb, and for json the on-demand parse order is kept).
func jsonStripNulls(node *JSONNode) JSONNode {
	switch node.Kind {
	case JObject:
		out := make([]JSONMember, 0, len(node.Obj))
		for i := range node.Obj {
			if node.Obj[i].Val.Kind == JNull {
				continue
			}
			out = append(out, JSONMember{Key: node.Obj[i].Key, Val: jsonStripNulls(&node.Obj[i].Val)})
		}
		return JSONNode{Kind: JObject, Obj: out}
	case JArray:
		out := make([]JSONNode, len(node.Arr))
		for i := range node.Arr {
			out[i] = jsonStripNulls(&node.Arr[i])
		}
		return JSONNode{Kind: JArray, Arr: out}
	default:
		return *node
	}
}

// jsonPretty is `jsonb_pretty` — an indented multi-line render (PG: 4-space indent, one space after
// `:`). A container ALWAYS multi-lines (even an empty one: `{` newline, then the close at the
// container's own indent → `{\n}` / `{\n    }`); scalars render inline.
func jsonPretty(node *JSONNode) string {
	var b strings.Builder
	writePrettyJSON(node, 0, &b)
	return b.String()
}

// jsonPrettySize is the exact UTF-8 byte length of jsonPretty's rendering, computed without building
// it: the jsonb_pretty amplifier sizes its output before allocating (spec/design/cost.md §8.1).
// Mirrors writePrettyJSON: brackets, a newline plus four spaces per level before each member and the
// close, commas, and ": " plus the escaped key per object member. Each scalar and key is rendered on
// its own to measure it; that scratch is bounded by the input.
func jsonPrettySize(node *JSONNode) int64 {
	return jsonPrettySizeAt(node, 0)
}

func jsonPrettySizeAt(node *JSONNode, indent int64) int64 {
	// The open bracket, then the close on its own line at this container's indent.
	shell := 1 + 1 + 4*indent + 1
	// Before each member: a comma after the first, then a newline and the member's indent.
	lead := func(i int) int64 {
		n := 1 + 4*(indent+1)
		if i > 0 {
			n++
		}
		return n
	}
	switch node.Kind {
	case JObject:
		size := shell
		for i := range node.Obj {
			var key strings.Builder
			writeJSONString(node.Obj[i].Key, &key)
			size += lead(i) + int64(key.Len()) + 2 + jsonPrettySizeAt(&node.Obj[i].Val, indent+1)
		}
		return size
	case JArray:
		size := shell
		for i := range node.Arr {
			size += lead(i) + jsonPrettySizeAt(&node.Arr[i], indent+1)
		}
		return size
	default:
		var b strings.Builder
		writeJSONNode(node, &b)
		return int64(b.Len())
	}
}

func writePrettyJSON(node *JSONNode, indent int, out *strings.Builder) {
	switch node.Kind {
	case JObject:
		out.WriteByte('{')
		for i := range node.Obj {
			if i > 0 {
				out.WriteByte(',')
			}
			out.WriteByte('\n')
			pushJSONIndent(indent+1, out)
			writeJSONString(node.Obj[i].Key, out)
			out.WriteString(": ")
			writePrettyJSON(&node.Obj[i].Val, indent+1, out)
		}
		out.WriteByte('\n')
		pushJSONIndent(indent, out)
		out.WriteByte('}')
	case JArray:
		out.WriteByte('[')
		for i := range node.Arr {
			if i > 0 {
				out.WriteByte(',')
			}
			out.WriteByte('\n')
			pushJSONIndent(indent+1, out)
			writePrettyJSON(&node.Arr[i], indent+1, out)
		}
		out.WriteByte('\n')
		pushJSONIndent(indent, out)
		out.WriteByte(']')
	default:
		writeJSONNode(node, out)
	}
}

func pushJSONIndent(level int, out *strings.Builder) {
	for i := 0; i < level; i++ {
		out.WriteString("    ")
	}
}

// clone deep-copies the node tree, so a host may modify the copy (Value.Scan).
func (n *JSONNode) clone() JSONNode {
	out := *n
	if n.Arr != nil {
		out.Arr = make([]JSONNode, len(n.Arr))
		for i := range n.Arr {
			out.Arr[i] = n.Arr[i].clone()
		}
	}
	if n.Obj != nil {
		out.Obj = make([]JSONMember, len(n.Obj))
		for i, m := range n.Obj {
			out.Obj[i] = JSONMember{Key: m.Key, Val: m.Val.clone()}
		}
	}
	return out
}

// jsonbKey is the jsonb-order-preserving key of a document (encoding.md §2.13): a rank byte then a
// self-delimiting body, recursively — 0x01 the root empty array, 0x02 null, 0x03 string
// (text-terminated-escape), 0x04 number (the value's decimal key, scale-independent), 0x05 false,
// 0x06 true, 0x07 array (u32 BE count, then each element's node), 0x08 object (u32 BE count, then
// each member's terminated key and value node in canonical key order). Two documents share a key
// exactly when they are =. Exercised as the jsonb[] GIN element term (gin.md §4.6).
func jsonbKey(doc *JSONNode) []byte {
	if doc.Kind == JArray && len(doc.Arr) == 0 {
		return []byte{0x01}
	}
	return jsonbKeyNode(doc, nil)
}

func jsonbKeyNode(node *JSONNode, out []byte) []byte {
	switch node.Kind {
	case JNull:
		out = append(out, 0x02)
	case JString:
		out = append(out, 0x03)
		out = append(out, encodeTerminated([]byte(node.S))...)
	case JNumber:
		out = append(out, 0x04)
		out = append(out, node.Num.encodeKey()...)
	case JBool:
		if node.B {
			out = append(out, 0x06)
		} else {
			out = append(out, 0x05)
		}
	case JArray:
		out = append(out, 0x07)
		out = binary.BigEndian.AppendUint32(out, uint32(len(node.Arr)))
		for i := range node.Arr {
			out = jsonbKeyNode(&node.Arr[i], out)
		}
	case JObject:
		// A jsonb object's members are already in canonical key order with unique keys.
		out = append(out, 0x08)
		out = binary.BigEndian.AppendUint32(out, uint32(len(node.Obj)))
		for i := range node.Obj {
			out = append(out, encodeTerminated([]byte(node.Obj[i].Key))...)
			out = jsonbKeyNode(&node.Obj[i].Val, out)
		}
	}
	return out
}
