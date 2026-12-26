package jed

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// numIdentStart reports whether c is a PostgreSQL identifier-start byte (scan.l ident_start:
// [A-Za-z\x80-\xff_]). Used only to detect an identifier glued to a numeric literal (trailing
// junk, grammar.md §4).
func numIdentStart(c byte) bool {
	return isASCIILetter(c) || c == '_' || c >= 0x80
}

// isASCIILetter reports whether c is an ASCII letter.
func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// numIdentLen is the length of the PostgreSQL identifier (ident_start ident_cont*, where
// ident_cont adds digits and '$') starting at b[p]; 0 when none starts there.
func numIdentLen(b []byte, p int) int {
	if p >= len(b) || !numIdentStart(b[p]) {
		return 0
	}
	q := p + 1
	for q < len(b) && (numIdentStart(b[q]) || isDigitByte(b[q]) || b[q] == '$') {
		q++
	}
	return q - p
}

// radixDigitValue is c's value as a digit of radix base (2, 8, 10, or 16), or -1.
func radixDigitValue(c byte, base int) int {
	v := -1
	switch {
	case c >= '0' && c <= '9':
		v = int(c - '0')
	case c >= 'a' && c <= 'f':
		v = int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		v = int(c-'A') + 10
	}
	if v >= base {
		return -1
	}
	return v
}

// isRadixDigitAt reports whether b[p] is a digit of radix base.
func isRadixDigitAt(b []byte, p, base int) bool {
	return p < len(b) && radixDigitValue(b[p], base) >= 0
}

// digitRunEnd is the end of the radix-base digit run (_? digit)* starting at b[p] — a '_' counts
// only when a digit follows it (PostgreSQL's hexinteger tail; a decinteger caller first checks its
// leading digit).
func digitRunEnd(b []byte, p, base int) int {
	for {
		if isRadixDigitAt(b, p, base) {
			p++
		} else if p < len(b) && b[p] == '_' && isRadixDigitAt(b, p+1, base) {
			p += 2
		} else {
			return p
		}
	}
}

// stripUnderscores is text without its '_' digit separators.
func stripUnderscores(text string) string {
	return strings.ReplaceAll(text, "_", "")
}

// integerToken is an integer literal's token from its radix-base digits ('_' separators allowed).
// A magnitude <= 2^63 is a tokInt carried unsigned (i64 cannot hold 2^63, reachable as -(2^63) =
// i64's minimum). A larger one is PostgreSQL's numeric constant: a tokDecimal at scale 0 (types.md
// §6, grammar.md §4); a radix value beyond the numeric cap is 22003.
func integerToken(digits string, base int) (token, error) {
	var n uint64
	for k := 0; k < len(digits); k++ {
		if digits[k] == '_' {
			continue
		}
		d := uint64(radixDigitValue(digits[k], base))
		if n > ((uint64(1)<<63)-d)/uint64(base) {
			plain := stripUnderscores(digits)
			if base == 10 {
				return token{Kind: tokDecimal, Word: strings.TrimLeft(plain, "0")}, nil
			}
			dec, err := decimalFromRadixDigits(false, plain, base)
			if err != nil {
				return token{}, err
			}
			return token{Kind: tokDecimal, Word: magToDecimalStr(dec.limbs)}, nil
		}
		n = n*uint64(base) + d
	}
	return token{Kind: tokInt, Int: n}, nil
}

