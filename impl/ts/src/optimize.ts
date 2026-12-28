// Physical / access-path selection — Stage 3 of the planner (spec/design/planner.md §4). The
// optimizeSelect pass runs after the resolve half has built the logical plan (planSelect,
// executor.ts) and applies each optimization as a DISCRETE RULE: one function owning its gate (the
// structural pattern it requires) and its action (the plan.phys fields it sets). A rule that does
// not fire leaves its fields zero-valued — the executor then takes the always-correct unoptimized
// path (full scan, eager sort). The pattern-matching MECHANISMS the rules call (detectScanBound,
// detectINLBound, orderSatisfiedByPK, orderSatisfiedByIndex) live in executor.ts — they also serve
// UPDATE/DELETE planning and exec-time eligibility, so they are machinery, not rules. Mirrors
// impl/go optimize.go / impl/rust executor/optimize.rs. (The executor.ts ↔ optimize.ts function
// cycle follows the session.ts precedent.)

import { pkIndices } from "./catalog.ts";
import type {
  Engine,
  HashJoinPlan,
  IndexOrder,
  PhysicalJoinStep,
  RExpr,
  ScanBound,
  ScanCandidate,
  ScanCandidateIdentity,
  ScanInventory,
  ScopeRel,
  SelectPlan,
} from "./executor.ts";
import {
  SCAN_CANDIDATE_KINDS,
  compareName,
  collectTouched,
  detectINLBound,
  estimateScanInventory,
  fkTypesEqual,
  ginEmptyContainment,
  gistProbeKeys,
  inventoryScanCandidates,
  inventorySingleRelationCandidates,
  inventoryINLCandidates,
  hostGistWhereSafe,
  keyMatches,
  needsEagerScan,
  orderSatisfiedByIndex,
  orderSatisfiedByIndexes,
  exactAggregateBound,
  extremumBound,
  orderSatisfiedByPK,
  partialIndexImplied,
  physicalRelOrdinal,
  relationColumnRange,
  rexprIsConstant,
  scanBoundHasStorageOrder,
  selectCostedScanCandidate,
  selectLegacyScanCandidate,
} from "./executor.ts";
import {
  emptyPlanEstimate,
  type CandidateEstimate,
  type EstimatedPlan,
  type PlanEstimate,
} from "./estimator.ts";
import { JOIN_DP_LIMIT } from "./estimator_constants.ts";
import { BYTEA_HOST, layoutGistScalar, layoutInClass, sigName } from "./host_type.ts";
import { hasEquality } from "./layout.ts";
import { matchesDecision, probeMethod, scanIdentityForBound } from "./plan_replay.ts";
import { accessPredicate, pushedFilter, pushdownSafe, whereContradiction } from "./rewrite.ts";
import type { Snapshot } from "./snapshot.ts";
import { isAttachmentScope } from "./session.ts";
import { nonTrapping } from "./trap_class.ts";
import { type ScalarType, type Type, typeHostEntry } from "./types.ts";
import { rangeElemOfType } from "./range.ts";

// optimizeSelect applies the physical rules to a freshly resolved logical plan, in a FIXED order
// that is part of the cross-core contract (spec/design/planner.md §4): later rules read earlier
// rules' output — ruleOrderByIndexScan reads relBounds[0] (ruleScanBounds) and pkOrdered
// (ruleOrderByPkScan); ruleJoinPkOrdered reads relBounds[0] and relINLBounds. rels is the resolve
// scope's relation list — the rules need the Table references the owned plan deliberately drops
// (PlanRel carries only names, so the plan outlives the scope).
export function optimizeSelect(
  plan: SelectPlan,
  rels: ScopeRel[],
  snap: Snapshot,
  eng: Engine,
): void {
  // Single-table order selection can price the prefix through DISTINCT ON.
  // Other shapes still sort and deduplicate the complete result (planner.md §4).
  if (plan.distinctOn > 0 && (plan.rels.length !== 1 || plan.isAgg || plan.hasWindow)) {
    const { order, limit, offset, distinctOn } = plan;
    plan.order = [];
    plan.limit = null;
    plan.offset = null;
    plan.distinctOn = 0;
    optimizeSelectRules(plan, rels, snap, eng);
    plan.order = order;
    plan.limit = limit;
    plan.offset = offset;
    plan.distinctOn = distinctOn;
    return;
  }
  optimizeSelectRules(plan, rels, snap, eng);
}

function optimizeSelectRules(
  plan: SelectPlan,
  rels: ScopeRel[],
  snap: Snapshot,
  eng: Engine,
): void {
  const access = ruleScanBounds(plan, rels, snap, eng);
  ruleIndexNestedLoop(plan, rels, snap, eng);
  ruleHashJoin(plan, rels);
  ruleOrderByPkScan(plan, rels, snap);
  ruleOrderByIndexScan(plan, rels, snap, eng);
  if (access) ruleCostedSingleRelationPipeline(plan, rels[0]!, snap, eng, access);
  ruleCostedTwoRelationJoin(plan, rels, snap, eng);
  ruleCostedNWayJoin(plan, rels, snap, eng);
  ruleJoinPkOrdered(plan, rels, snap);
  ruleOrderByLimitTopK(plan);
  ruleGistNearest(plan, rels, snap, eng);
}

// ruleHashJoin selects the deterministic two-input in-memory hash operator after INL has had first
// refusal. ON must be an AND-chain of non-trapping leaf equality/inequality comparisons, with at
// least one same-type bare-column equality crossing the inputs. Crossing equalities become keys in
// source order; the full ON remains authoritative at execution.
function ruleHashJoin(plan: SelectPlan, rels: ScopeRel[]): void {
  if (
    rels.length !== 2 ||
    plan.joins.length !== 1 ||
    plan.rels[0]!.lateral ||
    plan.rels[1]!.lateral ||
    plan.phys.relINLBounds[1] !== null ||
    (plan.joins[0]!.kind !== "inner" && plan.joins[0]!.kind !== "left") ||
    plan.joins[0]!.on === null
  ) {
    return;
  }
  plan.phys.hashJoin = buildHashJoinPlanForOns(plan, rels, [0], 1, [0], false);
}

// buildHashJoinPlan builds a costed two-input hash candidate (planner.md §5.3): its residual gate is
// the wide one.
function buildHashJoinPlan(
  plan: SelectPlan,
  rels: ScopeRel[],
  outer: number,
  inner: number,
): HashJoinPlan | null {
  return buildHashJoinPlanForOns(plan, rels, [outer], inner, [0], true);
}

// buildHashJoinPlanForOns finds the hash keys of the newly-ready ON trees onIndices between outers and
// inner. costed selects the residual gate: a candidate the cost search weighs against the nested loop
// takes the safe-conjunct gate (planner.md §3.5); the staged fixed choice (rule 3), which takes the
// hash form whenever it applies, keeps the leaf =/<> gate.
function buildHashJoinPlanForOns(
  plan: SelectPlan,
  rels: ScopeRel[],
  outers: number[],
  inner: number,
  onIndices: number[],
  costed: boolean,
): HashJoinPlan | null {
  if (onIndices.length === 0) return null;
  const conjuncts: RExpr[] = [];
  for (const onIndex of onIndices) {
    const on = plan.joins[onIndex]!.on;
    if (on === null) return null;
    flattenJoinConjuncts(on, conjuncts);
  }
  const innerRange = {
    start: rels[inner]!.offset,
    end: rels[inner]!.offset + rels[inner]!.table.columns.length,
  };
  const contains = (range: { start: number; end: number }, index: number): boolean =>
    index >= range.start && index < range.end;
  const isOuter = (index: number): boolean =>
    outers.some((ordinal) => {
      const rel = rels[ordinal]!;
      return index >= rel.offset && index < rel.offset + rel.table.columns.length;
    });
  const keys: { left: number; right: number; type: Type }[] = [];
  for (const expr of conjuncts) {
    if (!(costed ? hashJoinSafeConjunct(expr) : hashJoinLeafConjunct(expr))) return null;
    if (
      expr.kind !== "compare" ||
      expr.op !== "eq" ||
      expr.lhs.kind !== "column" ||
      expr.rhs.kind !== "column"
    ) {
      continue;
    }
    let left = expr.lhs.index;
    let right = expr.rhs.index;
    if (contains(innerRange, left) && isOuter(right)) [left, right] = [right, left];
    if (!isOuter(left) || !contains(innerRange, right)) continue;
    const type = hashJoinKeyType(rels, left, right);
    if (type) keys.push({ left, right, type });
  }
  return keys.length > 0 ? { keys } : null;
}

