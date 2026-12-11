// The host signature matcher's shortcuts change no outcome (builtin-registration.md §7 step 6c item 4,
// "a bare literal resolves once in the matcher"): an internal invariant the corpus cannot state, since
// only the work done differs. Mirrors impl/go/matcher_shortcuts_test.go.
import assert from "node:assert/strict";
import { test } from "node:test";
import { isDeepStrictEqual } from "node:util";
import type { Expr } from "../src/ast.ts";
import { Environment } from "../src/lib.ts";
import { type AggCtx, Engine, setMatcherShortcutsOff } from "../src/executor.ts";
import { parseExpression } from "../src/parser.ts";
import { Planning } from "../src/plan_params.ts";
import { entryFamilies, type ReservedFuncs, scalarFns, setFns } from "../src/reserved_functions.ts";
import { builtinTier } from "../src/reserved_tier.ts";
import { resolve } from "../src/resolve.ts";
import { ParamTypes, Scope } from "../src/scope.ts";
import { execute } from "../src/tooling.ts";
import { intValue, render, textValue, type Value } from "../src/value.ts";

// The columns of the cross-check's table, by type (Go's crossCheckColumns).
const COLUMNS: [string, string][] = [
  ["c_i16", "i16"],
  ["c_i32", "i32"],
  ["c_i64", "i64"],
  ["c_dec", "decimal"],
  ["c_f32", "f32"],
  ["c_f64", "f64"],
  ["c_bool", "boolean"],
  ["c_text", "text"],
  ["c_bpchar", "char(3)"],
  ["c_bytea", "bytea"],
  ["c_uuid", "uuid"],
  ["c_ts", "timestamp"],
  ["c_tstz", "timestamptz"],
  ["c_date", "date"],
  ["c_time", "time"],
  ["c_iv", "interval"],
  ["c_json", "json"],
  ["c_jsonb", "jsonb"],
  ["c_iarr", "i64[]"],
  ["c_i16arr", "i16[]"],
  ["c_tarr", "text[]"],
  ["c_farr", "f64[]"],
  ["c_mood", "mood"],
  ["c_moodarr", "mood[]"],
  ["c_i4r", "int4range"],
  ["c_tsr", "tsrange"],
  ["c_jp", "jsonpath"],
];

// The argument kinds that are not columns (Go's crossCheckOthers and srfCrossCheckOthers).
const OTHERS = [
  "NULL",
  "$",
  "'1'",
  "'abc'",
  "'2024-01-02'",
  "'{1}'",
  "'[1,5)'",
  "'$.a'",
  `'{"a": 1}'`,
  "2",
  "70000",
  "5000000000",
  "2.5",
  "CAST(NULL AS text)",
  "ARRAY[1, 2]",
  "ARRAY['a']",
  "CAST(NULL AS i64[])",
  "'sad'",
  "true",
  `'[1, "x", null]'`,
  `'{"b": [1, 2], "a": null}'`,
  "'g'",
  "'i'",
  "'(.)'",
  "'$.b[*]'",
  `'{"x": 1}'`,
];

// The bare literal argument kinds a matcher shortcut reads.
const LITERALS = [
  "'1'",
  "'abc'",
  "'2024-01-02'",
  "'{1}'",
  "'{a,b}'",
  "'[1,5)'",
  "'$.a'",
  `'{"a": 1}'`,
  `'[1, "x", null]'`,
  "'sad'",
  "'g'",
  "'(.)'",
  "'epoch'",
  "''",
  "2",
  "0",
  "70000",
  "5000000000",
];

// The literals placed two at a time into a registration's argument tuple.
const PAIR_LITERALS = ["'1'", "'abc'", "'{a}'", `'{"a": 1}'`, "'$.a'", "2", "5000000000"];

