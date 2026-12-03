// The 2BP01 dependent-object Detail (spec/design/error-fields.md §9.11): PostgreSQL's
// reportDependentObjects lists, one `{dependent} depends on {referenced}` line each, every object a
// refused drop would have to remove with it — each direct dependent of the dropped object and,
// depth-first, each object that depends on a listed one. Siblings are ordered by their description's
// UTF-8 bytes (PostgreSQL orders them by OID — §9.7), an object reached twice is listed once at its
// first place, and past 100 lines the rest are summarized. The walk reads a DepCatalog the executor
// builds from its visible snapshots; nothing here depends on map iteration order.

import type { Expr } from "./ast.ts";
import type { Column, CompositeType, DomainType, SequenceDef, Table, ViewDef } from "./catalog.ts";
import { checkReferencedColumns } from "./executor.ts";
import { exprNamesType } from "./generated.ts";
import { quoteIdentifier, textNamesIdentifier } from "./parser.ts";
import { userTypeName } from "./types.ts";
import { compareTextC } from "./value.ts";

// DepObject is one object of the walk, with enough identity to describe it and find its dependents.
export type DepObject =
  | { kind: "table"; name: string }
  | { kind: "view"; name: string; materialized: boolean }
  | { kind: "index"; name: string }
  | { kind: "sequence"; name: string }
  | { kind: "type"; name: string }
  | { kind: "column"; table: string; column: string }
  | { kind: "field"; type: string; field: string }
  | { kind: "default"; relation: string; column: string; view: boolean }
  | { kind: "constraint"; table: string; name: string }
  | { kind: "domainConstraint"; name: string };

// DepCatalog is the catalog the walk reads: every visible table (the main database's, then the
// session's temporary ones), every view of both domains, every sequence, and the user types.
export type DepCatalog = {
  tables: Table[];
  views: ViewDef[];
  sequences: SequenceDef[];
  composites: CompositeType[];
  domains: DomainType[];
  // namesSequence reports whether persisted default text names the sequence (a constant nextval /
  // currval / setval argument — sequences.md §1).
  namesSequence: (exprText: string, seq: string) => boolean;
};

// MAX_REPORTED_DEPS is PostgreSQL's MAX_REPORTED_DEPS: the most dependent lines listed before the
// rest are summarized.
const MAX_REPORTED_DEPS = 100;

// describeDep is PostgreSQL's getObjectDescription for the objects jed records (§9.11): a relation or
// type name is quoted by jed's identifier rule; column and constraint names are verbatim.
export function describeDep(o: DepObject): string {
  switch (o.kind) {
    case "table":
      return `table ${quoteIdentifier(o.name)}`;
    case "view":
      return `${o.materialized ? "materialized view" : "view"} ${quoteIdentifier(o.name)}`;
    case "index":
      return `index ${quoteIdentifier(o.name)}`;
    case "sequence":
      return `sequence ${quoteIdentifier(o.name)}`;
    case "type":
      return `type ${quoteIdentifier(o.name)}`;
    case "column":
      return `column ${o.column} of table ${quoteIdentifier(o.table)}`;
    case "field":
      return `column ${o.field} of composite type ${quoteIdentifier(o.type)}`;
    case "default":
      return `default value for column ${o.column} of ${o.view ? "view" : "table"} ${quoteIdentifier(o.relation)}`;
    case "constraint":
      return `constraint ${o.name} on table ${quoteIdentifier(o.table)}`;
    case "domainConstraint":
      return `constraint ${o.name}`;
  }
}

// DepEdge is one dependency: `dep` depends on `ref` (the object it was reached through).
export type DepEdge = { dep: DepObject; ref: DepObject };

// dependentsDetail is the 2BP01 Detail of dropping `roots` (in statement order): undefined when the
// walk lists nothing. An object among the roots is never listed, and a foreign key on a dropped table
// is not a dependent of another dropped table.
export function dependentsDetail(cat: DepCatalog, roots: DepObject[]): string | undefined {
  const lines: string[] = [];
  const visited = new Set<string>();
  for (const r of roots) visited.add(describeDep(r));
  const droppedTables = new Set<string>();
  for (const r of roots) if (r.kind === "table") droppedTables.add(r.name);
  // The targets are walked in reverse statement order: PostgreSQL reports its deletion list
  // backwards (error-fields.md §9.11).
  for (let i = roots.length - 1; i >= 0; i--) {
    walk(cat, roots[i]!, true, droppedTables, visited, lines);
  }
  return formatDependentLines(lines);
}

