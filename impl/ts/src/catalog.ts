// Table metadata: column definitions and lookups. Data-shaped (a type + free
// functions) to match the boring/explicit style (CLAUDE.md §10).

import type { CheckOption, Expr, IndexKeyOrderSpec, QueryExpr } from "./ast.ts";
import { KEY_ORDER_ASC, type KeyOrder, keyOrderIsDefault } from "./encoding.ts";
import {
  type DecimalTypmod,
  type ScalarType,
  type TemporalTypmod,
  type Type,
  hostLayoutCarrier,
  hostTypmodOf,
  scalarIsKeyable,
  scalarTypeFromName,
} from "./types.ts";
import { type Value, sqlLiteral } from "./value.ts";
import type { EnumType } from "./enum_type.ts";
import {
  HOST_CLASS_CODE_OK,
  type HostSig,
  type HostTypeEntry,
  placeholderEntry,
  preloadedOfScalar,
} from "./host_type.ts";
import { engineError } from "./errors.ts";

// Column is a column definition: name, declared type, nullability, primary-key flag, default.
// notNull is implied true for a PRIMARY KEY column.
export type Column = {
  name: string;
  // The column's declared type — a built-in scalar or a user-defined composite
  // (spec/design/composite.md). The open `Type` wrapper (CLAUDE.md §4): scalar-only call sites
  // read `typeScalar(col.type)`; the value codec / resolver branch on isCompositeType.
  type: Type;
  // The numeric(p,s) typmod for a decimal column, or null for a non-decimal column OR an
  // unconstrained numeric (spec/design/decimal.md §2). A constrained decimal column coerces
  // stored values to this precision/scale.
  decimal: DecimalTypmod | null;
  // The varchar(n) max-length typmod for a text column, or null for a non-text column OR an
  // unbounded text (spec/design/types.md §15). n counts code points; an over-length assignment
  // traps 22001. Persisted as a u32 in the typmod slot (type_code 4, format_version 22).
  varcharLen: number | null;
  // The timestamp(p) / timestamptz(p) precision or the interval qualifier and precision
  // (spec/design/timestamp.md §8, interval.md §6.1), or null for any other column OR an unmodified
  // timestamp/interval. A stored value is rounded/cut to it. Persisted in the column entry's typmod
  // slot when type_code is 9, 10, or 11 (format_version 43).
  temporal: TemporalTypmod | null;
  primaryKey: boolean;
  notNull: boolean;
  // The column's CONSTANT DEFAULT value, pre-evaluated and type-coerced at CREATE TABLE, or
  // null if it has no default or an EXPRESSION default (defaultExpr). A `{ kind: "null" }`
  // value is an explicit DEFAULT NULL. Applied for an omitted column or a DEFAULT keyword at
  // INSERT (spec/design/constraints.md §2).
  default: Value | null;
  // The column's EXPRESSION DEFAULT (a non-constant default like uuidv7() or 1 + 1), or null if
  // it has no default or a constant default (default). Mutually exclusive with default. Stored
  // as expression text (re-rendered verbatim at every commit, like a CHECK —
  // spec/fileformat/format.md) plus the parsed expression the write paths resolve and evaluate
  // per row (spec/design/constraints.md §2).
  defaultExpr: DefaultExpr | null;
  // Whether the column is a GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY column, and which kind
  // (spec/design/sequences.md §13). null is a non-identity column. An identity column also carries
  // notNull + a defaultExpr (nextval of its owned sequence); the kind gates whether an explicit
  // INSERT/UPDATE value is accepted (428C9). Persisted as two column flag bits (format_version 15:
  // bit4 is_identity, bit5 identity_always).
  identity: IdentityKind | null;
  // The column's GENERATION EXPRESSION when it is a stored generated column (`GENERATED ALWAYS AS
  // (expr) STORED` — spec/design/generated-columns.md), else absent/null. A generated column has no
  // default / defaultExpr and is never an identity column: the expression lives here so no
  // default-applying path can mistake it for a default. It resolves against the table's own columns
  // and is computed per row after the base row is built (§3.1). Persisted through the
  // expression-default text slot with column flag bit7 is_generated (format_version 55, §9).
  generated?: DefaultExpr | null;
  // Whether the generated column is VIRTUAL (`GENERATED ALWAYS AS (expr) [VIRTUAL]` —
  // generated-columns.md §5): never stored (its row slot is always NULL), every reference resolves to
  // its expression. Meaningful only with `generated`. Persisted as column flag bit0
  // generated_virtual (format_version 62).
  generatedVirtual?: boolean;
  // The column's EFFECTIVE collation — null is C (byte / code-point order, the unchanged fast path),
  // a non-empty name a loaded non-C collation (spec/design/collation.md §1). Frozen at CREATE TABLE:
  // an explicit COLLATE "name", else the per-database default as of creation (PG-matching). Only a
  // text column carries one. A column reference's IMPLICIT collation in the derivation (42P22);
  // persisted as column flag bit6 + a trailing name (format_version 17).
  collation: string | null;
  // noCollation marks a SYNTHETIC relation's text column (a derived table / CTE / writable-CTE
  // RETURNING output — spec/design/collation.md §1 "Derived relations") whose body output derived NO
  // collation (a literal, a non-propagating expression, a VALUES / set-operation column): it takes a
  // neighbour's collation, where a catalog column (absent/false) is implicitly `collation` (C if
  // null). A body output's implicit or explicit collation rides `collation` instead. Never persisted.
  noCollation?: boolean;
  // collationConflict marks a SYNTHETIC relation's text column whose body output settled to NO
  // determinable collation (a UNION ALL / VALUES column over conflicting implicit collations, or an
  // indeterminate body expression — spec/design/collation.md §1): it yields to any neighbour's
  // collation, but consuming it alone (a bare ORDER BY) is 42P22. Never persisted.
  collationConflict?: boolean;
  // The domain the column was declared with (spec/design/domain.md §2): `type` and the typmod fields
  // are then the domain's erased base, and this records the domain use whose constraints every
  // assignment checks. Absent / null for a column of a non-domain type.
  domain?: DomainUse | null;
};

// DomainUse is a domain use at a declaration site (spec/design/domain.md §2): the column, composite
// field, or domain base was declared `name` (element false) or `name[]` (element true).
export type DomainUse = { name: string; element: boolean };

// domainUseText is the declared type text — the domain's name, `[]` appended for an element use.
export function domainUseText(u: DomainUse): string {
  return u.element ? u.name + "[]" : u.name;
}

// domainUseEqual compares two optional domain uses.
export function domainUseEqual(
  a: DomainUse | null | undefined,
  b: DomainUse | null | undefined,
): boolean {
  if (a == null || b == null) return (a == null) === (b == null);
  return a.name === b.name && a.element === b.element;
}

