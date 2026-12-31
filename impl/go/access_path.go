package jed

import (
	"bytes"
	"cmp"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
)

// Access-path MECHANISMS — turning a WHERE filter into a bounded scan (spec/design/cost.md §3;
// planner.md §4 — the machinery the optimize.go rules call, not the rules themselves: it also
// serves UPDATE/DELETE planning and exec-time eligibility). This file holds the row-source scan
// interface (rowSource/scanSource), the access-plan shapes
// (pkBoundPlan/scanBound/indexBoundPlan/gistBoundPlan/ginBoundPlan/interval-set plans), the predicate
// analysis that detects a point lookup / range / index / GIN / GiST bound from a filter
// (detectPKBound/inventoryScanCandidates/detectIntervalSet/buildGinBoundForIndex/
// buildGistBoundForIndex/buildIndexAccessPredicate),
// the ORDER-BY-via-scan-order analysis (orderSatisfiedByPK/orderSatisfiedByIndex),
// the order-preserving key-bound encoding (buildKeyBound/encodeBoundKey/encodeTextBound), and the
// streaming/window-top-N eligibility checks.

// rowSource is a pull-based row cursor (Volcano-style): each next() yields one row, or
// (nil, false, nil) at end of stream. The evaluation environment and the cost meter are
// threaded IN per call rather than stored as fields, so a source owns no borrow and the one
// meter is charged down a single call path with no aliasing (the discipline that keeps the
// Rust mirror free of lifetime entanglement — CLAUDE.md §2). This is the seam the streaming +
// point-lookup work (TODO Phase 6) builds on; today only scanSource exists and feeds the
// existing materialize-then-join pipeline unchanged, so results and cost are byte-identical.
type rowSource interface {
	next(env *evalEnv, m *costMeter) (storedRow, bool, error)
}

// scanSource streams a base table's rows in primary-key order. It charges the page_read block
// (one per B-tree node — spec/design/cost.md §3 "page_read") once, before the first row, then
// storage_row_read per row yielded: the same units in the same order as the inline scan loop it
// replaced. rows is the in-key-order materialization (eager today, via IterInKeyOrder; a lazy
// leaf walk later) — the charge accounting is identical either way because cost is the logical
// node/row count, not a physical leaf fetch (pager.md §5). The block fires on the first next()
// even for an empty table (nodeCount 0 ⇒ a no-op charge), so the accrued total never moves.
type scanSource struct {
	rows         []storedRow
	i            int
	nodeCount    int
	chargedBlock bool
}

func (s *scanSource) next(env *evalEnv, m *costMeter) (storedRow, bool, error) {
	// Enforce the cost ceiling before pulling the next row (CLAUDE.md §13): a runaway scan (or a
	// JOIN/correlated re-scan built on this source) stops deterministically once accrued cost
	// reaches the limit. No-op when unlimited (spec/design/cost.md §6).
	if err := m.Guard(); err != nil {
		return nil, false, err
	}
	if !s.chargedBlock {
		m.Charge(costs.PageRead * int64(s.nodeCount))
		s.chargedBlock = true
	}
	if s.i >= len(s.rows) {
		return nil, false, nil
	}
	m.Charge(costs.StorageRowRead)
	row := s.rows[s.i]
	s.i++
	return row, true, nil
}

// ---- Primary-key predicate pushdown (spec/design/cost.md §3 "bounded scan / point lookup") ----
//
// A single-table WHERE on the primary key bounds the storage-key range a scan must visit. Detection
// is two-stage: detectPKBound runs at plan time (structural — which conjuncts are PK comparisons),
// buildKeyBound at exec time (the const values, and any $N, are known only then). The bound is a
// SUPERSET of the matching keys: the whole WHERE stays the residual filter (re-applied to each
// scanned row), so the result is always correct — the bound only narrows which rows are scanned, and
// the page_read/storage_row_read drop to what it touches. The unbounded case (nil pkBound) keeps the
// full scan, so its cost never moves.

// boundTerm is one resolved `pk <op> const-source` from a WHERE AND-chain, normalized so the PK is
// the LEFT side (a `5 < pk` flips to `pk > 5`). src is the constant/parameter operand.
type boundTerm struct {
	op  binaryOp
	src *rExpr
}

// pkEqCol is one member of the maximal equality prefix of a primary-key tuple.
type pkEqCol struct {
	name    string
	colType scalarType
	coll    *compiledCollation
	// host is the column's host key use when a class rule makes its class differ from its type's
	// (layout-classes.md §13.7 7i item 6), else nil; likewise every host field below.
	host   *hostKeyUse
	srcs   []*rExpr
	ranges []boundTerm
}

// pkBoundPlan is the plan-time result of PK tuple analysis: a maximal equality prefix plus an
// optional range on the next member. The concrete storage-key range is built per execution.
type pkBoundPlan struct {
	eqCols      []pkEqCol
	rangeName   string
	rangeType   scalarType
	rangeColl   *compiledCollation
	rangeHost   *hostKeyUse
	rangeTerms  []boundTerm
	memberCount int
}

// scanBound is a per-relation scan bound (cost.md §3): a primary-key range, a
// secondary-index equality (spec/design/indexes.md §5), a GIN-bounded scan over an
// array column (spec/design/gin.md §6), a GiST-bounded scan, or a canonical interval set — exactly
// one field is set. Candidate inventory and consumer selection are deliberately separate; this
// union remains the executor-facing shape of the selected candidate.
type scanBound struct {
	pk       *pkBoundPlan
	index    *indexBoundPlan
	gin      *ginBoundPlan
	gist     *gistBoundPlan
	pkSet    *pkKeySetPlan
	indexSet *indexKeySetPlan
}

// scanCandidateKind is the canonical access-path rank from estimator.toml. Keep the declaration
// order byte-identical to that shared fact: P4 will compare estimated cost first, then this rank.
// P3 uses it only to make the complete inventory deterministic; legacy selection remains separate.
type scanCandidateKind uint8

const (
	scanCandidatePK scanCandidateKind = iota
	scanCandidateBtree
	scanCandidateGist
	scanCandidateGin
	scanCandidatePKInterval
	scanCandidateIndexInterval
	scanCandidateFull
)

// scanCandidateIdentity is a candidate's canonical, collision-free physical identity. indexName is
// the exact catalog name for an index-bearing path and empty for PK/PK-interval/full paths.
// Index names are unique within the relation namespace, so (kind, indexName) is total for an
// inventory.
type scanCandidateIdentity struct {
	kind      scanCandidateKind
	indexName string
}

func (id scanCandidateIdentity) String() string {
	switch id.kind {
	case scanCandidatePK:
		return "pk"
	case scanCandidateBtree:
		return "btree:" + id.indexName
	case scanCandidateGist:
		return "gist:" + id.indexName
	case scanCandidateGin:
		return "gin:" + id.indexName
	case scanCandidatePKInterval:
		return "pk_interval"
	case scanCandidateIndexInterval:
		return "index_interval:" + id.indexName
	case scanCandidateFull:
		return "full"
	default:
		panic("unknown scan candidate kind")
	}
}

type scanOrderKind uint8

const (
	// scanOrderStorageKey is table-storage-key order. Full/PK/PK-set scans walk the table tree in
	// this order; GIN/GiST candidate gathers normalize to it before table fetch. The current executor
	// can walk it both forward and reverse.
	scanOrderStorageKey scanOrderKind = iota
	// scanOrderIndexKey is one ordered B-tree's key order. The current ordered-index path walks only
	// forward; indexName identifies exactly which ORDER BY capability it can satisfy.
	scanOrderIndexKey
)

// scanOrderCapability makes an access path's observable row-order ability explicit rather than
// re-deriving it from the ScanBound union at each optimizer consumer.
type scanOrderCapability struct {
	kind       scanOrderKind
	indexName  string
	reversible bool
}

// scanCandidate is one legal base-relation access path. bound is nil only for the explicit full-scan
// candidate. residual is always the complete WHERE (nil only when there is no WHERE): every access
// predicate is a narrowing superset and execution must retain the full filter recheck.
type scanCandidate struct {
	identity  scanCandidateIdentity
	bound     *scanBound
	scanOrder scanOrderCapability
	residual  *rExpr
}

func storageOrderCandidate(kind scanCandidateKind, name string, bound *scanBound, filter *rExpr) scanCandidate {
	return scanCandidate{
		identity:  scanCandidateIdentity{kind: kind, indexName: name},
		bound:     bound,
		scanOrder: scanOrderCapability{kind: scanOrderStorageKey, reversible: true},
		residual:  filter,
	}
}

func indexOrderCandidate(kind scanCandidateKind, name string, bound *scanBound, filter *rExpr) scanCandidate {
	return scanCandidate{
		identity:  scanCandidateIdentity{kind: kind, indexName: name},
		bound:     bound,
		scanOrder: scanOrderCapability{kind: scanOrderIndexKey, indexName: name},
		residual:  filter,
	}
}

// mutationScanPlan is the small physical plan shared by UPDATE/DELETE execution and DML EXPLAIN.
// The resolved filter remains the residual predicate; bound is only the chosen candidate superset.
// scope carries the target database qualifier so a full scan continues through the scoped store
// funnel (attachments deliberately have no bound this slice).
type mutationScanPlan struct {
	bound  *scanBound
	filter *rExpr
	scope  *string
	// contradiction is the stage-2 proof (planner.md §3.1) that the WHERE is never TRUE: the bound is
	// still selected (EXPLAIN renders it), but execution reads nothing.
	contradiction bool
}

// mutationScanBatch is the normalized result of executing any mutation access path. Every path
// returns storage keys with rows (SELECT may discard keys through its row wrappers), plus the exact
// up-front page/decompression units its caller charges before per-row storage_row_read.
type mutationScanBatch struct {
	entries []entry
	pages   int
	slabs   int
	// fetches is the table rows point-fetched after a secondary-index hit (cost.md §3
	// "index_fetch").
	fetches int
	empty   bool
}

// needsEagerScan reports whether a bound needs the general eager materialize path (materializeRel /
// the DML scan) rather than a single-contiguous-range fast path (streaming scan, columnar project,
// vectorized aggregate, streaming sort, join top-N). True for a second-tree gather (index / GIN /
// GiST) and for a canonical interval set (pkSet / indexSet); false for a nil bound or a plain PK
// contiguous bound (which every fast path
// handles via a single buildKeyBound). Every single-table fast-path gate consults this so the
// interval-set bounds are interpreted in exactly ONE place (materializeRel), never silently dropped to
// a full scan by a fast path that only understands `pk`. Nil-safe (a nil bound is not eager).
func (sb *scanBound) needsEagerScan() bool {
	return sb != nil && (sb.index != nil || sb.gin != nil || sb.gist != nil || sb.pkSet != nil || sb.indexSet != nil)
}

// intervalSpec is one OR disjunct represented as the conjunction of its bound terms. It becomes
// one logical key interval at execution, after params/outer sources are known. An array spec
// (array != nil, no terms) is a `key = ANY(array)` disjunct: at execution it becomes one point per
// non-NULL element of the array's value.
type intervalSpec struct {
	terms []boundTerm
	array *rExpr
}

// pkKeySetPlan is the generalized OR/IN interval-set plan over a single-column PK. Each spec is a
// point or range disjunct; clip terms are co-present top-level AND bounds on the same key. Execution
// encodes, clips, sorts, and merges them into canonical disjoint intervals.
//
// A composite PK instead carries tuple (cost.md §3 "Composite primary keys"): the consumed members
// in key order, every one but possibly the last a point member. pkType/coll/specs/clip are then
// unused.
type pkKeySetPlan struct {
	pkType scalarType
	coll   *compiledCollation
	host   *hostKeyUse
	specs  []intervalSpec
	clip   []boundTerm

	tuple       []tupleMember
	memberCount int
	allFixed    bool
}

// tupleMember is one consumed member of a composite-PK tuple interval set. specs is the member's
// first reducing OR/IN/ANY conjunct (nil when it has none); clip is every direct comparison on it.
// point marks a point member (a direct equality, or a set of pure equalities/arrays); a non-point
// member is the final member, whose canonical intervals map under each prefix.
type tupleMember struct {
	name    string
	column  int
	colType scalarType
	coll    *compiledCollation
	host    *hostKeyUse
	specs   []intervalSpec
	clip    []boundTerm
	point   bool
}

// maxKeySetProbes caps the running product of a composite-PK tuple set's member counts
// (cost.md §3): a later member with more than one point that would exceed it is not consumed, nor
// any member after it, so the unmetered cartesian expansion stays input-linear.
const maxKeySetProbes = 65536

// intervals resolves the set's canonical storage-key intervals for one execution.
func (ks *pkKeySetPlan) intervals(params []Value, outer []storedRow, left storedRow) []keyBound {
	if ks.tuple != nil {
		return tupleIntervalSet(ks, params, outer, left)
	}
	return canonicalIntervalSet(ks.pkType, ks.host, ks.specs, ks.clip, params, outer, ks.coll, left)
}

// indexKeySetPlan is the pkKeySetPlan analog over a B-tree secondary index whose keys are plain
// columns (indexes.md §5; cost.md §3 "Multi-column secondary indexes"): tuple is the consumed key
// columns in key order, walked as a composite-PK tuple set's members, and slots is every key
// column's self-delimiting slot form (indexes.md §5.1) — the per-entry key-suffix skip. A tuple of one member is the leading-column
// interval set. allFixed reports that every key column is fixed-width, so the probes merge as the
// PK's do.
type indexKeySetPlan struct {
	nameKey string
	tuple   []tupleMember
	slots   []keySlot
	// orders is every key column's sort order (indexes.md §11), parallel to slots: a member's
	// points are its §2.16 present slots.
	orders   []keyOrder
	allFixed bool
}

// indexProbe is one canonical index interval with its row-key suffix recovery: the known prefix
// byte length skipped first, then the self-delimiting member slots after it (indexes.md §5.1).
type indexProbe struct {
	bound     keyBound
	prefixLen int
	suffix    []keySlot
}

// probes resolves the set's canonical index-key intervals for one execution, in index-key order.
func (ks *indexKeySetPlan) probes(params []Value, outer []storedRow, left storedRow) []indexProbe {
	prefixes, final, consumed, hasFinal := expandTuplePrefixes(ks.tuple, ks.orders, params, outer, left)
	var out []indexProbe
	for _, p := range prefixes {
		if !hasFinal {
			out = append(out, indexProbe{bound: keyBound{lo: p, loInc: true, hi: prefixSuccessor(p)}, prefixLen: len(p), suffix: ks.slots[consumed:]})
			continue
		}
		for _, iv := range final {
			phys := indexLogicalInterval(iv, ks.orders[consumed-1])
			b := prefixedInterval(p, phys)
			if !boundEmpty(b) {
				out = append(out, indexProbe{bound: b, prefixLen: len(p), suffix: ks.slots[consumed-1:]})
			}
		}
	}
	// The probes are disjoint; a DESC final member emits its intervals in reverse physical order, so
	// order them by their lower endpoint — the index-key order the walk must follow.
	sort.SliceStable(out, func(i, j int) bool { return bytes.Compare(out[i].bound.lo, out[j].bound.lo) < 0 })
	if !ks.allFixed || len(out) < 2 {
		return out
	}
	// Every slot is fixed-width, so the merged intervals recover their suffix by width from the key's
	// start.
	bounds := make([]keyBound, len(out))
	for i, pr := range out {
		bounds[i] = pr.bound
	}
	merged := mergeKeyIntervals(bounds, true)
	out = out[:0]
	for _, b := range merged {
		out = append(out, indexProbe{bound: b, suffix: ks.slots})
	}
	return out
}

func intervalPlanHasRange(specs []intervalSpec, clip []boundTerm) bool {
	for _, spec := range specs {
		for _, t := range spec.terms {
			if t.op != opEq {
				return true
			}
		}
	}
	for _, t := range clip {
		if t.op != opEq {
			return true
		}
	}
	return false
}

// gistBoundPlan is the plan-time result for one eligible GiST index (spec/design/gist.md §5): one
// component per index key column, in key order, each its descent strategy and column. A multi-column
// index is a candidate only when the WHERE constrains every key column (gist.md §5.2), and its descent
// is the per-column conjunction. The inventory owns one plan per eligible index; the selector chooses
// among them. Like ginBoundPlan, the constant query operands are NOT stored (re-found in plan.filter
// at exec time by gistQueryOperands). No element type is carried — the gather descends the resident
// R-tree (gist.md §4.1), whose bounds are already decoded.
type gistBoundPlan struct {
	nameKey string
	comps   []gistComp // never empty
	// A host sibling probe records the chosen ON ordinal (-1 for WHERE).
	// Multiple ON clauses can use the same strategy with different probes.
	hostOnIndex int
}

// gistComp is one key column's part of a gistBoundPlan.
type gistComp struct {
	strategy gistStrategy
	key      keyMatch
	// scalarType is the GiST-indexed column's scalar type for the scalar `=` opclass (strategy
	// gistEqual, GX2): gistBoundRows encodes the equality constant to its order-preserving key bytes
	// with it. Unused for range_ops, whose &&/@> query is a range constant the R-tree compares directly.
	scalarType scalarType
	// hostKey is the column's host key use when its class follows its typmod (layout-classes.md
	// §13.7 7i item 6): an equality constant its class cannot hold matches nothing.
	hostKey *hostKeyUse
	// A host component's opclass and operator or predicate strategy (host-types.md §7.2).
	host  *hostGistEntry
	probe hostGistProbe
}

// structuralSelectivity is the access class (estimator.md §7): the AND of each component's class —
// scalar `=` is equality, a range strategy matching.
func (gb *gistBoundPlan) structuralSelectivity() selectivityExpr {
	var out selectivityExpr
	for i, c := range gb.comps {
		class := estimatorSelectivityClass(accessGistRange)
		if c.strategy == gistEqual {
			class = estimatorSelectivityClass(accessGistEqual)
		}
		if i == 0 {
			out = class
		} else {
			out = out.And(class)
		}
	}
	return out
}

// ginStrategy is which array operator a GIN bound accelerates (spec/design/gin.md §6): @>
// (contains, mode ALL → posting-list intersection), <@ (contained by, mode ANY → union of the
// element terms' and the empty item's postings), && (overlaps, mode ANY → union), = ANY
// (member — `c = ANY(col)`, the single-term @> reduction: one scalar term, its lone posting list),
// or array = (equal — `col = Q`, the @>-superset gather + residual =).
type ginStrategy int

const (
	ginContains ginStrategy = iota
	// ginContainedBy is `col <@ Q` (or `Q @> col`): Q's distinct non-NULL element terms plus the
	// empty item, mode ANY; the residual <@ makes the superset exact (gin.md §2).
	ginContainedBy
	ginOverlaps
	// ginMember is `c = ANY(col)`: c is a constant SCALAR (not an array); its single term is
	// gathered like a one-element @>. The query operand recovered by ginMatch is the scalar c.
	ginMember
	// ginEqual is `col = Q`: exact array equality. The query operand is the constant array Q; its
	// distinct non-NULL elements gather the SAME candidate superset as `@> Q` (equal arrays have
	// identical element multisets, so col = Q ⟹ col @> Q), and the residual = filter makes it
	// exact. Unlike ginContains, a NULL ELEMENT of Q does not empty the bound; Q = '{}' gathers the
	// empty item, and an all-NULL Q ('{NULL}') falls back to the full scan, not a provably-empty bound.
	ginEqual
	// The jsonb_ops strategies (gin.md §2.1), matched only on a jsonb GIN column: `col @> Q` (Q <@ col
	// resolves to the same node — the column is the CONTAINING operand; Q's index terms, mode ALL),
	// `col ? k` (one key term), `col ?| K` (the non-NULL keys' terms, mode ANY), `col ?& K` (the
	// non-NULL keys' terms, mode ALL). The recovered query operand is Q / k / K.
	ginJsonbContains
	ginJsonbExists
	ginJsonbExistsAny
	ginJsonbExistsAll
	// ginJsonPathExists / ginJsonPathMatch are jsonb_ops `col @? P` / `col @@ P` (gin.md §2.2): the
	// AND/OR term tree PostgreSQL extracts from the jsonpath; nothing extractable falls back to the
	// full scan. The recovered query operand is the jsonpath P.
	ginJsonPathExists
	ginJsonPathMatch
	// ginHostBase + i is a host GIN opclass's i-th operator, `col SYM q` (builtin-registration.md
	// §7 step 7e): its query terms are ExtractQuery's for that operator's symbol.
	ginHostBase ginStrategy = 1000
)

// ginBoundPlan is the plan-time result for one eligible GIN index (spec/design/gin.md §6): its array
// ELEMENT type (for encode(term) — the term bytes), operator strategy, and column's global scope
// index. The inventory owns one plan per eligible index; the selector chooses among them. The
// constant query Q is NOT stored; it is re-found in plan.filter at exec time by ginMatch and
// evaluated there.
type ginBoundPlan struct {
	nameKey   string
	strategy  ginStrategy
	colGlobal int
	// jsonb is true for a jsonb column (the jsonb_ops opclass, gin.md §2.1), false for an array
	// column (array_ops, whose element type the gather reads from the index's key column type). It
	// selects which strategies ginMatch admits.
	jsonb bool
	// host is a host type's own GIN opclass (builtin-registration.md §7 step 7e); its strategies are
	// ginHostBase + the operator's position in the opclass.
	host *hostGinEntry
	// orArms is a disjunctive bound's arms (gin.md §6.3): every arm of an OR conjunct (an IN list
	// desugars to one), in source order, each with the strategy, index and key column that serve
	// it. Empty for the ordinary single-conjunct bound; non-empty, strategy is the first arm's. A
	// single-column disjunction's arms all name this bound's index and column; a multi-arm bound's
	// (query.gin_bitmap_or) use several, and nameKey is then their distinct names joined.
	orArms []ginArm
	// andCols is a combined multi-column bound (gin.md §4.4, query.gin_multi_column_and): every key
	// column of the index, in key order, with an accelerable conjunct — two or more — each with its
	// strategy. Empty otherwise; non-empty, strategy, colGlobal and tag are the first's.
	andCols []ginArm
	// tag/tagged is a multi-column GIN index's column tag for the bound's column (gin.md §4.4),
	// prefixed to every query term; untagged for a single-column index.
	tag    byte
	tagged bool
}

// ginArm is one arm of a disjunctive GIN bound (gin.md §6.3): its strategy and the (index, key
// column) that serves it.
type ginArm struct {
	strategy ginStrategy
	// nameKey is the serving index store's key — the exact index name.
	nameKey string
	opclass ginOpclass
	// colGlobal is the arm's GIN-indexed column's global scope index.
	colGlobal int
	// tag/tagged is the column tag of the arm's key column in a multi-column index (gin.md §4.4).
	tag    byte
	tagged bool
}

// indexNames is the distinct indexes the bound reads, in first-arm order (gin.md §6.3): its own
// index for a single-conjunct or single-column bound.
func (gb *ginBoundPlan) indexNames() []string {
	if len(gb.orArms) == 0 {
		return []string{gb.nameKey}
	}
	var names []string
	for _, arm := range gb.orArms {
		if !slices.Contains(names, arm.nameKey) {
			names = append(names, arm.nameKey)
		}
	}
	return names
}

// singleArm is a single-conjunct bound as its one arm, on its own index and column.
func (gb *ginBoundPlan) singleArm() ginArm {
	return ginArm{strategy: gb.strategy, nameKey: gb.nameKey, opclass: gb.opclass(), colGlobal: gb.colGlobal, tag: gb.tag, tagged: gb.tagged}
}

// indexEqCol is one column of an index access predicate's equality prefix (indexes.md §5.1):
// the column's storage type, its key collation (nil unless it is a Full-collated text column),
// and every equality const-source bound to it. At exec time the sources must agree on one value
// (else the bound is provably empty). A collated column encodes its probe via the UCA sort key
// (encoding.md §2.12) to match the index's stored key form (collation.md §8).
type indexEqCol struct {
	colType scalarType
	coll    *compiledCollation
	host    *hostKeyUse
	srcs    []*rExpr
	// order is the key element's sort order (indexes.md §11): the probe slot is its §2.16 present
	// slot.
	order keyOrder
}

// indexBoundPlan is the plan-time result for one eligible ordered index (indexes.md §5.1): a maximal
// EQUALITY PREFIX on the leading key columns (eqCols) plus an OPTIONAL RANGE on the next column
// (rangeTerms / rangeType). The inventory owns one plan per eligible index; the selector chooses
// among them. At exec time buildIndexBound turns these into a concrete index-key
// range: the equality prefix bytes P = concatenated present slots, then the range (if any)
// intersected relative to P. suffix holds the slot forms of the index key elements AFTER the
// equality prefix (keys[len(eqCols):]) — the range element (if any) plus every trailing element —
// each skipped by its self-delimiting encoding so an admitted entry's row-key suffix is recovered
// past P. An empty eqCols with no range is a FULL partial-index scan (indexes.md §9.2).
type indexBoundPlan struct {
	countOnly   bool            // exact interval for a global count(*) (indexes.md §5.1)
	foldColumn  *int            // exact interval with one integer aggregate operand
	foldOperand *coveredOperand // immutable index layout for that operand, nil when fetched
	endpoint    *indexEndpoint  // covered MIN/MAX probe
	nameKey     string          // the index store's key — the exact index name
	eqCols      []indexEqCol
	rangeType   scalarType // the range column's type (meaningful iff rangeTerms != nil)
	// rangeColl is the range column's key collation: a collated text column encodes its endpoints
	// as the column collation's UCA sort key, the stored key form (encoding.md §2.12).
	rangeColl  *compiledCollation
	rangeHost  *hostKeyUse
	rangeTerms []boundTerm // range conjuncts on the column after the equality prefix (nil ⇒ none)
	// rangeOrder is the range element's sort order (indexes.md §11): a DESC element swaps the byte
	// endpoints.
	rangeOrder keyOrder
	suffix     []keySlot
}

// A single equality must be the complete filter. A wider predicate
// could reject the winning entry and require a longer walk (indexes.md §11).
func (db *engine) extremumBound(p *selectPlan, rel scopeRel) *indexBoundPlan {
	if !p.isAgg || len(p.groupKeys) != 0 || len(p.groupSets) != 1 || len(p.aggSpecs) != 1 {
		return nil
	}
	a := p.aggSpecs[0]
	if (a.plan != planMin && a.plan != planMax) || a.distinct || a.filter != nil || a.order != nil || a.operand == nil || a.operand.kind != reColumn {
		return nil
	}
	f := p.filter
	if f != nil && (f.kind != reCompare || f.op != opEq) {
		return nil
	}
	var best *indexBoundPlan
	for _, idx := range rel.table.Indexes {
		if idx.Kind != indexBtree || idx.Predicate != nil || best != nil && idx.Name >= best.nameKey {
			continue
		}
		cols := idx.columnOrdinals()
		if len(cols) == 0 || len(cols) > 2 || cols[len(cols)-1]+rel.offset != a.operand.index {
			continue
		}
		ty := rel.table.Columns[cols[len(cols)-1]].Type
		if !ty.IsInteger() {
			continue
		}
		order := idx.keyOrder(len(cols) - 1)
		var b *indexBoundPlan
		if f == nil && len(cols) == 1 {
			slot, _ := keySlotForScalar(ty.Scalar, false)
			b = &indexBoundPlan{nameKey: idx.Name, suffix: []keySlot{slot.withOrder(order)}}
		} else if f != nil && len(cols) == 2 && rel.table.Columns[cols[0]].Type.IsInteger() {
			b = db.buildIndexAccessPredicate(f, rel, idx, nil)
			if b == nil || len(b.eqCols) != 1 || b.rangeTerms != nil {
				continue
			}
		} else {
			continue
		}
		e := &indexEndpoint{reverse: (a.plan == planMax) != order.Desc}
		for i, c := range cols {
			t := rel.table.Columns[c].Type.Scalar
			e.parts = append(e.parts, integerKeyPart{column: c, ty: t, tagged: true, order: idx.keyOrder(i)})
			e.width += 1 + t.WidthBytes()
		}
		b.endpoint = e
		best = b
	}
	return best
}

