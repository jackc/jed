package jed

import (
	"context"
	"strconv"
	"time"
)

// The durable floor and waiting for it (spec/design/validated-cow.md §4.2, api.md §2.11).
//
// A relaxed (SynchronousOff) file domain defers its barriers, so a commit that has returned may not be
// durable yet. The pager tracks the local floor — the txid of the newest generation known durable — and
// three operations wait for it by running the same waiter flush on the waiting goroutine: a CommitLocal
// session's commit (after it released the writer gate), Database.WaitDurable, and Database.Flush.
// Several waiters share a barrier because all but the first find the floor already past their txid.

// localFloor is the local floor of this domain (validated-cow.md §4.2); file is false for an in-memory
// domain, which has no barrier. A page client cannot see its owner's floor (0A000), and a domain whose
// barrier failed reports 58030 until the database is reopened. Caller holds st.mu.
func (st *storage) localFloor() (floor uint64, file bool, err error) {
	if st.serviceClient {
		return 0, false, newError(FeatureNotSupported, "feature not supported: the durable floor of a database reached as a page client")
	}
	if st.path == "" {
		return 0, false, nil
	}
	if st.paging != nil {
		poisoned := false
		_ = st.paging.withPager(func(p *pager) error { poisoned = p.poisoned; return nil })
		if poisoned {
			return 0, false, newError(IOError, "a durability barrier failed; reopen the database")
		}
	}
	return st.floorTxid(), true, nil
}

// localFloor is the local floor of database (`main` or an attachment; 42704 otherwise): see
// storage.localFloor.
func (c *sharedCore) localFloor(database string) (floor uint64, file bool, err error) {
	st, err := c.withStorage(database)
	if err != nil {
		return 0, false, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.localFloor()
}

// floorDomain is the handle whose writer gates the commits of database take: the inner handle of a file
// attachment under the page service, which has its own gates, else this one.
func (c *sharedCore) floorDomain(database string) *sharedCore {
	if database != "main" {
		if att := c.attachment(database); att != nil && att.svc != nil {
			return att.svc.core
		}
	}
	return c
}

// waitWritersIdle waits until no session holds or awaits a writer gate of this handle (the in-process
// gate, and the owner's gate when this handle serves the page service), or deadline passes, or done
// closes (validated-cow.md §4.2 rule 3).
func (c *sharedCore) waitWritersIdle(deadline time.Time, done <-chan struct{}) {
	for {
		if !c.writeMu.waitIdle(deadline, done) {
			return
		}
		o := c.pageOwner()
		if o == nil {
			return
		}
		if !o.waitGateIdle(deadline, done) {
			return
		}
		// The owner's gate went idle; a session of this process may have queued meanwhile.
		if !c.writeMu.busy() {
			return
		}
	}
}

// waitFloor waits until the local floor of database reaches *target, running a waiter flush if it has
// not (validated-cow.md §4.2). A nil target is the newest generation in the file, whatever this handle
// has adopted of it: an explicit flush. drain first lets the writers queue empty, for at most the waiter
// delay (rule 3). It reports whether the floor was reached; it gives up when done closes (nil: never)
// while a planning page client holds the flush back. A failed flush is 58030 and revokes the storage.
func (c *sharedCore) waitFloor(database string, target *uint64, drain bool, done <-chan struct{}) (bool, error) {
	floor, file, err := c.localFloor(database)
	if err != nil {
		return false, err
	}
	if !file {
		return true, nil // in memory: no barrier
	}
	if target != nil && floor >= *target {
		return true, nil
	}
	// A file attachment under the page service is its own handle, with its own gates.
	domain := c.floorDomain(database)
	if drain {
		domain.waitWritersIdle(time.Now().Add(time.Duration(c.waiterDelayNanos.Load())), done)
	}
	for {
		st, err := c.withStorage(database)
		if err != nil {
			return false, err
		}
		st.mu.Lock()
		outcome := waiterFlushed
		// Another waiter's barrier, or a cap or idle flush, may already have covered the target.
		if target == nil || st.floorTxid() < *target {
			outcome, err = st.waiterFlush()
		}
		readOnly := st.readOnly
		st.mu.Unlock()
		if err != nil {
			return false, err
		}
		if outcome == waiterFlushed {
			if target == nil {
				return true, nil
			}
			// A read-only handle runs no barrier, so its floor does not move.
			floor, file, err := c.localFloor(database)
			if err != nil {
				return false, err
			}
			return !file || floor >= *target, nil
		}
		if readOnly {
			return false, nil
		}
		// A relaxed page client is planning against the batch (rule 2): wait for the owner's gate to
		// change hands, then try again.
		if doneErr(done) != nil {
			return false, nil
		}
		until := time.Now().Add(50 * time.Millisecond)
		if o := domain.pageOwner(); o != nil {
			o.waitGateIdle(until, done)
			continue
		}
		timer := time.NewTimer(time.Until(until))
		select {
		case <-timer.C:
		case <-done:
			timer.Stop()
		}
	}
}

// waitCommitFloor is a CommitLocal commit's wait for database (validated-cow.md §4.2). An in-memory
// database has no barrier, and a page client reaches here only under synchronous = on, where its commit
// returned after its owner's barrier. The wait has no timeout and is not cancellable (api.md §2.11).
func (c *sharedCore) waitCommitFloor(database string, txid uint64) error {
	st, err := c.withStorage(database)
	if err != nil {
		return err
	}
	st.mu.Lock()
	waits := st.path != "" && !st.serviceClient
	st.mu.Unlock()
	if !waits {
		return nil
	}
	_, err = c.waitFloor(database, &txid, true, nil)
	return err
}

// checkLocalCommit refuses a write by a CommitLocal session that could not learn when its commit is
// durable (validated-cow.md §4.2): a relaxed page client of main or of an attached file. Called holding
// the writer gates, so the roles cannot change under the transaction.
func (c *sharedCore) checkLocalCommit() error {
	relaxedClient := func(st *storage) bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.serviceClient && st.relaxed
	}
	blocked := relaxedClient(c.storage)
	if !blocked {
		for _, att := range c.serviceAttachments() {
			if att.mode != attachReadOnly && relaxedClient(att.storage) {
				blocked = true
				break
			}
		}
	}
	if blocked {
		return newError(FeatureNotSupported, "feature not supported: commit_durability = local on a page client with synchronous = off")
	}
	return nil
}

