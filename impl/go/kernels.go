package jed

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Scalar value kernels: string/text builtins, numeric helpers, and literal parsing/coercion. This
// file holds the string/text function kernels (padChars/trimChars/translateChars/splitPart, the
// base64/hex encode+decode, quoteLiteral/quoteIdent, substr/left/right), the width_bucket and
// numeric/temporal arithmetic-result helpers, and the literal-to-value coercion path
// (coerceStringLiteral, parseIntLiteral/parseFloatLiteral/parseDecimalLiteral, promote). These are
// pure value→value kernels invoked from eval.go and the resolver.

// === string / text function kernels (spec/design/string-functions.md) ===============

// maxResultChars is the character-count cap for the result-amplifying string functions (lpad /
// rpad / repeat): PostgreSQL's MaxAllocSize (0x3FFFFFFF). A requested length above it traps 54000
// (program_limit_exceeded), bounding the allocation an untrusted query can request (CLAUDE.md §13).
const maxResultChars int64 = 0x3FFFFFFF

// padChars is lpad/rpad over CODE POINTS (string-functions.md §3): pad s to length characters with
// fill (cyclically), on the left if left else the right; a string longer than length is truncated
// to its first length characters; an empty fill cannot pad (returns the truncated string); a
// length ≤ 0 is empty. A length above maxResultChars traps 54000. Matches PostgreSQL's lpad/rpad.
func textPrefixBytes(s string, chars int64) int {
	for i := range s {
		if chars == 0 {
			return i
		}
		chars--
	}
	return len(s)
}

func padChars(s string, length int64, fill string, left bool, m *costMeter) (string, error) {
	if length > maxResultChars {
		return "", newError(ProgramLimitExceeded, "requested length too large")
	}
	if length <= 0 {
		return "", nil
	}
	m.Charge(costs.ScalarByte * int64(len(s)+len(fill)))
	if err := m.Guard(); err != nil {
		return "", err
	}
	prefix := textPrefixBytes(s, length)
	slen := int64(utf8.RuneCountInString(s[:prefix]))
	need := length - slen
	cycles, tail := int64(0), 0
	size := int64(prefix)
	if need > 0 && len(fill) > 0 {
		flen := int64(utf8.RuneCountInString(fill))
		cycles = need / flen
		tail = textPrefixBytes(fill, need%flen)
		if cycles > (maxResultChars-size-int64(tail))/int64(len(fill)) {
			return "", newError(ProgramLimitExceeded, "requested length too large")
		}
		size += cycles*int64(len(fill)) + int64(tail)
	}
	if size > maxResultChars {
		return "", newError(ProgramLimitExceeded, "requested length too large")
	}
	m.Charge(costs.ScalarByte * size)
	if err := m.Guard(); err != nil {
		return "", err
	}
	if err := m.ReserveScalar(size); err != nil {
		return "", err
	}
	var out strings.Builder
	out.Grow(int(size))
	if !left {
		out.WriteString(s[:prefix])
	}
	for i := int64(0); i < cycles; i++ {
		out.WriteString(fill)
	}
	out.WriteString(fill[:tail])
	if left {
		out.WriteString(s[:prefix])
	}
	return out.String(), nil
}

// trimChars is btrim/ltrim/rtrim over CODE POINTS (string-functions.md §3): remove from the chosen
// end(s) the longest run of characters each present in the set (a SET of code points, not a
// substring; default a single space). An empty set trims nothing. Matches PostgreSQL's *trim.
func trimChars(s, set string, doLeft, doRight bool) string {
	inSet := make(map[rune]struct{})
	for _, r := range set {
		inSet[r] = struct{}{}
	}
	runes := []rune(s)
	start, end := 0, len(runes)
	if doLeft {
		for start < end {
			if _, ok := inSet[runes[start]]; !ok {
				break
			}
			start++
		}
	}
	if doRight {
		for end > start {
			if _, ok := inSet[runes[end-1]]; !ok {
				break
			}
			end--
		}
	}
	return string(runes[start:end])
}