// scanNumber scans the numeric literal starting at sql[start] (a digit, or a '.' followed by a
// digit) with PostgreSQL's scan.l rules (grammar.md §4): a decimal integer digit (_? digit)*; a
// radix integer 0x/0o/0b (_? digit)+ (a bare 0x / 0x_ is "invalid hexadecimal integer"); a decimal
// with a '.' and/or an exponent [eE][+-]?decinteger. Any identifier character glued to the end
// (123abc, 1_, 0x1g, 1e), or an exponent sign with no digit (1e+), is "trailing junk after numeric
// literal". 1.. is the integer 1 followed by the .. (rescanned). Returns the token and the byte
// offset just past it. All errors are 42601.
func scanNumber(sql string, b []byte, start int) (token, int, error) {
	at := func(k int) byte {
		if k < len(b) {
			return b[k]
		}
		return 0
	}
	junk := func(end int) error {
		return newError(SyntaxError, fmt.Sprintf("trailing junk after numeric literal at or near \"%s\"", sql[start:end]))
	}
	// A radix integer: 0x… / 0o… / 0b….
	if at(start) == '0' {
		base, name := 0, ""
		switch at(start + 1) {
		case 'x', 'X':
			base, name = 16, "hexadecimal"
		case 'o', 'O':
			base, name = 8, "octal"
		case 'b', 'B':
			base, name = 2, "binary"
		}
		if base != 0 {
			end := digitRunEnd(b, start+2, base)
			// 0 followed by an identifier is the longest junk reading (scan.l integer_junk).
			junkEnd := start + 1 + numIdentLen(b, start+1)
			if end > start+2 {
				if junkEnd > end {
					return token{}, 0, junk(junkEnd)
				}
				tok, err := integerToken(sql[start+2:end], base)
				if err != nil {
					return token{}, 0, err
				}
				return tok, end, nil
			}
			failEnd := start + 2
			if at(start+2) == '_' {
				failEnd++
			}
			if junkEnd > failEnd {
				return token{}, 0, junk(junkEnd)
			}
			return token{}, 0, newError(SyntaxError, fmt.Sprintf("invalid %s integer at or near \"%s\"", name, sql[start:failEnd]))
		}
	}
	// A decimal integer part (empty for a leading-dot decimal .5).
	intEnd := start
	if isDigitByte(at(start)) {
		intEnd = digitRunEnd(b, start, 10)
	}
	end := intEnd
	frac, hasFrac := "", false
	if at(intEnd) == '.' {
		if at(intEnd+1) == '.' {
			// scan.l numericfail: 1.. is the integer, and the .. is rescanned.
			tok, err := integerToken(sql[start:intEnd], 10)
			if err != nil {
				return token{}, 0, err
			}
			return tok, intEnd, nil
		}
		fracStart := intEnd + 1
		end = fracStart
		if isDigitByte(at(fracStart)) {
			// A fraction is a decinteger: it starts with a digit (a `_` right after the `.` is junk).
			end = digitRunEnd(b, fracStart, 10)
		}
		frac, hasFrac = sql[fracStart:end], true
	}
	// An optional exponent [eE][+-]?decinteger; a bare e is junk below, e+ with no digit is junk
	// here (scan.l realfail).
	var exp int64
	hasExp := false
	if at(end) == 'e' || at(end) == 'E' {
		neg := at(end+1) == '-'
		signed := neg || at(end+1) == '+'
		digitsStart := end + 1
		if signed {
			digitsStart++
		}
		if isDigitByte(at(digitsStart)) {
			expEnd := digitRunEnd(b, digitsStart, 10)
			// Clamp the magnitude to expLimit while accumulating (keeps it in i64 and bounds the
			// coefficient the shared builder may materialize).
			for k := digitsStart; k < expEnd; k++ {
				if b[k] != '_' && exp < expLimit {
					exp = min(exp*10+int64(b[k]-'0'), expLimit)
				}
			}
			if neg {
				exp = -exp
			}
			hasExp = true
			end = expEnd
		} else if signed {
			return token{}, 0, junk(digitsStart)
		}
	}
	if glued := numIdentLen(b, end); glued > 0 {
		return token{}, 0, junk(end + glued)
	}
	intPart := stripUnderscores(sql[start:intEnd])
	if !hasFrac && !hasExp {
		tok, err := integerToken(intPart, 10)
		if err != nil {
			return token{}, 0, err
		}
		return tok, end, nil
	}
	digits, scale := decimalFromParts(intPart, stripUnderscores(frac), hasExp, exp)
	return token{Kind: tokDecimal, Word: digits, Int: uint64(scale)}, end, nil
}

// maxParamIndex is the largest bind-parameter index a statement may name (`$65535`, spec/design/api.md
// §5): PostgreSQL's wire-protocol limit on the parameters of one statement. A fixed, cross-core-
// identical bound, like maxExprDepth — the parameter table a statement allocates is sized by its
// largest index, so the bound is what keeps `SELECT $4294967295` from allocating four billion slots.
const maxParamIndex = 65535

// Lex tokenizes sql into tokens terminated by TokEof (CLAUDE.md §5: parsers are
// per-language, not codegen'd). Integer literals may carry a leading '-'. Errors are
// structured (SQLSTATE 42601 syntax error).
//
// This is the stored-text entry point (a view body, a CHECK expression, a rename rewrite), so an
// error carries no position: it would point into text the host never wrote
// (spec/design/error-fields.md §10.1).
func lex(sql string) ([]token, error) {
	tokens, _, err := lexWithPositions(sql)
	if err != nil {
		var e *EngineError
		if errors.As(err, &e) {
			e.Position = 0
		}
		return nil, err
	}
	return tokens, nil
}

