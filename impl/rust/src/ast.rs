//! Abstract syntax for the step-1 SQL surface. Boring, explicit shapes
//! (CLAUDE.md §10); the hand-written parser produces these.

use crate::decimal::Decimal;

/// A parsed top-level statement.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum Statement {
    Analyze(Analyze),
    CreateTable(CreateTable),
    DropTable(DropTable),
    AlterTable(AlterTable),
    CreateIndex(CreateIndex),
    DropIndex(DropIndex),
    /// `REINDEX` (spec/design/indexes.md §10).
    Reindex(Reindex),
    CreateType(CreateType),
    /// `ALTER TYPE name ADD VALUE …` (spec/design/enum.md §1.1).
    AlterType(AlterType),
    DropType(DropType),
    /// `CREATE DOMAIN` / `ALTER DOMAIN` / `DROP DOMAIN` (spec/design/domain.md).
    CreateDomain(CreateDomain),
    AlterDomain(AlterDomain),
    DropDomain(DropDomain),
    /// `CREATE [OR REPLACE] FUNCTION … LANGUAGE internal AS 'kernel'` / `DROP FUNCTION` /
    /// `ALTER FUNCTION … RENAME TO` (builtin-registration.md D12; grammar.md §62).
    CreateFunction(CreateFunction),
    DropFunction(DropFunction),
    AlterFunction(AlterFunction),
    /// `CREATE OPERATOR` / `DROP OPERATOR`, `CREATE AGGREGATE` / `DROP AGGREGATE` and `CREATE CAST`
    /// / `DROP CAST` (builtin-registration.md D12 item 7, step D12b; grammar.md §63).
    CreateOperator(CreateOperator),
    DropOperator(DropOperator),
    CreateAggregate(CreateAggregate),
    DropAggregate(DropAggregate),
    CreateCast(CreateCast),
    DropCast(DropCast),
    CreateSequence(CreateSequence),
    AlterSequence(AlterSequence),
    DropSequence(DropSequence),
    /// `CREATE VIEW` (spec/design/views.md §1).
    CreateView(CreateView),
    /// `DROP VIEW` (spec/design/views.md §1).
    DropView(DropView),
    /// `ALTER VIEW … RENAME` (spec/design/views.md §7.1).
    AlterView(AlterView),
    /// `REFRESH MATERIALIZED VIEW` (spec/design/materialized-views.md §3.2).
    RefreshMatView(RefreshMatView),
    Insert(Insert),
    Select(Select),
    /// A set operation (`UNION`/`INTERSECT`/`EXCEPT`) combining two query expressions
    /// (spec/design/grammar.md §25). A lone `SELECT` stays `Statement::Select` — this variant
    /// appears only when at least one set operator is present, so the plain-query path and the
    /// host API are untouched.
    SetOp(SetOp),
    /// A query prefixed by a `WITH` clause defining one or more common table expressions
    /// (spec/design/cte.md). Appears only when a `WITH` is present; a plain query stays
    /// `Select`/`SetOp`, so the host API and the no-CTE paths are untouched.
    With(WithQuery),
    Update(Update),
    Delete(Delete),
    /// `MERGE INTO … USING … ON … WHEN …` (spec/design/merge.md), and a joined `UPDATE … FROM` /
    /// `DELETE … USING` (spec/design/grammar.md §64) — see [`Merge::origin`].
    Merge(Merge),
    /// `TRUNCATE` (spec/design/grammar.md §65).
    Truncate(Truncate),
    /// `EXPLAIN [ANALYZE] <statement>` — render the planner's chosen plan for the inner statement
    /// instead of running it (spec/design/explain.md). `inner` is the wrapped statement, restricted
    /// by the parser to a query (`SELECT` / set operation / `WITH`, including writable `WITH`) or DML
    /// (`INSERT` / `UPDATE` / `DELETE`) — never DDL, transaction control, or a nested `EXPLAIN`.
    /// `analyze` true ⇒ EXPLAIN ANALYZE: the inner statement is executed and its actual accrued cost
    /// + row count reported on an `Analyze` root; false ⇒ the plan is rendered without executing the
    /// inner. Boxed to keep `Statement` small (the `With`/`SetOp` precedent).
    Explain {
        analyze: bool,
        verbose: bool,
        costs: bool,
        lane: bool,
        inner: Box<Statement>,
    },
    /// `BEGIN [TRANSACTION|WORK] [READ ONLY|READ WRITE]` / `START TRANSACTION [...]` — open an
    /// explicit transaction block (spec/design/grammar.md §27). `writable` is the *requested*
    /// access mode: `Some(true)` READ WRITE, `Some(false)` READ ONLY, `None` unspecified —
    /// which defaults to READ WRITE on a normal handle and READ ONLY on a read-only handle
    /// (api.md §2.1; a write inside a READ ONLY block → 25006). A nested `BEGIN` is 25001
    /// (transactions.md §4.2).
    Begin {
        writable: Option<bool>,
    },
    /// `COMMIT [TRANSACTION|WORK]` / `END [...]` — publish the open block durably and return to
    /// autocommit; a `COMMIT` with no open block is a no-op success (transactions.md §4.2).
    Commit,
    /// `ROLLBACK [TRANSACTION|WORK]` — discard the open block's working set and return to
    /// autocommit; a `ROLLBACK` with no open block is a no-op success (transactions.md §4.2).
    Rollback,
    /// `SAVEPOINT name` / `RELEASE [SAVEPOINT] name` / `ROLLBACK [TRANSACTION|WORK] TO [SAVEPOINT]
    /// name` — a savepoint inside an explicit block (spec/design/transactions.md §11, grammar.md
    /// §27). `name` is the identifier (folded unless quoted). Outside a block every form is 25P01.
    Savepoint {
        op: SavepointOp,
        name: String,
    },
}

impl Statement {
    /// Whether this is a transaction-control statement (`BEGIN` / `COMMIT` / `ROLLBACK` / a savepoint
    /// statement) — the statements that change the block state rather than read or write data.
    pub(crate) fn is_transaction_control(&self) -> bool {
        matches!(
            self,
            Statement::Begin { .. }
                | Statement::Commit
                | Statement::Rollback
                | Statement::Savepoint { .. }
        )
    }
}

/// Which savepoint statement a [`Statement::Savepoint`] is (spec/design/transactions.md §11).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum SavepointOp {
    /// `SAVEPOINT name` — mark the block's current state under `name`.
    Define,
    /// `RELEASE [SAVEPOINT] name` — forget the newest savepoint named `name` and every later one,
    /// keeping their changes.
    Release,
    /// `ROLLBACK … TO [SAVEPOINT] name` — restore the state the newest savepoint named `name` marked,
    /// destroying every later savepoint but keeping that one; clears a failed block.
    RollbackTo,
}

/// `ANALYZE table [(column, ...)]` (spec/design/statistics.md). An empty `columns` vector means all
/// columns. ANALYZE is a transactional write even though it only derives catalog statistics from
/// existing rows.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Analyze {
    pub name: String,
    pub db: Option<String>,
    pub columns: Vec<String>,
}

/// `ALTER TABLE` slices 1-5 (spec/design/alter.md): one standalone rename or a comma-separated
/// mixed action list. The parser guarantees rename/actions are never mixed.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct AlterTable {
    pub name: String,
    pub db: Option<String>,
    pub if_exists: bool,
    pub action: AlterTableAction,
}

#[derive(Clone, PartialEq, Eq, Debug)]
pub enum AlterTableAction {
    RenameTable(String),
    RenameColumn { old: String, new: String },
    RenameConstraint { old: String, new: String },
    Actions(Vec<AlterTableEdit>),
}

#[derive(Clone, PartialEq, Eq, Debug)]
pub enum AlterTableEdit {
    AddColumn {
        column: ColumnDef,
        checks: Vec<CheckDef>,
        uniques: Vec<UniqueDef>,
        foreign_keys: Vec<ForeignKeyDef>,
        if_not_exists: bool,
    },
    DropColumn {
        name: String,
        if_exists: bool,
        cascade: bool,
    },
    AlterColumn(AlterColumnAction),
    AddPrimaryKey(Vec<String>),
    DropPrimaryKey {
        cascade: bool,
    },
    AddConstraint(AlterConstraintDef),
    DropConstraint {
        name: String,
        if_exists: bool,
        cascade: bool,
    },
}

#[derive(Clone, PartialEq, Eq, Debug)]
pub enum AlterConstraintDef {
    Check(CheckDef),
    Unique(UniqueDef),
    ForeignKey(ForeignKeyDef),
    Exclude(ExcludeDef),
}

#[derive(Clone, PartialEq, Eq, Debug)]
pub struct AlterColumnAction {
    pub column: String,
    pub action: AlterColumnKind,
}

#[derive(Clone, PartialEq, Eq, Debug)]
pub enum AlterColumnKind {
    SetDefault(DefaultDef),
    DropDefault,
    SetNotNull,
    DropNotNull,
    SetType {
        type_name: String,
        type_mod: Option<TypeMod>,
        using: Option<Expr>,
    },
    /// `ADD GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY [( seq_options )]` (alter.md §2.8): make an
    /// existing NOT NULL, default-less integer column an identity column with a new owned sequence.
    AddIdentity(IdentitySpec),
    /// One or more of `SET GENERATED { ALWAYS | BY DEFAULT }`, `SET <sequence_option>`, and
    /// `RESTART [[WITH] n]` on an identity column (alter.md §2.8). `generated` is `Some(true)` for
    /// ALWAYS, `Some(false)` for BY DEFAULT; `options`/`restart` edit the owned sequence exactly as
    /// `ALTER SEQUENCE` does, with the column type as the sequence type.
    SetIdentity {
        generated: Option<bool>,
        options: SeqOptions,
        restart: Option<Option<i64>>,
    },
    /// `DROP IDENTITY [IF EXISTS]` (alter.md §2.8): drop the owned sequence and the synthesized
    /// default; the column stays NOT NULL.
    DropIdentity {
        if_exists: bool,
    },
    /// `DROP EXPRESSION [IF EXISTS]` (spec/design/generated-columns.md §6.2): turn a stored generated
    /// column into an ordinary column that keeps its values (55000 on a non-generated column unless
    /// IF EXISTS).
    DropExpression {
        if_exists: bool,
    },
    /// `SET EXPRESSION AS ( expr )` (spec/design/generated-columns.md §6.3): the new generation
    /// expression and its re-rendered token text (the persisted form).
    SetExpression {
        expr: Expr,
        text: String,
    },
}

#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateTable {
    pub name: String,
    /// Whether `TEMP` / `TEMPORARY` preceded `TABLE` — a session-local temporary table
    /// (spec/design/temp-tables.md). A temp table makes ZERO writes to the database file (it lives
    /// outside the serialized `Snapshot`) and is dropped at session close. Its DDL is gated by
    /// `allow_temp_ddl` rather than `allow_ddl` (temp-tables.md §5).
    pub temp: bool,
    /// Whether `IF NOT EXISTS` followed `TABLE` (grammar.md §13): a name already taken in the
    /// target database's relation namespace makes the statement a no-op success instead of 42P07.
    /// The skip happens before any column or constraint work (PostgreSQL's order), so nothing in the
    /// definition is validated or created — not even a `serial` column's owned sequence.
    pub if_not_exists: bool,
    pub columns: Vec<ColumnDef>,
    /// The table-level `PRIMARY KEY (a, b, …)` constraints, each a list of member column
    /// names in key order (spec/design/grammar.md §28). The parser collects every one it
    /// sees; CREATE TABLE's execution resolves them (42703/42701) and rejects more than one
    /// primary key across both forms (42P16) — spec/design/constraints.md §3.
    pub table_pks: Vec<Vec<String>>,
    /// Every `[CONSTRAINT name] CHECK ( expr )` of the statement — column-level and
    /// table-level forms are semantically identical, so both collect here, in **textual
    /// definition order** (it drives validation and naming — spec/design/constraints.md §4).
    /// CREATE TABLE's execution validates each (0A000/42803/42P02/42703/42804) and names
    /// the unnamed ones (42710 on a collision).
    pub checks: Vec<CheckDef>,
    /// Every `[CONSTRAINT name] UNIQUE [(cols)]` of the statement — the column-level form
    /// collects as a one-member list — in **textual definition order** (it drives member
    /// resolution, the dedup/PK fold, and naming — spec/design/constraints.md §5). Each
    /// survivor becomes a unique secondary index (spec/design/indexes.md §8).
    pub uniques: Vec<UniqueDef>,
    /// Every `FOREIGN KEY (cols) REFERENCES …` of the statement — the column-level
    /// `REFERENCES` form collects as a one-member list — in **textual definition order** (it
    /// drives resolution and naming — spec/design/constraints.md §6). CREATE TABLE's execution
    /// resolves each (42703/42701/42P01/42830/42804), stores its referential actions, and
    /// names the unnamed ones (42710).
    pub foreign_keys: Vec<ForeignKeyDef>,
    /// Every table-level `[CONSTRAINT name] EXCLUDE [USING gist] (col WITH op [, …])` of the
    /// statement, in **textual definition order** (spec/design/gist.md §7). CREATE TABLE's execution
    /// resolves each element (42703/42701/42704/0A000), builds the backing multi-column GiST index,
    /// and names the unnamed ones (42P07/42710).
    pub excludes: Vec<ExcludeDef>,
    /// The optional database qualifier `db.table` written before the table name
    /// (spec/design/attached-databases.md §3, Slice 1b): `main` (the persistent image), `temp` (the
    /// session-local domain), or a host-attached database name — else 42P01. `None` for a bare name
    /// (the implicit scope: temp if `temp`, else main). Creating INTO an attachment routes the new
    /// table into that attachment's working snapshot at execution (attached-databases.md §6).
    pub db: Option<String>,
    /// The trailing `ON COMMIT { PRESERVE ROWS | DELETE ROWS | DROP }` clause
    /// (spec/design/temp-tables.md §5.1), `None` when absent. Any clause — `PRESERVE ROWS` included —
    /// on a table that is not temporary is 42P16 at execution (PostgreSQL's `ONCOMMIT_NOOP`).
    pub on_commit: Option<crate::catalog::OnCommit>,
    /// `CREATE TABLE … AS query` (spec/design/create-table-as.md): the table's columns come from the
    /// query's output and its rows from running it. `None` for the column-definition form; when
    /// `Some`, `columns` and every constraint list are empty.
    pub as_query: Option<Box<CreateTableAs>>,
}

/// The `[( col [, …] )] AS query [WITH [NO] DATA]` part of a `CREATE TABLE … AS`
/// (spec/design/create-table-as.md §1).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateTableAs {
    /// The optional column-name list. It renames the query's output columns left to right; a
    /// shorter list leaves the rest with their query names, a longer one is 42601.
    pub column_names: Option<Vec<String>>,
    /// The query (`subquery_expr`): a `SELECT`, `VALUES`, set operation, or nested `WITH`.
    pub query: QueryExpr,
    /// `false` for `WITH NO DATA`: the table is created empty and the query is never run.
    pub with_data: bool,
}

/// A referential action for `ON DELETE` / `ON UPDATE` (spec/design/constraints.md §6.6).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum RefAction {
    NoAction,
    Restrict,
    Cascade,
    SetNull,
    SetDefault,
}

/// One parsed `FOREIGN KEY` / `REFERENCES` constraint (spec/design/grammar.md §43): the optional
/// explicit `CONSTRAINT` name, the local (referencing) column names in list order, the referenced
/// (parent) table name, the optional referenced column names (`None` = the parent's primary key),
/// the match type (`MATCH FULL` vs the default `MATCH SIMPLE`), and the `ON DELETE` / `ON UPDATE`
/// actions. Execution resolves it
/// (42703/42701/42P01/42830/42804) and names the unnamed ones (42710) — spec/design/constraints.md
/// §6.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ForeignKeyDef {
    pub name: Option<String>,
    pub columns: Vec<String>,
    /// The optional database qualifier on the parent (attached-databases.md §4).
    pub ref_db: Option<String>,
    pub ref_table: String,
    pub ref_columns: Option<Vec<String>>,
    pub match_full: bool,
    pub on_delete: RefAction,
    pub on_update: RefAction,
}

/// One parsed `UNIQUE` constraint (spec/design/grammar.md §31): the optional explicit
/// `CONSTRAINT` name (it names the backing index) and the member column names in list
/// order. Execution resolves the members (42703/42701/0A000) and names the index
/// (42P07/42710) — spec/design/constraints.md §5.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct UniqueDef {
    pub name: Option<String>,
    pub columns: Vec<String>,
}

