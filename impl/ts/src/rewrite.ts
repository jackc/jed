// Logical rewrite rules — Stage 2 of the planner (spec/design/planner.md §3). The stage runs after
// resolve has built the logical plan and before optimizeSelect chooses access paths. Its rules are
// pure plan→plan transforms: they never execute anything and never read a parameter value. Mirrors
// impl/go rewrite.go. (The executor.ts ↔ rewrite.ts function cycle follows the optimize.ts
// precedent.)
//
// The predicate rewrite keeps the complete WHERE and authored ON trees for access proofs. It
// can fill an empty CROSS edge with WHERE equalities and records the remaining split in plan.pushdown:
//
//   - contradiction: the WHERE's top-level AND-chain is provably never TRUE from plan-time
//     literals alone, so no relation is read and the FROM produces no rows (planner.md §3.1);
//   - WHERE pushdown: each structurally safe single-relation conjunct of a relation no outer join
//     NULL-extends moves into a derived table's body, or runs as that relation's rows are read, and
//     only the remaining conjuncts are re-applied to the joined rows (planner.md §3.2);
//   - ON pushdown: the same for a join's ON conjunct over the join's NULL-extended side, or either
//     side of an INNER join (planner.md §3.3).
//
// A body pushdown is the one decision that changes a predicate: planSelect plans the derived body
// again with the moved conjuncts appended to its WHERE — to each SELECT of a set operation, and
// below a grouped SELECT's grouping (bodyPushes).

import type { JoinKind } from "./ast.ts";
import type { PlanRel, QueryPlan, RExpr, ResolvedType, ScopeRel, SelectPlan } from "./executor.ts";
import { hashJoinKeyType } from "./optimize.ts";
import {
  estimatorComparisonParts,
  estimatorComparisonSatisfied,
  estimatorConjunctionContradictory,
  estimatorFlattenBoolean,
  estimatorIsNull,
  estimatorLiteral,
  estimatorLiteralCmp,
  estimatorValue,
  orderFilterConjuncts,
} from "./executor.ts";
import {
  armWidening,
  conjunctLossy,
  likePatternProven,
  regexPatternProven,
  nonMatchingBody,
  nonTrapping,
} from "./trap_class.ts";

// Keep dependency expansion available during resolution, then discard implicit
// keys unused by simple grouped outputs. Aggregate inputs use source slots.
export function pruneDependentGroupKeys(p: SelectPlan, explicit: number): void {
  const width = p.groupKeys.length;
  const set = p.groupSets[0];
  if (
    width === explicit ||
    p.groupSets.length !== 1 ||
    !set ||
    set.keyCols.length !== width ||
    set.keyCols.some((col, i) => col !== p.groupKeys[i]) ||
    p.groupExprs.length ||
    p.groupingSpecs.length ||
    p.hasWindow ||
    p.having ||
    p.aggSpecs.some((a) => a.plan === "mode" || a.osaFrac || a.hypo || a.host)
  ) {
    return;
  }
  const used = new Set(p.order.map((key) => key.idx));
  const outputs = [p.projections, p.orderExprs];
  for (const exprs of outputs) {
    for (const e of exprs) {
      if (e.kind !== "column") return;
      used.add(e.index);
    }
  }
  const position: number[] = [];
  const keys: number[] = [];
  for (const [i, col] of p.groupKeys.entries()) {
    if (i < explicit || used.has(i)) {
      position[i] = keys.length;
      keys.push(col);
    }
  }
  if (keys.length === width) return;
  const rebase = (i: number) => (i < width ? position[i]! : i - (width - keys.length));
  for (const exprs of outputs) {
    for (const [i, e] of exprs.entries()) {
      if (e.kind === "column") exprs[i] = { ...e, index: rebase(e.index) };
    }
  }
  for (const key of p.order) key.idx = rebase(key.idx);
  p.groupKeys = keys;
  set.keyCols = keys;
  set.slotSrc.length = keys.length;
}

