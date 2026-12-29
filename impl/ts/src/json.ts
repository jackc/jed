// JSON document types (spec/design/json.md): `json` (validated, stored verbatim as text) and
// `jsonb` (parsed, canonicalized, stored as a compact tagged-node tree). Numbers are exact
// `Decimal` (PG `numeric`, never binary float — CLAUDE.md §8); strings are UTF-8 `text`; `jsonb`
// objects keep their keys in a canonical sorted order (length-then-bytewise) with duplicates
// resolved last-wins, so the in-memory tree and the on-disk bytes are a pure function of the value
// (no hashmap-iteration-order leak — §2.3).
//
// Hand-written per CLAUDE.md §5 (a recursive tree codec/comparator/parser is irreducibly
// per-language), cross-checked across cores by the conformance corpus + golden fixtures. The
// TS-core hazards (CLAUDE.md §2): JSON numbers become the exact `Decimal` via decimalFromParts /
// Decimal.fromDigitsScale — NEVER parseFloat/Number (JS numbers are f64); object-key sort and string
// comparison are over UTF-8 BYTES (a JS string is UTF-16, so we compare its TextEncoder bytes, the
// same C-collation byte order text uses), and the parser iterates over UTF-8 bytes.

import { Decimal, EXP_LIMIT, decimalFromParts } from "./decimal.ts";
import { encodeTerminated } from "./encoding.ts";
import { type EngineError, engineError } from "./errors.ts";
import { utf8Length } from "./memsize.ts";

// JsonNode is a `jsonb` node — the in-memory canonical tree (spec/design/json.md §2). Object members
// are kept in canonical key order (shorter key first, ties bytewise) with duplicates removed
// (last-wins), so the structural form IS the correct value-level equality (consistent with
// jsonNodeCmp == 0 — §5). JSON `null` is the concrete `null` node, wholly distinct from a SQL NULL
// `jsonb` value. Modeled as a discriminated union (keyed on `kind`, like Value); free-function
// helpers below, never methods (the boring/explicit style — CLAUDE.md §10).
export type JsonNode =
  | { kind: "null" }
  | { kind: "bool"; value: boolean }
  // A JSON number, held EXACTLY as a Decimal (PG numeric); no binary float ever appears.
  | { kind: "number"; dec: Decimal }
  | { kind: "string"; value: string }
  | { kind: "array"; elements: JsonNode[] }
  // An object's members. For a `jsonb` node these are in canonical key order with unique keys (the
  // canonicalizer's invariant); a `json`-on-demand parse (§4) keeps input order + dupes.
  | { kind: "object"; members: JsonMember[] };

// JsonMember is one object member: a key string and its value node.
export interface JsonMember {
  key: string;
  value: JsonNode;
}

const UTF8 = new TextEncoder();

// utf8Bytes is the UTF-8 byte encoding of a string — the unit the canonical key sort and the jsonb
// string comparison operate over (NOT JS UTF-16 code units; CLAUDE.md §2 string hazard).
function utf8Bytes(s: string): Uint8Array {
  return UTF8.encode(s);
}

// byteCmp compares two byte arrays lexicographically (unsigned), <0/0/>0.
function byteCmp(a: Uint8Array, b: Uint8Array): number {
  const n = a.length < b.length ? a.length : b.length;
  for (let i = 0; i < n; i++) {
    if (a[i] !== b[i]) return a[i]! < b[i]! ? -1 : 1;
  }
  return a.length === b.length ? 0 : a.length < b.length ? -1 : 1;
}

// typeRank is the PG jsonb type-rank discriminator (spec/design/json.md §5): the outermost ordering
// key. Object > Array > Boolean > Number > String > Null.
function typeRank(n: JsonNode): number {
  switch (n.kind) {
    case "null":
      return 0;
    case "string":
      return 1;
    case "number":
      return 2;
    case "bool":
      return 3;
    case "array":
      return 4;
    case "object":
      return 5;
  }
}

// jsonNodeCmp is the PG jsonb total btree order (spec/design/json.md §5). A definite ordering (no
// SQL NULLs inside a document), driving both `<` and `ORDER BY` from one comparator so they agree by
// construction. Type rank first; within a type: booleans false<true, numbers by Decimal value,
// strings by collation-`C` UTF-8 byte order, arrays/objects by element/member COUNT first (PG
// compares container length before contents) then element-wise. Returns <0, 0, >0.
export function jsonNodeCmp(a: JsonNode, b: JsonNode): number {
  // jsonNodeCmp compares two WHOLE documents: jsonNodeCmpNested plus PostgreSQL's one root-level
  // quirk — a top-level scalar is stored as a one-element "raw scalar" pseudo-array, and
  // compareJsonbContainers checks the element count AFTER the raw-scalar flag, so a scalar sorts
  // after the empty array and before every non-empty array (`[]` < null < "a" < 1 < true < [1] <
  // {}). Inside a container the ordinary type rank applies (`[null]` < `[[]]`). (json.md §5)
  if (isScalar(a) && b.kind === "array") return b.elements.length === 0 ? 1 : -1;
  if (a.kind === "array" && isScalar(b)) return a.elements.length === 0 ? -1 : 1;
  return jsonNodeCmpNested(a, b);
}

// isScalar reports whether a node is a JSON scalar (null, boolean, number, string).
export function isScalar(n: JsonNode): boolean {
  return n.kind !== "array" && n.kind !== "object";
}

// jsonNodeCmpNested is the PG jsonb order of two nodes BELOW the document root (json.md §5): type
// rank first; within a type as above — an object's members pairwise in stored canonical key order,
// each key compared BYTEWISE (PG compares the key strings under the collation, not length-first:
// `{"b":1}` > `{"aa":1}`).
function jsonNodeCmpNested(a: JsonNode, b: JsonNode): number {
  const ra = typeRank(a);
  const rb = typeRank(b);
  if (ra !== rb) return ra < rb ? -1 : 1;
  switch (a.kind) {
    case "null":
      return 0;
    case "bool": {
      const bb = b as { kind: "bool"; value: boolean };
      // false < true.
      return a.value === bb.value ? 0 : a.value ? 1 : -1;
    }
    case "number":
      return a.dec.cmpValue((b as { kind: "number"; dec: Decimal }).dec);
    case "string":
      return byteCmp(utf8Bytes(a.value), utf8Bytes((b as { kind: "string"; value: string }).value));
    case "array": {
      const be = (b as { kind: "array"; elements: JsonNode[] }).elements;
      if (a.elements.length !== be.length) return a.elements.length < be.length ? -1 : 1;
      for (let i = 0; i < a.elements.length; i++) {
        const c = jsonNodeCmpNested(a.elements[i]!, be[i]!);
        if (c !== 0) return c;
      }
      return 0;
    }
    case "object": {
      const bm = (b as { kind: "object"; members: JsonMember[] }).members;
      if (a.members.length !== bm.length) return a.members.length < bm.length ? -1 : 1;
      // Members are in canonical (length-first) key order in both; compare keys BYTEWISE then
      // values, pairwise (the storage order and the key comparison deliberately differ, as in
      // PostgreSQL — json.md §5).
      for (let i = 0; i < a.members.length; i++) {
        const kc = byteCmp(utf8Bytes(a.members[i]!.key), utf8Bytes(bm[i]!.key));
        if (kc !== 0) return kc;
        const vc = jsonNodeCmpNested(a.members[i]!.value, bm[i]!.value);
        if (vc !== 0) return vc;
      }
      return 0;
    }
  }
}

// jsonbDistinctKey appends a collision-free STRUCTURAL key of a jsonb node to a DISTINCT / GROUP BY
// / set-operation value key (executor.ts distinctValueKey): two nodes produce the same key iff
// jsonNodeCmp === 0. A number keys on its value-canonical decimal string, exactly as a `decimal`
// column does (spec/design/decimal.md §5), so `1`, `1.0`, `1.00` and `1e0` share one bucket — the
// canonical render (jsonbOut) preserves scale and would split them. Strings are length-prefixed
// (UTF-8 byte length, the Go/Rust key's unit); containers frame their count and recurse; keys are
// length-prefixed in canonical order (json.md §2.3).
export function jsonbDistinctKey(n: JsonNode, out: string[]): void {
  switch (n.kind) {
    case "null":
      out.push("n");
      break;
    case "bool":
      out.push(n.value ? "t" : "f");
      break;
    case "number":
      out.push("d", n.dec.canonicalString(), ";");
      break;
    case "string":
      out.push("s", utf8Bytes(n.value).length.toString(), ":", n.value);
      break;
    case "array":
      out.push("a", n.elements.length.toString(), ":");
      for (const e of n.elements) jsonbDistinctKey(e, out);
      break;
    case "object":
      out.push("o", n.members.length.toString(), ":");
      for (const m of n.members) {
        out.push(utf8Bytes(m.key).length.toString(), ":", m.key);
        jsonbDistinctKey(m.value, out);
      }
      break;
  }
}

// keyCmp is the canonical object-key STORAGE order (spec/design/json.md §2.3): shorter key first, ties
// broken bytewise (over UTF-8 BYTES) — PostgreSQL's jsonb key order. The canonicalizer sorts by this;
// the comparator walks members in this order but compares the keys themselves bytewise (§5).
export function keyCmp(a: string, b: string): number {
  const ba = utf8Bytes(a);
  const bb = utf8Bytes(b);
  if (ba.length !== bb.length) return ba.length < bb.length ? -1 : 1;
  return byteCmp(ba, bb);
}

// ---------------------------------------------------------------------------------------------
// Parsing (RFC 8259). `jsonbIn` canonicalizes; `validateJson` validates and the caller stores
// verbatim.
// ---------------------------------------------------------------------------------------------

