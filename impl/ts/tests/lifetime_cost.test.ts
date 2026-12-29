// S4 session lifetime cost budget — the host-API surface (spec/design/session.md §5.4). The
// SQL-observable 54P02 schedule (in-flight abort + admission rejection) is corpus-tested across all
// three cores (suites/session/lifetime_cost.test); these per-core tests cover what the single-session
// corpus cannot CALL or OBSERVE: the cumulative-cost gauge (lifetimeCost), the budget setters, that
// the cumulative is SESSION state not snapshot state (it does not roll back with a transaction), the
// exact partial cost an aborted statement leaves, the precise 54P01-vs-54P02 precedence (and its
// exact tie), and an additional session's independent budget. Mirrors impl/rust/tests/lifetime_cost.rs.

import assert from "node:assert/strict";
import { test } from "node:test";
import { LifetimeBudget, Meter } from "../src/cost.ts";
import { EngineError, PrivilegeSet } from "../src/tooling.ts";
import { memDb } from "./mem_db.ts";

function code(fn: () => unknown): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  throw new Error("expected an error, got none");
}

// COST5 costs 5: the uncorrelated subquery's 1 row_produced, 3 operator_eval for the `+`s, and 1
// row_produced. The subquery keeps the chain from folding to a constant at plan time (planner.md §3.7).
const COST5 = "SELECT (SELECT 1) + 1 + 1 + 1";

test("crossing the number boundary preserves exact debits, saturation and rewinds", () => {
  const safe = BigInt(Number.MAX_SAFE_INTEGER);
  const max = (1n << 63n) - 1n;
  const life = new LifetimeBudget(safe + 4n);
  const meter = new Meter(life.limit, life);
  meter.charge(safe);
  meter.guard();
  const mark = meter.mark();
  meter.chargeGuard(2n);
  assert.equal(meter.accrued, safe + 2n);
  assert.equal(life.total, safe + 2n);
  assert.equal(meter.headroom(), 2n);
  assert.equal(meter.pendingTrips(1n), false);
  assert.equal(meter.pendingTrips(2n), true);
  assert.equal(
    code(() => meter.chargeGuard(3n)),
    "54P01",
  );
  assert.equal(meter.accrued, safe + 4n);
  assert.equal(life.total, safe + 4n);
  meter.rewind(mark);
  meter.charge(1n);
  assert.equal(meter.accrued, safe + 1n);
  assert.equal(life.total, safe + 1n);

  const unlimited = new Meter(0n, new LifetimeBudget());
  unlimited.charge(safe + 2n);
  assert.equal(unlimited.accrued, safe + 2n);
  unlimited.refund(3n);
  assert.equal(unlimited.accrued, safe - 1n);
  unlimited.charge(max);
  assert.equal(unlimited.accrued, max);
  assert.equal(unlimited.lifetime!.total, max);
  unlimited.guard();
});

test("other meters, nested work and changes to a shared limit are visible immediately", () => {
  const safe = BigInt(Number.MAX_SAFE_INTEGER);
  const life = new LifetimeBudget(safe + 5n);
  const outer = new Meter(10n, life);
  const other = new Meter(0n, life);
  other.charge(safe);
  outer.charge(1n);
  other.charge(1n);
  outer.chargeNested(1n);
  assert.equal(outer.accrued, 2n);
  assert.equal(life.total, safe + 2n);
  assert.equal(outer.headroom(), 3n);
  life.limit = safe + 3n;
  assert.equal(outer.pendingTrips(1n), true);
  assert.equal(
    code(() => outer.chargeGuard(2n)),
    "54P02",
  );
  assert.equal(outer.accrued, 3n);
  assert.equal(
    code(() => other.guard()),
    "54P02",
  );
  life.limit = 0n;
  outer.guard();
  outer.limit = 4n;
  outer.charge(2n);
  assert.equal(life.total, safe + 4n);
  assert.equal(
    code(() => outer.guard()),
    "54P01",
  );
});

test("default session has no budget but tracks the cumulative", () => {
  // A fresh session is unlimited (budget 0) yet still TRACKS the cumulative cost — the gauge is
  // always readable (§5.4), it just never aborts.
  const db = memDb().session();
  assert.equal(db.lifetimeMaxCost(), 0n);
  assert.equal(db.lifetimeCost(), 0n);
  db.execute("SELECT 1"); // cost 1
  assert.equal(db.lifetimeCost(), 1n);
  db.execute(COST5); // cost 5
  assert.equal(db.lifetimeCost(), 6n);
});

test("budget aborts in flight then rejects at admission", () => {
  // Set a budget of 3. The cumulative builds across statements; the one that drives it to the budget
  // aborts 54P02 mid-flight, and every further statement is then rejected 54P02 at admission.
  const db = memDb().session();
  db.setLifetimeMaxCost(3n);
  assert.equal(db.lifetimeMaxCost(), 3n);
  db.execute("SELECT 1"); // cumulative 1
  db.execute("SELECT 1"); // cumulative 2
  // The third SELECT 1 drives the cumulative to 3 and aborts 54P02; its partial cost counts, so the
  // cumulative is now exactly the budget.
  assert.equal(
    code(() => db.execute("SELECT 1")),
    "54P02",
  );
  assert.equal(db.lifetimeCost(), 3n);
  // Spent: every further statement is rejected at admission — even a trivial one, even a write.
  assert.equal(
    code(() => db.execute("SELECT 1")),
    "54P02",
  );
  assert.equal(
    code(() => db.execute("CREATE TABLE t (id i32 PRIMARY KEY)")),
    "54P02",
  );
});