// WherePushdown is the stage-2 predicate split. relFilters / relLocal hold one entry per relation
// (null: nothing scan-pushed); residual is the post-join WHERE when whereSplit (null when every
// conjunct moved); onResidual[k] is join k's remaining ON when onSplit[k].
export type WherePushdown = {
  contradiction: boolean;
  pairPlaced?: boolean;
  // relFilters are the scan-pushed filters in the plan's global slot numbering (EXPLAIN, estimator).
  relFilters: (RExpr | null)[];
  // relLocal are the same filters rebased to the relation's own row (execution).
  relLocal: (RExpr | null)[];
  // whereSplit reports that at least one WHERE conjunct moved, so residual replaces filter.
  whereSplit: boolean;
  residual: RExpr | null;
  // owners records, per top-level WHERE conjunct in source order, whether it moved (>= 0: the
  // relation or its incoming edge; -1: residual). The uncorrelated-subquery fold replaces a folded conjunct
  // node rather than overwriting it in place (Go/Rust do), so refreshPushdownResiduals rebuilds the
  // residuals from the folded predicates.
  owners: number[];
  // onSplit[k] reports that join k's ON lost at least one conjunct; onResidual[k] then replaces it
  // at execution (null: the join has no ON predicate left). onMoved[k] is the per-conjunct moved
  // flag of join k's flattened ON (the fold refresh, as owners).
  onSplit: boolean[];
  onResidual: (RExpr | null)[];
  onMoved: boolean[][];
  // bodyPushes[i] is the conjuncts moved into derived relation i's body, rebased to the body's
  // output columns, in source order. planSelect consumes it by planning the body again (null after).
  bodyPushes: RExpr[][] | null;
  // access is the stage-3 access predicate when an ON conjunct was scan-pushed: the complete WHERE
  // AND each scan-pushed ON conjunct in source order (null: the access predicate is the WHERE).
  // accessOn lists those scan-pushed ON conjuncts (the fold refresh rebuilds access from them).
  access: RExpr | null;
  accessOn: RExpr[];
};

// postJoinFilter is the WHERE that remains to be evaluated over the joined rows: the residual after
// a WHERE pushdown, otherwise the complete WHERE. A contradiction never reaches it (no row is
// produced).
export function postJoinFilter(sp: SelectPlan): RExpr | null {
  const pd = sp.pushdown;
  if (pd !== null && !pd.contradiction && pd.whereSplit) return pd.residual;
  return sp.filter;
}

// joinOn is the ON that join k evaluates over its candidate pairs: the residual after an ON
// pushdown (null when nothing remains), otherwise the complete ON (planner.md §3.3).
export function joinOn(sp: SelectPlan, k: number): RExpr | null {
  const pd = sp.pushdown;
  if (pd !== null && !pd.contradiction && pd.onSplit[k] === true) return pd.onResidual[k] ?? null;
  return sp.joins[k]!.on;
}

// accessPredicate is the predicate stage 3 reads for single-relation access paths: the complete
// WHERE, AND every ON conjunct scan-pushed to a relation — for its relation such a conjunct is a
// WHERE conjunct, so it may bound that relation's scan (planner.md §3.3).
export function accessPredicate(sp: SelectPlan): RExpr | null {
  const pd = sp.pushdown;
  if (pd !== null && !pd.contradiction && pd.access !== null) return pd.access;
  return sp.filter;
}

// whereContradiction reports that stage 2 proved the WHERE never TRUE.
export function whereContradiction(sp: SelectPlan): boolean {
  return sp.pushdown?.contradiction === true;
}

// pushedFilter returns relation ri's scan-pushed filter, global (glob) and rebased (local), or nulls.
export function pushedFilter(
  sp: SelectPlan,
  ri: number,
): { glob: RExpr | null; local: RExpr | null } {
  const pd = sp.pushdown;
  if (pd === null || pd.contradiction || pd.relFilters.length === 0) {
    return { glob: null, local: null };
  }
  return { glob: pd.relFilters[ri] ?? null, local: pd.relLocal[ri] ?? null };
}

// PushedConjunct is one conjunct moved by stage 2, in source order: to relation ri's body (body,
// already rewritten to body slots) or to its scan.
type PushedConjunct = { expr: RExpr; ri: number; body: boolean; on: boolean };

function contradictionPushdown(): WherePushdown {
  return {
    contradiction: true,
    relFilters: [],
    relLocal: [],
    whereSplit: false,
    residual: null,
    owners: [],
    onSplit: [],
    onResidual: [],
    onMoved: [],
    bodyPushes: null,
    access: null,
    accessOn: [],
  };
}

