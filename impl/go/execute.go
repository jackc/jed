package jed

import (
	"fmt"
	"sort"
)

// Statement execution entry, transaction control, and sequence runtime. This file holds the top-level
// execute path (ExecuteStmt/ExecuteStmtParams — parse-time param binding then admission + dispatch),
// transaction control (beginTx/newTx/commitTx/rollbackTx, restoreSessionState, the single-durable-writer
// check), and the sequence runtime (seqNextval/seqSetval/seqCurrval/seqLastval, flushPendingSequences —
// transactional per determinism.md §5). Dispatch to per-statement executors is in ddl.go.

// ExecuteStmt executes one parsed statement with no bind parameters.
func (db *engine) ExecuteStmt(stmt statement) (outcome, error) {
	return db.ExecuteStmtParams(stmt, nil)
}

// ExecuteStmtParams executes one parsed statement, binding params to its $N placeholders (nil
// for an unparameterized statement). DDL statements take no parameters — supplying any is a
// 42601 (spec/design/api.md §5).
//
// Transaction control (BEGIN/COMMIT/ROLLBACK) drives the handle's current-transaction state
// directly (spec/design/transactions.md §4.2). Otherwise the statement runs either inside the
// open explicit block or, with none open, under autocommit (§4.1):
//
//   - Inside a block (§4.2/§6): an aborted block rejects every statement but COMMIT/ROLLBACK with
//     25P02; a write in a READ ONLY block is 25006; otherwise the statement runs against the
//     working set in place — no per-statement durable write (the block publishes once, at COMMIT).
//     ANY statement error aborts the block (it enters the failed state); the statement's own
//     two-phase pass already guarantees it wrote nothing partial (§6), so the whole working set is
//     discarded only at ROLLBACK.
//   - Autocommit (§4.1): a read runs against the committed state directly; a write is its own
//     transaction — the committed state is captured first (the stores are O(1) clones via the
//     persistent map, pmap.go), the statement runs, and on success the change is made durable
//     (synchronous, the single persist chokepoint). Any failure — in the statement or in the
//     durable write — restores the captured state (rollback-on-error, discarding partial work and
//     any rowid allocations, §7). For an in-memory database persist is a no-op.
func (db *engine) ExecuteStmtParams(stmt statement, params []Value) (outcome, error) {
	return db.executeStmtParamsCached(stmt, params, nil)
}

