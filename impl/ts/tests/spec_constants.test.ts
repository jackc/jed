// Cross-check: the hand-written type and error constants in the TS core must match the
// canonical spec data tables (CLAUDE.md §5). If the spec changes and the core doesn't
// (or vice versa), this fails.

import assert from "node:assert/strict";
import { test } from "node:test";
import { sqlStateCode } from "../src/errors.ts";
import { ERRORS } from "../src/sqlstate.ts";
import {
  ALL_SCALAR_TYPES,
  type ScalarType,
  btreeOpclass,
  canonicalName,
  isFixedWidth,
  maxOf,
  minOf,
  rank,
  scalarTypeFromName,
  typeCanonicalName,
  widthBytes,
} from "../src/types.ts";
import { hostColType } from "../src/catalog.ts";
import { canonicalBtreeOpclass } from "../src/executor.ts";
import { builtinTypeNamed, preloadedNamed, UUID_HOST } from "../src/host_type.ts";
import { MAX_INT_DIGITS, MAX_PRECISION, MAX_SCALE } from "../src/decimal.ts";
import { builtinTier } from "../src/reserved_tier.ts";
import { ENGINE_KERNEL_BINDERS, rowKernelAt } from "../src/engine_kernel.ts";
import { aggregateEntries } from "../src/reserved_aggregates.ts";
import type { ResolvedType } from "../src/executor.ts";
import { HOOK_NONE } from "../src/resolver_hooks.ts";
import { sigResolved } from "../src/host_resolve.ts";
import { rangeByName } from "../src/range.ts";
import { COSTS } from "../src/costs.ts";
import { classBodyWidth, classKeyWidth, isClass, scalarLayout } from "../src/layout.ts";
import { RULE_CLASS, RULE_CUSTOM, RULE_NONE } from "../src/layout_gen.ts";
import { readTomlTables, specPath } from "./tomlmini.ts";
import { slotMembers } from "./util.ts";

// Every scalar's default B-tree operator class (btree_opclass, spec/design/upsert.md §2) matches
// btreeOpclass; a type without the field has no class.
test("btree operator classes match spec/types/scalars.toml", () => {
  for (const row of readTomlTables(specPath("types/scalars.toml"), "type")) {
    const id = row.str("id");
    const want = row.has("btree_opclass") ? row.str("btree_opclass") : null;
    const st = scalarTypeFromName(id);
    if (st === undefined) {
      // A built-in with no scalar member (builtin-registration.md §3.6 item 5): its column's class,
      // named for the type, which an inference decoration names; none for a type with no equality
      // (json).
      const e = preloadedNamed(id);
      assert.notEqual(e, null, `unknown type id ${id}`);
      assert.equal(e!.comparable ? `${e!.name}_ops` : null, want, `${id}: btree_opclass`);
      if (want !== null) {
        assert.equal(canonicalBtreeOpclass(want), want, `${id}: canonical btree_opclass`);
      }
      continue;
    }
    assert.equal(btreeOpclass(st), want, `${id}: btree_opclass`);
  }
});

