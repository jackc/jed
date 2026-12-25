# Multicolumn statistics for filtered joins

Status — investigation at `a7c062440`. The experiments used the indexed medium
[issue tracker](../../bench/workloads/issues/queries.toml) and the original
`issues_release` query with resource limits enabled. [ANALYZE](statistics.md)
and the database format are unchanged.

## What the planner needs

The filter on organization and label name selects one of 2,500 labels. Every
pair occurs once. The independent estimate already gets the row count right.
The missing fact is *which* label survived. Its ID is 1, and the existing
most-common-value list on `issue_labels.label_id` records 104 links for that
ID. The planner expects 10. A joint distinct count alone cannot recover the ID.

The other errors cross table boundaries. All ten projects in the organization
match the team's organization filter, where the planner predicts four. Ten
milestones lead to 67 issues, correctly estimated, but the assignment filter
retains 27 rows against an estimate of one. The same number of issues can
produce very different numbers of assignment and label pairs.

## What ANALYZE can collect cheaply

For a complete sample of at most 4,096 rows, the prototype retained each
filter column's dictionary ranks by original sample ordinal. Zero represented
NULL. Both label dictionaries fit in the existing 100 common values. The
integer primary key was verified dense and recoverable from the ordinal.
Collection reused the existing column passes.

The two label vectors took 5,000 bytes and agreed across cores. Across 36
alternating pairs per core, median added collection time was about 1% in Go,
4% in Rust and 4% in TypeScript. This measured warm ANALYZE in a rolled-back
transaction, excluding persistence, reopening and general planner lookup.
The prototype charged one additional statistics unit per byte. Extending
the Go trial through projects and teams took 6,700 bytes in total. Extending
it through seven tables took 183,200 bytes and preserved enough information
to reconstruct parts of the source rows.

Coverage matters. At medium scale the top 100 link frequencies include every
bug and urgent label. At large and XL they can cover at most 10% and 1% of
those IDs. Summing estimates for ten selected milestones also did worse than
the existing population estimate. A separate simulation sampled the same
issue IDs across tables. At a quarter sample, 137 of 150 organization and
release combinations had a final join estimate within a factor of two.
At an eighth, eight nonempty combinations had no matches in the sample.

## Test search and estimation separately

Injecting the correct link frequency in the planner switched the winner
from labels to organizations. [Replaying](plan-replay.md) that choice on
the three unmodified cores made execution 44–51% slower. Correcting team
overlap as well still chose organizations. Trying all ten starts with the
original estimates chose teams and increased metered work by 31%.

Starting with milestones, issues, assignments, issue labels and labels
reduced metered work from 14,210 to 11,766 units. The fully specified
[replay fixture](../../bench/corpus/plan-requests.toml) spent 11,741 units
and ran 18–19% faster on Go and Rust. The first two inputs alone cost
3,544 estimated units, already above the 3,258 estimate for the entire
labels-first plan. Additional search cannot make that prefix win at those
prices.

The [bounded continuation](estimator.md#103-larger-islands) addresses a
different failure, a sparse input deferred behind unfiltered lookups.
Preserving cheap filtered steps matters here. Moving assignments ahead
of the filtered milestone lookup reduced the estimate to 3,204 but
increased actual cost to 14,793. A separate experimental probe from
issue labels directly to assignments through their shared issue ID helped
the original query but increased work in 125 of 150 Go variants across
50 organizations and three label names. The planner retains the original
join predicates and probe inventory.

If persisted groups prove useful, start with explicitly selected, size-capped
small dimensions. Require aligned facts from one snapshot, full dictionary
coverage and verified key mapping. Fall back for stale or incomplete facts.
Account for access permissions, memory, charge, invalidation and file-format
compatibility. Wider coordinated samples need bounds on both keys and rows
per key. A sample miss cannot prove an empty join.
