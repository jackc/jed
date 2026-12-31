import assert from "node:assert/strict";
import test from "node:test";

import { Meter } from "../src/cost.ts";
import { COSTS } from "../src/costs.ts";
import { runSync } from "../src/execution.ts";
import { HashJoinTable, type HashJoinPlan } from "../src/executor.ts";
import { buildPositionHash } from "../src/join_keys.ts";
import { Budget, Input } from "../src/resident.ts";
import { intValue } from "../src/value.ts";

test("forced hash collisions recheck full keys", () => {
  const plan: HashJoinPlan = {
    keys: [{ left: 0, right: 1, type: { kind: "scalar", scalar: "i32" } }],
  };
  const rows = [
    [intValue(1n), intValue(10n)],
    [intValue(2n), intValue(20n)],
    [intValue(2n), intValue(21n)],
  ];
  const meter = new Meter();
  const table = new HashJoinTable(plan, 1, 0, rows, meter, () => 0n);
  assert.deepEqual(table.probe(plan, [intValue(2n)], meter), [1, 2]);
  // Three builds, one probe and three framed comparisons including the miss.
  assert.equal(meter.accrued, 3n * 6n + 1n + 3n * 2n);
});

test("position hash checks exact components and shorter frame work on a collision", () => {
  const plan: HashJoinPlan = {
    keys: [
      { left: 0, right: 2, type: { kind: "scalar", scalar: "text" } },
      { left: 1, right: 3, type: { kind: "scalar", scalar: "i32" } },
    ],
  };
  const input = new Input(2);
  for (const [text, integer] of [
    ["", 1],
    ["a\0bcd", 1],
    ["a\0bcd", 2],
    [null, 1],
  ] as const) {
    if (text !== null) {
      const bytes = new TextEncoder().encode(text);
      input.appendBody(0, { bytes, points: text.length });
      input.payload += bytes.length;
      input.sizes[input.n] = bytes.length;
    }
    input.cols[1]!.push(integer);
    input.n++;
  }
  const meter = new Meter(10_000n);
  const table = runSync(buildPositionHash(plan, input, 0, input, 2, 0, new Budget(4096, meter)));
  assert.ok(table);
  assert.equal(table.probe(3), undefined);
  assert.deepEqual(table.probe(0), [0]);
  assert.deepEqual(table.probe(1), [1]);
  // Exercise extra candidates as though they landed in the probe bucket.
  // The empty key frames to 14 bytes, the escaped key to 20.
  assert.equal(table.verify(0), COSTS.hashProbe * 4n);
  assert.equal(table.verify(2), COSTS.hashProbe * 5n);
  assert.equal(table.equal(1, 0), false);
  assert.equal(table.equal(1, 2), false);
  assert.equal(table.equal(1, 1), true);
});
