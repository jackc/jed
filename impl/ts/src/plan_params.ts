// Parameter-sensitive ("custom") planning (spec/design/estimator.md §6.1).
//
// Planning runs inside a frame that says what the estimator may know about each $N:
//
// - probe: the values are not bound yet. A parameter is a plan-time literal of unknown value: the
//   estimator follows its literal path, and the first read of a parameter's VALUE records that the
//   statement is parameter-sensitive and takes the generic (unbound) estimate. A NULL test of a
//   parameter answers "not NULL" and records that the plan assumed so.
// - custom: the bound values, as the constants a literal of each parameter's resolved type would
//   resolve to. Every estimator read sees the value, so the plan is the custom plan.
//
// A probe plan that recorded nothing never consulted a value, so it is the custom plan for every
// non-NULL binding (and for NULL ones too when no NULL test fired). Each plan→bind boundary plans in
// a probe frame, binds, and plans again in a custom frame only when the probe was not value-blind.
// Planning is synchronous inside each continuation segment. The execution driver reinstalls that
// continuation's frame stack on every resume, so suspended statements never expose their bound
// parameters to unrelated work in the same realm.

import type { ColType } from "./catalog.ts";
import { decodeInt } from "./encoding.ts";
import type { CurrentColumnStatistics } from "./executor.ts";
import type { ColumnStatistics } from "./statistics.ts";
import { type ScalarType, type Type, isInteger, inRange, widthBytes } from "./types.ts";
import { runSync, type Steps } from "./execution.ts";
import type { Value } from "./value.ts";
import { render } from "./value.ts";

type ScaledColumns = Map<
  ColumnStatistics,
  { column: number; type: Type; stats: CurrentColumnStatistics }
>;

interface Frame {
  // Scaled statistics belong to this planning frame only. They contain no
  // bindings, selectivities or observations used by a plan reuse proof.
  scaledColumns?: ScaledColumns;
  // null while collecting, undefined for exact binding only.
  reuse?: PlanReuse | null | undefined;
  custom: boolean;
  values: Value[];
  sensitive: boolean;
  nullRead: boolean;
  // every type a $N was given while probing (the EXPLAIN typing pass reads it)
  types: (ColType | null)[];
  // a restarted statement adopts this custom frame at its own begin instead of probing again
  adopt: boolean;
}

export type PlanningFrames = Frame[];
let frames: PlanningFrames = [];

export function currentPlanningFrames(): PlanningFrames {
  return frames;
}

export function withPlanningScope<T>(active: PlanningFrames, operation: () => T): T {
  const previous = frames;
  frames = active;
  try {
    return operation();
  } finally {
    frames = previous;
  }
}

function top(): Frame | undefined {
  return frames[frames.length - 1];
}

export function planningColumns(): ScaledColumns | undefined {
  const frame = top();
  if (!frame) return undefined;
  frame.scaledColumns ??= new Map();
  return frame.scaledColumns;
}

// A requested access may depend on a bound value. Keep only the
// metadata from the typing probe and use the custom plan memo.
export function deferReplayProbe(): boolean {
  const f = top();
  if (!f || f.custom) return false;
  f.sensitive = true;
  return true;
}

// paramValue is bound parameter i's value for the estimator, or null when it is unavailable (a probe
// frame — which records the statement as parameter-sensitive — or no frame).
export function paramValue(i: number): Value | null {
  const f = top();
  if (f === undefined) return null;
  if (!f.custom) {
    f.sensitive = true;
    return null;
  }
  f.reuse = undefined;
  return f.values[i] ?? null;
}

// customParamValues is the custom frame's bound values, or null outside a custom frame. A caller
// reads it only after paramValue returned a value, so the read is already recorded.
export function customParamValues(): Value[] | null {
  const f = top();
  if (f === undefined || !f.custom) return null;
  f.reuse = undefined;
  return f.values;
}

// paramIsNull reports whether bound parameter i is NULL. An unbound parameter is assumed non-NULL; a
// probe frame records the assumption so a NULL binding is planned again with its value.
export function paramIsNull(i: number): boolean {
  const f = top();
  if (f === undefined) return false;
  if (!f.custom) {
    f.nullRead = true;
    return false;
  }
  return f.values[i]?.kind === "null";
}

