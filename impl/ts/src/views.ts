// Views (spec/design/views.md): the planning-trace shapes and the pure text helpers — `*` freezing
// (§5), the persisted dependency list (§6), the RENAME / DROP COLUMN token rewrites (§7), and the
// output-name rules (§1). The Engine methods that plan a view body (CREATE / DROP VIEW, reading a
// view as the equivalent derived table §4, re-validation after ALTER TABLE §8) live in executor.ts.
// Mirrors impl/rust/src/executor/views.rs and impl/go views.go.
//
// A view is stored as canonical token text and planned again at every use. The trace is how the
// engine learns what that text binds to: while a view body is planned at CREATE VIEW, at
// re-validation, or before a rewrite, the planner records into Engine.viewTrace
//   - each FROM item that binds a catalog table or view, keyed by the position of its table-name
//     token (TableRefPos);
//   - each base-table column a name in the body binds to (bare, qualified, correlated, USING /
//     NATURAL on both sides, and `*` expansions);
//   - each written `*` / `rel.*` / `(rel).*` select item with the columns it expanded to.
//
// Positions are token indices into lex(definition), so every edit is a token edit on the stored text
// followed by the canonical re-render (format.md *Check-expression text*). A nested view reference
// records only the view itself: its own body is planned with the trace suspended.

import type { CheckOption, TableRef, TableRefPos, ViewOption } from "./ast.ts";
import type { Table, ViewDef, ViewDep, ViewDepKind } from "./catalog.ts";
import { type EngineError, engineError } from "./errors.ts";
import { type ResolvedType, temporalTypmodText } from "./executor.ts";
import type { OutputDecl } from "./resolve.ts";
import { rtName } from "./scope.ts";
import { compareViewDeps } from "./format.ts";
import { lex } from "./lexer.ts";
import { parenthesizedNameAt, renderTokens } from "./parser.ts";
import type { Token } from "./token.ts";
import { compareTextC } from "./value.ts";
import { hostTypmodName } from "./host_typmod.ts";
import { rtIsInterval, rtIsTimestamp, rtIsTimestamptz } from "./host_type.ts";

// TraceItem is one traced FROM item (views.md §7): what it binds and where it is written.
export type TraceItem = { kind: ViewDepKind; name: string; pos: TableRefPos };

// StarForm is how a star is written: `*`, `rel.*`, or `(rel).*` — the columns of a whole-row reference
// (grammar.md §15).
export type StarForm = "bare" | "qualified" | "row";

// TraceStar is one written star and the columns it expanded to (views.md §5): each column with the
// label it renders under (null = a bare `"column"`).
export type TraceStar = { form: StarForm; cols: [string | null, string][] };

// ViewTrace is what one traced planning pass of a view body binds (views.md §5/§6/§7).
export class ViewTrace {
  // The catalog signatures selected by this body, used at DROP only (§6.3).
  calls: string[] = [];
  // The FROM items that bind a catalog table or view, keyed by the table-name token position. Keyed
  // (not appended) because a pushed-down derived body is planned twice.
  items: Map<number, TraceItem> = new Map();
  // The built-in jed_ catalog relations the body names (privilege-checked at CREATE, §9).
  catalogRels: Set<string> = new Set();
  // Every referenced base-table column: table name → column ordinals.
  columns: Map<string, Set<number>> = new Map();
  // Each written star's expansion, keyed by its token position: that of the `*` of a `(rel).*`, else of
  // the item's first token.
  stars: Map<number, TraceStar> = new Map();
  // Every referenced column of a view: view name → column ordinals. Not a persisted dependency (§6):
  // re-validation after CREATE OR REPLACE VIEW reads it (§8).
  viewColumns: Map<string, Set<number>> = new Map();
  // The sequences the body names in a constant nextval / currval / setval argument (§6).
  sequences: Set<string> = new Set();
  // The composite types the body names as a type (§6); the output column types join at CREATE.
  types: Set<string> = new Set();
  // Whether the body reads a temporary relation or sequence, so the view is temporary (§10).
  readsTemp = false;

  addColumn(table: string, ordinal: number): void {
    addOrdinal(this.columns, table, ordinal);
  }

  addViewColumn(view: string, ordinal: number): void {
    addOrdinal(this.viewColumns, view, ordinal);
  }

  // itemsInOrder is the traced FROM items in ascending token-position order.
  itemsInOrder(): TraceItem[] {
    return [...this.items.keys()].sort((a, b) => a - b).map((k) => this.items.get(k)!);
  }
}

