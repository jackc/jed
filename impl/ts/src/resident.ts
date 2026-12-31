// Column position readers for the resident part of bounded execution.
// The caller rewinds a declined attempt before opening any scratch files.
import { chargeOrderInput } from "./key_meter.ts";
import { cancellationCheckpoint } from "./cancel.ts";
import type { ColType } from "./catalog.ts";
import { COSTS, MEMORY_ENTRY, MEMORY_ROW, MEMORY_VALUE } from "./costs.ts";
import type { Meter } from "./cost.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import { decimalCmpWork, operatorCost, varlenCompareCost, varlenCompareWork } from "./eval.ts";
import { buildPositionHash } from "./join_keys.ts";
import {
  encodeTypedKey,
  finalizeAcc,
  foldSmallDecimal,
  packedStateBytes,
  projectedDistinctOrder,
  type Acc,
  type Emitter,
  type EvalEnv,
  type SelectPlan,
  type RExpr,
} from "./executor.ts";
import { orderedPositions } from "./group_output.ts";
import { layoutInClass } from "./host_type.ts";
import type { ByteBody } from "./integer_cte.ts";
import {
  INTEGER_BATCH,
  integerColumn,
  IntegerInputs,
  integerPredicate,
  NULL_INTEGER,
} from "./integer_pipeline.ts";
import { payloadBytes } from "./memsize.ts";
import { bindPredicate, bindTextTest, TextSlot } from "./pipeline_text.ts";
import {
  colAtNow,
  colIsNull,
  compareBytes,
  unboundedBound,
  type KeyBound,
  type PNode,
} from "./pmap.ts";
import { fixedInput, decimalPayload } from "./pipeline_decimal.ts";
import { joinOn, postJoinFilter, pushedFilter, whereContradiction } from "./rewrite.ts";
import { readLeafColumnSteps } from "./span_filter.ts";
import type { Row, TableStore } from "./storage.ts";
import { compareInteger } from "./typed_positions.ts";
import { ByteGroupSlot } from "./typed_group_keys.ts";
import {
  isBool,
  isFloat,
  isBytesCarrier,
  isDecimal,
  isInteger,
  isText,
  isVarbytesCarrier,
} from "./types.ts";
import { type Value, intValue, nullValue } from "./value.ts";

export function width(n: number) {
  return MEMORY_ROW + n * MEMORY_VALUE;
}
function value(x: number) {
  return x === NULL_INTEGER ? nullValue() : intValue(BigInt(x));
}
export class Budget {
  // Consumers share the selected access, independently of whether it
  // supplies a hash build, a probe driver or an intermediate input.
  sources?: (((prior: number) => Steps<Input | null>) | undefined)[];
  bounds?: (KeyBound | undefined)[];
  readonly examined: number[];
  readonly emitted: number[];
  joinedRows = 0;
  filteredRows = 0;
  output = 0;
  first = 0n;
  second = 0n;
  joined = 0n;
  filtered = 0n;
  distinct = 0n;
  held = 0;
  // Independently admitted spools still live during this phase. Their
  // combined size counts against the query, not one spool's work budget.
  prior = 0;
  readonly work: number;
  readonly meter: Meter;
  constructor(work: number, meter: Meter, relations = 2) {
    this.work = work;
    this.meter = meter;
    this.examined = new Array(relations).fill(0);
    this.emitted = new Array(relations).fill(0);
  }
  phase(...parts: number[]) {
    let n = this.prior;
    for (const bytes of parts) {
      if (this.work && bytes > this.work) return false;
      n += bytes;
    }
    if (n <= this.held) return true;
    if (!this.meter.query.tryReserve(n - this.held)) return false;
    this.held = n;
    return true;
  }
  emit(bytes: number, plan: SelectPlan, n: number, make: (i: number) => Row): Emitter {
    this.output = n;
    this.meter.releaseQuery(this.held);
    const charge = this.meter.stateCharge();
    charge.reserveDirect(bytes);
    const start = Math.min(n, Number(plan.offset ?? 0n));
    const end = Math.min(n, start + Number(plan.limit ?? BigInt(n)));
    let i = start;
    return {
      rows: [],
      start: 0,
      end: end - start,
      mode: "sorted",
      sortedIdentity: plan.distinct,
      sorted: { next: () => (i < end ? make(i++) : null), close: () => charge.releaseAll() },
    };
  }
}
export class Input {
  cols: number[][];
  // A dynamic probe can overwrite its slots as soon as a prefix has
  // taken its own references. Bodies never point into a page or cursor.
  bodies: ((ByteBody | undefined)[] | undefined)[] = [];
  sizes: number[] = [];
  n = 0;
  keys: { value: Value; frame: Uint8Array; payload: number }[] = [];
  payload = 0;
  extra(i: number) {
    if (!this.payload) return 0;
    return this.sizes[i] ?? this.keys[i]?.payload ?? 0;
  }
  appendBody(c: number, body: ByteBody) {
    this.bodies[c] ??= [];
    this.bodies[c]![this.n] = body;
  }
  // A dynamic scan overwrites every demanded numeric slot and every
  // size in [0,n). A NULL body leaves a hole, so always clear references.
  resetProbe() {
    this.n = 0;
    this.payload = 0;
    for (const col of this.bodies) if (col) col.length = 0;
  }
  truncate(n = 0, payload = 0) {
    this.n = n;
    this.payload = payload;
    for (const col of this.cols) if (col.length) col.length = n;
    for (const col of this.bodies) if (col) col.length = n;
    if (this.sizes.length) this.sizes.length = n;
  }
  move(i: number, j: number) {
    for (const col of this.cols) if (col.length) col[j] = col[i]!;
    for (const col of this.bodies) if (col) col[j] = col[i];
    if (this.sizes.length) this.sizes[j] = this.sizes[i]!;
  }
  value(c: number, i: number) {
    if (this.framedKey === c) return this.keys[i]?.value ?? nullValue();
    return value(this.get(c, i));
  }
  readonly framedKey: number | undefined;
  constructor(w: number, framedKey?: number) {
    this.framedKey = framedKey;
    this.cols = Array.from({ length: w }, () => []);
  }
  get bytes() {
    return this.n * width(this.cols.length) + this.payload;
  }
  get(c: number, i: number) {
    return this.cols[c]![i] ?? NULL_INTEGER;
  }
}
type Store = (ri: number) => TableStore;