// Bind each empty CROSS edge to its first eligible earlier relation. Include all keys
// for that pair, leaving other partners in WHERE so the edge can become ready early.
function whereJoinEdges(
  plan: SelectPlan,
  rels: ScopeRel[],
  terms: RExpr[],
): Map<RExpr, number> | null {
  if (
    !terms.length ||
    terms.length > 64 ||
    !plan.joins.some((j) => j.kind === "cross" && j.on === null) ||
    plan.rels.some((r) => r.srf || r.lateral || r.derived || r.cte !== undefined) ||
    plan.joins.some(
      (j) => (j.kind !== "inner" && j.kind !== "cross") || (j.on && !pushdownSafe(j.on)),
    ) ||
    !terms.every(pushdownSafe)
  )
    return null;
  const moved = new Map<RExpr, number>();
  const partner = new Map<number, number>();
  for (const c of terms) {
    if (c.kind !== "compare" || c.op !== "eq" || c.lhs.kind !== "column" || c.rhs.kind !== "column")
      continue;
    const x = relationOfSlot(plan, c.lhs.index);
    const y = relationOfSlot(plan, c.rhs.index);
    if (x < 0 || y < 0 || x === y) continue;
    const earlier = Math.min(x, y);
    const later = Math.max(x, y);
    const edge = plan.joins[later - 1]!;
    if (
      partner.has(later)
        ? partner.get(later) !== earlier
        : edge.kind !== "cross" || edge.on !== null
    )
      continue;
    if (!hashJoinKeyType(rels, c.lhs.index, c.rhs.index)) continue;
    partner.set(later, earlier);
    edge.kind = "inner";
    edge.on = andConjunct(edge.on, c);
    moved.set(c, later);
  }
  return moved;
}

// rewriteWhere is the stage-2 driver: contradiction detection first (it subsumes pushdown), then
// ON pushdown (join order) and WHERE pushdown, whose moved conjuncts are collected in that source
// order. A plan without a WHERE or an ON is untouched.
export function rewriteWhere(plan: SelectPlan, rels: ScopeRel[]): void {
  const conjuncts: RExpr[] = [];
  if (plan.filter !== null) {
    estimatorFlattenBoolean(plan.filter, "and", conjuncts);
    if (whereConjunctsContradict(conjuncts)) {
      plan.pushdown = contradictionPushdown();
      return;
    }
  }
  const edges = whereJoinEdges(plan, rels, conjuncts);
  const bodies = plan.rels.map(bodyPushable);
  // target decides the form a pushdown-safe single-relation conjunct takes (planner.md §3.2):
  // into a body-pushable derived body when every referenced output is a bare body column, else
  // a scan pushdown when the SELECT has another relation to join, else nothing.
  const target = (c: RExpr, ri: number): PushedConjunct | null => {
    if (!pushdownSafe(c)) return null;
    const body = bodies[ri];
    // A conjunct that may separate equal values moves only into a body that matches no rows
    // (planner.md §3.2).
    if (body !== null && body !== undefined && (!conjunctLossy(c) || nonMatchingBody(body))) {
      const moved = bodyConjunct(c, plan.rels[ri]!.offset, body);
      if (moved !== null) return { expr: moved, ri, body: true, on: false };
    }
    // A dependent join reruns the body for each left row. It has no separate scan filter.
    if (plan.rels[ri]!.lateral === true || plan.rels.length < 2) return null;
    return { expr: c, ri, body: false, on: false };
  };

  const pushes: PushedConjunct[] = [];
  const onSplit = plan.joins.map(() => false);
  const onResidual: (RExpr | null)[] = plan.joins.map(() => null);
  const onMoved: boolean[][] = plan.joins.map(() => []);
  // prefixNullable[i] marks a relation NULL-extended by an earlier join (joins[0..k-1]).
  const prefixNullable = plan.rels.map(() => false);
  plan.joins.forEach((j, k) => {
    if (j.on !== null) {
      const onConjuncts: RExpr[] = [];
      estimatorFlattenBoolean(j.on, "and", onConjuncts);
      let residual: RExpr | null = null;
      for (const c of onConjuncts) {
        const ri = conjunctSingleRelation(plan, c);
        if (ri >= 0 && onPushdownSide(j.kind, k, ri, prefixNullable)) {
          const p = target(c, ri);
          if (p !== null) {
            p.on = true;
            pushes.push(p);
            onSplit[k] = true;
            onMoved[k]!.push(true);
            continue;
          }
        }
        onMoved[k]!.push(false);
        residual = andConjunct(residual, c);
      }
      onResidual[k] = residual;
    }
    markJoinNullable(prefixNullable, j.kind, k);
  });

  let whereSplit = false;
  let residual: RExpr | null = null;
  const owners: number[] = [];
  const nullable = prefixNullable; // after the loop: every relation an outer join NULL-extends
  for (const c of conjuncts) {
    const edge = edges?.get(c);
    if (edge !== undefined) {
      whereSplit = true;
      owners.push(edge);
      continue;
    }
    const ri = conjunctSingleRelation(plan, c);
    if (ri >= 0 && !nullable[ri]) {
      const p = target(c, ri);
      if (p !== null) {
        pushes.push(p);
        whereSplit = true;
        owners.push(ri);
        continue;
      }
    }
    if (c.kind === "or") appendNecessaryFilters(plan, c, pushes);
    owners.push(-1);
    residual = andConjunct(residual, c);
  }
  if (pushes.length === 0 && !whereSplit) return;
  const pd: WherePushdown = {
    contradiction: false,
    relFilters: plan.rels.map(() => null),
    relLocal: plan.rels.map(() => null),
    whereSplit,
    residual,
    owners,
    onSplit,
    onResidual,
    onMoved,
    bodyPushes: plan.rels.map(() => []),
    access: null,
    accessOn: [],
  };
  let access = plan.filter;
  for (const p of pushes) {
    if (p.body) {
      pd.bodyPushes![p.ri]!.push(p.expr);
      continue;
    }
    pd.relFilters[p.ri] = andConjunct(pd.relFilters[p.ri]!, p.expr);
    if (p.on) {
      access = andConjunct(access, p.expr);
      pd.access = access;
      pd.accessOn.push(p.expr);
    }
  }
  pd.relFilters.forEach((f, ri) => {
    if (f === null) return;
    // A relation's pushed ON and WHERE conjuncts form one filter, cost-ordered together (planner.md
    // §3.0).
    const ordered = orderFilterConjuncts(f);
    pd.relFilters[ri] = ordered;
    pd.relLocal[ri] = rebaseColumns(ordered, plan.rels[ri]!.offset);
  });
  plan.pushdown = pd;
}