function addOrdinal(map: Map<string, Set<number>>, name: string, ordinal: number): void {
  let set = map.get(name);
  if (set === undefined) {
    set = new Set();
    map.set(name, set);
  }
  set.add(ordinal);
}

// viewNotSupported is the 0A000 every view-only narrowing raises.
export function viewNotSupported(msg: string): EngineError {
  return engineError("feature_not_supported", msg);
}

// renamedBaseTable is a copy of a base table (or CTE relation) relabeled by a FROM item's column
// alias list (grammar.md §15): the first list.length columns take the new names, the rest keep
// theirs; a longer list is 42P10. The copy keeps the table name, so the relation still reads the
// table's own store — the rename is a pure resolution-time relabeling.
export function renamedBaseTable(table: Table, tref: TableRef, list: string[]): Table {
  const label = tref.alias ?? tref.name;
  if (list.length > table.columns.length) {
    throw engineError(
      "invalid_column_reference",
      `table "${label}" has ${table.columns.length} columns available but ${list.length} columns specified`,
    );
  }
  return {
    ...table,
    columns: table.columns.map((c, i) => (i < list.length ? { ...c, name: list[i]! } : c)),
  };
}

// viewColumnTypeText is the type text of a view output column (introspection.md §5, views.md §1.2):
// the result type with the typmod the column keeps applied at a scalar leaf (`varchar(3)`,
// `decimal(5,2)`, the element of `decimal(5,2)[]` — array.md §13), and an untyped NULL as text.
export function viewColumnTypeText(t: ResolvedType, tm: OutputDecl): string {
  if (tm.domain != null) return tm.domain.name + (tm.domain.element ? "[]" : "");
  if (t.kind === "array") return `${viewColumnTypeText(t.elem, tm)}[]`;
  if (t.kind === "null") return "text";
  if (t.kind === "text" && tm.varcharLen !== null) return `varchar(${tm.varcharLen})`;
  if (t.kind === "bpchar" && tm.varcharLen !== null) return `bpchar(${tm.varcharLen})`;
  if (t.kind === "decimal" && tm.decimal !== null) {
    return `decimal(${tm.decimal.precision},${tm.decimal.scale})`;
  }
  if ((rtIsTimestamp(t) || rtIsTimestamptz(t) || rtIsInterval(t)) && tm.temporal !== null) {
    return rtName(t) + temporalTypmodText(tm.temporal);
  }
  if (t.kind === "host" && tm.host !== null) return hostTypmodName(t.t, tm.host);
  return rtName(t);
}

// viewOutputNames is the view's output column names (views.md §1): the column list applied over the
// body's names left to right. A longer list is 42601; a duplicate final name is 42701; no column is
// 0A000.
export function viewOutputNames(bodyNames: string[], list: string[] | null): string[] {
  const names = bodyNames.slice();
  if (list !== null) {
    if (list.length > names.length) {
      throw engineError("syntax_error", "CREATE VIEW specifies more column names than columns");
    }
    list.forEach((n, i) => {
      names[i] = n;
    });
  }
  for (let i = 0; i < names.length; i++) {
    if (names.slice(0, i).includes(names[i]!)) {
      throw engineError("duplicate_column", `column "${names[i]}" specified more than once`);
    }
  }
  if (names.length === 0) throw viewNotSupported("a view must have at least one column");
  return names;
}

// quoted is the quoted-identifier token every engine-substituted name is written as (views.md §5/§7).
export function quoted(name: string): Token {
  return { kind: "quotedIdent", str: name };
}

const AS_TOKEN: Token = { kind: "word", word: "as" };

// freezeStars replaces every traced written star in the definition's tokens by its expansion
// (views.md §5): a labeled column as `"label" . "column"`, an unlabeled one as `"column"`,
// comma-separated.
export function freezeStars(tokens: Token[], trace: ViewTrace): string {
  // Keyed by the star's first token, with the token after its last.
  const stars = new Map<number, { cols: TraceStar["cols"]; end: number }>();
  for (const [pos, { form, cols }] of trace.stars) {
    if (form === "row") {
      // `( rel ) . *`; the name may stand in several parentheses.
      const dot = pos - 1;
      const name = parenthesizedNameAt(tokens, dot);
      stars.set(name - (dot - 1 - name), { cols, end: pos + 1 });
    } else {
      stars.set(pos, { cols, end: pos + (form === "qualified" ? 3 : 1) });
    }
  }
  const out: Token[] = [];
  let i = 0;
  while (i < tokens.length) {
    if (tokens[i]!.kind === "eof") break;
    const star = stars.get(i);
    if (star === undefined) {
      out.push(tokens[i]!);
      i++;
      continue;
    }
    star.cols.forEach(([label, column], k) => {
      if (k > 0) out.push({ kind: "comma" });
      if (label !== null) {
        out.push(quoted(label));
        out.push({ kind: "dot" });
      }
      out.push(quoted(column));
    });
    i = star.end;
  }
  return renderTokens(out);
}

