// The SQL surface cannot tell which columns skipped scalar reconstruction.
import assert from "node:assert/strict";
import { test } from "node:test";
import type { ColType } from "../src/catalog.ts";
import { encodeInt } from "../src/encoding.ts";
import { decodeLeafNode, encodeLeafPax, makePage, Sealer } from "../src/format.ts";
import { IntegerInputs } from "../src/integer_pipeline.ts";
import { floatProjection } from "../src/pipeline_float.ts";
import { float32Value, float64Value, intValue, nullValue } from "../src/value.ts";

test("packed floats distinguish NULL, signed zero and all non-finite values across leaf edits", () => {
  const types: ColType[] = [
    { kind: "scalar", scalar: "i32", keyAt: 1 },
    { kind: "scalar", scalar: "f32" },
    { kind: "scalar", scalar: "f64" },
  ];
  const xs = [null, -0, 0, 1.25, -1.5, NaN, Infinity, -Infinity, null, 2 ** -149, 2 ** -1074, 0.1];
  const keys = xs.map((_, i) => encodeInt("i32", BigInt(i)));
  const values = xs.map((x, i) => [
    intValue(BigInt(i)),
    x === null ? nullValue() : float32Value(x),
    x === null ? nullValue() : float64Value(x),
  ]);
  const payload = encodeLeafPax(
    types,
    4,
    keys,
    values,
    Sealer.plain(4096),
    () => assert.fail("unexpected overflow"),
    [],
  );
  // Use a nonzero byte offset, without requiring native alignment.
  const bytes = new Uint8Array(4097).subarray(1);
  bytes.set(makePage(4096, 2, xs.length, 0, payload));
  const node = decodeLeafNode(bytes, 1, types, null);
  const leaf = node.packed!;
  assert.equal(leaf.bindFloatSlot(0, "f32"), undefined);
  assert.equal(leaf.bindFloatSlot(1, "f64"), undefined);
  assert.equal(leaf.bindFloatSlot(2, "f32"), undefined);
  for (const width of ["f32", "f64"] as const) {
    const c = width === "f32" ? 1 : 2;
    const read = leaf.bindFloatSlot(c, width);
    assert.ok(read);
    for (const [i, x] of xs.entries())
      assert.equal(read(i), x === null || width === "f64" ? x : Math.fround(x));
  }
  // Untouched rows still point at their original page indices. Edited
  // rows must read the private value even after the view has been bound.
  const inputs = new IntegerInputs(types, null, []);
  const p = floatProjection({ kind: "column", index: 2 }, inputs)!;
  const lazy = {
    ...node,
    packed: undefined,
    lazyBase: leaf,
    lazy: [3, -1, 6],
    vals: [[], values[1]!],
  };
  assert.equal(p.read(lazy, 0), 1.25);
  assert.equal(p.read(lazy, 1), -0);
  assert.equal(p.read(lazy, 2), Infinity);
  inputs.release();
});