// MAX_JSON_DEPTH is the maximum nesting depth of a `json`/`jsonb` document (spec/design/json.md
// §6.4): the largest number of containers (arrays/objects) on any root-to-leaf path — a scalar is
// depth 0, `[]` depth 1. Every producer (the text parser, the constructors, the on-disk decoder)
// enforces it, so every recursive walk over a node (compare, render, codec, containment) is bounded
// by it — a deeply nested untrusted document would otherwise overflow V8's call stack as an uncoded
// RangeError. A fixed, cross-core constant sized for the weakest core's native stack; it also
// bounds jsonpath program nesting.
export const MAX_JSON_DEPTH = 256;

// tooDeep is `54001` statement_too_complex — a document (or constructor result) deeper than
// MAX_JSON_DEPTH (spec/design/json.md §6.4).
export function tooDeep(): EngineError {
  return engineError(
    "statement_too_complex",
    `json nesting depth exceeds the maximum of ${MAX_JSON_DEPTH}`,
  );
}

// checkDepth enforces MAX_JSON_DEPTH on a constructed `jsonb` node — the constructor gate (json.md
// §6.4): an operation that nests existing values inside a new container checks its result. The walk
// stops one level past the limit, so it never recurses deeper than MAX_JSON_DEPTH + 1.
export function checkDepth(node: JsonNode): void {
  if (exceedsDepth(node, MAX_JSON_DEPTH)) throw tooDeep();
}

// exceedsDepth reports whether `node` nests more than `budget` containers deep.
function exceedsDepth(node: JsonNode, budget: number): boolean {
  if (node.kind === "array") {
    return budget === 0 || node.elements.some((e) => exceedsDepth(e, budget - 1));
  }
  if (node.kind === "object") {
    return budget === 0 || node.members.some((m) => exceedsDepth(m.value, budget - 1));
  }
  return false;
}

// checkTextDepth enforces MAX_JSON_DEPTH on a constructed textual `json` value (json.md §6.4) — a
// NON-recursive bracket scan of well-formed JSON text (brackets inside strings are skipped). Scans
// UTF-16 code units: every structural character is ASCII, and a surrogate never equals one.
export function checkTextDepth(text: string): void {
  let depth = 0;
  let inString = false;
  let escaped = false;
  for (let i = 0; i < text.length; i++) {
    const c = text.charCodeAt(i);
    if (inString) {
      if (escaped) escaped = false;
      else if (c === 0x5c /* \ */) escaped = true;
      else if (c === 0x22 /* " */) inString = false;
      continue;
    }
    if (c === 0x22 /* " */) {
      inString = true;
    } else if (c === 0x5b /* [ */ || c === 0x7b /* { */) {
      depth++;
      if (depth > MAX_JSON_DEPTH) throw tooDeep();
    } else if (c === 0x5d /* ] */ || c === 0x7d /* } */) {
      if (depth > 0) depth--;
    }
  }
}

// escapeSyntaxError is PostgreSQL's 22P02 `invalid input syntax for type {typeName}` carrying one of
// its json_errdetail / jsonpath-scanner sentences as the Detail (error-fields.md §9.2) — the
// `\u`-escape family, whose text jed matches byte-for-byte.
export function escapeSyntaxError(typeName: string, detail: string): EngineError {
  return engineError(
    "invalid_text_representation",
    "invalid input syntax for type " + typeName,
  ).withDetail(detail);
}

// escapeFormatError is a `\u` escape not followed by four hex digits (PG
// JSON_UNICODE_ESCAPE_FORMAT).
function escapeFormatError(): EngineError {
  return escapeSyntaxError("json", '"\\u" must be followed by four hexadecimal digits.');
}

// HIGH_SURROGATE_DETAIL is the Detail of a high surrogate followed by another high surrogate (PG
// JSON_UNICODE_HIGH_SURROGATE, and the jsonpath scanner's same sentence).
export const HIGH_SURROGATE_DETAIL = "Unicode high surrogate must not follow a high surrogate.";

// LOW_SURROGATE_DETAIL is the Detail of a low surrogate without a preceding high one, or a high
// surrogate not followed by a low one (PG JSON_UNICODE_LOW_SURROGATE, and the jsonpath scanner's).
export const LOW_SURROGATE_DETAIL = "Unicode low surrogate must follow a high surrogate.";

// unicodeZeroError is 22P05 for a decoded `\u0000` (PG JSON_UNICODE_CODE_POINT_ZERO; the jsonpath
// scanner raises the same): text cannot hold the NUL character (json.md §6.2).
export function unicodeZeroError(): EngineError {
  return engineError("untranslatable_character", "unsupported Unicode escape sequence").withDetail(
    "\\u0000 cannot be converted to text.",
  );
}

// jsonbKey is the jsonb-order-preserving key of a document (encoding.md §2.13): a rank byte then a
// self-delimiting body, recursively — 0x01 the root empty array, 0x02 null, 0x03 string
// (text-terminated-escape), 0x04 number (the value's decimal key, scale-independent), 0x05 false,
// 0x06 true, 0x07 array (u32 BE count, then each element's node), 0x08 object (u32 BE count, then each
// member's terminated key and value node in canonical key order). Two documents share a key exactly
// when they are =. Exercised as the jsonb[] GIN element term (gin.md §4.6).
export function jsonbKey(doc: JsonNode): Uint8Array {
  if (doc.kind === "array" && doc.elements.length === 0) return Uint8Array.of(0x01);
  const out: number[] = [];
  jsonbKeyNode(doc, out);
  return Uint8Array.from(out);
}

function pushBytes(out: number[], bytes: Uint8Array): void {
  for (const b of bytes) out.push(b);
}

function pushU32(out: number[], n: number): void {
  out.push((n >>> 24) & 0xff, (n >>> 16) & 0xff, (n >>> 8) & 0xff, n & 0xff);
}

function jsonbKeyNode(node: JsonNode, out: number[]): void {
  switch (node.kind) {
    case "null":
      out.push(0x02);
      return;
    case "string":
      out.push(0x03);
      pushBytes(out, encodeTerminated(UTF8.encode(node.value)));
      return;
    case "number":
      out.push(0x04);
      pushBytes(out, node.dec.encodeKey());
      return;
    case "bool":
      out.push(node.value ? 0x06 : 0x05);
      return;
    case "array":
      out.push(0x07);
      pushU32(out, node.elements.length);
      for (const e of node.elements) jsonbKeyNode(e, out);
      return;
    case "object":
      // A jsonb object's members are already in canonical key order with unique keys.
      out.push(0x08);
      pushU32(out, node.members.length);
      for (const m of node.members) {
        pushBytes(out, encodeTerminated(UTF8.encode(m.key)));
        jsonbKeyNode(m.value, out);
      }
      return;
  }
}

// jsonbIn parses + canonicalizes JSON text into a jsonb node tree (`jsonb_in` — spec/design/json.md
// §6.2): numbers → Decimal, object keys deduped last-wins then sorted length-then-bytewise.
// Malformed input → 22P02; a `\u0000` escape → 22P05.
export function jsonbIn(input: string): JsonNode {
  return new JsonParser(UTF8.encode(input), true, true).parseDocument();
}

// validateJson validates JSON text well-formedness (`json_in` — spec/design/json.md §4); the caller
// stores the original bytes verbatim. Malformed input → 22P02. Like PostgreSQL's json_in this only
// lexes: a `\u` escape must have four hex digits, but `\u0000` and an unpaired surrogate are accepted
// (they fail later, in a function that de-escapes the string — json.md §4.2).
export function validateJson(input: string): void {
  new JsonParser(UTF8.encode(input), false, false).parseDocument();
}

// parsePreservingJson parses JSON text into a node tree WITHOUT canonicalizing (object key order +
// duplicates preserved) — the on-demand structural parse a `json` operator needs
// (spec/design/json.md §4). Strings are de-escaped, so a `\u0000` (22P05) or an unpaired surrogate
// (22P02) anywhere in the document raises (PG's need_escapes parse, json.md §4.2).
export function parsePreservingJson(
  input: string,
  reserveNumber?: (bytes: number) => void,
): JsonNode {
  const parser = new JsonParser(UTF8.encode(input), false, true);
  parser.reserveNumber = reserveNumber;
  return parser.parseDocument();
}

// parseShapeJson is the node SHAPE of JSON text, for a consumer that never reads string contents
// (json_typeof, json_array_length, IS JSON without UNIQUE KEYS — PG lexes these without
// need_escapes): every string (member names included) is left EMPTY, and `\u` escapes are only
// lexed, never decoded or checked (json.md §4.2).
export function parseShapeJson(input: string): JsonNode {
  return new JsonParser(UTF8.encode(input), false, false).parseDocument();
}

// parsePreservingJsonUnlessRoot is the node tree of a `json` argument to a de-escaping function that
// raises a kind error on a root container of the wrong kind (wrongRoot is "[" or "{"). PostgreSQL
// raises that error at the root's opening bracket, before lexing anything inside it, so such a root
// is returned as its parseShapeJson (the caller raises the kind error and reads no string); any other
// root is parsePreservingJson'd, its escapes checked first (json.md §4.2).
export function parsePreservingJsonUnlessRoot(input: string, wrongRoot: "[" | "{"): JsonNode {
  const start = skipJsonWs(input, 0);
  if (input[start] === wrongRoot) return parseShapeJson(input);
  return parsePreservingJson(input);
}

// checkJsonEscapes checks the escapes of every string token of well-formed JSON text the way a
// de-escaping parse would (PG lexes a `json` argument with need_escapes for every function that reads
// string contents): the first `\u0000` (22P05) or unpaired surrogate (22P02) in document order raises
// (json.md §4.2).
export function checkJsonEscapes(text: string): void {
  // Only a `\u` escape can fail the check, so a document without one skips the scan.
  if (!text.includes("\\u")) return;
  new JsonParser(UTF8.encode(text), false, true).checkStringEscapes();
}

