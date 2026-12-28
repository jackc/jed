package jed

import (
	"bytes"
	"slices"
	"sync"
	"sync/atomic"
)

// Row production — the scan/stream/join execution engine (the front half of SELECT execution). This
// file holds the streaming query fast path (scanCache/stmtCache/planCacheable, tryScanQuery/
// buildScanRows) and its pull cursors (streamingCursor/bufferedScanCursor/deferredCursor), the
// streaming operators (execStreamingScan/execStreamingSort/execStreamingJoin, execWindowTopN,
// execIndexOrderScan), relation materialization (materializeRel), and the execSelectPlan entry point.
// Projection/emission is in exec_emit.go; access-path selection is in access_path.go.

// snapshotEngine builds a frozen read-snapshot engine for a streaming cursor (spec/design/streaming.md
// §5): the VISIBLE main / session-temp snapshots captured (the snapshots are immutable
// copy-on-write, so sharing the pointers pins the roots cheaply and keeps them stable for the cursor's
// life, isolated from later writes on the live handle) with NO open transaction — so the engine's
// reads see exactly the captured frozen state — plus the session envelope the per-row eval / the cost
// meter read: the cost ceilings + the SHARED lifetime gauge (the *int64 pointer — so streaming cost
// still counts against LifetimeMaxCost), the cancel poll, the Environment (entropy/clock sources), session bindings, the
// time zone, and the currval/lastval session state. The cursor evaluates its filter/projection against
// this engine, so the streaming Rows is self-contained (it does not reference the live handle, so it
// survives Database.queryValues's transient session, streaming.md §5).
func (db *engine) snapshotEngine() *engine {
	mainSnap := db.readSnap()
	tempSnap := db.tempSnap()
	attached := db.attachReadView()
	// A cursor opened inside a write transaction may outlive later statements that mutate these
	// working Snapshot objects in place. Give that uncommon path explicit root aliases; tableStore /
	// pMap clone invalidates each mutation generation before the cursor can retain it. Autocommit and
	// read-only cursors keep the allocation-focused pointer capture because published snapshots are
	// already immutable and a future writer forks them before mutation.
	if tx := db.session.tx; tx != nil && tx.writable {
		mainSnap = mainSnap.clone()
		tempSnap = tempSnap.clone()
		if len(tx.attachWorking) > 0 {
			view := make(map[string]*snapshot, len(attached))
			for name, snap := range attached {
				view[name] = snap
			}
			for name, snap := range tx.attachWorking {
				view[name] = snap.clone()
			}
			attached = view
		}
	}
	s := db.session // struct copy: shares the Environment (pointer), the lifetime gauge (pointer), and the
	// bindings and sessionSeq; reset the per-statement / transaction state below.
	s.tx = nil
	s.readPin = nil
	// A scan-lane statement cannot contain a sequence mutator (stmtIsWrite routes it away before this
	// context exists). Nil maps preserve empty-map reads and fail loudly if that invariant is ever
	// broken, while avoiding two per-cursor maps that can never receive a write.
	s.pendingSeq = nil
	s.pendingCurrval = nil
	s.pendingLastName = ""
	s.tempCommitted = tempSnap
	paths := db.paths
	if paths == nil && s.capturePaths {
		paths = &pathCapture{}
	}
	return &engine{
		paths:     paths,
		committed: mainSnap,
		session:   s,
		pageSize:  db.pageSize,
		paging:    db.paging,
		path:      db.path,
		spill:     db.spill,
		readOnly:  db.readOnly,
		// The frozen read engine carries the same pinned attachment view so a streaming read of an
		// attached database (attached-databases.md §5) resolves through it; it never commits (read-only),
		// so it needs no core back-ref. tempCommitted above already froze the temp snapshot.
		attachedCommitted: attached,
	}
}

// scanCache is one filled entry of a prepared statement's plan cache (stmtCache): the
// resolved scan plan + finalized param types, stamped with the exact ordered estimator-input
// signature they were resolved against. The selected plan stays immutable.
// A later capturing session may atomically publish its estimates.
type scanCache struct {
	capture planCapture
	// core identifies the Database the plan was resolved against (including relation-free plans).
	// inputs is the exact P2 relation-scoped estimator signature in source ordinal order.
	core        *sharedCore
	inputs      []estimatorInputSignature
	sp          *selectPlan
	logical     *selectPlan // Optional immutable stage-one input for custom misses.
	ptys        []colType
	plabels     []string
	resultTypes []string
	// sensitive: the probe plan read a parameter's value (estimator.md §6.1), so sp is not reused —
	// each execution takes its custom plan, from memo on an exact or proven equivalent binding.
	sensitive bool
	// nullRead: the probe plan assumed a parameter non-NULL; a binding with a NULL takes its custom
	// plan.
	nullRead bool
	memo     *planMemo
}

// planMemo holds a parameter-sensitive entry's custom plans and optional frequency proofs, oldest
// first, at most planMemoCapacity. Shared by every goroutine executing the statement.
type planMemo struct {
	mu      sync.Mutex
	entries []planMemoEntry
}

type planMemoEntry struct {
	reuse   *planReuse
	capture *planCapture
	key     string
	sp      *selectPlan
}

func (m *planMemo) get(key string) *selectPlan {
	return m.lookup(key, nil, false).sp
}

func (m *planMemo) lookup(key string, bound []Value, capture bool) planMemoEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.entries {
		e := &m.entries[i]
		if e.key == key || e.reuse.matches(bound) {
			if capture && e.capture == nil {
				e.capture = &planCapture{}
			}
			return *e
		}
	}
	return planMemoEntry{}
}

func (m *planMemo) put(key string, sp *selectPlan, capture *planCapture, reuse *planReuse) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		if e.key == key {
			return
		}
	}
	if len(m.entries) == planMemoCapacity {
		m.entries = append(m.entries[:0:0], m.entries[1:]...)
	}
	m.entries = append(m.entries, planMemoEntry{key: key, sp: sp, capture: capture, reuse: reuse})
}

func (m *planMemo) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

func hasNullValue(values []Value) bool {
	for _, v := range values {
		if v.kind == ValNull {
			return true
		}
	}
	return false
}

// estimatorInputSignature is collision-free by construction: identity and revision are opaque
// pointer-equality tokens owned by the pinned snapshot, never hashes. Catalog generation and table
// name remain explicit fields of the ratified tuple (spec/design/estimator.md §6).
type estimatorInputSignature struct {
	qualifier *string // resolve the same bare, main or attached name on every hit
	database  *estimatorDatabaseIdentity
	catGen    uint64
	table     string
	revision  *estimatorRevision
}

// stmtCache memoizes a prepared statement's resolved scan plan + finalized param types so a repeated
// execute skips planning entirely (spec/design/api.md §2.4) — the biggest lever for the point-lookup
// / high-frequency class (planning is ~⅔ of a point lookup's latency and ~88% of its allocations, and
// the resulting GC inflates the tail). An entry is valid only for the Database it was resolved
// against and while every ordered relation signature field still matches: database identity,
// catalog generation, normalized table name, and estimator revision. Filled only from committed
// state and only for a reusable plan (planCacheable + !paramTypes.uncacheable), so reusing it is
// result/plan/cost-identical to a fresh plan.
// Zero value is "empty". The slot is a lock-free atomic pointer: a prepared statement is a standalone
// value shared across sessions — and goroutines — so concurrent executes may race to fill it; the
// entry itself is immutable and last-writer-wins (both candidates are correct for their exact
// input signature; a statement bounced between databases or snapshots merely re-plans).
type stmtCache struct {
	astRead bool // immutable after Prepare
	p       atomic.Pointer[scanCache]
	with    atomic.Pointer[cachedWith]
}

// insertStmtCache is the separately typed prepared-INSERT slot (api.md §2.4). Keeping it separate
// from stmtCache prevents DML metadata from being forced into the SELECT-plan type. The parsed AST
// is immutable, so only one of a PreparedStatement's two slots can ever fill.
type insertStmtCache struct {
	p atomic.Pointer[insertCache]
}

// planCacheable reports whether a resolved scan plan may be memoized on a prepared statement. The
// fold / precompiled-regex exclusion is tracked separately (paramTypes.uncacheable, set at the
// node's birth — a folded uncorrelated subquery bakes in one execution's params, and a precompiled
// regex carries a per-execution cost flag). Here the relations are vetted: a set-returning / CTE /
// derived relation carries a nested plan or generator we do not vet for reuse, and a temp table has
// no persistent database identity/revision tuple — so a plan referencing any of those is never
// cached (a point lookup / plain join over persistent base tables has none).
func (db *engine) planCacheable(sp *selectPlan) bool {
	for i := range sp.rels {
		r := &sp.rels[i]
		if r.srf != nil || r.cte != nil || r.derived != nil {
			return false
		}
	}
	return !db.planTouchesTemp(sp)
}

// planTouchesTemp reports whether any of the plan's relations currently resolves to a SESSION-LOCAL
// temporary table in THIS session's visible temp domain. Checked at cache fill (a temp plan is never
// cached) and re-checked on every cache HIT: a statement is shared across sessions, and a plan cached
// where a name was persistent must not be served on a session whose temp table shadows that name —
// the temp domain is session-local and intentionally has no cache signature.
// Cheap: one map lookup per relation, against a usually-empty temp catalog.
func (db *engine) planTouchesTemp(sp *selectPlan) bool {
	for i := range sp.rels {
		r := &sp.rels[i]
		if r.db != nil {
			if *r.db == "temp" {
				return true
			}
			continue
		}
		if db.isTempTable(r.tableName) {
			return true
		}
	}
	return false
}

// estimatorInputFor resolves one base relation against this execution's visible pinned snapshots.
// Temp and synthetic/catalog relations are uncacheable until they receive a complete identity.
func (db *engine) estimatorInputFor(r *planRel) (estimatorInputSignature, bool) {
	var snap *snapshot
	if r.db == nil {
		if db.isTempTable(r.tableName) {
			return estimatorInputSignature{}, false
		}
		snap = db.readSnap()
	} else {
		switch *r.db {
		case "temp":
			return estimatorInputSignature{}, false
		case "main":
			snap = db.readSnap()
		default:
			snap = db.attachReadSnap(*r.db)
		}
	}
	if snap == nil {
		return estimatorInputSignature{}, false
	}
	table := r.tableName
	def, ok := snap.table(table)
	if !ok {
		return estimatorInputSignature{}, false
	}
	// A dynamic timezone set can change independently of the catalog generation.
	for _, ix := range def.Indexes {
		if ix.TimezoneDeps.Dynamic {
			return estimatorInputSignature{}, false
		}
	}
	return estimatorInputSignature{
		qualifier: r.db,
		database:  snap.estimatorIdentity,
		catGen:    snap.catGen,
		table:     table,
		revision:  snap.estimatorRevisionFor(table),
	}, true
}

func (db *engine) estimatorInputs(sp *selectPlan) ([]estimatorInputSignature, bool) {
	inputs := make([]estimatorInputSignature, len(sp.rels))
	for i := range sp.rels {
		input, ok := db.estimatorInputFor(&sp.rels[i])
		if !ok {
			return nil, false
		}
		inputs[i] = input
	}
	return inputs, true
}

func reusableIndexCount(arg *rExpr) bool {
	if arg.kind != reSubquery || arg.subKind != sqScalar || !arg.attemptSafe {
		return false
	}
	body := arg.subPlan.sel
	if body == nil || len(body.rels) != 1 || len(body.phys.relBounds) != 1 {
		return false
	}
	b := body.phys.relBounds[0]
	return b != nil && b.index != nil && b.index.countOnly && queryPlanReferencesOuter(arg.subPlan, 0)
}

// Account for every resolved body by identity so a subquery elsewhere
// cannot slip through the WHERE check. A hash build owns mutable state.
func (db *engine) scanInputs(sp *selectPlan, bodies []*selectPlan) ([]estimatorInputSignature, bool) {
	if len(bodies) == 0 {
		return db.estimatorInputs(sp)
	}
	for _, join := range sp.phys.existence {
		if join.index == nil {
			return nil, false
		}
	}
	allowed := make(map[*selectPlan]bool, len(bodies))
	for _, term := range flattenConjuncts(sp.postJoinFilter()) {
		if term.kind == reNot {
			term = term.operand
		}
		switch term.kind {
		case reSubquery:
			if term.attemptSafe && term.existence != nil && term.existence.index != nil {
				allowed[term.subPlan.sel] = true
			}
		case reCompare:
			for _, arg := range []*rExpr{term.lhs, term.rhs} {
				if reusableIndexCount(arg) {
					allowed[arg.subPlan.sel] = true
				}
			}
		}
	}
	inputs, ok := db.estimatorInputs(sp)
	if !ok {
		return nil, false
	}
	for _, body := range bodies {
		if !allowed[body] || !db.planCacheable(body) {
			return nil, false
		}
		for i := range body.rels {
			input, ok := db.estimatorInputFor(&body.rels[i])
			if !ok {
				return nil, false
			}
			inputs = append(inputs, input)
		}
	}
	return inputs, true
}

func (db *engine) estimatorInputsMatch(want []estimatorInputSignature) bool {
	for _, expected := range want {
		var snap *snapshot
		if expected.qualifier == nil {
			if _, ok := db.tempSnap().tableByKey(expected.table); ok {
				return false
			}
			snap = db.readSnap()
		} else if *expected.qualifier == "temp" {
			return false
		} else if *expected.qualifier == "main" {
			snap = db.readSnap()
		} else {
			snap = db.attachReadSnap(*expected.qualifier)
		}
		if snap == nil {
			return false
		}
		if _, ok := snap.tableByKey(expected.table); !ok ||
			snap.estimatorIdentity != expected.database || snap.catGen != expected.catGen ||
			snap.estimatorRevisionForKey(expected.table) != expected.revision {
			return false
		}
	}
	return true
}

