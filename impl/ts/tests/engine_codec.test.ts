// The built-in types as registrations and the type codecs (spec/design/builtin-registration.md §3.6
// items 1–3, D6): what the corpus (types/host_codec_jed.test) cannot express — the binders against
// the shared catalog, the registration's rejections, the public enumeration, and that every
// environment registers the same process-wide entries in the role-first order. Mirrors
// impl/go/engine_codec_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { codecBound, ENGINE_CODECS, engineCodecNamed } from "../src/engine_codec.ts";
import {
  BOOL_HOST,
  DATE_HOST,
  type HostRegistration,
  type HostTypeEntry,
  JSONPATH_HOST,
  preloadedNamed,
  preloadedOfScalar,
  typeSlotEntry,
  UUID_HOST,
} from "../src/host_type.ts";
import { SCALAR_LAYOUTS } from "../src/layout_gen.ts";
import {
  EngineError,
  engineCodecs,
  Environment,
  type EnvironmentBuilder,
  hostIntValue,
} from "../src/lib.ts";
import { scalarTypeFromName } from "../src/types.ts";

function typesOf(b: EnvironmentBuilder): HostTypeEntry[] {
  return (b as unknown as { contents: { hosts: HostRegistration } }).contents.hosts.types;
}

function builtinsOf(env: Environment): readonly HostTypeEntry[] {
  return (env as unknown as { builtins: readonly HostTypeEntry[] }).builtins;
}

