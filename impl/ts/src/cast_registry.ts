// The cast registry (spec/design/layout-classes.md §13.9, §14 item 12): every environment holds one
// entry per (source, target) pair of scalar types that has a cast. Its preloaded entries are the rows
// of spec/types/casts.toml (CAST_ROWS, generated), entered before any host registration as preloaded
// types are; a preloaded entry's function is jed's intrinsic for the pair, built by the cast
// resolution's per-target code. A registered entry is a host cast (host-types.md §5.2), its function a
// registered host function. Lookups happen when a statement is resolved, never per value. Mirrors
// impl/go/cast_registry.go.

import {
  builtinSigNamed,
  type CastContext,
  type HostCastEntry,
  type HostSig,
} from "./host_type.ts";
import { CAST_ROWS } from "./operators.ts";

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
  const m = new Map<string, CastEntry>();
  for (const row of CAST_ROWS) {
    // A built-in type name: a scalar member's, or a scalarless built-in's entry (uuid, bytea:
    // builtin-registration.md §3.6 item 5).
    const from = builtinSigNamed(row.from);
    const to = builtinSigNamed(row.to);
    if (from === undefined || to === undefined) {
      throw new Error(`casts.toml names an unknown type: ${row.from} -> ${row.to}`);
    }
    m.set(castKeyOf(from, to), { context: row.context, host: null });
  }
  return m;
}

// CastIndex is an environment's registry: the preloaded entries, then each registered cast, built once
// when the environment is frozen.
export class CastIndex {
  private readonly entries: ReadonlyMap<string, CastEntry>;

  constructor(casts: readonly HostCastEntry[]) {
    // A stored expression with no registered casts can share the preloaded index.
    if (!casts.length) {
      this.entries = preloadedCasts();
      return;
    }
    const entries = new Map(preloadedCasts());
    for (const c of casts) {
      entries.set(castKeyOf(c.source, c.target), { context: c.context, host: c });
    }
    this.entries = entries;
  }

  lookup(source: HostSig, target: HostSig): CastEntry | null {
    return this.entries.get(castKeyOf(source, target)) ?? null;
  }
}

// lookupPreloadedCast is the preloaded entry for the pair, or null: the registry of no environment.
export function lookupPreloadedCast(source: HostSig, target: HostSig): CastEntry | null {
  return preloadedCasts().get(castKeyOf(source, target)) ?? null;
}
