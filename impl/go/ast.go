package jed

// Abstract syntax for the step-1 SQL surface. Boring, explicit shapes (CLAUDE.md
// §10); the hand-written parser produces these.

// Statement is a parsed top-level statement (exactly one of the fields is set).
type statement struct {
	Analyze     *analyzeStmt
	CreateTable *createTable
	DropTable   *dropTable
	AlterTable  *alterTable
	CreateIndex *createIndex
	DropIndex   *dropIndex
	// Reindex is `REINDEX` (spec/design/indexes.md §10). Non-nil only for that statement.
	Reindex    *reindexStmt
	CreateType *createType
	// AlterType is `ALTER TYPE name ADD VALUE …` (spec/design/enum.md §1.1).
	AlterType *alterType
	DropType  *dropType
	// CreateDomain/AlterDomain/DropDomain are the domain statements (spec/design/domain.md).
	CreateDomain *createDomain
	AlterDomain  *alterDomain
	DropDomain   *dropDomain
	// CreateFunction/DropFunction/AlterFunction are the function-definition statements
	// (builtin-registration.md D12, funcdef_parse.go).
	CreateFunction *createFunction
	DropFunction   *dropFunction
	AlterFunction  *alterFunction
	// CreateOperator … DropCast are the operator, aggregate and cast definition statements
	// (builtin-registration.md D12 item 7, opdef_parse.go).
	CreateOperator  *createOperator
	DropOperator    *dropOperator
	CreateAggregate *createAggregate
	DropAggregate   *dropAggregate
	CreateCast      *createCast
	DropCast        *dropCast
	// CreateSequence/AlterSequence/DropSequence are the sequence DDL statements
	// (spec/design/sequences.md): a named, persisted i64 generator. Non-nil only for that statement.
	CreateSequence *createSequence
	AlterSequence  *alterSequence
	DropSequence   *dropSequence
	// CreateView/DropView/AlterView are the view DDL statements (spec/design/views.md §1, §7.1).
	CreateView *createView
	DropView   *dropView
	AlterView  *alterView
	// RefreshMatView is `REFRESH MATERIALIZED VIEW` (spec/design/materialized-views.md §3.2).
	RefreshMatView *refreshMatView
	Insert         *insert
	Select         *selectStmt
	// SetOp is a set operation (UNION/INTERSECT/EXCEPT) combining two query expressions
	// (spec/design/grammar.md §25). Non-nil only when at least one set operator is present; a
	// lone SELECT stays in Select, so the plain-query path and host API are untouched.
	SetOp *setOp
	// With is a query prefixed by a WITH clause defining one or more common table expressions
	// (spec/design/cte.md). Non-nil only when a WITH is present; a plain query stays Select/SetOp,
	// so the host API and the no-CTE paths are untouched (the SetOp precedent).
	With   *withQuery
	Update *update
	Delete *deleteStmt
	// Merge is `MERGE INTO … USING … ON … WHEN …` (spec/design/merge.md). Non-nil only for a MERGE.
	Merge *mergeStmt
	// Truncate is `TRUNCATE` (spec/design/grammar.md §65).
	Truncate *truncateStmt
	// Explain is `EXPLAIN [ANALYZE] <statement>` — render the planner's chosen plan for the inner
	// statement instead of running it (spec/design/explain.md). Non-nil only for an EXPLAIN. Plain
	// EXPLAIN plans but never executes; EXPLAIN ANALYZE runs the inner and reports its actual cost.
	Explain *explain
	// Begin/Commit/Rollback are the explicit transaction-control statements (grammar.md §27,
	// transactions.md §4.2). Non-nil only for that statement.
	Begin    *begin
	Commit   *commit
	Rollback *rollback
	// Savepoint is SAVEPOINT / RELEASE [SAVEPOINT] / ROLLBACK … TO [SAVEPOINT] (transactions.md §11).
	Savepoint *savepointStmt
}

// savepointOp says which savepoint statement a savepointStmt is (spec/design/transactions.md §11).
type savepointOp int

const (
	// savepointDefine is SAVEPOINT name — mark the block's current state under name.
	savepointDefine savepointOp = iota
	// savepointRelease is RELEASE [SAVEPOINT] name — forget the newest savepoint named name and every
	// later one, keeping their changes.
	savepointRelease
	// savepointRollbackTo is ROLLBACK … TO [SAVEPOINT] name — restore the state the newest savepoint
	// named name marked, destroying every later savepoint but keeping that one; clears a failed block.
	savepointRollbackTo
)

// savepointStmt is a savepoint statement inside an explicit block (spec/design/transactions.md §11,
// grammar.md §27). Name is the identifier (folded unless quoted). Outside a block every form is 25P01.
type savepointStmt struct {
	Op   savepointOp
	Name string
}

// analyzeStmt is `ANALYZE table [(column, ...)]` (spec/design/statistics.md). An empty Columns
// slice means all columns. ANALYZE is a transactional write even though it only derives catalog
// statistics from existing rows.
type analyzeStmt struct {
	Name    string
	DB      *string
	Columns []string
}

// alterTable is ALTER TABLE slices 1-5 (spec/design/alter.md): one standalone rename or a
// comma-separated mixed action list. Exactly one Rename* field or Actions is populated.
type alterTable struct {
	Name             string
	DB               *string
	IfExists         bool
	RenameTable      string
	RenameColumn     *renamePair
	RenameConstraint *renamePair
	Actions          []alterTableEdit
}

type renamePair struct{ Old, New string }

type alterTableEdit struct {
	Column         *alterColumnAction
	AddColumn      *alterAddColumn
	DropColumn     *alterDropColumn
	AddPrimaryKey  []string
	DropPrimaryKey *alterDropPrimaryKey
	Add            *alterConstraintDef
	Drop           *dropConstraintDef
}

type alterDropPrimaryKey struct{ Cascade bool }

type alterDropColumn struct {
	Name     string
	IfExists bool
	Cascade  bool
}

type alterAddColumn struct {
	Column      columnDef
	Checks      []checkDef
	Uniques     []uniqueDef
	ForeignKeys []foreignKeyDef
	IfNotExists bool
}

type alterConstraintDef struct {
	Check   *checkDef
	Unique  *uniqueDef
	Foreign *foreignKeyDef
	Exclude *excludeDef
}

type dropConstraintDef struct {
	Name     string
	IfExists bool
	Cascade  bool
}

type alterColumnAction struct {
	Column   string
	Kind     alterColumnKind
	Default  *defaultDef
	TypeName string
	TypeMod  *typeMod
	Using    *exprNode
	// Identity is the alterAddIdentity spec: `ADD GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY
	// [( seq_options )]` (alter.md §2.8).
	Identity *identitySpec
	// Generated / SeqOptions / Restart are the alterSetIdentity list (alter.md §2.8): Generated is
	// nil when no `SET GENERATED` was written, else true for ALWAYS and false for BY DEFAULT;
	// SeqOptions and Restart edit the owned sequence exactly as `ALTER SEQUENCE` does, with the
	// column type as the sequence type.
	Generated  *bool
	SeqOptions seqOptions
	Restart    *seqRestart
	// IfExists is alterDropIdentity's `DROP IDENTITY IF EXISTS`.
	IfExists bool
	// Expression is alterSetExpression's new generation expression and its re-rendered token text
	// (the persisted form — generated-columns.md §6.3).
	Expression *generatedDef
}

type alterColumnKind int

const (
	alterSetDefault alterColumnKind = iota
	alterDropDefault
	alterSetNotNull
	alterDropNotNull
	alterSetType
	// alterAddIdentity makes an existing NOT NULL, default-less integer column an identity column
	// with a new owned sequence (alter.md §2.8).
	alterAddIdentity
	// alterSetIdentity is one or more of `SET GENERATED …`, `SET <sequence_option>`, and
	// `RESTART [[WITH] n]` on an identity column (alter.md §2.8).
	alterSetIdentity
	// alterDropIdentity drops the owned sequence and the synthesized default; the column stays
	// NOT NULL (alter.md §2.8).
	alterDropIdentity
	// alterDropExpression is `DROP EXPRESSION [IF EXISTS]` (spec/design/generated-columns.md §6.2):
	// turn a stored generated column into an ordinary column that keeps its values (55000 on a
	// non-generated column unless IF EXISTS, which rides IfExists).
	alterDropExpression
	// alterSetExpression is `SET EXPRESSION AS ( expr )` (generated-columns.md §6.3): the new
	// generation expression rides Expression.
	alterSetExpression
)

// explain is a parsed `EXPLAIN [ANALYZE] <statement>` (spec/design/explain.md). Inner is the wrapped
// statement (restricted to a query or DML by the parser — never DDL, transaction control, or a nested
// EXPLAIN). Analyze true ⇒ EXPLAIN ANALYZE: the inner statement is executed and its actual accrued
// cost + row count are reported; false ⇒ the plan is rendered without executing the inner statement.
type explain struct {
	Analyze bool
	Verbose bool
	Costs   bool
	Lane    bool
	Inner   *statement
}

// Begin is a BEGIN [TRANSACTION|WORK] [READ ONLY|READ WRITE] / START TRANSACTION [...] statement
// — open an explicit transaction block (spec/design/grammar.md §27). Writable is the *requested*
// access mode when ModeSet (true READ WRITE, false READ ONLY — a write inside → 25006). With
// ModeSet false the mode was unspecified and defaults to the handle's — READ WRITE normally,
// READ ONLY on a read-only handle (api.md §2.1). A nested BEGIN is 25001 (transactions.md §4.2).
type begin struct {
	Writable bool
	ModeSet  bool
}

// Commit is a COMMIT [TRANSACTION|WORK] / END [...] statement — publish the open block durably and
// return to autocommit; a COMMIT with no open block is a no-op success (transactions.md §4.2).
type commit struct{}

// Rollback is a ROLLBACK [TRANSACTION|WORK] statement — discard the open block's working set and
// return to autocommit; a ROLLBACK with no open block is a no-op success (transactions.md §4.2).
type rollback struct{}

// CreateTable is a CREATE TABLE statement.
type createTable struct {
	Name string
	// Temp is whether `TEMP` / `TEMPORARY` preceded `TABLE` — a session-local temporary table
	// (spec/design/temp-tables.md). A temp table makes ZERO writes to the database file (it lives
	// outside the serialized snapshot) and is dropped at session close. Its DDL is gated by
	// allowTempDDL rather than allowDDL (temp-tables.md §5).
	Temp bool
	// IfNotExists is whether `IF NOT EXISTS` followed `TABLE` (grammar.md §13): a name already taken in
	// the target database's relation namespace makes the statement a no-op success instead of 42P07.
	// The skip happens before any column or constraint work (PostgreSQL's order), so nothing in the
	// definition is validated or created — not even a serial column's owned sequence.
	IfNotExists bool
	Columns     []columnDef
	// TablePKs is the table-level `PRIMARY KEY (a, b, …)` constraints, each a list of
	// member column names in key order (spec/design/grammar.md §28). The parser collects
	// every one it sees; CREATE TABLE's execution resolves them (42703/42701) and rejects
	// more than one primary key across both forms (42P16) — spec/design/constraints.md §3.
	TablePKs [][]string
	// Checks is every `[CONSTRAINT name] CHECK ( expr )` of the statement — column-level
	// and table-level forms are semantically identical, so both collect here, in TEXTUAL
	// DEFINITION ORDER (it drives validation and naming — spec/design/constraints.md §4).
	// CREATE TABLE's execution validates each (0A000/42803/42P02/42703/42804) and names the
	// unnamed ones (42710 on a collision).
	Checks []checkDef
	// Uniques is every `[CONSTRAINT name] UNIQUE [(cols)]` of the statement — the
	// column-level form collects as a one-member list — in TEXTUAL DEFINITION ORDER (it
	// drives member resolution, the dedup/PK fold, and naming —
	// spec/design/constraints.md §5). Each survivor becomes a unique secondary index
	// (spec/design/indexes.md §8).
	Uniques []uniqueDef
	// ForeignKeys is every `FOREIGN KEY (cols) REFERENCES …` of the statement — the
	// column-level `REFERENCES` form collects as a one-member list — in TEXTUAL DEFINITION
	// ORDER (it drives resolution and naming — spec/design/constraints.md §6). CREATE TABLE's
	// execution resolves each (42703/42701/42P01/42830/42804), stores its actions, and names the
	// unnamed ones (42710).
	ForeignKeys []foreignKeyDef
	// Excludes is every table-level `[CONSTRAINT name] EXCLUDE [USING gist] (col WITH op [, …])`
	// of the statement, in TEXTUAL DEFINITION ORDER (spec/design/gist.md §7). Execution resolves
	// each element (42703/42701/42704/0A000), builds the backing multi-column GiST index, and
	// names the unnamed ones (42P07/42710).
	Excludes []excludeDef
	// DB is the optional database qualifier `db.table` written before the table name
	// (spec/design/attached-databases.md §3, Slice 1b): `main` (the persistent image), `temp` (the
	// session-local domain), or a host-attached database name — else 42P01. nil for a bare name (the
	// implicit scope: temp if Temp, else main). Creating INTO an attachment routes putTable at
	// execution into that attachment's working snapshot (attached-databases.md §6).
	DB *string
	// OnCommit is the trailing `ON COMMIT { PRESERVE ROWS | DELETE ROWS | DROP }` clause
	// (spec/design/temp-tables.md §5.1), nil when absent. Any clause — PRESERVE ROWS included — on a
	// table that is not temporary is 42P16 at execution (PostgreSQL's ONCOMMIT_NOOP distinction).
	OnCommit *onCommitAction
	// AsQuery is `CREATE TABLE … AS query` (spec/design/create-table-as.md): the table's columns come
	// from the query's output and its rows from running it. nil for the column-definition form; when
	// set, Columns and every constraint list are empty.
	AsQuery *createTableAs
}

// createTableAs is the `[( col [, …] )] AS query [WITH [NO] DATA]` part of a `CREATE TABLE … AS`
// (spec/design/create-table-as.md §1).
type createTableAs struct {
	// ColumnNames is the optional column-name list (nil when absent). It renames the query's output
	// columns left to right; a shorter list leaves the rest with their query names, a longer one is
	// 42601.
	ColumnNames []string
	// Query is the query (`subquery_expr`): a SELECT, VALUES, set operation, or nested WITH.
	Query queryExpr
	// WithData is false for `WITH NO DATA`: the table is created empty and the query is never run.
	WithData bool
}

// ExcludeDef is one parsed EXCLUDE constraint (spec/design/gist.md §7, grammar.md): the optional
// explicit CONSTRAINT name (empty = unnamed; it names the backing index), the optional USING method
// (empty or btree = the PostgreSQL default ordered B-tree, gist = GiST; anything else is 42704 at
// execution), the (column, operator) element list in declaration order, and the optional
// `WHERE (predicate)` of the partial form (gist.md §7.1). Each operand is a bare column name; the
// operator is the WITH operator's source text. Execution resolves the columns + operators
// (42703/42701/42704/42809/0A000), creates the backing index (a multi-column GiST index, or an
// ordered B-tree for USING btree — §7.2), and names the unnamed ones.
type excludeDef struct {
	Name  string
	Using string
	// Elements is (column name, operator source text) per element, in declaration order.
	Elements []excludeElementDef
	// Predicate is the partial form's WHERE (predicate) (gist.md §7.1): the inner expression and its
	// canonical text, stored like a partial index's predicate (indexes.md §9). Nil when absent.
	Predicate *indexPredicate
}

// ExcludeElementDef is one parsed (column WITH operator) element of an EXCLUDE constraint.
type excludeElementDef struct {
	Column string
	// Opclass is the element's written operator-class name ("" for none), PostgreSQL's
	// exclude_element index_elem opt_qualified_name — accepted only when it names the default opclass
	// the column already gets, as in CREATE INDEX (host-types.md §7.3).
	Opclass string
	Op      string
}