test("scalar types match spec/types/scalars.toml", () => {
  const rows = readTomlTables(specPath("types/scalars.toml"), "type");

  // The storable scalar types are exactly the three integers; each maps to a ScalarType
  // with matching width/range/rank (CLAUDE.md §5 cross-check).
  const integers = rows.filter((r) => r.str("family") === "integer");
  assert.equal(integers.length, 3, "expected 3 storable integer scalar types");
  for (const row of integers) {
    const id = row.str("id");
    const st = scalarTypeFromName(id);
    assert.notEqual(st, undefined, `unknown type id ${id}`);
    const t = st as ScalarType;
    assert.equal(canonicalName(t), id, `${id}: canonical name`);
    assert.ok(row.bool("storable"), `${id}: should be storable`);
    assert.equal(BigInt(widthBytes(t) * 8), row.big("bits"), `${id}: bits`);
    assert.equal(minOf(t), row.big("min"), `${id}: min`);
    assert.equal(maxOf(t), row.big("max"), `${id}: max`);
    assert.equal(rank(t), row.num("rank"), `${id}: rank`);
    for (const alias of row.strs("aliases")) {
      assert.equal(scalarTypeFromName(alias), t, `alias ${alias} should resolve to ${id}`);
    }
  }

  // boolean is a storable non-integer scalar (storable = true): it resolves to a column
  // ScalarType, canonical-names to "boolean", and its aliases resolve. It has no integer
  // fields (bits/min/max/rank), so those accessors are not exercised here.
  const boolean = rows.find((r) => r.str("id") === "boolean");
  assert.notEqual(boolean, undefined, "boolean type present");
  assert.equal(boolean!.str("family"), "boolean", "boolean family");
  assert.ok(boolean!.bool("storable"), "boolean is storable this slice");
  const boolTy = scalarTypeFromName("boolean");
  assert.notEqual(boolTy, undefined, "boolean resolves to a ScalarType");
  assert.equal(canonicalName(boolTy as ScalarType), "boolean", "boolean canonical name");
  for (const alias of boolean!.strs("aliases")) {
    assert.equal(scalarTypeFromName(alias), boolTy, `alias ${alias} should resolve to boolean`);
  }

  // text: storable; its aliases resolve. decimal: storable, the decimal family; aliases
  // resolve; caps match the decimal module's constants (a cross-core contract, decimal.md §2).
  const text = rows.find((r) => r.str("id") === "text");
  assert.equal(text!.bool("storable"), true, "text storable");
  assert.equal(scalarTypeFromName("text"), "text");

  const decimal = rows.find((r) => r.str("id") === "decimal");
  assert.notEqual(decimal, undefined, "decimal type present");
  assert.equal(decimal!.str("family"), "decimal", "decimal family");
  assert.equal(decimal!.bool("storable"), true, "decimal storable");
  for (const name of ["decimal", "numeric", "dec"]) {
    assert.equal(scalarTypeFromName(name), "decimal", `${name} resolves to decimal`);
  }
  assert.equal(
    decimal!.big("max_precision"),
    BigInt(MAX_PRECISION),
    "max_precision matches module",
  );
  assert.equal(decimal!.big("max_scale"), BigInt(MAX_SCALE), "max_scale matches module");
  assert.equal(
    decimal!.big("max_int_digits"),
    BigInt(MAX_INT_DIGITS),
    "max_int_digits matches module",
  );

  // uuid: storable, the uuid family, fixed-width (the first non-integer with a width_bytes).
  // Its on-disk width (16) is a cross-core contract, so cross-check it against the spec.
  const uuid = rows.find((r) => r.str("id") === "uuid");
  assert.notEqual(uuid, undefined, "uuid type present");
  assert.equal(uuid!.str("family"), "uuid", "uuid family");
  assert.equal(uuid!.bool("storable"), true, "uuid storable");
  // uuid has no scalar member (builtin-registration.md §3.6 item 5): the name resolves to its entry,
  // which stores in bytes(16) through the class carrier.
  assert.equal(scalarTypeFromName("uuid"), undefined, "uuid names no scalar member");
  const bt = builtinTypeNamed("uuid");
  assert.ok(bt !== undefined && bt.kind === "host" && bt.entry === UUID_HOST, "uuid resolves");
  assert.equal(typeCanonicalName(bt), "uuid", "uuid canonical name");
  const ct = hostColType(UUID_HOST);
  assert.ok(
    ct.kind === "scalar" &&
      ct.scalar === "bytes" &&
      ct.hostWidth === 16 &&
      widthBytes(ct.scalar) === 16,
    "uuid stores as bytes(16)",
  );
});

test("error codes are registered in spec/errors/registry.toml", () => {
  // The generated SqlState union + code mapping (codegen middle path, CLAUDE.md §5) must match
  // the canonical registry. The drift gate (`mise run verify`) pins the generated file; this test
  // additionally walks the compiled-in ERRORS table against registry.toml row-for-row.
  const rows = readTomlTables(specPath("errors/registry.toml"), "error");
  assert.equal(rows.length, ERRORS.length, "error count");
  for (const [i, row] of rows.entries()) {
    const d = ERRORS[i];
    assert.equal(d.code, row.str("code"), "code");
    assert.equal(d.name, row.str("name"), `name for ${d.code}`);
    assert.equal(d.class, row.str("class"), `class for ${d.code}`);
  }
  // Spot-check that the union's code mapping agrees with the data.
  assert.equal(sqlStateCode("numeric_value_out_of_range"), "22003");
  assert.equal(sqlStateCode("division_by_zero"), "22012");
});

