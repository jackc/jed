// The fixed-width slot of a decimal-class host column naming decimal_io (format v89,
// spec/design/builtin-registration.md §7 step 7f; host-types.md §8): the parts the corpus cannot
// reach (CLAUDE.md §7) — the stored class a typmod selects, against numeric(p,s)'s, the type
// directory's flags bit 7 and its XX001s, and the reopen verdicts. The SQL behavior is
// types/host_class_lanes_jed.test; the bytes are the host_class_lanes_table.jed golden. Mirrors
// impl/go/host_decimal_slot_test.go.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import {
  createDatabase,
  type Database,
  EngineError,
  Environment,
  openDatabase,
} from "../src/lib.ts";
import { Engine, execute } from "../src/tooling.ts";
import type { ColType } from "../src/catalog.ts";
import { encodeValue, fixedValueWidth, readInlineBody } from "../src/format.ts";
import { HOST_CLASS_CODE, HOST_FLAG_DEC_PACK, hostClassValueOf } from "../src/host_type.ts";
import { decodeTypeDirEntry, TypeDirLoad } from "../src/type_directory.ts";
import { parseDecimalLiteral } from "../src/kernels.ts";
import type { Decimal } from "../src/decimal.ts";
import { render } from "../src/value.ts";

const scratch = mkdtempSync(join(tmpdir(), "jed-host-decimal-slot-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

const decIn = (s: string): Decimal => parseDecimalLiteral(s);
const decOut = (d: Decimal): string => d.render();

// ownTypmod is a decimal-class type's own typmod with numeric(p,s)'s packing (no rounding: the stored
// class is what these tests read).
const ownTypmod = {
  in: (m: bigint[]): number => (Number(m[0]!) << 16) | (Number(m[1] ?? 0n) & 0xffff),
  out: (tm: number): string => `(${tm >>> 16},${((tm & 0xffff) << 16) >> 16})`,
  apply: (d: Decimal): Decimal => d,
};

// decSlotEnv registers money2 (decimal_io; with a typmod of its own when own) and money3, a
// decimal-class type with its own typmod.
function decSlotEnv(own: boolean): Environment {
  const b = Environment.builder();
  if (own) {
    b.registerType({
      name: "money2",
      componentId: "test/dec",
      class: "decimal",
      input: decIn,
      output: decOut,
      typmod: ownTypmod,
    });
  } else {
    b.registerType({ name: "money2", componentId: "test/dec", codec: "decimal_io" });
  }
  b.registerType({
    name: "money3",
    componentId: "test/dec",
    class: "decimal",
    input: decIn,
    output: decOut,
    typmod: ownTypmod,
  });
  return b.build();
}

// A money2(p,s) table column stores exactly as numeric(p,s) does; a field, an element, a type with a
// typmod of its own and an unmodified use keep the variable-width codec.
test("host decimal slot: a column's stored class is numeric(p,s)'s", () => {
  const eng = new Engine(decSlotEnv(false));
  for (const sql of [
    "CREATE DOMAIN dm AS money2(8,2)",
    "CREATE DOMAIN dn AS numeric(8,2)",
    "CREATE TYPE cm AS (a money2(8,2))",
    "CREATE TABLE t (id i32 PRIMARY KEY, " +
      "a money2(4,2), an numeric(4,2), b money2(9,3), bn numeric(9,3), c money2(18,0), cn numeric(18,0), " +
      "d money2(38,-5), dn numeric(38,-5), e money2(3,-2), en numeric(3,-2), f money2(39,2), fn numeric(39,2), " +
      "g money2, gn numeric, h dm, hn dn, i money2(8,2)[], j cm, k money3(8,2))",
  ])
    execute(eng, sql);
  const snap = eng.typeCatalogSnap();
  const types = new Map<string, ColType>();
  for (const c of eng.table("t")!.columns) types.set(c.name, snap.storeColType(c));
  const fd = (n: string): { width: number; scale: number } | undefined => {
    const ct = types.get(n)!;
    return ct.kind === "scalar" ? ct.fixedDec : undefined;
  };
  for (const [h, n] of [
    ["a", "an"],
    ["b", "bn"],
    ["c", "cn"],
    ["d", "dn"],
    ["e", "en"],
    ["f", "fn"],
    ["g", "gn"],
    ["h", "hn"],
  ] as const) {
    assert.deepStrictEqual(fd(h), fd(n), `${h}: slot and scale, numeric's`);
    assert.equal(
      fixedValueWidth(types.get(h)!),
      fixedValueWidth(types.get(n)!),
      `${h}: leaf class`,
    );
    const ht = types.get(h)!;
    assert.ok(ht.kind === "scalar" && ht.host !== undefined, `${h}: the stored type kept its host`);
  }
  // A column of a domain over money2(8,2) takes the slot, as one over numeric(8,2) does.
  assert.deepStrictEqual(
    ["a", "b", "c", "d", "f", "h"].map((n) => fd(n)?.width ?? 0),
    [2, 4, 8, 16, 0, 4],
  );
  const i = types.get("i")!;
  const j = types.get("j")!;
  assert.ok(i.kind === "array" && i.elem.kind === "scalar" && i.elem.fixedDec === undefined, "i");
  assert.ok(
    j.kind === "composite" && j.fields[0]!.type.kind === "scalar" && !j.fields[0]!.type.fixedDec,
    "j",
  );
  assert.equal(fd("k"), undefined, "a type with its own typmod");
  // A slot body decodes to a host value of the column's type.
  const b = types.get("b")!;
  assert.ok(b.kind === "scalar" && b.host !== undefined);
  const v = hostClassValueOf(b.host, { kind: "decimal", dec: parseDecimalLiteral("-12.345") });
  const enc = encodeValue(b, v);
  assert.equal(enc.length, 5);
  const back = readInlineBody(b, enc, { pos: 1 }, "construct");
  assert.ok(back.kind === "host" && back.entry === b.host, "a host value of the type");
  assert.equal(render(back), "-12.345");
});

// validEntry reports whether a type directory entry of this identity decodes.
function validEntry(name: string, comp: string, classCode: number, flags: number): boolean {
  const c = new TextEncoder().encode(comp);
  const body = [c.length >> 8, c.length & 0xff, ...c, 0, 0, 0, 1, classCode];
  if (classCode === HOST_CLASS_CODE.get("bytes")) body.push(4);
  body.push(flags);
  try {
    decodeTypeDirEntry(name, Uint8Array.from(body));
    return true;
  } catch (e) {
    assert.ok(e instanceof EngineError && e.message.includes("invalid flags"), String(e));
    return false;
  }
}

// The directory records bit 7 for a type naming decimal_io only, and a reader refuses it elsewhere.
test("host decimal slot: the directory's flags bit 7", () => {
  const env = decSlotEnv(false);
  const reg = env.hostFunctions()!;
  const m2 = reg.hostType("money2")!;
  const m3 = reg.hostType("money3")!;
  assert.ok(m2.decPack && !m3.decPack, "decPack");
  const eng = new Engine(env);
  execute(eng, "CREATE TABLE t (id i32 PRIMARY KEY, a money2(8,2), b money3(8,2))");
  const decimal = HOST_CLASS_CODE.get("decimal")!;
  assert.ok(validEntry("x", "c", decimal, HOST_FLAG_DEC_PACK));
  for (const [classCode, comp] of [
    [HOST_CLASS_CODE.get("varbytes")!, "c"],
    [HOST_CLASS_CODE.get("int64")!, "c"],
    [HOST_CLASS_CODE.get("bytes")!, "c"],
  ] as const)
    assert.equal(validEntry("x", comp, classCode, HOST_FLAG_DEC_PACK), false, `class ${classCode}`);
  assert.equal(validEntry("decimal", "", decimal, HOST_FLAG_DEC_PACK), false, "a preloaded entry");
  // A use of a bit-7 type whose typmod is no numeric(p,s) packing is XX001.
  const body = [0, 1, 0x63, 0, 0, 0, 1, decimal, HOST_FLAG_DEC_PACK];
  for (const tm of [0, 1001 << 16, (1 << 16) | 0x1000]) {
    const ld = TypeDirLoad.load([{ name: "money2", body: Uint8Array.from(body) }], null);
    const buf = Uint8Array.from([
      0,
      0,
      tm >>> 24,
      (tm >>> 16) & 0xff,
      (tm >>> 8) & 0xff,
      tm & 0xff,
    ]);
    assert.throws(
      () => ld.readType(buf, { pos: 0 }),
      (e: unknown) =>
        e instanceof EngineError &&
        e.code() === "XX001" &&
        e.message.includes("invalid type modifier"),
      `typmod ${tm}`,
    );
  }
});

function run(db: Database, sql: string): string {
  const out: string[] = [];
  const rows = db.query(sql);
  try {
    for (const row of rows) out.push(row.map((v) => render(v)).join("|"));
  } finally {
    rows.close();
  }
  return out.join("; ");
}

// A file written with money2(p,s) slots decodes them on reopen; without the registration, or under a
// money2 with its own typmod, the type is unavailable (the latter by layout) and the file still opens.
test("host decimal slot: reopen with, without and under a changed registration", () => {
  const path = join(scratch, "d.jed");
  const db = createDatabase(path, { skipFsync: true, environment: decSlotEnv(false) });
  for (const sql of [
    "CREATE TABLE t (id i32 PRIMARY KEY, m money2(8,2), w money2(30,4), n i32)",
    "CREATE INDEX t_m ON t (m)",
    "INSERT INTO t VALUES (1, '12.345', '-1.23456', 10), (2, NULL, '99999999999999999999999999.9999', 20), (3, '-999999.99', NULL, 30)",
  ])
    db.execute(sql);
  db.close();
  const want: [string, string][] = [
    [
      "SELECT id, m, w FROM t ORDER BY m NULLS FIRST",
      "2|NULL|99999999999999999999999999.9999; 3|-999999.99|NULL; 1|12.35|-1.2346",
    ],
    ["SELECT sum(n) FROM t", "60"],
  ];
  for (const [env, reason] of [
    [decSlotEnv(false), ""],
    [new Environment(), "it is not registered"],
    [
      decSlotEnv(true),
      "the database was written with layout decimal with numeric(p,s) slots, but layout decimal is registered",
    ],
  ] as const) {
    const db = openDatabase(path, { skipFsync: true, environment: env });
    try {
      for (const [sql, w] of want) {
        if (reason !== "" && sql.includes("m, w")) {
          assert.throws(
            () => run(db, sql),
            (e: unknown) =>
              e instanceof EngineError && e.code() === "XX002" && e.message.includes(reason),
            reason,
          );
          continue;
        }
        assert.equal(run(db, sql), w, sql);
      }
      if (reason === "") {
        // The slot's index rebuilds to the same entries.
        db.execute("REINDEX TABLE t");
        assert.equal(run(db, "SELECT id FROM t WHERE m = money2 '-999999.99'"), "3");
      }
      for (const level of ["quick", "full"] as const) {
        const r = db.integrityCheck("main", {
          level,
          maxFindings: 0,
          constraints: level === "full",
        });
        assert.deepEqual(r.findings, [], level);
      }
    } finally {
      db.close();
    }
  }
});
