// Generated columns (spec/design/generated-columns.md): the statement-independent pieces — the
// structural pre-walk of a generation expression (§2.3 step 1), the recompute set an UPDATE derives
// from its SET targets (§3.2), the 428C9 / FK-action errors, the dependency lookups ALTER TABLE
// needs (§6.6), and a virtual column's read-side expansion (§5). Admission and per-row computation
// live on the executor (they need its scopes and evaluator).

import type { Expr, GeneratedDef } from "./ast.ts";
import type { Column, DefaultExpr, FkAction, Table } from "./catalog.ts";
import { type EngineError, engineError, generatedAlwaysInsert } from "./errors.ts";
import type { HostFunctions } from "./extension.ts";
import {
  type AggCtx,
  ParamTypes,
  type RExpr,
  type Resolved,
  type ResolvedType,
  Scope,
  type ScopeRel,
  astSubscriptExprs,
  checkReferencedColumns,
  groupingErrorColumn,
  isAggregateCall,
  resolvedTypeEqual,
  resolvedTypeOfCol,
} from "./executor.ts";
import { resolveContainerAssignTy } from "./kernels.ts";
import { resolve, typmodEqual, typmodOfColumn, TYPMOD_NONE } from "./resolve.ts";
import { unparsableGeneratedError } from "./unparsed.ts";

// generatedExprOf is the catalog form of a parsed generation clause (its expression and persisted
// text).
export function generatedExprOf(def: GeneratedDef): DefaultExpr {
  return { exprText: def.text, expr: def.expr };
}

// rejectGeneratedStructure applies the structural rejections for a generation expression (§2 step
// 1), one depth-first pre-walk before resolution, as for a CHECK: a subquery or set-returning
// function is 0A000, an aggregate 42803, a window call 42P20, a bind parameter 42P02.
export function rejectGeneratedStructure(e: Expr, hosts: HostFunctions | null): void {
  switch (e.kind) {
    case "scalarSubquery":
    case "exists":
    case "inSubquery":
    case "quantifiedSubquery":
      throw engineError(
        "feature_not_supported",
        "cannot use subquery in column generation expression",
      );
    case "param":
      throw engineError("undefined_parameter", "there is no parameter $" + e.index.toString());
    case "funcCall":
      if (
        (e.over !== undefined && e.over !== null) ||
        (e.overName !== undefined && e.overName !== null)
      ) {
        throw engineError(
          "windowing_error",
          "window functions are not allowed in column generation expressions",
        );
      }
      if (isAggregateCall(e.name, hosts)) {
        throw engineError(
          "grouping_error",
          "aggregate functions are not allowed in column generation expressions",
        );
      }
      if (isSetReturningName(e.name)) {
        throw engineError(
          "feature_not_supported",
          "set-returning functions are not allowed in column generation expressions",
        );
      }
      break;
    default:
      break;
  }
  for (const c of exprChildren(e)) rejectGeneratedStructure(c, hosts);
}

// exprNamesType reports whether expression e names the user-defined type `name` as a type: a cast
// target (`::name`, `CAST(… AS name[])`, every array suffix stripped) or a typed literal
// (`name '…'`) — the positions a view body's trace records (views.md §6.2) and the DROP TYPE /
// DROP DOMAIN dependency of a stored expression (composite.md §7). A stored expression holds no
// subquery, so the row-level walk reaches every position.
export function exprNamesType(e: Expr, name: string): boolean {
  if (e.kind === "cast" || e.kind === "typedLiteral") {
    let base = e.typeName;
    while (base.endsWith("[]")) base = base.slice(0, -2);
    if (base === name) return true;
  }
  return exprChildren(e).some((c) => exprNamesType(c, name));
}

// exprChildren is the direct sub-expressions of e a row-level walk descends into (a subquery's body
// is not one: it is rejected before its children matter).
function exprChildren(e: Expr): Expr[] {
  switch (e.kind) {
    case "row":
      return e.fields;
    case "array":
      return e.elements;
    case "coalesce":
    case "greatestLeast":
    case "nullIf":
      return e.args;
    case "fieldAccess":
    case "fieldStar":
      return [e.base];
    case "subscript":
      return [e.base, ...astSubscriptExprs(e.subscripts)];
    case "cast":
    case "collate":
      return [e.inner];
    case "extract":
      return [e.source];
    case "unary":
    case "isNull":
    case "isJson":
    case "jsonCtor":
      return [e.operand];
    case "jsonExists":
    case "jsonValue":
    case "jsonQuery":
      return [e.ctx, e.path, ...e.passing.map((p) => p.expr)];
    case "binary":
    case "isDistinct":
    case "like":
    case "regex":
      return [e.lhs, e.rhs];
    case "in":
      return [e.lhs, ...e.list];
    case "between":
      return [e.lhs, e.lo, e.hi];
    case "case": {
      const v: Expr[] = [];
      if (e.operand !== null) v.push(e.operand);
      for (const w of e.whens) v.push(w.cond, w.result);
      if (e.els !== null) v.push(e.els);
      return v;
    }
    case "funcCall": {
      const v: Expr[] = [...e.args];
      if (e.filter !== undefined && e.filter !== null) v.push(e.filter);
      return v;
    }
    case "quantified":
      return [e.lhs, e.array];
    default: // column, qualifiedColumn, literal, typed literal, qualifiedStar, param, subqueries
      return [];
  }
}

