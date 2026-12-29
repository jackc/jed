// isPgSpace reports whether c is PostgreSQL's isspace in the C locale — space, tab, LF, VT, FF, CR —
// the whitespace pg_strtoint* and numeric_in skip around a number.
export function isPgSpace(c: string | undefined): boolean {
  return c === " " || c === "\t" || c === "\n" || c === "\v" || c === "\f" || c === "\r";
}

// radixPrefix is the radix a 0x/0o/0b prefix at s[p..] names (16 / 8 / 2), or 10 when none does.
export function radixPrefix(s: string, p: number): number {
  if (s[p] !== "0") return 10;
  const c = s[p + 1];
  if (c === "x" || c === "X") return 16;
  if (c === "o" || c === "O") return 8;
  if (c === "b" || c === "B") return 2;
  return 10;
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
