// Host types (spec/design/host-types.md): the registration surface and the host-value seams the
// corpus cannot reach (CLAUDE.md §7) — registration errors, parameter binding, the checked kernel
// result, the version-mismatch verdict, the GiST bound size limit, the reopen verdict without the
// extension — and the host_inet_table.jed golden (format v67, §8), written byte-identically and read
// back clean under the inet example extension — and, for the layout classes (§2.1), the class
// registration errors, the layout-mismatch verdict and the host_layouts_table.jed golden (format v70)
// under the layouts example extension; for the kinds of §2.3, the custom-key and not-comparable
// registration errors and the kind-mismatch verdict; and, for the typmods of §2.5, the registration
// errors, typmod_in's error mapping, the descriptor's typmod surviving a reopen, and a use recorded
// with a typmod reopened under a registration without one; and, for the bool class (layout-classes.md
// §13.7 7d), its registration errors, value forms and parameter binding, boolean as a preloaded type,
// and the host_bool_table.jed golden (format v71); and the floats (7f), the string types (7g), and
// decimal and interval (7h) as preloaded types.
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import { registerInet } from "../src/hostext/inet.ts";
import { registerLayouts } from "../src/hostext/layouts.ts";
import {
  attachFile,
  attachMemory,
  createDatabase,
  createMemoryDatabase,
  type Database,
  EngineError,
  Environment,
  type EnvironmentBuilder,
  type HostGistOpclassSpec,
  hostBoolValue,
  hostIntValue,
  hostValue,
  type IntegritySkip,
  openDatabase,
  type Value,
} from "../src/lib.ts";
import { Engine, execute, loadEngine } from "../src/tooling.ts";
import { InputZone } from "../src/timezone.ts";
import { toImage } from "../src/format.ts";
import {
  decodeTypeDirEntry,
  PRELOADED_TYPE_VERSION,
  preloadedDirIdent,
} from "../src/type_directory.ts";
import {
  BOOL_HOST,
  BPCHAR_HOST,
  builtinTypeName,
  BYTEA_HOST,
  DATE_HOST,
  DECIMAL_HOST,
  F32_HOST,
  F64_HOST,
  HOST_CLASS_CODE_OK,
  I16_HOST,
  I32_HOST,
  I64_HOST,
  INTERVAL_HOST,
  JSON_HOST,
  JSON_RT,
  JSONB_RT,
  JSONPATH_RT,
  rtInClass,
  rtIsJson,
  rtIsJsonPath,
  rtIsJsonb,
  storedHostValue,
  JSONB_HOST,
  JSONPATH_HOST,
  parseTypeInput,
  parseTypeInputIn,
  builtinSigNamed,
  builtinTypeNamed,
  preloadedNamed,
  preloadedOfScalar,
  sigType,
  TEXT_HOST,
  TIME_HOST,
  TIMESTAMP_HOST,
  TIMESTAMPTZ_HOST,
  type TypmodParts,
  typeSlotEntry,
  NO_TYPMOD_PARTS,
} from "../src/host_type.ts";
import {
  colTypeHost,
  colTypeKeyable,
  hostColType,
  scalarColType,
  storeColType,
} from "../src/catalog.ts";
import {
  ALL_SCALAR_TYPES,
  arrayT,
  hostT,
  jsonT,
  jsonbT,
  jsonpathT,
  scalarT,
  typeIsTimestamp,
  typeIsTimestamptz,
  scalarTypeFromName,
  typeAsScalar,
  typeCanonicalName,
  typeIsBytea,
  typeIsCollatable,
  typeIsDecimal,
  typeIsFloat,
  typeIsInteger,
  typeIsInterval,
  typeEquatable,
  typeIsJson,
  typeIsJsonb,
  typeIsJsonPath,
  scalarIsKeyable,
  typeIsTextLike,
  typeKeyScalar,
  typeScalar,
  type Type,
} from "../src/types.ts";
import {
  boolValue,
  bpcharValue,
  dateValue,
  decimalValue,
  float32Value,
  float64Value,
  intValue,
  intervalValue,
  jsonValue,
  render,
  textValue,
  timestamptzValue,
  timestampValue,
} from "../src/value.ts";
import { LAYOUT_CLASSES } from "../src/layout_gen.ts";
import { isClass } from "../src/layout.ts";
import { ginElementAdmitted } from "../src/executor.ts";
import { specPath } from "./tomlmini.ts";
import { bytesEqual, queryOutcome } from "./util.ts";

const scratch = mkdtempSync(join(tmpdir(), "jed-host-types-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

const UTF8 = new TextEncoder();
const UTF8_DECODE = new TextDecoder();

// blob is a toy host type: its body is its text, its GiST leaf key the whole body.
function blobType(version: number) {
  return {
    name: "blob",
    componentId: "test/blob",
    version,
    input: (s: string): Uint8Array => {
      if (s.startsWith("!")) throw new EngineError("invalid_text_representation", "bad blob");
      return UTF8.encode(s);
    },
    output: (b: Uint8Array): string => UTF8_DECODE.decode(b),
  };
}

// stateOf runs fn and returns the SQLSTATE it throws, "" when it succeeds.
function stateOf(fn: () => unknown): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    return `?${String(e)}`;
  }
  return "";
}

// run is one statement's rows, cells `|`-joined and rows `; `-joined, or "ERROR <code>: <message>".
function run(db: Database, sql: string, params: Value[] = []): string {
  try {
    const out: string[] = [];
    const rows = db.query(sql, params);
    try {
      for (const row of rows)
        out.push(row.map((v) => (v.kind === "null" ? "NULL" : render(v))).join("|"));
    } finally {
      rows.close(); // release the cursor's reader pin (a live one blocks a later detach)
    }
    return out.join("; ");
  } catch (e) {
    if (e instanceof EngineError) return `ERROR ${e.message}`;
    throw e;
  }
}

function inetEnv(): Environment {
  return registerInet(Environment.builder()).build();
}

// The exact error text of generic and prefix operators (grammar.md §4) and of operator registration
// (extensibility.md §4.2.2), which must be byte-identical across cores (CLAUDE.md §8; the corpus
// checks only SQLSTATEs). Mirrors generic_operator_messages (Rust) and TestGenericOperatorMessages
// (Go): the statements and wanted lines are the same in all three.
// mismatchPattern is the error a host-type mismatch reports: a comparison's operator error, 42883
// (error-fields.md §10.2), or 42804 for an assignment, a cast or a non-boolean condition.
function mismatchPattern(sql: string): RegExp {
  return sql.startsWith("SELECT ") && sql.includes(" = ") ? /^ERROR 42883:/ : /^ERROR 42804:/;
}

test("generic operator messages", () => {
  const db = createMemoryDatabase({ environment: layoutsEnv() });
  const at64 = "@".repeat(64);
  for (const [sql, want] of [
    ["SELECT 1 <-> 2", "ERROR 42883: operator does not exist: i32 <-> i32"],
    ["SELECT 'a' <-> 'b'", 'ERROR 22P02: invalid input syntax for type ord64: "a"'],
    ["SELECT NULL <-> 1.5", "ERROR 42883: operator does not exist: unknown <-> decimal"],
    ["SELECT '#1'::ord64 <-> 1", "ERROR 42883: operator does not exist: ord64 <-> i32"],
    ["SELECT 2 ^ 3", "ERROR 42883: operator does not exist: i32 ^ i32"],
    ["SELECT @ 1", "ERROR 42883: operator does not exist: @ i32"],
    ["SELECT <-> '#1'::ord64", "ERROR 42883: operator does not exist: <-> ord64"],
    ["SELECT || 'x'", "ERROR 42883: operator does not exist: || text"],
    ["SELECT ~ 'x'::text", "ERROR 42883: operator does not exist: ~ text"],
    ["SELECT 1 */ 2", "ERROR 42883: operator does not exist: i32 */ i32"],
    ["SELECT ^ 1", "ERROR 42601: expected an expression"],
    [`SELECT 1 ${at64} 2`, `ERROR 42601: operator too long at or near "${at64}"`],
  ] as const) {
    assert.equal(run(db, sql), want, sql);
  }
  db.close();
  for (const [symbol, want] of [
    ["a", 'ERROR 42601: "a" is not an operator'],
    ["=>", 'ERROR 42601: "=>" is not an operator'],
    ["=", "ERROR 0A000: operator = cannot be overloaded"],
    ["~", "ERROR 42P13: the infix ~ predicate must return boolean"],
    ["~~", "ERROR 42P13: the infix ~~ predicate must return boolean"],
  ] as const) {
    let got = "";
    try {
      registerLayouts(Environment.builder()).registerOperator({
        symbol,
        function: "ord_distance",
        left: "ord64",
        right: "ord64",
      });
    } catch (e) {
      got = e instanceof EngineError ? `ERROR ${e.message}` : `?${String(e)}`;
    }
    assert.equal(got, want, `registerOperator(${symbol})`);
  }
});

test("host type registration errors", () => {
  const b: EnvironmentBuilder = Environment.builder();
  const input = (): Uint8Array => new Uint8Array();
  const output = (): string => "";
  for (const [spec, want] of [
    [{ name: "Blob", componentId: "c", input, output }, "42602"],
    [{ name: "9x", componentId: "c", input, output }, "42602"],
    [{ name: "text", componentId: "c", input, output }, "42710"],
    [{ name: "int4", componentId: "c", input, output }, "42710"],
    [{ name: "record", componentId: "c", input, output }, "42710"],
    [{ name: "ok", componentId: "", input, output }, "22023"],
    [
      { name: "ok", componentId: "c", input: undefined as unknown as typeof input, output },
      "22023",
    ],
  ] as const) {
    assert.equal(
      stateOf(() => b.registerType(spec)),
      want,
      `registerType(${spec.name})`,
    );
  }
  b.registerType(blobType(0));
  assert.equal(
    stateOf(() => b.registerType(blobType(0))),
    "42710",
    "duplicate type",
  );

  const fn = (name: string, argTypes: string[], result: string, kernel: (a: Value[]) => Value) =>
    b.registerFunction({ name, argTypes, result, kernel: (_ctx, a) => kernel(a) });
  fn("blob_text", ["blob"], "text", (a) => {
    const v = a[0]!;
    if (v.kind !== "host") throw new Error("a blob argument");
    return textValue(UTF8_DECODE.decode(v.body));
  });
  fn("blob_id", ["blob"], "blob", (a) => a[0]!);
  fn("blob_has", ["blob", "blob"], "bool", () => boolValue(true));
  fn("blob_bad", ["blob"], "blob", () => textValue("x"));

  for (const [source, target, fnName, want] of [
    ["nope", "text", "blob_text", "42704"],
    // A cast between two built-in types is refused, before its function is looked up: the
    // registering component owns neither type (builtin-registration.md D1).
    ["i32", "text", "blob_text", "42501"],
    ["blob", "blob", "blob_id", "42P17"],
    ["blob", "text", "missing", "42883"],
    ["blob", "text", "blob_text", ""],
    ["blob", "text", "blob_text", "42710"],
  ] as const) {
    assert.equal(
      stateOf(() => b.registerCast({ source, target, function: fnName, context: "explicit" })),
      want,
      `registerCast(${source}, ${target}, ${fnName})`,
    );
  }
  for (const [symbol, fnName, left, right, want] of [
    // A symbol must lex as exactly one operator token (grammar.md §4).
    ["", "blob_has", "blob", "blob", "42601"],
    ["a", "blob_has", "blob", "blob", "42601"],
    [" <->", "blob_has", "blob", "blob", "42601"],
    ["<->-", "blob_has", "blob", "blob", "42601"],
    ["=>", "blob_has", "blob", "blob", "42601"],
    ["--", "blob_has", "blob", "blob", "42601"],
    ["/*", "blob_has", "blob", "blob", "42601"],
    ["@".repeat(64), "blob_has", "blob", "blob", "42601"],
    // The closed comparison and pattern symbols (builtin-registration.md D8).
    ["=", "blob_has", "blob", "blob", "0A000"],
    ["!=", "blob_has", "blob", "blob", "0A000"],
    ["~", "blob_has", "blob", "blob", ""],
    ["~", "missing", "text", "text", "0A000"],
    ["~", "missing", "uuid", "bytea", "0A000"],
    ["~*", "blob_has", "blob", "blob", "0A000"],
    ["!~", "blob_has", "blob", "blob", "0A000"],
    ["!~*", "blob_has", "blob", "blob", "0A000"],
    ["~~", "blob_has", "blob", "blob", ""],
    ["~~", "missing", "text", "text", "0A000"],
    ["~~*", "blob_has", "blob", "blob", "0A000"],
    ["!~~", "blob_has", "blob", "blob", "0A000"],
    ["!~~*", "blob_has", "blob", "blob", "0A000"],
    // A generic operator: any other symbol (D11).
    ["&", "blob_has", "blob", "blob", ""],
    ["<->", "blob_has", "blob", "blob", ""],
    ["@-", "blob_has", "blob", "blob", ""],
    ["@".repeat(63), "blob_has", "blob", "blob", ""],
    // `^` is ranked on its own rung but has no built-in meaning.
    ["^", "blob_has", "blob", "blob", ""],
    ["<->", "blob_has", "blob", "blob", "42723"],
    ["@>", "blob_has", "blob", "nope", "42704"],
    ["@>", "missing", "blob", "blob", "42883"],
    ["@>", "blob_has", "blob", "blob", ""],
    ["@>", "blob_has", "blob", "blob", "42723"],
  ] as const) {
    assert.equal(
      stateOf(() => b.registerOperator({ symbol, function: fnName, left, right })),
      want,
      `registerOperator(${symbol}, ${fnName}, ${left}, ${right})`,
    );
  }
  const union = (a: Uint8Array): Uint8Array => a;
  const consistent = (): boolean => true;
  const opclassCases: [string, HostGistOpclassSpec, string][] = [
    ["nope", { name: "x", union, consistent }, "42704"],
    ["blob", { name: "", union, consistent }, "42602"],
    ["blob", { name: "x", consistent } as unknown as HostGistOpclassSpec, "22023"],
    [
      "blob",
      { name: "x", union, consistent, operators: [{ symbol: "&&", right: "blob" }] },
      "42883",
    ],
    [
      "blob",
      { name: "blob_ops", union, consistent, operators: [{ symbol: "@>", right: "blob" }] },
      "",
    ],
    ["blob", { name: "y", union, consistent }, "42710"],
  ];
  for (const [typeName, spec, want] of opclassCases) {
    assert.equal(
      stateOf(() => b.registerGistOpclass(typeName, spec)),
      want,
      `registerGistOpclass(${typeName}, ${spec.name})`,
    );
  }

  const db = createMemoryDatabase({ environment: b.build() });
  try {
    assert.equal(run(db, "CREATE TABLE t (id i32 PRIMARY KEY, v blob)"), "");
    assert.equal(run(db, "CREATE INDEX t_v ON t USING gist (v)"), "");
    const insert = "INSERT INTO t VALUES ((SELECT count(*) FROM t)::i32 + 1, $1)";
    // Parameters: a host value of the type, or text through the input; another type is the store
    // mismatch 42804 (layout-classes.md §13.1).
    for (const [arg, want] of [
      [hostValue("blob", UTF8.encode("a")), ""],
      [textValue("b"), ""],
      [textValue("!b"), "22P02"],
      [hostValue("other", UTF8.encode("c")), "42804"],
    ] as const) {
      assert.equal(
        stateOf(() => db.execute(insert, [arg])),
        want,
        `bind ${render(arg)}`,
      );
    }
    // A kernel result of another type is 22000 (the checked-result rule).
    assert.match(run(db, "SELECT blob_bad(v) FROM t"), /^ERROR 22000:/);
    // A table in an attached database may use a host type (layout-classes.md §13.8 item 8): each
    // file resolves its own type directory against the handle's one registry.
    db.attach("aux", attachMemory(), false);
    for (const sql of [
      "CREATE TABLE aux.t (v blob)",
      "CREATE TABLE aux.u (v blob[])",
      "CREATE TABLE aux.w (id i32)",
      "ALTER TABLE aux.w ADD COLUMN v blob",
    ]) {
      assert.equal(
        stateOf(() => db.execute(sql)),
        "",
        sql,
      );
    }
    // A leaf bound over 1024 bytes is 54000 at the write.
    assert.equal(
      stateOf(() => db.execute("INSERT INTO t VALUES (99, $1)", [textValue("x".repeat(1025))])),
      "54000",
    );
    assert.equal(
      stateOf(() => db.execute("INSERT INTO t VALUES (99, $1)", [textValue("x".repeat(1024))])),
      "",
    );
  } finally {
    db.close();
  }
});

// bytea is the preloaded type of class varbytes (layout-classes.md §13.7): its name is a built-in
// name, a value is never a host value at the API (the API's bytea form, an empty host-type name), a
// host function over it resolves (a bare literal read by byteain), a host varbytes type stays an
// island beside it, and it is available in an attached database. Mirrors Go's
// TestByteaIsAPreloadedType.
test("bytea is a preloaded type", () => {
  const b: EnvironmentBuilder = Environment.builder();
  assert.equal(
    stateOf(() => b.registerType({ ...blobType(0), name: "bytea", componentId: "test/bytea" })),
    "42710",
    "registerType(bytea)",
  );
  b.registerType(blobType(0));
  b.registerFunction({
    name: "bytea_echo",
    argTypes: ["bytea"],
    result: "bytea",
    kernel: (_ctx, a) => {
      // The kernel sees the API's bytea form.
      if (a[0]!.kind !== "bytea") throw new Error("a bytea argument");
      return a[0]!;
    },
  });
  b.registerFunction({
    name: "bytea_uuid",
    argTypes: ["bytea"],
    result: "uuid",
    kernel: () => ({ kind: "uuid", bytes: new Uint8Array(16) }),
  });
  // A host operator over a preloaded type registers and resolves where no built-in one does.
  for (const ty of ["bytea", "uuid"]) {
    b.registerFunction({
      name: `${ty}_op`,
      argTypes: [ty, ty],
      result: "bool",
      kernel: () => boolValue(true),
    });
    assert.equal(
      stateOf(() => b.registerOperator({ symbol: "+", function: `${ty}_op`, left: ty, right: ty })),
      "",
      `registerOperator(+, ${ty}, ${ty})`,
    );
  }
  // One a built-in operator already accepts is 42723 (extensibility.md §4.2.2): bytea || bytea.
  assert.equal(
    stateOf(() =>
      b.registerOperator({ symbol: "||", function: "bytea_op", left: "bytea", right: "bytea" }),
    ),
    "42723",
    "registerOperator(||, bytea, bytea)",
  );
  // A cast between bytea and uuid is between two built-in types, which no host owns
  // (builtin-registration.md D1): 42501, whether or not the pair has one.
  assert.equal(
    stateOf(() =>
      b.registerCast({
        source: "bytea",
        target: "uuid",
        function: "bytea_uuid",
        context: "explicit",
      }),
    ),
    "42501",
    "registerCast(bytea, uuid)",
  );
  const db = createMemoryDatabase({ environment: b.build() });
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY, b bytea, x blob)");
    db.execute("INSERT INTO t VALUES (1, '\\x00ff', 'a')");
    const one = (sql: string): Value => [...db.query(sql)][0]![0]!;
    const echo = one("SELECT bytea_echo('\\x0102')");
    assert.deepStrictEqual(echo, { kind: "bytea", bytes: new Uint8Array([1, 2]) });
    assert.equal(render(echo), "\\x0102");
    assert.deepStrictEqual(one("SELECT bytea_echo(b) FROM t"), {
      kind: "bytea",
      bytes: new Uint8Array([0, 255]),
    });
    assert.deepStrictEqual(one("SELECT b FROM t"), {
      kind: "bytea",
      bytes: new Uint8Array([0, 255]),
    });
    // A bytea parameter in the API's form binds as the preloaded type's value.
    assert.equal(
      run(db, "SELECT $1::bytea = b FROM t", [{ kind: "bytea", bytes: new Uint8Array([0, 255]) }]),
      "true",
    );
    assert.equal(run(db, "SELECT b + b FROM t"), "true");
    assert.equal(run(db, "SELECT b < '\\x01'::bytea FROM t"), "true");
    assert.match(run(db, "SELECT b = x FROM t"), /^ERROR 42883:/);
    assert.match(run(db, "SELECT x = b FROM t"), /^ERROR 42883:/);
    // DDL over the name answers as over any built-in type name (here i32).
    for (const ddl of [
      "DROP TYPE %s",
      "ALTER TYPE %s ADD VALUE 'x'",
      "ALTER TYPE %s RENAME TO z",
    ]) {
      assert.equal(
        stateOf(() => db.execute(ddl.replace("%s", "bytea"))),
        stateOf(() => db.execute(ddl.replace("%s", "i32"))),
        ddl,
      );
    }
    // Always available: an attached database's table may hold bytea (unlike a host type).
    db.attach("aux", attachMemory(), false);
    assert.equal(
      stateOf(() => db.execute("CREATE TABLE aux.t (id i32 PRIMARY KEY, b bytea)")),
      "",
    );
    assert.equal(
      stateOf(() => db.execute("INSERT INTO aux.t VALUES (1, '\\xab')")),
      "",
    );
    assert.equal(run(db, "SELECT b FROM aux.t"), "\\xab");
  } finally {
    db.close();
  }
});

