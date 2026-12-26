// PostgreSQL spellings whose SQL behavior the corpus covers (suites/expr/escape_string.test,
// expr/is_boolean.test, expr/trim.test, ddl/drop_index_if_exists.test, query/select_star_items.test):
// here is what a corpus record cannot state — error positions, stored text, EXPLAIN text, and the
// result rows of a plan the corpus reads only through its cost.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Engine, EngineError, execute, loadEngine, toImage } from "../src/tooling.ts";
import { intValue, render, type Value } from "../src/value.ts";
import { dbWith, errCode, query } from "./util.ts";

function failure(sql: string): [string, number | undefined] {
  try {
    query(dbWith([]), sql);
  } catch (e) {
    if (e instanceof EngineError) return [e.code(), e.position];
    throw e;
  }
  throw new Error("expected an error: " + sql);
}

test("an escape string's error is located at the escape", () => {
  assert.deepStrictEqual(failure("SELECT E'ab\\u12'"), ["22025", 12]);
  assert.deepStrictEqual(failure("SELECT E'ab\\U00110000'"), ["42601", 12]);
  assert.deepStrictEqual(failure("SELECT E'ab\\uDE00'"), ["42601", 12]);
  // A high surrogate no low one completes: at what follows it.
  assert.deepStrictEqual(failure("SELECT E'\\uD83Dx'"), ["42601", 16]);
  assert.deepStrictEqual(failure("SELECT E'\\uD83D\\u0000'"), ["42601", 16]);
});

test("stored text renders an escape string as the plain string it decodes to", () => {
  const db = dbWith(["CREATE TABLE t (id i32 PRIMARY KEY, a text CHECK (a <> E'it\\'s\\x41'))"]);
  assert.equal(db.table("t")!.checks[0]!.exprText, "a <> 'it''sA'");
});

test("renaming a column leaves the keywords of an expression's own syntax", () => {
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, unknown boolean, leading text, " +
      "CHECK (unknown IS NOT UNKNOWN), CHECK (trim(LEADING 'x' FROM leading) <> 'q'))",
    "ALTER TABLE t RENAME COLUMN unknown TO u",
    "ALTER TABLE t RENAME COLUMN leading TO l",
  ]);
  assert.deepStrictEqual(
    db.table("t")!.checks.map((c) => c.exprText),
    ["trim ( leading 'x' from \"l\" ) <> 'q'", '"u" is not unknown'],
  );
});

test("a boolean test renders in EXPLAIN", () => {
  const db = dbWith(["CREATE TABLE t (id i32 PRIMARY KEY, f boolean)"]);
  const lines = query(db, "EXPLAIN (VERBOSE) SELECT id FROM t WHERE f IS NOT UNKNOWN")
    .map((r) => r.join(" "))
    .join("\n");
  assert.match(lines, /filter=\(#1 is not unknown\)/);
});

test("DROP INDEX is all or nothing across the main and temporary databases", () => {
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, a i32)",
    "CREATE TEMP TABLE s (id i32 PRIMARY KEY, a i32)",
    "CREATE INDEX t_a ON t (a)",
    "CREATE INDEX s_a ON s (a)",
  ]);
  assert.equal(
    errCode(() => db.execute("DROP INDEX t_a, s_a, nope")),
    "42704",
  );
  assert.equal(
    errCode(() => db.execute("DROP INDEX IF EXISTS t_a, s_a, nope, t")),
    "42809",
  );
  db.execute("DROP INDEX IF EXISTS t_a, temp.s_a, s_a, nope");
  assert.equal(
    errCode(() => db.execute("DROP INDEX t_a")),
    "42704",
  );
  assert.equal(
    errCode(() => db.execute("DROP INDEX s_a")),
    "42704",
  );
});

