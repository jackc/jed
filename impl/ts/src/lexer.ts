import { cancellationCheckpoint } from "./cancel.ts";
// Hand-written lexer (CLAUDE.md §5: parsers are per-language, not codegen'd). Produces
// tokens terminated by an "eof" token. Integer literals may carry a leading '-' and are
// parsed to bigint; a value outside the i64 range is a structured 42601 syntax error
// (matching Go's strconv.ParseInt(.., 64) behaviour). Errors throw EngineError.

import { Decimal, decimalFromParts, EXP_LIMIT } from "./decimal.ts";
import { EngineError, engineError } from "./errors.ts";
import { utf8Length } from "./memsize.ts";
import type { Token } from "./token.ts";
import { decodeUtf8Text } from "./utf8_text.ts";

// The maximum integer-literal MAGNITUDE the lexer accepts: 2^63, so that the unary
// minus of it folds to i64's minimum. A larger magnitude cannot be represented.
const MAX_MAGNITUDE = 9223372036854775808n;

// MAX_IDENTIFIER_LENGTH is the maximum length, in bytes, of a single identifier — table / column /
// type / alias / function name (spec/design/cost.md §7; CLAUDE.md §13). The §13 identifier
// hardening gate for untrusted input: an unbounded identifier would otherwise consume O(input)
// memory and land verbatim in the on-disk catalog and keys. Checked below when an identifier token
// is built (the producer, so every identifier on every parse path is bounded), throwing 42622
// name_too_long. Identifiers are ASCII-only (spec/design/grammar.md §3), so a substring's .length
// here equals its UTF-8 byte length. 63 matches PostgreSQL's NAMEDATALEN − 1 boundary — but jed
// throws where PG silently truncates (a documented PG divergence: jed has no notices, and a silent
// truncation could collide two distinct names — CLAUDE.md §1). A fixed constant, so it is
// deterministic and cross-core identical (§8): the SAME in every core (Rust / Go / TS).
export const MAX_IDENTIFIER_LENGTH = 63;

function isDigit(c: string): boolean {
  return c >= "0" && c <= "9";
}

function isAlpha(c: string): boolean {
  return c === "_" || (c >= "a" && c <= "z") || (c >= "A" && c <= "Z");
}

// numIdentStart reports whether c is a PostgreSQL identifier-start character (scan.l ident_start:
// [A-Za-z\x80-\xff_] — every non-ASCII character). Used only to detect an identifier glued to a
// numeric literal (trailing junk, grammar.md §4).
function numIdentStart(c: string | undefined): boolean {
  return c !== undefined && (isAlpha(c) || c.charCodeAt(0) >= 0x80);
}

// numIdentLen is the length of the PostgreSQL identifier (ident_start ident_cont*, where ident_cont
// adds digits and "$") starting at sql[p]; 0 when none starts there.
function numIdentLen(sql: string, p: number): number {
  if (!numIdentStart(sql[p])) return 0;
  let q = p + 1;
  while (q < sql.length && (numIdentStart(sql[q]) || isDigit(sql[q]!) || sql[q] === "$")) {
    cancellationCheckpoint();
    q++;
  }
  return q - p;
}

// radixDigitValue is c's value as a digit of radix base (2, 8, 10, or 16), or -1.
export function radixDigitValue(c: string | undefined, base: number): number {
  if (c === undefined) return -1;
  const code = c.charCodeAt(0);
  let v = -1;
  if (code >= 48 && code <= 57) v = code - 48;
  else if (code >= 97 && code <= 102) v = code - 87;
  else if (code >= 65 && code <= 70) v = code - 55;
  return v < base ? v : -1;
}

// digitRunEnd is the end of the radix-base digit run (_? digit)* starting at sql[p] — a "_" counts
// only when a digit follows it (PostgreSQL's hexinteger tail; a decinteger caller first checks its
// leading digit).
function digitRunEnd(sql: string, p: number, base: number): number {
  for (;;) {
    cancellationCheckpoint();
    if (radixDigitValue(sql[p], base) >= 0) p++;
    else if (sql[p] === "_" && radixDigitValue(sql[p + 1], base) >= 0) p += 2;
    else return p;
  }
}

// integerToken is an integer literal's token from its radix-base digits ("_" separators allowed).
// A magnitude <= 2^63 is an "int" token carried unsigned (-(2^63) = i64's minimum is reachable). A
// larger one is PostgreSQL's numeric constant: a "decimal" token at scale 0 (types.md §6,
// grammar.md §4); a radix value beyond the numeric cap is 22003.
function integerToken(digits: string, base: number): Token {
  let v = 0n;
  const b = BigInt(base);
  for (const c of digits) {
    cancellationCheckpoint();
    if (c === "_") continue;
    v = v * b + BigInt(radixDigitValue(c, base));
    if (v > MAX_MAGNITUDE) {
      const plain = digits.replaceAll("_", "");
      const decDigits =
        base === 10
          ? plain.replace(/^0+/, "")
          : Decimal.fromRadixDigits(false, plain, base).render();
      return { kind: "decimal", decDigits, decScale: 0 };
    }
  }
  return { kind: "int", int: v };
}