/// One parsed `EXCLUDE` constraint (spec/design/gist.md §7, grammar.md): the optional explicit
/// `CONSTRAINT` name (it names the backing index), an optional `USING <method>` (`btree` — the
/// PostgreSQL default — or `gist`; anything else is 42704 at execution), the `(column, operator)`
/// element list in declaration order, and the optional `WHERE (predicate)` of the partial form
/// (gist.md §7.1). Each operand is a bare column name; the operator is the `WITH` operator's source
/// text. Execution resolves the columns + operators (42703/42701/42704/42809/0A000), creates the
/// backing index (a multi-column GiST index, or an ordered B-tree for `USING btree` — §7.2), and
/// names the unnamed ones.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ExcludeDef {
    pub name: Option<String>,
    pub using: Option<String>,
    /// The elements, in declaration order.
    pub elements: Vec<ExcludeElementDef>,
    /// The partial form's `WHERE (predicate)` (gist.md §7.1): the inner expression and its
    /// canonical text, stored like a partial index's predicate (indexes.md §9).
    pub predicate: Option<IndexPredicate>,
}

/// One parsed `(column [opclass] WITH operator)` element of an `EXCLUDE` constraint.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ExcludeElementDef {
    pub column: String,
    /// The element's written operator-class name, PostgreSQL's exclude_element index_elem
    /// opt_qualified_name — accepted only when it names the default opclass the column already
    /// gets, as in CREATE INDEX (host-types.md §7.3).
    pub opclass: Option<String>,
    /// The operator's source text.
    pub op: String,
}

/// One parsed `CHECK` constraint (spec/design/grammar.md §29): the optional explicit
/// `CONSTRAINT` name, the expression, and the expression's persisted text — the source
/// token sequence between the parentheses re-rendered per the closed table in
/// spec/fileformat/format.md "Check-expression text".
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CheckDef {
    pub name: Option<String>,
    pub expr: Expr,
    pub text: String,
}

/// A parsed `DEFAULT <expr>` column constraint (spec/design/constraints.md §2): the default
/// expression and its persisted text (the source token sequence re-rendered per the closed
/// table in spec/fileformat/format.md "Check-expression text", as a `CHECK` is). Execution
/// classifies it: a bare `Expr::Literal` is a constant (pre-evaluated at CREATE TABLE), any
/// other expression is stored as text and evaluated per row at INSERT.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DefaultDef {
    pub expr: Expr,
    pub text: String,
}

/// `DROP TABLE [IF EXISTS] <name> [, …] [CASCADE | RESTRICT]`. Removes one or more tables —
/// their definitions and all their rows — from the catalog. A comma list is dropped
/// two-phase / all-or-nothing (validate every name, then remove); a repeated name is
/// deduplicated (PG-faithful). A missing table without `IF EXISTS` is an error (42P01); with
/// `IF EXISTS` it is a no-op success (PostgreSQL turns the missing-table error into a
/// notice). `IF EXISTS` suppresses only the missing-table error — a name that resolves to
/// a non-table relation (an index) is still the 42809 wrong-object-type error. The trailing
/// keyword picks the FK-dependency mode: `RESTRICT` (default) refuses to drop a table another
/// table's FK references (2BP01); `CASCADE` drops those dependent FK constraints with it. A
/// FK between two tables both in the same statement never blocks. See spec/design/grammar.md §13.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DropTable {
    pub names: Vec<String>,
    pub if_exists: bool,
    pub cascade: bool,
}

/// `CREATE [UNIQUE] INDEX [name] ON <table> ( col [, col]* )` — a secondary index
/// One key element of a `CREATE INDEX` key list (spec/design/indexes.md §1, grammar.md §30).
/// Either a bare column name, or an expression over the table's columns (`lower(email)`,
/// `(a + b)`) carrying its canonical text (the *Check-expression text* form, for persistence
/// and structural planner matching — indexes.md §6) alongside the parsed AST.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum IndexKeyElem {
    Column(String),
    Expr { text: String, expr: Expr },
}

/// (spec/design/indexes.md, grammar.md §30). `name: None` is the unnamed form; the
/// executor derives PostgreSQL's auto-name. A key element is a bare column, a bare function
/// call, or a parenthesized expression (`index_elem`); a column may repeat (PG allows it).
/// Execution validates in PG's order: table 42P01, per element 42703/0A000 (a column key) or
/// the expression-validity codes (42803/42P20/0A000/42P02/42P17/0A000, indexes.md §2), name
/// collision 42P07. A `unique` index additionally verifies the existing rows at build (23505)
/// and enforces uniqueness thereafter (spec/design/indexes.md §8).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateIndex {
    pub name: Option<String>,
    /// `IF NOT EXISTS` (always with a `name` — the grammar requires one): a name already taken in
    /// the relation namespace turns the 42P07 into a no-op success. Checked where the bare form
    /// checks the collision — after every definition check, before the build (indexes.md §1).
    pub if_not_exists: bool,
    pub table: String,
    pub keys: Vec<IndexKeyElem>,
    pub unique: bool,
    /// The `USING <method>` access method as written, or `None` for the default ordered B-tree.
    /// Resolved at execution: `None`/`btree` → B-tree, `gin` → GIN, else 42704 (gin.md §3).
    pub using: Option<String>,
    /// The optional database qualifier on the target table `CREATE INDEX … ON db.table (…)`
    /// (spec/design/attached-databases.md §3, Slice 1b): the index is built ON a table in that
    /// database (`main` / `temp` / a host attachment), and its store is registered into the owning
    /// snapshot. `None` for a bare (implicit-scope) table name.
    pub db: Option<String>,
    /// The optional `WHERE predicate` making the index **partial** (spec/design/indexes.md §9):
    /// only rows whose predicate is TRUE are indexed. `None` for an ordinary (full) index. The
    /// predicate carries its canonical text (persisted, format_version 27) and the parsed AST the
    /// executor re-resolves against the table's columns, as a `CHECK` / expression key does.
    pub predicate: Option<IndexPredicate>,
    /// Each key element's written `ASC`/`DESC` + `NULLS FIRST|LAST` options (spec/design/indexes.md
    /// §10), parallel to `keys`. GIN/GiST reject any written option (`0A000`), so the parser keeps
    /// what was *written*, not just the effective order.
    pub key_orders: Vec<IndexKeyOrderSpec>,
    /// Each key element's written operator-class name (`None` for none), parallel to `keys` —
    /// accepted only when it names the default opclass the key already gets (host-types.md §7.3),
    /// never persisted.
    pub key_opclasses: Vec<Option<String>>,
}

/// The ordering options written after one `CREATE INDEX` key element (indexes.md §11): `desc` is
/// `Some(false)` for `ASC`, `Some(true)` for `DESC`, `None` when omitted; `nulls_first` likewise for
/// `NULLS FIRST` / `NULLS LAST`. The effective order defaults by direction (PostgreSQL: `DESC` ⇒
/// `NULLS FIRST`).
#[derive(Clone, Copy, PartialEq, Eq, Debug, Default)]
pub struct IndexKeyOrderSpec {
    pub desc: Option<bool>,
    pub nulls_first: Option<bool>,
}

impl IndexKeyOrderSpec {
    /// The effective key order: direction as written (default `ASC`), NULL placement as written or
    /// the direction's default.
    pub fn effective(self) -> crate::encoding::KeyOrder {
        let desc = self.desc.unwrap_or(false);
        crate::encoding::KeyOrder {
            desc,
            nulls_first: self.nulls_first.unwrap_or(desc),
        }
    }
}

/// A partial-index predicate (spec/design/indexes.md §9): its persisted canonical text + parsed
/// (unresolved) AST — the write/plan paths re-resolve it against the table per statement, exactly
/// as a `CHECK` is re-resolved (modeled on [`CheckDef`]).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct IndexPredicate {
    pub text: String,
    pub expr: Expr,
}

/// `DROP INDEX [IF EXISTS] [db.]<name> [, …] [CASCADE | RESTRICT]` — remove secondary indexes
/// (spec/design/indexes.md §2, grammar.md §30), all or none. Each name is its database qualifier
/// (`main`, `temp`, or a host attachment — attached-databases.md §3) and the name; unqualified, it
/// resolves in the session's temporary domain, then `main`. Missing → 42704 unless `if_exists`; a
/// table's name → 42809; an unknown database → 42P01. The trailing keyword changes nothing.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DropIndex {
    pub names: Vec<(Option<String>, String)>,
    pub if_exists: bool,
}

/// The object kind a `REINDEX` names (spec/design/indexes.md §10). `SCHEMA` is refused 0A000 by
/// the parser (jed has no schemas), so it has no variant.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum ReindexKind {
    Index,
    Table,
    Database,
    System,
}

/// `REINDEX [(option, …)] {INDEX | TABLE} [CONCURRENTLY] [db.]name` or
/// `REINDEX [(option, …)] {DATABASE | SYSTEM} [CONCURRENTLY] [name]` — rebuild secondary indexes
/// in place from their stored definitions (spec/design/indexes.md §10). `db` is the optional
/// qualifier of an INDEX/TABLE target; `name` is `None` only for a DATABASE/SYSTEM without a
/// name. `concurrently` merges the positional keyword and the option; `verbose` is accepted and
/// has no observable effect (jed has no notice channel).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Reindex {
    pub kind: ReindexKind,
    pub db: Option<String>,
    pub name: Option<String>,
    pub concurrently: bool,
    pub verbose: bool,
}

/// `CREATE TYPE <name> AS ( field type [NOT NULL] [, …] )` — a user-defined composite (row)
/// type (spec/design/composite.md, grammar.md). Execution resolves each field's type (built-in
/// scalar or a previously-defined composite — 42704 if unknown), rejects a duplicate type name
/// (42710), and registers it in the catalog. Named composites only this slice; anonymous
/// `record` is not supported.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateType {
    pub name: String,
    pub fields: Vec<TypeFieldDef>,
    /// `CREATE TYPE name AS ENUM ('label', …)` (spec/design/enum.md §1): the labels in declaration
    /// order (possibly none), or `None` for a composite.
    pub enum_labels: Option<Vec<String>>,
}

/// `ALTER TYPE name ADD VALUE [IF NOT EXISTS] 'label' [BEFORE | AFTER 'neighbor']`
/// (spec/design/enum.md §1.1). Every other `ALTER TYPE` form is `0A000` at parse.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct AlterType {
    pub name: String,
    pub label: String,
    pub if_not_exists: bool,
    /// `Some((true, y))` for `BEFORE 'y'`, `Some((false, y))` for `AFTER 'y'`, `None` to append.
    pub position: Option<(bool, String)>,
}

/// One field of a `CREATE TYPE` definition: its name, its type as written (a built-in scalar
/// alias or a composite type name), an optional `numeric(p,s)` modifier, and an explicit
/// `NOT NULL`. Resolved at execution (mirrors `ColumnDef`).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct TypeFieldDef {
    pub name: String,
    pub type_name: String,
    pub type_mod: Option<TypeMod>,
    pub not_null: bool,
}

/// `DROP TYPE [IF EXISTS] <name> [RESTRICT]` — remove a composite type (spec/design/composite.md
/// §7). RESTRICT (the default and only behavior this slice) fails with 2BP01 if a table column
/// or another composite type still references it; `CASCADE` is `0A000`. A missing type without
/// `IF EXISTS` is 42704.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DropType {
    pub name: String,
    pub if_exists: bool,
    /// `CASCADE`: also drop the views that depend on the type (views.md §6.1).
    pub cascade: bool,
}

/// `CREATE DOMAIN name [AS] base [COLLATE] [DEFAULT expr] [[CONSTRAINT n] NOT NULL | NULL | CHECK
/// (expr)]…` (spec/design/domain.md §1). The parser rejects the purely syntactic conflicts (NULL with
/// NOT NULL, a repeated NOT NULL / DEFAULT / COLLATE); everything else is validated at execution.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateDomain {
    pub name: String,
    /// The base type name as a column definition carries it (`i32`, `posint`, `posint[]`).
    pub type_name: String,
    pub type_pos: SrcPos,
    pub type_mod: Option<TypeMod>,
    pub collation: Option<String>,
    pub default: Option<DefaultDef>,
    /// `Some(name)` when `NOT NULL` was given (`name` its `CONSTRAINT` name, if any).
    pub not_null: Option<Option<String>>,
    /// The `CHECK`s in declaration order.
    pub checks: Vec<CheckDef>,
}

/// One declared parameter of `CREATE FUNCTION`, or one argument type of a function reference
/// (builtin-registration.md D12; grammar.md §62).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct FuncParamDecl {
    /// The parameter's name (`""` for none).
    pub name: String,
    /// The type name as written, without its modifier or `[]`.
    pub type_name: String,
    pub array: bool,
    pub type_pos: SrcPos,
    pub variadic: bool,
    pub default: Option<DefaultDef>,
}

/// `CREATE [OR REPLACE] FUNCTION name (params) RETURNS type LANGUAGE internal AS 'kernel'
/// [facts]` (builtin-registration.md D12 item 2).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateFunction {
    pub name: String,
    pub or_replace: bool,
    pub params: Vec<FuncParamDecl>,
    pub result: String,
    pub result_array: bool,
    pub result_pos: SrcPos,
    /// `RETURNS SETOF type` or `RETURNS TABLE (…)`, whose columns `columns` holds (`None`
    /// otherwise; each a name and a type).
    pub set: bool,
    pub columns: Option<Vec<FuncParamDecl>>,
    /// The `WINDOW` option: a window function, bound to a window kernel.
    pub window: bool,
    /// The `AS` string: the kernel's name.
    pub kernel: String,
    /// The restated facts (`None`: omitted, the kernel's).
    pub volatility: Option<crate::extension::Volatility>,
    pub strict: Option<bool>,
    pub leakproof: Option<bool>,
    pub cost: Option<i64>,
    /// `ROWS n`: a set-returning function's row estimate.
    pub rows: Option<i64>,
}

/// A function named by `DROP FUNCTION` / `ALTER FUNCTION`: a name alone, or a name and its
/// argument types.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct FuncRef {
    pub name: String,
    /// `Some` when an argument list was given (possibly empty).
    pub args: Option<Vec<FuncParamDecl>>,
}

/// `DROP FUNCTION [IF EXISTS] f[(types)], … [CASCADE | RESTRICT]`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DropFunction {
    pub if_exists: bool,
    pub funcs: Vec<FuncRef>,
    pub cascade: bool,
}

/// `ALTER FUNCTION f[(types)] RENAME TO new_name`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct AlterFunction {
    pub func: FuncRef,
    pub new_name: String,
}

/// `CREATE OPERATOR symbol ( … )` (builtin-registration.md D12 item 7; grammar.md §63).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateOperator {
    pub name: String,
    pub function: String,
    pub has_function: bool,
    /// The declared operand types (`None`: not given).
    pub left: Option<FuncParamDecl>,
    pub right: Option<FuncParamDecl>,
    pub commutator: String,
    pub negator: String,
    pub restrict: String,
    pub has_restrict: bool,
}

/// An operator named by its symbol and operand types (`left` `None` for `NONE`).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct OperRef {
    pub name: String,
    pub left: Option<FuncParamDecl>,
    pub right: FuncParamDecl,
}

/// `DROP OPERATOR [IF EXISTS] symbol ( {type | NONE} , type ) [, …] [CASCADE | RESTRICT]`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DropOperator {
    pub if_exists: bool,
    pub ops: Vec<OperRef>,
    pub cascade: bool,
}

/// `CREATE AGGREGATE name ( type, … ) ( SFUNC = f, STYPE = type [, FINALFUNC = f] [, INITCOND =
/// 'text'] )`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateAggregate {
    pub name: String,
    pub args: Vec<FuncParamDecl>,
    /// `name(*)`: no arguments, called as `count(*)` is.
    pub star: bool,
    pub sfunc: String,
    pub stype: Option<FuncParamDecl>,
    pub finalfunc: String,
    pub initcond: Option<String>,
    /// The moving-aggregate implementation (MSFUNC, MINVFUNC, MSTYPE, MFINALFUNC, MINITCOND) and
    /// COMBINEFUNC.
    pub msfunc: String,
    pub minvfunc: String,
    pub mstype: Option<FuncParamDecl>,
    pub mfinalfunc: String,
    pub minitcond: Option<String>,
    pub combinefunc: String,
    /// An ordered-set aggregate's argument list, `name(direct ORDER BY aggregated)`: `args`' first
    /// `num_direct` entries are its direct arguments. `hypothetical` is HYPOTHETICAL, `final_extra`
    /// FINALFUNC_EXTRA (the final function also takes the aggregated arguments, as NULLs).
    pub ordered_set: bool,
    pub num_direct: usize,
    pub hypothetical: bool,
    pub final_extra: bool,
    /// `KERNEL = 'name'`, jed's spelling of an aggregate an engine aggregate kernel computes whole
    /// (builtin-registration.md §8 item 12 (a)); `None` when absent.
    pub kernel: Option<String>,
}

/// `DROP AGGREGATE [IF EXISTS] name ( type, … ) [, …] [CASCADE | RESTRICT]`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DropAggregate {
    pub if_exists: bool,
    pub aggs: Vec<FuncRef>,
    pub cascade: bool,
}

/// `CREATE CAST ( source AS target ) WITH FUNCTION f [ ( type ) ] [AS ASSIGNMENT | AS IMPLICIT]`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateCast {
    pub source: FuncParamDecl,
    pub target: FuncParamDecl,
    pub function: String,
    /// The function's argument types when written.
    pub func_args: Option<Vec<FuncParamDecl>>,
    pub context: crate::host_type::CastContext,
}

