package jed

// Incremental free-list reclamation (spec/design/incremental-reclaim.md; format.md *Reclamation*).
// Each file commit lists the pages it orphans in its own persisted free list, so dead pages do not wait
// for a reachability rebuild. A never-reopened store (an in-memory database or attachment, a session
// temp domain) follows the same rule with an in-memory list (design doc §10): it has no fallback meta,
// no batch and no persisted chain, so nothing is held and no rebuild runs unless the store was loaded
// from an image that carried leaks.
//
// The rules (design doc §3):
//   - commit T lists its orphans in its own free list, but never reuses them itself: they are
//     reachable from T's fallback meta (T−1);
//   - from T+1 they are reusable, subject to the reader watermark: in memory each listed set keeps its
//     generation (T) until no reader pins a version older than T (incrState.gens);
//   - under synchronous = off an orphan that was written inside the pending batch is in the floor's
//     manifest, so it is held in memory and listed only by the first commit planned with nothing
//     pending (incrState.held); the batch reuse rule (only pages free at the floor) does the rest;
//   - a rare rebuild still runs, triggered by the exact count of unlisted dead pages (incrLeaked).

import (
	"fmt"
	"math"
	"os"
	"sync/atomic"
)

// incrVerify makes every incremental commit check its listed pages against a reachability walk (test
// tooling; expensive). JED_INCR_VERIFY_STRICT=on also fails a commit that leaves a dead page unlisted
// beyond what its lifetime began with.
var incrVerify = os.Getenv("JED_INCR_VERIFY") == "on"

// incrOn is whether file commits reclaim incrementally. The Go-only symbol-table prototype
// (leaf_sym.go) keeps pages off the free list by rules of its own, so under it the commit falls back
// to the compact_growth rebuild.
//
// Deferred interiors (format v53, remap.go) run alongside this rule: its retained interiors are
// withheld from the list the way the batch's pages are (incrementalWrite.retainedIDs). Its entries,
// keyed by (parent page, slot), die in the commit that orphans their parent, so they hold no page off
// the list (deferred-interior.md §9.5) -- the held set the earlier global keying needed, and the bug
// it caused (§8.3), are gone.
func incrOn() bool { return !leafSym && !leafSymCol }

// reclaimWalks counts reachability rebuilds of the free list, file and in-memory (test observability).
var reclaimWalks atomic.Uint64

// incrState is a file storage's incremental-reclamation state. Nothing in it is persisted: it is
// rebuilt at open from what the load reads anyway, and its loss (a role change, a foreign commit)
// only leaks pages until the leak-triggered rebuild.
type incrState struct {
	// known is whether manifest names the committed state's manifest-overflow
	// pages. A page client's commit leaves them unknown to the owner.
	known    bool
	manifest []uint32
	// manifestCount is how many manifest-overflow pages the committed meta names (known or not).
	manifestCount uint32
	// gens is the free pages listed since the base generation (storage.freeGenTxid), oldest first,
	// each tagged with the version from which it is dead.
	gens []freeGen
	// held is the orphans written inside the pending relaxed batch (validated-cow.md §4), sorted.
	held []uint32
	// tolerated is the unlisted dead pages the state started with (a reopen loses the held pages and a
	// one-entry list; a page client's commit leaks its orphans); incrCheck's strict mode allows them.
	tolerated     int
	unknownBefore bool
	// tree is the tree and overflow orphans of the commit being planned (admitFile computes them with
	// the live-page delta).
	tree []uint32
}

// incrPlan is what planValidatedCommit needs of an incremental commit: the orphans to list (never
// reused by this commit) and whether the leak trigger fires.
type incrPlan struct {
	listed []uint32
	due    bool
}

type freeGen struct {
	txid  uint64
	pages []uint32 // sorted
}

// incrActive is whether this storage's commits reclaim incrementally: a file's owner (or alone
// process). A page client's commit is planned against its owner's free list and leaves orphans
// unlisted, like a rebuild-mode commit.
func (st *storage) incrActive() bool {
	if !incrOn() || st.path == "" || st.serviceClient {
		return false
	}
	if st.incr == nil {
		st.incr = &incrState{}
	}
	return true
}

// incrMemory is whether this never-reopened store (an in-memory database or attachment, a session temp
// domain, in RAM or spilled) lists each commit's orphans (incremental-reclaim.md §10). Under the Go-only
// symbol-table prototype it falls back to the periodic rebuild (maybeCompact), like a file.
func (st *storage) incrMemory() bool {
	if !incrOn() || st.path != "" || st.serviceClient {
		return false
	}
	if st.incr == nil {
		st.incr = &incrState{known: true}
	}
	return true
}

