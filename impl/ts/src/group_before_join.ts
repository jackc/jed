// Costed grouping before primary-key joins (spec/design/planner.md §4).
// Reuse the ordinary planner for both levels and compare complete plans.
import type { Expr, Select, SelectItem, TableRef } from "./ast.ts";
import { columnIndex, primaryKeyIndex } from "./catalog.ts";
import { kregOf } from "./engine_kernel.ts";
import { EngineError } from "./errors.ts";
import type { Engine, RExpr, ScopeRel, SelectPlan } from "./executor.ts";
import { isVirtual } from "./generated.ts";
import { isClass } from "./layout.ts";
import { resolvedTypesEqual } from "./opdef.ts";
import { replayableRoot } from "./plan_replay.ts";
import { ParamTypes } from "./scope.ts";
import { isInteger, scalarTypeFromName, typeAsScalar } from "./types.ts";

const PARTIAL = "__jed_partial_count";
const PARTIAL_SUM = "__jed_partial_sum";
type Column = Extract<Expr, { kind: "qualifiedColumn" }>;
type PartialKind = "countStar" | "sumDecimal";

function integerColumn(rel: ScopeRel, name: string) {
  const col = rel.table.columns[columnIndex(rel.table, name)];
  const ty = col && !isVirtual(col) ? typeAsScalar(col.type) : undefined;
  return ty !== undefined && isInteger(ty) ? ty : undefined;
}

function builtinEquality(expr: RExpr | null): boolean {
  return expr?.kind === "compare" && expr.op === "eq" && !kregOf(expr);
}

// ORDER BY an aggregate alias can add a second resolved occurrence.
function onlyBuiltinAggregate(plan: SelectPlan, kind: PartialKind): boolean {
  return (
    plan.aggSpecs.length > 0 &&
    plan.aggSpecs.every(
      (a) =>
        a.plan === kind &&
        !a.host &&
        (a.operand?.kind !== "case" ||
          (a.operand.arms.length === 1 && builtinEquality(a.operand.arms[0]!.cond))),
    )
  );
}

// Each tuple of fact keys can match at most one tuple of dimension rows.
// Keep the joins themselves to discard NULL keys and missing references.
function factKeys(sel: Select, rels: ScopeRel[], fact: ScopeRel): Column[] | null {
  const where = sel.filter;
  if (
    where &&
    (where.kind !== "binary" ||
      where.op !== "eq" ||
      where.lhs.kind !== "qualifiedColumn" ||
      where.lhs.qualifier !== fact.label ||
      !integerColumn(fact, where.lhs.name) ||
      where.rhs.kind !== "literal" ||
      where.rhs.literal.kind !== "int")
  ) {
    return null;
  }
  const keys: Column[] = [];
  const seen = new Set<string>();
  for (const { kind, on } of sel.joins) {
    if (
      kind !== "inner" ||
      on?.kind !== "binary" ||
      on.op !== "eq" ||
      on.lhs.kind !== "qualifiedColumn" ||
      on.rhs.kind !== "qualifiedColumn"
    ) {
      return null;
    }
    const key = on.lhs.qualifier === fact.label ? on.lhs : on.rhs;
    const pk = key === on.lhs ? on.rhs : on.lhs;
    if (key.qualifier !== fact.label || keys.some((k) => k.name === key.name)) return null;
    const dim = rels.find((r) => r.label === pk.qualifier);
    if (!dim || dim === fact || seen.has(dim.label)) return null;
    if (dim.table.columns[primaryKeyIndex(dim.table)]?.name !== pk.name) return null;
    const ty = integerColumn(fact, key.name);
    if (!ty || integerColumn(dim, pk.name) !== ty) return null;
    seen.add(dim.label);
    keys.push(key);
  }
  return keys;
}

function sumCall(value: Expr): Expr {
  return {
    kind: "funcCall",
    name: "sum",
    args: [value],
    argNames: [null],
    star: false,
    distinct: false,
    variadic: false,
  };
}

// The original CASE tests and final casts still run after the join. Only
// the amount is replaced, by an exact partial shared across comparisons.
type PartialSums = { amount?: string; category?: string };