// tryScanQuery serves stmt as a lazy STREAMING or BUFFERED query (spec/design/streaming.md §3/§4),
// planning it EXACTLY ONCE and classifying streaming-vs-buffered from that single plan — the
// plan-once replacement for the old tryStreamingQuery + tryBufferedQuery pair, each of which
// re-planned the same statement. Returns (rows, true, nil) for a top-level read SELECT; (nil, false,
// nil) for a shape no scan lane covers (a non-SELECT, a write — incl. a nextval/setval SELECT,
// stmtIsWrite — or a top-level set-op / VALUES / WITH), so the caller falls through to the deferred /
// materialized paths. When sc is non-nil (a prepared statement) a repeated execute over unchanged
// estimator inputs reuses the cached plan and skips planning + the fold; ad-hoc callers pass nil and still
// plan exactly once. The conformance corpus drives this lazy lane for every read (the harness routes
// through queryValues), cross-checked to yield identical rows + total cost as the materialized drive
// under full drain (streaming.md §6).
func (db *engine) tryScanQuery(stmt statement, params []Value, sc *stmtCache) (*Rows, bool, error) {
	if stmt.Select == nil || db.queryIsWrite(stmt, sc) {
		// A catalog change can route a SELECT through a mutating view.
		if stmt.Select != nil && stmt.Select.request != nil {
			return nil, false, unsupportedReplay()
		}
		return nil, false, nil
	}
	// Cache HIT: the statement still belongs to the same shared Database and every ordered base
	// relation has the same exact identity/generation/name/revision tuple. Resolving those tuples also
	// rejects a session-local temp shadow or a missing/replaced attachment. Reuse the finalized param
	// types — no param-type walk — and, for a value-blind statement, the resolved plan: no planQuery,
	// no fold. A cached plan carries no subquery to fold, so the shared
	// plan is never mutated; params are still bound per execute. A parameter-sensitive statement
	// (estimator.md §6.1) takes its custom plan: from the memo for a binding planned before, else
	// planned once with the values.
	rsnap := db.readSnap()
	if sc != nil {
		if c := sc.p.Load(); c != nil && c.core == db.core && db.estimatorInputsMatch(c.inputs) {
			bound, err := bindParamsWithLabels(params, c.ptys, c.plabels, db.inputZone())
			if err != nil {
				return nil, false, err
			}
			if !c.sensitive && !(c.nullRead && hasNullValue(bound)) {
				return db.cachedScanRows(stmt.Select, c, c.sp, bound, &c.capture, nil)
			}
			key := planMemoKey(bound)
			if c.sensitive {
				if entry := c.memo.lookup(key, bound, db.session.capturePlan); entry.sp != nil {
					return db.cachedScanRows(stmt.Select, c, entry.sp, bound, entry.capture, entry.reuse)
				}
			}
			ptypes := &paramTypes{}
			var plan queryPlan
			var captured []PlanNode
			var reuse *planReuse
			var captureKey string
			if err := db.withPlanValues(bound, func() (err error) {
				frame := db.currentPlanFrame()
				if c.sensitive && len(bound) == 1 && bound[0].kind == ValInt {
					frame.reuse = &planReuse{}
				}
				plan, err = db.planCustomScan(stmt.Select, c.logical, ptypes)
				// Only planning reads determine the physical reuse proof.
				if frame.reuse != nil && frame.reuse.entries != nil {
					reuse = frame.reuse
				}
				if err == nil && db.session.capturePlan {
					// Extra estimate reads can invalidate snapshot reuse without
					// invalidating the selected plan. Continue a private proof.
					if reuse != nil {
						proof := *reuse
						frame.reuse = &proof
					}
					captured = db.capturePlan(plan)
					if reuse != nil && frame.reuse == nil {
						captureKey = key
					}
				}
				return err
			}); err != nil {
				return nil, false, err
			}
			if plan.sel == nil {
				return nil, false, nil
			}
			db.prepareSpecialization(plan.sel, c.ptys)
			if c.sensitive && rsnap == db.committed && !ptypes.uncacheable && db.planCacheable(plan.sel) {
				c.memo.put(key, plan.sel, memoCapture(captured, captureKey), reuse)
				return db.buildScanRows(plan.sel, c.resultTypes, bound, false, captured)
			}
			return db.buildScanRows(plan.sel, c.resultTypes, bound, true, captured)
		}
	}
	// MISS: plan in a probe frame, bind, and plan again with the values when the probe read one
	// (estimator.md §6.1).
	planning := db.beginPlanning()
	defer planning.end()
	ptypes := &paramTypes{}
	if sc != nil && len(params) == 0 {
		ptypes.probeBodies = []*selectPlan{}
	} else if sc != nil && rsnap == db.committed {
		ptypes.templateSource = stmt.Select
	}
	plan, err := db.planQuery(queryExpr{Select: stmt.Select}, nil, nil, ptypes)
	if err != nil {
		return nil, false, err
	}
	if plan.sel == nil {
		return nil, false, nil // set-op / VALUES / WITH — a scan lane does not cover it
	}
	probe := plan.sel
	ptys, err := ptypes.finalize()
	if err != nil {
		return nil, false, err
	}
	plabels := paramLabels(len(ptys))
	resultTypes := typeNames(probe.columnTypes)
	bound, err := bindParamsWithLabels(params, ptys, plabels, db.inputZone())
	if err != nil {
		return nil, false, err
	}
	sensitive, nullRead := planning.probeFacts()
	var reusable, captured []PlanNode
	if sc != nil && db.session.capturePlan && planning.probing() && !sensitive && !hasNullValue(bound) {
		// Probe the estimator independently while the expression frame is
		// live. Its observations must not change the selected plan.
		saved := *planning.frame
		candidate := db.capturePlan(queryPlan{sel: probe})
		if !planning.frame.sensitive {
			reusable = candidate
		}
		*planning.frame = saved
	}
	sp, customReusable := probe, false
	if planning.bind(bound) {
		cp := &paramTypes{}
		custom, err := db.planQuery(queryExpr{Select: stmt.Select}, nil, nil, cp)
		if err != nil {
			return nil, false, err
		}
		sp = custom.sel
		customReusable = sc != nil && sensitive && !cp.uncacheable && db.planCacheable(sp)
	}
	if stmt.Select.request == nil || sp == probe {
		db.prepareSpecialization(probe, ptys)
	}
	if sp != probe {
		db.prepareSpecialization(sp, ptys)
	}
	if db.session.capturePlan {
		captured = reusable
		if captured == nil {
			captured = db.capturePlan(queryPlan{sel: sp})
		}
	}
	planning.end()
	if sc != nil && db.core != nil && rsnap == db.committed && !ptypes.uncacheable && db.planCacheable(probe) {
		inputs, ok := db.scanInputs(probe, ptypes.probeBodies)
		if !ok {
			return db.buildScanRows(sp, resultTypes, bound, true, captured)
		}
		memo := &planMemo{}
		if customReusable {
			memo.put(planMemoKey(bound), sp, memoCapture(captured, ""), nil)
		}
		entry := &scanCache{
			core: db.core, inputs: inputs, sp: probe, ptys: ptys, plabels: plabels,
			resultTypes: resultTypes, sensitive: sensitive, nullRead: nullRead, memo: memo,
		}
		if sensitive {
			entry.logical = ptypes.logical
		}
		entry.capture.publish(reusable, "")
		sc.p.Store(entry)
	}
	return db.buildScanRows(sp, resultTypes, bound, true, captured)
}

// A statement may first be prepared by a session without plan capture.
// Publish immutable snapshots on demand, separately from the plan and
// its reuse proof. Concurrent first captures can safely race to publish.
type planCapture struct {
	shared atomic.Pointer[boundCapture]
	exact  atomic.Pointer[boundCapture]
}

type boundCapture struct {
	key   string
	nodes []PlanNode
}

func memoCapture(nodes []PlanNode, key string) *planCapture {
	if nodes == nil {
		return nil
	}
	capture := &planCapture{}
	capture.publish(nodes, key)
	return capture
}

func (c *planCapture) publish(nodes []PlanNode, exactKey string) {
	if nodes == nil {
		return
	}
	if exactKey == "" {
		c.shared.Store(&boundCapture{nodes: nodes})
	} else {
		c.exact.Store(&boundCapture{key: exactKey, nodes: nodes})
	}
}

func (db *engine) cachedScanRows(sel *selectStmt, c *scanCache, sp *selectPlan, bound []Value, capture *planCapture, reuse *planReuse) (*Rows, bool, error) {
	if !db.session.capturePlan {
		return db.buildScanRows(sp, c.resultTypes, bound, false, nil)
	}
	if shared := capture.shared.Load(); shared != nil && (c.sensitive || !hasNullValue(bound)) {
		return db.buildScanRows(sp, c.resultTypes, bound, false, shared.nodes)
	}
	if exact := capture.exact.Load(); exact != nil && exact.key == planMemoKey(bound) {
		return db.buildScanRows(sp, c.resultTypes, bound, false, exact.nodes)
	}
	var nodes []PlanNode
	share := true
	if len(bound) == 0 {
		nodes = db.capturePlan(queryPlan{sel: sp})
	} else {
		// Resolved parameters belong to their original, now closed frame.
		// Derive the first snapshot in a private frame. For a frequency hit
		// continue the saved proof, including any extra estimator reads.
		err := db.withPlanValues(bound, func() error {
			f := db.currentPlanFrame()
			if reuse != nil {
				proof := *reuse
				f.reuse = &proof
			} else if !c.sensitive {
				f.reuse = &planReuse{}
			}
			q, err := db.planCustomScan(sel, c.logical, &paramTypes{})
			if err != nil {
				return err
			}
			nodes = db.capturePlan(q)
			switch {
			case !c.sensitive:
				// Generic captures are shared only if no value was read and no
				// NULL binding could have changed a non-NULL assumption.
				share = !hasNullValue(bound) && f.reuse != nil && f.reuse.entries == nil
			case reuse != nil:
				// Without a frequency proof a custom entry already uses exact keys.
				share = f.reuse != nil
			}
			return nil
		})
		if err != nil {
			return nil, false, err
		}
	}
	var exactKey string
	if !share {
		exactKey = planMemoKey(bound)
	}
	capture.publish(nodes, exactKey)
	return db.buildScanRows(sp, c.resultTypes, bound, false, nodes)
}

// capturePlan renders the selected plan before subquery folding.
func (db *engine) capturePlan(sp queryPlan) []PlanNode {
	var e estimatedPlan
	if sp.with != nil {
		e = db.estimateWithPlan(sp.with, nil, true)
	} else {
		e = db.estimateQueryPlan(sp, nil)
	}
	r := explainRender{estimates: e.nodes, plan: make([]PlanNode, 0, len(e.nodes))}
	if sp.with != nil {
		r.frameDepth = -1
	}
	if db.renderQueryPlan(&r, sp, 0) != nil {
		return nil
	}
	return r.plan
}

// buildScanRows takes the bound params, optionally folds uncorrelated subqueries to constants (doFold — done on
// a freshly-planned plan, skipped for a cached one with no foldable subquery), classifies the plan as
// direct-pull or buffered via pullStreamingScanEligible, and returns the matching lazy cursor. When
// doFold is false, sp is a shared cached plan and stays strictly read-only. The direct branch handles
// full/contiguous-PK scans; generalized bounded streams run through the buffered cursor on first pull.
// Under full drain the rows + total cost are byte-identical to the eager path.
func (db *engine) buildScanRows(sp *selectPlan, resultTypes []string, bound []Value, doFold bool, captured []PlanNode) (*Rows, bool, error) {
	if !db.session.capturePlan {
		captured = nil
	} else if captured == nil {
		_ = db.withPlanValues(bound, func() error {
			captured = db.capturePlan(queryPlan{sel: sp})
			return nil
		})
	}
	// Fold globally uncorrelated subqueries into execution-local slots. The
	// fold's own cost was already charged to the shared lifetime gauge by its sub-executions; it is
	// added to the cursor's reported cost below (mirroring runQueryExpr's r.cost += …). A cached plan
	// has no foldable subquery, so skipping the fold leaves cost identical.
	var profile *actualCostProfile
	if doFold && len(captured) > 0 {
		profile = newActualCostProfile()
		prev := db.explainActual
		db.explainActual = profile
		defer func() { db.explainActual = prev }()
	}
	var subqueryCost int64
	if doFold {
		if db.session.capturePaths && db.paths == nil {
			db.paths = &pathCapture{}
			defer func() { db.paths = nil }()
		}
		if err := db.foldUncorrelatedInSelect(sp, bound, cteCtx{}, &subqueryCost); err != nil {
			return nil, false, err
		}
	}

	if pullStreamingScanEligible(sp) {
		// Resolve the scan bound (the PK pushdown, if any) and the up-front cost block. An empty bound
		// (e.g. pk = NULL) admits no row.
		b := unboundedBound()
		// A WHERE contradiction (planner.md §3.1) admits no row: no page, no row, no charge.
		empty := sp.whereContradiction()
		var pointKey []byte
		isPoint := false
		if !empty && sp.phys.relBounds[0] != nil && sp.phys.relBounds[0].pk != nil {
			pointKey, isPoint, empty = db.buildCompletePKPoint(sp.phys.relBounds[0].pk, bound, nil, nil)
			if !isPoint {
				b, empty = db.buildKeyBound(sp.phys.relBounds[0].pk, bound, nil, nil)
			}
		}
		snap := db.snapshotEngine()
		store := snap.lkpStoreScoped(sp.rels[0].db, sp.rels[0].tableName)
		overlap, slabs, fetches := 0, 0, 0
		var pointScan *pointStoreScan
		if isPoint && !empty {
			fetches = store.descentFetches() // a whole-key descent (cost.md §3 "index_fetch")
		}
		if isPoint && !empty && store.anySpillableTouched(sp.relMasks[0]) {
			row, found, pages, decompress, getErr := store.GetWithUnits(pointKey, sp.relMasks[0])
			if getErr != nil {
				return nil, false, getErr
			}
			overlap, slabs = pages, decompress
			if !found {
				row = nil
			}
			pointScan = store.pointScanPrefetched(row)
		} else if isPoint && !empty {
			overlap = store.pointNodeCount()
			pointScan = store.pointScanDeferred(pointKey)
		} else if isPoint {
			pointScan = store.pointScanPrefetched(nil)
		} else if !empty {
			var err error
			if overlap, slabs, err = store.OverlapScanUnits(b, sp.relMasks[0]); err != nil {
				return nil, false, err
			}
			fetches = store.pointFetches(b)
		}
		meter := snap.session.newMeter()
		meter.Accrued = subqueryCost // the folded constant cost (lifetime already charged)
		meter.Charge(costs.PageRead*int64(overlap) + costs.ValueDecompress*int64(slabs) + costs.IndexFetch*int64(fetches))

		var offset int64
		if sp.offset != nil {
			offset = *sp.offset
		}
		cur := &streamingCursor{
			eng:      snap,
			plan:     sp,
			env:      &evalEnv{exec: snap, params: bound, outer: nil, rng: snap.session.statementRng(), ctes: cteCtx{}},
			meter:    meter,
			offset:   offset,
			limit:    sp.limit,
			distinct: sp.distinct,
			done:     empty || (sp.limit != nil && *sp.limit == 0),
		}
		if !cur.done {
			if cur.distinct {
				cur.seen = newStateMapCharged(snap, meter.stateCharge())
			}
			if isPoint {
				cur.point = pointScan
			} else {
				cur.scan = store.storeScan(b, sp.phys.pkReverse)
			}
			if ra := newReadAhead(sp.filter, sp.projections, snap.session.env.hosts); ra != nil {
				fe, pe := *cur.env, *cur.env
				fe.hostBatch, pe.hostBatch = ra.filter, ra.project
				cur.ahead, cur.filterEnv, cur.projectEnv = ra, &fe, &pe
			} else if cur.scan != nil {
				cur.trySelection = sp.filter != nil || !projectsOnlyColumns(sp)
			}
		}
		rows := &Rows{paths: snap.paths, plan: captured, columnNames: sp.columnNames, columnTypes: resultTypes}
		if len(captured) > 0 || snap.paths != nil {
			rows.direct = cur
			cur.profile = &pipelineCosts{scanCost: meter.Accrued - subqueryCost}
			if profile != nil {
				for _, cost := range profile.folded[actualCostKey{frame: 1, node: "Filter"}] {
					cur.profile.filterCost += cost
				}
			}
		}
		rows.cursor = specializeScanCursor(cur)
		return rows, true, nil
	}

	// Blocking (buffered) shape: buffers its input but yields the output one row at a time via
	// bufferedScanCursor — bounding peak output memory and letting a caller's early exit skip the
	// projection of rows it never pulls (the top-N-over-the-buffer win, streaming.md §4).
	snap := db.snapshotEngine()
	if profile == nil && len(captured) > 0 {
		profile = newActualCostProfile()
		profile.cachedRoot = sp
	}
	profile.beginFrame()
	snap.explainActual = profile
	if profile != nil {
		profile.cursorBase = subqueryCost
	}
	meter := snap.session.newMeter()
	meter.Accrued = subqueryCost // the folded constant cost (lifetime already charged)
	c := &bufferedScanCursor{
		eng:    snap,
		plan:   sp,
		params: bound,
		rng:    snap.session.statementRng(),
		meter:  meter,
	}
	return &Rows{paths: snap.paths, profile: profile, plan: captured, columnNames: sp.columnNames, columnTypes: resultTypes, cursor: c}, true, nil
}

// streamingCursor is the lazy pull pipeline behind a streaming Rows cursor (spec/design/streaming.md
// §3/§4, S3): execStreamingScan's per-row loop turned inside out so the CALLER pulls each row. It
// holds a frozen snapshot engine (eval's exec — so the cursor is self-contained and outlives the
// handle, streaming.md §5), a pull storeScan over that snapshot (the scan pin), the resolved + folded
// plan, an evalEnv, and its own cost meter. Each nextRow runs scan → resolve touched columns → WHERE →
// project for ONE output row, accruing the identical cost units at the identical sites as the eager
// path — so a fully-drained streaming query observes the same rows + total cost (streaming.md §6),
// while a caller that stops early reads (and charges) less.
type streamingCursor struct {
	profile  *pipelineCosts // optional scan and filter counters
	eng      *engine
	plan     *selectPlan
	env      *evalEnv
	meter    *costMeter
	scan     *storeScan
	point    *pointStoreScan
	offset   int64
	limit    *int64
	distinct bool
	seen     *stateMap // the DISTINCT dedup set (memory.md §6.2), returned when the scan ends
	// onRun is DISTINCT ON's last kept key over the scan's own order (planner.md §4).
	onRun    distinctOnRun
	passed   int64 // survivors past the filter+dedup so far (OFFSET runs against this)
	produced int64 // output rows produced so far (the LIMIT short-circuit runs against this)
	done     bool  // scan exhausted, LIMIT window full, or empty bound — then nextRow is a no-op
	// ahead is the read-ahead window when the WHERE or projection has an eligible host call
	// (extensibility.md §4.2.1 "In-hand and pulled sites"), with the env each prefetch evaluates on.
	ahead      *readAhead
	filterEnv  *evalEnv
	projectEnv *evalEnv
	// input is private to this execution. Only the ordinary range pull reuses it;
	// read-ahead retains rows, point scans have only one row, and outputs always own
	// separate slices. No scratch is stored on a shared plan or prepared statement.
	input storedRow
	// Delay bitmap setup until a second record is needed. A first-row
	// hit can finish the window or satisfy the only pull from the host.
	trySelection bool
	selection    *leafStream
	typed        *typedScan
}