// RefAction is a referential action for `ON DELETE` / `ON UPDATE`
// (spec/design/constraints.md §6.6).
type refAction int

const (
	// RefNoAction is the default NO ACTION.
	refNoAction refAction = iota
	// RefRestrict is RESTRICT.
	refRestrict
	// RefCascade is CASCADE.
	refCascade
	// RefSetNull is SET NULL.
	refSetNull
	// RefSetDefault is SET DEFAULT.
	refSetDefault
)

// ForeignKeyDef is one parsed `FOREIGN KEY` / `REFERENCES` constraint (spec/design/grammar.md
// §43): the optional explicit CONSTRAINT name (empty = unnamed), the local (referencing)
// column names in list order, the referenced (parent) table name, the optional referenced
// column names (RefColumns nil = the parent's primary key), the match type (MatchFull: MATCH FULL
// vs the default MATCH SIMPLE), and the ON DELETE / ON UPDATE actions. Execution resolves it
// (42703/42701/42P01/42830/42804) and names the unnamed ones (42710) — spec/design/constraints.md
// §6.
type foreignKeyDef struct {
	Name       string
	Columns    []string
	RefDB      *string // optional database qualifier on the parent (attached-databases.md §4)
	RefTable   string
	RefColumns []string // nil = default to the parent's primary key
	MatchFull  bool
	OnDelete   refAction
	OnUpdate   refAction
}

// UniqueDef is one parsed UNIQUE constraint (spec/design/grammar.md §31): the optional
// explicit CONSTRAINT name (empty = unnamed; it names the backing index) and the member
// column names in list order. Execution resolves the members (42703/42701/0A000) and
// names the index (42P07/42710) — spec/design/constraints.md §5.
type uniqueDef struct {
	Name    string
	Columns []string
}

// CheckDef is one parsed CHECK constraint (spec/design/grammar.md §29): the optional
// explicit CONSTRAINT name (empty = unnamed), the expression, and the expression's
// persisted text — the source token sequence between the parentheses re-rendered per the
// closed table in spec/fileformat/format.md "Check-expression text".
type checkDef struct {
	Name string
	Expr exprNode
	Text string
}

// DefaultDef is a parsed DEFAULT <expr> column constraint (spec/design/constraints.md §2):
// the default expression and its persisted text (the source token sequence re-rendered per
// the closed table in spec/fileformat/format.md "Check-expression text", as a CHECK is).
// Execution classifies it: a bare *Literal is a constant (pre-evaluated at CREATE TABLE), any
// other expression is stored as text and evaluated per row at INSERT.
type defaultDef struct {
	Expr exprNode
	Text string
}

// DropTable is a DROP TABLE [IF EXISTS] <name> [, …] [CASCADE | RESTRICT] statement. Removes
// one or more tables — their definitions and all their rows — from the catalog. A comma list
// is dropped two-phase / all-or-nothing (validate every name, then remove); a repeated name is
// deduplicated (PG-faithful). A missing table without IF EXISTS is an error (42P01); with
// IF EXISTS it is a no-op success (PostgreSQL turns the missing-table error into a notice).
// IF EXISTS suppresses only the missing-table error — a name that resolves to a non-table
// relation (an index) is still the 42809 wrong-object-type error. The trailing keyword picks
// the FK-dependency mode: RESTRICT (default) refuses to drop a table another table's FK
// references (2BP01); CASCADE drops those dependent FK constraints with it. A FK between two
// tables both in the same statement never blocks. See spec/design/grammar.md §13.
type dropTable struct {
	Names    []string
	IfExists bool
	Cascade  bool
}

// IndexKeyElem is one key element of a CREATE INDEX key list (spec/design/indexes.md §1,
// grammar.md §30): either a bare column name, or an expression over the table's columns
// (`lower(email)`, `(a + b)`) carrying its canonical text (the Check-expression text form, for
// persistence and structural planner matching — indexes.md §6) alongside the parsed AST. Go has
// no sum types: Expr == nil discriminates a column key (read Column) from an expression key
// (read Expr + Text), mirroring the checkDef/defaultExprDef idiom.
type indexKeyElem struct {
	Column string
	Expr   *exprNode
	Text   string
	// Opclass is a CREATE INDEX key's written operator-class name ("" for none) — accepted only
	// when it names the default opclass the key already gets (host-types.md §7.3), never persisted.
	Opclass string
}

// isExpr reports whether this is an expression key (Expr != nil) rather than a bare column.
func (e indexKeyElem) isExpr() bool { return e.Expr != nil }

// CreateIndex is a CREATE [UNIQUE] INDEX [name] ON <table> ( key [, key]* ) statement —
// a secondary index (spec/design/indexes.md, grammar.md §30). Name == "" is the unnamed
// form; the executor derives PostgreSQL's auto-name. A key element is a bare column, a bare
// function call, or a parenthesized expression (`index_elem`); a column may repeat (PG allows
// it). Execution validates in PG's order: table 42P01, per element 42703/0A000 (a column key)
// or the expression-validity codes (42803/42P20/0A000/42P02/42P17/0A000, indexes.md §2), name
// collision 42P07. A Unique index additionally verifies the existing rows at build (23505) and
// enforces uniqueness thereafter (spec/design/indexes.md §8).
type createIndex struct {
	Name string
	// IfNotExists is `IF NOT EXISTS` (always with a Name — the grammar requires one): a name already
	// taken in the relation namespace turns the 42P07 into a no-op success. Checked where the bare
	// form checks the collision — after every definition check, before the build (indexes.md §1).
	IfNotExists bool
	Table       string
	Keys        []indexKeyElem
	Unique      bool
	// Using is the `USING <method>` access method as written, or "" for the default ordered
	// B-tree. Resolved at execution: ""/"btree" → B-tree, "gin" → GIN, else 42704 (gin.md §3).
	Using string
	// DB is the optional database qualifier on the target table `CREATE INDEX … ON db.table (…)`
	// (spec/design/attached-databases.md §3, Slice 1b): the index is built ON a table in that
	// database (`main` / `temp` / a host attachment), and its store is registered into the owning
	// snapshot. nil for a bare (implicit-scope) table name.
	DB *string
	// Predicate is the optional `WHERE predicate` making the index PARTIAL (spec/design/indexes.md
	// §9): only rows whose predicate is TRUE are indexed. nil for an ordinary (full) index. It
	// carries the predicate's canonical text + parsed AST the executor re-resolves against the
	// table's columns, as a CHECK / expression key does.
	Predicate *indexPredicate
	// KeyOrders is each key element's written ASC/DESC + NULLS FIRST|LAST options
	// (spec/design/indexes.md §11), parallel to Keys. GIN/GiST reject any written option (0A000), so
	// the parser keeps what was WRITTEN, not just the effective order.
	KeyOrders []indexKeyOrderSpec
}

// indexKeyOrderSpec is the ordering options written after one CREATE INDEX key element
// (indexes.md §11): Desc is nil when omitted, else &false (ASC) / &true (DESC); NullsFirst likewise
// for NULLS FIRST / NULLS LAST. The effective order defaults by direction (PostgreSQL: DESC ⇒ NULLS
// FIRST).
type indexKeyOrderSpec struct {
	Desc       *bool
	NullsFirst *bool
}

// effective is the effective key order: direction as written (default ASC), NULL placement as
// written or the direction's default.
func (s indexKeyOrderSpec) effective() keyOrder {
	desc := s.Desc != nil && *s.Desc
	nf := desc
	if s.NullsFirst != nil {
		nf = *s.NullsFirst
	}
	return keyOrder{Desc: desc, NullsFirst: nf}
}

// indexPredicate is a partial-index predicate (spec/design/indexes.md §9): its persisted canonical
// text + parsed (unresolved) AST — re-resolved against the table per statement, like a CHECK.
type indexPredicate struct {
	Text string
	Expr exprNode
}

// DropIndex is a DROP INDEX [IF EXISTS] [db.]<name> [, …] [CASCADE | RESTRICT] statement — remove the
// named secondary indexes, all or none (spec/design/indexes.md §2, grammar.md §30). IfExists skips a
// missing name and nothing else; the dependency mode changes nothing, so it is not kept. A name's DB is the database (`main`, `temp`, or a host attachment —
// attached-databases.md §3); nil, the name resolves in the session's temporary domain, then `main`.
// Missing → 42704; a table's name → 42809; an unknown database → 42P01.
type dropIndex struct {
	Names    []qualifiedName
	IfExists bool
}

// reindexKind is the object kind a REINDEX names (spec/design/indexes.md §10). SCHEMA is refused
// 0A000 by the parser (jed has no schemas), so it has no value.
type reindexKind int

const (
	reindexIndex reindexKind = iota
	reindexTable
	reindexDatabase
	reindexSystem
)

// reindexStmt is `REINDEX [(option, …)] {INDEX | TABLE} [CONCURRENTLY] [db.]name` or
// `REINDEX [(option, …)] {DATABASE | SYSTEM} [CONCURRENTLY] [name]` — rebuild secondary indexes in
// place from their stored definitions (spec/design/indexes.md §10). DB is the optional qualifier of
// an INDEX/TABLE target; Name is "" (HasName false) only for a DATABASE/SYSTEM without a name.
// Concurrently merges the positional keyword and the option; Verbose is accepted and has no
// observable effect (jed has no notice channel).
type reindexStmt struct {
	Kind         reindexKind
	DB           *string
	Name         string
	HasName      bool
	Concurrently bool
	Verbose      bool
}

// CreateType is a CREATE TYPE <name> AS ( field type [NOT NULL] [, …] ) statement — a
// user-defined composite (row) type (spec/design/composite.md, grammar.md). Execution resolves
// each field's type (a built-in scalar or a previously-defined composite — 42704 if unknown),
// rejects a duplicate type name (42710), and registers it in the catalog. Named composites only
// this slice; anonymous record is not supported.
type createType struct {
	Name   string
	Fields []typeFieldDef
	// IsEnum marks `CREATE TYPE name AS ENUM ('label', …)` (spec/design/enum.md §1); EnumLabels are
	// its labels in declaration order (possibly none). Fields is empty then.
	IsEnum     bool
	EnumLabels []string
}

// alterType is `ALTER TYPE name ADD VALUE [IF NOT EXISTS] 'label' [BEFORE | AFTER 'neighbor']`
// (spec/design/enum.md §1.1). Every other ALTER TYPE form is 0A000 at parse.
type alterType struct {
	Name        string
	Label       string
	IfNotExists bool
	// HasPosition marks a BEFORE/AFTER clause: Before selects BEFORE (else AFTER) and Neighbor is the
	// named label. Without it the label is appended.
	HasPosition bool
	Before      bool
	Neighbor    string
}

// TypeFieldDef is one field of a CREATE TYPE definition: its name, its type as written (a built-in
// scalar alias or a composite type name), an optional numeric(p,s) modifier, and an explicit
// NOT NULL. Resolved at execution (mirrors ColumnDef).
type typeFieldDef struct {
	Name     string
	TypeName string
	TypeMod  *typeMod
	NotNull  bool
}

// DropType is a DROP TYPE [IF EXISTS] <name> [RESTRICT] statement — remove a composite type
// (spec/design/composite.md §7). RESTRICT (the default and only behavior this slice) fails with
// 2BP01 if a table column or another composite type still references it; CASCADE is 0A000. A
// missing type without IF EXISTS is 42704.
type dropType struct {
	Name     string
	IfExists bool
	// Cascade also drops the views that depend on the type (views.md §6.1).
	Cascade bool
}

// createDomain is `CREATE DOMAIN name [AS] base [COLLATE] [DEFAULT expr] [[CONSTRAINT n] NOT NULL |
// NULL | CHECK (expr)]…` (spec/design/domain.md §1). The parser rejects the purely syntactic
// conflicts; everything else is validated at execution.
type createDomain struct {
	Name string
	// TypeName is the base type as a column definition carries it (`i32`, `posint`, `posint[]`).
	TypeName  string
	TypePos   srcPos
	TypeMod   *typeMod
	Collation string
	HasColl   bool
	Default   *defaultDef
	// NotNull marks NOT NULL; NotNullName is its CONSTRAINT name ("" for none).
	NotNull     bool
	NotNullName string
	// Checks are the CHECKs in declaration order.
	Checks []checkDef
}

// alterDomainKind says which ALTER DOMAIN action an alterDomain is (spec/design/domain.md §5).
type alterDomainKind int

const (
	adSetDefault alterDomainKind = iota
	adDropDefault
	adSetNotNull
	adDropNotNull
	adAddNotNull
	adAddCheck
	adDropConstraint
	adValidateConstraint
	adRenameConstraint
	adRenameTo
)

// alterDomain is `ALTER DOMAIN name action` (spec/design/domain.md §5).
type alterDomain struct {
	Name     string
	Kind     alterDomainKind
	Default  *defaultDef // adSetDefault
	Check    checkDef    // adAddCheck (Check.Name is the CONSTRAINT name, "" for none)
	ConName  string      // adAddNotNull's CONSTRAINT name, adDropConstraint / adValidateConstraint / adRenameConstraint's name
	NewName  string      // adRenameConstraint / adRenameTo
	NotValid bool
	IfExists bool
}

// dropDomain is `DROP DOMAIN [IF EXISTS] name [, …] [CASCADE | RESTRICT]` (spec/design/domain.md §6).
type dropDomain struct {
	Names    []string
	IfExists bool
	Cascade  bool
}

// SeqOptions is the parsed, order-free sequence-option set shared by CREATE SEQUENCE and an
// IDENTITY column's optional `( seq_options )` (spec/design/sequences.md §13). Each is captured as
// a parsed override, with a nil pointer meaning "use the default" (resolved at execution against
// the INCREMENT sign); execution validates the set (22023).
type seqOptions struct {
	// DataType is the `AS <type>` value type as written (the raw type name, e.g. "smallint" /
	// "int4"), resolved to a SeqDataType at execution (spec/design/sequences.md §14); "" = the
	// bigint default. A non-integer type is 22023. Inside an IDENTITY column's options a set
	// DataType is 42601 (the column type fixes it).
	DataType  string
	Increment *int64
	// MinValue is the MINVALUE override: a SeqBound whose NoValue distinguishes
	// MINVALUE v (Value=v) from NO MINVALUE (NoValue) from unset (nil) — the
	// Rust Option<Option<i64>>. nil = unset (use the default).
	MinValue *seqBound
	MaxValue *seqBound
	Start    *int64
	Cache    *int64
	Cycle    *bool
	// SequenceName is `SEQUENCE NAME name` — valid only inside an identity column's `( … )`
	// options, where it names the owned sequence instead of the auto-chosen
	// `<table>_<column>_seq` (sequences.md §13.1); "" = unset. Anywhere else (CREATE / ALTER
	// SEQUENCE) it is 42601, as in PostgreSQL.
	SequenceName string
}

// CreateSequence is a CREATE SEQUENCE [IF NOT EXISTS] <name> [options] statement — a named,
// persisted i64 generator (spec/design/sequences.md). Execution validates the option set (22023),
// rejects a relation-namespace collision (42P07 unless IfNotExists), and registers the sequence.
type createSequence struct {
	Name        string
	IfNotExists bool
	Options     seqOptions
}

// IdentitySpec is a column's `GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY [( seq_options )]`
// constraint (spec/design/sequences.md §13). Always distinguishes ALWAYS (true) from BY DEFAULT
// (false); Options tunes the auto-created owned sequence (defaults to the standard ascending i64).
type identitySpec struct {
	Always  bool
	Options seqOptions
}