// scanNumber scans the numeric literal starting at sql[start] (a digit, or a "." followed by a
// digit) with PostgreSQL's scan.l rules (grammar.md §4): a decimal integer digit (_? digit)*; a
// radix integer 0x/0o/0b (_? digit)+ (a bare 0x / 0x_ is "invalid hexadecimal integer"); a decimal
// with a "." and/or an exponent [eE][+-]?decinteger. Any identifier character glued to the end
// (123abc, 1_, 0x1g, 1e), or an exponent sign with no digit (1e+), is "trailing junk after numeric
// literal". 1.. is the integer 1 followed by the .. (rescanned). Returns the token and the index
// just past it. All errors are 42601.
function scanNumber(sql: string, start: number): [Token, number] {
  const junk = (end: number): EngineError =>
    engineError(
      "syntax_error",
      `trailing junk after numeric literal at or near "${sql.slice(start, end)}"`,
    );
  // A radix integer: 0x… / 0o… / 0b….
  if (sql[start] === "0") {
    const next = sql[start + 1];
    const [base, name] =
      next === "x" || next === "X"
        ? [16, "hexadecimal"]
        : next === "o" || next === "O"
          ? [8, "octal"]
          : next === "b" || next === "B"
            ? [2, "binary"]
            : [0, ""];
    if (base !== 0) {
      const end = digitRunEnd(sql, start + 2, base);
      // 0 followed by an identifier is the longest junk reading (scan.l integer_junk).
      const junkEnd = start + 1 + numIdentLen(sql, start + 1);
      if (end > start + 2) {
        if (junkEnd > end) throw junk(junkEnd);
        return [integerToken(sql.slice(start + 2, end), base), end];
      }
      const failEnd = start + 2 + (sql[start + 2] === "_" ? 1 : 0);
      if (junkEnd > failEnd) throw junk(junkEnd);
      throw engineError(
        "syntax_error",
        `invalid ${name} integer at or near "${sql.slice(start, failEnd)}"`,
      );
    }
  }
  // A decimal integer part (empty for a leading-dot decimal .5).
  const intEnd = isDigit(sql[start] ?? "") ? digitRunEnd(sql, start, 10) : start;
  let end = intEnd;
  let frac: string | null = null;
  if (sql[intEnd] === ".") {
    if (sql[intEnd + 1] === ".") {
      // scan.l numericfail: 1.. is the integer, and the .. is rescanned.
      return [integerToken(sql.slice(start, intEnd), 10), intEnd];
    }
    const fracStart = intEnd + 1;
    // A fraction is a decinteger: it starts with a digit (a `_` right after the `.` is junk).
    end = isDigit(sql[fracStart] ?? "") ? digitRunEnd(sql, fracStart, 10) : fracStart;
    frac = sql.slice(fracStart, end);
  }
  // An optional exponent [eE][+-]?decinteger; a bare e is junk below, e+ with no digit is junk
  // here (scan.l realfail).
  let exp: number | null = null;
  if (sql[end] === "e" || sql[end] === "E") {
    const neg = sql[end + 1] === "-";
    const signed = neg || sql[end + 1] === "+";
    const digitsStart = end + 1 + (signed ? 1 : 0);
    if (isDigit(sql[digitsStart] ?? "")) {
      const expEnd = digitRunEnd(sql, digitsStart, 10);
      // Clamp the magnitude to EXP_LIMIT while accumulating (keeps it exact and bounds the
      // coefficient the shared builder may materialize).
      let v = 0;
      for (let k = digitsStart; k < expEnd; k++) {
        cancellationCheckpoint();
        if (sql[k] !== "_" && v < EXP_LIMIT)
          v = Math.min(v * 10 + (sql.charCodeAt(k) - 48), EXP_LIMIT);
      }
      exp = neg ? -v : v;
      end = expEnd;
    } else if (signed) {
      throw junk(digitsStart);
    }
  }
  const glued = numIdentLen(sql, end);
  if (glued > 0) throw junk(end + glued);
  const intPart = sql.slice(start, intEnd).replaceAll("_", "");
  if (frac === null && exp === null) {
    return [integerToken(intPart, 10), end];
  }
  const [digits, scale] = decimalFromParts(intPart, (frac ?? "").replaceAll("_", ""), exp);
  return [{ kind: "decimal", decDigits: digits, decScale: scale }, end];
}

// lex tokenizes sql into tokens terminated by an "eof" token.
//
// This is the stored-text entry point (a view body, a CHECK expression, a rename rewrite), so an
// error carries no position: it would point into text the host never wrote
// (spec/design/error-fields.md §10.1). lexRaw never sets one; only lexWithPositions stamps it.
export function lex(sql: string): Token[] {
  checkTextEncoding(sql);
  return lexRaw(sql, { starts: [], tokStart: 0 });
}

// isOpChar: is c one of PostgreSQL's operator characters (scan.l `op_chars`:
// ~ ! @ # ^ & | ` ? + - * / % < > =)?
function isOpChar(c: string): boolean {
  switch (c) {
    case "~":
    case "!":
    case "@":
    case "#":
    case "^":
    case "&":
    case "|":
    case "`":
    case "?":
    case "+":
    case "-":
    case "*":
    case "/":
    case "%":
    case "<":
    case ">":
    case "=":
      return true;
    default:
      return false;
  }
}

// MAX_OPERATOR_LENGTH is the longest operator a statement may spell: PostgreSQL's NAMEDATALEN − 1
// bytes (grammar.md §4).
export const MAX_OPERATOR_LENGTH = 63;