// edgesDetail is the 2BP01 Detail of a drop whose direct dependents the caller lists (the foreign
// keys a dropped key backs, the views reading a dropped identity's sequence): each is walked like a
// listed dependent, sorted, deduplicated, and summarized like dependentsDetail's.
export function edgesDetail(cat: DepCatalog, edges: DepEdge[]): string | undefined {
  const lines: string[] = [];
  const visited = new Set<string>();
  for (const e of edges) visited.add(describeDep(e.ref));
  visitEdges(cat, edges, new Set(), visited, lines);
  return formatDependentLines(lines);
}

// formatDependentLines joins the lines, keeping the first MAX_REPORTED_DEPS and summarizing the rest.
function formatDependentLines(lines: string[]): string | undefined {
  if (lines.length === 0) return undefined;
  if (lines.length <= MAX_REPORTED_DEPS) return lines.join("\n");
  const rest = lines.length - MAX_REPORTED_DEPS;
  const noun = rest === 1 ? "object" : "objects";
  return [
    ...lines.slice(0, MAX_REPORTED_DEPS),
    `and ${rest} other ${noun} (see server log for list)`,
  ].join("\n");
}

// sortEdges orders sibling edges by their dependent's description bytes, then their referenced
// object's (a deterministic order for the same dependent reached twice).
function sortEdges(edges: DepEdge[]): DepEdge[] {
  return [...edges].sort(
    (a, b) =>
      compareTextC(describeDep(a.dep), describeDep(b.dep)) ||
      compareTextC(describeDep(a.ref), describeDep(b.ref)),
  );
}

// walk lists obj's dependents depth-first: each new one is a line, followed at once by its own.
function walk(
  cat: DepCatalog,
  obj: DepObject,
  root: boolean,
  droppedTables: Set<string>,
  visited: Set<string>,
  lines: string[],
): void {
  visitEdges(cat, dependentsOf(cat, obj, root, droppedTables), droppedTables, visited, lines);
}

// visitEdges lists one object's sibling dependents in order, each followed by its own dependents.
function visitEdges(
  cat: DepCatalog,
  edges: DepEdge[],
  droppedTables: Set<string>,
  visited: Set<string>,
  lines: string[],
): void {
  for (const e of sortEdges(edges)) {
    const d = describeDep(e.dep);
    if (visited.has(d)) continue;
    visited.add(d);
    lines.push(`${d} depends on ${describeDep(e.ref)}`);
    walk(cat, e.dep, false, droppedTables, visited, lines);
  }
}

// dependentsOf is obj's direct dependents (§9.11 "Who depends on what"). A listed (non-root) view or
// column has the dependents it would have as a root; every other listed object has none.
function dependentsOf(
  cat: DepCatalog,
  obj: DepObject,
  root: boolean,
  droppedTables: Set<string>,
): DepEdge[] {
  switch (obj.kind) {
    case "view":
      return viewsReading(cat, obj, "view", obj.name, null);
    case "column":
      return columnDependents(cat, obj);
    case "table":
      return root ? tableDependents(cat, obj, droppedTables) : [];
    case "sequence":
      return root ? sequenceDependents(cat, obj) : [];
    // A listed domain's dependents are those of a dropped domain (error-fields.md §9.11).
    case "type":
      return root || cat.domains.some((d) => d.name === obj.name) ? typeDependents(cat, obj) : [];
    default:
      return [];
  }
}

// viewsReading is the views (and materialized views) whose dependency list names the object `name`
// of kind `kind` — when column is set, a table dependency that references that column.
export function viewsReading(
  cat: DepCatalog,
  ref: DepObject,
  kind: ViewDef["deps"][number]["kind"],
  name: string,
  column: string | null,
): DepEdge[] {
  const out: DepEdge[] = [];
  for (const v of cat.views) {
    const hit = v.deps.some(
      (d) => d.kind === kind && d.name === name && (column === null || d.columns.includes(column)),
    );
    if (hit) out.push({ dep: viewObject(v), ref });
  }
  return out;
}

function viewObject(v: ViewDef): DepObject {
  return { kind: "view", name: v.name, materialized: v.materialized === true };
}

