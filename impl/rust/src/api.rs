//! Host API surface for the Rust core (spec/design/api.md §1): prepare a statement, execute or
//! query it (with optional `$N` bind parameters), and iterate result rows. Thin wrappers over
//! the parser + executor — the conformance contract still binds (the executor is unchanged).

use crate::Session;
use crate::ast::Statement;
use crate::cursor::Cursor;
use crate::error::{EngineError, Result, SqlState};
use crate::executor::{CachedInsert, Engine, Outcome, PreparedCache};
use crate::parser::Parser;
use crate::value::Value;
use std::cell::RefCell;

/// A parsed, reusable statement (spec/design/api.md §2.4): a standalone value holding only the
/// parsed AST and its plan cache — never a handle borrow (which also sidesteps the `&Engine` /
/// `&mut Engine` aliasing problem; api.md §6). It is run by handing it to a handle's
/// `execute` / `query` ([`Database`](crate::Database), [`Session`](crate::Session),
/// or [`Transaction`]): the handle chosen at each call supplies the session the execute observes
/// (privilege envelope, pinned snapshot, temp domain), so one statement outlives any session and may
/// be reused across sessions — the cached plan is keyed to the database + committed catalog
/// generation it was resolved against, so DDL, a different database, or a temp-shadowed name re-plans
/// rather than serving a stale plan. Because the cached plan is `Rc<SelectPlan>` (the plan holds a
/// regex `Cell`, so `Arc` buys nothing), a `PreparedStatement` is `!Send` — a non-regression, since
/// the whole query/cursor path is already thread-affine; a host that wants a statement on another
/// thread re-prepares there (a cheap re-parse).
pub struct PreparedStatement {
    ast: Statement,
    /// The resolved-plan cache (`RefCell` for interior mutability — the statement is passed `&`).
    /// Empty until the first cacheable query execute fills it; invalidated automatically when the
    /// catalog generation moves (spec/design/api.md §2.4).
    cache: PreparedCache,
    /// Separately typed prepared-INSERT slot. The parsed AST kind is immutable, so at most one of
    /// the SELECT and INSERT slots can ever fill (spec/design/api.md §2.4).
    insert_cache: RefCell<Option<CachedInsert>>,
}

impl PreparedStatement {
    pub(crate) fn with_plan(mut self, request: &[impl AsRef<str>]) -> Result<Self> {
        let Statement::Select(sel) = &self.ast else {
            return Err(crate::executor::unsupported_plan_request());
        };
        if !self.cache.ast_read || sel.from.as_ref().is_some_and(|r| r.values.is_some()) {
            return Err(crate::executor::unsupported_plan_request());
        }
        self.cache.request = crate::executor::parse_plan_request(request)?;
        Ok(self)
    }

    /// The parsed statement. The public prepared-execution path is on
    /// [`Database`](crate::Database) / [`Session`](crate::Session) / [`Transaction`]
    /// (`prepare` + `execute` / `query`), which dispatch this AST through the
    /// session's lazy-gate lifecycle (spec/design/session.md §2.4); this accessor lets that layer
    /// reach the AST.
    pub(crate) fn ast(&self) -> &Statement {
        &self.ast
    }

    /// The plan cache — reached by the handle `query` paths so a prepared query reuses its
    /// plan across executes (and across sessions of one database).
    pub(crate) fn cache(&self) -> &PreparedCache {
        &self.cache
    }

    pub(crate) fn insert_cache(&self) -> &RefCell<Option<CachedInsert>> {
        &self.insert_cache
    }
}