// utf8Len is the UTF-8 lead-byte length (1..4). A continuation/invalid lead byte returns 1 so the
// copy path's decode check rejects it.
function utf8Len(lead: number): number {
  if (lead < 0x80) return 1;
  if (lead >>> 5 === 0b110) return 2;
  if (lead >>> 4 === 0b1110) return 3;
  if (lead >>> 3 === 0b11110) return 4;
  return 1;
}

// Each decode is one string code point, so U+FEFF is content, never a stream BOM.
const ASCII_DECODER = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

// JsonTokType is one of PostgreSQL's JSON token types (src/common/jsonapi.c JsonTokenType).
type JsonTokType =
  | "objStart"
  | "objEnd"
  | "arrStart"
  | "arrEnd"
  | "comma"
  | "colon"
  | "string"
  | "number"
  | "true"
  | "false"
  | "null"
  | "end";

// JsonParseContext names where the parser stood when it met an unexpected token (PostgreSQL's
// JsonParseContext); it picks the `Expected …` Detail (error-fields.md §9.9.3).
type JsonParseContext =
  | "end"
  | "value"
  | "string"
  | "objectStart"
  | "objectLabel"
  | "objectNext"
  | "arrayNext";

const EXPECTED_DETAIL: Record<JsonParseContext, string> = {
  end: "Expected end of input, but found",
  value: "Expected JSON value, but found",
  string: "Expected string, but found",
  objectStart: 'Expected string or "}", but found',
  objectLabel: 'Expected ":", but found',
  objectNext: 'Expected "," or "}", but found',
  arrayNext: 'Expected "," or "]", but found',
};

const TOKEN_DECODER = new TextDecoder();

// jsonSyntaxError is PostgreSQL's 22P02 `invalid input syntax for type json` with a json_errdetail
// sentence (error-fields.md §9.9.3).
function jsonSyntaxError(detail: string): EngineError {
  return escapeSyntaxError("json", detail);
}

// isJsonAlnum is PostgreSQL's JSON_ALPHANUMERIC_CHAR: a letter, digit, `_`, or a non-ASCII byte.
function isJsonAlnum(c: number): boolean {
  return (
    (c >= 0x61 && c <= 0x7a) ||
    (c >= 0x41 && c <= 0x5a) ||
    (c >= 0x30 && c <= 0x39) ||
    c === 0x5f ||
    c >= 0x80
  );
}

// JsonParser is PostgreSQL's recursive-descent JSON parser over its lexer (src/common/jsonapi.c
// pg_parse_json / json_lex), so the first error it meets — and its json_errdetail sentence — is
// PostgreSQL's (error-fields.md §9.9.3). The current token is lexed when the previous one is
// consumed. It iterates over UTF-8 bytes.
class JsonParser {
  // Optional host conversion budget. A short exponent can expand to many limbs.
  reserveNumber?: (bytes: number) => void;
  private buf: Uint8Array;
  // pos is the lexer's cursor: the end of the current token.
  private pos = 0;
  // The current token: its type and its byte span [tokStart, tokEnd).
  private tokType: JsonTokType = "end";
  private tokStart = 0;
  private tokEnd = 0;
  // tokString is the current string token's de-escaped content (empty without needEscapes).
  private tokString = "";
  // canonicalize: when true (jsonb), objects dedup last-wins and sort keys; when false (json
  // validation / on-demand parse), members are kept in input order with duplicates.
  private canonicalize: boolean;
  // needEscapes: PostgreSQL's need_escapes (json.md §4.2) — when true, strings are de-escaped
  // (surrogate pairs combined, and `\u0000` (22P05) or an unpaired surrogate (22P02) rejected); when
  // false (json_in, parseShapeJson), escapes are only lexed and strings are left empty.
  private needEscapes: boolean;
  // depth: the current container nesting depth (spec/design/json.md §6.4) — entering the
  // MAX_JSON_DEPTH + 1-th `[`/`{` aborts 54001 before parsing anything inside it.
  private depth = 0;

  constructor(buf: Uint8Array, canonicalize: boolean, needEscapes: boolean) {
    this.buf = buf;
    this.canonicalize = canonicalize;
    this.needEscapes = needEscapes;
  }

  // checkStringEscapes de-escapes every string token of well-formed JSON (checkJsonEscapes).
  checkStringEscapes(): void {
    let p = 0;
    while (p < this.buf.length) {
      if (this.buf[p] === 0x22 /* " */) p = this.lexString(p).end;
      else p++;
    }
  }

  // decodeStringToken decodes a buffer holding exactly one string token (verbatim navigation).
  decodeStringToken(): string {
    return this.lexString(0).value;
  }

  // parseDocument: a full JSON document — the first token, one value, then the end of input
  // (PostgreSQL's pg_parse_json).
  parseDocument(): JsonNode {
    this.lex();
    const node = this.parseValue();
    if (this.tokType !== "end") throw this.parseError("end");
    return node;
  }

  // tokenText is the current token's text as written.
  private tokenText(): string {
    return TOKEN_DECODER.decode(this.buf.subarray(this.tokStart, this.tokEnd));
  }

  // parseError is PostgreSQL's report_parse_error + json_errdetail: at the end of input "The input
  // string ended unexpectedly.", else the context's `Expected …` sentence naming the current token.
  private parseError(ctx: JsonParseContext): EngineError {
    if (this.tokType === "end") return jsonSyntaxError("The input string ended unexpectedly.");
    return jsonSyntaxError(`${EXPECTED_DETAIL[ctx]} "${this.tokenText()}".`);
  }

  // invalidToken is JSON_INVALID_TOKEN over the byte span [start, end).
  private invalidToken(start: number, end: number): EngineError {
    const text = TOKEN_DECODER.decode(this.buf.subarray(start, end));
    return jsonSyntaxError(`Token "${text}" is invalid.`);
  }

  // at reports whether the current token is of type `type` (a method, so a loop re-reads the field
  // after lex() moves it).
  private at(type: JsonTokType): boolean {
    return this.tokType === type;
  }

  // expect consumes the current token when it is of type `type`, else reports ctx.
  private expect(ctx: JsonParseContext, type: JsonTokType): void {
    if (this.tokType !== type) throw this.parseError(ctx);
    this.lex();
  }

  // descend enters one container level, enforcing MAX_JSON_DEPTH (json.md §6.4).
  private descend(): void {
    this.depth++;
    if (this.depth > MAX_JSON_DEPTH) throw tooDeep();
  }

  // lex reads the next token (PostgreSQL's json_lex). A lexing error is raised here, where the
  // token is reached.
  private lex(): void {
    let p = this.pos;
    while (p < this.buf.length) {
      const c = this.buf[p]!;
      if (c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d) p++;
      else break;
    }
    this.tokStart = p;
    if (p >= this.buf.length) {
      this.tokType = "end";
      this.tokEnd = p;
      this.pos = p;
      return;
    }
    const c = this.buf[p]!;
    let punct: JsonTokType | null = null;
    if (c === 0x7b) punct = "objStart";
    else if (c === 0x7d) punct = "objEnd";
    else if (c === 0x5b) punct = "arrStart";
    else if (c === 0x5d) punct = "arrEnd";
    else if (c === 0x2c) punct = "comma";
    else if (c === 0x3a) punct = "colon";
    if (punct !== null) {
      this.tokType = punct;
      this.tokEnd = p + 1;
      this.pos = p + 1;
      return;
    }
    if (c === 0x22 /* " */) {
      const r = this.lexString(p);
      this.tokType = "string";
      this.tokString = r.value;
      this.tokEnd = r.end;
      this.pos = r.end;
      return;
    }
    if (c === 0x2d /* - */ || (c >= 0x30 && c <= 0x39)) {
      const end = this.lexNumber(p, c === 0x2d ? p + 1 : p);
      this.tokType = "number";
      this.tokEnd = end;
      this.pos = end;
      return;
    }
    // A word: the run of alphanumeric bytes. Only true, false, and null are tokens; an empty run is
    // the one unexpected character.
    let q = p;
    while (q < this.buf.length && isJsonAlnum(this.buf[q]!)) q++;
    if (q === p) throw this.invalidToken(p, p + 1);
    const word = TOKEN_DECODER.decode(this.buf.subarray(p, q));
    if (word === "true") this.tokType = "true";
    else if (word === "false") this.tokType = "false";
    else if (word === "null") this.tokType = "null";
    else throw this.invalidToken(p, q);
    this.tokEnd = q;
    this.pos = q;
  }

  // parseValue parses one value by its first token: an object, an array, or a scalar.
  private parseValue(): JsonNode {
    if (this.tokType === "objStart") return this.parseObject();
    if (this.tokType === "arrStart") return this.parseArray();
    return this.parseScalar();
  }

  // parseScalar consumes a string, number, or keyword token (PostgreSQL's parse_scalar). A number's
  // value is built after the next token is lexed, as PostgreSQL's semantic action runs then.
  private parseScalar(): JsonNode {
    switch (this.tokType) {
      case "string": {
        const value = this.tokString;
        this.lex();
        return { kind: "string", value };
      }
      case "number": {
        const start = this.tokStart;
        const end = this.tokEnd;
        this.lex();
        return this.numberNode(start, end);
      }
      case "true":
        this.lex();
        return { kind: "bool", value: true };
      case "false":
        this.lex();
        return { kind: "bool", value: false };
      case "null":
        this.lex();
        return { kind: "null" };
      default:
        throw this.parseError("value");
    }
  }

  // parseObject: past `{`, a `}` ends it; a string starts a member, and members repeat while a `,`
  // follows; then the token must be `}` (PostgreSQL's parse_object).
  private parseObject(): JsonNode {
    this.descend();
    this.lex(); // consume '{'
    let members: JsonMember[] = [];
    if (this.tokType === "string") {
      members.push(this.parseMember());
      while (this.at("comma")) {
        this.lex();
        members.push(this.parseMember());
      }
    } else if (this.tokType !== "objEnd") {
      throw this.parseError("objectStart");
    }
    this.expect("objectNext", "objEnd");
    this.depth--;
    if (this.canonicalize) members = canonicalizeObject(members);
    return { kind: "object", members };
  }

