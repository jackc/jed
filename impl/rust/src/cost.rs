//! Deterministic cost meter (CLAUDE.md §13).
//!
//! A `Meter` accrues the execution cost of a query from the shared unit weights in
//! [`crate::costs::COSTS`] (generated from spec/cost/schedule.toml). The cost of a given
//! `(query, database state)` is fully deterministic and **identical across every core**
//! — a CLAUDE.md §8 divergence hotspot, asserted in the conformance corpus. The accrual
//! *sites* (which executor / evaluator / storage line charges which unit) are hand-written
//! here and in `executor.rs`; only the weights are shared data. See spec/design/cost.md.
//!
//! The meter enforces **two** independent ceilings at bounded checkpoints.
//! A debit can pay for several operations. A checked debit can use the same
//! comparisons to enforce the limits (cost.md §6).
//!
//! - **Per-statement** `max_cost` → `54P01` (spec/design/cost.md §6): the statement's own accrued
//!   cost reaching the caller-set ceiling.
//! - **Per-session** `lifetime_max_cost` → `54P02` (spec/design/session.md §5.4): the session's
//!   *cumulative* cost reaching the budget. The meter live-charges its units into the session's
//!   cumulative total (a shared [`Rc<Cell<i64>>`]), so an aborted statement's partial cost counts
//!   automatically and the cumulative is session state that survives a transaction rollback.

use std::cell::Cell;
use std::rc::Rc;

use crate::cancel::CancellationToken;
use crate::error::{EngineError, Result, SqlState};

/// The session lifetime-budget handle a [`Meter`] carries (spec/design/session.md §5.4): a shared
/// reference to the session's cumulative cost total plus the budget. The meter charges every unit
/// into `total` (live), so the cumulative is always current — partial cost of an aborted statement
/// is already folded in, with no separate end-of-statement step. `limit <= 0` ⇒ the cumulative is
/// still **tracked** (the gauge stays readable) but **never aborts**.
#[derive(Clone)]
pub struct Lifetime {
    /// The session's running cumulative cost (spec/design/session.md §5.4). Shared with the
    /// [`Session`](crate::Session): the meter live-charges into it, the session reads it back as the
    /// `lifetime_cost()` gauge and checks it at statement admission.
    pub total: Rc<Cell<i64>>,
    /// The session's cumulative cost budget, or `0` for **unlimited** (track-only).
    pub limit: i64,
}

/// Releases that exceeded their account's balance — always an engine accounting bug. Read by the
/// conformance harness's whole-corpus accounting mode (`mise run conformance:query_memory`).
pub static QUERY_MEMORY_UNDERFLOWS: std::sync::atomic::AtomicU64 =
    std::sync::atomic::AtomicU64::new(0);

thread_local! {
    /// The highest balance any account on this thread has reached since the last reset — the
    /// minimal passing `max_query_memory_bytes` of the statement just run. The conformance harness's
    /// peak mode (`mise run conformance:query_memory`) compares it across cores for every record.
    /// Per thread, as a statement's accounts are (`Rc`): tests running in parallel threads never see
    /// each other's balances.
    static QUERY_MEMORY_PEAK: Cell<i64> = const { Cell::new(0) };
}

/// This thread's query-memory peak since [`reset_query_memory_peak`] (tooling).
pub fn query_memory_peak() -> i64 {
    QUERY_MEMORY_PEAK.with(Cell::get)
}

/// Reset this thread's query-memory peak to 0 (tooling).
pub fn reset_query_memory_peak() {
    QUERY_MEMORY_PEAK.with(|p| p.set(0));
}

/// Raise this thread's query-memory peak to `used` if it is higher.
pub(crate) fn note_query_memory_peak(used: i64) {
    QUERY_MEMORY_PEAK.with(|p| p.set(p.get().max(used)));
}