/// A query cursor yielding one `Result<Row>` per pull. Reads can fail during
/// iteration. [`Rows::cost`] includes the work done so far. Drop the cursor
/// or call [`Rows::close`] to release the snapshot when stopping early.
/// Statements that modify data complete before returning a cursor.
#[must_use = "a cursor does nothing until it is iterated"]
pub struct Rows {
    delivered: i64,
    exhausted: bool,
    closed: bool,
    pub(crate) plan: Option<std::rc::Rc<[PlanNode]>>,
    pub(crate) plan_choices: Vec<String>,
    column_names: std::sync::Arc<[String]>,
    /// The canonical type name of each output column (parallel to `column_names`), carried on the
    /// total `query` seam so a streaming read exposes its types like the materialized [`Outcome`] did
    /// — `i16`/`text`/`decimal`/…, or `unknown` for an untyped NULL column (spec/design/conformance.md
    /// §7). Empty for a non-query statement.
    column_types: std::rc::Rc<[String]>,
    cursor: Cursor,
    /// The command tag for a statement run through the now-total `query` seam (spec/design/api.md §4):
    /// how many rows a DML statement (INSERT/UPDATE/DELETE without RETURNING) touched. `None` for a
    /// SELECT / DDL / transaction control, which carry no count. This is how the exec-side path (`run`)
    /// reads the tag off a drained `Rows` — "run is throw away the rows, keep the count."
    rows_affected: Option<i64>,
    /// Set once iteration has yielded an error; the cursor then yields nothing more.
    failed: bool,
    /// Fired **once** when iteration first hits a terminal error (a drain-time streaming/deferred
    /// fault). Set by the shared-core query path ([`Engine::attach_block_poison`]) for a read inside an
    /// open block, to abort the block — the open-time lane errors are poisoned at the `query` return,
    /// this covers the errors that surface only during the caller's drain. `None` for an autocommit
    /// read or a buffered cursor (whose error surfaces at open, not drain).
    on_error: Option<Box<dyn FnOnce()>>,
    /// The reader-liveness pin (the watermark registration, spec/design/streaming.md §5), released on
    /// `close`/`Drop`. Opaque (`Box<dyn Any>`) so `api.rs` stays free of the shared-core type; its
    /// `Drop` deregisters. `None` for a buffered cursor or a bare single-handle stream (no shared core
    /// to register against).
    _pin: Option<Box<dyn std::any::Any>>,
}

/// A selected operator in preorder. Cost is cumulative.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PlanNode {
    /// Tree depth, starting at zero.
    pub depth: i64,
    /// Operator name.
    pub node: String,
    /// Plan-specific description.
    pub detail: String,
    /// Estimated output rows.
    pub estimated_rows: i64,
    /// Estimated cumulative cost.
    pub estimated_cost: i64,
    /// Inclusive cost, valid when the cursor reached clean EOF.
    pub actual_cost: i64,
    /// Logical rows across all invocations. None until clean EOF or when unavailable.
    pub actual_rows: Option<u64>,
    /// Input rows across invocations.
    pub input_rows: Option<u64>,
    /// Rows rejected by the predicate.
    pub rows_removed: Option<u64>,
    /// Number of operator invocations.
    pub loops: Option<u64>,
    /// Rows used to build the hash table.
    pub hash_build_rows: Option<u64>,
    /// Rows probing the hash table.
    pub hash_probe_rows: Option<u64>,
    pub(crate) frame: usize,
}

impl PlanNode {
    /// Complete only the relationships determined by the measured tree.
    pub(crate) fn finish_rows(nodes: &mut [Self], delivered: i64) {
        if let Some(root) = nodes.first_mut() {
            root.actual_rows = Some(delivered as u64);
        }
        // In reverse preorder, the stack contains each completed subtree
        // once, with the physical left child at the top.
        let mut stack = Vec::<(i64, Option<u64>)>::new();
        for n in nodes.iter_mut().rev() {
            let mut inputs = [None; 2];
            let mut last = None;
            let mut arity = 0;
            while stack.last().is_some_and(|(depth, _)| *depth > n.depth) {
                let (_, rows) = stack.pop().unwrap();
                last = rows;
                if arity < 2 {
                    inputs[arity] = rows;
                }
                arity += 1;
            }
            let [left, right] = inputs;
            let scan = ["Scan ", "Catalog Scan ", "CTE Scan ", "SRF ", "Subquery"]
                .iter()
                .any(|p| n.node.starts_with(p));
            // Standalone scans read every candidate they emit. Scans with
            // a pushed predicate already captured both counts at admission.
            // CTAS WITH NO DATA reports a command row count but has no scan checkpoint.
            if scan && n.loops.is_some() && n.actual_rows.is_some() && n.input_rows.is_none() {
                n.input_rows = n.actual_rows;
            }
            match n.node.as_str() {
                "Hash Join" | "Nested Loop" | "Union" | "Intersect" | "Except" if arity == 2 => {
                    if let (Some(l), Some(r)) = (left, right) {
                        n.input_rows = Some(l + r);
                    }
                    if n.node == "Hash Join" {
                        if n.hash_build_rows.is_none() {
                            n.hash_build_rows = right;
                        }
                        if n.hash_probe_rows.is_none() {
                            n.hash_probe_rows = left;
                        }
                    }
                }
                "WITH" if arity > 0 && n.input_rows.is_none() => {
                    n.input_rows = last;
                }
                "Filter" | "Aggregate" | "Distinct" | "Sort" | "Window" | "Limit" if arity == 1 => {
                    if left.is_some() {
                        n.input_rows = left;
                    }
                    // DISTINCT may be physically fused with ordering. Its
                    // output still bounds the logical Sort above it.
                    if left.is_some() {
                        match n.node.as_str() {
                            "Sort" if n.actual_rows.is_none() || n.actual_rows > left => {
                                n.actual_rows = left
                            }
                            "Window" if n.actual_rows.is_none() => n.actual_rows = left,
                            _ => {}
                        }
                    }
                }
                _ => {}
            }
            if (scan || n.node == "Filter") && n.input_rows.is_some() && n.actual_rows.is_some() {
                n.rows_removed = n
                    .input_rows
                    .zip(n.actual_rows)
                    .and_then(|(input, actual)| input.checked_sub(actual));
            }
            if n.loops.is_none()
                && (n.actual_rows.is_some() || n.input_rows.is_some() || n.actual_cost > 0)
            {
                n.loops = Some(1);
            }
            stack.push((n.depth, n.actual_rows));
        }
    }
}

