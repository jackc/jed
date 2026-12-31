# Memory admission

Cost is a deterministic work allowance, not a memory limit. A large value can
allocate substantial memory before another row or expression is visited, and a
join can copy one large value into many rows for a handful of cost units. Memory
admission therefore runs **independently of cost**, through two per-statement
accounts and one database-owned account (§8):

| Account | Setting | Default | Model | Error |
|---|---|---|---|---|
| Scalar allocation | `max_scalar_bytes` | 64 MiB | cumulative churn, never refunded | `54P04` |
| Query memory | `max_query_memory_bytes` | unlimited | live logical bytes, released when dropped; opens holding the transaction's pending writes (§7) | `54P05` |
| Committed storage (§8) | `max_storage_bytes` (database) | unlimited | an in-memory domain's `page_count × page_size`, a file's `live_pages × page_size` (§8.7), checked at commit | `54P06` |

All are **guardrails, not heap caps.** They bound logical bytes computed from a
shared, representation-independent schedule (or, for committed storage, the
logical page count), so an abort is deterministic and
cross-core identical ([determinism.md](determinism.md) §3: a limit hit is part of
G1/G2, not a ledger exception). None equals process RSS, and all allow bounded
overshoot: a row may be constructed before it is admitted, and a base relation's
storage read may decode before its rows are admitted one by one. Hosts bound
deployment memory with these accounts, `work_mem`, `temp_buffers` (the resident temp budget), the page-pool
budget, and process-level limits together.

## 1. Scalar allocation allowance (implemented)

`max_scalar_bytes` is a host session setting, with a finite **64 MiB** default
from `spec/cost/schedule.toml`. Positive values replace it; zero or negative values
restore the default. It is not persisted, transactional, or SQL-mutable. Session
options and setters expose it in Rust, Go, and TypeScript. Existing sessions and
cursors keep their own settings. An error is `54P04 scalar_memory_limit_exceeded`.

This is a **cumulative logical allocation allowance per statement**, not a live
heap counter or a process RSS ceiling. The covered allocations are:

- Exact output UTF-8 bytes of `repeat`, `lpad`, and `rpad`. Their preflight does
  not allocate character vectors or an output buffer. TS measures UTF-8 without
  first allocating an encoded copy; its runtime may store strings as UTF-16.
- Decimal transcendental working storage: `8 * D` logical bytes for each charged
  kernel step, with D defined in cost.md §8. This conservative reservation is
  representation-independent, not a measurement of the runtime allocator.
- The exact output size of the other **amplifiers** ([cost.md](cost.md) §8.1):
  `replace`, `regexp_replace`, and `array_replace` (slice S1), `jsonb_pretty`
  (S2), and the capture arrays of `regexp_match` and `regexp_matches` (S4). Each is
  sized before it builds anything: UTF-8 bytes for text, and the §3 `payload` for an
  array.

A reservation succeeds if `used + bytes <= limit`, implemented by comparing
`bytes <= limit - used` to avoid overflow. Successful reservations accumulate;
there are **no refunds within a statement**, even for temporary values. This
bounds repeated allocation churn as well as a single large result. Input values
are already owned and are not counted again merely for being read.

All internal meters share the statement's allowance: nested expressions, scalar
subqueries, CTE parts, recursive terms, set-operation arms, index-expression and
partial-predicate maintenance, and generated FK actions. Legacy scratch evaluators
still discard their cost under the existing cost schedule, but share memory
admission. A frozen streaming cursor captures the allowance and its limit; opening
another cursor cannot reset it. A new statement gets a fresh allowance, including
a statement after an error. A script gets one allowance per SQL statement.

Strict NULL short-circuiting, unselected CASE branches, and the right operand an `AND`/`OR`
short-circuit skips reserve nothing.
Structural result limits run before output admission. Cost is charged and guarded
before reserving output/scratch bytes; when both gates reject that step, the cost
error wins. An allocation failure is an ordinary SQL statement failure: writes are
rolled back and an explicit transaction enters the failed state.

Only amplifiers reserve, meaning kernels where one call can multiply its input by
an operand-controlled factor. **Growth kernels** do not: array and JSON
construction, concatenation, and escaping renders. Their result is at most a small
constant multiple of their operands, and they are the bulk constructors of
ordinary statements, so a cumulative allowance with a finite default would reject
large but legitimate work. They charge their output bytes to **cost** instead
([cost.md](cost.md) §8.1), which closes the geometric-growth hole under
`max_cost`. The values they leave in buffered rows are counted by the
query-memory account (§2). The kernel list, the slices (S1 arrays and replacement,
S2 JSON, S3 renders, S4 regexp capture arrays), and what stays uncovered are in
cost.md §8.1.

## 2. Query memory account

`max_query_memory_bytes` is a host session setting: Rust `SessionOptions
{ max_query_memory_bytes }` / `set_max_query_memory_bytes`, Go
`SessionOptions.MaxQueryMemoryBytes` / `SetMaxQueryMemoryBytes`, TS
`maxQueryMemoryBytes` / `setMaxQueryMemoryBytes`. A positive value is the live
budget in logical bytes; **zero or negative means unlimited** (the default). It is
not persisted, transactional, or SQL-mutable, so SQL cannot weaken it. Existing
cursors keep the setting they opened with.

The default is unlimited deliberately. The eager executor materializes whole
relations for joins and aggregates over in-memory databases (which never spill),
so any finite default would reject queries over RAM-sized data that run today. A
host serving untrusted SQL opts in, exactly as it opts in to `max_cost`
([session.md](session.md) §5). When the limit is unlimited, no core computes a
size or touches the account: the accounting is free on the default path.

The account is **live**: a reservation adds bytes, a release returns them. A
reservation succeeds if `used + bytes <= limit` (equality allowed, overflow-safe as
in §1); otherwise the statement fails with `54P05 query_memory_limit_exceeded`
("query memory exceeded the limit of N bytes"). Only reservations can fail; a
release never errors and never takes `used` below the pending writes the account
holds (zero without a transaction, §7) — a release past it is an accounting bug,
clamped and counted by the conformance runners.

Scope and lifetime follow the scalar allowance: one account per SQL statement,
shared by every internal meter of that statement (subqueries, CTE parts, set-op
arms, recursive terms, generated actions). A statement after an error starts
fresh. A streaming or buffered cursor keeps its statement's account until it is
closed, so rows it still holds stay charged while the host drains it; a later
statement on the same session gets its own account. **Cost wins:** a rejected
reservation consults the statement meter's cost guard before reporting `54P05` —
even at a site whose own charge is not guarded, such as `EXPLAIN`'s per-row charge
— so a step that has already reached `max_cost` or the lifetime budget fails
`54P01`/`54P02` instead. An engine-owned collector whose admission is rejected
likewise consults its cursor's cost guard (for a finished buffered result, the
guard of the statement's final cost). A successful reservation adds no guard
point, and neither does a rejection a spill structure absorbs by spilling (§6.6),
so enabling a budget that never fails cannot change whether, or where, a cost
ceiling aborts.
`54P05` is an ordinary statement failure: writes roll back and an explicit
transaction enters the failed state.

## 3. The logical size schedule

Sizes come from `[memory]` in `spec/cost/schedule.toml`, codegen'd into every
core, and are cross-checked by the shared vectors in
`spec/cost/memory_sizes.toml` (each core evaluates the vector's expression and
asserts its measured bytes). They are representation-independent: they never ask
a runtime how large its objects are.

```
row_bytes(row)   = ROW (32) + Σ value_bytes(v)
value_bytes(v)   = VALUE (32) + payload(v)

payload(NULL)                            = 0
payload(fixed-width class)               = 0   -- bool, int16/32/64, float32/64,
                                               --   bytes(n), interval
payload(text | json | jsonpath)          = UTF-8 byte length of the text
payload(bytea)                           = byte length
payload(enum)                            = UTF-8 byte length of the label (enum.md)
payload(decimal)                         = DECIMAL_GROUP (4) × base-10⁴ digit groups
                                           of the canonical codec (format.md)
payload(array)                           = ARRAY_DIM (16) × ndim + Σ value_bytes(element)
payload(composite)                       = Σ value_bytes(field)
payload(range)                           = Σ value_bytes(bound) over present bounds
value_bytes(jsonb)                       = jsonb_bytes(root)

jsonb_bytes(node) = VALUE (32) + { string: UTF-8 length; number: DECIMAL_GROUP × groups;
                                   array: Σ jsonb_bytes(element);
                                   object: Σ (UTF-8 length(key) + jsonb_bytes(value));
                                   null/boolean: 0 }
```

A *fixed-width class* is a layout class with a constant body width ([layout-classes.md](layout-classes.md) §3, `spec/types/layout_classes.toml`): boolean, the integer and float types, uuid, date, time, timestamp, timestamptz and interval today, and any host type of such a class. A decimal is measured by its digit groups whether or not its column has a fixed slot. `jsonpath` is measured on its canonical normalized text; `json` on its verbatim
text. An unfetched large-value reference ([large-values.md](large-values.md) §14)
measures as a bare `VALUE`.

**Untouched columns.** A pre-projection row carries every column of its
relations, but only the plan's touched set ([cost.md](cost.md) §3) is guaranteed
to be decoded; an untouched slot may hold a decoded copy, a deferred reference,
or a placeholder depending on the leaf's physical state and the core. So a
measurement of a pre-projection row uses the plan's touched mask (the
concatenation of each relation's mask in logical column order): an untouched slot
counts as a bare `VALUE`, a touched slot or an appended slot (window result,
materialized ORDER BY/GROUP BY key) counts its full `value_bytes`. Projected rows
(statement output, derived-table and CTE bodies, subquery results) contain only
computed values and are measured in full. This keeps the measurement a function
of the query and the logical database, never of the leaf state, in-memory versus
file backing, or the core.

## 4. Owners and slices

The account is meant to cover every allocation owner whose size grows with input.
It is filled in by owner class:

| Slice | Owner | Status |
|---|---|---|
| Q1 | **Rows** — row buffers of statement execution and engine result collectors | implemented |
| Q2 | **Operator state** — hash-join tables, group/distinct/dedup sets and keys, aggregate accumulators (`json_agg`/`jsonb_agg` and the other JSON aggregates, ordered-set and hypothetical buffers), sort buffers and top-k heaps, window partition state, columnar lanes, spill spools' resident buffers, recursive-CTE dedup sets, and the transient state of §6.8 (collation decorations, window operand caches, merge-heap heads) | implemented (§6) |
| Q3 | **Pending writes** — the stored bytes a transaction stages, surviving statement boundaries and released at commit/rollback | implemented (§7) |
| Q4 | **Storage** — database-owned: committed in-memory storage under `max_storage_bytes`; page caches stay under `cache_bytes`, evict-only | Q4a and Q4c implemented (§8) |

Q2 operators that can spill charge only their resident portion and release it as
they spill — when their residency exceeds `work_mem`, and also when the account
rejects a reservation (§6.6). An operator without spill support (or a database with
no scratch target — every in-memory database) fails at the gate instead, as does any
row buffer or value outside a spill structure.

Q3 is necessary because a per-statement account cannot see many small INSERTs
inside `BEGIN`; Q4 because page caches and committed in-memory storage outlive any
statement.

## 5. Q1: rows

A **row buffer** is any engine-held collection of rows that grows with input
during a statement. Q1 charges each row once, when it is first created or copied
into a row buffer, and releases it when the engine discards it. Every core charges
at the same logical sites, in the same order relative to the statement's other
reservations, so the account's balance at every reservation — and therefore the
row at which `54P05` fires — is cross-core identical.