// mergeHashJoinPlan is the hash keys of a MERGE matching loop (spec/design/merge.md §3, estimator.md
// §9.4) over the join condition `on` in the [target | source] slots (the target's n columns first):
// null when a conjunct fails the hash join's structural gate (cost.md §3 "JOIN"), else the bare
// target-column = source-column equalities of the same keyable type — the source as the probe
// (left) side, the target as the build (right) side — or null when there is none.
export function mergeHashJoinPlan(on: RExpr, n: number, rels: ScopeRel[]): HashJoinPlan | null {
  const conjuncts: RExpr[] = [];
  flattenJoinConjuncts(on, conjuncts);
  const keys: { left: number; right: number; type: Type }[] = [];
  for (const expr of conjuncts) {
    if (!hashJoinSafeConjunct(expr)) return null;
    if (
      expr.kind !== "compare" ||
      expr.op !== "eq" ||
      expr.lhs.kind !== "column" ||
      expr.rhs.kind !== "column"
    ) {
      continue;
    }
    const a = expr.lhs.index;
    const b = expr.rhs.index;
    let target: number;
    let source: number;
    if (a < n && b >= n) [target, source] = [a, b];
    else if (a >= n && b < n) [target, source] = [b, a];
    else continue;
    const type = hashJoinKeyType(rels, target, source);
    if (type) keys.push({ left: source, right: target, type });
  }
  return keys.length > 0 ? { keys } : null;
}

function flattenJoinConjuncts(expr: RExpr, out: RExpr[]): void {
  if (expr.kind === "and") {
    flattenJoinConjuncts(expr.lhs, out);
    flattenJoinConjuncts(expr.rhs, out);
  } else {
    out.push(expr);
  }
}

// hashJoinSafeConjunct is the hash join's residual gate (planner.md §4 rule 3, cost.md §3 "hash
// JOIN"): the hash form evaluates the ON only on exact-key candidates, so every newly-ready conjunct
// must be one the safe-conjunct gate (planner.md §3.5) admits — unable to trap, reading only the pair.
function hashJoinSafeConjunct(expr: RExpr): boolean {
  return pushdownSafe(expr);
}

// hashJoinLeafConjunct is the staged hash join's leaf gate: an = or <> between columns or literals.
function hashJoinLeafConjunct(expr: RExpr): boolean {
  return (
    expr.kind === "compare" &&
    (expr.op === "eq" || expr.op === "ne") &&
    hashJoinLeaf(expr.lhs) &&
    hashJoinLeaf(expr.rhs)
  );
}

function hashJoinLeaf(expr: RExpr): boolean {
  return expr.kind === "column" || expr.kind.startsWith("const");
}

function hashJoinColumnType(rels: ScopeRel[], index: number): Type | null {
  for (const rel of rels) {
    const local = index - rel.offset;
    if (local >= 0 && local < rel.table.columns.length) return rel.table.columns[local]!.type;
  }
  return null;
}

export function hashJoinKeyType(rels: ScopeRel[], left: number, right: number): Type | null {
  const a = hashJoinColumnType(rels, left);
  const b = hashJoinColumnType(rels, right);
  return a && b && fkTypesEqual(a, b) && hashJoinKeyableType(a) ? a : null;
}

function hashJoinKeyableType(type: Type): boolean {
  // An enum join key stays on the nested loop, like a composite (spec/design/enum.md §5).
  if (type.kind === "composite" || type.kind === "record" || type.kind === "enum") return false;
  // A host join key hashes its body like a bytea (host-types.md §1); not the jsonb class, which has
  // an equality and no hash form yet — kept by name of the class (layout-classes.md §13.7 7j item 3).
  if (type.kind === "host") return !layoutInClass(type.layout, "jsonb");
  // Every range element has an equality, so its range keys a hash join.
  if (type.kind === "range") return rangeElemOfType(type.elem) !== undefined;
  if (type.kind === "array") {
    // A bytea element (the preloaded type, layout-classes.md §13.7) keys as it did before it was
    // preloaded.
    if (type.elem.kind === "host") return type.elem.entry === BYTEA_HOST;
    return type.elem.kind === "scalar" && hashJoinKeyableScalar(type.elem.scalar);
  }
  return hashJoinKeyableScalar(type.scalar);
}

// hashJoinKeyableScalar reports a scalar a hash join may key on: one with an equality
// (layout-classes.md §13.3 item 4: json and jsonpath have none). A host type is keyed by its class.
function hashJoinKeyableScalar(type: ScalarType): boolean {
  return hasEquality(type);
}

// A host GiST probe from WHERE can skip rows before ON runs. Apply the
// error gate to every inventory used by the legacy and costed join rules.
function inventoryJoinScanCandidates(
  plan: SelectPlan,
  rel: ScopeRel,
  snap: Snapshot,
  eng: Engine,
): ScanCandidate[] {
  return inventoryScanCandidates(accessPredicate(plan), rel, snap, eng).filter(
    ({ bound, identity }) => {
      // A WHERE that admits a NULL-extended row cannot justify hiding a
      // real match. Keep partial-index proofs separate from ON (indexes.md §9.3).
      if (rel.nullable && plan.filter !== null && identity.indexName !== "") {
        const idx = rel.table.indexes.find((i) => i.name === identity.indexName);
        if (idx?.keys[0]?.kind === "expr") return false;
        if (idx?.predicate !== undefined) {
          const ri = plan.rels.findIndex((r) => r.offset === rel.offset && r.colCount > 0);
          const on = pushedFilter(plan, ri).glob;
          if (on !== null && !partialIndexImplied(on, rel.table, rel.offset, idx, eng))
            return false;
        }
      }
      return (
        bound?.kind !== "gist" ||
        !bound.gist.comps.some((c) => c.strategy === "host") ||
        hostGistWhereSafe(plan)
      );
    },
  );
}

// ruleScanBounds — primary-key / index predicate pushdown, per base relation: detect WHERE
// conjuncts that bound that relation's storage key, so its scan seeks/ranges instead of walking
// the whole B-tree (cost.md §3 "bounded scan"). The filter is resolved against the full FROM
// scope, so a relation's PK column is the GLOBAL index rel.offset+pkLocal; isConstSource only
// accepts a literal/param/outer const (never a sibling column), so a JOIN base table is bounded
// only by a CONSTANT predicate on its own PK — `b.pk = a.x` is ruleIndexNestedLoop's case. Sound
// for outer joins too: a non-NULL PK conjunct in WHERE eliminates that relation's NULL-extended
// rows, so bounding it cannot drop a surviving row. A no-PK relation gets null (full scan).
// A set-returning relation is a computed row source with no PK/index — it never bounds
// (functions.md §10), so skip detection for it. A CTE reference is likewise a computed/buffered
// source with no store PK (cte.md §5), so skip it too.
// For a single base relation the pipeline rule consumes this same inventory.
// Intervening rules select physical properties and leave the predicate intact.
function ruleScanBounds(
  plan: SelectPlan,
  rels: ScopeRel[],
  snap: Snapshot,
  eng: Engine,
): ScanInventory | null {
  let access: ScanInventory | null = null;
  plan.phys.relEstimates = rels.map(() => []);
  plan.phys.relBounds = rels.map((rel, i) => {
    if (
      plan.rels[i]!.srf !== undefined ||
      plan.rels[i]!.cte !== undefined ||
      plan.rels[i]!.derived !== undefined
    ) {
      return null;
    }
    const candidates =
      rels.length === 1
        ? inventorySingleRelationCandidates(accessPredicate(plan), rel, snap, eng)
        : inventoryJoinScanCandidates(plan, rel, snap, eng);
    const inventory = estimateScanInventory(
      candidates,
      rel,
      eng,
      rels.length === 1 &&
        !plan.isAgg &&
        !plan.distinct &&
        plan.limit === null &&
        plan.offset === null &&
        !plan.hasWindow,
    );
    if (rels.length === 1 && plan.rels.length === 1) access = inventory;
    const { estimates } = inventory;
    plan.phys.relEstimates[i] = estimates;
    return rels.length === 1
      ? selectCostedScanCandidate(candidates, estimates)
      : selectLegacyScanCandidate(candidates);
  });
  return access;
}

type SingleRelationPipelineCandidate = {
  identity: ScanCandidateIdentity;
  bound: ScanBound | null;
  priced: CandidateEstimate | undefined;
  empty: boolean; // the access predicate structurally selects no row (candidateProvablyEmpty)
  pkOrdered: boolean;
  pkReverse: boolean;
  indexOrder: IndexOrder | null;
};

