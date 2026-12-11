// Cross-check: the TS key encoder must reproduce the byte-exact vectors in
// spec/encoding/integers.toml (CLAUDE.md §8). This is what guarantees the Rust, Go, and
// TS cores iterate keys in the same order.

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { EnumType, keyBetween, validSortKey } from "../src/enum_type.ts";
import { encodeKeyValue } from "../src/executor.ts";
import { decodeInt, encodeBool, encodeInt, encodeNullable } from "../src/encoding.ts";
import { builtinTypeNamed } from "../src/host_type.ts";
import { scalarTypeFromName } from "../src/types.ts";
import { parseUuid, render, uuidValue } from "../src/value.ts";
import { type EncCase, readEncodingCases, specPath } from "./tomlmini.ts";
import { bytesToHex } from "./util.ts";

function invertBytes(b: Uint8Array): Uint8Array {
  const out = new Uint8Array(b.length);
  for (let i = 0; i < b.length; i++) out[i] = b[i]! ^ 0xff;
  return out;
}

// uuidBytes parses a uuid case's canonical-string value to its 16 raw key bytes.
function uuidBytes(c: EncCase): Uint8Array {
  const r = parseUuid(c.strValue);
  if ("error" in r) throw new Error(`uuid ${c.strValue}: ${r.error}`);
  return r.bytes;
}

// nullableUuid is the nullable key slot for a uuid case: 0x01 NULL, else 0x00 + 16 bytes.
function nullableUuid(c: EncCase): Uint8Array {
  if (c.isNull) return new Uint8Array([0x01]);
  const b = uuidBytes(c);
  const out = new Uint8Array(1 + b.length);
  out.set(b, 1);
  return out;
}

// nullableBool is the nullable key slot for a boolean case: 0x01 NULL, else 0x00 + the 1-byte body.
function nullableBool(c: EncCase): Uint8Array {
  if (c.isNull) return new Uint8Array([0x01]);
  const b = encodeBool(c.boolValue);
  const out = new Uint8Array(1 + b.length);
  out.set(b, 1);
  return out;
}

test("encoding vectors match spec/encoding/integers.toml", () => {
  const cases = readEncodingCases(specPath("encoding/integers.toml"));
  let checked = 0;
  for (const c of cases) {
    const st = scalarTypeFromName(c.typ);
    // uuid has no scalar member (builtin-registration.md §3.6 item 5): it names its entry.
    assert.notEqual(builtinTypeNamed(c.typ), undefined, `unknown type ${c.typ}`);
    assert.ok(st !== undefined || c.typ === "uuid", `type ${c.typ} has no key vectors here`);
    let got: Uint8Array;
    if (c.typ === "uuid") {
      // uuid is the first non-integer key: the bare 16 bytes parseUuid produces (encoding.md
      // §2.7); nullable/descending use the shared presence-tag / inversion framing.
      switch (c.kind) {
        case "bare":
          got = uuidBytes(c);
          assert.equal(render(uuidValue(got)), c.strValue, `bare uuid ${c.strValue}: round-trip`);
          break;
        case "nullable":
          got = nullableUuid(c);
          break;
        case "descending":
          got = invertBytes(nullableUuid(c));
          break;
      }
      assert.equal(
        bytesToHex(got!),
        c.bytes,
        `${c.kind} uuid value=${c.strValue} null=${c.isNull}`,
      );
      checked++;
      continue;
    }
    if (c.typ === "boolean") {
      // boolean is the second non-integer key: a single bool-byte (0x00 false / 0x01 true,
      // encoding.md §2.9); nullable/descending use the shared presence-tag / inversion framing.
      switch (c.kind) {
        case "bare":
          got = encodeBool(c.boolValue);
          break;
        case "nullable":
          got = nullableBool(c);
          break;
        case "descending":
          got = invertBytes(nullableBool(c));
          break;
      }
      assert.equal(
        bytesToHex(got!),
        c.bytes,
        `${c.kind} boolean value=${c.boolValue} null=${c.isNull}`,
      );
      checked++;
      continue;
    }
    switch (c.kind) {
      case "bare":
        got = encodeInt(st!, c.value);
        assert.equal(decodeInt(st!, got), c.value, `bare ${c.typ} ${c.value}: round-trip`);
        break;
      case "nullable":
        got = encodeNullable(st!, c.isNull ? null : c.value);
        break;
      case "descending":
        got = invertBytes(encodeNullable(st!, c.isNull ? null : c.value));
        break;
    }
    assert.equal(bytesToHex(got!), c.bytes, `${c.kind} ${c.typ} value=${c.value} null=${c.isNull}`);
    checked++;
  }
  assert.ok(checked > 0, "no encoding cases parsed");
});

// --- enum (spec/encoding/enum.toml; encoding.md §2.17, enum.md §3) ------------------------------

// readEnumVectors scans spec/encoding/enum.toml's groups: each `[[group]]` header starts a group, its
// scalar keys (labels) and inline string arrays (keys / first / last) are captured, and each
// inline-table case line `{ k = v, … }` becomes one case's field map (quotes stripped).
type EnumGroup = {
  section: string;
  scalars: Map<string, string>;
  arrays: Map<string, string[]>;
  cases: Map<string, string>[];
};

