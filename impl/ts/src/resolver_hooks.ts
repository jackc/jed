// Resolver hooks (builtin-registration.md §3.1 item 7, §7 step 6b): the engine kernels that type a
// built-in call the signature language does not yet state. kernels.toml's [[resolver_hook]] table
// (RESOLVER_HOOK_ROWS, generated) names each hook and the reserved component's function names it is
// registered with; registerResolverHooks registers them into the reserved tier, which every
// statement's registry reads, so the registry alone answers what owns a call. The binding of a hook
// name to the resolver it runs is hand-written: RESOLVER_HOOK_IDS below, and the switches on the id
// in executor.ts (runScalarHook, Engine.runSetHook), as an engine kernel's binding to its evaluation
// arm is; registering the tier checks the two agree. Every hook is provisional: it retires once its
// names register as plain signatures (the retires field of its row). A hook is run by a switch on its
// id, a direct call.
//
// Like reserved_tier.ts, this module imports nothing at runtime but generated rows, so the tier stays
// buildable before any other module of an import cycle has run.

import { RESOLVER_HOOK_ROWS } from "./kernels_gen.ts";
import { RANGES } from "./ranges_gen.ts";

// ResolverHookId identifies a resolver hook's hand-written resolver; HOOK_NONE is none.
export type ResolverHookId = number;

export const HOOK_NONE = 0;
export const HOOK_VARIADIC_ANY = 1;
export const HOOK_MAKE_INTERVAL = 2;
export const HOOK_MAKE_DATETIME = 3;
export const HOOK_LOWER_UPPER = 4;
export const HOOK_TIMEZONE = 5;
export const HOOK_DATE_TRUNC = 6;
export const HOOK_JSONB_SET = 7;
export const HOOK_JSON_IMAGE = 8;
export const HOOK_JSON_OBJECT = 9;
export const HOOK_JSONPATH = 10;
export const HOOK_ENUM_SUPPORT = 11;
export const HOOK_ARRAY_TEXT = 12;
export const HOOK_ARRAY = 13;
export const HOOK_RANGE = 14;
export const HOOK_RANGE_CONSTRUCTOR = 15;
export const HOOK_REGEXP = 16;
export const HOOK_DIV = 17;
export const HOOK_GCD_LCM = 18;
export const HOOK_WIDTH_BUCKET = 19;
export const HOOK_MOD = 20;
// The FROM hooks follow; FIRST_SET_HOOK marks them.
export const HOOK_JSON_TO_RECORD = 21;
export const HOOK_JSON_POPULATE = 22;
export const HOOK_UNNEST = 23;
export const HOOK_GENERATE_SERIES = 24;
export const HOOK_REGEXP_SET = 25;
export const HOOK_JSON_EACH = 26;
export const HOOK_JSON_ELEMENTS = 27;
export const HOOK_JSONPATH_SET = 28;

// FIRST_SET_HOOK is the first FROM hook's id: an id below it types a call in an expression.
const FIRST_SET_HOOK = HOOK_JSON_TO_RECORD;

// RESOLVER_HOOK_IDS binds every resolver hook of kernels.toml by name to its resolver's id.
const RESOLVER_HOOK_IDS: ReadonlyMap<string, ResolverHookId> = new Map([
  ["resolve_variadic_any", HOOK_VARIADIC_ANY],
  ["resolve_make_interval", HOOK_MAKE_INTERVAL],
  ["resolve_make_datetime", HOOK_MAKE_DATETIME],
  ["resolve_lower_upper", HOOK_LOWER_UPPER],
  ["resolve_timezone", HOOK_TIMEZONE],
  ["resolve_date_trunc", HOOK_DATE_TRUNC],
  ["resolve_jsonb_set", HOOK_JSONB_SET],
  ["resolve_json_image", HOOK_JSON_IMAGE],
  ["resolve_json_object", HOOK_JSON_OBJECT],
  ["resolve_jsonpath", HOOK_JSONPATH],
  ["resolve_enum_support", HOOK_ENUM_SUPPORT],
  ["resolve_array_text", HOOK_ARRAY_TEXT],
  ["resolve_array", HOOK_ARRAY],
  ["resolve_range", HOOK_RANGE],
  ["resolve_range_constructor", HOOK_RANGE_CONSTRUCTOR],
  ["resolve_regexp", HOOK_REGEXP],
  ["resolve_div", HOOK_DIV],
  ["resolve_gcd_lcm", HOOK_GCD_LCM],
  ["resolve_width_bucket", HOOK_WIDTH_BUCKET],
  ["resolve_mod", HOOK_MOD],
  ["resolve_json_to_record", HOOK_JSON_TO_RECORD],
  ["resolve_json_populate", HOOK_JSON_POPULATE],
  ["resolve_unnest", HOOK_UNNEST],
  ["resolve_generate_series", HOOK_GENERATE_SERIES],
  ["resolve_regexp_set", HOOK_REGEXP_SET],
  ["resolve_json_each", HOOK_JSON_EACH],
  ["resolve_json_elements", HOOK_JSON_ELEMENTS],
  ["resolve_jsonpath_set", HOOK_JSONPATH_SET],
]);

// registerResolverHooks registers every resolver hook of kernels.toml under the reserved component:
// each function name the hook's row lists, and for the range-constructor hook every range type's name
// and alias, mapped to the hook's id, into scalar (a call in an expression) or set (a call in FROM).
// A name has at most one hook of each call position (verify.rb). A row with no binder, a binder with
// no row, or a row whose call position is not its binder's is a bug.
export function registerResolverHooks(
  scalar: Map<string, ResolverHookId>,
  set: Map<string, ResolverHookId>,
): void {
  if (RESOLVER_HOOK_IDS.size !== RESOLVER_HOOK_ROWS.length) {
    throw new Error("BUG: the resolver hooks of kernels.toml and their binders differ");
  }
  for (const row of RESOLVER_HOOK_ROWS) {
    const id = RESOLVER_HOOK_IDS.get(row.name) ?? HOOK_NONE;
    if (id === HOOK_NONE || row.from !== id >= FIRST_SET_HOOK) {
      throw new Error(`BUG: resolver hook ${row.name} has no binder of its call position`);
    }
    const into = row.from ? set : scalar;
    const names: string[] = [...row.functions];
    if (row.rangeConstructors) {
      for (const r of RANGES) names.push(r.id, ...r.aliases);
    }
    for (const n of names) {
      if (into.has(n)) throw new Error(`BUG: function ${n} has two resolver hooks`);
      into.set(n, id);
    }
  }
}
