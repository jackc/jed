// A host type's typmod-aware and session-reading inputs (spec/design/host-types.md §2.5, §5.1;
// builtin-registration.md §7 step 6c item 6c): the registration surface and the context seams the
// corpus cannot reach. The SQL behavior is the corpus's (types/host_typmod_input_jed.test,
// types/host_session_input_jed.test, types/host_codec_timestamp_jed.test). Mirrors
// impl/go/host_input_forms_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import type { HostContext } from "../src/host_context.ts";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  engineCodecs,
  type HostCodecTypeSpec,
  type HostTypeSpec,
} from "../src/lib.ts";
import type { Session } from "../src/shared.ts";
import { render, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

const enc = new TextEncoder();
const dec = new TextDecoder();

function registerError(spec: HostTypeSpec | HostCodecTypeSpec): EngineError | null {
  try {
    Environment.builder().registerType(spec as HostTypeSpec);
  } catch (e) {
    if (e instanceof EngineError) return e;
    throw e;
  }
  return null;
}

const typmod = {
  in: (): number => 1,
  out: (): string => "(1)",
};

test("input forms: registration errors and accepted forms", () => {
  const input = (s: string): Uint8Array => enc.encode(s);
  const output = (b: Uint8Array): string => dec.decode(b);
  const iin = (s: string): bigint => BigInt(s);
  const iout = (v: bigint): string => v.toString();
  const apply = (b: Uint8Array): Uint8Array => b;
  const intApply = (v: bigint): bigint => v;
  const textIn = (mods: string[]): number => mods.length;
  const tin = (s: string): Uint8Array => enc.encode(s);
  const itin = (s: string): bigint => BigInt(s);
  const sin = (_c: HostContext, s: string): Uint8Array => enc.encode(s);
  const isin = (_c: HostContext, s: string): bigint => BigInt(s);
  const stin = (_c: HostContext, s: string): Uint8Array => enc.encode(s);
  const istin = (_c: HostContext, s: string): bigint => BigInt(s);
  const name = "m";
  const componentId = "test/m";
  // A JavaScript caller may pass any fields; the casts stand for one.
  const cases: [unknown, string][] = [
    [
      { name, componentId, input, output, typmod: { input: tin } },
      "a typmod input needs a type modifier",
    ],
    [
      {
        name,
        componentId,
        class: "int64",
        input: iin,
        output: iout,
        typmod: { sessionInput: istin },
      },
      "a typmod input needs a type modifier",
    ],
    [
      {
        name,
        componentId,
        input,
        output,
        typmod: { ...typmod, apply, input: tin, sessionInput: stin },
      },
      "a typmod input and a session typmod input cannot be combined",
    ],
    [
      {
        name,
        componentId,
        class: "bool",
        input: (s: string) => s === "t",
        output: String,
        sessionInput: sin,
      },
      "a bool class takes no session input",
    ],
    [{ name, componentId, output }, "input and output are required"],
    [{ name, componentId, class: "int64", output: iout }, "input and output are required"],
    [
      { name, componentId, class: "bool", sessionInput: sin, output: String },
      "input and output are required",
    ],
    [
      { name, componentId, codec: "timestamptz_io", sessionInput: isin },
      "takes its input from the codec",
    ],
    [
      { name, componentId, codec: "date_io", typmod: { ...typmod, apply: intApply, input: itin } },
      "takes its input from the codec",
    ],
    [
      { name, componentId, codec: "timestamp_io", typmod: { ...typmod, apply: intApply } },
      "brings its own type modifier",
    ],
    [
      { name, componentId, codec: "bytea_io", typmod: { ...typmod, apply, textIn } },
      "typmod_in, typmod_out and typmod_apply are required together",
    ],
    [
      {
        name,
        componentId,
        codec: "int64_io",
        typmod: { textIn, out: typmod.out, apply: intApply },
      },
      "a text type modifier needs a bytes class",
    ],
    [
      { name, componentId, codec: "bool_io", typmod: { ...typmod, apply } },
      "a bool class takes no type modifier",
    ],
    [
      { name, componentId, codec: "bytea_io", typmod: { ...typmod } },
      "typmod_in, typmod_out and typmod_apply are required together",
    ],
    [
      {
        name,
        componentId,
        codec: "float64_io",
        typmod: { ...typmod, apply: Number, classOf: () => "int32" },
      },
      "a class rule needs an integer or bytes class",
    ],
  ];
  for (const [spec, want] of cases) {
    const err = registerError(spec as HostTypeSpec);
    assert.ok(
      err !== null && err.code() === "22023" && err.message.includes(want),
      `${want}: got ${err}`,
    );
  }
  // Each form registers on its own class; a session input stands in for the input.
  const ok: (HostTypeSpec | HostCodecTypeSpec)[] = [
    { name, componentId, input, output, typmod: { ...typmod, apply, input: tin } },
    { name, componentId, input, output, typmod: { textIn, out: typmod.out, apply, input: tin } },
    {
      name,
      componentId,
      class: "bytes(2)",
      input,
      output,
      typmod: { ...typmod, apply, sessionInput: stin },
    },
    {
      name,
      componentId,
      class: "int16",
      input: iin,
      output: iout,
      typmod: { ...typmod, apply: intApply, input: itin },
    },
    {
      name,
      componentId,
      class: "int64",
      input: iin,
      output: iout,
      typmod: { ...typmod, apply: intApply, sessionInput: istin },
    },
    { name, componentId, sessionInput: sin, output },
    { name, componentId, class: "int32", sessionInput: isin, output: iout },
    { name, componentId, codec: "timestamp_io" },
    { name, componentId, codec: "timestamptz_io" },
    { name, componentId, codec: "int64_io", typmod: { ...typmod, apply: intApply } },
    { name, componentId, codec: "float64_io", typmod: { ...typmod, apply: Number } },
  ];
  for (const spec of ok) assert.equal(registerError(spec), null, JSON.stringify(spec));
  // The codecs a host may name include the precision codecs, and from 6d time_io (with its stored
  // range) and interval_io (§7 step 6c item 6d).
  const codecs = engineCodecs();
  for (const want of ["timestamp_io", "timestamptz_io", "date_io", "time_io", "interval_io"])
    assert.ok(codecs.includes(want));
});

// probeType is a varbytes type with a typmod whose session typmod input reads the context by its text:
// `zone` reads the time-zone offset (rendered after the text), `random` reads the random source, which
// an input may not (38004), `ignore` reads the random source but drops its error, which still fails
// the read, and `clock` reads the transaction clock.
function probeType(): HostTypeSpec {
  const read = (ctx: HostContext, s: string, n: number): Uint8Array => {
    switch (s) {
      case "zone":
        return enc.encode(`z${ctx.timeZoneOffset(0n)}`);
      case "random":
        ctx.randomFill(new Uint8Array(1));
        return enc.encode("r");
      case "ignore":
        try {
          ctx.randomFill(new Uint8Array(1));
        } catch {
          // dropped
        }
        return enc.encode("x");
      case "clock":
        ctx.transactionTime();
        return enc.encode("c");
    }
    return enc.encode(s.slice(0, n));
  };
  return {
    name: "probe",
    componentId: "test/probe",
    input: (s: string) => enc.encode(s),
    output: (b: Uint8Array) => dec.decode(b),
    typmod: {
      in: (m: bigint[]) => Number(m[0]!),
      out: (n: number) => `(${n})`,
      apply: (b: Uint8Array, n: number) => (b.length > n ? b.slice(0, n) : b),
      sessionInput: read,
    },
  };
}

function text(s: Session, sql: string): string {
  const o = queryOutcome(s, sql);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return render(o.rows[0]![0]!);
}

function codeOf(fn: () => unknown): [string, string] {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return [e.code(), e.message];
    throw e;
  }
  return ["", ""];
}