// translateChars is translate(s, from, to) over CODE POINTS (string-functions.md §3): each
// character of s that occurs in from is replaced by the character at the same position in to, or
// DELETED if to is shorter; a character's FIRST occurrence in from wins. Matches PostgreSQL.
func translateChars(s, from, to string) string {
	torunes := []rune(to)
	type repl struct {
		ch  rune
		del bool
	}
	m := make(map[rune]repl)
	for i, c := range []rune(from) {
		if _, ok := m[c]; ok {
			continue // first occurrence wins
		}
		if i < len(torunes) {
			m[c] = repl{ch: torunes[i]}
		} else {
			m[c] = repl{del: true}
		}
	}
	var b strings.Builder
	for _, c := range s {
		if r, ok := m[c]; ok {
			if !r.del {
				b.WriteRune(r.ch)
			}
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// repeatText is repeat(s, n) (string-functions.md §3): concatenate s n times; n ≤ 0 is empty. The
// result's byte size is bounded at maxResultChars (PG's MaxAllocSize) — an over-large n·len(s) traps
// 54000 (program_limit_exceeded). Matches PostgreSQL's repeat.
func repeatText(s string, n int64, m *costMeter) (string, error) {
	if n <= 0 || len(s) == 0 {
		return "", nil
	}
	if n > maxResultChars/int64(len(s)) {
		return "", newError(ProgramLimitExceeded, "requested length too large")
	}
	m.Charge(costs.ScalarByte * int64(len(s)))
	if err := m.Guard(); err != nil {
		return "", err
	}
	size := n * int64(len(s))
	m.Charge(costs.ScalarByte * size)
	if err := m.Guard(); err != nil {
		return "", err
	}
	if err := m.ReserveScalar(size); err != nil {
		return "", err
	}
	return strings.Repeat(s, int(n)), nil
}

// chargeOutput charges a growth kernel's constructed result (spec/design/cost.md §8.1):
// scalar_byte × payload(result), guarded before the value is returned. A NULL result charges nothing.
func chargeOutput(m *costMeter, out Value) error {
	if out.kind == ValNull {
		return nil
	}
	m.Charge(costs.ScalarByte * memPayloadBytes(out))
	return m.Guard()
}

// allConstant reports whether every operand is constant (rexprIsConstant), so a growth kernel over
// them is free (cost.md §8.1).
func allConstant(args []*rExpr) bool {
	for _, a := range args {
		if !rexprIsConstant(a) {
			return false
		}
	}
	return true
}

// growthResult returns a growth kernel's result after charging it, unless every operand is constant
// (cost.md §8.1).
func growthResult(m *costMeter, args []*rExpr, out Value) (Value, error) {
	if !allConstant(args) {
		if err := chargeOutput(m, out); err != nil {
			return Value{}, err
		}
	}
	return out, nil
}

// jsonbPrettyText is jsonb_pretty(j) (json-sql-functions.md §2): an amplifier, because indentation
// grows with depth times node count (cost.md §8.1). The input payload is charged, then the exact
// rendering size is computed, capped at maxResultChars (54000), charged, and reserved before
// rendering.
func jsonbPrettyText(arg Value, m *costMeter) (string, error) {
	m.Charge(costs.ScalarByte * memPayloadBytes(arg))
	if err := m.Guard(); err != nil {
		return "", err
	}
	node, err := jsonArgNode(arg)
	if err != nil {
		return "", err
	}
	size := jsonPrettySize(&node)
	if size > maxResultChars {
		return "", newError(ProgramLimitExceeded, "requested length too large")
	}
	m.Charge(costs.ScalarByte * size)
	if err := m.Guard(); err != nil {
		return "", err
	}
	if err := m.ReserveScalar(size); err != nil {
		return "", err
	}
	return jsonPretty(&node), nil
}

// replaceText is replace(s, from, to) (string-functions.md §3): replace every non-overlapping
// occurrence of from; an empty from matches nothing (PostgreSQL; strings.ReplaceAll would instead
// splice to between every character). An amplifier (cost.md §8.1): the input scan is charged, then
// the exact UTF-8 result size is computed from the match count, capped at maxResultChars (54000),
// charged, and reserved before the result is built.
func replaceText(s, from, to string, m *costMeter) (string, error) {
	m.Charge(costs.ScalarByte * int64(len(s)))
	if err := m.Guard(); err != nil {
		return "", err
	}
	var count int64
	if from != "" {
		count = int64(strings.Count(s, from))
	}
	size := int64(len(s)) + count*(int64(len(to))-int64(len(from)))
	if size > maxResultChars {
		return "", newError(ProgramLimitExceeded, "requested length too large")
	}
	m.Charge(costs.ScalarByte * size)
	if err := m.Guard(); err != nil {
		return "", err
	}
	if err := m.ReserveScalar(size); err != nil {
		return "", err
	}
	if count == 0 {
		return s, nil
	}
	return strings.ReplaceAll(s, from, to), nil
}

// similarSubstring is the SIMILAR substring substring(s, p, e) (regex.md §8f.3) over its evaluated
// arguments. The matcher is the precompiled one (its regex_compile charged once per execution, on
// first eval) or translated and compiled now, charging the translation's bytes (a growth kernel,
// cost.md §8.1) and the compile. A NULL pattern or escape is NULL before any translation; a NULL
// subject is NULL after it, so it does not hide a bad escape. The result is a slice of the subject.
func similarSubstring(e *rExpr, vals []Value, m *costMeter) (Value, error) {
	if vals[1].kind == ValNull || vals[2].kind == ValNull {
		return NullValue(), nil
	}
	sm := e.rxSimilarMatcher
	if sm != nil {
		if !e.rxCompileCharged {
			e.rxCompileCharged = true
			m.Charge(costs.RegexCompile * int64(sm.ninst()))
			if err := m.Guard(); err != nil {
				return Value{}, err
			}
		}
	} else {
		pattern, escape := vals[1].str(), vals[2].str()
		translated, err := similarToEscape(pattern, &escape)
		if err != nil {
			return Value{}, err
		}
		if err := chargeOutput(m, TextValue(translated)); err != nil {
			return Value{}, err
		}
		if sm, err = compileSimilarMatcher(pattern, escape); err != nil {
			return Value{}, err
		}
		m.Charge(costs.RegexCompile * int64(sm.ninst()))
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
	}
	if vals[0].kind == ValNull {
		return NullValue(), nil
	}
	chars := []rune(vals[0].str())
	i, j, ok, err := sm.substring(chars, m)
	if err != nil || !ok {
		return NullValue(), err
	}
	return TextValue(string(chars[i:j])), nil
}

// regexpReplaceText is regexp_replace (regex.md §8): run the whole search, then size the result
// exactly, cap it at maxResultChars (54000), charge and reserve it, and splice it from the recorded
// matches. An amplifier (cost.md §8.1): its input charge is the search's regex_steps plus the
// replacement's UTF-8 bytes once per match, since sizing and building expand the template per match.
func regexpReplaceText(prog *regexProgram, matchRunes, origRunes, repl []rune, global bool, m *costMeter) (string, error) {
	found, err := prog.replaceMatches(matchRunes, global, m)
	if err != nil {
		return "", err
	}
	m.Charge(costs.ScalarByte * utf8RunesLen(repl) * int64(len(found)))
	if err := m.Guard(); err != nil {
		return "", err
	}
	size := prog.replaceSize(origRunes, repl, found)
	if size > maxResultChars {
		return "", newError(ProgramLimitExceeded, "requested length too large")
	}
	m.Charge(costs.ScalarByte * size)
	if err := m.Guard(); err != nil {
		return "", err
	}
	if err := m.ReserveScalar(size); err != nil {
		return "", err
	}
	return prog.replaceBuild(origRunes, repl, found, size), nil
}

// regexpCaptureArrays is regexp_match / regexp_matches (regex.md §8/§8c): one text[] capture array
// for the first match, or for every non-overlapping match when global; no match gives none. An
// amplifier (cost.md §8.1): nested groups capture the same text once each, so the pattern multiplies
// the subject. The search's regex_steps are its input charge. Each array's exact payload is computed
// from the capture spans and charged as it is sized, so sizing many matches of a many-group pattern
// stops at the ceiling; the sum is reserved before any array is built.
func regexpCaptureArrays(prog *regexProgram, matchRunes, origRunes []rune, global bool, m *costMeter) ([]Value, error) {
	found, err := prog.replaceMatches(matchRunes, global, m)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	utf8At := utf8Offsets(origRunes)
	var size int64
	for _, caps := range found {
		arraySize := prog.captureArraySize(caps, utf8At)
		m.Charge(costs.ScalarByte * arraySize)
		if err := m.Guard(); err != nil {
			return nil, err
		}
		size += arraySize
	}
	if err := m.ReserveScalar(size); err != nil {
		return nil, err
	}
	arrays := make([]Value, len(found))
	for i, caps := range found {
		groups := prog.captureArray(caps, origRunes)
		elems := make([]Value, len(groups))
		for j, g := range groups {
			if g == nil {
				elems[j] = NullValue()
			} else {
				elems[j] = TextValue(*g)
			}
		}
		arrays[i] = ArrayValue(elems)
	}
	return arrays, nil
}

// splitPart is split_part(s, delim, n) (string-functions.md §3): split s on the substring delim and
// return the n-th field (1-based; a negative n counts from the end). An out-of-range field is empty;
// n = 0 traps 22023. An EMPTY delim treats the whole string as one field (strings.Split would
// otherwise split into characters — a cross-core trap). Matches PostgreSQL's split_part.
func splitPart(s, delim string, n int64) (string, error) {
	if n == 0 {
		return "", newError(InvalidParameterValue, "field position must not be zero")
	}
	var fields []string
	if delim == "" {
		fields = []string{s}
	} else {
		fields = strings.Split(s, delim)
	}
	length := int64(len(fields))
	var idx int64
	if n > 0 {
		idx = n - 1
	} else {
		idx = length + n
	}
	if idx < 0 || idx >= length {
		return "", nil
	}
	return fields[idx], nil
}

// chrText is chr(n) (string-functions.md §3): the one-character string for the Unicode code point n.
// PostgreSQL's error split: a negative n traps 22023; 0, a value above U+10FFFF, and a UTF-16
// surrogate (U+D800..U+DFFF) trap 54000.
func chrText(n int64) (string, error) {
	if n < 0 {
		return "", newError(InvalidParameterValue, "character number must be positive")
	}
	if n == 0 {
		return "", newError(ProgramLimitExceeded, "null character not permitted")
	}
	if n > 0x10FFFF {
		return "", newError(ProgramLimitExceeded, fmt.Sprintf("requested character too large for encoding: %d", n))
	}
	if n >= 0xD800 && n <= 0xDFFF {
		return "", newError(ProgramLimitExceeded, fmt.Sprintf("requested character not valid for encoding: %d", n))
	}
	return string(rune(n)), nil
}

// base64Alphabet is the standard RFC 4648 base64 alphabet (string-functions.md §3, encode/decode).
const base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// md5Hex is md5(bytes) (string-functions.md §4): the RFC 1321 digest as 32 lowercase hex digits,
// from the standard library (CLAUDE.md §14 clause 3 — never hand-rolled).
func md5Hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

// sha2Digest is sha224/sha256/sha384/sha512(bytes) (string-functions.md §4): the FIPS 180-4 digest
// at the function's width, from the standard library.
func sha2Digest(f scalarFunc, b []byte) []byte {
	switch f {
	case sfSha224:
		sum := sha256.Sum224(b)
		return sum[:]
	case sfSha256:
		sum := sha256.Sum256(b)
		return sum[:]
	case sfSha384:
		sum := sha512.Sum384(b)
		return sum[:]
	case sfSha512:
		sum := sha512.Sum512(b)
		return sum[:]
	}
	panic("sha2Digest: not a sha2 function")
}

// encodeBytea is encode(bytes, format) (string-functions.md §3): render binary as text. hex = two
// lowercase hex digits per byte; base64 = RFC 4648 wrapped at 76 chars with \n (PostgreSQL's style);
// escape = printable bytes verbatim, 0x00 → \000, backslash doubled, high-bit bytes → \nnn octal. The
// format name is matched ASCII-case-insensitively (PG pg_strcasecmp: 'BASE64' = 'base64'); an
// unrecognized format traps 22023.
func encodeBytea(bytes []byte, format string) (string, error) {
	switch toLowerASCII(format) {
	case "hex":
		var b strings.Builder
		for _, c := range bytes {
			fmt.Fprintf(&b, "%02x", c)
		}
		return b.String(), nil
	case "escape":
		var b strings.Builder
		for _, c := range bytes {
			switch {
			case c == 0x00:
				b.WriteString("\\000")
			case c == 0x5c:
				b.WriteString("\\\\")
			case c >= 0x80:
				fmt.Fprintf(&b, "\\%03o", c)
			default:
				b.WriteByte(c)
			}
		}
		return b.String(), nil
	case "base64":
		return base64EncodeWrapped(bytes), nil
	default:
		return "", newError(InvalidParameterValue, fmt.Sprintf("unrecognized encoding: %q", format))
	}
}

// base64EncodeWrapped is RFC 4648 base64 in PostgreSQL's pg_base64_encode layout: a `\n` after
// every 76 characters of FULL 3-byte groups — including after the last one when the full groups
// end exactly on a 76-character line (57·k input bytes), the newline PG's encoder emits inside its
// loop — and then the padded partial group, which never takes a newline (string-functions.md §3).
func base64EncodeWrapped(bytes []byte) string {
	var out strings.Builder
	full := len(bytes) / 3 * 3
	for i := 0; i < full; i += 3 {
		n := uint32(bytes[i])<<16 | uint32(bytes[i+1])<<8 | uint32(bytes[i+2])
		out.WriteByte(base64Alphabet[(n>>18)&63])
		out.WriteByte(base64Alphabet[(n>>12)&63])
		out.WriteByte(base64Alphabet[(n>>6)&63])
		out.WriteByte(base64Alphabet[n&63])
		if (i/3+1)*4%76 == 0 {
			out.WriteByte('\n')
		}
	}
	if rest := len(bytes) - full; rest > 0 {
		n := uint32(bytes[full]) << 16
		if rest == 2 {
			n |= uint32(bytes[full+1]) << 8
		}
		out.WriteByte(base64Alphabet[(n>>18)&63])
		out.WriteByte(base64Alphabet[(n>>12)&63])
		if rest == 2 {
			out.WriteByte(base64Alphabet[(n>>6)&63])
		} else {
			out.WriteByte('=')
		}
		out.WriteByte('=')
	}
	return out.String()
}

// likeEscapeText is like_escape(pattern, escape) (string-functions.md §3): rewrite a LIKE pattern
// written with the escape character escape into the default-\ form the matcher reads (PostgreSQL's
// MB_do_like_escape), by code point. An empty escape disables escaping (each \ doubled); \ returns
// the pattern unchanged; any other single code point becomes \, with a \ after it a literal
// backslash. An escape of two or more code points traps 22025 (invalid escape string).
func likeEscapeText(pattern, escape string) (string, error) {
	if utf8.RuneCountInString(escape) > 1 {
		return "", newError(InvalidEscapeSequence, "invalid escape string")
	}
	var b strings.Builder
	b.Grow(len(pattern) + 2)
	if escape == "" {
		for _, c := range pattern {
			if c == '\\' {
				b.WriteRune('\\')
			}
			b.WriteRune(c)
		}
		return b.String(), nil
	}
	e, _ := utf8.DecodeRuneInString(escape)
	if e == '\\' {
		return pattern, nil
	}
	afterEscape := false
	for _, c := range pattern {
		switch {
		case c == e && !afterEscape:
			b.WriteRune('\\')
			afterEscape = true
		case c == '\\':
			b.WriteRune('\\')
			if !afterEscape {
				b.WriteRune('\\')
			}
			afterEscape = false
		default:
			b.WriteRune(c)
			afterEscape = false
		}
	}
	return b.String(), nil
}

// quoteLiteralText is quote_literal(s) (string-functions.md §3): wrap s as a SQL string literal —
// single-quoted, each internal ' doubled; if s contains a backslash, each \ is doubled and the
// literal is E-prefixed (matching PostgreSQL). Shared by quote_literal and quote_nullable.
func quoteLiteralText(s string) string {
	hasBackslash := strings.ContainsRune(s, '\\')
	var inner strings.Builder
	for _, c := range s {
		switch c {
		case '\'':
			inner.WriteString("''")
		case '\\':
			inner.WriteString("\\\\")
		default:
			inner.WriteRune(c)
		}
	}
	if hasBackslash {
		return "E'" + inner.String() + "'"
	}
	return "'" + inner.String() + "'"
}

// quoteIdentText is quote_ident(s) (string-functions.md §3), PostgreSQL's quote_identifier: wrap s
// as a SQL identifier — returned unchanged if it is a safe unquoted identifier (^[a-z_][a-z0-9_]*$)
// that is not one of PostgreSQL's quoted (non-unreserved) keywords, else double-quoted with each
// internal " doubled. Shared by quote_ident and format's %I.
func quoteIdentText(s string) string {
	safe := len(s) > 0
	for i := 0; i < len(s) && safe; i++ {
		b := s[i]
		lower := b == '_' || (b >= 'a' && b <= 'z')
		if i == 0 {
			safe = lower
		} else {
			safe = lower || (b >= '0' && b <= '9')
		}
	}
	if safe {
		_, found := slices.BinarySearch(pgQuotedKeywords, s)
		safe = !found
	}
	if safe {
		return s
	}
	var out strings.Builder
	out.WriteByte('"')
	for _, c := range s {
		if c == '"' {
			out.WriteString("\"\"")
		} else {
			out.WriteRune(c)
		}
	}
	out.WriteByte('"')
	return out.String()
}

// decodeText is decode(s, format) (string-functions.md §3): the inverse of encode. hex and base64
// skip a space, tab, newline, or carriage return (hex only between digit pairs); a malformed
// hex/base64 string traps 22023; a malformed escape sequence traps 22P02 (PostgreSQL's split). The
// format name is matched ASCII-case-insensitively (as encode); an unrecognized format traps 22023.
func decodeText(s, format string) ([]byte, error) {
	switch toLowerASCII(format) {
	case "hex":
		return decodeHex([]byte(s))
	case "base64":
		return decodeBase64(s)
	case "escape":
		return decodeEscape([]byte(s))
	default:
		return nil, newError(InvalidParameterValue, fmt.Sprintf("unrecognized encoding: %q", format))
	}
}

// decodeHex is PostgreSQL's hex_decode_safe (decodeHexPairs, shared with bytea hex input): hex
// digit pairs, with a space, tab, newline, or carriage return skipped between pairs; an invalid
// digit (whitespace inside a pair included) or an odd digit count traps 22023.
func decodeHex(bytes []byte) ([]byte, error) {
	b, reason := decodeHexPairs(bytes)
	if reason != "" {
		return nil, newError(InvalidParameterValue, reason)
	}
	return b, nil
}

// decodeBase64 is PostgreSQL's pg_base64_decode (encode.c), a 4-symbol-group state machine over
// the input's code points (string-functions.md §3): a space, tab, newline, or carriage return is
// skipped; every other symbol — an alphabet character or `=` — fills a group of four, and each
// complete group emits its 3 bytes, less one per `=` the FIRST padded group carried. A `=` is legal
// only at group position 2 or 3 the first time (`unexpected "="` otherwise, 22023); once padding
// has begun, later symbols — more `=` or even alphabet characters — are accepted as zero-valued
// filler (`YW=j` → \x61, `YQ==YQ==` → \x6161, exactly as PG). A symbol outside the alphabet is
// `invalid symbol "<c>"` (22023, quoting the whole code point); an input that ends mid-group
// (`YQ`, `YWJ`, `YQ=`) is `invalid base64 end sequence` (22023).
func decodeBase64(s string) ([]byte, error) {
	var out []byte
	var buf uint32
	pos, end := 0, 0
	for _, c := range s {
		var b uint32
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			continue
		case c == '=':
			if end == 0 {
				switch pos {
				case 2:
					end = 1
				case 3:
					end = 2
				default:
					return nil, newError(InvalidParameterValue, `unexpected "=" while decoding base64 sequence`)
				}
			}
		case c >= 'A' && c <= 'Z':
			b = uint32(c - 'A')
		case c >= 'a' && c <= 'z':
			b = uint32(c-'a') + 26
		case c >= '0' && c <= '9':
			b = uint32(c-'0') + 52
		case c == '+':
			b = 62
		case c == '/':
			b = 63
		default:
			return nil, newError(InvalidParameterValue,
				`invalid symbol "`+string(c)+`" found while decoding base64 sequence`)
		}
		buf = buf<<6 | b
		pos++
		if pos == 4 {
			out = append(out, byte(buf>>16))
			if end == 0 || end > 1 {
				out = append(out, byte(buf>>8))
			}
			if end == 0 || end > 2 {
				out = append(out, byte(buf))
			}
			buf, pos = 0, 0
		}
	}
	if pos != 0 {
		return nil, newError(InvalidParameterValue, "invalid base64 end sequence").
			withHint("Input data is missing padding, is truncated, or is otherwise corrupted.")
	}
	return out, nil
}

// decodeEscape (on the input's UTF-8 bytes): \\ → backslash, \nnn (exactly 3 octal digits ≤ 255) →
// that byte, any other byte → itself. A lone/short backslash or an octal > 255 traps 22P02.
func decodeEscape(bytes []byte) ([]byte, error) {
	bad := func() error { return newError(InvalidTextRepresentation, "invalid input syntax for type bytea") }
	oct := func(c byte) (byte, bool) {
		if c >= '0' && c <= '7' {
			return c - '0', true
		}
		return 0, false
	}
	var out []byte
	i := 0
	for i < len(bytes) {
		if bytes[i] != '\\' {
			out = append(out, bytes[i])
			i++
			continue
		}
		if i+1 < len(bytes) && bytes[i+1] == '\\' {
			out = append(out, '\\')
			i += 2
		} else if i+3 < len(bytes) {
			a, aok := oct(bytes[i+1])
			b, bok := oct(bytes[i+2])
			c, cok := oct(bytes[i+3])
			if !aok || !bok || !cok {
				return nil, bad()
			}
			v := uint16(a)*64 + uint16(b)*8 + uint16(c)
			if v > 255 {
				return nil, bad()
			}
			out = append(out, byte(v))
			i += 4
		} else {
			return nil, bad()
		}
	}
	return out, nil
}

// initcapASCII is initcap(s) (string-functions.md §3): uppercase the first character of each word
// and lowercase the rest, where a word is a maximal run of ASCII alphanumerics. jed classifies word
// boundaries by ASCII alphanumerics and folds ASCII case only — deterministic and cross-core
// (full Unicode word classification would risk the cross-core Unicode-version trap). PostgreSQL
// agrees for ASCII input; a non-ASCII letter is treated as a word boundary (a documented divergence).
func initcapASCII(s string) string {
	var b strings.Builder
	wordStart := true
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			b.WriteRune(c)
			wordStart = false
		case c >= 'A' && c <= 'Z':
			if wordStart {
				b.WriteRune(c)
			} else {
				b.WriteRune(c + 32)
			}
			wordStart = false
		case c >= 'a' && c <= 'z':
			if wordStart {
				b.WriteRune(c - 32)
			} else {
				b.WriteRune(c)
			}
			wordStart = false
		default:
			b.WriteRune(c)
			wordStart = true
		}
	}
	return b.String()
}

