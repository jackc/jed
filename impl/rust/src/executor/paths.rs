//! Physical execution diagnostics. Only the frozen cursor engine can have a
//! recorder. Unlike logical actuals these include work in discarded attempts.
use super::Engine;
use crate::ExecutionPath;
use std::cell::{OnceCell, RefCell};

#[derive(Default)]
pub(super) struct PathLog {
    active: RefCell<Vec<ExecutionPath>>,
    finished: OnceCell<Vec<ExecutionPath>>,
}

impl Engine {
    /// Rows::stats borrows the completed snapshot. The first read after EOF
    /// transfers ownership of the small counter vector without copying.
    pub(super) fn execution_paths(&self) -> &[ExecutionPath] {
        match self.paths.as_deref() {
            None => &[],
            Some(log) => log.finished.get_or_init(|| log.active.take()),
        }
    }

    /// A join consumes one probe per driving row. Build input and
    /// materialization vary by strategy and are tracked by their own scans.
    #[inline]
    pub(super) fn observe_join(&self, hash: bool, index: bool, probes: usize) {
        if let Some(log) = &self.paths {
            let path = if hash {
                "join/hash"
            } else if index {
                "join/index"
            } else {
                "join/nested"
            };
            log.record(path, probes as i64, -1, -1);
        }
    }

    #[inline]
    pub(super) fn observe_row_fold(&self, grouped: bool, rows: usize) {
        if let Some(log) = &self.paths {
            log.record(
                if grouped {
                    "group/row"
                } else {
                    "aggregate/row"
                },
                rows as i64,
                -1,
                -1,
            );
        }
    }

    #[inline]
    pub(super) fn observe_path(
        &self,
        path: &'static str,
        rows: i64,
        materialized_rows: i64,
        decoded_bytes: i64,
    ) {
        if let Some(log) = &self.paths {
            log.record(path, rows, materialized_rows, decoded_bytes);
        }
    }
}

impl PathLog {
    // Finite static labels, in first-use order. No data-dependent map or
    // per-window allocations. Keep the merge out of the executor's hot loops.
    #[inline(never)]
    pub(super) fn record(
        &self,
        path: &'static str,
        rows: i64,
        materialized_rows: i64,
        decoded_bytes: i64,
    ) {
        let add = |total: Option<u64>, n: i64| Some(total?.saturating_add(u64::try_from(n).ok()?));
        let mut entries = self.active.borrow_mut();
        if let Some(e) = entries.iter_mut().find(|e| e.path == path) {
            e.calls = e.calls.saturating_add(1);
            e.rows = add(e.rows, rows);
            e.materialized_rows = add(e.materialized_rows, materialized_rows);
            e.decoded_bytes = add(e.decoded_bytes, decoded_bytes);
        } else {
            entries.push(ExecutionPath {
                path,
                calls: 1,
                rows: u64::try_from(rows).ok(),
                materialized_rows: u64::try_from(materialized_rows).ok(),
                decoded_bytes: u64::try_from(decoded_bytes).ok(),
            });
        }
    }
}