// lexWithPositions is lex, also returning each token's 1-based **character** position in sql
// (spec/design/error-fields.md §10.1), index-aligned with the tokens. TokEof's position is one past
// the last character — PostgreSQL's "at end of input". An error carries the position of the lexeme
// being scanned (spec/design/error-fields.md §10.2).
func lexWithPositions(sql string) ([]token, []int32, error) {
	// The text is checked as a whole before it is scanned, as PostgreSQL verifies a query string's
	// encoding before parsing it (pg_verifymbstr): an invalid UTF-8 sequence or a NUL byte anywhere —
	// in a string literal, a quoted identifier, or between tokens — is 22021, naming the first bad
	// sequence's bytes, with no position (spec/design/types.md §11). The scan below copies literal
	// and identifier bytes raw, so this is what keeps every text value and name the engine stores
	// valid UTF-8 without NUL; a host string parameter is checked the same way at bind (api.md §5).
	if _, err := decodeUTF8Text(sql); err != nil {
		return nil, nil, err
	}
	var starts []int
	tokStart := 0
	tokens, err := lexRaw(sql, &starts, &tokStart)
	if err != nil {
		var e *EngineError
		if errors.As(err, &e) {
			e.withPosition(charPositions(sql, []int{tokStart})[0])
		}
		return nil, nil, err
	}
	return tokens, charPositions(sql, starts), nil
}

// charPositions converts ascending byte offsets into sql to 1-based character positions in one pass.
// A character is a code point: count the bytes that are not UTF-8 continuation bytes.
func charPositions(sql string, starts []int) []int32 {
	out := make([]int32, 0, len(starts))
	b, chars := 0, int32(0)
	for _, s := range starts {
		for b < s {
			if sql[b]&0xC0 != 0x80 {
				chars++
			}
			b++
		}
		out = append(out, chars+1)
	}
	return out
}

// charCount is the number of characters (code points, by the charPositions rule) in s.
func charCount(s string) int32 {
	n := int32(0)
	for i := 0; i < len(s); i++ {
		if s[i]&0xC0 != 0x80 {
			n++
		}
	}
	return n
}

// isOpChar reports whether c is one of PostgreSQL's operator characters (scan.l op_chars:
// ~ ! @ # ^ & | ` ? + - * / % < > =).
func isOpChar(c byte) bool {
	switch c {
	case '~', '!', '@', '#', '^', '&', '|', '`', '?', '+', '-', '*', '/', '%', '<', '>', '=':
		return true
	}
	return false
}

// maxOperatorLength is the longest operator a statement may spell: PostgreSQL's NAMEDATALEN - 1
// bytes (grammar.md §4).
const maxOperatorLength = 63

// scanOperator returns the end of the operator starting at sql[start] (an operator character that
// does not start a comment) — PostgreSQL's {operator} rule (scan.l, grammar.md §4): the longest run
// of operator characters, cut before the first `/*` or `--` inside it; then, when the run is longer
// than one character and ends in `+` or `-`, those trailing signs are given back one by one unless
// the run holds one of ~ ! @ # ^ & | ` ? % (so `*-` is `*` then `-`, while `@-` stays one
// operator). An operator longer than maxOperatorLength is 42601.
func scanOperator(sql string, start int) (int, error) {
	end := start + 1
	for end < len(sql) && isOpChar(sql[end]) {
		p, q := sql[end-1], sql[end]
		if (p == '/' && q == '*') || (p == '-' && q == '-') {
			end--
			break
		}
		end++
	}
	if end-start > 1 && (sql[end-1] == '+' || sql[end-1] == '-') {
		if !strings.ContainsAny(sql[start:end], "~!@#^&|`?%") {
			for end-start > 1 && (sql[end-1] == '+' || sql[end-1] == '-') {
				end--
			}
		}
	}
	if end-start > maxOperatorLength {
		return 0, newError(SyntaxError, fmt.Sprintf("operator too long at or near \"%s\"", sql[start:end]))
	}
	return end, nil
}

// isOperatorSymbol reports whether symbol lexes as exactly one operator token (grammar.md §4): a run
// of operator characters that starts no comment, is cut nowhere by PostgreSQL's rule, and is not
// `=>` (the named-argument arrow). What a host may name in an operator registration.
func isOperatorSymbol(symbol string) bool {
	if symbol == "" || symbol == "=>" || strings.HasPrefix(symbol, "--") || strings.HasPrefix(symbol, "/*") {
		return false
	}
	for i := 0; i < len(symbol); i++ {
		if !isOpChar(symbol[i]) {
			return false
		}
	}
	end, err := scanOperator(symbol, 0)
	return err == nil && end == len(symbol)
}

