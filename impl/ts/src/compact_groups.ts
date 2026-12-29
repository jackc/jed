// Checked, fixed-size grouped transitions (layout-classes.md §7.4).
// The caller resolves membership and memory admission in scan order.
import type { Meter } from "./cost.ts";
import {
  type Acc,
  type AggSpec,
  addFloatInput,
  copyFloatState,
  foldNumber,
  sameFloatState,
} from "./executor.ts";
import type { FoldCharges, FoldLane, OrderedInput } from "./host_batch.ts";
import { INTEGER_BATCH } from "./integer_pipeline.ts";
import { floatTotalCmp } from "./value.ts";

type Input = {
  lane: FoldLane;
  member: number[];
  count?: number;
  sumFloat?: number;
  avgFloat?: number;
  min?: number;
  max?: number;
  floating?: boolean;
};

export function bindCompactGroups(
  reads: OrderedInput[],
  specs: AggSpec[],
  meter: Meter,
  debit: FoldCharges,
) {
  // These single transitions already read the compact position directly
  // in bindOrderedTransitions. A group chain would add a second pass.
  if (reads.length === 1) {
    const plan = specs[0]!.plan;
    if (plan === "count" || plan === "sumFloat" || plan === "avgFloat") return;
  }
  // Keep throwing arithmetic and variable-sized decimal sums on the
  // ordered reader. Only identical immutable calls share a result lane.
  const byLane = new Map<FoldLane, Input>();
  let price = 0;
  for (let s = 0; s < reads.length; s++) {
    const read = reads[s]!;
    const { plan, floatWidth } = specs[s]!;
    if (
      typeof read === "function" ||
      !(
        plan === "count" ||
        plan === "sumFloat" ||
        plan === "avgFloat" ||
        plan === "min" ||
        plan === "max"
      )
    )
      return;
    let input = byLane.get(read.lane);
    if (!input) {
      input = { lane: read.lane, member: read.member };
      byLane.set(read.lane, input);
    }
    if (input[plan] !== undefined) return;
    input[plan] = s;
    if (plan === "min" || plan === "max") input.floating = !!floatWidth;
    price += read.price;
  }
  const inputs = [...byLane.values()];
  // Independent floating totals with optional counts need only one
  // lookup per input. Visit all of them while the group is in hand,
  // using each lane's own compact position for the same source row.
  if (
    inputs.length > 1 &&
    inputs.every(
      (x) =>
        x.min === undefined &&
        x.max === undefined &&
        (x.sumFloat === undefined) !== (x.avgFloat === undefined),
    )
  ) {
    const totals = inputs.map((x) => ({
      lane: x.lane,
      member: x.member,
      total: x.sumFloat ?? x.avgFloat!,
      count: x.count,
    }));
    return {
      add(_id: number, accs: Acc[], j: number) {
        debit.pending += price;
        for (let i = 0; i < totals.length; i++) {
          const t = totals[i]!;
          const pos = t.member[j]!;
          if (pos < 0) continue;
          const a = accs[t.total]!;
          addFloatInput(a, t.lane.values![pos] as number);
          a.seen = true;
          const prior = a.count;
          a.count = prior + 1n;
          if (t.count !== undefined) {
            const count = accs[t.count]!;
            count.count = count.count === prior ? a.count : count.count + 1n;
          }
        }
      },
      finish() {},
    };
  }
  // Each admitted position belongs to a single chain. Zero ends it,
  // leaving all 256 input offsets (including 0) available.
  const next = new Uint16Array(INTEGER_BATCH);
  const heads = new Uint16Array(INTEGER_BATCH);
  const tails = new Uint8Array(INTEGER_BATCH);
  const touched = new Uint8Array(INTEGER_BATCH);
  const groups: (Acc[] | undefined)[] = new Array(INTEGER_BATCH);
  let used = 0;

  function flush(accs: Acc[], head: number) {
    for (const input of inputs) {
      const { lane, member, min, max } = input;
      if (!lane.answered) continue;
      const dense = lane.answered === member.length;
      const sum = input.sumFloat === undefined ? undefined : accs[input.sumFloat];
      const avg = input.avgFloat === undefined ? undefined : accs[input.avgFloat];
      const shared = sum && avg && sameFloatState(sum, avg);
      const values = lane.values!;
      let lo: number | bigint | undefined;
      let hi: number | bigint | undefined;
      let count = 0;
      for (let j = head - 1; j >= 0; j = next[j]! - 1) {
        const pos = dense ? j : member[j]!;
        if (pos < 0) continue;
        count++;
        const x = values[pos]!;
        if (sum) addFloatInput(sum, x as number);
        if (avg && !shared) addFloatInput(avg, x as number);
        if (
          min !== undefined &&
          (lo === undefined ||
            (input.floating ? floatTotalCmp(x as number, lo as number) < 0 : x < lo))
        )
          lo = x;
        if (
          max !== undefined &&
          (hi === undefined ||
            (input.floating ? floatTotalCmp(x as number, hi as number) > 0 : x > hi))
        )
          hi = x;
      }
      if (!count) continue;
      const n = BigInt(count);
      if (input.count !== undefined) accs[input.count]!.count += n;
      if (sum) {
        sum.count += n;
        sum.seen = true;
      }
      if (avg) {
        if (shared) copyFloatState(avg, sum!);
        else {
          avg.count += n;
          avg.seen = true;
        }
      }
      if (min !== undefined) foldNumber(accs[min]!, lo!, meter, specs[min]!, debit);
      if (max !== undefined) foldNumber(accs[max]!, hi!, meter, specs[max]!, debit);
    }
  }

  return {
    // On a slot collision finish the previous prefix before recycling
    // its chain. A group can recur without reordering any additions.
    add(id: number, accs: Acc[], j: number) {
      debit.pending += price;
      const slot = id & (INTEGER_BATCH - 1);
      const prior = groups[slot];
      if (prior === accs) next[tails[slot]!] = j + 1;
      else {
        if (prior) flush(prior, heads[slot]!);
        else touched[used++] = slot;
        groups[slot] = accs;
        heads[slot] = j + 1;
      }
      next[j] = 0;
      tails[slot] = j;
    },
    finish() {
      while (used) {
        const slot = touched[--used]!;
        flush(groups[slot]!, heads[slot]!);
        groups[slot] = undefined;
      }
    },
  };
}