// DomainCheck is one CHECK of a domain (spec/design/domain.md §1): its name, persisted text, the
// parsed expression (resolved against a one-column `value` scope when applied), and whether it was
// added NOT VALID.
export type DomainCheck = {
  name: string;
  exprText: string;
  expr: Expr;
  unparsed?: true;
  notValid: boolean;
  // hostDeps are the check's persisted host-function dependencies (builtin-registration.md §7 step
  // 7a, format_version 84; a table CHECK's rule, extensibility.md §7.1.2), verified whenever the check
  // is compiled to be applied.
  hostDeps?: HostFuncDep[];
};

// DomainType is a domain (spec/design/domain.md): a named base type plus constraints. `type` and the
// typmod fields are the ERASED base (the innermost non-domain type); baseDomain records the declared
// base when it is itself a domain or an array of one.
export type DomainType = {
  name: string;
  type: Type;
  decimal: DecimalTypmod | null;
  varcharLen: number | null;
  temporal: TemporalTypmod | null;
  baseDomain: DomainUse | null;
  // The domain's collation (its own COLLATE, else its base domain's at CREATE); "C" is an explicit
  // C. null: no collation of its own (a column takes the database default).
  collation: string | null;
  // The NOT NULL constraint's name, when the domain is NOT NULL.
  notNull: string | null;
  default: DefaultExpr | null;
  // The checks in ascending byte order of the name.
  checks: DomainCheck[];
};

// domainHasConstraint reports whether `name` is taken by one of the domain's constraints.
export function domainHasConstraint(d: DomainType, name: string): boolean {
  return d.notNull === name || d.checks.some((c) => c.name === name);
}

// IdentityKind is the kind of an IDENTITY column (spec/design/sequences.md §13). "always"
// (GENERATED ALWAYS) rejects an explicit INSERT/UPDATE value (428C9) unless overridden; "byDefault"
// (GENERATED BY DEFAULT) accepts one, behaving like serial. Persisted as flag bit5 identity_always
// (set ⇒ "always", clear ⇒ "byDefault"), meaningful only with bit4 is_identity.
export type IdentityKind = "always" | "byDefault";

// DefaultExpr is a column's EXPRESSION DEFAULT (spec/design/constraints.md §2): its persisted
// expression text — written back verbatim at every commit so the catalog bytes are stable
// (spec/fileformat/format.md "Check-expression text") — and the parsed expression the write
// paths resolve (against an empty scope, no columns) and evaluate per inserted row. Modeled on
// CheckConstraint.
// unparsed marks stored text this binary's parser rejects (spec/design/unparsable-definitions.md):
// expr is a placeholder, exprText is kept verbatim, and applying the default is XX003.
// hostDeps are a stored generated column's persisted host-function dependencies
// (builtin-registration.md §7 step 7a, format_version 84): the v31 list, sorted as an index's,
// verified whenever a write computes the column. Never set for a default (extensibility.md §7.1.1
// records nothing for one) or a virtual column.
export type DefaultExpr = {
  exprText: string;
  expr: Expr;
  unparsed?: true;
  hostDeps?: HostFuncDep[];
};

// Table is a table definition.
export type Table = {
  name: string;
  columns: Column[];
  // The primary-key member column ordinals in KEY order (which may differ from
  // declaration order — constraints.md §3; the v5 catalog persists this list). Empty =
  // no primary key (synthetic rowid keys). The per-column primaryKey flag is derived
  // membership convenience; this list is the authority for order.
  pk: number[];
  // The table's CHECK constraints in EVALUATION ORDER — ascending byte order of the
  // exact name (spec/design/constraints.md §4.4); the on-disk catalog stores them in
  // this same order. Empty for an unchecked table.
  checks: CheckConstraint[];
  // The table's secondary indexes in ascending name byte order (the catalog's
  // on-disk order and the planner's tie-break order — spec/design/indexes.md).
  indexes: IndexDef[];
  // The table's FOREIGN KEY constraints in ascending name byte order (the catalog's
  // on-disk order and the child-side evaluation order — spec/design/constraints.md §6.9).
  // Empty for a table with none.
  fks: ForeignKey[];
  // The table's EXCLUDE constraints in ascending name byte order (the catalog's on-disk
  // order — spec/design/gist.md §7/§8). Each is backed by a GiST index in `indexes`. Empty for a
  // table with none.
  exclusions: ExclusionConstraint[];
  // onCommit is a temporary table's end-of-transaction action (spec/design/temp-tables.md §5.1);
  // absent means "preserveRows", always the case for a persistent or attached table. Never serialized
  // (temp catalog entries never reach a file).
  onCommit?: OnCommitAction;
  // scalarFunc marks the synthetic one-column relation of a scalar set-returning function in FROM
  // (spec/design/functions.md §10): its label is also a whole-row reference to its one column
  // (PostgreSQL's makeWholeRowVar for a scalar function). Absent on a catalog table; never
  // serialized.
  scalarFunc?: boolean;
};

// OnCommitAction is what a commit does to a temporary table (spec/design/temp-tables.md §5.1): keep
// it (the default), empty it, or drop it.
export type OnCommitAction = "preserveRows" | "deleteRows" | "drop";

// ExclusionOp is one element's operator in an EXCLUDE constraint (spec/design/gist.md §7) — the WITH
// operator of a (column WITH op) pair. "overlaps" is && (a range column, range_ops); "equal" is = (a
// fixed-width keyable scalar, the in-core btree_gist). Both are SYMMETRIC, the property an exclusion
// operator must have. "host" is an operator of a host type's own GiST opclass
// (builtin-registration.md §7 step 7d): a registered host operator that is its own commutator, or the
// type's `=` when the opclass lists it. Persisted as the v21 per-element strategy byte (&& = 0, = 1,
// a host operator = 2 followed by its symbol and right type, v87; format.md).
export type ExclusionOp = "overlaps" | "equal" | "host";

// ExclusionElement is one (column, operator) element of an EXCLUDE constraint — a member column
// ordinal into the owning table and its WITH operator. The element order matches the backing GiST
// index's column order (spec/design/gist.md §7/§8). A "host" element also names its operator: the
// symbol and the right operand's type (the column's own, as PostgreSQL resolves an exclusion
// operator over (type, type)).
export type ExclusionElement = {
  column: number;
  op: ExclusionOp;
  symbol?: string;
  right?: HostSig;
};

// exclusionElementSymbol is the element's WITH operator as written.
export function exclusionElementSymbol(el: ExclusionElement): string {
  if (el.op === "equal") return "=";
  if (el.op === "host") return el.symbol!;
  return "&&";
}

// ExclusionConstraint is one EXCLUDE constraint (spec/design/gist.md §7): its (relation-namespace)
// name, the backing GiST index that enforces it (by name — the constraint IS its index, the
// UNIQUE-is-its-index model generalized to an explicit operator list), and the (column, operator)
// element vector the conjunction probe needs. The NULL rule (§7) is enforced at probe time: a row
// with a NULL in any excluded column never conflicts.
export type ExclusionConstraint = {
  name: string;
  // The backing GiST index's name (equal to `name` for a GX3 constraint — it owns the index).
  index: string;
  elements: ExclusionElement[];
};

