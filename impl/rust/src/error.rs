//! Structured engine errors (CLAUDE.md §5, §10).
//!
//! Errors carry a stable SQLSTATE code from the spec's error registry
//! (spec/errors/registry.toml), never free text for matching. The conformance
//! harness matches `statement error <sqlstate>` on `code`, not on the message.
//!
//! Beyond the code + message, an error may carry **structured diagnostic fields**
//! modeled on PostgreSQL's protocol error fields (and pgx's `pgconn.PgError`):
//! the constraint / table / column / data-type name a host would otherwise have to
//! scrape from the (non-contractual) message text (spec/design/error-fields.md).

use std::fmt;

/// The `SqlState` enum + its `code()` mapping are generated from spec/errors/registry.toml
/// (the codegen "middle path", CLAUDE.md §5 — see sqlstate.rs / spec/design/codegen.md).
/// Re-exported here so `crate::error::SqlState` and the crate-root re-export keep resolving;
/// the hand-written `EngineError` scaffolding below consumes it.
pub use crate::sqlstate::SqlState;

/// A SQLSTATE, message and optional diagnostic fields. Match on the
/// state or code. Messages are intended for display and may change.
#[derive(Clone)]
pub struct Error(pub(crate) Box<ErrorFields>);

// Keep internal call sites independent of the embedding name.
pub(crate) use Error as EngineError;

#[derive(Clone)]
pub(crate) struct ErrorFields {
    source: Option<std::sync::Arc<std::io::Error>>,
    pub state: SqlState,
    pub message: String,
    /// The violated constraint's name — set for 23505/23514/23503/23P01.
    pub constraint_name: Option<String>,
    /// The relation the failing write targeted — set for the class-23 violations
    /// and stamped onto a column-store failure at the DML boundary.
    pub table_name: Option<String>,
    /// The database holding `table_name` — `main`, `temp`, or a host attachment's name. jed's analog
    /// of PostgreSQL's `SchemaName`: set whenever `table_name` is (spec/design/error-fields.md §12).
    pub database_name: Option<String>,
    /// The column at fault — set for 23502 (and 22001 truncation).
    pub column_name: Option<String>,
    /// The data type at fault — set for 22003 / 22001.
    pub data_type_name: Option<String>,
    /// PostgreSQL's DETAIL sentence naming the offending values (`Key (id)=(1) already exists.`) —
    /// set on the class-23 violations, subject to the session's SELECT privilege
    /// (spec/design/error-fields.md §9). Never part of the rendered message.
    pub detail: Option<String>,
    /// The 1-based **character** offset into the statement text of the offending token —
    /// set for lexer/parser errors and name-resolution errors (spec/design/error-fields.md §10).
    pub position: Option<u32>,
    /// PostgreSQL's HINT suggestion (`Perhaps you meant to reference the column "t.name".`) —
    /// spec/design/error-fields.md §11. Never part of the rendered message.
    pub hint: Option<String>,
    /// Set once an expression node's resolution has decided this error's position (stamped or
    /// deliberately left absent), so an enclosing node never claims an error raised inside one of
    /// its operands (spec/design/error-fields.md §10.2). Internal bookkeeping, not a field.
    pub(crate) located: bool,
    /// Set once a raise site has decided this error's `Hint` (set it, or deliberately left it absent),
    /// so an enclosing context never adds its default hint (spec/design/error-fields.md §11.7).
    /// Internal bookkeeping, not a field.
    pub(crate) hint_decided: bool,
    /// The INSERT VALUES slot `(row, value)` whose stored value raised this error, set where the row
    /// is built so the statement can point the error at the slot's literal (spec/design/
    /// error-fields.md §10.2). Internal bookkeeping, not a field.
    pub(crate) slot: Option<(usize, usize)>,
}

impl fmt::Debug for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Error")
            .field("state", &self.0.state)
            .field("message", &self.0.message)
            .field("constraint_name", &self.0.constraint_name)
            .field("table_name", &self.0.table_name)
            .field("database_name", &self.0.database_name)
            .field("column_name", &self.0.column_name)
            .field("data_type_name", &self.0.data_type_name)
            .field("detail", &self.0.detail)
            .field("position", &self.0.position)
            .field("hint", &self.0.hint)
            .finish()
    }
}