// SeqBound is a MINVALUE/MAXVALUE override (spec/design/sequences.md): NoValue true selects
// the type default (NO MINVALUE / NO MAXVALUE); otherwise Value is the explicit bound. A nil
// *SeqBound on CreateSequence means the option was unset (also the default).
type seqBound struct {
	NoValue bool
	Value   int64
}

// DropSequence is a DROP SEQUENCE [IF EXISTS] <name> [, …] [RESTRICT] statement — remove one or
// more sequences (spec/design/sequences.md §1). A missing sequence without IF EXISTS is 42P01;
// CASCADE is 0A000 (RESTRICT is the default and only mode this slice).
type dropSequence struct {
	Names    []string
	IfExists bool
	// Cascade also drops the views that depend on a dropped sequence (views.md §6.1).
	Cascade bool
}

// createView is `CREATE VIEW [IF NOT EXISTS] [db.]name [(col, …)] AS subquery_expr`
// (spec/design/views.md §1, grammar.md §54). Body is the canonical token text of the body
// (format.md *Check-expression text*) — the definition before `*` freezing; the executor parses it
// again on its own, so every token position the planner trace records is relative to the stored
// text.
type createView struct {
	Name        string
	DB          *string
	OrReplace   bool
	IfNotExists bool
	Columns     []string // nil = no column list
	Body        string
	// BodyPositions is the character positions (spec/design/error-fields.md §10) of the body's tokens
	// in the statement text, index-aligned with lex(Body) (its TokEof gets the position just past the
	// body), so validating the body reports positions into the text the host wrote. Nil when the
	// statement was itself stored text.
	BodyPositions []int32
	// CheckOption is a trailing `WITH [CASCADED | LOCAL] CHECK OPTION` (views.md §15.6); bare `WITH
	// CHECK OPTION` is checkOptionCascaded.
	CheckOption checkOption
	// Temporary is `CREATE TEMP | TEMPORARY VIEW` (views.md §10, temp-tables.md §14).
	Temporary bool
	// Options are the `WITH ( name [= value], … )` view options after the name (views.md §16),
	// unvalidated.
	Options []viewOption
	// Materialized is `CREATE MATERIALIZED VIEW` (spec/design/materialized-views.md §2).
	Materialized bool
	// WithData is a materialized view's trailing `WITH [NO] DATA` (true for `WITH DATA` or none).
	WithData bool
}

// refreshMatView is `REFRESH MATERIALIZED VIEW [CONCURRENTLY] [db.]name [WITH [NO] DATA]`
// (spec/design/materialized-views.md §3.2).
type refreshMatView struct {
	Name         string
	DB           *string
	Concurrently bool
	WithData     bool
}

// viewOption is one `name [= value]` entry of a view option list (spec/design/views.md §16). The name
// is folded as an identifier; the value keeps its spelling (a word, a string, or a number), HasValue
// false when absent. The executor validates both (22023).
type viewOption struct {
	Name     string
	Value    string
	HasValue bool
}

// viewEditKind is one non-rename ALTER VIEW action (spec/design/views.md §16).
type viewEditKind uint8

const (
	// viewEditSetDefault is `ALTER [COLUMN] c SET DEFAULT expr`.
	viewEditSetDefault viewEditKind = iota
	// viewEditDropDefault is `ALTER [COLUMN] c DROP DEFAULT`.
	viewEditDropDefault
	// viewEditSetOptions is `SET ( name [= value], … )`.
	viewEditSetOptions
	// viewEditResetOptions is `RESET ( name, … )`.
	viewEditResetOptions
)

// viewEdit is one non-rename ALTER VIEW action (spec/design/views.md §16).
type viewEdit struct {
	Kind    viewEditKind
	Column  string
	Default defaultDef
	Options []viewOption
	Names   []string
}

// checkOption is a view's check option (spec/design/views.md §15.6). The values are the persisted
// `check_option` byte (format.md *View entry*).
type checkOption uint8

const (
	checkOptionNone     checkOption = 0
	checkOptionLocal    checkOption = 1
	checkOptionCascaded checkOption = 2
)

// alterView is `ALTER VIEW [IF EXISTS] [db.]name RENAME …` (spec/design/views.md §7.1): exactly one of
// RenameTo / RenameColumn is set. `ALTER TABLE v RENAME …` on a view executes the same rename.
type alterView struct {
	Name         string
	DB           *string
	IfExists     bool
	RenameTo     string
	RenameColumn *renamePair
	// Edits is a comma list of the non-rename actions (views.md §16), applied in order; when set,
	// RenameTo and RenameColumn are unset.
	Edits []viewEdit
	// Materialized is `ALTER MATERIALIZED VIEW` (spec/design/materialized-views.md §9).
	Materialized bool
}

// dropView is `DROP VIEW [IF EXISTS] name [, …] [CASCADE | RESTRICT]` (spec/design/views.md §1). Each
// name may carry a database qualifier. Cascade also drops every view that depends on a dropped one,
// transitively, where RESTRICT raises 2BP01 (§6).
type dropView struct {
	Names    []qualifiedName
	IfExists bool
	Cascade  bool
	// Materialized is `DROP MATERIALIZED VIEW` (spec/design/materialized-views.md §9).
	Materialized bool
}

// qualifiedName is an optionally database-qualified relation name.
type qualifiedName struct {
	DB   *string
	Name string
}

// tokPos is a token index into the statement's token stream (spec/design/views.md §5/§7): where a
// stored view body's `*` freezing and rename rewrites edit it. 0 means "no position" — a body never
// starts with a FROM item, a star, or an alias, so 0 is never a meaningful position. Positions are
// invisible to structural AST equality (exprEqual skips every tokPos field), so two references that
// differ only in position compare equal.
type tokPos int

// srcPos is a 1-based **character** position in the statement text the host passed
// (spec/design/error-fields.md §10), recorded on the AST nodes that name things so a resolution error
// can carry Position. 0 is "no position" — a parse of stored text, or a node jed synthesized. Like a
// tokPos it is invisible to structural AST equality (astEqual skips it): `a + b` written twice still
// matches.
type srcPos int32

// nestDepth is the parser's nesting depth (maxExprDepth) at a FROM item, which a view reference adds
// its body's depth to (spec/design/views.md §4.1). Like a tokPos it is invisible to structural AST
// equality: the same reference written at two depths compares equal.
type nestDepth int

// AlterSequence is an ALTER SEQUENCE [IF EXISTS] <name> <action> statement (spec/design/sequences.md
// §4/§15). A missing sequence without IfExists is 42P01. RenameTo != "" selects the RENAME TO form;
// otherwise the option form (Options + Restart) applies. The two are mutually exclusive (the parser
// requires ≥ 1 option/RESTART for the option form — a bare ALTER SEQUENCE s is 42601).
type alterSequence struct {
	Name     string
	IfExists bool
	// RenameTo is the new name for the RENAME TO form, or "" for the option form.
	RenameTo string
	// Options + Restart describe the option form. Restart mirrors Rust's Option<Option<i64>>:
	// nil = no RESTART; non-nil with ToStart = bare RESTART (reset to the stored START); non-nil
	// with a Value = RESTART WITH Value.
	Options seqOptions
	Restart *seqRestart
}

// SeqRestart is a parsed RESTART pseudo-option on ALTER SEQUENCE (spec/design/sequences.md §15):
// ToStart true is a bare RESTART (reset to the stored START); otherwise Value is the RESTART WITH n.
type seqRestart struct {
	ToStart bool
	Value   int64
}

// ColumnDef is a column definition in a CREATE TABLE.
type columnDef struct {
	Name string
	// TypeName as written (canonical or alias); resolved during analysis.
	TypeName string
	// TypePos is the type name's character position — an unknown type's 42704
	// (spec/design/error-fields.md §10.2); invisible to equality.
	TypePos srcPos
	// TypeMod is an optional parenthesized type modifier, numeric(p[,s]) — the first
	// parameterized type. Meaningful only for decimal; validated at resolve (grammar.md §14).
	TypeMod    *typeMod
	PrimaryKey bool
	// NotNull is an explicit NOT NULL column constraint. A PRIMARY KEY column is implicitly
	// NOT NULL regardless of this flag; the executor ORs the two (spec/design/constraints.md).
	NotNull bool
	// Default is an optional DEFAULT <expr> — the value for this column when a row omits it (or
	// uses the DEFAULT keyword). A constant literal is pre-evaluated at CREATE TABLE; any other
	// expression is evaluated per row at INSERT (spec/design/constraints.md §2). nil = no default.
	Default *defaultDef
	// Identity is an optional `GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY [( opts )]` constraint
	// (spec/design/sequences.md §13). Desugars like serial (an owned sequence + a nextval default +
	// NOT NULL) plus the persisted ALWAYS/BY DEFAULT distinction. nil = a non-identity column.
	Identity *identitySpec
	// Generated is an optional `GENERATED ALWAYS AS ( expr ) [STORED | VIRTUAL]` clause
	// (spec/design/generated-columns.md §1): a stored generated column. The kind gate (only STORED
	// is implemented) and the expression's admission run at execution. nil = not generated.
	Generated *generatedDef
	// Collation is an optional `COLLATE "name"` column modifier (spec/design/collation.md §1) — a
	// quoted, case-sensitive collation name. Text-only (else 42804); the name must be loaded or "C"
	// (else 42704). "" = no clause ⇒ inherit the per-database default. Frozen into the column at
	// CREATE TABLE.
	Collation string
}

// generatedDef is a column's `GENERATED ALWAYS AS ( expr ) …` clause
// (spec/design/generated-columns.md §1): the parsed expression, its re-rendered token text (the
// persisted form, as a CHECK persists), and its kind — STORED, or VIRTUAL (written, or neither
// keyword: PostgreSQL 18's default).
type generatedDef struct {
	Expr exprNode
	Text string
	Kind generatedKind
}

// generatedKind is the storage keyword after a generation expression
// (spec/design/generated-columns.md §1).
type generatedKind int

const (
	generatedStored generatedKind = iota
	// generatedVirtual is `VIRTUAL`, or neither keyword (PostgreSQL 18's default —
	// generated-columns.md §1).
	generatedVirtual
)

// A typeModArg is an integer unless Identifier is set. The lexer rejects empty names.
type typeModArg struct {
	Integer    int64
	Identifier string
}

// typeMod holds a type's written arguments in SQL order (grammar.md §6).
// The type reader checks their number and meaning at resolution.
type typeMod struct {
	Args []typeModArg
	// IntervalFields is the interval field qualifier's code (1..=13), or 0 for none.
	// For a qualifier, Args holds only the optional SECOND(p) precision.
	IntervalFields uint8
	// HostTypmod is a host type's typmod already read (host-types.md §2.5): the modifier a resolved
	// type spells back as (typeTarget, a domain's base) when typmod_in cannot be run backwards. Never
	// set by the parser.
	HostTypmod *int32
}

// integerTypeMod builds a list for an implicit length or a resolved type.
func integerTypeMod(ns ...int64) *typeMod {
	args := make([]typeModArg, len(ns))
	for i, n := range ns {
		args[i].Integer = n
	}
	return &typeMod{Args: args}
}

// Insert is an INSERT ... [(col, ..)] whose rows come from DEFAULT VALUES, a VALUES list (each
// value a literal or the DEFAULT keyword), or a query — a SELECT, set operation, or WITH-prefixed
// query (INSERT ... SELECT — grammar.md §24).
// An INSERT is two-phase / all-or-nothing — every row is validated before any is stored
// (spec/design/grammar.md §12).
type insert struct {
	Table string
	// TablePos is the target name's character position — the database qualifier's for `db.t`
	// (spec/design/error-fields.md §10.2).
	TablePos srcPos
	// DB is the optional database qualifier on the target (`INSERT INTO reports.t …`), like
	// tableRef.DB (spec/design/attached-databases.md §3). Nil = implicit scope.
	DB *string
	// Alias is the optional `AS alias` on the target (`INSERT INTO t AS a …` — spec/design/upsert.md
	// §5, grammar.md §32). When set it REPLACES the table's name as the target's reference name in
	// the ON CONFLICT DO UPDATE scope and in RETURNING; the bare table name is then no longer a
	// visible qualifier (42P01). Nil = the target is referred to by its own name.
	Alias *string
	// Columns is the optional explicit column list (`INSERT INTO t (a, c) VALUES ...` /
	// `... SELECT ...`); nil is the positional form (every column, in declaration order). Names
	// resolve at execution time (unknown → 42703, duplicate → 42701); an unlisted column takes
	// its default else NULL.
	Columns []string
	// ColumnPos is each Columns name's character position (spec/design/error-fields.md §10.2),
	// index-aligned; nil when there is no list or no positions were recorded.
	ColumnPos []srcPos
	// Overriding is the optional `OVERRIDING { SYSTEM | USER } VALUE` clause
	// (spec/design/sequences.md §13), governing IDENTITY columns. nil is the default (no override).
	Overriding *overridingKind
	// EXACTLY ONE of Rows / Query is set (the parser guarantees it). Rows is the VALUES source:
	// each inner slice is one row's values in the order of Columns (or column order when Columns
	// is nil); non-empty when set, nil when Query is set. DEFAULT VALUES is one empty row plus an
	// empty non-nil Columns slice. Query is the query source (a SELECT, set operation, or
	// WITH-prefixed query): nil when Rows is set.
	Rows  [][]insertValue
	Query *queryExpr
	// OnConflict is the optional ON CONFLICT clause (UPSERT — spec/design/upsert.md), between the
	// source and RETURNING. Nil = no clause (a conflict traps 23505 as usual).
	OnConflict *onConflict
	// Returning is the optional terminal RETURNING clause (spec/design/grammar.md §32):
	// project each stored row, turning the statement into a query result. Nil = no clause.
	Returning *returningClause
}

// OnConflict is the `ON CONFLICT [target] action` clause (spec/design/upsert.md §1).
type onConflict struct {
	// Target is the optional conflict target (the arbiter). Nil is legal only with DoNothing
	// (any uniqueness conflict is then skipped); DoUpdate with a nil target is 42601.
	Target *conflictTarget
	// IndexPredicate is the optional `WHERE index_predicate` after a `( col, … )` target
	// (upsert.md §2): it lets a PARTIAL unique index whose predicate it implies be inferred as the
	// arbiter.
	IndexPredicate *exprNode
	// DoUpdate true = DO UPDATE (Assignments + Filter apply); false = DO NOTHING.
	DoUpdate    bool
	Assignments []assignment // DO UPDATE SET … (empty for DO NOTHING)
	Filter      *exprNode    // optional DO UPDATE WHERE … (nil otherwise)
}

// ConflictTarget is the arbiter constraint named by an ON CONFLICT target (spec/design/upsert.md
// §2). EXACTLY ONE of Columns / Constraint is meaningful (IsConstraint selects which).
type conflictTarget struct {
	// Columns is the `( col [, ...] )` inference list — matched as a SET against a unique index /
	// the primary key (order-independent; no match → 42P10), each element optionally decorated
	// (upsert.md §2). Valid when !IsConstraint.
	Columns []conflictColumn
	// IsConstraint marks `ON CONSTRAINT name`; Constraint is a unique-index name or the
	// synthesized <table>_pkey (miss → 42704).
	IsConstraint bool
	Constraint   string
}

// conflictColumn is one element of an `ON CONFLICT ( … )` inference list (spec/design/upsert.md
// §2): a column or an expression (spelled like a CREATE INDEX key) and PostgreSQL's optional
// decorations. Ordering / Nulls record a written ASC/DESC / NULLS FIRST|LAST, parsed only so
// resolution can reject them (42P10) in element order.
type conflictColumn struct {
	// Name is the column, for a column element (empty for an expression element).
	Name string
	// Expr is the expression, for an expression element (`lower(email)`, `(a + b)`); a
	// parenthesized bare column (`(a)`) is a column element. Nil for a column element.
	Expr *exprNode
	// Collation is a `COLLATE "name"` (nil = none) — the collation the column's key must use.
	Collation *string
	// Opclass is a bare B-tree operator-class name (nil = none) the column's key must use.
	Opclass  *string
	Ordering bool
	Nulls    bool
}