// memReclaim is what an in-memory commit's plan records for its adoption: the live count it
// publishes, the orphans it lists (never reused by this commit: they are pages of the still-committed
// root), and whether the leak trigger was due before the commit.
type memReclaim struct {
	live   liveCount
	listed []uint32
	due    bool
}

// incrMergeBudget merges the generations the commit's reader watermark allows: by version where the
// domain knows its oldest reader (main), and all of them or none for an attachment, whose commits a
// reader's version does not order: all when the handle has no live reader (attachmentQuiet).
func (st *storage) incrMergeBudget(budget *budgetCtx) {
	switch {
	case budget == nil || !st.incrMemory():
	case budget.oldestKnown:
		st.incrMerge(budget.oldest)
	case budget.canCompact:
		st.incrMerge(math.MaxUint64)
	}
}

// incrPlanMemory computes what in-memory commit write orphans, before any page is written: the tree
// and overflow pages of prev (the committed snapshot; nil when the domain has none) outside the
// subtrees write shares with it, the body pages of a fresh domain's empty image (st.initial), and, for
// a store loaded from an image, that image's free-list chain and manifest pages.
func (st *storage) incrPlanMemory(write incrementalWrite, prev *snapshot) (*memReclaim, error) {
	in := st.incr
	m := &memReclaim{due: st.incrDue()}
	in.tree = nil
	live := int64(st.live.live) + int64(len(write.pages))
	if prev != nil {
		ids, err := orphanedTreePageIDs(prev, write.kept, write.sharedChains, st.paging, st.paging.cap())
		if err != nil {
			return nil, err
		}
		in.tree = ids
	}
	in.tree = append(in.tree, st.initial...)
	live -= int64(len(in.tree))
	if live < 0 || live > math.MaxUint32 {
		in.tree = nil
		return nil, newError(DataCorrupted, "live page count out of range")
	}
	m.live = liveCount{live: uint32(live)}
	m.listed = st.incrOrphanPages(write, true)
	in.tree = nil
	// A healthy store orphans each page once, and none that its free list holds. A store loaded from
	// a corrupt image can do either (a page with two referrers, a free list that names a live page):
	// fail closed here, before anything is written, rather than at adoption.
	for i := 1; i < len(m.listed); i++ {
		if m.listed[i] == m.listed[i-1] {
			return nil, newError(DataCorrupted, "a page is referenced twice")
		}
	}
	for i, j := 0, 0; i < len(m.listed) && j < len(st.freePages); {
		switch {
		case m.listed[i] < st.freePages[j]:
			i++
		case m.listed[i] > st.freePages[j]:
			j++
		default:
			return nil, newError(DataCorrupted, "a referenced page is on the free list")
		}
	}
	return m, nil
}

// incrAdoptMemory adopts an in-memory commit's reclamation once its root is committed: the orphans
// join the free list as the generation of snap's version, reusable from the next commit under the
// reader watermark. A store loaded from an image may hold dead pages no list names; the file's leak
// trigger rebuilds the list for them (canReclaim: no reader pins an older version).
func (st *storage) incrAdoptMemory(snap *snapshot, staged stagedCommit, canReclaim bool) error {
	in, m := st.incr, staged.mem
	st.freePages, st.freeChain = mergeSortedU32(staged.freeRemaining, m.listed), nil
	if len(m.listed) > 0 {
		in.gens = append(in.gens, freeGen{txid: snap.txid, pages: m.listed})
	}
	in.manifest, in.manifestCount, in.known, in.held = nil, 0, true, nil
	st.initial = nil
	st.live = m.live
	if m.due && canReclaim {
		reached, err := st.rebuildFreeList(snap, staged.written)
		if err != nil {
			return err
		}
		in.gens, in.tolerated = nil, 0
		st.live = liveCount{live: uint32(reached)}
	}
	if incrVerify {
		if err := st.incrCheckMemory(snap); err != nil {
			panic(err.Error())
		}
	}
	return nil
}