// placedOperatorTokens maps the operator spellings the grammar places (the comparisons, the
// arithmetic operators, `=>`, and the symbols jed ranks — grammar.ebnf) to their tokens. `!=` is
// `<>`.
var placedOperatorTokens = map[string]tokenKind{
	"+": tokPlus, "-": tokMinus, "*": tokStar, "/": tokSlash, "%": tokPercent,
	"=": tokEq, "<": tokLt, ">": tokGt, "<=": tokLe, ">=": tokGe, "<>": tokNe, "!=": tokNe,
	"=>": tokFatArrow, "||": tokConcat, "@>": tokContains, "@?": tokJsonPathExists,
	"@@": tokJsonPathMatch, "<@": tokContainedBy, "&&": tokOverlaps, "<<": tokStrictlyLeft,
	">>": tokStrictlyRight, "&<": tokNotExtendRight, "&>": tokNotExtendLeft, "-|-": tokAdjacent,
	"->": tokArrow, "->>": tokArrowText, "#>": tokHashArrow, "#>>": tokHashArrowText,
	"?": tokQuestion, "?|": tokQuestionPipe, "?&": tokQuestionAmp, "#-": tokHashMinus,
	"~": tokTilde, "~*": tokTildeStar, "!~": tokBangTilde, "!~*": tokBangTildeStar,
}

// operatorToken is the token for an operator spelling: the token the grammar places for it, else a
// generic operator.
func operatorToken(sym string) token {
	if k, ok := placedOperatorTokens[sym]; ok {
		return token{Kind: k}
	}
	return token{Kind: tokOp, Word: sym}
}

