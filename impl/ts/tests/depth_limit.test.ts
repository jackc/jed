// Expression / query nesting-depth limit (CLAUDE.md §13; spec/design/cost.md §7). The §13
// native-stack-safety gate: the recursive-descent parser and the resolve/eval walks recurse to a
// statement's nesting depth, so deeply-nested untrusted input would overflow the call stack BEFORE
// the cost meter runs — 54P01 cannot catch it (in this core an overflow is a V8 RangeError: catchable,
// but not an engine error with a SQLSTATE). A fixed MAX_EXPR_DEPTH checked in the parser throws 54001 (statement_too_complex)
// instead. The conformance corpus (spec/conformance/suites/resource/depth_limit.test) pins the
// cross-core boundary; this exercises the per-vector boundary and that the abort is max_cost-blind.

import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import { test } from "node:test";
import { EngineError, type Session } from "../src/tooling.ts";
import type { Handle } from "./util.ts";
import { MAX_EXPR_DEPTH, parseSQL } from "../src/parser.ts";
import { memDb } from "./mem_db.ts";

function depthDB(): Session {
  const db = memDb().session();
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32)");
  db.execute("INSERT INTO t VALUES (1, 1)");
  return db;
}

// codeOf returns the SQLSTATE of running sql, or "ok" if it succeeded.
function codeOf(db: Handle, sql: string): string {
  try {
    db.execute(sql);
    return "ok";
  } catch (e) {
    return e instanceof EngineError ? e.code() : `non-engine:${e}`;
  }
}

// depthChain builds `1 + 1 + … + 1` with n `+` operators over one row; its parsed depth is n+1.
function depthChain(n: number): string {
  return "SELECT " + "1 + ".repeat(n) + "1 FROM t";
}

test("the depth limit is generous (256)", () => {
  // Far above any realistic query, so ordinary SQL is never rejected (spec/design/cost.md §7).
  assert.strictEqual(MAX_EXPR_DEPTH, 256);
});

test("a deep operator chain aborts with 54001", () => {
  const db = depthDB();
  // One level past the limit aborts at parse time (the additive loop's counter, O(1) stack).
  assert.strictEqual(codeOf(db, depthChain(MAX_EXPR_DEPTH)), "54001");
  assert.strictEqual(codeOf(db, depthChain(MAX_EXPR_DEPTH * 4)), "54001");
  // A moderately-nested expression still evaluates end to end.
  assert.strictEqual(codeOf(db, depthChain(64)), "ok");
});

test("the exact boundary is MAX_EXPR_DEPTH", () => {
  // Pin the precise accept/reject boundary at the parser (where the 54001 is raised): a `1+1+…`
  // chain parses with O(1) parser stack, so MAX_EXPR_DEPTH-1 levels parse fine and MAX_EXPR_DEPTH
  // is the first rejected depth. This is the cross-core contract the corpus mirrors.
  assert.doesNotThrow(() => parseSQL(depthChain(MAX_EXPR_DEPTH - 1)));
  assert.throws(
    () => parseSQL(depthChain(MAX_EXPR_DEPTH)),
    // A program limit is not a mistake at a place: no Position (spec/design/error-fields.md §10.2).
    (e: unknown) => e instanceof EngineError && e.code() === "54001" && e.position === undefined,
  );
});

test("the abort is independent of max_cost", () => {
  // The overflow this guards strikes during PARSE, before the meter runs — so even an unlimited (or
  // tiny) ceiling cannot let a stack-busting statement through (CLAUDE.md §13).
  const db = depthDB();
  db.setMaxCost(0n); // unlimited
  assert.strictEqual(codeOf(db, depthChain(MAX_EXPR_DEPTH * 8)), "54001");
  db.setMaxCost(1n); // tightest possible ceiling
  assert.strictEqual(codeOf(db, depthChain(MAX_EXPR_DEPTH * 8)), "54001");
});