/// `DROP CAST [IF EXISTS] ( source AS target ) [CASCADE | RESTRICT]`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DropCast {
    pub if_exists: bool,
    pub source: FuncParamDecl,
    pub target: FuncParamDecl,
    pub cascade: bool,
}

/// One `ALTER DOMAIN` action (spec/design/domain.md §5).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum AlterDomainAction {
    SetDefault(DefaultDef),
    DropDefault,
    SetNotNull,
    DropNotNull,
    /// `ADD [CONSTRAINT n] NOT NULL [NOT VALID]`.
    AddNotNull {
        name: Option<String>,
        not_valid: bool,
    },
    /// `ADD [CONSTRAINT n] CHECK (expr) [NOT VALID]`.
    AddCheck {
        check: CheckDef,
        not_valid: bool,
    },
    DropConstraint {
        name: String,
        if_exists: bool,
    },
    ValidateConstraint(String),
    RenameConstraint {
        from: String,
        to: String,
    },
    RenameTo(String),
}

/// `ALTER DOMAIN name action` (spec/design/domain.md §5).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct AlterDomain {
    pub name: String,
    pub action: AlterDomainAction,
}

/// `DROP DOMAIN [IF EXISTS] name [, …] [CASCADE | RESTRICT]` (spec/design/domain.md §6).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DropDomain {
    pub names: Vec<String>,
    pub if_exists: bool,
    pub cascade: bool,
}

/// The parsed, order-free sequence options shared by `CREATE SEQUENCE` and an IDENTITY column's
/// optional `( seq_options )` (spec/design/sequences.md §13). Each `None` means "use the default"
/// (resolved at execution against the INCREMENT sign); execution validates the set (22023).
#[derive(Clone, PartialEq, Eq, Debug, Default)]
pub struct SeqOptions {
    /// The `AS <type>` value type as written (the raw type name, e.g. `"smallint"` / `"int4"`),
    /// resolved to a `SeqDataType` at execution (spec/design/sequences.md §14); `None` = `bigint`
    /// default. A non-integer type is `22023`. Inside an IDENTITY column's options a set `data_type`
    /// is `42601` (the column type fixes it).
    pub data_type: Option<String>,
    pub increment: Option<i64>,
    /// `Some(Some(v))` = MINVALUE v; `Some(None)` = NO MINVALUE (the type default); `None` = unset.
    pub min_value: Option<Option<i64>>,
    pub max_value: Option<Option<i64>>,
    pub start: Option<i64>,
    pub cache: Option<i64>,
    pub cycle: Option<bool>,
    /// `SEQUENCE NAME name` — valid only inside an identity column's `( … )` options, where it names
    /// the owned sequence instead of the auto-chosen `<table>_<column>_seq` (sequences.md §13.1).
    /// Anywhere else (CREATE / ALTER SEQUENCE) it is 42601, as in PostgreSQL.
    pub sequence_name: Option<String>,
}

/// `CREATE SEQUENCE [IF NOT EXISTS] <name> [options]` — a named, persisted i64 generator
/// (spec/design/sequences.md). Execution validates the option set (22023), rejects a
/// relation-namespace collision (42P07 unless `if_not_exists`), and registers the sequence.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateSequence {
    pub name: String,
    pub if_not_exists: bool,
    pub options: SeqOptions,
}

/// A column's `GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY [( seq_options )]` constraint
/// (spec/design/sequences.md §13). `always` distinguishes ALWAYS (true) from BY DEFAULT (false);
/// `options` tunes the auto-created owned sequence (defaults to the standard ascending i64).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct IdentitySpec {
    pub always: bool,
    pub options: SeqOptions,
}

/// `DROP SEQUENCE [IF EXISTS] <name> [, …] [RESTRICT]` — remove one or more sequences
/// (spec/design/sequences.md §1). A missing sequence without `IF EXISTS` is 42P01; `CASCADE` is
/// `0A000` (RESTRICT is the default and only mode this slice).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DropSequence {
    pub names: Vec<String>,
    pub if_exists: bool,
    /// `CASCADE`: also drop the views that depend on a dropped sequence (views.md §6.1).
    pub cascade: bool,
}

/// `CREATE [OR REPLACE] VIEW [IF NOT EXISTS] [db.]name [(col, …)] AS subquery_expr`
/// (spec/design/views.md §1/§1.2, grammar.md §54). `body` is the canonical token text of the body
/// (format.md *Check-expression text*) — the definition before `*` freezing; the executor parses it
/// again on its own, so every token position the planner trace records is relative to the stored
/// text.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CreateView {
    pub name: String,
    pub db: Option<String>,
    pub or_replace: bool,
    pub if_not_exists: bool,
    pub columns: Option<Vec<String>>,
    pub body: String,
    /// The character positions (spec/design/error-fields.md §10) of the body's tokens in the
    /// statement text, index-aligned with `lex(body)` (its `Eof` gets the position just past the
    /// body), so validating the body reports positions into the text the host wrote. Empty when
    /// the statement was itself stored text.
    pub body_positions: Vec<u32>,
    /// A trailing `WITH [CASCADED | LOCAL] CHECK OPTION` (views.md §15.6); bare `WITH CHECK
    /// OPTION` is `Cascaded`.
    pub check_option: Option<CheckOption>,
    /// `CREATE TEMP | TEMPORARY VIEW` (views.md §10, temp-tables.md §14).
    pub temporary: bool,
    /// The `WITH ( name [= value], … )` view options after the name (views.md §16), unvalidated.
    pub options: Vec<ViewOption>,
    /// `CREATE MATERIALIZED VIEW` (spec/design/materialized-views.md §2).
    pub materialized: bool,
    /// A materialized view's trailing `WITH [NO] DATA` (`true` for `WITH DATA` or none).
    pub with_data: bool,
}

/// `REFRESH MATERIALIZED VIEW [CONCURRENTLY] [db.]name [WITH [NO] DATA]`
/// (spec/design/materialized-views.md §3.2).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct RefreshMatView {
    pub name: String,
    pub db: Option<String>,
    pub concurrently: bool,
    pub with_data: bool,
}

/// One `name [= value]` entry of a view option list (spec/design/views.md §16). The name is folded
/// as an identifier; the value keeps its spelling (a word, a string, or a number), `None` when
/// absent. The executor validates both (22023).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ViewOption {
    pub name: String,
    pub value: Option<String>,
}

/// A view's check option (spec/design/views.md §15.6).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum CheckOption {
    Local,
    Cascaded,
}

/// `DROP VIEW [IF EXISTS] name [, …] [CASCADE | RESTRICT]` (spec/design/views.md §1). Each name may
/// carry a database qualifier. `cascade` also drops every view that depends on a dropped one,
/// transitively, where RESTRICT raises `2BP01` (§6).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct DropView {
    pub names: Vec<(Option<String>, String)>,
    pub if_exists: bool,
    pub cascade: bool,
    /// `DROP MATERIALIZED VIEW` (spec/design/materialized-views.md §9).
    pub materialized: bool,
}

/// `ALTER VIEW [IF EXISTS] [db.]name RENAME …` (spec/design/views.md §7.1). `ALTER TABLE v RENAME …`
/// on a view executes the same rename.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct AlterView {
    pub name: String,
    pub db: Option<String>,
    pub if_exists: bool,
    pub action: AlterViewAction,
    /// `ALTER MATERIALIZED VIEW` (spec/design/materialized-views.md §9).
    pub materialized: bool,
}

#[derive(Clone, PartialEq, Eq, Debug)]
pub enum AlterViewAction {
    /// `RENAME TO new`.
    RenameTo(String),
    /// `RENAME [COLUMN] old TO new`.
    RenameColumn { old: String, new: String },
    /// A comma list of the non-rename actions (views.md §16), applied in order.
    Edits(Vec<ViewEdit>),
}

/// One non-rename `ALTER VIEW` action (spec/design/views.md §16).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum ViewEdit {
    /// `ALTER [COLUMN] c SET DEFAULT expr`.
    SetDefault { column: String, def: DefaultDef },
    /// `ALTER [COLUMN] c DROP DEFAULT`.
    DropDefault { column: String },
    /// `SET ( name [= value], … )`.
    SetOptions(Vec<ViewOption>),
    /// `RESET ( name, … )`.
    ResetOptions(Vec<String>),
}

/// `ALTER SEQUENCE [IF EXISTS] <name> <action>` (spec/design/sequences.md §4/§15). A missing
/// sequence without `IF EXISTS` is 42P01. The two action forms are in `AlterSeqAction`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct AlterSequence {
    pub name: String,
    pub if_exists: bool,
    pub action: AlterSeqAction,
}

/// The two `ALTER SEQUENCE` action forms (spec/design/sequences.md §15).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum AlterSeqAction {
    /// The definition-changing option set: the same order-free `CREATE` options (minus `AS`, which
    /// is 0A000 at execution) plus an interleavable `RESTART`. Only the written options change; the
    /// counter is preserved unless `restart` is given. `restart` is `None` (no `RESTART`),
    /// `Some(None)` (bare `RESTART` → the stored `START`), or `Some(Some(n))` (`RESTART WITH n`).
    /// The parser requires ≥ 1 action (a bare `ALTER SEQUENCE s` is 42601).
    SetOptions {
        options: SeqOptions,
        restart: Option<Option<i64>>,
    },
    /// `RENAME TO <new_name>` — move the catalog key; an owned sequence's owning-column `nextval`
    /// default is rewritten (§15.3). A collision with an existing relation is 42P07.
    Rename(String),
}

#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ColumnDef {
    pub name: String,
    /// The type name as written (canonical or alias); resolved during analysis.
    pub type_name: String,
    /// The type name's character position — an unknown type's `42704` (spec/design/error-fields.md
    /// §10.2); invisible to equality.
    pub type_pos: SrcPos,
    /// An optional parenthesized type modifier, `numeric(p[,s])` — the first parameterized
    /// type. Meaningful only for decimal; validated at resolve (spec/design/grammar.md §14).
    pub type_mod: Option<TypeMod>,
    pub primary_key: bool,
    /// An explicit `NOT NULL` column constraint. A PRIMARY KEY column is implicitly NOT NULL
    /// regardless of this flag; the executor ORs the two (spec/design/constraints.md).
    pub not_null: bool,
    /// An optional `DEFAULT <expr>` — the value for this column when a row omits it (or uses
    /// the `DEFAULT` keyword). A constant literal is pre-evaluated at CREATE TABLE; any other
    /// expression is evaluated per row at INSERT (spec/design/constraints.md §2).
    pub default: Option<DefaultDef>,
    /// An optional `GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY [( opts )]` constraint
    /// (spec/design/sequences.md §13). Desugars like `serial` (an owned sequence + a `nextval`
    /// default + NOT NULL) plus the persisted ALWAYS/BY DEFAULT distinction.
    pub identity: Option<IdentitySpec>,
    /// An optional `GENERATED ALWAYS AS ( expr ) [STORED | VIRTUAL]` clause
    /// (spec/design/generated-columns.md §1): a stored generated column. The kind gate (only
    /// `STORED` is implemented) and the expression's admission run at execution.
    pub generated: Option<GeneratedDef>,
    /// An optional `COLLATE "name"` column modifier (spec/design/collation.md §1) — a quoted,
    /// case-sensitive collation name. Only valid on a `text` column (else 42804); the name must be a
    /// loaded collation or `"C"` (else 42704). Absent ⇒ the column inherits the per-database default
    /// collation. The effective collation is frozen into the column at CREATE TABLE.
    pub collation: Option<String>,
}

/// A column's `GENERATED ALWAYS AS ( expr ) …` clause (spec/design/generated-columns.md §1): the
/// parsed expression, its re-rendered token text (the persisted form, as a `CHECK` persists), and
/// its kind — `STORED`, or `VIRTUAL` (written, or neither keyword: PostgreSQL 18's default).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct GeneratedDef {
    pub expr: Expr,
    pub text: String,
    pub kind: GeneratedKind,
}

/// The storage keyword after a generation expression (spec/design/generated-columns.md §1).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum GeneratedKind {
    Stored,
    /// `VIRTUAL`, or neither keyword (PostgreSQL 18's default — generated-columns.md §1).
    Virtual,
}

/// Preserve the distinction between an integer and a name such as `"123"`
/// until the type reads its arguments (host-types.md §2.5).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum TypeModArg {
    Integer(i64),
    Identifier(String),
}

/// A type's modifier arguments in SQL order (grammar.md §6). An interval
/// qualifier can stand alone or have a single precision after SECOND.
#[derive(Clone, PartialEq, Eq, Debug, Default)]
pub struct TypeMod {
    pub args: Vec<TypeModArg>,
    /// The interval field qualifier's code (1..=13), or 0 for none.
    pub interval_fields: u8,
    /// A host type's typmod already read (spec/design/host-types.md §2.5): the modifier a resolved
    /// type spells back as (a domain's base, a composite field's cast target) when `typmod_in`
    /// cannot be run backwards. Never set by the parser.
    pub host_typmod: Option<i32>,
}

impl TypeMod {
    pub(crate) fn from_integers(args: impl IntoIterator<Item = i64>) -> Self {
        Self {
            args: args.into_iter().map(TypeModArg::Integer).collect(),
            ..Default::default()
        }
    }

    /// Built-in and registered integer readers share this conversion.
    pub(crate) fn integer_args(&self) -> crate::error::Result<Vec<i64>> {
        self.args
            .iter()
            .map(|arg| match arg {
                TypeModArg::Integer(n) => Ok(*n),
                TypeModArg::Identifier(_) => Err(crate::error::EngineError::new(
                    crate::error::SqlState::SyntaxError,
                    "expected an integer type modifier",
                )),
            })
            .collect()
    }

    /// Only stored SQL quotes identifiers.
    pub(crate) fn modifier_text(&self, quote: bool) -> Vec<String> {
        self.args
            .iter()
            .map(|arg| match arg {
                TypeModArg::Integer(n) => n.to_string(),
                TypeModArg::Identifier(name) if quote => crate::parser::quote_identifier(name),
                TypeModArg::Identifier(name) => name.clone(),
            })
            .collect()
    }

    /// The modifier as SQL text after its type name, in persisted-token spacing: `(p)`,
    /// `(p, s)`, ` day to second (3)`.
    pub fn render(&self) -> String {
        let prec = if self.args.is_empty() {
            String::new()
        } else {
            format!("({})", self.modifier_text(true).join(", "))
        };
        match crate::interval::qualifier(self.interval_fields) {
            Some(q) if prec.is_empty() => format!(" {}", q.name),
            Some(q) => format!(" {} {prec}", q.name),
            None => prec,
        }
    }
}

/// `INSERT INTO <table> [(col, ..)] ( DEFAULT VALUES | VALUES (..)[, (..)]* | <query> )`. The
/// rows come from `DEFAULT VALUES`, a `VALUES` list (each value a literal or the `DEFAULT`
/// keyword), or a query — a `SELECT`, set operation, or `WITH`-prefixed query
/// (spec/design/grammar.md §24). An INSERT is two-phase / all-or-nothing — every row is
/// validated before any is stored (spec/design/grammar.md §12).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Insert {
    pub table: String,
    /// The target name's character position — the database qualifier's for `db.t`
    /// (spec/design/error-fields.md §10.2).
    pub table_pos: SrcPos,
    /// The optional database qualifier on the target (`INSERT INTO reports.t …`), like
    /// [`TableRef::db`] (spec/design/attached-databases.md §3). `None` = implicit scope.
    pub db: Option<String>,
    /// The optional `AS alias` on the target (`INSERT INTO t AS a …` — spec/design/upsert.md §5,
    /// grammar.md §32). When present it REPLACES the table's name as the target's reference name in
    /// the `ON CONFLICT … DO UPDATE` scope and in `RETURNING`; the bare table name is then no longer
    /// a visible qualifier (42P01). `None` = the target is referred to by its own name.
    pub alias: Option<String>,
    /// An optional explicit column list (`INSERT INTO t (a, c) VALUES ...` / `... SELECT ...`).
    /// `None` is the positional form — every column, in declaration order. Names resolve at
    /// execution time (unknown → 42703, duplicate → 42701); an unlisted column takes its default
    /// else NULL (spec/design/constraints.md §2).
    pub columns: Option<Vec<String>>,
    /// Each `columns` name's character position (spec/design/error-fields.md §10.2), index-aligned;
    /// empty when there is no list or no positions were recorded.
    pub column_pos: Vec<SrcPos>,
    /// The optional `OVERRIDING { SYSTEM | USER } VALUE` clause (spec/design/sequences.md §13),
    /// governing IDENTITY columns. `None` is the default (no override).
    pub overriding: Option<Overriding>,
    /// Where the rows come from: a `VALUES` list or a query (a `SELECT`, set operation, or
    /// `WITH`-prefixed query).
    /// `DEFAULT VALUES` is represented as one empty VALUES row plus `columns = Some([])`.
    pub source: InsertSource,
    /// The optional `ON CONFLICT` clause (UPSERT — spec/design/upsert.md), between the source
    /// and `RETURNING`. `None` = no clause (a conflict traps 23505 as usual).
    pub on_conflict: Option<OnConflict>,
    /// The optional terminal `RETURNING` clause (spec/design/grammar.md §32): project each
    /// stored row, turning the statement into a query result. `None` = no clause.
    pub returning: Option<ReturningClause>,
}

