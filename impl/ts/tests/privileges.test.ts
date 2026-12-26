// S3 session privileges — the host-API surface (spec/design/session.md §5.3). The SQL-observable
// 42501 behavior (every table/function/DDL gate) is corpus-tested across all three cores
// (suites/session/privileges.test); these per-core tests cover what the single-statement corpus
// cannot CALL: configuring the envelope through the TS host API directly, the value-level
// Privilege/PrivilegeSet surface, the per-session independence of an additional session, and the
// introspection accessors (CLAUDE.md §10). Mirrors impl/rust/tests/privileges.rs.

import assert from "node:assert/strict";
import { test } from "node:test";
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

test("default session is fully permissive", () => {
  const db = memDb().session();
  assert.equal(db.allowDdl, true);
  assert.equal(db.privileges.isPermissive(), true);
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32)");
  db.execute("INSERT INTO t VALUES (1, 10)");
  db.execute("UPDATE t SET v = 20 WHERE id = 1");
  db.execute("DELETE FROM t WHERE id = 1");
});

test("setDefaultPrivileges makes a read-only session", () => {
  const db = memDb().session();
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32)");
  db.execute("INSERT INTO t VALUES (1, 10)");
  db.setDefaultPrivileges(PrivilegeSet.empty().with("select"));
  db.execute("SELECT v FROM t WHERE id = 1");
  assert.equal(
    code(() => db.execute("INSERT INTO t VALUES (2, 20)")),
    "42501",
  );
  assert.equal(
    code(() => db.execute("UPDATE t SET v = 0 WHERE id = 1")),
    "42501",
  );
  assert.equal(
    code(() => db.execute("DELETE FROM t WHERE id = 1")),
    "42501",
  );
});

test("grant adds and revoke wins", () => {
  const db = memDb().session();
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32)");

  db.setDefaultPrivileges(PrivilegeSet.empty());
  db.grant(PrivilegeSet.empty().with("insert"), "t");
  db.execute("INSERT INTO t VALUES (1, 10)"); // bare INSERT needs only INSERT

  // Revoking what was granted denies it (deny wins regardless of the grant).
  db.revoke(PrivilegeSet.empty().with("insert"), "t");
  assert.equal(
    code(() => db.execute("INSERT INTO t VALUES (2, 20)")),
    "42501",
  );
  assert.equal(db.privileges.allowsTable("t", "insert"), false);
});

// DELETE on each table a TRUNCATE empties, one CASCADE adds included, and no DDL permission
// (session.md §5.3).
test("TRUNCATE needs DELETE on every table it empties", () => {
  const db = memDb().session();
  db.execute("CREATE TABLE p (id i32 PRIMARY KEY)");
  db.execute("CREATE TABLE ch (id i32 PRIMARY KEY, p i32 REFERENCES p)");
  db.execute("CREATE TABLE g (id i32 PRIMARY KEY, c i32 REFERENCES ch)");
  db.execute("INSERT INTO p VALUES (1)");
  db.execute("INSERT INTO ch VALUES (1, 1)");
  db.execute("INSERT INTO g VALUES (1, 1)");
  db.setAllowDdl(false);
  db.setDefaultPrivileges(PrivilegeSet.empty().with("select"));
  db.grant(PrivilegeSet.empty().with("delete"), "p");
  db.grant(PrivilegeSet.empty().with("delete"), "ch");
  for (const sql of [
    "TRUNCATE g",
    "TRUNCATE p, ch, g",
    "TRUNCATE ch CASCADE",
    "TRUNCATE p CASCADE",
  ]) {
    assert.throws(
      () => db.execute(sql),
      (e: unknown) =>
        e instanceof EngineError &&
        e.code() === "42501" &&
        e.message.includes("permission denied for table g"),
      sql,
    );
  }
  // Without CASCADE the foreign key refuses the statement, not the envelope.
  assert.equal(
    code(() => db.execute("TRUNCATE ch")),
    "0A000",
  );
  db.grant(PrivilegeSet.empty().with("delete"), "g");
  db.execute("TRUNCATE p CASCADE");
  assert.equal(db.all("SELECT id FROM g").length, 0);
});