/// A statement's live query-memory account (spec/design/memory.md §2): the shared running total and
/// the budget (`limit <= 0` ⇒ unlimited). Cloned into every meter of the statement and into the
/// cursor that outlives it, so all of them reserve against one total.
#[derive(Clone, Default)]
pub(crate) struct QueryAccount {
    pub(crate) used: Rc<Cell<i64>>,
    pub(crate) limit: i64,
    /// The transaction's pending writes the account holds (memory.md §7): the opening balance, moved
    /// by each within-statement sync ([`QueryAccount::sync_pending`]). The statement's releases
    /// return only what it reserved, so none may take `used` below this. Shared like `used`.
    pub(crate) floor: Rc<Cell<i64>>,
}

impl QueryAccount {
    #[inline]
    pub(crate) fn active(&self) -> bool {
        self.limit > 0
    }

    /// Reserve `bytes`, or fail `54P05` when `used + bytes > limit` (equality allowed).
    pub(crate) fn reserve(&self, bytes: i64) -> Result<()> {
        if self.try_reserve(bytes) {
            return Ok(());
        }
        Err(EngineError::new(
            SqlState::QueryMemoryLimitExceeded,
            format!("query memory exceeded the limit of {} bytes", self.limit),
        ))
    }

    /// Reserve `bytes` if they fit; `false` (nothing reserved) when `used + bytes > limit`.
    pub(crate) fn try_reserve(&self, bytes: i64) -> bool {
        if self.limit <= 0 {
            return true;
        }
        if bytes > self.limit - self.used.get() {
            return false;
        }
        let used = self.used.get() + bytes;
        self.used.set(used);
        note_query_memory_peak(used);
        true
    }

    /// Return `bytes`; never errors, never below the opening balance (`floor`).
    pub(crate) fn release(&self, bytes: i64) {
        if self.limit <= 0 {
            return;
        }
        let used = self.used.get();
        let floor = self.floor.get();
        if bytes > used - floor {
            // An accounting bug (a release without its reservation). Clamp, and count it so the
            // conformance harness's accounting mode can fail the record that caused it.
            QUERY_MEMORY_UNDERFLOWS.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
            self.used.set(floor.min(used));
            return;
        }
        self.used.set(used - bytes);
    }

    /// Bring the held pending writes to `pending`, the transaction's current pending bytes (the
    /// within-statement check, memory.md §7.3): growth is reserved and can fail `54P05`; a shrink
    /// (a write that displaced a version the transaction staged) returns the difference.
    pub(crate) fn sync_pending(&self, pending: i64) -> Result<()> {
        if self.limit <= 0 {
            return Ok(());
        }
        let floor = self.floor.get();
        if pending > floor {
            self.reserve(pending - floor)?;
        } else {
            self.used.set(self.used.get() - (floor - pending));
        }
        self.floor.set(pending);
        Ok(())
    }

    /// Admit a projected row (memory.md §5.1).
    pub(crate) fn admit_row(&self, row: &[crate::value::Value]) -> Result<()> {
        if !self.active() {
            return Ok(());
        }
        self.reserve(crate::memsize::row_bytes(row))
    }

    /// Release a projected row leaving engine ownership (memory.md §5.3).
    pub(crate) fn release_row(&self, row: &[crate::value::Value]) {
        if self.active() {
            self.release(crate::memsize::row_bytes(row));
        }
    }

    /// The bytes of a buffer of projected rows, or `0` when unlimited (nothing is measured).
    pub(crate) fn measure_rows(&self, rows: &[Vec<crate::value::Value>]) -> i64 {
        if !self.active() {
            return 0;
        }
        rows.iter().map(|r| crate::memsize::row_bytes(r)).sum()
    }
}

/// The query-memory charge an operator-state structure holds (spec/design/memory.md §6): the bytes it
/// has reserved against the statement's account and not yet returned. Released explicitly at the
/// structure's spec'd release point; dropping it returns whatever is still held, so an error path
/// never strands a charge. Inert (and free) when the account is unlimited.
#[derive(Default)]
pub(crate) struct StateCharge {
    acct: QueryAccount,
    held: i64,
}

impl StateCharge {
    pub(crate) fn new(acct: QueryAccount) -> Self {
        StateCharge { acct, held: 0 }
    }

