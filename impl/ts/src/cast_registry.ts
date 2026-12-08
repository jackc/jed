// The cast registry (spec/design/layout-classes.md §13.9, §14 item 12): every environment holds one
// entry per (source, target) pair of scalar types that has a cast. Its preloaded entries are the rows
// of spec/types/casts.toml (CAST_ROWS, generated), entered before any host registration as preloaded
// types are; a preloaded entry's function is jed's intrinsic for the pair, built by the cast
// resolution's per-target code. A registered entry is a host cast (host-types.md §5.2), its function a
// registered host function. Lookups happen when a statement is resolved, never per value. Mirrors
// impl/go/cast_registry.go.

import type { CastContext, HostCastEntry, HostSig } from "./host_type.ts";
import { CAST_ROWS } from "./operators.ts";
import { ALL_SCALAR_TYPES, type ScalarType } from "./types.ts";

// CastEntry is one entry of the cast registry: the context it applies in and, for a registered cast,
// the host cast (null for a preloaded entry, whose function is jed's intrinsic for the pair).
export type CastEntry = { readonly context: CastContext; readonly host: HostCastEntry | null };

// The contexts in order: an implicit cast applies in every context, an assignment cast in the
// assignment and explicit ones, an explicit cast in the explicit one.
const CONTEXT_RANK: Record<CastContext, number> = { explicit: 0, assignment: 1, implicit: 2 };

// castAppliesIn reports whether entry e applies in context ctx.
export function castAppliesIn(e: CastEntry, ctx: CastContext): boolean {
  return CONTEXT_RANK[e.context] >= CONTEXT_RANK[ctx];
}

// castSigName is a signature type's registry name: a type's identity is its name
// (layout-classes.md §14 item 13). A preloaded type is named by its built-in scalar.
function castSigName(t: HostSig): string {
  return typeof t === "string" ? t : (t.scalar ?? t.name);
}

// castKeyOf names the ordered pair (source, target).
function castKeyOf(source: HostSig, target: HostSig): string {
  return `${castSigName(source)}\0${castSigName(target)}`;
}

// isBuiltinCastSig reports a built-in scalar type, preloaded ones (uuid, bytea) included.
export function isBuiltinCastSig(t: HostSig): boolean {
  return typeof t === "string" || t.preloaded();
}

// preloadedCasts is casts.toml as registry entries, shared by every environment's registry. Built on
// first use: this module sits in the types.ts ↔ host_type.ts import cycle, so nothing it imports may
// be read while the module graph loads.
let preloadedCastMap: ReadonlyMap<string, CastEntry> | null = null;

function preloadedCasts(): ReadonlyMap<string, CastEntry> {
  preloadedCastMap ??= buildPreloadedCasts();
  return preloadedCastMap;
}

function buildPreloadedCasts(): Map<string, CastEntry> {
  const known = new Set<string>(ALL_SCALAR_TYPES);
  const m = new Map<string, CastEntry>();
  for (const row of CAST_ROWS) {
    if (!known.has(row.from) || !known.has(row.to)) {
      throw new Error(`casts.toml names an unknown type: ${row.from} -> ${row.to}`);
    }
    m.set(`${row.from}\0${row.to}`, { context: row.context, host: null });
  }
  return m;
}

// hasPreloadedCast reports a casts.toml entry for the pair (registration's 42710).
export function hasPreloadedCast(source: HostSig, target: HostSig): boolean {
  return preloadedCasts().has(castKeyOf(source, target));
}

// CastIndex is an environment's registry: the preloaded entries, then each registered cast, built once
// when the environment is frozen. It also names the targets of the registered casts between two
// built-in types, the only targets the explicit cast's probe runs for.
export class CastIndex {
  private readonly entries: Map<string, CastEntry>;
  private readonly builtinTargets: Set<string>;

  constructor(casts: readonly HostCastEntry[]) {
    this.entries = new Map(preloadedCasts());
    this.builtinTargets = new Set();
    for (const c of casts) {
      this.entries.set(castKeyOf(c.source, c.target), { context: c.context, host: c });
      if (isBuiltinCastSig(c.source) && isBuiltinCastSig(c.target)) {
        this.builtinTargets.add(castSigName(c.target));
      }
    }
  }

  lookup(source: HostSig, target: HostSig): CastEntry | null {
    return this.entries.get(castKeyOf(source, target)) ?? null;
  }

  // castsBuiltinInto reports a registered cast between two built-in types whose target is target.
  castsBuiltinInto(target: ScalarType): boolean {
    return this.builtinTargets.has(target);
  }

  // castsBetweenBuiltins reports any registered cast between two built-in types.
  castsBetweenBuiltins(): boolean {
    return this.builtinTargets.size > 0;
  }
}

// lookupPreloadedCast is the preloaded entry for the pair, or null: the registry of no environment.
export function lookupPreloadedCast(source: HostSig, target: HostSig): CastEntry | null {
  return preloadedCasts().get(castKeyOf(source, target)) ?? null;
}