test("operators match spec/functions/catalog.toml", () => {
  // The generated operator descriptor table (codegen middle path, CLAUDE.md §5) must
  // match the canonical catalog field-for-field.
  const rows = readTomlTables(specPath("functions/catalog.toml"), "operator");
  assert.equal(rows.length, builtinTier().operators.length, "operator count");
  // Operators are overloaded across operand families (one row per (name, arg_families) —
  // e.g. `eq` for integer and for text), so match on the full signature, not the name: the kind (a
  // function row may share an operator row's internal name, div) and a row's exact argument types
  // (arg_types) too.
  for (const row of rows) {
    const name = row.str("name");
    const fams = row.strs("arg_families");
    const fn = row.str("kind") === "function";
    const types = row.strs("arg_types").join(",");
    const desc = builtinTier().operators.find(
      (d) =>
        d.name === name &&
        (d.kind === "function") === fn &&
        [...d.argFamilies].join(",") === fams.join(",") &&
        [...(d.argTypes ?? [])].join(",") === types,
    );
    assert.notEqual(desc, undefined, `generated table missing operator ${name} ${fams.join(",")}`);
    const d = desc!;
    assert.equal(d.kind, row.str("kind"), `${name}: kind`);
    assert.equal(d.arity, row.num("arity"), `${name}: arity`);
    assert.equal(d.argResolution, row.str("arg_resolution"), `${name}: arg_resolution`);
    assert.equal(d.result, row.str("result"), `${name}: result`);
    assert.equal(d.null, row.str("null"), `${name}: null`);
    assert.equal(
      d.precedence,
      row.has("precedence") ? row.num("precedence") : 0,
      `${name}: precedence`,
    );
    assert.deepEqual([...d.argFamilies], row.strs("arg_families"), `${name}: argFamilies`);
    assert.deepEqual([...d.errors], row.strs("errors"), `${name}: errors`);
    // Optional named/default-argument metadata (functions.md §11); absent ⇒ empty array.
    assert.deepEqual([...d.argNames], row.strs("arg_names"), `${name}: argNames`);
    assert.deepEqual([...d.argDefaults], row.strs("arg_defaults"), `${name}: argDefaults`);
    if (row.has("symbol")) {
      assert.equal(d.symbol, row.str("symbol"), `${name}: symbol`);
    } else {
      assert.equal(d.symbol, undefined, `${name}: symbol absent`);
    }
  }
});

test("aggregates match spec/functions/catalog.toml", () => {
  // The generated aggregate descriptor table must match the canonical catalog's [[aggregate]]
  // rows field-for-field (codegen middle path, CLAUDE.md §5). Aggregates are overloaded across
  // operand families (one row per (name, arg_families)), like operators.
  const rows = readTomlTables(specPath("functions/catalog.toml"), "aggregate");
  assert.equal(rows.length, builtinTier().aggregates.length, "aggregate count");
  for (const row of rows) {
    const name = row.str("name");
    const fams = row.strs("arg_families");
    const desc = builtinTier().aggregates.find(
      (d) => d.name === name && [...d.argFamilies].join(",") === fams.join(","),
    );
    assert.notEqual(desc, undefined, `generated table missing aggregate ${name} ${fams.join(",")}`);
    const d = desc!;
    assert.equal(row.str("kind"), "aggregate", `${name}: kind`);
    assert.equal(d.surface, row.str("surface"), `${name}: surface`);
    assert.equal(d.arg, row.str("arg"), `${name}: arg`);
    assert.equal(d.result, row.str("result"), `${name}: result`);
    assert.equal(d.null, row.str("null"), `${name}: null`);
    assert.deepEqual([...d.errors], row.strs("errors"), `${name}: errors`);
  }
});