// scanOperator returns the end of the operator starting at sql[start] (an operator character that
// does not start a comment) — PostgreSQL's `{operator}` rule (scan.l, grammar.md §4): the longest
// run of operator characters, cut before the first `/*` or `--` inside it; then, when the run is
// longer than one character and ends in `+` or `-`, those trailing signs are given back one by one
// unless the run holds one of ~ ! @ # ^ & | ` ? % (so `*-` is `*` then `-`, while `@-` stays one
// operator). An operator longer than MAX_OPERATOR_LENGTH is 42601. Operator characters are ASCII, so
// UTF-16 offsets here are byte offsets.
function scanOperator(sql: string, start: number): number {
  let end = start + 1;
  while (end < sql.length && isOpChar(sql[end]!)) {
    const a = sql[end - 1];
    const b = sql[end];
    if ((a === "/" && b === "*") || (a === "-" && b === "-")) {
      end--;
      break;
    }
    end++;
  }
  const last = sql[end - 1];
  if (end - start > 1 && (last === "+" || last === "-")) {
    let qualifies = false;
    for (let k = start; k < end; k++) {
      if ("~!@#^&|`?%".includes(sql[k]!)) {
        qualifies = true;
        break;
      }
    }
    if (!qualifies) {
      while (end - start > 1 && (sql[end - 1] === "+" || sql[end - 1] === "-")) end--;
    }
  }
  if (end - start > MAX_OPERATOR_LENGTH) {
    throw engineError("syntax_error", `operator too long at or near "${sql.slice(start, end)}"`);
  }
  return end;
}

// isOperatorSymbol: does symbol lex as exactly one operator token (grammar.md §4)? A run of operator
// characters that starts no comment, is cut nowhere by PostgreSQL's rule, and is not `=>` (the
// named-argument arrow). What a host may name in an operator registration.
export function isOperatorSymbol(symbol: string): boolean {
  if (symbol === "" || symbol === "=>" || symbol.startsWith("--") || symbol.startsWith("/*")) {
    return false;
  }
  for (const c of symbol) if (!isOpChar(c)) return false;
  try {
    return scanOperator(symbol, 0) === symbol.length;
  } catch {
    return false;
  }
}

// PLACED_OPERATORS maps each operator spelling the grammar places (the comparisons, the arithmetic
// operators, `=>`, and the symbols jed ranks — grammar.ebnf) to its token; `!=` is `<>`.
const PLACED_OPERATORS: ReadonlyMap<string, Token["kind"]> = new Map<string, Token["kind"]>([
  ["+", "plus"],
  ["-", "minus"],
  ["*", "star"],
  ["/", "slash"],
  ["%", "percent"],
  ["=", "eq"],
  ["<", "lt"],
  [">", "gt"],
  ["<=", "le"],
  [">=", "ge"],
  ["<>", "ne"],
  ["!=", "ne"],
  ["=>", "fatArrow"],
  ["||", "concat"],
  ["@>", "contains"],
  ["@?", "jsonPathExists"],
  ["@@", "jsonPathMatch"],
  ["<@", "containedBy"],
  ["&&", "overlaps"],
  ["<<", "strictlyLeft"],
  [">>", "strictlyRight"],
  ["&<", "notExtendRight"],
  ["&>", "notExtendLeft"],
  ["-|-", "adjacent"],
  ["->", "arrow"],
  ["->>", "arrowText"],
  ["#>", "hashArrow"],
  ["#>>", "hashArrowText"],
  ["?", "question"],
  ["?|", "questionPipe"],
  ["?&", "questionAmp"],
  ["#-", "hashMinus"],
  ["~", "tilde"],
  ["~*", "tildeStar"],
  ["!~", "bangTilde"],
  ["!~*", "bangTildeStar"],
]);

// PLACED_SPELLINGS maps each placed operator token kind to its spelling (the inverse of
// PLACED_OPERATORS, `<>` for "ne", `=>` left out: it is no operator). Built on first use.
let placedSpellings: Map<Token["kind"], string> | null = null;

// operatorSpelling is the symbol an operator token spells (null for any other token): a generic
// operator's own spelling, or a placed operator's (builtin-registration.md D12 item 7).
export function operatorSpelling(t: Token): string | null {
  if (t.kind === "op") return t.sym!;
  if (placedSpellings === null) {
    placedSpellings = new Map();
    for (const [sym, k] of PLACED_OPERATORS) {
      if (sym === "=>" || sym === "!=") continue;
      placedSpellings.set(k, sym);
    }
  }
  return placedSpellings.get(t.kind) ?? null;
}

// operatorToken: the token for an operator spelling — the token the grammar places for it, else a
// generic operator ("op", its spelling in `sym`).
export function operatorToken(sym: string): Token {
  const kind = PLACED_OPERATORS.get(sym);
  return kind === undefined ? { kind: "op", sym } : { kind };
}

// MAX_PARAM_INDEX is the largest bind-parameter index a statement may name ($65535, spec/design/api.md
// §5): PostgreSQL's wire-protocol limit on the parameters of one statement. A fixed, cross-core-
// identical bound, like MAX_EXPR_DEPTH — the parameter table a statement allocates is sized by its
// largest index, so the bound is what keeps `SELECT $4294967295` from allocating four billion slots.
export const MAX_PARAM_INDEX = 65535;

