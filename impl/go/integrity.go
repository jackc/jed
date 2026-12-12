package jed

// The integrity check (spec/design/integrity-check.md): a host-API walk of one database's committed
// generation that reports what is wrong with its storage as structured findings, in the contract order
// of §4. The walk reads the pinned generation's pages through the handle's pager, marks every page it
// reaches in one reachability bitmap, and checks the invariants between pages that no checksum covers.
// spec/fileformat/integrity.rb is the reference: finding order, containment, and the pages/rows
// counters follow it exactly.
//
// Memory is bounded independent of the row count (§5.4, CLAUDE.md §9): one bitmap of page_count bits,
// one root-to-leaf path per tree walk, the derived entries of one row, and the catalog's entries. Index
// agreement re-walks the table and probes the index once per derived entry through the index's own
// lookup, counting the index's entries during its structural walk, so neither side is materialized.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sort"
)

// IntegrityLevel selects how much [Database.IntegrityCheck] covers.
type IntegrityLevel int

// The integrity check levels.
const (
	// IntegrityFull runs every check of IntegrityQuick and also verifies that each index holds
	// exactly the entries its table's rows call for. It is the zero value, so the default.
	IntegrityFull IntegrityLevel = iota
	// IntegrityQuick checks the database header and catalog, every table and index structure and
	// page, and free-space accounting, but not whether indexes agree with their tables. It is like
	// SQLite's quick_check.
	IntegrityQuick
)

// defaultIntegrityMaxFindings is the finding limit of the zero options (§2; SQLite's limit too).
const defaultIntegrityMaxFindings = 100

// IntegrityCheckOptions configures [Database.IntegrityCheck]. The zero value runs a full check that
// stops after 100 findings and does not re-check constraints.
type IntegrityCheckOptions struct {
	// Level is IntegrityFull (the zero value) or IntegrityQuick.
	Level IntegrityLevel
	// Constraints also re-checks declared constraints against the stored rows, at either Level:
	// NOT NULL, column type modifiers (such as varchar(n) lengths), CHECK, uniqueness of every
	// unique B-tree index, and foreign keys. It is off by default because a CHECK may need a host
	// function or loaded data the handle lacks; such a constraint is reported in
	// [IntegrityReport].Skipped.
	Constraints bool
	// MaxFindings stops the check after this many findings, setting [IntegrityReport].Truncated.
	// 0 selects the default of 100, and [Unlimited] reports every finding.
	MaxFindings int
}

// IntegrityFinding is one problem [Database.IntegrityCheck] found. Every field except Detail is
// stable: the same file checked with the same options always yields the same findings.
type IntegrityFinding struct {
	// Kind is what is wrong, one of the IntegrityKind constants.
	Kind IntegrityKind
	// Database is the name the check was called with.
	Database string
	// Object is the table, index, or sequence the finding is about; "" when there is none.
	Object string
	// Page is the page the finding is about, or nil.
	Page *uint32
	// Key is the row's internal storage key when the finding is about one row, else nil.
	Key []byte
	// Detail is a human-readable explanation. Its wording may change between releases.
	Detail string
}

// IntegritySkip records an object a requested check could not cover, and why. The rest of the
// check still runs.
type IntegritySkip struct {
	// Object is the index, table or constraint the check skipped.
	Object string
	// Reason is why, one of the IntegritySkipReason constants.
	Reason IntegritySkipReason
}

// IntegrityReport is the result of [Database.IntegrityCheck].
type IntegrityReport struct {
	// Findings lists the problems found, in a fixed order: the database header and catalog first,
	// then each table in name order (its own structure, then each of its indexes in name order),
	// then constraints, then free-space accounting. It is empty when nothing was found.
	Findings []IntegrityFinding
	// Truncated is set when MaxFindings was reached; more findings may exist, and Findings is a
	// prefix of the full list.
	Truncated bool
	// Skipped lists the objects a requested check could not cover.
	Skipped []IntegritySkip
	// Pages is the number of distinct pages the check reached, including free-list pages.
	Pages uint64
	// Rows is the number of table rows the check visited.
	Rows uint64
}

// OK reports whether the check found nothing: no findings and not truncated.
func (r IntegrityReport) OK() bool { return len(r.Findings) == 0 && !r.Truncated }

// IntegrityCheck checks the storage of the database name ("main" or the exact name of an
// attachment) and reports what it finds. It reads the latest committed state, as a read-only
// transaction does, and never blocks writers: commits made while it runs are not seen. It never
// writes.
//
// The check verifies the database header and catalog; walks every table, index and large-value
// chain, checking each page, the tree structure, key order, stored values, primary keys and row
// counts; and checks free-space accounting. At [IntegrityFull] it also verifies that each index
// (B-tree, expression, partial, GIN, GiST) holds exactly the entries its table's rows call for.
// With opts.Constraints it then re-checks declared constraints against the stored rows.
//
// Pages already cached by the handle are not re-read from storage; to check every byte on disk,
// check a freshly opened handle.
//
// Damage is reported as findings, not as an error. The call fails with SQLSTATE 42704 when name is
// not "main" or an attachment ("temp" included), with 57014 when ctx is canceled (no report is
// returned), and with an I/O error when reading storage fails. The check is not charged to the
// cost meter and cannot be run from SQL.
func (db *Database) IntegrityCheck(ctx context.Context, name string, opts IntegrityCheckOptions) (IntegrityReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return IntegrityReport{}, errIntegrityCanceled()
	}
	if _, err := hostLimitInt("MaxFindings", opts.MaxFindings, defaultIntegrityMaxFindings, 0); err != nil {
		return IntegrityReport{}, err
	}
	c := db.core
	var att *attachment
	if name != "main" {
		att = c.attachment(name)
		if att == nil || name == "temp" {
			return IntegrityReport{}, newError(UndefinedObject, `database "`+name+`" is not attached`)
		}
		if att.svc != nil {
			// A file attachment under the page service is checked through its own handle, as an
			// ordinary read of it pins there (page-service.md §5.5).
			report, err := att.svc.IntegrityCheck(ctx, "main", opts)
			for i := range report.Findings {
				report.Findings[i].Database = name
			}
			return report, err
		}
	}
	pin, err := c.integrityPin(ctx, name, att)
	if err != nil {
		return IntegrityReport{}, err
	}
	defer pin.release()
	if integrityPinnedHook != nil {
		integrityPinnedHook()
	}
	k := newIntegrityChecker(ctx, name, opts, pin.snap, pin.paging, pin.remap, pin.gen)
	return k.run(func() error { return k.checkLiveGeneration(pin) })
}

// integrityPinnedHook is a test seam, nil otherwise: it fires in IntegrityCheck after the pin, before
// the checker is built — where a commit or a page client's adoption can replace the resident remap list
// (deferred-interior.md §9.11).
var integrityPinnedHook func()

func errIntegrityCanceled() error {
	return newError(QueryCanceled, "canceling the integrity check due to user request")
}

// integrityGeneration is the generation a check examines: its meta, whether it is a file (with a
// persisted free-list chain and live count), and the pages its commit manifest depends on.
type integrityGeneration struct {
	meta meta
	// file is a file domain: its free list is a persisted chain and its meta records the live count.
	// An in-memory domain keeps its free list in RAM (memFree) and records no live count.
	file      bool
	protected map[uint32]bool
	memFree   []uint32
}

// integrityPin is a check's pinned snapshot with the generation descriptor captured beside it.
type integrityPin struct {
	snap   *snapshot
	paging *sharedPaging
	// remap is the generation's remap list (remap.go), captured with the pin under the storage lock: a
	// commit or a page client's adoption replaces the resident list, and a check must not resolve its
	// generation's child pointers through a later one (deferred-interior.md §9.11).
	remap   *remapState
	gen     integrityGeneration
	release func()
	// metaRaw is the generation's meta as the handle validated or wrote it; slotRaw the meta slots as
	// stored when the pin was taken (nil when not re-read: memory, or a page client), and slot the slot
	// the generation's meta is expected in.
	metaRaw []byte
	slotRaw [2][]byte
	slot    uint32
	reread  bool
	// keyBlockPage is the key-block finding's page (§3.1), when keyBlockBad: an encrypted file's owner
	// read pages 2–3 under the storage lock and the copy open would select is not the one it holds.
	keyBlockPage uint32
	keyBlockBad  bool
}

