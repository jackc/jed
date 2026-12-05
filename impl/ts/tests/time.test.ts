// Cross-check: the TS time parser/renderer/typmod rounding reproduces the byte-exact vectors in
// spec/encoding/times.toml (CLAUDE.md §8, spec/design/time.md) — identical to the Rust/Go cores.
// The µs count is a bigint (the core's uniform-integer discipline). Reuses the timestamp vector
// scanner.

import assert from "node:assert/strict";
import { test } from "node:test";
import { EngineError } from "../src/errors.ts";
import { adjustTimeForTypmod, parseTime, renderTime } from "../src/time.ts";
import { readTimestampCases, specPath } from "./tomlmini.ts";

const cases = readTimestampCases(specPath("encoding/times.toml"));

function section(name: string) {
  const out = cases.filter((c) => c.section === name);
  assert.ok(out.length > 0, `no time ${name} vectors parsed`);
  for (const c of out) assert.equal(c.typ, "time", "unexpected vector type");
  return out;
}

test("time parse vectors", () => {
  for (const c of section("parse")) {
    const got = parseTime(c.fields.input!);
    assert.equal(got, BigInt(c.fields.micros!), `parse ${JSON.stringify(c.fields.input)}`);
  }
});

test("time parse_error vectors", () => {
  for (const c of section("parse_error")) {
    let code = "";
    try {
      parseTime(c.fields.input!);
    } catch (e) {
      if (e instanceof EngineError) code = e.code();
      else throw e;
    }
    assert.equal(code, c.fields.error, `parse ${JSON.stringify(c.fields.input)} error`);
  }
});

test("time render vectors", () => {
  for (const c of section("render")) {
    assert.equal(renderTime(BigInt(c.fields.micros!)), c.fields.text, `render ${c.fields.micros}`);
  }
});

test("time typmod vectors", () => {
  for (const c of section("typmod")) {
    const got = adjustTimeForTypmod(BigInt(c.fields.micros!), Number(c.fields.precision!));
    assert.equal(
      got,
      BigInt(c.fields.result!),
      `round ${c.fields.micros} to ${c.fields.precision}`,
    );
  }
});

// Every parse vector round-trips: render then re-parse yields the same value.
test("time render round-trips", () => {
  for (const c of section("parse")) {
    const micros = BigInt(c.fields.micros!);
    assert.equal(parseTime(renderTime(micros)), micros, `round-trip ${micros}`);
  }
});