// refreshPushdownResiduals rebuilds a pushdown's residual WHERE, residual ONs, and access predicate
// from the (folded) predicates after the uncorrelated-subquery fold has replaced plan.filter's and
// the joins' ON conjunct nodes. The fold never changes the top-level AND shape (a folded subquery
// becomes one constant/IN node), and a moved conjunct holds no subquery, so the pushed filters and
// body pushes are unaffected and each split by moved flag is unchanged.
export function refreshPushdownResiduals(plan: SelectPlan): void {
  const pd = plan.pushdown;
  // Pair placement proves every WHERE and ON safe, excluding any subquery.
  if (pd === null || pd.contradiction || pd.pairPlaced) return;
  plan.joins.forEach((j, k) => {
    if (!pd.onSplit[k] || j.on === null) return;
    const conjuncts: RExpr[] = [];
    estimatorFlattenBoolean(j.on, "and", conjuncts);
    const moved = pd.onMoved[k]!;
    if (conjuncts.length !== moved.length) return;
    let residual: RExpr | null = null;
    conjuncts.forEach((c, i) => {
      if (!moved[i]) residual = andConjunct(residual, c);
    });
    pd.onResidual[k] = residual;
  });
  if (plan.filter !== null) {
    const conjuncts: RExpr[] = [];
    estimatorFlattenBoolean(plan.filter, "and", conjuncts);
    if (pd.whereSplit && conjuncts.length === pd.owners.length) {
      let residual: RExpr | null = null;
      conjuncts.forEach((c, i) => {
        if (pd.owners[i]! < 0) residual = andConjunct(residual, c);
      });
      pd.residual = residual;
    }
  }
  if (pd.access !== null) {
    let access = plan.filter;
    for (const c of pd.accessOn) access = andConjunct(access, c);
    pd.access = access;
  }
}