// sortDeps returns deps in ascending (name bytes, kind code) order, each table's columns in byte
// order.
export function sortDeps(deps: ViewDep[]): ViewDep[] {
  for (const d of deps) d.columns.sort(compareTextC);
  return deps.sort(compareViewDeps);
}

// outputCompositeNames adds the named composite types a view output column of type t carries — the
// type itself or an array's element type (views.md §6).
export function outputCompositeNames(t: ResolvedType, out: Set<string>): void {
  if (t.kind === "composite") {
    if (t.name !== null) out.add(t.name);
  } else if (t.kind === "array") {
    outputCompositeNames(t.elem, out);
  } else if (t.kind === "enum") {
    // An enum output column depends on its type exactly as a composite one (enum.md §4).
    out.add(t.t.name);
  }
}

// ViewOptionValues is the view options a WITH ( … ) or SET ( … ) list sets (views.md §16.2): each
// defined when the list names it.
export type ViewOptionValues = {
  checkOption?: CheckOption;
  securityBarrier?: boolean;
  securityInvoker?: boolean;
};

// duplicateViewOption is the 22023 a view option named twice raises (PostgreSQL's message).
export function duplicateViewOption(name: string): EngineError {
  return engineError("invalid_parameter_value", `parameter "${name}" specified more than once`);
}

// parseViewOptions validates a view option list (views.md §16.2), PostgreSQL's reloption rules: the
// names are check_option (local or cascaded, case-insensitive), security_barrier, and
// security_invoker (booleans); a name without a value is true. An unknown name, a repeated one, or a
// bad value is 22023.
export function parseViewOptions(options: ViewOption[]): ViewOptionValues {
  const out: ViewOptionValues = {};
  for (const opt of options) {
    const value = opt.value ?? "true";
    if (opt.name === "check_option") {
      if (out.checkOption !== undefined) throw duplicateViewOption(opt.name);
      const v = asciiLower(value);
      if (v === "local") out.checkOption = "local";
      else if (v === "cascaded") out.checkOption = "cascaded";
      else {
        throw engineError(
          "invalid_parameter_value",
          `invalid value for enum option "check_option": ${value}`,
        );
      }
    } else if (opt.name === "security_barrier" || opt.name === "security_invoker") {
      const key = opt.name === "security_barrier" ? "securityBarrier" : "securityInvoker";
      if (out[key] !== undefined) throw duplicateViewOption(opt.name);
      const b = parseReloptionBool(value);
      if (b === null) {
        throw engineError(
          "invalid_parameter_value",
          `invalid value for boolean option "${opt.name}": ${value}`,
        );
      }
      out[key] = b;
    } else {
      throw engineError("invalid_parameter_value", `unrecognized parameter "${opt.name}"`);
    }
  }
  return out;
}

function asciiLower(s: string): string {
  return s.replace(/[A-Z]/g, (c) => c.toLowerCase());
}

// parseReloptionBool is PostgreSQL's parse_bool (views.md §16.2): a case-insensitive prefix of true,
// false, yes, or no; on, or a prefix of off of at least two characters; 1 or 0.
function parseReloptionBool(value: string): boolean | null {
  const v = asciiLower(value);
  if (v.length === 0) return null;
  switch (v[0]) {
    case "t":
      return "true".startsWith(v) ? true : null;
    case "f":
      return "false".startsWith(v) ? false : null;
    case "y":
      return "yes".startsWith(v) ? true : null;
    case "n":
      return "no".startsWith(v) ? false : null;
    case "o":
      if (v === "on") return true;
      if (v.length >= 2 && "off".startsWith(v)) return false;
      return null;
    case "1":
      return v.length === 1 ? true : null;
    case "0":
      return v.length === 1 ? false : null;
    default:
      return null;
  }
}