export function joinBodyColumn(t: ColType) {
  return (
    t.kind === "scalar" &&
    (t.host ? t.host.cls === "varbytes" && !t.host.inline && !t.host.storedValid : isText(t.scalar))
  );
}

export function joinBodyKey(t: ColType | undefined) {
  return (
    t?.kind === "scalar" &&
    joinBodyColumn(t) &&
    (!t.host || (isVarbytesCarrier(t.scalar) && t.host.comparable && !t.host.customKey))
  );
}

// Presence is a separate capability from comparison. A fixed decimal
// also owes its logical coefficient bytes when retained.
export function joinValidity(t: ColType) {
  return (
    t.kind === "scalar" &&
    !t.host?.storedValid &&
    (isFloat(t.scalar) || isBool(t.scalar) || (!!t.fixedDec && !t.host))
  );
}

// Bind the same inline readers for scans, point lookups and fetched
// index hits. A validity slot never needs the actual numeric value.
export function bodyReader(types: ColType[], mask: boolean[]) {
  const slots = types.flatMap<TextSlot | ByteGroupSlot>((t, c) => {
    if (!mask[c] || t.kind !== "scalar" || !joinBodyColumn(t)) return [];
    return t.host ? new ByteGroupSlot(c, t.host, t.hostWidth ?? 0) : new TextSlot(c);
  });
  const coefficients = types.flatMap((t, c) =>
    mask[c] && t.kind === "scalar" && t.fixedDec
      ? [fixedInput(c, t.fixedDec.scale, t.fixedDec.width)]
      : [],
  );
  if (!slots.length && !coefficients.length) return null;
  function coefficientBytes(node: PNode, i: number) {
    let size = 0;
    for (const slot of coefficients) {
      const x = slot?.read(node, i);
      if (x === undefined) return -1;
      if (x !== null) size += decimalPayload(x);
    }
    return size;
  }
  const encoder = new TextEncoder();
  return {
    text: types.map((_, c) =>
      slots.find((s): s is TextSlot => s.col === c && s instanceof TextSlot),
    ),
    read(node: PNode, i: number) {
      let size = coefficientBytes(node, i);
      if (size < 0) return -1;
      for (const slot of slots) {
        if (!slot.read(node, i)) return -1;
        if (!slot.missing) size += slot.end - slot.start;
      }
      return size;
    },
    // A fetched candidate can contain a compressed or overflow body.
    // Resolve only that cell, keeping the scan's original logical units.
    *resolve(node: PNode, i: number): Steps<number> {
      let size = coefficientBytes(node, i);
      if (size < 0) return -1;
      for (const slot of slots) {
        if (!slot.read(node, i)) {
          const value = yield* readLeafColumnSteps(node, i, slot.col);
          if (value.kind === "text" && slot instanceof TextSlot) {
            slot.buf = encoder.encode(value.text);
            slot.start = 0;
            slot.end = slot.buf.length;
            if (!slot.validate()) return -1;
          } else if (value.kind === "host" && value.body && slot instanceof ByteGroupSlot) {
            slot.buf = value.body;
            slot.start = 0;
            slot.end = value.body.length;
          } else return -1;
        }
        if (!slot.missing) size += slot.end - slot.start;
      }
      return size;
    },
    append(input: Input, size: number) {
      for (const slot of slots) {
        if (!slot.missing) {
          const bytes = new Uint8Array(slot.buf.subarray(slot.start, slot.end));
          input.appendBody(slot.col, { bytes, points: slot instanceof TextSlot ? slot.points : 0 });
        }
        slot.release();
      }
      input.sizes[input.n] = size;
      input.payload += size;
    },
  };
}