// Overriding is the INSERT `OVERRIDING { SYSTEM | USER } VALUE` clause (spec/design/sequences.md
// §13): OverridingSystem lets an explicit value land in a GENERATED ALWAYS identity column;
// OverridingUser discards a supplied value for any identity column and uses its sequence instead.
type overridingKind int

const (
	overridingSystem overridingKind = iota
	overridingUser
)

// InsertValue is one value slot in an INSERT VALUES row: a literal, a bind parameter ($N,
// bound at execute — spec/design/api.md §5), or the DEFAULT keyword (IsDefault) — which
// substitutes the target column's declared default (or NULL if it has none). The DEFAULT
// keyword is not reserved (spec/design/grammar.md §3). constraints.md §2.
type insertValue struct {
	IsDefault bool
	IsParam   bool    // a $N bind parameter; Param holds the 1-based index
	Param     uint64  // valid when IsParam
	Lit       literal // valid when !IsDefault && !IsParam && !IsRow
	// LitPos is the literal's character position (spec/design/error-fields.md §10.2); invisible to
	// equality.
	LitPos srcPos
	// IsRow marks a ROW(...) composite constructor (spec/design/composite.md §1); Row holds the
	// field slots, in order (each itself a literal, a $N, or a nested ROW). A composite-typed column
	// takes a ROW(...) value in INSERT VALUES.
	IsRow bool
	Row   []insertValue // valid when IsRow
	// IsArray marks an ARRAY[...] constructor (spec/design/array.md §1); Array holds the element
	// slots, in order (each a literal or a $N). An array-typed column takes an ARRAY[...] value.
	IsArray bool
	Array   []insertValue // valid when IsArray
	// IsExpr marks any other top-level slot: a general expression (`1 + 1`, `now()`, `CASE …`, a
	// scalar subquery — spec/design/grammar.md §16). Resolved against a column-less scope with the
	// target column's type as the literal hint, then evaluated once per row. Only a top-level slot
	// is a general expression; ROW(...)/ARRAY[...] fields keep the literal forms above, and a
	// constructor holding any other field parses whole as an expression instead.
	IsExpr bool
	Expr   *exprNode // valid when IsExpr
}

// Update is `UPDATE <table> [[AS] alias] SET <col> = <expr> [, ...] [WHERE <expr>]`; with a FROM
// list the statement is a mergeStmt instead (grammar.md §64). Each
// assignment's right-hand side is evaluated against the pre-update row (so
// `SET a = b, b = a` swaps). Assigning a PRIMARY KEY column re-keys the row — the storage
// key is recomputed and the row moves (see the executor). The WHERE expression must
// resolve to boolean.
type update struct {
	Table string
	// TablePos is the target name's character position — the database qualifier's for `db.t`
	// (spec/design/error-fields.md §10.2).
	TablePos srcPos
	// DB is the optional database qualifier on the target (`UPDATE reports.t SET …`), like
	// tableRef.DB (spec/design/attached-databases.md §3). Nil = implicit scope.
	DB *string
	// Alias is the optional target alias (`AS` optional — grammar.md §64); it replaces the table's
	// name as the qualifier in every clause.
	Alias       *string
	Assignments []assignment
	Filter      *exprNode
	// Returning is the optional terminal RETURNING clause (spec/design/grammar.md §32):
	// project each matched row's NEW (post-assignment) values. Nil = no clause.
	Returning *returningClause
	// fkTarget is set only on a generated referential action (constraints.md §6.6): the target rows
	// are gathered by key instead of selected by Filter (which is then nil), and an ON UPDATE
	// CASCADE takes each row's new FK values from its map.
	fkTarget *fkKeyedTarget
}

// Assignment is one `SET <Column> = <Value>` clause; Value is a general expression.
type assignment struct {
	Column string
	// Pos is the target name's character position (spec/design/error-fields.md §10.2).
	Pos srcPos
	// Field is the field of Column a dotted target names first (`SET col.f = …`), which is not
	// supported; empty for a plain one.
	Field string
	// IsDefault marks the `SET column = DEFAULT` form (standalone UPDATE and ON CONFLICT DO
	// UPDATE). Value is a parser placeholder in that case and is never resolved.
	IsDefault bool
	Value     exprNode
}

// Delete is `DELETE FROM <table> [[AS] alias] [WHERE <expr>]`; with a USING list the statement is a
// mergeStmt instead (grammar.md §64). No WHERE deletes every row; the WHERE expression must resolve
// to boolean.
type deleteStmt struct {
	Table string
	// TablePos is the target name's character position — the database qualifier's for `db.t`
	// (spec/design/error-fields.md §10.2).
	TablePos srcPos
	// DB is the optional database qualifier on the target (`DELETE FROM reports.t …`), like
	// tableRef.DB (spec/design/attached-databases.md §3). Nil = implicit scope.
	DB *string
	// Alias is the optional target alias (update.Alias).
	Alias  *string
	Filter *exprNode
	// Returning is the optional terminal RETURNING clause (spec/design/grammar.md §32):
	// project each deleted row's OLD values. Nil = no clause.
	Returning *returningClause
	// fkTarget is set only on a generated referential action (constraints.md §6.6): the target rows
	// are gathered by key instead of selected by Filter (which is then nil).
	fkTarget *fkKeyedTarget
}

// mergeStmt is `MERGE INTO target [[AS] alias] USING source ON condition when_clause+ [RETURNING …]`
// (spec/design/merge.md). The source is carried as the query `SELECT * FROM source_ref` it is
// evaluated as (§3), so CTE references, privileges, and planning see an ordinary query.
//
// It is also a joined `UPDATE … FROM` / `DELETE … USING` (grammar.md §64): the MERGE of its FROM list
// ON its WHERE (TRUE without one) with one unconditional WHEN MATCHED clause. Origin tells them apart.
type mergeStmt struct {
	Origin mergeOrigin
	Table  string
	// TablePos is the target name's character position (spec/design/error-fields.md §10.2).
	TablePos srcPos
	// DB is the optional database qualifier on the target, like update.DB.
	DB *string
	// Alias is the optional target alias (`AS` optional — merge.md §1); it replaces the table's name
	// as the target's qualifier.
	Alias *string
	// Source is `SELECT * FROM source_ref` (merge.md §3).
	Source queryExpr
	// SourceLabel is the source relation's label: its alias, else its table / view / CTE / function
	// name. Nil for an unaliased derived table, whose columns are reachable only bare (merge.md §2).
	SourceLabel *string
	// On is the join condition.
	On exprNode
	// Clauses are the WHEN clauses in written order (at least one).
	Clauses []mergeClause
	// Returning is the optional terminal RETURNING clause (merge.md §7).
	Returning *returningClause
}

// mergeOrigin is the statement a mergeStmt was written as.
type mergeOrigin uint8

const (
	mergeOriginMerge mergeOrigin = iota
	// mergeOriginUpdate is `UPDATE … FROM`, mergeOriginDelete `DELETE … USING`. In both, a target row
	// matched by several source rows is changed once, by the first matched pair; RETURNING `*` lists
	// the target first; every label of the source list must differ from the target's; and EXPLAIN's
	// root is `Update <table>` / `Delete <table>` (grammar.md §64).
	mergeOriginUpdate
	mergeOriginDelete
)

// tag is the statement's command name.
func (o mergeOrigin) tag() string {
	switch o {
	case mergeOriginUpdate:
		return "UPDATE"
	case mergeOriginDelete:
		return "DELETE"
	default:
		return "MERGE"
	}
}

// mergeMatch says which joined rows a WHEN clause applies to (merge.md §4).
type mergeMatch int

const (
	// mergeMatched is `WHEN MATCHED` — a target row the join condition pairs with a source row.
	mergeMatched mergeMatch = iota
	// mergeNotMatchedByTarget is `WHEN NOT MATCHED [BY TARGET]` — a source row no target row matched.
	mergeNotMatchedByTarget
	// mergeNotMatchedBySource is `WHEN NOT MATCHED BY SOURCE` — a target row no source row matched.
	mergeNotMatchedBySource
)

// mergeActionKind is a WHEN clause's action (merge.md §4).
type mergeActionKind int

const (
	mergeDoNothing mergeActionKind = iota
	mergeUpdate
	mergeDelete
	mergeInsert
)

// mergeClause is one `WHEN [NOT] MATCHED [BY …] [AND condition] THEN action` clause.
type mergeClause struct {
	Kind      mergeMatch
	Condition *exprNode
	Action    mergeActionKind
	// Assignments is an UPDATE action's `SET col = expr | DEFAULT, …`.
	Assignments []assignment
	// Columns / ColumnPos / Overriding / Values are an INSERT action's parts, as for insert: a nil
	// Columns is the positional form; `DEFAULT VALUES` is an empty non-nil Columns and no Values.
	Columns    []string
	ColumnPos  []srcPos
	Overriding *overridingKind
	Values     []mergeValue
}

// mergeValue is one `INSERT VALUES` slot of a MERGE action: `DEFAULT` or an expression over the
// source row.
type mergeValue struct {
	IsDefault bool
	Expr      exprNode // valid when !IsDefault
}

// returningClause is a DML RETURNING clause. OldAlias / NewAlias are the optional PostgreSQL-18
// `WITH (OLD AS o, NEW AS n)` row-version aliases; aliasing a version hides its standard qualifier
// (spec/design/grammar.md §32).
type returningClause struct {
	OldAlias *string
	NewAlias *string
	Items    selectItems
}

// TableRef is a table reference in a FROM clause: a table name with an optional alias
// (`orders o` or `orders AS o`). The alias, or the table name when there is none, is the
// relation's LABEL — it qualifies columns (o.col) and must be distinct within one query (a
// self-join needs aliases; a duplicate label is 42712). See spec/design/grammar.md §15.
//
// When IsFunc is true the reference is instead a set-returning FUNCTION call used as a row
// source (generate_series(1, 5)): Name is the function name and Args its argument expressions
// (the label is then the alias, or the function name when there is none — grammar.md §35).
// TableRef is one FROM relation: a base table NAME, a set-returning function CALL (IsFunc, Args —
// generate_series, grammar.md §35), or a DERIVED TABLE (Subquery non-nil — a parenthesized subquery
// `FROM (SELECT …) [AS] t`, grammar.md §42). A derived table is mechanically an anonymous,
// always-inlined single-reference CTE: the planner reuses the CTE synthetic-relation seam. Its alias
// is OPTIONAL (PG 18); when present it is the label and ColumnAliases is the optional column-rename
// list, when absent Name/Alias are empty and the relation has no qualifier. On a fixed-shape table
// function, ColumnAliases renames synthetic output columns left-to-right (grammar.md §35).
// Values carries a VALUES-body derived table — FROM (VALUES (e11,…),(e21,…)) AS v(c1,…)
// (spec/design/grammar.md §42): a parenthesized VALUES list used as a relation, a computed
// relation of literal rows. It is the FROM-position alternative body to Subquery (the two are
// mutually exclusive — at most one is non-nil on a derived table). Each value is a general
// expression with no FROM sibling in scope (an enclosing query's column correlates; a sibling is
// visible only when this TableRef is marked Lateral);
// the rows share arity and the columns' types unify across rows like a set operation. The outer
// slice is the rows, each inner slice one row's values, left to right.
// Lateral is set when the FROM item is preceded by the LATERAL keyword (spec/design/grammar.md §44):
// the derived-table body / SRF arguments may then reference columns of the FROM relations that appear
// BEFORE this one (a dependent / correlated join). It is meaningful only for a derived table or table
// function; a table function is implicitly lateral, so the planner correlates an SRF's args to the
// earlier siblings whether or not this flag is set.
type tableRef struct {
	Name string
	// DB is the optional database qualifier (`reports.sales` → DB="reports", Name="sales"), jed's
	// first multi-part name in table position (spec/design/attached-databases.md §3). Nil = a bare,
	// implicit-scope name. Only the reserved implicit qualifiers `main` (the file database) and `temp`
	// (the session-local domain) resolve this slice; any other is 42P01 (Slice 1b adds host-attached
	// databases). Never set on the function / derived-table alternatives.
	DB     *string
	Alias  *string
	IsFunc bool
	Args   []*exprNode
	// ArgNames carries a table function's arguments in PostgreSQL named notation (name => value,
	// grammar.md §17): nil ⇒ every argument positional; otherwise parallel to Args, a non-nil *string
	// for a named slot and nil for a positional one.
	ArgNames []*string
	// Star is a table function called `name(*)`: PostgreSQL's call of name() with no arguments,
	// which is never a valid table function (42883 or 42809, aggregates.md §5).
	Star          bool
	Subquery      *queryExpr
	Values        [][]*exprNode
	ColumnAliases []string
	// ColumnDefs is a FROM-clause **column-definition list** `AS t(col type, …)` (C0, json-table.md
	// §1): the typed columns a record-returning function (`json[b]_to_record(set)`) declares. Mutually
	// exclusive with ColumnAliases (a rename-only list). Nil for an ordinary table / fixed-shape SRF.
	ColumnDefs []typeFieldDef
	// JsonTable is a `JSON_TABLE(...)` table source (json-table.md §3, T1) — projects a JSON document
	// into a relation via the `COLUMNS` clause. When non-nil, the other source fields (`Name`/`Args`/…)
	// are unused. Implicitly lateral (its `Ctx` may reference earlier FROM siblings).
	JsonTable *jsonTable
	Lateral   bool
	// NamePos / AliasPos / ListOpen / ListClose are the token positions of a base-table reference
	// (views.md §7): the table-name token, the alias identifier token (0 = no alias), and the `(` /
	// `)` of its column alias list (0 = no list). Meaningful only when parsing a view definition;
	// invisible to AST equality.
	NamePos   tokPos
	AliasPos  tokPos
	ListOpen  tokPos
	ListClose tokPos
	// Src is the table name's character position (spec/design/error-fields.md §10.2) — the database
	// qualifier's for `db.t` — for a 42P01 on this reference. Invisible to AST equality.
	Src srcPos
	// Depth is the parser's nesting depth at the item (views.md §4.1).
	Depth nestDepth
}

// JsonTable is a `JSON_TABLE(ctx, path [AS name] COLUMNS (col, …))` table source (json-table.md §3,
// T1). The root `path` is evaluated over `ctx` to a sequence of row items; the `COLUMNS` tree
// projects each item (and, via `NESTED PATH`, child items) into relational columns under the default
// plan (parent→child LEFT OUTER, sibling NESTED paths UNIONed).
type jsonTable struct {
	Ctx     *exprNode
	Path    *exprNode
	Passing []jsonPassing
	Columns []jtColumn
}

// JtColumn is one `JSON_TABLE` `COLUMNS` entry (json-table.md §3.3): an ordinality, a regular, an
// EXISTS, or a NESTED column. Modeled as a tagged union (one struct per kind, marker method).
type jtColumn interface{ isJtColumn() }

// JtColumnOrdinality is `name FOR ORDINALITY` — a per-level 1-based row counter (`integer`).
type jtColumnOrdinality struct {
	Name string
}

// JtColumnRegular is `name type [PATH p] [wrapper] [quotes] [ON EMPTY] [ON ERROR]` — a regular
// column: evaluate `p` (default `$.name`) over the current row item and coerce to `type` like
// JSON_VALUE (scalar) or JSON_QUERY (json/jsonb).
type jtColumnRegular struct {
	Name       string
	TypeName   string
	Array      bool
	Path       *string
	Wrapper    jsonWrapper
	KeepQuotes bool
	OnEmpty    *jsonBehavior
	OnError    *jsonBehavior
}