// buildIndexAccessPredicate constructs an index access predicate for idx over rel (indexes.md
// §5.1): a maximal EQUALITY PREFIX on the leading key columns plus an OPTIONAL RANGE on the next
// column. It walks the index's key columns in key order against the WHERE AND-chain, consuming a
// column with an agreed equality conjunct into the prefix and stopping at the first column that
// has no equality (taking its range conjuncts, if any, as the trailing range). Returns nil for a
// non-B-tree index, a Skewed collated bound column (whose stored keys are at the file's pinned
// version — collation.md §12), no bound at all, or an ineligible suffix (a column after the
// equality prefix that is not a fixed-width scalar — the width-based key-suffix skip needs it).
// siblingColumns opens the index-nested-loop door by admitting a bare sibling reColumn in the
// selected physical-left relation's global slot interval; nil is an ordinary bound.
func (db *engine) buildIndexAccessPredicate(filter *rExpr, rel scopeRel, idx indexDef, siblingColumns columnRanges) *indexBoundPlan {
	if idx.Kind != indexBtree {
		return nil
	}
	// Resolve the index's key elements (column ordinals + resolved expression keys). A resolution
	// failure yields no bound (a full scan — always sound). indexes.md §5.
	rindex, err := db.resolveIndex(rel.table, idx)
	if err != nil {
		return nil
	}
	// A PARTIAL index holds only its qualifying rows (indexes.md §9), so it is usable ONLY when the
	// query's WHERE implies the index predicate. jed's test is syntactic (PG's, not a prover): the
	// WHERE AND-chain must contain a conjunct STRUCTURALLY EQUAL to the resolved predicate. A miss
	// yields no bound — a correct full scan. (The resolved predicate is in table-local column coords;
	// a WHERE conjunct is global, so it is matched shifted by rel.offset.)
	if rindex.Predicate != nil && !filterImpliesPredicate(filter, rindex.Predicate, rel.offset) {
		return nil
	}
	var eqCols []indexEqCol
	// (A partial index's predicate needs no NULL-rejection here: every bound term below is a strict
	// comparison on this relation's key, so its WHERE conjunct rejects a NULL-extended row.)
	var rangeType scalarType
	var rangeColl *compiledCollation
	var rangeHost *hostKeyUse
	var rangeTerms []boundTerm
	var rangeOrder keyOrder
	for i := range rindex.Keys {
		key := rindex.Keys[i]
		// Each key element yields (its scalar key type, its key collation, the matcher against a
		// WHERE conjunct operand). A non-scalar / skewed element stops the prefix.
		var ty scalarType
		var coll *compiledCollation
		var hu *hostKeyUse
		var matcher keyMatch
		if key.Expr == nil {
			ci := key.Col
			s, ok := rel.table.Columns[ci].Type.keyScalar()
			if !ok {
				break // a range/array/composite column cannot be seeked
			}
			hu = rel.table.Columns[ci].Type.hostKeyUse()
			// Collation.md §8/§12: a Skewed collated column refuses the bound (its stored keys are
			// wrong for the loaded bundle) — stop the prefix. C/Full admissible.
			c, push := db.keyCollationCtx(rel.table.Columns[ci])
			if !push {
				break
			}
			ty, coll, matcher = s, c, columnMatch(rel.offset+ci)
		} else {
			// An expression key seeks only when its result is a scalar and its collation is C (the
			// common lower(email) shape). A collated-expression bound is a deferred follow-on (§5).
			// Match a WHERE operand structurally against the key.
			s, ok := key.Ty.keyScalar()
			if !ok {
				break
			}
			if key.Coll != nil {
				break
			}
			ty, coll, matcher = s, nil, exprMatch(key.Expr, rel.offset)
		}
		colColl := ""
		if coll != nil {
			colColl = coll.Name
		}
		var eqs []*rExpr
		var ranges []boundTerm
		var walk func(e *rExpr)
		walk = func(e *rExpr) {
			if e == nil {
				return
			}
			if e.kind == reAnd {
				walk(e.lhs)
				walk(e.rhs)
				return
			}
			if t, ok := asBoundTerm(e, matcher, ty, colColl, siblingColumns); ok {
				if t.op == opEq {
					eqs = append(eqs, t.src)
				} else {
					ranges = append(ranges, t)
				}
			}
		}
		walk(filter)
		if len(eqs) > 0 {
			eqCols = append(eqCols, indexEqCol{colType: ty, coll: coll, host: hu, srcs: eqs, order: rindex.keyOrder(i)})
			continue // extend the equality prefix
		}
		if len(ranges) > 0 {
			rangeType = ty
			rangeColl = coll
			rangeHost = hu
			rangeTerms = ranges
			rangeOrder = rindex.keyOrder(i)
		}
		break // first non-equality element ends the prefix (with or without a trailing range)
	}
	if len(eqCols) == 0 && rangeTerms == nil {
		return nil // nothing bound
	}
	suffix, ok := db.indexSuffixSlots(rel, rindex, len(eqCols))
	if !ok {
		return nil
	}
	return &indexBoundPlan{
		nameKey: idx.Name, eqCols: eqCols,
		rangeType: rangeType, rangeColl: rangeColl, rangeHost: rangeHost, rangeTerms: rangeTerms, rangeOrder: rangeOrder, suffix: suffix,
	}
}

// indexSuffixSlots is the slot forms of the resolved index's key elements from `from` onward
// (indexes.md §5.1): each is skipped past the known equality prefix to recover an entry's storage
// key — a scalar by its width or terminator, a container or enum element (a column's type, or an
// expression's result type) by its structure. ok=false only for a type with no key encoding.
func (db *engine) indexSuffixSlots(rel scopeRel, rindex resolvedIndex, from int) ([]keySlot, bool) {
	snap := db.readSnap()
	suffix := make([]keySlot, 0, max(len(rindex.Keys)-from, 0))
	for j, key := range rindex.Keys[from:] {
		var slot keySlot
		var ok bool
		if key.Expr == nil {
			col := rel.table.Columns[key.Col]
			if slot, ok = keySlotForType(col.Type, col.Collation != "", snap); !ok {
				return nil, false
			}
		} else {
			if slot, ok = keySlotForType(key.Ty, key.Coll != nil, snap); !ok {
				return nil, false
			}
		}
		// The slot reads the element's own NULL tag and (DESC) inverted body (indexes.md §11).
		suffix = append(suffix, slot.withOrder(rindex.keyOrder(from+j)))
	}
	return suffix, true
}

// buildPartialIndexFullScan is a FULL partial-index scan (indexes.md §9.2): a B-tree PARTIAL index
// whose predicate the WHERE implies (§9.1) is a complete source of the query's rows even without an
// equality/range access predicate, so it is a candidate that walks the whole (narrow) index. Offered
// only for a single-relation scan (a join's relation never NULL-extends here) and only when no
// ordinary access predicate already bounds this index. Every key element must be skippable (§5.1).
func (db *engine) buildPartialIndexFullScan(filter *rExpr, rel scopeRel, idx indexDef) *indexBoundPlan {
	if idx.Kind != indexBtree || idx.Predicate == nil {
		return nil
	}
	rindex, err := db.resolveIndex(rel.table, idx)
	if err != nil || rindex.Predicate == nil {
		return nil
	}
	if !filterImpliesPredicate(filter, rindex.Predicate, rel.offset) {
		return nil
	}
	// A skewed collated key element's stored order is not the loaded collation's; never walk it
	// (the read-safety rule, collation.md §12).
	for _, key := range rindex.Keys {
		if key.Expr == nil {
			if _, push := db.keyCollationCtx(rel.table.Columns[key.Col]); !push {
				return nil
			}
		}
	}
	suffix, ok := db.indexSuffixSlots(rel, rindex, 0)
	if !ok {
		return nil
	}
	return &indexBoundPlan{nameKey: idx.Name, suffix: suffix}
}

// inventorySingleRelationCandidates is the single-relation access inventory (estimator.md §9.1,
// §9.3): inventoryScanCandidates plus a FULL partial-index scan for every partial index whose
// predicate the WHERE implies and that has no ordinary access-predicate candidate (indexes.md §9.2),
// in canonical kind/name order.
func inventorySingleRelationCandidates(filter *rExpr, rel scopeRel, db *engine) []scanCandidate {
	candidates := inventoryScanCandidates(filter, rel, db)
	if filter == nil || rel.isAttachment() {
		return candidates
	}
	added := false
	for _, idx := range rel.table.Indexes {
		hasBound := false
		for _, c := range candidates {
			if c.identity.kind == scanCandidateBtree && c.identity.indexName == idx.Name {
				hasBound = true
				break
			}
		}
		if hasBound {
			continue
		}
		if ib := db.buildPartialIndexFullScan(filter, rel, idx); ib != nil {
			candidates = append(candidates, indexOrderCandidate(scanCandidateBtree, ib.nameKey, &scanBound{index: ib}, filter))
			added = true
		}
	}
	if added {
		sortScanCandidates(candidates)
	}
	return candidates
}

func sortScanCandidates(candidates []scanCandidate) {
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i].identity, candidates[j].identity
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		return bytes.Compare([]byte(a.indexName), []byte(b.indexName)) < 0
	})
}

// detectScanBound picks one SELECT relation's scan bound (cost.md §3; indexes.md §5). It is the
// fixed-policy wrapper over the shared inventory + behavior-neutral legacy selector, used by the
// SELECT barrier boundaries that have not moved to cost selection.
func detectScanBound(filter *rExpr, rel scopeRel, db *engine) *scanBound {
	return selectLegacyScanCandidate(inventoryScanCandidates(filter, rel, db))
}

// inventoryScanCandidates enumerates EVERY legal base access path in estimator.toml's canonical
// rank/name order. It never selects. A host-attached relation has only the full candidate.
func inventoryScanCandidates(filter *rExpr, rel scopeRel, db *engine) []scanCandidate {
	full := storageOrderCandidate(scanCandidateFull, "", nil, filter)
	if rel.isAttachment() || filter == nil {
		return []scanCandidate{full}
	}
	candidates := make([]scanCandidate, 0, 2+len(rel.table.Indexes)*2)
	if bp := db.detectPKBound([]*rExpr{filter}, rel, nil); bp != nil {
		candidates = append(candidates, storageOrderCandidate(scanCandidatePK, "", &scanBound{pk: bp}, filter))
	}
	// Do not trust catalog/container iteration for identity order. The final sort applies the shared
	// kind rank followed by raw UTF-8 bytes of the exact index name.
	for _, idx := range rel.table.Indexes {
		if ib := db.buildIndexAccessPredicate(filter, rel, idx, nil); ib != nil {
			candidates = append(candidates, indexOrderCandidate(scanCandidateBtree, ib.nameKey, &scanBound{index: ib}, filter))
		}
	}
	for _, idx := range rel.table.Indexes {
		if gb := db.buildGistBoundForIndex(filter, idx, rel); gb != nil {
			candidates = append(candidates, storageOrderCandidate(scanCandidateGist, gb.nameKey, &scanBound{gist: gb}, filter))
		}
	}
	anyGin := false
	for _, idx := range rel.table.Indexes {
		if gb := buildGinBoundForIndex(filter, idx, rel.table.Columns, rel.offset); gb != nil {
			anyGin = true
			candidates = append(candidates, storageOrderCandidate(scanCandidateGin, gb.nameKey, &scanBound{gin: gb}, filter))
		}
	}
	// With no other GIN candidate, an OR whose arms several GIN indexes or key columns serve is one
	// multi-arm bound (gin.md §6.3, query.gin_bitmap_or).
	if !anyGin {
		if gb := buildGinMultiArmBound(filter, rel); gb != nil {
			candidates = append(candidates, storageOrderCandidate(scanCandidateGin, gb.nameKey, &scanBound{gin: gb}, filter))
		}
	}
	pkIntervals := db.detectTupleIntervalSet(filter, rel)
	if pkLocal := rel.table.PrimaryKeyIndex(); pkLocal >= 0 {
		if sty, ok := rel.table.Columns[pkLocal].Type.keyScalar(); ok {
			if coll, push := db.keyCollationCtx(rel.table.Columns[pkLocal]); push {
				if specs, clip := detectIntervalSet(filter, rel.offset+pkLocal, sty, coll); specs != nil {
					pkIntervals = &pkKeySetPlan{pkType: sty, coll: coll, host: rel.table.Columns[pkLocal].Type.hostKeyUse(), specs: specs, clip: clip}
				}
			}
		}
	}
	if pkIntervals != nil {
		candidates = append(candidates, storageOrderCandidate(scanCandidatePKInterval, "", &scanBound{pkSet: pkIntervals}, filter))
	}
	for _, idx := range rel.table.Indexes {
		if is := db.buildIndexIntervalSetPlan(filter, rel, idx); is != nil {
			candidates = append(candidates, indexOrderCandidate(scanCandidateIndexInterval, is.nameKey, &scanBound{indexSet: is}, filter))
		}
	}
	candidates = append(candidates, full)
	sortScanCandidates(candidates)
	return candidates
}

func firstScanCandidate(candidates []scanCandidate, kind scanCandidateKind) *scanCandidate {
	for i := range candidates {
		if candidates[i].identity.kind == kind {
			return &candidates[i]
		}
	}
	return nil
}

func namedScanCandidate(candidates []scanCandidate, kind scanCandidateKind, name string) *scanCandidate {
	for i := range candidates {
		if candidates[i].identity.kind == kind && candidates[i].identity.indexName == name {
			return &candidates[i]
		}
	}
	return nil
}

// selectLegacyScanCandidate reproduces the pre-P3 fixed SELECT policy exactly for the barrier
// shapes that have not moved to cost selection. Its order deliberately is NOT the inventory's
// canonical cost-tie order in one case: a clipped same-key interval set replaces its broader
// contiguous PK/index bound. Returning nil selects the explicit full candidate while preserving the
// physical plan's existing nil spelling.
func selectLegacyScanCandidate(candidates []scanCandidate) *scanBound {
	// A composite-PK tuple set is always contained in the contiguous PK bound, so it replaces it.
	if c := firstScanCandidate(candidates, scanCandidatePKInterval); c != nil && (len(c.bound.pkSet.clip) > 0 || c.bound.pkSet.tuple != nil) {
		return c.bound
	}
	if c := firstScanCandidate(candidates, scanCandidatePK); c != nil {
		return c.bound
	}
	for _, c := range candidates {
		if c.identity.kind != scanCandidateBtree {
			continue
		}
		// A same-index set with a clipped leading set, or one consuming more than the leading column,
		// is contained in the contiguous bound, so it replaces it.
		if set := namedScanCandidate(candidates, scanCandidateIndexInterval, c.identity.indexName); set != nil && (len(set.bound.indexSet.tuple[0].clip) > 0 || len(set.bound.indexSet.tuple) > 1) {
			return set.bound
		}
		return c.bound
	}
	if c := firstScanCandidate(candidates, scanCandidateGist); c != nil {
		return c.bound
	}
	if c := firstScanCandidate(candidates, scanCandidateGin); c != nil {
		return c.bound
	}
	if c := firstScanCandidate(candidates, scanCandidatePKInterval); c != nil {
		return c.bound
	}
	if c := firstScanCandidate(candidates, scanCandidateIndexInterval); c != nil {
		return c.bound
	}
	return nil
}

// selectCostedScanCandidate selects the lowest base-access estimate across the complete P3
// inventory. P6b's whole-pipeline rule subsequently recomputes the eligible single-relation winner
// after composing ordering and LIMIT/OFFSET; this helper supplies the provisional rule-1 choice.
// Candidates are already in canonical P0 tie order, so retaining the first exact-cost winner applies
// the kind/name tie-break without host iteration.
func selectCostedScanCandidate(candidates []scanCandidate, estimates []candidateEstimate, legacy *scanBound) *scanBound {
	if len(candidates) == 0 || len(candidates) != len(estimates) {
		return legacy
	}
	winner := -1
	for i := range candidates {
		if winner == -1 || estimates[i].cost < estimates[winner].cost ||
			(estimates[i].cost == estimates[winner].cost && estimates[i].empty && !estimates[winner].empty) {
			winner = i
		}
	}
	if winner == -1 {
		return legacy
	}
	return candidates[winner].bound
}

// scanBoundHasStorageOrder reports the scan-order capability used by ORDER BY/scan composition.
// Full, PK, PK-interval, and normalized GIN/GiST candidates emit table storage-key order. Ordered
// B-tree candidates and index interval sets emit their named index order instead.
func scanBoundHasStorageOrder(bound *scanBound) bool {
	return bound == nil || bound.pk != nil || bound.pkSet != nil || bound.gin != nil || bound.gist != nil
}

func (db *engine) buildIndexIntervalSetPlan(filter *rExpr, rel scopeRel, idx indexDef) *indexKeySetPlan {
	if filter == nil {
		return nil
	}
	// A PARTIAL index serves the set only when the WHERE implies its predicate (indexes.md §9.1);
	// the set's own disjunction is a NULL-rejecting conjunct on this relation's key.
	partialOK := idx.Predicate == nil || db.partialIndexImplied(filter, rel.table, rel.offset, idx)
	return db.buildIndexIntervalSetPlanConjuncts(flattenConjuncts(filter), rel, idx, nil, partialOK)
}

// buildIndexIntervalSetPlanConjuncts is buildIndexIntervalSetPlan over an AND-chain's conjuncts;
// siblings admits a sibling column as a member's source (an index-nested-loop inner). partialOK is the
// caller's proof that a PARTIAL index's predicate is implied (indexes.md §9.1, §9.3).
func (db *engine) buildIndexIntervalSetPlanConjuncts(conjuncts []*rExpr, rel scopeRel, idx indexDef, siblings columnRanges, partialOK bool) *indexKeySetPlan {
	if idx.Kind != indexBtree || (idx.Predicate != nil && !partialOK) {
		return nil
	}
	cols := idx.columnOrdinals()
	if cols == nil {
		return nil
	}
	members, hasSet := db.walkTupleMembers(conjuncts, rel, cols, siblings)
	if !hasSet {
		return nil
	}
	// slotOf is a key column's self-delimiting slot form (indexes.md §5.1): every keyable scalar,
	// container and enum type, collated text included, can be stepped over without knowing its value.
	snap := db.readSnap()
	slotOf := func(c int) (keySlot, bool) {
		return keySlotForType(rel.table.Columns[c].Type, rel.table.Columns[c].Collation != "", snap)
	}
	skippable := func(c int) bool {
		_, ok := slotOf(c)
		return ok
	}
	// A leading range, or a leading membership subquery (which widens to the whole index if it is
	// read before its fold), leaves the leading slot to be stepped over.
	if lead := members[0]; !skippable(cols[0]) && (intervalPlanHasRange(lead.specs, lead.clip) || specsHaveSubquery(lead.specs)) {
		return nil
	}
	// Suffix eligibility (cost.md §3 "Multi-column secondary indexes"): every key column from the
	// first member after the leading one that may go unconsumed or be a range onward is skipped.
	t := len(members)
	for i := 1; i < len(members); i++ {
		if members[i].specs != nil || !members[i].point {
			t = i
			break
		}
	}
	slots := make([]keySlot, len(cols))
	orders := make([]keyOrder, len(cols))
	allFixed := true
	for i, c := range cols {
		slot, skip := slotOf(c)
		if i >= t && !skip {
			return nil
		}
		allFixed = allFixed && rel.table.Columns[c].Type.peelWidth() > 0
		slots[i] = slot.withOrder(idx.keyOrder(i))
		orders[i] = idx.keyOrder(i)
	}
	return &indexKeySetPlan{nameKey: idx.Name, tuple: members, slots: slots, orders: orders, allFixed: allFixed}
}

// planMutationScan selects an UPDATE/DELETE target access path by cost (estimator.md §9.3): every
// legal candidate in the shared inventory is estimated over the same visible snapshot the scan reads,
// and the lowest scan-plus-residual estimate wins, the first in canonical kind/name order on an
// exact tie. Mutation-only work (assignments, checks, writes, RETURNING) is per affected row and
// identical across candidates, so it cannot change the winner and is not added. Execution calls this
// after uncorrelated filter folding; EXPLAIN calls it on its resolved (unfolded) filter. contradiction
// is the caller's stage-2 proof over the unfolded WHERE (whereContradicts), so both agree.
func (db *engine) planMutationScan(scope *string, table *catTable, filter *rExpr, contradiction bool) mutationScanPlan {
	plan := mutationScanPlan{filter: filter, scope: scope, contradiction: contradiction}
	if filter == nil {
		return plan
	}
	rel := scopeRel{label: table.Name, table: table, offset: 0, db: scope}
	candidates := inventorySingleRelationCandidates(filter, rel, db)
	plan.bound = selectCostedScanCandidate(candidates, db.estimateScanCandidates(candidates, rel, false), selectLegacyScanCandidate(candidates))
	return plan
}

// detectIntervalSet finds the first top-level AND conjunct that is a pure OR of intervals on one
// key. A leaf is one comparison or an AND of comparisons (BETWEEN's resolved shape). Other direct
// top-level comparisons on the same key become a global clip, implementing IN/OR ∩ range.
func detectIntervalSet(filter *rExpr, keyIdx int, keyType scalarType, coll *compiledCollation) (specs []intervalSpec, clip []boundTerm) {
	if filter == nil {
		return nil, nil
	}
	return detectIntervalSetConjuncts(flattenConjuncts(filter), keyIdx, keyType, coll, nil)
}

// detectIntervalSetConjuncts is detectIntervalSet over an AND-chain's conjuncts; siblings admits a
// sibling column as a source (an index-nested-loop inner, cost.md §3 "JOIN").
func detectIntervalSetConjuncts(conjuncts []*rExpr, keyIdx int, keyType scalarType, coll *compiledCollation, siblings columnRanges) (specs []intervalSpec, clip []boundTerm) {
	colColl := ""
	if coll != nil {
		colColl = coll.Name
	}
	found := -1
	for i, e := range conjuncts {
		if e.kind != reOr && e.kind != reInList && e.kind != reQuantified && e.kind != reSubquery && e.kind != reInitPlan && e.kind != reInValues {
			continue
		}
		if reduced, ok := reduceIntervalUnion(e, keyIdx, keyType, colColl, siblings); ok {
			specs, found = reduced, i
			break
		}
	}
	if found < 0 {
		return nil, nil
	}
	for i, e := range conjuncts {
		if i == found {
			continue
		}
		if t, ok := asBoundTerm(e, columnMatch(keyIdx), keyType, colColl, siblings); ok {
			clip = append(clip, t)
		}
	}
	return specs, clip
}

// detectTupleIntervalSet builds a composite-PK tuple interval set (cost.md §3 "Composite primary
// keys") over the PK members. nil unless some consumed member has a set.
func (db *engine) detectTupleIntervalSet(filter *rExpr, rel scopeRel) *pkKeySetPlan {
	if filter == nil {
		return nil
	}
	return db.detectTupleIntervalSetConjuncts(flattenConjuncts(filter), rel, nil)
}

// detectTupleIntervalSetConjuncts is detectTupleIntervalSet over an AND-chain's conjuncts; siblings
// admits a sibling column as a member's source (an index-nested-loop inner).
func (db *engine) detectTupleIntervalSetConjuncts(conjuncts []*rExpr, rel scopeRel, siblings columnRanges) *pkKeySetPlan {
	pk := rel.table.PKIndices()
	if len(pk) < 2 {
		return nil
	}
	plan := &pkKeySetPlan{memberCount: len(pk), allFixed: true}
	for _, ci := range pk {
		if rel.table.Columns[ci].Type.peelWidth() == 0 {
			plan.allFixed = false
		}
	}
	members, hasSet := db.walkTupleMembers(conjuncts, rel, pk, siblings)
	if !hasSet {
		return nil
	}
	plan.tuple = members
	return plan
}

// flattenConjuncts lists the top-level AND-chain's conjuncts in order.
func flattenConjuncts(filter *rExpr) []*rExpr {
	if filter == nil {
		return nil
	}
	var conjuncts []*rExpr
	var flatten func(*rExpr)
	flatten = func(e *rExpr) {
		if e.kind == reAnd {
			flatten(e.lhs)
			flatten(e.rhs)
			return
		}
		conjuncts = append(conjuncts, e)
	}
	flatten(filter)
	return conjuncts
}

// walkTupleMembers walks key columns cols in key order as tuple-set members (cost.md §3 "Composite
// primary keys"), each with its own set (the first reducing OR/IN/ANY conjunct) and clip (every
// direct comparison). A direct equality is the member's exact point, so a set that is not all points
// is dropped beside one and stays residual. A point member continues the walk; the first other member
// with a set or clip is the final member and ends it. hasSet reports that some consumed member has a
// set.
func (db *engine) walkTupleMembers(conjuncts []*rExpr, rel scopeRel, cols []int, siblings columnRanges) (members []tupleMember, hasSet bool) {
	for _, ci := range cols {
		ty, ok := rel.table.Columns[ci].Type.keyScalar()
		if !ok {
			break
		}
		coll, push := db.keyCollationCtx(rel.table.Columns[ci])
		if !push {
			break
		}
		colColl := ""
		if coll != nil {
			colColl = coll.Name
		}
		keyIdx := rel.offset + ci
		var specs []intervalSpec
		found := -1
		for i, e := range conjuncts {
			if e.kind != reOr && e.kind != reInList && e.kind != reQuantified && e.kind != reSubquery && e.kind != reInitPlan && e.kind != reInValues {
				continue
			}
			if reduced, ok := reduceIntervalUnion(e, keyIdx, ty, colColl, siblings); ok {
				specs, found = reduced, i
				break
			}
		}
		var clip []boundTerm
		hasEq := false
		for i, e := range conjuncts {
			if i == found {
				continue
			}
			if t, ok := asBoundTerm(e, columnMatch(keyIdx), ty, colColl, siblings); ok {
				clip = append(clip, t)
				hasEq = hasEq || t.op == opEq
			}
		}
		points := specs != nil && pointSpecs(specs)
		if hasEq && !points {
			specs = nil
		}
		m := tupleMember{name: rel.table.Columns[ci].Name, column: ci, colType: ty, coll: coll, host: rel.table.Columns[ci].Type.hostKeyUse(), specs: specs, clip: clip}
		if hasEq || points {
			m.point = true
			members = append(members, m)
			hasSet = hasSet || specs != nil
			continue
		}
		if specs != nil || len(clip) > 0 {
			members = append(members, m)
			hasSet = hasSet || specs != nil
		}
		break
	}
	return members, hasSet
}

// pointSpecs reports whether every disjunct is a point: an `= ANY` array or a conjunction of
// equalities.
func pointSpecs(specs []intervalSpec) bool {
	for _, spec := range specs {
		if spec.array != nil {
			continue
		}
		if len(spec.terms) == 0 {
			return false
		}
		for _, t := range spec.terms {
			if t.op != opEq {
				return false
			}
		}
	}
	return true
}

func reduceIntervalUnion(e *rExpr, keyIdx int, keyType scalarType, colColl string, siblings columnRanges) ([]intervalSpec, bool) {
	if e == nil {
		return nil, false
	}
	if e.kind == reOr {
		l, lok := reduceIntervalUnion(e.lhs, keyIdx, keyType, colColl, siblings)
		if !lok {
			return nil, false
		}
		r, rok := reduceIntervalUnion(e.rhs, keyIdx, keyType, colColl, siblings)
		if !rok {
			return nil, false
		}
		return append(l, r...), true
	}
	if e.kind == reInList {
		specs := make([]intervalSpec, 0, len(e.sargs))
		for _, operand := range e.sargs {
			reduced, ok := reduceIntervalUnion(operand, keyIdx, keyType, colColl, siblings)
			if !ok {
				return nil, false
			}
			specs = append(specs, reduced...)
		}
		return specs, true
	}
	if spec, ok := asArrayPointSpec(e, keyIdx, keyType, colColl, siblings); ok {
		return []intervalSpec{spec}, true
	}
	// A leaf is an AND of same-key comparisons (BETWEEN's resolved shape) and at most one `= ANY`
	// array, whose points those comparisons clip.
	var terms []boundTerm
	var array *rExpr
	var walk func(*rExpr) bool
	walk = func(x *rExpr) bool {
		if x.kind == reAnd {
			return walk(x.lhs) && walk(x.rhs)
		}
		if t, ok := asBoundTerm(x, columnMatch(keyIdx), keyType, colColl, siblings); ok {
			terms = append(terms, t)
			return true
		}
		if array == nil {
			if spec, ok := asArrayPointSpec(x, keyIdx, keyType, colColl, siblings); ok {
				array = spec.array
				return true
			}
		}
		return false
	}
	if walk(e) && (len(terms) > 0 || array != nil) {
		return []intervalSpec{{terms: terms, array: array}}, true
	}
	return nil, false
}

// asArrayPointSpec reports whether e is `key = ANY(array)` whose array elements are points of the
// key (cost.md §3 "OR / IN-list"): ANY (not ALL) equality on the bare key column, the key's own
// collation (as asBoundTerm), and an array that is constant for the whole scan. The element type is
// exactly the key's type, or a promoted type whose values convert exactly to the key (elemPromoted);
// a promoted array must be readable as a value, since its elements convert through pointValue.
func asArrayPointSpec(e *rExpr, keyIdx int, keyType scalarType, colColl string, siblings columnRanges) (intervalSpec, bool) {
	if (e.kind == reSubquery || e.kind == reInitPlan || e.kind == reInValues) && isSubqueryPointSource(e, keyIdx, colColl) {
		return intervalSpec{array: e}, true
	}
	if e.kind != reQuantified || e.op != opEq || e.quantAll || e.rowWise || !(e.elemExact || e.elemPromoted) || !isColumn(e.lhs, keyIdx) {
		return intervalSpec{}, false
	}
	cmpColl := ""
	if e.collation != nil {
		cmpColl = e.collation.Name
	}
	if cmpColl != colColl || !isArrayPointSource(e.rhs, keyType, e.elemExact, siblings) {
		return intervalSpec{}, false
	}
	return intervalSpec{array: e.rhs}, true
}