// onPushdownSide reports whether join k's kind lets an ON conjunct over relation ri move to that
// relation (planner.md §3.3): either input of INNER, the NULL-extended input of LEFT/RIGHT, never
// FULL. A left input must not already be NULL-extended by an earlier join.
function onPushdownSide(kind: JoinKind, k: number, ri: number, prefixNullable: boolean[]): boolean {
  const right = ri === k + 1;
  switch (kind) {
    case "inner":
      return right || (ri <= k && !prefixNullable[ri]);
    case "left":
      return right;
    case "right":
      return ri <= k && !prefixNullable[ri];
    default:
      return false;
  }
}

// markJoinNullable records the relations join k NULL-extends in the left-deep FROM: joins[k]
// attaches rels[k+1] to the accumulated rels[0..k].
function markJoinNullable(nullable: boolean[], kind: JoinKind, k: number): void {
  if (kind === "left" || kind === "full") nullable[k + 1] = true;
  if (kind === "right" || kind === "full") {
    for (let i = 0; i <= k; i++) nullable[i] = true;
  }
}

// bodyPushable returns a derived relation's body when conjuncts may move into it (planner.md §3.2):
// a body-pushable SELECT or a set operation of them. null otherwise (any
// other relation, or a VALUES / nested WITH body).
function bodyPushable(rel: PlanRel): QueryPlan | null {
  if (rel.derived === undefined || !queryBodyPushable(rel.derived)) {
    return null;
  }
  return rel.derived;
}

// queryBodyPushable is the structural half of body-pushability (planner.md §3.2): a SELECT with no
// LIMIT or OFFSET that is either ungrouped or grouped by exactly one grouping set with at least one
// key (window functions admitted — bodyInputColumn then requires every window to partition by the
// column; DISTINCT ON admitted — it then requires the column to be an ON key); or a set operation
// without LIMIT/OFFSET whose two arms are body-pushable.
function queryBodyPushable(q: QueryPlan): boolean {
  switch (q.kind) {
    case "select":
      if (q.limit !== null || q.offset !== null) return false;
      return !q.isAgg || (q.groupSets.length === 1 && q.groupKeys.length > 0);
    case "setOp":
      return (
        q.limit === null &&
        q.offset === null &&
        queryBodyPushable(q.lhs) &&
        queryBodyPushable(q.rhs)
      );
    default:
      return false;
  }
}

// bodyInputColumn returns the FROM slot a body-pushable SELECT's output column j reads, null when
// the select-list item is not a bare column. In a grouped body the item must be a grouping column: a
// plain input column of the master grouping list (an expression key's synthetic slot is not). Below a
// window the item's slot must also be a bare PARTITION BY key of every window function, so a conjunct
// over it keeps or drops whole partitions. Under DISTINCT ON the slot must be a bare ON key, so a
// conjunct over it keeps or drops whole key classes and never changes which row of a class survives
// (grammar.md §11.1).
function bodyInputColumn(b: SelectPlan, j: number): number | null {
  const item = b.projections[j];
  if (item === undefined || item.kind !== "column") return null;
  if (b.hasWindow && !b.windowSpecs.every((w) => w.partition.includes(item.index))) return null;
  if (b.distinctOn > 0 && !b.order.slice(0, b.distinctOn).some((k) => k.idx === item.index))
    return null;
  if (!b.isAgg) return item.index;
  const gk = b.groupKeys[item.index];
  if (gk === undefined) return null;
  let width = 0;
  for (const rel of b.rels) width += rel.colCount;
  return gk < width ? gk : null;
}

// bodyOutputPushable reports whether output column j of a body-pushable plan reads a bare body
// column in every SELECT it combines, each of a type the set operations widen to want without a
// value change or through a widening cast (armWidening, planner.md §3.6).
function bodyOutputPushable(q: QueryPlan, j: number, want: ResolvedType): boolean {
  switch (q.kind) {
    case "select":
      return bodyInputColumn(q, j) !== null && armWidening(q.columnTypes[j]!, want) !== null;
    case "setOp":
      return bodyOutputPushable(q.lhs, j, want) && bodyOutputPushable(q.rhs, j, want);
    default:
      return false;
  }
}