test("set-returning functions match spec/functions/catalog.toml", () => {
  // The generated set-returning descriptor table must match the canonical catalog's
  // [[set_returning]] rows field-for-field (codegen middle path, CLAUDE.md §5). SRFs are
  // overloaded across ARITY and argument family (one row per (name, arity, arg_families)) — functions.md §10.
  const rows = readTomlTables(specPath("functions/catalog.toml"), "set_returning");
  assert.equal(rows.length, builtinTier().setReturning.length, "set_returning count");
  for (const row of rows) {
    const name = row.str("name");
    const arity = Number(row.big("arity"));
    const fams = row.strs("arg_families").join(",");
    // Overloaded across arity and argument family (the integer and numeric generate_series).
    const desc = builtinTier().setReturning.find(
      (d) => d.name === name && d.arity === arity && d.argFamilies.join(",") === fams,
    );
    assert.notEqual(
      desc,
      undefined,
      `generated table missing set_returning ${name}/arity-${arity}`,
    );
    const d = desc!;
    assert.equal(row.str("kind"), "set_returning", `${name}: kind`);
    assert.equal(d.surface, row.str("surface"), `${name}: surface`);
    assert.deepEqual([...d.argFamilies], row.strs("arg_families"), `${name}: arg_families`);
    assert.equal(d.argResolution, row.str("arg_resolution"), `${name}: arg_resolution`);
    assert.equal(d.result, row.str("result"), `${name}: result`);
    assert.equal(d.column, row.str("column"), `${name}: column`);
    assert.equal(d.columnSource, row.str("column_source"), `${name}: column_source`);
    assert.equal(d.null, row.str("null"), `${name}: null`);
    assert.deepEqual([...d.errors], row.strs("errors"), `${name}: errors`);
  }
});

test("cost schedule matches spec/cost/schedule.toml", () => {
  // The generated cost schedule (codegen middle path, CLAUDE.md §5/§13) must match the
  // canonical schedule.toml weight-for-weight. Cost is a cross-core contract (§8): every
  // core reads these weights.
  const rows = readTomlTables(specPath("cost/schedule.toml"), "unit");
  // The weight() switch below forces this cross-check to be updated whenever a unit is added
  // (a new unit with no COSTS field throws), so we don't pin an exact count here.
  const weight = (id: string): bigint => {
    switch (id) {
      case "storage_row_read":
        return COSTS.storageRowRead;
      case "statistics_value":
        return COSTS.statisticsValue;
      case "page_read":
        return COSTS.pageRead;
      case "constraint_check":
        return COSTS.constraintCheck;
      case "value_compress":
        return COSTS.valueCompress;
      case "value_decompress":
        return COSTS.valueDecompress;
      case "scalar_byte":
        return COSTS.scalarByte;
      case "decimal_transcend":
        return COSTS.decimalTranscend;
      case "jsonpath_compile":
        return COSTS.jsonpathCompile;
      case "jsonpath_step":
        return COSTS.jsonpathStep;
      case "decimal_work":
        return COSTS.decimalWork;
      case "row_produced":
        return COSTS.rowProduced;
      case "operator_eval":
        return COSTS.operatorEval;
      case "hash_build":
        return COSTS.hashBuild;
      case "hash_probe":
        return COSTS.hashProbe;
      case "nested_pair":
        return COSTS.nestedPair;
      case "aggregate_accumulate":
        return COSTS.aggregateAccumulate;
      case "generated_row":
        return COSTS.generatedRow;
      case "cte_scan_row":
        return COSTS.cteScanRow;
      case "sequence_advance":
        return COSTS.sequenceAdvance;
      case "gin_entry":
        return COSTS.ginEntry;
      case "gist_descent":
        return COSTS.gistDescent;
      case "collate":
        return COSTS.collate;
      case "timezone":
        return COSTS.timezone;
      case "regex_compile":
        return COSTS.regexCompile;
      case "regex_step":
        return COSTS.regexStep;
      case "window_result":
        return COSTS.windowResult;
      case "window_frame_step":
        return COSTS.windowFrameStep;
      case "varlen_compare":
        return COSTS.varlenCompare;
      case "sort_key":
        return COSTS.sortKey;
      case "hash_key":
        return COSTS.hashKey;
      case "row_write":
        return COSTS.rowWrite;
      case "value_block":
        return COSTS.valueBlock;
      case "order_work":
        return COSTS.orderWork;
      case "state_entry":
        return COSTS.stateEntry;
      case "index_fetch":
        return COSTS.indexFetch;
      case "index_cover":
        return COSTS.indexCover;
      default:
        throw new Error(`cost unit ${id} has no COSTS field — update this cross-check`);
    }
  };
  for (const row of rows) {
    const id = row.str("id");
    assert.equal(weight(id), row.big("weight"), `${id}: weight`);
  }
});

