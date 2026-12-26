package jed

// S3 session privileges — the host-API surface (spec/design/session.md §5.3). The SQL-observable
// 42501 behavior (every table/function/DDL gate) is corpus-tested across all three cores
// (suites/session/privileges.test); these per-core tests cover what the single-statement corpus
// cannot CALL: configuring the envelope through the Go host API directly, the value-level
// Privilege/PrivilegeSet surface, the per-session independence of an additional session, and the
// introspection accessors (CLAUDE.md §10). Mirrors impl/rust/tests/privileges.rs.

import (
	"strings"
	"testing"
)

func privCode(t *testing.T, db dbHandle, sql string) string {
	t.Helper()
	_, err := queryOutcome(db, sql, nil)
	return sessCode(t, err)
}

func TestDefaultSessionIsFullyPermissive(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	if !db.AllowDDL() {
		t.Fatal("default session should allow DDL")
	}
	if !db.Privileges().IsPermissive() {
		t.Fatal("default session should be fully permissive")
	}
	sessExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	sessExec(t, db, "INSERT INTO t VALUES (1, 10)")
	sessExec(t, db, "UPDATE t SET v = 20 WHERE id = 1")
	sessExec(t, db, "DELETE FROM t WHERE id = 1")
}

func TestSetDefaultPrivilegesMakesAReadOnlySession(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	sessExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	sessExec(t, db, "INSERT INTO t VALUES (1, 10)")
	db.SetDefaultPrivileges(PrivSetEmpty.With(PrivSelect))
	sessExec(t, db, "SELECT v FROM t WHERE id = 1")
	if got := privCode(t, db, "INSERT INTO t VALUES (2, 20)"); got != "42501" {
		t.Fatalf("insert: want 42501, got %s", got)
	}
	if got := privCode(t, db, "UPDATE t SET v = 0 WHERE id = 1"); got != "42501" {
		t.Fatalf("update: want 42501, got %s", got)
	}
	if got := privCode(t, db, "DELETE FROM t WHERE id = 1"); got != "42501" {
		t.Fatalf("delete: want 42501, got %s", got)
	}
}

// TestQueryPathEnforcesSelectPrivilege locks the §13 safety fix that made Query a total-AND-safe seam
// (gateReadLanes). A SELECT served by the lazy streaming lane (here a PK point lookup) used to bypass
// the privilege envelope entirely — it never reached the materialized dispatch where checkPrivileges
// lives — so a restricted session could read a table it held no SELECT on through the ergonomic Query
// path. The corpus drives this via the harness's Query re-plumb; this pins it at the Go host surface.
func TestQueryPathEnforcesSelectPrivilege(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	sessExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	sessExec(t, db, "INSERT INTO t VALUES (1, 10)")
	db.SetDefaultPrivileges(PrivSetEmpty) // no SELECT
	rows, err := db.queryValues("SELECT v FROM t WHERE id = 1", nil)
	if err == nil {
		_ = rows.Close()
		t.Fatal("SELECT via the streaming Query path without SELECT privilege should be 42501, got rows")
	}
	if got := sessCode(t, err); got != "42501" {
		t.Fatalf("want 42501, got %s", got)
	}
}

func TestGrantAddsAndRevokeWins(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	sessExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")

	db.SetDefaultPrivileges(PrivSetEmpty)
	db.Grant(PrivSetEmpty.With(PrivInsert), "t")
	sessExec(t, db, "INSERT INTO t VALUES (1, 10)") // bare INSERT needs only INSERT

	// Revoking what was granted denies it (deny wins regardless of the grant).
	db.Revoke(PrivSetEmpty.With(PrivInsert), "t")
	if got := privCode(t, db, "INSERT INTO t VALUES (2, 20)"); got != "42501" {
		t.Fatalf("want 42501, got %s", got)
	}
	if db.Privileges().AllowsTable("t", PrivInsert) {
		t.Fatal("revoke should win over grant")
	}
}

// TestTruncateNeedsDeleteOnEveryTableItEmpties: DELETE on each table, one CASCADE adds included, and
// no DDL permission (session.md §5.3).
func TestTruncateNeedsDeleteOnEveryTableItEmpties(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	sessExec(t, db, "CREATE TABLE p (id i32 PRIMARY KEY)")
	sessExec(t, db, "CREATE TABLE ch (id i32 PRIMARY KEY, p i32 REFERENCES p)")
	sessExec(t, db, "CREATE TABLE g (id i32 PRIMARY KEY, c i32 REFERENCES ch)")
	sessExec(t, db, "INSERT INTO p VALUES (1)")
	sessExec(t, db, "INSERT INTO ch VALUES (1, 1)")
	sessExec(t, db, "INSERT INTO g VALUES (1, 1)")
	db.SetAllowDDL(false)
	db.SetDefaultPrivileges(PrivSetEmpty.With(PrivSelect))
	db.Grant(PrivSetEmpty.With(PrivDelete), "p")
	db.Grant(PrivSetEmpty.With(PrivDelete), "ch")
	for _, sql := range []string{"TRUNCATE g", "TRUNCATE p, ch, g", "TRUNCATE ch CASCADE", "TRUNCATE p CASCADE"} {
		_, err := queryOutcome(db, sql, nil)
		if got := sessCode(t, err); got != "42501" {
			t.Fatalf("%s: want 42501, got %s", sql, got)
		}
		if !strings.Contains(err.Error(), "permission denied for table g") {
			t.Fatalf("%s: denied for the wrong table: %v", sql, err)
		}
	}
	// Without CASCADE the foreign key refuses the statement, not the envelope.
	if got := privCode(t, db, "TRUNCATE ch"); got != "0A000" {
		t.Fatalf("want 0A000, got %s", got)
	}
	db.Grant(PrivSetEmpty.With(PrivDelete), "g")
	sessExec(t, db, "TRUNCATE p CASCADE")
	if n := len(queryRows(t, db, "SELECT id FROM g")); n != 0 {
		t.Fatalf("want an empty g, got %d rows", n)
	}
}

