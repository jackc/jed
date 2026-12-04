//! Change notifications (spec/design/change-notifications.md): the post-commit hook's events, the
//! per-handle queue that orders them, and their delivery with no engine lock held.

use std::collections::{BTreeMap, VecDeque};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};

/// One database's share of a commit, as the commit hook receives it (change-notifications.md §2).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct CommitEvent {
    /// `main` or the attachment's name.
    pub database: String,
    /// The database's `txid` after the commit.
    pub txid: u64,
    /// The tables and materialized views the commit changed, sorted by bytes (§2.1); `None` for a
    /// commit another process made, whose table set this handle cannot know (§2.2).
    pub tables: Option<Vec<String>>,
    /// The commit changed the database's catalog; `true` whenever `tables` is `None`.
    pub schema_changed: bool,
}

/// The handle's commit hook (change-notifications.md §2). It runs on whichever host thread delivers,
/// with no engine lock held, and may use the handle.
pub type CommitHook = Arc<dyn Fn(&CommitEvent) + Send + Sync>;

/// A local commit's event before its `txid` is known: the executor's commit computes it, the
/// publication fills in the `txid`.
#[derive(Clone, Debug)]
pub(crate) struct PendingEvent {
    pub database: String,
    pub tables: Vec<String>,
    pub schema_changed: bool,
}

/// The handle's notification state (§4), behind one lock.
#[derive(Default)]
pub(crate) struct NotifyState {
    hook: Option<CommitHook>,
    queue: VecDeque<CommitEvent>,
    delivering: bool,
    /// Per database, the newest `txid` the hook has been (or will be) told of.
    seen: BTreeMap<String, u64>,
    /// The connection whose watch covers main (0: none): a page client's owner sends it commit
    /// notices (change-notifications.md §2.2), so a begin does not report main's newer commits
    /// itself. Only that connection's end stops it, not a stale one closed after a reconnect.
    watcher: u64,
}

/// The notification state with its fast-path flag: a handle without a hook tests one atomic.
#[derive(Default)]
pub(crate) struct Notifier {
    on: AtomicBool,
    state: Mutex<NotifyState>,
}