// P6b composes every legal access path with its natural ordering, adds missing order-only B-tree
// top-N walks, and selects the minimum cumulative scheduled estimate through LIMIT/OFFSET. A
// blocking sort adds no private weight. Canonical identity order breaks exact cost ties.
function ruleCostedSingleRelationPipeline(
  plan: SelectPlan,
  rel: ScopeRel,
  snap: Snapshot,
  eng: Engine,
  inventory: ScanInventory,
): void {
  const endpoint = isAttachmentScope(rel.db) ? null : extremumBound(plan, rel, snap, eng);
  if (endpoint) {
    plan.phys.relBounds[0] = { kind: "index", index: endpoint };
    return;
  }
  const { candidates: access, estimates } = inventory;
  if (access.length === 0) return;

  const pkDir =
    !plan.isAgg && plan.order.length > 0 && plan.orderExprs.length === 0
      ? orderSatisfiedByPK(snap, rel.table, plan.rels[0]!.offset, plan.order)
      : null;
  const canOrderByIndex =
    !isAttachmentScope(rel.db) &&
    !plan.isAgg &&
    !plan.hasWindow &&
    !plan.distinct &&
    plan.order.length > 0 &&
    plan.orderExprs.length === 0;
  const forwardPK = canOrderByIndex && pkDir?.reverse === false && plan.distinctOn === 0;
  const indexOrders =
    canOrderByIndex && pkDir === null
      ? orderSatisfiedByIndexes(
          snap,
          rel.table,
          plan.rels[0]!.offset,
          plan.order,
          accessPredicate(plan),
          eng,
          rel,
        )
      : [];

  const orderByName = new Map(indexOrders.map((order) => [order.nameKey, order]));
  // Share cardinality and index pages only for the original WHERE.
  // The trial prices each covered read or count from its own bound.
  const shared = eng.singleRelationEstimates(plan, inventory);
  const pipelines: SingleRelationPipelineCandidate[] = access.map((candidate, i) => {
    const storageOrder = candidate.scanOrder.kind === "storageKey";
    let indexOrder =
      candidate.scanOrder.kind === "indexKey"
        ? (orderByName.get(candidate.scanOrder.indexName) ?? null)
        : null;
    // A single fixed index key leaves just the ascending storage key.
    // The bound supplies its byte offset, even for a variable-width PK.
    if (forwardPK && candidate.bound?.kind === "index") {
      const key = candidate.bound.index;
      if (key.eqCols.length > 0 && key.range === null && key.suffix.length === 0)
        indexOrder = { nameKey: key.nameKey, pkWidth: 0, reverse: false };
    }
    const exact =
      candidate.bound?.kind === "index" && !isAttachmentScope(rel.db)
        ? exactAggregateBound(plan, rel, candidate.bound.index.nameKey, snap, eng)
        : null;
    return {
      identity: candidate.identity,
      bound: exact ? { kind: "index", index: exact } : candidate.bound,
      priced: shared?.estimates[i],
      empty: estimates[i]!.empty,
      pkOrdered: storageOrder && pkDir !== null,
      pkReverse: storageOrder && (pkDir?.reverse ?? false),
      indexOrder,
    };
  });
  const identityKey = (identity: ScanCandidateIdentity): string =>
    `${identity.kind}\u0000${identity.indexName}`;
  const seen = new Set(pipelines.map((candidate) => identityKey(candidate.identity)));
  // An order-only walk starts with the same unbounded population. Its own
  // index and point-fetch work is applied in priceIndexOrder.
  const full = indexOrders.length ? pipelines.find((p) => p.bound === null)?.priced : undefined;
  for (const indexOrder of indexOrders) {
    if (plan.limit === null) break; // the established order-only eligibility gate requires LIMIT
    const identity: ScanCandidateIdentity = { kind: "btree", indexName: indexOrder.nameKey };
    if (seen.has(identityKey(identity))) continue;
    pipelines.push({
      identity,
      bound: null,
      priced: full,
      empty: false,
      pkOrdered: false,
      pkReverse: false,
      indexOrder,
    });
  }
  pipelines.sort((a, b) => {
    const rank =
      SCAN_CANDIDATE_KINDS.indexOf(a.identity.kind) - SCAN_CANDIDATE_KINDS.indexOf(b.identity.kind);
    if (rank !== 0) return rank;
    return compareName({ name: a.identity.indexName }, { name: b.identity.indexName });
  });

  let winner: SingleRelationPipelineCandidate | null = null;
  let winnerCost = 0n;
  const requested = plan.planRequest?.[0];
  const allowFull =
    !requested ||
    matchesDecision(requested, 0, pkDir?.reverse ? "reverse" : "scan", scanIdentityForBound(null));
  for (const candidate of pipelines) {
    if (
      requested &&
      !matchesDecision(
        requested,
        0,
        candidate.pkReverse || candidate.indexOrder?.reverse ? "reverse" : "scan",
        candidate.identity,
      )
    )
      continue;
    // Containing the empty array falls back to reading every table row.
    // Retain the fallback for an explicit replay of the GIN access.
    if (
      allowFull &&
      candidate.bound?.kind === "gin" &&
      ginEmptyContainment(plan.filter, candidate.bound.gin)
    )
      continue;
    const trial: SelectPlan = {
      ...plan,
      phys: {
        ...plan.phys,
        relBounds: [candidate.bound],
        pkOrdered: candidate.pkOrdered,
        pkReverse: candidate.pkReverse,
        indexOrder: candidate.indexOrder,
        joinPkOrdered: false,
        topK: null,
      },
    };
    const cost = eng.estimateSelectPlanCost(trial, candidate.priced, shared);
    // An exact tie goes to a provably empty access path, which reads nothing (estimator.md §9.1).
    if (
      winner === null ||
      cost < winnerCost ||
      (cost === winnerCost && candidate.empty && !winner.empty)
    ) {
      winner = candidate;
      winnerCost = cost;
    }
  }
  if (winner === null) {
    if (requested) plan.phys.unavailableStep = 1;
    return;
  }
  plan.phys.relBounds[0] = winner.bound;
  plan.phys.pkOrdered = winner.pkOrdered;
  plan.phys.pkReverse = winner.pkReverse;
  plan.phys.indexOrder = winner.indexOrder;
}

type JoinAlgorithm = "inl" | "hash" | "nested";

type TwoRelationCandidate = {
  order: [number, number];
  outerIdentity: ScanCandidateIdentity;
  innerIdentity: ScanCandidateIdentity;
  algorithm: JoinAlgorithm;
  outerBound: ScanBound | null;
  innerBound: ScanBound | null;
  innerINL: ScanBound | null;
  hashJoin: HashJoinPlan | null;
};

function compareScanIdentity(a: ScanCandidateIdentity, b: ScanCandidateIdentity): number {
  const rank = SCAN_CANDIDATE_KINDS.indexOf(a.kind) - SCAN_CANDIDATE_KINDS.indexOf(b.kind);
  return rank !== 0 ? rank : compareName({ name: a.indexName }, { name: b.indexName });
}