/// The `ON CONFLICT [target] action` clause (spec/design/upsert.md §1).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct OnConflict {
    /// The optional conflict target (the arbiter). `None` is legal only with `DoNothing`
    /// (any uniqueness conflict is then skipped); `DoUpdate` with `None` is 42601.
    pub target: Option<ConflictTarget>,
    /// The optional `WHERE index_predicate` after a `( col, … )` target (upsert.md §2): it lets a
    /// PARTIAL unique index whose predicate it implies be inferred as the arbiter.
    pub index_predicate: Option<Expr>,
    pub action: ConflictAction,
}

/// The arbiter constraint named by an `ON CONFLICT` target (spec/design/upsert.md §2).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum ConflictTarget {
    /// `( col [, ...] )` — index inference: matched as a column SET against a unique index /
    /// the primary key (order-independent; no match → 42P10). Each element may carry the
    /// `COLLATE` / operator-class inference decorations (spec/design/upsert.md §2).
    Columns(Vec<ConflictColumn>),
    /// `ON CONSTRAINT name` — a unique-index name, or the synthesized `<table>_pkey` (miss → 42704).
    Constraint(String),
}

/// One element of an `ON CONFLICT ( … )` inference list (spec/design/upsert.md §2): a column or an
/// expression (spelled like a `CREATE INDEX` key) and PostgreSQL's optional decorations.
/// `ordering` / `nulls` record a written `ASC`/`DESC` / `NULLS FIRST|LAST`, parsed only so
/// resolution can reject them (42P10) in element order.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ConflictColumn {
    /// The column, for a column element (empty for an expression element).
    pub name: String,
    /// The expression, for an expression element (`lower(email)`, `(a + b)`); a parenthesized bare
    /// column (`(a)`) is a column element.
    pub expr: Option<Expr>,
    /// `COLLATE "name"` — the collation the column's index key must use.
    pub collation: Option<String>,
    /// A bare B-tree operator-class name (`text_ops`) the column's index key must use.
    pub opclass: Option<String>,
    pub ordering: bool,
    pub nulls: bool,
}

/// The action an `ON CONFLICT` takes on a conflicting row (spec/design/upsert.md §1).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum ConflictAction {
    /// `DO NOTHING` — skip the offending row.
    DoNothing,
    /// `DO UPDATE SET … [WHERE …]` — update the existing conflicting row. The `excluded`
    /// pseudo-relation (resolved in the executor) names the proposed row.
    DoUpdate {
        assignments: Vec<Assignment>,
        filter: Option<Expr>,
    },
}

/// The INSERT `OVERRIDING { SYSTEM | USER } VALUE` clause (spec/design/sequences.md §13): `System`
/// lets an explicit value land in a `GENERATED ALWAYS` identity column; `User` discards a supplied
/// value for any identity column and uses its sequence instead.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum Overriding {
    System,
    User,
}

/// The source of an INSERT's rows (spec/design/grammar.md §24): a literal `VALUES` list, or a
/// query whose result rows are inserted.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum InsertSource {
    /// `VALUES (..)[, (..)]*` — one or more rows, in statement order; each inner vec is one
    /// row's values in the order of `columns` (or column order when `columns` is `None`).
    /// Always non-empty.
    Values(Vec<Vec<InsertValue>>),
    /// A query — a `SELECT`, a set operation, a parenthesized query, or a `WITH`-prefixed query
    /// (spec/design/grammar.md §24) — whose rows are inserted in its output order. Boxed to keep
    /// `Insert` (and so `Statement`) small, since the query source is the rarer form.
    Query(Box<QueryExpr>),
}

/// One value slot in an INSERT `VALUES` row: a literal, a bind parameter (`$N`, bound at
/// execute time — spec/design/api.md §5), or the `DEFAULT` keyword — which substitutes the
/// target column's declared default (or NULL if it has none). The `DEFAULT` keyword is not
/// reserved (spec/design/grammar.md §3). See spec/design/constraints.md §2.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum InsertValue {
    /// A literal and its character position (spec/design/error-fields.md §10.2).
    Lit(Literal, SrcPos),
    /// A bind parameter `$N` (1-based); typed against the target column at resolve.
    Param(u32),
    Default,
    /// A `ROW(…)` constructor in a VALUES slot (spec/design/composite.md §1) — a composite value
    /// for a composite target column. Fields are themselves `InsertValue`s (a literal, a `$N`, or a
    /// nested `ROW(…)`); `DEFAULT` is not a valid field (only a top-level slot takes a default).
    Row(Vec<InsertValue>),
    /// An `ARRAY[…]` constructor in a VALUES slot (spec/design/array.md §1) — an array value for an
    /// array target column. Elements are themselves `InsertValue`s (a literal or a `$N`).
    Array(Vec<InsertValue>),
    /// Any other top-level slot: a general expression (`1 + 1`, `now()`, `CASE …`, a scalar
    /// subquery — spec/design/grammar.md §16). Resolved against a column-less scope with the target
    /// column's type as the literal hint, then evaluated once per row. Only a top-level slot is a
    /// general expression; `ROW(…)`/`ARRAY[…]` fields keep the literal forms above, and a
    /// constructor holding any other field parses whole as an expression instead.
    Expr(Box<Expr>),
}

/// `UPDATE <table> [[AS] alias] SET <col> = <expr> [, ...] [WHERE <expr>]`; one with a `FROM` list is
/// a [`Merge`] (spec/design/grammar.md §64). Each assignment's
/// right-hand side is evaluated against the *pre-update* row (so `SET a = b, b = a`
/// swaps). Assigning a PRIMARY KEY column re-keys the row — the storage key is recomputed
/// and the row moves (see the executor). The WHERE expression must resolve to boolean.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Update {
    pub table: String,
    /// The target name's character position (spec/design/error-fields.md §10.2).
    pub table_pos: SrcPos,
    /// The optional database qualifier on the target (`UPDATE reports.t SET …`), like
    /// [`TableRef::db`] (spec/design/attached-databases.md §3). `None` = implicit scope.
    pub db: Option<String>,
    /// The optional target alias (`AS` optional — spec/design/grammar.md §64); it replaces the
    /// table's name as the target's qualifier in every clause.
    pub alias: Option<String>,
    pub assignments: Vec<Assignment>,
    pub filter: Option<Expr>,
    /// The optional terminal `RETURNING` clause (spec/design/grammar.md §32): project each
    /// matched row's NEW (post-assignment) values.
    pub returning: Option<ReturningClause>,
    /// Set only on a generated referential action (constraints.md §6.6): the target rows are
    /// gathered by key instead of selected by `filter` (which is then `None`), and an ON UPDATE
    /// CASCADE takes each row's new FK values from its map. The parser never sets it.
    pub fk_target: Option<FkTarget>,
}

/// One `SET <column> = <expr>` clause.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Assignment {
    pub column: String,
    /// The target name's character position (spec/design/error-fields.md §10.2).
    pub pos: SrcPos,
    /// The field of `column` a dotted target names (`SET col.f = …`; the first of several), which is
    /// not supported (spec/design/grammar.md §64).
    pub field: Option<String>,
    /// `true` for the `SET column = DEFAULT` form (standalone UPDATE and ON CONFLICT DO UPDATE).
    /// The `value` field is a parser placeholder in that case and is never resolved.
    pub is_default: bool,
    pub value: Expr,
}

/// `DELETE FROM <table> [[AS] alias] [WHERE <expr>]`; one with a `USING` list is a [`Merge`]
/// (spec/design/grammar.md §64). No WHERE deletes every row; the WHERE expression must resolve to
/// boolean.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Delete {
    pub table: String,
    /// The target name's character position (spec/design/error-fields.md §10.2).
    pub table_pos: SrcPos,
    /// The optional database qualifier on the target (`DELETE FROM reports.t …`), like
    /// [`TableRef::db`] (spec/design/attached-databases.md §3). `None` = implicit scope.
    pub db: Option<String>,
    /// The optional target alias, like [`Update::alias`].
    pub alias: Option<String>,
    pub filter: Option<Expr>,
    /// The optional terminal `RETURNING` clause (spec/design/grammar.md §32): project each
    /// deleted row's OLD values.
    pub returning: Option<ReturningClause>,
    /// Set only on a generated referential action (constraints.md §6.6): the target rows are
    /// gathered by key instead of selected by `filter` (which is then `None`). The parser never
    /// sets it.
    pub fk_target: Option<FkTarget>,
}

/// `MERGE INTO target [[AS] alias] USING source ON condition when_clause+ [RETURNING …]`
/// (spec/design/merge.md). The source is carried as the query `SELECT * FROM source_ref` it is
/// evaluated as (§3), so CTE references, privileges, and planning see an ordinary query.
///
/// It is also a joined `UPDATE … FROM` / `DELETE … USING` (spec/design/grammar.md §64): the MERGE of
/// the FROM list ON its WHERE (TRUE without one) with one unconditional WHEN MATCHED clause.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Merge {
    /// The statement this was written as.
    pub origin: MergeOrigin,
    pub table: String,
    /// The target name's character position (spec/design/error-fields.md §10.2).
    pub table_pos: SrcPos,
    /// The optional database qualifier on the target, like [`Update::db`].
    pub db: Option<String>,
    /// The optional target alias (`AS` optional — merge.md §1); it replaces the table's name as the
    /// target's qualifier.
    pub alias: Option<String>,
    /// `SELECT * FROM source_ref` (merge.md §3).
    pub source: QueryExpr,
    /// The source relation's label: its alias, else its table / view / CTE / function name. `None`
    /// for an unaliased derived table, whose columns are reachable only bare (merge.md §2).
    pub source_label: Option<String>,
    /// The join condition.
    pub on: Expr,
    /// The `WHEN` clauses in written order (at least one).
    pub clauses: Vec<MergeClause>,
    /// The optional terminal `RETURNING` clause (merge.md §7).
    pub returning: Option<ReturningClause>,
}

/// The statement a [`Merge`] was written as. For `Update` and `Delete` (spec/design/grammar.md §64) a
/// target row matched by several source rows is changed once, by the first matched pair; RETURNING
/// `*` lists the target's columns first and `merge_action()` is refused; every label of the source
/// list differs from the target's; and EXPLAIN's root is `Update <table>` / `Delete <table>`.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum MergeOrigin {
    Merge,
    Update,
    Delete,
}

impl MergeOrigin {
    /// The statement's command name.
    pub(crate) fn tag(self) -> &'static str {
        match self {
            MergeOrigin::Merge => "MERGE",
            MergeOrigin::Update => "UPDATE",
            MergeOrigin::Delete => "DELETE",
        }
    }
}

/// `TRUNCATE [TABLE] [ONLY] name [*] [, …] [RESTART IDENTITY | CONTINUE IDENTITY] [CASCADE |
/// RESTRICT]` (spec/design/grammar.md §65). `ONLY` and `*` mean nothing and are not kept.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Truncate {
    /// The listed tables in written order (at least one; a name may repeat).
    pub targets: Vec<TruncateTarget>,
    pub restart_identity: bool,
    pub cascade: bool,
}

/// One listed table of a [`Truncate`].
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct TruncateTarget {
    pub table: String,
    /// The name's character position (spec/design/error-fields.md §10.2).
    pub table_pos: SrcPos,
    /// The optional database qualifier, like [`Update::db`].
    pub db: Option<String>,
}

/// Which joined rows a `WHEN` clause applies to (merge.md §4).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum MergeMatch {
    /// `WHEN MATCHED` — a target row the join condition pairs with a source row.
    Matched,
    /// `WHEN NOT MATCHED [BY TARGET]` — a source row no target row matched.
    NotMatchedByTarget,
    /// `WHEN NOT MATCHED BY SOURCE` — a target row no source row matched.
    NotMatchedBySource,
}

/// One `WHEN [NOT] MATCHED [BY …] [AND condition] THEN action` clause.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct MergeClause {
    pub kind: MergeMatch,
    pub condition: Option<Expr>,
    pub action: MergeAction,
}

/// A `WHEN` clause's action (merge.md §4).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum MergeAction {
    /// `UPDATE SET col = expr | DEFAULT, …`.
    Update(Vec<Assignment>),
    /// `DELETE`.
    Delete,
    /// `INSERT [(cols)] [OVERRIDING …] VALUES (…)` or `DEFAULT VALUES` (`values` empty and
    /// `columns = Some([])`, as for INSERT).
    Insert {
        columns: Option<Vec<String>>,
        column_pos: Vec<SrcPos>,
        overriding: Option<Overriding>,
        values: Vec<MergeValue>,
    },
    /// `DO NOTHING`.
    DoNothing,
}

/// One `INSERT VALUES` slot of a MERGE action: `DEFAULT` or an expression over the source row.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum MergeValue {
    Default,
    Expr(Expr),
}

/// A generated referential action's keyed target (constraints.md §6.6), carried on the internal
/// [`Update`]/[`Delete`] it drives. Shared by reference: equality is identity, and `Debug` elides
/// the batch — it is executor state, never parsed SQL.
#[derive(Clone)]
pub struct FkTarget(pub(crate) std::sync::Arc<crate::executor::FkKeyedTarget>);

impl PartialEq for FkTarget {
    fn eq(&self, other: &Self) -> bool {
        std::sync::Arc::ptr_eq(&self.0, &other.0)
    }
}

impl Eq for FkTarget {}

impl std::fmt::Debug for FkTarget {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("FkTarget")
    }
}

/// A DML `RETURNING` clause. `old_alias` / `new_alias` are the optional PostgreSQL-18
/// `WITH (OLD AS o, NEW AS n)` row-version aliases; aliasing a version hides its standard
/// qualifier (spec/design/grammar.md §32).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct ReturningClause {
    pub old_alias: Option<String>,
    pub new_alias: Option<String>,
    pub items: SelectItems,
}

/// A table reference in a FROM clause: a table name with an optional alias (`orders o`
/// or `orders AS o`). The alias, or the table name when there is none, is the relation's
/// **label** — it qualifies columns (`o.col`) and must be distinct within one query
/// (a self-join needs aliases; a duplicate label is `42712`). See spec/design/grammar.md §15.
///
/// When `args` is `Some`, the reference is instead a **set-returning function** call used as a
/// row source (`generate_series(1, 5)`): `name` is the function name and `args` its argument
/// expressions. The label is then the alias, or the function name when there is none
/// (spec/design/grammar.md §35). `None` = an ordinary base table.
///
/// A `subquery` of `Some(body)` instead marks a **derived table** — a parenthesized subquery used
/// as a relation, `FROM (SELECT …) AS t` (spec/design/grammar.md §42). The alias is then mandatory
/// (the parser enforces 42601), so `name` and `alias` both carry it and `args` is `None`;
/// `column_aliases` is the optional column-rename list (`AS t (a, b)`). On a derived table it
/// renames the body output; on a fixed-shape table function it renames synthetic output columns
/// left-to-right (spec/design/grammar.md §35/§42). A derived table is mechanically an anonymous,
/// always-inlined single-reference CTE — the planner reuses the CTE synthetic-relation seam.
///
/// `values` carries a **VALUES-body** derived table — `FROM (VALUES (e11,…),(e21,…)) AS v(c1,…)`
/// (spec/design/grammar.md §42): a parenthesized `VALUES` list used as a relation, a computed
/// relation of literal rows. It is the FROM-position alternative body to `subquery` (the two are
/// mutually exclusive — at most one is `Some` on a derived table). Each value is a general
/// expression with no FROM sibling in scope (an enclosing query's column correlates; a sibling is
/// visible only when this `TableRef` is marked `lateral`); the rows share arity and the columns'
/// types unify across rows like a set operation.
/// The outer `Vec` is the rows, each inner `Vec` one row's values, left to right.
///
/// `lateral` is set when the FROM item is preceded by the `LATERAL` keyword (spec/design/grammar.md
/// §44): the derived-table body / SRF arguments may then reference columns of the FROM relations
/// that appear BEFORE this one (a dependent / correlated join). It is meaningful only for a derived
/// table or a table function; a table function is *implicitly* lateral, so the planner correlates an
/// SRF's args to the earlier siblings whether or not this flag is set.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct TableRef {
    pub name: String,
    /// The optional database qualifier (`reports.sales` → `db = Some("reports")`, `name = "sales"`),
    /// jed's first multi-part name in table position (spec/design/attached-databases.md §3). `None` =
    /// a bare, implicit-scope name. Only the reserved implicit qualifiers `main` (the file database)
    /// and `temp` (the session-local domain) resolve this slice; any other is 42P01 (Slice 1b adds
    /// host-attached databases). Never set on the function / derived-table alternatives.
    pub db: Option<String>,
    pub alias: Option<String>,
    pub args: Option<Vec<Expr>>,
    /// The parameter names of a table function's arguments in PostgreSQL named notation (`name =>
    /// value`, grammar.md §17), one per argument (`None` for a positional one); `None` when every
    /// argument is positional.
    pub arg_names: Option<Vec<Option<String>>>,
    /// A table function called `name(*)` (`args` is then empty): PostgreSQL's call of name() with
    /// no arguments, which is never a valid table function (42883 or 42809, aggregates.md §5).
    pub star: bool,
    pub subquery: Option<Box<QueryExpr>>,
    pub values: Option<Vec<Vec<Expr>>>,
    pub column_aliases: Option<Vec<String>>,
    /// A FROM-clause **column-definition list** `AS t(col type, …)` (C0, json-table.md §1): the typed
    /// columns a record-returning function (`json[b]_to_record(set)`) declares. Mutually exclusive
    /// with `column_aliases` (a rename-only list). `None` for an ordinary table / fixed-shape SRF.
    pub column_defs: Option<Vec<TypeFieldDef>>,
    /// A `JSON_TABLE(...)` table source (json-table.md §3, T1) — projects a JSON document into a
    /// relation via the `COLUMNS` clause. When `Some`, the other source fields (`name`/`args`/…) are
    /// unused. Implicitly lateral (its `ctx` may reference earlier FROM siblings).
    pub json_table: Option<Box<JsonTable>>,
    pub lateral: bool,
    /// The token positions of a base-table reference (views.md §7): where a stored view body's
    /// rename rewrites edit this FROM item. Meaningful only when parsing a view definition; ignored
    /// (and invisible to AST equality) everywhere else.
    pub pos: TableRefPos,
}