function findTable(cat: DepCatalog, name: string): Table | undefined {
  return cat.tables.find((t) => t.name === name);
}

// ownedSequenceViews is the views reading the sequences a table (or one of its columns, ordinal ci)
// owns, each against its sequence: the sequence goes with its owner, so its readers are dependents.
function ownedSequenceViews(cat: DepCatalog, table: string, ci: number | null): DepEdge[] {
  const out: DepEdge[] = [];
  for (const s of cat.sequences) {
    const owner = s.ownedBy;
    if (owner === undefined || owner.table !== table) continue;
    if (ci !== null && owner.column !== ci) continue;
    out.push(...viewsReading(cat, { kind: "sequence", name: s.name }, "sequence", s.name, null));
  }
  return out;
}

// tableDependents: the views reading the table, the views reading a sequence it owns, and the
// foreign keys of other (not dropped) tables that reference it.
function tableDependents(
  cat: DepCatalog,
  obj: { kind: "table"; name: string },
  droppedTables: Set<string>,
): DepEdge[] {
  const out = viewsReading(cat, obj, "table", obj.name, null);
  out.push(...ownedSequenceViews(cat, obj.name, null));
  for (const child of cat.tables) {
    if (child.name === obj.name || droppedTables.has(child.name)) continue;
    for (const fk of child.fks) {
      if (fk.refTable === obj.name) {
        out.push({ dep: { kind: "constraint", table: child.name, name: fk.name }, ref: obj });
      }
    }
  }
  return out;
}

// exprReads reports whether a stored expression reads column ci of table (unparsed text falls back to
// the identifier-token scan).
function exprReads(
  table: Table,
  e: { exprText: string; expr: Expr; unparsed?: true },
  ci: number,
): boolean {
  if (e.unparsed) return textNamesIdentifier(e.exprText, table.columns[ci]!.name);
  return checkReferencedColumns(e.expr, table.columns).includes(ci);
}

// columnDependents: the generated columns reading it, the views reading it, the foreign keys
// referencing it (a self-reference that also uses it locally goes with it), an EXCLUDE constraint
// whose predicate (not element) reads it, and the views reading a sequence it owns.
function columnDependents(
  cat: DepCatalog,
  obj: { kind: "column"; table: string; column: string },
): DepEdge[] {
  const table = findTable(cat, obj.table);
  if (table === undefined) return [];
  const ci = table.columns.findIndex((c) => c.name === obj.column);
  if (ci < 0) return [];
  const out: DepEdge[] = [];
  table.columns.forEach((c, j) => {
    if (j !== ci && c.generated && exprReads(table, c.generated, ci)) {
      out.push({ dep: { kind: "column", table: table.name, column: c.name }, ref: obj });
    }
  });
  out.push(...viewsReading(cat, obj, "table", table.name, obj.column));
  for (const child of cat.tables) {
    for (const fk of child.fks) {
      if (fk.refTable !== table.name || !fk.refColumns.includes(ci)) continue;
      if (child.name === table.name && fk.columns.includes(ci)) continue;
      out.push({ dep: { kind: "constraint", table: child.name, name: fk.name }, ref: obj });
    }
  }
  for (const ex of table.exclusions) {
    if (ex.elements.some((el) => el.column === ci)) continue;
    const index = table.indexes.find((ix) => ix.name === ex.index);
    if (index?.predicate !== undefined && exprReads(table, index.predicate, ci)) {
      out.push({ dep: { kind: "constraint", table: table.name, name: ex.name }, ref: obj });
    }
  }
  out.push(...ownedSequenceViews(cat, table.name, ci));
  return out;
}

// sequenceDependents: the table and view column defaults naming the sequence (and its owning
// column's default), and the views reading it.
function sequenceDependents(cat: DepCatalog, obj: { kind: "sequence"; name: string }): DepEdge[] {
  const out: DepEdge[] = [];
  for (const t of cat.tables) {
    for (const c of t.columns) {
      if (c.defaultExpr !== null && cat.namesSequence(c.defaultExpr.exprText, obj.name)) {
        out.push({ dep: tableDefault(t, c), ref: obj });
      }
    }
  }
  for (const v of cat.views) {
    for (let i = 0; i < v.defaults.length; i++) {
      const d = v.defaults[i];
      if (d != null && cat.namesSequence(d.exprText, obj.name)) {
        out.push({
          dep: { kind: "default", relation: v.name, column: v.columns[i]!, view: true },
          ref: obj,
        });
      }
    }
  }
  const seq = cat.sequences.find((s) => s.name === obj.name);
  if (seq?.ownedBy !== undefined) {
    const owner = findTable(cat, seq.ownedBy.table);
    const col = owner?.columns[seq.ownedBy.column];
    if (owner !== undefined && col !== undefined)
      out.push({ dep: tableDefault(owner, col), ref: obj });
  }
  out.push(...viewsReading(cat, obj, "sequence", obj.name, null));
  return out;
}