  // parseMember: a string key, a `:`, then a value (PostgreSQL's parse_object_field).
  private parseMember(): JsonMember {
    if (this.tokType !== "string") throw this.parseError("string");
    const key = this.tokString;
    this.lex();
    this.expect("objectLabel", "colon");
    const value = this.parseValue();
    return { key, value };
  }

  // parseArray: past `[`, unless `]` follows, elements repeat while a `,` follows; then the token
  // must be `]` (PostgreSQL's parse_array).
  private parseArray(): JsonNode {
    this.descend();
    this.lex(); // consume '['
    const elements: JsonNode[] = [];
    if (this.tokType !== "arrEnd") {
      elements.push(this.parseValue());
      while (this.at("comma")) {
        this.lex();
        elements.push(this.parseValue());
      }
    }
    this.expect("arrayNext", "arrEnd");
    this.depth--;
    return { kind: "array", elements };
  }

  // lexString lexes the string token whose opening `"` is at start — a port of PostgreSQL's
  // json_lex_string. RFC 8259: `\" \\ \/ \b \f \n \r \t` and `\uXXXX`; unescaped control characters
  // (< 0x20) are rejected. With needEscapes the content is decoded: a high surrogate must be followed
  // directly by a `\u` low surrogate (the pair combines), anything else after it — and a low
  // surrogate without one — is 22P02 with PG's Detail, and a decoded `\u0000` is 22P05. Without it
  // the content is not built (an empty string is returned). Returns the content and the token's end.
  private lexString(start: number): { value: string; end: number } {
    const buf = this.buf;
    let p = start + 1; // past the opening '"'
    let out = "";
    // hiSurrogate: a pending high surrogate awaiting its low half (PG's hi_surrogate); -1 = none.
    let hiSurrogate = -1;
    for (;;) {
      if (p >= buf.length) throw this.invalidToken(start, buf.length);
      const c = buf[p]!;
      if (c === 0x22 /* " */) {
        if (hiSurrogate !== -1) throw escapeSyntaxError("json", LOW_SURROGATE_DETAIL);
        return { value: out, end: p + 1 };
      }
      if (c === 0x5c /* \ */) {
        p++;
        if (p >= buf.length) throw this.invalidToken(start, buf.length);
        const e = buf[p]!;
        if (e === 0x75 /* u */) {
          let ch = 0;
          for (let i = 0; i < 4; i++) {
            p++;
            if (p >= buf.length) throw this.invalidToken(start, buf.length);
            const nib = hexNibble(buf[p]!);
            if (nib < 0) throw escapeFormatError();
            ch = (ch << 4) | nib;
          }
          p++;
          if (!this.needEscapes) continue;
          if (ch >= 0xd800 && ch <= 0xdbff) {
            if (hiSurrogate !== -1) throw escapeSyntaxError("json", HIGH_SURROGATE_DETAIL);
            hiSurrogate = ch;
            continue;
          } else if (ch >= 0xdc00 && ch <= 0xdfff) {
            if (hiSurrogate === -1) throw escapeSyntaxError("json", LOW_SURROGATE_DETAIL);
            ch = 0x10000 + (((hiSurrogate - 0xd800) << 10) | (ch - 0xdc00));
            hiSurrogate = -1;
          }
          if (hiSurrogate !== -1) throw escapeSyntaxError("json", LOW_SURROGATE_DETAIL);
          if (ch === 0) throw unicodeZeroError();
          out += String.fromCodePoint(ch);
          continue;
        }
        if (this.needEscapes && hiSurrogate !== -1) {
          throw escapeSyntaxError("json", LOW_SURROGATE_DETAIL);
        }
        let decoded: string;
        switch (e) {
          case 0x22: // "
            decoded = '"';
            break;
          case 0x5c: // backslash
            decoded = "\\";
            break;
          case 0x2f: // /
            decoded = "/";
            break;
          case 0x62: // b
            decoded = "\b";
            break;
          case 0x66: // f
            decoded = "\f";
            break;
          case 0x6e: // n
            decoded = "\n";
            break;
          case 0x72: // r
            decoded = "\r";
            break;
          case 0x74: // t
            decoded = "\t";
            break;
          default: {
            // Not a valid escape: the Detail names the backslash and the one character after it.
            const end = Math.min(p + utf8Len(e), buf.length);
            const text = TOKEN_DECODER.decode(buf.subarray(p, end));
            throw jsonSyntaxError(`Escape sequence "\\${text}" is invalid.`);
          }
        }
        if (this.needEscapes) out += decoded;
        p++;
      } else if (hiSurrogate !== -1) {
        throw escapeSyntaxError("json", LOW_SURROGATE_DETAIL);
      } else if (c <= 0x1f) {
        const hex = c.toString(16).padStart(2, "0");
        throw jsonSyntaxError(`Character with value 0x${hex} must be escaped.`);
      } else {
        // Copy one UTF-8 code point verbatim. Determine its byte length, decode-check it (fatal), and
        // append the decoded text. The input is UTF-8 encoded from a JS string, so it is well formed.
        const len = utf8Len(c);
        const end = Math.min(p + len, buf.length);
        if (this.needEscapes) {
          let text: string;
          try {
            text = ASCII_DECODER.decode(buf.subarray(p, end));
          } catch {
            throw this.invalidToken(start, end);
          }
          out += text;
        }
        p = end;
      }
    }
  }

  // lexNumber lexes the number token starting at start (its `-` or first digit; s is past any `-`)
  // — PostgreSQL's json_lex_number: `0` or `1-9` digits, an optional `.` and digits, an optional
  // exponent; a missing digit sequence marks the token invalid without ending it, and trailing
  // alphanumeric bytes are taken into it (and make it invalid). Returns the token's end.
  private lexNumber(start: number, s: number): number {
    const buf = this.buf;
    let p = s;
    let error = false;
    if (p < buf.length && buf[p] === 0x30) {
      p++;
    } else if (p < buf.length && buf[p]! >= 0x31 && buf[p]! <= 0x39) {
      while (p < buf.length && this.isDigit(buf[p]!)) p++;
    } else {
      error = true;
    }
    if (p < buf.length && buf[p] === 0x2e /* . */) {
      p++;
      if (p >= buf.length || !this.isDigit(buf[p]!)) error = true;
      else while (p < buf.length && this.isDigit(buf[p]!)) p++;
    }
    if (p < buf.length && (buf[p] === 0x65 || buf[p] === 0x45) /* e E */) {
      p++;
      if (p < buf.length && (buf[p] === 0x2b || buf[p] === 0x2d)) p++;
      if (p >= buf.length || !this.isDigit(buf[p]!)) error = true;
      else while (p < buf.length && this.isDigit(buf[p]!)) p++;
    }
    while (p < buf.length && isJsonAlnum(buf[p]!)) {
      p++;
      error = true;
    }
    if (error) throw this.invalidToken(start, p);
    return p;
  }

  // numberNode builds the exact Decimal of a well-formed number token [start, end). The value is
  // built via the shared decimal-from-parts path so a jsonb number reads identically to a numeric
  // literal (`1e2` → `100`, `1.50` keeps scale 2). An out-of-cap magnitude → 22003.
  private numberNode(start: number, end: number): JsonNode {
    const buf = this.buf;
    let p = start;
    let neg = false;
    if (buf[p] === 0x2d /* - */) {
      neg = true;
      p++;
    }
    const intStart = p;
    while (p < end && this.isDigit(buf[p]!)) p++;
    const intPart = this.asciiSlice(intStart, p);
    let frac = "";
    if (p < end && buf[p] === 0x2e /* . */) {
      p++;
      const fs = p;
      while (p < end && this.isDigit(buf[p]!)) p++;
      frac = this.asciiSlice(fs, p);
    }
    let exp: number | null = null;
    if (p < end && (buf[p] === 0x65 || buf[p] === 0x45) /* e E */) {
      p++;
      let esign = 1;
      if (buf[p] === 0x2d /* - */) {
        esign = -1;
        p++;
      } else if (buf[p] === 0x2b /* + */) {
        p++;
      }
      let mag = 0;
      while (p < end && this.isDigit(buf[p]!)) {
        // Clamp to the decimal exponent limit while scanning (decimal.ts EXP_LIMIT); an exponent this
        // large already drives the value past the caps → 22003.
        mag = Math.min(mag * 10 + (buf[p]! - 0x30), EXP_LIMIT);
        p++;
      }
      exp = esign * mag;
    }
    const [digits, scale] = decimalFromParts(intPart, frac, exp);
    this.reserveNumber?.(40 + 2 * digits.length);
    const d = Decimal.fromDigitsScale(neg, digits, scale).checkCap();
    return { kind: "number", dec: d };
  }

  private isDigit(c: number): boolean {
    return c >= 0x30 && c <= 0x39;
  }

  // asciiSlice returns the ASCII text of buf[from, to) (a number token is pure ASCII).
  private asciiSlice(from: number, to: number): string {
    let s = "";
    for (let i = from; i < to; i++) s += String.fromCharCode(this.buf[i]!);
    return s;
  }
}

// hexNibble is one hex digit's value (0–15) from its byte, or -1.
function hexNibble(d: number): number {
  if (d >= 0x30 && d <= 0x39) return d - 0x30;
  if (d >= 0x61 && d <= 0x66) return d - 0x61 + 10;
  if (d >= 0x41 && d <= 0x46) return d - 0x41 + 10;
  return -1;
}

// makeObject builds a canonical `jsonb` object node from (key, value) members — last-wins dedup then
// the canonical key sort (json.md §2.3). The constructor for `jsonb_build_object` (B1) and the future
// `jsonb_object`, reusing the parser's canonicalizer so a built object is byte-identical to a parsed
// one.
export function makeObject(members: JsonMember[]): JsonNode {
  return { kind: "object", members: canonicalizeObject(members) };
}

