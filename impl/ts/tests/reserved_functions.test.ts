// The reserved component's scalar function registrations (reserved_functions.ts,
// builtin-registration.md §7 step 6c item 3): what the corpus cannot express — that the generated
// registrations cover every function row an engine kernel implements, each at its row's kernel and
// facts. Mirrors impl/go/reserved_functions_test.go.
import assert from "node:assert/strict";
import { test } from "node:test";
import { rowKernelAt } from "../src/engine_kernel.ts";
import { type ResolvedType, resolvedTypeEqual, scalarResultType } from "../src/executor.ts";
import { preloadedNamed } from "../src/host_type.ts";
import { familyMembers } from "../src/host_signature.ts";
import {
  entryAdmitsExactly,
  functionEntries,
  reservedResult,
  scalarRegistrations,
} from "../src/reserved_functions.ts";
import { builtinTier } from "../src/reserved_tier.ts";
import { sigResolved } from "../src/host_resolve.ts";
import { resolvedTypeOf, rtName } from "../src/scope.ts";

// Every argument type tuple of every function row an engine kernel implements is admitted by exactly
// one registration of the row's name and arity, which names the row's kernel at that tuple and has
// the row's facts; and every registration is in the reserved component and names a kernel.
test("the reserved function registrations cover every kernel-implemented function row", () => {
  const tier = builtinTier();
  const entries = scalarRegistrations(tier);
  assert.ok(entries.length > 0, "no reserved function registrations");
  for (const e of entries) {
    assert.ok(e.component === "" && e.ekernel !== null, `reserved function ${e.name}`);
  }
  rowKernelAt(tier, tier.operators[0]!, []); // attaches the tier's row kernels
  let tuples = 0;
  for (const o of tier.operators) {
    if (o.kind !== "function" || (tier.rowKernels!.get(o)?.length ?? 0) === 0) continue;
    let rowTuples: ResolvedType[][] = [[]];
    for (const fam of o.argFamilies) {
      rowTuples = rowTuples.flatMap((tu) =>
        familyMembers(fam).map((st) => [...tu, sigResolved(st)]),
      );
    }
    for (const tys of rowTuples) {
      tuples++;
      const at = `${o.name} at ${tys.map((t) => JSON.stringify(t)).join(", ")}`;
      const rk = rowKernelAt(tier, o, tys);
      const found = functionEntries(tier, o.name)
        .map((id) => entries[id]!)
        .filter((e) => entryAdmitsExactly(e, tys));
      assert.equal(found.length, 1, `${at}: ${found.length} reserved registrations admit it`);
      const e = found[0]!;
      assert.equal(e.ekernel, rk?.kernel, `${at}: the registration names another kernel`);
      assert.equal(e.volatility, o.volatility, `${at}: volatility`);
      assert.equal(e.strict, o.null === "propagates", `${at}: strictness`);
      const rule = e.rule;
      if (rule !== null && rule.kind === "fixed" && rule.fixed.ctype !== null) {
        // A fixed container result (string_to_array → text[]) is the row's.
        assert.equal(rtName(rule.fixed.ctype), o.result, `${at}: result`);
        continue;
      }
      // A scalarless built-in result (uuid, bytea: builtin-registration.md §3.6 item 5) is its entry.
      const be = preloadedNamed(o.result);
      const want: ResolvedType =
        be !== null ? { kind: "host", t: be } : resolvedTypeOf(scalarResultType(o.result, tys));
      assert.ok(resolvedTypeEqual(reservedResult(e, tys), want), `${at}: result`);
    }
  }
  assert.ok(tuples > 0, "no function row tuples checked");
});