// checkTextEncoding checks text the engine receives from outside — SQL text, a host text parameter —
// as PostgreSQL's pg_verifymbstr checks a query string or a text-format parameter: the text must be
// valid UTF-8 without NUL (spec/design/types.md §11). A JS string is UTF-16, so the two ways it can
// fail are a NUL and a lone surrogate (not valid Unicode, so it has no UTF-8 form — its naive
// three-byte encoding is what PostgreSQL would name). Either is 22021, naming the bytes as
// report_invalid_encoding does, with no position; the Rust and Go cores report the same.
export function checkTextEncoding(text: string): void {
  for (let i = 0; i < text.length; i++) {
    const u = text.charCodeAt(i);
    if (u === 0) {
      throw engineError(
        "character_not_in_repertoire",
        'invalid byte sequence for encoding "UTF8": 0x00',
      );
    }
    if (u >= 0xd800 && u <= 0xdfff) {
      if (u <= 0xdbff) {
        const next = text.charCodeAt(i + 1);
        if (next >= 0xdc00 && next <= 0xdfff) {
          i++; // a surrogate pair: one code point
          continue;
        }
      }
      const hex = (b: number) => "0x" + b.toString(16).padStart(2, "0");
      const b1 = 0xe0 | (u >> 12);
      const b2 = 0x80 | ((u >> 6) & 0x3f);
      const b3 = 0x80 | (u & 0x3f);
      throw engineError(
        "character_not_in_repertoire",
        `invalid byte sequence for encoding "UTF8": ${hex(b1)} ${hex(b2)} ${hex(b3)}`,
      );
    }
  }
}

// lexWithPositions is lex, also returning each token's 1-based CHARACTER position in sql
// (spec/design/error-fields.md §10.1), index-aligned with the tokens. The eof token's position is
// one past the last character — PostgreSQL's "at end of input". An error carries the position of
// the lexeme being scanned (spec/design/error-fields.md §10.2).
export function lexWithPositions(sql: string): { tokens: Token[]; positions: number[] } {
  // The text is checked as a whole before it is scanned (checkTextEncoding): a NUL or a lone
  // surrogate anywhere — in a literal, a quoted identifier, or between tokens — is 22021 with no
  // position, and the scan below never has to re-check what it copies raw.
  checkTextEncoding(sql);
  const st: LexState = { starts: [], tokStart: 0 };
  let tokens: Token[];
  try {
    tokens = lexRaw(sql, st);
  } catch (e) {
    if (e instanceof EngineError) e.withPosition(charPositions(sql, [st.tokStart])[0]);
    throw e;
  }
  return { tokens, positions: charPositions(sql, st.starts) };
}

// charPositions converts ascending UTF-16 offsets into sql to 1-based character positions in one
// pass. A character is a code point, so a surrogate pair counts once: count every code unit except
// the low half of a pair.
export function charPositions(sql: string, starts: number[]): number[] {
  const out: number[] = [];
  let b = 0;
  let chars = 0;
  for (const s of starts) {
    while (b < s) {
      cancellationCheckpoint();
      if (!isPairLowHalf(sql, b)) chars++;
      b++;
    }
    out.push(chars + 1);
  }
  return out;
}

// charCount is the number of characters (code points) in sql's UTF-16 range [from, to): a script
// statement's error position is shifted by the characters before its span (error-fields.md §10.1).
export function charCount(sql: string, from: number, to: number): number {
  let chars = 0;
  for (let b = from; b < to; b++) if (!isPairLowHalf(sql, b)) chars++;
  return chars;
}

// isPairLowHalf reports whether the code unit at i is the low surrogate of a surrogate pair (the
// second code unit of a code point that charPositions has already counted).
function isPairLowHalf(sql: string, i: number): boolean {
  const u = sql.charCodeAt(i);
  if (u < 0xdc00 || u > 0xdfff || i === 0) return false;
  const prev = sql.charCodeAt(i - 1);
  return prev >= 0xd800 && prev <= 0xdbff;
}

// LexState is lexRaw's position bookkeeping: each token's start UTF-16 offset (index-aligned with
// the tokens), and the offset where the lexeme being scanned began, so a caller can position an
// error.
type LexState = { starts: number[]; tokStart: number };