    /// A fresh, empty charge against the same account (an inert charge stays inert).
    pub(crate) fn sibling(&self) -> Self {
        StateCharge::new(self.acct.clone())
    }

    /// Whether the account has a finite budget — callers skip measuring otherwise.
    #[inline]
    pub(crate) fn active(&self) -> bool {
        self.acct.active()
    }

    /// Reserve `bytes` through `meter` (so a rejection consults the cost guard first, memory.md §6.7).
    pub(crate) fn reserve(&mut self, meter: &mut Meter, bytes: i64) -> Result<()> {
        if !self.acct.active() {
            return Ok(());
        }
        meter.reserve_query(bytes)?;
        self.held += bytes;
        Ok(())
    }

    /// Reserve `bytes` straight against the account, for a structure with no meter in reach. The
    /// caller wraps the outcome in [`Meter::cost_first`] (memory.md §6.7).
    pub(crate) fn reserve_direct(&mut self, bytes: i64) -> Result<()> {
        if !self.acct.active() {
            return Ok(());
        }
        self.acct.reserve(bytes)?;
        self.held += bytes;
        Ok(())
    }

    /// Reserve `bytes` straight against the account if they fit, for a spill-capable structure: `false`
    /// (nothing reserved) tells it to spill instead of failing `54P05` (memory.md §6.6).
    pub(crate) fn try_reserve_direct(&mut self, bytes: i64) -> bool {
        if !self.acct.try_reserve(bytes) {
            return false;
        }
        if self.acct.active() {
            self.held += bytes;
        }
        true
    }

    /// Return `bytes` of this structure's charge.
    pub(crate) fn release(&mut self, bytes: i64) {
        if !self.acct.active() {
            return;
        }
        self.acct.release(bytes);
        self.held -= bytes;
    }

    /// Return everything this structure still holds.
    pub(crate) fn release_all(&mut self) {
        if self.held != 0 {
            self.acct.release(self.held);
            self.held = 0;
        }
    }

    /// The bytes currently held.
    pub(crate) fn held(&self) -> i64 {
        self.held
    }
}

impl Drop for StateCharge {
    fn drop(&mut self) {
        self.release_all();
    }
}

/// The cost of one storage read block: `pages` logical page reads plus `slabs` decompressed
/// large-value slabs (cost.md §3).
#[inline]
pub(crate) fn block_cost(pages: usize, slabs: usize) -> i64 {
    crate::costs::COSTS.page_read * pages as i64
        + crate::costs::COSTS.value_decompress * slabs as i64
}

/// The up-front units of a scan that may point-fetch table rows: `(page_read nodes,
/// value_decompress slabs, index_fetch rows)`. A secondary B-tree, GIN, or GiST gather counts one
/// fetch per table row it point-looks-up after the index admitted it (cost.md §3 "index_fetch"), and
/// a PK bound or key set one per point descent (a whole-key interval) in a table of more than one
/// leaf; a table scan or PK range counts none.
pub(crate) type ScanUnits = (usize, usize, usize);

/// [`block_cost`] plus the block's `index_fetch` charge.
#[inline]
pub(crate) fn fetch_block_cost(pages: usize, slabs: usize, fetches: usize) -> i64 {
    block_cost(pages, slabs) + crate::costs::COSTS.index_fetch * fetches as i64
}

/// A [`Meter`]'s state at the start of a lane attempt that may be discarded (cost.md §6.1).
pub(crate) struct MeterMark {
    accrued: i64,
    lifetime: Option<i64>,
    scalar_bytes: i64,
    query_used: i64,
    query_peak: i64,
}

