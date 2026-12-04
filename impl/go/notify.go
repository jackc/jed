package jed

// Change notifications (spec/design/change-notifications.md): the post-commit hook's events, the
// per-handle queue that orders them, and their delivery with no engine lock held.

import (
	"sort"
	"sync"
	"sync/atomic"
)

// CommitEvent is one database's share of a commit, as the commit hook receives it
// (spec/design/change-notifications.md §2).
type CommitEvent struct {
	// Database is "main" or the attachment's name.
	Database string
	// Txid is the database's txid after the commit.
	Txid uint64
	// Tables are the tables and materialized views the commit changed, sorted by bytes, when
	// TablesKnown is true. A commit another process made has an unknown table set: TablesKnown is
	// false and Tables is nil.
	Tables []string
	// TablesKnown reports whether Tables is the commit's table set.
	TablesKnown bool
	// SchemaChanged reports that the commit changed the database's catalog; it is true whenever
	// TablesKnown is false.
	SchemaChanged bool
}

// pendingEvent is a local commit's event before its txid is known: the executor's commit computes
// it, the publication fills in the txid.
type pendingEvent struct {
	database      string
	tables        []string
	schemaChanged bool
}

// commitChangeSet is the changed domains a commit (or host catalog op) hands to shared
// publication, with each changed database's commit event, main first then attachments by name,
// computed only while a commit hook is installed (change-notifications.md §4).
type commitChangeSet struct {
	main, attached bool
	events         []pendingEvent
}

// dbTxid is one database's txid: a pinned root's, or a durable commit's.
type dbTxid struct {
	database string
	txid     uint64
}

// notifier is a handle's notification state (§4), behind one lock, with its fast-path flag: a
// handle without a hook tests one atomic.
type notifier struct {
	on         atomic.Bool
	mu         sync.Mutex
	hook       func(CommitEvent)
	queue      []CommitEvent
	delivering bool
	// seen is, per database, the newest txid the hook has been (or will be) told of.
	seen map[string]uint64
	// watcher is the connection whose watch covers main (0: none): a page client's owner sends it
	// commit notices (change-notifications.md §2.2), so a begin does not report main's newer commits
	// itself. Only that connection's end stops it, not a stale one closed after a reconnect.
	watcher uint64
}

// enabled reports whether a hook is installed (the commit computes table sets only then).
func (n *notifier) enabled() bool { return n.on.Load() }

// setHook installs, replaces or removes (nil) the hook. A new hook starts from current (each
// database's committed txid); removing it discards the queue.
func (n *notifier) setHook(hook func(CommitEvent), current []dbTxid) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.queue = nil
	n.seen = make(map[string]uint64)
	n.watcher = 0
	if hook != nil {
		for _, c := range current {
			n.seen[c.database] = c.txid
		}
	}
	n.on.Store(hook != nil)
	n.hook = hook
}

// attached starts reporting an attached database from its txid at attach.
func (n *notifier) attached(name string, txid uint64) {
	if !n.enabled() {
		return
	}
	n.mu.Lock()
	n.seen[name] = txid
	n.mu.Unlock()
}

// detached stops reporting a detached database.
func (n *notifier) detached(name string) {
	if !n.enabled() {
		return
	}
	n.mu.Lock()
	delete(n.seen, name)
	n.mu.Unlock()
}

// advanced records a commit the hook is not told of (the page-service maintenance commit) that
// moved database to txid: no later begin reports it as another process's.
func (n *notifier) advanced(database string, txid uint64) {
	if !n.enabled() {
		return
	}
	n.mu.Lock()
	if txid > n.seen[database] {
		n.seen[database] = txid
	}
	n.mu.Unlock()
}