// hasDuplicateKeys detects a duplicate object key anywhere in the tree — for `IS JSON WITH UNIQUE
// KEYS` (json-sql-functions.md §5). The node must be parsed with `parsePreservingJson` (which keeps
// duplicate keys); this walks every object (and recurses into member values and array elements).
export function hasDuplicateKeys(node: JsonNode): boolean {
  switch (node.kind) {
    case "object": {
      const members = node.members;
      const seen = new Set<string>();
      for (const m of members) {
        if (seen.has(m.key)) return true;
        seen.add(m.key);
      }
      return members.some((m) => hasDuplicateKeys(m.value));
    }
    case "array":
      return node.elements.some(hasDuplicateKeys);
    default:
      return false;
  }
}

// canonicalizeObject canonicalizes object members (spec/design/json.md §2.3): drop duplicate keys
// keeping the LAST occurrence (PG jsonb last-wins), then sort the survivors length-then-bytewise.
// Done before sorting so the stored object has unique keys in canonical order — a pure function of
// input.
function canonicalizeObject(members: JsonMember[]): JsonMember[] {
  // Array.prototype.sort is stable, so occurrences of one key stay in input order and the last of
  // each run is the last-wins survivor. Sorting first keeps this O(n log n) in the member count,
  // which a caller (an aggregate, a cast of long text) can make arbitrarily large.
  const sorted = members.slice().sort((a, b) => keyCmp(a.key, b.key));
  const out: JsonMember[] = [];
  for (const m of sorted) {
    const last = out.length - 1;
    if (last >= 0 && out[last]!.key === m.key) out[last] = m;
    else out.push(m);
  }
  return out;
}

// ---------------------------------------------------------------------------------------------
// Output (`jsonbOut` — the canonical PG render). `json_out` is the stored verbatim text.
// ---------------------------------------------------------------------------------------------

// jsonbOut renders a jsonb node to the canonical PG text (spec/design/json.md §6.2): one space after
// each `:` and `,`, keys in canonical order, numbers via the Decimal renderer (scale preserved),
// strings JSON-escaped, `true`/`false`/`null` lowercase.
export function jsonbOut(node: JsonNode): string {
  const parts: string[] = [];
  writeNode(node, parts);
  return parts.join("");
}

function writeNode(node: JsonNode, out: string[]): void {
  switch (node.kind) {
    case "null":
      out.push("null");
      break;
    case "bool":
      out.push(node.value ? "true" : "false");
      break;
    case "number":
      out.push(node.dec.render());
      break;
    case "string":
      writeJsonString(node.value, out);
      break;
    case "array":
      out.push("[");
      for (let i = 0; i < node.elements.length; i++) {
        if (i > 0) out.push(", ");
        writeNode(node.elements[i]!, out);
      }
      out.push("]");
      break;
    case "object":
      out.push("{");
      for (let i = 0; i < node.members.length; i++) {
        if (i > 0) out.push(", ");
        writeJsonString(node.members[i]!.key, out);
        out.push(": ");
        writeNode(node.members[i]!.value, out);
      }
      out.push("}");
      break;
  }
}

// jsonCompactOut renders a node tree to COMPACT JSON text — no space after `:` or `,` — the form
// PG's `json` processing functions (`json_strip_nulls`, `to_json`, the json builders) emit (a `json`
// value's output style, distinct from `jsonb`'s spaced canonical form). Members render in their node
// order (the caller controls canonicalization; a `json`-on-demand parse keeps input order).
export function jsonCompactOut(node: JsonNode): string {
  const parts: string[] = [];
  writeCompact(node, parts);
  return parts.join("");
}

function writeCompact(node: JsonNode, out: string[]): void {
  switch (node.kind) {
    case "null":
      out.push("null");
      break;
    case "bool":
      out.push(node.value ? "true" : "false");
      break;
    case "number":
      out.push(node.dec.render());
      break;
    case "string":
      writeJsonString(node.value, out);
      break;
    case "array":
      out.push("[");
      for (let i = 0; i < node.elements.length; i++) {
        if (i > 0) out.push(",");
        writeCompact(node.elements[i]!, out);
      }
      out.push("]");
      break;
    case "object":
      out.push("{");
      for (let i = 0; i < node.members.length; i++) {
        if (i > 0) out.push(",");
        writeJsonString(node.members[i]!.key, out);
        out.push(":");
        writeCompact(node.members[i]!.value, out);
      }
      out.push("}");
      break;
  }
}

// writeJsonString JSON-escapes a string the way PG escape_json does: quote, escape `"` and `\`, the
// short escapes for `\b \f \n \r \t`, other control chars (< 0x20) as `\u00XX` (lowercase hex); `/`
// is NOT escaped and non-ASCII is emitted as raw UTF-8. Iterates by code point (the escape decision
// is per-character) while sorting/comparison stays bytewise.
export function writeJsonString(s: string, out: string[]): void {
  out.push('"');
  for (const ch of s) {
    switch (ch) {
      case '"':
        out.push('\\"');
        break;
      case "\\":
        out.push("\\\\");
        break;
      case "\b":
        out.push("\\b");
        break;
      case "\f":
        out.push("\\f");
        break;
      case "\n":
        out.push("\\n");
        break;
      case "\r":
        out.push("\\r");
        break;
      case "\t":
        out.push("\\t");
        break;
      default: {
        const code = ch.codePointAt(0)!;
        if (code < 0x20) {
          out.push("\\u" + code.toString(16).padStart(4, "0"));
        } else {
          out.push(ch);
        }
      }
    }
  }
  out.push('"');
}

// ---------------------------------------------------------------------------------------------
// Accessor operators (`-> ->> #> #>>`, spec/design/json-sql-functions.md §1) — jsonb kernels over
// the canonical node tree. (The `json` overloads, which return verbatim sub-text, are the
// "Verbatim `json` navigation" section below — json.md §4.)
// ---------------------------------------------------------------------------------------------

// getField is `jsonb -> text`: an object field by key. null (→ SQL NULL) if the node is not an
// object or the key is absent. A duplicate-key object cannot occur (jsonb is canonical, unique keys).
export function getField(node: JsonNode, key: string): JsonNode | null {
  if (node.kind !== "object") return null;
  for (const m of node.members) {
    if (m.key === key) return m.value;
  }
  return null;
}

// getIndex is `jsonb -> int`: an array element by index (a negative index counts from the end). null
// (→ SQL NULL) if the node is not an array or the index is out of range. `idx` is a bigint (the TS
// core's integer representation — CLAUDE.md §2).
// getRootIndex is `jsonb -> int` applied to a WHOLE document (json-sql-functions.md §1): an array
// element by index, or — PostgreSQL's raw-scalar quirk — the document itself when it is a top-level
// scalar and the index names its single pseudo-array element (0 or -1): `'"x"'::jsonb -> 0` is `"x"`.
// An object, or any other index, → null (SQL NULL). Only the operator's root sees the pseudo-array;
// a `#>` path step over a nested scalar is a miss (getIndex).
export function getRootIndex(node: JsonNode, idx: bigint): JsonNode | null {
  if (isScalar(node)) return idx === 0n || idx === -1n ? node : null;
  return getIndex(node, idx);
}

export function getIndex(node: JsonNode, idx: bigint): JsonNode | null {
  if (node.kind !== "array") return null;
  const len = BigInt(node.elements.length);
  const i = idx < 0n ? len + idx : idx;
  if (i >= 0n && i < len) return node.elements[Number(i)]!;
  return null;
}

// getPath is `jsonb #> text[]`: navigate a path of text steps. At each step an object uses the step
// as a key; an array parses the step as an integer index (a non-integer or out-of-range step → null).
// An empty path returns the whole node (PG). null (→ SQL NULL) if any step fails.
export function getPath(node: JsonNode, path: string[]): JsonNode | null {
  let cur: JsonNode = node;
  for (const step of path) {
    if (cur.kind === "object") {
      const next = getField(cur, step);
      if (next === null) return null;
      cur = next;
    } else if (cur.kind === "array") {
      const idx = pathStepIndex(step);
      if (idx === null) return null;
      const next = getIndex(cur, idx);
      if (next === null) return null;
      cur = next;
    } else {
      return null;
    }
  }
  return cur;
}

// pathStepIndex parses a `#>` / `#>>` path step as an array index the way PostgreSQL does
// (`strtoint(step, 10)` in get_path_all / get_jsonb_path_all): optional leading C-locale whitespace,
// an optional sign, at least one digit, nothing trailing, and the value within i32. Anything else is
// null — a step that never matches an array element (PG's INT_MIN sentinel; '1 ' and an out-of-i32
// step miss).
export function pathStepIndex(step: string): bigint | null {
  const m = /^[ \t\n\v\f\r]*([+-]?[0-9]+)$/.exec(step);
  if (m === null) return null;
  const v = BigInt(m[1]!);
  if (v < -2147483648n || v > 2147483647n) return null;
  return v;
}

// nodeToText is the `->>` / `#>>` text rendering of an accessed node: a STRING node yields its raw
// content (unescaped); a JSON `null` node yields SQL NULL (null); every other node yields its
// canonical jsonb_out text.
export function nodeToText(node: JsonNode): string | null {
  if (node.kind === "null") return null;
  if (node.kind === "string") return node.value;
  return jsonbOut(node);
}

// ---------------------------------------------------------------------------------------------
// Verbatim `json` navigation (spec/design/json.md §4, json-sql-functions.md §1/§3). A `json` value is
// its validated input text; its accessors and SRFs return SUB-TEXT spans of that text exactly as
// written (whitespace, key order, duplicate keys kept), mirroring PostgreSQL's streaming get_worker /
// each_worker / elements_worker (jsonfuncs.c). The text is already well-formed (json_in validated
// it), so the scanners below only skip, never re-validate. Positions are UTF-16 code-unit offsets;
// every structural character is ASCII, so they slice the JS string exactly.
// ---------------------------------------------------------------------------------------------

