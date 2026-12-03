// The jsonb-order-preserving key (spec/design/encoding.md §2.13) checked byte-for-byte against the
// shared vectors spec/encoding/jsonb.toml: each document's key, the cases ascending, and a case
// marked `equal` sharing its predecessor's key. Mirrors Rust's jsonb_keys_match_vectors.

import assert from "node:assert/strict";
import { test } from "node:test";
import { cmpBytes } from "../src/executor.ts";
import { jsonbIn, jsonbKey } from "../src/json.ts";
import { readTomlTables, specPath } from "./tomlmini.ts";

function hex(b: Uint8Array): string {
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

test("jsonb keys match the shared vectors", () => {
  const cases = readTomlTables(specPath("encoding/jsonb.toml"), "case");
  assert.ok(cases.length > 20);
  let prev: Uint8Array | null = null;
  for (const c of cases) {
    const raw = c.str("doc");
    // Every doc is a single-line TOML literal string (no escapes).
    assert.ok(raw.startsWith("'") && raw.endsWith("'"), `literal doc ${raw}`);
    const doc = raw.slice(1, -1);
    const key = jsonbKey(jsonbIn(doc));
    assert.equal(hex(key), c.str("key"), `key of ${doc}`);
    if (prev !== null) {
      if (c.has("equal") && c.bool("equal"))
        assert.equal(cmpBytes(prev, key), 0, `${doc} equals its predecessor`);
      else assert.ok(cmpBytes(prev, key) < 0, `${doc} sorts after its predecessor`);
    }
    prev = key;
  }
});
