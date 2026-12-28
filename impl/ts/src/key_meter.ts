// Per-row key metering (spec/design/cost.md §3 "sort_key / hash_key"). A sort, a grouping or dedup
// table, and a window's partitioning charge each row's key values once, by size, where the row enters
// the operator. The comparisons and probes inside them stay unmetered. Each charge is guarded when it
// is nonzero, so a fixed-width or NULL key moves no abort point.

import type { SelectPlan } from "./executor.ts";
import type { Collation } from "./collation.ts";
import { type Meter, smallMultiples } from "./cost.ts";
import { COSTS, MEMORY_DECIMAL_GROUP, MEMORY_VALUE } from "./costs.ts";
import { safeDigitCount } from "./decimal.ts";
import { codePointCount, payloadBytes } from "./memsize.ts";
import { type Value, bpcharTrim } from "./value.ts";

const sortKeyCost = smallMultiples(COSTS.sortKey);
const hashKeyCost = smallMultiples(COSTS.hashKey);

// collatedCodePoints is the code points a collated key's UCA sort key is built from: a text's, or a
// text[]'s non-NULL elements'.
function collatedCodePoints(v: Value): number {
  if (v.kind === "text") return codePointCount(v.text);
  // A bpchar's sort key is built from its stripped value (bpchar.md §4).
  if (v.kind === "bpchar") return codePointCount(bpcharTrim(v.text));
  if (v.kind === "array") {
    let n = 0;
    for (const e of v.elements) {
      if (e.kind === "text") n += codePointCount(e.text);
      else if (e.kind === "bpchar") n += codePointCount(bpcharTrim(e.text));
    }
    return n;
  }
  return 0;
}

// chargeSortKey charges one sort-key value of a row the sort receives: collate per code point for a
// collated text or text[] key, else sort_key per payload byte.
export function chargeSortKey(m: Meter, v: Value, coll: Collation | null): void {
  const units =
    coll !== null && (v.kind === "text" || v.kind === "bpchar" || v.kind === "array")
      ? COSTS.collate * BigInt(collatedCodePoints(v))
      : sortKeyCost(payloadBytes(v));
  if (units === 0n) return;
  m.charge(units);
  m.guard();
}

// The key charge of a safe-integer fixed decimal slot without building the value (packed-leaf.md
// §11). Its payload is one group per four coefficient digits, with no groups for zero.
export function chargeDecimalSortSlot(m: Meter, unscaled: number): void {
  const groups = (safeDigitCount(Math.abs(unscaled)) + 3) >> 2;
  const units = sortKeyCost(MEMORY_DECIMAL_GROUP * groups);
  if (units === 0n) return;
  m.charge(units);
  m.guard();
}

// chargeSortKeys charges every sort key of one row a sort receives, in key order. A collated sort
// charges through collationKeysForRow instead, which interleaves each key's charge with its
// decoration.
export function chargeSortKeys(
  m: Meter,
  row: Value[],
  order: readonly { idx: number; collation: Collation | null }[],
): void {
  for (const k of order) chargeSortKey(m, row[k.idx]!, k.collation);
}

// Return the measured payload so a new group can reserve the same bytes
// without a second scan of a long UTF-8 key.
export function chargeHashKey(m: Meter, v: Value): number {
  const bytes = payloadBytes(v);
  const units = hashKeyCost(hashWork(bytes));
  if (units !== 0n) {
    m.charge(units);
    m.guard();
  }
  return bytes;
}

// Return key_bytes for membership and survivor reservations. Each value
// still pays its own hash_work charge in key order, even for duplicates.
export function chargeHashKeys(m: Meter, keys: readonly Value[]): number {
  let bytes = MEMORY_VALUE * keys.length;
  for (const v of keys) bytes += chargeHashKey(m, v);
  return bytes;
}

// hashKeyUnits is the hash_key units of a row's values, uncharged (the recursive CTE's dedicated
// meter).
export function hashKeyUnits(row: readonly Value[]): bigint {
  let n = 0;
  for (const v of row) n += hashWork(payloadBytes(v));
  return COSTS.hashKey * BigInt(n);
}

export function hashWork(n: number): number {
  return n <= 8 ? n : 8 + Math.floor((n - 1) / 8);
}

// Round each encoded part separately, but a candidate comparison once for
// the whole framed key. Estimates can exceed the safe integer range.
export function hashJoinWork(bytes: number | bigint): bigint {
  if (typeof bytes === "bigint") return bytes > 0n ? (bytes + 3n) / 4n : 1n;
  return BigInt(Math.max(1, Math.ceil(bytes / 4)));
}

export function orderUnits(plan: SelectPlan): bigint {
  if (!plan.order.length) return 0n;
  const w = plan.windowSpecs[0];
  if (
    w &&
    plan.windowSpecs.length === 1 &&
    w.plan === "rowNumber" &&
    !w.partition.length &&
    w.order.length === plan.order.length &&
    w.order.every((k, i) => {
      const o = plan.order[i]!;
      return (
        !k.collation &&
        !o.collation &&
        k.idx === o.idx &&
        k.descending === o.descending &&
        k.nullsFirst === o.nullsFirst
      );
    })
  )
    return 0n;
  const k = plan.phys.topK;
  return k === null ? 8n : k <= 32n ? 2n : 4n;
}
export function chargeOrderInput(m: Meter, plan: SelectPlan, n: number): void {
  m.charge(BigInt(n) * orderUnits(plan) * COSTS.orderWork);
}