// lexRaw is the lexer proper.
function lexRaw(sql: string, st: LexState): Token[] {
  const tokens: Token[] = [];
  // Indices of the `U&'…'` / `U&"…"` tokens, decoded after the scan (applyUnicodeEscapes).
  const unicodeEscapes: number[] = [];
  let i = 0;
  const n = sql.length;

  while (i < n) {
    cancellationCheckpoint();
    // The previous iteration's tokens started at its tokStart; this one's start at i.
    while (st.starts.length < tokens.length) st.starts.push(st.tokStart);
    st.tokStart = i;
    const c = sql[i]!;
    if (c === " " || c === "\t" || c === "\r" || c === "\n") {
      i++;
    } else if (c === ",") {
      tokens.push({ kind: "comma" });
      i++;
    } else if (c === "(") {
      tokens.push({ kind: "lparen" });
      i++;
    } else if (c === ")") {
      tokens.push({ kind: "rparen" });
      i++;
    } else if (c === "[") {
      tokens.push({ kind: "lbracket" });
      i++;
    } else if (c === "]") {
      tokens.push({ kind: "rbracket" });
      i++;
    } else if (c === "-" && i + 1 < n && sql[i + 1] === "-") {
      // `--` starts a line comment running to the end of the line; comments are whitespace
      // (grammar.md §33). Two hyphens ALWAYS start a comment outside a string, even abutting a
      // token (`1--2` is `1` — PG behavior); inside an operator run the run is cut before them
      // (scanOperator).
      i += 2;
      while (i < n && sql[i] !== "\n" && sql[i] !== "\r") {
        cancellationCheckpoint();
        i++;
      }
    } else if (c === "/" && i + 1 < n && sql[i + 1] === "*") {
      // `/*` starts a block comment; blocks NEST (PG / the SQL standard), so a depth counter
      // tracks open/close pairs. End of input at depth >= 1 is 42601 (grammar.md §33). A `*/` with
      // no opener is NOT comment syntax: it is an operator run, the generic operator `*/`.
      i += 2;
      let depth = 1;
      while (depth > 0) {
        cancellationCheckpoint();
        if (i + 1 >= n) {
          throw engineError("syntax_error", "unterminated /* comment");
        }
        if (sql[i] === "/" && sql[i + 1] === "*") {
          depth++;
          i += 2;
        } else if (sql[i] === "*" && sql[i + 1] === "/") {
          depth--;
          i += 2;
        } else {
          i++;
        }
      }
    } else if (isOpChar(c)) {
      // An operator: PostgreSQL's `{operator}` rule (grammar.md §4), then the token the grammar
      // places for that spelling, else a generic operator.
      const end = scanOperator(sql, i);
      tokens.push(operatorToken(sql.slice(i, end)));
      i = end;
    } else if (c === ":") {
      // `::` is the PostgreSQL typecast operator (grammar.md §37), scanned greedily as one
      // token; a lone `:` is the array-slice separator a[m:n] (array.md §6).
      if (i + 1 < n && sql[i + 1] === ":") {
        tokens.push({ kind: "doubleColon" });
        i += 2;
      } else {
        tokens.push({ kind: "colon" });
        i++;
      }
    } else if (c === "'") {
      // Single-quoted string literal (the text type). `''` is an embedded single quote;
      // backslash is an ordinary character (standard_conforming_strings, spec/design/types.md §11;
      // only an E'…' string reads escapes, below). Accumulating code units verbatim preserves the string
      // (a surrogate pair's halves rejoin), so multibyte/astral text round-trips.
      i++; // consume the opening quote
      const [s, end] = scanQuotedBody(sql, i, "'");
      i = end;
      if (s === null) {
        throw engineError("syntax_error", "unterminated string literal");
      }
      tokens.push({ kind: "str", str: s });
    } else if (c === '"') {
      // Double-quoted identifier (spec/design/grammar.md §3): the name VERBATIM (case-sensitive,
      // any UTF-8), `""` an embedded double quote. Accumulating code units verbatim keeps a
      // surrogate pair's halves together.
      i++; // consume the opening quote
      const [s, end] = scanQuotedBody(sql, i, '"');
      i = end;
      if (s === null) {
        throw engineError("syntax_error", "unterminated quoted identifier");
      }
      // A zero-length delimited identifier is a syntax error (PostgreSQL's rule,
      // spec/design/grammar.md §3).
      if (s === "") {
        throw engineError("syntax_error", "zero-length delimited identifier");
      }
      // The identifier-length gate applies to a quoted name too, measured on its decoded UTF-8
      // bytes (spec/design/cost.md §7) — NOT its UTF-16 .length.
      if (utf8Length(s) > MAX_IDENTIFIER_LENGTH) {
        throw nameTooLong();
      }
      tokens.push({ kind: "quotedIdent", str: s });
    } else if (
      (c === "u" || c === "U") &&
      sql[i + 1] === "&" &&
      (sql[i + 2] === "'" || sql[i + 2] === '"')
    ) {
      // A Unicode-escape string `U&'…'` or identifier `U&"…"` (grammar.md §3). The body is scanned
      // exactly like its plain form (`''` / `""` doubled) and kept RAW here; applyUnicodeEscapes
      // decodes it once the whole input is lexed, because an optional `UESCAPE '<c>'` after it
      // chooses the escape character.
      const quote = sql[i + 2]!;
      i += 3; // consume `U&` and the opening quote
      const [s, end] = scanQuotedBody(sql, i, quote);
      i = end;
      if (s === null) {
        throw engineError(
          "syntax_error",
          quote === "'" ? "unterminated string literal" : "unterminated quoted identifier",
        );
      }
      // The zero-length check precedes decoding (PostgreSQL's order); every escape decodes to at
      // least one character, so a non-empty body never decodes empty.
      if (quote === '"' && s === "") {
        throw engineError("syntax_error", "zero-length delimited identifier");
      }
      unicodeEscapes.push(tokens.length);
      tokens.push(quote === "'" ? { kind: "str", str: s } : { kind: "quotedIdent", str: s });
    } else if ((c === "e" || c === "E") && sql[i + 1] === "'") {
      // An escape string `E'…'` (grammar.md §3): its token is the plain string its body decodes to.
      const [s, end] = scanEscapeBody(sql, i + 2, st);
      tokens.push({ kind: "str", str: s });
      i = end;
    } else if (isDigit(c)) {
      // A numeric literal: an integer (decimal, or 0x/0o/0b radix), or a decimal (a "." and/or an
      // e-exponent), with "_" digit separators — PostgreSQL's scan.l number rules (grammar.md §4).
      const [tok, end] = scanNumber(sql, i);
      tokens.push(tok);
      i = end;
    } else if (c === ".") {
      // A "." has two roles, disambiguated on the FOLLOWING char alone (no preceding-token
      // context, so the rule is trivially identical across cores — grammar.md §4): a digit
      // immediately after starts a leading-dot decimal literal (`.5`); otherwise it is the
      // "dot" token of a qualified column reference (`t.col`, §15). The lone overlap — an
      // identifier then `.<digit>` (`t.5`) — is invalid either way and lexes as a decimal,
      // rejected at parse.
      if (i + 1 < n && isDigit(sql[i + 1]!)) {
        const [tok, end] = scanNumber(sql, i);
        tokens.push(tok);
        i = end;
      } else {
        tokens.push({ kind: "dot" });
        i++;
      }
    } else if (c === "$") {
      // A bind parameter $N — "$" then a 1-based decimal index (spec/design/api.md §5,
      // grammar.md §5). "$" with no following digit, $0, and a leading zero ($01) are 42601; so
      // is an index above MAX_PARAM_INDEX: the parameter table is sized by the largest index a
      // statement names, so an unbounded index would be an unbounded allocation (CLAUDE.md §13).
      i++; // consume "$"
      const digitStart = i;
      while (i < n && isDigit(sql[i]!)) {
        cancellationCheckpoint();
        i++;
      }
      const digits = sql.slice(digitStart, i);
      if (digits.length === 0) {
        throw engineError("syntax_error", "expected a parameter number after '$'");
      }
      if (digits[0] === "0") {
        throw engineError(
          "syntax_error",
          `invalid parameter number $${digits}: parameters are 1-based with no leading zero`,
        );
      }
      const idx = Number(digits);
      if (!Number.isSafeInteger(idx) || idx > MAX_PARAM_INDEX) {
        throw engineError(
          "syntax_error",
          `parameter number out of range: $${digits} (the maximum is $${MAX_PARAM_INDEX})`,
        );
      }
      tokens.push({ kind: "param", paramIndex: idx });
    } else if (isAlpha(c)) {
      const start = i;
      while (i < n && (isAlpha(sql[i]!) || isDigit(sql[i]!))) {
        cancellationCheckpoint();
        i++;
      }
      // Identifier-length gate (CLAUDE.md §13; spec/design/cost.md §7). A word is an identifier or
      // a keyword; identifiers are ASCII-only here (so .length = bytes), and no keyword is this
      // long, so bounding the word length bounds every identifier on every parse path. Throws
      // 42622 before the (possibly huge) name is interned.
      if (i - start > MAX_IDENTIFIER_LENGTH) {
        throw nameTooLong();
      }
      // A bare word folds to lowercase (ASCII — the word is ASCII-only) here, so every later
      // comparison of a name is byte-exact and keyword matching is case-insensitive by
      // construction (spec/design/grammar.md §3).
      tokens.push({ kind: "word", word: sql.slice(start, i).toLowerCase() });
    } else {
      // The whole code point: `c` is only half of one outside the BMP.
      const ch = String.fromCodePoint(sql.codePointAt(i)!);
      throw engineError("syntax_error", `unexpected character '${ch}'`);
    }
  }

  while (st.starts.length < tokens.length) st.starts.push(st.tokStart);
  st.tokStart = n;
  tokens.push({ kind: "eof" });
  st.starts.push(n);
  if (unicodeEscapes.length > 0) return applyUnicodeEscapes(sql, tokens, st, unicodeEscapes);
  return tokens;
}