/// The token positions a base-table FROM item occupies in its statement's token stream (views.md
/// §5/§7): the table-name token, the alias identifier token (when aliased), and the `(` / `)` of
/// its column alias list (when present). Recorded by the parser for every base-table reference; the
/// view rewrites use them to edit a stored definition token by token. `depth` is the parser's
/// nesting depth at the item, which a view reference adds its body's depth to (views.md §4.1).
/// Never part of AST equality —
/// two references that differ only in position compare equal, so structural expression matching
/// (GROUP BY keys, index expressions) is unaffected.
#[derive(Clone, Copy, Default, Debug)]
pub struct TableRefPos {
    pub name: usize,
    pub alias: Option<usize>,
    pub list: Option<(usize, usize)>,
    pub depth: usize,
    /// The table name's character position (spec/design/error-fields.md §10.2) — the database
    /// qualifier's for `db.t` — for a `42P01` on this reference.
    pub src: SrcPos,
}

impl PartialEq for TableRefPos {
    fn eq(&self, _: &Self) -> bool {
        true
    }
}

impl Eq for TableRefPos {}

/// The token position of a written `*` / `rel.*` select item (views.md §5): the `*` token for a
/// bare star, the qualifier token for `rel . *` (a three-token span). `None` for a star the parser
/// synthesized (an unparenthesized join group's `SELECT *`) — never frozen. The second field is
/// the same token's character position (error-fields.md §10.2: a scalar subquery's collation is
/// located at its first output column, the `*` or the qualifier for an expanded one). Invisible to
/// AST equality, like [`TableRefPos`].
#[derive(Clone, Copy, Default, Debug)]
pub struct StarPos(pub Option<usize>, pub SrcPos);

impl PartialEq for StarPos {
    fn eq(&self, _: &Self) -> bool {
        true
    }
}

impl Eq for StarPos {}

/// A 1-based **character** position in the statement text the host passed
/// (spec/design/error-fields.md §10), recorded on the AST nodes that name things so a resolution
/// error can carry `Position`. `SrcPos(0)` is "no position" — a parse of stored text, or a node
/// jed synthesized. Invisible to AST equality, like [`TableRefPos`]: `a + b` written twice still
/// matches structurally.
#[derive(Clone, Copy, Default, Debug)]
pub struct SrcPos(pub u32);

impl SrcPos {
    pub const NONE: SrcPos = SrcPos(0);
}

impl PartialEq for SrcPos {
    fn eq(&self, _: &Self) -> bool {
        true
    }
}

impl Eq for SrcPos {}

/// The resolver's verdict on whether a `CAST(x AS t)` is a **no-op** (spec/design/error-fields.md
/// §10.2): PostgreSQL locates a no-op cast at `x` and any other at the `CAST` keyword. Unset until
/// the cast is resolved — the cast is then unlocated. Set through `&Expr` by the resolver, so it
/// is interior-mutable (an atomic, as ASTs can be shared across threads); invisible to AST
/// equality, like [`SrcPos`].
#[derive(Default)]
pub struct CastNoop(std::sync::atomic::AtomicU8);

impl CastNoop {
    // 0 (the default) is unset.
    const NOOP: u8 = 1;
    const CONVERTS: u8 = 2;

    /// Record the resolver's verdict.
    pub fn set(&self, noop: bool) {
        let v = if noop { Self::NOOP } else { Self::CONVERTS };
        self.0.store(v, std::sync::atomic::Ordering::Relaxed);
    }

    /// The recorded verdict, or `None` when the cast was not resolved.
    pub fn get(&self) -> Option<bool> {
        match self.0.load(std::sync::atomic::Ordering::Relaxed) {
            Self::NOOP => Some(true),
            Self::CONVERTS => Some(false),
            _ => None,
        }
    }
}

impl Clone for CastNoop {
    fn clone(&self) -> Self {
        CastNoop(std::sync::atomic::AtomicU8::new(
            self.0.load(std::sync::atomic::Ordering::Relaxed),
        ))
    }
}

impl std::fmt::Debug for CastNoop {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "CastNoop({:?})", self.get())
    }
}

impl PartialEq for CastNoop {
    fn eq(&self, _: &Self) -> bool {
        true
    }
}

impl Eq for CastNoop {}

/// A `JSON_TABLE(ctx, path [AS name] COLUMNS (col, …))` table source (json-table.md §3, T1). The
/// root `path` is evaluated over `ctx` to a sequence of row items; the `COLUMNS` tree projects each
/// item (and, via `NESTED PATH`, child items) into relational columns under the default plan
/// (parent→child LEFT OUTER, sibling NESTED paths UNIONed).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct JsonTable {
    pub ctx: Box<Expr>,
    pub path: Box<Expr>,
    pub passing: Vec<JsonPassing>,
    pub columns: Vec<JtColumn>,
}

/// One `PASSING value [FORMAT JSON] AS name` argument of a SQL/JSON query function or `JSON_TABLE`
/// (json-sql-functions.md §5.4): binds the path variable `$name` to the value.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct JsonPassing {
    pub expr: Expr,
    /// `FORMAT JSON` was written: a character-string value is parsed as JSON text.
    pub format_json: bool,
    /// `FORMAT JSON ENCODING name`: the canonical encoding name (`UTF8`, `UTF16`, or `UTF32`) a
    /// `bytea` value is encoded in (json-sql-functions.md §5.4).
    pub encoding: Option<String>,
    pub name: String,
}

/// One `JSON_TABLE` `COLUMNS` entry (json-table.md §3.3).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum JtColumn {
    /// `name FOR ORDINALITY` — a per-level 1-based row counter (`integer`).
    Ordinality { name: String },
    /// `name type [PATH p] [wrapper] [quotes] [ON EMPTY] [ON ERROR]` — a regular column: evaluate `p`
    /// (default `$.name`) over the current row item and coerce to `type` like JSON_VALUE (scalar) or
    /// JSON_QUERY (json/jsonb).
    Regular {
        name: String,
        type_name: String,
        array: bool,
        path: Option<String>,
        wrapper: JsonWrapper,
        keep_quotes: bool,
        on_empty: Option<JsonBehavior>,
        on_error: Option<JsonBehavior>,
    },
    /// `name type EXISTS [PATH p] [behavior ON ERROR]` — JSON_EXISTS of `p`, coerced to `type`.
    Exists {
        name: String,
        type_name: String,
        array: bool,
        path: Option<String>,
        on_error: Option<JsonOnBehavior>,
    },
    /// `NESTED [PATH] p [AS n] COLUMNS (…)` — recursively expand a child path over the row item.
    Nested {
        path: String,
        columns: Vec<JtColumn>,
    },
}

/// The kind of a join. `Inner` and `Cross` execute this slice; the `Left`/`Right`/`Full`
/// outer kinds parse and are carried in the AST but executing one is a documented `0A000`
/// narrowing (the OUTER family is a fast-follow — spec/design/grammar.md §15).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum JoinKind {
    Inner,
    Cross,
    Left,
    Right,
    Full,
}

/// One `JOIN` step in the left-deep FROM chain: the join kind, the right-hand table
/// reference, and the optional `ON` predicate (`None` for `CROSS JOIN`; `Some(expr)` for
/// the `INNER`/outer kinds, which require an `ON`). See spec/design/grammar.md §15.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct JoinClause {
    pub kind: JoinKind,
    pub table: TableRef,
    pub on: Option<Expr>,
    /// The `USING (col, …)` column list (spec/design/grammar.md §15), mutually exclusive with `on`
    /// (a join has exactly one of `ON`/`USING`, or neither for `CROSS`/comma/`NATURAL`). Each named
    /// column must exist in BOTH sides; the join matches on their equality and the output MERGES
    /// them into a single column (`FULL JOIN ... USING` is a deferred `0A000`). `Some` only for an
    /// explicit `USING` join.
    pub using: Option<Vec<String>>,
    /// `true` for a `NATURAL` join (spec/design/grammar.md §15): the USING column list is DERIVED at
    /// resolution as the column names common to both sides (in left order), then the merge proceeds
    /// exactly like `USING`. With no common column it degenerates to a `CROSS` join. Mutually
    /// exclusive with `on`/`using` (a `NATURAL ... ON`/`USING` is `42601`).
    pub natural: bool,
    /// `true` when this is the implicit `CROSS JOIN` synthesized from a **comma** in the FROM
    /// list (`FROM a, b` — grammar.md §15). The comma binds LOOSER than `JOIN`, so each
    /// comma-separated FROM item is its own ON-resolution segment: a later join's `ON` may not
    /// reference relations in an *earlier* comma item (matching PostgreSQL). This flag marks the
    /// segment boundary; it is otherwise an ordinary `CROSS` join (`kind == Cross`, `on == None`).
    pub comma: bool,
}

#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Select {
    /// `SELECT DISTINCT` — deduplicate the projected output rows (NULL-safe), applied
    /// after ORDER BY and before LIMIT/OFFSET (spec/design/grammar.md §11).
    pub distinct: bool,
    /// `SELECT DISTINCT ON (k, …)` — the ON keys, each classified like an ORDER BY key (ordinal,
    /// column, or expression; ascending, default NULL placement). Non-empty only with `distinct`
    /// set. The planner matches them against the ORDER BY and dedups the sorted rows by them
    /// (spec/design/grammar.md §11.1).
    pub distinct_on: Vec<OrderKey>,
    /// Projected expressions, or `*` for all (`SelectItems::All`).
    pub items: SelectItems,
    /// The first table reference of the FROM clause, or `None` for a FROM-less SELECT —
    /// the select list evaluates over one virtual zero-column row (spec/design/grammar.md §34).
    pub from: Option<TableRef>,
    /// Zero or more left-deep JOINs after `from` (empty = a single-table SELECT; always
    /// empty when `from` is `None` — joins exist only inside a FROM clause).
    /// spec/design/grammar.md §15.
    pub joins: Vec<JoinClause>,
    /// The WHERE expression (must resolve to boolean), if any.
    pub filter: Option<Expr>,
    /// GROUP BY grouping terms — `GroupItem::Set` for plain keys (`GROUP BY a, b` →
    /// `[Set([a]), Set([b])]`) plus the `ROLLUP`/`CUBE`/`GROUPING SETS` forms that expand to
    /// *multiple* grouping sets (spec/design/aggregates.md §12). Empty means no GROUP BY. Every
    /// grouping column is a bare/qualified `Column` (the parser restricts each to `column_ref`).
    pub group_by: Vec<GroupItem>,
    /// The HAVING predicate (a boolean filter over the grouped rows), if any. May reference
    /// aggregates and grouping keys; evaluated after aggregation, before ORDER BY. HAVING makes
    /// a query an aggregate query even with no GROUP BY (spec/design/grammar.md §19).
    pub having: Option<Expr>,
    /// ORDER BY sort keys, applied left to right; empty means no ORDER BY
    /// (spec/design/grammar.md §10).
    pub order_by: Vec<OrderKey>,
    /// `LIMIT n` — cap the result at `n` rows (a non-negative count). Applied after
    /// ORDER BY, before projection (spec/design/grammar.md §9).
    pub limit: Option<RowCount>,
    /// `OFFSET m` — skip the first `m` rows of the result (a non-negative count).
    pub offset: Option<RowCount>,
    /// Named windows from a `WINDOW name AS (definition)` clause (spec/design/window.md §5,
    /// grammar.ebnf `window_clause`), referenced by `OVER name`. Empty when absent. Resolved by a
    /// desugaring pass that rewrites each `OVER name` to its definition before resolution.
    pub windows: Vec<(String, WindowDef)>,
    /// Marks the synthesized body of an UNALIASED parenthesized-join FROM item `(a JOIN b ON …)`
    /// (spec/design/grammar.md §15): a `SELECT *` over the group's join chain whose inner relation
    /// labels stay visible to the enclosing query. Planning appends the join's hidden USING/NATURAL
    /// copies after the star columns and records the inner labels' column positions
    /// (`SelectPlan::group`). Never set by a written SELECT; an aliased group is an ordinary derived
    /// table.
    pub join_group: bool,
    /// Marks the synthesized body of ANY parenthesized-join FROM item, aliased or not
    /// (spec/design/grammar.md §15). PostgreSQL plans such a join in its enclosing FROM's namespace,
    /// so a LATERAL item (or table function) inside it sees the relations to the join's LEFT; the
    /// planner gives the body that view through a lateral fence (`Scope::lateral_view`). Never set
    /// by a written SELECT.
    pub paren_join: bool,
    /// Hidden trailing output items, resolved after the select list (`*` included) and appended
    /// to its outputs. Set only on a recursive CTE's recursive term with a `SEARCH` / `CYCLE`
    /// clause, to carry the self-reference's added columns forward (spec/design/recursive-cte.md
    /// §9). Never set by a written SELECT.
    pub tail: Vec<Expr>,
}

/// A query expression — the operand of a set operation (spec/design/grammar.md §25). Either a
/// single `SELECT` core or a nested set operation, so chains like `a UNION b INTERSECT c` form a
/// tree. Boxed at each arm to keep the recursive type sized.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum QueryExpr {
    Select(Box<Select>),
    SetOp(Box<SetOp>),
    /// A nested `WITH` clause prefixing a query expression, in a subquery / derived-table / CTE-body
    /// position (spec/design/cte.md §7) — as opposed to the top-level [`WithQuery`] (which may prefix
    /// a data-modifying primary). The CTEs are visible only within this node's own body (and to each
    /// other, forward-only), layered over the enclosing statement's visible CTE bindings (cte.md
    /// §7). Boxed to keep the recursive `QueryExpr` type sized.
    With(Box<WithExpr>),
}

/// A nested `WITH … query_expr` (spec/design/cte.md §7): the CTE list `ctes` (forward-only
/// visibility; self-referencing when `recursive`) prefixing the inner query expression `body`. A
/// data-modifying CTE here is rejected at planning (`0A000` — PostgreSQL restricts a DML-`WITH` to
/// the statement top level). Built by the parser wherever a parenthesized query expression is
/// expected; planned into a [`crate::executor`] `QueryPlan::With` that establishes its own CTE
/// scope.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct WithExpr {
    pub ctes: Vec<Cte>,
    pub recursive: bool,
    pub body: Box<QueryExpr>,
}

/// The three set operators (spec/design/grammar.md §25).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum SetOpKind {
    Union,
    Intersect,
    Except,
}

/// A set operation combining two query expressions (spec/design/grammar.md §25). `all` is the
/// `ALL` (multiset) flag — `false` is the deduplicating default. The optional trailing
/// `ORDER BY` / `LIMIT` / `OFFSET` apply to the WHOLE combined result and live on the OUTERMOST
/// node only (an operand carries none — a deferred narrowing); `order_by` keys resolve against
/// the output column names (the left operand's). Precedence is handled by the parser:
/// `INTERSECT` binds tighter than `UNION`/`EXCEPT`, which are left-associative.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct SetOp {
    pub op: SetOpKind,
    pub all: bool,
    pub lhs: QueryExpr,
    pub rhs: QueryExpr,
    /// Trailing ORDER BY over the combined result (empty = none); keys resolve by output name.
    pub order_by: Vec<OrderKey>,
    pub limit: Option<RowCount>,
    pub offset: Option<RowCount>,
}

/// What an `IS [NOT] TRUE | FALSE | UNKNOWN` tests for (spec/design/grammar.md §66).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum BooleanTest {
    True,
    False,
    Unknown,
}

