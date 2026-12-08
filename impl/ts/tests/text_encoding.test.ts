// Host-API behavior the corpus cannot express (CLAUDE.md §10): text the engine receives from
// outside — SQL text, a text parameter — must be valid UTF-8 without NUL (spec/design/types.md
// §11). A JS string can carry a NUL or a lone surrogate (no UTF-8 form); either is 22021 with
// PostgreSQL's message naming the bytes, the same report the Go and Rust cores give for the same
// text. The bind-parameter index cap ($65535, api.md §5) is pinned here too, beside the corpus.

import assert from "node:assert/strict";
import { test } from "node:test";
import { EngineError, queryOutcome } from "../src/tooling.ts";
import { lex, lexWithPositions } from "../src/lexer.ts";
import { memDb } from "./mem_db.ts";
import { arrayValue, compositeValue, textValue } from "../src/value.ts";

test("nested text parameters reject invalid encoding before storing", () => {
  const db = memDb();
  db.run("CREATE TYPE text_box AS (items text[])");
  db.run("CREATE TABLE t (v text_box[])");
  for (const text of ["a\u0000b", "\ud800"]) {
    assert.equal(errorOf(() => db.get("SELECT $1::text[]", [text])).code(), "22021");
    const nested = arrayValue([compositeValue([arrayValue([textValue(text)])])]);
    assert.equal(errorOf(() => db.run("INSERT INTO t VALUES ($1)", nested)).code(), "22021");
  }
  assert.equal(db.get("SELECT count(*) AS n FROM t")!.n, 0n);
  assert.equal(db.get("SELECT $1::text[] AS v", ["hé😀"])!.v, "{hé😀}");
});

// The parameters are checked one at a time, in order, each completely before the next (api.md §5):
// an earlier parameter's bad value is reported ahead of a later one's bad encoding, and the reverse.
test("parameters are checked in order", () => {
  const db = memDb();
  const bad = "a\u0000b";
  assert.equal(errorOf(() => db.get("SELECT $1::i16, $2::text", 100000, bad)).code(), "22003");
  assert.equal(errorOf(() => db.get("SELECT $1::text, $2::i16", bad, 100000)).code(), "22021");
});

function errorOf(fn: () => unknown): EngineError {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e;
    throw e;
  }
  throw new Error("expected an EngineError");
}

test("a NUL or a lone surrogate in SQL text is 22021 without a position", () => {
  for (const sql of ["SELECT 'a\u0000b'", 'SELECT "a\u0000b"', "SELECT 1 -- \u0000"]) {
    const err = errorOf(() => lexWithPositions(sql));
    assert.equal(err.code(), "22021", sql);
    assert.equal(err.message, '22021: invalid byte sequence for encoding "UTF8": 0x00');
    assert.equal(err.position, undefined);
  }
  assert.equal(errorOf(() => lex("SELECT 'a\u0000b'")).code(), "22021");
  // A lone high surrogate: the three bytes its naive UTF-8 encoding would have.
  const lone = errorOf(() => lexWithPositions("SELECT 'a\ud800b'"));
  assert.equal(lone.code(), "22021");
  assert.equal(lone.message, '22021: invalid byte sequence for encoding "UTF8": 0xed 0xa0 0x80');
  // A lone low surrogate, and a pair (a code point above U+FFFF) which is fine.
  assert.equal(errorOf(() => lex("SELECT '\udc00'")).code(), "22021");
  assert.doesNotThrow(() => lex("SELECT 'a\u{1F600}b'"));
});

test("a NUL in a text parameter is 22021 and stores nothing", () => {
  const db = memDb();
  queryOutcome(db, "CREATE TABLE t (id i32 PRIMARY KEY, v text)");
  const err = errorOf(() =>
    queryOutcome(db, "INSERT INTO t VALUES (1, $1)", [{ kind: "text", text: "a\u0000b" }]),
  );
  assert.equal(err.code(), "22021");
  assert.equal(err.message, '22021: invalid byte sequence for encoding "UTF8": 0x00');
  assert.equal(
    errorOf(() =>
      queryOutcome(db, "INSERT INTO t VALUES (1, $1)", [{ kind: "text", text: "\ud800" }]),
    ).code(),
    "22021",
  );
  const count = queryOutcome(db, "SELECT count(*) FROM t");
  assert.equal(count.kind, "query");
  assert.deepEqual(count.rows[0]![0], { kind: "int", int: 0n });
  queryOutcome(db, "INSERT INTO t VALUES (1, $1)", [{ kind: "text", text: "hé\u{1F600}" }]);
});

test("the bind-parameter index is capped at $65535", () => {
  assert.doesNotThrow(() => lex("SELECT $65535"));
  const err = errorOf(() => lex("SELECT $65536"));
  assert.equal(err.code(), "42601");
  assert.equal(err.message, "42601: parameter number out of range: $65536 (the maximum is $65535)");
  assert.equal(errorOf(() => lex("SELECT $4294967295")).code(), "42601");
  assert.equal(errorOf(() => lex("SELECT $99999999999999999999999")).code(), "42601");
});