// A full scan and an index lookup can supply different readers for
// the same local predicate. Evaluate it over the live input slots,
// before copying any surviving bodies into the candidate buffer.
export function joinFilter(
  filter: RExpr,
  text: (TextSlot | undefined)[],
  params: Value[],
  reader: (c: number) => ((node: PNode, i: number) => number | bigint | null) | undefined,
  m: Meter,
) {
  const work = { units: 0n, decimal: 0, textBytes: 0 };
  const test = bindPredicate(filter, text, work, (e) => {
    const v = e.kind === "compare" && e.rhs.kind === "param" ? params[e.rhs.index] : undefined;
    const pred = integerPredicate(
      v?.kind === "int" && e.kind === "compare"
        ? { ...e, rhs: { kind: "constInt", value: v.int } }
        : e,
    );
    const read = pred && reader(pred.lhs.index);
    if (!pred || !read) return null;
    return (node, i) => {
      const value = read(node!, i);
      const raw = value === null ? NULL_INTEGER : Number(value);
      if (raw !== NULL_INTEGER && !Number.isSafeInteger(raw)) return null;
      work.units += pred.cost;
      return pred.test(raw);
    };
  });
  if (!test) return null;
  return (node: PNode, i: number) => {
    work.units = 0n;
    const pass = test(node, i);
    m.charge(work.units);
    return pass;
  };
}

