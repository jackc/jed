// Shape validation at the host API, beyond what SQL literals can express (array.md §4).
import assert from "node:assert/strict";
import { test } from "node:test";
import {
  arrayValue,
  arrayValueWithShape,
  intValue,
  nullValue,
  render,
  type Value,
} from "../src/async/node.ts";
import { createMemoryDatabase, Environment } from "../src/lib.ts";
import { errCode, queryOutcome } from "./util.ts";

test("explicit shape preserves lower bounds, row-major order and SQL NULL", () => {
  const values = [intValue(1n), nullValue(), intValue(3n), intValue(4n)];
  const matrix = arrayValueWithShape([2, 2], [0, -1], values);
  assert.equal(render(matrix), "[0:1][-1:0]={{1,NULL},{3,4}}");
  assert.deepEqual(arrayValueWithShape([], [], []), arrayValue([]));
  assert.deepEqual(arrayValueWithShape([4], [1], values), arrayValue(values));
  assert.equal(
    render(arrayValueWithShape([1], [-2147483648], [nullValue()])),
    "[-2147483648:-2147483648]={NULL}",
  );
  assert.equal(
    render(arrayValueWithShape([1], [2147483646], [nullValue()])),
    "[2147483646:2147483646]={NULL}",
  );
  const db = createMemoryDatabase().session();
  const out = queryOutcome(db, "SELECT $1::i64[]", [matrix]);
  assert.ok(out.kind === "query");
  assert.deepEqual(out.rows, [[matrix]]);
});

test("checked shape rejects invalid metadata before using it for allocation", () => {
  const one = [intValue(1n)];
  for (const [dims, lbs, flat, code] of [
    [[], [], one, "2202E"],
    [[1], [], one, "2202E"],
    [[], [1], [], "2202E"],
    [[0], [1], [], "2202E"],
    [[-1], [1], one, "2202E"],
    [[1.5], [1], one, "2202E"],
    [[NaN], [1], one, "2202E"],
    [[Infinity], [1], one, "2202E"],
    [[1], [NaN], one, "2202E"],
    [[1], [Infinity], one, "2202E"],
    [[1], [0.25], one, "2202E"],
    [[2, 3], [1, 1], one, "2202E"],
    [[2 ** 32, 2 ** 32], [0, 0], [], "2202E"],
    [[1, 1, 1, 1, 1, 1, 1], [], one, "54000"],
    [[1], [-2147483649], one, "54000"],
    [[1], [2147483648], one, "54000"],
    [[1], [2147483647], one, "54000"],
    [[134217728], [1], new Array<Value>(134217728), "54000"],
  ] as [number[], number[], Value[], string][]) {
    assert.equal(
      errCode(() => arrayValueWithShape(dims, lbs, flat)),
      code,
    );
  }
});

test("raw parameters and host results must have a valid existing array shape", () => {
  const malformed: Value = { kind: "array", dims: [2], lbounds: [1], elements: [nullValue()] };
  const b = Environment.builder();
  b.registerFunction({ name: "bad_array", argTypes: [], result: "i64[]", kernel: () => malformed });
  b.registerFunction({
    name: "keep_array",
    argTypes: ["i64[]"],
    result: "i64[]",
    kernel: (_ctx, a) => a[0]!,
  });
  const db = createMemoryDatabase({ environment: b.build() }).session();
  assert.equal(
    errCode(() => queryOutcome(db, "SELECT $1::i64[]", [malformed])),
    "2202E",
  );
  assert.equal(
    errCode(() => queryOutcome(db, "SELECT bad_array()")),
    "2202E",
  );
  // array_prepend can produce an inclusive upper bound of INT32_MAX.
  const edge: Value = {
    kind: "array",
    dims: [2],
    lbounds: [2147483646],
    elements: [intValue(1n), intValue(2n)],
  };
  const out = queryOutcome(db, "SELECT keep_array($1::i64[])", [edge]);
  assert.ok(out.kind === "query");
  assert.deepEqual(out.rows, [[edge]]);
  const tooHigh = { ...edge, lbounds: [2147483647] };
  assert.equal(
    errCode(() => queryOutcome(db, "SELECT $1::i64[]", [tooHigh])),
    "54000",
  );
});