// bodyConjunct returns a pushdown-safe conjunct over a derived relation (whose columns start at
// offset) rebased to the body's output-column numbering, null when a referenced output column is not
// body-pushable (bodyOutputPushable). replanPushedBodies later substitutes each output column with
// the body column it reads, separately in each set-operation arm.
function bodyConjunct(c: RExpr, offset: number, body: QueryPlan): RExpr | null {
  const types = body.columnTypes;
  let ok = true;
  const walk = (e: RExpr): void => {
    if (!ok) return;
    if (e.kind === "column") {
      const j = e.index - offset;
      ok = j >= 0 && j < types.length && bodyOutputPushable(body, j, types[j]!);
      return;
    }
    pushedChildren(e).forEach(walk);
  };
  walk(c);
  return ok ? rebaseColumns(c, offset) : null;
}

// substituteBodyColumns clones a conjunct in a SELECT body's output-column numbering with every
// column replaced by the FROM slot that output reads. want is the outermost body's output types,
// which the conjunct was resolved against: an output the set operations widen with a value change is
// read through the widening cast (planner.md §3.6). bodyConjunct already proved each reference maps.
export function substituteBodyColumns(e: RExpr, body: SelectPlan, want: ResolvedType[]): RExpr {
  return mapPushedColumns(e, (col) => {
    const slot: RExpr = { ...col, index: bodyInputColumn(body, col.index)! };
    const widen = armWidening(body.columnTypes[col.index]!, want[col.index]!);
    if (widen === null || widen === "noop") return slot;
    return {
      kind: "cast",
      target: widen,
      typmod: null,
      varcharLen: null,
      temporal: null,
      operand: slot,
      trap: "none",
    };
  });
}

// pushedChildren is a pushdown-safe node's children: the node kinds pushdownSafe admits (any other
// node is rejected by the gate, so its children are moot).
function pushedChildren(e: RExpr): RExpr[] {
  switch (e.kind) {
    case "and":
    case "or":
    case "compare":
    case "distinct":
    case "like":
    case "regex":
    case "arith":
      return [e.lhs, e.rhs];
    case "inList":
      return e.operands;
    case "not":
    case "isNull":
    case "cast":
    case "compositeCast":
      return [e.operand];
    case "scalarFunc":
    case "regexFunc":
    case "hostFunc":
      return e.args;
    case "casing":
      return [e.arg];
    default:
      return [];
  }
}

// mapPushedColumns clones a pushdown-safe tree with every column node replaced by column(node). Only
// the pushdownSafe node kinds reach it; their leaves (literals, parameters) are shared, never
// mutated.
function mapPushedColumns(e: RExpr, column: (col: RExpr & { kind: "column" }) => RExpr): RExpr {
  const map = (c: RExpr): RExpr => mapPushedColumns(c, column);
  switch (e.kind) {
    case "column":
      return column(e);
    case "and":
    case "or":
      return { kind: e.kind, lhs: map(e.lhs), rhs: map(e.rhs) };
    case "inList":
      return { kind: "inList", operands: e.operands.map(map) };
    case "compare":
    case "distinct":
    case "like":
    case "arith":
      return { ...e, lhs: map(e.lhs), rhs: map(e.rhs) };
    case "regex":
      return { ...e, lhs: map(e.lhs), rhs: map(e.rhs), compileCharged: false };
    case "regexFunc":
      return { ...e, args: e.args.map(map), compileCharged: false };
    case "not":
      return { kind: "not", operand: map(e.operand) };
    case "isNull":
    case "cast":
    case "compositeCast":
      return { ...e, operand: map(e.operand) };
    case "scalarFunc":
    case "hostFunc":
      return { ...e, args: e.args.map(map) };
    case "casing":
      return { ...e, arg: map(e.arg) };
    default:
      return e;
  }
}

// whereContradicts flattens a WHERE's top-level AND-chain and applies the plan-time contradiction
// proof. UPDATE/DELETE call it on their resolved, unfolded WHERE (planner.md §3.1), so the proof never
// depends on an uncorrelated subquery's folded value. null (no WHERE) never contradicts.
export function whereContradicts(filter: RExpr | null): boolean {
  if (filter === null) return false;
  const conjuncts: RExpr[] = [];
  estimatorFlattenBoolean(filter, "and", conjuncts);
  return whereConjunctsContradict(conjuncts);
}