test("a session typmod input reads the context", () => {
  const b = Environment.builder();
  b.registerType(probeType());
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session();
  s.setTimeZone("+05:00");
  assert.equal(text(s, "SELECT CAST('abcdef'::probe(3) AS text)"), "abc");
  // '+05:00' is POSIX's UTC-5: an offset of -18000 seconds east.
  assert.equal(text(s, "SELECT CAST('zone'::probe(9) AS text)"), "z-18000");
  // A prepared statement whose literal read the zone is read again under the session's new zone.
  const stmt = s.prepareStatement("SELECT CAST('zone'::probe(9) AS text)");
  for (const [zone, want] of [
    ["+05:00", "z-18000"],
    ["-02:00", "z7200"],
    ["UTC", "z0"],
  ] as const) {
    s.setTimeZone(zone);
    const rows: Value[][] = [...s.queryPrepared(stmt, [])];
    assert.equal(render(rows[0]![0]!), want, `prepared under ${zone}`);
  }
  assert.equal(text(s, "SELECT CAST('clock'::probe(9) AS text)"), "c");
  // The random source is not an input's to read, whether or not the input returns the error.
  for (const sql of ["SELECT 'random'::probe(9)", "SELECT 'ignore'::probe(9)"]) {
    const [code, msg] = codeOf(() => s.execute(sql));
    assert.equal(code, "38004", sql);
    assert.ok(msg.includes("the input of host type probe"), msg);
  }
  // A typmod input that reads the session makes the type's input STABLE, as PostgreSQL's one typinput
  // function has one volatility: a cast of runtime text is STABLE with or without a typmod, while a
  // literal whose read consulted nothing stays immutable.
  for (const [sql, state] of [
    ["CREATE TABLE p (id i32 PRIMARY KEY, v probe, t text)", ""],
    ["CREATE INDEX p_cast ON p ((t::probe(3)))", "42P17"],
    ["CREATE INDEX p_lit ON p ((v = 'zone'::probe(9)))", "42P17"],
    ["CREATE INDEX p_plain ON p ((t::probe))", "42P17"],
    ["CREATE INDEX p_fixed ON p ((v = 'abc'::probe(9)))", ""],
  ] as const) {
    assert.equal(codeOf(() => s.execute(sql))[0], state, sql);
  }
});

