import { windowRequiresOver } from "./host_window.ts";
import { cancellationCheckpoint } from "./cancel.ts";
import { float32FromText } from "./float_input.ts";
import { codePointCount } from "./memsize.ts";
// resolveProjections resolves SELECT items into evaluable projections (any result type is
// allowed in the select list, including boolean — SELECT a = b), each paired with its output
// column name (spec/design/grammar.md §8). `*` expands across ALL relations in FROM order,
// each relation's columns in catalog order (§15).
import {
  aggMark,
  aggRewind,
  WINDOW_RESULT_BASE,
  exprHasAggregate,
  exprHasWindow,
  decimalArgument,
  type Engine,
  ParamTypes,
  Scope,
  cmpBytes,
  collectColumn,
  elemScalarHint,
  encodeArrayKey,
  isAggregateCall,
  isHypotheticalSetName,
  isOrderedSetAggregateName,
  matchGroupColumn,
  matchGroupExpr,
  coerceCompatibleArg,
  matchPoly,
  noAggOverload,
  noFuncOverload,
  polyResultType,
  queryPlanColumnDerivs,
  queryPlanColumnDecls,
  rangeBoundAssignable,
  resolveFuncCall,
  resolveHostOrderedSet,
  isAggregateName,
  aggSortKeyExpr,
  resolveHypotheticalSetAggregate,
  isUndefinedFunction,
  resolveOrderedSetAggregate,
  resolveWindowCall,
  resolvedToScalar,
  containsTimestamptz,
  rejectDefaultStructure,
  rejectNamed,
  sameColumn,
  resolvedTypeEqual,
  resolvedTypeOf,
  resolvedTypeOfCol,
  rtCollatable,
  rtName,
  scalarPairCastable,
  pointPromotable,
  undefinedColumn,
  valueToRExpr,
} from "./executor.ts";
import {
  isVirtualAt,
  nullExtensionTest,
  nullPropagating,
  nullUnlessPresent,
  resolveVirtualColumn,
} from "./generated.ts";
import type {
  BinaryOp,
  Expr,
  JsonBehavior,
  JsonOnBehavior,
  JsonPassing,
  JsonPredicateKind,
  JsonWrapper,
  OrderKey,
  QueryExpr,
  SelectItems,
  SrcLoc,
} from "./ast.ts";
import type {
  AggCtx,
  AggMark,
  DeleteKind,
  FloatConv,
  FoldedPoints,
  HasKeyKind,
  JsonGetOp,
  JsonImageFunc,
  JsonPathFnKind,
  JsonSqlKind,
  QueryPlan,
  RExpr,
  RSubscript,
  Resolved,
  ResolvedType,
} from "./executor.ts";
import type { Meter } from "./cost.ts";
import { EngineError, atPosition, engineError, positionedAt } from "./errors.ts";
import {
  COLLATION_IMPLICIT_MISMATCH,
  FUNCTION_NO_MATCH,
  INDETERMINATE_COLLATION,
  OPERATOR_AMBIGUOUS,
  OPERATOR_NO_MATCH,
  OPERATOR_NO_MATCH_PREFIX,
} from "./error_hint.ts";
import {
  arrayElementTypmod,
  exprEqual,
  exprLocation,
  mismatchLocation,
  resolveTypeAndTypmod,
  scalarForParamHint,
  unifyCaseTypes,
  castLocationDecided,
  castNoopVerdicts,
  commonType,
} from "./eval_ops.ts";
import { lookupCast } from "./extension.ts";
import {
  arrayElementPair,
  builtinArrayConvert,
  castsHostToBuiltin,
  fixedMismatch,
  unifyHostInputs,
} from "./host_unify.ts";
import {
  hostBinaryCandidate,
  hostCastNode,
  hostElemCall,
  noteHostCall,
  hostFamiliesCast,
  hostOperandCandidate,
  hostOperandStep,
  operatorFamilies,
  rowFamilies,
  sigResolved,
  hostLiteralConst,
  hostRegistryOf,
  reservedOf,
  reconcileHostArrayComparison,
  reconcileHostComparison,
  reconcileHostMembership,
  resolveBinaryWithHosts,
  resolveGenericOperator,
  resolveHostPrefixOperator,
  hostTypeNamed,
  noteHostInputCollation,
  resolveHostArrayCast,
  resolveHostCast,
  starColumnAvailable,
  unavailableHost,
  resolveAdopting,
  inlineCastNode,
  noteSessionZone,
  sessionZone,
  hostClockLiteral,
} from "./host_resolve.ts";
import {
  BYTEA_HOST,
  BYTEA_RT,
  JSON_RT,
  JSONB_HOST,
  JSONB_RT,
  JSONPATH_RT,
  rtIsJsonPath,
  rtIsJson,
  rtIsJsonb,
  type HostSig,
  type HostTypeEntry,
  parseHost,
  parseTypeInputIn,
  builtinTypeNamed,
  preloadedNamed,
  rtIsBytea,
  rtIsTime,
  rtIsDate,
  rtIsTimestamp,
  rtIsTimestamptz,
  rtRendersInZone,
  type HostValue,
  rtIsInterval,
  INTERVAL_RT,
} from "./host_type.ts";
import { starHiddenCount } from "./search_cycle.ts";
import { castTrapClass } from "./trap_class.ts";
import {
  castArrayTypmod,
  coerceStringToArray,
  coerceStringToArrayUnder,
  overflow,
  typeError,
} from "./store.ts";
import type { DecimalTypmod, ScalarType, TemporalTypmod, Type } from "./types.ts";
import { foldConstants } from "./fold.ts";
import { followLayer } from "./view_write.ts";
import { type DomainPlan, eraseDecl, isDomainCastTarget } from "./domain.ts";
import {
  type DomainUse,
  colTypeHost,
  domainUseEqual,
  domainUseText,
  hostColType,
  scalarColType,
} from "./catalog.ts";
import {
  classifyComparable,
  coerceStringLiteral,
  coerceStringToComposite,
  coerceStringToRangeExpr,
  ctxOf,
  floatFromDecimalLiteral,
  isAdaptableOperand,
  integerLiteralType,
  narrowAssignedConst,
  parseBoolLiteral,
  promote,
  requireBool,
  adoptContainerParam,
  arrayParamElem,
  resolveOperandPair,
  resolveBitwiseOperands,
  resolveOperatorOperands,
  resolveOperatorOperandsWithLhs,
  operatorOperandHint,
  recordCastError,
  resolveParamNode,
  resolveRowToComposite,
  resolveTextOperandPair,
  unifyArrayElementTypes,
  widenFloatTo,
} from "./kernels.ts";
import {
  rangeByName,
  type RangeElem,
  rangeElemCol,
  rangeElemOf,
  rangeElemOfResolved,
  rangeElemResolved,
} from "./range.ts";
import {
  canonicalName,
  inRange,
  isBool,
  isDecimal,
  isFloat,
  isInteger,
  rank,
  isInterval,
  isText,
  isBpchar,
  isTextLike,
  hostT,
  scalarT,
  scalarTypeFromName,
  typeCanonicalName,
  typeIsCollatable,
  hostTypmodOf,
  typeIsJson,
  typeIsJsonb,
  jsonbT,
} from "./types.ts";
import { hostTypmodIn, hostTypmodNode } from "./host_typmod.ts";
import type { InputZone } from "./timezone.ts";
import { parseInterval } from "./interval.ts";
import { jsonbIn, parsePreservingJson, parseShapeJson } from "./json.ts";
import {
  compileMetered as jsonPathCompileMetered,
  type EvalOpts as JsonPathEvalOpts,
  evalPath as jsonPathEval,
  evalPathSilent as jsonPathEvalSilent,
} from "./jsonpath.ts";
import type { ExtractSrc } from "./datetime_fn.ts";
import { extractField } from "./datetime_fn.ts";
import type { ColType, Column, CompositeType, TimeZoneDeps } from "./catalog.ts";
import { type FrameMark, markFrame, rewindFrame } from "./plan_params.ts";
import type { RegexProgram } from "./regex.ts";
import { type PropertyTable, sortKey as collationSortKey } from "./collation.ts";
import { compileRegex, compileSimilar, foldRegexPattern, similarToEscape } from "./regex.ts";
import type { Collation } from "./collation.ts";
import { builtinTier, type ReservedTier } from "./reserved_tier.ts";
import { bindOperator, findWindowKernel, soleKernel } from "./engine_kernel.ts";
import {
  AMBIGUOUS_OPERATOR,
  bindReservedOperator,
  comparisonOperatorNode,
  concatOperator,
  distinctOperatorNode,
  matchBinaryOperator,
  type OperatorChoice,
  polymorphicOperator,
  prefixOperatorFor,
  resolveArithmeticOperator,
} from "./reserved_operators.ts";
import type { ArrayShape, Value } from "./value.ts";
import { arrayShapeCmp, bpcharTrim, stringPair } from "./value.ts";
import { COSTS } from "./costs.ts";
import { valueCmp } from "./window.ts";
import type { JsonNode } from "./json.ts";
import { Decimal } from "./decimal.ts";
// Projections is a resolved select list: the evaluable projections and, per output column, its
// name, type, collation derivation, and typmod.
export type Projections = {
  nodes: RExpr[];
  names: string[];
  types: ResolvedType[];
  derivs: Deriv[];
  typmods: OutputDecl[];
  // itemStarts is the first output column of each written select item; a star makes several.
  itemStarts: number[];
};

// starColumnDeriv is the derivation of a column a `*` or `t.*` expanded, located at the `*` or the
// qualifier (PostgreSQL's expanded Var carries that location — spec/design/error-fields.md §10.2).
function starColumnDeriv(c: Column, loc: SrcLoc | undefined): Deriv {
  const d = catColumnDeriv(c);
  return d.kind === "implicit" ? { kind: "implicit", name: d.name, loc } : d;
}

// locateDerivs locates the implicit derivations derivs[from…] — columns a `*` or `t.*` expanded —
// at loc (see starColumnDeriv).
function locateDerivs(derivs: Deriv[], from: number, loc: SrcLoc | undefined): void {
  for (let i = from; i < derivs.length; i++) {
    const d = derivs[i]!;
    if (d.kind === "implicit") derivs[i] = { kind: "implicit", name: d.name, loc };
  }
}

// requireStarTables is PostgreSQL's exact error for a `*` with nothing to expand — a FROM-less SELECT
// (grammar.md §34). Qualifier-only rels don't count: they are RETURNING's old/new pseudo-relations,
// and that scope always also carries the real relation.
export function requireStarTables(scope: Scope): void {
  if (scope.rels.every((r) => r.qualifierOnly)) {
    throw engineError("syntax_error", "SELECT * with no tables specified is not valid");
  }
}

// expandStar appends a `*`'s output columns to out; pos and loc are the star's token position and
// source character position.
function expandStar(
  scope: Scope,
  ag: AggCtx,
  pos: number | undefined,
  loc: SrcLoc | undefined,
  out: Projections,
): void {
  const { nodes, names, types, derivs, typmods } = out;
  requireStarTables(scope);
  // The FROM planner fixed the `*` order (USING/NATURAL merges per join — PostgreSQL,
  // grammar.md §15); a merge's underlying copies are hidden and so absent from it.
  if (scope.star !== null) {
    for (const idx of scope.star) {
      const c = scope.columnAt(idx);
      // Each expanded column obeys the grouping rule exactly as a written reference would
      // (aggregates.md §4): in a grouped projection it must be a grouping column (else 42803) and
      // reads its group-row slot, never the flat input index.
      starColumnAvailable(scope, c.type);
      nodes.push(collectColumn(scope, ag, idx, c.name).node);
      names.push(c.name);
      types.push(resolvedTypeOfCol(c.type, scope.catalog));
      derivs.push(starColumnDeriv(c, loc));
      typmods.push(outputDeclOfColumn(c));
      scope.traceFlat(idx);
    }
    // A written `*` in a view body is frozen into its expansion (views.md §5).
    if (pos !== undefined && scope.catalog.viewTrace !== null) {
      scope.catalog.traceStar(
        pos,
        "bare",
        scope.star.map((idx): [string | null, string] => [
          scope.starLabel(idx),
          scope.columnAt(idx).name,
        ]),
      );
    }
    return;
  }
  // The RETURNING old/new pseudo-relations are qualifier-only: `*` expands the real
  // relations' columns exactly as before (grammar.md §32).
  for (let ri = 0; ri < scope.rels.length; ri++) {
    const r = scope.rels[ri]!;
    if (r.qualifierOnly) continue;
    // A write through a view returns the view's columns (views.md §15.2).
    if (r.layer !== undefined) {
      const from = derivs.length;
      expandLayerColumns(scope, ri, ag, out);
      locateDerivs(derivs, from, loc);
      continue;
    }
    const shown = r.table.columns.length - starHiddenCount(r, scope.ctes);
    r.table.columns.forEach((c, i) => {
      const idx = r.offset + i;
      if (i >= shown || scope.hidden.includes(idx)) return;
      // The grouping rule applies per expanded column (aggregates.md §4).
      starColumnAvailable(scope, c.type);
      nodes.push(collectColumn(scope, ag, idx, c.name).node);
      names.push(c.name);
      types.push(resolvedTypeOfCol(c.type, scope.catalog));
      derivs.push(starColumnDeriv(c, loc));
      typmods.push(outputDeclOfColumn(c));
    });
  }
}

// OutputItem is one output column of a SELECT list with every star expanded (grammar.md §8) — what a
// position in ORDER BY, GROUP BY and DISTINCT ON counts and an output name matches. A column a `*`,
// `t.*` or whole-row `(t).*` expanded is a "slot": the column it is, which a name may not single out.
// Any other is an "expr": a written item, or the field selection a `(c).*` over a composite value
// expanded.
export type OutputItem =
  | { kind: "slot"; r: Resolved; name: string }
  | { kind: "expr"; expr: Expr; alias: string | null };

// outputItems expands a SELECT list into its output columns.
export function outputItems(scope: Scope, items: SelectItems, params: ParamTypes): OutputItem[] {
  const out: OutputItem[] = [];
  const slot = (r: Resolved): void => {
    out.push({ kind: "slot", r, name: scope.columnOf(r).name });
  };
  const star = (): void => {
    requireStarTables(scope);
    for (const index of scope.star ?? []) slot({ level: 0, index });
  };
  if (items.kind === "all") {
    star();
    return out;
  }
  for (const { expr, alias } of items.items) {
    if (expr.kind === "qualifiedStar") {
      if (expr.qualifier === null) star();
      else scope.qualifiedStar(expr.qualifier).forEach(slot);
    } else if (expr.kind === "fieldStar") {
      const row = scope.wholeRowFields(expr.base);
      if (row !== null) {
        for (const f of row) slot(f.r);
        continue;
      }
      // The base is resolved here only for its type, so any column, aggregate or window call may
      // stand in it; resolveProjections applies the rules.
      const scratch: AggCtx = {
        collecting: true,
        groupKeys: Array.from({ length: scope.width() }, (_c, i) => i),
        specs: [],
        groupingSpecs: [],
        window: { base: WINDOW_RESULT_BASE, windowSpecs: [], windowKeys: [] },
      };
      fieldStarType(scope, expr.base, scratch, params).fields.forEach((_f, i, fields) => {
        out.push({ kind: "expr", expr: fieldStarItem(expr.base, fields, i), alias: null });
      });
    } else {
      out.push({ kind: "expr", expr, alias });
    }
  }
  return out;
}

// fieldStarType is the composite type of a `(base).*`'s base; another type is 42809. A base with no
// aggregate or window call is typed outside the grouping rule, which each expanded field obeys on its
// own: `SELECT (c).* … GROUP BY 1, 2` groups by c's fields, not by c.
function fieldStarType(
  scope: Scope,
  base: Expr,
  ag: AggCtx,
  params: ParamTypes,
): Extract<ResolvedType, { kind: "composite" }> {
  const calls = exprHasAggregate(base, hostRegistryOf(scope)) || exprHasWindow(base);
  const ctx = calls ? ag : { collecting: false, groupKeys: [], specs: [] };
  const { type } = resolve(scope, base, null, ctx, params);
  if (type.kind !== "composite") {
    throw engineError(
      "wrong_object_type",
      "column notation .* applied to type " + rtName(type) + ", which is not a composite type",
    );
  }
  return type;
}

// fieldStarItem is the field selection the i-th output column of `(base).*` is.
function fieldStarItem(base: Expr, fields: readonly { name: string }[], i: number): Expr {
  const field = fields[i]!.name;
  return fields.findIndex((f) => f.name === field) === i
    ? { kind: "fieldAccess", base, field }
    : { kind: "fieldAccess", base, field, index: i };
}

export function resolveProjections(
  scope: Scope,
  items: SelectItems,
  ag: AggCtx,
  params: ParamTypes,
): Projections {
  const nodes: RExpr[] = [];
  const names: string[] = [];
  const types: ResolvedType[] = [];
  const derivs: Deriv[] = [];
  const typmods: OutputDecl[] = [];
  const itemStarts: number[] = [];
  const out: Projections = { nodes, names, types, derivs, typmods, itemStarts };
  if (items.kind === "all") {
    itemStarts.push(0);
    expandStar(scope, ag, items.pos, items.loc, out);
    return out;
  }
  for (const it of items.items) {
    itemStarts.push(nodes.length);
    if (it.expr.kind === "qualifiedStar" && it.expr.qualifier === null) {
      expandStar(scope, ag, it.expr.pos, it.expr.loc, out);
      continue;
    }
    // `t.*` expands the FROM relation labeled `qualifier` into one output column per column, in
    // catalog order (grammar.md §15) — like bare `*` but for one named relation and mixable with
    // other items. The label resolves outward as a qualified column ref's does (Scope.qualifiedStar);
    // an unknown one is 42P01.
    if (it.expr.kind === "qualifiedStar") {
      const want = it.expr.qualifier!;
      const starLoc = it.expr.loc;
      const columns = scope.qualifiedStar(want);
      for (const r of columns) {
        // The grouping rule applies per expanded column, as for bare `*` (aggregates.md §4).
        const c = scope.columnOf(r);
        const { node, type } = resolveColumnRef(scope, ag, r, c.name);
        nodes.push(node);
        names.push(c.name);
        types.push(type);
        derivs.push(starColumnDeriv(c, starLoc));
        typmods.push(outputDeclOfColumn(c));
        if (r.layer === undefined) scope.ancestor(r.level).traceFlat(r.index);
      }
      // A written `rel.*` in a view body is frozen into `"rel" . "col"` references (views.md §5).
      if (it.expr.pos !== undefined && scope.catalog.viewTrace !== null) {
        scope.catalog.traceStar(
          it.expr.pos,
          "qualified",
          columns.map((r): [string | null, string] => [want, scope.columnOf(r).name]),
        );
      }
      continue;
    }
    // `(expr).*` expands a composite base into one output column per field, in declaration order
    // (spec/design/composite.md §S4). The base AST is re-resolved per field (Expr is plain data,
    // resolution is pure) — deterministic. A non-composite base is 42809.
    if (it.expr.kind === "fieldStar") {
      const base = it.expr.base;
      // `(t).*` over a whole-row reference is `t.*` (grammar.md §15).
      const row = scope.wholeRowFields(base);
      if (row !== null) {
        for (const f of row) {
          const c = scope.columnOf(f.r);
          const { node, type } = resolveColumnRef(scope, ag, f.r, c.name);
          nodes.push(node);
          names.push(f.name);
          types.push(type);
          derivs.push(catColumnDeriv(c));
          typmods.push(outputDeclOfColumn(c));
          scope.ancestor(f.r.level).traceFlat(f.r.index);
        }
        if (
          it.expr.pos !== undefined &&
          base.kind === "column" &&
          scope.catalog.viewTrace !== null
        ) {
          scope.catalog.traceStar(
            it.expr.pos,
            "row",
            row.map((f): [string | null, string] => [base.name, f.name]),
          );
        }
        continue;
      }
      const baseType = fieldStarType(scope, base, ag, params);
      // Each field keeps its declared typmod (PostgreSQL's FieldSelect).
      const fieldTypmods = (compositeOfExpr(scope, base)?.fields ?? []).map(outputDeclOfColumn);
      baseType.fields.forEach((f, i) => {
        const item = fieldStarItem(base, baseType.fields, i);
        nodes.push(resolve(scope, item, null, ag, params).node);
        names.push(f.name);
        types.push(f.type);
        derivs.push({ kind: "none" });
        typmods.push(fieldTypmods[i] ?? TYPMOD_NONE);
      });
      continue;
    }
    const { node, type } = resolve(scope, it.expr, null, ag, params);
    nodes.push(node);
    types.push(type);
    // The output column's collation derivation (spec/design/collation.md §1 "Derived relations"),
    // which a derived table / CTE over this body carries into its synthetic column.
    derivs.push(rtCollatable(type) ? deriveCollation(scope, it.expr) : { kind: "none" });
    typmods.push(deriveOutputDecl(scope, it.expr));
    names.push(it.alias ?? outputName(scope, it.expr));
  }
  return out;
}

// outputName is the output column name of an un-aliased select item (grammar.md §8/§15): a
// bare or qualified column reference takes the catalog's canonical name (never the qualifier,
// never the SELECT spelling); every other expression takes the fixed "?column?". The column is
// known to exist — resolve validated it.
export function outputName(scope: Scope, e: Expr): string {
  // A bare/qualified column takes the catalog's canonical name, whether it resolves to a local
  // relation or (correlated) an enclosing one — columnOf handles both. A qualifier that names no
  // relation (the column.field ambiguity fallback) takes the written name (PG; matching Rust).
  // A whole-row reference to a scalar function relation (no column of the name) is named by the
  // reference itself (PG).
  if (e.kind === "column") {
    try {
      return scope.columnOf(scope.resolveBareColumn(e.name)).name;
    } catch {
      return e.name;
    }
  }
  if (e.kind === "qualifiedColumn") {
    try {
      return scope.columnOf(scope.resolveQualified(e.qualifier, e.name)).name;
    } catch {
      return e.name;
    }
  }
  // An un-aliased aggregate call is named by its exact function name (PG; §8). A field
  // selection takes the FIELD name (PG names the output column after the field).
  if (e.kind === "funcCall") return e.name;
  // The fixed keyword lowercased (PG; grammar.md §51) — no expression printer needed.
  if (e.kind === "coalesce") return "coalesce";
  // The fixed keyword lowercased (PG; grammar.md §52).
  if (e.kind === "greatestLeast") return e.greatest ? "greatest" : "least";
  if (e.kind === "nullIf") return "nullif";
  if (e.kind === "fieldAccess") return e.field;
  // A subscript takes the base array's name (PG names `a[1]` after `a`); `a[1][2]` recurses to the
  // same base. A non-column base falls through to `?column?`.
  if (e.kind === "subscript") return outputName(scope, e.base);
  // A cast takes its operand's name when the operand has one (PG: `amount::text` is named `amount`,
  // so a trailing `ORDER BY amount` sorts the cast's output). A cast of an unnamed operand keeps
  // `?column?`, where PG uses the type's name (grammar.md §8).
  if (e.kind === "cast") return outputName(scope, e.inner);
  return "?column?";
}

// orderAliasMatch resolves a bare ORDER BY name against the SELECT output columns — PostgreSQL's
// SQL92 rule that an ORDER BY simple name binds an OUTPUT column (an AS alias or an item's derived
// name — grammar.md §8/§10) BEFORE an input column, the opposite of GROUP BY's precedence. Returns
// the matching output column (the caller routes it exactly like the same ordinal: a plain column
// stays on the slot fast path, a computed item is materialized), or null when no output name matches
// (the caller falls back to the FROM scope). Matching is byte-exact (§8). Two columns of the same
// name with DIFFERENT values are ambiguous (42702); the same expression twice, or one column reached
// by a star and by its name, is not, matching PG.
export function orderAliasMatch(
  items: OutputItem[],
  name: string,
  scope: Scope,
): OutputItem | null {
  let found: OutputItem | null = null;
  for (const it of items) {
    const oname = it.kind === "slot" ? it.name : (it.alias ?? outputName(scope, it.expr));
    if (oname !== name) continue;
    if (found === null) found = it;
    else if (!sameOutput(scope, found, it))
      throw engineError("ambiguous_column", `ORDER BY "${name}" is ambiguous`);
  }
  return found;
}

// sameOutput reports whether two output columns are the same expression: structurally equal, or
// references to one column.
function sameOutput(scope: Scope, a: OutputItem, b: OutputItem): boolean {
  if (a.kind === "expr" && b.kind === "expr" && exprEqual(a.expr, b.expr)) return true;
  const ca = outputItemColumn(scope, a);
  const cb = outputItemColumn(scope, b);
  return ca !== null && cb !== null && sameColumn(ca, cb);
}

// outputItemColumn is the column a plain-column output item reads, or null for a computed one (a
// whole-row reference included).
function outputItemColumn(scope: Scope, it: OutputItem): Resolved | null {
  if (it.kind === "slot") return it.r;
  try {
    return scope.columnRef(it.expr);
  } catch {
    return null; // no such column: a whole-row reference
  }
}

// outputsHaveColumn reports whether a sort key over column r, under its COLLATE if it has one, is an
// output column: that column, however either is written, or that column under the same COLLATE. A
// whole-row reference item is no single column.
export function outputsHaveColumn(
  items: OutputItem[],
  scope: Scope,
  r: Resolved,
  collation: string | null,
): boolean {
  return items.some((it) => {
    let item = it;
    if (it.kind === "expr" && it.expr.kind === "collate") {
      if (it.expr.collation !== collation) return false;
      item = { kind: "expr", expr: it.expr.inner, alias: null };
    }
    const col = outputItemColumn(scope, item);
    return col !== null && sameColumn(col, r);
  });
}

// resolveBooleanFilter resolves a WHERE / ON expression; it must resolve to boolean (or an
// untyped NULL, always unknown → no rows). An integer- or text-valued one is a 42804.
export function resolveBooleanFilter(scope: Scope, e: Expr, params: ParamTypes): RExpr {
  return foldConstants(resolveBooleanFilterUnfolded(scope, e, params), scope.catalog.foldEnv());
}

// resolveBooleanFilterUnfolded is resolveBooleanFilter before constant folding: a persisted
// predicate's host dependencies are collected and verified over it, so a folded immutable host call
// is still recorded (planner.md §3.7).
export function resolveBooleanFilterUnfolded(scope: Scope, e: Expr, params: ParamTypes): RExpr {
  // WHERE / ON filters run before any grouping, so an aggregate here is 42803 (Forbidden).
  const { node, type } = resolve(
    scope,
    e,
    null,
    { collecting: false, groupKeys: [], specs: [] },
    params,
  );
  if (type.kind !== "bool" && type.kind !== "null") {
    throw positionedAt(typeError("argument of WHERE must be boolean"), exprLocation(e));
  }
  return node;
}

// resolveWholeRowRecord resolves a record whole-row reference (spec/design/grammar.md §15
// "Whole-row references"): ROW(…) over the relation's columns, typed as an anonymous record whose
// fields carry the column names — so row_to_json(t) keys its members by them — and NULL where
// `presence` (a NOT NULL column) is NULL, a NULL-extended row. e is the whole expression: a GROUP BY
// t key it matches reads that slot.
export function resolveWholeRowRecord(
  scope: Scope,
  ag: AggCtx,
  e: Expr,
  fields: { name: string; r: Resolved }[],
  presence: Resolved | null,
): { node: RExpr; type: ResolvedType } {
  const m = matchGroupExpr(ag, e);
  if (m !== null) return { node: { kind: "column", index: m.slot }, type: m.ty };
  const nodes: RExpr[] = [];
  const types: { name: string; type: ResolvedType }[] = [];
  for (const f of fields) {
    const column = scope.columnOf(f.r).name;
    const { node, type } = resolveColumnRef(scope, ag, f.r, column);
    nodes.push(node);
    types.push({ name: f.name, type });
  }
  const type: ResolvedType = { kind: "composite", name: null, fields: types };
  const row: RExpr = { kind: "row", fields: nodes };
  if (presence === null) return { node: row, type };
  const column = scope.columnOf(presence).name;
  const test = resolveColumnRef(scope, ag, presence, column).node;
  return { node: nullUnlessPresent(test, row), type };
}

// resolveColumnRef turns a chain resolution into a resolved node + type (§26). A Local column
// obeys the grouping rule (collectColumn); an Outer (correlated) reference is a per-outer-row
// CONSTANT, so it bypasses that rule and resolves to an outerColumn reading the enclosing row at
// eval; its type is the ancestor column's.
export function resolveColumnRef(
  scope: Scope,
  ag: AggCtx,
  r: Resolved,
  name: string,
): { node: RExpr; type: ResolvedType } {
  // A column whose type is or contains an unavailable host type cannot be read (host-types.md §9).
  if (r.layer === undefined) {
    const e = unavailableHost(scope.columnOf(r).type, scope.catalog);
    if (e !== null) throw e.unavailableErr();
  }
  // A column that is itself an expression GROUP BY key — an enclosing query's, a virtual generated one
  // — reads its group slot, so a ROLLUP grand-total row sees it NULL, as in PostgreSQL.
  const key = matchGroupColumn(ag, r);
  if (key !== null) return { node: { kind: "column", index: key.slot }, type: key.ty };
  if (r.layer !== undefined) return resolveLayerRef(scope, ag, r, name);
  if (r.level === 0) return collectColumn(scope, ag, r.index, name);
  return outerColumnRef(
    scope,
    ag,
    r.level,
    r.index,
    resolvedTypeOfCol(scope.columnOf(r).type, scope.catalog),
    name,
  );
}

// outerColumnRef builds the correlated reference to flat column idx of the scope `level` hops out
// (§26). An ancestor that is GROUPED (scope.groupKeys — its projection / HAVING / ORDER BY planned
// this subquery) hands the subquery its GROUP row, so the column must be one of its grouping keys
// (else 42803, PostgreSQL's "subquery uses ungrouped column") and the node reads that key's slot; an
// ungrouped ancestor hands its input row, read at the flat index. The index is thus always a slot of
// the row the evaluator finds `level` frames out. An enclosing-query column that is itself a GROUP
// BY key of THIS query reads this query's group slot instead (resolveColumnRef).
export function outerColumnRef(
  scope: Scope,
  ag: AggCtx,
  level: number,
  idx: number,
  type: ResolvedType,
  name: string,
): { node: RExpr; type: ResolvedType } {
  // A virtual generated column reads as its expansion (generated-columns.md §5).
  if (isVirtualAt(scope.ancestor(level), idx)) {
    return resolveVirtualColumn(scope, ag, level, idx, name);
  }
  let slot = idx;
  const keys = scope.ancestor(level).groupKeys;
  if (keys !== null) {
    slot = keys.indexOf(idx);
    if (slot < 0) {
      throw engineError(
        "grouping_error",
        "subquery uses ungrouped column " + name + " from outer query",
      );
    }
  }
  return { node: { kind: "outerColumn", level, index: slot }, type };
}

// resolveLayerRef resolves a reference to a column of a layered relation (a write through a view,
// views.md §15.2): an updatable column is the base column itself; a read-only one is its select
// item, resolved in the owning view body's isolated scope placed r.level scopes out, so its column
// references read the same base row.
export function resolveLayerRef(
  scope: Scope,
  ag: AggCtx,
  r: Resolved,
  name: string,
): { node: RExpr; type: ResolvedType } {
  const anc = scope.ancestor(r.level);
  const rel = anc.rels[r.layer!.rel]!;
  const f = followLayer(rel.layer!, r.layer!.col);
  if (f.kind === "base") {
    const idx = rel.offset + f.index;
    if (r.level === 0) return collectColumn(scope, ag, idx, name);
    // A virtual base column reads as its expansion (generated-columns.md §5.1).
    if (isVirtualAt(anc, idx)) return resolveVirtualColumn(scope, ag, r.level, idx, name);
    return {
      node: { kind: "outerColumn", level: r.level, index: idx },
      type: resolvedTypeOfCol(anc.columnAt(idx).type, scope.catalog),
    };
  }
  // On a RETURNING old / new version no row has, the item is NULL; on one some rows lack, it follows
  // the rule of a virtual generated column (generated-columns.md §5.3), as the columns it reads do.
  if (rel.absent === true) {
    const type = resolvedTypeOfCol(rel.layer!.columns[r.layer!.col]!.type, scope.catalog);
    return { node: { kind: "constNull" }, type };
  }
  const below = f.owner.below!;
  let at = Scope.layerBody(scope.catalog, rel.table, rel.offset, f.owner.belowLabel, below);
  let test: RExpr | null = null;
  if (rel.nullable === true) {
    at.rels[0]!.nullable = true;
    const names = below.columns.map((c) => c.name);
    if (!nullPropagating(f.expr, names)) {
      const index = rel.offset + nullExtensionTest(rel.table, name);
      test =
        r.level === 0 ? { kind: "column", index } : { kind: "outerColumn", level: r.level, index };
    }
  }
  for (let i = 0; i < r.level; i++) at = new Scope([], scope.catalog, at, true);
  const forbidden: AggCtx = { collecting: false, groupKeys: [], specs: [] };
  const { node, type } = resolve(at, f.expr, null, forbidden, new ParamTypes());
  return { node: test === null ? node : nullUnlessPresent(test, node), type };
}

// expandLayerColumns expands a layered relation's `*` (a write through a view, views.md §15.2): each
// of the view's columns, by name, resolved through the layer.
function expandLayerColumns(scope: Scope, rel: number, ag: AggCtx, out: Projections): void {
  scope.rels[rel]!.layer!.columns.forEach((c, col) => {
    const { node, type } = resolveColumnRef(
      scope,
      ag,
      { level: 0, index: -1, layer: { rel, col } },
      c.name,
    );
    out.nodes.push(node);
    out.names.push(c.name);
    out.types.push(type);
    out.derivs.push(catColumnDeriv(c));
    out.typmods.push(outputDeclOfColumn(c));
  });
}

// resolveFieldOf resolves a composite field selection `base.field` (spec/design/composite.md §S4)
// given the already-resolved `base` node and its static type: `base` must be composite — else 42809
// (wrong_object_type, PG's "column notation applied to non-composite") — and `field` must name one
// of its fields by exact name (PG folds the identifier), else 42703 (undefined_column). Returns
// the `field` RExpr node carrying the fixed field ordinal, plus the field's static type.
export function resolveFieldOf(
  baseNode: RExpr,
  baseType: ResolvedType,
  field: string,
): { node: RExpr; type: ResolvedType } {
  if (baseType.kind !== "composite") {
    throw engineError(
      "wrong_object_type",
      "column notation ." +
        field +
        " applied to type " +
        rtName(baseType) +
        ", which is not a composite type",
    );
  }
  const lower = field;
  const idx = baseType.fields.findIndex((f) => f.name === lower);
  if (idx < 0) throw undefinedColumn(field);
  return {
    node: { kind: "field", base: baseNode, index: idx },
    type: baseType.fields[idx]!.type,
  };
}

// planSubquery plans a subquery operand against the scope chain (§26). Rejects a non-SELECT context
// (UPDATE/DELETE/INSERT — allowSubquery false) with 0A000. A $N inside the subquery is allowed: the
// shared params table is threaded into the inner plan, so a parameter typed by an inner context
// (WHERE inner.col = $1) infers statement-wide and unifies with any outer use of the same $N. A
// parameter with NO type context anywhere stays uninferred and finalize raises 42P18 (a documented
// divergence from PostgreSQL, which defaults such a $N to text — grammar.md §26). The inner query is
// resolved ONCE, with `scope` as its parent, so correlated references become outerColumn and errors
// fire even over an empty outer.
export function planSubquery(
  scope: Scope,
  inner: QueryExpr,
  ag: AggCtx,
  params: ParamTypes,
): QueryPlan {
  if (!scope.allowSubquery) {
    throw engineError(
      "feature_not_supported",
      "subqueries are only supported in a SELECT statement",
    );
  }
  // Every form and nesting level comes through here. Unless the caller vets
  // every body after planning, exclude subqueries from the cache because
  // folding can introduce a slot holding this execution's result.
  if (!params.scanSubqueries) params.uncacheable = true;
  // The inner query sees whether THIS level evaluates its row grouped (scope.groupKeys): a
  // collecting context plans the subquery over the group row, any other over the input row.
  const savedKeys = scope.groupKeys;
  scope.groupKeys = ag.collecting ? ag.groupKeys : null;
  // attemptUnsafe is scoped per subquery, so an uncorrelated one knows whether a discarded lane
  // attempt may simply forget it ran (grammar.md §26, cost.md §6.1).
  const outerUnsafe = params.attemptUnsafe;
  params.attemptUnsafe = false;
  try {
    // The subquery inherits the enclosing scope's CTE bindings directly (cte.md §2) — visible at
    // any nesting depth without counting as a correlation level.
    // Only count the nested bindings visible on entry. Planning bumps their counters even
    // for references in deeper bodies, but a shadowing definition has its own counter.
    const nestedRefs = () => scope.ctes.reduce((n, b) => (b.nested ? n + b.refs : n), 0);
    const before = nestedRefs();
    const plan = scope.catalog.planQuery(inner, scope, scope.ctes, params);
    params.scanSubqueries?.push(plan);
    if (nestedRefs() !== before) plan.readsNestedCTE = true;
    params.lastSubqueryAttemptSafe = !params.attemptUnsafe;
    return plan;
  } finally {
    scope.groupKeys = savedKeys;
    params.attemptUnsafe ||= outerUnsafe;
  }
}

