package jed

import (
	"math"
)

// Column is a column definition: name, declared type, nullability, primary-key flag.
type catColumn struct {
	Name string
	// Type is the column's declared type — a built-in scalar or a user-defined composite
	// (spec/design/composite.md). The open Type wrapper (CLAUDE.md §4): scalar-only call sites
	// read Type.ScalarTy(); the value codec / resolver branch on Type.IsComposite() (S2+).
	Type dataType
	// Decimal is the numeric(p,s) typmod for a decimal column, or nil for a non-decimal column
	// OR an unconstrained numeric (spec/design/decimal.md §2). A constrained decimal column
	// coerces stored values to this precision/scale.
	Decimal *decimalTypmod
	// VarcharLen is the varchar(n) max-length typmod for a text column, or nil for a non-text
	// column OR an unbounded text (spec/design/types.md §15). n counts code points; an
	// over-length assignment traps 22001. Persisted as a u32 in the typmod slot (type_code 4,
	// format_version 22).
	VarcharLen *uint32
	// Temporal is the timestamp(p) / timestamptz(p) precision or the interval qualifier and
	// precision (spec/design/timestamp.md §8, interval.md §6.1), or nil for any other column OR an
	// unmodified timestamp/interval. A stored value is rounded/cut to it. Persisted in the column
	// entry's typmod slot when type_code is 9, 10, or 11 (format_version 43).
	Temporal   *temporalTypmod
	PrimaryKey bool
	// NotNull is implied true for a PRIMARY KEY column.
	NotNull bool
	// Default is the column's CONSTANT DEFAULT value, pre-evaluated and type-coerced at CREATE
	// TABLE, or nil if it has no default or an EXPRESSION default (DefaultExpr). A non-nil
	// pointer to a ValNull value is an explicit DEFAULT NULL. Applied for an omitted column or a
	// DEFAULT keyword at INSERT (spec/design/constraints.md §2).
	Default *Value
	// DefaultExpr is the column's EXPRESSION DEFAULT (a non-constant default like uuidv7() or
	// 1 + 1), or nil if it has no default or a constant default (Default). Mutually exclusive
	// with Default. Stored as expression text (re-rendered verbatim at every commit, like a
	// CHECK — spec/fileformat/format.md) plus the parsed expression the write paths resolve and
	// evaluate per row (spec/design/constraints.md §2).
	DefaultExpr *defaultExprDef
	// Identity records whether the column is a GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY column,
	// and which kind (spec/design/sequences.md §13). nil is a non-identity column. An identity column
	// also carries NotNull + a DefaultExpr (nextval of its owned sequence); the kind gates whether an
	// explicit INSERT/UPDATE value is accepted (428C9). Persisted as two column flag bits
	// (format_version 15: bit4 is_identity, bit5 identity_always).
	Identity *identityKind
	// Generated is the column's generation expression when it is a generated column
	// (`GENERATED ALWAYS AS (expr) [STORED | VIRTUAL]` — spec/design/generated-columns.md), else nil. A
	// generated column has no Default / DefaultExpr and is never an identity column: the expression
	// lives here so no default-applying path can mistake it for a default. It resolves against the
	// table's own columns and is computed per row after the base row is built (§3.1). Persisted
	// through the expression-default text slot with column flag bit7 is_generated
	// (format_version 55, §9).
	Generated *defaultExprDef
	// GeneratedVirtual is whether the generated column is VIRTUAL (`GENERATED ALWAYS AS (expr)
	// [VIRTUAL]` — generated-columns.md §5): never stored (its row slot is always NULL), every
	// reference resolves to its expression. Meaningful only with Generated. Persisted as column flag
	// bit0 generated_virtual (format_version 62).
	GeneratedVirtual bool
	// Collation is the column's EFFECTIVE collation — "" is C (byte / code-point order, the
	// unchanged fast path), a non-empty name a loaded non-C collation (spec/design/collation.md §1).
	// Frozen at CREATE TABLE: an explicit COLLATE "name", else the per-database default as of
	// creation (PG-matching). Only a text column carries one. A column reference's IMPLICIT collation
	// in the derivation (42P22); persisted as column flag bit6 + a trailing name (format_version 17).
	Collation string
	// NoCollation marks a SYNTHETIC relation's text column (a derived table / CTE / writable-CTE
	// RETURNING output — spec/design/collation.md §1 "Derived relations") whose body output derived NO
	// collation (a literal, a non-propagating expression, a VALUES / set-operation column): it takes a
	// neighbour's collation, where a catalog column (false) is implicitly Collation (C if ""). A body
	// output's implicit or explicit collation rides Collation instead. Never persisted.
	NoCollation bool
	// CollationConflict marks a SYNTHETIC relation's text column whose body output settled to NO
	// determinable collation (a UNION ALL / VALUES column over conflicting implicit collations, or an
	// indeterminate body expression — spec/design/collation.md §1): it yields to any neighbour's
	// collation, but consuming it alone (a bare ORDER BY) is 42P22. Never persisted.
	CollationConflict bool
	// Domain is the domain the column was declared with (spec/design/domain.md §2): Type and the
	// typmod fields are then the domain's erased base, and this records the domain use whose
	// constraints every assignment checks. nil for a column of a non-domain type.
	Domain *domainUse
}

// domainUse is a domain use at a declaration site (spec/design/domain.md §2): the column, composite
// field, or domain base was declared Name (Element false) or Name[] (Element true).
type domainUse struct {
	Name    string
	Element bool
}

// typeText is the declared type text — the domain's name, [] appended for an element use.
func (u *domainUse) typeText() string {
	if u.Element {
		return u.Name + "[]"
	}
	return u.Name
}

func sameDomainUse(a, b *domainUse) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// domainCheck is one CHECK of a domain (spec/design/domain.md §1).
type domainCheck struct {
	Name     string
	ExprText string
	Expr     exprNode
	// Unparsed marks stored text this binary's parser rejects: applying the domain is XX003.
	Unparsed bool
	NotValid bool
	// HostDeps are the check's persisted host-function dependencies (builtin-registration.md §7
	// step 7a, format_version 84; a table CHECK's rule, extensibility.md §7.1.2), verified whenever
	// the check is compiled to be applied.
	HostDeps []hostFuncDep
}