func (c *streamingCursor) nextRow() ([]Value, bool, error) {
	return c.nextProjected(nil)
}

// A single inline consumer supplies a reusable projection buffer. Host
// pulls leave it nil so that each returned row owns its slices.
func (c *streamingCursor) nextProjected(dst []Value) ([]Value, bool, error) {
	if c.done {
		return nil, false, nil
	}
	// The LIMIT short-circuit: once the window is full, stop WITHOUT pulling another row — so no
	// further leaf is faulted (the streaming early-exit win; cost.md §3 "LIMIT short-circuit").
	if c.limit != nil && c.produced >= *c.limit {
		c.done = true
		c.seen.release() // the scan ended (memory.md §6.2)
		return nil, false, nil
	}
	for {
		var row storedRow
		var ok bool
		var err error
		at := -1 // the row's read-ahead window index, or -1
		if c.ahead != nil {
			// From the read-ahead window: its pull charges nothing and defers a storage error to this
			// same point (§4.2.1).
			var remaining int64
			if c.limit != nil {
				remaining = satAddInt64(c.offset, *c.limit) - c.passed
			}
			window := readAheadCap(c.meter, costs.StorageRowRead, remaining, c.limit != nil)
			at, ok, err = c.ahead.next(window, c.pull)
			if ok {
				row = c.ahead.rows[at]
			}
		} else if c.point != nil {
			row, ok, err = c.point.next()
		} else {
			if c.trySelection && c.input != nil {
				c.trySelection = false
				c.typed, c.selection = bindStreamingScan(c.plan, c.scan.store, c.env, c.offset)
				if c.typed != nil {
					c.typed.profile = c.profile
				}
				if c.selection != nil {
					c.selection.profile = c.profile
				}
			}
			if c.typed != nil {
				if output, handled, err := c.typed.next(c.scan.cur, &c.passed, c.meter); handled {
					if output < 0 {
						c.done = true
						c.seen.release()
						return nil, false, err
					}
					c.produced++
					return c.typed.row(output, dst), true, nil
				}
			}
			if c.selection != nil {
				if err := c.selection.skip(c.scan.cur, &c.passed, c.offset, c.meter); err != nil {
					return nil, false, err
				}
			}
			_, row, ok, err = c.scan.cur.nextInto(&c.input)
		}
		if err != nil {
			return nil, false, err
		}
		if !ok {
			c.done = true
			c.seen.release() // the scan ended (memory.md §6.2)
			return nil, false, nil
		}
		if err := c.meter.Step(); err != nil { // enforce the cost ceiling / cancellation per scanned row
			return nil, false, err
		}
		c.meter.Charge(costs.StorageRowRead)
		if c.profile != nil {
			c.profile.scanCost += costs.StorageRowRead
			c.profile.scanned++
		}
		// Materialize the touched columns left unfetched by the lazy load (large-values.md §14); the
		// chain reads were already metered in the up-front block (cost.md §3).
		if c.point != nil {
			row, err = c.point.resolveColumns(row, c.plan.relMasks[0])
		} else if c.ahead == nil {
			row, err = c.scan.store.resolveColumnsInPlace(row, c.plan.relMasks[0])
		} else {
			row, err = c.scan.resolveColumns(row, c.plan.relMasks[0])
		}
		if err != nil {
			return nil, false, err
		}
		filterEnv, projectEnv := c.env, c.env
		if at >= 0 {
			filterEnv, projectEnv = c.filterEnv, c.projectEnv
		}
		if c.plan.filter != nil {
			if at >= 0 {
				c.ahead.setRow(c.ahead.filter, at, c.env, c.meter)
			}
			before := c.meter.Accrued
			var v bool
			if k := c.plan.filterKernel(); k != nil {
				v, err = k.evalFilter(row, filterEnv, c.meter)
			} else {
				v, err = c.plan.filter.evalFilter(row, filterEnv, c.meter)
			}
			if c.profile != nil {
				c.profile.filterCost += c.meter.Accrued - before
			}
			if err != nil {
				return nil, false, err
			}
			if !v {
				continue
			}
		}
		// DISTINCT ON over the scan's own order (planner.md §4): a row of the previous kept row's key
		// run is dropped unprojected, as after the sort (grammar.md §11.1).
		if c.plan.distinctOn > 0 && !c.onRun.newRun(row, c.plan.order[:c.plan.distinctOn]) {
			if c.profile != nil {
				c.profile.duplicates++
			}
			continue
		}
		if c.distinct {
			// DISTINCT (cost.md §3): project EVERY scanned filtered row (the dedup key, charged even
			// for a duplicate — the §3 asymmetry), drop a value already seen, then OFFSET/LIMIT window
			// the survivors — exactly execStreamingScan.
			if at >= 0 {
				c.ahead.setRow(c.ahead.project, at, c.env, c.meter)
			}
			projected := make([]Value, len(c.plan.projections))
			for i, p := range c.plan.projections {
				v, err := p.eval(row, projectEnv, c.meter)
				if err != nil {
					return nil, false, err
				}
				projected[i] = v
			}
			if err := chargeHashKeys(c.meter, projected); err != nil {
				return nil, false, err
			}
			inserted, err := c.seen.insert(projected)
			if err = c.meter.costFirst(err); err != nil {
				return nil, false, err
			}
			if !inserted {
				if c.profile != nil {
					c.profile.duplicates++
				}
				continue
			}
			c.passed++
			if c.passed <= c.offset {
				continue
			}
			c.meter.Charge(costs.RowProduced)
			c.produced++
			return projected, true, nil
		}
		c.passed++
		if c.passed <= c.offset {
			continue
		}
		c.meter.Charge(costs.RowProduced)
		if at >= 0 {
			c.ahead.setRow(c.ahead.project, at, c.env, c.meter)
		}
		projected := dst
		if projected == nil {
			projected = make([]Value, len(c.plan.projections))
		}
		for i, p := range c.plan.projections {
			var v Value
			if k := c.plan.projectionKernel(i); k != nil {
				v, err = k.eval(row, projectEnv, c.meter)
			} else {
				v, err = p.eval(row, projectEnv, c.meter)
			}
			if err != nil {
				return nil, false, err
			}
			projected[i] = v
		}
		c.produced++
		return projected, true, nil
	}
}

// pull reads the next row from the cursor's scan feed — the read-ahead window's source.
func (c *streamingCursor) pull() (storedRow, bool, error) {
	if c.point != nil {
		return c.point.next()
	}
	_, row, ok, err := c.scan.next()
	return row, ok, err
}

func (c *streamingCursor) costAccrued() int64 { return c.meter.Accrued }

// close marks the cursor done; the pinned snapshot is owned by eng/scan and reclaimed by the GC, and
// the watermark deregister (if any) lives on the Rows (streaming.md §5). Idempotent.
func (c *streamingCursor) close() {
	if c.profile != nil && c.eng.paths != nil {
		c.eng.paths.stream(c)
	}
	c.done = true
	c.plan.closeExistenceJoins()
	c.input = nil
	c.selection = nil
	c.typed = nil
	if c.seen != nil {
		c.seen.close()
	}
}

// tryBufferedQuery tries to serve stmt as a lazy BUFFERED query (spec/design/streaming.md §4, S4) — the
// bufferedScanCursor is the lazy BUFFERED pull pipeline behind a Query Rows cursor for a plan with a
// blocking operator (spec/design/streaming.md §4, S4) — the generalization of the spilling sorter's
// pull iterator to every blocking shape. It owns a frozen snapshot engine (eval's exec — so the cursor
// is self-contained and outlives the handle, streaming.md §5), the resolved + folded plan, bound
// params, a per-statement entropy cell, its own cost meter, and the lazy emission state. On its FIRST
// nextRow it runs the blocking part (execSelectEmit) to completion into an emitter — buffering the input
// (correctly: a sort/group/dedup/join must see it all) and charging the scan/sort/group/dedup cost —
// then yields its buffer ONE row at a time: an emitProject row is projected (and charges row_produced +
// projection) on emission, an emitSorted row is pulled from the `sorted` iterator and projected (the
// streaming-sort output, streaming.md §4/§7), an emitIdentity/emitFinal row is handed out (already
// projected). So peak output memory is one row, a caller's early exit skips the projection of the rows
// it never pulls, and a fully-drained query observes the same rows + total cost as the eager path
// (streaming.md §6).
type bufferedScanCursor struct {
	eng    *engine
	plan   *selectPlan
	params []Value
	rng    *stmtRng
	meter  *costMeter
	ran    bool    // has the blocking part run? (it runs on the first nextRow)
	em     emitter // the emission descriptor, valid once ran
	idx    int64   // next row index: [em.start, em.end) for buffer modes, [0, len) for emitFinal
	done   bool    // exhausted or closed — then nextRow is a no-op
	// batch is the emitProject projection's host-function batch prefetch (extensibility.md §4.2.1),
	// or nil when no call in it is eligible. Built once the blocking part has run.
	batch *hostBatch
	// ahead is the emitSorted projection's read-ahead window (extensibility.md §4.2.1), or nil when no
	// call in it is eligible; projectEnv is the env its prefetch evaluates on. Built once the
	// blocking part has run.
	ahead      *readAhead
	projectEnv *evalEnv
	// scratch is the batch-of-one host-call storage every row's projection env shares
	// (extensibility.md §4.2.1 "The call path's floor") — the cursor is pulled by one goroutine at a
	// time, and a call holds the storage only while its kernel runs.
	scratch hostCallScratch
}

func (c *bufferedScanCursor) nextRow() ([]Value, bool, error) {
	if c.done {
		return nil, false, nil
	}
	// Run the blocking part on the FIRST pull (streaming.md §4 — a blocking cursor runs the blocking
	// part then yields its buffer lazily). A mid-blocking cost abort / cancellation / trap surfaces HERE
	// (during iteration), not at Query time (streaming.md §6).
	if !c.ran {
		em, err := c.eng.execSelectEmit(c.plan, nil, c.params, cteCtx{}, c.rng, c.meter, nil)
		if err != nil {
			return nil, false, err
		}
		c.em = em
		c.ran = true
		if em.mode != emitFinal {
			c.idx = em.start
		}
		if em.mode == emitProject {
			c.batch = newHostBatch(c.plan.projections, c.eng.session.env.hosts)
		}
		if em.mode == emitSorted && !em.precharged && !em.identity {
			if ra := newReadAhead(nil, c.plan.projections, c.eng.session.env.hosts); ra != nil {
				c.ahead = ra
				c.projectEnv = &evalEnv{exec: c.eng, params: c.params, outer: nil, rng: c.rng, ctes: cteCtx{}, hostBatch: ra.project, hostScratch: &c.scratch}
			}
		}
	}
	switch c.em.mode {
	case emitPipeline:
		row, ok, err := c.em.pipeline.next()
		if !ok && err == nil {
			c.em.pipeline.record(c.eng.explainActual)
		}
		return row, ok, err
	case emitTyped:
		if c.idx >= c.em.end {
			c.em.typed.release(c.meter)
			c.done = true
			return nil, false, nil
		}
		c.idx++
		row, err := c.em.typed.next(c.meter, nil)
		if err == nil && c.em.identity {
			size := memRowBytes(row)
			c.meter.releaseQuery(size)
			c.em.typed.retained -= size
		}
		return row, err == nil, err
	case emitFinal:
		// Already projected + charged — hand the next row out (no further cost).
		if c.idx >= int64(len(c.em.final)) {
			c.done = true
			return nil, false, nil
		}
		row := c.em.final[c.idx]
		c.idx++
		// It leaves engine ownership, so its query-memory charge is released (memory.md §5.3).
		c.meter.releaseRow(row)
		return row, true, nil
	case emitSorted:
		// The streaming sort's lazy output: pull the next windowed row, charge row_produced, and
		// project it (streaming.md §4/§7). The output slice is never built; an early exit (close)
		// releases any undrained spill runs.
		if c.idx >= c.em.end {
			c.done = true
			c.em.sorted.close()
			return nil, false, nil
		}
		var row storedRow
		var ok bool
		var err error
		at := -1 // the row's read-ahead window index, or -1
		if c.ahead != nil {
			window := readAheadCap(c.meter, costs.RowProduced, c.em.end-c.idx, true)
			if at, ok, err = c.ahead.next(window, c.em.sorted.next); ok {
				row = c.ahead.rows[at]
			}
		} else {
			row, ok, err = c.em.sorted.next()
		}
		if err != nil {
			return nil, false, err
		}
		if !ok {
			c.done = true
			c.em.sorted.close()
			return nil, false, nil
		}
		c.idx++
		if c.em.precharged {
			return row, true, nil
		}
		if err := c.em.chargeSortedRow(c.plan, c.meter); err != nil {
			return nil, false, err
		}
		if c.em.identity {
			return row, true, nil
		}
		env := &evalEnv{exec: c.eng, params: c.params, outer: nil, rng: c.rng, ctes: cteCtx{}, hostScratch: &c.scratch}
		if at >= 0 {
			c.ahead.setRow(c.ahead.project, at, env, c.meter)
			env = c.projectEnv
		}
		projected := make([]Value, len(c.plan.projections))
		for i, p := range c.plan.projections {
			v, perr := p.eval(row, env, c.meter)
			if perr != nil {
				return nil, false, perr
			}
			projected[i] = v
		}
		return projected, true, nil
	case emitIdentity:
		// Pre-projected (the DISTINCT dedup) — charge only row_produced per emitted row.
		if c.idx >= c.em.end {
			c.done = true
			return nil, false, nil
		}
		row := c.em.final[c.idx]
		c.idx++
		if err := c.meter.Step(); err != nil { // enforce the cost ceiling / cancellation per produced row
			return nil, false, err
		}
		c.meter.Charge(costs.RowProduced)
		c.meter.releaseRow(row) // it leaves engine ownership (memory.md §5.3)
		return row, true, nil
	case emitColumnar:
		// Columnar projection (packed-leaf.md §11 Tracks A2–A4): gather this row from the dense lanes — a
		// bare-column projection with no full-width row — charging only row_produced (a bare column ref
		// evaluates to a zero-cost slot read, so there is no projection operator_eval to charge).
		if c.idx >= c.em.end {
			c.done = true
			c.em.colCharge.releaseAll() // exhausted: the lanes' charge is returned (memory.md §6.5)
			return nil, false, nil
		}
		j := c.idx
		c.idx++
		if err := c.meter.Step(); err != nil { // enforce the cost ceiling / cancellation per produced row
			return nil, false, err
		}
		c.meter.Charge(costs.RowProduced)
		// The row path evaluates each bare-column projection here, whose evaluator entry guards the
		// ceiling after the row's charge; this emission must stop at the same row (cost.md §6.1). A
		// no-op with no ceiling.
		if err := c.meter.Guard(); err != nil {
			return nil, false, err
		}
		projected := make([]Value, len(c.em.projCols))
		for k, cc := range c.em.projCols {
			projected[k] = c.em.cols[cc][j]
		}
		return projected, true, nil
	default: // emitProject — project the buffer row on emission (charging row_produced + projection)
		if c.idx >= c.em.end {
			c.done = true
			return nil, false, nil
		}
		ri := int(c.idx)
		row := c.em.src[ri]
		c.idx++
		if err := c.meter.Step(); err != nil { // enforce the cost ceiling / cancellation per produced row
			return nil, false, err
		}
		c.meter.Charge(costs.RowProduced)
		env := &evalEnv{exec: c.eng, params: c.params, outer: nil, rng: c.rng, ctes: cteCtx{}, hostBatch: c.batch, hostScratch: &c.scratch}
		if c.batch != nil {
			c.batch.setRow(ri, c.em.src, int(c.em.end), env, c.meter)
		}
		projected := make([]Value, len(c.plan.projections))
		for i, p := range c.plan.projections {
			v, perr := p.eval(row, env, c.meter)
			if perr != nil {
				return nil, false, perr
			}
			projected[i] = v
		}
		return projected, true, nil
	}
}

func (c *bufferedScanCursor) costAccrued() int64 { return c.meter.Accrued }

// close marks the cursor done; the pinned snapshot is owned by eng and reclaimed by the GC, and the
// watermark deregister (if any) lives on the Rows (streaming.md §5). A `Sorted` emitter additionally
// releases any undrained spill run files (Go has no destructor — streaming.md §5). Idempotent.
func (c *bufferedScanCursor) close() {
	c.done = true
	c.plan.closeExistenceJoins()
	c.em.typed.release(c.meter)
	c.em.typed = nil
	if c.em.pipeline != nil {
		c.em.pipeline.child.close()
		c.em.pipeline = nil
	}
	if c.ran && c.em.mode == emitSorted && c.em.sorted != nil {
		c.em.sorted.close()
	}
	if c.ran && c.em.mode == emitColumnar {
		c.em.colCharge.releaseAll()
	}
}

