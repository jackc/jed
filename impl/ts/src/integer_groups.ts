// A direct integer GROUP BY resolves keys once per batch. GroupIndex owns
// the SQL keys and ordinals. The cache below is only a hint for repeat keys.
import type { ColType } from "./catalog.ts";
import { bindSelection, decodeWindow } from "./integer_selection.ts";
import type { Meter } from "./cost.ts";
import type { SelectPlan } from "./executor.ts";
import { narrowSlot } from "./format.ts";
import { INTEGER_BATCH, NULL_INTEGER } from "./integer_pipeline.ts";
import type { GroupKey } from "./group_output.ts";
import type { PNode, PackedLeaf } from "./pmap.ts";
import type { GroupFold } from "./typed_chain.ts";
import type { GroupIndex } from "./typed_group_keys.ts";
import { isInteger } from "./types.ts";

type Fold = Extract<GroupFold, { kind: "integer" }>;
type Input = { col: number; count?: Fold; sumInt?: Fold; min?: Fold; max?: Fold };
type Predicate = (node: PNode, i: number) => boolean | null;

class IntegerGroups {
  private readonly decoded = new Float64Array(INTEGER_BATCH);
  readonly recent = new Uint32Array(4096);
  readonly rows = new Uint8Array(INTEGER_BATCH);
  readonly ids = new Uint32Array(INTEGER_BATCH);
  readonly inputs: Input[] = [];
  star?: Fold;
  filter: ReturnType<typeof bindSelection> = null;
  filterCost: bigint | null = null;

  private readonly key: number;
  private readonly keys: Extract<GroupKey, { kind: "integer" }>;
  private readonly slot: Float64Array;
  private readonly groups: GroupIndex;
  private readonly create: () => number;

  constructor(
    key: number,
    keys: Extract<GroupKey, { kind: "integer" }>,
    slot: Float64Array,
    groups: GroupIndex,
    create: () => number,
  ) {
    this.key = key;
    this.keys = keys;
    this.slot = slot;
    this.groups = groups;
    this.create = create;
  }

  batch(
    node: PNode,
    packed: PackedLeaf,
    first: number,
    end: number,
    pass: Predicate | null,
    meter: Meter,
  ) {
    const { key, keys, slot, groups, recent, ids } = this;
    const region = packed.narrowRegion(key);
    this.filterCost = null;
    let kept = this.filter ? this.filter.select(packed, first, end, meter) : -1;
    const cached = kept >= 0 ? this.filter : null;
    const rows = cached?.rows ?? this.rows;
    if (cached) this.filterCost = cached.cost;
    if (!cached) {
      kept = 0;
      for (let i = first; i < end; i++) {
        if (pass) {
          const ok = pass(node, i);
          if (ok === null) return -1;
          if (!ok) continue;
        }
        rows[kept++] = i - first;
      }
    }
    const dense = kept * 2 >= end - first;
    const keyBatch =
      cached?.inputs.get(key) ??
      (dense && region && decodeWindow(packed, key, first, end, this.decoded)
        ? this.decoded
        : null);
    for (let j = 0; j < kept; j++) {
      const i = first + rows[j]!;
      const x = keyBatch
        ? keyBatch[rows[j]!]!
        : region
          ? narrowSlot(region, packed.payload, i)
          : packed.numSlot(i, key);
      if (Number.isNaN(x)) return -1;
      // Mix high bits for strided keys. Infinity (NULL) is distinct
      // from every integer, including zero, even on a cache collision.
      const bucket = (x ^ (Math.imul((x + 2048) >> 12, 0x9e3779b1) >>> 4)) & 4095;
      let id = recent[bucket]! - 1;
      if (id < 0 || keys.values[id] !== x) {
        slot[0] = x;
        id = groups.probe(0) ?? this.create();
        if (id < 0) return -1;
        recent[bucket] = id + 1;
      }
      ids[j] = id;
    }
    // All necessary groups are admitted. The output columns can no
    // longer move during this batch, so borrow each typed array once.
    if (this.star) {
      const values = this.star.values;
      for (let j = 0; j < kept; j++) values[ids[j]!]!++;
    }
    for (const input of this.inputs) {
      const c = input.col;
      let saved = cached?.inputs.get(c);
      const run = saved ? null : packed.narrowRegion(c);
      if (c !== key && dense && run && decodeWindow(packed, c, first, end, this.decoded))
        saved = this.decoded;
      const count = input.count?.values;
      const sum = input.sumInt?.values;
      const lo = input.min?.values;
      const hi = input.max?.values;
      for (let j = 0; j < kept; j++) {
        const id = ids[j]!;
        const i = first + rows[j]!;
        const x =
          c === key
            ? keys.values[id]!
            : saved
              ? saved[rows[j]!]!
              : run
                ? narrowSlot(run, packed.payload, i)
                : packed.numSlot(i, c);
        if (Number.isNaN(x)) return -1;
        if (x === NULL_INTEGER) continue;
        if (count) count[id]!++;
        if (sum) {
          const prev = sum[id]!;
          const next = prev === NULL_INTEGER ? x : prev + x;
          if (!Number.isSafeInteger(next)) return -1;
          sum[id] = next;
        }
        if (lo && x < lo[id]!) lo[id] = x;
        if (hi && (hi[id] === NULL_INTEGER || x > hi[id]!)) hi[id] = x;
      }
    }
    return kept;
  }
}

export function bindIntegerGroups(
  plan: SelectPlan,
  types: ColType[],
  groups: GroupIndex,
  folds: GroupFold[],
  slot: Float64Array | undefined,
  create: () => number,
) {
  if (plan.groupKeys.length !== 1 || plan.groupExprs.length || !slot) return null;
  const keys = groups.columns()[0];
  if (keys?.kind !== "integer") return null;
  const integer = (col: number) => {
    const t = types[col];
    return t?.kind === "scalar" && !t.host && !t.fixedDec && isInteger(t.scalar);
  };
  const key = plan.groupKeys[0]!;
  if (!integer(key)) return null;
  const result = new IntegerGroups(key, keys, slot, groups, create);
  for (let i = 0; i < folds.length; i++) {
    const f = folds[i]!;
    if (f.kind !== "integer") return null;
    if (f.op === "countStar") {
      if (result.star) return null;
      result.star = f;
      continue;
    }
    const operand = plan.aggSpecs[i]!.operand;
    if (operand?.kind !== "column" || !integer(operand.index)) return null;
    let input = result.inputs.find((t) => t.col === operand.index);
    if (!input) {
      input = { col: operand.index };
      result.inputs.push(input);
    }
    if (input[f.op]) return null;
    input[f.op] = f;
  }
  result.filter = bindSelection(plan.filter, types, []);
  return result;
}