// P7 exhaustively composes every ordinary access path and legal join algorithm in both physical
// orientations. Logical expression slots remain in source order; relationOrder changes only which
// relation drives and which relation builds/seeks.
function ruleCostedTwoRelationJoin(
  plan: SelectPlan,
  rels: ScopeRel[],
  snap: Snapshot,
  eng: Engine,
): void {
  if (rels.length !== 2 || plan.rels.length !== 2 || plan.joins.length !== 1) return;
  // A staged sibling probe can compete with a one-time build even where
  // LEFT or a non-base driver fixes the physical orientation.
  const reversible =
    (plan.joins[0]!.kind === "inner" || plan.joins[0]!.kind === "cross") &&
    plan.rels.every(
      (rel) =>
        !rel.lateral && rel.srf === undefined && rel.cte === undefined && rel.derived === undefined,
    );
  if (!reversible && (plan.phys.relINLBounds[1] === null || plan.rels[0]!.lateral)) return;
  const ordinary = [
    inventoryJoinScanCandidates(plan, rels[0]!, snap, eng),
    inventoryJoinScanCandidates(plan, rels[1]!, snap, eng),
  ];
  const candidates: TwoRelationCandidate[] = [];
  const orders: [number, number][] = [[0, 1]];
  if (reversible) orders.push([1, 0]);
  for (const order of orders) {
    const [outer, inner] = order;
    const hashJoin = buildHashJoinPlan(plan, rels, outer, inner);
    for (const outerAccess of ordinary[outer]!) {
      for (const innerAccess of ordinary[inner]!) {
        if (hashJoin !== null) {
          candidates.push({
            order,
            outerIdentity: outerAccess.identity,
            innerIdentity: innerAccess.identity,
            algorithm: "hash",
            outerBound: outerAccess.bound,
            innerBound: innerAccess.bound,
            innerINL: null,
            hashJoin,
          });
        }
        candidates.push({
          order,
          outerIdentity: outerAccess.identity,
          innerIdentity: innerAccess.identity,
          algorithm: "nested",
          outerBound: outerAccess.bound,
          innerBound: innerAccess.bound,
          innerINL: null,
          hashJoin: null,
        });
      }
      for (const innerAccess of inventoryINLCandidates(
        plan,
        0,
        plan.filter,
        rels[inner]!,
        relationColumnRange(plan, outer),
        snap,
        eng,
      )) {
        candidates.push({
          order,
          outerIdentity: outerAccess.identity,
          innerIdentity: innerAccess.identity,
          algorithm: "inl",
          outerBound: outerAccess.bound,
          innerBound: null,
          innerINL: innerAccess.bound,
          hashJoin: null,
        });
      }
    }
  }
  const algorithmRank: Record<JoinAlgorithm, number> = { inl: 0, hash: 1, nested: 2 };
  candidates.sort((a, b) => {
    const order = a.order[0] - b.order[0] || a.order[1] - b.order[1];
    if (order !== 0) return order;
    const outer = compareScanIdentity(a.outerIdentity, b.outerIdentity);
    if (outer !== 0) return outer;
    const inner = compareScanIdentity(a.innerIdentity, b.innerIdentity);
    return inner !== 0 ? inner : algorithmRank[a.algorithm] - algorithmRank[b.algorithm];
  });

  let winner: TwoRelationCandidate | null = null;
  let winnerCost = 0n;
  const driver = plan.planRequest?.[0];
  const join = plan.planRequest?.[1];
  let matchedDriver = false;
  for (const candidate of candidates) {
    const [outer, inner] = candidate.order;
    if (driver) {
      if (!matchesDecision(driver, outer, "scan", candidate.outerIdentity)) continue;
      matchedDriver = true;
      if (join && !matchesDecision(join, inner, candidate.algorithm, candidate.innerIdentity))
        continue;
    }
    const relBounds: (ScanBound | null)[] = [null, null];
    const relINLBounds: (ScanBound | null)[] = [null, null];
    relBounds[outer] = candidate.outerBound;
    relBounds[inner] = candidate.innerBound;
    relINLBounds[inner] = candidate.innerINL;
    const trial: SelectPlan = {
      ...plan,
      phys: {
        ...plan.phys,
        // A two-input permutation selects the INNER-only executor. Fixed
        // joins keep the authored executor, including LEFT null extension.
        relationOrder: reversible ? [...candidate.order] : [],
        relBounds,
        relINLBounds,
        hashJoin: candidate.hashJoin,
        pkOrdered: false,
        pkReverse: false,
        indexOrder: null,
        joinPkOrdered: false,
        topK: null,
      },
    };
    trial.phys.joinPkOrdered = joinPkOrderedForCandidate(trial, rels, snap);
    const cost = eng.estimateSelectPlanCost(trial);
    if (winner === null || cost < winnerCost) {
      winner = candidate;
      winnerCost = cost;
    }
  }
  if (winner === null) {
    if (driver) plan.phys.unavailableStep = matchedDriver ? 2 : 1;
    return;
  }
  const [outer, inner] = winner.order;
  plan.phys.relationOrder = reversible ? [...winner.order] : [];
  plan.phys.relBounds = [null, null];
  plan.phys.relINLBounds = [null, null];
  plan.phys.relBounds[outer] = winner.outerBound;
  plan.phys.relBounds[inner] = winner.innerBound;
  plan.phys.relINLBounds[inner] = winner.innerINL;
  plan.phys.hashJoin = winner.hashJoin;
}

type JoinSearchAccess = {
  identity: ScanCandidateIdentity;
  bound: ScanBound | null;
  inl: boolean;
  // -1 means the sibling predicate came from WHERE rather than an authored ON tree.
  onIndex: number;
};

type JoinSearchState = {
  order: number[];
  access: JoinSearchAccess[];
  steps: PhysicalJoinStep[];
  estimate: PlanEstimate & { cost: bigint };
  satisfiesQueryOrder: boolean;
};

function cloneJoinSearchState(state: JoinSearchState): JoinSearchState {
  return {
    ...state,
    order: [...state.order],
    // Extensions append to the arrays and replace the estimate. Existing entries stay immutable.
    access: [...state.access],
    steps: [...state.steps],
  };
}

function compareNumberArrays(a: number[], b: number[]): number {
  for (let i = 0; i < a.length && i < b.length; i++) {
    if (a[i] !== b[i]) return a[i]! - b[i]!;
  }
  return a.length - b.length;
}

function joinAlgorithmRank(state: JoinSearchState, step: number): number {
  if (state.access[step + 1]!.inl) return 0;
  return state.steps[step]!.hashJoin !== null ? 1 : 2;
}

function compareJoinSearchState(a: JoinSearchState, b: JoinSearchState): number {
  let comparison = compareNumberArrays(a.order, b.order);
  if (comparison !== 0) return comparison;
  for (let i = 0; i < a.access.length; i++) {
    comparison = compareScanIdentity(a.access[i]!.identity, b.access[i]!.identity);
    if (comparison !== 0) return comparison;
    if (a.access[i]!.inl && b.access[i]!.inl && a.access[i]!.onIndex !== b.access[i]!.onIndex) {
      return a.access[i]!.onIndex - b.access[i]!.onIndex;
    }
  }
  for (let i = 0; i < a.steps.length; i++) {
    comparison = joinAlgorithmRank(a, i) - joinAlgorithmRank(b, i);
    if (comparison !== 0) return comparison;
    comparison = compareNumberArrays(a.steps[i]!.onIndices, b.steps[i]!.onIndices);
    if (comparison !== 0) return comparison;
  }
  return 0;
}

function joinFrontierIndex(mask: number, ordered: boolean): number {
  return mask * 2 + (ordered ? 1 : 0);
}

function insertJoinFrontier(frontier: JoinSearchState[], candidate: JoinSearchState): void {
  const { cost, rows, logicalRows } = candidate.estimate;
  for (const prior of frontier) {
    const weak =
      prior.estimate.cost <= cost &&
      prior.estimate.rows <= rows &&
      prior.estimate.logicalRows <= logicalRows;
    const strict =
      prior.estimate.cost < cost ||
      prior.estimate.rows < rows ||
      prior.estimate.logicalRows < logicalRows;
    const same =
      prior.estimate.cost === cost &&
      prior.estimate.rows === rows &&
      prior.estimate.logicalRows === logicalRows;
    if ((weak && strict) || (same && compareJoinSearchState(prior, candidate) <= 0)) return;
  }
  for (let i = frontier.length - 1; i >= 0; i--) {
    const prior = frontier[i]!;
    const weak =
      cost <= prior.estimate.cost &&
      rows <= prior.estimate.rows &&
      logicalRows <= prior.estimate.logicalRows;
    // An exact tie reaching this pass already won the structural comparison.
    if (weak) frontier.splice(i, 1);
  }
  frontier.push(cloneJoinSearchState(candidate));
  frontier.sort(compareJoinSearchState);
}

function joinDependencies(plan: SelectPlan): number[][] {
  const totalColumns = plan.rels.reduce((total, rel) => total + rel.colCount, 0);
  return plan.joins.map(({ on }, index) => {
    if (on === null) return [];
    const touched = new Array<boolean>(totalColumns).fill(false);
    collectTouched(on, 0, touched);
    return plan.rels.flatMap((rel, ordinal) =>
      ordinal === index + 1 || touched.slice(rel.offset, rel.offset + rel.colCount).some(Boolean)
        ? [ordinal]
        : [],
    );
  });
}

// One cache per inner in a single bounded search (§10.2). A ready ON has all
// its siblings. WHERE depends on which relevant siblings are already present.
type JoinAccessCache = {
  whereMask: number;
  where: Map<number, ScanCandidate[]>;
  on: ScanCandidate[][];
  estimates: Map<ScanBound | null, EstimatedPlan>;
};