test("lag that may look forward reads past the LIMIT prefix", () => {
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, off i32)",
    "INSERT INTO t VALUES (1, -2), (2, -1), (3, 0)",
  ]);
  const rows = (offset: string) =>
    query(db, `SELECT lag(id, ${offset}) OVER (ORDER BY id) FROM t ORDER BY id LIMIT 2`).map(
      (r) => r[0],
    );
  assert.deepStrictEqual(rows("off"), ["3", "3"]);
  assert.deepStrictEqual(rows("-1"), ["2", "3"]);
});

test("a literal beside a star adapts to its own target column", () => {
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, a i32)",
    "CREATE TABLE u (id i32 PRIMARY KEY, a i32, d date)",
    "INSERT INTO t VALUES (1, 10)",
    "INSERT INTO u SELECT *, '2024-01-01' FROM t",
    "INSERT INTO u (d, id, a) SELECT '2024-01-02', t.id + 1, t.a FROM t",
  ]);
  const rows = query(db, "SELECT *, '2024-01-03' FROM t UNION ALL SELECT * FROM u ORDER BY 3");
  assert.deepStrictEqual(
    rows.map((r) => r[2]),
    ["2024-01-01", "2024-01-02", "2024-01-03"],
  );
});

test("a parameter between two stars adapts to its own target column", () => {
  const db = dbWith(["CREATE TABLE u (id i32 PRIMARY KEY, a i32, b i32, d text)"]);
  const stars =
    "INSERT INTO u SELECT x.*, $1, y.* FROM (SELECT 60) x, (SELECT 5, 'k'::text) y RETURNING *";
  const rows = [...db.query(stars, [intValue(7n)])];
  assert.deepStrictEqual(
    rows.map((r) => r.map(render)),
    [["60", "7", "5", "k"]],
  );
});

test("an unmatched bitwise operator names a parameter as unknown", () => {
  for (const [sql, message] of [
    ["SELECT $1 & 2.0::f64", "operator does not exist: unknown & f64"],
    ["SELECT 1.5 | $1", "operator does not exist: decimal | unknown"],
    ["SELECT $1 << true", "operator does not exist: unknown << boolean"],
  ] as const) {
    assert.throws(
      () => query(dbWith([]), sql),
      (e: EngineError) => e.message.includes(message),
      sql,
    );
  }
});

test("an arithmetic or bitwise operator over untyped operands hints at ambiguity", () => {
  const ambiguous =
    "Could not choose a best candidate operator. You might need to add explicit type casts.";
  for (const sql of [
    "SELECT $1 << $2",
    "SELECT $1 << '1'",
    "SELECT NULL & $1",
    "SELECT ~ $1",
    "SELECT - $1",
    "SELECT NULL << 1::i16",
    "SELECT date '2024-01-01' + NULL",
  ]) {
    assert.throws(
      () => query(dbWith([]), sql),
      (e: EngineError) => e.code() === "42725" && e.hint === ambiguous,
      sql,
    );
  }
});

test("a bare parameter takes the type of its operator or window slot", () => {
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, a text, w i64)",
    "INSERT INTO t VALUES (1, 'a', 10), (2, 'b', 20), (3, 'c', 30)",
  ]);
  const run = (sql: string, params: Value[]) =>
    [...db.query(sql, params)].map((r) => r.map(render).join());
  // Two untyped parameters are i64, as `$1 + $2` is.
  assert.deepStrictEqual(run("SELECT $1 & $2", [intValue(6n), intValue(1n << 40n)]), ["0"]);
  const over = "OVER (ORDER BY id) FROM t ORDER BY id";
  assert.deepStrictEqual(run(`SELECT lag(a, $1) ${over}`, [intValue(2n)]), ["NULL", "NULL", "a"]);
  assert.deepStrictEqual(run(`SELECT nth_value(a, $1) ${over}`, [intValue(2n)]), [
    "NULL",
    "b",
    "b",
  ]);
  assert.deepStrictEqual(run(`SELECT ntile($1) ${over}`, [intValue(2n)]), ["1", "1", "2"]);
  assert.deepStrictEqual(
    run(`SELECT lead(w, $1, $2) ${over}`, [intValue(1n), intValue(1n << 40n)]),
    ["20", "30", "1099511627776"],
  );
  // The offset is an i32.
  assert.throws(
    () => run(`SELECT lag(a, $1) ${over}`, [intValue(1n << 40n)]),
    (e: EngineError) => e.code() === "22003",
  );
});

