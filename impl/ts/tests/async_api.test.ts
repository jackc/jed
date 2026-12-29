import assert from "node:assert/strict";
import test from "node:test";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  createMemoryDatabase,
  createDatabase,
  Decimal,
  EngineError,
  json,
  float64Value,
  TransportError,
  type Param,
  type CommitEvent,
} from "jed-ts";

test("native and exact async rows share columns, prepared bindings and command results", async () => {
  await using db = await createMemoryDatabase();
  await db.run("CREATE TABLE items (id i64 PRIMARY KEY, amount decimal, labels text[])");
  await using put = await db.prepare("INSERT INTO items VALUES ($1,$2,$3)");
  const amount = Decimal.parse("1.50");
  assert.equal(String(amount), "1.50");
  assert.equal(JSON.stringify(amount), '"1.50"');
  assert.throws(() => Decimal.parse("bad"), { code: "22P02" });
  assert.equal((await put.run([1, amount, ["x", null]])).changes, 1);
  await put.batch([
    [2, 3n, []],
    [3, 4, ["y"]],
  ]);
  await using stmt = await db.prepare("SELECT id,amount,labels FROM items WHERE id=$1");
  const expected = { id: 1n, amount, labels: ["x", null] };
  assert.deepEqual(await stmt.get([1]), expected);
  assert.equal(await stmt.get([4]), undefined);
  assert.deepEqual(await stmt.all([1]), [expected]);
  const rows = await stmt.query([1]);
  assert.deepEqual(
    rows.columns.map((c) => c.name),
    ["id", "amount", "labels"],
  );
  assert.deepEqual(await Array.fromAsync(rows), [expected]);
  assert.equal(rows.stats.complete, true);
  const exact = await stmt.queryValues([1]);
  assert.deepEqual(exact.columns, rows.columns);
  const [values] = await Array.fromAsync(exact);
  assert.equal(values[1].kind, "decimal");
  await put.run([4, values[1], values[2]]);
  assert.deepEqual(await stmt.get([4]), { ...expected, id: 4n });
  const tricky = await db.get('SELECT 1 AS n, 2 AS n, 3 AS "__proto__"');
  assert.deepEqual(tricky, { n: 2n, ["__proto__"]: 3n });
});

test("host conversions keep decimal, float, date and array semantics", async () => {
  await using db = await createMemoryDatabase();
  for (const n of [1e19, 1e300, 0.125])
    assert.equal((await db.get("SELECT $1::f64 AS v", [n]))?.v, n);
  assert.equal((await db.get("SELECT $1::f64 AS v", [float64Value(-0)]))?.v, -0);
  await assert.rejects(db.get("SELECT $1::i64", [2 ** 53]), { code: "42804" });
  await assert.rejects(db.get("SELECT $1::decimal", ["1.50"]), { code: "42804" });
  const instant = new Date("2026-01-01T00:00:01.123Z");
  await assert.rejects(db.get("SELECT $1::date", [instant]), { code: "42804" });
  await assert.rejects(db.get("SELECT $1::timestamp", [instant]), { code: "42804" });
  await assert.rejects(db.get("SELECT $1::timestamptz", [new Date(NaN)]), RangeError);
  await db.run("CREATE TYPE pair AS (id i64, label text)");
  for (const [type, param] of [
    ["timestamptz", instant],
    ["timestamp", "2025-01-01 12:34:56.123456"],
    ["date", "2025-01-01"],
    ["time", "11:45:00"],
    ["interval", "5 days"],
    ["uuid", "550e8400-e29b-41d4-a716-446655440000"],
    ["i64", 9223372036854775807n],
    ["f32", 1.5],
    ["boolean", false],
    ["bytea", new Uint8Array([1, 255])],
    [
      "i32[]",
      [
        [1, null],
        [3, 4],
      ],
    ],
    ["decimal[]", [Decimal.parse("123.400")]],
    ["int4range", "[1,3)"],
    ["pair", "(1,x)"],
  ] as const) {
    const sql = "SELECT $1::" + type + " AS v";
    const row = await db.get<{ v: Param }>(sql, [param]);
    assert.deepEqual(await db.get(sql, [row!.v]), row, type);
  }
  assert.deepEqual(await db.get("SELECT '[0:1]={1,2}'::i32[] AS a"), { a: [1n, 2n] });
  const [row] = await Array.fromAsync(await db.queryValues("SELECT '[0:1]={1,2}'::i32[]"));
  assert.ok(row[0].kind === "array");
  assert.deepEqual(row[0].lbounds, [0]);
  await assert.rejects(db.get("SELECT $1::i32[]", [[[1], [2, 3]]]), { code: "2202E" });
});