// lexRaw is the lexer proper: it appends each token's start byte offset to starts, and keeps
// tokStart at the byte where the lexeme being scanned began, so the caller can position an error.
func lexRaw(sql string, starts *[]int, tokStart *int) ([]token, error) {
	b := []byte(sql)
	i := 0
	var tokens []token
	// Indices of the `U&'…'` / `U&"…"` tokens, decoded after the scan (applyUnicodeEscapes).
	var unicodeEscapes []int

	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	isAlpha := func(c byte) bool {
		return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	}

	for i < len(b) {
		// The previous iteration's tokens started at its tokStart; this one's start at i.
		for len(*starts) < len(tokens) {
			*starts = append(*starts, *tokStart)
		}
		*tokStart = i
		c := b[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		case c == ',':
			tokens = append(tokens, token{Kind: tokComma})
			i++
		case c == '(':
			tokens = append(tokens, token{Kind: tokLParen})
			i++
		case c == ')':
			tokens = append(tokens, token{Kind: tokRParen})
			i++
		case c == '[':
			tokens = append(tokens, token{Kind: tokLBracket})
			i++
		case c == ']':
			tokens = append(tokens, token{Kind: tokRBracket})
			i++
		case c == '-' && i+1 < len(b) && b[i+1] == '-':
			// `--` starts a line comment running to the end of the line; comments are whitespace
			// (grammar.md §33). Two hyphens ALWAYS start a comment outside a string, even abutting a
			// token (`1--2` is `1` — PG behavior); inside an operator run the run is cut before them
			// (scanOperator).
			i += 2
			for i < len(b) && b[i] != '\n' && b[i] != '\r' {
				i++
			}
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			// `/*` starts a block comment; blocks NEST (PG / the SQL standard), so a depth counter
			// tracks open/close pairs. End of input at depth >= 1 is 42601 (grammar.md §33). A `*/`
			// with no opener is NOT comment syntax: it is an operator run, the generic operator `*/`.
			i += 2
			depth := 1
			for depth > 0 {
				if i+1 >= len(b) {
					return nil, newError(SyntaxError, "unterminated /* comment")
				}
				switch {
				case b[i] == '/' && b[i+1] == '*':
					depth++
					i += 2
				case b[i] == '*' && b[i+1] == '/':
					depth--
					i += 2
				default:
					i++
				}
			}
		case isOpChar(c):
			// An operator: PostgreSQL's {operator} rule (grammar.md §4), then the token the grammar
			// places for that spelling, else a generic operator.
			end, err := scanOperator(sql, i)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, operatorToken(sql[i:end]))
			i = end
		case c == ':':
			// `::` is the PostgreSQL typecast operator (grammar.md §37), scanned greedily as one
			// token; a lone `:` is the array-slice separator a[m:n] (array.md §6).
			if i+1 < len(b) && b[i+1] == ':' {
				tokens = append(tokens, token{Kind: tokDoubleColon})
				i += 2
			} else {
				tokens = append(tokens, token{Kind: tokColon})
				i++
			}
		case c == '\'':
			// Single-quoted string literal (the text type). `''` is an embedded single
			// quote; backslash is an ordinary character (standard_conforming_strings,
			// spec/design/types.md §11 — only an E'…' token reads escapes). The input is valid
			// UTF-8 and `'` is ASCII (never a UTF-8 continuation byte), so copying raw bytes
			// between quotes preserves UTF-8 validity.
			i++ // consume the opening quote
			sb, closed := scanQuotedBody(b, &i, '\'')
			if !closed {
				return nil, newError(SyntaxError, "unterminated string literal")
			}
			tokens = append(tokens, token{Kind: tokStr, Word: string(sb)})
		case c == '"':
			// Double-quoted identifier (spec/design/grammar.md §3): the name VERBATIM (case-sensitive,
			// any UTF-8), `""` an embedded double quote. `"` is ASCII, so copying raw bytes between
			// quotes preserves UTF-8 validity.
			i++ // consume the opening quote
			sb, closed := scanQuotedBody(b, &i, '"')
			if !closed {
				return nil, newError(SyntaxError, "unterminated quoted identifier")
			}
			// A zero-length delimited identifier is a syntax error (PostgreSQL's rule,
			// spec/design/grammar.md §3).
			if len(sb) == 0 {
				return nil, newError(SyntaxError, "zero-length delimited identifier")
			}
			// The identifier-length gate applies to a quoted name too, measured on its decoded
			// UTF-8 bytes (spec/design/cost.md §7).
			if len(sb) > maxIdentifierLength {
				return nil, nameTooLongError()
			}
			tokens = append(tokens, token{Kind: tokQuotedIdent, Word: string(sb)})
		case (c == 'e' || c == 'E') && i+1 < len(b) && b[i+1] == '\'':
			// An escape string constant `E'…'` (grammar.md §3), decoded here: downstream it is a plain
			// text literal, so stored text renders the decoded value.
			i += 2 // consume `E` and the opening quote
			sb, err := scanEscapeBody(b, &i, tokStart)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, token{Kind: tokStr, Word: sb})
		case (c == 'u' || c == 'U') && i+2 < len(b) && b[i+1] == '&' && (b[i+2] == '\'' || b[i+2] == '"'):
			// A Unicode-escape string `U&'…'` or identifier `U&"…"` (grammar.md §3). The body is
			// scanned exactly like its plain form (`''` / `""` doubled) and kept RAW here;
			// applyUnicodeEscapes decodes it once the whole input is lexed, because an optional
			// `UESCAPE '<c>'` after it chooses the escape character.
			quote := b[i+2]
			i += 3 // consume `U&` and the opening quote
			sb, closed := scanQuotedBody(b, &i, quote)
			if !closed {
				if quote == '\'' {
					return nil, newError(SyntaxError, "unterminated string literal")
				}
				return nil, newError(SyntaxError, "unterminated quoted identifier")
			}
			// The zero-length check precedes decoding (PostgreSQL's order); every escape decodes
			// to at least one character, so a non-empty body never decodes empty.
			if quote == '"' && len(sb) == 0 {
				return nil, newError(SyntaxError, "zero-length delimited identifier")
			}
			unicodeEscapes = append(unicodeEscapes, len(tokens))
			if quote == '\'' {
				tokens = append(tokens, token{Kind: tokStr, Word: string(sb)})
			} else {
				tokens = append(tokens, token{Kind: tokQuotedIdent, Word: string(sb)})
			}
		case isDigit(c):
			// A numeric literal: an integer (decimal, or 0x/0o/0b radix), or a decimal (a '.'
			// and/or an e-exponent), with '_' digit separators — PostgreSQL's scan.l number rules
			// (grammar.md §4).
			tok, end, err := scanNumber(sql, b, i)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, tok)
			i = end
		case c == '.':
			// A '.' has two roles, disambiguated on the FOLLOWING byte alone (no preceding-token
			// context, so the rule is trivially identical across cores — grammar.md §4): a digit
			// immediately after starts a leading-dot decimal literal (`.5`); otherwise it is the
			// TokDot of a qualified column reference (`t.col`, §15). The lone overlap — an
			// identifier then `.<digit>` (`t.5`) — is invalid either way and lexes as a decimal,
			// rejected at parse.
			if i+1 < len(b) && isDigit(b[i+1]) {
				tok, end, err := scanNumber(sql, b, i)
				if err != nil {
					return nil, err
				}
				tokens = append(tokens, tok)
				i = end
			} else {
				tokens = append(tokens, token{Kind: tokDot})
				i++
			}
		case c == '$':
			// A bind parameter $N — '$' then a 1-based decimal index (spec/design/api.md §5,
			// grammar.md §5). '$' with no following digit, $0, and a leading zero ($01) are 42601;
			// so is an index above maxParamIndex: the parameter table is sized by the largest index a
			// statement names, so an unbounded index would be an unbounded allocation (CLAUDE.md §13).
			i++ // consume '$'
			digitStart := i
			for i < len(b) && isDigit(b[i]) {
				i++
			}
			digits := sql[digitStart:i]
			if len(digits) == 0 {
				return nil, newError(SyntaxError, "expected a parameter number after '$'")
			}
			if digits[0] == '0' {
				return nil, newError(SyntaxError, fmt.Sprintf(
					"invalid parameter number $%s: parameters are 1-based with no leading zero", digits,
				))
			}
			n, err := strconv.ParseUint(digits, 10, 64)
			if err != nil || n > maxParamIndex {
				return nil, newError(SyntaxError, fmt.Sprintf(
					"parameter number out of range: $%s (the maximum is $%d)", digits, maxParamIndex,
				))
			}
			tokens = append(tokens, token{Kind: tokParam, Int: n})
		case isAlpha(c):
			start := i
			for i < len(b) && (isAlpha(b[i]) || isDigit(b[i])) {
				i++
			}
			// Identifier-length gate (CLAUDE.md §13; spec/design/cost.md §7). A word is an
			// identifier or a keyword; identifiers are ASCII-only here (so bytes = chars), and no
			// keyword is this long, so bounding the word length bounds every identifier on every
			// parse path. Aborts with 42622 before the (possibly huge) name is interned.
			if i-start > maxIdentifierLength {
				return nil, nameTooLongError()
			}
			// A bare word folds to lowercase (ASCII) here, so every later comparison of a name is
			// byte-exact and keyword matching is case-insensitive by construction
			// (spec/design/grammar.md §3).
			tokens = append(tokens, token{Kind: tokWord, Word: asciiLower(sql[start:i])})
		default:
			r, _ := utf8.DecodeRuneInString(sql[i:])
			return nil, newError(SyntaxError, fmt.Sprintf("unexpected character '%c'", r))
		}
	}

	for len(*starts) < len(tokens) {
		*starts = append(*starts, *tokStart)
	}
	*tokStart = len(b)
	tokens = append(tokens, token{Kind: tokEof})
	*starts = append(*starts, len(b))
	if len(unicodeEscapes) > 0 {
		return applyUnicodeEscapes(tokens, starts, unicodeEscapes, tokStart)
	}
	return tokens, nil
}