impl Notifier {
    fn lock(&self) -> std::sync::MutexGuard<'_, NotifyState> {
        self.state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
    }

    /// Whether a hook is installed (the commit computes table sets only then).
    pub(crate) fn on(&self) -> bool {
        self.on.load(Ordering::Acquire)
    }

    /// Install, replace or remove the hook. A new hook starts from `current` (each database's
    /// committed `txid`); removing it discards the queue.
    pub(crate) fn set_hook(&self, hook: Option<CommitHook>, current: Vec<(String, u64)>) {
        let mut st = self.lock();
        st.queue.clear();
        st.seen.clear();
        st.watcher = 0;
        if hook.is_some() {
            st.seen.extend(current);
        }
        self.on.store(hook.is_some(), Ordering::Release);
        st.hook = hook;
    }

    /// Start reporting an attached database from its `txid` at attach.
    pub(crate) fn attached(&self, name: &str, txid: u64) {
        if !self.on() {
            return;
        }
        self.lock().seen.insert(name.to_string(), txid);
    }

    /// Stop reporting a detached database.
    pub(crate) fn detached(&self, name: &str) {
        if !self.on() {
            return;
        }
        self.lock().seen.remove(name);
    }

    /// A commit the hook is not told of (the page-service maintenance commit, compaction) moved
    /// `database` to `txid`: no later begin reports it as another process's.
    pub(crate) fn advanced(&self, database: &str, txid: u64) {
        if !self.on() {
            return;
        }
        let mut st = self.lock();
        let seen = st.seen.entry(database.to_string()).or_insert(0);
        if txid > *seen {
            *seen = txid;
        }
    }

    /// Queue a local commit's events once it is durable, before its roots are visible (§4). An event
    /// whose database was already observed at its `txid` (a page client's own commit a concurrent
    /// read saw first) is dropped: the hook was told of it as an unknown-tables event.
    pub(crate) fn committed(&self, events: Vec<(PendingEvent, u64)>) {
        if !self.on() || events.is_empty() {
            return;
        }
        let mut st = self.lock();
        if st.hook.is_none() {
            return;
        }
        for (event, txid) in events {
            let seen = st.seen.entry(event.database.clone()).or_insert(0);
            if txid <= *seen {
                continue;
            }
            *seen = txid;
            st.queue.push_back(CommitEvent {
                database: event.database,
                txid,
                tables: Some(event.tables),
                schema_changed: event.schema_changed,
            });
        }
    }

    /// Queue one event another process's commit produced — an owner's client commit, a watcher's
    /// commit notice — unless the hook was already told of `txid` (§4). `tables` `None` is unknown.
    pub(crate) fn foreign(
        &self,
        database: &str,
        txid: u64,
        tables: Option<Vec<String>>,
        schema_changed: bool,
    ) {
        if !self.on() {
            return;
        }
        let mut st = self.lock();
        if st.hook.is_none() {
            return;
        }
        let seen = st.seen.entry(database.to_string()).or_insert(0);
        if txid <= *seen {
            return;
        }
        *seen = txid;
        let schema_changed = schema_changed || tables.is_none();
        st.queue.push_back(CommitEvent {
            database: database.to_string(),
            txid,
            tables,
            schema_changed,
        });
    }

    /// Main's watch took effect at `txid` (README.md §3.8): later commits arrive as notices. With
    /// `report_gap` (a reconnect), the commits up to `txid` the hook was not told of fold into one
    /// unknown-tables event; otherwise (a hook just installed) they are not reported.
    /// `connection` is the watching connection's token ([`Notifier::watch_ended_by`]).
    pub(crate) fn watch_started(&self, txid: u64, report_gap: bool, connection: u64) {
        if !self.on() {
            return;
        }
        let mut st = self.lock();
        if st.hook.is_none() {
            return;
        }
        st.watcher = connection;
        let seen = st.seen.entry("main".to_string()).or_insert(0);
        if txid <= *seen {
            return;
        }
        *seen = txid;
        if report_gap {
            st.queue.push_back(CommitEvent {
                database: "main".to_string(),
                txid,
                tables: None,
                schema_changed: true,
            });
        }
    }

    /// Main's watch ended (its connection did, or the hook was removed): a begin reports main's
    /// newer commits again.
    pub(crate) fn watch_ended(&self) {
        self.lock().watcher = 0;
    }

    /// Connection `connection` ended: its watch, if it is the current one, ends with it.
    pub(crate) fn watch_ended_by(&self, connection: u64) {
        let mut st = self.lock();
        if st.watcher == connection {
            st.watcher = 0;
        }
    }

    /// A begin pinned these databases at these `txid`s: queue an unknown-tables event for each one
    /// newer than the hook has been told of (another process's commits, §2.2). `pinned` is main
    /// first, then the attachments in name order.
    pub(crate) fn observed(&self, pinned: &[(&str, u64)]) {
        if !self.on() {
            return;
        }
        let mut st = self.lock();
        if st.hook.is_none() {
            return;
        }
        let watching = st.watcher != 0;
        for (database, txid) in pinned {
            if watching && *database == "main" {
                continue;
            }
            match st.seen.get_mut(*database) {
                Some(seen) if *txid > *seen => *seen = *txid,
                Some(_) => continue,
                None => {
                    // First sight (attached before the hook was installed is seeded; this is a
                    // fallback): start from here.
                    st.seen.insert((*database).to_string(), *txid);
                    continue;
                }
            }
            st.queue.push_back(CommitEvent {
                database: (*database).to_string(),
                txid: *txid,
                tables: None,
                schema_changed: true,
            });
        }
    }

    /// Deliver the queue on a thread of its own (§2.3): the events that arrive with no call to
    /// deliver them. Nothing to deliver, or a delivery in progress (it delivers these too), starts
    /// none.
    pub(crate) fn deliver_async(self: &Arc<Self>) {
        if !self.on() {
            return;
        }
        {
            let st = self.lock();
            if st.delivering || st.queue.is_empty() || st.hook.is_none() {
                return;
            }
        }
        let notifier = Arc::clone(self);
        std::thread::spawn(move || notifier.deliver());
    }

    /// Deliver the queue, one event at a time with no lock held, unless another delivery is in
    /// progress (it delivers these too). A hook that panics unwinds out of here; the events after it
    /// stay queued.
    pub(crate) fn deliver(&self) {
        if !self.on() {
            return;
        }
        {
            let mut st = self.lock();
            if st.delivering || st.queue.is_empty() {
                return;
            }
            st.delivering = true;
        }
        // Clears `delivering` if a hook unwinds; disarmed on the normal path, which clears it under
        // the same lock that finds the queue empty.
        struct Unwind<'a>(&'a Notifier, bool);
        impl Drop for Unwind<'_> {
            fn drop(&mut self) {
                if self.1 {
                    self.0.lock().delivering = false;
                }
            }
        }
        let mut guard = Unwind(self, true);
        loop {
            let next = {
                let mut st = self.lock();
                match (st.hook.clone(), st.queue.pop_front()) {
                    (Some(hook), Some(event)) => Some((hook, event)),
                    _ => {
                        st.queue.clear();
                        st.delivering = false;
                        None
                    }
                }
            };
            let Some((hook, event)) = next else {
                guard.1 = false;
                return;
            };
            hook(&event);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn recording() -> (Notifier, Arc<Mutex<Vec<CommitEvent>>>) {
        let notifier = Notifier::default();
        let events: Arc<Mutex<Vec<CommitEvent>>> = Arc::default();
        let sink = Arc::clone(&events);
        notifier.set_hook(
            Some(Arc::new(move |e: &CommitEvent| {
                sink.lock().unwrap().push(e.clone())
            })),
            vec![("main".to_string(), 3)],
        );
        (notifier, events)
    }

    /// A stale connection closed after a reconnect does not end the new connection's watch
    /// (README.md §3.8): a begin then still leaves main to the notices.
    #[test]
    fn only_the_watching_connection_ends_the_watch() {
        let (notifier, events) = recording();
        notifier.watch_started(5, true, 2);
        notifier.watch_ended_by(1);
        notifier.observed(&[("main", 6)]);
        notifier.foreign("main", 6, Some(vec!["t".to_string()]), false);
        notifier.watch_ended_by(2);
        notifier.observed(&[("main", 7)]);
        notifier.deliver();
        let got: Vec<(u64, Option<Vec<String>>)> = events
            .lock()
            .unwrap()
            .iter()
            .map(|e| (e.txid, e.tables.clone()))
            .collect();
        assert_eq!(
            got,
            vec![(5, None), (6, Some(vec!["t".to_string()])), (7, None)]
        );
    }

    /// A hook just installed starts from the watch's txid without reporting the commits before it.
    #[test]
    fn a_new_watch_reports_no_gap() {
        let (notifier, events) = recording();
        notifier.watch_started(9, false, 1);
        notifier.foreign("main", 9, Some(vec![]), false);
        notifier.foreign("main", 10, Some(vec![]), true);
        notifier.deliver();
        let got: Vec<u64> = events.lock().unwrap().iter().map(|e| e.txid).collect();
        assert_eq!(got, vec![10]);
    }
}