/// One observed physical executor path. Stages can overlap. Counts other
/// than calls are None when this kernel cannot report complete measurements.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ExecutionPath {
    /// Physical kernel or dispatch boundary, independent of the logical plan.
    pub path: &'static str,
    /// Number of calls to this path.
    pub calls: i64,
    /// Inputs processed, including inputs later filtered out.
    pub rows: Option<u64>,
    /// Input or intermediate tuples constructed, excluding host delivery.
    pub materialized_rows: Option<u64>,
    /// Encoded payload consumed by this decoder, excluding headers.
    pub decoded_bytes: Option<u64>,
}

/// A snapshot of ordinary cursor execution. Complete means clean exhaustion.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ExecutionStats<'a> {
    /// Rows delivered so far.
    pub actual_rows: i64,
    /// Cost charged so far.
    pub actual_cost: i64,
    /// Whether iteration reached clean EOF.
    pub complete: bool,
    /// Empty unless capture_plan is enabled and a plan is available.
    /// The first node holds the statement estimates.
    pub plan: &'a [PlanNode],
    /// Replayable root decisions. Empty when capture is disabled or unsupported.
    pub plan_choices: &'a [String],
    /// Physical diagnostics when capture_paths is enabled, after clean EOF.
    pub paths: &'a [ExecutionPath],
}