// specsHaveSubquery reports a membership-subquery point source among an interval set's disjuncts.
func specsHaveSubquery(specs []intervalSpec) bool {
	for _, spec := range specs {
		if spec.array != nil && (spec.array.kind == reSubquery || spec.array.kind == reInitPlan || spec.array.kind == reInValues) {
			return true
		}
	}
	return false
}

// isSubqueryPointSource reports whether e is an uncorrelated membership subquery whose value list is
// a key's point source once folded (cost.md §3 "OR / IN-list"): `key IN (SELECT …)` or `key =
// ANY(SELECT …)` with a single column of the key's type (or a point-promotable one), on the
// bare key column, or the folded `IN` list a mutation plans over. Its values are read after the fold
// replaces the node in place; an IN compares by byte identity, so a collated key is left alone.
func isSubqueryPointSource(e *rExpr, keyIdx int, colColl string) bool {
	if !(e.elemExact || e.elemPromoted) || e.rowValued || !isColumn(e.lhs, keyIdx) {
		return false
	}
	if e.kind == reInValues {
		return !e.negated && colColl == ""
	}
	// The same subquery after the uncorrelated pass (a mutation plans its bound after it) is
	// uncorrelated by construction.
	if e.kind != reInitPlan && queryPlanReferencesOuter(e.subPlan, 0) {
		return false
	}
	switch e.subKind {
	case sqIn:
		return !e.negated && colColl == ""
	case sqQuantified:
		cmpColl := ""
		if e.collation != nil {
			cmpColl = e.collation.Name
		}
		return e.op == opEq && !e.quantAll && cmpColl == colColl
	}
	return false
}

// isArrayPointSource reports whether an `= ANY` array operand is constant for the whole scan and
// readable without evaluation: a bind parameter, a folded array constant, a NULL, a correlated
// outer column, or — for an exact element type only — a one-dimensional ARRAY[...] whose every
// element is a constant key source.
func isArrayPointSource(e *rExpr, keyType scalarType, exact bool, siblings columnRanges) bool {
	switch e.kind {
	case reParam, reConstArray, reConstNull, reOuterColumn:
		return true
	case reColumn:
		// Index-nested-loop: a sibling array column of the selected physical-left relation.
		return siblings.contains(e.index)
	case reArray:
		if e.nested || !exact {
			return false
		}
		for _, elem := range e.sargs {
			if !isConstSource(elem, keyType, siblings) {
				return false
			}
		}
		return true
	}
	return false
}

// pointPromotable reports whether `key = ANY(elem[])` over a key of type key and elements of a
// different type elem still reads as key points (cost.md §3 "OR / IN-list"): every element value
// either converts exactly to the key's type or equals no key value. That holds for integers of
// different widths, integers against decimals, and floats of different widths. A membership
// subquery uses the same rule as an array (memory.md §5.4).
func pointPromotable(key, elem scalarType) bool {
	if key.IsFloat() && elem.IsFloat() {
		return key != elem
	}
	return (key.IsInteger() || key.IsDecimal()) && (elem.IsInteger() || elem.IsDecimal()) &&
		!(key.IsDecimal() && elem.IsDecimal())
}

// pointValue converts an element value of a `key = ANY(array)` to the key's type (cost.md §3 "OR /
// IN-list"). ok=false means no key value can equal the element — an integer outside the key's width,
// a decimal with a fractional part or outside i64 — so it contributes no point. A NULL, and a value
// already of the key's type, pass through unchanged. A float element of the other width widens
// (f32 → f64, always exact) or narrows (f64 → f32, only when exact; a NaN maps to NaN).
func pointValue(keyType scalarType, v Value) (Value, bool) {
	switch {
	case v.kind == ValNull:
		return v, true
	case keyType.IsInteger() && v.kind == ValInt:
		return v, keyType.InRange(v.num)
	case keyType.IsInteger() && v.kind == ValDecimal:
		d := *v.decimal()
		n, ok := d.toInt64Round()
		if !ok || decimalFromInt64(n).Cmp(d) != 0 || !keyType.InRange(n) {
			return Value{}, false
		}
		return IntValue(n), true
	case keyType.IsDecimal() && v.kind == ValInt:
		return DecimalValue(decimalFromInt64(v.num)), true
	case keyType.IsFloat64() && v.kind == ValFloat32:
		return Float64Value(float64(v.f32())), true
	case keyType.IsFloat32() && v.kind == ValFloat64:
		f := v.f64()
		n := float32(f)
		if !math.IsNaN(f) && float64(n) != f {
			return Value{}, false
		}
		return Float32Value(n), true
	}
	return v, true
}

// arrayPointKeys encodes an array spec's elements as key points, in element order: a NULL array,
// a NULL element, and an element no key can equal (an out-of-range integer, a non-integral decimal
// against an integer key, an unmapped collated text) contribute no point, exactly as the equivalent
// IN-list's disjuncts would.
func arrayPointKeys(keyType scalarType, hu *hostKeyUse, src *rExpr, params []Value, outer []storedRow, coll *compiledCollation, left storedRow) ([][]byte, bool) {
	var keys [][]byte
	switch src.kind {
	case reSubquery:
		// A membership subquery not yet folded has no value list: the caller widens to every key.
		return nil, false
	case reQuantified:
		// A folded `= ANY(SELECT …)`: the constant array the fold produced.
		return arrayPointKeys(keyType, hu, src.rhs, params, outer, coll, left)
	case reInValues:
		return valuePointKeys(keyType, hu, membershipList{flat: src.list}, coll), true
	case reInitPlan:
		// A bound-capable subquery ran when its block was set up (runBoundCapableInits); one not yet
		// run has no value list, and the caller widens to every key.
		if !src.init.ran {
			return nil, false
		}
		return valuePointKeys(keyType, hu, src.init.members, coll), true
	}
	if src.kind == reArray {
		for _, elem := range src.sargs {
			if key, isNull, ok := encodeProbeKey(keyType, hu, elem, params, outer, coll, left, nil); ok && !isNull {
				keys = append(keys, key)
			}
		}
		return keys, true
	}
	var v Value
	switch src.kind {
	case reParam:
		v = params[src.index]
	case reOuterColumn:
		v = outer[len(outer)-src.level][src.index]
	case reConstArray:
		v = src.literal
	case reColumn:
		// Index-nested-loop: the sibling column of the current combined left-hand row.
		if src.index < len(left) {
			v = left[src.index]
		}
	}
	if v.kind != ValArray {
		return nil, true
	}
	return valuePointKeys(keyType, hu, membershipList{flat: v.arrayVal().Elements}, coll), true
}

// valuePointKeys encodes element values as key points, in order: a NULL element and one no key can
// equal contribute none.
func valuePointKeys(keyType scalarType, hu *hostKeyUse, elems membershipList, coll *compiledCollation) [][]byte {
	var keys [][]byte
	for i := range elems.len() {
		elem := elems.at(i)
		if hu != nil {
			// A host key use (layout-classes.md §13.7 7i item 6): an element its class cannot hold is
			// no point.
			if elem.IsNull() {
				continue
			}
			if key, _, empty, _ := hu.probe(elem, opEq); !empty {
				keys = append(keys, key)
			}
			continue
		}
		point, ok := pointValue(keyType, elem)
		if !ok {
			continue
		}
		if key, isNull, ok := encodeValueKey(keyType, point, coll); ok && !isNull {
			keys = append(keys, key)
		}
	}
	return keys
}

// detectINLBound detects an index-nested-loop scan bound for a join inner relation rel (cost.md §3
// "JOIN"): a primary-key (or leading secondary-index column) comparison to a SIBLING column of an
// EARLIER join relation, taken from the join's `on` predicate OR the `whereFilter`. Unlike
// detectScanBound (constants only), this admits a bare sibling column (a reColumn whose global index
// is < rel.offset), resolved per outer row from the current combined left-hand row — the join analog
// of a correlated subquery's outer reference (query.correlated_pushdown). So the inner relation seeks
// per outer row instead of full-scanning for every outer row: O(N·M) → O(N·log M).
//
// Returns non-nil only when the resulting bound has >= 1 sibling term (a reColumn src); a
// constant-only bound is the ordinary once-materialized relBounds path. Constant terms on the same
// key ride along and tighten the per-outer-row seek. The whole on/where stays the residual filter (a
// superset), so the ROWS are unchanged; only the inner re-scan cost drops. Caller restricts this to
// a base table that is the right/nullable side of an INNER/CROSS/LEFT join.
func (plan *selectPlan) detectINLBound(onIndex int, rel scopeRel, db *engine) *scanBound {
	candidates := plan.inventoryINLCandidates(onIndex, plan.filter, rel, columnRanges{{start: 0, end: rel.offset}}, db)
	if len(candidates) == 0 {
		return nil
	}
	return candidates[0].bound
}

// partialIndexImplied reports whether the WHERE filter implies a partial index's resolved predicate
// (indexes.md §9.1). An index whose predicate does not resolve (an unparsable one) is never implied.
func (db *engine) partialIndexImplied(filter *rExpr, table *catTable, offset int, idx indexDef) bool {
	rindex, err := db.resolveIndex(table, idx)
	if err != nil || rindex.Predicate == nil {
		return false
	}
	return filterImpliesPredicate(filter, rindex.Predicate, offset)
}

// inlPartialAdmissible reports whether a PARTIAL index may serve as an index-nested-loop inner
// (indexes.md §9.3): the join's own on must imply its predicate, or on together with the where must
// imply a NULL-rejecting predicate. A WHERE conjunct holds only for the final rows, and a later outer
// join may NULL-extend this relation; a NULL-rejecting predicate makes every such row fail the
// implied WHERE anyway.
func (db *engine) inlPartialAdmissible(on, whereFilter *rExpr, rel scopeRel, idx indexDef) bool {
	rindex, err := db.resolveIndex(rel.table, idx)
	if err != nil || rindex.Predicate == nil {
		return false
	}
	pred := rindex.Predicate
	if on != nil && filterImpliesPredicate(on, pred, rel.offset) {
		return true
	}
	var filters []*rExpr
	if on != nil {
		filters = append(filters, on)
	}
	if whereFilter != nil {
		filters = append(filters, whereFilter)
	}
	return predicateRejectsNull(pred) && filtersImplyPredicate(filters, pred, rel.offset)
}

// inventoryINLCandidates returns every sibling-dependent access path for rel in canonical
// estimator order. siblingColumns is the selected physical-left relation's logical slot interval;
// this is deliberately independent of FROM ordinal so P7 can cost the reverse orientation.
func (plan *selectPlan) inventoryINLCandidates(onIndex int, whereFilter *rExpr, rel scopeRel, siblingColumns columnRanges, db *engine) []scanCandidate {
	// A host-attached inner relation full-scans per outer row (attached-databases.md §8).
	if rel.isAttachment() {
		return nil
	}
	var on *rExpr
	if onIndex >= 0 {
		on = plan.joins[onIndex].on
	}
	collect := func(keyIdx int, ty scalarType, coll *compiledCollation) []boundTerm {
		colColl := ""
		if coll != nil {
			colColl = coll.Name
		}
		var terms []boundTerm
		var walk func(e *rExpr)
		walk = func(e *rExpr) {
			if e == nil {
				return
			}
			if e.kind == reAnd {
				walk(e.lhs)
				walk(e.rhs)
				return
			}
			if t, ok := asBoundTerm(e, columnMatch(keyIdx), ty, colColl, siblingColumns); ok {
				terms = append(terms, t)
			}
		}
		walk(on)
		walk(whereFilter)
		return terms
	}
	hasSibling := func(terms []boundTerm) bool {
		for _, t := range terms {
			if t.src.kind == reColumn {
				return true
			}
		}
		return false
	}
	candidates := make([]scanCandidate, 0, 1+len(rel.table.Indexes))
	// Primary-key bound first (the row's own key — range-capable, strictly cheaper).
	if bp := db.detectPKBound([]*rExpr{on, whereFilter}, rel, siblingColumns); bp != nil {
		has := false
		for _, ec := range bp.eqCols {
			for _, src := range ec.srcs {
				if src.kind == reColumn {
					has = true
				}
			}
			if hasSibling(ec.ranges) {
				has = true
			}
		}
		if hasSibling(bp.rangeTerms) {
			has = true
		}
		if has {
			candidates = append(candidates, storageOrderCandidate(scanCandidatePK, "", &scanBound{pk: bp}, whereFilter))
		}
	}
	// Every leading secondary-index equality bound to the selected sibling.
	for _, idx := range rel.table.Indexes {
		if idx.Kind != indexBtree {
			continue
		}
		// A PARTIAL index holds only its qualifying rows (indexes.md §9), so it is an INL inner only
		// when the join's conditions imply its predicate (§9.3). One whose predicate did not parse
		// never resolves, so it stays out.
		if idx.Predicate != nil && !db.inlPartialAdmissible(on, whereFilter, rel, idx) {
			continue
		}
		// The index-nested-loop sibling bound is column-only this slice (an expression index takes
		// the access-predicate path — indexes.md §5; an INL bound over an expression key is a follow-on).
		cols := idx.columnOrdinals()
		if cols == nil {
			continue
		}
		ci := cols[0]
		ty, ok := rel.table.Columns[ci].Type.keyScalar()
		if !ok {
			continue
		}
		// Every trailing column is skipped by its self-delimiting slot (indexes.md §5.1).
		suffix := make([]keySlot, 0, len(cols)-1)
		unskippableTail := false
		for j, c := range cols[1:] {
			col := rel.table.Columns[c]
			slot, ok := keySlotForType(col.Type, col.Collation != "", db.readSnap())
			if !ok {
				unskippableTail = true
				break
			}
			suffix = append(suffix, slot.withOrder(idx.keyOrder(j+1)))
		}
		if unskippableTail {
			continue
		}
		coll, push := db.keyCollationCtx(rel.table.Columns[ci])
		if !push {
			continue
		}
		terms := collect(rel.offset+ci, ty, coll)
		var eqs []*rExpr
		siblingEq := false
		for _, t := range terms {
			if t.op == opEq {
				eqs = append(eqs, t.src)
				if t.src.kind == reColumn {
					siblingEq = true
				}
			}
		}
		if siblingEq {
			// This slice keeps the index-nested-loop bound single-column-equality (a leading key
			// column bound to a sibling); a multi-column / range INL bound is a follow-on (cost.md
			// §3 "index-nested-loop"). suffix holds the trailing columns' slots (columns[1:]),
			// skipped past the single equality slot.
			bound := &scanBound{index: &indexBoundPlan{
				nameKey: idx.Name,
				eqCols:  []indexEqCol{{colType: ty, coll: coll, host: rel.table.Columns[ci].Type.hostKeyUse(), srcs: eqs, order: idx.keyOrder(0)}},
				suffix:  suffix,
			}}
			candidates = append(candidates, indexOrderCandidate(scanCandidateBtree, bound.index.nameKey, bound, whereFilter))
		}
	}
	// Interval and tuple sets bound to a sibling (cost.md §3 "JOIN"): a PK or index set one of whose
	// sources is a sibling column — `id = ANY(s.ids)`, `tenant = s.tenant AND id IN (1, 2)` — is
	// evaluated per outer row. A set with constant sources only is the ordinary relation bound.
	conjuncts := append(flattenConjuncts(on), flattenConjuncts(whereFilter)...)
	pkSet := db.detectTupleIntervalSetConjuncts(conjuncts, rel, siblingColumns)
	if pkLocal := rel.table.PrimaryKeyIndex(); pkLocal >= 0 {
		if sty, ok := rel.table.Columns[pkLocal].Type.keyScalar(); ok {
			if coll, push := db.keyCollationCtx(rel.table.Columns[pkLocal]); push {
				if specs, clip := detectIntervalSetConjuncts(conjuncts, rel.offset+pkLocal, sty, coll, siblingColumns); specs != nil {
					pkSet = &pkKeySetPlan{pkType: sty, coll: coll, host: rel.table.Columns[pkLocal].Type.hostKeyUse(), specs: specs, clip: clip}
				}
			}
		}
	}
	if pkSet != nil && keySetUsesSibling(pkSet.specs, pkSet.clip, pkSet.tuple) {
		candidates = append(candidates, storageOrderCandidate(scanCandidatePKInterval, "", &scanBound{pkSet: pkSet}, whereFilter))
	}
	for _, idx := range rel.table.Indexes {
		if is := db.buildIndexIntervalSetPlanConjuncts(conjuncts, rel, idx, siblingColumns, idx.Predicate == nil || db.inlPartialAdmissible(on, whereFilter, rel, idx)); is != nil && keySetUsesSibling(nil, nil, is.tuple) {
			candidates = append(candidates, indexOrderCandidate(scanCandidateIndexInterval, is.nameKey, &scanBound{indexSet: is}, whereFilter))
		}
	}
	// Opclass sibling bounds follow the cheaper primary-key and ordered-B-tree paths. GiST precedes
	// GIN, matching the ordinary SELECT access-path precedence; each detector admits only a bare
	// column from an earlier sibling, never the indexed relation itself or a later relation.
	filters := []*rExpr{on, whereFilter}
	for _, idx := range rel.table.Indexes {
		if idx.Kind != indexGist || len(idx.Keys) != 1 || !opclassDepsCurrent(rel.table.Columns, &idx) {
			continue
		}
		k := idx.Keys[0]
		colTy := k.gistType(rel.table.Columns)
		hostClass := colTy.hostPath() && !colTy.Host.gistScalar()
		if idx.Predicate != nil {
			// A partial index justified by WHERE could hide an error in
			// the host ON call. In that case require ON alone to imply it.
			proof := whereFilter
			if hostClass && plan.joinMayTrap() {
				proof = nil
			}
			if !db.inlPartialAdmissible(on, proof, rel, idx) {
				continue
			}
		}
		key := columnMatch(rel.offset + k.Col)
		probes := filters
		if k.Expr != nil {
			ri, err := db.resolveIndex(rel.catalogTable(), idx)
			if err != nil {
				continue
			}
			key = exprMatch(ri.Keys[0].Expr, rel.offset)
			if rel.nullable {
				// An unmatched row can satisfy a non-strict expression in WHERE.
				probes = filters[:1] // ON only
			}
		}
		for _, filter := range probes {
			if hostClass {
				g := colTy.Host.entry.gistNamed(k.GistName)
				if filter == nil || !g.usable() || colTy.Host.entry.unavailable != "" || (filter == whereFilter && plan.joinMayTrap()) {
					continue
				}
				if _, probe, ok := gistHostMatch(filter, key, g, siblingColumns); ok {
					source := onIndex
					if filter == whereFilter {
						source = -1
					}
					comp := gistComp{strategy: gistHost, key: key, host: g, probe: probe}
					bound := &scanBound{gist: &gistBoundPlan{nameKey: idx.Name, comps: []gistComp{comp}, hostOnIndex: source}}
					candidates = append(candidates, storageOrderCandidate(scanCandidateGist, idx.Name, bound, whereFilter))
					break
				}
			} else if colTy.IsRange() {
				if s, _, ok := gistSiblingMatch(filter, key, siblingColumns); ok {
					bound := &scanBound{gist: &gistBoundPlan{nameKey: idx.Name, comps: []gistComp{{strategy: s, key: key}}}}
					candidates = append(candidates, storageOrderCandidate(scanCandidateGist, bound.gist.nameKey, bound, whereFilter))
					break
				}
			} else if isGistScalarType(colTy) {
				if _, _, ok := gistScalarSiblingMatch(filter, key, siblingColumns); ok {
					bound := &scanBound{gist: &gistBoundPlan{nameKey: idx.Name, comps: []gistComp{{strategy: gistEqual, key: key, scalarType: colTy.ScalarTy(), hostKey: colTy.hostKeyUse()}}}}
					candidates = append(candidates, storageOrderCandidate(scanCandidateGist, bound.gist.nameKey, bound, whereFilter))
					break
				}
			}
		}
	}
	for _, idx := range rel.table.Indexes {
		if idx.Kind != indexGin || !opclassDepsCurrent(rel.table.Columns, &idx) {
			continue
		}
		cols := idx.columnOrdinals()
		// Each key column in key order; the first with a sibling-operand conjunct is the bound.
	columns:
		for pos, ci := range cols {
			colGlobal := rel.offset + ci
			at := rel.table.Columns[ci].Type
			opc, isGin := ginOpclassFor(at)
			if !isGin {
				continue
			}
			for _, filter := range filters {
				if s, _, ok := ginSiblingMatch(filter, colGlobal, opc, siblingColumns); ok {
					bound := &scanBound{gin: newGinBoundPlan(idx.Name, at, s, colGlobal)}
					bound.gin.tag, bound.gin.tagged = ginColumnTag(len(cols), pos)
					candidates = append(candidates, storageOrderCandidate(scanCandidateGin, bound.gin.nameKey, bound, whereFilter))
					break columns
				}
			}
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i].identity, candidates[j].identity
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		return bytes.Compare([]byte(a.indexName), []byte(b.indexName)) < 0
	})
	return candidates
}

// keySetUsesSibling reports an interval or tuple set with a sibling column among its sources (a
// comparison source, an array operand, or an ARRAY[...] element): an index-nested-loop set.
func keySetUsesSibling(specs []intervalSpec, clip []boundTerm, tuple []tupleMember) bool {
	termsUse := func(terms []boundTerm) bool {
		for _, t := range terms {
			if t.src.kind == reColumn {
				return true
			}
		}
		return false
	}
	specsUse := func(specs []intervalSpec) bool {
		for _, spec := range specs {
			if termsUse(spec.terms) {
				return true
			}
			if a := spec.array; a != nil {
				if a.kind == reColumn {
					return true
				}
				if a.kind == reArray {
					for _, elem := range a.sargs {
						if elem.kind == reColumn {
							return true
						}
					}
				}
			}
		}
		return false
	}
	if specsUse(specs) || termsUse(clip) {
		return true
	}
	for _, m := range tuple {
		if specsUse(m.specs) || termsUse(m.clip) {
			return true
		}
	}
	return false
}

// keyCollationCtx reports the collation a key over col is STORED under, deciding whether — and how —
// a comparison bound may push down to that key (spec/design/collation.md §8/§12). Three outcomes:
//   - (nil, true)  — col is C (or non-text): the key is raw bytes (encoding.md §2.4), always
//     pushable, the unchanged fast path.
//   - (coll, true) — col is collated and the collation is Full (its file pin matches the loaded
//     bundle): the key is the UCA sort key (encoding.md §2.12), pushable using coll to encode the
//     probe in the same form.
//   - (nil, false) — col is collated but Skewed (its file pin differs from the loaded bundle): push
//     is REFUSED. The scan stays a full heap-scan that recomputes against the LOADED table (the
//     read-safety rule §12; seeking a loaded-version probe in a file-version B-tree would mis-match —
//     the tripwire suites/collation/skew.test stays green only because this refuses). An
//     unresolvable collation likewise refuses rather than mis-encoding.
func (db *engine) keyCollationCtx(col catColumn) (*compiledCollation, bool) {
	if col.Collation == "" {
		return nil, true
	}
	snap := db.readSnap()
	if _, _, _, _, skewed := snap.collationSkew(col.Collation); skewed {
		return nil, false
	}
	if c := snap.resolveCollation(col.Collation); c != nil {
		return c, true
	}
	return nil, false
}

// buildGinBoundForIndex inventories one GIN index when its array column has an accelerable conjunct
// (`col @> const`, `col && const`, `const = ANY(col)`, or `col = const`). The complete inventory
// calls it once per catalog index; legacy selection later chooses the lowest name.
func buildGinBoundForIndex(filter *rExpr, idx indexDef, columns []catColumn, offset int) *ginBoundPlan {
	if filter == nil || idx.Kind != indexGin || !opclassDepsCurrent(columns, &idx) {
		// A host opclass no longer the one that built the terms: never read (§7 step 7e).
		return nil
	}
	cols := idx.columnOrdinals()
	// A multi-column index serves a query on any of its columns (gin.md §4.4): every key column, in
	// key order, with a single accelerable conjunct — one is the ordinary bound, two or more one
	// combined gather; failing that, the first with a disjunctive one (§6.3).
	var first *ginBoundPlan
	var matched []ginArm
	for pos, ci := range cols {
		at := columns[ci].Type
		opc, isGin := ginOpclassFor(at)
		if !isGin {
			continue // a GIN column is always an array or jsonb (the CREATE INDEX gate); defensive
		}
		if s, _, ok := ginMatch(filter, offset+ci, opc); ok {
			gb := newGinBoundPlan(idx.Name, at, s, offset+ci)
			gb.tag, gb.tagged = ginColumnTag(len(cols), pos)
			if first == nil {
				first = gb
			}
			matched = append(matched, gb.singleArm())
		}
	}
	if first != nil {
		if len(matched) > 1 {
			first.andCols = matched
		}
		return first
	}
	// No single accelerable conjunct: an OR conjunct whose every arm is one (an IN list over the
	// column) bounds the scan by the union of the arms' gathers (gin.md §6.3).
	for pos, ci := range cols {
		at := columns[ci].Type
		opc, isGin := ginOpclassFor(at)
		if !isGin {
			continue
		}
		colGlobal := offset + ci
		or := ginOrMatch(filter, colGlobal, opc)
		if or == nil {
			continue
		}
		gb := newGinBoundPlan(idx.Name, at, 0, colGlobal)
		gb.tag, gb.tagged = ginColumnTag(len(cols), pos)
		var arms []ginArm
		for _, arm := range ginOrArms(or) {
			s, _, _ := ginMatch(arm, colGlobal, opc)
			arms = append(arms, ginArm{strategy: s, nameKey: idx.Name, opclass: gb.opclass(), colGlobal: colGlobal, tag: gb.tag, tagged: gb.tagged})
		}
		gb.strategy = arms[0].strategy
		gb.orArms = arms
		return gb
	}
	return nil
}

// ginOrMatch finds the disjunctive GIN conjunct (gin.md §6.3): the first conjunct of the WHERE
// AND-chain that is an OR (an IN list over the column desugars to one) every one of whose disjuncts
// — flattened left to right — holds a constant accelerable conjunct on the indexed column
// (ginMatch). Returns the OR node; ginOrArms lists its disjuncts.
func ginOrMatch(filter *rExpr, colGlobal int, opclass ginOpclass) *rExpr {
	if filter == nil {
		return nil
	}
	switch filter.kind {
	case reAnd:
		if or := ginOrMatch(filter.lhs, colGlobal, opclass); or != nil {
			return or
		}
		return ginOrMatch(filter.rhs, colGlobal, opclass)
	case reOr, reInList:
		for _, arm := range ginOrArms(filter) {
			if _, _, ok := ginMatch(arm, colGlobal, opclass); !ok {
				return nil
			}
		}
		return filter
	}
	return nil
}

// ginOrArms is the disjuncts of an OR node (or an IN list's chain), flattened in source order.
func ginOrArms(or *rExpr) []*rExpr {
	var arms []*rExpr
	flattenEstimatorBoolean(or, reOr, &arms)
	return arms
}

// ginBoundQuery recovers the query node a constant GIN bound gathers from in the plan's filter at
// execution: the single conjunct's query operand, or a disjunctive bound's OR node (gin.md §6.3).
// Plan time and execution use the same matchers, so they agree on the conjunct by construction.
func ginBoundQuery(filter *rExpr, gb *ginBoundPlan) *rExpr {
	if len(gb.andCols) > 0 {
		// A combined bound re-finds each column's conjunct in the whole filter (gin.md §4.4).
		for _, col := range gb.andCols {
			if _, _, ok := ginMatch(filter, col.colGlobal, col.opclass); !ok {
				return nil
			}
		}
		return filter
	}
	if len(gb.orArms) == 0 {
		if _, q, ok := ginMatch(filter, gb.colGlobal, gb.opclass()); ok {
			return q
		}
		return nil
	}
	return ginOrMatchArms(filter, gb.orArms)
}

// ginOrMatchArms is the OR conjunct a disjunctive bound was built from, recovered at execution
// (gin.md §6.3): the first conjunct of the AND-chain that is an OR whose disjuncts, flattened left
// to right, are exactly the bound's arms, each accepted by its arm's (index, column) under the
// arm's strategy. Plan time takes the first OR every arm of which resolves, so the two agree by
// construction.
func ginOrMatchArms(filter *rExpr, arms []ginArm) *rExpr {
	if filter == nil {
		return nil
	}
	switch filter.kind {
	case reAnd:
		if or := ginOrMatchArms(filter.lhs, arms); or != nil {
			return or
		}
		return ginOrMatchArms(filter.rhs, arms)
	case reOr, reInList:
		disjuncts := ginOrArms(filter)
		if len(disjuncts) != len(arms) {
			return nil
		}
		for i, d := range disjuncts {
			s, _, ok := ginMatch(d, arms[i].colGlobal, arms[i].opclass)
			if !ok || s != arms[i].strategy {
				return nil
			}
		}
		return filter
	}
	return nil
}