// incrCheckMemory checks the invariant of an in-memory store after a commit adopted snap
// (incremental-reclaim.md §10.4): every body page below the high-water is reachable from the committed
// root or on the free list, none is both, and the live count is the reachable count. A store loaded
// from an image keeps the leaks it began with (tolerated) until a rebuild. Run after every commit
// under JED_INCR_VERIFY, and by the simulator on a session's temp domain (simulation-testing.md §8.3).
func (st *storage) incrCheckMemory(snap *snapshot) error {
	reached, err := snap.reachablePages(st.paging, nil)
	if err != nil {
		return nil // an injected read fault: the check cannot run
	}
	// Before its first commit a fresh scratch domain still counts its empty image's pages as live.
	for _, p := range st.initial {
		reached[p] = true
	}
	free := make(map[uint32]bool, len(st.freePages))
	for _, p := range st.freePages {
		if reached[p] {
			return fmt.Errorf("incremental reclaim: listed page %d is live at txid %d", p, snap.txid)
		}
		free[p] = true
	}
	var leaked []uint32
	for p := st.paging.cap().firstBody(); p < st.pageCount; p++ {
		if !reached[p] && !free[p] {
			leaked = append(leaked, p)
		}
	}
	if len(leaked) != st.incr.tolerated || uint32(len(reached)) != st.live.live {
		return fmt.Errorf("incremental reclaim: in-memory txid %d has %d dead pages unlisted (%d expected) %v; %d reachable, live count %d",
			snap.txid, len(leaked), st.incr.tolerated, leaked[:min(len(leaked), 20)], len(reached), st.live.live)
	}
	return nil
}

// incrMerge folds every generation no reader can still observe into the base generation.
func (st *storage) incrMerge(oldest uint64) {
	in := st.incr
	n := 0
	for n < len(in.gens) && in.gens[n].txid <= oldest {
		st.freeGenTxid = max(st.freeGenTxid, in.gens[n].txid)
		n++
	}
	if n > 0 {
		in.gens = append(in.gens[:0:0], in.gens[n:]...)
	}
}

// incrNewer is the listed pages a reader may still observe: those of the unmerged generations.
func (st *storage) incrNewer() map[uint32]bool {
	if len(st.incr.gens) == 0 {
		return nil
	}
	newer := map[uint32]bool{}
	for _, g := range st.incr.gens {
		for _, p := range g.pages {
			newer[p] = true
		}
	}
	return newer
}

// excludeNewer narrows a reuse restriction (nil: every free page) by the newer generations.
func excludeNewer(allowed, newer map[uint32]bool, free []uint32) map[uint32]bool {
	out := make(map[uint32]bool, len(free))
	for _, p := range free {
		if (allowed == nil || allowed[p]) && !newer[p] {
			out[p] = true
		}
	}
	return out
}

// incrLeaked is the exact count of dead pages no list holds, in the committed state: every page below
// the high-water is a meta or key-block page, live, free, a free-list chain page, a manifest-overflow
// page of the committed meta, held, or leaked.
func (st *storage) incrLeaked() int64 {
	chain := 0
	if st.freeChain != nil {
		chain = len(st.freeChain.refs)
	}
	in := st.incr
	return int64(st.pageCount) - int64(st.paging.cap().firstBody()) - int64(len(st.freePages)) -
		int64(st.live.live) - int64(chain) - int64(in.manifestCount) - int64(len(in.held))
}

// incrDue is the incremental mode's rebuild trigger.
func (st *storage) incrDue() bool {
	leaked := st.incrLeaked()
	return leaked > int64(compactMinPages) && uint64(leaked)*reclaimLeakDen > uint64(st.live.live)
}

// incrOrphans is what commit write orphans, split into the pages its free list may list now and those
// written inside the pending batch, which are held (pending is the batch's pending set). A commit
// planned with nothing pending also lists the held pages.
func (st *storage) incrOrphans(write incrementalWrite, pending []manifestEntry) (listable, held []uint32) {
	all := st.incrOrphanPages(write, len(pending) == 0)
	for i := 1; i < len(all); i++ {
		if all[i] == all[i-1] {
			panic(fmt.Sprintf("incremental reclaim: page %d orphaned twice", all[i]))
		}
	}
	if len(pending) == 0 {
		return all, nil
	}
	inBatch := make(map[uint32]bool, len(pending))
	for _, e := range pending {
		inBatch[e.index] = true
	}
	for _, p := range all {
		if inBatch[p] {
			held = append(held, p)
		} else {
			listable = append(listable, p)
		}
	}
	return listable, held
}

// incrOrphanPages is every page the commit being planned orphans, ascending: the tree pages
// (in.tree), the previous manifest and free-list chain pages, and, withHeld, the held pages. A page
// appears twice only in a store loaded from a corrupt image.
func (st *storage) incrOrphanPages(write incrementalWrite, withHeld bool) []uint32 {
	in := st.incr
	all := append([]uint32(nil), in.tree...)
	keySet := make(map[uint32]bool, len(write.retainedIDs))
	// Deferral (remap.go): a retained interior is still live at the page the previous snapshot's node holds, which the
	// orphan walk reports because it has to descend through that node.
	for _, p := range write.retainedIDs {
		keySet[p] = true
	}
	if in.known {
		all = append(all, in.manifest...)
	}
	if st.freeChain != nil {
		for _, r := range st.freeChain.refs {
			all = append(all, r.page)
		}
	}
	if withHeld {
		all = append(all, in.held...)
	}
	if len(keySet) > 0 {
		kept := all[:0]
		for _, p := range all {
			if !keySet[p] {
				kept = append(kept, p)
			}
		}
		all = kept
	}
	sortUint32s(all)
	return all
}