// i16, i32 and i64 are the preloaded types of classes int16, int32 and int64 (layout-classes.md
// §13.7 7b): their names (aliases included) are built-in names, their values stay inline and are
// never host values, a host function over one resolves, and a host integer-class type stays an
// island beside them. Mirrors Go's TestIntegersArePreloadedTypes.
test("the integers are preloaded types", () => {
  for (const [e, st, _code, cls, lookup] of [
    [I16_HOST, "i16", 1, "int16", "smallint"],
    [I32_HOST, "i32", 2, "int32", "integer"],
    [I64_HOST, "i64", 3, "int64", "bigint"],
  ] as const) {
    assert.ok(e.preloaded() && e.inline && e.scalar === st && e.cls === cls, `${st}: entry`);
    assert.equal(preloadedOfScalar(st), e, `${st}: preloadedOfScalar`);
    assert.equal(e.category, "N", `${st}: category`);
    assert.equal(e.preferred, false, `${st}: preferred`);
    // The catalog binding names the entry; every scalar reader reads the entry's own scalar.
    const dt = scalarT(st);
    assert.ok(dt.kind === "scalar" && dt.scalar === st && dt.entry === e, `${st}: Type`);
    assert.equal(typeScalar(dt), st);
    assert.equal(hostT(e), dt, `${st}: hostT`);
    assert.deepStrictEqual(hostColType(e), scalarColType(st), `${st}: hostColType`);
    assert.equal(colTypeHost(hostColType(e)), null, `${st}: stored inline`);
    // The input is int2in/int4in/int8in, with its 22P02 and 22003; the value is inline.
    assert.deepStrictEqual(parseTypeInput(e, " -12 "), intValue(-12n), `${st}: input`);
    assert.equal(
      stateOf(() => parseTypeInput(e, "x")),
      "22P02",
      `${st}: input x`,
    );
    assert.equal(
      stateOf(() => parseTypeInput(e, "99999999999999999999")),
      "22003",
      `${st}: input overflow`,
    );
    assert.equal(e.intOutput!(-12n), "-12", `${st}: output`);
    // The SQL names, aliases included, find the built-in scalar the entry is bound to.
    assert.equal(scalarTypeFromName(lookup), st, `${st}: ${lookup}`);
  }
  const decimalIn = (s: string): bigint => BigInt(s);
  const decimalOut = (v: bigint): string => v.toString();
  const b: EnvironmentBuilder = Environment.builder();
  for (const name of [
    "i16",
    "i32",
    "i64",
    "int",
    "integer",
    "bigint",
    "smallint",
    "int2",
    "int4",
    "int8",
  ]) {
    assert.equal(
      stateOf(() =>
        b.registerType({
          name,
          componentId: `test/${name}`,
          class: "int64",
          input: decimalIn,
          output: decimalOut,
        }),
      ),
      "42710",
      `registerType(${name})`,
    );
  }
  b.registerType({
    name: "n64",
    componentId: "test/n64",
    class: "int64",
    input: decimalIn,
    output: decimalOut,
  });
  b.registerFunction({
    name: "i64_twice",
    argTypes: ["bigint"],
    result: "i64",
    kernel: (_ctx, a) => {
      // The kernel sees the inline integer.
      const v = a[0]!;
      if (v.kind !== "int") throw new Error("an inline integer argument");
      return intValue(2n * v.int);
    },
  });
  b.registerFunction({
    name: "i32_to_i64",
    argTypes: ["i32"],
    result: "i64",
    kernel: (_ctx, a) => a[0]!,
  });
  // A cast between two integers is between two built-in types, which no host owns
  // (builtin-registration.md D1): 42501, whether or not the pair has one.
  assert.equal(
    stateOf(() =>
      b.registerCast({ source: "i32", target: "i64", function: "i32_to_i64", context: "explicit" }),
    ),
    "42501",
    "registerCast(i32, i64)",
  );
  const env = b.build();
  const db = createMemoryDatabase({ environment: env });
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY, i i64, n n64, d date)");
    db.execute("INSERT INTO t VALUES (1, 41, '7', '2026-12-07')");
    const one = (sql: string): Value => [...db.query(sql)][0]![0]!;
    for (const q of [
      "SELECT i64_twice(21)",
      "SELECT i64_twice(i - 20) FROM t",
      "SELECT i64_twice(id + 20) FROM t",
    ]) {
      assert.deepStrictEqual(one(q), intValue(42n), q);
    }
    assert.deepStrictEqual(one("SELECT i FROM t"), intValue(41n), "SELECT i");
    // An int64-class host type is not i64 (layout-classes.md §13.7 item 5).
    for (const sql of [
      "SELECT n = i FROM t",
      "SELECT i = n FROM t",
      "UPDATE t SET i = n",
      "UPDATE t SET n = i",
    ]) {
      assert.match(run(db, sql), mismatchPattern(sql), sql);
    }
    // DDL over the names answers as over any built-in type name (here bool).
    for (const ddl of [
      "DROP TYPE %s",
      "ALTER TYPE %s ADD VALUE 'x'",
      "ALTER TYPE %s RENAME TO z",
      "CREATE TYPE %s AS ENUM ('a')",
    ]) {
      const want = stateOf(() => db.execute(ddl.replace("%s", "bool")));
      for (const name of ["i16", "i64", "bigint"]) {
        assert.equal(
          stateOf(() => db.execute(ddl.replace("%s", name))),
          want,
          `${ddl} ${name}`,
        );
      }
    }
  } finally {
    db.close();
  }
  // The column types: an integer column is bound to its preloaded entry, and date, which shares
  // int32 with i32, still reports date (never its class's carrier) — after DDL and after a reopen.
  const eng = new Engine(env);
  execute(eng, "CREATE TABLE t (id i32 PRIMARY KEY, i i64, n n64, d date, s smallint[])");
  const reloaded = loadEngine(toImage(eng, 4096, 1n), env);
  for (const table of [eng.table("t")!, reloaded.table("t")!]) {
    const [id, i, n, d, s] = table.columns.map((c) => c.type);
    assert.equal(id, scalarT("i32"));
    assert.equal(i, scalarT("i64"));
    assert.ok(id!.kind === "scalar" && id!.entry === I32_HOST);
    assert.ok(i!.kind === "scalar" && i!.entry === I64_HOST);
    assert.ok(n!.kind === "host" && n!.name === "n64", "column n is the host type n64");
    assert.ok(d!.kind === "host" && d!.entry === DATE_HOST, "date");
    assert.ok(s!.kind === "array" && s!.elem === scalarT("i16"), "smallint[]");
  }
});

// date, time, timestamp and timestamptz are preloaded types of classes int32 and int64
// (layout-classes.md §13.7 7c): their names (aliases included) are built-in names, their values stay
// inline and are never host values, a host function over one resolves and receives the inline value,
// and a type's identity is its own, never its class's carrier (date is not i32; time, timestamp and
// timestamptz are not i64) nor a host type of its class. Mirrors Go's
// TestTemporalTypesArePreloadedTypes.
test("the temporal types are preloaded types", () => {
  // timestamptz has no scalar member (builtin-registration.md §3.6 item 5): its entry alone, its
  // value the timestamptz kind, its stored form the int64 class's carrier; its type-level input reads
  // UTC and its zone input the session zone (timezones.md §9.3).
  {
    const e = TIMESTAMPTZ_HOST;
    assert.ok(
      e.preloaded() &&
        e.inline &&
        e.scalar === null &&
        e.cls === "int64" &&
        e.valueKind === "timestamptz" &&
        preloadedNamed("timestamp with time zone") === e &&
        e.zoneInput !== null &&
        e.readsSession(),
      "timestamptz: entry",
    );
    assert.equal(e.category, "D", "timestamptz: category");
    assert.equal(e.preferred, false, "timestamptz: preferred");
    const dt = hostT(e);
    assert.ok(dt.kind === "host" && dt.entry === e && typeIsTimestamptz(dt), "timestamptz: Type");
    assert.equal(typeCanonicalName(dt), "timestamptz");
    const ct = hostColType(e);
    assert.ok(ct.kind === "scalar" && ct.scalar === "i64" && ct.host === e, "timestamptz: ColType");
    const v = parseTypeInput(e, "2026-12-07 04:05:06-02");
    assert.ok(
      v.kind === "timestamptz" && e.intOutput!(v.micros) === "2026-12-07 06:05:06+00",
      "timestamptz: input",
    );
    assert.equal(
      stateOf(() => parseTypeInput(e, "x")),
      "22007",
      "timestamptz: input x",
    );
    const ny = new InputZone({ fixed: true, off: -5 * 3600 });
    const w = parseTypeInputIn(e, "2026-12-07 04:05:06", ny);
    assert.ok(
      w.kind === "timestamptz" &&
        e.intOutput!(w.micros) === "2026-12-07 09:05:06+00" &&
        ny.consulted,
      "timestamptz: zone input",
    );
    const ny2 = new InputZone({ fixed: true, off: -5 * 3600 });
    const o = parseTypeInputIn(e, "2026-12-07 04:05:06+01", ny2);
    assert.ok(
      o.kind === "timestamptz" &&
        e.intOutput!(o.micros) === "2026-12-07 03:05:06+00" &&
        !ny2.consulted,
      "timestamptz: offset input",
    );
  }
  // date and time have no scalar member (builtin-registration.md §3.6 item 5): the entry alone, its
  // value its codec's inline kind, its stored form its class's carrier.
  for (const [e, name, cls, carrier, lookup, input, output] of [
    [DATE_HOST, "date", "int32", "i32", "date", " 2026-12-07 ", "2026-12-07"],
    [TIME_HOST, "time", "int64", "i64", "time without time zone", "04:05:06.5", "04:05:06.5"],
    [
      TIMESTAMP_HOST,
      "timestamp",
      "int64",
      "i64",
      "timestamp without time zone",
      "2026-12-07 04:05:06",
      "2026-12-07 04:05:06",
    ],
  ] as const) {
    assert.ok(
      e.preloaded() &&
        e.inline &&
        e.scalar === null &&
        e.cls === cls &&
        e.valueKind === name &&
        preloadedNamed(lookup) === e,
      `${name}: entry`,
    );
    const tdt = hostT(e);
    assert.ok(tdt.kind === "host" && tdt.entry === e, `${name}: Type`);
    const tct = hostColType(e);
    assert.ok(
      tct.kind === "scalar" && tct.scalar === carrier && tct.host === e,
      `${name}: ColType`,
    );
    const tv = parseTypeInput(e, input);
    const n = tv.kind === "date" ? tv.days : "micros" in tv ? tv.micros : null;
    assert.ok(tv.kind === name && e.intOutput!(n!) === output, `${name}: input`);
    assert.equal(
      stateOf(() => parseTypeInput(e, "x")),
      "22007",
      `${name}: input x`,
    );
    // The entry's I/O never reads the clock-relative specials.
    assert.notEqual(
      stateOf(() => parseTypeInput(e, "now")),
      "",
      `${name}: input now`,
    );
  }
  assert.equal(
    stateOf(() => parseTypeInput(DATE_HOST, "2026-13-01")),
    "22008",
    "date input 2026-13-01",
  );
  // timestamptz_in reads an offset-less input as UTC, never the session zone.
  assert.deepStrictEqual(
    parseTypeInput(TIMESTAMPTZ_HOST, "2026-12-07 04:05:06"),
    parseTypeInput(TIMESTAMPTZ_HOST, "2026-12-07 04:05:06+00"),
    "timestamptz input without an offset",
  );
  const decimalIn = (s: string): bigint => BigInt(s);
  const decimalOut = (v: bigint): string => v.toString();
  const b: EnvironmentBuilder = Environment.builder();
  for (const name of [
    "date",
    "time",
    "timestamp",
    "timestamptz",
    "time without time zone",
    "timestamp without time zone",
    "timestamp with time zone",
  ]) {
    const got = stateOf(() =>
      b.registerType({
        name,
        componentId: "test/t",
        class: "int64",
        input: decimalIn,
        output: decimalOut,
      }),
    );
    if (!name.includes(" ")) assert.equal(got, "42710", `registerType(${name})`);
    // An alias is not a host type name at all (42602 before the built-in check).
    else assert.notEqual(got, "", `registerType(${name})`);
  }
  b.registerType({
    name: "n64",
    componentId: "test/n64",
    class: "int64",
    input: decimalIn,
    output: decimalOut,
  });
  b.registerType({
    name: "n32",
    componentId: "test/n32",
    class: "int32",
    input: decimalIn,
    output: decimalOut,
  });
  let sawTz = "";
  let sawDate = "";
  b.registerFunction({
    name: "tz_next",
    argTypes: ["timestamp with time zone"],
    result: "timestamptz",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      sawTz = v.kind;
      if (v.kind !== "timestamptz") throw new Error("an inline timestamptz argument");
      return timestamptzValue(v.micros + 1_000_000n);
    },
  });
  b.registerFunction({
    name: "date_next",
    argTypes: ["date"],
    result: "date",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      sawDate = v.kind;
      if (v.kind !== "date") throw new Error("an inline date argument");
      return dateValue(v.days + 1n);
    },
  });
  b.registerFunction({
    name: "date_ts",
    argTypes: ["date"],
    result: "timestamp",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      if (v.kind !== "date") throw new Error("an inline date argument");
      return timestampValue(v.days * 86_400_000_000n);
    },
  });
  // A cast between two temporal types is between two built-in types, which no host owns
  // (builtin-registration.md D1): 42501, whether or not the pair has one.
  assert.equal(
    stateOf(() =>
      b.registerCast({
        source: "date",
        target: "timestamp",
        function: "date_ts",
        context: "explicit",
      }),
    ),
    "42501",
    "registerCast(date, timestamp)",
  );
  const env = b.build();
  const create =
    "CREATE TABLE t (id i32 PRIMARY KEY, d date, ts timestamp(3), tz timestamptz, n64 n64, n32 n32, tsa timestamp(2)[])";
  const insert =
    "INSERT INTO t VALUES (1, '2026-12-07', '2026-12-07 04:05:06.12345', '2026-12-07 04:05:06+00', '7', '8', ARRAY['2026-12-07 04:05:06.129'::timestamp])";
  const path = join(scratch, "temporal_preloaded.jed");
  let db = createDatabase(path, { skipFsync: true, environment: env });
  db.execute(create);
  db.execute(insert);
  db.close();
  db = openDatabase(path, { environment: env });
  try {
    const one = (sql: string): Value => [...db.query(sql)][0]![0]!;
    for (const q of ["SELECT date_next('2026-12-07')", "SELECT date_next(d) FROM t"]) {
      sawDate = "";
      const v = one(q);
      assert.ok(v.kind === "date" && render(v) === "2026-12-08" && sawDate === "date", q);
    }
    for (const q of ["SELECT tz_next('2026-12-07 04:05:06+00')", "SELECT tz_next(tz) FROM t"]) {
      sawTz = "";
      assert.ok(one(q).kind === "timestamptz" && sawTz === "timestamptz", q);
    }
    const ts = one("SELECT ts FROM t");
    assert.ok(ts.kind === "timestamp" && render(ts) === "2026-12-07 04:05:06.123", "SELECT ts");
    assert.equal(one("SELECT d FROM t").kind, "date", "SELECT d");
    // An integer-class host type is not a temporal type of its class (layout-classes.md §13.7 7c
    // item 5).
    for (const sql of [
      "SELECT n64 = ts FROM t",
      "SELECT ts = n64 FROM t",
      "SELECT n64 = tz FROM t",
      "UPDATE t SET ts = n64",
      "UPDATE t SET n64 = ts",
      "SELECT n32 = d FROM t",
      "SELECT d = n32 FROM t",
      "UPDATE t SET d = n32",
      "UPDATE t SET n32 = d",
    ]) {
      assert.match(run(db, sql), mismatchPattern(sql), sql);
    }
    assert.equal(
      run(db, "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"),
      "i32; date; timestamp(3); timestamptz; n64; n32; timestamp(2)[]",
      "jed_columns types",
    );
    // DDL over the names answers as over any built-in type name (here bool).
    for (const ddl of [
      "DROP TYPE %s",
      "ALTER TYPE %s ADD VALUE 'x'",
      "ALTER TYPE %s RENAME TO z",
      "CREATE TYPE %s AS ENUM ('a')",
    ]) {
      const want = stateOf(() => db.execute(ddl.replace("%s", "bool")));
      for (const name of ["date", "time", "timestamp", "timestamptz"]) {
        assert.equal(
          stateOf(() => db.execute(ddl.replace("%s", name))),
          want,
          `${ddl} ${name}`,
        );
      }
    }
  } finally {
    db.close();
  }
  // The column types after DDL and after a reopen: each is bound to its own preloaded entry (date
  // is never i32), and timestamp(3) and timestamp(2)[] keep their typmods.
  const eng = new Engine(env);
  execute(eng, create);
  const reloaded = loadEngine(toImage(eng, 4096, 1n), env);
  for (const table of [eng.table("t")!, reloaded.table("t")!]) {
    const cols = table.columns;
    const [d, ts, tz] = [cols[1]!.type, cols[2]!.type, cols[3]!.type];
    assert.ok(d.kind === "host" && d.entry === DATE_HOST, "date");
    assert.ok(ts.kind === "host" && ts.entry === TIMESTAMP_HOST, "ts");
    assert.ok(tz.kind === "host" && tz.entry === TIMESTAMPTZ_HOST, "tz");
    assert.equal(cols[2]!.temporal?.precision, 3, "timestamp(3)");
    const tsa = cols[6]!;
    assert.ok(tsa.type.kind === "array" && typeIsTimestamp(tsa.type.elem), "tsa");
    assert.equal(tsa.temporal?.precision, 2, "timestamp(2)[]");
  }
});

// A host-typed column on a file-backed attachment's table persists in that file's own type directory
// (layout-classes.md §13.8 item 8, attached-databases.md §8): it reads back through the attachment
// and standalone, and the type's availability is decided per file — the attachment of the file to a
// handle without the type, or with another version, opens, and its host-typed columns are XX002. A
// composite, enum or domain column there stays 0A000. Mirrors Go's TestHostTypeOnAttachedFile.
test("host type on an attached file", () => {
  const env = (v: number): Environment => {
    const b = Environment.builder();
    if (v !== 0) b.registerType(blobType(v));
    return b.build();
  };
  const auxPath = join(scratch, "aux_attached.jed");
  createDatabase(auxPath, { skipFsync: true }).close();
  const attached = (v: number): Database => {
    const db = createMemoryDatabase({ environment: env(v) });
    db.attach("aux", attachFile(auxPath), false);
    return db;
  };

  let db = attached(1);
  try {
    for (const sql of [
      "CREATE TABLE aux.t (id i32 PRIMARY KEY, v blob, vs blob[], n varchar(4))",
      "INSERT INTO aux.t VALUES (1, 'one', '{a,b}', 'x'), (2, NULL, NULL, NULL)",
      "CREATE INDEX t_v ON aux.t (v)",
      "CREATE TYPE pr AS (a i32)",
      "CREATE TYPE mood AS ENUM ('a')",
      "CREATE DOMAIN dm AS blob",
    ])
      db.execute(sql);
    for (const sql of [
      "CREATE TABLE aux.c (p pr)",
      "CREATE TABLE aux.e (m mood)",
      "CREATE TABLE aux.d (d dm)",
    ])
      assert.equal(
        stateOf(() => db.execute(sql)),
        "0A000",
        sql,
      );
    assert.equal(
      run(db, "SELECT id, v, vs, n FROM aux.t ORDER BY id"),
      "1|one|{a,b}|x; 2|NULL|NULL|NULL",
    );
    db.detach("aux");
  } finally {
    db.close();
  }

  // Standalone, with the type registered: the rows and the column types read back.
  db = openDatabase(auxPath, { skipFsync: true, environment: env(1) });
  try {
    assert.equal(
      run(db, "SELECT name, type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"),
      "id|i32; v|blob; vs|blob[]; n|varchar(4)",
    );
    assert.equal(run(db, "SELECT id FROM t WHERE v = 'one'"), "1");
  } finally {
    db.close();
  }

  // Attached to a handle without the type, or with another version: the attachment opens, its blob
  // columns are XX002, and the others read.
  for (const v of [0, 2]) {
    const db = attached(v);
    try {
      for (const sql of ["SELECT v FROM aux.t", "SELECT vs FROM aux.t"])
        assert.equal(
          stateOf(() => db.query(sql).close()),
          "XX002",
          `version ${v}: ${sql}`,
        );
      assert.equal(run(db, "SELECT id, n FROM aux.t ORDER BY id"), "1|x; 2|NULL", `version ${v}`);
      db.detach("aux");
    } finally {
      db.close();
    }
  }
});

// A file reopened with a different version of a host type is XX002 for the column, naming both
// identities (host-types.md §9).
test("host type version mismatch", () => {
  const path = join(scratch, "v.jed");
  const env = (v: number) => Environment.builder().registerType(blobType(v)).build();
  let db = createDatabase(path, { skipFsync: true, environment: env(1) });
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v blob)");
  db.execute("INSERT INTO t VALUES (1, 'a')");
  db.close();
  db = openDatabase(path, { skipFsync: true, environment: env(2) });
  try {
    assert.throws(
      () => db.query("SELECT v FROM t"),
      (e: unknown) =>
        e instanceof EngineError &&
        e.code() === "XX002" &&
        e.message.includes(
          'component "test/blob" version 1, but component "test/blob" version 2 is registered',
        ),
    );
  } finally {
    db.close();
  }
});

function checkIntegrity(db: Database, skips: IntegritySkip[] = []): void {
  const r = db.integrityCheck("main");
  assert.deepEqual(r.findings, []);
  assert.deepEqual(r.skipped, skips);
}

// A VIRTUAL generated host column stays virtual across a reopen: the flags byte carries bit0
// generated_virtual (format.md v62/v67), so the value is computed, not read from the NULL slot.
test("reopen keeps a virtual host column virtual", () => {
  const path = join(scratch, "virtual.jed");
  let db = createDatabase(path, { skipFsync: true, environment: inetEnv() });
  for (const sql of [
    "CREATE TABLE vg (a text, b inet GENERATED ALWAYS AS (a::inet) VIRTUAL, c cidr GENERATED ALWAYS AS (a::cidr) STORED)",
    "INSERT INTO vg (a) VALUES ('10.1.0.0/16')",
  ])
    assert.equal(run(db, sql), "", sql);
  db.close();
  db = openDatabase(path, { skipFsync: true, environment: inetEnv() });
  for (const [sql, want] of [
    ["SELECT b, c FROM vg", "10.1.0.0/16|10.1.0.0/16"],
    ["UPDATE vg SET a = '10.2.0.0/16'", ""],
    ["SELECT b, c FROM vg", "10.2.0.0/16|10.2.0.0/16"],
  ])
    assert.equal(run(db, sql), want, sql);
  db.close();
});