test("function registry covers the catalog (extensibility.md §5)", () => {
  // Resolution is data-driven over the generated tables, but the result-code interpreter in the
  // executor (scalarResultType) and the kernel bindings stay hand-written. A catalog row with a result
  // code no interpreter handles must fail here, not silently at some query's resolve. (The eval
  // kernel is reached by the function name / the plan; the cross-core Rust + Go cross-check tests
  // additionally pin their per-core kernel-id maps.)
  // A scalar function's result code is "promoted" or a literal scalar-type id; a polymorphic array
  // function's (array-functions.md §2) is the reserved "anyarray"/"anyelement", a concrete array
  // `<scalar>[]` (array_positions → "i32[]", §8), or a scalar id.
  for (const o of builtinTier().operators) {
    if (o.kind !== "function") continue;
    // A range CONSTRUCTOR (range-functions.md §2): no scalar kernel id — the kernel is evalRangeCtor,
    // reached from the resolver. Its result is a concrete range id (e.g. "i32range").
    if (rangeByName(o.name) !== undefined) {
      assert.ok(
        rangeByName(o.result) !== undefined,
        `range constructor ${o.name} has non-range result code ${o.result}`,
      );
      continue;
    }
    // range_merge is the SET range function (range-functions.md §4): result `anyrange`, its kernel
    // binding a "rangeSetOp" node, evaluated by evalRangeSetOp, so it skips the accessor result
    // check.
    if (o.name === "range_merge") {
      assert.equal(o.result, "anyrange", "range_merge result code");
      continue;
    }
    // An enum support function (enum.md §6): its kernels (enum_first_label, …) bind the "enumFunc"
    // node at the bound enum.
    if (o.name === "enum_first" || o.name === "enum_last" || o.name === "enum_range") {
      assert.ok(
        o.result === "anyenum" || o.result === "anyarray",
        `enum function ${o.name} has unhandled result code ${o.result}`,
      );
      continue;
    }
    const concreteArray =
      o.result.endsWith("[]") && builtinTypeNamed(o.result.slice(0, -2)) !== undefined;
    const ok =
      o.result === "promoted" ||
      o.result === "anyarray" ||
      o.result === "anycompatiblearray" ||
      o.result === "anyelement" ||
      concreteArray ||
      builtinTypeNamed(o.result) !== undefined;
    assert.ok(ok, `function ${o.name} has unhandled result code ${o.result}`);
    // Every tuple of the row's member types binds an engine kernel (kernels.toml builtin,
    // builtin-registration.md §7 step 6c item 1), unless a resolver hook types the row's name.
    if (builtinTier().scalarHook(o.name) !== HOOK_NONE) continue;
    let tuples: ResolvedType[][] = [[]];
    for (const fam of o.argFamilies) {
      tuples = tuples.flatMap((tu) => slotMembers(fam).map((st) => [...tu, sigResolved(st)]));
    }
    for (const tu of tuples) {
      const rk = rowKernelAt(builtinTier(), o, tu);
      assert.ok(
        rk !== null && ENGINE_KERNEL_BINDERS.has(rk.kernel.name),
        `function ${o.name}(${o.argFamilies.join(", ")}) has no engine kernel at ${tu.map((t) => JSON.stringify(t)).join(", ")}`,
      );
    }
  }
  const AGG_RESULT_CODES = new Set([
    "i64",
    "decimal",
    "sum_widen",
    "same_as_input",
    // json[b]_agg / json[b]_agg_strict (B4) — their aggregate kernels' plan is jsonAgg.
    "jsonb",
    "json",
    // bool_and (aggregates.md §23).
    "boolean",
    // array_agg (aggregates.md §23).
    "array_of_input",
    // string_agg (aggregates.md §23).
    "text",
    "bytea",
    // The float statistical aggregates (aggregates.md §23).
    "f64",
  ]);
  for (const a of builtinTier().aggregates) {
    assert.ok(
      AGG_RESULT_CODES.has(a.result),
      `aggregate ${a.name} has unhandled result code ${a.result}`,
    );
    // Every row registers as a reserved aggregate (reserved_aggregates.ts) of its arity.
    assert.ok(
      aggregateEntries(builtinTier(), a.surface.toLowerCase(), a.argFamilies.length).length > 0,
      `aggregate ${a.surface}(${a.argFamilies.join(", ")}) has no reserved registration`,
    );
  }
});