// domainType is a domain (spec/design/domain.md): a named base type plus constraints. Type and the
// typmod fields are the ERASED base (the innermost non-domain type); BaseDomain records the declared
// base when it is itself a domain or an array of one. Never mutated in place once registered.
type domainType struct {
	Name       string
	Type       dataType
	Decimal    *decimalTypmod
	VarcharLen *uint32
	Temporal   *temporalTypmod
	BaseDomain *domainUse
	// Collation is the domain's collation (its own COLLATE, else its base domain's at CREATE);
	// HasColl false means none (a column takes the database default). "C" is an explicit C.
	Collation string
	HasColl   bool
	// NotNull marks a NOT NULL domain; NotNullName is that constraint's name.
	NotNull     bool
	NotNullName string
	Default     *defaultExprDef
	// Checks are in ascending byte order of the name.
	Checks []domainCheck
}

// hasConstraint reports whether name is taken by one of the domain's constraints.
func (d *domainType) hasConstraint(name string) bool {
	if d.NotNull && d.NotNullName == name {
		return true
	}
	for _, c := range d.Checks {
		if c.Name == name {
			return true
		}
	}
	return false
}

// cloneDomain is a copy whose Checks slice can be changed without touching d.
func (d *domainType) cloneDomain() *domainType {
	c := *d
	c.Checks = append([]domainCheck(nil), d.Checks...)
	return &c
}

// defaultText is the column's DEFAULT as canonical SQL text (introspection.md §5 column_default):
// an expression default's persisted expression text verbatim, or a constant default's stored value
// as a SQL literal (sqlLiteral). ok is false for no default and for DEFAULT NULL (PostgreSQL stores
// no default for it).
func (c *catColumn) defaultText() (text string, ok bool) {
	if c.DefaultExpr != nil {
		return c.DefaultExpr.ExprText, true
	}
	if c.Default == nil || c.Default.kind == ValNull {
		return "", false
	}
	return c.Default.sqlLiteral(), true
}

// IdentityKind is the kind of an IDENTITY column (spec/design/sequences.md §13). IdentityAlways
// (GENERATED ALWAYS) rejects an explicit INSERT/UPDATE value (428C9) unless overridden;
// IdentityByDefault (GENERATED BY DEFAULT) accepts one, behaving like serial. Persisted as flag
// bit5 identity_always (set ⇒ Always, clear ⇒ ByDefault), meaningful only with bit4 is_identity.
type identityKind int

const (
	identityAlways identityKind = iota
	identityByDefault
)

// DefaultExpr is a column's EXPRESSION DEFAULT (spec/design/constraints.md §2): its persisted
// expression text — written back verbatim at every commit so the catalog bytes are stable
// (spec/fileformat/format.md "Check-expression text") — and the parsed expression the write
// paths resolve (against an empty scope, no columns) and evaluate per inserted row. Modeled on
// CheckConstraint.
type defaultExprDef struct {
	ExprText string
	Expr     exprNode
	// Unparsed marks stored text this binary's parser rejects (spec/design/unparsable-definitions.md):
	// Expr is empty, ExprText is kept verbatim, and applying the default is XX003.
	Unparsed bool
	// HostDeps are a stored generated column's persisted host-function dependencies
	// (builtin-registration.md §7 step 7a, format_version 84): the v31 list, sorted as an index's,
	// verified whenever a write computes the column. Always nil for a default (extensibility.md
	// §7.1.1 records nothing for one) and for a virtual column.
	HostDeps []hostFuncDep
}

// Table is a table definition.
type catTable struct {
	Name    string
	Columns []catColumn
	// symChain carries the table's symbol-table chain reference from decodeTableEntry to the store
	// being loaded (PROTOTYPE, leaf_sym.go); the zero reference otherwise.
	symChain symChainRef
	// PK is the primary-key member column ordinals in KEY order (which may differ from
	// declaration order — constraints.md §3; the v5 catalog persists this list). Empty =
	// no primary key (synthetic rowid keys). The per-column PrimaryKey flag is derived
	// membership convenience; this list is the authority for order.
	PK []int
	// Checks is the table's CHECK constraints in EVALUATION ORDER — ascending byte order
	// of the exact name (spec/design/constraints.md §4.4); the on-disk catalog stores
	// them in this same order. Empty for an unchecked table.
	Checks []checkConstraint
	// Indexes is the table's secondary indexes in ascending name byte order (the
	// catalog's on-disk order and the planner's tie-break order — spec/design/indexes.md).
	Indexes []indexDef
	// ForeignKeys is the table's FOREIGN KEY constraints in ascending name byte order
	// (the catalog's on-disk order and the child-side evaluation order —
	// spec/design/constraints.md §6.9). Empty for a table with none.
	ForeignKeys []foreignKey
	// Exclusions is the table's EXCLUDE constraints in ascending name byte order (the
	// catalog's on-disk order — spec/design/gist.md §7/§8). Each is backed by a GiST index in
	// Indexes. Empty for a table with none.
	Exclusions []exclusionConstraint
	// OnCommit is a temporary table's end-of-transaction action (spec/design/temp-tables.md §5.1).
	// Always onCommitPreserveRows for a persistent or attached table; never serialized (temp catalog
	// entries never reach a file).
	OnCommit onCommitAction
	// ScalarFunc marks the synthetic one-column relation of a scalar set-returning function in
	// FROM (spec/design/functions.md §10): its label is also a whole-row reference to its one
	// column (PostgreSQL's makeWholeRowVar for a scalar function). Never set on a catalog table;
	// never serialized.
	ScalarFunc bool
}

// onCommitAction is what a commit does to a temporary table (spec/design/temp-tables.md §5.1):
// keep it (the default), empty it, or drop it.
type onCommitAction uint8

const (
	onCommitPreserveRows onCommitAction = iota
	onCommitDeleteRows
	onCommitDrop
)

// ExclusionOp is one element's operator in an EXCLUDE constraint (spec/design/gist.md §7) — the
// WITH operator of a (column WITH op) pair. ExclOverlaps is && (a range column, range_ops);
// ExclEqual is = (a fixed-width keyable scalar, the in-core btree_gist). Both are SYMMETRIC, the
// property an exclusion operator must have. Persisted as the v21 per-element strategy byte (&& = 0,
// = 1; format.md).
type exclusionOp int