// A host type persists by identity: reopening with the extension sees the data and uses the GiST
// index; reopening without it makes the type unavailable per object (host-types.md §9).
test("inet reopen verdict", () => {
  const path = join(scratch, "inet.jed");
  let db = createDatabase(path, { skipFsync: true, environment: inetEnv() });
  for (const sql of [
    "CREATE TABLE hosts (id i32 PRIMARY KEY, addr inet NOT NULL, net cidr, tags inet[], note text)",
    "INSERT INTO hosts VALUES (1, '192.168.1.5/24', '192.168.1.0/24', '{1.2.3.4}', 'a'), (2, '10.1.2.3', '10.0.0.0/8', NULL, 'b'), (3, '::1', NULL, NULL, 'c')",
    "CREATE INDEX hosts_addr ON hosts USING gist (addr inet_ops)",
    "CREATE TABLE other (id i32 PRIMARY KEY)",
    "INSERT INTO other VALUES (1), (2)",
  ])
    assert.equal(run(db, sql), "", sql);
  db.close();

  const expect = (sql: string, want: string) => assert.equal(run(db, sql), want, sql);
  db = openDatabase(path, { skipFsync: true, environment: inetEnv() });
  expect(
    "SELECT id, addr, net, tags FROM hosts ORDER BY addr",
    "2|10.1.2.3|10.0.0.0/8|NULL; 1|192.168.1.5/24|192.168.1.0/24|{1.2.3.4}; 3|::1|NULL|NULL",
  );
  expect("SELECT id FROM hosts WHERE addr << '10.0.0.0/8'", "2");
  db.close();

  db = openDatabase(path, { skipFsync: true, environment: new Environment() });
  const unavailable = 'ERROR XX002: type "inet" is not available: it is not registered';
  expect("SELECT count(*) FROM hosts", "3");
  expect("SELECT id, note FROM hosts ORDER BY id", "1|a; 2|b; 3|c");
  expect("SELECT * FROM hosts", unavailable);
  expect("SELECT addr FROM hosts", unavailable);
  expect("INSERT INTO hosts (id, addr) VALUES (9, NULL)", unavailable);
  expect("DELETE FROM hosts", unavailable);
  expect("UPDATE hosts SET note = 'z'", unavailable);
  expect("CREATE INDEX hosts_note ON hosts (note)", unavailable);
  expect("ALTER TABLE hosts ADD COLUMN extra i32", unavailable);
  expect("ALTER TABLE hosts RENAME TO h2", unavailable);
  expect("REINDEX TABLE hosts", unavailable);
  expect("SELECT * FROM (SELECT id FROM hosts) s ORDER BY id", "1; 2; 3");
  expect("SELECT count(*) FROM other", "2");
  // A commit while the opclass is unknown rewrites the GiST tree from its unchanged leaves.
  expect("INSERT INTO other VALUES (3)", "");
  expect("SELECT count(*) FROM other", "3");
  checkIntegrity(db, [{ object: "hosts_addr", reason: "missing_host_type" }]);
  db.close();

  // The extension is back: the index serves queries again, and the next commit restores the tree's
  // real interior bounds.
  db = openDatabase(path, { skipFsync: true, environment: inetEnv() });
  checkIntegrity(db);
  expect("SELECT id FROM hosts WHERE addr && '192.168.0.0/16'", "1");
  expect("INSERT INTO hosts VALUES (4, '192.168.7.7', NULL, NULL, 'd')", "");
  expect("SELECT id FROM hosts WHERE addr && '192.168.0.0/16' ORDER BY id", "1; 4");
  checkIntegrity(db);
  db.close();

  db = openDatabase(path, { skipFsync: true, environment: new Environment() });
  // Dropping the unavailable columns is the one ALTER TABLE allowed; with them gone the table is
  // ordinary again.
  expect("ALTER TABLE hosts DROP COLUMN note, DROP COLUMN addr", unavailable);
  expect("ALTER TABLE hosts DROP COLUMN addr, DROP COLUMN net, DROP COLUMN tags", "");
  expect("INSERT INTO hosts VALUES (9, 'n')", "");
  expect("SELECT * FROM hosts ORDER BY id", "1|a; 2|b; 3|c; 4|d; 9|n");
  expect("DROP TABLE hosts", "");
  expect("SELECT count(*) FROM other", "3");
  checkIntegrity(db);
  db.close();
});

// host_inet_table.jed's page size: its IPv6 values make rows wider than a 256-byte page admits.
const HOST_INET_GOLDEN_PAGE_SIZE = 1024;

// The host_inet_table.jed statements (format v67, host-types.md §8) — inet/cidr columns, a domain
// over cidr, an inet[] column, a composite with an inet field, a GiST index over inet (six rows, so
// a split and an interior union), an expression index whose host function takes inet, and a cidr
// PRIMARY KEY. Must match spec/fileformat/verify.rb's HOST_INET_TABLE.
const HOST_INET_GOLDEN_SQL = [
  "CREATE TYPE endpoint AS (addr inet, port i32)",
  "CREATE DOMAIN subnet AS cidr",
  "CREATE TABLE t (id i32 PRIMARY KEY, a inet NOT NULL, n subnet, tags inet[], e endpoint)",
  "INSERT INTO t VALUES (1, '192.168.1.5/24', '192.168.1.0/24', '{10.0.0.1,::1}', ROW('10.1.2.3', 80)), " +
    "(2, '10.1.2.3', '10.0.0.0/8', NULL, NULL), " +
    "(3, '::1', '::/0', '{}', ROW('2001:db8::1', 443)), " +
    "(4, '2001:db8::5/64', NULL, '{NULL}', NULL), " +
    "(5, '10.9.8.7/16', '10.9.0.0/16', NULL, NULL), " +
    "(6, '172.16.0.1/12', '172.16.0.0/12', NULL, NULL)",
  "CREATE INDEX t_a ON t USING gist (a inet_ops)",
  "CREATE INDEX t_masklen ON t (masklen(a))",
  "CREATE TABLE k (n cidr PRIMARY KEY)",
  "INSERT INTO k VALUES ('10.0.0.0/8'), ('10.1.0.0/16'), ('::/0')",
];

const HOST_INET_FIXTURE = specPath("fileformat/fixtures/host_inet_table.jed");

test("host_inet_table.jed: the TS core writes the golden byte-identically", () => {
  const db = new Engine(inetEnv());
  db.pageSize = HOST_INET_GOLDEN_PAGE_SIZE;
  for (const sql of HOST_INET_GOLDEN_SQL) execute(db, sql);
  const image = toImage(db, HOST_INET_GOLDEN_PAGE_SIZE, 1n);
  const want = new Uint8Array(readFileSync(HOST_INET_FIXTURE));
  assert.ok(
    bytesEqual(image, want),
    `host_inet_table.jed: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
  );
});

test("host_inet_table.jed: reads back through both indexes and checks clean", () => {
  const path = join(scratch, "g.jed");
  writeFileSync(path, readFileSync(HOST_INET_FIXTURE));
  const db = openDatabase(path, { skipFsync: true, environment: inetEnv() });
  try {
    for (const [sql, want] of [
      [
        "SELECT id, a, n, tags, e FROM t ORDER BY id",
        "1|192.168.1.5/24|192.168.1.0/24|{10.0.0.1,::1}|(10.1.2.3,80); 2|10.1.2.3|10.0.0.0/8|NULL|NULL; 3|::1|::/0|{}|(2001:db8::1,443); 4|2001:db8::5/64|NULL|{NULL}|NULL; 5|10.9.8.7/16|10.9.0.0/16|NULL|NULL; 6|172.16.0.1/12|172.16.0.0/12|NULL|NULL",
      ],
      ["SELECT id FROM t WHERE a << '10.0.0.0/8' ORDER BY id", "2; 5"],
      ["SELECT id FROM t WHERE masklen(a) = 128 ORDER BY id", "3"],
      ["SELECT n FROM k ORDER BY n", "10.0.0.0/8; 10.1.0.0/16; ::/0"],
    ] as const)
      assert.equal(run(db, sql), want, sql);
    // Under the extension the golden checks clean at every level, its GiST and expression indexes
    // included (nothing skipped).
    for (const level of ["quick", "full"] as const) {
      const r = db.integrityCheck("main", { level, maxFindings: 0, constraints: level === "full" });
      assert.deepEqual(r.findings, [], level);
      assert.deepEqual(r.skipped, [], level);
    }
  } finally {
    db.close();
  }
});

// The host_exclude_table.jed statements (format v87, builtin-registration.md §7 step 7d): an
// EXCLUDE over inet with inet_ops' `&&`, whose element persists the host operator and whose backing
// GiST index records its function. Must match spec/fileformat/verify.rb's HOST_EXCLUDE_TABLE.
const HOST_EXCLUDE_GOLDEN_SQL = [
  "CREATE TABLE t (id i32 PRIMARY KEY, net inet, EXCLUDE USING gist (net inet_ops WITH &&))",
  "INSERT INTO t VALUES (1, '10.0.0.0/16'), (2, '192.168.1.0/24'), (3, '2001:db8::/48'), " +
    "(4, NULL), (5, '10.1.0.0/16'), (6, '172.16.0.0/12'), (7, '::1')",
];

const HOST_EXCLUDE_FIXTURE = specPath("fileformat/fixtures/host_exclude_table.jed");

test("host_exclude_table.jed: the TS core writes the golden byte-identically", () => {
  const db = new Engine(inetEnv());
  db.pageSize = HOST_INET_GOLDEN_PAGE_SIZE;
  for (const sql of HOST_EXCLUDE_GOLDEN_SQL) execute(db, sql);
  const image = toImage(db, HOST_INET_GOLDEN_PAGE_SIZE, 1n);
  const want = new Uint8Array(readFileSync(HOST_EXCLUDE_FIXTURE));
  assert.ok(
    bytesEqual(image, want),
    `host_exclude_table.jed: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
  );
});

test("host_exclude_table.jed: enforces its constraint and checks clean", () => {
  const path = join(scratch, "host_exclude.jed");
  writeFileSync(path, readFileSync(HOST_EXCLUDE_FIXTURE));
  const db = openDatabase(path, { skipFsync: true, environment: inetEnv() });
  try {
    assert.throws(
      () => db.execute("INSERT INTO t VALUES (8, '10.0.3.0/24')"),
      (e: unknown) => e instanceof EngineError && e.code() === "23P01",
    );
    db.execute("INSERT INTO t VALUES (8, '10.2.0.0/16')");
    for (const level of ["quick", "full"] as const) {
      const r = db.integrityCheck("main", { level, maxFindings: 0, constraints: level === "full" });
      assert.deepEqual(r.findings, [], level);
      assert.deepEqual(r.skipped, [], level);
    }
  } finally {
    db.close();
  }
});

function layoutsEnv(): Environment {
  return registerLayouts(Environment.builder()).build();
}

// The host_gin_table.jed statements (format v88, builtin-registration.md §7 step 7e): a GIN index
// over the layouts extension's wordset through its own wordset_ops, which the index records. Must
// match spec/fileformat/verify.rb's HOST_GIN_TABLE.
const HOST_GIN_GOLDEN_SQL = [
  "CREATE TABLE t (id i32 PRIMARY KEY, s wordset)",
  "INSERT INTO t VALUES (1, 'red,green'), (2, 'blue'), (3, 'red,blue,red'), (4, ''), (5, NULL), (6, 'green,,yellow')",
  "CREATE INDEX t_s ON t USING gin (s)",
];

const HOST_GIN_FIXTURE = specPath("fileformat/fixtures/host_gin_table.jed");

test("host_gin_table.jed: the TS core writes the golden byte-identically", () => {
  const db = new Engine(layoutsEnv());
  db.pageSize = HOST_INET_GOLDEN_PAGE_SIZE;
  for (const sql of HOST_GIN_GOLDEN_SQL) execute(db, sql);
  const image = toImage(db, HOST_INET_GOLDEN_PAGE_SIZE, 1n);
  const want = new Uint8Array(readFileSync(HOST_GIN_FIXTURE));
  assert.ok(
    bytesEqual(image, want),
    `host_gin_table.jed: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
  );
});

test("host_gin_table.jed: reads through its index and checks clean", () => {
  const path = join(scratch, "host_gin.jed");
  writeFileSync(path, readFileSync(HOST_GIN_FIXTURE));
  const db = openDatabase(path, { skipFsync: true, environment: layoutsEnv() });
  try {
    const o = queryOutcome(db, "SELECT id FROM t WHERE s && 'yellow,blue' ORDER BY id");
    assert.equal(o.kind, "query");
    if (o.kind === "query")
      assert.deepEqual(
        o.rows.map((r) => render(r[0]!)),
        ["2", "3", "6"],
      );
    for (const level of ["quick", "full"] as const) {
      const r = db.integrityCheck("main", { level, maxFindings: 0, constraints: level === "full" });
      assert.deepEqual(r.findings, [], level);
      assert.deepEqual(r.skipped, [], level);
    }
  } finally {
    db.close();
  }
});

// host_layouts_table.jed's page size.
const HOST_LAYOUTS_GOLDEN_PAGE_SIZE = 1024;

// The host_layouts_table.jed statements (format v70, host-types.md §8) under the layouts example
// extension: integer- and bytes(n)-class host columns, keys, arrays, a composite field, a domain,
// B-tree and GiST indexes, a bytes(3) primary key, a custom-key (icase) index beside a
// non-comparable (opaque) column, and columns with typmods (bounded(3), step64(10), bounded(2)[]).
// Must match spec/fileformat/verify.rb's HOST_LAYOUTS_TABLE.
const HOST_LAYOUTS_GOLDEN_SQL = [
  "CREATE TYPE pair AS (x ord32, y hex3)",
  "CREATE DOMAIN pos AS ord32",
  "CREATE TABLE t (id ord64 PRIMARY KEY, a ord16, b ord32, c hex3, d hex8, e hex16, xs ord64[], ys hex3[], p pair, g pos)",
  "INSERT INTO t VALUES " +
    "('#1', '#10', '#100', '000001', '0000000000000001', '00000000000000000000000000000001', '{#1,#2}', '{010203}', ROW('#7', 'aabbcc'), '#3'), " +
    "('#2', '#20', '#200', '000002', '0000000000000002', '00000000000000000000000000000002', NULL, NULL, NULL, NULL), " +
    "('#3', '#30', '#300', '000003', '0000000000000003', '00000000000000000000000000000003', '{}', '{}', NULL, '#-1'), " +
    "('#-4', NULL, NULL, NULL, NULL, NULL, '{NULL}', '{NULL,ffffff}', ROW(NULL, NULL), NULL), " +
    "('#5', '#-50', '#-500', 'ffffff', 'ffffffffffffffff', 'ffffffffffffffffffffffffffffffff', '{#5,#-6}', '{aabbcc,ddeeff}', ROW('#-1', '000000'), '#50'), " +
    "('#6', '#32767', '#2147483647', '800000', '8000000000000000', '80000000000000000000000000000000', '{#9223372036854775807}', '{800000}', NULL, '#-2147483648'), " +
    "('#7', '#-32768', '#-2147483648', '7fffff', '7fffffffffffffff', '7fffffffffffffffffffffffffffffff', '{#-9223372036854775808}', NULL, NULL, '#0'), " +
    "('#8', '#0', '#0', '000000', '0000000000000000', '00000000000000000000000000000000', '{#0,#0,#0}', '{000000}', ROW('#0', '000001'), '#1')",
  "CREATE UNIQUE INDEX t_c ON t (c)",
  "CREATE INDEX t_d ON t (d)",
  "CREATE INDEX t_e ON t USING gist (e)",
  "CREATE TABLE k (k hex3 PRIMARY KEY, v ord16 DEFAULT '#9', w hex8 DEFAULT NULL, x hex3 DEFAULT 'abcdef')",
  "INSERT INTO k (k, v) VALUES ('0a0000', '#1'), ('000a00', '#2'), ('00000a', '#3')",
  "CREATE TABLE s (id i32 PRIMARY KEY, v icase, w opaque)",
  "INSERT INTO s VALUES (1, 'Bb', 'x'), (2, 'a', NULL), (3, 'C', 'Y'), (4, NULL, 'z')",
  "CREATE UNIQUE INDEX s_v ON s (v)",
  "CREATE TABLE m (id i32 PRIMARY KEY, b bounded(3), s step64(10), bs bounded(2)[])",
  "INSERT INTO m VALUES (1, 'abc', '#17', '{ab,c}'), (2, NULL, '#-25', NULL), (3, 'x', NULL, '{NULL,xy}')",
];

const HOST_LAYOUTS_FIXTURE = specPath("fileformat/fixtures/host_layouts_table.jed");

test("host_layouts_table.jed: the TS core writes the golden byte-identically", () => {
  const db = new Engine(layoutsEnv());
  db.pageSize = HOST_LAYOUTS_GOLDEN_PAGE_SIZE;
  for (const sql of HOST_LAYOUTS_GOLDEN_SQL) execute(db, sql);
  const image = toImage(db, HOST_LAYOUTS_GOLDEN_PAGE_SIZE, 1n);
  const want = new Uint8Array(readFileSync(HOST_LAYOUTS_FIXTURE));
  assert.ok(
    bytesEqual(image, want),
    `host_layouts_table.jed: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
  );
});

// The golden opens with the extension and reads back through its keys and indexes; without the
// extension the file opens but a column of an unregistered type is XX002.
test("host_layouts_table.jed: reads back, and is XX002 without the extension", () => {
  const path = join(scratch, "layouts.jed");
  writeFileSync(path, readFileSync(HOST_LAYOUTS_FIXTURE));
  let db = openDatabase(path, { skipFsync: true, environment: layoutsEnv() });
  try {
    for (const [sql, want] of [
      [
        "SELECT id, a, b, c, d, e FROM t WHERE id = '#5'",
        "#5|#-50|#-500|ffffff|ffffffffffffffff|ffffffffffffffffffffffffffffffff",
      ],
      [
        "SELECT id, xs, ys, p, g FROM t ORDER BY id",
        "#-4|{NULL}|{NULL,ffffff}|(,)|NULL; #1|{#1,#2}|{010203}|(#7,aabbcc)|#3; #2|NULL|NULL|NULL|NULL; #3|{}|{}|NULL|#-1; #5|{#5,#-6}|{aabbcc,ddeeff}|(#-1,000000)|#50; #6|{#9223372036854775807}|{800000}|NULL|#-2147483648; #7|{#-9223372036854775808}|NULL|NULL|#0; #8|{#0,#0,#0}|{000000}|(#0,000001)|#1",
      ],
      ["SELECT id FROM t WHERE c = '7fffff'", "#7"],
      ["SELECT id FROM t WHERE d > '7000000000000000' ORDER BY d", "#7; #6; #5"],
      ["SELECT id FROM t WHERE e = '00000000000000000000000000000002'", "#2"],
      [
        "SELECT k, v, w, x FROM k ORDER BY k",
        "00000a|#3|NULL|abcdef; 000a00|#2|NULL|abcdef; 0a0000|#1|NULL|abcdef",
      ],
      // The persisted constant defaults (host-types.md §8, flags bit2) read back bound to the type.
      ["INSERT INTO k (k) VALUES ('000001')", ""],
      ["SELECT v, w, x, x = 'abcdef' FROM k WHERE k = '000001'", "#9|NULL|abcdef|true"],
      [
        "SELECT id, b, s, bs FROM m ORDER BY id",
        "1|abc|#10|{ab,c}; 2|NULL|#-20|NULL; 3|x|NULL|{NULL,xy}",
      ],
    ] as const)
      assert.equal(run(db, sql), want, sql);
    for (const level of ["quick", "full"] as const) {
      const r = db.integrityCheck("main", { level, maxFindings: 0, constraints: level === "full" });
      assert.deepEqual(r.findings, [], level);
      assert.deepEqual(r.skipped, [], level);
    }
  } finally {
    db.close();
  }
  db = openDatabase(path, { skipFsync: true, environment: new Environment() });
  try {
    assert.equal(
      stateOf(() => db.query("SELECT id FROM t")),
      "XX002",
    );
  } finally {
    db.close();
  }
});

// The type_directory_table.jed statements (format v74, format.md *Type directory entry*;
// layout-classes.md §13.8) under the layouts example extension: every kind of type reference in one
// catalog — a host type with a class-rule pair and one without a typmod, varchar(n), numeric(p,s), an
// interval qualifier with a precision, timestamp(p), an array of varchar(n), a range, a composite's
// fields and a domain's base. Must match spec/fileformat/verify.rb's TYPE_DIRECTORY_TABLE.
const TYPE_DIRECTORY_GOLDEN_SQL = [
  "CREATE TYPE tdpair AS (q numeric(6,2), h tag(2))",
  "CREATE DOMAIN tdcode AS char(3)",
  "CREATE TABLE t (id i32 PRIMARY KEY, name varchar(8), amt numeric(10,2), " +
    "iv interval day to second(2), ts timestamp(3), tz timestamptz, tags varchar(4)[], r tsrange, " +
    "p tdpair, c tdcode, k tag(3), sc scaled)",
  "INSERT INTO t VALUES (1, 'alpha', 12.5, '1 day 02:03:04.5', '2024-01-01 12:00:00.125', NULL, " +
    "'{ab,cd}', NULL, ROW(1.5, 'a'), 'xy', 'ab', NULL), " +
    "(2, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)",
];

const TYPE_DIRECTORY_FIXTURE = specPath("fileformat/fixtures/type_directory_table.jed");