function joinAccessCaches(plan: SelectPlan, rels: ScopeRel[]): JoinAccessCache[] | undefined {
  if (plan.rels.length > JOIN_DP_LIMIT) return undefined;
  const caches = rels.map<JoinAccessCache>((rel) => ({
    // An expression index may match a key without a bare column of the inner.
    whereMask: rel.table.indexes.some((i) => i.keys.some((k) => k.kind === "expr")) ? -1 : 0,
    where: new Map(),
    on: [],
    estimates: new Map(),
  }));
  if (plan.filter === null) return caches;
  const conjuncts: RExpr[] = [];
  flattenJoinConjuncts(plan.filter, conjuncts);
  const touched = new Array<boolean>(plan.rels.reduce((n, rel) => n + rel.colCount, 0));
  for (const conjunct of conjuncts) {
    // Keep OR and its operands intact, including nested expression references.
    touched.fill(false);
    collectTouched(conjunct, 0, touched);
    let mask = 0;
    for (const [ordinal, rel] of plan.rels.entries()) {
      for (let i = rel.offset; i < rel.offset + rel.colCount; i++) {
        if (!touched[i]) continue;
        mask |= 1 << ordinal;
        break;
      }
    }
    for (const [ordinal, cache] of caches.entries()) {
      if (mask & (1 << ordinal)) cache.whereMask |= mask;
    }
  }
  return caches;
}

// An intact ON becomes ready when we append its sole missing dependency. One that reads only the
// driver has none missing at any step, so it is ready at the first one whichever relation that
// appends (estimator.md §10.1).
function readyJoinOns(deps: number[][], present: boolean[]): number[][] {
  const ready = present.map((): number[] => []);
  const firstStep = present.filter(Boolean).length === 1;
  deps.forEach((ordinals, index) => {
    let missing = -1;
    for (const ordinal of ordinals) {
      if (present[ordinal]) continue;
      if (missing >= 0) return;
      missing = ordinal;
    }
    if (missing >= 0) ready[missing]!.push(index);
    else if (firstStep && ordinals.length > 0) {
      for (const [inner, ons] of ready.entries()) if (!present[inner]) ons.push(index);
    }
  });
  return ready;
}

function installJoinSearchState(plan: SelectPlan, state: JoinSearchState): void {
  const n = plan.rels.length;
  plan.phys.relationOrder = [...state.order];
  const present = new Set(state.order);
  for (let ordinal = 0; ordinal < n; ordinal++) {
    if (!present.has(ordinal)) plan.phys.relationOrder.push(ordinal);
  }
  plan.phys.relBounds = new Array<ScanBound | null>(n).fill(null);
  plan.phys.relINLBounds = new Array<ScanBound | null>(n).fill(null);
  plan.phys.hashJoin = null;
  for (let position = 0; position < state.access.length; position++) {
    const ordinal = state.order[position]!;
    const access = state.access[position]!;
    if (access.inl) plan.phys.relINLBounds[ordinal] = access.bound;
    else plan.phys.relBounds[ordinal] = access.bound;
  }
  // The extension inventory already built the hash keys. The steps and
  // their ON lists stay immutable when the search grows another prefix.
  plan.phys.joinSteps = state.steps;
  plan.phys.pkOrdered = false;
  plan.phys.pkReverse = false;
  plan.phys.indexOrder = null;
  plan.phys.joinPkOrdered = false;
  plan.phys.topK = null;
}

function refreshJoinSearchState(
  plan: SelectPlan,
  state: JoinSearchState,
  eng: Engine,
  cache?: JoinAccessCache,
): void {
  installJoinSearchState(plan, state);
  state.estimate = eng.estimateJoinSearchPrefix(
    plan,
    state.order.length,
    state.estimate,
    cache?.estimates,
  );
}

function nwayDriverSatisfiesOrder(
  plan: SelectPlan,
  rels: ScopeRel[],
  driver: number,
  snap: Snapshot,
): boolean {
  if (
    plan.isAgg ||
    plan.hasWindow ||
    plan.distinct ||
    plan.order.length === 0 ||
    plan.orderExprs.length !== 0 ||
    plan.limit === null
  ) {
    return false;
  }
  const bound = plan.phys.relBounds[driver];
  if (bound !== null && bound?.kind !== "pk") return false;
  const direction = orderSatisfiedByPK(
    snap,
    rels[driver]!.table,
    plan.rels[driver]!.offset,
    plan.order,
  );
  return direction !== null && !direction.reverse;
}

function expandJoinSearchState(
  plan: SelectPlan,
  rels: ScopeRel[],
  state: JoinSearchState,
  allowed: number[],
  deps: number[][],
  scans: ScanCandidate[][],
  snap: Snapshot,
  eng: Engine,
  caches?: JoinAccessCache[],
  offer?: (state: JoinSearchState, inner: number) => void,
): JoinSearchState[] {
  const n = plan.rels.length;
  const present = new Array<boolean>(n).fill(false);
  const siblingColumns = state.order.flatMap((ordinal) => relationColumnRange(plan, ordinal));
  let mask = 0;
  for (const ordinal of state.order) {
    present[ordinal] = true;
    if (caches) mask |= 1 << ordinal;
  }
  function inventory(inner: number, onIndex: number | null): ScanCandidate[] {
    const cache = caches?.[inner];
    const key = mask & (cache?.whereMask ?? 0);
    const hit = onIndex === null ? cache?.where.get(key) : cache?.on[onIndex];
    if (hit !== undefined) return hit;
    const candidates = inventoryINLCandidates(
      plan,
      onIndex,
      onIndex === null ? plan.filter : null,
      rels[inner]!,
      siblingColumns,
      snap,
      eng,
    );
    if (cache) {
      if (onIndex === null) cache.where.set(key, candidates);
      else cache.on[onIndex] = candidates;
    }
    return candidates;
  }
  const ready = readyJoinOns(deps, present);
  const extensions = [];
  let connected = false;
  // Restrict the source before connected-extension pruning. A requested
  // disconnected step can be legal even when a different source has a key.
  const requested = plan.planRequest?.[state.order.length];
  for (const inner of allowed) {
    if (present[inner] || (requested && requested.ordinal !== inner)) continue;
    const onIndices = ready[inner]!;
    const inl: { candidate: ScanCandidate; onIndex: number }[] = [];
    for (const onIndex of onIndices) {
      for (const candidate of inventory(inner, onIndex)) {
        inl.push({ candidate, onIndex });
      }
    }
    for (const candidate of inventory(inner, null)) {
      inl.push({ candidate, onIndex: -1 });
    }
    const hashJoin = buildHashJoinPlanForOns(plan, rels, state.order, inner, onIndices, true);
    connected ||= hashJoin !== null || inl.length > 0;
    extensions.push({ inner, inl, hashJoin, onIndices });
  }
  // Restrict the next relation, never the algorithms for it (§10.2).
  const out: JoinSearchState[] = [];
  const prefix = state.estimate;
  let matched = false;
  // An extension changes one access and one step. Only surviving
  // candidates need to retain copies of the prefix.
  installJoinSearchState(plan, state);
  const pos = state.order.length;
  function append(inner: number, access: JoinSearchAccess, step: PhysicalJoinStep) {
    matched = true;
    state.order.push(inner);
    state.access.push(access);
    state.steps.push(step);
    plan.phys.relationOrder[pos] = inner;
    plan.phys.relBounds[inner] = access.inl ? null : access.bound;
    plan.phys.relINLBounds[inner] = access.inl ? access.bound : null;
    state.estimate = eng.estimateJoinSearchPrefix(
      plan,
      pos + 1,
      prefix,
      caches?.[inner]?.estimates,
    );
    if (offer) offer(state, inner);
    else out.push(cloneJoinSearchState(state));
    state.order.pop();
    state.access.pop();
    state.steps.pop();
    state.estimate = prefix;
    plan.phys.relBounds[inner] = null;
    plan.phys.relINLBounds[inner] = null;
  }
  for (const { inner, inl, hashJoin, onIndices } of extensions) {
    if (connected && hashJoin === null && inl.length === 0) continue;
    inl.sort((a, b) => {
      const access = compareScanIdentity(a.candidate.identity, b.candidate.identity);
      return access !== 0 ? access : a.onIndex - b.onIndex;
    });
    for (const choice of inl) {
      if (
        requested &&
        !matchesDecision(requested, inner, probeMethod(choice.onIndex), choice.candidate.identity)
      )
        continue;
      append(
        inner,
        {
          identity: choice.candidate.identity,
          bound: choice.candidate.bound,
          inl: true,
          onIndex: choice.onIndex,
        },
        { hashJoin: null, onIndices, probeOn: choice.onIndex },
      );
    }
    for (const access of scans[inner]!) {
      const ordinary = { identity: access.identity, bound: access.bound, inl: false, onIndex: -1 };
      if (
        hashJoin !== null &&
        (!requested || matchesDecision(requested, inner, "hash", access.identity))
      ) {
        append(inner, ordinary, { hashJoin, onIndices });
      }
      if (requested && !matchesDecision(requested, inner, "nested", access.identity)) continue;
      append(inner, ordinary, { hashJoin: null, onIndices });
    }
  }
  if (requested && !matched) plan.phys.unavailableStep = pos + 1;
  out.sort(compareJoinSearchState);
  return out;
}