// whereConjunctsContradict is the plan-time contradiction proof (planner.md §3.1): a literal FALSE
// or NULL conjunct, a comparison between two literals that is never TRUE, or the estimator's
// same-operand literal contradiction inventory (`x op NULL`, conflicting equalities, an empty range)
// restricted to comparisons whose operand is a bare column — a column has one value per row, while
// a structurally equal volatile expression (`random() > 0.9 AND random() < 0.1`) does not. A missed
// proof only forgoes the optimization; a false proof would drop rows, so every rule is sound under
// three-valued logic.
function whereConjunctsContradict(conjuncts: RExpr[]): boolean {
  const columnComparisons: RExpr[] = [];
  for (const c of conjuncts) {
    switch (c.kind) {
      case "constNull":
        return true;
      case "constBool":
        if (!c.value) return true;
        break;
      case "param": {
        if (estimatorIsNull(c)) return true;
        const v = estimatorValue(c);
        if (v !== null && v.kind === "constBool" && !v.value) return true;
        break;
      }
      case "compare": {
        if (literalComparisonFalse(c)) return true;
        const comparison = estimatorComparisonParts(c);
        if (comparison !== null && comparison.operand.kind === "column") columnComparisons.push(c);
        break;
      }
    }
  }
  return estimatorConjunctionContradictory(columnComparisons);
}

// literalComparisonFalse proves a comparison between two plan-time literals never TRUE. Text keeps
// the estimator's byte-identity restriction to equality (ordering may use a collation).
function literalComparisonFalse(c: RExpr & { kind: "compare" }): boolean {
  const op = c.op;
  if (op !== "eq" && op !== "lt" && op !== "le" && op !== "gt" && op !== "ge") return false;
  if (!estimatorLiteral(c.lhs) || !estimatorLiteral(c.rhs)) return false;
  if (estimatorIsNull(c.lhs) || estimatorIsNull(c.rhs)) return true;
  const lhs = estimatorValue(c.lhs);
  const rhs = estimatorValue(c.rhs);
  if (lhs === null || rhs === null) return false;
  if ((lhs.kind === "constText" || rhs.kind === "constText") && op !== "eq") return false;
  const order = estimatorLiteralCmp(lhs, rhs);
  return order !== null && !estimatorComparisonSatisfied(order, op);
}

// After physical selection, reject crossed pairs as soon as both inputs
// are available, before probing any later relations.
export function placePairFilter(plan: SelectPlan): void {
  const n = plan.rels.length;
  const pd = plan.pushdown;
  const { relationOrder: order, joinSteps } = plan.phys;
  if (n < 3 || !pd || pd.contradiction || order.length !== n || joinSteps.length !== n - 1) return;
  const c = postJoinFilter(plan);
  if (c?.kind !== "or" || !plan.filter || !pushdownSafe(plan.filter)) return;
  const pair: PushedConjunct[] = [];
  appendNecessaryFilters(plan, c, pair);
  if (pair.length !== 2) return;
  const pos = Math.max(order.indexOf(pair[0]!.ri), order.indexOf(pair[1]!.ri));
  if (pos <= 0 || pos === n - 1) return;
  const k = joinSteps[pos - 1]!.onIndices.at(-1);
  if (k === undefined) return;
  const on = joinOn(plan, k);
  if (on === null) return;
  pd.onResidual[k] = andConjunct(on, c);
  pd.onSplit[k] = true;
  pd.residual = null;
  pd.whereSplit = true;
  pd.pairPlaced = true;
}

// Both inputs must pass their own OR. The complete predicate remains
// above the join to reject crossed pairs.
function appendNecessaryFilters(plan: SelectPlan, c: RExpr, pushes: PushedConjunct[]): void {
  if (c.kind !== "or" || c.lhs.kind !== "and" || c.rhs.kind !== "and" || !pushdownSafe(c)) return;
  if (
    plan.joins.some(
      (j) => (j.kind !== "inner" && j.kind !== "cross") || (j.on !== null && !pushdownSafe(j.on)),
    ) ||
    plan.rels.some((r) => r.lateral || r.derived || r.srf || r.cte !== undefined)
  )
    return;
  const slot = (e: RExpr) =>
    e.kind === "compare" && e.op === "eq" && e.lhs.kind === "column" && estimatorLiteral(e.rhs)
      ? e.lhs.index
      : -1;
  const { lhs: a, rhs: b } = c.lhs;
  const sa = slot(a),
    sb = slot(b);
  const [x, y] = sa === slot(c.rhs.lhs) ? [c.rhs.lhs, c.rhs.rhs] : [c.rhs.rhs, c.rhs.lhs];
  if (sa < 0 || sb < 0 || sa !== slot(x) || sb !== slot(y)) return;
  const i = relationOfSlot(plan, sa),
    j = relationOfSlot(plan, sb);
  if (i < 0 || j < 0 || i === j) return;
  pushes.push(
    { ri: i, body: false, on: false, expr: { kind: "or", lhs: a, rhs: x } },
    { ri: j, body: false, on: false, expr: { kind: "or", lhs: b, rhs: y } },
  );
}