const FAM_ARG: Record<string, string> = {
  integer: "c_i64",
  decimal: "c_dec",
  float: "c_f64",
  boolean: "c_bool",
  text: "c_text",
  bpchar: "c_bpchar",
  bytea: "c_bytea",
  uuid: "c_uuid",
  timestamp: "c_ts",
  timestamptz: "c_tstz",
  date: "c_date",
  time: "c_time",
  interval: "c_iv",
  json: "c_json",
  jsonb: "c_jsonb",
  jsonpath: "c_jp",
  anyarray: "c_iarr",
  anycompatiblearray: "c_iarr",
  anyelement: "c_i64",
  anycompatible: "c_i64",
  anyrange: "c_i4r",
  anyenum: "c_mood",
  any: "c_i64",
  "text[]": "c_tarr",
};

// operatorSlotEnv registers three int64-class host types reaching the built-in types through implicit
// casts (tests/host_operator_slot.test.ts).
function operatorSlotEnv(): Environment {
  const b = Environment.builder();
  const input = (text: string): bigint => BigInt(text.startsWith("$") ? text.slice(1) : text);
  const output = (v: bigint): string => `$${v}`;
  for (const name of ["amt", "dual", "twin"]) {
    b.registerType({ name, componentId: `test/${name}`, class: "int64", input, output });
  }
  const casts: [string, string, string][] = [
    ["amt_i64", "amt", "i64"],
    ["dual_i64", "dual", "i64"],
    ["dual_text", "dual", "text"],
    ["twin_i32", "twin", "i32"],
    ["twin_i64", "twin", "i64"],
  ];
  for (const [fn, src, dst] of casts) {
    b.registerFunction({
      name: fn,
      argTypes: [src],
      result: dst,
      kernel: (_ctx, a) => {
        const v = a[0]!;
        const n = v.kind === "host" && v.int !== undefined ? v.int : 0n;
        return dst === "text" ? textValue(n.toString()) : intValue(n);
      },
      volatility: "immutable",
      componentId: `test/${fn}`,
    });
    b.registerCast({ source: src, target: dst, function: fn, context: "implicit" });
  }
  return b.build();
}

function product(kinds: readonly string[], n: number): string[][] {
  let out: string[][] = [[]];
  for (let i = 0; i < n; i++) {
    const next: string[][] = [];
    for (const p of out) for (const k of kinds) next.push([...p, k]);
    out = next;
  }
  return out;
}

const isLiteral = (k: string): boolean => k.startsWith("'") || /^[0-9]+$/.test(k);

// shortcutCalls are the calls of name (registrations fns) the cross-check resolves: those with a bare
// string or integer literal argument — each one- and two-argument combination of the argument kinds
// with a literal among them, and each registration's argument tuple with one or two positions
// replaced by literals, positionally, with the VARIADIC keyword and in named notation.
function shortcutCalls(name: string, fns: ReservedFuncs, kinds: readonly string[]): string[] {
  const combos: string[][] = [];
  for (let n = 1; n <= 2; n++) {
    for (const c of product(kinds, n)) if (c.some(isLiteral)) combos.push(c);
  }
  let paramNames: readonly string[] | null = null;
  for (const id of fns.named.get(name) ?? []) {
    const e = fns.entries[id]!;
    if (e.paramNames !== null) paramNames = e.paramNames;
    const row = entryFamilies(e).map((f) => FAM_ARG[f] ?? "c_text");
    const nd = e.defaults.length;
    for (let p = 0; p < row.length; p++) {
      for (const k of LITERALS) {
        const cp = [...row];
        cp[p] = k;
        combos.push(cp);
        // The call omitting the defaulted trailing arguments.
        if (nd > 0 && p < row.length - nd) combos.push(cp.slice(0, row.length - nd));
      }
      for (let q = p + 1; q < row.length; q++) {
        for (const k of PAIR_LITERALS) {
          for (const l of PAIR_LITERALS) {
            const cp = [...row];
            cp[p] = k;
            cp[q] = l;
            combos.push(cp);
          }
        }
      }
    }
    for (const k of PAIR_LITERALS) combos.push(row.map(() => k));
  }
  const seen = new Set<string>();
  const out: string[] = [];
  const add = (call: string): void => {
    if (!seen.has(call)) {
      seen.add(call);
      out.push(call);
    }
  };
  for (const combo of combos) {
    let param = 0;
    const args = combo.map((a) => (a === "$" ? `$${++param}` : a));
    add(`${name}(${args.join(", ")})`);
    if (args.length === 0) continue;
    const kw = [...args];
    kw[kw.length - 1] = `VARIADIC ${kw[kw.length - 1]}`;
    add(`${name}(${kw.join(", ")})`);
    if (paramNames !== null) {
      // Named notation: every argument named, and the last one named after positional ones.
      const pn = paramNames;
      const named = args.map((a, i) =>
        i < pn.length && pn[i] !== "" ? `${pn[i]} => ${a}` : `extra => ${a}`,
      );
      add(`${name}(${named.join(", ")})`);
      const mixed = [...args];
      mixed[mixed.length - 1] = named[named.length - 1]!;
      add(`${name}(${mixed.join(", ")})`);
    }
  }
  return out;
}