// satAddInt64 is a + b saturated to the int64 range (only positive overflow can arise where it is
// used, the right operand being non-negative).
func satAddInt64(a, b int64) int64 {
	s := a + b
	if a > 0 && b > 0 && s < 0 {
		return math.MaxInt64
	}
	return s
}

// substrChars is substr(s, start[, count]) over CODE POINTS (string-functions.md §3): 1-based; the
// window [start, start+count) (or [start, ∞) for the 2-arg form) intersected with [1, n]. A start
// ≤ 0 / past the end clips; a NEGATIVE count traps 22011. Matches PostgreSQL's text substr.
func substrChars(s string, start int64, count *int64) (string, error) {
	runes := []rune(s)
	n := int64(len(runes))
	var to int64
	if count != nil {
		if *count < 0 {
			return "", newError(SubstringError, "negative substring length not allowed")
		}
		to = satAddInt64(start, *count)
		if to > n+1 {
			to = n + 1
		}
	} else {
		to = n + 1
	}
	from := start
	if from < 1 {
		from = 1
	}
	if to <= from {
		return "", nil
	}
	return string(runes[from-1 : to-1]), nil
}

// substrBytes is substr(b, start[, count]) over BYTES (string-functions.md §4): substrChars's window
// rule applied to a bytea — [start, start+count) intersected with [1, n], a negative count 22011.
func substrBytes(b []byte, start int64, count *int64) ([]byte, error) {
	n := int64(len(b))
	var to int64
	if count != nil {
		if *count < 0 {
			return nil, newError(SubstringError, "negative substring length not allowed")
		}
		to = satAddInt64(start, *count)
		if to > n+1 {
			to = n + 1
		}
	} else {
		to = n + 1
	}
	from := start
	if from < 1 {
		from = 1
	}
	if to <= from {
		return []byte{}, nil
	}
	return b[from-1 : to-1], nil
}

// getByte is get_byte(b, n) (string-functions.md §4): the 0-based n-th byte as an unsigned integer.
// An index outside [0, len-1] is 2202E with PostgreSQL's exact message (`0..-1` when empty).
func getByte(b []byte, n int64) (int64, error) {
	if n < 0 || n >= int64(len(b)) {
		return 0, newError(ArraySubscriptError,
			fmt.Sprintf("index %d out of valid range, 0..%d", n, int64(len(b))-1))
	}
	return int64(b[n]), nil
}

// byteaIndexError is the 2202E index error the bytea byte/bit accessors share: PostgreSQL's exact
// message, `index n out of valid range, 0..max` (`0..-1` for an empty value).
func byteaIndexError(n, max int64) error {
	return newError(ArraySubscriptError, fmt.Sprintf("index %d out of valid range, 0..%d", n, max))
}

// setByte is set_byte(b, n, v) (string-functions.md §4): a copy of b with the 0-based n-th byte set
// to the low 8 bits of v (PostgreSQL stores the int as an unsigned char: 256 → 0, -1 → 255). An
// index outside [0, len-1] is get_byte's 2202E.
func setByte(b []byte, n, v int64) ([]byte, error) {
	if n < 0 || n >= int64(len(b)) {
		return nil, byteaIndexError(n, int64(len(b))-1)
	}
	out := append([]byte(nil), b...)
	out[n] = byte(v)
	return out, nil
}

// bitAddress is the (byte, bit) address of bit n of a bytea of length bytes for get_bit / set_bit
// (string-functions.md §4): bit n % 8 (least-significant first) of byte n / 8. An index outside
// [0, length*8-1] is 2202E with PostgreSQL's message.
func bitAddress(length int, n int64) (int64, uint, error) {
	bits := int64(length) * 8
	if n < 0 || n >= bits {
		return 0, 0, byteaIndexError(n, bits-1)
	}
	return n / 8, uint(n % 8), nil
}

// getBit is get_bit(b, n) (string-functions.md §4): the 0-based n-th bit as 0 or 1.
func getBit(b []byte, n int64) (int64, error) {
	byteNo, bitNo, err := bitAddress(len(b), n)
	if err != nil {
		return 0, err
	}
	return int64((b[byteNo] >> bitNo) & 1), nil
}

// setBit is set_bit(b, n, v) (string-functions.md §4): a copy of b with the n-th bit set to v. The
// index is checked first (2202E), then v must be 0 or 1 (22023), PostgreSQL's order.
func setBit(b []byte, n, v int64) ([]byte, error) {
	byteNo, bitNo, err := bitAddress(len(b), n)
	if err != nil {
		return nil, err
	}
	if v != 0 && v != 1 {
		return nil, newError(InvalidParameterValue, "new bit must be 0 or 1")
	}
	out := append([]byte(nil), b...)
	if v == 0 {
		out[byteNo] &^= 1 << bitNo
	} else {
		out[byteNo] |= 1 << bitNo
	}
	return out, nil
}

// overlayTailStart is the tail start `start + count` of overlay(s PLACING r FROM start FOR count)
// (string-functions.md §3/§4), checked as PostgreSQL does: a start ≤ 0 is 22011 ("negative substring
// length not allowed", the standard's definition through substring), and a start + count outside
// the int4 range is 22003. The result is substr(s, 1, start-1) || r || substr(s, start+count).
func overlayTailStart(start, count int64) (int64, error) {
	if start <= 0 {
		return 0, newError(SubstringError, "negative substring length not allowed")
	}
	tail := start + count
	// Signed overflow wraps to the wrong sign: both operands share a sign the sum lacks.
	if (start > 0 && count > 0 && tail < 0) || !scalarInt32.InRange(tail) {
		return 0, overflowErr(scalarInt32)
	}
	return tail, nil
}

// overlayChars is overlay over CODE POINTS (string-functions.md §3): s with count characters from
// the 1-based start replaced by r (see overlayTailStart).
func overlayChars(s, r string, start, count int64) (string, error) {
	tail, err := overlayTailStart(start, count)
	if err != nil {
		return "", err
	}
	headLen := start - 1
	head, err := substrChars(s, 1, &headLen)
	if err != nil {
		return "", err
	}
	rest, err := substrChars(s, tail, nil)
	if err != nil {
		return "", err
	}
	return head + r + rest, nil
}

// overlayBytes is overlay over BYTES (string-functions.md §4): overlayChars's splice over a bytea.
func overlayBytes(b, r []byte, start, count int64) ([]byte, error) {
	tail, err := overlayTailStart(start, count)
	if err != nil {
		return nil, err
	}
	headLen := start - 1
	head, err := substrBytes(b, 1, &headLen)
	if err != nil {
		return nil, err
	}
	rest, err := substrBytes(b, tail, nil)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(head)+len(r)+len(rest))
	out = append(out, head...)
	out = append(out, r...)
	return append(out, rest...), nil
}

// trimBytes is btrim/ltrim/rtrim(bytea, bytes) (string-functions.md §4): remove from the chosen
// end(s) the longest run of bytes each present in the set bytes. An empty set trims nothing.
func trimBytes(b, set []byte, doLeft, doRight bool) []byte {
	start, end := 0, len(b)
	if doLeft {
		for start < end && bytes.IndexByte(set, b[start]) >= 0 {
			start++
		}
	}
	if doRight {
		for end > start && bytes.IndexByte(set, b[end-1]) >= 0 {
			end--
		}
	}
	return b[start:end]
}

// leftChars is left(s, n) over CODE POINTS (string-functions.md §3): the first n characters; a
// negative n returns all but the last |n|. Matches PostgreSQL's left.
func leftChars(s string, n int64) string {
	runes := []rune(s)
	length := int64(len(runes))
	var end int64
	if n < 0 {
		end = satAddInt64(length, n)
		if end < 0 {
			end = 0
		}
	} else {
		end = n
		if end > length {
			end = length
		}
	}
	return string(runes[:end])
}

// rightChars is right(s, n) over CODE POINTS (string-functions.md §3): the last n characters; a
// negative n returns all but the first |n|. Matches PostgreSQL's right.
func rightChars(s string, n int64) string {
	runes := []rune(s)
	length := int64(len(runes))
	var start int64
	if n < 0 {
		if n == math.MinInt64 {
			start = length // |n| ≥ length ⇒ skip everything
		} else {
			start = -n
			if start > length {
				start = length
			}
		}
	} else {
		start = length - n
		if start < 0 {
			start = 0
		}
	}
	return string(runes[start:])
}

// widthBucketErr is the 2201G raised by width_bucket for a bad count / equal-or-nonfinite bounds.
func widthBucketErr(detail string) error {
	return newError(InvalidArgumentForWidthBucketFunction, detail)
}

// minScaleOf is the minimum scale that represents d exactly — its display scale minus trailing
// fractional zeros (decimal.md, the shared engine of min_scale/trim_scale). RoundToScale(t-1)
// equals the value iff the digit at scale t is zero (otherwise it rounds, changing the value), so
// the loop stops at the first non-zero fractional digit. Zero → 0.
func minScaleOf(d Decimal) uint32 {
	if d.IsZero() {
		return 0
	}
	t := d.scale
	for t > 0 && d.roundToScale(t-1).Cmp(d) == 0 {
		t--
	}
	return t
}

// widthBucketNumeric is width_bucket over numerics: floor((operand−low)·count/(high−low)) + 1, with
// 0 below low / count+1 at-or-above high, and the reversed (low > high) range. The bucket is an EXACT
// truncated decimal quotient (all-positive in range, so trunc == floor). Returns the raw index (the
// caller range-checks it to int4). count > 0 is checked by the caller.
func widthBucketNumeric(op, low, high Decimal, count int64) (int64, error) {
	cmpBounds := low.Cmp(high)
	if cmpBounds == 0 {
		return 0, widthBucketErr("lower bound cannot equal upper bound")
	}
	countDec := decimalFromInt64(count)
	bucket := func(hiNum, loNum, hiDen, loDen Decimal) (int64, error) {
		// Only the bucket index is a result value; intermediate values may exceed numeric's cap.
		num := hiNum.addUncapped(loNum.negate()).mulExact(countDec)
		den := hiDen.addUncapped(loDen.negate())
		// The quotient lies in [0, count). Exact-product bisection avoids long division
		// over a near-limit decimal denominator.
		left, right := int64(0), count
		for right-left > 1 {
			mid := left + (right-left)/2
			if den.mulExact(decimalFromInt64(mid)).Cmp(num) <= 0 {
				left = mid
			} else {
				right = mid
			}
		}
		return left + 1, nil
	}
	if cmpBounds < 0 { // ascending low < high
		if op.Cmp(low) < 0 {
			return 0, nil
		}
		if op.Cmp(high) >= 0 {
			return satAdd1(count), nil
		}
		return bucket(op, low, high, low)
	}
	// descending low > high
	if op.Cmp(low) > 0 {
		return 0, nil
	}
	if op.Cmp(high) <= 0 {
		return satAdd1(count), nil
	}
	return bucket(low, op, low, high)
}

// widthBucketFloat is width_bucket over f64: the same index in binary64 (a single correctly-rounded
// chain, so cross-core identical). A NaN operand/bound → 2201G; a non-finite bound → 2201G (the
// operand may be ±Inf, handled by the comparisons). Returns the raw index.
func widthBucketFloat(op, low, high float64, count int64) (int64, error) {
	if math.IsNaN(op) || math.IsNaN(low) || math.IsNaN(high) {
		return 0, widthBucketErr("operand, lower bound, and upper bound cannot be NaN")
	}
	if math.IsInf(low, 0) || math.IsInf(high, 0) {
		return 0, widthBucketErr("lower and upper bounds must be finite")
	}
	if low == high {
		return 0, widthBucketErr("lower bound cannot equal upper bound")
	}
	cf := float64(count)
	// The interior bucket (PG width_bucket_float8): floor(fraction · count) + 1, where the fraction
	// is (op − lo) / (hi − lo) for the near bound lo. When hi − lo overflows to ±Infinity (bounds
	// of opposite sign near the f64 limit) the halves are used instead — (op/2 − lo/2) / (hi/2 −
	// lo/2) — which cannot overflow; and a fraction that rounds up to 1.0 is clamped back to
	// `count` (it would otherwise claim the past-the-end bucket for an operand inside the range).
	interior := func(lo, hi float64) (int64, error) {
		var frac float64
		if math.IsInf(hi-lo, 0) {
			frac = (op/2 - lo/2) / (hi/2 - lo/2)
		} else {
			frac = (op - lo) / (hi - lo)
		}
		r := int64(math.Floor(frac*cf)) + 1
		if r > count {
			r = count
		}
		return r, nil
	}
	if low < high {
		if op < low {
			return 0, nil
		}
		if op >= high {
			return satAdd1(count), nil
		}
		return interior(low, high)
	}
	if op > low {
		return 0, nil
	}
	if op <= high {
		return satAdd1(count), nil
	}
	return interior(low, high)
}