// isSetReturningName reports the set-returning built-ins a scalar call position can name
// (functions.md §10). In a generation expression each is 0A000, PostgreSQL's rejection.
function isSetReturningName(name: string): boolean {
  switch (name) {
    case "generate_series":
    case "generate_subscripts":
    case "unnest":
    case "regexp_matches":
    case "regexp_split_to_table":
    case "string_to_table":
    case "json_array_elements":
    case "json_array_elements_text":
    case "jsonb_array_elements":
    case "jsonb_array_elements_text":
    case "json_each":
    case "json_each_text":
    case "jsonb_each":
    case "jsonb_each_text":
    case "json_object_keys":
    case "jsonb_object_keys":
    case "jsonb_path_query":
    case "json_populate_recordset":
    case "jsonb_populate_recordset":
    case "json_to_recordset":
    case "jsonb_to_recordset":
      return true;
    default:
      return false;
  }
}

// generatedRecomputeSet reports which generated columns an UPDATE recomputes (§3.2): exactly the
// stored ones whose expression references one of the assigned columns, plus every virtual NOT NULL
// column (checked, never stored). assigned[i] marks column i a SET target. null when the table has no
// generated column the statement touches.
export function generatedRecomputeSet(
  table: Table,
  assigned: readonly boolean[],
): boolean[] | null {
  const need = table.columns.map(() => false);
  let any = false;
  table.columns.forEach((col, i) => {
    if (!col.generated) return;
    // A virtual NOT NULL column is checked on every updated row (§3.2); a virtual column is otherwise
    // never computed by a write.
    if (isVirtual(col)) {
      if (col.notNull) {
        need[i] = true;
        any = true;
      }
      return;
    }
    if (checkReferencedColumns(col.generated.expr, table.columns).some((r) => assigned[r])) {
      need[i] = true;
      any = true;
    }
  });
  return any ? need : null;
}

// generatedInsertError is the 428C9 for an INSERT supplying a non-DEFAULT value to a generated
// column.
export function generatedInsertError(column: string): EngineError {
  return engineError("generated_always", `cannot insert a non-DEFAULT value into column ${column}`)
    .withDetail(`Column "${column}" is a generated column.`)
    .noHint();
}

// generatedUpdateError is the 428C9 for an UPDATE assigning a non-DEFAULT value to a generated
// column.
export function generatedUpdateError(column: string): EngineError {
  return engineError("generated_always", `column ${column} can only be updated to DEFAULT`)
    .withDetail(`Column "${column}" is a generated column.`)
    .noHint();
}

// insertTargetedError is the 428C9 for an INSERT target column that only takes DEFAULT: a stored
// generated column (§3.1) or a GENERATED ALWAYS identity column (sequences.md §13.3).
export function insertTargetedError(col: Column): EngineError {
  return col.generated ? generatedInsertError(col.name) : generatedAlwaysInsert(col.name);
}

// checkFkGeneratedActions: a foreign key whose referencing columns include a generated column may
// not have an action that writes them (§2 "Foreign keys"): ON UPDATE CASCADE / SET NULL / SET
// DEFAULT and ON DELETE SET NULL / SET DEFAULT are 42601, PostgreSQL's rule.
export function checkFkGeneratedActions(
  table: Table,
  local: readonly number[],
  onDelete: FkAction,
  onUpdate: FkAction,
): void {
  if (!local.some((i) => table.columns[i]!.generated)) return;
  if (onUpdate === "cascade" || onUpdate === "setNull" || onUpdate === "setDefault") {
    throw engineError(
      "syntax_error",
      "invalid ON UPDATE action for foreign key constraint containing generated column",
    );
  }
  if (onDelete === "setNull" || onDelete === "setDefault") {
    throw engineError(
      "syntax_error",
      "invalid ON DELETE action for foreign key constraint containing generated column",
    );
  }
}

// generatedReaderOf is the first generated column (in column order) whose expression references
// column ci, or -1.
export function generatedReaderOf(table: Table, ci: number): number {
  return table.columns.findIndex(
    (c) => !!c.generated && checkReferencedColumns(c.generated.expr, table.columns).includes(ci),
  );
}