// scanQuotedBody scans a quoted body from sql[i..] (just past the opening quote) through its closing
// quote, collapsing each doubled quote to one. Returns [body, nextIndex]; body is null when the
// input ends first.
function scanQuotedBody(sql: string, i: number, quote: string): [string | null, number] {
  const n = sql.length;
  let s = "";
  while (i < n) {
    cancellationCheckpoint();
    if (sql[i] === quote) {
      if (i + 1 < n && sql[i + 1] === quote) {
        s += quote;
        i += 2;
        continue;
      }
      return [s, i + 1]; // consume the closing quote
    }
    s += sql[i]!;
    i++;
  }
  return [null, i];
}

// scanEscapeBody scans and decodes the body of an escape string `E'…'` (grammar.md §3, PostgreSQL's
// scan.l `xe` state) from sql[i..] (just past the opening quote), returning the decoded text and the
// index past the closing quote. A malformed escape sets st.tokStart to the character PostgreSQL's
// error cursor names: the escape, or what follows a high surrogate that no low one completes.
function scanEscapeBody(sql: string, i: number, st: LexState): [string, number] {
  const n = sql.length;
  let s = "";
  // Set at the first escape that writes a zero byte or one past ASCII: such bytes may form
  // characters only together, so from there the body is decoded as bytes, s holding the characters
  // since the last byte.
  let bytes: Uint8Array[] | null = null;
  let pairFirst = 0;
  const fail = (at: number, e: EngineError): EngineError => {
    st.tokStart = at;
    return e;
  };
  const invalidPair = (at: number) =>
    fail(at, engineError("syntax_error", "invalid Unicode surrogate pair"));
  while (i < n) {
    cancellationCheckpoint();
    const c = sql[i]!;
    const next = sql[i + 1];
    if (c === "\\" && (next === "u" || next === "U")) {
      const digits = next === "u" ? 4 : 8;
      let cp = hexDigits(sql, i + 2, digits);
      if (cp < 0) {
        throw fail(
          i,
          engineError("invalid_escape_sequence", "invalid Unicode escape").withHint(
            "Unicode escapes must be \\uXXXX or \\UXXXXXXXX.",
          ),
        );
      }
      const isLow = cp >= 0xdc00 && cp <= 0xdfff;
      if (isLow !== (pairFirst !== 0)) throw invalidPair(i);
      if (cp === 0 || cp > 0x10ffff) {
        throw fail(i, engineError("syntax_error", "invalid Unicode escape value"));
      }
      if (isLow) {
        cp = (pairFirst & 0x3ff) * 0x400 + (cp & 0x3ff) + 0x10000;
        pairFirst = 0;
      } else if (cp >= 0xd800 && cp <= 0xdbff) {
        pairFirst = cp;
      }
      if (pairFirst === 0) s += String.fromCodePoint(cp);
      i += 2 + digits;
      continue;
    }
    if (pairFirst !== 0) throw invalidPair(i);
    if (c === "'") {
      if (next !== "'") {
        if (bytes === null) return [s, i + 1];
        bytes.push(utf8Encoder.encode(s));
        return [decodeUtf8Text(joinBytes(bytes)), i + 1];
      }
      s += c;
      i += 2;
      continue;
    }
    if (c !== "\\" || next === undefined) {
      s += c;
      i++;
      continue;
    }
    let code = -1;
    let end = i + 2;
    if (radixDigitValue(next, 8) >= 0) {
      // One to three octal digits.
      code = 0;
      for (end = i + 1; end < i + 4 && radixDigitValue(sql[end], 8) >= 0; end++) {
        code = code * 8 + radixDigitValue(sql[end], 8);
      }
    } else if (next === "x" && isHexDigit(sql[i + 2])) {
      // One or two hex digits.
      code = 0;
      for (; end < i + 4 && isHexDigit(sql[end]); end++) {
        code = code * 16 + radixDigitValue(sql[end], 16);
      }
    }
    if (code >= 0) {
      code &= 0xff;
      if (code === 0 || code >= 0x80) {
        bytes ??= [];
        bytes.push(utf8Encoder.encode(s), Uint8Array.of(code));
        s = "";
      } else {
        s += String.fromCharCode(code);
      }
    } else {
      s += ESCAPE_CONTROLS.get(next) ?? next;
    }
    i = end;
  }
  if (pairFirst !== 0) throw invalidPair(n);
  throw engineError("syntax_error", "unterminated string literal");
}