// requireNumericOperand requires that an arithmetic operand is numeric (integer or decimal,
// or NULL); any other operand is an error the operator reports as its 42883 (noOperator).
func requireNumericOperand(t resolvedType) error {
	if t.kind == rtBool || t.kind == rtText || t.kind == rtBpchar ||
		t.kind == rtTimestamp || t.kind == rtTimestamptz || t.kind == rtInterval || t.kind == rtDate ||
		t.kind == rtRange || t.kind == rtComposite || t.kind == rtArray ||
		t.kind == rtJson || t.kind == rtJsonb || t.kind == rtJsonPath || t.kind == rtEnum || t.kind == rtHost ||
		isFloatKind(t.kind) {
		// float is handled by the dedicated float branch in resolveBinary BEFORE this is reached;
		// reject here too so any other caller treats it as a non-(int/decimal) operand. A range/
		// composite/array operand is likewise non-numeric (range arithmetic + * - lands in RF4).
		return typeError("arithmetic operators require numeric operands")
	}
	return nil
}

// intervalScaleResult gives the result type of an interval ×÷ number (spec/design/interval.md §5):
// interval * number, number * interval (commute), interval / number → interval. isScale is false
// when no interval is involved (or the op is not * / /). number / interval and interval × interval
// return false and fall to the ±-only temporal rule (which rejects them).
func intervalScaleResult(op binaryOp, lt, rt rtKind) (st scalarType, isScale bool) {
	lIv, rIv := lt == rtInterval, rt == rtInterval
	if !lIv && !rIv {
		return 0, false
	}
	numeric := func(k rtKind) bool { return k == rtInt || k == rtDecimal || k == rtNull }
	switch op {
	case opMul:
		if (lIv && numeric(rt)) || (rIv && numeric(lt)) {
			return scalarInterval, true
		}
	case opDiv:
		if lIv && numeric(rt) {
			return scalarInterval, true
		}
	}
	return 0, false
}

// factorToFraction returns a numeric factor value as an exact fraction (num, den) with den > 0.
func factorToFraction(v Value) (*big.Int, *big.Int, error) {
	if v.kind == ValInt {
		return big.NewInt(v.num), big.NewInt(1), nil
	}
	return parseFactorDecimal(v.decimal().String())
}

// zonelessIntervalShift reports whether a timestamptz ± interval pair (either order) never consults
// the session zone: its interval operand is a constant with zero months and days (a pure
// microsecond shift on the instant), so the expression depends on its arguments only
// (index-dependencies.md). A constant with a calendar field, or any non-constant interval, consults
// the session zone at eval (interval.md §5).
func zonelessIntervalShift(rl, rr *rExpr) bool {
	for _, e := range []*rExpr{rl, rr} {
		if e.kind == reConstInterval && e.cIv.Months == 0 && e.cIv.Days == 0 {
			return true
		}
	}
	return false
}

// temporalArithResult gives the result type of a temporal +/- (spec/design/interval.md §5).
// isTemporal is false when neither operand is temporal (then arithmetic falls through to the
// numeric path); true with a non-nil error is a temporal operand in an unsupported combination (the
// operator's 42883). A NULL operand adopts the other side's temporal type (so `timestamp ± NULL` types as
// timestamp and evaluates to NULL).
func temporalArithResult(op binaryOp, lt, rt rtKind) (st scalarType, isTemporal bool, err error) {
	temporal := func(k rtKind) bool { return k == rtInterval || k == rtTimestamp || k == rtTimestamptz }
	if !temporal(lt) && !temporal(rt) {
		return 0, false, nil
	}
	l, r := lt, rt
	if l == rtNull {
		l = rt
	}
	if r == rtNull {
		r = lt
	}
	switch {
	case (op == opAdd || op == opSub) && l == rtInterval && r == rtInterval:
		return scalarInterval, true, nil
	case op == opAdd && l == rtTimestamp && r == rtInterval,
		op == opAdd && l == rtInterval && r == rtTimestamp,
		op == opSub && l == rtTimestamp && r == rtInterval:
		return scalarTimestamp, true, nil
	case op == opAdd && l == rtTimestamptz && r == rtInterval,
		op == opAdd && l == rtInterval && r == rtTimestamptz,
		op == opSub && l == rtTimestamptz && r == rtInterval:
		return scalarTimestamptz, true, nil
	case op == opSub && l == rtTimestamp && r == rtTimestamp,
		op == opSub && l == rtTimestamptz && r == rtTimestamptz:
		return scalarInterval, true, nil
	default:
		return 0, true, typeError("unsupported operand types for temporal arithmetic")
	}
}

// dateArithResult settles the result type of a date arithmetic operator (spec/design/date.md §6):
// date ± integer → date, integer + date → date (Add commutes; an integer of any width — the
// family covers i16/i32/i64), date − date → i32 (the count of days between, PG's int4), and
// date ± interval → timestamp (the date widens to midnight, then the timestamp ± interval calendar
// shift — PG: date + interval is a timestamp, not a date). interval + date commutes (Add only);
// there is no integer − date nor interval − date. Any other combination involving a date has no
// operator (42883, as in PostgreSQL). A bare untyped NULL partner is NOT adopted — date ± NULL is
// rejected too (PG rejects the ambiguous form too).
func dateArithResult(op binaryOp, lt, rt rtKind) (scalarType, error) {
	switch {
	case op == opAdd && lt == rtDate && rt == rtInt,
		op == opAdd && lt == rtInt && rt == rtDate,
		op == opSub && lt == rtDate && rt == rtInt:
		return scalarDate, nil
	case op == opSub && lt == rtDate && rt == rtDate:
		return scalarInt32, nil
	case op == opAdd && lt == rtDate && rt == rtInterval,
		op == opAdd && lt == rtInterval && rt == rtDate,
		op == opSub && lt == rtDate && rt == rtInterval:
		return scalarTimestamp, nil
	default:
		return 0, typeError("unsupported operand types for date arithmetic")
	}
}

// timeArithResult settles the result type of a time arithmetic operator (spec/design/time.md §6):
// time − time → interval, time ± interval / interval + time → time, date + time / time + date →
// timestamp. A bare NULL partner takes the type PostgreSQL's unknown-literal resolution picks:
// `time + NULL` / `NULL + time` is `time ± interval` (→ time), `time − NULL` / `NULL − time` is
// `time − time` (→ interval). Any other combination has no operator (42883).
func timeArithResult(op binaryOp, lt, rt rtKind) (scalarType, error) {
	switch {
	case op == opSub && lt == rtTime && (rt == rtTime || rt == rtNull),
		op == opSub && lt == rtNull && rt == rtTime:
		return scalarInterval, nil
	case op == opAdd && lt == rtTime && (rt == rtInterval || rt == rtNull),
		op == opAdd && (lt == rtInterval || lt == rtNull) && rt == rtTime,
		op == opSub && lt == rtTime && rt == rtInterval:
		return scalarTime, nil
	case op == opAdd && lt == rtDate && rt == rtTime,
		op == opAdd && lt == rtTime && rt == rtDate:
		return scalarTimestamp, nil
	default:
		return 0, typeError("unsupported operand types for time arithmetic")
	}
}

