// Execute the exact TypeScript files shown by the website's CodeTabs. Browser tests
// exercise the LiveSql panels; highlighting a host API snippet does not execute it.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { createDatabase, openDatabase, type Row } from "../src/async/node.ts";

const run = promisify(execFile);
const examples = fileURLToPath(new URL("../../../web/examples/", import.meta.url));
const packageRoot = fileURLToPath(new URL("../", import.meta.url));

const tracker = join(examples, "../static/issue-tracker.sql");

type Example = {
  output: string[];
  database?: string;
  seed?: boolean;
  query?: string;
  rows?: Row[];
};

const cases: Record<string, Example> = {
  "open-database": {
    output: [
      "Project 2: 3\nProject 1: 1\nProject 4: 1\nProject 3: 0\nProject 5: 0\nProject 6: 0\nProject 7: 0",
    ],
    database: "tracker.jed",
    query: "SELECT count(*) AS n FROM issues",
    rows: [{ n: 20n }],
  },
  backup: {
    output: ["backed up 20 issues"],
    database: "tracker.jed",
    seed: true,
  },
  "durable-commits": {
    output: [
      "after a local commit, durable: true",
      "after a default commit, durable: false",
      "after waiting, durable: true",
    ],
    database: "tracker.jed",
    seed: true,
    query: "SELECT id, priority FROM issues WHERE id IN (3, 4) ORDER BY id",
    rows: [
      { id: 3n, priority: 1n },
      { id: 4n, priority: 2n },
    ],
  },
  queries: {
    output: [
      "Insert issues",
      "inserted 1 row",
      "priority = 2",
      "missing issues = 1",
      "open issues: {1,8,10,12,14,101}",
      "101: Fix export",
    ],
    database: "tracker.jed",
    seed: true,
  },
  transactions: {
    output: [],
    database: "tracker.jed",
    seed: true,
    query:
      "SELECT i.priority, a.person_id FROM issues i JOIN assignments a ON i.id = a.issue_id WHERE i.id = 1",
    rows: [{ priority: 2n, person_id: 17n }],
  },
  scripts: {
    output: ["ran 3 statements"],
    database: "tracker.jed",
    seed: true,
    query: "SELECT issue_id, person_id FROM watchers ORDER BY issue_id",
    rows: [
      { issue_id: 1n, person_id: 15n },
      { issue_id: 8n, person_id: 17n },
    ],
  },
  authorization: {
    output: ["denied"],
    database: "tracker.jed",
    seed: true,
    query: "SELECT count(*) AS n FROM issues",
    rows: [{ n: 20n }],
  },
  "resource-limits": {
    database: "tracker.jed",
    seed: true,
    output: ["spent: 2n", "denied: 54P02", "spent: 3n", "admission: 54P02"],
  },
  "session-bindings": {
    database: "tracker.jed",
    seed: true,
    output: [
      "Project 2, keep 30 days at 2024-01-15 07:00:00-05",
      "Project 7, keep 90 days at 2024-01-15 07:00:00-05",
    ],
  },
  "host-functions": { output: ["host functions verified"] },
  "host-engine-kernels": { output: ["host engine kernels verified"] },
  "host-generic-functions": {
    database: "tracker.jed",
    seed: true,
    output: ["18 4 2.5 1 3", "host generic functions verified"],
  },
  "host-typed-kernels": {
    output: [
      "mood{sad,ok,happy} | 1::i32 fix login::text ok::mood 2.5::decimal | true",
      "mood{sad,ok,happy} | 2::i32 test passed::text happy::mood 2.5::decimal | false",
      "host typed kernels verified",
    ],
  },
  "host-named-kernels": {
    output: ["2 | 11 | order is paid", "3 | 12 | order is new", "host named kernels verified"],
  },
  "host-call-notation": {
    database: "tracker.jed",
    seed: true,
    output: ["item: bug item/bug tag: bug 1,2,3 bug,urgent", "host call notation verified"],
  },
  "host-function-lanes": { output: ["host function lanes verified"] },
  "host-aggregates": {
    database: "tracker.jed",
    seed: true,
    output: ["1 4 [#3]", "2 2 [#2, #4]", "host aggregates verified"],
  },
  "host-aggregate-extras": {
    output: ["1 5 1 4", "2 5 1 4", "3 7 1 4", "4 8 1 4", "host aggregate extras verified"],
  },
  "host-set-functions": {
    database: "tracker.jed",
    seed: true,
    output: [
      "1 1 Document",
      "1 2 dashboard",
      "1 3 refresh",
      "2 1 Investigate",
      "2 2 Unicode",
      "2 3 search",
      "1000000000",
      "999999999",
      "999999998",
      "host set functions verified",
    ],
  },
  "host-window-functions": {
    database: "tracker.jed",
    seed: true,
    output: [
      "1 NULL 0",
      "2 0 1",
      "3 NULL 0",
      "4 1 0",
      "5 NULL 0",
      "host window functions verified",
    ],
  },
  "host-ordered-set-aggregates": {
    database: "tracker.jed",
    seed: true,
    output: ["1 2 2 1", "2 1 1 1", "host ordered-set aggregates verified"],
  },
  "host-types": { output: ["host types verified"] },
  "host-type-classes": { output: ["host type classes verified"] },
  "host-type-keys": { output: ["host type keys verified"] },
  "host-type-categories": { output: ["host type categories verified"] },
  "host-type-typmods": { output: ["host type typmods verified"] },
  "host-class-lanes": {
    output: ["-40 3.00 00:01:30", "21.5 19.99 01:00:02.4", "host class lanes verified"],
  },
  "host-input-forms": {
    output: ["300s", "120s", "UTC @0", "-02:00 @-7200", "host input forms verified"],
  },
};