// planRowSubquery plans a ROW-VALUED subquery (grammar.md §26) whose left operand is a row
// constructor of `arity` fields: the body must yield exactly `arity` columns (fewer / more is 42601,
// PostgreSQL's "subquery has too few / too many columns"). Returns the plan and the anonymous
// composite type its rows take (fields f1…fN over the column types, like a ROW(…) constructor).
export function planRowSubquery(
  scope: Scope,
  inner: QueryExpr,
  arity: number,
  ag: AggCtx,
  params: ParamTypes,
): { plan: QueryPlan; type: ResolvedType } {
  const plan = planSubquery(scope, inner, ag, params);
  const n = plan.columnTypes.length;
  if (n !== arity) {
    const which = n < arity ? "few" : "many";
    throw engineError("syntax_error", `subquery has too ${which} columns`);
  }
  const fields = plan.columnTypes.map((type, i) => ({ name: "f" + (i + 1), type }));
  return { plan, type: { kind: "composite", name: null, fields } };
}

// planMembershipSubquery plans the body of an IN / ANY / ALL subquery, returning the plan, the
// element type each body row contributes, and whether it is ROW-VALUED. A row-constructor `lhs`
// makes it row-valued (planRowSubquery); any other `lhs` needs exactly one body column (42601
// otherwise).
function planMembershipSubquery(
  scope: Scope,
  lhs: Expr,
  inner: QueryExpr,
  ag: AggCtx,
  params: ParamTypes,
): { plan: QueryPlan; elem: ResolvedType; rowValued: boolean } {
  if (lhs.kind === "row") {
    const r = planRowSubquery(scope, inner, lhs.fields.length, ag, params);
    return { plan: r.plan, elem: r.type, rowValued: true };
  }
  const plan = planSubquery(scope, inner, ag, params);
  if (plan.columnTypes.length !== 1) {
    throw engineError("syntax_error", "subquery has too many columns");
  }
  return { plan, elem: plan.columnTypes[0]!, rowValued: false };
}

// foldInSessionZone runs a resolve-time text-input fold (a string literal adapting to a
// datetime/container context) in the session zone, recording on params whether it read the zone
// (ParamTypes.noteInputZone — timezones.md §9.3).
function foldInSessionZone<T>(scope: Scope, params: ParamTypes, fold: (iz: InputZone) => T): T {
  const iz = scope.catalog.inputZone();
  const out = fold(iz);
  params.noteInputZone(iz);
  return out;
}

// resolve resolves one Expr into an RExpr plus its static type. ctx (non-null) is the
// type an untyped integer literal should adapt to (spec/design/types.md §6); null
// defaults a bare literal to i64.
export function resolve(
  scope: Scope,
  e: Expr,
  ctx: ScalarType | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  cancellationCheckpoint();
  // A CAST(x AS t) of a non-literal is located by whether it is a no-op, decided from x's resolved
  // type (spec/design/error-fields.md §10.2): x's own resolution below records its type.
  const decide = e.kind === "cast" && castLocationDecided(e);
  if (decide) {
    castOperandWatch.add(e.inner);
    setCastOperandType(params, e.inner, undefined);
  }
  let r: { node: RExpr; type: ResolvedType };
  try {
    r = resolveNode(scope, e, ctx, ag, params);
  } catch (err) {
    if (err instanceof EngineError) throw locateNodeError(err, e);
    throw err;
  }
  if (castOperandWatch.has(e)) setCastOperandType(params, e, r.type);
  if (decide) {
    const verdict = castVerdict(scope, e, r.type);
    if (verdict === undefined) castNoopVerdicts.delete(e);
    else castNoopVerdicts.set(e, verdict);
  }
  return r;
}

// castOperandWatch holds the operands of the CAST(x AS t) nodes whose location resolve decides;
// castOperandTypes records each one's resolved type once it has resolved.
const castOperandWatch = new WeakSet<Expr>();
const castOperandTypes = new WeakMap<Expr, ResolvedType>();

// castOperandTypeOf is the CAST operand e's recorded type, undefined when none is recorded.
export function castOperandTypeOf(e: Expr): ResolvedType | undefined {
  return castOperandTypes.get(e);
}

// setCastOperandType records (or, undefined, clears) the CAST operand e's resolved type, logging the
// value it replaces in params.castJournal so a probe can rewind it (markProbe).
export function setCastOperandType(params: ParamTypes, e: Expr, t: ResolvedType | undefined): void {
  params.castJournal.push({ e, prev: castOperandTypes.get(e) });
  if (t === undefined) castOperandTypes.delete(e);
  else castOperandTypes.set(e, t);
}

// ProbeMark is the resolution state before a probe: a speculative resolution of an operand, made only
// to learn its type, whose result is discarded when the path it probes for does not apply
// (resolveHostCast's host-operand peek, resolveBinaryWithHosts,
// hostSlotArgs). The path taken resolves the operand again, perhaps in another context, so nothing
// the probe changed may survive it — the aggregates it collected, and everything it noted in the
// parameter state: an inferred parameter type, the plan flags, a time zone dependency, the type it
// recorded for an enclosing CAST's operand (the CAST's error location), and the planning frame's
// observations. rewindProbe restores all of them, so the statement resolves exactly as it would
// without the probe. indexContext is the statement's, so it needs no mark.
export type ProbeMark = {
  ag: AggMark;
  viewCalls: number;
  types: (ColType | null)[];
  uncacheable: boolean;
  scanSubqueries: number;
  nonimmutable: boolean;
  attemptUnsafe: boolean;
  lastSubqueryAttemptSafe: boolean;
  timezoneDeps: TimeZoneDeps;
  castJournal: number;
  frame: FrameMark;
};

// markProbe records the state a probe starts from. The arrays are copied: noting a type or a zone
// writes into them in place.
export function markProbe(ag: AggCtx, params: ParamTypes): ProbeMark {
  return {
    ag: aggMark(ag),
    viewCalls: params.viewCalls?.length ?? 0,
    types: [...params.types],
    uncacheable: params.uncacheable,
    scanSubqueries: params.scanSubqueries?.length ?? 0,
    nonimmutable: params.nonimmutable,
    attemptUnsafe: params.attemptUnsafe,
    lastSubqueryAttemptSafe: params.lastSubqueryAttemptSafe,
    timezoneDeps: {
      dynamic: params.timezoneDeps.dynamic,
      zones: [...params.timezoneDeps.zones],
    },
    castJournal: params.castJournal.length,
    frame: markFrame(),
  };
}

// rewindProbe undoes every change a probe made since m (ProbeMark). The arrays are copied again, so
// a mark rewound twice (resolveBinaryWithHosts') restores the same state each time.
export function rewindProbe(ag: AggCtx, params: ParamTypes, m: ProbeMark): void {
  aggRewind(ag, m.ag);
  if (params.viewCalls !== null) params.viewCalls.length = m.viewCalls;
  params.types = [...m.types];
  params.uncacheable = m.uncacheable;
  if (params.scanSubqueries) params.scanSubqueries.length = m.scanSubqueries;
  params.nonimmutable = m.nonimmutable;
  params.attemptUnsafe = m.attemptUnsafe;
  params.lastSubqueryAttemptSafe = m.lastSubqueryAttemptSafe;
  params.timezoneDeps.dynamic = m.timezoneDeps.dynamic;
  params.timezoneDeps.zones = [...m.timezoneDeps.zones];
  const j = params.castJournal;
  while (j.length > m.castJournal) {
    const w = j.pop()!;
    if (w.prev === undefined) castOperandTypes.delete(w.e);
    else castOperandTypes.set(w.e, w.prev);
  }
  rewindFrame(m.frame);
}

// castVerdict decides whether the CAST(x AS t) e, resolved to castTy, is a no-op — PostgreSQL's
// coerce_to_target_type returning x itself (spec/design/error-fields.md §10.2): x's type is exactly
// the target's and its typmod equals the target's. A numeric literal has PostgreSQL's literal type,
// a bind parameter is never a no-op, and a domain is its own type: a cast to domain d is a no-op only
// for an operand of d, and an operand of a domain is never a no-op to another type. undefined when
// x's type was not recorded.
function castVerdict(scope: Scope, e: Of<"cast">, castTy: ResolvedType): boolean | undefined {
  const inner = e.inner;
  if (isDomainCastTarget(scope.catalog.typeCatalogSnap(), e.typeName)) {
    return operandDomain(scope, inner) === e.typeName;
  }
  let inTy: ResolvedType;
  if (inner.kind === "param") {
    return false;
  } else if (inner.kind === "literal" && inner.literal.kind === "int") {
    const v = inner.literal.int;
    if (v >= -2147483648n && v <= 2147483647n) inTy = resolvedTypeOf("i32");
    else if (v >= -9223372036854775808n && v <= 9223372036854775807n) inTy = resolvedTypeOf("i64");
    else inTy = { kind: "decimal" };
  } else if (inner.kind === "literal" && inner.literal.kind === "decimal") {
    inTy = { kind: "decimal" };
  } else {
    const seen = castOperandTypes.get(inner);
    if (seen === undefined) {
      // A ROW(…) cast to a composite type casts field by field and never resolves the ROW as one
      // value (resolveRowToComposite): an anonymous record into a named type always converts.
      if (inner.kind === "row") return false;
      return undefined;
    }
    inTy = seen;
  }
  if (operandDomain(scope, inner) !== "") return false;
  return (
    resolvedTypeEqual(inTy, castTy) &&
    typmodEqual(deriveTypmod(scope, inner), deriveTypmod(scope, e))
  );
}

// operandDomain is the domain e is typed by syntactically — a column declared with a domain, or a
// cast to one — or "" (spec/design/error-fields.md §10.2).
function operandDomain(scope: Scope, e: Expr): string {
  const ofColumn = (res: () => Resolved): string => {
    try {
      const d = scope.columnOf(res()).domain;
      return d === undefined || d === null ? "" : domainUseText(d);
    } catch {
      return "";
    }
  };
  switch (e.kind) {
    case "column":
      return ofColumn(() => scope.resolveBare(e.name));
    case "qualifiedColumn":
      return ofColumn(() => scope.resolveQualified(e.qualifier, e.name));
    case "fieldAccess":
      return scope.wholeRowFields(e.base) === null ? "" : ofColumn(() => scope.wholeRowField(e)!);
    case "cast":
      return isDomainCastTarget(scope.catalog.typeCatalogSnap(), e.typeName) ? e.typeName : "";
    default:
      return "";
  }
}

// FirstPass is an operand's first, hint-free resolution, kept so a second, hinted pass can reuse it
// (reResolve). Two-pass operand resolution (`||`, the containment operators, the polymorphic array
// functions, …) resolves an operand once to learn its type, then again with the element type its
// sibling fixed. Resolving the whole operand twice would resolve every nested two-pass operand twice
// per level, so a nested chain would cost 2^depth before any cost is metered (cost.md §7).
export interface FirstPass {
  node: RExpr;
  type: ResolvedType;
  // The child results a hint passes through to, for an ARRAY[…], COLLATE, or unary minus whose
  // children the hint can change; opaque otherwise.
  shape: FirstPassShape;
}

type FirstPassShape =
  | { kind: "opaque" }
  // An ARRAY[…] constructor: each item's first pass.
  | { kind: "array"; items: FirstPass[] }
  // A COLLATE or unary minus: the operand's first pass.
  | { kind: "wrap"; inner: FirstPass };

// opaqueFirstPass takes a resolution as final: a second pass resolves its expression afresh only if
// it is hint-sensitive.
export function opaqueFirstPass(r: { node: RExpr; type: ResolvedType }): FirstPass {
  return { node: r.node, type: r.type, shape: { kind: "opaque" } };
}

// hintSensitive reports whether resolving e under a hint can differ from resolving it with none. The
// hint (ctx) reaches only an integer, decimal, or string literal and a bind parameter, through an
// ARRAY[…], a COLLATE, or a unary minus. Every other node resolves its children with hints of its
// own, so its resolution is the same under any hint: the same node, type, errors, and parameter
// types (a repeated parameter inference is an idempotent join, ParamTypes.noteCol).
export function hintSensitive(e: Expr): boolean {
  switch (e.kind) {
    case "literal":
      return e.literal.kind === "int" || e.literal.kind === "decimal" || e.literal.kind === "text";
    case "param":
      return true;
    case "array":
      return e.elements.some(hintSensitive);
    case "collate":
      return hintSensitive(e.inner);
    case "unary":
      return e.op === "neg" && hintSensitive(e.operand);
    default:
      return false;
  }
}

// resolveFirst resolves e with no hint, as resolve(scope, e, null, …), keeping what reResolve needs.
export function resolveFirst(scope: Scope, e: Expr, ag: AggCtx, params: ParamTypes): FirstPass {
  try {
    return resolveFirstNode(scope, e, ag, params);
  } catch (err) {
    if (err instanceof EngineError) throw locateNodeError(err, e);
    throw err;
  }
}

function resolveFirstNode(scope: Scope, e: Expr, ag: AggCtx, params: ParamTypes): FirstPass {
  // A node matching a GROUP BY expression resolves to its group slot under any hint.
  if (
    !hintSensitive(e) ||
    (e.kind !== "column" && e.kind !== "qualifiedColumn" && matchGroupExpr(ag, e) !== null)
  ) {
    return opaqueFirstPass(resolveNode(scope, e, null, ag, params));
  }
  switch (e.kind) {
    case "array": {
      const items: FirstPass[] = [];
      for (const el of e.elements) items.push(resolveFirst(scope, el, ag, params));
      const nodes = items.map((f) => f.node);
      const elemTypes = items.map((f) => f.type);
      const r = arrayCtorNode(scope, e.elements, nodes, elemTypes, ag, params);
      // An item converted to a host common type (host-types.md §5.3) is kept as converted.
      for (let i = 0; i < items.length; i++) {
        items[i] = { ...items[i]!, node: nodes[i]!, type: elemTypes[i]! };
      }
      return { node: r.node, type: r.type, shape: { kind: "array", items } };
    }
    case "collate": {
      const inner = resolveFirst(scope, e.inner, ag, params);
      const r = collateNode(scope, e.collation, inner);
      return { node: r.node, type: r.type, shape: { kind: "wrap", inner } };
    }
    case "unary": {
      // hintSensitive admits only a unary minus here.
      if (isUnknownLiteral(e.operand)) throw ambiguousOperator("-", false);
      const inner = resolveFirst(scope, e.operand, ag, params);
      const r = prefixNode("-", inner);
      return { node: r.node, type: r.type, shape: { kind: "wrap", inner } };
    }
    default:
      return opaqueFirstPass(resolveNode(scope, e, null, ag, params));
  }
}

// reResolveUnder resolves e with type t as its context, given its resolveFirst result (first; null
// for none): a type with a scalar member gives it as reResolve's hint; for a type with none (uuid,
// bytea: builtin-registration.md §3.6 item 5) or a host type, only a bare string literal or $N is
// resolved again, adopting the type by its input (adoptContainerParam), and anything else keeps its
// first resolution.
export function reResolveUnder(
  scope: Scope,
  e: Expr,
  t: ResolvedType,
  first: FirstPass | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const st = elemScalarHint(t);
  if (st !== null) {
    return first === null
      ? resolve(scope, e, st, ag, params)
      : reResolve(scope, e, st, first, ag, params);
  }
  if ((e.kind === "literal" && e.literal.kind === "text") || e.kind === "param") {
    const r = adoptContainerParam(scope, e, t, params);
    if (r !== null) return r;
  }
  if (first !== null) return { node: first.node, type: first.type };
  return resolve(scope, e, null, ag, params);
}

// reResolve resolves e under the hint ctx, as resolve(scope, e, ctx, …), given its resolveFirst
// result. Only the literals and parameters the hint reaches are resolved again; every other
// subexpression keeps its first resolution, so each is resolved once however deeply two-pass operands
// nest.
export function reResolve(
  scope: Scope,
  e: Expr,
  ctx: ScalarType | null,
  first: FirstPass,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  if (!hintSensitive(e)) return { node: first.node, type: first.type };
  try {
    return reResolveNode(scope, e, ctx, first, ag, params);
  } catch (err) {
    if (err instanceof EngineError) throw locateNodeError(err, e);
    throw err;
  }
}

function reResolveNode(
  scope: Scope,
  e: Expr,
  ctx: ScalarType | null,
  first: FirstPass,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const shape = first.shape;
  if (e.kind === "array" && shape.kind === "array") {
    const nodes: RExpr[] = [];
    const elemTypes: ResolvedType[] = [];
    for (let i = 0; i < e.elements.length; i++) {
      const r = reResolve(scope, e.elements[i]!, ctx, shape.items[i]!, ag, params);
      nodes.push(r.node);
      elemTypes.push(r.type);
    }
    return arrayCtorNode(scope, e.elements, nodes, elemTypes, ag, params);
  }
  if (e.kind === "collate" && shape.kind === "wrap") {
    const inner = reResolve(scope, e.inner, ctx, shape.inner, ag, params);
    return collateNode(scope, e.collation, inner);
  }
  if (e.kind === "unary" && e.op === "neg" && shape.kind === "wrap") {
    const inner = reResolve(scope, e.operand, ctx, shape.inner, ag, params);
    return prefixNode("-", inner);
  }
  // A literal, a parameter, or a node resolved whole the first time: resolve it afresh.
  return resolveNode(scope, e, ctx, ag, params);
}

// arrayCtorNode builds an ARRAY[…] constructor from its resolved items (spec/design/array.md §1). The
// item types unify; items that are themselves arrays make a nested (multidim-stacking) constructor
// whose result is the SAME array type (dimension-agnostic, §2/§4), otherwise it is a flat 1-D array of
// the unified element.
//
// The elements unify as COALESCE's arguments do (types.md §4): a bpchar / text mix converts to the
// first's type, an f32 element of an f64 array is wrapped in the ordinary f32 → f64 cast (charged,
// as a COALESCE arm's — cost.md "Mixed-width floats"), and an integer element of a decimal array
// converts scale-0 for nothing — a constant at resolve, any other element at eval (coerceDecimal).
// elemTypes is updated for each element whose node now has the common type.
// A host-registered element type among others unifies by select_common_type, each other element
// converted to it in place in nodes and elemTypes (host-types.md §5.3).
function arrayCtorNode(
  scope: Scope,
  items: Expr[],
  nodes: RExpr[],
  elemTypes: ResolvedType[],
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  let common = unifyHostInputs(
    scope,
    items,
    nodes,
    elemTypes,
    arrayElementPair,
    "ARRAY",
    fixedMismatch("array elements must all be of the same type"),
    ag,
    params,
  );
  if (common === null) {
    adaptBpcharArms(
      items,
      nodes,
      elemTypes,
      items.map((_, i) => i),
    );
    try {
      common = unifyArrayElementTypes(elemTypes);
    } catch (err) {
      throw positionedAt(err, mismatchLocation(elemTypes, items, unifyArrayElementTypes));
    }
  }
  if (common.kind === "array") {
    return {
      node: { kind: "array", elements: nodes, nested: true, coerceDecimal: false },
      type: common,
    };
  }
  let widenInts = false;
  for (let i = 0; i < elemTypes.length; i++) {
    const t = elemTypes[i]!;
    const node = nodes[i]!;
    if (
      common.kind === "float" &&
      t.kind !== "null" &&
      !(t.kind === "float" && t.ty === common.ty)
    ) {
      nodes[i] = castToFloat(node, t, common.ty);
      elemTypes[i] = common;
    } else if (common.kind === "decimal" && t.kind === "int" && node.kind === "constInt") {
      nodes[i] = { kind: "constDecimal", value: Decimal.fromBigInt(node.value) };
      elemTypes[i] = common;
    } else if (common.kind === "decimal" && t.kind === "int") {
      widenInts = true;
    }
  }
  return {
    node: { kind: "array", elements: nodes, nested: false, coerceDecimal: widenInts },
    type: { kind: "array", elem: common },
  };
}

// collateNode is `expr COLLATE "name"` over its resolved operand (spec/design/collation.md §1): the
// operand must be collatable (text / text[], 42804, PG-matching) and the named collation must exist
// ("C" or loaded, else 42704). A runtime PASSTHROUGH — a collation only changes the ORDERING
// comparisons / ORDER BY, derived from the AST at those sites — so it returns the operand unchanged.
function collateNode(
  scope: Scope,
  collation: string,
  r: { node: RExpr; type: ResolvedType },
): { node: RExpr; type: ResolvedType } {
  if (!rtCollatable(r.type) && r.type.kind !== "null") {
    throw typeError(`collations are not supported by type ${rtName(r.type)}`);
  }
  resolveCollationName(scope.catalog, collation); // surfaces 42704 for an unknown name
  return { node: r.node, type: r.type };
}

// prefixNode is a reserved prefix operator over its resolved operand: the one taking the operand's
// type — unary minus (integer, decimal and float keeping the width, a float's sign bit flipping,
// float.md §5; interval, interval.md §5) or the integer complement `~` (functions.md §2.1) — bound through its kernel (builtin-registration.md §7 step 6c
// item 3), from the process-wide reserved tier every registry shares. An unknown-typed operand (an
// untyped $N) matches every one of them and none is best: PostgreSQL's 42725; any other type has no
// operator (42883).
function prefixNode(
  sym: "-" | "~",
  r: { node: RExpr; type: ResolvedType },
): { node: RExpr; type: ResolvedType } {
  const ch = prefixOperatorFor(builtinTier(), sym, r.type);
  if (ch === null) {
    if (r.type.kind === "null") throw ambiguousOperator(sym, false);
    throw noPrefixOperator(sym, r.type);
  }
  return bindReservedOperator(ch, r.node, null);
}

// locateNodeError decides the position of an error leaving node e's resolution
// (spec/design/error-fields.md §10.2). A function call's 42883 / 42725 points at its name; an
// operator's 42883 / 42804 (no operator for these operand types) points at the operator and carries
// PostgreSQL's operator hint (§11.7). AND / OR / NOT name the offending operand instead, at their
// raise site. A string literal's input error points at the literal. An error an operand raised was
// already decided by that operand's own resolution, so the enclosing node never claims it.
function locateNodeError(err: EngineError, e: Expr): EngineError {
  const operatorError =
    err.state === "undefined_function" ||
    err.state === "datatype_mismatch" ||
    err.state === "ambiguous_function";
  let operatorHint: string | undefined;
  let pos: number | undefined;
  switch (e.kind) {
    case "funcCall":
      if (
        err.state === "undefined_function" ||
        err.state === "ambiguous_function" ||
        err.state === "wrong_object_type"
      )
        pos = e.loc;
      break;
    case "binary":
      if (operatorError && e.op !== "and" && e.op !== "or") {
        operatorHint =
          isUnknownLiteral(e.lhs) && isUnknownLiteral(e.rhs)
            ? OPERATOR_AMBIGUOUS
            : OPERATOR_NO_MATCH;
        pos = e.loc;
      }
      break;
    case "unary":
      if (operatorError && (e.op === "neg" || e.op === "generic")) {
        operatorHint = isUnknownLiteral(e.operand) ? OPERATOR_AMBIGUOUS : OPERATOR_NO_MATCH_PREFIX;
        pos = e.loc;
      }
      break;
    case "isDistinct":
    case "nullIf":
    case "like":
    case "regex":
    case "inSubquery":
    case "quantified":
    case "quantifiedSubquery":
      if (operatorError) {
        operatorHint = OPERATOR_NO_MATCH;
        pos = e.loc;
      }
      break;
    case "literal":
      // A string literal adapting to its context (a uuid / bytea / date / json … sibling) is
      // input-converted here, like PostgreSQL's parse-time coercion of an unknown literal.
      if (e.literal.kind === "text") pos = e.loc;
      break;
    // A cast's unknown target type points at the type name; a cast with no conversion for its
    // operand type at the `::` / CAST token (42846, as PostgreSQL; a 42804 of the operand's).
    case "cast":
      if (err.state === "undefined_object") pos = e.typeLoc;
      else if (err.state === "datatype_mismatch" || err.state === "cannot_coerce") pos = e.castLoc;
      break;
    case "typedLiteral":
      if (err.state === "undefined_object") pos = e.typeLoc;
      break;
    // EXTRACT is PostgreSQL's extract(…) function: a source type with none is its lookup failure.
    case "extract":
      if (err.state === "undefined_function") pos = e.loc;
      break;
  }
  // The operator's own type error — not one an operand decided, nor one positioned inside a
  // subquery — is PostgreSQL's "operator does not exist", or "operator is not unique" (§11.7).
  if (operatorHint !== undefined && err.located !== true && err.position === undefined) {
    err.defaultHint(err.state === "ambiguous_function" ? OPERATOR_AMBIGUOUS : operatorHint);
  }
  return err.locate(pos);
}

// isUnknownLiteral reports whether e is an operand PostgreSQL types as `unknown`: a bare string
// literal or NULL. An arithmetic operator over only such operands is PostgreSQL's ambiguous operator
// (42725, ambiguousOperator), and any other operator over them with no implementation carries the
// same hint (spec/design/error-fields.md §11.7).
function isUnknownLiteral(e: Expr): boolean {
  return e.kind === "literal" && (e.literal.kind === "text" || e.literal.kind === "null");
}

// Of<K> is the Expr variant resolveNode's case K narrows to; each large arm resolves in a function of
// its own, so resolveNode's frame — on every level of an expression's recursion — stays small
// (spec/design/cost.md §7.1).
type Of<K extends Expr["kind"]> = Extract<Expr, { kind: K }>;

// resolveFieldAccessExpr resolves `(expr).field` — composite field selection
// (spec/design/composite.md §S4). A whole-row reference's field is the column itself (grammar.md §15).
function resolveFieldAccessExpr(
  scope: Scope,
  e: Of<"fieldAccess">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const r = scope.wholeRowField(e);
  if (r !== null) return resolveColumnRef(scope, ag, r, scope.columnOf(r).name);
  const { node, type } = resolve(scope, e.base, null, ag, params);
  if (e.index !== undefined && type.kind === "composite") {
    return {
      node: { kind: "field", base: node, index: e.index },
      type: type.fields[e.index]!.type,
    };
  }
  return resolveFieldOf(node, type, e.field);
}

function resolveNode(
  scope: Scope,
  e: Expr,
  ctx: ScalarType | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // GROUP BY a general expression (aggregates.md §15): a non-column expression that structurally
  // matches a grouping-expression key resolves to that group's synthetic key slot — so `SELECT a+b
  // … GROUP BY a+b` projects the grouped value, like a grouping column. Columns keep their own path
  // (matched by index); an aggregate operand / FILTER resolves under the Forbidden mode (no
  // groupKeyExprs), so this is correctly inert there (its `a+b` is a per-row value, not the group key).
  if (e.kind !== "column" && e.kind !== "qualifiedColumn") {
    const m = matchGroupExpr(ag, e);
    if (m !== null) return { node: { kind: "column", index: m.slot }, type: m.ty };
  }
  switch (e.kind) {
    case "row":
      return resolveRowExpr(scope, e, ag, params);
    case "array":
      return resolveArrayExpr(scope, e, ctx, ag, params);
    case "column": {
      // Resolve against the scope CHAIN (§26). A Local match obeys the grouping rule; an Outer
      // (correlated) match is a per-outer-row constant exempt from it (resolveColumnRef). A name that
      // is no column but labels a FROM relation is a whole-row reference (grammar.md §15).
      let r: Resolved;
      try {
        r = scope.resolveBareAt(e.name, e.loc);
      } catch (missing) {
        if (!(missing instanceof EngineError) || missing.state !== "undefined_column")
          throw missing;
        const w = scope.resolveWholeRow(e.name);
        if (w === null) throw missing;
        if (w.kind === "record") return resolveWholeRowRecord(scope, ag, e, w.fields, w.presence);
        return resolveColumnRef(scope, ag, w.r, e.name);
      }
      return resolveColumnRef(scope, ag, r, e.name);
    }
    case "qualifiedColumn":
      return resolveQualifiedColumnExpr(scope, e, ag);
    case "fieldAccess":
      return resolveFieldAccessExpr(scope, e, ag, params);
    case "fieldStar":
      // `(expr).*` — whole-row expansion is a projection-list construct only; in a scalar
      // expression position it is unsupported (PG rejects row expansion here — 0A000).
      throw engineError(
        "feature_not_supported",
        "row expansion (.*) is not supported in this context",
      );
    case "qualifiedStar":
      // `t.*` is likewise projection-list only — resolveProjections expands it before ever calling
      // resolve(); reaching here means it appeared in a scalar position (which the parser already
      // rejects as 42601). Defensive parity with the fieldStar arm.
      throw engineError("syntax_error", "t.* is only allowed in a select list");
    case "subscript":
      return resolveSubscriptExpr(scope, e, ag, params);
    case "param":
      return resolveParamExpr(scope, e, ctx, params);
    case "funcCall":
      return resolveFuncCallExpr(scope, e, ag, params);
    case "typedLiteral": {
      // A host type name (`inet '10.0.0.1'`) reads the string by the type's input (host-types.md §3).
      const h = hostTypeNamed(hostRegistryOf(scope), e.typeName);
      // DATE 'today' / DATE 'now' / … — a literal naming the transaction clock is its STABLE clock
      // node (date.md §6).
      const clock = h !== null ? hostClockLiteral(h, e.text, params) : null;
      if (clock !== null) return { node: clock, type: { kind: "host", t: h! } };
      if (h?.inline) {
        // An inline built-in (json, jsonpath) reads it into its inline value under the session
        // (builtin-registration.md §3.6 item 5).
        const iz = sessionZone(scope, h);
        const v = atPosition(e.loc, () => parseTypeInputIn(h, e.text, iz));
        noteSessionZone(params, iz);
        return { node: valueToRExpr(v), type: { kind: "host", t: h } };
      }
      if (h?.readsSession()) {
        // A host type whose input reads the session (host-types.md §5.1): read in it, its consult
        // noted.
        const iz = scope.catalog.inputZone();
        const v = atPosition(e.loc, () => parseTypeInputIn(h, e.text, iz));
        noteSessionZone(params, iz);
        return { node: { kind: "constHost", value: v as HostValue }, type: { kind: "host", t: h } };
      }
      if (h !== null) {
        const v = atPosition(e.loc, () => parseHost(h, e.text));
        return { node: { kind: "constHost", value: v }, type: { kind: "host", t: h } };
      }
      // A domain-typed literal (`posint '5'`), or a composite one whose type has domain-typed fields,
      // is the equal CAST('…' AS type) (domain.md §4).
      const ct = scope.catalog.compositeType(e.typeName);
      if (
        isDomainCastTarget(scope.catalog.typeCatalogSnap(), e.typeName) ||
        (ct !== undefined && ct.fields.some((f) => f.domain != null))
      ) {
        const cast: Expr = {
          kind: "cast",
          inner: { kind: "literal", literal: { kind: "text", text: e.text }, loc: e.loc },
          typeName: e.typeName,
          typeMod: null,
          loc: e.loc,
          castLoc: e.loc,
          typeLoc: e.typeLoc,
        };
        return resolve(scope, cast, ctx, ag, params);
      }
      return resolveTypedLiteralExpr(scope, e, params);
    }
    case "literal":
      return resolveLiteralExpr(scope, e, ctx, params);
    case "scalarSubquery":
    case "arraySubquery":
      return resolveSingleColumnSubquery(scope, e, ag, params);
    case "exists":
      return resolveExistsExpr(scope, e, ag, params);
    case "inSubquery":
      return resolveInSubqueryExpr(scope, e, ag, params);
    case "quantifiedSubquery":
      return resolveQuantifiedSubqueryExpr(scope, e, ag, params);
    case "collate":
      return resolveCollateExpr(scope, e, ctx, ag, params);
    case "extract":
      return resolveExtractExpr(scope, e, ag, params);
    case "cast": {
      if (isDomainCastTarget(scope.catalog.typeCatalogSnap(), e.typeName)) {
        return resolveDomainCast(scope, e, ctx, ag, params);
      }
      // A cast to a composite type with domain-typed fields (or an array of one) runs the fields'
      // domain plan on the converted value (spec/design/domain.md §4).
      const fieldPlan = compositeCastDomainPlan(scope, e.typeName, params);
      const r = resolveCastExpr(scope, e, ag, params);
      if (fieldPlan === null) return r;
      return {
        node: { kind: "domainCoerce", operand: r.node, plan: fieldPlan, label: null },
        type: r.type,
      };
    }
    case "unary":
      return resolveUnaryExpr(scope, e, ctx, ag, params);
    case "isNull": {
      const { node } = resolve(scope, e.operand, null, ag, params);
      const rk = soleKernel(reservedOf(scope), e.negated ? "is_not_null" : "is_null");
      return {
        node: bindOperator(rk, node, null, null, null, null, null),
        type: { kind: "bool" },
      };
    }
    case "isJson":
      return resolveIsJsonExpr(scope, e, ag, params);
    case "isBool":
      return resolveIsBoolExpr(scope, e, ag, params);
    case "jsonCtor":
      return resolveJsonCtorExpr(scope, e, ag, params);
    case "jsonExists":
      return resolveJsonExistsExpr(scope, e, ag, params);
    case "jsonValue":
      return resolveJsonValueExpr(scope, e, ag, params);
    case "jsonQuery":
      return resolveJsonQueryExpr(scope, e, ag, params);
    case "isDistinct":
      return resolveIsDistinctExpr(scope, e, ag, params);
    case "binary":
      // A generic operator (grammar.md §4) has no built-in meaning: only a host operator binds it.
      if (e.op === "generic") {
        return resolveGenericOperator(scope, e.symbol!, e.lhs, e.rhs, ag, params);
      }
      // The built-in resolution directly unless a host operator could bind the symbol or a host
      // operand could convert (extensibility.md §4.2.2), so a deep operator chain spends no extra
      // frame per level (cost.md §7.1).
      return hostBinaryCandidate(scope, e.op) || hostOperandCandidate(scope, e.op)
        ? resolveBinaryWithHosts(scope, e.op, e.lhs, e.rhs, ag, params, e)
        : resolveBuiltinBinary(scope, e.op, e.lhs, e.rhs, ag, params);
    case "quantified":
      return resolveQuantified(scope, e.op, e.all, e.lhs, e.array, ag, params);
    case "in":
      return resolveInExpr(scope, e, ctx, ag, params);
    case "between":
      return resolveBetweenExpr(scope, e, ctx, ag, params);
    // A host operand converts through its implicit cast when the operator takes it as written in no
    // other way (extensibility.md §4.2.2 step 3, host-types.md §5.2); without such a cast the
    // operator resolves directly (no extra frame per level — cost.md §7.1).
    case "like":
      return castsHostToBuiltin(hostRegistryOf(scope))
        ? resolveLikeStep(scope, e, ag, params)
        : resolveLikeExpr(scope, e, ag, params);
    case "regex":
      if (!e.negated && !e.insensitive && !e.similar && hostBinaryCandidate(scope, "tilde")) {
        // An outer type probe can revisit this expression. Rank its operands once
        // per scope so nested probes do not multiply. Rebuild the chosen call
        // each time to collect bindings, costs and parameter types as usual.
        const host = scope.hostTilde?.get(e);
        if (host === true) return resolveGenericOperator(scope, "~", e.lhs, e.rhs, ag, params);
        if (host === undefined) {
          const r = resolveBinaryWithHosts(scope, "tilde", e.lhs, e.rhs, ag, params, e);
          scope.hostTilde ??= new Map();
          scope.hostTilde.set(e, r.node.kind !== "regex");
          return r;
        }
      }
      return castsHostToBuiltin(hostRegistryOf(scope))
        ? resolveRegexStep(scope, e, ag, params)
        : resolveRegexExpr(scope, e, ag, params);
    case "case":
      return resolveCaseExpr(scope, e, ag, params);
    case "coalesce":
      return resolveCoalesceExpr(scope, e, ag, params);
    case "greatestLeast":
      return resolveGreatestLeastExpr(scope, e, ag, params);
    case "nullIf":
      return resolveNullIfExpr(scope, e, ag, params);
  }
}