const (
	// ExclOverlaps is && (range overlap), on-disk code 0.
	exclOverlaps exclusionOp = iota
	// ExclEqual is = (scalar equality), on-disk code 1.
	exclEqual
	// exclHost is an operator of a host type's own GiST opclass (builtin-registration.md §7 step
	// 7d): a registered host operator that is its own commutator, or the type's `=` when the
	// opclass lists it; on-disk code 2, then the symbol and the right operand's type.
	exclHost
)

// ExclusionElement is one (column, operator) element of an EXCLUDE constraint — a member column
// ordinal into the owning table and its WITH operator. The element order matches the backing GiST
// index's column order (spec/design/gist.md §7/§8).
type exclusionElement struct {
	Column int
	Op     exclusionOp
	// Symbol and Right name an exclHost element's operator: its symbol and right operand type (the
	// column's own, as PostgreSQL resolves an exclusion operator over (type, type)).
	Symbol string
	Right  hostSigType
}

// symbol is the element's WITH operator as written.
func (el exclusionElement) symbol() string {
	switch el.Op {
	case exclEqual:
		return "="
	case exclHost:
		return el.Symbol
	}
	return "&&"
}

// ExclusionConstraint is one EXCLUDE constraint (spec/design/gist.md §7): its (relation-namespace)
// name, the backing GiST index that enforces it (by name — the constraint IS its index, the
// UNIQUE-is-its-index model generalized to an explicit operator list), and the (column, operator)
// element vector the conjunction probe needs. Held in ascending name byte order on the table.
// The NULL rule (§7) is enforced at probe time: a row with a NULL in any excluded column never
// conflicts.
type exclusionConstraint struct {
	Name string
	// Index is the backing GiST index's name (equal to Name for a GX3 constraint — it owns the index).
	Index    string
	Elements []exclusionElement
}

// FkAction is the persisted referential action for a foreign key's `ON DELETE` / `ON UPDATE`
// (spec/design/constraints.md §6.6).
type fkAction int

const (
	// FkNoAction is NO ACTION (the default), on-disk code 0.
	fkNoAction fkAction = iota
	// FkRestrict is RESTRICT, on-disk code 1.
	fkRestrict
	// FkCascade is CASCADE, on-disk code 2.
	fkCascade
	// FkSetNull is SET NULL, on-disk code 3.
	fkSetNull
	// FkSetDefault is SET DEFAULT, on-disk code 4.
	fkSetDefault
)

// ForeignKey is one resolved FOREIGN KEY constraint of a table (spec/design/constraints.md §6):
// its (per-table constraint-namespace) name, the referencing column ordinals into THIS table in
// list order, the referenced (parent) table name, the referenced column ordinals into the PARENT
// in list order (same length as Columns), the match type (MatchFull: MATCH FULL rejects a
// partly-NULL referencing tuple, MATCH SIMPLE exempts it — §6.3), and the referential actions. An
// FK owns no B-tree;
// enforcement probes the parent's PK store or a unique index (§6.4). Held in ascending
// name byte order on the table (the catalog's on-disk order and the child-side evaluation
// order — §6.9).
type foreignKey struct {
	Name       string
	Columns    []int
	RefTable   string
	RefColumns []int
	MatchFull  bool
	OnDelete   fkAction
	OnUpdate   fkAction
}

// hostFuncDep is a HOST-FUNCTION DEPENDENCY persisted with an index whose key/predicate expression
// calls a host scalar function (spec/design/extensibility.md §8.1, format_version 31, delivery step
// 4). One entry per DISTINCT host-function signature the index's expressions reference; it is the
// RESOLVED dependency the file records so a reopening binary can detect that its environment now supplies
// a DIFFERENT implementation (a mismatch makes the index unusable — skipped for reads, refused for
// writes — never a silent stale-key read). Sorted by (Name, ArgTypes) when stored so registration
// order never leaks (CLAUDE.md §8).
type hostFuncDep struct {
	// Name is the (exact) SQL function name — the correlation key to a re-resolved reHostFunc node.
	Name string
	// ArgTypes is the exact argument signature — with Name, identifies which overload this pins. A
	// host-type argument is persisted with its type's identity (host-types.md §8).
	ArgTypes []hostSigType
	// ArgSpellings is a generic function's signature (format_version 85, builtin-registration.md §7
	// step 7b): per argument, "" where ArgTypes names the slot's type, else the slot's spelling
	// (family:integer, anyelement, i64[]) with ArgTypes noSig. nil for a concrete signature.
	ArgSpellings []string
	// Result is the declared result type at CREATE INDEX (recorded for completeness).
	Result hostSigType
	// ResultSpelling is a generic function's result rule or container result (promoted,
	// same_as_input, anyelement, text[]) with Result noSig; "" when Result names the type.
	ResultSpelling string
	// ComponentID is the host's stable component identity at CREATE INDEX. Required for an
	// index-backing function; a reopen whose registry supplies a different one makes the index unusable.
	ComponentID string
	// SemanticVersion is the host's semantic version at CREATE INDEX. A reopen whose registry bumped it
	// forces a rebuild (the index unusable meanwhile), never a silent stale-key read.
	SemanticVersion uint32
}

// hostOpclassDep is one GiST key column's host opclass dependency (builtin-registration.md §7 step 7c,
// D5): a host opclass is a registration outside the reserved component, so an index over it records
// which routines built its bounds.
type hostOpclassDep struct {
	// Type is the keyed column's host type (a type reference, no typmod).
	Type hostSigType
	// Opclass is the opclass's name; ComponentID and Version its identity at CREATE INDEX or REINDEX.
	Opclass     string
	ComponentID string
	Version     uint32
}

// IndexKey is one index key element (spec/design/indexes.md §1): a bare column (by ordinal into
// the table's columns) or an expression over the table's columns (`lower(email)`), carrying its
// persisted canonical text and the re-parsed (unresolved) AST — the write/plan paths re-resolve it
// against the table per statement, exactly as a CHECK is re-resolved. Go has no sum types: Expr ==
// nil discriminates a column key (read Col) from an expression key (read Expr). Only a B-tree index
// may carry an expression element.
type indexKey struct {
	GistName string // selected host opclass, restored from the per-key v86 dependency
	Col      int
	Expr     *indexKeyExpr
}