// scanQuotedBody scans a quoted body from b[*i:] (just past the opening quote) through its closing
// quote, collapsing each doubled quote to one. closed is false when the input ends first.
func scanQuotedBody(b []byte, i *int, quote byte) (body []byte, closed bool) {
	for *i < len(b) {
		if b[*i] == quote {
			if *i+1 < len(b) && b[*i+1] == quote {
				body = append(body, quote)
				*i += 2
				continue
			}
			*i++ // consume the closing quote
			return body, true
		}
		body = append(body, b[*i])
		*i++
	}
	return body, false
}

// scanEscapeBody scans and decodes the body of an `E'…'` constant from b[*i:] (just past the opening
// quote) through its closing quote — PostgreSQL's scan.l `xe` / `xeu` states (grammar.md §3). A doubled
// quote is a quote; a backslash starts an escape, `\'` among them. Byte escapes (`\ooo`, `\xhh`) write bytes, so
// a body holding one is checked as UTF-8 text at the closing quote (22021). An error in a `\u` / `\U`
// escape sets *tokStart to that escape, or to the character after a high surrogate that no low one
// follows.
func scanEscapeBody(b []byte, i *int, tokStart *int) (string, error) {
	invalidPair := func(at int) error {
		*tokStart = at
		return newError(SyntaxError, "invalid Unicode surrogate pair")
	}
	var body []byte
	var pairFirst uint32 // a high surrogate awaiting its low one, else 0
	bytesWritten := false
	for {
		at := *i
		if pairFirst != 0 && (at+1 >= len(b) || b[at] != '\\' || (b[at+1] != 'u' && b[at+1] != 'U')) {
			return "", invalidPair(at)
		}
		if at >= len(b) || (b[at] == '\\' && at+1 >= len(b)) {
			return "", newError(SyntaxError, "unterminated string literal")
		}
		if b[at] == '\'' {
			*i++
			if *i < len(b) && b[*i] == '\'' {
				body = append(body, '\'')
				*i++
				continue
			}
			if bytesWritten {
				return decodeUTF8Text(string(body))
			}
			return string(body), nil
		}
		if b[at] != '\\' {
			body = append(body, b[at])
			*i++
			continue
		}
		c := b[at+1]
		*i += 2
		switch {
		case c == 'b':
			body = append(body, '\b')
		case c == 'f':
			body = append(body, '\f')
		case c == 'n':
			body = append(body, '\n')
		case c == 'r':
			body = append(body, '\r')
		case c == 't':
			body = append(body, '\t')
		case c == 'v':
			body = append(body, '\v')
		case c >= '0' && c <= '7':
			// Up to three octal digits, modulo 256.
			v := int(c - '0')
			for n := 1; n < 3 && *i < len(b) && b[*i] >= '0' && b[*i] <= '7'; n++ {
				v = v*8 + int(b[*i]-'0')
				*i++
			}
			body = append(body, byte(v))
			bytesWritten = true
		case c == 'x' && *i < len(b) && isHexDigit(b[*i]):
			v := 0
			for n := 0; n < 2 && *i < len(b) && isHexDigit(b[*i]); n++ {
				v = v*16 + radixDigitValue(b[*i], 16)
				*i++
			}
			body = append(body, byte(v))
			bytesWritten = true
		case c == 'u' || c == 'U':
			digits := 4
			if c == 'U' {
				digits = 8
			}
			cp, ok := uint32(0), *i+digits <= len(b)
			if ok {
				cp, ok = hexDigits(string(b[*i:*i+digits]), 0, digits)
			}
			if !ok {
				*tokStart = at
				return "", newError(InvalidEscapeSequence, "invalid Unicode escape").
					withHint(`Unicode escapes must be \uXXXX or \UXXXXXXXX.`)
			}
			*i += digits
			isHigh := cp >= 0xD800 && cp <= 0xDBFF
			isLow := cp >= 0xDC00 && cp <= 0xDFFF
			switch {
			case pairFirst != 0 && !isLow, pairFirst == 0 && isLow:
				return "", invalidPair(at)
			case pairFirst != 0:
				cp = ((pairFirst&0x3FF)<<10 | cp&0x3FF) + 0x10000
				pairFirst = 0
			case isHigh:
				pairFirst = cp
				continue
			}
			if cp == 0 || cp > 0x10FFFF {
				*tokStart = at
				return "", newError(SyntaxError, "invalid Unicode escape value")
			}
			body = utf8.AppendRune(body, rune(cp))
		default:
			// Any other character stands for itself (the lead byte of a multi-byte one; the rest
			// follow as ordinary bytes).
			body = append(body, c)
		}
	}
}