// FkAction is the persisted referential action for a foreign key's `ON DELETE` / `ON UPDATE`
// (spec/design/constraints.md §6.6).
export type FkAction = "noAction" | "restrict" | "cascade" | "setNull" | "setDefault";

// ForeignKey is one resolved FOREIGN KEY constraint of a table (spec/design/constraints.md §6):
// its (per-table constraint-namespace) name, the referencing column ordinals into THIS table in
// list order, the referenced (parent) table name, the referenced column ordinals into the PARENT
// in list order (same length as columns), the match type (matchFull: MATCH FULL rejects a
// partly-NULL referencing tuple, MATCH SIMPLE exempts it — §6.3), and the referential actions. An
// FK owns no B-tree;
// enforcement probes the parent's PK store or a unique index (§6.4). Held in ascending
// name byte order on the table (the catalog's on-disk order and the child-side evaluation
// order — §6.9).
export type ForeignKey = {
  name: string;
  columns: number[];
  refTable: string;
  refColumns: number[];
  matchFull: boolean;
  onDelete: FkAction;
  onUpdate: FkAction;
};

// HostFuncDep is a HOST-FUNCTION DEPENDENCY persisted with an index whose key/predicate expression
// calls a host scalar function (spec/design/extensibility.md §8.1, format_version 31, delivery step
// 4). One entry per distinct signature and origin the expressions reference; it is the
// resolved dependency the file records so a reopening binary can detect that the registry now supplies
// a DIFFERENT implementation (a mismatch makes the index unusable — skipped for reads, refused for
// writes — never a silent stale-key read). Sorted by (name, arg-type codes) when stored so
// registration order never leaks (CLAUDE.md §8).
export type HostFuncDep = {
  // SQL definitions have canonical parameter spellings and name their kernel as the component.
  file: boolean;
  // The original roles. Empty for named calls, "::" for casts, else the operator symbol.
  roles: string[];
  // The exact SQL function name — the correlation key to a re-resolved hostFunc node.
  name: string;
  // The exact argument signature — with `name`, identifies which overload this dependency pins. A
  // host-type argument is persisted with its type's identity (host-types.md §8).
  argTypes: HostSig[];
  // argSpellings is a generic function's signature (format_version 85, builtin-registration.md §7
  // step 7b): per argument, "" where argTypes names the slot's type, else the slot's spelling
  // (family:integer, anyelement, i64[]) with argTypes NO_SIG. Absent for a concrete signature.
  argSpellings?: string[];
  // The declared result type at CREATE INDEX (recorded for completeness / introspection).
  result: HostSig;
  // resultSpelling is a generic function's result rule or container result (promoted,
  // same_as_input, anyelement, text[]) with result NO_SIG; absent or "" when result names the type.
  resultSpelling?: string;
  // The host's stable component identity (HostFunction.componentId) at CREATE INDEX. Required for an
  // index-backing function; a reopen whose registry supplies a different componentId for this
  // signature makes the index unusable.
  componentId: string;
  // The host's semantic version at CREATE INDEX. A reopen whose registry bumped it forces a rebuild
  // (the index is unusable meanwhile), never a silent stale-key read.
  semanticVersion: number;
};

// HostOpclassDep is one GiST key column's host opclass dependency (builtin-registration.md §7 step
// 7c, D5): a host opclass is a registration outside the reserved component, so an index over it
// records which routines built its bounds.
export type HostOpclassDep = {
  // type is the keyed column's host type (a type reference, no typmod).
  type: HostSig;
  // opclass is the opclass's name; componentId and version its identity at CREATE INDEX or REINDEX.
  opclass: string;
  componentId: string;
  version: number;
};

// IndexKey is one index key element (spec/design/indexes.md §1): a bare column (by ordinal into the
// table's columns) or an expression over the table's columns (`lower(email)`), carrying its persisted
// canonical text and the re-parsed (unresolved) AST — the write/plan paths re-resolve it against the
// table per statement, exactly as a CHECK is re-resolved. A GiST expression also stores its result
// type so the page decoder can select a bound codec without an expression resolver (format v90).
export type IndexKey =
  // The selected GiST class is restored from this key's v86 dependency on reopen.
  | { kind: "column"; column: number; gistName?: string }
  // unparsed: the stored text does not parse in this binary (spec/design/unparsable-definitions.md
  // §3.4) — expr is a placeholder; the index is skipped by reads and refuses writes.
  | {
      kind: "expr";
      exprText: string;
      expr: Expr;
      unparsed?: true;
      gistType?: Type;
      gistName?: string;
    };

export function gistKeyType(columns: readonly Column[], key: IndexKey): Type {
  return key.kind === "column" ? columns[key.column]!.type : key.gistType!;
}

// IndexDef is one secondary index of a table (spec/design/indexes.md): its
// (relation-namespace) name and its key elements in index-key order (columns and/or
// expressions, duplicates allowed — PG). The index's B-tree lives in the snapshot's
// index-store map, keyed by the exact name. A unique index enforces uniqueness over
// its key tuple (NULLS DISTINCT — spec/design/indexes.md §8); it is what backs a UNIQUE
// constraint (spec/design/constraints.md §5).
export type IndexDef = {
  name: string;
  keys: IndexKey[];
  unique: boolean;
  // constraint marks the unique index that backs a UNIQUE constraint (CREATE TABLE … UNIQUE,
  // ALTER TABLE … ADD UNIQUE — constraints.md §5) rather than a bare CREATE UNIQUE INDEX
  // (format_version 50, index_flags bit5). Only a constraint index is a constraint: DROP INDEX
  // refuses it (2BP01) and ALTER TABLE … DROP CONSTRAINT, ON CONFLICT ON CONSTRAINT and
  // jed_constraints see only it. Always unique and B-tree. Read through isUniqueConstraint.
  constraint?: boolean;
  // kind selects an ordered B-tree (the default), a GIN inverted index (spec/design/gin.md), or a
  // GiST R-tree (spec/design/gist.md). Persisted as the per-index index_kind byte (v13 GIN, v20
  // GiST); a GIN/GiST index is never unique.
  kind: "btree" | "gin" | "gist";
  // predicate is a PARTIAL index's WHERE predicate (spec/design/indexes.md §9): only rows whose
  // predicate is TRUE are indexed / constrained. undefined for an ordinary (full) index. Carries the
  // persisted canonical text + the re-parsed (unresolved) AST — re-resolved against the table per
  // statement, like an expression key. B-tree and GiST indexes can carry a predicate.
  predicate?: { exprText: string; expr: Expr; unparsed?: true };
  // hostDeps is the persisted HOST-FUNCTION DEPENDENCY list (spec/design/extensibility.md §8.1,
  // format_version 31): one entry per distinct host scalar function this index's key/predicate
  // expressions call, each pinning the component identity + semantic version the index was built
  // against. undefined / empty for the overwhelmingly common index with no host-function key
  // (byte-identical to v30 then). On reopen the per-statement re-resolution (Engine.resolveIndex)
  // compares each against the current registry; a mismatch makes the index unusable. Sorted by
  // (name, arg-type codes). Applies to B-tree and GiST indexes.
  hostDeps?: HostFuncDep[];
  timezoneDeps?: TimeZoneDeps;
  // opclassDeps are a GiST or GIN index's host opclass dependencies (format_version 86/88):
  // one per key using a host class, in key order, pinning the name, component and version.
  // A reopen whose registry supplies another makes the index unusable until REINDEX.
  opclassDeps?: HostOpclassDep[];
  // orders is the per-key-element sort order (spec/design/indexes.md §11, format_version 46),
  // parallel to keys. undefined / EMPTY when every element is the default ASC NULLS LAST — the
  // overwhelmingly common index, written with no option bytes (byte-identical to v45); otherwise
  // exactly keys.length entries. B-tree only (GIN/GiST reject ASC/DESC/NULLS). Read through
  // indexKeyOrder.
  orders?: KeyOrder[];
};

