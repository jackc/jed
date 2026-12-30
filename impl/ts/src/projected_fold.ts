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
  type SelectPlan,
  bindOrderedTransitions,
  decimalSumBytes,
  foldAcc,
  newAccFromSpec,
} from "./executor.ts";
import { HostBatch, bindOrderedFold } from "./host_batch.ts";
import { intEntryValue } from "./host_type.ts";
import { integerColumn } from "./integer_pipeline.ts";
import { payloadValue, type PayloadColumns, coefficientAt } from "./integer_cte.ts";
import type { ProjectedColumns } from "./integer_window.ts";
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
) {
  const ci = plan.rels[0]!.cte;
  const source = ci === undefined ? undefined : env.ctes.bindings[ci]!.source;
  const columns =
    producer?.columnTypes ?? (source?.kind === "query" ? source.plan.columnTypes : undefined);
  if (!columns || plan.groupExprs.length) return null;
  const types: ColType[] = new Array(columns.length);
  for (const [i, col] of columns.entries()) {
    if (!plan.relMasks[0]![i]) continue;
    const payload = payloads?.[i];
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
    if (streamed) {
      const t = types[c]!;
      if (t.kind !== "scalar" || !Number.isSafeInteger(Number(minOf(t.scalar)))) return null;
    }
  }
  const specs = plan.aggSpecs;
  const filters = specs.some((s) => s.filter)
    ? new AggregateFilters(specs, types, env.params)
    : undefined;
  if (filters?.masks.some((m) => m !== undefined && !m?.projected)) return null;
  const callbacks = HostBatch.forFold([], specs, env, types, filters);
  const grouped = !!plan.groupKeys.length;
  if (callbacks && !callbacks.bindCharges(specs, 0n, grouped, filters?.cost)) return null;
  const fold = callbacks
    ? callbacks.bindReduction(specs, types, env.params, undefined, input)
    : bindOrderedFold(specs, types, env.params, undefined, 0n, filters?.cost, undefined, input);
  if (fold?.kind !== "ordered") return null;
  const { charges, fill } = fold;
  const states: { accs: Acc[] }[] = [];
  function create() {
    states.push({ accs: specs.map((s) => newAccFromSpec(s, env.exec.session.timeZone)) });
  }
  let admitted = true;
  function grow(a: Acc, before: number) {
    if (!replace!(decimalSumBytes(a) - before)) admitted = false;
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
    const x = input.read(c, j);
    if (x === null) return nullValue();
    const body = payloads?.[c];
    if (body) return payloadValue(body, Number(x));
    const f = input.floats[c];
    if (f) return f.width === "f32" ? float32Value(Number(x)) : float64Value(Number(x));
    const t = types[c]!;
    return t.kind === "scalar" && t.host ? intEntryValue(t.host, BigInt(x)) : intValue(BigInt(x));
  };
  let complete = false;
  let end = 0;
  function start(columns: ProjectedColumns["columns"], count: number) {
    input.columns = columns;
    end = count;
    filters?.selectProjected(input, count);
    callbacks?.reset();
    complete = !fill || !count || fill(0, count, at, env, meter, undefined, null);
    charges.active = complete;
  }
  function apply(id: number, j: number) {
    const accs = states[id]!.accs;
    if (complete) transition(accs, j);
    else {
      // A lane can report a failed row or request context. Consume the
      // prefix it already answered before using the ordinary evaluator.
      // The masks still guard both the callback gather and the transition.
      callbacks!.setRow(j, at, end, env, meter);
      const row = types.map((_, c) => at(j, c));
      for (const [i, spec] of specs.entries()) {
        charges.failedOperand = i;
        const mask = filters?.masks[i];
        if (mask) {
          charges.pending += Number(mask.cost);
          if (!mask.keep[j]) {
            filters!.rejected++;
            continue;
          }
        }
        const a = accs[i]!;
        const v = spec.operand ? evalExpr(spec.operand, row, foldEnv, meter) : nullValue();
        const variable = replace && (spec.plan === "sumDecimal" || spec.plan === "avg");
        const before = variable ? decimalSumBytes(a) : 0;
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
  return { create, start, apply, settle, states, callbacks, maxInputCost: charges.maxInputCost };
}
