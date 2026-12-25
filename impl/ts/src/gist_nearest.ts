// Exact nearest-neighbor selection over lossy GiST distance bounds (gist.md §6.2).
import type { Meter } from "./cost.ts";
import { COSTS, MEMORY_ENTRY } from "./costs.ts";
import { engineError } from "./errors.ts";
import { evalExprSteps, evalFilterSteps, evalUnmeteredSteps } from "./eval.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import type { EvalEnv, SelectPlan } from "./executor.ts";
import { coerceSigArg } from "./extension.ts";
import {
  type GistBound,
  type GistNode,
  type ReadGist,
  gistEmpty,
  loadGistNodeSteps,
} from "./gist.ts";
import type { HostGistOrder } from "./host_type.ts";
import { rowBytesMasked } from "./memsize.ts";
import { compareBytes, unboundedBound } from "./pmap.ts";
import type { Row, TableStore } from "./storage.ts";
import { floatTotalCmp } from "./value.ts";

export type GistNearestPlan = {
  name: string;
  probeArg: number;
  prepare: HostGistOrder["prepare"];
};

type Frontier =
  | { distance: number; key: Uint8Array }
  | { distance: number; node: GistNode; depth: number; parent: GistBound[] | null; seq: number };
type Winner = { distance: number; key: Uint8Array; row: Row; bytes: number };

function compareFrontier(a: Frontier, b: Frontier): number {
  const d = floatTotalCmp(a.distance, b.distance);
  if (d !== 0) return d;
  if ("node" in a) return "node" in b ? a.seq - b.seq : -1;
  return "node" in b ? 1 : compareBytes(a.key, b.key);
}

function compareWinners(a: Winner, b: Winner): number {
  return floatTotalCmp(a.distance, b.distance) || compareBytes(a.key, b.key);
}

// A min-heap of unopened nodes and candidate keys, and a max-heap of at most
// OFFSET + LIMIT exact winners. Reuse the latter's storage to order the output.
class DistanceHeap<T> {
  readonly items: T[] = [];
  private readonly compare: (a: T, b: T) => number;

  constructor(compare: (a: T, b: T) => number) {
    this.compare = compare;
  }

  push(item: T): void {
    let i = this.items.length;
    while (i > 0) {
      const parent = Math.floor((i - 1) / 2);
      if (this.compare(item, this.items[parent]!) >= 0) break;
      this.items[i] = this.items[parent]!;
      i = parent;
    }
    this.items[i] = item;
  }

  pop(): T {
    const top = this.items[0]!;
    const tail = this.items.pop()!;
    if (this.items.length) this.siftDown(tail, this.items.length);
    return top;
  }

  private siftDown(item: T, end: number): void {
    let i = 0;
    while (2 * i + 1 < end) {
      let child = 2 * i + 1;
      if (child + 1 < end && this.compare(this.items[child + 1]!, this.items[child]!) < 0) child++;
      if (this.compare(item, this.items[child]!) <= 0) break;
      this.items[i] = this.items[child]!;
      i = child;
    }
    this.items[i] = item;
  }

  *sortSteps(): Steps<void> {
    for (let i = this.items.length - 1; i > 0; i--) {
      if (shouldCooperate()) yield COOPERATE;
      const tail = this.items[i]!;
      this.items[i] = this.items[0]!;
      this.siftDown(tail, i);
    }
  }
}

