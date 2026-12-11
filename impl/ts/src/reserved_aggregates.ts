// The reserved component's aggregates registered through the public path (builtin-registration.md §7
// step 6c item 3): every catalog.toml [[aggregate]] row an aggregate kernel implements is registered
// once per argument type tuple (RESERVED_AGGREGATE_ROWS, generated from catalog.toml and
// kernels.toml) as a host registers an aggregate naming an engine kernel (newHostAggregate), under
// the reserved component. Built once per process on first use and shared by every environment.
//
// Every built-in aggregate resolves through the aggregate matcher (executor.ts resolveAggregateCall)
// over these registrations, then the host aggregates of its name. Mirrors the reserved aggregates of
// impl/go/reserved_tier.go.

import { type HostAggEntry, newHostAggregate } from "./host_aggregate.ts";
import { RESERVED_AGGREGATE_ROWS } from "./kernels_gen.ts";
import type { ReservedTier } from "./reserved_tier.ts";

// registerReservedAggregates registers jed's aggregates (RESERVED_AGGREGATE_ROWS) through the public
// registration a host makes, each naming its row's aggregate kernel, and keeps the entries in tier t
// indexed by name and arity: the process-wide registrations every environment shares. A concrete
// entry's argument and result types are resolved once here, as the matcher reads them on every call.
function registerReservedAggregates(t: ReservedTier): void {
  const entries: HostAggEntry[] = [];
  for (const r of RESERVED_AGGREGATE_ROWS) {
    entries.push(
      newHostAggregate(
        entries,
        [],
        [],
        { name: r.name, args: [...r.args], result: r.result, engineKernel: r.kernel },
        t,
      ),
    );
  }
  const byArity = new Map<string, HostAggEntry[][]>();
  for (const e of entries) {
    if (e.gen === null) {
      e.argRTs = e.argResolved();
      e.resultRT = e.resultType();
    }
    let arities = byArity.get(e.name);
    if (arities === undefined) {
      arities = [];
      byArity.set(e.name, arities);
    }
    const n = e.argTypes.length;
    while (arities.length <= n) arities.push([]);
    arities[n]!.push(e);
  }
  t.aggEntries = entries;
  t.aggByArity = byArity;
}

const NO_ENTRIES: readonly HostAggEntry[] = [];

// aggregateEntries is tier t's reserved aggregates of name taking arity arguments, in registration
// order, registered on first use. The list is shared: the caller must not modify it, or an entry.
export function aggregateEntries(
  t: ReservedTier,
  name: string,
  arity: number,
): readonly HostAggEntry[] {
  if (t.aggByArity === null) registerReservedAggregates(t);
  return t.aggByArity!.get(name)?.[arity] ?? NO_ENTRIES;
}