// depsEqual reports whether two dependency lists are identical.
export function depsEqual(a: ViewDep[], b: ViewDep[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    const x = a[i]!;
    const y = b[i]!;
    if (x.kind !== y.kind || x.name !== y.name || x.columns.length !== y.columns.length) {
      return false;
    }
    for (let k = 0; k < x.columns.length; k++) if (x.columns[k] !== y.columns[k]) return false;
  }
  return true;
}

// viewsInDependencyOrder orders views so each follows every view it reads; ties in name byte order
// (views.md §11 — the CLI dump order). `sorted` is the views in name byte order.
export function viewsInDependencyOrder(sorted: ViewDef[]): ViewDef[] {
  const pending = sorted.slice();
  const out: ViewDef[] = [];
  while (pending.length > 0) {
    const ready = pending.findIndex((v) =>
      v.deps.every((d) => d.kind !== "view" || out.some((done) => done.name === d.name)),
    );
    if (ready < 0) throw new Error("view dependencies are acyclic");
    out.push(pending.splice(ready, 1)[0]!);
  }
  return out;
}

// ---------------------------------------------------------------------------------------------
// ALTER TABLE: rewrites (views.md §7) and re-validation (§8).
// ---------------------------------------------------------------------------------------------

// ViewAlterChange is what an ALTER TABLE / ALTER VIEW statement changed that the dependent views'
// text must follow (§7, §7.1): RENAME TO of the table or view, RENAME COLUMN of the column at
// `ordinal`, or any other action with the original ordinals of the columns it dropped (possibly
// none).
export type ViewAlterChange =
  | { kind: "renameRelation"; newName: string }
  | { kind: "renameColumn"; ordinal: number; newName: string }
  | { kind: "other"; dropped: number[] };

// ViewAlterPlan is the dependent views of a table or view captured before an ALTER TABLE / ALTER VIEW
// runs (§7/§7.1/§8): each view with the FROM items that bind the altered relation, as traced against
// the pre-statement catalog, and the relation's kind, pre-statement name, and column names.
export type ViewAlterPlan = {
  kind: ViewDepKind;
  table: string;
  columns: string[];
  views: { view: ViewDef; items: TraceItem[] }[];
};

// viewUsing is the first dependent view (name byte order) that references the table's column at the
// pre-statement ordinal `ordinal` (§6), or null.
export function viewUsing(plan: ViewAlterPlan, ordinal: number): string | null {
  return viewsUsing(plan, ordinal)[0] ?? null;
}

// viewsUsing is every dependent view (name byte order) that references the table's column at the
// pre-statement ordinal `ordinal` (§6).
export function viewsUsing(plan: ViewAlterPlan, ordinal: number): string[] {
  const column = plan.columns[ordinal]!;
  return plan.views
    .filter(({ view }) =>
      view.deps.some(
        (d) => d.kind === "table" && d.name === plan.table && d.columns.includes(column),
      ),
    )
    .map(({ view }) => view.name);
}

// forgetViews stops tracking the views a DROP COLUMN … CASCADE drops (§6): they no longer block the
// statement and are neither rewritten nor re-validated.
export function forgetViews(plan: ViewAlterPlan, dropped: Set<string>): void {
  plan.views = plan.views.filter(({ view }) => !dropped.has(view.name));
}

// alterBreaksView is the 0A000 an ALTER TABLE / ALTER VIEW raises when a dependent view would not
// survive it (§8).
export function alterBreaksView(plan: ViewAlterPlan, view: string): EngineError {
  return viewNotSupported(
    `cannot alter ${plan.kind === "view" ? "view" : "table"} ${plan.table} because it would change the definition of view ${view}`,
  );
}

// notAView is the 42809 a statement that names views only raises for any other relation.
export function notAView(name: string): EngineError {
  return engineError("wrong_object_type", `"${name}" is not a view`);
}

// renamedDeps is a view's dependency list after the statement's own renames (§8): the table's entry
// follows a RENAME TO, its column entry follows a RENAME COLUMN, and the list is re-sorted.
export function renamedDeps(
  deps: ViewDep[],
  plan: ViewAlterPlan,
  change: ViewAlterChange,
): ViewDep[] {
  const out: ViewDep[] = deps.map((d) => ({
    kind: d.kind,
    name: d.name,
    columns: d.columns.slice(),
  }));
  for (const dep of out) {
    if (dep.kind !== plan.kind || dep.name !== plan.table) continue;
    if (change.kind === "renameRelation") {
      dep.name = change.newName;
    } else if (change.kind === "renameColumn") {
      const old = plan.columns[change.ordinal]!;
      dep.columns = dep.columns.map((c) => (c === old ? change.newName : c));
      dep.columns.sort(compareTextC);
    }
  }
  out.sort(compareViewDeps);
  return out;
}