// isUniqueConstraint reports whether this index backs a UNIQUE constraint (and so is one).
export function isUniqueConstraint(def: IndexDef): boolean {
  return def.unique && def.constraint === true;
}

// indexKeyOrder is key element i's sort order (ASC NULLS LAST when the index carries no options).
export function indexKeyOrder(def: IndexDef, i: number): KeyOrder {
  return def.orders?.[i] ?? KEY_ORDER_ASC;
}

// indexKeyOrderEffective is a written key element's effective order (indexes.md §11): direction as
// written (default ASC), NULL placement as written or the direction's default (DESC ⇒ NULLS FIRST).
export function indexKeyOrderEffective(spec: IndexKeyOrderSpec): KeyOrder {
  const desc = spec.desc ?? false;
  return { desc, nullsFirst: spec.nullsFirst ?? desc };
}

// canonicalKeyOrders normalizes a per-element order list to the canonical form: empty when all are
// default.
export function canonicalKeyOrders(orders: KeyOrder[]): KeyOrder[] {
  return orders.every(keyOrderIsDefault) ? [] : orders;
}

// columnDefaultText is the column's DEFAULT as canonical SQL text (introspection.md §5
// column_default): an expression default's persisted expression text verbatim, or a constant
// default's stored value as a SQL literal (sqlLiteral). null for no default and for DEFAULT NULL
// (PostgreSQL stores no default for it).
export function columnDefaultText(c: Column): string | null {
  if (c.defaultExpr !== null) return c.defaultExpr.exprText;
  if (c.default === null || c.default.kind === "null") return null;
  return sqlLiteral(c.default);
}

// indexAllColumns reports whether every key element is a plain column (no expression key) — the
// common case, and the GIN invariant. Lets column-only code paths fast-check.
export function indexAllColumns(def: IndexDef): boolean {
  return def.keys.every((k) => k.kind === "column");
}

// indexColumnOrdinals returns the key elements' column ordinals if every element is a plain column,
// else null (the index has at least one expression key). The many column-only consumers — the
// GIN entry builder, FK-target matching, introspection — use this; an expression key makes the
// index ineligible for those (an FK cannot target an expression index, etc.).
export function indexColumnOrdinals(def: IndexDef): number[] | null {
  const out: number[] = [];
  for (const k of def.keys) {
    if (k.kind !== "column") return null;
    out.push(k.column);
  }
  return out;
}

// CheckConstraint is one CHECK constraint: its (resolved, unique-per-table) name, its
// persisted expression text — written back verbatim at every commit so the catalog bytes
// are stable (spec/fileformat/format.md "Check-expression text") — and the parsed
// expression the write paths resolve and evaluate per candidate row (constraints.md §4).
export type CheckConstraint = {
  name: string;
  exprText: string;
  expr: Expr;
  // unparsed marks stored text this binary's parser rejects (spec/design/unparsable-definitions.md
  // §3.2): expr is a placeholder, exprText is kept verbatim, and evaluating the check is XX003.
  unparsed?: true;
  // hostDeps are the persisted HOST-FUNCTION dependencies of the check expression
  // (spec/design/extensibility.md §7.1.2, format v35): one per distinct host signature it calls,
  // sorted by (name, arg-type codes). Verified whenever the check is resolved for evaluation —
  // a mismatched registration is XX002. undefined for a check that calls no host function.
  hostDeps?: HostFuncDep[];
};

// CompositeType is a user-defined COMPOSITE (row) type (spec/design/composite.md): a named,
// ordered list of typed fields, living in the database's type catalog (a database-level object,
// not per-table). Created by `CREATE TYPE name AS (field type, …)`, referenced by name from a
// column's Type. Recursive — a field's type may itself be a composite (a nested composite,
// persisted by name; spec/fileformat/format.md *Composite-type entry*).
export type CompositeType = {
  // The exact type name (grammar.md §3); looked up byte-exactly.
  name: string;
  // The fields in declaration order (>= 1).
  fields: CompositeField[];
};

// CompositeField is one field of a composite type: its name, type, decimal typmod, and declared
// nullability (mirrors Column).
export type CompositeField = {
  name: string;
  type: Type;
  // The decimal numeric(p,s) typmod when type is decimal, else null (mirrors Column).
  decimal: DecimalTypmod | null;
  // The varchar(n) max-length typmod when type is text, else null (mirrors Column —
  // spec/design/types.md §15).
  varcharLen: number | null;
  // The timestamp precision / interval qualifier typmod (mirrors Column).
  temporal: TemporalTypmod | null;
  // Whether the field was declared NOT NULL.
  notNull: boolean;
  // The domain the field was declared with (spec/design/domain.md §2), else absent / null.
  domain?: DomainUse | null;
};