impl Eq for Error {}
impl PartialEq for Error {
    fn eq(&self, other: &Self) -> bool {
        self.0.state == other.0.state
            && self.0.message == other.0.message
            && self.0.constraint_name == other.0.constraint_name
            && self.0.table_name == other.0.table_name
            && self.0.database_name == other.0.database_name
            && self.0.column_name == other.0.column_name
            && self.0.data_type_name == other.0.data_type_name
            && self.0.detail == other.0.detail
            && self.0.position == other.0.position
            && self.0.hint == other.0.hint
    }
}

impl Error {
    pub(crate) fn with_io(mut self, source: std::io::Error) -> Self {
        self.0.source = Some(std::sync::Arc::new(source));
        self
    }

    /// The SQLSTATE classification.
    pub fn state(&self) -> SqlState {
        self.0.state
    }
    /// Human-readable error message.
    pub fn message(&self) -> &str {
        &self.0.message
    }
    /// Violated constraint, when known.
    pub fn constraint_name(&self) -> Option<&str> {
        self.0.constraint_name.as_deref()
    }
    /// Relation targeted by the failing operation.
    pub fn table_name(&self) -> Option<&str> {
        self.0.table_name.as_deref()
    }
    /// Database containing the relation.
    pub fn database_name(&self) -> Option<&str> {
        self.0.database_name.as_deref()
    }
    /// Column at fault.
    pub fn column_name(&self) -> Option<&str> {
        self.0.column_name.as_deref()
    }
    /// Data type at fault.
    pub fn data_type_name(&self) -> Option<&str> {
        self.0.data_type_name.as_deref()
    }
    /// Additional information, subject to privileges.
    pub fn detail(&self) -> Option<&str> {
        self.0.detail.as_deref()
    }
    /// One-based character position in the statement or script.
    pub fn position(&self) -> Option<u32> {
        self.0.position
    }
    /// Suggestion for correcting the error.
    pub fn hint(&self) -> Option<&str> {
        self.0.hint.as_deref()
    }
    /// These failures must also stop a speculative executor.
    pub(crate) fn execution_stopped(&self) -> bool {
        matches!(
            self.0.state,
            SqlState::QueryCanceled
                | SqlState::CostLimitExceeded
                | SqlState::SessionCostLimitExceeded
        )
    }

    // Out of line and cold: the field block is built in this frame, not in every caller's, so the
    // recursive resolve/eval frames stay within the MAX_EXPR_DEPTH stack budget (cost.md §7.1).
    #[cold]
    #[inline(never)]
    /// Construct an error, for example from a host callback.
    pub fn new(state: SqlState, message: impl Into<String>) -> Self {
        EngineError(Box::new(ErrorFields {
            source: None,
            state,
            message: message.into(),
            constraint_name: None,
            table_name: None,
            database_name: None,
            column_name: None,
            data_type_name: None,
            detail: None,
            position: None,
            hint: None,
            located: false,
            hint_decided: false,
            slot: None,
        }))
    }