// VerbatimStep is one step of a verbatim-json access path (PG's tpath[i] / ipath[i] pair): `key`
// matches an object member by its de-escaped name; `index` an array element (null never matches).
export type VerbatimStep = { key: string | null; index: bigint | null };

function isJsonWs(c: number): boolean {
  return c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d;
}

export function skipJsonWs(t: string, pos: number): number {
  while (pos < t.length && isJsonWs(t.charCodeAt(pos))) pos++;
  return pos;
}

// skipJsonString returns the end (exclusive) of the string token whose opening `"` is at pos.
function skipJsonString(t: string, pos: number): number {
  pos++;
  while (pos < t.length) {
    const c = t.charCodeAt(pos);
    if (c === 0x22 /* " */) return pos + 1;
    pos += c === 0x5c /* \ */ ? 2 : 1;
  }
  return pos;
}

// skipJsonValue returns the end (exclusive) of the well-formed value starting at pos (no leading
// whitespace).
function skipJsonValue(t: string, pos: number): number {
  const c = t.charCodeAt(pos);
  if (c === 0x22 /* " */) return skipJsonString(t, pos);
  if (c === 0x7b /* { */ || c === 0x5b /* [ */) {
    let depth = 0;
    let p = pos;
    while (p < t.length) {
      const d = t.charCodeAt(p);
      if (d === 0x22) {
        p = skipJsonString(t, p);
        continue;
      }
      if (d === 0x7b || d === 0x5b) depth++;
      else if (d === 0x7d /* } */ || d === 0x5d /* ] */) {
        depth--;
        if (depth === 0) return p + 1;
      }
      p++;
    }
    return p;
  }
  // A number / true / false / null: runs to the next delimiter.
  let p = pos;
  while (p < t.length) {
    const d = t.charCodeAt(p);
    if (isJsonWs(d) || d === 0x2c /* , */ || d === 0x5d || d === 0x7d) break;
    p++;
  }
  return p;
}

// decodeJsonString decodes the string token at pos (its opening `"`) to its content, reusing the
// parser's escape decoding. Returns [content, end].
function decodeJsonString(t: string, pos: number): [string, number] {
  const end = skipJsonString(t, pos);
  const s = new JsonParser(UTF8.encode(t.slice(pos, end)), false, true).decodeStringToken();
  return [s, end];
}

// forEachJsonMember visits the members of the object whose `{` is at pos: f(key, valueStart) must
// return the value's end. Returns the end of the object.
function forEachJsonMember(
  t: string,
  pos: number,
  f: (key: string, start: number) => number,
): number {
  let p = skipJsonWs(t, pos + 1);
  if (t.charCodeAt(p) === 0x7d /* } */) return p + 1;
  for (;;) {
    const [key, kend] = decodeJsonString(t, p);
    p = skipJsonWs(t, kend) + 1; // past ':'
    p = skipJsonWs(t, p);
    p = skipJsonWs(t, f(key, p));
    if (t.charCodeAt(p) === 0x2c /* , */) p = skipJsonWs(t, p + 1);
    else return p + 1; // past '}'
  }
}

// forEachJsonElement visits the elements of the array whose `[` is at pos: f(ordinal, valueStart)
// must return the element's end. Returns the end of the array.
function forEachJsonElement(
  t: string,
  pos: number,
  f: (ord: bigint, start: number) => number,
): number {
  let p = skipJsonWs(t, pos + 1);
  if (t.charCodeAt(p) === 0x5d /* ] */) return p + 1;
  let i = 0n;
  for (;;) {
    p = skipJsonWs(t, f(i, p));
    i++;
    if (t.charCodeAt(p) === 0x2c /* , */) p = skipJsonWs(t, p + 1);
    else return p + 1; // past ']'
  }
}

// verbatimGet is the verbatim `json` access `-> ->> #> #>>` with a NON-empty path (PG get_worker):
// the sub-text of the LAST value, in document order, whose path matches steps — an object step
// matches EVERY member of that name (duplicate keys included, so a later duplicate overrides an
// earlier match), an array step the element at its index. A negative index is resolved PG's way: on
// entering ANY array at that depth (matched or not), if the index is negative and in range it is
// rebased onto that array's length, and the rebased index then carries to every later array at the
// same depth (an observable PG quirk, pinned by the oracle). null → SQL NULL.
export function verbatimGet(text: string, steps: VerbatimStep[]): string | null {
  const n = steps.length;
  // The per-depth array index, rebased in place on a negative subscript.
  const index = steps.map((s) => s.index);
  let result: [number, number] | null = null;
  // walk walks the value at pos (nested in depth containers); pathOk = the path matched down to
  // here. Returns the value's end.
  const walk = (pos: number, depth: number, pathOk: boolean): number => {
    if (depth >= n) return skipJsonValue(text, pos);
    const c = text.charCodeAt(pos);
    if (c === 0x7b /* { */) {
      return forEachJsonMember(text, pos, (key, vstart) => {
        const matched = pathOk && steps[depth]!.key === key;
        const vend = walk(vstart, depth + 1, matched && depth + 1 < n);
        if (matched && depth + 1 === n) result = [vstart, vend];
        return vend;
      });
    }
    if (c === 0x5b /* [ */) {
      const i = index[depth]!;
      if (i !== null && i < 0n) {
        let count = 0n;
        forEachJsonElement(text, pos, (_, s) => {
          count++;
          return skipJsonValue(text, s);
        });
        if (-i <= count) index[depth] = i + count;
      }
      return forEachJsonElement(text, pos, (ord, vstart) => {
        const matched = pathOk && index[depth] === ord;
        const vend = walk(vstart, depth + 1, matched && depth + 1 < n);
        if (matched && depth + 1 === n) result = [vstart, vend];
        return vend;
      });
    }
    return skipJsonValue(text, pos);
  };
  walk(skipJsonWs(text, 0), 0, true);
  const r = result as [number, number] | null;
  return r === null ? null : text.slice(r[0], r[1]);
}

// verbatimWhole is the verbatim `json #> '{}'` / `#>> '{}'` (an EMPTY path) span — the whole
// document as PG's get_worker returns it: an object/array without its surrounding whitespace, but a
// SCALAR from the very start of the text (keeping any leading whitespace) to the end of its token.
export function verbatimWhole(text: string): string {
  const start = skipJsonWs(text, 0);
  const end = skipJsonValue(text, start);
  const c = text.charCodeAt(start);
  return c === 0x7b || c === 0x5b ? text.slice(start, end) : text.slice(0, end);
}

// verbatimToText is the `->>` / `#>>` / `_text` render of a verbatim sub-text: a JSON string → its
// de-escaped content, a JSON null → SQL NULL (null), anything else → the sub-text verbatim.
export function verbatimToText(sub: string): string | null {
  const start = skipJsonWs(sub, 0);
  const c = sub.charCodeAt(start);
  if (c === 0x22 /* " */) return decodeJsonString(sub, start)[0];
  if (c === 0x6e /* n */) return null;
  return sub;
}

// verbatimArrayElements is json_array_elements[_text](json) (PG elements_worker): the verbatim
// sub-text of each top-level array element, in order. A non-array → 22023 with PG's message. The
// _text form (deEscape) lexes with need_escapes, so a `\u0000` / unpaired surrogate raises — but an
// object root's error comes first (PG raises it at the `{`), while a scalar root is lexed before its
// own error (json.md §4.2).
export function verbatimArrayElements(text: string, fn: string, deEscape: boolean): string[] {
  const start = skipJsonWs(text, 0);
  const c = text.charCodeAt(start);
  if (c === 0x7b /* { */)
    throw engineError("invalid_parameter_value", `cannot call ${fn} on a non-array`);
  if (deEscape) checkJsonEscapes(text);
  if (c !== 0x5b /* [ */)
    throw engineError("invalid_parameter_value", `cannot call ${fn} on a scalar`);
  const out: string[] = [];
  forEachJsonElement(text, start, (_, s) => {
    const e = skipJsonValue(text, s);
    out.push(text.slice(s, e));
    return e;
  });
  return out;
}

// verbatimObjectMembers is json_each[_text](json) (PG each_worker): each top-level object member as
// its de-escaped key and verbatim value sub-text, in INPUT order with duplicate keys kept. A
// non-object → 22023 with PG's message. Both forms lex with need_escapes, so a `\u0000` / unpaired
// surrogate raises — after an array root's error (PG raises it at the `[`), before a scalar root's
// (json.md §4.2).
export function verbatimObjectMembers(text: string): { key: string; value: string }[] {
  const start = skipJsonWs(text, 0);
  const c = text.charCodeAt(start);
  if (c === 0x5b /* [ */)
    throw engineError("invalid_parameter_value", "cannot deconstruct an array as an object");
  checkJsonEscapes(text);
  if (c !== 0x7b /* { */)
    throw engineError("invalid_parameter_value", "cannot deconstruct a scalar");
  const out: { key: string; value: string }[] = [];
  forEachJsonMember(text, start, (key, s) => {
    const e = skipJsonValue(text, s);
    out.push({ key, value: text.slice(s, e) });
    return e;
  });
  return out;
}

// ---------------------------------------------------------------------------------------------
// Containment / existence operators (`@> <@ ? ?| ?&`, spec/design/json-sql-functions.md §1, J5).
// ---------------------------------------------------------------------------------------------

// nodesEqual is jsonb value equality — two canonical nodes are equal iff they compare equal under
// the total btree order (jsonNodeCmp == 0; the structural form IS the value, §5).
function nodesEqual(a: JsonNode, b: JsonNode): boolean {
  return jsonNodeCmp(a, b) === 0;
}

// isContainer reports whether a node is a container (object or array) vs a scalar
// (null/bool/number/string).
export function isContainer(n: JsonNode): boolean {
  return n.kind === "object" || n.kind === "array";
}