export function* read(
  plan: SelectPlan,
  ri: number,
  env: Pick<EvalEnv, "ctes" | "params">,
  storeAt: Store,
  b: Budget,
  prior: number,
  framedKey?: number,
  typed = false,
): Steps<Input | null> {
  const rel = plan.rels[ri]!,
    m = b.meter;
  const source = typed && b.sources?.[ri];
  if (source) return yield* source(prior);
  const range = typed && b.bounds?.[ri];
  if (
    rel.srf ||
    rel.lateral ||
    rel.derived ||
    plan.phys.relINLBounds[ri] ||
    (plan.phys.relBounds[ri] && !range)
  )
    return null;
  const mask = plan.relMasks[ri]!,
    data = new Input(rel.colCount, framedKey);
  const f = pushedFilter(plan, ri).local;
  const test = f && integerPredicate(f);
  if (f && !test && !typed) return null;
  if (framedKey !== undefined && (rel.cte !== undefined || !mask[framedKey] || f)) return null;
  if (rel.cte !== undefined) {
    const d = env.ctes.buffers[rel.cte]!;
    if (Array.isArray(d) || d.floats || d.payloads || f || !b.phase(prior, d.rowBytes * d.length))
      return null;
    const cost = COSTS.cteScanRow * BigInt(d.length);
    m.charge(cost);
    for (const block of d.blocks) {
      m.guard();
      if (shouldCooperate(block[0]!.length)) yield COOPERATE;
      for (let c = 0; c < block.length; c++) if (mask[c]) data.cols[c]!.push(...block[c]!);
    }
    data.n = d.length;
    b.examined[ri] = b.emitted[ri] = d.length;
    return data;
  }
  const store = storeAt(ri),
    types = store.columnTypes(),
    inputs = new IntegerInputs(types, null, []);
  const readers: { out: number[]; get: ReturnType<IntegerInputs["column"]> }[] = [];
  let variable = false;
  for (const [c, t] of types.entries()) {
    if (!mask[c]) continue;
    if (c === framedKey) {
      if (t.kind !== "scalar") return null;
      if (t.host ? !isBytesCarrier(t.scalar) && !isVarbytesCarrier(t.scalar) : !t.fixedDec)
        return null;
      continue;
    }
    if (typed && joinBodyColumn(t)) {
      variable = true;
      continue;
    }
    if (typed && joinValidity(t)) {
      variable ||= t.kind === "scalar" && !!t.fixedDec;
      readers.push({
        out: data.cols[c]!,
        get: (node, i) => (colIsNull(node!, i, c) ? NULL_INTEGER : 1),
      });
      continue;
    }
    if (!integerColumn(t) || (!typed && t.kind === "scalar" && t.host)) return null;
    readers.push({ out: data.cols[c]!, get: inputs.column(c) });
  }
  const bodies = variable ? bodyReader(types, mask) : null;
  const condition =
    f && !test
      ? joinFilter(
          f,
          bodies?.text ?? [],
          env.params,
          (c) => (mask[c] && integerColumn(types[c]) ? inputs.column(c) : undefined),
          m,
        )
      : null;
  if (f && !test && !condition) return null;
  const row = width(rel.colCount);
  if (test && !integerColumn(types[test.lhs.index])) return null;
  const pred = test && inputs.column(test.lhs.index);
  const bound = range || unboundedBound(),
    u = yield* store.overlapScanUnitsSteps(bound, mask);
  if (bodies && (u.slabs || u.pages !== store.overlapNodeCount(bound))) return null;
  m.charge(
    COSTS.pageRead * BigInt(u.pages) +
      COSTS.valueDecompress * BigInt(u.slabs) +
      COSTS.indexFetch * BigInt(store.pointFetches(bound)),
  );
  const unit = COSTS.storageRowRead + (test?.cost ?? 0n);
  let failed = false;
  yield* store
    .scanRowsStepsIter(bound, false)
    .foldPrefixSteps(INTEGER_BATCH, (node, first, end) => {
      b.examined[ri]! += end - first;
      const cost = unit * BigInt(end - first);
      m.charge(cost);
      m.guard();
      for (let i = first; i < end; i++) {
        const size = bodies?.read(node, i) ?? 0;
        if (size < 0) {
          failed = true;
          return false;
        }
        if (test && pred) {
          const v = pred(node, i);
          if (Number.isNaN(v)) {
            failed = true;
            return false;
          }
          if (!test.test(v)) continue;
        }
        if (condition) {
          const pass = condition(node, i);
          if (pass === null) {
            failed = true;
            return false;
          }
          if (!pass) continue;
        }
        if (framedKey !== undefined) {
          const v = colAtNow(node, i, framedKey);
          if (!v) {
            failed = true;
            return false;
          }
          const payload = payloadBytes(v);
          let frame = new Uint8Array(0);
          if (v.kind !== "null") {
            const part = encodeTypedKey(plan.phys.hashJoin!.keys[0]!.type, v, null);
            frame = new Uint8Array(4 + part.length);
            new DataView(frame.buffer).setUint32(0, part.length);
            frame.set(part, 4);
          }
          data.keys.push({ value: v, payload, frame });
          data.payload += payload;
        }
        if (!b.phase(prior, (data.n + 1) * row + data.payload + size)) {
          failed = true;
          return false;
        }
        bodies?.append(data, size);
        data.n++;
        for (const r of readers) {
          const v = r.get(node, i);
          if (Number.isNaN(v)) {
            failed = true;
            return false;
          }
          r.out.push(v);
        }
      }
      return true;
    });
  b.emitted[ri] = data.n;
  return failed ? null : data;
}

export function* residentSteps(
  plan: SelectPlan,
  env: EvalEnv,
  m: Meter,
  store: Store,
  work: number,
  accs: Acc[],
  record: (b: Budget) => void,
): Steps<Emitter | null> {
  if (
    plan.phys.joinPkOrdered ||
    whereContradiction(plan) ||
    plan.hasWindow ||
    plan.distinctOn ||
    plan.having ||
    plan.groupKeys.length ||
    plan.groupingSpecs.length ||
    plan.orderExprs.length ||
    plan.order.some((k) => k.collation)
  )
    return null;
  const mark = m.mark(),
    b = new Budget(work, m);
  const result =
    plan.rels.length === 1 && !postJoinFilter(plan)
      ? yield* distinct(plan, env, store, b, plan.isAgg ? MEMORY_ENTRY + packedStateBytes(accs) : 0)
      : plan.rels.length === 2 && plan.phys.hashJoin && !plan.distinct
        ? yield* join(plan, env, store, b, accs)
        : null;
  if (!result) m.rewind(mark);
  else record(b);
  return result;
}