// A host type naming timestamptz_io renders in the session zone, and that render is STABLE as
// timestamptz_out is: a prepared statement's cached plan renders a constant of it again under the
// session's new zone, as it does a timestamptz constant (the corpus has no prepared statement).
test("a timestamptz_io host type's render is not folded into a cached plan", () => {
  const b = Environment.builder();
  b.registerType({ name: "isotstz", componentId: "test/isotstz", codec: "timestamptz_io" });
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session();
  for (const ty of ["isotstz", "timestamptz"]) {
    const c = `${ty} '2024-07-01 12:00:00+00'`;
    const stmt = s.prepareStatement(
      `SELECT CAST(${c} AS text) || ' ' || ('at ' || ${c}) || ' ' || CAST(ARRAY[${c}] AS text) || ' ' || CAST(ROW(${c}, 1) AS text)`,
    );
    for (const [zone, want] of [
      [
        "UTC",
        '2024-07-01 12:00:00+00 at 2024-07-01 12:00:00+00 {"2024-07-01 12:00:00+00"} ("2024-07-01 12:00:00+00",1)',
      ],
      [
        "-02:00",
        '2024-07-01 14:00:00+02 at 2024-07-01 14:00:00+02 {"2024-07-01 14:00:00+02"} ("2024-07-01 14:00:00+02",1)',
      ],
      [
        "UTC",
        '2024-07-01 12:00:00+00 at 2024-07-01 12:00:00+00 {"2024-07-01 12:00:00+00"} ("2024-07-01 12:00:00+00",1)',
      ],
    ] as const) {
      s.setTimeZone(zone);
      const rows: Value[][] = [...s.queryPrepared(stmt, [])];
      assert.equal(render(rows[0]![0]!), want, `${ty} prepared under ${zone}`);
    }
  }
});
