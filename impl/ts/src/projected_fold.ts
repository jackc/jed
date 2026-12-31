// Adapt the producer's current numeric slots to the ordered aggregate
// consumer used by packed scans. A selection is local to one window.
// Neither a row buffer nor a second projection of the operands is needed.
import { hostColType, scalarColType, type ColType } from "./catalog.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { evalExpr } from "./eval.ts";
import {
  type Acc,
  type EvalEnv,
  type RExpr,
  type SelectPlan,
  bindOrderedTransitions,
  accVariableBytes,
  foldAcc,
  newAccFromSpec,
} from "./executor.ts";
import { HostBatch, bindOrderedFold } from "./host_batch.ts";
import { intEntryValue } from "./host_type.ts";
import { INTEGER_BATCH, integerColumn } from "./integer_pipeline.ts";
import { payloadValue, type PayloadColumns, coefficientAt } from "./integer_cte.ts";
import {
  bindCheckedSlot,
  checkedSlotType,
  type IntegerRead,
  type ProjectedColumns,
} from "./integer_window.ts";
import { AggregateFilters } from "./span_filter.ts";
import { minOf } from "./types.ts";
import { float32Value, float64Value, intValue, nullValue } from "./value.ts";

export function bindProjectedFold(
  plan: SelectPlan,
  producer: SelectPlan | undefined,
  input: ProjectedColumns,
  env: EvalEnv,
  meter: Meter,
  streamed: boolean,
  replace?: (delta: number) => boolean,
  payloads?: PayloadColumns,
  immediate?: ColType[],
) {
  const ci = plan.rels[0]!.cte;
  const source = ci === undefined ? undefined : env.ctes.bindings[ci]!.source;
  const columns =
    producer?.columnTypes ?? (source?.kind === "query" ? source.plan.columnTypes : undefined);
  if (!immediate && (!columns || plan.groupExprs.length)) return null;
  const types: ColType[] = immediate ? immediate.slice() : new Array(columns!.length);
  if (!immediate)
    for (const [i, col] of columns!.entries()) {
      if (!plan.relMasks[0]![i]) continue;
      const payload = payloads?.[i];
      if (payload)
        input.payload[i] = (j) => {
          const n = input.read(i, j);
          return n === null ? nullValue() : payloadValue(payload, Number(n));
        };
      if (payload?.kind === "decimal") {
        const read = (j: number) => {
          const ordinal = input.read(i, j);
          return ordinal === null ? null : coefficientAt(payload, Number(ordinal));
        };
        read.scale = payload.scale;
        input.decimals[i] = read;
      }
      const t =
        col.kind === "int" || col.kind === "float"
          ? scalarColType(col.ty)
          : col.kind === "host"
            ? hostColType(col.t)
            : col.kind === "decimal" || col.kind === "text"
              ? scalarColType(col.kind)
              : undefined;
      if (
        !t ||
        (!payloads?.[i] &&
          (col.kind === "float" ? col.ty !== input.floats[i]?.width : !integerColumn(t)))
      )
        return null;
      types[i] = t;
    }
  // Sealed blocks contain exact compact keys. The streamed adapter can
  // carry wide operands but the integer group index needs exact numbers.
  for (const c of plan.groupKeys) {
    if (payloads?.[c]) continue;
    if (!integerColumn(types[c])) return null;
    if (streamed || (immediate && c >= immediate.length - plan.groupExprs.length)) {
      const t = types[c]!;
      if (t.kind !== "scalar" || !Number.isSafeInteger(Number(minOf(t.scalar)))) return null;
    }
  }
  // Bind checked callback arguments to scratch columns. A prepared
  // column is an ordinary input to the lane gather. Compute the selected
  // prefix in input order, holding the first fault for ordered consumption.
  const scratch: {
    spec: number;
    read: IntegerRead;
    c: number;
    values: Float64Array;
    onError: () => number;
  }[] = [];
  const argumentCosts: number[] = [];
  let argumentCost = 0n;
  const specs = plan.aggSpecs.slice();
  for (const [i, spec] of specs.entries()) {
    const e = spec.operand;
    if (e?.kind !== "hostFunc" || !e.args.some(checkedSlotType)) continue;
    const args: RExpr[] = [];
    for (const arg of e.args) {
      const result = checkedSlotType(arg);
      if (!result) {
        args.push(arg);
        continue;
      }
      const slot = bindCheckedSlot(arg, types, input);
      if (!slot || scratch.length >= 32) return null;
      const c = types.length;
      types.push(scalarColType(result));
      args.push({ kind: "column", index: c });
      const prior = Number(e.fn.cost) + (argumentCosts[i] ?? 0);
      scratch.push({
        spec: i,
        c,
        read: slot.read,
        values: new Float64Array(INTEGER_BATCH),
        onError: () => prior + Number(slot.reached()),
      });
      argumentCosts[i] = (argumentCosts[i] ?? 0) + Number(slot.cost);
      argumentCost += slot.cost;
    }
    specs[i] = { ...spec, operand: { ...e, args } };
  }
  const filters = specs.some((s) => s.filter)
    ? new AggregateFilters(specs, types, env.params, input)
    : undefined;
  if (filters?.masks.some((m) => m !== undefined && !m?.projected)) return null;
  const callbacks = HostBatch.forFold([], specs, env, types, filters);
  const grouped = !!plan.groupKeys.length;
  if (callbacks && !callbacks.bindCharges(specs, 0n, grouped, (filters?.cost ?? 0n) + argumentCost))
    return null;
  const fold = callbacks
    ? callbacks.bindReduction(specs, types, env.params, undefined, input)
    : bindOrderedFold(specs, types, env.params, undefined, 0n, filters?.cost, undefined, input);
  if (fold?.kind !== "ordered") return null;
  const { charges, fill } = fold;
  // DISTINCT needs the exact key rather than the validity-only reader
  // of plain COUNT. Keep one membership set for each (aggregate, group).
  // The ordered transition applies its FILTER before this reader runs.
  let active = 0;
  let memberships = 0;
  let distinct = 0;
  for (const [i, spec] of specs.entries()) {
    if (!spec.distinct) continue;
    if (callbacks || streamed || spec.plan !== "count" || spec.operand?.kind !== "column")
      return null;
    const c = spec.operand.index;
    if (!integerColumn(types[c])) return null;
    // ProjectedColumns.read returns a number for every safe magnitude
    // (including computed bigints) and a bigint only outside that range.
    const sets: Set<number | bigint>[] = [];
    distinct++;
    fold.reads[i] = (j) => {
      const value = input.read(c, j);
      if (value === null) return null;
      sets[active] ??= new Set();
      const seen = sets[active];
      if (seen.has(value)) return null;
      seen.add(value);
      memberships++;
      charges.pending += Number(COSTS.stateEntry);
      return value;
    };
  }
  for (const [i, cost] of argumentCosts.entries()) {
    if (!cost) continue;
    const reader = fold.reads[i]!;
    if (typeof reader === "function") return null;
    reader.price += cost;
  }
  const states: { accs: Acc[] }[] = [];
  function create() {
    states.push({ accs: specs.map((s) => newAccFromSpec(s, env.exec.session.timeZone)) });
  }
  let admitted = true;
  function grow(a: Acc, before: number) {
    if (!replace!(accVariableBytes(a) - before)) admitted = false;
  }
  const transition = bindOrderedTransitions(
    fold.reads,
    specs,
    meter,
    charges,
    filters,
    replace && grow,
  );
  const foldEnv = callbacks ? { ...env, hostBatch: callbacks } : env;
  const at = (j: number, c: number) => {
    if (!input.columns[c]) return nullValue();
    if (input.payload[c]) return input.payload[c]!(j);
    const x = input.read(c, j);
    if (x === null) return nullValue();
    const body = payloads?.[c];
    if (body) return payloadValue(body, Number(x));
    const f = input.floats[c];
    if (f) return f.width === "f32" ? float32Value(Number(x)) : float64Value(Number(x));
    const t = types[c]!;
    return t.kind === "scalar" && t.host ? intEntryValue(t.host, BigInt(x)) : intValue(BigInt(x));
  };
  let fault: { spec: number; price: number; error: unknown } | undefined;
  let complete = false;
  let end = 0;
  function start(columns: ProjectedColumns["columns"], count: number) {
    input.columns = scratch.length ? columns.slice() : columns;
    end = count;
    filters?.selectProjected(input, count);
    if (scratch.length) {
      for (const { c, values } of scratch) input.columns[c] = values;
      let j = 0,
        k = 0;
      try {
        for (; j < count; j++) {
          for (k = 0; k < scratch.length; k++) {
            const slot = scratch[k]!;
            const mask = filters?.masks[slot.spec];
            if (mask && !mask.keep[j]) continue;
            input.write(slot.values, input.rows[j]!, slot.read(j));
          }
        }
      } catch (error) {
        // No lane sees the failing position. Complete earlier calls
        // and transitions first. Never rerun the failing expression.
        const slot = scratch[k]!;
        fault = { spec: slot.spec, price: slot.onError(), error };
        end = j;
      }
    }
    callbacks?.reset();
    complete = !fill || !end || fill(0, end, at, env, meter, undefined, null);
    charges.active = complete;
  }
  function apply(id: number, j: number) {
    active = id;
    const accs = states[id]!.accs;
    if (complete && j < end) transition(accs, j);
    else {
      // A lane can report a failed row or request context. Consume the
      // prefix it already answered before using the ordinary evaluator.
      // The masks still guard both the callback gather and the transition.
      const ready = j < end;
      if (ready) callbacks!.setRow(j, at, end, env, meter);
      const row = types.map((_, c) => at(j, c));
      meter.paths?.record(plan.groupKeys.length ? "group/row" : "aggregate/row", 1, 1);
      for (const [i, spec] of specs.entries()) {
        charges.failedOperand = i;
        const mask = filters?.masks[i];
        if (mask) {
          charges.pending += mask.prices?.[j] ?? Number(mask.cost);
          if (!mask.keep[j]) {
            filters!.rejected++;
            continue;
          }
        }
        const a = accs[i]!;
        if (!ready && fault?.spec === i) {
          charges.pending += fault.price;
          throw fault.error;
        }
        charges.pending += argumentCosts[i] ?? 0;
        const v = spec.operand
          ? evalExpr(spec.operand, row, ready ? foldEnv : env, meter)
          : nullValue();
        const variable =
          replace &&
          (spec.plan === "sumDecimal" ||
            spec.plan === "avg" ||
            spec.plan === "min" ||
            spec.plan === "max");
        const before = variable ? accVariableBytes(a) : 0;
        foldAcc(a, v, meter);
        if (variable) grow(a, before);
      }
    }
    return admitted;
  }
  function settle(failedAt?: number) {
    // The enclosing loop already counts one transition per input per
    // aggregate. Settle only accepted transitions and reached expressions.
    let units =
      BigInt(charges.pending) - BigInt(filters?.rejected ?? 0) * COSTS.aggregateAccumulate;
    // An aborted window never reaches the enclosing batch debit. Count
    // its complete rows and the reached prefix of the failing input.
    if (failedAt !== undefined)
      units +=
        BigInt(failedAt * specs.length + charges.failedOperand + 1) * COSTS.aggregateAccumulate;
    charges.pending = 0;
    charges.active = false;
    return units;
  }
  return {
    create,
    start,
    apply,
    settle,
    states,
    callbacks,
    distinct,
    get memberships() {
      return memberships;
    },
    maxInputCost: charges.maxInputCost + BigInt(distinct) * COSTS.stateEntry,
  };
}