test("type_directory_table.jed: the TS core writes the golden byte-identically", () => {
  const db = new Engine(layoutsEnv());
  db.pageSize = HOST_LAYOUTS_GOLDEN_PAGE_SIZE;
  for (const sql of TYPE_DIRECTORY_GOLDEN_SQL) execute(db, sql);
  const image = toImage(db, HOST_LAYOUTS_GOLDEN_PAGE_SIZE, 1n);
  const want = new Uint8Array(readFileSync(TYPE_DIRECTORY_FIXTURE));
  assert.ok(
    bytesEqual(image, want),
    `type_directory_table.jed: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
  );
});

// The golden opens with the extension and reads back every column's type and typmod and its rows;
// without the extension it opens, the host-typed columns are XX002 and the rest read.
test("type_directory_table.jed: reads back, and is XX002 per column without the extension", () => {
  const path = join(scratch, "type_directory.jed");
  writeFileSync(path, readFileSync(TYPE_DIRECTORY_FIXTURE));
  let db = openDatabase(path, { skipFsync: true, environment: layoutsEnv() });
  try {
    for (const [sql, want] of [
      [
        "SELECT name, type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal",
        "id|i32; name|varchar(8); amt|decimal(10,2); iv|interval day to second(2); ts|timestamp(3); " +
          "tz|timestamptz; tags|varchar(4)[]; r|tsrange; p|tdpair; c|tdcode; k|tag(3); sc|scaled",
      ],
      ["SELECT name, type FROM jed_type_fields ORDER BY name", "h|tag(2); q|decimal(6,2)"],
      [
        "SELECT id, name, amt, iv, ts, tags, p, c, k FROM t ORDER BY id",
        '1|alpha|12.50|1 day 02:03:04.5|2024-01-01 12:00:00.125|{ab,cd}|(1.50,"a ")|xy |ab ; ' +
          "2|NULL|NULL|NULL|NULL|NULL|NULL|NULL|NULL",
      ],
    ] as const)
      assert.equal(run(db, sql), want, sql);
  } finally {
    db.close();
  }
  db = openDatabase(path, { skipFsync: true, environment: new Environment() });
  try {
    for (const sql of ["SELECT k FROM t", "SELECT sc FROM t", "SELECT p FROM t"])
      assert.equal(
        stateOf(() => db.query(sql).close()),
        "XX002",
        sql,
      );
    assert.equal(run(db, "SELECT id, name, amt FROM t ORDER BY id"), "1|alpha|12.50; 2|NULL|NULL");
  } finally {
    db.close();
  }
});

// Every preloaded type's directory typmod packing (layout-classes.md §13.8): unpack(pack(tm)) == tm,
// none packs to −1, and every preloaded type is a directory identity with an empty component at
// version 1. Mirrors Go's TestPreloadedTypmodRoundTrip.
test("preloaded typmod round trip", () => {
  for (const st of ALL_SCALAR_TYPES) {
    const e = preloadedOfScalar(st);
    if (e === null) continue;
    const id = preloadedDirIdent(e);
    assert.ok(
      id.componentId === "" && id.version === PRELOADED_TYPE_VERSION && id.name === e.name,
      `${e.name}: directory identity`,
    );
    assert.equal(e.typmodOf(NO_TYPMOD_PARTS), -1, `${e.name}: no typmod packs to -1`);
  }
  const parts = (p: Partial<TypmodParts>): TypmodParts => ({ ...NO_TYPMOD_PARTS, ...p });
  for (const [e, tm, v] of [
    [TEXT_HOST, parts({ varcharLen: 1 }), 1],
    [TEXT_HOST, parts({ varcharLen: 10485760 }), 10485760],
    [BPCHAR_HOST, parts({ varcharLen: 3 }), 3],
    [DECIMAL_HOST, parts({ decimal: { precision: 10, scale: 2 } }), (10 << 16) | 2],
    [DECIMAL_HOST, parts({ decimal: { precision: 5, scale: -3 } }), (5 << 16) | 0xfffd],
    [TIMESTAMP_HOST, parts({ temporal: { fields: 0, precision: 3 } }), 3],
    [TIMESTAMPTZ_HOST, parts({ temporal: { fields: 0, precision: 0 } }), 0],
    [TIME_HOST, parts({ temporal: { fields: 0, precision: 6 } }), 6],
    [INTERVAL_HOST, parts({ temporal: { fields: 0, precision: 2 } }), 2],
    [INTERVAL_HOST, parts({ temporal: { fields: 1, precision: null } }), (1 << 16) | 0xffff],
  ] as const) {
    const got = e.typmodOf(tm);
    assert.equal(got, v, `${e.name} packs`);
    assert.deepStrictEqual(e.typmodPacking!.unpack(got), tm, `${e.name} ${got} unpacks`);
  }
  assert.equal(TEXT_HOST.typmodPacking!.unpack(0), null, "text typmod 0");
  assert.equal(TIMESTAMP_HOST.typmodPacking!.unpack(7), null, "timestamp typmod 7");
});

const decimalIn = (s: string): bigint => BigInt(s);
const decimalOut = (v: bigint): string => v.toString();

// A file reopened with the same type identity but a different layout class is XX002 for the column,
// naming both layouts (host-types.md §9); the table's other columns stay readable.
test("host type layout mismatch", () => {
  const path = join(scratch, "layout-mismatch.jed");
  const env = (cls: "int32" | "int64") =>
    Environment.builder()
      .registerType({
        name: "num",
        componentId: "test/num",
        class: cls,
        input: decimalIn,
        output: decimalOut,
      })
      .build();
  let db = createDatabase(path, { skipFsync: true, environment: env("int32") });
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v num)");
  db.execute("INSERT INTO t VALUES (1, '7')");
  db.close();
  db = openDatabase(path, { skipFsync: true, environment: env("int64") });
  try {
    assert.throws(
      () => db.query("SELECT v FROM t"),
      (e: unknown) =>
        e instanceof EngineError &&
        e.code() === "XX002" &&
        e.message.includes("written with layout int32, but layout int64 is registered"),
    );
    assert.equal(run(db, "SELECT id FROM t"), "1");
  } finally {
    db.close();
  }
});

// The custom-key and not-comparable registration errors, and a reopen under a registration of a
// different kind (host-types.md §2.3, §9): the recorded kind is part of the layout, so a mismatch
// makes the type unavailable while the table's other columns stay readable.
test("host type key kinds", () => {
  const textIn = (s: string): Uint8Array => UTF8.encode(s);
  const textOut = (b: Uint8Array): string => UTF8_DECODE.decode(b);
  const lower = (b: Uint8Array): Uint8Array => UTF8.encode(UTF8_DECODE.decode(b).toLowerCase());
  for (const [spec, want] of [
    [
      {
        name: "k",
        componentId: "test/k",
        input: textIn,
        output: textOut,
        key: lower,
        comparable: false,
      },
      "a custom key and not comparable cannot be combined",
    ],
    [
      {
        name: "k",
        componentId: "test/k",
        class: "bytes(4)",
        input: textIn,
        output: textOut,
        key: lower,
      },
      "needs layout class varbytes",
    ],
    [
      {
        name: "k",
        componentId: "test/k",
        class: "int32",
        input: decimalIn,
        output: decimalOut,
        comparable: false,
      },
      "needs layout class varbytes",
    ],
  ] as const) {
    assert.throws(
      () => Environment.builder().registerType(spec),
      (e: unknown) => e instanceof EngineError && e.code() === "22023" && e.message.includes(want),
      want,
    );
  }

  const path = join(scratch, "key-kinds.jed");
  const env = (spec: { key?: typeof lower; comparable?: boolean }): Environment =>
    Environment.builder()
      .registerType({ name: "ci", componentId: "test/ci", input: textIn, output: textOut, ...spec })
      .build();
  let db = createDatabase(path, { skipFsync: true, environment: env({ key: lower }) });
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v ci)");
  db.execute("INSERT INTO t VALUES (1, 'A'), (2, 'b')");
  db.close();
  for (const [spec, want] of [
    [{}, "written with layout varbytes with a custom key, but layout varbytes is registered"],
    [
      { comparable: false },
      "written with layout varbytes with a custom key, but layout varbytes, not comparable is registered",
    ],
  ] as const) {
    db = openDatabase(path, { skipFsync: true, environment: env(spec) });
    try {
      assert.throws(
        () => db.query("SELECT v FROM t"),
        (e: unknown) =>
          e instanceof EngineError && e.code() === "XX002" && e.message.includes(want),
        want,
      );
      assert.equal(run(db, "SELECT id FROM t ORDER BY id"), "1; 2");
    } finally {
      db.close();
    }
  }
  // The matching registration reads the key's order back.
  db = openDatabase(path, { skipFsync: true, environment: env({ key: lower }) });
  try {
    assert.equal(run(db, "SELECT id FROM t WHERE v = 'a'"), "1");
  } finally {
    db.close();
  }
});

// validHostDescriptor reports whether a type directory entry recording a host type of this identity
// decodes (format.md *Type directory entry*, v74).
function validHostDescriptor(
  name: string,
  comp: string,
  classCode: number,
  width: number,
  flags: number,
): boolean {
  const c = UTF8.encode(comp);
  const body = [c.length >> 8, c.length & 0xff, ...c, 0, 0, 0, 1, classCode];
  if (classCode === 7) body.push(width);
  body.push(flags);
  try {
    decodeTypeDirEntry(name, Uint8Array.from(body));
    return true;
  } catch {
    return false;
  }
}

// typeIsHostOnly reports whether t is a registered host type or an array of one (a preloaded type is
// not).
function typeIsHostOnly(t: Type): boolean {
  if (t.kind === "array") return typeIsHostOnly(t.elem);
  return t.kind === "host" && (t.entry === null || !t.entry.preloaded());
}

// A directory entry's flags bits (host-types.md §8, format.md *Type directory entry*): bits 0–4 are a
// kind — 0, 0x07 (custom key) or 0x18 (not comparable), the last two on varbytes only — beside bit 5
// (class-rule pairs follow, so an entry without them is short) and bit 6; anything else is XX001.
test("host type descriptor kind bits", () => {
  const varbytes = 0;
  const bytes = 7;
  const int32 = 3;
  for (const [classCode, width, flags, ok] of [
    [varbytes, 0, 0x00, true],
    [varbytes, 0, 0x07, true],
    [varbytes, 0, 0x18, true],
    [varbytes, 0, 0x47, true],
    [varbytes, 0, 0x58, true],
    [varbytes, 0, 0x01, false],
    [varbytes, 0, 0x1f, false],
    [varbytes, 0, 0x20, false],
    [int32, 0, 0x20, false],
    [int32, 0, 0x40, true],
    [varbytes, 0, 0x67, false],
    [varbytes, 0, 0x80, false],
    [bytes, 16, 0x07, false],
    [bytes, 16, 0x18, false],
    [int32, 0, 0x18, false],
  ] as const) {
    assert.equal(
      validHostDescriptor("k", "test/k", classCode, width, flags),
      ok,
      `class ${classCode} flags 0x${flags.toString(16)}`,
    );
  }
});

// The class-specific registration errors and value checks (host-types.md §2.1, §7).
test("host type class registration", () => {
  const hexIn = (s: string): Uint8Array => UTF8.encode(s);
  const hexOut = (b: Uint8Array): string => UTF8_DECODE.decode(b);
  for (const n of [0, 256]) {
    const cls = `bytes(${n})` as const;
    assert.equal(
      stateOf(() =>
        Environment.builder().registerType({
          name: "w",
          componentId: "test/w",
          class: cls,
          input: hexIn,
          output: hexOut,
        }),
      ),
      "22023",
      cls,
    );
  }
  // An unknown class name.
  assert.equal(
    stateOf(() =>
      Environment.builder().registerType({
        name: "w",
        componentId: "test/w",
        class: "int128" as "int64",
        input: decimalIn,
        output: decimalOut,
      }),
    ),
    "22023",
  );
  // An integer-class type may register a GiST opclass, whose routines see its key bytes
  // (builtin-registration.md §7 step 7c).
  const b = Environment.builder().registerType({
    name: "num",
    componentId: "test/num",
    class: "int16",
    input: decimalIn,
    output: decimalOut,
  });
  const op: HostGistOpclassSpec = {
    name: "num_ops",
    leafKey: (x) => x,
    union: (x) => x,
    consistent: () => true,
  };
  assert.equal(
    stateOf(() => b.registerGistOpclass("num", op)),
    "",
  );
  // Values the class cannot hold.
  b.registerType({
    name: "n16",
    componentId: "test/n16",
    class: "int16",
    input: decimalIn,
    output: decimalOut,
  });
  const db = createMemoryDatabase({ environment: b.build() });
  try {
    db.execute("CREATE TABLE t (v n16)");
    for (const [v, want] of [
      [hostIntValue("n16", 40000n), "22003"],
      [hostValue("n16", new Uint8Array([1, 2])), "22000"],
    ] as const)
      assert.equal(
        stateOf(() => db.execute("INSERT INTO t VALUES ($1)", [v])),
        want,
      );
    db.execute("INSERT INTO t VALUES ($1)", [hostIntValue("n16", -32768n)]);
    const rows = [...db.query("SELECT v FROM t")];
    assert.equal(rows.length, 1);
    const v = rows[0]![0]!;
    assert.ok(v.kind === "host" && v.body === undefined && v.int === -32768n, String(v.kind));
  } finally {
    db.close();
  }
});

// An integer-class host column takes its built-in's fast paths (layout-classes.md §3): the integer
// GROUP BY lane (columnar over a reopened file's packed leaves, its keys read in place and re-wrapped
// as host values, past 2^53 included) and the array-containment span atom. Results and cost match the
// same query over the built-in column.
test("integer-class host columns ride the built-in lanes", () => {
  const path = join(scratch, "lanes.jed");
  let db = createDatabase(path, { skipFsync: true, environment: layoutsEnv() });
  db.execute(
    "CREATE TABLE g (id i32 PRIMARY KEY, a ord16, b i16, c ord64, d i64, xs ord64[], ys i64[])",
  );
  db.execute(
    "INSERT INTO g SELECT i, " +
      "CASE WHEN i % 11 = 0 THEN NULL ELSE ord16(i % 7 - 3) END, CASE WHEN i % 11 = 0 THEN NULL ELSE (i % 7 - 3)::i16 END, " +
      "CASE WHEN i % 13 = 0 THEN NULL ELSE ord64((i % 5 - 2) * 4611686018427387903) END, " +
      "CASE WHEN i % 13 = 0 THEN NULL ELSE (i % 5 - 2) * 4611686018427387903 END, " +
      "ARRAY[ord64(i % 4), ord64(i % 3)], ARRAY[(i % 4)::i64, (i % 3)::i64] " +
      "FROM generate_series(1, 3000) AS s(i)",
  );
  db.close();
  db = openDatabase(path, { skipFsync: true, environment: layoutsEnv() });
  try {
    const unhash = (s: string): string => s.replace(/(^|\||; )#/g, "$1");
    for (const [host, base] of [
      [
        "SELECT a, count(*), min(id) FROM g GROUP BY a ORDER BY a",
        "SELECT b, count(*), min(id) FROM g GROUP BY b ORDER BY b",
      ],
      [
        "SELECT c, count(*), min(id) FROM g WHERE id < 2000 GROUP BY c ORDER BY c",
        "SELECT d, count(*), min(id) FROM g WHERE id < 2000 GROUP BY d ORDER BY d",
      ],
      [
        "SELECT count(*), min(id) FROM g WHERE xs @> '{#2}'",
        "SELECT count(*), min(id) FROM g WHERE ys @> '{2}'",
      ],
      [
        "SELECT count(*) FROM g WHERE xs && '{#3,#9}'",
        "SELECT count(*) FROM g WHERE ys && '{3,9}'",
      ],
    ] as const) {
      assert.equal(unhash(run(db, host)), run(db, base), host);
      assert.equal(run(db, `EXPLAIN ANALYZE ${host}`), run(db, `EXPLAIN ANALYZE ${base}`), host);
    }
    assert.equal(
      run(db, "SELECT a FROM g WHERE a IS NOT NULL GROUP BY a ORDER BY a LIMIT 2"),
      "#-3; #-2",
    );
  } finally {
    db.close();
  }
});

// A bytes(n) host type wider than 16 bytes as an elided primary key: keys sharing all but their
// last 8 bytes, so a leaf's shared key prefix ends inside the key, and a nullable column of the type
// (NULL fixed slots). Read back after a reopen, then rewritten in place (the leaf re-encodes records
// it holds lazily). bytes(20) is impl/go's TestHostBytesWideKey; bytes(255) is the widest slot.
for (const width of [20, 255]) {
  test(`a wide bytes(${width}) host primary key`, () => {
    const name = `w${width}`;
    const env = () =>
      Environment.builder()
        .registerType({
          name,
          componentId: `test/${name}`,
          class: `bytes(${width})`,
          input: (s: string): Uint8Array => {
            if (s.length !== width) {
              throw new EngineError("invalid_text_representation", `need ${width} chars`);
            }
            return UTF8.encode(s);
          },
          output: (b: Uint8Array): string => UTF8_DECODE.decode(b),
        })
        .build();
    const key = (i: number) => "sharedprefix".padEnd(width - 8, "x") + String(i).padStart(8, "0");
    const value = (i: number) => "value-".padEnd(width - 14, "-") + String(i).padStart(14, "0");
    const path = join(scratch, `${name}.jed`);
    let db = createDatabase(path, { skipFsync: true, environment: env() });
    db.execute(`CREATE TABLE t (k ${name} PRIMARY KEY, v ${name}, n i32)`);
    for (let i = 0; i < 300; i++) {
      const v = i % 3 === 0 ? "NULL" : `'${value(i)}'`;
      db.execute(`INSERT INTO t VALUES ('${key(i)}', ${v}, ${i})`);
    }
    db.close();
    db = openDatabase(path, { skipFsync: true, environment: env() });
    try {
      assert.equal(
        run(db, `SELECT k, v, n FROM t WHERE k = '${key(7)}'`),
        `${key(7)}|${value(7)}|7`,
      );
      assert.equal(
        run(db, "SELECT count(*), count(v), min(k), max(v) FROM t"),
        `300|200|${key(0)}|${value(299)}`,
      );
      db.execute("UPDATE t SET n = n + 1 WHERE n % 5 = 0");
      assert.equal(run(db, "SELECT count(*) FROM t WHERE v IS NULL AND n % 5 = 1"), "40");
    } finally {
      db.close();
    }
  });
}

// A type's category registration (host-types.md §2.4) and a host argument in a built-in function's
// slot (§5.2): it fits through the one registered implicit cast into a member type of the slot's
// family, and casts reaching two member types admit neither. Mirrors Go's TestHostTypeCategory.
test("host type category and a built-in function's slot", () => {
  const input = (s: string): Uint8Array => UTF8.encode(s);
  const output = (b: Uint8Array): string => UTF8_DECODE.decode(b);
  for (const category of ["\u0000", "\u001f", "\u007f", "\u0080", "", "NN", "é", 78]) {
    const err = (() => {
      try {
        Environment.builder().registerType({
          name: "k",
          componentId: "test/k",
          input,
          output,
          category: category as string,
        });
      } catch (e) {
        return e;
      }
      return null;
    })();
    assert.ok(
      err instanceof EngineError && err.code() === "22023" && err.message.includes("category"),
      `category ${JSON.stringify(category)}: got ${String(err)}, want 22023`,
    );
  }
  for (const category of [" ", "N", "~"]) {
    Environment.builder().registerType({
      name: "k",
      componentId: "test/k",
      input,
      output,
      category,
      preferred: true,
    });
  }

  // one casts implicitly to i64 only; two to i32 and i64. repeat's integer family slot admits
  // neither of two's casts (42883); abs is registered per integer type, as PostgreSQL's abs(int2),
  // abs(int4) and abs(int8) are, so two reaches abs(i32) and abs(i64) at one cost: 42725
  // (arg-coercion.md §4).
  const b = Environment.builder();
  for (const name of ["one", "two", "other"]) {
    b.registerType({ name, componentId: `test/${name}`, input, output });
  }
  const toInt = (_ctx: unknown, args: Value[]): Value => {
    const v = args[0]!;
    if (v.kind !== "host" || v.body === undefined) throw new Error("a host argument");
    return intValue(BigInt(UTF8_DECODE.decode(v.body)));
  };
  for (const [name, arg, result] of [
    ["one_i64", "one", "i64"],
    ["two_i32", "two", "i32"],
    ["two_i64", "two", "i64"],
    ["abs", "other", "i64"],
  ] as const) {
    b.registerFunction({ name, argTypes: [arg], result, kernel: toInt });
  }
  for (const [source, target, fn] of [
    ["one", "i64", "one_i64"],
    ["two", "i32", "two_i32"],
    ["two", "i64", "two_i64"],
  ] as const) {
    b.registerCast({ source, target, function: fn, context: "implicit" });
  }
  const db = createMemoryDatabase({ environment: b.build() });
  try {
    db.execute("CREATE TABLE t (a one, b two)");
    db.execute("INSERT INTO t VALUES ('3', '3')");
    // repeat's resolution, and abs's argument-coercion pass beside the host abs(other).
    assert.equal(run(db, "SELECT repeat('x', a), abs(a) FROM t"), "xxx|3");
    assert.equal(
      stateOf(() => [...db.query("SELECT repeat('x', b) FROM t")]),
      "42883",
    );
    assert.equal(
      stateOf(() => [...db.query("SELECT abs(b) FROM t")]),
      "42725",
    );
  } finally {
    db.close();
  }
});

// limType is a toy varbytes type taking varchar(n)'s typmod (host-types.md §2.5): one modifier n in
// 1 … 100, a value of more than n bytes cut to n by an explicit cast and refused (22001) by a store.
// typmod_in fails with a plain error for 0 and returns -1 for 99, to reach the engine's own errors.
function limType(withTypmod: boolean) {
  const base = {
    name: "lim",
    componentId: "test/lim",
    input: (s: string): Uint8Array => UTF8.encode(s),
    output: (b: Uint8Array): string => UTF8_DECODE.decode(b),
  };
  if (!withTypmod) return base;
  return {
    ...base,
    typmod: {
      in: (mods: bigint[]): number => {
        if (mods.length === 1 && mods[0] === 0n) throw new Error("zero");
        if (mods.length === 1 && mods[0] === 99n) return -1;
        if (mods.length !== 1 || mods[0]! < 1n || mods[0]! > 100n) {
          throw new EngineError("invalid_parameter_value", "bad lim");
        }
        return Number(mods[0]!);
      },
      out: (tm: number): string => `(${tm})`,
      apply: (body: Uint8Array, tm: number, explicit: boolean): Uint8Array => {
        if (body.length <= tm) return body;
        if (!explicit) throw new EngineError("string_data_right_truncation", "too long for lim");
        return body.slice(0, tm);
      },
    },
  };
}

// The typmod registration errors, typmod_in's error mapping, the descriptor's typmod surviving a
// reopen, and a use recorded with a typmod reopened under a registration without one (host-types.md
// §2.5, §8, §9) — what the corpus cannot reach.
test("host type typmod", () => {
  const textIn = (s: string): Uint8Array => UTF8.encode(s);
  const textOut = (b: Uint8Array): string => UTF8_DECODE.decode(b);
  const tmIn = (): number => 1;
  const tmOut = (): string => "(1)";
  const apply = (b: Uint8Array): Uint8Array => b;
  // in, out and apply are required together.
  for (const typmod of [
    { out: tmOut, apply },
    { in: tmIn, apply },
    { in: tmIn, out: tmOut },
  ]) {
    assert.throws(
      () =>
        Environment.builder().registerType({
          name: "m",
          componentId: "test/m",
          input: textIn,
          output: textOut,
          typmod: typmod as never,
        }),
      (e: unknown) =>
        e instanceof EngineError &&
        e.code() === "22023" &&
        e.message.includes("typmod_in, typmod_out and typmod_apply are required together"),
    );
  }
  // Both apply forms register on their own class.
  Environment.builder().registerType({
    name: "m",
    componentId: "test/m",
    class: "int16",
    input: decimalIn,
    output: decimalOut,
    typmod: { in: tmIn, out: tmOut, apply: (v: bigint): bigint => v },
  });
  Environment.builder().registerType({
    name: "m",
    componentId: "test/m",
    class: "bytes(4)",
    input: textIn,
    output: textOut,
    typmod: { in: tmIn, out: tmOut, apply },
  });

  const path = join(scratch, "typmod.jed");
  const env = (withTypmod: boolean) =>
    Environment.builder().registerType(limType(withTypmod)).build();
  let db = createDatabase(path, { skipFsync: true, environment: env(true) });
  try {
    // typmod_in's errors: its own as is, a plain one 22023, a negative typmod 22023.
    for (const [sql, msg] of [
      ["SELECT 'x'::lim(101)", "bad lim"],
      ["SELECT 'x'::lim(0)", "invalid type modifier for type lim"],
      ["CREATE TABLE z (v lim(99))", "typmod_in for type lim returned a negative typmod"],
    ] as const) {
      assert.throws(
        () => db.query(sql),
        (e: unknown) => e instanceof EngineError && e.code() === "22023" && e.message.includes(msg),
        sql,
      );
    }
    for (const sql of [
      "CREATE TYPE pr AS (x lim(2))",
      "CREATE DOMAIN dl AS lim(2)",
      "CREATE TABLE t (id i32 PRIMARY KEY, v lim(3), vs lim(2)[], p pr, d dl, w lim)",
      "INSERT INTO t VALUES (1, 'abc', '{ab}', ROW('xy'), 'de', 'unbounded')",
    ])
      db.execute(sql);
  } finally {
    db.close();
  }

  // The same registration reads every typmod back from the descriptors and still applies it.
  db = openDatabase(path, { skipFsync: true, environment: env(true) });
  try {
    assert.equal(
      run(db, "SELECT name, type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"),
      "id|i32; v|lim(3); vs|lim(2)[]; p|pr; d|dl; w|lim",
    );
    assert.equal(run(db, "SELECT name, type FROM jed_type_fields"), "x|lim(2)");
    for (const sql of [
      "INSERT INTO t (id, v) VALUES (2, 'abcd')",
      "INSERT INTO t (id, vs) VALUES (2, '{abc}')",
      "INSERT INTO t (id, p) VALUES (2, ROW('abc'))",
      "INSERT INTO t (id, d) VALUES (2, 'abc')",
    ])
      assert.equal(
        stateOf(() => db.execute(sql)),
        "22001",
        sql,
      );
  } finally {
    db.close();
  }

  // A registration without the typmod: the file's directory entry for lim is unavailable, so every
  // use of it is (XX002) — the column of the same type without a typmod too (layout-classes.md §13.8
  // item 7: availability is per directory entry).
  db = openDatabase(path, { skipFsync: true, environment: env(false) });
  try {
    for (const sql of [
      "SELECT v FROM t",
      "SELECT vs FROM t",
      "SELECT * FROM t",
      "SELECT w FROM t",
    ]) {
      assert.throws(
        () => db.query(sql),
        (e: unknown) =>
          e instanceof EngineError &&
          e.code() === "XX002" &&
          e.message.includes(
            'type "lim" is not available: the database was written with a type modifier, but the registered type takes none',
          ),
        sql,
      );
    }
    // The table's other columns stay readable.
    assert.equal(run(db, "SELECT id FROM t"), "1");
  } finally {
    db.close();
  }
});

// boolean is the tenth preloaded type, of class bool (layout-classes.md §13.7 7d): its names are
// built-in names, its values stay inline and are never host values, a host function over it receives
// the inline value, and a host type of the bool class is not boolean. Mirrors Go's
// TestBooleanIsAPreloadedType.
test("boolean is a preloaded type", () => {
  const e = BOOL_HOST;
  assert.ok(e.preloaded() && e.inline && e.scalar === "boolean" && e.cls === "bool", "entry");
  assert.equal(preloadedOfScalar("boolean"), e, "preloadedOfScalar");
  assert.ok(preloadedOfScalar("boolean")!.inline, "not body-held");
  assert.equal(e.category, "B", "category");
  assert.equal(e.preferred, true, "preferred");
  assert.equal(scalarTypeFromName("bool"), "boolean", "bool");
  const dt = scalarT("boolean");
  assert.ok(dt.kind === "scalar" && dt.scalar === "boolean" && dt.entry === e, "Type");
  assert.equal(typeScalar(dt), "boolean");
  assert.equal(hostT(e), dt, "hostT");
  assert.deepStrictEqual(hostColType(e), scalarColType("boolean"), "hostColType");
  assert.equal(colTypeHost(hostColType(e)), null, "stored inline");
  // The input is boolin (the literal forms, 22P02), the output boolout (t/f); the value is a boolean,
  // never a host value.
  for (const [text, want] of [
    [" TRUE ", true],
    ["yes", true],
    ["on", true],
    ["1", true],
    ["f", false],
    ["off", false],
  ] as const) {
    assert.deepStrictEqual(parseTypeInput(e, text), boolValue(want), `input ${text}`);
  }
  assert.equal(
    stateOf(() => parseTypeInput(e, "o")),
    "22P02",
    "input o",
  );
  assert.equal(e.boolOutput!(true), "t");
  assert.equal(e.boolOutput!(false), "f");
  const b: EnvironmentBuilder = Environment.builder();
  b.registerType({
    name: "yn",
    componentId: "test/yn",
    class: "bool",
    input: (s: string): boolean => s === "y",
    output: (v: boolean): string => (v ? "y" : "n"),
  });
  let saw = "";
  b.registerFunction({
    name: "negate",
    argTypes: ["boolean"],
    result: "bool",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      saw = v.kind;
      if (v.kind !== "bool") throw new Error("an inline boolean argument");
      return boolValue(!v.value);
    },
  });
  b.registerFunction({
    name: "yn",
    argTypes: ["bool"],
    result: "yn",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      return hostBoolValue("yn", v.kind === "bool" && v.value);
    },
  });
  const env = b.build();
  const create = "CREATE TABLE t (id i32 PRIMARY KEY, b boolean, f yn, bs bool[])";
  const path = join(scratch, "bool_preloaded.jed");
  let db = createDatabase(path, { skipFsync: true, environment: env });
  db.execute(create);
  db.execute("INSERT INTO t VALUES (1, true, 'y', '{t,f}')");
  db.close();
  db = openDatabase(path, { environment: env });
  try {
    const one = (sql: string): Value => [...db.query(sql)][0]![0]!;
    for (const q of ["SELECT negate(true)", "SELECT negate(b) FROM t"]) {
      saw = "";
      const v = one(q);
      assert.ok(v.kind === "bool" && !v.value && saw === "bool", q);
    }
    const f = one("SELECT f FROM t");
    assert.ok(f.kind === "host" && f.type === "yn" && f.bool === true && render(f) === "y", "f");
    assert.equal(one("SELECT b FROM t").kind, "bool", "a boolean value is never a host value");
    // A bool-class host type is not boolean (layout-classes.md §13.7 7d item 3).
    for (const sql of [
      "SELECT f = b FROM t",
      "SELECT b = f FROM t",
      "UPDATE t SET b = f",
      "UPDATE t SET f = b",
      "SELECT 1 FROM t WHERE f",
      "SELECT NOT f FROM t",
      "SELECT f AND b FROM t",
    ]) {
      assert.match(run(db, sql), mismatchPattern(sql), sql);
    }
    // Nor does a bool-class value fill a host function's boolean argument, nor a boolean a
    // bool-class one: 42883.
    for (const sql of ["SELECT negate(f) FROM t", "SELECT yn(f) FROM t"]) {
      assert.match(run(db, sql), /^ERROR 42883:/, sql);
    }
  } finally {
    db.close();
  }
  // The column types after DDL and after a reopen: b is bound to the preloaded boolean, bs is
  // boolean[], and f is the host type yn.
  const eng = new Engine(env);
  execute(eng, create);
  const reloaded = loadEngine(toImage(eng, 4096, 1n), env);
  for (const table of [eng.table("t")!, reloaded.table("t")!]) {
    const [, bt, ft, bst] = table.columns.map((c) => c.type);
    assert.equal(bt, scalarT("boolean"));
    assert.ok(bt!.kind === "scalar" && bt!.entry === BOOL_HOST, "b");
    assert.ok(bst!.kind === "array" && bst!.elem === scalarT("boolean"), "bs");
    assert.ok(ft!.kind === "host" && ft!.name === "yn", "f");
  }
  for (const name of ["bool", "boolean"]) {
    assert.equal(
      stateOf(() =>
        Environment.builder().registerType({
          name,
          componentId: "test/b",
          class: "bool",
          input: (s: string): boolean => s === "t",
          output: (v: boolean): string => String(v),
        }),
      ),
      "42710",
      `registerType(${name})`,
    );
  }
});

// f32 and f64 are the preloaded types of classes float32 and float64 (layout-classes.md §13.7 7f):
// their names (aliases included) are built-in names, their values stay inline and are never host
// values, a host function over one resolves and receives the inline value, and each type's identity
// is its own (f32 is never f64, and neither is an integer). Mirrors Go's TestFloatsArePreloadedTypes.
test("the floats are preloaded types", () => {
  for (const [e, st, _code, cls, preferred, aliases, intSibling] of [
    [F32_HOST, "f32", 13, "float32", false, ["real", "float4"], I32_HOST],
    [F64_HOST, "f64", 12, "float64", false, ["double precision", "float", "float8"], I64_HOST],
  ] as const) {
    assert.ok(
      e.preloaded() && e.inline && e.scalar === st && e.cls === cls && e.name === st,
      `${st}: entry`,
    );
    assert.equal(preloadedOfScalar(st), e, `${st}: preloadedOfScalar`);
    assert.ok(preloadedOfScalar(st)!.inline, `${st}: not body-held`);
    assert.ok(e.cls !== intSibling.cls, `${st}: not an integer class`);
    // The float classes are open to host types from step 6c item 6d (7f item 4).
    assert.ok(
      LAYOUT_CLASSES.find((c) => c.name === cls)!.host && HOST_CLASS_CODE_OK.has(e.classCode),
      `${st}: class closed to host types`,
    );
    assert.equal(
      validHostDescriptor("x", "c", e.classCode, 0, 0),
      true,
      `${st}: a host descriptor of a float class`,
    );
    for (const alias of aliases) assert.equal(scalarTypeFromName(alias), st, `${st}: ${alias}`);
    assert.equal(e.category, "N", `${st}: category`);
    assert.equal(e.preferred, preferred, `${st}: preferred`);
    // The catalog binding names the entry; every scalar reader reads the entry's own scalar.
    const dt = scalarT(st);
    assert.ok(dt.kind === "scalar" && dt.scalar === st && dt.entry === e, `${st}: Type`);
    assert.equal(typeScalar(dt), st);
    assert.equal(hostT(e), dt, `${st}: hostT`);
    assert.deepStrictEqual(hostColType(e), scalarColType(st), `${st}: hostColType`);
    assert.equal(colTypeHost(hostColType(e)), null, `${st}: stored inline`);
    // The input is float4in/float8in (22P02, 22003), the output the shortest round trip; the value
    // is the type's own inline form.
    for (const [text, want] of [
      [" 1.5 ", "1.5"],
      ["0.1", "0.1"],
      ["-Infinity", "-Infinity"],
      ["nan", "NaN"],
      ["-0", "-0"],
    ] as const) {
      const v = parseTypeInput(e, text);
      assert.ok(v.kind === st && render(v) === want, `${st}: input ${text}`);
      assert.equal(e.floatOutput!(v.value), want, `${st}: output ${text}`);
    }
    assert.throws(
      () => parseTypeInput(e, "x"),
      (err: unknown) =>
        err instanceof EngineError &&
        err.code() === "22P02" &&
        err.message.endsWith(`invalid input syntax for type ${st}: "x"`),
      `${st}: input x`,
    );
    assert.equal(
      stateOf(() => parseTypeInput(e, "1e400")),
      "22003",
      `${st}: input 1e400`,
    );
    assert.equal(
      e.floatOutput!(Math.fround(0.1)),
      st === "f32" ? "0.1" : "0.10000000149011612",
      `${st}: output`,
    );
  }
  assert.equal(
    stateOf(() => parseTypeInput(F32_HOST, "1e40")),
    "22003",
    "f32 input 1e40",
  );
  // f32 is never f64.
  assert.notEqual(scalarT("f32"), scalarT("f64"));
  assert.notEqual(F32_HOST.cls, F64_HOST.cls);
  const decimalIn = (s: string): bigint => BigInt(s);
  const decimalOut = (v: bigint): string => v.toString();
  const b: EnvironmentBuilder = Environment.builder();
  for (const name of ["f32", "f64", "real", "float4", "float", "float8", "double precision"]) {
    const got = stateOf(() =>
      b.registerType({
        name,
        componentId: "test/t",
        class: "int64",
        input: decimalIn,
        output: decimalOut,
      }),
    );
    if (!name.includes(" ")) assert.equal(got, "42710", `registerType(${name})`);
    // A multi-word alias is not a host type name at all (42602 before the built-in check).
    else assert.notEqual(got, "", `registerType(${name})`);
    assert.notEqual(scalarTypeFromName(name), undefined, `${name} is a built-in name`);
  }
  b.registerType({
    name: "n64",
    componentId: "test/n64",
    class: "int64",
    input: decimalIn,
    output: decimalOut,
  });
  let saw64 = "";
  let saw32 = "";
  b.registerFunction({
    name: "f64_twice",
    argTypes: ["double precision"],
    result: "f64",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      saw64 = v.kind;
      if (v.kind !== "f64") throw new Error("an inline f64 argument");
      return float64Value(2 * v.value);
    },
  });
  b.registerFunction({
    name: "f32_half",
    argTypes: ["real"],
    result: "f32",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      saw32 = v.kind;
      if (v.kind !== "f32") throw new Error("an inline f32 argument");
      return float32Value(v.value / 2);
    },
  });
  b.registerFunction({
    name: "f32_to_f64",
    argTypes: ["f32"],
    result: "f64",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      if (v.kind !== "f32") throw new Error("an inline f32 argument");
      return float64Value(v.value);
    },
  });
  // A cast between two floats is between two built-in types, which no host owns
  // (builtin-registration.md D1): 42501, whether or not the pair has one.
  assert.equal(
    stateOf(() =>
      b.registerCast({ source: "f32", target: "f64", function: "f32_to_f64", context: "explicit" }),
    ),
    "42501",
    "registerCast(f32, f64)",
  );
  const env = b.build();
  const create = "CREATE TABLE t (id i32 PRIMARY KEY, r real, d double precision, fa f32[], n n64)";
  const path = join(scratch, "float_preloaded.jed");
  let db = createDatabase(path, { skipFsync: true, environment: env });
  db.execute(create);
  db.execute("INSERT INTO t VALUES (1, 1.5, 21, '{0.1,NaN}', '7')");
  db.close();
  db = openDatabase(path, { environment: env });
  try {
    const one = (sql: string): Value => [...db.query(sql)][0]![0]!;
    for (const q of [
      "SELECT f64_twice(21)",
      "SELECT f64_twice(d) FROM t",
      "SELECT f64_twice(21::f64)",
    ]) {
      saw64 = "";
      const v = one(q);
      assert.ok(v.kind === "f64" && render(v) === "42" && saw64 === "f64", q);
    }
    saw32 = "";
    const h = one("SELECT f32_half(r) FROM t");
    assert.ok(h.kind === "f32" && render(h) === "0.75" && saw32 === "f32", "f32_half(r)");
    assert.equal(one("SELECT r FROM t").kind, "f32", "an f32 value is never a host value");
    assert.equal(one("SELECT d FROM t").kind, "f64", "an f64 value is never a host value");
    // A host type compared with a float has no operator (42883); stored into one it is 42804
    // (layout-classes.md §13.7 7f item 4).
    for (const sql of [
      "SELECT n = d FROM t",
      "SELECT d = n FROM t",
      "SELECT n = r FROM t",
      "UPDATE t SET d = n",
      "UPDATE t SET n = d",
    ]) {
      assert.match(run(db, sql), mismatchPattern(sql), sql);
    }
    // The float(p) precision typmod stays unaccepted (float.md §2).
    assert.match(run(db, "SELECT 1::float(53)"), /^ERROR 0A000:/, "float(53)");
    assert.equal(
      run(db, "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"),
      "i32; f32; f64; f32[]; n64",
      "jed_columns types",
    );
    // DDL over the names answers as over any built-in type name (here bool).
    for (const ddl of [
      "DROP TYPE %s",
      "ALTER TYPE %s ADD VALUE 'x'",
      "ALTER TYPE %s RENAME TO z",
      "CREATE TYPE %s AS ENUM ('a')",
    ]) {
      const want = stateOf(() => db.execute(ddl.replace("%s", "bool")));
      for (const name of ["f32", "f64", "real", "float8"]) {
        assert.equal(
          stateOf(() => db.execute(ddl.replace("%s", name))),
          want,
          `${ddl} ${name}`,
        );
      }
    }
  } finally {
    db.close();
  }
  // The column types after DDL and after a reopen: each is bound to its own preloaded entry (f32 is
  // never f64, nor i32), and f32[] is an array of f32.
  const eng = new Engine(env);
  execute(eng, create);
  const reloaded = loadEngine(toImage(eng, 4096, 1n), env);
  for (const table of [eng.table("t")!, reloaded.table("t")!]) {
    const [, r, d, fa, n] = table.columns.map((c) => c.type);
    assert.equal(r, scalarT("f32"));
    assert.equal(d, scalarT("f64"));
    assert.ok(r!.kind === "scalar" && r!.entry === F32_HOST, "r");
    assert.ok(r!.kind === "scalar" && r!.entry !== F64_HOST && r!.entry !== I32_HOST, "r is f32");
    assert.ok(d!.kind === "scalar" && d!.entry === F64_HOST, "d");
    assert.ok(fa!.kind === "array" && fa!.elem === scalarT("f32"), "fa");
    assert.ok(n!.kind === "host" && n!.name === "n64", "n");
  }
});

// text and bpchar are the preloaded types of class varbytes (layout-classes.md §13.7 7g): their names
// (aliases and the char(n) spellings included) are built-in names, their values stay inline and are
// never host values or bodies (bytea shares the class and is held as a body), a host function over
// text resolves and receives the inline value, and each type's identity is its own (text is never
// bpchar, bytea or json; varchar(n) is text with a typmod). Mirrors Go's
// TestStringTypesArePreloadedTypes.
test("the string types are preloaded types", () => {
  for (const [e, st, _code, preferred, aliases] of [
    [TEXT_HOST, "text", 4, true, ["varchar", "character varying", "string"]],
    [BPCHAR_HOST, "bpchar", 23, false, []],
  ] as const) {
    assert.ok(
      e.preloaded() && e.inline && e.scalar === st && e.cls === "varbytes" && e.name === st,
      `${st}: entry`,
    );
    assert.equal(preloadedOfScalar(st), e, `${st}: preloadedOfScalar`);
    assert.ok(preloadedOfScalar(st)!.inline, `${st}: not body-held`);
    assert.equal(preloadedNamed(st), null, `${st}: not named as a body-held type`);
    for (const alias of aliases) assert.equal(scalarTypeFromName(alias), st, `${st}: ${alias}`);
    assert.equal(e.category, "S", `${st}: category`);
    assert.equal(e.preferred, preferred, `${st}: preferred`);
    // The catalog binding names the entry; every scalar reader reads the entry's own scalar, and the
    // type stays collatable (a host varbytes type is not).
    const dt = scalarT(st);
    assert.ok(dt.kind === "scalar" && dt.scalar === st && dt.entry === e, `${st}: Type`);
    assert.equal(typeScalar(dt), st);
    assert.equal(typeAsScalar(dt), st);
    assert.equal(typeKeyScalar(dt), st);
    assert.ok(typeIsTextLike(dt) && typeIsCollatable(dt) && !typeIsBytea(dt), `${st}: text-like`);
    assert.equal(typeCanonicalName(dt), st);
    assert.equal(hostT(e), dt, `${st}: hostT`);
    assert.deepStrictEqual(hostColType(e), scalarColType(st), `${st}: hostColType`);
    assert.equal(colTypeHost(hostColType(e)), null, `${st}: stored inline`);
    assert.equal(sigType([], st), st, `${st}: signature`);
    const at = arrayT(dt);
    assert.ok(typeIsCollatable(at) && !typeIsHostOnly(at), `${st}: array type`);
    // The input is textin/bpcharin: the text as written (an unbounded bpchar keeps its trailing
    // spaces; padding is the length typmod's), checked as UTF-8 without NUL (22021). The output is
    // the text itself, and the value the type's own inline form.
    for (const text of ["", " a b  ", "é€😀"]) {
      const v = parseTypeInput(e, text);
      assert.ok(v.kind === st && v.text === text && render(v) === text, `${st}: input ${text}`);
      assert.equal(e.stringOutput!(text), text, `${st}: output ${text}`);
    }
    // A JS string is UTF-16: its two invalid forms are a NUL and a lone surrogate (lexer.ts
    // checkTextEncoding), named as PostgreSQL names their bytes.
    for (const [text, detail] of [
      ["a\u0000", "0x00"],
      ["a\ud800b", "0xed 0xa0 0x80"],
    ] as const) {
      assert.throws(
        () => parseTypeInput(e, text),
        (err: unknown) =>
          err instanceof EngineError &&
          err.code() === "22021" &&
          err.message.endsWith(`invalid byte sequence for encoding "UTF8": ${detail}`),
        `${st}: input ${JSON.stringify(text)}`,
      );
    }
  }
  // text is never bpchar, bytea or json, though all four are of class varbytes; only bytea is held as
  // a body.
  for (const other of ["bpchar", "bytea", "json", "jsonpath"] as const) {
    assert.notEqual(scalarT("text"), builtinTypeNamed(other), `text is not ${other}`);
    assert.notEqual(sigType([], "text"), sigType([], other), `text's signature is not ${other}'s`);
  }
  assert.ok(
    TEXT_HOST !== BPCHAR_HOST &&
      TEXT_HOST !== BYTEA_HOST &&
      TEXT_HOST.cls === BYTEA_HOST.cls &&
      preloadedNamed("bytea") === BYTEA_HOST &&
      BYTEA_HOST.scalar === null,
    "text, bpchar and bytea share an entry or a value form",
  );
  const input = (s: string): Uint8Array => UTF8.encode(s);
  const output = (b: Uint8Array): string => UTF8_DECODE.decode(b);
  const b: EnvironmentBuilder = Environment.builder().loadUnicodeData(
    new Uint8Array(readFileSync(specPath("collation/fixtures/unicode.jucd"))),
  );
  for (const name of [
    "text",
    "varchar",
    "string",
    "bpchar",
    "char",
    "character",
    "character varying",
  ]) {
    const got = stateOf(() => b.registerType({ name, componentId: "test/t", input, output }));
    if (!name.includes(" ")) assert.equal(got, "42710", `registerType(${name})`);
    // A multi-word alias is not a host type name at all (42602 before the built-in check).
    else assert.notEqual(got, "", `registerType(${name})`);
    assert.ok(builtinTypeName(name), `${name} is a built-in name`);
  }
  // A host type of class varbytes and category S is still not text.
  b.registerType({ name: "label", componentId: "test/label", input, output, category: "S" });
  let sawText = "";
  b.registerFunction({
    name: "shout",
    argTypes: ["text"],
    result: "text",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      sawText = v.kind;
      if (v.kind !== "text") throw new Error("an inline text argument");
      return textValue(v.text.toUpperCase() + "!");
    },
  });
  b.registerFunction({
    name: "text_to_bpchar",
    argTypes: ["text"],
    result: "bpchar",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      if (v.kind !== "text") throw new Error("an inline text argument");
      return bpcharValue(v.text);
    },
  });
  // A cast between two string types is between two built-in types, which no host owns
  // (builtin-registration.md D1): 42501, whether or not the pair has one.
  for (const [source, target] of [
    ["text", "bpchar"],
    ["varchar", "bpchar"],
  ]) {
    assert.equal(
      stateOf(() =>
        b.registerCast({
          source: source!,
          target: target!,
          function: "text_to_bpchar",
          context: "explicit",
        }),
      ),
      "42501",
      `registerCast(${source}, ${target})`,
    );
  }
  const env = b.build();
  const create =
    'CREATE TABLE t (id i32 PRIMARY KEY, s text, v varchar(10), c char(5), u text COLLATE "unicode", ta text[], l label)';
  const path = join(scratch, "string_preloaded.jed");
  let db = createDatabase(path, { skipFsync: true, environment: env });
  db.execute(create);
  db.execute("INSERT INTO t VALUES (1, 'ab', 'cd', 'ef', 'b', '{x,y}', 'lab')");
  db.execute("INSERT INTO t VALUES (2, 'zz', 'zz', 'zz', 'B', '{}', 'z')");
  db.close();
  db = openDatabase(path, { environment: env });
  try {
    const one = (sql: string): Value => [...db.query(sql)][0]![0]!;
    for (const [q, want] of [
      ["SELECT shout('ab')", "AB!"],
      ["SELECT shout(s) FROM t WHERE id = 1", "AB!"],
      ["SELECT shout(v) FROM t WHERE id = 1", "CD!"],
      ["SELECT shout('ab'::varchar(1) || 'b')", "AB!"],
    ] as const) {
      sawText = "";
      const v = one(q);
      assert.ok(v.kind === "text" && v.text === want && sawText === "text", q);
    }
    const c = one("SELECT c FROM t WHERE id = 1");
    assert.ok(c.kind === "bpchar" && c.text === "ef   ", "SELECT c: the padded bpchar");
    const lt = one("SELECT l::text FROM t WHERE id = 1");
    assert.ok(lt.kind === "text" && lt.text === "lab", "l::text: the I/O cast's text");
    // The unicode column orders by its collation ('b' < 'B'), the C one by bytes.
    assert.equal(run(db, "SELECT string_agg(u, ',' ORDER BY u) FROM t"), "b,B", "collated order");
    // `||` with text holds text by role (7g item 2): the host value reaches it through its output.
    const cat = one("SELECT l || s FROM t WHERE id = 1");
    assert.ok(cat.kind === "text" && cat.text === "labab", "l || s");
    // A host varbytes type compared with a string type has no operator (42883); stored into one it
    // is 42804, whatever its category.
    for (const sql of [
      "SELECT l = s FROM t",
      "SELECT s = l FROM t",
      "SELECT l = c FROM t",
      "SELECT v = l FROM t",
      "UPDATE t SET s = l",
      "UPDATE t SET l = s",
      "UPDATE t SET c = l",
      'SELECT l COLLATE "unicode" FROM t',
    ]) {
      assert.match(run(db, sql), mismatchPattern(sql), sql);
    }
    assert.equal(
      run(db, "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"),
      "i32; text; varchar(10); bpchar(5); text; text[]; label",
      "jed_columns types",
    );
    // DDL over the names answers as over any built-in type name (here bool).
    for (const ddl of [
      "DROP TYPE %s",
      "ALTER TYPE %s ADD VALUE 'x'",
      "ALTER TYPE %s RENAME TO z",
      "CREATE TYPE %s AS ENUM ('a')",
    ]) {
      const want = stateOf(() => db.execute(ddl.replace("%s", "bool")));
      for (const name of ["text", "varchar", "bpchar", "string"]) {
        assert.equal(
          stateOf(() => db.execute(ddl.replace("%s", name))),
          want,
          `${ddl} ${name}`,
        );
      }
    }
  } finally {
    db.close();
  }
  // The column types after DDL and after a reopen: each is bound to its own preloaded entry, with its
  // own typmod and collation (varchar(10) is text, char(5) is bpchar, neither is bytea).
  const eng = new Engine(env);
  execute(eng, create);
  const reloaded = loadEngine(toImage(eng, 4096, 1n), env);
  for (const table of [eng.table("t")!, reloaded.table("t")!]) {
    const [, s, v, ch, u, ta, l] = table.columns;
    for (const [col, want] of [
      [s, "text"],
      [v, "text"],
      [ch, "bpchar"],
      [u, "text"],
    ] as const) {
      assert.equal(col!.type, scalarT(want), `${col!.name}: type`);
      assert.ok(col!.type.kind === "scalar" && col!.type.entry === preloadedOfScalar(want));
      assert.ok(typeIsCollatable(col!.type), `${col!.name}: collatable`);
    }
    assert.ok(
      s!.varcharLen === null && v!.varcharLen === 10 && ch!.varcharLen === 5,
      "length typmods",
    );
    assert.ok(s!.collation === null && u!.collation === "unicode", "collations");
    assert.ok(ta!.type.kind === "array" && ta!.type.elem === scalarT("text"), "ta is text[]");
    assert.ok(typeIsCollatable(ta!.type), "ta collatable");
    assert.ok(l!.type.kind === "host" && l!.type.name === "label", "l is the host type label");
    assert.ok(!typeIsCollatable(l!.type) && !typeIsTextLike(l!.type), "label is not text");
  }
});

// decimal and interval are the preloaded types of classes decimal and interval (layout-classes.md
// §13.7 7h): their names (aliases included) are built-in names, their values stay inline and are
// never host values, a host function over one resolves and receives the inline value, each type's
// identity is its own (decimal is never interval nor an integer), and decimal's entry carries its
// rule from typmod to stored width (7h item 2). Mirrors Go's TestDecimalIntervalArePreloadedTypes.
test("decimal and interval are preloaded types", () => {
  for (const [e, st, _code, category, preferred, aliases] of [
    [DECIMAL_HOST, "decimal", 6, "N", false, ["numeric", "dec"]],
  ] as const) {
    assert.ok(
      e.preloaded() && e.inline && e.scalar === st && e.cls === st && e.name === st,
      `${st}: entry`,
    );
    assert.equal(preloadedOfScalar(st), e, `${st}: preloadedOfScalar`);
    assert.ok(preloadedOfScalar(st)!.inline, `${st}: not body-held`);
    assert.equal(preloadedNamed(st), null, `${st}: not named as a body-held type`);
    // Both classes are open to host types from step 6c item 6d (7h item 5).
    assert.ok(
      LAYOUT_CLASSES.find((c) => c.name === st)!.host && HOST_CLASS_CODE_OK.has(e.classCode),
      `${st}: class closed to host types`,
    );
    assert.equal(
      validHostDescriptor("x", "c", e.classCode, 0, 0),
      true,
      `${st}: a host descriptor of class ${st}`,
    );
    for (const alias of aliases) assert.equal(scalarTypeFromName(alias), st, `${st}: ${alias}`);
    assert.equal(e.category, category, `${st}: category`);
    assert.equal(e.preferred, preferred, `${st}: preferred`);
    // The catalog binding names the entry; every scalar reader reads the entry's own scalar.
    const dt = scalarT(st);
    assert.ok(dt.kind === "scalar" && dt.scalar === st && dt.entry === e, `${st}: Type`);
    assert.equal(typeScalar(dt), st);
    assert.equal(typeAsScalar(dt), st);
    assert.equal(typeKeyScalar(dt), st);
    assert.ok(
      !typeIsInteger(dt) &&
        !typeIsFloat(dt) &&
        typeIsDecimal(dt) === (st === "decimal") &&
        !typeIsInterval(dt),
      `${st}: scalar predicates`,
    );
    assert.equal(typeCanonicalName(dt), st);
    assert.equal(hostT(e), dt, `${st}: hostT`);
    assert.deepStrictEqual(hostColType(e), scalarColType(st), `${st}: hostColType`);
    assert.equal(colTypeHost(hostColType(e)), null, `${st}: stored inline`);
    assert.equal(sigType([], st), st, `${st}: signature`);
    const at = arrayT(dt);
    assert.ok(at.kind === "array" && at.elem === dt && !typeIsHostOnly(at), `${st}: array type`);
  }
  // interval has no scalar member (builtin-registration.md §3.6 item 5): its entry alone, its value
  // its codec's inline kind, its stored form its class's carrier; the class is open to hosts (step 6c
  // item 6d).
  assert.ok(
    INTERVAL_HOST.preloaded() &&
      INTERVAL_HOST.inline &&
      INTERVAL_HOST.scalar === null &&
      INTERVAL_HOST.cls === "interval" &&
      INTERVAL_HOST.valueKind === "interval" &&
      INTERVAL_HOST.carrier === "intervalcarrier" &&
      preloadedNamed("interval") === INTERVAL_HOST &&
      preloadedOfScalar("intervalcarrier") === null &&
      scalarTypeFromName("interval") === undefined &&
      INTERVAL_HOST.category === "T" &&
      INTERVAL_HOST.preferred &&
      LAYOUT_CLASSES.find((c) => c.name === "interval")!.host &&
      HOST_CLASS_CODE_OK.has(INTERVAL_HOST.classCode),
    "interval entry",
  );
  const ivt = hostT(INTERVAL_HOST);
  assert.ok(
    ivt.kind === "host" && ivt.entry === INTERVAL_HOST && typeIsInterval(ivt),
    "interval: Type",
  );
  assert.equal(typeScalar(ivt), "intervalcarrier", "interval: carrier");
  assert.equal(typeKeyScalar(ivt), "intervalcarrier", "interval: key scalar");
  const ivct = hostColType(INTERVAL_HOST);
  assert.ok(
    ivct.kind === "scalar" && ivct.scalar === "intervalcarrier" && ivct.host === INTERVAL_HOST,
    "interval: column type",
  );
  // decimal's input is numeric_in (decimal.md §6, 22P02 and the value caps' 22003), its output the
  // value at its display scale; the value is the inline decimal.
  for (const [text, want] of [
    [" 1.50 ", "1.50"],
    ["-0.000", "0.000"],
    ["1_000.5", "1000.5"],
    ["1.5e3", "1500"],
    ["0x10", "16"],
    [".5", "0.5"],
  ] as const) {
    const v = parseTypeInput(DECIMAL_HOST, text);
    assert.ok(v.kind === "decimal" && render(v) === want, `decimal input ${text}`);
    assert.equal(DECIMAL_HOST.decimalOutput!(v.dec), want, `decimal output ${text}`);
  }
  assert.throws(
    () => parseTypeInput(DECIMAL_HOST, "x"),
    (err: unknown) =>
      err instanceof EngineError &&
      err.code() === "22P02" &&
      err.message.endsWith('invalid input syntax for type numeric: "x"'),
    "decimal input x",
  );
  for (const text of ["NaN", "Infinity"]) {
    assert.equal(
      stateOf(() => parseTypeInput(DECIMAL_HOST, text)),
      "22P02",
      `decimal ${text}`,
    );
  }
  assert.equal(
    stateOf(() => parseTypeInput(DECIMAL_HOST, "1e131072")),
    "22003",
    "1e131072",
  );
  // interval's input is interval_in (interval.md §3, 22007 and 22008), its output IntervalStyle
  // postgres; the value is the inline interval. The type-level input takes no qualifier.
  for (const [text, want] of [
    ["1 day 2 hours", "1 day 02:00:00"],
    ["P1Y2M", "1 year 2 mons"],
    [" 90 ", "00:01:30"],
    ["@ 3 days ago", "-3 days"],
    ["0", "00:00:00"],
  ] as const) {
    const v = parseTypeInput(INTERVAL_HOST, text);
    assert.ok(v.kind === "interval" && render(v) === want, `interval input ${text}`);
    assert.equal(INTERVAL_HOST.intervalOutput!(v.iv), want, `interval output ${text}`);
  }
  assert.throws(
    () => parseTypeInput(INTERVAL_HOST, "x"),
    (err: unknown) =>
      err instanceof EngineError &&
      err.code() === "22007" &&
      err.message.endsWith('invalid input syntax for type interval: "x"'),
    "interval input x",
  );
  assert.equal(
    stateOf(() => parseTypeInput(INTERVAL_HOST, "2000000000 days 2000000000 days")),
    "22008",
    "interval input out of range",
  );
  // decimal's typmod-to-width rule: 2/4/8/16 bytes by precision, else the variable-width codec.
  const tm = (p: number) => ({
    decimal: { precision: p, scale: 2 },
    varcharLen: null,
    temporal: null,
    host: null,
  });
  for (const [p, want] of [
    [1, 2],
    [4, 2],
    [5, 4],
    [9, 4],
    [10, 8],
    [18, 8],
    [19, 16],
    [38, 16],
    [39, 0],
    [1000, 0],
  ] as const) {
    assert.equal(DECIMAL_HOST.widthOfTypmod!(tm(p)), want, `decimal width at p = ${p}`);
  }
  assert.equal(
    DECIMAL_HOST.widthOfTypmod!({ decimal: null, varcharLen: null, temporal: null, host: null }),
    0,
    "unconstrained decimal width",
  );
  for (const e of [INTERVAL_HOST, TEXT_HOST, I64_HOST, F64_HOST, BYTEA_HOST]) {
    assert.equal(e.widthOfTypmod, null, `${e.name} carries a width rule`);
  }
  // decimal is never interval, nor either an integer or a float.
  assert.ok(
    scalarT("decimal") !== hostT(INTERVAL_HOST) &&
      sigType([], "decimal") !== INTERVAL_HOST &&
      DECIMAL_HOST !== INTERVAL_HOST &&
      DECIMAL_HOST.cls !== I64_HOST.cls &&
      INTERVAL_HOST.cls !== I64_HOST.cls,
    "decimal and interval share an identity",
  );
  for (const other of ["i16", "i32", "i64", "f64"] as const) {
    assert.notEqual(scalarT("decimal"), scalarT(other), `decimal is not ${other}`);
    assert.notEqual(
      sigType([], "decimal"),
      sigType([], other),
      `decimal's signature is ${other}'s`,
    );
  }
  const intIn = (s: string): bigint => BigInt(s);
  const intOut = (v: bigint): string => v.toString();
  const b: EnvironmentBuilder = Environment.builder();
  for (const name of ["decimal", "numeric", "dec", "interval"]) {
    assert.equal(
      stateOf(() =>
        b.registerType({
          name,
          componentId: "test/t",
          class: "int64",
          input: intIn,
          output: intOut,
        }),
      ),
      "42710",
      `registerType(${name})`,
    );
    assert.ok(builtinTypeName(name), `${name} is a built-in name`);
    assert.notEqual(builtinTypeNamed(name), undefined, `${name} names a built-in type`);
  }
  b.registerType({
    name: "n64",
    componentId: "test/n64",
    class: "int64",
    input: intIn,
    output: intOut,
  });
  let sawDec = "";
  let sawIv = "";
  b.registerFunction({
    name: "dec_twice",
    argTypes: ["numeric"],
    result: "decimal",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      sawDec = v.kind;
      if (v.kind !== "decimal") throw new Error("an inline decimal argument");
      return decimalValue(v.dec.add(v.dec));
    },
  });
  b.registerFunction({
    name: "iv_days",
    argTypes: ["interval"],
    result: "i64",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      sawIv = v.kind;
      if (v.kind !== "interval") throw new Error("an inline interval argument");
      return intValue(BigInt(v.iv.days));
    },
  });
  b.registerFunction({
    name: "dec_to_iv",
    argTypes: ["decimal"],
    result: "interval",
    kernel: () => intervalValue({ months: 0, days: 0, micros: 0n }),
  });
  // A cast between decimal and interval is between two built-in types, which no host owns
  // (builtin-registration.md D1): 42501.
  for (const source of ["decimal", "numeric"]) {
    assert.equal(
      stateOf(() =>
        b.registerCast({ source, target: "interval", function: "dec_to_iv", context: "implicit" }),
      ),
      "42501",
      `registerCast(${source}, interval)`,
    );
  }
  const env = b.build();
  const create =
    "CREATE TABLE t (id i32 PRIMARY KEY, a numeric(4,1), b numeric(12,2), c numeric(24,4), " +
    "d numeric(50,2), e numeric, y interval year, s interval(3), da numeric(5,2)[], n n64)";
  const path = join(scratch, "decimal_interval_preloaded.jed");
  let db = createDatabase(path, { skipFsync: true, environment: env });
  db.execute(create);
  db.execute(
    "INSERT INTO t VALUES (1, 1.25, 2.5, 3.5, 4.5, 21, '3 years 2 months', " +
      "'4 days 1.23456 seconds', '{1.005,2}', '7')",
  );
  db.close();
  db = openDatabase(path, { environment: env });
  try {
    const one = (sql: string): Value => [...db.query(sql)][0]![0]!;
    for (const q of [
      "SELECT dec_twice(21)",
      "SELECT dec_twice(e) FROM t",
      "SELECT dec_twice(21::numeric(4,1)) / 1.0",
    ]) {
      sawDec = "";
      const v = one(q);
      assert.ok(v.kind === "decimal" && render(v).startsWith("42") && sawDec === "decimal", q);
    }
    for (const q of ["SELECT iv_days(s) FROM t", "SELECT iv_days('4 days')"]) {
      sawIv = "";
      const v = one(q);
      assert.ok(render(v) === "4" && sawIv === "interval", q);
    }
    // The typmods stay intrinsic: numeric(4,1) rounded on store, interval year cut, interval(3)
    // rounded.
    for (const [q, want] of [
      ["SELECT a FROM t", "1.3"],
      ["SELECT y FROM t", "3 years"],
      ["SELECT s FROM t", "4 days 00:00:01.235"],
      ["SELECT da FROM t", "{1.01,2.00}"],
      ["SELECT c FROM t", "3.5000"],
    ] as const) {
      const v = one(q);
      assert.ok(v.kind !== "host" && render(v) === want, `${q}: ${render(v)}`);
    }
    // A host type compared with decimal or interval has no operator (42883); stored into one it is
    // 42804 (7h item 5).
    for (const sql of [
      "SELECT n = e FROM t",
      "SELECT e = n FROM t",
      "SELECT n = a FROM t",
      "SELECT n = s FROM t",
      "UPDATE t SET e = n",
      "UPDATE t SET n = e",
      "UPDATE t SET s = n",
    ]) {
      assert.match(run(db, sql), mismatchPattern(sql), sql);
    }
    // jed_columns renders jed's canonical names with their typmods, as before.
    assert.equal(
      run(db, "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"),
      "i32; decimal(4,1); decimal(12,2); decimal(24,4); decimal(50,2); decimal; interval year; " +
        "interval(3); decimal(5,2)[]; n64",
      "jed_columns types",
    );
    // DDL over the names answers as over any built-in type name (here bool).
    for (const ddl of [
      "DROP TYPE %s",
      "ALTER TYPE %s ADD VALUE 'x'",
      "ALTER TYPE %s RENAME TO z",
      "CREATE TYPE %s AS ENUM ('a')",
    ]) {
      const want = stateOf(() => db.execute(ddl.replace("%s", "bool")));
      for (const name of ["decimal", "numeric", "dec", "interval"]) {
        assert.equal(
          stateOf(() => db.execute(ddl.replace("%s", name))),
          want,
          `${ddl} ${name}`,
        );
      }
    }
  } finally {
    db.close();
  }
  // The column types after DDL and after a reopen: each is bound to its own preloaded entry with its
  // own typmod, and the stored slot is the width rule's (2, 8, 16, variable, variable).
  const eng = new Engine(env);
  execute(eng, create);
  const reloaded = loadEngine(toImage(eng, 4096, 1n), env);
  for (const table of [eng.table("t")!, reloaded.table("t")!]) {
    const cols = table.columns;
    for (const [i, want] of [
      [1, "decimal"],
      [2, "decimal"],
      [3, "decimal"],
      [4, "decimal"],
      [5, "decimal"],
    ] as const) {
      const ty = cols[i]!.type;
      assert.equal(ty, scalarT(want), `${cols[i]!.name}: type`);
      assert.ok(ty.kind === "scalar" && ty.entry === preloadedOfScalar(want), cols[i]!.name);
    }
    // interval has no scalar member: its column is its entry (builtin-registration.md §3.6 item 5).
    for (const i of [6, 7]) {
      const ty = cols[i]!.type;
      assert.equal(ty, hostT(INTERVAL_HOST), `${cols[i]!.name}: type`);
      assert.ok(ty.kind === "host" && ty.entry === INTERVAL_HOST, cols[i]!.name);
    }
    for (const [i, p, s, slot] of [
      [1, 4, 1, 2],
      [2, 12, 2, 8],
      [3, 24, 4, 16],
      [4, 50, 2, 0],
    ] as const) {
      const c = cols[i]!;
      assert.ok(c.decimal?.precision === p && c.decimal.scale === s, `${c.name}: typmod`);
      const ct = storeColType(c, new Map(), new Map());
      assert.ok(ct.kind === "scalar", c.name);
      if (slot === 0) assert.equal(ct.fixedDec, undefined, `${c.name}: variable width`);
      else assert.deepStrictEqual(ct.fixedDec, { width: slot, scale: s }, `${c.name}: slot`);
    }
    const ce = storeColType(cols[5]!, new Map(), new Map());
    assert.ok(cols[5]!.decimal === null && ce.kind === "scalar" && ce.fixedDec === undefined, "e");
    assert.ok(cols[6]!.temporal !== null && cols[7]!.temporal !== null, "interval typmods");
    const da = cols[8]!;
    assert.ok(
      da.type.kind === "array" &&
        da.type.elem === scalarT("decimal") &&
        da.decimal?.precision === 5,
      "da is numeric(5,2)[]",
    );
    assert.ok(cols[9]!.type.kind === "host" && cols[9]!.type.name === "n64", "n");
  }
});

// json, jsonb and jsonpath are the preloaded types of classes varbytes, jsonb and varbytes
// (layout-classes.md §13.7 7j): their names are built-in names, their values stay inline and are never
// host values or bodies (bytea shares json's and jsonpath's class and is held as a body), json and
// jsonpath are not comparable by their entries' rule, a host function over json or jsonb receives the
// inline value of a string literal, each type's identity is its own, and jsonpath's entry records its
// staged not-storable limitation (7j item 2). Mirrors Go's TestJSONTypesArePreloadedTypes.
test("json, jsonb and jsonpath are preloaded types", () => {
  // json has no scalar member (builtin-registration.md §3.6 item 5): its entry is its type in the
  // catalog, a signature and a column, its values stay inline (kind "json"), held and stored as the
  // varbytes class's body, and it is not comparable by its entry's rule.
  const je = JSON_HOST;
  assert.ok(
    je.preloaded() &&
      je.inline &&
      je.scalar === null &&
      !je.scalarMember() &&
      je.cls === "varbytes" &&
      je.name === "json" &&
      typeSlotEntry("json") === je &&
      preloadedNamed("json") === je &&
      je.valueKind === "json" &&
      !je.comparable &&
      !je.customKey &&
      je.category === "U" &&
      !je.preferred,
    "json: entry",
  );
  const jdt = hostT(je);
  assert.ok(
    jdt.kind === "host" &&
      jdt.entry === je &&
      jdt === jsonT() &&
      typeIsJson(jdt) &&
      !typeIsJsonb(jdt) &&
      !typeIsJsonPath(jdt) &&
      !typeEquatable(jdt) &&
      !typeIsTextLike(jdt) &&
      !typeIsBytea(jdt) &&
      typeCanonicalName(jdt) === "json",
    "json: Type",
  );
  const jct = hostColType(je);
  assert.ok(jct.kind === "scalar" && jct.host === je && jct.scalar === "varbytes", "json: column");
  assert.ok(!ginElementAdmitted(jct), "json: GIN element");
  assert.ok(sigType([], "json") === je && builtinSigNamed("json") === je, "json: signature");
  assert.ok(rtIsJson(JSON_RT) && JSON_RT.kind === "host" && JSON_RT.t === je, "json: resolved");
  const sv = storedHostValue(je, UTF8.encode('{"k": 1}'));
  assert.ok(sv.kind === "json" && sv.text === '{"k": 1}', "json: stored value");
  assert.equal(
    stateOf(() => storedHostValue(je, new Uint8Array([0xff]))),
    "XX001",
    "json: non-UTF-8",
  );
  // jsonpath has no scalar member either: its values stay inline (kind "jsonpath"), held and stored
  // as the varbytes class's body, it is not comparable, and its codec gives its cast rules (a session
  // input and a bare identity cast).
  const jpe = JSONPATH_HOST;
  assert.ok(
    jpe.preloaded() &&
      jpe.inline &&
      jpe.scalar === null &&
      !jpe.scalarMember() &&
      jpe.cls === "varbytes" &&
      jpe.name === "jsonpath" &&
      typeSlotEntry("jsonpath") === jpe &&
      preloadedNamed("jsonpath") === jpe &&
      jpe.valueKind === "jsonpath" &&
      !jpe.comparable &&
      !jpe.customKey &&
      jpe.category === "U" &&
      !jpe.preferred &&
      jpe.sessionInput !== null &&
      jpe.castIdentityBare,
    "jsonpath: entry",
  );
  for (const other of [JSON_HOST, JSONB_HOST]) {
    assert.ok(
      other.sessionInput === null && !other.castIdentityBare,
      `${other.name} has jsonpath's cast rules`,
    );
  }
  const jpdt = hostT(jpe);
  assert.ok(
    jpdt.kind === "host" &&
      jpdt.entry === jpe &&
      jpdt === jsonpathT() &&
      !typeIsJson(jpdt) &&
      !typeIsJsonb(jpdt) &&
      typeIsJsonPath(jpdt) &&
      !typeEquatable(jpdt) &&
      !typeIsTextLike(jpdt) &&
      !typeIsBytea(jpdt) &&
      typeCanonicalName(jpdt) === "jsonpath",
    "jsonpath: Type",
  );
  const jpct = hostColType(jpe);
  assert.ok(
    jpct.kind === "scalar" && jpct.host === jpe && jpct.scalar === "varbytes",
    "jsonpath: column",
  );
  assert.ok(!ginElementAdmitted(jpct), "jsonpath: GIN element");
  assert.ok(
    sigType([], "jsonpath") === jpe && builtinSigNamed("jsonpath") === jpe,
    "jsonpath: signature",
  );
  assert.ok(
    rtIsJsonPath(JSONPATH_RT) && JSONPATH_RT.kind === "host" && JSONPATH_RT.t === jpe,
    "jsonpath: resolved",
  );
  const jpv = parseTypeInputIn(jpe, "$.a", undefined);
  assert.ok(jpv.kind === "jsonpath" && jpv.text === '$."a"', "jsonpath: session input");
  assert.equal(
    stateOf(() => storedHostValue(jpe, new Uint8Array([0xff]))),
    "XX001",
    "jsonpath: non-UTF-8",
  );
  for (const body of ["$[", "$" + " + 1".repeat(257)]) {
    assert.equal(
      stateOf(() => storedHostValue(jpe, new TextEncoder().encode(body))),
      "XX001",
    );
  }
  // jsonb has no scalar member either: its values stay inline (kind "jsonb"), held and stored as the
  // jsonb class's tree through that class's carrier, and it is comparable by its entry's rule.
  const jbe = JSONB_HOST;
  assert.ok(
    jbe.preloaded() &&
      jbe.inline &&
      jbe.scalar === null &&
      !jbe.scalarMember() &&
      jbe.cls === "jsonb" &&
      jbe.name === "jsonb" &&
      typeSlotEntry("jsonb") === jbe &&
      preloadedNamed("jsonb") === jbe &&
      jbe.valueKind === "jsonb" &&
      jbe.comparable &&
      !jbe.customKey &&
      !jbe.keyable(),
    "jsonb: entry",
  );
  const jbdt = hostT(jbe);
  assert.ok(
    jbdt.kind === "host" &&
      jbdt.entry === jbe &&
      jbdt === jsonbT() &&
      !typeIsJson(jbdt) &&
      typeIsJsonb(jbdt) &&
      !typeIsJsonPath(jbdt) &&
      typeEquatable(jbdt) &&
      typeCanonicalName(jbdt) === "jsonb",
    "jsonb: Type",
  );
  const jbct = hostColType(jbe);
  assert.ok(
    jbct.kind === "scalar" &&
      jbct.host === jbe &&
      jbct.scalar === "jsonbcarrier" &&
      isClass(jbct.scalar, "jsonb") &&
      !colTypeKeyable(jbct),
    "jsonb: column",
  );
  assert.ok(ginElementAdmitted(jbct), "jsonb: GIN element");
  assert.ok(sigType([], "jsonb") === jbe && builtinSigNamed("jsonb") === jbe, "jsonb: signature");
  assert.ok(
    rtIsJsonb(JSONB_RT) &&
      JSONB_RT.kind === "host" &&
      JSONB_RT.t === jbe &&
      rtInClass(JSONB_RT, "jsonb") &&
      !rtIsJson(JSONB_RT) &&
      !rtIsJsonb(JSON_RT),
    "jsonb: resolved",
  );
  // A host may claim jsonb's class from step 6c item 6d, and varbytes (7j item 5).
  assert.ok(
    LAYOUT_CLASSES.find((c) => c.name === "jsonb")!.host &&
      HOST_CLASS_CODE_OK.has(JSONB_HOST.classCode) &&
      HOST_CLASS_CODE_OK.has(JSON_HOST.classCode),
    "jsonb's class is closed to host types (step 6c item 6d), or varbytes is",
  );
  // The gates over the equality rule (7j item 3): the key scalars are those with an equality, and a
  // GIN element is admitted by having an equality (jsonb, above, included).
  for (const st of ALL_SCALAR_TYPES) {
    assert.ok(scalarIsKeyable(st), `${st}: keyable`);
    assert.ok(ginElementAdmitted(scalarColType(st)), `${st}: GIN element`);
  }
  // json's input is json_in: well-formedness checked, the text kept verbatim (json.md §4).
  for (const text of [' {"b":1, "a" : [1, 2.50], "b": 2} ', '"\\u0000"', "[]"]) {
    const v = parseTypeInput(JSON_HOST, text);
    assert.ok(v.kind === "json" && v.text === text, `json input ${text}`);
    assert.equal(JSON_HOST.stringOutput!(v.text), text, `json output ${text}`);
  }
  assert.throws(
    () => parseTypeInput(JSON_HOST, "{bad"),
    (err: unknown) =>
      err instanceof EngineError &&
      err.code() === "22P02" &&
      err.message.endsWith("invalid input syntax for type json") &&
      err.detail === 'Token "bad" is invalid.',
    "json input {bad",
  );
  // jsonb's input is jsonb_in (the canonicalized node tree), its output jsonb_out (json.md §2,
  // §6.2).
  for (const [text, want] of [
    [' {"b":1, "a" : [1, 2.50], "b": 2} ', '{"a": [1, 2.50], "b": 2}'],
    ['"s"', '"s"'],
    ["[]", "[]"],
  ] as const) {
    const v = parseTypeInput(JSONB_HOST, text);
    assert.ok(v.kind === "jsonb" && render(v) === want, `jsonb input ${text}`);
    assert.equal(JSONB_HOST.jsonbOutput!(v.node), want, `jsonb output ${text}`);
  }
  assert.throws(
    () => parseTypeInput(JSONB_HOST, "{bad"),
    (err: unknown) =>
      err instanceof EngineError &&
      err.code() === "22P02" &&
      err.message.endsWith("invalid input syntax for type json"),
    "jsonb input {bad",
  );
  assert.equal(
    stateOf(() => parseTypeInput(JSONB_HOST, '"\\u0000"')),
    "22P05",
    "jsonb NUL",
  );
  // Both inputs gate the nesting depth (json.md §6.4): 256 levels pass, 257 are 54001.
  for (const e of [JSON_HOST, JSONB_HOST]) {
    assert.equal(
      stateOf(() => parseTypeInput(e, "[".repeat(256) + "]".repeat(256))),
      "",
      `${e.name} depth 256`,
    );
    assert.equal(
      stateOf(() => parseTypeInput(e, "[".repeat(257) + "]".repeat(257))),
      "54001",
      `${e.name} depth 257`,
    );
  }
  // jsonpath's input is the compiler (jsonpath_in), its output the canonical text (jsonpath.md §2).
  for (const [text, want] of [
    ["$.a", '$."a"'],
    ["lax $.a[*]", '$."a"[*]'],
    ["strict $", "strict $"],
  ] as const) {
    const v = parseTypeInput(JSONPATH_HOST, text);
    assert.ok(v.kind === "jsonpath" && v.text === want, `jsonpath input ${text}`);
    assert.equal(JSONPATH_HOST.stringOutput!(v.text), want, `jsonpath output ${text}`);
  }
  assert.throws(
    () => parseTypeInput(JSONPATH_HOST, "$.a ? ("),
    (err: unknown) =>
      err instanceof EngineError &&
      err.code() === "42601" &&
      err.message.endsWith("invalid jsonpath: unexpected end of input"),
    "jsonpath input $.a ? (",
  );
  assert.throws(
    () => parseTypeInput(JSONPATH_HOST, ""),
    (err: unknown) =>
      err instanceof EngineError &&
      err.code() === "22P02" &&
      err.message.endsWith('invalid input syntax for type jsonpath: ""'),
    "jsonpath input empty",
  );
  // json is never jsonb, text or bytea, nor jsonpath json, though json, jsonpath, text and bytea
  // share a class; only bytea is held as a body.
  for (const [x, y] of [
    ["json", "jsonb"],
    ["json", "text"],
    ["json", "bytea"],
    ["json", "jsonpath"],
    ["jsonpath", "text"],
  ] as const) {
    assert.ok(
      builtinTypeNamed(x) !== builtinTypeNamed(y) &&
        sigType([], x) !== sigType([], y) &&
        builtinSigNamed(x) !== builtinSigNamed(y),
      `${x} shares an identity with ${y}`,
    );
  }
  const enc = (s: string): Uint8Array => UTF8.encode(s);
  const dec = (b: Uint8Array): string => UTF8_DECODE.decode(b);
  const b: EnvironmentBuilder = Environment.builder();
  for (const name of ["json", "jsonb", "jsonpath"]) {
    assert.equal(
      stateOf(() => b.registerType({ name, componentId: "test/t", input: enc, output: dec })),
      "42710",
      `registerType(${name})`,
    );
    assert.ok(builtinTypeName(name), `${name} is a built-in name`);
    assert.notEqual(builtinTypeNamed(name), undefined, `${name} names a built-in type`);
  }
  b.registerType({ name: "hv", componentId: "test/hv", input: enc, output: dec });
  const saw: Record<string, string> = {};
  for (const [name, arg] of [
    ["json_kind", "json"],
    ["jsonb_kind", "jsonb"],
    ["jsonpath_kind", "jsonpath"],
  ] as const) {
    b.registerFunction({
      name,
      argTypes: [arg],
      result: "text",
      kernel: (_ctx, a) => {
        saw[name] = a[0]!.kind;
        return textValue(render(a[0]!));
      },
    });
  }
  b.registerFunction({
    name: "to_doc",
    argTypes: ["text"],
    result: "json",
    kernel: (_ctx, a) => jsonValue(render(a[0]!)),
  });
  // A cast between two json types is between two built-in types, which no host owns
  // (builtin-registration.md D1): 42501 before the function is looked up.
  for (const [source, target, want] of [
    ["json", "jsonb", "42501"],
    ["jsonb", "json", "42501"],
    ["jsonpath", "json", "42501"],
    ["text", "json", "42501"],
  ]) {
    assert.equal(
      stateOf(() =>
        b.registerCast({
          source: source!,
          target: target!,
          function: "to_doc",
          context: "explicit",
        }),
      ),
      want,
      `registerCast(${source}, ${target})`,
    );
  }
  const env = b.build();
  const create =
    "CREATE TABLE t (id i32 PRIMARY KEY, a json, b jsonb, aa json[], ba jsonb[], h hv)";
  const path = join(scratch, "json_preloaded.jed");
  let db = createDatabase(path, { skipFsync: true, environment: env });
  db.execute(create);
  db.execute(
    `INSERT INTO t VALUES (1, '{"k": 1, "k": 2}', '{"z": 1, "a": 2}', '{"[1]"}', ` +
      `ARRAY['{"x":1}'::jsonb], 'h1')`,
  );
  db.close();
  db = openDatabase(path, { environment: env });
  try {
    // A string literal argument reaches a host function over json, jsonb or jsonpath as the inline
    // value its input reads.
    for (const [q, fn, want, kind] of [
      [`SELECT json_kind('{"x" : 1}')`, "json_kind", '{"x" : 1}', "json"],
      [`SELECT jsonb_kind('{"y": 2, "a": 1}')`, "jsonb_kind", '{"a": 1, "y": 2}', "jsonb"],
      ["SELECT jsonpath_kind('$.a')", "jsonpath_kind", '$."a"', "jsonpath"],
    ] as const) {
      delete saw[fn];
      assert.equal(run(db, q), want, q);
      assert.equal(saw[fn], kind, `${q}: the inline value`);
    }
    // A json-, jsonb- or jsonpath-typed expression argument reaches the function as that type
    // (host-types.md §2.2): a jsonpath cast is read by jsonpath's input into its canonical text.
    for (const [q, want] of [
      ["SELECT json_kind(a) FROM t", '{"k": 1, "k": 2}'],
      [`SELECT json_kind('{"x" : 1}'::json)`, '{"x" : 1}'],
      ["SELECT jsonb_kind(b) FROM t", '{"a": 2, "z": 1}'],
      ["SELECT jsonpath_kind('$ . a'::jsonpath)", '$."a"'],
    ] as const) {
      assert.equal(run(db, q), want, q);
    }
    const one = (sql: string): Value => [...db.query(sql)][0]![0]!;
    const doc = one("SELECT to_doc('[1]')");
    assert.ok(doc.kind === "json" && doc.text === "[1]", "to_doc: the inline json");
    for (const [q, kind] of [
      ["SELECT a FROM t", "json"],
      ["SELECT b FROM t", "jsonb"],
      ["SELECT aa[1] FROM t", "json"],
      ["SELECT ba[1] FROM t", "jsonb"],
    ] as const) {
      assert.equal(one(q).kind, kind, q);
    }
    // json and jsonpath are not comparable (42883, today's texts); a host varbytes type compared
    // with or stored into a json type answers as before (7j item 6).
    for (const [sql, code] of [
      ["SELECT a = a FROM t", "42883"],
      ["SELECT h = a FROM t", "42883"],
      ["SELECT a = h FROM t", "42883"],
      ["SELECT DISTINCT a FROM t", "42883"],
      ["SELECT '$.a'::jsonpath = '$.a'::jsonpath", "42883"],
      ["SELECT h = b FROM t", "42883"],
      ["SELECT b = h FROM t", "42883"],
      ["UPDATE t SET a = h", "42804"],
      ["UPDATE t SET b = h", "42804"],
      ["UPDATE t SET h = a", "42804"],
      ["UPDATE t SET h = b", "42804"],
      ["SELECT h::json FROM t", "42846"],
      ["SELECT b::hv FROM t", "42846"],
    ] as const) {
      assert.ok(run(db, sql).startsWith(`ERROR ${code}:`), `${sql}: ${run(db, sql)}`);
    }
    assert.match(
      run(db, "SELECT a = a FROM t"),
      /operator does not exist: json is not comparable$/,
      "json = json",
    );
    // A jsonpath table column holds the path's canonical text, however it is declared (format v75,
    // jsonpath.md §1; the staged limitation of 7j item 2 is gone).
    for (const sql of [
      "CREATE TABLE p (a jsonpath)",
      "ALTER TABLE p ADD COLUMN b jsonpath",
      "CREATE TABLE pc AS SELECT '$.a'::jsonpath AS a",
      "CREATE MATERIALIZED VIEW pm AS SELECT '$.a'::jsonpath AS a",
      "CREATE DOMAIN dp AS jsonpath",
      "CREATE TABLE pd (a dp)",
      "ALTER TABLE pd ADD COLUMN b dp",
      "INSERT INTO p VALUES ('$ . a', '$.b[*]')",
      "INSERT INTO pd VALUES ('$.c', NULL)",
    ]) {
      assert.equal(run(db, sql), "", sql);
    }
    for (const [q, want] of [
      ["SELECT a FROM p", '$."a"'],
      ["SELECT b FROM p", '$."b"[*]'],
      ["SELECT a FROM pc", '$."a"'],
      ["SELECT a FROM pm", '$."a"'],
      ["SELECT a FROM pd", '$."c"'],
    ] as const) {
      const v = one(q);
      assert.ok(v.kind === "jsonpath" && v.text === want, `${q}: ${JSON.stringify(v)}`);
    }
    // A jsonpath array element, composite field or domain base holds a value too.
    for (const sql of [
      "CREATE TABLE pa (id i32 PRIMARY KEY, a jsonpath[], d dp[])",
      "INSERT INTO pa VALUES (1, NULL, NULL), (2, ARRAY[NULL::jsonpath], NULL)",
      "INSERT INTO pa VALUES (3, ARRAY['$.a'::jsonpath], ARRAY['$.d'::dp])",
      "CREATE TYPE pcomp AS (x jsonpath, y dp)",
      "CREATE TABLE pt (id i32 PRIMARY KEY, c pcomp)",
      "INSERT INTO pt VALUES (1, NULL), (2, ROW(NULL, NULL)), (3, ROW('$.a'::jsonpath, NULL))",
    ]) {
      assert.equal(run(db, sql), "", sql);
    }
    assert.equal(run(db, "SELECT a, d FROM pa WHERE id = 3"), '{"$.\\"a\\""}|{"$.\\"d\\""}');
    assert.equal(run(db, "SELECT c FROM pt WHERE id = 3"), '("$.""a""",)');
    assert.equal(
      run(db, "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"),
      "i32; json; jsonb; json[]; jsonb[]; hv",
      "jed_columns types",
    );
    // DDL over the names answers as over any built-in type name (here bool).
    for (const ddl of [
      "DROP TYPE %s",
      "ALTER TYPE %s ADD VALUE 'x'",
      "ALTER TYPE %s RENAME TO z",
      "CREATE TYPE %s AS ENUM ('a')",
    ]) {
      const want = stateOf(() => db.execute(ddl.replace("%s", "bool")));
      for (const name of ["json", "jsonb", "jsonpath"]) {
        assert.equal(
          stateOf(() => db.execute(ddl.replace("%s", name))),
          want,
          `${ddl} ${name}`,
        );
      }
    }
  } finally {
    db.close();
  }
  // After a reopen the jsonpath columns, element, field and domain base keep their type and values.
  db = openDatabase(path, { environment: env });
  try {
    assert.equal(
      run(db, "SELECT a, d FROM pa ORDER BY id"),
      'NULL|NULL; {NULL}|NULL; {"$.\\"a\\""}|{"$.\\"d\\""}',
    );
    assert.equal(run(db, "SELECT (c).x FROM pt ORDER BY id"), 'NULL; NULL; $."a"');
    assert.equal(run(db, "SELECT a, b FROM p"), '$."a"|$."b"[*]');
    assert.equal(run(db, "SELECT a, b FROM pd"), '$."c"|NULL');
    assert.equal(
      run(db, "SELECT type FROM jed_columns WHERE table_name = 'pa' ORDER BY ordinal"),
      "i32; jsonpath[]; dp[]",
    );
  } finally {
    db.close();
  }
  // The column types after DDL and after a reopen: each is bound to its own preloaded entry.
  const eng = new Engine(env);
  execute(eng, create);
  const reloaded = loadEngine(toImage(eng, 4096, 1n), env);
  for (const table of [eng.table("t")!, reloaded.table("t")!]) {
    const cols = table.columns;
    const jc = cols[1]!.type;
    assert.ok(jc.kind === "host" && jc.entry === JSON_HOST && typeIsJson(jc), "json column: type");
    const ja = cols[3]!.type;
    assert.ok(ja.kind === "array" && typeIsJson(ja.elem), "json[] column: type");
    const bc = cols[2]!.type;
    assert.ok(
      bc.kind === "host" && bc.entry === JSONB_HOST && typeIsJsonb(bc),
      "jsonb column: type",
    );
    const ba = cols[4]!.type;
    assert.ok(ba.kind === "array" && typeIsJsonb(ba.elem), "jsonb[] column: type");
    assert.ok(cols[5]!.type.kind === "host" && cols[5]!.type.name === "hv", "h");
  }
});