// stateOf runs f and returns the SQLSTATE it throws, "" when it does not.
function stateOf(f: () => unknown): string {
  try {
    f();
    return "";
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
}

// Every codec row is bound, and every built-in type's entry takes its codec's code.
test("every engine codec is bound and every built-in names its own", () => {
  for (const c of ENGINE_CODECS) {
    assert.ok(codecBound(c), `codec ${c.row.name} has no binder`);
    // The row's session_input is a zone input: the codec reads the session's time zone.
    assert.equal(
      c.row.sessionInput,
      c.zoneInput !== null,
      `codec ${c.row.name}: session_input vs zone input bound`,
    );
  }
  for (const row of SCALAR_LAYOUTS) {
    const codecs = ENGINE_CODECS.filter((c) => c.row.builtin === row.id);
    assert.equal(codecs.length, 1, `built-in type ${row.id} names one codec`);
    const c = codecs[0]!;
    assert.equal(c.row.class, row.class, `codec ${c.row.name}'s class differs from ${row.id}'s`);
    assert.equal(c.row.param, row.param, `codec ${c.row.name}'s width differs from ${row.id}'s`);
    // A built-in with no scalar member (uuid, bytea) is found by name (builtin-registration.md §3.6
    // item 5).
    const st = scalarTypeFromName(row.id);
    const e = st !== undefined ? preloadedOfScalar(st) : preloadedNamed(row.id);
    assert.ok(e !== null, `${row.id} has no entry`);
    assert.ok(e.preloaded() && e.name === row.id, `${row.id}'s entry is not its own`);
    assert.equal(e.componentId, "", `${row.id}'s component is the reserved empty one`);
    // A non-role type's catalog slot is the type alone (builtin-registration.md §7 step 6c item 6b).
    assert.equal(typeSlotEntry(row.id), row.role ? null : e);
    assert.equal(e.typmodPacking, c.typmod, `${row.id}'s typmod packing is its codec's`);
  }
  assert.equal(engineCodecNamed("nope_io"), null);
});

// engineCodecs lists exactly the codecs a host may name, in catalog order.
test("engineCodecs lists the codecs offered to a host", () => {
  assert.deepEqual(engineCodecs(), [
    "int16_io",
    "int32_io",
    "int64_io",
    "bool_io",
    "decimal_io",
    "bytea_io",
    "uuid_io",
    "timestamp_io",
    "timestamptz_io",
    "interval_io",
    "float32_io",
    "float64_io",
    "date_io",
    "time_io",
    "jsonb_io",
  ]);
  const list = engineCodecs();
  list[0] = "mutated";
  assert.equal(engineCodecs()[0], "int16_io");
});

// registerBuiltins registers the role types first, then the others, each in scalars.toml order, and
// every builder (and every Environment it builds) holds the same process-wide entries.
test("built-in types register role first, as process-wide entries", () => {
  const b1 = Environment.builder();
  const b2 = Environment.builder();
  const t1 = typesOf(b1);
  const t2 = typesOf(b2);
  assert.equal(t1.length, SCALAR_LAYOUTS.length);
  for (let i = 0; i < t1.length; i++) {
    assert.equal(t1[i], t2[i], `built-in ${t1[i]!.name} is not one process-wide entry`);
  }
  assert.deepEqual(
    t1.map((e) => e.name),
    [
      "i16",
      "i32",
      "i64",
      "boolean",
      "text",
      "bpchar",
      "decimal",
      "f32",
      "f64",
      "bytea",
      "uuid",
      "timestamp",
      "timestamptz",
      "interval",
      "date",
      "time",
      "json",
      "jsonb",
      "jsonpath",
    ],
  );
  assert.equal(t1[3], BOOL_HOST);
  assert.equal(t1[10], UUID_HOST);
  assert.equal(t1[18], JSONPATH_HOST);
  const env = b1.build();
  // The built-ins stay out of the host registry: an environment of built-ins only keeps the fast path.
  assert.equal(env.hostFunctions(), null);
  assert.deepEqual(builtinsOf(env), t1);
  for (let i = 0; i < t1.length; i++) assert.equal(builtinsOf(env)[i], t1[i]);
  const again = env.toBuilder();
  assert.deepEqual(typesOf(again), t1);
  for (let i = 0; i < t1.length; i++) assert.equal(typesOf(again)[i], t1[i]);
  const built = again.build();
  for (let i = 0; i < t1.length; i++) assert.equal(builtinsOf(built)[i], t1[i]);
  // An Environment made without a builder carries the same entries.
  const plain = new Environment();
  for (let i = 0; i < t1.length; i++) assert.equal(builtinsOf(plain)[i], t1[i]);
  for (let i = 0; i < t1.length; i++) assert.equal(typesOf(plain.toBuilder())[i], t1[i]);
});

// A host type naming a codec: an unknown one is 42883, one not offered 0A000; a built-in's name is
// 42710 and the reserved component 22023 for a host; a GiST opclass on a built-in is 42501.
test("host codec type registration", () => {
  const b = Environment.builder();
  const union = (a: Uint8Array): Uint8Array => a;
  const consistent = (): boolean => true;
  for (const [name, componentId, codec, want] of [
    ["nodate", "test/x", "nope_io", "42883"],
    ["mytext", "test/x", "text_io", "0A000"],
    ["myjson", "test/x", "json_io", "0A000"],
    ["date", "test/x", "date_io", "42710"],
    ["jsonb", "test/x", "bytea_io", "42710"],
    ["isodate", "", "date_io", "22023"],
  ] as const) {
    assert.equal(
      stateOf(() => b.registerType({ name, componentId, codec })),
      want,
      `registerType(${name}, ${codec})`,
    );
  }
  assert.equal(
    stateOf(() => b.registerGistOpclass("uuid", { name: "u", union, consistent })),
    "42501",
  );
  b.registerType({ name: "isodate", componentId: "test/x", codec: "date_io" });
  const e = typesOf(b).find((t) => t.name === "isodate")!;
  assert.equal(e.cls, "int32");
  assert.equal(e.preloaded(), false);
  assert.equal(e.componentId, "test/x");
  assert.equal(e.intOutput!(e.intInput!("2024-02-29")), "2024-02-29");
  assert.equal(e.intInput, DATE_HOST.intInput);
  const v = hostIntValue("isodate", 0n);
  assert.equal(v.kind === "host" ? v.int : undefined, 0n);
  b.registerType({ name: "rawbytes", componentId: "test/x", codec: "bytea_io" });
  const r = typesOf(b).find((t) => t.name === "rawbytes")!;
  assert.equal(r.cls, "varbytes");
  assert.equal(r.output!(r.input!("abc")), "\\x616263");
  // The built-in-only fast path ends with the first host type.
  assert.notEqual(b.build().hostFunctions(), null);
});