test("a DROP list needs the DDL capability of every name", () => {
  const refused = (ddl: boolean, tempDdl: boolean, sql: string): string => {
    const db = dbWith([
      "CREATE TABLE p (a i32)",
      "CREATE TEMP TABLE s (a i32)",
      "CREATE INDEX p_a ON p (a)",
      "CREATE INDEX s_a ON s (a)",
      "CREATE VIEW pv AS SELECT 1 AS x",
      "CREATE TEMP VIEW sv AS SELECT 1 AS x",
    ]);
    db.setAllowDdl(ddl);
    db.setAllowTempDdl(tempDdl);
    try {
      db.execute(sql);
    } catch (e) {
      if (e instanceof EngineError) return e.code();
      throw e;
    }
    return "ok";
  };
  for (const [persistent, temporary, mixed] of [
    ["DROP TABLE p", "DROP TABLE s", "DROP TABLE s, p"],
    ["DROP INDEX p_a", "DROP INDEX s_a", "DROP INDEX p_a, s_a"],
    ["DROP VIEW pv", "DROP VIEW sv", "DROP VIEW sv, pv"],
    ["DROP TABLE IF EXISTS nope", "DROP VIEW IF EXISTS temp.nope", "DROP TABLE IF EXISTS s, nope"],
  ] as const) {
    assert.equal(refused(true, false, persistent), "ok");
    assert.equal(refused(false, true, persistent), "42501");
    assert.equal(refused(true, false, temporary), "42501");
    assert.equal(refused(false, true, temporary), "ok");
    assert.equal(refused(true, false, mixed), "42501");
    assert.equal(refused(false, true, mixed), "42501");
    assert.equal(refused(true, true, mixed), "ok");
  }
});

test("ALTER COLUMN TYPE stores a default that reads back", () => {
  const db = new Engine();
  for (const sql of [
    `CREATE TYPE "My Mood" AS ENUM ('a', 'b')`,
    "CREATE TABLE t (id i32 PRIMARY KEY, n numeric[] DEFAULT ARRAY[1.234], " +
      "m text DEFAULT lower('A'), ms text DEFAULT lower('{A}'), v text DEFAULT lower('ABCDEF'))",
    "ALTER TABLE t ALTER COLUMN n TYPE numeric(6,2)[]",
    `ALTER TABLE t ALTER COLUMN m TYPE "My Mood" USING 'a'::"My Mood"`,
    `ALTER TABLE t ALTER COLUMN ms TYPE "My Mood"[] USING NULL`,
    "ALTER TABLE t ALTER COLUMN v TYPE varchar(3) USING 'x'",
  ]) {
    execute(db, sql);
  }
  const re = loadEngine(toImage(db, 4096, 1n));
  assert.deepStrictEqual(
    re.table("t")!.columns.map((c) => c.defaultExpr?.exprText),
    [
      undefined,
      "cast ( array [ 1.234 ] as numeric ( 6 , 2 ) [ ] )",
      `cast ( lower ( 'A' ) as "My Mood" )`,
      `cast ( lower ( '{A}' ) as "My Mood" [ ] )`,
      "cast ( lower ( 'ABCDEF' ) as varchar )",
    ],
  );
  // The converted default takes the column's length check, never a truncating cast.
  assert.equal(
    errCode(() => execute(re, "INSERT INTO t (id) VALUES (1)")),
    "22001",
  );
  execute(re, "INSERT INTO t (id, v) VALUES (1, 'x')");
  const out = execute(re, "SELECT n, m, ms FROM t");
  assert.ok(out.kind === "query");
  assert.deepStrictEqual(out.rows[0]!.map(render), ["{1.23}", "a", "{a}"]);
});