// A bool-class type's registration errors, value forms and parameter binding (host-types.md §2.1,
// §3; layout-classes.md §13.7 7d), which the corpus cannot reach. Mirrors Go's TestHostTypeBoolClass.
test("host type bool class", () => {
  const boolIn = (s: string): boolean => {
    if (s === "true") return true;
    if (s === "false") return false;
    throw new Error("not a boolean");
  };
  const boolOut = (v: boolean): string => String(v);
  const tmIn = (): number => 0;
  const tmOut = (): string => "";
  // A bool type takes no typmod, by either apply form.
  for (const apply of [(x: Uint8Array): Uint8Array => x, (v: bigint): bigint => v]) {
    const got = stateOf(() =>
      Environment.builder().registerType({
        name: "tb",
        componentId: "test/tb",
        class: "bool",
        input: boolIn,
        output: boolOut,
        typmod: { in: tmIn, out: tmOut, apply },
      }),
    );
    assert.equal(got, "22023", "a bool type with a typmod");
  }
  assert.throws(
    () =>
      Environment.builder().registerType({
        name: "tb",
        componentId: "test/tb",
        class: "bool",
        input: boolIn,
        output: boolOut,
        typmod: { in: tmIn, out: tmOut, apply: (v: bigint): bigint => v },
      }),
    (e: unknown) =>
      e instanceof EngineError &&
      e.message.includes("host type tb: a bool class takes no type modifier"),
  );
  assert.equal(
    stateOf(() =>
      Environment.builder().registerType({
        name: "tb",
        componentId: "test/tb",
        class: "bool",
        input: undefined as unknown as (s: string) => boolean,
        output: boolOut,
      }),
    ),
    "22023",
    "a bool type without an input",
  );
  // A custom key is varbytes only.
  assert.equal(
    stateOf(() =>
      Environment.builder().registerType({
        name: "tb",
        componentId: "test/tb",
        class: "bool",
        input: boolIn,
        output: boolOut,
        key: (x: Uint8Array) => x,
      }),
    ),
    "22023",
    "a bool type with a custom key",
  );
  const b = Environment.builder();
  b.registerType({
    name: "tb",
    componentId: "test/tb",
    class: "bool",
    input: boolIn,
    output: boolOut,
  });
  b.registerType({
    name: "ti",
    componentId: "test/ti",
    class: "int64",
    input: decimalIn,
    output: decimalOut,
  });
  // A bool-class type may register a GiST opclass, as an integer-class one may (§7 step 7c).
  const op: HostGistOpclassSpec = {
    name: "tb_ops",
    leafKey: (x) => x,
    union: (x) => x,
    consistent: () => true,
  };
  assert.equal(
    stateOf(() => b.registerGistOpclass("tb", op)),
    "",
    "registerGistOpclass on bool",
  );
  // A descriptor naming class 1 (bool) is admitted from format v71; its GiST bit from v86 (§7 step
  // 7c).
  assert.ok(validHostDescriptor("tb", "test/tb", 1, 0, 0), "bool descriptor");
  assert.ok(validHostDescriptor("tb", "test/tb", 1, 0, 0x40), "bool descriptor with bit 6");
  assert.ok(!validHostDescriptor("tb", "test/tb", 1, 0, 0x07), "bool descriptor with a custom key");
  const db = createMemoryDatabase({ environment: b.build() });
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v tb, w ti)");
    // A bound parameter: a value of the type in its form, or a text value the input reads; a value
    // in another class's form is 22000; any other value is 42804.
    const cases: [Value, string][] = [
      [hostBoolValue("tb", true), ""],
      [hostBoolValue("tb", false), ""],
      [textValue("true"), ""],
      [textValue("maybe"), "22P02"],
      [hostIntValue("tb", 1n), "22000"],
      [hostValue("tb", new Uint8Array([1])), "22000"],
      [boolValue(true), "42804"],
      [hostBoolValue("ti", true), "42804"],
    ];
    cases.forEach(([v, want], i) => {
      assert.equal(
        stateOf(() =>
          db.execute("INSERT INTO t (id, v) VALUES ($1, $2)", [intValue(BigInt(i)), v]),
        ),
        want,
        `bind ${i}`,
      );
    });
    assert.match(
      run(db, "INSERT INTO t (id, v) VALUES (20, $1)", [hostIntValue("tb", 1n)]),
      /^ERROR 22000: a value of host type tb must be built from a boolean$/,
    );
    // A boolean bound for an integer-class type is 22000 (built in another class's form).
    assert.match(
      run(db, "INSERT INTO t (id, w) VALUES (9, $1)", [hostBoolValue("ti", true)]),
      /^ERROR 22000: a value of host type ti must be built from an integer$/,
    );
    const got: string[] = [];
    for (const row of db.query("SELECT v FROM t WHERE v IS NOT NULL ORDER BY id")) {
      const v = row[0]!;
      assert.ok(
        v.kind === "host" &&
          typeof v.bool === "boolean" &&
          v.int === undefined &&
          v.body === undefined &&
          v.type === "tb" &&
          render(v) === String(v.bool),
        `value ${JSON.stringify(v, (_k, x) => (typeof x === "bigint" ? String(x) : x))}`,
      );
      got.push(render(v));
    }
    assert.equal(got.join(" "), "true false true");
  } finally {
    db.close();
  }
});