// generatedDependents is the names of the generated columns (other than ci itself) whose
// expression references column ci, in column order.
export function generatedDependents(table: Table, ci: number): string[] {
  const out: string[] = [];
  table.columns.forEach((c, j) => {
    if (
      j !== ci &&
      c.generated &&
      checkReferencedColumns(c.generated.expr, table.columns).includes(ci)
    ) {
      out.push(c.name);
    }
  });
  return out;
}

// ============================================================================
// Virtual generated columns (generated-columns.md §2, §5).
// ============================================================================

// isVirtual reports whether col is a virtual generated column.
export function isVirtual(col: Column): boolean {
  return !!col.generated && col.generatedVirtual === true;
}

// isVirtualAt reports whether flat column idx of scope is a virtual generated column — a reference
// to it resolves to its expansion (§5.1), never to its (always-NULL) slot.
export function isVirtualAt(scope: Scope, idx: number): boolean {
  return isVirtual(scope.columnAt(idx));
}

// rawGeneratedTable is table with every generated column marked stored: the scope a generation
// expression is admitted and computed against resolves a reference to a generated column as the
// column itself, never as an expansion (§2.3 step 2), so a reference is caught by the 42P17 rule
// instead of expanding (or recursing, for a self-reference).
export function rawGeneratedTable(table: Table): Table {
  if (!table.columns.some(isVirtual)) return table;
  return {
    ...table,
    columns: table.columns.map((c) => (isVirtual(c) ? { ...c, generatedVirtual: false } : c)),
  };
}

// nullPropagating reports whether a generation expression is NULL whenever every column it reads is
// NULL, by a conservative syntactic rule (§5.3).
export function nullPropagating(e: Expr): boolean {
  switch (e.kind) {
    case "column":
    case "qualifiedColumn":
      return true;
    case "cast":
      return nullPropagating(e.inner);
    case "unary":
      return e.op === "neg" && nullPropagating(e.operand);
    case "binary":
      switch (e.op) {
        case "add":
        case "sub":
        case "mul":
        case "div":
        case "mod":
        case "eq":
        case "ne":
        case "lt":
        case "gt":
        case "le":
        case "ge":
          return nullPropagating(e.lhs) || nullPropagating(e.rhs);
        default:
          return false;
      }
    default:
      return false;
  }
}

// virtualNullExtensionError is the 0A000 for a virtual column read on a NULL-extendable relation
// that the expansion cannot guard (§5.3).
function virtualNullExtensionError(column: string): EngineError {
  return engineError(
    "feature_not_supported",
    `cannot read virtual generated column "${column}" of a relation an outer join may NULL-extend`,
  ).hinted("Declare a NOT NULL column on the table, or read the column below the join.");
}

// relAt is the relation of scope whose flat range holds idx (the first, as Scope.columnAt).
export function relAt(scope: Scope, idx: number): ScopeRel {
  for (const r of scope.rels) {
    if (idx >= r.offset && idx < r.offset + r.table.columns.length) return r;
  }
  throw new Error("a resolved flat column index is always in range");
}

// groupKeyNames is the flat index a GROUP BY key's canonical AST names when it is a bare or
// qualified column of this scope, else -1 — so `GROUP BY t.b` and a select-list `b` name one key
// (§5.4).
export function groupKeyNames(scope: Scope, e: Expr): number {
  try {
    let r: Resolved;
    if (e.kind === "column") r = scope.resolveBare(e.name);
    else if (e.kind === "qualifiedColumn") r = scope.resolveQualified(e.qualifier, e.name);
    else return -1;
    return r.level === 0 && r.layer === undefined ? r.index : -1;
  } catch {
    return -1;
  }
}

