# GiST access method + `EXCLUDE` constraints — design

> A **third index *kind*** beside the ordered B-tree ([indexes.md](indexes.md)) and the GIN
> inverted index ([gin.md](gin.md)): a **G**eneralized **S**earch **T**ree — a height-balanced
> tree of **bounding predicates** (an interior entry's key *covers* every key beneath it), the
> access method PostgreSQL uses for overlap/containment queries and for every non-equality
> **exclusion constraint**. This doc is the contract all three cores implement in lockstep
> (CLAUDE.md §2). Its payoff is `EXCLUDE` constraints (§7); its first opclass is `range_ops`
> (§5, the [ranges.md §10](ranges.md) deferred follow-on, finally built). The slice ladder
> (GX0–GX3) is §12; open follow-ons are in [TODO.md](../../TODO.md).
>
> **GX0 (this slice) is spec-only.** It authors this doc, fixes the **determinism decision**
> (§3 — the load-bearing call, a §8 pre-coding hotspot), defines the **opclass seam** (§2),
> registers **`23P01 exclusion_violation`** ([../errors/registry.toml](../errors/registry.toml)),
> and reserves the `index_kind = 2` discriminator + the `format_version` bump that GX1 spends
> (§8). No executor code, no corpus entries, no format bump land here.

## 1. Surface (what the later slices expose)

```sql
-- GX1/GX2: the index as an acceleration structure
CREATE INDEX [name] ON table USING gist (col)
CREATE INDEX [name] ON table USING gist (int4range(lo, hi), (k + 1))

-- GX3: the exclusion constraint, backed by a GiST index
CREATE TABLE t (
  ...,
  EXCLUDE USING gist (col WITH operator [, col2 WITH operator2 ...]) [WHERE (predicate)]
)
```

- **A GiST index is a new index *kind*.** Everything an ordinary index has — the relation
  namespace, auto-naming (`<table>_<col>_idx` + collision suffixes), `DROP INDEX`, `DROP TABLE`
  cascade, the catalog slot, the page-backed copy-on-write B-tree of nodes, free-list
  reclamation — it has unchanged ([indexes.md §2/§6](indexes.md)); only **how an interior key
  summarizes its subtree** and **how a query descends** differ. `USING gist` selects this kind;
  the default (no `USING`, or `USING btree`) stays the ordered B-tree, `USING gin` the inverted
  index.
- **`UNIQUE` is meaningless for GiST and rejected.** A bounding tree has no notion of a unique
  key; `CREATE UNIQUE INDEX … USING gist` is `0A000` (the GIN-`UNIQUE` precedent, [gin.md §1](gin.md)).
  Uniqueness *over* a GiST index is expressed as an `EXCLUDE (col WITH =)` constraint, not a flag.
- **An exclusion constraint *is* its backing GiST index** (the UNIQUE-is-its-index model,
  [constraints.md §5](constraints.md), generalized from a single implicit `=` to an explicit
  list of `(column, operator)` pairs). §7.
- **Indexes are maintained on every write, like any index** ([indexes.md §6](indexes.md)); a GiST
  index changes *which rows are scanned / probed*, never *which rows a query returns* — a SELECT's
  result multiset is identical with or without it (§9).

## 2. The operator class — the type-generic seam

A GiST index is parameterized by an **operator class** (opclass): a small set of pure,
deterministic, hand-written-per-core functions that are the *only* type-specific part. The tree
machinery (node split/merge, the page-backed B-tree of nodes, maintenance, descent, cost) is
**shared** and opclass-agnostic — it manipulates an **abstract bounding key** (an opaque byte
string the opclass produces and compares), exactly as the GIN core manipulates abstract terms
([gin.md §2](gin.md)). The seam, the GiST analogue of GIN's three-function decomposition:

```
opclass(T):
  union(keys: [BoundingKey])         -> BoundingKey   # the minimal key covering all inputs
  consistent(node: BoundingKey,                       # could any entry under `node`
             query: Value, strategy)  -> bool          #   satisfy `query` under `strategy`? (descend?)
  penalty(node: BoundingKey,                          # cost of enlarging `node` to cover `entry`
          entry: BoundingKey)         -> Penalty        #   (drives choose-subtree on insert)
  picksplit(entries: [BoundingKey])  -> (left, right)  # partition an overflowed node into two
  same(a: BoundingKey, b: BoundingKey)-> bool          # equal bounding keys (maintenance)
  leaf_key(value: T)                 -> BoundingKey    # the bounding key of a single stored value
```

This is the battle-tested PostgreSQL GiST decomposition (`union`/`consistent`/`penalty`/
`picksplit`/`same`, plus a compress/decompress jed folds into `leaf_key` + the value codec). Two
constraints make it a *seam* and not just an interface:

1. **Typed over an abstract bounding key, never hard-wired to a range.** GX0 fixes the signatures
   so a future opclass slots in with **no change to the tree core** — the seam already anticipates
   `multirange_ops`, an `hstore`/dictionary opclass, a `pg_trgm`-style trigram `text` opclass, and
   an `intarray`-style array signature opclass ([TODO.md](../../TODO.md) GiST follow-on, §11).
2. **Every opclass function is pure + deterministic** (no wall-clock, no allocation- or
   iteration-order dependence, no binary float — §3). This is what the determinism decision rests on.

The opclasses this feature ships: **`range_ops`** (§5, GX1) and a **scalar `=`** family (§6, GX2). A host type may register a third kind, a **host opclass** whose `union` and `consistent` are host routines over opaque bound bytes ([host-types.md §7](host-types.md)); the tree, penalty and split stay jed's. A host opclass may serve a `varbytes`, `bytes(n)`, integer- or `bool`-class type, and each key selects its type's default or a named class ([host-types.md §7.3](host-types.md)) and records its name, component and version (format v86, [builtin-registration.md](builtin-registration.md) §7 step 7c).

A host class can also prepare a bound test for a specific function signature and
indexed argument ([host-types.md §7.2.1](host-types.md)). Such probes use the same
tree, cost model, ordering and exact recheck as operator probes.

## 3. The determinism decision (the load-bearing call)

This is the §8 divergence hotspot to settle *before* any code. **PostgreSQL's GiST is not
cross-core reproducible as written.** Its tree shape depends on insertion order *and* on heuristic
`penalty`/`picksplit` choices (Guttman quadratic/linear split, subtree-selection tie-breaks) whose
outcome is an implementation accident — two PostgreSQL backends building the "same" index can
produce different trees. jed cannot adopt that: there is no reference implementation (§2), so the
on-disk bytes are a cross-core contract (§8) and must be **byte-identical** across Rust, Go, and
TS.

**Decision: jed's GiST is an _operation-deterministic_ R-tree-style structure.**

- **`union`, `consistent`, `penalty`, `picksplit`, `same`, and node entry ordering are pure
  deterministic functions** of their inputs (§2). Concretely:
  - **`penalty`** (choose-subtree): merge the new entry into each child's union and take the child
    with the best merged cover. Compare two children one column at a time, in key order, and stop at
    the first column that decides:
    1. a union that already covers the entry beats one that must grow;
    2. then the tighter merged cover wins. For a range that is the greater lower bound, then the
       lesser upper bound (`range_total_cmp`'s bound order), an empty cover being the tightest; for a
       scalar the greater `min` bytes, then the lesser `max` bytes; for a host class, whose bytes are
       opaque, the greater union bytes.

    Children equal in every column tie to the **higher slot**, where a split puts its new sibling. The
    rule only compares, so it needs no distance function and is exact for every element type. It
    clusters entries by lower bound, as PostgreSQL's sorted `range_ops` build does. A host class
    covers an entry when the union returns the old bytes.
  - **`picksplit`**: a node that outgrows its page (§4.1) divides in slot order at the point where the
    halves are even in **bytes**, or, for an append at the tree's right edge, after the last entry
    that fits on the left. *Not* PG's heuristics. The split point is a cost concern, never a
    correctness one (§9).
  - **Node entry order** is bound order (`range_total_cmp` for a range), then storage key for leaves.
    Equal interior bounds keep their slot order (§4.1).
- **Cross-core byte-identity then holds by construction.** Every core replays the **identical
  mutation sequence** (the corpus / a program issues the same statements in the same order), and
  each tree operation is a pure function of `(current tree, the entry)`, so all three cores walk
  through the identical sequence of trees and serialize identical bytes — the same argument the
  ordered B-tree and GIN already make ([gin.md §8](gin.md)).

**Logical shape and page numbers.** A fresh build takes the entries in canonical
order. From then on the tree reflects the sequence of index edits. This lets a
writer change one path without sorting every leaf again. A fixed initial file,
configuration and statement sequence determine the same bounds, slot order,
page allocations and probe costs in all three cores. A compact copy preserves
the logical tree while allocating its pages in post-order. `REINDEX` starts a
new canonical build and can change tree shape and scan cost.

**This is a structural divergence from PostgreSQL, not a behavioral one.** *Which rows match* a
query, and *which writes a constraint rejects*, are identical to PG (behavior tracks PG, §1). Only
the tree *shape*, the plan/cost, and the on-disk bytes are jed's own — ledgered in §10, **not** a
[determinism.md](determinism.md) exception (the tree is fully deterministic given its inputs; no
entropy/float/clock relaxation is involved).

> **Why not v94's rules.** Through v94 a node held at most four entries, so an index took a page for
> each row: 50,000 rows of `i32range` made a 390 MB index. `penalty` took the child whose merged cover
> had the *smallest* bytes, which for a range is the smallest lower bound, so nearly every insert went
> to the first child and covers grew until they overlapped everywhere. After 50,000 inserts in random
> order a one-row probe visited every node: 165 ms, against 0.15 ms on a freshly built index. Under the
> rules above the index is 106 pages when built and 260 after random inserts, and the probe visits
> three pages either way.

## 4. Tree structure & bounding keys

A GiST index is a page-backed copy-on-write tree of nodes, allocated/split/committed/reclaimed
exactly as a table or ordered-index tree ([indexes.md §6](indexes.md), [storage.md §4](storage.md))
— only the *entry* contents differ:

- a **leaf entry** = `leaf_key(value) ‖ storage-key` (the indexed row's primary/rowid key, so a
  match resolves to a row), empty payload;
- an **interior entry** = `union(child entries) ‖ child_page` (the bounding key covering the
  subtree).

A bound is stored as the range's **decodable value codec** — the same `encode_range_body` /
`read_range_body` a range *column* uses ([format.md](../fileformat/format.md)) — **not** the one-way
order-preserving key encoding ([encoding.md §2.11](encoding.md)): a persisted GiST node must
reconstruct each bound as a `RangeVal` to evaluate `consistent` / `union` on read, which the
order-preserving key encoding (lossy for some elements) cannot guarantee. `range_ops`' leaf bound is
`encode_range_body(elem, row_range)`; an interior bound is `encode_range_body(elem, union)` where the
union is the convex hull `range_merge` covering the subtree. The **canonical order** the §3 split and
node layout sort by is `range_total_cmp` (the range total order, [ranges.md §6](ranges.md)) — a pure
deterministic function — not the raw codec bytes. (The **scalar `=` opclass**, §6, instead stores
`[min, max]` over the **order-preserving key encoding** ([encoding.md §2](encoding.md)) — each
component the value's *key* bytes, length-prefixed — and orders by **raw byte comparison** of those
bytes, which reproduces the value order by construction; the tree core is byte-for-byte identical, only
the bound's encode/decode and the descend predicate differ. The scalar opclass never decodes a bound
back to a value — `=` needs only comparison, so the bound is compared, never reconstructed.)

### 4.1 The on-disk node format (GX1, `format_version` 20)

GiST nodes are page-backed like any tree node ([format.md](../fileformat/format.md) *Page header*):
the standard 16-byte header (per-page CRC included), payload from offset 16, with **two new
`page_type`s** — `5` = GiST leaf, `6` = GiST interior. `item_count` is the node's entry count *N*;
`next_page` is 0. The element (sub)type needed to decode a bound comes from the indexed range
column's catalog type.

- **Leaf node (`page_type 5`)** — *N* entries, each
  `bound_len u16 ‖ bound (bound_len B) ‖ skey_len u16 ‖ skey (skey_len B)`, where `bound =
  encode_range_body(elem, row_range)` and `skey` is the row's storage key (so a match resolves to a
  row). Ordered by `(range_total_cmp(bound), skey)`.
- **Interior node (`page_type 6`)** — *N* entries, each
  `bound_len u16 ‖ bound (bound_len B) ‖ child_page u32`, where `bound = encode_range_body(elem,
  subtree_union)`. Ordered by bound, with ties as specified below. Unlike a B-tree interior (N+1
  children separated by N keys), a GiST interior carries **N bounds for N children** — this count
  difference is exactly why GiST needs its own page types, not a reuse of `3`.

**Node capacity (v95).** A node holds as many entries as fit `G = page_size − 56` bytes: a leaf entry
weighs `4 + bound_len + skey_len` and an interior entry `2 + bound_len + 20`. That is the payload
capacity `C` of an *encrypted* page ([encrypted.md §1](../fileformat/encrypted.md)), with each child
pointer at its encrypted width, and it applies to a plaintext or in-memory database too. An index then
has one shape, and one probe cost, whether or not its file is encrypted, and a rekey can rewrite it node
for node, which it must when a host class's `union` is not registered. The cost is 40 bytes of each
plaintext page. Every persisted node has at least one entry; an empty tree has no root page. A reader
rejects a node with no entries, or whose entries run past its payload (`XX001`).

**Entry size.** Every interior node must be able to hold two entries, so that each level is smaller than
the one below. A cover may therefore be at most `B = ⌊G/2⌋ − 22` bytes. A shrinking cover can take *more*
bytes than the one it replaces (an infinite bound becomes a finite one), and a `DELETE` must not fail, so
the limit is checked on each **inserted** row: with `n` key columns, a column's bound may take at most
`⌊B/n⌋` bytes, a range counting the longer of its two ends twice, since a union can pair two rows' longer
ends. Over the limit is `54000` *index row size S exceeds maximum M for index*. At the default page size
`B` is 4046. The row's leaf entry must also fit a node (at most `G`), or it is the same error. Only a
primary key about as long as a page can exceed that. A `union` whose result breaks the limit, against its class's obligation
([host-types.md §7.1](host-types.md)), is the same error.

**Split.** A node over `G` is divided in slot order by the split point of
[format.md](../fileformat/format.md) *Fan-out*, over the entry weights:

```
m_min      = the smallest m in [1, N−1] whose right part fits
m_max      = the largest  m in [1, N−1] whose left part fits
m_balanced = the smallest m whose left part is at least half of the total
m          = right-edge edit ? m_max : clamp(max(m_balanced, m_min), 1, m_max)
```

When no single cut gives two fitting nodes, the left node takes `m_max` entries and the rest is divided
again by the same rule. A **right-edge edit** is an insert whose descent took the last slot at every level
above the node, and whose new entry (in an interior, the last new sibling) sorts last in it. Appends in key
order then leave full nodes behind them.

**The canonical build ([spec-tiers.md](spec-tiers.md) §4).** A fresh index, `REINDEX`, and the first fill
of an index empty at statement start use a bulk build. Sort the leaf entries by bound, component by component
(`range_total_cmp` for a range, raw key bytes for a scalar `=` component, §6, and bound bytes for a host
class), then by storage key. Cut them into leaves, each taking the longest run that fits. Give each leaf its
union, stable-sort the leaves by it, and cut that level into interiors the same way, until one node is
left. This pins the bulk build, including the golden images.

**Incremental mutation.** A statement that starts with a nonempty tree applies
the ordinary index entry operations in their existing deterministic DML order.
An unchanged entry generates no move. For an update without a key change, remove
the old entry and insert the new one for each moved row. For a primary key
change, remove all moved entries before inserting their replacements. The same
entry operations implement partial indexes and exclusion constraints.

- **Insert** descends one path by §3's penalty. Insert into the selected leaf in
  (bound, storage key) order. Reject an exact duplicate there as in the flat
  store. Each table storage key identifies at most one live entry per index.
  On overflow, keep the first part in the old slot and append the others, in
  order, before sorting the parent. A split root's parts get a new root over them.
- **Remove** searches for the exact bound and storage key depth first in slot
  order. Skip a child if any native component cannot contain the old bound.
  All range covers contain the empty range. After native checks, consider host
  components in key order. For a nonempty cover `P` whose selected operator class
  declares [canonical union](host-types.md#71-bound-bytes), skip the child if
  `union(P, old_leaf)` differs from `P` byte for byte. Any one component can
  exclude the child. Ignore other host components, including empty covers.
  Never call a query operator or `consistent` to locate the old key. Stop at
  the first exact match. A miss leaves the root untouched and reports no removal
  to the caller.
- Drop an empty child. Keep nonempty children at their original depth, including
  an interior with a single child. Collapse a one-child root repeatedly. An
  empty tree has no page. A temporary empty state between removals and inserts
  in the same statement continues to use path edits.
- On return from either operation, fold each changed child's union over its
  surviving entries in slot order. Stable-sort the parent's slots by bound,
  preserving relative order on ties. Apply the split rule up to the root, after
  a removal too: a shrunken cover can take more bytes. A removal never merges
  nodes, so a node can become sparse.
  A deletion can search several paths when covers overlap. Only the successful
  path changes.

**Edit accounting.** Unlike a fixed amount of bookkeeping per entry, finding
one old key in overlapping or opaque subtrees can visit the whole tree. Apply
the following schedule to every incremental entry operation above, including
those in a temporary index, an upsert or a `MERGE`. The access path that found
the table row is immaterial. The initial bulk build retains its own schedule.
An unchanged entry or an index with no applicable key starts no descent.

1. On entry to each node, charge `page_read` and check the statement limits.
   Reserve one page payload (`C` for that store) for the active frame, then
   `ENTRY + 4` for the visited set before loading the node. Charge resident
   nodes, including private copies and a temporarily empty root leaf, exactly
   like disk nodes.
2. For an interior node, charge `gist_descent` for each of its entries and
   check the limits before considering its children. This covers the
   containment and penalty checks of all its slots. A leaf is searched by
   bisection and charges only its page. A skipped child, a new sibling and a
   new split root cost no visit. A miss pays for every node examined.
3. Release the payload on return from each node. Release the whole visited
   set when that entry's search ends. Root collapse starts a fresh set since a
   surviving child may already have been searched. Visit each promoted child
   once, including the last one, releasing its payload before visiting the next.
   Do not revisit the just-edited root.
4. Release scratch on all exits. Failure discards the statement's private
   changes under ordinary statement and transaction rollback rules. Neither
   this charge nor a faulted page adds a staged index entry.

**Serialization order (page allocation).** The tree serializes in a canonical **post-order** walk —
each node's children in entry order before the node itself, the root last. Only nodes
that need new pages consume allocations during an incremental commit.

**Demand-paged GiST.** Opening a database or adopting a new snapshot records each
nonempty GiST root, its pager and its operator classes. The catalog still validates
key definitions. Opening does no GiST traversal. Recovery independently verifies the
latest commit manifest, which can include GiST pages ([validated-cow.md](validated-cow.md)).
The root and its descendants belong to the pinned version, including the tags of
encrypted references. Neither opening nor a selective probe constructs a flat copy
of the index.

A probe descends in slot order, testing a child's covering bound before reading it.
This includes join and exclusion probes. Each visited page passes the normal page
read, authentication or checksum, depth and reference checks and the GiST node
decoder. Reject duplicate visits, malformed counts, bounds and entries with
`XX001` on access. An unvisited branch can be corrupt without affecting a successful
probe. An empty opaque host cover cannot exclude a subtree. Full validation of
the index, including pruned branches, is available through
[IntegrityCheck](integrity-check.md). Page images need only live along the active
path. Each metered descent owns a visited set ([memory.md §5](memory.md)).
The logical visits and candidate order stay independent of residency (§9).

A writer copies nodes on the edited path, keeping unchanged children as
references to the original snapshot. The private tree can contain resident
nodes and disk references at the same time. A probe through such a tree
uses the same depth, cover, duplicate-visit and decoding checks as a disk
probe. A statement still reads its input snapshot for exclusion checks.
Later statements see the completed edits. Savepoints and pinned readers
retain their own roots. Staging during a statement uses the writer's current
keys. Only changes to entries contribute to the pending-write account.

**Page reuse on incremental commits.** A clean subtree on the destination
pager keeps its root and authentication tag without a read or write during
ordinary serialization and retirement. A copied node can retain its original
reference as a comparison candidate. On a split that reference belongs to
the left part. Newly created nodes have no predecessor.

Decide each changed child before its parent in canonical post-order. Reuse
the original page and tag only when kind, count and all encoded entries
match, including child references and tags. This can restore an original
root when successive edits cancel each other. Otherwise allocate the changed
node in post-order. No index-wide directory of page candidates is needed.
Full images, including rekey, compaction and compacted backup, traverse all
nodes, remapping references and tags for the destination without invoking
unavailable host routines.

A retained page roots a subtree shared between generations of the same index.
Two indexes in a single generation cannot retain the same root. Detecting such
an alias while planning a commit fails it with `XX001` before publication.
Reclamation walks only replaced or dropped paths of the previous snapshot,
stopping at each retained reference.
Neither retained pages nor their descendants enter the free list or the set
of pages written by this commit. Full reachability checks count them once.
Snapshots publish their resulting roots only after the commit succeeds.
The normal generation watermark, fallback meta and relaxed batch rules apply.

### 4.2 GiST on a temporary table ✅ LANDED

A GiST index on a session-local temporary table ([temp-tables.md](temp-tables.md)),
including one backing an `EXCLUDE` constraint, uses the same tree and probe rules.
The session's **temp** snapshot owns the index. Its committed pages use the temp
pager and follow the temp domain's spill policy (temp-tables.md §6). Editing the
index uses the same private path copies as in §4.1.
An `ON COMMIT DELETE ROWS` truncation empties the index before publishing the temp
snapshot (temp-tables.md §5.1). A rolled-back transaction or savepoint
restores the temp snapshot, tree included. Nothing persists: a temp domain writes no main-file pages,
so no format change. Corpus: `ddl/exclusion_temp.test` (oracle-checked), `ddl/exclusion_temp_txn.test`
(transaction boundaries, checked by hand), `ddl/exclusion_temp_jed.test` (the btree_gist booking
shape).

## 5. `range_ops` — the first opclass (GX1)

`CREATE INDEX … USING gist (range_col)` over a column of one of the six range types
([ranges.md](ranges.md)). `leaf_key` = the range's `range-bounds` encoding; `union` = the covering
range `[min(lowers), max(uppers)]` (empty ranges contribute nothing; an unbounded side makes the
union unbounded). `consistent` decides descent per operator:

| Strategy | Operator | Descend into `node` iff … |
|---|---|---|
| overlaps | `&&` | `node` overlaps the query range |
| contains | `@>` | `node` overlaps the query range / element |
| contained-by | `<@` | `node` overlaps the query range |
| left/right of | `<<` `>>` | `node` can hold a range strictly left/right of the query |
| adjacent | `-\|-` | `node` is adjacent-or-overlapping the query |
| not-extends | `&<` `&>` | `node` admits a range not extending past the query |
| equal | `=` | `node` contains the query bounds |

The planner pushdown seam ([indexes.md §5](indexes.md), the GIN precedent) gains a **GiST
consistent-descent gather**: descend from the root, visiting only children whose bounding key is
`consistent` with the query, collecting candidate storage keys at the leaves; then **always
recheck** the residual operator on each candidate row (the GIN always-recheck posture, [gin.md §2](gin.md)
— unobservable in results, only adds the already-metered `operator_eval`). Same rows as the
full-scan residual, lower cost.

A bounded `SELECT` with `LIMIT` still completes and charges this conservative descent before it can
know the candidate set, but it then point-looks-up, rechecks, and projects candidates only until the
`OFFSET`/`LIMIT` window is full. Candidate storage keys are in primary-key order (reversed for a
compatible descending primary-key `ORDER BY`); an incompatible `ORDER BY` remains blocking and
consumes the complete candidate set before sorting. See [cost.md §3](cost.md).

**GX1 acceleration scope.** GX1 accelerates **`&&` (overlaps) and `@>` (contains)** — the two whose
conservative descend predicate is exactly `range_overlaps(node_union, query)` (a matching row must
overlap the query, and every row lies in its subtree's union, so a non-overlapping union holds no
match — pruning is sound). This mirrors GIN shipping `@>`/`&&` first. Only the **range-operand**
`@>` is accelerated, and only with the indexed column on the left (`col @> Q`, `Q` a constant
range, constant as defined in [gin.md](gin.md) §6, so never one containing a volatile call); the element overload `col @> e` (`e` of the range's element type) and `Q @> col` stay full
scans, although the table above lists the element as a sound descend. The remaining operators stay
**full-scan** this slice and are follow-ons (§11): `<<`/`>>`/`&<`/`&>`/`-|-` need bespoke
positional descend predicates; `<@` and `=` interact with **empty-range rows** (`empty <@ Q` and
`empty = empty` match, but an empty bound is absorbed by `range_merge` and so is invisible to the
union — a false-negative trap), as does an **empty query** (`col @> 'empty'` matches every row); all
are deferred rather than risk an unsound prune — the GIN-`<@` precedent. Empty-range *rows* are
indexed and correct under `&&`/`@>` (they simply never match a non-empty query). Applies to SELECT
and GiST-bounded UPDATE/DELETE.

### 5.1 Partial GiST indexes ✅ LANDED

```sql
CREATE INDEX t_r_live ON t USING gist (r) WHERE live
```

`CREATE INDEX … USING gist (col) WHERE predicate` is a **partial** GiST index: it holds an entry only for
the rows whose predicate is TRUE. Everything about the predicate is the partial B-tree index's
([indexes.md §9](indexes.md)) — the validation order and codes, the canonical stored text re-resolved
per statement, unparsable handling, `jed_indexes.predicate`, maintenance (a row enters or leaves the
leaf store as its predicate changes), `REINDEX`, and the auto-name (`t_r_idx`, unaffected by the
`WHERE`). A partial **GIN** index stays `0A000`.

**Reads.** The index holds only the qualifying rows, so the planner offers its bound (§5's range
`&&`/`@>`, §6's scalar `=`) only when the statement's WHERE **implies** the predicate under the
[indexes.md §9.1](indexes.md) prover — the partial B-tree rule. `WHERE live AND r && Q` and
`WHERE r && Q AND live = true` descend `t_r_live`; `WHERE r && Q` does not (another path serves, with the
same rows). This covers SELECT, UPDATE/DELETE, and the bound of a multi-relation scope: the bound conjunct
is a strict operator on the indexed column, so it rejects a NULL-extended row as a partial B-tree bound's
range does. As an **index-nested-loop inner** (§6.1) a partial GiST index follows the indexes.md §9.3
rule: the join's `ON` implies the predicate, or the `ON` with the WHERE implies a NULL-rejecting one. The
backing index of a partial `EXCLUDE … WHERE` (§7.1) is a partial GiST index too and serves reads under
the same rule.

**Estimate.** A partial GiST bound's scan rows are its access selectivity ANDed with each predicate
conjunct that does not read the indexed column, in predicate order ([estimator.md §7](estimator.md)),
exactly as a partial B-tree bound's; the descent is costed over the partial index's own (smaller) tree.

**Persistence.** `format_version` 65 admits the v27 predicate bit on a GiST index that no exclusion
names (§8). Golden: `gist_followon_table.jed`. NoREC relation `gist_partial`; capability
`ddl.gist_partial_index`; corpus `query/gist_partial_scan.test` (oracle-checked) and
`query/gist_partial_explain.test`.

### 5.2 Multi-column GiST indexes serving reads ✅ LANDED

```sql
CREATE INDEX booking_rd ON booking USING gist (room, during)
```

`CREATE INDEX … USING gist (a, b, …)` takes up to **32** key columns (PostgreSQL's `INDEX_MAX_KEYS`; a
33rd is `54011`, the multi-column GIN rule), each a supported GiST column (§5/§6) with its own opclass,
duplicates allowed. Its bound is the tuple bound an `EXCLUDE` backing index already uses (§7) — the
per-column components concatenated — so it needs no format change: a reader has always accepted a
multi-column GiST index. `UNIQUE` stays `0A000`.

**Which rows are in it.** Exactly as for an exclusion's backing index, a row has a leaf entry only when
**every** key column is non-NULL (a partial index further requires its predicate).

**Reads.** Because of that NULL rule, the planner offers a multi-column GiST bound only when the WHERE
constrains **every** key column with an accelerable conjunct: `col && Q` / `col @> Q` (a constant range
`Q`, §5) for a range column, `col = q` (a constant, §6) for a scalar column — per column, the first such
AND-chain conjunct. Each such conjunct is strict, so every row the WHERE can accept has a leaf entry, and
the bound is sound; a WHERE that leaves a column unconstrained (`WHERE during && Q` over
`gist (room, during)`) must still find rows whose `room` is NULL, so it takes another path (with the same
rows). The descent is the **per-column conjunction** — a node is descended iff every component is
consistent with its column's query, and a leaf is a candidate iff every component's exact operator holds
(the §7 exclusion probe's rule); the residual WHERE is rechecked as always. Degenerate operands: any
component's NULL query, or an empty `&&` query, gathers nothing; an empty `@>` query leaves its column
unconstrained (it is TRUE for every non-NULL range, and an empty bound is invisible to the overlap
descent, §5), and a bound with no constrained column left falls back to the full scan, as the
single-column `col @> 'empty'` does. Every component's query operand is evaluated, in key order, before
any degenerate case is decided. This covers SELECT and GiST-bounded UPDATE/DELETE; a partial
multi-column index follows §5.1; the backing index of a multi-column `EXCLUDE` now serves reads under the
same rule. An index-nested-loop sibling bound (§6.1) stays single-column. A single-column bound is the
one-component case, byte- and cost-unchanged.

**Estimate.** A multi-column GiST bound's access program is the AND (in key order) of its components'
classes — scalar `=` `equality`, a range strategy `matching` ([estimator.md §7](estimator.md)); the
descent is costed as any GiST descent (§9).

**Coverage.** NoREC relation `gist_multicol`; capability `ddl.gist_multicolumn_index`; corpus
`query/gist_multicol_scan.test` (two range columns, oracle-checked) and `query/gist_multicol_jed.test`
(the booking shape, EXPLAIN, the backing index of an exclusion, a partial multi-column index, the
32-column limit).

### 5.3 Functional GiST indexes

A GiST key may be a function call or parenthesized expression, with an optional host
opclass name. Resolve and validate it like a B-tree expression ([indexes.md §2](indexes.md)),
including immutability and stored dependencies, then apply the **GiST column** type and
operator-class gates to its result. This covers range, scalar and host bounds, mixed with
plain keys or other expressions. Ordering options and UNIQUE still fail with `0A000`.
GIN and exclusion constraints still require column keys.

Build and maintain entries using the B-tree expression evaluation rules, testing a partial
predicate before evaluating the keys in order. Stop at the first NULL and omit the entry (§5.2).
Match a query operand by resolved expression identity in its table's scope, as for B-tree keys. Apply
the same GiST strategies, residual rechecks, operator safety and all-keys rule as for
columns. A candidate on the nullable side of an outer join must preserve NULL-extended
rows. An expression may turn a NULL input into a non-NULL value, so skip functional
indexes on the nullable side for a WHERE probe. An ON probe can still use them (§6.1).

Use the shared [index key comparison](indexes.md) (§5.1), including its rules for
scalar calls and range constructors. Keep the comparison against the original catalog
columns even under a FROM alias list.

Persist the result type with each GiST expression (format v90). This lets the storage layer
decode bounds without resolving SQL or invoking an unavailable function. On re-resolution,
including ALTER TYPE and REINDEX, reject a different result type before changing data
(`0A000`, recreate the index). A named class stays tied to its key per
[host-types.md §7.3](host-types.md). Unavailable or stale dependencies follow the same
read, maintenance, integrity and rebuild rules as column keys and partial predicates.

## 6. Scalar `=` opclasses — the in-core `btree_gist` equivalent (GX2) ✅ LANDED

A GiST opclass over a **keyable scalar** whose bounding key is `[min, max]` over that type's
**order-preserving key encoding** ([encoding.md §2](encoding.md)) and whose only strategy is **`=`**
(`consistent`: descend iff the node's `[min,max]` brackets the query value's key bytes). The bound is
two length-prefixed key blobs, compared / unioned / descended as **raw bytes** — the key encoding makes
byte order reproduce value order, so the opclass needs **no value decode, no per-type comparator, and
no collation context** at compare time. The executor encodes a row value (and the equality constant)
to its key bytes via the shared `encode_key_value` ([encoding.md §2](encoding.md)); the tree only ever
compares. PostgreSQL needs the `btree_gist` *extension* for this; jed owns its surface (§1) so it ships
in-core (a documented divergence, §10). Its purpose is to let a **multi-column** GiST index carry a `=`
column beside a `&&` range column — the canonical exclusion shape (§7). Standalone it is a
(cost-inferior) alternative to the ordered B-tree and not something a user would reach for; it exists
for the constraint case.

**The FIXED-WIDTH keyables are admitted** — the integers, `boolean`, `uuid`, `date`, `time`,
`timestamp`, `timestamptz`, `f32`, `f64` and `interval` — whose key encoding is collation-free and
infallible. The **variable-width / collation-sensitive** keyables — `text`, `bpchar`, `bytea`,
`decimal` — are a deferred follow-on (§11): a column of one is `0A000` ("not supported yet", on the
roadmap), the GIN element-staging precedent. A column with no GiST opclass at all (`json` / `array` /
composite / `jsonpath`) is `42704` ("no default operator class", PG's wording).

**By layout class** ([layout-classes.md](layout-classes.md) §3, `spec/types/layout_classes.toml`):
a scalar type with an equality is admitted when its class has a constant key width (`bool`,
`int16`/`int32`/`int64`, `float32`/`float64`, `bytes(n)`, `interval`), deferred (`0A000`) when its
class is `varbytes` or `decimal`, and has no opclass (`42704`) otherwise. A type with no equality
(`json`, `jsonpath`) is `42704` whatever its class. Bracketing raw key bytes is exact for `=` because
each of these keys is an **equality key**: two values are equal iff their keys are. Where the key is
not the body that holds: the float key canonicalizes `-0` to `+0` and every NaN to one NaN (both
equal under PG's float `=`, [float.md](float.md)), and the `interval` key is the 128-bit span, which
`'1 month'` and `'30 days'` share exactly as PG's `interval_eq` equates them
([encoding.md](encoding.md) §2.10). A query operand of another width of the key's family (an
`f64` beside an `f32` key — the per-pair `float48eq`, an `i32` beside an `i16` key) is converted
to the key's type when it converts exactly, else it equals no key and the gather is empty
([builtin-registration.md](builtin-registration.md) §8 item 14). The `gist_scalar_float_interval` suite
pins the equal-but-distinct-body cases. A host type
is admitted by the same rule when it registers no GiST opclass of its own: one of class `int*` or
`bytes(n)` takes the scalar `=` opclass, one of class `varbytes` stays `42704`
([host-types.md §4](host-types.md)).

**Persistence — no format bump (§8).** A scalar `=` index reuses v20's GiST page types `5`/`6`
(§4.1); the on-disk bound is the `[min, max]` key-blob pair instead of a range body, **distinguished
from a range bound only by the indexed column's catalog type** (range → `range_ops`, scalar →
scalar `=`). The page walk that repopulates the leaf store on load is opclass-agnostic (it copies the
bound bytes verbatim), so the same reader handles either. Golden: `gist_scalar_table.jed`
(`rust == go == ts == ruby`).

**A scalar GiST index is the FALLBACK bound** (cost.md §3, the scan-bound precedence). A `col = const`
over a column that is the primary key or has an ordered B-tree index takes the cheaper PK / index
bound; the GiST `=` gather fires only when a GiST index is the *only* index on that column. The
ordered-index pushdown explicitly **skips** a GiST index (its store key is `[v, v]‖skey`, not the
ordered-index key form, so it must never be probed as a B-tree).

### 6.1 Join sibling query operands

For an INNER/CROSS/LEFT join's right base relation, range_ops `&&`/`@>`, fixed-width scalar `=` and host strategies
may take the opclass query from a **bare column of an earlier sibling relation**. The value is
evaluated once for the current combined left row; the engine forms the same query as for a constant,
descends the tree, sorts candidate storage keys, fetches them in that order, and reapplies
the complete ON and WHERE predicates. NULL, empty-overlap, empty-containment fallback, and scalar
encoding behave exactly as for a constant query **per outer row**. A LEFT join NULL-extends a miss or
empty bound. The always-recheck posture covers lossy candidates unchanged.

For a host class, consider its listed equality, strict non-volatile operators (including
declared commutators) and registered predicate positions ([host-types.md §7.2.1](host-types.md)).
A function probe can take several earlier columns, with constants or parameters in the
remaining positions. At least one operand must come from an earlier relation. Skip constant
matches when choosing the sibling strategy, including an earlier conjunct on the same key.
Reconstruct that strategy from the selected ON or WHERE at execution, using the same
available columns. Convert every operand to the resolved signature before preparing a new
test per left row. A NULL operand produces no candidates. Apply the safe-conjunct gate
to both sides of AND and never prune a join input from WHERE when an ON can trap.
When any ON can trap, the ON supplying the probe must itself imply any partial
index condition. Using a later WHERE to complete the implication could suppress
the error. The selected class must be current. Capability `query.host_gist_index_nested_loop`.

The indexed key may be an expression (§5.3), including a range constructed from two
columns. A probe of a nullable relation's functional index must match in ON to preserve
the NULL-extended row. The query node must itself be the earlier column: expressions, a column from the indexed relation,
later siblings, and correlated outers do not qualify. A multi-column GiST index (§5.2) is not a sibling
bound. PK and ordered-B-tree sibling bounds win first; GiST then precedes GIN. A usable
sibling GiST bound overrides an ordinary once-materialized constant bound. Because candidates are in
storage-key order, the bound also composes with the two-table join top-N rule. Capability
`query.gist_index_nested_loop` and the `gist*_index_nested_loop.test` suites pin both opclasses,
cost, residuals, LEFT behavior, precedence, and EXPLAIN.

### 6.2 Host distance ordering (KNN)

An operator class can supply a [distance lower bound](host-types.md#722-distance-ordering)
for a binary operator. This adds no built-in operators. Choose this path after
the ordinary top-k rule when all the following apply.

- One local base table (including a temporary table), no selected scan bound or
  contradiction, ordinary blocking top-k, positive LIMIT and representable
  `K = LIMIT + OFFSET`. LIMIT 0 retains the existing top-k error behavior.
  A WHERE predicate must be safe for pushdown.
- The first order slot is the sole computed order expression, a registered
  operator in ascending order with NULLs last. Optional remaining keys must
  satisfy the forward PK-order rule. Ties use the ascending storage key.
- Choose the first usable, current, nonpartial one-key GiST index in catalog
  order. Match a bare key column or a functional key by the ordinary GiST
  expression rule. Match the exact operator by symbol and resolved function.
  Also try the indexed operand on the right via its declared commutator with
  the reversed signature. Always recheck in the original direction.
- The other operand is a literal, bound parameter, bare outer reference or
  nontrapping constant expression. Evaluate it once per execution as for
  other GiST probes, including argument conversion to the declared type.
  Never cache the prepared bound across executions.

Use a min-heap of unopened nodes and candidate storage keys. Start with the
root at negative infinity for a nonempty tree and non-NULL probe. Compare
lower bounds by SQL f64 total order, then nodes before keys, then FIFO among
nodes and storage bytes among keys. Enqueue children or entries in slot order.
Check visited references and decode on pop, as for ordinary probes. A missing
table row is corruption (`XX001`). Fetch only touched columns. Apply the
residual filter before evaluating the original exact operator.

Keep at most K non-NULL winners in a max-heap by (exact distance, storage key).
Discard a worse or equal candidate, otherwise evict before admitting the
replacement. Stop only when the minimum unseen bound is **strictly greater**
than the worst of K winners or the frontier empties. Release the frontier
and visited set. Transfer winners in ascending order, skipping OFFSET, to the
ordinary projection emitter. If the window is still short, scan in storage
order for qualifying NULL distances, continuing the same offset and stopping
at LIMIT. This merges omitted NULL index keys with NULL operator results.
For a NULL probe take only this storage-order pass and omit exact evaluation.
This pass is unconditional for a short window, independent of whether a row
count happens to be cached. Project only the final window.

**Accounting.** Before each pop check limits. Charge one `page_read` per
node and one `operator_eval` per lower
bound (including unknown, except an empty interior cover, always unknown).
Check limits after charging node work. Charge ordinary point fetch units for
each candidate (including `index_fetch`), filter and exact expression costs.
The NULL pass charges the full table page and decompression block once,
then row read, filter and applicable exact evaluation per row visited.
No sort units. Use the ordinary visited set and reserve `ENTRY + len(storage
key)` per heap item, zero key bytes for a node, plus the masked row size
for winners. Release on pop, eviction, transfer or failure. Charge ordinary
emitter rows after releasing their winner charge.

Render `GiST nearest: using NAME; touched=N` on Scan, without Sort. Attribute
all traversal, fetch and distance work to Scan and predicate work to Filter
as usual. For estimates apply the existing streaming scan LIMIT/OFFSET cap
(with filter selectivity) to the full scan. On the capped Scan add one
`index_fetch` and the ordinary order-expression node estimate per input
row. Retain the capped page estimate as a proxy in the absence of statistics
for distance bounds. Apply the ordinary Filter, Limit and projection rules.

## 7. `EXCLUDE` constraints (GX3) ✅ LANDED

```sql
[CONSTRAINT name] EXCLUDE [USING { gist | btree }] (expr WITH operator [, expr2 WITH operator2 ...])
    [WHERE (predicate)]
```

(No `USING` is `btree`, PostgreSQL's default — §7.2; the `WHERE` form is §7.1.)

The constraint guarantees: **no two distinct rows `R1`, `R2` make every element comparison
`R1.expr_i  operator_i  R2.expr_i` simultaneously TRUE.** `UNIQUE` is the degenerate all-`=`
case. The canonical example —

```sql
EXCLUDE USING gist (room WITH =, during WITH &&)   -- no double-booking
```

— forbids two rows with the same `room` *and* overlapping `during`; it needs the scalar `=`
opclass (§6, GX2) for `room` and `range_ops` (§5, GX1) for `during`. A single-column range
exclusion (`EXCLUDE USING gist (during WITH &&)`) needs only GX1. A column whose host type has a
GiST opclass of its own takes any operator that opclass lists that is its own commutator, rechecked
on every candidate ([host-types.md §7.2](host-types.md); format v87,
[builtin-registration.md](builtin-registration.md) §7 step 7d).

- **The NULL rule (PG-matched).** The WITH operators are strict; if any `expr_i` is NULL for a
  row, that element comparison is not TRUE, so the row **never conflicts** and is always accepted
  (PostgreSQL behavior — a row with a NULL in an excluded column is exempt). No `23502` here; NULL
  is simply not excludable.
- **Enforcement** lives inside the two-phase / all-or-nothing pass at INSERT and UPDATE
  ([constraints.md §5.4](constraints.md), the UNIQUE precedent), **after** the primary-key
  duplicate check: probe the backing GiST index with a `consistent`-descent over the conjunction
  of operators to gather candidate rows, then evaluate the full `(expr_i operator_i)` conjunction
  against each candidate. Any candidate for which **every** comparison is TRUE → trap **`23P01`**
  (`exclusion_violation`):

  ```
  conflicting key value violates exclusion constraint: <name>
  ```

  `<name>` is the constraint's backing GiST index name. End-state semantics follow UNIQUE's: an
  UPDATE that re-keys is validated against the statement's *end state*, so an end-state-valid swap
  succeeds where PG fails a per-row transient (the documented `UNIQUE` end-state divergence,
  [constraints.md §6.5](constraints.md)).
- **Columns-only WITH exprs first** (a bare column reference); a general expression
  (`EXCLUDE USING gist ((lower(name)) WITH =)`) is a deferred follow-on (§11).
- **Supported GiST WITH operators: `&&` (a range column) and `=` (a fixed-width keyable scalar, or a
  host type of a constant-key-width class with no GiST opclass of its own, [host-types.md §4](host-types.md))** — the
  symmetric operators the §5/§6 opclasses serve. A `&&` over a non-range column or a `=` over a
  no-opclass type is `42704`; a `=` over a deferred keyable (`text`/`bytea`/`decimal`) is
  `0A000`; any other operator is `0A000` (the broader operator set is a §11 follow-on). The backing
  GiST index cannot be `DROP INDEX`'d directly (it is owned by the constraint — `2BP01`, the
  UNIQUE-backing precedent). `EXCLUDE` on a TEMP table is supported like any temp-table index (§4.2).
- **Implementation.** The constraint resolves at `CREATE TABLE` into a **multi-column GiST index**
  (one opclass per `WITH` column, §2 generalized to a tuple bound — the per-column component bounds
  concatenated; a single-column index is the degenerate one-component case, byte-unchanged) plus a
  per-table exclusion catalog entry recording the `(column, operator)` vector (§8). Each write's
  `gist_entries` builds the row's tuple leaf key (skipping a row with any NULL excluded column); a
  read uses the backing index only under the multi-column rule of §5.2 (every key column
  constrained). The probe builds the per-column `(query, strategy)`
  conjunction and descends the tree (whose leaf recheck IS the full conjunction, so a hit
  is a genuine conflict); the in-batch new-row-vs-new-row case is a direct pairwise conjunction
  (the tree holds only stored rows). Both the empty-range exemption and the NULL rule
  short-circuit the probe (return "exempt"), which also sidesteps the empty-range overlap-descend
  trap (§5).
- **`INSERT … ON CONFLICT`** treats exclusion constraints as PostgreSQL does
  ([upsert.md §2](upsert.md)): a no-target `DO NOTHING` skips a row any exclusion constraint
  excludes (against stored rows and the statement's earlier inserts — upsert's row-at-a-time
  visibility); `ON CONSTRAINT <exclusion>` arbitrates that constraint for `DO NOTHING`;
  `ON CONSTRAINT <exclusion> DO UPDATE` is `42809` (*ON CONFLICT DO UPDATE not supported with
  exclusion constraints*); an exclusion never matches a column-list target (`42P10`); any other
  exclusion conflict among the inserted and updated rows is `23P01`, validated against the
  statement's end state like UNIQUE's.

### 7.1 The partial form — `EXCLUDE … WHERE (predicate)` ✅ LANDED

```sql
EXCLUDE USING gist (during WITH &&) WHERE (active)     -- only active reservations may not overlap
```

PostgreSQL's `ExclusionWhereClause`: the parentheses are required (`WHERE active` is `42601`). Only
rows whose predicate is **TRUE** participate — a row whose predicate is FALSE or NULL is exempt in
both directions (it never conflicts and is never conflicted with), exactly as a partial index leaves
it out. Mechanically the constraint's **backing index is a partial index**: the predicate is the
backing index's `predicate` (the [indexes.md §9](indexes.md) machinery, unchanged), so maintenance
already indexes only qualifying rows and every stored probe hit participates; the probe exempts a new
row whose predicate is not TRUE before building its key, and the pairwise in-statement check compares
participating rows only. Everything a partial index's predicate obeys, this one obeys:

- **Validation** is the partial-index predicate's, in the same order and with the same codes (one
  shared resolver in each core): a subquery `0A000`, a parameter `42P02`, an unknown column `42703`,
  an aggregate `42803`, a window `42P20`, a non-boolean `42804`, and a non-immutable or
  session-dependent operation `42P17` ([index-dependencies.md](index-dependencies.md)) — the
  element columns and operators are resolved first (PostgreSQL's order). Host-function and named-zone
  dependencies persist on the backing index (extensibility.md §8.1).
- **Stored text binding.** The predicate is stored as canonical text on the backing index
  (`format_version` 45 admits the predicate bit on a GiST index that backs an exclusion — §8),
  re-parsed and re-resolved per statement; `ALTER TABLE … RENAME COLUMN` / `RENAME TO` rewrite it;
  `ALTER COLUMN … TYPE` and `ADD CONSTRAINT` re-validate it. A column that only the predicate reads is
  a **normal** dependency (PostgreSQL's): `DROP COLUMN` is `2BP01` without `CASCADE` and drops the
  constraint with it; an element column stays an internal one (the constraint drops silently).
- **Unparsable text** ([unparsable-definitions.md](unparsable-definitions.md) §3.4): a predicate this
  binary cannot parse is kept unparsed; every write that maintains the backing index or checks the
  constraint is `XX003`; reads are unaffected; `ALTER TABLE … DROP CONSTRAINT` and `DROP TABLE` work.
- **Reads.** A partial GiST backing index serves a read under the §5.1 rule (the WHERE implies its
  predicate) — a multi-column one also under §5.2 (every key column constrained). A partial
  **btree** exclusion's backing index (§7.2) is an ordinary partial ordered index and is used under
  the same rule as any partial B-tree index: it serves a read only when the query's WHERE implies its
  predicate under the indexes.md §9.1 prover (so `WHERE live AND code = 'a'` may use the index
  behind `EXCLUDE (code WITH =) WHERE (live)`; `WHERE code = 'a'` may not). The `REINDEX`
  rebuild (indexes.md §10) keeps the predicate on both kinds of backing index.
- **`ALTER TABLE … ADD … WHERE`** validates only the participating existing rows: each unordered pair
  of rows whose predicate is TRUE charges one `constraint_check` (alter.md §5).
- **Introspection.** `jed_indexes.predicate` shows the backing index's predicate and
  `jed_constraints.expression` the same text for the `exclude` row (NULL for a non-partial one).

### 7.2 `EXCLUDE USING btree` — the all-`=` exclusion ✅ LANDED

```sql
EXCLUDE (customer WITH =) WHERE (is_primary)            -- btree is the default access method
EXCLUDE USING btree (a WITH =, b WITH =)
```

PostgreSQL's default access method for `EXCLUDE` is **btree**, so an `EXCLUDE` with no `USING` is
this form (a GiST exclusion spells `USING gist`; `EXCLUDE (span WITH &&)` is therefore `42809`, as
in PostgreSQL). Its only commutative operator is `=`, so every element is `col WITH =` and the
constraint forbids two participating rows whose excluded columns are all equal — UNIQUE's rule, NULLs
never conflicting (*NULLS DISTINCT* is the exclusion NULL rule). It is **lowered onto an ordered
index**: the backing index is an ordinary B-tree over the element columns (repeats allowed, as
CREATE INDEX allows them), and the probe is the UNIQUE probe — the row's slot prefix
([indexes.md §8](indexes.md)) ranged over that index, skipping a row this statement rewrites — while
the pairwise in-statement check compares prefixes. What is observably *PostgreSQL's exclusion*, not
a unique constraint, and what jed matches:

- **The error is `23P01`**, `conflicting key value violates exclusion constraint "<name>"`, with the
  exclusion `Detail` — `Key (a, c)=(1, x) conflicts with existing key (a, c)=(1, x).` (`… conflicts
  with key …` for `ADD` over existing rows) — never `23505` / `… already exists.`.
- **The backing index is not unique** (PostgreSQL's `indisunique = false`; `jed_indexes.is_unique` is
  false): it is no `FOREIGN KEY` target (`42830`), never a column-list `ON CONFLICT` arbiter
  (`42P10`), and not a `jed_constraints` `unique` row (only the `exclude` one). It serves reads like
  any ordered index.
- **Types.** Any column type an ordered index keys is admitted — text (under its collation), bytea,
  decimal, ranges, arrays, composites — the CREATE INDEX gate (`0A000` for an unkeyable type),
  checked before the operator (PostgreSQL's `ComputeIndexAttrs` order). A non-`=` operator is `42809`
  (PostgreSQL: *not commutative* / *not a member of operator family*).
- **Method gates.** `USING gin` is `0A000` (*does not support exclusion constraints*); an unknown
  method (`hash` included — jed has no hash access method) is `42704`.
- **Everything else is shared with §7**: the two-phase enforcement position, end-state UPDATE
  semantics (the documented divergence), the partial form (§7.1), `DROP INDEX` of the backing index
  `2BP01`, `ALTER TABLE … DROP CONSTRAINT`, `ON CONFLICT` arbitration, and temp tables (§4.2).

## 8. Persistence

**GX1 — the index-kind discriminator (a `format_version` bump).** The per-index catalog entry
([../fileformat/format.md](../fileformat/format.md) *Catalog*) already carries the one-byte
`index_kind` between `index_flags` and `index_root_page` (`0` = ordered B-tree, `1` = GIN, added
in v13). GX1 claims **`index_kind = 2` = GiST** (today a value `> 1` is `XX001`), which is a clean
version break (CLAUDE.md §1): GX1 lands `format_version` **20**, a reader accepts only v20. A GiST
index always has `index_flags` bit0 (`unique`) clear (§1). The node/record framing is the ordinary
index tree's; only the entry *key bytes* differ (a bounding key, §4). Golden: `gist_range_table.jed`
(`rust == go == ts == ruby`, the §8 cross-core round-trip).

**Functional GiST (v90)** keeps kind 2, the v26 expression text and ordinary GiST pages.
After the kind, each expression contributes one scalar or range type descriptor. The
`gist_expression_table.jed` fixture mixes both with a column and a predicate. The
`unparsable_gist_expression.jed` fixture has an `inet` key on a table with no host
columns. Its stored type and opclass must survive a byte-exact round trip even when
the SQL cannot be parsed. Reads skip the index and writes or rebuilds fail with
`XX003` until it is dropped ([unparsable-definitions.md §3.4](unparsable-definitions.md)).
The `malformed_gist_expression_*` fixtures check catalog errors at open (`XX001`),
independently of tree traversal.

The `gist` NoREC relation compares a constructed-range probe before indexing, after indexing
and with a different expression that computes the same range.

**GX2 — no further bump.** The scalar `=` opclass (§6) reuses v20's GiST page types `5`/`6` and the
`index_kind = 2` discriminator unchanged; only the *content* of a bound differs (a `[min, max]`
key-blob pair instead of a range body), and which flavor a node holds is determined by the **indexed
column's catalog type** (range → range bounds, scalar → scalar bounds). So a v20 file may now contain
either flavor with no version change, and the page walk that repopulates the leaf store on load is
opclass-agnostic (it copies bound bytes verbatim). Golden: `gist_scalar_table.jed`
(`rust == go == ts == ruby`).

**The §7.1/§7.2 follow-ons (`format_version` 45) — no byte layout change.** The v27 `has_predicate`
index-flags bit (and the v31/v32 dependency lists after it) is now legal on a **GiST** index that
backs an exclusion constraint — the partial form's predicate is its backing index's — and an
exclusion entry may name an **ordered** (`index_kind 0`, `unique` clear) backing index whose every
element operator is `=` (`EXCLUDE USING btree`). A reader rejects a partial GiST index that backs no
exclusion, a partial GIN index, a btree backing index that is unique or carries `&&`, as corrupt
(`XX001`). A v44 reader rejected both new shapes as corrupt, hence the version break. Golden:
`exclude_followon_table.jed` (`rust == go == ts == ruby`).

**The GiST follow-ons (`format_version` 65) — no byte layout change.** The v27 `has_predicate` bit is
legal on any GiST index (§5.1), not only one an exclusion names; a v64 reader rejected a standalone
partial GiST index as corrupt. Golden: `gist_followon_table.jed`.

**GX3 — the exclusion-constraint catalog entry (`format_version` 21).** ✅ Unlike UNIQUE, an
exclusion constraint must persist the **operator per column** (UNIQUE is always `=` and records
nothing constraint-specific, [constraints.md §5.5](constraints.md)). GX3 adds a per-table exclusion
list **after the foreign-key list**: a count, then per exclusion the constraint `name`, its backing
GiST index name, and a `(column_ordinal u16, operator_strategy u8)` pair per element (`&&` = 0,
`=` = 1). The backing GiST index itself is stored like any GiST index — the index list now admits
**multi-column** GiST indexes whose leaf/interior bound is the per-column component bounds
concatenated, so a single-column GX1/GX2 index is byte-unchanged; the exclusion entry layers the
operator vector the §7 probe needs on top. A table with no exclusion still moves to v21 by its
version byte + the zero count. Golden: `gist_exclude_table.jed` (`rust == go == ts == ruby`).

## 9. Cost

A search charges `page_read` per visited node and `gist_descent` per entry bound in it, since it
tests every one: a page holds hundreds, so the page alone would under-meter the work. Incremental
edits charge `gist_descent` per entry of each visited interior ([cost.md §3](cost.md), §4.1 above). The always-recheck residual
`operator_eval` is metered as today. `CREATE INDEX … USING gist` charges its build scan (`page_read`
× the table node count + `storage_row_read` per row + the bounding-key `operator_eval`s); an empty
table charges 0. `DROP INDEX` charges 0. Cost is cross-core identical (§3) and pinned by `# cost:`
corpus directives.

## 10. Divergences from PostgreSQL (documented per CLAUDE.md §1)

- **Structural, not behavioral (the §3 decision).** jed's GiST tree *shape* differs from PG's
  (a split in bound order + a penalty that compares covers, vs. PG's distance heuristics) and is
  insertion-order-sensitive but cross-core byte-identical. Which rows match / which writes are
  rejected is identical to PG. A plan/cost/bytes divergence, never a result divergence.
- **Result type changes.** PostgreSQL can re-create an expression index under a new
  result type during ALTER TYPE. jed requires explicit recreation (`0A000`) to avoid
  interpreting old bounds with a new codec or silently switching an operator class.
- **`btree_gist` is in-core**, not an extension (§6) — jed owns its surface, so a scalar `=`
  column in a GiST exclusion needs no `CREATE EXTENSION`.
- **No system-catalog surface** — PG exposes GiST via `pg_am`/`pg_index`/`pg_constraint`; jed has
  none (auto-names observable via `DROP INDEX`/collisions and the host catalog in per-core tests),
  as for the ordered index and GIN ([gin.md §9](gin.md)).
- **Type names / canonical operators** inherit the range-type divergences ([ranges.md §12](ranges.md));
  no GiST-specific ones beyond the structural note.

## 11. Deferred follow-ons (none foreclosed by GX0's seam)

Each is its own vertical slice with a NoREC/oracle obligation ([conformance.md §8](conformance.md)):

- **The scalar `=` opclass over the VARIABLE-width / collation-sensitive keyables** — `text`,
  `bytea`, `decimal` (the fixed-width keyables, `interval` and the floats among them, are admitted; these are `0A000` for now,
  §6). `text` additionally needs the column collation threaded into the key encoding (the ordered
  index's `key_collation_ctx` precedent), so its sort-key bound matches the collated probe. Each is
  its own small slice; the codec already length-prefixes the bound, so no node-format change.
- **General-expression** WITH operands. Functional indexes (§5.3) supply the bounds, but an
  exclusion entry still stores a column ordinal per element. Supporting an expression would
  require a key position, expression-aware `23P01` detail and dependency tracking for the
  constraint when a referenced column is renamed or dropped.
- **Multi-column GiST, the rest** — a read that leaves a key column unconstrained (§5.2) needs a
  NULL component in the leaf bound, so a row with a NULL key column is indexed as PostgreSQL indexes
  it (a format change); a multi-column index-nested-loop sibling bound (§6.1).
- **`DEFERRABLE` / `INITIALLY DEFERRED`** — its own axis, not GiST-specific: designed in
  [deferrable-constraints.md](deferrable-constraints.md), awaiting maintainer decisions.
- **Future opclasses, behind the §2 seam unchanged** — `multirange_ops` (once a multirange type
  lands, [ranges.md §10](ranges.md)); an `hstore`/dictionary-type opclass (`@>`/`?`/`?&`/`?|`, also
  a GIN opclass, [gin.md §10](gin.md)); a `pg_trgm`-style trigram `text` opclass (similarity `%` /
  `LIKE` / `ILIKE` — jed's regex is its own flavor, [regex.md](regex.md), so accelerating it needs
  care); an `intarray`-style signature opclass over array columns (an alternative to the GIN
  `array_ops`). jed ships no geometric types, so the PG built-in `point`/`box`/`poly`/`circle`
  opclasses are absent until such a type lands — at which point it slots into the same seam.
- **Built-in distance operators.** Host distance ordering (§6.2) leaves the choice
  of scalar `btree_gist` operators, result types and overflow behavior open.
- **SP-GiST** (`index_kind = 3`) — judged not worth starting. It is a fourth access method (new page
  types, integrity rules, goldens, and per-core tree code), and PostgreSQL's SP-GiST opclasses cover
  geometric points (quad-tree, k-d tree) and `inet`, which jed lacks; a radix trie over `text`, which the
  ordered B-tree already serves for equality and prefix ranges; and a range quad-tree, which duplicates
  GiST `range_ops` (§5, now partial and multi-column too). Revisit when a type whose natural index is
  space-partitioning (points, `inet`) lands.
- **General expression, correlated, same-relation, or later-sibling planner query operands** — the
  bare earlier-sibling form has landed (§6.1); broader operands need their own evaluation-order and
  soundness contract.
- **Quality / perf refinements** — space recovery for sparsely populated subtrees, a separate node
  for ranges with an infinite end (PostgreSQL's split keeps them apart; here one widens the cover of
  its whole leaf), a host-supplied penalty, and testing bounds in their encoded form.

## 12. Slice delivery

GX0 is spec-only and unblocks the rest; GX1 is independently useful (a range overlap accelerator,
the [ranges.md §10](ranges.md) follow-on) before any constraint exists.

**GX0 + GX1 + GX2 + GX3 have LANDED** across all three cores (Rust/Go/TS) + the Ruby golden reference,
byte-identical (`rust == go == ts == ruby`). The bulk builder produces the initial tree.
Writers path-copy subsequent changes (§4.1). A probe descends the resulting tree
(`page_read` per node and `gist_descent` per bound tested) on any backing. Pages 5/6
hold the R-tree itself (`format_version` 20). **GX2** generalized the tree
core to an opclass seam (the only type-specific part) and added the **scalar `=` opclass** over the
fixed-width keyables — bounds are `[min, max]` over the order-preserving key encoding, compared as raw
bytes — reusing the entire tree machinery, maintenance, gather, persistence (no format bump), and cost
unit unchanged. **GX3** generalized that seam once more to **multi-column** GiST indexes (a tuple bound,
the per-column components concatenated — single-column bytes unchanged) and added **`EXCLUDE`
constraints** (§7): the constraint *is* its backing multi-column GiST index, enforced by a
conjunction probe inside the two-phase INSERT/UPDATE pass (`23P01`), with the NULL rule + end-state
semantics; the exclusion catalog entry (the `(column, operator)` vector) bumps `format_version` 21.
The whole feature has landed.

| Slice | Content |
|---|---|
| **GX0** ✅ | this doc + the §3 determinism decision + the §2 opclass seam + register `23P01` + reserve `index_kind = 2` / the `format_version` bump (no code, no corpus, no format change) |
| **GX1** ✅ | the GiST index *kind* + `range_ops` (§5) + the consistent-descent planner gather (SELECT + UPDATE/DELETE) + the `gist_descent` cost unit + `format_version` 20 (`index_kind = 2`, pages 5/6) + the `gist_range_table.jed` golden + `CREATE UNIQUE … USING gist` → `0A000` (+ multi-column / temp → `0A000`); capabilities `ddl.gist_index` / `query.gist_scan`; the `query/gist_scan.test` corpus (oracle-clean) + the `gist` NoREC relation |
| **GX2** ✅ | the scalar `=` opclass (§6) — the in-core `btree_gist` equivalent over the **fixed-width** keyables (integers / boolean / uuid / date / timestamp / timestamptz; `time`, the floats and `interval` with the layout-classes widening); the opclass seam (the tree core generalized to `range_ops` + scalar `=`); bounds are `[min,max]` over the order-preserving key encoding (raw-byte compare); the planner `=` gather (the cost-inferior fallback bound — ordered-index pushdown skips a GiST index); persisted within v20's pages 5/6 (no bump — bound flavor keyed off the column type) + the `gist_scalar_table.jed` golden; deferred keyable (text/bytea/decimal) → `0A000`, no-opclass type → `42704`; capabilities `ddl.gist_scalar_index` / `query.gist_scalar_scan`; the `query/gist_scalar_scan.test` corpus + the `gist_scalar` NoREC relation |
| **GX3** ✅ | `EXCLUDE [USING gist] (col WITH op, …)` (§7) — the backing-index constraint, the conjunction probe (INSERT + UPDATE), `23P01`, the NULL rule + empty-range exemption, end-state semantics; the tree core generalized to **multi-column** (a tuple bound); the per-table exclusion-constraint catalog entry (`format_version` 21) + the `gist_exclude_table.jed` golden; `&&`/`=` operators (others `0A000`), backing-index `DROP INDEX` → `2BP01`, exclude-on-temp `0A000`; capability `ddl.exclusion_constraint`; the `ddl/exclusion_constraint.test` corpus (the multi-column form is a jed in-core divergence — PG needs `btree_gist`) |
| **GX4** ✅ | the §7.1 partial `EXCLUDE … WHERE (predicate)` form (the backing index's partial predicate; validation, rename rewrite, the predicate-column `DROP COLUMN` dependency, unparsable handling, introspection) + the §7.2 `EXCLUDE USING btree` all-`=` form on a non-unique ordered index (btree the default method; `23P01` + the exclusion Detail; `42809` for a non-`=` operator) + `ON CONFLICT` arbitration of exclusion constraints; `format_version` 45 + the `exclude_followon_table.jed` golden; capabilities `ddl.exclusion_partial` / `ddl.exclusion_btree` / `dml.insert_on_conflict_exclusion`; corpus `ddl/exclusion_partial.test`, `ddl/exclusion_btree.test`, `dml/insert_on_conflict_exclusion.test` (oracle-clean) and `ddl/exclusion_jed.test` |