// UPDATE … FROM / DELETE … USING need the write privilege and SELECT on the target, whatever they
// read, and SELECT on the source (session.md §5.3).
test("a joined write needs SELECT on its target", () => {
  const db = memDb().session();
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32)");
  db.execute("CREATE TABLE u (id i32 PRIMARY KEY, w i32)");
  db.setDefaultPrivileges(PrivilegeSet.empty().with("update").with("delete"));
  db.grant(PrivilegeSet.empty().with("select"), "u");
  const joined = ["UPDATE t SET v = 1 FROM u", "DELETE FROM t USING u"];
  const denied = (sql: string): void => {
    assert.equal(
      code(() => db.execute(sql)),
      "42501",
      sql,
    );
  };
  db.execute("UPDATE t SET v = 1");
  for (const sql of joined) denied(sql);
  db.grant(PrivilegeSet.empty().with("select"), "t");
  for (const sql of joined) db.execute(sql);
  // A function in an assignment, the source, the condition or RETURNING needs EXECUTE.
  db.revoke(PrivilegeSet.empty().with("execute"), "abs");
  denied("UPDATE t SET v = abs(w) FROM u");
  denied("UPDATE t SET v = 1 FROM (SELECT abs(id) AS k FROM u) s");
  denied("DELETE FROM t USING u WHERE abs(u.id) = t.id");
  denied("DELETE FROM t USING u RETURNING abs(w)");
  db.revoke(PrivilegeSet.empty().with("select"), "u");
  for (const sql of joined) denied(sql);
});

test("allow_ddl gate is independent of table privileges", () => {
  const db = memDb().session();
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32)");
  db.setAllowDdl(false);
  assert.equal(
    code(() => db.execute("CREATE TABLE u (id i32 PRIMARY KEY)")),
    "42501",
  );
  assert.equal(
    code(() => db.execute("DROP TABLE t")),
    "42501",
  );
  db.execute("INSERT INTO t VALUES (1, 10)"); // DML untouched
});

test("function EXECUTE is revocable", () => {
  const db = memDb().session();
  assert.equal(db.privileges.allowsFunction("abs"), true);
  db.execute("SELECT abs(-5)");
  db.revoke(PrivilegeSet.empty().with("execute"), "abs");
  assert.equal(db.privileges.allowsFunction("abs"), false);
  assert.equal(
    code(() => db.execute("SELECT abs(-5)")),
    "42501",
  );
  db.execute("SELECT 1 + 2"); // the + operator is not a named function — never gated
});

test("LEAST/GREATEST carry no EXECUTE privilege", () => {
  // LEAST/GREATEST are grammar conditional expressions, not catalog functions (grammar.md §52), so
  // they carry NO EXECUTE privilege: a session that has revoked every function's EXECUTE still runs
  // them, exactly like the `+` operator above. Source branch B routed them through the function-call
  // AST, so revoking made SELECT LEAST(…) wrongly fail 42501 — this guards it.
  const db = memDb().session();
  db.revoke(PrivilegeSet.empty().with("execute"), "least");
  db.revoke(PrivilegeSet.empty().with("execute"), "greatest");
  db.execute("SELECT LEAST(3, 1, 2), GREATEST(3, 1, 2)"); // must not throw 42501
});

test("an additional session carries its own envelope", () => {
  // db.session(opts) mints an independent session over a shared Database core (§2.4): a restricted
  // one rejects a write a permissive session still allows, and they share committed storage through
  // the core (§2.1/§5.3) — each owns its envelope, no swap.
  const db = memDb();
  const a = db.session({});
  a.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32)");

  const restricted = db.session({ defaultPrivileges: PrivilegeSet.empty().with("select") });
  restricted.execute("SELECT * FROM t"); // read allowed
  assert.equal(
    code(() => restricted.execute("INSERT INTO t VALUES (1, 10)")),
    "42501",
  );

  // The permissive session is unaffected — it still writes.
  a.execute("INSERT INTO t VALUES (1, 10)");

  // A grant on the additional session lifts the restriction for it alone.
  restricted.grant(PrivilegeSet.empty().with("insert"), "t");
  restricted.execute("INSERT INTO t VALUES (2, 20)");
});

test("a missing object is 42P01, not authorization", () => {
  const db = memDb().session();
  db.setDefaultPrivileges(PrivilegeSet.empty());
  assert.equal(
    code(() => db.execute("SELECT * FROM does_not_exist")),
    "42P01",
  );
});