export function* gistNearestSteps(
  store: TableStore,
  tree: ReadGist | undefined,
  plan: SelectPlan,
  nearest: GistNearestPlan,
  env: EvalEnv,
  meter: Meter,
): Steps<{ rows: Row[]; filterWork: bigint; examined: number; kept: number }> {
  const expr = plan.orderExprs[0]!;
  if (expr.kind !== "hostFunc") throw new Error("expected a GiST ordering operator");
  const pos = nearest.probeArg;
  const query = yield* evalUnmeteredSteps(expr.args[pos]!, [], env, meter);
  const bound =
    query.kind === "null" ? null : nearest.prepare(coerceSigArg(expr.argTypes[pos]!, query));
  const mask = plan.relMasks[0]!;
  const rows: Row[] = [];
  let offset = plan.offset ?? 0n;
  const limit = plan.limit!;
  const k = offset + limit;
  let filterWork = 0n;
  let examined = 0,
    kept = 0;
  function* qualifies(row: Row): Steps<boolean> {
    examined++;
    if (plan.filter === null) return true;
    const start = meter.accrued;
    const keep = yield* evalFilterSteps(plan.filter, row, env, meter);
    filterWork += meter.accrued - start;
    if (keep) kept++;
    return keep;
  }
  function emit(row: Row): void {
    if (offset > 0n) {
      offset--;
      return;
    }
    meter.admitRowMasked(row, mask);
    rows.push(row);
  }

  if (query.kind !== "null" && tree && !gistEmpty(tree)) {
    function lower(bounds: GistBound[], interior: boolean): number {
      const b = bounds[0]!;
      if (!("host" in b)) throw engineError("data_corrupted", "expected a host GiST bound");
      if (interior && b.hb.length === 0) return -Infinity;
      meter.charge(COSTS.operatorEval);
      const value = bound?.(b.hb);
      return value === undefined || Number.isNaN(value) ? -Infinity : value;
    }

    const frontier = new DistanceHeap<Frontier>(compareFrontier);
    const winners = new DistanceHeap<Winner>((a, b) => compareWinners(b, a));
    const seen = new Set<number>();
    const traversal = meter.stateCharge();
    const retained = meter.stateCharge();
    let seq = 0;
    try {
      traversal.reserve(meter, MEMORY_ENTRY);
      const root = "paging" in tree ? tree : tree.root;
      frontier.push({ distance: -Infinity, node: root, depth: 1, parent: null, seq: seq++ });
      while (frontier.items.length) {
        // An equal bound can still hide a winner with a smaller storage key.
        if (
          BigInt(winners.items.length) === k &&
          floatTotalCmp(frontier.items[0]!.distance, winners.items[0]!.distance) > 0
        )
          break;
        if (shouldCooperate()) yield COOPERATE;
        meter.guard();
        const item = frontier.pop();
        if ("node" in item) {
          traversal.release(MEMORY_ENTRY);
          traversal.reserve(meter, MEMORY_ENTRY + 4);
          const node = yield* loadGistNodeSteps(item.node, item.depth, item.parent, seen);
          meter.charge(COSTS.pageRead);
          if (node.leaf) {
            for (const leaf of node.entries) {
              const distance = lower(leaf.bound, false);
              traversal.reserve(meter, MEMORY_ENTRY + leaf.skey.length);
              frontier.push({ distance, key: leaf.skey });
            }
          } else {
            meter.charge(COSTS.gistDescent);
            for (const child of node.children) {
              const distance = lower(child.bound, true);
              traversal.reserve(meter, MEMORY_ENTRY);
              frontier.push({
                distance,
                node: child.node,
                depth: item.depth + 1,
                parent: child.bound,
                seq: seq++,
              });
            }
          }
          meter.guard();
          continue;
        }
        traversal.release(MEMORY_ENTRY + item.key.length);
        const u = yield* store.getWithUnitsSteps(item.key, mask);
        if (u.row === undefined)
          throw engineError("data_corrupted", "a GiST entry references a stored row");
        meter.charge(
          COSTS.pageRead * BigInt(u.pages) +
            COSTS.valueDecompress * BigInt(u.slabs) +
            COSTS.indexFetch +
            COSTS.storageRowRead,
        );
        const row = yield* store.resolveColumnsSteps(u.row, mask);
        if (!(yield* qualifies(row))) continue;
        const d = yield* evalExprSteps(expr, row, env, meter);
        if (d.kind === "null") continue;
        if (d.kind !== "f64") throw new Error("expected an f64 GiST distance");
        const candidate = { distance: d.value, key: item.key, row, bytes: 0 };
        if (BigInt(winners.items.length) === k) {
          if (compareWinners(candidate, winners.items[0]!) >= 0) continue;
          retained.release(winners.pop().bytes);
        }
        if (retained.active()) {
          candidate.bytes = MEMORY_ENTRY + item.key.length + rowBytesMasked(row, mask);
          retained.reserve(meter, candidate.bytes);
        }
        winners.push(candidate);
      }
      frontier.items.length = 0;
      seen.clear();
      traversal.releaseAll();
      yield* winners.sortSteps();
      for (const winner of winners.items) {
        if (shouldCooperate()) yield COOPERATE;
        retained.release(winner.bytes);
        emit(winner.row);
      }
    } finally {
      traversal.releaseAll();
      retained.releaseAll();
    }
  }

  // The index omits NULL keys. Merge them with exact NULL results in storage
  // order only when the numeric winners leave the window short.
  if (BigInt(rows.length) < limit) {
    const range = unboundedBound();
    const units = yield* store.overlapScanUnitsSteps(range, mask);
    meter.charge(
      COSTS.pageRead * BigInt(units.pages) + COSTS.valueDecompress * BigInt(units.slabs),
    );
    yield* store.scanRangeSteps(range, function* (_key, raw): Steps<boolean> {
      if (shouldCooperate()) yield COOPERATE;
      meter.guard();
      meter.charge(COSTS.storageRowRead);
      const row = yield* store.resolveColumnsSteps(raw, mask);
      if (!(yield* qualifies(row))) return true;
      if (query.kind !== "null" && (yield* evalExprSteps(expr, row, env, meter)).kind !== "null")
        return true;
      emit(row);
      return BigInt(rows.length) < limit;
    });
  }
  return { rows, filterWork, examined, kept };
}
