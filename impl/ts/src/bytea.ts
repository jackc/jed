// bytea's input and output (spec/design/types.md §13): byteain's hex and escape forms and byteaout's
// lowercase hex — the preloaded bytea type's input and output (layout-classes.md §13.7,
// host_type.ts BYTEA_HOST). Pure functions with no engine dependency, so the type entry can name them.

import { engineError } from "./errors.ts";

const HEX_INPUT_ENCODER = new TextEncoder();
const HEX_ERROR_DECODER = new TextDecoder();
const BYTE_ENCODER = new TextEncoder();

const HEX_DIGITS = "0123456789abcdef";

// renderByteaHex renders raw bytes as PostgreSQL's hex output form: a `\x` prefix followed
// by the LOWERCASE hex of each byte. The empty value renders as the bare prefix `\x`. The
// spelling must be byte-identical across cores (CLAUDE.md §8).
export function renderByteaHex(bytes: Uint8Array): string {
  let s = "\\x";
  for (let i = 0; i < bytes.length; i++) {
    const byte = bytes[i]!;
    s += HEX_DIGITS[byte >> 4]! + HEX_DIGITS[byte & 0xf]!;
  }
  return s;
}

// parseByteaHex decodes a bytea literal from its hex input form (spec/design/types.md §13):
// a `\x` prefix followed by hexadecimal digit pairs (case-insensitive), each pair one byte, with
// whitespace allowed between pairs (decodeHexPairs, over the string's UTF-8 bytes); `\x` alone is
// the empty byte string. The inverse of renderByteaHex, so a value round-trips. Returns the bytes
// on success, or { error } carrying PostgreSQL's message (the caller raises it as a 22P02).
// decodeByteaLiteral routes here only a string that begins with `\x`; any other string is the
// traditional escape input form, decoded by decode(s, 'escape')'s kernel instead.
export function parseByteaHex(s: string): { bytes: Uint8Array } | { error: string } {
  if (s.length < 2 || s[0] !== "\\" || s[1] !== "x") {
    return { error: "bytea hex input must begin with \\x" };
  }
  return decodeHexPairs(HEX_INPUT_ENCODER.encode(s.slice(2)));
}

// decodeHexPairs is PostgreSQL's hex_decode_safe (encode.c), shared by bytea hex input and
// decode(s, 'hex'): hexadecimal digit pairs (case-insensitive), each pair one byte. A space, tab,
// newline, or carriage return is skipped *between* pairs only — inside a pair it is an invalid
// digit. The scan is left to right, so the first failure wins: a non-hex byte is `invalid
// hexadecimal digit: "<c>"` (the whole UTF-8 character starting there, as pg_mblen_range takes it),
// and a final lone digit is `invalid hexadecimal data: odd number of digits`. Returns the bytes, or
// { error } carrying PostgreSQL's message; each caller picks the SQLSTATE.
export function decodeHexPairs(bytes: Uint8Array): { bytes: Uint8Array } | { error: string } {
  const out = new Uint8Array(bytes.length >> 1);
  let j = 0;
  let i = 0;
  while (i < bytes.length) {
    const c = bytes[i]!;
    if (c === 32 || c === 10 || c === 9 || c === 13) {
      i++; // ' ' '\n' '\t' '\r'
      continue;
    }
    const hi = hexVal(c);
    if (hi < 0) return { error: invalidHexDigit(bytes, i) };
    i++;
    if (i >= bytes.length) return { error: "invalid hexadecimal data: odd number of digits" };
    const lo = hexVal(bytes[i]!);
    if (lo < 0) return { error: invalidHexDigit(bytes, i) };
    i++;
    out[j++] = (hi << 4) | lo;
  }
  return { bytes: filledPrefix(out, j) };
}

// filledPrefix is the first n bytes a decoder wrote into out, sized for its longest possible output:
// out itself when it is full, else a copy, so the result never holds the unused tail.
export function filledPrefix(out: Uint8Array, n: number): Uint8Array {
  return n === out.length ? out : out.slice(0, n);
}

// invalidHexDigit is PostgreSQL's `invalid hexadecimal digit: "<c>"` message for the character
// starting at bytes[i]: its UTF-8 sequence length by lead byte (pg_utf_mblen), clamped to the
// input's end (pg_mblen_range).
function invalidHexDigit(bytes: Uint8Array, i: number): string {
  const lead = bytes[i]!;
  let n = 1;
  if ((lead & 0xe0) === 0xc0) n = 2;
  else if ((lead & 0xf0) === 0xe0) n = 3;
  else if ((lead & 0xf8) === 0xf0) n = 4;
  const end = Math.min(i + n, bytes.length);
  return `invalid hexadecimal digit: "${HEX_ERROR_DECODER.decode(bytes.subarray(i, end))}"`;
}

// hexVal returns one hex digit's value (0–15) from its char code, or -1 if not [0-9a-fA-F].
export function hexVal(c: number): number {
  if (c >= 48 && c <= 57) return c - 48; // 0-9
  if (c >= 97 && c <= 102) return c - 97 + 10; // a-f
  if (c >= 65 && c <= 70) return c - 65 + 10; // A-F
  return -1;
}

// decodeEscape: \\ → backslash, \nnn (exactly 3 octal digits ≤ 255) → that byte, any other byte →
// itself. A lone/short backslash or an octal > 255 traps 22P02.
export function decodeEscape(bytes: Uint8Array): Uint8Array {
  const bad = () =>
    engineError("invalid_text_representation", "invalid input syntax for type bytea");
  const oct = (c: number): number | null => (c >= 48 && c <= 55 ? c - 48 : null);
  const out = new Uint8Array(bytes.length);
  let j = 0;
  let i = 0;
  while (i < bytes.length) {
    if (bytes[i] !== 0x5c) {
      out[j++] = bytes[i]!;
      i++;
      continue;
    }
    if (i + 1 < bytes.length && bytes[i + 1] === 0x5c) {
      out[j++] = 0x5c;
      i += 2;
    } else if (i + 3 < bytes.length) {
      const a = oct(bytes[i + 1]!);
      const b = oct(bytes[i + 2]!);
      const c = oct(bytes[i + 3]!);
      if (a === null || b === null || c === null) throw bad();
      const v = a * 64 + b * 8 + c;
      if (v > 255) throw bad();
      out[j++] = v;
      i += 4;
    } else {
      throw bad();
    }
  }
  return filledPrefix(out, j);
}

// decodeByteaLiteral decodes a text value as a bytea value — PostgreSQL's byteain (types.md §13).
// A string that begins with `\x` is the hex input form (parseByteaHex, PostgreSQL's hex_decode_safe:
// whitespace between digit pairs is skipped; malformed hex is a 22P02 with PostgreSQL's message —
// PostgreSQL's code is 22023); any other string is the traditional escape form, decoded exactly as
// decode(s, 'escape') over its UTF-8 bytes (decodeEscape: `\\` is one backslash, `\nnn` with three
// octal digits ≤ `\377` is one byte, every other byte is itself, and any other backslash is 22P02).
// Used by a string literal adapting to a bytea context (types.md §6), where the trap is
// deterministic and fires at resolve time before any scan, and by the per-row text → bytea cast.
export function decodeByteaLiteral(str: string): Uint8Array {
  if (!str.startsWith("\\x")) return decodeEscape(BYTE_ENCODER.encode(str));
  const r = parseByteaHex(str);
  if ("error" in r) {
    throw engineError("invalid_text_representation", r.error);
  }
  return r.bytes;
}