function* distinct(
  plan: SelectPlan,
  env: EvalEnv,
  store: Store,
  b: Budget,
  state: number,
): Steps<Emitter | null> {
  const count = plan.isAgg,
    m = b.meter;
  let c: number;
  if (count) {
    const s = plan.aggSpecs[0];
    if (
      plan.distinct ||
      plan.aggSpecs.length !== 1 ||
      !s?.distinct ||
      s.plan !== "count" ||
      s.filter ||
      s.order ||
      plan.groupSets.length !== 1 ||
      plan.order.length ||
      s.operand?.kind !== "column"
    )
      return null;
    c = s.operand.index;
  } else {
    const p = plan.projections[0];
    if (
      !plan.distinct ||
      (plan.order.length && !projectedDistinctOrder(plan)) ||
      plan.projections.length !== 1 ||
      p?.kind !== "column"
    )
      return null;
    c = p.index;
  }
  const input = yield* read(plan, 0, env, store, b, 0);
  b.first = m.accrued;
  if (!input || !b.phase(input.bytes, input.bytes)) return null;
  const seen = new Set<number>(),
    values: number[] = [];
  const entry = MEMORY_ENTRY + (count ? 3 : 1) * MEMORY_VALUE;
  const keys = count ? MEMORY_ROW : 0;
  for (let i = 0; i < input.n; i++) {
    if ((i & 255) === 0) cancellationCheckpoint();
    if (shouldCooperate()) yield COOPERATE;
    if (count) {
      m.guard();
      m.charge(COSTS.aggregateAccumulate);
      m.guard();
    }
    const x = input.get(c, i);
    if ((count && x === NULL_INTEGER) || seen.has(x)) continue;
    m.charge(COSTS.stateEntry);
    seen.add(x);
    if (!count) values.push(x);
    if (!b.phase(input.bytes, state, keys, entry * seen.size, width(1) * values.length))
      return null;
  }
  if (count) {
    if (!b.phase(input.bytes, state, keys, entry * seen.size, width(1))) return null;
    values.push(seen.size);
  }
  const out = width(1) * values.length;
  b.distinct = m.accrued;
  chargeOrderInput(m, plan, values.length);
  const k = plan.order[0];
  if (k) {
    if (!b.phase(out, out)) return null;
    values.sort((x, y) => compareInteger(x, y, k));
  }
  return b.emit(out, plan, values.length, (i) => [value(values[i]!)]);
}

// As in evalFilter, stop at the first NULL or FALSE conjunct.
// No temporary joined row is needed for a failed pair.
type Test = (l: number, r: number) => boolean | null;
export type ReadBody = (c: number) => (l: number, r: number) => ByteBody | undefined;
export function condition(
  expr: RExpr,
  a: Input,
  z: Input,
  split: number,
  m: Meter,
  types?: ColType[],
): Test | null {
  return columnCondition(
    expr,
    m,
    (c) => (c < split ? (l) => a.get(c, l) : (_, r) => z.get(c - split, r)),
    (c) => (c < split ? (l) => a.bodies[c]?.[l] : (_, r) => z.bodies[c - split]?.[r]),
    types,
  );
}