/// A `LIMIT` / `OFFSET` count (spec/design/grammar.md §9): a non-negative integer literal, or a
/// bind parameter `$n` (1-based) typed `i64` and read at plan time from the bound value — NULL is no
/// limit / offset 0, a negative value is 2201W / 2201X.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum RowCount {
    Value(i64),
    Param(u32),
}

/// The body of a CTE, or the `WITH`-prefixed primary statement (spec/design/writable-cte.md): an
/// ordinary query expression, or a **data-modifying** statement (a writable CTE). The
/// data-modifying variants are boxed to keep `CteBody` (and so `WithQuery` / `Statement`) small.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum CteBody {
    Query(QueryExpr),
    Insert(Box<Insert>),
    Update(Box<Update>),
    Delete(Box<Delete>),
    /// A `MERGE` (spec/design/merge.md §1), or a joined UPDATE / DELETE (grammar.md §64).
    Merge(Box<Merge>),
}

impl CteBody {
    /// The query expression, if this body is a plain query — `None` for a data-modifying body.
    /// Used by the recursive-CTE analysis (only a query body can be a recursive `UNION`) and the
    /// pure-query `WITH` path.
    pub fn as_query(&self) -> Option<&QueryExpr> {
        match self {
            CteBody::Query(q) => Some(q),
            _ => None,
        }
    }

    /// Whether this body is a data-modifying statement (an `INSERT`/`UPDATE`/`DELETE`).
    pub fn is_data_modifying(&self) -> bool {
        !matches!(self, CteBody::Query(_))
    }
}

/// One common table expression in a `WITH` list (spec/design/cte.md). A named, statement-local
/// relation backed by a query or (spec/design/writable-cte.md) a data-modifying statement.
/// `columns` is the optional column-rename list (renames the body's output columns left to right;
/// a count mismatch is 42P10). `materialized` is the explicit evaluation hint: `Some(true)` =
/// `MATERIALIZED`, `Some(false)` = `NOT MATERIALIZED`, `None` = PostgreSQL's default (inline a
/// single-reference CTE, materialize a multi-reference one — cost.md §3; a data-modifying CTE is
/// always materialized, the hint inert). The body is a `cte_body`. `search` / `cycle` are a
/// recursive CTE's optional `SEARCH` / `CYCLE` clauses (spec/design/recursive-cte.md §9).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct Cte {
    pub name: String,
    pub columns: Option<Vec<String>>,
    pub materialized: Option<bool>,
    pub body: CteBody,
    pub search: Option<SearchClause>,
    pub cycle: Option<Box<CycleClause>>,
}

/// A recursive CTE's `SEARCH { DEPTH | BREADTH } FIRST BY col, … SET seq_col` clause
/// (spec/design/recursive-cte.md §9): adds the ordering column `set_column` — a `record[]` path
/// for depth-first, a `record` of (depth, cols) for breadth-first. `pos` is the `SEARCH` keyword.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct SearchClause {
    pub breadth_first: bool,
    pub columns: Vec<String>,
    pub set_column: String,
    pub pos: SrcPos,
}

/// A recursive CTE's `CYCLE col, … SET mark_col [TO value DEFAULT default] USING path_col` clause
/// (spec/design/recursive-cte.md §9): adds the cycle mark column and the `record[]` path column,
/// and stops expanding a row whose mark is `value`. `mark_value` / `mark_default` are the written
/// constants (`None` for the `TRUE` / `FALSE` defaults). `pos` is the `CYCLE` keyword.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct CycleClause {
    pub columns: Vec<String>,
    pub mark_column: String,
    pub mark_value: Option<Expr>,
    pub mark_default: Option<Expr>,
    pub path_column: String,
    pub pos: SrcPos,
}

/// A top-level query prefixed by a `WITH` clause (spec/design/cte.md). `ctes` is the non-empty
/// list of common table expressions (each visible to later CTEs and to `body`); `body` is the
/// main query expression. Built only when a `WITH` is present — a plain query stays
/// `Statement::Select`/`Statement::SetOp`, so those paths are untouched (the `SetOp` precedent).
/// `recursive` is the `WITH RECURSIVE` flag (spec/design/recursive-cte.md): a flag on the whole
/// list that ENABLES a CTE to reference itself (lifting the forward-only `42P01`); a CTE that does
/// not reference itself is still an ordinary non-recursive CTE.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct WithQuery {
    pub ctes: Vec<Cte>,
    /// The main statement the CTEs prefix: a query, or (spec/design/writable-cte.md) a
    /// data-modifying `INSERT`/`UPDATE`/`DELETE` primary.
    pub body: CteBody,
    pub recursive: bool,
}

#[derive(Clone, PartialEq, Eq, Debug)]
pub enum SelectItems {
    /// `*` alone — every column; the position of the written `*` (views.md §5).
    All(StarPos),
    /// Select items, one per output column but for the stars (`*`, `t.*`, `(c).*`), which each
    /// expand in place.
    Items(Vec<SelectItem>),
}

/// A `GROUP BY` grouping term (grammar.md §18, spec/design/aggregates.md §12/§15). Most queries use
/// only `Set` with one term each (plain `GROUP BY a, b` parses as `[Set([a]), Set([b])]`); the
/// `ROLLUP`/`CUBE`/`GROUPING SETS` forms produce *multiple* grouping sets the resolver expands and
/// cross-products. Each `Expr` inside is a general grouping term — a bare/qualified column, a
/// select-list ordinal (a bare integer literal), an output alias, or any expression (§15).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum GroupItem {
    /// A single grouping set's column list: a bare column `a` (`Set([a])`), a parenthesized group
    /// `(a, b)` (`Set([a, b])`), or the empty set `()` (`Set([])`).
    Set(Vec<Expr>),
    /// `ROLLUP (g1, …, gn)` — n+1 grouping sets: the prefixes of the column groups, longest first
    /// down to the empty set. Each `gi` is a column group (one or more columns).
    Rollup(Vec<Vec<Expr>>),
    /// `CUBE (g1, …, gn)` — 2^n grouping sets: every subset of the column groups.
    Cube(Vec<Vec<Expr>>),
    /// `GROUPING SETS (e1, …, en)` — the concatenation of each element's expansion; an element may
    /// itself be a `Set`/`Rollup`/`Cube`/nested `GroupingSets`.
    GroupingSets(Vec<GroupItem>),
}

impl GroupItem {
    /// Visit every column `Expr` contained anywhere in this grouping term — used by the analysis
    /// walks that scan a SELECT's expressions (privilege collection, sublink/sequence detection).
    pub fn for_each_expr<'a>(&'a self, f: &mut impl FnMut(&'a Expr)) {
        match self {
            GroupItem::Set(cols) => cols.iter().for_each(&mut *f),
            GroupItem::Rollup(groups) | GroupItem::Cube(groups) => {
                groups.iter().flatten().for_each(&mut *f);
            }
            GroupItem::GroupingSets(elems) => elems.iter().for_each(|e| e.for_each_expr(f)),
        }
    }
}

/// One select-list expression with its optional output-name alias (`expr AS name`).
/// The alias is an output label only — it never enters resolution (spec/design/grammar.md
/// §8). The output name when `alias` is `None` is derived by the resolver: a bare column's
/// canonical name, or the fixed `?column?` for any other expression.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct SelectItem {
    pub expr: Expr,
    pub alias: Option<String>,
}

/// One subscript spec inside an [`Expr::Subscript`] (spec/design/array.md §6): an index `[i]` or a
/// slice `[m:n]`. A slice's lower/upper bound may be omitted (`[:n]`, `[m:]`, `[:]`), defaulting to
/// the array's own lower / upper bound at evaluation.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum SubscriptSpec {
    Index(Expr),
    Slice(Option<Expr>, Option<Expr>),
}