// classifyComparable requires that a comparison operand pair is comparable
// (spec/types/compare.toml): both numeric (integer and/or decimal — the integer promotes to
// decimal), both text, or both boolean (NULL counts as either). A mixed numeric/text pair, or
// a boolean with a non-boolean, is rejected — comparison is overloaded across these families but
// never compares across them. A rejected pair is a 42804 type error here, which an operator site
// reports as PostgreSQL's 42883 "operator does not exist" (comparisonOperatorError,
// spec/design/error-fields.md §10.2); a row comparison of unequal sizes stays 42804.
func classifyComparable(lt, rt resolvedType) error {
	// json is NOT comparable: PostgreSQL ships no btree/hash operator class for `json`, so jed
	// matches it (spec/design/json.md §5). ANY json comparison — even json × json, json × jsonb,
	// or json × a bare NULL — is 42883 (operator does not exist), distinct from the cross-family
	// 42804 other types use. Must precede the jsonb arms so json × jsonb is 42883.
	// jsonpath (jsonpath.md §1) and a host type registered not comparable (host-types.md §2.3) answer
	// the same way: the rule is the type's `equality = "none"` (layout-classes.md §13.3).
	for _, t := range [2]resolvedType{lt, rt} {
		if !t.equatable() {
			return newError(UndefinedFunction, "operator does not exist: "+rtName(t)+" is not comparable")
		}
	}
	// An enum compares only with a value of its own enum type (or a bare NULL), by sort key. Another
	// enum type or any typed non-enum operand is 42883 — PostgreSQL's "operator does not exist: mood
	// = text" (spec/design/enum.md §6), not jed's cross-family 42804.
	if lt.kind == rtEnum || rt.kind == rtEnum {
		if lt.kind == rtEnum && rt.kind == rtEnum && lt.enum.Name == rt.enum.Name {
			return nil
		}
		if lt.kind == rtNull || rt.kind == rtNull {
			return nil
		}
		return newError(UndefinedFunction, "operator does not exist: "+rtName(lt)+" = "+rtName(rt))
	}
	// jsonb IS comparable — PostgreSQL's total btree order (spec/design/json.md §5) — but only with
	// another jsonb (or a bare NULL). jsonb vs any other family is 42804 (jed's cross-family
	// convention, like uuid/bytea/range; a documented divergence from PG's 42883).
	jsonbL, jsonbR := lt.kind == rtJsonb, rt.kind == rtJsonb
	if jsonbL || jsonbR {
		if (jsonbL && jsonbR) || (jsonbL && rt.kind == rtNull) || (lt.kind == rtNull && jsonbR) {
			return nil
		}
		return typeError("cannot compare a jsonb value with a value of a different type")
	}
	// Composite comparison is element-wise row comparison (spec/design/composite.md §5): two
	// composites are comparable iff they have the SAME field count and each corresponding field
	// pair is itself comparable (recursively — a nested composite recurses here, an anonymous
	// ROW(...) compares against a same-shape named type). A bare NULL is always comparable (the
	// comparison is unknown). A composite vs any non-composite, or a row-size mismatch, or an
	// incomparable field pair, is a 42804.
	compL, compR := lt.kind == rtComposite, rt.kind == rtComposite
	switch {
	case compL && rt.kind == rtNull, lt.kind == rtNull && compR:
		return nil
	case compL && compR:
		a, b := lt.comp.fields, rt.comp.fields
		if len(a) != len(b) {
			// PostgreSQL's row comparison of unequal sizes is a different error (42601), with no
			// operator hint (spec/design/error-fields.md §11.7).
			return newError(DatatypeMismatch, "cannot compare rows of different sizes").noHint()
		}
		for i := range a {
			if err := classifyComparable(a[i].ty, b[i].ty); err != nil {
				return err
			}
		}
		return nil
	case compL || compR:
		return typeError("cannot compare a composite value with a value of a different type")
	}
	// Array comparison is element-wise (spec/design/array.md §5): two arrays are comparable iff
	// they share the SAME element type. Any other pair (i32[] × i64[], f32[] × f64[], i32[] ×
	// decimal[]) is 42883, even where the scalar pair is comparable — PostgreSQL has no
	// cross-element-type array operator. The element pair is still classified, so a json[] stays
	// 42883. A bare NULL is always comparable; an array vs any non-array is 42804.
	arrL, arrR := lt.kind == rtArray, rt.kind == rtArray
	switch {
	case arrL && rt.kind == rtNull, lt.kind == rtNull && arrR:
		return nil
	case arrL && arrR:
		if !resolvedTypeEqual(*lt.elem, *rt.elem) {
			return typeError("cannot compare arrays of different element types")
		}
		return classifyComparable(*lt.elem, *rt.elem)
	case arrL || arrR:
		return typeError("cannot compare an array value with a value of a different type")
	}
	// time compares only within its own family (or with a bare NULL), by the µs count
	// (spec/design/time.md §5). time vs any other family is a 42804; a float / interval / timestamp /
	// date other side reports its own family's message below, the Rust core's arm order.
	if lt.kind == rtTime || rt.kind == rtTime {
		other := rt
		if lt.kind != rtTime {
			other = lt
		}
		switch other.kind {
		case rtTime, rtNull:
			return nil
		case rtFloat32, rtFloat64, rtInterval, rtTimestamp, rtTimestamptz, rtDate:
		default:
			return typeError("cannot compare a time value with a value of a different type")
		}
	}
	// bpchar compares with bpchar (trailing spaces stripped) and with text (the bpchar side promoted
	// to text — compare.toml promote-to-text, bpchar.md §5), or a bare NULL. Any other family is a
	// 42804; a float / interval / timestamp / date / range other side reports its own family's
	// message below, the Rust core's arm order.
	if lt.kind == rtBpchar || rt.kind == rtBpchar {
		other := rt
		if lt.kind != rtBpchar {
			other = lt
		}
		switch other.kind {
		case rtBpchar, rtText, rtNull:
			return nil
		case rtBool, rtInt, rtDecimal, rtHost:
			return typeError("cannot compare a bpchar value with a value of a different type")
		}
	}
	// Boolean compares only with boolean (or NULL); boolean with a number/text is a mismatch.
	boolL, boolR := lt.kind == rtBool, rt.kind == rtBool
	if boolL != boolR && (lt.kind != rtNull && rt.kind != rtNull) {
		return typeError("cannot compare a boolean value with a non-boolean value")
	}
	lNum := lt.kind == rtInt || lt.kind == rtDecimal
	rNum := rt.kind == rtInt || rt.kind == rtDecimal
	if (lNum && rt.kind == rtText) || (lt.kind == rtText && rNum) {
		return typeError("cannot compare a text value with a numeric value")
	}
	// bytea compares only with bytea (or NULL); bytea with a number, text or another host type is a
	// mismatch, reported before the host-type check below.
	byteaL, byteaR := lt.isBytea(), rt.isBytea()
	if byteaL != byteaR && lt.kind != rtNull && rt.kind != rtNull {
		return typeError("cannot compare a bytea value with a non-bytea value")
	}
	// A host type (uuid among them, the preloaded one — host-types.md §2.2) is an island like bytea
	// (layout-classes.md §13.1): it compares only with its own type (an implicit cast reconciles two
	// host types before this check, host-types.md §5.2) or a bare NULL; anything else is jed's
	// cross-family 42804, naming the preloaded operand of a pair if there is one, else the left.
	if lt.kind == rtHost || rt.kind == rtHost {
		if lt.kind == rtHost && rt.kind == rtHost && lt.host.name == rt.host.name {
			return nil
		}
		if lt.kind == rtNull || rt.kind == rtNull {
			return nil
		}
		h := lt.host
		if lt.kind != rtHost || (rt.kind == rtHost && rt.host.preloaded() && !lt.host.preloaded()) {
			h = rt.host
		}
		return typeError("cannot compare a " + h.name + " value with a non-" + h.name + " value")
	}
	// timestamp / timestamptz compare only within their own family (or with NULL). A mixed
	// timestamp × timestamptz pair, or a datetime vs any other family, would need a zone, so
	// it is a 42804 type error (spec/design/timestamp.md §5).
	tsL := lt.kind == rtTimestamp || lt.kind == rtTimestamptz
	tsR := rt.kind == rtTimestamp || rt.kind == rtTimestamptz
	if (tsL || tsR) && lt.kind != rt.kind && lt.kind != rtNull && rt.kind != rtNull {
		return typeError("cannot compare a timestamp value with a value of a different type")
	}
	// interval compares only with itself (or NULL); interval vs any other family is a 42804.
	ivL, ivR := lt.kind == rtInterval, rt.kind == rtInterval
	if ivL != ivR && lt.kind != rtNull && rt.kind != rtNull {
		return typeError("cannot compare an interval value with a value of a different type")
	}
	// date compares only within its own family (or with NULL); date vs any other family —
	// including timestamp, which would need a cast — is a 42804 (date is a strict island,
	// spec/design/date.md §4, a documented PG divergence).
	dateL, dateR := lt.kind == rtDate, rt.kind == rtDate
	if dateL != dateR && lt.kind != rtNull && rt.kind != rtNull {
		return typeError("cannot compare a date value with a value of a different type")
	}
	// float compares only with float (either width promotes — §2) or NULL; float vs any other
	// family (incl. integer/decimal) is a 42804 — float is a strict island requiring an explicit
	// cast (spec/design/float.md §3/§6, a documented PG divergence).
	flL, flR := isFloatKind(lt.kind), isFloatKind(rt.kind)
	if flL != flR && lt.kind != rtNull && rt.kind != rtNull {
		return typeError("cannot compare a float value with a value of a different type")
	}
	// Range comparison is the PG range_cmp total order (spec/design/ranges.md §6). Two ranges are
	// comparable iff they are over the SAME element type — i32range × i32range only, never i32range ×
	// i64range or i32range × i32 (no implicit cross-element range comparison this slice; stricter than
	// the int↔bigint scalar case, so the element resolvedTypes must be EQUAL, not merely comparable). A
	// bare NULL is always comparable.
	rangeL, rangeR := lt.kind == rtRange, rt.kind == rtRange
	switch {
	case rangeL && rt.kind == rtNull, lt.kind == rtNull && rangeR:
		return nil
	case rangeL && rangeR:
		if resolvedTypeEqual(*lt.elem, *rt.elem) {
			return nil
		}
		return typeError("cannot compare ranges of different element types")
	case rangeL || rangeR:
		return typeError("cannot compare a range value with a value of a different type")
	}
	return nil
}

// isAdaptableOperand reports whether e is an adaptable operand — one that takes its type from
// its sibling: an integer, decimal, or string literal, or a bind parameter $N (spec/design/api.md
// §5, float.md §4). NULL and boolean literals do not take a sibling's context. A DECIMAL literal is
// adaptable so it can adopt a FLOAT sibling's context (`f = 1.5`, `f + 0.5`, `0.5 = ANY(fs)` —
// float.md §4); in any other context the decimal resolve arm ignores the context and stays decimal.
func isAdaptableOperand(e exprNode) bool {
	if e.Kind == exprParam {
		return true
	}
	return e.Kind == exprLiteral &&
		(e.Literal.Kind == literalInt || e.Literal.Kind == literalDecimal || e.Literal.Kind == literalText)
}

// decodeByteaLiteral decodes a text value as a bytea value — PostgreSQL's byteain (types.md §13).
// A string that begins with `\x` is the hex input form (parseByteaHex, PostgreSQL's hex_decode_safe:
// whitespace between digit pairs is skipped; malformed hex is a 22P02 with PostgreSQL's message —
// PostgreSQL's code is 22023); any other string is the traditional escape form, decoded exactly as
// decode(s, 'escape') (decodeEscape: `\\` is one backslash, `\nnn` with three octal digits ≤ `\377`
// is one byte, every other byte is itself, and any other backslash is 22P02). Used by a string
// literal adapting to a bytea context (types.md §6), where the trap is deterministic and fires at
// resolve time before any scan, and by the per-row text → bytea cast.
func decodeByteaLiteral(s string) ([]byte, error) {
	if !strings.HasPrefix(s, `\x`) {
		return decodeEscape([]byte(s))
	}
	b, reason := parseByteaHex(s)
	if reason != "" {
		return nil, newError(InvalidTextRepresentation, reason)
	}
	return b, nil
}

// litWhitespace is the ASCII whitespace set trimmed by the int/decimal/bool string coercions —
// EXACTLY Rust's is_ascii_whitespace (space, tab, LF, FF, CR; NO vertical tab), so the three cores
// trim byte-identically (a §8 determinism surface — a Unicode-aware trim would diverge).
const litWhitespace = " \t\n\f\r"

// floatConstFromDecimal builds a float constant from a decimal literal adapting to a float context
// (spec/design/float.md §4): the nearest binary value at the context width, round-ties-to-even. A
// magnitude beyond the width's range traps 22003 at resolve (the §3 finite-overflow rule). The
// decimal is NOT cap-checked first — it is converted directly (a huge literal traps via overflow).
func floatConstFromDecimal(d Decimal, ctx scalarType) (*rExpr, resolvedType, error) {
	if ctx.IsFloat32() {
		f, err := decimalToFloat32(d)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstFloat32, cFloat: float64(f)}, resolvedType{kind: rtFloat32}, nil
	}
	f, err := decimalToFloat64(d)
	if err != nil {
		return nil, resolvedType{}, err
	}
	return &rExpr{kind: reConstFloat64, cFloat: f}, resolvedType{kind: rtFloat64}, nil
}

// coerceStringToComposite coerces a string literal to a named composite type via record_in
// (spec/design/composite.md §8) — the shared engine of `'(…)'::addr` and the `addr '(…)'` typed
// literal. The text is tokenized by parseRecordTokens (nil or a wrong field count → 22P02
// invalid_text_representation, a "malformed record literal" message); then each token is coerced to
// its field's declared type: a NULL token is a typed NULL, a scalar field reuses coerceStringLiteral
// (the same string-literal coercion as a typed literal), and a composite field recurses. The folded
// result is an reRow of the coerced const field nodes, typed as the named composite — the inverse of
// recordOut.
func coerceStringToComposite(text string, ct *compositeType, catalog *engine, iz *inputZone) (*rExpr, resolvedType, error) {
	snap := catalog.readSnap()
	malformed := func() error {
		return newError(InvalidTextRepresentation,
			fmt.Sprintf("malformed record literal: %q for type %s", text, ct.Name))
	}
	tokens, ok := parseRecordTokens(text)
	if !ok || len(tokens) != len(ct.Fields) {
		return nil, resolvedType{}, malformed()
	}
	nodes := make([]*rExpr, len(tokens))
	fields := make([]compositeRField, len(tokens))
	for i := range tokens {
		f := ct.Fields[i]
		switch {
		case tokens[i] == nil:
			// A NULL field: a NULL value, typed by the field's declared type.
			nodes[i] = &rExpr{kind: reConstNull}
			fields[i] = compositeRField{name: f.Name, ty: resolvedTypeOfCol(f.Type, snap)}
		case f.Type.Comp != nil:
			// A nested composite field: the token is its own quoted record literal — recurse.
			nested := snap.compositeType(f.Type.Comp.Name)
			node, ty, err := coerceStringToComposite(*tokens[i], nested, catalog, iz)
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i] = node
			fields[i] = compositeRField{name: f.Name, ty: ty}
		case f.Type.hostPath():
			// A host-typed field reads its token by the type's input (host-types.md §3).
			ht := resolveColType(f.Type, snap.types, snap.enums).Host
			v, err := parseHost(ht, *tokens[i])
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i] = &rExpr{kind: reConstHost, cHost: v}
			fields[i] = compositeRField{name: f.Name, ty: resolvedTypeOfCol(f.Type, snap)}
		case f.Type.Enum != nil:
			// An enum field reads its token by enum_in (spec/design/enum.md §2).
			et := snap.enumType(f.Type.Enum.Name)
			l, err := et.parse(*tokens[i])
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i] = &rExpr{kind: reConstEnum, cEnum: l}
			fields[i] = compositeRField{name: f.Name, ty: resolvedType{kind: rtEnum, enum: et}}
		case f.Type.Array != nil:
			// An array-typed field (spec/design/array.md §12): the token is an array text literal,
			// coerced through array_in against the element type — the same path a bare `'{…}'::T[]`
			// cast uses, one level down, with the field's element typmod applied as a scalar field's
			// is (array.md §13). Folds to a constant array.
			elemCol := resolveColType(*f.Type.Array, snap.types, snap.enums)
			val, err := coerceStringToArray(*tokens[i], elemCol, iz)
			if err != nil {
				return nil, resolvedType{}, err
			}
			if val, err = castArrayTypmod(val, fieldTypmod(&f)); err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i] = valueToRExpr(val)
			fields[i] = compositeRField{name: f.Name, ty: resolvedTypeOfCol(f.Type, snap)}
		case f.Type.Range != nil:
			// A range-typed field: the token is a range text literal, coerced through range_in — the
			// same path a bare `'[1,5)'::i32range` cast uses.
			desc, ok := rangeForElement(f.Type.Range.Scalar)
			if !ok {
				panic("a range field's element always has a range type")
			}
			node, ty, err := coerceStringToRangeExpr(*tokens[i], desc, iz)
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i] = node
			fields[i] = compositeRField{name: f.Name, ty: ty}
		default:
			node, ty, err := coerceStringLiteral(*tokens[i], f.Type.Scalar, fieldTypmod(&f), iz)
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i] = node
			fields[i] = compositeRField{name: f.Name, ty: ty}
		}
	}
	return &rExpr{kind: reRow, sargs: nodes},
		resolvedType{kind: rtComposite, comp: &compositeRType{named: true, name: ct.Name, fields: fields}}, nil
}