/// Accrues deterministic execution cost and enforces an optional per-statement ceiling **and** an
/// optional per-session budget (CLAUDE.md §13; spec/design/session.md §5.4). Threaded by `&mut`
/// through the executor and the recursive expression evaluator; the accrued (per-statement) total is
/// reported on `Outcome`, while the session cumulative is updated live through [`Lifetime`].
#[derive(Default)]
pub struct Meter {
    pub(crate) scalar_bytes: Rc<Cell<i64>>,
    pub(crate) scalar_limit: i64,
    /// The statement's live query-memory account (spec/design/memory.md §2), shared by every meter
    /// of the statement like `scalar_bytes`; an unlimited account never computes a size.
    pub(crate) query: QueryAccount,
    /// Total cost accrued so far **for this statement** (CLAUDE.md §13) — the figure reported on
    /// `Outcome` and asserted by the `# cost:` directive. `i64` mirrors the engine's native integer;
    /// the per-statement ceiling compares against this counter.
    pub accrued: i64,
    /// The caller-set per-statement cost ceiling, or `0` (the default) for **unlimited**. A positive
    /// value bounds an untrusted query: once accrued cost reaches it, the next
    /// [`guard`](Meter::guard) aborts with `54P01` (spec/design/cost.md §6). Carried from the
    /// session's `max_cost` setting (spec/design/api.md §8).
    pub limit: i64,
    /// The session lifetime budget (spec/design/session.md §5.4), or `None` for a meter with no
    /// session context (the unit-test / build-meter path). When present, every [`charge`](Meter::charge)
    /// also accrues into the session's cumulative total, and [`guard`](Meter::guard) aborts with
    /// `54P02` once that cumulative reaches the budget.
    lifetime: Option<Lifetime>,
    /// Operation-owned cancellation state, sampled independently of cost enforcement.
    cancel: Option<CancellationToken>,
    /// The nested charges ([`charge_nested`](Meter::charge_nested)) this meter received: a scratch
    /// meter's caller forwards them, so a subquery that unmetered work runs on first use still
    /// charges the statement (cost.md "Subqueries").
    pub(crate) nested: i64,
}

impl Meter {
    /// Admit cumulative logical scalar allocation before constructing it. Zero uses the default.
    pub fn reserve_scalar(&mut self, bytes: i64) -> Result<()> {
        let limit = if self.scalar_limit > 0 {
            self.scalar_limit
        } else {
            crate::costs::DEFAULT_SCALAR_BYTES
        };
        if bytes > limit - self.scalar_bytes.get() {
            return Err(EngineError::new(
                SqlState::ScalarMemoryLimitExceeded,
                format!("scalar allocations exceeded the limit of {limit} bytes"),
            ));
        }
        self.scalar_bytes.set(self.scalar_bytes.get() + bytes);
        Ok(())
    }

    /// Whether the statement has a finite query-memory budget (spec/design/memory.md §2). Every
    /// admission site tests this first, so the unlimited default computes no sizes.
    #[inline]
    pub fn query_memory_active(&self) -> bool {
        self.query.active()
    }

    /// Reserve `bytes` of live query memory, or fail `54P05` (equality allowed). A rejected
    /// reservation consults the meter's cost guard first, so a step that has already reached a cost
    /// ceiling reports the cost error (spec/design/memory.md §2) — even where the charging site
    /// itself does not guard. A successful reservation adds no guard point.
    pub fn reserve_query(&mut self, bytes: i64) -> Result<()> {
        if let Err(e) = self.query.reserve(bytes) {
            self.guard()?;
            return Err(e);
        }
        Ok(())
    }

    /// Return `bytes` of live query memory; never errors, never below zero.
    pub fn release_query(&mut self, bytes: i64) {
        self.query.release(bytes);
    }

    /// The within-statement pending-write check (memory.md §7.3): bring the account's held pending
    /// writes to `pending`. A rejected growth consults the cost guard first (memory.md §2).
    pub(crate) fn sync_pending(&mut self, pending: i64) -> Result<()> {
        if let Err(e) = self.query.sync_pending(pending) {
            self.guard()?;
            return Err(e);
        }
        Ok(())
    }

