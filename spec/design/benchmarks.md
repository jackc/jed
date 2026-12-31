# Benchmarks — cross-core and cross-engine wall-clock measurement

Status: v2 landed (corpus format, setup tool, harnesses in all three
cores). Grown since with `cte_materialized`, `lateral_top_n_per_group`, the GIN-bounded-scan
benchmarks (`gin_contains` / `gin_overlaps` / `gin_member` / `gin_array_eq` / `gin_delete`)
over a dedicated `gin` dataset (§4), the regex + window benchmarks, and the **concurrent-reader
throughput** benchmarks (the `concurrent_read` kind, §8.1). Rule-based access-path work is pinned by
scratch workloads including `composite_pk_lookup`, `interval_set_pk`, `any_array_pk` (`key =
ANY(array)` point sets) with `any_array_pk_promoted` (a correlated `integer[]` against a `bigint` key),
`any_array_pk_param` / `composite_pk_any_param` (a bound `bigint[]` parameter), `any_or_leaf_pk`,
`subquery_in_pk`, `subquery_in_float_pk` (double precision picks against a real key),
`nested_with_scalar_subquery` (one independent aggregate inside a nested `WITH` body),
`inl_any_array`, `inl_tuple_set`, `index_tuple_text`,
`composite_pk_any` (composite-PK tuple sets), `index_tuple_any` (multi-column index tuple sets), and `bounded_index_limit`; P6b adds `order_only_index_limit` and `gist_range_select` while reusing
`gin_contains` and `interval_set_pk` for its cross-method matrix. `join_inl_topn` covers the
combined join rule, while P7 adds the reversed-source-order
`join_reverse_inl` / `join_reverse_nested_fallback` pair alongside `gin_inl` and the
`gist_inl` / `gist_inl_nested_fallback` pair for opclass sibling bounds, the
`gist_partial_select` / `gist_multicol_select` pairs (each with a `_fallback` lane) for partial and
multi-column GiST reads, and the
`hash_join_equijoin` / `hash_join_nested_fallback` pair. `order_by_limit`
is the permanent blocking-sort top-k lane: one million fixed
rows, K=100, cross-engine checksum equality, and the scan-dominated timing/memory payoff. This document is the
canonical record for the `bench/` subsystem.

### Grouping on byte bodies

For the [direct grouping lane](memory.md#54-lanes), run
`mise run bench:run uuid_group_by,bytea_group_by,byte_key_group_mixed --limited --memory-mib 512 --time-ms 100`.
The first two controls reduce 100,000 rows to 1,000 groups each.
The third uses nullable fixed and variable keys together, a filter, COUNT
of a key and an integer SUM. Check first occurrences and NULL groups
separately in the corpus. Record native profiles outside timed calls.

### Long stored text

Compare `text_group_by` (5,000 distinct values of 1,000–16,000 characters)
with `text_group_filtered` (predicate and grouping on the same body),
`text_group_repeated` (32 groups including NULL) and
`text_group_shared_ends` (1,024 equal-length keys differing only in
the middle). The latter two generate 4,096 rows in scratch tables.
Check the inner group's cardinality and the full UTF-8 hash charges
with native profiles. Run `text_scan`, `text_point_read`, `text_distinct`
and `text_union` alongside them to separate improvements in
[shared decoding](../fileformat/lz4.md#3-the-decoder) from grouping.

For [long text DISTINCT](large-values.md#18-distinct-on-long-text), compare
`text_distinct` with `text_count_distinct` (aggregate membership),
`text_distinct_filtered` (the predicate also reads the key) and
`text_distinct_ordered` (return a slice of the surviving bodies). Use
`text_distinct_repeated` and `text_distinct_shared_ends` on the same
generated keys as grouping to distinguish duplicate checks from false
matches on a partial key. Check short keys and mixed tuples with
`control_distinct_text`, `control_count_distinct_text` and
`control_distinct_tuple`.

To measure [repeated reads of a large value](large-values.md#19-sharing-a-resolved-body-within-one-record),
compare `text_scan` with `text_lengths` (two computed operands),
`text_extrema` (two direct operands and a computed one) and
`text_extrema_filtered` (a predicate on that same slot). Use
`text_group_filtered` to check predicate and grouping reuse. Count
physical block decodes and overflow reads separately from the logical
scan charges. Check point reads and single-use scans for overhead.
Compare `text_octets` with `text_scan` to distinguish reading byte lengths
from counting Unicode characters. The `text_octets_filter`, `text_octets_group`
and `text_octets_project` cases exercise the same metadata in other consumers.
`binary_lengths` combines three length functions with NULLs. These
[metadata reads](large-values.md#20-reads-from-stored-metadata) can bypass
decoding. Keep `text_lengths` as a mixed read that needs the real contents.
`text_octets_then_length` needs the body only for rows passing the size filter.

The `text` dataset has an ASCII alphabet. For [character counts](large-values.md#21-character-counts-on-stored-text),
also use `text_chars_ascii`, `text_chars_unicode` and `text_chars_tail`.
They have equal byte lengths and exercise long overlapping matches,
multibyte characters throughout, and a supplementary code point among
the final literals. `text_chars_inline` measures overhead for short
nullable strings. Keep `text_extrema` as a control for sharing a body
with aggregates that need the full text.

Use `text_chars_mixed` for a repeated multilingual fragment with an
independent prefix and suffix. `text_chars_varied` varies the text
between multibyte characters. Compare `text_chars_analyzed` with
`text_octets_then_length` to exercise [width estimates](estimator.md#112-character-work-after-a-size-filter)
with and without statistics. Check actual and estimated units separately.
The presence of an LZ4 run is an execution detail.

Use `text_chars_runs` to measure a block with two distinct repeated
regions. Its longer period starts with U+FEFF, which counts as data.
`text_chars_split` exercises the full validation fallback. The two
leading characters of successive fragments share only their UTF-8
continuation byte, so the match starts inside a character.

For length predicates, pair `text_octets_filter` with `text_octets_bound`
(variable threshold on the left), `text_octets_range` (two comparisons)
and `text_octets_reject` (no survivors). Compare `text_octets_filter_group`
with the plain count to measure the remaining cost of grouping.
`text_octets_inline` exercises short UTF-8 strings, including NULLs and
empty strings. `binary_length_filter` compares bytes and bits in the
same conjunction. Check filter and scan costs separately in native
profiles. Keep integer and ordinary text predicates as controls.

### Projections and subqueries

`mise run bench:projection_pairs` compares each direct aggregate with a
derived table, an inline CTE, a chain of renamed projections, a materialized
CTE and a projection over a materialized reader. The chain narrows the
selection in two stages. Also move a checked addition from the producer
to the aggregate operand. Include the narrow integer control, exact totals,
whole-table and grouped folds, mixed consumers and all-NULL inputs.
Exercise both a scattered selection and groups with the same low eight
key bits. Keep the group count and both filter cardinalities unchanged.

Hold the 4,096-row fixture and output fixed within each family. Check
answers across forms and cores, and compare plans, cardinalities and
charges across cores for the same SQL. Each logical projection and CTE
scan keeps its charge. Collect native paths separately from timed runs.
A fused window counts the positions entering its first stage. A separate
fold counts positions supplied by its producer. Neither needs materialized
aggregate input rows, even when the CTE itself owns a result.

Compare repeated aliases on either side of a materialization boundary
and independent consumers of one CTE. For a sparse reader, extend the
fixture to 4,157 rows. Seal 3,118 positions, then select 258 rows in
four groups. The final partial block contributes to the answer.
Also compare a shared producer with two simultaneously live producers
of different widths. Count each producer's rows and each reader's input.
The wide family projects eight arithmetic expressions over the same
grouped sum. It exercises resolution and planning of repeated expressions
as well as plan reuse, with the same source and selection as the narrow
projections. Report it separately when comparing against earlier runs.
Run with `JED_BENCH_ALLOCS=1` to include Go's allocated bytes and
allocation counts per operation. The driver reads counters outside the
timed loop. The counts include the driver and are separate from the
logical query-memory account.

#### Aggregate combinations

Keep the following cross product in `bench:projection_pairs`. Run every
cell grouped and ungrouped, on each core under both cost ceilings. Use
the nullable integer fixture from `bench:kernel_pairs`. A second CTE
case reads through a projection after materialization.

| Inputs | Direct | Derived | Inline CTE | Chain | Materialized | CTE reader |
|---|---|---|---|---|---|---|
| SUM and COUNT | batch | batch | batch | batch | batch | batch |
| SUM and filtered COUNT | batch | batch | batch | batch | batch | batch |
| SUM of SQL arithmetic | batch | batch | batch | batch | batch | batch |
| SUM of typed callback | batch | batch | batch | batch | batch | batch |
| Filtered SUM of SQL arithmetic | batch | batch | batch | batch | batch | batch |
| Filtered SUM of typed callback | batch | batch | batch | batch | batch | batch |

Keep an unfiltered count alongside each product. The SQL and callback
forms multiply the same value by three. Compare their answers and, for
this equal-charge pair, logical profiles on the same source. Require
2,048 logical input rows, 32 groups or one whole-table result, and
the complete aggregate input on a typed or packed path. Reject row
fallback and materialization of aggregate input rows. Check the
materialized producer independently. A timing improvement alone cannot
establish that the [consumer](layout-classes.md#common-aggregate-consumer)
works across sources.

Cross the same six sources with the following pairs. Use both grouped
and whole-table folds except for the two pairs with multiple keys.
Reverse the projected columns below the second predicate in the chain
and reader. This adds 168 cases to the 140 existing projections on
each core.

| Input variation | SQL operand | Callback operand | Sibling |
|---|---|---|---|
| Unused projected f32 | `v*3` | `lane_scale(v,3)` | COUNT(*) |
| Presence of f32 | `v*3` | `lane_scale(v,3)` | COUNT(x) |
| f32 and f64 | `x::f64/y` | `lane_ratio(x,y)` | COUNT(*) |
| Same ratio filtered on k | `x::f64/y` | `lane_ratio(x,y)` | COUNT(*) |
| Narrow host input | `-k` | `lane_ord(short_key)` | COUNT(*) |
| Two independent layouts | product and ratio | both callbacks | COUNT(*) |
| Group by k and nullable w | `v*3` | `lane_scale(v,3)` | COUNT(*) |
| Same keys and three layouts | product, filtered ratio and negation | all three callbacks | COUNT(x) |

Require the same path and cardinality checks as above, with 448 groups
for the two-key fixture. Compare answers within each pair across all
sources. Compare plans and charges across cores for each statement.
SQL casts, negation and registered calls can have different costs.
Keep the profile equality check between spellings for the product pairs.

Forward an unused variable-width host label beside k and v through
all five projections. A direct scan has no forwarding stage. Run the
SQL product and callback product grouped and ungrouped. These 20
controls distinguish backwards demand through an inline projection
from the obligation to retain every column of an owned result.

Exercise the [owned host columns](go-typed-execution.md#owned-host-columns)
in 34 additional cases. Include NULL, empty, multibyte and non-UTF-8
values. Check both materialized forms with the following consumers.

- Count two host columns or two aliases of one column alongside each
  grouped and ungrouped product. Duplicate the slot before the fence
  in one form and afterwards in the other. Leave a third alias unused
  in the reader projection to check the consumer mask (16).
- Group by each host column, checking 34 label groups and four binary
  groups by their counts and key sums (4).
- Combine the product and both presence counts with a floating-point
  ratio. Run this whole, grouped by integer and grouped by both host
  columns together (136 groups), using both spellings (12).
- Read one producer from four independent scalar subqueries, one
  each for the product, the two presence counts and COUNT(*) (2).

These 362 cases also serve as controls for mixing host columns with
text and fixed decimals. Add 37 pairs of materialized cases. Each
pair compares a SQL product with the equivalent callback.

- Count a host label and text, then a binary host column and decimal.
  Repeat with all four columns, with all four ignored, with duplicate
  and unused aliases, and with an exact decimal SUM alongside the counts.
  Run each grouped by integer and ungrouped on both materialized forms (48).
- Use all four counts and group by text, by decimal, and by a tuple of
  binary host, text and decimal. Check 7, 10 and 95 groups respectively
  on both materialized forms (12).
- Read a shared result six times with independent demand for the
  product, each of the four counts and COUNT(*) (2).
- Combine the product with a real ratio, both decimal sums (including
  a 16-byte decimal slot) and counts of the text and host columns.
  Run both materialized forms ungrouped, grouped by integer and grouped
  by the same mixed tuple (12).

Also compare text and decimal MIN and MAX alongside both host counts
and COUNT(*). Use both materialized forms, grouped by integer and
ungrouped (4). This makes 440 cases per core. Require the same complete
batch input, profile and result checks. Reject row or column projections of the
owned inputs, allowing the final scalar results. Scalar subplans
are absent from the outer tree, so check their combined input counts.

#### Expression and source combinations

Define each aggregate list once. Cross it with the applicable sources
in `scripts/lib/bench_aggregate_inputs.rb` before extending a producer
or a consumer. A new producer must supply columns to existing expressions
and transitions. A new expression must work on the existing sources
that can supply its inputs. Keep the original 440 cases and add these
260 cases for a total of 700 per core.

- Direct, derived, inline CTE and materialized inputs carry an integer,
  nullable value, host label, text and decimal. Compare SQL multiplication
  and a scalar lane callback over an increment and a compound expression.
  Move each argument to an alias in each of the three projections. Also
  compare the product alongside presence counts, an exact sum, text and
  decimal extrema, a decimal FILTER and a decimal WHERE. Place WHERE on
  both sides of a materialization boundary. Run each list grouped and
  ungrouped (128). Group the product by a computed integer key (8).
- Use those same four sources plus covering and fetched secondary ranges.
  Select 64 of 4,096 positions. Compare a plain sum, the product, the
  compound argument, independent aggregate filters, and a residual
  predicate keeping 32 hits. Run grouped and ungrouped (108). Combine
  a computed key and a computed argument (12). Compare a 256-hit covered
  grouped product with its full-scan control in both spellings (4).

Check each answer across sources and cores. Compare logical profiles
across cores and equal-cost spellings on the same source. Check each
producer's materialized cardinality, the aggregate's logical input and
output, and the complete physical fold. Only the exact ungrouped index
shortcut may omit the fold event. Verify the selected index access,
its visited positions and zero reconstructed rows. Reject a row scan,
projection or filter that discards batch execution before a typed fold.
In host tests, count the positions received by a lane callback over a
computed argument. Check that at least one call spans multiple rows and
that the calls together receive just the selected positions. Path labels
alone cannot establish callback batch size. Exercise errors, limits and
spill separately in the conformance suite.

#### Join output and aggregate inputs

`mise run bench:join_pairs` checks the same consumers over 23 inputs
defined in `scripts/lib/bench_join_inputs.rb`. Define the combinations
and their failure conditions before extending a producer. Run with both
cost limits, the standard query memory account and native profiles.
Each of the following sources uses nullable keys or values.

- Hash joins with 128 and 4,096 probes each supply inner, left, left
  with a residual ON predicate, semi and anti results. Repeat inner
  and left with a registered narrow signed key (12 inputs total).
- Primary key lookups supply inner and left results. Covering and
  fetched secondary probes each supply inner, left and residual left
  results. Exercise index-only semi and anti probes too (10 inputs).
- A nested loop checks a nullable cross-input residual on a left join.

Each input supplies a computed value to ordinary multiplication and a
strict lane callback, grouped by a computed key and ungrouped. Run the
plain list directly. Run the independently filtered list directly and
through aliases in a derived table, inline CTE and materialized CTE.
These 20 consumers per input make 460 cases per core. Derive expected
multisets independently from the generated keys, NULLs and duplicate
matches. Check the logical profiles across cores and SQL spellings,
including the chosen strategy, matches, owned cardinality and aggregate
input and output. Verify actual probe counts and the complete
`join/typed` handover through to a typed or packed reduction with zero
joined tuples reconstructed. Reject row projections, row filters and
fallback. Require separate scan coverage and zero reconstructed rows
in the reported input scans too. Require all 192 secondary
hits to use the expected covering or fetched access before ON filtering.
Host tests also check the selected positions actually received in batches.

Extend each of those 20 consumers to 15 multiway joins over three to five
base relations. Include star and chain keys, reordered and mixed plans,
deep hash and depth-first index chains, registered keys, covering and
fetched probes, and outer joins with residuals and missing earlier
positions. Reference every relation in the computation. Calculate the
expected rows from fixture data. Lock down the planned physical steps
and their cardinalities, sum probes by strategy and require the typed
match count to include **every** prefix. Only the last prefix supplies
the aggregate and any intervening materialized CTE. Both cost ceilings
and the zero-reconstruction checks apply throughout. This adds 300
cases for a total of 760 per core.

Repeat those 38 inputs and 20 consumers with variable-width payloads.
Keep integer join keys. The driver supplies text and a registered
binary body. Every non-covering ordinary inner supplies a registered
text-like body and bytea. A covering inner keeps the original index
projection. Semi and anti joins retain only the driver. Include NULL,
empty, multibyte, embedded zero and non-UTF-8 bytes. Count payloads
independently at each depth. Group by actual driver and final inner
bodies together, including NULL extensions. Cross ordinary arithmetic
and lane calls with these reads through the same direct and projected
forms. Check expected numeric results by grouping the fixture's bytes
independently. Also run one plain COUNT-only query for each of the 38
inputs. Reading validity alone must not require an unrelated expression
or grouping key to keep the typed path. Retain all probe, scan, prefix,
ownership, final fold and zero-reconstruction checks. The resulting
matrix has 1,558 cases per core, including 760 unchanged controls.

**Variable-width keys.** Retain those controls. Repeat the join inputs
with bytewise text and binary keys, including registered layouts,
NULL, empty and shared prefixes, multibyte text and arbitrary octets.
Include several equality components, key reuse through missing and
reordered prefixes, point and secondary probes, hash and indexed
existence checks and nested-loop residuals. Keep the payloads and
all 21 consumers. Verify keys by their actual contents against an
independent enumeration, including index hits before residuals,
each prefix and the aggregate input. Apply the same zero-reconstruction
and cost-limit checks throughout.

Repeat the 38 shapes above and add five registered binary hash inputs
and three two-component hash inputs. In the latter, adjacent IDs share a
text key and differ on an integer component. Require both hash components
in the plan. Include the probe key itself in the counts and grouping
tuple. Short text keys keep the two reordered fixtures on their expected
orders. The secondary index on (k,w) still uses fetched access for
variable-width keys under the integer covering rule. The index-only
existence probes need no projected inner value. The 46 inputs add 966
cases for a total of 2,524 controls per core.

Vary the input side separately from the consumer. Compare SQL and
callback versions of 21 additional shapes. Exercise a computed join
projection, a filtered derived input, aliases and inline or materialized
inputs on either physical side, and validity tests on floating-point,
Boolean and decimal columns. Check a primary-key interval, a selective
secondary build and filtered indexed inner and left joins, including
a right side with no passing hits. Exercise first-match hash and index
probes with a second correlated comparison. Test both duplicate and
singleton buckets so dropping a comparison or retaining only the first
candidate changes an answer. Require the same plan, charge, cardinality,
typed handoff and scan checks for these 42 cases. Add a pair with
secondary-key fanout followed by primary-key probes and a pushed
filter. Count variable-width values from both prefixes so a child
overwriting a pending sibling changes the result. Measure Go allocation
counts and bytes separately from elapsed time with `JED_BENCH_ALLOCS=1`.

Pair SQL and registered expressions over four more multiway joins
that consume just the final table's value. Hold the join conditions,
match counts and physical steps fixed. Exercise a five-way hash chain,
a hybrid with a late comparison, indexed fetches and a preserved
driver whose key is needed after NULL extension. These eight cases
separate the cost of finding matches from carrying earlier columns.

Exercise repeated secondary probes with three more SQL and callback
pairs. Compare adjacent duplicates, keys repeated 256 rows apart
and unique keys. All three use 512 driver rows, 768 secondary hits
and 896 subsequent primary-key probes, including NULL extensions.
The same point lookup passes for one sibling and fails for another.
Check the residual, visited hits and ordinary logical probe counts.

One additional SQL and callback pair sends 512 wide integer keys to
a sparse signed primary key. Include NULL, absent and out-of-range
values. Verify that all 384 hits reach the changing ON predicate,
that 192 pass and that LEFT JOIN still emits 512 rows.

Finally generate the medium issue-tracker fixture locally and run the
eight reads aggregating join output. Use unchanged workload SQL, seeds
and bindings, raising the iteration ceiling for calibration. Check the
PostgreSQL checksums and require every execution sampled by the native
profiles to pass the same scan, prefix, projection and fold checks.

- `issues_thread_text` visits 836 comments in 72 lookups. Of these,
  165 reach 34 groups before the top ten.
- `issues_statistics` exercises eight parameter sets with a left join,
  distinct and ordinary counts. `issues_release` counts distinct IDs
  after nine indexed steps.
- `issues_team_cte` and `issues_team_flat` compute the same conditional
  and unconditional totals with different projection boundaries.
- `issues_handoffs` and `issues_ownership` project computed values over
  multiple inputs and residual comparisons.
- `issues_triage` checks a cyclic graph, a post-join filter and three
  text minima in one whole-input fold.

Use a temporary database and retain only the ordinary benchmark
manifests, timings and profiles. `mise run bench:join_pairs --tracker-only`
runs just these eight reads. For queries with several sampled bindings
the TSV lists estimates, costs, driver counts and final matches in
execution order, separated by commas. The full matrix has **2,592
cases per core**. Exercise long duplicate runs, resource errors, fresh
executions and forced spill in the shared corpus.

### Registered engine kernels and host callbacks

`mise run bench:kernel_pairs` compares expressions using the same engine
kernel on the same inputs. Include ordinary SQL, a second spelling over
built-in types and a registration over an integer-class host type. Check
answers, estimates and actual costs across spellings and cores. Capture
execution paths outside the timed runs and compare the labels within
each core against its built-in control.

The callback cases calculate the same integer function with SQL, a row
callback, a batch callback and a lane callback. Exercise whole-table,
grouped and filtered reductions, and grouping on callback results. Use
the declared costs for each implementation. Only registrations with the
same declarations and representation should have equal costs. Check the
direct fold path independently of the callback ABI. Layout cases use
equivalent partitions over network addresses, fixed and variable bytes,
Boolean, floating-point and decimal values. Compare each layout to its
own previous timing as well as its paired control. A direct column and
a function that constructs a new key need different work.

Use paired SQL expressions and typed callbacks to measure the cost of
building argument lanes from packed leaves. Cover multiple column widths,
NULLs at different positions, repeated constants, non-strict input, mixed
float widths and a variable-length argument with a Boolean flag. Compare
each callback against its own baseline. Keep the boxed and row forms of
the integer function as controls for changes to shared callback handling.

Measure repeated argument gathering with `ratio_stats`, `ratio_group`,
`lane_stats` and `meter_multi`. The `shared_nullable` and `shared_mixed`
pairs use two columns with different NULL positions. The first repeats
one tuple and the second interleaves a second tuple with a different
compaction map. Use `shared_group` for a grouped expression with several
consumers. Compare the same SQL before and after, and keep single calls
and independent input tuples as controls.

Use `group_stats` and `ratio_group_stats` to measure several transitions
per resident group. Compare `group_stats` and `ratio_group` with their
`strided_` counterparts. Change only the stored key values, keeping
the same 64 groups, visit order, arguments and NULL positions. This
distinguishes repeated group lookup costs from additional transitions.

Use `float_independent` to measure two distinct floating-point calls
with different NULL maps. Compare `float_interleaved`, which revisits
each call, and `float_composed`, which consumes one call directly and
inside grouped arithmetic. Keep `ratio`, `ratio_count` and `ratio_chain`
as single-use controls. Compare the repeated cases with `ratio_stats`,
`ratio_group` and `ratio_group_stats` on the original inputs.

Measure compact grouped transitions with `float_group_single` and
`float_group_nullable` on the same nullable columns. The second query
has the same five consumers as `ratio_group_stats` on dense inputs.
Use `float_group_mixed` to combine a selection with two interleaved
divisions whose result positions differ. Check both whole-window
coverage and zero input materialization.

Hold the `float_group_mixed` query fixed and vary the inputs. Use
`float_mixed_dense` for two complete lanes, `float_mixed_split` for
equal numbers of results in disjoint positions, and `float_mixed_sparse`
for two thin, partially overlapping sets of rows. Compare grouped
results with the ungrouped `float_interleaved` and integer `shared_mixed`
pairs to distinguish argument gathering from grouped transitions.

Measure the cost of changing one part of a direct aggregate. Compare
`ratio_single` with `ratio_true`, then `ratio_where` with `ratio_filter`.
The latter two agree because every group in this fixture has qualifying
rows. Compare `ratio_counted` with `ratio_star` on non-NULL inputs and
`ratio_sibling` with a separate integer total. Pair each SQL expression
with a typed callback. Check independent, overlapping and disjoint
aggregate selections with and without grouping, including strict NULLs,
empty selections and an unfiltered sibling. Compare `count_filter` with
conditional SUM over the same nonempty groups. Require matching answers
and complete input coverage with no aggregate input materialization.
The SQL forms can have different operator charges.

The `selected_4`, `selected_32` and `selected_60` families send 4, 32
and 60 of every 64 rows to the same sum. Compare the direct operand
with `filtered`, where arithmetic consumes the callback result, and
`selected_group`, which also groups the sparse selection. Check the
filter profile as well as the aggregate. Count callback inputs in
focused tests because speculative calls do not appear in logical cost.

Compare arithmetic over the callback result with `filtered` and the
direct reductions. Include a callback on the right of a subtraction,
two independent callbacks, a grouped registered addition and a nullable
operand. Keep the matching SQL, row and boxed variants wherever the
same function exists. Changing the consumer must preserve checksums,
cardinalities and cost for each individual query.

The `meter_chain` family applies several fixed-price operations to an
already selected input. `COUNT` keeps the comparison independent of
decimal accumulation. Compare against `filtered` and the direct sums
with both ceilings active. A separate low-budget corpus check covers
interruption. Never mix interrupted queries into completed-query timings.

For cross-row accounting, `meter_count` isolates the cost of consuming
ready results without arithmetic or decimal transitions. `meter_multi`
combines two operands with a selection and an integer sum. Run each
calculation as SQL, a row callback, a boxed batch and a typed batch.
Check the per-operator profiles as well as the totals.

For compact typed results, compare the direct count and sums with
`lane_extrema` (a filtered minimum), `lane_stats` (several direct
aggregates over the same selection) and `lane_nullable` (a count with
two independently nullable arguments). The last one distinguishes
selected rows from values delivered to a strict callback. All three
have matching SQL controls. Check that the typed variants and
`meter_count` attribute all 4,096 inputs to `aggregate/typed` with
zero materialized rows, including inputs rejected by the predicate.

Compare the same windows with stored integer grouping keys.
`group_mixed` combines a direct count and a composed sum after a
filter. `group_nullable` adds the key to a strict two-argument result
with independent NULLs. Verify full typed coverage for these cases
and their existing grouped and arithmetic counterparts. Measure the
original suite separately so that new cases do not change the baseline.

Measure ordinary aggregate expressions against the corresponding
typed callbacks as well as against each query's previous timing.
Record how much of each input reaches the typed or packed reduction
without materializing rows. The arithmetic controls include explicit
casts, branches on both sides of an operator, grouped and ungrouped
folds, conditional inputs and extrema. `signed_remainder` combines
a product over independently nullable operands with signed remainder
and negation. Keep the original SQL and callback charges, including
work on repeated expressions. Equivalent results can have different
costs when they involve different operations.

Compare the original mixed-width division (`ratio`) with COUNT,
filtered statistics over repeated operands, grouped sums and averages,
and a composed multiply and add after the division. Use the same
binary32 numerator and binary64 denominator on both sides of each pair.
Keep the widening cast explicit in SQL. Check both the answers and
direct consumption over the entire input. Report the original cases
separately from the added pairs.

Grouped queries use order-independent checksums. All cases run with both cost budgets and
the query memory limit. Use `--time-ms` to change the 100 ms target or
`--resume` to finish a saved run.

### Join and reuse diagnostics

Pair `hash_join_where` with `hash_join_equijoin` to measure the same
fan-out with the key in WHERE or ON. `hash_join_where_chain` uses three
small inputs so missing a key exposes a large cross product. Keep the
integer, UUID and bytea aggregate joins and the indexed three- and
five-input cases as controls for execution with limits enabled.

For the [automatic preparation experiment](plan-controls-investigation.md#automatic-preparation-is-independent),
compare ordinary session queries with a session-local, exact-text LRU of
ordinary prepared statements. Bound both entries and retained SQL bytes.
Measure changing parameters, repeated multiway joins, one-shot churn, mixed
traffic, eviction and invalidation after writes. Verify per-call results
and cost against fresh queries. Report key bytes separately from the
unknown heap cost of the parsed and planned statements.

For semi-join and anti-join experiments, pair EXISTS with counting distinct
matching primary keys, and NOT EXISTS with a left join rejecting a non-null
match marker. Include duplicates, misses and NULL keys. Compare with and
without a supporting index. Record SQL, cost, plan and cold and reused
statement times, checking matching results before comparing performance.

`mise run bench:existence` uses 256 parents, 96 with five children each,
plus two children with NULL foreign keys. PostgreSQL gives 96 matches
and 160 misses. The primary key on the parent and explicit rejection of
NULL child keys make the membership controls equivalent here. In particular,
an unfiltered nullable NOT IN is not a general replacement for NOT EXISTS.

The initial cost-limited run showed a 60–199× gap between an unindexed
correlated EXISTS and set membership on reused statements. The child
index narrowed the gap to 1.8–8.1×. Without the index, NOT EXISTS took
53–138× as long as the NULL-safe membership control. Counting distinct
parent keys after the join took 2.1–5.9× as long as membership. The
membership control for misses also ran faster than its charge suggested
(83,575 units versus 9,745 for the outer join, with lower elapsed time
on Rust and TypeScript). Treat costs and elapsed times as separate evidence.

The [existence join rule](planner.md#332-existence-joins) now builds a
spillable key set for qualifying equality predicates. The diagnostic
checks the selected strategy as well as the original SQL and results.
`mise run bench:hash_keys` compares ordinary, semi and anti joins on the
same keys across the native cores with both cost ceilings enabled. Only
this task loads the `layouts` and `inet` fixtures into the benchmark
drivers. Pair `i64` with `ord64`, `bytea` with `inet` and `cidr`, and
arrays of byte strings with arrays of network addresses. Keep text as
a control. Each of 64 inner keys occurs once, so an inner join and a
semi-join both count 4,096 matching probes. A local filter on the
anti-join's build drops half the keys, leaving 2,048 unmatched probes.
Check the counts, the selected join strategies and the native profiles
separately from timing. Use `--time-ms` for the target per timed query
(default 100), `--resume` for an interrupted run, and `bench:diff` on
the resulting directories for before/after comparisons.

`hash_semi_join` and `hash_anti_join` compare a two-column key, a local
filter, duplicate child matches and NULLs against PostgreSQL and SQLite.
`indexed_first_match` exercises [indexed probes](planner.md#333-indexed-existence-joins)
on the same query shape as `issues_blocked`. Each of the first 64 tasks has
64 dependencies. Only the first blocker is inactive. Odd tasks have 64
assignments each. The first 20 even IDs qualify. This distinguishes stopping
at the first qualifying joined row and the first covering index key from
scanning both prefixes to completion. The COUNT DISTINCT and left-join
controls retain their ordinary plans.

`indexed_correlated_count` visits 128 parents, repeating 64 keys twice.
Even keys have 32 children and odd keys have none. Unlike a first-match
probe, each correlated count consumes the complete secondary prefix.
Compare the original `issues_busy` workload alongside it. Check both
fresh and reused executions under the same statement and lifetime ceilings.

`mise run bench:first_match` compares the unchanged joined fixture,
two pagination variants and four single-table existence predicates
before and after ANALYZE. The first 20 even IDs require 40 outer
rows in ascending order. Descending, the twentieth match is ID 26,
at position 4,071. Skipping the first 20 matches leaves only 12, so
requesting another 20 exhausts all 4,096 rows. The diagnostic reports
the estimated and measured scan counts alongside total cost.
For the latter, 64 of 96 parents have 64 children. A cutoff admits
all but the first child in each prefix or only the last child.
The matched and unmatched counts are 64 and 32 in both cases. This
separates the effect of early termination from output cardinality.
Compare the selected Filter method, total estimate and actual units
alongside the first-use and reused timings. The diagnostic checks
the same native statistics on all cores with limits enabled.

### Serial scan and join controls

Run `mise run bench:run scan_multiple_exact_sums,join_fact_counts,join_grouped_pk_counts,in_list_pk_1000,full_scan_pipe_materialized,window_pushdown_pk_residual --limited --memory-mib 512 --time-ms 100`.
The multi-column scan isolates three independent signed totals. Compare
the filtered count by dimension primary key with the existing, unfiltered
join control. The IN, window and materialization cases retain their original
SQL. A residual arithmetic identity or a materialization fence can now
take a fast path, so use a prior revision for the baseline.

In the application suite, check `taxi_totals`, `taxi_efficiency` and
`taxi_boroughs` along with the `taxi_payments` control. Check indexed join
reads on `issues_thread_text` and `issues_blocked`, and inspect the chosen
aggregate placement on `issues_dashboard`. An EXPLAIN with a grouped
subquery on the large side shows that early grouping won the comparison.
Compare checksums and native costs independently of elapsed time.

### Cost calibration

`mise run bench:cost` measures the three native Jed drivers sequentially with
statement, lifetime and memory limits. Use the standard manifest and optionally
a saved application manifest with the corresponding prepared data. Preserve SQL,
parameter generators and setup. Keep profiling separate from timing. Fully drain
prepared reads with native plan capture. Require clean EOF and check root cost and
output rows against cursor totals. Record each operator in preorder with depth, estimated
rows and cost, inclusive actual cost, name, detail and the six
[actual cardinalities](explain.md#31-actual-cardinalities) in SQL column order.
Use the same post-warmup bindings across cores. For DML without native
plans, use `EXPLAIN (ANALYZE, VERBOSE)` and omit its wrapper. Record ALTER as a cursor total only. Distinguish
these sources in the report.

Run `mise run bench:cost --filter join_selective_start_9,join_selective_continuation_9,join_pair_crossover,where_pushdown_join`
to check [join search](estimator.md#103-larger-islands) and charging.
The first nine-way query pits a cheap one-row scan against a filtered driver with a
primary-key path to the fact table. The second holds the driver fixed and measures
moving a sparse join ahead of seven probes. Check both first use and repeated execution
when evaluating changes to search effort. The eight-row self-join tests the
hash crossover with exact input sizes. The pushdown case also exercises
underestimated inputs. Keep the original SQL and compare with and without ANALYZE.

For a small check of the [filtered join and grouping estimates](estimator.md#73-filtered-joins-and-joint-grouping-estimates),
run `mise run bench:cost --filter statistics_filtered_join,statistics_group_skew`.
Both cases build and analyze their own tables. Check the join's output
against 800 matches and the aggregate's output against 6,002 groups.
These are observed counts. The estimates need not be exact.

Compare plan structure, charges and observed cardinalities per binding across cores. Count each root
once per statement. Derive an operator's own cost by subtracting only its direct
children's inclusive costs. Flag trees with negative residuals and leave their
own costs unavailable. Preserve the [attribution rules](explain.md#3-analyze-and-actual-attribution)
for projections, fused work and repeated execution. These are logical charges.
Query timings alone cannot isolate operator time. Use matched workloads and
check both calibration cores before recommending changes. Report the
sample size, zero and unavailable values, checksum or cost disagreements and any
differences in scope between the SQL sample and an operation. Analyze ordinary
reads separately from writes, cold opens and concurrent throughput. Compare
estimated units, actual units and mean operation time per core, including ranks
and log scale to avoid letting the largest cases dominate. Do not weight by
iteration counts. These observations are offline evidence only. Use Go and
Rust as the calibration targets for the [shared work model](cost.md#one-model-of-logical-work).
Report each core separately. Validate TypeScript against the same plans and
charges and track its performance independently.

**Integer execution and join controls.** Keep the historical SQL of
`hash_join_nested_fallback`, `join_reverse_nested_fallback` and the two
`*_pushdown_join_residual` queries. Their names describe earlier plans.
A single integer identity in ON now exposes the join key. Use the
[derived-predicate tests](../../scripts/norec_derived.rb) for a
nested-loop comparison. Inspect the actual plan before attributing time
to an operator.

- Compare `control_join_identity` with the bare and expression-key joins.
  Compare `control_pk_offset` with `control_pk_range`. Both range queries
  return 16 rows. They exercise opposite ends of a parameterized interval.
- `control_route_prepared` returns six expressions from one primary-key hit.
  Use `point_lookup_pk` to check the effect on a simple prepared query.
- `index_gather_text_sum` reads a non-covering integer value for each
  matching text key. Keep the scattered integer-key `secondary_amount_range`
  and `secondary_amount_lookup` cases alongside it to check the cost of
  attempting to reuse a previous leaf.
- `indexed_scalar_aggregate` and `indexed_scalar_aggregate_covered`
  use the same prepared equality probes and 128 scattered hits per key.
  Both compute counts, a sum and extrema. The first reads a nullable
  integer from the table. The second reads the primary-key suffix.
  To isolate the suffix read, compare the second with
  `indexed_scalar_aggregate_id_fetch`, which fetches a copy of the ID.
  Compare `indexed_scalar_aggregate_desc` with
  `indexed_scalar_aggregate_desc_fetch` for a nullable DESC slot and
  its identical table copy. Use the same input stream and check both
  the answer checksum and the difference in logical cost within each
  pair. The two `indexed_scalar_aggregate_competing_*` cases put a
  narrow index first by name and a wider covering index second. They
  use identical groups with 128 consecutive or strided primary keys.
  For calibration, vary the group size over powers of two on 16,384
  rows, holding values and bindings fixed across the two layouts.
  With a single index on (k, v), compare v against an unindexed copy.
  Check native paths and report full scans separately at the crossover.
  Compare with `custom_plan_mcv_peers` for a single non-covered MAX.
- `full_scan_logic_wide` shares a bigint between a compound predicate
  and a reduction. `full_scan_group_pair_expression` groups a checked
  expression total by two integer keys, including NULLs.

**Grouping across intermediate relations.** Compare `control_gkeys_rank`
and `control_gkeys_cte` on the same input and ranking calculation. Check
`full_scan_grouppipe_cte` and `full_scan_grouppipe_materialized` for a
computed sparse key above a primary-key window. `full_scan_grouppipe_reader`
adds a derived projection between a materialized CTE and the grouped
consumer. Check the logical plan and charges with native capture, then
measure ordinary execution under both cost ceilings. The typed grouping
path should retain the producer's columns without reconstructing input rows.

For computed text keys, compare `control_gkeys_text`, `control_tgroups_inline`
and `control_tgroups_cte`. The latter materializes the input to the cast.
Pair `control_tgroups_cte_repeated` (64 groups including NULL) with
`control_tgroups_cte_unique` (32,768 groups) to check repeated formatting
and first-admission costs on equal numbers of input rows. Keep the same SQL
and verify lexical ordering. The arithmetic, mixed, prefix, case and float
controls exercise neighboring expression shapes.

**Floating-point readers.** Pair `control_live_real`, `control_live_double`
and `control_live_mixed` with `control_live_real_cte`, `control_live_cte`
and `control_live_mixed_cte` respectively. The materialized inputs expose
the cost of passing a nullable real or double precision column to grouping,
alone or alongside another width and an integer sum. Use `control_live_inline`
and `full_scan_grouppipe_float` for computed operands. Keep both cost limits
enabled and check the logical profiles as well as the physical paths.
`control_live_repeated` uses the mixed fixture and requests COUNT, SUM,
AVG, MIN and MAX together on each width to exercise shared reductions.
The instrumentation suite checks that this control uses packed grouping
and that `full_scan_foperand_shared` folds the shared product without
materializing rows.

**Packed text ranges.** `full_scan_text_range_sum` shares one text column
between two ordered comparisons over distinct strings with a common prefix.
`full_scan_text_range_dict` reverses the operands and uses repeated values,
NULLs and bounds of different Unicode widths. Both feed COUNT and SUM(bigint).
Compare these with the existing `full_scan_prefix_` and `full_scan_text_`
controls and the unmodified `taxi_one_month` scan. Check the plan for
`taxi_one_hour` and `taxi_one_day` separately since selective ranges can
use the secondary index.

**Go packed numeric folds.** `mise run bench:go-leaves` builds one Go 1.28
executable and compares default SIMD dispatch with software emulation
(`GODEBUG=simd=0`). On machines without supported hardware both runs use
emulation. The earlier Go 1.27 measurements below compared a dedicated
scalar build with experimental SIMD. The task prepares the jed datasets and compares the
`full_scan_` queries and `index_range_nonselective` with the standard checksum and
diff reporter. The `full_scan_offset_`, `full_scan_nullable_` and
`full_scan_cross_` queries each build a scratch table with 100,000 rows,
except for `full_scan_cross_sum` and `full_scan_cross_count_sum`. The
`full_scan_filtered_minmax_` and `full_scan_mixed_` queries use the same
scratch size except for the suffixes `plain`, `cross` and `all`. The
`full_scan_multi_` queries use scratch tables for `cross`, `offsets`
and `counts`. The `full_scan_logic_` queries use them for `nullable`,
`nested`, `wide` and `empty`. All `full_scan_group_`, `full_scan_text_`,
`full_scan_prefix_`, `full_scan_project_`, `full_scan_stream_`,
`full_scan_sort_`, `full_scan_small_`, `full_scan_wide_`, `full_scan_float_`,
`full_scan_fgroup_`, `full_scan_tgroup_`, `full_scan_mgroup_`, `full_scan_egroup_`,
`full_scan_operand_`, `full_scan_foperand_`, `full_scan_typed_` and
`full_scan_relation_` queries use 100,000-row scratch tables.
The exceptions and all other queries read one million rows from
`large.orders`. See
[layout-classes.md §7.6](layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)
for eligibility.

**Extrema (2026-12-13).** At this step the two queries beside MIN/MAX still used
the record callback. Median of three runs of each binary's mean milliseconds per query on Linux amd64,
Core Ultra 9 285K, pinned to CPU 0, Go 1.27.4, `CGO_ENABLED=0`. The original
binary was built from `f9fef5e5d`. All answer checksums matched.

| Query | Original | Scalar leaf | SIMD leaf (AVX2) |
|---|---:|---:|---:|
| `full_scan_minmax` | 28.867 | 1.153 | 0.880 |
| `full_scan_agg` | 16.621 | 16.750 | 16.922 |
| `full_scan_agg_filter` | 36.447 | 36.875 | 36.761 |

Reading both extrema together and decoding only the winning values gave most
of the improvement. SIMD reduced the remaining time by 24%. The first SIMD
build took 1.651 ms before adding the amd64 AVX cleanup and scalar fallback
for emulation. The control queries stayed within the 5% noise threshold.

**Filtered counts and sums (2026-12-13).** Same machine, toolchain, CPU pinning
and median of three means in milliseconds. The baseline was the default build
of `4a85593ac`, which already used the scalar leaf fold for extrema. We reversed
the order of the three binaries on the second run. All answer checksums matched.

| Query | Baseline | Scalar leaf | SIMD leaf (AVX2) |
|---|---:|---:|---:|
| `full_scan_agg_filter` | 35.780 | 1.357 | 0.849 |
| `index_range_nonselective` | 32.657 | 1.232 | 0.927 |
| `full_scan_agg` | 16.144 | 16.133 | 16.420 |
| `full_scan_minmax` | 1.082 | 1.091 | 0.752 |

Combining the predicate and aggregate in the scalar loop sped up both filtered
scans by about 26×. SIMD cut another 37% from COUNT plus SUM and 25% from COUNT
alone. The planner chose a full scan for `index_range_nonselective`. Unfiltered
COUNT plus SUM still used the record callback.

**Unfiltered counts and sums (2026-12-13).** Same machine, toolchain, CPU
pinning and median of three means in milliseconds, again reversing the
order for the second run. The baseline was the default build of `f1e484ae8`.
All answer checksums matched.

| Query | Baseline | Scalar leaf | SIMD leaf (AVX2) |
|---|---:|---:|---:|
| `full_scan_agg` | 16.060 | 0.840 | 0.614 |
| `full_scan_count` | 9.923 | 0.186 | 0.187 |
| `full_scan_minmax` | 1.111 | 1.071 | 0.745 |
| `full_scan_agg_filter` | 1.415 | 1.374 | 0.858 |
| `index_range_nonselective` | 1.206 | 1.265 | 0.964 |

The scalar loop made unfiltered COUNT plus SUM 19× faster. SIMD cut the
remaining time by 27%. COUNT(*) alone uses batch lengths in both builds.
It still visits the same tree pages and checks cancellation every 256 rows.

**Base plus offsets (2026-12-13).** The five scratch workloads use signed
int32 values in the range −125 to 125 or −30,000 to 30,000. Each filter
selects nonnegative values for COUNT and SUM. Times below are **microseconds**
per 100,000 rows, excluding setup. Same machine, toolchain, CPU pinning and
median of three means, with the second run reversed. The baseline was the
default build of `073a1c8f5`. All answer checksums matched.

| Query | Baseline | Scalar offsets | SIMD offsets (AVX2) |
|---|---:|---:|---:|
| `full_scan_offset_u8_filter` | 3576.3 | 79.7 | 24.9 |
| `full_scan_offset_u16_filter` | 3210.6 | 100.2 | 29.6 |
| `full_scan_offset_u16_sum` | 1525.2 | 49.8 | 19.2 |
| `full_scan_offset_u8_minmax` | 2675.2 | 70.6 | 26.9 |
| `full_scan_offset_u16_minmax` | 2920.7 | 74.2 | 27.6 |

Reading offsets directly sped up the default build by 31–45×. SIMD cut a
further 62–70% from the scalar time. A variable shift in the first filter
loop caused an AVX to SSE transition on each iteration, taking over 1 ms
per query. Fixed shifts for the two widths avoided that transition. In a
separate five-run comparison of each build against its previous version,
the five control queries over one million rows moved between −4.1% and +3.4%.

**Nullable integer columns (2026-12-13).** The six `full_scan_nullable_`
queries use a repeating pattern of NULL positions on 100,000 rows. Times
are microseconds per query, excluding setup. Same machine, toolchain and
CPU pinning as above. The baseline was the default build of `1e0b8c8b6`.
We took the median of three means, reversing the build order on the second
run. All answer checksums matched.

| Query suffix | Approx. NULLs | Baseline | Scalar | SIMD (AVX2) |
|---|---:|---:|---:|---:|
| `plain_sparse` | 1% | 3674.5 | 104.1 | 48.5 |
| `plain_mixed` | 50% | 3459.6 | 135.6 | 110.6 |
| `offset_sum` | 10% | 2048.2 | 87.6 | 61.7 |
| `offset_minmax` | 50% | 2213.4 | 107.0 | 90.7 |
| `count` | 50% | 1292.8 | 22.6 | 23.2 |
| `offset_filter` | 90% | 2410.5 | 62.0 | 62.2 |

The default build sped up by 21–57×. On the plain filtered scans SIMD
cut a further 53% with sparse NULLs and 18% with half the rows NULL.
Both builds count present values directly from the bitmap. At 90% NULLs,
few values remain per batch and the two builds took about the same time.
Across five alternating runs, the ten non-NULL controls moved between
−2.0% and +3.7% relative to the previous version of each build.

**Cross-column filters (2026-12-14).** These queries filter one int32
column and aggregate another. Same machine, toolchain and CPU pinning as
above. The baseline was the default build of `b43f57879`. Times are
milliseconds per query, excluding setup. We took the median of three
means, reversing the build order on the second run. All answer checksums
matched.

| Query | Rows | Baseline | Scalar | SIMD (AVX2) |
|---|---:|---:|---:|---:|
| `full_scan_cross_sum` | 1,000,000 | 33.209 | 1.535 | 0.985 |
| `full_scan_cross_count_sum` | 1,000,000 | 36.411 | 1.725 | 1.047 |
| `full_scan_cross_offsets` | 100,000 | 3.621 | 0.379 | 0.345 |
| `full_scan_cross_nulls` | 100,000 | 3.869 | 0.369 | 0.366 |

On plain non-NULL columns, batching sped up the default build by 21–22×.
Applying the SIMD comparison mask directly to the second column cut a
further 36–39% from scalar time. Compressed and nullable inputs build a
row selection bitmap before summing. SIMD saved 9% on the compressed pair
and little on the nullable pair (1.6–3.2% in five additional paired runs).
Across five alternating runs, the 16 single-column controls moved between
−2.4% and +4.0% relative to the previous version of each build.

**Compressed predicate bitmaps (2026-12-14).** Same machine, toolchain
and CPU pinning as above. Each build is compared with the corresponding
build of `f9c111bda`. Times are microseconds per query over 100,000 rows,
excluding setup. We took the median of five means, reversing the build
order on alternate runs. All answer checksums matched.

| Query | Scalar before | Scalar after | AVX2 before | AVX2 after |
|---|---:|---:|---:|---:|
| `full_scan_cross_offsets` | 363.1 | 211.5 | 341.0 | 127.6 |
| `full_scan_cross_nulls` | 368.6 | 236.8 | 356.1 | 137.1 |
| `full_scan_cross_count16` | 292.1 | 112.5 | 296.9 | 55.2 |

The first two queries compare one-byte offsets and sum the selected
values. The third compares two-byte offsets and computes both counts
directly from bitmap words. SIMD cut a further 40–51% from the new
scalar times. The plain SUM and COUNT with SUM controls moved by +0.5% and −1.6%
in the scalar build and +2.4% and +5.1% in the SIMD build. In 11 more
alternating SIMD runs of those controls, the median changes were +0.8%
for SUM and −0.1% for COUNT with SUM.

**Summing from the selection bitmap (2026-12-14).** Same machine,
toolchain and CPU pinning as above. Each build is compared with its
counterpart at `b4003f82f`, which copied selected values before summing.
Times are microseconds per query over 100,000 rows, excluding setup.
We took the median of five means, reversing the build order on alternate
runs. All answer checksums matched.

| Query | Scalar before | Scalar after | AVX2 before | AVX2 after |
|---|---:|---:|---:|---:|
| `full_scan_cross_offsets` | 211.6 | 167.9 | 127.5 | 60.0 |
| `full_scan_cross_nulls` | 238.8 | 182.9 | 139.1 | 68.0 |
| `full_scan_cross_sparse` | 121.8 | 94.5 | 69.7 | 40.7 |
| `full_scan_cross_dense` | 125.6 | 113.5 | 60.3 | 47.1 |

The first two queries use vector masks on two-byte offsets and plain
words respectively. The last two select about 1% and 99% of the same
one-byte offsets. Walking every selected bit in the dense case took
200 µs in the first scalar prototype. With at most one rejection per
eight rows on average, both builds now sum the run and subtract the
rejected values. With at most one match per eight rows, both visit just
the selected positions.

The two plain-column controls moved by at most 1.5% in either build.
The count-only control moved by −3.1% with AVX2 and +8.1% in the
scalar build. In 11 more alternating scalar runs of that control the
median change was +0.9%.

**Single-column NULL bitmaps (2026-12-14).** The `full_scan_nullable_`
queries below compare each build with its counterpart at `5c1f063bd`.
Same machine, toolchain and CPU pinning as above. Times are microseconds
per query over 100,000 rows, excluding setup. We took the median of five
means, reversing the build order on alternate runs. All checksums matched.

| Query suffix | Approx. NULLs | Scalar before | Scalar after | AVX2 before | AVX2 after |
|---|---:|---:|---:|---:|---:|
| `sum_sparse` | 1% | 64.5 | 57.7 | 38.5 | 32.9 |
| `sum_mixed` | 50% | 116.4 | 104.3 | 103.0 | 41.8 |
| `sum_few` | 90% | 49.3 | 22.8 | 49.6 | 23.4 |
| `offset_sum` | 10% | 86.3 | 67.3 | 60.2 | 38.7 |
| `count` | 50% | 22.7 | 9.8 | 22.8 | 9.9 |
| `plain_sparse` | 1% | 104.2 | 97.9 | 49.7 | 43.7 |
| `plain_mixed` | 50% | 135.8 | 80.3 | 110.8 | 48.2 |
| `offset_mixed` | 50% | 108.0 | 59.3 | 84.6 | 49.1 |
| `offset_filter` | 90% | 61.9 | 30.7 | 65.8 | 30.6 |

The first five queries have no filter. Both builds count present slots
in 64-bit bitmap words and use the same scalar loop for sparse selections.
For the filtered scans with 50% NULLs, the SIMD build intersects the
comparison and presence masks on plain words or compressed offsets.
Keeping the non-NULL loop separate avoided a slowdown in an earlier
prototype. Changes on the three non-NULL controls (`full_scan_agg`,
`full_scan_agg_filter`, `index_range_nonselective`) and nullable MIN/MAX
were between −0.9% and +3.5% across both builds.

The seven cross-column controls moved by −2.3% to +4.0% except for
`full_scan_cross_dense` on AVX2 (+6.1%). Its median was 3.8% slower in
11 isolated alternating runs. In the same repeats the two builds were
within 3.5% of each other on nullable `count` and `sum_few`, which both
use scalar code at these densities.

**Nullable MIN/MAX (2026-12-15).** Each build is compared with its
counterpart at `6cf0caddc`, which copied present values into a 1 KiB
buffer. Same machine, toolchain and CPU pinning as above. Times are
microseconds per query over 100,000 rows, excluding setup. For each
`full_scan_nullable_` query we took the median of five means, reversing
the build order on alternate runs. All checksums matched.

| Query suffix | Approx. NULLs | Scalar before | Scalar after | AVX2 before | AVX2 after |
|---|---:|---:|---:|---:|---:|
| `minmax_sparse` | 1% | 90.5 | 83.9 | 45.7 | 44.8 |
| `minmax_mixed` | 50% | 132.5 | 76.4 | 112.1 | 49.1 |
| `minmax_few` | 90% | 66.3 | 33.7 | 65.2 | 34.6 |
| `minmax_u16` | 50% | 127.2 | 75.0 | 107.4 | 44.0 |
| `offset_minmax` | 50% | 107.0 | 60.5 | 90.2 | 36.5 |

The first three queries use plain words. With isolated NULLs, scanning
contiguous spans in the scalar build and skipping masks on full vectors
in the SIMD build avoided a slowdown. With 90% NULLs both builds visit
the set bits. The last two queries use two-byte and one-byte offsets
respectively. Direct masking more than halved AVX2 time on all three
queries with 50% NULLs.

Across both builds, the three non-NULL extrema controls and nine nullable
COUNT/SUM controls moved by −2.3% to +3.6% except for scalar `count`
(+5.8%). In 11 isolated alternating runs its median change was +0.6%.

All 31 checksums matched between the current builds in `bench:go-leaves`.
That run timed `offset_minmax` at 76.2 µs on AVX2 and 60.3 µs on scalar.
In 11 isolated alternating runs of the same binaries, AVX2 was faster
every time, with medians of 36.8 µs on AVX2 and 60.7 µs on scalar.

**Go 1.28 SIMD by default (2026-12-17).** The new default uses the portable
`simd` package, including its horizontal reductions and software emulation.
We compared it with both builds of `9e1598729` on Go 1.28rc1, Linux amd64,
Core Ultra 9 285K, CPU 0, `CGO_ENABLED=0`. Each entry is the median of five
means in microseconds per query, reversing the order on alternate runs.
All 31 checksums matched in every comparison.

| Query | Previous default | Previous opt-in SIMD | New default |
|---|---:|---:|---:|
| `full_scan_agg` | 759.6 | 573.1 | 574.1 |
| `full_scan_minmax` | 1060.1 | 764.2 | 685.6 |
| `full_scan_agg_filter` | 1343.5 | 813.8 | 876.1 |
| `full_scan_offset_u16_filter` | 96.3 | 26.2 | 23.8 |
| `full_scan_offset_u16_minmax` | 71.4 | 24.1 | 19.6 |
| `full_scan_nullable_sum_few` | 20.5 | 21.2 | 19.6 |
| `full_scan_cross_sum` | 1453.7 | 898.6 | 892.0 |

Relative to the previous default, 27 queries improved by more than 5%
and four stayed within 5%. Checking for sparse selections before SIMD
dispatch kept `nullable_sum_few` close to baseline (20.11 vs 20.12 µs in
11 isolated alternating runs). Compared with the opt-in build, only
`agg_filter` slowed by more than 5%. The difference reversed in 11
isolated alternating runs (803.4 vs 768.3 µs).

Software emulation carries a substantial cost. A separate run of
`mise run bench:go-leaves` matched all 31 checksums. Forcing emulation
on the same CPU took 20.1 ms for `full_scan_agg` and 15.7 ms for
`full_scan_minmax`. These timings measure Go's emulation on this CPU.
Performance on machines without SIMD hardware may differ.

**Filtered MIN/MAX (2026-12-17).** These `full_scan_filtered_minmax_`
queries compare the previous per-record fold at `2c0c5a837` with the
filtered leaf fold on Go 1.28rc1. Same machine, toolchain and CPU pinning
as above. Times are median microseconds per query across five runs of
each binary, reversing the order on alternate runs. Setup is excluded.
All checksums matched.

| Query suffix | Rows | Before | After | Speedup |
|---|---:|---:|---:|---:|
| `plain` | 1,000,000 | 49,058 | 983 | 49.9× |
| `cross` | 1,000,000 | 53,952 | 1,310 | 41.2× |
| `offsets` | 100,000 | 4,982 | 66.3 | 75.2× |
| `nulls` | 100,000 | 4,707 | 74.2 | 63.4× |
| `nullable` | 100,000 | 4,076 | 71.8 | 56.8× |
| `narrow` | 100,000 | 4,934 | 56.8 | 86.9× |

The first two queries apply a parameterized comparison on the same
column or a second column. The other four use selection bitmaps.
`offsets` compares one-byte offsets and reduces two-byte offsets.
`nulls` has independent NULL patterns in the two columns. `nullable`
filters a plain column with 50% NULLs and `narrow` filters one-byte
offsets. The speedups include avoiding per-record evaluation and
decoding only the winning values. Unfiltered MIN/MAX, filtered COUNT
and SUM, and cross-column SUM moved by +1.2%, 0.0% and −3.8% respectively.

**Fused COUNT, SUM, MIN and MAX (2026-12-17).** Each `full_scan_mixed_`
query returns COUNT(*), COUNT(v), SUM(v), MIN(v) and MAX(v). The baseline
at `6dd448d3c` evaluated this combination per record. The new fold reads
the packed value column once. The speedups include eliminating per-record
evaluation. Times are median microseconds per query across five runs of
each binary on Go 1.28rc1, Linux amd64, Core Ultra 9 285K, CPU 0,
`CGO_ENABLED=0`. We reversed the order on alternate runs and excluded
setup. All checksums matched.

| Query suffix | Rows | Before | After | Speedup |
|---|---:|---:|---:|---:|
| `all` | 1,000,000 | 54,183 | 1,001 | 54.1× |
| `plain` | 1,000,000 | 58,269 | 1,248 | 46.7× |
| `cross` | 1,000,000 | 66,407 | 1,296 | 51.2× |
| `offsets` | 100,000 | 5,845 | 76.3 | 76.6× |
| `nulls` | 100,000 | 5,518 | 95.5 | 57.8× |
| `nullable` | 100,000 | 4,482 | 67.5 | 66.4× |
| `narrow` | 100,000 | 5,788 | 39.5 | 146.6× |

`all` scans every order amount. `plain` filters by amount and `cross`
filters by customer ID. The four scratch queries use the layouts from
the filtered MIN/MAX measurements above. Five existing COUNT/SUM,
MIN/MAX and cross-column SUM queries stayed within 5% of baseline.

The default and emulated runs of `mise run bench:go-leaves` matched all
44 checksums. One unrelated query, `full_scan_nullable_offset_filter`,
took 9.1% longer with default dispatch than with emulation. Comparing
the previous and new binaries with default dispatch over 11 alternating
runs gave 29.4 and 29.8 µs respectively.

**Aggregates across multiple columns (2026-12-17).** These
`full_scan_multi_` queries compare the per-record fold at `01e0a4e37`
with one packed scan that shares a selection across columns. Times are
median microseconds per query over five runs per binary, alternating
the order and excluding setup. We used Go 1.28rc1 on Linux amd64,
Core Ultra 9 285K, CPU 0, `CGO_ENABLED=0`. Speedups include eliminating
per-record evaluation. All checksums matched.

| Query suffix | Rows | Before | After | Speedup |
|---|---:|---:|---:|---:|
| `all` | 1,000,000 | 98,960 | 1,818 | 54.4× |
| `plain` | 1,000,000 | 71,646 | 2,494 | 28.7× |
| `split` | 1,000,000 | 46,393 | 1,405 | 33.0× |
| `cross` | 100,000 | 7,183 | 163.5 | 43.9× |
| `offsets` | 100,000 | 10,969 | 160.4 | 68.4× |
| `counts` | 100,000 | 4,328 | 61.6 | 70.2× |

`all` and `plain` compute COUNT(*), plus COUNT, SUM, MIN and MAX of
both order amount and customer ID. The latter filters by amount.
`split` sums amounts and finds the extrema of customer IDs. The three
scratch queries use independently nullable columns with one-byte offsets,
two-byte offsets, plain words and a constant. `cross` and `counts` filter
three columns by a fourth. `offsets` also aggregates the filter column.

Eight of ten single-column controls stayed within 5%. `full_scan_minmax`
and `full_scan_mixed_narrow` took 6.2% and 14.6% longer respectively.
In 11 isolated alternating runs the differences were 2.7% (677.3 to
695.9 µs) and 0.1% (40.31 to 40.35 µs). A separate run of
`mise run bench:go-leaves` matched all 50 checksums between default
dispatch and software emulation.

**Compound WHERE predicates (2026-12-17).** The `full_scan_logic_` queries
compare the per-record evaluator at `737ec537b` with the shared selection
bitmap for packed int32 aggregates. Times are median microseconds per
query across five runs per binary, reversing the order on alternate
runs and excluding setup. Go 1.28rc1, Linux amd64, Core Ultra 9 285K,
CPU 0, `CGO_ENABLED=0`. All checksums matched. The nine existing
aggregate controls stayed within 1.5% of baseline.

| Query suffix | Rows | Before | After | Speedup |
|---|---:|---:|---:|---:|
| `range` | 1,000,000 | 47,700 | 1,533 | 31.1× |
| `and` | 1,000,000 | 72,671 | 3,331 | 21.8× |
| `or` | 1,000,000 | 79,177 | 3,381 | 23.4× |
| `nullable` | 100,000 | 8,619 | 184.6 | 46.7× |
| `nested` | 100,000 | 12,209 | 258.5 | 47.2× |
| `empty` | 100,000 | 5,187 | 24.2 | 214.2× |

`range` counts orders between two amount bounds. `and` and `or` combine
amount and customer ID comparisons for four aggregates. `nullable`
combines comparisons with NULL tests and `nested` uses a negated AND
inside OR. Speedups include eliminating per-record evaluation. In
`empty` the first comparison rejects the entire batch, skipping the
right subtree and aggregate inputs.

`mise run bench:go-leaves` matched all 56 checksums between default
dispatch and software emulation. On this machine emulating `and` and
`or` took 102.5 and 100.5 ms respectively, slower than the previous
per-record evaluator. The unrelated `full_scan_nullable_count` took
10.2% longer with default dispatch than with emulation. Comparing
the previous and new binaries with default dispatch over 11 isolated
alternating runs gave 10.49 and 10.56 µs respectively.

**Low-cardinality integer GROUP BY (2026-12-17).** The `full_scan_group_`
queries compare the per-record grouped fold at `933b33a19` with the Go
packed int32 group masks. Times are median microseconds per query across
five runs per binary on 100,000 rows, reversing the order on alternate
runs and excluding setup. Go 1.28rc1, Linux amd64, Core Ultra 9 285K,
CPU 0, `CGO_ENABLED=0`. All checksums matched. The nine ungrouped
aggregate controls stayed within 4.7% of baseline.

| Query suffix | Groups | Before | After | Speedup |
|---|---:|---:|---:|---:|
| `count` | 4 | 1,956 | 117 | 16.7× |
| `four` | 4 | 7,747 | 383 | 20.2× |
| `sixteen` | 16 | 7,511 | 955 | 7.9× |
| `wide` | 4 | 7,922 | 371 | 21.3× |
| `nullable` | 5 | 7,283 | 337 | 21.6× |
| `filtered` | 8 | 12,772 | 917 | 13.9× |
| `many` | 1,024 | 9,713 | 9,889 | 0.98× |

All queries order by key. `count` computes COUNT(*) alone. The others
also compute COUNT(v), SUM(v), MIN(v) and MAX(v). `four` and `sixteen`
use narrow keys and plain values. `wide` uses widely spaced keys and
two-byte value offsets. `nullable` varies key and value NULLs independently.
`filtered` adds SUM(w) and MAX(w) after `WHERE v >= 0 OR w < 0`.
Speedups include avoiding per-record group lookups and sharing each
group's selection across aggregates. The `many` control exceeds the
16-group limit and resumes per-record grouping.

`mise run bench:go-leaves` matched all 63 checksums between default
dispatch and software emulation. With emulation, `four`, `wide` and
`nullable` took 13.8, 14.0 and 9.1 ms respectively, slower than
the previous per-record fold.

**Dense integer GROUP BY (2026-12-17).** The `full_scan_group_` queries
compare the 16-mask implementation at `9620d8b46` with the Go direct
index for larger sets of int32 keys. Each query orders by key and
reads 100,000 rows. Times are median microseconds per query across five
runs per binary, reversing the order on alternate runs and excluding
setup. Go 1.28rc1, Linux amd64, Core Ultra 9 285K, CPU 0, `CGO_ENABLED=0`.

| Query suffix | Groups | Before | After | Speedup |
|---|---:|---:|---:|---:|
| `dense_64` | 64 | 7,752 | 368 | 21.0× |
| `dense_count` | 256 | 2,227 | 249 | 9.0× |
| `dense_filtered` | 513 | 13,792 | 975 | 14.1× |
| `many` | 1,024 | 9,683 | 1,107 | 8.7× |
| `dense_limit` | 4,096 | 16,394 | 3,277 | 5.0× |
| `sparse` | 64 | 7,819 | 7,945 | 0.98× |

`dense_64` uses shifted negative keys and single-byte value offsets.
`dense_count` counts rows by key. `dense_filtered` combines a compound
WHERE, two value columns and a NULL group. `many` and `dense_limit`
compute COUNT(*), COUNT(v), SUM(v), MIN(v) and MAX(v) on plain values.
The `sparse` control spaces its keys 65,536 apart so they all map to
the same slot and the scan resumes per-record grouping.

The gains include SIMD unpacking, reusing the group ordinals for all
aggregates, and keeping compact states through finalization. Updating
those states is scalar because several lanes can name the same group.
All 24 before-and-after checksums matched. The 12 ungrouped `multi_`
and `logic_` controls stayed within 3.8% of baseline. Among the six
small-group controls, `count` took 4.2% longer. Visiting selected
offsets directly for sparse groups helped `wide` and `nullable`,
which took 5.0% and 6.7% less time.

`mise run bench:go-leaves` matched all 68 checksums between default
dispatch and software emulation. In that separate run, default
dispatch was 1.7× to 5.4× faster on the five dense queries. The
unrelated `full_scan_logic_empty` took 5.4% longer with default dispatch.

**SIMD hash grouping on int32 keys (2026-12-17).** The `full_scan_group_`
queries compare the direct index at `77af0d125` with promotion to a
hash index on the first collision. Times are median microseconds per
query on 100,000 rows across five runs per binary, reversing the order
on alternate runs and excluding setup. All queries order by key.
Go 1.28rc1, Linux amd64, Core Ultra 9 285K, CPU 0, `CGO_ENABLED=0`.
All 16 before-and-after checksums matched.

| Query suffix | Groups | Before | After | Speedup |
|---|---:|---:|---:|---:|
| `sparse` | 64 | 7,732 | 638 | 12.1× |
| `hash_late` | 512 | 5,145 | 816 | 6.3× |
| `hash_filtered` | 1,025 | 15,436 | 1,803 | 8.6× |
| `hash_count` | 8,192 | 7,227 | 3,626 | 2.0× |
| `hash_many` | 16,384 | 40,577 | 13,948 | 2.9× |

`sparse` maps all keys to one direct slot. `hash_late` introduces
collisions halfway through the scan. `hash_filtered` combines sparse
keys, a NULL group and a compound filter over two value columns.
`hash_count` counts rows by consecutive key. The remaining queries
include both counts, SUM, MIN and MAX. The gains include keeping
compact states and fused aggregation after promotion. In a separate
`mise run bench:go-leaves` run, default dispatch was 1.15× to 6.3×
faster than software emulation on these queries. All 72 checksums matched.

Among the eleven small and dense controls, `dense_count` took 30.5%
less time with direct counting of fully selected blocks. The largest
slowdown was `nullable`, from 317 to 393 µs (24.1%). Across eleven
isolated alternating runs its medians were 317 and 319 µs (0.7%).
The other ten controls had no slowdown above 2.0% in the five-run
comparison.

**Text predicates feeding Go integer aggregates (2026-12-17).**
The `full_scan_text_` queries compare the record callback at `1369fd11c`
with shared selection bitmaps. Both versions can compare inline text
directly. The new version also reuses dictionary comparisons and feeds
the result to the existing integer folds. Times are median microseconds
per query over 100,000 rows, excluding setup, across five runs of each
binary with alternating order. Go 1.28rc1, Linux amd64, Core Ultra 9
285K, CPU 0, `CGO_ENABLED=0`. All six queries and twelve integer controls
matched checksums in every run.

| Query suffix | Workload | Before | After | Speedup |
|---|---|---:|---:|---:|
| `count` | COUNT(*) by repeated status | 3,579 | 217 | 16.5× |
| `all` | COUNT, SUM, MIN and MAX by status | 4,752 | 270 | 17.6× |
| `multi` | Text and integer tests, two value columns | 5,313 | 333 | 16.0× |
| `nested` | NOT, AND, OR and a text NULL test | 17,436 | 502 | 34.8× |
| `group` | Text equality, 64 sparse integer groups | 5,493 | 548 | 10.0× |
| `unique` | Inequality on unique short strings | 7,462 | 1,382 | 5.4× |

These ratios measure the whole execution change. In a separate
`mise run bench:go-leaves` comparison with software emulation, default
SIMD dispatch took 7.2% longer on `count` and 3.7% less time on `all`.
The other four queries ran 2.3× to 7.7× faster with default dispatch.
All 78 checksums matched. Text comparisons use the stored bytes in
both modes. Integer comparisons, grouping and reductions can use SIMD.

The largest slowdown among the twelve integer controls was 7.1% on
`multi_split`. Eleven isolated alternating runs measured 1,202 versus
1,232 µs (+2.5%). Of the six controls repeated in isolation, the largest
slowdown was 3.1% on `logic_range`. The empty selection in `logic_empty`
took 24.2 versus 23.8 µs.

**Go text ordering and LIKE prefixes (2026-12-17).** The `full_scan_prefix_`
queries compare `1acc1ace2` with stored text ordering and prefix tests
feeding the shared bitmap. Each query scans 100,000 rows. Times are
median microseconds per query across five runs per binary, alternating
order and excluding setup. Go 1.28rc1, Linux amd64, Core Ultra 9 285K,
CPU 0, `CGO_ENABLED=0`. All six queries and six existing text controls
matched checksums on every run.

| Query suffix | Predicate or workload | Before | After | Speedup |
|---|---|---:|---:|---:|
| `order` | Repeated status `>= 'shipped'` | 11,867 | 281 | 42.2× |
| `like` | Repeated status `LIKE 'ship%'` | 10,644 | 277 | 38.5× |
| `mixed` | Text range, NOT LIKE and integer comparison | 19,937 | 689 | 28.9× |
| `group` | Unicode prefix or NULL, 64 sparse integer groups | 12,144 | 727 | 16.7× |
| `unique` | Unique strings matching `LIKE '12%'` | 8,030 | 1,171 | 6.9× |
| `range` | The same strings in `['12', '13')` | 12,110 | 2,763 | 4.4× |

Text tests operate on UTF-8 bytes in both SIMD modes. The ratios above
include skipping value construction and reusing dictionary comparisons.
In a separate `mise run bench:go-leaves` run, default dispatch was 5.7×
to 8.3× faster than emulation for `mixed`, `group` and `order`. For the
other three queries the difference was within 4.4%. All 84 checksums matched.

The largest slowdown among the six controls was 5.0% for
`full_scan_text_unique` (1,291 to 1,355 µs). Its eleven-run isolated
comparison varied from 7.3% slower in an earlier series to 0.2% faster
in the final series (1,382 to 1,380 µs). The other two isolated controls,
`full_scan_text_all` and `full_scan_text_group`, were within 1%.

**Go filtered projections (2026-12-17).** The `full_scan_project_` queries
compare the record filter at `4be752cf8` with the shared selection bitmap
on a 100,000-row table. The bounded scan covers 89,968 keys. Times are
median microseconds per query including output and excluding setup, across
five alternating pairs of runs on Go 1.28rc1, Linux amd64, Core Ultra 9
285K, CPU 0, `CGO_ENABLED=0`. All seven projections and twelve aggregate
controls matched checksums in every pair.

| Query suffix | Predicate or workload | Rows returned | Before | After | Speedup |
|---|---|---:|---:|---:|---:|
| `needle` | Integer equality, separate text output | 1 | 3,564 | 26 | 137.3× |
| `range` | Nullable integer in [990, 995) | 454 | 3,506 | 140 | 25.0× |
| `text` | Dictionary text `LIKE 'ship%'` | 5,042 | 3,510 | 748 | 4.7× |
| `mixed` | Prefix, NULL and integer tests, repeated text output | 875 | 9,159 | 237 | 38.6× |
| `dense` | Nullable integer ≥ 100 | 81,819 | 9,097 | 6,348 | 1.43× |
| `bounded` | Primary-key range and integer equality | 82 | 7,433 | 173 | 43.0× |
| `all` | Unfiltered control | 100,000 | 8,022 | 7,944 | 1.01× |

These gains include avoiding per-record filter calls. Gathering and
emitting survivors still costs time proportional to the result size.
In a separate `mise run bench:go-leaves` run, all 91 checksums matched.
Default SIMD was 1.3× to 6.4× faster than emulation for the five filtered
projections with integer tests. The text-only filter uses byte comparisons
in both modes and ran 18.3% slower with default dispatch in that run.

The largest aggregate slowdowns were 8.6% for `full_scan_text_count`,
7.4% for `full_scan_text_multi` and 4.5% for `full_scan_logic_empty`.
Across eleven further pairs running just those controls, their median
times changed by +1.5%, −3.3% and −0.4%, respectively.

**Go streaming LIMIT and OFFSET (2026-12-17).** The `full_scan_stream_`
queries compare `b4cbdac7e` with bitmap skipping on a 100,000-row table.
Each scan stops when it fills the requested window or exhausts the bound.
Times are median microseconds per query over five alternating pairs of
runs, excluding setup. Go 1.28rc1, Linux amd64, Core Ultra 9 285K, CPU 0,
`CGO_ENABLED=0`. All eight queries and seven projection controls matched
checksums in every pair.

| Query suffix | Window | Rows returned | Before | After | Speedup |
|---|---|---:|---:|---:|---:|
| `first` | First row matches, LIMIT 1 | 1 | 0.953 | 0.922 | 1.03× |
| `sparse` | First match at row 87,421 | 1 | 13,071 | 38.6 | 339× |
| `offset` | Skip 70,000 qualifying rows | 20 | 13,154 | 50.7 | 260× |
| `reverse` | Descending key range, skip 710 matches | 12 | 15,472 | 84.5 | 183× |
| `mixed` | Prefix, NULL and integer tests, skip 700 | 10 | 16,663 | 981 | 17.0× |
| `tail` | Skip 85 matches, no limit | 6 | 14,902 | 54.4 | 274× |
| `dense` | Skip three matches, return a large window | 20,000 | 5,123 | 4,859 | 1.05× |
| `plain` | Unfiltered control, skip 70,000 rows | 20 | 9,640 | 9,557 | 1.01× |

The direct cursor defers bitmap setup until the second input row. The
largest gains come from skipping row reconstruction for long stretches
of rejects or offset matches. Returned rows still use the ordinary
projection. In a separate `mise run bench:go-leaves` run, all 99 checksums
matched. Default SIMD was 7.2× to 15.0× faster than software emulation
for `sparse`, `offset`, `reverse` and `tail`, and 1.7× faster for `mixed`.

The two slowest projection controls, `full_scan_project_all` and
`full_scan_project_mixed`, took 6.5% and 66.4% longer in the initial
comparison. Eleven isolated pairs measured −1.9% and +56.4%. The mixed
control varied widely over its eleven timed iterations. With 30 warmups
and 251 timed iterations per run across eleven further pairs, its median
went from 272 to 271 µs, with all pairs within 2.1%.

**Go blocking ORDER BY and top-k (2026-12-17).** Compare `1e9c0d36d`
with packed WHERE selection and a second bitmap comparison against the
worst retained first key of a full integer heap. Every scan reads the
whole bound. The existing `order_by_limit` reads one million orders.
The other rows below give the suffixes of `full_scan_sort_` on 100,000
rows. Times are median microseconds per query across five alternating
pairs of runs, excluding setup. Go 1.28rc1, Linux amd64, Core Ultra 9
285K, CPU 0, `CGO_ENABLED=0`. All nine checksums matched in every pair.

| Query | Workload | Before | After | Speedup |
|---|---|---:|---:|---:|
| `order_by_limit` | Top 100 orders by amount, then id | 32,417 | 957 | 33.9× |
| `sparse` | Top 20 of 909 qualifying rows | 4,563 | 81 | 56.3× |
| `dense` | Top 30 of 81,819 matches, skip 10 | 5,536 | 125 | 44.2× |
| `ties` | Repeated first keys, descending id | 5,142 | 140 | 36.8× |
| `mixed` | Text prefix, NULL and integer tests | 10,144 | 1,182 | 8.6× |
| `full` | Sort and return all 909 matches | 4,703 | 277 | 17.0× |
| `plain` | Unfiltered top 100 | 3,577 | 202 | 17.7× |
| `replacing` | Every qualifying row improves the heap | 21,902 | 19,189 | 1.14× |
| `unbounded` | Unfiltered full sort control | 41,134 | 41,055 | 1.00× |

Skipping row decoding and heap offers matters most when few rows can
improve the heap. With increasing keys sorted descending (`replacing`),
each candidate still requires a heap operation. A separate comparison
of the same binary with default SIMD and software emulation measured
935 versus 13,750 µs for `order_by_limit` (14.7×). All 107 checksums
matched in `mise run bench:go-leaves`.

Grouping also consumes the shared bitmap words. In five pairs the
`full_scan_group_` controls `four`, `dense_filtered` and `hash_many`
were 0.5%, 3.2% and 5.9% slower, respectively. For `hash_many` eleven
further pairs with ten warmups and 51 timed iterations per run measured
13,808 versus 13,940 µs (1.0% slower). The separate default SIMD run
took 5.6% longer than emulation on that control.

**Go 64-bit integer kernels (2026-12-17).** Compare `4cb3b46f8` with
the shared packed paths for int32 and int64. The `full_scan_wide_`
queries use 100,000 rows with a nullable bigint measure, a narrow range
of bigint keys above 2³², sparse keys spaced 2³² apart and an int32
measure. Times are median microseconds per query across five alternating
pairs, excluding setup. Go 1.28rc1, Linux amd64, Core Ultra 9 285K,
CPU 0, `CGO_ENABLED=0`. All nine checksums matched in each pair.

| Query | Workload | Before | After | Speedup |
|---|---|---:|---:|---:|
| `plain` | Filter, count and extrema on one bigint | 4,885 | 156 | 31.2× |
| `offset` | Compressed keys, extrema and int32 sum | 5,494 | 195 | 28.1× |
| `mixed` | Compound predicate over both widths | 7,870 | 360 | 21.9× |
| `sum` | Exact decimal sum, count and extrema | 6,721 | 1,503 | 4.5× |
| `dense` | 512 adjacent keys and NULL | 9,039 | 1,036 | 8.7× |
| `hash` | 512 keys with identical low words | 8,395 | 999 | 8.4× |
| `topk` | Filter, skip 10, return 20 by descending value | 5,445 | 210 | 25.9× |

`sum` still visits each selected value in scan order for decimal work.
The other queries can reduce extrema or test keys without constructing
a value per row. In a separate `mise run bench:go-leaves` comparison,
all 114 checksums matched. Default SIMD was 5.0× to 31.9× faster than
software emulation on these seven queries. This compares two executions
of the same packed code, so the ratios include the cost of emulation.

The existing int32 controls `full_scan_group_dense_filtered` and
`full_scan_group_hash_many` took 2.7% and 2.3% longer. Eleven further
alternating pairs with 12 warmups and 101 and 51 timed iterations,
respectively, measured 1,007 versus 1,025 µs (+1.8%) and 13,296 versus
13,333 µs (+0.3%). The index probes and compact statistics retain the
column's word width.

**Go 16-bit integer kernels (2026-12-17).** Compare `6e6d87dd1` with
the packed paths for int16. The `full_scan_small_` queries read 100,000
rows with a nullable smallint measure, one-byte offsets for nearby
keys, and sparse keys spaced 1,024 apart. Times are median microseconds
per query over five alternating pairs, excluding setup. Go 1.28rc1,
Linux amd64, Core Ultra 9 285K, CPU 0, `CGO_ENABLED=0`. All twelve
checksums matched in every pair.

| Query | Workload | Before | After | Speedup |
|---|---|---:|---:|---:|
| `plain` | Filter and four aggregates on plain slots | 6,126 | 73.4 | 83.5× |
| `offset` | Four aggregates with a `<>` filter on compressed keys | 6,913 | 72.4 | 95.5× |
| `mixed` | Compound filter and aggregates across three widths | 7,818 | 386 | 20.3× |
| `four` | Four group bitmaps | 7,111 | 383 | 18.6× |
| `dense` | 201 adjacent keys and NULL | 7,755 | 529 | 14.7× |
| `hash` | 64 keys with direct index collisions | 8,026 | 740 | 10.9× |
| `stream` | Reverse scan, skip 5,000 matches and return 20 | 913 | 10.1 | 90.4× |
| `topk` | Filter, skip 10, return 20 by descending value | 4,575 | 121 | 37.9× |

These timings include avoiding per-row decoding. The int32 controls
`full_scan_multi_offsets` and `full_scan_group_dense_filtered` moved
−0.4% and +1.5%. The int64 controls `full_scan_wide_mixed` and
`full_scan_wide_hash` moved +0.5% and −1.7%.

`mise run bench:go-leaves` matched all 122 checksums. The same packed
binary with default SIMD ran the eight new cases 1.9× to 29.0× faster
than with software emulation. Two existing cases were slower with
default SIMD in that run. In seven further runs per configuration
with 30 warmups, `full_scan_prefix_like` (201 iterations) took 268,
266 and 267 µs for the previous commit, current default and current
emulation respectively. `full_scan_stream_first` (25,001 iterations)
took 1.60, 1.62 and 1.58 µs in the same order.

**Go float32 and float64 kernels (2026-12-17).** Compare `3919bc090` with
the shared float selection and reduction kernels. The `full_scan_float_`
queries read 100,000 rows with nullable real and double precision values.
The data are small integers so every partial sum is exactly representable.
Aggregate queries cast float results to text for the benchmark checksum.
Times are median microseconds per query over five alternating pairs,
excluding setup, on Go 1.28rc1, Linux amd64, Core Ultra 9 285K, CPU 0,
`CGO_ENABLED=0`. All eight queries and four controls matched checksums
in every pair.

| Query | Workload | Before | After | Speedup |
|---|---|---:|---:|---:|
| `real` | Real comparison, count and extrema | 4,848 | 336 | 14.4× |
| `double` | Double precision comparison, count, sum, average and extrema | 5,775 | 445 | 13.0× |
| `mixed` | Compound filter and aggregates on floats and integers | 7,938 | 1,195 | 6.6× |
| `four` | Four integer group bitmaps | 6,513 | 1,949 | 3.3× |
| `dense` | 201 adjacent integer keys | 6,797 | 1,466 | 4.6× |
| `hash` | 64 integer keys spaced 4,096 apart | 6,396 | 1,099 | 5.8× |
| `stream` | Reverse scan, skip 5,000 matches and return 20 | 898 | 35.3 | 25.4× |
| `topk` | Filter on real and rank by double precision | 4,642 | 519 | 9.0× |

These results include avoiding per-row decoding. In a separate
`mise run bench:go-leaves` comparison, default SIMD ran the new queries
8.4× to 19.3× faster than software emulation of the same kernels. All
130 checksums matched. Three older cases ran slower with default SIMD
in that comparison. Two integer controls also varied in the short
before/after runs. Seven longer runs per configuration with 30 warmups
gave the following medians in microseconds. The other two controls,
`full_scan_small_hash` and `full_scan_wide_mixed`, moved −0.4% and −2.5%
in the original pairs.

| Control | Iterations | Before | After | After, emulated |
|---|---:|---:|---:|---:|
| `full_scan_group_dense_filtered` | 151 | 1,003 | 1,015 | 6,070 |
| `full_scan_small_plain` | 1,001 | 73.7 | 73.5 | 2,089 |
| `full_scan_prefix_unique` | 151 | 1,174 | 1,182 | 1,198 |
| `full_scan_project_text` | 151 | 765 | 769 | 761 |
| `full_scan_nullable_offset_filter` | 3,001 | 31.34 | 31.35 | 31.27 |

**Go floating-point grouping keys (2026-12-17).** Compare `6de490247` with
the single-key grouping lane for stored float32 and float64 keys.
The `full_scan_fgroup_` queries group 100,000 rows by exact quarter steps
and return the key as text for the checksum. All operands have stored
slots. Times are median microseconds per query over five alternating
pairs, excluding setup, on Go 1.28rc1, Linux amd64, Core Ultra 9 285K,
CPU 0, `CGO_ENABLED=0`. All ten checksums matched in every pair.

| Query | Workload | Before | After | Speedup |
|---|---|---:|---:|---:|
| `real_four` | Four real keys with integer aggregates | 32,022 | 884 | 36.2× |
| `double_four` | Four double precision keys with filtered float aggregates | 37,639 | 2,438 | 15.4× |
| `real_hash` | 97 selected real keys and NULL | 27,275 | 1,337 | 20.4× |
| `double_hash` | 193 double precision keys and NULL, mixed measures | 58,608 | 2,242 | 26.1× |
| `real_promote` | Four groups growing to 1,024 halfway through the scan | 28,828 | 2,083 | 13.8× |
| `double_many` | 8,192 groups ordered by key | 40,369 | 12,320 | 3.3× |

These timings include the switch to the columnar lane and the cost of
ordering and returning each group. The integer-key controls
`full_scan_float_four`, `full_scan_float_hash`, `full_scan_group_dense_filtered`
and `full_scan_small_hash` moved +2.6%, +1.8%, +1.5% and −0.9%.

With the same binary, `mise run bench:go-leaves` matched all 136 checksums.
The six new cases ran 1.45× to 11.8× faster with hardware SIMD than with
software emulation. Only `full_scan_prefix_like` ran more than 5% slower
with hardware in that run. Seven longer runs per configuration with 30
warmups and 301 iterations gave medians of 264 µs before, 266 µs after
and 267 µs with emulation.

**Go text grouping keys (2026-12-17).** Compare `6117f786f` with the
single-key grouping lane for stored text. The `full_scan_tgroup_`
queries group 100,000 rows and order the result by key. Times are
median microseconds per query over five alternating pairs, excluding
setup, on Go 1.28rc1, Linux amd64, Core Ultra 9 285K, CPU 0,
`CGO_ENABLED=0`. All ten checksums matched in every pair.

| Query | Workload | Before | After | Speedup |
|---|---|---:|---:|---:|
| `count` | Four dictionary groups including NULL, COUNT(*) and COUNT(k) | 28,407 | 216 | 131.4× |
| `four` | Four dictionary groups with fused integer measures | 38,487 | 489 | 78.7× |
| `prefix` | Dictionary keys filtered by a prefix or an integer comparison | 30,551 | 598 | 51.1× |
| `plain` | 193 plain keys with fused integer measures | 40,271 | 1,235 | 32.6× |
| `mixed` | 193 plain keys with filtered real and integer measures | 41,275 | 1,604 | 25.7× |
| `many` | 8,192 multibyte keys, COUNT(*) and SUM | 39,756 | 6,747 | 5.9× |

These gains include avoiding row materialization and reusing the group
ordinal for each selected dictionary code on a leaf. Exact text lookup
uses a Go string map. The controls `full_scan_fgroup_real_four`,
`full_scan_float_hash`, `full_scan_group_dense_filtered` and
`full_scan_small_hash` moved −1.4%, −1.0%, −1.5% and −0.9%.

With the same binary, `mise run bench:go-leaves` matched all 142 checksums.
Hardware SIMD accelerated selection and numeric processing by 3.1× to
5.2× end to end for `four`, `prefix`, `plain` and `mixed` over emulation.
The count-only case took 1.6% longer and `many` took 3.8% less time.
Three existing queries took over 5% longer with hardware in the short
run. Seven longer runs per configuration with 30 warmups gave the
following medians in microseconds.

| Query | Iterations | Before | After | Emulated |
|---|---:|---:|---:|---:|
| `full_scan_logic_empty` | 4,001 | 24.87 | 24.32 | 23.97 |
| `full_scan_prefix_like` | 301 | 266.04 | 265.98 | 266.13 |
| `full_scan_stream_first` | 50,001 | 1.519 | 1.548 | 1.538 |

**Go multi-column grouping (2026-12-18).** Compare `45bea621b` with the
grouped lane for tuples of stored columns. Each `full_scan_mgroup_` query
groups 100,000 rows and orders the result by all key columns. Times are
median microseconds per query over five alternating pairs, excluding setup,
on Go 1.28rc1, Linux amd64, Core Ultra 9 285K, CPU 0, `CGO_ENABLED=0`.
All ten checksums matched in every pair.

| Query | Workload | Before | After | Speedup | Hardware vs emulated |
|---|---|---:|---:|---:|---:|
| `pair` | 20 smallint and integer pairs | 30,240 | 2,502 | 12.1× | 2.75× |
| `wide` | 340 filtered groups using all three integer widths | 25,189 | 2,126 | 11.8× | 4.44× |
| `text` | 12 pairs of nullable dictionary keys | 41,204 | 2,269 | 18.2× | 1.17× |
| `mixed` | 176 text, real and smallint groups with a prefix or numeric filter | 61,610 | 3,143 | 19.6× | 3.98× |
| `plain` | 772 plain text and smallint pairs | 39,551 | 3,996 | 9.9× | 1.81× |
| `many` | 8,188 numeric pairs with COUNT and SUM | 32,007 | 9,408 | 3.4× | 1.17× |

The before-and-after comparison includes eliminating input materialization
and sharing one group lookup across all measures. The last column compares
the same binary in `mise run bench:go-leaves` with hardware SIMD and with
software emulation. All 148 checksums matched. Selection, numeric key
unpacking and numeric reductions can use SIMD. Tuple encoding and exact
lookup use ordinary Go operations.

The single-key controls `full_scan_fgroup_real_four`,
`full_scan_group_dense_filtered`, `full_scan_small_hash` and
`full_scan_tgroup_four` moved −0.8%, −0.4%, +4.2% and +1.9%. Seven
longer runs of the float and smallint controls with 30 warmups and 151
iterations moved +3.8% and +0.2%, respectively. Three other workloads
took over 5% longer with hardware than emulation in the short run.
Seven longer runs with ten warmups gave these medians in microseconds.

| Query | Iterations | Before | After | Emulated |
|---|---:|---:|---:|---:|
| `full_scan_stream_dense` | 31 | 4,610 | 4,613 | 4,780 |
| `full_scan_stream_plain` | 21 | 9,168 | 9,218 | 9,262 |
| `full_scan_tgroup_count` | 501 | 230 | 228 | 232 |

**Go grouping by expressions (2026-12-18).** Compare `a5822e948` with
the packed scan for computed keys. The first three queries already used
columnar grouping with per-record expression evaluation. The last three
previously used ordinary grouping. Each `full_scan_egroup_` query scans
100,000 rows, computes COUNT, SUM, MIN and MAX, and orders by the keys.
Times are median microseconds per query over five alternating pairs,
excluding setup, on Go 1.28rc1, Linux amd64, Core Ultra 9 285K, CPU 0,
`CGO_ENABLED=0`. All ten checksums matched in every pair.

| Query | Grouping keys | Before | After | Speedup | Hardware vs emulated |
|---|---|---:|---:|---:|---:|
| `bucket` | 100 integer ranges from `n/1000` | 7,865 | 3,282 | 2.40× | 1.41× |
| `mod` | 31 bigint remainders after filtering | 6,955 | 1,633 | 4.26× | 3.78× |
| `case` | Five groups from a CASE guarding division | 10,474 | 4,517 | 2.32× | 1.15× |
| `float` | 23 real values from `x*2::real` | 60,780 | 3,921 | 15.50× | 1.83× |
| `text` | Three groups from `lower(s)`, including NULL | 46,427 | 1,621 | 28.65× | 1.29× |
| `mixed` | 105 filtered tuples of `lower(s), k, n%7` | 38,701 | 5,817 | 6.65× | 1.12× |

The last column isolates hardware SIMD in `mise run bench:go-leaves`.
All 154 checksums matched. Selection, integer input unpacking and
reductions can use SIMD. The scalar evaluator computes keys only for
survivors. In the text case it computes each reached dictionary entry
once per leaf, replaying the evaluation cost for repeats.

The stored-key controls `full_scan_fgroup_real_four`, `full_scan_mgroup_pair`,
`full_scan_small_hash` and `full_scan_tgroup_four` moved −1.9%, −3.4%,
+2.8% and +3.8%. Three other workloads took over 5% longer with hardware
than emulation in the short run. Seven longer runs with five warmups
gave these medians in microseconds.

| Query | Iterations | Before | After | Emulated |
|---|---:|---:|---:|---:|
| `full_scan_project_text` | 201 | 761.9 | 764.7 | 763.4 |
| `full_scan_sort_unbounded` | 11 | 40,459 | 40,523 | 40,548 |
| `full_scan_text_all` | 501 | 267.4 | 268.1 | 267.4 |

**Go computed aggregate operands (2026-12-18).** Compare `fb4daede4`,
which evaluated operands per record, with 256-row batches that feed
the existing packed reductions. Each `full_scan_operand_` query scans
100,000 rows. The integer product uses nullable prices from −5,000 to
5,000 and quantities from −20 to 20. All these products fit in int32.
Larger factors can need wider overflow checks. Times are median
microseconds per query over five alternating pairs, excluding setup,
on Go 1.28rc1, Linux amd64, Core Ultra 9 285K, CPU 0, `CGO_ENABLED=0`.
All twelve checksums matched in every pair.

| Query | Workload | Before | After | Speedup | Hardware vs emulated |
|---|---|---:|---:|---:|---:|
| `product` | SUM of price times quantity | 3,548 | 114 | 31.01× | 47.09× |
| `fused` | COUNT, SUM, MIN and MAX of the same product | 8,864 | 137 | 64.71× | 49.91× |
| `filtered` | Shared product, addition, subtraction and a stored measure after WHERE | 13,672 | 394 | 34.74× | 40.94× |
| `case` | SUM of integer division guarded by CASE | 5,458 | 4,181 | 1.31× | 1.88× |
| `float` | Four reductions on a double precision product | 9,405 | 2,836 | 3.32× | 2.68× |
| `groups` | Four integer groups with four product reductions | 11,829 | 462 | 25.63× | 34.50× |
| `dense` | 257 integer groups after filtering | 7,891 | 424 | 18.60× | 12.62× |
| `mixed` | Computed key, four product reductions and a stored SUM | 13,761 | 3,219 | 4.27× | 2.80× |

The speedup includes sharing values and eliminating per-record work.
The last column compares the same binary with hardware SIMD and Go's
software emulation in `mise run bench:go-leaves`. All 162 checksums
matched. The CASE and floating-point expressions still use scalar
evaluation with batched input or reduction kernels.

The four controls `full_scan_egroup_bucket`, `full_scan_fgroup_real_four`,
`full_scan_mgroup_pair` and `full_scan_tgroup_four` moved −3.3%, −1.2%,
+3.5% and −0.7%. We repeated the multi-column control and the four scans
that took over 5% longer with hardware than emulation in the short
comparison. Seven longer runs with 20 warmups gave these medians in
microseconds.

| Query | Iterations | Before | After | Emulated |
|---|---:|---:|---:|---:|
| `full_scan_logic_empty` | 4,001 | 25.24 | 25.18 | 25.20 |
| `full_scan_mgroup_pair` | 51 | 2,373 | 2,400 | 7,039 |
| `full_scan_prefix_like` | 501 | 266.0 | 269.5 | 268.8 |
| `full_scan_project_text` | 201 | 767.3 | 762.9 | 766.0 |
| `full_scan_stream_first` | 100,001 | 1.492 | 1.429 | 1.441 |

**Go floating-point operand arithmetic (2026-12-18).** Compare
`1d6052f15` with direct SIMD arithmetic feeding the existing ordered
reductions. Each query scans 100,000 rows. Times are median microseconds
per query over five alternating pairs, excluding setup, on Go 1.28rc1,
Linux amd64, Core Ultra 9 285K, CPU 0, `CGO_ENABLED=0`. All twelve
checksums matched in every pair.

| Query | Workload | Before | After | Speedup | Hardware vs emulated |
|---|---|---:|---:|---:|---:|
| `full_scan_foperand_real` | SUM of a real product | 2,705 | 539 | 5.02× | 13.91× |
| `full_scan_foperand_shared` | COUNT, SUM, AVG, MIN and MAX of a real product | 3,398 | 1,034 | 3.29× | 9.59× |
| `full_scan_operand_float` | Four reductions on a double precision product | 2,813 | 607 | 4.63× | 27.23× |
| `full_scan_foperand_divide` | Double precision division with zero divisors filtered out | 2,742 | 898 | 3.05× | 25.03× |
| `full_scan_foperand_mixed` | Mixed-width multiplication, addition and subtraction | 4,385 | 1,289 | 3.40× | 32.87× |
| `full_scan_foperand_constant` | SUM of a double precision column times a constant | 10,322 | 378 | 27.32× | 28.78× |
| `full_scan_foperand_groups` | Five real product reductions across four groups | 4,120 | 1,816 | 2.27× | 13.93× |
| `full_scan_foperand_dense` | Five double precision product reductions across 257 filtered groups | 2,924 | 2,032 | 1.44× | 12.28× |

The constant case also avoids a per-row numeric literal cast. The last
column compares the same binary on hardware and with software emulation
in `mise run bench:go-leaves`. All 169 checksums matched. These queries
vectorize independent arithmetic operations. Each group's SUM and AVG
still consume rounded products in scan order.

The controls `full_scan_egroup_float`, `full_scan_fgroup_real_four`,
`full_scan_operand_fused` and `full_scan_operand_case` moved −0.4%,
−0.5%, −3.0% and +3.6%. The CASE control remained 3.2% slower in seven
longer runs with ten warmups. The short run's 5.1% hardware slowdown
against emulation on `full_scan_prefix_unique` did not persist.

| Query | Iterations | Before | After | Emulated |
|---|---:|---:|---:|---:|
| `full_scan_operand_case` | 31 | 4,172 | 4,307 | 8,011 |
| `full_scan_prefix_unique` | 151 | 1,178 | 1,180 | 1,195 |

**Go typed aggregate batches (2026-12-18).** Compare `aaa0ec49f`, which
encoded computed operands as temporary page regions, with native numeric
columns ([layout-classes.md §7.6](layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)).
Both use hardware SIMD. The new `full_scan_operand_typed` query shares a
selection across integer and double products with independent NULLs and a
stored measure. All 18 queries use 100,000 rows. Times are median µs per
query over five alternating process pairs, with ten warmups and 61 timed
iterations per process, excluding setup. Go 1.28rc1, Linux amd64, Core Ultra
9 285K, CPU 0, `CGO_ENABLED=0`. All 90 checksum comparisons matched.

| Query | Before | After | Time change |
|---|---:|---:|---:|
| `full_scan_operand_product` | 132.2 | 107.6 | −18.6% |
| `full_scan_operand_fused` | 163.6 | 121.2 | −26.0% |
| `full_scan_operand_filtered` | 395.3 | 332.4 | −15.9% |
| `full_scan_operand_groups` | 462.6 | 374.5 | −19.0% |
| `full_scan_operand_dense` | 514.4 | 480.8 | −6.5% |
| `full_scan_operand_typed` | 1,220.8 | 1,157.9 | −5.1% |
| `full_scan_operand_float` | 627.6 | 592.1 | −5.7% |
| `full_scan_foperand_mixed` | 1,280.7 | 1,188.5 | −7.2% |
| `full_scan_foperand_constant` | 370.5 | 331.0 | −10.6% |

The other nine medians moved between −2.0% and +0.6%. In particular,
the stored-column control `full_scan_fgroup_real_four` went from 901.7 to
886.6 µs. The 5.3% slowdown in an earlier short run did not persist.
The integer product timings varied most among the improvements. The fused
query took 16–40% less time across the five pairs. The Go benchmark
executable's `.text` section grew by 12,128 bytes (0.11%).

**Go typed arithmetic, filtering and projection (2026-12-18).** Compare
`6bed16bf3` with [native expression evaluation](layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs)
on packed leaves. Both binaries use hardware SIMD where available. Nested
expressions use checked scalar operators over typed columns. The window
query scans backward with OFFSET 20,000 and LIMIT 50. The float query
filters on mixed-width arithmetic and projects integers. The sort query
feeds a top-25 heap.

Median of five process means, µs per query, with alternating binary order,
three warmups and 11 timed iterations per process, excluding setup.
Go 1.28rc1, Linux amd64, Core Ultra 9 285K, CPU 0, `CGO_ENABLED=0`.
Each query reads a 100,000-row scratch table.

| Query | Before | After | Time change |
|---|---:|---:|---:|
| `full_scan_typed_project` | 12,951.4 | 5,564.3 | −57.0% |
| `full_scan_typed_filter` | 6,129.3 | 1,533.3 | −75.0% |
| `full_scan_typed_window` | 4,837.6 | 836.7 | −82.7% |
| `full_scan_typed_float` | 11,733.9 | 2,044.9 | −82.6% |
| `full_scan_typed_aggregate` | 11,430.4 | 2,787.0 | −75.6% |
| `full_scan_typed_sort` | 7,013.7 | 1,552.4 | −77.9% |

The existing fused integer and real operand controls moved +0.1% and
−0.3%. The four shorter controls varied widely. For example, the first
row took 64% less time in the short run and 6% more in a seven-pair
repeat with 25,001 iterations. The following longer repeat used eight
alternating pairs with 50 warmups per process. Sparse streaming was
slower in five of eight pairs, with changes ranging from −5.9% to +11.1%.

| Control | Iterations | Before | After | Time change |
|---|---:|---:|---:|---:|
| `full_scan_stream_first` | 100,001 | 1.448 | 1.458 | +0.6% |
| `full_scan_stream_sparse` | 5,001 | 38.96 | 40.76 | +4.6% |
| `full_scan_project_needle` | 5,001 | 26.15 | 25.89 | −1.0% |
| `full_scan_logic_nested` | 501 | 265.2 | 264.0 | −0.4% |

All 120 checksum comparisons matched. The benchmark executable's
`.text` section grew by 18,464 bytes (0.17%).

**Go numeric results between operators (2026-12-18).** Compare
`d8530c826` with [owned typed batches](layout-classes.md#76-how-a-core-may-vectorize-and-what-each-route-costs).
The derived query projects a window after filtering a computed column.
The chain query reduces two nested derived tables. The inline CTE uses
mixed-width float arithmetic. Two scalar subqueries filter the same
materialized CTE independently. The membership query searches for a
missing integer. The correlated control runs 2,000 primary-key lookups.

Median of five process means, µs per query, alternating binary order,
three warmups and 11 timed iterations, excluding setup. Each query uses
a 100,000-row scratch table. Go 1.28rc1, Linux amd64, Core Ultra 9 285K,
CPU 0, `CGO_ENABLED=0`. All 60 checksum comparisons matched.

| Query | Before | After | Time change |
|---|---:|---:|---:|
| `full_scan_relation_derived` | 12,717.5 | 2,989.0 | −76.5% |
| `full_scan_relation_chain` | 19,722.8 | 3,076.2 | −84.4% |
| `full_scan_relation_inline` | 21,508.0 | 3,106.9 | −85.6% |
| `full_scan_relation_shared` | 29,478.9 | 3,005.1 | −89.8% |
| `full_scan_relation_in` | 8,847.8 | 3,372.6 | −61.9% |
| `full_scan_relation_correlated` | 4,760.0 | 4,709.8 | −1.1% |

Allocating batches for point lookups increased the correlated control's
median by 10.7% in an earlier run. The final build skips those allocations.
The six `full_scan_typed_` controls moved between −1.5% and +3.7%, with
the largest increase on `full_scan_typed_aggregate`. A longer check with
eight alternating pairs, ten warmups and 61 iterations measured +1.6%
on that aggregate (2,695.8 to 2,738.1 µs) and −1.5% on the correlated
control (4,503.2 to 4,436.2 µs). All 16 additional checksums matched.
The benchmark executable's `.text` section grew by 26,496 bytes (0.24%).

**In-memory churn.** `mise run bench:memory_churn` runs the three core workers sequentially over
[one shared workload](../../bench/corpus/memory_churn.toml): an in-memory database is loaded, then
takes single-row autocommit commits (a plain update, an update of an indexed column and an insert, in
rotation). Each round builds a fresh database; the sample is the churn loop divided by its commits,
after one warmup, median of five. Each worker also prints the committed `storage_bytes` after the load
and after the churn and the final row checksum, and the task fails unless every round and every core
report the same three values, so it doubles as a cross-core check of the in-memory page counts
([memory.md](memory.md) §8.2.1). `JED_MEMORY_CHURN_ROOT` points it at another checkout's cores for a
baseline. First numbers: [incremental-reclaim.md §10.11](incremental-reclaim.md).

**GiST storage.** `mise run bench:gist` runs the three core workers sequentially over
[one shared workload](../../bench/corpus/gist.toml). Each generates a compact image with
2,000 distinct integer keys and an empty recovery manifest. Each iteration starts
from a fresh local copy with locking and fsync disabled and the OS cache warm.
The first copy measures open, open through the first point lookup, an insert into
a different table, reopen after that commit, and an indexed update of the highest
key. On a second copy the worker inserts a duplicate of the middle key, reopens
and deletes the original row. On a third copy `gist_ordered_insert` measures
inserting a row whose primary key and GiST key both exceed the previous maximum.
Both insert timings start from identical bytes on freshly opened handles.
The ordered case reopens and probes both the old and new maximum keys.
Each mutation includes commit. Setup, copying, closing, process startup and the
final verification of reopened copies are outside the samples. Three warmups
precede eleven samples.

Set `JED_GIST_WORKLOAD=bench/corpus/gist_expression.toml` to repeat the same mutations
and lookups with a functional key `(v + 1)`. Each probe and verification query uses
the corresponding shifted value. Both workloads have the same expected row IDs.

Set `JED_GIST_WORKLOAD=bench/corpus/gist_random.toml` for a tree filled by 20,000 scattered single-row
inserts instead of a bulk build. Page-sized nodes and the v95 insert rule ([gist.md §§3 and 4.1](gist.md))
moved its medians as follows (milliseconds, 2026-12-26, against `778766942`):

| lane | Go before | Go after | Rust before | Rust after |
|---|---|---|---|---|
| `gist_open_probe` | 45.127 | 0.404 | 28.344 | 0.127 |
| `gist_edit` | 33.771 | 1.521 | 21.679 | 0.376 |
| `gist_delete` | 3.443 | 0.820 | 2.267 | 0.287 |
| `gist_insert` | 0.523 | 1.210 | 0.455 | 0.300 |

On the bulk-built `gist.toml` the first probe is about level (Go 0.214 to 0.179, Rust 0.156 to 0.140) and
updating the highest key is slower (Go 0.183 to 0.286, Rust 0.157 to 0.257), since an edit decodes and
rewrites a full leaf.

Use `JED_GIST_WORKLOAD=bench/corpus/btree_expression_calls.toml` with the same
driver to measure a **B-tree** lookup on `band64(abs(v))`. The outer call is
registered by the layouts extension. With one matching row out of 2,000, the
median reopen plus lookup (`gist_open_probe`, milliseconds, 2026-12-13) went
from 0.620 to 0.183 in Go, 0.615 to 0.143 in Rust and 3.399 to 0.707 in
TypeScript. The baseline was `d2ba131fb`, which scanned the table. Both runs
used three warmups and eleven samples and checked the same result and mutations.

Use `JED_GIST_WORKLOAD=bench/corpus/gist_array_probe.toml` for an `i64[]`
probe on the `layouts` extension's GiST index over 2,000 `band64` rows.
One of two bands matches one row. Set `JED_GIST_FALLBACK=1` to call the
same function by name and scan the table. On 2026-12-13, median reopen plus
lookup in milliseconds (scan → indexed operator) was Go 0.350 → 0.204,
Rust 0.377 → 0.200 and TypeScript 0.910 → 0.686. Both runs used the same
build with three warmups and eleven samples. The driver checks matching
answers and identical database images across cores after mutations.

Use `JED_GIST_WORKLOAD=bench/corpus/array_shape.toml` with the same file
driver to measure array construction. The query stacks two copies of a
two-by-two matrix in each of 2,000 rows and sums one element. The driver
also verifies a stored matrix with a zero lower bound after an update.
On 2026-12-13, median reopen and query times in milliseconds before
(`36b340875`) and after consolidating shape validation were Go 1.317 → 1.244,
Rust 1.106 → 1.011 and TypeScript 3.309 → 3.307. Both runs used seven warmups
and 21 samples, with the same answers and matching files across cores.

Use `JED_GIST_WORKLOAD=bench/corpus/type_modifiers.toml` to measure a fresh
plan with numeric, varchar and registered length modifiers. On 2026-12-13
the median reopen and query times in milliseconds before (`44ea78479`) and
after generalizing argument lists were Go 0.112 → 0.160, Rust 0.082 → 0.083
and TypeScript 0.292 → 0.301. Both runs used 25 warmups and 151 samples
with `GOMAXPROCS=4`. All answers and file images matched. Go's second open
in the same workload fell from 0.136 to 0.066 ms. Reversing run order
reproduced both shifts. With `GOGC=500`, Go's first open and query took
0.095 → 0.092 ms. Running the same one-shot query on an open in-memory Go
database took 45.33 → 45.28 µs and 359 allocations per query in both
builds (median of five runs).

Set `JED_GIST_WORKLOAD=bench/corpus/gist_cast_probe.toml` to measure resolution
of fourteen nested casts to i64 in the projection of a one-row lookup with
the `layouts` extension loaded. Reopening forces a fresh plan. On 2026-12-12,
median `gist_open_probe` in milliseconds before (`2eefa0013`) and after
reusing the source type across probes was Go 11.170 → 0.372, Rust
2.904 → 0.285 and TypeScript 7.209 → 1.234. These numbers include open and
execution. The deliberately deep cast chain exercises repeated planning work.

Set `JED_GIST_WORKLOAD=bench/corpus/gist_predicate.toml` to load the same `layouts`
extension as the corpus and measure a selective three-argument `band_near` probe.
Use `JED_GIST_FALLBACK=1` for the paired scan on the same index and data. Wrapping the
predicate in `coalesce(…, false)` preserves the selected rows while hiding the bound. Compare
`gist_open_probe` with `mise run bench:diff`. Both variants check the same answer
before and after mutation. Median open and probe in milliseconds, scan → indexed
(three warmups and eleven samples on this checkout, 2026-12-12) was Go 0.589 → 0.416,
Rust 0.407 → 0.268 and TypeScript 1.447 → 0.929.

Use `JED_GIST_WORKLOAD=bench/corpus/gist_join.toml` with the same fallback switch to
join 40 outer rows against those 2,000 keys. Each probe supplies its own target and
`f32` radius. The paired scan uses the same rows and the same scalar predicate.
Median open and join in milliseconds, scan → indexed (same run conditions) was
Go 11.403 → 2.157, Rust 16.766 → 3.269 and TypeScript 25.296 → 6.404.

Use `JED_GIST_WORKLOAD=bench/corpus/gist_nearest.toml` for the five nearest
of 2,000 host keys, with the primary key breaking ties. The same fallback
switch orders by the distance function directly to force an exhaustive sort.
Both paths verify the original window and the window after inserting a duplicate
and deleting the original center key. Median open and probe in milliseconds,
sort → indexed (three warmups and eleven samples on 2026-12-12) was
Go 0.733 → 0.282, Rust 0.618 → 0.260 and TypeScript 1.892 → 1.215.

Use `JED_GIST_WORKLOAD=bench/corpus/gist_edit.toml` to measure the search for
one old host key in the middle of the tree. Both update and delete select by
primary key. Only the second copy also contains a duplicate of the old key.
The reopened copies must show the moved key and the surviving duplicate.

Median commit times in milliseconds for that workload on 2026-12-12, before
(`9bf9843ff`) and after charging every visit. Each pair is a single run of
eleven samples per version. Times include run-to-run noise.

| Core | Update | Insert | Delete |
| --- | ---: | ---: | ---: |
| Go | 3.808 → 4.414 | 0.758 → 0.606 | 3.675 → 3.577 |
| Rust | 5.094 → 5.003 | 0.437 → 0.442 | 5.003 → 4.939 |
| TypeScript | 7.238 → 7.539 | 0.912 → 0.869 | 6.704 → 7.812 |

The same lookup with `JED_GIST_WORKLOAD=bench/corpus/gist_edit_mixed.toml`
indexes `v` twice, first with the opaque `band_eq_ops`, then the canonical
`band_ops`. The second key alone can rule out a branch during removal.

**Canonical union pruning.** The following medians in milliseconds compare
the accounting change (`fe745c5c2`) with pruning for the single-key workload.
For the mixed key the baseline is `9bf9843ff`, so that comparison includes
accounting too. Both use the same three warmups and eleven samples above.
The file hashes for both copies matched across versions and cores. A faster
removal changes how much of the tree the writer reads, with identical writes.

| Core | Single update | Single delete | Mixed update | Mixed delete |
| --- | ---: | ---: | ---: | ---: |
| Go | 4.414 → 0.618 | 3.577 → 0.546 | 3.647 → 0.418 | 3.786 → 0.388 |
| Rust | 5.003 → 0.492 | 4.939 → 0.421 | 5.325 → 0.499 | 5.247 → 0.429 |
| TypeScript | 7.539 → 1.543 | 7.812 → 1.331 | 7.970 → 1.506 | 7.196 → 1.348 |

The TypeScript insert rose from 0.869 to 1.275 ms on the single-key run.
In a longer comparison of `9bf9843ff` with both changes (same single-key
workload, 30 warmups and 51 samples), it rose from 1.179 to 1.285 ms.
Inserts use the penalty path and get no removal pruning. In that longer
comparison the update and delete respectively took 3.310 → 0.512 and
3.298 → 0.540 ms in Go, 5.937 → 0.642 and 5.900 → 0.583 ms in Rust, and
7.193 → 1.637 and 7.035 → 1.529 ms in TypeScript.

The driver checks query results on every iteration, compares the three final file
hashes across cores and reads all five commit manifest counts. Raw samples and medians go
to `bench/results/gist-<stamp>` or `JED_GIST_RESULTS`. To compare older cores,
copy the workers and workload into that checkout, set `JED_GIST_ROOT` to its
path and run the same task. Compare result directories with
`mise run bench:diff <after> <before>`.

Median milliseconds on a Core Ultra 9 285K, measured sequentially with the same
workload at `1772650c8`, with demand paging alone and with page reuse added.

| Core | Version | Open | Open + probe | Unrelated commit | Reopen | Indexed edit |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Go | Baseline | 11.865 | 12.004 | 28.766 | 20.478 | 22.177 |
| Go | Paging | 0.156 | 0.301 | 23.990 | 4.470 | 30.978 |
| Go | Paging + reuse | 0.227 | 0.443 | 0.493 | 0.155 | 19.971 |
| Rust | Baseline | 11.934 | 12.029 | 21.212 | 18.580 | 18.179 |
| Rust | Paging | 0.095 | 0.236 | 27.363 | 7.121 | 33.704 |
| Rust | Paging + reuse | 0.093 | 0.221 | 0.229 | 0.080 | 19.530 |
| TypeScript | Baseline | 19.573 | 20.070 | 33.753 | 25.349 | 30.720 |
| TypeScript | Paging | 0.314 | 0.729 | 29.386 | 6.463 | 55.585 |
| TypeScript | Paging + reuse | 0.320 | 0.762 | 0.634 | 0.279 | 36.272 |

In every core, each commit had 1,988 manifest entries at baseline and with paging
alone. Reuse reduced those counts to 2 for the unrelated insert and 13 for the
indexed update. These are totals for the whole commit, including the catalog.
Recovery still validates the latest manifest. In those versions the first edit
after open restored the leaf store and rebuilt the canonical tree. The baseline did part of this work
at open. The isolated edit took 7.4% longer than baseline in Rust and 18.1% longer
in TypeScript. It took 9.9% less time in Go. Reuse improved the edit over paging
alone by 35–42% across the three cores.

**Incremental GiST mutation.** A separate run on the same machine compared
`9ea4e4224` (paging and reuse) with path copying. Median milliseconds per
mutation, including commit, from the extended workload above:

| Core | Update before | After | Insert before | After | Delete before | After |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Go | 15.697 | 0.224 | 27.199 | 0.460 | 23.775 | 0.443 |
| Rust | 19.700 | 0.264 | 26.179 | 0.439 | 24.611 | 0.429 |
| TypeScript | 35.671 | 0.772 | 44.021 | 1.169 | 39.159 | 1.187 |

The update still wrote 13 manifest entries. It avoided reconstructing the
other leaves. The middle insert fell from 1,012 entries to 14, the delete
from 1,011 to 13. The unrelated insert still wrote two. Each version produced
byte-identical files across cores. The table shows the final comparison.
Earlier runs in both orders gave the same counts and reduced mutation
times by 96–99%. Control timings varied. In the final run Go reopen rose
from 0.099 to 0.136 ms and unrelated commits rose from 0.301 to 0.349 ms in
Go and from 0.646 to 0.782 ms in TypeScript. These results measure point edits with
selective scalar bounds. Overlap or an opaque host union can make a deletion
search multiple subtrees ([gist.md §4.1](gist.md)).

**Page-sized AEAD experiment (2026-10-17).** `mise run bench:aead` measures AES-256-GCM and
ChaCha20-Poly1305 at 4/8/16/64 KiB in isolated benchmark packages across RustCrypto, Go,
pure-JS Noble, native Node and Node WebCrypto (AES only). It verifies complete ciphertext/tag
identity and authentication failures before measuring; it needs no database or oracle. The
104 timing cases, pinned dependencies, allocation distinctions and initial results are recorded
in [bench/aead/README.md](../../bench/aead/README.md). These are primitive/API measurements,
not integrated database overhead or a production crypto dependency selection.
The browser/lifecycle follow-up adds real Chromium-worker WebCrypto versus JS and Rust/WASM,
native Go HKDF/writer-key amortization and XChaCha randomness, and five whole-engine TS versus
Rust/WASI SQL controls under Node. See the [separate report](../../bench/aead/results/2026-10-17-browser-lifecycle.md)
for measured boundaries; no encrypted OPFS or async engine is implemented.
The integrated follow-up `mise run bench:aead_codec_browser` (2026-10-19) runs measurement-only
AES-GCM/XChaCha page codecs through the TS core's async write side over real OPFS in headless
Chromium. It verifies byte-identical files across codecs and records commit, open, scan and
worker-responsiveness samples ([report](../../bench/aead/results/2026-10-19-async-codec.md)).

**Blocking spill result (2026-10-04).** `mise run bench:spill` drives the shared
`bench/corpus/spill.toml` workload through independent Rust, Go and TypeScript
workers. It creates 32,768 rows with a 2,048-byte text payload (about 66 MiB logical
input), then runs JOIN, high-cardinality GROUP BY, DISTINCT and a single-group
ordered-set aggregate in separate processes. The page cache is 1 MiB; each query
runs with unlimited, 1 MiB and default 256 MiB `work_mem`. Setup runs separately,
answers stream into an FNV checksum, and GNU time records peak process RSS.
This is larger than the **operator budget**, not a claim that the dataset exceeds
physical machine RAM. RSS includes the runtime, allocator retention and other
owners; it is not the logical spill threshold.

All **36 current results** (four queries × three cores × three budgets) agree on
rows, checksum and exact cost. The same signatures agree with the pre-change
`c361db72` baseline. At 1 MiB, before → after cold-query samples were:

| Core | Workload | Elapsed ms | Peak RSS MiB |
|---|---|---:|---:|
| Go | hash JOIN | 231 → 1,140 | 282.1 → 16.2 |
| Go | GROUP BY | 202 → 1,446 | 208.6 → 17.3 |
| Go | DISTINCT | 210 → 1,013 | 184.9 → 17.0 |
| Go | ordered set | 104 → 810 | 174.6 → 16.7 |
| Rust | hash JOIN | 291 → 658 | 271.2 → 12.2 |
| Rust | GROUP BY | 281 → 866 | 235.7 → 11.4 |
| Rust | DISTINCT | 246 → 762 | 220.6 → 11.3 |
| Rust | ordered set | 124 → 389 | 152.2 → 10.9 |
| TypeScript | hash JOIN | 1,145 → 6,403 | 492.9 → 311.1 |
| TypeScript | GROUP BY | 1,239 → 6,681 | 445.6 → 260.3 |
| TypeScript | DISTINCT | 1,180 → 5,133 | 427.5 → 263.5 |
| TypeScript | ordered set | 330 → 3,217 | 411.4 → 262.6 |

Spilling trades scratch I/O for substantially lower retained memory. The runtime
cost remains identical because scratch work is internal and unmetered. Fitting
256 MiB budgets also have measurable overhead in native aggregation: Go GROUP BY
207 → 321 ms (205 → 319 MiB RSS), Rust GROUP BY 273 → 360 ms (236 → 249 MiB), and
Rust ordered-set 121 → 197 ms (152 → 220 MiB). These are single fresh-process
samples, not stable throughput medians; resident accumulator representation and
scratch throughput remain optimization opportunities. Constant-state packed
aggregation retains its existing fast path.

The run used Linux x86-64 on an Intel Core Ultra 9 285K, Rust 1.99.0, Go 1.27.1,
and Node 26.10.0. Raw baseline/current JSONL and workload metadata are retained
under `bench/results/spill-20261004/{before,after}/`. The shared forced-spill SQL
corpus is a separate gating check (`mise run conformance:spill`, also in `mise run ci`);
timings and RSS remain diagnostics. In-memory/OPFS/WASI scratch limitations,
upstream materializers, final scalar values, result collectors and whole-query
admission are documented in [spill.md](spill.md) and [memory.md](memory.md).

**Regex predicates (2026-11-18).** On a Core Ultra 9 285K, `mise run bench:regex-go` timed
precompiled boolean matches with subjects already in each engine's input representation. The Go
core accrued statement and lifetime costs. Median nanoseconds per match over three samples on Go
1.27.1, with a separate Node 26.10.0 native RegExp comparison on the same inputs:

| Input | Go before | Go after | Go regexp | V8 RegExp | jed cost per match |
|---|---:|---:|---:|---:|---:|
| Short vowel-pair filter | 218 | 156 | 41 | 8 | 34 |
| Literal after 2,048 nonmatching characters | 67,798 | 39,298 | 60 | 20 | 10,281 |
| Twelve capturing groups in a boolean predicate | 16,214 | 1,274 | 68 | 17 | 311 |
| Misses in a 1,024-range class over 256 characters | 69,440 | 5,956 | 3,733 | 54 | 1,284 |

All four optimized Go cases reported zero allocations per match after warmup. The twelve-group
predicate previously allocated 364 times per match. Go regexp can skip to a literal prefix;
jed visits and charges the unanchored search states at each input position. Native engine times
provide throughput comparisons and have no jed cost meter. In the separate `regex_filter_scan`
SQL lane, one 54-iteration run per revision over the 10k-row dataset measured 8.71 → 7.55 ms per
query (−13.3%), with matching answer checksums.

**Go literal-prefix search (2026-11-18).** The Go VM now batches positions where the leading
literal fails and only the search wrapper remains active. `mise run bench:regex-go` on the same
Core Ultra 9 285K, Go 1.27.1, with `-cpu 1` and three samples per case. Median nanoseconds per precompiled
predicate, with input conversion excluded:

| Subject and pattern | Go before | Go after | Go regexp | jed cost per match |
|---|---:|---:|---:|---:|
| `needle` after 2,048 misses | 39,220 | 575 | 62 | 10,281 |
| `needle` absent from 2,048 characters | 39,161 | 413 | 44 | 10,244 |
| `needle[0-9]+` after 341 false starts | 45,272 | 17,425 | 399 | 10,624 |
| `猫[a-z]+` after 2,048 copies of `界` | 39,089 | 508 | 840 | 10,267 |
| `aaab` absent from 2,048 copies of `a` | 73,122 | 77,577 | 301 | 16,385 |

Each case retained its step count and reported zero allocations after warmup. The dense-start
case keeps overlapping partial matches active, so the ordinary VM handles it. In that case the
after run took 6% longer; the standard-library control also took 4% longer in the after run.
The `regex_literal_prefix` SQL lane searches the 10k-row orders note column for `needle[0-9]+`.
One 54-iteration run per revision measured 7.00 → 2.46 ms per query (−64.8%) with matching
answer checksums.

**Go dense overlapping starts (2026-11-18).** On a run of `a`, the `aaab` search reaches
a steady state after three characters. Each subsequent `a` advances the same ordered thread
list and costs eight steps. The Go core batches these transitions under the checkpoint rule in
[regex.md §4](regex.md#4-execution--the-pike-vm-leftmost-first-capture-tracking).

Median time per precompiled predicate over three samples, Core Ultra 9 285K, Go 1.27.1,
`mise run bench:regex-go` with `-cpu 1`. Inputs were already Go runes for jed and strings for
Go regexp. The timing includes statement and session cost accrual in jed.

| Input to `aaab` | Go before | Go after | Go regexp | jed cost per match |
|---|---:|---:|---:|---:|
| 2,048 copies of `a` | 74.8 µs | 0.525 µs | 0.302 µs | 16,385 |
| 65,536 copies of `a` | 2.40 ms | 12.6 µs | 1.04 ms | 524,289 |
| 65,536 copies of `a`, then `b` | 2.40 ms | 12.7 µs | 1.03 ms | 524,296 |

Go regexp selects different execution paths at these lengths. The shorter subject fits its
bounded bit-state matcher, while the longer subject goes through its NFA. The three optimized
jed predicates reported zero allocations after warmup and the same costs as before.
The `regex_dense_starts` SQL lane reads both long subjects from a scratch table and returns the
id of the one with the trailing `b`. One 100-iteration run per revision measured 6.67 → 0.285 ms
per query with matching checksums.

**Rust and TypeScript literal-prefix search (2026-11-18).** Both cores use the prefix-miss
and dense-overlap transitions from regex.md §4. The SQL lanes ran sequentially on the same
Core Ultra 9 285K with Rust 1.99.0 (release) and Node 26.10.0. Mean milliseconds per query
from one run per revision appear below.

| Lane | Iterations | Rust before → after | TypeScript before → after |
|---|---:|---:|---:|
| `regex_literal_prefix`, 10k rows | 54 | 5.01 → 2.27 | 10.44 → 5.31 |
| `regex_dense_starts`, two 65,536-character runs, one with a trailing `b` | 100 | 3.64 → 0.106 | 6.54 → 0.662 |

All four before/after answer checksums matched. Each core still polls at every original input
position when cancellation is active. With a finite statement or lifetime limit, each batch stops
before the position that can trip the ceiling.

**Go false starts (2026-11-18).** For `needle[0-9]+`, a failed start in `nxxxxx` adds one
literal advance to the six ordinary wrapper transitions. The Go VM scans these failures
together and charges all 31 steps per block. Median precompiled predicate times across three
samples, Core Ultra 9 285K, Go 1.27.1, `mise run bench:regex-go` with `-cpu 1`. Subjects
were already runes for jed and strings for Go regexp.

| Input | Go before | Go after | Go regexp | jed cost per match |
|---|---:|---:|---:|---:|
| 341 × `nxxxxx`, then `needle42` | 17.63 µs | 0.763 µs | 0.400 µs | 10,624 |
| 10,923 × `nxxxxx`, miss | 553.8 µs | 16.74 µs | 10.83 µs | 338,617 |
| 10,923 × `nxxxxx`, then `needle42` | 556.6 µs | 16.99 µs | 10.46 µs | 338,666 |
| 341 × `needlx`, then `needle42` | 54.40 µs | 0.946 µs | 0.412 µs | 11,988 |

The optimized jed predicates reported zero allocations after warmup, with identical costs
before and after. The `regex_false_starts` SQL lane reads both long subjects from a scratch
table and returns the id of the match. One 100-iteration run per revision measured 1.807 →
0.344 ms per query with matching checksums.

**Rust and TypeScript false starts (2026-11-18).** The same precompiled `needle[0-9]+`
predicate ran on the four Go inputs above. Subjects were already in each VM’s code-point
representation, and each match accrued statement and lifetime cost. Median µs per match over
three timed samples after warmup, Core Ultra 9 285K, release Rust 1.99.0 and Node 26.10.0:

| Input | Rust before → after | TypeScript before → after | Cost per match |
|---|---:|---:|---:|
| 341 × `nxxxxx`, then `needle42` | 14.37 → 1.29 | 35.79 → 1.91 | 10,624 |
| 10,923 × `nxxxxx`, miss | 456.1 → 12.76 | 1,134.9 → 40.90 | 338,617 |
| 10,923 × `nxxxxx`, then `needle42` | 457.3 → 12.96 | 1,137.9 → 38.85 | 338,666 |
| 341 × `needlx`, then `needle42` | 43.58 → 0.838 | 87.98 → 2.15 | 11,988 |

All four costs agreed across cores and revisions. Over 100 timed queries in
`regex_false_starts`, Rust went from 1.035 to 0.122 ms per query and TypeScript from 3.015
to 0.624 ms. Both returned the same matching row and checksum as before. These timings use
the default unlimited budget and an unarmed cancellation check.

**Go grouped literal predicates (2026-11-18).** Median ns per precompiled boolean match
over three samples on the same host with Go 1.27.1 and `mise run bench:regex-go`.
jed used rune slices and accrued both statement and lifetime cost. Go regexp used strings.
Both reported zero allocations per match after warmup.

| Twelve-group case | Go before | Go after | Go regexp | jed steps |
|---|---:|---:|---:|---:|
| Twelve `(a)` groups, exact hit | 1,326 | 17.2 | 71.4 | 311 |
| Same pattern, eleven-character miss | 1,141 | 16.8 | 1.49 | 269 |
| Groups `(a)` through `(l)`, partial match then hit | 866 | 29.4 | 74.7 | 230 |
| Eleven `(a)` groups then `(b)`, miss on 2,048 copies of `a` | 328,050 | 2,853 | 452 | 79,712 |

The `regex_group_predicate` SQL benchmark counts 5,000 hits among 10,000 rows.
Across 50 measured queries per revision, mean time fell from 14.81 to 1.28 ms
with matching checksums.

**Rust and TypeScript grouped literal predicates (2026-11-18).** Median ns per match
over three timed samples after warmup on the same host, with release Rust 1.99.0 and
Node 26.10.0. The inputs and compiled predicates match the four Go cases above.
Each run accrued statement and lifetime cost with unlimited budgets and cancellation disarmed.

| Twelve-group case | Rust before → after | TypeScript before → after | Steps |
|---|---:|---:|---:|
| Exact hit | 1,004 → 32 | 1,047 → 83 | 311 |
| Eleven-character miss | 916 → 30 | 958 → 56 | 269 |
| Partial match then hit | 640 → 54 | 1,061 → 86 | 230 |
| Overlapping miss on 2,048 copies of `a` | 222,113 → 7,137 | 241,096 → 5,901 | 79,712 |

Over 50 timed queries in the same 10,000-row `regex_group_predicate` SQL benchmark,
Rust improved from 10.91 to 1.63 ms per query and TypeScript from 15.55 to 4.90 ms.
Both checksums agreed with the baseline.

**Grouped literals with cost limits (2026-11-19).** `mise run bench:regex-limits` runs the
same precompiled 12-group hit and 2,048-character overlap miss across Go, Rust and
TypeScript. Statement and lifetime totals are tracked in every mode. Finite ceilings
allow all measured matches to complete. The cancellation case arms a token that stays
open in Go, an atomic flag in Rust, and a shared atomic load in TypeScript. Median of
three samples on the same host and toolchains as above, in ns per match:

| Meter | Rust hit before → after | Rust miss before → after | TS hit before → after | TS miss before → after |
|---|---:|---:|---:|---:|
| Unlimited | 32 → 33 | 6,484 → 6,353 | 53 → 58 | 6,173 → 5,976 |
| Statement | 44 → 25 | 7,763 → 6,346 | 287 → 78 | 45,642 → 5,972 |
| Lifetime | 45 → 25 | 7,792 → 6,313 | 291 → 77 | 46,558 → 5,921 |
| Both | 45 → 25 | 7,838 → 6,311 | 308 → 84 | 49,997 → 5,948 |
| Both and cancellation | 45 → 45 | 7,749 → 7,684 | 386 → 329 | 62,172 → 51,916 |

Go already bounds batches by both budgets and the next cancellation poll. With both
limits its control measured 18 ns for the hit and 2,818 ns for the miss, or 19 ns and
2,927 ns with cancellation armed. Every configuration charged 311 units for the hit and
79,712 for the miss to both counters. Rust and TypeScript retain a checkpoint at each
position with cancellation armed. TypeScript reuses precomputed small cost multiples.

In the 10,000-row `regex_group_predicate` SQL lane the benchmark sessions used a
10,000,000-unit statement limit and 1,000,000,000-unit lifetime limit, with cancellation
disarmed. Across 50 timed queries per revision, Rust averaged 3.10 → 2.88 ms and
TypeScript 11.07 → 8.46 ms. Both result checksums matched.

**Variable-width scan result (2026-10-13).** Track A4 ([packed-leaf.md §11](packed-leaf.md)) lets the
columnar lanes read text, bytea, and array columns in place. The seven `varscan_*` lanes run over a
100k-row scratch table (nullable text, `text[]`, `bytea`; no secondary index); `gin_stats_common_tag`
is the full-scan `tags @> ARRAY['all']` after ANALYZE. Median ms per query, base → after, two
alternating base/after rounds (PostgreSQL in brackets); every lane's checksum agreed across engines and
rounds:

| Lane | Rust | Go | [PG] |
|---|---|---|---|
| `varscan_text_eq` | 59.8 → 2.4 | 64.6 → 2.3 | 1.9 |
| `varscan_text_isnull` | 63.2 → 1.6 | 63.6 → 1.5 | 1.9 |
| `varscan_bytea_eq` | 61.7 → 2.3 | 63.4 → 2.1 | 2.3–3.3 |
| `varscan_array_count` | 97.2 → 1.7 | 102.3 → 1.5–2.4 | 2.3 |
| `varscan_array_contains` | 79.1 → 2.9 | 88.1 → 3.1 | 6.9 |
| `varscan_text_max` | 76.8 → 6.4 | 81.8 → 5.4–6.0 | 2.5 |
| `varscan_project_needle` | 40.1 → 5.6–6.1 | 44.5 → 3.7 | 1.7 |
| `gin_stats_common_tag` | 75.2 → 3.5 | 85.6 → 3.2 | 7.3 |
| `regex_filter_scan` | 1,542 → 1,288 | 1,640 → 1,173 | 69 |

The TypeScript lanes moved little (e.g. `gin_stats_common_tag` 413 → 311–353 ms) because the TS
harness drives the bare tooling `Engine`, whose commit never runs the post-commit residency flip: its
tables stay as Decoded leaves, on which every record's large-value cost units are recomputed by
re-encoding the row. Through the public `Database` API the same TS build answers `s IS NULL` in 4.5 ms
on the lane versus 113.5 ms on the row path (`count(tags)` 4.1 vs 156.8 ms). The TS harness has since
moved to the `Database` API (next result). The fixed-width lanes, re-run three alternating rounds after
the change, stayed within run-to-run spread in Rust (`full_scan_agg` 20.4–20.6 → 20.9–21.2 ms,
`full_scan_minmax` 35.1–35.6 → 34.9–36.2, `full_scan_agg_filter` 60.7–63.9 → 62.1–65.2) and within 2–8%
in Go (`full_scan_agg` 11.6–12.3 → 12.5–12.9, `full_scan_minmax` 21.3–21.8 → 21.7–22.3,
`full_scan_agg_filter` 35.2–35.4 → 35.4–36.7).

**TS harness on the `Database` API (2026-10-13).** `bench/ts/src/bench-jed.ts` used to drive the bare
tooling `Engine` (`create`/`open` + `executeParams`/`queryPrepared`). That engine's autocommit persists
but skips the post-commit residency flip that `Session.publish` runs ([bplus-reshape.md](bplus-reshape.md)
B4), so every table a TS lane built or wrote stayed as resident Decoded leaves. It now opens through
`createDatabase`/`openDatabase` with `extensions` and drives one persistent `Session`, like the Go and
Rust harnesses; `concurrent_read` mints its reader Sessions from that same `Database`. The Node lock
adapter is now built by `bench:build`, since every TS lane opens through `Database`. Two alternating
base/after rounds over all 109 TS lanes (median ms per query, both rounds shown) agreed on every
checksum. Lanes over the file-opened datasets (`large`, `gin`, `text`, `small`) stayed within run-to-run
spread, so the `Session` path adds no measurable cost. Scratch-built tables now take the same
fault-through-the-pool path as Rust and Go, which moves those lanes both ways:

| Lane | TS base | TS after | Go | Rust |
|---|---:|---:|---:|---:|
| `varscan_text_isnull` | 479–499 | 4.9–5.0 | 1.7 | 1.6 |
| `varscan_array_count` | 498–505 | 4.0–4.5 | | |
| `gin_stats_common_tag` | 329–395 | 9.6–9.8 | | |
| `custom_plan_gin_common_tag` | 192–205 | 10.2–10.4 | | |
| `varscan_text_max` | 545–626 | 106–123 | | |
| `join_inl_topn` | 0.46–0.50 | 1.79–1.93 | 1.38 | 1.06 |
| `fk_delete_parent_indexed` | 0.11 | 0.25–0.26 | 0.11 | 0.29 |
| `fk_cascade_delete_unindexed` | 36–43 | 76–99 | 31.5 | 40.8 |
| `statistics_skew_before` | 32.5–34.3 | 53.3–54.5 | 27.0 | 19.7 |
| `derived_pushdown_pk_residual` | 26.6–28.9 | 39.1–39.8 | 17.9 | 13.9 |

Go and Rust are single samples from the same host. The old TS numbers were wrong in both directions: on
Decoded leaves every record's large-value cost units are recomputed by re-encoding the row (the
variable-width scans), while lanes that touch only a few rows ran faster than any core that faults
Packed leaves. An attribution run that kept the new harness but disabled only the flip in
`Session.publish` restored the base numbers (`join_inl_topn` 1.63 → 0.44 ms, `fk_delete_parent_indexed`
0.25 → 0.13, `varscan_text_isnull` 4.6 → 378), so every change in either direction comes from leaf residency, not
the harness. The 2026-07-16 Node wrapper comparison below ran against the old harness, so its pure-TS
figures on scratch lanes carry the same skew. Linux x86-64, Intel Core Ultra 9 285K, Node 26.10.0.

**Native Node wrapper experiment (2026-07-16).** `impl/node` and
`bench/ts/src/bench-node-rust.ts` provide a Node-API wrapper around the safe Rust core and run all 53
jed lanes against the pure TypeScript core. The same-host control run also included the native Rust
harness: all **159 results agreed on answer checksums**. Across the 49 single-process lanes, the
wrapper was 1.38× faster by geometric mean, but that aggregate hides the product-relevant split: the
13 sub-100 µs lanes were effectively tied (0.98× wrapper speedup; TypeScript won 8), the 36 heavier
lanes favored the wrapper by 1.55×, and pure TypeScript won the five write lanes by 2.04× geometric
mean. Rust-owned reader threads made the wrapper 3.76× faster across the four concurrent lanes. The
Node boundary itself cost 2.01× over native Rust by geometric mean on the single-process lanes. These
results predate the INSERT tree-transient work. The final affected-write rerun reverses the old
rollback-INSERT result while remaining mixed overall; §7.3 records both experiments and their limits.

**Top-k result (2026-07-13).** On the permanent `order_by_limit` lane, every jed core and
PostgreSQL returned checksum `6350e1a54bbefa1d`. Median per-query time moved from the 2026-07-01
pre-top-k run to **145 ms Go** (2.07 s before, −93%), **140 ms Rust** (643 ms before, −78%), and
**246 ms TypeScript** (1.86 s before, −87%); PostgreSQL was 24 ms on the same host. The blocking scan
still visits one million rows, but only K=100 retained rows reach the final sort — a 10,000× bound on
sort candidates — and the per-core spill tests prove this fixed-width K creates no run while a
smaller `work_mem` falls back to the existing external sorter. Timings remain non-gating; checksum,
corpus results/costs, and the no-run/fallback invariants are the correctness proof.

**Cost-selected mutation result (2026-10-09).** `costed_update` runs
`UPDATE orders SET amount = amount + 1 WHERE id > $1 AND customer_id = $2` on the 1M-row `large`
dataset, rolled back each iteration, with `$1` in 1..1000 so the PK range admits nearly every row.
The former fixed mutation policy always took the PK bound and rechecked ~1M rows; the costed
selector ([estimator.md §9.3](estimator.md)) takes the ~10-row `orders_customer_idx` gather. Mean
per-statement time: **210.7 ms → 0.25–0.32 ms Go**, **252.0 ms → 0.41 ms Rust**, **604.5 ms → 0.71 ms
TypeScript**, with identical before/after checksums. On the already index-bound mutation lanes,
estimating every candidate at each execution (mutations have no prepared-plan cache) adds about 5%
on Go and TypeScript and nothing measurable on Rust: `secondary_update` 0.282/0.284 → 0.297/0.300 ms
Go, 0.373 → 0.370 ms Rust, 0.681 → 0.715 ms TypeScript; `secondary_pointset_delete` 1.92 → 1.95 ms Go,
3.54 → 3.73 ms Rust (single runs, within this machine's run-to-run spread). The PostgreSQL lane was
not re-run.

A CPU profile of Go `secondary_update` attributed that overhead to the estimator's per-call
`nodeCount` and `height` walks, which visited every leaf reference. Both now use the B+tree
same-depth invariant: a leaf parent adds its child count without visiting the children, and height
follows the first child. That is O(interior nodes), with identical values. Over ~20k profiled
statements, `planMutationScan` fell from 0.23 s to 0.03 s of CPU (about 11 µs → 1.5 µs per statement),
and the two walks no longer appear in the profile. The per-statement saving is below this machine's
wall-clock noise for these lanes (e.g. Go `secondary_update` 0.269–0.297 ms before vs 0.288 ms
after, TypeScript 0.722–0.726 vs 0.557–0.697 ms, Rust 0.378–0.395 vs 0.378–0.385 ms;
`full_scan_agg`, which also charges `nodeCount`, unchanged), with identical checksums.

**Derived-table and ON pushdown result (2026-10-09).** `derived_pushdown_pk` reads
`SELECT … FROM (SELECT id, v FROM t) d WHERE d.id = 50000` over 100k rows; moved into the body, the
conjunct seeks t's primary key, while the `derived_pushdown_pk_residual` reference spells it
`d.id + 0` and runs the whole body. `on_pushdown_join` counts an expression-keyed nested loop of two
4,000-row inputs whose ON carries `r.flag = 1` (2% of the inner side); pushed, the ON runs over
4,000 × 80 pairs, while the `r.flag + 0 = 1` reference keeps it in the ON over 16M pairs. Median
per-query time: `derived_pushdown_pk` **17.0 ms → 11.6 µs Go** (9.5 µs Rust, 35.5 µs TypeScript;
references 18.8 ms / 19.3 ms / 22.9 ms), and `on_pushdown_join` **1.87 s → 33.1 ms Go** (42.7 ms Rust,
43.8 ms TypeScript; references 2.17 s / 2.96 s / 4.25 s). `where_pushdown_join` and its reference
were unchanged. Every core, before and after, returned the same per-lane checksums; the PostgreSQL
lane was not re-run in this environment. Timings remain non-gating; the shared corpus pins,
oracle-checked rows, and the `on_pushdown` / `derived_pushdown` NoREC relations are the correctness
proof.

**Grouped-body and set-operation pushdown result (2026-10-09).** `grouped_pushdown_pk` reads
`SELECT … FROM (SELECT g, count(*), max(v) FROM t GROUP BY g) d WHERE d.g = 500` over 100k rows
keyed `(g, id)`; moved below the grouping, the conjunct bounds the primary-key prefix and only one
100-row group is read and aggregated. `setop_pushdown_pk` reads `WHERE s.id = 50000 ORDER BY s.v`
over a UNION ALL of two 100k-row tables; moved into both arms, it seeks each primary key. (The
`ORDER BY` is required: the checksum compares rows in order, and PostgreSQL's parallel Append emits
the two arms' rows in either order.) Each `_residual` reference spells the conjunct `+ 0`, which is
exactly the plan these queries had before (grouped bodies and set operations were not pushed into):
every input row is grouped, or both arms run whole, before the outer filter. Median per-query time,
reference → pushed: `grouped_pushdown_pk` **53.8 ms → 62.3 µs Go**, 35.7 ms → 51.7 µs Rust,
91.8 ms → 95.5 µs TypeScript (PostgreSQL via pgx 1.67 ms → 23.5 µs); `setop_pushdown_pk`
**35.0 ms → 17.6 µs Go**, 51.9 ms → 13.0 µs Rust, 45.3 ms → 37.6 µs TypeScript (PostgreSQL via pgx
3.31 ms → 12.8 µs). The `derived_pushdown_pk` control was unchanged (13.9 µs Go, 7.4 µs Rust,
24.2 µs TypeScript mean). Every jed core and wrap and every PostgreSQL driver returned the same
per-lane checksums. The `jed/wasm/wrap` lane did not run: the WASI wrap opens files with the default
`locking = auto`, which fails `0A000` on `wasm32-wasip1` (locking.md), for every lane. The shared
corpus pins (subquery/grouped_setop_pushdown.test, oracle-checked) and the `grouped_setop_pushdown`
NoREC relation are the correctness proof.

**Window and inlined-CTE pushdown result (2026-10-12).** `window_pushdown_pk` reads
`SELECT … FROM (SELECT g, id, row_number() OVER (PARTITION BY g ORDER BY v, id) FROM t) d WHERE d.g =
500 ORDER BY d.id` over 100k rows keyed `(g, id)`; every window partitions by `g`, so the conjunct
moves below the window, bounds the primary-key prefix, and only one 100-row partition is read and
numbered. `cte_pushdown_pk` reads `WITH c AS (SELECT id, v FROM t) SELECT … FROM c WHERE c.id =
50000`; the CTE is named once, so it is planned at its reference and the conjunct seeks the 100k-row
table's primary key. Each `_residual` reference spells the conjunct `+ 0`, which is exactly the plan
these queries had before (window bodies and inlined CTE bodies were not pushed into). Median per-query
time, reference → pushed: `window_pushdown_pk` **52.2 ms → 66.8 µs Go**, 39.0 ms → 47.6 µs Rust,
108.3 ms → 251.2 µs TypeScript (PostgreSQL via pgx 1.67 ms → 54.7 µs); `cte_pushdown_pk`
**18.2 ms → 26.6 µs Go**, 18.1 ms → 16.3 µs Rust, 20.6 ms → 49.2 µs TypeScript (PostgreSQL via pgx
1.57 ms → 7.3 µs). The window lane returns 100 rows, so hosts that marshal rows (the TS core, the
Node and Ruby wraps) spend most of their pushed time there. The `derived_pushdown_pk`,
`grouped_pushdown_pk`, and `setop_pushdown_pk` controls stayed at 7.6–22.4 µs, 52.4–119.2 µs, and
12.6–37.2 µs across the cores. Every jed core and wrap (including `jed/wasm/wrap`, which ran this
time) and every PostgreSQL driver returned the same per-lane checksums. The shared corpus pins
(subquery/cte_window_pushdown.test, oracle-checked) and the `cte_window_pushdown` NoREC relation are
the correctness proof.

**DML contradiction result (2026-10-09).** The new `dml_contradiction` lane deletes from the
1M-row `orders` table with `amount > 100000 AND amount < 50` (unindexed, provably empty) and rolls
back each iteration. Before the rule each core full-scanned every row and evaluated the WHERE; now no
row is read. Median per-statement time went from **206 ms to 5.9 µs Go**, **240 ms to 7.1 µs Rust**,
and **580 ms to 28 µs TypeScript**, with the same checksum (`46b9d6e731035a45`) before and after on
every core; the PostgreSQL and SQLite lanes were not run. Timings remain non-gating; the shared corpus
pins and the `dml_contradiction` NoREC relation are the correctness proof.

**Stage-2 WHERE rewrite result (2026-10-08).** The new `where_pushdown_join` /
`where_pushdown_join_residual` pair counts the same join of two 4,000-row inputs whose single-table
conjuncts keep 2% of each side; an expression ON key keeps nested loop in both, and the reference
spells the conjuncts as `flag + 0 = 1`, which never moves. Pushed, the ON runs over 80 × 80 pairs
instead of 16M. Median per-query time was **1.67 ms pushed vs 1.47 s residual Go** (Go before the
change: 1.49 s for the pushed spelling), **2.11 ms vs 2.13 s Rust**, and **2.45 ms vs 2.25 s
TypeScript**. `where_contradiction` (`v > 100 AND v < 50` over 100k rows) went from **5.08 ms to
0.57 µs Go** and runs in about 1 µs Rust and 3 µs TypeScript, because no relation is read. Every core,
before and after, returned the same per-lane checksums (`e4d18600a94a2e49`, `971902921dcf5248`,
`73b79e622788756d`); the PostgreSQL lane was not re-run in this environment. Timings remain
non-gating; the shared corpus pins, oracle-checked rows, and the `where_pushdown` / `contradiction`
NoREC relations are the correctness proof.

**Plan-time constant folding result (2026-11-15).** The new `constant_folding_scan` /
`constant_folding_scan_bound` pair counts 100,000 rows filtered by `v = 3 * 7 + 1 AND 1 = 1`; the
bound twin binds every literal as a parameter, which is never folded, so its arithmetic and its
second conjunct run on every row. Median per-query time for the folded spelling went from **7.94 ms
to 4.45 ms Go**, **9.90 ms to 5.43 ms Rust**, and **37.2 ms to 18.8 ms TypeScript**; the bound twin
was unchanged (7.96 / 7.89 ms Go, 11.11 / 11.00 ms Rust, 36.23 / 36.22 ms TypeScript). Every core,
before and after, returned checksum `61667171acf9b825`; the PostgreSQL lane was not run in this
environment. Timings remain non-gating; the corpus pins and the `constant_folding` NoREC relation
are the correctness proof.

**GiST sibling-INL result (2026-07-13).** The permanent `gist_inl` /
`gist_inl_nested_fallback` pair joins ten scalar probes to 50,000 inner rows and returns the same
500-row result per iteration (checksum `342dce43410acbad`). The bare equality uses jed's scalar GiST
sibling bound; equivalent paired inequalities force the nested-loop reference. Median per-query time
was **0.28 ms bounded vs 47.6 ms nested Go** (171×), **0.30 ms vs 53.0 ms Rust** (178×), and
**1.09 ms vs 137 ms TypeScript** (126×). The PostgreSQL lane creates an ordinary B-tree because
its scalar GiST opclass requires the optional `btree_gist` extension; its drivers returned the same
checksum.
The scratch setup begins with explicit drops, so the pair is repeatable across sequential language
harnesses. Timings remain non-gating; the checksum, shared GiST range/scalar corpus, and NoREC
optimized/fallback relations are the correctness proof.

**Partial and multi-column GiST result (2026-12-03).** Two optimized/fallback pairs over 50,000
scratch rows ([gist.md §5.1/§5.2](gist.md)). `gist_partial_select` reads one row through a partial
GiST index (`WHERE live`, 5,000 rows indexed); its fallback hides the predicate as
`COALESCE(live, false)`, so the prover cannot admit the index and the query scans.
`gist_multicol_select` reads 100 rows through `gist (room, span)`; its fallback writes `room + 0`, so no
key column bound applies. Median per query, two alternating base/after rounds, Go and Rust harnesses
(base, the pre-change master, rejects both index shapes, so these lanes run on the branch only):

| Lane | Rust | Go |
|---|---|---|
| `gist_partial_select` vs `_fallback` | 2.6 µs vs 7.3 ms | 2.0–3.1 µs vs 11.2–13.4 ms |
| `gist_multicol_select` vs `_fallback` | 57–61 µs vs 7.8 ms | 72–73 µs vs 11.8–12.3 ms |

Every lane's checksum agreed across cores and rounds. The existing single-column lanes stayed within
noise: `gist_range_select` Go 7.8–7.9 → 7.9–8.4 µs, Rust 6.5–6.75 → 6.5–6.6 µs (three further
alternating Rust rounds, after the gather stopped allocating a separate operand vector; the first
version read 6.85 µs); `gist_inl` Rust 0.24 ms and Go 0.24–0.26 ms both sides. The TypeScript and
PostgreSQL lanes were not run for this result.

**Hash-join result (2026-07-13).** The permanent `hash_join_equijoin` /
`hash_join_nested_fallback` pair joins two 2,500-row inputs into the same 12,500-row logical result
(checksum `bcb67a58737e9b73`), with the fallback's `l.k + 0 = r.k` deliberately defeating the hash
rule. Median per-query time was **3.0 ms hash vs 436 ms nested Go** (147×), **3.4 ms vs 464 ms Rust**
(136×), and **9.1 ms vs 852 ms TypeScript** (94×). PostgreSQL was 0.79/0.84 ms and chose its own
optimizer plan for both spellings. Timings are non-gating; cross-engine checksum equality, exact
costs, collision invariants, and the NoREC optimized/fallback relation are the correctness proof.

**P7 two-relation result (2026-07-13).** The new permanent `join_reverse_inl` /
`join_reverse_nested_fallback` pair puts the indexed 50,000-row relation first in SQL and the
250-row driver second. P7 reverses the physical order and performs 250 PK probes; the equivalent
`i.id + 0 = d.k` spelling makes INL ineligible and supplies the nested-loop reference. Both return
the same 250 logical matches and checksum `bfa69a736f5387bd`, including PostgreSQL. Median per-query
time was **12.1 ms INL vs 774 ms nested Go** (64×), **7.55 ms vs 1.04 s Rust** (138×), and
**0.995 ms vs 4.54 s TypeScript** (4,563×). The companion FROM-order `join_inl_topn` lane retained
checksum `836953ce88391bbd`, while the hash/nested pair retained checksum `bcb67a58737e9b73`.
Together those permanent lanes exercise both physical orientations and all three P7 algorithms;
the shared plan/cost corpus remains the deterministic selection proof and timings remain non-gating.

**P6b selector result (2026-07-13).** The native before/after run covered `gin_contains`,
`interval_set_pk`, `order_only_index_limit`, and `gist_range_select`. Every core retained the same
per-lane checksum (`1cee697762ea2e7f`, `e8e4cd343f1e418c`, `c1289e7ca1211ba5`, and
`9a99571dc60b90c5`, respectively). A reversed-order repeat of the longest GIN lane measured
**287 µs vs 280 µs Go (+2.3%)**, **226 µs vs 218 µs Rust (+3.5%)**, and **450 µs vs 449 µs
TypeScript (+0.1%)** after versus before. The other lanes retained their access shapes; their
single-run variation was non-gating. The shared plan/cost corpus is the selection proof, while these
checksums establish unchanged results across the newly cost-selected paths.

**Path-B final rerun (2026-07-13).** Fresh format-v29 jed datasets were generated from the committed
benchmark definitions, and all 20 access, join, and statistics lanes were rerun directly on the
native Go, Rust, and TypeScript harnesses. Every per-lane checksum agreed across the three cores.
Representative final medians were `gin_contains` **257/218/426 µs**, `join_reverse_inl`
**187/155/551 µs** versus its
results-identical nested reference **830 ms/1.35 s/4.59 s**, and the 3/5/9-relation lanes
**188/271/119 µs Go**, **95/208/78 µs Rust**, and **274/769/281 µs TypeScript**. The skew statistics
pair retained checksum `52e015d7a68673bd` and improved after ANALYZE by **18.7× Go, 8.2× Rust, and
5.7× TypeScript** in this rerun. These environment-relative timings do not replace the phase-local
before/after records above; they verify that the final integrated branch retains their plan shapes,
answers, and performance direction.

**Reuse across bindings.** `custom_plan_mcv_peers` binds 64 listed keys with
equal row counts. Compare with `custom_plan_mcv_rare` (unlisted values),
`custom_plan_gin_rare_tag` (changing posting lists) and the two common-key
controls. Check native estimates and charges as well as checksums against
fresh planning under the [reuse rule](estimator.md#61-parameter-sensitive-plans).

**Custom planning on a miss.** `custom_plan_moving_range` changes both
parameters of an ordered top-N on an analyzed table. The common equality
key is outside a partial index. The two rare keys can use it. A moving
primary-key upper bound keeps the working set larger than the memo.
Compare with `custom_plan_mcv_peers` for reuse and with the issue
tracker's `issues_recent` for a two-parameter composite index. Verify the
selected paths, estimates and charged work separately from elapsed time.

**Competing scan estimates.** `custom_plan_competing_indexes` gives four
bound parameters to a skewed equality, a two-sided range and a primary-key
upper bound. Price the PK, two bounded secondary indexes, an order-only
index and the table scan through the same ordered LIMIT/OFFSET. Compare
with `custom_plan_moving_range` and `issues_recent` to measure whether
adding candidates repeats estimation of the complete WHERE. Preserve
every trial cost, including losing candidates ([estimator.md §9.1](estimator.md#91-single-relation-selector)).

**GIN binding changes.** `custom_plan_gin_mixed_tags` reuses the common-tag
statement with bindings drawn from 0 (all 100,000 rows) and 1 (100 rows).
After ANALYZE the plan should switch between the full scan and GIN as bindings
change, including when the plan cache sees a previous value again. Keep the
cast in `ARRAY[$1::bigint]` to exercise [term lookup](statistics.md#61-gin-predicates).

**Parameter-sensitive (custom) plans (2026-10-13).** `custom_plan_gin_common_tag`,
`custom_plan_gin_rare_tag`, `custom_plan_mcv_common`, and `custom_plan_mcv_rare` bind the value a
plan depends on as `$1` ([estimator.md](estimator.md) §6.1). Alternating base/after/base/after runs on
the native harnesses (mean ns/op, base → after): the MCV common value **63.8 → 3.2 ms Go, 46.9 → 5.5
ms Rust, 73.8 → 13.9 ms TypeScript** (the index walk over 90,000 rows becomes a full scan); the
common GIN tag **98.7 → 80.1 ms Go, 77.0 → 71.5 ms Rust, 315 → 297 ms TypeScript**. The rare lanes
keep their plans and measure planning each execution with its value: `custom_plan_mcv_rare`
**2.3 → 14.9 µs Go, 2.2 → 7.7 µs Rust, 7.2 → 29.1 µs TypeScript** (PostgreSQL 13.2 µs), and the rare
GIN tag +7% Go, +23% Rust, +36% TypeScript. Sharing the statistics fact's MCV/histogram keys instead
of copying them per estimate cut that planning roughly in half (Go 20.3 → 12.1 µs per execution).
Value-blind lanes are unchanged within noise: `point_lookup_pk` / `_miss` / `_ramp` moved −7% to +12%
across rounds with no consistent sign, and `secondary_update` −0.1% to +2% (one +12.7% TypeScript
round from a single outlier run). Every lane's checksum agreed across Go, Rust, TypeScript, and
PostgreSQL.

**Point-lookup ramp/hot split baseline (2026-07-14).** The former `point_lookup_pk` number mixed
steady prepared execution with the first fault of roughly 5,000 packed leaves: 2,000 random warmup
probes could not populate a roughly 6,900-leaf working set. It is now the explicitly named
`point_lookup_pk_ramp` lane, while `point_lookup_pk` warms with 50,000 probes before measuring. Both
retain the same SQL, million-row dataset, seed, generator, expected-row check, and cross-engine
checksum; because the longer warmup consumes more of the parameter stream, the measured checksums
are respectively `f82d3b99ddaff0fb` and `28f09c46d56e242a`. Result schema 2 adds p90/p99 so the
population tail is visible instead of being hidden by mean+p50. Before the packed-key/direct-point
follow-ons, the ramp mean / p50 / p90 was **9.25 / 2.38 / 54.1 µs Go**, **6.52 / 2.92 / 37.0 µs
Rust**, and **18.6 / 7.95 / 90.2 µs TypeScript**; the fully-hot values collapsed to **2.41 / 2.19 /
3.02 µs**, **2.83 / 2.82 / 3.36 µs**, and **7.77 / 7.19 / 8.81 µs** respectively. Same-language
SQLite hot means were **6.72 µs** (`mattn-cgo`), **2.78 µs** (`rusqlite`), and **6.47 µs**
(`node:sqlite`). The split proves the diagnosis directly: Go and Rust hot means are close to p50,
while the ramp p90 records the first-fault work the representation slice targets. Timings remain
non-gating; both lanes' checksum agreement is the correctness gate.

**Point-lookup optimization result (2026-07-14).** The completed follow-ons keep clean packed-leaf
keys block-backed with lazy weights, use one counted B+tree descent and one row reconstruction for a
complete primary-key equality, share cached bind labels/result metadata, validate cached estimator
inputs through normalized keys, and avoid constructing unused frozen-session state. The final shared
run produced:

| Lane / native core | Mean | p50 | p90 | p99 |
|---|---:|---:|---:|---:|
| ramp — Go | 8.326 µs | 1.786 µs | 51.161 µs | 66.532 µs |
| ramp — Rust | 5.632 µs | 2.162 µs | 34.828 µs | 37.017 µs |
| ramp — TypeScript | 13.884 µs | 6.781 µs | 62.523 µs | 72.699 µs |
| hot — Go | 2.015 µs | 1.905 µs | 2.442 µs | 7.381 µs |
| hot — Rust | 2.183 µs | 2.149 µs | 2.457 µs | 2.685 µs |
| hot — TypeScript | 6.659 µs | 6.098 µs | 7.822 µs | 12.000 µs |

Against the split baseline above, ramp mean improved by about **10% Go, 14% Rust, and 25%
TypeScript**; hot mean improved by **16%, 23%, and 14%**. Same-run SQLite hot means were **6.175
µs** (`mattn-cgo`), **2.775 µs** (`rusqlite`), and **6.714 µs** (`node:sqlite`), so every native jed
core is now at or below its same-language SQLite mean as well as its PostgreSQL client mean on this
machine. This is an environment-relative result, not a performance contract. Every implementation
retained checksum `f82d3b99ddaff0fb` for ramp and `28f09c46d56e242a` for hot. Follow-up runs also
covered `composite_pk_lookup`, `secondary_lookup`, expression/partial lookup, and primary/secondary
`in_list` lanes; their reporters found no cross-core/engine answer mismatch.

Temporary, non-checked-in allocation probes used identical before/after boundaries around a fully
drained prepared query. Rust counted allocator calls by harness phase (argument bind, cursor open,
drain/checksum); Go used `testing.AllocsPerRun` around the internal prepared cursor; TypeScript summed
V8 `--trace-gc-nvp` allocation bytes plus the final residual after a forced-GC start. They are review
evidence rather than a test gate:

| Core / probe | Constant | `id` point | Four-column point |
|---|---:|---:|---:|
| Rust allocations/op | 29 → 24 | 47 → 35 | ~62 → 41 |
| Rust bytes/op | 2,892 → 2,830 | 3,777 → 3,688 | ~4,676 → 3,906 |
| Go allocations/op | 11 → 8 | 22 → 18 | 26 → 22 |
| TypeScript allocated bytes/op | 9,423 → 5,025 | 15,421 → 10,893 | 18,118 → 13,535 |

The remaining allocations include owned public output values and the safe cursor lifetime; neither is
weakened for a benchmark. Allocation counts/bytes are diagnostic only and may move with compiler or
runtime versions.

**Leaf faults.** Compare `full_scan_minmax` with `full_scan_minmax_evict`.
The second runs the same scan with a 4 MiB Jed page cache, so subsequent
passes still fault leaves and exercise verification, directory decoding and
eviction. Both support `--limited`. The current checksum and leaf retention
paths are described in [pager.md](pager.md).

**Cold page-checksum result (2026-07-15).** P0 kept the format-v29 CRC-32/IEEE byte contract and
replaced only its implementation machinery: Go uses the runtime-dispatched standard `hash/crc32`,
Node uses `node:zlib.crc32`, Rust uses safe slicing-by-8, and browser TypeScript retains the same safe
slicing backend without importing Node modules. The shared run in
`bench/results/20260715-021326` on an Intel Core Ultra 9 285K (Go 1.26.3, rustc 1.92.0, Node
24.16.0) produced:

| Lane / native core | Mean | p50 | p90 | p99 |
|---|---:|---:|---:|---:|
| ramp — Go | 2.953 µs | 2.208 µs | 5.543 µs | 9.215 µs |
| ramp — Rust | 2.926 µs | 2.103 µs | 7.566 µs | 10.882 µs |
| ramp — TypeScript | 8.548 µs | 6.885 µs | 11.931 µs | 20.521 µs |
| hot — Go | 1.965 µs | 1.950 µs | 2.376 µs | 3.550 µs |
| hot — Rust | 2.072 µs | 2.045 µs | 2.342 µs | 2.590 µs |
| hot — TypeScript | 6.845 µs | 6.287 µs | 8.285 µs | 12.772 µs |

Against the 2026-07-14 final point-lookup run above, ramp mean fell by **65% Go, 48% Rust, and
38% TypeScript**; ramp p90 fell by **89%, 78%, and 81%** respectively. The fully-hot lane stayed
within ordinary single-run variation. All native cores retained ramp checksum `f82d3b99ddaff0fb`
and hot checksum `28f09c46d56e242a`, and the existing golden/corruption suites remained green. The
timings are observational, while identical file bytes, answers, and corruption behavior are the
correctness gates.

**Zero-copy PAX directory result (2026-07-15).** Cold-fault P1 kept the complete fault-time scan of
every key and variable-value end-offset directory, but retained those directories as byte
ranges/payload offsets in the packed page rather than decoded `N`-entry integer arrays. That removes
`1 + V` per-leaf allocations for a leaf with `V` variable-width columns without changing the file,
cost, result, or corruption-timing contracts. The shared run in
`bench/results/20260715-042240` produced:

| Lane / native core | Mean | p50 | p90 | p99 |
|---|---:|---:|---:|---:|
| ramp — Go | 2.942 µs | 2.150 µs | 4.896 µs | 9.993 µs |
| ramp — Rust | 2.798 µs | 2.077 µs | 7.527 µs | 9.586 µs |
| ramp — TypeScript | 7.960 µs | 6.631 µs | 10.925 µs | 15.995 µs |
| hot — Go | 1.989 µs | 1.857 µs | 2.398 µs | 7.406 µs |
| hot — Rust | 2.000 µs | 1.977 µs | 2.198 µs | 2.433 µs |
| hot — TypeScript | 6.371 µs | 5.870 µs | 7.158 µs | 12.157 µs |

Against P0 above, ramp mean was effectively flat in Go, improved about **4% in Rust**, and improved
about **7% in TypeScript**; TypeScript ramp p99 improved about **22%**, while Rust ramp p99 improved
about **12%**. Hot medians/means remained within ordinary run variation; Go's isolated hot p99 is a
single-run tail outlier, not a claimed regression or contract. All native cores again retained ramp
checksum `f82d3b99ddaff0fb` and hot checksum `28f09c46d56e242a`. The allocation removal follows directly
from the retained structure (`1 + V` integer arrays no longer exist); timings remain observational.

**Bounded buffer-pool index reservation result (2026-07-15).** P2 improvement 1 gives the Rust and
Go page-id indexes a bounded initial capacity hint of `min(cache_leaves, 8192)` (since the byte-charged
pool, `min(cache_bytes / 8 KiB, 8192)` — pager.md §3). The bound covers the
roughly 6,900 leaves populated by `point_lookup_pk_ramp`, but does not turn the default 32,768-leaf
ceiling—or a caller's much larger configured ceiling—into an unbounded eager allocation. Five fresh
opens before and after on the same Intel Core Ultra 9 285K host (Go 1.26.3, rustc 1.92.0) produced
these medians:

| Core / `point_lookup_pk_ramp` | Mean | p50 | p90 | p99 |
|---|---:|---:|---:|---:|
| Go before | 3.009 µs | 2.232 µs | 5.643 µs | 9.169 µs |
| Go after | 2.987 µs | 2.203 µs | 5.741 µs | 9.540 µs |
| Rust before | 2.896 µs | 2.131 µs | 7.595 µs | 10.139 µs |
| Rust after | 2.935 µs | 2.187 µs | 7.780 µs | 10.192 µs |

The end-to-end movements are all below the benchmark subsystem's 5% noise floor; the few eliminated
rehashes are diluted across 50,000 measured probes. A focused 6,900-page pool-population probe makes
the intended effect visible: Go's median moved from **361.5 to 200.2 µs**, **69 to 51 allocations**,
and **1,042,895 to 1,010,336 allocated bytes** per population; Rust moved from **239.6 to 133.8 µs**
and from **12 index growths to zero**. Rust's deterministic unit test pins the no-growth property and
Go retains the focused allocation benchmark. Both end-to-end lanes kept checksum `f82d3b99ddaff0fb`;
timings and runtime allocation counts remain observational.

**Rust positioned-read result (2026-07-15).** P2 improvement 2 replaces the Rust file host's
`seek` + `read_exact` page reads with safe standard-library positioned I/O: Unix uses
`FileExt::read_exact_at`, Windows uses an exact-read loop over `FileExt::seek_read`, and targets without
either trait keep the correct serialized cursor-based fallback. This changes no page buffer, file byte,
cost, result, or error contract. On the same Linux / Intel Core Ultra 9 285K host (rustc 1.92.0), five
runs of a temporary OS-cache-hot probe over random 8 KiB reads from `large.jed` produced:

| Focused file-host probe | Median time/read | Allocations/read | Allocated bytes/read |
|---|---:|---:|---:|
| `seek` + `read_exact` before | 872 ns | 1 | 8,192 |
| positioned read after | 781 ns | 1 | 8,192 |

The focused host operation improved **10.4%**; allocation count and bytes are intentionally unchanged
because `read_at` still returns one owned page buffer. A separate five-fresh-open
`point_lookup_pk_ramp` comparison showed that the small fault-only win is diluted below end-to-end
noise:

| Rust `point_lookup_pk_ramp` | Mean | p50 | p90 | p99 |
|---|---:|---:|---:|---:|
| before | 2.910 µs | 2.161 µs | 7.557 µs | 10.105 µs |
| after | 2.983 µs | 2.288 µs | 7.857 µs | 9.544 µs |

Every run retained checksum `f82d3b99ddaff0fb`. The focused allocation/time probe was temporary
instrumentation (the same review-evidence status as the prepared-lookup allocation probes above),
while the permanent unit test pins exact reads, short-read `58030`, and cursor preservation on the
positioned platforms.

**Concurrent cold-fault single-flight result (2026-07-15).** P2 improvement 3 removes the global
buffer-pool mutex from the physical-read + checksum + PAX-parse body in the threaded cores. Rust and
Go now register one in-flight load per page under a short pool critical section: distinct pages decode
concurrently, same-page callers share one result, and commit invalidation makes an in-flight old decode
non-cacheable and detaches it from post-invalidation callers, so page-id reuse cannot leave a stale
cache entry. The pager lock still serializes the physical read against commit writes; TypeScript
remains single-threaded. Permanent unit tests pin the overlap/single-flight/invalidation properties,
and the existing concurrent file reader/writer tests retain snapshot isolation (Go also passed under
`-race`).

The shared benchmark corpus gains `concurrent_read_pk_cold_r1` and `_r4`: 20,000 random lookups over
the million-row table after only 2,000 warmup probes. Its roughly 6,900-leaf working set fits in the
default pool, so the measured phase populates the cache without mixing in eviction thrash. The paired
baseline (`bench/results/20260715-133613`) and final-tree run
(`bench/results/20260715-135749`) on the Intel Core Ultra 9 285K host (Go 1.26.3, rustc 1.92.0)
produced:

| Core / cold lane | Before | After | Change |
|---|---:|---:|---:|
| Go r1 | 35.903 µs/op | 36.683 µs/op | +2.2% (noise) |
| Go r4 | 11.220 µs/op | 10.212 µs/op | -9.0% |
| Rust r1 | 31.015 µs/op | 31.273 µs/op | +0.8% (noise) |
| Rust r4 | 10.154 µs/op | 9.078 µs/op | -10.6% |
| TypeScript r1 | 64.754 µs/op | 64.634 µs/op | -0.2% (noise) |
| TypeScript r4 | 60.811 µs/op | 61.996 µs/op | +1.9% (noise) |

The r1 and r4 checksums were respectively `f086f7634186c3f4` and `c72e6d5fabdc504e` in every
native core. Wall-clock movement is observational and includes parse/plan work on every query; the
focused synchronization tests, rather than a timing threshold, are the regression gate.

**INSERT performance slice-0 baseline (2026-07-16).** Before changing INSERT execution or tree
ownership, commit `e5f8bed3` was measured on Linux 6.17 / glibc 2.39 on an Intel Core Ultra 9 285K
with rustc 1.92.0, Go 1.26.3, and Node 24.16.0. Each `insert_rollback` sample is one measured
transaction containing 1,000 executions of the prepared four-column INSERT into `small.orders`,
then rollback. Runs were pinned to CPU 2 and alternated by pair; one shared/exclusive warmup pair was
discarded, then five pairs were retained. Go and TypeScript used the same discarded-warmup + five-run
shape. Each cell below is the median of that statistic across the five retained runs:

| Core / locking | Mean | Minimum | p50 | p90 | p99 |
|---|---:|---:|---:|---:|---:|
| Rust / shared | 24.546 ms | 23.980 ms | 24.547 ms | 24.696 ms | 24.769 ms |
| Rust / exclusive | 19.376 ms | 19.143 ms | 19.353 ms | 19.537 ms | 19.566 ms |
| Go / auto (shared) | 12.174 ms | 11.888 ms | 12.119 ms | 12.418 ms | 12.535 ms |
| TypeScript / auto (shared) | 18.880 ms | 12.467 ms | 15.389 ms | 28.379 ms | 35.624 ms |

Every retained run produced checksum `ac02f0205c4f05c5`. Rust shared was **26.7% slower** than
exclusive by the median mean (26.8% by p50), establishing the glibc/background-thread attribution
before any INSERT optimization. The TypeScript tail is visibly GC-sensitive; timings remain
observational. The Rust harness accepts benchmark-only `JED_BENCH_LOCKING=auto|exclusive|none`
so later paired runs do not require source patches; absence keeps the normal `auto` default.

A separate temporary Rust counting-allocator probe (removed after collection) bounded the same
1,000-row transaction and attributed approximately:

| Phase | Allocation/reallocation calls | Requested bytes |
|---|---:|---:|
| parameter binding and pre-`insert_rows` resolution | 38,000 | 3.3 MiB |
| INSERT validation and temporary structures | 370,000 | 50 MiB |
| table and secondary-index tree mutation | 306,000 | 39 MiB |
| total | 716,000 | 93 MiB |

About 75% of calls requested 16 bytes or less. Requested bytes are cumulative allocator traffic, not
retained memory, and the counting allocator perturbs timing, so these figures are attribution evidence
only and are not compared to Go or V8 object counts.

Slice 0 also pins the immutable-tree preconditions before optimization. The mirrored `split_shape`
tests cover table leaf/interior splits and secondary-index splits by exact costs, then overwrite and
append in a working root (costs 477/199), roll back, and require both the byte-exact committed image
and original costs (265/105) to return. The mirrored `PMap` tests retain the complete encoded-key/value
sequence across heavy clone mutation. Streaming tests pin a committed root through 64 same-leaf
inserts and pin a write-transaction cursor while later statements mutate its working root; attachment
tests do the same for main and attached roots simultaneously. The existing `pk_table.jed`,
`tall_tree.jed`, `index_table.jed`, and `max_sep_table.jed` fixtures independently pin the leaf,
interior, ordinary-index, and degenerate-index shapes through Rust, Go, TypeScript, and the Ruby
encoder/decoder. `cte/data_modifying_errors.test` already pins the phase-2 insert/insert collision
hidden by a writable-CTE read pin, while the mirrored writable-CTE tests pin same-leaf lexical
last-write behavior. As a mutation-sensitivity check, temporarily returning decoded TypeScript leaf
arrays without shallow copies made `pmap: clone is an independent snapshot` fail on the first
overwritten value; restoring the immutable copy made the suite pass. No experimental mutation remains.

**INSERT performance slice-1 result (2026-07-16).** Commit `e5f8bed3` remains the before control;
the slice-1 working tree specializes exactly one plain `INSERT ... VALUES` candidate and retains the
batch path for multi-row, `INSERT ... SELECT`, and `ON CONFLICT`. The same CPU-2 pin, discarded
process warmup, and five retained runs used by the slice-0 baseline produced the following medians of
per-run statistics. Every run retained checksum `ac02f0205c4f05c5`.

| Core / locking | Mean | Change | Minimum | p50 | p90 | p99 |
|---|---:|---:|---:|---:|---:|---:|
| Rust / shared | 23.928 ms | -2.5% | 23.681 ms | 23.910 ms | 24.162 ms | 24.184 ms |
| Rust / exclusive | 19.057 ms | -1.6% | 18.812 ms | 19.011 ms | 19.189 ms | 19.207 ms |
| Go / auto (shared) | 11.929 ms | -2.0% | 11.695 ms | 11.890 ms | 12.100 ms | 12.251 ms |
| TypeScript / auto (shared) | 16.706 ms | -11.5% | 10.549 ms | 14.001 ms | 25.296 ms | 31.379 ms |

The Rust shared/exclusive gap is still **25.6% by mean** (25.8% by p50), only slightly below the
slice-0 26.7%. Slice 1 therefore improves the common statement shape but does **not** solve the
glibc/background-thread regression; the Rust CoW entry-sharing and prepared-INSERT slices remain the
material follow-ons. A freshly rebuilt Node/Rust wrapper measured 29.489 ms mean (29.205 ms p50) on
the same lane and checksum, versus 16.706 ms pure TypeScript and 23.928 ms native Rust/shared; this is
the wrapper regression subset, not a claim about all Node workloads.

Temporary probes were run outside the timing samples, then removed. Go's `runtime.MemStats` boundary
covered the 1,000 inserts but excluded `BEGIN`/`ROLLBACK`; a forced batch-path control used the same
post-slice source. V8 `--trace-gc-nvp` covered the complete 3-warmup + 30-measured process and used
forced collections only to bound the first and residual allocation intervals. Rust used the same
counting-allocator boundary as slice 0.

| Core / probe | Forced batch path | Single-row path | Effect |
|---|---:|---:|---:|
| Rust calls / transaction | 707,057 | 707,057 | whole-lane counter indistinguishable |
| Rust requested bytes / transaction | 92,492,630 | 92,492,630 | whole-lane counter indistinguishable |
| Go mallocs / transaction | 85,144 | 80,144 | -5,000 (-5.9%; five per row) |
| Go allocated bytes / transaction | 44,866,920 | 44,722,872 | -144,048 (-0.3%) |
| Go GCs / transaction, median | 19 | 19 | unchanged |
| V8 allocated bytes / complete lane | 2,057,753,168 | 2,012,076,272 | -45,676,896 (-2.2%) |
| V8 natural GCs / complete lane | 51 (48 scavenges) | 50 (47 scavenges) | one fewer scavenge |

Rust's immutable B+tree rebuilding dominates the transaction counter; its reason to retain this
slice is the repeatable elapsed-time reduction and the explicit one-row control flow, not a claimed
allocator win. Go and TypeScript directly demonstrate the removed batch-temporary traffic.

A temporary scratch-only matrix (not added to the permanent cross-engine corpus) exercised the
fast path without secondary indexes; with ordinary, unique, expression, and partial indexes;
integer-only, variable-text, and 16 KiB long-value rows; transaction batches of 1/10/100/1,000; and
a true ten-candidate statement forced through the retained batch path. Times are mean transaction
latencies; every core returned the zero-row rollback checksum `4eb8c6181d9224ca` in every lane.

| Scratch lane | Go | Rust | TypeScript |
|---|---:|---:|---:|
| no secondary index, 1,000 rows | 3.232 ms | 10.534 ms | 5.973 ms |
| four mixed secondary indexes, 1,000 rows | 21.242 ms | 42.053 ms | 26.059 ms |
| integer-only, 1,000 rows | 3.195 ms | 8.739 ms | 4.765 ms |
| variable text, 1,000 rows | 2.557 ms | 5.682 ms | 12.892 ms |
| 16 KiB text, 100 rows | 10.860 ms | 10.956 ms | 271.393 ms |
| transaction batch 1 / 10 / 100 / 1,000 | 0.002 / 0.023 / 0.259 / 3.229 ms | 0.003 / 0.018 / 0.468 / 10.417 ms | 0.017 / 0.027 / 0.309 / 3.634 ms |
| ten-row statement × 100 | 3.599 ms | 13.249 ms | 3.316 ms |

Finally, three same-host process pairs compared the pre-slice engine with slice 1. The disposable
control worktree carried only the Go/Rust benchmark-handle lifetime fixes required by shared locking;
engine code stayed at `e5f8bed3`. Each cell is the delta between the median before and median after
process. All before/after checksums matched; the largest regression was +3.72%, inside the 5% gate.

| Regression lane | Go | Rust | TypeScript |
|---|---:|---:|---:|
| hot prepared PK lookup | -2.40% | +2.58% | -10.91% |
| cold PK ramp | +1.02% | +1.06% | -1.00% |
| full scan aggregate | -0.44% | -1.99% | -0.78% |
| resident concurrent reader | -0.70% | +1.35% | -0.49% |
| durable one-row commit | -1.80% | +3.72% | -6.70% |
| secondary-index UPDATE | -0.38% | +0.20% | -2.69% |
| secondary point-set DELETE | +0.62% | -0.37% | +0.77% |

The measurements also found and fixed a Go benchmark lifecycle issue exposed by shared locking:
each run now closes its owning `Database`, and concurrent readers are minted from that already-open
handle instead of attempting an illegal second in-process open.

**INSERT performance slice-2 result (2026-07-16).** Commit `606285f1` is the Slice-1 control: its
prepared statement reuses the parsed INSERT AST but deliberately has no DML-resolution cache. The
Slice-2 engine adds a separate immutable prepared-INSERT cache for plain `INSERT ... VALUES`, while
retaining fresh resolution for `INSERT ... SELECT`, `ON CONFLICT`, writable CTEs, subqueries, and
precompiled-regex shapes. The existing CPU-2-pinned `insert_rollback` lane used five retained
old/current process pairs for Go and TypeScript and six for Rust. Each cell is the median statistic
across those process results; every run retained checksum `ac02f0205c4f05c5`.

| Core / locking | Slice 1 mean | Slice 2 mean | Change | Minimum | p50 | p90 | p99 |
|---|---:|---:|---:|---:|---:|---:|---:|
| Rust / shared | 24.060 ms | 22.652 ms | -5.8% | 22.429 ms | 22.648 ms | 22.807 ms | 22.865 ms |
| Go / auto (shared) | 11.976 ms | 11.643 ms | -2.8% | 11.398 ms | 11.623 ms | 11.818 ms | 11.900 ms |
| TypeScript / auto (shared) | 17.020 ms | 15.879 ms | -6.7% | 10.713 ms | 13.221 ms | 23.631 ms | 29.152 ms |

The cache is exercised inside the lane's explicit transaction: the first INSERT may fill only when
the visible target schema exactly matches the committed schema, and the remaining 999 executions
hit. Working DDL cannot fill or overwrite an older committed entry. Estimator revisions are absent
from the DML signature because successful INSERTs advance them; database/attachment identity,
catalog generation, target name, and temp-shadow state remain validity inputs. Exact
cache-hit tests in all three cores cover DDL, drop/recreate, detach/reattach, collation upgrade,
another core, temp shadowing, rollback restoration, privileges, read-only state, result/error/cost,
and serialized tree bytes. Go additionally races concurrent sessions against the atomic cache slot.

One-shot execution was measured separately with temporary benchmark-only routing and then removed.
It averaged 13.759 ms Go, 25.284 ms Rust, and 18.623 ms TypeScript: respectively 18.2%, 11.6%, and
17.3% slower than the cached prepared lane. These one-shot values include parsing as well as DML
resolution and therefore are **not** used to attribute the cache's pure resolution savings; the
Slice-1 prepared control above is the attribution baseline.

Temporary allocation probes were also removed after collection:

| Core / probe | Slice 1 / fresh resolution | Slice 2 / cached | Effect |
|---|---:|---:|---:|
| Rust allocator calls / transaction | 644,625 | 619,625 | -25,000 (-3.9%; 25 per row) |
| Rust requested bytes / transaction | 91,781,589 | 88,895,589 | -2,886,000 (-3.1%; 2,886 per row) |
| Go allocations / transaction | 36,547 | 25,546 | -11,001 (-30.1%; 11 per row) |
| Go allocated bytes / transaction | 29,136,910 | 28,520,862 | -616,048 (-2.1%) |
| V8 allocated bytes / complete lane | 1,988,316,072 | 1,945,251,584 | -43,064,488 (-2.2%) |
| V8 scavenges / complete lane | 48 | 46 | two fewer |

The Go allocation comparison clears only the DML cache between executions, so both sides retain the
same prepared AST. The Rust counts bound the same 1,000-row transaction. V8 tracing covers one full
harness process and is allocation/GC evidence rather than object-count equivalence with native cores.

Three paired result processes sampled unrelated hot lookup, cold ramp, and full-scan controls; three
durable-write pairs were sufficient for Rust/TypeScript, while Go's noisy fsync lane was extended to
nine alternated pairs. All before/after checksums matched. Every median stayed within the 5% gate:

| Regression lane | Go | Rust | TypeScript |
|---|---:|---:|---:|
| hot prepared PK lookup | +3.33% | -1.06% | -0.41% |
| cold PK ramp | -2.96% | +0.40% | +0.99% |
| full scan aggregate + filter | +1.41% | -1.78% | -0.70% |
| durable one-row commit | +0.52% | +2.16% | -2.32% |

Finally, five exclusive Rust runs measured 18.006 ms mean (17.816 ms minimum, 18.003 ms p50,
18.118 ms p90, 18.173 ms p99). Slice 2's Rust/shared mean remains **25.8% slower** than exclusive.
The prepared cache materially reduces work but does not solve the glibc/background-thread gap; Rust
copy-on-write entry sharing remains the next material INSERT follow-on.

**INSERT performance slice-3 result (2026-07-16).** Commit `6ea56620` is the Slice-2 control. Three
Rust prototypes used the same correctness suite, CPU-2-pinned `insert_rollback` lane, and temporary
counting-allocator boundary around 1,000 cached prepared executions. Candidate A stored decoded keys
and rows behind `Arc`; Candidate B edited only a dirty (`page == 0`) node for which `Arc::get_mut`
proved unique ownership; the hybrid combined both. Every prototype retained checksum
`ac02f0205c4f05c5`.

| Prototype | Alloc/realloc calls | Requested bytes | Shared mean | Exclusive mean | Representation impact |
|---|---:|---:|---:|---:|---|
| Slice 2 path-copy | 674,827 | 89,576,333 | 22.610 ms | 18.026 ms | existing `Vec<Vec<u8>>` / `Vec<Row>` |
| A: shared entries | 107,571 | 36,498,931 | 10.682 ms | 10.216 ms | changes node entries and serializer seams |
| B: unique dirty | 73,952 | 5,406,047 | 2.666 ms | 2.467 ms | localized to Rust `PMap::insert` |
| A+B hybrid | 87,878 | 4,985,447 | 3.118 ms | 2.806 ms | both mechanisms |

Candidate A's decoded read path borrowed through the `Arc` and therefore performed no per-entry
refcount bump, but retained an extra pointer indirection. Six alternated hot-lookup processes put its
median mean at 2.426 µs/op versus 2.333 µs/op for the unchanged representation (+4.0%); three
full-scan processes put it at 49.706 ms versus 51.676 ms (-3.8%, noise). More importantly, B captured
substantially more of the INSERT gain without changing the read representation. The hybrid saved only
420,600 requested bytes beyond B while adding 13,926 calls and slowing shared INSERT by about 17%.
Candidate B is therefore the sole retained mechanism.

The final attribution run used five alternated Slice-2/current shared-process pairs, after the same
discarded build/process warmup shape as the earlier slices. Each cell is the median per-process
statistic; checksums remained identical.

| Rust/shared | Slice 2 | Slice 3 | Change |
|---|---:|---:|---:|
| Mean | 22.610 ms | 2.666 ms | -88.2% |
| Minimum | 22.379 ms | 2.586 ms | -88.4% |
| p50 | 22.594 ms | 2.664 ms | -88.2% |
| p90 | 22.777 ms | 2.706 ms | -88.1% |
| p99 | 22.832 ms | 2.721 ms | -88.1% |

The retained allocator comparison removes **600,875 calls (89.0%)** and **84,170,286 requested
bytes (94.0%)** per transaction. Five final shared/exclusive pairs measured 2.679 ms shared and
2.467 ms exclusive, an **8.6%** remaining gap—far below Slice 2's 25.8%, but still outside the 5%
goal, so the background-thread/glibc effect is reduced rather than claimed eliminated.

The implementation preserves the existing copy-on-write fallback whenever a snapshot, cursor,
writable-CTE read pin, or other root alias exists, and never mutates a clean node even when unique.
The focused multi-level test proves both guards by node identity. The full Rust unit/integration suite
(793 tests), shared byte-fixture verifier, snapshot/cursor/writable-CTE/attachment guards, lazy large
value batteries, incremental persistence/reclamation tests, and exact split-shape costs all pass.
Because table and ordered secondary-index stores share `PMap`, the same path covers both trees; delete
and rebalance deliberately remain path-copy.

**INSERT performance slice-4 result (2026-07-16).** Commit `7f66dd58` is the Slice-3 / Go+TS
path-copy control. Slice 4 stamps Go and TypeScript INSERT-built dirty nodes with an opaque private
mutation-generation token. Snapshot/store clone, pull-cursor creation, mutable working-snapshot
cursor capture, and publication invalidate the token; only an active-token match plus `page == 0`
permits in-place leaf/interior edits. The first write after an alias path-copies as before, while later
writes reuse that new dirty suffix. Delete/rebalance remains path-copy. Five CPU-2-pinned control and
current processes retained checksum `ac02f0205c4f05c5`:

| Core | Path-copy median process mean | Transient median process mean | Change |
|---|---:|---:|---:|
| Go / auto (shared) | 11.661 ms | 3.821 ms | -67.2% |
| TypeScript / auto (shared) | 16.182 ms | 14.983 ms | -7.4% |

TypeScript's elapsed samples remain GC-bimodal, so its allocation trace is the stronger attribution.
One complete 3-warmup + 30-measured V8 trace reduced between-GC allocated bytes from 1,949,253,680
to 909,015,976 (-53.4%), total GC events from 48 to 31, and scavenges from 46 to 29. Three Go
`runtime.MemStats` probes, forced to a collected heap after warmup and bounded around the 30 measured
transactions, produced these medians:

| Go probe / complete measured lane | Path-copy | Transient | Change |
|---|---:|---:|---:|
| allocated bytes | 1,332,089,704 | 139,878,568 | -89.5% |
| mallocs | 2,045,434 | 1,456,979 | -28.8% |
| GC cycles | 568 | 45 | -92.1% |
| GC pause | 2.571 ms | 0.221 ms | -91.4% |

Three paired control processes stayed within the 5% gate with identical checksums: Go hot prepared
PK lookup +1.82%, full-scan aggregate/filter +0.08%, and durable one-row commit -0.21%; TypeScript
respectively -1.90%, -0.89%, and +1.27%. Focused tests compare root-to-leaf object identity across
unaliased reuse, clone and cursor invalidation, and the clean-page guard. Existing rollback,
writable-CTE, attachment, commit, and write-transaction-cursor guards exercise the corresponding
snapshot-generation boundaries. The transient is therefore retained in both cores.

**INSERT performance slice-5 final gate (2026-07-16).** The final tree is Slice-4 commit `b2cb33d3`
plus one integration-only Rust target-gating correction: the native hard-link check is compiled only
on Unix/Windows, so the documented `wasm32-wasip1` `locking=none` build works again. No SQL, cost,
file-byte, or native locking behavior changed. The final `insert_rollback` run used the Slice-0 host
and protocol (Linux 6.17 / glibc 2.39, Intel Core Ultra 9 285K, rustc 1.92.0, Go 1.26.3, Node
24.16.0), pinned every process to CPU 2, discarded one process warmup, and retained five processes.
Rust alternated `shared, exclusive` within every pair. Every run returned checksum
`ac02f0205c4f05c5`; each final cell below is the median of that statistic across the five retained
processes.

| Core / locking | Slice-0 mean | Final mean | Change | Minimum | p50 | p90 | p99 |
|---|---:|---:|---:|---:|---:|---:|---:|
| Rust / shared | 24.546 ms | 2.684 ms | -89.1% | 2.629 ms | 2.681 ms | 2.728 ms | 2.747 ms |
| Rust / exclusive | 19.376 ms | 2.480 ms | -87.2% | 2.422 ms | 2.481 ms | 2.516 ms | 2.535 ms |
| Go / auto (shared) | 12.174 ms | 3.818 ms | -68.6% | 2.584 ms | 3.886 ms | 4.645 ms | 4.747 ms |
| TypeScript / auto (shared) | 18.880 ms | 15.381 ms | -18.5% | 7.891 ms | 14.712 ms | 20.876 ms | 25.771 ms |

Rust/shared remains **8.2% slower by mean** (8.1% by p50) than Rust/exclusive. The original 26.7%
gap is materially smaller, but the final 5% target is **not met**. The alone lease still performs zero
foreground coordination syscalls and zero per-transaction meta reads; the remaining difference is the
Linux/glibc allocator-mode effect of having started the background join-probe thread. `locking=auto`
therefore remains the safe shared default, while `locking=exclusive` remains the explicit
single-process maximum-performance choice. (Historical: shared mode, its alone lease, and its join
probe were later retired for the page service, where `locking=auto` makes a lone opener a
page-service owner — [locking.md](locking.md) §1.)

The final allocation/GC decision uses the isolated retained probes from Slices 3–4 rather than adding
instrumentation to this timing run. Rust unique-dirty mutation removes 89.0% of allocator calls and
94.0% of requested bytes versus the Slice-2 path-copy control. Go generation-owned transients remove
89.5% of allocated bytes, 92.1% of GC cycles, and 91.4% of GC pause versus its Slice-3 path-copy
control. TypeScript removes 53.4% of between-GC allocated bytes and 17 of 46 scavenges. The rejected
Rust shared-entry and hybrid prototypes remain recorded above; no allocator, arena, or dependency was
added.

The complete final primary matrix used a disposable fingerprinted dataset, one CPU-2-pinned process
per core, and each lane's authored warmup plus measured iterations. Times are per rolled-back
transaction; the long-value lane inserts 100 × 16 KiB values, the others perform 1,000 row writes.
The mixed lane maintains primary, ordinary, expression, partial, and unique-secondary indexes. Every
checksum agreed across Rust, Go, and TypeScript (the ordinary lanes produced `31fa351a8f12676d`, the
long-value lane `179e820b35045fba`). The disposable corpus/data/results are not committed.

| Final primary lane | Go | Rust/shared | TypeScript |
|---|---:|---:|---:|
| no secondary index | 1.086 ms | 1.055 ms | 4.792 ms |
| mixed secondary indexes | 5.067 ms | 3.867 ms | 17.117 ms |
| integer-only row | 1.255 ms | 1.271 ms | 3.263 ms |
| variable-width text row | 1.275 ms | 1.320 ms | 5.651 ms |
| 16 KiB text, 100 rows | 10.755 ms | 8.687 ms | 263.628 ms |
| transaction batch 1 | 0.024 ms | 0.035 ms | 0.068 ms |
| transaction batch 10 | 0.043 ms | 0.047 ms | 0.080 ms |
| transaction batch 100 | 0.133 ms | 0.141 ms | 0.453 ms |
| transaction batch 1,000 | 1.063 ms | 1.059 ms | 2.625 ms |
| ten-row statement × 100 | 1.084 ms | 0.857 ms | 1.926 ms |

The permanent affected-lane matrix then ran from the checked-in corpus, again pinned to CPU 2. Each
cell is one harness process mean after the lane's built-in warmup. Checksums agreed across all three
cores in all twelve lanes; the result covers durable commit, reusable UPDATE/DELETE tree work, hot
and cold PK lookup, full scan, and one/four-reader resident and cold-fault paths.

| Permanent lane | Go | Rust/shared | TypeScript |
|---|---:|---:|---:|
| `insert_rollback` | 3.965 ms | 2.693 ms | 15.335 ms |
| `insert_commit_durable` | 3.182 ms | 3.444 ms | 4.018 ms |
| `secondary_lookup` | 0.015 ms | 0.012 ms | 0.043 ms |
| `secondary_update` | 0.275 ms | 0.379 ms | 0.654 ms |
| `secondary_pointset_delete` | 2.337 ms | 3.966 ms | 3.689 ms |
| `point_lookup_pk_ramp` | 0.003 ms | 0.003 ms | 0.011 ms |
| `point_lookup_pk` | 0.002 ms | 0.002 ms | 0.007 ms |
| `full_scan_agg_filter` | 33.337 ms | 50.530 ms | 143.357 ms |
| `concurrent_read_pk_r1` | 0.012 ms/op | 0.008 ms/op | 0.032 ms/op |
| `concurrent_read_pk_r4` | 0.012 ms/op | 0.008 ms/op | 0.021 ms/op |
| `concurrent_read_pk_cold_r1` | 0.030 ms/op | 0.031 ms/op | 0.068 ms/op |
| `concurrent_read_pk_cold_r4` | 0.029 ms/op | 0.030 ms/op | 0.066 ms/op |

The final CPU-pinned Node/Rust write subset also agreed on every checksum. Unlike the pre-transient
full wrapper run, the optimized wrapper now wins rollback INSERT and UPDATE over pure TypeScript,
durable commit is fsync-noisy and close, and TypeScript still wins the point-set DELETE. The delivery
decision therefore remains workload-dependent, not “native TS wins writes” or “the wrapper always
runs at Rust speed.”

| Affected write lane | Pure TS | Node/Rust wrap | Native Rust |
|---|---:|---:|---:|
| `insert_rollback` | 15.335 ms | 7.600 ms | 2.693 ms |
| `insert_commit_durable` | 4.018 ms | 3.425 ms | 3.444 ms |
| `secondary_update` | 0.654 ms | 0.462 ms | 0.379 ms |
| `secondary_pointset_delete` | 3.689 ms | 4.250 ms | 3.966 ms |

The integration gate passed the three core unit suites, shared conformance/cost corpus in memory and
disk modes, byte-exact goldens and cross-core round trips, Go's full race suite, stepped Rust/Go race
conformance, every Rust/Go/Node real-process pairing, TS Node/browser/worker typechecks, and the real
Chromium OPFS durability tests. The full `mise run ci` gate also passed, including all core/consumer
tests, the 2,280-check cross-core NoREC sweep, and the reducer self-test. No `/web` change is needed
because SQL and host APIs are unchanged.

**DELETE unique-dirty result (2026-10-17).** INSERT Slice 3 left remove/rebalance on the pure
path-copy form. Every Rust delete therefore copied the whole holding leaf (`decoded_parts`) and the
root-to-leaf interior spine, so repeated deletes in one transaction were O(leaf size) each. Rust now
applies INSERT's rule (`Arc::get_mut` uniqueness plus `page == 0`) to remove and rebalance
([transactions.md §3](transactions.md)). Go and TypeScript are unchanged. The merge, split, and
abandon decisions are those of the path-copy form, so tree shape, bytes, and costs do not move.

Four scratch lanes were added (`delete_rollback_serial`, `delete_rollback_random`,
`delete_range_rollback`, `delete_insert_churn`). Each builds a fresh 100k-row
`(id bigint PRIMARY KEY, v bigint, note text)` table and rolls each transaction back. The control
is master `e1085846`.

Allocation evidence came from a temporary counting global allocator (not committed). It wrapped
one transaction over a durable 100k-row file database (`locking=exclusive`) and took the median of
five retained transactions:

| Workload / transaction | Alloc/realloc calls (base → after) | Requested bytes (base → after) |
|---|---:|---:|
| 1,000 consecutive-key deletes | 886,784 → 94,120 (−89.4%) | 67.9 MB → 6.0 MB (−91.1%) |
| 1,000 random-key deletes | 737,108 → 261,448 (−64.5%) | 74.8 MB → 34.8 MB (−53.5%) |
| one 10,000-row range delete | 7,671,169 → 55,431 (−99.3%) | 610.7 MB → 12.9 MB (−97.9%) |
| 1,000 PK re-keys (delete + insert) | 937,060 → 144,396 (−84.6%) | 70.6 MB → 8.7 MB (−87.6%) |

Random deletes keep the most allocation: each one usually faults and decodes a different clean
leaf once, and that cost is inherent.

Wall clock used four alternated base/after rounds of the Rust `bench-jed` binary. Each variant was
built in its own worktree, run against the same corpus and data, and pinned to one CPU on a host
that other benchmark jobs shared. Each cell is the median of the four process means; every
checksum agreed.

| Rust lane | Base | After | Change |
|---|---:|---:|---:|
| `delete_rollback_serial` | 28.006 ms | 2.807 ms | −90.0% |
| `delete_rollback_random` | 33.946 ms | 16.220 ms | −52.2% |
| `delete_range_rollback` | 249.540 ms | 7.934 ms | −96.8% |
| `delete_insert_churn` | 29.265 ms | 5.130 ms | −82.5% |
| `fk_cascade_delete_indexed` | 45.062 ms | 2.106 ms | −95.3% |
| `fk_cascade_delete_unindexed` | 44.596 ms | 16.625 ms | −62.7% |
| `fk_delete_parent_indexed` | 0.314 ms | 0.142 ms | −55.0% |
| `secondary_pointset_delete` | 4.242 ms | 2.243 ms | −47.1% |
| `gin_delete` | 2.094 ms | 1.333 ms | −36.3% |
| `fk_delete_parent_unindexed` (scan-bound control) | 97.679 ms | 95.658 ms | −2.1% |
| `insert_rollback` (control) | 2.738 ms | 2.783 ms | +1.7% |
| `secondary_update` (control) | 0.392 ms | 0.395 ms | +0.7% |
| `full_scan_agg_filter` (control) | 55.808 ms | 56.815 ms | +1.8% |
| `point_lookup_pk` (control) | 2.5 µs | 2.7 µs | +8% (spread 59–201%, noise) |

The read path is unchanged, so the controls stay within their own round-to-round spread. One
smoke run on the base binary put the other engines on the same lanes (serial / random / range /
churn, mean per transaction) at 17.6 / 51.8 / 10.7 / 24.2 ms for PostgreSQL and 0.33 / 49.7 / 0.56 /
0.67 ms for SQLite. The
gap that remains to SQLite on the serial and range lanes is the per-statement executor path plus
merges, not tree copying. A focused test, `remove_in_place_matches_path_copy`, keeps the edited
tree structurally identical to a pinned, always path-copied twin. It covers every step of 3,000
removes, with variable weights so merges overflow and split back, plus interleaved re-inserts and
misses. `remove_reuses_only_unique_dirty_paths` proves the alias guard and the clean-node guard by
node identity. The same transient for Go and TypeScript is a separate follow-on in TODO.md.

**Within-bucket histogram interpolation (2026-12-01).** [statistics.md §6.2](statistics.md) places
an integer, date, timestamp, or decimal range bound inside its histogram bucket instead of at the
bucket's edge. Two alternating base/after rounds (base `cf4f1018a`) over the `statistics_*` and
`custom_plan_*` lanes on all three native harnesses agreed on every checksum. Those lanes are
equality and GIN predicates, which interpolation does not touch; they stayed within round-to-round
spread. The new lane `statistics_range_interpolated` is a range whose estimate moves across the
full-scan/index boundary: `k < 520` matches 5,190 of 100,000 rows; the step CDF estimated about
5,900 and chose the full scan, while interpolation estimates about 5,260 and chooses the secondary
index (p50 ms, both rounds):

| Core | base (full scan) | after (index) |
|---|---:|---:|
| Rust | 3.79 / 3.62 | 2.21 / 2.24 |
| TypeScript | 9.00 / 9.21 | 5.23 / 5.32 |
| Go | 2.39 / 2.47 | 3.11 / 3.19 |

The estimate is right in every core; the plan it buys is not uniformly faster. Go's full scan is the
fastest of the three, so at 5% selectivity its index plan loses about 30%. That is a cost-model
calibration question for the index-fetch unit, not an estimate error. Linux x86-64, Node 26.10.0.

## 1. Purpose and non-goals

The benchmark suite answers two questions, continuously:

1. **Cross-core** — how do the three jed cores (Rust, Go, TS) compare against each other
   on the same workload?
2. **Cross-engine** — is jed's performance *at least tolerable* next to PostgreSQL and
   SQLite on the same workload?

This is **wall-clock** measurement and therefore deliberately **outside the conformance
contract and `mise run ci`** (CLAUDE.md §10): timings are environment-relative and
nondeterministic, and must never gate a build. What *is* checked — loudly — is the
**answers**: every result carries a checksum of the returned rows, and the report fails
if any two engines/cores/drivers disagree for the same benchmark (§6). A benchmark run
is thus also a small differential test.

Non-goals: micro-benchmarks of internal functions (use `cargo bench`/`testing.B` ad hoc
if needed), benchmarking the deterministic *cost* units (cost is asserted exactly in the
conformance corpus — `spec/design/cost.md`), and adversarial true-parallelism *stress*
(random-schedule, invariant-checked — that is the Layer 3 stress runner below, not a
benchmark). *Wall-clock* concurrent-reader **throughput** — once a non-goal pending
file-backed concurrent sessions — **has since landed** as the `concurrent_read` kind (§8.1),
now that the slice-7 convergence (session.md §2.4/§10) gives a shared `Database` minting
concurrent reader `Session`s. **Correctness**-under-concurrency is *also* covered, by a
sibling bench-family harness: the Layer 3 stress runner (`spec/design/concurrency-testing.md`
§6) shares these modules' machinery (the splitmix64 PRNG, the FNV-1a answer checksum) via a
`stress` binary per core, run by `mise run stress` — see §2.

### Cost checkpoints

Measure with limits enabled. Include a budget large enough to finish and one that
stops the query during execution. A rejected query should stop on its active path.
`mise run bench:go-cost` measures time and allocations for a filtered count and a
grouped primary-key join over a generated local database. Both modes also arm
the session budget. This focused diagnostic is separate from the comparison suite.

## 2. Layout

```
bench/
  corpus/benchmarks.toml   # benchmark definitions (shared by every harness)
  corpus/datasets.toml     # dataset spec (shared by bench-setup and fingerprint checks)
  go/                      # Go harness module (jed-bench) — own go.mod, never impl/go's
  rust/                    # Rust harness package (jed-bench) — own Cargo.toml, never impl/rust's
  ts/                      # TS harness package — own package.json, never impl/ts's
  go/cmd/stress, rust/src/bin/stress.rs, ts/src/stress.ts   # Layer 3 concurrency-stress runner
                           #   (concurrency-testing.md §6); reuses the PRNG + checksum below
  data/                    # GITIGNORED: generated {small,large}.{jed,sqlite} + *.fingerprint
  results/                 # GITIGNORED: <UTC-stamp>/<lang>-<binary>.jsonl per run (+ stress/)
stress/*.stress.toml   # Layer 3 stress workloads (run by `mise run stress`)
scripts/bench_report.rb # aggregator (mise run bench:report)
```

PostgreSQL benchmark data lives in this checkout's own PostgreSQL cluster (databases
`jed_bench_small`, `jed_bench_large`, `jed_bench_scratch`), reached over its Unix socket like the
oracle — `PGHOST`/`PGPORT` come from `.dev/` via mise, trust auth. The cluster must be running
(`mise run dev`); `mise run bench:setup` creates the databases, so they are regenerable rather than
persistent infrastructure.

The corpus is data, the harnesses are code: each harness parses the same two TOML files
and runs the same benchmarks; only the engine driver differs per binary (§7). New
benchmarks are added by editing `benchmarks.toml` (and, if they need new data,
`datasets.toml` + a `generator_version` bump — §5).

## 3. Benchmark corpus — `bench/corpus/benchmarks.toml`

```toml
schema_version = 1

[[bench]]
name        = "point_lookup_pk"     # fully-hot lane; point_lookup_pk_ramp keeps the short warmup
description = "Fully-hot PK point lookup on 1M rows after warming the leaf working set"
dataset     = "large"               # "small" | "large" | "scratch" (§8)
kind        = "query"               # "query" | "write_rollback" | "write_durable" | "concurrent_read" (§8.1) | "concurrent_write" (§8.1.1) | "cold_open" (§8.3)
sql         = "SELECT id, customer_id, amount, note FROM orders WHERE id = $1"
warmup      = 50000                 # enough random probes to touch essentially every leaf
iterations  = 170000                # timed iterations (see "Iteration counts" below)
seed        = 4201                  # splitmix64 seed for this bench's param stream (§4)

[[bench.param]]                     # one entry per $N, ascending
gen = "int_uniform"                 # "int_uniform" | "serial" | "text" | "int_window" | "int_array"
min = 1                             # int_uniform: inclusive bounds
max = 1000000
```

Scratch database cleanup must follow session and database shutdown. In particular,
the page service may need its listening socket to wake the accept loop during
shutdown. Keep the temporary directory alive until these handles have closed.

**GIN controls.** Compare `gin_contains` (two-term intersection),
`gin_overlaps` (ordered union), and `gin_member` (one posting list) with
`gin_overlaps_recheck`. The last query projects the stored array length
alongside the id, requiring a table lookup. The other three can answer
directly from posting keys. Keep the seeds, driver, cost limits and
verification prefixes fixed when comparing versions.

`gin_overlaps_window` uses the same postings and projection in reverse
order with LIMIT 100 OFFSET 50. The two non-covering controls should
recheck directly on the table leaf without assembling input rows.
Check for `scan/index` with zero materialized rows on these packed data,
and exactly 150 candidates on the window. `gin_pair_contained` also
exercises lossy rechecks, where only a fraction of candidates survive.

**GIN maintenance.** Compare the existing two-tag intersection delete
(`gin_delete`) with one primary-key deletion (`gin_delete_pk`) and all
matches of one tag (`gin_delete_tag`). The latter revisits leaves and
edits thousands of postings. `gin_update_pk` exercises removal and
reinsertion on a single row. `gin_update_tag` uses the one-tag deletion's
bindings and replaces each matching array with two new tags.
`gin_update_existing` uses the same bindings and assigns two existing
tags. This interleaves additions with existing postings and exercises
individual replacements and splits inside a run.
`gin_update_same` repeats the selection but assigns each array to itself.
It still writes the table row and computes both term sets. No posting
should move.
`gin_insert_batch` adds 1,024 rows to an existing index, both extending
posting lists and creating new ones. Compare these larger writes with
the primary-key cases to distinguish batched maintenance from per-row
overhead. Each case uses the same 200,000-row table,
one statement per transaction and rollback. These measure statement
execution with rollback and exclude commit and subsequent cleanup.

`gin_leaf_delete` separates the effect of index locality from the
scattered tag workloads. A range delete on a 16,384-row scratch table
trims 1,024 neighboring posting lists of length 16, another 1,024 of
length four, and removes 1,024 singleton lists. The index is built before
timing. Each iteration rolls back to the same tree.

`array_delete_sparse` and `gin_delete_sparse` delete the same 1,024
rows, one in every 32, from a scratch table of packed integer arrays.
Only the latter builds a GIN index. The first measures the scan and
base-table edits, including space checks on the surviving leaf records.
The second adds the work of maintaining the posting lists.
`array_replace_sparse` and `gin_update_sparse` use the same two tables
to replace three-element arrays with two-element arrays. Both retain
the first term and add a term absent from the original data, still
within the original nine-bit offset range. Compare them to separate
the work of changing packed table rows from GIN maintenance.
`array_rebase_sparse` changes the same rows without GIN. The seed adds
eight to each original tag. Each replacement keeps its first tag and
introduces zero. Every affected packed leaf with surviving elements must
now rebase their offsets even though nine bits still suffice.
`array_update_sparse` adds an integer score and increments it on
the same subset, preserving the array payload. `array_delete_miss`
tests every score on that table and matches none. It isolates the
sequential scan from row construction, staging and tree edits.
`staged_insert` inserts 4,096 rows into an empty integer primary tree
with no secondary indexes. Run it with memory limits enabled to include
per-key pending-write accounting. These cases roll back each iteration.

**Leaf key patches.** `fixed_key_delete_sparse` and `text_key_delete_sparse`
remove the same 1,024 of 32,768 IDs, one every 32 rows. The first table
stores just a bigint primary key. The second stores the ID and a text
primary key with a shared path prefix, exercising the variable-key
directory. Neither tree has a secondary index. The rollback runs measure
the statement path. Use the durable runs to measure serialization.

**Durable mutation phases.** `mise run bench:mutations` is an opt-in
companion to the rollback cases. It reuses the leaf, sparse and tag
DELETEs, the sparse and tag UPDATEs (new, existing and unchanged
terms), and the 1,024-row GIN batch INSERT, including the three sparse
array controls without GIN and both leaf key patches. Use the original
SQL and bind the first generated tag (270) for every tag trial. Each
core gets a fresh, synced private copy of the same closed seed per
sample. An initial small marker commit
and a prepared run with rollback warm the writer outside the timers.
Measure BEGIN, prepared statement execution and synchronous COMMIT
separately. Report the median of each phase and of each sample's sum.
Read the newest committed meta after the worker closes the file. Report
the number of pages published by the timed transaction alongside both
times. Sum the manifest entry count, manifest overflow page count and
one alternate meta page. This excludes file growth padding and the
untimed marker transaction. Keep both cost ceilings and the query memory limit on. Record affected
rows and statement cost, check committed file bytes across runs and
cores, and reopen the result to check row counts and tag or ID probes. Fixture
creation, copying, preparation, warmup, closing and verification are
untimed. Retain raw samples under `bench/results/`. The regular suite's
rollback and autocommit timings keep their existing meaning.

Use `--preallocate` as a control for file growth. Append one seed
length of zeros to each closed seed before copying it. The trial
still syncs the copy, warms the writer and uses synchronous commit.
Record physical seed and final file sizes alongside the raw samples.
Their difference includes the untimed marker write. Check whether
growth actually occurred before interpreting a timing difference.
Compare file hashes within the same allocation mode.

`gin_skip_after_insert` times a dense intersection after loading an
already indexed 3,000-row table. It detects read regressions from
changes to posting order and leaf boundaries (gin_skip_scan.test).

**Covering GIN plan selection.** `gin_covering_common`,
`gin_covering_common_recheck`, `gin_covering_rare` and `gin_empty_contains` use the same
16,384-row table after ANALYZE. Each array has two distinct tags.
Tag 0 occurs in 12,288 rows. Each tag from 2 through 65 occurs in 256
rows. All 66 terms fit in the term statistics. Compare the selected
scan and the estimated and actual cost for the same bindings. The
key-only queries should use GIN at both frequencies. Projecting the
array length as well requires table rows, so the common-tag control
should retain its table scan. Empty containment should go straight to
the table, where every row qualifies. All four return keys in ascending order.

**Aggregate controls.** Use `int_array_unnest_scan` and `int_array_unnest_mixed`
to exercise a lateral array source with a simple fold and then with multiple
accumulators including exact SUM. Compare `int_array_cardinality_scan` with
`int_array_cardinality_mixed` to check that adding count and extrema still
reads the same packed lengths. `varscan_array_contains`, `gin_stats_common_tag`
and `custom_plan_gin_common_tag` cover stored-element comparisons on text
and bound integer terms. Inspect the rare bindings separately for indexed
access. For `control_win_spool`, verify that the distinct and limit nodes
receive only their own work when the window preserves primary-key order.
`join_conditional_totals` varies the selector
within each dimension key and combines repeated labels across dimensions.
Compare with the tracker and taxi reads using their original SQL.

**First-use diagnostics.** Run `mise run bench:first_use` on the indexed medium
tracker. For the dashboard, both team reports, triage and release, measure fresh
handle open, session creation, parse/prepare, query start and cursor drain. Start
includes snapshot acquisition, binding, planning and any engine work before the
cursor returns. Drain includes row production and checksum. Timing the same
statement again, then a newly prepared copy on that handle, separates reuse
from the effect of loading pages. These are observable API boundaries. They
cannot attribute the entire first-call difference to planning. Keep startup
samples separate from later opens in the same process. Check rows, answer
checksum and statement cost for every sample with the same limits as the full
application run. The normal workload timing protocol stays unchanged.

**Finite host limits.** Use `mise run bench:run join_inl_topn --limited --time-ms 100`
or `mise run bench:workloads issues --limited --time-ms 100` to exercise the
three native cores with both cost ceilings and query memory accounting active.
The profile in `BenchRun::LIMITS` allows 250 million cost units per statement,
one billion per session and a default of 64 MiB per query. For the complete
suite use `--limited --memory-mib 512` on both runners. Grouping and deduplicating
the long-text fixture can exceed 64 MiB. This changes only the query memory
ceiling. Use the same value on both revisions being compared.
Setup on the same connection,
warmup and verification consume session cost too. A real limit failure fails
the case, including failures delivered while consuming the cursor. Check the
terminal cursor error before validating a row count or a checksum.
PostgreSQL and SQLite retain their normal configuration. This mode
omits wrapper drivers because those harnesses cannot set the same session
options. The run manifest records the limits and resume restores them. Keep
the original SQL, iteration schedule and answer checks unchanged.

**Time budgets and verification.** `bench:run` uses a per-driver target
of 700 ms of summed measured latency for ordinary reads and rolled-back
writes. `--time-ms N` selects another target. Authored iterations are the
ceiling. Stop after the first whole operation reaching the target and
completing the check sample. This is not a query timeout. Setup, warmup and
post-run checks are outside the budget. Cap ordinary warmups at five to bound
work before timing. The generated run corpus pins that common warmup and the
same seed for every driver. It records `time_ms` and `check_iterations`.

For a constant query check one answer. With parameters check the first eight
measured draws (or all if fewer). Snapshot the cumulative checksum at that
boundary. Continue draining and folding every timed result so the measured
work stays consistent, including row-count checks where declared. The saved
checksum detects disagreements in the common sample only. The rollback
check remains the final table count, with at least one measured rollback.
Report actual measured counts and use them for every denominator.

Keep fixed counts for the two point-lookup warm-cache experiments, serial
streams, transactions, durable writes, concurrent reads and cold opens.
Application workloads default to their prescribed samples. On named suites
and `all`, `bench:workloads --time-ms N` applies the same budget to repeatable
reads, including warm reports. Keep single first executions and stateful
cases fixed. Smoke always uses the full pinned sequence. Resume restores
the saved budget. `--fixed` on
`bench:run` uses the original warmup and count and checks every measured
answer. Direct driver runs on the authored corpus use this fixed protocol too.

Row counts follow the same thinking: a benchmark whose cost per row is constant gains nothing from
more rows. On 2026-11-12 the four regex lanes (`regex_filter_scan`, `regex_replace_captures`,
`similar_to_filter_scan`, `similar_substring`) moved from `large` (1M rows) to `small` (10k rows),
and the nested-loop reference pairs shrank to about 1M candidate pairs: `where_pushdown_join` and
`on_pushdown_join` to 1,000-row inputs, `hash_join_equijoin` to 1,000-row inputs with 200 keys, and
`join_reverse_inl` to a 10,000-row inner with a 100-row driver, each with its reference. Numbers
recorded elsewhere in this document for those lanes were measured at the earlier sizes.

Optional keys:

- `expect_rows_per_iter = N` — sanity gate: abort if any measured iteration returns a
  different row count.
- `engines = ["postgres", ...]` — allowlist; default is all three. The escape hatch for
  a benchmark only some engines can run.
- `batch = N` — write kinds only: statements per iteration (§8). For `write_durable`, N > 1
  wraps them in one durable commit.
- `writers = N` and `commit_durability = "visible" | "local"` — `concurrent_write` only (§8.1.1):
  the number of writer `Session`s minted from the bench's `Database`, and their commit durability
  (default `visible`).
- `readers = N` — `concurrent_read` only: the number of reader `Session`s minted from the
  one shared `Database` (§8.1).
- `setup_sql = ["..."]` — write kinds only: statements run once before warmup.
- `host_functions = true` — the bench calls the bench host functions (§8.2); a driver that
  does not register them skips it.
- `relaxed = true` — `write_durable` only: run the lane under each engine's relaxed-durability
  mode (§8). A jed driver that cannot open with `synchronous = off` skips it.
- `cache_bytes = N` — open the jed dataset with an N-byte page-cache budget (§8.1). A jed driver
  that cannot set it skips the bench; the other engines ignore it.
- `[bench.sql_override]` / `[bench.setup_sql_override]` — per-engine SQL text keyed by
  `jed` / `postgres` / `sqlite`, used only where dialects genuinely diverge (v1 uses it
  once, for the scratch table's SQLite rowid-pk DDL — §8).

Param generators: `int_uniform` (`min`/`max`, drawn as `min + next() % (max-min+1)`),
`serial` (`start`; a monotonic counter that does **not** consume the PRNG — collision-free
ids), `text` (`min_len`/`max_len`; a length draw then per-char draws — §4), and `int_window`
(`base`/`off_min`/`off_max`; the value of an **earlier** param at index `base` plus
`int_uniform(off_min, off_max)` — a selective fixed-width range around a base param, e.g.
`col BETWEEN $1 AND $2` with `$2 = $1 + [off_min, off_max]`, both endpoints const-sources so
the range pushes down to an index bound), and `int_array` (`min_len`/`max_len`/`elem_min`/
`elem_max`; a length draw, then one draw per element — a one-dimensional `bigint[]` bound as **one**
parameter, the way a host passes a list to `id = ANY($1)`). A driver that cannot bind an array
parameter (SQLite, and the wrapped Node/Ruby/WASM harnesses) skips a bench with one, as a driver
without the bench host functions skips a `host_functions` bench.
The TypeScript PostgreSQL adapter wraps the list with `sql.array` and the
bigint element OID. For raw arguments the client infers the scalar type of
the first element, and an empty list has no element to infer from.

**Placeholder policy.** SQL uses `$N` with first occurrences in ascending order. jed and
PostgreSQL bind `$N` natively; SQLite harnesses mechanically rewrite `$N` → `?N` at
prepare time (`?N` is SQLite's explicit-numbered positional form, unambiguous across
rusqlite, the Go drivers, and `node:sqlite`).

**Ordering rule.** Any benchmark query returning more than one row must carry a
**total-order `ORDER BY`** — ties broken explicitly (by `id`), because jed's implicit
primary-key tie-break (§8 of CLAUDE.md) is *not* shared by PostgreSQL or SQLite and the
checksum (§6) compares rendered rows in order. For a control specifically
measuring unordered output, opt into the unordered checksum below.

**Type rule.** Stick to the common subset: jed's `smallint`/`integer`/`bigint` aliases
parse in all three engines, so one SQL text serves all of them. Aggregates were chosen so
result types match too (jed `SUM(i32) → i64` = PG `sum(integer) → bigint`).
Cast boolean membership results to text even when the expected result is
NULL. Drivers can dispatch on column type before decoding a nullable value.

## 4. Dataset spec and deterministic generation — `bench/corpus/datasets.toml`

```toml
schema_version    = 1
generator_version = 1     # BUMP whenever generation behavior changes (part of the fingerprint)

[[dataset]]
name = "small"            # → bench/data/small.{jed,sqlite}, PG database jed_bench_small

[[dataset.table]]
name = "orders"
rows = 10000
seed = 101                # one splitmix64 stream per table

  [[dataset.table.column]]
  name = "id"
  type = "i64"          # i64 | i32 | i16 | text | i64[] | i32[] | i16[]
  gen  = "serial"         # serial | int_uniform | text | int_array
  primary_key = true

  [[dataset.table.column]]
  name = "customer_id"
  type = "i32"
  gen  = "int_uniform"
  min  = 1
  max  = 1000

  [[dataset.table.index]]
  name    = "orders_customer_idx"
  columns = ["customer_id"]
  # optional method  = "gin"   # default "" = ordered btree; "gin" → CREATE INDEX ... USING gin
  # optional engines = [...]   # allowlist; default: every engine gets the index
```

A table may also carry a `engines = [...]` allowlist (same shape as an index's): an empty
list means every engine, a non-empty one restricts the table to those engines and
bench-setup skips it elsewhere. The `gin` dataset's `docs` table is `["jed", "postgres"]`
— SQLite has neither an array type nor GIN, so no `gin.sqlite` is produced at all.

**Generation order is the determinism contract:** for each table, seed one splitmix64
stream with `table.seed`; for each row 1..rows, draw each non-`serial` column's value in
declared column order. Any language reproduces the dataset exactly from the spec. (Today
bench-setup is Go-only; the data files it produces are read by all three language
harnesses, so the generators below live in `bench/go` alone.) `bench-setup` loads jed through
multi-row literal `INSERT`s of up to 500 rows, cut early once a statement passes 512 KiB so the
long `text` rows stay under jed's 1 MiB statement limit; the batching does not change the rows.

**DDL is derived** from the spec per engine — never written as literal SQL — with this
fixed type map:

| spec type | jed | PostgreSQL | SQLite |
|---|---|---|---|
| `i64` + `primary_key` | `bigint PRIMARY KEY` | `bigint PRIMARY KEY` | `INTEGER PRIMARY KEY` |
| `i64` / `i32` / `i16` | same name | `bigint` / `integer` / `smallint` | `INTEGER` |
| `text` | `text` | `text` | `TEXT` |
| `i64[]` / `i32[]` / `i16[]` | `bigint[]` / `integer[]` / `smallint[]` | same as jed | — (array table is allowlisted to jed+postgres) |

The SQLite pk maps to `INTEGER PRIMARY KEY` (the rowid alias) deliberately: it is
SQLite's idiomatic fast path, and `BIGINT PRIMARY KEY` would unfairly force a separate
index. Fairness notes like this live here so a surprising number has a written
explanation.

### The shared PRNG — splitmix64

State is one u64 `z`. One step, all arithmetic wrapping to 64 bits:

```
next():
  z += 0x9E3779B97F4A7C15
  x = z
  x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
  x = (x ^ (x >> 27)) * 0x94D049BB133111EB
  return x ^ (x >> 31)
```

Draws:

- bounded int in `[lo, hi]`: `lo + next() % (hi - lo + 1)` (modulo bias accepted — it is
  deterministic and identical everywhere, which is all that matters here);
- text of length `[min_len, max_len]`: one bounded draw for the length, then per
  character `'a' + next() % 26`.
- `int_array` of length `[min_len, max_len]` with elements in `[elem_min, elem_max]`: one
  bounded draw for the length, then that many bounded element draws — the same
  "length-then-contents" shape as `text`. Rendered as the array text literal `'{1,2,3}'`
  (`'{}'` when empty) for the jed/SQL load, and passed as a native `[]int64` to PostgreSQL's
  `CopyFrom`. The `gin` dataset's `docs.tags bigint[]` column is the only user today.
- a dataset `text` column may set `alphabet = k` (1–26, default 26): the same draws with
  `'a' + next() % k` per character. A small alphabet makes the text compressible. The `text`
  dataset's `docs.body` uses `k = 4`, which jed's pinned LZ4 encoder ([lz4.md](../fileformat/lz4.md))
  shrinks to about 69%, so its 1,000–16,000-byte bodies cover all three large-value forms
  ([large-values.md](large-values.md) §13): inline plain under `RECORD_MAX`, inline compressed,
  and an overflow chain of the compressed block. PostgreSQL TOASTs the same bodies and SQLite
  moves them onto overflow pages. The bench `[[bench.param]]` `text` generator has no
  `alphabet`; only `bench-setup` reads it.

Ruby reference (the snippet that generated the pinned vectors below):

```ruby
MASK = 0xFFFFFFFFFFFFFFFF
def splitmix64_stream(seed, n)
  z = seed & MASK
  Array.new(n) do
    z = (z + 0x9E3779B97F4A7C15) & MASK
    x = z
    x = ((x ^ (x >> 30)) * 0xBF58476D1CE4E5B9) & MASK
    x = ((x ^ (x >> 27)) * 0x94D049BB133111EB) & MASK
    x ^ (x >> 31)
  end
end
```

Pinned vectors — asserted by a unit test in every harness (Go
`bench/go/internal/bench/prng_test.go`, Rust `bench/rust/src/lib.rs`, TS
`bench/ts/tests/prng.test.ts`; TS implements the PRNG over `BigInt` masked to 64 bits):

| seed | first five outputs (hex) |
|---|---|
| `1` | `910a2dec89025cc1`, `beeb8da1658eec67`, `f893a2eefb32555e`, `71c18690ee42c90b`, `71bb54d8d101b5b9` |
| `1234567` | `599ed017fb08fc85`, `2c73f08458540fa5`, `883ebce5a3f27c77`, `3fbef740e9177b3f`, `e3b8346708cb5ecd` |

## 5. Fingerprints — setup once, regenerate only when stale

`fingerprint = sha256_hex(bytes of bench/corpus/datasets.toml)`. The file embeds
`generator_version`, so a behavioral change in `bench-setup` that doesn't touch the
dataset shape is still a one-line bump that invalidates everything.

Stored per engine after a successful load:

- jed / SQLite: sidecar files `bench/data/<dataset>.jed.fingerprint` /
  `<dataset>.sqlite.fingerprint` (hex + `\n`);
- PostgreSQL: row `('fingerprint', <hex>)` in table `_bench_meta(key text PRIMARY KEY,
  value text)` inside each `jed_bench_<dataset>` database.

`bench-setup` (run via `mise run bench:setup`) skips any engine/dataset pair whose stored
fingerprint matches; `--force` regenerates unconditionally. **Every harness binary
verifies the fingerprint before running** and aborts with `stale benchmark data: run
'mise run bench:setup'` on mismatch or absence — a benchmark can never silently run against
wrong data.

The fingerprint covers `datasets.toml` but **not** jed's on-disk format version: a format
bump (`spec/fileformat/format.md`) leaves the dataset spec untouched, so the SQLite and PG
databases (stable formats) correctly stay valid, but the `.jed` files — written by the core
at the old version — are now stale and the current core rejects them as `XX001`. So the jed
skip carries one extra gate: `bench-setup` skips a `.jed` file only when its fingerprint
matches **and the file actually opens** with the current core; an unreadable file is
regenerated regardless of the fingerprint. (SQLite/PG keep the plain fingerprint check.)
Folding the format version into the fingerprint would couple the bench module to an
unexported core constant per core; the open-it-and-see gate auto-heals on any format bump,
partial write, or corruption without that coupling.

## 6. Harness contract

Every benchmark binary takes the same positional arguments:

```
bench-<engine> <corpus_dir> <data_dir> <out_path> [name_filter_substring]
bench-setup    <corpus_dir> <data_dir> [--engine jed|sqlite|pg|all] [--force]
```

The Rust jed harness additionally accepts `JED_BENCH_LOCKING=auto|exclusive|none` for paired
coordination attribution. It is benchmark-only and absent by default, so normal runs exercise the
public API's `auto` default.

PG binaries use the standard `PG*` environment (the devcontainer points it at the Unix
socket). Human-readable progress goes to stderr; results go to `out_path` as JSONL,
truncated on a fresh run. Each driver writes a complete line immediately after
validating a case, outside the timed region. One JSON object (single line, keys in this order) per completed
benchmark:

```json
{"schema":2,"bench":"point_lookup_pk","dataset":"large","engine":"jed","lang":"go",
 "variant":"core","iterations":50000,"warmup":50000,"readers":0,"total_ns":312000000,
 "ns_per_op":6240,"min_ns":4100,"p50_ns":5900,"p90_ns":6700,"p99_ns":9100,
 "rows_total":50000,"checksum":"9f86d081884c7d65",
 "fingerprint":"<sha256 hex>","started_at":"2026-06-12T14:03:11Z"}
```

`readers` is the concurrency level (`concurrent_read`'s reader count, `concurrent_write`'s writer
count; `0` for the other kinds). For
`concurrent_read`, `total_ns` is the **wall clock of the timed phase** (so `ns_per_op =
wall / iterations` is the *throughput* latency that falls as readers scale), and `min_ns` /
`p50_ns` / `p90_ns` / `p99_ns` are the merged per-query latency distribution across readers (§8.1).

- `engine` ∈ `jed | postgres | sqlite`; `lang` ∈ `go | rust | ts`; `variant` names the
  driver: `core` (jed), `pgx`, `postgres-crate`, `porsager`, `modernc`, `mattn-cgo`,
  `rusqlite`, `node-sqlite`. The comparison key is `(engine, lang, variant)`.
- Timing: per-iteration elapsed via the language's monotonic clock (Go `time.Now`, Rust
  `Instant`, TS `process.hrtime.bigint`); `ns_per_op = total_ns / iterations` (integer
  division). `min_ns`, `p50_ns`, `p90_ns`, and `p99_ns` come from the sorted samples at
  index `floor((N - 1) * percentile / 100)`; this keeps p50's historical lower-median definition.
  Schema 2 adds p90/p99 so cache-fault and GC tails remain visible; reporters continue to read
  schema-1 runs and render their missing tail fields as an em dash.
- `rows_total`: rows returned across measured iterations (0 for write kinds — their
  verification lives in the checksum).

### The answer checksum

**FNV-1a 64-bit** (offset basis `0xcbf29ce484222325`, prime `0x100000001b3`), folded over
the **measured** iterations only, emitted as 16 lowercase hex chars.
A budgeted read reports the snapshot at `check_iterations` (§3). Fixed
reads include the full measured sequence.

- per result value: hash the canonical rendering's UTF-8 bytes, then one `0x1F` byte;
- after each row: one `0x1E` byte;
- canonical rendering: NULL → `NULL`, integers → decimal string, text → its raw bytes.

Two opt-in query fields specify the comparison when the default would
reject equivalent results. They operate on the actual result stream and
leave the SQL, planner and row counts unchanged.

- `unordered_rows = true` for the two unordered grouped controls. Hash
  each row from the FNV offset including its terminator, then sum the
  row hashes modulo 2^64. Start the sum at zero. This preserves
  multiplicities without sorting or buffering. The rows (1), (2), (1)
  in any order give `eb50964857fd3e2a`.
- `real_text = 4` for the two real product controls. All text fields
  must be finite floating-point results in the trailing columns. The
  count lets untyped wrappers distinguish these from leading integers. Compare at Jed's output width
  because PostgreSQL widens AVG(real) to double (see [float.md](float.md)).
  Parse each text value as binary32 and hash its unsigned 32-bit bit
  pattern in decimal with the usual field separator. Reject malformed or
  nonfinite input. A single row containing `-0.07574654` or
  `-0.07574654042243263` gives `3ceb147d8c844804`. Keep integers and
  NULLs unchanged. This comparison says nothing about text formatting
  or precision beyond binary32.

For write kinds the checksum is the hash of the post-run sanity `count(*)` rendered the
same way (one value, one row) — `insert_rollback` proves the rollbacks held,
`insert_commit_durable` proves every commit landed.

For `concurrent_read` (§8.1) the checksum is **partition-folded** so it is identical
regardless of thread scheduling or reader count's effect on timing: the measured param
stream is split into `readers` contiguous blocks (one per reader); each reader folds its
own block's rows in order into a per-block FNV hash; the runner then folds those per-block
hashes (as their hex text) in **reader-index order** into the one emitted checksum. Two cores
with different threading (Go goroutines, Rust threads, the single-threaded TS core running
the blocks sequentially) therefore produce the **same** checksum for a given `(bench,
readers)`, which is the cross-core answer-agreement gate. (It is partition-dependent — an
`r1` and an `r4` bench over the same rows hash differently — but each is only ever compared
within its own bench name, so that is immaterial.)

A mismatch fails the report. Equal digests are evidence of agreement on the
checked output. They cannot rule out a collision, an error shared by all
engines, differing unchecked rows or writes with the same final count.

Pinned vector, asserted by a unit test in every harness alongside the PRNG vectors:
folding the two rows `(1, NULL, 'abc')` and `(-7)` yields `dd6e60407d30d28b` (generated
by the independent Ruby reference, like the PRNG vectors).

## 7. Engines, variants, dependencies

| Module | Dependency | Why |
|---|---|---|
| `bench/go` | `jed` via `replace ../../impl/go` | system under test |
| | `github.com/jackc/pgx/v5` | native Go PG driver; `$N` native; `CopyFrom` for the 1M-row load |
| | `modernc.org/sqlite` | pure-Go SQLite — the no-cgo comparison point |
| | `github.com/mattn/go-sqlite3` | cgo SQLite — the C-speed baseline; **cgo confined to this module** |
| | `github.com/BurntSushi/toml` | corpus parsing |
| `bench/rust` | `jed = { path = "../../impl/rust" }` | system under test |
| | `postgres` (sync) | PG client; `$N` native |
| | `rusqlite` (`bundled`) | SQLite, self-contained build |
| | `toml` | corpus parsing (same crate family as the core's dev-dep) |
| `bench/ts` | jed via relative import of `impl/ts/src/lib.ts` (`Database`/`Session`; Node file locking uses `impl/ts/native-lock`) | system under test |
| | `postgres` (porsager) | PG client; raw `$N` via `sql.unsafe` |
| | `node:sqlite` | built-in (Node ≥ 22), zero dep |
| | `smol-toml` | corpus parsing (Node has no built-in TOML) |
| `impl/node` + `bench/ts` | `jed` via `impl/rust` | experimental native Node reach artifact under test |
| | exact-pinned `napi` / `napi-derive` / build-only `napi-build` | stable Node-API binding; approved for this experiment |
| `bench/ruby` | jed via the **gem** (`require "jed"` ← `impl/ruby/lib`) | the wrapped core under test |
| | `toml-rb` | corpus parsing — **already a project dev dep** (root Gemfile), no new dep |
| | `bigdecimal` | transitively via the gem |

These are **harness dependencies, not engine dependencies** (CLAUDE.md §14): the bench
modules are separate packages and the cores' manifests are untouched. The Go core's
pure-Go/no-cgo rule binds the *core*; `bench-sqlite-cgo` exists precisely to get the
C-SQLite baseline and its cgo never leaks past `bench/go`. New bench dependencies still
require explicit human confirmation, like any dependency.

### 7.1 The Ruby-gem overhead variant (`jed/ruby/wrap`)

`bench/ruby/bench_jed.rb` runs the **same corpus** through the jed **Ruby gem**
(`engine=jed, lang=ruby, variant=wrap`), reusing the splitmix64 param stream + FNV-1a answer
checksum (ported in `bench/ruby/lib/bench.rb`, pinned to the shared vectors in
`bench/ruby/test/vectors_test.rb`). Its purpose is **not** engine comparison — it is the **gem's
binding overhead**: because `jed/ruby/wrap` and `jed/rust/core` drive the *identical* Rust engine
on the same data, the per-bench `ns_per_op` **delta** is the wrapper tax (FFI round-trip + result
marshalling + value coercion + Ruby object allocation). The answer checksum must match the core's,
which doubles as a correctness gate on the gem. It pulls in **no new dependency** (`toml-rb` is
already in the root Gemfile); it is spawned under `Bundler.with_unbundled_env` so the gem's
`bigdecimal` require resolves. **Caveat:** the gem has no prepared-statement API, so the bench
re-parses the SQL each call (the core's `prepare` parses once) — that per-call parse is *included*
in the measured delta; a gem prepared-statement API would isolate the pure FFI tax. The harness also
prints **allocations/op** to stderr (deterministic, unlike wall-clock) as a complementary metric.
The gem runs the row and batch integer functions and their controls (§8.2).
It skips session, lane and host-value functions that its environment lacks.

### 7.2 The WebAssembly variant (`jed/wasm/wrap`)

`bench/ts/src/bench-wasm.ts` runs the **same corpus** through the Rust core compiled to
**`wasm32-wasip1`** (`impl/wasm`), driven from Node over `WebAssembly` + the `node:wasi` host
(`engine=jed, lang=wasm, variant=wrap`). It reuses the TS harness's param stream + FNV-1a checksum
(`bench/ts/src/lib.ts`), and its answer checksum must match the native cores' — the cross-engine
checksum gate in `scripts/bench_report.rb` doubles as a **conformance check on the wasm build**. It
needs Node's preview1 WASI: `node --experimental-wasi-unstable-preview1` (`mise run bench:run` passes it);
the `.jed` data files open through a WASI preopen of `bench/data`. Because `wasm32-wasip1` has no
file locking (locking.md §7.3), the harness opens and creates every file with an explicit
`locking = none` (the ABI's `locking` argument, `impl/wasm/README.md`). Its own process ownership
of the data files is the external coordination `none` requires. **No new dependency** — the wasm
artifact is loaded by Node's built-in `WebAssembly`/`node:wasi`. Two deltas are interesting:

- `jed/wasm/wrap − jed/ts/core` — the **wasm-vs-native-JS** comparison (the same Rust algorithms in
  a wasm sandbox vs. the hand-written TypeScript core). For cheap queries the per-call marshalling
  round-trip (param encode + result-buffer decode across linear memory) dominates and wasm can be
  *slower*; for scan/sort/aggregate-heavy queries the compiled-Rust execution dominates and wasm
  pulls ahead.
- `jed/wasm/wrap − jed/rust/core` — the **wasm sandbox + marshalling tax** over native Rust.

Unlike the Ruby gem wrap (§7.1), the wasm ABI exposes `jed_prepare`/`jed_stmt_query`, so the bench
mirrors the native cores' "parse once, run many" — the delta isolates execution, not parse overhead.
The artifact is an optimized release build (`opt-level=3`, full LTO, stripped); a size-first build
(`opt-level="z"`) trades speed for a smaller module.

### 7.3 The native Node/Rust variant (`jed/node/rust-wrap`)

`impl/node` is an experimental Node-API package that wraps the safe Rust core. Its TypeScript façade
exposes create/open, execute/query, and prepared statements; a compact little-endian buffer carries
`bigint`/`string`/`null` binds and results. The benchmark measures parameter encoding, the Node-API
crossing, Rust execution, result transfer, JavaScript decoding, and checksum folding. The prototype's
typed-value surface is deliberately only what the benchmark corpus needs, so it is not yet a
production replacement for the native TS API.
For concurrent reads the adapter closes the fingerprint handle before
the threaded Rust hook opens the file and shares one database among readers.

The addon uses exact pins `napi 3.10.5`, `napi-derive 3.5.10`, and build-only `napi-build 2.3.2` in a
separate host-artifact crate; neither core manifest changes. The local stripped Linux x64 artifact is
4.7 MiB (2.1 MiB gzip). A distributable package would still require the platform/prebuild/provenance
matrix in [locking.md §8](locking.md), complete value/error/session/host-function APIs, and worker-thread
guidance for long synchronous calls.

The full 2026-07-16 run is reproducible with `mise run bench:node_compare`; a native Rust control was run
beside it to distinguish core differences from binding overhead. Selected means:

| Lane | Pure TS | Node/Rust wrap | Direction |
|---|---:|---:|---:|
| fully-hot four-column PK lookup | 6.8 µs | 8.4 µs | TS 1.23× faster |
| full scan `count + sum` | 65.0 ms | 16.5 ms | wrap 3.94× faster |
| non-indexed top-100 | 300 ms | 140 ms | wrap 2.14× faster |
| 1,000 inserts then rollback | 13.0 ms | 67.8 ms | TS 5.20× faster |
| one-row durable commit | 3.58 ms | 3.50 ms | within noise |
| hot PK reads, four readers | 18.1 µs/op | 3.3 µs/op | wrap 5.42× faster |
| cold-populating PK reads, four readers | 65.5 µs/op | 8.9 µs/op | wrap 7.38× faster |

That table is the pre-INSERT-transient full-corpus experiment. The final Slice-5 CPU-pinned affected
write rerun uses the optimized cores:

| Affected write lane | Pure TS | Node/Rust wrap | Native Rust |
|---|---:|---:|---:|
| 1,000 inserts then rollback | 15.335 ms | 7.600 ms | 2.693 ms |
| one-row durable commit | 4.018 ms | 3.425 ms | 3.444 ms |
| secondary-index UPDATE | 0.654 ms | 0.462 ms | 0.379 ms |
| point-set DELETE | 3.689 ms | 4.250 ms | 3.966 ms |

The concurrent hook intentionally makes one Node call around the whole threaded phase; its near-zero
delta from the native Rust control is not the cost of ordinary per-query Node calls. Conversely, the
single-process wrapper/native-Rust comparison includes the ordinary boundary: 2.01× geometric-mean
tax overall and 2.77× on the 13 cheap lanes in the full pre-transient run. The final write rerun shows
why the comparison must be refreshed after core work: the wrapper now wins INSERT and UPDATE over
pure TS but remains 2.82× slower than native Rust on rollback INSERT, while pure TS still wins DELETE.
The comparison therefore supports a workload split, not the slogan that either Node engine always
wins or that a native wrapper runs at Rust speed.

**2026-10-18 narrow follow-up.** The encryption/browser investigation rebuilt the existing native
Node binding and compared it with TS and Rust/WASI on five prepared warm-read queries over identical
10,000-row files. Seven 300 ms samples per case preserve the result-conversion boundary; all result
arrays agree. Native Rust wins sorting and the 1,000-row return, TS wins `SELECT 1`, and WASM wins
the point and aggregate probes. The repeated native-versus-WASM aggregate gap remains unprofiled.
See [the full method and results](../../bench/aead/results/2026-10-18-node.md); this small read-only
set does not replace the full-corpus write/concurrency evidence above or select a production package.

## 8. Write benchmarks and the scratch database

Two write kinds:

- **`write_rollback`** — per iteration: open a transaction, run `batch` bound writes
  (`INSERT`, `UPDATE`, `DELETE`, or `ALTER TABLE`, which names its table after `TABLE`: a table
  rewrite, `alter_rewrite_large_rollback`),
  roll back (jed `begin(writable)` … `rollback()`; PG/SQLite `BEGIN` … `ROLLBACK`).
  Measures executor/binding throughput without growing the database. The post-run sanity
  `count(*)` must equal the dataset's committed row count.
- **`write_durable`** — per iteration: one statement as its own durable commit — the full
  fsync path. jed: autocommit under the default `synchronous=on`; PostgreSQL:
  default `synchronous_commit=on`; SQLite: `PRAGMA journal_mode=DELETE; PRAGMA
  synchronous=FULL`. With `relaxed = true` each engine instead runs the mode that may lose the
  newest commits to a power failure but never corrupts: jed opens the scratch file with
  `synchronous = off` (one barrier per batch, [validated-cow.md](validated-cow.md) §4),
  PostgreSQL sets `synchronous_commit = off`, and SQLite runs `journal_mode=WAL` with
  `synchronous=NORMAL` — the latter two through the bench's `setup_sql_override`. With
  `batch = N` (N > 1) an iteration is instead `BEGIN`, N bound statements, `COMMIT`: one durable
  commit of N rows, the batch-size sweep (`insert_commit_durable_b100`, `_b1000`; the 1-row point
  is `insert_commit_durable`). The final `count(*)` must equal the count right after `setup_sql`,
  plus `(warmup + iterations) × max(batch, 1)` when the statement is an `INSERT` (an `UPDATE` lane
  such as `update_commit_durable` changes rows in place).

A `write_rollback` bench may also use `dataset = "scratch"` when its `setup_sql` builds the
written table; its expected post-run `count(*)` is then the count observed right after
`setup_sql`, not a dataset spec row count (the `fk_delete_parent_*` lanes).

`dataset = "scratch"` otherwise serves `write_durable`: jed/SQLite harnesses create a
fresh file in a per-run temp dir under `bench/data/` (removed on exit); for PostgreSQL,
`bench-setup` creates an empty `jed_bench_scratch` database once and the harness runs
`DROP TABLE IF EXISTS` + the bench's `setup_sql` per run. No fingerprint applies to
scratch.

**Durability caveats.** On devcontainer filesystems (overlayfs / virtio volumes) fsync
can be artificially cheap or unevenly costly, and PostgreSQL's fsync happens server-side
on the PG service's own volume while jed/SQLite fsync the local one — durable-commit
numbers are indicative, compare with care. **On macOS the lane is not like-for-like:**
every jed durable flush is `F_FULLFSYNC` (Go `File.Sync`, Rust `sync_data`, libuv), which
drains the drive cache at ~4 ms per call on an M3 Max, while SQLite's documented default
(`PRAGMA fullfsync=OFF`) and PostgreSQL's default `wal_sync_method` issue ordinary flushes
measured at 20–60 μs there. These calls leave the drive's volatile cache, so a power loss can lose
or reorder acknowledged commits. The gap reflects a stronger durability guarantee, not engine
cost ([transactions.md](transactions.md) §9).
There is also a standing client/server
asymmetry: every PG number includes IPC over the Unix socket, which is PG's deployment
model but not jed's or SQLite's.

## 8.1 Concurrent-reader benchmarks (the `concurrent_read` kind)

`concurrent_read` measures the **throughput of concurrent reader Sessions on one shared
`Database`** — the slice-7 convergence (session.md §2.4/§10): `open`/`create` return a
`Database` that mints concurrently-usable reader `Session`s sharing one committed snapshot +
buffer pool, and the §3 read path is lock-free against everything but a commit. The corpus
ships three r1/r4 pairs: `concurrent_read_pk_r{1,4}` is fully resident,
`concurrent_read_pk_cold_r{1,4}` starts measured work with most of the million-row leaf working set
absent, and `concurrent_read_pk_evict_r{1,4}` runs over a pool far smaller than that working set. Within each pair the SQL and parameter stream are identical and only reader count changes,
so r1's `ns_per_op` over r4's is the realized speedup.

Per iteration of the run loop the kind does **not** apply (it is not a per-statement loop).
Instead the runner materializes the deterministic param stream, splits the measured params
into `readers` contiguous blocks, and hands them to the driver's concurrency hook, which:

1. opens **one** `Database`/`SharedCore` over the dataset file and mints one reader `Session`
   per block;
2. runs a **warmup** pass (untimed) so the shared buffer pool is populated before measuring;
3. runs a **measured** pass, each reader driving its block on its own thread (Go goroutines,
   Rust `std::thread` over the `Send + Sync` `SharedCore`; the single-threaded TS core runs
   the blocks sequentially), folding its block checksum and per-query latencies;
4. returns the per-block checksums (reader order), the merged latencies, and the **wall
   clock** of the timed phase.

`total_ns` is that wall clock, so `ns_per_op = wall / iterations` is throughput latency.
The checksum is partition-folded (§6). Readers re-parse the SQL each call — deliberately, not
via the session prepared-statement form — so a constant per-query parse cost is *included*
(uniform across the jed cores, so it does not distort the scaling).

**Dataset choices.** The resident pair uses the **`small`** dataset deliberately: with the whole
working set in the buffer pool after warmup, it isolates the concurrent *read path* (parse + plan +
a resident B-tree seek per reader) and shows near-linear scaling on a multi-core box. The cold pair
uses **`large`** with the same short 2,000-probe warmup as the point-lookup ramp: most of its roughly
6,900 leaves are absent when measurement starts, but all fit inside the default 32,768-leaf pool. It
therefore isolates concurrent page-cache population, including read/checksum/PAX parse, without
eviction. The **eviction** pair runs the same lookups with `cache_bytes = 4194304`: a bench field
that opens the dataset with that jed page-cache budget (`OpenOptions.CacheBytes` / `cache_bytes` /
`cacheBytes`). 4 MiB is about a fourteenth of the roughly 55 MiB leaf working set, so the pool stays
full, nearly every probe misses, and each miss evicts. The OS page cache still holds the file, so a
miss costs a read syscall, checksum and PAX parse rather than a disk seek. A jed driver without the
hook (the wrapped hosts) skips a `cache_bytes` bench; the other engines ignore the field, so these
lanes are jed-only.

**Scope.** Every `concurrent_read` bench runs on jed, which keeps the three-way **cross-core**
answer-agreement gate (Go == Rust == TS under three threading models — a differential test of the
concurrent read path). The drivers that cannot model it opt out and the runner **skips** them: a
driver implements an optional capability (Go `ConcurrentEngine`, Rust `Engine::concurrent_read`
defaulting to `None`, TS optional `Engine.concurrentRead`); the Ruby gem wrap (autocommit, no
`Session` handle, GIL-bound) and the wasm wrap have no such capability, so they print a skip
line and emit no result.

**Cross-engine.** The resident pair also lists `postgres` and `sqlite`, which the **Go** harnesses
serve (`bench-pg`, `bench-sqlite`, `bench-sqlite-cgo`). Their reader pool opens one connection per
reader: a PostgreSQL backend each, or a SQLite connection onto the one file. Each reader holds a
read-only transaction (`REPEATABLE READ READ ONLY` in PostgreSQL, a deferred `BEGIN` in SQLite), so
it reads one snapshot as a jed reader does. Two asymmetries remain. Those readers prepare each SQL
text once per connection (pgx's statement cache, a per-connection `sql.Stmt`), while a jed reader
re-parses every call. And every PostgreSQL query crosses the Unix socket (§8). The Rust and TS
PostgreSQL and SQLite harnesses have no reader pool and skip the pair; a single-threaded event loop
would add nothing to the Go measurement.

### 8.1.1 Concurrent-writer benchmarks (the `concurrent_write` kind)

`concurrent_write` measures **commit throughput when several sessions of one `Database` commit at
once**: the web-server shape, where each request commits on its own
([validated-cow.md](validated-cow.md) §4.2). The dataset is `scratch` and the statement an
`INSERT`. The runner materializes the param stream, splits the warmup and the measured params into
`writers` contiguous blocks, and the driver's hook runs each block on its own session and thread
(Rust) or goroutine (Go), one autocommit statement per commit. The warmup pass is untimed.

`total_ns` is the wall clock of the measured pass, so `ns_per_op = wall / iterations` is throughput
latency, and the percentiles are per-commit latencies as each writer saw them: under
`commit_durability = local` a commit's latency includes its wait for the barrier. The result
line's `readers` field carries the writer count. The checksum is the post-run row count, which
must equal the count before the run plus `warmup + iterations`.

`relaxed = true` opens the scratch database with `synchronous = off`, as for `write_durable` (§8),
and `commit_durability = "local"` gives every writer session that setting. The corpus ships six
lanes, `insert_commit_group_*`:

| Lane | Database | Writers wait for | What it shows |
|---|---|---|---|
| `sync_w1`, `sync_w8` | `synchronous = on` | their own barrier, inside the writer gate | one barrier per commit however many writers |
| `local_w1` | `synchronous = off` | the floor (`local`) | the cost of the wait with nobody to share it |
| `local_w8`, `local_w32` | `synchronous = off` | the floor (`local`) | commits per barrier growing with the load |
| `visible_w8` | `synchronous = off` | nothing | the ceiling: the same commits with no durable wait |

Read `local_w8` against `sync_w8` for what group commit buys at equal durability.

**First measurement (2026-12-30), provisional.** Commits per second, the median of seven runs of
each lane, on a 12-core Linux host with an NVMe disk on ext4. Another session was running
CPU-bound work on the host throughout, and benchmarks are not to overlap other work (CLAUDE.md
§10), so read the ratios and not the absolute figures. The disk's barrier was bimodal: about 2.5–3 ms in most runs
and about 0.3 ms in a few.

| Lane | Rust | Go |
|---|---|---|
| `sync_w1` | 369 | 366 |
| `sync_w8` | 350 | 339 |
| `local_w1` | 412 | 321 |
| `local_w8` | 2,120 | 1,662 |
| `local_w32` | 3,004 | 1,967 |
| `visible_w8` | 6,328 | 2,656 |

At equal durability, eight writers commit about six times faster in Rust and five times faster in
Go under `local` than under `synchronous = on`, and one writer pays nothing for it. The median
per-commit latency at eight writers is about that of one barrier (3.2 ms in Rust, 4.3 ms in Go),
and the 99th percentile fell from 173 ms to 9 ms in Rust and from 102 ms to 11 ms in Go, because
writers no longer queue behind one another's barriers. In the runs where the barrier took 0.3 ms
the gain at eight writers was 1.8 times in Rust and 1.3 times in Go: a commit's own cost (about
0.1 ms in Rust and 0.2–0.3 ms in Go, the `visible_w8` ceiling) then dominates. The 2 ms waiter
delay (validated-cow.md §4.2) was not swept. To redo on a quiet host.

**Scope.** jed's Go and Rust drivers only (Go `ConcurrentWriteEngine`, Rust
`Engine::concurrent_write`). The TypeScript core has one engine thread, so its sessions never
queue on the writer gate and its driver skips the kind, as the wrapped hosts do. The PostgreSQL
and SQLite harnesses have no writer pool yet, so there is no cross-engine lane. No cross-core
answer gate applies beyond the row count.

## 8.2 Host-function benchmarks (`host_functions = true`)

The `host_function_*` triples measure the cost of calling a host-registered scalar function and
what the batched kernel ABI ([extensibility.md](extensibility.md) §4.2.1) saves. A
driver that supports the bench host functions registers all of these at open, on every handle,
with the default unit cost. Only the session reader is stable. The others are immutable.

| name | signature | kernel |
|---|---|---|
| `bench_mix_row` | `(i32) → i64` | single-row: `x * 2654435761 % 1000003` |
| `bench_mix_session` | `(i32) → i64` | same calculation, reading the multiplier from a lazy session key on every row |
| `bench_mix_batch` | `(i32) → i64` | batch: the same arithmetic over the column |
| `bench_mix_lane` | `(i32) → i64` | lane (extensibility.md §4.2.1 *Lane kernels*): the same arithmetic over an `int32` lane into an `int64` one |
| `bench_value_row` | `(i32) → bench_value` | single-row: the same arithmetic, as a `bench_value` |
| `bench_value_batch` | `(i32) → bench_value` | batch: the same, over the column |

`bench_value` is a bench host type (component identity `jed.bench/bench_value`, version 0,
registered before the functions): its body is the signed 64-bit integer as 8 bytes big-endian, its
output that integer in decimal, its input the decimal text back. The `bench_value_*` kernels build
each result from the type (`HostType.Value` and its Rust/TS counterparts, host-types.md §3
"Building a value"), and a driver's answer checksum hashes a host value as its output text.

The arithmetic is cheap on purpose, so the timings expose per-call overhead rather than kernel
work, and identical in both forms, so the row and batch answers agree. Two triples share that
design and differ in the evaluation site:

- `host_function_{none,row,batch}` — `WHERE customer_id BETWEEN $1 AND $2 ORDER BY id` (100
  customers, ≈1,000 rows of the resident 10k-row `small` table). The index-selected rows are
  buffered and sorted, so this is the **in-hand** site: the batch kernel is prefetched from the
  buffer in chunks of up to 1,024 rows.
- `host_function_session` uses the query shape, seed and checksum of `host_function_row`.
  The first warmup initializes the multiplier. Each measured call reads it from the session.
- `host_function_stream_{none,row,batch}` — `WHERE id BETWEEN $1 AND $2 ORDER BY id` (a 1,000-wide
  primary-key window). It streams, so this is the **pulled** site: the batch kernel is prefetched
  from a 64-row read-ahead window (extensibility.md §4.2.1 "In-hand and pulled sites").
- `host_function_value_{row,batch}` — the in-hand site of the first triple (same query shape,
  seed and parameters, `host_function_none` its baseline) projecting `bench_value_row` /
  `bench_value_batch`, so building a host value and binding it to the declared result type are
  on the measured path ([extensibility.md](extensibility.md) §4.2.1 "The call path's floor").
  `(value_row − row) / rows` is what a host-typed result costs over an `i64` one.

- `host_function_lane` and `host_function_stream_lane` — the in-hand and pulled shapes of the
  first two triples projecting `bench_mix_lane`, so `(lane − batch) / rows` is what typed lanes
  save (or cost) over boxed columns at each site.

Within a triple only the projected expression differs, so `(row − none) / rows` is the per-call
cost of a single-row kernel and `(batch − none) / rows` the cost of the batch kernel as prefetched.
A single-row kernel is never prefetched (§4.2.1 rule 1), so `row` is always the batch-of-one
baseline.

In the native cores a host call is an in-process closure call, so batching is roughly neutral there.
At landing (when single-row kernels were still prefetched through the registry's adapter), Rust's
batch saved ~15 ns of a ~70 ns per-row call, TS was within noise, and Go's batch was ~20–50 ns per row
*slower* than its single-row kernel, both ~80 ns over `none`: the replay evaluated the arguments a
second time into a fresh per-row slice, and the prefetch stored and copied a 56-byte outcome per row.
After the replay began skipping argument evaluation for prefetched rows (extensibility.md §4.2.1,
condition 2) and Go began storing results compactly in reused buffers, Go's `row`/`batch` sat ~5–15 ns
over `none` (p50 per row, median of 5: none 915, row 921, batch 929), Rust's were ~6–8 ns faster
than before (row 542, batch 528), and TS was unchanged within noise.

p50 per row when the pulled site landed (before = the commit it rebased onto, where every site but
the buffer called batch-of-one and single-row kernels were still prefetched at the buffer; mean of
two interleaved runs — TS's first run was noisy on the two `stream_none`/`stream_row` lines, its
second run flat):

| ns/row | Rust before → after | Go before → after | TS before → after |
|---|---|---|---|
| `none` | 502 → 510 | 739 → 722 | 1844 → 1778 |
| `row` | 563 → 526 | 762 → 755 | 1985 → 1933 |
| `batch` | 551 → 532 | 766 → 753 | 1971 → 1985 |
| `stream_none` | 229 → 234 | 255 → 262 | 1298 → 1365 |
| `stream_row` | 250 → 255 | 288 → 290 | 1406 → 1465 |
| `stream_batch` | 274 → 300 | 331 → 292 | 1478 → 1406 |

Batching the pulled site saves ~40 ns/row in Go and ~70 ns/row in TS, and costs Rust ~25 ns/row: the
window must keep up to 64 freshly cloned rows alive, which defeats the allocator's per-row reuse (a
window of ≤ 8 rows measured no overhead, and 32–1,024 rows all about the same). Not prefetching
single-row kernels made the buffered `row` bench ~7% faster in Rust and ~3% in TS.

The Rust storage scan then began decoding each window refill into the spent window's row buffers
(`StoreScan::next_row_into`; the sort/spool windows still take owned rows), so a steady-state refill
allocates no rows. Rust p50 per row, median of three runs before → after: `stream_none` 228 → 224,
`stream_row` 248 → 244, `stream_batch` 291 → 247 — the window's retention cost is gone, and batching
the pulled site now costs Rust nothing measurable against the single-row kernel.

The triples exist for the wrapped bindings, where each call crosses a language boundary and batching
amortizes it. A wrapped driver joins them when its binding exposes host functions; the Ruby gem does
(below). The Node/Rust and wasm drivers do not yet and skip them, like the PostgreSQL and SQLite
drivers (`engines = ["jed"]`).

**The Ruby gem — the first measured boundary (2026-10-10).** The gem (`jed/ruby/wrap`,
[ruby.md](ruby.md) §5b) registers both functions as Ruby blocks behind Fiddle closures:
`bench_mix_row` crosses into Ruby once per row, `bench_mix_batch` once per prefetched chunk.
Medians of five runs on one Linux x86-64 machine, ≈996 rows per iteration, answer checksums
identical to `jed/rust/core`:

| | `none` | `row` | `batch` | row − none | batch − none | batching saves |
|---|---:|---:|---:|---:|---:|---:|
| `jed/rust/core` | 0.495 ms | 0.542 ms | 0.527 ms | 47 ns/row | 32 ns/row | 15 ns/row |
| `jed/ruby/wrap` | 2.811 ms | 3.573 ms | 3.064 ms | 765 ns/row | 254 ns/row | 511 ns/row |

- **Per-call boundary cost: ≈ 0.7 µs.** A single-row host call costs the gem 765 ns per row against
  the core's 47 ns, so each Rust → Ruby → Rust crossing adds about 720 ns. Measured in isolation, the
  parts are ≈ 340 ns of Ruby-side marshalling (reading the argument buffer, `unpack`/`pack`, writing
  the result), ≈ 300 ns of libffi trampoline and Ruby method dispatch, and ≈ 130 ns to re-acquire the
  GVL, which `jed_execute` releases so other Ruby threads keep running.
- **Batching removes about two-thirds of it.** One crossing per chunk of up to 1,024 rows turns
  765 ns/row into 254 ns/row. The remainder is per *value*, not per call: converting each argument and result
  between jed values and Ruby objects, running the Ruby block (≈ 30 ns), and the engine's own
  prefetch work (the 32 ns the core also pays).
- **What it means for the native-vs-wrap call** ([cores.md](cores.md) §2.1): with a hot per-row host
  function, a wrapped binding pays roughly 16× the core's per-row host-call cost (8× when batched).
  The whole `none` baseline is also ≈ 5.7× the core's, because the gem converts every result cell
  into a Ruby object (§7.1). Batching makes per-row host functions affordable in a wrap, but they are
  not free. The Fiddle-based gem is a near-worst case for the boundary: a compiled binding (`rb-sys`,
  JNI, P/Invoke, UniFFI) avoids libffi's generic trampoline, though a managed runtime still pays its
  own thread-attach / safepoint and marshalling costs.

## 8.3 Cold-open benchmarks (the `cold_open` kind)

`cold_open` measures the **time to a first answer** from a closed database file. The runner opens
one handle to check the dataset fingerprint and closes it. Each warmup and measured iteration then
calls the driver's own open, prepares the bench SQL, runs it once with the next parameter draw,
stops the clock, and closes the handle. A sample therefore covers open + prepare + first query;
close is untimed, and no two handles on the file are ever open at once (the jed public APIs reject a
second in-process open of a coordinated path). The checksum folds each measured answer as `query`
does. A `cold_open` bench names a generated dataset and carries no `setup_sql`.

"Cold" means a fresh handle, not a cold OS page cache: harnesses cannot drop the kernel's cache
without privileges, so the file stays cached and the lane measures each engine's own open work.
jed reads the meta page, validates the selected commit's dirty pages, then reads the catalog,
persisted free list, and each tree's interior spine (CLAUDE.md §9). On Go and Rust it also acquires
the multi-process lock bundle under `locking = auto` ([locking.md](locking.md)). SQLite opens the
file and reads its schema on the first statement; the harness's two durability PRAGMAs run inside its
open. Driver differences carried into the number: the TS core driver opens through the low-level
file open, which takes no lock bundle; the wasm wrap instantiates a fresh WebAssembly instance per
open and opens with `locking = none` (§7.2); the Node/Rust and Ruby wraps open through the Rust public
API. The corpus pairs `cold_open_pk_small` (10k rows) with `cold_open_pk` (1M rows plus three
secondary indexes).

**The datasets' last commit is a bulk index build.** Open-time validation is proportional to the
selected commit's dirty set ([validated-cow.md](validated-cow.md) §4), and `bench-setup` ends each
jed file with a `CREATE INDEX`. Every open of `large.jed` therefore re-validates the pages of its
last index. The lanes measure that file as generated: an open after a bulk load, not a steady-state
open after a small write. On a copy of `large.jed` whose last commit was a one-table `CREATE`, the TS
core's open + first lookup fell from 9.1 ms to 1.3 ms (p50 of 30). SQLite has no such term.

**Scope — jed and SQLite.** PostgreSQL is excluded (`engines = ["jed", "sqlite"]`): its databases
stay open inside the server, and a new connection would measure backend startup, not opening a file.

First run (2026-10-12, on a machine shared with concurrent builds, so indicative only): jed 0.4–0.9 ms
on the small file and 3.6–7.8 ms on the large one across the native cores and wraps; SQLite
30–130 µs on both.

## 9. Running and reporting

```
mise run bench:setup    # build + run bench-setup (fingerprint-gated; --force to override)
mise run bench:run      # build all binaries, run them sequentially, results to
                        #   bench/results/<UTC-stamp>/, then report + HTML
mise run bench:run point_lookup # substring filter
mise run bench:run --resume bench/results/<UTC-stamp>
mise run bench:run contradiction --time-ms 250
mise run bench:run point_lookup --fixed
mise run bench:report   # re-aggregate the newest (or a given) results dir
mise run bench:html     # static HTML report for the newest (or a given) run dir,
                        #   diffed against the previous run by default
mise run bench:markdown # the same report as Markdown, to stdout + <dir>/report.md
mise run bench:diff a b # machine-readable JSONL diff of two runs (default: newest
                        #   vs previous)
```

**Checkpoints.** `bench:run` and `bench:workloads` print
the run directory at startup. Resume it with the same task and `--resume DIR`.
Each driver owns one JSONL file. Reuse only validated completed cases, including
a prefix left by a failed driver. A newline commits a row. Discard an unfinished
tail and reject malformed complete records, duplicates, mismatched drivers,
inputs, schedules and source revisions. Restart an interrupted case from its
seed, including setup and warmup. A completed driver can have intentional
capability skips. A successful process and its output digest record completion.
A partial run stays out of automatic baseline selection. Application plan
captures are published atomically and reused on resume. Keep checkpoints,
measurements and downloaded data under ignored paths.

Three reporters share one loader/verifier (`scripts/bench_results.rb`); each **exits 1**
if any two results in a run disagree on `checksum` (wrong answer somewhere — treat it
like a failing conformance test) or on `fingerprint` (mixed-vintage data):

- `scripts/bench_report.rb` — the terminal matrix: groups results by `(bench, dataset)`
  and prints fixed-width `ns_per_op` (humanized ns/µs/ms) with one column per
  `engine/lang/variant`; `-v` adds min/p50.
- `scripts/bench_html.rb [run] [baseline] [--no-baseline]` — writes a self-contained
  `<run_dir>/report.html` (stdlib ERB, inline CSS, zero JS): per-benchmark bar charts
  sorted fastest-first, multipliers vs the fastest, min/p50 tooltips, and — against the
  baseline run (default: the one before it) — per-pair Δ% colored with a 5% noise floor.
  On verification failure the page is still written, failures in a red banner. A
  baseline with a *different* fingerprint is a warning in the page (the runs measured
  different data), not a failure.
- `scripts/bench_markdown.rb [run] [baseline] [--no-baseline]` — the same report (the
  two renderers share `BenchResults.report_model`, so they cannot drift) as Markdown:
  printed to stdout for reading at the terminal and written to `<run_dir>/report.md`
  for the VS Code markdown preview. GFM tables with block-character bars; cells are
  space-padded so the raw text aligns at the terminal. Same defaults, failure handling,
  and fingerprint warning as the HTML report.
- `scripts/bench_diff.rb [run] [baseline] [--json] [--fail-over=PCT]` — the machine
  surface (built for tooling and AI agents; this is the one-command form of the
  CLAUDE.md §10 before/after obligation). Emits JSONL: one object per joined
  `(bench, dataset, engine, lang, variant)` with `before_ns_per_op`/`after_ns_per_op`/
  `delta_pct`/`checksum_match`, with `before_only`/`after_only` flags making
  partial/filtered runs explicit, plus a trailing `{"summary":…}` line (fingerprints,
  improved/regressed/noise counts at the same 5% floor). `--json` emits one pretty
  document instead; `--fail-over=PCT` exits 2 if any matched pair regressed by more
  than PCT% — an operator-side regression gate, never part of `mise run ci`.

`mise run ci` does **not** run benchmarks, and never will (§1).

## 10. Methodology caveats

Single-threaded, one binary at a time, no process pinning in v1 — run on an otherwise
idle machine; `taskset`/`nice` are at the operator's discretion. The one exception is the
`concurrent_read` kind (§8.1), which spawns `readers` threads *within* one binary by design;
its numbers are most meaningful on an otherwise-idle multi-core box (the speedup tops out at
the available cores). Wall-clock numbers are
relative to a machine and a moment: compare *within* a run (and trends across runs on
the same box), not absolute values across machines. Warmup iterations exist to populate
caches (jed's buffer pool, PG's shared buffers, SQLite's page cache) and JIT-warm the TS
core; they consume the same param stream so the measured window is identically
distributed across engines.

## 11. Backfill and the growth obligation

v1 began with six benchmarks (point lookup, secondary-index lookup, full-scan aggregate,
ORDER BY + LIMIT, insert+rollback throughput, durable single-row commits) over two
datasets (10k / 1M rows). Known gaps (TODO.md, *Benchmark backfill*):

- ✅ a join benchmark — the scratch-built join lanes (`hash_join_equijoin`, `join_inl_topn`, the
  `join_nway_*` family) and `index_nested_loop_join` over `large`;
- ✅ **GROUP BY aggregate** — `group_by_agg` (an expression key folding the 1M `large` rows into
  100 groups, all returned) and `group_by_agg_high_card` (~100k `customer_id` groups, a `HAVING`
  keeping the busiest ~0.3% so the grouping rather than the result transfer dominates), on every
  engine. Both take the columnar aggregate lane (memory.md §5.4). `group_by_agg_multi_key` (two
  expression keys, 100 groups) and `group_by_agg_multi_key_high_card` (`(customer_id, amount /
  50000)`, ~200k groups, a `HAVING` keeping 1,088) fold the same rows with the same aggregates
  through the general bounded-spill grouped path instead (memory.md §6.6), which the columnar
  lane's single-integer-key shape does not cover. Timings are p50 on the file-backed `large` dataset,
  2026-12-01: before → after folding the resident group state map in place (memory.md §6.6.2).

  | Benchmark | Go | Rust | TS | PostgreSQL | SQLite (modernc) |
  |---|---|---|---|---|---|
  | `group_by_agg` | 61 → 60 ms | 73 → 72 ms | 275 → 279 ms | | |
  | `group_by_agg_high_card` | 263 → 248 ms | 177 → 174 ms | 612 → 609 ms | | |
  | `group_by_agg_multi_key` | 523 → 264 ms | 542 → 296 ms | 1,924 → 1,224 ms | 33 ms | 913 ms |
  | `group_by_agg_multi_key_high_card` | 1,276 → 656 ms | 1,226 → 746 ms | 7,248 → 2,479 ms | 197 ms | 1,575 ms |

  Every engine returned the same checksum before and after. In Go and Rust the general path went
  from about 500 ns to about 270 ns per input row. It is still several times slower than the
  columnar lane on the same rows: most of what is left is the stage spools, which copy each
  scanned row and then copy it again with its group keys appended;
- ✅ UPDATE / DELETE throughput — `secondary_update`, `costed_update`, `secondary_pointset_delete`,
  the `fk_*delete*` lanes, and the DELETE-heavy tree lanes `delete_rollback_serial` (leaf drains
  and merges), `delete_rollback_random`, `delete_range_rollback` (10,000 rows in one statement), and
  `delete_insert_churn` (PK re-keys);
- ✅ **miss-heavy point lookups** — `point_lookup_pk_miss`: a scratch table holding every tenth key
  of 1..1,000,000, so ~90% of the uniform probes miss and each miss descends to a different leaf
  (probing past the end of the dense `large` keys would land on the one rightmost leaf every time);
- ✅ **variable-width full scans** — the `varscan_*` lanes (text `=`/`IS NULL`, bytea `=`, `text[]`
  `@>` and `count`, text `max`, and a fixed-width filter projecting a text column) over a 100k-row
  scratch table with no secondary index (packed-leaf.md §11 Track A4);
- ✅ **text-heavy / large-value rows** — `text_scan` (`sum(length(body))` reads every body) and
  `text_point_read` (one whole body per probe) over the `text` dataset (§4), whose bodies land
  inline plain, inline LZ4-compressed, and in compressed overflow chains, on every engine;
  `update_untouched_large_rollback` / `_durable` UPDATE an integer column of rows whose bodies are
  stored out of line or compressed, so the rewrite keeps each body's chain (large-values.md §15) —
  jed and PostgreSQL (SQLite has no `md5`/`repeat` for the setup);
- ✅ **`Database` concurrent-reader throughput** — landed as the `concurrent_read` kind
  (§8.1): `concurrent_read_pk_r{1,4}` over the resident `small` dataset plus
  `concurrent_read_pk_cold_r{1,4}` over cold population of the cache-fitting `large` dataset,
  plus the larger-than-pool pair `concurrent_read_pk_evict_r{1,4}` (a 4 MiB `cache_bytes`) and a
  cross-*engine* run of the resident pair on PostgreSQL and SQLite through the Go harnesses (§8.1;
  numbers in *Concurrency and batch-size backfill* below);
- ✅ **cold-open time** — `cold_open_pk_small` / `cold_open_pk`, the `cold_open` kind (§8.3),
  jed and SQLite;
- ✅ **exact-decimal scans and aggregates** — the `decimal_*` lanes over a 200k-row scratch ledger
  with two `numeric(12,2)` columns: whole-table `SUM` / `AVG`, `SUM(bigint)` (a numeric result), a
  filter on a decimal, decimal arithmetic per row, `GROUP BY` into 50 and 5000 groups, the same
  grouping returned in order, and a top-N by a decimal, plus `decimal_wide_*` lanes over
  `numeric(24,4)` columns (the 16-byte slot of format v61) — jed and PostgreSQL (SQLite has no exact
  decimal; a decimal result is cast to text for the checksum);
- ✅ **durable-commit batch-size sweep** — `insert_commit_durable` (1 row per commit),
  `insert_commit_durable_b100` and `insert_commit_durable_b1000` (§8; numbers in *Concurrency and
  batch-size backfill* below).

**Standing obligation** (CLAUDE.md §10): a perf-relevant feature lands with a benchmark
the same way an optimization lands with a NoREC relation; a perf-sensitive change runs
the affected benchmarks before and after, and both numbers go in the change description.
P6a adds `index_range_nonselective`: a one-sided predicate over the 1M-row secondary index whose
table-fetch storm the deterministic estimator rejects in favor of a full scan. Together with
`point_lookup_pk`, `secondary_lookup`, and `index_range`, it pins the point/range and
selective/nonselective access-path performance matrix without making wall-clock timing part of
conformance.
Until the `index_fetch` cost unit ([cost.md](cost.md) §3) the estimator did not in fact reject it:
with no statistics a one-sided range is estimated at a third of the table, and at that guess the
index path was cheaper in metered units, so the lane measured roughly a million point fetches.
Alternating base/after runs (base `6b2ffb613`, two rounds each, jed harnesses only, p50) over the
access-path lanes:

| lane | Rust base → after | Go base → after | TS base → after |
|---|---|---|---|
| `index_range_nonselective` | 995–999 → 48–51 ms | 1050–1078 → 32 ms | 2773–2985 → 169–170 ms |

`full_scan_agg`, `index_range`, `secondary_lookup`, `point_lookup_pk`, `interval_set_pk`,
`order_only_index_limit`, `gin_contains`, `gist_range_select`, `index_vartail_prefix`,
`partial_index_implied_range`, and `partial_index_live_topn` stayed within run-to-run noise (same
plans), and every core and both variants returned the same checksums.
P6b adds `order_only_index_limit` and `gist_range_select`, and treats `gin_contains` plus
`interval_set_pk` as affected selector lanes. Together they cover order-only B-tree, GiST, GIN, and
interval-set choices across every native core; timings remain observational and checksum equality is
the benchmark gate.

The secondary-index follow-ons add three scratch lanes. `index_vartail_prefix` bounds an index on
`(a, s text)` by `a = $1`, which needs the variable-width slot skip (indexes.md §5.1).
`partial_index_implied_range` queries a partial index `WHERE amt > 0` with a literal range that
implies the predicate (§9.1). `partial_index_live_topn` walks a soft-delete partial index for
`ORDER BY k LIMIT 10` with no key condition (§9.2). Alternating base/after runs (base `e1085846`,
two rounds each, jed harnesses only, p50; the machine was shared with another benchmark run):

| lane | Rust base → after | Go base → after | TS base → after |
|---|---|---|---|
| `index_vartail_prefix` | 20.6–20.9 → 0.061–0.065 ms | 27.9 → 0.061–0.110 ms | 55.7–57.0 → 0.24–0.34 ms |
| `partial_index_implied_range` | 8.1–8.9 → 0.076–0.077 ms | 9.5–10.3 → 0.086–0.087 ms | 24.2–24.7 → 0.32 ms |
| `partial_index_live_topn` | 6.7 → 0.005 ms | 8.6–9.0 → 0.004–0.021 ms | 25.5–28.3 → 0.027 ms |

Every core and both variants returned the same checksums.

The `decimal_*` lanes landed with the decimal and columnar-lane work of packed-leaf.md §11 Track A5
(the lane choices are contract in every core — memory.md §5.4, cost.md §6.1 — and each core did its
own read-path and decimal-arithmetic work). Base `fcc7369a` against the branch, each core's own jed
harness, p50 in ms over 200k rows, the scratch database file-backed; PostgreSQL 18 on the same
machine:

| lane | Rust base → now | Go base → now | TS base → now | PostgreSQL |
|---|---|---|---|---|
| `decimal_sum_scan` | 166–187 → 9.5–10 | 268 → 7.0–7.2 | 446 → 31 | 12.6 |
| `decimal_sum_bigint` | 129 → 5.6 | 147 → 6.2–6.5 | 249 → 23–25 | 4.4 |
| `decimal_avg_scan` | 167 → 8.8 | 236 → 6.5 | 347 → 30 | 12.4 |
| `decimal_filter_scan` | 31 → 17.5 | 69 → 18 | 186 → 67 | 16.7 |
| `decimal_arith_scan` | 211–253 → 39–41 | 345 → 46–49 | 649 → 132 | 17.6 |
| `decimal_group_by` | 240 → 21.7 | 344 → 22–31 | 637 → 73 | 13.3 |
| `decimal_group_by_high_card` | 193 → 19.2 | 304 → 24 | 651 → 73–75 | 17.3 |
| `decimal_group_by_ordered` | 187 → 15 | 283 → 11 | 512 → 50 | 12.2 |
| `decimal_order_by_limit` | 119–130 → 9.9 | 303 → 19–25 | 302 → 46 | 22.8 |

PostgreSQL ran most of these lanes on two processes; on one it takes 12.1, 4.0, 28.0, 20.3, 18.1 and
41.5 ms for `decimal_sum_scan`, `decimal_sum_bigint`, `decimal_arith_scan`, `decimal_group_by`,
`decimal_group_by_ordered` and `decimal_order_by_limit`. The base numbers are single runs taken at
different points of the work; the "now" numbers are two runs each, taken together. Rust, Go, TS and
PostgreSQL returned the same checksum on every lane, as did the wrapped Node/Rust, Ruby and WASM
harnesses.

The lanes run under a cost ceiling and a query-memory budget (cost.md §6.1, memory.md §5.4): with
both set, the Rust core's times for these lanes are unchanged, where each used to take 80–125 ms.

**Format v51** then made the ledger's two `numeric(12,2)` columns fixed-width 8-byte slots
([decimal.md](decimal.md) §6a). The scratch file went from 13.1 MB to 11.0 MB in every core (the
three files are byte-identical). Alternating base (`ccc07584`) and v51 builds — base, v51, base,
v51 — of each core's own jed harness, p50 in ms; a range is the two runs where they differed by
more than about 5%. The machine was shared, and Go's grouped and top-N lanes were noisy on both
sides:

| lane | Rust base → v51 | Go base → v51 | TS base → v51 | PostgreSQL |
|---|---|---|---|---|
| `decimal_sum_scan` | 9.6 → 7.5 | 6.9 → 5.3 | 30.0 → 19.8 | 12.4 |
| `decimal_sum_bigint` | 5.7 → 5.6 | 5.9 → 6.2 | 21.3–29.1 → 20.9 | 4.0 |
| `decimal_avg_scan` | 8.7 → 6.5 | 6.3–7.2 → 4.7–7.0 | 30.1–31.2 → 17.9–18.5 | 12.3 |
| `decimal_filter_scan` | 17.1–18.0 → 15.3 | 16.2–21.5 → 16.6–17.7 | 66.0–68.8 → 52.8 | 17.3 |
| `decimal_arith_scan` | 38.2 → 34.7 | 43.2–50.6 → 41.3–43.0 | 130.0–131.7 → 104.0–106.1 | 17.6 |
| `decimal_group_by` | 21.3 → 17.2 | 20.3–30.8 → 18.0–26.0 | 70.9–71.9 → 48.9 | 13.4 |
| `decimal_group_by_high_card` | 18.9 → 15.5 | 16.9–23.6 → 18.5–21.2 | 67.0–67.7 → 59.9–63.9 | 17.4 |
| `decimal_group_by_ordered` | 14.6–15.3 → 11.6 | 10.7 → 9.6 | 49.1–50.1 → 37.4–39.7 | 12.2 |
| `decimal_order_by_limit` | 9.7 → 7.2 | 16.6–21.5 → 15.3–17.9 | 44.5–45.2 → 33.6 | 22.8 |

`decimal_sum_bigint` reads no decimal column and is the control. Every run of every core, base and
v51, and PostgreSQL returned the same checksum on every lane. The wrapped Node/Rust, Ruby and WASM
harnesses were not re-run for this change.

**Format v61** added the `decimal_wide_*` lanes — the same ledger with its money columns declared
`numeric(24,4)` (amounts up to about 1.2e12), which v61 stores in a 16-byte fixed-width slot and v60
stored variable-width ([decimal.md](decimal.md) §6a). Alternating base (`f6e98c05`) and v61 builds —
base, v61, base, v61 — of each core's own jed harness, p50 in ms; Rust and Go pinned to one CPU
(`taskset`), TS not; a range is two runs more than about 5% apart:

| lane | Rust base → v61 | Go base → v61 | TS base → v61 |
|---|---|---|---|
| `decimal_wide_sum_scan` | 9.1 → 8.4 | 11.3 → 11.4 | 38.2 → 39.2 |
| `decimal_wide_avg_scan` | 9.0 → 7.6 | 10.8 → 10.8 | 36.2 → 37.6 |
| `decimal_wide_filter_scan` | 18.6 → 18.8 | 18.4 → 16.3 | 77.2 → 74.2 |
| `decimal_wide_arith_scan` | 23.2 → 22.5 | 30.7 → 25.0 | 81.6–89.3 → 77.9–82.4 |
| `decimal_wide_order_by_limit` | 9.9 → 9.2 | 18.0–18.9 → 15.3 | 47.1 → 47.1 |

The `numeric(12,2)` lanes above held within about 3% in every core except Rust's
`decimal_order_by_limit` (8.0 → 8.4). The ledger's file grew from 6.8 MB to 7.9 MB (a plain 16-byte
slot is wider than these values' variable-width form). Every run returned the same checksum per lane.

**TS: numbers in place of values** ([packed-leaf.md](packed-leaf.md) §11, the TS paragraph after
Track A5). The TS core's lanes read a fixed-width decimal or integer slot as a JS number, keep a
`SUM`/`AVG` running sum as a safe integer, look an integer group key up by number, compare a
fixed-width decimal column with a constant as a span atom, multiply and add short decimals in
numbers, and charge small cost multiples from shared tables. Alternating base (`d2c30d64`) and branch
runs of the TS harness — base, after, base, after — p50 in ms; the first base run was taken under
heavy load from other work on the machine, so the second is the fairer comparison. Rust and Go are
the v51 table's numbers above, not re-run:

| lane | TS base (2 runs) → after (2 runs) | Rust v51 | Go v51 |
|---|---|---|---|
| `decimal_sum_scan` | 44.8, 19.7 → 6.6, 6.4 | 7.5 | 5.3 |
| `decimal_sum_bigint` | 26.6, 19.5 → 4.4, 4.3 | 5.6 | 6.2 |
| `decimal_avg_scan` | 19.3, 17.5 → 4.8, 5.1 | 6.5 | 4.7–7.0 |
| `decimal_filter_scan` | 61.8, 52.0 → 13.5, 12.6 | 15.3 | 16.6–17.7 |
| `decimal_arith_scan` | 125.0, 102.1 → 75.8, 76.5 | 34.7 | 41.3–43.0 |
| `decimal_group_by` | 127.3, 46.6 → 22.7, 21.7 | 17.2 | 18.0–26.0 |
| `decimal_group_by_high_card` | 91.9, 53.5 → 29.3, 30.0 | 15.5 | 18.5–21.2 |
| `decimal_group_by_ordered` | 40.3, 35.8 → 12.2, 12.4 | 11.6 | 9.6 |
| `decimal_order_by_limit` | 38.4, 34.7 → 33.2, 31.8 | 7.2 | 15.3–17.9 |

Every run returned the same checksum on every lane. Six non-decimal controls (`point_lookup_pk`,
`full_scan_agg`, `group_by_agg`, `order_by_limit`, `varscan_text_eq`, `hash_join_equijoin`) moved
within noise. Two costs remained in that run. The product sum passed 2⁵³ and switched to limb
arithmetic. The ordered query built a decimal for every input row.

**TS follow-up.** A fixed-scale decimal sum can now carry its high digits separately.
The whole-table fold reads pairs of short decimal slots directly for exact addition, subtraction
and multiplication. A full top-k heap can reject a strictly worse leading decimal key before
materializing the row. Ties, NULLs, unavailable slots and unsafe integers keep the general path.
See [decimal.md §2](decimal.md) and [packed-leaf.md §11](packed-leaf.md).

Isolated Node core runs against `f4763153c` on the same machine, with the same scratch workloads
and iteration counts. All checksums and harness fingerprints matched. Times are milliseconds
per query, with the mean change from `mise run bench:diff`. The third query exercises the
order-only index walk under `DISTINCT ON` ([planner.md §4](planner.md)).

| Query | Iterations | Median before | Median after | Mean change |
|---|---:|---:|---:|---:|
| `decimal_arith_scan` | 12 | 71.95 | 20.66 | −71.5% |
| `decimal_order_by_limit` | 39 | 33.41 | 12.56 | −62.1% |
| `distinct_on_index_limit` | 15 | 30.42 | 0.12 | −99.6% |

### Flat IN list and DISTINCT ON planning

Three scratch lanes land with the flat `IN` list (cost.md §7f) and the `DISTINCT ON` streaming and
pushdown follow-ons (planner.md §3.2, §4). `distinct_on_pk_limit` takes each of ten customers'
first order over a 100k-row `(cust, id)` primary key: the PK order serves the sort, so the dedup
streams and `LIMIT` stops the scan. `distinct_on_pushdown` reads one customer's latest order
through a `DISTINCT ON` derived table: the `cust = $1` conjunct now bounds the body's PK scan.
`in_list_pk_1000` plans a 1,000-literal `IN` list on a primary key, the longest list the old
`OR`-chain desugar admitted, and reads the 1,000 rows. Alternating runs of base `0e35a875a` and the
branch (base, after, base, after), each core's own jed harness, p50:

| lane | Rust base → after | Go base → after | TS base → after |
|---|---|---|---|
| `distinct_on_pk_limit` | 25.1–26.1 ms → 51 µs | 45.0–45.9 ms → 65 µs | 54.3 ms → 243 µs |
| `distinct_on_pushdown` | 33.4–33.5 ms → 34 µs | 56.7–57.1 ms → 65–67 µs | 55.2–55.6 ms → 214 µs |
| `in_list_pk_1000` | 15.2–16.1 → 13.7 ms | 19.5–21.7 → 10.3–10.7 ms | 41.3–42.3 → 37.9–38.3 ms |

Every run of every core returned the same checksum per lane. The controls with short `IN` lists or
`ORDER BY` over the PK — `in_list_pk`, `in_list_secondary`, `index_tuple_text`, `inl_tuple_set`,
`order_by_pk_limit` — stayed within run-to-run noise in Rust and TS. Go's `in_list_pk`
(`id IN ($1, …, $10)`) first measured 12.7–13.8 → 16.5–16.7 µs. Its duplicate-equality check
allocated a map sized to the list even when no element was a literal, so it now compares a list of
up to 32 disjuncts pairwise, as before. Pinned to one CPU, base and branch then both measured
12.6–12.9 µs.

### GIN follow-ons (format_version 47)

The GIN disjunction, multi-column, jsonpath, and posting-run slices (gin.md §2.2/§4.4/§4.5/§6.3) add
`gin_in` (an `IN` list of three array constants) and `gin_jsonb_path_match` (`doc @@ '$.n == 7 &&
$.kind == "k7"'`), and treat every `gin_*` / `custom_plan_gin_*` lane as affected. Measured with the
three jed harnesses, alternating base (`e1085846`) and branch builds — base, after, base, after —
against one corpus, each variant on its own `bench/data`. **The machine was loaded** (other agents'
builds and test runs shared it), so differences under about ±15% are noise. p50 per query:

| lane | Go base → after | Rust base → after | TS base → after |
|---|---|---|---|
| `gin_in` | 128 ms → 1.7 ms | 121 ms → 1.8 ms | 320 ms → 5.4 ms |
| `gin_jsonb_path_match` | 224 ms → 1.3 ms | 146 ms → 1.0 ms | 440 ms → 4.5 ms |
| `gin_delete` | 822 µs → 666 µs | 1668 µs → 979 µs | 1771 µs → 2160 µs |
| `gin_contains` | 177 µs → 233 µs | 296 µs → 302 µs | 384 µs → 824 µs |
| `gin_jsonb_contains` | 176 µs → 514 µs | 149 µs → 355 µs | 427 µs → 1550 µs |
| `gin_text_contains` | 144 µs → 496 µs | 139 µs → 356 µs | 509 µs → 1926 µs |
| `gin_overlaps`, `gin_member`, `gin_jsonb_exists`, `gin_stats_*`, `gin_inl` | within ±10% | within ±5% | +1% to +10% |

That run predates a fix to the skip-scan probe: it decoded every run between a leaf group's first
and last candidates, which made a rare-plus-common intersection (`gin_*_contains`) 2–3× slower. The
probe now looks up each candidate's own run (gin.md §6.2). A partial rerun (one base/after pair)
after the fix measured `gin_jsonb_contains` at 177 → 221 µs (Go), 151 → 203 µs (Rust), and 430 → 783
µs (TS), and `gin_text_contains` at 153 → 211, 137 → 183, and 526 → 846 µs. Index size is not
noisy: on 100,000 rows the posting runs shrink a three-element `i64[]` GIN from 1,280 to 256 pages and
a four-key `jsonb` GIN from 2,560 to 512 (4 KiB pages). Every answer checksum agreed across cores and
builds.

### GIN follow-ons (format_version 64)

The `<@`, cross-index `OR`, multi-column `AND`, correlated-operand, and container/`bpchar` element
slices (gin.md §2, §4.6, §6, §6.3) add four lanes. `gin_pair_and`, `gin_pair_or` and
`gin_pair_contained` run over a 100k-row table with two `bigint[]` columns behind one multi-column
GIN index. `gin_correlated` runs ten scalar subqueries, each a one-term `@>` into the 200k-row `gin`
dataset. Measured with the three jed harnesses over a GIN-only copy of the corpus, alternating base
(master `6faa2324b`) and branch builds (base, after, base, after), each variant on its own data
(the base reads format 63). p50 per query, both rounds:

| lane | Go base → after | Rust base → after | TS base → after |
|---|---|---|---|
| `gin_pair_and` | 901–902 → 215–240 µs | 768–783 → 277–279 µs | 2.7 ms → 863–866 µs |
| `gin_pair_or` | 54.7–56.2 ms → 179–185 µs | 45.4–47.3 ms → 161–163 µs | 184–194 ms → 698–712 µs |
| `gin_pair_contained` | 48.1–48.6 → 2.1–2.3 ms | 41.3–41.8 → 1.7 ms | 181–196 → 7.4–7.5 ms |
| `gin_correlated` | 295–298 → 7.8–7.9 ms | 266–267 → 8.7 ms | 621–624 → 23.5–23.7 ms |

Every other `gin_*` / `custom_plan_gin_*` lane stayed within run-to-run noise in Rust and TS. In the
full Go run, `gin_overlaps`, `gin_contains` and `gin_text_contains` measured 5–20% slower after.
Re-run alone, alternating three times, they matched base (overlaps 1.95–2.02 ms vs 1.95–2.07 ms,
contains 247–248 vs 246–248 µs, text 204–222 vs 223–228 µs). Every answer checksum agreed across
cores, builds and rounds.

### Cost as a plan input follow-ons

#### Join selection, subqueries and predicate proofs

These eight scratch benchmarks ran sequentially against `75c6c26fe` and the planner changes
on the same host. Each column gives mean time per operation in milliseconds, before → after.
Both harnesses used the same warmups and iteration counts in both runs. `mise run bench:diff`
matched the workload fingerprints and all 16 result checksums. This is one local sample.

| Workload | Go (ms) | TypeScript (ms) |
|---|---:|---:|
| `join_costed_left_pk` | 6.62 → 4.52 | 26.39 → 21.18 |
| `join_hash_unique_pk` | 48.97 → 29.06 | 169.67 → 145.31 |
| `subquery_in_float_pk` | 1.24 → 0.050 | 3.25 → 0.375 |
| `nested_with_scalar_subquery` | 2.17 → 0.254 | 4.00 → 0.473 |
| `dml_cte_pushdown_pk` | 3.65 → 2.20 | 5.89 → 3.33 |
| `lateral_pushdown_pk` | 5.08 → 0.021 | 11.16 → 0.273 |
| `safe_conjunct_text_join` | 2.91 → 0.515 | 7.39 → 1.42 |
| `constant_folding_instants` | 2.01 → 1.54 | 4.52 → 2.36 |

`join_hash_unique_pk` probes 3,000 primary keys from 50,000 rows without ANALYZE. The
primary key caps the estimate at 50,000 matches. EXPLAIN ANALYZE measured 1,950,028 units
for the old index nested loop and 1,227,031 for the selected hash join, exactly its estimate.
`join_costed_left_pk` preserves 1,500 unmatched probes out of 7,500. Its estimate of
207,009 exceeds the metered 187,509 by the 1,500 predicted hits that did not materialize,
at 12 framed key bytes and one ON check each.

#### Point lookups and one-leaf descents

Four lanes cover the follow-on slices (cost.md §3, estimator.md §8.1).
`any_array_f32_on_f64_pk` probes eight widened points of a 100k-row `double precision` key through
`= ANY(real[])`. `derived_body_in_subquery_pk` folds an uncorrelated `IN (SELECT …)` inside a derived
body once and probes 50 of 100k keys. Each pairs with an `id + 0` fallback that scans.
`pk_point_tiny` (a 12-row PK equality) and `join_tiny_pk_inner` (5,000 outer rows into a 20-row PK
inner) guard the one-leaf exemption: a point descent into a one-leaf tree charges no `index_fetch`, so
both originally kept their base plans, a point descent and an index nested loop.

A first cut priced every PK point descent, one-leaf trees included. That flipped `pk_point_tiny` to a
one-leaf full scan, 20–36% slower in every core (p50 Go 1.25 → 1.60 µs, Rust 1.67 → 2.16–2.28 µs, TS
5.65–5.80 → 6.26–6.74 µs), and `join_tiny_pk_inner` to a hash join that measured faster (Go 4.34 →
2.64–2.76 ms, Rust 3.08 → 2.47–2.57 ms, TS 13.2–14.0 → 9.3–9.5 ms). The subsequent repeated-probe estimate
([estimator.md §10](estimator.md)) targets this join without changing single-probe pricing.

`join_grouped_pk_counts` uses the same 5,000 keys and counts matches by
dimension primary key. The taxi destination and borough reports exercise
one and two probes respectively. The taxi payments report and
`join_grouped_conditional_sums` exercise two integer CASE sums over repeated
keys. The scratch case groups several keys under the same label and crosses
the 4096-row batch boundary. Run both with `--limited` to cover metering.

Three alternating rounds of base (master `d2103ab51`) and the branch (base, after, base, after, base,
after), each core's own jed harness, load average about 1–1.7. The base ran the two optimized lanes
at 20 iterations rather than 2,000, so their checksums differ by iteration count only; rows per
iteration agree. p50, all rounds:

| lane | Go base → after | Rust base → after | TS base → after |
|---|---|---|---|
| `any_array_f32_on_f64_pk` | 8.50–8.85 ms → 8.54–8.62 µs | 14.7–15.2 ms → 7.35–7.60 µs | 40.6–44.4 ms → 38.4–39.2 µs |
| `_fallback` | 9.39–9.46 → 9.49–9.98 ms | 16.2–17.0 → 16.3–16.5 ms | 46.2–47.3 → 45.9–48.6 ms |
| `derived_body_in_subquery_pk` | 335–349 ms → 98–100 µs | 280–293 ms → 65–68 µs | 951–973 ms → 238 µs |
| `_fallback` | 389–404 → 30.8–31.8 ms | 276–277 → 27.2 ms | 926–939 → 107–109 ms |
| `join_tiny_pk_inner` | 4.42–4.44 → 4.44–4.54 ms | 2.97–3.10 → 2.94–3.07 ms | 13.3–13.5 → 13.6–14.3 ms |
| `pk_point_tiny` | 1.22–1.28 → 1.26 µs | 1.66–1.71 → 1.69–1.75 µs | 5.74–5.80 → 5.69–5.94 µs |

The derived-body fallback also gains about 10×: its membership subquery now runs once rather than per
body row. `pk_point_tiny` and `join_tiny_pk_inner` are back at base within run-to-run noise in every
core. Every lane's checksum agreed across cores, builds and rounds at equal iteration counts.

### Pushdown and folding follow-ons

Five lanes cover the predicate-pushdown and plan-time-folding follow-ons (planner.md §3, §3.5,
§3.7; §5.3):
- `safe_conjunct_pushdown_join_mod`: an integer `%` conjunct and a `LIKE` are now gate-safe, so they
  filter inside each scan, leaving 80×80 nested-loop pairs instead of 4,000×80.
- `hash_join_residual_arith`: a hash join carries an arithmetic residual ON (`l.id < r.id / 2`)
  instead of falling back to a nested loop over 1M candidates.
- `coalesce_pk_fold`: `COALESCE(NULL, id)` prunes to `id`, so the equality seeks a 100k-row primary
  key.
- `function_fold_pk`: `length('abcdef') * 7000` folds to a literal key bound.
- `date_fold_pk`: `DATE '2000-01-01' + 4242` folds to a literal key bound.

Before the change, each of these lanes scanned or nested-looped.

The `date_fold_pk` lane exposed a pre-existing Go bug. Go's bound-key encoder had no `date` constant
case, so a date-keyed lookup bound by a date literal returned no rows. The lane caught it once
folding produced such a bound; `query/date_key_lookup.test` now covers it.

Two alternating rounds of base (master `406aff446`) and the branch (base, after, base, after), each
core's own jed harness pinned to one CPU, load average about 0.3. p50:

| lane | Go base → after | Rust base → after | TS base → after |
|---|---|---|---|
| `safe_conjunct_pushdown_join_mod` | 28.2–28.3 → 1.15–1.20 ms | 42.3–42.5 → 1.55 ms | 73.7–74.7 → 3.96–4.01 ms |
| `hash_join_residual_arith` | 55.1 → 1.22–1.25 ms | 90.5–91.2 → 1.52–1.53 ms | 165.1–165.5 → 5.87–5.94 ms |
| `coalesce_pk_fold` | 2.83 ms → 1.26 µs | 4.66–4.71 ms → 1.87–1.88 µs | 29.6–29.8 ms → 5.9–7.5 µs |
| `function_fold_pk` | 5.40–5.45 ms → 913–914 ns | 7.47–7.48 ms → 1.86–1.89 µs | 31.6–32.0 ms → 7.2–7.4 µs |
| `date_fold_pk` | 3.23 ms → 856–865 ns | 6.18–6.91 ms → 1.85 µs | 22.3–22.4 ms → 6.4–6.5 µs |

The same rounds also ran 24 existing lanes as a regression check: the pushdown, folding, join, tiny
PK, regex, decimal, window and write lanes. Every one landed within ±4% of base, except
for two single samples. Four extra alternating rounds of the two flagged lanes, eight more in TS,
put them at base:
- Rust `constant_folding_scan` measured 3.55–3.64 against 3.55–3.73 ms.
- TS `safe_conjunct_pushdown_join` and `constant_folding_scan` occasionally fell into a slow mode,
  about 1.5×, for a whole process. Base processes did too (`constant_folding_scan` base 11.29 ms
  against a 7.7–8.2 ms norm), so it is V8 run-to-run variance, not the change.

Every lane's checksum and rows per iteration agreed across cores, builds and rounds.

### Unchanged writable commit regression

`go test -C impl/go -run '^$' -bench BenchmarkWritableNoopCommit -benchtime=300x -count=3`
measures empty and SELECT-only `Database.Update` callbacks with fsync enabled, alongside a real
UPDATE control. It uses each benchmark's temporary file; it requires no PostgreSQL service.
At baseline `cb80cdff`, the Linux/amd64 local five-sample medians were 46.4 µs empty,
46.3 µs SELECT-only, and 68.3 µs actual UPDATE. With unchanged-domain commit suppression they
were 1.59 µs, 4.35 µs, and 60.3 µs respectively (the UPDATE control is unchanged within noise). These are local filesystem measurements,
not predictions for macOS/APFS. Storage regression tests separately require zero writes/barriers
for unchanged domains; timings are not conformance assertions.

### Concurrency and batch-size backfill

Three §11 gaps closed together:

- the cross-engine resident concurrent pair (§8.1);
- the larger-than-pool eviction pair `concurrent_read_pk_evict_r{1,4}` (§8.1);
- the durable-commit batch-size sweep `insert_commit_durable{,_b100,_b1000}` (§8).

Each harness ran twice, one after another, on a 24-core Linux machine at `a3dd9182b` plus this
change. Nothing was pinned to a CPU. Each cell gives the two runs' `ns_per_op`; one value means
they agreed within about 3%. Every engine and core returned the same checksum per lane in both
rounds.

**Concurrent readers**, µs per lookup (wall clock / iterations). PostgreSQL and SQLite come from
the Go harnesses (pgx, modernc):

| lane | Go | Rust | TS | PostgreSQL | SQLite |
|---|---|---|---|---|---|
| `concurrent_read_pk_r1` (resident) | 18.6–18.8 | 11.5–11.9 | 33.8–34.1 | 10.3–11.2 | 2.1–2.3 |
| `concurrent_read_pk_r4` | 6.6 | 4.7–5.2 | 27.3 | 3.5–3.7 | 1.5 |
| `concurrent_read_pk_cold_r1` | 25.1–25.3 | 13.1–13.6 | 38.5–39.7 | | |
| `concurrent_read_pk_cold_r4` | 8.1–8.4 | 5.8 | 38.1–38.8 | | |
| `concurrent_read_pk_evict_r1` (4 MiB pool) | 28.8–29.6 | 13.5 | 41.1–42.2 | | |
| `concurrent_read_pk_evict_r4` | 12.3–12.5 | 5.0–5.6 | 38.1–40.1 | | |

Four readers speed things up by these factors:

- jed: 2.8× in Go and 2.4× in Rust. TS runs the blocks one after another, so its 1.2× is
  per-query overhead it no longer repeats, not parallelism.
- PostgreSQL: about 3.0×, from four backends.
- SQLite: 1.5×.

SQLite's single-reader 2 µs against jed's 12–19 µs is mostly the §8.1 asymmetry: the SQLite and
PostgreSQL readers run a prepared statement, while a jed reader parses and plans the SQL on every
call. PostgreSQL's 10 µs includes the socket round trip.

The cold lanes already miss on most probes: 20,000 uniform probes reach about 95% of the 6,900
leaves. So eviction adds little beyond the miss itself:

- Go: +15% with one reader and +50% with four, which points at contention on the pool's
  eviction path;
- Rust: within noise of the cold lanes;
- TS: about +7%.

**Durable-commit batch size**, ms per commit (fsync on; PostgreSQL `synchronous_commit = on`;
SQLite `journal_mode = DELETE`, `synchronous = FULL`):

| rows per commit | Go | Rust | TS | PostgreSQL | SQLite |
|---|---|---|---|---|---|
| 1 (`insert_commit_durable`) | 2.11–2.51 | 1.93–2.12 | 1.84–1.97 | 1.46–1.64 | 12.0–12.1 |
| 100 (`_b100`) | 2.67–2.96 | 1.99–2.11 | 2.83–2.91 | 2.68–2.91 | 13.9–14.6 |
| 1,000 (`_b1000`) | 4.95–5.05 | 3.80–4.76 | 7.81–7.93 | 12.3–13.1 | 14.7–14.8 |

The commit barrier dominates up to 100 rows: every engine's 100-row commit costs within about 1 ms
of its 1-row commit. At 1,000 rows the per-row cost shows: about 5 µs in Go, 4 µs in Rust, 8 µs in
TS, 12–13 µs in PostgreSQL (each `INSERT` is a socket round trip) and 15 µs in SQLite. That ranks
jed's batched-insert path ahead of both reference engines. SQLite pays its two journal fsyncs
whatever the batch size.

### The `time` type (format_version 66)

Three lanes cover the new type ([time.md](time.md)) over `time_slots`, 100k rows whose `time`
primary key steps 800 ms through the day:

- `time_pk_lookup` — a `k = TIME '…'` point lookup;
- `time_range_scan` — a 4500-row `BETWEEN` key range, counted;
- `time_order_by_limit` — top-100 by an unindexed `time` column, rendered as text (the checksum
  hashes integers and text only, §6).

Measured on a 24-core Linux machine at `a368fab96`, jed only, one run each; p50 per query. The
checksums agree across the cores. PostgreSQL was not run for these lanes yet.

| lane | Go | Rust | TS |
|---|---|---|---|
| `time_pk_lookup` | 1.34 µs | 1.80 µs | 8.8 µs |
| `time_range_scan` | 359 µs | 379 µs | 1.61 ms |
| `time_order_by_limit` | 3.19 ms | 2.64 ms | 14.6 ms |
| `date_fold_pk` (for scale) | 1.29 µs | 1.86 µs | 9.7 µs |

**Regression check.** The change adds `time` arms to type switches across the cores, and Go's
base-plus-offsets read now returns an error so it can range-check a decoded time. Nine
existing lanes were compared with alternating runs: base (`1683e4128`), after, three times
each per core, then four more alternating runs of the two lanes whose first gaps did not
overlap. Those lanes were `date_fold_pk`, `interval_set_pk`, `constant_folding_scan`,
`hash_join_equijoin`, `decimal_order_by_limit`, `where_pushdown_join`,
`statistics_uniform_after`, `order_only_index_limit` and `point_lookup_pk_miss`. Every median
moved by less than the same-kind spread. Rust `hash_join_equijoin` was +1.1% and TS
`constant_folding_scan` +2.6% on the re-runs, against TS run-to-run swings of 7.5–9.3 ms. No
regression was found.

### `uuid` as a preloaded host type (layout-classes.md §13.2)

Five lanes cover `uuid` on the host-type path, over 100k-row `scratch` tables with md5-spread keys:

- `uuid_pk_lookup` — a `k = '…'` point lookup on a `uuid` primary key;
- `uuid_range_scan` — a 3193-row `BETWEEN` key range;
- `uuid_order_by_limit` — top-100 by an unindexed `uuid` column;
- `uuid_group_by` — `GROUP BY` a `uuid` with 1000 distinct values;
- `uuid_hash_join` — 100k rows equijoined to a 1000-row table on a `uuid`.

Measured on a 24-core Linux machine at `abf68ee1c` (step 3 in all cores), jed only; p50 per query,
the faster of two runs. The checksums agree across the cores and with the base.

| lane | Go | Rust | TS |
|---|---|---|---|
| `uuid_pk_lookup` | 0.97 µs | 1.87 µs | 7.7 µs |
| `uuid_range_scan` | 348 µs | 332 µs | 1.77 ms |
| `uuid_order_by_limit` | 9.47 ms | 3.16 ms | 23.8 ms |
| `uuid_group_by` | 23.8 ms | 17.7 ms | 69.6 ms |
| `uuid_hash_join` | 108 ms | 85.6 ms | 355 ms |

**Regression check.** The whole corpus (216 lanes per core) ran twice, alternating base
(`edb54a17b`, step 3a) and after. Geomean of the medians: Go +0.05%, Rust +0.12%, TS −0.86%.
Every lane over 10% in either direction was re-run three times alternating on a pinned core: all
were run-to-run noise (Go `decimal_sum_scan`, +79% in both full rounds, was +0.0 to −2% pinned).
One small gap is real: Rust `uuid_range_scan` is +3.8% (320 → 333 µs, every run), recorded as a
follow-up in TODO.md; it is within the step's performance bar.

### Custom keys and non-comparable host types (layout-classes.md §13.3)

Step 4 adds one branch to a host value's compare, equality, hash, row key and B-tree key: the
entry's kind, behind uuid's own fast path. A reduced run of 51 lanes (every `uuid`, host-function,
`GROUP BY`, `DISTINCT`, `ORDER BY`, aggregate, window, set-operation, hash-join, text and bytea lane)
ran twice, alternating base (`fb58a3fa0`, step 3) and after (`7836acf06`), each over datasets of
its own format version. Geomean of the per-lane minimum: Go −0.65%, Rust +0.68%, TS −0.25%. The
text grouping lanes, +8% to +14% in Go and TS across the two rounds, were re-run three times
alternating: TS `text_group_by` −3.6%, `text_distinct` −1.8%, Go within ±2%. The other Go
outliers move in both directions by 20–50% from one run to the next, so they are noise. No lane
showed a regression that held across runs.

### Categories, unification and coercion (layout-classes.md §13.4)

Step 5a adds a set-operation conversion check at execution, a two-pass `VALUES`, and a probe of a
built-in call's arguments that runs only when the environment registers an implicit cast from a
host type to a built-in type. The same 51 lanes ran twice, alternating base (`cb14bf128`, step 4)
and after (`0685e764a`), over the same v69 datasets; every checksum agrees. Geomean of the per-lane
minimum: Go +1.02%, Rust −0.04%, TS +0.00%. The four lanes slower in both rounds (TS
`setop_pushdown_pk` +16%, `order_by_pk_limit` +8%; Go `decimal_group_by_high_card` +32%,
`window_pushdown_pk_residual` +6%) were re-run three times alternating, Go pinned to one core: each
was within ±0.5%.

### Type modifiers for host types (layout-classes.md §13.5)

Step 5b adds a typmod field to a host type reference, a check for a host typmod on store (taken only
when a column's type carries one) and format v70's descriptor bit. The same 51 lanes ran twice,
alternating base (`79f587006`, step 5a, over v69 datasets) and after (`5d2210f24`, over v70
datasets); every checksum agrees. Geomean of the per-lane minimum: Go +0.89%, Rust −0.59%, TS
−1.00%. The six Go lanes slower in both rounds (`distinct_on_pk_limit`, `uuid_order_by_limit`,
`text_union`, `setop_pushdown_pk_residual`, `group_by_agg_multi_key`, `decimal_order_by_limit`, +8%
to +27% by minimum) were re-run three times alternating, pinned to one core: each was within ±2%.

### Lane kernels for host functions (layout-classes.md §13.6)

Step 6a adds a third kernel shape to the host call path; built-in statements do not reach it. The same
51 lanes ran twice, alternating base (`854bb24b0`, step 5b) and after (`0ae80e260`), over the same
v70 datasets; every checksum agrees. Geomean of the per-lane minimum: Go −0.53%, Rust −0.17%, TS
−0.53%. The three Go lanes slower in both rounds (`window_moving_count`, `window_shared_named`,
`uuid_order_by_limit`, +5% to +7%) were re-run three times alternating, pinned to one core: each
was within ±2%.

The new `host_function_lane` and `host_function_stream_lane` (three runs of the §8.2 host-function
lanes, minimum p50 over ≈1,000 rows) cost what the boxed batch kernel does, because the lanes are
still built from the gathered values: in-hand lane − batch is Go −3 µs, Rust +3 µs, TS −25 µs;
pulled, Go −2 µs, Rust +6 µs, TS +2 µs. Viewing stored regions directly is the follow-on where
lanes would pay.

### Host aggregates (layout-classes.md §13.6)

Step 6b threads the host registry into every syntactic aggregate check and adds a host plan to the
accumulator. A built-in statement pays one empty-registry test per check. The same 51 lanes ran
twice, alternating base (`64896aed7`, step 6a) and after (`a16551354`), over the same v70 datasets;
every checksum agrees. Geomean of the per-lane minimum: Go +1.73%, Rust +0.27%, TS −0.35%. The
lanes over 5% in either direction were re-run three times alternating, pinned to one core. These
were the six Go lanes from +11% to +46% (`decimal_group_by`, `distinct_on_pk_limit`,
`grouped_pushdown_pk_residual`, `hash_join_nested_fallback`, `gin_bytea_contains`,
`uuid_pk_lookup`) and TS `setop_pushdown_pk` (+22%). Every one was within ±1% except
`decimal_group_by_ordered` (−2.7%) and `uuid_pk_lookup` (−6.8%, a sub-microsecond lane). Step 6b
adds no lanes, because the host aggregates are not on a built-in path.

### `bytea` as a preloaded type (layout-classes.md §13.7)

Seven lanes cover `bytea` on the preloaded-type path, over 100k-row `scratch` tables with 16-byte
md5-spread keys: `bytea_pk_lookup`, `bytea_range_scan`, `bytea_order_by_limit`, `bytea_group_by`
and `bytea_hash_join` mirror the `uuid_*` lanes; `bytea_functions` runs `||`, `length`, `substr`
and `get_byte`; and `bytea_text_roundtrip` runs the hex output and input (`b::text::bytea = b`).
`varscan_bytea_eq` and `gin_bytea_contains` cover the stored-bytes predicate and GIN.

The 51 lanes and the seven new ones ran twice, alternating base (`5c1ab7a68`, step 6b) and after
(`be485e865`), over the same v70 datasets; every checksum agrees. Geomean of the per-lane minimum:
Go −1.64%, Rust −0.38%, TS −0.11%. The lanes over 5% were re-run three times alternating, pinned to
one core. Three gaps were real and are fixed in the same step:

- Rust `varscan_bytea_eq`, +9.2% (2.03 → 2.22 ms). The width of a host column's stored value was
  computed per value by searching the class table twice; it is now a table load. After: +0.1%.
- Rust `bytea_text_roundtrip`, +4.2%, the same cause. After: −0.8%.
- Go `bytea_text_roundtrip`, +3.1%: the new `byteaout` wrote the hex one byte at a time. After:
  +0.7%, within Go's noise.

Go `bytea_order_by_limit` was +5–10% in the Go-only check before the ports, because the sort
comparator called a non-inlined host compare; the comparator now compares a preloaded body inline
(about +1%). The other re-runs (Go `grouped_pushdown_pk_residual`, `text_union`,
`setop_pushdown_pk`, `point_lookup_pk`) were within ±2%, and `uuid_pk_lookup` is a sub-microsecond
lane whose spread is larger than its gap.

### The integers as preloaded types (layout-classes.md §13.7, 7b)

7b adds no lanes: integers are on nearly every lane, so the whole reduced suite is the gate. The 58
lanes ran twice, alternating base (`0a79da2da`) and after (`cc620f4e3`), over the v70 datasets;
every checksum agrees. Geomean of the per-lane minimum: Go −2.73%, Rust +0.08%, TS +0.08%. Go's
unpinned lanes swung ±40% both ways this round. The Go and TS lanes over 10% were re-run three times
alternating, pinned to one core: all within ±1% (TS `text_distinct` −4.8%, wide spread) except Go
`decimal_group_by` +3.0% and `decimal_order_by_limit` +3.7%, both tight. A `perf` profile of
`decimal_group_by` before and after shows the same functions at the same shares (allocation and GC
lead, then the decimal kernels) and no 7b code, so the gap is attributed to code layout and GC
timing; it is recorded as a small incidental cost (the 2026-12-06 bar), not fixed.

### The temporal types as preloaded types (layout-classes.md §13.7, 7c)

The reduced suite gains the existing `date_fold_pk`, `time_pk_lookup` and `time_range_scan` lanes
(61 lanes). Two alternating runs, base `800fb8791` (7b) and after `e1d99188c`, over the v70
datasets; every checksum agrees. Geomean of the per-lane minimum: Go −1.26%, Rust +0.26%, TS −0.38%.
Go's unpinned lanes swung ±30% both ways again. The lanes over 10% (Go) and 5% (TS) were re-run
three times alternating, pinned to one core: all within ±2.5% except Go `date_fold_pk`, a ~1 µs lane
whose 2000-iteration runs were bimodal (+39% pinned). At 300 000 iterations, alternating three times,
it is +2% (843–855 ns → 860–869 ns), and a `perf` profile before and after shows the same functions
and no 7c code; recorded as small and incidental.

### `boolean` preloaded and the `bool` class for host types (layout-classes.md §13.7, 7d)

7d bumps the format to v71, so base (`dfe8a339f`, 7c) ran on the v70 datasets and after
(`3cfea3672`) on the same corpus regenerated at v71 by `bench-setup`. 61 lanes, two alternating
runs; every checksum agrees. Geomean of the per-lane minimum: Go +1.99%, Rust −0.18%, TS −0.25%.
Go's unpinned lanes swung ±50% both ways. The eight Go lanes over 10% (two of them ~1 µs lanes that
were bimodal in 7c too) were re-run three times alternating, pinned to one core: all within ±2.5%
(`bytea_order_by_limit` +2.1%, `regex_group_predicate` +1.8%, the rest within ±0.5%,
`host_function_value_batch` −2.5%). `boolean` is type-level only; the per-value changes are on the
host path.

### One bit per `bool` value (layout-classes.md §13.7, 7e)

Three lanes read bit-stored `boolean` columns (format v72, region kind 7) from a 100k-row `scratch`
table `bool_rows (id bigint PRIMARY KEY, a boolean, b boolean, c boolean, v bigint)`, `b` NULL every
tenth row: `bool_filter_scan` (`count(*), sum(v) WHERE a AND NOT b`), `bool_group_by` (`GROUP BY a, b`,
six groups) and `bool_point_lookup` (three booleans by primary key).

### One bit per `bool` value (layout-classes.md §13.7, 7e)

7e bumps the format to v72. Base (`8fa3756fd`, 7d) ran on the v71 datasets and after (`0f37e4563`)
on the corpus regenerated at v72; the reduced suite gains the three `bool_*` lanes (64 lanes; their
results are `::text` and `max(v)`, since the harness checksums neither `boolean` nor `numeric`). Two
alternating runs; every checksum agrees. Geomean of the per-lane minimum: Go +2.02%, Rust −0.19%,
TS −1.01%. The `bool` lanes:

| Lane | Go | Rust | TS |
|---|---|---|---|
| `bool_filter_scan` | 2.67 → 2.33 ms (−12.6%) | 4.91 → 4.94 ms (+0.6%) | 12.1 → 9.0 ms (−26.0%) |
| `bool_group_by` | 19.6 → 19.8 ms (+1.4%) | 18.8 → 18.7 ms (−0.5%) | 45.6 → 42.9 ms (−5.8%) |
| `bool_point_lookup` | 875 → 796 ns (−9.0%) | 1993 → 1948 ns (−2.3%) | 8.5 → 8.1 µs (−4.7%) |

Rust's filter scan does not gain yet (not profiled; a follow-on). Go's unpinned
lanes swung ±40% both ways; the seven over 15% re-run three times alternating, pinned to one core,
were within ±2% except `decimal_group_by_high_card` +4.7% (tight), the lane that was +3% in 7b;
recorded as small and incidental.

### The floats as preloaded types (layout-classes.md §13.7, 7f)

No format change. The reduced suite gains `json_float_render` and the two `any_array_f32_on_f64_pk`
lanes (67 lanes). Two alternating runs, base `2008cefaf` (7e) and after `3db9e4f2a`, over the v72
datasets; every checksum agrees. Geomean of the per-lane minimum: Go +1.70%, Rust −0.01%, TS +0.83%.
The lanes over 10% (Go) and 5% (TS, including `uuid_order_by_limit` at +62.5% unpinned) were re-run
three times alternating, pinned to one core: all within ±3% (TS `any_array_f32_on_f64_pk_fallback`
+2.7%, Go `regex_group_predicate` +1.8%, TS `uuid_order_by_limit` +0.1%).

### The string types as preloaded types (layout-classes.md §13.7, 7g)

No format change; the 67-lane reduced suite already holds the `text_*`, `varscan_text_max` and
`regex_group_predicate` lanes. Two alternating runs, base `1fde60c72` (7f) and after `38b5893ab`, over
the v72 datasets; every checksum agrees. Geomean of the per-lane minimum: Go +1.02%, Rust −0.24%, TS
+0.89%. The suspects (Go lanes over 10%, TS `varscan_text_max` +22.6% and `uuid_order_by_limit`
+66.0% unpinned) were re-run three times alternating, pinned to one core: all within ±3% (TS
`varscan_text_max` −0.8%, Go `text_distinct` −1.6%) except Go `setop_pushdown_pk_residual` +9.7% and
`bytea_functions` +3.0%. Six more alternating runs: `setop_pushdown_pk_residual` +0.6% (bimodal
base), `bytea_functions` +2.3% (every head run above every base run; the lane touches no text, not
profiled); recorded as small and incidental.

### `decimal` and `interval` as preloaded types (layout-classes.md §13.7, 7h)

No format change. The reduced suite gains `decimal_sum_scan`, `decimal_filter_scan`,
`decimal_wide_sum_scan` and `interval_set_pk` (71 lanes). Two alternating runs, base `a7e546f61` (7g)
and after `d45db8223`, over the v72 datasets; every checksum agrees. Geomean of the per-lane minimum:
Go +1.84%, Rust −0.31%, TS −0.39%. The Go lanes over 9% (five `decimal_*` lanes among them, unpinned
−29% to +45%) were re-run three times alternating, pinned to one core: all within ±3% (`decimal_group_by`
+1.8%, `decimal_group_by_ordered` +1.2%, `decimal_filter_scan` −2.2%, `decimal_order_by_limit` −2.9%,
`decimal_sum_scan` −1.6%).

### A host type's class follows its typmod (layout-classes.md §13.7, 7i)

Format v73. No built-in type moves, so the 71-lane reduced suite is the gate. Two alternating runs, base
`567fe9f82` (7h) over the v72 datasets and after `d113d0e8e` over fresh v73 ones; every checksum agrees.
Geomean of the per-lane minimum: Go −1.17%, Rust −0.12%, TS −0.25%. The Go lanes over 10% were re-run
three times alternating, pinned to one core: all within ±3% except the two ~1 µs lookups by a constant
key, `uuid_pk_lookup` and `bool_point_lookup`, at +6–9% (about 50–80 ns; every head run above every
base run over 300,000 iterations). An in-package benchmark of the same two prepared queries, the bench
harness's path, over the same rows shows no such cost: head 1–5% faster than base, with identical
allocations. The difference is therefore outside the lookup path (binary layout, or the fresh
datasets); it is recorded here and not profiled further.

### `json`, `jsonb` and `jsonpath` are preloaded types (layout-classes.md §13.7, 7j)

No format change. The 71-lane reduced suite plus `gin_jsonb_contains`, `gin_jsonb_path_match` and
`gin_jsonb_exists` (74 lanes; `json_float_render` was already in it). Two alternating runs, base
`3af841058` (7i) and after `c8fdd6594`, over the same v73 datasets; every checksum agrees. Geomean of the
per-lane minimum: Go −3.00%, Rust +0.07%, TS −0.85%. The lanes over +5% (Go `bool_point_lookup`,
`date_fold_pk`, `bytea_range_scan`, `bytea_text_roundtrip`; Rust `bytea_text_roundtrip`; TS
`varscan_text_max`, `time_pk_lookup`) and the four json lanes in Go were re-run three times alternating,
pinned to one core: all within −4.1% … +1.6% (Go's within ±2.1%; the json lanes within ±0.1%).

### A per-file type directory (layout-classes.md §13.8, step 8)

Format v74. The 74-lane suite of 7j plus `cold_open_pk`, `cold_open_pk_small` and
`alter_rewrite_large_rollback` (77 lanes): opening a file now resolves its directory, and DDL that
brings in a type rewrites the entries it renumbers. Two alternating runs, base `5c447edb4` (7j) over
fresh v73 datasets and after `cdfed6bf2` over fresh v74 ones; every checksum agrees. Geomean of the
per-lane minimum: Go −2.50%, Rust +0.43%, TS −0.59%. The lanes over +5% and the open and DDL lanes
were re-run three times alternating, pinned to one core. Opening costs what the directory adds:
`cold_open_pk` Go +1.0%, Rust +1.3%, TS −2.5%; `cold_open_pk_small` Go +1.2%, Rust +3.2%, TS +1.3%.
`alter_rewrite_large_rollback` is −4.0% in Go. Every other re-run lane is within −2.4% … +3.4% except
Rust `json_float_render`, +5.2% (about 0.45 ms over 9.1 ms, every head run above every base run).
Step 8 adds nothing to that lane's path (`to_json` over `f64` values; the Rust change replaces each
preloaded entry's type code with its scalar and adds two fields), so it is recorded and not profiled.

### Casts through the registry (layout-classes.md §13.9, step 9)

No format change. The 77-lane suite of step 8; two alternating runs, base `71ad7bce3` (step 8) and after
`3aeafeb39`, over the same v74 datasets; every checksum agrees. Geomean of the per-lane minimum: Go
+0.37%, Rust +0.11%, TS −0.18%. The lanes over +4% were re-run three times alternating, pinned to one
core: every one within −5.7% … +3.1%, except TS `bytea_pk_lookup` at +38.7% (8 µs → 11 µs over 2,000
iterations), which at 200,000 iterations, three runs each, is −0.8%: a warm-up effect of the short
lane, not the change. The TS `cold_open_pk` lanes, +15–20% in the suite, are +2.2% and +2.5% pinned
(each environment copies the 117 preloaded cast entries into its index once). Rust `json_float_render`,
+5.2% after step 8, is −5.2% here against step 8: that step's figure was layout, not cost.

### Layout-classes follow-ons and storable `jsonpath` (format v75)

The 77-lane suite of step 8; two alternating runs, base `c159405ef` (step 9) over its v74 datasets and
after `48253c53e` over freshly generated v75 datasets (no lane stores a `jsonpath`, so the files differ
only in the version byte); every checksum agrees. The follow-ons add a full save and restore of the
resolution state around each cast and host-operand probe. Geomean of the per-lane minimum: Go −2.99%,
Rust −0.28%, TS +0.63%. The lanes over +4% were re-run three times alternating, pinned to one core:
every one within −0.5% … +3.7%, except TS `uuid_order_by_limit`, which is bimodal on both sides
(about 19 ms or 59 ms per run; five more runs each: base 19.0–64.0 ms, after 18.9–60.3 ms), not the
change.

The common-type literal change (`f68aee7d3`, which reworks set-operation conversion) was measured on
the set-operation lanes and `point_lookup_pk`, three alternating runs each pinned to one core against
`0c3405085` over the v75 datasets: `text_union`, `text_distinct`, `setop_pushdown_pk`,
`setop_pushdown_pk_residual` and `point_lookup_pk` are within −0.8% … +2.1% in every core.

One `StmtRng` per statement (`833b28a7e`) was measured the same way against `4eb3fb055`:
`point_lookup_pk`, `uuid_pk_lookup`, `bool_point_lookup`, `setop_pushdown_pk`,
`setop_pushdown_pk_residual`, `text_union`, `lateral_top_n_per_group` and
`alter_rewrite_large_rollback` are within −3.0% … +2.4% in every core, except TS
`alter_rewrite_large_rollback` at +6% (7.0 → 7.4 ms over eight alternating runs). Its CPU profile
shows no StmtRng work: the time is lz4 compression, the disposition planner and the blocking lane
in both builds. The likely cause is V8's handling of the very large `executeAlterTableSteps`
generator, which the change grew by a few lines; it is left for later.

Transaction-stable `now()` (`dbade1a6e`) against `72c8555f0`, same lanes plus `date_fold_pk`: within
−3.9% … +3.0% in every core, apart from two lanes re-run five more times. Go
`setop_pushdown_pk_residual` (+7.4% at first) is noise: its base runs span 29–34 ms and the head runs
fall inside them. TS `alter_rewrite_large_rollback` is +4.6% on the minimum (7.0 → 7.3 ms), adding to
the previous change's; neither change does clock work on that path, and it stays left for later.

Recursive CTE terms as a common-type site (the set-operation unification extracted into one
function) against `6655f0a47`, on `point_lookup_pk`, `setop_pushdown_pk`, `setop_pushdown_pk_residual`,
`text_distinct` and `text_union`: within −3.1% … +1.4% after re-runs, except Go `point_lookup_pk` at
about +2% on the median (1.84 → 1.89 µs, ranges overlapping), a path the change does not touch.

Arrays of host types unifying through their element cast, against `9e4af4815`, on the set-operation
lanes, `point_lookup_pk` and `any_array_f32_on_f64_pk`: within −4.0% … +1.3% in every core after
re-running the two outliers (Go `any_array_f32_on_f64_pk`, Rust `setop_pushdown_pk_residual`), which
were noise.

Built-in array unification by element type, against `f874a2588`, same lanes: within −2.8% … +2.0% in
every core; Go `setop_pushdown_pk_residual`'s +9.0% on the minimum is one fast base run (27.8 ms),
with the head median lower (31.1 vs 32.6 ms).

Flat `ARRAY[…]` element unification, against `c7d5df45b`, same lanes, a noisier run: medians flat in
every core; Go `setop_pushdown_pk_residual` +7.1% on the minimum (+3% median) and TS
`setop_pushdown_pk` +7.6% on the minimum (equal medians) — set operations are untouched by this
change, and the first lane read +9% / noise in the two records above.

Host operands of built-in operators and aggregates, against `6788ec9b6`, same lanes: medians flat in
every core; TS `text_union` +7.5% and `setop_pushdown_pk` +6.9% on the minimum come from one fast base
run each (medians +1.2% and +1.9%); the new step runs only when the operands decline, and TS and Rust
skip it entirely when no implicit host → built-in cast is registered.

Host arguments of resolver-routed functions, against `5b0909383`, the same lanes with
plus `lateral_top_n_per_group` (a FROM `generate_series`):
every median within ±3% in every core (the minima within +3.6%, TS `text_distinct` and
`setop_pushdown_pk`); the retry runs only when a call as written declines, behind the same
registered-cast check.

Integer and decimal reaching float by PostgreSQL's implicit casts (builtin-registration.md §8 item
19), against `e32d3dcae`, on two new scratch lanes, five alternating runs each: `float_mixed_filter_scan`
(a 100k-row scan comparing a double precision, a real and an integer column against integer and
decimal literals) and `float_mixed_in_list_plan` (planning and probing an indexed double precision
`IN` of 100 integer literals). Median of the five run medians, base → after: Go 13.52 → 13.59 ms
(+0.5%) and 285 → 285 µs (+0.2%; both sides bimodal, about 200 or 285 µs per run); Rust 11.98 →
11.75 ms (−1.9%) and 228 → 229 µs (+0.4%); TS 43.4 → 44.5 ms (+2.7%) and 710 → 729 µs (+2.7%,
ranges overlapping). Every checksum agrees. The literal folds to a float constant either way; the
lane setup casts its inserted values so the base build, which rejects decimal → float on insert, can
load it.

## 12. Page-service benchmarks

`mise run bench:page_service [cores]` measures the page service ([page-service.md](page-service.md)
§15) through the real-process actors, so every core is measured as owner and as client of every core
over one deterministic workload: a 200 000-row `bench_ps (id i64 PRIMARY KEY, v i64, pad text)` table,
point lookups of id `(k × 7919) mod rows + 1`, a `sum(v)` scan, and single-row durable commits. Each
timed loop returns a checksum; the run fails if any engine or pairing disagrees. Lanes:

| Lane | What it measures |
|---|---|
| `alone_*` | a non-serving owner (`locking = exclusive`), the baseline (shared mode's alone fast path until its retirement) |
| `owner_*` | a page-service owner with no client, reopened after loading like `alone_*`: the owner fast path, which must match `alone_*` |
| `client_cold_scan` / `client_cold_lookup` | a freshly opened page client's first reads: every leaf it touches is fetched with `read_pages` |
| `client_warm_scan` / `client_warm_lookup` | the same reads with the client's buffer pool warm: one `begin_read` round trip per query |
| `client_commit` | the same single-row durable commits run by a page client: `begin_write`, the `CommitDelta`, and the owner's validation, write, and barrier. Compare `owner_commit`. Commit lanes run after every pairing's reads, since they change the rows |
| `stream_cold_scan` / `stream_cold_scan_no_read_ahead` | a Rust page client over the stream transport (what `jed ssh://` runs), its transport the actor serving `pages` and relaying to the owner, with every client request held `JED_PS_BENCH_LATENCY_US` (default 500 µs) as a network round trip: the first scan with read-ahead (page-service.md §5.3), and the same scan with read-ahead off |

At 50 000 rows and 500 µs (Linux, release builds, 2026-10-17) the stream cold scan took 44 ms with
read-ahead and 418 ms without against a Rust owner (49 ms and 436 ms against a Go owner); the
local-socket cold scan, which does not read ahead, took 42 ms.

It is a wall-clock benchmark outside `mise run ci` (§10); results go to
`bench/results/page-service-<stamp>.jsonl`. The before/after check that the page-service hooks cost the
ordinary alone path nothing uses the standard lanes (`point_lookup_pk`, `full_scan_agg`,
`insert_commit_durable`) of `bench:run`, alternating base and changed binaries.

## 13. TypeScript async host measurements

`mise run bench:ts_async` covers cheap calls, prepared execution, batching and typed result
delivery through the public Node worker API. `mise run bench:ts_async_heavy` and
`mise run bench:ts_async_browser` use the same heavier SQL workloads to compare a synchronous
internal call with the production worker API on Node and real Chromium. The browser task builds
the main-thread benchmark and the real execution worker with the existing Vite dependency,
then serves them locally and drives the installed Playwright browser. It adds no dependencies
or browser downloads. This is a host-boundary experiment, not another semantic core.

The workloads separate expensive computation with few result rows (decimal aggregation,
a grouped join over resident pages, and top-N ordering) from substantial typed result delivery.
Use fixed data sizes and identical SQL for both paths and hosts. Setup and warmup are outside
timing; query, complete typed drain and close are inside it. Both paths perform the same
fingerprint work while consuming results; row counts, typed fingerprints, column metadata and
logical costs must agree outside the timed interval. Alternate direct/worker order and preserve
raw samples. With small sample counts, report medians and ranges rather than tail guarantees.

For controlled transport experiments, both heavy tasks accept optional positive integer
`JED_ASYNC_HEAVY_BATCH_ROWS` and `JED_ASYNC_HEAVY_BATCH_BYTES` overrides. These change only
the measured worker's configured limits; omitted settings retain production defaults, SQL and
the timing method remain unchanged. Record the effective runtime limits in every result.
Batch bytes must fit the unchanged 2 MiB client result-credit limit. Compare the same workload
and check responsiveness alongside throughput: larger batches change synchronous decode work
and how much one cursor can retain. These environment overrides affect only the measured run.

Measure responsiveness in separate runs from latency. Record an idle baseline, periodic timer
gaps and callbacks during SQL; in the browser also record animation-frame gaps and long-task
observations. Include the first delayed callback after synchronous work returns, and flush
observer entries before reporting. Record browser/version, visibility, cross-origin isolation
and shared-memory availability. A long worker operation is not a long main-thread block;
conversely, streaming many rows still consumes main-thread decoding and application CPU.
Headless timer/frame observations are evidence of scheduling, not a claim about every user's
input or rendering latency. Worker isolation and cooperative cancellation are separate concerns:
an event-loop heartbeat does not measure cancellation delay or isolate checkpoint overhead.

`mise run bench:ts_async_cancel` measures cancellation separately. Select `node` or `browser`
with `JED_ASYNC_CANCEL_HOST` (default browser), and an output directory with
`JED_ASYNC_CANCEL_RESULTS`. It reuses the heavy SQL and accepts the same workload selectors;
batch limits stay fixed at 512 rows / 256 KiB / 2 MiB held. Benchmark-only worker adapters
post a marker at the first real task yield inside active query execution. The caller requests
abort 20 ms after receiving that marker, so the probe does not mistake cancellation before
execution for interruption. Record abort-to-rejection on the caller's clock, marker and timer
delays separately, and whether the operation completed before cancellation. A follow-up query
checks session reuse after every sample. Node checks atomic cancellation; ordinary Chromium
checks message-only cancellation without isolation headers. No cross-clock subtraction is used.
`JED_CANCEL_FULL_WARMUPS`, `JED_CANCEL_WARMUPS`, `JED_CANCEL_SAMPLES`, and
`JED_CANCEL_DELAY_MS` control sampling. `JED_PROBE_ROOT` selects a frozen source checkout for
comparisons; engine, harness and browser bundle hashes identify each run. These observations
sample a particular execution phase and do not bound long synchronous scalar/sort cancellation.

These probes use warm, in-memory databases. Browser OPFS durability, cold reads, other browser
engines, ARM, concurrent consumers and peak memory need their own measurements. Timing results
remain outside CI gates; correctness and resource-boundary tests stay in their existing suites.
The [2026-10-18 heavy-query report](../../bench/ts/results/2026-10-18-heavy/report.md) retains three
Node runs and three runs each of ordinary and isolated Chromium, with raw samples and results.
The [result-batching follow-up](../../bench/ts/results/2026-10-18-result-batching/report.md)
compares 128- and 512-row defaults under the same byte allowance, and separately measures an
opt-in larger byte batch. It retains controlled Node/browser repeats and isolated codec probes.
The [elapsed-scheduling follow-up](../../bench/ts/results/2026-10-19-scheduling/report.md)
keeps those transport limits fixed. It separates the interleaved baseline/4 ms/codec comparison
from later 1 ms tuning, single-pair additional-query coverage and isolated codec probes.
The [cancellation follow-up](../../bench/ts/results/2026-10-19-scheduling-rollback/report.md)
compares the original scheduler with 1 ms and 0.125 ms slices in fresh browser runs. Both
elapsed-time variants were rejected for cancellation regressions, and the original scheduling
policy was restored. Result-codec and transport limits are unchanged.

`mise run bench:ts_async_profile` separates query execution and result delivery using the same
heavy workloads. It copies the TS core into an isolated snapshot, records source/adapter hashes
and an exact instrumentation patch, and retains production connection/server/codec behavior.
`JED_PROFILE_HOST=node|browser` selects the host and `JED_PROFILE_MODE=plain|coarse|detailed|cpu`
selects uninstrumented timing, batch/await timers, additional per-row encoder timers, or independent
main/worker V8 samples. Ordinary replies carry no telemetry; counters are retrieved after the
drain. Compare modes across repeated fresh processes because instrumentation, especially per-row
clocks, can change JIT/GC behavior. Count-only consumption is a sensitivity check, not an exact
subtraction of application CPU.

For the sequential drain, form additive per-sample partitions from worker service, execution
waits, caller RPC duration, batch validation/construction and the remaining client interval.
Caller RPC duration minus worker service is a delivery/dispatch residual, including pauses;
it does not isolate byte transfer. Worker service minus execution waits still includes runtime
dispatch and encoding unless separately measured. Use arithmetic means for an additive table;
independent stage medians need not sum. CPU sampled self-time is a separate diagnostic: preserve
GC, idle and unclassified samples, retain mapped/generated frames, and never add overlapping
inclusive hotspots or GC to wall intervals that already contain them.

The [query-stage profile](../../bench/ts/results/2026-10-19-query-profile/report.md) retains the
Node/Chromium baseline, timer calibration, additive timing breakdown and both threads' CPU
profiles. The [profiling harness notes](../../bench/ts/profile/README.md) document boundaries and
reproduction. This investigation changes no production scheduler, codec or transport limits.

### Go execution controls

Run `mise run bench:go-controls <fresh-directory>` on a quiet machine.
Each run builds the pure Go harness unless CONTROL_BIN points to a saved
binary. The comma-separated filter selects exact names from the shared
corpus and rejects missing results. All controls use scratch databases.
Alternate build order, use the same CPU and compare directories with
`mise run bench:diff`. Check every checksum before comparing medians.
The directory also records executable bytes and, where available, section
sizes. JED_BENCH_ALLOCS=1 samples Go runtime counters outside the measured
loop. The optional allocs_per_op and bytes_per_op include parameter and
checksum work and process background allocations, excluding warmup and
setup. See the [execution review](go-typed-execution.md) for the baseline.

For [exact numeric SUM](go-typed-execution.md#exact-numeric-sum),
`mise run bench:go-decimal` times 10,000 additions to one accumulator
including finalization on prepared operands. Compare with the SQL
`decimal_sum_scan`, `decimal_sum_bigint`, `decimal_wide_sum_scan`,
AVG and grouped controls to include decoding and grouping. The
`control_sum_*` queries run over the same 10,000 signed nullable values
in bigint, numeric(12,2) and numeric(24,2) columns, on a base scan and a
materialized CTE. The last pair exercises 16-byte slots at the same
scale as the 8-byte pair. The data is integral so all six checksums
should match.

For [owned block fills](go-typed-execution.md#shared-projection-and-join-costs),
compare `control_bool_cte` with `control_bool_all`. Both aggregate the
same 10,000 nullable inputs. The second runs a predicate that keeps
every row before materialization. Compare with `control_bare_filtered`
for partial selections and `control_cte_filtered` for a self-join with
a residual condition and ordered output. For 64-bit extrema compare
`bool_filter_scan` (about 17% selected), `full_scan_wide_plain` (43%),
`control_wide_majority` (57%), `control_wide_nullable` (86%) and
`control_wide_all` (100%). The four bigint controls share their data.
The last reads a column with no missing values to exercise full batches.

For [UNION ALL](go-typed-execution.md#union-all-as-a-typed-relation),
`control_union_shared` combines two complete CTE reads before SUM.
`control_union_pair` adds two scalar sums on the same bounded fixture.
`control_union_limit` applies a set-level LIMIT covering all rows. Compare the three checksums at
equal iteration counts. `control_union_base` ends its first arm 16
rows into a block, while `control_union_aligned` stops at 9,984 rows.
`control_union_wide` widens one arm to bigint and gives the same
result as the base case. The `nested`, `text` and `decimal` variants
cover filtered three-arm grouping, shared nullable spans and fixed
decimal coefficient sums.

For [set-level ordering and slicing](go-typed-execution.md#set-level-order-by-limit-and-offset),
the `control_union_` cases `offset` and `slice` skip a partial block
and cross an arm boundary. Compare `order` with `base` to isolate
sorting a complete input before SUM. The `top` and `deep` cases
take ten positions after skipping three or 15,000. The `row_top` and
`row_full` cases include the cost of emitting rows to a cursor.
The `text_order` and `decimal_order` variants include key payload
charges on all rows even though the consumers see small windows.

For [ordered residual predicates](go-typed-execution.md#ordered-residual-predicates-on-typed-inputs),
`control_residual_abs` and `control_residual_native` sum the same
9,901 selected rows from a 10,000-row materialized CTE. Their
predicates agree on this bounded fixture. Replacing ABS with a comparison
in general could suppress an overflow. `control_residual_guard` skips
division by zero. `control_residual_shared` filters two references to
the same input independently. `control_residual_order` includes mixed
projection after a top ten. `control_residual_text` groups eight keys
after evaluating the length of nullable UTF-8 text. The
`control_residual_decimal` reader compares 16-byte decimal slots with
zero and sums the positive values.

For [materialized pipeline writes](go-typed-execution.md#writing-inline-pipelines-into-materialized-relations),
compare `full_scan_chainpipe_materialized` with `full_scan_chainpipe_group`
and `full_scan_textpipe_materialized` with `full_scan_textpipe_group`.
Each pair differs only in the middle CTE's materialization directive.
The numeric and text cases retain up to 38,000 and 63,000 rows
respectively. `control_pipeline_owned` and `control_pipeline_shared`
write 8,000 rows for one and two readers. `control_pipeline_abs`
exercises the ordered row path for an unsupported output expression.

For [filtered hash joins](go-typed-execution.md#filtered-base-inputs-to-resident-hash-joins),
`control_join_base` counts 40,000 matches across two 10,000-row tables.
`control_join_pushed`, `control_join_other` and `control_join_both`
filter the first table, second table and both respectively. The first
predicate keeps 4,950 rows and the second keeps 5,000. Compare the
first case with `control_join_ordered` to include an ordered top ten
and with `control_join_left` to include a residual ON condition and
unmatched rows. The fixtures match `control_cte_join`.

For [point bounds](go-typed-execution.md#point-bounds-and-dense-extrema),
`point_lookup_pk_miss` spreads probes across the tree and returns a row
about one time in ten. The `control_pk_gap` probes all miss in one gap
between two populated ranges. Compare with `pk_point_tiny` for a hit on
a single leaf and `control_pk_range` for a non-point scan.

For [resident DISTINCT](go-typed-execution.md#resident-select-distinct),
`mise run bench:go-distinct` times duplicate detection and position sorting
separately on the same 10,000 resident rows. SortAll and SortSurvivors
build and sort position vectors from prepared selection bitmaps containing
all rows and the 102 first occurrences respectively. The membership
benchmarks isolate fixed-width, text and mixed keys, unique integers
and the ordinary spill-capable set on prepared rows. The `control_distinct_*`
queries in `bench:go-controls` include the producer and result handling.
Compare `count` with `sort_count` to add ordering to the same deduplication,
and `order` with `group` to compare two ways of returning the same keys.
The `text`, `tuple` and `computed` controls use a common three-column CTE
and count the result to limit output overhead. They cover four text
keys, 408 integer/text pairs and 10,000 computed integers respectively.
Compare `tuple` with `group_tuple` to check the shared tuple encoder
on the equivalent GROUP BY query.

The [COUNT(DISTINCT) controls](go-typed-execution.md#resident-countdistinct)
use the same 10,000-row inputs. Compare `control_count_distinct_cte`
with `control_distinct_count` for two ways to count the same non-NULL
keys. The `base` and `dense` variants compare repeated and unique integer
keys. The `text` aggregate excludes NULL, so it counts three values
where the standalone text DISTINCT control counts four.

For [scalar membership readers](go-typed-execution.md#scalar-membership-readers),
`mise run bench:go-membership` measures the copy into a flat value
slice separately from probing prepared results. Both readers see
10,000 integer positions, every nineteenth one NULL. The first 32
positions supply the probes. The benchmark checks the answer and the
exact number of charged comparisons. The `control_member_*` queries
in `bench:go-controls` include the producer. Compare IN and equality
ANY on a single hit, a miss with NULL present and 32 mostly early hits.
For [repeated probes](go-typed-execution.md#repeated-probes), the
`miss` pair uses 128 outer rows against 101 distinct non-NULL keys
plus NULL. The `late` pair looks up keys 9801 through 9928 in a result
of 10,000 unique integers. These include the cost of building the set.
The ANY baseline already stopped at a match, isolating the benefit
of reuse from the new IN stopping rule.

The [window controls](go-typed-execution.md#window-ordering-and-intermediate-spools)
compare the same nullable 10,000-row input with and without ROW_NUMBER,
matching and different final orders, partitioning, and an already ordered
CTE against a primary-key prefix. The DISTINCT case exercises the blocking
spools on disk. All return ten rows. Keep the shared named window and
partition pushdown pair as controls for other window plans.

The [compact key controls](go-typed-execution.md#compact-sort-keys)
(`control_key_*`) normally order a materialized CTE of 10,000 rows and use
OFFSET 9990 to force the full sort with only ten output conversions.
Compare the nullable integer pair with the matching window control,
and include unique integers, wide signed values, floats and text with
a shared prefix. Keep small top-K and ordered-input controls alongside.
The [radix controls](go-typed-execution.md#radix-sorting-packed-keys)
extend this set to 512, 1,024 and 60,000 rows. Include reverse order,
a single distant outlier, and a top-K heap retaining 4,000 positions
to exercise the cases where byte passes can lose their advantage.
The [wide rank cases](go-typed-execution.md#bounded-scratch-for-wide-radix-keys)
(`control_key_wide_*`) cover the small-sort cutoff and both sides of
the fixed scratch capacity. Include repeated ranks, reverse order,
skew, a 60,000-row sort and multiple partitions larger than scratch.

The [Go executor audit](../../bench/go-row-materialization/results/2026-12-18/report.md)
includes paired timings, CPU and allocation profiles, a comparison-loop
experiment and counts of representation changes. Reproduce the pinned
study with `mise run experiment:go-executor-audit` and one of `compare`,
`profile` or `trace`. Each mode runs in an isolated build directory.

The `remaining` mode screens the Go scratch query suite for DISTINCT,
windows, Boolean columns, membership and potentially decimal SUMs. It
traces the candidates and adds controlled fixtures for missing cases.
Report the screen separately from the fixtures. A SQL match alone cannot
establish which path executed. Separate full rows, temporary scalar
values and retained vectors, and measure time without the probes.
Run `remaining-profile` separately for CPU and allocation profiles.
The [follow-up report](../../bench/go-row-materialization/results/2026-12-18/remaining.md)
lists the measured revision, counters and controls.

The [executor review after radix sorting](../../bench/go-row-materialization/results/2026-12-20/report.md)
reuses both sets of diagnostic fixtures. Run `review` for the paired
screen and current traces, `review-check` for longer controls and a
filtered hash join experiment in a private archive, and `review-profile`
for separate CPU and sampled allocation profiles. Keep the experimental
join results separate from measurements of the working core.

## Typed execution with resource limits

`mise run bench:typed-executor` measures the [typed execution port](go-typed-execution.md#proposed-transition-from-the-go-experiment)
on one shared file, with positive per-statement cost and query-memory
ceilings on every core. Keep the operator spill threshold separate from
the query-memory ceiling. Include matching resident and forced-spill
cases. Time prepared execution through cursor exhaustion. Exclude setup,
preparation, answer rendering and diagnostic instrumentation. Verify
ordered answers, row counts and statement charges across cores before
accepting timings. Record peak charged memory separately from process
memory. Compare each implementation to its own previous measurements.

## 14. Opt-in application workloads

`mise run bench:workloads` uses a separate generated corpus and the §6 runners.
The regular suite and dataset fingerprints stay independent. Run drivers serially
on one client, with §8 durable settings, warm caches and setup excluded. Report
end-to-end latency including driver calls and PostgreSQL socket round trips.
For example, `mise run bench:workloads all --scale medium --time-ms 100`
uses the §3 budget for each repeatable read on each driver. Per-process
timeouts apply separately and include setup and warmup.

* **pgbench-derived** select-only, simple update and full transaction. Scale S
  means 100,000 S accounts, 10 S tellers and S branches. Use compact integer
  rows, zero starting balances and a history sequence in place of wall time.
  A scratch database starts each case from the same state. The transaction kind
  draws one parameter vector per iteration. Each ordered `step` binds its
  one-based `args` from that vector to a separately prepared statement.
  `query = true` consumes and checksums returned rows. Time BEGIN through COMMIT,
  including the balance read. Outside timing require `verify_sql` to return 1
  for the committed history count and balance checks, including warmups.
* **NYC yellow taxi** uses the 2023 NYC Open Data CSV in a recorded order,
  plus the TLC zone lookup. Import all 19 fields. Store wall times as ISO
  text, derive elapsed seconds without time-zone conversion, and use exact
  hundredths for miles and dollars. Empty numeric fields stay NULL. Compare
  sums and counts instead of engine-specific means. Cover range selectivity,
  route skew, pickup and drop-off joins, window ranking, correlated aggregates
  and data quality. A synthetic CSV pair exercises the same loader offline.
  Run with and without secondary indexes on request.
* **Issue tracker** generates a deterministic 13-table graph. Version the
  generation rules, fix the seed and reference date, and stream tables in
  stable key order. Model popular projects, prolific contributors, varying
  thread lengths, label combinations, dependencies, team membership and
  activity correlated with age and priority. Check open through dashboard,
  keyset pagination, detail, search, project statistics and reports.
  Time durable creation, comments, bulk import and reads during a pending
  edit on independent scratch tables. A second session opens after the
  prepared writes and before COMMIT. Its aggregate must see exactly the
  previous commits, including warmups. Include this read in the timing.
  This fixed interleaving does not measure parallel throughput.

### 14.1 Application regression checks

The `indexed_max_customer` query exercises the last non-NULL entry of the
million-row customer index. The application suite pairs it with the correlated
two-column case in `taxi_peak_fares`, repeated small dimension joins in
`taxi_boroughs` and `taxi_destinations`, variable-width selection in
`taxi_expensive` and the two spellings of the issue tracker team report.

Keep the eight-relation aggregate in both flat and CTE forms. Check their
answers for equality and measure both first and repeated executions so an
expensive search on every execution is visible. The standard
`join_nway_cte_8` case isolates this cost on a four-row chain at the DP cap.
Include a second multiway
join with redundant equality edges, selective predicates and MIN aggregates,
a wider many-to-many join, and correlated existence and scalar subqueries.
Two six-table CTEs cover alternate directions of a dependency and an
author/team membership match with a two-column join condition.
Capture untimed plans separately and fail incomplete comparisons. Preserve
timeouts and failures in the run directory. Never gate on elapsed time.

The default smoke comparison runs every case against pinned PostgreSQL
answers with no external data. Larger runs require explicit scale selection
or the named suite's default. Only a separate fetch task contacts NYC.
Cache inputs outside Git. Record source and normalized hashes, generator
settings, SQL, sample schedule and revision with each run. Reject comparisons
with different workloads. A leading equals sign distinguishes present text
from NULL in normalized CSV. Each loader verifies the row count and digest.

### Secondary-index reads

Compare `secondary_pk_order_covered` and `secondary_pk_order_fetch`
with `--limited`. Each binding fixes the entire secondary key. The 128
matching entries are already in primary-key order. Both queries skip
three entries and return five identical values, one from the key suffix
and the other from an unindexed copy. Check for eight reads, no Sort and
equal answer checksums. Use `secondary_lookup` for an unbounded output
window and `secondary_covered_range` as a control where different customer
keys can interleave in primary-key order.

To separate a missing statistic from an ordering problem, profile the
same bindings on a private copy of `large` after `ANALYZE orders (customer_id)`.
Keep the original dataset as the control. Compare the estimated and observed
scan rows for each binding, then check the presence of Sort separately.
The equality proof works with either set of estimates. For a small-table
control, use the 20 rows in `query/index_scan.test` with the same equality
before and after `ANALYZE t (v)`. Compare a repeated key with unique values
and a single value shared by every row.

Compare `secondary_count_range`, `secondary_covered_range` and `index_range`
with `--limited` to separate counting leaf entries, reconstructing indexed
values and fetching the order amount from the table. The three cases use the
same customer distribution and parameter seed.

`secondary_amount_range` sums the unindexed amount over the same inclusive
bounds as `index_range`. It isolates table reads from sorting and sending
hundreds of result rows. Pair it with `secondary_update` and
`secondary_pointset_delete` for random edits and `delete_rollback_serial`
for repeated edits of the same leaf.

`secondary_amount_lookup` applies the same aggregate to a single customer
with the seed of `secondary_lookup`. Compare it with `secondary_amount_range`
to separate short equality probes from a fold spanning many index entries.

Run `full_scan_payload_topk` with `--limited` to exercise a nullable integer
ranking key, an integer tie-break and projected text. The application case
`taxi_expensive` uses the same shape on real trips. Both keep query memory
accounting active so a regression to sorting every projected row is visible.

Compare `delete_range_rollback` with `delete_indexed_runs_rollback`. The latter
keeps every 128th id and maintains an index on a monotone non-key column, so
both trees encounter short runs with surviving rows between them. It uses
the same range parameters, table size and rollback boundary.

### Diagnostic plan comparisons

`mise run bench:plans` compares ordinary preparation, exact replay and an
edited [plan request](plan-replay.md) sequentially across the three cores.
The default cases hold SQL and setup fixed while varying a two-way join
method and the driver of a nine-way join. The optional
`join_selective_continuation_9` case keeps the driver and delays the
sparse hash join until the end of the chain. The optional `join_sparse_probes`
case compares probing a filtered secondary index first with probing a dense
primary key first, on the same 100 outer keys. The optional `issues_release`
case uses the indexed medium issue tracker and fixes all ten accesses.
Three opt-in controls share that edited plan and vary only the release
query's WHERE clause. Use explicit organization-local ranges for all three.
`issues_release_light` and `issues_release_dense` contrast the same label
and release in organizations with different numbers of assignments and
labels per issue. `issues_release_rare` changes only the label in the dense
case. Compare each with its own ordinary plan, verify its own answer and
record the intermediate row counts. Keep the original SQL and the ordinary
workload case list unchanged.
Fixtures are in `bench/corpus/plan-requests.toml`. The runner supports
these parameter-free, integer-output queries. Save the statement, setup
or dataset fingerprint, limits, choices, source revision and raw results
under the ignored benchmark results directory.

Require identical answers for every variant. Check complete profiles
(including estimates, actual costs and cardinalities) and decisions across
cores for each variant. Also require an exact match between ordinary
planning and exact replay. Reject unsatisfied edits. `--smoke` stops there.
Otherwise, with capture off and statement, lifetime and memory limits on,
measure fresh preparation plus execution and execution on a reused statement.
Check row counts and charges on each drain. Alternate phase order, discard
the first pair, then report medians over three pairs with a default target
of 100 ms per phase, shortened if necessary to stay within the session budget.
Report preparation separately. Estimate planning overhead per pair by
subtracting preparation and reuse time from first-use time. This residual
includes cache construction and other first-use costs and can be noisy.

### Native cursor instrumentation overhead

Use `mise run bench:instrumentation` with the standard large and GIN datasets. Compare the
ordinary drain, reading cursor statistics once, capturing execution paths alone,
capturing the selected plan with inclusive costs and actual cardinalities, and
capturing both diagnostics. Measure `EXPLAIN (ANALYZE, VERBOSE)`
separately with its own checksum because the statement returns a plan. Compare
the complete profile rows across cores. Keep the statement, lifetime and query
memory limits on in all modes.
Rotate order, use identical prepared SQL and seeds, check the results and compare
median time per execution within each core. Include a point lookup to expose fixed
overhead, a bounded index join to check early exit, a repeated LATERAL body
to check invocation accounting and a filtered aggregate to catch accidental
loss of vectorization. The two computed-key CTE controls and the three
floating-point CTE controls must keep all 100,000 inputs on the typed
grouping path. Outside the timed passes, retain the native operator
profiles for the verification bindings. Compare plans, estimates, costs and
actual counts across the three cores. A checksum of the returned query
rows alone cannot detect a missing or misattributed operator.

Only in the untimed read probes for stats, paths and combined capture, append
an array of observations to the usual `[case, nodes]` record. Each execution
contributes `[actual_rows, actual_cost, paths]`, with entries
`[path, calls, rows, materialized_rows, decoded_bytes]` as in
[native execution paths](api.md#native-execution-paths). Compare the totals
even when a plan is absent. Validate labels and counters and compare paths
with and without plan capture on the same core. Compare the combined plan
against plain plan capture across all cores. Never time rendering, serialization
or cross-core validation.

`mise run bench:instrumentation --verify-only` runs the same untimed checks
and writes `profiles/paths.tsv`, one row per core, case, verification binding
and physical path. A two-byte integer control requires a packed reduction on
100,000 values, 200,000 encoded payload bytes and zero materialized input
rows. Also require 1,000 hash probes and an ordered index join stopping after
ten outer rows in the corresponding controls.

The indexed overlap control must use a covering scan with zero
materialized input rows. The mixed cardinality control must reduce all 200,000 packed array
lengths with zero materialized input rows. Include `control_win_spool`
in the cross-core comparison so a misplaced final sort charge cannot
hide behind identical statement totals.

For `group_by_agg` and `group_by_agg_multi_key`, require one million
inputs to direct packed or typed grouping without scratch rows. The
large fixture uses four bytes per value in these integer columns. Decode
`amount` once for the quotient and sum, plus `customer_id` once for the
two-key query. The separate `full_scan_egroup_shared` benchmark exercises
a selective scan with signed division, NULL buckets and a nullable sum.

The conditional grouping controls require direct packed or typed grouping
over 100,000 input rows with no materialized input rows or group fallback.
`full_scan_egroup_case` guards a variable divisor. `control_pkeys_case`
tests the condition on a different column and sorts groups after HAVING.
`full_scan_egroup_case_pair` filters first and uses the second key's
nullable divisor as a summand. Check the logical costs and cardinalities
independently of physical decoder counts.

Pair `control_pkeys_case` with `control_pkeys_case_analyzed` to measure
the [conditional group estimate](estimator.md#74-conditional-integer-keys-and-correlated-having).
Both use the same rows and query. The second runs `ANALYZE` on the two
input columns during setup. Compare estimated and actual rows **at the
aggregate**, before the final limit obscures the difference. Each query
creates 16,385 groups. The NULL group fails HAVING, leaving 16,384 to sort.