// executeStmtParamsCached is ExecuteStmtParams with the private prepared-INSERT slot threaded to
// dispatch. The slot may be consulted inside a transaction and filled when the target signature
// still matches committed state; working DDL makes the executor's committed-base guard refuse it.
func (db *engine) executeStmtParamsCached(stmt statement, params []Value, ic *insertStmtCache) (outcome, error) {
	db.session.resetStatementMemory()
	switch {
	case stmt.Begin != nil:
		return db.beginTx(stmt.Begin.Writable, stmt.Begin.ModeSet)
	case stmt.Commit != nil:
		return db.commitTx()
	case stmt.Rollback != nil:
		return db.rollbackTx()
	case stmt.Savepoint != nil:
		return db.savepointStmt(stmt.Savepoint)
	}
	clear(db.estimatorTouched)
	// Fresh per-statement sequence-advance scratch (a prior statement's error may have left it
	// populated — it is discarded, not flushed, on error; sequences.md §5).
	db.session.pendingSeq = nil
	db.session.pendingCurrval = nil
	db.session.pendingLastName = ""

	// Inside an explicit block?
	if db.session.tx != nil {
		if db.session.tx.failed {
			return outcome{}, newError(InFailedSQLTransaction,
				"current transaction is aborted, commands ignored until end of transaction block")
		}
		// Run the statement; ANY error aborts the block (it enters the failed state — §6).
		var out outcome
		var err error
		if kind := reindexOutsideBlock(stmt); kind != "" {
			// REINDEX CONCURRENTLY / DATABASE / SYSTEM cannot run inside a transaction block
			// (PostgreSQL's PreventInTransactionBlock — spec/design/indexes.md §10).
			err = newError(ActiveSQLTransaction, kind+" cannot run inside a transaction block")
		} else if db.stmtIsWriteWithViews(stmt) && !db.session.tx.writable {
			err = newError(ReadOnlySQLTransaction,
				"cannot execute "+stmtKind(stmt)+" in a read-only transaction")
		} else {
			out, err = db.dispatchStmtCached(stmt, params, ic, true)
		}
		// Enforce the post-statement budgets (temp storage, pending writes): an over-budget statement
		// becomes an error, which aborts the block (its staged rows roll back at ROLLBACK).
		if err == nil {
			err = db.checkStatementBudgets(out.Cost)
		}
		if err != nil {
			db.session.tx.failed = true
			return outcome{}, err
		}
		// Land any nextval advances into the block's working snapshot; COMMIT publishes them,
		// ROLLBACK discards them with the rest of the working set (sequences.md §5).
		db.flushPendingSequences()
		return out, nil
	}

	// Autocommit (no open block): an autocommit write runs as an implicit single-statement
	// transaction — open a working snapshot off committed, run, then commit on success / discard on
	// error. Because the write mutates only working, an error leaves committed untouched (no restore
	// needed); rolled-back rowid allocations vanish with working (§7).
	if !db.stmtIsWriteWithViews(stmt) {
		return db.dispatchStmt(stmt, params)
	}
	// On a read-only handle the implicit transaction is READ ONLY (PostgreSQL hot-standby
	// behavior — api.md §2.1), so an autocommit write fails exactly like a write inside a
	// READ ONLY block.
	if db.readOnly {
		return outcome{}, newError(ReadOnlySQLTransaction,
			"cannot execute "+stmtKind(stmt)+" in a read-only transaction")
	}
	db.session.tx = db.newTx(true)
	out, err := db.dispatchStmtCached(stmt, params, ic, true)
	// Enforce the post-statement budgets before committing: an over-budget implicit transaction is
	// discarded (rolling back its temp + main changes) and commits nothing.
	if err == nil {
		err = db.checkStatementBudgets(out.Cost)
	}
	if err != nil {
		// The statement failed before any flush, so session state is untouched; restore from the
		// captured copy anyway to keep the discard path uniform (sequences.md §6).
		db.restoreSessionState(db.session.tx)
		db.session.tx = nil
		return outcome{}, err
	}
	// Persist any nextval advances into the working snapshot before publishing it (sequences.md
	// §5); a non-sequence statement flushes nothing.
	db.flushPendingSequences()
	if _, cerr := db.commitTx(); cerr != nil {
		return outcome{}, cerr
	}
	return out, nil
}