// SequenceDef is a SEQUENCE (spec/design/sequences.md): a named, persisted, monotonic i64
// generator — the third database-level catalog-object kind (after tables and composite types). The
// definition fields (increment/minValue/maxValue/start/cache/cycle) are immutable; lastValue +
// isCalled are the mutable counter state a nextval advances. The whole struct lives in the snapshot
// catalog, so the counter is transactional by construction (sequences.md §5). The i64 fields are
// bigint (the TS core's exact-i64 representation).
// ViewDef is a view (spec/design/views.md §3): a named, persisted query, the fifth database-level
// catalog object. It has no storage of its own. The definition is the canonical token text of its
// body after `*` freezing and RENAME rewrites; reading the view plans it again as the equivalent
// derived table (§4). Output types are never stored — planning derives them. ViewDef objects are
// never mutated in place (only replaced/removed), so a snapshot's shallow Map copy is safe.
export type ViewDef = {
  // The exact view name (grammar.md §3).
  name: string;
  // The output column names, in order (the column list applied over the body's names).
  columns: string[];
  // The stored canonical definition (format.md *Check-expression text*).
  definition: string;
  // The tables and views the body reads, in ascending name byte order (§6).
  deps: ViewDep[];
  // The parsed definition — parsed at create and at load, never persisted. null when the stored
  // definition does not parse in this binary (spec/design/unparsable-definitions.md §3.1): every use
  // of the view is XX003, and definition is written back verbatim.
  body: QueryExpr | null;
  // The body's nesting depth (spec/design/views.md §4.1), from the same parse as `body`.
  depth: number;
  // The view's check option, if any (spec/design/views.md §15.6).
  checkOption: CheckOption | null;
  // Each output column's default (views.md §16.1), index-aligned with columns.
  defaults: (DefaultExpr | null)[];
  // The security_barrier option (views.md §16.2).
  securityBarrier: boolean;
  // The security_invoker option (views.md §16.2): the body's relations are checked against the
  // session that reads or writes through the view.
  securityInvoker: boolean;
  // A materialized view (spec/design/materialized-views.md §5): the view half of a relation whose
  // rows live in the same-named table (the table half).
  materialized: boolean;
  // Whether a materialized view is populated (§4); always false for a plain view.
  populated: boolean;
};

// ViewDepKind is what a view dependency names (format.md *View entry* dep_kind: table 0, view 1,
// sequence 2, type 3 — v48).
export type ViewDepKind = "table" | "view" | "sequence" | "type";

// ViewDep is one persisted view dependency (spec/design/views.md §6): a table with the exact set of
// its columns the body references (ascending byte order), or a view (no columns).
export type ViewDep = { kind: ViewDepKind; name: string; columns: string[] };

export type SequenceDef = {
  // The exact sequence name (grammar.md §3); looked up byte-exactly.
  name: string;
  // The step per nextval (non-zero). Positive = ascending, negative = descending.
  increment: bigint;
  // The inclusive lower bound.
  minValue: bigint;
  // The inclusive upper bound.
  maxValue: bigint;
  // The first value nextval returns (on a fresh sequence, lastValue === start).
  start: bigint;
  // The PostgreSQL CACHE size — stored for fidelity but behaves as 1 (sequences.md §7).
  cache: bigint;
  // Whether nextval wraps at a bound (CYCLE) instead of raising 2200H.
  cycle: boolean;
  // The mutable counter: the most recent value produced (or start before the first call).
  lastValue: bigint;
  // Whether nextval has been called: false ⇒ the next call returns lastValue (= start) without
  // incrementing; true ⇒ it adds increment (PostgreSQL's is_called).
  isCalled: boolean;
  // The OWNED BY link for a sequence created by a serial column (spec/design/sequences.md §12) —
  // present records the owning table + column ordinal, undefined for a plain CREATE SEQUENCE.
  // Persisted (format_version 13, the has_owner flag bit): it drives DROP TABLE auto-drop and the
  // DROP SEQUENCE 2BP01. A plain DEFAULT nextval('s') creates no owner link (PG — sequences.md §10
  // decision 4).
  ownedBy?: SeqOwner;
};

// sameSequenceDefinition reports whether a and b define the same sequence, ignoring the counter
// (lastValue/isCalled): the test for a sequence catalog change (change-notifications.md §2.1).
export function sameSequenceDefinition(a: SequenceDef, b: SequenceDef): boolean {
  return (
    a.increment === b.increment &&
    a.minValue === b.minValue &&
    a.maxValue === b.maxValue &&
    a.start === b.start &&
    a.cache === b.cache &&
    a.cycle === b.cycle &&
    a.ownedBy?.table === b.ownedBy?.table &&
    a.ownedBy?.column === b.ownedBy?.column
  );
}

// SeqOwner is the OWNED BY reference of a serial-created sequence (spec/design/sequences.md §12):
// the owning table (original case) and the owning column's 0-based ordinal. Persisted on the
// sequence catalog entry (format.ts / format.md *Sequence entry*, v13).
export type SeqOwner = {
  table: string;
  column: number;
};

// I64_MAX is the i64 maximum (2^63-1), the default ascending MAXVALUE for an AS bigint sequence.
export const I64_MAX = 9223372036854775807n;

// SeqDataType is a sequence's value data type (`AS smallint | integer | bigint`,
// spec/design/sequences.md §14). Its only effect is on the bounds: it sets the default + validated
// MINVALUE/MAXVALUE. The counter is always an i64 (bigint here), and the type is not persisted (it
// is reducible to the bounds), so this is a parse/build-time concept only. Modeled as a
// string-literal union with free functions, matching ScalarType's style (CLAUDE.md §10).
export type SeqDataType = "smallint" | "integer" | "bigint";

// seqDataTypeRange returns the inclusive value range [T_min, T_max] of the type (the natural
// i16/i32/i64 range).
export function seqDataTypeRange(t: SeqDataType): [bigint, bigint] {
  switch (t) {
    case "smallint":
      return [-32768n, 32767n];
    case "integer":
      return [-2147483648n, 2147483647n];
    case "bigint":
      return [-9223372036854775808n, 9223372036854775807n];
  }
}

// seqDataTypePgName returns the PostgreSQL type name used in error messages (smallint / integer /
// bigint). The union member is already that name; kept as a function to mirror the Go/Rust API.
export function seqDataTypePgName(t: SeqDataType): string {
  return t;
}

// seqDataTypeDefaultBounds returns the type defaults for an ascending (increment > 0) vs descending
// sequence, before any explicit MIN/MAX/START override (PostgreSQL init_params): ascending ⇒
// [1, T_max], start = MIN; descending ⇒ [T_min, -1], start = MAX. Returns [min, max].
export function seqDataTypeDefaultBounds(t: SeqDataType, increment: bigint): [bigint, bigint] {
  const [lo, hi] = seqDataTypeRange(t);
  if (increment < 0n) return [lo, -1n];
  return [1n, hi];
}

// seqDataTypeFromName resolves an `AS <name>` type to a sequence data type, or undefined if the name
// is not an integer type (caller raises 22023 "sequence type must be smallint, integer, or bigint").
export function seqDataTypeFromName(name: string): SeqDataType | undefined {
  const s = scalarTypeFromName(name);
  if (s === undefined) return undefined;
  return seqDataTypeForScalar(s);
}

// seqDataTypeForScalar returns the sequence data type matching a column's integer scalar
// (serial/identity auto-wiring): an i16/i32/i64 column maps to smallint/integer/bigint; any other
// scalar → undefined.
export function seqDataTypeForScalar(s: ScalarType): SeqDataType | undefined {
  switch (s) {
    case "i16":
      return "smallint";
    case "i32":
      return "integer";
    case "i64":
      return "bigint";
    default:
      return undefined;
  }
}