// conjunctSingleRelation returns the one relation whose columns c references, -1 when it references
// none or several. It walks the child shapes pushdownSafe admits (AND/OR/NOT, comparison, IS [NOT]
// NULL, IS [NOT] DISTINCT FROM); any other node is rejected by pushdownSafe, so its owner is moot.
function conjunctSingleRelation(plan: SelectPlan, c: RExpr): number {
  let owner = -1;
  let ok = true;
  const walk = (e: RExpr): void => {
    if (!ok) return;
    if (e.kind === "column") {
      const ri = relationOfSlot(plan, e.index);
      if (ri < 0 || (owner >= 0 && owner !== ri)) {
        ok = false;
        return;
      }
      owner = ri;
      return;
    }
    pushedChildren(e).forEach(walk);
  };
  walk(c);
  return ok ? owner : -1;
}

function relationOfSlot(plan: SelectPlan, slot: number): number {
  for (let i = 0; i < plan.rels.length; i++) {
    const rel = plan.rels[i]!;
    if (slot >= rel.offset && slot < rel.offset + rel.colCount) return i;
  }
  return -1;
}

// pushdownSafe is the safe-conjunct gate (planner.md §3.5): the conjunct must be unable to trap and
// must read nothing but the row, constants and parameters — so evaluating it on a row the join would
// never have produced can raise no error a non-pushed plan would not, and its value is the same
// wherever it runs. The admitted shapes are boolean combinations (AND/OR/NOT) of comparisons, IS
// [NOT] NULL, IS [NOT] DISTINCT FROM, and LIKE / ILIKE with a proven pattern, over non-trapping
// value expressions (nonTrapping: columns, literals, parameters, and the classified casts and
// functions), plus a boolean-valued non-trapping expression. A collated ordering comparison is
// excluded (its sort-key kernel can fail on unloaded data); every other node kind — arithmetic,
// trapping casts and functions, subqueries, outer references — stays in the residual.
export function pushdownSafe(e: RExpr): boolean {
  switch (e.kind) {
    case "and":
    case "or":
      return pushdownSafe(e.lhs) && pushdownSafe(e.rhs);
    case "inList":
      return e.operands.every(pushdownSafe);
    case "not":
      return pushdownSafe(e.operand);
    case "compare":
      if (e.collation !== null && e.op !== "eq" && e.op !== "ne") return false;
      return nonTrapping(e.lhs) && nonTrapping(e.rhs);
    case "distinct":
      return nonTrapping(e.lhs) && nonTrapping(e.rhs);
    case "isNull":
      return nonTrapping(e.operand);
    case "like":
      return nonTrapping(e.lhs) && likePatternProven(e.rhs);
    case "regex":
      return (
        nonTrapping(e.lhs) &&
        regexPatternProven(e.program !== null, e.rhs, e.insensitive, e.similar)
      );
    default:
      return nonTrapping(e);
  }
}

// andConjunct appends c to a left-deep AND chain (source order is preserved by the caller).
function andConjunct(acc: RExpr | null, c: RExpr): RExpr {
  if (acc === null) return c;
  return { kind: "and", lhs: acc, rhs: c };
}

// rebaseColumns clones a pushdown-safe tree with every column slot shifted down by offset, so it
// evaluates against the relation's own row. Only the pushdownSafe node kinds reach it; their leaves
// (literals, parameters) are shared, never mutated.
function rebaseColumns(e: RExpr, offset: number): RExpr {
  return mapPushedColumns(e, (col) => ({ ...col, index: col.index - offset }));
}