// beginTx opens an explicit transaction (spec/design/transactions.md §4.2). A nested BEGIN (a block
// is already open) is 25001. writable/modeSet carry the *requested* access mode: with modeSet
// false the mode was unspecified and defaults to READ WRITE on a normal handle, READ ONLY on a
// read-only handle (PostgreSQL hot-standby behavior — api.md §2.1); requesting READ WRITE on a
// read-only handle is 25006. The committed snapshot is captured as the transaction's working
// snapshot — a writable tx mutates it in place; a read-only tx reads it unchanged (read-your-
// snapshot, §4.3). Cheap: the persistent stores clone O(1) (pmap.go) and the catalog is shallow.
// committed is untouched until commit.
func (db *engine) beginTx(writable, modeSet bool) (outcome, error) {
	if tx := db.session.tx; tx != nil {
		if tx.failed {
			// In a failed block even BEGIN is refused with the block's 25P02 (PostgreSQL — only
			// ROLLBACK/COMMIT/ROLLBACK TO are accepted there, transactions.md §6).
			return outcome{}, newError(InFailedSQLTransaction,
				"current transaction is aborted, commands ignored until end of transaction block")
		}
		return outcome{}, newError(ActiveSQLTransaction, "there is already a transaction in progress")
	}
	if modeSet && writable && db.readOnly {
		return outcome{}, newError(ReadOnlySQLTransaction,
			"cannot set transaction read-write mode on a read-only database")
	}
	if !modeSet {
		writable = !db.readOnly
	}
	db.session.tx = db.newTx(writable)
	// The block's transaction clock (entropy.md §1): a fresh cell every statement of the block shares,
	// resolved by its first clock read. BEGIN itself reads no clock.
	db.session.txClock = &txClock{}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// newTx opens a transaction over a clone of the committed snapshot, capturing the handle's
// currval/lastval session state so it can be restored if the transaction is discarded (the
// rollback of any in-block nextval/setval session updates — spec/design/sequences.md §5/§6).
func (db *engine) newTx(writable bool) *activeTx {
	saved := make(map[string]int64, len(db.session.sessionSeq))
	for k, v := range db.session.sessionSeq {
		saved[k] = v
	}
	return &activeTx{
		writable:             writable,
		working:              db.committed.clone(),
		tempWorking:          db.session.tempCommitted.clone(),
		savedSessionSeq:      saved,
		savedSessionLastName: db.session.sessionLastName,
	}
}

// restoreSessionState restores the handle's currval/lastval session state from a discarded
// transaction's captured copy (spec/design/sequences.md §5/§6) — the rollback of any in-block
// nextval/setval session updates. Called wherever a transaction is dropped without publishing.
func (db *engine) restoreSessionState(tx *activeTx) {
	db.session.sessionSeq = tx.savedSessionSeq
	db.session.sessionLastName = tx.savedSessionLastName
}

// commitTx commits the current transaction (spec/design/transactions.md §4.2). With no open block
// it is a lenient no-op success. A failed block, or any read-only tx, publishes nothing — the
// working snapshot is dropped (a failed COMMIT is thus a ROLLBACK, PostgreSQL). A READ WRITE block
// publishes its working snapshot: bump its txid (file-backed only — an in-memory database stays at
// txid 0), make it durable (the single persist chokepoint, §9), then swap it in as committed. A
// durable-write failure leaves committed untouched and propagates. Returns to autocommit.
func (db *engine) commitTx() (outcome, error) {
	db.stagedAttachments = nil
	db.commitChanges = commitChangeSet{}
	tx := db.session.tx
	if tx == nil {
		return outcome{Kind: outcomeStatement, Cost: 0}, nil
	}
	// This is the last cancellation boundary before commit work. Once storage
	// publication starts, a later cancellation must not turn success into rollback.
	if err := doneErr(db.session.cancel); err != nil {
		_, _ = db.rollbackTx()
		return outcome{}, err
	}
	db.session.tx = nil
	if tx.failed || !tx.writable {
		// A failed or read-only block publishes nothing — a failed COMMIT is a ROLLBACK (PG), so any
		// in-block session updates revert with the discarded working set (§5/§6). The discarded
		// tempWorking rolls back temp changes too (dropped with tx).
		db.restoreSessionState(tx)
		return outcome{Kind: outcomeStatement, Cost: 0}, nil
	}
	working := tx.working
	// The temp tables' ON COMMIT actions (temp-tables.md §5.1) — DELETE ROWS empties, DROP drops — apply
	// to the working temp snapshot first, so they commit (or are discarded) atomically with the rest of
	// the transaction and the refinement, budget precheck, and staging below all see their result.
	// A DELETE ROWS table referenced from outside the set fails the commit (0A000), which then discards
	// the transaction like any other failed commit.
	changed, err := tx.tempWorking.applyOnCommitActions()
	if err != nil {
		db.restoreSessionState(tx)
		return outcome{}, err
	}
	if changed {
		tx.tempDirty = true
		// A DELETE ROWS truncation empties a GiST index's leaf store; rebuild its resident tree so
		// the committed temp snapshot descends the emptied tree (gist.md §4.2).
		if err := tx.tempWorking.rebuildGistTrees(); err != nil {
			db.restoreSessionState(tx)
			return outcome{}, err
		}
	}
	// Write-store access is only a candidate mutation (transactions.md §2.1). Refine before the budget
	// precheck and the durable-writer check, so an unchanged domain is neither checked nor persisted.
	tx.mainDirty = tx.mainDirty && working.changedSince(db.committed)
	tx.tempDirty = tx.tempDirty && tx.tempWorking.changedSince(db.session.tempCommitted)
	for name := range tx.attachDirty {
		if !tx.attachWorking[name].changedSince(db.attachedCommitted[name]) {
			delete(tx.attachDirty, name)
		}
	}
	// A multi-root commit packs session temp and attachments before main persists at publish: check
	// every storage budget first (in-memory and file, memory.md §8.3/§8.7), so a later domain's 54P06
	// discards the whole transaction — session state restored as on ROLLBACK — before any domain has
	// packed a page. An unchanged main does not persist, so it has no budget to check.
	if (tx.tempDirty || len(tx.attachDirty) > 0) && db.core != nil {
		attached := make([]budgetDomain, 0, len(tx.attachDirty))
		for name := range tx.attachDirty {
			if ws := tx.attachWorking[name]; ws != nil {
				attached = append(attached, budgetDomain{name: name, snap: ws})
			}
		}
		var main *snapshot
		if tx.mainDirty {
			main = working
		}
		mainStagesRows := tx.mainDirty && working.stagedBytes() != 0
		if err := db.core.precheckBudgets(main, db.core.committedVersion()+1, mainStagesRows, attached); err != nil {
			db.restoreSessionState(tx)
			return outcome{}, err
		}
	}
	// The commit hook's table sets (change-notifications.md §4), before the working sets move.
	var events []pendingEvent
	if db.core != nil && db.core.wantsTableSets() {
		if tx.mainDirty {
			events = append(events, working.pendingEvent("main", db.committed))
		}
		names := make([]string, 0, len(tx.attachDirty))
		for name := range tx.attachDirty {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			ws, base := tx.attachWorking[name], db.attachedCommitted[name]
			if ws != nil && base != nil {
				events = append(events, ws.pendingEvent(name, base))
			}
		}
	}
	// One durable writer per transaction (attached-databases.md §5): at most one FILE-backed database —
	// MAIN or an attached file — may be written per tx (any number of in-memory attachments + session
	// temp are free). Checked here, before any durable page is written (in the shared-core path the main
	// persist is deferred to Session.publish, and the attachment durable commits are the loop below), so a
	// violating tx commits nothing and rolls back cleanly. Deterministic (a count, order-independent).
	if err := db.checkOneDurableWriter(tx); err != nil {
		return outcome{}, err
	}
	// A dirty session-local temp domain stages its working snapshot into its store (compact packed
	// leaves; a spill to the host scratch directory once it outgrows tempBuffers) BEFORE the main
	// persist, and adopts the page accounting only after it — so a failed temp write (a scratch-file I/O
	// error) commits nothing, and a failed main persist leaves the temp store matching its
	// still-committed root. Zero main-file writes (temp-tables.md §6).
	var tempStaged *stagedCommit
	if tx.tempDirty && db.tempStorage != nil {
		staged, err := db.tempStorage.stageTemp(tx.tempWorking, db.session.tempBuffers, db.spill)
		if err != nil {
			return outcome{}, err
		}
		tempStaged = &staged
	}
	db.commitStagesRows = false
	// Only a changed main domain enters persistence (transactions.md §2.1): a transaction that touched
	// ONLY session-local temp tables makes ZERO file writes (temp-tables.md §2), and an empty block makes
	// none at all. Temp state is adopted regardless — never serialized into main, only swapped into the
	// in-memory committed temp snapshot.
	if tx.mainDirty {
		if db.path != "" {
			working.txid = db.committed.txid + 1
		}
		// Published writes are no longer pending (memory.md §7). Whether any were staged decides the
		// repair exemption of the main commit's storage budget (memory.md §8.3).
		db.commitStagesRows = working.stagedBytes() != 0
		working.clearStaged()
		if err := db.persist(working); err != nil { // no-op for an in-memory database
			return outcome{}, err
		}
		if db.paging != nil {
			// The post-commit residency flip (bplus-reshape.md B4), as Session.publish does: the
			// committed tree sheds its written leaves, so the next edit patches the stored page
			// instead of re-encoding a resident leaf, and residency stays bounded.
			working.demoteCleanLeaves()
		}
		working.freezeMutationGenerations()
		db.committed = working
	}
	// Adopt the staged temp commit's page accounting and run within-session compaction relative to the
	// new temp root. Compaction is safe iff no streaming cursor holds an older temp tree.
	if tempStaged != nil {
		if err := db.tempStorage.adoptTemp(tx.tempWorking, *tempStaged, db.openStreams == 0); err != nil {
			return outcome{}, err
		}
	}
	// Its stores' staging state resets like main's (memory.md §7), though temp writes are never
	// pending.
	tx.tempWorking.clearStaged()
	tx.tempWorking.freezeMutationGenerations()
	db.session.tempCommitted = tx.tempWorking
	// Adopt each dirtied host-attached database (attached-databases.md §5, the N-root commit) and adopt it
	// into this engine's pinned attached view, so publish swaps a new roots.attached. An IN-MEMORY
	// attachment STAGES into its block store temp-style (the same incremental copy-on-write pack as
	// temp, NO fsync — no durability barrier) into free or past-high-water pages; its page accounting and
	// compaction are adopted only after main persists and the roots publish, so a failure anywhere before
	// that leaves its storage matching its still-published root. A FILE attachment (Slice 2) commits
	// DURABLY through commitDurable (dirty pages + alternating meta slot + fsync, its own page space),
	// takes the post-commit residency flip, and goes last, after every in-memory stage, so only main's
	// persist follows its durable point. The root is DATABASE-scoped (published, cross-session-visible).
	// At most one file attachment is dirty here (the one-durable-writer check above), so ≤1 fsync path
	// runs. A file attachment's reclamation is safe iff no cross-session reader pins an older root (the
	// live-registry watermark — the committing writer holds the gate but is not in `live`).
	if len(tx.attachDirty) > 0 {
		na := make(map[string]*snapshot, len(db.attachedCommitted))
		for k, v := range db.attachedCommitted {
			na[k] = v
		}
		canReclaim := db.core == nil || !db.core.hasLiveReaders()
		names := make([]string, 0, len(tx.attachDirty))
		for name := range tx.attachDirty {
			names = append(names, name)
		}
		isFile := func(name string) bool {
			att := db.core.attachment(name)
			return att != nil && att.isFile()
		}
		sort.Slice(names, func(i, j int) bool {
			if fi, fj := isFile(names[i]), isFile(names[j]); fi != fj {
				return fj
			}
			return names[i] < names[j]
		})
		var staged []stagedCommit
		for _, name := range names {
			ws := tx.attachWorking[name]
			att := db.core.attachment(name)
			if att == nil {
				continue // detached mid-transaction (unreachable under the writer gate) — nothing to persist
			}
			stagesRows := ws.stagedBytes() != 0
			ws.clearStaged()
			if att.svc != nil {
				// A file attachment under the page service commits through its inner handle, under the
				// gate this writer took for it (page-service.md §5.5).
				ws.txid = db.attachedCommitted[name].txid + 1
				var summary *pendingEvent
				for i := range events {
					if events[i].database == name {
						summary = &events[i]
						break
					}
				}
				committed, err := att.svc.core.commitServiceAttachment(ws, stagesRows, summary)
				if err != nil {
					return outcome{}, err
				}
				ws = committed
			} else if att.isFile() {
				// Advance the version for the alternating meta slot + reopen (like the main file commit).
				ws.txid = db.attachedCommitted[name].txid + 1
				// The file form of the attachment's storage budget (memory.md §8.7) reads its published
				// root: the live-page delta counts the pages this commit orphans in it.
				budget := &budgetCtx{
					name:       name,
					prev:       db.core.roots.Load().attached[name],
					canCompact: db.core.canCompactCommitted(),
					stagesRows: stagesRows,
				}
				// A local reader pins every attached root, so reuse is safe only once that common
				// watermark has drained.
				err := att.storage.commitDurable(ws, canReclaim, canReclaim, budget)
				if err != nil {
					return outcome{}, err
				}
				ws.demoteCleanLeaves() // post-commit residency flip (bplus-reshape.md B4), like Session.publish
			} else {
				// Every commit advances an in-memory attachment's version as a file attachment's, so
				// the integrity check can tell a commit that raced its capture
				// (spec/design/integrity-check.md §2).
				ws.txid = db.attachedCommitted[name].txid + 1
				commit, err := att.storage.stageInMemory(ws, db.core.attachmentBudget(name, stagesRows), name)
				if err != nil {
					return outcome{}, err
				}
				staged = append(staged, commit)
			}
			ws.freezeMutationGenerations()
			na[name] = ws
		}
		db.attachedCommitted = na
		db.stagedAttachments = staged
	}
	db.commitChanges = commitChangeSet{main: tx.mainDirty, attached: len(tx.attachDirty) > 0, events: events}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// checkOneDurableWriter enforces the one-durable-writer rule (attached-databases.md §5): a single
// transaction may modify at most one FILE-backed (durable) database — MAIN or one attached file. Any
// number of in-memory attachments and the session temp domain are free (their commit is a crash-free
// pointer swap). Counts the durable databases this tx dirtied; > 1 is 0A000 (the honest v1 narrowing —
// multi-file atomic write is Slice 3). Called at commit, before any durable page is written.
func (db *engine) checkOneDurableWriter(tx *activeTx) error {
	durable := 0
	if tx.mainDirty && db.mainIsDurable() {
		durable++
	}
	if db.core != nil {
		for name := range tx.attachDirty {
			if att := db.core.attachment(name); att != nil && att.isFile() {
				durable++
			}
		}
	}
	if durable > 1 {
		return newError(FeatureNotSupported, "a transaction may modify at most one durable database")
	}
	return nil
}

// mainIsDurable reports whether this handle's MAIN database is file-backed (durable) rather than
// in-memory — the input to the one-durable-writer count (§5). In the shared-core path the backing path
// lives on the core's storage; a standalone engine carries it on db.path.
func (db *engine) mainIsDurable() bool {
	if db.core != nil {
		return db.core.storage.path != ""
	}
	return db.path != ""
}

// rollbackTx rolls back the current transaction (spec/design/transactions.md §4.2). With no open
// block it is a no-op success. Otherwise the working snapshot is dropped — every staged
// INSERT/UPDATE/DELETE and DDL CREATE/DROP, plus any rowid allocations (§7), vanish with it;
// committed was never mutated, so there is nothing to restore there. The handle's currval/lastval
// session state, however, was updated in place by in-block nextval/setval, so it is restored from
// the block's captured copy (sequences.md §5/§6).
func (db *engine) rollbackTx() (outcome, error) {
	if db.session.tx != nil {
		db.restoreSessionState(db.session.tx)
	}
	db.session.tx = nil
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// savepointStmt runs SAVEPOINT / RELEASE / ROLLBACK TO (spec/design/transactions.md §11), with
// PostgreSQL's semantics:
//
//   - With no open block every form is 25P01 (no_active_sql_transaction); there is no block to abort.
//   - In a failed block SAVEPOINT and RELEASE are 25P02; ROLLBACK TO of an existing savepoint is the
//     recovery path (it clears the failed state), and of an unknown one is 3B001, leaving the block
//     failed.
//   - In a clean block an unknown name is 3B001, which — like any statement error inside a block —
//     aborts it.
//
// Names shadow: RELEASE/ROLLBACK TO act on the newest savepoint of that name. RELEASE destroys it and
// every later savepoint, keeping their changes; ROLLBACK TO restores the state it marked and destroys
// every later savepoint but keeps it, so it can be rolled back to again.
func (db *engine) savepointStmt(sp *savepointStmt) (outcome, error) {
	tx := db.session.tx
	if tx == nil {
		what := "SAVEPOINT"
		switch sp.Op {
		case savepointRelease:
			what = "RELEASE SAVEPOINT"
		case savepointRollbackTo:
			what = "ROLLBACK TO SAVEPOINT"
		}
		return outcome{}, newError(NoActiveSQLTransaction, what+" can only be used in transaction blocks")
	}
	if tx.failed && sp.Op != savepointRollbackTo {
		return outcome{}, newError(InFailedSQLTransaction,
			"current transaction is aborted, commands ignored until end of transaction block")
	}
	at := -1
	for i := len(tx.savepoints) - 1; i >= 0; i-- {
		if tx.savepoints[i].name == sp.Name {
			at = i
			break
		}
	}
	if sp.Op != savepointDefine && at < 0 {
		// A clean block aborts; a failed one stays failed (PostgreSQL).
		tx.failed = true
		return outcome{}, newError(InvalidSavepointSpecification, "savepoint does not exist: "+sp.Name)
	}
	switch sp.Op {
	case savepointDefine:
		tx.savepoints = append(tx.savepoints, &savepointFrame{
			name:            sp.Name,
			working:         tx.working.clone(),
			tempWorking:     tx.tempWorking.clone(),
			attachWorking:   cloneSnapshots(tx.attachWorking),
			mainDirty:       tx.mainDirty,
			tempDirty:       tx.tempDirty,
			attachDirty:     cloneBoolSet(tx.attachDirty),
			sessionSeq:      cloneSeqState(db.session.sessionSeq),
			sessionLastName: db.session.sessionLastName,
		})
		// The frame now holds the staged versions too, so a later rewrite or delete must not return
		// their bytes (memory.md §7.2).
		tx.forgetStagedKeys()
	case savepointRelease:
		tx.savepoints = tx.savepoints[:at]
	case savepointRollbackTo:
		tx.savepoints = tx.savepoints[:at+1]
		f := tx.savepoints[at]
		// Restore clones, so the frame stays intact for a later ROLLBACK TO the same savepoint.
		tx.working = f.working.clone()
		tx.tempWorking = f.tempWorking.clone()
		tx.attachWorking = cloneSnapshots(f.attachWorking)
		tx.mainDirty = f.mainDirty
		tx.tempDirty = f.tempDirty
		tx.attachDirty = cloneBoolSet(f.attachDirty)
		db.session.sessionSeq = cloneSeqState(f.sessionSeq)
		db.session.sessionLastName = f.sessionLastName
		// The frame stays on the stack and keeps holding its versions (memory.md §7.2).
		tx.forgetStagedKeys()
		tx.failed = false // recovery: the block is usable again
	}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// forgetStagedKeys forgets the per-key staged record of every pending domain (main and
// attachments), keeping the balance: a savepoint frame shares the staged versions (memory.md §7.2).
func (tx *activeTx) forgetStagedKeys() {
	tx.working.forgetStagedKeys()
	for _, snap := range tx.attachWorking {
		snap.forgetStagedKeys()
	}
}

// cloneSnapshots clones each snapshot of a per-attachment working map (nil stays nil).
func cloneSnapshots(m map[string]*snapshot) map[string]*snapshot {
	if m == nil {
		return nil
	}
	out := make(map[string]*snapshot, len(m))
	for k, v := range m {
		out[k] = v.clone()
	}
	return out
}

// cloneBoolSet copies a name set (nil stays nil).
func cloneBoolSet(m map[string]bool) map[string]bool {
	if m == nil {
		return nil
	}
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// cloneSeqState copies the currval session map (sequences.md §6).
func cloneSeqState(m map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// seqNextval implements nextval('name') (spec/design/sequences.md §4): advance the named sequence
// and return the new value. The running state lives in pendingSeq, seeded from the working
// snapshot on first touch this statement, and is flushed into the working snapshot + sessionSeq on
// statement success (flushPendingSequences). A missing sequence is 42P01; advancing past a bound
// without CYCLE is 2200H.
func (db *engine) seqNextval(name string) (int64, error) {
	key := name
	var def sequenceDef
	if db.session.pendingSeq != nil {
		if d, ok := db.session.pendingSeq[key]; ok {
			def = *d
		} else if snapDef := db.sequence(name); snapDef != nil {
			def = *snapDef
		} else {
			return 0, newError(UndefinedTable, "relation does not exist: "+name)
		}
	} else if snapDef := db.sequence(name); snapDef != nil {
		def = *snapDef
	} else {
		return 0, newError(UndefinedTable, "relation does not exist: "+name)
	}
	var result int64
	if !def.IsCalled {
		// The first nextval returns START (the current LastValue) without incrementing.
		def.IsCalled = true
		result = def.LastValue
	} else {
		// Advance by increment, treating an i64 overflow or a bound crossing identically.
		next, overflow := checkedAddInt64(def.LastValue, def.Increment)
		inRange := !overflow &&
			((def.Increment > 0 && next <= def.MaxValue) ||
				(def.Increment < 0 && next >= def.MinValue))
		if !inRange {
			if def.Cycle {
				if def.Increment > 0 {
					next = def.MinValue
				} else {
					next = def.MaxValue
				}
			} else {
				kind := "maximum"
				if def.Increment < 0 {
					kind = "minimum"
				}
				return 0, newError(SequenceGeneratorLimitExceeded,
					"nextval: reached "+kind+" value of sequence "+name)
			}
		}
		def.LastValue = next
		result = next
	}
	if db.session.pendingSeq == nil {
		db.session.pendingSeq = make(map[string]*sequenceDef)
	}
	d := def
	db.session.pendingSeq[key] = &d
	// nextval defines this session's currval for the sequence AND makes it the lastval target (the
	// most-recent-nextval sequence; lastval then reads its current session value — §6).
	if db.session.pendingCurrval == nil {
		db.session.pendingCurrval = make(map[string]int64)
	}
	db.session.pendingCurrval[key] = result
	db.session.pendingLastName = key
	return result, nil
}

// seqSetval implements setval('name', n) / setval('name', n, isCalled) (spec/design/sequences.md
// §4): set the sequence's counter directly and return n. A missing sequence is 42P01; n outside
// [MinValue, MaxValue] is 22003. LastValue = n, IsCalled = the flag (default true); when isCalled is
// true the value also defines this session's currval (PG: isCalled=false leaves currval untouched).
// setval never updates lastval (PG — §6).
func (db *engine) seqSetval(name string, n int64, isCalled bool) (int64, error) {
	key := name
	var def sequenceDef
	if d, ok := db.session.pendingSeq[key]; ok {
		def = *d
	} else if snapDef := db.sequence(name); snapDef != nil {
		def = *snapDef
	} else {
		return 0, newError(UndefinedTable, "relation does not exist: "+name)
	}
	if n < def.MinValue || n > def.MaxValue {
		return 0, newError(NumericValueOutOfRange,
			fmt.Sprintf("setval: value %d is out of bounds for sequence %s (%d..%d)",
				n, name, def.MinValue, def.MaxValue))
	}
	def.LastValue = n
	def.IsCalled = isCalled
	if db.session.pendingSeq == nil {
		db.session.pendingSeq = make(map[string]*sequenceDef)
	}
	d := def
	db.session.pendingSeq[key] = &d
	// currval is defined only when isCalled (PG do_setval: elm->last_valid set iff iscalled).
	if isCalled {
		if db.session.pendingCurrval == nil {
			db.session.pendingCurrval = make(map[string]int64)
		}
		db.session.pendingCurrval[key] = n
	}
	return n, nil
}

// seqCurrval implements currval('name') (spec/design/sequences.md §6): the value nextval/
// setval(…,true) last produced for this sequence IN THIS SESSION. Resolves the name against the
// catalog first (42P01 if absent), then reads the running update this statement (pendingCurrval)
// else the session value (sessionSeq); 55000 if it has not been defined this session.
func (db *engine) seqCurrval(name string) (int64, error) {
	if db.sequence(name) == nil {
		return 0, newError(UndefinedTable, "relation does not exist: "+name)
	}
	key := name
	if v, ok := db.session.pendingCurrval[key]; ok {
		return v, nil
	}
	if v, ok := db.session.sessionSeq[key]; ok {
		return v, nil
	}
	return 0, newError(ObjectNotInPrerequisiteState,
		"currval of sequence "+name+" is not yet defined in this session")
}

// seqLastval implements lastval() (spec/design/sequences.md §6): the CURRENT session value of the
// sequence the most recent nextval (of any sequence) ran on IN THIS SESSION — PG reads the last-used
// sequence's cached value, so a setval on that same sequence is reflected, while a setval on a
// different sequence is not. Takes no name argument (no 42P01); 55000 before the first nextval. The
// effective name and its value both honor the statement's running updates over the session state.
func (db *engine) seqLastval() (int64, error) {
	key := db.session.pendingLastName
	if key == "" {
		key = db.session.sessionLastName
	}
	if key == "" {
		return 0, newError(ObjectNotInPrerequisiteState,
			"lastval is not yet defined in this session")
	}
	if v, ok := db.session.pendingCurrval[key]; ok {
		return v, nil
	}
	if v, ok := db.session.sessionSeq[key]; ok {
		return v, nil
	}
	// A nextval always defines the sequence's session value, so a recorded last-name with no value
	// is unreachable; fall back to 55000 defensively rather than returning a wrong value.
	return 0, newError(ObjectNotInPrerequisiteState,
		"lastval is not yet defined in this session")
}

// flushPendingSequences lands the statement's pending sequence advances into the working snapshot
// (so a commit persists them) and the pending session updates into sessionSeq/sessionLastName (so
// currval/lastval see them). Called on the success of a sequence-advancing statement, while a write
// transaction is open; a no-op when nothing advanced. On statement error the pending state is
// instead discarded (cleared at the next statement), giving the transactional rollback (§5).
func (db *engine) flushPendingSequences() {
	for _, def := range db.session.pendingSeq {
		// Route each advance to its owning scope (temp-tables.md §8): a serial/IDENTITY temp column's
		// owned sequence flushes into its temp snapshot (zero file writes), a persistent one into main.
		db.putSequenceRouted(def)
	}
	if len(db.session.pendingCurrval) > 0 && db.session.sessionSeq == nil {
		db.session.sessionSeq = make(map[string]int64)
	}
	for key, v := range db.session.pendingCurrval {
		db.session.sessionSeq[key] = v
	}
	if db.session.pendingLastName != "" {
		db.session.sessionLastName = db.session.pendingLastName
	}
	db.session.pendingSeq = nil
	db.session.pendingCurrval = nil
	db.session.pendingLastName = ""
}

// checkedAddInt64 adds a + b, reporting overflow=true (and an undefined sum) when the result does
// not fit in an i64 — the overflow-safe sequence advance (sequences.md §4).
func checkedAddInt64(a, b int64) (sum int64, overflow bool) {
	sum = a + b
	// Overflow iff the operands share a sign that the sum does not.
	if (a > 0 && b > 0 && sum < 0) || (a < 0 && b < 0 && sum >= 0) {
		return 0, true
	}
	return sum, false
}

// reindexOutsideBlock is the PostgreSQL statement name when stmt is a REINDEX form that cannot run
// inside a transaction block (PreventInTransactionBlock, spec/design/indexes.md §10): CONCURRENTLY
// first, then DATABASE / SYSTEM — PostgreSQL's check order. "" for every other statement.
func reindexOutsideBlock(stmt statement) string {
	rx := stmt.Reindex
	if rx == nil {
		return ""
	}
	if rx.Concurrently {
		return "REINDEX CONCURRENTLY"
	}
	switch rx.Kind {
	case reindexDatabase:
		return "REINDEX DATABASE"
	case reindexSystem:
		return "REINDEX SYSTEM"
	}
	return ""
}
