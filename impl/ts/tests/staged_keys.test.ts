// Private directory invariants that the pending-byte corpus cannot
// observe directly (memory.md §7.1).
import assert from "node:assert/strict";
import { test } from "node:test";
import { StagedKeys } from "../src/staged_keys.ts";

test("staged keys own binary bytes and remember zero-size versions", () => {
  const keys = new StagedKeys();
  const page = new Uint8Array(65536);
  const view = page.subarray(12, 15);
  view.set([255, 0, 128]);
  keys.change(view, 31);
  view.fill(0);
  assert.equal(keys.change(Uint8Array.of(254, 0, 128)), 0);
  assert.equal(keys.change(Uint8Array.of(255, 0, 128), 0), 31);
  assert.ok(!keys.isEmpty());
  const snapshot = keys.clone();
  assert.equal(keys.change(Uint8Array.of(255, 0, 128)), 0);
  assert.ok(keys.isEmpty());
  assert.ok(!snapshot.isEmpty());
  assert.equal(snapshot.change(Uint8Array.of(255, 0, 128), 25), 0);
  assert.equal(snapshot.change(Uint8Array.of(255, 0, 128)), 25);
  assert.ok(snapshot.isEmpty());
});

test("staged-key forks isolate edits across directory and bucket splits", () => {
  const map = new StagedKeys();
  const key = (i: number) => Uint8Array.of(i >>> 8, i, 0, 255);
  for (let i = 0; i < 64; i++) map.change(key(i), i + 1);
  const small = map.clone();
  for (let i = 64; i < 4096; i++) map.change(key(i), i + 1);
  const fork = map.clone();
  for (let i = 0; i < 4096; i++) {
    assert.equal(map.change(key(i), i + 2), i + 1);
    assert.equal(fork.change(key(i)), i + 1);
  }
  assert.ok(fork.isEmpty());
  for (let i = 4095; i >= 0; i--) {
    assert.equal(small.change(key(i)), i < 64 ? i + 1 : 0);
    assert.equal(map.change(key(i)), i + 2);
  }
  assert.ok(small.isEmpty());
  assert.ok(map.isEmpty());
});

test("full-hash collisions preserve distinct keys and independent snapshots", () => {
  // Every pair adds the same 31 to the polynomial hash, so all 512
  // keys follow the same directory path into the collision tree.
  const entries = Array.from({ length: 512 }, (_, i) => {
    const key = new Uint8Array(18);
    for (let bit = 0; bit < 9; bit++) {
      key.set(i & (1 << bit) ? [1, 0] : [0, 31], 2 * bit);
    }
    return key;
  });
  const map = new StagedKeys();
  for (const [i, key] of entries.entries()) assert.equal(map.change(key, i + 1), 0);
  const fork = map.clone();
  for (const [i, key] of entries.entries()) {
    assert.equal(fork.change(key, 2 * i), i + 1);
    assert.equal(map.change(key), i + 1);
  }
  assert.ok(map.isEmpty());
  for (const [i, key] of entries.entries()) assert.equal(fork.change(key), 2 * i);
  assert.ok(fork.isEmpty());
});