// host_bool_table.jed's statements (format v71, host-types.md §2.1, §8) under the layouts example
// extension's flag, a host type of the bool class: a leading primary-key member (elided from the
// leaf), a value column with a B-tree and a GiST index (the scalar `=` opclass), an array, a
// composite field, and constant defaults. Must match spec/fileformat/verify.rb's HOST_BOOL_TABLE and
// Go's hostBoolGoldenSQL.
const HOST_BOOL_GOLDEN_SQL = [
  "CREATE TYPE fpair AS (a flag, b i32)",
  "CREATE TABLE t (k flag, id i32, v flag, xs flag[], p fpair, PRIMARY KEY (k, id))",
  "INSERT INTO t VALUES ('no', 1, 'yes', '{yes,no}', ROW('yes', 7)), ('no', 2, NULL, NULL, NULL), " +
    "('yes', 1, 'no', '{NULL}', ROW(NULL, NULL)), ('yes', 3, 'yes', '{}', ROW('no', -1))",
  "CREATE INDEX t_v ON t (v)",
  "CREATE INDEX t_vg ON t USING gist (v)",
  "CREATE TABLE d (id i32 PRIMARY KEY, f flag DEFAULT 'yes', g flag DEFAULT NULL)",
  "INSERT INTO d (id) VALUES (1), (2)",
];