// ginKeyColumn is one GIN key column a multi-arm bound's disjunct may resolve to.
type ginKeyColumn struct {
	tag       byte
	tagged    bool
	colGlobal int
	opclass   ginOpclass
}

// buildGinMultiArmBound is the multi-arm GIN bound of a relation with no other GIN candidate
// (gin.md §6.3, query.gin_bitmap_or): the first OR conjunct of the AND-chain every disjunct of which
// resolves to a GIN (index, key column) — the indexes in name byte order, each one's key columns in
// key order, the first the single-bound matcher accepts. Each arm gathers through its own index.
func buildGinMultiArmBound(filter *rExpr, rel scopeRel) *ginBoundPlan {
	if filter == nil {
		return nil
	}
	type servingIndex struct {
		name  string
		keyed []ginKeyColumn
	}
	var serving []servingIndex
	for _, idx := range rel.table.Indexes {
		if idx.Kind != indexGin || !opclassDepsCurrent(rel.table.Columns, &idx) {
			continue
		}
		cols := idx.columnOrdinals()
		if cols == nil {
			continue
		}
		var keyed []ginKeyColumn
		for pos, ci := range cols {
			opclass, ok := ginOpclassFor(rel.table.Columns[ci].Type)
			if !ok {
				continue
			}
			tag, tagged := ginColumnTag(len(cols), pos)
			keyed = append(keyed, ginKeyColumn{tag: tag, tagged: tagged, colGlobal: rel.offset + ci, opclass: opclass})
		}
		serving = append(serving, servingIndex{name: idx.Name, keyed: keyed})
	}
	sort.SliceStable(serving, func(i, j int) bool {
		return bytes.Compare([]byte(serving[i].name), []byte(serving[j].name)) < 0
	})
	resolve := func(d *rExpr) (ginArm, bool) {
		for _, si := range serving {
			for _, k := range si.keyed {
				if s, _, ok := ginMatch(d, k.colGlobal, k.opclass); ok {
					return ginArm{strategy: s, nameKey: si.name, opclass: k.opclass, colGlobal: k.colGlobal, tag: k.tag, tagged: k.tagged}, true
				}
			}
		}
		return ginArm{}, false
	}
	var conjuncts []*rExpr
	flattenEstimatorBoolean(filter, reAnd, &conjuncts)
	for _, conjunct := range conjuncts {
		if conjunct.kind != reOr && conjunct.kind != reInList {
			continue
		}
		var arms []ginArm
		for _, d := range ginOrArms(conjunct) {
			arm, ok := resolve(d)
			if !ok {
				arms = nil
				break
			}
			arms = append(arms, arm)
		}
		if len(arms) == 0 {
			continue
		}
		first := arms[0]
		gb := &ginBoundPlan{
			strategy: first.strategy, colGlobal: first.colGlobal, jsonb: first.opclass.jsonb, host: first.opclass.host,
			tag: first.tag, tagged: first.tagged, orArms: arms,
		}
		gb.nameKey = strings.Join(gb.indexNames(), ", ")
		return gb
	}
	return nil
}

// newGinBoundPlan builds the plan for one GIN index over a column of type colTy (an array — array_ops
// — or jsonb — jsonb_ops).
func newGinBoundPlan(name string, colTy dataType, s ginStrategy, colGlobal int) *ginBoundPlan {
	opclass, _ := ginOpclassFor(colTy)
	return &ginBoundPlan{nameKey: name, strategy: s, colGlobal: colGlobal, jsonb: opclass.jsonb, host: opclass.host}
}

// ginMatch finds the first WHERE AND-chain conjunct a GIN index on colGlobal accelerates
// (spec/design/gin.md §6): `col @> Q` (contains), `col && Q` (overlaps), `c = ANY(col)`
// (membership), `col <@ Q` (contained by), or `col = Q` (exact array equality) where the query
// operand is a constant (references no column / outer / subquery). @> / <@ are asymmetric: `col @> Q`
// and `Q <@ col` contain, `Q @> col` and `col <@ Q` are contained by; && and array = are symmetric; = ANY requires the
// column be ANY's array operand and c the scalar. Returns the strategy and the constant query
// operand (the scalar c for ginMember, the array Q otherwise). Used at plan time (strategy) and exec
// time (recover the operand from plan.filter), so the two agree on the same conjunct by construction.
//
// jsonb selects the opclass: on a jsonb column only the jsonb_ops shapes match (gin.md §2.1 —
// `col @> Q` / `Q <@ col`, `col ? k`, `col ?| K`, `col ?& K`), on an array column only the array_ops
// shapes (so `jsonbcol = Q` never becomes an array-equality bound).
func ginMatch(filter *rExpr, colGlobal int, opclass ginOpclass) (ginStrategy, *rExpr, bool) {
	// A correlated subquery's outer columns are fixed for one execution (gin.md §6).
	return ginMatchOperand(filter, colGlobal, opclass, rexprIsCorrelatedConstant)
}

// ginSiblingMatch is the join counterpart of ginMatch: Q must be an expression over earlier-sibling
// columns (and outer columns, params, literals) reading at least one sibling column (gin.md §6.1).
// The indexed inner column and later-sibling columns are rejected.
func ginSiblingMatch(filter *rExpr, colGlobal int, opclass ginOpclass, siblingColumns columnRanges) (ginStrategy, *rExpr, bool) {
	return ginMatchOperand(filter, colGlobal, opclass, func(e *rExpr) bool {
		return e != nil && rexprIsSiblingExpression(e, siblingColumns.contains)
	})
}

func ginMatchOperand(filter *rExpr, colGlobal int, opclass ginOpclass, queryOK func(*rExpr) bool) (ginStrategy, *rExpr, bool) {
	if filter == nil {
		return 0, nil, false
	}
	if filter.kind == reAnd {
		if s, q, ok := ginMatchOperand(filter.lhs, colGlobal, opclass, queryOK); ok {
			return s, q, true
		}
		return ginMatchOperand(filter.rhs, colGlobal, opclass, queryOK)
	}
	if g := opclass.host; g != nil {
		// A host GIN opclass (builtin-registration.md §7 step 7e): `col SYM q` over an operator it
		// lists, or `q SYM' col` for the commutator SYM' of one.
		o := filter.hostOperator
		if filter.kind != reHostFunc || !filter.hostOp || o == nil || len(filter.sargs) != 2 {
			return 0, nil, false
		}
		// GIN skips NULL inputs and calls on rejected rows. Check the actual
		// operator even when the strategy belongs to its commutator.
		if filter.hostFn == nil || !filter.hostFn.strict || filter.hostVolatile {
			return 0, nil, false
		}
		if isColumn(filter.sargs[0], colGlobal) && queryOK(filter.sargs[1]) {
			if i := g.opIndex(filter.cText, o.right); i >= 0 {
				return ginHostBase + ginStrategy(i), filter.sargs[1], true
			}
		}
		if o.commutator != "" && isColumn(filter.sargs[1], colGlobal) && queryOK(filter.sargs[0]) {
			if i := g.opIndex(o.commutator, o.left); i >= 0 {
				return ginHostBase + ginStrategy(i), filter.sargs[0], true
			}
		}
		return 0, nil, false
	}
	jsonb := opclass.jsonb
	if jsonb {
		// jsonb_ops (gin.md §2.1): the indexed column is the containing operand of @> (`Q <@ col`
		// resolves to the same reJsonContains node) and the base of ? / ?| / ?&.
		switch {
		case filter.kind == reJsonContains && isColumn(filter.lhs, colGlobal) && queryOK(filter.rhs):
			return ginJsonbContains, filter.rhs, true
		case filter.kind == reJsonHasKey && isColumn(filter.lhs, colGlobal) && queryOK(filter.rhs):
			switch filter.hasKey {
			case hkOne:
				return ginJsonbExists, filter.rhs, true
			case hkAny:
				return ginJsonbExistsAny, filter.rhs, true
			default:
				return ginJsonbExistsAll, filter.rhs, true
			}
		// `col @? P` / `col @@ P` (gin.md §2.2): only the operators — the jsonpath functions take vars
		// and a silent flag, and PostgreSQL indexes neither.
		case filter.kind == reJsonPathFn && !filter.jpTz && len(filter.sargs) == 2 &&
			(filter.jpFnKind == jpfExistsSilent || filter.jpFnKind == jpfMatchSilent) &&
			isColumn(filter.sargs[0], colGlobal) && queryOK(filter.sargs[1]):
			if filter.jpFnKind == jpfExistsSilent {
				return ginJsonPathExists, filter.sargs[1], true
			}
			return ginJsonPathMatch, filter.sargs[1], true
		}
		return 0, nil, false
	}
	if filter.kind == reArrayFunc && len(filter.sargs) == 2 {
		// `col OP Q` takes OP's strategy; `Q OP col` is `col OP' Q` for OP's commutator OP' (catalog
		// data: @> and <@ commute, && commutes with itself — gin.md §2, builtin-registration.md §3.3
		// item 6).
		if op, ok := arrayFuncOperator(filter.afunc); ok {
			a, b := filter.sargs[0], filter.sargs[1]
			if isColumn(a, colGlobal) && queryOK(b) {
				if s, ok := ginArrayStrategy(op); ok {
					return s, b, true
				}
			}
			if c, ok := commutatorOf(op); ok && isColumn(b, colGlobal) && queryOK(a) {
				if s, ok := ginArrayStrategy(c); ok {
					return s, a, true
				}
			}
		}
	}
	// `col = Q` — exact array equality (gin.md §6). Commutative: the column may be either operand,
	// the constant array Q the other. Recovered operand is Q; ginBoundRows reads it via ginEqual
	// (the @>-superset gather + the residual =). <> is NOT matched (only OpEq). When the column is an
	// array, the other constant operand is necessarily an array too (resolve rejects array/scalar =).
	if filter.kind == reCompare && filter.op == opEq {
		if isColumn(filter.lhs, colGlobal) && queryOK(filter.rhs) {
			return ginEqual, filter.rhs, true
		}
		if isColumn(filter.rhs, colGlobal) && queryOK(filter.lhs) {
			return ginEqual, filter.lhs, true
		}
	}
	// `c = ANY(col)` — the array spelling of membership (gin.md §6): the GIN column must be ANY's
	// ARRAY operand (rhs) and c (the scalar lhs) a constant. Only = ANY (not = ALL, not any other
	// comparison/quantifier — those are not a single-term posting gather). The recovered query
	// operand is the scalar c; ginBoundRows reads it via ginMember.
	if filter.kind == reQuantified && filter.op == opEq && !filter.quantAll &&
		isColumn(filter.rhs, colGlobal) && queryOK(filter.lhs) {
		return ginMember, filter.lhs, true
	}
	return 0, nil, false
}

// buildGistBoundForIndex inventories one GiST index. Every key column must have an accelerable WHERE
// conjunct — `&&` / `@>` against a constant range for a range column, `=` against a constant for a
// scalar column (the first such AND-chain conjunct per column) — because an index row exists only
// when every key column is non-NULL (gist.md §4.1), so a bound leaving a column unconstrained would
// miss rows whose value there is NULL (gist.md §5.2). The bound is the per-column conjunction. A
// PARTIAL GiST index (a CREATE INDEX … USING gist … WHERE, or a partial EXCLUDE's backing index)
// holds only its qualifying rows, so it is a candidate only when the WHERE implies its predicate
// (gist.md §5.1, the indexes.md §9.1 prover).
func (db *engine) buildGistBoundForIndex(filter *rExpr, idx indexDef, rel scopeRel) *gistBoundPlan {
	if filter == nil || idx.Kind != indexGist {
		return nil
	}
	table := rel.catalogTable()
	var resolved resolvedIndex
	functional := !idx.allColumns()
	if functional || idx.Predicate != nil {
		// A NULL-extended row can match a non-strict expression even when
		// no stored row qualified. Do not push such a WHERE below the join.
		if rel.nullable && functional {
			return nil
		}
		var err error
		resolved, err = db.resolveIndex(table, idx)
		if err != nil || (idx.Predicate != nil && !filterImpliesPredicate(filter, resolved.Predicate, rel.offset)) {
			return nil
		}
	} else if verifyOpclassDeps(table, &idx) != nil {
		return nil
	}
	comps := make([]gistComp, 0, len(idx.Keys))
	for i, k := range idx.Keys {
		key := columnMatch(rel.offset + k.Col)
		if k.Expr != nil {
			key = exprMatch(resolved.Keys[i].Expr, rel.offset)
		}
		colTy := k.gistType(table.Columns)
		if colTy.hostPath() && !colTy.Host.gistScalar() {
			// A host opclass can accelerate an operator or a predicate call.
			g := colTy.Host.entry.gistNamed(k.GistName)
			if !g.usable() || colTy.Host.entry.unavailable != "" {
				return nil
			}
			_, probe, ok := gistHostMatch(filter, key, g, nil)
			if !ok {
				return nil
			}
			comps = append(comps, gistComp{strategy: gistHost, key: key, host: g, probe: probe})
		} else if colTy.IsRange() {
			// range_ops (GX1): a `col && Q` / `col @> Q` conjunct.
			s, _, ok := gistMatch(filter, key)
			if !ok {
				return nil
			}
			comps = append(comps, gistComp{strategy: s, key: key})
		} else if isGistScalarType(colTy) {
			// scalar `=` opclass (GX2): a `col = Q` conjunct over a fixed-width keyable scalar.
			if _, _, ok := gistScalarMatch(filter, key); !ok {
				return nil
			}
			comps = append(comps, gistComp{strategy: gistEqual, key: key, scalarType: colTy.ScalarTy(), hostKey: colTy.hostKeyUse()})
		} else {
			return nil
		}
	}
	return &gistBoundPlan{nameKey: idx.Name, comps: comps}
}

// gistScalarMatch finds the first WHERE AND-chain conjunct a GiST scalar `=` opclass on key
// accelerates (spec/design/gist.md §6): `col = Q` where Q is a constant (re-evaluable per scan).
// Equality is commutative (the column may be either operand). <> and the inequalities are not
// accelerated (the `=` opclass has only the equal strategy). Returns the Equal strategy and the
// constant operand — used at plan time (strategy) and exec time (recover from plan.filter).
func gistScalarMatch(filter *rExpr, key keyMatch) (gistStrategy, *rExpr, bool) {
	return gistScalarMatchOperand(filter, key, rexprIsConstant)
}

func gistScalarSiblingMatch(filter *rExpr, key keyMatch, siblingColumns columnRanges) (gistStrategy, *rExpr, bool) {
	return gistScalarMatchOperand(filter, key, func(e *rExpr) bool {
		return e != nil && e.kind == reColumn && siblingColumns.contains(e.index)
	})
}

func gistScalarMatchOperand(filter *rExpr, key keyMatch, queryOK func(*rExpr) bool) (gistStrategy, *rExpr, bool) {
	if filter == nil {
		return 0, nil, false
	}
	if filter.kind == reAnd {
		if s, q, ok := gistScalarMatchOperand(filter.lhs, key, queryOK); ok {
			return s, q, true
		}
		return gistScalarMatchOperand(filter.rhs, key, queryOK)
	}
	if filter.kind == reCompare && filter.op == opEq {
		if key.matches(filter.lhs) && queryOK(filter.rhs) {
			return gistEqual, filter.rhs, true
		}
		if key.matches(filter.rhs) && queryOK(filter.lhs) {
			return gistEqual, filter.lhs, true
		}
	}
	return 0, nil, false
}

// gistCompOperand recovers one GiST bound component's constant query operand from the live filter at
// exec time — gistMatch for range_ops (&&/@>), gistScalarMatch for the scalar `=` opclass.
func gistCompOperand(filter *rExpr, c gistComp) (*rExpr, bool) {
	if c.strategy == gistHost {
		q, probe, ok := gistHostMatch(filter, c.key, c.host, nil)
		return q, ok && probe == c.probe
	}
	if c.strategy == gistEqual {
		_, q, ok := gistScalarMatch(filter, c.key)
		return q, ok
	}
	_, q, ok := gistMatch(filter, c.key)
	return q, ok
}

// gistQueryOperands recovers every component's operand, in key order (nil where the filter has none —
// impossible for a planned bound; gistBoundRows then gathers nothing). Centralizes the strategy
// dispatch so every scan site (SELECT / UPDATE / DELETE) recovers the operands uniformly.
func gistQueryOperands(filter *rExpr, gb *gistBoundPlan) []*rExpr {
	out := make([]*rExpr, len(gb.comps))
	if filter == nil {
		return out
	}
	for i, c := range gb.comps {
		if q, ok := gistCompOperand(filter, c); ok {
			out[i] = q
		}
	}
	return out
}

// gistMatch finds the first WHERE AND-chain conjunct a GiST range_ops index on key accelerates
// (spec/design/gist.md §5): `col && Q` (overlap) or `col @> Q` (contains), or either written with
// the column on the right through the operator's commutator (`Q && col`, `Q <@ col`). `Q @> col` is
// `col <@ Q`, which range_ops does not accelerate. Q must be a constant. The other range operators
// stay full-scan this slice. Returns the strategy and the constant query operand — used at plan
// time (strategy) and exec time (recover from plan.filter).
func gistMatch(filter *rExpr, key keyMatch) (gistStrategy, *rExpr, bool) {
	return gistMatchOperand(filter, key, rexprIsConstant)
}

func gistSiblingMatch(filter *rExpr, key keyMatch, siblingColumns columnRanges) (gistStrategy, *rExpr, bool) {
	return gistMatchOperand(filter, key, func(e *rExpr) bool {
		return e != nil && e.kind == reColumn && siblingColumns.contains(e.index)
	})
}

func gistMatchOperand(filter *rExpr, key keyMatch, queryOK func(*rExpr) bool) (gistStrategy, *rExpr, bool) {
	if filter == nil {
		return 0, nil, false
	}
	if filter.kind == reAnd {
		if s, q, ok := gistMatchOperand(filter.lhs, key, queryOK); ok {
			return s, q, true
		}
		return gistMatchOperand(filter.rhs, key, queryOK)
	}
	if filter.kind == reRangeOp && len(filter.sargs) == 2 {
		// `col OP Q` takes OP's strategy (&& or @>); `Q OP col` is `col OP' Q` for OP's commutator
		// OP' (catalog data: `Q && col` is `col && Q`, `Q <@ col` is `col @> Q` —
		// builtin-registration.md §3.3 item 6).
		if op, ok := rangeOpOperator(filter.rop); ok {
			a, b := filter.sargs[0], filter.sargs[1]
			if key.matches(a) && queryOK(b) {
				if s, ok := gistRangeStrategy(op); ok {
					return s, b, true
				}
			}
			if c, ok := commutatorOf(op); ok && key.matches(b) && queryOK(a) {
				if s, ok := gistRangeStrategy(c); ok {
					return s, a, true
				}
			}
		}
	}
	return 0, nil, false
}

// gistRangeStrategy is the range_ops strategy serving `col op Q` (gist.md §5): && and @> over two
// ranges.
func gistRangeStrategy(op binaryOp) (gistStrategy, bool) {
	switch op {
	case opOverlaps:
		return gistOverlaps, true
	case opContains:
		return gistContains, true
	}
	return 0, false
}

// ginArrayStrategy is the array_ops strategy serving `col op Q` (gin.md §2).
func ginArrayStrategy(op binaryOp) (ginStrategy, bool) {
	switch op {
	case opContains:
		return ginContains, true
	case opContainedBy:
		return ginContainedBy, true
	case opOverlaps:
		return ginOverlaps, true
	}
	return 0, false
}

// isColumn reports whether e is a reference to the column at global scope index colGlobal.
func isColumn(e *rExpr, colGlobal int) bool {
	return e != nil && e.kind == reColumn && e.index == colGlobal
}

// rexprIsConstant reports whether e is evaluable without a current/outer row (so its value is the
// same for every scanned row — computable once). False for any column, correlated outer column, or
// subquery; true for literals, params, and pure operations over them. Used to admit a GIN query
// operand Q (spec/design/gin.md §6: a constant query only this slice). Mirrors the traversal of
// rexprReferencesOuter.
func rexprIsConstant(e *rExpr) bool {
	return rexprAvailable(e, noColumns, false)
}

// noColumns admits no column (rexprAvailable).
func noColumns(int) bool { return false }

// rexprIsCorrelatedConstant reports whether e is a correlated constant — constant except for outer
// columns of an enclosing query (spec/design/gin.md §6, query.gin_correlated). An outer column is
// fixed for one execution of a correlated subquery, so a GIN bound evaluates such an operand once
// per execution, at scan open.
func rexprIsCorrelatedConstant(e *rExpr) bool {
	return rexprAvailable(e, noColumns, true)
}

// rexprIsSiblingExpression reports whether e is an earlier-sibling expression of an
// index-nested-loop inner (gin.md §6.1, query.gin_sibling_expression): every column it reads is an
// earlier sibling's (colOK), it may read outer columns, and it reads at least one sibling column
// (else it is a constant operand).
func rexprIsSiblingExpression(e *rExpr, colOK func(int) bool) bool {
	return rexprAvailable(e, colOK, true) && !rexprIsCorrelatedConstant(e)
}

// rexprAvailable reports whether e is evaluable once before the scan — reading only the columns
// colOK admits, outer columns when outer, literals, params, and non-volatile operations over them,
// built-in or host.
func rexprAvailable(e *rExpr, colOK func(int) bool, outer bool) bool {
	if e == nil {
		return true
	}
	switch e.kind {
	case reColumn:
		return colOK(e.index)
	case reOuterColumn:
		return outer
	case reSubquery:
		return false
	case reInitPlan:
		// An uncorrelated subquery is one value per statement, as its folded constant was; an IN /
		// quantified one is constant when its left operand is.
		return e.lhs == nil || rexprAvailable(e.lhs, colOK, outer)
	case reDomainCoerce, reAssignCoerce:
		// A domain cast is never folded: its check runs where it is evaluated (domain.md §4); nor is
		// a virtual column's assignment coercion (generated-columns.md §5.2).
		return false
	case reDateClock:
		// Row-independent but EXECUTION-scoped (the transaction clock + session zone) —
		// conservatively not a "constant", so no plan-time consumer ever evaluates it without a
		// live statement environment (date.md §6).
		return false
	case reHostFunc:
		// A host function, operator or registered cast is a plan-time constant over constant
		// arguments exactly as a built-in call is: unless it is declared volatile (planner.md §3.7,
		// builtin-registration.md §3.3 item 2).
		if e.hostVolatile {
			return false
		}
	case reScalarFunc:
		// A volatile built-in (entropy, the per-call clock, the sequence functions — the catalog
		// volatility of the resolved overload) yields a new value per evaluation, so it is never a
		// one-time constant: an index operand built from it would be evaluated once for the gather
		// and again per row by the residual (gin.md §6).
		if e.volatileCall {
			return false
		}
	}
	for c := range e.children {
		if !rexprAvailable(c, colOK, outer) {
			return false
		}
	}
	return true
}

// indexBoundRows executes an index access-predicate bound (cost.md §3 "index-bounded scan",
// indexes.md §5.1): build the concrete index-key range from the equality prefix + optional
// trailing range, then fetch the rows it admits, in index-entry order (= key order, then
// storage-key order), with the scan's up-front units (pages, slabs, fetches) — the index-tree nodes
// overlapping the range plus, per admitted entry, the table-tree nodes of that row's point
// lookup, its touched-column decompress slabs, and one index_fetch (cost.md §3 "index_fetch"). The caller feeds the rows through the same
// scanSource as any bounded scan. A provably empty bound (a NULL / contradictory equality, a
// NULL / contradictory range, an out-of-range integer) returns nothing and charges nothing.
func (db *engine) indexBoundRows(scope *string, tableName string, ib *indexBoundPlan, params []Value, outer []storedRow, mask []bool, left storedRow) (rows []storedRow, pages, slabs, fetches int, err error) {
	if e := ib.endpoint; e != nil {
		b, _, empty := db.buildIndexBound(ib, params, outer, left)
		if empty {
			return nil, 0, 0, 0, nil
		}
		snap := db.relationSnap(scope, tableName)
		index := snap.indexStore(ib.nameKey)
		pages = index.Height()
		if index.rows.root == nil {
			return nil, pages, 0, 0, nil
		}
		key, err := index.rows.root.endpointKey(b, index.leafSrc(), e.reverse)
		if err != nil || key == nil {
			return nil, pages, 0, 0, err
		}
		if len(key) <= e.width {
			return nil, 0, 0, 0, newError(DataCorrupted, "invalid endpoint index entry")
		}
		row := decodeCoveredRow(key[:e.width], e.parts, mask, make(storedRow, len(mask)))
		if row == nil {
			return nil, 0, 0, 0, newError(DataCorrupted, "invalid endpoint index entry")
		}
		return []storedRow{row}, pages, 0, 0, nil
	}
	entries, pages, slabs, fetches, err := db.indexBoundEntries(scope, tableName, ib, params, outer, mask, left)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	rows = make([]storedRow, len(entries))
	for i := range entries {
		rows[i] = entries[i].Row
	}
	return rows, pages, slabs, fetches, nil
}

// indexBoundEntries is the key-preserving form of indexBoundRows. Keeping the storage key beside
// each fetched row gives SELECT and mutation consumers one access-path result contract; SELECT's
// compatibility wrapper above discards the keys.
func (db *engine) indexBoundEntries(scope *string, tableName string, ib *indexBoundPlan, params []Value, outer []storedRow, mask []bool, left storedRow) (entries []entry, pages, slabs, fetches int, err error) {
	b, prefixByteLen, empty := db.buildIndexBound(ib, params, outer, left)
	if empty {
		return nil, 0, 0, 0, nil
	}
	snap := db.relationSnap(scope, tableName)
	return indexStoreBoundEntries(snap.indexStore(ib.nameKey), snap.store(tableName), ib.suffix, b, prefixByteLen, mask)
}

// buildIndexBound turns an index access predicate into a concrete index-key range at exec time
// (indexes.md §5.1). It encodes the equality prefix into P (the concatenated present slots), then
// — if there is a range column — starts from [P, P‖0x01) (the upper endpoint stops before the
// range column's NULL slot, since a range is never true for NULL) and intersects each range term;
// otherwise the range is [P, byte-successor(P)) (every entry extending P). empty=true ⇒ the bound
// admits no key (a NULL / disagreeing prefix equality, a NULL range endpoint, or a contradictory
// range). prefixByteLen = len(P), the byte count the row-key suffix skip advances past the
// equality-prefix slots before width-skipping the remaining components.
func (db *engine) buildIndexBound(ib *indexBoundPlan, params []Value, outer []storedRow, left storedRow) (b keyBound, prefixByteLen int, empty bool) {
	return db.buildIndexBoundInto(ib, params, outer, left, nil)
}

// A bound can borrow these buffers until the next probe of this edge.
// Keep the current equality component separate from the assembled tuple.
// A second source must never overwrite the first before comparison.
type seekBuffers struct {
	prefix, upper []byte
	word          [8]byte
}

func (s *seekBuffers) component(agreed []byte) []byte {
	if s == nil || agreed != nil {
		return nil
	}
	return s.word[:]
}

func (db *engine) buildIndexBoundInto(ib *indexBoundPlan, params []Value, outer []storedRow, left storedRow, scratch *seekBuffers) (b keyBound, prefixByteLen int, empty bool) {
	var p []byte
	if scratch != nil {
		p = scratch.prefix[:0]
	}
	for _, ec := range ib.eqCols {
		// Every equality const-source on this column must encode to ONE agreed value: a NULL is
		// 3VL-never-true, a disagreement (`a = 1 AND a = 2`) is a contradiction, and an out-of-range
		// integer can equal no stored value — all provably empty.
		var agreed []byte
		for _, src := range ec.srcs {
			key, isNull, ok := encodeProbeKey(ec.colType, ec.host, src, params, outer, ec.coll, left, scratch.component(agreed))
			if isNull || !ok {
				return keyBound{}, 0, true
			}
			if agreed == nil {
				agreed = key
			} else if !bytes.Equal(agreed, key) {
				return keyBound{}, 0, true
			}
		}
		// The column's §2.16 present slot (a DESC key inverts its body).
		p = ec.order.pushPresent(p, agreed)
	}
	if ib.endpoint != nil {
		return prefixedInterval(p, indexLogicalInterval(unboundedBound(), ib.suffix[0].order)), len(p), false
	}
	if ib.rangeTerms == nil {
		var upper []byte
		if scratch != nil {
			upper = scratch.upper
		}
		b = keyBound{lo: p, loInc: true, hi: prefixSuccessorInto(upper, p)}
		if scratch != nil {
			scratch.prefix, scratch.upper = p, b.hi
		}
		return b, len(p), boundEmpty(b)
	}
	// Equality prefix P + a range on the next column: the present region of that column's slot
	// [P‖tag, P‖tag+1) (the order's NULL byte sits outside it — a range is never true for NULL),
	// tightened by each term's logical interval mapped through the column's order (§2.16; a DESC
	// column swaps the byte endpoints).
	logical := unboundedBound()
	for _, t := range ib.rangeTerms {
		// A collated range column's probe is the collation's sort key (the stored key form).
		key, inc, isNull, ok := termProbeKey(ib.rangeType, ib.rangeHost, t.op, t.src, params, outer, ib.rangeColl, left)
		if isNull {
			return keyBound{}, 0, true
		}
		if !ok {
			continue // an endpoint with no key: drop this half-bound (a wider, still-sound scan)
		}
		switch t.op {
		case opGe, opGt:
			logical = intersectLo(logical, key, inc)
		case opLt, opLe:
			logical = intersectHi(logical, key, inc)
		case opEq: // defensive — an equality never reaches rangeTerms, but treat it as [v, v]
			logical = intersectLo(logical, key, true)
			logical = intersectHi(logical, key, true)
		}
	}
	if boundEmpty(logical) {
		return keyBound{}, 0, true
	}
	b = prefixedInterval(p, indexLogicalInterval(logical, ib.rangeOrder))
	return b, len(p), boundEmpty(b)
}

