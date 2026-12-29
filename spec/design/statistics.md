# Column statistics and `ANALYZE` — design

> Deterministic, transactional, persisted column-distribution facts collected through SQL and
> consumed by the cross-core physical-plan contract in [estimator.md](estimator.md). Mechanical
> limits live in [../cost/estimator.toml](../cost/estimator.toml); runtime collection cost lives in
> [../cost/schedule.toml](../cost/schedule.toml); the v29 bytes (and the v42 GIN term facts) live in
> [../fileformat/format.md](../fileformat/format.md).

## 1. Surface and PostgreSQL relationship

The implemented surface accepts one table per statement:

```sql
ANALYZE table_name
ANALYZE table_name (column_name [, ...])
```

The target uses ordinary qualified relation resolution: unqualified/main, session-local temporary,
and one named attachment are legal. `ANALYZE t` collects every declared column in ordinal order;
the column-list form collects only the listed columns in authored order. A duplicate column is
`42701`, an unknown column `42703`, an unknown table/database `42P01`, and a built-in catalog
relation target `42809`. An empty column list is syntax error `42601`.

This is a deliberately selected subset of PostgreSQL `ANALYZE`: database-wide and multi-target
forms, `VERBOSE`, `SKIP_LOCKED`, `BUFFER_USAGE_LIMIT`, inheritance/partition modifiers, extended
multi-column statistics, `ALTER COLUMN SET STATISTICS`, and automatic/background analyze are
deferred. No notice/progress rows are emitted. Success is a statement outcome with zero affected
rows.

`ANALYZE` is a transactional write. It is rejected `25006` by a read-only transaction/file, joins
the current explicit transaction when one is open, and otherwise commits atomically. It requires
both `SELECT` on the target user table and `allow_ddl`; this slice does not add PostgreSQL's separate
`MAINTAIN` privilege. A cost or decoding error rolls back every partially collected column fact.

## 2. Snapshot state and staleness

Each visible database snapshot owns an optional `ColumnStatistics` fact per `(table, column
ordinal)`. It is snapshot state beside the table/store maps: a writer clone shares it until changed,
commit publishes it, rollback discards the working replacement, and a reader keeps the facts pinned
with its data snapshot. Temporary-domain facts use the same in-memory shape but are never persisted.

Each fact records the population at collection:

```text
ColumnStatistics {
    analyzed_rows       non-negative i64
    stale               boolean
    null_count          non-negative i64, <= analyzed_rows
    width_sum           saturated non-negative i64
    distinct_count      optional non-negative i64
    sample_rows         non-negative u32, <= min(analyzed_rows, 30_000)
    sample_nonnull_rows non-negative u32, <= sample_rows
    mcv                 <= 100 (value, sample_frequency) entries
    histogram           <= 101 non-NULL bound values
    terms               present only for a term-eligible column (§4.5):
        term_occurrences    saturated non-negative i64
        untracked_term_rows non-negative i64
        entries             <= 100 (term bytes, row_count) entries
}
```

`width_sum` is the sum of canonical comparison-key byte lengths for distribution-eligible values
and ordinary canonical value-body lengths otherwise. NULL contributes zero. `distinct_count` is the
analyzed non-NULL NDV estimate and is absent for a distribution-ineligible type.