    /// The five-character SQLSTATE.
    pub fn code(&self) -> &'static str {
        self.0.state.code()
    }

    /// `XX001` data_corrupted: persisted state that disagrees with itself (storage.md §7) — e.g. an
    /// index entry naming a row the table does not hold. Such a file must fail closed, not panic.
    pub(crate) fn data_corrupted(message: impl Into<String>) -> Self {
        EngineError::new(SqlState::DataCorrupted, message)
    }

    // --- structured-field builders (spec/design/error-fields.md §5) -----------------
    // Chainable setters. `new()` leaves every field `None`, so existing call sites are
    // unaffected; only the raise sites that know an identifier opt in.

    #[must_use]
    pub(crate) fn with_constraint(mut self, name: impl Into<String>) -> Self {
        self.0.constraint_name = Some(name.into());
        self
    }

    #[must_use]
    pub(crate) fn with_table(mut self, name: impl Into<String>) -> Self {
        self.0.table_name = Some(name.into());
        self
    }

    /// Stamp `DatabaseName` with the database holding the error's table (spec/design/error-fields.md
    /// §12): set only when `TableName` is set and no inner site already named the database.
    #[must_use]
    pub(crate) fn with_database(mut self, database: &str) -> Self {
        if self.0.table_name.is_some() && self.0.database_name.is_none() {
            self.0.database_name = Some(database.to_string());
        }
        self
    }

    #[must_use]
    pub(crate) fn with_column(mut self, name: impl Into<String>) -> Self {
        self.0.column_name = Some(name.into());
        self
    }

    /// Attach a `Detail` (spec/design/error-fields.md §9). `None` (a gated or inapplicable detail)
    /// leaves the field unset, so a raise site can pass a helper's result straight through.
    #[must_use]
    pub(crate) fn with_detail(mut self, detail: Option<String>) -> Self {
        self.0.detail = detail;
        self
    }

    /// Set `Position` unless one is already set: the innermost site that knows a location wins
    /// (spec/design/error-fields.md §10.2). A `0` position means "unknown" and is ignored.
    #[must_use]
    pub(crate) fn with_position(mut self, pos: u32) -> Self {
        if self.0.position.is_none() && pos > 0 {
            self.0.position = Some(pos);
        }
        self
    }

    /// Stamp an error leaving an expression node's resolution with `pos` unless an inner node already
    /// decided its position, then mark it decided (spec/design/error-fields.md §10.2).
    #[must_use]
    pub(crate) fn locate(mut self, pos: u32) -> Self {
        if !self.0.located {
            self = self.with_position(pos);
            self.0.located = true;
        }
        self
    }

    /// Position a DML target's `42P01` at the target's name (spec/design/error-fields.md §10.2); any
    /// other error passes through.
    #[must_use]
    pub(crate) fn at_target(self, pos: u32) -> Self {
        if self.0.state == SqlState::UndefinedTable {
            self.with_position(pos)
        } else {
            self
        }
    }

    /// Shift `Position` by `chars` characters — a statement's error moved into the coordinates of
    /// the script that contains it (spec/design/error-fields.md §10.1).
    #[must_use]
    pub(crate) fn shift_position(mut self, chars: u32) -> Self {
        if let Some(p) = self.0.position {
            self.0.position = Some(p + chars);
        }
        self
    }

    /// Record the VALUES slot `value` (of row 0) a row-building error came from (§10.2).
    #[must_use]
    pub(crate) fn at_slot(mut self, value: usize) -> Self {
        if self.0.slot.is_none() {
            self.0.slot = Some((0, value));
        }
        self
    }

    /// Move a recorded slot to VALUES row `row` (§10.2).
    #[must_use]
    pub(crate) fn at_row(mut self, row: usize) -> Self {
        if let Some((_, v)) = self.0.slot {
            self.0.slot = Some((row, v));
        }
        self
    }

    /// Set `Hint` unless one is already set (spec/design/error-fields.md §11).
    #[must_use]
    pub(crate) fn with_hint(mut self, hint: Option<String>) -> Self {
        if self.0.hint.is_none() {
            self.0.hint = hint;
        }
        self
    }

    /// Set the fixed `Hint` `text` and mark the hint decided (spec/design/error-fields.md §11.7).
    #[must_use]
    pub(crate) fn hinted(mut self, text: &str) -> Self {
        self = self.with_hint(Some(text.to_string()));
        self.0.hint_decided = true;
        self
    }

    /// Decide that this error carries no `Hint`, so no enclosing context adds one (§11.7).
    #[must_use]
    pub(crate) fn no_hint(mut self) -> Self {
        self.0.hint_decided = true;
        self
    }

    /// An enclosing context's default `Hint` (§11.7): set `text` unless the raise site already
    /// decided the hint.
    #[must_use]
    pub(crate) fn default_hint(self, text: &str) -> Self {
        if self.0.hint_decided || self.0.hint.is_some() {
            self
        } else {
            self.hinted(text)
        }
    }

    #[must_use]
    pub(crate) fn with_data_type(mut self, name: impl Into<String>) -> Self {
        self.0.data_type_name = Some(name.into());
        self
    }

    // --- typed integrity-violation constructors (spec/design/error-fields.md §5) -----
    // One source per message template (mirrors spec/errors/registry.toml), so the prose
    // and the structured field can never drift apart. Message text is byte-identical to
    // the prior inline `format!`s — the conformance corpus matches on it.

    /// 23505 — a duplicate key for `constraint` (a unique index's name, or the derived
    /// `<table>_pkey`). `table` is the relation written.
    pub(crate) fn unique_violation(table: &str, constraint: impl Into<String>) -> Self {
        let constraint = constraint.into();
        EngineError::new(
            SqlState::UniqueViolation,
            format!("duplicate key value violates unique constraint: {constraint}"),
        )
        .with_table(table)
        .with_constraint(constraint)
    }

    /// 23514 — a row fails CHECK constraint `constraint` on `table`.
    pub(crate) fn check_violation(table: &str, constraint: &str) -> Self {
        EngineError::new(
            SqlState::CheckViolation,
            format!("new row for relation {table} violates check constraint {constraint}"),
        )
        .with_table(table)
        .with_constraint(constraint)
    }

    /// 23503, child side — an INSERT/UPDATE on `table` references a parent key absent under
    /// foreign key `constraint`.
    pub(crate) fn fk_violation_insert(table: &str, constraint: &str) -> Self {
        EngineError::new(
            SqlState::ForeignKeyViolation,
            format!(
                "insert or update on table {table} violates foreign key constraint {constraint}"
            ),
        )
        .with_table(table)
        .with_constraint(constraint)
    }

    /// 23503, child side under MATCH FULL — an INSERT/UPDATE on `table` writes a referencing
    /// tuple that mixes NULL and non-NULL values under foreign key `constraint`
    /// (constraints.md §6.3). PostgreSQL's DETAIL names no values, so it is never privilege-gated.
    pub(crate) fn fk_violation_match_full(table: &str, constraint: &str) -> Self {
        Self::fk_violation_insert(table, constraint).with_detail(Some(
            "MATCH FULL does not allow mixing of null and nonnull key values.".to_string(),
        ))
    }

    /// 23503, parent side — a DELETE/UPDATE on `parent` strands a child of `child` still
    /// referencing it under foreign key `constraint`.
    pub(crate) fn fk_violation_delete(parent: &str, constraint: &str, child: &str) -> Self {
        EngineError::new(
            SqlState::ForeignKeyViolation,
            format!(
                "update or delete on table {parent} violates foreign key constraint {constraint} on table {child}"
            ),
        )
        .with_table(parent)
        .with_constraint(constraint)
    }

    /// 23P01 — a row conflicts with an existing one under EXCLUDE constraint `constraint`
    /// (the backing GiST index's name) on `table`.
    pub(crate) fn exclusion_violation(table: &str, constraint: &str) -> Self {
        EngineError::new(
            SqlState::ExclusionViolation,
            format!("conflicting key value violates exclusion constraint: {constraint}"),
        )
        .with_table(table)
        .with_constraint(constraint)
    }

    /// 428C9 — an INSERT supplies a non-DEFAULT value to GENERATED ALWAYS identity `column` without
    /// `OVERRIDING SYSTEM VALUE`, with PostgreSQL's Detail and Hint (error-fields.md §11.9).
    pub(crate) fn generated_always_insert(column: &str) -> Self {
        EngineError::new(
            SqlState::GeneratedAlways,
            format!("cannot insert a non-DEFAULT value into column {column}"),
        )
        .with_detail(Some(identity_always_detail(column)))
        .hinted("Use OVERRIDING SYSTEM VALUE to override.")
    }

    /// 428C9 — an UPDATE assigns GENERATED ALWAYS identity `column` a value other than DEFAULT, with
    /// PostgreSQL's Detail (error-fields.md §11.9).
    pub(crate) fn generated_always_update(column: &str) -> Self {
        EngineError::new(
            SqlState::GeneratedAlways,
            format!("column {column} can only be updated to DEFAULT"),
        )
        .with_detail(Some(identity_always_detail(column)))
        .no_hint()
    }

    /// 23502 — a NULL into NOT NULL `column`. The table is stamped at the DML boundary
    /// (`with_table`), where the relation name is in scope.
    pub(crate) fn not_null_violation(column: &str) -> Self {
        EngineError::new(
            SqlState::NotNullViolation,
            format!("null value in column {column} violates not-null constraint"),
        )
        .with_column(column)
    }
}

/// PostgreSQL's 428C9 Detail for a GENERATED ALWAYS identity column (`rewriteHandler.c`).
fn identity_always_detail(column: &str) -> String {
    format!("Column \"{column}\" is an identity column defined as GENERATED ALWAYS.")
}

impl fmt::Display for EngineError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        // The SQLSTATE is rendered into the message text so that `statement error
        // <code>` also matches as a plain regex under the stock sqllogictest runner
        // (spec/design/conformance.md §2). The structured fields are metadata, not part
        // of the rendered line (spec/design/error-fields.md §3).
        write!(f, "{}: {}", self.0.state.code(), self.0.message)
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        self.0.source.as_deref().map(|e| e as _)
    }
}

impl fmt::Display for SqlState {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.code())
    }
}

impl std::str::FromStr for SqlState {
    type Err = Error;
    fn from_str(code: &str) -> Result<Self> {
        Self::from_code(code)
            .ok_or_else(|| Error::new(SqlState::InvalidParameterValue, "unknown SQLSTATE"))
    }
}

/// Result of a jed operation.
pub type Result<T> = std::result::Result<T, EngineError>;