test("every nesting vector aborts, not crashes", () => {
  // Each recursion vector — nested parens, ARRAY, NOT, unary minus, scalar subqueries, postfix
  // casts, and UNION chains — is bounded by the same counter and returns 54001 deterministically
  // rather than overflowing the native stack. n well past the limit for each.
  const db = depthDB();
  const n = MAX_EXPR_DEPTH * 2;
  const vectors = [
    `SELECT ${"(".repeat(n)}1${")".repeat(n)} FROM t`,
    `SELECT ${"ARRAY[".repeat(n)}1${"]".repeat(n)} FROM t`,
    `SELECT ${"NOT ".repeat(n)}true FROM t`,
    `SELECT ${"- ".repeat(n)}1 FROM t`,
    `SELECT ${"@ ".repeat(n)}1 FROM t`,
    `SELECT ${Array(n + 1)
      .fill("1")
      .join(" <-> ")} FROM t`,
    `SELECT ${Array(n + 1)
      .fill("1")
      .join(" ^ ")} FROM t`,
    `SELECT ${"(SELECT ".repeat(n)}1${")".repeat(n)} FROM t`,
    `SELECT 1${"::int4".repeat(n)} FROM t`,
    `SELECT 1${" UNION ALL SELECT 1".repeat(n)}`,
  ];
  for (const sql of vectors) {
    assert.strictEqual(
      codeOf(db, sql),
      "54001",
      `a ${n}-deep vector should be 54001: ${sql.slice(0, 40)}…`,
    );
  }
});

test("deep nesting in WHERE and CHECK is bounded", () => {
  // The guard sits in the parser, so it protects every clause holding an expression — WHERE and a
  // CHECK constraint included (these reach the pre-resolve structural walks, which the parser bound
  // keeps shallow).
  const db = depthDB();
  const pred = "1 + ".repeat(MAX_EXPR_DEPTH + 2) + "1";
  assert.strictEqual(codeOf(db, `SELECT v FROM t WHERE ${pred} = 0`), "54001");
  assert.strictEqual(codeOf(db, `CREATE TABLE u (a i32 CHECK (${pred} > 0))`), "54001");
});

// STACK_BUDGET_KB is the V8 stack (`node --stack-size`, in KB) within which every statement at the
// depth limit parses, plans, and executes, and every one past it is rejected (spec/design/cost.md
// §7.1). V8's default is ~984 KB.
const STACK_BUDGET_KB = 512;

test("every nesting vector fits the stack budget", () => {
  // Each shape runs at its deepest accepted depth, and is rejected 54001 past it, in a child Node
  // with exactly the budgeted stack — so the bound does not depend on this process's stack. A
  // RangeError (stack overflow) there reports as "overflow".
  const child = fileURLToPath(new URL("./depth_stack_child.ts", import.meta.url));
  const r = spawnSync(process.execPath, [`--stack-size=${STACK_BUDGET_KB}`, child], {
    encoding: "utf8",
  });
  assert.strictEqual(r.status, 0, r.stderr);
  const results = r.stdout
    .trim()
    .split("\n")
    .map(
      (line) =>
        JSON.parse(line) as {
          name: string;
          depth: number;
          deepest: string;
          want?: string;
          past: string;
        },
    );
  assert.ok(results.length >= 35, `only ${results.length} shapes ran`);
  for (const { name, depth, deepest, want, past } of results) {
    assert.strictEqual(deepest, want ?? "ok", `${name} at depth ${depth}`);
    assert.strictEqual(past, "54001", `${name} past the limit`);
    // A written subquery or subscript level takes two counted levels (the expression and the query
    // or index inside it), so those chains stop near MAX_EXPR_DEPTH / 2.
    assert.ok(depth >= MAX_EXPR_DEPTH / 2 - 1, `${name} reached only depth ${depth}`);
  }
});

test("a long IN list fits the stack budget", () => {
  // An IN list has no element cap (spec/design/cost.md §7f): it resolves to one flat node, so no walk
  // descends once per element. A list far longer than any nesting limit — on a bound column, so it
  // neither folds nor lowers to a point set, and on the primary key, so it does — plans, estimates,
  // renders and evaluates in a child Node with the budgeted stack, each statement in linear time.
  const child = fileURLToPath(new URL("./depth_stack_child.ts", import.meta.url));
  const args = [`--stack-size=${STACK_BUDGET_KB}`, child, "long in list"];
  const r = spawnSync(process.execPath, args, { encoding: "utf8" });
  assert.strictEqual(r.status, 0, r.stderr);
  const results = r.stdout
    .trim()
    .split("\n")
    .map((line) => JSON.parse(line) as { sql: string; code: string; ms: number });
  assert.strictEqual(results.length, 4);
  // Each statement takes about 2 s of CPU or less (EXPLAIN, over both 200 000-element lists, is the
  // longest; GC threads count too). The child reports CPU time, not wall time, so a loaded gate does
  // not stretch it; the bound is still loose, as a walk quadratic in the list length takes minutes.
  for (const { sql, code, ms } of results) {
    assert.strictEqual(code, "ok", sql);
    assert.ok(ms < 15_000, `${sql} took ${ms} ms`);
  }
});