function rewriteSum(output: Expr, fact: ScopeRel, sums: PartialSums): Expr | null {
  if (output.kind === "cast") {
    const ty = scalarTypeFromName(output.typeName);
    if (output.typeMod || !ty || !isInteger(ty) || !isClass(ty, "int64")) return null;
  }
  const f = output.kind === "cast" ? output.inner : output;
  if (
    f.kind !== "funcCall" ||
    f.name !== "sum" ||
    f.args.length !== 1 ||
    f.star ||
    f.distinct ||
    f.filter ||
    f.variadic ||
    f.aggOrder?.length ||
    f.withinGroup ||
    f.over ||
    f.overName
  )
    return null;
  function column(e: Expr, wide: boolean) {
    if (e.kind !== "column" && (e.kind !== "qualifiedColumn" || e.qualifier !== fact.label))
      return null;
    const ty = integerColumn(fact, e.name);
    return ty && (!wide || isClass(ty, "int64")) ? e.name : null;
  }
  const arg = f.args[0]!;
  const partial: Column = { kind: "qualifiedColumn", qualifier: fact.label, name: PARTIAL_SUM };
  let amount = arg;
  let replacement: Expr = partial;
  if (arg.kind === "case") {
    const { operand, whens, els } = arg;
    if (
      operand ||
      whens.length !== 1 ||
      (els &&
        (els.kind !== "literal" ||
          (els.literal.kind !== "null" && (els.literal.kind !== "int" || els.literal.int !== 0n))))
    )
      return null;
    const arm = whens[0]!;
    const test = arm.cond;
    if (
      test.kind !== "binary" ||
      test.op !== "eq" ||
      test.rhs.kind !== "literal" ||
      test.rhs.literal.kind !== "int"
    )
      return null;
    const category = column(test.lhs, false);
    if (!category || (sums.category && sums.category !== category)) return null;
    sums.category = category;
    amount = arm.result;
    replacement = { ...arg, whens: [{ ...arm, result: partial }] };
  }
  const name = column(amount, true);
  if (!name || (sums.amount && sums.amount !== name)) return null;
  sums.amount = name;
  const sum = sumCall(replacement);
  return output.kind === "cast" ? { ...output, inner: sum } : sum;
}

function groupedQuery(
  sel: Select,
  rels: ScopeRel[],
  fact: number,
  keys: Column[],
  kind: PartialKind,
): Select | null {
  if (!sel.from || sel.items.kind !== "list") return null;
  const { label } = rels[fact]!;
  const items = sel.items.items.slice();
  const sums: PartialSums = {};
  let count = -1;
  for (const [i, item] of items.entries()) {
    const e = item.expr;
    if (e.kind === "qualifiedColumn" && e.qualifier !== label) continue;
    if (item.alias === null) return null;
    if (kind === "sumDecimal") {
      const expr = rewriteSum(e, rels[fact]!, sums);
      if (!expr) return null;
      items[i] = { ...item, expr };
      continue;
    }
    if (
      count >= 0 ||
      e.kind !== "funcCall" ||
      e.name !== "count" ||
      !e.star ||
      e.distinct ||
      e.filter ||
      e.aggOrder?.length
    ) {
      return null;
    }
    count = i;
  }
  const column = (name: string): Column => ({ kind: "qualifiedColumn", qualifier: label, name });
  let measure: SelectItem;
  if (count >= 0) {
    measure = { expr: items[count]!.expr, alias: PARTIAL };
  } else if (sums.amount) {
    measure = { expr: sumCall(column(sums.amount)), alias: PARTIAL_SUM };
    if (sums.category && !keys.some((key) => key.name === sums.category))
      keys.push(column(sums.category));
  } else return null;
  if (keys.length > 2 || columnIndex(rels[fact]!.table, measure.alias!) >= 0) return null;
  for (const key of sel.orderBy) {
    if (key.expr || key.collation || key.qualifier === label) return null;
    if (
      key.ordinal === null &&
      key.qualifier === null &&
      !items.some((i) => i.alias === key.column)
    )
      return null;
  }
  const grouped = new Set<string>();
  for (const group of sel.groupBy) {
    if (group.kind !== "set" || !group.cols.length) return null;
    for (const col of group.cols) {
      if (col.kind !== "qualifiedColumn" || col.qualifier === label) return null;
      const dim = rels.find((r) => r.label === col.qualifier);
      if (!dim) return null;
      if (dim.table.columns[primaryKeyIndex(dim.table)]?.name === col.name) grouped.add(dim.label);
    }
  }
  const inner: Select = {
    kind: "select",
    distinct: false,
    distinctOn: [],
    items: {
      kind: "list",
      items: [...keys.map((expr) => ({ expr, alias: null })), measure],
    },
    from: fact === 0 ? sel.from : sel.joins[fact - 1]!.table,
    joins: [],
    filter: sel.filter,
    groupBy: keys.map((col) => ({ kind: "set", cols: [col] })),
    having: null,
    orderBy: [],
    limit: null,
    offset: null,
    windows: [],
  };
  const derived: TableRef = { name: "", alias: label, args: null, subquery: inner };
  // When every dimension key participates in the final grouping, distinct
  // count partials already correspond to distinct result groups.
  const final = count >= 0 && grouped.size === keys.length;
  if (count >= 0) {
    const partial = column(PARTIAL);
    const expr: Expr = final
      ? partial
      : { kind: "cast", typeName: "bigint", typeMod: null, inner: sumCall(partial) };
    items[count] = { ...items[count]!, expr };
  }
  return {
    ...sel,
    items: { kind: "list", items },
    from: fact === 0 ? derived : sel.from,
    joins: sel.joins.map((j, i) => (i + 1 === fact ? { ...j, table: derived } : j)),
    filter: null,
    groupBy: final ? [] : sel.groupBy,
  };
}