test("partial cost of an aborted statement counts", () => {
  // A single statement larger than the whole budget aborts mid-flight, and the partial work it did
  // (up to the budget) still counts — the cumulative lands exactly at the budget (unit charges are 1).
  const db = memDb().session();
  db.setLifetimeMaxCost(3n);
  assert.equal(
    code(() => db.execute(COST5)),
    "54P02",
  ); // would cost 5; aborts at 3
  assert.equal(db.lifetimeCost(), 3n);
});

test("the cumulative is session state and does not roll back", () => {
  // The cumulative is SESSION state, not snapshot state (§5.4): a ROLLBACK undoes a statement's DATA
  // effects but NOT the compute it spent. Run work inside an explicit block, roll it back, and the
  // cumulative still reflects every statement's cost.
  const db = memDb().session();
  db.execute("BEGIN");
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32)");
  db.execute("INSERT INTO t VALUES (1, 10)");
  db.execute(COST5); // cost 5
  const beforeRollback = db.lifetimeCost();
  assert.ok(beforeRollback >= 5n, "cumulative should include the block's cost");
  db.execute("ROLLBACK");
  // The table is gone (data rolled back) but the cumulative is unchanged (compute was spent).
  assert.equal(db.lifetimeCost(), beforeRollback);
  assert.equal(
    code(() => db.execute("SELECT v FROM t")),
    "42P01",
  ); // table really did roll back
  // And the cumulative keeps building from there.
  db.execute("SELECT 1");
  assert.equal(db.lifetimeCost(), beforeRollback + 1n);
});

test("a statement aborts at whichever ceiling it reaches first", () => {
  // maxCost (54P01) and lifetimeMaxCost (54P02) compose: a statement aborts at whichever it reaches
  // first. With the per-statement ceiling tight and the budget far, the per-statement ceiling wins
  // (54P01) — and its partial cost still counts toward the session budget.
  const db = memDb().session();
  db.setLifetimeMaxCost(1000n);
  db.setMaxCost(3n);
  assert.equal(
    code(() => db.execute(COST5)),
    "54P01",
  ); // max_cost 3 before the far budget
  assert.equal(db.lifetimeCost(), 3n); // the 54P01 partial counted toward the session

  // Now the session budget is the nearer ceiling: a tight budget, the per-statement ceiling far.
  const db2 = memDb().session();
  db2.setLifetimeMaxCost(3n);
  db2.setMaxCost(1000n);
  assert.equal(
    code(() => db2.execute(COST5)),
    "54P02",
  ); // the budget is reached first
});

test("an exact tie breaks to the per-statement ceiling", () => {
  // When both ceilings are reached at the very same accrued value, the inner per-statement ceiling
  // wins the tie (54P01) — the documented, deterministic, cross-core tie rule (§5.4, cost.ts guard).
  const db = memDb().session();
  db.setLifetimeMaxCost(3n);
  db.setMaxCost(3n);
  assert.equal(
    code(() => db.execute(COST5)),
    "54P01",
  );
});

test("an additional session carries its own budget", () => {
  // db.session(opts) mints an independent session with its own cumulative + budget (§2.1/§2.4/§5.4):
  // a budgeted additional session aborts at its budget while a permissive one keeps running, and the
  // two cumulatives are independent (each session owns its envelope).
  const db = memDb();
  const a = db.session({});
  a.execute("SELECT 1"); // a's cumulative 1

  const budgeted = db.session({ lifetimeMaxCost: 2n });
  budgeted.execute("SELECT 1"); // its cumulative 1
  // Its second statement drives its own budget to 2 and aborts 54P02 — independent of a.
  assert.equal(
    code(() => budgeted.execute("SELECT 1")),
    "54P02",
  );
  assert.equal(budgeted.lifetimeCost(), 2n);

  // a is untouched by the additional session's budget — it still runs, and its cumulative reflects
  // only its own statements.
  assert.equal(a.lifetimeCost(), 1n);
  a.execute("SELECT 1");
  assert.equal(a.lifetimeCost(), 2n);
});

test("admission is checked before existence and privileges", () => {
  // The budget admission check runs ahead of privileges AND existence (§5.4): once a session is
  // exhausted, even a query naming a missing table is 54P02, not 42P01 — nothing runs.
  const db = memDb().session();
  db.setLifetimeMaxCost(1n);
  // SELECT 1 costs 1, reaching the budget — it aborts 54P02 (and spends the budget).
  assert.equal(
    code(() => db.execute("SELECT 1")),
    "54P02",
  );
  // Now exhausted: a missing table is rejected at admission (54P02) before the 42P01 existence check,
  // and likewise a restricted privilege envelope is never consulted.
  db.setDefaultPrivileges(PrivilegeSet.empty().with("select"));
  assert.equal(
    code(() => db.execute("SELECT * FROM does_not_exist")),
    "54P02",
  );
});