    /// Apply the cost-wins rule to a reservation made without this meter (a spill structure or sorter
    /// reserving through its [`StateCharge`], memory.md §6.7): a `54P05` first consults the cost guard,
    /// so a step that already reached a cost ceiling reports the cost error. Sound at any point on the
    /// error's way out, because accrued cost only grows and nothing is charged in between.
    pub(crate) fn cost_first<T>(&mut self, r: Result<T>) -> Result<T> {
        match r {
            Err(e) if e.state() == SqlState::QueryMemoryLimitExceeded => {
                self.guard()?;
                Err(e)
            }
            r => r,
        }
    }

    /// A fresh operator-state charge against this statement's account (memory.md §6).
    pub(crate) fn state_charge(&self) -> StateCharge {
        StateCharge::new(self.query.clone())
    }

    /// Admit a projected row appended to a row buffer (memory.md §5.1).
    #[inline]
    pub fn admit_row(&mut self, row: &[crate::value::Value]) -> Result<()> {
        if !self.query_memory_active() {
            return Ok(());
        }
        self.reserve_query(crate::memsize::row_bytes(row))
    }

    /// Admit a pre-projection row under the plan's touched mask (memory.md §3).
    #[inline]
    pub fn admit_row_masked(&mut self, row: &[crate::value::Value], mask: &[bool]) -> Result<()> {
        if !self.query_memory_active() {
            return Ok(());
        }
        self.reserve_query(crate::memsize::row_bytes_masked(row, mask))
    }

    /// Admit a value appended to a buffered row (memory.md §5.1).
    #[inline]
    pub fn admit_value(&mut self, v: &crate::value::Value) -> Result<()> {
        if !self.query_memory_active() {
            return Ok(());
        }
        self.reserve_query(crate::memsize::value_bytes(v))
    }

    /// Release a discarded projected row.
    #[inline]
    pub fn release_row(&mut self, row: &[crate::value::Value]) {
        if self.query_memory_active() {
            self.release_query(crate::memsize::row_bytes(row));
        }
    }

    /// Release a discarded pre-projection row under the plan's touched mask.
    #[inline]
    pub fn release_row_masked(&mut self, row: &[crate::value::Value], mask: &[bool]) {
        if self.query_memory_active() {
            self.release_query(crate::memsize::row_bytes_masked(row, mask));
        }
    }

    /// Release a whole discarded buffer of projected rows.
    pub fn release_rows(&mut self, rows: &[Vec<crate::value::Value>]) {
        if self.query_memory_active() {
            let n = rows.iter().map(|r| crate::memsize::row_bytes(r)).sum();
            self.release_query(n);
        }
    }

    /// Release a whole discarded buffer of pre-projection rows under the touched mask.
    pub fn release_rows_masked(&mut self, rows: &[Vec<crate::value::Value>], mask: &[bool]) {
        if self.query_memory_active() {
            let n = rows
                .iter()
                .map(|r| crate::memsize::row_bytes_masked(r, mask))
                .sum();
            self.release_query(n);
        }
    }

    /// A fresh meter with zero accrued cost, no ceiling, and no session context.
    pub fn new() -> Self {
        Meter::default()
    }

    /// A fresh meter that aborts once accrued cost reaches `limit` (`limit <= 0` ⇒ unlimited), with
    /// no session lifetime budget. The ceiling is the session's `max_cost` (spec/design/api.md §8).
    /// Used where there is no session cumulative to thread (tests, isolated build scans).
    pub fn with_limit(limit: i64) -> Self {
        Meter {
            scalar_limit: crate::costs::DEFAULT_SCALAR_BYTES,
            limit,
            ..Meter::default()
        }
    }

    /// A fresh meter with ceiling `limit` (`limit <= 0` ⇒ unlimited) and the cancellation `cancel`,
    /// unattached to any session total: a host prepare hook's at resolve, whose units reach the
    /// statement's meter where the call is first evaluated (extensibility.md §4.2.8).
    pub(crate) fn unattached(limit: i64, cancel: Option<CancellationToken>) -> Self {
        Meter {
            cancel,
            ..Meter::with_limit(limit)
        }
    }