// rewriteViewText applies the §7 token edits to a stored definition for each FROM item in `items`
// (all of which bind the altered table) and re-renders it canonically. Every inserted or substituted
// name is a quoted identifier and an inserted keyword is the bare word `as`; untouched tokens keep
// their spelling.
export function rewriteViewText(
  definition: string,
  items: TraceItem[],
  plan: ViewAlterPlan,
  change: ViewAlterChange,
): string {
  const tokens = lex(definition);
  const edits = new TokenEdits();
  for (const item of items) {
    const pos = item.pos;
    if (change.kind === "renameRelation") {
      edits.replace(pos.name, [quoted(change.newName)]);
      if (pos.alias === null) edits.insertAfter(pos.name, [AS_TOKEN, quoted(plan.table)]);
    } else if (change.kind === "renameColumn") {
      // The names this item exposed for positions 0..=k before the statement.
      const list = pos.list !== null ? listEntries(tokens, pos.list[0], pos.list[1]) : [];
      if (list.length > change.ordinal) continue;
      const exposed = (j: number): string => list[j] ?? plan.columns[j]!;
      const tail: Token[] = [];
      for (let j = list.length; j <= change.ordinal; j++) {
        if (j > 0) tail.push({ kind: "comma" });
        tail.push(quoted(exposed(j)));
      }
      if (pos.alias === null) {
        edits.insertAfter(pos.name, [
          AS_TOKEN,
          quoted(plan.table),
          { kind: "lparen" },
          ...tail,
          { kind: "rparen" },
        ]);
      } else if (pos.list === null) {
        edits.insertAfter(pos.alias, [{ kind: "lparen" }, ...tail, { kind: "rparen" }]);
      } else {
        edits.insertAfter(pos.list[1] - 1, tail);
      }
    } else {
      if (pos.list === null) continue;
      const [open, close] = pos.list;
      const n = (close - open) / 2;
      const gone = change.dropped.filter((j) => j < n);
      if (gone.length === 0) continue;
      if (gone.length === n) {
        // The whole list goes, with its parentheses.
        for (let t = open; t <= close; t++) edits.delete(t);
        continue;
      }
      // Remove each dropped entry with one separating comma: the comma before it, or — for an
      // entry before the first kept one — the comma after it.
      let keptFirst = 0;
      while (gone.includes(keptFirst)) keptFirst++;
      for (const j of gone) {
        const entry = open + 1 + 2 * j;
        edits.delete(entry);
        edits.delete(j < keptFirst ? entry + 1 : entry - 1);
      }
    }
  }
  return edits.apply(tokens);
}

// listEntries is the identifiers of a column alias list whose `(` / `)` are at open / close.
function listEntries(tokens: Token[], open: number, close: number): string[] {
  const out: string[] = [];
  for (let i = open + 1; i < close; i += 2) {
    const t = tokens[i]!;
    if (t.kind === "word") out.push(t.word!);
    else if (t.kind === "quotedIdent") out.push(t.str!);
  }
  return out;
}

// TokenEdits is a set of token edits keyed by token position, applied in one pass so earlier edits
// never shift later positions.
class TokenEdits {
  private replaced: Map<number, Token[]> = new Map();
  private inserted: Map<number, Token[]> = new Map();
  private deleted: Set<number> = new Set();

  replace(pos: number, with_: Token[]): void {
    this.replaced.set(pos, with_);
  }

  insertAfter(pos: number, tokens: Token[]): void {
    const cur = this.inserted.get(pos);
    if (cur === undefined) this.inserted.set(pos, tokens.slice());
    else cur.push(...tokens);
  }

  delete(pos: number): void {
    this.deleted.add(pos);
  }

  apply(tokens: Token[]): string {
    const out: Token[] = [];
    for (let i = 0; i < tokens.length; i++) {
      const t = tokens[i]!;
      if (t.kind === "eof") break;
      if (!this.deleted.has(i)) {
        const r = this.replaced.get(i);
        if (r !== undefined) out.push(...r);
        else out.push(t);
      }
      const ins = this.inserted.get(i);
      if (ins !== undefined) out.push(...ins);
    }
    return renderTokens(out);
  }
}