// DurableVersion returns the txid of the newest commit to database ("main" or an attachment's name)
// that this handle knows is durable in its own file. It is at most [Database.DataVersion]. Under
// SynchronousOff it trails the newest commit until a flush. After [Open] it is 0 until this
// handle's first flush or durable commit, because the handle cannot know whether the commits it
// found were made durable. An in-memory database reports its newest commit. DurableVersion waits for a
// flush that is running. "temp" or a name that is not attached fails with SQLSTATE 42704, a
// database that another process owns (LockingAuto) with 0A000, and a database whose flush failed
// with 58030.
func (db *Database) DurableVersion(database string) (uint64, error) {
	floor, file, err := db.core.localFloor(database)
	if err != nil {
		return 0, err
	}
	if file {
		return floor, nil
	}
	rt := db.core.roots.Load()
	if database == "main" {
		return rt.committed.txid, nil
	}
	if snap := rt.attached[database]; snap != nil {
		return snap.txid, nil
	}
	return 0, nil
}

// WaitDurable waits until [Database.DurableVersion] of database reaches txid, running the flush
// that gets it there, and returns nil once it has. It first gives the sessions that are
// committing a moment to finish, so that one flush covers them all. A read that must not show a
// user a commit that a power loss could remove calls it with the [Database.DataVersion] it read
// at.
//
// ctx is checked before WaitDurable starts and bounds the wait: if ctx ends first, WaitDurable
// returns SQLSTATE 57014 wrapping ctx's error. A txid above the database's newest commit fails
// with SQLSTATE 22023. A read-only handle never flushes, so on one WaitDurable fails with 25006
// instead of waiting when txid is not durable yet. Other errors are those of DurableVersion. A
// failed flush is 58030; the database must then be reopened.
func (db *Database) WaitDurable(ctx context.Context, database string, txid uint64) error {
	done := contextDone(ctx)
	if err := doneErr(done); err != nil {
		return contextError(ctx, err)
	}
	committed, err := db.DataVersion(database)
	if err != nil {
		return err
	}
	if txid > committed {
		return newError(InvalidParameterValue, `database "`+database+`" has no commit `+strconv.FormatUint(txid, 10)+` to wait for`)
	}
	reached, err := db.core.waitFloor(database, &txid, true, done)
	if err != nil || reached {
		return err
	}
	if err := doneErr(done); err != nil {
		return contextError(ctx, err)
	}
	// A waiter flush ends with the newest generation as the floor, so only a handle that runs no barrier
	// gets here: its floor does not move.
	return newError(ReadOnlySQLTransaction, `cannot make commit `+strconv.FormatUint(txid, 10)+` of read-only database "`+database+`" durable`)
}

// Flush makes every commit to database ("main" or an attachment's name) durable now: the explicit
// flush of a SynchronousOff handle. It covers the newest commit in the file, including one by
// another process that this handle has not read yet. It does nothing when every commit is already
// known durable, for an in-memory database, and on a read-only handle.
//
// ctx is checked before Flush starts. When this handle owns a file shared under LockingAuto,
// Flush waits for a SynchronousOff client that is in a write transaction, and ctx bounds that
// wait: if ctx ends first, Flush returns SQLSTATE 57014 wrapping ctx's error. "temp" or a name
// that is not attached fails with SQLSTATE 42704, and a database that another process owns with
// 0A000. A failed flush is 58030; the database must then be reopened.
func (db *Database) Flush(ctx context.Context, database string) error {
	done := contextDone(ctx)
	if err := doneErr(done); err != nil {
		return contextError(ctx, err)
	}
	reached, err := db.core.waitFloor(database, nil, false, done)
	if err != nil || reached {
		return err
	}
	return contextError(ctx, doneErr(done))
}