// incrAfter records a published incremental commit.
func (st *storage) incrAfter(txid uint64, plan validatedCommitPlan, listed, held []uint32, pending []manifestEntry) {
	in := st.incr
	in.unknownBefore = !in.known
	if plan.rebuilt {
		in.tolerated = 0
		// The rebuild listed every dead page except the batch's: only those stay held.
		in.gens = nil
		inBatch := make(map[uint32]bool, len(pending))
		for _, e := range pending {
			inBatch[e.index] = true
		}
		var keep []uint32
		for _, p := range mergeSortedU32(in.held, held) {
			if inBatch[p] {
				keep = append(keep, p)
			}
		}
		in.held = keep
	} else {
		if len(listed) > 0 {
			in.gens = append(in.gens, freeGen{txid: txid, pages: listed})
		}
		if len(pending) == 0 {
			in.held = nil
		} else {
			in.held = mergeSortedU32(in.held, held)
		}
	}
	if plan.pageCount < st.pageCount {
		in.gens = trimGens(in.gens, plan.pageCount)
	}
	in.manifest = in.manifest[:0:0]
	for _, pg := range plan.manifest {
		in.manifest = append(in.manifest, pg.index)
	}
	in.manifestCount = uint32(len(in.manifest))
	in.known = true
	in.tree = nil
}

// incrForeign records a commit this storage did not plan (a page client's, applied by its owner): the
// listed pages that survive keep their generations; the new manifest pages are unknown.
func (st *storage) incrForeign(free []uint32, manifestPages uint32) {
	if st.incr == nil {
		return
	}
	in := st.incr
	listed := make(map[uint32]bool, len(free))
	for _, p := range free {
		listed[p] = true
	}
	var gens []freeGen
	for _, g := range in.gens {
		var keep []uint32
		for _, p := range g.pages {
			if listed[p] {
				keep = append(keep, p)
			}
		}
		if len(keep) > 0 {
			gens = append(gens, freeGen{txid: g.txid, pages: keep})
		}
	}
	in.gens = gens
	in.known = false
	in.manifest = nil
	in.manifestCount = manifestPages
	in.tree = nil
}

func trimGens(gens []freeGen, pageCount uint32) []freeGen {
	var out []freeGen
	for _, g := range gens {
		var keep []uint32
		for _, p := range g.pages {
			if p < pageCount {
				keep = append(keep, p)
			}
		}
		if len(keep) > 0 {
			out = append(out, freeGen{txid: g.txid, pages: keep})
		}
	}
	return out
}

// mergeSortedU32 merges two ascending lists (no duplicates across them).
func mergeSortedU32(a, b []uint32) []uint32 {
	if len(b) == 0 {
		return a
	}
	if len(a) == 0 {
		return b
	}
	out := make([]uint32, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			out = append(out, a[i])
			i++
		case a[i] > b[j]:
			out = append(out, b[j])
			j++
		default:
			panic(fmt.Sprintf("incremental reclaim: page %d listed twice", a[i]))
		}
	}
	out = append(out, a[i:]...)
	return append(out, b[j:]...)
}

// afterIDs also lists the orphaned tree and overflow pages, including those
// reached through a foreign commit's previous roots.
func (lc liveCount) afterIDs(write incrementalWrite, prev *snapshot, paging *sharedPaging) (liveCount, []uint32, error) {
	ids, err := orphanedTreePageIDs(prev, write.kept, write.sharedChains, paging, paging.cap())
	if err != nil {
		return liveCount{}, nil, err
	}
	live := int64(lc.live) + int64(len(write.pages)) + int64(write.retained) - int64(len(ids))
	if live < 0 || live > 1<<32-1 {
		return liveCount{}, nil, newError(DataCorrupted, "live page count out of range")
	}
	return liveCount{live: uint32(live)}, ids, nil
}