// ESCAPE_CONTROLS are the backslash escapes that name a control character (grammar.md §3); any other
// character after the backslash stands for itself.
const ESCAPE_CONTROLS: ReadonlyMap<string, string> = new Map([
  ["b", "\b"],
  ["f", "\f"],
  ["n", "\n"],
  ["r", "\r"],
  ["t", "\t"],
  ["v", "\v"],
]);

const utf8Encoder = new TextEncoder();

// joinBytes concatenates byte chunks.
function joinBytes(chunks: readonly Uint8Array[]): Uint8Array {
  const out = new Uint8Array(chunks.reduce((n, c) => n + c.length, 0));
  let at = 0;
  for (const c of chunks) {
    out.set(c, at);
    at += c.length;
  }
  return out;
}

// applyUnicodeEscapes decodes every `U&'…'` / `U&"…"` token (their indices in uesc, ascending) —
// PostgreSQL's base_yylex filter and str_udeescape (grammar.md §3). A `UESCAPE '<c>'` right after
// the token picks the escape character and is consumed with it; otherwise the escape is `\`. The
// decoded token is a plain str / quotedIdent, so nothing downstream (and no stored text, which
// renders it with plain quotes) ever sees the Unicode-escape spelling. An error sets st.tokStart to
// the character PostgreSQL's error cursor names.
function applyUnicodeEscapes(sql: string, tokens: Token[], st: LexState, uesc: number[]): Token[] {
  const isUesc = new Set(uesc);
  const out: Token[] = [];
  const outStarts: number[] = [];
  let idx = 0;
  while (idx < tokens.length) {
    cancellationCheckpoint();
    const tok = tokens[idx]!;
    if (!isUesc.has(idx)) {
      out.push(tok);
      outStarts.push(st.starts[idx]!);
      idx++;
      continue;
    }
    const start = st.starts[idx]!;
    let escapeChar = "\\";
    let next = idx + 1;
    const after = tokens[idx + 1]!;
    if (after.kind === "word" && after.word === "uescape") {
      // The third token must be a simple string literal of exactly one byte that is not a hex
      // digit, `+`, `'`, `"`, or whitespace. Errors point at that third token. The eof token always
      // follows, so idx + 2 is in range.
      const third = idx + 2;
      st.tokStart = st.starts[third]!;
      const t3 = tokens[third]!;
      if (t3.kind !== "str" || isUesc.has(third)) {
        throw engineError("syntax_error", "UESCAPE must be followed by a simple string literal");
      }
      const esc = t3.str!;
      if (esc.length !== 1 || esc.charCodeAt(0) >= 0x80 || !isUescapeChar(esc)) {
        throw engineError("syntax_error", "invalid Unicode escape character");
      }
      escapeChar = esc;
      next = idx + 3;
    }
    const isIdent = tok.kind === "quotedIdent";
    const raw = tok.str!;
    let decoded: string;
    try {
      decoded = udeescape(raw, escapeChar);
    } catch (e) {
      if (e instanceof UnicodeEscapeError) {
        // PostgreSQL's cursor is the token start + 3 (`U&'`) + the offset into the body AFTER `''`
        // / `""` collapsing, measured in UTF-8 bytes; name the character holding that byte.
        st.tokStart = utf16AtUtf8Offset(sql, start + 3, utf8Length(raw.slice(0, e.at)));
        throw e.error;
      }
      throw e;
    }
    if (isIdent && utf8Length(decoded) > MAX_IDENTIFIER_LENGTH) {
      st.tokStart = start;
      throw nameTooLong();
    }
    out.push(isIdent ? { kind: "quotedIdent", str: decoded } : { kind: "str", str: decoded });
    outStarts.push(start);
    idx = next;
  }
  st.starts = outStarts;
  return out;
}