// indexStoreBoundEntries range-scans the index B-tree over an already-built key bound and point-looks-up
// each admitted entry's row, returning them in index-entry order with the scan's up-front (pages,
// slabs) block — the index-tree nodes overlapping the range plus, per entry, the row's point
// lookup. prefixByteLen is the equality-prefix byte length skipped before the fixed-width
// suffix-skip that recovers each entry's row storage key (indexes.md §5.1). Shared by the
// access-predicate bound (indexBoundRows) and the OR / IN-list key-set probes so both
// drive the identical per-entry fetch — same cost by construction.
func indexStoreBoundEntries(istore, store *tableStore, suffix []keySlot, b keyBound, prefixByteLen int, mask []bool) (out []entry, pages, slabs, fetches int, err error) {
	// The index store has no payload columns, so its mask is empty and its fused scan contributes
	// only the index-tree page_read count (no spill/compress units).
	entries, pages, _, err := istore.RangeScanWithUnits(b, nil)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	for _, e := range entries {
		// Skip the equality prefix by its known byte length, then each remaining key component by
		// its self-delimiting slot (indexes.md §5.1); the suffix after them is the row's storage
		// key (indexes.md §3). A corrupt entry yields an empty storage key (no row).
		rowKey := indexEntryRowKey(e.Key, prefixByteLen, suffix)
		row, ok, n, sl, err := store.GetWithUnits(rowKey, mask)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		pages += n
		slabs += sl
		fetches++
		if !ok {
			return nil, 0, 0, 0, newError(DataCorrupted, "an index entry references a stored row")
		}
		out = append(out, entry{Key: append([]byte(nil), rowKey...), Row: row})
	}
	return out, pages, slabs, fetches, nil
}

func buildLogicalInterval(keyType scalarType, hu *hostKeyUse, terms []boundTerm, params []Value, outer []storedRow, coll *compiledCollation, left storedRow) (keyBound, bool) {
	b := unboundedBound()
	for _, t := range terms {
		key, inc, isNull, ok := termProbeKey(keyType, hu, t.op, t.src, params, outer, coll, left)
		if isNull {
			return keyBound{}, true
		}
		if !ok {
			if t.op == opEq {
				return keyBound{}, true
			}
			continue
		}
		switch t.op {
		case opEq:
			b = intersectLo(b, key, true)
			b = intersectHi(b, key, true)
		case opGt, opGe:
			b = intersectLo(b, key, inc)
		case opLt, opLe:
			b = intersectHi(b, key, inc)
		}
	}
	return b, boundEmpty(b)
}

func intersectBounds(a, b keyBound) keyBound {
	out := a
	if b.lo != nil {
		out = intersectLo(out, b.lo, b.loInc)
	}
	if b.hi != nil {
		out = intersectHi(out, b.hi, b.hiInc)
	}
	return out
}

func canonicalIntervalSet(keyType scalarType, hu *hostKeyUse, specs []intervalSpec, clipTerms []boundTerm, params []Value, outer []storedRow, coll *compiledCollation, left storedRow) []keyBound {
	clip := unboundedBound()
	if len(clipTerms) > 0 {
		var empty bool
		clip, empty = buildLogicalInterval(keyType, hu, clipTerms, params, outer, coll, left)
		if empty {
			return nil
		}
	}
	intervals := make([]keyBound, 0, len(specs))
	for _, spec := range specs {
		if spec.array != nil {
			// An array disjunct's points are clipped by its own leaf's comparisons, then the clip.
			pointClip := clip
			if len(spec.terms) > 0 {
				b, empty := buildLogicalInterval(keyType, hu, spec.terms, params, outer, coll, left)
				if empty {
					continue
				}
				pointClip = intersectBounds(b, clip)
			}
			keys, known := arrayPointKeys(keyType, hu, spec.array, params, outer, coll, left)
			if !known {
				if !boundEmpty(pointClip) {
					intervals = append(intervals, pointClip)
				}
				continue
			}
			for _, key := range keys {
				b := intersectBounds(intersectHi(intersectLo(unboundedBound(), key, true), key, true), pointClip)
				if !boundEmpty(b) {
					intervals = append(intervals, b)
				}
			}
			continue
		}
		b, empty := buildLogicalInterval(keyType, hu, spec.terms, params, outer, coll, left)
		if empty {
			continue
		}
		b = intersectBounds(b, clip)
		if !boundEmpty(b) {
			intervals = append(intervals, b)
		}
	}
	return mergeKeyIntervals(intervals, keyType.IsFixedWidth())
}

// mergeKeyIntervals sorts intervals by lower endpoint and merges those that overlap or touch, and —
// when every key byte is fixed-width — closed intervals adjacent under prefixSuccessor.
func mergeKeyIntervals(intervals []keyBound, fixedWidth bool) []keyBound {
	sort.SliceStable(intervals, func(i, j int) bool {
		if intervals[i].lo == nil {
			return intervals[j].lo != nil
		}
		if intervals[j].lo == nil {
			return false
		}
		if c := bytes.Compare(intervals[i].lo, intervals[j].lo); c != 0 {
			return c < 0
		}
		return intervals[i].loInc && !intervals[j].loInc
	})
	out := intervals[:0]
	for _, next := range intervals {
		if len(out) == 0 {
			out = append(out, next)
			continue
		}
		cur := &out[len(out)-1]
		merge := cur.hi == nil || next.lo == nil
		if !merge {
			cmp := bytes.Compare(next.lo, cur.hi)
			merge = cmp < 0 || (cmp == 0 && (cur.hiInc || next.loInc))
			if !merge && fixedWidth && cur.hiInc && next.loInc {
				merge = bytes.Equal(prefixSuccessor(cur.hi), next.lo)
			}
		}
		if !merge {
			out = append(out, next)
			continue
		}
		if cur.hi == nil {
			continue
		}
		if next.hi == nil {
			cur.hi, cur.hiInc = nil, false
		} else if cmp := bytes.Compare(next.hi, cur.hi); cmp > 0 || (cmp == 0 && next.hiInc) {
			cur.hi, cur.hiInc = next.hi, next.hiInc
		}
	}
	return out
}

// memberPoints is a point member's sorted, de-duplicated encoded points (never merged), each inside
// the member's clip. A member with no set has the single point its equalities agree on.
func memberPoints(m tupleMember, params []Value, outer []storedRow, left storedRow) ([][]byte, bool) {
	clip, empty := buildLogicalInterval(m.colType, m.host, m.clip, params, outer, m.coll, left)
	if empty {
		return nil, true
	}
	if m.specs == nil {
		return [][]byte{clip.lo}, true
	}
	var keys [][]byte
	keep := func(key []byte, within keyBound) {
		if !boundEmpty(intersectBounds(pointBound(key), within)) {
			keys = append(keys, key)
		}
	}
	for _, spec := range m.specs {
		if spec.array != nil {
			// The array's points are clipped by their own leaf's comparisons as well as the clip.
			within := clip
			if len(spec.terms) > 0 {
				b, empty := buildLogicalInterval(m.colType, m.host, spec.terms, params, outer, m.coll, left)
				if empty {
					continue
				}
				within = intersectBounds(b, clip)
			}
			keys, known := arrayPointKeys(m.colType, m.host, spec.array, params, outer, m.coll, left)
			if !known {
				return nil, false
			}
			for _, key := range keys {
				keep(key, within)
			}
			continue
		}
		if b, empty := buildLogicalInterval(m.colType, m.host, spec.terms, params, outer, m.coll, left); !empty {
			keep(b.lo, clip)
		}
	}
	sort.SliceStable(keys, func(i, j int) bool { return bytes.Compare(keys[i], keys[j]) < 0 })
	out := keys[:0]
	for _, key := range keys {
		if len(out) == 0 || !bytes.Equal(out[len(out)-1], key) {
			out = append(out, key)
		}
	}
	return out, true
}

// finalMemberIntervals is the final member's canonical logical intervals: its set clipped by its
// clip, or with no set the one interval its clip describes.
func finalMemberIntervals(m tupleMember, params []Value, outer []storedRow, left storedRow) []keyBound {
	if m.specs != nil {
		return canonicalIntervalSet(m.colType, m.host, m.specs, m.clip, params, outer, m.coll, left)
	}
	b, empty := buildLogicalInterval(m.colType, m.host, m.clip, params, outer, m.coll, left)
	if empty {
		return nil
	}
	return []keyBound{b}
}

func concatKey(p, k []byte) []byte {
	out := make([]byte, 0, len(p)+len(k))
	return append(append(out, p...), k...)
}

// expandTuplePrefixes evaluates a tuple set's members in key order (cost.md §3): the cartesian
// product of the point members' keys — bare for a PK (orders == nil), each member's §2.16 present
// slot under its orders[i] for an index — as prefixes in byte order, and the final member's
// canonical logical intervals when it is consumed. A later member with more than one point that
// would take the running product over maxKeySetProbes ends the walk unconsumed. An empty member
// empties the set: no prefixes.
func expandTuplePrefixes(tuple []tupleMember, orders []keyOrder, params []Value, outer []storedRow, left storedRow) (prefixes [][]byte, final []keyBound, consumed int, hasFinal bool) {
	prefixes = [][]byte{nil}
	for i, m := range tuple {
		var count int
		var points [][]byte
		if m.point {
			var known bool
			if points, known = memberPoints(m, params, outer, left); !known {
				// A membership subquery not yet folded has no points: the set widens to the prefixes
				// so far, as at the probe cap.
				final = nil
				break
			}
			count = len(points)
		} else {
			final = finalMemberIntervals(m, params, outer, left)
			count = len(final)
		}
		if count == 0 {
			return nil, nil, 0, false
		}
		if i > 0 && count > 1 && count > maxKeySetProbes/len(prefixes) {
			final = nil
			break
		}
		consumed++
		if !m.point {
			hasFinal = true
			break
		}
		// An index member's points become its ordered slots, re-sorted into physical byte order (a
		// DESC member's inverted bodies reverse the logical order).
		if orders != nil {
			slots := make([][]byte, len(points))
			for j, k := range points {
				slots[j] = orders[i].presentSlot(k)
			}
			sort.Slice(slots, func(a, b int) bool { return bytes.Compare(slots[a], slots[b]) < 0 })
			points = slots
		}
		next := make([][]byte, 0, len(prefixes)*count)
		for _, p := range prefixes {
			for _, k := range points {
				next = append(next, concatKey(p, k))
			}
		}
		prefixes = next
	}
	return prefixes, final, consumed, hasFinal
}

// tupleIntervalSet resolves a composite-PK tuple set (cost.md §3): each prefix a tuple point, a
// prefix range, or the final member's intervals under it, then canonicalized.
func tupleIntervalSet(ks *pkKeySetPlan, params []Value, outer []storedRow, left storedRow) []keyBound {
	prefixes, final, consumed, hasFinal := expandTuplePrefixes(ks.tuple, nil, params, outer, left)
	complete := consumed == ks.memberCount && !hasFinal
	out := make([]keyBound, 0, len(prefixes)*max(1, len(final)))
	for _, p := range prefixes {
		switch {
		case complete:
			out = append(out, pointBound(p))
		case !hasFinal:
			b := keyBound{lo: p, loInc: true, hi: prefixSuccessor(p)}
			if len(p) == 0 {
				b.lo = nil
			}
			out = append(out, b)
		default:
			for _, iv := range final {
				var b keyBound
				switch {
				case iv.lo == nil:
					if len(p) > 0 {
						b.lo, b.loInc = p, true
					}
				case iv.loInc:
					b.lo, b.loInc = concatKey(p, iv.lo), true
				default:
					next := prefixSuccessor(concatKey(p, iv.lo))
					if next == nil {
						continue
					}
					b.lo, b.loInc = next, true
				}
				switch {
				case iv.hi == nil:
					b.hi = prefixSuccessor(p)
				case iv.hiInc:
					b.hi = prefixSuccessor(concatKey(p, iv.hi))
				default:
					b.hi = concatKey(p, iv.hi)
				}
				if !boundEmpty(b) {
					out = append(out, b)
				}
			}
		}
	}
	return mergeKeyIntervals(out, ks.allFixed)
}

// pkKeySetRows executes canonical logical intervals over the row's own B-tree. It retains storage
// keys for mutation consumers and sums each disjoint interval's page/slab block.
func (db *engine) pkKeySetRows(store *tableStore, ks *pkKeySetPlan, params []Value, outer []storedRow, mask []bool, left storedRow, masked bool) (entries []entry, pages, slabs, fetches int, err error) {
	for _, b := range ks.intervals(params, outer, left) {
		es, p, sl, err := store.RangeScanWithUnits(b, mask)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		entries = append(entries, es...)
		pages += p
		slabs += sl
		fetches += store.pointFetches(b) // a point interval is a PK point descent (cost.md §3)
	}
	return entries, pages, slabs, fetches, nil
}

// indexKeySetRows probes the set's canonical intervals in the secondary index's key space. Each admitted index entry point-looks-up the table row; the complete WHERE remains residual.
func (db *engine) indexKeySetRows(scope *string, tableName string, ks *indexKeySetPlan, params []Value, outer []storedRow, mask []bool, left storedRow) (rows []storedRow, pages, slabs, fetches int, err error) {
	entries, pages, slabs, fetches, err := db.indexKeySetEntries(scope, tableName, ks, params, outer, mask, left)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	rows = make([]storedRow, len(entries))
	for i := range entries {
		rows[i] = entries[i].Row
	}
	return rows, pages, slabs, fetches, nil
}

func (db *engine) indexKeySetEntries(scope *string, tableName string, ks *indexKeySetPlan, params []Value, outer []storedRow, mask []bool, left storedRow) (entries []entry, pages, slabs, fetches int, err error) {
	snap := db.relationSnap(scope, tableName)
	index, store := snap.indexStore(ks.nameKey), snap.store(tableName)
	for _, pr := range ks.probes(params, outer, left) {
		r, p, sl, f, err := indexStoreBoundEntries(index, store, pr.suffix, pr.bound, pr.prefixLen, mask)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		entries = append(entries, r...)
		pages += p
		slabs += sl
		fetches += f
	}
	return entries, pages, slabs, fetches, nil
}

// indexLogicalInterval maps one key element's LOGICAL interval (bare order-preserving key bytes,
// ascending) to its physical slot interval under order (encoding.md §2.16): the present region
// [tag, tag+1) of the slot, tightened by the logical bounds. An ascending order keeps the endpoints
// (v ↦ tag‖v); a DESC order inverts each body, which reverses memcmp order over the prefix-free key
// bodies, so the logical lower bound becomes the physical upper bound and vice versa — `≥ v` ↦
// `< succ(tag‖~v)`, `> v` ↦ `< tag‖~v`, `< v` ↦ `≥ succ(tag‖~v)`, `≤ v` ↦ `≥ tag‖~v`. The result is
// half-open (lo inclusive, hi exclusive) whenever both ends are bounded; a nil hi (the DESC NULLS
// FIRST present region tops the slot at 0xFF) is unbounded.
func indexLogicalInterval(logical keyBound, order keyOrder) keyBound {
	tag := order.presentTag()
	b := keyBound{lo: []byte{tag}, loInc: true, hi: prefixSuccessor([]byte{tag}), hiInc: false}
	tighten := func(key []byte, logicalLo, inc bool) {
		slot := order.presentSlot(key)
		// An ascending order keeps the side; DESC flips it.
		physLo := logicalLo != order.Desc
		switch {
		case physLo && inc:
			b = intersectLo(b, slot, true)
		case physLo && !inc:
			if next := prefixSuccessor(slot); next != nil {
				b = intersectLo(b, next, true)
			} else {
				b.lo = slot
				b.hi = append([]byte(nil), slot...)
				b.hiInc = false
			}
		case !physLo && inc:
			if next := prefixSuccessor(slot); next != nil {
				b = intersectHi(b, next, false)
			}
		default:
			b = intersectHi(b, slot, false)
		}
	}
	if logical.lo != nil {
		tighten(logical.lo, true, logical.loInc)
	}
	if logical.hi != nil {
		tighten(logical.hi, false, logical.hiInc)
	}
	return b
}

// prefixedInterval places a one-slot physical interval (indexLogicalInterval) under the encoded
// prefix p; an unbounded upper end (the DESC NULLS FIRST present region tops the slot) becomes
// succ(p).
func prefixedInterval(p []byte, phys keyBound) keyBound {
	var b keyBound
	if phys.lo != nil {
		b.lo, b.loInc = concatKey(p, phys.lo), phys.loInc
	} else {
		b.lo, b.loInc = append([]byte(nil), p...), true
	}
	if phys.hi != nil {
		b.hi, b.hiInc = concatKey(p, phys.hi), phys.hiInc
	} else {
		b.hi, b.hiInc = prefixSuccessor(p), false
	}
	return b
}

// executeMutationScan executes a planned UPDATE/DELETE access path into the normalized keyed-row
// batch. A bound reading a correlated outer column (a MERGE target probe, merge.md §3) reads
// env.outer. It owns the access-method switch that used to be duplicated inline in both DML executors;
// per-row guards, storage_row_read, residual evaluation, and the phase-2 writes stay with the caller.
func (db *engine) executeMutationScan(plan mutationScanPlan, tableName string, params []Value, env *evalEnv, meter *costMeter, mask []bool) (mutationScanBatch, error) {
	// A WHERE contradiction (planner.md §3.1) reads no page and no row, and so charges nothing.
	if plan.contradiction {
		return mutationScanBatch{empty: true}, nil
	}
	store := db.lkpStoreScoped(plan.scope, tableName)
	b := plan.bound
	if b == nil {
		entries, pages, slabs, err := store.ScanWithUnits(mask)
		return mutationScanBatch{entries: entries, pages: pages, slabs: slabs}, err
	}
	if b.pk != nil {
		kb, empty := db.buildKeyBound(b.pk, params, env.outer, nil)
		if empty {
			return mutationScanBatch{empty: true}, nil
		}
		entries, pages, slabs, err := store.RangeScanWithUnits(kb, mask)
		return mutationScanBatch{entries: entries, pages: pages, slabs: slabs, fetches: store.pointFetches(kb)}, err
	}
	if b.index != nil {
		entries, pages, slabs, fetches, err := db.indexBoundEntries(plan.scope, tableName, b.index, params, env.outer, mask, nil)
		return mutationScanBatch{entries: entries, pages: pages, slabs: slabs, fetches: fetches}, err
	}
	if b.gin != nil {
		query := ginBoundQuery(plan.filter, b.gin)
		entries, pages, slabs, fetches, err := db.ginBoundRows(plan.scope, tableName, b.gin, query, nil, env, meter, mask, false)
		return mutationScanBatch{entries: entries, pages: pages, slabs: slabs, fetches: fetches}, err
	}
	if b.gist != nil {
		queries := gistQueryOperands(plan.filter, b.gist)
		entries, pages, slabs, fetches, err := db.gistBoundRows(plan.scope, tableName, b.gist, queries, nil, env, meter, mask, false)
		return mutationScanBatch{entries: entries, pages: pages, slabs: slabs, fetches: fetches}, err
	}
	if b.pkSet != nil {
		entries, pages, slabs, fetches, err := db.pkKeySetRows(store, b.pkSet, params, env.outer, mask, nil, false)
		return mutationScanBatch{entries: entries, pages: pages, slabs: slabs, fetches: fetches}, err
	}
	if b.indexSet != nil {
		entries, pages, slabs, fetches, err := db.indexKeySetEntries(plan.scope, tableName, b.indexSet, params, env.outer, mask, nil)
		if err != nil {
			return mutationScanBatch{}, err
		}
		// Retain first-probe order while guaranteeing that phase 2 can never receive the same row
		// twice if a future index-key generalization makes point-probe result sets overlap.
		seen := make(map[string]struct{}, len(entries))
		out := entries[:0]
		for _, e := range entries {
			key := string(e.Key)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, e)
		}
		return mutationScanBatch{entries: out, pages: pages, slabs: slabs, fetches: fetches}, nil
	}
	entries, pages, slabs, err := store.ScanWithUnits(mask)
	return mutationScanBatch{entries: entries, pages: pages, slabs: slabs}, err
}

// ginKeyColType is the resolved type of the key column a GIN arm reads — its index's key column at
// the arm's column tag (gin.md §4.4; untagged = the one key column) — whose element type keys the
// query terms (gin.md §4.6).
func (snap *snapshot) ginKeyColType(store *tableStore, tableName, index string, tag byte, tagged bool) colType {
	table, ok := snap.table(tableName)
	if !ok {
		panic("a GIN bound names a table")
	}
	for _, idx := range table.Indexes {
		if idx.Name != index {
			continue
		}
		cols := idx.columnOrdinals()
		pos := 0
		if tagged {
			pos = int(tag)
		}
		return store.columnType(cols[pos])
	}
	panic("a GIN bound names an index of its table")
}

// ginBoundRows materializes the candidates for mutation and nested-loop scans.
// Streaming SELECT can consume the storage keys directly instead.
func (db *engine) ginBoundRows(scope *string, tableName string, gb *ginBoundPlan, query *rExpr, queryRow storedRow, env *evalEnv, meter *costMeter, mask []bool, touchedOnly bool) (out []entry, pages, slabs, fetches int, err error) {
	snap := db.relationSnap(scope, tableName)
	store := snap.store(tableName)
	cand, pages, fullScan, err := snap.ginPostings(tableName, gb, query, queryRow, env, meter)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if fullScan {
		entries, p, sl, e := store.ScanWithUnits(mask)
		return entries, p, sl, 0, e
	}
	out = make([]entry, 0, len(cand))
	slots := store.ginSlots(mask, false)
	var read []bool
	if touchedOnly {
		read = mask
	} // Mutations preserve every stored column.
	for _, key := range cand {
		leaf, slot, n, sl, e := slots.locate(key)
		if e != nil {
			return nil, 0, 0, 0, e
		}
		row, e := leaf.maskedRowAt(slot, read)
		if e != nil {
			return nil, 0, 0, 0, e
		}
		pages += n
		slabs += sl
		fetches++
		out = append(out, entry{Key: key, Row: row})
	}
	return out, pages, slabs, fetches, nil
}

// ginPostings extracts terms and gathers storage keys in ascending order.
// A degenerate operand such as @> '{}' requires a full table scan instead.
func (snap *snapshot) ginPostings(tableName string, gb *ginBoundPlan, query *rExpr, queryRow storedRow, env *evalEnv, meter *costMeter) (keys [][]byte, pages int, fullScan bool, err error) {
	store := snap.store(tableName)
	if query == nil {
		return nil, 0, false, nil
	}
	// Extract the query's terms (extract_query_terms) — a pure planning step, NOT metered (cost.md
	// §3): evaluate Q on a scratch meter. queryRow is nil for an ordinary constant bound and the
	// combined left-hand row for an index-nested-loop sibling bound. A disjunctive bound's query is its
	// OR node (gin.md §6.3): every arm's operand is extracted, in source order, before any posting
	// list is read.
	// A combined multi-column bound (gin.md §4.4): every column's tree, tagged, under one AND on the
	// one index — ALL-mode terms of every column merge into one skip-scan.
	if len(gb.andCols) > 0 {
		trees := make([]*ginTree, 0, len(gb.andCols))
		for _, col := range gb.andCols {
			strategy, operand, _ := ginMatch(query, col.colGlobal, col.opclass)
			qv, err := operand.evalUnmetered(queryRow, env, meter)
			if err != nil {
				return nil, 0, false, err
			}
			if col.opclass.jsonb {
				if qv, err = residentValue(qv); err != nil {
					return nil, 0, false, err
				}
			}
			q, err := ginQueryTerms(col.opclass, snap.ginKeyColType(store, tableName, col.nameKey, col.tag, col.tagged), strategy, qv)
			if err != nil {
				return nil, 0, false, err
			}
			switch q.kind {
			case ginQueryEmpty:
				// One provably-empty column empties the whole conjunction.
				return nil, 0, false, nil
			case ginQueryFullScan:
				// Rows the index cannot enumerate: this column bounds nothing (the residual filter
				// applies it).
				continue
			case ginQueryWithEmpty:
				prefixes := make([][]byte, 0, len(q.terms)+1)
				for _, t := range q.terms {
					prefixes = append(prefixes, ginPostingPrefix(col.tag, col.tagged, col.opclass, t))
				}
				prefixes = append(prefixes, ginEmptyItemPrefix(col.tag, col.tagged))
				trees = append(trees, ginTreeFromTerms(true, prefixes))
				continue
			}
			tree := q.tree
			if tree == nil {
				tree = ginTreeFromTerms(strategy.isAny(), q.terms)
			}
			trees = append(trees, tree.mapTerms(func(t []byte) []byte { return ginPostingPrefix(col.tag, col.tagged, col.opclass, t) }))
		}
		if len(trees) == 0 {
			return nil, 0, true, nil
		}
		return snap.ginGather([]ginArmTree{{gb.nameKey, ginTreeNormalize(true, trees)}}, meter)
	}
	// Each arm gathers through its own (index, column) — several for a multi-arm bound.
	type armQuery struct {
		arm     ginArm
		operand *rExpr
	}
	arms := []armQuery{{gb.singleArm(), query}}
	if len(gb.orArms) > 0 {
		arms = arms[:0]
		for i, d := range ginOrArms(query) {
			arm := gb.orArms[i]
			_, q, _ := ginMatch(d, arm.colGlobal, arm.opclass)
			arms = append(arms, armQuery{arm, q})
		}
	}
	var queries []ginArmTree
	for _, aq := range arms {
		arm := aq.arm
		qv, err := aq.operand.evalUnmetered(queryRow, env, meter)
		if err != nil {
			return nil, 0, false, err
		}
		if arm.opclass.jsonb {
			if qv, err = residentValue(qv); err != nil {
				return nil, 0, false, err
			}
		}
		q, err := ginQueryTerms(arm.opclass, snap.ginKeyColType(store, tableName, arm.nameKey, arm.tag, arm.tagged), arm.strategy, qv)
		if err != nil {
			return nil, 0, false, err
		}
		switch q.kind {
		case ginQueryEmpty:
			continue
		case ginQueryFullScan:
			// Rows the index cannot enumerate (they carry no terms) may match: scan them all and let
			// the residual filter keep the right ones (gin.md §6 / §2.1). One such arm makes the
			// whole disjunction fall back.
			return nil, 0, true, nil
		case ginQueryWithEmpty:
			// <@ / = '{}': the element terms (if any) and then the empty item, one union (gin.md
			// §2/§6). The empty item's prefix sorts after every element's.
			prefixes := make([][]byte, 0, len(q.terms)+1)
			for _, t := range q.terms {
				prefixes = append(prefixes, ginPostingPrefix(arm.tag, arm.tagged, arm.opclass, t))
			}
			prefixes = append(prefixes, ginEmptyItemPrefix(arm.tag, arm.tagged))
			queries = append(queries, ginArmTree{arm.nameKey, ginTreeFromTerms(true, prefixes)})
			continue
		}
		tree := q.tree
		if tree == nil {
			tree = ginTreeFromTerms(arm.strategy.isAny(), q.terms)
		}
		tree = tree.mapTerms(func(t []byte) []byte { return ginPostingPrefix(arm.tag, arm.tagged, arm.opclass, t) })
		queries = append(queries, ginArmTree{arm.nameKey, tree})
	}
	return snap.ginGather(queries, meter)
}

// ginArmTree is one arm's query tree and the index store it gathers from (gin.md §6.3).
type ginArmTree struct {
	nameKey string
	tree    *ginTree
}

// isAny reports whether the strategy's posting lists combine by union (mode ANY: `<@`, `&&`, `?|`)
// rather than intersection (mode ALL).
func (s ginStrategy) isAny() bool {
	return s == ginOverlaps || s == ginContainedBy || s == ginJsonbExistsAny
}

// opclass is the bound column's GIN operator class.
func (gb *ginBoundPlan) opclass() ginOpclass {
	return ginOpclass{jsonb: gb.jsonb, host: gb.host}
}

