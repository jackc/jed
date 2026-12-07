// Format v72 (spec/fileformat/format.md "Leaf node", spec/design/layout-classes.md §13.7 7e): the bit
// region. A stored column of class bool — boolean, every bool-class host type, a domain over either —
// takes region kind 7 when that is smaller than the plain region:
//
//   kind byte 7 | null bitmap ⌈N/8⌉ | value bitmap ⌈N/8⌉
//
// Both bitmaps are MSB-first: record i's bit is 0x80 >> (i mod 8) of byte i / 8. A set value bit is
// true; a NULL's value bit is zero, as are the last byte's padding bits (anything else is XX001). The
// plain region spends ⌈N/8⌉ + N bytes after the kind byte, this one 2·⌈N/8⌉, so
//
//   saving = N − ⌈N/8⌉        when positive, else 0
//
// which depends on N alone: every bool region of two or more records is kind 7, and the saving is part
// of leafOverhead (the shape counts the columns). A reader decodes a bit where it read the one-byte
// slot (format.ts paxFixedSpan); nothing is rebuilt.
//
// Pure byte rules with no dependency on the value codec (like leaf_compact.ts), so the B+tree's size
// arithmetic (pmap.ts) imports them without a cycle.

// REGION_BITS is the region kind byte of a bool column stored as bits.
export const REGION_BITS = 7;

// BIT_BODIES holds the two one-byte bool bodies, false then true: a bit region's value i is the span
// [bit, bit + 1) of it, so a reader that takes a slot's span needs no buffer of its own.
export const BIT_BODIES: Uint8Array = new Uint8Array([0, 1]);

// bitsSaving is the bytes a bool column of n records saves as a bit region: n − ⌈n/8⌉, 0 below two
// records.
export function bitsSaving(n: number): number {
  const s = n - ((n + 7) >> 3);
  return s > 0 ? s : 0;
}

// bitsRegion writes the kind 7 region of n values from the plain form (kind byte, null bitmap, n
// one-byte slots, a NULL's zero): the null bitmap as it is, then a bit per present nonzero slot.
export function bitsRegion(n: number, plain: Uint8Array): Uint8Array {
  const nb = (n + 7) >> 3;
  const out = new Uint8Array(1 + 2 * nb);
  out[0] = REGION_BITS;
  out.set(plain.subarray(1, 1 + nb), 1);
  const slots = 1 + nb;
  const bits = 1 + nb;
  for (let i = 0; i < n; i++) {
    if (plain[slots + i] !== 0 && (plain[1 + (i >> 3)]! & (0x80 >> (i & 7))) === 0) {
      out[bits + (i >> 3)]! |= 0x80 >> (i & 7);
    }
  }
  return out;
}

// bitsRegionError validates a kind 7 region of n records whose bytes after the kind byte are
// payload[p, end): the reason it is malformed, or null when it is well formed.
export function bitsRegionError(
  payload: Uint8Array,
  p: number,
  end: number,
  n: number,
): string | null {
  const nb = (n + 7) >> 3;
  if (end - p !== 2 * nb) return "PAX leaf bit region extent mismatch";
  const bits = p + nb;
  for (let j = 0; j < nb; j++) {
    if ((payload[bits + j]! & payload[p + j]!) !== 0) {
      return "PAX leaf bit region sets a NULL's value bit";
    }
  }
  const r = n & 7;
  if (r !== 0 && (payload[bits + nb - 1]! & (0xff >> r)) !== 0) {
    return "PAX leaf bit region sets a padding bit";
  }
  return null;
}

// bitAt is value i of a bit region whose value bitmap starts at payload offset bits: 1 for true, 0
// for false.
export function bitAt(payload: Uint8Array, bits: number, i: number): number {
  return (payload[bits + (i >> 3)]! >> (7 - (i & 7))) & 1;
}