function popcount(value: number): number {
  let count = 0;
  while (value !== 0) {
    value &= value - 1;
    count++;
  }
  return count;
}

function islandMask(state: JoinSearchState, island: number[]): number {
  const present = new Set(state.order);
  let mask = 0;
  for (let position = 0; position < island.length; position++) {
    if (present.has(island[position]!)) mask |= 1 << position;
  }
  return mask;
}

function initialJoinSearchState(
  plan: SelectPlan,
  rels: ScopeRel[],
  ordinal: number,
  access: ScanCandidate,
  snap: Snapshot,
  eng: Engine,
  cache?: JoinAccessCache,
): JoinSearchState {
  const state: JoinSearchState = {
    order: [ordinal],
    access: [{ identity: access.identity, bound: access.bound, inl: false, onIndex: -1 }],
    steps: [],
    estimate: { ...emptyPlanEstimate(), cost: 0n },
    satisfiesQueryOrder: false,
  };
  refreshJoinSearchState(plan, state, eng, cache);
  state.satisfiesQueryOrder = nwayDriverSatisfiesOrder(plan, rels, ordinal, snap);
  return state;
}

function cheaperJoinState(a: JoinSearchState, b: JoinSearchState): boolean {
  return (
    a.estimate.cost < b.estimate.cost ||
    (a.estimate.cost === b.estimate.cost && compareJoinSearchState(a, b) < 0)
  );
}

// §10.3. Preserve the cheapest start and give one selective relation a
// chance to cut fan-out, even if accessing it is relatively expensive.
function greedyJoinStarts(
  plan: SelectPlan,
  rels: ScopeRel[],
  island: number[],
  scans: ScanCandidate[][],
  snap: Snapshot,
  eng: Engine,
): JoinSearchState[] {
  const drivers: JoinSearchState[] = [];
  let first: JoinSearchState | null = null;
  for (const ordinal of island) {
    if (plan.planRequest && ordinal !== plan.planRequest[0]!.ordinal) continue;
    let best: JoinSearchState | null = null;
    for (const access of scans[ordinal]!) {
      const candidate = initialJoinSearchState(plan, rels, ordinal, access, snap, eng);
      if (best === null || cheaperJoinState(candidate, best)) best = candidate;
    }
    if (best === null) continue;
    drivers.push(best);
    if (first === null || cheaperJoinState(best, first)) first = best;
  }
  if (first === null) return [];
  let second: JoinSearchState | null = null;
  for (const driver of drivers) {
    if (driver === first) continue;
    const rows = driver.estimate.rows;
    if (rows >= first.estimate.rows && pushedFilter(plan, driver.order[0]!).glob === null) continue;
    if (
      second === null ||
      rows < second.estimate.rows ||
      (rows === second.estimate.rows && cheaperJoinState(driver, second))
    )
      second = driver;
  }
  return second === null ? [first] : [first, second];
}

// §10.3. A cheap unfiltered join can defer a sparse input to the end.
// The inventory groups each source's accesses in structural tie order.
function selectiveJoinContinuation(
  plan: SelectPlan,
  parent: JoinSearchState,
  cheapest: JoinSearchState,
  next: JoinSearchState[],
): JoinSearchState | null {
  const position = parent.order.length;
  const rows = parent.estimate.rows;
  if (
    cheapest.estimate.rows < rows ||
    next[0]!.order[position] === next[next.length - 1]!.order[position] ||
    pushedFilter(plan, cheapest.order[position]!).glob !== null
  )
    return null;

  let selected: JoinSearchState | null = null;
  for (let i = 0; i < next.length; ) {
    let best = next[i++]!;
    while (i < next.length && next[i]!.order[position] === best.order[position]) {
      const candidate = next[i++]!;
      if (candidate.estimate.cost < best.estimate.cost) best = candidate;
    }
    const output = best.estimate.rows;
    if (output >= rows) continue;
    if (
      selected === null ||
      output < selected.estimate.rows ||
      (output === selected.estimate.rows && cheaperJoinState(best, selected))
    )
      selected = best;
  }
  return selected;
}

function searchJoinIsland(
  plan: SelectPlan,
  rels: ScopeRel[],
  prefix: JoinSearchState | null,
  island: number[],
  snap: Snapshot,
  eng: Engine,
): JoinSearchState | null {
  const deps = joinDependencies(plan);
  // Ordinary access depends on the relation and query, never the prefix.
  const scans: ScanCandidate[][] = [];
  for (const ordinal of island) {
    scans[ordinal] = inventoryJoinScanCandidates(plan, rels[ordinal]!, snap, eng);
  }
  const driver = plan.planRequest?.[0];
  if (driver) {
    const accesses = scans[driver.ordinal]?.filter((access) =>
      matchesDecision(driver, driver.ordinal, "scan", access.identity),
    );
    if (!accesses?.length) {
      plan.phys.unavailableStep = 1;
      return null;
    }
    scans[driver.ordinal] = accesses;
  }
  function completionCost(state: JoinSearchState): bigint {
    if (state.order.length !== plan.rels.length) return state.estimate.cost;
    installJoinSearchState(plan, state);
    plan.phys.joinPkOrdered =
      state.satisfiesQueryOrder && joinPkOrderedForCandidate(plan, rels, snap);
    return eng.estimateSelectPlanCost(plan);
  }
  let completed: JoinSearchState[];
  if (island.length <= JOIN_DP_LIMIT) {
    const caches = joinAccessCaches(plan, rels);
    const frontiers: JoinSearchState[][] = Array.from(
      { length: (1 << island.length) * 2 },
      () => [],
    );
    if (prefix !== null) {
      insertJoinFrontier(frontiers[joinFrontierIndex(0, prefix.satisfiesQueryOrder)]!, prefix);
    } else {
      for (const ordinal of island) {
        if (driver && ordinal !== driver.ordinal) continue;
        for (const access of scans[ordinal]!) {
          const state = initialJoinSearchState(
            plan,
            rels,
            ordinal,
            access,
            snap,
            eng,
            caches?.[ordinal],
          );
          insertJoinFrontier(
            frontiers[joinFrontierIndex(islandMask(state, island), state.satisfiesQueryOrder)]!,
            state,
          );
        }
      }
    }
    const firstSize = prefix === null ? 1 : 0;
    for (let size = firstSize; size < island.length; size++) {
      for (let mask = 0; mask < 1 << island.length; mask++) {
        if (popcount(mask) !== size) continue;
        for (const ordered of [false, true]) {
          const bucket = joinFrontierIndex(mask, ordered);
          for (const state of frontiers[bucket]!) {
            expandJoinSearchState(
              plan,
              rels,
              state,
              island,
              deps,
              scans,
              snap,
              eng,
              caches,
              (candidate, inner) => {
                const next = mask | (1 << island.indexOf(inner));
                insertJoinFrontier(frontiers[joinFrontierIndex(next, ordered)]!, candidate);
              },
            );
          }
          frontiers[bucket]!.length = 0;
        }
      }
    }
    const full = (1 << island.length) - 1;
    completed = [
      ...frontiers[joinFrontierIndex(full, false)]!,
      ...frontiers[joinFrontierIndex(full, true)]!,
    ];
  } else {
    const starts =
      prefix === null ? greedyJoinStarts(plan, rels, island, scans, snap, eng) : [prefix];
    const targetLength = (prefix?.order.length ?? 0) + island.length;
    let winner: JoinSearchState | null = null;
    let winnerCost = 0n;
    let continuation: JoinSearchState | null = null;
    // Try the selective start first. Only the winning walk gets another
    // continuation, after all initial starts have competed.
    for (let remaining = starts.length; remaining >= 0; remaining--) {
      let state: JoinSearchState | null = remaining === 0 ? continuation : starts[remaining - 1]!;
      if (state === null) break;
      let alternate: JoinSearchState | null = null;
      while (state.order.length < targetLength) {
        // Without LIMIT the prefix cost is a lower bound on the completed score.
        if (winner !== null && plan.limit === null && state.estimate.cost > winnerCost) break;
        // The inventory is already in structural order. Keep the first minimum.
        const next = expandJoinSearchState(plan, rels, state, island, deps, scans, snap, eng);
        if (next.length === 0) return null;
        let cheapest = next[0]!;
        for (const candidate of next) {
          if (candidate.estimate.cost < cheapest.estimate.cost) cheapest = candidate;
        }
        if (remaining > 0 && alternate === null)
          alternate = selectiveJoinContinuation(plan, state, cheapest, next);
        state = cheapest;
      }
      if (state.order.length < targetLength) continue;
      if (winner === null && starts.length === 1 && alternate === null) return state;
      const cost = completionCost(state);
      if (
        winner === null ||
        cost < winnerCost ||
        (cost === winnerCost && compareJoinSearchState(state, winner) < 0)
      ) {
        winner = state;
        winnerCost = cost;
        continuation = alternate;
      }
    }
    return winner;
  }
  if (completed.length === 1) return completed[0]!;
  let winner: JoinSearchState | null = null;
  let winnerCost = 0n;
  for (const state of completed.sort(compareJoinSearchState)) {
    const cost = completionCost(state);
    if (winner === null || cost < winnerCost) {
      winner = state;
      winnerCost = cost;
    }
  }
  return winner;
}