export function groupBeforeJoin(
  engine: Engine,
  sel: Select,
  plan: SelectPlan,
  rels: ScopeRel[],
): SelectPlan {
  const kind = plan.aggSpecs[0]?.plan;
  if (
    rels.length < 2 ||
    rels.length > 3 ||
    !sel.from ||
    sel.joins.length + 1 !== rels.length ||
    !sel.groupBy.length ||
    sel.having ||
    sel.distinct ||
    sel.distinctOn.length ||
    sel.windows.length ||
    sel.joinGroup ||
    sel.parenJoin ||
    sel.tail?.length ||
    plan.hasWindow ||
    (kind !== "countStar" && kind !== "sumDecimal") ||
    !onlyBuiltinAggregate(plan, kind) ||
    plan.joins.some((j) => !builtinEquality(j.on)) ||
    (sel.filter && !builtinEquality(plan.filter)) ||
    !replayableRoot(plan)
  ) {
    return plan;
  }
  // Resolve the fact unambiguously even for one-to-one joins.
  let fact = -1;
  let largest = 0n;
  for (const [i, rel] of rels.entries()) {
    const ref = i === 0 ? sel.from : sel.joins[i - 1]!.table;
    if (!rel.base || rel.view !== undefined || ref.lateral || ref.columnAliases?.length)
      return plan;
    const rows = engine.estimatorStore(rel.db, rel.table.name).count();
    if (rows === null) return plan;
    if (rows > largest) {
      largest = rows;
      fact = i;
    } else if (rows === largest) fact = -1;
  }
  if (fact < 0 || largest < 256n) return plan;
  const keys = factKeys(sel, rels, rels[fact]!);
  if (!keys) return plan;
  const query = groupedQuery(sel, rels, fact, keys, kind);
  if (!query) return plan;
  try {
    // A derived input is ineligible above, so replanning cannot recurse.
    const alt = engine.planQuery(query, null, [], new ParamTypes());
    if (alt.kind !== "select") return plan;
    const inner = alt.rels[fact]!.derived;
    if (
      inner?.kind !== "select" ||
      !onlyBuiltinAggregate(inner, kind) ||
      (query.groupBy.length && !onlyBuiltinAggregate(alt, "sumDecimal")) ||
      alt.columnNames.some((name, i) => name !== plan.columnNames[i]) ||
      !resolvedTypesEqual(plan.columnTypes, alt.columnTypes)
    ) {
      return plan;
    }
    return engine.estimateSelectPlanCost(alt) < engine.estimateSelectPlanCost(plan) ? alt : plan;
  } catch (error) {
    if (!(error instanceof EngineError) || error.state === "query_canceled") throw error;
    return plan;
  }
}