// coerceStringLiteral coerces a string literal's content to the named scalar target at resolve —
// the shared engine of the `type 'string'` typed literal and CAST(<string literal> AS target)
// (spec/design/grammar.md §36, types.md §5). Every scalar is reachable: the string-native types
// parse by their own input, text is identity, and int/decimal/boolean are the cast from text
// admitted only for a literal operand. 22P02 malformed / 22003 out of range / the type's parse
// code. typmod (decimal only) re-scales the result.
// coerceStringToRangeExpr coerces a range text literal to a constant range expression
// ('[1,5)'::i32range / i32range '[1,5)'): parse, coerce each bound to the element type, then
// canonicalize (spec/design/ranges.md §4/§5). Folds to a reConstRange. Malformed → 22P02;
// lower>upper → 22000; a canonicalize overflow → 22003.
// resolveContainerAssign resolves an UPDATE (or ON CONFLICT DO UPDATE, or INSERT … VALUES expression
// slot) assignment RHS against a RANGE, ARRAY, or COMPOSITE column. It mirrors INSERT's value
// adaptation (ranges.md §5 / array.md §7 / composite.md §8): a bare string literal adapts to the
// container via range_in / array_in / record_in, a bare NULL is the typed NULL, a ROW(…) constructor
// assigned to a composite coerces field-by-field to the composite's field types (composite.md §12,
// PostgreSQL's record → composite assignment coercion), and any other expression must resolve to the
// SAME container type (matching element / the same named composite) else 42804 — except an anonymous
// record that is not a ROW(…) constructor (a CASE, a subquery, a derived column), which is
// PostgreSQL's 42846 "cannot cast type record to addr".
func resolveContainerAssign(s *scope, col catColumn, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, error) {
	return resolveContainerAssignAs(s, col, e, ag, params, assignInsert)
}

// resolveContainerUpdate is resolveContainerAssign for an UPDATE-style assignment (UPDATE SET, ON
// CONFLICT DO UPDATE, MERGE UPDATE): a host column's type mismatch is the built-in scalar
// assignment's "cannot assign a value to column …" (layout-classes.md §13.1).
func resolveContainerUpdate(s *scope, col catColumn, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, error) {
	return resolveContainerAssignAs(s, col, e, ag, params, assignUpdate)
}

// assignKind is the statement a container assignment serves: it picks the type-mismatch message a
// host column reports, the one a built-in column reports in the same place (layout-classes.md §13.1).
type assignKind int

const (
	assignInsert  assignKind = iota // INSERT VALUES / SELECT: "column … but expression is of type …"
	assignUpdate                    // UPDATE SET and its kin: "cannot assign a value to column …"
	assignDefault                   // DEFAULT / GENERATED: "… but default expression is of type …", unlocated
)

func resolveContainerAssignAs(s *scope, col catColumn, e exprNode, ag *aggCtx, params *paramTypes, kind assignKind) (*rExpr, error) {
	node, err := resolveContainerAssignWith(s, col.Type, col.Name, e, ag, params, kind)
	if err != nil {
		return nil, err
	}
	// An assigned value folds like any other expression (planner.md §3.7).
	return foldConstants(s, node), nil
}

// rowCoercion is how a ROW(…) constructor's fields coerce to a named composite's field types
// (spec/design/composite.md §12): by the ASSIGNMENT rule of a stored column (each field must be
// assignable to its field type, the value coerced at store), or by an EXPLICIT ::type cast (each field
// explicitly cast to its field type) — PostgreSQL's coerce_record_to_complex under the assignment and
// explicit coercion contexts.
type rowCoercion int

const (
	rowCoercionAssign rowCoercion = iota
	rowCoercionExplicit
)

// recordCastError is the 42846 cannot_coerce "cannot cast type record to T" a record → named-composite
// coercion raises, as PostgreSQL does (composite.md §8/§12).
func recordCastError(typeName, detail string) *EngineError {
	msg := "cannot cast type record to " + typeName
	if detail != "" {
		msg += ": " + detail
	}
	return newError(CannotCoerce, msg).noHint()
}

// resolveRowToComposite coerces a ROW(…) (or bare (a, b, …)) constructor's field expressions to the
// named composite ct (spec/design/composite.md §12), recursing for a nested composite field (a nested
// ROW(…) coerces one level down). The field count must equal the type's (42846 otherwise). Under
// rowCoercionAssign each field resolves with its field type as the literal hint and must be assignable
// to it — a scalar field by the column assignment rule, a container field by resolveContainerAssignTy
// — and the value is coerced when stored. Under rowCoercionExplicit each field is explicitly cast to
// its field type (the scalar / container cast surface), so the row's values carry the target types at
// eval. Returns an reRow typed as the named composite.
func resolveRowToComposite(s *scope, items []exprNode, ct *compositeType, mode rowCoercion, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if len(items) != len(ct.Fields) {
		which := "input has too many columns"
		if len(items) < len(ct.Fields) {
			which = "input has too few columns"
		}
		return nil, resolvedType{}, recordCastError(ct.Name, which)
	}
	nodes := make([]*rExpr, len(items))
	for i, item := range items {
		f := ct.Fields[i]
		switch {
		case mode == rowCoercionExplicit:
			typeName, tm := fieldCastTarget(f)
			cast := exprNode{Kind: exprCast, Cast: &castExpr{Inner: item, TypeName: typeName, TypeMod: tm}}
			node, _, err := resolve(s, cast, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i] = node
		case f.Type.isScalar():
			target := f.Type.Scalar
			node, ty, err := resolve(s, item, &target, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			// A host value stores into a field through a registered assignment or implicit cast
			// (host-types.md §5.2).
			node, ty, _ = hostAssignToScalar(s, node, ty, target, params)
			if !assignableTo(ty, target) {
				return nil, resolvedType{}, positionError(recordCastError(ct.Name,
					"field "+f.Name+" is of type "+f.Type.CanonicalName()+" but expression is of type "+rtName(ty)),
					exprLocation(item))
			}
			nodes[i] = node
		default:
			node, err := resolveContainerAssignTy(s, f.Type, f.Name, item, ag, params)
			if err != nil {
				// A container field that does not coerce fails the whole record → composite coercion:
				// PostgreSQL's 42846 cannot_coerce, not the column-level 42804.
				if ee, ok := err.(*EngineError); ok && ee.State == DatatypeMismatch {
					ee.State = CannotCoerce
				}
				return nil, resolvedType{}, err
			}
			nodes[i] = node
		}
	}
	return &rExpr{kind: reRow, sargs: nodes}, resolvedTypeOfCol(compositeT(ct.Name), s.catalog.readSnap()), nil
}

// fieldCastTarget is the cast target (type name + modifier) naming a composite field's declared type —
// the exprCast an explicit ROW(…)::type cast applies to that field: a scalar's canonical name (with its
// numeric(p,s), varchar(n), or timestamp/interval modifier), a composite's name, an array's T[], a range's name.
func fieldCastTarget(f compositeField) (string, *typeMod) {
	var tm *typeMod
	switch {
	case f.Decimal != nil && f.Decimal.Precision > 0:
		prec, scale := int64(f.Decimal.Precision), int64(f.Decimal.Scale)
		tm = &typeMod{Precision: &prec, Scale: &scale}
	case f.VarcharLen != nil:
		n := int64(*f.VarcharLen)
		tm = &typeMod{Precision: &n}
	case f.Temporal != nil:
		tm = &typeMod{IntervalFields: f.Temporal.Fields}
		if f.Temporal.Precision != noTemporalPrecision {
			p := int64(f.Temporal.Precision)
			tm.Precision = &p
		}
	case hostTypmodOf(f.Type) != nil:
		// A host typmod is spelled back as read: typmod_in cannot be run backwards (host-types.md §2.5).
		tm = &typeMod{HostTypmod: hostTypmodOf(f.Type)}
	}
	return f.Type.CanonicalName(), tm
}

// resolveContainerAssignTy is resolveContainerAssign over a bare container type and the name its
// errors cite — shared by a column (UPDATE / DO UPDATE / an INSERT expression slot) and a composite
// field one ROW(…) level down (resolveRowToComposite).
func resolveContainerAssignTy(s *scope, colTy dataType, colName string, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, error) {
	return resolveContainerAssignWith(s, colTy, colName, e, ag, params, assignInsert)
}

// resolveContainerDefault is resolveContainerAssignTy for a DEFAULT or a generation expression.
func resolveContainerDefault(s *scope, colTy dataType, colName string, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, error) {
	return resolveContainerAssignWith(s, colTy, colName, e, ag, params, assignDefault)
}

func resolveContainerAssignWith(s *scope, colTy dataType, colName string, e exprNode, ag *aggCtx, params *paramTypes, kind assignKind) (*rExpr, error) {
	snap := s.catalog.readSnap()
	colRT := resolvedTypeOfCol(colTy, snap)
	// A bare string literal adapts to the container context (the same string-adapts-to-context rule
	// the cast and INSERT VALUES paths use).
	if e.Kind == exprLiteral && e.Literal != nil && e.Literal.Kind == literalText {
		if colTy.IsRange() {
			elem, _ := colTy.RangeElement()
			desc, ok := rangeForElement(elem.Scalar)
			if !ok {
				panic("a range column's element always has a range type")
			}
			iz := s.catalog.inputZone()
			node, _, err := coerceStringToRangeExpr(e.Literal.Str, desc, iz)
			params.noteInputZone(iz)
			return node, positionError(err, e.Pos)
		}
		if colTy.IsHost() {
			// A host column reads the literal by the type's input (host-types.md §3).
			return hostLiteralConst(colRT.host, e)
		}
		if colTy.IsEnum() {
			// An enum column reads the literal by enum_in (spec/design/enum.md §2).
			l, err := colRT.enum.parse(e.Literal.Str)
			if err != nil {
				return nil, positionError(err, e.Pos)
			}
			return &rExpr{kind: reConstEnum, cEnum: l}, nil
		}
		if colTy.IsComposite() {
			ct := snap.compositeType(colTy.Comp.Name)
			if ct == nil {
				panic("a composite column's type exists in the catalog")
			}
			iz := s.catalog.inputZone()
			node, _, err := coerceStringToComposite(e.Literal.Str, ct, s.catalog, iz)
			if err != nil {
				return nil, positionError(err, e.Pos)
			}
			params.noteInputZone(iz)
			return node, nil
		}
		// array
		iz := s.catalog.inputZone()
		val, err := coerceStringToArray(e.Literal.Str, resolveColType(*colTy.Array, snap.types, snap.enums), iz)
		if err != nil {
			return nil, positionError(err, e.Pos)
		}
		params.noteInputZone(iz)
		return valueToRExpr(val), nil
	}
	if e.Kind == exprLiteral && e.Literal != nil && e.Literal.Kind == literalNull {
		return &rExpr{kind: reConstNull}, nil
	}
	// A bind parameter assigned to a container column takes the column's type (api.md §5).
	if e.Kind == exprParam {
		ct := resolveColType(colTy, snap.types, snap.enums)
		node, _, err := resolveParamNode(s, e, &ct, colRT, params)
		return node, err
	}
	// A ROW(…) constructor assigned to a composite coerces field-by-field (composite.md §12).
	if colTy.IsComposite() && e.Kind == exprRow {
		ct := snap.compositeType(colTy.Comp.Name)
		if ct == nil {
			panic("a composite column's type exists in the catalog")
		}
		node, _, err := resolveRowToComposite(s, e.RowItems, ct, rowCoercionAssign, ag, params)
		return node, err
	}
	// For an array column over a SCALAR element, pass the element type as the hint so a bare
	// `ARRAY[1,2]` constructor adapts its literal elements to the column's element type (the same
	// adaptation `col = ARRAY[…]` uses — without it, bare int literals would type as i64 and miss a
	// narrower i32[]/i16[] column). A range gets no scalar hint (its bare-literal form was handled
	// above; other forms self-describe their element).
	var hint *scalarType
	if colTy.IsArray() {
		if es, ok := colTy.Array.AsScalar(); ok {
			hint = &es
		} else if colTy.Array.IsBytea() {
			// A bytea element keeps the hint it had as a scalar element before bytea was a
			// preloaded type (layout-classes.md §13.7 item 7): a bare literal element reads by
			// byteain. A uuid[] column passes none, as before.
			es := scalarBytea
			hint = &es
		}
	}
	node, ty, err := resolve(s, e, hint, ag, params)
	if err != nil {
		return nil, err
	}
	if ty.kind == rtNull {
		return node, nil // a NULL-typed expression (e.g. a CASE that may be NULL)
	}
	// An anonymous record that is not a ROW(…) constructor (a CASE over rows, a scalar subquery, a
	// derived column) has no field expressions to coerce — PostgreSQL's "cannot cast type record to
	// addr" (composite.md §12).
	if colTy.IsComposite() && ty.kind == rtComposite && !ty.comp.named {
		return nil, positionError(recordCastError(colTy.Comp.Name, ""), exprLocation(e))
	}
	if !containerAssignable(ty, colRT) {
		// A registered assignment or implicit cast converts the value (host-types.md §5.2), as a
		// database's catalog cast does (builtin-registration.md D12b).
		if node, ok := hostAssignCast(s, node, ty, colRT); ok {
			return node, nil
		}
	}
	if colRT.kind == rtHost && !containerAssignable(ty, colRT) {
		switch kind {
		case assignUpdate:
			return nil, positionError(assignmentError("cannot assign a value to column "+colName+" of type "+colTy.CanonicalName()), exprLocation(e))
		case assignDefault:
			return nil, assignmentError("column " + colName + " is of type " + colTy.CanonicalName() + " but default expression is of type " + rtName(ty))
		}
	}
	if !containerAssignable(ty, colRT) {
		return nil, positionError(assignmentError("column "+colName+" is of type "+colTy.CanonicalName()+
			" but expression is of type "+rtName(ty)), exprLocation(e))
	}
	return node, nil
}

// containerAssignable reports whether a resolved RHS type is assignable to a range/array/composite
// column type. Ranges require the SAME element scalar (i32range ⇍ i64range — no implicit
// cross-element range conversion, matching the comparison rule, ranges.md §6); an array of a
// built-in scalar element assigns when its element does (assignableTo — PostgreSQL's array
// coercion, element by element: i32[] into i64[], i64[] into i32[] with 22003 per element, f64[]
// into f32[]; array.md §5), and any other array requires structurally equal element types; a
// composite requires the same named composite (composite.md §12). A NULL RHS is handled by the
// caller.
func containerAssignable(rhs, col resolvedType) bool {
	if rhs.kind != col.kind {
		return false
	}
	switch col.kind {
	case rtRange:
		re, rok := resolvedRangeElementScalar(rhs.elem)
		ce, cok := resolvedRangeElementScalar(col.elem)
		return rok && cok && re == ce
	case rtArray:
		if isNumericKind(rhs.elem.kind) && isNumericKind(col.elem.kind) {
			return assignableTo(*rhs.elem, resolvedToScalarMust(*col.elem))
		}
		return resolvedTypeEqual(rhs, col)
	case rtComposite, rtEnum, rtHost:
		return resolvedTypeEqual(rhs, col)
	default:
		return false
	}
}

// isNumericKind reports an integer, decimal or float resolved kind: the array elements whose arrays
// assign element by element (containerAssignable).
func isNumericKind(k rtKind) bool {
	return k == rtInt || k == rtDecimal || k == rtFloat32 || k == rtFloat64
}

// resolvedToScalarMust is the scalar of a numeric resolved type (isNumericKind).
func resolvedToScalarMust(t resolvedType) scalarType {
	st, _ := resolvedToScalar(t)
	return st
}

func coerceStringToRangeExpr(text string, desc rangeDesc, iz *inputZone) (*rExpr, resolvedType, error) {
	val, err := coerceStringToRange(text, desc, iz)
	if err != nil {
		return nil, resolvedType{}, err
	}
	elemRT := resolvedTypeOf(elementScalar(desc))
	return &rExpr{kind: reConstRange, cRange: val}, resolvedType{kind: rtRange, elem: &elemRT}, nil
}

// coerceStringToRange parses a range text literal and coerces its bounds to the element type,
// producing a canonical RangeVal (spec/design/ranges.md §4). Shared by the cast / typed-literal paths.
func coerceStringToRange(text string, desc rangeDesc, iz *inputZone) (*RangeVal, error) {
	parsed, err := parseRangeText(text)
	if err != nil {
		return nil, err
	}
	if parsed.empty {
		return emptyRangeVal(), nil
	}
	elem := elementScalar(desc)
	coerceBound := func(b *string) (*Value, error) {
		if b == nil {
			return nil, nil
		}
		v, err := coerceStringLiteralToValue(*b, elem, iz)
		if err != nil {
			return nil, err
		}
		return &v, nil
	}
	lower, err := coerceBound(parsed.lower)
	if err != nil {
		return nil, err
	}
	upper, err := coerceBound(parsed.upper)
	if err != nil {
		return nil, err
	}
	return finalizeRange(desc, lower, upper, parsed.lowerInc, parsed.upperInc)
}

func coerceStringLiteral(s string, target scalarType, tm typmod, iz *inputZone) (*rExpr, resolvedType, error) {
	decTypmod := tm.Decimal
	varcharLen := tm.VarcharLen
	switch target {
	case scalarBytea:
		b, err := decodeByteaLiteral(s)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return byteaConst(b), byteaRT, nil
	case scalarUuid:
		// The preloaded type the uuid family names: its input (host-types.md §2.2).
		v, err := parseHost(uuidHostType, s)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstHost, cHost: v}, uuidRT, nil
	// A timestamp(p) target rounds the parsed value (timestamp.md §8); a qualified interval target
	// reads the text under its qualifier and cuts it (interval.md §6.1).
	case scalarTimestamp:
		m, err := parseTimestamp(s)
		if err == nil {
			m, err = adjustTimestampTypmod(m, tm.Temporal)
		}
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstTimestamp, cInt: m}, resolvedType{kind: rtTimestamp}, nil
	case scalarTimestamptz:
		// An offset-less string reads in the session zone (timezones.md §9.3).
		m, err := iz.parseTimestamptz(s)
		if err == nil {
			m, err = adjustTimestampTypmod(m, tm.Temporal)
		}
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstTimestamptz, cInt: m}, resolvedType{kind: rtTimestamptz}, nil
	case scalarInterval:
		iv, err := parseIntervalTypmod(s, tm.Temporal)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstInterval, cIv: iv}, resolvedType{kind: rtInterval}, nil
	case scalarDate:
		d, err := parseDate(s)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstDate, cInt: int64(d)}, resolvedType{kind: rtDate}, nil
	case scalarTime:
		// A time(p) target rounds the parsed value (time.md §4).
		t, err := parseTime(s)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstTime, cInt: adjustTimeTypmod(t, tm.Temporal)}, resolvedType{kind: rtTime}, nil
	case scalarJson:
		// `json '…'` / CAST('…' AS json) — validate well-formedness, store the bytes verbatim
		// (spec/design/json.md §4); malformed → 22P02.
		if err := validateJSON(s); err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstJson, cText: s}, resolvedType{kind: rtJson}, nil
	case scalarJsonb:
		// `jsonb '…'` / CAST('…' AS jsonb) — parse + canonicalize (numbers→decimal, keys deduped +
		// sorted — §2); malformed → 22P02.
		node, err := jsonbIn(s)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstJsonb, cJsonb: &node}, resolvedType{kind: rtJsonb}, nil
	case scalarJsonPath:
		// '…'::jsonpath / jsonpath '…' — compile (P1a structural subset) + store the canonical
		// normalized text. Malformed → 42601; an unsupported (valid-PG) construct → 0A000.
		var prop *propertyTable
		if iz != nil {
			prop = iz.prop
		}
		jp, err := compile(s, prop)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstJsonPath, cText: jp.Render()}, resolvedType{kind: rtJsonPath}, nil
	case scalarText:
		// text 'x' is identity — the string IS the value. A varchar(n) 'x' typed literal /
		// CAST('x' AS varchar(n)) silently truncates to n code points (the explicit-cast rule,
		// spec/design/types.md §15) — no 22001 at resolve.
		cText := s
		if varcharLen != nil {
			cText = truncateToChars(s, int(*varcharLen))
		}
		return &rExpr{kind: reConstText, cText: cText}, resolvedType{kind: rtText}, nil
	case scalarBpchar:
		// char(n) 'x' / 'x'::char(n) pads or cuts to n (the explicit-cast rule, bpchar.md §3); an
		// unbounded bpchar keeps the string.
		cText := s
		if varcharLen != nil {
			cText = bpcharCastToLen(s, int(*varcharLen))
		}
		return &rExpr{kind: reConstBpchar, cText: cText}, resolvedType{kind: rtBpchar}, nil
	case scalarBool:
		v, err := parseBoolLiteral(s)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstBool, cBool: v}, resolvedType{kind: rtBool}, nil
	case scalarDecimal:
		d, err := parseDecimalLiteral(s)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if decTypmod != nil {
			d, err = d.coerceToTypmod(uint32(decTypmod.Precision), int32(decTypmod.Scale))
		} else {
			d, err = d.checkCap()
		}
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstDecimal, cDec: d}, resolvedType{kind: rtDecimal}, nil
	case scalarFloat64:
		f, err := parseFloatLiteral(s, scalarFloat64)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstFloat64, cFloat: f}, resolvedType{kind: rtFloat64}, nil
	case scalarFloat32:
		f, err := parseFloatLiteral(s, scalarFloat32)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstFloat32, cFloat: f}, resolvedType{kind: rtFloat32}, nil
	default: // Int16 / Int32 / Int64
		n, err := parseIntLiteral(s, target)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reConstInt, cInt: n}, resolvedType{kind: rtInt, intTy: target}, nil
	}
}