// ColType is a fully-resolved storage/codec column type (spec/design/composite.md §4): a scalar,
// or a composite resolved to the codec/coercion tree of its fields. Built ONCE from a catalog
// Type against the snapshot's composite-type definitions (resolveColType) and held by the
// TableStore, so the value codec and store-coercion never re-walk the type catalog on every row.
// Recursive — a composite field may itself be composite. The codec reads only the scalar / field
// structure; the field typmod / notNull are consulted by store-coercion (executor). Modeled as a
// discriminated union (keyed on `kind`, like Type/Value), with free-function helpers — never
// methods on the union (CLAUDE.md §10).
export type ColType =
  // `fixedDec` marks a TABLE COLUMN declared numeric(p,s) with p <= 38 (spec/fileformat/format.md
  // v51/v61, spec/design/decimal.md §6a): a decimal whose leaf slot is the value's unscaled integer
  // in `width` bytes, read at display scale max(scale, 0), instead of the variable-width decimal
  // codec.
  // The type is a decimal everywhere but the leaf slot — `scalar` stays "decimal", so keys,
  // comparison, coercion, and rendering are the scalar's. Set only by storeColType for a top-level
  // column; a decimal field, element, or range bound never carries it. A decimal-class host column
  // naming decimal_io (`host` set) carries it too (format v89, builtin-registration.md §7 step 7f):
  // its slot's encoders read the carried decimal and its decoders wrap the decimal in a host value of
  // the type.
  //
  // `keyAt`, when set (nonzero), says this TABLE COLUMN is a primary-key member whose value its row's
  // storage key reproduces (format.md v52 "Elided key columns"): the column's key bytes start at
  // offset keyAt − 1, and a leaf stores no region for it. Set only on a table store's column types
  // (format.ts markKeyColumns); it is a fact about where the value is stored, not part of the type.
  //
  // `host`, when set, says this is a HOST type (spec/design/host-types.md §8): `scalar` is the carrier
  // of the class this use stores in (hostUseColType) — the codec, leaf regions, keys and statistics
  // treat the value as that built-in type's — and the decode entry points wrap each value in a host
  // value of this entry (its registered form). `hostWidth` is a bytes(n) use's n (scalar "bytes"), 0
  // otherwise. The use's class may differ from the entry's under a class rule (layout-classes.md
  // §13.7 7i): every byte rule reads the use's class here, never the entry's.
  | {
      kind: "scalar";
      scalar: ScalarType;
      fixedDec?: FixedDec;
      keyAt?: number;
      host?: HostTypeEntry;
      hostWidth?: number;
    }
  // A composite type's resolved fields, in declaration order. `name` is the (original-case) type
  // name, used in store-coercion error messages.
  | { kind: "composite"; name: string; fields: ColField[] }
  // An array's resolved element type (spec/design/array.md §3). Structural — the element type is
  // carried inline, recursively; v1 element types are scalars.
  | { kind: "array"; elem: ColType }
  // A range's resolved element type (spec/design/ranges.md §3). Structural like array — the element
  // is carried inline, but is always one of the six range element types (i32/i64/decimal/timestamp/
  // timestamptz/date), never composite/array/nested-range. The codec reads the element's column type
  // for the bound bodies; the descriptor (discreteness) is the element's range's (rangeElemOfCol).
  | { kind: "range"; elem: ColType }
  // An enum type's resolved label table (spec/design/enum.md §3): the codec maps a stored sort key to
  // its shared label entry through it. Rebuilt for every table that uses the type when
  // `ALTER TYPE … ADD VALUE` changes it.
  | { kind: "enum"; t: EnumType };

// Class equality must compare the unwrapped body. A typmod may change
// the physical width without changing the registered value's payload.
export function byteGroupColumn(
  ct: ColType | undefined,
): ct is ColType & { kind: "scalar"; host: HostTypeEntry; scalar: "bytes" | "varbytes" } {
  return (
    ct?.kind === "scalar" &&
    (ct.scalar === "bytes" || ct.scalar === "varbytes") &&
    !!ct.host &&
    !ct.host.inline &&
    ct.host.comparable &&
    !ct.host.customKey
  );
}

// Direct folds retain the original host value and compare its carrier.
// A custom key would require the registration's equality rules.
export function hostGroupColumn(ct: ColType | undefined): boolean {
  if (byteGroupColumn(ct)) return true;
  if (ct?.kind !== "scalar" || !ct.host) return false;
  const h = ct.host;
  return (
    !h.inline &&
    h.comparable &&
    !h.customKey &&
    (h.isBool || h.cls === "float32" || h.cls === "float64" || h.cls === "decimal")
  );
}

// hostColType is a host type's storage type: its class's carrier scalar for every byte rule
// (host-types.md §8) — i16/i32/i64, the bytes carrier for bytes(n) (its width read from the entry
// wherever a width is taken, hostBytesWidth), the varbytes carrier for varbytes — with the entry the
// codec wraps decoded values in.
export function hostColType(e: HostTypeEntry): ColType {
  // A built-in type with a scalar member (every built-in but uuid, bytea and json) stores as its own
  // scalar (layout-classes.md §13.7).
  if (e.scalarMember()) return { kind: "scalar", scalar: e.scalar!, fixedDec: undefined };
  return { kind: "scalar", scalar: e.carrier, fixedDec: undefined, host: e, hostWidth: e.width };
}

// hostUseColType is the storage type of a use of host type e recorded with layout l (its class code
// and bytes width): the class's carrier scalar and width, with e (its registered form) for the values
// it decodes (layout-classes.md §13.7 7i item 3). The class is e's own except at a use whose typmod a
// class rule maps to another.
export function hostUseColType(e: HostTypeEntry, l: { classCode: number; width: number }): ColType {
  if (e.scalarMember() || (l.classCode === e.classCode && l.width === e.width))
    return hostColType(e);
  if (!HOST_CLASS_CODE_OK.has(l.classCode)) return hostColType(e);
  const scalar = hostLayoutCarrier({
    classCode: l.classCode,
    width: l.width,
    gist: false,
    kind: 0,
  });
  return {
    kind: "scalar",
    scalar,
    fixedDec: undefined,
    host: e,
    hostWidth: scalar === "bytes" ? l.width : 0,
  };
}

// colTypeGistScalar reports whether the scalar `=` GiST opclass serves a host column of ct's use: the
// type registers no opclass of its own and the use's class has a constant key width (int*, bool,
// bytes(n); host-types.md §8 "A use's class").
export function colTypeGistScalar(ct: ColType & { kind: "scalar" }, e: HostTypeEntry): boolean {
  return !e.ownGist() && ct.scalar !== "varbytes";
}