Two measurements are used (§3): a **projected** row (statement output, a
subquery/derived/CTE body result, a group row, a DISTINCT row) is measured in
full; a **pre-projection** row of the eager SELECT pipeline (a relation row, a
join's combined row, a post-WHERE row) is measured under the touched mask — the
relation's own mask for a relation row, the concatenated plan mask for a combined
row. A row is always released under the measurement that reserved it.

### 5.1 Reserve points

`row_bytes` is reserved, after the row is built and immediately before it is
appended, at:

- **Relation materialization** (eager SELECT path): each scanned base-table or
  index-bounded row that passes the relation's scan-pushed filter, if any
  ([planner.md](planner.md) §3.2–§3.3 — a rejected row is never reserved); each row of `generate_series` and `unnest` as it is generated
  (the [streaming lateral aggregate](array-functions.md#9-af3--the-unnestanyarray-set-returning-function)
  borrows batches directly from the array and holds only the empty group);
  the whole output of the other set-returning functions (JSON producers,
  `JSON_TABLE`, `jed_*` catalog functions), which are bounded by an existing value
  or the catalog, once produced; each row of a `VALUES` body; each row a
  materialized CTE reference copies from the CTE's buffer; and each prefix row the
  window-top-N lane collects. In the single-use LIMIT pipeline
  ([cost.md](cost.md), “LIMIT across one inline relation”), a producer row is
  transient scan state. There is no relation buffer or admission for that row.
  A collecting caller still admits each final output in order. Otherwise a derived table or an
  inline CTE body arrives charged as a projected result and is re-measured under the
  relation mask (the difference is released). Any of these non-base relations with a
  scan-pushed filter ([planner.md](planner.md) §3.2) is reserved exactly as above; the filter
  then runs over its rows in production order and each rejected row's reservation is
  released before the join reads the relation.
- **Joins**: each combined row a join step keeps, each NULL-extended row (LEFT,
  RIGHT, FULL), and — for a costed N-way join — each driver row placed into the
  full-width layout before the first step. This covers the nested-loop, hash,
  index-nested-loop, LATERAL, two-relation and N-way paths and the bounded join
  lanes' collected output.
- **Aggregation**: each synthetic group row, after its aggregates are finalized.
- **DISTINCT**: each first-occurrence projected row kept.
- **Results**: each output row collected by the materialized emission drive (a
  projecting drive, a spool drive, a sorted drive, and a columnar drive), each
  output row a streaming/bounded lane collects into a buffered result (the
  bounded streaming scan, index-order scan, two-table and N-way join top-N), each
  `RETURNING` row, and each `EXPLAIN` output row.
- **Collectors**: each row an engine-owned materializing host API appends while
  draining a cursor — Rust `query_rows` (and `query_map`/`query_row` over it) and
  TypeScript `Statement.all()`. Go has no such helper: its iterators hand each row
  to the host, whose collection is the host's memory. A `54P05` here fails the
  statement and poisons an open block like a mid-drain error.
- **Recursive CTE**: each kept row's copy into the CTE result (the working-table
  row itself transfers), and a copy of the earlier CTEs' buffers taken for the
  recursive term.
- **The FROM-less virtual row**: one bare `ROW` (32 bytes), absent under a WHERE
  contradiction ([planner.md](planner.md) §3.1), which also reserves no relation row.

`value_bytes` is reserved for each value **appended** to a buffered row:
materialized window keys, window function results, materialized ORDER BY
expression keys, and materialized GROUP BY expression keys. A set operation's
(or a recursive term's) int→decimal coercion reserves the measured growth of the
coerced arm before combining.

### 5.2 Transfers

Moving rows between owners transfers their charge: WHERE survivors, the identity
emission of DISTINCT rows inside the LIMIT/OFFSET window, a subquery's result
returned to its caller, a set-operation arm becoming part of its result, a CTE
body becoming the CTE buffer, a working-table row, and the rows of a buffered
result handed to the host's cursor.

### 5.3 Release points

Releases recompute the released rows' bytes with the measurement that reserved
them:

- **Filters** release each discarded row when it is discarded: a WHERE reject and
  a HAVING reject immediately; the rows outside the LIMIT/OFFSET window when the
  materialized drive emits an identity (DISTINCT) buffer, and the rows a set
  operation's combine or window drops, once that step completes (a lazily driven
  cursor keeps its buffer, and its charge, until it is exhausted). A top-k selection releases its whole input and then
  re-admits the kept rows (never more than it released).
- **Stage hand-off** releases a whole source buffer once the stage that consumed it
  completes: a join step's input rows after its output is built; all materialized
  relations after the join phase (and, for the bounded join lanes, at their end);
  the post-WHERE rows once grouping has emitted every group row; the post-WHERE
  rows after a DISTINCT pass; the group rows after a grouped DISTINCT pass; and the
  projecting emission drive's source buffer after its last output row.
- **Per-row re-materializations**: a LATERAL or index-nested-loop relation's rows
  for one left row, once that left row's join work is done.
- **Consumed subquery results**: a correlated scalar, `EXISTS`, `IN`, or
  quantified subquery's result, once the expression has finished using it.
- **CTE buffers** of a `WITH` (top-level, nested, or data-modifying) once its body
  has run — essential for a nested `WITH` re-run per outer row. A recursive CTE
  keeps a working table charged while the term that scans it runs and that term's
  rows are deduplicated (below), and releases it when the next iteration begins and
  the new working table replaces it; so a working table and the term rows produced
  from it are charged together (`resource/query_memory_recursive_union.test`). The
  copy of the earlier buffers is released at the end. `EXPLAIN ANALYZE` drains reads under the
  ordinary cursor rules and releases a materialized result after counting it.
  A read-only inner cursor owns its buffers and folded values until drain
  at the latest. Close it and return the query account to its pre-read
  balance before admitting the plan rows. Keep the peak reached while
  running the read. This scope cannot change the pending-write floor.
- **Recursive `UNION` dedup drops.** A `UNION` (distinct) recursive CTE takes the
  anchor's rows, and then each iteration's term rows, one at a time in the order
  the term produced them. A row equal to one already in the CTE's result is
  released at once, before the next row is taken. A kept row reserves its dedup
  entry (§6.2) and then its result copy, and stays charged as the next working
  table. `UNION ALL` drops nothing here.
- **Operator-state hand-off**: rows a materialized relation transfers into a
  bounded spill spool are released as they enter it (spools are Q2 state).
- **Cursor yield**: a buffered result row leaving the engine through a cursor
  (the materialized outcome, a lane's collected result, an identity buffer row, a
  deferred set-operation/`WITH` result) is released as it is yielded, so an
  engine-owned collector re-reserving it nets one charge per row.

Rows retained for the rest of the statement stay charged until it ends: folded
uncorrelated subquery results and the source rows of `INSERT ... SELECT` and
`MERGE`. This includes the outer statement's remaining writable CTE parts and
EXPLAIN result construction for a write.

### 5.4 Lanes

Every execution lane follows the same rules for the buffers it actually holds,
and the lane choice is itself deterministic and mirrored across cores — so a
threshold can depend on the lane (for example, file versus in-memory backing
gates the bounded-spill lane) but never on the core. Both cost limits work on
the columnar lanes ([cost.md](cost.md) §6.1).

- A **streaming lane** that hands each row to the host as it is produced (the pull
  scan) holds no row buffer and reserves nothing for its output. A single-table scan
  with no `ORDER BY`, `LIMIT`, `DISTINCT`, aggregate, or window takes it when a
  projection computes a value; a projection of bare columns keeps the columnar or
  eager lane, whose buffer is its output. A lazily driven
  projecting, sorted, spool, or columnar emission reserves nothing for rows it
  hands to the host either. A lazily driven projecting buffer stays charged until
  the cursor is exhausted (the materialized drive releases it after its last row),
  so the same statement may have different thresholds through a lazy cursor and
  through the internal materialized path — each mirrored across cores.
- The **columnar and vectorized lanes** charge their group rows and collected
  output as Q1 buffers; their gathered lanes and group tables are operator state
  (§6.2, §6.5). The exception is a grouped aggregate on a spill-capable host, whose
  group table is bounded and whose groups leave as a spool (§6.6.1).
- The **streaming external sort** lane's input (the sorter's buffer or the
  collated survivor buffer) is sort state (§6.4).
- The **bounded-spill lane** (file-backed aggregation, DISTINCT, and multi-way or
  hash joins) holds its rows in spools (§6.6); its window stage materializes its
  rows as a Q1 buffer while the window runs.