// indexKeyExpr is an index expression key's persisted text + parsed AST (modeled on
// checkConstraint / defaultExprDef).
type indexKeyExpr struct {
	ExprText string
	Expr     exprNode
	// Unparsed marks stored text this binary's parser rejects (spec/design/unparsable-definitions.md):
	// Expr is empty and ExprText is kept verbatim. The index is skipped by reads and refuses writes.
	Unparsed bool
}

// columnKeys wraps a plain column-ordinal list as index key elements (the common case — a
// column-only index built from a UNIQUE / GiST / auto-derived column list).
func columnKeys(cols []int) []indexKey {
	keys := make([]indexKey, len(cols))
	for i, c := range cols {
		keys[i] = indexKey{Col: c}
	}
	return keys
}

// asColumn returns the column ordinal if this is a plain column key, else (0, false) for an
// expression key.
func (k indexKey) asColumn() (int, bool) {
	if k.Expr != nil {
		return 0, false
	}
	return k.Col, true
}

// IndexDef is one secondary index of a table (spec/design/indexes.md): its
// (relation-namespace) name and its key elements in index-key order (columns and/or
// expressions, duplicates allowed — PG). The index's B-tree lives in the snapshot's
// index-store map, keyed by the exact name. A Unique index enforces uniqueness over its
// key tuple (NULLS DISTINCT — spec/design/indexes.md §8); it is what backs a UNIQUE constraint
// (spec/design/constraints.md §5).
type indexDef struct {
	Name   string
	Keys   []indexKey
	Unique bool
	// Constraint marks the unique index that backs a UNIQUE constraint (CREATE TABLE … UNIQUE,
	// ALTER TABLE … ADD UNIQUE — constraints.md §5) rather than a bare CREATE UNIQUE INDEX
	// (format_version 50, index_flags bit5). Only a constraint index is a constraint: DROP INDEX
	// refuses it (2BP01) and ALTER TABLE … DROP CONSTRAINT, ON CONFLICT ON CONSTRAINT and
	// jed_constraints see only it. Always Unique and B-tree.
	Constraint bool
	Kind       indexKind
	// Predicate is a PARTIAL index's WHERE predicate (spec/design/indexes.md §9): only rows whose
	// predicate is TRUE are indexed / constrained. nil for an ordinary (full) index. Carries the
	// persisted canonical text + the re-parsed (unresolved) AST — re-resolved against the table per
	// statement, like an expression key (indexKeyExpr). Partial indexes are B-tree only.
	Predicate *indexKeyExpr
	// HostDeps are persisted HOST-FUNCTION dependencies (spec/design/extensibility.md §8.1,
	// format_version 31): one entry per distinct host scalar function this index's key/predicate
	// expressions call, each pinning the component identity + semantic version the index was built
	// against. nil for the common index with no host-function key (byte-identical to v30 then). On
	// reopen the per-statement re-resolution (resolveIndexWithParams) compares each against the current
	// registry; a mismatch makes the index unusable. Sorted by (Name, ArgTypes).
	HostDeps     []hostFuncDep
	TimezoneDeps timeZoneDeps
	// OpclassDeps are a GiST index's host opclass dependencies (format_version 86,
	// builtin-registration.md §7 step 7c): one per key column whose type's own opclass it keys, in
	// key order, pinning the opclass's name, component identity and version. nil for every other
	// index. A reopen whose registry supplies another makes the index unusable until REINDEX.
	OpclassDeps []hostOpclassDep
	// Orders is the per-key-element sort order (spec/design/indexes.md §11, format_version 46),
	// parallel to Keys. EMPTY when every element is the default ASC NULLS LAST — the common index,
	// written with no option bytes (byte-identical to v45); otherwise exactly len(Keys) entries.
	// B-tree only (GIN/GiST reject ASC/DESC/NULLS). Read through keyOrder.
	Orders []keyOrder
}

// isUniqueConstraint reports whether this index backs a UNIQUE constraint (and so is one).
func (d *indexDef) isUniqueConstraint() bool {
	return d.Unique && d.Constraint
}

// keyOrder is key element i's sort order (ASC NULLS LAST when the index carries no options).
func (d *indexDef) keyOrder(i int) keyOrder {
	if i < len(d.Orders) {
		return d.Orders[i]
	}
	return keyOrder{}
}

// keyOrders is every key element's sort order, full length (len(Keys)).
func (d *indexDef) keyOrders() []keyOrder {
	out := make([]keyOrder, len(d.Keys))
	for i := range out {
		out[i] = d.keyOrder(i)
	}
	return out
}

// canonicalKeyOrders normalizes a per-element order list to the canonical form: nil when all are
// default.
func canonicalKeyOrders(orders []keyOrder) []keyOrder {
	for _, o := range orders {
		if !o.isDefault() {
			return orders
		}
	}
	return nil
}

// allColumns reports whether every key element is a plain column (no expression key) — the common
// case, and the GIN/GiST invariant. Lets column-only code paths fast-check.
func (d *indexDef) allColumns() bool {
	for _, k := range d.Keys {
		if k.Expr != nil {
			return false
		}
	}
	return true
}

// columnOrdinals returns the key elements' column ordinals if every element is a plain column, else
// nil (the index has at least one expression key). The many column-only consumers — the GIN/GiST
// entry builders, FK-target matching, introspection — use this; an expression key makes the index
// ineligible for those (an FK cannot target an expression index, etc.).
func (d *indexDef) columnOrdinals() []int {
	out := make([]int, 0, len(d.Keys))
	for _, k := range d.Keys {
		c, ok := k.asColumn()
		if !ok {
			return nil
		}
		out = append(out, c)
	}
	return out
}

// firstColumn returns the column ordinal of the first key element, assuming a single-column index —
// used by the GIN/GiST paths, which are always single-column plain-column indexes (this slice).
func (d *indexDef) firstColumn() int {
	c, ok := d.Keys[0].asColumn()
	if !ok {
		panic("GIN/GiST index key is a plain column")
	}
	return c
}