function resolveNullIfExpr(
  scope: Scope,
  e: Of<"nullIf">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // NULLIF(a, b) (grammar.md §58) is PostgreSQL's `CASE WHEN a = b THEN NULL ELSE a END` with `a`
  // evaluated once. The operands resolve exactly as an `=` pair (an adaptable literal or parameter
  // takes its type from its sibling) and pass the `=` comparability gate. Different host types are
  // reconciled as `=` reconciles them (host-types.md §5.2); `a` cast to `b`'s type is then the
  // result, PostgreSQL's "the first argument of the implied = operator".
  // An integer or decimal beside a float is cast to f64 (the float8 `=`), so NULLIF(i32, f64) is an
  // f64, as in PostgreSQL.
  const p = floatOperands(
    reconcileHostComparison(
      scope,
      resolveOperatorOperands(scope, e.args[0]!, e.args[1]!, ag, params),
      params,
    ),
  );
  comparableOrNoOperator(p.lt, "=", p.rt);
  // A text pair derives the comparison collation like `=` does, so a conflict is 42P21 and an
  // indeterminate implicit pair 42P22. Equality ignores the collation itself.
  if (rtCollatable(p.lt) && rtCollatable(p.rt)) {
    resolveDeriv(
      scope.catalog,
      combineDeriv(deriveCollation(scope, e.args[0]!), deriveCollation(scope, e.args[1]!)),
    );
  }
  // The result is a's type after PostgreSQL's `=` resolution: an unknown (NULL) a takes b's type
  // (text when both are NULL), and an integer a facing a decimal b becomes decimal (there is no
  // int = numeric operator). Every other comparable pair keeps a's type: the integer widths and
  // f32/f64 have cross-type operators.
  let type: ResolvedType = p.lt;
  let coerceDecimal = false;
  if (p.lt.kind === "null") {
    type = p.rt.kind === "null" ? { kind: "text" } : p.rt;
  } else if (p.lt.kind === "int" && p.rt.kind === "decimal") {
    type = { kind: "decimal" };
    coerceDecimal = true;
  }
  const widenFloat = p.lt.kind === "float" && p.rt.kind === "float" && p.lt.ty !== p.rt.ty;
  return {
    node: { kind: "nullIf", args: [p.rl, p.rr], coerceDecimal, widenFloat },
    type,
  };
}

function resolveRowExpr(
  scope: Scope,
  e: Of<"row">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // A ROW(...) constructor (spec/design/composite.md §1): resolve each field with no type
  // context (its natural type), producing an ANONYMOUS composite (name = null, fields named
  // f1, f2, … per PG). Storing it into a named composite column matches structurally
  // (assignability at the store site coerces each field to the target's declared type).
  const nodes: RExpr[] = [];
  const fields: { name: string; type: ResolvedType }[] = [];
  for (let i = 0; i < e.fields.length; i++) {
    const { node, type } = resolve(scope, e.fields[i]!, null, ag, params);
    nodes.push(node);
    fields.push({ name: "f" + (i + 1), type });
  }
  return {
    node: { kind: "row", fields: nodes },
    type: { kind: "composite", name: null, fields },
  };
}

// hostArrayCtor resolves a bare ARRAY[…] constructor beside an operand of host type t: each bare
// string literal element is read by the type's input, every other element resolves as it would
// alone, and the elements unify as in any constructor (array-functions.md §11.5 item 15).
function hostArrayCtor(
  scope: Scope,
  e: Of<"array">,
  t: HostTypeEntry,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  if (e.elements.length === 0) return resolve(scope, e, null, ag, params);
  const nodes: RExpr[] = [];
  const elemTypes: ResolvedType[] = [];
  for (const el of e.elements) {
    if (el.kind === "literal" && el.literal.kind === "text") {
      nodes.push(hostLiteralConst(scope, t, el, params));
      elemTypes.push({ kind: "host", t });
      continue;
    }
    // A bare $N takes a built-in's type, as its scalar context gave it (builtin-registration.md §3.6
    // item 5); a host-registered type's $N stays unknown, as before.
    const { node, type } =
      el.kind === "param" && t.preloaded()
        ? resolveAdopting(scope, el, t, ag, params)
        : resolve(scope, el, null, ag, params);
    nodes.push(node);
    elemTypes.push(type);
  }
  return arrayCtorNode(scope, e.elements, nodes, elemTypes, ag, params);
}

function resolveArrayExpr(
  scope: Scope,
  e: Of<"array">,
  ctx: ScalarType | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // An ARRAY[...] constructor (spec/design/array.md §1): resolve each element (natural type),
  // unify to a common element type, build an array node. A bare empty ARRAY[] has no element
  // type to infer — use '{}'::T[] instead (the cast supplies it).
  if (e.elements.length === 0) {
    throw typeError("cannot determine the element type of an empty ARRAY[]; write '{}'::T[]");
  }
  // An element-type hint (ctx) flows down to the elements so an array literal adapts its untyped
  // integer/decimal literals exactly as a scalar literal does — e.g. resolving ARRAY[7,8] with an
  // i32 context yields i32[], not the default i64[] (the polymorphic array functions pass the
  // bound element type here, array-functions.md §2). Almost every other caller passes null, so the
  // default 1-D unification is unchanged.
  const nodes: RExpr[] = [];
  const elemTypes: ResolvedType[] = [];
  for (const el of e.elements) {
    const { node, type } = resolve(scope, el, ctx, ag, params);
    nodes.push(node);
    elemTypes.push(type);
  }
  return arrayCtorNode(scope, e.elements, nodes, elemTypes, ag, params);
}

function resolveQualifiedColumnExpr(
  scope: Scope,
  e: Of<"qualifiedColumn">,
  ag: AggCtx,
): { node: RExpr; type: ResolvedType } {
  // A bare `rel.col` resolves STRICTLY against the FROM relations — `qualifier` MUST name a
  // relation (else 42P01), matching PostgreSQL. Composite field access on a column is the
  // PARENS-REQUIRED `(col).field` form (spec/design/composite.md §1/§S4), a fieldAccess node,
  // never this bare qualified-column path (PG raises 42P01 for the unparenthesized `col.field` /
  // `t.col.field` spellings).
  return resolveColumnRef(scope, ag, scope.resolveQualifiedAt(e.qualifier, e.name, e.loc), e.name);
}

function resolveSubscriptExpr(
  scope: Scope,
  e: Of<"subscript">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // `base[..][..]` — array subscript (spec/design/array.md §6). The base must be an array (else
  // 42804). Each subscript bound is an integer (a literal adapts; a non-integer is 42804). If any
  // spec is a slice the result is the array type (a sub-array); otherwise the element type. OOB /
  // NULL → NULL is an evaluation-time rule, not a resolve error.
  const base = resolve(scope, e.base, null, ag, params);
  if (base.type.kind !== "array") {
    throw typeError(`cannot subscript a value of type ${rtName(base.type)}, which is not an array`);
  }
  const resolveBound = (b: Expr): RExpr => {
    // PostgreSQL coerces a subscript to int4 by assignment: an integer constant beyond it is 22003.
    const r = narrowAssignedConst(resolve(scope, b, "i32", ag, params), "i32", b);
    if (r.type.kind !== "int" && r.type.kind !== "null") {
      throw typeError(`array subscript must be an integer, not ${rtName(r.type)}`);
    }
    return r.node;
  };
  let isSlice = false;
  const rsubs: RSubscript[] = e.subscripts.map((s) => {
    if (s.isSlice) {
      isSlice = true;
      return {
        isSlice: true,
        lower: s.lower === null ? null : resolveBound(s.lower),
        upper: s.upper === null ? null : resolveBound(s.upper),
      };
    }
    return { isSlice: false, index: resolveBound(s.index) };
  });
  // A slice yields a sub-array (the array type); all-index access yields an element.
  const type = isSlice ? base.type : base.type.elem;
  return {
    node: {
      kind: "subscript",
      base: base.node,
      subscripts: rsubs,
      isSlice,
    },
    type,
  };
}

function resolveParamExpr(
  scope: Scope,
  e: Of<"param">,
  ctx: ScalarType | null,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // A bind parameter is an adaptable operand (like an integer/string literal): it takes its
  // type from ctx — the sibling operand, target column, or CAST target. Record the inferred
  // type (null = no context here; finalize 42P18s a parameter that never gets one).
  const type: ResolvedType = ctx !== null ? resolvedTypeOf(ctx) : { kind: "null" };
  return resolveParamNode(scope, e, ctx === null ? null : scalarColType(ctx), type, params);
}

// resolvedOfParamType is the resolved form of a parameter type (a scalar, an enum, or an array,
// range, or named composite).
export function resolvedOfParamType(ct: ColType): ResolvedType {
  switch (ct.kind) {
    case "scalar":
      if (ct.host !== undefined) return { kind: "host", t: ct.host };
      return resolvedTypeOf(ct.scalar);
    case "enum":
      return { kind: "enum", t: ct.t };
    case "array":
      return { kind: "array", elem: resolvedOfParamType(ct.elem) };
    case "range":
      return { kind: "range", elem: resolvedOfParamType(ct.elem) };
    case "composite":
      return {
        kind: "composite",
        name: ct.name,
        fields: ct.fields.map((f) => ({ name: f.name, type: resolvedOfParamType(f.type) })),
      };
  }
}

// resolveArg resolves a function argument whose slot offers hint (functions.md §9.1). A bare $N that
// an earlier occurrence in resolution order already typed is typed: it keeps that type, and the hint
// does not apply. Anything else resolves as resolve(scope, e, hint, …), so an untyped $N adopts the
// hint, or stays unknown-typed without one.
export function resolveArg(
  scope: Scope,
  e: Expr,
  hint: ScalarType | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  if (e.kind === "param") {
    const ct = params.types[e.index - 1];
    if (ct !== undefined && ct !== null) {
      try {
        return resolveParamNode(scope, e, ct, resolvedOfParamType(ct), params);
      } catch (err) {
        if (err instanceof EngineError) throw locateNodeError(err, e);
        throw err;
      }
    }
  }
  return resolve(scope, e, hint, ag, params);
}

// inlineDatetimeElem reports whether e is an inline built-in of an integer class or the interval class
// (date, time, interval): the element types whose scalar element casts survive their scalar member's
// retirement.
function inlineDatetimeElem(e: HostTypeEntry): boolean {
  if (!e.inline || !e.preloaded()) return false;
  return e.isInt || e.cls === "interval";
}

// resolveArgAdopting is resolveArg with t as the slot's type: a scalar's is resolveArg's hint; for a
// type with no scalar member (date, builtin-registration.md §3.6 item 5) a bare $N an earlier
// occurrence typed keeps its type, and any other operand resolves under t (reResolveUnder: a bare
// string literal read by its input, a bare $N typed as t).
export function resolveArgAdopting(
  scope: Scope,
  e: Expr,
  t: ResolvedType,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const st = elemScalarHint(t);
  if (st !== null) return resolveArg(scope, e, st, ag, params);
  if (e.kind === "param") {
    const ct = params.types[e.index - 1];
    if (ct !== undefined && ct !== null) return resolveArg(scope, e, null, ag, params);
  }
  return reResolveUnder(scope, e, t, null, ag, params);
}

// adoptUnknownArg types an unknown-typed function argument as ct (functions.md §9.1): a bare $N
// records the type (and its node is returned); a bare NULL keeps node, now the NULL of that type.
export function adoptUnknownArg(
  scope: Scope,
  e: Expr,
  ct: ColType,
  node: RExpr,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const type = resolvedOfParamType(ct);
  if (e.kind !== "param") return { node, type };
  try {
    return resolveParamNode(scope, e, ct, type, params);
  } catch (err) {
    if (err instanceof EngineError) throw locateNodeError(err, e);
    throw err;
  }
}

function resolveFuncCallExpr(
  scope: Scope,
  e: Of<"funcCall">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // A scalar overload's call notation cannot apply to the aggregate. Check before OVER
  // and WITHIN GROUP take their own resolution paths (D10).
  const reg = hostRegistryOf(scope);
  if (
    (e.variadic || e.argNames.length > 0) &&
    reg !== null &&
    reg.hasMixedKinds(e.name) &&
    reg.isHostAggregateCall(e)
  ) {
    rejectNamed(e.name, e.argNames);
    if (e.variadic) throw noFuncOverload(e.name);
  }
  // A hypothetical-set aggregate (rank/dense_rank/percent_rank/cume_dist — aggregates.md §19) is
  // one of these window-function names used WITH a WITHIN GROUP clause; that clause routes it here
  // instead of the window path. OVER + WITHIN GROUP together is 0A000.
  if (isHypotheticalSetName(e.name) && e.withinGroup !== undefined && e.withinGroup !== null) {
    if (
      (e.over !== undefined && e.over !== null) ||
      (e.overName !== undefined && e.overName !== null)
    ) {
      throw engineError(
        "feature_not_supported",
        `OVER is not supported for hypothetical-set aggregate ${e.name}`,
      );
    }
    return resolveHypotheticalSetAggregate(scope, e, ag, params);
  }
  // An ordered-set aggregate (mode/percentile_cont/percentile_disc — aggregates.md §13) carries
  // WITHIN GROUP and is resolved by its own path. OVER on one is 0A000 (PG itself does not support
  // an ordered-set aggregate as a window function); WITHOUT a WITHIN GROUP it is 42883 (PG:
  // "function mode() does not exist").
  if (isOrderedSetAggregateName(e.name)) {
    if (
      (e.over !== undefined && e.over !== null) ||
      (e.overName !== undefined && e.overName !== null)
    ) {
      throw engineError(
        "feature_not_supported",
        `OVER is not supported for ordered-set aggregate ${e.name}`,
      );
    }
    if (e.withinGroup === undefined || e.withinGroup === null) {
      throw noAggOverload(e.name);
    }
    try {
      return resolveOrderedSetAggregate(scope, e, ag, params);
    } catch (err) {
      if (
        isUndefinedFunction(err) &&
        hostRegistryOf(scope)?.isOrderedSetAggregate(e.name) === true
      ) {
        // No built-in overload: the host ordered-set aggregates of the built-in name.
        return resolveHostOrderedSet(scope, e, ag, params);
      }
      throw err;
    }
  }
  // A host ordered-set aggregate's name, or WITHIN GROUP on a host aggregate's name
  // (extensibility.md §4.2.11): PostgreSQL's ordered-set call rules, OVER and a missing WITHIN
  // GROUP included.
  if (
    reg?.isOrderedSetAggregate(e.name) ||
    (e.withinGroup !== undefined &&
      e.withinGroup !== null &&
      (isAggregateName(reservedOf(scope), e.name) || reg?.isHostAggregateCall(e)))
  ) {
    return resolveHostOrderedSet(scope, e, ag, params);
  }
  // A matching scalar overload on the combined list rejects WITHIN GROUP (aggregates.md §5).
  if (e.withinGroup !== undefined && e.withinGroup !== null) {
    const args = [...e.args, ...e.withinGroup.map(aggSortKeyExpr)];
    resolveFuncCall(
      scope,
      { name: e.name, args, argNames: [], star: false, distinct: false, variadic: false },
      { collecting: false, groupKeys: [], specs: [] },
      params,
    );
    throw engineError(
      "wrong_object_type",
      `WITHIN GROUP specified, but ${e.name} is not an aggregate function`,
    );
  }
  // An `OVER name` the desugar pass did not reach (window.md §5.3) sits where a window function
  // cannot run (WHERE, HAVING, GROUP BY, a JOIN ON, …) — 42P20, PostgreSQL's context check, which
  // precedes its name lookup; in a window context it names no WINDOW-clause entry — 42704.
  if (e.overName !== undefined && e.overName !== null) {
    if (ag.window !== undefined) {
      throw engineError("undefined_object", `window "${e.overName}" does not exist`);
    }
    throw engineError("windowing_error", "window functions are not allowed here");
  }
  // A trailing OVER makes this a window-function call (spec/design/window.md §5.1).
  if (e.over !== undefined && e.over !== null) {
    // GROUPING is not a window function — GROUPING(a) OVER () is a syntax error in PostgreSQL
    // (42601); match it rather than treating GROUPING as an unknown window function.
    if (e.name === "grouping") {
      throw engineError("syntax_error", "OVER is not supported for GROUPING");
    }
    // DISTINCT is not implemented for window functions (PG 0A000 — aggregates.md §5): a window
    // aggregate folds over a frame, where per-frame de-duplication is undefined.
    if (e.distinct) {
      throw engineError(
        "feature_not_supported",
        "DISTINCT is not implemented for window functions",
      );
    }
    // Nor is an in-aggregate ORDER BY (PG 0A000 — aggregates.md §22): the window frame, not an
    // input sort, orders a window aggregate's fold.
    if (e.aggOrder !== undefined && e.aggOrder !== null) {
      throw engineError(
        "feature_not_supported",
        "aggregate ORDER BY is not implemented for window functions",
      );
    }
    // FILTER over a window function (aggregates.md §20). A window AGGREGATE folds only the frame
    // rows for which the filter is TRUE; a pure (non-aggregate) window function with FILTER is
    // PG's own 0A000 ("FILTER is not implemented for non-aggregate window functions"). The filter
    // is threaded into the WindowSpec and applied in the window stage.
    if (e.filter !== undefined && e.filter !== null && !isAggregateCall(e, reg)) {
      throw engineError(
        "feature_not_supported",
        "FILTER is not implemented for non-aggregate window functions",
      );
    }
    return resolveWindowCall(
      scope,
      {
        name: e.name,
        args: e.args,
        star: e.star,
        over: e.over,
        filter: e.filter,
        argNames: e.argNames,
        variadic: e.variadic,
      },
      ag,
      params,
    );
  }
  // Lookup precedes the missing OVER check (window.md §7).
  if (reg?.hasWindowFunction(e.name)) throw windowRequiresOver(e.name);
  const row = reservedOf(scope).windowRows(e.name)[0];
  if (row !== undefined) {
    if (
      !isHypotheticalSetName(e.name) &&
      findWindowKernel(reservedOf(scope), row, e.args.length) === undefined
    )
      throw noFuncOverload(e.name);
    throw windowRequiresOver(e.name);
  }
  const r = resolveFuncCall(scope, e, ag, params);
  // A host call's input collation (HostContext.collation), from its arguments as written.
  noteHostInputCollation(scope, r.node, e.args);
  return r;
}

function resolveTypedLiteralExpr(
  scope: Scope,
  e: Of<"typedLiteral">,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // A typed string literal `type '...'` (spec/design/grammar.md §36) — PostgreSQL's
  // `type 'string'`, equal to CAST('string' AS type) over a string-literal operand. Resolve the
  // type by name (unknown → 42704) and coerce the string to it at resolve, context-free. No
  // typmod rides on the literal (the parser's one-token lookahead admits none).
  // A composite type name (`addr '(Main,90210)'`) coerces the string via record_in
  // (spec/design/composite.md §8) — the same primitive as `'(…)'::addr`.
  const ct = scope.catalog.compositeType(e.typeName);
  if (ct !== undefined) scope.catalog.traceType(ct.name);
  if (ct !== undefined)
    return atPosition(e.loc, () =>
      foldInSessionZone(scope, params, (iz) =>
        coerceStringToComposite(e.text, ct, scope.catalog, iz),
      ),
    );
  // An enum type name (`mood 'ok'`) reads the string by enum_in (enum.md §2).
  const et = scope.catalog.enumType(e.typeName);
  if (et !== undefined) {
    scope.catalog.traceType(et.name);
    return {
      node: { kind: "constEnum", value: atPosition(e.loc, () => et.parse(e.text)) },
      type: { kind: "enum", t: et },
    };
  }
  // A range type name (`i32range '[1,5)'`, `int4range '…'`) coerces the string via range_in
  // against the element type (spec/design/ranges.md §5) — the same primitive as the cast.
  const rdesc = rangeByName(e.typeName);
  if (rdesc !== undefined)
    return atPosition(e.loc, () =>
      foldInSessionZone(scope, params, (iz) => coerceStringToRangeExpr(e.text, rdesc, iz)),
    );
  const [target] = resolveTypeAndTypmod(e.typeName, null);
  return atPosition(e.loc, () =>
    foldInSessionZone(scope, params, (iz) =>
      coerceStringLiteral(e.text, target, null, null, null, iz),
    ),
  );
}

function resolveLiteralExpr(
  scope: Scope,
  e: Of<"literal">,
  ctx: ScalarType | null,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  switch (e.literal.kind) {
    case "null":
      return { node: { kind: "constNull" }, type: { kind: "null" } };
    case "bool":
      return {
        node: { kind: "constBool", value: e.literal.value },
        type: { kind: "bool" },
      };
    case "text": {
      // A string literal is text by default (collation C). A TIMESTAMPTZ context parses the
      // datetime (22007/22008 — spec/design/timestamp.md). Any other context keeps it text; a type
      // with no scalar member beside it (uuid, bytea, date, timestamp: builtin-registration.md §3.6
      // item 5) adopts it on the host path, by the type's input.
      if (ctx !== null && isInterval(ctx)) {
        // A string adapts to an INTERVAL context (PostgreSQL's interval input,
        // 22007/22008 — spec/design/interval.md), like timestamp adaptation.
        return {
          node: {
            kind: "constInterval",
            value: parseInterval(e.literal.text),
          },
          type: INTERVAL_RT,
        };
      }
      // A string literal adapts to a bpchar context (a bpchar sibling — bpchar.md §5): the unbounded
      // bpchar of the string, as PostgreSQL's unknown literal becomes bpchar.
      if (ctx === "bpchar") {
        return { node: { kind: "constBpchar", value: e.literal.text }, type: { kind: "bpchar" } };
      }
      return {
        node: { kind: "constText", value: e.literal.text },
        type: { kind: "text" },
      };
    }
    case "decimal":
      // A decimal literal adapts to a FLOAT context (float.md §4): decimal → float at resolve
      // (the nearest binary value at the context's width, rounding only once). The
      // exact-decimal string already round-trips IEEE conversion via Number(...). Otherwise it
      // is decimal — cap-checked here (an over-long coefficient/scale traps 22003 at resolve).
      if (ctx !== null && isFloat(ctx)) {
        return floatFromDecimalLiteral(e.literal.dec, ctx);
      }
      return {
        node: { kind: "constDecimal", value: e.literal.dec.checkCap() },
        type: { kind: "decimal" },
      };
    default: {
      // An integer literal is PostgreSQL-typed (types.md §6): i32 when it fits, else i64. It takes
      // a WIDER integer context (PostgreSQL's implicit int4 → int8 cast of a constant, folded), or
      // a FLOAT context (int → float at resolve; float.md §4), never a narrower integer one: an
      // assignment or cast narrows it at its own site (narrowAssignedConst).
      if (ctx !== null && isFloat(ctx)) {
        const n = ctx === "f32" ? float32FromText(e.literal.int.toString()) : Number(e.literal.int);
        return {
          node: { kind: "constFloat", ty: ctx, value: n },
          type: { kind: "float", ty: ctx },
        };
      }
      let ty = integerLiteralType(e.literal.int);
      if (ctx !== null && isInteger(ctx) && rank(ctx) > rank(ty)) ty = ctx;
      if (!inRange(ty, e.literal.int)) throw overflow(ty);
      return {
        node: { kind: "constInt", value: e.literal.int, ty },
        type: { kind: "int", ty },
      };
    }
  }
}

function resolveSingleColumnSubquery(
  scope: Scope,
  e: Of<"scalarSubquery" | "arraySubquery">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // A subquery in expression position (§26): PLANNED ONCE against the scope chain here, so its
  // column-count / type errors fire even over an empty outer. planSubquery rejects a non-SELECT
  // context and a $N inside (both 0A000). The fold pass folds an uncorrelated one to a constant;
  // a correlated one is re-executed per outer row by the evaluator.
  const plan = planSubquery(scope, e.query, ag, params);
  if (plan.columnTypes.length !== 1) {
    throw engineError("syntax_error", "subquery must return only one column");
  }
  const array = e.kind === "arraySubquery";
  let type = plan.columnTypes[0]!;
  // ARRAY stacks array inputs and resolves an untyped NULL as text (array.md §1).
  if (array && type.kind !== "array")
    type = { kind: "array", elem: type.kind === "null" ? { kind: "text" } : type };
  noteSubqueryDeriv(
    scope,
    e.query,
    queryPlanColumnDerivs(plan)[0]!,
    queryPlanColumnDecls(plan)[0]!,
  );
  return {
    node: {
      kind: "subquery",
      plan,
      attemptSafe: params.lastSubqueryAttemptSafe,
      subKind: array ? "array" : "scalar",
      lhs: null,
      negated: false,
      rowValued: false,
    },
    type,
  };
}

function resolveExistsExpr(
  scope: Scope,
  e: Of<"exists">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // EXISTS ignores the select list entirely; the result is boolean, never NULL. A NOT EXISTS
  // parses as the unary NOT wrapping this, so negated here is always false.
  const plan = planSubquery(scope, e.query, ag, params);
  return {
    node: {
      kind: "subquery",
      plan,
      attemptSafe: params.lastSubqueryAttemptSafe,
      subKind: "exists",
      lhs: null,
      negated: false,
      rowValued: false,
    },
    type: { kind: "bool" },
  };
}

function resolveInSubqueryExpr(
  scope: Scope,
  e: Of<"inSubquery">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // The LHS is an OUTER expression (resolved in the current scope / agg context); the subquery
  // yields the single membership column. The test is `lhs = element`, so the pair must be
  // comparable (42804), exactly like a literal IN. A row-constructor LHS makes it ROW-VALUED: N
  // body columns, each row one anonymous composite element.
  const r = resolve(scope, e.lhs, null, ag, params);
  const {
    plan,
    elem: bodyElem,
    rowValued,
  } = planMembershipSubquery(scope, e.lhs, e.query, ag, params);
  const attemptSafe = params.lastSubqueryAttemptSafe;
  // Different host types are reconciled by an implicit cast, as for `=` (host-types.md §5.2).
  const {
    rl: lhs,
    lt,
    elem,
    elemFn,
  } = rowValued
    ? { rl: r.node, lt: r.type, elem: bodyElem, elemFn: -1 }
    : reconcileHostMembership(scope, r.node, r.type, bodyElem, params);
  const fm = floatMembershipOperands(lhs, lt, elem);
  comparableOrNoOperator(fm.lt, "=", fm.elem);
  // = ignores the collation at eval (byte identity, collation.md §7), but a conflict between
  // the operand and the body column is still 42P22 (PostgreSQL's texteq demands one).
  membershipCollation(scope, e.lhs, fm.lt, fm.elem, rowValued, plan);
  const points = subqueryPoints(fm.lt, fm.elem, rowValued);
  const node: RExpr = {
    kind: "subquery",
    plan,
    attemptSafe,
    subKind: "in",
    lhs: fm.rl,
    negated: e.negated,
    rowValued,
    ...(points !== null ? { points } : {}),
    ...(fm.elemConv !== null ? { elemConv: fm.elemConv } : {}),
  };
  setMembershipElemCast(node, elemFn);
  return { node, type: { kind: "bool" } };
}

function resolveQuantifiedSubqueryExpr(
  scope: Scope,
  e: Of<"quantifiedSubquery">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // The subquery spelling of the quantifier (array-functions.md §11.6) — the IN-subquery
  // pattern with the comparison + 3VL fold. Resolve the outer lhs, plan the body, require ONE
  // column (42601), and require comparability — reporting operator-not-found (42883) the way the
  // array quantifier does (§11.3), not the plain 42804. No 21000 cardinality limit.
  const r = resolve(scope, e.lhs, null, ag, params);
  const {
    plan,
    elem: bodyElem,
    rowValued,
  } = planMembershipSubquery(scope, e.lhs, e.query, ag, params);
  const attemptSafe = params.lastSubqueryAttemptSafe;
  // Different host types are reconciled by an implicit cast, as for `=` (host-types.md §5.2).
  const {
    rl: lhs,
    lt,
    elem,
    elemFn,
  } = rowValued
    ? { rl: r.node, lt: r.type, elem: bodyElem, elemFn: -1 }
    : reconcileHostMembership(scope, r.node, r.type, bodyElem, params);
  const fm = floatMembershipOperands(lhs, lt, elem);
  try {
    classifyComparable(fm.lt, fm.elem);
  } catch {
    throw engineError(
      "undefined_function",
      `operator does not exist: ${rtName(fm.lt)} ${binaryOpSymbol(e.op)} ${rtName(fm.elem)}`,
    );
  }
  const collation = membershipCollation(scope, e.lhs, fm.lt, fm.elem, rowValued, plan);
  const points = subqueryPoints(fm.lt, fm.elem, rowValued);
  const node: RExpr = {
    kind: "subquery",
    plan,
    attemptSafe,
    subKind: "quantified",
    lhs: fm.rl,
    ...(fm.elemConv !== null ? { elemConv: fm.elemConv } : {}),
    negated: false,
    rowValued,
    op: e.op,
    all: e.all,
    collation,
    ...(points !== null ? { points } : {}),
  };
  setMembershipElemCast(node, elemFn);
  return { node, type: { kind: "bool" } };
}

// floatArrayOperands is floatOperands for `x op ANY/ALL (array)` (builtin-registration.md §8 item
// 19): an integer or decimal x beside a float element is cast to f64; a float x beside an integer or
// decimal element converts the array to f64[] (PostgreSQL's array coercion to the float8 operator's
// right type), each element by the implicit cast, charged nothing as a unifying array cast.
function floatArrayOperands(p: { rl: RExpr; lt: ResolvedType; ra: RExpr; at: ResolvedType }): {
  rl: RExpr;
  lt: ResolvedType;
  ra: RExpr;
  at: ResolvedType;
} {
  if (p.at.kind !== "array") return p;
  const elem = p.at.elem;
  const f64: ResolvedType = { kind: "float", ty: "f64" };
  if (isIntOrDecimalKind(p.lt) && elem.kind === "float") {
    return { rl: castToFloat(p.rl, p.lt, "f64"), lt: f64, ra: p.ra, at: p.at };
  }
  if (p.lt.kind === "float" && isIntOrDecimalKind(elem)) {
    return {
      rl: p.rl,
      lt: p.lt,
      ra: builtinArrayConvert(p.ra, elem, f64),
      at: { kind: "array", elem: f64 },
    };
  }
  return p;
}

// floatMembershipOperands is floatOperands for a membership subquery whose body column is elem: an
// integer or decimal left operand beside a float column is cast to f64; beside an integer or decimal
// column, a float left operand compares with each value the body produces converted to f64 (the
// returned elemConv, inside the node, charged nothing — as the f32 / f64 widening there). A row left
// operand and a row-valued body pair their fields so (rowFloatConvs).
function floatMembershipOperands(
  rl: RExpr,
  lt: ResolvedType,
  elem: ResolvedType,
): { rl: RExpr; lt: ResolvedType; elem: ResolvedType; elemConv: FloatConv | null } {
  const f64: ResolvedType = { kind: "float", ty: "f64" };
  if (isIntOrDecimalKind(lt) && elem.kind === "float") {
    return { rl: castToFloat(rl, lt, "f64"), lt: f64, elem, elemConv: null };
  }
  if (lt.kind === "float" && isIntOrDecimalKind(elem))
    return { rl, lt, elem: f64, elemConv: { toF64: true } };
  if (lt.kind === "composite" && elem.kind === "composite") {
    const c = rowFloatConvs(lt, elem);
    return { rl: withFloatConv(rl, c.lc), lt: c.lt, elem: c.rt, elemConv: c.rc };
  }
  return { rl, lt, elem, elemConv: null };
}

// setMembershipElemCast records on a membership subquery node the host cast function (elemFn ≥ 0)
// converting each value its body produces to the left operand's type (reconcileHostMembership).
function setMembershipElemCast(node: RExpr, elemFn: number): void {
  if (elemFn < 0 || node.kind !== "subquery") return;
  // The conversion runs host code when the body runs, so a discarded lane attempt cannot simply
  // forget the run (cost.md §6.1).
  node.hostFn = elemFn;
  node.attemptSafe = false;
}

// sameHostType reports whether a and b are the same host type (host-types.md §3): a comparison of
// them compares bodies, so a value of one is a key point of the other.
function sameHostType(a: ResolvedType, b: ResolvedType): boolean {
  return a.kind === "host" && b.kind === "host" && a.t.name === b.t.name;
}

// subqueryPoints is a membership subquery's point cell (cost.md §3 "OR / IN-list"): present when
// its single column's values are points of the scalar left operand's type, exactly or after an
// integer/decimal conversion, as for the array form. A row-valued subquery has none.
function subqueryPoints(
  lt: ResolvedType,
  elem: ResolvedType,
  rowValued: boolean,
): FoldedPoints | null {
  if (rowValued) return null;
  if (sameHostType(lt, elem)) return { values: null, elemExact: true, elemPromoted: false };
  const lc = ctxOf(lt);
  const ec = ctxOf(elem);
  if (lc === null || ec === null) return null;
  const elemExact = lc === ec;
  const elemPromoted = !elemExact && pointPromotable(lc, ec);
  return elemExact || elemPromoted ? { values: null, elemExact, elemPromoted } : null;
}

function resolveCollateExpr(
  scope: Scope,
  e: Of<"collate">,
  ctx: ScalarType | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // `expr COLLATE "name"` (spec/design/collation.md §1) — a postfix collation operator. Resolve
  // the inner expression, require a collatable (text / text[]) type (42804, PG-matching), and validate the
  // named collation exists ("C" or loaded, else 42704). A runtime PASSTHROUGH: a collation only
  // changes the ORDERING comparisons / ORDER BY, derived from the AST at those sites
  // (explicitCollation / OrderKey.collation), so resolving returns the inner node + type
  // unchanged. The hint flows through (COLLATE never changes the type).
  return collateNode(scope, e.collation, resolve(scope, e.inner, ctx, ag, params));
}

function resolveExtractExpr(
  scope: Scope,
  e: Of<"extract">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // EXTRACT(field FROM source) (timezones.md §9.2, grammar.md §50). The field is SYNTACTIC and
  // validated at RESOLVE (not per row): an unsupported field for the source type is 0A000, an
  // unrecognized field is 22023 — surfaced by probing the kernel with a zero value of the source's
  // family. The source must be a datetime type (else 42883); the result is numeric.
  const src = resolve(scope, e.source, null, ag, params);
  // A NULL source has no resolvable family; the value propagates to NULL at eval (the field is
  // not validated — a documented narrow edge vs. PG).
  if (src.type.kind !== "null") {
    let probe: ExtractSrc;
    switch (
      rtIsTime(src.type)
        ? "time"
        : rtIsInterval(src.type)
          ? "interval"
          : rtIsDate(src.type)
            ? "date"
            : rtIsTimestamp(src.type)
              ? "timestamp"
              : rtIsTimestamptz(src.type)
                ? "timestamptz"
                : src.type.kind
    ) {
      case "timestamp":
        probe = { kind: "ts", micros: 0n };
        break;
      case "timestamptz":
        probe = { kind: "tstz", instant: 0n, local: 0n, offsetSecs: 0n };
        break;
      case "date":
        probe = { kind: "date", days: 0n };
        break;
      case "time":
        probe = { kind: "time", micros: 0n };
        break;
      case "interval":
        probe = { kind: "interval", iv: { months: 0, days: 0, micros: 0n } };
        break;
      default:
        throw engineError(
          "undefined_function",
          `function extract(text, ${rtName(src.type)}) does not exist`,
        ).hinted(FUNCTION_NO_MATCH);
    }
    extractField(e.field, probe); // validate field-for-type (0A000 / 22023); value discarded
  }
  params.nonimmutable ||= rtIsTimestamptz(src.type) && e.field.toLowerCase() !== "epoch";
  return {
    node: { kind: "extract", field: e.field, value: src.node },
    type: { kind: "decimal" },
  };
}

// castMissingError is the refusal of an explicit cast whose source has no cast to its target (named
// to): 42846 cannot_coerce "cannot cast type S to T", as PostgreSQL's coerce_type
// (builtin-registration.md §7 step 6c item 6, 6a; types.md §5). A cast PostgreSQL has that jed has
// not built (pgCastUnbuilt) is 0A000 instead.
export function castMissingError(from: ResolvedType, to: string): EngineError {
  const src = rtName(from);
  if (pgCastUnbuilt(src, to)) {
    return engineError("feature_not_supported", `casting ${src} to ${to} is not supported yet`);
  }
  return engineError("cannot_coerce", `cannot cast type ${src} to ${to}`);
}

// intLiteralBeyondInt32 reports whether e is an integer literal outside i32's range, which keeps its
// own type (i64) where an i32 context would trap it (types.md §6).
function intLiteralBeyondInt32(e: Expr): boolean {
  return (
    e.kind === "literal" &&
    e.literal.kind === "int" &&
    (e.literal.int < -2147483648n || e.literal.int > 2147483647n)
  );
}

// pgCastUnbuilt reports whether PostgreSQL has an explicit cast from the type named src to the type
// named to that jed has not built, so its refusal is a deferral, not a missing cast: the I/O casts
// from and to a string type, PostgreSQL 18's bytea ⇄ integer casts, and jsonb's casts to boolean and
// the numeric types — one array level down too, as PostgreSQL casts an array element-wise.
function pgCastUnbuilt(src: string, to: string): boolean {
  if (src.endsWith("[]") && to.endsWith("[]")) {
    src = src.slice(0, -2);
    to = to.slice(0, -2);
  }
  if (src === "text" || src === "bpchar" || to === "text" || to === "bpchar") return true;
  if (src === "bytea") return to === "i16" || to === "i32" || to === "i64";
  if (to === "bytea") return src === "i16" || src === "i32" || src === "i64";
  if (src === "jsonb") {
    switch (to) {
      case "boolean":
      case "decimal":
      case "i16":
      case "i32":
      case "i64":
      case "f32":
      case "f64":
        return true;
    }
  }
  return false;
}

