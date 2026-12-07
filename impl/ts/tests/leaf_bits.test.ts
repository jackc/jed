// The bit region (format v72, spec/fileformat/format.md "Leaf node" kind 7; src/leaf_bits.ts): its
// bytes at the encoder's edge cases, its size, and the parse's refusals. The integrity fixtures and
// goldens pin the same bytes across cores; this pins the edges directly.
import assert from "node:assert/strict";
import { test } from "node:test";
import type { ColType } from "../src/catalog.ts";
import { leafShape, parseLeafView } from "../src/format.ts";
import { LEAF_FLAG_FIXED_KEY } from "../src/leaf_compact.ts";
import { bitAt, bitsRegion, bitsRegionError, bitsSaving, REGION_BITS } from "../src/leaf_bits.ts";
import { leafOverhead } from "../src/pmap.ts";

// plainBool is the plain form of a bool column's values (null = NULL): kind 0, the null bitmap, one
// slot per value (a NULL's zero).
function plainBool(vals: (boolean | null)[]): Uint8Array {
  const n = vals.length;
  const nb = Math.ceil(n / 8);
  const out = new Uint8Array(1 + nb + n);
  vals.forEach((v, i) => {
    if (v === null) out[1 + (i >> 3)]! |= 0x80 >> (i % 8);
    else if (v) out[1 + nb + i] = 1;
  });
  return out;
}

const TEN = [true, false, true, null, false, true, true, true, null, true];
const BOOL: ColType = { kind: "scalar", scalar: "boolean" };

test("bit region bytes: kind 7 from two records, the saving N − ⌈N/8⌉", () => {
  assert.equal(bitsSaving(0), 0);
  assert.equal(bitsSaving(1), 0);
  assert.equal(bitsSaving(2), 1);
  assert.deepEqual([...bitsRegion(2, plainBool([true, null]))], [REGION_BITS, 0x40, 0x80]);
  const got = bitsRegion(10, plainBool(TEN));
  assert.deepEqual([...got], [REGION_BITS, 0x10, 0x80, 0xa7, 0x40]);
  assert.equal(plainBool(TEN).length - got.length, bitsSaving(10));
  const cols: ColType[] = [{ kind: "scalar", scalar: "i32", keyAt: 1 }, BOOL, BOOL];
  const shape = leafShape(cols, 4);
  assert.equal(shape.bits, 2);
  assert.equal(
    leafOverhead(10, { ...shape, bits: 0 }) - leafOverhead(10, shape),
    2 * bitsSaving(10),
  );
  // Not a stored bool column: an elided key, another class, an array of booleans.
  assert.equal(leafShape([{ kind: "scalar", scalar: "boolean", keyAt: 1 }], 1).bits, 0);
  assert.equal(leafShape([{ kind: "scalar", scalar: "i16" }]).bits, 0);
  assert.equal(leafShape([{ kind: "array", elem: BOOL }]).bits, 0);
});

test("bit region parse: read in place; NULL value bit, padding bit, extent refused", () => {
  const region = bitsRegion(10, plainBool(TEN));
  assert.equal(bitsRegionError(region, 1, region.length, 10), null);
  TEN.forEach((v, i) => {
    if (v !== null) assert.equal(bitAt(region, 3, i), v ? 1 : 0, `row ${i}`);
  });
  const padding = region.slice();
  padding[4]! |= 0x20;
  assert.notEqual(bitsRegionError(padding, 1, padding.length, 10), null);
  const nullBit = region.slice();
  nullBit[3]! |= 0x10;
  assert.notEqual(bitsRegionError(nullBit, 1, nullBit.length, 10), null);
  assert.notEqual(bitsRegionError(region, 1, region.length - 1, 10), null);

  // A whole leaf (flags fixed_key, a 1-byte key length, the keys, the column directory, the region)
  // parses with a bool column; kind 7 on any other column is refused.
  const n = TEN.length;
  const payload: number[] = [LEAF_FLAG_FIXED_KEY, 0, 1];
  for (let i = 0; i < n; i++) payload.push(i);
  const start = payload.length + 4;
  const end = start + region.length;
  payload.push(start >> 8, start & 0xff, end >> 8, end & 0xff, ...region);
  const bytes = new Uint8Array(payload);
  parseLeafView(bytes, n, [BOOL]);
  assert.throws(() => parseLeafView(bytes, n, [{ kind: "scalar", scalar: "i16" }]), /invalid/);
  const bad = bytes.slice();
  bad[start + 3]! |= 0x10; // a NULL's value bit
  assert.throws(() => parseLeafView(bad, n, [BOOL]), /NULL's value bit/);
});