export function columnCondition(
  expr: RExpr,
  m: Meter,
  column: (c: number) => (l: number, r: number) => number,
  body: ReadBody,
  types?: ColType[],
  qualifier = true,
  depth = 64,
): Test | null {
  if (!depth) return null;
  if (expr.kind === "and" || expr.kind === "or") {
    const or = expr.kind === "or";
    const qual = qualifier && !or;
    const lhs = columnCondition(expr.lhs, m, column, body, types, qual, depth - 1),
      rhs = columnCondition(expr.rhs, m, column, body, types, qual, depth - 1);
    if (!lhs || !rhs) return null;
    const unit = operatorCost(expr.kind);
    return (l, r) => {
      m.guard();
      m.charge(unit);
      const x = lhs(l, r);
      // Only top-level filter conjuncts can skip a NULL left input.
      // Under OR, preserve the exact three-valued evaluation order.
      if (x === or || (qual && x === null)) return x;
      const y = rhs(l, r);
      return x === null && y !== or ? null : y;
    };
  }
  if (expr.kind !== "compare" || expr.collation) return null;
  const op = expr.op,
    unit = operatorCost(op);
  const a = expr.lhs,
    z = expr.rhs;
  const ta = a.kind === "column" ? types?.[a.index] : undefined;
  const tz = z.kind === "column" ? types?.[z.index] : undefined;
  if ((ta && !integerColumn(ta)) || (tz && !integerColumn(tz))) {
    const cmp = bindTextTest(expr, []);
    const t = cmp && types?.[cmp.col];
    if (cmp && t?.kind === "scalar" && !t.host && isText(t.scalar)) {
      const read = body(cmp.col);
      const slot = new TextSlot(cmp.col);
      return (l, r) => {
        m.guard();
        m.charge(unit);
        m.guard();
        const x = read(l, r);
        if (!x) return null;
        m.charge(varlenCompareCost(Math.max(0, Math.min(cmp.width, x.points) - 1)));
        m.guard();
        slot.buf = x.bytes;
        slot.end = x.bytes.length;
        slot.missing = false;
        const pass = cmp.test(slot);
        return pass === 2 ? null : pass === 1;
      };
    }
    if (
      a.kind !== "column" ||
      z.kind !== "column" ||
      ta?.kind !== "scalar" ||
      !joinBodyKey(ta) ||
      !joinBodyKey(tz)
    )
      return null;
    const left = body(a.index),
      right = body(z.index),
      text = !ta.host;
    return (l, r) => {
      m.guard();
      m.charge(unit);
      m.guard();
      const x = left(l, r),
        y = right(l, r);
      if (!x || !y) return null;
      const shorter = text
        ? Math.min(x.points, y.points)
        : Math.min(x.bytes.length, y.bytes.length);
      m.charge(varlenCompareCost(Math.max(0, shorter - 1)));
      m.guard();
      return compare(compareBytes(x.bytes, y.bytes), 0);
    };
  }
  function operand(e: RExpr) {
    if (e.kind === "constInt") {
      const x = Number(e.value);
      return Number.isSafeInteger(x) ? () => x : null;
    }
    return e.kind === "column" ? column(e.index) : null;
  }
  const lhs = operand(a),
    rhs = operand(z);
  if (!lhs || !rhs) return null;
  return (l, r) => {
    m.guard();
    m.charge(unit);
    m.guard();
    const x = lhs(l, r),
      y = rhs(l, r);
    return x === NULL_INTEGER || y === NULL_INTEGER ? null : compare(x, y);
  };
  function compare(x: number, y: number) {
    switch (op) {
      case "eq":
        return x === y;
      case "ne":
        return x !== y;
      case "lt":
        return x < y;
      case "le":
        return x <= y;
      case "gt":
        return x > y;
      case "ge":
        return x >= y;
      default:
        throw new Error("unexpected comparison");
    }
  }
}

function* join(
  plan: SelectPlan,
  env: EvalEnv,
  store: Store,
  b: Budget,
  accs: Acc[],
): Steps<Emitter | null> {
  if (
    plan.isAgg &&
    (plan.groupSets.length !== 1 ||
      plan.order.length ||
      !plan.aggSpecs.every(
        (s) =>
          !s.distinct &&
          !s.filter &&
          !s.order &&
          (s.plan === "countStar" ||
            (s.operand?.kind === "column" &&
              (s.plan === "count" ||
                s.plan === "sumInt" ||
                s.plan === "sumDecimal" ||
                s.plan === "min" ||
                s.plan === "max"))),
      ))
  )
    return null;
  const matches = yield* hashPositions(plan, env, store, b);
  if (!matches) return null;
  const { n, filtered, get, fill, left, right } = matches;
  if (plan.isAgg) return yield* foldMatches(plan, b, accs, filtered, n, get);
  chargeOrderInput(b.meter, plan, n);
  const out = filtered + n * plan.order.length * MEMORY_VALUE;
  if (plan.order.length && !b.phase(out, out)) return null;
  const end = Math.min(n, Number(plan.limit ?? BigInt(n)) + Number(plan.offset ?? 0n));
  const positions =
    plan.order.length && end
      ? yield* orderedPositions(n, end, (i, j) => {
          for (const k of plan.order) {
            const d = compareInteger(get(i, k.idx), get(j, k.idx), k);
            if (d) return d;
          }
          return i - j;
        })
      : null;
  return b.emit(out, plan, n, (i) => {
    const p = positions ? positions[i]! : i;
    return fill([], left[p]!, right[p]!);
  });
}