// resolveDomainCast resolves a cast to a domain (spec/design/domain.md §4): the cast to its erased
// base, wrapped in the domain's check plan. A domain cast is immutable when its checks are.
function resolveDomainCast(
  scope: Scope,
  e: Of<"cast">,
  ctx: ScalarType | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const er = eraseDecl(scope.catalog.typeCatalogSnap(), e.typeName, e.typeMod)!;
  scope.catalog.traceType(er.domain.name);
  const baseCast: Expr = { ...e, typeName: er.typeName, typeMod: er.typeMod };
  const { node, type } = resolve(scope, baseCast, ctx, ag, params);
  const plan = scope.catalog.domainPlan({ kind: "scalar", scalar: "i32" }, er.domain, params)!;
  return {
    node: { kind: "domainCoerce", operand: node, plan, label: domainUseText(er.domain) },
    type,
  };
}

// compositeCastDomainPlan is the domain plan a cast to a composite type with domain-typed fields —
// or an array of one — runs on the converted value (spec/design/domain.md §4), or null.
function compositeCastDomainPlan(
  scope: Scope,
  typeName: string,
  params: ParamTypes,
): DomainPlan | null {
  const array = typeName.endsWith("[]");
  const base = array ? typeName.slice(0, -2) : typeName;
  if (builtinTypeNamed(base) !== undefined || scope.catalog.compositeType(base) === undefined) {
    return null;
  }
  const ty: Type = { kind: "composite", name: base };
  return scope.catalog.domainPlan(array ? { kind: "array", elem: ty } : ty, null, params);
}

function resolveCastExpr(
  scope: Scope,
  e: Of<"cast">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // `ARRAY[]::T[]` is the empty array (spec/design/array.md §1): the cast gives the constructor the
  // element type it cannot infer, as it does the literal `'{}'`.
  if (e.typeName.endsWith("[]") && e.inner.kind === "array" && e.inner.elements.length === 0) {
    const inner: Expr = {
      kind: "literal",
      literal: { kind: "text", text: "{}" },
      loc: exprLocation(e.inner),
    };
    e = { ...e, inner };
  }
  const host = resolveHostCast(scope, e, ag, params);
  if (host !== null) return host;
  // An array cast target `…::T[]` (spec/design/array.md §7). v1 supports only the string-literal
  // form `'{…}'::T[]` and a bare NULL; every other array cast (runtime text→array, array→text,
  // element-wise array→array) is a documented 0A000 narrowing.
  if (e.typeName.endsWith("[]")) {
    const base = e.typeName.slice(0, -2);
    // A host element written with a typmod (`…::bounded(2)[]`, host-types.md §2.5): the cast to the
    // unmodified array, then typmod_apply on every element under the explicit rule — unless the
    // operand already has that element typmod.
    const hostElem = hostTypeNamed(hostRegistryOf(scope), base);
    if (e.typeMod !== null && hostElem !== null && !hostElem.preloaded() && hostElem.hasTypmod()) {
      const htm = hostTypmodIn(hostElem, e.typeMod);
      const inner = e.inner;
      if (
        hostElem.hasTypmodInput() &&
        inner.kind === "literal" &&
        inner.literal.kind === "text" &&
        htm !== null
      ) {
        // A type with a typmod input reads each element under the typmod, in place of its input
        // and typmod_apply (host-types.md §2.5).
        const iz = scope.catalog.inputZone();
        const text = inner.literal.text;
        const val = atPosition(exprLocation(inner), () =>
          coerceStringToArrayUnder(text, hostColType(hostElem), htm, iz),
        );
        params.noteInputZone(iz);
        return {
          node: valueToRExpr(val),
          type: { kind: "array", elem: { kind: "host", t: hostElem } },
        };
      }
      const r = resolveCastExpr(scope, { ...e, typeMod: null }, ag, params);
      return {
        node: hostTypmodNode(r.node, hostElem, htm, deriveTypmod(scope, e.inner), true),
        type: r.type,
      };
    }
    const elemScalar = scalarTypeFromName(base);
    const elemEntry = elemScalar === undefined ? preloadedNamed(base) : null;
    const baseUser = scope.catalog.userType(base);
    let elemCol: ColType;
    let elemRt: ResolvedType;
    let elemTy: Type;
    if (elemScalar !== undefined) {
      elemCol = scalarColType(elemScalar);
      elemRt = resolvedTypeOf(elemScalar);
      elemTy = scalarT(elemScalar);
    } else if (elemEntry !== null) {
      // A scalarless built-in element (uuid[], bytea[]): its entry (builtin-registration.md §3.6
      // item 5).
      elemCol = hostColType(elemEntry);
      elemRt = { kind: "host", t: elemEntry };
      elemTy = hostT(elemEntry);
    } else if (baseUser !== null) {
      scope.catalog.traceType(base);
      elemCol = scope.catalog.colTypeOf(baseUser);
      elemRt = resolvedTypeOfCol(baseUser, scope.catalog);
      elemTy = baseUser;
    } else {
      throw engineError("undefined_object", "type does not exist: " + base);
    }
    // The target's element typmod (`…::numeric(5,2)[]`, array.md §13), applied to every element of
    // the converted value under the explicit-cast rule.
    const etm: Typmod = { ...arrayElementTypmod(elemTy, e.typeMod), host: null };
    const typmod = typmodEqual(etm, TYPMOD_NONE) ? null : etm;
    if (e.inner.kind === "literal" && e.inner.literal.kind === "text") {
      const text = e.inner.literal.text;
      const col = elemCol;
      const val = atPosition(e.inner.loc, () =>
        foldInSessionZone(scope, params, (iz) =>
          castArrayTypmod(coerceStringToArray(text, col, iz), etm),
        ),
      );
      return {
        node: valueToRExpr(val),
        type: { kind: "array", elem: elemRt },
      };
    }
    if (e.inner.kind === "literal" && e.inner.literal.kind === "null") {
      return {
        node: { kind: "constNull" },
        type: { kind: "array", elem: elemRt },
      };
    }
    // A bind parameter cast to an array type takes that type (api.md §5), and a typmod'd target
    // coerces its elements.
    if (e.inner.kind === "param") {
      const p = resolveParamNode(
        scope,
        e.inner,
        { kind: "array", elem: elemCol },
        { kind: "array", elem: elemRt },
        params,
      );
      if (typmod === null) return p;
      return {
        node: { kind: "arrayCast", toElem: elemCol, operand: p.node, typmod },
        type: p.type,
      };
    }
    // A runtime (non-literal) operand: the two follow-on array-producing casts (array.md §7).
    // A text expression coerces per row via array_in (runtime text→T[]); an array of the SAME
    // element type is the identity (no node); an array of a DIFFERENT element type is an
    // element-wise array→array cast (each element through the scalar cast, when the element pair
    // is castable); a non-literal NULL adapts. Any other source has no cast (42846).
    const inner = resolve(scope, e.inner, null, ag, params);
    const resultType: ResolvedType = { kind: "array", elem: elemRt };
    if (inner.type.kind === "null") {
      return { node: inner.node, type: resultType };
    }
    if (inner.type.kind === "text") {
      return {
        node: { kind: "arrayCast", toElem: elemCol, operand: inner.node, typmod },
        type: resultType,
      };
    }
    if (inner.type.kind === "array") {
      // The identity cast — same element type — is no node, unless the target has a typmod to
      // apply to each element.
      if (resolvedTypeEqual(inner.type.elem, elemRt)) {
        if (typmod === null) return { node: inner.node, type: resultType };
        return {
          node: { kind: "arrayCast", toElem: elemCol, operand: inner.node, typmod },
          type: resultType,
        };
      }
      // A host element on either side: the I/O casts and registered casts one level down
      // (host-types.md §5). A bytea element keeps the scalar element casts (layout-classes.md §13.7),
      // and so does an inline built-in's (json's, whose values are its own kind).
      const toHost = colTypeHost(elemCol);
      const fromHostElem =
        inner.type.elem.kind === "host" &&
        inner.type.elem.t !== BYTEA_HOST &&
        !inner.type.elem.t.inline;
      if (fromHostElem || (toHost !== null && toHost !== BYTEA_HOST && !toHost.inline)) {
        const node = resolveHostArrayCast(
          scope,
          inner.type.elem,
          elemCol,
          elemRt,
          {
            kind: "arrayCast",
            toElem: elemCol,
            operand: inner.node,
            typmod,
          },
          params,
        );
        return { node, type: resultType };
      }
      // Element-wise text[] → enum[] (enum_in per element) and enum[] → text[] (the label per
      // element) — the enum casts one level down (enum.md §2); stable. Any other pair with an enum
      // element is 42846.
      if (inner.type.elem.kind === "enum" || elemCol.kind === "enum") {
        const ok =
          (inner.type.elem.kind === "text" && elemCol.kind === "enum") ||
          (inner.type.elem.kind === "enum" &&
            elemCol.kind === "scalar" &&
            elemCol.scalar === "text");
        if (!ok) throw castMissingError(inner.type, `${base}[]`);
        params.nonimmutable = true;
        return {
          node: { kind: "arrayCast", toElem: elemCol, operand: inner.node, typmod },
          type: resultType,
        };
      }
      // A bytea element, or an inline built-in's of an integer or the interval class (date, time,
      // interval), has no scalar member (builtin-registration.md §3.6 item 5): its signature is its
      // entry's, and of the scalar element casts it takes those every type takes, to text and
      // bpchar. (A json-family element's are not built yet: 0A000.)
      const srcS = resolvedToScalar(inner.type.elem);
      const ie = inner.type.elem;
      const srcSig: HostSig | null =
        srcS ??
        (rtIsBytea(ie) ? BYTEA_HOST : ie.kind === "host" && inlineDatetimeElem(ie.t) ? ie.t : null);
      if (srcSig !== null && elemCol.kind === "scalar") {
        // The element pair's entry in the cast registry (layout-classes.md §13.9): a preloaded one
        // casts each element by the scalar element cast (the pairs scalarPairCastable admits), a
        // registered one by its function.
        const tgtHost = colTypeHost(elemCol);
        const castable =
          tgtHost === null &&
          (isTextLike(elemCol.scalar) ||
            (srcS !== null && scalarPairCastable(srcS, elemCol.scalar)));
        const ce = lookupCast(hostRegistryOf(scope), srcSig, tgtHost ?? elemCol.scalar);
        if (ce !== null && ce.host === null && !castable) {
          // The element pair has a cast (casts.toml) the element-wise cast does not run yet
          // (date[] → timestamp[]): a deferral, not a missing cast.
          throw engineError(
            "feature_not_supported",
            `casting ${rtName(inner.type)} to ${base}[] is not supported yet`,
          );
        }
        if (ce !== null && ce.host === null && castable) {
          // timestamptz elements render in the session zone (STABLE).
          params.nonimmutable ||= rtIsTimestamptz(inner.type.elem) && isText(elemCol.scalar);
          return {
            node: { kind: "arrayCast", toElem: elemCol, operand: inner.node, typmod },
            type: resultType,
          };
        }
        if (ce !== null && ce.host !== null) {
          // As resolveHostArrayCast's element call.
          return {
            node: hostElemCall(
              { kind: "arrayCast", toElem: elemCol, operand: inner.node, typmod },
              hostRegistryOf(scope)!,
              ce.host.fn,
              params,
            ),
            type: resultType,
          };
        }
      }
      // A composite element on either side is the deferred composite cast surface (0A000).
      if (inner.type.elem.kind === "composite" || elemCol.kind === "composite") {
        throw engineError(
          "feature_not_supported",
          "casting between composite-element arrays is not supported yet",
        );
      }
      // No cast exists between the elements: PostgreSQL's 42846 (or a deferral of a cast
      // PostgreSQL has, jsonb[] → i32[]).
      throw castMissingError(inner.type, `${base}[]`);
    }
    // A non-array source: no cast to an array, as PostgreSQL (bpchar's I/O cast is a deferral).
    throw castMissingError(inner.type, `${base}[]`);
  }
  // A range cast target (`'[1,5)'::i32range`, `…::int4range`). Like array, v1 supports the
  // string-literal form and a bare NULL; every other range cast is a 0A000 narrowing
  // (spec/design/ranges.md §1/§5).
  {
    const rdesc = rangeByName(e.typeName);
    if (rdesc !== undefined) {
      if (e.typeMod !== null) {
        throw engineError(
          "feature_not_supported",
          "a type modifier on a range type is not supported",
        );
      }
      const elemRt = rangeElemResolved(rangeElemOf(rdesc));
      if (e.inner.kind === "literal" && e.inner.literal.kind === "text") {
        const text = e.inner.literal.text;
        return atPosition(e.inner.loc, () =>
          foldInSessionZone(scope, params, (iz) => coerceStringToRangeExpr(text, rdesc, iz)),
        );
      }
      if (e.inner.kind === "literal" && e.inner.literal.kind === "null") {
        return {
          node: { kind: "constNull" },
          type: { kind: "range", elem: elemRt },
        };
      }
      // A bind parameter cast to a range type takes that type (api.md §5).
      if (e.inner.kind === "param") {
        return resolveParamNode(
          scope,
          e.inner,
          { kind: "range", elem: rangeElemCol(rangeElemOf(rdesc)) },
          { kind: "range", elem: elemRt },
          params,
        );
      }
      // A runtime operand: a range of the SAME element type is the identity (no node — the array
      // branch's rule, so `ROW(int4range(1,3), 1)::rr` casts its field), and a non-literal NULL
      // adapts; a runtime text is the documented 0A000 narrowing (PostgreSQL's I/O cast), and every
      // other source has no cast (42846, a range of another element type included).
      const inner = resolve(scope, e.inner, null, ag, params);
      const resultType: ResolvedType = { kind: "range", elem: elemRt };
      if (
        inner.type.kind === "null" ||
        (inner.type.kind === "range" && resolvedTypeEqual(inner.type.elem, elemRt))
      ) {
        return { node: inner.node, type: resultType };
      }
      if (inner.type.kind !== "text" && inner.type.kind !== "bpchar") {
        throw castMissingError(inner.type, rtName(resultType));
      }
      throw engineError(
        "feature_not_supported",
        "casting to a range type is only supported from a string literal this slice",
      );
    }
  }
  // An enum cast target (`'ok'::mood`, spec/design/enum.md §2): a string literal reads by enum_in
  // now; a runtime text / varchar operand reads per row (stable, like PostgreSQL's enum_in); a bare
  // NULL adapts; the same enum is the identity; a bind parameter takes the type (its text read by
  // enum_in). Any other operand is 42846.
  const et = scope.catalog.enumType(e.typeName);
  if (et !== undefined) {
    scope.catalog.traceType(et.name);
    if (e.typeMod !== null) {
      throw engineError(
        "feature_not_supported",
        "a type modifier is not supported on an enum type",
      );
    }
    const targetRt: ResolvedType = { kind: "enum", t: et };
    if (e.inner.kind === "literal" && e.inner.literal.kind === "text") {
      const text = e.inner.literal.text;
      return {
        node: { kind: "constEnum", value: atPosition(e.inner.loc, () => et.parse(text)) },
        type: targetRt,
      };
    }
    if (e.inner.kind === "literal" && e.inner.literal.kind === "null") {
      return { node: { kind: "constNull" }, type: targetRt };
    }
    if (e.inner.kind === "param") {
      return resolveParamNode(scope, e.inner, { kind: "enum", t: et }, targetRt, params);
    }
    const inner = resolve(scope, e.inner, null, ag, params);
    if (inner.type.kind === "null") return { node: inner.node, type: targetRt };
    if (inner.type.kind === "enum" && inner.type.t.name === et.name) return inner;
    if (inner.type.kind === "text") {
      params.nonimmutable = true;
      return {
        node: { kind: "compositeCast", to: { kind: "enum", t: et }, operand: inner.node },
        type: targetRt,
      };
    }
    throw castMissingError(inner.type, et.name);
  }
  // A composite cast target (`'(…)'::addr`) — a CREATE TYPE name, not a built-in scalar
  // (spec/design/composite.md §8). A STRING LITERAL operand coerces via record_in (the
  // `'(…)'::addr` headline); a bare NULL adapts to the composite; a same-named composite operand
  // is the identity; a `ROW(…)` constructor casts field-by-field; a runtime text expression parses
  // through record_in per row. A type modifier on a composite is meaningless (0A000).
  const ct = scope.catalog.compositeType(e.typeName);
  if (ct !== undefined) {
    scope.catalog.traceType(ct.name);
    if (e.typeMod !== null) {
      throw engineError(
        "feature_not_supported",
        "a type modifier is not supported on a composite type",
      );
    }
    if (e.inner.kind === "literal" && e.inner.literal.kind === "text") {
      const text = e.inner.literal.text;
      return atPosition(e.inner.loc, () =>
        foldInSessionZone(scope, params, (iz) =>
          coerceStringToComposite(text, ct, scope.catalog, iz),
        ),
      );
    }
    // An anonymous `ROW(…)` (or bare `(a, b, …)`) constructor casts structurally: each field is
    // explicitly cast to its field type (composite.md §8, PostgreSQL's record → composite coercion
    // under the explicit context).
    if (e.inner.kind === "row") {
      return resolveRowToComposite(scope, e.inner.fields, ct, "explicit", ag, params);
    }
    const cty: Type = { kind: "composite", name: ct.name };
    const targetRt = resolvedTypeOfCol(cty, scope.catalog);
    // A bind parameter cast to a composite type takes that type (api.md §5).
    if (e.inner.kind === "param") {
      return resolveParamNode(scope, e.inner, scope.catalog.colTypeOf(cty), targetRt, params);
    }
    const inner = resolve(scope, e.inner, null, ag, params);
    if (inner.type.kind === "null") {
      return { node: inner.node, type: targetRt };
    }
    // An identical named composite is the identity cast.
    if (inner.type.kind === "composite" && inner.type.name === ct.name) {
      return inner;
    }
    // A runtime text value parses through record_in per row (22P02 malformed, a field's own input
    // error otherwise). A timestamptz field reads an offset-less string in the session zone, so the
    // cast is then STABLE (42P17 in an index expression), like the array_in cast.
    if (inner.type.kind === "text") {
      params.nonimmutable ||= containsTimestamptz(targetRt);
      return {
        node: { kind: "compositeCast", to: scope.catalog.colTypeOf(cty), operand: inner.node },
        type: targetRt,
      };
    }
    // An anonymous record that is not a ROW constructor (a derived column, a subquery) has no field
    // expressions to cast — PostgreSQL's "cannot cast type record to addr" (42846).
    if (inner.type.kind === "composite" && inner.type.name === null) {
      throw recordCastError(ct.name, "");
    }
    throw engineError("cannot_coerce", `cannot cast type ${rtName(inner.type)} to ${ct.name}`);
  }
  const [target, typmod, varcharLen, temporal] = resolveTypeAndTypmod(e.typeName, e.typeMod);
  // A string LITERAL operand is coerced to the target at resolve — CAST('42' AS int), the same
  // primitive as the `type 'string'` typed literal (grammar.md §36, types.md §5). The ONLY
  // text→T cast admitted ahead of the general cast slice; a non-literal text operand still
  // falls through to the deferred 0A000 below. A varchar(n) target truncates the literal to n
  // code points (types.md §15).
  if (e.inner.kind === "literal" && e.inner.literal.kind === "text") {
    const text = e.inner.literal.text;
    // The literal's input error points at the literal (PostgreSQL coerces it at parse time —
    // spec/design/error-fields.md §10.2).
    return atPosition(e.inner.loc, () =>
      foldInSessionZone(scope, params, (iz) =>
        coerceStringLiteral(text, target, typmod, varcharLen, temporal, iz),
      ),
    );
  }
  // Casting TO text (casts.toml, types.md §5): every built-in scalar renders its own output form,
  // the text a result cell shows — json verbatim, jsonb canonical, uuid lowercase, bytea \x hex,
  // timestamptz in the SESSION zone (timezones.md §9.5). Explicit only — stricter than PG's
  // assignment cast to text (a documented divergence), so INSERT INTO text_col VALUES (1) /
  // text_col = 1 stay 42804. A varchar(n) length truncates the rendered text (types.md §15).
  // `$1::text` declares the parameter as text, like every other cast target (api.md §5).
  // Range sources stay 0A000.
  // Casting TO bpchar (bpchar.md §6): text and bpchar keep their value; any scalar with a text cast
  // renders through it; then the char(n) length pads or cuts. `$1::char(n)` declares the parameter
  // as bpchar.
  if (isBpchar(target)) {
    const inner = resolve(scope, e.inner, e.inner.kind === "param" ? "bpchar" : null, ag, params);
    return {
      node: castToBpchar(inner.node, inner.type, varcharLen, params),
      type: { kind: "bpchar" },
    };
  }
  if (isText(target)) {
    const inner = resolve(scope, e.inner, e.inner.kind === "param" ? "text" : null, ag, params);
    return {
      node: castToText(inner.node, inner.type, target, varcharLen, params),
      type: { kind: "text" },
    };
  }
  // A boolean target (`CAST(x AS boolean)`, `x::boolean`) is the boolean cast slice
  // (spec/types/casts.toml, types.md §9). It needs the inner type to decide (only an i32 / NULL
  // / bool source is castable), so it is handled AFTER the inner is resolved, below.
  // A bind-parameter operand takes the cast TARGET as its inferred type — `$1::int` (and
  // `CAST($1 AS int)`) declares `$1` as int, the cast-target parameter-typing case
  // (spec/design/api.md §5, grammar.md §37). Every other operand resolves with NO literal
  // context (its value is range-checked / coerced against target at eval), so changing the
  // context only for a parameter leaves all existing CAST behavior untouched.
  // A boolean target accepts only an i32 source (the boolean cast slice): an untyped integer
  // literal operand adapts to i32 (CAST(5 AS boolean) / 5::boolean), matching PG. A column/
  // expression keeps its own type, and so does a literal beyond i32 range, which is i64
  // (PostgreSQL's int8) and has no cast to boolean (42846, as PostgreSQL).
  const innerCtx =
    e.inner.kind === "param"
      ? target
      : isBool(target) && !intLiteralBeyondInt32(e.inner)
        ? "i32"
        : null;
  const inner = resolve(scope, e.inner, innerCtx, ag, params);
  // The boolean cast slice (spec/types/casts.toml, types.md §9): PG ties boolean↔integer to i32
  // ONLY and makes both directions explicit. A boolean TARGET takes an i32 / NULL / bool source
  // (the eval maps 0→false, nonzero→true); a boolean SOURCE produces an i32 (true→1, false→0).
  // Handled here, ahead of the generic numeric cast below — resultType assumes an int/decimal/
  // float target, so a boolean target must not fall through. A bool⇄i16 / bool⇄i64 pair has no
  // cast (42846, as PostgreSQL; casts.toml).
  if (isBool(target)) {
    // A runtime `text` source is the runtime-text-cast slice (grammar.md §36): the eval parses
    // the per-row string via the same parseBoolLiteral (PG boolin) the 't'::boolean literal
    // uses. A string LITERAL operand was already coerced above, so a text source here is
    // non-literal (a column / expression).
    if (
      (inner.type.kind === "int" && inner.type.ty === "i32") ||
      inner.type.kind === "null" ||
      inner.type.kind === "bool" ||
      inner.type.kind === "text" ||
      inner.type.kind === "bpchar"
    ) {
      const trap = castTrapClass(inner.type, target, typmod);
      return {
        node: {
          kind: "cast",
          target,
          typmod,
          varcharLen: null,
          temporal: null,
          operand: inner.node,
          trap,
        },
        type: { kind: "bool" },
      };
    }
    // Any other source has no cast to boolean (42846, as PostgreSQL; jsonb's is a deferral).
    throw castMissingError(inner.type, "boolean");
  }
  if (inner.type.kind === "bool") {
    // boolean → i32 is the one boolean-source cast; any other target has none (42846).
    if (target === "i32") {
      const trap = castTrapClass(inner.type, target, typmod);
      return {
        node: {
          kind: "cast",
          target,
          typmod,
          varcharLen: null,
          temporal: null,
          operand: inner.node,
          trap,
        },
        type: { kind: "int", ty: "i32" },
      };
    }
    throw castMissingError(inner.type, canonicalName(target));
  }
  // A runtime `text` source to a numeric target is the runtime-text-cast slice (grammar.md
  // §36): the only targets reaching this generic path are int / decimal / float (text / bytea /
  // uuid / datetime / interval / bool / json targets all return in their own blocks above), so
  // a text source here casts to a number. The eval coerces the per-row string via the same
  // parse functions the literal form uses (22P02 / 22003 per row). A string LITERAL operand was
  // already folded above, so this text is non-literal — fall through to the numeric cast node.
  // A source of any other kind has no cast to a numeric target (42846, as PostgreSQL;
  // builtin-registration.md §7 step 6c item 6, 6a): an enum (enum.md §2), a composite
  // (composite.md §8), an array, a range, or a host type with no registered cast (resolveHostCast
  // resolved every cast that exists). bytea's and jsonb's PostgreSQL casts to the numeric types are
  // deferrals (0A000, pgCastUnbuilt).
  switch (inner.type.kind) {
    case "enum":
    case "host":
    case "composite":
    case "array":
    case "range":
      throw castMissingError(inner.type, canonicalName(target));
  }
  // int→int (range check), int→decimal (widen), decimal→int (explicit, round),
  // decimal→decimal (re-scale), the float casts (int↔float, decimal↔float, float↔float — all
  // explicit, float.md §6), and NULL are all castable. The CAST matrix (casts.toml) is strict:
  // these are exactly the legal (from, to) pairs across the int/decimal/float families.
  const resultType: ResolvedType = isDecimal(target)
    ? { kind: "decimal" }
    : isFloat(target)
      ? { kind: "float", ty: target }
      : { kind: "int", ty: target };
  const trap = castTrapClass(inner.type, target, typmod);
  return {
    node: {
      kind: "cast",
      target,
      typmod,
      varcharLen: null,
      temporal: null,
      operand: inner.node,
      trap,
    },
    type: resultType,
  };
}

function resolveUnaryExpr(
  scope: Scope,
  e: Of<"unary">,
  ctx: ScalarType | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // A prefix generic operator (grammar.md §4): only a host's, but for the integer complement `~`
  // (functions.md §2.1), which resolves as unary minus does. Its operand takes no context.
  const complement = e.op === "generic" && e.symbol === "~";
  if (e.op === "generic" && !complement) {
    return resolveGenericOperator(scope, e.symbol!, null, e.operand, ag, params);
  }
  if (e.op === "neg" || complement) {
    const sym = complement ? "~" : "-";
    if (complement) ctx = null;
    const m = markProbe(ag, params);
    if (isUnknownLiteral(e.operand)) {
      // Every reserved row takes an unknown operand and none is best; one of a host's `~` may.
      if (complement && (hostRegistryOf(scope)?.prefixOperatorsFor(sym).length ?? 0) > 0) {
        const h = resolveHostPrefixOperator(scope, sym, e.operand, ag, params);
        if (h !== null) return h;
        rewindProbe(ag, params, m);
      }
      throw ambiguousOperator(sym, false);
    }
    let r = resolve(scope, e.operand, ctx, ag, params);
    try {
      return prefixNode(sym, r);
    } catch (err) {
      const reg = hostRegistryOf(scope);
      // The host prefix operators of the symbol (builtin-registration.md §3.4 item 2), after the built-in
      // one, as a binary operator's are (extensibility.md §4.2.2 step 2).
      if (reg !== null && reg.prefixOperatorsFor(sym).length > 0) {
        rewindProbe(ag, params, m);
        const h = resolveHostPrefixOperator(scope, sym, e.operand, ag, params);
        if (h !== null) return h;
        rewindProbe(ag, params, m);
        r = resolve(scope, e.operand, ctx, ag, params);
        try {
          return prefixNode(sym, r);
        } catch {
          // the first error stands
        }
      }
      // A host operand converts through its implicit cast into the operator's family
      // (extensibility.md §4.2.2 step 3, host-types.md §5.2); the first error stands otherwise.
      const converted = hostPrefixNode(scope, sym, r, params);
      if (converted !== null) return converted;
      throw err;
    }
  }
  {
    const { node, type } = resolve(scope, e.operand, null, ag, params);
    atPosition(exprLocation(e.operand), () => requireBool(type, "NOT requires a boolean operand"));
    return { node: notNode(scope, node), type: { kind: "bool" } };
  }
}

// resolveIsBoolExpr resolves a boolean test `operand IS [NOT] TRUE | FALSE | UNKNOWN` (grammar.md
// §66): a bare `$N` operand is typed boolean, and one of another type is 42804, naming the test.
function resolveIsBoolExpr(
  scope: Scope,
  e: Of<"isBool">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const hint = e.operand.kind === "param" ? "boolean" : null;
  const { node, type } = resolveArg(scope, e.operand, hint, ag, params);
  if (type.kind !== "bool" && type.kind !== "null") {
    const test = `IS ${e.negated ? "NOT " : ""}${e.test.toUpperCase()}`;
    throw positionedAt(
      typeError(`argument of ${test} must be type boolean, not type ${rtName(type)}`),
      exprLocation(e.operand),
    );
  }
  return {
    node: { kind: "isBool", operand: node, test: e.test, negated: e.negated },
    type: { kind: "bool" },
  };
}

// hostPrefixNode is prefixNode over a host operand r converted through the registered implicit cast
// into the operator's family (host-types.md §5.2), or null when no one cast reaches it or the
// converted operand still fails.
function hostPrefixNode(
  scope: Scope,
  sym: "-" | "~",
  r: { node: RExpr; type: ResolvedType },
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } | null {
  const reg = hostRegistryOf(scope);
  if (reg === null) return null;
  const { fams, known } = operatorFamilies(
    reg.reservedTier().symbolRows(sym),
    (o) => o.kind === "arithmetic" && o.arity === 1,
    0,
  );
  const c = hostFamiliesCast(reg, r.type, fams, known);
  if (c === null) return null;
  try {
    const n = prefixNode(sym, { node: hostCastNode(reg, c, r.node), type: sigResolved(c.target) });
    noteHostCall(params, reg, c.fn);
    return n;
  } catch (err) {
    if (!(err instanceof EngineError)) throw err;
    return null;
  }
}

function resolveIsJsonExpr(
  scope: Scope,
  e: Of<"isJson">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // The operand must be a character string / json / jsonb (else 42804); a bare string literal
  // resolves as text. The predicate is always a definite boolean (a NULL operand → NULL at eval).
  const { node, type } = resolve(scope, e.operand, null, ag, params);
  switch (type.kind) {
    case "text":
    case "null":
      break;
    default:
      if (rtIsJson(type) || rtIsJsonb(type)) break;
      throw engineError(
        "datatype_mismatch",
        "cannot use type " + rtName(type) + " in IS JSON predicate",
      );
  }
  return {
    node: {
      kind: "isJson",
      operand: node,
      negated: e.negated,
      jsonKind: e.jsonKind,
      uniqueKeys: e.uniqueKeys,
    },
    type: { kind: "bool" },
  };
}

function resolveJsonCtorExpr(
  scope: Scope,
  e: Of<"jsonCtor">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // JSON(text) parses a character string to a `json` value (verbatim). The operand must be text
  // (a bare string literal stays text under the Text context hint); a non-text operand → 42804.
  const { node, type } = textOperand(resolve(scope, e.operand, "text", ag, params));
  switch (type.kind) {
    case "text":
    case "null":
      break;
    default:
      throw engineError(
        "datatype_mismatch",
        "cannot use type " + rtName(type) + " as JSON() input",
      );
  }
  return {
    node: { kind: "jsonCtor", operand: node, uniqueKeys: e.uniqueKeys },
    type: JSON_RT,
  };
}

function resolveJsonExistsExpr(
  scope: Scope,
  e: Of<"jsonExists">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  return resolveJsonSqlFn(
    scope,
    "exists",
    e.ctx,
    e.path,
    e.passing,
    null,
    "without",
    true,
    null,
    e.onError === null ? null : { kind: e.onError, default: null },
    ag,
    params,
  );
}

function resolveJsonValueExpr(
  scope: Scope,
  e: Of<"jsonValue">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  return resolveJsonSqlFn(
    scope,
    "value",
    e.ctx,
    e.path,
    e.passing,
    e.returning,
    "without",
    true,
    e.onEmpty,
    e.onError,
    ag,
    params,
  );
}

function resolveJsonQueryExpr(
  scope: Scope,
  e: Of<"jsonQuery">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  return resolveJsonSqlFn(
    scope,
    "query",
    e.ctx,
    e.path,
    e.passing,
    e.returning,
    e.wrapper,
    e.keepQuotes,
    e.onEmpty,
    e.onError,
    ag,
    params,
  );
}

function resolveIsDistinctExpr(
  scope: Scope,
  e: Of<"isDistinct">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // NULL-safe equality: the SAME operand contract as `=` — resolve the pair (a literal
  // adapts to its sibling; a text literal stays text), then require the operands be
  // comparable (both integer-ish or both text-ish; a mixed pair has no operator, 42883). The result
  // is always a definite boolean (functions.md §3). Different host types are reconciled by an
  // implicit cast, as for `=` (host-types.md §5.2).
  const p0 = floatOperands(
    reconcileHostComparison(
      scope,
      resolveComparisonOperands(scope, e.lhs, e.rhs, ag, params),
      params,
    ),
  );
  comparableOrNoOperator(p0.lt, "=", p0.rt);
  // A mixed-width float pair is its own operator (float48eq), compared at f64 inside the node.
  const p = narrowExactFloatConstant(p0);
  const [lhs, rhs] = promoteBpcharText(p.rl, p.lt, p.rr, p.rt);
  const name = e.negated ? "is_not_distinct_from" : "is_distinct_from";
  return {
    node: distinctOperatorNode(scope, name, e.negated, lhs, p.lt, rhs, p.rt),
    type: { kind: "bool" },
  };
}

function resolveInExpr(
  scope: Scope,
  e: Of<"in">,
  ctx: ScalarType | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // An EMPTY list reaches here only from folding an IN-subquery whose result was empty
  // (grammar.md §26; the parser rejects literal `IN ()` → 42601). The value is a constant —
  // `x IN (empty)` = FALSE, `x NOT IN (empty)` = TRUE — for every x including NULL. Still
  // resolve the LHS so an undefined column / aggregate-context error fires, then return the
  // constant (a leaf — no operator_eval, cost.md §3).
  if (e.list.length === 0) {
    resolve(scope, e.lhs, null, ag, params);
    return {
      node: { kind: "constBool", value: e.negated },
      type: { kind: "bool" },
    };
  }
  // Desugar to the OR-chain PostgreSQL DEFINES `IN` as: `x IN (a,b,c)` is
  // `x = a OR x = b OR x = c`; `NOT IN` is its negation (grammar.md §20). The list is
  // non-empty (the parser rejects `IN ()` → 42601). Each `x = elem` is resolved by the `=`
  // machinery verbatim, so the per-element operand typing (a too-wide literal → 22003, a
  // cross-family element → 42804) falls out; the OR / NOT nodes are built here exactly as
  // resolveBinary / resolveUnaryExpr build them (both operands bool — an `=` always is), so the
  // three-valued NULL semantics and cost fall out too. The chain is held flat, as one `inList`
  // node over the per-element `=` resolutions — the chain in every observable, but no walk
  // descends once per element (cost.md §7f). The LHS is evaluated once per element (the OR-chain
  // model — a documented cost consequence, cost.md §3).
  // A bpchar left operand makes the list's common type bpchar (PostgreSQL resolves IN by
  // select_common_type over the operand and the list, the left operand first), so a text element is
  // read as bpchar rather than comparing as text (bpchar.md §5).
  const bpcharLhs =
    !isAdaptableOperand(e.lhs) && resolve(scope, e.lhs, null, ag, params).type.kind === "bpchar";
  const operands: RExpr[] = [];
  for (const listElem of e.list) {
    const elem: Expr =
      bpcharLhs &&
      !isAdaptableOperand(listElem) &&
      resolve(scope, listElem, null, ag, params).type.kind === "text"
        ? { kind: "cast", inner: listElem, typeName: "bpchar", typeMod: null }
        : listElem;
    // The desugared comparisons carry the IN's operator position (PostgreSQL's).
    const eq: Expr = { kind: "binary", op: "eq", lhs: e.lhs, rhs: elem, loc: e.loc };
    const { node } = resolve(scope, eq, null, ag, params);
    operands.push(node);
  }
  // The list is non-empty: the parser guarantees it.
  let node: RExpr = operands.length === 1 ? (operands[0] as RExpr) : { kind: "inList", operands };
  if (e.negated) node = notNode(scope, node);
  return { node, type: { kind: "bool" } };
}

