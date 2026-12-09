// A json, jsonb or jsonpath value from the host — a bind parameter or a host function's result — is
// read through its type's input (api.md §5, extensibility.md §4.2, jsonpath.md §1): json_in checks a
// json text (22P02), jsonb_in rebuilds a jsonb value from its text, and jsonpath_in compiles a path
// and keeps its canonical text (42601 for a malformed one). These bind host value kinds the corpus's
// `# params:` directive does not spell (a json, jsonb or jsonpath Value) and host kernels the corpus
// cannot register; the text-parameter cases are in suites/types/host_json_args_jed.test. Mirrors
// impl/go/host_json_input_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  type HostFunctionSpec,
  type VarLane,
} from "../src/lib.ts";
import { Decimal } from "../src/decimal.ts";
import type { Session } from "../src/shared.ts";
import {
  arrayValue,
  jsonbValue,
  jsonPathValue,
  jsonValue,
  nullValue,
  render,
  textValue,
  type Value,
} from "../src/value.ts";
import { queryOutcome } from "./util.ts";

function dbExt(environment: Environment, stmts: string[] = []): Session {
  const s = createMemoryDatabase({ environment }).session();
  for (const stmt of stmts) s.execute(stmt);
  return s;
}

function rowsOf(s: Session, sql: string, params: Value[] = []): Value[][] {
  const o = queryOutcome(s, sql, params);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows;
}

function oneVal(s: Session, sql: string, params: Value[] = []): Value {
  const rows = rowsOf(s, sql, params);
  assert.equal(rows.length, 1, sql);
  return rows[0]![0]!;
}

function show(v: Value): string {
  return v.kind === "null" ? "NULL" : render(v);
}

// errOf is the EngineError running sql raises, or null.
function errOf(s: Session, sql: string, params: Value[] = []): EngineError | null {
  try {
    queryOutcome(s, sql, params);
  } catch (e) {
    if (e instanceof EngineError) return e;
    throw e;
  }
  return null;
}

function wantErr(s: Session, sql: string, code: string, params: Value[] = []): EngineError {
  const e = errOf(s, sql, params);
  assert.ok(e !== null, `${sql}: no error, want ${code}`);
  assert.equal(e.code(), code, `${sql}: ${e.message}`);
  return e;
}

// laneStrings is a varbytes lane's rows.
function laneStrings(l: VarLane): string[] {
  const dec = new TextDecoder();
  const out: string[] = [];
  let start = 0;
  for (const end of l.ends) {
    out.push(dec.decode(l.blob.subarray(start, end)));
    start = end;
  }
  return out;
}

const UTF8 = new TextEncoder();

// A malformed json result of a host function — row, batch or lane kernel — is 22P02 at the call, so
// no malformed json reaches an operator (json's `->` walks the text assuming it well formed), a codec
// or a column.
test("a host json result is read through json_in", () => {
  const doc = (s: string): string => (s === "bad" ? '{"a": ' : s);
  const str = (v: Value): string => (v.kind === "text" ? v.text : "");
  const fns: HostFunctionSpec[] = [
    {
      name: "row_doc",
      argTypes: ["text"],
      result: "json",
      kernel: (_ctx, args) => jsonValue(doc(str(args[0]!))),
    },
    {
      name: "batch_doc",
      argTypes: ["text"],
      result: "json",
      batchKernel: (_ctx, args, out) => {
        for (const v of args[0]!) out.push(jsonValue(doc(str(v))));
      },
    },
    {
      name: "lane_doc",
      argTypes: ["text"],
      result: "json",
      laneKernel: (_ctx, args, out) => {
        const o = out as Uint8Array[];
        laneStrings(args[0] as VarLane).forEach((v, i) => {
          o[i] = UTF8.encode(doc(v));
        });
      },
    },
  ];
  const b = Environment.builder();
  for (const f of fns) b.registerFunction({ ...f, volatility: "immutable" });
  const s = dbExt(b.build(), [
    "CREATE TABLE d (id i32 PRIMARY KEY, src text)",
    `INSERT INTO d VALUES (1, '{"a": 1}'), (2, 'bad'), (3, '[2]')`,
    "CREATE TABLE j (id i32 PRIMARY KEY, j json)",
  ]);
  for (const fn of ["row_doc", "batch_doc", "lane_doc"]) {
    assert.equal(show(oneVal(s, `SELECT ${fn}('{"a" :1}') -> 'a'`)), "1", `${fn} -> 'a'`);
    for (const q of [
      `SELECT ${fn}(src) -> 'a' FROM d ORDER BY id`,
      `SELECT ${fn}('bad')`,
      `INSERT INTO j SELECT id, ${fn}(src) FROM d`,
    ]) {
      wantErr(s, q, "22P02");
    }
    const e = wantErr(s, `SELECT ${fn}(src) FROM d ORDER BY id`, "22P02");
    assert.ok(e.message.endsWith("invalid input syntax for type json"), `${fn}: ${e.message}`);
  }
  assert.equal(
    show(oneVal(s, "SELECT count(*) FROM j")),
    "0",
    "a malformed json result was stored",
  );
});