impl Rows {
    /// Observe the cursor without advancing it, including after close.
    pub fn stats(&self) -> ExecutionStats<'_> {
        ExecutionStats {
            actual_rows: self.delivered,
            actual_cost: self.cost(),
            complete: self.exhausted,
            plan_choices: &self.plan_choices,
            paths: match &self.cursor {
                Cursor::Streaming(stream) if self.exhausted => stream.paths(),
                _ => &[],
            },
            plan: self
                .plan
                .as_deref()
                .unwrap_or_else(|| self.cursor.deferred_plan()),
        }
    }

    /// Wrap a materialized [`Outcome`] as a `Rows`. **Total**: a non-query statement is observably a
    /// `Rows` with no output columns — an empty buffered cursor seeded with the accrued cost, carrying
    /// the command tag (rows-affected). This is the single exec/query seam: the exec-side path (`run`)
    /// drains-and-discards such a `Rows` and returns the tag, so `query` on a statement that produces
    /// no rows is valid, not a `42601` (the effect-then-error bug this removes — a write reached here
    /// after `dispatch` already committed it; spec/design/api.md §11).
    pub(crate) fn from_outcome(
        outcome: Outcome,
        account: crate::cost::QueryAccount,
        cost_ceiling: Option<EngineError>,
    ) -> Rows {
        match outcome {
            Outcome::Query {
                column_names,
                column_types,
                rows,
                cost,
            } => Rows {
                column_names: std::sync::Arc::from(column_names),
                column_types: std::rc::Rc::from(column_types),
                cursor: Cursor::buffered(rows, cost, account, cost_ceiling),
                rows_affected: None,
                failed: false,
                delivered: 0,
                exhausted: false,
                closed: false,
                plan: None,
                plan_choices: Vec::new(),
                on_error: None,
                _pin: None,
            },
            Outcome::Statement {
                cost,
                rows_affected,
            } => Rows {
                column_names: std::sync::Arc::from(Vec::new()),
                column_types: std::rc::Rc::from(Vec::new()),
                cursor: Cursor::buffered(Vec::new(), cost, account, cost_ceiling),
                rows_affected,
                failed: false,
                delivered: 0,
                exhausted: false,
                closed: false,
                plan: None,
                plan_choices: Vec::new(),
                on_error: None,
                _pin: None,
            },
        }
    }

    /// Wrap a lazy streaming pull source as a `Rows` cursor (S3, spec/design/streaming.md §4),
    /// carrying the resolved output column names and types.
    pub(crate) fn from_streaming(
        column_names: impl Into<std::sync::Arc<[String]>>,
        column_types: impl Into<std::rc::Rc<[String]>>,
        source: Box<dyn crate::cursor::RowStream>,
    ) -> Rows {
        Rows {
            column_names: column_names.into(),
            column_types: column_types.into(),
            cursor: Cursor::streaming(source),
            rows_affected: None,
            failed: false,
            delivered: 0,
            exhausted: false,
            closed: false,
            plan: None,
            plan_choices: Vec::new(),
            on_error: None,
            _pin: None,
        }
    }

    /// Attach the reader-liveness pin (the watermark registration, streaming.md §5) — the shared core
    /// registers the snapshot version and hands the deregistering guard here, so it is released when
    /// the cursor is closed or dropped.
    pub(crate) fn attach_pin(&mut self, pin: Box<dyn std::any::Any>) {
        self._pin = Some(pin);
    }

    /// Record a callback fired once when iteration first hits a terminal error
    /// ([`Engine::attach_block_poison`] uses it to abort an open block on a drain-time read fault).
    pub(crate) fn attach_error_hook(&mut self, hook: Box<dyn FnOnce()>) {
        self.on_error = Some(hook);
    }

    /// The output column names of the query result.
    pub fn column_names(&self) -> &[String] {
        &self.column_names
    }

    /// The canonical type name of each output column (parallel to [`column_names`](Rows::column_names);
    /// empty for a non-query statement) — `i16`/`text`/`decimal`/…, or `unknown` for an untyped NULL
    /// column (spec/design/conformance.md §7).
    pub fn column_types(&self) -> &[String] {
        &self.column_types
    }

    /// The command tag of the statement run through the total `query` seam (spec/design/api.md §4):
    /// `Some(n)` rows touched by a DML statement (INSERT/UPDATE/DELETE without RETURNING); `None` for
    /// a SELECT / DDL / transaction control, which carry no count. The exec-side `run` reads this off a
    /// drained `Rows`.
    pub fn rows_affected(&self) -> Option<u64> {
        self.rows_affected.map(|n| n as u64)
    }

    /// The deterministic execution cost accrued by the query (CLAUDE.md §13). Final once the
    /// cursor is drained (streaming.md §6); for a buffered cursor it is final immediately.
    pub fn cost(&self) -> i64 {
        self.cursor.cost()
    }

    /// Admit a row an engine-owned collector appends while draining this cursor (spec/design/memory.md
    /// §5.1), against the statement's query-memory budget. A `54P05` here is a statement failure: it
    /// fires the block-poison hook like a mid-drain error.
    pub(crate) fn admit_collected(&mut self, row: &[Value]) -> Result<()> {
        // A rejected admission reports a reached cost ceiling instead (memory.md §2).
        let r = self
            .cursor
            .query_account()
            .admit_row(row)
            .map_err(|e| self.cursor.guard_cost().err().unwrap_or(e));
        if r.is_err()
            && let Some(hook) = self.on_error.take()
        {
            hook();
        }
        r
    }

    /// Release the read snapshot the cursor pins (spec/design/streaming.md §5): drops the watermark
    /// pin (deregistering, advancing the reclamation watermark) and marks the cursor closed.
    /// Idempotent; a no-op for a buffered cursor (it pins nothing). Draining to exhaustion and `Drop`
    /// are the other release paths.
    pub fn close(&mut self) {
        self.closed = matches!(self.cursor, Cursor::Streaming(_));
        self.cursor.close();
        self._pin = None;
    }
}

/// Drain a total-`query` cursor to exhaustion and return its command tag as an affected-row count
/// (`0` for a SELECT / DDL / transaction control, which carry no count — matching PostgreSQL). This is
/// the shared exec-side lowering — "run the `query` seam, throw away the rows, keep the tag" — behind
/// every `execute*`/`run` method (spec/design/api.md §11). A write already ran at the `query` call; a
/// SELECT run this way streams to completion (O(1) peak, releasing its pin on drop). The full drain
/// surfaces a mid-drain streaming error (a `54P01` cost abort, `57014` cancellation, or an arithmetic
/// trap — streaming.md §6) rather than silently dropping it.
pub(crate) fn drain_affected(mut rows: Rows) -> Result<u64> {
    for row in rows.values() {
        row?;
    }
    Ok(rows.rows_affected().unwrap_or(0))
}

