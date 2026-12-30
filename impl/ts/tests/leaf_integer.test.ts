// SQL cannot distinguish a native number from an exact value read through
// colNow. Exercise the packed reader's contract on actual encoded leaves.
import assert from "node:assert/strict";
import { test } from "node:test";
import type { ColType } from "../src/catalog.ts";
import { LifetimeBudget, Meter } from "../src/cost.ts";
import { encodeInt, encodeTerminated } from "../src/encoding.ts";
import { decodeLeafNode, encodeLeafPax, IndexKeyReader, makePage, Sealer } from "../src/format.ts";
import { decodeWindow } from "../src/integer_selection.ts";
import { LEAF_FLAG_FIXED_KEY, LEAF_FLAG_PREFIX } from "../src/leaf_compact.ts";
import { intValue, nullValue, textValue } from "../src/value.ts";

test("private leaves retain dense buffers and trim sparse buffers", () => {
  // Fixed one-byte keys and the single directory offset of a key-only leaf.
  for (const n of [10, 228]) {
    const payload = Uint8Array.of(
      LEAF_FLAG_FIXED_KEY,
      0,
      1,
      ...Array.from({ length: n }, (_, i) => i),
      0,
      n + 5,
    );
    const block = makePage(256, 2, n, 0, payload);
    const leaf = decodeLeafNode(block, 2, [], null, undefined, true).packed!;
    assert.equal(leaf.payload.buffer === block.buffer, n === 228);
    assert.equal(leaf.payloadLen, payload.length);
    assert.deepEqual(leaf.key(n - 1), Uint8Array.of(n - 1));
    const window = new Uint8Array(512);
    window.set(block, 256);
    const detached = decodeLeafNode(window.subarray(256), 2, [], null, undefined, false, window)
      .packed!;
    window.fill(0);
    assert.equal(detached.payload.buffer.byteLength, payload.length);
    assert.deepEqual(detached.key(n - 1), Uint8Array.of(n - 1));
  }
});

test("read-ahead validates each key against the cached elided width", () => {
  const cols: ColType[] = [{ kind: "scalar", scalar: "i16", keyAt: 1 }];
  const payload = Uint8Array.of(LEAF_FLAG_PREFIX, 0, 1, 0x80, 0, 1, 7, 0, 11, 0, 11);
  const window = makePage(256, 2, 1, 0, payload);
  const leaf = decodeLeafNode(window, 2, cols, null, undefined, false, window).packed!;
  window.fill(0);
  assert.deepEqual(leaf.key(0), Uint8Array.of(0x80, 7));
  const short = Uint8Array.of(LEAF_FLAG_PREFIX, 0, 1, 0x80, 0, 0, 0, 10, 0, 10);
  assert.throws(
    () => decodeLeafNode(makePage(256, 2, 1, 0, short), 3, cols, null),
    /key too short/,
  );
});

function checkSlots(rows: [bigint, bigint, bigint][], variable: boolean, prefix: number) {
  const cols: ColType[] = [
    { kind: "scalar", scalar: "i16", keyAt: 1 },
    { kind: "scalar", scalar: "i32", keyAt: 3 },
    { kind: "scalar", scalar: "i64", keyAt: 7 },
    { kind: "scalar", scalar: "i64" },
  ];
  if (variable) cols.push({ kind: "scalar", scalar: "text" });
  const keys = rows.map(
    ([a, b, c], i) =>
      new Uint8Array([
        ...encodeInt("i16", a),
        ...encodeInt("i32", b),
        ...encodeInt("i64", c),
        ...(variable ? encodeTerminated(new TextEncoder().encode("x".repeat(i))) : []),
      ]),
  );
  const values = rows.map(([a, b, c], i) => [
    intValue(a),
    intValue(b),
    intValue(c),
    intValue(c),
    ...(variable ? [textValue("x".repeat(i))] : []),
  ]);
  const payload = encodeLeafPax(
    cols,
    variable ? 0 : 14,
    keys,
    values,
    Sealer.plain(4096),
    () => assert.fail("unexpected overflow"),
    [],
  );
  const at = variable ? 1 : 3;
  const shared = payload[0]! & LEAF_FLAG_PREFIX ? (payload[at]! << 8) | payload[at + 1]! : 0;
  assert.equal(shared, prefix);
  const block = makePage(4096, 2 /* PAGE_LEAF */, rows.length, 0, payload);
  const node = decodeLeafNode(block, 1, cols, null);
  const leaf = node.packed!;
  const key = new IndexKeyReader();
  for (const [i, [a, b, c]] of rows.entries()) {
    const bytes = keys[i]!;
    assert.equal(key.open(node, i), bytes.length);
    for (let at = 0; at < bytes.length; at++) assert.equal(key.byte(at), bytes[at]);
    assert.equal(key.integer(0, "i16", 2, false), Number(a));
    assert.equal(key.integer(2, "i32", 4, false), Number(b));
    const n = key.integer(6, "i64", 8, false);
    assert.equal(n, Number.isSafeInteger(Number(c)) ? Number(c) : c);
    const descending = key.integer(6, "i64", 8, true);
    assert.equal(BigInt(descending), ~c);
    if (!Number.isSafeInteger(Number(~c))) assert.equal(typeof descending, "bigint");
    for (const [j, n] of [a, b, c, c].entries()) {
      assert.equal(leaf.numSlot(i, j), Number.isSafeInteger(Number(n)) ? Number(n) : Number.NaN);
      assert.deepEqual(leaf.colNow(i, j), intValue(n));
    }
  }
}