// JtColumnExists is `name type EXISTS [PATH p] [behavior ON ERROR]` — JSON_EXISTS of `p`, coerced
// to `type`.
type jtColumnExists struct {
	Name     string
	TypeName string
	Array    bool
	Path     *string
	OnError  *jsonOnBehavior
}

// JtColumnNested is `NESTED [PATH] p [AS n] COLUMNS (…)` — recursively expand a child path over the
// row item.
type jtColumnNested struct {
	Path    string
	Columns []jtColumn
}

func (*jtColumnOrdinality) isJtColumn() {}
func (*jtColumnRegular) isJtColumn()    {}
func (*jtColumnExists) isJtColumn()     {}
func (*jtColumnNested) isJtColumn()     {}

// JoinKind is the kind of a join. Inner and Cross execute this slice; the Left/Right/Full
// outer kinds parse and are carried in the AST but executing one is a documented 0A000
// narrowing (the OUTER family is a fast-follow — spec/design/grammar.md §15).
type joinKind int

const (
	// JoinInner is INNER JOIN (a bare JOIN is INNER).
	joinInner joinKind = iota
	// JoinCross is CROSS JOIN (a Cartesian product, no ON).
	joinCross
	// JoinLeft is LEFT [OUTER] JOIN (deferred — 0A000 at execution).
	joinLeft
	// JoinRight is RIGHT [OUTER] JOIN (deferred — 0A000).
	joinRight
	// JoinFull is FULL [OUTER] JOIN (deferred — 0A000).
	joinFull
)

// JoinClause is one JOIN step in the left-deep FROM chain: the join kind, the right-hand
// table reference, and the optional ON predicate (nil for CROSS JOIN; set for INNER/outer,
// which require an ON). See spec/design/grammar.md §15.
type joinClause struct {
	Kind  joinKind
	Table tableRef
	On    *exprNode
	// Using is the `USING (col, …)` column list (spec/design/grammar.md §15), mutually exclusive
	// with On (a join has exactly one of ON/USING, or neither for CROSS/comma/NATURAL). Each named
	// column must exist in BOTH sides; the join matches on their equality and the output MERGES them
	// into a single column (FULL JOIN ... USING is a deferred 0A000). Non-nil only for an explicit
	// USING join.
	Using []string
	// Natural is true for a NATURAL join (spec/design/grammar.md §15): the USING column list is
	// DERIVED at resolution as the column names common to both sides (left order), then the merge
	// proceeds exactly like USING. With no common column it degenerates to a CROSS join. Mutually
	// exclusive with On/Using.
	Natural bool
	// Comma is true when this is the implicit CROSS JOIN synthesized from a comma in the FROM
	// list (`FROM a, b`). The comma binds LOOSER than JOIN, so each comma-separated FROM item is
	// its own ON-resolution segment: a later join's ON may not reference an earlier comma item
	// (matching PostgreSQL). This flag marks the segment boundary; it is otherwise an ordinary
	// CROSS join (Kind == JoinCross, On == nil). See spec/design/grammar.md §15.
	Comma bool
}

// Select is a SELECT. The FROM clause is a left-deep chain: From followed by zero or more
// Joins (empty = single-table). Filter (the WHERE expression) must resolve to boolean.
type selectStmt struct {
	// Only the root of a PrepareWithPlan statement carries a request.
	request []planDecision
	// Distinct is SELECT DISTINCT — deduplicate the projected output rows (NULL-safe),
	// applied after ORDER BY and before LIMIT/OFFSET (spec/design/grammar.md §11).
	Distinct bool
	// DistinctOn holds the SELECT DISTINCT ON (k, …) keys, each classified like an ORDER BY key
	// (ordinal, column, or expression; ascending, default NULL placement). Non-empty only with
	// Distinct set. The planner matches them against the ORDER BY and dedups the sorted rows by
	// them (spec/design/grammar.md §11.1).
	DistinctOn []orderKey
	Items      selectItems
	// From is the first table reference of the FROM clause, or nil for a FROM-less SELECT —
	// the select list evaluates over one virtual zero-column row (spec/design/grammar.md §34).
	From *tableRef
	// Joins holds the left-deep JOINs after From (nil/empty = a single-table SELECT; always
	// empty when From is nil — joins exist only inside a FROM clause).
	Joins  []joinClause
	Filter *exprNode
	// GroupBy holds the GROUP BY grouping terms — GroupSet for plain keys (`GROUP BY a, b` →
	// two GroupSet items) plus the ROLLUP/CUBE/GROUPING SETS forms that expand to multiple
	// grouping sets (spec/design/aggregates.md §12). nil/empty means no GROUP BY. Every grouping
	// column is an ExprColumn or ExprQualifiedColumn (the parser restricts each to column_ref).
	GroupBy []groupItem
	// Having is the HAVING predicate (a boolean filter over the grouped rows), if any. May
	// reference aggregates and grouping keys; evaluated after aggregation, before ORDER BY.
	// HAVING makes a query an aggregate query even with no GROUP BY (spec/design/grammar.md §19).
	Having *exprNode
	// OrderBy holds the ORDER BY sort keys, applied left to right; nil/empty means no
	// ORDER BY (spec/design/grammar.md §10).
	OrderBy []orderKey
	// Limit caps the result at Limit rows; Offset skips the first Offset rows. Both are
	// non-negative counts, applied after ORDER BY, before projection (grammar.md §9). A
	// nil pointer means the clause is absent.
	Limit  *rowCount
	Offset *rowCount
	// Windows holds the named windows from a `WINDOW name AS (definition)` clause
	// (spec/design/window.md §5, grammar.ebnf window_clause), referenced by `OVER name`. Empty when
	// absent. Resolved by a desugaring pass that rewrites each `OVER name` to its definition (into
	// the call's Over) before resolution.
	Windows []namedWindow
	// JoinGroup marks the synthesized body of an UNALIASED parenthesized-join FROM item
	// `(a JOIN b ON …)` (spec/design/grammar.md §15): a `SELECT *` over the group's join chain whose
	// inner relation labels stay visible to the enclosing query. Planning appends the join's hidden
	// USING/NATURAL copies after the star columns and records the inner labels' column positions
	// (selectPlan.group). Never set by a written SELECT; an aliased group is an ordinary derived table.
	JoinGroup bool
	// ParenJoin marks the synthesized body of ANY parenthesized-join FROM item, aliased or not
	// (spec/design/grammar.md §15). PostgreSQL plans such a join in its enclosing FROM's namespace, so
	// a LATERAL item (or table function) inside it sees the relations to the join's LEFT; the planner
	// gives the body that view through a lateral fence (scope.lateralView). Never set by a written
	// SELECT.
	ParenJoin bool
	// Tail holds hidden trailing output items, resolved after the select list (`*` included) and
	// appended to its outputs. Set only on a recursive CTE's recursive term with a SEARCH / CYCLE
	// clause, to carry the self-reference's added columns forward (spec/design/recursive-cte.md §9).
	// Never set by a written SELECT.
	Tail []exprNode
}

// NamedWindow is one `name AS (definition)` entry of a WINDOW clause (spec/design/window.md §5).
type namedWindow struct {
	Name string
	Def  windowDef
}

// GroupItemKind tags a GroupItem (spec/design/aggregates.md §12).
type groupItemKind int

const (
	// GroupSet is a single grouping set's column list: a bare column `a` (Cols=[a]), a
	// parenthesized group `(a, b)` (Cols=[a,b]), or the empty set `()` (Cols=[]).
	groupSet groupItemKind = iota
	// GroupRollup is `ROLLUP (g1, …, gn)` — n+1 grouping sets (the prefixes of the column groups,
	// longest first down to empty). Groups holds the column groups.
	groupRollup
	// GroupCube is `CUBE (g1, …, gn)` — 2^n grouping sets (every subset of the column groups).
	groupCube
	// GroupGroupingSets is `GROUPING SETS (e1, …, en)` — the concatenation of each element's
	// expansion; an element may itself be any GroupItem (Elems holds them).
	groupGroupingSets
)

// GroupItem is one GROUP BY grouping term (spec/design/aggregates.md §12). Most queries use only
// GroupSet with one column each (plain `GROUP BY a, b`); the ROLLUP/CUBE/GROUPING SETS forms produce
// several grouping sets the resolver expands and cross-products. Each Expr is a bare/qualified column.
type groupItem struct {
	Kind   groupItemKind
	Cols   []exprNode   // GroupSet
	Groups [][]exprNode // GroupRollup / GroupCube
	Elems  []groupItem  // GroupGroupingSets
}

// forEachExpr visits every column Expr in this grouping term — used by the analysis walks that scan
// a SELECT's expressions (privilege collection, sublink / sequence-mutator detection).
func (g *groupItem) forEachExpr(f func(*exprNode)) {
	switch g.Kind {
	case groupSet:
		for i := range g.Cols {
			f(&g.Cols[i])
		}
	case groupRollup, groupCube:
		for i := range g.Groups {
			for j := range g.Groups[i] {
				f(&g.Groups[i][j])
			}
		}
	case groupGroupingSets:
		for i := range g.Elems {
			g.Elems[i].forEachExpr(f)
		}
	}
}

// QueryExpr is the operand of a set operation (spec/design/grammar.md §25): a single SELECT core, a
// nested set operation (so a chain like `a UNION b INTERSECT c` forms a tree), or a nested WITH
// clause (spec/design/cte.md §7). Exactly one field is non-nil.
type queryExpr struct {
	Select *selectStmt
	SetOp  *setOp
	With   *withExpr
}

// WithExpr is a nested `WITH … query_expr` (spec/design/cte.md §7): the CTE list Ctes (forward-only
// visibility; self-referencing when Recursive) prefixing the inner query expression Body, in a
// subquery / derived-table / CTE-body position — as opposed to the top-level WithQuery (which may
// prefix a data-modifying primary). The CTEs are visible only within Body (and to each other),
// layered over the enclosing statement's visible CTE bindings (cte.md §7). A
// data-modifying CTE here is rejected at planning (0A000 — PostgreSQL restricts a DML-WITH to the
// statement top level).
type withExpr struct {
	Ctes      []cte
	Recursive bool
	Body      *queryExpr
}

// SetOpKind is the set operator (spec/design/grammar.md §25).
type setOpKind int

const (
	setOpUnion setOpKind = iota
	setOpIntersect
	setOpExcept
)

// SetOp combines two query expressions (spec/design/grammar.md §25). All is the ALL (multiset)
// flag — false is the deduplicating default. The optional trailing ORDER BY / LIMIT / OFFSET apply
// to the WHOLE combined result and live on the outermost node only (an operand carries none — a
// deferred narrowing); OrderBy keys resolve against the output column names (the left operand's).
// Precedence is handled by the parser: INTERSECT binds tighter than UNION/EXCEPT (left-associative).
type setOp struct {
	Op      setOpKind
	All     bool
	Lhs     queryExpr
	Rhs     queryExpr
	OrderBy []orderKey
	Limit   *rowCount
	Offset  *rowCount
}

// rowCount is a LIMIT / OFFSET count (spec/design/grammar.md §9): a non-negative integer literal
// (Param == 0), or the bind parameter $Param (1-based), typed i64 and read at plan time from the
// bound value — NULL is no limit / offset 0, a negative value is 2201W / 2201X.
type rowCount struct {
	Value int64
	Param int
}

// CteBody is the body of a CTE, or the WITH-prefixed primary statement
// (spec/design/writable-cte.md): an ordinary query expression, or a data-modifying statement (a
// writable CTE). Exactly one field is non-nil (the QueryExpr/InsertSource sum-type precedent); the
// data-modifying variants carry the parsed INSERT/UPDATE/DELETE.
type cteBody struct {
	Query  *queryExpr
	Insert *insert
	Update *update
	Delete *deleteStmt
	// Merge is a MERGE body (spec/design/merge.md §1).
	Merge *mergeStmt
}

// AsQuery returns the query expression when this body is a plain query, else nil — used by the
// recursive-CTE analysis (only a query body can be a recursive UNION) and the pure-query WITH path.
func (b *cteBody) AsQuery() *queryExpr { return b.Query }

// IsDataModifying reports whether this body is a data-modifying statement (INSERT/UPDATE/DELETE).
func (b *cteBody) IsDataModifying() bool { return b.Query == nil }

// Cte is one common table expression in a WITH list (spec/design/cte.md). A named, statement-local
// relation backed by a query or (spec/design/writable-cte.md) a data-modifying statement. Columns is
// the optional column-rename list (renames the body's output columns left to right; a count mismatch
// is 42P10). Materialized is the explicit evaluation hint: a non-nil pointer to true is MATERIALIZED,
// to false is NOT MATERIALIZED, nil is PostgreSQL's default (inline a single-reference CTE,
// materialize a multi-reference one — cost.md §3; a data-modifying CTE is always materialized, the
// hint inert). Body is a cte_body.
type cte struct {
	Name         string
	Columns      []string
	Materialized *bool
	Body         cteBody
	// Search / Cycle are a recursive CTE's optional SEARCH / CYCLE clauses
	// (spec/design/recursive-cte.md §9).
	Search *searchClause
	Cycle  *cycleClause
}

// SearchClause is a recursive CTE's `SEARCH { DEPTH | BREADTH } FIRST BY col, … SET seq_col`
// (spec/design/recursive-cte.md §9): adds the ordering column SetColumn — a record[] path for
// depth-first, a record of (depth, cols) for breadth-first. Pos is the SEARCH keyword.
type searchClause struct {
	BreadthFirst bool
	Columns      []string
	SetColumn    string
	Pos          srcPos
}

// CycleClause is a recursive CTE's `CYCLE col, … SET mark_col [TO value DEFAULT default] USING
// path_col` (spec/design/recursive-cte.md §9): adds the cycle mark column and the record[] path
// column, and stops expanding a row whose mark is the value. MarkValue / MarkDefault are the written
// constants (nil for the TRUE / FALSE defaults). Pos is the CYCLE keyword.
type cycleClause struct {
	Columns     []string
	MarkColumn  string
	MarkValue   *exprNode
	MarkDefault *exprNode
	PathColumn  string
	Pos         srcPos
}

// WithQuery is a top-level statement prefixed by a WITH clause (spec/design/cte.md). Ctes is the
// non-empty list of common table expressions (each visible to later CTEs and to Body); Body is the
// main statement the CTEs prefix — a query, or (spec/design/writable-cte.md) a data-modifying
// INSERT/UPDATE/DELETE primary. Built only when a WITH is present — a plain query stays
// Statement{Select} / Statement{SetOp}, so those paths are untouched (the SetOp precedent).
// Recursive is the WITH RECURSIVE flag (spec/design/recursive-cte.md): a flag on the whole list that
// ENABLES a CTE to reference itself (lifting the forward-only 42P01); a CTE that does not reference
// itself is still an ordinary non-recursive CTE.
type withQuery struct {
	Ctes      []cte
	Body      cteBody
	Recursive bool
}

// SelectItems is either all columns — a list that is one bare `*` — or a list of projected
// expressions, where a `*` beside other items is an exprStar item (grammar.md §8).
type selectItems struct {
	All   bool
	Items []selectItem
	// StarPos is the token position of a written `*` (views.md §5); 0 for a star the parser
	// synthesized (an unparenthesized join group's `SELECT *`) — never frozen.
	StarPos tokPos
	// StarSrcPos is a written `*`'s character position, the location of the collation derivation of
	// a scalar subquery's star-expanded output column (spec/design/error-fields.md §10.2).
	StarSrcPos srcPos
}

