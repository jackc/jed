// Kind 4 bytes, including the padding and the choice to return to plain
// storage, are invisible to SQL. Check both writers against a bit at a time.
import assert from "node:assert/strict";
import { test } from "node:test";
import type { ColType } from "../src/catalog.ts";
import { compactPackedArrays, encodeLeafPax, parseLeafView, Sealer } from "../src/format.ts";
import { getBits } from "../src/leaf_compact.ts";
import { arrayValue, intValue, nullValue } from "../src/value.ts";

type Bodies = (bigint[] | null)[];

function expected(rows: Bodies, w: number): Uint8Array | null {
  const elems = rows.flatMap((row) => row ?? []);
  let min = elems[0] ?? 0n;
  let max = min;
  for (const x of elems) {
    if (x < min) min = x;
    if (x > max) max = x;
  }
  const bits = min === max ? 0 : (max - min).toString(2).length;
  const start = 1 + rows.length + w + 1;
  const out = new Uint8Array(start + Math.ceil((elems.length * bits) / 8));
  out[0] = 4;
  let plain = 1 + 2 * rows.length;
  for (const [i, row] of rows.entries()) {
    out[i + 1] = row?.length ?? 255;
    if (row) plain += row.length === 0 ? 3 : 11 + w * row.length;
  }
  if (out.length >= plain) return null;
  for (let i = 0; i < w; i++) out[start - 2 - i] = Number((min >> BigInt(i * 8)) & 255n);
  out[start - 1] = bits;
  let bit = start * 8;
  for (const x of elems) {
    for (let j = bits - 1; j >= 0; j--, bit++) {
      if (((x - min) >> BigInt(j)) & 1n) out[bit >> 3] |= 0x80 >> (bit & 7);
    }
  }
  return out;
}

test("packed array encoding and deletion preserve canonical bytes at every width", () => {
  for (const [scalar, w] of [
    ["i16", 2],
    ["i32", 4],
    ["i64", 8],
  ] as const) {
    const cols: ColType[] = [{ kind: "array", elem: { kind: "scalar", scalar } }];
    const bias = 1n << BigInt(w * 8 - 1);
    for (let bits = 0; bits <= 8 * w; bits++) {
      // Carry across the low word for eight-byte bodies, even at small widths.
      const base = bits === 8 * w ? 0n : w === 8 ? 0xffff_fffdn : 7n;
      const mask = (1n << BigInt(bits)) - 1n;
      const mid = base + mask / 2n;
      const rows: Bodies = [
        [base],
        [mid, mid, mid],
        null,
        [],
        [base + mask],
        [mid, base + mask / 3n],
        Array.from({ length: 17 }, (_, i) => base + ((BigInt(i) * 0xabcdeffffn) & mask)),
        ...Array<null>(10).fill(null),
      ];
      const payload = encodeLeafPax(
        cols,
        1,
        rows.map((_, i) => Uint8Array.of(i)),
        rows.map((row) => [row ? arrayValue(row.map((v) => intValue(v - bias))) : nullValue()]),
        Sealer.plain(4096),
        () => assert.fail("unexpected overflow"),
        [],
      );
      const r = parseLeafView(payload, rows.length, cols).dirs.regions[0]!;
      assert.ok(r.kind === "arr");
      assert.deepEqual(payload.subarray(r.counts - 1), expected(rows, w));
      let bit = r.data * 8;
      for (const row of rows) {
        for (const v of row ?? []) {
          assert.equal(getBits(payload, bit, bits), v - base);
          bit += bits;
        }
      }
      const nulls = Array.from({ length: 10 }, (_, i) => 7 + i);
      for (const slots of [
        [0, 2, 3, 4, 5, 6], // copy shifted runs
        [1, 4, 5], // remove the base
        [0, 1, 2, 3, 5], // remove the maximum
        [1, 2, 3, 5], // rebase and narrow
        [1], // constant
        [3, ...nulls], // empty and NULL
        nulls, // no surviving element
        nulls.slice(0, w + 1), // plain wins a tie
      ]) {
        assert.deepEqual(
          compactPackedArrays(payload, r, slots),
          expected(
            slots.map((i) => rows[i]!),
            w,
          ),
          `${scalar} width ${bits}, slots ${slots}`,
        );
      }
      assert.equal(compactPackedArrays(payload, r, [0, -1, 4]), null);
      assert.equal(compactPackedArrays(payload, r, [4, 0]), null);
    }
  }
});