function appendFixedJoinRelation(
  plan: SelectPlan,
  rels: ScopeRel[],
  state: JoinSearchState | null,
  ordinal: number,
  bound: ScanBound | null,
  inlBound: ScanBound | null,
  snap: Snapshot,
  eng: Engine,
): JoinSearchState {
  const accessBound = inlBound ?? bound;
  const access: JoinSearchAccess = {
    identity: scanIdentityForBound(accessBound),
    bound: accessBound,
    inl: inlBound !== null,
    onIndex: ordinal === 0 ? -1 : ordinal - 1,
  };
  const next: JoinSearchState =
    state === null
      ? {
          order: [ordinal],
          access: [access],
          steps: [],
          estimate: { ...emptyPlanEstimate(), cost: 0n },
          satisfiesQueryOrder: false,
        }
      : cloneJoinSearchState(state);
  if (state !== null) {
    next.order.push(ordinal);
    next.access.push(access);
    // Include the authored join ordinal even for ON-less barrier steps so LEFT/RIGHT/FULL and the
    // exact INNER/CROSS spelling remain recoverable by the mixed-tree estimator/executor.
    next.steps.push({ hashJoin: null, onIndices: [ordinal - 1] });
  }
  next.satisfiesQueryOrder = false;
  refreshJoinSearchState(plan, next, eng);
  if (inlBound === null || state === null) return next;
  // Keep the probe with its joint ON/WHERE proof. All alternatives append
  // the same edge, preserving the authored join kind and predicate.
  let winner = next;
  const onIndices = [ordinal - 1];
  const hashJoin = buildHashJoinPlanForOns(plan, rels, state.order, ordinal, onIndices, true);
  for (const scan of inventoryJoinScanCandidates(plan, rels[ordinal]!, snap, eng)) {
    for (const hash of hashJoin === null ? [null] : [hashJoin, null]) {
      const candidate = cloneJoinSearchState(state);
      candidate.order.push(ordinal);
      candidate.access.push({
        identity: scan.identity,
        bound: scan.bound,
        inl: false,
        onIndex: -1,
      });
      candidate.steps.push({ hashJoin: hash, onIndices });
      candidate.satisfiesQueryOrder = false;
      refreshJoinSearchState(plan, candidate, eng);
      if (cheaperJoinState(candidate, winner)) winner = candidate;
    }
  }
  return winner;
}

type JoinSearchSegment =
  | { kind: "island"; ordinals: number[] }
  | { kind: "fixed"; ordinal: number };

function joinSearchSegments(plan: SelectPlan): JoinSearchSegment[] {
  const base = (ordinal: number): boolean => {
    const rel = plan.rels[ordinal]!;
    return (
      !rel.lateral && rel.srf === undefined && rel.cte === undefined && rel.derived === undefined
    );
  };
  const movableEdge = (right: number): boolean => {
    const kind = plan.joins[right - 1]!.kind;
    return kind === "inner" || kind === "cross";
  };
  const segments: JoinSearchSegment[] = [];
  let ordinal = 0;
  while (ordinal < plan.rels.length) {
    const canStart = base(ordinal) && (ordinal === 0 || movableEdge(ordinal));
    if (!canStart) {
      segments.push({ kind: "fixed", ordinal });
      ordinal++;
      continue;
    }
    const island = [ordinal++];
    while (ordinal < plan.rels.length && base(ordinal) && movableEdge(ordinal)) {
      island.push(ordinal++);
    }
    if (island.length >= 2) segments.push({ kind: "island", ordinals: island });
    else segments.push({ kind: "fixed", ordinal: island[0]! });
  }
  return segments;
}

// P8's bounded deterministic N-way island search. Semantic fences remain fixed in source order;
// each maximal all-base INNER/CROSS run on either side is searched independently.
function ruleCostedNWayJoin(plan: SelectPlan, rels: ScopeRel[], snap: Snapshot, eng: Engine): void {
  const n = plan.rels.length;
  if (n < 3 || rels.length !== n || plan.joins.length + 1 !== n) return;
  const segments = joinSearchSegments(plan);
  if (
    !segments.some((segment) => segment.kind === "island") &&
    plan.phys.relINLBounds.every((b) => b === null)
  )
    return;
  const legacyBounds = [...plan.phys.relBounds];
  const legacyINLBounds = [...plan.phys.relINLBounds];
  let state: JoinSearchState | null = null;
  for (const segment of segments) {
    if (segment.kind === "island") {
      state = searchJoinIsland(plan, rels, state, segment.ordinals, snap, eng);
      if (state === null) return;
    } else {
      state = appendFixedJoinRelation(
        plan,
        rels,
        state,
        segment.ordinal,
        legacyBounds[segment.ordinal] ?? null,
        legacyINLBounds[segment.ordinal] ?? null,
        snap,
        eng,
      );
    }
  }
  if (state === null) return;
  installJoinSearchState(plan, state);
  plan.phys.joinPkOrdered =
    state.satisfiesQueryOrder && joinPkOrderedForCandidate(plan, rels, snap);
}

// ruleIndexNestedLoop — index-nested-loop pushdown (cost.md §3 "JOIN"): a join inner relation
// whose primary key / indexed column is compared to a SIBLING column of an earlier relation
// (`a JOIN b ON b.pk = a.x`) is re-materialized per outer row, seeking instead of full-scanning —
// O(N·M) → O(N·log M). Detected from the join's ON and the WHERE. Gated to a base table (an SRF /
// derived table / CTE / lateral item has no store to seek) that is the RIGHT/nullable side of an
// INNER/CROSS/LEFT join (a RIGHT/FULL preserved side cannot be bounded per outer row). rels[0] has
// no earlier relation; relation i's join is plan.joins[i-1]. A non-null entry takes precedence
// over the once-materialized relBounds.
function ruleIndexNestedLoop(
  plan: SelectPlan,
  rels: ScopeRel[],
  snap: Snapshot,
  eng: Engine,
): void {
  plan.phys.relINLBounds = rels.map((rel, i) => {
    if (
      i === 0 ||
      plan.rels[i]!.srf !== undefined ||
      plan.rels[i]!.derived !== undefined ||
      plan.rels[i]!.cte !== undefined ||
      plan.rels[i]!.lateral
    ) {
      return null;
    }
    const k = plan.joins[i - 1]!.kind;
    if (k !== "inner" && k !== "cross" && k !== "left") return null;
    return detectINLBound(plan, i - 1, rel, snap, eng);
  });
}

// ruleOrderByPkScan — ORDER BY satisfied by primary-key scan order (spec/design/cost.md §3): a
// single base table, non-aggregate SELECT whose ORDER BY keys are a prefix of the relation's
// PRIMARY KEY columns — collation-matching the column's stored key form, all in one direction
// (ASC ⇒ forward scan, DESC ⇒ a reverse scan over the full PK) — needs no sort, since the table
// scan already yields rows in that order. The streaming scan then elides the sort (and, with a
// LIMIT, short-circuits a top-N). DISTINCT is allowed: the dedup runs streaming in scan order,
// keeping the first occurrence, and the sort is elided (cost.md §3 "DISTINCT").
function ruleOrderByPkScan(plan: SelectPlan, rels: ScopeRel[], snap: Snapshot): void {
  const pkDir =
    !plan.isAgg &&
    plan.order.length > 0 &&
    plan.orderExprs.length === 0 &&
    plan.rels.length === 1 &&
    plan.rels[0]!.srf === undefined &&
    plan.rels[0]!.cte === undefined &&
    plan.rels[0]!.derived === undefined &&
    scanBoundHasStorageOrder(plan.phys.relBounds[0])
      ? orderSatisfiedByPK(snap, rels[0]!.table, plan.rels[0]!.offset, plan.order)
      : null;
  plan.phys.pkOrdered = pkDir !== null;
  plan.phys.pkReverse = pkDir?.reverse ?? false;
}