// At the last edge a binary join owns position pairs and a multiway
// prefix owns gathered columns. Apply the same final WHERE to either
// representation after NULL extension. Count all matches at the join,
// then copy only selected positions into the logical survivor spool.
export function* selectedMatches(
  plan: SelectPlan,
  b: Budget,
  input: Input,
  joined: number,
  types?: ColType[],
  pair?: { other: Input; left: number[]; right: number[] },
) {
  const split = input.cols.length;
  const row = width(split + (pair?.other.cols.length ?? 0));
  const get = pair
    ? (i: number, c: number) =>
        c < split ? input.get(c, pair.left[i]!) : pair.other.get(c - split, pair.right[i]!)
    : (i: number, c: number) => input.get(c, i);
  const body = pair
    ? (i: number, c: number) =>
        c < split
          ? input.bodies[c]?.[pair.left[i]!]
          : pair.other.bodies[c - split]?.[pair.right[i]!]
    : (i: number, c: number) => input.bodies[c]?.[i];
  let n = pair?.left.length ?? input.n;
  let filtered = joined;
  b.joined = b.meter.accrued;
  b.joinedRows = n;
  const residual = postJoinFilter(plan);
  if (residual) {
    const test = columnCondition(
      residual,
      b.meter,
      (c) => (i) => get(i, c),
      (c) => (i) => body(i, c),
      types,
    );
    if (!test) return null;
    n = 0;
    let payload = 0;
    for (let i = 0; i < b.joinedRows; i++) {
      if ((i & 255) === 0) cancellationCheckpoint();
      if (shouldCooperate()) yield COOPERATE;
      if (!test(i, 0)) continue;
      if (pair) {
        const l = pair.left[i]!,
          r = pair.right[i]!;
        payload += input.extra(l) + pair.other.extra(r);
        pair.left[n] = l;
        pair.right[n] = r;
      } else {
        payload += input.extra(i);
        if (i !== n) input.move(i, n);
      }
      n++;
    }
    if (pair) pair.left.length = pair.right.length = n;
    else input.truncate(n, payload);
    filtered = row * n + payload;
  }
  b.filtered = b.meter.accrued;
  b.filteredRows = n;
  if (b.work && !b.phase(joined, filtered)) return null;
  return { n, filtered, get, body };
}

// Preserve candidate order and the existing framed hash for every
// consumer. A typed reader can keep the carrier of a registered key.
export function* hashPositions(
  plan: SelectPlan,
  env: Pick<EvalEnv, "ctes" | "params">,
  store: Store,
  b: Budget,
  types?: ColType[],
) {
  const typed = !!types;
  const hp = plan.phys.hashJoin!,
    key = hp.keys[0]!,
    edge = plan.joins[0]!,
    m = b.meter;
  const driver = plan.phys.relationOrder[0] ?? 0,
    inner = 1 - driver;
  if (
    (!typed && hp.keys.length !== 1) ||
    plan.joins.length !== 1 ||
    edge.kind === "right" ||
    edge.kind === "full"
  )
    return null;
  const ty = key.type.kind === "scalar" ? key.type.scalar : null;
  const decimal = ty !== null && isDecimal(ty);
  const binary =
    key.type.kind === "host" &&
    key.type.entry?.customKey === false &&
    (layoutInClass(key.type.layout, "bytes") || layoutInClass(key.type.layout, "varbytes"));
  const framed = !typed && (decimal || binary);
  const onExpr = joinOn(plan, 0),
    residual = postJoinFilter(plan);
  const columns: (number | undefined)[] = [];
  if (framed) {
    // The canonical bucket proves exactly this one equality.
    if (
      residual ||
      onExpr?.kind !== "compare" ||
      onExpr.op !== "eq" ||
      onExpr.lhs.kind !== "column" ||
      onExpr.rhs.kind !== "column"
    )
      return null;
    const x = onExpr.lhs.index,
      y = onExpr.rhs.index;
    if (
      !((x === key.left && y === key.right) || (x === key.right && y === key.left)) ||
      plan.order.some((k) => k.idx === x || k.idx === y) ||
      plan.aggSpecs.some(
        (s) => s.operand?.kind === "column" && (s.operand.index === x || s.operand.index === y),
      )
    )
      return null;
    columns[driver] = key.left - plan.rels[driver]!.offset;
    columns[inner] = key.right - plan.rels[inner]!.offset;
  } else if (!typed && (ty === null || !isInteger(ty))) return null;
  const a = yield* read(plan, 0, env, store, b, 0, columns[0], typed);
  if (!a) return null;
  b.first = m.accrued;
  const z = yield* read(plan, 1, env, store, b, a.bytes, columns[1], typed);
  if (!z) return null;
  b.second = m.accrued - b.first;
  const probe = driver ? z : a,
    build = driver ? a : z;
  const split = plan.rels[1]!.offset,
    w = split + plan.rels[1]!.colCount;
  const on = onExpr && condition(onExpr, a, z, split, m, types);
  if (onExpr && !on) return null;
  const row = width(w),
    buildRow = width(build.cols.length),
    running = b.work ? row * probe.n + probe.payload : a.bytes + z.bytes;
  if (b.work && !b.phase(a.bytes, z.bytes, running)) return null;
  const table = yield* buildPositionHash(
    hp,
    probe,
    plan.rels[driver]!.offset,
    build,
    plan.rels[inner]!.offset,
    running,
    b,
    b.work ? build.bytes : 0,
  );
  if (!table) return null;
  const { bytes } = table;
  const left: number[] = [],
    right: number[] = [];
  function push(i: number, j: number) {
    left.push(driver ? j : i);
    right.push(driver ? i : j);
  }
  function fill(out: Row, l: number, r: number) {
    for (let c = 0; c < w; c++) out[c] = c < split ? a!.value(c, l) : z!.value(c - split, r);
    return out;
  }
  let joined = 0;
  for (let i = 0; i < probe.n; i++) {
    if (shouldCooperate()) yield COOPERATE;
    const bucket = table.probe(i),
      before = left.length;
    if (bucket) {
      let candidates = 0;
      for (const j of bucket) {
        if (shouldCooperate()) yield COOPERATE;
        m.guard();
        m.charge(table.verify(j));
        if (b.work && table.equal(i, j)) candidates += buildRow + build.extra(j);
      }
      if (!b.phase(running, bytes, candidates, joined)) return null;
      for (const j of bucket) {
        if (shouldCooperate()) yield COOPERATE;
        if (!table.equal(i, j)) continue;
        if (framed) {
          m.guard();
          m.charge(operatorCost("eq"));
          m.guard();
          const l = probe.keys[i]!.value;
          const r = build.keys[j]!.value;
          m.charge(
            decimal
              ? COSTS.decimalWork * BigInt(decimalCmpWork(l, r) - 1)
              : varlenCompareCost(varlenCompareWork(l, r) - 1),
          );
          m.guard();
        } else if (on && !on(driver ? j : i, driver ? i : j)) continue;
        joined += row + probe.extra(i) + build.extra(j);
        if (!b.phase(running, bytes, candidates, joined)) return null;
        push(i, j);
      }
    }
    if (edge.kind === "left" && before === left.length) {
      joined += row + probe.extra(i);
      if (!b.phase(running, bytes, joined)) return null;
      push(i, -1);
    }
  }
  table.clear();
  const selected = yield* selectedMatches(plan, b, a, joined, types, { other: z, left, right });
  return selected && { ...selected, fill, left, right };
}