// SelectItem is one select-list expression with its optional output-name alias
// (expr AS name). The alias is an output label only — it never enters resolution
// (spec/design/grammar.md §8). When Alias is nil the output name is derived by the
// resolver: a bare column's canonical name, or the fixed "?column?" otherwise.
type selectItem struct {
	Expr  exprNode
	Alias *string
}

// CompareOp is unused now that comparisons are BinaryOp; retained name removed.

// ExprKind tags an expression node (Go has no sum types; this is the discriminant —
// the one place this slice deviates from the "exactly one pointer set" idiom, because
// a Column is a bare string).
type exprKind int

const (
	// ExprColumn is a bare (unqualified) column reference (Column holds the name).
	exprColumn exprKind = iota
	// ExprQualifiedColumn is a qualified reference `rel.col` (Qualifier holds the relation
	// label, Column the column name); resolved against exactly that one relation, never
	// ambiguous (spec/design/grammar.md §15).
	exprQualifiedColumn
	// ExprLiteral is a literal value.
	exprLiteral
	// ExprTypedLiteral is a typed string literal `type '...'` — PostgreSQL's `type 'string'`,
	// equal to CAST('string' AS type) over a string-literal operand (spec/design/grammar.md §36).
	// TypeLitName names the target scalar (resolved by from_name; unknown → 42704), TypeLitText is
	// the literal's string; the string is coerced to the type at resolve. The keyword names the
	// type, so the literal carries it in any expression position (`INTERVAL '1 day'`, `INTEGER '42'`).
	exprTypedLiteral
	// ExprParam is a bind parameter $N (Param holds the 1-based index). Like an adaptable
	// literal it takes its type from context at resolve; the host binds a value at execute
	// (spec/design/api.md §5).
	exprParam
	// ExprCast is CAST(inner AS type).
	exprCast
	// ExprExtract is EXTRACT(field FROM source) — the datetime field special form (timezones.md §9.2,
	// grammar.md §50). The field is syntactic; resolves to a numeric.
	exprExtract
	// ExprCollate is `expr COLLATE "name"` — the postfix collation operator
	// (spec/design/collation.md §1).
	exprCollate
	// ExprUnary is a unary operator applied to one operand.
	exprUnary
	// ExprBinary is a binary operator over two operands.
	exprBinary
	// ExprIsNull is a postfix IS [NOT] NULL test.
	exprIsNull
	// ExprIsJson is `operand IS [NOT] JSON [VALUE|SCALAR|ARRAY|OBJECT] [(WITH|WITHOUT) UNIQUE [KEYS]]`
	// — the SQL/JSON well-formedness predicate (spec/design/json-sql-functions.md §5): is operand (a
	// character string / json / jsonb) well-formed JSON of the optional kind, with optionally unique
	// object keys. A non-string/json operand → 42804; a NULL operand → NULL; never raises.
	exprIsJson
	// exprIsBool is `operand IS [NOT] {TRUE | FALSE | UNKNOWN}` (IsBoolOf; spec/design/grammar.md
	// §66): never NULL.
	exprIsBool
	// ExprJsonCtor is `JSON(expr [(WITH|WITHOUT) UNIQUE [KEYS]])` — the SQL/JSON JSON() constructor
	// (spec/design/json-sql-functions.md §5): parse a character string to a `json` value (verbatim).
	// Malformed → 22P02; `WITH UNIQUE KEYS` on a duplicate object key → 22030. STRICT (NULL → NULL).
	exprJsonCtor
	// ExprIsDistinct is `lhs IS [NOT] DISTINCT FROM rhs` (NULL-safe equality).
	exprIsDistinct
	// ExprFuncCall is a function call — the shared aggregate/scalar call syntax
	// (spec/design/grammar.md §17): an aggregate or a scalar function (abs/round) resolve.
	exprFuncCall
	// ExprIn is `lhs IN (list)` / `lhs NOT IN (list)` — membership over a non-empty
	// value list, desugared at resolve to the OR-chain (spec/design/grammar.md §20).
	exprIn
	// ExprBetween is `lhs BETWEEN lo AND hi` / `lhs NOT BETWEEN lo AND hi` — a range test
	// desugared at resolve to `lhs >= lo AND lhs <= hi` (spec/design/grammar.md §21).
	exprBetween
	// ExprLike is `lhs LIKE rhs` / `lhs NOT LIKE rhs` — a text pattern match with a dedicated
	// matcher (spec/design/grammar.md §22).
	exprLike
	// ExprRegex is `lhs ~ rhs` / `~*` / `!~` / `!~*` — a regular-expression match with a hand-written
	// Pike VM (spec/design/grammar.md §22b, regex.md).
	exprRegex
	// ExprCase is a CASE expression (searched or simple form), lazily evaluated
	// (spec/design/grammar.md §23).
	exprCase
	// ExprCoalesce is COALESCE(a, b, …) — the first non-NULL argument, lazily evaluated left to
	// right like CASE (spec/design/grammar.md §51).
	exprCoalesce
	// ExprGreatestLeast is GREATEST(a, b, …) / LEAST(a, b, …) — the variadic max/min
	// (spec/design/grammar.md §52). NULL arguments are ignored; the result is NULL only when
	// every argument is NULL. Unlike COALESCE it is EAGER — every argument is evaluated.
	exprGreatestLeast
	// ExprNullIf is NULLIF(a, b) — NULL when a = b, else a (spec/design/grammar.md §58). EAGER:
	// both arguments are evaluated.
	exprNullIf
	// ExprScalarSubquery is a scalar subquery `( query_expr )` in expression position
	// (spec/design/grammar.md §26). resolve plans it once against the scope chain; an uncorrelated
	// one is then folded to a constant, a correlated one is re-executed per outer row.
	exprScalarSubquery
	// ARRAY ( query_expr ) collects one column (array.md §1).
	exprArraySubquery
	// ExprExists is `EXISTS ( query_expr )` (a leading NOT is the ordinary unary connective).
	exprExists
	// ExprInSubquery is `lhs [NOT] IN ( query_expr )` (spec/design/grammar.md §26) — membership of
	// lhs in the subquery's single output column (three-valued, like a literal IN).
	exprInSubquery
	// ExprQuantified is `lhs op ANY/SOME/ALL ( array )` (spec/design/array-functions.md §11) — a
	// quantified array comparison, the array spelling of IN. The three-valued fold over the array's
	// flattened elements reuses the IN-list membership semantics, generalized to all five comparison
	// operators and both quantifiers.
	exprQuantified
	// ExprQuantifiedSubquery is `lhs op ANY/SOME/ALL ( query_expr )` (array-functions.md §11.6) — the
	// SUBQUERY form of the quantified comparison, the subquery spelling of IN. Parallel to
	// ExprInSubquery: the body's single column (42601 if >1) folds through the SAME three-valued fold
	// as ExprQuantified. Uncorrelated folds to a constant-array Quantified; correlated re-executes
	// per outer row.
	exprQuantifiedSubquery
	// ExprRow is a `ROW(e1, e2, …)` composite constructor (spec/design/composite.md §1): RowItems
	// holds the field expressions, in order. A one-field ROW(x) is a one-field row; ROW() is the
	// zero-field row. The bare `(a, b)` form is deferred (0A000); only the keyword form parses.
	exprRow
	// ExprArray is an `ARRAY[e1, e2, …]` array constructor (spec/design/array.md §1): RowItems holds
	// the element expressions, in order (reusing the RowItems slot). `ARRAY[]` is the empty array.
	exprArray
	// ExprFieldAccess is field selection `(expr).field` (spec/design/composite.md §S4) — the value
	// of one named field of a composite Base. The parser produces this for a `.name` postfix on a
	// parenthesized / `ROW(…)` / cast / qualified-column base; a bare `a.b` stays
	// ExprQualifiedColumn and only falls back to field access at resolve when `a` is no relation
	// but a composite column (the ambiguity rule — table.column first, then column.field). Field
	// lookup is byte-exact; an unknown field is 42703, a non-composite base 42809.
	exprFieldAccess
	// ExprFieldStar is whole-row expansion `(expr).*` (spec/design/composite.md §S4) — expands a
	// composite Base into one output column per field, in declaration order. Valid only in a
	// SELECT/RETURNING projection list (where `*` expands); in any scalar expression position it is
	// 0A000.
	exprFieldStar
	// ExprQualifiedStar is whole-relation expansion `t.*` (spec/design/grammar.md §15) — expands the
	// FROM relation labeled Qualifier into one output column per column, in catalog order. Like bare
	// `*` but for a single named relation, and (unlike bare `*`) MIXABLE with other select items
	// (`SELECT t.*, u.x`). Valid only in a SELECT/RETURNING projection list; in a scalar position it
	// is 42601. An unknown qualifier is 42P01. Qualifier holds the relation label; Base is unused
	// (distinct from the composite `(expr).*` ExprFieldStar — `t.*` names a relation, `(c).*` a value).
	exprQualifiedStar
	// exprStar is a bare `*` beside other select items (spec/design/grammar.md §8). A select-list
	// item only, never aliased; resolveProjections expands it. StarPos is its token, Pos its
	// character position.
	exprStar
	// ExprSubscript is array subscript `Base[..][..]` (spec/design/array.md §6) — one or more
	// bracketed specs (Subscripts) applied to an array Base. Each spec is an index `[i]` or a slice
	// `[m:n]` (with optionally-omitted bounds). All-index access reads a single 1-based element (the
	// element type); if any spec is a slice the access returns a sub-array (the array type), and a
	// scalar index i then means 1:i (PG). An out-of-bounds / NULL subscript yields NULL (PG, not an
	// error); a non-array base is 42804 at resolve.
	exprSubscript
	// ExprJsonExists is `JSON_EXISTS(ctx, path [behavior ON ERROR])` — the SQL/JSON existence
	// predicate (json-sql-functions.md §5, S2). The path is evaluated over the context item; a
	// non-empty sequence → true. The default `ON ERROR` behavior is `FALSE`. `PASSING` (vars) is
	// deferred.
	exprJsonExists
	// ExprJsonValue is `JSON_VALUE(ctx, path [RETURNING type] [ON EMPTY] [ON ERROR])` — extract a
	// single SCALAR item, coerced to the RETURNING type (default `text`). Empty → ON EMPTY (default
	// NULL); a non-scalar / >1 item / coercion failure → ON ERROR (default NULL). (json-sql-functions.md §5.)
	exprJsonValue
	// ExprJsonQuery is `JSON_QUERY(ctx, path [RETURNING type] [wrapper] [quotes] [ON EMPTY] [ON ERROR])`
	// — extract a JSON value (default `jsonb`). The wrapper controls array-wrapping; the quotes clause
	// controls scalar-string de-quoting. (json-sql-functions.md §5.)
	exprJsonQuery
)

// SubscriptSpec is one subscript spec inside an ExprSubscript (spec/design/array.md §6): an index
// `[i]` (IsSlice false, Index set) or a slice `[m:n]` (IsSlice true; Lower/Upper may be nil for an
// omitted bound `[:n]`/`[m:]`/`[:]`).
type subscriptSpec struct {
	IsSlice bool
	Index   *exprNode
	Lower   *exprNode
	Upper   *exprNode
}

// UnaryOp is a unary operator.
type unaryOp int

const (
	// OpNeg is arithmetic negation `-x`.
	opNeg unaryOp = iota
	// OpNot is logical negation `NOT x`.
	opNot
	// OpGenericPrefix is a prefix operator spelled by unaryExpr.Sym (spec/design/grammar.md §4): any
	// operator symbol written as a prefix. It resolves against the registry by its symbol; with no
	// registration (none names a prefix operator yet) it is 42883.
	opGenericPrefix
)

// BinaryOp is a binary operator (arithmetic, comparison, or logical).
type binaryOp uint8

const (
	// OpAdd is +.
	opAdd binaryOp = iota
	// OpSub is -.
	opSub
	// OpMul is *.
	opMul
	// OpDiv is /.
	opDiv
	// OpMod is %.
	opMod
	// OpEq is =.
	opEq
	// OpNe is <> (alias !=): the 3VL negation of OpEq, propagating NULL like OpEq.
	opNe
	// OpLt is <.
	opLt
	// OpGt is >.
	opGt
	// OpLe is <=.
	opLe
	// OpGe is >=.
	opGe
	// OpAnd is AND.
	opAnd
	// OpOr is OR.
	opOr
	// OpConcat is the `||` array concatenation operator (spec/design/array-functions.md §8):
	// array∥array (array_cat), array∥element (array_append), element∥array (array_prepend),
	// resolved polymorphically.
	opConcat
	// OpContains/OpContainedBy/OpOverlaps are the array containment/overlap operators `@>`/`<@`/`&&`
	// (spec/design/array-functions.md §10): each `anyarray <op> anyarray → boolean`, resolved
	// polymorphically. The range surface (spec/design/range-functions.md §3) reuses these three
	// (range operands route to the range axis) and adds the five positional/adjacency operators below.
	opContains
	opContainedBy
	opOverlaps
	// OpStrictlyLeft/OpStrictlyRight/OpNotExtendRight/OpNotExtendLeft/OpAdjacent are the range boolean
	// operators `<<`/`>>`/`&<`/`&>`/`-|-` (spec/design/range-functions.md §3, RF3),
	// `anyrange <op> anyrange → boolean`. `<<`/`>>` over integers are the shifts (functions.md §2.1).
	opStrictlyLeft
	opStrictlyRight
	opNotExtendRight
	opNotExtendLeft
	opAdjacent
	// OpJsonGet/OpJsonGetText/OpJsonGetPath/OpJsonGetPathText are the jsonb accessor operators
	// `->`/`->>`/`#>`/`#>>` (spec/design/json-sql-functions.md §1, J4): `->` get field/element,
	// `->>` get as text, `#>` get at path, `#>>` get at path as text. The result type and the
	// field-vs-index split are decided at resolve from the operand types.
	opJsonGet
	opJsonGetText
	opJsonGetPath
	opJsonGetPathText
	// OpJsonHasKey/OpJsonHasAnyKey/OpJsonHasAllKeys are the jsonb key-existence operators
	// `?`/`?|`/`?&` (spec/design/json-sql-functions.md §1, J5): `?` a key exists, `?|` any key of a
	// text[] exists, `?&` all keys exist. `boolean` result.
	opJsonHasKey
	opJsonHasAnyKey
	opJsonHasAllKeys
	// OpJsonDeletePath is the jsonb delete-at-path operator `#-` (spec/design/json-sql-functions.md
	// §1, J6). (The `||` concat reuses OpConcat, and `-` delete reuses OpSub — both dispatched by
	// operand type.)
	opJsonDeletePath
	// OpJsonPathExists is the `@?` jsonpath-exists operator (`jsonb @? jsonpath` = `jsonb_path_exists`)
	// — jsonpath.md §6.
	opJsonPathExists
	// OpJsonPathMatch is the `@@` jsonpath-match operator (`jsonb @@ jsonpath` = `jsonb_path_match`)
	// — jsonpath.md §6.
	opJsonPathMatch
	// opBitAnd / opBitOr / opBitXor are the integer bitwise operators `&` / `|` / `#`
	// (spec/design/functions.md §2.1). (`<<` and `>>` over integers reuse opStrictlyLeft and
	// opStrictlyRight, dispatched by operand type; prefix `~` is an opGenericPrefix.)
	opBitAnd
	opBitOr
	opBitXor
	// opTilde lets the binary overload resolver rank plain infix ~ against text regex.
	opTilde
	// OpGeneric is a generic infix operator spelled by binaryExpr.Sym (spec/design/grammar.md §4): a
	// symbol the grammar does not rank, at the "any other operator" rung. No built-in operator uses
	// one; it resolves against the host operators of its symbol, else 42883.
	opGeneric
)