// viewDef is a view (spec/design/views.md §3): a named, persisted query, the fifth database-level
// catalog object. It has no storage of its own. Definition is the canonical token text of its body
// after `*` freezing and RENAME rewrites; reading the view plans it again as the equivalent derived
// table (§4). Output types are never stored — planning derives them. Never mutated in place (a
// rewrite installs a fresh viewDef), so snapshot clones share it.
type viewDef struct {
	// Name is the exact view name (grammar.md §3).
	Name string
	// Columns are the output column names, in order (the column list applied over the body's names).
	Columns []string
	// Definition is the stored canonical definition (format.md *Check-expression text*).
	Definition string
	// Deps are the tables and views the body reads, in ascending name byte order (§6).
	Deps []viewDep
	// Body is the parsed definition — parsed at create and at load, never persisted. nil when the
	// stored definition does not parse in this binary (Unparsed).
	Body *queryExpr
	// Unparsed marks a definition this binary's parser rejects (spec/design/unparsable-definitions.md
	// §3.1): every use of the view is XX003, and Definition is written back verbatim.
	Unparsed bool
	// Depth is the body's nesting depth (spec/design/views.md §4.1), from the same parse as Body.
	Depth int
	// CheckOption is the view's check option, if any (spec/design/views.md §15.6).
	CheckOption checkOption
	// Defaults are each output column's default (spec/design/views.md §16.1), index-aligned with
	// Columns (nil = none).
	Defaults []*defaultExprDef
	// SecurityBarrier is the security_barrier option (views.md §16.2).
	SecurityBarrier bool
	// SecurityInvoker is the security_invoker option (views.md §16.2): the body's relations are
	// checked against the session that reads or writes through the view.
	SecurityInvoker bool
	// Materialized marks a materialized view (spec/design/materialized-views.md §5): the view half of
	// a relation whose rows live in the same-named table (the table half).
	Materialized bool
	// Populated is whether a materialized view is populated (§4); always false for a plain view.
	Populated bool
}

// viewDefault is the default of a view's column i, or nil.
func (v *viewDef) viewDefault(i int) *defaultExprDef {
	if i < len(v.Defaults) {
		return v.Defaults[i]
	}
	return nil
}

// viewDepKind is what a view dependency names (format.md *View entry* dep_kind).
type viewDepKind uint8

const (
	viewDepTable viewDepKind = 0
	viewDepView  viewDepKind = 1
	// viewDepSequence is a sequence the body names in a constant nextval / currval / setval argument
	// (§6, v48).
	viewDepSequence viewDepKind = 2
	// viewDepType is a composite type the body names or outputs (§6, v48).
	viewDepType viewDepKind = 3
)

// viewDep is one persisted view dependency (spec/design/views.md §6): a table with the exact set of
// its columns the body references (ascending byte order), or a view (no columns).
type viewDep struct {
	Kind    viewDepKind
	Name    string
	Columns []string
}

// SequenceDef is a sequence (spec/design/sequences.md): a named, persisted, monotonic i64
// generator — the third database-level catalog-object kind (after tables and composite types).
// The definition fields (Increment/MinValue/MaxValue/Start/Cache/Cycle) are immutable; LastValue
// + IsCalled are the mutable counter state a nextval advances. The whole struct lives in the
// snapshot catalog, so the counter is transactional by construction (sequences.md §5).
type sequenceDef struct {
	// Name is the sequence name (exact name; looked up byte-exactly).
	Name string
	// Increment is the step per nextval (non-zero). Positive = ascending, negative = descending.
	Increment int64
	// MinValue is the inclusive lower bound.
	MinValue int64
	// MaxValue is the inclusive upper bound.
	MaxValue int64
	// Start is the first value nextval returns (on a fresh sequence, LastValue == Start).
	Start int64
	// Cache is the PostgreSQL CACHE size — stored for fidelity but behaves as 1 (sequences.md §7).
	Cache int64
	// Cycle is whether nextval wraps at a bound (CYCLE) instead of raising 2200H.
	Cycle bool
	// LastValue is the mutable counter: the most recent value produced (or Start before the first
	// call).
	LastValue int64
	// IsCalled is whether nextval has been called: false ⇒ the next call returns LastValue (=
	// Start) without incrementing; true ⇒ it adds Increment (PostgreSQL's is_called).
	IsCalled bool
	// OwnedBy is the OWNED BY link for a sequence created by a serial column
	// (spec/design/sequences.md §12) — non-nil records the owning table + column ordinal, nil for a
	// plain CREATE SEQUENCE. Persisted (format_version 13, the has_owner flag bit): it drives
	// DROP TABLE auto-drop and the DROP SEQUENCE 2BP01. A plain DEFAULT nextval('s') creates no
	// owner link (PG — sequences.md §10 decision 4).
	OwnedBy *seqOwner
}

// SeqOwner is the OWNED BY reference of a serial-created sequence (spec/design/sequences.md §12):
// the owning table (original case) and the owning column's 0-based ordinal. Persisted on the
// sequence catalog entry (format.md *Sequence entry*, v13).
type seqOwner struct {
	Table  string
	Column uint16
}

// sameSequenceDefinition reports whether a and b define the same sequence, ignoring the counter
// (LastValue/IsCalled): the test for a sequence catalog change (change-notifications.md §2.1).
func sameSequenceDefinition(a, b *sequenceDef) bool {
	if a.Increment != b.Increment || a.MinValue != b.MinValue || a.MaxValue != b.MaxValue ||
		a.Start != b.Start || a.Cache != b.Cache || a.Cycle != b.Cycle {
		return false
	}
	if a.OwnedBy == nil || b.OwnedBy == nil {
		return a.OwnedBy == nil && b.OwnedBy == nil
	}
	return *a.OwnedBy == *b.OwnedBy
}

// SeqDataType is a sequence's value data type (`AS smallint | integer | bigint`,
// spec/design/sequences.md §14). Its only effect is on the bounds: it sets the default + validated
// MINVALUE/MAXVALUE. The counter is always an i64, and the type is not persisted (it is reducible to
// the bounds), so this is a parse/build-time concept only.
type seqDataType int

const (
	seqSmallInt seqDataType = iota
	seqInteger
	seqBigInt
)