// checkHostUse is the class error of a value of ct's host type that the class its use stores in
// cannot hold (layout-classes.md §13.7 7i item 5), as host-types.md §2.1 raises one for the type's
// own class: 22003 outside an integer class's range, 22000 for a bytes(n) body of another width. A
// use's class is of its type's value form, so no other mismatch can arise.
export function checkHostUse(ct: ColType, v: Value): void {
  if (v.kind !== "host" || ct.kind !== "scalar" || ct.host === undefined) return;
  const s = ct.scalar;
  if (s === "i16" || s === "i32" || s === "i64") {
    if (v.int !== undefined && !scalarInRange(s, v.int)) {
      throw engineError(
        "numeric_value_out_of_range",
        `value out of range for type ${ct.host.name}`,
      );
    }
  } else if (s === "bytes") {
    const m = v.body?.length ?? 0;
    if (m !== ct.hostWidth) {
      throw engineError(
        "data_exception",
        `a value of host type ${ct.host.name} must be ${ct.hostWidth} bytes, not ${m}`,
      );
    }
  }
}

// hostUseFits reports whether the class host column ct's use stores in holds v, a non-NULL value of
// its type (checkHostUse without the error): the only values an equality-only key (a GIN element, a
// foreign-key probe) can match there.
export function hostUseFits(ct: ColType, v: Value): boolean {
  if (v.kind !== "host" || ct.kind !== "scalar" || ct.host === undefined) return true;
  const s = ct.scalar;
  if (s === "i16" || s === "i32" || s === "i64")
    return v.int === undefined || scalarInRange(s, v.int);
  if (s === "bytes") return (v.body?.length ?? 0) === ct.hostWidth;
  return true;
}

// scalarInRange reports whether n is inside integer scalar s's range.
function scalarInRange(s: "i16" | "i32" | "i64", n: bigint): boolean {
  switch (s) {
    case "i16":
      return n >= -32768n && n <= 32767n;
    case "i32":
      return n >= -2147483648n && n <= 2147483647n;
    default:
      return n >= -9223372036854775808n && n <= 9223372036854775807n;
  }
}

// scalarColType is a built-in scalar's storage type (a class carrier's, "bytes" or "varbytes", with
// no entry: builtin-registration.md §3.6 item 5).
export function scalarColType(s: ScalarType): ColType {
  return { kind: "scalar", scalar: s, fixedDec: undefined };
}

// colTypeHost is the host entry of a host ColType, else null.
export function colTypeHost(ct: ColType): HostTypeEntry | null {
  return ct.kind === "scalar" ? (ct.host ?? null) : null;
}

// hostBytesWidth is a bytes(n) host column's n, 0 for every other column type.
export function hostBytesWidth(ct: ColType): number {
  return ct.kind === "scalar" && ct.host !== undefined && ct.scalar === "bytes"
    ? (ct.hostWidth ?? 0)
    : 0;
}

// EnumMap is the database's enum types by exact name (spec/design/enum.md).
export type EnumMap = Map<string, EnumType>;

// colTypeMentionsEnum reports whether this resolved type mentions the enum type `name`, at any depth
// (a column, an array element, a composite field) — the stores `ALTER TYPE … ADD VALUE` must rebuild.
export function colTypeMentionsEnum(ct: ColType, name: string): boolean {
  switch (ct.kind) {
    case "enum":
      return ct.t.name === name;
    case "array":
    case "range":
      return colTypeMentionsEnum(ct.elem, name);
    case "composite":
      return ct.fields.some((f) => colTypeMentionsEnum(f.type, name));
    case "scalar":
      return false;
  }
}

// FixedDec is the fixed-width stored form of a numeric(p,s) column (format.md "Fixed-width column
// slot"): the slot width in bytes and the column scale (-1000..1000) the slot's unscaled integer is
// read at.
export type FixedDec = { width: 2 | 4 | 8 | 16; scale: number };

// storeColType is the resolved STORED type of a table column: resolveColType of its declared type,
// except that a numeric(p,s) column whose typmod gives it a stored width carries the fixed-width
// marker. The width is the decimal entry's rule from typmod to width (HostTypeEntry.widthOfTypmod,
// layout-classes.md §13.7 7h item 2), read here once per column, never per value. This is the type a
// table's store and leaf codec hold; a type resolved for a cast, an element, or a field goes through
// resolveColType, which never yields the fixed form.
//
// A decimal-class host type naming decimal_io (its directory entry's flags bit 7, HostLayout.decPack;
// builtin-registration.md §7 step 7f) takes the same slot by the same rule over its packed typmod, so a
// host column declared money2(8,2) stores as numeric(8,2) does. Its values stay host values: the
// slot's encoders read the carried decimal and its decoders wrap the decimal in the column's type.
export function storeColType(
  col: StoredColumn,
  types: Map<string, CompositeType>,
  enums: EnumMap,
): ColType {
  if (col.type.kind === "scalar" && col.type.scalar === "decimal" && col.decimal !== null) {
    const width = col.type.entry!.widthOfTypmod!({
      decimal: col.decimal,
      varcharLen: col.varcharLen,
      temporal: col.temporal,
      host: hostTypmodOf(col.type),
    });
    if (width !== 0) {
      return { kind: "scalar", scalar: "decimal", fixedDec: { width, scale: col.decimal.scale } };
    }
  } else if (
    col.type.kind === "host" &&
    col.type.layout.decPack === true &&
    col.type.typmod !== undefined &&
    col.type.typmod !== null
  ) {
    const ct = resolveColType(col.type, types, enums);
    const dec = preloadedOfScalar("decimal")!;
    const tm = dec.typmodPacking!.unpack(col.type.typmod);
    if (ct.kind === "scalar" && ct.host !== undefined && tm !== null && tm.decimal !== null) {
      const width = dec.widthOfTypmod!({ ...tm, host: null });
      if (width !== 0) {
        return {
          kind: "scalar",
          scalar: ct.scalar,
          fixedDec: { width, scale: tm.decimal.scale },
          host: ct.host,
          hostWidth: ct.hostWidth,
        };
      }
    }
    return ct;
  }
  return resolveColType(col.type, types, enums);
}

// StoredColumn is what storeColType reads of a column: its declared type and typmod.
export type StoredColumn = {
  type: Type;
  decimal: DecimalTypmod | null;
  varcharLen: number | null;
  temporal: TemporalTypmod | null;
};

// singleValueColType is the type a SINGLE-VALUE context encodes a column's value under — a persisted
// statistics value, like a catalog DEFAULT (format.md "Value codec"): the column's stored type
// without the fixed-width marker, since the slot form is the leaf's alone (format.md "Fixed-width
// column slot").
export function singleValueColType(ct: ColType): ColType {
  if (ct.kind !== "scalar" || ct.fixedDec === undefined) return ct;
  // A decimal_io host column's single value is its type's variable-width decimal codec (v89).
  if (ct.host !== undefined) {
    return {
      kind: "scalar",
      scalar: ct.scalar,
      fixedDec: undefined,
      host: ct.host,
      hostWidth: ct.hostWidth,
    };
  }
  return { kind: "scalar", scalar: ct.scalar, fixedDec: undefined };
}