/// Iterating a cursor yields each row as a `Result`: a streaming read can fail part-way through
/// (a `54P01` cost abort, `57014` cancellation, an arithmetic trap, a read fault — streaming.md §6),
/// and that failure is an `Err` item rather than a silently shortened result. After an `Err` the
/// cursor yields nothing more. Collect with `rows.collect::<Result<Vec<_>>>()`.
impl Iterator for Rows {
    type Item = Result<crate::Row>;

    fn next(&mut self) -> Option<Self::Item> {
        self.next_values().map(|result| {
            result.map(|values| crate::Row {
                names: self.column_names.clone(),
                values,
            })
        })
    }
}

impl Rows {
    /// Stream the remaining rows as raw values, skipping the reference to
    /// column names on each [`Row`](crate::Row). This borrows the same cursor,
    /// so you can resume typed iteration or read [`Rows::stats`] afterward.
    pub fn values(&mut self) -> impl Iterator<Item = Result<Vec<Value>>> + '_ {
        std::iter::from_fn(|| self.next_values())
    }

    fn next_values(&mut self) -> Option<Result<Vec<Value>>> {
        if self.failed || self.closed || self.exhausted {
            return None;
        }
        match self.cursor.next_row() {
            Ok(Some(row)) => {
                self.delivered += 1;
                Some(Ok(row))
            }
            Ok(None) => {
                self.cursor.finish_plan(&mut self.plan);
                if let Some(plan) = &mut self.plan {
                    PlanNode::finish_rows(std::rc::Rc::make_mut(plan), self.delivered);
                }
                self.exhausted = true;
                None
            }
            Err(e) => {
                self.failed = true;
                // Fire the block-poison hook once (transactions.md §6): a drain-time read fault inside
                // an open block aborts it, so the next statement is `25P02` rather than wrongly running.
                if let Some(hook) = self.on_error.take() {
                    hook();
                }
                Some(Err(e))
            }
        }
    }
}

/// Access requested when starting a transaction.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum AccessMode {
    /// Pin the current snapshot without blocking a writer.
    ReadOnly,
    /// Acquire the writer gate before returning.
    ReadWrite,
}

enum Owner<'a> {
    Borrowed(&'a mut Session),
    Owned(Box<Session>),
}

/// An explicit transaction. Dropping the guard rolls back unfinished work.
#[must_use = "dropping a transaction rolls it back"]
pub struct Transaction<'a> {
    owner: Owner<'a>,
    done: bool,
}

pub(crate) fn invalid_transaction_termination() -> EngineError {
    EngineError::new(
        SqlState::InvalidTransactionTermination,
        "invalid transaction termination",
    )
}

impl<'a> Transaction<'a> {
    pub(crate) fn borrow(session: &'a mut Session) -> Self {
        Self {
            owner: Owner::Borrowed(session),
            done: false,
        }
    }

    pub(crate) fn own(session: Session) -> Self {
        Self {
            owner: Owner::Owned(Box::new(session)),
            done: false,
        }
    }

    fn session(&self) -> &Session {
        match &self.owner {
            Owner::Owned(s) => s,
            Owner::Borrowed(s) => s,
        }
    }
    fn session_mut(&mut self) -> &mut Session {
        match &mut self.owner {
            Owner::Owned(s) => s,
            Owner::Borrowed(s) => s,
        }
    }

    /// Run a statement against this transaction. SQL COMMIT and ROLLBACK are rejected.
    pub fn query(
        &mut self,
        sql: impl crate::Statement,
        params: impl crate::Params,
    ) -> Result<Rows> {
        self.session_mut().statement(sql, params, true)
    }

    /// Prepare reusable SQL in the current session.
    pub fn prepare(&self, sql: &str) -> Result<PreparedStatement> {
        self.session().prepare(sql)
    }

    /// Run a script inside this transaction.
    pub fn execute_script(&mut self, sql: &str) -> Result<crate::ScriptSummary> {
        self.session_mut().execute_script(sql)
    }

    /// Render a value using the current time zone.
    pub fn render(&self, v: &Value) -> Result<String> {
        self.session().render(v)
    }