For byte-size comparisons the [estimator](estimator.md#112-character-work-after-a-size-filter)
uses the current non-NULL average width as a proxy. The width sum says
nothing about the distribution of UTF-8 continuation bytes, and a
histogram sorted by text value is not a histogram of its length.

`ANALYZE t(cols)` replaces those columns' facts and marks each replacement fresh. Existing facts for
unlisted columns stay untouched. A successful INSERT/UPDATE/DELETE against a table with any facts
retains all facts but marks them stale when it changes rows; the mark is transactional and persisted.
A zero-row disposition preserves the facts and estimator revision. Sequence or other-domain effects
still commit independently (transactions.md §2.1). Each changed target is marked once per statement.
ANALYZE itself advances the
relation's existing estimator-revision token once, so a committed prepared plan cannot retain a
pre-ANALYZE plan. Ordinary DML already advances that token and therefore replans against current row
count plus retained stale facts.

Schema actions follow ordinal/type identity:

- DROP TABLE removes its facts; table rename moves them unchanged.
- A pure table/column rename retains facts.
- ADD COLUMN creates no fact for the new column and retains old ordinals.
- DROP COLUMN or any type/value-rewriting ALTER clears all facts for that table; index/constraint
  changes retain them.
- A collation version-skew makes an affected distribution fact unusable. Opening an older file
  still validates its typed value bytes and structural counts, but cannot revalidate old key order
  with the newly loaded collation bundle; the inert fact remains durable and hidden from planning.
  `upgrade_collations` clears affected facts while rebuilding keys, after which explicit ANALYZE may
  collect replacements. A collation-changing type/value rewrite clears the table's facts directly.

There is no clock age, DML threshold, or automatic refresh. Stale facts may become inaccurate—the
same operational trade PostgreSQL accepts between analyze runs—but remain deterministic.

## 3. Mechanical limits

The canonical constants are:

| fact | value |
|---|---:|
| statistics target | 100 |
| maximum sampled rows per column | 30,000 (`300 × target`, PostgreSQL's default shape) |
| KMV retained distinct hashes | 4,096 |
| MCV entries | 100 |
| histogram bounds | 101 |
| within-bucket interpolation scale `S` | 1,000,000 |
| maximum retained value body and comparison key | 128 bytes each |
| proportional-NDV threshold | strictly greater than `1/10` of analyzed non-NULL rows |
| most-common GIN terms | 100 |
| term lossy-counting bucket width | 10,000 term occurrences |
| maximum retained term | 128 bytes (the retained-value limit) |

These are spec data, not handle settings. In particular `work_mem` cannot change persisted facts or
selected plans. Collection processes columns sequentially, so resident collection memory is bounded
by one column's fixed sample/KMV limits independent of table width, plus the term counter of §4.5,
whose size the lossy-counting bound limits to `O(w · log(L / w))` entries for `L` term occurrences
and bucket width `w`.

## 4. Deterministic collection

For every requested column, scan the complete table in ascending raw storage-key order. The scan is
an execution operation, not planning I/O: it faults ordinary pages and decodes the selected column
through the storage seam. It charges the same `page_read`, `storage_row_read`, overflow-page, and
`value_decompress` units as an ordinary one-column full scan.

Every row also charges `statistics_value × max(1, canonical_width)` before hashing or sample work.
For a distribution-eligible value, `canonical_width` is its order-preserving comparison-key byte
length under the column's effective collation. For an ineligible value it is its ordinary canonical
value-body length. NULL uses one. This new unit bounds full-population hashing/value inspection;
sample sorting is absolutely bounded by 30,000 retained entries.

For each row:

1. increment the exact NULL count, or add the non-NULL canonical width to `width_sum` with i64
   saturation;
2. if the type is distribution-eligible, hash its canonical comparison key into the KMV state;
3. compute the row-sample priority `stats_hash(storage_key)` (§4.0) and retain the lowest 30,000
   `(priority, storage_ordinal)` pairs. `storage_ordinal` is the zero-based position in this scan and
   breaks hash collisions. A retained non-NULL value carries its ordinary value bytes and comparison
   key only when both are at most 128 bytes; otherwise it is an `oversized` sample marker.

4. if the column is term-eligible (§4.5), extract the row's GIN term set and feed it to the term
   counter, charging `statistics_value × max(1, term_bytes)` per term. A NULL row has no terms.

The bounded sample is therefore a pure function of the table's storage-key/value set, not scan
timing, host randomness, map order, or the entropy seam. If the table has at most 30,000 rows, it is
the complete population.

### 4.0 The statistics hash

Both the row-sample priority and the KMV state use one 64-bit hash:

```text
stats_hash(bytes) = mix(FNV-1a-64(bytes))
FNV-1a-64: h = 0xCBF29CE484222325; for each byte b: h = (h ^ b) × 0x100000001B3   (mod 2^64)
mix(z):    z ^= z >> 30; z ×= 0xBF58476D1CE4E5B9; z ^= z >> 27; z ×= 0x94D049BB133111EB; z ^ (z >> 31)
```

`mix` is splitmix64's finalizer, the mixer [../encoding/prng.toml](../encoding/prng.toml) pins. It is
a bijection on 64-bit values, so two inputs collide under `stats_hash` exactly when they collide under
FNV-1a-64, and every exact count below the KMV capacity is unchanged by it. It is required because
both consumers treat the hash as uniform over `[0, 2^64)`, and bare FNV-1a-64 is not uniform over the
short, structured keys that dominate real tables: its final multiply moves an input's last byte
only into the low and middle bits, so the smallest hashes over consecutive integer keys cluster.
Before the mixer, the KMV estimate for 100,000 distinct `i32` values was 16,087 (and 409,568 for
1,000,000), and a 1M-row table with a serial `i64` key drew all 30,000 sample rows from ids
200,000–400,000. With it the same inputs give 101,509, 1,003,344, and about 3,000 sample rows per
100,000-id decile.

### 4.1 Distribution eligibility and canonical equality

NULL/width facts are collected for every current `Type`. NDV/MCV/histogram facts initially require
the column type to have jed's canonical order-preserving key encoding: all key-encodable scalar
types, `range`, and `enum` ([enum.md](enum.md)) — an enum keys by its label's sort key, and its
histogram is a step function (no interpolation inside a bucket, like `text`); a literal probe
against an enum column is the literal's enum value. The effective text collation participates exactly as it does in comparison/index
encoding. `composite`, `array`, `json`, and `jsonb` are initially distribution-ineligible; their
NULL/width facts remain useful and `distinct_count` is NULL in `jed_statistics`.

Canonical comparison-key byte equality defines sample grouping and NDV hashing. This collapses
representations that database equality collapses (for example float signed zero/canonical NaN) and
uses collation equality for text. MCV/histogram values persist through the ordinary typed value
codec, but their comparison keys are regenerated and validated on load. For example, `time(p)`
groups by the stored microsecond value after precision rounding, with `24:00:00` distinct from
`00:00:00` before and after reopen.

### 4.2 KMV NDV

`stats_hash` (§4.0) hashes each non-NULL canonical comparison key. Retain the 4,096 numerically smallest
distinct hashes in ascending order. Equal hashes are one KMV item; a hash collision can affect only
estimate quality, never SQL results, and is deterministic.

- If no more than 4,096 distinct hashes were seen, `distinct_count` is that exact hash count.
- Filling the retained heap does not by itself leave exact counting: duplicates may make the
  non-NULL population larger than 4,096 while only 4,096 hashes have been seen. Remember whether
  any additional distinct hash was observed, including one too large to enter the retained heap.
- Otherwise let `R` be the largest retained hash and `K = 4096`:

```text
ndv = ceil((K - 1) × 2^64 / (R + 1))
ndv = clamp(ndv, K + 1, analyzed_nonnull_rows)
```

The multiply/divide uses an exact 128-bit-or-wider temporary (Rust `u128`, Go standard-library
integer arithmetic, TypeScript `bigint`) and ceiling division. The result is stored as i64.

### 4.3 MCV list

Sort retained, non-NULL, non-oversized sample values by canonical comparison key and group equal
keys. Let `sample_nonnull_rows` include oversized non-NULL markers.

If the sample is the complete table population, contains no oversized non-NULL value, and has at
most 100 groups, every group becomes an MCV entry. Otherwise a group is eligible only when:

```text
sample_frequency >= 2
sample_frequency × analyzed_distinct_count > sample_nonnull_rows
```

That is, it appeared repeatedly and is more common than the analyzed average. Sort eligible groups
by descending sample frequency, then ascending canonical key; retain the first 100. Persist values
in that order with their exact sample frequencies. MCV values are distinct.

### 4.4 Equi-depth histogram

If any sampled non-NULL value is oversized, omit the histogram rather than bias its ordering.
Otherwise remove every sampled row belonging to a selected MCV group, sort the remaining values by
canonical key (duplicates retained), and let the resulting length be `H`.

If `H < 2`, omit the histogram. Otherwise choose `B = min(101, H)` bounds in ordinal order:

```text
rank(i) = floor(i × (H - 1) / (B - 1)), for i in 0...(B - 1)
bound(i) = remaining[rank(i)]
```

Duplicate adjacent bounds are retained: they carry sampled mass and make step-CDF estimates reflect
minor duplicates that were not MCVs. All arithmetic is integer.

### 4.5 GIN term frequencies

A column is **term-eligible** when it has a GIN operator class ([gin.md §3](gin.md)): a `jsonb`
column (`jsonb_ops`), or an array whose element type a GIN index admits (`array_ops`). Eligibility
follows the column type alone; an index need not exist, because the facts also refine the logical
estimate of the predicates the operator class serves (§6). This is PostgreSQL's
`most_common_elems` (collected for every array column by `array_typanalyze.c`) generalized to every
GIN term, including `jsonb_ops`' key and value terms, which PostgreSQL does not collect.

A row's **term set** is exactly the set its GIN entries carry ([gin.md §4](gin.md)): the distinct
element terms of an array, or the distinct `jsonb_ops` terms of a document, as byte strings in
ascending order. An empty array, `{}`, `[]`, and a NULL value have none. Term bytes never depend
on a collation, so a collation change never affects these facts. Let `L` be the total number of
term occurrences — the sum of the rows' term-set sizes over the whole table, saturated at i64.
`term_occurrences` stores `L`; it estimates the GIN index's entry count.

Counting is PostgreSQL's lossy counting (Manku–Motwani) over the **full population** in the scan
order of §4 — rows in ascending storage-key order, each row's terms in ascending byte order —
with bucket width `w = 10,000`. Number the occurrences `1, 2, …`; occurrence `p` lies in bucket
`b = ceil(p / w)`. Keep a table `term → (count, delta)`:

1. A term longer than 128 bytes is **oversized**: it advances `p` but is not tracked.
2. Otherwise, if the term is present, `count += 1`; else insert it with `(1, b - 1)`.
3. After occurrence `p` with `p mod w = 0`, remove every entry with `count + delta <= p / w`. If
   any entry was ever removed, the counter is **pruned**.

Removal is a per-entry predicate, so the result is independent of the table's iteration order.
At the end, order the entries by descending `count`, then ascending term bytes; the first 100 are
the persisted **term list**, each with `row_count = count` (a lower bound on the rows containing
the term, short by at most `delta`). Then

```text
untracked_term_rows = max(
    count of the 101st entry, if there is one,
    ceil(L / w), if the counter was pruned,
    1, if any term was oversized
)   (0 when none applies)
```

estimates the row count of any term not on the list: a term removed from the table had a count of
at most `ceil(L / w)` when it was last removed, and a term past the 100th is counted no higher than
the 101st entry. `untracked_term_rows = 0` means the list is **complete**: every term in the table
is on it with its exact row count.

## 5. Applying fresh or stale facts

Let `N` be the current exact table row count. If `analyzed_rows == 0`, distribution fractions are
unusable for a later non-empty table and the existing no-statistics fallback applies. Otherwise:

```text
current_null    = scale_ceil(N, null_count / analyzed_rows)
current_null    = min(current_null, N)
current_nonnull = N - current_null
```

Every MCV frequency scales as `scale_ceil(N, sample_frequency / sample_rows)`, folded in stored MCV
order and capped so the cumulative MCV population never exceeds `current_nonnull`. Histogram mass is
the remaining non-NULL population.

NDV uses PostgreSQL's fixed/proportional convention over the analyzed non-NULL population `A`:

```text
if distinct_count × 10 > A:
    current_ndv = scale_ceil(current_nonnull, distinct_count / A)
else:
    current_ndv = distinct_count
current_ndv = min(current_ndv, current_nonnull)
```

Thus an enum-like five-value column stays near five while a key-like column grows/shrinks with the
table. `stale` does not change these formulas; it prevents absence observations from becoming
structural proofs. A fresh complete-population MCV list may estimate an absent literal as zero. A
stale or sampled list uses at least one row for a positive residual population.

Average width is `ceil(width_sum / analyzed_nonnull_rows)` and does not row-count-scale. It replaces
`default_variable_key_bytes` where the estimator prices variable-width hash keys.

GIN term facts scale the same way, against `analyzed_rows` (a NULL row contains no term):

```text
term_rows(t)  = min(scale_ceil(N, row_count(t) / analyzed_rows), current_nonnull)  for a listed t
term_rows(t)  = 0                                       for an unlisted t, complete fresh list
term_rows(t)  = max(1, min(scale_ceil(N, ceil(untracked_term_rows / 2) / analyzed_rows),
                           current_nonnull))            for any other unlisted t
total_entries = scale_ceil(N, term_occurrences / analyzed_rows)
```

Half the untracked bound is PostgreSQL's `minfreq / 2` default for an element missing from
`most_common_elems`. Only a fresh complete list proves a term absent; a stale complete list gives an
unlisted term one row, like the MCV rule above.

## 6. Selectivity rules

Facts apply only when the resolved operand is a bare column of the owning base relation and the
literal is plan-time known/coercible to that exact column type. A bound parameter is plan-time known
in its execution's custom plan ([estimator.md §6.1](estimator.md)). Otherwise §7's structural
fallback remains authoritative.

- `IS NULL` / `IS NOT NULL`: `current_null` and its complement.
- Literal equality: a matching MCV's scaled rows; otherwise divide non-MCV non-NULL rows by
  `max(1, current_ndv - mcv_count)`. A fresh complete MCV may prove zero; stale/sample facts do not.
- Unbound parameter equality: `ceil(current_nonnull / max(1, current_ndv))`; it is statistics-aware
  but never bucket/value-aware.
- `<>`, NOT, and NOT IN complements subtract from `current_nonnull`, not `N`, preserving SQL 3VL.
- `IN`: de-duplicate known literals canonically, fold equality estimates in authored order, and cap
  at `current_nonnull`. A known NULL contributes no TRUE rows.
- `col = ANY(array)` with an element type exactly the column's, or a promoted integer/decimal or
  float one
  ([cost.md §3](cost.md) "OR / IN-list"): the `IN` rule over the array's estimator elements
  ([estimator.md §7](estimator.md)) — each distinct known element by statistics key adds its
  equality rows, a NULL element adds none, an element of unknown value adds the unbound-parameter
  equality rows, capped at `current_nonnull`. A promoted element is converted to the column's type
  first; one no column value can equal adds none, and does not count as a NULL element.
- `col <> ALL(array)` over the same arrays: `current_nonnull` minus the `= ANY` rows, or zero when
  the array is NULL or holds a known NULL element (`<> ALL` is then never TRUE).
- Inequality: add scaled MCV rows satisfying the operator. The histogram's share of the residual
  (non-MCV, non-NULL) mass is `scale_ceil(residual, cdf(v, op) / ((bound_count - 1) × S))`, capped
  to the residual, with `cdf` of §6.2. With no histogram the residual takes the shared inequality
  default. `>`/`>=` are the non-NULL complements of `<=`/`<`.
- A paired range/BETWEEN computes `max(0, cdf(upper, upper_op) - cdf(lower, lower_complement))` once
  over the same denominator, plus MCVs inside the interval; it does not multiply two independent
  inequalities. The lower bound's complement is `<=` for `>` and `<` for `>=`.
- **An integer outside the column type's range** (an `i16` or `i32` column compared with a wider
  value, literal or bound) is greater than every stored value when above the range and less than
  every one when below it. No MCV, histogram or shared default is read, and staleness does not
  matter, because the column cannot hold the value: `=` admits zero rows and `<>` `current_nonnull`;
  `<`/`<=` admit `current_nonnull` above the range and zero below it, and `>`/`>=` the opposite. An
  `IN` or `= ANY` element adds none and is not a NULL element, so `NOT IN` and `<> ALL` ignore it.
  In a paired range the estimate is the smaller of the two one-sided estimates, so a bound that
  admits everything leaves the other one's estimate and a bound that admits nothing gives zero. The
  rule is the same for WHERE and access estimates. The value never enters the key encoder, which
  keeps only the type's low bytes. One case does not see it: the value-blind parameter equality of
  [estimator.md §6.1](estimator.md) assumes the bound value fits.
- A key's scan-bound terms (an ordered or PK bound's trailing range, an interval disjunct, a clip, a
  tuple member) may hold several bounds on one side, such as `k > 5 AND k > 9`. The first equality
  decides the estimate if there is one. Otherwise each side is first reduced to one term, and the
  one-sided or paired rule above applies to what is left:
  - a side with a single term is that term;
  - a term known to be NULL is chosen before any other;
  - otherwise it is the tightest term with a probe, compared by statistics key: the greatest key
    for a lower bound and the least for an upper bound, a strict operator before its inclusive form
    on equal keys, and the first in source order on a full tie;
  - an integer outside the column type's range is above or below every key (previous rule): it is the
    tightest term when it admits nothing, and is passed over when it admits everything;
  - a term with no probe (an unbound parameter, an outer or sibling column, a value of another
    family) is passed over;
  - when no term is left, it is the first term with no probe, or else the side's first.

  So among terms with a probe, neither a redundant bound nor their order changes the access estimate,
  and a bound that every value of the column's type satisfies by being out of range never does.
  PostgreSQL likewise keeps the more restrictive of two similar clauses (`addRangeClause`). This
  reduction applies to the access predicate only: the WHERE's output estimate pairs each comparison
  with the first unused opposite one and folds the rest as independent conjuncts
  ([estimator.md §7.1](estimator.md)).