// noteParamType records the type a probe frame's resolution gave $(idx0+1) (ParamTypes.note, after
// its own unification; null = no context here, which still makes the slot exist).
export function noteParamType(idx0: number, ty: ColType | null): void {
  const f = top();
  if (f === undefined || f.custom) return;
  while (idx0 >= f.types.length) f.types.push(null);
  if (ty !== null) f.types[idx0] = ty;
}

// FrameMark is the planning frame's observations before a resolution probe (resolve.ts markProbe):
// the frame itself, and copies of what a resolution writes into it (the types in place).
export type FrameMark = {
  frame: Frame | undefined;
  types: (ColType | null)[];
  sensitive: boolean;
  nullRead: boolean;
};

// markFrame records the current frame's observations.
export function markFrame(): FrameMark {
  const f = top();
  if (f === undefined) return { frame: undefined, types: [], sensitive: false, nullRead: false };
  return { frame: f, types: [...f.types], sensitive: f.sensitive, nullRead: f.nullRead };
}

// rewindFrame restores the observations markFrame recorded, in the frame it recorded them from. The
// types are copied again, so a mark rewound twice restores the same state each time.
export function rewindFrame(m: FrameMark): void {
  const f = m.frame;
  if (f === undefined) return;
  f.types = [...m.types];
  f.sensitive = m.sensitive;
  f.nullRead = m.nullRead;
}

function hasNull(values: Value[]): boolean {
  return values.some((v) => v.kind === "null");
}

// Planning is one plan→bind boundary's frame; end() (in a finally) pops the frame it pushed.
export class Planning {
  private frame: Frame;
  private pushed: boolean;

  private constructor(frame: Frame, pushed: boolean) {
    this.frame = frame;
    this.pushed = pushed;
  }

  // begin opens a boundary: adopt a restart's pending custom frame, else push a probe frame.
  static begin(): Planning {
    const t = top();
    if (t?.custom && t.adopt) {
      t.adopt = false;
      return new Planning(t, false);
    }
    const f: Frame = {
      custom: false,
      values: [],
      sensitive: false,
      nullRead: false,
      types: [],
      adopt: false,
    };
    frames.push(f);
    return new Planning(f, true);
  }

  // probing: the boundary is still probing (it did not adopt a restart's frame).
  probing(): boolean {
    return this.pushed && !this.frame.custom;
  }

  // probeFacts: the probe's two observations — read a value, assumed a parameter non-NULL — that a
  // prepared statement's cache entry keeps.
  probeFacts(): { sensitive: boolean; nullRead: boolean } {
    if (!this.probing()) return { sensitive: false, nullRead: false };
    return { sensitive: this.frame.sensitive, nullRead: this.frame.nullRead };
  }

  // probeTypes: the parameter types the probe saw.
  probeTypes(): (ColType | null)[] {
    return this.probing() ? [...this.frame.types] : [];
  }

  // needsCustom: the probe consulted a value — it read one, or it assumed a parameter non-NULL that
  // bound binds to NULL.
  needsCustom(bound: Value[]): boolean {
    if (!this.probing()) return false;
    return this.frame.sensitive || (this.frame.nullRead && hasNull(bound));
  }

  // bind switches the boundary to a custom frame over bound, returning whether the probe plan must
  // be planned again (needsCustom). Planning after the call sees the values.
  bind(bound: Value[]): boolean {
    const again = this.needsCustom(bound);
    if (this.pushed) {
      this.frame.custom = true;
      this.frame.values = bound;
    }
    return again;
  }

  end(): void {
    if (!this.pushed) return;
    this.pushed = false;
    if (frames[frames.length - 1] !== this.frame)
      throw new Error("plan frames are strictly nested");
    frames.pop();
  }
}