// ginGroupLookups: a skip-scan leaf group of at most this many candidates finds each candidate's run
// by its own lookup; a larger one scans the group's runs once (gin.md §6.2). An implementation
// choice: both find the same postings and the group's charges do not depend on it.
const (
	ginGroupLookups = 4
	// Denser gap runs put more sparse candidates in the same leaf.
	// Avoid scanning the intervening records for these small groups.
	ginWordGroupLookups = 8
)

// ginProbeGroupLookups is one leaf group's surviving candidates by a lookup per candidate — the first
// run at or after term ‖ c holds c if any run does — and (as a one-element slice, nil when none) the
// key of the run at or after the last candidate.
func ginProbeGroupLookups(istore *tableStore, term []byte, group [][]byte) (end, found [][]byte, err error) {
	var scratch ginRunScratch
	var decodedRun []byte
	var keys [][]byte
	for _, c := range group {
		run, err := ginRunAtOrAfter(istore, term, c)
		if err != nil {
			return nil, nil, err
		}
		if run == nil {
			break // no later candidate has a run either
		}
		if !bytes.Equal(run, decodedRun) {
			if keys, err = scratch.decode(len(term), run); err != nil {
				return nil, nil, err
			}
			decodedRun = run
		}
		if _, ok := ginSearchKeys(keys, c); ok {
			found = append(found, c)
		}
		end = [][]byte{run}
	}
	return end, found, nil
}

// ginProbeGroupScan is one leaf group's surviving candidates by one scan of its runs, from
// term ‖ c_first through the first run past last (= term ‖ c_last), and that run's key.
func ginProbeGroupScan(istore *tableStore, term []byte, group [][]byte, first, last []byte) (end, found [][]byte, err error) {
	var decoder ginRunDecoder
	var keys [][]byte
	b := ginPostingBound(term)
	b.lo = first
	err = istore.ScanRange(b, func(k []byte, _ storedRow) (bool, error) {
		// Storage keys are prefix-free. The suffix begins with the
		// largest key of this run, followed by its encoded body.
		if bytes.Compare(k, last) > 0 {
			end = [][]byte{bytes.Clone(k)}
		}
		if len(group) > 0 && bytes.Compare(k[len(term):], group[0]) >= 0 {
			decoder.buf = decoder.buf[:0]
			var e error
			keys, e = decoder.appendRun(keys[:0], len(term), k)
			if e != nil {
				return false, e
			}
			// Both inputs increase. Consume each candidate at most once
			// and retain only keys from the driver, never probe scratch.
			at := 0
			for len(group) > 0 && at < len(keys) {
				switch bytes.Compare(keys[at], group[0]) {
				case -1:
					at++
				case 0:
					found = append(found, group[0])
					group = group[1:]
					at++
				case 1:
					group = group[1:]
				}
			}
		}
		return end == nil, nil
	})
	return end, found, err
}

// ginQueryKind is the outcome of a GIN opclass's extract_query_terms (gin.md §2/§6): distinct query
// terms to gather (sorted), the distinct element terms plus the empty item, a provably-empty bound,
// or the full-scan fallback for a query whose matches the index cannot enumerate.
type ginQueryKind int

const (
	ginQueryGather ginQueryKind = iota
	// ginQueryWithEmpty is the distinct element terms (sorted, possibly none) plus the empty item,
	// mode ANY: <@, and array = against an empty array (gin.md §2, format v64).
	ginQueryWithEmpty
	ginQueryEmpty
	ginQueryFullScan
)

type ginQuery struct {
	kind  ginQueryKind
	terms [][]byte
	// tree is a jsonpath strategy's AND/OR term tree (gin.md §2.2), set instead of terms.
	tree *ginTree
}

// ginQueryTerms is a resident GIN query value's terms under its operator class and strategy — what
// the gather reads, and what the planner prices from GIN term statistics (statistics.md §6.1).
// col is the indexed column's resolved type (an array's element type keys its terms). Fails only on
// a query value whose kind disagrees with it, which resolution rules out.
func ginQueryTerms(opclass ginOpclass, col colType, strategy ginStrategy, qv Value) (ginQuery, error) {
	if g := opclass.host; g != nil {
		// A host GIN opclass (builtin-registration.md §7 step 7e): ExtractQuery's terms and mode. A
		// NULL query is never TRUE (the operators are strict).
		if qv.kind == ValNull || strategy < ginHostBase || int(strategy-ginHostBase) >= len(g.ops) {
			return ginQuery{kind: ginQueryEmpty}, nil
		}
		raw, mode := g.extractQuery(g.ops[strategy-ginHostBase].symbol, qv)
		terms := ginHostTerms(raw)
		switch {
		case mode == GinSearchEverything, mode == GinSearchAll && len(terms) == 0:
			return ginQuery{kind: ginQueryFullScan}, nil
		case len(terms) == 0:
			return ginQuery{kind: ginQueryEmpty}, nil
		}
		return ginQuery{kind: ginQueryGather, tree: ginTreeFromTerms(mode == GinSearchAny, terms)}, nil
	}
	if opclass.jsonb {
		return jsonbQueryTerms(strategy, qv), nil
	}
	if col.Elem == nil {
		panic("an array_ops column is an array")
	}
	return arrayQueryTerms(strategy, *col.Elem, qv)
}

// arrayQueryTerms is the array_ops query terms (gin.md §2/§6). Each term is the element's
// order-preserving key encoding (gin.md §4) — the SAME bytes the entries carry, so a term doubles as
// its posting-list prefix. Encoding now lets us dedup distinct terms by bytes (a bijection:
// byte-dedup == value-dedup, byte-sort == value-sort) generically over every admitted element type.
func arrayQueryTerms(strategy ginStrategy, elem colType, qv Value) (ginQuery, error) {
	// A composite query element whose fields are not of the column's field types (an anonymous
	// ROW(…) compared field by field) would not key like the stored elements it may equal, so the
	// bound reads every row and the residual decides (gin.md §4.6).
	if elem.Composite {
		fits := true
		switch {
		case strategy == ginMember:
			fits = ginValueFits(elem, qv)
		case qv.kind == ValArray:
			for _, v := range qv.arrayVal().Elements {
				if !ginValueFits(elem, v) {
					fits = false
					break
				}
			}
		}
		if !fits {
			return ginQuery{kind: ginQueryFullScan}, nil
		}
	}
	var terms [][]byte
	hasNull := false
	isEmpty := false
	if strategy == ginMember {
		// `c = ANY(col)`: the query operand is a SCALAR, not an array. A NULL c can equal no element,
		// so the bound is provably empty (gin.md §6). c may be a different numeric type than the
		// elements (an integer against decimal[], a decimal against i32[]); ginQueryTerm converts it to
		// the element type or reports that no element can equal it.
		if qv.kind == ValNull {
			return ginQuery{kind: ginQueryEmpty}, nil
		}
		t, ok, err := ginQueryTerm(elem, qv)
		if err != nil {
			return ginQuery{}, err
		}
		if !ok {
			return ginQuery{kind: ginQueryEmpty}, nil // c equals no element of the indexed type
		}
		terms = append(terms, t)
	} else {
		if qv.kind != ValArray {
			return ginQuery{kind: ginQueryEmpty}, nil // a NULL whole-array (or non-array) query → provably empty
		}
		// unmatchable: a query element no stored element can equal (an f64 not exactly an f32 against
		// an f32[] index — ginQueryTerm). It reaches no posting list, so @> and array = (which need
		// EVERY query element present) are provably empty; && and <@ skip it.
		unmatchable := false
		seen := make(map[string]bool)
		for _, el := range qv.arrayVal().Elements {
			if el.kind == ValNull {
				hasNull = true // a NULL element carries no term
				continue
			}
			t, ok, err := ginQueryTerm(elem, el)
			if err != nil {
				return ginQuery{}, err
			}
			if !ok {
				unmatchable = true
				continue
			}
			if !seen[string(t)] {
				seen[string(t)] = true
				terms = append(terms, t)
			}
		}
		isEmpty = len(qv.arrayVal().Elements) == 0
		if unmatchable && strategy != ginOverlaps && strategy != ginContainedBy {
			return ginQuery{kind: ginQueryEmpty}, nil
		}
		slices.SortFunc(terms, bytes.Compare)
	}

	switch strategy {
	case ginContains:
		if isEmpty {
			// @> '{}': every non-NULL array contains the empty array — not derivable from the index;
			// fall back to the full scan (the residual filter keeps the right rows — gin.md §6).
			return ginQuery{kind: ginQueryFullScan}, nil
		}
		if hasNull {
			return ginQuery{kind: ginQueryEmpty}, nil // @> a query with a NULL element is never TRUE
		}
	case ginContainedBy:
		// col <@ Q: Q's element terms and the empty item (a NULL element of Q matches nothing, so it
		// is skipped like &&'s) — gin.md §2.
		return ginQuery{kind: ginQueryWithEmpty, terms: terms}, nil
	case ginEqual:
		if isEmpty {
			// col = '{}' equals exactly the rows holding an empty array, which carry the empty item.
			return ginQuery{kind: ginQueryWithEmpty, terms: terms}, nil
		}
		if len(terms) == 0 {
			// col = Q with NO non-NULL term and some NULL element ('{NULL}'). The rows it matches
			// ({NULL}, …) carry NO index entry, so the index cannot enumerate them: fall back to the
			// full scan and let the residual = keep them (gin.md §6). NOT a provably-empty bound —
			// and a Q with ≥1 non-NULL element is NOT caught here (it gathers, even when it also has
			// a NULL element).
			return ginQuery{kind: ginQueryFullScan}, nil
		}
	case ginOverlaps:
		if len(terms) == 0 {
			return ginQuery{kind: ginQueryEmpty}, nil // && with no non-NULL term overlaps nothing
		}
	}
	return ginQuery{kind: ginQueryGather, terms: terms}, nil
}

// ginValueFits reports whether v is a value of the resolved type ct exactly — the kind the column
// stores, an integer within its width — so its key is the key of an equal stored value (gin.md
// §4.6). NULL fits anywhere (a NULL field keys as the NULL slot).
func ginValueFits(ct colType, v Value) bool {
	if v.kind == ValNull {
		return true
	}
	switch {
	case ct.Composite:
		if v.kind != ValComposite {
			return false
		}
		vals := *v.composite()
		if len(vals) != len(ct.Fields) {
			return false
		}
		for i, f := range ct.Fields {
			if !ginValueFits(f.Type, vals[i]) {
				return false
			}
		}
		return true
	case ct.Elem != nil:
		if v.kind != ValArray {
			return false
		}
		for _, el := range v.arrayVal().Elements {
			if !ginValueFits(*ct.Elem, el) {
				return false
			}
		}
		return true
	case ct.RangeElem != nil:
		if v.kind != ValRange {
			return false
		}
		r := v.rangeVal()
		for _, b := range []*Value{r.Lower, r.Upper} {
			if b != nil && !ginValueFits(*ct.RangeElem, *b) {
				return false
			}
		}
		return true
	case ct.Enum != nil:
		return v.kind == ValEnum
	case ct.Host != nil:
		if ct.Host.valueKind != 0 {
			// A built-in's inline value (date's, time's): its kind (builtin-registration.md §3.6 item 5).
			return v.kind == ct.Host.valueKind
		}
		return v.kind == ValHost && v.hostType().name == ct.Host.name
	}
	s := ct.Scalar
	switch v.kind {
	case ValInt:
		return s.IsInteger() && s.InRange(v.num)
	case ValText:
		return s == scalarText
	case ValBpchar:
		return s == scalarBpchar
	case ValBool:
		return s == scalarBool
	case ValDecimal:
		return s == scalarDecimal
	case ValFloat32:
		return s == scalarFloat32
	case ValFloat64:
		return s == scalarFloat64
	}
	return false
}

// ginGather combines posting lists in storage-key order. The caller
// charges the page reads. The gather accounts for entries it visits.
func (snap *snapshot) ginGather(arms []ginArmTree, meter *costMeter) (cand [][]byte, pages int, fullScan bool, err error) {
	g := ginGatherer{meter: meter}
	if len(arms) == 1 {
		g.istore = snap.indexStore(arms[0].nameKey)
		if cand, err = g.eval(arms[0].tree); err != nil {
			return nil, 0, false, err
		}
	} else {
		// A disjunction: each arm's candidates in source order, unioned (gin.md §6.3), each through
		// its own index.
		postings := make([][][]byte, 0, len(arms))
		for _, arm := range arms {
			g.istore = snap.indexStore(arm.nameKey)
			keys, e := g.eval(arm.tree)
			if e != nil {
				return nil, 0, false, e
			}
			postings = append(postings, keys)
		}
		cand = unionPostings(postings)
	}
	meter.Charge(costs.GinEntry * int64(g.entries))
	return cand, g.pages, false, nil
}

// jsonbQueryTerms is the jsonb_ops query terms (gin.md §2.1) of a resident query operand qv, with the
// degenerate shapes — `@>`: a NULL Q is provably empty, a term-less Q (`{}`, `[]`, …) falls back to
// the full scan, else its index terms ALL; `?`: a NULL k is empty, else its one key term; `?|`: a NULL
// K or no non-NULL key is empty, else the keys' terms ANY; `?&`: a NULL K is empty, no non-NULL key
// falls back to the full scan, else the keys' terms ALL. The gather is lossy; the residual operator
// rechecks every candidate.
func jsonbQueryTerms(strategy ginStrategy, qv Value) ginQuery {
	if qv.kind == ValNull {
		return ginQuery{kind: ginQueryEmpty} // every strategy is strict: a NULL query operand matches nothing
	}
	var terms [][]byte
	switch strategy {
	case ginJsonPathExists, ginJsonPathMatch:
		// `@?` / `@@` (gin.md §2.2): the tree PostgreSQL extracts from the path, or the full scan when
		// nothing is extractable. The path text is a jsonpath value's canonical text, already compiled
		// at resolve; a term never depends on the environment's casing table.
		if qv.kind != ValJSONPath {
			return ginQuery{kind: ginQueryEmpty}
		}
		path, err := compile(qv.str(), nil)
		if err != nil {
			return ginQuery{kind: ginQueryFullScan}
		}
		tree := jsonPathGinTree(&path, strategy == ginJsonPathExists)
		if tree == nil {
			return ginQuery{kind: ginQueryFullScan}
		}
		return ginQuery{kind: ginQueryGather, tree: tree}
	case ginJsonbContains:
		if qv.kind != ValJSONB {
			return ginQuery{kind: ginQueryEmpty}
		}
		terms = ginJsonbIndexTerms(qv.jsonb())
		if len(terms) == 0 {
			return ginQuery{kind: ginQueryFullScan} // a term-less Q is contained by rows the index cannot enumerate
		}
	case ginJsonbExists:
		if qv.kind != ValText {
			return ginQuery{kind: ginQueryEmpty}
		}
		terms = [][]byte{ginJsonbKeyTerm(qv.str())}
	default: // ginJsonbExistsAny / ginJsonbExistsAll — a text[] of keys
		if qv.kind != ValArray {
			return ginQuery{kind: ginQueryEmpty}
		}
		for _, el := range qv.arrayVal().Elements {
			if el.kind == ValNull {
				continue // a NULL key is skipped (json-sql-functions.md §1.2)
			}
			terms = append(terms, ginJsonbKeyTerm(el.str()))
		}
		if len(terms) == 0 {
			if strategy == ginJsonbExistsAny {
				return ginQuery{kind: ginQueryEmpty} // ?| with no non-NULL key matches nothing
			}
			return ginQuery{kind: ginQueryFullScan} // ?& with no non-NULL key is TRUE for every non-NULL document
		}
		slices.SortFunc(terms, bytes.Compare)
		terms = slices.CompactFunc(terms, bytes.Equal)
	}
	return ginQuery{kind: ginQueryGather, terms: terms}
}

// ginQueryTerm is the GIN term for one non-NULL query value against an index whose elements are
// elem — the element's order-preserving key encoding (gin.md §4), the same bytes the entries carry —
// or ok=false when the value can equal NO stored element. A float query value may be the OTHER float
// width (f64 = ANY(f32[]) compares by promoting the f32 elements, float.md §2), so it is first
// converted to the element width: an f32 value widens exactly; an f64 value narrows only when it is
// exactly an f32 (or NaN — every NaN is one value, float.md §3), else no f32 element can equal it.
// The float key canonicalizes -0 → +0 and every NaN (encoding.md §2.8), so term equality is exactly
// SQL float =. Integer and decimal compare by value (2 = 2.0), so a value of one against elements of
// the other is converted too (gin.md §2 Numeric terms): an integer becomes a decimal exactly; a
// decimal becomes an integer only when it is integral and in the element's range, else no element can
// equal it. An integer outside a narrower element's range equals no element either. Every other value
// takes the shared element term (ginElementTerm), which never collates or fails.
func ginQueryTerm(elem colType, v Value) ([]byte, bool, error) {
	if v.kind == ValHost && elem.Host != nil && elem.Host.classRule != nil && elem.checkHostUse(v) != nil {
		// A value the element use's class cannot hold equals no element (layout-classes.md §13.7 7i
		// item 6).
		return nil, false, nil
	}
	if !elem.isScalar() {
		// An enum, composite, or jsonb query element has the column's element type (gin.md §4.6).
		t, err := ginElementTerm(elem, v)
		return t, err == nil, err
	}
	scalar := elem.Scalar
	switch {
	case scalar == scalarDecimal && v.kind == ValInt:
		t, err := ginElementTerm(elem, DecimalValue(decimalFromInt64(v.num)))
		return t, err == nil, err
	case scalar.IsInteger() && v.kind == ValDecimal:
		d := *v.decimal()
		if d.truncToScale(0).Cmp(d) != 0 {
			return nil, false, nil
		}
		n, ok := d.toInt64Round()
		if !ok || !scalar.InRange(n) {
			return nil, false, nil
		}
		t, err := ginElementTerm(elem, IntValue(n))
		return t, err == nil, err
	case scalar.IsInteger() && v.kind == ValInt && !scalar.InRange(v.num):
		return nil, false, nil
	case scalar == scalarFloat32 && v.kind == ValFloat64:
		x := v.f64()
		narrowed := float32(x)
		if !math.IsNaN(x) && float64(narrowed) != x {
			return nil, false, nil
		}
		return encodeFloat32Key(math.Float32bits(narrowed)), true, nil
	case scalar == scalarFloat64 && v.kind == ValFloat32:
		return encodeFloat64Key(math.Float64bits(float64(v.f32()))), true, nil
	}
	t, err := ginElementTerm(elem, v)
	return t, err == nil, err
}

// gistBoundRows gathers a GiST-bounded scan's candidate rows (spec/design/gist.md §5). Evaluates the
// query operands (one per key column, §5.2), then DESCENDS the index's resident R-tree visiting only
// children consistent with the query, collecting candidate storage keys at the leaves; each candidate
// row is point-looked-up in storage-key order. The original &&/@>/= predicate stays the residual WHERE
// filter (always-recheck), so the result is exactly the full-scan result — the bound only narrows which
// rows are fetched. Returns the candidate (key, row) Entry pairs + the up-front (page_read,
// value_decompress) block (tree nodes visited + each candidate's lookup); gist_descent (per interior)
// is charged on meter directly. Degenerate constant queries (gist.md §5): a NULL Q and an empty &&
// query match nothing; an empty @> query (col @> 'empty') leaves its column unconstrained, and a bound
// with no constrained column left matches every row → full-scan fallback (the empty bound is invisible
// to the overlap-descend).
func (db *engine) gistBoundRows(scope *string, tableName string, gb *gistBoundPlan, queries []*rExpr, queryRow storedRow, env *evalEnv, meter *costMeter, mask []bool, keysOnly bool) (out []entry, pages, slabs, fetches int, err error) {
	snap := db.relationSnap(scope, tableName)
	store := snap.store(tableName)
	if len(queries) != len(gb.comps) {
		return nil, 0, 0, 0, nil
	}
	// Extracting the constant or once-per-outer sibling query is a planning step, NOT metered. Every
	// component's operand is evaluated, in key order, before any degenerate case is decided.
	values := make([]Value, len(queries))
	for i, query := range queries {
		if query == nil {
			return nil, 0, 0, 0, nil
		}
		qv, err := query.evalUnmetered(queryRow, env, meter)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		values[i] = qv
	}
	// Form the resident-tree search query from each constant, handling strategy-specific degenerate
	// cases. A NULL query is never TRUE for any row (all strategies), and an empty && query overlaps
	// nothing, so either empties the whole conjunction.
	gq := make([]gistQuery, len(values))
	strats := make([]gistStrategy, len(values))
	allAny := true
	for i, c := range gb.comps {
		qv := values[i]
		strats[i] = c.strategy
		if c.strategy == gistHost {
			// Both operators and predicates are strict. Coerce each non-key
			// argument exactly as the resolved call does (host-types.md §7.2).
			if qv.kind == ValNull {
				return nil, 0, 0, 0, nil
			}
			if p := c.probe.predicate; p != nil {
				inputs := *qv.composite()
				for _, arg := range inputs {
					if arg.IsNull() {
						return nil, 0, 0, 0, nil
					}
				}
				test := p.prepare(p.indexedArg, coerceSigRow(queries[i].hostArgs(), inputs))
				gq[i] = gistQuery{hostTest: test, any: test == nil}
			} else {
				query, _ := coerceSigArg(c.probe.right.sig, qv)
				gq[i] = gistQuery{hostSym: c.probe.symbol, hostQ: query}
			}
			allAny = false
			continue
		}
		if c.strategy == gistEqual {
			// scalar `=` (gist.md §6): encode the constant to its order-preserving key bytes.
			if qv.kind == ValNull {
				return nil, 0, 0, 0, nil
			}
			if c.hostKey != nil {
				if qv, err = residentValue(qv); err != nil {
					return nil, 0, 0, 0, err
				}
				if qv.kind == ValHost && !c.hostKey.fits(qv) {
					return nil, 0, 0, 0, nil
				}
			}
			// A query of another width of the key's family (an i32 beside an i16 key, an f64 beside
			// an f32 one — a per-pair operator, builtin-registration.md §8 item 14) is the key's value
			// when it converts exactly; otherwise no key equals it.
			qv, ok := pointValue(c.scalarType, qv)
			if !ok {
				return nil, 0, 0, 0, nil
			}
			k, e := encodeKeyValue(c.scalarType, qv, nil)
			if e != nil {
				panic("a fixed-width GiST scalar key is infallible (no collation)")
			}
			gq[i] = gistQuery{skey: k}
			allAny = false
			continue
		}
		if qv.kind != ValRange {
			return nil, 0, 0, 0, nil // a NULL (or non-range) query is never TRUE (both && and @>)
		}
		qr := qv.rangeVal()
		if qr.Empty {
			if c.strategy == gistContains {
				// col @> 'empty' is TRUE for every non-NULL row, but an empty bound is absorbed by the
				// union, so it is invisible to the overlap-descend (a false-negative trap, gist.md §5):
				// this column is unconstrained.
				gq[i] = gistQuery{any: true}
				continue
			}
			return nil, 0, 0, 0, nil // col && 'empty' overlaps nothing
		}
		gq[i] = gistQuery{rng: qr}
		allAny = false
	}
	if allAny {
		// No constrained column left (a lone col @> 'empty'): fall back to the full scan; the residual
		// @> keeps every row.
		entries, p, sl, e := store.ScanWithUnits(mask)
		return entries, p, sl, 0, e
	}
	// Charge page_read per node visited and gist_descent per bound tested.
	var skeys [][]byte
	if tree := snap.gistTreeFor(gb.nameKey); tree != nil {
		nodes, tested := 0, 0
		var err error
		skeys, nodes, tested, err = tree.search(gq, strats, meter)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		pages += nodes
		meter.Charge(costs.GistDescent * int64(tested))
	}
	// Point-look-up each candidate in storage-key order (the candidates ARE storage keys).
	slices.SortFunc(skeys, bytes.Compare)
	skeys = slices.CompactFunc(skeys, bytes.Equal)
	for _, key := range skeys {
		if keysOnly {
			out = append(out, entry{Key: key})
			continue
		}
		row, ok, n, sl, e := store.GetWithUnits(key, mask)
		if e != nil {
			return nil, 0, 0, 0, e
		}
		pages += n
		slabs += sl
		fetches++
		if !ok {
			return nil, 0, 0, 0, newError(DataCorrupted, "a GiST entry references a stored row")
		}
		out = append(out, entry{Key: key, Row: row})
	}
	return out, pages, slabs, fetches, nil
}

// unionPostings returns the storage keys present in ANY posting list (the && mode-ANY combine),
// deduplicated and sorted ascending.
func unionPostings(postings [][][]byte) [][]byte {
	// Lists from one term or a child tree are already unique and ordered.
	switch len(postings) {
	case 0:
		return nil
	case 1:
		return postings[0]
	case 2:
		a, b := postings[0], postings[1]
		merged := make([][]byte, 0, len(a)+len(b))
		for len(a) > 0 && len(b) > 0 {
			cmp := bytes.Compare(a[0], b[0])
			if cmp <= 0 {
				merged = append(merged, a[0])
				a = a[1:]
			} else {
				merged = append(merged, b[0])
			}
			if cmp >= 0 {
				b = b[1:]
			}
		}
		merged = append(merged, a...)
		return append(merged, b...)
	}

	seen := make(map[string]bool)
	var out [][]byte
	for _, list := range postings {
		for _, k := range list {
			if !seen[string(k)] {
				seen[string(k)] = true
				out = append(out, k)
			}
		}
	}
	slices.SortFunc(out, bytes.Compare)
	return out
}

// prefixSuccessor is the byte-successor of a prefix: the smallest byte string greater
// than every string that extends p. Increment the last non-0xFF byte and truncate after
// it; an all-0xFF prefix has no successor (nil ⇒ unbounded high end).
func prefixSuccessor(p []byte) []byte {
	return prefixSuccessorInto(nil, p)
}

func prefixSuccessorInto(dst, p []byte) []byte {
	s := append(dst[:0], p...)
	for len(s) > 0 {
		if s[len(s)-1] == 0xFF {
			s = s[:len(s)-1]
		} else {
			s[len(s)-1]++
			return s
		}
	}
	return nil
}

// detectPKBound constructs the maximal equality prefix plus optional next-member range for a PK
// tuple. filters are walked independently as top-level AND chains (ordinary scans pass WHERE;
// index-nested-loop passes ON and WHERE). siblingColumns has the same meaning as asBoundTerm.
func (db *engine) detectPKBound(filters []*rExpr, rel scopeRel, siblingColumns columnRanges) *pkBoundPlan {
	pk := rel.table.PKIndices()
	if len(pk) == 0 {
		return nil
	}
	bp := &pkBoundPlan{memberCount: len(pk)}
	for _, ci := range pk {
		ty, ok := rel.table.Columns[ci].Type.keyScalar()
		if !ok {
			break
		}
		coll, push := db.keyCollationCtx(rel.table.Columns[ci])
		if !push {
			break
		}
		colColl := ""
		if coll != nil {
			colColl = coll.Name
		}
		var eqs []*rExpr
		var ranges []boundTerm
		var walk func(*rExpr)
		walk = func(e *rExpr) {
			if e == nil {
				return
			}
			if e.kind == reAnd {
				walk(e.lhs)
				walk(e.rhs)
				return
			}
			key := columnMatch(rel.offset + ci)
			if t, ok := asBoundTerm(e, key, ty, colColl, siblingColumns); ok {
				if t.op == opEq {
					eqs = append(eqs, t.src)
				} else {
					ranges = append(ranges, t)
				}
			} else if t, ok := pkOffsetTerm(e, key, ty); ok {
				ranges = append(ranges, t)
			}
		}
		for _, filter := range filters {
			walk(filter)
		}
		if len(eqs) > 0 {
			bp.eqCols = append(bp.eqCols, pkEqCol{name: rel.table.Columns[ci].Name, colType: ty, coll: coll, host: rel.table.Columns[ci].Type.hostKeyUse(), srcs: eqs, ranges: ranges})
			continue
		}
		if len(ranges) > 0 {
			bp.rangeName, bp.rangeType, bp.rangeColl, bp.rangeTerms = rel.table.Columns[ci].Name, ty, coll, ranges
			bp.rangeHost = rel.table.Columns[ci].Type.hostKeyUse()
		}
		break
	}
	if len(bp.eqCols) == 0 && bp.rangeTerms == nil {
		return nil
	}
	return bp
}

// A symbolic parameter offset tightens an integer PK range at execution.
// Only inequalities are eligible. Overflow leaves the residual in charge.
func pkOffsetTerm(e *rExpr, key keyMatch, ty scalarType) (boundTerm, bool) {
	if e.kind != reCompare || e.op == opEq || e.op == opNe || !ty.IsInteger() {
		return boundTerm{}, false
	}
	x, src, op := e.lhs, e.rhs, e.op
	if key.matches(src) {
		x, src, op = src, x, flipCompare(op)
	}
	if !key.matches(x) || src.kind != reArith || src.kreg != nil || src.result != ty ||
		(src.op != opAdd && src.op != opSub) || src.lhs.kind != reParam || src.rhs.kind != reConstInt {
		return boundTerm{}, false
	}
	return boundTerm{op: op, src: src}, true
}