// A host function's jsonpath result is compiled by jsonpath_in and replaced by its canonical text; a
// malformed one is 42601 at the call. Before format v75 the kernel's text was returned as written.
test("a host jsonpath result is canonical", () => {
  const fns: HostFunctionSpec[] = [
    {
      name: "row_path",
      argTypes: ["text"],
      result: "jsonpath",
      kernel: (_ctx, args) => jsonPathValue(args[0]!.kind === "text" ? args[0]!.text : ""),
    },
    {
      name: "lane_path",
      argTypes: ["text"],
      result: "jsonpath",
      laneKernel: (_ctx, args, out) => {
        const o = out as Uint8Array[];
        laneStrings(args[0] as VarLane).forEach((v, i) => {
          o[i] = UTF8.encode(v);
        });
      },
    },
  ];
  const b = Environment.builder();
  for (const f of fns) b.registerFunction({ ...f, volatility: "immutable" });
  const s = dbExt(b.build(), ["CREATE TABLE p (id i32 PRIMARY KEY, p jsonpath)"]);
  for (const fn of ["row_path", "lane_path"]) {
    const v = oneVal(s, `SELECT ${fn}('lax $ . a [*]')`);
    assert.ok(v.kind === "jsonpath" && v.text === '$."a"[*]', `${fn}: ${show(v)}`);
    assert.equal(
      show(oneVal(s, `SELECT jsonb_path_query_first('{"a": [5]}', ${fn}('$ . a[0]'))`)),
      "5",
      `${fn} in a path function`,
    );
    wantErr(s, `SELECT ${fn}('$.(')`, "42601");
    s.execute("DELETE FROM p");
    s.execute(`INSERT INTO p VALUES (1, ${fn}('$ . b'))`);
    assert.equal(show(oneVal(s, "SELECT p FROM p")), '$."b"', `${fn} stored`);
  }
});

// A json, jsonb or jsonpath parameter accepts the matching host value or its text form, read through
// the type's input (api.md §5): a text value binds to a jsonpath parameter (42804 before v75), a
// jsonpath value is canonicalized, a malformed json value is 22P02, and a jsonb value is rebuilt by
// jsonb_in. Containers are read element by element.
test("json parameters are read through their input", () => {
  const s = dbExt(Environment.builder().build(), [
    "CREATE TABLE p (id i32 PRIMARY KEY, p jsonpath, ps jsonpath[], j json, b jsonb)",
  ]);
  const doc = '{"a": [1, 2]}';
  for (const path of [textValue("$ . a[*] ? (@ > 1)"), jsonPathValue("$ . a[*] ? (@ > 1)")]) {
    assert.equal(show(oneVal(s, `SELECT jsonb_path_exists('${doc}', $1)`, [path])), "true");
    assert.equal(show(oneVal(s, `SELECT '${doc}'::jsonb @? $1`, [path])), "true");
    const v = oneVal(s, "SELECT $1::jsonpath", [path]);
    assert.ok(v.kind === "jsonpath" && v.text === '$."a"[*]?(@ > 1)', `$1::jsonpath: ${show(v)}`);
  }
  for (const bad of [textValue("$.("), jsonPathValue("$.(")]) {
    wantErr(s, "SELECT jsonb_path_exists('{}', $1)", "42601", [bad]);
    wantErr(s, "INSERT INTO p (id, p) VALUES (9, $1)", "42601", [bad]);
  }
  s.execute("DELETE FROM p");
  const num = (n: bigint) => ({ kind: "number" as const, dec: Decimal.fromBigInt(n) });
  queryOutcome(s, "INSERT INTO p VALUES (1, $1, $2, $3, $4)", [
    jsonPathValue("$ . x"),
    arrayValue([jsonPathValue("$ . y"), textValue("strict $.z"), nullValue()]),
    jsonValue('{"k" : 1, "k": 2}'),
    jsonbValue({
      kind: "object",
      members: [
        { key: "z", value: num(1n) },
        { key: "a", value: num(2n) },
        { key: "a", value: num(3n) },
      ],
    }),
  ]);
  const row = rowsOf(s, "SELECT p, ps, j, b, b -> 'a' FROM p")[0]!;
  assert.deepEqual(row.map(show), [
    '$."x"',
    '{"$.\\"y\\"","strict $.\\"z\\"",NULL}',
    '{"k" : 1, "k": 2}',
    '{"a": 3, "z": 1}',
    "3",
  ]);
  wantErr(s, "INSERT INTO p (id, j) VALUES (2, $1)", "22P02", [jsonValue('{"a": ')]);
  wantErr(s, "SELECT $1::json -> 'a'", "22P02", [jsonValue('{"a": ')]);
  wantErr(s, "INSERT INTO p (id, ps) VALUES (2, $1)", "42601", [
    arrayValue([jsonPathValue("$.(")]),
  ]);
});
