// Bind the immediate input once. Positions refer to the source, including
// after a filter compacts the selection. Stored, aliased and computed slots
// can all feed the same predicate, key reader or ordered transition.
import { type ColType, hostColType, scalarColType } from "./catalog.ts";
import { engineError } from "./errors.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { operatorCost } from "./eval.ts";
import { resolveUnfetchedSelf } from "./format.ts";
import type { EvalEnv, RExpr, SelectPlan } from "./executor.ts";
import {
  coefficientAt,
  type IntegerBlocks,
  type PayloadColumns,
  payloadValue,
} from "./integer_cte.ts";
import { INTEGER_BATCH, integerColumn, NULL_INTEGER } from "./integer_pipeline.ts";
import { decodeWindow } from "./integer_selection.ts";
import { bindCheckedSlot, checkedSlotType, ProjectedColumns } from "./integer_window.ts";
import { fixedInput } from "./pipeline_decimal.ts";
import { colAt, colAtNow, colIsNull, type PackedLeaf, type PNode } from "./pmap.ts";
import { postJoinFilter } from "./rewrite.ts";
import { bindProjectedTest } from "./span_filter.ts";
import { isText, maxOf, minOf } from "./types.ts";

type Filter = { bound: bigint; test: (j: number) => boolean };
type Frame = { types: ColType[]; input: ProjectedColumns };
function predicate(
  e: RExpr,
  frame: Frame,
  env: EvalEnv,
  cost: Float64Array,
  depth = 16,
): Filter | null {
  if (!depth) return null;
  if (e.kind === "and") {
    const left = predicate(e.lhs, frame, env, cost, depth - 1);
    const right = predicate(e.rhs, frame, env, cost, depth - 1);
    if (!left || !right) return null;
    const unit = operatorCost("and");
    return {
      bound: unit + left.bound + right.bound,
      test(j) {
        cost[0]! += Number(unit);
        return left.test(j) && right.test(j);
      },
    };
  }
  const mask = bindProjectedTest(e, frame.types, env.params, frame.input);
  if (!mask?.projected) return null;
  return {
    bound: mask.cost,
    test(j) {
      const pass = mask.projected!(frame.input, j);
      cost[0]! += mask.prices?.[j] ?? Number(mask.cost);
      return pass;
    },
  };
}

// A blocking plan decorates every input before the first group is
// admitted. Interleaving that work with transitions is safe only when
// each intermediate fits its declared type. Use a conservative bound
// on the magnitude, leaving a potentially failing phase to its owner.
function boundedMagnitude(e: RExpr, types: ColType[]): bigint | null {
  if (e.kind === "constInt") return e.value < 0n ? -e.value : e.value;
  if (e.kind === "column") {
    const type = types[e.index];
    return type?.kind === "scalar" && integerColumn(type) ? -minOf(type.scalar) : null;
  }
  const type = checkedSlotType(e);
  if (!type) return null;
  let bound: bigint;
  if (e.kind === "arith") {
    const x = boundedMagnitude(e.lhs, types);
    const y = boundedMagnitude(e.rhs, types);
    if (x === null || y === null) return null;
    if (e.op === "div" || e.op === "mod") {
      if (e.rhs.kind !== "constInt" || !y) return null;
      bound = e.op === "div" ? x / y : y - 1n;
    } else bound = e.op === "mul" ? x * y : x + y;
  } else if (e.kind === "cast" || e.kind === "neg") {
    const x = boundedMagnitude(e.operand, types);
    if (x === null) return null;
    bound = x;
  } else return null;
  return bound <= maxOf(type) ? bound : null;
}