// applyUnicodeEscapes decodes every `U&'…'` / `U&"…"` token (their indices in uesc, ascending) —
// PostgreSQL's base_yylex filter and str_udeescape (grammar.md §3). A `UESCAPE '<c>'` right after
// the token picks the escape character and is consumed with it; otherwise the escape is `\`. The
// decoded token is a plain tokStr / tokQuotedIdent, so nothing downstream (and no stored text, which
// renders it with plain quotes) ever sees the Unicode-escape spelling. An error sets *tokStart to
// the byte PostgreSQL's error cursor names.
func applyUnicodeEscapes(tokens []token, starts *[]int, uesc []int, tokStart *int) ([]token, error) {
	isUesc := func(idx int) bool {
		k := sort.SearchInts(uesc, idx)
		return k < len(uesc) && uesc[k] == idx
	}
	out := make([]token, 0, len(tokens))
	outStarts := make([]int, 0, len(tokens))
	for idx := 0; idx < len(tokens); {
		if !isUesc(idx) {
			out = append(out, tokens[idx])
			outStarts = append(outStarts, (*starts)[idx])
			idx++
			continue
		}
		start := (*starts)[idx]
		escape := byte('\\')
		next := idx + 1
		if tokens[idx+1].Kind == tokWord && tokens[idx+1].Word == "uescape" {
			// The third token must be a simple string literal of exactly one byte that is not a
			// hex digit, `+`, `'`, `"`, or whitespace. Errors point at that third token. tokEof
			// always follows, so idx+2 is in range.
			third := idx + 2
			*tokStart = (*starts)[third]
			if tokens[third].Kind != tokStr || isUesc(third) {
				return nil, newError(SyntaxError, "UESCAPE must be followed by a simple string literal")
			}
			esc := tokens[third].Word
			if len(esc) != 1 || !isUescapeChar(esc[0]) {
				return nil, newError(SyntaxError, "invalid Unicode escape character")
			}
			escape = esc[0]
			next = idx + 3
		}
		isIdent := tokens[idx].Kind == tokQuotedIdent
		// PostgreSQL's cursor is the token start + 3 (`U&'`) + the offset into the body AFTER `''`
		// / `""` collapsing, measured in bytes.
		decoded, off, err := udeescape(tokens[idx].Word, escape)
		if err != nil {
			*tokStart = start + 3 + off
			return nil, err
		}
		if isIdent && len(decoded) > maxIdentifierLength {
			*tokStart = start
			return nil, nameTooLongError()
		}
		out = append(out, token{Kind: tokens[idx].Kind, Word: decoded})
		outStarts = append(outStarts, start)
		idx = next
	}
	*starts = outStarts
	return out, nil
}