// ruleOrderByIndexScan — ORDER BY satisfied by SECONDARY-INDEX scan order (cost.md §3): when the
// PK scan does NOT satisfy the order but a B-tree index's columns do, and there is a LIMIT, walk
// that index and point-look-up each row — a top-N that avoids the blocking sort. Gated to a LIMIT
// and, when a WHERE bound exists, only when that bound walks the same index in the same order;
// mutually exclusive with pkOrdered.
function ruleOrderByIndexScan(
  plan: SelectPlan,
  rels: ScopeRel[],
  snap: Snapshot,
  eng: Engine,
): void {
  const candidate =
    !plan.isAgg &&
    !plan.hasWindow &&
    !plan.distinct &&
    !plan.phys.pkOrdered &&
    plan.limit !== null &&
    plan.order.length > 0 &&
    plan.orderExprs.length === 0 &&
    plan.rels.length === 1 &&
    plan.rels[0]!.srf === undefined &&
    plan.rels[0]!.cte === undefined &&
    plan.rels[0]!.derived === undefined
      ? orderSatisfiedByIndex(
          snap,
          rels[0]!.table,
          plan.rels[0]!.offset,
          plan.order,
          accessPredicate(plan),
          eng,
        )
      : null;
  const bound = plan.phys.relBounds[0]!;
  plan.phys.indexOrder =
    candidate !== null &&
    (bound === null ||
      (bound.kind === "index" && bound.index.nameKey === candidate.nameKey) ||
      (bound.kind === "indexSet" && bound.indexSet.nameKey === candidate.nameKey))
      ? candidate
      : null;
}

// ruleJoinPkOrdered — ORDER BY satisfied by the OUTER relation's PK scan order in a two-table
// INNER/CROSS join (cost.md §3 "JOIN"): the join drives/probes the outer (rels[0]) in PK order, so
// the join output is already in (outer PK, inner key) order — the sort is elided, and with a LIMIT
// the loop short-circuits a top-N. Gated to exactly two non-lateral base relations, an INNER/CROSS
// join, a LIMIT, and a FORWARD outer-PK order with NO key beyond the outer PK (an extra key is a
// real tie-break the outer scan order does not satisfy — the outer PK is not unique over the join
// output). The outer must carry no non-PK bound (a PK bound / no bound keeps it in PK order); the
// optional inner INL must be PK/B-tree so its per-outer materialization preserves eager key order.
function ruleJoinPkOrdered(plan: SelectPlan, rels: ScopeRel[], snap: Snapshot): void {
  plan.phys.joinPkOrdered = joinPkOrderedForCandidate(plan, rels, snap);
}

function joinPkOrderedForCandidate(plan: SelectPlan, rels: ScopeRel[], snap: Snapshot): boolean {
  if (
    plan.rels.length < 2 ||
    rels.length !== plan.rels.length ||
    plan.joins.length + 1 !== plan.rels.length
  ) {
    return false;
  }
  const outer = physicalRelOrdinal(plan, 0);
  const inner = physicalRelOrdinal(plan, plan.rels.length - 1);
  if (
    !plan.isAgg &&
    !plan.hasWindow &&
    !plan.distinct &&
    plan.order.length > 0 &&
    plan.orderExprs.length === 0 &&
    plan.limit !== null &&
    plan.joins.every((join) => join.kind === "inner" || join.kind === "cross") &&
    plan.rels.every(
      (r) =>
        r.lateral !== true && r.srf === undefined && r.cte === undefined && r.derived === undefined,
    ) &&
    !needsEagerScan(plan.phys.relBounds[outer]) &&
    plan.phys.relINLBounds[outer] === null &&
    (plan.phys.relINLBounds[inner] === null ||
      plan.phys.relINLBounds[inner]!.kind === "pk" ||
      plan.phys.relINLBounds[inner]!.kind === "index" ||
      plan.phys.relINLBounds[inner]!.kind === "gin" ||
      plan.phys.relINLBounds[inner]!.kind === "gist") &&
    plan.order.length <= pkIndices(rels[outer]!.table).length
  ) {
    const dir = orderSatisfiedByPK(snap, rels[outer]!.table, plan.rels[outer]!.offset, plan.order);
    return dir !== null && !dir.reverse;
  }
  return false;
}

// ruleOrderByLimitTopK — bounded selection for a BLOCKING ORDER BY with a constant LIMIT. Plain
// SELECT pre-sort rows have one deterministic sequence across base scans, joins, SRFs, CTEs, and
// derived relations. DISTINCT, aggregate/group, and window plans stay excluded. Earlier sort
// elision rules win. LIMIT 0 records K=0 regardless of OFFSET; bigint addition cannot overflow.
function ruleOrderByLimitTopK(plan: SelectPlan): void {
  if (
    plan.isAgg ||
    plan.hasWindow ||
    plan.distinct ||
    plan.distinctOn > 0 ||
    plan.order.length === 0 ||
    plan.limit === null ||
    plan.phys.pkOrdered ||
    plan.phys.indexOrder !== null ||
    plan.phys.joinPkOrdered
  ) {
    return;
  }
  if (plan.limit === 0n) {
    plan.phys.topK = 0n;
    return;
  }
  const k = (plan.offset ?? 0n) + plan.limit;
  if (k <= 9223372036854775807n) plan.phys.topK = k;
}

// Replace a blocking top-k with best-first traversal (gist.md §6.2). Keep only the
// probe position in the plan so every execution uses its own parameter or outer row.
function ruleGistNearest(plan: SelectPlan, rels: ScopeRel[], snap: Snapshot, eng: Engine): void {
  if (
    plan.phys.topK === null ||
    plan.phys.topK === 0n ||
    rels.length !== 1 ||
    !rels[0]!.base ||
    isAttachmentScope(rels[0]!.db) ||
    plan.phys.relBounds[0] !== null ||
    whereContradiction(plan) ||
    (plan.filter !== null && !pushdownSafe(plan.filter)) ||
    plan.orderExprs.length !== 1 ||
    plan.order[0]!.idx !== plan.rels[0]!.colCount ||
    plan.order[0]!.descending ||
    plan.order[0]!.nullsFirst
  )
    return;
  const rel = rels[0]!;
  if (
    plan.order.length > 1 &&
    orderSatisfiedByPK(snap, rel.table, rel.offset, plan.order.slice(1))?.reverse !== false
  )
    return;
  const expr = plan.orderExprs[0]!;
  if (
    expr.kind !== "hostFunc" ||
    !expr.op ||
    expr.operator === null ||
    expr.args.length !== 2 ||
    expr.argTypes.length !== 2 ||
    !expr.strict ||
    expr.fn.volatility !== "immutable" ||
    expr.result !== "f64"
  )
    return;
  for (const idx of rel.table.indexes) {
    if (idx.kind !== "gist" || idx.keys.length !== 1 || idx.predicate) continue;
    const key = gistProbeKeys(idx, rel, eng, () => false)?.[0];
    if (!key || key.colType.kind !== "host" || layoutGistScalar(key.colType.layout)) continue;
    const type = typeHostEntry(key.colType);
    const host = type.gistClass(key.gistName);
    if (!host?.ordering.length || type.unavailable !== "") continue;
    for (const [i, arg] of expr.args.entries()) {
      if (!keyMatches(key.key, arg)) continue;
      const probe = expr.args[1 - i]!;
      if (probe.kind !== "outerColumn" && !(rexprIsConstant(probe) && nonTrapping(probe))) continue;
      for (const order of host.ordering) {
        if (i === 0) {
          if (order.symbol !== expr.name || order.fn !== expr.id) continue;
        } else {
          if (order.symbol !== expr.operator.commutator) continue;
          if (order.right !== sigName(expr.operator.left)) continue;
        }
        plan.phys.nearest = { name: idx.name, probeArg: 1 - i, prepare: order.prepare };
        plan.phys.topK = null;
        return;
      }
    }
  }
}