// keyMatch is what a bound's key operand is (spec/design/indexes.md §5): a plain column at a
// global ordinal (the PK bound and a column index key), or a resolved index EXPRESSION matched
// structurally against a WHERE conjunct operand (an expression index key). For the expression
// form, the key's Column(i) is table-local and matches a WHERE Column(i + offset). Go has no sum
// types: expr == nil discriminates the column form (read col) from the expression form.
type keyMatch struct {
	col    int
	expr   *rExpr
	offset int
}

func columnMatch(globalOrdinal int) keyMatch  { return keyMatch{col: globalOrdinal} }
func exprMatch(e *rExpr, offset int) keyMatch { return keyMatch{expr: e, offset: offset} }

// matches reports whether a WHERE conjunct operand x is this key's operand.
func (k keyMatch) matches(x *rExpr) bool {
	if k.expr == nil {
		return x.kind == reColumn && x.index == k.col
	}
	return exprComparison{offset: k.offset, indexKey: true}.equal(x, k.expr)
}

// castElemHost is a reCast's target entry when it names one (a cast into a preloaded type with no
// scalar member, bytea → uuid), else nil.
func castElemHost(e *rExpr) *hostTypeEntry {
	if e.castElem == nil {
		return nil
	}
	return e.castElem.Host
}

// B-tree and GiST compare resolved keys using the same structural walk
// (indexes.md §5.1). The implication prover, estimator and conflict inference
// retain their narrower set of recognized shapes.
type exprComparison struct {
	offset   int // shift a stored column into the query's scope
	indexKey bool
}

func rexprEqShifted(a, b *rExpr, offset int) bool {
	return exprComparison{offset: offset}.equal(a, b)
}

func (m exprComparison) equal(a, b *rExpr) bool {
	if a == nil || b == nil {
		return a == b
	}
	// Use the same call role as the persisted binding, including for a
	// registration lowered to a built-in operation by an engine kernel.
	if m.indexKey && callRole(a) != callRole(b) {
		return false
	}
	// An IN list is its left-deep OR chain (cost.md §7f). Only a key
	// comparison also needs the registration of the OR itself.
	orPair := (a.kind == reOr || a.kind == reInList) && (b.kind == reOr || b.kind == reInList)
	if (m.indexKey || !orPair) && !kregEqual(a.kreg, b.kreg) {
		return false
	}
	if orPair {
		return slices.EqualFunc(m.orSpine(a), m.orSpine(b), m.equal)
	}
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case reColumn:
		return a.index == b.index+m.offset
	case reConstInt:
		// The type too: `1` and `1::i64` are different constants.
		return a.cInt == b.cInt && a.result == b.result
	case reConstBool:
		return a.cBool == b.cBool
	case reConstText:
		return a.cText == b.cText
	case reConstNull:
		return true
	// Each call representation identifies the operation. All of them
	// compare their ordered arguments below, including nested calls.
	case reScalarFunc:
		if a.sfunc != b.sfunc || a.result != b.result {
			return false
		}
	case reHostFunc:
		// The registration id fixes the concrete signature and strictness
		// across copies of a snapshot's registry (a cast is always strict).
		// Generic and rewritten calls carry additional per-call types.
		if !m.indexKey || a.hostFn == nil || b.hostFn == nil || a.index != b.index ||
			a.hostRes != nil || b.hostRes != nil || a.writtenArgs() != nil || b.writtenArgs() != nil ||
			a.hostVolatile || b.hostVolatile ||
			(a.hostColl == nil) != (b.hostColl == nil) || a.hostColl != nil && *a.hostColl != *b.hostColl {
			return false
		}
	case reRangeCtor:
		if !m.indexKey || a.relem != b.relem {
			return false
		}
	case reCoalesce:
		if a.caseDecimal != b.caseDecimal {
			return false
		}
	case reNullIf:
		if a.caseDecimal != b.caseDecimal || a.nullifWidenFloat != b.nullifWidenFloat {
			return false
		}
	case reGreatestLeast:
		if a.greatest != b.greatest || a.caseDecimal != b.caseDecimal || !collationsEqual(a.collation, b.collation) {
			return false
		}
	case reArith:
		// The result type too: an i32 sum raises where an i64 one does not.
		return a.op == b.op && a.result == b.result &&
			m.equal(a.lhs, b.lhs) &&
			m.equal(a.rhs, b.rhs)
	case reCast:
		// A scalar cast, no typmod / varchar(n) (those would change the value's byte form).
		return a.typmod == nil && b.typmod == nil && a.varchar == nil && b.varchar == nil && a.temporal == nil && b.temporal == nil &&
			a.result == b.result && castElemHost(a) == castElemHost(b) && m.equal(a.operand, b.operand)
	case reNeg, reNot:
		return m.equal(a.operand, b.operand)
	case reCasing:
		// lower and upper carry their direction on a dedicated node.
		return a.casingUpper == b.casingUpper && m.equal(a.operand, b.operand)
	case reCompare:
		// A comparison (status = 'active', amt > 0) is the canonical partial-index predicate shape
		// (indexes.md §9): same operator + same derived collation + structurally-equal operands.
		// `=`/`<>` are byte identity under every collation (collation.md §7), so their collation
		// never changes the value — only an ordering comparison must agree on it (a persisted index
		// expression derives by the storage rule, §1 "Function results").
		return a.op == b.op &&
			(a.op == opEq || a.op == opNe || collationsEqual(a.collation, b.collation)) &&
			m.equal(a.lhs, b.lhs) && m.equal(a.rhs, b.rhs)
	case reAnd:
		return m.equal(a.lhs, b.lhs) && m.equal(a.rhs, b.rhs)
	case reIsNull:
		return a.negated == b.negated && m.equal(a.operand, b.operand)
	case reIsBool:
		return a.boolTest == b.boolTest && a.negated == b.negated && m.equal(a.operand, b.operand)
	default:
		return false
	}
	return slices.EqualFunc(a.sargs, b.sargs, m.equal)
}

// orSpine is the disjuncts of an OR's left spine in order — a reInList's operands are its own
// left-deep chain's — with the leftmost being no OR. A right operand stays whole.
func (m exprComparison) orSpine(e *rExpr) []*rExpr {
	var rights []*rExpr
	node := e
	// Keep a nested registered OR intact so its binding is checked too.
	for node == e || !m.indexKey || node.kreg == nil {
		if node.kind == reOr {
			rights = append(rights, node.rhs)
			node = node.lhs
		} else if node.kind == reInList {
			for i := len(node.sargs) - 1; i >= 1; i-- {
				rights = append(rights, node.sargs[i])
			}
			node = node.sargs[0]
		} else {
			break
		}
	}
	rights = append(rights, node)
	slices.Reverse(rights)
	return rights
}

// collationsEqual reports whether two derived collations are the same (both nil / C, or both a
// loaded collation of the same name) — used to compare comparison nodes in rexprEqShifted.
func collationsEqual(a, b *compiledCollation) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Name == b.Name
}

// asBoundTerm recognizes a single comparison conjunct: a comparison (=,<,<=,>,>=) whose one side
// matches the bound's key operand (a bare LOCAL column at key.col, or the resolved index
// expression — a correlated reOuterColumn is a different kind, so it never matches) and whose
// other side is a const-source of the key's own type (a promoted comparison — e.g. intpk = 2.5 → a
// reConstDecimal — does not match, so it stays residual). The op is flipped when the key is on the
// right.
type columnRange struct {
	start int
	end   int
}

func (r columnRange) contains(index int) bool {
	return index >= r.start && index < r.end
}

type columnRanges []columnRange

func (r columnRanges) contains(index int) bool {
	for _, span := range r {
		if index >= span.start && index < span.end {
			return true
		}
	}
	return false
}

func asBoundTerm(e *rExpr, key keyMatch, pkType scalarType, colColl string, siblingColumns columnRanges) (boundTerm, bool) {
	if e.kind != reCompare {
		return boundTerm{}, false
	}
	// A comparison bounds the key only when ITS resolved collation matches the key column's frozen
	// collation (colColl) — so the comparison orders text the SAME way the B-tree is keyed
	// (spec/design/collation.md §8). C key ⇔ a C/byte comparison (both empty); a collated key ⇔ a
	// comparison under the SAME collation (the column's implicit collation, or an explicit
	// COLLATE "<that name>"). A comparison under a DIFFERENT collation — name COLLATE "C" over a
	// unicode column, COLLATE "de" over unicode — does NOT match: its order disagrees with the
	// stored keys, so it stays a full scan + residual filter. (A *skewed* collated key never reaches
	// here — keyCollationCtx refuses the whole bound, §12.) The probe is then encoded in the key
	// column's form (sort key for a Full-collated column — buildKeyBound/indexBoundRows). One
	// exception: an EQUALITY on an expression key bounds under any comparison collation (one that
	// reaches here is C-keyed — a collated expression key stops the prefix first), since every
	// deterministic collation's `=` is byte identity (§7) — so lower(email) = $1 still seeks when
	// email is collated and the comparison inherits that collation through lower (§1 "Function
	// results").
	cmpColl := ""
	if e.collation != nil {
		cmpColl = e.collation.Name
	}
	if cmpColl != colColl && !(e.op == opEq && key.expr != nil) {
		return boundTerm{}, false
	}
	switch e.op {
	case opEq, opLt, opLe, opGt, opGe:
	default:
		return boundTerm{}, false
	}
	isKey := func(x *rExpr) bool { return key.matches(x) }
	switch {
	case isKey(e.lhs) && isConstSource(e.rhs, pkType, siblingColumns):
		return boundTerm{op: e.op, src: boundSource(e.rhs)}, true
	case isKey(e.rhs) && isConstSource(e.lhs, pkType, siblingColumns):
		return boundTerm{op: flipCompare(e.op), src: boundSource(e.lhs)}, true
	}
	return boundTerm{}, false
}

// isConstSource reports whether e is constant for the whole scan (no per-row input) AND of a type
// that encodes into the PK key space: a same-family const literal, a NULL literal (⇒ a provably
// empty range), a bind parameter $N (its inferred type matched the PK via the comparison; a value
// that does not fit is caught at buildKeyBound), or a bare correlated reOuterColumn — its value is a
// runtime constant for a given outer row, so the inner subquery's PK is bounded by the current outer
// row's column and seeks instead of re-scanning the whole inner table per outer row (cost.md §3
// "bounded scan", grammar.md §26). A type-mismatched outer reference is wrapped in a cast by the
// resolver (as for a const literal), so it never arrives here bare — the type check stays implicit.
//
// siblingColumns opens the index-nested-loop door (cost.md §3 "JOIN"): a bare reColumn in the
// selected physical-left relation's global slot interval is a valid per-outer-row bound source.
// nil (the ordinary once-materialized bound) accepts only literals/params/outer references.
func isConstSource(e *rExpr, pkType scalarType, siblingColumns columnRanges) bool {
	switch e.kind {
	case reParam, reConstNull, reOuterColumn:
		return true
	case reColumn:
		return siblingColumns.contains(e.index)
	case reConstInt:
		return pkType.IsInteger()
	case reConstBool:
		return pkType.IsBool()
	case reConstTimestamp:
		// A timestamp constant pairs only with a timestamp key, which seeks by its class's carrier.
		return pkType == hostClassCarrier(timestampHostType.class())
	case reConstTimestamptz:
		// A timestamptz constant pairs only with a timestamptz key, which seeks by its class's carrier.
		return pkType == hostClassCarrier(timestamptzHostType.class())
	case reConstDate:
		// A date constant pairs only with a date key, which seeks by its class's carrier.
		return pkType == hostClassCarrier(dateHostType.class())
	case reConstTime:
		// A time constant pairs only with a time key, which seeks by its class's carrier.
		return pkType == hostClassCarrier(timeHostType.class())
	case reConstText:
		return pkType.IsText()
	case reConstBpchar:
		return pkType.IsBpchar()
	case reConstHost:
		// The comparison's resolution pairs a host key only with a constant of its own type, and the
		// bound encoder keys it by its class (indexes.md §5.1, host-types.md §8).
		return true
	case reConstDecimal:
		return pkType.IsDecimal()
	case reConstInterval:
		return pkType.IsInterval()
	case reConstFloat32, reConstFloat64:
		// Either width bounds either float key (a per-pair float comparison); encodeBoundKey
		// converts it exactly or finds no equal key.
		return pkType.IsFloat()
	}
	return false
}

// boundSource is a bound term's source as the key encodes it: a bpchar constant is the text
// constant of its stripped value, since a bpchar key holds the stripped string (encoding.md §2.18,
// spec/design/bpchar.md §4); any other source is unchanged.
func boundSource(e *rExpr) *rExpr {
	if e.kind == reConstBpchar {
		return &rExpr{kind: reConstText, cText: bpcharTrim(e.cText)}
	}
	return e
}

// buildPKEqualityPrefix encodes the PK equality prefix once, including duplicate-source and
// same-column-range contradictions. didWiden preserves the deferred float-key fallback.
func (db *engine) buildPKEqualityPrefix(bp *pkBoundPlan, params []Value, outer []storedRow, left storedRow, scratch *seekBuffers) (p []byte, widened keyBound, didWiden, empty bool) {
	if scratch != nil {
		p = scratch.prefix[:0]
	}
	for _, ec := range bp.eqCols {
		var agreed []byte
		for _, src := range ec.srcs {
			key, isNull, ok := encodeProbeKey(ec.colType, ec.host, src, params, outer, ec.coll, left, scratch.component(agreed))
			if isNull {
				return nil, keyBound{}, false, true
			}
			if !ok {
				// Float bound encoding remains deferred. Preserve the old sound widening (and its
				// INL re-scan shape), retaining only any already-encoded leading tuple prefix.
				if ec.colType.IsFloat() {
					if len(p) == 0 {
						return nil, unboundedBound(), true, false
					}
					b := keyBound{lo: append([]byte(nil), p...), loInc: true, hi: prefixSuccessor(p), hiInc: false}
					return nil, b, true, boundEmpty(b)
				}
				return nil, keyBound{}, false, true
			}
			if agreed == nil {
				agreed = key
			} else if !bytes.Equal(agreed, key) {
				return nil, keyBound{}, false, true
			}
		}
		for _, term := range ec.ranges {
			key, inc, isNull, ok := termProbeKey(ec.colType, ec.host, term.op, term.src, params, outer, ec.coll, left)
			if isNull {
				return nil, keyBound{}, false, true
			}
			if !ok {
				continue
			}
			cmp := bytes.Compare(agreed, key)
			lower := term.op == opGt || term.op == opGe
			if (lower && !inc && cmp <= 0) || (lower && inc && cmp < 0) ||
				(!lower && !inc && cmp >= 0) || (!lower && inc && cmp > 0) {
				return nil, keyBound{}, false, true
			}
		}
		p = append(p, agreed...)
	}
	if scratch != nil {
		scratch.prefix = p
	}
	return p, keyBound{}, false, false
}

// buildKeyBound turns a PK tuple plan into a concrete storage-key range. Equality members append
// bare component encodings to P. A complete tuple is [P,P], a proper prefix is
// [P,prefixSuccessor(P)), and a next-member range tightens that prefix interval.
// outer carries the enclosing rows (innermost last) so a correlated reOuterColumn source resolves to
// the current outer row's value; it is nil for a top-level statement.
func (db *engine) buildKeyBound(bp *pkBoundPlan, params []Value, outer []storedRow, left storedRow) (keyBound, bool) {
	p, widened, didWiden, empty := db.buildPKEqualityPrefix(bp, params, outer, left, nil)
	if empty {
		return keyBound{}, true
	}
	if didWiden {
		return widened, false
	}
	if len(bp.eqCols) == bp.memberCount {
		return pointBound(p), false
	}
	b := keyBound{lo: append([]byte(nil), p...), loInc: true, hi: prefixSuccessor(p), hiInc: false}
	if len(p) == 0 {
		b.lo = nil
	}
	for _, t := range bp.rangeTerms {
		key, inc, isNull, ok := termProbeKey(bp.rangeType, bp.rangeHost, t.op, t.src, params, outer, bp.rangeColl, left)
		if isNull {
			return keyBound{}, true
		}
		if !ok {
			continue
		}
		endpoint := append(append([]byte(nil), p...), key...)
		lower := t.op == opGt || t.op == opGe
		switch {
		case lower && !inc:
			next := prefixSuccessor(endpoint)
			if next == nil {
				return keyBound{}, true
			}
			b = intersectLo(b, next, true)
		case lower:
			b = intersectLo(b, endpoint, true)
		case !inc:
			b = intersectHi(b, endpoint, false)
		default:
			if next := prefixSuccessor(endpoint); next != nil {
				b = intersectHi(b, next, false)
			}
		}
	}
	if boundEmpty(b) {
		return keyBound{}, true
	}
	return b, false
}

// buildCompletePKPoint resolves a full-PK equality plan to one storage key. It shares the equality
// encoder with the general range path and returns the key directly.
func (db *engine) buildCompletePKPoint(bp *pkBoundPlan, params []Value, outer []storedRow, left storedRow) (key []byte, point, empty bool) {
	if len(bp.eqCols) != bp.memberCount || len(bp.rangeTerms) != 0 {
		return nil, false, false
	}
	key, _, widened, empty := db.buildPKEqualityPrefix(bp, params, outer, left, nil)
	if empty {
		return nil, true, true
	}
	if !widened {
		return key, true, false
	}
	return nil, false, false
}

// encodeBoundKey encodes a const-source's value into the PK's storage key (the same codec INSERT
// uses — EncodeInt for integer/timestamp widths, a host value's class key (uuid's raw 16 bytes), the 1-byte bool-byte
// for boolean). isNull ⇒ the value is NULL; ok=false (not null) ⇒ an integer value outside the PK
// type's range (no key can equal it), so the caller drops this bound. reParam/reOuterColumn resolve
// to a runtime Value first (the param table / the enclosing outer row) and then encode through the
// shared path.
func encodeBoundKey(pkType scalarType, src *rExpr, params []Value, outer []storedRow, coll *compiledCollation, left storedRow, word []byte) (key []byte, isNull bool, ok bool) {
	switch src.kind {
	case reArith: // pkOffsetTerm
		arg := params[src.lhs.index]
		if arg.kind != ValInt {
			return nil, arg.kind == ValNull, false
		}
		n, err := checkedInteger(src.op, arg.num, src.rhs.cInt, pkType)
		if err != nil {
			return nil, false, false
		}
		return encodeInt(pkType, n), false, true
	case reConstNull:
		return nil, true, false
	case reConstInt:
		if !pkType.InRange(src.cInt) {
			return nil, false, false
		}
		return encodeInt(pkType, src.cInt), false, true
	case reConstBool:
		return encodeBool(src.cBool), false, true
	case reConstTimestamp, reConstTimestamptz, reConstDate, reConstTime:
		return encodeInt(pkType, src.cInt), false, true
	case reConstText:
		return encodeTextBound(src.cText, coll)
	case reConstBpchar:
		// A bpchar key holds the stripped value (encoding.md §2.18).
		return encodeTextBound(bpcharTrim(src.cText), coll)
	case reConstHost:
		// A host value keys as the built-in value of its class (host-types.md §8).
		k, err := encodeKeyValue(scalarNone, src.literal, coll)
		return k, false, err == nil
	case reConstDecimal:
		return src.literal.decimal().encodeKey(), false, true
	case reConstFloat32:
		return encodeValueKey(pkType, Float32Value(float32(src.cFloat)), coll)
	case reConstFloat64:
		return encodeValueKey(pkType, Float64Value(src.cFloat), coll)
	case reConstInterval:
		return src.literal.interval().encodeKey(), false, true
	case reParam:
		return encodeValueKey(pkType, params[src.index], coll)
	case reOuterColumn:
		// A correlated reference: column index of the enclosing row level hops out — the same
		// indexing the evaluator uses for reOuterColumn (innermost outer row is last).
		return encodeValueKey(pkType, outer[len(outer)-src.level][src.index], coll)
	case reColumn:
		// Index-nested-loop: the GLOBAL column index of an earlier join relation, read from the
		// current combined left-hand row (cost.md §3 "JOIN"). The join loop always passes a `left`
		// wide enough (the running row spans columns [0, rel.offset), and a sibling index is <
		// rel.offset); a stray out-of-range index widens to a full scan rather than panic.
		if src.index >= len(left) {
			return nil, false, false
		}
		return encodeValueKeyInto(pkType, left[src.index], coll, word)
	}
	return nil, false, false
}

// encodeProbeKey is encodeBoundKey for an equality source of a key column whose host key use is hu
// (nil for every other column, which takes encodeBoundKey unchanged): isNull also reports a value
// the use's class cannot hold, which equals no key (layout-classes.md §13.7 7i item 6).
func encodeProbeKey(pkType scalarType, hu *hostKeyUse, src *rExpr, params []Value, outer []storedRow, coll *compiledCollation, left storedRow, word []byte) (key []byte, isNull bool, ok bool) {
	if hu == nil {
		return encodeBoundKey(pkType, src, params, outer, coll, left, word)
	}
	key, _, isNull, ok = termProbeKey(pkType, hu, opEq, src, params, outer, coll, left)
	return key, isNull, ok
}

// integerRangeBeyond resolves a range term whose source encodeBoundKey could not key (indexes.md §5.1):
// an integer outside the key type's range admits no key (isNull) or every one, and the latter reads as
// the type's own extreme, inclusive. Any other source drops the half-bound (ok=false).
func integerRangeBeyond(pkType scalarType, op binaryOp, inc bool, src *rExpr, params []Value, outer []storedRow, left storedRow) ([]byte, bool, bool, bool) {
	var v Value
	switch src.kind {
	case reConstInt:
		v = IntValue(src.cInt)
	case reParam:
		v = params[src.index]
	case reOuterColumn:
		v = outer[len(outer)-src.level][src.index]
	case reColumn:
		if src.index < len(left) {
			v = left[src.index]
		}
	}
	if v.kind != ValInt || pkType.InRange(v.num) {
		return nil, inc, false, false
	}
	lower := op == opGt || op == opGe
	if lower == (v.num > 0) {
		return nil, inc, true, false
	}
	extreme := pkType.Max()
	if lower {
		extreme = pkType.Min()
	}
	return encodeInt(pkType, extreme), true, false, true
}

// termProbeKey encodes a bound term `key op src` as encodeBoundKey does, with the term's inclusivity
// in the key space (op's own: inclusive for =, >= and <=). For a column whose host key use is hu it
// keys src's value by hu.probe, which may move the bound (another inclusivity), report it empty
// (isNull: no row satisfies the term) or drop it (ok=false), as layout-classes.md §13.7 7i item 6
// says.
func termProbeKey(pkType scalarType, hu *hostKeyUse, op binaryOp, src *rExpr, params []Value, outer []storedRow, coll *compiledCollation, left storedRow) (key []byte, inc, isNull, ok bool) {
	inc = op == opEq || op == opGe || op == opLe
	if hu == nil {
		key, isNull, ok = encodeBoundKey(pkType, src, params, outer, coll, left, nil)
		if !ok && !isNull && op != opEq && pkType.IsInteger() {
			return integerRangeBeyond(pkType, op, inc, src, params, outer, left)
		}
		return key, inc, isNull, ok
	}
	var v Value
	switch src.kind {
	case reConstNull:
		return nil, inc, true, false
	case reConstHost:
		v = src.literal
	case reParam:
		v = params[src.index]
	case reOuterColumn:
		v = outer[len(outer)-src.level][src.index]
	case reColumn:
		if src.index >= len(left) {
			return nil, inc, false, false
		}
		v = left[src.index]
	default:
		return nil, inc, false, false
	}
	v, err := residentValue(v)
	if err != nil || v.kind != ValHost {
		// NULL is 3VL-never-true; any other kind keys nothing here (a sound, wider scan).
		return nil, inc, v.kind == ValNull, false
	}
	key, inc, empty, drop := hu.probe(v, op)
	switch {
	case empty:
		return nil, inc, true, false
	case drop:
		return nil, inc, false, false
	}
	return key, inc, false, true
}

// encodeTextBound encodes a text probe into a key bound: the raw text-terminated-escape bytes for a
// C key (coll == nil, the fast path, encoding.md §2.4), or the collation's UCA sort key
// (text-collated-sortkey, §2.12) for a Full-collated key. A sort-key build that fails on an unmapped
// code point (the 0A000 the write/compare path raises, collation.md §6) yields ok=false here: the
// probe matches no stored (always-mapped) key, so the term contributes no bound and the scan widens
// to a full scan + residual filter — which reproduces the exact non-pushdown answer (empty for =,
// since equality is byte-identity §7; the 0A000 for an ordering compare iff any row is scanned).
// Identical across cores (mirrors Rust encode_text_bound / TS encodeTextBound).
func encodeTextBound(s string, coll *compiledCollation) (key []byte, isNull bool, ok bool) {
	if coll == nil {
		return encodeTerminated([]byte(s)), false, true
	}
	k, err := sortKey(coll, s)
	if err != nil {
		return nil, false, false
	}
	return k, false, true
}

// encodeValueKey encodes a runtime Value (a bound param or a resolved outer column) into the PK's
// storage key. isNull ⇒ the value is NULL (a 3VL-empty range); ok=false (not null) ⇒ an integer
// outside the PK width, which equals no key and which termProbeKey resolves for a range, or another
// value with no key, whose half-bound the caller drops (a wider, still sound, scan). coll
// selects a text value's key form (collated sort key vs raw bytes — encodeTextBound).
func encodeValueKey(pkType scalarType, v Value, coll *compiledCollation) (key []byte, isNull bool, ok bool) {
	return encodeValueKeyInto(pkType, v, coll, nil)
}

func encodeValueKeyInto(pkType scalarType, v Value, coll *compiledCollation, word []byte) (key []byte, isNull bool, ok bool) {
	if v.IsNull() {
		return nil, true, false
	}
	if v.kind == ValHost {
		// A host value keys as the built-in value of its class (host-types.md §8).
		k, err := encodeKeyValue(scalarNone, v, coll)
		return k, false, err == nil
	}
	// A promoted source (an integer sibling/outer column against a decimal key, or a decimal one
	// against an integer key — the comparison widened int → decimal) or a float of the other width (a
	// per-pair float comparison, f32 = f64) is first converted to the key's type, as an `= ANY`
	// element is (pointValue, cost.md §3): an integer is the equal decimal; a decimal is that integer
	// when it is integral and in range; an f32 the equal f64; an f64 that f32 when exactly one, else
	// it equals no key (ok=false: an empty equality, a dropped range half-bound).
	if (pkType.IsDecimal() && v.kind == ValInt) || (pkType.IsInteger() && v.kind == ValDecimal) ||
		(pkType.IsFloat() && (v.kind == ValFloat32 || v.kind == ValFloat64)) {
		pv, ok := pointValue(pkType, v)
		if !ok {
			return nil, false, false
		}
		v = pv
	}
	switch {
	case pkType.IsBool():
		return encodeBool(v.boolVal()), false, true
	case pkType.IsText():
		return encodeTextBound(v.str(), coll)
	case pkType.IsBpchar():
		// A bpchar key holds the stripped value (encoding.md §2.18).
		return encodeTextBound(v.stringView(), coll)
	case pkType.isVarbytesCarrier():
		return encodeTerminated([]byte(v.str())), false, true
	case pkType.IsDecimal():
		if v.kind != ValDecimal {
			return nil, false, false // mismatched param kind: drop this half-bound (sound widening)
		}
		return v.decimal().encodeKey(), false, true
	case pkType.IsInterval():
		if v.kind != ValInterval {
			return nil, false, false // mismatched param kind: drop this half-bound (sound widening)
		}
		return v.interval().encodeKey(), false, true
	case pkType.IsFloat():
		if pkType == scalarFloat32 && v.kind == ValFloat32 {
			return encodeFloat32Key(math.Float32bits(v.f32())), false, true
		}
		if pkType == scalarFloat64 && v.kind == ValFloat64 {
			return encodeFloat64Key(math.Float64bits(v.f64())), false, true
		}
		return nil, false, false
	case pkType.IsInteger():
		if !pkType.InRange(v.num) {
			return nil, false, false
		}
	}
	// Integer and temporal keys use the same fixed-width encoding.
	if width := pkType.WidthBytes(); word != nil && width <= len(word) {
		return putIntKey(word[:width], v.num), false, true
	}
	return encodeInt(pkType, v.num), false, true
}

// intersectLo tightens b's lower bound to the more restrictive of (current, key); at an equal key an
// exclusive bound (inc=false) wins.
func intersectLo(b keyBound, key []byte, inc bool) keyBound {
	if b.lo == nil {
		b.lo, b.loInc = key, inc
		return b
	}
	if c := bytes.Compare(key, b.lo); c > 0 || (c == 0 && !inc) {
		b.lo, b.loInc = key, inc
	}
	return b
}