test("JSON binding distinguishes SQL arrays and preserves otherwise lossy numbers", async () => {
  await using db = await createMemoryDatabase();
  for (const type of ["json", "jsonb"]) {
    const document = {
      kind: "invoice",
      n: Decimal.parse("9007199254740993"),
      fraction: Decimal.parse("0.1234567890123456789"),
      a: [1, 0.1, null],
      ["__proto__"]: false,
    };
    const sql = "SELECT $1::" + type + " AS doc";
    const row = await db.get<{ doc: typeof document }>(sql, [json(document)]);
    assert.deepEqual(row, { doc: document });
    assert.deepEqual(await db.get(sql, [json(row!.doc)]), row);
    assert.deepEqual(await db.get(sql, [json([1, 2])]), { doc: [1, 2] });
    await assert.rejects(db.get(sql, [json(NaN)]), TypeError);
    await assert.rejects(db.get(sql, [document as unknown as Param]), { code: "42804" });
    assert.deepEqual(await db.get(sql, ["[1e-16000,0e-16000,1e309]"]), {
      doc: [Decimal.parse("1e-16000"), 0, Decimal.parse("1e309")],
    });
  }
  const text = '{"k": 1, "k": 2}';
  const [row] = await Array.fromAsync(await db.queryValues("SELECT $1::json", [text]));
  assert.deepEqual(row, [{ kind: "json", text }]);
  assert.deepEqual(await db.get("SELECT $1::json AS doc", [text]), { doc: { k: 2 } });
});

test("collection has a separate budget, and conversion errors release the cursor", async () => {
  await using db = await createMemoryDatabase({
    runtime: { maxCollectBytes: 150, maxCursors: 1, maxBatchRows: 2 },
  });
  await assert.rejects(
    db.all("SELECT g FROM generate_series(1,10) g"),
    (e: unknown) => e instanceof TransportError && e.code === "RESULT_TOO_LARGE",
  );
  assert.equal(
    (await Array.fromAsync(await db.query("SELECT g FROM generate_series(1,10) g"))).length,
    10,
  );
  await using normal = await createMemoryDatabase();
  assert.equal(
    (await normal.all("SELECT g, repeat('a',20) FROM generate_series(1,20000) g")).length,
    20000,
  );
});

test("transaction cancellation retains the abort reason and never prevents rollback", async () => {
  await using db = await createMemoryDatabase({ lockTimeoutMs: 25 });
  await db.run("CREATE TABLE t (id i64 PRIMARY KEY)");
  await assert.rejects(
    db.transaction(() => db.run("INSERT INTO t VALUES (1)")),
    (e: unknown) => e instanceof EngineError && e.code === "55P03" && !!e.hint?.includes("tx"),
  );
  const controller = new AbortController();
  const { signal } = controller;
  const canceled = (e: unknown) =>
    e instanceof EngineError && e.code === "57014" && e.cause === signal.reason;
  await assert.rejects(
    db.transaction(
      async (tx) => {
        await tx.run("INSERT INTO t VALUES (2)");
        controller.abort(new Error("stop"));
        await tx.get("SELECT 1");
      },
      { signal },
    ),
    canceled,
  );
  await assert.rejects(db.run("SELECT 1", [], { signal }), canceled);
  await assert.rejects(
    db.transaction((tx) => tx.run("INSERT INTO t VALUES (3)"), { readOnly: true }),
    { code: "25006" },
  );
  assert.deepEqual(await db.all("SELECT * FROM t"), []);
  await using session = await db.session({ maxCost: 10000, workMem: 1024n });
  assert.equal((await session.status()).status, "idle");
  await session.configure({ workMem: 0, maxCost: 10000n });
  for (const invalid of [0.5, NaN, 2 ** 53])
    await assert.rejects(session.configure({ maxCost: invalid }), RangeError);
  await assert.rejects(db.session({ maxQueryMemoryBytes: 0.1 }), RangeError);
});

test("commit hooks, versions, attachments and collation maintenance cross the worker port", async () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-ts-attach-"));
  try {
    const path = join(dir, "other.jed");
    const file = await createDatabase(path);
    await file.run("CREATE TABLE t(id i32)");
    await file.close();
    await using db = await createMemoryDatabase();
    await db.attach("scratch");
    await db.attach("other", { path, readOnly: true });
    assert.deepEqual(await db.all("SELECT * FROM other.t"), []);
    await assert.rejects(db.run("INSERT INTO other.t VALUES (1)"), { code: "25006" });
    await db.detach("other");
    const events: CommitEvent[] = [];
    await db.setCommitHook((event) => events.push(event));
    const before = await db.dataVersion("main");
    await db.run("CREATE TABLE t(id i32)");
    await db.run("CREATE TABLE scratch.a(id i32)");
    assert.equal(events.length, 2);
    assert.equal(events[0].database, "main");
    assert.ok(events[0].txid > before);
    assert.equal(events[1].txid, await db.dataVersion("scratch"));
    await db.setCommitHook(null);
    await db.run("INSERT INTO t VALUES (1)");
    assert.equal(events.length, 2);
    await db.detach("scratch");
    await assert.rejects(db.dataVersion("scratch"), { code: "42704" });
    assert.equal(await db.upgradeCollations(), 0);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