    /// Publish the work. An aborted block rolls back and returns `25P02`.
    pub fn commit(mut self) -> Result<()> {
        let result = self.session_mut().commit();
        self.done = true;
        result
    }
    /// Discard the work and release the snapshot or writer gate.
    pub fn rollback(mut self) -> Result<()> {
        let result = self.session_mut().rollback();
        self.done = true;
        result
    }
}

impl Drop for Transaction<'_> {
    fn drop(&mut self) {
        if !self.done {
            let _ = self.session_mut().rollback();
        }
    }
}

impl Engine {
    /// Parse one statement from `sql`, first enforcing this handle's `max_sql_length` input-size
    /// limit (CLAUDE.md §13; spec/design/api.md §8, cost.md §7). The §13 input-size gate: an
    /// over-limit statement is rejected with `54000` **before** lexing, so unbounded untrusted
    /// input cannot exhaust parse memory/CPU (the cost meter cannot catch this — parsing precedes
    /// metering). `max_sql_length == 0` is unlimited. **Every** handle-bound parse path routes
    /// through here (`execute`/`execute_params`/`prepare`/the read handle), so the per-handle
    /// limit has no hole. The byte length is `sql.len()` (Rust `&str` is UTF-8).
    pub(crate) fn parse(&self, sql: &str) -> Result<Statement> {
        let max = self.session.max_sql_length;
        if max > 0 && sql.len() > max {
            return Err(EngineError::new(
                SqlState::ProgramLimitExceeded,
                format!("SQL statement exceeds the maximum length of {max} bytes"),
            ));
        }
        Parser::parse_sql(sql)
    }

    /// Parse `sql` once into a reusable prepared statement (spec/design/api.md §2.4). Parse
    /// errors (`42601`, …) and the `54000` input-size limit surface here.
    pub fn prepare(&self, sql: &str) -> Result<PreparedStatement> {
        // A parse error inside an open block aborts it (transactions.md §6).
        let ast = self.parse(sql).map_err(|e| self.poison_on_lane_err(e))?;
        Ok(PreparedStatement {
            cache: PreparedCache {
                ast_read: !crate::executor::stmt_is_write(&ast),
                ..Default::default()
            },
            ast,
            insert_cache: RefCell::new(None),
        })
    }

    /// One-shot: parse + run `sql`, binding `params` to its `$N` placeholders, and return the
    /// affected-row count (`0` for a SELECT / DDL / transaction control). Exec-side sugar over the
    /// total [`query`](Engine::query) seam — run, drain-and-discard the rows, return the tag (§11).
    pub fn execute(&mut self, sql: &str, params: &[Value]) -> Result<u64> {
        drain_affected(self.query(sql, params)?)
    }

    /// One-shot: parse + run a **query** `sql`, binding `params`, returning a row cursor. A
    /// single-table no-blocking-operator read is served by a **lazy streaming** cursor
    /// (spec/design/streaming.md §4, S3); a blocking read (`ORDER BY`/`DISTINCT`/aggregate/window/
    /// join) is served by a **lazy buffered** cursor (S4) that buffers the input but yields the output
    /// one row at a time. Both pull over a pinned snapshot with bounded peak *output* memory and a
    /// caller early-exit; a top-level set operation / pure-query `WITH` is served by a **lazy deferred**
    /// cursor (streaming.md §7) that defers the run to the first pull and yields the result one row at a
    /// time. (This is the bare single-handle [`Engine`]; the watermark pin lives on the shared-core
    /// [`Session`](crate::Session) path.)
    pub fn query(&mut self, sql: &str, params: &[Value]) -> Result<Rows> {
        // A parse error inside an open block aborts it (transactions.md §6).
        let ast = self.parse(sql).map_err(|e| self.poison_on_lane_err(e))?;
        self.query_ast(ast, params)
    }

    /// Route an already-parsed query AST through the lazy streaming / buffered / deferred lanes,
    /// falling back to the materialized `execute_stmt_params` for a shape no lazy lane covers
    /// (a write, a `nextval`/`setval` SELECT, a data-modifying `WITH`). Shared by [`query`](Engine::query)
    /// (parse-then-route) and [`PreparedStatement::query`](crate::PreparedStatement) (route the prepared
    /// AST), so a prepared query streams identically to an ad-hoc one. (The bare single-handle
    /// [`Engine`]; the watermark pin lives on the shared-core [`Session`](crate::Session) path.)
    pub(crate) fn query_ast(&mut self, ast: Statement, params: &[Value]) -> Result<Rows> {
        self.query_ast_cached(&ast, params, None, None)
    }