export function bindAggregateInput(
  plan: SelectPlan,
  producers: SelectPlan[],
  sourceTypes: ColType[] | undefined,
  data: IntegerBlocks | null,
  blocking: boolean,
  mask: boolean[],
  env: EvalEnv,
  selected?: (i: number, block: ProjectedColumns["columns"], rows: Uint8Array, n: number) => void,
  selectedInput = false,
  joined?: PayloadColumns,
  validity?: boolean[],
) {
  const leaf = producers[0] ?? plan;
  const ci = leaf.rels[0]!.cte;
  const binding = ci === undefined ? undefined : env.ctes.bindings[ci]!.source;
  const columns = binding?.kind === "query" ? binding.plan.columnTypes : undefined;
  if ((!sourceTypes && !columns) || mask.filter(Boolean).length > 32) return null;
  const rows = new Uint8Array(INTEGER_BATCH);
  const source = new ProjectedColumns();
  source.rows = rows;
  const types: ColType[] = sourceTypes?.slice() ?? new Array(columns!.length);
  const readers: ((node: PNode, first: number, end: number, meter: Meter) => boolean)[] = [];
  const borrowed: number[] = [];
  let page: PNode | undefined;
  let base = 0;
  for (const [c, used] of mask.entries()) {
    if (!used) continue;
    if (validity?.[c]) {
      source.columns[c] = new Float64Array(INTEGER_BATCH);
      continue;
    }
    if (data || joined?.[c]) {
      if (data) {
        const col = columns![c]!;
        if (col.kind === "int") types[c] = scalarColType(col.ty);
        else if (col.kind === "host") types[c] = hostColType(col.t);
        else if (col.kind === "decimal" || col.kind === "text") types[c] = scalarColType(col.kind);
        else return null;
        borrowed.push(c);
      } else source.columns[c] = new Float64Array(INTEGER_BATCH);
      const lane = (data?.payloads ?? joined)?.[c];
      if (lane) {
        source.payload[c] = (j) => payloadValue(lane, source.columns[c]![rows[j]!]!);
        if (lane.kind === "decimal") {
          const read = (j: number) => {
            const pos = source.columns[c]![rows[j]!]!;
            return pos === NULL_INTEGER ? null : coefficientAt(lane, pos);
          };
          read.scale = lane.scale;
          source.decimals[c] = read;
        }
      } else if (!integerColumn(types[c])) return null;
      continue;
    }
    const t = types[c];
    if (t?.kind !== "scalar" || t.host?.storedValid) return null;
    const values = new Float64Array(INTEGER_BATCH);
    source.columns[c] = values;
    if (integerColumn(t)) {
      const slot = { col: c, values };
      readers.push(
        (node, first, end, meter) =>
          !!(node.packed && decodeWindow(node.packed, c, first, end, values, meter)) ||
          source.decodeExact(node, slot, first, end),
      );
      continue;
    }
    if (t.fixedDec && !t.host) {
      const slot = fixedInput(c, t.fixedDec.scale, t.fixedDec.width);
      if (!slot) return null;
      const read = (j: number) => {
        const v = slot.read(page!, base + rows[j]!);
        if (v === undefined) throw engineError("data_corrupted", "invalid fixed decimal slot");
        return v;
      };
      read.scale = slot.scale;
      source.decimals[c] = read;
    } else if (t.host ? t.host.cls !== "varbytes" : !isText(t.scalar)) return null;
    // COUNT reads presence only. An extremum requests the live value
    // at its own transition and retains only its winner.
    source.payload[c] = (j) => {
      const row = base + rows[j]!;
      const value = colAtNow(page!, row, c);
      if (value) return value;
      // A write may have copied a deferred inline handle from a page
      // into a decoded leaf. Its bytes are already resident. The scan
      // admission check excludes compressed and out-of-line bodies.
      const held = colAt(page!, row, c);
      if (held.kind === "unfetched" && held.ref.form === 0) return resolveUnfetchedSelf(held.ref);
      throw engineError("data_corrupted", "unavailable inline slot");
    };
    readers.push((node, first, end) => {
      for (let i = first; i < end; i++)
        values[i - first] = colIsNull(node, i, c) ? NULL_INTEGER : i;
      return true;
    });
  }
  let frame: Frame = { types, input: source };
  const stages: {
    filter: Filter | null;
    cost: Float64Array;
    emitCost: bigint;
    forward: (() => void)[];
    compute: { write: (j: number) => void; onError: () => bigint }[];
  }[] = [];
  let remaining = 32;
  for (const [i, p] of [...producers, plan].entries()) {
    if (p !== plan && (p.limit !== null || p.offset || p.deferredBoundInits)) return null;
    const cost = new Float64Array(INTEGER_BATCH + 1);
    const condition = !i && selectedInput ? null : i || data ? postJoinFilter(p) : p.filter;
    const filter = condition && predicate(condition, frame, env, cost);
    if (condition && !filter) return null;
    const forward: (() => void)[] = [];
    const compute: { write: (j: number) => void; onError: () => bigint }[] = [];
    const from = frame.input;
    const input = p === plan ? from : new ProjectedColumns();
    input.rows = rows;
    input.wide = source.wide;
    const output = p === plan ? frame.types.slice() : new Array<ColType>(p.projections.length);
    let emitCost = p === plan ? 0n : COSTS.rowProduced;
    const exprs = p === plan ? plan.groupExprs : p.projections;
    for (const [id, expr] of exprs.entries()) {
      const c = p === plan ? frame.types.length + id : id;
      if (expr.kind === "column") {
        const src = expr.index;
        output[c] = frame.types[src]!;
        input.payload[c] = from.payload[src];
        input.decimals[c] = from.decimals[src]!;
        forward.push(() => {
          input.columns[c] = from.columns[src];
        });
        continue;
      }
      const result = checkedSlotType(expr);
      const op = bindCheckedSlot(expr, frame.types, from);
      if (!op || !result || --remaining < 0) return null;
      if (blocking && boundedMagnitude(expr, frame.types) === null) return null;
      const values = new Float64Array(INTEGER_BATCH);
      input.columns[c] = values;
      output[c] = scalarColType(result);
      const prior = p === plan ? emitCost : emitCost - COSTS.rowProduced;
      compute.push({
        write: (j) => input.write(values, rows[j]!, op.read(j)),
        onError: () => prior + op.reached(),
      });
      emitCost += op.cost;
    }
    stages.push({ filter, cost, emitCost, forward, compute });
    frame = { types: output, input };
  }
  // Grouping requires either exact integer slots or ordinals bound to
  // payload readers by the common consumer. A page offset alone cannot
  // supply content equality.
  if (
    plan.groupKeys.some(
      (c) =>
        !integerColumn(frame.types[c]) && !((data?.payloads || joined) && frame.input.payload[c]),
    )
  )
    return null;
  const counts = new Uint16Array(stages.length + 1);
  const passed = new Uint16Array(INTEGER_BATCH);
  const values = frame.input.columns;
  function prefix(j: number) {
    const n = rows[j]! + 1;
    const reached = new Uint16Array(counts.length);
    for (let i = 0; i < n; i++) reached[passed[i]!]!++;
    for (let i = stages.length - 1; i >= 0; i--) reached[i]! += reached[i + 1]!;
    return reached;
  }
  // A failure in a later projection must not cross an earlier callback.
  // Stop computing there and finish only the positions preceding it.
  const fault: { error?: unknown; units: bigint } = { units: 0n };
  function run(
    _packed: PackedLeaf | undefined,
    block: (Float64Array | undefined)[] | undefined,
    first: number,
    end: number,
    meter: Meter,
    node?: PNode | null,
  ) {
    // Discard the previous fold's private callback scratch slots.
    frame.input.columns = values;
    let n = end - first;
    if (block) {
      for (const c of borrowed) source.columns[c] = block[c]!;
    } else if (node) {
      page = node;
      base = first;
      for (const decode of readers) if (!decode(node, first, end, meter)) return -1;
    }
    counts[0] = n;
    for (let i = 0; i < n; i++) rows[i] = i;
    passed.fill(0, 0, n);
    for (const [i, s] of stages.entries()) {
      s.cost[0] = 0;
      const filter = s.filter;
      if (filter) {
        let k = 0;
        for (let j = 0; j < n; j++) {
          if (filter.test(j)) rows[k++] = rows[j]!;
          s.cost[j + 1] = s.cost[0]!;
        }
        s.cost[0] = 0;
        n = k;
      }
      if (selected && block) selected(i, block, rows, n);
      for (const assign of s.forward) assign();
      let j = 0,
        k = 0;
      try {
        for (; j < n; j++) {
          for (k = 0; k < s.compute.length; k++) s.compute[k]!.write(j);
          passed[rows[j]!] = i + 1;
        }
      } catch (error) {
        fault.error = error;
        fault.units = s.compute[k]!.onError();
        // Keep the stage input prefix too, including rejected rows.
        counts.set(prefix(j));
        n = j;
      }
      counts[i + 1] = n;
    }
    return n;
  }
  return {
    source,
    ...frame,
    stages,
    counts,
    rows,
    values,
    prefix,
    run,
    fault,
    aliases: undefined,
    release() {
      page = undefined;
    },
  };
}