// intersectHi tightens b's upper bound to the more restrictive of (current, key); at an equal key an
// exclusive bound wins.
func intersectHi(b keyBound, key []byte, inc bool) keyBound {
	if b.hi == nil {
		b.hi, b.hiInc = key, inc
		return b
	}
	if c := bytes.Compare(key, b.hi); c < 0 || (c == 0 && !inc) {
		b.hi, b.hiInc = key, inc
	}
	return b
}

// boundEmpty reports whether the bound admits no key: lo above hi, or lo == hi with a non-inclusive
// endpoint.
func boundEmpty(b keyBound) bool {
	if b.lo == nil || b.hi == nil {
		return false
	}
	switch bytes.Compare(b.lo, b.hi) {
	case 1:
		return true
	case 0:
		return !(b.loInc && b.hiInc)
	}
	return false
}

// execSelectPlan executes a resolved SELECT against an outer-row environment (outer = the
// enclosing rows, innermost last; nil at top level) and the bound parameters. The execute half
// of the old runSelect: materialize, nested-loop join, WHERE, then aggregate / DISTINCT / window
// + project. The per-row evaluator gets an evalEnv carrying the engine + outer rows, so a
// correlated subquery in any clause re-executes against them (grammar.md §26).
// execStreamingScan executes the bounded streaming scan path (spec/design/cost.md §3): full or
// contiguous-PK scans, canonical PK/index interval sets, and compatible ordered-index scans stop at
// the LIMIT/OFFSET window. GIN/GiST complete their candidate gather, then stop table point-lookups at
// that window. Only started interval blocks are charged; an opclass gather is charged in full.
// streamingScanEligible reports whether plan is the single-table, no-blocking-operator STREAMING SCAN
// shape (spec/design/cost.md §3, streaming.md §4) — a single relation, no join/aggregate/window, an
// output order the chosen bound already yields, and a real table store (not an SRF / CTE / derived
// source). Without ORDER BY, LIMIT observes the chosen access path's existing deterministic order;
// with neither, the scan streams when a projection computes a value.
// With ORDER BY, PK/PK-interval bounds must preserve PK order, or an ordered-index bound/set must
// walk the exact index that satisfies the order.
func streamingScanEligible(plan *selectPlan) bool {
	if len(plan.rels) != 1 || len(plan.joins) != 0 || plan.isAgg || plan.hasWindow ||
		plan.rels[0].srf != nil || plan.rels[0].cte != nil || plan.rels[0].derived != nil {
		return false
	}
	sb := plan.phys.relBounds[0]
	if len(plan.order) == 0 {
		if plan.limit != nil {
			return !plan.distinct
		}
		// Without a LIMIT, the scan streams when a projection computes a value: the rows it reads are
		// needed only one at a time (streaming.md §4, memory.md §5.4). A projection of bare columns
		// keeps its columnar or eager lane, whose buffer is the output itself, and a scan that calls a
		// host function keeps the buffered projection, which feeds a batched kernel in larger chunks
		// than a streaming read-ahead window (extensibility.md §4.2.1).
		return !plan.distinct && plan.distinctOn == 0 && !projectsOnlyColumns(plan) && !callsHostFunction(plan)
	}
	if plan.phys.pkOrdered {
		return sb == nil || sb.pk != nil || sb.pkSet != nil || sb.gin != nil || sb.gist != nil
	}
	return plan.phys.indexOrder != nil && indexOrderCompatibleBound(plan.phys.indexOrder, sb) && sb != nil
}

// projectsOnlyColumns reports whether every projection is a bare column reference (none computes a
// value). An empty projection list counts as bare.
func projectsOnlyColumns(plan *selectPlan) bool {
	for _, p := range plan.projections {
		if p.kind != reColumn {
			return false
		}
	}
	return true
}

// callsHostFunction reports whether the plan's projections or WHERE call a host function, by the
// walk index dependencies use (walkIndexExprHostFuncs).
func callsHostFunction(plan *selectPlan) bool {
	found := func(n *rExpr, _ int) error {
		if n.kreg != nil {
			return nil // an engine kernel's call runs as the built-in does: no batched kernel to feed
		}
		return errHostCallFound
	}
	if plan.filter != nil && (walkIndexExprHostFuncs(plan.filter, found) != nil || rexprCallsHostDef(plan.filter)) {
		return true
	}
	for _, p := range plan.projections {
		if walkIndexExprHostFuncs(p, found) != nil || rexprCallsHostDef(p) {
			return true
		}
	}
	return false
}

// rexprCallsHostDef reports whether a resolved expression calls a database's function definition
// bound to a host kernel (not an engine kernel's built-in node).
func rexprCallsHostDef(node *rExpr) bool {
	if node == nil {
		return false
	}
	if node.kind == reHostFunc && node.hostFn != nil && node.hostFn.def != nil {
		return true
	}
	for c := range node.children {
		if rexprCallsHostDef(c) {
			return true
		}
	}
	return false
}

// errHostCallFound stops callsHostFunction's walk at its first host call.
var errHostCallFound = errors.New("host function call")

// pullStreamingScanEligible is the narrower gate for the Query API's direct storeScan cursor. The
// generalized bound streams still execute lazily through bufferedScanCursor on first pull, but that
// older cursor understands only a full/contiguous-PK scan.
func pullStreamingScanEligible(plan *selectPlan) bool {
	if !streamingScanEligible(plan) {
		return false
	}
	sb := plan.phys.relBounds[0]
	return sb == nil || sb.pk != nil
}

// windowTopNEligible reports whether a plain (non-grouped) window query can serve its LIMIT with a
// TOP-N over the primary-key scan — reading only the first OFFSET+LIMIT rows instead of the whole
// table (spec/design/window.md §5.2 "windowed top-N", cost.md §3). It is the window analog of the
// streaming-scan LIMIT short-circuit above, sound only when every window value at scan position k
// depends solely on rows at positions <= k (a "backward" window over the scan order): then the first
// OFFSET+LIMIT scan rows determine the first OFFSET+LIMIT output rows exactly.
//
// The gate (all must hold): a single base-table full/PK-bounded scan (no join/SRF/CTE/derived, no
// index/GIN/GiST bound — those read the full admitted set), a plain window (`hasWindow && !isAgg`),
// not DISTINCT, a LIMIT present, and an outer ORDER BY the PK scan already satisfies (`pkOrdered`, so
// the scan order IS the output order and no post-window sort reorders rows). No compound
// (materialized) window key (windowKeys) and no general-expression ORDER BY (orderExprs) — those
// append synthetic columns; a bare PK-column window is the shape that streams. Finally EVERY window
// spec must be prefix-safe (windowSpecPrefixSafe). Rows are byte-identical to the eager path; only
// the accrued cost drops (fewer rows scanned/folded), the deliberate cost change (like the streaming
// LIMIT short-circuit — cross-core identical because every core caps at the same OFFSET+LIMIT).
func (db *engine) windowTopNEligible(plan *selectPlan) bool {
	if !plan.hasWindow || plan.isAgg || plan.distinct || plan.limit == nil || !plan.phys.pkOrdered {
		return false
	}
	if len(plan.rels) != 1 || len(plan.joins) != 0 {
		return false
	}
	rel := plan.rels[0]
	if rel.srf != nil || rel.cte != nil || rel.derived != nil {
		return false
	}
	if plan.phys.relBounds[0].needsEagerScan() {
		return false
	}
	if len(plan.windowKeys) != 0 || len(plan.orderExprs) != 0 {
		return false
	}
	table, ok := db.lkpTableScoped(rel.db, rel.tableName)
	if !ok {
		return false
	}
	for i := range plan.windowSpecs {
		if !db.windowSpecPrefixSafe(&plan.windowSpecs[i], plan, table, rel.offset) {
			return false
		}
	}
	return true
}

// windowSpecPrefixSafe reports whether one window function's value at scan position k depends solely
// on rows at positions <= k, so truncating the input to the first OFFSET+LIMIT rows is exact
// (spec/design/window.md §5.2). It requires: no PARTITION BY (the whole scan is one partition, so
// scan order = partition order); a window ORDER BY the PRIMARY KEY satisfies in the SAME direction as
// the outer pkOrdered scan (so the window's "preceding" is the scan's preceding — the sort is a
// no-op); and a backward plan/frame.
//
//   - row_number / rank / dense_rank → backward (position or earlier-peer count); never depend on
//     later rows or the total partition size.
//   - lag → backward when its offset is absent or a non-negative (or NULL) constant; an offset read
//     from the row, or a negative one, may look forward.
//   - an aggregate / first_value / last_value / nth_value window → backward iff its FRAME does not
//     look forward (frameBackwardSafe): the frame END must be UNBOUNDED PRECEDING / PRECEDING /
//     CURRENT ROW, and a RANGE/GROUPS CURRENT-ROW end (which spans the current PEER GROUP) is safe
//     only when the ordering key is unique (the full PK) so a peer group is a single row.
//   - percent_rank / cume_dist / ntile depend on the total partition size N; lead looks FORWARD —
//     all rejected.
func (db *engine) windowSpecPrefixSafe(spec *windowSpec, plan *selectPlan, table *catTable, offset int) bool {
	if len(spec.partition) != 0 || len(spec.order) == 0 {
		return false
	}
	ok, rev := db.orderSatisfiedByPK(table, offset, spec.order)
	if !ok || rev != plan.phys.pkReverse {
		return false
	}
	unique := len(spec.order) >= len(table.PKIndices()) // order covers the full (unique) PK ⇒ singleton peer groups
	switch spec.plan {
	case planRowNumber, planRank, planDenseRank:
		return true
	case planLag:
		if len(spec.args) < 2 {
			return true
		}
		off := spec.args[1]
		return off.kind == reConstNull || off.kind == reConstInt && off.cInt >= 0
	case planAgg, planFirstValue, planLastValue, planNthValue:
		return frameBackwardSafe(spec.frame, unique)
	default:
		return false // planPercentRank, planCumeDist, planNtile (need N), planLead (looks forward)
	}
}

// frameBackwardSafe reports whether a frame folds only rows at or before the current row in the scan
// order (spec/design/window.md §5.2/§6). The frame END must not look forward; a RANGE/GROUPS
// CURRENT-ROW end spans the current peer group, which pulls in later rows unless the ordering key is
// unique. A ROWS frame uses physical position, so it never expands to peers. The default frame (nil,
// with a window ORDER BY) is RANGE UNBOUNDED PRECEDING TO CURRENT ROW — safe only when the key is
// unique.
func frameBackwardSafe(frame *resolvedFrame, unique bool) bool {
	if frame == nil {
		return unique
	}
	switch frame.end.kind {
	case boundUnboundedPreceding, boundPreceding:
		return true // strictly before the current peer group
	case boundCurrentRow:
		return frame.mode == frameRows || unique // ROWS = the physical row; RANGE/GROUPS = the peer group
	default:
		return false // boundFollowing / boundUnboundedFollowing look forward
	}
}

// orderSatisfiedByPK reports whether a single base relation's ORDER BY is satisfied by its
// PRIMARY-KEY scan order (spec/design/cost.md §3), and in which DIRECTION: it returns
// (satisfied, reverse) where reverse=true means the order is all-DESC over the full PK, served by a
// REVERSE scan, and reverse=false means all-ASC (forward). The direction comes from the first ORDER
// BY key; every PK-prefix key must share it (no mixed ASC/DESC). Two asymmetric coverage rules,
// both grounded in the eager sort being a STABLE sort that breaks ties in input = PK-ascending
// order: forward (ASC) allows a strict PREFIX of the PK (the remaining columns tie-break ascending,
// exactly the input order the stable sort preserves); reverse (DESC) requires the FULL PK
// (len(order) >= len(pk)) because a strict DESC prefix of a composite PK would have the eager sort
// break ties in PK-ascending input order, which a reverse scan inverts — so reverse is restricted
// to the unique full key, where no ties remain.
func (db *engine) orderSatisfiedByPK(table *catTable, offset int, order []orderSlot) (bool, bool) {
	pk := table.PKIndices()
	if len(pk) == 0 {
		return false, false // no PK (synthetic rowid order is not a user-visible column)
	}
	reverse := order[0].descending // direction comes from the first ORDER BY key
	if reverse && len(order) < len(pk) {
		return false, false // a reverse scan needs the full (unique) PK so no ties remain
	}
	m := len(order)
	if len(pk) < m {
		m = len(pk)
	}
	for i := 0; i < m; i++ {
		o := order[i]
		if o.descending != reverse {
			return false, false // every PK-prefix key must share the scan direction (no mixed ASC/DESC)
		}
		if o.idx != offset+pk[i] {
			return false, false // must be the i-th PK column, in key order
		}
		// The ORDER BY key must sort by the SAME order the stored PK key realizes. A raw-byte
		// (C/non-text) key matches a key with no collation; a Full-collated key matches the SAME
		// collation; a Skewed/unresolvable collation never matches (its stored keys are at the
		// file's pinned version, so the scan order would be wrong for the loaded one — §12).
		coll, push := db.keyCollationCtx(table.Columns[pk[i]])
		if !push {
			return false, false // Skewed / unresolvable
		}
		if coll == nil {
			if o.collation != nil {
				return false, false // raw-byte key, but the ORDER BY key carries a collation
			}
		} else {
			if o.collation == nil || o.collation.Name != coll.Name {
				return false, false
			}
		}
	}
	return true, reverse
}

// pkStorageWidth returns the fixed byte width of a table's stored primary key (encodePKKey = the
// bare per-column order-preserving keys concatenated, no NULL tags — a PK is NOT NULL) and true, or
// (0, false) when ANY PK column is variable-width (text/decimal/bytea/interval) or non-scalar
// (range/composite), or the table has no PK. Used by the secondary-index-order scan to peel the PK
// suffix off the END of each index entry key (the "key-suffix skip", cost.md §3) — sound only when
// that suffix is a known fixed length.
func pkStorageWidth(table *catTable) (int, bool) {
	pk := table.PKIndices()
	if len(pk) == 0 {
		return 0, false // a no-PK table keys on a synthetic rowid — not handled this slice
	}
	w := 0
	for _, ci := range pk {
		pw := table.Columns[ci].Type.peelWidth()
		if pw == 0 {
			return 0, false // a non-scalar / variable-width PK suffix is not a fixed peel
		}
		w += pw
	}
	return w, true
}

// indexOrderPlan is the secondary-index-order plan: walk a B-tree index in key order to satisfy an
// ORDER BY without a sort, point-looking-up each row by its primary key (cost.md §3).
type indexOrderPlan struct {
	nameKey string // the index store's key — the exact index name
	pkWidth int    // only for order-only scans. A bounded walk locates the PK using the bound.
	// reverse is a BACKWARD walk (indexes.md §11.1): the ORDER BY reverses every key element's
	// declared order, so the walk visits the index's tie groups (entries with equal key bytes) from
	// the high end, each group in ascending storage-key order — the eager stable sort's PK-ascending
	// tie-break.
	reverse bool
}

// orderSatisfiedByIndexes reports whether a single base relation's ORDER BY is satisfied by walking
// one of its B-tree SECONDARY indexes (cost.md §3 "secondary-index order"), and which index, in which
// direction. The index store holds its entries in (indexed columns, storage key) order, so a forward
// walk delivers rows in each key element's declared order, ties broken by the storage key (= the PK
// columns ascending) — exactly the eager stable sort's tie-break.
//
// Returns every index whose key elements (column keys only) are the leading ORDER BY keys, in key
// order, sorting by the column's stored key collation (Skewed/unresolvable → refuse, the §12
// read-safety rule), when the table's PK is fixed-width (pkStorageWidth), where:
//   - forward: every element key matches the element's declared direction and effective NULL
//     placement (indexes.md §11);
//   - reverse (indexes.md §11.1): every element key is the element's order inverted (direction and
//     NULL placement both flipped). The walk is backward over tie groups, forward within each, so
//     ties still break PK-ascending.
//
// Either direction admits trailing ORDER BY keys past the index elements only as a leading prefix of
// the PK columns, each ASC, by the stored key collation: the walk breaks every index tie by the
// storage key ascending, so those keys sort exactly as the walk already does. Any other trailing key,
// or fewer keys than elements (a strict prefix of a multi-column index ties by the remaining
// elements, not the PK), refuses.
func (db *engine) orderSatisfiedByIndexes(table *catTable, offset int, order []orderSlot, filter *rExpr, rel *scopeRel) []indexOrderPlan {
	pkWidth, ok := pkStorageWidth(table)
	if !ok {
		return nil
	}
	// collationMatches reports whether the ORDER BY key o sorts by the stored key form of column ci
	// (§12 read safety).
	collationMatches := func(ci int, o orderSlot) bool {
		coll, push := db.keyCollationCtx(table.Columns[ci])
		if !push {
			return false // Skewed / unresolvable — never walked for order (§12)
		}
		if coll == nil {
			return o.collation == nil
		}
		return o.collation != nil && o.collation.Name == coll.Name
	}
	pk := table.PKIndices()
	var matches []indexOrderPlan
	for _, idx := range table.Indexes {
		if idx.Kind != indexBtree {
			continue // only an ordered B-tree realizes the column order (GIN/GiST do not)
		}
		// A PARTIAL index holds only its qualifying rows (indexes.md §9), so walking it for order
		// is sound only when the WHERE implies its predicate (§9.1). The caller is a single-relation
		// scan, so no row is NULL-extended.
		if idx.Predicate != nil {
			if filter == nil || !db.partialIndexImplied(filter, table, offset, idx) {
				continue
			}
		}
		// ORDER-BY skip-sort is column-only this slice (matching ORDER BY against an expression
		// index key is a follow-on — indexes.md §5).
		cols := idx.columnOrdinals()
		if cols == nil {
			continue
		}
		// A fixed equality prefix cannot break ties or change direction.
		skip := 0
		if rel != nil && filter != nil && len(order) > 0 && len(cols) > 1 && order[0].idx != offset+cols[0] {
			if b := db.buildIndexAccessPredicate(filter, *rel, idx, nil); b != nil {
				for skip < len(b.eqCols) && skip+1 < len(cols) && cols[skip]+offset != order[0].idx && table.Columns[cols[skip]].Type.IsInteger() {
					skip++
				}
			}
		}
		cols = cols[skip:]
		if len(order) < len(cols) || len(order)-len(cols) > len(pk) {
			continue // every element, then at most the PK columns (see the doc — tie-break)
		}
		// The direction comes from the first element: forward iff its key matches the declared
		// order, reverse iff it matches the inverted order.
		first := idx.keyOrder(skip)
		var reverse bool
		switch {
		case order[0].descending == first.Desc && order[0].nullsFirst == first.NullsFirst:
			reverse = false
		case order[0].descending != first.Desc && order[0].nullsFirst != first.NullsFirst:
			reverse = true
		default:
			continue
		}
		matchesOrder := true
		for i, ci := range cols {
			o := order[i]
			declared := idx.keyOrder(i + skip)
			// A forward walk realizes each element's declared order, a backward walk its inverse
			// (indexes.md §11/§11.1): direction and effective NULL placement must both match.
			if o.descending != (declared.Desc != reverse) || o.nullsFirst != (declared.NullsFirst != reverse) ||
				o.idx != offset+ci || !collationMatches(ci, o) {
				matchesOrder = false
				break
			}
		}
		// Trailing keys: a leading PK prefix, ascending — the walk's tie-break (PK columns are NOT
		// NULL, so the NULL placement is a no-op).
		if matchesOrder {
			for j, o := range order[len(cols):] {
				if o.descending || o.idx != offset+pk[j] || !collationMatches(pk[j], o) {
					matchesOrder = false
					break
				}
			}
		}
		if matchesOrder {
			matches = append(matches, indexOrderPlan{nameKey: idx.Name, pkWidth: pkWidth, reverse: reverse})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return bytes.Compare([]byte(matches[i].nameKey), []byte(matches[j].nameKey)) < 0
	})
	return matches
}

func (db *engine) orderSatisfiedByIndex(table *catTable, offset int, order []orderSlot, filter *rExpr) *indexOrderPlan {
	matches := db.orderSatisfiedByIndexes(table, offset, order, filter, nil)
	if len(matches) == 0 {
		return nil
	}
	return &matches[0]
}

// ginGatherer accumulates the posting reads of one GIN gather and their units: page_read nodes and
// gin_entry entries (gin.md §6 Cost).
type ginGatherer struct {
	meter   *costMeter
	istore  *tableStore
	pages   int
	entries int
}

// Account for posting work even if a large gather produces no rows.
// A successful gather settles the debit once in ginGather.
func (g *ginGatherer) addEntries(n int) error {
	g.entries += n
	units := costs.GinEntry * int64(g.entries)
	if g.meter.pendingTrips(units) {
		g.meter.Charge(units)
		return g.meter.Guard()
	}
	return nil
}

// ginPostingBound is the posting range of term: every entry term ‖ storage_key (gin.md §4).
func ginPostingBound(term []byte) keyBound {
	return keyBound{lo: term, loInc: true, hi: prefixSuccessor(term), hiInc: false}
}

// eval is the candidates of a query tree (gin.md §2.2/§6), ascending. A term is its whole posting
// list. An Or unions its leaves' lists (in byte order), then its children's candidates (in order). An
// And intersects its leaves by the skip-scan (§6.2) — or, with no leaf, starts from its first child —
// then intersects each following child's candidates in order, stopping once none survives. Mode ALL
// is an And of terms and mode ANY an Or, so `= ANY` and `?` (one term) read that lone list, array `=`
// gathers the same superset as `@>` (the residual makes it exact), and the jsonb_ops gathers are
// supersets the residual rechecks.
func (g *ginGatherer) eval(t *ginTree) ([][]byte, error) {
	switch t.kind {
	case ginTreeTerm:
		return g.postingList(t.term)
	case ginTreeOr:
		postings := make([][][]byte, 0, len(t.leaves)+len(t.rest))
		for _, term := range t.leaves {
			keys, e := g.postingList(term)
			if e != nil {
				return nil, e
			}
			postings = append(postings, keys)
		}
		for _, child := range t.rest {
			keys, e := g.eval(child)
			if e != nil {
				return nil, e
			}
			postings = append(postings, keys)
		}
		return unionPostings(postings), nil
	}
	rest := t.rest
	var cand [][]byte
	var err error
	if len(t.leaves) > 0 {
		cand, err = g.intersect(t.leaves)
	} else if len(rest) > 0 {
		cand, err = g.eval(rest[0])
		rest = rest[1:]
	}
	if err != nil {
		return nil, err
	}
	for _, child := range rest {
		if len(cand) == 0 {
			break
		}
		found, e := g.eval(child)
		if e != nil {
			return nil, e
		}
		in := make(map[string]bool, len(found))
		for _, k := range found {
			in[string(k)] = true
		}
		kept := cand[:0:0]
		for _, k := range cand {
			if in[string(k)] {
				kept = append(kept, k)
			}
		}
		cand = kept
	}
	return cand, nil
}

// postingList reads term's whole posting list (a prefix range scan), charging its overlap nodes and
// entries, and returns the storage keys (the suffix after the term) in ascending order.
func (g *ginGatherer) postingList(term []byte) ([][]byte, error) {
	bound := ginPostingBound(term)
	g.pages += g.istore.OverlapNodeCount(bound)
	var decoder ginRunDecoder
	var keys [][]byte
	err := g.istore.ScanRange(bound, func(run []byte, _ storedRow) (bool, error) {
		var err error
		keys, err = g.appendRun(&decoder, keys, len(term), run)
		return err == nil, err
	})
	return keys, err
}

// Check the pending debit at run boundaries, including on the peeked driver.
func (g *ginGatherer) appendRun(decoder *ginRunDecoder, keys [][]byte, prefix int, run []byte) ([][]byte, error) {
	before := len(keys)
	keys, err := decoder.appendRun(keys, prefix, run)
	if err != nil {
		return nil, err
	}
	return keys, g.addEntries(len(keys) - before)
}

// intersect is the ALL-mode skip-scan intersection (gin.md §6.2). The terms are ordered by their
// posting range's skeleton overlap count; a term whose range lies in one leaf is peeked — its run
// records read, charging the path — and ordered by its run count and bytes, ties by term bytes. The
// first two terms also get this comparison if both just span two leaves. The first list is read
// whole, and each following term is probed at the surviving candidates in leaf
// groups — runs of consecutive candidates whose probe keys fall in one leaf — each reading the runs
// from its first probe key through the run past its last, charging the nodes that range overlaps and
// one gin_entry per step of the cheaper leaf-local match. Stops once no candidate survives.
func (g *ginGatherer) intersect(terms [][]byte) ([][]byte, error) {
	if len(terms) == 0 {
		return nil, nil
	}
	if len(terms) == 1 {
		return g.postingList(terms[0])
	}
	height := g.istore.Height()
	type spanned struct {
		span, runs, bytes int
		term              []byte
		peeked            []entry
		wasPeeked         bool
	}
	peek := func(o *spanned) error {
		es, p, _, err := g.istore.RangeScanWithUnits(ginPostingBound(o.term), nil)
		if err != nil {
			return err
		}
		g.pages += p
		o.runs, o.peeked, o.wasPeeked = len(es), es, true
		o.bytes = 0
		for _, e := range es {
			o.bytes += len(e.Key)
		}
		return nil
	}
	ordered := make([]spanned, len(terms))
	for i, t := range terms {
		o := spanned{span: g.istore.OverlapNodeCount(ginPostingBound(t)), term: t}
		if o.span <= height {
			if err := peek(&o); err != nil {
				return nil, err
			}
		} else {
			o.runs, o.bytes = math.MaxInt, math.MaxInt
		}
		ordered[i] = o
	}
	compare := func(a, b spanned) int {
		switch {
		case a.span != b.span:
			return cmp.Compare(a.span, b.span)
		case a.runs != b.runs:
			return cmp.Compare(a.runs, b.runs)
		case a.bytes != b.bytes:
			return cmp.Compare(a.bytes, b.bytes)
		}
		return bytes.Compare(a.term, b.term)
	}
	slices.SortFunc(ordered, compare)
	// A short list may straddle a leaf boundary and tie with a much
	// longer list. Inspect only the leading pair, reusing the winner.
	if ordered[0].span == height+1 && ordered[1].span == height+1 {
		for i := range 2 {
			if err := peek(&ordered[i]); err != nil {
				return nil, err
			}
		}
		if compare(ordered[1], ordered[0]) < 0 {
			ordered[0], ordered[1] = ordered[1], ordered[0]
		}
	}
	var cand [][]byte
	var err error
	if ordered[0].wasPeeked {
		var decoder ginRunDecoder
		for _, e := range ordered[0].peeked {
			cand, err = g.appendRun(&decoder, cand, len(ordered[0].term), e.Key)
			if err != nil {
				return nil, err
			}
		}
	} else {
		cand, err = g.postingList(ordered[0].term)
	}
	if err != nil {
		return nil, err
	}
	probe := func(term, key []byte) []byte {
		return append(append(make([]byte, 0, len(term)+len(key)), term...), key...)
	}
	span := func(lo, hi []byte) keyBound { return keyBound{lo: lo, loInc: true, hi: hi, hiInc: true} }
	for _, o := range ordered[1:] {
		if len(cand) == 0 {
			break
		}
		term := o.term
		var survivors [][]byte
		for i := 0; i < len(cand); {
			first := probe(term, cand[i])
			// Grow exponentially within a leaf, then bisect the first
			// straddling interval. Reuse the probe buffer for all bounds.
			buf := probe(term, cand[i])
			sameLeaf := func(j int) bool {
				buf = append(buf[:len(term)], cand[j]...)
				return g.istore.OverlapNodeCount(span(first, buf)) == height
			}
			j, hi := i, i+1
			for hi < len(cand) && sameLeaf(hi) {
				j = hi
				hi += hi - i
			}
			hi = min(hi, len(cand))
			for hi-j > 1 {
				mid := j + (hi-j)/2
				if sameLeaf(mid) {
					j = mid
				} else {
					hi = mid
				}
			}
			// One leaf: the runs from term ‖ c_i through the run holding (or following) c_j — the first
			// run past term ‖ c_j (gin.md §4.5/§6.2). The group charges the nodes that range overlaps
			// (its root-to-leaf path when the run is in the same leaf), then the cheaper leaf-local match
			// — a probe per candidate, or a merge with the runs' storage keys — one gin_entry per step.
			last := probe(term, cand[j])
			group := cand[i : j+1]
			if err := g.addEntries(len(group)); err != nil {
				return nil, err
			}
			// The run past term ‖ c_j ends the charged range; membership is found by a lookup per
			// candidate when the group is small, else by one scan of the group's runs — the same
			// answer and charges either way.
			var end, found [][]byte
			var err error
			if len(group) <= ginGroupLookups || len(group) <= ginWordGroupLookups && len(group[0]) == 8 {
				end, found, err = ginProbeGroupLookups(g.istore, term, group)
			} else {
				end, found, err = ginProbeGroupScan(g.istore, term, group, first, last)
			}
			if err != nil {
				return nil, err
			}
			stop := last
			if end != nil {
				stop = end[0]
			}
			g.pages += g.istore.OverlapNodeCount(span(first, stop))
			survivors = append(survivors, found...)
			i = j + 1
		}
		cand = survivors
	}
	return cand, nil
}