// orphanedTreePageIDs is orphanedTreePages listing the pages instead of counting them. An orphaned
// leaf's overflow chains are followed page by page (chainPages reads each page's header).
func orphanedTreePageIDs(prev *snapshot, kept, shared map[uint32]bool, paging *sharedPaging, capacity pageCap) ([]uint32, error) {
	var out []uint32
	var err error
	for _, st := range prev.stores {
		var colTypes []colType
		if anySpillable(st.colTypes) {
			colTypes = st.colTypes
		}
		if out, err = orphanedNodeIDs(st.treeRoot(), kept, shared, paging, colTypes, capacity, out); err != nil {
			return nil, err
		}
	}
	if err := prev.walkDiskGist(nil, kept, func(id uint32) { out = append(out, id) }); err != nil {
		return nil, err
	}
	for _, ist := range prev.indexStores {
		if out, err = orphanedNodeIDs(ist.treeRoot(), kept, shared, paging, nil, capacity, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func orphanedNodeIDs(n *pnode, kept, shared map[uint32]bool, paging *sharedPaging, colTypes []colType, capacity pageCap, out []uint32) ([]uint32, error) {
	if n == nil || n.page == 0 || kept[n.page] {
		return out, nil
	}
	if len(n.children) == 0 {
		return orphanedLeafIDs(n.ref(), shared, paging, colTypes, capacity, out)
	}
	out = append(out, n.page)
	var err error
	for _, c := range n.children {
		switch {
		case c.node != nil:
			out, err = orphanedNodeIDs(c.node, kept, shared, paging, colTypes, capacity, out)
		case kept[c.page]:
		default:
			out, err = orphanedLeafIDs(c.ref(), shared, paging, colTypes, capacity, out)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func orphanedLeafIDs(pageIdx pageRef, shared map[uint32]bool, paging *sharedPaging, colTypes []colType, capacity pageCap, out []uint32) ([]uint32, error) {
	out = append(out, pageIdx.page)
	if colTypes == nil {
		return out, nil
	}
	block, err := paging.readBody(pageIdx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(block)
	if err != nil {
		return nil, err
	}
	if pg.pageType != pageLeaf {
		return nil, newError(DataCorrupted, "expected a B-tree leaf page")
	}
	n := int(pg.itemCount)
	leaf, err := parsePaxLeaf(pg.payload, n, colTypes)
	if err != nil {
		return nil, err
	}
	for c, ty := range colTypes {
		if _, fixed := fixedValueWidth(ty); fixed {
			continue
		}
		for i := 0; i < n; i++ {
			vb, skip, err := leaf.chainSpan(c, i)
			if skip {
				continue
			}
			if err != nil {
				return nil, err
			}
			p := 0
			v, err := readValueLazy(colTypes, c, vb, &p, capacity, nil)
			if err != nil {
				return nil, err
			}
			if v.kind != valUnfetched {
				continue
			}
			switch u := v.unfetched(); u.Form {
			case tagExternal, tagExternalComp:
				if shared[u.FirstPage] {
					continue
				}
				pages, err := chainPages(u.first(), int(u.StoredLen), paging.readBody, capacity)
				if err != nil {
					return nil, err
				}
				out = append(out, pages...)
			}
		}
	}
	return out, nil
}

// incrCheck (JED_INCR_VERIFY) checks a planned incremental commit against a reachability walk of the
// new root: no listed page is reachable or written by the commit, and, when the storage knows the
// state it orphaned from, no dead page is left unlisted except the held ones.
func (st *storage) incrCheck(snap *snapshot, write incrementalWrite, plan validatedCommitPlan) {
	reached, err := snap.reachablePages(st.paging, write.gistRoots)
	if err != nil {
		return // an injected read fault: the check cannot run
	}
	for _, pg := range write.pages {
		reached[pg.index] = true
	}
	for _, pg := range plan.pages {
		reached[pg.index] = true
	}
	for _, p := range plan.free {
		if reached[p] {
			panic(fmt.Sprintf("incremental reclaim: listed page %d is live or written by txid %d", p, snap.txid))
		}
	}
	free := map[uint32]bool{}
	for _, p := range plan.free {
		free[p] = true
	}
	held := map[uint32]bool{}
	for _, p := range st.incr.held {
		held[p] = true
	}
	var leaked []uint32
	for p := st.paging.cap().firstBody(); p < plan.pageCount; p++ {
		if !reached[p] && !free[p] && !held[p] {
			leaked = append(leaked, p)
		}
	}
	if len(leaked) > st.incr.tolerated {
		if os.Getenv("JED_INCR_VERIFY_STRICT") == "on" {
			panic(fmt.Sprintf("incremental reclaim: txid %d leaves %d dead pages unlisted: %v", snap.txid, len(leaked), leaked[:min(len(leaked), 20)]))
		}
	}
}