// utf16AtUtf8Offset is the UTF-16 index in sql of the first code point at or after `bytes` UTF-8
// bytes past `from` — so a byte offset inside a multibyte character names the next character, as
// PostgreSQL's byte-offset error cursor does.
function utf16AtUtf8Offset(sql: string, from: number, bytes: number): number {
  let u = from;
  let acc = 0;
  while (u < sql.length && acc < bytes) {
    cancellationCheckpoint();
    const cp = sql.codePointAt(u)!;
    acc += cp < 0x80 ? 1 : cp < 0x800 ? 2 : cp < 0x10000 ? 3 : 4;
    u += cp > 0xffff ? 2 : 1;
  }
  return u;
}

// isUescapeChar is PostgreSQL's check_uescapechar: a UESCAPE character may not be a hex digit, `+`,
// `'`, `"`, or scanner whitespace.
function isUescapeChar(c: string): boolean {
  return !(isHexDigit(c) || "+'\" \t\n\r\v\f".includes(c));
}

function isHexDigit(c: string | undefined): boolean {
  return c !== undefined && /^[0-9A-Fa-f]$/.test(c);
}

// hexDigits is the value of n hex digits at raw[at..], or -1 if any is missing or not a hex digit.
function hexDigits(raw: string, at: number, n: number): number {
  let v = 0;
  for (let k = at; k < at + n; k++) {
    const c = raw[k];
    if (!isHexDigit(c)) return -1;
    v = v * 16 + parseInt(c!, 16);
  }
  return v;
}

// UnicodeEscapeError carries a udeescape failure and the code-unit index into the body PostgreSQL's
// cursor names (the escape, or the end of the body after a dangling high surrogate).
class UnicodeEscapeError extends Error {
  error: EngineError;
  at: number;
  constructor(error: EngineError, at: number) {
    super(error.message);
    this.error = error;
    this.at = at;
  }
}

// udeescape is PostgreSQL's str_udeescape: replace `<esc>XXXX` / `<esc>+XXXXXX` with the code
// point and `<esc><esc>` with `<esc>`, combining a UTF-16 surrogate pair written as two escapes.
function udeescape(raw: string, esc: string): string {
  const invalidPair = (at: number) =>
    new UnicodeEscapeError(engineError("syntax_error", "invalid Unicode surrogate pair"), at);
  let out = "";
  let pairFirst = 0;
  let i = 0;
  while (i < raw.length) {
    cancellationCheckpoint();
    if (raw[i] !== esc) {
      if (pairFirst !== 0) throw invalidPair(i);
      out += raw[i];
      i++;
      continue;
    }
    if (raw[i + 1] === esc) {
      if (pairFirst !== 0) throw invalidPair(i);
      out += esc;
      i += 2;
      continue;
    }
    let cp: number;
    let len: number;
    const v4 = hexDigits(raw, i + 1, 4);
    const v6 = raw[i + 1] === "+" ? hexDigits(raw, i + 2, 6) : -1;
    if (v4 >= 0) {
      cp = v4;
      len = 5;
    } else if (v6 >= 0) {
      cp = v6;
      len = 8;
    } else {
      throw new UnicodeEscapeError(
        engineError("syntax_error", "invalid Unicode escape").withHint(
          "Unicode escapes must be \\XXXX or \\+XXXXXX.",
        ),
        i,
      );
    }
    if (cp === 0 || cp > 0x10ffff) {
      throw new UnicodeEscapeError(engineError("syntax_error", "invalid Unicode escape value"), i);
    }
    const isHigh = cp >= 0xd800 && cp <= 0xdbff;
    const isLow = cp >= 0xdc00 && cp <= 0xdfff;
    if (pairFirst !== 0) {
      if (!isLow) throw invalidPair(i);
      cp = (pairFirst & 0x3ff) * 0x400 + (cp & 0x3ff) + 0x10000;
      pairFirst = 0;
    } else if (isLow) {
      throw invalidPair(i);
    } else if (isHigh) {
      pairFirst = cp;
      i += len;
      continue;
    }
    out += String.fromCodePoint(cp);
    i += len;
  }
  if (pairFirst !== 0) throw invalidPair(raw.length);
  return out;
}

function nameTooLong(): EngineError {
  return engineError(
    "name_too_long",
    `identifier exceeds the maximum length of ${MAX_IDENTIFIER_LENGTH} bytes`,
  );
}