test("integer slots span the prefix and suffix of fixed and variable composite keys", () => {
  for (const variable of [false, true]) {
    // Split each member in turn. The other members are wholly in the
    // shared prefix or located at a nonzero offset within the suffix.
    checkSlots(
      [0n, 1n, 2n, 3n].map((n) => [n, -2147483648n, -1n]),
      variable,
      1,
    );
    checkSlots(
      [0n, 1n, 2n].map((n) => [-32768n, 1000n + n, 1n << 40n]),
      variable,
      5,
    );
    checkSlots(
      [0n, 1n, 2n].map((n) => [32767n, 2147483647n, -(1n << 53n) + n]),
      variable,
      13,
    );
  }
});

test("elided and stored bigints both decline unsafe magnitudes without rounding", () => {
  const edge = 1n << 53n;
  const ns = [
    -(1n << 63n),
    -edge - 1n,
    -edge,
    -edge + 1n,
    edge - 1n,
    edge,
    edge + 1n,
    (1n << 63n) - 1n,
  ];
  checkSlots(
    ns.map((n, i) => [BigInt(i) - 4n, 0n, n]),
    false,
    0,
  );
});

test("bound offset readers preserve NULL bits and decline unsafe bigints", () => {
  const cols: ColType[] = [
    { kind: "scalar", scalar: "i32", keyAt: 1 },
    { kind: "scalar", scalar: "i32" },
    { kind: "scalar", scalar: "i64" },
  ];
  const ns = Array.from({ length: 128 }, (_, i) => BigInt(i));
  const payload = encodeLeafPax(
    cols,
    4,
    ns.map((n) => encodeInt("i32", n)),
    ns.map((n) => [
      intValue(n),
      n % 9n === 0n ? nullValue() : intValue(n - 63n),
      intValue((1n << 53n) - 64n + n),
    ]),
    Sealer.plain(4096),
    () => assert.fail("unexpected overflow"),
    [],
  );
  const leaf = decodeLeafNode(makePage(4096, 2, ns.length, 0, payload), 1, cols, null).packed!;
  assert.equal(leaf.bindNumSlot(0), undefined);
  assert.equal(leaf.narrowRegion(2), undefined);
  for (const c of [1, 2]) {
    const read = leaf.bindNumSlot(c);
    assert.ok(read);
    for (let i = 0; i < ns.length; i++) assert.equal(read(i), leaf.numSlot(i, c));
  }
});

test("offset windows prove exact signed ranges and keep partial NULL bitmaps", () => {
  const cols: ColType[] = [
    { kind: "scalar", scalar: "i32", keyAt: 1 },
    { kind: "scalar", scalar: "i64" },
  ];
  const ns = Array.from({ length: 137 }, (_, i) => BigInt(i));
  const limit = BigInt(Number.MAX_SAFE_INTEGER);
  const meter = new Meter(10000n, new LifetimeBudget(50000n));
  for (const [base, step, width] of [
    [-limit, 0n, 0],
    [limit - 255n, 1n, 1],
    [-5000n, 100n, 2],
    [(1n << 32n) - 3000000n, 50000n, 4],
    [limit - 254n, 1n, null], // Actual values fit but the full offset range does not.
  ] as const) {
    const payload = encodeLeafPax(
      cols,
      4,
      ns.map((n) => encodeInt("i32", n)),
      ns.map((n) => [intValue(n), n % 9n === 2n ? nullValue() : intValue(base + n * step)]),
      Sealer.plain(4096),
      () => assert.fail("unexpected overflow"),
      [],
    );
    const leaf = decodeLeafNode(makePage(4096, 2, ns.length, 0, payload), 1, cols, null).packed!;
    assert.equal(leaf.narrowRegion(1)?.bw ?? null, width);
    const out = new Float64Array(ns.length);
    assert.ok(decodeWindow(leaf, 1, 3, 134, out, meter));
    for (let i = 3; i < 134; i++) assert.equal(out[i - 3], leaf.numSlot(i, 1));
  }
});