// One resolution of a call, with or without the matcher's shortcuts.
type ShortcutResult = {
  node?: unknown;
  type?: unknown;
  types?: unknown;
  flags?: [boolean, boolean, boolean];
  operatorCost?: number;
  err?: string;
};

function errString(err: unknown): string {
  if (err instanceof Error) {
    const state = (err as { state?: string }).state;
    return state === undefined ? `${err.name}: ${err.message}` : `${state}: ${err.message}`;
  }
  return String(err);
}

// withShortcuts runs f with the matcher's shortcuts on (off false) or off.
function withShortcuts<T>(off: boolean, f: () => T): T {
  const was = setMatcherShortcutsOff(off);
  try {
    return f();
  } finally {
    setMatcherShortcutsOff(was);
  }
}

type SrfInternals = {
  resolveSRF(
    name: string,
    args: Expr[],
    argNames: (string | null)[],
    alias: string | null,
    columnDefs: null,
    parent: Scope | null,
    ctes: [],
    ptypes: ParamTypes,
  ): { table: unknown; srf: unknown };
};

// resolveOnce resolves the call expr over engine's table t (a scalar call) or as a FROM-clause call
// correlated to t's columns (set), with the shortcuts on or off.
function resolveOnce(engine: Engine, set: boolean, expr: Expr, off: boolean): ShortcutResult {
  return withShortcuts(off, () => {
    const planning = Planning.begin();
    try {
      const params = new ParamTypes();
      const scope = Scope.single(engine, engine.table("t")!);
      let node: unknown;
      let type: unknown;
      if (set) {
        const fc = expr as Extract<Expr, { kind: "funcCall" }>;
        const r = (engine as unknown as SrfInternals).resolveSRF(
          fc.name,
          fc.args,
          fc.argNames,
          null,
          null,
          scope,
          [],
          params,
        );
        node = r.srf;
        type = r.table;
      } else {
        const ag: AggCtx = { collecting: false, groupKeys: [], specs: [] };
        const r = resolve(scope, expr, null, ag, params);
        node = r.node;
        type = r.type;
      }
      return {
        node,
        type,
        types: params.types,
        flags: [params.nonimmutable, params.attemptUnsafe, params.uncacheable],
        operatorCost: params.operatorCost,
      };
    } catch (err) {
      return { err: errString(err) };
    } finally {
      planning.end();
    }
  });
}

// shortcutDiff describes how a resolution without the shortcuts (a) and with them (b) differ.
function shortcutDiff(a: ShortcutResult, b: ShortcutResult): string {
  if (a.err !== b.err) return `error ${a.err}, with shortcuts ${b.err}`;
  if (!isDeepStrictEqual(a.type, b.type)) return "type differs";
  if (!isDeepStrictEqual(a.types, b.types)) return "parameter types differ";
  if (!isDeepStrictEqual(a.flags, b.flags)) return `flags ${a.flags}, with shortcuts ${b.flags}`;
  if (a.operatorCost !== b.operatorCost) {
    return `coercion cost ${a.operatorCost}, with shortcuts ${b.operatorCost}`;
  }
  if (!isDeepStrictEqual(a.node, b.node)) return "node differs";
  return "";
}