// ColField is one resolved field of a composite ColType — its name, recursively-resolved type, the
// decimal typmod (when the field is decimal), and declared nullability (mirrors CompositeField, but
// with the type fully resolved for the codec/coercion path).
export type ColField = {
  name: string;
  type: ColType;
  typmod: DecimalTypmod | null;
  // The varchar(n) max-length typmod when type is text (spec/design/types.md §15).
  varcharLen: number | null;
  // The timestamp precision / interval qualifier typmod (mirrors Column).
  temporal: TemporalTypmod | null;
  // A host field's typmod (host-types.md §2.5), its catalog type's `typmod`.
  hostTypmod: number | null;
  notNull: boolean;
};

// colTypeScalar is the inner scalar of a scalar ColType (or an array/range element ColType) — the
// resolved-type mirror of typeScalar. A composite reaches a scalar-only path only after the caller
// branches on kind.
export function colTypeScalar(ct: ColType): ScalarType {
  if (ct.kind === "scalar") return ct.scalar;
  throw new Error("non-scalar ColType where a scalar was expected (spec/design/composite.md)");
}

// colTypeKeyable reports whether this resolved type is key-encodable (encoding.md §2.15,
// composite.md §6): every scalar (except json/jsonb/jsonpath), every range, and every scalar-element
// array is keyable; a composite is keyable iff EVERY field is (recursive). The one non-keyable inner
// type is an array whose element is itself a composite — the array key admits only scalar elements
// (§2.14) — so an array-of-composite (column or composite field) stays a deferred 0A000 key even now
// that the bare composite container is keyable. Terminates: the composite type graph is proven
// acyclic and depth-bounded (MAX_COMPOSITE_DEPTH) at CREATE TYPE (spec/design/composite.md §3).
export function colTypeKeyable(ct: ColType): boolean {
  switch (ct.kind) {
    case "scalar":
      // A host type keys by its class or its custom key; a non-comparable one has no key
      // (host-types.md §2.3), nor yet does the jsonb class.
      if (ct.host !== undefined) return ct.host.keyable();
      return scalarIsKeyable(ct.scalar);
    case "range":
      // A range's element is always a keyable scalar subtype (spec/design/ranges.md §2).
      return true;
    case "array":
      // A scalar-element array is keyable (float included); an array-of-composite is not. An
      // enum-element array keys its elements by sort key (encoding.md §2.14 + §2.17).
      if (ct.elem.kind === "scalar" && ct.elem.host !== undefined) return ct.elem.host.keyable();
      return (
        (ct.elem.kind === "scalar" && scalarIsKeyable(ct.elem.scalar)) || ct.elem.kind === "enum"
      );
    case "composite":
      return ct.fields.every((f) => colTypeKeyable(f.type));
    case "enum":
      // An enum keys by its label's sort key (enum-sortkey-terminated, encoding.md §2.17).
      return true;
  }
}

// resolveColType resolves a catalog Type into a self-contained ColType against the database's
// composite definitions (keyed by exact name, the Snapshot.types map). A composite reference
// is looked up by exact name and recursively resolved; the lookup is guaranteed to succeed
// because validateCompositeTypes (the two-pass load / CREATE TYPE gate) proved every reference
// exists and the graph is acyclic before any store is built (spec/design/composite.md §3).
export function resolveColType(
  ty: Type,
  types: Map<string, CompositeType>,
  enums: EnumMap,
): ColType {
  // fixedDec is always present on a resolved scalar (undefined here) so that every scalar ColType a
  // store holds has one object shape — the leaf codec reads these on its hot path.
  if (ty.kind === "scalar") return scalarColType(ty.scalar);
  if (ty.kind === "host") {
    const e =
      ty.entry ??
      placeholderEntry(ty.name, ty.componentId, ty.version, "it is not registered", ty.layout);
    // A persisted use stores in the class its reference records: its typmod's under a class rule
    // (layout-classes.md §13.7 7i item 3), the registered class otherwise.
    return hostUseColType(e, ty.layout);
  }
  if (ty.kind === "array") return { kind: "array", elem: resolveColType(ty.elem, types, enums) };
  if (ty.kind === "enum") {
    const t = enums.get(ty.name);
    if (t === undefined) {
      throw new Error("enum type reference resolved at load / CREATE TABLE");
    }
    return { kind: "enum", t };
  }
  if (ty.kind === "range") {
    // A range column (spec/design/ranges.md §3): structural like array, the element resolved inline.
    // The element is always one of the six scalar subtypes, so the recursion bottoms out at a
    // scalar ColType immediately.
    return { kind: "range", elem: resolveColType(ty.elem, types, enums) };
  }
  if (ty.kind === "record") {
    // An anonymous record (a derived relation's synthetic column, composite.md §1) resolves to the
    // composite shape it carries inline — the same codec, comparison, and rendering as a named
    // composite, under PostgreSQL's display name `record`.
    return {
      kind: "composite",
      name: "record",
      fields: ty.fields.map((f) => ({
        name: f.name,
        type: resolveColType(f.ty, types, enums),
        typmod: null,
        varcharLen: null,
        temporal: null,
        hostTypmod: null,
        notNull: false,
      })),
    };
  }
  const def = types.get(ty.name);
  if (def === undefined) {
    throw new Error("composite type reference resolved by validateCompositeTypes");
  }
  return {
    kind: "composite",
    name: def.name,
    fields: def.fields.map((f) => ({
      name: f.name,
      type: resolveColType(f.type, types, enums),
      typmod: f.decimal,
      varcharLen: f.varcharLen,
      temporal: f.temporal,
      hostTypmod: hostTypmodOf(f.type),
      notNull: f.notNull,
    })),
  };
}

// columnIndex returns the index of the named column (exact name, grammar.md §3), or -1.
export function columnIndex(t: Table, name: string): number {
  for (let i = 0; i < t.columns.length; i++) {
    if (t.columns[i]!.name === name) return i;
  }
  return -1;
}

// pkIndices returns the primary-key member columns' indices in KEY order (the explicit
// pk list — the v5 catalog persists key order independent of declaration order). Empty =
// the table has no primary key (synthetic rowid keys).
export function pkIndices(t: Table): number[] {
  return t.pk;
}

// primaryKeyIndex returns the primary-key column's index iff the key is SINGLE-column, else -1.
// Callers that genuinely require one member (notably OR/IN interval sets) use this helper; tuple bounds
// iterate pkIndices directly.
export function primaryKeyIndex(t: Table): number {
  const idxs = pkIndices(t);
  return idxs.length === 1 ? idxs[0]! : -1;
}

// Timezone dependencies of persisted expressions (index-dependencies.md, format 32).
export type TimeZoneDep = { name: string; version: string; checksum: number };
export type TimeZoneDeps = { dynamic: boolean; zones: TimeZoneDep[] };
