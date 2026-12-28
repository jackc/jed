// GIN posting runs (spec/design/gin.md §4.5) checked byte-for-byte against the shared vectors
// spec/encoding/gin_posting_runs.toml: the run codec, the build's greedy packing, and run maintenance
// over an in-memory index store — the on-disk byte contract the corpus cannot express (CLAUDE.md §10).
// Mirrors the Ruby reference in spec/encoding/verify.rb.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Meter } from "../src/cost.ts";
import { runSync } from "../src/execution.ts";
import {
  ginBatchSteps,
  ginDecodeRun,
  ginEncodeRun,
  ginInsert,
  ginMatchGaps,
  ginPackRuns,
  ginRemove,
  ginRunPostings,
  ginRunSeparator,
  type IndexEntry,
} from "../src/gin_runs.ts";
import { TableStore } from "../src/storage.ts";
import { readTomlTables, specPath } from "./tomlmini.ts";

function hex(b: Uint8Array): string {
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

function unhex(s: string): Uint8Array {
  const out = new Uint8Array(s.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = Number.parseInt(s.slice(2 * i, 2 * i + 2), 16);
  return out;
}

const file = specPath("encoding/gin_posting_runs.toml");

test("GIN single-run growth splits only when its leaf would overflow", () => {
  // Three singleton records take 42 bytes on a variable-key leaf.
  // Appending to the middle record adds one single-byte gap.
  for (const c of [42, 43]) {
    const store = TableStore.index({ c, tag: 0 }, "gin");
    store.setNetStaging(true);
    const first = new Uint8Array(8);
    const second = Uint8Array.of(0, 0, 0, 0, 0, 0, 0, 1);
    for (const tag of [1, 2, 3]) ginInsert(store, Uint8Array.of(tag), first);
    assert.equal(store.height(), 1);
    assert.ok(ginInsert(store, Uint8Array.of(2), second));
    assert.equal(store.height(), c === 43 ? 1 : 2);
    assert.equal(store.stagedBytes(), 34);
    assert.deepEqual(
      store.entriesInKeyOrder()[1]!.key,
      ginEncodeRun(Uint8Array.of(2), [first, second]),
    );
  }
});

test("GIN body changes below a copied boundary stay on the right leaf", () => {
  // Three 14-byte runs plus their slots fill each leaf exactly. Deleting
  // key 1 turns gaps [255, 1] into [256], so even with the same maximum
  // the encoded body now sorts lower (80 02 instead of ff 01 01).
  const keys = [0, 1, 256].map((n) => Uint8Array.of(0, 0, 0, 0, 0, 0, n >>> 8, n));
  const store = TableStore.index({ c: 51, tag: 0 }, "gin").clone().truncated();
  for (let tag = 1; tag <= 6; tag++) store.insert(ginEncodeRun(Uint8Array.of(tag), keys), []);
  const boundary = Uint8Array.of(4, ...keys[2]!);
  assert.deepEqual(store.treeRoot()!.keys, [boundary]);
  const edited = store.clone();
  assert.ok(ginRemove(edited, Uint8Array.of(4), keys[1]!));
  assert.deepEqual(edited.treeRoot()!.keys, [boundary]);
  assert.deepEqual(ginDecodeRun(1, edited.entriesInKeyOrder()[3]!.key), [keys[0], keys[2]]);
  assert.deepEqual(ginDecodeRun(1, store.entriesInKeyOrder()[3]!.key), keys);
});

test("fixed-width GIN subtraction reuses scratch without retaining any previous run", () => {
  const store = TableStore.index({ c: 4080, tag: 0 }, "gin");
  store.setNetStaging(true);
  const requests: IndexEntry[] = [];
  const expected: Uint8Array[] = [];
  for (let tag = 0; tag < 96; tag++) {
    const width = 1 + (tag % 32);
    const term = Uint8Array.of(tag);
    const values = width === 1 ? [0, 1, 2, 255] : [0, 1, 2, 255, 256, 257];
    const keys = values.map((v) => {
      const k = new Uint8Array(width);
      k[width - 1] = v;
      if (width > 1) k[width - 2] = v >>> 8;
      return k;
    });
    store.insert(ginEncodeRun(term, keys), []);
    const [target] = keys.splice(tag % keys.length, 1);
    requests.push({ key: Uint8Array.of(tag, ...target), skeyLen: width });
    expected.push(ginEncodeRun(term, keys));
  }
  runSync(ginBatchSteps(store, requests, "remove", new Meter(1000n)));
  assert.deepEqual(
    store.entriesInKeyOrder().map((e) => e.key),
    expected,
  );
  assert.equal(
    store.stagedBytes(),
    expected.reduce((n, run) => n + run.length, 0),
  );
});

test("GIN subtraction validates the tail after a match before mutating", () => {
  const store = TableStore.index({ c: 4080, tag: 0 }, "gin");
  const term = Uint8Array.of(1);
  const keys = [0, 1, 2, 3].map((n) => Uint8Array.of(0, 0, 0, 0, 0, 0, 0, n));
  const run = ginEncodeRun(term, keys);
  run[run.length - 3] = 0; // the last gap is invalid
  store.insert(run, []);
  assert.throws(() => ginRemove(store, term, keys[3]!), /XX001/);
  assert.deepEqual(store.entriesInKeyOrder()[0]!.key, run);
});

test("incremental GIN packing matches greedy encoding across the 64-byte boundary", () => {
  const keys = [
    unhex("0000000000000000"),
    unhex("0000000000000001"),
    unhex("0000000000000100"),
    unhex("0000000000010000"),
    unhex("0000000100000000"),
    unhex("0100000000000000"),
    unhex("9001"),
    new Uint8Array(129).fill(0x91),
    unhex("92"),
  ];
  for (let width = 0; width <= 64; width++) {
    const term = new Uint8Array(width);
    const expected: Uint8Array[] = [];
    for (let start = 0; start < keys.length; ) {
      let end = start + 1;
      while (end < keys.length && ginEncodeRun(term, keys.slice(start, end + 1)).length <= 64) {
        end++;
      }
      expected.push(ginEncodeRun(term, keys.slice(start, end)));
      start = end;
    }
    assert.deepEqual(ginPackRuns(term, keys), expected);
  }
});

test("stale GIN slot hints still edit the intended keys in the current leaf", () => {
  const store = TableStore.index({ c: 4080, tag: 0 }, "gin");
  for (let i = 0; i < 8; i++) ginInsert(store, Uint8Array.of(i), Uint8Array.of(1));
  const before = store.entriesInKeyOrder().map((e) => e.key);
  // A prior rebalance can leave an in-range hint pointing elsewhere or
  // beyond the leaf. Neither kind of miss is proof of an absent record.
  const edits = [
    { key: before[1]!, replacement: null, slot: 3 },
    { key: before[3]!, replacement: null, slot: 5 },
    { key: before[7]!, replacement: null, slot: 9 },
  ];
  runSync(store.editIndexKeysSteps(edits, new Meter(1000n)));
  assert.deepEqual(
    store.entriesInKeyOrder().map((e) => e.key),
    before.filter((_, i) => i !== 1 && i !== 3 && i !== 7),
  );
});

test("gin posting runs encode and decode as the shared vectors", () => {
  const rows = readTomlTables(file, "run");
  assert.ok(rows.length >= 4);
  for (const r of rows) {
    const term = unhex(r.str("term"));
    const keys = r.strs("keys").map(unhex);
    const run = ginEncodeRun(term, keys);
    assert.equal(hex(run), r.str("run"));
    if (term.length) {
      assert.equal(ginRunPostings(run), keys.length);
      assert.equal(hex(ginRunSeparator(run)), hex(term) + hex(keys.at(-1)!));
    }
    assert.deepStrictEqual(ginDecodeRun(term.length, run).map(hex), r.strs("keys"));
  }
});

test("GIN probes merge gap runs without materializing postings", () => {
  const term = Uint8Array.of(1);
  const keys = ["00000000ffffffff", "0000000100000000", "ffffffffff000001"].map(unhex);
  const run = ginEncodeRun(term, keys);
  const probes = [unhex("00"), keys[0]!, unhex("0000000200000000"), keys[2]!];
  const found = [probes[0]!];
  assert.equal(ginMatchGaps(1, run, probes, 0, 4, found), false);
  assert.equal(ginMatchGaps(1, run, probes, 1, 4, found), true);
  assert.deepEqual(found, [probes[0], keys[0], keys[2]]);
  run[run.length - 3] = 0;
  assert.throws(() => ginMatchGaps(1, run, probes, 3, 4, found), /XX001/);
});

test("gin posting runs pack greedily as the shared vectors", () => {
  const rows = readTomlTables(file, "pack");
  assert.ok(rows.length >= 2);
  for (const r of rows) {
    const term = unhex(r.str("term"));
    assert.deepStrictEqual(ginPackRuns(term, r.strs("keys").map(unhex)).map(hex), r.strs("runs"));
  }
});

test("gin posting run maintenance matches the shared histories", () => {
  const rows = readTomlTables(file, "history");
  assert.ok(rows.length >= 4);
  for (const r of rows) {
    const term = unhex(r.str("term"));
    const store = TableStore.index({ c: 4080, tag: 0 }, "gin");
    for (const op of r.strs("ops")) {
      const key = unhex(op.slice(1));
      if (op.startsWith("+")) ginInsert(store, term, key);
      else ginRemove(store, term, key);
    }
    assert.deepStrictEqual(
      store.entriesInKeyOrder().map((e) => hex(e.key)),
      r.strs("runs"),
      `history ${r.str("name")}`,
    );
  }
});

test("malformed GIN posting runs fail decoding", () => {
  const rows = readTomlTables(file, "invalid");
  assert.ok(rows.length);
  for (const r of rows) {
    const term = unhex(r.str("term"));
    const run = unhex(r.str("run"));
    assert.throws(() => ginDecodeRun(term.length, run), /XX001/, hex(run));
    if (!r.has("needs_term") || !r.bool("needs_term")) {
      assert.throws(() => ginRunPostings(run), /XX001/, hex(run));
    }
  }
});