// committed queues a local commit's events once it is durable, before its roots are visible (§4).
// An event whose database was already observed at its txid (a page client's own commit a concurrent
// read saw first) is dropped: the hook was told of it as an unknown-tables event.
func (n *notifier) committed(events []pendingEvent, txids []uint64) {
	if !n.enabled() || len(events) == 0 {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.hook == nil {
		return
	}
	for i, event := range events {
		txid := txids[i]
		if txid <= n.seen[event.database] {
			continue
		}
		n.seen[event.database] = txid
		n.queue = append(n.queue, CommitEvent{
			Database:      event.database,
			Txid:          txid,
			Tables:        event.tables,
			TablesKnown:   true,
			SchemaChanged: event.schemaChanged,
		})
	}
}

// foreign queues one event another process's commit produced — an owner's client commit, a
// watcher's commit notice — unless the hook was already told of txid (§4). known false is an unknown
// table set.
func (n *notifier) foreign(database string, txid uint64, tables []string, known, schemaChanged bool) {
	if !n.enabled() {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.hook == nil {
		return
	}
	if txid <= n.seen[database] {
		return
	}
	n.seen[database] = txid
	if !known {
		tables = nil
	} else if tables == nil {
		tables = []string{}
	}
	n.queue = append(n.queue, CommitEvent{
		Database:      database,
		Txid:          txid,
		Tables:        tables,
		TablesKnown:   known,
		SchemaChanged: schemaChanged || !known,
	})
}

// watchStarted records that main's watch took effect at txid (README.md §3.8): later commits arrive
// as notices. With reportGap (a reconnect), the commits up to txid the hook was not told of fold into
// one unknown-tables event; otherwise (a hook just installed) they are not reported. connection is the
// watching connection's token (watchEndedBy).
func (n *notifier) watchStarted(txid uint64, reportGap bool, connection uint64) {
	if !n.enabled() {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.hook == nil {
		return
	}
	n.watcher = connection
	if txid <= n.seen["main"] {
		return
	}
	n.seen["main"] = txid
	if reportGap {
		n.queue = append(n.queue, CommitEvent{Database: "main", Txid: txid, SchemaChanged: true})
	}
}

// watchEnded records that main's watch ended (its connection did, or the hook was removed): a begin
// reports main's newer commits again.
func (n *notifier) watchEnded() {
	n.mu.Lock()
	n.watcher = 0
	n.mu.Unlock()
}

// watchEndedBy records that connection ended: its watch, if it is the current one, ends with it.
func (n *notifier) watchEndedBy(connection uint64) {
	n.mu.Lock()
	if n.watcher == connection {
		n.watcher = 0
	}
	n.mu.Unlock()
}

// observed records that a begin pinned these databases at these txids: it queues an unknown-tables
// event for each one newer than the hook has been told of (another process's commits, §2.2). pinned
// is main first, then the attachments in name order.
func (n *notifier) observed(pinned []dbTxid) {
	if !n.enabled() {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.hook == nil {
		return
	}
	for _, p := range pinned {
		if n.watcher != 0 && p.database == "main" {
			continue
		}
		seen, ok := n.seen[p.database]
		if !ok {
			// First sight (an attachment attached before the hook was installed is seeded; this is
			// a fallback): start from here.
			n.seen[p.database] = p.txid
			continue
		}
		if p.txid <= seen {
			continue
		}
		n.seen[p.database] = p.txid
		n.queue = append(n.queue, CommitEvent{Database: p.database, Txid: p.txid, SchemaChanged: true})
	}
}

// deliverAsync delivers the queue on a goroutine of its own (§2.3): the events that arrive with no
// call to deliver them. Nothing to deliver, or a delivery in progress (it delivers these too), starts
// none.
func (n *notifier) deliverAsync() {
	if !n.enabled() {
		return
	}
	n.mu.Lock()
	idle := n.delivering || len(n.queue) == 0 || n.hook == nil
	n.mu.Unlock()
	if idle {
		return
	}
	go func() {
		// No call is there to report a panicking hook to: the delivery ends, and the events after it
		// stay queued for the next delivery point (change-notifications.md §2.3).
		defer func() { _ = recover() }()
		n.deliver()
	}()
}

// deliver delivers the queue, one event at a time with no lock held, unless another delivery is in
// progress (it delivers these too). A hook that panics unwinds out of here; the events after it
// stay queued.
func (n *notifier) deliver() {
	if !n.enabled() {
		return
	}
	n.mu.Lock()
	if n.delivering || len(n.queue) == 0 {
		n.mu.Unlock()
		return
	}
	n.delivering = true
	n.mu.Unlock()
	// Clears delivering if a hook panics (or calls runtime.Goexit); the normal path clears it under
	// the same lock that finds the queue empty.
	finished := false
	defer func() {
		if !finished {
			n.mu.Lock()
			n.delivering = false
			n.mu.Unlock()
		}
	}()
	for {
		n.mu.Lock()
		hook := n.hook
		if hook == nil || len(n.queue) == 0 {
			n.queue = nil
			n.delivering = false
			n.mu.Unlock()
			finished = true
			return
		}
		event := n.queue[0]
		n.queue[0] = CommitEvent{}
		n.queue = n.queue[1:]
		n.mu.Unlock()
		hook(event)
	}
}

// observeCommits reports the commits in the pinned main and attachments this handle did not make
// (change-notifications.md §2.2), after a begin pinned them.
func (c *sharedCore) observeCommits(mainTxid uint64, attached map[string]*snapshot) {
	if !c.notifier.enabled() {
		return
	}
	pinned := make([]dbTxid, 0, 1+len(attached))
	pinned = append(pinned, dbTxid{database: "main", txid: mainTxid})
	names := make([]string, 0, len(attached))
	for name := range attached {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		pinned = append(pinned, dbTxid{database: name, txid: attached[name].txid})
	}
	c.notifier.observed(pinned)
}

// changedRelations are the relations whose row store differs from base's
// (change-notifications.md §2.1): the unchanged-commit rule's store test, per relation, plus the
// relations created or dropped (a rename is both). Sorted by bytes.
func (s *snapshot) changedRelations(base *snapshot) []string {
	out := []string{}
	for name, store := range s.stores {
		old, ok := base.stores[name]
		if !ok || old == nil || store.nextRowid != old.nextRowid || store.treeRoot() != old.treeRoot() {
			out = append(out, name)
		}
	}
	for name := range base.stores {
		if _, ok := s.stores[name]; !ok {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// pendingEvent is the commit event of a change from base to this snapshot
// (change-notifications.md §2).
func (s *snapshot) pendingEvent(database string, base *snapshot) pendingEvent {
	return pendingEvent{
		database:      database,
		tables:        s.changedRelations(base),
		schemaChanged: s.catGen != base.catGen || s.seqGen != base.seqGen,
	}
}

// DataVersion returns the txid of the newest commit to database ("main" or an attachment's name)
// that this handle can see now, after bringing it up to date with other processes as a read begin
// does (spec/design/change-notifications.md §1). Two calls return the same value exactly when
// nothing committed to that database in between. It delivers queued commit events first. "temp" or
// a name that is not attached fails with SQLSTATE 42704.
func (db *Database) DataVersion(database string) (uint64, error) {
	c := db.core
	rt, v, gen, atts, err := c.refreshAndPinAll()
	if err != nil {
		return 0, err
	}
	c.deregisterPin(gen, v)
	releaseAttachPins(atts)
	c.notifier.deliver()
	if database == "main" {
		return rt.committed.txid, nil
	}
	if snap, ok := rt.attached[database]; ok && database != "temp" {
		return snap.txid, nil
	}
	return 0, newError(UndefinedObject, `database "`+database+`" is not attached`)
}

// SetCommitHook installs or replaces the handle's commit hook; nil removes it
// (spec/design/change-notifications.md §2). After each commit the hook receives one [CommitEvent]
// per database the commit changed, in commit order, with no engine lock held, on whichever
// goroutine delivers; it may use the handle. Other processes' commits arrive with their tables: an
// owner hears of its clients' commits as it publishes them, and a page client is sent its owner's
// notices, delivered on a goroutine of the handle's own while the host is idle; a commit whose table
// set is unknown (an attachment another process serves, commits missed across a reconnect) arrives
// with unknown tables when this handle next begins a read or write or calls [Database.DataVersion]. A new hook is told
// of later commits only; removing it discards undelivered events. A panic in the hook propagates
// out of the call that was delivering, and the events after it stay queued.
func (db *Database) SetCommitHook(hook func(CommitEvent)) {
	rt := db.core.roots.Load()
	current := make([]dbTxid, 0, 1+len(rt.attached))
	current = append(current, dbTxid{database: "main", txid: rt.committed.txid})
	for name, snap := range rt.attached {
		current = append(current, dbTxid{database: name, txid: snap.txid})
	}
	db.core.notifier.setHook(hook, current)
	// A page client watches its owner's commits while it has a hook (spec/pageservice/README.md §3.8).
	// Best effort: a lost connection watches again when its handle reconnects.
	if cl := db.core.pageClient(); cl != nil {
		_, _ = cl.watchCommits(hook != nil, false)
	}
}