test("every website TypeScript example has an execution fixture", () => {
  const topics = readdirSync(examples).filter((topic) =>
    existsSync(join(examples, topic, "ts.ts")),
  );
  assert.deepEqual(topics.sort(), Object.keys(cases).sort());
});

for (const [topic, example] of Object.entries(cases)) {
  test(`website TypeScript example: ${topic}`, { timeout: 30000 }, async () => {
    const directory = mkdtempSync(join(tmpdir(), "jed-website-example-"));
    try {
      // Resolve the documented package imports without rewriting any example source
      // or adding an installed dependency. Each process owns a fresh working directory.
      mkdirSync(join(directory, "node_modules"));
      symlinkSync(
        packageRoot,
        join(directory, "node_modules", "jed-ts"),
        process.platform === "win32" ? "junction" : "dir",
      );
      writeFileSync(join(directory, "package.json"), '{"type":"module"}\n');
      copyFileSync(join(examples, topic, "ts.ts"), join(directory, "example.ts"));

      copyFileSync(tracker, join(directory, "issue-tracker.sql"));
      if (example.seed) {
        const db = await createDatabase(join(directory, example.database!));
        try {
          await db.executeScript(readFileSync(tracker, "utf8"));
        } finally {
          await db.close();
        }
      }

      // The host-function, host-function-lanes, host-aggregate, host-type, host-type-class,
      // host-type-key and host-type-category tabs
      // export worker-local registration; they must be loaded through extensionModule, not called in the application
      // process.
      const launcher =
        topic === "host-types"
          ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.run("CREATE TABLE team_route (id i64 PRIMARY KEY REFERENCES teams(id), net cidr NOT NULL, gateway inet)");
  await db.run("INSERT INTO team_route VALUES (1, '10.0.0.0/8', '10.0.0.1'), (2, '10.1.0.0/16', '10.1.0.1'), (3, '10.1.2.0/24', '10.1.2.1'), (4, '0.0.0.0/0', '192.168.0.1')");
  await db.run("CREATE INDEX route_net ON team_route USING gist (net inet_ops)");
  await db.run("CREATE INDEX route_gateway ON team_route USING gist (gateway gateway_eq_ops)");
  await db.run("CREATE INDEX route_prefix ON team_route USING gist (masklen(net))");
  const report = await db.integrityCheck("main");
  assert.ok(report.ok);
  assert.deepEqual(report.skipped, []);
  assert.deepEqual(await db.all("SELECT gateway ~ '::1'::inet AS ipv6, 'abc' ~ '^a' AS matches FROM team_route WHERE id = 1"), [{ ipv6: false, matches: true }]);
  assert.deepEqual(await db.get("SELECT host((gateway -> '{::1,NULL,10.1.0.1}'::inet[])[1]) AS peer FROM team_route WHERE id = 1"), { peer: "10.1.0.1" });
  assert.deepEqual(await db.all("SELECT id FROM team_route WHERE gateway = '10.1.0.1'::inet"), [{ id: 2n }]);
  assert.deepEqual(await db.all("SELECT id FROM team_route ORDER BY gateway <-> '10.1.0.1'::inet, id LIMIT 1"), [{ id: 2n }]);
  assert.deepEqual(await db.all("SELECT id FROM team_route WHERE masklen(net) = 24"), [{ id: 3n }]);
  const routes = await db.all("SELECT net, gateway FROM team_route WHERE net >>= $1 ORDER BY masklen(net) DESC", "10.1.2.77");
  assert.deepEqual(routes.map((r) => \`\${r.net} via \${r.gateway}\`), [
    "10.1.2.0/24 via 10.1.2.1", "10.1.0.0/16 via 10.1.0.1", "10.0.0.0/8 via 10.0.0.1", "0.0.0.0/0 via 192.168.0.1",
  ]);
  console.log("host types verified");
} finally {
  await db.close();
}
`
          : topic === "host-type-classes"
            ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase, EngineError, hostBoolValue, hostIntValue, render } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.execute("CREATE TABLE issue_price (issue_id i64 REFERENCES issues(id), sku text PRIMARY KEY, amount cents NOT NULL, taxed yesno NOT NULL)");
  await db.execute("CREATE INDEX price_amount ON issue_price (amount)");
  await db.execute("INSERT INTO issue_price VALUES (1, 'triage', '$4.50', 'yes'), (2, 'review', '$12.00', 'yes'), (3, 'test', $1, $2)",
    [hostIntValue("cents", 375n), hostBoolValue("yesno", false)]);
  const rows = await db.query("SELECT sku, amount, taxed FROM issue_price WHERE amount < '$10.00' ORDER BY amount");
  const got = [];
  for await (const [sku, amount, taxed] of rows) {
    const n = amount.kind === "host" ? amount.int : undefined;
    const b = taxed.kind === "host" ? taxed.bool : undefined;
    got.push(\`\${render(sku)} \${render(amount)} (\${n}) \${render(taxed)} (\${b})\`);
  }
  assert.deepEqual(got, ["test $3.75 (375) no (false)", "triage $4.50 (450) yes (true)"]);
  await assert.rejects(db.query("SELECT count(*) FROM issue_price WHERE taxed"),
    (e) => e instanceof EngineError && e.code() === "42804");
  const { n } = await db.get("SELECT count(*) AS n FROM issue_price WHERE taxed = 'yes'");
  assert.equal(n, 2n);
  await assert.rejects(db.execute("INSERT INTO issue_price VALUES (4, 'audit', '$1.00', 'maybe')"),
    (e) => e instanceof EngineError && e.code() === "22P02");
  console.log("host type classes verified");
} finally {
  await db.close();
}
`
            : topic === "host-type-keys"
              ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase, EngineError } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.execute("CREATE TABLE person_email (id i64 PRIMARY KEY REFERENCES people(id), address email UNIQUE)");
  await db.execute("INSERT INTO person_email VALUES (1, 'Ada@Example.com'), (2, 'grace@example.com')");
  await assert.rejects(db.execute("INSERT INTO person_email VALUES (3, 'ada@example.COM')"),
    (e) => e instanceof EngineError && e.code() === "23505");
  await assert.rejects(db.execute("INSERT INTO person_email VALUES (4, 'nobody')"),
    (e) => e instanceof EngineError && e.code() === "22P02");
  const rows = await db.all("SELECT id, address FROM person_email WHERE address = 'ADA@EXAMPLE.COM'");
  assert.deepEqual(rows.map((r) => \`\${r.id} \${r.address}\`), ["1 Ada@Example.com"]);
  console.log("host type keys verified");
} finally {
  await db.close();
}
`
              : topic === "host-type-categories"
                ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase, EngineError } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.execute("CREATE TABLE project_page (id i64 PRIMARY KEY REFERENCES projects(id), slug slug, title text NOT NULL)");
  await db.execute("INSERT INTO project_page VALUES (1, 'getting-started', 'Getting Started'), (2, NULL, 'Drafts')");
  await assert.rejects(db.execute("INSERT INTO project_page VALUES (3, 'Not A Slug', 'x')"),
    (e) => e instanceof EngineError && e.code() === "22P02");
  const rows = await db.all("SELECT COALESCE(slug, title) AS name, length(slug) AS n FROM project_page ORDER BY id");
  assert.deepEqual(rows.map((r) => \`\${r.name} \${r.n}\`), ["getting-started 15", "Drafts null"]);
  console.log("host type categories verified");
} finally {
  await db.close();
}
`
                : topic === "host-type-typmods"
                  ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase, EngineError } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.execute("CREATE TABLE issue_tags (id i64 PRIMARY KEY REFERENCES issues(id), tags tag(12)[])");
  await db.execute("INSERT INTO issue_tags VALUES (1, '{sql,embedded}')");
  await assert.rejects(db.execute("INSERT INTO issue_tags VALUES (2, '{a-much-too-long-tag}')"),
    (e) => e instanceof EngineError && e.code() === "22001");
  const r = await db.get(\`SELECT 'a-much-too-long-tag'::tag(6) AS cut, octets(pair,1,quad) 'abcdefgh'::text AS prefix,
    (SELECT type FROM jed_columns WHERE table_name = 'issue_tags' AND name = 'tags') AS type\`);
  assert.equal(\`\${r.cut} \${r.type}\`, "a-much tag(12)[]");
  assert.equal(r.prefix, "\\\\x61626364656667");
  await db.execute("CREATE TABLE packet (header octets(pair,1,quad))");
  const col = await db.get("SELECT type FROM jed_columns WHERE table_name = 'packet' AND name = 'header'");
  assert.equal(col.type, "octets(7)");
  console.log("host type typmods verified");
} finally {
  await db.close();
}
`
                  : topic === "host-class-lanes"
                    ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase, EngineError, hostFloat, hostFloatValue, render } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.execute("CREATE TABLE issue_conditions (issue_id i64 REFERENCES issues(id), temp celsius PRIMARY KEY, price money2(8,2), took lapse(1))");
  await db.execute("CREATE INDEX reading_price ON issue_conditions (price)");
  await db.execute("INSERT INTO issue_conditions VALUES (1, '21.5C', '19.994', '1 hour 2.37 seconds'), (2, '-40', '3', '90 seconds')");
  const rows = await db.query("SELECT temp, price, took FROM issue_conditions WHERE temp > $1 ORDER BY temp",
    [hostFloatValue("celsius", -50)]);
  for await (const [temp, price, took] of rows) console.log(hostFloat(temp), render(price), render(took));
  await assert.rejects(db.query("SELECT temp + temp FROM issue_conditions"),
    (e) => e instanceof EngineError && e.code() === "42883");
  console.log("host class lanes verified");
} finally {
  await db.close();
}
`
                    : topic === "host-input-forms"
                      ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase, EngineError } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.execute("CREATE TABLE issue_reminder (id i64 PRIMARY KEY REFERENCES issues(id), every ticks(60))");
  await db.execute("INSERT INTO issue_reminder VALUES (1, '5'), (2, '125'::ticks)");
  for (const r of await db.all("SELECT every::text AS every FROM issue_reminder ORDER BY id")) console.log(r.every);
  const session = await db.session();
  const stmt = await session.prepare("SELECT '0 local'::stamp::text AS at");
  for (const timeZone of ["UTC", "-02:00"]) {
    await session.configure({ timeZone });
    console.log(timeZone, (await stmt.get())?.at);
  }
  await stmt.close();
  await session.close();
  await db.execute("CREATE TABLE ev (id i64 PRIMARY KEY REFERENCES issues(id), at stamp, t text)");
  await assert.rejects(db.execute("CREATE INDEX ev_t ON ev ((t::stamp))"),
    (e) => e instanceof EngineError && e.code() === "42P17");
  console.log("host input forms verified");
} finally {
  await db.close();
}
`
                      : topic === "host-engine-kernels"
                        ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase, EngineError, engineKernels } from "jed-ts";
const add = engineKernels().find((k) => k.name === "int64_add");
assert.deepEqual([add.args[0].classes, add.args[0].types, add.cost], [["int16", "int32", "int64"], ["i16", "i32", "i64"], 1n]);
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.execute("CREATE TABLE issue_expense (id i64 PRIMARY KEY REFERENCES issues(id), item text, price money, tax money)");
  await db.execute("INSERT INTO issue_expense VALUES (1, 'review', '$12.50', '$1.00'), (2, 'scan', '$1.50', NULL)");
  const rows = await db.all("SELECT shout(item) AS item, price + tax AS total FROM issue_expense ORDER BY id");
  assert.deepEqual(rows.map((r) => \`\${r.item} \${r.total}\`), ["REVIEW $13.50", "SCAN null"]);
  await assert.rejects(db.get("SELECT money_add('$92233720368547758.07', '$0.01')"),
    (e) => e instanceof EngineError && e.code() === "22003" && e.message.includes("type money"));
  console.log("host engine kernels verified");
} finally {
  await db.close();
}
`
                        : topic === "host-typed-kernels"
                          ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.run("CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
  await db.run("CREATE TABLE issue_notes (id i64 PRIMARY KEY REFERENCES issues(id), body text, m mood)");
  await db.run("INSERT INTO issue_notes VALUES (1, 'fix login', 'ok'), (2, 'test passed', 'happy')");
  const lines = [];
  for (const r of await db.all("SELECT type_of(m) AS a, tagged(id::i32, body, m, 2.5) AS b, has_word(body, 'fix,bug') AS c FROM issue_notes ORDER BY id")) {
    lines.push(\`\${r.a} | \${r.b} | \${r.c}\`);
  }
  for (const line of lines) console.log(line);
  assert.deepEqual(lines, [
    "mood{sad,ok,happy} | 1::i32 fix login::text ok::mood 2.5::decimal | true",
    "mood{sad,ok,happy} | 2::i32 test passed::text happy::mood 2.5::decimal | false",
  ]);
  console.log("host typed kernels verified");
} finally {
  await db.close();
}
`
                          : topic === "host-named-kernels"
                            ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.run("CREATE TYPE order_status AS ENUM ('new', 'paid', 'shipped')");
  await db.run("CREATE FUNCTION status_label(order_status) RETURNS text LANGUAGE internal AS 'myapp.status_label' IMMUTABLE");
  await db.run("CREATE FUNCTION bump(n i64, by i64 DEFAULT 1) RETURNS i64 LANGUAGE internal AS 'int64_add'");
  await db.run("CREATE TABLE issue_orders (id i64 PRIMARY KEY REFERENCES issues(id), status order_status)");
  await db.run("INSERT INTO issue_orders VALUES (1, 'paid'), (2, 'new')");
  const lines = [];
  for (const r of await db.all("SELECT bump(id) AS a, bump(id, by => 10) AS b, status_label(status) AS c FROM issue_orders ORDER BY id")) {
    lines.push(\`\${r.a} | \${r.b} | \${r.c}\`);
  }
  for (const line of lines) console.log(line);
  assert.deepEqual(lines, ["2 | 11 | order is paid", "3 | 12 | order is new"]);
  console.log("host named kernels verified");
} finally {
  await db.close();
}
`
                            : topic === "host-call-notation"
                              ? `import assert from "node:assert/strict";
import { openDatabase } from "jed-ts";
const db = await openDatabase("tracker.jed", { extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  const r = await db.get("SELECT label(label_name) AS a, label(label_name, sep => '/') AS b, label(prefix => 'tag', name => label_name) AS c, csv(1, 2, 3) AS d, csv(VARIADIC ARRAY[label_name, 'urgent']) AS e FROM labels WHERE id = 1");
  console.log(\`\${r.a} \${r.b} \${r.c} \${r.d} \${r.e}\`);
  assert.deepEqual([r.a, r.b, r.c, r.d, r.e], ["item: bug", "item/bug", "tag: bug", "1,2,3", "bug,urgent"]);
  console.log("host call notation verified");
} finally {
  await db.close();
}
`
                              : topic === "host-generic-functions"
                                ? `import assert from "node:assert/strict";
import { openDatabase } from "jed-ts";
const db = await openDatabase("tracker.jed", { extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  const r = await db.get("SELECT last_item(ARRAY(SELECT person_id FROM assignments WHERE issue_id = 8 ORDER BY person_id)) AS a, halve(CAST(9 AS i16)) AS b, either(NULL, 2.5) AS c, either(CAST(1 AS i32), 2.5) AS d, (zero_based(ARRAY[ARRAY[1,2], ARRAY[3,4]]))[1][0] AS e");
  console.log(\`\${r.a} \${r.b} \${r.c} \${r.d} \${r.e}\`);
  assert.deepEqual([r.a, r.b, String(r.c), String(r.d), r.e], [18n, 4n, "2.5", "1", 3n]);
  assert.deepEqual(await db.get("SELECT zero_based('{{a,NULL},{b,c}}'::text[])::text AS grid, zero_based('{}'::i32[])::text AS empty_grid"),
    { grid: "[0:1][0:1]={{a,NULL},{b,c}}", empty_grid: "{}" });
  console.log("host generic functions verified");
} finally {
  await db.close();
}
`
                                : topic === "host-functions"
                                  ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  assert.deepEqual(await db.get("SELECT discount(1250, 15) AS sale, with_tax(1250) AS taxed, discount(NULL::i64, 15) AS missing"),
    { sale: 1063n, taxed: 1350n, missing: null });
  assert.deepEqual(await db.get("SELECT shout('review') AS item"), { item: "REVIEW" });
  await db.execute("CREATE TABLE issue_service (id i64 PRIMARY KEY REFERENCES issues(id), price_cents i64)");
  await db.execute("INSERT INTO issue_service VALUES (1, 1250), (2, 400)");
  await db.execute("CREATE INDEX sale_price ON issue_service (discount(price_cents, 10))");
  assert.deepEqual(await db.get("SELECT id FROM issue_service WHERE discount(price_cents, 10) = 360"), { id: 2n });
  console.log("host functions verified");
} finally {
  await db.close();
}
`
                                  : topic === "host-function-lanes"
                                    ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase, EngineError } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.execute("CREATE TABLE issue_expense (id i64 PRIMARY KEY REFERENCES issues(id), item text, price_cents i64, qty i32)");
  await db.execute("INSERT INTO issue_expense VALUES (1, 'review', 1250, 2), (2, 'audit', 400, 5), (3, 'scan', 150, NULL)");
  assert.deepEqual(await db.all("SELECT shout(item) AS item, line_total(price_cents, qty) AS total FROM issue_expense ORDER BY id"), [
    { item: "REVIEW", total: 2500n }, { item: "AUDIT", total: 2000n }, { item: "SCAN", total: null },
  ]);
  await assert.rejects(db.get("SELECT line_total(9223372036854775807, 2)"),
    (e) => e instanceof EngineError && e.code() === "22003");
  console.log("host function lanes verified");
} finally {
  await db.close();
}
`
                                    : topic === "host-aggregates"
                                      ? `import assert from "node:assert/strict";
import { openDatabase } from "jed-ts";
const db = await openDatabase("tracker.jed", { extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  const rows = await db.all("SELECT project_id, sum_sq(priority) AS sq, tags(tags('#', id::text) ORDER BY id) FILTER (WHERE priority >= 1) AS tags FROM issues WHERE id <= 6 AND project_id <= 2 GROUP BY project_id ORDER BY project_id");
  for (const r of rows) console.log(\`\${r.project_id} \${r.sq} \${r.tags}\`);
  assert.deepEqual(rows, [
    { project_id: 1n, sq: 4n, tags: "[#3]" }, { project_id: 2n, sq: 2n, tags: "[#2, #4]" },
  ]);
  assert.equal((await db.get("SELECT sum_sq(priority) AS sq FROM issues WHERE id > 100")).sq, 0n);
  console.log("host aggregates verified");
} finally {
  await db.close();
}
`
                                      : topic === "host-aggregate-extras"
                                        ? `import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import { createMemoryDatabase } from "jed-ts";
const db = await createMemoryDatabase({ extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  await db.executeScript(readFileSync("issue-tracker.sql", "utf8"));
  await db.execute("CREATE TABLE issue_estimate (id i64 PRIMARY KEY REFERENCES issues(id), v i64)");
  await db.execute("INSERT INTO issue_estimate VALUES (1, 5), (2, NULL), (3, 7), (4, 1)");
  const rows = await db.all("SELECT id, msum(v) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) AS s, missing(v) OVER () AS m, rows(*) OVER () AS n FROM issue_estimate ORDER BY id");
  for (const r of rows) console.log(\`\${r.id} \${r.s} \${r.m} \${r.n}\`);
  assert.deepEqual(rows.map((r) => r.s), [5n, 5n, 7n, 8n]);
  console.log("host aggregate extras verified");
} finally {
  await db.close();
}
`
                                        : topic === "host-set-functions"
                                          ? `import assert from "node:assert/strict";
import { openDatabase } from "jed-ts";
const db = await openDatabase("tracker.jed", { extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  const words = await db.all("SELECT i.id, w.pos, w.word FROM issues AS i, words(i.title) AS w WHERE i.id <= 2 ORDER BY i.id, w.pos");
  for (const r of words) console.log(\`\${r.id} \${r.pos} \${r.word}\`);
  assert.equal(words.length, 6);
  const counted = await db.all("SELECT * FROM countdown(1000000000) LIMIT 3");
  for (const r of counted) console.log(\`\${r.countdown}\`);
  assert.deepEqual(counted.map((r) => r.countdown), [1000000000n, 999999999n, 999999998n]);
  console.log("host set functions verified");
} finally {
  await db.close();
}
`
                                          : topic === "host-window-functions"
                                            ? `import assert from "node:assert/strict";
import { openDatabase } from "jed-ts";
const db = await openDatabase("tracker.jed", { extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  const rows = await db.all("SELECT id, prev(priority) OVER w AS p, spread(priority) OVER (w ROWS 1 PRECEDING) AS s FROM issues WHERE id <= 5 WINDOW w AS (PARTITION BY project_id ORDER BY id) ORDER BY id");
  for (const r of rows) console.log(\`\${r.id} \${r.p ?? "NULL"} \${r.s}\`);
  assert.deepEqual(rows.map((r) => r.s), [0n, 1n, 0n, 0n, 0n]);
  console.log("host window functions verified");
} finally {
  await db.close();
}
`
                                            : topic === "host-ordered-set-aggregates"
                                              ? `import assert from "node:assert/strict";
import { openDatabase } from "jed-ts";
const db = await openDatabase("tracker.jed", { extensionModule: new URL("./example.ts", import.meta.url).href });
try {
  const rows = await db.all("SELECT project_id, nth_smallest(2) WITHIN GROUP (ORDER BY priority) AS second, nth_smallest(1) WITHIN GROUP (ORDER BY priority DESC) AS top, below(1) WITHIN GROUP (ORDER BY priority) AS under FROM issues WHERE id <= 6 AND project_id <= 2 GROUP BY project_id ORDER BY project_id");
  for (const r of rows) console.log(\`\${r.project_id} \${r.second} \${r.top} \${r.under}\`);
  assert.deepEqual(rows.map((r) => r.under), [1n, 1n]);
  console.log("host ordered-set aggregates verified");
} finally {
  await db.close();
}
`
                                              : 'await import("./example.ts");\n';
      writeFileSync(join(directory, "run.mjs"), launcher);
      // A leaked execution worker keeps the child alive and fails the timeout.
      const { stdout } = await run(process.execPath, ["run.mjs"], {
        cwd: directory,
        timeout: 20000,
      });
      for (const expected of example.output) {
        assert.ok(stdout.includes(expected), `expected ${JSON.stringify(expected)} in ${stdout}`);
      }
      if (example.query) {
        const db = await openDatabase(join(directory, example.database!));
        try {
          assert.deepEqual(await db.all(example.query), example.rows);
        } finally {
          await db.close();
        }
      }
    } finally {
      rmSync(directory, { recursive: true, force: true });
    }
  });
}