test("isFixedWidth partitions the widthBytes domain", () => {
  // The index tail-slot skip (executor.ts indexBoundRows) advances over each trailing key
  // component by widthBytes, which THROWS on the variable-width scalars. detectScanBound must
  // therefore exclude a variable-width tail column from the index-bound pushdown — it gates on
  // isFixedWidth. So isFixedWidth MUST be true exactly when widthBytes does not throw; this pins
  // the two partitions together so a newly-added type cannot drift them apart (the latent gap this
  // guards against — a throw on a multi-column index with a text/decimal/bytea trailing key column
  // under an equality on the leading column). interval's 16-byte span key is constant-width
  // (layout-classes.md §3), so it skips like the others.
  for (const t of ALL_SCALAR_TYPES) {
    let widthOk = true;
    try {
      widthBytes(t);
    } catch {
      widthOk = false;
    }
    assert.equal(isFixedWidth(t), widthOk, `${t}: isFixedWidth must match the widthBytes domain`);
  }
  // The concrete partition, spelled out so the intent is legible and all 11 types are accounted
  // for (3 variable-width + 8 fixed-width).
  for (const t of ["text", "decimal", "varbytes"] as const) {
    assert.equal(isFixedWidth(t), false, `${t} is variable-width`);
  }
  for (const t of [
    "i16",
    "i32",
    "i64",
    "boolean",
    "bytes",
    "f32",
    "f64",
    "intervalcarrier",
  ] as const) {
    assert.equal(isFixedWidth(t), true, `${t} is fixed-width`);
  }
});

// Every built-in scalar's layout row matches scalars.toml (spec/design/layout-classes.md §3): each
// type has exactly one row, its class and rules are the spec's, and a type's encoding.width_bytes is
// its class's constant body and key width — the widths the value codec, the leaf slot and the key
// slot read from the class. Mirrors Go TestLayoutClassesMatchSpec.
test("layout classes match spec/types/scalars.toml", () => {
  const seen = new Set<ScalarType>();
  for (const row of readTomlTables(specPath("types/scalars.toml"), "type")) {
    const id = row.str("id");
    const st = scalarTypeFromName(id);
    if (st === undefined) {
      // A built-in with no scalar member (builtin-registration.md §3.6 item 5): its entry records
      // its class.
      const e = preloadedNamed(id);
      assert.notEqual(e, null, `unknown type id ${id}`);
      const cls = e!.cls === "bytes" ? `bytes(${e!.width})` : e!.cls;
      assert.equal(cls, row.str("class"), `${id}: class`);
      continue;
    }
    const t = st;
    seen.add(t);
    const lr = scalarLayout(t);
    assert.ok(lr !== undefined && lr.id === id, `${id}: no layout row`);
    const cls = lr.param !== 0 ? `${lr.class}(${lr.param})` : lr.class;
    assert.equal(cls, row.str("class"), `${id}: class`);
    const rule = (key: string): number => {
      if (!row.has(key)) return RULE_CLASS;
      const v = row.str(key);
      if (v === "custom") return RULE_CUSTOM;
      if (v === "none") return RULE_NONE;
      throw new Error(`${id} ${key}: unknown rule ${v}`);
    };
    assert.equal(lr.equality, rule("equality"), `${id}: equality rule`);
    assert.equal(lr.order, rule("order"), `${id}: order rule`);
    assert.equal(lr.key, rule("key"), `${id}: key rule`);
    if (row.has("encoding.width_bytes")) {
      const w = row.num("encoding.width_bytes");
      assert.equal(classBodyWidth(t), w, `${id}: class body width vs width_bytes`);
      assert.equal(classKeyWidth(t), w, `${id}: class key width vs width_bytes`);
    } else if (!isClass(t, "interval")) {
      // interval's body is 16 bytes but scalars.toml gives it no width_bytes (its body is
      // multi-field; encoding.md §2.10).
      assert.equal(classBodyWidth(t), 0, `${id}: class body width but no width_bytes`);
    }
  }
  for (const t of ALL_SCALAR_TYPES) {
    assert.ok(seen.has(t), `${t}: in the core but not scalars.toml`);
  }
});