// TestJoinedWriteNeedsSelectOnTarget: UPDATE … FROM / DELETE … USING need the write privilege and
// SELECT on the target, whatever they read, and SELECT on the source (session.md §5.3).
func TestJoinedWriteNeedsSelectOnTarget(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	sessExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	sessExec(t, db, "CREATE TABLE u (id i32 PRIMARY KEY, w i32)")
	db.SetDefaultPrivileges(PrivSetEmpty.With(PrivUpdate).With(PrivDelete))
	db.Grant(PrivSetEmpty.With(PrivSelect), "u")
	joined := []string{"UPDATE t SET v = 1 FROM u", "DELETE FROM t USING u"}
	sessExec(t, db, "UPDATE t SET v = 1")
	for _, sql := range joined {
		if got := privCode(t, db, sql); got != "42501" {
			t.Fatalf("%s without SELECT on the target: want 42501, got %s", sql, got)
		}
	}
	db.Grant(PrivSetEmpty.With(PrivSelect), "t")
	for _, sql := range joined {
		sessExec(t, db, sql)
	}
	// A function in an assignment, the source, or the condition needs EXECUTE.
	db.Revoke(PrivSetEmpty.With(PrivExecute), "abs")
	for _, sql := range []string{
		"UPDATE t SET v = abs(w) FROM u",
		"UPDATE t SET v = 1 FROM (SELECT abs(id) AS k FROM u) s",
		"DELETE FROM t USING u WHERE abs(u.id) = t.id",
		"DELETE FROM t USING u RETURNING abs(w)",
	} {
		if got := privCode(t, db, sql); got != "42501" {
			t.Fatalf("%s without EXECUTE: want 42501, got %s", sql, got)
		}
	}
	db.Revoke(PrivSetEmpty.With(PrivSelect), "u")
	for _, sql := range joined {
		if got := privCode(t, db, sql); got != "42501" {
			t.Fatalf("%s without SELECT on the source: want 42501, got %s", sql, got)
		}
	}
}

func TestAllowDDLGateIsIndependentOfTablePrivileges(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	sessExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	db.SetAllowDDL(false)
	if got := privCode(t, db, "CREATE TABLE u (id i32 PRIMARY KEY)"); got != "42501" {
		t.Fatalf("create: want 42501, got %s", got)
	}
	if got := privCode(t, db, "DROP TABLE t"); got != "42501" {
		t.Fatalf("drop: want 42501, got %s", got)
	}
	sessExec(t, db, "INSERT INTO t VALUES (1, 10)") // DML untouched
}

func TestFunctionExecuteIsRevocable(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	if !db.Privileges().AllowsFunction("abs") {
		t.Fatal("functions should default to EXECUTE on all")
	}
	sessExec(t, db, "SELECT abs(-5)")
	db.Revoke(PrivSetEmpty.With(PrivExecute), "abs")
	if db.Privileges().AllowsFunction("abs") {
		t.Fatal("EXECUTE on abs should be revoked")
	}
	if got := privCode(t, db, "SELECT abs(-5)"); got != "42501" {
		t.Fatalf("want 42501, got %s", got)
	}
	sessExec(t, db, "SELECT 1 + 2") // the + operator is not a named function — never gated
}

func TestLeastGreatestCarryNoExecutePrivilege(t *testing.T) {
	// LEAST/GREATEST are grammar conditional expressions, not catalog functions (grammar.md §52),
	// so they carry NO EXECUTE privilege: a session that has revoked every function's EXECUTE still
	// runs them, exactly like the `+` operator above. Source branch B routed them through the
	// function-call AST, so revoking made SELECT LEAST(…) wrongly fail 42501 — this guards it.
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	db.Revoke(PrivSetEmpty.With(PrivExecute), "least")
	db.Revoke(PrivSetEmpty.With(PrivExecute), "greatest")
	out, err := queryOutcome(db, "SELECT LEAST(3, 1, 2), GREATEST(3, 1, 2)", nil)
	if err != nil {
		t.Fatalf("LEAST/GREATEST must not require function EXECUTE: %v", err)
	}
	if out.Rows[0][0].num != 1 || out.Rows[0][1].num != 3 {
		t.Fatalf("got %v want [[1 3]]", out.Rows)
	}
}