// tryDeferredQuery tries to serve stmt as a lazy DEFERRED query (spec/design/streaming.md §4/§7) — the
// Query path for a top-level set operation (UNION/INTERSECT/EXCEPT) or pure-query WITH. These are
// blocking shapes whose output is already projected AND charged (no per-row top-level projection to
// defer), so the only streaming win is lazy-yield (streaming.md §7): the cursor defers the whole
// runSetOp / runWith to its FIRST pull — so a 54P01 cost abort, a 54P02 lifetime abort, a canceled
// context, or an arithmetic trap surfaces during iteration, not at Query (§6) — then yields the
// buffered result one row at a time over a frozen snapshot (§5). Returns (nil,false,nil) for any
// non-set-op/WITH statement, or a write-classified one (a data-modifying WITH, a nextval/setval call —
// stmtIsWrite), which falls back to the materialized dispatch path. Under full drain the rows + total
// cost are byte-identical to the materialized drive (it drives the SAME runSetOp / runWith, §6), so the
// corpus — which drives the total queryValues seam — stays green by construction; per-core unit tests
// pin the lazy drive == the materialized drive.
func (db *engine) tryDeferredQuery(stmt statement, params []Value, sc *stmtCache) (*Rows, bool, error) {
	// A write-classified statement (a data-modifying WITH, a sequence mutator) must take the write gate
	// and never streams (streaming.md §7 / sequences.md §4).
	if db.queryIsWrite(stmt, sc) {
		return nil, false, nil
	}
	var q deferredQuery
	switch {
	case stmt.SetOp != nil:
		q = deferredQuery{setop: stmt.SetOp}
	case stmt.With != nil:
		q = deferredQuery{with: stmt.With}
	default:
		return nil, false, nil
	}
	// Resolve the output column metadata up front (the Rows cursor exposes it before the first pull).
	// Planning is unmetered + deterministic, so the names/types read here are IDENTICAL to what the
	// deferred run produces (the run reuses runSetOp/runWith verbatim, so there is no rows/cost drift).
	// A planning error (42P01/42804/…) surfaces at Query, matching the eager path.
	c := &deferredCursor{query: q, params: params}
	var names, types []string
	if q.with != nil && sc != nil && len(params) == 0 && db.core != nil {
		if hit := sc.with.Load(); hit != nil && hit.core == db.core && db.estimatorInputsMatch(hit.inputs) {
			c.cached = hit
			names, types = hit.body.columnNames(), typeNames(hit.body.columnTypes())
		} else if db.readSnap() == db.committed {
			c.fill = sc
			c.core = db.core
		}
	}
	if c.cached == nil {
		var err error
		names, types, err = db.deferredColumnMeta(stmt)
		if err != nil {
			return nil, false, err
		}
	}
	c.eng = db.snapshotEngine()
	if db.session.capturePlan {
		c.eng.explainActual = newActualCostProfile()
	}
	return &Rows{paths: c.eng.paths, profile: c.eng.explainActual, columnNames: names, columnTypes: types, cursor: c}, true, nil
}

// deferredColumnMeta resolves the output column names + type names of a top-level set operation /
// pure-query WITH by planning only (no execution) — fills a deferredCursor's Rows metadata before its
// first pull (tryDeferredQuery). Mirrors the planning prefix of runSetOp / runWith exactly so the
// metadata matches the deferred run's. Bound params are not needed: column names/types never depend on
// bound values.
func (db *engine) deferredColumnMeta(stmt statement) ([]string, []string, error) {
	ptypes := &paramTypes{metadataOnly: true}
	var plan queryPlan
	var err error
	switch {
	case stmt.SetOp != nil:
		plan, err = db.planQuery(queryExpr{SetOp: stmt.SetOp}, nil, nil, ptypes)
	case stmt.With != nil:
		// The planning prefix of runWith (cte.md): plan the CTE bindings, then the body with them
		// visible. The body's columns are the WITH's output columns.
		var bindings []*cteBinding
		bindings, err = db.planCteBindings(stmt.With.Ctes, stmt.With.Recursive, nil, nil, ptypes, ctePrimary{body: &stmt.With.Body})
		if err == nil {
			bodyQ := stmt.With.Body.AsQuery() // pure-query WITH (DML excluded by stmtIsWrite)
			plan, err = db.planQuery(*bodyQ, nil, bindings, ptypes)
		}
	default:
		return nil, nil, nil // unreachable: tryDeferredQuery only calls this for SetOp / With
	}
	if err != nil {
		return nil, nil, err
	}
	return plan.columnNames(), typeNames(plan.columnTypes()), nil
}

// deferredQuery is the deferred query payload for a top-level set operation / pure-query WITH (exactly
// one field is set). Run via the eager runSetOp / runWith verbatim so the rows + cost match Execute
// exactly (streaming.md §6).
type deferredQuery struct {
	setop *setOp
	with  *withQuery
}

// deferredCursor is the lazy DEFERRED pull pipeline behind a Query Rows cursor for a top-level set
// operation / pure-query WITH (spec/design/streaming.md §7). It owns a frozen snapshot engine (§5), the
// query AST, and the bound params; on its FIRST nextRow it runs the whole runSetOp / runWith to
// completion (so a cost abort / cancellation / trap surfaces during iteration, not at Query — §6),
// records the accrued cost, and yields the materialized result ONE row at a time. The input is still
// buffered (a set op dedups / a WITH materializes — it must), so the win here is only lazy-yield: the
// work is deferred to the first pull and the result rows are handed out incrementally rather than
// wrapped in an eager outcome. Under full drain the rows + total cost are byte-identical to the eager
// path (it drives the SAME runSetOp / runWith, §6).
type deferredCursor struct {
	plan   []PlanNode
	cached *cachedWith
	fill   *stmtCache
	core   *sharedCore
	eng    *engine
	query  deferredQuery
	params []Value
	ran    bool      // has the query run? (it runs on the first nextRow)
	rows   [][]Value // the materialized result, valid once ran
	idx    int
	cost   int64 // 0 until the first pull runs the query, then selectResult.cost (final)
	done   bool  // exhausted or closed — then nextRow is a no-op
}

func (c *deferredCursor) nextRow() ([]Value, bool, error) {
	if c.done {
		return nil, false, nil
	}
	// Run the whole set op / WITH on the FIRST pull (streaming.md §7), reusing the eager runSetOp /
	// runWith verbatim so the rows + cost match Execute exactly. A mid-run cost abort / cancellation /
	// arithmetic trap surfaces HERE (during iteration), not at Query (streaming.md §6).
	if !c.ran {
		var r selectResult
		var err error
		var capture *[]PlanNode
		if c.eng.session.capturePlan {
			capture = &c.plan
		}
		if c.query.setop != nil {
			r, err = c.eng.runQueryExpr(queryExpr{SetOp: c.query.setop}, c.params, capture)
		} else {
			if c.cached != nil {
				if capture != nil {
					*capture = c.eng.capturePlan(queryPlan{with: &c.cached.withPlan})
				}
				r, err = c.eng.execWithPlan(&c.cached.withPlan, nil, nil, cteCtx{})
			} else {
				r, err = c.eng.runWithDeferred(c.query.with, c.params, c.fill, c.core, capture)
			}
		}
		if err != nil {
			return nil, false, err
		}
		c.rows = r.rows
		c.cost = r.cost
		c.ran = true
	}
	if c.idx >= len(c.rows) {
		c.done = true
		return nil, false, nil
	}
	row := c.rows[c.idx]
	c.idx++
	// The row leaves engine ownership: release its query-memory charge (memory.md §5.3).
	c.eng.session.queryAccount().releaseRow(row)
	return row, true, nil
}

func (c *deferredCursor) costAccrued() int64 { return c.cost }

// close marks the cursor done + drops any unread rows; the frozen snapshot is owned by eng
// (GC-reclaimed) and the watermark deregister lives on the Rows (streaming.md §5). Idempotent.
func (c *deferredCursor) close() {
	c.done = true
	c.rows = nil
}

// Both streaming walks consume an index key in place. Give the
// consumer its own row since a DISTINCT run may retain the last one.
func streamIndexRow(entry, pk []byte, parts []integerKeyPart, touched []bool, lookup *indexTableLookup, m *costMeter) (storedRow, error) {
	if parts != nil {
		row := decodeCoveredRow(entry, parts, touched, make(storedRow, len(touched)))
		if row == nil {
			return nil, newError(DataCorrupted, "invalid covering index entry")
		}
		m.Charge(costs.IndexCover)
		return row, nil
	}
	node, slot, charge, err := lookup.hit(pk)
	if err != nil {
		return nil, err
	}
	row, err := node.maskedRowAt(slot, touched)
	if err != nil {
		return nil, err
	}
	m.Charge(charge)
	return row, nil
}