    /// A fresh meter for a statement run on a session (spec/design/session.md §5.4): the per-statement
    /// `limit` (`max_cost`), the session lifetime budget the meter live-charges into, and the session's
    /// optional cancellation poll (`57014`, spec/design/api.md §11.4). Built by
    /// [`Session::new_meter`](crate::executor) for every statement, so the session cumulative tracks
    /// all execution cost, the `54P02` budget binds, and an armed cancellation interrupts a running
    /// statement at the next cancellation checkpoint.
    pub fn for_session(limit: i64, lifetime: Lifetime, cancel: Option<CancellationToken>) -> Self {
        Meter {
            lifetime: Some(lifetime),
            cancel,
            ..Meter::with_limit(limit)
        }
    }

    /// Charge one storage read block: `pages` logical page reads plus `slabs` decompressed
    /// large-value slabs (cost.md §3), as a single accrual.
    #[inline]
    pub(crate) fn charge_block(&mut self, pages: usize, slabs: usize) {
        self.charge(block_cost(pages, slabs));
    }

    /// Charge one point-fetching storage read block: [`charge_block`](Self::charge_block) plus
    /// `fetches` × `index_fetch` (cost.md §3 "index_fetch"), as a single accrual.
    #[inline]
    pub(crate) fn charge_fetch_block(&mut self, pages: usize, slabs: usize, fetches: usize) {
        self.charge(fetch_block_cost(pages, slabs, fetches));
    }

    /// Commit both additions together when strictly inside the limits.
    /// Always use the live session value, including other cursors' work.
    #[inline]
    fn try_charge(&mut self, units: i64) -> bool {
        let Some(statement) = self.accrued.checked_add(units) else {
            return false;
        };
        if self.limit > 0 && statement >= self.limit {
            return false;
        }
        if let Some(l) = &self.lifetime {
            let Some(total) = l.total.get().checked_add(units) else {
                return false;
            };
            if l.limit > 0 && total >= l.limit {
                return false;
            }
            l.total.set(total);
        }
        self.accrued = statement;
        true
    }

    /// Debit only the available budget. Further charges in the same batch
    /// debit zero until guard reports the exhausted ceiling (cost.md §6).
    #[inline]
    pub fn charge(&mut self, units: i64) {
        if !self.try_charge(units) {
            self.charge_boundary(units);
        }
    }

    /// Fused charge and guard for sites with a deterministic cost check.
    #[inline]
    pub(crate) fn charge_guard(&mut self, units: i64) -> Result<()> {
        if self.try_charge(units) {
            return Ok(());
        }
        self.charge_boundary(units);
        self.guard()
    }

    /// Fused charge and checkpoint. Cancellation still takes precedence.
    #[inline]
    pub(crate) fn charge_checkpoint(&mut self, units: i64) -> Result<()> {
        if self.try_charge(units) {
            return self.poll();
        }
        self.charge_boundary(units);
        self.checkpoint()
    }

    #[cold]
    fn charge_boundary(&mut self, mut units: i64) {
        if self.limit > 0 {
            units = units.min((self.limit - self.accrued).max(0));
        }
        if let Some(l) = &self.lifetime
            && l.limit > 0
        {
            units = units.min((l.limit - l.total.get()).max(0));
        }
        self.accrued = self.accrued.saturating_add(units);
        if let Some(l) = &self.lifetime {
            l.total.set(l.total.get().saturating_add(units));
        }
    }

    /// Add a nested execution's cost to this statement (cost.md §3 "Subqueries"): the nested run
    /// already counted it toward the session's cumulative gauge and checked the lifetime budget, so
    /// only the statement total, and its ceiling, take it here.
    pub(crate) fn charge_nested(&mut self, units: i64) {
        self.nested = self.nested.saturating_add(units);
        let units = if self.limit > 0 {
            units.min((self.limit - self.accrued).max(0))
        } else {
            units
        };
        self.accrued = self.accrued.saturating_add(units);
    }