function tableDefault(t: Table, c: Column): DepObject {
  return { kind: "default", relation: t.name, column: c.name, view: false };
}

// declaredTypeName is the user type a column, field, or domain is declared with: its domain when it
// has one, else the composite or enum type it names (through one array level).
function declaredTypeName(x: {
  type: Column["type"];
  domain?: { name: string } | null;
}): string | null {
  if (x.domain != null) return x.domain.name;
  return userTypeName(x.type);
}

// typeDependents: the table columns and composite fields declared with the type, the domains over
// it, the stored expressions naming it, and the views reading it. A listed column takes its own
// default and generation expression, and every CHECK or index reading it, with it.
function typeDependents(cat: DepCatalog, obj: { kind: "type"; name: string }): DepEdge[] {
  const ty = obj.name;
  const out: DepEdge[] = [];
  const names = (e: { exprText: string; expr: Expr; unparsed?: true }): boolean =>
    e.unparsed ? textNamesIdentifier(e.exprText, ty) : exprNamesType(e.expr, ty);
  // A view's or materialized view's own columns are never listed as columns of a type: a materialized
  // view's storage table is skipped (error-fields.md §9.11).
  const viewNames = new Set(cat.views.map((v) => v.name));
  for (const t of cat.tables) {
    if (viewNames.has(t.name)) continue;
    const listed: number[] = [];
    t.columns.forEach((c, ci) => {
      if (declaredTypeName(c) === ty) {
        listed.push(ci);
        out.push({ dep: { kind: "column", table: t.name, column: c.name }, ref: obj });
      }
    });
    const readsListed = (e: { exprText: string; expr: Expr; unparsed?: true }): boolean =>
      listed.some((ci) => exprReads(t, e, ci));
    t.columns.forEach((c, ci) => {
      if (listed.includes(ci)) return;
      if (c.defaultExpr !== null && names(c.defaultExpr)) {
        out.push({ dep: tableDefault(t, c), ref: obj });
      }
      if (c.generated && names(c.generated)) {
        out.push({ dep: { kind: "column", table: t.name, column: c.name }, ref: obj });
      }
    });
    for (const ck of t.checks) {
      if (names(ck) && !readsListed(ck)) {
        out.push({ dep: { kind: "constraint", table: t.name, name: ck.name }, ref: obj });
      }
    }
    for (const ix of t.indexes) {
      const readsColumn = ix.keys.some((k) =>
        k.kind === "column" ? listed.includes(k.column) : readsListed(k),
      );
      const predicateReads = ix.predicate !== undefined && readsListed(ix.predicate);
      if (readsColumn || predicateReads) continue;
      const hit =
        ix.keys.some((k) => k.kind === "expr" && names(k)) ||
        (ix.predicate !== undefined && names(ix.predicate));
      if (hit) out.push({ dep: { kind: "index", name: ix.name }, ref: obj });
    }
  }
  for (const ct of cat.composites) {
    for (const f of ct.fields) {
      if (declaredTypeName(f) === ty) {
        out.push({ dep: { kind: "field", type: ct.name, field: f.name }, ref: obj });
      }
    }
  }
  for (const d of cat.domains) {
    if (d.name === ty) continue;
    const base = d.baseDomain !== null ? d.baseDomain.name : userTypeName(d.type);
    if (base === ty) out.push({ dep: { kind: "type", name: d.name }, ref: obj });
    if (d.default !== null && names(d.default)) {
      out.push({ dep: { kind: "type", name: d.name }, ref: obj });
    }
    for (const ck of d.checks) {
      if (names(ck)) out.push({ dep: { kind: "domainConstraint", name: ck.name }, ref: obj });
    }
  }
  out.push(...viewsReading(cat, obj, "type", ty, null));
  return out;
}