// Range returns the inclusive value range [T_min, T_max] of the type (the natural i16/i32/i64 range).
func (t seqDataType) Range() (int64, int64) {
	switch t {
	case seqSmallInt:
		return math.MinInt16, math.MaxInt16
	case seqInteger:
		return math.MinInt32, math.MaxInt32
	default: // SeqBigInt
		return math.MinInt64, math.MaxInt64
	}
}

// PgName returns the PostgreSQL type name used in error messages (smallint / integer / bigint).
func (t seqDataType) PgName() string {
	switch t {
	case seqSmallInt:
		return "smallint"
	case seqInteger:
		return "integer"
	default: // SeqBigInt
		return "bigint"
	}
}

// DefaultBounds returns the type defaults for an ascending (increment > 0) vs descending sequence,
// before any explicit MIN/MAX/START override (PostgreSQL init_params): ascending ⇒ [1, T_max],
// start = MIN; descending ⇒ [T_min, -1], start = MAX.
func (t seqDataType) DefaultBounds(increment int64) (int64, int64) {
	lo, hi := t.Range()
	if increment < 0 {
		return lo, -1
	}
	return 1, hi
}

// SeqDataTypeFromName resolves an `AS <name>` type to a sequence data type. ok is false if the name
// is not an integer type (caller raises 22023 "sequence type must be smallint, integer, or bigint").
func seqDataTypeFromName(name string) (seqDataType, bool) {
	s, ok := scalarTypeFromName(name)
	if !ok {
		return 0, false
	}
	return seqDataTypeForScalar(s)
}

// SeqDataTypeForScalar returns the sequence data type matching a column's integer scalar
// (serial/identity auto-wiring): an i16/i32/i64 column maps to smallint/integer/bigint; any other
// scalar → ok false.
func seqDataTypeForScalar(s scalarType) (seqDataType, bool) {
	switch s {
	case scalarInt16:
		return seqSmallInt, true
	case scalarInt32:
		return seqInteger, true
	case scalarInt64:
		return seqBigInt, true
	default:
		return 0, false
	}
}

// IndexKind selects an ordered B-tree (the default), a GIN inverted index (spec/design/gin.md),
// or a GiST R-tree (spec/design/gist.md). Persisted as the per-index index_kind byte (v13: GIN;
// v20: GiST).
type indexKind byte

const (
	indexBtree indexKind = 0
	indexGin   indexKind = 1
	indexGist  indexKind = 2
)

// CompositeType is a user-defined composite (row) type (spec/design/composite.md): a named,
// ordered list of typed fields, living in the database's type catalog (a database-level object,
// not per-table). Created by CREATE TYPE name AS (field type, …), referenced by name from a
// column's Type. Recursive — a field's Type may itself be a composite (a nested composite,
// persisted by name; spec/fileformat/format.md *Composite-type entry*).
type compositeType struct {
	// Name is the type name (original case — round-trips what the user typed); looked up
	// by exact name.
	Name string
	// Fields are the fields in declaration order (≥ 1).
	Fields []compositeField
}

// CompositeField is one field of a composite type: its name, type, and declared nullability.
type compositeField struct {
	Name string
	Type dataType
	// Decimal is the decimal numeric(p,s) typmod when Type is decimal, else nil (mirrors Column).
	Decimal *decimalTypmod
	// VarcharLen is the varchar(n) max-length typmod when Type is text, else nil (mirrors Column,
	// spec/design/types.md §15).
	VarcharLen *uint32
	// Temporal is the timestamp precision / interval qualifier typmod (mirrors Column).
	Temporal *temporalTypmod
	// NotNull is whether the field was declared NOT NULL.
	NotNull bool
	// Domain is the domain the field was declared with (spec/design/domain.md §2), else nil.
	Domain *domainUse
}

// ColType is a fully-resolved storage/codec column type (spec/design/composite.md §4): a scalar,
// or a composite resolved to the codec/coercion tree of its fields. Built ONCE from a catalog Type
// against the snapshot's composite-type definitions (ResolveColType) and held by the TableStore, so
// the value codec and store-coercion never re-walk the type catalog on every row. Recursive — a
// composite field may itself be composite. Go has no sum types, so the composite arm is a non-nil
// Fields slice discriminant: Composite == false means scalar (read Scalar); Composite == true means
// a resolved composite (read Name/Fields). The codec reads only the scalar / field structure; the
// field Typmod / NotNull are consulted by store-coercion (executor).
type colType struct {
	// Composite discriminates: false ⇒ a scalar (Scalar is meaningful); true ⇒ a composite
	// (Name/Fields are meaningful).
	Composite bool
	// The small fields below share Composite's word, which keeps the struct at 80 bytes. At 88 a
	// by-value copy of a copy ends in an overlapping 16-byte move that the processor cannot forward
	// from the store before it, and every per-value type check in a scan paid for it.
	// DecSlot is the slot width in bytes (2, 4, 8, or 16) when this is a TABLE COLUMN declared
	// numeric(p,s) with p <= 38 (spec/fileformat/format.md v51/v61, spec/design/decimal.md §6a), else
	// 0: the column's leaf slot is the value's unscaled integer at the column scale DecScale (read at
	// display scale max(DecScale, 0)),
	// instead of the variable-width decimal codec. Scalar stays scalarDecimal, so it is a decimal
	// everywhere but the leaf slot — keys, comparison, coercion, and rendering are the scalar's. Set
	// only by storeColType for a top-level column; a decimal field, element, or range bound never
	// carries it. A decimal-class host column naming decimal_io (Host set) carries it too (v89): its
	// slot's decoders wrap the decimal in a host value of the type (hostClassValueOf).
	DecSlot uint8
	// DecScale is the column scale (-1000..1000) a DecSlot column's slot is read at (meaningful only
	// then).
	DecScale int16
	// keyAt, when nonzero, says this table column is a primary-key member whose value is recoverable
	// from the row's storage key: its key bytes start at offset keyAt−1 (PROTOTYPE, leaf_narrow.go).
	// Set only on a table store's column types (markKeyColumns); it is not part of the type.
	keyAt uint16
	// Scalar is the inner scalar type when Composite == false && Elem == nil.
	Scalar scalarType
	// hostWidth is a host column's bytes(n) n when Scalar is its class's carrier carrierBytes (uuid's
	// 16 included), 0 otherwise. With Scalar it names the class this use of the type stores in, which
	// a class rule may make differ from the type's registered class (layout-classes.md §13.7 7i):
	// every byte rule reads the use's class here (hostClass), never the entry's. It fills the byte
	// after Scalar, so the struct does not grow.
	hostWidth uint8
	// Name is the (original-case) composite type name when Composite == true, used in
	// store-coercion error messages.
	Name string
	// Fields is the composite type's resolved fields in declaration order when Composite == true.
	Fields []colField
	// Elem is the resolved element type when this is an array ColType (spec/design/array.md §3),
	// else nil. Structural — the element type is carried inline, recursively.
	Elem *colType
	// RangeElem is the resolved element type when this is a range ColType (spec/design/ranges.md §3),
	// else nil. Structural like array — the element is carried inline, but is always one of the six
	// scalar subtypes (i32/i64/decimal/timestamp/timestamptz/date), never composite/array/nested-range.
	// The codec reads the element scalar for the bound bodies; the range descriptor (discreteness) is
	// re-derived from the element via rangeForElement.
	RangeElem *colType
	// sym, when set, is this table column's symbol table (PROTOTYPE, leaf_sym.go: JED_LEAF_SYM=column):
	// one table for every leaf of the table, trained once and persisted in the table's catalog entry.
	// Like keyAt it is set only on a table store's column types and is not part of the type.
	sym *symTable
	// Enum is the enum type's resolved label table when this is an enum ColType
	// (spec/design/enum.md §3), else nil: the codec maps a stored sort key to its shared label entry
	// through it. Rebuilt for every table that uses the type when ALTER TYPE … ADD VALUE changes it.
	Enum *enumType
	// Host is the host type's entry when this is a host ColType (spec/design/host-types.md §8),
	// else nil. Scalar is the carrier of the class this use stores in (with hostWidth): the codec,
	// leaf regions, keys and statistics treat the value as that class's built-in type, and the decode
	// entry points wrap each value in a host value of this type (its registered form).
	Host *hostTypeEntry
}

