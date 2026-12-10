// jed's test extension for component order (spec/design/builtin-registration.md D1, §8 item 10;
// host-types.md §11.2): two components, TIERS_EARLY then TIERS_LATE, that overload the same names, so
// the corpus can show how resolution ranks candidates across components — the cheapest candidate of
// all wins, a cost tie goes to the earlier component, and a call with unknown-typed arguments is
// decided by the earliest component that has a candidate. It has no PostgreSQL counterpart. A port
// of impl/go/hostext/tiers.

import type { EnvironmentBuilder } from "../environment.ts";
import type { HostFunctionSpec } from "../extension.ts";
import { textValue } from "../value.ts";

// TIERS_EARLY and TIERS_LATE are the two components, registered in this order.
export const TIERS_EARLY = "jed.example/tiers-early";
export const TIERS_LATE = "jed.example/tiers-late";

// tagged is a function returning tag whatever its arguments, NULL ones included (non-strict), so a
// call shows which overload it resolved to.
function tagged(name: string, argTypes: string[], tag: string): HostFunctionSpec {
  return {
    name,
    argTypes,
    result: "text",
    kernel: () => textValue(tag),
    volatility: "immutable",
    strict: false,
  };
}

// registerTiers adds, in the component TIERS_EARLY:
//
//   - tier_pick(i64), tier_exact(i64), tier_amb(i32), tier_amb(i64), tier_tie(i32, i64) and
//     tier_lr(i32, i64), each → text returning "early <its argument types>" (comma-separated), and
//   - the operator `<~>` (i32, i64) via tier_lr;
//
// then, in the component TIERS_LATE:
//
//   - tier_pick(text), tier_exact(i32), tier_amb(text), tier_tie(i64, i32) and tier_rl(i64, i32),
//     each → text returning "late <its argument types>", and
//   - the operator `<~>` (i64, i32) via tier_rl.
//
// Every function is immutable and non-strict, with cost 1.
export function registerTiers(b: EnvironmentBuilder): EnvironmentBuilder {
  b.component(TIERS_EARLY, (b) => {
    for (const f of [
      tagged("tier_pick", ["i64"], "early i64"),
      tagged("tier_exact", ["i64"], "early i64"),
      tagged("tier_amb", ["i32"], "early i32"),
      tagged("tier_amb", ["i64"], "early i64"),
      tagged("tier_tie", ["i32", "i64"], "early i32,i64"),
      tagged("tier_lr", ["i32", "i64"], "early i32,i64"),
    ]) {
      b.registerFunction(f);
    }
    b.registerOperator({ symbol: "<~>", function: "tier_lr", left: "i32", right: "i64" });
  });
  return b.component(TIERS_LATE, (b) => {
    for (const f of [
      tagged("tier_pick", ["text"], "late text"),
      tagged("tier_exact", ["i32"], "late i32"),
      tagged("tier_amb", ["text"], "late text"),
      tagged("tier_tie", ["i64", "i32"], "late i64,i32"),
      tagged("tier_rl", ["i64", "i32"], "late i64,i32"),
    ]) {
      b.registerFunction(f);
    }
    b.registerOperator({ symbol: "<~>", function: "tier_rl", left: "i64", right: "i32" });
  });
}