func (db *engine) execStreamingScan(plan *selectPlan, env *evalEnv, meter *costMeter, params []Value, dest *typedRelation) (selectResult, error) {
	profileStart := meter.Accrued
	var filterWork, distinctWork, outputWork int64
	snap := db.relationSnap(plan.rels[0].db, plan.rels[0].tableName)
	store := snap.store(plan.rels[0].tableName)
	var offset int64
	if plan.offset != nil {
		offset = *plan.offset
	}
	out := make([][]Value, 0)
	full := func() bool {
		if plan.limit == nil {
			return false
		}
		if dest != nil {
			return int64(dest.n) >= *plan.limit
		}
		return int64(len(out)) >= *plan.limit
	}
	// DISTINCT (cost.md §3): when the scan already yields ORDER BY order, dedup runs streaming —
	// project EVERY scanned filtered row (the dedup key), drop a value already in `seen` keeping the
	// first (scan-order) occurrence, then the LIMIT/OFFSET window the DISTINCT rows. The sort is
	// elided; the projection is charged per scanned filtered row (the §3 asymmetry).
	var seen *stateMap
	if plan.distinct {
		seen = newStateMapCharged(db, meter.stateCharge())
		defer seen.close()
	}
	// DISTINCT ON over a scan that already yields its sort order (planner.md §4): the last kept key.
	var onRun distinctOnRun
	var passed, scanned, duplicates int64
	// A host call in the WHERE or projection reads each table interval ahead into a window and replays
	// it row by row (extensibility.md §4.2.1 "In-hand and pulled sites"); the filter's and the
	// projection's prefetches each run on their own env.
	ra := newReadAhead(plan.filter, plan.projections, db.session.env.hosts)
	filterEnv, projectEnv := env, env
	if ra != nil {
		fe, pe := *env, *env
		fe.hostBatch, pe.hostBatch = ra.filter, ra.project
		filterEnv, projectEnv = &fe, &pe
	}
	// The covering GIN path supplies a single scratch row containing only
	// the proven result key. Projection and result admission stay shared.
	var ginKey storedRow
	var gin *ginReader
	var ginMaterialized int64
	// visitRow runs one scanned row through the pipeline; at is its read-ahead window index, or -1.
	visitRow := func(row storedRow, guarded bool, at int) (bool, error) {
		if !guarded {
			if err := meter.Step(); err != nil { // enforce the cost ceiling per scanned row (CLAUDE.md §13)
				return false, err
			}
		}
		scanned++
		meter.Charge(costs.StorageRowRead)
		// Materialize the touched columns if the lazy load left them unfetched
		// (large-values.md §14) — a fresh copy only when needed (resolveColumns).
		if ginKey == nil && gin == nil {
			var err error
			row, err = store.resolveColumns(row, plan.relMasks[0])
			if err != nil {
				return false, err
			}
		}
		if ginKey == nil && plan.filter != nil {
			if at >= 0 {
				ra.setRow(ra.filter, at, env, meter)
			}
			before := meter.Accrued
			var v bool
			var err error
			if gin != nil {
				v, err = gin.filter.keep(gin.n, gin.slot, gin.scratch, filterEnv, meter)
			} else {
				v, err = plan.filter.evalFilter(row, filterEnv, meter)
			}
			filterWork += meter.Accrued - before
			if err != nil {
				return false, err
			}
			if !v {
				return true, nil
			}
		}
		// DISTINCT ON over a scan that already yields its sort order (planner.md §4): a row whose key
		// equals the previous kept row's is dropped unprojected, as dedupSortedRuns drops it after the
		// sort (grammar.md §11.1).
		if plan.distinctOn > 0 && !onRun.newRun(row, plan.order[:plan.distinctOn]) {
			duplicates++
			return true, nil
		}
		if plan.distinct {
			// Project per scanned filtered row (the dedup key) and drop duplicates by first
			// occurrence; the OFFSET/LIMIT then window the DISTINCT rows.
			before := meter.Accrued
			if at >= 0 {
				ra.setRow(ra.project, at, env, meter)
			}
			projected := make([]Value, len(plan.projections))
			for i, p := range plan.projections {
				v, err := p.eval(row, projectEnv, meter)
				if err != nil {
					return false, err
				}
				projected[i] = v
			}
			if err := chargeHashKeys(meter, projected); err != nil {
				distinctWork += meter.Accrued - before
				return false, err
			}
			distinctWork += meter.Accrued - before
			inserted, err := seen.insert(projected)
			if err = meter.costFirst(err); err != nil {
				return false, err
			}
			if !inserted {
				duplicates++
				return true, nil
			}
			passed++
			if passed <= offset {
				return true, nil
			}
			meter.Charge(costs.RowProduced)
			outputWork += costs.RowProduced
			if err := meter.admitRow(projected); err != nil { // the buffered result collector (memory.md §5.1)
				return false, err
			}
			if dest != nil {
				dest.appendRow(projected)
			} else {
				out = append(out, projected)
			}
		} else {
			passed++
			if passed <= offset {
				return true, nil
			}
			before := meter.Accrued
			meter.Charge(costs.RowProduced)
			if at >= 0 {
				ra.setRow(ra.project, at, env, meter)
			}
			projected := make([]Value, len(plan.projections))
			if gin != nil {
				if err := gin.project(plan.projections, projected, projectEnv, meter); err != nil {
					return false, err
				}
			} else {
				for i, p := range plan.projections {
					v, err := p.eval(row, projectEnv, meter)
					if err != nil {
						return false, err
					}
					projected[i] = v
				}
			}
			outputWork += meter.Accrued - before
			if err := meter.admitRow(projected); err != nil { // the buffered result collector (memory.md §5.1)
				return false, err
			}
			if dest != nil {
				dest.appendRow(projected)
			} else {
				out = append(out, projected)
			}
		}
		// Stop once a LIMIT window is filled; with no LIMIT, never stop early (emit every
		// survivor after OFFSET, in primary-key scan order).
		return !full(), nil
	}

	canPull := plan.limit == nil || *plan.limit > 0
	scanTableInterval := func(b keyBound, reverse bool, charge bool) (bool, error) {
		if charge {
			overlap, slabs, err := store.OverlapScanUnits(b, plan.relMasks[0])
			if err != nil {
				return false, err
			}
			meter.Charge(costs.PageRead*int64(overlap) + costs.ValueDecompress*int64(slabs) + costs.IndexFetch*int64(store.pointFetches(b)))
		}
		if !canPull {
			return false, nil
		}
		if ra != nil {
			// Read the interval ahead: the pull charges nothing, and a storage error is deferred to
			// the row at which the per-row pull would have met it (§4.2.1).
			ra.restart()
			scan := store.storeScan(b, reverse)
			pull := func() (storedRow, bool, error) {
				_, row, ok, err := scan.next()
				return row, ok, err
			}
			for {
				var remaining int64
				if plan.limit != nil {
					remaining = satAddInt64(offset, *plan.limit) - passed
				}
				window := readAheadCap(meter, costs.StorageRowRead, remaining, plan.limit != nil)
				i, ok, err := ra.next(window, pull)
				if err != nil {
					return false, err
				}
				if !ok {
					return true, nil
				}
				more, err := visitRow(ra.rows[i], false, i)
				if err != nil || !more {
					return false, err
				}
			}
		}
		// Use the same pull position as a direct cursor. Each interval
		// has its own bitmap, while OFFSET counts across intervals.
		// A whole-key
		// point has at most one row, so use visitRow without building a
		// batch for each seek (particularly in correlated subqueries).
		if !b.isPoint() {
			if typed, selection := bindStreamingScan(plan, store, env, offset); typed != nil || selection != nil {
				scan := store.storeScan(b, reverse)
				if db.explainActual != nil || db.paths != nil {
					prof := &pipelineCosts{}
					if typed != nil {
						typed.profile = prof
					} else {
						selection.profile = prof
					}
					defer func() {
						filterWork += prof.filterCost
						outputWork += prof.outputCost
						scanned += prof.scanned
						if db.paths != nil && prof.batched > 0 {
							if typed != nil {
								db.paths.add("project/typed", prof.batched, 0, -1)
							} else {
								db.paths.add("filter/column", prof.batched, 0, -1)
							}
						}
					}()
				}
				var input storedRow
				for {
					if typed != nil {
						if at, handled, err := typed.next(scan.cur, &passed, meter); handled {
							if err != nil || at < 0 {
								return err == nil, err
							}
							if dest != nil {
								cols, i := dest.appendSlot()
								for j, o := range typed.output {
									cols[j].transfer(i, &typed.batch.columns[o.expr.slot], at, &dest.text)
								}
								if err := dest.admitLast(meter); err != nil {
									return false, err
								}
							} else {
								projected := typed.row(at, nil)
								if err := meter.admitRow(projected); err != nil {
									return false, err
								}
								out = append(out, projected)
							}
							if full() {
								return false, nil
							}
							continue
						}
					} else if err := selection.skip(scan.cur, &passed, offset, meter); err != nil {
						return false, err
					}
					_, row, ok, err := scan.cur.nextInto(&input)
					if err != nil || !ok {
						return err == nil, err
					}
					more, err := visitRow(row, false, -1)
					if err != nil || !more {
						return false, err
					}
				}
			}
		}
		keepGoing := true
		visit := func(_ []byte, row storedRow) (bool, error) {
			var err error
			keepGoing, err = visitRow(row, false, -1)
			return keepGoing, err
		}
		var err error
		if reverse {
			err = store.ScanRangeRev(b, visit)
		} else {
			err = store.ScanRange(b, visit)
		}
		return keepGoing, err
	}

	// A backward secondary-index walk (indexes.md §11.1) over a compatible index bound.
	var cover []integerKeyPart
	var lookup indexTableLookup
	reverseIndex := plan.phys.indexOrder != nil && plan.phys.indexOrder.reverse
	scanIndexInterval := func(nameKey string, b keyBound, prefixLen int, suffix []keySlot, charge bool) (bool, error) {
		istore := snap.indexStore(nameKey)
		if charge {
			overlap, slabs, err := istore.OverlapScanUnits(b, nil)
			if err != nil {
				return false, err
			}
			meter.Charge(costs.PageRead*int64(overlap) + costs.ValueDecompress*int64(slabs))
		}
		if !canPull {
			return false, nil
		}
		keepGoing := true
		visit := func(ekey []byte, _ storedRow) (bool, error) {
			if err := meter.Step(); err != nil {
				return false, err
			}
			var rowKey []byte
			if cover == nil {
				rowKey = indexEntryRowKey(ekey, prefixLen, suffix)
			}
			row, err := streamIndexRow(ekey, rowKey, cover, plan.relMasks[0], &lookup, meter)
			if err != nil {
				return false, err
			}
			keepGoing, err = visitRow(row, true, -1)
			return keepGoing, err
		}
		var err error
		if reverseIndex {
			// A tie group is the entry key minus its slot-skipped row-key suffix.
			err = walkIndexReverseGrouped(istore, b, func(ekey []byte) int {
				return len(ekey) - len(indexEntryRowKey(ekey, prefixLen, suffix))
			}, visit)
		} else {
			err = istore.ScanRange(b, visit)
		}
		return keepGoing, err
	}

	sb := plan.phys.relBounds[0]
	switch {
	case sb == nil || sb.pk != nil:
		b, empty := unboundedBound(), false
		if sb != nil {
			b, empty = db.buildKeyBound(sb.pk, params, env.outer, nil)
		}
		if !empty {
			if _, err := scanTableInterval(b, plan.phys.pkReverse, true); err != nil {
				return selectResult{}, err
			}
		}
	case sb.pkSet != nil:
		if canPull {
			intervals := sb.pkSet.intervals(params, env.outer, nil)
			for step := 0; step < len(intervals); step++ {
				i := step
				if plan.phys.pkReverse {
					i = len(intervals) - 1 - step
				}
				more, err := scanTableInterval(intervals[i], plan.phys.pkReverse, true)
				if err != nil {
					return selectResult{}, err
				}
				if !more {
					break
				}
			}
		}
	case sb.index != nil:
		b, prefixLen, empty := db.buildIndexBound(sb.index, params, env.outer, nil)
		def, _ := snap.table(plan.rels[0].tableName)
		cover = integerCover(def, sb.index.nameKey, plan.relMasks[0])
		if !empty {
			if cover == nil {
				lookup = store.indexLookup(plan.relMasks[0])
			}
			if _, err := scanIndexInterval(sb.index.nameKey, b, prefixLen, sb.index.suffix, true); err != nil {
				return selectResult{}, err
			}
		}
	case sb.indexSet != nil:
		if canPull {
			lookup = store.indexLookup(plan.relMasks[0])
			ks := sb.indexSet
			probes := ks.probes(params, env.outer, nil)
			// A backward walk takes the probes (emitted in physical byte order) high to low.
			if reverseIndex {
				slices.Reverse(probes)
			}
			for _, pr := range probes {
				more, err := scanIndexInterval(ks.nameKey, pr.bound, pr.prefixLen, pr.suffix, true)
				if err != nil {
					return selectResult{}, err
				}
				if !more {
					break
				}
			}
		}
	case sb.gin != nil || sb.gist != nil:
		var entries []entry
		var keys [][]byte
		var pages, slabs int
		var err error
		var pk int
		var pkType scalarType
		var slots *ginSlots
		if sb.gin != nil {
			var query *rExpr
			if plan.filter != nil {
				query = ginBoundQuery(plan.filter, sb.gin)
			}
			var fullScan bool
			keys, pages, fullScan, err = snap.ginPostings(plan.rels[0].tableName, sb.gin, query, nil, env, meter)
			if fullScan {
				entries, pages, slabs, err = store.ScanWithUnits(plan.relMasks[0])
			} else if len(keys) > 0 {
				if t, ok := snap.table(plan.rels[0].tableName); ok && ginIntegerCover(plan, t, sb.gin, query, params) {
					pk = t.PK[0]
					pkType = t.Columns[pk].Type.Scalar
					ginKey = make(storedRow, len(t.Columns))
				} else {
					slots = store.ginSlots(plan.relMasks[0], plan.phys.pkReverse)
					if !plan.distinct && plan.distinctOn == 0 && plan.filter != nil {
						gin = newGinReader(plan, store.colTypes, filterEnv)
					}
				}
			}
		} else {
			queries := gistQueryOperands(plan.filter, sb.gist)
			entries, pages, slabs, _, err = db.gistBoundRows(plan.rels[0].db, plan.rels[0].tableName, sb.gist, queries, nil, env, meter, plan.relMasks[0], true)
		}
		if err != nil {
			return selectResult{}, err
		}
		// GIN returns its key slice directly. GiST and full scans use entries.
		meter.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
		if canPull {
			count := len(keys) + len(entries)
			for step := 0; step < count; step++ {
				if err := meter.Step(); err != nil {
					return selectResult{}, err
				}
				i := step
				if plan.phys.pkReverse {
					i = count - 1 - step
				}
				var e entry
				if keys != nil {
					e.Key = keys[i]
				} else {
					e = entries[i]
				}
				row := e.Row
				if ginKey != nil {
					if len(e.Key) != pkType.WidthBytes() {
						return selectResult{}, ginRunCorrupt()
					}
					ginKey[pk] = IntValue(decodeInt(pkType, e.Key))
					row = ginKey
				} else if slots != nil {
					leaf, slot, n, sl, err := slots.locate(e.Key)
					if err != nil {
						return selectResult{}, err
					}
					if gin != nil {
						gin.n, gin.slot = leaf, slot
					} else {
						row, err = leaf.rowAt(slot)
						if err != nil {
							return selectResult{}, err
						}
					}
					meter.Charge(costs.PageRead*int64(n) + costs.ValueDecompress*int64(sl) + costs.IndexFetch)
				} else if row == nil {
					var ok bool
					var n, sl int
					row, ok, n, sl, err = store.GetWithUnits(e.Key, plan.relMasks[0])
					if err != nil {
						return selectResult{}, err
					}
					if !ok {
						return selectResult{}, newError(DataCorrupted, "an opclass entry references a stored row")
					}
					meter.Charge(costs.PageRead*int64(n) + costs.ValueDecompress*int64(sl) + costs.IndexFetch)
				}
				more, err := visitRow(row, true, -1)
				if db.paths != nil && gin != nil && gin.materialized() {
					ginMaterialized++
				}
				if err != nil {
					return selectResult{}, err
				}
				if !more {
					break
				}
			}
		}
	}
	if db.paths != nil {
		if ginKey != nil {
			db.paths.add("scan/covering", scanned, 0, -1)
		} else if cover != nil {
			db.paths.add("scan/covering", scanned, scanned, -1)
		} else if gin != nil {
			db.paths.add("scan/index", scanned, ginMaterialized, -1)
		} else if sb != nil && (sb.index != nil || sb.indexSet != nil || sb.gin != nil) {
			db.paths.add("scan/index", scanned, scanned, -1)
		} else {
			db.paths.add("scan/stream", scanned, -1, -1)
		}
	}
	db.explainActual.selection(scanned, passed+duplicates)
	if plan.distinct || plan.distinctOn > 0 {
		db.explainActual.output("Distinct", passed)
	}
	totalWork := meter.Accrued - profileStart
	scanWork := totalWork - filterWork - distinctWork - outputWork
	scanNode := "Scan " + plan.rels[0].tableName
	if selectActualRootNode(plan) != scanNode {
		db.explainActual.record(scanNode, scanWork)
	}
	throughFilter := scanWork + filterWork
	if plan.filter != nil && selectActualRootNode(plan) != "Filter" {
		db.explainActual.recordParent("Filter", throughFilter)
	}
	if (plan.distinct || plan.distinctOn > 0) && selectActualRootNode(plan) != "Distinct" {
		db.explainActual.recordParent("Distinct", throughFilter+distinctWork)
	}
	return selectResult{columnNames: plan.columnNames, columnTypes: plan.columnTypes, rows: out, cost: meter.Accrued}, nil
}

// execWindowTopN serves a windowed top-N (spec/design/window.md §5.2, cost.md §3): a plain window
// query whose LIMIT is answerable from the first OFFSET+LIMIT primary-key-scan rows (the gate is
// windowTopNEligible). It streams the PK scan, applies WHERE, and collects survivors until it has
// OFFSET+LIMIT of them — then runs the ordinary window stage over that PREFIX and emits the
// OFFSET..OFFSET+LIMIT slice. Because every window value at scan position k depends only on rows at
// positions <= k (windowSpecPrefixSafe), and the outer ORDER BY is the PK scan order (pkOrdered) so
// no sort reorders rows, the rows are byte-identical to the eager whole-table path; only the accrued
// cost is lower (fewer rows scanned, filtered, and folded) — the deliberate short-circuit, mirroring
// execStreamingScan's LIMIT stop. page_read is the full block up front (only per-row work
// short-circuits, like the streaming scan).
func (db *engine) execWindowTopN(plan *selectPlan, env *evalEnv, meter *costMeter, params []Value) (emitter, error) {
	profileStart := meter.Accrued
	var filterWork, scanned int64
	store := db.lkpStoreScoped(plan.rels[0].db, plan.rels[0].tableName)

	// The scan bound (the PK pushdown, if any) + its page_read block, exactly as execStreamingScan.
	b := unboundedBound()
	empty := false
	overlap, slabs, fetches := 0, 0, 0
	if plan.phys.relBounds[0] != nil && plan.phys.relBounds[0].pk != nil {
		b, empty = db.buildKeyBound(plan.phys.relBounds[0].pk, params, env.outer, nil)
	}
	if !empty {
		var err error
		if overlap, slabs, err = store.OverlapScanUnits(b, plan.relMasks[0]); err != nil {
			return emitter{}, err
		}
		fetches = store.pointFetches(b)
	}
	meter.Charge(costs.PageRead*int64(overlap) + costs.ValueDecompress*int64(slabs) + costs.IndexFetch*int64(fetches))

	limit := *plan.limit // non-nil (windowTopNEligible)
	var offset int64
	if plan.offset != nil {
		offset = *plan.offset
	}
	capN := offset + limit
	if capN < offset { // int64 overflow (offset+limit both enormous) ⇒ no effective cap, scan all
		capN = int64(1) << 62
	}

	// Collect the first `cap` surviving rows in PK scan order (respecting pkReverse), charging
	// storage_row_read per scanned row and the WHERE operator_evals — the streaming-scan feed, minus
	// the projection (the window stage runs before projection). Stop the instant `cap` survivors are in
	// hand: a genuine early-out, so the window fold sees only the prefix it needs.
	memMask := plan.memoryMask(meter)
	var rows []storedRow
	if !empty && limit > 0 {
		visit := func(_ []byte, row storedRow) (bool, error) {
			if err := meter.Step(); err != nil { // enforce the cost ceiling per scanned row (CLAUDE.md §13)
				return false, err
			}
			scanned++
			meter.Charge(costs.StorageRowRead)
			row, err := store.resolveColumns(row, plan.relMasks[0])
			if err != nil {
				return false, err
			}
			if plan.filter != nil {
				before := meter.Accrued
				v, err := plan.filter.evalFilter(row, env, meter)
				filterWork += meter.Accrued - before
				if err != nil {
					return false, err
				}
				if !v {
					return true, nil
				}
			}
			if err := meter.admitRowMasked(row, memMask); err != nil { // a row buffer (memory.md §5.1)
				return false, err
			}
			rows = append(rows, row)
			return int64(len(rows)) < capN, nil // stop once the OFFSET+LIMIT window is filled
		}
		var err error
		if plan.phys.pkReverse {
			err = store.ScanRangeRev(b, visit)
		} else {
			err = store.ScanRange(b, visit)
		}
		if err != nil {
			return emitter{}, err
		}
	}

	// The window stage over the collected prefix — identical to the eager path (§5.2), just fewer rows.
	beforeWindow := meter.Accrued
	if err := applyWindowStage(rows, plan.windowSpecs, plan.windowKeys, env, meter); err != nil {
		return emitter{}, err
	}
	db.explainActual.selection(scanned, int64(len(rows)))
	scanAndFilter := beforeWindow - profileStart
	scanWork := scanAndFilter - filterWork
	scanNode := selectActualRelNode(plan.rels[0])
	if selectActualRootNode(plan) != scanNode {
		db.explainActual.record(scanNode, scanWork)
	}
	if plan.filter != nil && selectActualRootNode(plan) != "Filter" {
		db.explainActual.recordParent("Filter", scanAndFilter)
	}
	if selectActualRootNode(plan) != "Window" {
		db.explainActual.recordParent("Window", meter.Accrued-profileStart)
	}

	// The prefix is already in outer ORDER BY order (pkOrdered), so the sort is elided. Slice the
	// OFFSET..OFFSET+LIMIT window and project on emission — only an emitted row charges row_produced +
	// projection cost (the eager non-DISTINCT window path's emitProject, streaming.md §4).
	n := int64(len(rows))
	start := offset
	if start > n {
		start = n
	}
	end := n
	if limit < n-start {
		end = start + limit
	}
	return emitter{src: rows, start: start, end: end, mode: emitProject}, nil
}