// contains is `a @> b` — does the jsonb document `a` deeply contain `b` (PostgreSQL's
// `JsonbDeepContains`, spec/design/json-sql-functions.md §1.2)? The top level admits one extra
// pairing — an array contains a bare scalar equal to one of its direct elements (`'["a",1]' @> '"a"'`)
// — and otherwise defers to deepContains, which demands the same kind at every level. Every other
// top-level pairing (object vs non-object, a scalar against an array) is false.
export function contains(a: JsonNode, b: JsonNode): boolean {
  if (a.kind === "array" && !isContainer(b)) {
    return a.elements.some((x) => nodesEqual(x, b));
  }
  return deepContains(a, b);
}

// deepContains is containment below the top level: the two nodes must be the SAME kind —
//   - object ⊇ object: every member of `b` has a member of `a` with the same key whose value
//     deep-contains it (so `'{"x":["a"]}' @> '{"x":"a"}'` is false — no bare-scalar-in-array here);
//   - array ⊇ array: every element of `b` is matched by some element of `a` (elementInArray);
//   - scalar = scalar: value equality.
function deepContains(a: JsonNode, b: JsonNode): boolean {
  if (a.kind === "object") {
    if (b.kind !== "object") return false;
    return b.members.every((mb) => {
      const va = getField(a, mb.key);
      return va !== null && deepContains(va, mb.value);
    });
  }
  if (a.kind === "array") {
    if (b.kind !== "array") return false;
    return b.elements.every((e) => elementInArray(a.elements, e));
  }
  if (isContainer(b)) return false;
  return nodesEqual(a, b);
}

// elementInArray reports whether `e` (an element of the right array) is matched by some element of
// the left array `arr`: a scalar element by an EQUAL direct element; an object/array element by a
// same-kind direct element that deep-contains it.
function elementInArray(arr: JsonNode[], e: JsonNode): boolean {
  if (isContainer(e)) return arr.some((x) => x.kind === e.kind && deepContains(x, e));
  return arr.some((x) => nodesEqual(x, e));
}

// hasKey is `jsonb ? text` — does the document have this top-level key? An object: the key is
// present; an array: the key is a string element; a string scalar: it equals the key; otherwise
// false (PG semantics, oracle-pinned).
export function hasKey(node: JsonNode, key: string): boolean {
  switch (node.kind) {
    case "object":
      return node.members.some((m) => m.key === key);
    case "array":
      return node.elements.some((e) => e.kind === "string" && e.value === key);
    case "string":
      return node.value === key;
    default:
      return false;
  }
}

// ---------------------------------------------------------------------------------------------
// Mutation operators (`|| - #-`, spec/design/json-sql-functions.md §1, J6).
// ---------------------------------------------------------------------------------------------

// cannotDelete builds the 22023 (invalid_parameter_value) error for an illegal delete target.
function cannotDelete(msg: string): EngineError {
  return engineError("invalid_parameter_value", msg);
}

// concat is `a || b` — concatenate / shallow-merge (PG): two objects merge with the RIGHT side
// winning on a key conflict (result re-canonicalized); otherwise each operand is treated as an array
// (an array stays, a non-array becomes a one-element array) and the two are concatenated.
export function concat(a: JsonNode, b: JsonNode): JsonNode {
  if (a.kind === "object" && b.kind === "object") {
    const out: JsonMember[] = a.members.map((m) => ({ key: m.key, value: m.value }));
    for (const m of b.members) {
      let found = false;
      for (let i = 0; i < out.length; i++) {
        if (out[i]!.key === m.key) {
          out[i]!.value = m.value;
          found = true;
          break;
        }
      }
      if (!found) out.push({ key: m.key, value: m.value });
    }
    // Insertion sort by canonical key order (small objects; byte-identical across cores).
    for (let i = 1; i < out.length; i++) {
      for (let j = i; j > 0 && keyCmp(out[j]!.key, out[j - 1]!.key) < 0; j--) {
        const tmp = out[j]!;
        out[j] = out[j - 1]!;
        out[j - 1] = tmp;
      }
    }
    return { kind: "object", members: out };
  }
  const elems = toArrayElems(a);
  elems.push(...toArrayElems(b));
  return { kind: "array", elements: elems };
}

// toArrayElems treats a node as an array for `||`: an array contributes its elements, any other node
// becomes a single one-element list.
function toArrayElems(n: JsonNode): JsonNode[] {
  if (n.kind === "array") return n.elements.slice();
  return [n];
}

// deleteKey is `jsonb - text` — delete a key from an object, or delete every matching string element
// from an array; a scalar is `22023` ("cannot delete from scalar").
export function deleteKey(node: JsonNode, key: string): JsonNode {
  switch (node.kind) {
    case "object":
      return { kind: "object", members: node.members.filter((m) => m.key !== key) };
    case "array":
      return {
        kind: "array",
        elements: node.elements.filter((e) => !(e.kind === "string" && e.value === key)),
      };
    default:
      throw cannotDelete("cannot delete from scalar");
  }
}

// deleteIndex is `jsonb - int` — delete the array element at an index (negative from the end; out of
// range is a no-op). An object is `22023` ("cannot delete from object using integer index"); a scalar
// is `22023` ("cannot delete from scalar").
export function deleteIndex(node: JsonNode, idx: bigint): JsonNode {
  switch (node.kind) {
    case "array": {
      const len = BigInt(node.elements.length);
      const i = idx < 0n ? len + idx : idx;
      if (i < 0n || i >= len) return node;
      const out = node.elements.slice();
      out.splice(Number(i), 1);
      return { kind: "array", elements: out };
    }
    case "object":
      throw cannotDelete("cannot delete from object using integer index");
    default:
      throw cannotDelete("cannot delete from scalar");
  }
}

// rootCount is the element count of a container root (`JB_ROOT_COUNT`); a scalar counts as one.
function rootCount(node: JsonNode): number {
  if (node.kind === "object") return node.members.length;
  if (node.kind === "array") return node.elements.length;
  return 1;
}

// deleteKeys is `jsonb - text[]` (PG `jsonb_delete_array`) — delete every key (object) / matching
// string element (array) named by a non-NULL element of `keys`; a NULL element is skipped. A scalar
// root is `22023` ("cannot delete from scalar") even for empty `keys`; an empty container is returned
// unchanged.
export function deleteKeys(node: JsonNode, keys: (string | null)[]): JsonNode {
  if (!isContainer(node)) throw cannotDelete("cannot delete from scalar");
  let cur = node;
  for (const k of keys) {
    if (k !== null) cur = deleteKey(cur, k);
  }
  return cur;
}

// badNullValueTreatment is jsonb_set_lax's 22023 for a NULL or unrecognized null_value_treatment
// (PostgreSQL's exact text).
export function badNullValueTreatment(): EngineError {
  return engineError(
    "invalid_parameter_value",
    'null_value_treatment must be "delete_key", "return_target", "use_json_null", or "raise_exception"',
  );
}

// nullValueRaised is jsonb_set_lax's 22004 for a SQL NULL value under null_value_treatment =>
// 'raise_exception', with PostgreSQL's Detail and Hint (error-fields.md §9.2, §11.4).
export function nullValueRaised(): EngineError {
  return engineError("null_value_not_allowed", "JSON value must not be null")
    .withDetail('Exception was raised because null_value_treatment is "raise_exception".')
    .withHint(
      "To avoid, either change the null_value_treatment argument or ensure that an SQL NULL is not passed.",
    );
}

// PathOp is the walk a path mutation performs — PostgreSQL's setPath op_type bits, restricted to the
// SQL functions (the subscript-assignment FILL_GAPS / CONSISTENT_POSITION bits never arise here):
// replace = jsonb_set without create_if_missing, create = with it, insertBefore / insertAfter =
// jsonb_insert, delete = `#-` / jsonb_set_lax 'delete_key'.
type PathOp = "replace" | "create" | "insertBefore" | "insertAfter" | "delete";

// addsMissing is JB_PATH_CREATE_OR_INSERT: whether a missing final key / index is added.
function addsMissing(op: PathOp): boolean {
  return op === "create" || op === "insertBefore" || op === "insertAfter";
}

// deletePath is `jsonb #- text[]` (PG `jsonb_delete_path`) — delete the element at a path. A scalar
// root is `22023` ("cannot delete path in scalar"), even for an empty path; an empty container or an
// empty path returns the target unchanged; otherwise the setPathWalk rules apply (a NULL path element
// reached → `22004`, a non-integer step into an array → `22P02`, a missing / out-of-range / scalar
// step → no-op).
export function deletePath(node: JsonNode, path: (string | null)[]): JsonNode {
  if (!isContainer(node)) throw cannotDelete("cannot delete path in scalar");
  if (rootCount(node) === 0 || path.length === 0) return node;
  return setPathWalk(node, path, 0, { kind: "null" }, "delete");
}

// PathSetMode selects whether a path mutation REPLACES at the final step (`jsonb_set`) or INSERTS a
// new element (`jsonb_insert`). For Insert, the flag is `insert_after` (place after the array index,
// not before); for Set, the flag is `create_if_missing` (add a missing final key / out-of-range
// index).
export type PathSetMode = "set" | "insert";

// setPath is `jsonb_set(target, path, value[, create_if_missing])` (json-sql-functions.md §2, PG
// `jsonb_set`): set the value at `path` (a text[] of object keys / array indices). A scalar root is
// `22023` ("cannot set path in scalar"), even for an empty path; an empty container without `create`,
// or an empty path, returns the target unchanged. At the final step an existing element is REPLACED
// and a missing one is added only when `create` (an out-of-range index appends; one before the start
// prepends). See setPathWalk for the per-step rules.
export function setPath(
  node: JsonNode,
  path: (string | null)[],
  value: JsonNode,
  create: boolean,
): JsonNode {
  if (!isContainer(node)) throw cannotDelete("cannot set path in scalar");
  if ((rootCount(node) === 0 && !create) || path.length === 0) return node;
  return setPathWalk(node, path, 0, value, create ? "create" : "replace");
}