// resolveVirtualColumn resolves a reference to the virtual generated column at flat idx of the
// scope `level` hops out (§5): its generation expression over the same relation instance, coerced to
// the column's type and typmod (§5.2), guarded on a NULL-extendable relation (§5.3), under the
// grouping rule (§5.4).
export function resolveVirtualColumn(
  scope: Scope,
  ag: AggCtx,
  level: number,
  idx: number,
  name: string,
): { node: RExpr; type: ResolvedType } {
  const anc = scope.ancestor(level);
  const rel = relAt(anc, idx);
  const col = rel.table.columns[idx - rel.offset]!;
  const ge = col.generated!;
  if (ge.unparsed) throw unparsableGeneratedError(rel.table.name, col.name);
  const colRT = resolvedTypeOfCol(col.type, scope.catalog);
  // The grouping rule (§5.4): a GROUP BY key naming the column reads its slot; otherwise the column
  // is groupable only through its table's primary key.
  let sub: AggCtx = { collecting: false, groupKeys: [], specs: [] };
  if (level === 0 && ag.collecting) {
    const gkes = ag.groupKeyExprs ?? [];
    for (let p = 0; p < gkes.length; p++) {
      const gk = gkes[p] ?? null;
      if (gk !== null && groupKeyNames(scope, gk.canon) === idx) {
        return { node: { kind: "column", index: p }, type: gk.ty };
      }
    }
    const pkGrouped =
      rel.table.pk.length > 0 &&
      rel.cte === undefined &&
      rel.table.pk.every((o) => ag.groupKeys.includes(rel.offset + o));
    if (!pkGrouped) throw groupingErrorColumn(name);
    sub = {
      collecting: true,
      groupKeys: [...ag.groupKeys],
      groupKeyExprs: [...gkes],
      specs: [],
      groupingSpecs: [],
    };
  }
  // The body: the relation alone, at its own offset, under its catalog names.
  const body = new Scope(
    [
      {
        label: rel.table.name,
        table: rel.table,
        offset: rel.offset,
        ...(rel.db !== undefined ? { db: rel.db } : {}),
      },
    ],
    scope.catalog,
    anc.parent,
    true,
    anc.ctes,
  );
  body.groupKeys = anc.groupKeys === null ? null : [...anc.groupKeys];
  const typmod = typmodOfColumn(col);
  const resolveOne = (s: Scope, e: Expr, a: AggCtx): { node: RExpr; type: ResolvedType } => {
    const pt = new ParamTypes();
    if (col.type.kind === "scalar") return resolve(s, e, col.type.scalar, a, pt);
    return { node: resolveContainerAssignTy(s, col.type, col.name, e, a, pt), type: colRT };
  };
  let guard: Expr | null = null;
  if (rel.nullable === true && !nullPropagating(ge.expr)) {
    const c = rel.table.columns.find((c) => c.notNull && !isVirtual(c));
    if (c === undefined) throw virtualNullExtensionError(col.name);
    guard = { kind: "column", name: c.name };
  }
  let at = body;
  for (let i = 0; i < level; i++) at = new Scope([], scope.catalog, at, true);
  const r = resolveOne(at, ge.expr, sub);
  const test = guard === null ? null : resolve(at, guard, null, sub, new ParamTypes()).node;
  let node: RExpr = r.node;
  if (!resolvedTypeEqual(r.type, colRT) || !typmodEqual(typmod, TYPMOD_NONE)) {
    node = {
      kind: "assignCoerce",
      operand: node,
      colType: scope.catalog.colTypeOf(col.type),
      typmod,
      column: col.name,
    };
  }
  if (test !== null) {
    node = {
      kind: "case",
      arms: [
        { cond: { kind: "isNull", operand: test, negated: false }, result: { kind: "constNull" } },
      ],
      els: node,
      coerceDecimal: false,
    };
  }
  return { node, type: colRT };
}

// virtualColumnAst is a qualified reference to the column at flat idx (its relation's label and the
// column's name), for a key a `*` ordinal names (§5.4).
export function virtualColumnAst(scope: Scope, idx: number): Expr {
  const rel = relAt(scope, idx);
  return {
    kind: "qualifiedColumn",
    qualifier: rel.label,
    name: rel.table.columns[idx - rel.offset]!.name,
  };
}

// UDT_DETAIL is PostgreSQL's detail for a virtual column's user-defined type (§2.1).
export const UDT_DETAIL =
  "Virtual generated columns that make use of user-defined types are not yet supported.";

// virtualUseError is the 0A000 for persisting a value derived from a virtual generated column
// (§2.2): what is `primary keys`, `unique constraints`, `indexes`, or `foreign key constraints`.
export function virtualUseError(what: string): EngineError {
  return engineError(
    "feature_not_supported",
    `${what} on virtual generated columns are not supported`,
  );
}

// readsVirtual reports whether e reads a virtual generated column of columns.
export function readsVirtual(e: Expr, columns: Column[]): boolean {
  return checkReferencedColumns(e, columns).some((i) => isVirtual(columns[i]!));
}

// virtualAlterError is a 0A000 refusing an ALTER COLUMN form on a virtual generated column, with
// PostgreSQL's detail (§6.2, §6.3).
export function virtualAlterError(message: string, column: string, table: string): EngineError {
  return engineError("feature_not_supported", message).withDetail(
    `Column "${column}" of relation "${table}" is a virtual generated column.`,
  );
}

// generatedExprChildren is exprChildren for the executor's virtual-column walks.
export function generatedExprChildren(e: Expr): Expr[] {
  return exprChildren(e);
}