// integrityPin pins database name's committed snapshot (main through a read begin, an attachment
// beside main's pin) and captures its generation from the storage: a file's validated meta, or an
// in-memory domain's last adopted catalog root and RAM free list. A commit that lands between the pin
// and the capture makes them disagree; the pin is then retaken.
func (c *sharedCore) integrityPin(ctx context.Context, name string, att *attachment) (*integrityPin, error) {
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return nil, errIntegrityCanceled()
		}
		var rt *roots
		var v, gen uint64
		st := c.storage
		if att == nil {
			var err error
			if rt, v, gen, err = c.refreshAndPin(); err != nil {
				return nil, err
			}
		} else {
			rt, v, gen = c.pinLatest()
			st = att.storage
		}
		release := func() { c.deregisterPin(gen, v) }
		snap := rt.committed
		if att != nil {
			snap = rt.attached[name]
			if snap == nil {
				release()
				return nil, newError(UndefinedObject, `database "`+name+`" is not attached`)
			}
		}
		pin, ok, err := st.integrityCapture(snap)
		if err != nil {
			release()
			return nil, err
		}
		if ok {
			pin.release = release
			return pin, nil
		}
		release()
		if attempt > 100000 {
			return nil, newError(ObjectInUse, `could not pin a consistent generation of database "`+name+`"`)
		}
		runtime.Gosched()
	}
}