// runSQL runs sql on engine with the matcher's shortcuts off (or on) and renders its outcome.
function runSQL(engine: Engine, off: boolean, sql: string): string {
  return withShortcuts(off, () => {
    try {
      const o = execute(engine, sql);
      if (o.kind !== "query") return `statement cost=${o.cost}`;
      const rows = o.rows.map((r: Value[]) =>
        r.map((v) => (v.kind === "null" ? "NULL" : render(v))).join("|"),
      );
      return `${o.columnNames} ${o.columnTypes} ${rows.join(";")} cost=${o.cost}`;
    } catch (err) {
      return `error ${errString(err)}`;
    }
  });
}

function matcherShortcutsAgreeIn(
  newEnv: () => Environment,
  hostCols: [string, string][],
): { calls: number; ran: number } {
  const all = [...COLUMNS, ...hostCols];
  const setup = [
    "CREATE TYPE mood AS ENUM ('sad', 'ok')",
    `CREATE TABLE t (id i64 PRIMARY KEY, ${all.map(([c, ty]) => `${c} ${ty}`).join(", ")})`,
    `INSERT INTO t (id, c_i64, c_text, c_json, c_jsonb, c_jp, c_tarr, c_bool) VALUES (1, 2, 'a1b22c', '{"k": [1, 2]}', '{"b": [1, {"c": 2}], "a": "x"}', '$.b[*]', '{a,b}', true)`,
  ];
  const open = (): Engine => {
    const engine = new Engine(newEnv());
    for (const sql of setup) execute(engine, sql);
    return engine;
  };
  const engine = open();
  const offEngine = open();
  const onEngine = open();
  const kinds = [...new Set([...all.map(([c]) => c), ...OTHERS])].sort();
  const tier = builtinTier();
  let calls = 0;
  let ran = 0;
  const mismatches: string[] = [];
  for (const set of [false, true]) {
    const fns = set ? setFns(tier) : scalarFns(tier);
    for (const name of [...fns.named.keys()].sort()) {
      for (const call of shortcutCalls(name, fns, kinds)) {
        let expr: Expr;
        try {
          expr = parseExpression(call);
        } catch {
          continue;
        }
        if (expr.kind !== "funcCall") continue;
        calls++;
        const diff = shortcutDiff(
          resolveOnce(engine, set, expr, true),
          resolveOnce(engine, set, expr, false),
        );
        if (diff !== "") mismatches.push(`${call}: ${diff}`);
        if (!set || call.includes("$")) continue;
        // The call run: its EXPLAIN, rows, column types and cost, lateral to t's one row.
        ran++;
        for (const sql of [
          `SELECT * FROM t, ${call} AS f`,
          `EXPLAIN SELECT * FROM t, ${call} AS f`,
        ]) {
          const a = runSQL(offEngine, true, sql);
          const b = runSQL(onEngine, false, sql);
          if (a !== b) mismatches.push(`${sql}: without ${a}\nwith ${b}`);
        }
      }
    }
  }
  assert.deepEqual(
    mismatches.slice(0, 10),
    [],
    `${mismatches.length} differences over ${calls} resolutions and ${ran} runs`,
  );
  return { calls, ran };
}

// Every call of a reserved scalar or set-returning function with a bare string or integer literal
// argument resolves to the same node, type, parameter types, statement flags, coercion cost and error
// with the shortcuts (resolveMatchedArgs holding the literal unresolved until a candidate takes it) as
// without, in the default environment and with host types reaching the built-in types through
// implicit casts; each constant FROM-clause call's EXPLAIN, rows, column types and cost agree too. It
// flips the module-level shortcut toggle, so it is one test, run serially.
test("the matcher's shortcuts change no outcome", (t) => {
  const a = matcherShortcutsAgreeIn(() => new Environment(), []);
  const b = matcherShortcutsAgreeIn(operatorSlotEnv, [
    ["c_amt", "amt"],
    ["c_dual", "dual"],
    ["c_twin", "twin"],
  ]);
  const calls = a.calls + b.calls;
  const ran = a.ran + b.ran;
  assert(calls > 0 && ran > 0);
  t.diagnostic(`${calls} resolutions and ${ran} runs cross-checked`);
});