func TestAnAdditionalSessionCarriesItsOwnEnvelope(t *testing.T) {
	t.Parallel()
	// db.Session(opts) mints an independent session over a shared Database core (§2.4): a restricted
	// one rejects a write a permissive session still allows, and they share committed storage through
	// the core (§2.1/§5.3) — each owns its envelope, no swap.
	db := memDB()
	a := mustSession(db, SessionOptions{})
	if _, err := queryOutcome(a, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)", nil); err != nil {
		t.Fatal(err)
	}

	readOnly := PrivSetEmpty.With(PrivSelect)
	restricted := mustSession(db, SessionOptions{DefaultPrivileges: &readOnly})
	if _, err := queryOutcome(restricted, "SELECT * FROM t", nil); err != nil {
		t.Fatalf("read should be allowed on the restricted session: %v", err)
	}
	if _, err := queryOutcome(restricted, "INSERT INTO t VALUES (1, 10)", nil); sessCode(t, err) != "42501" {
		t.Fatalf("write should be 42501 on the restricted session")
	}

	// The permissive session is unaffected — it still writes.
	if _, err := queryOutcome(a, "INSERT INTO t VALUES (1, 10)", nil); err != nil {
		t.Fatal(err)
	}

	// A grant on the additional session lifts the restriction for it alone.
	restricted.Grant(PrivSetEmpty.With(PrivInsert), "t")
	if _, err := queryOutcome(restricted, "INSERT INTO t VALUES (2, 20)", nil); err != nil {
		t.Fatalf("insert should be allowed after grant on the restricted session: %v", err)
	}
}

// TestDropListNeedsBothPermissions: a DROP list needs allow_ddl if any name in it is persistent, a
// missing one included, and allow_temp_ddl if any is temporary (temp-tables.md §5).
func TestDropListNeedsBothPermissions(t *testing.T) {
	t.Parallel()
	db := memDB()
	setup := mustSession(db, SessionOptions{})
	for _, sql := range []string{
		"CREATE TABLE p (id i32 PRIMARY KEY, a i32)",
		"CREATE INDEX p_a ON p (a)",
		"CREATE VIEW p_v AS SELECT id FROM p",
		"CREATE MATERIALIZED VIEW p_m AS SELECT id FROM p",
		"CREATE SEQUENCE p_s",
	} {
		sessExec(t, setup, sql)
	}
	open := func(allowDDL, allowTempDDL bool) dbHandle {
		s := mustSession(db, SessionOptions{})
		for _, sql := range []string{
			"CREATE TEMP TABLE t (id i32 PRIMARY KEY, a i32)",
			"CREATE INDEX t_a ON t (a)",
			"CREATE TEMP VIEW t_v AS SELECT 1 AS x",
			"CREATE TEMP TABLE q (id serial)",
		} {
			sessExec(t, s, sql)
		}
		s.SetAllowDDL(allowDDL)
		s.SetAllowTempDDL(allowTempDDL)
		return s
	}
	refused := func(s dbHandle, sql string) bool {
		_, err := queryOutcome(s, sql, nil)
		var ee *EngineError
		return asEngineError(err, &ee) && ee.Code() == "42501"
	}
	for _, c := range []struct {
		sql              string
		persistent, temp bool
	}{
		{"DROP TABLE t, p", true, true},
		{"DROP TABLE p, t", true, true},
		{"DROP TABLE IF EXISTS t, missing", true, true},
		{"DROP TABLE missing", true, false},
		{"DROP TABLE t", false, true},
		{"DROP VIEW t_v, p_v", true, true},
		{"DROP VIEW IF EXISTS temp.missing", false, true},
		{"DROP VIEW IF EXISTS temp.missing, missing", true, true},
		{"DROP MATERIALIZED VIEW IF EXISTS p_m, temp.missing", true, true},
		{"DROP SEQUENCE p_s, q_id_seq", true, true},
		{"DROP SEQUENCE q_id_seq", false, true},
		{"DROP INDEX t_a, p_a", true, true},
		{"DROP INDEX IF EXISTS t_a, missing", true, true},
		{"DROP INDEX temp.missing", false, true},
	} {
		if got := refused(open(true, false), c.sql); got != c.temp {
			t.Errorf("%s with allow_ddl alone: refused %v, want %v", c.sql, got, c.temp)
		}
		if got := refused(open(false, true), c.sql); got != c.persistent {
			t.Errorf("%s with allow_temp_ddl alone: refused %v, want %v", c.sql, got, c.persistent)
		}
	}
	sessExec(t, open(true, true), "DROP TABLE t, p CASCADE")
}

func TestMissingObjectIs42P01NotAuthorization(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	db.SetDefaultPrivileges(PrivSetEmpty)
	if got := privCode(t, db, "SELECT * FROM does_not_exist"); got != "42P01" {
		t.Fatalf("want 42P01 (existence before authorization), got %s", got)
	}
}