// Consume positions without constructing joined rows. Keep the hot fold
// independent of key encoding, bucket collisions and residual evaluation.
function* foldMatches(
  plan: SelectPlan,
  b: Budget,
  accs: Acc[],
  filtered: number,
  n: number,
  get: (i: number, c: number) => number,
): Steps<Emitter | null> {
  const m = b.meter;
  const decimal = accs.some((a) => a.plan === "sumDecimal");
  let state = MEMORY_ENTRY + packedStateBytes(accs);
  if (!b.phase(filtered, state, MEMORY_ROW)) return null;
  const totals = accs.map((a) => (a.plan === "countStar" || a.plan === "count" ? 0 : NULL_INTEGER));
  for (let i = 0; i < n; i++) {
    if (shouldCooperate()) yield COOPERATE;
    m.guard();
    for (let k = 0; k < totals.length; k++) {
      const s = plan.aggSpecs[k]!;
      m.charge(COSTS.aggregateAccumulate);
      if (s.operand) m.guard();
      const x = s.operand?.kind === "column" ? get(i, s.operand.index) : 1;
      if (x === NULL_INTEGER) continue;
      const prior = totals[k]!;
      if (s.plan === "sumDecimal") {
        const work = foldSmallDecimal(accs[k]!, x, 0);
        if (work < 0) return null;
        if (work > 0) m.charge(COSTS.decimalWork * BigInt(work));
        m.guard();
      } else if (s.plan === "min" || s.plan === "max") {
        if (prior === NULL_INTEGER || (s.plan === "min" ? x < prior : x > prior)) totals[k] = x;
      } else {
        const next = (prior === NULL_INTEGER ? 0 : prior) + (s.plan === "sumInt" ? x : 1);
        if (!Number.isSafeInteger(next)) return null;
        totals[k] = next;
      }
    }
    // Decimal sums can grow and shrink while the group is live.
    if (decimal) {
      state = MEMORY_ENTRY + packedStateBytes(accs);
      if (!b.phase(filtered, state, MEMORY_ROW)) return null;
    }
  }
  const result = accs.map((a, k) => (a.plan === "sumDecimal" ? finalizeAcc(a) : value(totals[k]!)));
  let out = width(result.length);
  if (decimal) for (const v of result) out += payloadBytes(v);
  if (!b.phase(filtered, state, MEMORY_ROW, out)) return null;
  return b.emit(out, plan, 1, () => result);
}