function resolveBetweenExpr(
  scope: Scope,
  e: Of<"between">,
  ctx: ScalarType | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // Desugar to `lhs >= lo AND lhs <= hi` (grammar.md §21). The Kleene AND gives the PG
  // result for a NULL bound: `5 BETWEEN 10 AND NULL` is `FALSE AND NULL` = FALSE (a FALSE
  // operand dominates), while `5 BETWEEN 1 AND NULL` is `TRUE AND NULL` = NULL. NOT BETWEEN
  // negates the whole conjunction. The LHS is evaluated twice (the desugar model — a
  // documented cost consequence, cost.md §3).
  // The desugared comparisons carry the BETWEEN's operator position (PostgreSQL's).
  const ge: Expr = { kind: "binary", op: "ge", lhs: e.lhs, rhs: e.lo, loc: e.loc };
  const le: Expr = { kind: "binary", op: "le", lhs: e.lhs, rhs: e.hi, loc: e.loc };
  let desugared: Expr = { kind: "binary", op: "and", lhs: ge, rhs: le, loc: e.loc };
  if (e.negated) {
    desugared = { kind: "unary", op: "not", operand: desugared, loc: e.loc };
  }
  return resolve(scope, desugared, ctx, ag, params);
}

// resolveLikeStep resolves `lhs [NOT] [I]LIKE rhs` as written, then, when that declines a host
// operand, over the host operands converted (hostOperandStep).
function resolveLikeStep(
  scope: Scope,
  e: Of<"like">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const name = e.insensitive ? "ilike" : "like";
  return hostOperandStep(
    scope,
    e,
    [e.lhs, e.rhs],
    rowFamilies(reservedOf(scope).namedRows(name), (o) => o.kind === "comparison"),
    (ops) =>
      resolveLikeExpr(scope, ops === null ? e : { ...e, lhs: ops[0]!, rhs: ops[1]! }, ag, params),
    ag,
    params,
  );
}

// resolveRegexStep is resolveLikeStep for `~` and its forms. SIMILAR TO is `~` over the translated
// pattern.
function resolveRegexStep(
  scope: Scope,
  e: Of<"regex">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const sym = e.insensitive ? "~*" : "~";
  return hostOperandStep(
    scope,
    e,
    [e.lhs, e.rhs],
    rowFamilies(reservedOf(scope).symbolRows(sym), (o) => o.kind === "comparison"),
    (ops) =>
      resolveRegexExpr(scope, ops === null ? e : { ...e, lhs: ops[0]!, rhs: ops[1]! }, ag, params),
    ag,
    params,
  );
}

function resolveLikeExpr(
  scope: Scope,
  e: Of<"like">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // LIKE / ILIKE is text×text → boolean (grammar.md §22). Resolve the pair (a string literal
  // stays text), then require BOTH operands be text (or a bare NULL); a non-text operand is
  // 42804. We do NOT use classifyComparable here — it would wrongly accept bytea×bytea.
  const p = resolveTextOperandPair(scope, e.lhs, e.rhs, ag, params);
  // A bpchar subject matches padded; a bpchar pattern is text (bpchar.md §7).
  const subj = matchSubject({ node: p.rl, type: p.lt });
  const pat = textOperand({ node: p.rr, type: p.rt });
  if (!isTextOrNull(subj.type) || !isTextOrNull(pat.type)) {
    throw noOperator(likeOperatorSymbol(e.negated, e.insensitive), subj.type, pat.type);
  }
  // The row's kernel (builtin-registration.md §7 step 6c item 1 (b)); NOT LIKE negates its node.
  const rk = soleKernel(reservedOf(scope), e.insensitive ? "ilike" : "like");
  const node = bindOperator(rk, subj.node, pat.node, null, null, null, null);
  (node as Extract<RExpr, { kind: "like" }>).negated = e.negated;
  return { node, type: { kind: "bool" } };
}

function resolveRegexExpr(
  scope: Scope,
  e: Of<"regex">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // ~ / ~* / !~ / !~* — text×text → boolean (grammar.md §22b, regex.md). Same operand typing as
  // LIKE: resolve the pair, require both text (or a bare NULL); a non-text operand is 42804.
  const p0 = resolveTextOperandPair(scope, e.lhs, e.rhs, ag, params);
  // A bpchar subject matches padded; a bpchar pattern is text (bpchar.md §7).
  const subj = matchSubject({ node: p0.rl, type: p0.lt });
  const pat = textOperand({ node: p0.rr, type: p0.rt });
  const p = { rl: subj.node, lt: subj.type, rr: pat.node, rt: pat.type };
  if (!isTextOrNull(p.lt) || !isTextOrNull(p.rt)) {
    throw noOperator(regexOperatorSymbol(e.negated, e.insensitive), p.lt, p.rt);
  }
  // SIMILAR TO (regex.md §8f.2): a similar_to_escape call over constant text is translated now, so
  // the pattern precompiles below (and a translation error surfaces at resolve).
  let rr = p.rr;
  if (
    e.similar &&
    rr.kind === "scalarFunc" &&
    rr.func === "similar_to_escape" &&
    rr.args.every((a) => a.kind === "constText")
  ) {
    const [pat, esc] = rr.args as { kind: "constText"; value: string }[];
    rr = { kind: "constText", value: similarToEscape(pat.value, esc?.value) };
  }
  // `~` and `~*` are catalog rows, bound through their kernels (builtin-registration.md §7 step 6c
  // item 1 (b)); SIMILAR TO, which has no row of its own, builds the same node over its translated
  // pattern. `!~` / NOT SIMILAR TO negate the node.
  const node = e.similar
    ? regexMatchNode(scope, p.rl, rr, e.insensitive, true, params)
    : bindOperator(
        soleKernel(reservedOf(scope), e.insensitive ? "regex_imatch" : "regex_match"),
        p.rl,
        rr,
        null,
        null,
        scope,
        params,
      );
  (node as Extract<RExpr, { kind: "regex" }>).negated = e.negated;
  return { node, type: { kind: "bool" } };
}

// regexMatchNode is the node of a regular-expression match of rl against pattern rr (`~`, `~*`,
// SIMILAR TO over its translated pattern). A CONSTANT pattern is precompiled ONCE (regex.md §5); a
// non-constant pattern compiles per row at eval. For ~* the constant is case-folded before compiling
// (the ILIKE mechanism). A malformed pattern surfaces 2201B (and an oversized one 54001) here, at
// resolve, for the constant case.
export function regexMatchNode(
  scope: Scope,
  rl: RExpr,
  rr: RExpr,
  insensitive: boolean,
  similar: boolean,
  params: ParamTypes,
): RExpr {
  let program: RegexProgram | null = null;
  if (rr.kind === "constText") {
    const pat = insensitive
      ? foldRegexPattern(rr.value, scope.catalog.environment.property())
      : rr.value;
    program = similar ? compileSimilar(pat) : compileRegex(pat);
  }
  // A precompiled program carries the one-shot compileCharged cost flag mutated on first eval, so
  // a reused plan would under-charge the 2nd+ execute — never cache such a plan.
  if (program !== null) {
    params.uncacheable = true;
    params.attemptUnsafe = true;
  }
  return {
    kind: "regex",
    lhs: rl,
    rhs: rr,
    negated: false,
    insensitive,
    similar,
    program,
    compileCharged: false,
  };
}

// notNode is NOT over a resolved boolean operand: the not row's kernel.
function notNode(scope: Scope, operand: RExpr): RExpr {
  return bindOperator(soleKernel(reservedOf(scope), "not"), operand, null, null, null, null, null);
}

function resolveCaseExpr(
  scope: Scope,
  e: Of<"case">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // Resolve each branch's condition: searched form requires a boolean WHEN (42804
  // otherwise); simple form desugars to `operand = value` (reusing the `=` operand pairing +
  // comparability check, so the value adapts to the operand's type). The operand is evaluated
  // once per tested branch (the desugar model, like IN).
  const arms: { cond: RExpr; result: RExpr }[] = [];
  const resultTypes: ResolvedType[] = [];
  for (const w of e.whens) {
    let cond: RExpr;
    if (e.operand !== null) {
      const eq: Expr = {
        kind: "binary",
        op: "eq",
        lhs: e.operand,
        rhs: w.cond,
        // The comparison is reported at its WHEN keyword (error-fields.md §10.2).
        loc: w.loc,
      };
      cond = resolve(scope, eq, null, ag, params).node;
    } else {
      const rc = resolve(scope, w.cond, null, ag, params);
      atPosition(exprLocation(w.cond), () =>
        requireBool(rc.type, "CASE WHEN condition must be boolean"),
      );
      cond = rc.node;
    }
    const rres = resolve(scope, w.result, null, ag, params);
    resultTypes.push(rres.type);
    arms.push({ cond, result: rres.node });
  }
  let els: RExpr;
  if (e.els !== null) {
    const re = resolve(scope, e.els, null, ag, params);
    els = re.node;
    resultTypes.push(re.type);
  } else {
    els = { kind: "constNull" };
    resultTypes.push({ kind: "null" });
  }
  // A host-registered result type among others unifies by PostgreSQL's select_common_type, which
  // scans the ELSE first (host-types.md §5.3).
  const last = resultTypes.length - 1;
  let hostUnified: ResolvedType | null;
  {
    const exprs: Expr[] = [
      e.els ?? { kind: "literal", literal: { kind: "null" } },
      ...e.whens.map((w) => w.result),
    ];
    const nodes: RExpr[] = [els, ...arms.map((a) => a.result)];
    const types: ResolvedType[] = [resultTypes[last]!, ...resultTypes.slice(0, last)];
    hostUnified = unifyHostInputs(
      scope,
      exprs,
      nodes,
      types,
      commonType,
      "CASE/WHEN",
      fixedMismatch("CASE result types must be compatible"),
      ag,
      params,
    );
    // A literal read as the common type (types.md §5) is converted in place either way.
    els = nodes[0]!;
    resultTypes[last] = types[0]!;
    arms.forEach((arm, i) => {
      arm.result = nodes[i + 1]!;
      resultTypes[i] = types[i + 1]!;
    });
  }
  // bpchar / text results unify by PostgreSQL's rule, which scans the ELSE first (transformCaseExpr
  // — bpchar.md §5).
  if (hostUnified === null && resultTypes.some((t) => t.kind === "bpchar")) {
    const exprs: Expr[] = [
      ...e.whens.map((w) => w.result),
      e.els ?? { kind: "literal", literal: { kind: "null" } },
    ];
    const nodes: RExpr[] = [...arms.map((a) => a.result), els];
    const order = [last, ...Array.from({ length: last }, (_, i) => i)];
    adaptBpcharArms(exprs, nodes, resultTypes, order);
    arms.forEach((arm, i) => {
      arm.result = nodes[i]!;
    });
    els = nodes[last]!;
  }
  let unified: ResolvedType;
  try {
    unified = hostUnified ?? unifyCaseTypes(resultTypes, "CASE result types must be compatible");
  } catch (err) {
    // PostgreSQL scans the ELSE result first, then the THEN results in order.
    const types = [resultTypes[resultTypes.length - 1]!, ...resultTypes.slice(0, -1)];
    const exprs: Expr[] = [
      e.els ?? { kind: "literal", literal: { kind: "null" } },
      ...e.whens.map((w) => w.result),
    ];
    throw positionedAt(
      err,
      mismatchLocation(types, exprs, (ts) => unifyCaseTypes(ts, "")),
    );
  }
  // A mixed-width float CASE is f64: widen the f32 arms (an ordinary cast, like GREATEST).
  if (unified.kind === "float") {
    arms.forEach((arm, i) => {
      arm.result = widenTo(arm.result, resultTypes[i]!, unified.ty);
    });
    els = widenTo(els, resultTypes[resultTypes.length - 1]!, unified.ty);
  }
  // A bare parameter in a result arm takes the unified scalar type. The first pass had no
  // result context, so it recorded the occurrence as unresolved; feed the common type back
  // before statement-wide parameter finalization (api.md §5, grammar.md §23).
  const hint = unifiedParamType(unified);
  for (const w of e.whens) {
    if (w.result.kind === "param") params.noteCol(w.result.index - 1, hint);
  }
  if (e.els?.kind === "param") params.noteCol(e.els.index - 1, hint);
  return {
    node: {
      kind: "case",
      arms,
      els,
      coerceDecimal: unified.kind === "decimal",
    },
    type: unified,
  };
}

function resolveCoalesceExpr(
  scope: Scope,
  e: Of<"coalesce">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // COALESCE(a, b, …) (grammar.md §51): each argument resolves in the same agg context (an
  // aggregate argument is legal wherever an aggregate is), and the argument types unify to
  // one common type exactly like CASE's result arms.
  const args: RExpr[] = [];
  const argTypes: ResolvedType[] = [];
  for (const a of e.args) {
    const ra = resolve(scope, a, null, ag, params);
    args.push(ra.node);
    argTypes.push(ra.type);
  }
  // A host-registered argument type among others unifies by select_common_type (host-types.md
  // §5.3).
  let unified: ResolvedType | null = unifyHostInputs(
    scope,
    e.args,
    args,
    argTypes,
    commonType,
    "COALESCE",
    fixedMismatch("COALESCE types must be compatible"),
    ag,
    params,
  );
  if (unified === null) {
    adaptBpcharArms(
      e.args,
      args,
      argTypes,
      e.args.map((_, i) => i),
    );
    try {
      unified = unifyCaseTypes(argTypes, "COALESCE types must be compatible");
    } catch (err) {
      throw positionedAt(
        err,
        mismatchLocation(argTypes, e.args, (ts) => unifyCaseTypes(ts, "")),
      );
    }
  }
  // A mixed-width float COALESCE is f64: widen the f32 arguments (as CASE).
  if (unified.kind === "float") {
    args.forEach((a, i) => {
      args[i] = widenTo(a, argTypes[i]!, unified.ty);
    });
  }
  // A bare parameter argument takes COALESCE's unified scalar type. Each argument was initially
  // resolved without sibling context, so record the derived type now.
  const hint = unifiedParamType(unified);
  for (const a of e.args) {
    if (a.kind === "param") params.noteCol(a.index - 1, hint);
  }
  return {
    node: {
      kind: "coalesce",
      args,
      coerceDecimal: unified.kind === "decimal",
    },
    type: unified,
  };
}

function resolveGreatestLeastExpr(
  scope: Scope,
  e: Of<"greatestLeast">,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // GREATEST/LEAST(a, b, …) (grammar.md §52): each argument resolves in the same agg context,
  // and the argument types unify to one common ORDERABLE type. The winner is chosen by that
  // type's total order at eval, so — unlike CASE/COALESCE, which never compare — the common
  // type must actually be comparable and mixed-width floats must be widened (numeric promote,
  // float widths to the widest, other families structural); a non-orderable common type
  // (json/jsonpath) or an incomparable pair is rejected by classifyComparable HERE, never
  // silently mis-ordered by valueCmp's cross-family totality fallback.
  const name = e.greatest ? "greatest" : "least";
  const resolved = e.args.map((a) => resolve(scope, a, null, ag, params));
  const types = resolved.map((r) => r.type);
  let unified: ResolvedType | null;
  {
    const nodes = resolved.map((r) => r.node);
    // A host-registered argument type among others unifies by select_common_type (host-types.md
    // §5.3).
    unified = unifyHostInputs(
      scope,
      e.args,
      nodes,
      types,
      commonType,
      name.toUpperCase(),
      fixedMismatch(`${name.toUpperCase()} types must be compatible`),
      ag,
      params,
    );
    if (unified === null) {
      adaptBpcharArms(
        e.args,
        nodes,
        types,
        e.args.map((_, i) => i),
      );
    }
    for (let i = 0; i < resolved.length; i++) {
      resolved[i] = { node: nodes[i]!, type: types[i]! };
    }
  }
  if (unified === null) {
    try {
      unified = unifyCaseTypes(types, `${name.toUpperCase()} types must be compatible`);
    } catch (err) {
      throw positionedAt(
        err,
        mismatchLocation(types, e.args, (ts) => unifyCaseTypes(ts, "")),
      );
    }
  }
  classifyComparable(unified, unified);
  // A bare parameter takes the unified scalar type (like CASE/COALESCE — grammar.md §42).
  const hint = unifiedParamType(unified);
  for (const a of e.args) {
    if (a.kind === "param") params.noteCol(a.index - 1, hint);
  }
  // A mixed-width float set unifies to f64; widen the f32 arguments (an ordinary cast, whose
  // cost stays observable) so the comparator sees one width.
  const args = resolved.map((r) =>
    unified.kind === "float" ? widenTo(r.node, r.type, unified.ty) : r.node,
  );
  // Text / text[] arguments derive one comparison collation (42P21/42P22 on conflict — §52).
  let collation: Collation | null = null;
  if (rtCollatable(unified)) {
    let deriv: Deriv = { kind: "none" };
    for (const a of e.args) deriv = combineDeriv(deriv, deriveCollation(scope, a));
    collation = resolveDeriv(scope.catalog, deriv);
  }
  return {
    node: {
      kind: "greatestLeast",
      args,
      coerceDecimal: unified.kind === "decimal",
      greatest: e.greatest,
      collation,
    },
    type: unified,
  };
}

// resolveCollationName resolves a collation NAME to its table (spec/design/collation.md §1). C is the
// built-in byte / code-point order → null (the unchanged fast path); any other name resolves through
// the reference-only read path (the database's resolved set, then the binary's vendored set), else
// 42704.
export function resolveCollationName(catalog: Engine, name: string): Collation | null {
  if (name === "C") return null;
  const c = catalog.resolveCollationByName(name);
  if (c === undefined) {
    throw engineError("undefined_object", `collation "${name}" does not exist`);
  }
  return c;
}

// A text expression's collation derivation (spec/design/collation.md §1, PG's rules). "none" = no
// collation (a non-text expr or a bare literal); "implicit" = a column's frozen collation (C counts
// as a distinct implicit collation); "explicit" = an explicit COLLATE; "indeterminate" = two
// different implicit collations met — 42P22 when consumed; it dominates an implicit neighbour.
// "conflicted" = a collatable column whose inputs settled to NO collation (PostgreSQL's InvalidOid —
// a UNION ALL / VALUES column over conflicting implicit collations, or a derived column over an
// indeterminate body output): it yields to any neighbour, but consuming it alone is 42P22.
// Each derivation carries a location (spec/design/error-fields.md §10.2): an implicit or explicit one
// the reference or COLLATE keyword it came from, an indeterminate one the input that brought the
// second implicit collation (undefined when it reached here through a derived relation).
export type Deriv =
  | { kind: "none" }
  | { kind: "implicit"; name: string; loc?: SrcLoc }
  | { kind: "explicit"; name: string; loc?: SrcLoc }
  | { kind: "indeterminate"; loc?: SrcLoc }
  | { kind: "conflicted" };

// deriveCollation derives the collation + derivation level of a (text) expression subtree. A
// COLLATE is explicit; a column reference is implicit (its frozen collation, C if none); ||
// combines its operands. Every other text-valued node carries its inputs' collation, PostgreSQL's
// general rule: a scalar function whose catalog result is text (functionResultCollatable), a cast
// to text, the CASE results, COALESCE / GREATEST / LEAST, an input-typed aggregate or window
// function (aggResultCollatable), and a scalar subquery (its output column, implicit). A host
// function, aggregate or operator does so by its declared result type (collation.md §1 "Function
// results"): when a host registration the call can resolve to (its name and arity, or its symbol)
// returns a collatable type. A literal and every other shape derive none (no collation — takes a
// neighbour's). A persisted index expression's scope (storageCollation) keeps the earlier rule
// (column, COLLATE, ||).
export function deriveCollation(scope: Scope, e: Expr): Deriv {
  if (e.kind === "collate") return { kind: "explicit", name: e.collation, loc: e.loc };
  if (e.kind === "column") return columnDeriv(scope, () => scope.resolveBare(e.name), e.loc);
  if (e.kind === "qualifiedColumn") {
    return columnDeriv(scope, () => scope.resolveQualified(e.qualifier, e.name), e.loc);
  }
  if (e.kind === "fieldAccess") {
    const c = wholeRowFieldColumn(scope, e);
    if (c !== null) return columnDeriv(scope, () => scope.wholeRowField(e)!, undefined);
  }
  if (
    e.kind === "binary" &&
    (e.op === "concat" ||
      (!scope.storageCollation &&
        (hostRegistryOf(scope)?.operatorResultCollatable(
          // A generic infix operator (grammar.md §4) resolves only to host operators, by its symbol.
          e.op === "generic" ? e.symbol! : binaryOpSymbol(e.op),
        ) ??
          false)))
  ) {
    return combineDeriv(deriveCollation(scope, e.lhs), deriveCollation(scope, e.rhs));
  }
  if (
    e.kind === "funcCall" &&
    !e.star &&
    (e.filter ?? null) === null &&
    (e.over ?? null) === null &&
    (e.overName ?? null) === null &&
    (e.withinGroup ?? null) === null &&
    !scope.storageCollation &&
    (functionResultCollatable(reservedOf(scope), e.name) ||
      (hostRegistryOf(scope)?.functionResultCollatable(e.name, e.args.length) ?? false))
  ) {
    return combineDerivs(scope, e.args);
  }
  if (scope.storageCollation) return { kind: "none" };
  // A cast to text / text[] keeps its operand's derivation (a non-collatable operand derives none);
  // a varchar(n) length coercion is a node of its own (PostgreSQL), so it combines like a function
  // and a conflicted operand yields.
  if (e.kind === "cast") {
    const snap = scope.catalog.typeCatalogSnap();
    let collatable = castTargetCollatable(e.typeName);
    let domainCollation: string | null = null;
    if (!collatable && isDomainCastTarget(snap, e.typeName)) {
      try {
        const er = eraseDecl(snap, e.typeName, null);
        collatable = er !== null && castTargetCollatable(er.typeName);
        domainCollation = er?.collation ?? null;
      } catch {
        collatable = false;
      }
    }
    if (!collatable) return { kind: "none" };
    const d = deriveCollation(scope, e.inner);
    if (domainCollation !== null && d.kind !== "explicit")
      return { kind: "implicit", name: domainCollation, loc: e.loc };
    return e.typeMod !== null ? combineDeriv({ kind: "none" }, d) : d;
  }
  // CASE combines its results only — never the simple-CASE operand or a WHEN condition.
  if (e.kind === "case") {
    let d: Deriv = { kind: "none" };
    for (const w of e.whens) d = combineDeriv(d, deriveCollation(scope, w.result));
    if (e.els !== null) d = combineDeriv(d, deriveCollation(scope, e.els));
    return d;
  }
  if (e.kind === "coalesce" || e.kind === "greatestLeast" || e.kind === "nullIf")
    return combineDerivs(scope, e.args);
  // ARRAY[e1, …] combines its elements, like a function's arguments (collation.md §1 "A text[]
  // carries its elements' collation").
  if (e.kind === "array") return combineDerivs(scope, e.elements);
  // A subscript or slice carries its array's collation (the subscripts are integers).
  if (e.kind === "subscript") return combineDeriv({ kind: "none" }, deriveCollation(scope, e.base));
  if (e.kind === "funcCall") {
    // An input-typed aggregate / window function (min/max, lag/lead/first_value/…): its value
    // arguments. FILTER and an in-aggregate ORDER BY contribute nothing.
    if (
      !e.star &&
      (e.withinGroup ?? null) === null &&
      (aggResultCollatable(reservedOf(scope), e.name) ||
        (hostRegistryOf(scope)?.aggregateResultCollatable(e.name, e.args.length) ?? false))
    ) {
      return combineDerivs(scope, e.args);
    }
    // An ordered-set aggregate returning its key's type (mode / percentile_disc): the one key.
    const wg = e.withinGroup ?? null;
    const lname = e.name;
    if (wg !== null && (lname === "mode" || lname === "percentile_disc")) {
      if (wg.length === 0) return { kind: "none" };
      return combineDeriv({ kind: "none" }, orderKeyDeriv(scope, wg[0]!));
    }
    return { kind: "none" };
  }
  // A scalar subquery: its output column's collation, recorded when resolve planned it, located at
  // that column's expression (spec/design/error-fields.md §10.2).
  if (e.kind === "scalarSubquery" || e.kind === "arraySubquery") {
    return scope.subqueryDerivs.get(e.query)?.deriv ?? { kind: "none" };
  }
  return { kind: "none" };
}

// castTargetCollatable reports whether a cast's target type name is collatable — text (any of its
// spellings, varchar(n) included) or an array of text.
function castTargetCollatable(name: string): boolean {
  const t = scalarTypeFromName(name.endsWith("[]") ? name.slice(0, -2) : name);
  return t !== undefined && isTextLike(t);
}

// combineDerivs combines the derivations of a node's inputs, starting from none — so a lone
// conflicted input yields (PostgreSQL gives such a node its default collation).
export function combineDerivs(scope: Scope, args: Expr[]): Deriv {
  let d: Deriv = { kind: "none" };
  for (const a of args) d = combineDeriv(d, deriveCollation(scope, a));
  return d;
}

// Typmod is a query output column's type modifier (spec/design/create-table-as.md §2): the
// numeric(p,s) precision and scale, the varchar(n) length, or the timestamp precision / interval
// qualifier and precision, that a `CREATE TABLE … AS` column keeps. All null is no typmod. Only a
// decimal, text, timestamp, timestamptz, or interval scalar carries one; for an array of one it is
// the element's typmod (array.md §13). `host` is a host type's typmod (host-types.md §2.5) — of a
// host scalar, or of an array's host element; a catalog column, field or domain carries it in its type
// (the host Type's `typmod`), so typmodOfColumn reads it from there.
export type Typmod = {
  decimal: DecimalTypmod | null;
  varcharLen: number | null;
  temporal: TemporalTypmod | null;
  host: number | null;
};

// TYPMOD_NONE is no typmod. Typmods are never mutated, so it is shared.
export const TYPMOD_NONE: Typmod = { decimal: null, varcharLen: null, temporal: null, host: null };

// typmodOfColumn is a column's declared typmod (a catalog column, or a synthetic one that recorded
// its body's). A composite field (PostgreSQL's FieldSelect keeps its typmod) has the same shape.
export function typmodOfColumn(col: {
  type: Type;
  decimal: DecimalTypmod | null;
  varcharLen: number | null;
  temporal: TemporalTypmod | null;
}): Typmod {
  return {
    decimal: col.decimal,
    varcharLen: col.varcharLen,
    temporal: col.temporal,
    host: hostTypmodOf(col.type),
  };
}

// A projected column keeps its declaration independently of its expression's erased type
// (create-table-as.md §2). An ordinary typmod carries no domain.
export type OutputDecl = Typmod & { domain?: DomainUse | null };

export function outputDeclOfColumn(
  c: Parameters<typeof typmodOfColumn>[0] & { domain?: DomainUse | null },
): OutputDecl {
  return { ...typmodOfColumn(c), domain: c.domain ?? null };
}

export function deriveOutputDecl(scope: Scope, e: Expr): OutputDecl {
  switch (e.kind) {
    case "column":
    case "qualifiedColumn":
      try {
        const r =
          e.kind === "column"
            ? scope.resolveBare(e.name)
            : scope.resolveQualified(e.qualifier, e.name);
        return outputDeclOfColumn(scope.columnOf(r));
      } catch {
        return TYPMOD_NONE;
      }
    case "fieldAccess": {
      const c = wholeRowFieldColumn(scope, e);
      if (c !== null) return outputDeclOfColumn(c);
      const field = compositeOfExpr(scope, e.base)?.fields.find((f) => f.name === e.field);
      return field === undefined ? TYPMOD_NONE : outputDeclOfColumn(field);
    }
    case "collate":
      return deriveOutputDecl(scope, e.inner);
    case "cast":
    case "typedLiteral": {
      const snap = scope.catalog.typeCatalogSnap();
      if (isDomainCastTarget(snap, e.typeName)) {
        const element = e.typeName.endsWith("[]");
        const name = element ? e.typeName.slice(0, -2) : e.typeName;
        return { ...typmodOfColumn(snap.domain(name)!), domain: { name, element } };
      }
      break;
    }
  }
  const { decimal, varcharLen, temporal, host } = deriveTypmod(scope, e);
  return { decimal, varcharLen, temporal, host };
}

export function commonOutputDecl(inputs: OutputDecl[]): OutputDecl {
  const d = inputs[0]?.domain;
  return {
    ...commonTypmod(inputs),
    domain: d != null && inputs.every((t) => domainUseEqual(d, t.domain)) ? d : null,
  };
}

// typmodEqual reports whether two typmods are the same.
export function typmodEqual(a: Typmod, b: Typmod): boolean {
  const decEq =
    a.decimal === null || b.decimal === null
      ? a.decimal === b.decimal
      : a.decimal.precision === b.decimal.precision && a.decimal.scale === b.decimal.scale;
  const tempEq =
    a.temporal === null || b.temporal === null
      ? a.temporal === b.temporal
      : a.temporal.fields === b.temporal.fields && a.temporal.precision === b.temporal.precision;
  return decEq && tempEq && a.varcharLen === b.varcharLen && a.host === b.host;
}

// commonTypmod is the common typmod of several inputs (PostgreSQL's select_common_typmod, and
// exprTypmod for CASE / COALESCE / GREATEST / LEAST): their typmod when every input has the same one,
// else none. Each typmod kind belongs to its own types, so equal typmods mean one type family.
export function commonTypmod(inputs: Typmod[]): Typmod {
  if (inputs.length === 0) return TYPMOD_NONE;
  const first = inputs[0]!;
  return inputs.every((t) => typmodEqual(t, first)) ? first : TYPMOD_NONE;
}

// deriveTypmod is the typmod an expression keeps (spec/design/create-table-as.md §2, PostgreSQL's
// exprTypmod): a column reference keeps its column's, a cast to numeric(p,s) / varchar(n) has the
// cast's, a COLLATE keeps its operand's, CASE (with an ELSE), COALESCE, GREATEST, and LEAST keep their
// inputs' common typmod, a scalar subquery keeps its output column's, and a composite field selection
// keeps the field's. Every other expression — an operator, a function, an aggregate, a literal, a
// parameter, a cast without a typmod — has none.
export function deriveTypmod(scope: Scope, e: Expr): Typmod {
  switch (e.kind) {
    case "column":
      return columnTypmod(scope, () => scope.resolveBare(e.name));
    case "qualifiedColumn":
      return columnTypmod(scope, () => scope.resolveQualified(e.qualifier, e.name));
    case "collate":
      return deriveTypmod(scope, e.inner);
    // A cast to T(m) or T(m)[] has m (for an array, its element typmod — array.md §13).
    case "cast": {
      if (e.typeMod === null) return TYPMOD_NONE;
      const base = e.typeName.endsWith("[]") ? e.typeName.slice(0, -2) : e.typeName;
      const h = hostTypeNamed(hostRegistryOf(scope), base);
      if (h !== null) {
        // A host type's typmod is its typmod_in's (host-types.md §2.5); a built-in with no scalar
        // member's, its codec's (time(p)).
        if (h.preloaded()) {
          try {
            return { ...h.declTypmod(e.typeMod), host: null };
          } catch {
            return TYPMOD_NONE;
          }
        }
        if (!h.hasTypmod()) return TYPMOD_NONE;
        try {
          return { ...TYPMOD_NONE, host: hostTypmodIn(h, e.typeMod) };
        } catch {
          return TYPMOD_NONE;
        }
      }
      try {
        const [, decimal, varcharLen, temporal] = resolveTypeAndTypmod(base, e.typeMod);
        return { decimal, varcharLen, temporal, host: null };
      } catch {
        return TYPMOD_NONE;
      }
    }
    // An element or slice of an array keeps the array's element typmod, and ARRAY[…] the typmod
    // every element has (PostgreSQL's exprTypmod — array.md §13).
    case "subscript":
      return deriveTypmod(scope, e.base);
    case "array":
      return commonTypmod(e.elements.map((x) => deriveTypmod(scope, x)));
    case "case":
      // CASE without an ELSE can yield a NULL of no typmod (PostgreSQL returns none).
      if (e.els === null) return TYPMOD_NONE;
      return commonTypmod([
        deriveTypmod(scope, e.els),
        ...e.whens.map((w) => deriveTypmod(scope, w.result)),
      ]);
    case "coalesce":
    case "greatestLeast":
      return commonTypmod(e.args.map((a) => deriveTypmod(scope, a)));
    // NULLIF returns its first argument, so it keeps that argument's typmod (PostgreSQL's
    // exprTypmod); an integer `a` widened to decimal has none, as integers carry none.
    case "nullIf":
      return deriveTypmod(scope, e.args[0]!);
    case "scalarSubquery":
    case "arraySubquery":
      // A scalar subquery: its output column's typmod, recorded when resolve planned it.
      return scope.subqueryDerivs.get(e.query)?.typmod ?? TYPMOD_NONE;
    case "fieldAccess": {
      const c = wholeRowFieldColumn(scope, e);
      if (c !== null) return typmodOfColumn(c);
      const field = compositeOfExpr(scope, e.base)?.fields.find((f) => f.name === e.field);
      return field === undefined ? TYPMOD_NONE : typmodOfColumn(field);
    }
    default:
      return TYPMOD_NONE;
  }
}

// wholeRowFieldColumn is the column a field of a whole-row reference is (Scope.wholeRowField), or null
// when e is none or does not resolve.
function wholeRowFieldColumn(scope: Scope, e: Expr): Column | null {
  try {
    const r = scope.wholeRowField(e);
    return r === null ? null : scope.columnOf(r);
  } catch {
    return null;
  }
}

// columnTypmod is the typmod of a column reference, none if it does not resolve.
function columnTypmod(scope: Scope, resolve: () => Resolved): Typmod {
  try {
    return typmodOfColumn(scope.columnOf(resolve()));
  } catch {
    return TYPMOD_NONE;
  }
}

// compositeOfExpr is the catalog composite type of an expression whose type is statically a named
// composite and whose fields' typmods are known: a composite column, a composite field of one, or a
// cast to a composite. undefined for any other expression (its fields' typmods are then not tracked).
export function compositeOfExpr(scope: Scope, e: Expr): CompositeType | undefined {
  const named = (ty: Type): CompositeType | undefined =>
    ty.kind === "composite" ? scope.catalog.compositeType(ty.name) : undefined;
  const ofColumn = (resolve: () => Resolved): CompositeType | undefined => {
    let col: Column;
    try {
      col = scope.columnOf(resolve());
    } catch {
      return undefined;
    }
    return named(col.type);
  };
  switch (e.kind) {
    case "column":
      return ofColumn(() => scope.resolveBare(e.name));
    case "qualifiedColumn":
      return ofColumn(() => scope.resolveQualified(e.qualifier, e.name));
    case "fieldAccess": {
      const c = wholeRowFieldColumn(scope, e);
      if (c !== null) return named(c.type);
      const field = compositeOfExpr(scope, e.base)?.fields.find((f) => f.name === e.field);
      return field === undefined ? undefined : named(field.type);
    }
    case "cast":
      return e.typeMod === null ? scope.catalog.compositeType(e.typeName) : undefined;
    default:
      return undefined;
  }
}

// orderKeyDeriv is the derivation of an ORDER BY / WITHIN GROUP key: a trailing COLLATE is
// explicit, else the key expression's (or bare / qualified column's) own derivation.
export function orderKeyDeriv(scope: Scope, key: OrderKey): Deriv {
  if (key.collation !== null && key.collation !== undefined) {
    return { kind: "explicit", name: key.collation };
  }
  if (key.expr !== null && key.expr !== undefined) return deriveCollation(scope, key.expr);
  const q = key.qualifier;
  if (q !== null && q !== undefined && q !== "") {
    return columnDeriv(scope, () => scope.resolveQualified(q, key.column), key.loc);
  }
  return columnDeriv(scope, () => scope.resolveBare(key.column), key.loc);
}

// aggResultCollatable reports whether an aggregate / window function's result is its input's type,
// so it carries its value arguments' collation (spec/design/collation.md §1 "Aggregates and window
// functions"): read from reserved tier t — an aggregate or window-only function whose result is
// same_as_input. A non-text argument derives nothing, so sum/avg over numbers are unaffected.
function aggResultCollatable(t: ReservedTier, name: string): boolean {
  return (
    t.aggregateRows(name).some((a) => a.result === "same_as_input") ||
    t.windowRows(name).some((w) => w.result === "same_as_input")
  );
}

// noteSubqueryDeriv records a scalar subquery's output-column derivation on the scope it was
// resolved against (Scope.subqueryDerivs), as the subquery expression derives it (collation.md §1
// "Scalar subqueries"): a body collation, explicit or implicit, is implicit outside; a conflicted
// or indeterminate body output makes the subquery indeterminate. The output column's typmod rides
// along unchanged (create-table-as.md §2).
function noteSubqueryDeriv(scope: Scope, q: QueryExpr, body: Deriv, typmod: Typmod): void {
  scope.subqueryDerivs.set(q, { deriv: subqueryOutputDeriv(body), typmod });
}