// execIndexOrderScan is the streaming secondary-index-order scan (cost.md §3 "secondary-index
// order"): an ORDER BY the PK scan does NOT satisfy but a B-tree index does, with a LIMIT (the gate
// — plan.indexOrder non-nil). It walks the index store forward in key order (or backward by tie
// group for a reverse order — walkIndexReverseGrouped, indexes.md §11.1), decodes covered rows
// or looks them up by their fixed-width PK suffix, applies
// the residual filter, and STOPS once the LIMIT/OFFSET window is filled — a top-N that elides the
// blocking sort (and, for a collated index, the collate units). The index-tree page_read is charged
// up front as the full block (like the streaming PK scan — only the per-row work short-circuits);
// each scanned entry then charges its covered decode or point lookup plus one
// storage_row_read, plus row_produced and projection operator_evals per produced row.
func (db *engine) execIndexOrderScan(plan *selectPlan, io *indexOrderPlan, env *evalEnv, meter *costMeter) (selectResult, error) {
	profileStart := meter.Accrued
	var filterWork, outputWork, scanned, duplicates, passed int64
	snap := db.relationSnap(plan.rels[0].db, plan.rels[0].tableName)
	store := snap.store(plan.rels[0].tableName)
	istore := snap.indexStore(io.nameKey)
	def, _ := snap.table(plan.rels[0].tableName)
	cover := integerCover(def, io.nameKey, plan.relMasks[0])
	// Up-front index-tree page_read (the full block; the index store has no payload, so no slabs).
	meter.Charge(costs.PageRead * int64(istore.NodeCount()))

	var offset int64
	if plan.offset != nil {
		offset = *plan.offset
	}
	out := make([][]Value, 0)
	if plan.limit == nil || *plan.limit > 0 {
		var lookup indexTableLookup
		if cover == nil {
			lookup = store.indexLookup(plan.relMasks[0])
		}
		var onRun distinctOnRun
		visit := func(ekey []byte, _ storedRow) (bool, error) {
			if err := meter.Step(); err != nil { // enforce the cost ceiling per scanned entry (CLAUDE.md §13)
				return false, err
			}
			// Peel the fixed-width PK suffix off the END of the index entry key (indexes.md §3):
			// the entry key is `<index columns> ‖ storage_key`, and storage_key is exactly
			// io.pkWidth bytes — so the suffix is the row's storage key with no prefix parse.
			var rowKey []byte // a short entry names no row
			if len(ekey) >= io.pkWidth {
				rowKey = ekey[len(ekey)-io.pkWidth:]
			}
			row, err := streamIndexRow(ekey, rowKey, cover, plan.relMasks[0], &lookup, meter)
			if err != nil {
				return false, err
			}
			meter.Charge(costs.StorageRowRead)
			scanned++
			row, err = store.resolveColumns(row, plan.relMasks[0])
			if err != nil {
				return false, err
			}
			if plan.filter != nil {
				before := meter.Accrued
				v, err := plan.filter.evalFilter(row, env, meter)
				filterWork += meter.Accrued - before
				if err != nil {
					return false, err
				}
				if !v {
					return true, nil
				}
			}
			if plan.distinctOn > 0 && !onRun.newRun(row, plan.order[:plan.distinctOn]) {
				duplicates++
				return true, nil
			}
			passed++
			if passed <= offset {
				return true, nil
			}
			before := meter.Accrued
			meter.Charge(costs.RowProduced)
			projected := make([]Value, len(plan.projections))
			for i, p := range plan.projections {
				v, err := p.eval(row, env, meter)
				if err != nil {
					return false, err
				}
				projected[i] = v
			}
			outputWork += meter.Accrued - before
			if err := meter.admitRow(projected); err != nil { // the buffered result collector (memory.md §5.1)
				return false, err
			}
			out = append(out, projected)
			// Stop once a LIMIT window is filled (a top-N over the index order).
			if plan.limit != nil {
				return int64(len(out)) < *plan.limit, nil
			}
			return true, nil
		}
		var err error
		if io.reverse {
			// A backward walk (indexes.md §11.1): a tie group is the entry key minus its fixed-width
			// PK suffix.
			pkWidth := io.pkWidth
			err = walkIndexReverseGrouped(istore, unboundedBound(), func(ekey []byte) int {
				if len(ekey) < pkWidth {
					return 0
				}
				return len(ekey) - pkWidth
			}, visit)
		} else {
			err = istore.ScanRange(unboundedBound(), visit)
		}
		if err != nil {
			return selectResult{}, err
		}
	}
	if cover != nil {
		db.paths.add("scan/covering", scanned, scanned, -1)
	} else {
		db.paths.add("scan/index", scanned, scanned, -1)
	}
	db.explainActual.selection(scanned, passed+duplicates)
	if plan.distinctOn > 0 {
		db.explainActual.output("Distinct", passed)
	}
	totalWork := meter.Accrued - profileStart
	scanWork := totalWork - filterWork - outputWork
	scanNode := selectActualRelNode(plan.rels[0])
	if selectActualRootNode(plan) != scanNode {
		db.explainActual.record(scanNode, scanWork)
	}
	if plan.filter != nil && selectActualRootNode(plan) != "Filter" {
		db.explainActual.recordParent("Filter", scanWork+filterWork)
	}
	if plan.distinctOn > 0 {
		db.explainActual.recordParent("Distinct", scanWork+filterWork)
	}
	return selectResult{columnNames: plan.columnNames, columnTypes: plan.columnTypes, rows: out, cost: meter.Accrued}, nil
}

// execStreamingSort is the streaming external sort for a single-table ORDER BY (spec/design/spill.md
// §4/§5, streaming.md §4/§7). It streams scan→filter→sorter, so the input is never materialized in the
// executor heap; the sorter spills sorted runs to disk under workMem (file-backed databases) and
// k-way-merges them at finish. It runs the BLOCKING part (scan + sort + the OFFSET skip) and returns an
// emitSorted emitter holding the `sorted` pull iterator positioned at the first output row — so the
// window's row_produced + projection is charged LAZILY by the caller's emitter drive, one row per pull
// (the §4/§7 output-laziness follow-on: the output slice is never built and an early exit skips the rows
// it never pulls). Results + cost under full drain are byte-identical to the eager sort: the same
// page_read block, storage_row_read per scanned row, filter operator_eval, and row_produced per windowed
// row accrue, including key charges for every survivor (cost.md §3). Gated (by the caller) to a
// single table, no join, non-aggregate, non-DISTINCT, with an ORDER BY and no index bound.
func (db *engine) execStreamingSort(plan *selectPlan, env *evalEnv, meter *costMeter, params []Value) (emitter, error) {
	profileStart := meter.Accrued
	store := db.lkpStoreScoped(plan.rels[0].db, plan.rels[0].tableName)

	// Unfiltered top-k counts large values during the scan (cost.md §3).
	b := unboundedBound()
	empty := false
	overlap, slabs, fetches := 0, 0, 0
	if plan.phys.relBounds[0] != nil && plan.phys.relBounds[0].pk != nil {
		b, empty = db.buildKeyBound(plan.phys.relBounds[0].pk, params, env.outer, nil)
	}
	input := sortInput{orderPrice: orderUnits(plan) * costs.OrderWork, store: store, plan: plan, env: env, meter: meter}
	collated := false
	for _, k := range plan.order {
		if k.collation != nil {
			collated = true
			break
		}
	}
	if !empty {
		if !collated && plan.filter == nil && plan.phys.topK != nil && *plan.phys.topK > 0 {
			input.unitCols = spillUnitCols(store.colTypes, plan.relMasks[0])
			overlap = store.OverlapNodeCount(b)
		} else {
			var err error
			if overlap, slabs, err = store.OverlapScanUnits(b, plan.relMasks[0]); err != nil {
				return emitter{}, err
			}
		}
		fetches = store.pointFetches(b)
	}
	meter.Charge(costs.PageRead*int64(overlap) + costs.ValueDecompress*int64(slabs) + costs.IndexFetch*int64(fetches))

	fixedHeap := plan.phys.topK != nil && db.streamingTopKFits(plan, *plan.phys.topK)
	if k := plan.phys.topK; k != nil && !fixedHeap {
		// A replacement is reserved before its victim is released.
		input.rowLimit = int64(db.session.workMem) / *k
		if q := meter.query; q.active() && input.rowLimit > 0 {
			input.rowLimit = min(input.rowLimit, (q.limit-*q.used)/(*k+1))
		}
	}
	switch {
	case collated:
		input.charge = meter.stateCharge()
	case fixedHeap || input.rowLimit >= int64(8+40*len(plan.relMasks[0])):
		if !fixedHeap {
			input.sorter = db.newSorterFor(plan.order)
			defer input.sorter.close()
		}
		input.heap = newTopKKeeper(*plan.phys.topK, plan.order, false, meter)
		input.heap.charge = meter.stateCharge()
	default:
		input.sorter = db.newSorterFor(plan.order)
		defer input.sorter.close()
	}
	if !empty {
		if err := input.scan(b); err != nil {
			return emitter{}, err
		}
	}
	total := input.total
	if db.paths != nil {
		if input.heap != nil || collated && plan.phys.topK != nil {
			db.paths.add("sort/top-k", total, -1, -1)
		} else {
			db.paths.add("sort/full", total, -1, -1)
		}
	}
	db.explainActual.selection(int64(input.read), total)
	var sorted *sortedRows
	switch {
	case collated:
		rows, charge := input.buffer, input.charge
		if plan.phys.topK != nil {
			// The selection discards rows: release the buffer, re-reserve the kept rows.
			charge.releaseAll()
			var err error
			rows, err = topKRows(rows, plan.order, *plan.phys.topK, meter.query, meter)
			if err = meter.costFirst(err); err != nil {
				return emitter{}, err
			}
			if charge.active() {
				for _, row := range rows {
					if err := charge.reserve(meter, memRowBytes(row)); err != nil {
						return emitter{}, err
					}
				}
			}
		} else if err := meter.costFirst(sortRows(rows, plan.order, meter.query, meter)); err != nil {
			return emitter{}, err
		}
		sorted = &sortedRows{mem: rows, charge: charge}
	case input.heap != nil:
		sorted = &sortedRows{mem: input.heap.finish(), charge: input.heap.charge}
	default:
		var err error
		sorted, err = input.sorter.finish()
		if err != nil {
			return emitter{}, err
		}
	}

	// LIMIT / OFFSET window over the sort's total row count (known without materializing the output).
	// Clamp in the i64 domain (CLAUDE.md §8). The OFFSET skip is part of the blocking part (unwindowed —
	// no row_produced), done now so `sorted` is positioned at the first output row; the emitter drive
	// then yields exactly `end-start` rows, charging row_produced + projection per pull (streaming.md
	// §4/§7).
	var start int64
	if plan.offset != nil && *plan.offset < total {
		start = *plan.offset
	} else if plan.offset != nil {
		start = total
	}
	end := total
	if plan.limit != nil && *plan.limit < total-start {
		end = start + *plan.limit
	}
	for i := int64(0); i < start; i++ {
		if _, _, err := sorted.next(); err != nil { // skip the OFFSET rows (unwindowed)
			sorted.close()
			return emitter{}, err
		}
	}
	blockingWork := meter.Accrued - profileStart
	filterEnd := blockingWork - total*input.orderPrice
	scanWork := filterEnd - input.filterWork
	scanNode := selectActualRelNode(plan.rels[0])
	if selectActualRootNode(plan) != scanNode {
		db.explainActual.record(scanNode, scanWork)
	}
	if plan.filter != nil && selectActualRootNode(plan) != "Filter" {
		db.explainActual.recordParent("Filter", filterEnd)
	}
	if selectActualRootNode(plan) != "Sort" {
		db.explainActual.recordParent("Sort", blockingWork)
	}
	return emitter{sorted: sorted, start: 0, end: end - start, mode: emitSorted}, nil
}

// streamingTopKFits decides whether a file-backed all-C scan can retain K rows without exceeding
// work_mem's deterministic top-k estimate. An in-memory database (or work_mem=0) has no spill
// contract, so it always uses top-k. File-backed variable/open-type rows have no static upper bound
// and need the runtime row-size check (spill.md §4.1). Untouched slots are nulled in a private
// retained-row copy; fixed touched scalars use one shared logical
// estimate across cores: 8 bytes per row plus 40 bytes per value (including UUID's payload), and a
// touched numeric(p,s) adds its largest digit-group payload, 4 × ⌈p/4⌉ (spill.md §4.1).
func (db *engine) streamingTopKFits(plan *selectPlan, k int64) bool {
	if k == 0 || db.path == "" || db.session.workMem == 0 {
		return true
	}
	table, ok := db.lkpTableScoped(plan.rels[0].db, plan.rels[0].tableName)
	if !ok {
		return false
	}
	// A decimal with a declared precision has a bounded size too, so its rows are budgeted like the
	// fixed-width ones, plus its largest digit-group payload (spill.md §4.1).
	var decimalBytes int64
	for i, col := range table.Columns {
		if !plan.relMasks[0][i] {
			continue
		}
		ty, scalar := col.Type.AsScalar()
		if scalar && ty == scalarDecimal && col.Decimal != nil {
			// p digits, plus the |s| trailing zeros a negative scale keeps (spill.md, decimal.md §2).
			decimalBytes += memoryDecimalGroup * int64((int(col.Decimal.Precision)+max(0, -int(col.Decimal.Scale))+3)/4)
			continue
		}
		if (!scalar || !topKFixedScalar(ty)) && col.Type.peelWidth() == 0 {
			return false
		}
	}
	rowBudget := int64(8+40*len(table.Columns)) + decimalBytes
	return k <= int64(db.session.workMem)/rowBudget
}

// topKPruneUntouched releases variable payloads the logical touched set proves no downstream
// filter/order/projection can read. It never mutates a stored shared row. Every row entering sort or
// spill state passes through it, so that state is measured in full (memory.md §6.1).
func topKPruneUntouched(row storedRow, mask []bool) storedRow {
	for _, touched := range mask {
		if !touched {
			out := make(storedRow, len(row))
			copy(out, row)
			for i := range out {
				if i < len(mask) && !mask[i] {
					out[i] = NullValue()
				}
			}
			return out
		}
	}
	return row
}

// topKFixedScalar reports a sort key the streaming top-k budgets at a constant width: a layout class
// with a constant key width (layout-classes.md §3), interval included.
func topKFixedScalar(ty scalarType) bool { return ty.IsFixedWidth() }

// A complete PK probe can consume one driver row at a time on both
// memory and spill paths. No outer buffer is retained across probes.
func (plan *selectPlan) pullsProbeDriver() bool {
	if len(plan.rels) != 2 || !plan.phys.joinPkOrdered {
		return false
	}
	i := physicalRelOrdinal(plan, 0)
	sb := plan.phys.relINLBounds[physicalRelOrdinal(plan, 1)]
	_, pushed := plan.pushedFilter(i)
	return sb != nil && sb.pk != nil && len(sb.pk.eqCols) == sb.pk.memberCount &&
		len(sb.pk.rangeTerms) == 0 && plan.phys.relBounds[i] == nil && pushed == nil
}

func (db *engine) orderedProbeDriver(plan *selectPlan, m *costMeter) (*storeScan, error) {
	if !plan.pullsProbeDriver() {
		return nil, nil
	}
	i := physicalRelOrdinal(plan, 0)
	rel := plan.rels[i]
	store := db.lkpStoreScoped(rel.db, rel.tableName)
	b := unboundedBound()
	pages, slabs, err := store.OverlapScanUnits(b, plan.relMasks[i])
	if err != nil {
		return nil, err
	}
	m.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
	return store.storeScan(b, false), nil
}

func nextProbeDriver(scan *storeScan, mask []bool, m *costMeter) (storedRow, error) {
	_, row, ok, err := scan.next()
	if err != nil || !ok {
		return nil, err
	}
	if err := m.Step(); err != nil {
		return nil, err
	}
	m.Charge(costs.StorageRowRead)
	return scan.resolveColumns(row, mask)
}