// radixPrefix is the radix a 0x/0o/0b prefix at s[p:] names (16 / 8 / 2), or 10 when none does.
func radixPrefix(s string, p int) int {
	if p+1 >= len(s) || s[p] != '0' {
		return 10
	}
	switch s[p+1] {
	case 'x', 'X':
		return 16
	case 'o', 'O':
		return 8
	case 'b', 'B':
		return 2
	}
	return 10
}

// radixDigitIn is the value of s[p] as a digit of radix base, or -1 (also past the end).
func radixDigitIn(s string, p, base int) int {
	if p >= len(s) {
		return -1
	}
	return radixDigitValue(s[p], base)
}

// parseIntLiteral parses a string's content as a signed integer of type ty — the text→integer
// coercion for INTEGER '42' / CAST('42' AS int) and every other integer input (grammar.md §36).
// Exactly PostgreSQL's pg_strtoint16/32/64: surrounding whitespace skipped, an optional +/-, then
// decimal digits or a 0x/0o/0b radix prefix and its digits, with single '_' separators between
// digits (1_000, 0x_ff; never leading in decimal, trailing, or doubled). A magnitude that
// overflows while the digits are read traps 22003 at once (so '99999999999x' is out of range, as
// in PostgreSQL); a malformed string is 22P02; a value read in full outside ty's range is 22003.
func parseIntLiteral(s string, ty scalarType) (int64, error) {
	invalid := func() error {
		return newError(InvalidTextRepresentation,
			"invalid input syntax for type "+ty.CanonicalName()+": \""+s+"\"")
	}
	p := 0
	for p < len(s) && isPGSpace(s[p]) {
		p++
	}
	neg := p < len(s) && s[p] == '-'
	if neg || (p < len(s) && s[p] == '+') {
		p++
	}
	base := radixPrefix(s, p)
	if base != 10 {
		p += 2
	}
	// The unsigned magnitude of ty's minimum, 2^(bits-1): the largest magnitude any sign admits.
	limit := uint64(-(ty.Min() + 1)) + 1
	first := p
	var mag uint64
	for {
		if d := radixDigitIn(s, p, base); d >= 0 {
			if mag > limit/uint64(base) {
				return 0, overflowErr(ty)
			}
			mag = mag*uint64(base) + uint64(d)
			p++
		} else if p < len(s) && s[p] == '_' {
			// A decimal number may not start with '_'; every '_' must be followed by a digit.
			if base == 10 && p == first {
				return 0, invalid()
			}
			p++
			if radixDigitIn(s, p, base) < 0 {
				return 0, invalid()
			}
		} else {
			break
		}
	}
	if p == first {
		return 0, invalid()
	}
	for p < len(s) && isPGSpace(s[p]) {
		p++
	}
	if p != len(s) {
		return 0, invalid()
	}
	if neg {
		if mag > limit {
			return 0, overflowErr(ty)
		}
		return -int64(mag-1) - 1, nil
	}
	if mag > limit-1 {
		return 0, overflowErr(ty)
	}
	return int64(mag), nil
}

// parseFloatLiteral parses a string literal's content as a float of width ty — the text→float
// coercion for float '1.5e10' / CAST('Infinity' AS f64) (spec/design/float.md §4, the float8in
// spellings). Accepts: trimmed ASCII whitespace, then either a finite numeric (optional sign,
// decimal digits with an optional point and optional e-notation) OR a case-insensitive special
// word — `Infinity`/`+Infinity`/`-Infinity`/`inf`/`+inf`/`-inf`/`NaN`. Malformed → 22P02; a finite
// value outside the width's range → 22003. Returns the value as a f64 (a f32 result is the
// f64 of the binary32 value). NO hex floats / underscores (a documented PG-input narrowing,
// cross-core determinism — like the int/decimal literals).
func parseFloatLiteral(s string, ty scalarType) (float64, error) {
	t := strings.Trim(s, litWhitespace)
	tn := ty.CanonicalName()
	invalid := func() error {
		return newError(InvalidTextRepresentation,
			"invalid input syntax for type "+tn+": \""+s+"\"")
	}
	// Special words (case-insensitive), with an optional leading sign on the infinities.
	lower := toLowerASCII(t)
	sign := 1.0
	body := lower
	if rest, ok := strings.CutPrefix(lower, "-"); ok {
		sign, body = -1.0, rest
	} else if rest, ok := strings.CutPrefix(lower, "+"); ok {
		body = rest
	}
	switch body {
	case "infinity", "inf":
		return math.Inf(int(sign)), nil
	case "nan":
		// NaN carries no sign in jed's total order; a leading sign is accepted and ignored (PG).
		// Use jed's canonical NaN pattern (NOT math.NaN(), whose low payload bit 0x…001 differs from
		// the Rust/TS cores) so a literal NaN is cross-core byte-identical in memory and on disk
		// (spec/design/float.md §3/§10).
		return canonicalNaN64(), nil
	}
	// Finite numeric: validate the grammar by hand (reject Go's hex-float / underscore / "inf"
	// shapes already handled above), then parse with strconv (correctly rounded at the width).
	if !validFloatNumeric(t) {
		return 0, invalid()
	}
	bits := 64
	if ty.IsFloat32() {
		bits = 32
	}
	f, err := strconv.ParseFloat(t, bits)
	if err != nil {
		// strconv only errors here on RANGE for a syntactically-valid number (validFloatNumeric
		// already gated syntax) → a finite value beyond the width's range traps 22003 (§4).
		return 0, overflowErr(ty)
	}
	if math.IsInf(f, 0) {
		// A finite numeric that rounded to ±Inf is out of range (22003), not a literal Infinity.
		return 0, overflowErr(ty)
	}
	if f == 0 && floatTextHasNonzeroDigit(t) {
		// A non-zero numeric that rounded to 0 at the width underflowed: out of range (22003), as
		// PG's float8in / float4in (strconv does not report ERANGE on underflow — float.md §4).
		return 0, overflowErr(ty)
	}
	if bits == 32 {
		return float64(float32(f)), nil
	}
	return f, nil
}