// subqueryOutputDeriv is a subquery output column's derivation as seen from outside it
// (collation.md §1): implicit for a body collation, none for none, indeterminate for a conflicted
// or indeterminate body output.
function subqueryOutputDeriv(body: Deriv): Deriv {
  switch (body.kind) {
    case "implicit":
    case "explicit":
      return { kind: "implicit", name: body.name, loc: body.loc };
    case "none":
      return { kind: "none" };
    default:
      return { kind: "indeterminate" };
  }
}

// membershipCollation is the comparison collation of `lhs IN / op ANY|ALL (SELECT …)`
// (spec/design/collation.md §1): the left operand's derivation combined with the body column's,
// which is implicit outside the subquery. A conflict is 42P22. null for a non-collatable or
// row-valued comparison.
function membershipCollation(
  scope: Scope,
  lhs: Expr,
  lt: ResolvedType,
  elem: ResolvedType,
  rowValued: boolean,
  plan: QueryPlan,
): Collation | null {
  if (rowValued || !rtCollatable(lt) || !rtCollatable(elem)) return null;
  const d = combineDeriv(
    deriveCollation(scope, lhs),
    subqueryOutputDeriv(queryPlanColumnDerivs(plan)[0]!),
  );
  return resolveDeriv(scope.catalog, d);
}

// sortTargetCollation is the collation a sort / grouping target sorts under (collation.md §1 "A
// sort or grouping target must not be indeterminate"): a key expression combining two different
// implicit collations is 42P21 here, at plan time (PostgreSQL's parse-time check), while a key that
// only reads a conflicted column stays 42P22 at resolveDeriv.
export function sortTargetCollation(catalog: Engine, d: Deriv): Collation | null {
  rejectIndeterminateTarget(d);
  return resolveDeriv(catalog, d);
}

// rejectIndeterminateTarget is 42P21 for an indeterminate sort / grouping target (see
// sortTargetCollation).
export function rejectIndeterminateTarget(d: Deriv): void {
  if (d.kind === "indeterminate") {
    throw engineError("collation_mismatch", "collation mismatch between implicit collations")
      .hinted(COLLATION_IMPLICIT_MISMATCH)
      .withPosition(d.loc);
  }
}

// functionResultCollatable reports whether a scalar function's result carries its arguments'
// collation (spec/design/collation.md §1 "Function results"): read from reserved tier t — any
// kind = "function" overload whose result is text, text[], or anyarray. A non-collatable argument
// derives no collation, so an overload taking only non-text arguments (the range lower/upper,
// array_append over i32[]) contributes nothing.
function functionResultCollatable(t: ReservedTier, name: string): boolean {
  return t
    .functionRows(name)
    .some(
      (o) =>
        o.result === "text" ||
        o.result === "text[]" ||
        o.result === "anyarray" ||
        o.result === "anycompatiblearray",
    );
}

// commonCollation is the common collation of one set-operation / VALUES output column
// (spec/design/collation.md §1 "Set operations", PostgreSQL's select_common_collation): the inputs
// combine like an operator's operands (two different explicit collations are 42P21). Two different
// implicit collations — or an indeterminate input — conflict: noneOk (UNION ALL, VALUES) settles the
// column to "conflicted", otherwise it is 42P21 now. An explicit result becomes the column's IMPLICIT
// collation (a reference to the output column is a plain column reference).
export function commonCollation(inputs: Deriv[], noneOk: boolean): Deriv {
  let d: Deriv = { kind: "none" };
  for (const x of inputs) d = combineDeriv(d, x);
  if (d.kind === "explicit") return { kind: "implicit", name: d.name, loc: d.loc };
  if (d.kind === "indeterminate") {
    if (noneOk) return { kind: "conflicted" };
    const names: string[] = [];
    for (const x of inputs) {
      if (x.kind === "implicit") names.push(x.name);
    }
    const msg =
      names.length >= 2 && names[0] !== names[1]
        ? `collation mismatch between implicit collations "${names[0]}" and "${names[1]}"`
        : "collation mismatch between implicit collations";
    throw engineError("collation_mismatch", msg)
      .hinted(COLLATION_IMPLICIT_MISMATCH)
      .withPosition(d.loc);
  }
  return d;
}

// columnDeriv is the implicit derivation of a resolved column reference written at loc: a text
// column carries its frozen collation (C → "C", a distinct implicit collation); a non-text or
// unresolvable reference is "none".
export function columnDeriv(scope: Scope, resolve: () => Resolved, loc?: SrcLoc): Deriv {
  let col: Column;
  try {
    col = scope.columnOf(resolve());
  } catch {
    return { kind: "none" };
  }
  const d = catColumnDeriv(col);
  return d.kind === "implicit" ? { kind: "implicit", name: d.name, loc } : d;
}

// catColumnDeriv is a column's derivation: implicit for a text / text[] column (its frozen
// collation, C if none), unless it is a synthetic relation's column whose body output derived no collation
// (Column.noCollation) or settled to none over a conflict (Column.collationConflict —
// spec/design/collation.md §1 "Derived relations").
export function catColumnDeriv(col: Column): Deriv {
  if (!typeIsCollatable(col.type)) return { kind: "none" };
  if (col.noCollation === true) return { kind: "none" };
  if (col.collationConflict === true) return { kind: "conflicted" };
  return { kind: "implicit", name: col.collation ?? "C" };
}

// columnCollation is the concrete collation a sort over a bare column reference uses absent an
// explicit COLLATE: the column's derivation resolved (null = byte order).
export function columnCollation(scope: Scope, r: Resolved): Collation | null {
  return resolveDeriv(scope.catalog, catColumnDeriv(scope.columnOf(r)));
}

// combineDeriv combines two operands' derivations (spec/design/collation.md §1/§7, PG's rules).
// Explicit dominates; two DIFFERENT explicit collations conflict eagerly (42P21); two different
// implicit collations yield "indeterminate" (deferred to 42P22 on use); explicit resolves it.
// a is the state so far and b the next input, PostgreSQL's merge_collation_state: a stronger input
// brings its own location, an equal one keeps the state's, and two different implicit collations
// record b's location — the input that brought the second (spec/design/error-fields.md §10.2). The
// explicit conflict is located at b's COLLATE.
export function combineDeriv(a: Deriv, b: Deriv): Deriv {
  // A conflicted (no-collation) input yields to anything — PostgreSQL's InvalidOid strength.
  if (a.kind === "conflicted") return b;
  if (b.kind === "conflicted") return a;
  if (a.kind === "explicit" && b.kind === "explicit") {
    if (a.name !== b.name) {
      throw engineError(
        "collation_mismatch",
        `collation mismatch between explicit collations "${a.name}" and "${b.name}"`,
      )
        .noHint()
        .withPosition(b.loc);
    }
    return a;
  }
  if (a.kind === "explicit") return a;
  if (b.kind === "explicit") return b;
  if (a.kind === "indeterminate") return a;
  if (b.kind === "indeterminate") return b;
  if (a.kind === "implicit" && b.kind === "implicit") {
    return a.name === b.name ? a : { kind: "indeterminate", loc: b.loc };
  }
  if (a.kind === "implicit") return a;
  return b;
}

// resolveDeriv resolves a derivation to the concrete collation a comparison / ORDER BY uses. "none"
// and C → null (byte order, the fast path); a loaded name → its table (42704 if it vanished);
// "indeterminate" / "conflicted" → 42P22 (the collation is required but ambiguous).
export function resolveDeriv(catalog: Engine, d: Deriv): Collation | null {
  if (d.kind === "indeterminate" || d.kind === "conflicted") {
    throw engineError(
      "indeterminate_collation",
      "could not determine which collation to use for string comparison",
    ).hinted(INDETERMINATE_COLLATION);
  }
  if (d.kind === "implicit" || d.kind === "explicit") {
    return resolveCollationName(catalog, d.name);
  }
  return null;
}

// collatedCmp compares two non-NULL text values under a loaded collation (spec/design/collation.md
// §6/§7): order by the UCA sort keys, whose memcmp order IS the collation order. The caller charges
// the collate cost and handles NULLs. Returns <0, 0, >0.
export function collatedCmp(coll: Collation, a: string, b: string): number {
  return cmpBytes(collationSortKey(coll, a), collationSortKey(coll, b));
}

// collatedArrayCmp is arrayTotalCmp over two text[] values with their text elements compared under
// coll (spec/design/collation.md §1, array.md §5). Each walked pair of present elements charges
// collate per code point of both (collation.md §11) when m is non-null — the comparison operators and
// GREATEST/LEAST; the unmetered sort/min/max paths pass null. A NULL element or the array shape
// decides without a charge. codePointCount counts code points (NOT s.length — the UTF-16 trap).
export function collatedArrayCmp(
  coll: Collation,
  a: ArrayShape,
  b: ArrayShape,
  m: Meter | null,
): number {
  const n = Math.min(a.elements.length, b.elements.length);
  for (let i = 0; i < n; i++) {
    const x = a.elements[i]!;
    const y = b.elements[i]!;
    const xn = x.kind === "null";
    const yn = y.kind === "null";
    if (xn && yn) continue;
    if (xn) return 1; // NULL sorts last
    if (yn) return -1;
    const pair = stringPair(x, y);
    if (pair === null) {
      throw new Error("BUG: a collated array comparison walks only text / bpchar elements");
    }
    const [xs, ys] = pair;
    if (m !== null) {
      m.charge(COSTS.collate * BigInt(codePointCount(xs) + codePointCount(ys)));
      m.guard();
    }
    const c = collatedCmp(coll, xs, ys);
    if (c !== 0) return c;
  }
  return arrayShapeCmp(a, b);
}

// collatedSortKey is a collated sort's decoration for one value (spec/design/collation.md §8): a text
// value's UCA sort key, a text[] value's collated array key (encoding.md §2.14 — memcmp-ordered
// exactly like collatedArrayCmp), null for NULL. An unmapped code point is 0A000.
export function collatedSortKey(coll: Collation, v: Value): Uint8Array | null {
  if (v.kind === "text") return collationSortKey(coll, v.text);
  // A bpchar sorts by its stripped value (bpchar.md §4).
  if (v.kind === "bpchar") return collationSortKey(coll, bpcharTrim(v.text));
  if (v.kind === "array") return encodeArrayKey("text", v, coll);
  return null;
}

// collatedOrValueCmp compares two non-NULL values under coll when it is set and they are text or
// text[] (unmetered), else by the value order — the min/max fold and the hypothetical-set key
// comparison.
export function collatedOrValueCmp(coll: Collation | null, a: Value, b: Value): number {
  if (coll !== null) {
    const pair = stringPair(a, b);
    if (pair !== null) return collatedCmp(coll, pair[0], pair[1]);
    if (a.kind === "array" && b.kind === "array") return collatedArrayCmp(coll, a, b, null);
  }
  return valueCmp(a, b);
}

// resolveBinary resolves a binary operator, host operators included (host_resolve.ts).
export function resolveBinary(
  scope: Scope,
  op: BinaryOp,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  return resolveBinaryWithHosts(scope, op, lhs, rhs, ag, params);
}

// resolveBuiltinBinary is the built-in resolution of a binary operator.
export function resolveBuiltinBinary(
  scope: Scope,
  op: BinaryOp,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  switch (op) {
    case "tilde":
      return resolveRegexExpr(
        scope,
        { kind: "regex", lhs, rhs, negated: false, insensitive: false, similar: false },
        ag,
        params,
      );
    case "add":
    case "sub":
    case "mul":
    case "div":
    case "mod": {
      // Two untyped operands (a string literal or NULL each) match several arithmetic operators
      // and none is best: PostgreSQL's 42725 (error-fields.md §11.7).
      if (isUnknownLiteral(lhs) && isUnknownLiteral(rhs)) {
        throw ambiguousOperator(binaryOpSymbol(op), true);
      }
      // jsonb `-` is the delete operator (json-sql-functions.md §1, J6), NOT arithmetic — its right
      // operand is a key/index/keys, never an arithmetic value. Peek the LHS type; a jsonb LHS with
      // `-` routes to the delete resolver. (Only `-` has a jsonb meaning; `+ * / %` over a jsonb
      // operand fall through and 42804 in the numeric path.)
      //
      // A non-adaptable LHS resolves with no hint either way, so the peek's resolution is the operand
      // pair's: resolving it a second time would double the work at every level of an `a - b - c …`
      // chain (cost.md §7). An adaptable LHS (a literal / `$N`) is a leaf.
      let peeked: { node: RExpr; type: ResolvedType } | null = null;
      if (op === "sub") {
        const peek = resolve(scope, lhs, null, ag, params);
        if (rtIsJsonb(peek.type)) {
          const r = resolveJsonbDelete(scope, false, rhs, peek.node, ag, params);
          // Chosen by the operand type alone, at no coercion cost: the cost a nested operator left
          // while the right operand resolved is not this operator's (resolveBinaryWithHosts).
          params.operatorCost = 0;
          return r;
        }
        if (!isAdaptableOperand(lhs)) peeked = peek;
      }
      // `timestamp[tz] + 'lit'` and `'lit' + timestamp[tz]` (types.md §6): the only `+` over a
      // timestamp takes an interval, so the string literal adapts to INTERVAL, as PostgreSQL
      // resolves the unknown literal (`-` keeps the sibling's type: `ts - '2023-01-01'` is a
      // timestamp difference). The non-literal side resolves first, once: a non-timestamp LHS is
      // reused as the pair's peeked LHS; a non-timestamp RHS is paired with the literal here.
      let pre: { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType } | null = null;
      const isStr = (e: Expr) => e.kind === "literal" && e.literal.kind === "text";
      if (op === "add" && isStr(lhs) !== isStr(rhs)) {
        const litIsLhs = isStr(lhs);
        const lit = litIsLhs ? lhs : rhs;
        const other = litIsLhs ? rhs : lhs;
        if (!isAdaptableOperand(other)) {
          const o = resolve(scope, other, null, ag, params);
          if (rtIsTimestamp(o.type) || rtIsTimestamptz(o.type) || rtIsTime(o.type)) {
            const l = reResolveUnder(scope, lit, INTERVAL_RT, null, ag, params);
            pre = litIsLhs
              ? { rl: l.node, lt: l.type, rr: o.node, rt: o.type }
              : { rl: o.node, lt: o.type, rr: l.node, rt: l.type };
          } else if (!litIsLhs) {
            peeked = o;
          } else if (o.type.kind === "host" && o.type.t.inline && o.type.t.selectLiteral) {
            // A string-native built-in with no scalar member (interval) reads the literal by its
            // input, as its scalar's context did (builtin-registration.md §3.6 item 5).
            const l = reResolveUnder(scope, lit, o.type, null, ag, params);
            pre = { rl: l.node, lt: l.type, rr: o.node, rt: o.type };
          } else {
            const l = resolve(scope, lit, ctxOf(o.type), ag, params);
            pre = { rl: l.node, lt: l.type, rr: o.node, rt: o.type };
          }
        }
      }
      // Arithmetic is overloaded across integer and decimal. Resolve the operand pair (a numeric
      // literal keeps PostgreSQL's type, resolveOperatorOperands), then pick the family: both
      // integer → the integer pair's registration; at least one decimal → decimal arithmetic (the
      // integer operand widens at eval); a text/boolean operand has no operator, 42883.
      const p =
        pre !== null
          ? pre
          : peeked !== null
            ? resolveOperatorOperandsWithLhs(scope, peeked, rhs, ag, params)
            : resolveOperatorOperands(scope, lhs, rhs, ag, params);
      // The operator matcher chooses among the symbol's operators (builtin-registration.md §7 step 6c
      // item 3): the integer, decimal and float pairs, the temporal pairs, interval scaling and the
      // range set operations (`+` union, `-` difference, `*` intersection).
      return resolveArithmeticOperator(scope, op, p.rl, p.lt, p.rr, p.rt, params);
    }
    case "bitAnd":
    case "bitOr":
    case "bitXor": {
      // The integer bitwise operators (functions.md §2.1), operands typed as an arithmetic pair's.
      if (isUnknownLiteral(lhs) && isUnknownLiteral(rhs)) {
        throw ambiguousOperator(binaryOpSymbol(op), true);
      }
      const p = resolveBitwiseOperands(scope, lhs, rhs, ag, params);
      return resolveArithmeticOperator(scope, op, p.rl, p.lt, p.rr, p.rt, params);
    }
    case "eq":
    case "ne":
    case "lt":
    case "gt":
    case "le":
    case "ge": {
      // Comparison is overloaded across families: integer×integer or text×text. Resolve the
      // operands (a literal adapts to its sibling; text literals stay text), then require
      // they be comparable — a mixed integer/text pair is 42804. The runtime comparison
      // (eq3/lt3/gt3) dispatches on the value kinds.
      //
      // `ROW(a, b) op (SELECT x, y …)` — a row constructor compared with a subquery is a ROW-VALUED
      // subquery (grammar.md §26): the body must have exactly as many columns as the row, and its
      // single row compares as an anonymous composite. Only this direction — a subquery on the left
      // stays a scalar subquery (42601 for >1 column), like PostgreSQL.
      let p: { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType };
      if (lhs.kind === "row" && rhs.kind === "scalarSubquery") {
        const l = resolve(scope, lhs, null, ag, params);
        const r = planRowSubquery(scope, rhs.query, lhs.fields.length, ag, params);
        const rr: RExpr = {
          kind: "subquery",
          plan: r.plan,
          attemptSafe: params.lastSubqueryAttemptSafe,
          subKind: "scalar",
          lhs: null,
          negated: false,
          rowValued: true,
        };
        p = floatOperands({ rl: l.node, lt: l.type, rr, rt: r.type });
      } else {
        p = floatOperands(
          reconcileHostComparison(
            scope,
            resolveComparisonOperands(scope, lhs, rhs, ag, params),
            params,
          ),
        );
      }
      comparableOrNoOperator(p.lt, binaryOpSymbol(op), p.rt);
      // A mixed-width float comparison is its own operator (float48eq), compared at f64 inside the
      // node (numericCmp) with no cast node.
      p = narrowExactFloatConstant(p);
      const [cl, cr] = promoteBpcharText(p.rl, p.lt, p.rr, p.rt);
      // Derive the comparison's collation (spec/design/collation.md §1/§7). Only a text×text or
      // text[]×text[] comparison is collatable; a COLLATE on a non-collatable operand was already
      // rejected 42804 at the collate node. Each operand's derivation (explicit COLLATE / implicit column collation / none)
      // is combined per PG's rules: two different EXPLICIT collations conflict (42P21); two different
      // IMPLICIT collations are indeterminate (42P22 when consumed here). Derived for ALL comparison
      // ops incl =/<> (PG raises regardless), even though =/<> ignore the collation at eval (byte
      // equality, §7).
      let collation: Collation | null = null;
      if (rtCollatable(p.lt) && rtCollatable(p.rt)) {
        const d = combineDeriv(deriveCollation(scope, lhs), deriveCollation(scope, rhs));
        collation = resolveDeriv(scope.catalog, d);
      }
      // The reserved comparison operator the matcher chooses (builtin-registration.md §7 step 6c item
      // 3); a type no comparison operator takes as written compares by its own order (D8).
      const node = comparisonOperatorNode(scope, op, cl, p.lt, cr, p.rt, params);
      (node as Extract<RExpr, { kind: "compare" }>).collation = collation;
      return { node, type: { kind: "bool" } };
    }
    case "concat":
      return resolveConcat(scope, lhs, rhs, ag, params);
    // The containment/overlap operators (@>/<@/&&, shared by arrays and ranges) and the five
    // range-only positional/adjacency operators (<</>>/&</&>/-|-) all dispatch here: the operand
    // type chooses the array axis (array-functions.md §10) or the range axis (range-functions.md §3).
    case "contains":
    case "containedBy":
    case "overlaps":
    case "strictlyLeft":
    case "strictlyRight":
    case "notExtendRight":
    case "notExtendLeft":
    case "adjacent":
      return resolveSetOp(scope, op, lhs, rhs, ag, params);
    case "generic":
      // Dispatched to resolveGenericOperator before here (it carries the operator's spelling).
      throw new Error("generic operator reached the built-in resolution");
    // The jsonb accessor operators (spec/design/json-sql-functions.md §1, J4).
    case "jsonGet":
    case "jsonGetText":
    case "jsonGetPath":
    case "jsonGetPathText":
      return resolveJsonAccess(scope, op, lhs, rhs, ag, params);
    // The jsonb key-existence operators (spec/design/json-sql-functions.md §1, J5).
    case "jsonHasKey":
      return resolveJsonHasKey(scope, "one", lhs, rhs, ag, params);
    case "jsonHasAnyKey":
      return resolveJsonHasKey(scope, "any", lhs, rhs, ag, params);
    case "jsonHasAllKeys":
      return resolveJsonHasKey(scope, "all", lhs, rhs, ag, params);
    // The jsonb delete-at-path operator `#-` (spec/design/json-sql-functions.md §1, J6). `||` and
    // `-` (delete) are dispatched by operand type in resolveConcat / the arithmetic arm.
    case "jsonDeletePath": {
      const rbase = reResolveUnder(scope, lhs, JSONB_RT, null, ag, params);
      if (!rtIsJsonb(rbase.type) && rbase.type.kind !== "null") {
        throw engineError(
          "undefined_function",
          `operator does not exist: ${rtName(rbase.type)} #- text[]`,
        );
      }
      return resolveJsonbDelete(scope, true, rhs, rbase.node, ag, params);
    }
    // `jsonb @? jsonpath` = jsonb_path_exists; `jsonb @@ jsonpath` is the silent form of
    // jsonb_path_match (jsonpath.md §6). Both reuse the jsonpath kernels.
    case "jsonPathExists":
    case "jsonPathMatch": {
      const [sym, kind]: [string, JsonPathFnKind] =
        op === "jsonPathExists" ? ["@?", "existsSilent"] : ["@@", "matchSilent"];
      const ctx = reResolveUnder(scope, lhs, JSONB_RT, null, ag, params);
      if (!rtIsJsonb(ctx.type) && ctx.type.kind !== "null") {
        throw engineError(
          "undefined_function",
          `operator does not exist: ${rtName(ctx.type)} ${sym} jsonpath`,
        );
      }
      const path = reResolveUnder(scope, rhs, JSONPATH_RT, null, ag, params);
      if (!rtIsJsonPath(path.type) && path.type.kind !== "null") {
        throw engineError(
          "undefined_function",
          `operator does not exist: jsonb ${sym} (a non-jsonpath)`,
        );
      }
      return {
        node: { kind: "jsonPathFn", pathFnKind: kind, tz: false, args: [ctx.node, path.node] },
        type: { kind: "bool" },
      };
    }
    default: {
      // "and" | "or"
      const l = resolve(scope, lhs, null, ag, params);
      const r = resolve(scope, rhs, null, ag, params);
      // A non-boolean operand is located at that operand (PostgreSQL's coerce_to_boolean).
      atPosition(exprLocation(lhs), () => requireBool(l.type, "AND/OR requires boolean operands"));
      atPosition(exprLocation(rhs), () => requireBool(r.type, "AND/OR requires boolean operands"));
      const rk = soleKernel(reservedOf(scope), op === "and" ? "and" : "or");
      return {
        node: bindOperator(rk, l.node, r.node, null, null, null, null),
        type: { kind: "bool" },
      };
    }
  }
}

// resolveConcat resolves the `||` operator. A jsonb, bytea, or (with no array operand) text operand
// routes to its own concatenation first (json-sql-functions.md §1; string-functions.md §4/§5). The
// array form (array-functions.md §8) is overload resolution over the three anyarray kind=="concat"
// catalog rows — (anyarray,anyarray) [array_cat], (anyarray,anyelement) [array_append],
// (anyelement,anyarray) [array_prepend] — tried IN CATALOG ORDER, first match wins. It is the
// operator spelling of the AF1 builders and reuses their kernels.
//
// Two passes like resolveArrayFunc, with one deliberate difference: a BARE untyped NULL operand is
// left un-adapted. matchPoly defers a bare NULL in an anyarray slot, so cat-first makes `arr || NULL`
// / `NULL || arr` resolve to array_cat (the NULL array = identity), matching PostgreSQL; adapting the
// bare NULL to a typed element would wrongly steer it into array_append.
export function resolveConcat(
  scope: Scope,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const noOverload = (): EngineError =>
    engineError(
      "undefined_function",
      "operator does not exist: the || operands are not an array and a compatible element/array",
    );
  // Pass 1: resolve both operands with no hint.
  let fl = resolveFirst(scope, lhs, ag, params);
  let fr = resolveFirst(scope, rhs, ag, params);
  // A bare parameter beside an array takes the array's type (array || array, api.md §5); an element
  // needs a cast, as in PostgreSQL.
  let adoptedL = false;
  let adoptedR = false;
  if (fl.type.kind === "array") {
    const adopted = adoptContainerParam(scope, rhs, fl.type, params);
    if (adopted !== null) [fr, adoptedR] = [opaqueFirstPass(adopted), true];
  } else if (fr.type.kind === "array") {
    const adopted = adoptContainerParam(scope, lhs, fr.type, params);
    if (adopted !== null) [fl, adoptedL] = [opaqueFirstPass(adopted), true];
  }
  const lt0 = fl.type;
  const rt0 = fr.type;
  // A TYPED text operand (not a bare string literal, which is PostgreSQL's `unknown` and adapts)
  // takes a jsonb or bytea `||` to text concatenation: PG resolves `jsonb || text` and
  // `bytea || text` to its `anynonarray || text` overloads (string-functions.md §5).
  const typedText = (t: ResolvedType, e: Expr): boolean => t.kind === "text" && !isStringLiteral(e);
  const anyTypedText = typedText(lt0, lhs) || typedText(rt0, rhs);
  // JSONB axis: a jsonb operand routes `||` to jsonb concat/merge (json-sql-functions.md §1, J6).
  if ((rtIsJsonb(lt0) || rtIsJsonb(rt0)) && !anyTypedText) {
    return resolveJsonbConcat(scope, lhs, rhs, fl, fr, ag, params);
  }
  // BYTEA axis: a bytea operand with no array operand routes `||` to bytea concatenation
  // (string-functions.md §4). A bytea[] operand stays on the array overloads below.
  if (
    (rtIsBytea(lt0) || rtIsBytea(rt0)) &&
    lt0.kind !== "array" &&
    rt0.kind !== "array" &&
    !anyTypedText
  ) {
    return resolveByteaConcat(scope, lhs, rhs, fl, fr, ag, params);
  }
  // TEXT axis: with no array operand, `||` is text concatenation when either operand is text, a bare
  // string literal, or an untyped NULL / parameter (string-functions.md §5). The other operand renders
  // through its text output (PG's anynonarray || text). Neither text-like (`1 || 2`) is 42883.
  if (lt0.kind !== "array" && rt0.kind !== "array") {
    return resolveTextConcat(scope, lhs, rhs, fl, fr, ag, params);
  }
  // The element hint comes from the FIRST operand that is an array (array-functions.md §5 #8).
  let hint: ScalarType | null = null;
  if (lt0.kind === "array") hint = elemScalarHint(lt0.elem);
  else if (rt0.kind === "array") hint = elemScalarHint(rt0.elem);
  // Pass 2: re-resolve the NON-NULL operands with the hint so a bare literal element / untyped
  // ARRAY[…] adapts. A bare NULL (pass-1 kind "null") is skipped — it must stay untyped so the
  // cat-first overload order matches PG (see the doc comment). Only the hint-sensitive parts of an
  // operand resolve again (reResolve).
  const rl =
    hint !== null && lt0.kind !== "null" && !adoptedL
      ? reResolve(scope, lhs, hint, fl, ag, params)
      : fl;
  const rr =
    hint !== null && rt0.kind !== "null" && !adoptedR
      ? reResolve(scope, rhs, hint, fr, ag, params)
      : fr;
  // The polymorphic `||` operators in registration order (array_cat, array_append, array_prepend);
  // the first whose pseudo-types bind the operands wins. The bytea operator, routed above, is not
  // polymorphic and takes no part. An operand whose values must change to reach the common element
  // type is cast (§2.1); the operands stay in source order (array_prepend reads the element first).
  const m = concatOperator(reservedOf(scope), [rl.type, rr.type]);
  if (m === null) throw noOverload();
  const { ch, elem } = m;
  const rule = ch.fn.rule!;
  const type = polyResultType(rule.kind === "poly" ? rule.poly : "", elem);
  const [lslot, rslot] = ch.op.slots!;
  let lnode = rl.node;
  let rnode = rr.node;
  if (elem !== null) {
    lnode = coerceCompatibleArg(lnode, rl.type, lslot, elem);
    rnode = coerceCompatibleArg(rnode, rr.type, rslot, elem);
  }
  return { node: bindReservedOperator(ch, lnode, rnode).node, type };
}

// noSetOpOverload is the "operator does not exist" error (42883) for a containment/positional
// operator whose operands are neither arrays of a common element type nor ranges of a common element
// type (matches PG).
export function noSetOpOverload(): EngineError {
  return engineError(
    "undefined_function",
    "operator does not exist: the operands are not arrays or ranges of a common element type",
  );
}

// resolveSetOp resolves a containment / overlap / positional operator (`@>` `<@` `&&` `<<` `>>` `&<`
// `&>` `-|-`), choosing the axis by operand type: an array operand → the array containment surface
// (array-functions.md §10, only `@>`/`<@`/`&&`); a range operand → the range boolean surface
// (range-functions.md §3). The result is always boolean (strict — a NULL operand short-circuits to
// NULL at eval). A non-array / non-range pair, or a positional operator on arrays, is 42883.
export function resolveSetOp(
  scope: Scope,
  op: BinaryOp,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // Pass 1: resolve both operands with no hint.
  let fl = resolveFirst(scope, lhs, ag, params);
  let fr = resolveFirst(scope, rhs, ag, params);
  // A bare parameter facing an array or range takes its type (api.md §5): `tags @> $1` binds an
  // array, `during && $1` a range. A range's element needs a cast (`during @> $1::i32`). No shift
  // takes an array, so beside one an untyped operand stays unknown (functions.md §2.1).
  const shift = op === "strictlyLeft" || op === "strictlyRight";
  const adopts = (t: ResolvedType) => t.kind === "range" || (t.kind === "array" && !shift);
  let adoptedL = false;
  let adoptedR = false;
  if (adopts(fl.type)) {
    const adopted = adoptContainerParam(scope, rhs, fl.type, params);
    if (adopted !== null) [fr, adoptedR] = [opaqueFirstPass(adopted), true];
  }
  if (!adoptedR && adopts(fr.type)) {
    const adopted = adoptContainerParam(scope, lhs, fr.type, params);
    if (adopted !== null) [fl, adoptedL] = [opaqueFirstPass(adopted), true];
  }
  const lt0 = fl.type;
  const rt0 = fr.type;
  // RANGE axis if either operand is a range. (The five positional operators are range-only; on a
  // non-range pair they fall through to the array branch below, which rejects them as 42883.)
  if (lt0.kind === "range" || rt0.kind === "range") {
    params.operatorCost = 0; // chosen by the operand type alone, as a containment
    return resolveRangeOp(scope, op, lhs, rhs, fl, fr, ag, params);
  }
  if (shift) {
    return resolveShift(scope, op, lhs, rhs, fl, fr, ag, params);
  }

  // JSONB axis: only @>/<@ have a jsonb overload (json-sql-functions.md §1, J5). A jsonb operand
  // (or a string literal adapting to one) routes here; `&&`/the positional operators have no jsonb
  // overload and fall through to the array branch (42883). A json operand has no @> opclass (42883).
  if ((op === "contains" || op === "containedBy") && (rtIsJsonb(lt0) || rtIsJsonb(rt0))) {
    return resolveJsonbContains(scope, op, lhs, rhs, fl, fr, ag, params);
  }

  // ARRAY axis: only @>/<@/&& have an array overload (array-functions.md §10). A positional /
  // adjacency operator on non-range operands has none.
  if (op !== "contains" && op !== "containedBy" && op !== "overlaps") throw noSetOpOverload();

  // The element hint comes from the FIRST operand that is an array (array-functions.md §5 #8).
  // Both slots are strict anyarray, so an integer or decimal element takes no hint: an integer
  // literal keeps its own type (types.md §6), and `i64[] @> ARRAY[1]` is i64[] @> i32[], 42883, as
  // in PostgreSQL (array-functions.md §10.2).
  let hint: ScalarType | null = null;
  if (lt0.kind === "array") hint = elemScalarHint(lt0.elem);
  else if (rt0.kind === "array") hint = elemScalarHint(rt0.elem);
  if (hint !== null && (isInteger(hint) || hint === "decimal")) hint = null;
  // Pass 2: re-resolve the NON-NULL operands with the hint so a bare ARRAY[…] adapts. A bare NULL
  // (pass-1 kind "null") is left untyped — it defers in the anyarray slot, result is boolean anyway.
  const rl =
    hint !== null && lt0.kind !== "null" && !adoptedL
      ? reResolve(scope, lhs, hint, fl, ag, params)
      : fl;
  const rr =
    hint !== null && rt0.kind !== "null" && !adoptedR
      ? reResolve(scope, rhs, hint, fr, ag, params)
      : fr;
  // Both slots are anyarray: the element types must unify (a non-array / mismatch is 42883).
  const tys: ResolvedType[] = [rl.type, rr.type];
  if (!matchPoly(["anyarray", "anyarray"], tys).matched) throw noSetOpOverload();
  // Element equality ignores the collation (byte identity, collation.md §7), but two text[] operands
  // still combine their derivations, so two different implicit collations are 42P22 (PostgreSQL's
  // element texteq demands one).
  if (rtCollatable(rl.type) && rtCollatable(rr.type)) {
    resolveDeriv(
      scope.catalog,
      combineDeriv(deriveCollation(scope, lhs), deriveCollation(scope, rhs)),
    );
  }
  // The reserved anyarray × anyarray operator of the symbol (builtin-registration.md §7 step 6c item
  // 3), bound at the operand types.
  const ch = polymorphicOperator(
    reservedOf(scope),
    binaryOpSymbol(op),
    "anyarray",
    "anyarray",
    rl.type,
    rr.type,
  );
  return { node: bindReservedOperator(ch, rl.node, rr.node).node, type: { kind: "bool" } };
}

// resolveShift resolves an integer shift `<<` / `>>` (functions.md §2.1) whose operands' first
// resolutions are fl and fr, neither a range. The count is an i32, so an untyped count (a NULL, a
// parameter) is read as one, as PostgreSQL's only candidates take it; an untyped left operand assumes
// the count's own type, which an operator accepts only when that is i32. A string literal is never
// read as an integer. An untyped operand no operator takes is `unknown` in the error.
function resolveShift(
  scope: Scope,
  op: BinaryOp,
  lhs: Expr,
  rhs: Expr,
  fl: FirstPass,
  fr: FirstPass,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const sym = binaryOpSymbol(op);
  const lUnknown = isUnknownLiteral(lhs) || lhs.kind === "param";
  const rUnknown = isUnknownLiteral(rhs) || rhs.kind === "param";
  // Two untyped operands are 42725, as `+`'s are, a subquery's untyped column included.
  if ((lUnknown || fl.type.kind === "null") && (rUnknown || fr.type.kind === "null")) {
    throw ambiguousOperator(sym, true);
  }
  let l: { node: RExpr; type: ResolvedType } = fl;
  let r: { node: RExpr; type: ResolvedType } = fr;
  if (rUnknown) {
    r = { node: fr.node, type: { kind: "null" } };
    if (isStringLiteral(rhs)) throw noOperator(sym, l.type, r.type);
    if (l.type.kind === "int") r = resolve(scope, rhs, "i32", ag, params);
  } else if (lUnknown) {
    l = { node: fl.node, type: { kind: "null" } };
    if (r.type.kind === "int" && r.type.ty === "i32") {
      if (isStringLiteral(lhs)) throw noOperator(sym, l.type, r.type);
      l = resolve(scope, lhs, "i32", ag, params);
    }
  }
  return resolveArithmeticOperator(scope, op, l.node, l.type, r.node, r.type, params);
}