    /// Take back `units` a lane charged for work the row path would not yet have done when it
    /// raised the same error (cost.md §6.2): the statement and session totals both give them up.
    /// Only for an unmetered statement, where no ceiling has been crossed.
    pub(crate) fn refund(&mut self, units: i64) {
        self.accrued -= units;
        if let Some(l) = &self.lifetime {
            l.total.set(l.total.get() - units);
        }
    }

    /// The cost still payable before a ceiling trips — the smaller remaining per-statement /
    /// lifetime budget — or `None` when neither is armed. Bounds how far a host-function batch
    /// prefetch may run ahead of replay (extensibility.md §4.2.1).
    pub(crate) fn headroom(&self) -> Option<i64> {
        let stmt = (self.limit > 0).then(|| self.limit - self.accrued);
        let life = self
            .lifetime
            .as_ref()
            .filter(|l| l.limit > 0)
            .map(|l| l.limit - l.total.get());
        match (stmt, life) {
            (Some(a), Some(b)) => Some(a.min(b)),
            (a, b) => a.or(b),
        }
    }

    /// Record what a discarded lane attempt must give back (cost.md §6.1): the accrued cost, the
    /// session cumulative total, the scalar-byte allowance, and the
    /// query-memory balance (with the tooling peak).
    pub(crate) fn mark(&self) -> MeterMark {
        MeterMark {
            accrued: self.accrued,
            lifetime: self.lifetime.as_ref().map(|l| l.total.get()),
            scalar_bytes: self.scalar_bytes.get(),
            query_used: self.query.used.get(),
            query_peak: query_memory_peak(),
        }
    }

    /// Restore a [`mark`](Self::mark): the attempt made between the two leaves no trace on the meter.
    /// The caller has dropped everything the attempt produced, so its own releases ran first.
    pub(crate) fn rewind(&mut self, mark: MeterMark) {
        self.accrued = mark.accrued;
        if let (Some(l), Some(total)) = (&self.lifetime, mark.lifetime) {
            l.total.set(total);
        }
        self.scalar_bytes.set(mark.scalar_bytes);
        self.query.used.set(mark.query_used);
        // A discarded attempt's reservations are no part of what the statement needed (the tooling
        // peak is the minimal passing budget).
        if self.query.active() {
            QUERY_MEMORY_PEAK.with(|p| p.set(mark.query_peak));
        }
    }

    /// Whether `pending` cost a lane has earned but not yet charged would trip a ceiling
    /// (cost.md §6.1): the lane stops its attempt here, within one batch of the ceiling.
    #[inline]
    pub(crate) fn pending_trips(&self, pending: i64) -> bool {
        self.headroom().is_some_and(|h| pending >= h)
    }

    /// Bulk accrual is safe without deterministic cost ceilings. Cancellation remains
    /// best effort and is polled by batch loops at least every 256 records; it does not
    /// change the cost schedule or the scalar cost-limit abort points.
    #[inline]
    pub fn can_batch_costs(&self) -> bool {
        self.limit <= 0 && self.lifetime.as_ref().is_none_or(|l| l.limit <= 0)
    }

    /// Whether a per-position checkpoint must poll the operation's cancellation token.
    pub(crate) fn has_cancellation(&self) -> bool {
        self.cancel.is_some()
    }

    /// Poll immediately at a batch or host-call boundary, then enforce cost.
    #[inline]
    pub fn checkpoint(&self) -> Result<()> {
        self.poll()?;
        self.guard()
    }

    /// Visiting an ordinary SELECT pair costs work even without an ON expression.
    /// Index and hash probes already charge for their candidate access.
    #[inline]
    pub(crate) fn join_pair(&mut self, ordinary: bool) -> Result<()> {
        self.poll()?;
        if ordinary {
            self.guard()?;
            self.charge(crate::costs::COSTS.nested_pair);
        }
        Ok(())
    }

    /// Check cancellation without moving a deterministic cost guard.
    #[inline]
    pub fn poll(&self) -> Result<()> {
        if let Some(cancel) = &self.cancel
            && cancel.is_cancelled()
        {
            return Err(EngineError::new(
                SqlState::QueryCanceled,
                "canceling statement due to user request",
            ));
        }
        Ok(())
    }