// isUescapeChar is PostgreSQL's check_uescapechar: a UESCAPE character may not be a hex digit, `+`,
// `'`, `"`, or scanner whitespace.
func isUescapeChar(c byte) bool {
	switch {
	case isHexDigit(c), c == '+', c == '\'', c == '"':
		return false
	case c == ' ', c == '\t', c == '\n', c == '\r', c == 0x0B, c == 0x0C:
		return false
	}
	return true
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// hexDigits is the value of n hex digits at raw[at:], or ok=false if any is missing or not a hex
// digit.
func hexDigits(raw string, at, n int) (uint32, bool) {
	if at+n > len(raw) {
		return 0, false
	}
	var v uint32
	for k := at; k < at+n; k++ {
		c := raw[k]
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, false
		}
		v = v<<4 | uint32(d)
	}
	return v, true
}

// udeescape is PostgreSQL's str_udeescape: replace `<esc>XXXX` / `<esc>+XXXXXX` with the code
// point's UTF-8 and `<esc><esc>` with `<esc>`, combining a UTF-16 surrogate pair written as two
// escapes. An error returns the byte offset into raw that PostgreSQL's cursor names (the escape, or
// the byte after a dangling high surrogate).
func udeescape(raw string, esc byte) (string, int, error) {
	invalidPair := func() error { return newError(SyntaxError, "invalid Unicode surrogate pair") }
	out := make([]byte, 0, len(raw))
	var pairFirst uint32
	i := 0
	for i < len(raw) {
		if raw[i] != esc {
			if pairFirst != 0 {
				return "", i, invalidPair()
			}
			out = append(out, raw[i])
			i++
			continue
		}
		if i+1 < len(raw) && raw[i+1] == esc {
			if pairFirst != 0 {
				return "", i, invalidPair()
			}
			out = append(out, esc)
			i += 2
			continue
		}
		var cp uint32
		var n int
		if v, ok := hexDigits(raw, i+1, 4); ok {
			cp, n = v, 5
		} else if v, ok := hexDigits(raw, i+2, 6); ok && i+1 < len(raw) && raw[i+1] == '+' {
			cp, n = v, 8
		} else {
			return "", i, newError(SyntaxError, "invalid Unicode escape").
				withHint(`Unicode escapes must be \XXXX or \+XXXXXX.`)
		}
		if cp == 0 || cp > 0x10FFFF {
			return "", i, newError(SyntaxError, "invalid Unicode escape value")
		}
		isHigh := cp >= 0xD800 && cp <= 0xDBFF
		isLow := cp >= 0xDC00 && cp <= 0xDFFF
		if pairFirst != 0 {
			if !isLow {
				return "", i, invalidPair()
			}
			cp = ((pairFirst&0x3FF)<<10 | cp&0x3FF) + 0x10000
			pairFirst = 0
		} else if isLow {
			return "", i, invalidPair()
		} else if isHigh {
			pairFirst = cp
			i += n
			continue
		}
		out = utf8.AppendRune(out, rune(cp))
		i += n
	}
	if pairFirst != 0 {
		return "", len(raw), invalidPair()
	}
	return string(out), 0, nil
}

func nameTooLongError() *EngineError {
	return newError(NameTooLong, fmt.Sprintf("identifier exceeds the maximum length of %d bytes", maxIdentifierLength))
}

// asciiLower folds ASCII A-Z to a-z and leaves every other byte unchanged — the bare-identifier
// fold (spec/design/grammar.md §3). Returns s itself when it has no uppercase byte.
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}