// resolveJsonAccess resolves a json/jsonb accessor operator (`-> ->> #> #>>`,
// spec/design/json-sql-functions.md §1). The base must be `jsonb` or `json` (any other base is
// 42883); a `json` base navigates its verbatim text (json.md §4). For `->`/`->>` the argument is a
// key (`text`) or an array index (`integer`); for `#>`/`#>>` it is a `text[]` path (a bare string
// literal `'{a,b}'` adapts via array_in). The result is the base's document type (`-> #>`) or `text`
// (`->> #>>`); a missing access yields SQL NULL at eval.
export function resolveJsonAccess(
  scope: Scope,
  op: BinaryOp,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const rbase = resolve(scope, lhs, null, ag, params);
  // The base must be jsonb or json (a json base returns verbatim sub-text — json.md §4); any other
  // base type has no such operator (42883). The document result keeps the base's type.
  let docTy: ResolvedType = JSONB_RT;
  switch (rbase.type.kind) {
    case "null":
      break; // a NULL base propagates (the access is NULL)
    default:
      if (rtIsJsonb(rbase.type)) break;
      if (rtIsJson(rbase.type)) {
        docTy = JSON_RT;
        break;
      }
      throw engineError(
        "undefined_function",
        `operator does not exist: ${rtName(rbase.type)} ${jsonOpSymbol(op)} ...`,
      );
  }
  let jop: JsonGetOp;
  let result: ResolvedType;
  let path: boolean;
  switch (op) {
    case "jsonGet":
      jop = "arrow";
      result = docTy;
      path = false;
      break;
    case "jsonGetText":
      jop = "arrowText";
      result = { kind: "text" };
      path = false;
      break;
    case "jsonGetPath":
      jop = "hashArrow";
      result = docTy;
      path = true;
      break;
    default: // "jsonGetPathText"
      jop = "hashArrowText";
      result = { kind: "text" };
      path = true;
      break;
  }
  let rarg: RExpr;
  if (path) {
    // `#>` / `#>>` take a text[] path. A bare string literal `'{a,b}'` adapts via array_in;
    // otherwise the resolved argument must be a text[] (else 42883).
    if (rhs.kind === "literal" && rhs.literal.kind === "text") {
      const val = coerceStringToArray(
        rhs.literal.text,
        { kind: "scalar", scalar: "text" },
        scope.catalog.inputZone(),
      );
      rarg = valueToRExpr(val);
    } else {
      const ra = resolve(scope, rhs, null, ag, params);
      const argTy = ra.type;
      if (!(argTy.kind === "array" && argTy.elem.kind === "text") && argTy.kind !== "null") {
        throw engineError("undefined_function", "the #> / #>> path argument must be text[]");
      }
      rarg = ra.node;
    }
  } else {
    // `->` / `->>` take a key (text) or an array index (integer). A string literal stays text;
    // an integer literal stays integer; no adaptation is needed.
    const ra = resolve(scope, rhs, null, ag, params);
    const argTy = ra.type;
    if (argTy.kind !== "text" && argTy.kind !== "int" && argTy.kind !== "null") {
      throw engineError(
        "undefined_function",
        `operator does not exist: ${rtName(docTy)} ${jsonOpSymbol(op)} ${rtName(argTy)}`,
      );
    }
    rarg = ra.node;
  }
  return { node: { kind: "jsonGet", op: jop, base: rbase.node, arg: rarg }, type: result };
}

// jsonOpSymbol is the display symbol for a jsonb accessor operator, for error messages.
export function jsonOpSymbol(op: BinaryOp): string {
  switch (op) {
    case "jsonGet":
      return "->";
    case "jsonGetText":
      return "->>";
    case "jsonGetPath":
      return "#>";
    case "jsonGetPathText":
      return "#>>";
    default:
      return "?";
  }
}

// jsonArgNode is the node tree of a json/jsonb function argument: a jsonb value IS the canonical
// node; a json value is parsed from its verbatim text on demand, preserving key order + duplicates
// (json.md §4). The resolver restricts a json/jsonb function argument to json/jsonb.
export function jsonArgNode(v: Value): JsonNode {
  if (v.kind === "jsonb") return v.node;
  if (v.kind === "json") return parsePreservingJson(v.text);
  throw new Error("jsonArgNode: a json/jsonb function argument must be json/jsonb");
}

// jsonArgShape is jsonArgNode for a function that never reads string contents (json_typeof,
// json_array_length): a json value is only lexed, as PostgreSQL does without need_escapes, so a
// `\u0000` or an unpaired surrogate inside it does not raise (json.md §4.2).
export function jsonArgShape(v: Value): JsonNode {
  if (v.kind === "jsonb") return v.node;
  if (v.kind === "json") return parseShapeJson(v.text);
  throw new Error("jsonArgShape: a json/jsonb function argument must be json/jsonb");
}

// jsonpathContextNode is a jsonpath query's context item: a jsonb value as is, a json value
// converted to jsonb (PostgreSQL casts it: keys canonical, duplicates last-wins — jsonpath.md §5),
// and a text value (the SQL/JSON query functions and JSON_TABLE admit a `text` context item, with
// or without FORMAT JSON — json-sql-functions.md §5.1) parsed as jsonb: malformed text is 22P02,
// raised by the context's conversion, outside ON ERROR (json.md §4.2), as in PostgreSQL.
export function jsonpathContextNode(v: Value): JsonNode {
  return v.kind === "json" || v.kind === "text" ? jsonbIn(v.text) : jsonArgNode(v);
}

// evalJsonpath recompiles a `jsonpath` value's canonical text and evaluates it over a json/jsonb
// context value (the shared kernel of the jsonpath query functions). A NULL context or path yields
// `null` (→ SQL NULL / zero rows). Port of impl/rust/src/executor.rs `eval_jsonpath`.
export function evalJsonpath(
  ctx: Value,
  path: Value,
  opts: JsonPathEvalOpts,
  silent: boolean,
  prop: PropertyTable | undefined,
  m: Meter,
): { seq: JsonNode[]; errored: boolean } | null {
  if (ctx.kind === "null" || path.kind === "null") return null;
  return evalJsonpathOn(jsonpathContextNode(ctx), path, opts, silent, prop, m);
}

// evalJsonpathOn evaluates a non-NULL jsonpath over an already-read context node: recompiling the
// path's canonical text charges jsonpath_compile (jsonpath.md §7). In silent mode a SQL/JSON error
// ends the evaluation: the items found before it are returned with `errored: true`.
export function evalJsonpathOn(
  node: JsonNode,
  path: Value,
  opts: JsonPathEvalOpts,
  silent: boolean,
  prop: PropertyTable | undefined,
  m: Meter,
): { seq: JsonNode[]; errored: boolean } {
  if (path.kind !== "jsonpath") {
    throw new Error("resolver restricts a jsonpath argument to jsonpath");
  }
  const compiled = jsonPathCompileMetered(path.text, m, prop);
  if (silent) return jsonPathEvalSilent(compiled, node, opts, m);
  return { seq: jsonPathEval(compiled, node, opts, m), errored: false };
}

// jsonPredKindMatches reports whether a parsed JSON node matches an `IS JSON [kind]` predicate's kind
// (json-sql-functions.md §5).
export function jsonPredKindMatches(node: JsonNode, kind: JsonPredicateKind): boolean {
  switch (kind) {
    case "value":
      return true;
    case "scalar":
      return node.kind !== "object" && node.kind !== "array";
    case "array":
      return node.kind === "array";
    case "object":
      return node.kind === "object";
  }
}

// objectKeyNull is the `22004` raised when a `json_object` / `jsonb_object` key element is NULL.
export function objectKeyNull(): EngineError {
  return engineError("null_value_not_allowed", "null value not allowed for object key");
}

// valueToOptTextArray extracts a `text[]` value into a list of (string | null), preserving NULL
// elements (null for a NULL element). Used by `json_object` (a NULL value → JSON null; a NULL key →
// 22004). The resolver guarantees a `text[]` argument, so non-text elements cannot occur.
export function valueToOptTextArray(v: Value): (string | null)[] {
  if (v.kind !== "array") throw new Error("resolver guarantees a text[] arg");
  return v.elements.map((e) => (e.kind === "text" ? e.text : null));
}

// jsonTextPathArg extracts a jsonb mutator's `text[]` path / key-list argument, keeping NULL elements
// as null (each kernel decides what one means: jsonb_set / jsonb_insert / `#-` raise 22004 when the
// walk reaches it, `- text[]` skips it). A multidimensional array is 2202E ("wrong number of array
// subscripts"), checked before anything else about the target (PG).
export function jsonTextPathArg(v: Value): (string | null)[] {
  if (v.kind !== "array") throw new Error("resolver guarantees a text[] path argument");
  if (v.dims.length > 1) {
    throw engineError("array_subscript_error", "wrong number of array subscripts");
  }
  return v.elements.map((e) => (e.kind === "text" ? e.text : null));
}

// resolveJsonbContains resolves a jsonb containment operator `@>` / `<@` (json-sql-functions.md §1,
// J5). Both operands must be `jsonb` (a bare string literal adapts via `jsonbIn`); a `json` operand
// has no @> operator class (42883). `<@` resolves to a "jsonContains" node with the operands swapped
// (`a <@ b` is `b @> a`). The result is boolean; the operator is strict (a NULL operand → SQL NULL).
export function resolveJsonbContains(
  scope: Scope,
  op: BinaryOp,
  lhs: Expr,
  rhs: Expr,
  fl: FirstPass,
  fr: FirstPass,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // Resolve each operand under jsonb, so a bare `'{"a":1}'` string literal adapts.
  const resolveJsonb = (e: Expr, first: FirstPass): RExpr => {
    const { node, type } = reResolveUnder(scope, e, JSONB_RT, first, ag, params);
    if (rtIsJsonb(type) || type.kind === "null") return node;
    throw engineError(
      "undefined_function",
      `operator does not exist: ${rtName(type)} ${binaryOpSymbol(op)} jsonb`,
    );
  };
  const rl = resolveJsonb(lhs, fl);
  const rr = resolveJsonb(rhs, fr);
  // `a @> b` keeps the order; `a <@ b` is `b @> a`.
  const [a, b] = op === "containedBy" ? [rr, rl] : [rl, rr];
  return { node: { kind: "jsonContains", a, b }, type: { kind: "bool" } };
}

// resolveJsonHasKey resolves a jsonb key-existence operator `?` / `?|` / `?&` (json-sql-functions.md
// §1, J5). The base must be `jsonb` (a json base is 42883 — no operator). `?` takes a `text` key;
// `?|`/`?&` take a `text[]` (a bare `'{a,b}'` string literal adapts via array_in). The result is
// boolean; the operator is strict.
export function resolveJsonHasKey(
  scope: Scope,
  kind: HasKeyKind,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const rbase = reResolveUnder(scope, lhs, JSONB_RT, null, ag, params);
  if (!rtIsJsonb(rbase.type) && rbase.type.kind !== "null") {
    throw engineError(
      "undefined_function",
      `operator does not exist: ${rtName(rbase.type)} ${hasKeySymbol(kind)}`,
    );
  }
  let rarg: RExpr;
  if (kind === "one") {
    // `?` takes a single text key.
    const ra = textOperand(resolve(scope, rhs, "text", ag, params));
    if (ra.type.kind !== "text" && ra.type.kind !== "null") {
      throw engineError("undefined_function", "the ? operator's right argument must be text");
    }
    rarg = ra.node;
  } else {
    // `?|` / `?&` take a text[] (a bare string literal adapts via array_in).
    if (rhs.kind === "literal" && rhs.literal.kind === "text") {
      const val = coerceStringToArray(
        rhs.literal.text,
        { kind: "scalar", scalar: "text" },
        scope.catalog.inputZone(),
      );
      rarg = valueToRExpr(val);
    } else {
      const ra = resolve(scope, rhs, null, ag, params);
      const argTy = ra.type;
      if (!(argTy.kind === "array" && argTy.elem.kind === "text") && argTy.kind !== "null") {
        throw engineError(
          "undefined_function",
          "the ?| / ?& operator's right argument must be text[]",
        );
      }
      rarg = ra.node;
    }
  }
  return {
    node: { kind: "jsonHasKey", hasKeyKind: kind, base: rbase.node, arg: rarg },
    type: { kind: "bool" },
  };
}

// hasKeySymbol is the display symbol for a key-existence operator, for error messages.
export function hasKeySymbol(kind: HasKeyKind): string {
  switch (kind) {
    case "one":
      return "?";
    case "any":
      return "?|";
    default: // "all"
      return "?&";
  }
}

// resolveJsonbConcat resolves a jsonb `||` concatenation/merge (json-sql-functions.md §1, J6). Both
// operands must be jsonb (a string literal adapts via `jsonbIn`). Result jsonb; strict.
export function resolveJsonbConcat(
  scope: Scope,
  lhs: Expr,
  rhs: Expr,
  fl: FirstPass,
  fr: FirstPass,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const resolveJsonb = (e: Expr, first: FirstPass): RExpr => {
    const { node, type } = reResolveUnder(scope, e, JSONB_RT, first, ag, params);
    if (rtIsJsonb(type) || type.kind === "null") return node;
    throw engineError("undefined_function", `operator does not exist: ${rtName(type)} || jsonb`);
  };
  const a = resolveJsonb(lhs, fl);
  const b = resolveJsonb(rhs, fr);
  return { node: { kind: "jsonConcat", a, b }, type: JSONB_RT };
}

// resolveByteaConcat resolves `bytea || bytea` (string-functions.md §4): each operand is re-resolved
// under bytea (reResolveUnder), so a bare string literal decodes as bytea input, a bare $N adopts
// bytea and an untyped NULL stays NULL (the strict kernel then yields NULL). Any other operand type
// is 42883.
export function resolveByteaConcat(
  scope: Scope,
  lhs: Expr,
  rhs: Expr,
  fl: FirstPass,
  fr: FirstPass,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const a = reResolveUnder(scope, lhs, BYTEA_RT, fl, ag, params);
  const b = reResolveUnder(scope, rhs, BYTEA_RT, fr, ag, params);
  const ok = (t: ResolvedType): boolean => rtIsBytea(t) || t.kind === "null";
  if (!ok(a.type) || !ok(b.type)) {
    throw engineError(
      "undefined_function",
      `operator does not exist: ${rtName(a.type)} || ${rtName(b.type)}`,
    );
  }
  // The reserved bytea || bytea operator (builtin-registration.md §7 step 6c item 3).
  const ch = reservedConcat(scope, BYTEA_RT);
  return { node: bindReservedOperator(ch, a.node, b.node).node, type: BYTEA_RT };
}

// reservedConcat is the reserved `||` operator over two operands of type t (bytea or text), which
// the matcher takes exactly.
function reservedConcat(scope: Scope, t: ResolvedType): OperatorChoice {
  const ch = matchBinaryOperator(reservedOf(scope), "||", t, t);
  if (ch === null || ch === AMBIGUOUS_OPERATOR) {
    throw new Error(`BUG: no reserved operator ${rtName(t)} || ${rtName(t)}`);
  }
  return ch;
}

// resolveTextConcat resolves `text || text` and PG's `text || anynonarray` / `anynonarray || text`
// (string-functions.md §5). rl and rr are the operands' hint-free resolutions. At least one operand
// must be text-like: text, a bare string literal, or an untyped NULL / parameter (re-resolved with a
// text hint, so a parameter is declared text). The other non-text operand converts through the
// explicit text cast (castToText), so a timestamptz operand makes the expression STABLE and a
// composite or range operand is 0A000. Neither operand text-like is 42883.
function resolveTextConcat(
  scope: Scope,
  lhs: Expr,
  rhs: Expr,
  rl: FirstPass,
  rr: FirstPass,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const textLike = (t: ResolvedType): boolean =>
    t.kind === "text" || t.kind === "bpchar" || t.kind === "null";
  if (!textLike(rl.type) && !textLike(rr.type)) {
    throw engineError(
      "undefined_function",
      `operator does not exist: ${rtName(rl.type)} || ${rtName(rr.type)}`,
    );
  }
  const operand = (e: Expr, r: FirstPass): RExpr =>
    r.type.kind === "null"
      ? reResolve(scope, e, "text", r, ag, params).node
      : castToText(r.node, r.type, "text", null, params);
  const a = operand(lhs, rl);
  const b = operand(rhs, rr);
  // Two text-like operands are the text || text row, bound through its kernel
  // (builtin-registration.md §7 step 6c item 1 (b)); PostgreSQL's anynonarray || text forms have no
  // jed row and build the same node over the converted operand.
  if (textLike(rl.type) && textLike(rr.type)) {
    const text: ResolvedType = { kind: "text" };
    const ch = reservedConcat(scope, text);
    return { node: bindReservedOperator(ch, a, b).node, type: text };
  }
  return {
    node: {
      kind: "scalarFunc",
      func: "text_concat",
      args: [a, b],
      result: "text",
      immutableCall: true,
    },
    type: { kind: "text" },
  };
}

// isStringLiteral reports whether e is a bare string literal — PostgreSQL's `unknown`-typed
// constant, which adapts to its context rather than being text.
function isStringLiteral(e: Expr): boolean {
  return e.kind === "literal" && e.literal.kind === "text";
}

// resolveJsonbDelete resolves a jsonb delete operator: `-` (key `text` / index `int` / keys
// `text[]`) or `#-` (path `text[]`) — json-sql-functions.md §1, J6. The base is already resolved
// (rbase, jsonb-typed). The form is chosen by the argument type; a bare `'{a,b}'` string literal
// adapts to `text[]` only for `#-` (for `-` it is a single text key, verbatim like PG). Result
// jsonb; strict.
export function resolveJsonbDelete(
  scope: Scope,
  isPath: boolean,
  rhs: Expr,
  rbase: RExpr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  let kind: DeleteKind;
  let rarg: RExpr;
  if (isPath) {
    // `#-` always takes a text[] path (a bare '{a,b}' literal adapts via array_in).
    kind = "path";
    rarg = resolveTextArrayArg(scope, rhs, "#-", ag, params);
  } else if (rhs.kind === "literal" && rhs.literal.kind === "text") {
    // A bare string literal is a text key (`jsonb - 'a'`), NOT a text[].
    const r = resolve(scope, rhs, "text", ag, params);
    kind = "key";
    rarg = r.node;
  } else {
    const r = resolve(scope, rhs, null, ag, params);
    const t = r.type;
    if (t.kind === "text" || t.kind === "null") {
      kind = "key";
      rarg = r.node;
    } else if (t.kind === "int") {
      kind = "index";
      rarg = r.node;
    } else if (t.kind === "array" && t.elem.kind === "text") {
      kind = "keys";
      rarg = r.node;
    } else {
      throw engineError(
        "undefined_function",
        `operator does not exist: jsonb - ${rtName(t)} (expected text, integer, or text[])`,
      );
    }
  }
  return {
    node: { kind: "jsonDelete", deleteKind: kind, base: rbase, arg: rarg },
    type: JSONB_RT,
  };
}

// resolveTextArrayArg resolves a `text[]` operator argument (the `#-` path): a bare string literal
// `'{a,b}'` adapts via `coerceStringToArray`; otherwise the resolved type must be `text[]` (or NULL).
// `sym` is the operator symbol for the error message.
export function resolveTextArrayArg(
  scope: Scope,
  rhs: Expr,
  sym: string,
  ag: AggCtx,
  params: ParamTypes,
): RExpr {
  if (rhs.kind === "literal" && rhs.literal.kind === "text") {
    const val = coerceStringToArray(
      rhs.literal.text,
      { kind: "scalar", scalar: "text" },
      scope.catalog.inputZone(),
    );
    return valueToRExpr(val);
  }
  return textArrayOperand(resolve(scope, rhs, null, ag, params), sym);
}

// textArrayOperand is resolveTextArrayArg's text[] check over a resolved operand.
function textArrayOperand(r: { node: RExpr; type: ResolvedType }, sym: string): RExpr {
  const t = r.type;
  if ((t.kind === "array" && t.elem.kind === "text") || t.kind === "null") return r.node;
  throw engineError("undefined_function", `the ${sym} operator's right argument must be text[]`);
}

// resolveJsonImage resolves a JSON-image function (json-sql-functions.md §2.2) → json (to_jsonb:
// jsonb): to_json(anyelement) / to_jsonb(anyelement) / JSON_SCALAR(expr) take any value (JSON_SCALAR
// reads a bare string literal as text, PG's coerce_to_specific_type); array_to_json(anyarray [, pretty])
// an array; row_to_json(record [, pretty]) any composite (named or an anonymous ROW(…)). An untyped
// NULL is accepted (STRICT → NULL). For row_to_json a bare string literal is PG's anonymous `record`,
// which has no input function (0A000); any other wrong type is 42883. The optional flag is a boolean
// (a bare string literal adapts). A timestamptz anywhere in the value's type renders in the session
// zone, which makes the call nonimmutable (42P17 in an index expression).
export function resolveJsonImage(
  scope: Scope,
  func: JsonImageFunc,
  args: Expr[],
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const takesFlag = func === "array_to_json" || func === "row_to_json";
  if (args.length === 0 || args.length > (takesFlag ? 2 : 1)) throw noFuncOverload(func);
  if (func === "row_to_json" && isStringLiteral(args[0])) {
    throw engineError(
      "feature_not_supported",
      "input of anonymous composite types is not implemented",
    );
  }
  const hint = func === "json_scalar" && isStringLiteral(args[0]) ? "text" : null;
  const value = resolve(scope, args[0], hint, ag, params);
  const k = value.type.kind;
  const admitted =
    func === "array_to_json"
      ? k === "array" || k === "null"
      : func === "row_to_json"
        ? k === "composite" || k === "null"
        : true;
  if (!admitted) throw noFuncOverload(func);
  const rargs: RExpr[] = [value.node];
  if (args.length === 2) {
    const flag = args[1];
    if (flag.kind === "literal" && flag.literal.kind === "text") {
      // A bare string literal adapts to the boolean through PG's boolin (22P02 if malformed).
      rargs.push({ kind: "constBool", value: parseBoolLiteral(flag.literal.text) });
    } else {
      const f = resolve(scope, flag, "boolean", ag, params);
      if (f.type.kind !== "bool" && f.type.kind !== "null") throw noFuncOverload(func);
      rargs.push(f.node);
    }
  }
  params.nonimmutable ||= containsTimestamptz(value.type);
  return {
    node: { kind: "jsonImage", func, args: rargs, valueType: value.type },
    type: func === "to_jsonb" ? JSONB_RT : JSON_RT,
  };
}

// resolveJsonSqlFn resolves a SQL/JSON query function JSON_EXISTS / JSON_VALUE / JSON_QUERY
// (json-sql-functions.md §5, S2) → a "jsonSqlFn" RExpr + its fixed result type. Port of
// impl/rust/src/executor.rs `resolve_json_sql_fn`.
export function resolveJsonSqlFn(
  scope: Scope,
  kind: JsonSqlKind,
  ctx: Expr,
  path: Expr,
  passing: JsonPassing[],
  returning: string | null,
  wrapper: JsonWrapper,
  keepQuotes: boolean,
  onEmpty: JsonBehavior | null,
  onError: JsonBehavior | null,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // The context item — json / jsonb / text, coerced to a jsonb document at eval; a bare string
  // literal adapts to jsonb.
  const rctx = reResolveUnder(scope, ctx, JSONB_RT, null, ag, params);
  switch (rctx.type.kind) {
    case "text":
    case "null":
      break;
    default:
      if (rtIsJson(rctx.type) || rtIsJsonb(rctx.type)) break;
      throw engineError(
        "datatype_mismatch",
        "the context item of a SQL/JSON query function must be json/jsonb/text, not " +
          rtName(rctx.type),
      );
  }
  // The path — a jsonpath, resolved under its type; a bare string literal compiles.
  const rpath = reResolveUnder(scope, path, JSONPATH_RT, null, ag, params);
  if (!rtIsJsonPath(rpath.type) && rpath.type.kind !== "null") {
    throw engineError(
      "datatype_mismatch",
      "the path of a SQL/JSON query function must be a jsonpath",
    );
  }
  // OMIT QUOTES is the deferred S2 follow-on (the jsonb-of-bare-text result quirk).
  if (!keepQuotes) {
    throw engineError("feature_not_supported", "JSON_QUERY OMIT QUOTES is not supported yet");
  }
  // The fixed RETURNING type: a built-in type (a scalar member's, or a scalarless built-in's entry,
  // builtin-registration.md §3.6 item 5).
  let returningT: Type;
  if (kind === "exists") {
    returningT = scalarT("boolean");
  } else if (returning === null) {
    returningT = kind === "value" ? scalarT("text") : jsonbT();
  } else {
    const bt = builtinTypeNamed(returning);
    if (bt === undefined) {
      throw engineError("undefined_object", `type "${returning}" does not exist`);
    }
    returningT = bt;
  }
  // JSON_QUERY's result must be a JSON type (json/jsonb); JSON_VALUE's must be a scalar — a
  // composite/array RETURNING is a deferred 0A000 (it cannot hold an extracted scalar).
  if (kind === "query" && !(typeIsJson(returningT) || typeIsJsonb(returningT))) {
    throw engineError(
      "feature_not_supported",
      "JSON_QUERY RETURNING a non-json type is not supported yet",
    );
  }
  const rpassing = resolveJsonPassing(scope, passing, ag, params);
  const empty = resolveJsonBehavior(scope, onEmpty, "null", returningT, params);
  const error = resolveJsonBehavior(
    scope,
    onError,
    kind === "exists" ? "false" : "null",
    returningT,
    params,
  );
  // The args: the context, the path, the PASSING values, then the DEFAULT expressions.
  const args: RExpr[] = [rctx.node, rpath.node, ...rpassing.exprs];
  let onEmptyDefault = -1;
  let onErrorDefault = -1;
  if (empty.default !== null) {
    onEmptyDefault = args.length;
    args.push(empty.default);
  }
  if (error.default !== null) {
    onErrorDefault = args.length;
    args.push(error.default);
  }
  return {
    node: {
      kind: "jsonSqlFn",
      sqlKind: kind,
      args,
      passingNames: rpassing.names,
      returning: returningT,
      decimal: null,
      wrapper,
      keepQuotes,
      onEmpty: empty.behavior,
      onError: error.behavior,
      onEmptyDefault,
      onErrorDefault,
    },
    type: builtinResolved(returningT),
  };
}

// builtinResolved is built-in type t (a scalar member's, or a scalarless built-in's entry) as a
// resolved expression type.
function builtinResolved(t: Type): ResolvedType {
  if (t.kind === "scalar") return resolvedTypeOf(t.scalar);
  if (t.kind === "host" && t.entry !== null) return { kind: "host", t: t.entry };
  throw new Error("BUG: builtinResolved over a non-built-in type");
}

// resolveJsonBehavior resolves an ON EMPTY / ON ERROR clause → its behavior (fallback when the clause
// is absent) and, for `DEFAULT expr`, the resolved expression (json-sql-functions.md §5.3). As
// PostgreSQL's transformJsonBehavior: the expression must be a constant, a non-aggregate function
// call, or an operator expression, possibly under casts (42804 otherwise), must not reference a
// column (42804), and takes the RETURNING type as its hint, so a string literal is read as that type
// at resolve. A NULL, a value already of the RETURNING type, and a jsonb value (coerced as a JSON
// item when the behavior fires) are kept; a boolean is made a JSON boolean for the same runtime
// coercion unless the RETURNING type is i32 (the cast); any other type is cast explicitly to the
// RETURNING type, 42846 when no cast exists. Port of impl/rust `resolve_json_behavior`.
export function resolveJsonBehavior(
  scope: Scope,
  clause: JsonBehavior | null,
  fallback: JsonOnBehavior,
  returning: Type,
  params: ParamTypes,
): { behavior: JsonOnBehavior; default: RExpr | null } {
  if (clause === null) return { behavior: fallback, default: null };
  const expr = clause.default;
  if (expr === null) return { behavior: clause.kind, default: null };
  if (!jsonDefaultShapeOk(expr)) {
    throw engineError(
      "datatype_mismatch",
      "can only specify a constant, non-aggregate function, or operator expression for DEFAULT",
    );
  }
  try {
    rejectDefaultStructure(expr, hostRegistryOf(scope));
  } catch (e) {
    if (
      e instanceof EngineError &&
      e.code() === "0A000" &&
      e.message.includes("column reference")
    ) {
      throw engineError(
        "datatype_mismatch",
        "DEFAULT expression must not contain column references",
      );
    }
    throw e;
  }
  const forbidden: AggCtx = { collecting: false, groupKeys: [], specs: [] };
  const retRT = builtinResolved(returning);
  const r = reResolveUnder(scope, expr, retRT, null, forbidden, params);
  const ty = r.type;
  if (ty.kind === "null" || rtIsJsonb(ty) || resolvedTypeEqual(ty, retRT)) {
    return { behavior: "default", default: r.node };
  }
  if (ty.kind === "bool" && !(returning.kind === "scalar" && returning.scalar === "i32")) {
    return {
      behavior: "default",
      default: { kind: "jsonImage", func: "to_jsonb", args: [r.node], valueType: ty },
    };
  }
  try {
    const cast = resolve(
      scope,
      { kind: "cast", inner: expr, typeName: typeCanonicalName(returning), typeMod: null },
      null,
      forbidden,
      params,
    );
    return { behavior: "default", default: cast.node };
  } catch (e) {
    if (e instanceof EngineError && (e.code() === "42804" || e.code() === "0A000")) {
      throw engineError(
        "cannot_coerce",
        `cannot cast behavior expression of type ${rtName(ty)} to ${typeCanonicalName(returning)}`,
      );
    }
    throw e;
  }
}

// jsonDefaultShapeOk reports whether a `DEFAULT expr` behavior has the shape PostgreSQL's
// ValidJsonBehaviorDefaultExpr admits: a constant, a function call, or an operator expression (not
// AND/OR/NOT, which are boolean expressions there), possibly under a cast or COLLATE.
function jsonDefaultShapeOk(e: Expr): boolean {
  switch (e.kind) {
    case "literal":
    case "typedLiteral":
    case "like":
    case "regex":
      return true;
    case "funcCall":
      return (e.over ?? null) === null && (e.overName ?? null) === null;
    case "binary":
      return e.op !== "and" && e.op !== "or";
    case "unary":
      return e.op !== "not";
    case "cast":
    case "collate":
      return jsonDefaultShapeOk(e.inner);
    default:
      return false;
  }
}

// resolveJsonPassing resolves a `PASSING value [FORMAT JSON] AS name, …` clause
// (json-sql-functions.md §5.4) → the value expressions, each yielding a value passingBindings reads
// as a jsonpath item, and the names. PostgreSQL's transformJsonPassingArgs + JsonItemFromDatum: a
// boolean, integer, decimal, or text value (a bare string literal is text) is the item directly, a
// float is the number float8_numeric/float4_numeric makes of it, a jsonb value is itself, and every
// other type is converted to jsonb — a json value parsed (last duplicate key wins), anything else by
// to_jsonb. FORMAT JSON parses a text value as JSON instead (22P02 on malformed text) and converts
// every other type by to_jsonb, except a bytea value: that is UTF-8 encoded JSON text, left as bytea
// here and decoded by passingBindings. ENCODING is only allowed on a bytea value (42804), and only
// UTF8 is supported (22023, PostgreSQL's conversion error). 0A000: a date/timestamp/timestamptz
// value, which PostgreSQL passes as a jsonpath datetime item (jed has none, by decision, jsonpath.md
// §3.1); and, deferred, a NaN or ±Infinity float (at evaluation), which PostgreSQL passes as a
// numeric NaN/±Infinity that jed's decimal cannot hold. Port of impl/rust
// `resolve_json_passing`.
export function resolveJsonPassing(
  scope: Scope,
  passing: JsonPassing[],
  ag: AggCtx,
  params: ParamTypes,
): { exprs: RExpr[]; names: string[] } {
  const exprs: RExpr[] = [];
  const names: string[] = [];
  const unsupported = (what: string): EngineError =>
    engineError("feature_not_supported", `a ${what} PASSING value is not supported yet`);
  for (const p of passing) {
    const hint =
      (p.expr.kind === "literal" && p.expr.literal.kind === "text") || p.expr.kind === "param"
        ? "text"
        : null;
    const r = resolve(scope, p.expr, hint, ag, params);
    const ty = r.type;
    const toJsonb = (): RExpr => {
      params.nonimmutable ||= containsTimestamptz(ty);
      return { kind: "jsonImage", func: "to_jsonb", args: [r.node], valueType: ty };
    };
    const castJsonb = (): RExpr => inlineCastNode(JSONB_HOST, r.node);
    if (p.encoding !== null) {
      if (!rtIsBytea(ty)) {
        throw engineError(
          "datatype_mismatch",
          "JSON ENCODING clause is only allowed for bytea input type",
        );
      }
      if (p.encoding !== "UTF8") {
        throw engineError(
          "invalid_parameter_value",
          `invalid source encoding name "${p.encoding}"`,
        );
      }
    }
    let value: RExpr;
    if (rtIsBytea(ty) && p.formatJson) {
      value = r.node;
    } else if (ty.kind === "null" || rtIsJsonb(ty)) {
      value = r.node;
    } else if (rtIsJson(ty) || (ty.kind === "text" && p.formatJson)) {
      value = castJsonb();
    } else if (p.formatJson) {
      value = toJsonb();
    } else if (
      ty.kind === "bool" ||
      ty.kind === "int" ||
      ty.kind === "decimal" ||
      ty.kind === "float" ||
      ty.kind === "text"
    ) {
      value = r.node;
    } else if (rtIsDate(ty) || rtIsTime(ty) || rtIsTimestamp(ty) || rtIsTimestamptz(ty)) {
      throw unsupported("date/time");
    } else {
      value = toJsonb();
    }
    exprs.push(value);
    names.push(p.name);
  }
  return { exprs, names };
}

// rangeOpNode is the node of range operator op over the reserved operator whose pseudo-types are f0,
// f1 (range × range, or one of `@>` / `<@`'s element overloads), bound over a range of elem
// (builtin-registration.md §7 step 6c item 3).
function rangeOpNode(
  scope: Scope,
  op: BinaryOp,
  f0: string,
  f1: string,
  rl: RExpr,
  rr: RExpr,
  elem: RangeElem,
): RExpr {
  const er = rangeElemResolved(elem);
  const rng: ResolvedType = { kind: "range", elem: er };
  const a = f0 === "anyelement" ? er : rng;
  const b = f1 === "anyelement" ? er : rng;
  const ch = polymorphicOperator(reservedOf(scope), binaryOpSymbol(op), f0, f1, a, b);
  return bindReservedOperator(ch, rl, rr).node;
}

// resolveRangeOp resolves the RANGE axis of a containment/positional operator (range-functions.md §3),
// with both operands already resolved (pass 1, to avoid double aggregate collection — only the element
// operand re-resolves with the element hint). The overload is chosen by the operand types: range×range
// (the elements must match, else 42883) for every operator; the bare element overloads `range @>
// element` and `element <@ range` re-resolve the element operand with the range's element type as the
// hint and type-check assignability. A bare untyped NULL on one side is treated as a NULL range (the
// range×range overload; eval yields NULL). Anything else is 42883.
export function resolveRangeOp(
  scope: Scope,
  op: BinaryOp,
  lhs: Expr,
  rhs: Expr,
  rl: FirstPass,
  rr: FirstPass,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const lt = rl.type;
  const rt = rr.type;
  // range × range: the elements must match.
  if (lt.kind === "range" && rt.kind === "range") {
    const le = rangeElemOfResolved(lt.elem);
    const re = rangeElemOfResolved(rt.elem);
    if (le === undefined || re === undefined || le !== re) throw noSetOpOverload();
    return {
      node: rangeOpNode(scope, op, "anyrange", "anyrange", rl.node, rr.node, le),
      type: { kind: "bool" },
    };
  }
  // range × NULL (a bare NULL is taken as a NULL range; eval yields NULL).
  if (lt.kind === "range" && rt.kind === "null") {
    const le = rangeElemOfResolved(lt.elem);
    if (le === undefined) throw noSetOpOverload();
    return {
      node: rangeOpNode(scope, op, "anyrange", "anyrange", rl.node, rr.node, le),
      type: { kind: "bool" },
    };
  }
  if (lt.kind === "null" && rt.kind === "range") {
    const re = rangeElemOfResolved(rt.elem);
    if (re === undefined) throw noSetOpOverload();
    return {
      node: rangeOpNode(scope, op, "anyrange", "anyrange", rl.node, rr.node, re),
      type: { kind: "bool" },
    };
  }
  // `range @> element` — the element overload of `@>` (the only operator with one). Re-resolve the
  // right operand with the range's element as the hint, then check it is assignable.
  if (lt.kind === "range" && op === "contains") {
    const elem = rangeElemOfResolved(lt.elem);
    if (elem === undefined) throw noSetOpOverload();
    const re = reResolveUnder(scope, rhs, rangeElemResolved(elem), rr, ag, params);
    if (!rangeBoundAssignable(re.type, elem)) throw noSetOpOverload();
    return {
      node: rangeOpNode(scope, op, "anyrange", "anyelement", rl.node, re.node, elem),
      type: { kind: "bool" },
    };
  }
  // `element <@ range` — the element overload of `<@`.
  if (rt.kind === "range" && op === "containedBy") {
    const elem = rangeElemOfResolved(rt.elem);
    if (elem === undefined) throw noSetOpOverload();
    const le = reResolveUnder(scope, lhs, rangeElemResolved(elem), rl, ag, params);
    if (!rangeBoundAssignable(le.type, elem)) throw noSetOpOverload();
    return {
      node: rangeOpNode(scope, op, "anyelement", "anyrange", le.node, rr.node, elem),
      type: { kind: "bool" },
    };
  }
  throw noSetOpOverload();
}