    /// Direct charges stop at the first ceiling. Statement wins a tie.
    #[inline]
    pub fn guard(&self) -> Result<()> {
        if self.limit > 0 && self.accrued >= self.limit {
            return Err(Self::statement_exhausted(self.limit, self.accrued));
        }
        if let Some(l) = &self.lifetime
            && l.limit > 0
            && l.total.get() >= l.limit
        {
            return Err(Self::session_exhausted(l.limit, l.total.get()));
        }
        Ok(())
    }

    #[cold]
    fn statement_exhausted(limit: i64, total: i64) -> EngineError {
        EngineError::new(
            SqlState::CostLimitExceeded,
            format!("query exceeded the cost limit of {limit} (accrued {total})"),
        )
    }

    #[cold]
    fn session_exhausted(limit: i64, total: i64) -> EngineError {
        EngineError::new(
            SqlState::SessionCostLimitExceeded,
            format!("session exceeded the lifetime cost limit of {limit} (accrued {total})"),
        )
    }
}

#[cfg(test)]
mod resource_tests {
    use super::*;

    /// A statement's account opens holding its transaction's pending writes (memory.md §7): a
    /// release past the statement's own reservations is an accounting bug, clamped at that floor and
    /// counted.
    #[test]
    fn release_never_dips_into_the_pending_write_floor() {
        let acct = QueryAccount {
            used: Rc::new(Cell::new(30)),
            limit: 100,
            floor: Rc::new(Cell::new(30)),
        };
        acct.reserve(20).unwrap();
        let before = QUERY_MEMORY_UNDERFLOWS.load(std::sync::atomic::Ordering::Relaxed);
        acct.release(25);
        assert_eq!(acct.used.get(), 30);
        assert!(QUERY_MEMORY_UNDERFLOWS.load(std::sync::atomic::Ordering::Relaxed) > before);
        acct.reserve(10).unwrap();
        acct.release(10);
        assert_eq!(acct.used.get(), 30);
    }
    #[test]
    fn saturation_keeps_first_crossed_ceiling() {
        let total = Rc::new(Cell::new(i64::MAX - 2));
        let mut m = Meter::for_session(
            i64::MAX,
            Lifetime {
                total: total.clone(),
                limit: i64::MAX - 1,
            },
            None,
        );
        m.charge(i64::MAX);
        assert_eq!(m.accrued, 1);
        assert_eq!(total.get(), i64::MAX - 1);
        assert_eq!(m.guard().unwrap_err().code(), "54P02");
        m.charge(10);
        assert_eq!(m.accrued, 1);
    }

    #[test]
    fn checked_debits_observe_another_cursors_spending() {
        let lifetime = Lifetime {
            total: Rc::new(Cell::new(0)),
            limit: 20,
        };
        let mut a = Meter::for_session(16, lifetime.clone(), None);
        let mut b = Meter::for_session(0, lifetime.clone(), None);
        a.charge_guard(7).unwrap();
        b.charge(5);
        assert_eq!(a.charge_checkpoint(12).unwrap_err().code(), "54P02");
        assert_eq!(a.accrued, 15);
        assert_eq!(lifetime.total.get(), 20);
        assert_eq!(b.charge_guard(1).unwrap_err().code(), "54P02");
        assert_eq!(b.accrued, 5);
    }

    #[test]
    fn checked_debits_saturate_unlimited_counters() {
        let total = Rc::new(Cell::new(i64::MAX - 1));
        let mut meter = Meter::for_session(
            0,
            Lifetime {
                total: total.clone(),
                limit: 0,
            },
            None,
        );
        meter.charge_guard(2).unwrap();
        assert_eq!(meter.accrued, 2);
        assert_eq!(total.get(), i64::MAX);
        meter.charge_checkpoint(i64::MAX).unwrap();
        assert_eq!(meter.accrued, i64::MAX);
        assert_eq!(total.get(), i64::MAX);
    }
}