// integrityCapture captures the generation snap reads from this storage, or ok false when the storage
// has moved past it (a commit between the pin and this call).
func (st *storage) integrityCapture(snap *snapshot) (*integrityPin, bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	paging := st.paging
	pin := &integrityPin{snap: snap, paging: paging, remap: paging.remap}
	if st.path == "" {
		// In memory: the last adopted commit's catalog root, or, before any commit (and after a
		// compaction), the store's own meta — the slot holding the PINNED version (integrity-check.md
		// §2). An image deserialized after a crash can carry a newer slot whose generation the loader
		// rejected (its manifest invalid — validated-cow.md §1) and fell back from; that slot parses,
		// but it is not the snapshot the check pinned, and preferring it would make every pin look
		// stale and the check spin to 55006.
		var m meta
		if st.budget.lastCatRoot.page != 0 {
			m = meta{txid: st.stagedTxid, rootPage: st.budget.lastCatRoot.page, rootTag: st.budget.lastCatRoot.tag}
		} else {
			found := false
			for slot := uint32(0); slot < 2; slot++ {
				raw, err := paging.readBlock(slot)
				if err != nil {
					return nil, false, err
				}
				if pm, ok := parseMeta(raw); ok && pm.txid == snap.txid {
					m, found = pm, true
				}
			}
			if !found {
				// No slot names the pinned version: the storage has moved past it, or (never with a
				// loaded image) no slot parses. The caller pins again.
				return nil, false, nil
			}
		}
		if m.txid != snap.txid {
			return nil, false, nil
		}
		m.pageCount = st.pageCount
		pin.gen = integrityGeneration{meta: m, memFree: append([]uint32(nil), st.freePages...)}
		return pin, true, nil
	}
	var raw []byte
	var protected map[uint32]bool
	err := paging.withPager(func(p *pager) error {
		raw = append([]byte(nil), p.validatedMeta...)
		protected = make(map[uint32]bool, len(p.manifestProtected))
		for pg := range p.manifestProtected {
			protected[pg] = true
		}
		// The slot the newest meta is in: the floor's, or the other one while a relaxed batch is pending
		// (validated-cow.md §4).
		pin.slot = p.floorSlot
		if len(p.pending) > 0 {
			pin.slot ^= 1
		}
		if st.serviceClient {
			return nil // a page client's meta is its owner's, served to it (page-service.md §5.3)
		}
		pin.reread = true
		for slot := uint32(0); slot < 2; slot++ {
			b, err := p.readBlock(slot)
			if err != nil {
				return err
			}
			pin.slotRaw[slot] = b
		}
		// The key block (integrity-check.md §3.1), on the owner only: a page client's reads of pages
		// 2–3 are answered with the owner's held copy. A credential change writes both pages under
		// this storage lock, so the pair read here is before or after it.
		if codec := paging.codec(); codec != nil {
			page2, err := p.readBlock(2)
			if err != nil {
				return err
			}
			page3, err := p.readBlock(3)
			if err != nil {
				return err
			}
			pin.keyBlockPage, pin.keyBlockBad = keyBlockMismatch(page2, page3, codec.selectedKeyBlock())
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	m, ok := parseMeta(raw)
	if !ok || m.txid != snap.txid {
		return nil, false, nil
	}
	pin.metaRaw = raw
	pin.gen = integrityGeneration{meta: m, file: true, protected: protected}
	return pin, true, nil
}

// checkLiveGeneration re-verifies a live handle's pinned generation (§3.1): its meta slot still holds
// the meta the handle validated or wrote, its commit manifest still validates, and (an encrypted
// file's owner) the key-block copy open would select is the one it holds. On a fresh open
// neither can fail. A valid manifest's dependencies become the generation's protected set.
func (k *integrityChecker) checkLiveGeneration(pin *integrityPin) error {
	if !pin.reread {
		return nil
	}
	slot := uint32(2)
	for s := uint32(0); s < 2; s++ {
		if bytes.Equal(pin.slotRaw[s], pin.metaRaw) {
			slot = s
			break
		}
	}
	if slot == 2 {
		if err := k.add(IntegrityMetaInvalid, "", integrityPage(pin.slot), nil, "the generation's meta slot no longer holds its meta"); err != nil {
			return err
		}
	}
	k.remap, _ = decodeRemap(pin.metaRaw, k.pcap.firstBody(), k.gen.meta.pageCount)
	// The stamp window, as recovery takes it (manifest-crc32.md §2.1): the other slot holds the
	// generation's durability floor when it is older. A later commit only ever writes a newer txid there,
	// so an older one is still the floor; a newer one (or a slot that does not parse) leaves the floor
	// unknown, and the CRC-32 is the only check.
	win := stampWindow{}
	if slot < 2 {
		if other, ok := parseMeta(pin.slotRaw[1-slot]); ok && other.txid < k.gen.meta.txid {
			win = stampWindow{floor: other.txid, newest: k.gen.meta.txid}
		}
	}
	protected, bad, valid, err := commitManifestDependencies(k.gen.meta, pin.metaRaw, k.paging.pgr.pageSize, k.paging.readBlock, win)
	if err != nil {
		return err
	}
	if valid {
		k.gen.protected = protected
	} else {
		page := bad
		if page == 0 {
			page = pin.slot
			if slot < 2 {
				page = slot
			}
		}
		if err := k.add(IntegrityManifestPageMismatch, "", integrityPage(page), nil, "the commit manifest no longer validates"); err != nil {
			return err
		}
	}
	// The key block's finding follows the meta and manifest findings (§3.1).
	if pin.keyBlockBad {
		detail := fmt.Sprintf("the key-block copy at page %d is not the copy this owner holds", pin.keyBlockPage)
		return k.add(IntegrityKeyBlockMismatch, "", integrityPage(pin.keyBlockPage), nil, detail)
	}
	return nil
}

// integrityMaxTreeDepth bounds a tree walk (spec/design/integrity-check.md §5.2): the root is at depth
// 0, and a page reached at this depth or deeper is reported page_corrupt without being read.
const integrityMaxTreeDepth = 256

// errIntegrityTruncated ends a check whose next finding would pass max_findings (§4).
var errIntegrityTruncated = errors.New("integrity check truncated")

// integrityChecker is one check in progress.
type integrityChecker struct {
	ctx    context.Context
	db     string
	full   bool
	max    int // 0 = no limit
	snap   *snapshot
	paging *sharedPaging
	// remap is the checked generation's remap list (remap.go).
	remap *remapState
	gen   integrityGeneration
	pcap  pageCap
	first uint32
	// reached is the reachability bitmap over [0, page_count); reachedN its population.
	reached  []uint64
	reachedN uint64
	// damaged is set once any tree (or the catalog) was unreadable: live_count_mismatch is then not
	// reported (§5.2).
	damaged bool
	// gistRoots is each GiST index's R-tree root from the stored catalog; gistKnown is false when the
	// catalog could not be decoded.
	gistRoots map[string]pageRef
	gistKnown bool
	// freeChain is the free-list chain pages read and verified so far; they count toward pages.
	freeChain uint64
	report    IntegrityReport
	// eng is the transient engine index agreement resolves and evaluates definitions through.
	eng *engine
	// constraints runs the constraint stage (§3.4, §4 step 3).
	constraints bool
	// tableUnreadable records, per table, that its tree left rows unread; indexClean, per index, that
	// its structural walk reported nothing. The constraint stage's skips read both (§3.5).
	tableUnreadable map[string]bool
	indexClean      map[string]bool
}

func newIntegrityChecker(ctx context.Context, db string, opts IntegrityCheckOptions, snap *snapshot, paging *sharedPaging, remap *remapState, gen integrityGeneration) *integrityChecker {
	max := opts.MaxFindings
	switch {
	case max == 0:
		max = defaultIntegrityMaxFindings
	case max < 0:
		max = 0
	}
	pcap := paging.cap()
	return &integrityChecker{
		ctx:     ctx,
		db:      db,
		full:    opts.Level != IntegrityQuick,
		max:     max,
		snap:    snap,
		remap:   remap, // remap.go; a re-read generation replaces it with its meta's own
		paging:  paging,
		gen:     gen,
		pcap:    pcap,
		first:   pcap.firstBody(),
		reached: make([]uint64, (uint64(gen.meta.pageCount)+63)/64),

		constraints:     opts.Constraints,
		tableUnreadable: map[string]bool{},
		indexClean:      map[string]bool{},
	}
}

// run runs the check after generation (the live caller's meta re-verification, or nil) and returns
// the report. A truncated check reports pages and rows as counted when it stopped.
func (k *integrityChecker) run(generation func() error) (IntegrityReport, error) {
	k.report.Findings = []IntegrityFinding{}
	k.report.Skipped = []IntegritySkip{}
	err := func() error {
		if generation != nil {
			if err := generation(); err != nil {
				return err
			}
		}
		if err := k.checkCatalogTree(); err != nil {
			return err
		}
		for _, sq := range k.snap.sequencesSorted() {
			if sq.LastValue < sq.MinValue || sq.LastValue > sq.MaxValue {
				detail := fmt.Sprintf("value %d outside [%d, %d]", sq.LastValue, sq.MinValue, sq.MaxValue)
				if err := k.add(IntegritySequenceOutOfRange, sq.Name, nil, nil, detail); err != nil {
					return err
				}
			}
		}
		names := make([]string, 0, len(k.snap.tables))
		for name := range k.snap.tables {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if err := k.checkTable(name); err != nil {
				return err
			}
		}
		if k.constraints {
			for _, name := range names {
				if err := k.checkConstraints(name); err != nil {
					return err
				}
			}
		}
		if err := k.checkFreeList(); err != nil {
			return err
		}
		if k.gen.file && !k.damaged && uint64(k.gen.meta.livePages) != k.reachedN {
			detail := fmt.Sprintf("meta records %d live pages, %d are reachable", k.gen.meta.livePages, k.reachedN)
			return k.add(IntegrityLiveCountMismatch, "", nil, nil, detail)
		}
		return nil
	}()
	if err != nil && !errors.Is(err, errIntegrityTruncated) {
		return IntegrityReport{}, err
	}
	k.report.Pages = k.reachedN + k.freeChain
	return k.report, nil
}

func integrityPage(p uint32) *uint32 { return &p }

// add records a finding, or ends the check (errIntegrityTruncated) when the limit is reached.
func (k *integrityChecker) add(kind IntegrityKind, object string, page *uint32, key []byte, detail string) error {
	if k.max > 0 && len(k.report.Findings) == k.max {
		k.report.Truncated = true
		return errIntegrityTruncated
	}
	if key != nil {
		key = append([]byte{}, key...)
	}
	k.report.Findings = append(k.report.Findings, IntegrityFinding{Kind: kind, Database: k.db, Object: object, Page: page, Key: key, Detail: detail})
	return nil
}

func (k *integrityChecker) skip(object string, reason IntegritySkipReason) {
	k.report.Skipped = append(k.report.Skipped, IntegritySkip{Object: object, Reason: reason})
}

func (k *integrityChecker) poll() error {
	if k.ctx.Err() != nil {
		return errIntegrityCanceled()
	}
	return nil
}

func (k *integrityChecker) inRange(p uint32) bool { return p >= k.first && p < k.gen.meta.pageCount }

func (k *integrityChecker) isReached(p uint32) bool {
	return p < k.gen.meta.pageCount && k.reached[p/64]&(1<<(p%64)) != 0
}

// mark records an in-range page as reached; false when it already was.
func (k *integrityChecker) mark(p uint32) bool {
	if k.isReached(p) {
		return false
	}
	k.reached[p/64] |= 1 << (p % 64)
	k.reachedN++
	return true
}

// reach records page as reached by object's walk, or reports why the walk must not read it (§3.2):
// out of the body range, or already reached.
func (k *integrityChecker) reach(object string, page uint32) (bool, error) {
	if !k.inRange(page) {
		detail := fmt.Sprintf("page %d outside [%d, %d)", page, k.first, k.gen.meta.pageCount)
		return false, k.add(IntegrityPageOutOfRange, object, integrityPage(page), nil, detail)
	}
	if !k.mark(page) {
		return false, k.add(IntegrityPageReachedTwice, object, integrityPage(page), nil, fmt.Sprintf("page %d is already part of the database", page))
	}
	return true, nil
}

// isCorruption reports whether err is a statement about the bytes (XX001), which the check reports as
// a finding, rather than a failure to read them.
func isCorruption(err error) bool {
	var ee *EngineError
	return errors.As(err, &ee) && ee.State == DataCorrupted
}

// read reads and verifies the page ref names. A page that fails verification is returned as corrupt
// (a finding for the caller); any other error ends the check.
func (k *integrityChecker) read(ref pageRef) (pg page, corrupt error, err error) {
	if err := k.poll(); err != nil {
		return page{}, nil, err
	}
	block, err := k.paging.readBody(ref)
	if err == nil {
		pg, err = parsePage(block)
	}
	if err != nil {
		if isCorruption(err) {
			return page{}, err, nil
		}
		return page{}, nil, err
	}
	return pg, nil, nil
}

// --- the catalog (§3.1) ------------------------------------------------------------------------

// catTreeTable is the catalog tree's shape for the integrity check's structural walk: one value
// column and no primary-key columns, so each body is decoded (reaching its overflow chain) and no key
// is re-derived from it.
var catTreeTable = &catTable{Columns: []catColumn{{Name: "body"}}}

// checkCatalogTree checks the generation's catalog (§3.1): it walks the catalog tree (its pages
// reached first, §3.2), takes each GiST index's root from its table's state entry, and compares the stored entries with the
// encoding of the snapshot's catalog.
func (k *integrityChecker) checkCatalogTree() error {
	root := pageRef{page: k.gen.meta.rootPage, tag: k.gen.meta.rootTag}
	k.gistRoots = map[string]pageRef{}
	var stored []catEntry
	if root.page != 0 {
		walk := &integrityTree{k: k, object: "", colTypes: catColTypes, table: catTreeTable, leafDepth: -1, readable: true, catalog: true}
		rows := k.report.Rows
		if err := walk.visit(root, 0, nil, nil); err != nil {
			return err
		}
		k.report.Rows = rows // catalog entries are not table rows
		if !walk.readable || walk.badRow {
			k.damaged = true
			return nil
		}
		malformed := false
		if err := k.scanRows(root, catColTypes, 0, func(key []byte, row storedRow) error {
			if len(row) != 1 || !row[0].isBytea() {
				malformed = true
				return nil
			}
			stored = append(stored, catEntry{key: append([]byte(nil), key...), body: []byte(row[0].str())})
			return nil
		}); err != nil {
			return err
		}
		if malformed {
			k.damaged = true
			return k.add(IntegrityCatalogPageCorrupt, "", integrityPage(root.page), nil, "a catalog tree entry is not a byte string")
		}
	}
	storedState := map[string]catTableState{}
	for _, e := range stored {
		if len(e.key) > 0 && e.key[0] == catGroupState {
			st, err := decodeCatState(e.body, k.pcap)
			if err != nil {
				k.damaged = true
				return k.add(IntegrityCatalogPageCorrupt, "", integrityPage(root.page), nil, err.Error())
			}
			storedState[string(e.key)] = st
		}
	}
	keys := make([]string, 0, len(k.snap.tables))
	for name := range k.snap.tables {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	state := make(map[string]string, len(keys))
	for _, name := range keys {
		var tableRoot pageRef
		if r := k.snap.stores[name].treeRoot(); r != nil {
			tableRoot = r.ref()
		}
		have := storedState[string(catKey(catGroupState, name))]
		var indexRoots []pageRef
		for j, idx := range k.snap.tables[name].Indexes {
			var r pageRef
			if idx.Kind == indexGist {
				if j < len(have.indexRoots) {
					r = have.indexRoots[j]
				}
				k.gistRoots[idx.Name] = r
			} else if ist := k.snap.indexStores[idx.Name]; ist != nil {
				if n := ist.treeRoot(); n != nil {
					r = n.ref()
				}
			}
			indexRoots = append(indexRoots, r)
		}
		rowCount, _ := k.snap.stores[name].Count()
		state[name] = string(catStateBody(tableRoot, rowCount, indexRoots, k.pcap))
	}
	k.gistKnown = true
	want, err := k.snap.catAllEntries(keys, state, k.snap.symRefs(keys), k.pcap)
	if err != nil {
		if isCorruption(err) {
			return k.add(IntegrityCatalogMismatch, "", integrityPage(root.page), nil, err.Error())
		}
		return err
	}
	if len(catDiff(stored, want)) != 0 {
		return k.add(IntegrityCatalogMismatch, "", integrityPage(root.page), nil, "the stored catalog tree is not the encoding of the catalog")
	}
	return nil
}

// --- trees (§3.2) and index agreement (§3.4) -----------------------------------------------------

// checkTable walks table name's tree, checks its row count, then each of its indexes in name order:
// structure, then agreement under the full level.
func (k *integrityChecker) checkTable(name string) error {
	table := k.snap.tables[name]
	store := k.snap.stores[name]
	colls := make([]*compiledCollation, len(table.Columns))
	for i, c := range table.Columns {
		if c.Collation != "" {
			colls[i] = k.snap.resolveCollation(c.Collation)
		}
	}
	var root pageRef
	if r := store.treeRoot(); r != nil {
		root = r.ref()
	}
	// PROTOTYPE (leaf_sym.go): the table's symbol-table chain is reachable. Its content was checked
	// when the store loaded it.
	if store.symChain.page != 0 {
		pages, err := chainPages(store.symChain, int(store.symChainLen), k.paging.readBody, k.pcap)
		if err != nil && !isCorruption(err) {
			return err
		}
		for _, p := range pages {
			if k.inRange(p) {
				k.mark(p)
			}
		}
	}
	walk := &integrityTree{k: k, object: name, colTypes: store.colTypes, table: table, colls: colls, leafDepth: -1, readable: true}
	if root.page != 0 {
		if err := walk.visit(root, 0, nil, nil); err != nil {
			return err
		}
	}
	tableDamaged := !walk.readable || walk.badRow
	if count, known := store.Count(); !tableDamaged && known && uint64(count) != walk.records {
		detail := fmt.Sprintf("catalog records %d rows, the tree holds %d", count, walk.records)
		if err := k.add(IntegrityRowCountMismatch, name, nil, nil, detail); err != nil {
			return err
		}
	}
	k.damaged = k.damaged || tableDamaged
	k.tableUnreadable[name] = tableDamaged
	indexes := append([]indexDef(nil), table.Indexes...)
	sort.Slice(indexes, func(a, b int) bool { return indexes[a].Name < indexes[b].Name })
	for _, def := range indexes {
		if err := k.checkIndex(table, store, colls, root, tableDamaged, def); err != nil {
			return err
		}
	}
	return nil
}

func (k *integrityChecker) checkIndex(table *catTable, store *tableStore, colls []*compiledCollation, tableRoot pageRef, tableDamaged bool, def indexDef) error {
	// An index whose walk reported anything, even an order or bounds finding that leaves it readable,
	// is not checked for agreement: its own lookups cannot be trusted to find what it holds (§5.2).
	before := len(k.report.Findings)
	readable := true
	var entries uint64
	var gistOps []gistOpclass
	if def.Kind == indexGist {
		gistOps = def.gistOps(table.Columns)
		walk := &integrityGist{k: k, object: def.Name, ops: gistOps, leafDepth: -1, readable: true}
		if !k.gistKnown {
			walk.readable = false
		} else if root := k.gistRoots[def.Name]; root.page != 0 {
			if err := walk.visit(root, 0, nil); err != nil {
				return err
			}
		}
		readable, entries = walk.readable, walk.entries
	} else {
		var root pageRef
		if ist := k.snap.indexStores[def.Name]; ist != nil {
			if r := ist.treeRoot(); r != nil {
				root = r.ref()
			}
		}
		walk := &integrityTree{k: k, object: def.Name, gin: def.Kind == indexGin, leafDepth: -1, readable: true}
		if root.page != 0 {
			if err := walk.visit(root, 0, nil, nil); err != nil {
				return err
			}
		}
		readable, entries = walk.readable, walk.records
		if walk.gin {
			entries = walk.postings
		}
	}
	k.damaged = k.damaged || !readable
	k.indexClean[def.Name] = readable && len(k.report.Findings) == before
	if !k.full {
		return nil
	}
	// The definition and environment skips come first, decided before any row is read (§3.5).
	rindex, reason, err := k.resolveForAgreement(table, def)
	if err != nil {
		return err
	}
	if reason != "" {
		k.skip(def.Name, reason)
		return nil
	}
	if tableDamaged {
		k.skip(def.Name, IntegritySkipTableUnreadable)
		return nil
	}
	if !readable || len(k.report.Findings) != before {
		k.skip(def.Name, IntegritySkipIndexUnreadable)
		return nil
	}
	ist := k.snap.indexStores[def.Name]
	if ist == nil && def.Kind != indexGist {
		return newError(DataCorrupted, "index "+def.Name+" has no store")
	}
	eng := k.engine()
	env := eng.indexMaintEnv()
	var found uint64
	err = k.scanRows(tableRoot, store.colTypes, 0, func(key []byte, row storedRow) error {
		// Each row's derivation is one maintenance evaluation, with its own scalar allowance as the
		// write that stored it had (unmetered otherwise: §5.4).
		eng.session.resetStatementMemory()
		eks, err := indexEntryKeys(table.Columns, store.colTypes, colls, &rindex, key, row, env)
		if err != nil {
			var ee *EngineError
			if !errors.As(err, &ee) {
				return err
			}
			return k.add(IntegrityIndexEntryError, def.Name, nil, key, err.Error())
		}
		if def.Kind == indexGin {
			// Entry order is the terms' byte order, column tag included (§3.4).
			n := len(key)
			sort.SliceStable(eks, func(a, b int) bool {
				return bytes.Compare(eks[a][:len(eks[a])-n], eks[b][:len(eks[b])-n]) < 0
			})
		}
		for _, ek := range eks {
			var ok bool
			var err error
			switch def.Kind {
			case indexGin:
				ok, err = k.ginHolds(ist, ek[:len(ek)-len(key)], key)
			case indexGist:
				ok, err = k.gistHolds(gistOps, k.gistRoots[def.Name], ek[:len(ek)-len(key)], key)
			default:
				_, ok, err = ist.Get(ek)
			}
			if err != nil {
				return err
			}
			if ok {
				found++
			} else if err := k.add(IntegrityIndexEntryMissing, def.Name, nil, key, "no entry for the row"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if entries != found {
		detail := fmt.Sprintf("index holds %d entries, %d derive from rows", entries, found)
		return k.add(IntegrityIndexEntryCountMismatch, def.Name, nil, nil, detail)
	}
	return nil
}

// engine is the transient read engine the agreement pass resolves and evaluates index definitions
// through: the pinned snapshot in the handle's environment, with a fresh default session (no cost
// ceiling — the check is unmetered).
func (k *integrityChecker) engine() *engine {
	if k.eng == nil {
		k.eng = &engine{committed: k.snap, pageSize: k.paging.pgr.pageSize, session: newSession(k.snap.env)}
	}
	return k.eng
}

// resolveForAgreement resolves def as the write path does for maintenance, or names the skip that
// prevents its agreement check (§3.5), in the registered order: its stored text does not parse; a host
// function it pinned is not registered at that component and version; a collation or time zone it
// depends on is not loaded or is at another version.
func (k *integrityChecker) resolveForAgreement(table *catTable, def indexDef) (resolvedIndex, IntegritySkipReason, error) {
	if def.unparsed() {
		return resolvedIndex{}, IntegritySkipUnparsableDefinition, nil
	}
	env := k.snap.env
	for _, dep := range def.HostDeps {
		id, ok := env.hosts.resolveDep(dep)
		if !ok || !hostDepMatches(env.hosts.function(id), []hostFuncDep{dep}) {
			return resolvedIndex{}, IntegritySkipMissingHostFunction, nil
		}
	}
	if verifyIndexTimezoneDeps(def.TimezoneDeps, env) != nil {
		return resolvedIndex{}, IntegritySkipMissingLoadedData, nil
	}
	// A GiST index over a host type whose opclass this environment does not provide: its entries
	// cannot be derived (host-types.md §9).
	if def.Kind == indexGist && !gistOpsUsable(def.gistOps(table.Columns)) {
		return resolvedIndex{}, IntegritySkipMissingHostType, nil
	}
	// Nor from a host opclass other than the one that built them (builtin-registration.md §7 step 7c).
	if verifyOpclassDeps(table, &def) != nil {
		return resolvedIndex{}, IntegritySkipMissingHostType, nil
	}
	// Nor can a key over a custom-key host type whose key code is not registered (host-types.md §2.3, §9).
	for _, c := range def.columnOrdinals() {
		if c >= 0 && c < len(table.Columns) && table.Columns[c].Type.customKeyUnavailable() {
			return resolvedIndex{}, IntegritySkipMissingHostType, nil
		}
	}
	rindex, err := k.engine().resolveIndex(table, def)
	if err != nil {
		var ee *EngineError
		if !errors.As(err, &ee) {
			return resolvedIndex{}, "", err
		}
		switch ee.State {
		case UnparsableStoredDefinition:
			return resolvedIndex{}, IntegritySkipUnparsableDefinition, nil
		case UndefinedFunction:
			return resolvedIndex{}, IntegritySkipMissingHostFunction, nil
		case CollationVersionMismatch:
			return resolvedIndex{}, IntegritySkipMissingLoadedData, nil
		}
		return resolvedIndex{}, "", err
	}
	// The collations the index's keys encode under or its expressions compare with: a key column's,
	// an expression key's derived collation, and every column an expression or the predicate reads.
	unavailable := k.collationUnavailable
	refs := func(node *rExpr) bool { return k.readsUnavailableCollation(table, node) }
	for _, key := range rindex.Keys {
		if key.Expr == nil {
			if unavailable(table.Columns[key.Col].Collation) {
				return resolvedIndex{}, IntegritySkipMissingLoadedData, nil
			}
			continue
		}
		if (key.Coll != nil && unavailable(key.Coll.Name)) || refs(key.Expr) {
			return resolvedIndex{}, IntegritySkipMissingLoadedData, nil
		}
	}
	if refs(rindex.Predicate) {
		return resolvedIndex{}, IntegritySkipMissingLoadedData, nil
	}
	return rindex, "", nil
}

// collationUnavailable reports whether the named collation (non-empty) is not loaded, or is loaded at
// another version than the catalog pins (§3.5 missing_loaded_data).
func (k *integrityChecker) collationUnavailable(name string) bool {
	if name == "" {
		return false
	}
	if _, _, _, _, skewed := k.snap.collationSkew(name); skewed {
		return true
	}
	return k.snap.env.collation(name) == nil
}

// readsUnavailableCollation reports whether the resolved expression reads a column of table whose
// collation is unavailable.
func (k *integrityChecker) readsUnavailableCollation(table *catTable, node *rExpr) bool {
	if node == nil {
		return false
	}
	if node.kind == reColumn && node.index < len(table.Columns) && k.collationUnavailable(table.Columns[node.index].Collation) {
		return true
	}
	for _, child := range rexprChildren(node) {
		if k.readsUnavailableCollation(table, child) {
			return true
		}
	}
	return false
}

// ginHolds reports whether the GIN index holds the posting (term, key), found as its maintenance
// finds it (gin.md §4.5): the first run at or after term ‖ key, decoded with the term's length. A run
// that does not decode holds nothing (§3.4).
func (k *integrityChecker) ginHolds(ist *tableStore, term, key []byte) (bool, error) {
	run, err := ginRunAtOrAfter(ist, term, key)
	if err != nil {
		if isCorruption(err) {
			return false, nil
		}
		return false, err
	}
	if run == nil {
		return false, nil
	}
	keys, err := ginDecodeRun(len(term), run)
	if err != nil {
		return false, nil
	}
	_, ok := ginSearchKeys(keys, key)
	return ok, nil
}

// gistHolds reports whether the GiST R-tree rooted at root holds the leaf entry (boundBytes, key):
// it descends into every child whose bound contains the derived bound (§3.4).
func (k *integrityChecker) gistHolds(ops []gistOpclass, root pageRef, boundBytes, key []byte) (bool, error) {
	if root.page == 0 {
		return false, nil
	}
	pos := 0
	bound, err := readBoundTuple(ops, boundBytes, &pos)
	if err != nil || pos != len(boundBytes) {
		return false, nil
	}
	return k.gistSearch(ops, root, bound, boundBytes, key, 0)
}

func (k *integrityChecker) gistSearch(ops []gistOpclass, ref pageRef, bound []gistBound, boundBytes, key []byte, depth int) (bool, error) {
	if depth >= integrityMaxTreeDepth {
		return false, nil
	}
	pg, bad, err := k.read(ref)
	if err != nil || bad != nil {
		return false, err
	}
	items, known, bad := parseIntegrityGist(pg, k.pcap, ops)
	if bad != nil || !known {
		return false, nil
	}
	for _, it := range items {
		if pg.pageType == pageGistLeaf {
			if bytes.Equal(it.raw, boundBytes) && bytes.Equal(it.skey, key) {
				return true, nil
			}
			continue
		}
		if !nativeGistBoundsContain(it.bound, bound) {
			continue
		}
		ok, err := k.gistSearch(ops, it.child, bound, boundBytes, key, depth+1)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// integrityTree walks one B+tree depth-first in child order (format.md *Interior node*), checking
// page verification, node types, uniform leaf depth, strict key order within a node, and that every
// key lies in the bounds its parent's separators give it; for a table, it decodes and checks every
// row (§3.2).
type integrityTree struct {
	k        *integrityChecker
	object   string
	colTypes []colType
	table    *catTable // nil for an index
	colls    []*compiledCollation
	// leafDepth is the depth of the first leaf, -1 before it.
	leafDepth int
	// readable is cleared when part of the tree could not be read; badRow when a row stopped at a
	// value finding (§5.2).
	readable bool
	badRow   bool
	// records is the leaf records the walk read.
	records uint64
	// gin marks a GIN index, whose records are posting runs; postings counts them from the runs'
	// tails (§3.2).
	gin      bool
	postings uint64
	// catalog marks the catalog tree, whose damaged pages are reported
	// as catalog pages.
	catalog bool
}

// pageKind is the finding kind of a damaged page of this tree.
func (w *integrityTree) pageKind() IntegrityKind {
	if w.catalog {
		return IntegrityCatalogPageCorrupt
	}
	return IntegrityPageCorrupt
}

func (w *integrityTree) corrupt(page uint32, detail string) error {
	w.readable = false
	return w.k.add(w.pageKind(), w.object, integrityPage(page), nil, detail)
}

func (w *integrityTree) visit(ref pageRef, depth int, lo, hi []byte) error {
	ok, err := w.k.reach(w.object, ref.page)
	if err != nil || !ok {
		w.readable = w.readable && ok
		return err
	}
	if depth >= integrityMaxTreeDepth {
		// Reached, then reported without being read (§5.2).
		w.readable = false
		return w.k.add(w.pageKind(), w.object, integrityPage(ref.page), nil, "tree deeper than any valid tree")
	}
	pg, bad, err := w.k.read(ref)
	if err != nil {
		return err
	}
	if bad != nil {
		return w.corrupt(ref.page, bad.Error())
	}
	switch pg.pageType {
	case pageInterior:
		children, seps, err := parseIntegrityInterior(pg, w.k.pcap)
		if err == nil {
			err = w.k.remap.resolve(ref.page, children) // remap.go
		}
		if err != nil {
			return w.corrupt(ref.page, err.Error())
		}
		if err := w.checkKeys(ref.page, seps, lo, hi); err != nil {
			return err
		}
		for i, child := range children {
			clo, chi := lo, hi
			if i > 0 {
				clo = seps[i-1]
			}
			if i < len(seps) {
				chi = seps[i]
			}
			if err := w.visit(child, depth+1, clo, chi); err != nil {
				return err
			}
		}
		return nil
	case pageLeaf:
		if w.leafDepth < 0 {
			w.leafDepth = depth
		} else if depth != w.leafDepth {
			detail := fmt.Sprintf("leaf at depth %d, others at %d", depth, w.leafDepth)
			if err := w.k.add(IntegrityTreeDepthUneven, w.object, integrityPage(ref.page), nil, detail); err != nil {
				return err
			}
		}
		n := int(pg.itemCount)
		leaf, err := parsePaxLeaf(pg.payload, n, w.colTypes)
		if err != nil {
			return w.corrupt(ref.page, err.Error())
		}
		keys := make([][]byte, n)
		for i := range keys {
			keys[i] = leaf.key(i)
		}
		if err := w.checkKeys(ref.page, keys, lo, hi); err != nil {
			return err
		}
		if !w.catalog && !leafCanonical(leaf, keys, w.colTypes) {
			if err := w.k.add(IntegrityLeafNotCanonical, w.object, integrityPage(ref.page), nil, "the leaf is not the writer's encoding of its keys and values"); err != nil {
				return err
			}
		}
		if w.gin {
			var postings uint64
			for _, key := range keys {
				c, err := ginRunPostings(key)
				if err != nil {
					return w.corrupt(ref.page, err.Error())
				}
				postings += c
			}
			w.postings += postings
		}
		w.records += uint64(n)
		if w.table == nil {
			return nil
		}
		for i := 0; i < n; i++ {
			if err := w.checkRow(ref.page, leaf, i, keys[i]); err != nil {
				return err
			}
		}
		return nil
	default:
		w.readable = false
		return w.k.add(IntegrityPageTypeWrong, w.object, integrityPage(ref.page), nil, fmt.Sprintf("page type %d in a B-tree", pg.pageType))
	}
}

// leafCanonical reports whether a parsed leaf is the writer's encoding of its own keys and stored
// values (integrity-check.md §3.2): the content-dependent choices of format.md "Leaf node" — the
// longest key prefix, stored exactly when it saves bytes, and each region's smallest kind — are part
// of the byte contract, which a reader otherwise does not re-derive. The fixed key length is the
// page's own.
func leafCanonical(leaf *paxLeaf, keys [][]byte, colTypes []colType) bool {
	want, err := encodeLeafKeys(leaf.keyLen, keys)
	if err != nil {
		return false
	}
	n, k := len(keys), len(colTypes)
	regions := make([][]byte, k)
	var buf [16]byte
	for c, ty := range colTypes {
		if leaf.regions[c].elided {
			continue
		}
		w, fixed := fixedValueWidth(ty)
		vb := make([][]byte, n)
		nulls := make([]bool, n)
		for i := 0; i < n; i++ {
			if leaf.isNull(c, i) {
				nulls[i] = true
				if fixed {
					vb[i] = make([]byte, w) // a NULL's slot is zero-filled
				}
				continue
			}
			v, err := leaf.value(c, i, &buf)
			if err != nil {
				return false
			}
			vb[i] = append([]byte(nil), v...)
		}
		regions[c] = encodeRegion(ty, n, vb, nulls)
	}
	cur := len(want) + 2*(k+1)
	for c := 0; c <= k; c++ {
		want = append(want, byte(cur>>8), byte(cur))
		if c < k {
			cur += len(regions[c])
		}
	}
	for _, r := range regions {
		want = append(want, r...)
	}
	return len(want) <= len(leaf.payload) && bytes.Equal(leaf.payload[:len(want)], want)
}

// checkKeys reports at most one keys_unordered and one separator_violation for a node's keys: they
// must ascend strictly and lie in [lo, hi) (nil bounds are open).
func (w *integrityTree) checkKeys(page uint32, keys [][]byte, lo, hi []byte) error {
	for i := 1; i < len(keys); i++ {
		if bytes.Compare(keys[i-1], keys[i]) >= 0 {
			if err := w.k.add(IntegrityKeysUnordered, w.object, integrityPage(page), nil, "keys do not ascend strictly"); err != nil {
				return err
			}
			break
		}
	}
	for _, key := range keys {
		if (lo != nil && bytes.Compare(key, lo) < 0) || (hi != nil && bytes.Compare(key, hi) >= 0) {
			return w.k.add(IntegritySeparatorViolation, w.object, integrityPage(page), nil, "a key lies outside the bounds its parent gives it")
		}
	}
	return nil
}

// checkRow decodes record i of a table leaf, stopping at its first value finding, and checks that a
// row of a table with a primary key is stored under its primary-key encoding.
func (w *integrityTree) checkRow(page uint32, leaf *paxLeaf, i int, key []byte) error {
	k := w.k
	k.report.Rows++
	if err := k.poll(); err != nil {
		return err
	}
	row := make(storedRow, len(w.colTypes))
	fetch := func(ref pageRef) ([]byte, error) {
		if !k.inRange(ref.page) {
			return nil, integrityChainStop{kind: IntegrityPageOutOfRange, page: ref.page}
		}
		if !k.mark(ref.page) {
			return nil, integrityChainStop{kind: IntegrityPageReachedTwice, page: ref.page}
		}
		if err := k.poll(); err != nil {
			return nil, integrityChainFatal{err}
		}
		block, err := k.paging.readBody(ref)
		if err != nil && !isCorruption(err) {
			return nil, integrityChainFatal{err}
		}
		return block, err
	}
	for c, ty := range w.colTypes {
		if leaf.isNull(c, i) {
			row[c] = NullValue()
			continue
		}
		var slot [16]byte
		raw, err := leaf.value(c, i, &slot)
		var v Value
		if err == nil {
			v, err = decodeIntegrityValue(ty, raw, fetch, k.pcap)
		}
		if err == nil {
			row[c] = v
			continue
		}
		column := "column " + w.table.Columns[c].Name
		var stop integrityChainStop
		var fatal integrityChainFatal
		switch {
		case errors.As(err, &fatal):
			return fatal.err
		case errors.As(err, &stop):
			w.badRow = true
			return k.add(stop.kind, w.object, integrityPage(stop.page), key, column+": "+stop.Error())
		}
		w.badRow = true
		kind := IntegrityValueUndecodable
		if _, fixed := fixedValueWidth(ty); !fixed && len(raw) > 0 && (raw[0] == tagExternal || raw[0] == tagExternalComp) {
			kind = IntegrityOverflowChainCorrupt
		}
		return k.add(kind, w.object, integrityPage(page), key, column+": "+err.Error())
	}
	if len(w.table.PK) == 0 {
		return nil
	}
	want, err := encodePkKey(w.colTypes, w.table.PK, w.colls, row)
	if err == nil && bytes.Equal(want, key) {
		return nil
	}
	return k.add(IntegrityRowKeyNotPrimaryKey, w.object, integrityPage(page), key, "stored key is not the row's primary-key encoding")
}

// integrityChainStop is an overflow pointer the walk must not follow: out of the body range or
// already reached. The finding names that page and the row.
type integrityChainStop struct {
	kind IntegrityKind
	page uint32
}

func (e integrityChainStop) Error() string {
	if e.kind == IntegrityPageOutOfRange {
		return fmt.Sprintf("page %d out of range", e.page)
	}
	return fmt.Sprintf("page %d reached twice", e.page)
}

// integrityChainFatal carries an error that ends the check (cancellation, I/O) out of a chain read.
type integrityChainFatal struct{ err error }

func (e integrityChainFatal) Error() string { return e.err.Error() }

// decodeIntegrityValue decodes one stored value of a table leaf completely — an inline body, or an
// out-of-line value's chain read through fetch, decompressed and reconstructed — as a read of the
// column would (large-values.md §12–§14). raw is a fixed-width slot (untagged) or a tagged span.
func decodeIntegrityValue(ty colType, raw []byte, fetch func(pageRef) ([]byte, error), pcap pageCap) (Value, error) {
	pos := 0
	if _, fixed := fixedValueWidth(ty); fixed {
		return readInlineBody(ty, raw, &pos, decodeConstruct)
	}
	tag, err := readU8(raw, &pos)
	if err != nil {
		return Value{}, err
	}
	switch tag {
	case 0x00:
		return readInlineBody(ty, raw, &pos, decodeConstruct)
	case tagInlineBare:
		if !stringPayload(ty) {
			return Value{}, newError(DataCorrupted, "bare inline form on a non-string column")
		}
		return valueFromPayload(ty, raw[pos:])
	case 0x01:
		return NullValue(), nil
	case tagExternal, tagExternalComp:
		first, err := readU32(raw, &pos)
		if err != nil {
			return Value{}, err
		}
		stored, err := readU32(raw, &pos)
		if err != nil {
			return Value{}, err
		}
		var rawLen uint32
		if tag == tagExternalComp {
			if rawLen, err = readU32(raw, &pos); err != nil {
				return Value{}, err
			}
		}
		ref, err := readPointerTag(raw, &pos, first, pcap)
		if err != nil {
			return Value{}, err
		}
		var visited []uint32
		payload, err := readOverflowChain(ref, int(stored), fetch, pcap, &visited)
		if err != nil {
			return Value{}, err
		}
		if tag == tagExternalComp {
			if payload, err = lz4Decompress(payload, int(rawLen)); err != nil {
				return Value{}, err
			}
		}
		return valueFromPayload(ty, payload)
	case tagInlineComp:
		rawLen, err := readU32(raw, &pos)
		if err != nil {
			return Value{}, err
		}
		compLen, err := readU16(raw, &pos)
		if err != nil {
			return Value{}, err
		}
		comp, err := take(raw, &pos, int(compLen))
		if err != nil {
			return Value{}, err
		}
		payload, err := lz4Decompress(comp, int(rawLen))
		if err != nil {
			return Value{}, err
		}
		return valueFromPayload(ty, payload)
	default:
		return Value{}, newError(DataCorrupted, "invalid value presence tag")
	}
}

// parseIntegrityInterior parses a B+tree interior: its n+1 child pointers and n separators.
func parseIntegrityInterior(pg page, pcap pageCap) ([]pageRef, [][]byte, error) {
	n := int(pg.itemCount)
	if (pcap.ptr()+4)*n+pcap.ptr() > len(pg.payload) {
		return nil, nil, newError(DataCorrupted, "B-tree interior item count overruns page")
	}
	pos := 0
	children := make([]pageRef, 0, n+1)
	for i := 0; i <= n; i++ {
		cp, err := readPageRef(pg.payload, &pos, pcap)
		if err != nil {
			return nil, nil, err
		}
		children = append(children, cp)
	}
	seps, err := readSeparators(pg.payload, &pos, n)
	if err != nil {
		return nil, nil, err
	}
	return children, seps, nil
}

// scanRows re-walks a table tree the structural walk found readable, in key order, yielding each
// row's storage key and decoded values: index agreement's per-row pass (§3.4). It reaches and reports
// nothing; the pages are immutable while the snapshot is pinned, so a failure here is an error.
func (k *integrityChecker) scanRows(ref pageRef, colTypes []colType, depth int, visit func(key []byte, row storedRow) error) error {
	if ref.page == 0 {
		return nil
	}
	if depth > maxTreeDepth {
		return newError(DataCorrupted, "B-tree deeper than any valid tree")
	}
	if err := k.poll(); err != nil {
		return err
	}
	block, err := k.paging.readBody(ref)
	if err != nil {
		return err
	}
	pg, err := parsePage(block)
	if err != nil {
		return err
	}
	switch pg.pageType {
	case pageInterior:
		children, _, err := parseIntegrityInterior(pg, k.pcap)
		if err == nil {
			err = k.remap.resolve(ref.page, children) // remap.go
		}
		if err != nil {
			return err
		}
		for _, child := range children {
			if err := k.scanRows(child, colTypes, depth+1, visit); err != nil {
				return err
			}
		}
		return nil
	case pageLeaf:
		n := int(pg.itemCount)
		leaf, err := parsePaxLeaf(pg.payload, n, colTypes)
		if err != nil {
			return err
		}
		row := make(storedRow, len(colTypes))
		for i := 0; i < n; i++ {
			if err := k.poll(); err != nil {
				return err
			}
			for c, ty := range colTypes {
				if leaf.isNull(c, i) {
					row[c] = NullValue()
					continue
				}
				var slot [16]byte
				raw, err := leaf.value(c, i, &slot)
				if err != nil {
					return err
				}
				if row[c], err = decodeIntegrityValue(ty, raw, k.paging.readBody, k.pcap); err != nil {
					return err
				}
			}
			if err := visit(leaf.key(i), row); err != nil {
				return err
			}
		}
		return nil
	default:
		return newError(DataCorrupted, "expected a B-tree node page")
	}
}

// ginRunPostings counts a GIN posting run's storage keys from its tail, without the term's length
// (spec/design/integrity-check.md §3.2): the body (its length in the last two bytes, after at least a
// term byte and a `last` byte) parses exactly as varint(shared) ‖ varint(suffix length) ‖ suffix
// triples, each varint at most three bytes, shared + suffix length > 0, the suffix within the body.
// The count is one (the `last` key) plus the triples.
func ginRunPostings(run []byte) (uint64, error) {
	n := len(run)
	if n < 4 {
		return 0, ginRunCorrupt()
	}
	bodyLen := int(binary.BigEndian.Uint16(run[n-2:]))
	if n-2-bodyLen < 2 {
		return 0, ginRunCorrupt()
	}
	body := run[n-2-bodyLen : n-2]
	count := uint64(1)
	for at := 0; at < len(body); {
		shared, err := ginReadVarint(body, &at)
		if err != nil {
			return 0, err
		}
		suffix, err := ginReadVarint(body, &at)
		if err != nil {
			return 0, err
		}
		if at+suffix > len(body) || shared+suffix == 0 {
			return 0, ginRunCorrupt()
		}
		at += suffix
		count++
	}
	return count, nil
}

// integrityGist walks a GiST R-tree (gist.md §4.1) for page verification, node types, uniform leaf
// depth, every bound decoding under the index's opclasses, and each interior bound containing every
// bound in the child it names (spec/design/integrity-check.md §3.2). entries counts its leaf entries.
type integrityGist struct {
	k         *integrityChecker
	object    string
	ops       []gistOpclass
	leafDepth int
	readable  bool
	entries   uint64
}

// visit walks the node ref names; parent is the bound its parent's entry gives it (nil at the root).
func (w *integrityGist) visit(ref pageRef, depth int, parent []gistBound) error {
	ok, err := w.k.reach(w.object, ref.page)
	if err != nil || !ok {
		w.readable = w.readable && ok
		return err
	}
	if depth >= integrityMaxTreeDepth {
		// Reached, then reported without being read (§5.2).
		w.readable = false
		return w.k.add(IntegrityPageCorrupt, w.object, integrityPage(ref.page), nil, "tree deeper than any valid tree")
	}
	pg, bad, err := w.k.read(ref)
	if err != nil {
		return err
	}
	var items []integrityGistItem
	var known bool
	if bad == nil {
		items, known, bad = parseIntegrityGist(pg, w.k.pcap, w.ops)
	}
	if bad != nil {
		w.readable = false
		return w.k.add(IntegrityPageCorrupt, w.object, integrityPage(ref.page), nil, bad.Error())
	}
	if !known {
		w.readable = false
		return w.k.add(IntegrityPageTypeWrong, w.object, integrityPage(ref.page), nil, fmt.Sprintf("page type %d in a GiST tree", pg.pageType))
	}
	leaf := pg.pageType == pageGistLeaf
	if leaf {
		if w.leafDepth < 0 {
			w.leafDepth = depth
		} else if depth != w.leafDepth {
			if err := w.k.add(IntegrityTreeDepthUneven, w.object, integrityPage(ref.page), nil, fmt.Sprintf("leaf at depth %d, others at %d", depth, w.leafDepth)); err != nil {
				return err
			}
		}
	}
	if parent != nil && !validGistChildBounds(parent, items) {
		if err := w.k.add(IntegrityGistBoundsViolation, w.object, integrityPage(ref.page), nil, "a bound lies outside its parent's bound for this page"); err != nil {
			return err
		}
	}
	if leaf {
		w.entries += uint64(len(items))
		return nil
	}
	for _, it := range items {
		if err := w.visit(it.child, depth+1, it.bound); err != nil {
			return err
		}
	}
	return nil
}

// integrityGistItem is one GiST node entry: its bound's bytes and decoded form, and a leaf's storage
// key or an interior's child.
type integrityGistItem struct {
	raw   []byte
	bound []gistBound
	skey  []byte
	child pageRef
}

// parseIntegrityGist parses a GiST node's entries, decoding every bound under ops exactly (trailing
// bytes are a failure); known is false for another page type.
func parseIntegrityGist(pg page, pcap pageCap, ops []gistOpclass) ([]integrityGistItem, bool, error) {
	payload := pg.payload
	pos := 0
	leaf := pg.pageType == pageGistLeaf
	if !leaf && pg.pageType != pageGistInterior {
		return nil, false, nil
	}
	if err := checkGistItemCount(pg.itemCount); err != nil {
		return nil, true, err
	}
	items := make([]integrityGistItem, 0, pg.itemCount)
	for i := uint32(0); i < pg.itemCount; i++ {
		n, err := gistReadU16(payload, &pos)
		if err != nil {
			return nil, true, err
		}
		raw, err := gistTakeBytes(payload, &pos, n)
		if err != nil {
			return nil, true, err
		}
		it := integrityGistItem{raw: raw}
		if ops != nil {
			at := 0
			it.bound, err = readBoundTuple(ops, raw, &at)
			if err != nil {
				return nil, true, err
			}
			if at != len(raw) {
				return nil, true, newError(DataCorrupted, "GiST bound has trailing bytes")
			}
		}
		if leaf {
			sn, err := gistReadU16(payload, &pos)
			if err != nil {
				return nil, true, err
			}
			if it.skey, err = gistTakeBytes(payload, &pos, sn); err != nil {
				return nil, true, err
			}
		} else if it.child, err = readPageRef(payload, &pos, pcap); err != nil {
			return nil, true, err
		}
		if ops != nil && len(items) > 0 {
			prev := items[len(items)-1]
			cmp := gistTupleCmp(prev.bound, it.bound)
			if cmp > 0 || (leaf && cmp == 0 && bytes.Compare(prev.skey, it.skey) >= 0) {
				return nil, true, newError(DataCorrupted, "unordered GiST page entries")
			}
		}
		items = append(items, it)
	}
	return items, true, nil
}

// A writer constructs a host parent bound by folding the child's entries in slot
// order. Replaying that fold works even when a union includes extra information
// such as a merge count. A legacy opaque rewrite can leave an empty interior
// bound, which carries no assertion, and unavailable routines cannot be invoked.
func validGistChildBounds(parent []gistBound, items []integrityGistItem) bool {
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		if !nativeGistBoundsContain(parent, item.bound) {
			return false
		}
	}
	for col, p := range parent {
		if !p.host.usable() || len(p.hb) == 0 {
			continue
		}
		u := items[0].bound[col]
		for _, other := range items[1:] {
			if len(u.hb) == 0 || len(other.bound[col].hb) == 0 {
				u.hb = nil
				break
			}
			u = gistCompUnion(u, other.bound[col])
		}
		if len(u.hb) != 0 && !bytes.Equal(p.hb, u.hb) {
			return false
		}
	}
	return true
}

// nativeGistBoundsContain checks native components. A general host union
// need not be idempotent, so the per-key integrity search descends through
// opaque bounds and the physical walk checks their whole fold instead.
func nativeGistBoundsContain(outer, inner []gistBound) bool {
	for i := range outer {
		a, b := outer[i], inner[i]
		if a.host != nil {
			continue
		}
		if a.rng != nil || b.rng != nil {
			if a.rng == nil || b.rng == nil || !rangeContains(a.rng, b.rng) {
				return false
			}
			continue
		}
		if bytes.Compare(a.smin, b.smin) > 0 || bytes.Compare(b.smax, a.smax) > 0 {
			return false
		}
	}
	return true
}

// --- space accounting (§3.3) ---------------------------------------------------------------------

// checkFreeList checks the generation's free list against the reached pages: a file's persisted chain
// (its pages walked first) and then each entry in list order, or an in-memory domain's RAM list. Each
// chain page read and verified counts toward pages at once (freeChain).
func (k *integrityChecker) checkFreeList() error {
	var entries []uint32
	if k.gen.file {
		inChain := map[uint32]bool{}
		for p := (pageRef{page: k.gen.meta.freeListHead, tag: k.gen.meta.freeListTag}); p.page != 0; {
			if !k.inRange(p.page) || inChain[p.page] {
				if err := k.add(IntegrityFreeListCorrupt, "", integrityPage(p.page), nil, fmt.Sprintf("free-list chain names page %d", p.page)); err != nil {
					return err
				}
				break
			}
			if k.isReached(p.page) {
				if err := k.add(IntegrityFreePageLive, "", integrityPage(p.page), nil, fmt.Sprintf("free-list page %d is reachable", p.page)); err != nil {
					return err
				}
			}
			pg, bad, err := k.read(p)
			if err != nil {
				return err
			}
			var next pageRef
			var content []byte
			if bad == nil {
				if pg.pageType != pageFreelist {
					bad = newError(DataCorrupted, "not a free-list page")
				} else if next, content, bad = chainContent(pg, k.pcap); bad == nil && uint64(pg.itemCount)*4 > uint64(len(content)) {
					bad = newError(DataCorrupted, "invalid free-list count")
				}
			}
			if bad != nil {
				if err := k.add(IntegrityFreeListCorrupt, "", integrityPage(p.page), nil, bad.Error()); err != nil {
					return err
				}
				break
			}
			inChain[p.page] = true
			k.freeChain++
			for i := uint32(0); i < pg.itemCount; i++ {
				at := int(i) * 4
				e := uint32(content[at])<<24 | uint32(content[at+1])<<16 | uint32(content[at+2])<<8 | uint32(content[at+3])
				entries = append(entries, e)
			}
			p = next
		}
	} else {
		entries = k.gen.memFree
	}
	seen := make([]uint64, len(k.reached))
	for _, p := range entries {
		var kind IntegrityKind
		var detail string
		switch {
		case !k.inRange(p):
			kind, detail = IntegrityFreePageOutOfRange, fmt.Sprintf("free page %d outside [%d, %d)", p, k.first, k.gen.meta.pageCount)
		case seen[p/64]&(1<<(p%64)) != 0:
			kind, detail = IntegrityFreePageDuplicate, fmt.Sprintf("free page %d listed twice", p)
		case k.isReached(p):
			kind, detail = IntegrityFreePageLive, fmt.Sprintf("free page %d is reachable", p)
		case k.gen.protected[p]:
			kind, detail = IntegrityFreePageManifestDependency, fmt.Sprintf("free page %d is a dependency of the generation", p)
		}
		if k.inRange(p) {
			seen[p/64] |= 1 << (p % 64)
		}
		if kind != "" {
			if err := k.add(kind, "", integrityPage(p), nil, detail); err != nil {
				return err
			}
		}
	}
	return nil
}