**One inline relation feeding a whole-table aggregate.** For the
[inline fold](cost.md#whole-table-aggregation-across-one-inline-relation),
the producer row or bounded scan batch is transient. Reserve one empty-key
entry (§6.2) after scan setup, including for empty input. Release it before
admitting the synthetic result row. This rule applies on memory and disk,
including with cost ceilings, small work memory and ANALYZE. No input rows
enter a relation buffer, gather or spill spool. The normal HAVING and result
ownership rules apply from the synthetic row onwards.

**One inline relation feeding GROUP BY.** The [grouped pipeline](cost.md#group-by-across-one-inline-relation)
retains only group state during the fold. There is no empty entry, relation
buffer or survivor spool. Use the key and state measures below, including
with ceilings and ANALYZE. Reserve each new group before folding its first
row. Without spill, release all entries after finalization and before
admitting the synthetic rows. With spill enabled, use §6.6.1 from the
first group through hand-over, output spool, HAVING and sorting. The
producer stays at its scan position throughout hand-over.

**Chained inline producers.** Each [intermediate SELECT](cost.md#chains-of-inline-relations)
uses transient evaluation scratch for the current row or bounded batch.
No intermediate relation or survivor spool is admitted. A stage can reuse
its slots when the next stage is done with them. The terminal operator's
group, spill and output charges are unchanged.

An exact B-tree COUNT(*) ([indexes.md §5.1](indexes.md)) needs only a running
integer and the usual finalized group row. A fold over one integer column
can also keep a non-NULL count, extrema and an exact sum. Admit the finalized
row without reserving an input buffer. Covered projections outside this
fold retain the ordinary masked row charges.
An exact indexed integer fold can keep up to 128 verified position hints
within one scan. These reference immutable table leaves. Limit the extra
page backing retained by all the hints together to one sixteenth of the
cursor's starting cache budget. Fall back to the ordinary lookup when a
leaf does not fit. This is bounded storage scratch and does not alter
the logical charges or require a table-row buffer.

**Which aggregates take the columnar aggregate lane.** The choice is part of this
contract, because it decides what a statement reserves:

- *Shape.* One base table under a full or primary-key-bounded scan, with one
  grouping set and no `GROUPING()`. The set is `()` (whole-table),
  or one or more keys. Each key can be a bare column or a grouping
  expression. Both qualify with an integer layout class (including a
  registered integer-class value or engine-kernel result, an integer,
  `date`, `time`, `timestamp` or `timestamptz`,
  [layout-classes.md](layout-classes.md) §3), a float32 or float64 layout
  with the scalar float carrier, or a scalar text, Boolean or decimal carrier.
  For a direct base-table fold, stored and computed keys also qualify with
  the byte carrier described below, or a registered Boolean, floating-point
  or decimal representation using class equality. Apply the class's
  grouping rules to the value, keeping the declared type of the first
  representative for projection, ordering and spill. Each expression
  must also be on the safe-to-discard allowlist ([cost.md](cost.md) §6.1).
  The choice is made after the uncorrelated pass (cost.md "Subqueries"), so an uncorrelated subquery key such as
  `GROUP BY (SELECT 1)` is a constant integer key and takes the lane. Every aggregate is one of
  `count(*)`, `count`, `sum`, `avg`, `min`, `max` (`sum`/`avg` over an integer,
  decimal, or float) over a bare column or over an expression on the allowlist.
  The [common aggregate consumer](layout-classes.md#common-aggregate-consumer)
  admits nonvolatile host callbacks in operands, including over eligible
  inline projections and sealed CTE inputs. Direct base-table folds also
  admit them in grouping expressions. Preserve bounded batching of eligible calls
  ([extensibility.md §4.2.1](extensibility.md)). The selected positions
  and typed result lanes are bounded scratch for the current window
  ([layout-classes.md §7.4](layout-classes.md#74-host-lane-kernels)).
  Bind at most 64 expression nodes per composed integer operand, counting
  each call as a leaf. Reuse the existing call windows. Intermediate
  integers can stay local to one row or use bounded batch scratch
  (at most 64 slots of 256 inputs across the window). A fixed-size
  lookup cache for integer keys may hold recent group ordinals. The
  ordinary group table owns the representatives and all charged state.
  Larger trees use ordinary evaluation.
  A group or spill entry never borrows that scratch. An inline producer
  retains its own projection and predicate restrictions. Apply the
  aggregate rules to the consumer of its output.
  A registration naming an engine kernel uses the kernel's operation and
  physical representation for these checks. Keep the declared SQL type
  for grouping, output and errors. Admit aggregate `FILTER` conditions
  on the same safe-to-discard allowlist over page-backed direct scans,
  inline inputs and typed CTE readers. A committed memory database can
  use packed pages too. An unpacked working store can still use ordinary
  evaluation. An inline chain reserves groups as it streams. Materialized
  CTEs retain the reservations for their producer and readers. On an
  operand error, account for the reader's completed input and the reached
  group state at the same phases as the ordinary execution. A conservative
  capacity check before callback dispatch creates no reservation of its own.
  Establish each group from the
  post-`WHERE` rows before applying any aggregate selection, even if all
  transitions are skipped. Selections and row-to-group positions occupy
  bounded [window scratch](layout-classes.md#74-host-lane-kernels).
  Retain the existing group reservations and spill handover.
  For this streaming rule exclude aggregate `DISTINCT` and in-aggregate `ORDER BY`, as well
  as windows and query-level `DISTINCT`. A
  `HAVING` and an `ORDER BY` over the result are part of the shape in every form.
- *Multiple columns.* Use the same lane for a tuple of qualifying
  keys in grouping order. Compare each position by its own equality,
  including NULL equal to NULL. Keep the entire first surviving tuple
  for output and spill. Reserve one entry per distinct tuple, with one
  value slot per component and each component’s payload (§6.1). Charge
  hash work for each survivor in key order.
  A typed index may pack short tuples or intern repeated components to
  reduce probe work. Preserve every component boundary, length, presence
  bit and equality rule. Compact and general probes must find the same
  group for equal keys, even across pages and spills. Keep representatives
  in first-occurrence order and account for the original payload.
- *Float key.* A float key has the same fixed size as an integer key
  and needs no payload charge. This lets all cores apply the same reservation and
  hand-over schedule. Bucket by [float equality](float.md) §3,
  including one group for both zeros, one for all NaNs and a separate NULL group.
  Keep the first surviving key value itself through hand-over, including the sign
  of a zero. A host wrapper must compare by the same float rules.
- *Boolean key.* A scalar Boolean uses the same fixed-size key schedule.
  Include registered Boolean-class values with class equality in a
  direct fold and preserve their declared type.
  Keep FALSE, TRUE and NULL separate in both single and tuple keys.
  This lets grouped scans and inline producers retain just the groups.
  Host-defined equality remains outside this extension.
- *Decimal key.* Include fixed and variable decimal columns, decimal
  expression results and inline decimal outputs. For a registered decimal
  in a direct fold, use the same logical payload sizes. Use numeric equality
  independent of scale, preserving the first display scale for output
  and spill. Charge each incoming representation's payload for hashing,
  and the first representation's payload in the group entry. This extends
  the same reservation and hand-over schedule to decimal keys so a scan
  can retain just the groups, even when a coefficient needs multiple words.
- *Text key.* A text value can use the same grouping lane
  because every supported collation uses [byte equality](collation.md)
  for grouping. A non-NULL key adds its UTF-8 byte length to the entry
  reservation and to the resident measure in §6.6.1. Account for that
  length once per group, including when a page dictionary represents
  repeated keys. Charge [hash work](cost.md) per surviving row, even for
  repeats and after hand-over. NULL and empty text are distinct keys with
  zero payload. For [large keys](large-values.md#17-grouping-on-stored-text)
  this includes equality across inline and out-of-line representations.
  An index can retain a reference to the owned representative, avoiding
  a second full copy without changing logical reservations.
- *Byte key.* For a direct base-table grouping key, admit an ordinary
  `bytes(n)` or `varbytes` body with class equality, including a component of
  a tuple. This includes registered types with the same representation and
  equality. Apply the same test to the resolved result of a grouping
  expression. Keep custom keys, other carriers and inline producers on
  their existing paths. Apply the same aggregate eligibility
  rules, including COUNT of a nullable key. Use the [logical sizes](#3-the-logical-size-schedule)
  at every admission and hand-over. A fixed body adds zero payload and a
  variable body adds its byte length once per group. If a type modifier
  changes storage layout, decode by the column's layout and measure by the
  registered value class as in the ordinary grouping path. Charge hash work on
  every surviving occurrence. A dictionary code, compressed length or
  implementation's hash table capacity cannot change those amounts.
  See [byte grouping](layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs).
- *Expression keys.* For each surviving record, evaluate the resolved
  key expressions once in grouping order after `WHERE` and before
  the aggregate operands. Place each result in its own key position,
  interleaved with any bare columns. Use the same equality and charges
  as for stored values. The lane is always an attempt (§5.4 below),
  so errors follow the ordinary evaluation order even when a later
  filter fails before an earlier row's key would have been evaluated.
- *`HAVING`.* Evaluated as the row path's `HAVING` stage is: over each group row in
  creation order, once every group is finalized and before the `ORDER BY`. The
  unbounded form filters its admitted group rows, releasing each dropped one; the
  bounded form passes its output spool through the bounded-spill lane's `HAVING`
  stage, which copies the kept rows into a new spool.
- *Unbounded form* (§6.2): the shape above when the statement is not eligible for the
  bounded-spill lane (an in-memory database, `work_mem = 0`), or is whole-table on a
  file-backed table. An `ORDER BY` sorts its group rows as the eager aggregate lane
  does: each order-expression value is appended to its group row and admitted, then
  the buffer is sorted in place.
- *Bounded form* (§6.6.1): the grouped shape over a file-backed table when the
  statement is eligible for the bounded-spill lane, with or without an `ORDER BY`.
- Remaining shapes take the eager or bounded-spill lane. Native plan capture
  and `EXPLAIN ANALYZE` preserve the same lane eligibility and reservations.
- Under a cost ceiling or lifetime budget — and, for a run that folds an expression
  operand, tests an aggregate filter or groups by an expression key, always — the lane is an attempt that the
  row path may replace ([cost.md](cost.md) §6.1): an accepted attempt keeps the lane's
  reservations. Cost exhaustion stops execution and releases scratch state directly.
  Only a semantic fallback returns reservations before the row path makes its own. An
  attempt also requires its `WHERE`, `HAVING`, and `ORDER BY` expressions to be on the
  allowlist; a statement that is not keeps the row path.
- *Membership lookup storage.* An optional lookup index belongs to its folded result and
  expires with it. Keep the original rows and reservation, including their order for point
  bounds. Bound the extra storage and skip the index under a query memory limit, so no
  cache decision can change admission, release, spill or retry behavior.
- *Folded membership lists.* **Pin (artifact).** The allowlist excludes an uncorrelated
  `[NOT] IN (SELECT …)` whose list "is also a key's point source". That holds exactly
  when the subquery yields one column, the left operand is not a row, and the resolved
  types of the left operand and of that column are both scalars that are either the
  same type, the two float widths (`f32` against `f64` in either direction), or both in
  the integer and decimal family without both being `decimal` (`int4` against `int8`,
  `int8` against `decimal`). The same type means the same base
  scalar type: a `text` side's collation and a `decimal` side's precision and scale do
  not count, while an integer's width does (`int4` against `int8` qualifies as the
  integer-family case, not as the same type). It depends on those two types
  alone, not on whether the left operand is a key column, whether an index exists, or
  whether any plan reads the list as points. A `NULL`-typed side, an array, composite
  or range type, and a row comparison never qualify. Such a statement keeps the row
  path wherever its lane run would be an attempt. The exclusion follows from how the
  first cores share one folded list between the filter and an interval-set bound; the
  list's values are the same either way, so the less accidental rule would treat
  every folded list as plain values.
- The **columnar projection lane** (§6.5) runs under a cost ceiling by the same
  attempt rule; with no ceiling it runs as before.

A cancellation check does not change the lane: every core takes the same lanes with one
installed and polls it inside them, at least every 256 records (the TS core used to keep
the row path instead).

Q1 bounds row-buffer amplification — cross joins, set-returning functions,
recursive CTE output, wide projections of large values, and materialized
results. Operator state is Q2 (§6) and pending writes are Q3 (§7); a single base
relation's storage read before its rows are admitted remains outside the account.

## 6. Q2: operator state

**Operator state** is what an operator holds *besides* its row buffers: the
lookup structures, accumulators, and resident run/spool contents that grow with
its input. Q2 charges it to the same live account, measured with the same
schedule, at sites mirrored in every core — so a `54P05` raised by operator state
is as cross-core identical as one raised by a row buffer. Q2 adds no charge to a
Q1 row buffer and re-measures nothing Q1 already holds: an in-place sort of a
charged buffer, or an index into one, is not separate state.

### 6.1 Measures

```
key_bytes(values)   = Σ value_bytes(v)                (no ROW header)
entry_bytes(values) = ENTRY (32) + key_bytes(values)  one hash/dedup/group entry
```

`ENTRY` is `[memory] entry` in `spec/cost/schedule.toml`. Rows that enter sort
state or a spill structure have their untouched slots (§3) replaced by NULL
first, so they are measured in full with `row_bytes` and the measurement is
again independent of leaf state and core.

### 6.2 Hash, group, and dedup tables

Each is reserved as the entry is inserted and released when its owner completes.

| Owner | Reserve | Release |
|---|---|---|
| Hash-join build table (two-relation, N-way, and bounded-lane eager steps) | `entry_bytes(build key)` per build row whose key has no NULL, after its `hash_build` charge | with the step's input rows, once the step's output is built (§5.3) |
| GiST probe or incremental edit visited set ([gist.md §4.1](gist.md)) | `ENTRY + 4` per visited node for the set entry and u32 page number, before visiting it. Charge the same logical set for resident and paged trees on each metered search | at the end of that descent, including on error |
| GiST nearest frontier and winners ([gist.md §6.2](gist.md)) | The usual visited set plus `ENTRY` per queued item, storage key bytes for candidates and winners, and the masked row for a winner. Evict before replacement and charge output rows only after releasing the corresponding winner | on pop, eviction, transfer or exit including error |
| GiST incremental edit path ([gist.md §4.1](gist.md)) | One store page payload `C` per active node before the visited-set charge, even on a resident path. Each promoted child uses one frame during root collapse | when returning from that node, including on error |
| Group table, per grouping set (eager and vectorized paths) | `entry_bytes(group key)` when a group is created, before the creating row is folded; the whole-table (`()`) group reserves `ENTRY` when pre-created | each group with its accumulator state (below), when the group is finalized — after its synthetic row is built, before that row is admitted |
| `SELECT DISTINCT` dedup set (eager, grouped, and streaming-scan DISTINCT) | `entry_bytes(projected row)` per first occurrence, before the kept row is admitted | when the DISTINCT pass completes (the streaming scan: when the scan ends) |
| Set-operation dedup (`UNION`, `INTERSECT`, `EXCEPT`, distinct and `ALL`) | `entry_bytes(row)` per distinct right-arm row of an `INTERSECT`/`EXCEPT` (its set or count table, built first), then per row a `UNION`/`INTERSECT`/`EXCEPT` (distinct) keeps | when the combine completes |
| Recursive-CTE `UNION` dedup set | `entry_bytes(row)` per kept row, before its result copy is admitted | when the recursive CTE completes |
| Window partition table, per shared partition/sort group | `entry_bytes(partition key)` per partition, when created | when the window stage completes (after its results are appended) |

A **vectorized** group table (the grouped and whole-table lanes) follows
the same rule but finalizes every group before admitting any group row, so it
releases all of its entries after the last group is finalized.

### 6.3 Aggregate accumulators

Accumulators that keep a fixed-size running value (`count`, `sum`, `avg`,
`min`/`max`, the float folds, `bool`/`bit` folds, the statistical moments) are covered by their group's
entry. Accumulators that **retain their inputs** reserve each retained input, after
it is folded:

| Accumulator | Per retained input |
|---|---|
| `json_agg`, `jsonb_agg` (and `_strict`, which retains no NULL) | `value_bytes(argument)` |
| `array_agg` (NULLs included) | `value_bytes(argument)` |
| `string_agg` (rows with a non-NULL value) | `value_bytes(value) + value_bytes(delimiter)` |
| `json_object_agg`, `jsonb_object_agg` (and `_unique`, `_strict`) | `value_bytes(key) + value_bytes(value)` |
| `mode`, `percentile_disc`, `percentile_cont` (non-NULL inputs) | `value_bytes(argument)` |
| `rank`, `dense_rank`, `percent_rank`, `cume_dist` (hypothetical-set) | `row_bytes(WITHIN GROUP key tuple)` |
| any aggregate with an in-aggregate `ORDER BY` ([aggregates.md](aggregates.md) §22) | `row_bytes([sort key…, argument])` per passing row (a collated `text` or `text[]` key as its sort-key `bytea`, §6.8), then — at finalize, folding in key order — the plan's own per-input charge above |
| a host or SQL ordered-set aggregate ([extensibility.md §4.2.11](extensibility.md)) | as an in-aggregate `ORDER BY`: the sort keys are the `WITHIN GROUP` keys and the argument the aggregated arguments (one value, or a Row of several), then a `KeepsInputs` charge below as the step folds; the direct arguments, evaluated once per group at finalize, are not buffered. Spilled with the group as an in-aggregate `ORDER BY` is (§6.6) |
| any `DISTINCT` aggregate's value set | `entry_bytes([argument])` per newly seen value (non-NULL, except for the JSON array aggregates, `array_agg` and a non-strict host or SQL aggregate, which keep one NULL) |
| a host aggregate declared `KeepsInputs()` ([extensibility.md §4.2.3](extensibility.md)), or a `CREATE AGGREGATE` whose transition function's kernel declares `keeps_inputs` ([builtin-registration.md](builtin-registration.md) §3.4 item 3) | per row the step adds: `value_bytes(argument)` for one argument, `key_bytes` of the argument Row for several, nothing for `name(*)` |

A grouped accumulator's charge belongs to its group and is released with it
(§6.2). A **window** aggregate's accumulator is released when the accumulator is
discarded: at the end of each partition's running pass, after each row's result
under a re-folded frame (`EXCLUDE`, `FILTER`), and when a moving frame rebuilds
it.

### 6.4 Sort state

The single-table streaming-sort lane holds its survivors as sort state instead of
a row buffer:

- **External sorter.** Each survivor pushed into the sorter reserves its
  `row_bytes`. A run written to scratch releases the rows it held; a survivor whose
  reservation is rejected is written with the run, uncharged (§6.6). The final
  in-memory run stays charged while the sorted output is emitted.
- **Collated survivor buffer** (a collated `ORDER BY`, which sorts in memory):
  each survivor reserves its `row_bytes` as it is collected. A collated top-k
  selection then releases the whole buffer, runs the heap selection holding only
  its collation decorations (§6.8; the heap's rows reserve nothing there, which is
  the "if any" of §6.8's top-k row), and re-reserves the rows it keeps once the
  selection finishes.
- **Top-k heap.** A survivor the heap retains reserves its `row_bytes`; the row it
  evicts (if any) is released after the newcomer is reserved. A survivor the heap
  rejects, and every survivor under `LIMIT 0`, reserves nothing. A variable-width
  streaming heap uses the per-row ceiling in [spill.md §4.1](spill.md#41-bounded-top-k-before-spill).
  On handoff, release the retained rows' heap charge and immediately re-admit
  the same rows to the sorter before the first oversized winner. This keeps
  a single charge per retained row and leaves room for a replacement.

The sorted output's remaining charge is released when its emission completes —
after the last windowed row is collected by the materialized drive, or when a
lazy cursor is exhausted or closed. The bounded-spill lane's sorters (its
`ORDER BY` and its ordered-set finalization) follow the same sorter rule, and
their output transfers into a spool (§6.6). The eager executor's in-place sort of a
charged buffer adds nothing.

### 6.5 Columnar lanes

The columnar projection lane gathers the projected columns of a file-backed
relation's surviving records (every record when there is no `WHERE`; the filter
runs during the walk — packed-leaf.md §11 Track A4) into dense lanes in one bulk
read. Once the gather completes it reserves
`key_bytes` of every gathered value (the bounded overshoot of a bulk read, like a
base relation's storage read, §5), and releases them when its emission completes
(as in §6.4). The columnar aggregate lane folds during the tree walk without
gathering lanes; it holds only its group table (§6.2).

### 6.6 Spill-capable structures and `work_mem`

The bounded-spill lane (and the file-backed streaming DISTINCT) keeps operator
state in three spill-capable structures. Each measures its **residency with this
schedule** — the same number it charges — so a spill happens at the same input
row in every core:

| Structure | Resident measure per element |
|---|---|
| Row spool | `row_bytes(row)` |
| Keyed state map (groups, dedup sets) | `ENTRY + key_bytes(key) + key_bytes(value)` |
| Hash row table (spilled hash-join build, retained aggregate inputs) | `ENTRY + row_bytes(row)` |

An insert reserves its element's bytes; replacing a resident state-map value
reserves the growth (or releases the shrinkage) of `key_bytes(value)`. A structure
**spills** when its resident bytes then **exceed `work_mem`**, or when **the account
rejects the reservation**: its elements, including the new one, move to scratch and
its whole resident charge is released. A rejected element is never charged, and a
rejection a structure absorbs this way raises no error. A spilled structure reserves
nothing further; a sorter, which starts a new run after writing one, keeps reserving
and spills each run the same way. A structure's remaining charge is released when it is
discarded — a spool or map feeding a stage when that stage completes, and the
lane's final output spool when its emission completes (§6.4).

Because the measures depend on what each element holds, the bounded-spill lane's
**element shapes are part of the contract**:

| Structure | Element |
|---|---|
| Stage spools | relation rows (untouched slots NULL), physically placed driver and combined join rows, NULL-extended rows, post-WHERE rows (the WHERE pass always copies into a new spool, filter or not), group rows, and `ORDER BY` rows decorated with every order-expression value and then every order key (a collated key as `bytea` of its sort key) |
| Group state map | key: the group-key values; value: `[int ordinal, composite(packed) per aggregate]`, packed as `count` → `[int]`, integer `sum` → `[int, bool seen]`, decimal `sum` → `[decimal, bool]`, `avg` → `[decimal, int count]`, float `sum`/`avg` → `[f64, int, bool, bool, bool]`, `min`/`max`, `bool_and`, `bool_or`, and the `bit_*` aggregates → `[value or NULL]`, the exact statistical aggregates → `[int N, decimal Σx, decimal Σx²]`, the float ones → `[f64 N, f64 Σx, f64 Sxx]`, the two-argument ones → `[f64 N, f64 Σx, Sxx, Σy, Syy, Sxy]` (`regr_count` → `[int N]`), JSON aggregates, `array_agg`, and `string_agg` → `[bool seen]` (`array_agg` over arrays appends `int ndim` and each input dimension's `int length, int lower bound`), a host aggregate → `[state or NULL, bool started]` (extensibility.md §4.2.3), ordered-set, hypothetical, and any in-aggregate `ORDER BY` → `[]` |
| Group key spool | the group-key values, one row per group in creation order |
| Direct-column DISTINCT with blocking ORDER BY ([grammar.md §11](grammar.md#11-distinct)) | Membership entry per new projected key, then one projected row in the survivor spool. Release input and membership at end of deduplication. Sorter rows and final spool rows are projected rows without decorations. Release survivor spool after sorter input, before finishing the sort, and release the sorted stream after filling the final spool. |
| `DISTINCT`-aggregate set / object-agg unique set | `[int ordinal, int aggregate index, value]` / `[int ordinal, int aggregate index, text key]` |
| Retained aggregate inputs (hash rows, keyed by `ordinal × aggregates + index`) | `json_agg` → `[jsonb node]`; `array_agg` → `[value]`; `string_agg` → `[value, delimiter]`; `json_object_agg` → `[text key, value]`; ordered-set → `[value]` (`percentile_cont`: `[f64]`); hypothetical → the key tuple; in-aggregate `ORDER BY` → `[sort key…, argument]`, sorted at finalize and folded into a fresh collection of the plan's own shape |
| Spilled hash-join build | `[bytea encoded key, composite(build row)]` (the key encoding is the §8 byte contract) |
| Probe matches / right-match set | a per-left-row spool of matched build rows / `[int match ordinal]` |
| Finalization | ordered-set sorter rows `[value]` or `[value, bytea collation key]`; percentile spool of sorted rows; `json_object_agg` sorter rows `[int UTF-8 length, text key, jsonb]`; dense-rank distinct set of key tuples |

So a spill-capable operator's charge is bounded by `work_mem` plus one element
and by what the account has left: a budget below `work_mem` makes its operators
spill earlier instead of failing. Only owners that cannot spill — row buffers
(§5), the eager lane's operator state, top-k heaps, collated sort buffers,
columnar lanes — fail `54P05`. Rejection-driven spilling is deterministic for the
same reason `work_mem` spilling is: the account's balance at every reservation is
cross-core identical (§5), so every core rejects, and spills, at the same element.
Each structure spills only itself; it never evicts another owner's charge. The
trigger applies only where `work_mem` spilling does — a file-backed database with a
positive `work_mem`. `work_mem = 0` (never spill) and every in-memory database keep
their structures resident, which charge everything they hold. A deliberately small
budget can therefore turn a query into a long sequence of tiny spills; that costs
scratch I/O and time, but no metered cost (spill.md §6) and no change in results.

A spool with no residual predicate can pass directly to the next stage when
the copy has no observable reservations or cancellation checks.

#### Existence joins

Each [hash existence join](planner.md#332-existence-joins) owns one ordinary
spillable DISTINCT set per execution of its enclosing SELECT. Charge
one entry and the key tuple per distinct qualifying non-NULL key. Retain
no projected rows, duplicate lists or NULL markers. Release resident
reservations and close scratch on completion, error or early close.
Create new state on each execution including prepared re-execution.

A hash existence join needing a candidate predicate uses the ordinary
spillable hash join buckets in place of the set, including the usual
entry, framed key and masked row reservations for every retained
candidate. The same statement lifetime and cleanup rules apply.
Consume one candidate at a time without collecting a per-probe list.

An [indexed existence join](planner.md#333-indexed-existence-joins)
holds only the current scan position, candidate and optional target
for the lifetime of a probe. Use ordinary streaming scan and expression
accounting. No set, prefix buffer or result list is needed.

#### Resident hash aggregation and indexed join chains

On the bounded-spill join lane a single ordinary secondary interval
feeds its relation spool directly, including the per-left-row spool
of an index nested loop. The scan holds one transient row. Null the
untouched slots of each survivor before its usual spool reservation.
There is no separate Q1 input buffer for that interval. Other lanes
that collect a relation as rows retain their Q1 admissions. The
logical scan and predicate charges are identical for either consumer.

A two-input resident hash join may feed ordinary ungrouped aggregate
accumulators directly from its positions. Include equality keys with
fixed or variable binary layout, integer extrema, counts and exact sums.
Keep the ordinary logical reservations, NULL and collision handling,
charge order and fallback to spill. The implementation may avoid physical
copies of a match row or result pair when it can preserve these checks.

For [typed join output](layout-classes.md#common-aggregate-consumer),
positions or owned columns can stand in for the corresponding logical
rows of a binary join or a prefix of a multiway join. Retain source storage for as long as a borrowed
position needs it. Keep the ordinary admissions and release boundaries
for source rows, hash state, dynamic probes, joined results, projections,
materialization and grouping. A semi or anti join retains only qualifying
outer positions as output. A consumer can gather these columns one
window at a time. Reserve before retaining data and use the ordinary
spill path when the stage cannot stay resident. Do not assume a bound
on fanout from the number of probes. For a staged join, retain the
ordinary logical widths and lifetimes for the driver, each prefix
and the final output. Release a consumed prefix before advancing to
the next step. For a depth-first chain the live positions can stand
in for the transient evaluation row below. Do not retain a buffer
of earlier matches for a streaming depth.

An executor can stop copying a column after its last use. Keep the
ordinary logical row width and include the payload of retired columns
in the size carried for each match. NULL extensions add no payload.
Preserve these sizes when compacting a selection. If an ordinary
spill or a downstream reader can still require an original value,
retain it or a valid reference until that possibility has passed.
Never rerun a probe, predicate or callback to recover a discarded value.

A consumer of a completed resident join can gather a distinct argument
from columns. Keep the ordinary fold's membership reservations and
lifetimes. For bounded execution use the §6.6 set keyed by group ordinal,
aggregate index and value. A resident implementation can establish
capacity from the input length and fixed entry widths before it starts.
This capacity test makes no reservation. Count actual membership entries
alongside the group state through finalization. In particular a materialized
reader can have an earlier peak while copying the input into its filtered
spool, before any membership entries exist.
If it cannot keep the required state, use the ordinary spillable set or
hand the input to the spillable fold before consuming it. Do not retain
an additional uncharged membership set. A failed reservation must not
cause a second execution of the join or its callbacks.

Include the ordinary logical size of each touched variable-width
payload at these boundaries. Size a hash entry, a candidate and
an accepted output by the values each actually holds. Repeated matches
and projected aliases each owe their logical payload even if the body
is shared. Missing positions and NULLs carry no body. Keep the
per-position lengths needed for admission and release without rereading
the underlying table. Preserve existing sizes for deferred values. For a spill,
retain the original values and their order through the handover.

For a complete blocking join of 3–64 non-lateral base tables, stream the
physical inner chain if every step uses an index nested loop, all joins
are INNER or CROSS and every ON and WHERE passes the safe-conjunct gate
of [planner §3.5](planner.md). Exclude streaming join top-N. Use the same
driver spool and one live probe per active depth. Walk matches depth
first in the existing probe order. Each probe owns its ordinary inner
rows until exhausted, then releases them before advancing the parent.
One transient logical row suffices to evaluate ON. Only complete joined
rows enter the output spool. No full-width driver or intermediate result
spools. Retain the usual reservations and spill rules on live inputs,
probe buffers and output. Close all active probes on failure.

#### Streaming grouped hash joins

A grouped count or sum over one or two inner hash probes can consume the driving
base scan directly. Require a single bare integer equality per step from the
driver to a complete single-column primary key. Require full base scans, no
filters, one nonempty grouping set of ordinary columns and unfiltered,
unordered, non-distinct counts or integer/decimal sums. Operands may be
columns, integer or NULL literals, comparisons and CASE over those leaves.
Each probe has at most one match. Build the ordinary spillable hash tables,
reuse a single logical row for ON and group extraction and keep the final
groups in the ordinary packed accumulator map
with a separate first-seen key spool. Expand grouping metadata at finalization.

When every aggregate is a star count and all touched driver columns are
probe keys, push a partial count below the probes. Retain only one or two
nullable integers and a count per entry
in first-seen order. Bound this batch by `min(32768, floor(work_mem / 256))`
entries, also capped by the driver row count (256 logical bytes each
including lookup and order). Flush a full batch before accepting another
key. With no batch space or extra driver
columns, send each row directly with weight one. Each surviving tuple adds
its weight to its final group. Failed probes drop the entire weight. NULL
keys follow the usual probe rules, including charges before a miss. First
occurrences survive in driver order even across batches.

**Conditional integer sums.** The same probes can carry up to eight aggregate
slots consisting of one or more `SUM(CASE WHEN flag = K THEN amount ELSE 0 END)`
and optional `COUNT(*)`. Allow a NULL or omitted ELSE too. Require a shared
pair of bare driver integer columns, integer literals K, and no driver grouping
column outside the probe keys. The narrow SUM with a signed 64-bit result
requires at most 2^32−1 driver rows, so even the worst prefix of signed
32-bit inputs fits. Wider integer input uses the exact decimal sum.

Retain a signed 128-bit subtotal and a seen bit per sum. A true comparison
contributes only a non-NULL amount. False and unknown select the ELSE,
so zero marks the subtotal seen and NULL does not. A match creates a group
even if every subtotal is unseen. Merge each seen subtotal once, without
multiplying by the probe weight. A miss discards the subtotals. This is exact
because a probe cannot multiply driver rows and every matched row for a key
has the same group. Retain the usual first-seen order.

Use these conditional probes on both memory and disk. With no scratch host
or with spilling disabled, the grouped operator uses resident buffers
throughout. A refused buffer reservation raises the ordinary query memory
error. The partial table can still shrink to fit. This keeps the conditional
cost schedule independent of the storage host.

Bound a conditional batch by 4096 driver rows and at most 4096 distinct
probe tuples. Reserve 256 base bytes plus 32 bytes per aggregate slot
for each entry. Cap entries by driver count and `work_mem` as for counts. Halve on failed reservation. With no capacity
use a single row's local subtotals and no partial table. See
[cost.md](cost.md#61-the-columnar-lanes-under-a-ceiling) for charging.

Other folds stream in driver order with their usual per-row evaluation,
overflow and decimal charges. With no partial batch, cache successful integer
lookups in probe order. Each entry holds the matched build row and the
probe and ON charge to replay on every hit. Reserve 128 bytes plus row bytes
per entry, up to the smaller of 1 MiB and `work_mem` across steps. Skip
admission if the query account cannot fit the entry. Release this cache with
the build tables before finalization.

Reserve the batch capacity against query memory before the scan, halving
until it fits (zero means streaming). Release it after the last batch.
Reuse the ordinary scan, build, probe, ON and grouping charges. Multiply
probe through aggregation work by the tuple weight with saturation. The partial lookup implements the logical probes and incurs no
additional charge. Both statement and lifetime ceilings apply during the
scan and at each weighted probe ([cost.md §6.1](cost.md)).

### 6.6.1 The bounded group table

The columnar aggregate lane's grouped fold on a spill-capable host (§5.4) keeps its
groups in an in-memory table that is **measured and charged as a resident keyed
state map would be**, and that **hands over** to the real spill structures instead
of failing.

- *Measure.* Each group holds `ENTRY + key_bytes([key]) + key_bytes(state)`, where
  `state` is the group state map's value shape of §6.6: `[int ordinal, composite(packed)
  per aggregate]`. A new group reserves this for its fresh accumulators when it is
  created, before its first fold. A fold that changes a packed size — a decimal
  `sum`/`avg` gaining or losing digit groups, a `min`/`max` replacing its value —
  reserves the growth or releases the shrinkage, after that fold.
- *Hand-over.* After a surviving row has been folded into all of its aggregates, the
  table hands over if its resident bytes **exceed `work_mem`** or **any reservation
  made for that row was rejected** (a rejected reservation is not charged). It returns
  its whole charge, then moves every group, in creation order, into a new keyed state
  map and a new key spool: the group's `[ordinal, packed…]` state is put in the map,
  then its key row `[key]` is pushed to the spool. Both follow §6.6 from their first
  element, so either may spill at once.
- *After a hand-over* the same scan continues with the bounded-spill aggregate's
  per-row step: get the group's state from the map (a new group takes a fresh state
  whose ordinal is the key spool's length, and pushes its key row then), fold each
  aggregate, put the state back. There is no relation spool and no `WHERE` spool.
- *Finish, no hand-over.* Every group is finalized into its group row; the table's
  charge is returned; then the rows are pushed, in creation order, into an output
  spool.
- *Finish, after a hand-over.* The key spool is read in order; each group's state is
  fetched and finalized and its row pushed to an output spool, while the map and the
  key spool are still held — the bounded-spill aggregate's own emission.
- *`HAVING`, `ORDER BY`.* The output spool then takes the bounded-spill lane's
  `HAVING` stage (its kept rows copied into a new spool, the old one discarded) and
  its `ORDER BY` stage (decorated rows, sorter, sorted spool — §6.4, §6.6), each
  unchanged.

An expression key changes nothing here: the group's key is the expression's value, measured and
handed over as a column key is.

The output spool (sorted or not) is the lane's final output spool: it is emitted
under the `LIMIT`/`OFFSET` window and released when emission completes, as the
bounded-spill lane's is. No group row is a Q1 buffer row, so nothing in this form
fails `54P05`.

### 6.6.2 Folding a resident group state map in place

The bounded-spill aggregate's per-row step is *load the group's state, fold each
aggregate, put the state back* (§6.6.1). While its group state map is **resident**,
an implementation may instead fold the stored state **in place**. This is an
implementation choice inside one owner, with no observable effect. The contract below
pins it down, so every core that takes it keeps the account identical to the
load-and-put form.

- *What is held.* The map's value is still the §6.6 state `[int ordinal,
  composite(packed) per aggregate]`, for every aggregate (`DISTINCT`, `FILTER`,
  retained-input, ordered-set, hypothetical, and in-aggregate `ORDER BY` ones
  included). A fold reads an aggregate's packed tuple, folds the argument, and writes
  the packed result back into the stored state. The packed tuple is the accumulator's
  complete running state, so a fold from it matches a fold from a fresh load. The
  in-place form never changes what a fold sees.
- *The key.* The row's group-key values are canonicalized once and looked up once. A
  new group's key row is pushed to the key spool, and its state created, before the
  row's folds, as before. Its `hash_key` cost is charged per row as before.
- *Fold order.* Unchanged. Rows fold in input order and each row's aggregates in
  plan order. `FILTER`, operand evaluation, `DISTINCT` membership, and retained-input
  pushes all happen in the same sequence with the same charges.
- *The charge.* The map's reservation happens where the put would make it, after the
  row's last fold, and it is the same amount. A new group reserves `ENTRY +
  key_bytes(key) + key_bytes(state)`. An existing group reserves the growth (or
  releases the shrinkage) of `key_bytes(state)`, measured before its first fold and
  after its last. The rule is the put's: `tryReserve` on a spill-capable map and
  `reserve` (`54P05` through cost-first, §6.7) on one that cannot spill. A map that
  neither spills nor charges measures nothing.
- *Fallback.* The map spills at that reservation by §6.6's rule: its resident bytes
  exceed `work_mem`, or the account rejected the growth. Its elements, including this
  row's state, move to scratch, and its whole charge is released. From the next row
  on, the set uses load-and-put against the spilled map. The fallback happens at the
  same reservation as with load-and-put, so the spill row, the balance afterwards, and
  every later `54P05` are unchanged.

Results, costs, query-memory balances and peak, the spill row, and `54P05` are
therefore §6.6's by construction. The corpus runs unchanged in its plain,
forced-spill, and query-memory modes.

### 6.7 Cost wins

A Q2 reservation follows §2: when it is rejected, the statement meter's cost guard
is consulted first, so a step that has already reached `max_cost` or the lifetime
budget reports `54P01`/`54P02`. A structure that reserves with no meter in reach
(a spill structure, sorter, or top-k heap) returns its `54P05` to the operator,
which consults the guard before reporting it — equivalent, since accrued cost only
grows and nothing is charged on the error's way out. The set-operation combine and
the recursive CTE run between their parts' meters and reserve against the account
directly, as their Q1 reservations do.

### 6.8 Transient state

Some operators build short-lived state beside what they already hold: the collation sort keys a
collated sort decorates its input with, a window's cache of evaluated operands, and the head rows
an external merge reads back from its runs. Each is proportional to charged input, but together
they can hold a multiple of it, so they are charged too:

| Owner | Reserve | Release |
|---|---|---|
| **Collation decorations** of an eager collated sort — `ORDER BY` (the eager sort and the collated survivor buffer, §6.4) and a set operation's `ORDER BY` | `sort_key_bytes(keys)` per row, after its keys are built | all of them, once the rows are undecorated (sorted) |
| Collation decorations of a collated **top-k heap** | `sort_key_bytes(keys)` per retained row, after the row's own reservation (if any, §6.4) | an evicted row's, after its replacement is reserved (and after the evicted row's own release); the rest once the heap is sorted |
| Collation decorations of a collated **window** order (window.md §5) | `sort_key_bytes(keys)` per row, as each shared partition/sort group's keys are built (after that group's partition entries) | with the partition tables, when the window stage completes |
| Collation decorations of an ordered-set aggregate's collated `WITHIN GROUP` finalize sort (`mode`, `percentile_disc`) | `sort_key_bytes([key])` per retained input, as its key is built | all of them, once the inputs are sorted |
| A window's **operand cache**: `lag`/`lead` and `first_value`/`last_value`/`nth_value` evaluate their value operand for every row of the partition; an aggregate over an explicit frame caches each operand the first time a frame visits it; a host window function caches each argument value its kernel reads, the first time it reads it (extensibility.md §4.2.10) | `value_bytes(operand)` as each operand is evaluated into the cache | all of the partition's, once its results are computed (for an aggregate, after the accumulator's own release) |
| **Merge-heap heads** of an external sort's spilled runs (spill.md §4) | `row_bytes(head)` as a head read from a run file enters the heap (the final in-memory buffer's rows are already charged with it, so its heads reserve nothing) | when the head is popped, after the next head of the same run is reserved |

```
sort_key_bytes(keys) = Σ (VALUE + length(k)) over the non-NULL collated keys k
```

A sort key is measured as the `bytea` value it is (§3); a NULL key (a NULL collated slot) holds no
key and counts nothing. A collated `text` key is its UCA sort key ([collation.md](collation.md) §8).
A collated `text[]` key is likewise one `bytea`: the collated array key of
[encoding.md](encoding.md) §2.14, whose elements are their sort keys under that encoding's element
framing. It is not measured as an array of per-element keys, so it counts one `VALUE` header
however many elements it has. The bounded-spill lane's own collated sorts already carry their keys inside
spool and sorter elements (§6.6), as do in-aggregate `ORDER BY` tuples (§6.3), so they add nothing
here.

The decorations and operand caches are not spill structures: a rejected reservation fails `54P05`
under the cost-first rule (§6.7). Merge-heap heads belong to a spill structure that has already
spilled everything it can, so a head the account rejects is held uncharged instead, like a
spill structure's rejected element (§6.6). That overshoot is at most one row per run, and a sorter
keeps at most one run per bit of the machine word (spill.md §4), so a budget below `work_mem`
still never fails a sort. The binary compaction that merges two runs while the sort is still
reading input charges its two heads the same way.

**Not covered.** The index lists that partition or permute an already-charged buffer, a per-spec
copy of shared window keys, the per-row key encodings a hash probe computes and discards, and the
values a window computes before it appends them as results (§5.1, charged when appended). They
are bounded by charged state times a small factor; they are guardrail overshoot, not unbounded
growth.

## 7. Q3: pending writes

A write transaction stages its changes in memory until it commits
([transactions.md](transactions.md) §2), and they outlive the statement that made
them, so a per-statement account cannot see them: a block of many small INSERTs
would grow without bound. Q3 charges them to the same budget,
`max_query_memory_bytes`: a session's balance is its transaction's pending writes
plus the current statement's live account.

### 7.1 Measure

Every record version a write stages into a table or an index — by any path:
INSERT, UPDATE, upsert, a foreign-key action, an index build, a table rewrite —
adds its **stored bytes**:

```
stored_bytes(record) = record_size + Σ chain_payload(externalized value)
pending(transaction) = Σ stored_bytes(v) over the versions v it wrote that its working state still holds
```

`record_size` is the record's on-disk size ([format.md](../fileformat/format.md)
*Record*, the B+tree's split weight). An externalized value's chain payload is its
raw bytes when stored external-plain and its compressed block when stored
external-compressed ([large-values.md](large-values.md) §2). Each secondary, GIN,
or GiST index entry is a record of its own. Both terms are fixed by the file
format's byte contract, so for a given page size the measure is cross-core
identical and independent of leaf state and of in-memory versus file backing.

For GIN the staged record is the encoded posting run. Batched edits
([gin.md §5.1](gin.md)) stage the runs they write. Intermediate
candidates never written to the tree consume no pending-write bytes.
A later window replacing a staged run releases its bytes as usual.
For a group of edits on one leaf ([gin.md §5.2](gin.md)), apply these
debits and credits per changed record. Untouched records between edits
do not become new staged versions when a leaf is compacted.

The balance is **net**: it counts only the versions the transaction's working state still holds.
Under a finite budget, each store remembers, per key, the stored bytes of the version written since
the store was last published (by a commit). A write that replaces such a version returns its bytes
as it adds the new one's, and a delete returns them; so rewriting one row many times holds one
version, and deleting a row the transaction inserted holds nothing. Replacing or deleting a
*committed* version returns nothing, since the transaction never charged it, and a delete stages
nothing. A store that is replaced whole (a table rewrite, `DROP`) takes its staged versions with it.
The per-key record is itself transient state of the pending set, proportional to it and not
charged.

The record is kept only for writes made while the session has a finite budget: the executor sets
it on each store it hands a write, from the writing session's setting. A write made with no budget
still adds its bytes, so a budget set later in the transaction sees them, but it is not
remembered, so a later rewrite or delete of that row returns nothing — the conservative,
cumulative measure. The unlimited path needs no per-key allocation or lookup on insertion.

**Lookup and snapshots.** This is an unordered byte-key to byte-count
map. It needs exact point updates, removal, emptiness and copy-on-write
snapshots. It has no record layout, page capacities or order. A separate
index of stored rows for this bookkeeping made limited writes expensive,
particularly when a statement changed thousands of GIN runs.

Use a transient hash directory with bounded-depth branching and small
copy-on-write buckets. Full encoded key equality decides a match even
when hashes collide. Hashes, bucket organization and traversal order are
private to each core. They never determine charges, replay, error order,
plan selection or stored bytes. Account for the displaced entry at the
time of each logical change, including entries of size zero. Share the
directory on snapshot, copy only changed paths and buckets, and release
empty branches. A statement must never have to copy all previously
staged keys to change one record. No key may keep a whole data page alive.

Dirty-page amplification — a small update decodes a whole leaf — stays outside the account; it is
bounded by the page reads the write performed, which `max_cost` meters.

### 7.2 Lifetime

The bytes belong to the transaction's working snapshots, the main database's and
each attached database's ([attached-databases.md](attached-databases.md) §5), and
travel with them. A savepoint frame shares the versions staged before it
([transactions.md](transactions.md) §11), so `SAVEPOINT` and `ROLLBACK TO` keep the balance but
forget the per-key record (§7.1): a later rewrite or delete of a version a frame holds returns
nothing, because the frame still holds it, while versions staged after the newest savepoint stay
net. `ROLLBACK TO` restores the balance the savepoint saw. The record stays forgotten after
`RELEASE` (conservative). A rollback, a failed block's COMMIT, or a failed autocommit
statement discards them; a commit releases them. Session-local temp tables are
excluded, since `max_temp_storage_bytes` bounds them ([temp-tables.md](temp-tables.md) §7).
Bytes are tracked whether or not a budget is active, so a budget set in the middle
of a transaction sees the writes already staged.

Loading committed state starts with zero pending bytes. This includes opening or
refreshing a file, attaching one, and deserializing an image. Copying a GiST
path into a writer leaves the accumulated balance unchanged. Unmodified
entries on a copied page were already committed.
Later mutations charge only the new record versions they stage, as in §7.1.

### 7.3 Admission

Under a finite budget:

- **Each statement's account opens holding the transaction's pending bytes**, so
  its reservations (§5, §6) must fit beside them.
- **After each write phase**, the account brings the pending bytes it holds to the
  transaction's current pending bytes: growth is reserved (and can fail `54P05`, cost
  first, §2), a shrink is returned. A write phase is the moment a DML step has
  written its rows and their index entries: an `INSERT`'s rows (the `VALUES` fast
  path's single row too), an upsert's inserts and updates, an `UPDATE`'s new
  versions, and a `DELETE`'s removals. It runs before the step's foreign-key actions,
  which are write phases of their own, as is each data-modifying CTE sub-statement.
  Rows the statement still holds then — `RETURNING` results, the source rows of
  `INSERT … SELECT` (§5.3), an outer statement's buffers — are charged beside the
  writes, so the statement needs both.
- **After each successful statement** — every statement inside an explicit block,
  and an autocommit write before it commits — the transaction's pending bytes alone
  must fit the budget, or the statement fails `54P05`. Cost wins (§2): a statement
  that has reached `max_cost` or the lifetime budget reports `54P01`/`54P02`
  instead. The failure is an ordinary statement failure: an autocommit write
  commits nothing, and an explicit block enters the failed state.

All count toward the statement's peak, so in memory mode a record's peak is still
its minimal passing budget. The end-of-statement check covers the writes that are not a DML
write phase — an index build, a table rewrite — which are checked once their statement
completes. Within a write phase, writes are bounded by `max_cost` and by the buffers that feed
them: every row a phase writes was already built (and its source charged) before the phase
began. Thresholds are pinned by `resource/query_memory_pending.test`.

## 8. Q4: storage

> **Status: Q4a implemented** in all three cores; **Q4b** (the public docs) landed;
> **Q4c** (the file form, §8.7) implemented in all three cores. The cache rules in
> §8.6 record contracts the pager already keeps and add nothing to enforce.

Q1–Q3 charge memory that a **session** owns: a statement's buffers and state, and
its transaction's staged writes. Storage memory outlives every statement and is
shared by every session on the handle, so it cannot go on
`max_query_memory_bytes`. Charging committed pages to whichever session commits
would make one session's budget depend on what other sessions stored. Q4 therefore
uses **database-owned** accounts, and splits storage into two classes with opposite
contracts:

| Class | Owners | Bound | On exhaustion | Contract |
|---|---|---|---|---|
| **Committed storage** — non-refaultable bytes the database *is* | the `MemoryBlockStore` of an in-memory database and of each in-memory attachment; the live pages of a file-backed database and of each file attachment (§8.7) | `max_storage_bytes` (§8.1) | the growing commit fails `54P06` | deterministic, cross-core (§8.4, §8.7) |
| **Caches** — refaultable copies of durable pages | the file-backed leaf pool | `cache_bytes` (existing, [pager.md](pager.md) §3) | evict; **never fails** | none; residency is unobservable (§8.6) |

Session-local temp domains are neither. A session owns them, and `max_temp_storage_bytes`
already bounds them with the same page basis ([temp-tables.md](temp-tables.md) §7),
so Q4 does not count them again.

The hazard Q4a closes: an untrusted session on an in-memory database can commit
many small, cheap transactions. Each one fits `max_cost` and Q3's per-transaction
bound, yet together they grow the database's RAM without limit. Q4a bounds what
the session can make the *database* hold. Q4c closes the same hazard for a durable
file, which would otherwise grow until the disk fills (§8.7).

### 8.1 The setting

`max_storage_bytes` is a **database setting**, not a session setting. It is fixed
when an in-memory database is created (`create_memory(opts)`, Rust
`MemoryOptions { max_storage_bytes }`, Go `MemoryOptions.MaxStorageBytes`, TS
`maxStorageBytes`) or when an in-memory database is attached (an option on the in-memory attach source,
Rust `AttachSource::memory().max_storage_bytes(n)`,
[attached-databases.md](attached-databases.md) §4). It can be changed on an open handle with
`set_max_storage_bytes` / `SetMaxStorageBytes` / `setMaxStorageBytes`, which takes
the target database name (`main` or an attachment) for attachments. Every session
on the handle shares it. It is not persisted, not transactional, and not reachable
from SQL. A positive value is the limit in bytes; **zero or negative means
unlimited, which is the default**, for the same reason Q1 has no finite default
(§2): a finite default would reject RAM-sized workloads that run today. This
retires the provisional `memory_limit` create knob in TODO.md and gives it
the `max_*_bytes` name its siblings use.

The same setting limits a **file-backed** database or file attachment (Q4c), over a
different measure: its live pages, not its high-water (§8.7). For a file it is also
an open option (Rust `OpenOptions { max_storage_bytes }`, Go
`OpenOptions.MaxStorageBytes`, TS `maxStorageBytes`), and the create and attach
options accept a file path. Like every handle setting it is not stored in the
file: each handle, and each process sharing the file, enforces the limit it was
given against the one persisted count.

### 8.2 Measure

```
storage_bytes(domain) = page_count × page_size
```

`page_count` is the domain's **logical high-water mark**: meta slots, live pages,
and pages on the free list, everything the byte store holds. The free pages count
because an in-memory store keeps them allocated for reuse. This is the
temp storage ceiling's basis (`max_temp_storage_bytes`, formerly `temp_buffers`), taken over unchanged
([temp-tables.md](temp-tables.md) §7), and it is honest in the same way: it charges
interior nodes, page headers, and space left sparse after deletes, which a
record-byte sum would miss. It is **not** the physical buffer length, which also
includes geometric preallocation slack that is outside the byte contract
([pager.md](pager.md) §7).

Every commit lists the pages it orphans, and the next commit reuses them
([incremental-reclaim.md](incremental-reclaim.md) §10). With no reader pinned behind
the committed version, `page_count` is therefore the largest "live pages plus pages
one commit wrote" the domain has needed. So a limit of B bytes holds B bytes of live
pages less the pages of the largest commit. A pinned reader holds back the pages
listed after its version, and the high-water grows while it stays open. Hosts size
the limit with this in mind, and the public docs must say so. (Until this rule the
stores rebuilt their free list periodically and a limit of B reliably held about
B/2.)

### 8.2.1 The page counts a commit plans

**Pin.** For an in-memory domain, every `54P06` point and every gauge reading
depend on how many pages each commit takes and orphans, and on three counts: the
high-water `page_count`, the reusable free count `F` (the base of the free list),
and the **generations**, one `(version, count)` per commit whose orphans are not yet
reusable. Page ids are not observable here. A core may assign them however it likes,
or keep no pages at all, as long as it computes these counts exactly. The file form
(§8.7) has its own measure, and its ids and bytes are pinned by
[format.md](../fileformat/format.md).

**The empty image.** `create` leaves `page_count = 3`: two meta slots and the
catalog tree's one leaf, which holds the database entry. `F = 0`, and there is no
generation. An in-memory attachment and a session temp domain start from the same
image.

**What a commit takes.** Only a domain the transaction changed commits
([transactions.md](transactions.md) §2.1). An unchanged domain takes no page and is
not checked. A changed domain's commit takes `W` pages:

- every node of its table B+trees and its B-tree and GIN index trees that the
  transaction built by copy-on-write: format.md *Allocation & incremental commit*'s
  dirty pages, which are the path of every record write and every node a split or
  merge produced. A node the new tree shares unchanged with the last committed tree
  takes nothing. Which nodes exist is fixed by format.md *Fan-out*;
- for each such leaf, one fresh overflow chain of `⌈stored_len / C⌉` pages per
  out-of-line value it stores fresh. A kept chain takes nothing (format.md *Large
  values*);
- newly allocated GiST pages on edited paths ([gist.md](gist.md) §4.1).
  An unchanged subtree takes no pages, even after a split elsewhere.
- the catalog tree's nodes the commit built by copy-on-write (format v56,
  [catalog-tree.md](catalog-tree.md) §3.3): the path of every entry it puts or
  deletes, both halves and any new root of a split, as format.md *Catalog* packs the
  entries into leaves, plus one fresh overflow chain per entry body it stores out of
  line. A commit that changes no entry writes no catalog page. A core that never
  encodes the catalog must still count those pages exactly
  (`resource/storage_memory_catalog_split.test`, `resource/storage_memory_catalog_size.test`).

That is all. An in-memory commit defers no interior
(format.md *Deferral* applies only to files). It writes no free-list or manifest
page, and it never lowers the high-water (format.md *Trailing truncation*).

**What a commit orphans.** A changed domain's commit orphans `O` pages: every body
page reachable from the domain's last committed root that its new root does not
reach. They are the nodes of the last committed trees outside the subtrees the new
trees share with them (table, index, GIN and catalog trees), the overflow chains of
the orphaned leaves except the chains a rewritten record kept, and the GiST pages
outside retained subtrees (format.md *Reclamation*). So `R' = R + W − O`, where `R`
counts the body pages reachable from the committed root, shared subtrees once. It
is the `orphaned` term of the file form's per-commit delta (§8.7). A core that keeps
no pages must count `O` exactly, as it counts `W`.

**Merging.** Before a commit plans, the generations its readers no longer need join
`F` (format.md *The watermark*; [transactions.md](transactions.md) §8):

- **main**: every generation whose version is at most the oldest version a live
  reader pins (the committed version when none is pinned);
- **an in-memory attachment**: every generation when the handle has no live reader
  at all, otherwise none (a reader at the handle's current version may still hold
  an older root of the attachment, since an attachment-only commit does not advance
  that version);
- **a session temp domain**: every generation when the session has no open
  streaming cursor, otherwise none.

**Allocation.** The commit takes `t = min(W, F)` pages from the base of the free
list and the rest past the high-water. So `page_count' = page_count + W − t` and
`F' = F − t`. It then appends the generation `(N, O)` for its version `N`. A commit
never reuses its own orphans: they are pages of the still-committed root until the
new root is adopted ([incremental-reclaim.md](incremental-reclaim.md) §10.3).

With no reader pinned behind the committed version, every generation merges before
each plan, so `F = page_count − 2 − R` and

    page_count(N) = max(page_count(N−1), 2 + R(N−1) + W)

**There is no rebuild.** Every dead page is on the list from the commit that
orphaned it, so after each commit

    page_count − 2 − R − F − (pages in generations) = 0

and a reachability walk could find nothing more. The exception is a domain loaded
from an image that carried dead pages no list names (`deserialize` of raw file bytes
written by another writer; an exported image has none). Its first commit also lists
the image's free-list chain and manifest-overflow pages, and it keeps the file
form's backstop: a commit rebuilds the list by the reachability walk, when no
reader pins an older version, once the unlisted dead pages exceed
`compact_min_pages` and `live / leak_den` (format.md *Reclamation*).

**Host compaction** ([api.md](api.md) §2.6) restarts the counts from its
from-scratch image: `page_count = 2 + live pages`, `F = 0`, and no generation.

### 8.3 Admission

> **Status: implemented (Q4a).** The repair exemption, the watermark rule, and the
> multi-root precheck below were refined while building it.

The check runs **once per commit** of an in-memory domain, after the commit has
planned its page allocation (§8.2.1: the pages it takes, from the free list
first, then the high-water mark) and **before any page is written to the store or
the root is published**. The predicted post-commit `page_count` gives the exact
new `storage_bytes`, with no one-commit lag. A plan is admitted when any of these
holds, tried in this order:

1. **It fits:** the domain is unlimited, or the plan does not raise the high-water
   (`page_count(after) ≤ page_count(before)`, so a limit lowered below the current
   size still admits commits that fit in free pages), or
   `page_count(after) × page_size ≤ max_storage_bytes`. The plan already draws on
   every dead page its readers allow (§8.2.1), so there is nothing to compact
   first. While a reader pins an older version (a read session or streaming cursor
   that predates the last commit), the pages listed since stay out of reach, and
   closing the old readers is the remedy. (A forced compaction ran here while the
   stores rebuilt their lists periodically. The dead pages it found are now the
   generations the earlier commits listed.)
2. **The repair exemption:** the commit holds no staged record version (§7.1 — pure
   `DELETE`s and drops, and rows the transaction wrote and deleted again; `UPDATE`,
   upserts, and FK actions that write rows all stage) and rewrites no more catalog pages than the last commit did
   (**from format v56**, [catalog-tree.md](catalog-tree.md) §10.3: and its catalog edits add no entry
   and lengthen no body. The catalog is then a tree that no commit rewrites whole, so a count of
   catalog pages written says nothing. The new clause is stricter: the old one admitted a definition
   that grew inside the catalog's last page). Copy-on-write
   needs fresh pages for a delete's new path *before* the old path is dead, so
   without this rule a database at its limit could never delete its way back. The
   catalog clause keeps empty-object DDL (`CREATE TABLE` with no rows) from growing
   the database through the exemption. Such a commit can leave the domain over its
   limit by the pages it rewrote; the old path is on the free list for the next
   commit. That is bounded guardrail overshoot.

Otherwise the commit fails.

**Failure.** `54P06 storage_limit_exceeded`, "storage of database \"main\" exceeded
the limit of N bytes", naming the domain. Because nothing has been written yet, the
transaction is discarded like a serialization-only commit error, and the handle
stays usable without poisoning ([validated-cow.md](validated-cow.md)). An autocommit
statement commits nothing. A `COMMIT` of an explicit block fails and the
transaction ends rolled back, matching PostgreSQL, where a failed `COMMIT` does not
leave the transaction open. Generations the rejected commit merged before planning
stay merged; that only changed which listed pages are reusable.

**Multi-root commits.** A transaction that also dirties session temp tables or
in-memory attachments packs those domains before main persists. Each only stages
its pages, adopting its accounting and its listed orphans after its root is
committed ([attached-databases.md](attached-databases.md) §5), but a `54P06` raised
while it plans would still follow an earlier domain's pack. So when any such domain is
dirty, **every limited in-memory domain is prechecked before any domain packs a
page**: attachments by name, then
main, each merged and planned as its commit will be (§8.2.1), checked, and its
plan's page assignment discarded; the real commit then re-plans the same allocation. A
rejection in any domain discards the whole transaction like a `ROLLBACK`, temp
changes and session sequence state included, and leaves every other domain's store
untouched.

**Ordering with the other gates.** Cost, `54P05`, and the Q3 end-of-statement check
(§7.3) all run *during or at the end of* the statement, before the commit starts.
So an autocommit write that breaks both budgets reports the earlier of them,
`54P01`/`54P02`/`54P05`, and the commit never runs. `54P06` is only ever reported
by a statement that has otherwise succeeded.

### 8.4 Determinism

`54P06` sits inside the contract, like `54P03` and unlike cache residency. Its trip
point is a pure function of the sequence of operations, because each input is:

- **Page allocation.** How many pages each commit takes and orphans, and how many
  come from the free list, is the pin of §8.2.1. A core that writes pages meets it by running
  format.md's commit without deferral, as the first cores' in-memory stores do.
- **The reclamation schedule.** Every commit lists its own orphans (format.md
  *Reclamation*), so no schedule decides when dead pages return. The one trigger left
  is the leak backstop's, the `16`-page floor and `live / 16`, which an in-memory
  domain meets only if it was loaded from an image that carried leaks (§8.2.1). Both
  are shared data: `[reclamation]` in `spec/cost/schedule.toml` (`compact_min_pages`,
  `leak_den`), codegen'd into every core like the cost schedule. The periodic
  rebuild's `2 × live` trigger (`compact_growth`) is retired from the three cores.
- **The reader watermark.** Which versions are pinned depends on the order of
  commits and pin points, and that order is the deterministic schedule the
  concurrency corpus already uses (CLAUDE.md §7). An in-memory database cannot be
  shared across processes, so no timing-dependent co-residence state enters the
  measure (§8.7).

The limit itself never changes results or cost; it only decides whether a commit
is admitted.

### 8.5 Interaction with Q3 and the scalar allowance

The three gates do not overlap. Q3 bounds what one transaction stages before
commit, per session. Q4 bounds what the database keeps after commit, per database.
The scalar allowance bounds churn within a statement. When a transaction commits,
its staged bytes leave Q3 and its pages arrive in Q4. For an untrusted surface over
an in-memory database, the host sets `max_query_memory_bytes` (per-session work and
staging) and `max_storage_bytes` (what everyone together may store). Neither one
substitutes for the other.

### 8.6 Caches: evict, never fail

Cache residency is unobservable by contract ([pager.md](pager.md) §3/§5): two cores
with different resident sets return identical results and cost. A cache account
therefore **may never produce an error**. If an evictable page could abort a
query, residency, and with it eviction timing, thread scheduling, and CLOCK's hand
position, would become part of the observable surface. So a cache's only response
to pressure is eviction, and `cache_bytes` remains its account. Q4 adds no new
check here. It records what `cache_bytes` does and does not bound, so the docs can
state it accurately:

- **Bounded:** the clean leaf pages in the file-backed pool, at
  `max(1, cache_bytes / page_size)` leaves.
- **Overshoot by live references:** an evicted leaf stays alive while a traversal
  or cursor still references it. This is at most one root→leaf path per active
  traversal plus each open streaming cursor's current leaf: concurrent readers ×
  tree height. It is guardrail overshoot.
- **Not bounded by `cache_bytes`:** the **interior skeleton**, always resident and
  roughly `page_count / fan-out` pages ([pager.md](pager.md) §1), and in-memory
  databases' pinned pool, which caches the committed storage of §8.1 and is
  accounted there. A committed GiST root allows reads one page at a time, with
  temporary storage along a path and a visited set (§5). A writer holds private
  copies of edited paths. The number of copied nodes depends on changes since
  publication. A bulk build or a write touching all leaves can still materialize
  an entire index ([gist.md §4.1](gist.md)).

The handle gains one read-only **deterministic gauge**, `storage_bytes(name)`
(Rust/Go/TS idiomatic spellings, like `resident_leaves`). It reports the measure
the limit checks: §8.2's high-water for in-memory domains and §8.7's live pages for
file-backed ones. It is neither RSS nor the file's length, so a host can watch
growth against its limit before it is hit. Every process using a file sees one
count: the owner's committed meta, which a page client's next transaction reads
through the page service.

### 8.7 The file form

> **Status: implemented (Q4c)** in all three cores, `format_version` 34.

**Why not the high-water.** For a file-backed database, `page_count × page_size` is
not deterministic: it depends on the reader watermark, which can defer free-list
reuse, and under the page service that watermark counts page clients' pins, whose
releases reach the owner asynchronously. (When this measure was chosen, the larger
source was the since-retired shared mode, whose co-resident processes committed
append-only on probe timing; [locking.md](locking.md) §1.) The file form therefore
limits a different measure.

**Measure.**

```
storage_bytes(file) = live_pages × page_size
```

`live_pages` counts the pages reachable from the committed catalog root: the
catalog's pages (a chain through v55; from v56 the nodes of the catalog tree and the
overflow pages of its entries), every node of every table B+tree and B-tree/GIN index tree, every
GiST R-tree page, and every overflow page of a live externalized value. It never
counts the meta slots, free-list pages, commit-manifest pages, or dead pages. It is
a function of the committed trees alone, so it does not depend on free-list reuse,
the reader watermark, other processes, or host compaction (which rewrites the file but
keeps every live page). It answers disk use, the need SQLite's `max_page_count` and
PostgreSQL's `53100 disk_full` answer, but as a deterministic logical count.

The file's length may exceed the measure by dead pages: about the pages the last
commit wrote, since every file commit lists its orphans (format.md *Reclamation*),
and more while a pinned reader (local, or a page client's) or a relaxed batch
defers reuse. Those dead pages are bounded by
the work that wrote them, which `max_cost` and `lifetime_max_cost` meter, not by
this limit. Reclamation resumes once the reader closes, and host compaction returns
them
([api.md](api.md) §2.6).

**Persistence.** The exact count is stored at meta offset 56
([format.md](../fileformat/format.md), `format_version` 34). Every commit advances
it, with or without a limit, including a page client's commit, which the owner
writes. Open reads it without walking the file. A from-scratch image (create, host compaction) records all of
its body pages. Old binaries cannot overlap the rollout: readers accept only the
exact current version.

**The per-commit delta.** A commit computes its count before writing anything:

```
live(after) = live(before) + written − orphaned
```

Each term is exact:

- **`written`** covers all new tree pages, including the catalog and GiST
  pages, and overflow chains written fresh. Free-list and manifest pages
  are planned separately and are outside this count.
- **`orphaned`** covers every B-tree or GiST page that the new snapshot no longer
  references, plus the overflow pages their leaves own. While serializing, the
  commit records `kept`: every clean node and `OnDisk` leaf the dirty region points
  at, and every clean tree root. A persisted node is immutable, so a page in `kept`
  roots a subtree the two snapshots share whole. The commit then walks the previous
  snapshot's trees, skipping shared subtrees and counting every other node. An
  orphaned leaf of a table with variable-width columns also contributes its overflow
  pages, except the chains a rewritten record kept ([large-values.md](large-values.md)
  §15): the commit records each kept chain's first page, and a chain belongs to one
  record per snapshot, so a kept chain's previous referrer is always in an orphaned
  leaf. Each external pointer's stored length gives its chain's page count,
  `⌈len / C⌉`. So the leaf page alone is enough, with no chain walk.

The walk stops at every retained GiST subtree. For B-trees it reads only orphaned leaves
of tables with variable-width columns, which the writer usually just faulted; a
`DROP TABLE` or a full rewrite of such a table reads that table's leaves once. A
count that would go negative means the stored count is wrong: `XX001`.

**Admission.** The check runs once per commit of a file domain, after page
allocation is planned and before any page is written or the commit begins. A plan
is admitted when any of these holds:

1. **It fits:** the domain is unlimited, or the plan does not grow the live count
   (`live(after) ≤ live(before)`, so a limit lowered below the current size still
   admits commits that only rewrite or shrink), or
   `live(after) × page_size ≤ max_storage_bytes`.
2. **The repair exemption** of §8.3: the commit stages no record version and
   rewrites no more catalog pages than the last commit did (from format v56: and its catalog edits
   add no entry and lengthen no body).

There is no forced compaction: reclaiming dead pages cannot lower the measure, and
a delete lowers it at once. Failure is §8.3's: `54P06`, nothing written, the
transaction discarded, and the handle not poisoned (a serialization-only error,
[validated-cow.md](validated-cow.md)). The multi-root precheck of §8.3 covers file
domains too, so a `54P06` in main or in a file attachment discards the whole
transaction before any domain packs a page.

**Determinism.** The trip point is a pure function of the sequence of operations:
the count depends only on the committed trees, and every commit to a file is
serialized by its owner's writer gate. The real-process corpus pins this
independence: one process alone and an owner and a page client alternating commits
trip at the same batch and report the same gauge
(`process/storage_limit.process.toml`).

**Verification.** The Ruby reference ([verify.rb](../fileformat/verify.rb)) checks
that every golden's stored count equals the pages its independent decoder reaches.
Each core can recount every file commit by a reachability walk and fail on a
mismatch; the conformance harnesses turn this on for the whole disk pass.
`mise run conformance:query_memory` compares every record's disk-mode
`storage_bytes` across cores.

### 8.8 Not covered

Q4 leaves these outside every account: the interior skeleton and private GiST nodes of
file-backed databases as resident memory (§8.6; their pages count toward a file's
live pages), a file's dead pages (§8.7), the catalog (proportional to schema size; DDL is
gated by `allow_ddl`), persisted statistics (bounded by the statistics target,
[statistics.md](statistics.md)), host-owned prepared statements and their plan
caches, and per-core representation overhead beyond the logical page bytes. A
core may hold a faulted in-memory leaf as a copy of its store block, which is
bounded overshoot of at most one extra page per resident leaf.

### 8.9 Slices

- **Q4a — committed in-memory storage.** The setting (§8.1), measure, admission,
  and forced compaction (§8.2–§8.3; the forced compaction retired when in-memory
  commits began listing their orphans, [incremental-reclaim.md](incremental-reclaim.md)
  §10), the `54P06` registry entry, the promoted
  compaction constants (§8.4), and the `storage_bytes` gauge (§8.6), in all three
  cores. Corpus: a database-level `# max_storage_bytes: N` directive (applied at
  `create`, in-memory mode only; capability `resource.storage_memory`) and
  `resource/storage_memory.test`, which pins exact trip points, the
  shrink-and-repair exemption, and recovery after a `DELETE`. A
  concurrency-format entry pins the watermark case: a pinned reader holds back the
  pages listed after its version, so a commit is rejected `54P06` and succeeds once
  the reader closes.
  Per-core tests cover the host API: setting on `create`/`attach`, the runtime
  setter, `0A000` on file backings, and multi-root rejection publishing nothing.
  `mise run conformance:query_memory` also records each record's final in-memory
  `storage_bytes` and fails unless all cores agree. That cross-core check is what
  backs the §8.4 claim, the same way peak balances back Q1–Q3.
- **Q4b — documentation only (landed).** Public docs ([resource-limits](../../web/src/routes/docs/api/resource-limits/+page.md))
  describe the cache rules of §8.6 and the B/2–B sizing note of §8.2. No engine
  change.
- **Q4c — the file form (landed).** The live-page measure, its persisted count
  (`format_version` 34, meta offset 56) and exact per-commit delta, admission, the
  file create/open/attach options and setter, and the gauge's file measure (§8.7),
  in all three cores. Corpus: `resource/storage_file.test` (disk pass only;
  capability `resource.storage_file`), which pins exact trip points, admission of
  non-growing commits under a lowered limit, a delete's immediate effect, an index
  build, and GiST pages; the harnesses re-apply main's limit after each disk-mode
  reopen. `process/storage_limit.process.toml` pins the same trip point alone and
  through an owner and a page client. Per-core tests cover the open option, the persisted count across a
  reopen, file attachments and their multi-root rejection, and a reachability
  recount across B-tree, GIN, GiST, overflow, drop, and compaction.
- **Follow-ons:** paging the interior skeleton and bounding the workspace of GiST bulk builds.

## 9. Rollout gates

Each slice lands in all three cores together with: corpus entries pinning exact
`54P05` thresholds for its owners (`# max_query_memory_bytes: N`, capability
`resource.query_memory`), shared size vectors for any new measurement, and
per-core tests for host-API collectors and cursor lifetimes. Documentation states
which owners are covered; `max_query_memory_bytes` must not be described as a
process or heap limit.

`mise run conformance:query_memory` runs the whole corpus with accounting active in
both storage modes, and once more on disk with `work_mem` forced low so every
spill-capable structure spills. Each core records every record's **peak balance**.
Compare it across cores except when cost exhaustion interrupts the statement.
An interrupted prefix has no minimal passing budget. Its scratch peak depends
on which batch was active at the checkpoint. In that case compare the actual
session debit across cores, retaining the peak for diagnostics. The SQLSTATE,
committed storage, admission limits and release checks still apply. See
[cost.md §6](cost.md) and the [exception ledger](../conformance/determinism_exceptions.toml).