// execStreamingJoin is a streaming two-table INNER/CROSS join whose ORDER BY is satisfied by the
// OUTER (first) relation's PK scan order (cost.md §3 "JOIN"). The physical join produces
// combined rows in (outer PK, inner key) order — which IS the requested order — so the sort is
// elided, and with a LIMIT the loop STOPS once the window is filled. An ordinary inner is
// materialized once; an index-nested-loop inner is opened per outer row and later seeks are skipped
// when the window fills. Gated (by the caller / plan.joinPkOrdered) to exactly two non-lateral base
// relations, an INNER/CROSS join, a LIMIT, and a forward outer-PK ORDER BY.
func (db *engine) execStreamingJoin(plan *selectPlan, env *evalEnv, meter *costMeter, params []Value, outer []storedRow, rng *stmtRng) (selectResult, error) {
	profileStart := meter.Accrued
	relWork := make(map[int]int64, 2)
	var filterWork, outputWork, joined, passed, probes int64
	outerOrdinal := physicalRelOrdinal(plan, 0)
	innerOrdinal := physicalRelOrdinal(plan, 1)
	before := meter.Accrued
	driver, err := db.orderedProbeDriver(plan, meter)
	var leftRows []storedRow
	if err == nil && driver == nil {
		leftRows, err = db.materializeRel(plan, outerOrdinal, params, outer, nil, rng, env.ctes, meter)
	}
	if err != nil {
		return selectResult{}, err
	}
	relWork[outerOrdinal] = meter.Accrued - before
	rightINL := plan.phys.relINLBounds[innerOrdinal] != nil
	var rightRows []storedRow
	if !rightINL {
		before = meter.Accrued
		rightRows, err = db.materializeRel(plan, innerOrdinal, params, outer, nil, rng, env.ctes, meter)
		if err != nil {
			return selectResult{}, err
		}
		relWork[innerOrdinal] = meter.Accrued - before
	}
	on := plan.joinOn(0)
	var hashTable *hashJoinTable
	if plan.phys.hashJoin != nil && (plan.limit == nil || *plan.limit != 0) {
		hashTable, err = newHashJoinTable(plan.phys.hashJoin, plan.rels[innerOrdinal].offset, plan.rels[outerOrdinal].offset, rightRows, meter)
		if err != nil {
			return selectResult{}, err
		}
	}

	var offset int64
	if plan.offset != nil {
		offset = *plan.offset
	}
	out := make([][]Value, 0)
	var inlRows []storedRow
	if plan.limit == nil || *plan.limit > 0 {
	outerLoop:
		for index := 0; driver != nil || index < len(leftRows); index++ {
			var left storedRow
			if driver != nil {
				left, err = nextProbeDriver(driver, plan.relMasks[outerOrdinal], meter)
				if err != nil {
					return selectResult{}, err
				}
				if left == nil {
					break
				}
				relWork[outerOrdinal] += costs.StorageRowRead
			} else {
				left = leftRows[index]
			}
			probes++
			// The previous outer row's INL re-materialization is consumed (memory.md §5.3).
			releaseRowsMasked(meter, inlRows, plan.relMasks[innerOrdinal])
			inlRows = nil
			innerRows := rightRows
			if rightINL {
				outerLogical := placePhysicalRelationRow(plan, outerOrdinal, left)
				before = meter.Accrued
				inlRows, err = db.materializeRel(plan, innerOrdinal, params, outer, outerLogical, rng, env.ctes, meter)
				if err != nil {
					return selectResult{}, err
				}
				innerRows = inlRows
				relWork[innerOrdinal] += meter.Accrued - before
			} else if hashTable != nil {
				innerRows, err = hashTable.probe(plan.phys.hashJoin, left, meter)
				if err != nil {
					return selectResult{}, err
				}
			}
			for _, right := range innerRows {
				if err := meter.joinCandidate(!rightINL && hashTable == nil); err != nil {
					return selectResult{}, err
				}
				combined := combinePhysicalRelationRows(plan, outerOrdinal, left, innerOrdinal, right)
				// INNER: keep the pair iff its ON is TRUE (3VL); CROSS: keep every pair (no ON).
				if on != nil {
					v, err := on.evalFilter(combined, env, meter)
					if err != nil {
						return selectResult{}, err
					}
					if !v {
						continue
					}
				}
				joined++
				// The residual WHERE over the combined row (per surviving pair).
				if plan.postJoinFilter() != nil {
					before = meter.Accrued
					v, err := plan.postJoinFilter().evalFilter(combined, env, meter)
					filterWork += meter.Accrued - before
					if err != nil {
						return selectResult{}, err
					}
					if !v {
						continue
					}
				}
				passed++
				if passed <= offset {
					continue
				}
				if err := meter.Step(); err != nil { // enforce the cost ceiling per produced row (CLAUDE.md §13)
					return selectResult{}, err
				}
				before = meter.Accrued
				meter.Charge(costs.RowProduced)
				projected := make([]Value, len(plan.projections))
				for j, p := range plan.projections {
					v, err := p.eval(combined, env, meter)
					if err != nil {
						return selectResult{}, err
					}
					projected[j] = v
				}
				outputWork += meter.Accrued - before
				if err := meter.admitRow(projected); err != nil { // the buffered result collector (memory.md §5.1)
					return selectResult{}, err
				}
				out = append(out, projected)
				// Stop the whole nested loop once the LIMIT window is filled.
				if plan.limit != nil && int64(len(out)) >= *plan.limit {
					break outerLoop
				}
			}
		}
	}
	hashTable.release() // the join completed (memory.md §6.2)
	// The join's relation buffers are consumed (memory.md §5.3).
	releaseRowsMasked(meter, inlRows, plan.relMasks[innerOrdinal])
	releaseRowsMasked(meter, leftRows, plan.relMasks[outerOrdinal])
	releaseRowsMasked(meter, rightRows, plan.relMasks[innerOrdinal])
	if driver != nil {
		db.explainActual.scan(outerOrdinal, probes, probes)
	}
	db.paths.join(plan.phys.hashJoin != nil, rightINL, probes)
	db.explainActual.streamJoin(plan.phys.hashJoin != nil, hashTable != nil, probes, joined, passed)
	totalWork := meter.Accrued - profileStart
	for _, ordinal := range []int{outerOrdinal, innerOrdinal} {
		node := selectActualRelNode(plan.rels[ordinal])
		if selectActualRootNode(plan) != node {
			db.explainActual.record(node, relWork[ordinal])
		}
	}
	throughJoin := totalWork - filterWork - outputWork
	joinNode := "Nested Loop"
	if plan.phys.hashJoin != nil {
		joinNode = "Hash Join"
	}
	if selectActualRootNode(plan) != joinNode {
		db.explainActual.recordParent(joinNode, throughJoin)
	}
	if plan.postJoinFilter() != nil && selectActualRootNode(plan) != "Filter" {
		db.explainActual.recordParent("Filter", throughJoin+filterWork)
	}
	return selectResult{columnNames: plan.columnNames, columnTypes: plan.columnTypes, rows: out, cost: meter.Accrued}, nil
}

func (db *engine) execStreamingNWayJoin(plan *selectPlan, env *evalEnv, meter *costMeter, params []Value, outer []storedRow, rng *stmtRng) (selectResult, error) {
	profileStart := meter.Accrued
	var filterWork, outputWork int64
	materialized := make([][]storedRow, len(plan.rels))
	relWork := make([]int64, len(plan.rels))
	for ordinal, rel := range plan.rels {
		if rel.lateral || plan.phys.relINLBounds[ordinal] != nil {
			continue
		}
		before := meter.Accrued
		rows, err := db.materializeRel(plan, ordinal, params, outer, nil, rng, env.ctes, meter)
		if err != nil {
			return selectResult{}, err
		}
		materialized[ordinal] = rows
		relWork[ordinal] = meter.Accrued - before
	}
	finalPosition := len(plan.rels) - 1
	running, err := db.execCostedNWayJoin(plan, env, meter, params, outer, materialized, relWork, finalPosition-1)
	if err != nil {
		return selectResult{}, err
	}
	inner := plan.phys.relationOrder[finalPosition]
	step := plan.phys.joinSteps[finalPosition-1]
	innerRows := materialized[inner]
	var table *hashJoinTable
	if step.hashJoin != nil {
		table, err = newHashJoinTable(step.hashJoin, plan.rels[inner].offset, 0, innerRows, meter)
		if err != nil {
			return selectResult{}, err
		}
	}
	var offset int64
	if plan.offset != nil {
		offset = *plan.offset
	}
	var passed, joined, probes int64
	var out [][]Value
	var inlRows []storedRow
	if plan.limit == nil || *plan.limit > 0 {
	outerLoop:
		for _, left := range running {
			probes++
			// The previous left row's INL re-materialization is consumed (memory.md §5.3).
			releaseRowsMasked(meter, inlRows, plan.relMasks[inner])
			inlRows = nil
			candidates := innerRows
			if plan.phys.relINLBounds[inner] != nil {
				before := meter.Accrued
				inlRows, err = db.materializeRel(plan, inner, params, outer, left, rng, env.ctes, meter)
				if err != nil {
					return selectResult{}, err
				}
				candidates = inlRows
				relWork[inner] += meter.Accrued - before
			} else if table != nil {
				candidates, err = table.probe(step.hashJoin, left, meter)
				if err != nil {
					return selectResult{}, err
				}
			}
			for _, right := range candidates {
				if err := meter.joinCandidate(table == nil && plan.phys.relINLBounds[inner] == nil); err != nil {
					return selectResult{}, err
				}
				combined := append(storedRow(nil), left...)
				copy(combined[plan.rels[inner].offset:], right)
				keep := true
				for _, onIndex := range step.onIndices {
					on := plan.joinOn(onIndex)
					if on == nil {
						continue
					}
					v, err := on.evalFilter(combined, env, meter)
					if err != nil {
						return selectResult{}, err
					}
					if !v {
						keep = false
						break
					}
				}
				if !keep {
					continue
				}
				joined++
				if plan.postJoinFilter() != nil {
					before := meter.Accrued
					v, err := plan.postJoinFilter().evalFilter(combined, env, meter)
					filterWork += meter.Accrued - before
					if err != nil {
						return selectResult{}, err
					}
					if !v {
						continue
					}
				}
				passed++
				if passed <= offset {
					continue
				}
				if err := meter.Step(); err != nil {
					return selectResult{}, err
				}
				before := meter.Accrued
				meter.Charge(costs.RowProduced)
				projected := make([]Value, len(plan.projections))
				for i, p := range plan.projections {
					projected[i], err = p.eval(combined, env, meter)
					if err != nil {
						return selectResult{}, err
					}
				}
				outputWork += meter.Accrued - before
				if err := meter.admitRow(projected); err != nil { // the buffered result collector (memory.md §5.1)
					return selectResult{}, err
				}
				out = append(out, projected)
				if plan.limit != nil && int64(len(out)) >= *plan.limit {
					break outerLoop
				}
			}
		}
	}
	table.release() // the join completed (memory.md §6.2)
	// The join's input buffers are consumed (memory.md §5.3).
	releaseRowsMasked(meter, inlRows, plan.relMasks[inner])
	releaseRowsMasked(meter, running, plan.memoryMask(meter))
	for ordinal, buffer := range materialized {
		releaseRowsMasked(meter, buffer, plan.relMasks[ordinal])
	}
	for _, ordinal := range plan.phys.relationOrder {
		db.explainActual.record(selectActualRelNode(plan.rels[ordinal]), relWork[ordinal])
	}
	db.paths.join(step.hashJoin != nil, plan.phys.relINLBounds[inner] != nil, probes)
	db.explainActual.streamJoin(step.hashJoin != nil, table != nil, probes, joined, passed)
	throughJoin := meter.Accrued - profileStart - filterWork - outputWork
	joinNode := "Nested Loop"
	if step.hashJoin != nil {
		joinNode = "Hash Join"
	}
	db.explainActual.recordParent(joinNode, throughJoin)
	if plan.postJoinFilter() != nil {
		db.explainActual.recordParent("Filter", throughJoin+filterWork)
	}
	return selectResult{columnNames: append([]string(nil), plan.columnNames...), columnTypes: append([]resolvedType(nil), plan.columnTypes...), rows: out, cost: meter.Accrued}, nil
}

// newSorterFor builds a sorter for order, bounded by this handle's workMem. Spilling is enabled only
// when the host supplied scratch backing. The file host uses the OS temp directory independently of
// the database path, so read-only filesystems remain readable; in-memory hosts leave it empty and
// never spill (spill.md §2/§4).
func (db *engine) newSorterFor(order []orderSlot) *sorter {
	return newSorter(order, db.session.workMem, db.spill, newStateCharge(db.session.queryAccount()))
}

// rowsFromValues reinterprets a result-row slice ([][]Value) as a join-feed buffer ([]Row). Row is
// []Value, so each element converts directly; used where a CTE body's selectResult rows feed the
// join pipeline (spec/design/cte.md §5).
func rowsFromValues(in [][]Value) []storedRow {
	out := make([]storedRow, len(in))
	for i, r := range in {
		out[i] = storedRow(r)
	}
	return out
}

// materializeRel materializes one FROM relation ri into its rows, given the current outer-row stack
// `outer` (spec/design/grammar.md §15/§44). A base table is scanned (a PK/index bound may seek via
// outer); an SRF is generated; a CTE / derived table is delivered / run in place. For a CORRELATED
// LATERAL relation (§44) the caller passes outer EXTENDED with the combined left-hand row, so the
// body / SRF args read that row as their immediate outer; a non-lateral relation is passed the
// query's own outer, which is exactly the frame its body was planned against (the enclosing query's
// scope, §42).
func (db *engine) materializeRel(plan *selectPlan, ri int, params []Value, outer []storedRow, left storedRow, rng *stmtRng, ctes cteCtx, meter *costMeter) ([]storedRow, error) {
	return db.materializeRelBuffering(plan, ri, params, outer, left, rng, ctes, meter, nil)
}

// materializeRelBuffering is materializeRel keeping a base table's buffer columns by reference
// (resolveColumnsBuffering); buffer is nil for every caller but the eager lane.
func (db *engine) materializeRelBuffering(plan *selectPlan, ri int, params []Value, outer []storedRow, left storedRow, rng *stmtRng, ctes cteCtx, meter *costMeter, buffer []bool) ([]storedRow, error) {
	rel := plan.rels[ri]
	_, pushed := plan.pushedFilter(ri)
	if pushed == nil || rel.srf == nil && rel.cte == nil && rel.derived == nil {
		rows, err := db.materializeRelRows(plan, ri, params, outer, left, rng, ctes, meter, buffer)
		db.explainActual.scan(ri, int64(len(rows)), int64(len(rows)))
		return rows, err
	}
	// A computed relation's scan-pushed filter (planner.md §3.2) runs over its produced rows in
	// production order; each rejected row's reservation is released before the join reads them.
	rows, err := db.materializeRelRows(plan, ri, params, outer, left, rng, ctes, meter, buffer)
	if err != nil {
		return nil, err
	}
	env := &evalEnv{exec: db, params: params, outer: outer, rng: rng, ctes: ctes}
	kept := rows[:0]
	for _, row := range rows {
		v, err := pushed.evalFilter(row, env, meter)
		if err != nil {
			return nil, err
		}
		if v {
			kept = append(kept, row)
		} else {
			meter.releaseRowMasked(row, plan.relMasks[ri])
		}
	}
	db.explainActual.scan(ri, int64(len(rows)), int64(len(kept)))
	return kept, nil
}

