import {
  createDatabase,
  openDatabase,
  EngineError,
  Decimal,
  type Queryable,
  type Row,
} from "jed-ts";
interface Issue {
  id: bigint;
  title: string;
}

async function check(db: Queryable) {
  const signal = AbortSignal.timeout(10000);
  const issue = await db.get<Issue>("SELECT id,title FROM issues WHERE id=$1", [101], { signal });
  if (issue?.title !== "test") throw Error("missing issue");
  const rows = await db.query<Issue>("SELECT id,title FROM issues");
  for await (const { id, title } of rows) {
    if (id !== 101n || title !== "test") throw Error("bad row");
  }
  const result: Issue[] = await db.all<Issue>("SELECT * FROM issues");
  if (result.length !== 1) throw Error("bad collection");
  await using stmt = await db.prepare("SELECT title FROM issues WHERE id=$1");
  const row: Row | undefined = await stmt.get([101n]);
  if (row?.title !== "test") throw Error("bad prepared statement");
}

{
  await using db = await createDatabase("tracker.jed", { maxStorageBytes: 1_000_000 });
  await db.run("CREATE TABLE issues (id i64 PRIMARY KEY, title text)");
  await db.transaction(async (tx) => {
    await tx.run("INSERT INTO issues VALUES ($1,$2)", [101, "test"]);
    await check(tx);
  });
}
{
  await using db = await openDatabase("tracker.jed", {
    extensionModule: new URL("./extension.mjs", import.meta.url).href,
  });
  await using session = await db.session({ maxCost: 1_000_000, defaultPrivileges: ["select"] });
  await check(db);
  await check(session);
  {
    // A second worker must reach the owner through the packaged page-service client.
    await using client = await openDatabase("tracker.jed", { ownership: "never" });
    await check(client);
  }
  if ((await db.get("SELECT demo() AS n"))?.n !== 42n) throw Error("worker extension failed");
  if ((await db.get("SELECT $1::decimal AS n", [Decimal.parse("1.50")]))?.n?.toString() !== "1.50")
    throw Error("bad decimal");
  try {
    await db.run("INSERT INTO issues VALUES (101, 'dup')");
    throw Error("expected duplicate");
  } catch (error) {
    if (!(error instanceof EngineError) || error.code !== "23505") throw error;
  }
}

function negative(db: Queryable, issue: Issue, error: EngineError) {
  // @ts-expect-error misspelled SQLSTATE
  if (error.code === "235055") throw error;
  // @ts-expect-error diagnostics are read-only
  error.detail = "changed";
  // @ts-expect-error internal builders are private to the engine
  error.withColumn("bad");
  // @ts-expect-error no implicit object to JSON conversion
  db.get("SELECT $1", [issue]);
  // @ts-expect-error assert the desired columns explicitly
  issue.missing;
}
