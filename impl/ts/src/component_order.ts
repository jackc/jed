// Component order (builtin-registration.md D1, §8 item 10): precedence among host registrations is by
// component, each component a tier placed by its first registration. A component is an
// extension-level identity a host names with EnvironmentBuilder.component; it is distinct from a
// function's or type's own component identity (componentId), which names one implementation for a
// persisted dependency (extensibility.md §7). The reserved component (jed's own registrations,
// reserved_tier.ts) is always first; the host components follow in the order of their first
// registrations; a database's definitions come last (D12 item 4). Registrations made outside every
// component scope form the host's default component, keyed DEFAULT_COMPONENT.

import type { HostCallForm } from "./host_call_form.ts";
import type { HostFunctions } from "./extension.ts";

// DEFAULT_COMPONENT is the key of the host's default component: the registrations made outside every
// component scope. No named component has it, since component refuses the empty name (the reserved
// component's, D5), and the reserved component is never placed in the order.
export const DEFAULT_COMPONENT = "";

// FILE_TIER_RANK is the rank of a database's definitions: after every host component.
export const FILE_TIER_RANK = Number.MAX_SAFE_INTEGER;

// TierOf reads a candidate's tier by its id (a form index or an aggregate id).
export type TierOf = (id: number) => number;

// formTiers reports the tier of each form by form index; null when every form is of one tier, so the
// matchers skip the partition.
export function formTiers(forms: readonly HostCallForm[]): TierOf | null {
  for (let k = 1; k < forms.length; k++) {
    if (forms[k]!.tier !== forms[0]!.tier) return (j) => forms[j]!.tier;
  }
  return null;
}

// aggregateTiers is formTiers over host aggregate ids.
export function aggregateTiers(reg: HostFunctions | null, ids: readonly number[]): TierOf | null {
  if (reg === null || ids.length < 2) return null;
  const first = reg.aggregateTier(ids[0]!);
  for (let k = 1; k < ids.length; k++) {
    if (reg.aggregateTier(ids[k]!) !== first) return (id) => reg.aggregateTier(id);
  }
  return null;
}

// earliestTier keeps the members of cands of the earliest tier (all of them when tierOf is null).
export function earliestTier<T>(cands: T[], tierOf: ((c: T) => number) | null): T[] {
  if (tierOf === null || cands.length < 2) return cands;
  let min = tierOf(cands[0]!);
  for (let k = 1; k < cands.length; k++) {
    const t = tierOf(cands[k]!);
    if (t < min) min = t;
  }
  return cands.filter((c) => tierOf(c) === min);
}