/// A general expression, shared by the SELECT list, WHERE, and UPDATE ... SET. The
/// productions are layered by precedence in the parser (spec/grammar/grammar.ebnf
/// `expr`); this is the flat resulting tree. A comparison/logical/null-test node is
/// boolean-valued; arithmetic and columns/integer-literals are integer-valued.
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum Expr {
    /// A bare column reference and its character position (spec/design/error-fields.md §10.2).
    Column(String, SrcPos),
    /// A qualified column reference `rel.col`, where `rel` is a relation label in the FROM
    /// clause (its alias, else its table name). Resolved against exactly that one relation —
    /// never ambiguous (spec/design/grammar.md §15). Bare `Column` stays the unqualified form.
    QualifiedColumn {
        qualifier: String,
        name: String,
        /// The qualifier's character position (spec/design/error-fields.md §10.2).
        pos: SrcPos,
    },
    /// A literal and its character position (spec/design/error-fields.md §10.2) — the minus sign of a
    /// folded negative number.
    Literal(Literal, SrcPos),
    /// A `ROW(e1, e2, …)` composite constructor (spec/design/composite.md §1). Builds a row value
    /// from the field expressions; `ROW(x)` is a one-field row, `ROW()` the zero-field row. The
    /// bare parenthesized `(a, b)` form is the same row. The position is the `ROW` keyword's (the
    /// `(` of the bare form — spec/design/error-fields.md §10.2).
    Row(Vec<Expr>, SrcPos),
    /// An `ARRAY[e1, e2, …]` array constructor (spec/design/array.md §1). Builds a 1-D array value
    /// from the element expressions, unified to a common element type at resolve; `ARRAY[]` is the
    /// empty array (its element type comes from an enclosing cast/column context). The position is
    /// the `ARRAY` keyword's (spec/design/error-fields.md §10.2).
    Array(Vec<Expr>, SrcPos),
    /// Field selection `(expr).field` (spec/design/composite.md §S4) — the value of one named field
    /// of a composite `base`. The parser produces this for a `.name` postfix on a parenthesized /
    /// `ROW(…)` / cast / qualified-column base; a bare `a.b` stays `QualifiedColumn` and only falls
    /// back to field access at resolve when `a` is no relation but a composite column (the ambiguity
    /// rule — table.column first, then column.field). Field lookup is byte-exact on the folded name; an unknown
    /// field is 42703, a non-composite base 42809.
    FieldAccess {
        base: Box<Expr>,
        field: String,
    },
    /// Whole-row expansion `(expr).*` (spec/design/composite.md §S4) — expands a composite `base`
    /// into one output column per field, in declaration order. Valid only in a SELECT/RETURNING
    /// projection list (where `*` expands); in any scalar expression position it is 42601.
    FieldStar {
        base: Box<Expr>,
        /// The `*` token's position (views.md §5); invisible to equality.
        pos: StarPos,
    },
    /// A bare `*` beside other select items (`SELECT *, a + 1`, spec/design/grammar.md §8): every
    /// column, expanded in place. A `*` that is the whole list is [`SelectItems::All`]. Valid only in
    /// a SELECT/RETURNING projection list.
    Star(StarPos),
    /// Whole-relation expansion `t.*` (spec/design/grammar.md §15) — expands the FROM relation
    /// labeled `qualifier` into one output column per column, in catalog order. Like bare `*` but
    /// for a single named relation, and (unlike bare `*`) MIXABLE with other select items
    /// (`SELECT t.*, u.x`). Valid only in a SELECT/RETURNING projection list; in any scalar
    /// expression position it is 42601. An unknown qualifier is 42P01. Distinct from the composite
    /// `(expr).*` (`FieldStar`): `t.*` names a relation, `(c).*` a composite value — the parser
    /// produces this only for the bare `identifier "." "*"` shape.
    QualifiedStar {
        qualifier: String,
        /// The qualifier token's position (views.md §5); invisible to equality.
        pos: StarPos,
    },
    /// Array subscript `base[..][..]` (spec/design/array.md §6) — one or more bracketed specs
    /// applied to an array `base`. Each spec is an index `[i]` or a slice `[m:n]` (with optionally-
    /// omitted bounds: `[:n]`, `[m:]`, `[:]`). All-index access reads a single **1-based** element
    /// (the element type); if any spec is a slice the access returns a sub-array (the array type),
    /// and a scalar index `i` then means `1:i` (PG). An out-of-bounds / NULL subscript yields NULL
    /// (PG, not an error); subscripting a non-array base is 42804 at resolve. The parser collects
    /// consecutive `[…]` postfixes on any base into one node (so `a[1][2]` is one access, two specs).
    Subscript {
        base: Box<Expr>,
        subscripts: Vec<SubscriptSpec>,
    },
    /// A typed string literal `type '...'` (spec/design/grammar.md §36) — PostgreSQL's
    /// `type 'string'` form, equal to `CAST('string' AS type)` over a string-literal operand.
    /// `type_name` names the target scalar (resolved by `ScalarType::from_name`; unknown → 42704)
    /// and `text` is the literal's string. The keyword names the type, so the literal carries it in
    /// any expression position (`SELECT INTERVAL '1 day'`, `SELECT INTEGER '42'`); the string is
    /// coerced to the type at resolve — 22P02 malformed / 22003 out of range / the type's parse code.
    TypedLiteral {
        type_name: String,
        text: String,
        /// The string token's character position (spec/design/error-fields.md §10.2).
        pos: SrcPos,
        /// The type name's character position — an unknown type's `42704` (§10.2).
        type_pos: SrcPos,
    },
    /// A bind parameter `$N` (1-based index) and its token's character position. Like an
    /// integer/string literal it is an *adaptable* operand: its type is inferred from context at
    /// resolve (sibling operand, target column, or CAST target), and the host binds a value at
    /// execute time (spec/design/api.md §5). An indeterminate type is 42P18.
    Param(u32, SrcPos),
    Cast {
        inner: Box<Expr>,
        type_name: String,
        /// An optional `numeric(p[,s])` type modifier on the CAST target.
        type_mod: Option<TypeMod>,
        /// The `CAST` keyword's character position; `SrcPos::NONE` for the postfix `::` form, whose
        /// location is its operand's (spec/design/error-fields.md §10.2).
        pos: SrcPos,
        /// The cast's own token — the `::` or the `CAST` keyword — where a cast that has no
        /// conversion is reported (spec/design/error-fields.md §10.2).
        cast_pos: SrcPos,
        /// The target type name's character position — an unknown type's `42704` (§10.2).
        type_pos: SrcPos,
        /// Whether a `CAST(x AS t)` resolved to a no-op, deciding its location (§10.2).
        noop: CastNoop,
    },
    /// `EXTRACT(field FROM source)` (spec/design/timezones.md §9.2, grammar.md §50) — the datetime
    /// field special form. `field` is the syntactic field name (an identifier or a string literal,
    /// lowercased here); `source` is the datetime expression. Distinct from a function call because
    /// of the `field FROM source` syntax; resolves to a `numeric` value.
    Extract {
        field: String,
        source: Box<Expr>,
        /// The `EXTRACT` keyword's character position (spec/design/error-fields.md §10.2).
        pos: SrcPos,
    },
    /// `expr COLLATE "name"` — the postfix collation operator (spec/design/collation.md §1). Sets
    /// an EXPLICIT collation on a text expression for the surrounding comparison / `ORDER BY`. Binds
    /// at the postfix/typecast level (tighter than `||` and the comparisons — PG precedence). The
    /// collation name is a quoted identifier (case-sensitive, e.g. `"C"`, `"en-US"`); `"C"` is always
    /// available, any other must be loaded (`db.ImportCollation`) else 42704. Resolving over a
    /// non-collatable (non-text) inner type is 42809; combining two different explicit collations in
    /// one comparison is 42P22.
    Collate {
        inner: Box<Expr>,
        collation: String,
        /// The `COLLATE` keyword's character position — where an explicit collation's derivation
        /// is located (spec/design/error-fields.md §10.2).
        pos: SrcPos,
    },
    /// A prefix operator; `pos` is the operator token's character position
    /// (spec/design/error-fields.md §10.2).
    Unary {
        op: UnaryOp,
        operand: Box<Expr>,
        pos: SrcPos,
    },
    /// An infix operator; `pos` is the operator token's character position
    /// (spec/design/error-fields.md §10.2).
    Binary {
        op: BinaryOp,
        lhs: Box<Expr>,
        rhs: Box<Expr>,
        pos: SrcPos,
    },
    /// A generic operator (spec/design/grammar.md §4): a symbol the grammar does not rank, or any
    /// operator symbol written as a prefix — infix `lhs symbol rhs` at the "any other operator"
    /// rung, or prefix `symbol rhs` (`lhs` `None`). It resolves against the registry by `symbol`;
    /// with no registration it is `42883`. `pos` is the operator token's character position.
    Operator {
        symbol: String,
        lhs: Option<Box<Expr>>,
        rhs: Box<Expr>,
        pos: SrcPos,
    },
    IsNull {
        operand: Box<Expr>,
        negated: bool,
    },
    /// `operand IS [NOT] TRUE | FALSE | UNKNOWN` (spec/design/grammar.md §66): a boolean test, never
    /// NULL. A non-boolean operand is 42804.
    IsBoolean {
        operand: Box<Expr>,
        test: BooleanTest,
        negated: bool,
    },
    /// `operand IS [NOT] JSON [VALUE|SCALAR|ARRAY|OBJECT] [(WITH|WITHOUT) UNIQUE [KEYS]]` — the
    /// SQL/JSON well-formedness predicate (spec/design/json-sql-functions.md §5): is `operand` (a
    /// character string / json / jsonb) well-formed JSON of the optional `kind`, with optionally
    /// unique object keys. A non-string/json operand → 42804; a NULL operand → NULL; never raises.
    IsJson {
        operand: Box<Expr>,
        negated: bool,
        kind: JsonPredicateKind,
        unique_keys: bool,
    },
    /// `JSON(expr [(WITH|WITHOUT) UNIQUE [KEYS]])` — the SQL/JSON `JSON()` constructor
    /// (spec/design/json-sql-functions.md §5): parse a character string to a `json` value (verbatim).
    /// Malformed → 22P02; `WITH UNIQUE KEYS` on a duplicate object key → 22030. STRICT.
    JsonCtor {
        operand: Box<Expr>,
        unique_keys: bool,
        /// The `JSON` keyword's character position (spec/design/error-fields.md §10.2).
        pos: SrcPos,
    },
    /// `JSON_EXISTS(ctx, path [behavior ON ERROR])` — the SQL/JSON existence predicate
    /// (json-sql-functions.md §5, S2). The path is evaluated over the context item; a non-empty
    /// sequence → true. The default `ON ERROR` behavior is `FALSE`. `passing` binds the path's
    /// `$name` variables.
    JsonExists {
        ctx: Box<Expr>,
        path: Box<Expr>,
        passing: Vec<JsonPassing>,
        on_error: Option<JsonOnBehavior>,
        /// The keyword's character position (spec/design/error-fields.md §10.2).
        pos: SrcPos,
    },
    /// `JSON_VALUE(ctx, path [RETURNING type] [ON EMPTY] [ON ERROR])` — extract a single SCALAR
    /// item, coerced to the RETURNING type (default `text`). Empty → ON EMPTY (default NULL); a
    /// non-scalar / >1 item / coercion failure → ON ERROR (default NULL). (json-sql-functions.md §5.)
    JsonValue {
        ctx: Box<Expr>,
        path: Box<Expr>,
        passing: Vec<JsonPassing>,
        returning: Option<String>,
        on_empty: Option<JsonBehavior>,
        on_error: Option<JsonBehavior>,
        /// The keyword's character position (spec/design/error-fields.md §10.2).
        pos: SrcPos,
    },
    /// `JSON_QUERY(ctx, path [RETURNING type] [wrapper] [quotes] [ON EMPTY] [ON ERROR])` — extract a
    /// JSON value (default `jsonb`). `wrapper` controls array-wrapping; `quotes` controls scalar-string
    /// de-quoting. (json-sql-functions.md §5.)
    JsonQuery {
        ctx: Box<Expr>,
        path: Box<Expr>,
        passing: Vec<JsonPassing>,
        returning: Option<String>,
        wrapper: JsonWrapper,
        /// `KEEP QUOTES` (true, default) / `OMIT QUOTES` (false).
        keep_quotes: bool,
        on_empty: Option<JsonBehavior>,
        on_error: Option<JsonBehavior>,
        /// The keyword's character position (spec/design/error-fields.md §10.2).
        pos: SrcPos,
    },
    /// `lhs IS [NOT] DISTINCT FROM rhs` — NULL-safe equality. `negated` carries the NOT
    /// keyword: `negated = true` is `IS NOT DISTINCT FROM` (NULL-safe `=`); `false` is
    /// `IS DISTINCT FROM` (its negation). Always boolean-valued, never unknown
    /// (spec/design/functions.md §3).
    IsDistinctFrom {
        lhs: Box<Expr>,
        rhs: Box<Expr>,
        negated: bool,
        /// The operator's character position (spec/design/error-fields.md §10.2): the `IS` keyword.
        pos: SrcPos,
    },
    /// `lhs IN (list)` / `lhs NOT IN (list)` — membership over a non-empty value list
    /// (grammar.md §20). Desugared at resolve into the OR-chain PostgreSQL defines it as
    /// (`x IN (a,b)` ≡ `x = a OR x = b`; `NOT IN` is its negation), so the three-valued NULL
    /// semantics and per-element operand typing are inherited from `=`/OR/NOT. The parser
    /// guarantees `list` is non-empty (`IN ()` is 42601).
    In {
        lhs: Box<Expr>,
        list: Vec<Expr>,
        negated: bool,
        /// The operator's character position (spec/design/error-fields.md §10.2): the `NOT` of `NOT IN`, else `IN`.
        pos: SrcPos,
    },
    /// `lhs BETWEEN lo AND hi` / `lhs NOT BETWEEN lo AND hi` — range test (grammar.md §21).
    /// Desugared at resolve into `lhs >= lo AND lhs <= hi` (NOT BETWEEN negates), inheriting the
    /// three-valued NULL semantics from the comparisons and Kleene AND. The bounds are parsed at
    /// the additive level so the structural `AND` is not the logical connective.
    Between {
        lhs: Box<Expr>,
        lo: Box<Expr>,
        hi: Box<Expr>,
        negated: bool,
        /// The operator's character position (spec/design/error-fields.md §10.2): the `NOT` of `NOT BETWEEN`, else `BETWEEN`.
        pos: SrcPos,
    },
    /// `lhs LIKE rhs` / `lhs NOT LIKE rhs` — text pattern match (grammar.md §22). `%` matches
    /// any run of characters, `_` one code point, with the default `\` escape. Both operands
    /// must be text; NULL propagates. A genuine operator (not desugared) with a hand-written
    /// matcher. `negated` carries the NOT keyword; `insensitive` carries `ILIKE` (case-insensitive
    /// matching, both sides simple-lowercased under the casing regime — collation.md §16).
    Like {
        lhs: Box<Expr>,
        rhs: Box<Expr>,
        negated: bool,
        insensitive: bool,
        /// The operator's character position (spec/design/error-fields.md §10.2): the `NOT` of `NOT LIKE`, else `LIKE` / `ILIKE`.
        pos: SrcPos,
    },
    /// `lhs ~ rhs` / `~*` / `!~` / `!~*` — regular-expression match (grammar.md §22b, regex.md).
    /// jed's own RE2-able flavor (not PostgreSQL-compatible), matched by a hand-written linear-time
    /// Pike VM. UNANCHORED (matches a substring). Both operands must be text; NULL propagates.
    /// `negated` carries `!~`/`!~*`; `insensitive` carries `~*`/`!~*` (case-insensitive, both sides
    /// simple-lowercased like ILIKE — collation.md §16).
    Regex {
        lhs: Box<Expr>,
        rhs: Box<Expr>,
        negated: bool,
        insensitive: bool,
        /// `SIMILAR TO` (grammar.md §22c): `rhs` is the desugared `similar_to_escape(p [, e])` call,
        /// and the pattern compiles in the dot-all mode (regex.md §8f).
        similar: bool,
        /// The operator's character position (spec/design/error-fields.md §10.2): the `~` / `~*` / `!~` / `!~*` token.
        pos: SrcPos,
    },
    /// A `CASE` expression (grammar.md §23). Searched form: `operand` is `None`, each `whens`
    /// condition must be boolean. Simple form: `operand` is `Some(x)`, each branch matches when
    /// `x = val`. `whens` is `(condition_or_value, result)` pairs (≥1). `els` is the `ELSE`
    /// result, or `None` for an implicit `ELSE NULL`. Lazily evaluated: the first TRUE branch
    /// wins; result-arm types unify to a common type.
    Case {
        operand: Option<Box<Expr>>,
        whens: Vec<(Expr, Expr)>,
        els: Option<Box<Expr>>,
        /// The `CASE` keyword's character position (spec/design/error-fields.md §10.2).
        pos: SrcPos,
        /// Each `WHEN` keyword's character position, index-aligned with `whens` — a simple CASE's
        /// comparison is reported there (spec/design/error-fields.md §10.2). Always as long as
        /// `whens` (`SrcPos::NONE` entries when no positions were recorded), so equality is unaffected.
        when_pos: Vec<SrcPos>,
    },
    /// `COALESCE(a, b, …)` — the first non-NULL argument, lazily evaluated left to right like
    /// CASE (grammar.md §51). The argument list has ≥1 entries (an empty list is 42601 at
    /// parse); argument types unify exactly like CASE result arms. The position is the keyword's.
    Coalesce(Vec<Expr>, SrcPos),
    /// `GREATEST(a, b, …)` / `LEAST(a, b, …)` — the variadic max/min (grammar.md §52). NULL
    /// arguments are ignored; the result is NULL only when every argument is NULL. Unlike
    /// COALESCE this is EAGER — every argument is evaluated. `greatest` selects max (true) vs
    /// min (false). The argument list has ≥1 entries (empty is 42601 at parse); argument types
    /// unify exactly like CASE result arms.
    GreatestLeast {
        args: Vec<Expr>,
        greatest: bool,
        /// The keyword's character position (spec/design/error-fields.md §10.2).
        pos: SrcPos,
    },
    /// `NULLIF(a, b)` — NULL when `a = b`, else `a` (grammar.md §58). Exactly two arguments
    /// (`[a, b]`; any other count is 42601 at parse). EAGER like GREATEST/LEAST — both arguments
    /// are evaluated; the pair must be comparable by `=`, and the result takes `a`'s type. `pos` is
    /// the `NULLIF` keyword's character position, where an `=` type error points (PostgreSQL).
    NullIf {
        args: Vec<Expr>,
        pos: SrcPos,
    },
    /// A function call — the shared aggregate/scalar call syntax (grammar.md §17). `name` is
    /// the (folded or quoted) name, resolved byte-exactly: an aggregate (COUNT/SUM/MIN/MAX/
    /// AVG, kind = "aggregate"), a scalar function (abs/round, kind = "function",
    /// spec/design/functions.md §9), or 42883 (undefined_function). `star` is the `COUNT(*)`
    /// row-count form (then `args` is empty); otherwise `args` is the comma-separated argument
    /// list — aggregates and `abs` take one, `round` one or two. `distinct` carries a leading
    /// `DISTINCT` inside the parens (`COUNT(DISTINCT x)`, aggregates.md §5). An aggregate in
    /// WHERE/ON or nested in another aggregate is 42803 (spec/design/aggregates.md); a scalar
    /// function is legal anywhere an expression is.
    /// `arg_names` carries PostgreSQL named notation (`name => value`, grammar.md §17): `None`
    /// ⇒ every argument positional (the common case — no allocation, and the hot `Expr` enum
    /// stays small); `Some(boxed)` is a per-argument name vector parallel to `args` (`Some(name)`
    /// for a named slot, `None` for a positional one). Boxed so a plain call does not grow `Expr`.
    /// The parser enforces that no positional arg follows a named one.
    FuncCall {
        name: String,
        args: Vec<Expr>,
        arg_names: Option<Box<Vec<Option<String>>>>,
        star: bool,
        /// `true` when the argument was prefixed with `DISTINCT` (`COUNT(DISTINCT x)` —
        /// aggregates.md §5): the aggregate folds only the distinct non-NULL argument values.
        /// Only an aggregate accepts it — `DISTINCT` on a scalar function is 42809, on a window
        /// function 0A000, and `f(DISTINCT *)` / `f(DISTINCT)` is a 42601 syntax error.
        distinct: bool,
        /// `Some(cond)` when the call carries a trailing `FILTER (WHERE cond)` clause
        /// (`SUM(x) FILTER (WHERE y > 0)` — aggregates.md §11): the aggregate folds only the input
        /// rows for which `cond` is TRUE (NULL/FALSE rows contribute nothing). Only an aggregate
        /// accepts it — `FILTER` on a scalar function is 42809, on a window function 0A000; an
        /// aggregate inside `cond` is 42803 and a non-boolean `cond` is 42804. Boxed so a plain
        /// call does not grow `Expr`.
        filter: Option<Box<Expr>>,
        /// `true` when the final argument was prefixed with the `VARIADIC` keyword
        /// (`num_nulls(VARIADIC arr)`, array-functions.md §12 / grammar.md §17): the array is
        /// passed directly to a variadic parameter rather than spreading individual arguments.
        /// `false` for every ordinary call (the all-positional/spread fast path).
        variadic: bool,
        /// `Some` when the call carries a trailing `OVER (...)` window clause (a WINDOW-function
        /// call — spec/design/window.md). `None` for an ordinary scalar/aggregate/SRF call. A
        /// window-only function (row_number/…) with `over = None` is 42P20; an aggregate with
        /// `over = Some` is a window aggregate (S3).
        over: Option<Box<WindowDef>>,
        /// `Some(name)` when the call is `f(...) OVER name` referencing a named window (the WINDOW
        /// clause — spec/design/window.md §5). A desugaring pass replaces it with the named
        /// definition (into `over`) before resolution; exactly one of `over`/`over_name` is set on
        /// a window call. `None` for an inline `OVER (...)` or a non-window call.
        over_name: Option<String>,
        /// `Some(order_keys)` when the call carries a trailing `WITHIN GROUP (ORDER BY …)` clause —
        /// an **ordered-set aggregate** (`mode`/`percentile_cont`/`percentile_disc`,
        /// spec/design/aggregates.md §13). The parenthesized `args` are the per-group **direct**
        /// argument (the percentile fraction; empty for `mode`); these keys are the **aggregated**
        /// argument, the value sorted over. Column-only, like the query `ORDER BY` (the parser keeps
        /// the whole list so the resolver can reject a second key, 42883). `None` for every ordinary
        /// call. Boxed so a plain call does not grow `Expr`.
        within_group: Option<Box<Vec<OrderKey>>>,
        /// `Some(order_keys)` when the argument list ends in an **in-aggregate `ORDER BY`**
        /// (`json_agg(x ORDER BY y DESC)` — spec/design/aggregates.md §22, grammar.md §17): the
        /// order the aggregate's input rows are folded in. General-expression keys with the ordinary
        /// `ASC`/`DESC` / `NULLS FIRST|LAST` / `COLLATE` suffix; a bare integer is a constant, not an
        /// ordinal (PostgreSQL). `None` for every other call. Boxed so a plain call does not grow
        /// `Expr`.
        agg_order: Option<Box<Vec<OrderKey>>>,
        /// The function name's character position (spec/design/error-fields.md §10.2) — the
        /// keyword of a special form (`SUBSTRING`, `AT` of `AT TIME ZONE`, …).
        pos: SrcPos,
    },
    /// A scalar subquery `( query_expr )` in expression position (grammar.md §26). `resolve`
    /// plans it once against the scope chain; an uncorrelated one is then folded to a constant,
    /// a correlated one is re-executed per outer row. A `$N` inside is a `0A000`. The position is
    /// the opening `(`'s (spec/design/error-fields.md §10.2).
    ScalarSubquery(Box<QueryExpr>, SrcPos),
    /// `ARRAY ( query_expr )` collects one column (array.md §1). Position of the ARRAY keyword.
    ArraySubquery(Box<QueryExpr>, SrcPos),
    /// `EXISTS ( query_expr )` (grammar.md §26) — the bare existence predicate (a leading `NOT`
    /// is the ordinary unary connective wrapping this). The position is the `EXISTS` keyword's.
    Exists(Box<QueryExpr>, SrcPos),
    /// `lhs [NOT] IN ( query_expr )` (grammar.md §26) — membership of `lhs` in the subquery's
    /// single output column (three-valued, like a literal `IN`).
    InSubquery {
        lhs: Box<Expr>,
        query: Box<QueryExpr>,
        negated: bool,
        /// The operator's character position (spec/design/error-fields.md §10.2): the `NOT` of `NOT IN`, else `IN`.
        pos: SrcPos,
    },
    /// `lhs op ANY/SOME/ALL ( array )` — a quantified array comparison (grammar.md §41,
    /// array-functions.md §11). `op` is a comparison (`= < > <= >=`); `all` is true for `ALL`,
    /// false for `ANY`/`SOME` (SOME folds to ANY at parse). The array operand resolves to an
    /// array type; the three-valued fold over its flattened elements reuses the `IN`-list
    /// membership semantics (`x = ANY(arr)` ≡ `x IN (the elements)`), generalized to all five
    /// operators and both quantifiers.
    Quantified {
        op: BinaryOp,
        all: bool,
        lhs: Box<Expr>,
        array: Box<Expr>,
        /// The operator's character position (spec/design/error-fields.md §10.2): the comparison token.
        pos: SrcPos,
    },
    /// `lhs op ANY/SOME/ALL ( query_expr )` — the SUBQUERY form of the quantified comparison
    /// (array-functions.md §11.6), the subquery spelling of `IN`. Parallel to `InSubquery`: the
    /// body's single column (42601 if >1) folds through the SAME three-valued fold as `Quantified`
    /// (`= ANY` ≡ `IN`), with no `21000` cardinality limit. Uncorrelated folds to a constant-array
    /// `Quantified`; correlated re-executes per outer row.
    QuantifiedSubquery {
        op: BinaryOp,
        all: bool,
        lhs: Box<Expr>,
        query: Box<QueryExpr>,
        /// The operator's character position (spec/design/error-fields.md §10.2): the comparison token.
        pos: SrcPos,
    },
}