test("nth_value finds the row a walk of the frame would", () => {
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, g i32)",
    "INSERT INTO t SELECT i, i % 3 FROM generate_series(1, 12) i(i)",
  ]);
  for (const frame of [
    "ROWS BETWEEN 2 PRECEDING AND 3 FOLLOWING",
    "ROWS BETWEEN 1 FOLLOWING AND 4 FOLLOWING",
    "GROUPS BETWEEN 1 PRECEDING AND CURRENT ROW",
    "RANGE BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING",
  ]) {
    for (const exclude of ["NO OTHERS", "CURRENT ROW", "GROUP", "TIES"]) {
      const w = `(ORDER BY g ${frame} EXCLUDE ${exclude})`;
      const sql =
        `SELECT array_agg(id) OVER ${w}, first_value(id) OVER ${w}, last_value(id) OVER ${w}, ` +
        `nth_value(id, 2) OVER ${w}, nth_value(id, 5) OVER ${w} FROM t`;
      for (const [all, first, last, second, fifth] of query(db, sql)) {
        const ids = all === "NULL" ? [] : all!.slice(1, -1).split(",");
        const want = [ids[0], ids.at(-1), ids[1], ids[4]].map((v) => v ?? "NULL");
        assert.deepStrictEqual([first, last, second, fifth], want, w);
      }
    }
  }
});

test("CREATE VIEW freezes a whole-row star and ALTER TABLE rewrites a whole-row field", () => {
  const db = dbWith([
    "CREATE TABLE p (id i32 PRIMARY KEY, a i32, CHECK ((p).a > 0))",
    "CREATE VIEW v AS SELECT (p).* FROM p WHERE (p).a > 1",
  ]);
  const check = (table: string) => db.table(table)!.checks.map((c) => [c.name, c.exprText]);
  const view = () => query(db, "SELECT definition FROM jed_views")[0]![0];
  assert.deepStrictEqual(check("p"), [["p_a_check", "( p ) . a > 0"]]);
  assert.equal(view(), 'select "p" . "id" , "p" . "a" from p where ( p ) . a > 1');
  db.execute("ALTER TABLE p ADD COLUMN c i32");
  db.execute("ALTER TABLE p RENAME COLUMN a TO b");
  db.execute("ALTER TABLE p RENAME TO q");
  assert.deepStrictEqual(check("q"), [["p_a_check", '( "q" ) . "b" > 0']]);
  assert.equal(
    view(),
    'select "p" . "id" , "p" . "a" from "q" as "p" ( "id" , "a" ) where ( p ) . a > 1',
  );
  // A column of the table's own name would capture `(q)`: the reference becomes a qualified one.
  db.execute("ALTER TABLE q RENAME COLUMN c TO q");
  assert.deepStrictEqual(check("q"), [["p_a_check", '"q" . "b" > 0']]);
});