// Expr is a general expression, shared by the SELECT list, WHERE, and UPDATE ... SET.
// Kind selects which fields are meaningful. A comparison/logical/null-test node is
// boolean-valued; arithmetic and columns/integer-literals are integer-valued.
type exprNode struct {
	Kind        exprKind
	Column      string       // ExprColumn, ExprQualifiedColumn (the column name)
	Qualifier   string       // ExprQualifiedColumn (the relation label)
	Param       uint64       // ExprParam (the 1-based bind-parameter index)
	Literal     *literal     // ExprLiteral
	TypeLitName string       // ExprTypedLiteral (the named type, e.g. "integer", "interval")
	TypeLitText string       // ExprTypedLiteral (the literal's string, coerced to the type at resolve)
	Cast        *castExpr    // ExprCast
	Extract     *extractExpr // ExprExtract
	Collate     *collateExpr // ExprCollate
	Unary       *unaryExpr   // ExprUnary
	Binary      *binaryExpr
	IsNullOf    *isNullExpr     // ExprIsNull
	IsJsonOf    *isJsonExpr     // ExprIsJson
	IsBoolOf    *isBoolExpr     // exprIsBool
	JsonCtorOf  *jsonCtorExpr   // ExprJsonCtor
	JsonExists  *jsonExistsExpr // ExprJsonExists
	JSONValue   *jsonValueExpr  // ExprJsonValue
	JsonQuery   *jsonQueryExpr  // ExprJsonQuery
	IsDistinct  *isDistinctExpr // ExprIsDistinct
	FuncCall    *funcCallExpr   // ExprFuncCall
	In          *inExpr         // ExprIn
	Between     *betweenExpr    // ExprBetween
	Like        *likeExpr       // ExprLike
	Regex       *regexExpr      // ExprRegex
	Case        *caseExpr       // ExprCase
	Coalesce    []exprNode      // ExprCoalesce (the argument list, ≥1, in source order)
	// GreatestLeast is the argument list (≥1, in source order) of an ExprGreatestLeast; Greatest
	// distinguishes GREATEST (true, max) from LEAST (false, min).
	GreatestLeast []exprNode
	Greatest      bool
	// NullIf is the [a, b] argument pair of an ExprNullIf (exactly two, in source order).
	NullIf     []exprNode
	Subquery   *queryExpr      // ExprScalarSubquery, ExprArraySubquery, ExprExists (the inner query)
	InSubquery *inSubqueryExpr // ExprInSubquery
	Quantified *quantifiedExpr // ExprQuantified

	QuantifiedSubquery *quantifiedSubqueryExpr // ExprQuantifiedSubquery
	RowItems           []exprNode              // ExprRow (the ROW(...) field expressions, in order)
	// Base is the operand of a field-selection postfix (ExprFieldAccess / ExprFieldStar): the
	// composite expression `(base).field` / `(base).*` selects from (spec/design/composite.md §S4).
	Base *exprNode
	// Field is the selected field name of an ExprFieldAccess (the `.field` part); lookup is
	// byte-exact at resolve (grammar.md §3).
	Field string
	// Subscripts are the bracketed specs of an ExprSubscript (`Base[..][..]`) — one or more index /
	// slice specs (spec/design/array.md §6). Base holds the array operand.
	Subscripts []subscriptSpec
	// StarPos is the token position of an exprFieldStar's `*` (views.md §5), or of an
	// ExprQualifiedStar's qualifier (`rel . *` is a three-token span); invisible to equality.
	StarPos tokPos
	// TypeLitPos is an ExprTypedLiteral's type-name position — an unknown type's 42704
	// (spec/design/error-fields.md §10.2); invisible to equality.
	TypeLitPos srcPos
	// Pos is the node's character position (spec/design/error-fields.md §10.2); invisible to
	// equality. A column reference's (the qualifier's for an ExprQualifiedColumn), a literal's (the
	// minus sign of a folded negative number), a typed literal's string token, a function call's name
	// (a special form's keyword), an operator's token (the NOT of NOT IN / NOT BETWEEN / NOT LIKE, the
	// IS of IS DISTINCT FROM), a CASE's keyword, a CAST's keyword (0 for a `::` cast), a bind
	// parameter's `$N`, a ROW / ARRAY / COALESCE / GREATEST / LEAST / EXTRACT / EXISTS / JSON /
	// JSON_EXISTS / JSON_VALUE / JSON_QUERY keyword, a scalar subquery's or bare row's `(`. 0 = none.
	Pos srcPos
}

// InSubqueryExpr is `Lhs [NOT] IN ( Query )` (spec/design/grammar.md §26) — membership of Lhs in
// Query's single output column (three-valued, like a literal IN).
type inSubqueryExpr struct {
	Lhs     exprNode
	Query   queryExpr
	Negated bool
}

// QuantifiedExpr is `Lhs Op ANY/SOME/ALL ( Array )` — a quantified array comparison
// (spec/design/array-functions.md §11), the array spelling of IN. Op is a comparison
// (OpEq/OpLt/OpGt/OpLe/OpGe); All is true for ALL, false for ANY/SOME (SOME folds to ANY at
// parse). Array resolves to an array type; the three-valued fold over its flattened elements
// reuses the IN-list membership semantics, generalized to all five operators and both quantifiers.
type quantifiedExpr struct {
	Op    binaryOp
	All   bool
	Lhs   exprNode
	Array exprNode
}

// QuantifiedSubqueryExpr is `Lhs Op ANY/SOME/ALL ( Query )` — the SUBQUERY form of the quantified
// comparison (spec/design/array-functions.md §11.6), the subquery spelling of IN. Op/All as in
// QuantifiedExpr; Query's single column (42601 if >1) folds through the same three-valued fold.
type quantifiedSubqueryExpr struct {
	Op    binaryOp
	All   bool
	Lhs   exprNode
	Query queryExpr
}

// CastExpr is CAST(Inner AS TypeName). TypeMod is the optional numeric(p[,s]) modifier.
type castExpr struct {
	Inner    exprNode
	TypeName string
	TypeMod  *typeMod
	// CastPos is the cast's own token — the `::` or the CAST keyword — where a cast that has no
	// conversion is reported (spec/design/error-fields.md §10.2); invisible to equality.
	CastPos srcPos
	// TypePos is the target type name's character position — an unknown type's 42704 (§10.2).
	TypePos srcPos
	// noDomainWrap marks the inner resolution of a cast to a composite type with domain-typed
	// fields, whose result the resolver wraps in the fields' domain plan (domain.md §4).
	noDomainWrap bool
	// noop is the resolver's verdict on whether a CAST(x AS t) is a no-op, which decides its
	// location (spec/design/error-fields.md §10.2): castUnresolved, castNoop, or castConverts.
	// Read and written atomically, as an AST can be shared across sessions.
	noop uint32
}

// The castExpr.noop verdicts.
const (
	castUnresolved uint32 = iota
	castNoop
	castConverts
)

// ExtractExpr is EXTRACT(Field FROM Source) (spec/design/timezones.md §9.2, grammar.md §50) — the
// datetime field special form. Field is the syntactic field name (identifier or string literal,
// lowercased at parse); Source is the datetime expression. Resolves to a numeric.
type extractExpr struct {
	Field  string
	Source exprNode
}

// CollateExpr is `Inner COLLATE "Collation"` — the postfix collation operator
// (spec/design/collation.md §1). It sets an EXPLICIT collation on a text expression for the
// surrounding comparison / ORDER BY; it binds at the postfix/typecast level (tighter than || and
// the comparisons — PG precedence). Collation is a quoted identifier (case-sensitive, e.g. "C",
// "en-US"). A non-text Inner is 42804, an unloaded name 42704, two different explicit collations
// in one comparison 42P21.
type collateExpr struct {
	Inner     exprNode
	Collation string
	// CollatePos is the `COLLATE` keyword's character position, the location of the explicit
	// derivation it gives (spec/design/error-fields.md §10.2).
	CollatePos srcPos
}

// UnaryExpr is Op applied to Operand.
type unaryExpr struct {
	Op      unaryOp
	Sym     string // OpGenericPrefix: the operator's spelling
	Operand exprNode
}

// BinaryExpr is Lhs Op Rhs.
type binaryExpr struct {
	Op  binaryOp
	Sym string // OpGeneric: the operator's spelling
	Lhs exprNode
	Rhs exprNode
}

// IsNullExpr is `Operand IS [NOT] NULL`.
type isNullExpr struct {
	Operand exprNode
	Negated bool
}

// JsonPredicateKind is the optional kind word of an IS JSON predicate
// (spec/design/json-sql-functions.md §5).
type jsonPredicateKind uint8

const (
	// JPKValue is `IS JSON` / `IS JSON VALUE` — any well-formed JSON.
	jPKValue jsonPredicateKind = iota
	// JPKScalar is `IS JSON SCALAR` — a JSON scalar (string/number/boolean/null), not an object/array.
	jPKScalar
	// JPKArray is `IS JSON ARRAY` — a JSON array.
	jPKArray
	// JPKObject is `IS JSON OBJECT` — a JSON object.
	jPKObject
)

// IsJsonExpr is `Operand IS [NOT] JSON [Kind] [(WITH|WITHOUT) UNIQUE [KEYS]]` — the SQL/JSON
// well-formedness predicate (spec/design/json-sql-functions.md §5). Negated carries the NOT keyword;
// Kind is the optional kind word (default JPKValue); UniqueKeys is true for `WITH UNIQUE [KEYS]`
// (the default `WITHOUT` is false). A non-string/json operand → 42804; a NULL operand → NULL.
type isJsonExpr struct {
	Operand    exprNode
	Negated    bool
	Kind       jsonPredicateKind
	UniqueKeys bool
}

// boolTest is the truth value an IS [NOT] {TRUE | FALSE | UNKNOWN} test looks for.
type boolTest uint8

const (
	boolTestTrue boolTest = iota
	boolTestFalse
	boolTestUnknown
)

// name is the test's SQL keyword, lowercased.
func (t boolTest) name() string {
	switch t {
	case boolTestTrue:
		return "true"
	case boolTestFalse:
		return "false"
	default:
		return "unknown"
	}
}

// isBoolExpr is `Operand IS [NOT] {TRUE | FALSE | UNKNOWN}` (spec/design/grammar.md §66). A
// non-boolean operand is 42804; the result is never NULL.
type isBoolExpr struct {
	Operand exprNode
	Test    boolTest
	Negated bool
}

// JsonCtorExpr is `JSON(Operand [(WITH|WITHOUT) UNIQUE [KEYS]])` — the SQL/JSON JSON() constructor
// (spec/design/json-sql-functions.md §5): validate a character string as JSON and return it verbatim
// as a `json` value. UniqueKeys is true for `WITH UNIQUE [KEYS]` (the default `WITHOUT` is false). A
// malformed string → 22P02; a duplicate object key under UniqueKeys → 22030; a non-text operand →
// 42804; a NULL operand → SQL NULL.
type jsonCtorExpr struct {
	Operand    exprNode
	UniqueKeys bool
}

// JsonBehavior is one parsed `ON EMPTY` / `ON ERROR` clause of JSON_VALUE / JSON_QUERY / a JSON_TABLE
// column: a constant behavior, or `DEFAULT expr` (Kind jOBDefault, Default the expression —
// json-sql-functions.md §5.3).
type jsonBehavior struct {
	Kind    jsonOnBehavior
	Default *exprNode
}

// JsonOnBehavior is an `ON EMPTY` / `ON ERROR` behavior for the SQL/JSON query functions
// (json-sql-functions.md §5.2). jOBDefault marks `DEFAULT expr`, whose expression is carried beside it.
type jsonOnBehavior uint8

const (
	// JOBNull is `NULL` — substitute SQL NULL.
	jOBNull jsonOnBehavior = iota
	// JOBError is `ERROR` — raise the underlying SQL/JSON error.
	jOBError
	// JOBTrue / JOBFalse / JOBUnknown — only valid for JSON_EXISTS's `ON ERROR`.
	jOBTrue
	jOBFalse
	jOBUnknown
	// JOBEmptyArray / JOBEmptyObject — substitute an empty JSON array / object (JSON_QUERY).
	jOBEmptyArray
	jOBEmptyObject
	// JOBDefault is `DEFAULT expr` — evaluate the expression (json-sql-functions.md §5.3).
	jOBDefault
)

// JsonWrapper is JSON_QUERY's array-wrapper mode (json-sql-functions.md §5.2).
type jsonWrapper uint8

const (
	// JWWithout is `WITHOUT [ARRAY] WRAPPER` (default) — the sequence must be a singleton.
	jWWithout jsonWrapper = iota
	// JWUnconditional is `WITH [UNCONDITIONAL] [ARRAY] WRAPPER` — always wrap the sequence in an array.
	jWUnconditional
	// JWConditional is `WITH CONDITIONAL [ARRAY] WRAPPER` — wrap only when the sequence is not a single item.
	jWConditional
)

// JsonExistsExpr is `JSON_EXISTS(Ctx, Path [behavior ON ERROR])` — the SQL/JSON existence predicate
// (json-sql-functions.md §5, S2). OnError is nil when no `ON ERROR` clause is present (default FALSE).
// Passing binds the path's $name variables.
type jsonExistsExpr struct {
	Ctx     exprNode
	Path    exprNode
	Passing []jsonPassing
	OnError *jsonOnBehavior
}

// JsonPassing is one `PASSING value [FORMAT JSON [ENCODING name]] AS name` argument of a SQL/JSON query function or
// JSON_TABLE (json-sql-functions.md §5.4): binds the path variable $name to the value. FormatJSON is
// true when `FORMAT JSON` was written (a character-string value is parsed as JSON text).
type jsonPassing struct {
	Expr       exprNode
	FormatJSON bool
	// Encoding is the canonical name (UTF8, UTF16, or UTF32) of a `FORMAT JSON ENCODING name`
	// clause — the encoding a bytea value is in — or "" when absent.
	Encoding string
	Name     string
}

// passingAny reports whether f holds for any PASSING value expression of ps — the shared walk of the
// SQL/JSON PASSING clause by the tree walkers.
func passingAny(ps []jsonPassing, f func(*exprNode) bool) bool {
	for i := range ps {
		if f(&ps[i].Expr) {
			return true
		}
	}
	return false
}

// desugarPassing applies a rewrite f to every PASSING value expression of ps → a fresh slice (nil
// when ps is empty), leaving ps untouched.
func desugarPassing(ps []jsonPassing, f func(exprNode) (exprNode, error)) ([]jsonPassing, error) {
	if len(ps) == 0 {
		return ps, nil
	}
	out := make([]jsonPassing, len(ps))
	for i, p := range ps {
		e, err := f(p.Expr)
		if err != nil {
			return nil, err
		}
		p.Expr = e
		out[i] = p
	}
	return out, nil
}

// JsonValueExpr is `JSON_VALUE(Ctx, Path [RETURNING type] [ON EMPTY] [ON ERROR])` (json-sql-functions.md
// §5). Returning is nil for the default `text`; OnEmpty/OnError are nil when absent.
type jsonValueExpr struct {
	Ctx       exprNode
	Path      exprNode
	Passing   []jsonPassing
	Returning *string
	OnEmpty   *jsonBehavior
	OnError   *jsonBehavior
}

// JsonQueryExpr is `JSON_QUERY(Ctx, Path [RETURNING type] [wrapper] [quotes] [ON EMPTY] [ON ERROR])`
// (json-sql-functions.md §5). Returning is nil for the default `jsonb`; KeepQuotes is true for `KEEP
// QUOTES` (default) / false for `OMIT QUOTES`; OnEmpty/OnError are nil when absent.
type jsonQueryExpr struct {
	Ctx        exprNode
	Path       exprNode
	Passing    []jsonPassing
	Returning  *string
	Wrapper    jsonWrapper
	KeepQuotes bool
	OnEmpty    *jsonBehavior
	OnError    *jsonBehavior
}