// insertPath is `jsonb_insert(target, path, value[, insert_after])` (json-sql-functions.md §2, PG
// `jsonb_insert`): like setPath but the final step INSERTS — an existing object key is `22023`
// ("cannot replace existing key"); an array index inserts before it (or after, when `insert_after`).
// A scalar root is `22023` ("cannot set path in scalar"); an empty path returns the target unchanged
// (an empty container does NOT short-circuit).
export function insertPath(
  node: JsonNode,
  path: (string | null)[],
  value: JsonNode,
  insertAfter: boolean,
): JsonNode {
  if (!isContainer(node)) throw cannotDelete("cannot set path in scalar");
  if (path.length === 0) return node;
  return setPathWalk(node, path, 0, value, insertAfter ? "insertAfter" : "insertBefore");
}

// pathStepInt32 is PostgreSQL's `strtoint(step, &end, 10)` acceptance for an array path step:
// optional leading C whitespace, an optional sign, then one or more ASCII digits to the end, within
// int32. null for anything else (no digits, trailing characters, or out of int32 range).
function pathStepInt32(step: string): number | null {
  const m = /^[ \t\n\v\f\r]*([+-]?)([0-9]+)$/.exec(step);
  if (m === null) return null;
  let mag = 0;
  for (const c of m[2]!) {
    mag = mag * 10 + (c.charCodeAt(0) - 48);
    if (mag > 2 ** 31) return null; // beyond every int32 magnitude
  }
  const v = m[1] === "-" ? -mag : mag;
  if (v < -(2 ** 31) || v > 2 ** 31 - 1) return null;
  return v === 0 ? 0 : v; // normalize -0
}

// setPathWalk is the recursive step of a path mutation (PG setPath / setPathObject / setPathArray), at
// path position `level` (< path.length). A NULL step reached is `22004` ("path element at position N
// is null", 1-based) — checked before the node is inspected, so a NULL step under a scalar still
// raises, while one past a missing key / out-of-range index is never reached. A scalar node below the
// root is returned unchanged. Object: the key matching the step is replaced / deleted at the final
// step (an insert op on an existing key is `22023` "cannot replace existing key") or descended into; a
// missing final key is added by the adding ops. Array: the step must be an int32 (else `22P02` "path
// element at position N is not an integer"); a negative index counts from the end, one before the
// start becomes a prepend for the adding ops, one past the end clamps to the length (an append); a
// non-final missing index is a no-op.
function setPathWalk(
  node: JsonNode,
  path: (string | null)[],
  level: number,
  value: JsonNode,
  op: PathOp,
): JsonNode {
  const step = path[level]!;
  if (step === null) {
    throw engineError("null_value_not_allowed", `path element at position ${level + 1} is null`);
  }
  const isFinal = level + 1 === path.length;
  switch (node.kind) {
    case "object": {
      let out: JsonMember[] = [];
      let done = false;
      for (const mem of node.members) {
        if (!done && mem.key === step) {
          done = true;
          if (isFinal) {
            if (op === "insertBefore" || op === "insertAfter") {
              throw cannotDelete("cannot replace existing key").withHint(
                "Try using the function jsonb_set to replace key value.",
              );
            }
            if (op !== "delete") out.push({ key: mem.key, value });
          } else {
            out.push({ key: mem.key, value: setPathWalk(mem.value, path, level + 1, value, op) });
          }
        } else {
          out.push(mem);
        }
      }
      if (!done && isFinal && addsMissing(op)) {
        // A missing final key is added, sorted into canonical place.
        out.push({ key: step, value });
        out = canonicalizeObject(out);
      }
      return { kind: "object", members: out };
    }
    case "array": {
      const parsed = pathStepInt32(step);
      if (parsed === null) {
        throw engineError(
          "invalid_text_representation",
          `path element at position ${level + 1} is not an integer: "${step}"`,
        );
      }
      const nelems = node.elements.length;
      // before is PG's INT_MIN sentinel: a negative index before the start (matches nothing; an
      // adding op prepends).
      let idx = parsed;
      let before = false;
      if (parsed < 0) {
        if (-parsed > nelems) before = true;
        else idx = nelems + parsed;
      }
      if (!before && idx > nelems) idx = nelems;
      const out: JsonNode[] = [];
      let done = false;
      if ((before || nelems === 0) && isFinal && addsMissing(op)) {
        out.push(value);
        done = true;
      }
      for (let i = 0; i < nelems; i++) {
        const el = node.elements[i]!;
        if (!before && idx === i) {
          done = true;
          if (isFinal) {
            if (op === "insertBefore" || op === "create") out.push(value);
            if (op === "insertBefore" || op === "insertAfter") out.push(el);
            if (op === "insertAfter" || op === "replace") out.push(value);
          } else {
            out.push(setPathWalk(el, path, level + 1, value, op));
          }
        } else {
          out.push(el);
        }
      }
      if (!done && isFinal && addsMissing(op)) out.push(value);
      return { kind: "array", elements: out };
    }
    default:
      // A scalar below the root: the path cannot continue, so the value stays (PG).
      return node;
  }
}

// ---------------------------------------------------------------------------------------------
// Processing / introspection functions (B1, spec/design/json-sql-functions.md §2).
// ---------------------------------------------------------------------------------------------

// typeofName is `json[b]_typeof` — the JSON type name of a node (PG): `object`/`array`/`string`/
// `number`/`boolean`/`null`.
export function typeofName(node: JsonNode): string {
  switch (node.kind) {
    case "null":
      return "null";
    case "bool":
      return "boolean";
    case "number":
      return "number";
    case "string":
      return "string";
    case "array":
      return "array";
    case "object":
      return "object";
  }
}

// arrayLength is `json[b]_array_length` — the element count of an array node; a non-array is `22023`.
export function arrayLength(node: JsonNode): bigint {
  if (node.kind !== "array") {
    throw engineError("invalid_parameter_value", "cannot get array length of a scalar");
  }
  return BigInt(node.elements.length);
}

// stripNulls is `json[b]_strip_nulls` — recursively remove object members whose value is JSON `null`
// (array nulls are kept, PG). Objects re-canonicalize (the surviving members stay in canonical order;
// the input is already canonical for jsonb, and for json the on-demand parse order is kept).
export function stripNulls(node: JsonNode): JsonNode {
  switch (node.kind) {
    case "object": {
      const members: JsonMember[] = [];
      for (const m of node.members) {
        if (m.value.kind === "null") continue;
        members.push({ key: m.key, value: stripNulls(m.value) });
      }
      return { kind: "object", members };
    }
    case "array":
      return { kind: "array", elements: node.elements.map(stripNulls) };
    default:
      return node;
  }
}

// pretty is `jsonb_pretty` — an indented multi-line render (PG: 4-space indent, one space after `:`).
// A container ALWAYS multi-lines (even an empty one: `{` newline, then the close at the container's
// own indent → `{\n}` / `{\n    }`); scalars render inline.
export function pretty(node: JsonNode): string {
  const parts: string[] = [];
  writePretty(node, 0, parts);
  return parts.join("");
}

// prettySize is the exact UTF-8 byte length of pretty's rendering, computed without building it: the
// jsonb_pretty amplifier sizes its output before allocating (spec/design/cost.md §8.1). Mirrors
// writePretty: brackets, a newline plus four spaces per level before each member and the close,
// commas, and ": " plus the escaped key per object member. Each scalar and key is rendered on its own
// to measure it; that scratch is bounded by the input.
export function prettySize(node: JsonNode): bigint {
  return BigInt(prettySizeAt(node, 0));
}

function renderedLength(write: (out: string[]) => void): number {
  const out: string[] = [];
  write(out);
  let n = 0;
  for (const part of out) n += utf8Length(part);
  return n;
}

function prettySizeAt(node: JsonNode, indent: number): number {
  // The open bracket, then the close on its own line at this container's indent.
  const shell = 1 + 1 + 4 * indent + 1;
  // Before each member: a comma after the first, then a newline and the member's indent.
  const lead = (i: number): number => (i > 0 ? 1 : 0) + 1 + 4 * (indent + 1);
  switch (node.kind) {
    case "object": {
      let size = shell;
      node.members.forEach((m, i) => {
        size +=
          lead(i) +
          renderedLength((out) => writeJsonString(m.key, out)) +
          2 +
          prettySizeAt(m.value, indent + 1);
      });
      return size;
    }
    case "array": {
      let size = shell;
      node.elements.forEach((e, i) => {
        size += lead(i) + prettySizeAt(e, indent + 1);
      });
      return size;
    }
    default:
      return renderedLength((out) => writeNode(node, out));
  }
}

function writePretty(node: JsonNode, indent: number, out: string[]): void {
  switch (node.kind) {
    case "object":
      out.push("{");
      for (let i = 0; i < node.members.length; i++) {
        if (i > 0) out.push(",");
        out.push("\n");
        pushIndent(indent + 1, out);
        writeJsonString(node.members[i]!.key, out);
        out.push(": ");
        writePretty(node.members[i]!.value, indent + 1, out);
      }
      out.push("\n");
      pushIndent(indent, out);
      out.push("}");
      break;
    case "array":
      out.push("[");
      for (let i = 0; i < node.elements.length; i++) {
        if (i > 0) out.push(",");
        out.push("\n");
        pushIndent(indent + 1, out);
        writePretty(node.elements[i]!, indent + 1, out);
      }
      out.push("\n");
      pushIndent(indent, out);
      out.push("]");
      break;
    default:
      writeNode(node, out);
      break;
  }
}

function pushIndent(level: number, out: string[]): void {
  for (let i = 0; i < level; i++) out.push("    ");
}