    /// [`query_ast`](Engine::query_ast) with an optional prepared-statement plan cache: a scan-shaped
    /// SELECT plans exactly once (`try_scan_query`) and, when `cache` is `Some`, reuses that plan
    /// across executes over an unchanged catalog — skipping planning entirely (spec/design/api.md
    /// §2.4). The ad-hoc [`query`](Engine::query) passes `None` (still plans once). The AST is borrowed
    /// and cloned only for the materialized fallback (a write / set-op / WITH — never cached).
    pub(crate) fn query_ast_cached(
        &mut self,
        ast: &Statement,
        params: &[Value],
        cache: Option<&PreparedCache>,
        insert_cache: Option<&RefCell<Option<CachedInsert>>>,
    ) -> Result<Rows> {
        // A read served by a lazy lane skips the materialized `execute_stmt_params`, so enforce the
        // read-path admission gates (25P02 / 54P02 / 42501) up front — reads only (transaction control
        // must work in a failed block; a write is gated inside dispatch on the fall-through). Keeps the
        // bare-engine `query` a safe total seam (CLAUDE.md §13).
        if !ast.is_transaction_control()
            && !self.query_is_write(ast, cache)
            && let Err(e) = self.gate_read_lanes(ast)
        {
            return Err(self.poison_on_lane_err(e));
        }
        match self.try_scan_query(ast, params, cache) {
            Err(e) => return Err(self.poison_on_lane_err(e)),
            Ok(Some(mut rows)) => {
                self.attach_block_poison(&mut rows);
                return Ok(rows);
            }
            Ok(None) => {}
        }
        match self.try_deferred_query(ast, params, cache) {
            Err(e) => return Err(self.poison_on_lane_err(e)),
            Ok(Some(mut rows)) => {
                self.attach_block_poison(&mut rows);
                return Ok(rows);
            }
            Ok(None) => {}
        }
        // The fall-through handles transaction control (a nested BEGIN's 25001 must NOT poison) and
        // self-poisons on a regular statement error (`execute_stmt_params`), so its nuanced poisoning
        // is left intact — only the lazy-lane reads above, which bypass it, are poisoned here.
        let outcome = self.execute_stmt_params_cached(ast.clone(), params, insert_cache)?;
        let cost_ceiling = self.session.finished_cost_guard(outcome.cost());
        Ok(Rows::from_outcome(
            outcome,
            self.session.query_account(),
            cost_ceiling,
        ))
    }

    /// Run a multi-statement `sql` **script** on the default session (spec/design/session.md §4.2):
    /// split it with [`split_statements`](crate::split::split_statements), run each statement in
    /// order, **discard the result rows** (keeping only counts), and return the `O(1)`
    /// [`ScriptSummary`] (`statements_run` / `rows_affected_total` / `cost`). The dominant
    /// migration/import path — "run this script; I only care that it succeeded."
    ///
    /// - **`Idle` at entry** ⇒ the whole run is **one implicit transaction**, all-or-nothing: a
    ///   statement error rolls the wrapper back (nothing is committed) and returns that error.
    /// - **`Open` at entry** ⇒ the run **joins** that transaction (no wrapper, no auto-commit); a
    ///   mid-run error leaves the block `Failed` for the caller to roll back.
    /// - **In-script transaction control** (`BEGIN`/`COMMIT`/`ROLLBACK`) is **`0A000`** — the
    ///   implicit wrapper owns the boundary (partitioning is deferred, session.md §11). A host that
    ///   needs self-managed transactions writes its own `split_statements` loop instead.
    pub fn execute_script(&mut self, sql: &str) -> Result<crate::executor::ScriptSummary> {
        // We own an implicit wrapper iff the session is Idle at entry. `begin_tx(None)` honors the
        // handle's read-only mode (READ ONLY wrapper on a read-only handle — a write inside is
        // 25006, exactly like autocommit).
        let owns_wrapper = !self.in_transaction();
        if owns_wrapper {
            self.begin_tx(None)?;
        }
        match self.run_script_body(sql) {
            Ok(summary) => {
                if owns_wrapper {
                    self.commit()?; // publish the all-or-nothing run
                }
                Ok(summary)
            }
            Err(e) => {
                if owns_wrapper {
                    let _ = self.rollback(); // discard everything; surface the original error
                }
                Err(e)
            }
        }
    }