// materializeRelRows produces relation ri's rows; a base table applies its pushed filter as its
// access path admits each row.
func (db *engine) materializeRelRows(plan *selectPlan, ri int, params []Value, outer []storedRow, left storedRow, rng *stmtRng, ctes cteCtx, meter *costMeter, buffer []bool) ([]storedRow, error) {
	rel := plan.rels[ri]
	// A WHERE contradiction (planner.md §3.1) reads no relation: nothing is scanned, generated, or
	// run, and nothing is charged.
	if plan.whereContradiction() {
		return nil, nil
	}
	env := &evalEnv{exec: db, params: params, outer: outer, rng: rng, ctes: ctes}
	// Every relation row is a query-memory row buffer entry under the relation's touched mask
	// (memory.md §3/§5.1). The two unbounded generators admit as they produce; the remaining
	// producers are bounded by an existing input value or the catalog and admit their output.
	mask := plan.relMasks[ri]
	// A set-returning relation is generated, not scanned (functions.md §10): produce its rows,
	// charging generated_row per element (its args read outer — implicitly lateral, §44).
	if rel.srf != nil {
		var rows []storedRow
		var err error
		switch rel.srf.kind {
		case srfScalar:
			v, err := rel.srf.args[0].eval(nil, env, meter)
			if err != nil {
				return nil, err
			}
			if err := meter.Step(); err != nil {
				return nil, err
			}
			meter.Charge(costs.GeneratedRow)
			rows = []storedRow{{v}}
		case srfGenerateSeries:
			return db.generateSeriesRows(rel.srf, env, meter, mask)
		case srfUnnest:
			return db.unnestRows(rel.srf, env, meter, mask)
		case srfUnnestRecord:
			return db.unnestRecordRows(rel.srf, env, meter, mask)
		case srfHost:
			return db.hostSetRows(rel.srf, env, meter, mask)
		case srfJsonbArrayElements, srfJsonbArrayElementsText, srfJsonbObjectKeys, srfJsonObjectKeys, srfJsonbEach, srfJsonbEachText, srfJsonArrayElements, srfJsonArrayElementsText, srfJsonEach, srfJsonEachText, srfJSONRecord, srfJSONRecordset, srfJsonbPathQuery:
			rows, err = db.jsonSrfRows(rel.srf, env, meter)
		case srfRegexpMatches, srfRegexpSplitToTable:
			rows, err = db.regexSrfRows(rel.srf, env, meter)
		case srfJsonTable:
			rows, err = db.jsonTableRows(rel.srf, env, meter)
		case srfJedTables:
			rows, err = db.jedTablesRows(rel.srf, meter)
		case srfJedColumns:
			rows, err = db.jedColumnsRows(rel.srf, meter)
		case srfJedIndexes:
			rows, err = db.jedIndexesRows(rel.srf, meter)
		case srfJedConstraints:
			rows, err = db.jedConstraintsRows(rel.srf, meter)
		case srfJedStatistics:
			rows, err = db.jedStatisticsRows(rel.srf, meter)
		case srfJedSequences:
			rows, err = db.jedSequencesRows(rel.srf, meter)
		case srfJedTypes:
			rows, err = db.jedTypesRows(rel.srf, meter)
		case srfJedTypeFields:
			rows, err = db.jedTypeFieldsRows(rel.srf, meter)
		case srfJedViews:
			rows, err = db.jedViewsRows(rel.srf, meter)
		case srfJedMatviews:
			rows, err = db.jedMatviewsRows(rel.srf, meter)
		case srfJedFunctions:
			rows, err = db.jedFunctionsRows(rel.srf, meter)
		case srfJedOperators, srfJedAggregates, srfJedCasts:
			rows, err = db.jedDefinitionRows(rel.srf, meter)
		}
		if err != nil {
			return nil, err
		}
		if meter.queryMemoryActive() {
			for _, row := range rows {
				if err := meter.admitRowMasked(row, mask); err != nil {
					return nil, err
				}
			}
		}
		return rows, nil
	}
	// A CTE reference delivers its rows from the per-statement context (cte.md §3/§5): a MATERIALIZED
	// CTE reads its buffer (charging cte_scan_row, guarded so a runaway scan aborts 54P01); an INLINE
	// CTE runs its body in place. (A CTE is never lateral.)
	if rel.cte != nil {
		ci := *rel.cte
		switch env.ctes.modes[ci] {
		case cteMaterialize:
			buf := env.ctes.buffers[ci]
			if _, err := buf.readCTE(meter, mask); err != nil {
				return nil, err
			}
			if buf.native != nil {
				return buf.expand(), nil
			}
			return append([]storedRow(nil), buf.rows...), nil
		case cteInline:
			// Only a plain (query) CTE is ever inlined; a data-modifying CTE is always materialized
			// (writable-cte.md §3), so its buffer was filled above. A reference that planned the body
			// itself runs that plan (planner.md §3.4).
			// The body runs in the frame of the WITH node that declared it (cte.md §7) — not this
			// reference site's, which may sit deeper.
			cplan := env.ctes.bindings[ci].plan
			if rel.derived != nil {
				cplan = *rel.derived
			}
			db.explainActual.beginBody(ri)
			r, err := db.execQueryPlan(&cplan, env.ctes.outers[ci], params, env.ctes)
			if err != nil {
				return nil, err
			}
			meter.chargeNested(r.cost)
			// The body's charged result becomes this relation's rows (memory.md §5.2), re-measured
			// under the relation's touched mask.
			rebaseRowsMasked(meter, r.rows, mask)
			return rowsFromValues(r.rows), nil
		}
		return nil, nil
	}
	// A DERIVED TABLE runs its body in place (grammar.md §42), charging its intrinsic cost — no
	// cte_scan_row. Non-lateral it was planned against the enclosing scope and reads this query's
	// outer as its own; a LATERAL body (§44) reads the left-hand row from outer.
	if rel.derived != nil {
		// The wrapper owns every lookup. A repeated LATERAL body reports
		// only its first invocation (explain.md §3). Suppress the entire
		// nested recording, including descendants, while retaining every
		// charge on the execution meter. The parent scan resumes on return.
		if p := db.explainActual; !p.beginBody(ri) {
			db.explainActual = nil
			defer func() { db.explainActual = p }()
		}
		r, err := db.execQueryPlan(rel.derived, outer, params, env.ctes)
		if err != nil {
			return nil, err
		}
		meter.chargeNested(r.cost)
		rebaseRowsMasked(meter, r.rows, mask)
		return rowsFromValues(r.rows), nil
	}
	// A base table: scan in primary-key order via a scanSource (the page_read block + per-row
	// storage_row_read accrue inside next() — cost.md §3). A PK/index bound seeks/ranges instead of a
	// full walk; an empty bound reads nothing.
	// An index-nested-loop bound (per-outer-row seek) takes precedence over the once-materialized
	// bound and resolves its sibling source from the current left row (cost.md §3 "JOIN"); else the
	// once-materialized relBounds.
	store := db.lkpStoreScoped(rel.db, rel.tableName)
	sb := plan.phys.relINLBounds[ri]
	inl := sb != nil
	if sb == nil {
		sb = plan.phys.relBounds[ri]
	}
	if sb != nil && sb.index != nil && sb.index.endpoint == nil {
		var rows []storedRow
		err := db.gatherIndexRows(plan, ri, sb.index, left, env, meter, buffer, func(row storedRow) error {
			if err := meter.admitRowMasked(row, mask); err != nil {
				return err
			}
			rows = append(rows, row)
			return nil
		})
		return rows, err
	}
	var inlFilters []*rExpr
	var siblingColumns columnRanges
	// Only GIN and GiST need to rediscover their sibling operands.
	if inl && (sb.gin != nil || sb.gist != nil) {
		if len(plan.phys.joinSteps)+1 == len(plan.rels) && len(plan.phys.relationOrder) == len(plan.rels) {
			position := 0
			for i, ordinal := range plan.phys.relationOrder {
				if ordinal == ri {
					position = i
					break
				}
			}
			for _, onIndex := range plan.phys.joinSteps[position-1].onIndices {
				inlFilters = append(inlFilters, plan.joins[onIndex].on)
			}
			for _, ordinal := range plan.phys.relationOrder[:position] {
				r := plan.rels[ordinal]
				siblingColumns = append(siblingColumns, columnRange{start: r.offset, end: r.offset + r.colCount})
			}
		} else if len(plan.phys.relationOrder) == 2 {
			inlFilters = append(inlFilters, plan.joins[0].on)
			siblingColumns = relationColumnRange(plan, physicalRelOrdinal(plan, 0))
		} else {
			inlFilters = append(inlFilters, plan.joins[ri-1].on)
			siblingColumns = columnRanges{{start: 0, end: rel.offset}}
		}
		inlFilters = append(inlFilters, plan.filter)
	}
	var rows []storedRow
	var nodeCount, slabs, fetches int
	if sb != nil && sb.index != nil {
		var err error
		if rows, nodeCount, slabs, fetches, err = db.indexBoundRows(rel.db, rel.tableName, sb.index, params, outer, plan.relMasks[ri], left); err != nil {
			return nil, err
		}
	} else if sb != nil && sb.gin != nil {
		// Re-find Q using the same operand class as planning: ON then WHERE for a sibling INL,
		// otherwise the ordinary constant WHERE operand. The full predicate remains residual.
		var query *rExpr
		if inl {
			for _, filter := range inlFilters {
				if _, q, ok := ginSiblingMatch(filter, sb.gin.colGlobal, sb.gin.opclass(), siblingColumns); ok {
					query = q
					break
				}
			}
		} else if access := plan.accessPredicate(); access != nil {
			query = ginBoundQuery(access, sb.gin)
		}
		entries, pages, sl, f, err := db.ginBoundRows(rel.db, rel.tableName, sb.gin, query, left, env, meter, plan.relMasks[ri], true)
		if err != nil {
			return nil, err
		}
		// SELECT discards the storage keys (UPDATE/DELETE keep them — gin.md §6).
		rows = make([]storedRow, len(entries))
		for i := range entries {
			rows[i] = entries[i].Row
		}
		nodeCount, slabs, fetches = pages, sl, f
	} else if sb != nil && sb.gist != nil {
		// Re-find Q using the same operand class as planning. GiST remains always-recheck.
		var queries []*rExpr
		if inl && sb.gist.comps[0].strategy == gistHost {
			comp := sb.gist.comps[0]
			filter := plan.filter
			if i := sb.gist.hostOnIndex; i >= 0 {
				filter = plan.joins[i].on
			}
			if q, probe, ok := gistHostMatch(filter, comp.key, comp.host, siblingColumns); ok && probe == comp.probe {
				queries = []*rExpr{q}
			}
		} else if inl {
			// A sibling bound is single-column (gist.md §6.1).
			comp := sb.gist.comps[0]
			queries = []*rExpr{nil}
			for _, filter := range inlFilters {
				var q *rExpr
				var ok bool
				if comp.strategy == gistEqual {
					_, q, ok = gistScalarSiblingMatch(filter, comp.key, siblingColumns)
				} else {
					_, q, ok = gistSiblingMatch(filter, comp.key, siblingColumns)
				}
				if ok {
					queries[0] = q
					break
				}
			}
		} else {
			queries = gistQueryOperands(plan.accessPredicate(), sb.gist)
		}
		entries, pages, sl, f, err := db.gistBoundRows(rel.db, rel.tableName, sb.gist, queries, left, env, meter, plan.relMasks[ri], false)
		if err != nil {
			return nil, err
		}
		rows = make([]storedRow, len(entries))
		for i := range entries {
			rows[i] = entries[i].Row
		}
		nodeCount, slabs, fetches = pages, sl, f
	} else if sb != nil && sb.pk != nil {
		b, empty := db.buildKeyBound(sb.pk, params, outer, left)
		if !empty && b.isPoint() {
			// Fetch only touched slots, without constructing a key/row range
			// and then copying its rows into the materialization buffer.
			node, slot, pages, err := store.rows.pointSlot(b.lo, store.leafSrc())
			if err != nil {
				return nil, err
			}
			nodeCount, fetches = pages, store.descentFetches()
			if slot >= 0 {
				touched := plan.relMasks[ri]
				if store.anySpillableTouched(touched) {
					external, compressed := node.recordScanUnits(slot, store.colTypes, store.cap, touched)
					nodeCount += external
					slabs = compressed
				}
				row, err := node.maskedRowAt(slot, touched)
				if err != nil {
					return nil, err
				}
				rows = []storedRow{row}
			}
		} else if !empty {
			entries, pages, sl, err := store.RangeScanWithUnits(b, plan.relMasks[ri])
			if err != nil {
				return nil, err
			}
			rows = make([]storedRow, len(entries))
			for i := range entries {
				rows[i] = entries[i].Row
			}
			nodeCount, slabs = pages, sl
		}
	} else if sb != nil && sb.pkSet != nil {
		// Merged PK point-set (cost.md §3 "OR / IN-list"): a union of point probes over the
		// distinct sorted keys; the whole WHERE stays the residual filter downstream.
		entries, pages, sl, f, err := db.pkKeySetRows(store, sb.pkSet, params, outer, plan.relMasks[ri], left, true)
		if err != nil {
			return nil, err
		}
		rows = make([]storedRow, len(entries))
		for i := range entries {
			rows[i] = entries[i].Row
		}
		nodeCount, slabs, fetches = pages, sl, f
	} else if sb != nil && sb.indexSet != nil {
		// Merged secondary-index point-set (cost.md §3 "OR / IN-list").
		var err error
		if rows, nodeCount, slabs, fetches, err = db.indexKeySetRows(rel.db, rel.tableName, sb.indexSet, params, outer, plan.relMasks[ri], left); err != nil {
			return nil, err
		}
	} else {
		entries, pages, sl, err := store.ScanWithUnits(plan.relMasks[ri])
		if err != nil {
			return nil, err
		}
		rows = make([]storedRow, len(entries))
		for i := range entries {
			rows[i] = entries[i].Row
		}
		nodeCount, slabs = pages, sl
	}
	// Materialize this relation's touched columns where the lazy load left unfetched references
	// (large-values.md §14) — exactly the static set the cost block charges — except the large values
	// an eager-lane buffer keeps by reference (§16).
	for i := range rows {
		var err error
		if rows[i], err = store.resolveColumnsBuffering(rows[i], plan.relMasks[ri], buffer); err != nil {
			return nil, err
		}
	}
	if sb != nil && sb.index != nil && sb.index.endpoint != nil {
		hits := int64(len(rows))
		meter.Charge(costs.IndexCover * hits)
		db.paths.add("scan/covering", hits, hits, -1)
	} else {
		meter.Charge(costs.ValueDecompress*int64(slabs) + costs.IndexFetch*int64(fetches))
		db.paths.add("scan/row", int64(len(rows)), -1, -1)
	}
	src := &scanSource{rows: rows, nodeCount: nodeCount}
	// The relation's pushed WHERE conjuncts (planner.md §3.2) run on each admitted row, after its
	// storage_row_read and before it is admitted to the join: a failing row never enters it.
	_, pushed := plan.pushedFilter(ri)
	var tableRows []storedRow
	for {
		row, ok, err := src.next(env, meter)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if pushed != nil {
			v, err := pushed.evalFilter(row, env, meter)
			if err != nil {
				return nil, err
			}
			if !v {
				continue
			}
		}
		if err := meter.admitRowMasked(row, mask); err != nil { // a materialized relation row (memory.md §5.1)
			return nil, err
		}
		tableRows = append(tableRows, row)
	}
	db.explainActual.rejected(ri, int64(len(rows)-len(tableRows)))
	return tableRows, nil
}

// rebaseRowsMasked re-measures a charged projected result that becomes relation rows under the
// relation's touched mask (memory.md §5.2): the masked measure never exceeds the full one, so this
// only releases.
func rebaseRowsMasked(meter *costMeter, rows [][]Value, mask []bool) {
	if !meter.queryMemoryActive() {
		return
	}
	var full, masked int64
	for _, r := range rows {
		full += memRowBytes(r)
		masked += memRowBytesMasked(r, mask)
	}
	meter.releaseQuery(full - masked)
}

func (db *engine) execSelectPlan(plan *selectPlan, outer []storedRow, params []Value, ctes cteCtx) (selectResult, error) {
	if len(plan.phys.existence) != 0 {
		defer plan.closeExistenceJoins()
	}
	// Run the blocking part to an emitter, then drive the emission EAGERLY into a slice (the
	// materialized drive). The lazy queryValues drive walks the SAME emitter row by row via
	// bufferedCursor (streaming.md §4); both charge the identical units at the identical sites, so the
	// totals agree (streaming.md §6).
	rng := db.session.statementRng()
	meter := db.session.newMeter()
	em, err := db.execSelectEmit(plan, outer, params, ctes, rng, meter, nil)
	if err != nil {
		return selectResult{}, err
	}
	out, err := em.drainEager(db, plan, outer, params, ctes, rng, meter)
	if err != nil {
		return selectResult{}, err
	}
	if db.explainActual != nil && selectActualRootNode(plan) == "Limit" {
		db.explainActual.output("Limit", int64(len(out)))
	}
	db.explainActual.recordParent(selectActualRootNode(plan), meter.Accrued)
	return selectResult{columnNames: plan.columnNames, columnTypes: plan.columnTypes, rows: out, cost: meter.Accrued}, nil
}

// walkIndexReverseGrouped walks the index entries within b BACKWARD by tie group, FORWARD within each
// group (indexes.md §11.1): a tie group is the run of entries whose key bytes before the storage-key
// suffix are equal (groupLen(entry) is that prefix's length). The groups are visited from the high
// end of the bound, and each group's entries in ascending storage-key order — so the rows come out in
// the inverse of the index order with ties broken PK-ascending, exactly the eager stable sort's
// order. Memory stays O(1): the reverse cursor finds a group's high entry and runs on to the first
// entry of the next group, and a forward range scan [group prefix, high entry] (which holds exactly
// the group) then emits it. Stops (without reading further) once visit returns false. The index
// tree's page_read is the caller's up-front block, so the second pass over a group's entries is not
// metered (cost.md §3).
func walkIndexReverseGrouped(istore *tableStore, b keyBound, groupLen func(key []byte) int, visit func(key []byte, row storedRow) (bool, error)) error {
	// emitGroup emits one group: the entries extending prefix up to and including high.
	emitGroup := func(prefix, high []byte) (bool, error) {
		more := true
		group := keyBound{lo: prefix, loInc: true, hi: high, hiInc: true}
		err := istore.ScanRange(group, func(k []byte, row storedRow) (bool, error) {
			var err error
			more, err = visit(k, row)
			return more, err
		})
		return more, err
	}
	// The group being collected: its key prefix and its highest entry key (copies — the scan's key
	// slice is valid only during the callback).
	var curPrefix, curHigh []byte
	have := false
	stopped := false
	err := istore.ScanRangeRev(b, func(k []byte, _ storedRow) (bool, error) {
		n := groupLen(k)
		if n > len(k) {
			n = len(k)
		}
		prefix := k[:n]
		if have && bytes.Equal(curPrefix, prefix) {
			return true, nil
		}
		if have {
			have = false
			more, err := emitGroup(curPrefix, curHigh)
			if err != nil {
				return false, err
			}
			if !more {
				stopped = true
				return false, nil
			}
		}
		curPrefix = append([]byte(nil), prefix...)
		curHigh = append([]byte(nil), k...)
		have = true
		return true, nil
	})
	if err != nil {
		return err
	}
	if !stopped && have {
		_, err = emitGroup(curPrefix, curHigh)
	}
	return err
}