function withFrame<T>(bound: Value[], adopt: boolean, f: () => T): T {
  // biome-ignore lint/correctness/useYield: A synchronous callback uses the same frame lifetime.
  const steps = function* (): Steps<T> {
    return f();
  };
  return runSync(withFrameSteps(bound, adopt, steps));
}

function* withFrameSteps<T>(bound: Value[], adopt: boolean, f: () => Steps<T>): Steps<T> {
  const frame: Frame = {
    custom: true,
    values: bound,
    sensitive: false,
    nullRead: false,
    types: [],
    adopt,
  };
  frames.push(frame);
  try {
    return yield* f();
  } finally {
    frames.pop();
  }
}

// restartPlanning runs f (a restarted statement) under a custom frame over bound that its own
// Planning.begin adopts.
export function restartPlanning<T>(bound: Value[], f: () => T): T {
  return withFrame(bound, true, f);
}

export function* restartPlanningSteps<T>(bound: Value[], f: () => Steps<T>): Steps<T> {
  return yield* withFrameSteps(bound, true, f);
}

// withPlanValues runs f with the bound values visible to the estimator (planning after binding with
// no probe of its own — a prepared statement's cached types).
export function withPlanValues<T>(bound: Value[], f: () => T): T {
  return withFrame(bound, false, f);
}

// The only value reads eligible for sharing are observations of one
// bounded MCV or GIN frequency list. Missing keys form a separate class.
export class PlanReuse {
  readonly type: ScalarType;
  readonly entries: ReadonlyMap<bigint, bigint>;
  readonly rows: bigint | undefined;

  constructor(type: ScalarType, entries: Map<bigint, bigint>, rows: bigint | undefined) {
    this.type = type;
    this.entries = entries;
    this.rows = rows;
  }

  matches(bound: Value[]): boolean {
    const v = bound[0];
    return (
      bound.length === 1 &&
      v?.kind === "int" &&
      inRange(this.type, v.int) &&
      this.entries.get(v.int) === this.rows
    );
  }
}

export function frequencyParam(
  i: number,
  type: ScalarType,
  entries: () => [Uint8Array, bigint][],
): Value | null {
  const f = top();
  if (i !== 0 || f?.reuse === undefined || f.values.length !== 1 || !isInteger(type)) return null;
  const v = f.values[0]!;
  if (v.kind !== "int" || !inRange(type, v.int)) return null;
  const decoded = new Map<bigint, bigint>();
  for (const [key, rows] of entries()) {
    if (key.length !== widthBytes(type)) return null;
    decoded.set(decodeInt(type, key), rows);
  }
  const previous = f.reuse;
  if (previous === null) {
    f.reuse = new PlanReuse(type, decoded, decoded.get(v.int));
  } else if (previous.type !== type || previous.entries.size !== decoded.size) {
    f.reuse = undefined;
  } else {
    for (const [key, rows] of decoded)
      if (previous.entries.get(key) !== rows) {
        f.reuse = undefined;
        break;
      }
  }
  return v;
}

export function planForMemo<T>(bound: Value[], plan: () => T): [T, PlanReuse | null] {
  return withPlanValues(bound, () => {
    const f = top()!;
    f.reuse = null;
    const result = plan();
    return [result, f.reuse ?? null];
  });
}

// PLAN_MEMO_CAPACITY bounds how many custom plans a parameter-sensitive prepared statement remembers
// (estimator.md §6.1: any bounded policy; the memo is invisible).
export const PLAN_MEMO_CAPACITY = 8;

// planMemoKey is the exact identity of a binding for the custom-plan memo: each value's kind and its
// exact rendering (a float's shortest round-trip text with its sign, a decimal's scale).
export function planMemoKey(bound: Value[]): string {
  return bound
    .map((v) => {
      // A float, decimal, interval or jsonb class's host value by its class's built-in value (its
      // output need not be exact).
      if (v.kind === "host" && v.carried !== undefined) v = v.carried;
      const text =
        v.kind === "f32" || v.kind === "f64"
          ? Object.is(v.value, -0)
            ? "-0"
            : String(v.value)
          : render(v);
      return `${v.kind}:${text.length}:${text}`;
    })
    .join("|");
}