    /// The body of [`execute_script`](Engine::execute_script): split, then run each statement on
    /// the current transaction. Separated so the wrapper's commit/rollback in `execute_script` runs
    /// on either the `Ok` or the `Err` path with no duplication — and so [`Session::execute_script`]
    /// (crate::Session) can reuse it under a shared-core-aware wrapper (session.md §2.4).
    pub(crate) fn run_script_body(&mut self, sql: &str) -> Result<crate::executor::ScriptSummary> {
        let mut summary = crate::executor::ScriptSummary::default();
        // The characters before the current statement, counted incrementally: a statement's error
        // position is shifted into the script's coordinates (spec/design/error-fields.md §10.1).
        let (mut counted, mut before) = (0usize, 0u32);
        for span in crate::split::split_statements(sql) {
            before += sql[counted..span.offset()].chars().count() as u32;
            counted = span.offset();
            let ast = self
                .parse(span.text())
                .map_err(|e| e.shift_position(before))?;
            // Transaction control inside a script is the v1 narrowing (session.md §4.2): the implicit
            // wrapper owns the boundary, so BEGIN/COMMIT/ROLLBACK is 0A000 (partitioning deferred).
            if ast.is_transaction_control() {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "transaction control (BEGIN/COMMIT/ROLLBACK) is not supported inside execute_script; \
                     use split_statements to run a self-managed multi-statement transaction",
                ));
            }
            let outcome = self
                .execute_stmt_params(ast, &[])
                .map_err(|e| e.shift_position(before))?;
            summary.statements_run += 1;
            if let Outcome::Statement {
                rows_affected: Some(n),
                ..
            } = &outcome
            {
                summary.rows_affected_total += *n;
            }
            summary.cost += outcome.cost();
        }
        Ok(summary)
    }
}

// ───────────────────────── white-box test seam (`query_outcome`) ─────────────────────────
// The public API has one result type — `Rows` (a non-query statement is a `Rows` with no output
// columns, carrying the command tag). These `#[cfg(test)]` helpers drain that real `query` cursor into
// an `Outcome` so a test asserts on the full result set + tag at once — the shape the removed
// `execute -> Outcome` API returned, but built over the seam callers actually use (CLAUDE.md §10:
// prefer the real surface; a helper exists only for what a bare cursor makes verbose — draining every
// row). They are inherent `pub(crate)` methods, so every in-crate test module calls `x.query_outcome(..)`
// with no extra import. The Go core's `helpers_test.go` (`queryOutcome`/`drainOutcome`) is the mirror.

/// Drain a total-`query` cursor into an [`Outcome`]: a cursor carrying output columns materializes to
/// `Outcome::Query`; a no-column cursor IS a non-query statement, materializing to `Outcome::Statement`
/// from its command tag. Cost + rows-affected are read after the drain (a streaming cursor accrues cost
/// as it is pulled).
#[cfg(test)]
pub(crate) fn drain_to_outcome(mut rows: Rows) -> Result<Outcome> {
    let column_names = rows.column_names().to_vec();
    let column_types = rows.column_types().to_vec();
    let out_rows = rows.values().collect::<Result<Vec<_>>>()?;
    let cost = rows.cost();
    if column_names.is_empty() {
        Ok(Outcome::Statement {
            cost,
            rows_affected: rows.rows_affected,
        })
    } else {
        Ok(Outcome::Query {
            column_names,
            column_types,
            rows: out_rows,
            cost,
        })
    }
}

#[cfg(test)]
impl Transaction<'_> {
    /// Run `sql` through the real total-`query` seam and materialize the cursor into an [`Outcome`]
    /// (white-box test helper — see [`drain_to_outcome`]).
    pub(crate) fn query_outcome(&mut self, sql: &str, params: &[Value]) -> Result<Outcome> {
        drain_to_outcome(self.query(sql, params)?)
    }
}

#[cfg(test)]
impl crate::Database {
    pub(crate) fn query_outcome(&mut self, sql: &str, params: &[Value]) -> Result<Outcome> {
        drain_to_outcome(self.query(sql, params)?)
    }
}

#[cfg(test)]
impl crate::Session {
    pub(crate) fn query_outcome(&mut self, sql: &str, params: &[Value]) -> Result<Outcome> {
        drain_to_outcome(self.query(sql, params)?)
    }
}

impl std::fmt::Debug for PreparedStatement {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("PreparedStatement").finish_non_exhaustive()
    }
}

impl std::fmt::Debug for Rows {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Rows")
            .field("stats", &self.stats())
            .finish_non_exhaustive()
    }
}

impl std::fmt::Debug for Transaction<'_> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Transaction")
            .field("status", &self.session().status())
            .finish_non_exhaustive()
    }
}