function readEnumVectors(path: string): EnumGroup[] {
  const groups: EnumGroup[] = [];
  let cur: EnumGroup | null = null;
  const strip = (s: string): string => {
    let inStr = false;
    for (let i = 0; i < s.length; i++) {
      if (s[i] === '"') inStr = !inStr;
      else if (s[i] === "#" && !inStr) return s.slice(0, i);
    }
    return s;
  };
  const unquote = (s: string): string => s.trim().replace(/^"(.*)"$/, "$1");
  for (const raw of readFileSync(path, "utf8").split("\n")) {
    const line = strip(raw).trim();
    if (line === "") continue;
    const header = /^\[\[(\w+)\]\]$/.exec(line);
    if (header !== null) {
      cur = { section: header[1]!, scalars: new Map(), arrays: new Map(), cases: [] };
      groups.push(cur);
      continue;
    }
    if (cur === null) continue;
    if (line.startsWith("{")) {
      const inner = line.replace(/,$/, "").trim().replace(/^\{/, "").replace(/\}$/, "");
      const fields = new Map<string, string>();
      for (const part of inner.split(",")) {
        const eq = part.indexOf("=");
        if (eq >= 0) fields.set(part.slice(0, eq).trim(), unquote(part.slice(eq + 1)));
      }
      cur.cases.push(fields);
      continue;
    }
    const eq = line.indexOf("=");
    if (eq < 0) continue;
    const key = line.slice(0, eq).trim();
    const val = line.slice(eq + 1).trim();
    if (val.startsWith("[") && val.endsWith("]")) {
      cur.arrays.set(
        key,
        val
          .slice(1, -1)
          .split(",")
          .map((p) => unquote(p))
          .filter((p) => p !== ""),
      );
    } else if (val !== "[") {
      cur.scalars.set(key, unquote(val));
    }
  }
  return groups;
}

function unhex(s: string): Uint8Array {
  const out = new Uint8Array(s.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = Number.parseInt(s.slice(2 * i, 2 * i + 2), 16);
  return out;
}

// The key_between sort-key assignment pin: every core assigns exactly these bytes.
test("enum key_between matches spec/encoding/enum.toml", () => {
  const groups = readEnumVectors(specPath("encoding/enum.toml"));
  let checked = 0;
  for (const g of groups.filter((g) => g.section === "key_between")) {
    for (const c of g.cases) {
      const lo = c.has("lo") ? unhex(c.get("lo")!) : null;
      const hi = c.has("hi") ? unhex(c.get("hi")!) : null;
      const got = keyBetween(lo, hi);
      assert.equal(bytesToHex(got), c.get("key"), `key_between(${c.get("lo")}, ${c.get("hi")})`);
      assert.ok(validSortKey(got));
      checked++;
    }
  }
  assert.ok(checked > 0);
  for (const g of groups.filter((g) => g.section === "create")) {
    const n = Number(g.scalars.get("labels"));
    const labels = Array.from({ length: n }, (_, i) => `l${i}`);
    const keys = EnumType.create("e", labels).labels.map((l) => bytesToHex(l.sortKey));
    const want = g.arrays.get("keys");
    if (want !== undefined) assert.deepStrictEqual(keys, want);
    const first = g.arrays.get("first");
    if (first !== undefined) assert.deepStrictEqual(keys.slice(0, first.length), first);
    const last = g.arrays.get("last");
    if (last !== undefined) assert.deepStrictEqual(keys.slice(keys.length - last.length), last);
  }
});

// The enum-sortkey-terminated key: the bare body, the nullable slot, and the descending slot.
test("enum key vectors match spec/encoding/enum.toml", () => {
  const groups = readEnumVectors(specPath("encoding/enum.toml"));
  const body = (c: Map<string, string>): Uint8Array =>
    encodeKeyValue(
      "text",
      { kind: "enum", e: { label: "", sortKey: unhex(c.get("sort_key")!) } },
      null,
    );
  const nullable = (c: Map<string, string>): Uint8Array => {
    if (c.get("null") === "true") return Uint8Array.of(0x01);
    const b = body(c);
    const out = new Uint8Array(1 + b.length);
    out.set(b, 1);
    return out;
  };
  const encoders: Record<string, (c: Map<string, string>) => Uint8Array> = {
    bare: body,
    nullable,
    descending: (c) => invertBytes(nullable(c)),
  };
  let checked = 0;
  for (const g of groups) {
    const enc = encoders[g.section];
    if (enc === undefined) continue;
    let prev: Uint8Array | null = null;
    for (const c of g.cases) {
      const got = enc(c);
      assert.equal(bytesToHex(got), c.get("bytes"), `${g.section} ${JSON.stringify([...c])}`);
      if (prev !== null) {
        assert.ok(
          Buffer.compare(Buffer.from(prev), Buffer.from(got)) < 0,
          `${g.section}: not strictly ascending`,
        );
      }
      prev = got;
      checked++;
    }
  }
  assert.ok(checked > 0);
});
