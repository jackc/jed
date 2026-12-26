// The pinned cross-language vectors from spec/design/benchmarks.md §4/§6.
import assert from "node:assert/strict";
import { test } from "node:test";

import { Checksum, Prng, writeTable } from "../src/lib.ts";

test("splitmix64 pinned vectors", () => {
  const cases: [bigint, bigint[]][] = [
    [
      1n,
      [
        0x910a2dec89025cc1n,
        0xbeeb8da1658eec67n,
        0xf893a2eefb32555en,
        0x71c18690ee42c90bn,
        0x71bb54d8d101b5b9n,
      ],
    ],
    [
      1234567n,
      [
        0x599ed017fb08fc85n,
        0x2c73f08458540fa5n,
        0x883ebce5a3f27c77n,
        0x3fbef740e9177b3fn,
        0xe3b8346708cb5ecdn,
      ],
    ],
  ];
  for (const [seed, want] of cases) {
    const p = new Prng(seed);
    for (const w of want) {
      assert.equal(p.next(), w);
    }
  }
});

test("checksum pinned vector", () => {
  const c = new Checksum();
  c.int(1n);
  c.null();
  c.text("abc");
  c.endRow();
  c.int(-7n);
  c.endRow();
  assert.equal(c.hex(), "dd6e60407d30d28b");
});

test("unordered checksum counts each row including duplicates", () => {
  for (const rows of [
    [1n, 2n, 1n],
    [2n, 1n, 1n],
  ]) {
    const c = new Checksum({ unorderedRows: true });
    assert.equal(c.hex(), "0000000000000000");
    for (const value of rows) {
      c.int(value);
      c.endRow();
    }
    assert.equal(c.hex(), "eb50964857fd3e2a");
  }
});

test("real text checksum uses binary32 bits and preserves integer and NULL fields", () => {
  for (const value of ["-0.07574654", "-0.07574654042243263"]) {
    const single = new Checksum({ realText: 1 });
    single.text(value);
    single.endRow();
    assert.equal(single.hex(), "3ceb147d8c844804");
    const c = new Checksum({ realText: 2 });
    c.int(7n);
    c.text(value);
    c.null();
    c.endRow();
    assert.equal(c.hex(), "b5cef4def0777ed8");
    const wasm = new Checksum({ realText: 2 });
    wasm.renderedRow(["7", value, null]);
    assert.equal(c.hex(), wasm.hex());
  }
  for (const value of ["", "NaN", "1.23x", "1e39"]) {
    assert.throws(() => new Checksum({ realText: 1 }).text(value), /finite real text/);
  }
});

test("text draw stays in contract", () => {
  const p = new Prng(1n);
  const s = p.text(8n, 32n);
  assert.ok(s.length >= 8 && s.length <= 32);
  assert.match(s, /^[a-z]+$/);
});

test("write target extraction covers INSERT, UPDATE, and DELETE", () => {
  assert.equal(writeTable("INSERT INTO orders VALUES ($1)"), "orders");
  assert.equal(writeTable("UPDATE orders SET v = $1"), "orders");
  assert.equal(writeTable("DELETE FROM orders WHERE id=$1"), "orders");
});