// resolveScalarArrayOperands resolves a scalar operand `x` against an array operand with the
// comparison operators' literal adaptation (array-functions.md §11.3) — shared by the quantified
// comparisons and the width_bucket(operand, thresholds) array variant (§14). Both resolve with no hint
// first; then a bare ARRAY[…] constructor adapts its elements to a CONCRETE `x`'s type, or a
// bare-literal `x` adapts (with a range check) to the array's element type.
export function resolveScalarArrayOperands(
  scope: Scope,
  lhs: Expr,
  array: Expr,
  ag: AggCtx,
  params: ParamTypes,
): [{ node: RExpr; type: ResolvedType }, { node: RExpr; type: ResolvedType }] {
  // Pass 1: resolve both operands with no hint.
  let rl = resolve(scope, lhs, null, ag, params);
  const fa = resolveFirst(scope, array, ag, params);
  // A bare parameter array operand takes the array of `x`'s type (api.md §5): `id = ANY($1)` binds a
  // list of ids.
  if (array.kind === "param") {
    const elem = arrayParamElem(scope, rl.type);
    if (elem !== null) {
      const arrayType: ResolvedType = { kind: "array", elem: rl.type };
      return [rl, resolveParamNode(scope, array, { kind: "array", elem }, arrayType, params)];
    }
  }
  // A bare string literal array operand is PostgreSQL's unknown: it reads through array_in as the
  // array of `x`'s type (`id = ANY('{1,5}')`).
  if (array.kind === "literal" && array.literal.kind === "text") {
    const adopted = adoptContainerParam(scope, array, { kind: "array", elem: rl.type }, params);
    if (adopted !== null) return [rl, adopted];
  }
  // If `x` is a CONCRETE scalar (not itself an adaptable bare literal) and the array operand is a
  // bare ARRAY[…] constructor, re-resolve the array with `x`'s type as the element hint so the
  // constructor adapts (`c = ANY(ARRAY[1,2])` over an i32 column → i32[]). Harmless for a
  // column / cast operand (it ignores the hint).
  const h = isAdaptableOperand(lhs) ? null : ctxOf(rl.type);
  let ra = h !== null ? reResolve(scope, array, h, fa, ag, params) : fa;
  // A host type has no scalar context, so its string literals are read by the type's input here, as
  // a scalar context adapts them for a built-in (array-functions.md §11.5 item 15).
  if (h === null && !isAdaptableOperand(lhs) && rl.type.kind === "host" && array.kind === "array") {
    ra = hostArrayCtor(scope, array, rl.type.t, ag, params);
  }
  // If the array resolved to E[] and `x` is an adaptable bare literal, resolve `x` beside E exactly
  // as `=` pairs its operands (resolveOperatorOperand): a numeric literal keeps PostgreSQL's type
  // (`100000 = ANY(i16[]_col)` is int4 = int2, `0.1 = ANY(f32[]_col)` f64 = f32), anything else
  // adapts to E.
  if (ra.type.kind === "array" && isAdaptableOperand(lhs)) {
    let h = elemScalarHint(ra.type.elem);
    if (h !== null) {
      const ek = ra.type.elem.kind;
      if (ek === "int" || ek === "float") h = operatorOperandHint(lhs, ra.type.elem);
      rl = resolve(scope, lhs, h, ag, params);
    }
  }
  // A bare string literal or parameter `x` beside an enum or host-typed array takes the element's
  // type (`'sad' = ANY(moods)`, enum.md §2; a date[]'s, read by its input, as the Go and Rust cores
  // read it).
  if (ra.type.kind === "array" && (ra.type.elem.kind === "enum" || ra.type.elem.kind === "host")) {
    const adopted = adoptContainerParam(scope, lhs, ra.type.elem, params);
    if (adopted !== null) rl = adopted;
  }
  return [rl, ra];
}

// resolveWidthBucketArray resolves width_bucket(operand, thresholds) — the array-threshold variant
// (array-functions.md §14), PostgreSQL's width_bucket(anycompatible, anycompatiblearray). The two
// arguments pair with the quantified comparisons' literal adaptation (resolveScalarArrayOperands), and
// the operand must be COMPARABLE with the element type under jed's comparison matrix — jed's spelling
// of PG's anycompatible unification (int × decimal promote; float and date are strict islands, the
// documented float.md §6 / date.md §4 divergences). A non-array second argument or an incomparable
// pair is 42883 (PG's function-does-not-exist); two bare untyped NULLs are 42P18 (jed's polymorphic
// posture). A text pair compares under the combined collation (collation.md §1).
export function resolveWidthBucketArray(
  scope: Scope,
  operand: Expr,
  thresholds: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const [ro0, rt0] = resolveScalarArrayOperands(scope, operand, thresholds, ag, params);
  let elem: ResolvedType;
  if (rt0.type.kind === "array") {
    elem = rt0.type.elem;
  } else if (rt0.type.kind === "null") {
    // A bare untyped NULL array takes its type from the operand (ELEM := the operand's type); with a
    // bare NULL operand too, ELEM is undeterminable.
    if (ro0.type.kind === "null") {
      throw engineError(
        "indeterminate_datatype",
        "could not determine the polymorphic type of width_bucket's arguments",
      );
    }
    elem = ro0.type;
  } else {
    throw noFuncOverload("width_bucket");
  }
  // An integer or decimal beside float thresholds (or the reverse) meets at f64, the common type
  // (float.md §6).
  let ro = ro0;
  let rt = rt0;
  if (rt.type.kind === "array") {
    const fa = floatArrayOperands({ rl: ro.node, lt: ro.type, ra: rt.node, at: rt.type });
    ro = { node: fa.rl, type: fa.lt };
    rt = { node: fa.ra, type: fa.at };
    elem = (fa.at as ResolvedType & { kind: "array" }).elem;
  }
  if (ro.type.kind === "array") throw noFuncOverload("width_bucket");
  try {
    classifyComparable(ro.type, elem);
  } catch {
    throw noFuncOverload("width_bucket");
  }
  const collation =
    ro.type.kind === "text" && elem.kind === "text"
      ? resolveDeriv(
          scope.catalog,
          combineDeriv(deriveCollation(scope, operand), deriveCollation(scope, thresholds)),
        )
      : null;
  return {
    node: {
      kind: "widthBucketArray",
      operand: ro.node,
      thresholds: rt.node,
      collation,
      immutableCall: true,
    },
    type: resolvedTypeOf("i32"),
  };
}

// resolveQuantified resolves a quantified array comparison `x op ANY/SOME/ALL(arr)`
// (array-functions.md §11): the array spelling of IN. `x` (lhs) and the array operand resolve with
// the SAME literal adaptation the comparison operators use — a bare-literal `x` adapts to the array's
// element type, a bare ARRAY[…] operand adapts its elements to `x`'s type. The right operand must be
// an array (a non-array side is 42809; a bare untyped NULL is 42P18); `x` and the element type must
// be comparable (else 42883, PG's operator-not-found). The result is always boolean.
export function resolveQuantified(
  scope: Scope,
  op: BinaryOp,
  all: boolean,
  lhs: Expr,
  array: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const [l0, a0] = resolveScalarArrayOperands(scope, lhs, array, ag, params);
  // The right operand must be an array.
  if (a0.type.kind === "null") {
    // A bare untyped NULL leaves the array type undeterminable — jed's polymorphic posture (§11; the
    // unnest(NULL) / §5 #6 precedent), a documented degenerate divergence from PG.
    throw engineError(
      "indeterminate_datatype",
      "could not determine the array element type of a NULL ANY/ALL operand",
    );
  }
  if (a0.type.kind !== "array") {
    throw engineError("wrong_object_type", "op ANY/ALL (array) requires array on right side");
  }
  // Different host types are reconciled by an implicit cast against the element type, as for `=`
  // (host-types.md §5.2).
  const rec = reconcileHostArrayComparison(
    scope,
    { rl: l0.node, lt: l0.type, ra: a0.node, at: a0.type },
    params,
  );
  const fa = floatArrayOperands(rec);
  const rl = { node: fa.rl, type: fa.lt };
  const ra = { node: fa.ra, type: fa.at };
  const elem = (fa.at as ResolvedType & { kind: "array" }).elem;
  // ANY/ALL compares records directly, without field casts (composite.md §5).
  checkRecordFields(rl.type, elem, lhs);
  // `x` and the element type must be comparable; PG reports operator-not-found (42883) here, NOT the
  // bare 42804 a plain `int = text` raises — matching AF4's element-mismatch posture (§10.2).
  try {
    classifyComparable(rl.type, elem);
  } catch {
    throw engineError(
      "undefined_function",
      `operator does not exist: ${rtName(rl.type)} ${binaryOpSymbol(op)} ${rtName(elem)}`,
    );
  }
  // A text quantifier compares under the left operand's derivation combined with the array's
  // (spec/design/collation.md §1); a conflict is 42P22.
  const collation =
    rl.type.kind === "text" && elem.kind === "text"
      ? resolveDeriv(
          scope.catalog,
          combineDeriv(deriveCollation(scope, lhs), deriveCollation(scope, array)),
        )
      : null;
  // The element type is exactly the left operand's scalar type (same integer width too): each
  // element is then a point in the left operand's key space (cost.md §3 "OR / IN-list").
  const lc = ctxOf(rl.type);
  const ec = ctxOf(elem);
  const elemExact = (lc !== null && ec !== null && lc === ec) || sameHostType(rl.type, elem);
  const elemPromoted = !elemExact && lc !== null && ec !== null && pointPromotable(lc, ec);
  return {
    node: {
      kind: "quantified",
      op,
      all,
      lhs: rl.node,
      array: ra.node,
      rowWise: false,
      collation,
      elemExact,
      elemPromoted,
    },
    type: { kind: "bool" },
  };
}

// noOperator is PostgreSQL's "operator does not exist" (42883) for the binary operator sym over an
// operand pair it has no implementation for (spec/design/error-fields.md §10.2): the error every
// operator type mismatch reports, as PostgreSQL's operator lookup does.
export function noOperator(sym: string, lt: ResolvedType, rt: ResolvedType): EngineError {
  return engineError(
    "undefined_function",
    `operator does not exist: ${rtName(lt)} ${sym} ${rtName(rt)}`,
  );
}

// ambiguousOperator is PostgreSQL's "operator is not unique" (42725) for an arithmetic operator sym
// whose every operand is untyped — a bare string literal or NULL (isUnknownLiteral): several of its
// operators match unknown operands and none is best (error-fields.md §11.7). binary selects the
// infix form `unknown + unknown`, else the prefix `- unknown`.
function ambiguousOperator(sym: string, binary: boolean): EngineError {
  return engineError(
    "ambiguous_function",
    binary
      ? `operator is not unique: unknown ${sym} unknown`
      : `operator is not unique: ${sym} unknown`,
  );
}

// noPrefixOperator is noOperator for a prefix operator.
function noPrefixOperator(sym: string, t: ResolvedType): EngineError {
  return engineError("undefined_function", `operator does not exist: ${sym} ${rtName(t)}`);
}

// comparableOrNoOperator runs classifyComparable over an operator's operand pair: its type mismatch
// is the operator's 42883 (noOperator). An error the check decided otherwise — a row comparison of
// unequal sizes (no hint), a non-comparable type's own 42883 — passes through.
function comparableOrNoOperator(lt: ResolvedType, sym: string, rt: ResolvedType): void {
  try {
    classifyComparable(lt, rt);
  } catch (err) {
    if (
      err instanceof EngineError &&
      err.state === "datatype_mismatch" &&
      err.hintDecided !== true
    ) {
      throw noOperator(sym, lt, rt);
    }
    throw err;
  }
}

// isTextOrNull reports whether a pattern-match operand is text or a bare NULL (requireTextOrNull).
function isTextOrNull(t: ResolvedType): boolean {
  return t.kind === "text" || t.kind === "null";
}

// likeOperatorSymbol is PostgreSQL's operator name for a LIKE form: `~~`, `~~*`, `!~~`, `!~~*`.
function likeOperatorSymbol(negated: boolean, insensitive: boolean): string {
  return (negated ? "!" : "") + (insensitive ? "~~*" : "~~");
}

// regexOperatorSymbol is a regular-expression match's operator name: `~`, `~*`, `!~`, `!~*` (SIMILAR
// TO is `~` over the translated pattern, as in PostgreSQL).
function regexOperatorSymbol(negated: boolean, insensitive: boolean): string {
  return (negated ? "!" : "") + (insensitive ? "~*" : "~");
}

// binaryOpSymbol is the infix symbol of a comparison/arithmetic operator, for an
// `operator does not exist` message.
export function binaryOpSymbol(op: BinaryOp): string {
  switch (op) {
    case "tilde":
      return "~";
    case "bitAnd":
      return "&";
    case "bitOr":
      return "|";
    case "bitXor":
      return "#";
    case "eq":
      return "=";
    case "ne":
      return "<>";
    case "lt":
      return "<";
    case "gt":
      return ">";
    case "le":
      return "<=";
    case "ge":
      return ">=";
    case "add":
      return "+";
    case "sub":
      return "-";
    case "mul":
      return "*";
    case "div":
      return "/";
    case "mod":
      return "%";
    case "and":
      return "AND";
    case "or":
      return "OR";
    case "concat":
      return "||";
    case "contains":
      return "@>";
    case "containedBy":
      return "<@";
    case "overlaps":
      return "&&";
    case "strictlyLeft":
      return "<<";
    case "strictlyRight":
      return ">>";
    case "notExtendRight":
      return "&<";
    case "notExtendLeft":
      return "&>";
    case "adjacent":
      return "-|-";
    case "jsonGet":
      return "->";
    case "jsonGetText":
      return "->>";
    case "jsonGetPath":
      return "#>";
    case "jsonGetPathText":
      return "#>>";
    case "jsonHasKey":
      return "?";
    case "jsonHasAnyKey":
      return "?|";
    case "jsonHasAllKeys":
      return "?&";
    case "jsonDeletePath":
      return "#-";
    case "jsonPathExists":
      return "@?";
    case "jsonPathMatch":
      return "@@";
    case "generic":
      // A generic operator's spelling is on its node (Expr.symbol), never derived from the op.
      throw new Error("binaryOpSymbol of a generic operator");
  }
}

// resolveOperandPair resolves the two operands of a binary operator, giving a bare
// *integer* literal the other operand's integer type as context (so `small + 1` types `1`
// as i16, and `small + 100000` traps 22003 at resolve). A text literal needs no context
// (it is always text); when the sibling is text, an integer literal gets no integer context
// (intTypeOf returns null) and defaults to i64 — the caller's family check then reports
// the mismatch. This does NOT enforce a family — resolveIntPair (arithmetic) and
// classifyComparable (comparison) layer that on top.
// resolveIntOrDecimalPair resolves a two-numeric scalar function (gcd/lcm) by reusing the arithmetic
// operand-pair resolution (literal adaptation), then settling the result type. Both operands must be
// integer or decimal (a float/other operand → 42883); the result is the promoted integer type when
// both are integer, else "decimal" (an integer operand promotes, as PG does).
export function resolveIntOrDecimalPair(
  scope: Scope,
  name: string,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { args: RExpr[]; result: ScalarType } {
  const p = resolveOperandPair(scope, lhs, rhs, ag, params);
  if (!decimalArgument(p.lt) || !decimalArgument(p.rt)) throw noFuncOverload(name);
  const result: ScalarType =
    p.lt.kind === "decimal" || p.rt.kind === "decimal" ? "decimal" : promote(p.lt, p.rt);
  return { args: [p.rl, p.rr], result };
}

// gcdBigint is the gcd of two bigints by the Euclidean algorithm, NON-NEGATIVE (bigint is exact, so
// no intermediate overflow). The caller range-checks the result against the promoted integer type
// (so |MinInt64| = 2^63 → 22003, matching the other cores' i64::MIN-abs overflow).
export function gcdBigint(a: bigint, b: bigint): bigint {
  while (b !== 0n) {
    [a, b] = [b, a % b];
  }
  return a < 0n ? -a : a;
}

// gcdDecimalValue is the gcd of two decimals by the Euclidean algorithm over rem, NON-NEGATIVE at
// scale max(sₐ, s_b) (PG numeric gcd). The values share a fixed scale through the chain, so it
// reduces to an integer gcd and terminates; the final pad to the target scale is exact.
export function gcdDecimalValue(a: Decimal, b: Decimal): Decimal {
  const target = Math.max(a.scale, b.scale);
  let x = a;
  let y = b;
  while (!y.isZero()) {
    const r = x.rem(y);
    [x, y] = [y, r];
  }
  return x.abs().roundToScale(target);
}

// lcmBigint is the lcm of two bigints, NON-NEGATIVE: |a/gcd·b| (bigint is exact). The caller
// range-checks the result against the promoted integer type (an out-of-range magnitude → 22003,
// matching the other cores' checked-overflow). lcm(_, 0) = 0.
export function lcmBigint(a: bigint, b: bigint): bigint {
  if (a === 0n || b === 0n) return 0n;
  const g = gcdBigint(a, b);
  const prod = (a / g) * b;
  return prod < 0n ? -prod : prod;
}

// lcmDecimalValue is the lcm of two decimals, NON-NEGATIVE at scale max(sₐ, s_b): |a/gcd·b| (the
// a/gcd division is exact). lcm(_, 0) = 0. A magnitude over the decimal value cap traps 22003.
export function lcmDecimalValue(a: Decimal, b: Decimal): Decimal {
  const target = Math.max(a.scale, b.scale);
  if (a.isZero() || b.isZero()) return Decimal.zero(target);
  const g = gcdDecimalValue(a, b);
  return a.div(g).mul(b).abs().roundToScale(target);
}

// widthBucketErr is the 2201G raised by width_bucket for a bad count / equal-or-nonfinite bounds.
export function widthBucketErr(detail: string): EngineError {
  return engineError("invalid_argument_for_width_bucket_function", detail);
}

// minScaleOf is the minimum scale that represents d exactly — its display scale minus trailing
// fractional zeros (decimal.md, the shared engine of min_scale/trim_scale). roundToScale(t-1)
// equals the value iff the digit at scale t is zero (otherwise it rounds, changing the value), so
// the loop stops at the first non-zero fractional digit. Zero → 0.
export function minScaleOf(d: Decimal): number {
  if (d.isZero()) return 0;
  let t = d.scale;
  while (t > 0 && d.roundToScale(t - 1).cmpValue(d) === 0) t--;
  return t;
}

// widenTo casts a node to the unified float type (an ordinary cast, whose cost stays observable) —
// how CASE / COALESCE / GREATEST / LEAST bring a float set to one type: an f32 widened to the
// unified f64, an integer or decimal by its implicit cast (castToFloat). A NULL arm is returned
// unchanged.
function widenTo(node: RExpr, t: ResolvedType, to: ScalarType): RExpr {
  return castToFloat(node, t, to);
}

// isIntOrDecimalKind reports an integer- or decimal-typed value: what an implicit cast brings to a
// float (casts.toml).
export function isIntOrDecimalKind(t: ResolvedType): boolean {
  return t.kind === "int" || t.kind === "decimal";
}

// castToFloat wraps an integer- or decimal-typed node in its implicit cast to the float type to
// (casts.toml; builtin-registration.md §8 item 19): the nearest binary64 / binary32, 22003 where a
// decimal overflows or underflows it, as PostgreSQL's int → float and numeric → float casts. An
// ordinary cast node, charged like one; a constant operand folds. An f32 node widens to f64; any
// other node (an f64, a NULL) is returned unchanged.
export function castToFloat(node: RExpr, t: ResolvedType, to: ScalarType): RExpr {
  if (isIntOrDecimalKind(t)) {
    return {
      kind: "cast",
      target: to,
      typmod: null,
      varcharLen: null,
      temporal: null,
      operand: node,
    };
  }
  if (t.kind === "float" && to === "f64") return widenFloatTo(node, t.ty, to);
  return node;
}

// floatOperands is PostgreSQL's operator choice for an integer or decimal operand beside a float
// (builtin-registration.md §8 item 19): the float8 operator, the integer or decimal operand cast to
// f64 — beside an f32 too, PostgreSQL's float84eq / float84pl, the cast reaching its preferred float8
// — and the float operand as it is. Two composites whose fields pair an integer or decimal with a
// float convert those fields (rowFloatConvs). Any other pair is returned unchanged.
export function floatOperands(p: { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType }): {
  rl: RExpr;
  lt: ResolvedType;
  rr: RExpr;
  rt: ResolvedType;
} {
  const f64: ResolvedType = { kind: "float", ty: "f64" };
  if (p.lt.kind === "float" && isIntOrDecimalKind(p.rt)) {
    return { rl: p.rl, lt: p.lt, rr: castToFloat(p.rr, p.rt, "f64"), rt: f64 };
  }
  if (isIntOrDecimalKind(p.lt) && p.rt.kind === "float") {
    return { rl: castToFloat(p.rl, p.lt, "f64"), lt: f64, rr: p.rr, rt: p.rt };
  }
  if (p.lt.kind === "composite" && p.rt.kind === "composite") {
    const c = rowFloatConvs(p.lt, p.rt);
    return { rl: withFloatConv(p.rl, c.lc), lt: c.lt, rr: withFloatConv(p.rr, c.rc), rt: c.rt };
  }
  return p;
}

// rowFloatConvs pairs the fields of two composite types for a comparison (composite.md §5): a field
// pair of an integer or decimal and a float converts the integer or decimal side to f64, as
// PostgreSQL's row comparison casts it for the float8 operator; nested composites recurse. It returns
// each side's conversion (null for none) and its type after it (an anonymous row with those fields
// f64). Any other pair is returned unchanged.
export function rowFloatConvs(
  lt: ResolvedType,
  rt: ResolvedType,
): { lc: FloatConv | null; rc: FloatConv | null; lt: ResolvedType; rt: ResolvedType } {
  if (lt.kind !== "composite" || rt.kind !== "composite" || lt.fields.length !== rt.fields.length) {
    return { lc: null, rc: null, lt, rt };
  }
  const n = lt.fields.length;
  const lconvs: (FloatConv | null)[] = new Array<FloatConv | null>(n).fill(null);
  const rconvs: (FloatConv | null)[] = new Array<FloatConv | null>(n).fill(null);
  const ltys = lt.fields.map((f) => ({ ...f }));
  const rtys = rt.fields.map((f) => ({ ...f }));
  const f64: ResolvedType = { kind: "float", ty: "f64" };
  for (let i = 0; i < n; i++) {
    const a = ltys[i]!.type;
    const b = rtys[i]!.type;
    if (isIntOrDecimalKind(a) && b.kind === "float") {
      lconvs[i] = { toF64: true };
      ltys[i]!.type = f64;
    } else if (a.kind === "float" && isIntOrDecimalKind(b)) {
      rconvs[i] = { toF64: true };
      rtys[i]!.type = f64;
    } else if (a.kind === "composite" && b.kind === "composite") {
      const c = rowFloatConvs(a, b);
      if (c.lc !== null) {
        lconvs[i] = c.lc;
        ltys[i]!.type = c.lt;
      }
      if (c.rc !== null) {
        rconvs[i] = c.rc;
        rtys[i]!.type = c.rt;
      }
    }
  }
  const side = (
    convs: (FloatConv | null)[],
    fields: { name: string; type: ResolvedType }[],
    ty: ResolvedType,
  ): { c: FloatConv | null; ty: ResolvedType } =>
    convs.every((c) => c === null)
      ? { c: null, ty }
      : { c: { toF64: false, fields: convs }, ty: { kind: "composite", name: null, fields } };
  const l = side(lconvs, ltys, lt);
  const r = side(rconvs, rtys, rt);
  return { lc: l.c, rc: r.c, lt: l.ty, rt: r.ty };
}

// withFloatConv wraps node in its composite field conversion ("rowFloat"); node itself for none.
function withFloatConv(node: RExpr, conv: FloatConv | null): RExpr {
  return conv === null ? node : { kind: "rowFloat", operand: node, conv };
}

// Direct row constructors compare by scalar operators. Adapt a bare label to the enum across
// from it, preserving explicit text casts. Nested pairs of records use record_eq (enum.md §6).
function resolveComparisonOperands(
  scope: Scope,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
) {
  const p = resolveOperatorOperands(scope, lhs, rhs, ag, params);
  const { rl, lt, rr, rt } = p;
  if (lt.kind !== "composite" || rt.kind !== "composite") return p;
  if (lhs.kind !== "row" || rhs.kind !== "row" || rl.kind !== "row" || rr.kind !== "row") {
    checkRecordFields(lt, rt, lhs, rhs);
    return p;
  }
  for (let i = 0; i < lt.fields.length && i < rt.fields.length; i++) {
    const a = lt.fields[i]!;
    const b = rt.fields[i]!;
    if (b.type.kind === "enum" && isStringLiteral(lhs.fields[i]!)) {
      const adopted = adoptContainerParam(scope, lhs.fields[i]!, b.type, params)!;
      rl.fields[i] = adopted.node;
      a.type = adopted.type;
    } else if (a.type.kind === "enum" && isStringLiteral(rhs.fields[i]!)) {
      const adopted = adoptContainerParam(scope, rhs.fields[i]!, a.type, params)!;
      rr.fields[i] = adopted.node;
      b.type = adopted.type;
    } else {
      checkRecordFields(a.type, b.type, lhs.fields[i], rhs.fields[i]);
    }
  }
  return p;
}

// PostgreSQL's record_eq / record_cmp require the same field types, including integer widths.
function checkRecordFields(lt: ResolvedType, rt: ResolvedType, lhs?: Expr, rhs?: Expr): void {
  if (lt.kind !== "composite" || rt.kind !== "composite") return;
  if (lt.fields.length !== rt.fields.length) {
    throw typeError("cannot compare records of different sizes").noHint();
  }
  for (let i = 0; i < lt.fields.length; i++) {
    const a = lt.fields[i]!.type;
    const b = rt.fields[i]!.type;
    // In a row facing a named composite, a bare string has no text coercion.
    const lu = rt.name !== null && lhs?.kind === "row" && isStringLiteral(lhs.fields[i]!);
    const ru = lt.name !== null && rhs?.kind === "row" && isStringLiteral(rhs.fields[i]!);
    if (lu || ru || !resolvedTypeEqual(a, b)) {
      throw typeError(
        `cannot compare dissimilar column types ${lu ? "unknown" : rtName(a)} and ${ru ? "unknown" : rtName(b)} at record column ${i + 1}`,
      ).noHint();
    }
  }
}

// castToText converts a resolved operand of type t to text (casts.toml, types.md §5) — the explicit
// `x::text` cast and the `text || anynonarray` operand rendering (string-functions.md §5) share it.
// target is the text-family cast target (text, or varchar whose length varcharLen truncates).
// Range sources stay 0A000.
export function castToText(
  node: RExpr,
  t: ResolvedType,
  target: ScalarType,
  varcharLen: number | null,
  params: ParamTypes,
): RExpr {
  // The planner's trap classification (casts.toml, planner.md §3.5).
  const trap = castTrapClass(t, "text", null);
  const cast: RExpr = {
    kind: "cast",
    target,
    typmod: null,
    varcharLen,
    temporal: null,
    operand: node,
    trap,
  };
  switch (t.kind) {
    // A NULL adapts (NULL → NULL, no truncation needed).
    case "null":
      return node;
    // text → text: the identity, UNLESS a varchar(n) length is present — then it becomes a real cast
    // node that silently truncates to n code points at eval.
    case "text":
      return varcharLen !== null ? cast : node;
    // bpchar → text strips the trailing spaces (bpchar.md §6).
    case "bpchar":
      return cast;
    case "int":
    case "decimal":
    case "float":
    case "bool":
    // host → text / varchar(n) runs the type's output (host-types.md §5.1); immutable, and
    // trap-free with equal results for equal values (castTrapClass, layout-classes.md §13.1).
    case "host":
      // timestamptz → text reads the session zone, so it is STABLE (42P17 in an index expression),
      // as PG's timestamptz_out is; so does a host type naming timestamptz_io.
      params.nonimmutable ||= rtRendersInZone(t);
      return cast;
    // array → text (spec/design/array.md §7): array_out renders {…} per row. Explicit only, like the
    // scalar casts above. Handled by arrayCast (toElem null). A timestamptz anywhere in the element
    // type renders in the session zone, so the cast is then STABLE (timezones.md §9.5).
    case "array":
      params.nonimmutable ||= containsTimestamptz(t.elem);
      return { kind: "arrayCast", toElem: null, operand: node, typmod: null };
    // composite → text (spec/design/composite.md §8): record_out renders (…) per row. Explicit
    // only, like the array cast; a timestamptz anywhere in the type renders in the session zone, so
    // the cast is then STABLE. An anonymous ROW(…) renders the same way. A varchar(n) length wraps
    // it in the ordinary text cast (truncation).
    case "composite": {
      params.nonimmutable ||= containsTimestamptz(t);
      const cc: RExpr = { kind: "compositeCast", to: null, operand: node };
      return varcharLen === null ? cc : { ...cast, operand: cc };
    }
    // enum → text / varchar(n) renders the label (enum_out, spec/design/enum.md §2). Stable, as
    // PostgreSQL's enum_out, so it is not admitted in an index expression (42P17).
    case "enum": {
      params.nonimmutable = true;
      const cc: RExpr = { kind: "compositeCast", to: null, operand: node };
      return varcharLen === null ? cc : { ...cast, operand: cc };
    }
    default:
      throw engineError("feature_not_supported", "casting to text is not supported yet");
  }
}

// castToBpchar converts a resolved operand of type t to bpchar with the char(n) length len (the
// explicit cast — spec/design/bpchar.md §6): a bpchar or text value keeps its string, any other scalar
// with a text cast renders through castToText, then the length pads or cuts at eval.
export function castToBpchar(
  node: RExpr,
  t: ResolvedType,
  len: number | null,
  params: ParamTypes,
): RExpr {
  const toBpchar = (operand: RExpr, from: ResolvedType): RExpr => ({
    kind: "cast",
    target: "bpchar",
    typmod: null,
    varcharLen: len,
    temporal: null,
    operand,
    trap: castTrapClass(from, "bpchar", null),
  });
  if (t.kind === "null") return node;
  if (t.kind === "bpchar" && len === null) return node;
  if (t.kind === "bpchar" || t.kind === "text") return toBpchar(node, t);
  return toBpchar(castToText(node, t, "text", null, params), t);
}

// bpcharToText is the implicit bpchar → text cast over a resolved bpchar operand (bpchar.md §6): a
// text-only operator or function reads the value with its trailing spaces stripped.
export function bpcharToText(node: RExpr): RExpr {
  return {
    kind: "cast",
    target: "text",
    typmod: null,
    varcharLen: null,
    temporal: null,
    operand: node,
    trap: castTrapClass({ kind: "bpchar" }, "text", null),
  };
}

// textOperand is a resolved operand of a text-only operator or function as text: a bpchar operand
// through bpcharToText, anything else unchanged.
export function textOperand(r: { node: RExpr; type: ResolvedType }): {
  node: RExpr;
  type: ResolvedType;
} {
  if (r.type.kind === "bpchar") return { node: bpcharToText(r.node), type: { kind: "text" } };
  return r;
}

// matchSubject is the subject of LIKE / ILIKE / SIMILAR TO / a regex match over a bpchar value
// (bpchar.md §7): the PADDED value is matched, so the node passes it through an identity bpchar cast
// classified as lossy — the match can separate equal bpchar values ('a' = 'a  '), so the planner must
// not push the predicate into a body that matches rows (planner.md §3.2). Any other subject is
// unchanged.
export function matchSubject(r: { node: RExpr; type: ResolvedType }): {
  node: RExpr;
  type: ResolvedType;
} {
  if (r.type.kind !== "bpchar") return r;
  return {
    node: {
      kind: "cast",
      target: "bpchar",
      typmod: null,
      varcharLen: null,
      temporal: null,
      operand: r.node,
      trap: "lossy",
    },
    type: { kind: "text" },
  };
}

// promoteBpcharText makes a bpchar × text comparison compare as text (spec/design/bpchar.md §5,
// compare.toml promote-to-text): the bpchar operand takes the implicit bpchar → text cast, which
// strips its trailing spaces. Any other pair is returned unchanged.
export function promoteBpcharText(
  rl: RExpr,
  lt: ResolvedType,
  rr: RExpr,
  rt: ResolvedType,
): [RExpr, RExpr] {
  if (lt.kind === "bpchar" && rt.kind === "text") return [bpcharToText(rl), rr];
  if (lt.kind === "text" && rt.kind === "bpchar") return [rl, bpcharToText(rr)];
  return [rl, rr];
}

// narrowExactFloatConstant rewrites a comparison of an f32 operand with an f64 constant that is
// exactly an f32 value (`f32col = 2.5`, PostgreSQL's float48eq) to the f32 comparison with that
// constant: the same comparison, since widening f32 to f64 is exact and order-preserving, so a float
// key keeps its bounds (builtin-registration.md §8 item 14). Any other pair is returned unchanged.
function narrowExactFloatConstant(p: {
  rl: RExpr;
  lt: ResolvedType;
  rr: RExpr;
  rt: ResolvedType;
}): { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType } {
  const narrow = (c: RExpr): RExpr | null => {
    if (c.kind !== "constFloat" || c.ty !== "f64") return null;
    const f = Math.fround(c.value);
    // Exactly an f32 (NaN is not: it never equals itself, as in Go's and Rust's check).
    if (f !== c.value) return null;
    return { kind: "constFloat", ty: "f32", value: f };
  };
  const f32: ResolvedType = { kind: "float", ty: "f32" };
  if (p.lt.kind === "float" && p.lt.ty === "f32" && p.rt.kind === "float" && p.rt.ty === "f64") {
    const n = narrow(p.rr);
    if (n !== null) return { rl: p.rl, lt: p.lt, rr: n, rt: f32 };
  } else if (
    p.lt.kind === "float" &&
    p.lt.ty === "f64" &&
    p.rt.kind === "float" &&
    p.rt.ty === "f32"
  ) {
    const n = narrow(p.rl);
    if (n !== null) return { rl: n, lt: f32, rr: p.rr, rt: p.rt };
  }
  return p;
}

// operandOrSibling is an operator operand's type, or for a bare NULL its sibling's: PostgreSQL's
// unknown operand assumes the other operand's type.
export function operandOrSibling(t: ResolvedType, sibling: ResolvedType): ResolvedType {
  return t.kind === "null" ? sibling : t;
}

// adaptBpcharArms unifies bpchar and text arms of a CASE / COALESCE / GREATEST / LEAST
// (spec/design/bpchar.md §5): when the arms are all text / bpchar / NULL and at least one is bpchar,
// the common type is the type of the FIRST arm in order that is not a bare string literal
// (PostgreSQL's select_common_type: an unknown literal is skipped, and the two types cast implicitly
// both ways, so the first one never switches). Each arm then converts to it: a bpchar arm to text is
// stripped, a text value to bpchar is retyped, a string literal becomes a bpchar constant. Any other
// arm set is left alone. exprs, nodes and types are parallel; nodes and types are updated in place.
export function adaptBpcharArms(
  exprs: readonly Expr[],
  nodes: RExpr[],
  types: ResolvedType[],
  order: readonly number[],
): void {
  const textLike = (t: ResolvedType): boolean =>
    t.kind === "text" || t.kind === "bpchar" || t.kind === "null";
  if (!types.some((t) => t.kind === "bpchar") || !types.every(textLike)) return;
  const literal = (i: number): boolean => {
    const e = exprs[i]!;
    return e.kind === "literal" && e.literal.kind === "text";
  };
  const first = order.find((i) => types[i]!.kind !== "null" && !literal(i));
  const target: ResolvedType = first === undefined ? { kind: "bpchar" } : types[first]!;
  for (let i = 0; i < types.length; i++) {
    const t = types[i]!;
    if (t.kind === "null" || t.kind === target.kind) continue;
    const node = nodes[i]!;
    if (target.kind === "bpchar") {
      nodes[i] =
        node.kind === "constText"
          ? { kind: "constBpchar", value: node.value }
          : {
              kind: "cast",
              target: "bpchar",
              typmod: null,
              varcharLen: null,
              temporal: null,
              operand: node,
              trap: castTrapClass({ kind: "text" }, "bpchar", null),
            };
    } else {
      nodes[i] = bpcharToText(node);
    }
    types[i] = target;
  }
}

// The type a bare parameter takes as a CASE result, or a COALESCE / GREATEST / LEAST argument: the
// expression's unified type when it is a scalar or an enum (api.md §5, spec/design/enum.md §2), else
// null (no context).
function unifiedParamType(unified: ResolvedType): ColType | null {
  if (unified.kind === "enum") return { kind: "enum", t: unified.t };
  if (unified.kind === "host") return hostColType(unified.t);
  const hint = scalarForParamHint(unified);
  return hint === null ? null : scalarColType(hint);
}