const HOST_BOOL_FIXTURE = specPath("fileformat/fixtures/host_bool_table.jed");

test("host_bool_table.jed: the TS core writes the golden byte-identically", () => {
  const db = new Engine(layoutsEnv());
  db.pageSize = HOST_LAYOUTS_GOLDEN_PAGE_SIZE;
  for (const sql of HOST_BOOL_GOLDEN_SQL) execute(db, sql);
  const image = toImage(db, HOST_LAYOUTS_GOLDEN_PAGE_SIZE, 1n);
  const want = new Uint8Array(readFileSync(HOST_BOOL_FIXTURE));
  assert.ok(
    bytesEqual(image, want),
    `host_bool_table.jed: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
  );
});

// The golden opens with the extension and reads back its rows through its keys and indexes; without
// the extension the file opens but a column of an unregistered type is XX002.
test("host_bool_table.jed: reads back, and is XX002 without the extension", () => {
  const path = join(scratch, "host_bool.jed");
  writeFileSync(path, readFileSync(HOST_BOOL_FIXTURE));
  let db = openDatabase(path, { skipFsync: true, environment: layoutsEnv() });
  try {
    for (const [sql, want] of [
      [
        "SELECT k, id, v, xs, p FROM t ORDER BY k, id",
        "no|1|yes|{yes,no}|(yes,7); no|2|NULL|NULL|NULL; yes|1|no|{NULL}|(,); yes|3|yes|{}|(no,-1)",
      ],
      ["SELECT id FROM t WHERE k = 'yes' ORDER BY id", "1; 3"],
      ["SELECT k, id FROM t WHERE v = 'yes' ORDER BY k, id", "no|1; yes|3"],
      ["SELECT count(*) FROM t WHERE v = 'no'", "1"],
      ["SELECT id, f, g FROM d ORDER BY id", "1|yes|NULL; 2|yes|NULL"],
      // The persisted constant default reads back bound to the type.
      ["INSERT INTO d (id) VALUES (3)", ""],
      ["SELECT f, g, f = 'yes' FROM d WHERE id = 3", "yes|NULL|true"],
    ] as const)
      assert.equal(run(db, sql), want, sql);
    for (const level of ["quick", "full"] as const) {
      const r = db.integrityCheck("main", { level, maxFindings: 0, constraints: level === "full" });
      assert.deepEqual(r.findings, [], level);
      assert.deepEqual(r.skipped, [], level);
    }
  } finally {
    db.close();
  }
  db = openDatabase(path, { skipFsync: true, environment: new Environment() });
  try {
    assert.equal(
      stateOf(() => db.query("SELECT k FROM t")),
      "XX002",
    );
  } finally {
    db.close();
  }
});

// bool_bits_table.jed's statements (format v72, format.md "Leaf node" kind 7): 300 rows of three bool
// columns, one of them the layouts extension's flag, over several 256-byte leaves whose split points
// the bit regions' saving decides. Must match spec/fileformat/verify.rb's BOOL_BITS_TABLE and Go's
// boolBitsGoldenSQL.
const BOOL_BITS_GOLDEN_SQL = [
  "CREATE TABLE t (id i32 PRIMARY KEY, a boolean, b boolean, f flag)",
  "INSERT INTO t SELECT g, g % 3 = 0, CASE WHEN g <= 150 AND g % 9 = 0 THEN NULL ELSE g <= 150 END, " +
    "CASE WHEN g % 4 = 0 THEN NULL ELSE g % 2 = 1 END FROM generate_series(1, 300) AS s(g)",
];

const BOOL_BITS_FIXTURE = specPath("fileformat/fixtures/bool_bits_table.jed");
const BOOL_BITS_GOLDEN_PAGE_SIZE = 256;

test("bool_bits_table.jed: the TS core writes the golden byte-identically", () => {
  const db = new Engine(layoutsEnv());
  db.pageSize = BOOL_BITS_GOLDEN_PAGE_SIZE;
  for (const sql of BOOL_BITS_GOLDEN_SQL) execute(db, sql);
  const image = toImage(db, BOOL_BITS_GOLDEN_PAGE_SIZE, 1n);
  const want = new Uint8Array(readFileSync(BOOL_BITS_FIXTURE));
  assert.ok(
    bytesEqual(image, want),
    `bool_bits_table.jed: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
  );
});