// mentionsEnum reports whether this resolved type mentions the enum type name, at any depth (a
// column, an array element, a composite field) — the stores ALTER TYPE … ADD VALUE must rebuild.
func (ct colType) mentionsEnum(name string) bool {
	switch {
	case ct.Enum != nil:
		return ct.Enum.Name == name
	case ct.Elem != nil:
		return ct.Elem.mentionsEnum(name)
	case ct.RangeElem != nil:
		return ct.RangeElem.mentionsEnum(name)
	case ct.Composite:
		for _, f := range ct.Fields {
			if f.Type.mentionsEnum(name) {
				return true
			}
		}
	}
	return false
}

// valueType is this stored type as a SINGLE VALUE's codec type (format.md "Value codec"): the same
// type without the fixed-width decimal slot, which is the leaf's form only. A value persisted
// outside a leaf region — a statistics MCV or histogram bound — is encoded with it.
func (t colType) valueType() colType {
	t.DecSlot, t.DecScale = 0, 0
	return t
}

// storeColType is the resolved STORED type of a table column: resolveColType of its declared type,
// except that a numeric(p,s) column whose typmod gives it a stored width carries its fixed-width
// slot (DecSlot/DecScale). The width is the decimal entry's rule from typmod to width
// (hostTypeEntry.widthOfTypmod, layout-classes.md §13.7 7h item 2), read here once per column, never
// per value. This is the type a table's store and leaf codec hold; a type resolved for a cast, an
// element, or a field goes through resolveColType, which never yields the fixed form.
//
// A decimal-class host type naming decimal_io (its directory entry's flags bit 7, hostTypeRef.DecPack;
// builtin-registration.md §7 step 7f) takes the same slot by the same rule over its packed typmod, so
// a host column declared money2(8,2) stores as numeric(8,2) does. Its values stay host values: the
// slot's encoders read the carried decimal and its decoders wrap the decimal in the column's type.
func storeColType(c *catColumn, types map[string]*compositeType, enums map[string]*enumType) colType {
	ct := resolveColType(c.Type, types, enums)
	if c.Decimal != nil && c.Type.IsDecimal() {
		if w := c.Type.Host.entry.widthOfTypmod(columnTypmod(c)); w != 0 {
			ct.DecSlot, ct.DecScale = w, c.Decimal.Scale
		}
	} else if h := c.Type.Host; ct.Host != nil && h != nil && h.DecPack && h.Typmod != nil {
		if tm, ok := unpackDecimalTypmod(*h.Typmod); ok {
			if w := decimalWidthOfTypmod(tm); w != 0 {
				ct.DecSlot, ct.DecScale = w, tm.Decimal.Scale
			}
		}
	}
	return ct
}

// ColField is one resolved field of a composite ColType — its name, recursively-resolved type, the
// decimal typmod (when the field is decimal), and declared nullability (mirrors CompositeField, but
// with the type fully resolved for the codec/coercion path).
type colField struct {
	Name   string
	Type   colType
	Typmod *decimalTypmod
	// VarcharLen is the varchar(n) max-length typmod when Type is text (spec/design/types.md §15).
	VarcharLen *uint32
	// Temporal is the timestamp precision / interval qualifier typmod (mirrors catColumn).
	Temporal *temporalTypmod
	// HostTypmod is a host field's typmod (host-types.md §2.5), its catalog type's
	// hostTypeRef.Typmod.
	HostTypmod *int32
	NotNull    bool
}

// ScalarColType wraps a scalar type as a (scalar) ColType.
func scalarColType(s scalarType) colType {
	return colType{Scalar: s}
}