// IsDistinctExpr is `Lhs IS [NOT] DISTINCT FROM Rhs` — NULL-safe equality. Negated
// carries the NOT keyword: Negated == true is `IS NOT DISTINCT FROM` (NULL-safe `=`),
// false is `IS DISTINCT FROM` (its negation). Always boolean-valued, never unknown
// (spec/design/functions.md §3).
type isDistinctExpr struct {
	Lhs     exprNode
	Rhs     exprNode
	Negated bool
}

// FuncCallExpr is a function call — the shared aggregate/scalar call syntax
// (spec/design/grammar.md §17). Name is the spelling as written, resolved by exact name:
// an aggregate (COUNT/SUM/MIN/MAX/AVG), a scalar function (abs/round, kind = "function",
// spec/design/functions.md §9), or 42883 (undefined_function). Star is the COUNT(*) row-count
// form (then Args is empty); otherwise Args is the comma-separated argument list — aggregates
// and abs take one, round one or two. Distinct carries a leading DISTINCT inside the parens
// (COUNT(DISTINCT x), aggregates.md §5). An aggregate in WHERE/ON or nested in another aggregate
// is 42803 (spec/design/aggregates.md); a scalar function is legal anywhere an expression is.
//
// ArgNames carries PostgreSQL named notation (name => value, grammar.md §17): nil ⇒ every
// argument positional (the common case); otherwise it is parallel to Args, with a non-nil
// *string for a named slot and nil for a positional one. The parser rejects a positional arg
// after a named one.
// Variadic is true when the final argument was prefixed with the VARIADIC keyword
// (num_nulls(VARIADIC arr), array-functions.md §12 / grammar.md §17): the array is passed
// directly to a variadic parameter rather than spreading individual arguments. false for every
// ordinary call (the all-positional/spread fast path).
type funcCallExpr struct {
	Name     string
	Args     []*exprNode
	ArgNames []*string
	Star     bool
	// Distinct is true when the argument was prefixed with DISTINCT (COUNT(DISTINCT x) —
	// aggregates.md §5): the aggregate folds only the distinct non-NULL argument values. Only an
	// aggregate accepts it — DISTINCT on a scalar function is 42809, on a window function 0A000,
	// and f(DISTINCT *) / f(DISTINCT) is a 42601 syntax error.
	Distinct bool
	// Filter is the FILTER (WHERE cond) condition when present (SUM(x) FILTER (WHERE y > 0) —
	// aggregates.md §11): the aggregate folds only the input rows for which cond is TRUE. nil for a
	// plain call. Only an aggregate accepts it — FILTER on a scalar function is 42809, on a window
	// function 0A000; an aggregate inside cond is 42803 and a non-boolean cond is 42804.
	Filter   *exprNode
	Variadic bool
	// Over is set when the call carries a trailing OVER (...) window clause (a WINDOW-function
	// call — spec/design/window.md). nil for an ordinary scalar/aggregate/SRF call. A window-only
	// function (row_number/…) with Over == nil is 42809; an aggregate with Over set is a window
	// aggregate (S3, deferred).
	Over *windowDef
	// OverName is the referenced named window when the call is `f(...) OVER name` (the WINDOW
	// clause — spec/design/window.md §5); "" for an inline `OVER (...)` or a non-window call. A
	// desugaring pass replaces it with the named definition (into Over) before resolution; exactly
	// one of Over/OverName is set on a window call.
	OverName string
	// WithinGroup is the WITHIN GROUP (ORDER BY …) order keys when the call is an ordered-set
	// aggregate (mode/percentile_cont/percentile_disc — spec/design/aggregates.md §13); nil for an
	// ordinary call. The parenthesized Args are the per-group direct argument (the percentile
	// fraction; empty for mode); these keys are the aggregated argument, the value sorted over.
	// Column-only, like the query ORDER BY (the parser keeps the whole list so the resolver can
	// reject a second key, 42883).
	WithinGroup []orderKey
	// AggOrder is the in-aggregate ORDER BY keys when the argument list ends in one
	// (json_agg(x ORDER BY y DESC) — spec/design/aggregates.md §22, grammar.md §17): the order the
	// aggregate's input rows are folded in. General-expression keys with the ordinary ASC/DESC /
	// NULLS FIRST|LAST / COLLATE suffix; a bare integer is a constant, not an ordinal (PostgreSQL).
	// nil for every other call.
	AggOrder []orderKey
}

// InExpr is `Lhs IN (List)` / `Lhs NOT IN (List)` — membership over a non-empty value list
// (spec/design/grammar.md §20). Desugared at resolve into the OR-chain PostgreSQL defines it
// as (`x IN (a,b)` is `x = a OR x = b`; NOT IN is its negation), inheriting the three-valued
// NULL semantics and per-element operand typing from `=`/OR/NOT. The parser guarantees List is
// non-empty (`IN ()` is 42601).
type inExpr struct {
	Lhs     exprNode
	List    []exprNode
	Negated bool
}

// BetweenExpr is `Lhs BETWEEN Lo AND Hi` / `Lhs NOT BETWEEN Lo AND Hi` — a range test
// (spec/design/grammar.md §21). Desugared at resolve into `Lhs >= Lo AND Lhs <= Hi` (NOT
// BETWEEN negates), inheriting the three-valued NULL semantics from the comparisons and the
// Kleene AND. The bounds parse at the additive level so the structural `AND` is not the
// logical connective.
type betweenExpr struct {
	Lhs     exprNode
	Lo      exprNode
	Hi      exprNode
	Negated bool
}

// LikeExpr is `Lhs LIKE Rhs` / `Lhs NOT LIKE Rhs` — a text pattern match (spec/design/grammar.md
// §22). `%` matches any run of characters, `_` one code point, with the default `\` escape. Both
// operands must be text; NULL propagates. A genuine operator (not desugared) with a hand-written
// matcher. Negated carries the NOT keyword; Insensitive carries ILIKE (case-insensitive matching,
// both sides simple-lowercased under the casing regime — collation.md §16).
type likeExpr struct {
	Lhs         exprNode
	Rhs         exprNode
	Negated     bool
	Insensitive bool
}

// RegexExpr is `Lhs ~ Rhs` / `~*` / `!~` / `!~*` — a regular-expression match (grammar.md §22b,
// regex.md). jed's own RE2-able flavor (not PostgreSQL-compatible), matched by a hand-written
// linear-time Pike VM. UNANCHORED (matches a substring). Both operands must be text; NULL
// propagates. Negated carries `!~`/`!~*`; Insensitive carries `~*`/`!~*` (case-insensitive, both
// sides simple-lowercased like ILIKE — collation.md §16).
type regexExpr struct {
	Lhs         exprNode
	Rhs         exprNode
	Negated     bool
	Insensitive bool
	// Similar marks SIMILAR TO (grammar.md §22c): Rhs is the desugared similar_to_escape(p [, e])
	// call, and the pattern compiles in the dot-all mode (regex.md §8f).
	Similar bool
}

// CaseExpr is a CASE expression (spec/design/grammar.md §23). Searched form: Operand is nil and
// each When.Cond must be boolean. Simple form: Operand is non-nil and each branch matches when
// `Operand = When.Cond`. Whens has ≥1 entry. Els is the ELSE result, or nil for an implicit
// `ELSE NULL`. Lazily evaluated: the first TRUE branch wins; result-arm types unify.
type caseExpr struct {
	Operand *exprNode
	Whens   []caseWhen
	Els     *exprNode
}

// CaseWhen is one `WHEN cond THEN result` branch of a CaseExpr (Cond is the searched predicate,
// or the simple form's value compared for equality to the operand).
type caseWhen struct {
	Cond   exprNode
	Result exprNode
	// Pos is the WHEN keyword's character position — a simple CASE's comparison is reported there
	// (spec/design/error-fields.md §10.2); invisible to equality.
	Pos srcPos
}

// OrderKey is one ORDER BY sort key, in one of three modes resolved at parse time
// (spec/design/grammar.md §10): an output-column ordinal (Ordinal != nil), a general expression
// (Expr != nil), or a column reference (Qualifier/Column, the fast path that keeps PK-scan elision).
// Plus a sort direction and a resolved NULL placement. NullsFirst is resolved at parse time — an
// explicit NULLS FIRST|LAST, else the direction default (Descending: ASC -> last, DESC -> first, the
// PostgreSQL model where NULL is the largest value) — and is applied independently of the
// Descending value flip.
type orderKey struct {
	// Ordinal is an output-column ordinal (`ORDER BY 1`): non-nil is the 1-based position of a
	// select-list item (resolved by position, the value validated as 42P10 if out of range —
	// grammar.md §10), and then Expr/Qualifier/Column are unused. An optional leading `-` is folded
	// in, so a negative position reaches 42P10, not a syntax error. Ordinals are parsed only in the
	// query / set-operation ORDER BY, never in WITHIN GROUP.
	Ordinal *int64
	// Expr is a general-expression key (`ORDER BY a + 1`): non-nil is the key expression, evaluated
	// per row and sorted by the computed value (grammar.md §10); Ordinal/Qualifier/Column are then
	// unused. The parser sets this only when the key is neither a bare ordinal nor a bare (optionally
	// COLLATE-wrapped) column reference, so a column key still takes the fast path below.
	Expr *exprNode
	// Qualifier is an optional relation qualifier (`ORDER BY t.a`); "" is a bare column. Used only by
	// a column-reference key (Ordinal and Expr both unset).
	Qualifier string
	Column    string
	// Pos is the column-reference or ordinal key's character position (spec/design/error-fields.md
	// §10.2).
	Pos srcPos
	// Collation is an optional explicit `COLLATE "name"` on this sort key (spec/design/collation.md
	// §1); "" means the column's collation (the database default, C, until slice 1d). A non-C name
	// orders this key by that collation's UCA sort key; an unknown name is 42704, a non-text column
	// with a COLLATE is 42804.
	Collation string
	// CollatePos is that `COLLATE` keyword's character position (error-fields.md §10.2); 0 when
	// Collation is "" or the key came from stored text.
	CollatePos srcPos
	Descending bool
	NullsFirst bool
}

// location is where an ORDER BY key was written (spec/design/error-fields.md §10.2): an expression
// key's location, else the column reference or ordinal.
func (k orderKey) location() srcPos {
	if k.Expr != nil {
		return exprLocation(*k.Expr)
	}
	return k.Pos
}

// WindowOrderKey is one window ORDER BY sort key (spec/design/window.md §3/§5.1). Unlike the query
// OrderKey (column references only), a window sort key is a general expression (`ORDER BY a + b`,
// `ORDER BY sum(x)` in a grouped query) — the deferred general-expression-key follow-on. A bare
// column is resolved to its row slot directly (unchanged); a compound expression is materialized
// into a synthetic window-key column before the window stage. Collation / Descending / NullsFirst
// carry the same meaning as OrderKey (the latter resolved at parse).
type windowOrderKey struct {
	Expr exprNode
	// Collation is an explicit `COLLATE "name"` on this key; "" means the key expression's (text)
	// collation. A COLLATE on a non-text key is 42804; an unknown name is 42704.
	Collation  string
	Descending bool
	NullsFirst bool
}

// WindowDef is a window definition — the body of an OVER (...) clause (spec/design/window.md §3).
// Carries an optional base-window name, PARTITION BY, ORDER BY, and a frame clause. Both Partition
// and Order are general expressions (`PARTITION BY a + b`, `ORDER BY a % 2`, `ORDER BY sum(x)` in a
// grouped query — spec/design/window.md §5.1); a bare column resolves to its row slot directly, a
// compound expression is materialized into a synthetic window-key column before the window stage.
//
// Base is an optional leading base-window name (`OVER (w ORDER BY …)`, `WINDOW w2 AS (w …)` — §5):
// the definition extends the named base, inheriting its PARTITION BY (and its ORDER BY if any) and
// supplying its own frame. A resolve-time pass (resolveWindowClause / desugarNamedWindows) merges
// the base in and clears Base to "", so every definition is inline (Base == "") at the window stage.
type windowDef struct {
	Base      string
	Partition []exprNode
	Order     []windowOrderKey
	Frame     *windowFrame
}

// WindowFrame is a window frame clause (spec/design/window.md §6).
type windowFrame struct {
	Mode    frameMode
	Start   frameBound
	End     frameBound
	Exclude frameExclusion
}

// FrameExclusion is the EXCLUDE clause (spec/design/window.md §6): which rows to drop from the
// computed [lo, hi) frame, per current row. FrameExcludeNoOthers (the default / no EXCLUDE) drops
// nothing.
type frameExclusion int

const (
	// FrameExcludeNoOthers drops nothing (EXCLUDE NO OTHERS / no clause).
	frameExcludeNoOthers frameExclusion = iota
	// FrameExcludeCurrentRow drops the current row.
	frameExcludeCurrentRow
	// FrameExcludeGroup drops the current row's whole peer group.
	frameExcludeGroup
	// FrameExcludeTies drops the current row's peers but not the row itself.
	frameExcludeTies
)

// FrameMode is the frame unit: ROWS, RANGE, or GROUPS. S4 supports ROWS only.
type frameMode int

const (
	// FrameRows is a physical-row frame (ROWS).
	frameRows frameMode = iota
	// FrameRange is a value-range frame (RANGE) — parsed, deferred 0A000.
	frameRange
	// FrameGroups is a peer-group frame (GROUPS) — parsed, deferred 0A000.
	frameGroups
)

// FrameBoundKind distinguishes the five frame-boundary forms.
type frameBoundKind int

const (
	// FrameUnboundedPreceding is UNBOUNDED PRECEDING.
	frameUnboundedPreceding frameBoundKind = iota
	// FramePreceding is `expr PRECEDING`; Offset carries the offset expression.
	framePreceding
	// FrameCurrentRow is CURRENT ROW.
	frameCurrentRow
	// FrameFollowing is `expr FOLLOWING`; Offset carries the offset expression.
	frameFollowing
	// FrameUnboundedFollowing is UNBOUNDED FOLLOWING.
	frameUnboundedFollowing
)

// FrameBound is one frame boundary. Offset carries the offset expression for FramePreceding /
// FrameFollowing (a non-negative integer in ROWS/GROUPS; a value offset in RANGE), nil otherwise.
type frameBound struct {
	Kind   frameBoundKind
	Offset exprNode
}

// LiteralKind distinguishes the literal forms.
type literalKind int

const (
	// LiteralNull is the NULL literal.
	literalNull literalKind = iota
	// LiteralInt is an integer literal.
	literalInt
	// LiteralBool is a boolean literal (TRUE / FALSE).
	literalBool
	// LiteralText is a single-quoted text literal (Str holds the decoded content). Its
	// type is always text (collation C); it does not adapt to context like an integer
	// literal does (spec/design/types.md §11).
	literalText
	// LiteralDecimal is a decimal literal (Dec holds the constructed value, sign folded). An
	// untyped decimal constant that adapts to context; caps are checked at resolve
	// (spec/design/grammar.md §14, decimal.md §6).
	literalDecimal
)

// Literal is a literal value as written in SQL. A bare integer literal is an *untyped
// constant* that adapts to its context — the target column on INSERT/UPDATE, a sibling
// operand, the compared column in a WHERE predicate — and traps 22003 if it does not
// fit; with no context it defaults to i64 (spec/design/types.md §6). A boolean
// literal is expression-only this slice (it cannot be stored).
type literal struct {
	Kind literalKind
	Int  int64
	Bool bool
	Str  string  // LiteralText
	Dec  Decimal // LiteralDecimal
}