- Bare boolean uses its TRUE MCV when present, otherwise NDV average.
- For a positive case-sensitive LIKE on a bare column and a literal with
  one final percent and no other wildcards or escapes, use the non-NULL
  fraction if both text histogram endpoints start with that prefix and
  there are no MCVs. In byte order the matching set is contiguous. This
  is an estimate only, and the executor still checks every predicate.
  Other pattern, regex and opaque predicates retain shared defaults.

Every rule above except `IS NULL` / `IS NOT NULL` reads MCV, NDV, or histogram facts, which only a
distribution-eligible column has (§4.1). Over any other column — an array, `jsonb`, or composite —
an equality, `IN`, `OR` of equalities, inequality, or their complement keeps the structural rule of
[estimator.md §7](estimator.md) even when the column has fresh facts; only its NULL facts and, for a term-eligible column, the GIN
rules of §6.1 apply.

AND still folds source order and OR remains the deterministic disjoint-union upper bound.
The planner combines these marginal facts with estimated input populations for filtered
equijoins and with MCV frequencies and projected text bounds for grouping
([estimator.md §7.3](estimator.md#73-filtered-joins-and-joint-grouping-estimates)).
No joint distribution is collected. Neither overlap nor independence is a semantic proof.

### 6.1 GIN predicates

For term lookup, a direct scalar cast of a parameter (including an element of a
one-dimensional `ARRAY[...]`) can expose the binding. With term facts present,
probe the parameter through the custom-plan frame. Use its bound value only
when it already fits the scalar target exactly under [gin.md §4.6](gin.md)
(including NULL and integer range checks). A length, precision or temporal
modifier, a registered conversion or a host target disqualifies the cast.
This rule applies to both logical selectivity and index pricing. Never run a
conversion for this proof, peel nested conversions or remove the runtime cast.
If any element is unknown, keep the structural estimate for the operand.

A GIN-served predicate over a bare term-eligible column with facts — the conjunct shapes a GIN
index accelerates ([gin.md §1/§2.1](gin.md): `col @> Q`, `col && Q`, `c = ANY(col)`, `col ? k`,
`col ?| K`, `col ?& K`, `jsonb` `col @> Q` / `Q <@ col`, and the jsonpath `col @? P` / `col @@ P`
of [gin.md §2.2](gin.md)) — whose query operand is a plan-time
literal extracts the query's terms exactly as the gather would ([gin.md §6](gin.md)), including the
element-type conversion of `c`. Array `=` keeps the structural equality estimate as a logical leaf;
only its GIN candidate uses the terms (below). Then:

- **Provably empty** (a NULL operand, an unmatchable element, `?|` with no non-NULL key): zero rows.
- **Full-scan fallback** (`@> '{}'`, `?&` with no non-NULL key): no posting estimate.
  For built-in array containment with a known empty array, every non-NULL array
  qualifies, so use the current non-NULL population for logical selectivity
  when term facts are present. This does not apply to SQL NULL or JSON.
  Otherwise §7 of [estimator.md](estimator.md) applies.
- **The empty item** (`col <@ Q`, and array `=`'s candidate for `col = '{}'`): no term estimate,
  since the facts count no empty arrays (an empty array has no term); §7 of
  [estimator.md](estimator.md) applies. (`Q <@ col` is `col @> Q` and takes the ALL rule.)
- **ALL** (`@>`, `= ANY`, `?`, `?&`, and array `=`'s candidate): order the distinct terms by
  ascending `term_rows`, then ascending bytes. With `r1` the first, fold the rest under independence:

  ```text
  rows = r1;  entries = r1
  for each later term t:  entries += rows;  rows = scale_ceil(rows, term_rows(t) / N)
  ```

  `entries` models the skip-scan ([gin.md §6.2](gin.md)): the rarest posting list is read whole,
  and each later term is probed at no more than the surviving candidates.
- **ANY** (`&&`, `?|`): `rows = min(current_nonnull, Σ term_rows)` and `entries = Σ term_rows`, both
  saturating — the disjoint-union upper bound of §7.1 of [estimator.md](estimator.md).
- **A term tree** (`@?` / `@@`, [gin.md §2.2](gin.md)): ALL is an AND node of terms and ANY an OR
  node, and a tree estimates recursively by the same rules. An OR sums its leaves' and children's
  rows and entries (rows capped at `current_nonnull`). An AND folds its leaves as ALL above (with no
  leaf it starts from its first child's estimate), then each further child in order adds its
  `entries` and scales `rows` by its `rows / N`.

The predicate's logical selectivity is `rows / N`. A GIN candidate over the same column uses `rows`
as its scan rows, `entries` as its `gin_entry` estimate, and
`clamp(scale_ceil(index_nodes, entries / max(1, T)), index_height, index_nodes)` index pages
(zero when `entries` is zero), in place of the access-method default. `T` is the bound column's
`total_entries` for a single-column index; a multi-column index's entries span every key column
([gin.md §4.4](gin.md)), so its `T` is the saturating sum of each key column's `total_entries`, a key
column without term facts contributing zero. A disjunctive bound ([gin.md §6.3](gin.md)) sums its
arms' `rows` and `entries` (rows capped at `current_nonnull`; a multi-arm bound over several columns
caps at the sum of their `current_nonnull`, then at `N`), prices each index's pages from its own
arms' entries, sums the pages, and keeps the structural default when any arm has no term estimate. A
combined multi-column bound ([gin.md §4.4](gin.md)) folds its key columns' estimates in key order
like an AND node above and keeps the structural default when any column has none. An unbound parameter or a sibling-column
operand keeps the structural `matching` default; a bound parameter is a literal in its custom plan
([estimator.md §6.1](estimator.md)).

An equality join between two bare distribution-eligible columns with facts on both sides uses:

```text
ceil(left_nonnull × right_nonnull / max(left_ndv, right_ndv))
```

with saturation. [Filtered inputs](estimator.md#73-filtered-joins-and-joint-grouping-estimates)
can narrow that domain. [Repeated index probes](estimator.md#population-estimates-for-repeated-equality-probes)
apply the fractions to the full series and distinguish scanned entries from
survivors of the inner filter. Neither rule identifies the key selected by
a predicate on a different column. MCV-to-MCV join skew is deferred. Each analyzed grouping
column contributes `current_ndv + (current_null > 0 ? 1 : 0)` to the
product in [estimator.md §7](estimator.md#7-base-cardinality). DISTINCT
aggregate arguments omit the NULL bucket. Retain usable statistics
alongside unknown keys. The [payload estimates](estimator.md#111-payload-and-array-estimates)
use the average non-NULL width and array term occurrences. Multi-column
dependency statistics are deferred.

### 6.2 Histogram position

`cdf(v, op)` places a probe `v` among the `B = bound_count` stored bounds `bound(0..B-1)`, in units
of `1 / ((B - 1) × S)` of the histogram mass, where `S` is the interpolation scale of §3. With
`below` the number of bounds whose comparison key is less than `v`'s and `through` the number whose
key is at most `v`'s:

```text
step(v, <)  = below   × S
step(v, <=) = through × S
```

That step function is the rule for every type without a numeric distance (text, bytea, uuid,
boolean, interval, floats, ranges). It cannot tell where in a bucket a value falls: one bucket holds
`1 / (B - 1)` of the histogram mass, so a range strictly inside one bucket estimates to zero, and a
one-sided bound is placed at its bucket's upper edge.

The **interpolating types** — those whose layout class is `numeric` in
`spec/types/layout_classes.toml` (the integer classes and decimal: today `i16`, `i32`, `i64`,
`date`, `time`, `timestamp`, `timestamptz` and `decimal`) — treat each bucket as uniform over its numeric interval, PostgreSQL's
`ineq_histogram_selectivity` with exact integer arithmetic in place of its `double` conversion:

```text
if below < through:              -- v equals bound(below) .. bound(through - 1)
    cdf(v, <)  = below × S
    cdf(v, <=) = (through - 1) × S
elif below = 0:          cdf = 0
elif below = B:          cdf = (B - 1) × S
else:                            -- lo = bound(below - 1) < v < hi = bound(below)
    cdf = (below - 1) × S + floor(S × (v - lo) / (hi - lo))
```

A run of equal bounds keeps the mass it sampled: `<` stops before the run and `<=` passes through it.
A probe below the first bound or above the last has no histogram mass on that side.

The distance is exact. Integers, `date` (days), `time` and the timestamps (microseconds) take their stored
`i64` value, so `v - lo` and `hi - lo` are below `2^64` and the product below `2^84`; cores use a
128-bit or wider temporary (Rust `i128`, Go `math/big`, TypeScript `bigint`). The `±infinity`
sentinels are the type's extreme integers and need no special case: a bucket ending at one is wide,
so a finite probe in it sits near its finite end. A `decimal` takes the exact decimal differences
`d = v - lo` and `w = hi - lo` and computes `floor(S × d / w)` without rounding, as
`(S × d - (S × d) mod w) / w`. Because `lo < v < hi`, the quotient is in `[0, S)`.

`S` is fixed spec data, so estimates are identical in every core and do not depend on the bucket
width's magnitude. One unit of `S` is a millionth of one bucket, well below a row for any table the
estimator sees.

## 7. Persistence — format version 29 (GIN terms: v42)

Persistent statistics are ordinary kind-tagged catalog entries after the table-entry group. A
single catalog entry must still fit one page. `entry_kind = 4` has a `stats_kind` subtag. (Format
v56, [catalog-tree.md](catalog-tree.md): they are group `6` of the catalog tree, keyed by table name,
column ordinal, `stats_kind` and item ordinal, which the body then omits; a commit that changes one
column's statistics writes the leaves holding them, not the catalog.)

- `0` summary: table name, column ordinal, flags (`stale`, distribution eligibility), analyzed/null/
  width/NDV counts, sample counts, and declared MCV/histogram entry counts;
- `1` MCV: table name, column ordinal, MCV ordinal, sample frequency, and one typed non-NULL value;
- `2` histogram: table name, column ordinal, bound ordinal, and one typed non-NULL value;
- `3` term (v42): table name, column ordinal, term ordinal, row count, and the term's bytes.

Since v42 a summary's flags carry a `term_eligible` bit, and a term-eligible summary also records
`term_occurrences`, `untracked_term_rows`, and its declared term count. Term bytes are at most 128,
so a term entry fits the minimum page as an MCV entry does.

The 128-byte retained-value limit plus 63-byte identifier limit guarantees each value entry fits the
minimum 256-byte page payload. Entries sort by `(table name bytes, column ordinal, stats_kind,
ordinal)`. On load, summaries must be unique; referenced tables/ordinals must exist; counts and
ordinals must be exact/contiguous; MCV values must be distinct and in canonical frequency/key order;
histogram bounds must be nondecreasing; every value must decode under the column type and satisfy
the size/type gates; terms must be distinct, nonempty, at most 128 bytes, and in descending
row-count / ascending byte order, with each row count in `1..=analyzed_rows - null_count`; the
`term_eligible` bit must equal the column's eligibility. Any violation is `XX001`.

Check the length of the encoded value before decoding and require byte equality
with its canonical re-encoding. The original length then proves the body size,
so the loader need only encode once. The comparison key has its own size check.

Files without statistics still move to v29 by the exact-version clean break (version bytes/meta
CRC). No new page type, meta root, value codec, table B+tree, or planning-time leaf read is added.

## 8. Introspection

A virtual generated column is never analyzed — `ANALYZE` skips it, named or not, as PostgreSQL's does
— so it has no row here ([generated-columns.md §8](generated-columns.md)).

The read-only computed relation follows [introspection.md](introspection.md)'s ordinary model:

```text
jed_statistics(
    table_name       text NOT NULL,
    column_name      text NOT NULL,
    analyzed_rows    i64 NOT NULL,
    is_stale         boolean NOT NULL,
    null_count       i64 NOT NULL,
    distinct_count   i64,
    sample_rows      i64 NOT NULL,
    average_width    i64,
    mcv_count        i32 NOT NULL,
    histogram_count  i32 NOT NULL,
    term_count       i32
)
```

`term_count` is the persisted term-list length for a term-eligible column (§4.5) and NULL
otherwise.

One row exists per collected column, ordered internally by table name (byte order) then column ordinal.
It charges one `generated_row` at the source, no page/storage row units, is independently SELECT-
gated as `jed_statistics`, and scopes through `main`/`temp`/attachments like the other catalog
relations. Typed MCV/histogram arrays stay internal in the current surface.

## 9. Conformance obligations

- Shared SQL corpus: surface/errors, selective column replacement, stale retention/scaling,
  transaction rollback, temp/attachment scope, `jed_statistics`, EXPLAIN plan/estimate flips at
  equal row counts, actual costs, and NoREC equivalence.
- Per-core tests: exact collection/KMV/MCV/histogram vectors, prepared-cache fresh-vs-hit parity,
  corruption rejection, host privilege/read-only classification, and statement rollback under a
  cost ceiling.
- File format: v29 golden isolating fresh and stale stats plus cross-core/Ruby byte identity; a v42
  golden pinning array and `jsonb` term facts, including a truncated list.
- Benchmarks: uniform and skewed distributions before/after ANALYZE with identical checksums.

PostgreSQL is the SQL-result/surface oracle for the supported command form. The deterministic sample,
integer estimator (including §6.2's interpolation), `jed_statistics`, persisted stale bit, and plan
choices are jed-owned contracts.