// The golden reads back its bits, through a scan, a filter and a key lookup.
test("bool_bits_table.jed: reads back", () => {
  const path = join(scratch, "bool_bits.jed");
  writeFileSync(path, readFileSync(BOOL_BITS_FIXTURE));
  const db = openDatabase(path, { skipFsync: true, environment: layoutsEnv() });
  try {
    for (const [sql, want] of [
      ["SELECT count(*), count(a), count(b), count(f) FROM t", "300|300|284|225"],
      ["SELECT count(*) FROM t WHERE a", "100"],
      ["SELECT count(*) FROM t WHERE b", "134"],
      ["SELECT count(*) FROM t WHERE NOT b", "150"],
      ["SELECT count(*) FROM t WHERE f = 'yes'", "150"],
      [
        "SELECT a, b, f FROM t WHERE id IN (8, 9, 151, 299, 300) ORDER BY id",
        "false|true|NULL; true|NULL|yes; false|false|yes; false|false|yes; true|false|NULL",
      ],
    ] as const)
      assert.equal(run(db, sql), want, sql);
    for (const level of ["quick", "full"] as const) {
      const r = db.integrityCheck("main", { level, maxFindings: 0, constraints: level === "full" });
      assert.deepEqual(r.findings, [], level);
      assert.deepEqual(r.skipped, [], level);
    }
  } finally {
    db.close();
  }
});

// host_class_rule_table.jed's statements (format v73, host-types.md §2.5, §8; layout-classes.md §13.7
// 7i) under the layouts example extension's tag(n) and scaled(p), whose class rules make each use with
// a typmod store in its own class: primary-key members of bytes(3) and int16, an int32 column with a
// B-tree, the registered int64 and varbytes uses, a domain base, array elements, composite fields,
// and defaults. Must match spec/fileformat/verify.rb's HOST_CLASS_RULE_TABLE and Go's
// hostClassRuleGoldenSQL.
const HOST_CLASS_RULE_GOLDEN_SQL = [
  "CREATE TYPE tpair AS (a tag(2), b scaled(4))",
  "CREATE DOMAIN tdom AS scaled(9)",
  "CREATE TABLE t (k tag(3), s scaled(4), w scaled(9), v scaled(12), u tag, d tdom, xs tag(2)[], " +
    "ys scaled(4)[], p tpair, PRIMARY KEY (k, s))",
  "INSERT INTO t VALUES ('ab', '#1', '#100000', '#123456789012', 'free', '#-7', '{a,bc}', '{#1,#-9999}', " +
    "ROW('x', '#12')), ('ab', '#-2', NULL, NULL, NULL, NULL, NULL, NULL, NULL), " +
    "('zzz', '#9999', '#-999999999', '#-1', '', '#0', '{NULL}', '{}', ROW(NULL, NULL))",
  "CREATE INDEX t_u ON t (u)",
  "CREATE INDEX t_w ON t (w)",
  "CREATE TABLE d (id i32 PRIMARY KEY, t tag(3) DEFAULT 'x', s scaled(4) DEFAULT NULL, n scaled DEFAULT '#5')",
  "INSERT INTO d (id) VALUES (1), (2)",
];

const HOST_CLASS_RULE_FIXTURE = specPath("fileformat/fixtures/host_class_rule_table.jed");

test("host_class_rule_table.jed: the TS core writes the golden byte-identically", () => {
  const db = new Engine(layoutsEnv());
  db.pageSize = HOST_LAYOUTS_GOLDEN_PAGE_SIZE;
  for (const sql of HOST_CLASS_RULE_GOLDEN_SQL) execute(db, sql);
  const image = toImage(db, HOST_LAYOUTS_GOLDEN_PAGE_SIZE, 1n);
  const want = new Uint8Array(readFileSync(HOST_CLASS_RULE_FIXTURE));
  assert.ok(
    bytesEqual(image, want),
    `host_class_rule_table.jed: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
  );
});

// The golden opens with the extension and reads back its rows through its keys and indexes; without
// the extension the file opens but a column of an unregistered type is XX002.
test("host_class_rule_table.jed: reads back, and is XX002 without the extension", () => {
  const path = join(scratch, "host_class_rule.jed");
  writeFileSync(path, readFileSync(HOST_CLASS_RULE_FIXTURE));
  let db = openDatabase(path, { skipFsync: true, environment: layoutsEnv() });
  try {
    for (const [sql, want] of [
      [
        "SELECT k, s, w, v, u, d, xs, ys, p FROM t ORDER BY k, s",
        'ab |#-2|NULL|NULL|NULL|NULL|NULL|NULL|NULL; ab |#1|#100000|#123456789012|free|#-7|{"a ",bc}|{#1,#-9999}|("x ",#12); zzz|#9999|#-999999999|#-1||#0|{NULL}|{}|(,)',
      ],
      ["SELECT s FROM t WHERE k = 'ab ' ORDER BY s", "#-2; #1"],
      ["SELECT k FROM t WHERE w = '#-999999999'", "zzz"],
      ["SELECT count(*) FROM t WHERE w = '#100000000000'", "0"],
      ["SELECT k FROM t WHERE u = 'free'", "ab "],
      ["SELECT id, t, s, n FROM d ORDER BY id", "1|x  |NULL|#5; 2|x  |NULL|#5"],
    ] as const)
      assert.equal(run(db, sql), want, sql);
    for (const level of ["quick", "full"] as const) {
      const r = db.integrityCheck("main", { level, maxFindings: 0, constraints: level === "full" });
      assert.deepEqual(r.findings, [], level);
      assert.deepEqual(r.skipped, [], level);
    }
  } finally {
    db.close();
  }
  db = openDatabase(path, { skipFsync: true, environment: new Environment() });
  try {
    assert.equal(
      stateOf(() => db.query("SELECT k FROM t")),
      "XX002",
    );
  } finally {
    db.close();
  }
});

// crType is a varbytes test type whose typmod is its one modifier and whose class rule (when classOf is
// given) names a class per typmod; its typmod_apply leaves the body unchanged, so a stored body of
// another width reaches the use's class check (host-types.md §2.5; layout-classes.md §13.7 7i).
function crType(classOf?: (tm: number) => string) {
  return {
    name: "cr",
    componentId: "test/cr",
    input: (s: string): Uint8Array => UTF8.encode(s),
    output: (b: Uint8Array): string => UTF8_DECODE.decode(b),
    typmod: {
      in: (mods: bigint[]): number => Number(mods[0]!),
      out: (tm: number): string => `(${tm})`,
      apply: (body: Uint8Array): Uint8Array => body,
      ...(classOf === undefined ? {} : { classOf }),
    },
  };
}

// crRule names bytes(n) for typmods 1 … 99 and, past that, the classes a rule may not name for a bytes
// type: bool (100), bytes(0) (101), no class (102), int16 (103); varbytes otherwise.
function crRule(tm: number): string {
  if (tm >= 1 && tm <= 99) return `bytes(${tm})`;
  if (tm === 100) return "bool";
  if (tm === 101) return "bytes(0)";
  if (tm === 102) return undefined as unknown as string;
  if (tm === 103) return "int16";
  return "varbytes";
}

// A class rule's registration errors, the result-class errors where a typmod is resolved, the use's
// class check (22000, which the layouts extension's tag cannot reach), and the reopen verdict when the
// rule changes (host-types.md §2.5, §9; layout-classes.md §13.7 7i).
test("host type class rule", () => {
  const input = (s: string): Uint8Array => UTF8.encode(s);
  const output = (b: Uint8Array): string => UTF8_DECODE.decode(b);
  const tm = {
    in: (): number => 1,
    out: (): string => "(1)",
    apply: (b: Uint8Array): Uint8Array => b,
    classOf: (): string => "bytes(1)",
  };
  for (const [spec, want] of [
    [
      { name: "m", componentId: "test/m", input, output, typmod: { classOf: tm.classOf } },
      "a class rule needs a type modifier",
    ],
    [
      { name: "m", componentId: "test/m", input, output, typmod: tm, key: (b: Uint8Array) => b },
      "a class rule needs the class's own equality, order and key",
    ],
    [
      { name: "m", componentId: "test/m", input, output, typmod: tm, comparable: false },
      "a class rule needs the class's own equality, order and key",
    ],
  ] as const) {
    assert.throws(
      () => Environment.builder().registerType(spec as never),
      (e: unknown) => e instanceof EngineError && e.code() === "22023" && e.message.includes(want),
      want,
    );
  }
  // A type with a class rule takes no GiST opclass of its own.
  const b = Environment.builder().registerType(crType(crRule));
  assert.throws(
    () =>
      b.registerGistOpclass("cr", {
        name: "cr_ops",
        union: (a: Uint8Array) => a,
        consistent: () => true,
      }),
    (e: unknown) =>
      e instanceof EngineError &&
      e.code() === "22023" &&
      e.message.includes("a type with a class rule takes no GiST operator class"),
  );

  const path = join(scratch, "class-rule.jed");
  const env = (classOf?: (tm: number) => string): Environment =>
    Environment.builder().registerType(crType(classOf)).build();
  let db = createDatabase(path, { skipFsync: true, environment: env(crRule) });
  try {
    // A rule naming a class outside the type's lane value is 22023 where the typmod is resolved.
    for (const [sql, msg] of [
      ["SELECT 'x'::cr(100)", "class rule for type cr returned class bool"],
      ["SELECT 'x'::cr(101)", "class rule for type cr returned class bytes(0)"],
      ["CREATE TABLE z (v cr(102))", "class rule for type cr returned class none"],
      ["CREATE TABLE z (v cr(103)[])", "class rule for type cr returned class int16"],
    ] as const) {
      assert.throws(
        () => db.execute(sql),
        (e: unknown) => e instanceof EngineError && e.code() === "22023" && e.message.includes(msg),
        sql,
      );
    }
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v cr(3), w cr(200), u cr)");
    db.execute("INSERT INTO t VALUES (1, 'abc', 'any length', 'free')");
    // typmod_apply's result must fit the use's class: 22000 for a bytes(3) body of another width.
    for (const sql of ["INSERT INTO t (id, v) VALUES (2, 'ab')", "UPDATE t SET v = 'abcd'"]) {
      assert.throws(
        () => db.execute(sql),
        (e: unknown) =>
          e instanceof EngineError &&
          e.code() === "22000" &&
          e.message.includes("a value of host type cr must be 3 bytes"),
        sql,
      );
    }
  } finally {
    db.close();
  }

  // The same rule reads every use back.
  db = openDatabase(path, { skipFsync: true, environment: env(crRule) });
  try {
    assert.equal(run(db, "SELECT v, w, u FROM t"), "abc|any length|free");
  } finally {
    db.close();
  }

  // A rule that names another class for a recorded typmod, or no rule at all, makes the type
  // unavailable for that handle (XX002 naming both layouts).
  for (const [classOf, msg] of [
    [() => "varbytes", "written with layout bytes(3), but layout varbytes is registered"],
    [undefined, "written with layout bytes(3), but layout varbytes is registered"],
    [() => "bytes(4)", "written with layout bytes(3), but layout bytes(4) is registered"],
  ] as const) {
    db = openDatabase(path, { skipFsync: true, environment: env(classOf) });
    try {
      assert.throws(
        () => db.query("SELECT v FROM t"),
        (e: unknown) => e instanceof EngineError && e.code() === "XX002" && e.message.includes(msg),
        msg,
      );
      assert.equal(run(db, "SELECT id FROM t"), "1");
    } finally {
      db.close();
    }
  }
});

// New SQL can use a typed ~ overload. The partial index still uses the implicit label-to-text
// cast and built-in regex it selected when it was created, including during REINDEX.
test("reopen preserves the built-in regex in a partial index", () => {
  const path = join(scratch, "pattern-reopen.jed");
  const query = "SELECT id FROM rx WHERE v ~ '^a'::text";
  let db = createDatabase(path, { skipFsync: true, environment: layoutsEnv() });
  try {
    db.execute("CREATE TABLE rx (id i64 PRIMARY KEY, v label, n i64)");
    db.execute("CREATE UNIQUE INDEX rx_key ON rx(n) WHERE v ~ '^a'::text");
    db.execute("INSERT INTO rx VALUES (1, 'abc', 1)");
    assert.equal(run(db, query), "1");
  } finally {
    db.close();
  }

  const b = registerLayouts(Environment.builder());
  b.registerFunction({
    name: "label_never",
    argTypes: ["label", "text"],
    result: "bool",
    kernel: () => boolValue(false),
    volatility: "immutable",
    componentId: "test/label_never",
  });
  b.registerOperator({ symbol: "~", function: "label_never", left: "label", right: "text" });
  db = openDatabase(path, { skipFsync: true, environment: b.build() });
  try {
    assert.equal(run(db, query), "");
    const duplicate = () => db.execute("INSERT INTO rx VALUES (2, 'abc', 1)");
    assert.equal(stateOf(duplicate), "23505");
    db.execute("REINDEX INDEX rx_key");
    assert.equal(stateOf(duplicate), "23505");
    checkIntegrity(db);
  } finally {
    db.close();
  }
});