// floatTextHasNonzeroDigit reports whether a validFloatNumeric mantissa (the text before any
// e/E) holds a non-zero digit — i.e. the literal names a non-zero value, so a parse to 0 is an
// underflow rather than a spelled zero (`0e-400`, `0.000`).
func floatTextHasNonzeroDigit(t string) bool {
	for i := 0; i < len(t); i++ {
		switch c := t[i]; {
		case c == 'e' || c == 'E':
			return false
		case c >= '1' && c <= '9':
			return true
		}
	}
	return false
}

// validFloatNumeric reports whether t is a well-formed FINITE float numeric: an optional sign,
// then digits with an optional single '.' (a digit on at least one side) and an optional
// e-notation exponent (e/E, optional sign, ≥1 digit). No special words, no hex, no underscores.
func validFloatNumeric(t string) bool {
	if t == "" {
		return false
	}
	if t[0] == '+' || t[0] == '-' {
		t = t[1:]
	}
	mantissa, expPart, hasExp := t, "", false
	if i := strings.IndexAny(t, "eE"); i >= 0 {
		mantissa, expPart, hasExp = t[:i], t[i+1:], true
	}
	intPart, fracPart, hasDot := strings.Cut(mantissa, ".")
	if hasDot && strings.Contains(fracPart, ".") {
		return false
	}
	if !allASCIIDigits(intPart) || !allASCIIDigits(fracPart) {
		return false
	}
	if intPart == "" && fracPart == "" {
		return false // a lone "." or "" mantissa
	}
	if hasExp {
		e := expPart
		if len(e) > 0 && (e[0] == '+' || e[0] == '-') {
			e = e[1:]
		}
		if e == "" || !allASCIIDigits(e) {
			return false
		}
	}
	return true
}

// parseDecimalLiteral parses a string's content as a decimal — the text→decimal coercion for
// NUMERIC '1.5' / CAST('1.5' AS numeric) and every other decimal input (grammar.md §36).
// PostgreSQL's numeric_in: surrounding whitespace skipped, an optional sign, then either a
// 0x/0o/0b radix integer (numeric '0x10' is 16) or ASCII digits with at most one '.' (a digit
// after a leading '.'), optional scientific e-notation (numeric '1.5e3' → 1500), and single '_'
// separators between digits (1_000.000_1; not next to the '.', leading, trailing, or doubled). The
// decimal form builds the SAME (digits, scale) the lexer feeds DecimalFromDigitsScale (via the
// shared decimalFromParts), so NUMERIC 'x' is byte-identical to writing x. NO NaN / Infinity
// (22P02 — jed's decimal is always finite, a documented PG divergence). Caller applies typmod /
// cap-check.
func parseDecimalLiteral(s string) (Decimal, error) {
	invalid := func() (Decimal, error) {
		return Decimal{}, newError(InvalidTextRepresentation,
			"invalid input syntax for type numeric: \""+s+"\"")
	}
	at := func(k int) byte {
		if k < len(s) {
			return s[k]
		}
		return 0
	}
	p := 0
	for p < len(s) && isPGSpace(s[p]) {
		p++
	}
	neg := at(p) == '-'
	if neg || at(p) == '+' {
		p++
	}
	// Every finite numeric starts with a digit or a '.' (anything else is PostgreSQL's NaN /
	// Infinity, which jed's decimal does not have).
	if !isDigitByte(at(p)) && at(p) != '.' {
		return invalid()
	}
	var value Decimal
	if base := radixPrefix(s, p); base != 10 {
		p += 2
		first := p
		var digits []byte
		for {
			if radixDigitIn(s, p, base) >= 0 {
				digits = append(digits, s[p])
				p++
			} else if at(p) == '_' {
				p++
				if radixDigitIn(s, p, base) < 0 {
					return invalid()
				}
			} else {
				break
			}
		}
		if p == first {
			return invalid()
		}
		d, err := decimalFromRadixDigits(neg, string(digits), base)
		if err != nil {
			return Decimal{}, err
		}
		value = d
	} else {
		var intPart, frac []byte
		haveDP := false
		if at(p) == '.' {
			haveDP = true
			p++
		}
		if !isDigitByte(at(p)) {
			return invalid()
		}
		for {
			c := at(p)
			if isDigitByte(c) {
				if haveDP {
					frac = append(frac, c)
				} else {
					intPart = append(intPart, c)
				}
				p++
			} else if c == '.' {
				// A second '.', or a '_' right after the '.', is malformed.
				if haveDP || at(p+1) == '_' {
					return invalid()
				}
				haveDP = true
				p++
			} else if c == '_' {
				p++
				if !isDigitByte(at(p)) {
					return invalid()
				}
			} else {
				break
			}
		}
		hasExp := false
		var exp int64
		if at(p) == 'e' || at(p) == 'E' {
			p++
			eneg := at(p) == '-'
			if eneg || at(p) == '+' {
				p++
			}
			if !isDigitByte(at(p)) {
				return invalid()
			}
			// Clamp the magnitude to expLimit while accumulating (keeps it in i64 and bounds the
			// coefficient the shared builder may materialize).
			for {
				c := at(p)
				if isDigitByte(c) {
					if exp < expLimit {
						exp = min(exp*10+int64(c-'0'), expLimit)
					}
					p++
				} else if c == '_' {
					p++
					if !isDigitByte(at(p)) {
						return invalid()
					}
				} else {
					break
				}
			}
			if eneg {
				exp = -exp
			}
			hasExp = true
		}
		digits, scale := decimalFromParts(string(intPart), string(frac), hasExp, exp)
		value = decimalFromDigitsScale(neg, digits, scale)
	}
	for p < len(s) && isPGSpace(s[p]) {
		p++
	}
	if p != len(s) {
		return invalid()
	}
	return value, nil
}

// parseBoolLiteral parses a string literal's content as a boolean — the text→boolean coercion for
// BOOLEAN 'true' / CAST('t' AS boolean) (grammar.md §36). Matches PostgreSQL's boolin: trimmed
// ASCII whitespace, case-insensitive; t/tr/tru/true, y/ye/yes, on, 1 → true and f/fa/fal/fals/
// false, n/no, of/off, 0 → false (every unambiguous prefix of a word — `of` is `off`'s; `o` alone
// is ambiguous); anything else 22P02.
func parseBoolLiteral(s string) (bool, error) {
	switch toLowerASCII(strings.Trim(s, litWhitespace)) {
	case "t", "tr", "tru", "true", "y", "ye", "yes", "on", "1":
		return true, nil
	case "f", "fa", "fal", "fals", "false", "n", "no", "of", "off", "0":
		return false, nil
	default:
		return false, newError(InvalidTextRepresentation,
			"invalid input syntax for type boolean: \""+s+"\"")
	}
}

// allASCIIDigits reports whether every byte of s is an ASCII digit (empty → true, so callers
// guard emptiness separately). Used by the int/decimal string coercions — ASCII '0'..'9' only,
// never Unicode digits (a §8 determinism surface).
func allASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// promote is the promotion-tower result type of two arithmetic operands: the
// higher-ranked integer type, or i64 when both are untyped NULLs.
func promote(a, b resolvedType) scalarType {
	ax, aok := intType(a)
	bx, bok := intType(b)
	switch {
	case aok && bok:
		if ax.Rank() >= bx.Rank() {
			return ax
		}
		return bx
	case aok:
		return ax
	case bok:
		return bx
	default:
		return scalarInt64
	}
}

func requireBool(t resolvedType, msg string) error {
	if t.kind == rtInt || t.kind == rtText || t.kind == rtBpchar || t.kind == rtDecimal ||
		t.kind == rtTimestamp || t.kind == rtTimestamptz || t.kind == rtInterval || t.kind == rtDate ||
		t.kind == rtRange || t.kind == rtJson || t.kind == rtJsonb || t.kind == rtJsonPath || t.kind == rtEnum || t.kind == rtHost {
		return typeError(msg)
	}
	return nil
}

// requireTextOrNull: LIKE requires both operands be text (or a bare NULL literal, which is
// comparable with anything and makes the result NULL at eval). A non-text operand is rejected: the
// operator reports its 42883 (spec/design/grammar.md §22).
func requireTextOrNull(t resolvedType) error {
	if t.kind == rtText || t.kind == rtNull {
		return nil
	}
	return typeError("LIKE requires text operands")
}

// arrayToStringValue is array_to_string(a, sep [, null_string]) (array-functions.md §15): the
// elements of a in row-major order (any dimensionality), each rendered as its type's output text,
// joined by sep; a NULL element is skipped, or written as null_string when that is given and
// non-NULL. A NULL array or separator is NULL; an empty array is ”. An amplifier (cost.md §8.1):
// the input array is charged, each element rendered (a finite timestamptz in the session zone, one
// timezone unit each), the exact UTF-8 size computed and capped at maxResultChars (54000), then
// charged and reserved before the result is joined.
func arrayToStringValue(vals []Value, zone zoneRef, m *costMeter) (Value, error) {
	if vals[0].kind == ValNull || vals[1].kind == ValNull {
		return NullValue(), nil
	}
	a := vals[0].arrayVal()
	sep := vals[1].str()
	hasNull := len(vals) > 2 && vals[2].kind != ValNull
	nullString := ""
	if hasNull {
		nullString = vals[2].str()
	}
	m.Charge(costs.ScalarByte * memPayloadBytes(vals[0]))
	if err := m.Guard(); err != nil {
		return Value{}, err
	}
	var zoned int64
	for _, e := range a.Elements {
		zoned += e.zoneRenderCount()
	}
	if zoned > 0 {
		m.Charge(costs.Timezone * zoned)
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
	}
	// Render the printed items (each bounded by its input), then size the joined result: the items'
	// UTF-8 bytes plus one separator between each adjacent pair.
	items := make([]string, 0, len(a.Elements))
	var size int64
	for _, e := range a.Elements {
		var item string
		switch {
		case e.kind == ValNull && !hasNull:
			continue
		case e.kind == ValNull:
			item = nullString
		case e.kind == ValBool:
			// PostgreSQL's boolout spelling, not the bool → text cast's true/false.
			item = "f"
			if e.boolVal() {
				item = "t"
			}
		default:
			s, err := e.renderIn(zone)
			if err != nil {
				return Value{}, err
			}
			item = s
		}
		size += int64(len(item))
		items = append(items, item)
	}
	if len(items) > 1 {
		size += int64(len(items)-1) * int64(len(sep))
	}
	if size > maxResultChars {
		return Value{}, newError(ProgramLimitExceeded, "requested length too large")
	}
	m.Charge(costs.ScalarByte * size)
	if err := m.Guard(); err != nil {
		return Value{}, err
	}
	if err := m.ReserveScalar(size); err != nil {
		return Value{}, err
	}
	return TextValue(strings.Join(items, sep)), nil
}

// stringToArrayValue is string_to_array(s, sep [, null_string]) (array-functions.md §15): s split
// at each non-overlapping occurrence of sep, left to right, as a one-dimensional text[]. A NULL sep
// splits s into its characters; an empty sep keeps s whole; an empty s is the empty array. A piece
// equal to a non-NULL null_string becomes a NULL element. A NULL s is NULL. Not charged beyond the
// call's operator_eval: the pieces partition s (cost.md §8.1).
func stringToArrayValue(vals []Value) Value {
	if vals[0].kind == ValNull {
		return NullValue()
	}
	s := vals[0].str()
	hasNull := len(vals) > 2 && vals[2].kind != ValNull
	if s == "" {
		return arrayValueOf(emptyArray())
	}
	var pieces []string
	switch {
	case vals[1].kind == ValNull:
		for _, r := range s {
			pieces = append(pieces, string(r))
		}
	case vals[1].str() == "":
		pieces = []string{s}
	default:
		pieces = strings.Split(s, vals[1].str())
	}
	elems := make([]Value, len(pieces))
	for i, p := range pieces {
		if hasNull && p == vals[2].str() {
			elems[i] = NullValue()
		} else {
			elems[i] = TextValue(p)
		}
	}
	return ArrayValue(elems)
}