test("ALTER COLUMN TYPE reads a string literal default as the old type first", () => {
  const db = dbWith([
    `CREATE TYPE "Ct T" AS (x i32, y boolean)`,
    "CREATE DOMAIN dn AS numeric(4,1)",
    "CREATE TABLE t (id i32 PRIMARY KEY, a boolean[] DEFAULT '{yes,off}', " +
      `b "Ct T" DEFAULT '( 1,yes)', c interval(0)[] DEFAULT '{1.7 s}', d dn[] DEFAULT '{1.2}', ` +
      "e char(3)[] DEFAULT '{ab}', f i32[] DEFAULT ARRAY[1], g varchar(3)[] DEFAULT '{abc}')",
    "ALTER TABLE t ALTER COLUMN a TYPE text[], ALTER COLUMN b TYPE text, " +
      "ALTER COLUMN c TYPE text[], ALTER COLUMN d TYPE text[], ALTER COLUMN e TYPE text[], " +
      "ALTER COLUMN f TYPE text[], ALTER COLUMN g TYPE text[]",
  ]);
  const { columns } = db.table("t")!;
  assert.deepStrictEqual(
    columns.slice(1).map((c) => c.defaultExpr!.exprText),
    [
      "cast ( cast ( '{yes,off}' as boolean [ ] ) as text [ ] )",
      `cast ( cast ( '( 1,yes)' as "Ct T" ) as text )`,
      "cast ( cast ( '{1.7 s}' as interval [ ] ) as text [ ] )",
      "cast ( cast ( '{1.2}' as decimal [ ] ) as text [ ] )",
      "cast ( cast ( '{ab}' as bpchar [ ] ) as text [ ] )",
      "cast ( array [ 1 ] as text [ ] )",
      // varchar(n) is text: the base type does not change.
      "cast ( '{abc}' as text [ ] )",
    ],
  );
});

test("a named window is found inside an array subscript", () => {
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, a i32[])",
    "INSERT INTO t VALUES (1, '{10,20}'), (2, '{30,40}')",
  ]);
  const over = "row_number() OVER w";
  const sql = `SELECT a[${over}], a[1:${over}] FROM t WINDOW w AS (ORDER BY id)`;
  assert.deepStrictEqual(query(db, sql), [
    ["10", "{10}"],
    ["40", "{30,40}"],
  ]);
});

test("an error message prints quoted user text as written", () => {
  for (const [sql, message] of [
    ['CREATE INDEX ON t (id "a""b\")', 'operator class "a"b\" does not exist'],
    ['DROP FUNCTION "a""b"', 'could not find a function named "a"b"'],
    [
      "CREATE FUNCTION f(i32) RETURNS i32 LANGUAGE \"a\\\u0001\" AS 'x'",
      'language "a\\\u0001" is not',
    ],
    ["SELECT 1 \u{1F600}", "unexpected character '\u{1F600}'"],
  ] as const) {
    assert.throws(
      () => query(dbWith(["CREATE TABLE t (id i32 PRIMARY KEY)"]), sql),
      (e: EngineError) => e.message.includes(message),
      sql,
    );
  }
});

test("ALTER COLUMN TYPE to a domain over varchar(n) keeps the default unconverted", () => {
  const db = dbWith([
    "CREATE DOMAIN dv AS varchar(3)",
    "CREATE TYPE c AS (x i32, y text)",
    "CREATE TABLE t (id i32 PRIMARY KEY, a text DEFAULT 'abcd', b text DEFAULT lower('ABCD'), " +
      "c text DEFAULT '(1,x)')",
    "ALTER TABLE t ALTER COLUMN a TYPE dv USING a::dv, ALTER COLUMN b TYPE dv, " +
      "ALTER COLUMN c TYPE c",
  ]);
  const [, a, b, c] = db.table("t")!.columns;
  assert.equal(a!.defaultExpr!.exprText, "'abcd'");
  assert.equal(b!.defaultExpr!.exprText, "cast ( lower ( 'ABCD' ) as text )");
  assert.equal(c!.default, null);
  assert.equal(c!.defaultExpr!.exprText, "'(1,x)'");
});

test("an OR estimates equalities with integer literals of two types apart", () => {
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, n i32)",
    "INSERT INTO t SELECT i, i FROM generate_series(1, 100) i(i)",
  ]);
  const rows = (where: string) => query(db, `EXPLAIN SELECT * FROM t WHERE ${where}`)[0]![3];
  assert.equal(rows("n = 1 OR n = 1"), rows("n = 1"));
  assert.equal(rows("n = 1 OR n = 1::i64"), rows("n = 1 OR n = 2"));
  assert.notEqual(rows("n = 1 OR n = 1"), rows("n = 1 OR n = 2"));
});