impl Expr {
    /// The relation this expression, the base of a `(rel).name` or `(rel).*`, labels as a whole-row
    /// reference: a bare name that is no column in scope (`is_column`). `(rel).name` is then exactly
    /// `rel.name`, and `(rel).*` `rel.*` (spec/design/grammar.md §15).
    pub(crate) fn whole_row_label(&self, is_column: impl Fn(&str) -> bool) -> Option<&str> {
        match self {
            Expr::Column(name, _) if !is_column(name) => Some(name),
            _ => None,
        }
    }

    /// The expression's location for an error that names the whole expression — PostgreSQL's
    /// `exprLocation`, the leftmost character the expression was written at, its folded grouping
    /// parentheses excluded (spec/design/error-fields.md §10.2). `SrcPos::NONE` when jed did not
    /// record it (stored text, or a `CAST(x AS t)` whose location depends on the conversion): the
    /// error then carries no position rather than a wrong one.
    pub fn location(&self) -> SrcPos {
        match self {
            Expr::Column(_, pos)
            | Expr::QualifiedColumn { pos, .. }
            | Expr::Literal(_, pos)
            | Expr::TypedLiteral { pos, .. }
            | Expr::Unary { pos, .. }
            | Expr::Case { pos, .. }
            | Expr::FuncCall { pos, .. }
            | Expr::Param(_, pos)
            | Expr::Row(_, pos)
            | Expr::Array(_, pos)
            | Expr::Coalesce(_, pos)
            | Expr::GreatestLeast { pos, .. }
            | Expr::Extract { pos, .. }
            | Expr::ScalarSubquery(_, pos)
            | Expr::ArraySubquery(_, pos)
            | Expr::Exists(_, pos)
            | Expr::JsonCtor { pos, .. }
            | Expr::JsonExists { pos, .. }
            | Expr::JsonValue { pos, .. }
            | Expr::JsonQuery { pos, .. } => *pos,
            // A `::` cast is located at its operand (the leftmost token). `CAST(x AS t)` is located
            // at a string or NULL literal operand (PostgreSQL coerces it in place); any other
            // `CAST(x AS t)` at `x` when the resolver found it a no-op and at `CAST` otherwise —
            // unlocated if it was never resolved.
            Expr::Cast {
                inner, pos, noop, ..
            } => {
                if pos.0 == 0
                    || matches!(
                        inner.as_ref(),
                        Expr::Literal(Literal::Text(_) | Literal::Null, _)
                    )
                {
                    return inner.location();
                }
                match noop.get() {
                    Some(true) => inner.location(),
                    Some(false) => *pos,
                    None => SrcPos::NONE,
                }
            }
            Expr::Collate { inner, .. } => inner.location(),
            Expr::FieldAccess { base, .. } | Expr::Subscript { base, .. } => base.location(),
            Expr::IsNull { operand, .. }
            | Expr::IsBoolean { operand, .. }
            | Expr::IsJson { operand, .. } => operand.location(),
            Expr::Binary { lhs, .. }
            | Expr::IsDistinctFrom { lhs, .. }
            | Expr::In { lhs, .. }
            | Expr::Between { lhs, .. }
            | Expr::Like { lhs, .. }
            | Expr::Regex { lhs, .. }
            | Expr::InSubquery { lhs, .. }
            | Expr::Quantified { lhs, .. }
            | Expr::QuantifiedSubquery { lhs, .. } => lhs.location(),
            // An infix operator is located at its left operand, a prefix one at the operator.
            Expr::Operator { lhs, pos, .. } => lhs.as_ref().map_or(*pos, |l| l.location()),
            _ => SrcPos::NONE,
        }
    }
}

/// One parsed `ON EMPTY` / `ON ERROR` clause of `JSON_VALUE` / `JSON_QUERY` / a `JSON_TABLE` column:
/// a constant behavior, or `DEFAULT expr` (`kind` [`JsonOnBehavior::Default`], `default` the
/// expression — json-sql-functions.md §5.3).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct JsonBehavior {
    pub kind: JsonOnBehavior,
    pub default: Option<Box<Expr>>,
}

/// An `ON EMPTY` / `ON ERROR` behavior for the SQL/JSON query functions (json-sql-functions.md
/// §5.2). `Default` marks `DEFAULT expr`, whose expression is carried beside it.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum JsonOnBehavior {
    /// `NULL` — substitute SQL NULL.
    Null,
    /// `ERROR` — raise the underlying SQL/JSON error.
    Error,
    /// `TRUE` / `FALSE` / `UNKNOWN` — only valid for JSON_EXISTS's `ON ERROR`.
    True,
    False,
    Unknown,
    /// `EMPTY ARRAY` / `EMPTY OBJECT` — substitute an empty JSON array / object (JSON_QUERY).
    EmptyArray,
    EmptyObject,
    /// `DEFAULT expr` — evaluate the expression (json-sql-functions.md §5.3).
    Default,
}

/// `JSON_QUERY`'s array-wrapper mode (json-sql-functions.md §5.2).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum JsonWrapper {
    /// `WITHOUT [ARRAY] WRAPPER` (default) — the sequence must be a singleton.
    Without,
    /// `WITH [UNCONDITIONAL] [ARRAY] WRAPPER` — always wrap the sequence in an array.
    Unconditional,
    /// `WITH CONDITIONAL [ARRAY] WRAPPER` — wrap only when the sequence is not a single item.
    Conditional,
}

/// The optional kind word of an `IS JSON` predicate (spec/design/json-sql-functions.md §5).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum JsonPredicateKind {
    /// `IS JSON` / `IS JSON VALUE` — any well-formed JSON.
    Value,
    /// `IS JSON SCALAR` — a JSON scalar (string/number/boolean/null), not an object or array.
    Scalar,
    /// `IS JSON ARRAY` — a JSON array.
    Array,
    /// `IS JSON OBJECT` — a JSON object.
    Object,
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum UnaryOp {
    /// Arithmetic negation `-x`.
    Neg,
    /// Logical negation `NOT x`.
    Not,
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum BinaryOp {
    // arithmetic (integer operands → promoted integer result)
    Add,
    Sub,
    Mul,
    Div,
    Mod,
    // comparison (integer operands → boolean result)
    Eq,
    // not-equal `<>` (alias `!=`): the 3VL negation of Eq, propagating NULL like Eq.
    Ne,
    Lt,
    Gt,
    Le,
    Ge,
    // logical (boolean operands → boolean result, Kleene)
    And,
    Or,
    // array concatenation `||` (spec/design/array-functions.md §8): array∥array (array_cat),
    // array∥element (array_append), element∥array (array_prepend). Resolved polymorphically.
    Concat,
    // array containment / overlap (spec/design/array-functions.md §10): `@>` contains, `<@`
    // contained-by, `&&` overlaps. Each `anyarray <op> anyarray → boolean`, resolved polymorphically.
    // The range surface (spec/design/range-functions.md §3) reuses these three (range operands route
    // to the range axis) and adds the five positional/adjacency operators below.
    Contains,
    ContainedBy,
    Overlaps,
    // range boolean operators (spec/design/range-functions.md §3, RF3): `<<` strictly-left, `>>`
    // strictly-right, `&<` not-extend-right, `&>` not-extend-left, `-|-` adjacent. Range-only,
    // `anyrange <op> anyrange → boolean`.
    StrictlyLeft,
    StrictlyRight,
    NotExtendRight,
    NotExtendLeft,
    Adjacent,
    // jsonb accessor operators (spec/design/json-sql-functions.md §1, J4): `->` get field/element,
    // `->>` get as text, `#>` get at path, `#>>` get at path as text. The result type and the
    // field-vs-index split are decided at resolve from the operand types.
    JsonGet,
    JsonGetText,
    JsonGetPath,
    JsonGetPathText,
    // jsonb key-existence operators (spec/design/json-sql-functions.md §1, J5): `?` a key exists,
    // `?|` any key of a text[] exists, `?&` all keys exist. `boolean` result.
    JsonHasKey,
    JsonHasAnyKey,
    JsonHasAllKeys,
    // jsonb delete-at-path operator (spec/design/json-sql-functions.md §1, J6): `#-`. (The `||`
    // concat reuses `Concat`, and `-` delete reuses `Sub` — both dispatched by operand type.)
    JsonDeletePath,
    /// The `@?` jsonpath-exists operator (`jsonb @? jsonpath` = `jsonb_path_exists`) — jsonpath.md §6.
    JsonPathExists,
    /// The `@@` jsonpath-match operator (`jsonb @@ jsonpath` = `jsonb_path_match`) — jsonpath.md §6.
    JsonPathMatch,
    /// Plain infix `~` in binary overload resolution. Parsed as Expr::Regex.
    Tilde,
    // the integer bitwise operators `&` / `|` / `#` (spec/design/functions.md §2.1). `<<` / `>>` are
    // `StrictlyLeft` / `StrictlyRight`, dispatched by operand type; prefix `~` is an
    // `Expr::Operator`.
    BitAnd,
    BitOr,
    BitXor,
}

/// One ORDER BY sort key, in one of three modes resolved at parse time (spec/design/grammar.md §10):
/// an **output-column ordinal** (`ordinal = Some(n)`), a **general expression** (`expr = Some(e)`),
/// or a **column reference** (`qualifier`/`column`, the fast path that keeps PK-scan elision). Plus a
/// sort direction and a resolved NULL placement. `nulls_first` is resolved at parse time — an explicit
/// `NULLS FIRST|LAST`, else the direction default (`descending`: ASC → last, DESC → first, the
/// PostgreSQL model where NULL is the largest value) — so the executor never re-derives it.
/// Placement is applied independently of the `descending` value flip.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct OrderKey {
    /// An output-column ordinal (`ORDER BY 1`): `Some(n)` is the 1-based position of a select-list
    /// item (resolved by position, the value validated as `42P10` if out of range — grammar.md §10),
    /// and then `qualifier`/`column`/`expr` are unused. An optional leading `-` is folded into `n`, so
    /// a negative position reaches `42P10` rather than a syntax error. Ordinals are parsed only in the
    /// query / set-operation ORDER BY, never in WITHIN GROUP.
    pub ordinal: Option<i64>,
    /// A general-expression key (`ORDER BY a + 1`): `Some(e)` is the key expression, evaluated per row
    /// and sorted by the computed value (grammar.md §10); `ordinal`/`qualifier`/`column` are then
    /// unused. The parser sets this only when the key is neither a bare ordinal nor a bare (optionally
    /// COLLATE-wrapped) column reference, so a column key still takes the fast path below.
    pub expr: Option<Expr>,
    /// An optional relation qualifier (`ORDER BY t.a`); `None` is a bare column. Used only by a
    /// column-reference key (`ordinal` and `expr` both `None`).
    pub qualifier: Option<String>,
    pub column: String,
    /// The column-reference or ordinal key's character position (spec/design/error-fields.md §10.2).
    pub pos: SrcPos,
    /// An optional explicit `COLLATE "name"` on this sort key (`ORDER BY name COLLATE "en-US"`,
    /// spec/design/collation.md §1). `None` ⇒ the column's collation (the database default, `C`,
    /// until per-column collation lands in slice 1d). A non-`C` name orders this key by that
    /// collation's UCA sort key; an unknown name is 42704, a non-text column with a COLLATE is 42809.
    pub collation: Option<String>,
    pub descending: bool,
    pub nulls_first: bool,
}

impl OrderKey {
    /// Where the key was written (spec/design/error-fields.md §10.2): an expression key's location,
    /// else the column reference or ordinal.
    pub fn location(&self) -> SrcPos {
        match &self.expr {
            Some(e) => e.location(),
            None => self.pos,
        }
    }
}

/// One window `ORDER BY` sort key (spec/design/window.md §3/§5.1). Unlike the query `OrderKey`
/// (column references only), a window sort key is a **general expression** (`ORDER BY a + b`,
/// `ORDER BY sum(x)` in a grouped query) — the deferred general-expression-key follow-on. A bare
/// column expression is resolved to its row slot directly (unchanged); a compound expression is
/// materialized into a synthetic window-key column before the window stage. `collation` /
/// `descending` / `nulls_first` carry the same meaning as `OrderKey` (the latter resolved at parse).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct WindowOrderKey {
    pub expr: Expr,
    /// An explicit `COLLATE "name"` on this key; `None` ⇒ the key expression's (text) collation. A
    /// COLLATE on a non-text key is 42804; an unknown name is 42704 (spec/design/window.md §5.1).
    pub collation: Option<String>,
    pub descending: bool,
    pub nulls_first: bool,
}

/// A window definition — the body of an `OVER (...)` clause (spec/design/window.md §3). Carries an
/// optional base-window name, `PARTITION BY`, `ORDER BY`, and a frame clause. Both `partition` and
/// `order` are **general expressions** (`PARTITION BY a + b`, `ORDER BY a % 2`, `ORDER BY sum(x)` in
/// a grouped query — spec/design/window.md §5.1); a bare column resolves to its row slot directly, a
/// compound expression is materialized into a synthetic window-key column before the window stage.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct WindowDef {
    /// An optional leading base-window name (`OVER (w ORDER BY …)`, `WINDOW w2 AS (w …)` —
    /// spec/design/window.md §5). The definition extends the named base: it inherits the base's
    /// `PARTITION BY` (and its `ORDER BY` if any) and supplies its own frame. A resolve-time pass
    /// (`resolve_window_clause` / `desugar_named_windows`) merges the base in and clears this to
    /// `None`, so every definition is inline (`base = None`) by the time the window stage runs.
    pub base: Option<String>,
    pub partition: Vec<Expr>,
    pub order: Vec<WindowOrderKey>,
    /// An explicit frame clause (`ROWS BETWEEN … AND …`), else `None` for the default frame
    /// (spec/design/window.md §6). S4 supports `ROWS` mode; explicit `RANGE`/`GROUPS` and `EXCLUDE`
    /// are parsed but rejected `0A000` at resolve.
    pub frame: Option<WindowFrame>,
}

/// A window frame clause (spec/design/window.md §6).
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct WindowFrame {
    pub mode: FrameMode,
    pub start: FrameBound,
    pub end: FrameBound,
    pub exclude: FrameExclusion,
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum FrameMode {
    Rows,
    Range,
    Groups,
}

/// Frame exclusion (`EXCLUDE …` — spec/design/window.md §6): which rows to drop from the computed
/// `[lo, hi)` frame, per current row. `NoOthers` (the default / no `EXCLUDE`) drops nothing.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum FrameExclusion {
    NoOthers,
    CurrentRow,
    Group,
    Ties,
}

/// A frame boundary. `Preceding`/`Following` carry the offset expression (a non-negative integer
/// in `ROWS`/`GROUPS`; a value offset in `RANGE`).
#[derive(Clone, PartialEq, Eq, Debug)]
pub enum FrameBound {
    UnboundedPreceding,
    Preceding(Box<Expr>),
    CurrentRow,
    Following(Box<Expr>),
    UnboundedFollowing,
}

/// A literal value as written in SQL. Two literals are equal when they are the same constant
/// (see the `PartialEq` below), which is stricter than having equal values.
#[derive(Clone, Debug)]
pub enum Literal {
    Null,
    /// An integer literal. Stored as i64 (the parser folds a leading unary minus into
    /// the value). A bare integer literal is an *untyped constant* that adapts to its
    /// context — the target column on INSERT/UPDATE, a sibling operand, the compared
    /// column in a WHERE predicate — and traps 22003 if it does not fit; with no
    /// context it defaults to i64. See spec/design/types.md §6.
    Int(i64),
    /// A boolean literal, `TRUE` or `FALSE`. boolean is expression-only this slice
    /// (spec/design/types.md §1): a boolean literal is well-formed but cannot be
    /// stored in a column.
    Bool(bool),
    /// A single-quoted text literal (decoded content). Its type is always `text`
    /// (the one collation, `C`); it does not adapt to context like an integer literal
    /// does (spec/design/types.md §11).
    Text(String),
    /// A decimal literal (a numeric literal with a `.`). Carries the constructed value (the
    /// parser folds a leading unary minus into its sign); it is an untyped decimal constant
    /// that adapts to context and whose precision/scale caps are checked at resolve
    /// (spec/design/grammar.md §14, decimal.md §6).
    Decimal(Decimal),
}

/// Whether two literals are the same constant. A decimal's scale is part of it, although `1.0` and
/// `1.00` are equal values: `d + 1.0` and `d + 1.00` render differently, so they are two keys to
/// GROUP BY and DISTINCT (spec/design/aggregates.md §15).
impl PartialEq for Literal {
    fn eq(&self, other: &Self) -> bool {
        match (self, other) {
            (Literal::Null, Literal::Null) => true,
            (Literal::Int(a), Literal::Int(b)) => a == b,
            (Literal::Bool(a), Literal::Bool(b)) => a == b,
            (Literal::Text(a), Literal::Text(b)) => a == b,
            (Literal::Decimal(a), Literal::Decimal(b)) => a.scale() == b.scale() && a == b,
            (
                Literal::Null
                | Literal::Int(_)
                | Literal::Bool(_)
                | Literal::Text(_)
                | Literal::Decimal(_),
                _,
            ) => false,
        }
    }
}

impl Eq for Literal {}