// keyable reports whether this resolved type is key-encodable (encoding.md §2.15, composite.md §6):
// every scalar (except json/jsonb/jsonpath), every range, and every scalar-element array is keyable;
// a composite is keyable iff EVERY field is (recursive). The one non-keyable inner type is an array
// whose element is itself a composite — the array key admits only scalar elements (§2.14) — so an
// array-of-composite (column or composite field) stays a deferred 0A000 key even now that the bare
// composite container is keyable. Terminates: the composite type graph is proven acyclic and
// depth-bounded (MAX_COMPOSITE_DEPTH) at CREATE TYPE (spec/design/composite.md §3).
func (ct colType) keyable() bool {
	switch {
	case ct.Host != nil:
		// A host type keys by its class or its custom key; a non-comparable one has no key
		// (host-types.md §2.3).
		return ct.Host.keyable()
	case ct.Composite:
		for _, f := range ct.Fields {
			if !f.Type.keyable() {
				return false
			}
		}
		return true
	case ct.Enum != nil:
		// An enum keys by its label's sort key (enum-sortkey-terminated, encoding.md §2.17).
		return true
	case ct.RangeElem != nil:
		// A range's element is always a keyable scalar subtype (spec/design/ranges.md §2).
		return true
	case ct.Elem != nil:
		// A scalar- or enum-element array is keyable (float included); an array-of-composite is not.
		if ct.Elem.Enum != nil {
			return true
		}
		if ct.Elem.Host != nil {
			return ct.Elem.Host.keyable()
		}
		return ct.Elem.Composite == false && ct.Elem.RangeElem == nil && ct.Elem.Elem == nil &&
			ct.Elem.Scalar.IsKeyable()
	default:
		return ct.Scalar.IsKeyable()
	}
}

// ResolveColType resolves a catalog Type into a self-contained ColType against the database's
// composite definitions (keyed by exact name, the Snapshot.types map). A composite reference is
// looked up by exact name and recursively resolved; the lookup is guaranteed to succeed because
// validateCompositeTypes (the two-pass load / CREATE TYPE gate) proved every reference exists and the
// graph is acyclic before any store is built (spec/design/composite.md §3).
func resolveColType(ty dataType, types map[string]*compositeType, enums map[string]*enumType) colType {
	if ty.hostPath() {
		e := ty.Host.entry
		if e == nil {
			e = &hostTypeEntry{name: ty.Host.Name, componentID: ty.Host.ComponentID, version: ty.Host.Version, unavailable: "it is not registered"}
		}
		// A persisted use stores in the class its reference records: its typmod's under a class rule
		// (layout-classes.md §13.7 7i item 3), the registered class otherwise.
		return hostUseColType(e, ty.Host.ClassCode, ty.Host.Width)
	}
	if ty.Enum != nil {
		et := enums[ty.Enum.Name]
		if et == nil {
			panic("BUG: enum type reference " + ty.Enum.Name + " not resolved at load / CREATE TABLE")
		}
		return colType{Enum: et, Name: et.Name, Scalar: scalarNone}
	}
	if ty.Array != nil {
		elem := resolveColType(*ty.Array, types, enums)
		return colType{Elem: &elem}
	}
	if ty.Range != nil {
		// A range column (spec/design/ranges.md §3): structural like array, the element resolved
		// inline. The element is always one of the six scalar subtypes, so the recursion bottoms out
		// at a scalar ColType immediately.
		elem := resolveColType(*ty.Range, types, enums)
		return colType{RangeElem: &elem}
	}
	if ty.Record != nil {
		// An anonymous record (a derived relation's synthetic column, composite.md §1) resolves to
		// the composite shape it carries inline — the same codec, comparison, and rendering as a named
		// composite, under PostgreSQL's display name `record`.
		fields := make([]colField, len(*ty.Record))
		for i, f := range *ty.Record {
			fields[i] = colField{Name: f.Name, Type: resolveColType(f.Type, types, enums)}
		}
		return colType{Composite: true, Name: "record", Fields: fields}
	}
	if ty.Comp == nil {
		return colType{Scalar: ty.Scalar}
	}
	def := types[ty.Comp.Name]
	fields := make([]colField, len(def.Fields))
	for i, f := range def.Fields {
		fields[i] = colField{
			Name:       f.Name,
			Type:       resolveColType(f.Type, types, enums),
			Typmod:     f.Decimal,
			VarcharLen: f.VarcharLen,
			Temporal:   f.Temporal,
			HostTypmod: hostTypmodOf(f.Type),
			NotNull:    f.NotNull,
		}
	}
	return colType{Composite: true, Name: def.Name, Fields: fields}
}

// CheckConstraint is one CHECK constraint: its (resolved, unique-per-table) name, its
// persisted expression text — written back verbatim at every commit so the catalog bytes
// are stable (spec/fileformat/format.md "Check-expression text") — and the parsed
// expression the write paths resolve and evaluate per candidate row (constraints.md §4).
type checkConstraint struct {
	Name     string
	ExprText string
	Expr     exprNode
	// Unparsed marks stored text this binary's parser rejects (spec/design/unparsable-definitions.md
	// §3.2): Expr is empty, ExprText is kept verbatim, and evaluating the check is XX003.
	Unparsed bool
	// HostDeps are the persisted HOST-FUNCTION dependencies of the check expression
	// (spec/design/extensibility.md §7.1.2, format v35): one per distinct host signature it calls,
	// sorted by (name, arg-type codes). Verified whenever the check is resolved for evaluation —
	// a mismatched registration is XX002. nil for a check that calls no host function.
	HostDeps []hostFuncDep
}

// ColumnIndex returns the index of the named column (exact name), or -1.
func (t *catTable) ColumnIndex(name string) int {
	for i, c := range t.Columns {
		if c.Name == name {
			return i
		}
	}
	return -1
}

// PKIndices returns the primary-key member columns' indices in KEY order (the explicit
// PK list — the v5 catalog persists key order independent of declaration order). Empty =
// the table has no primary key (synthetic rowid keys).
func (t *catTable) PKIndices() []int {
	return t.PK
}

// PrimaryKeyIndex returns the primary-key column's index iff the key is SINGLE-column, else -1.
// Callers that genuinely require one member (notably the OR/IN interval-set path) use this helper;
// tuple-aware PK bounds iterate PKIndices directly.
func (t *catTable) PrimaryKeyIndex() int {
	idxs := t.PKIndices()
	if len(idxs) == 1 {
		return idxs[0]
	}
	return -1
}

// Timezone dependencies of persisted expressions (index-dependencies.md, format 32).
type timeZoneDep struct {
	Name     string
	Version  string
	Checksum uint32
}
type timeZoneDeps struct {
	Dynamic bool
	Zones   []timeZoneDep
}
