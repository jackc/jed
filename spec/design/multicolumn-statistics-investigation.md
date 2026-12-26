# Multicolumn statistics for filtered joins

Status — investigation at `a7c062440` and `cb8bea53a`. The experiments used the
indexed medium [issue tracker](../../bench/workloads/issues/queries.toml)
with resource limits enabled. Keep [ANALYZE](statistics.md) and the database
format unchanged. The small dimension facts are inexpensive to collect but
give worse plan choices in the distribution tests below.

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

## Distribution controls

Use the [diagnostic replay cases](benchmarks.md#diagnostic-plan-comparisons)
to compare the ordinary plan and the same milestone-first edit across cores.

```sh
mise run bench:plans --filter issues_release,issues_release_light,issues_release_dense,issues_release_rare
```

The light and dense controls each select ten milestones and 67 issues.
Joining assignments and then labels expands those issues to 27 then 54
rows in the light case, 79 then 393 in the dense case. The rare case keeps
the dense organization and changes the label, reducing the labels-first
path from 96 links to ten. The milestone edit wins on the light case and
loses on both dense cases. These differences survive identical estimates
of the number of issues. The aggregate hides repeated tickets.

A second collection trial used one byte per row for each of five columns.
Four used complete dictionary ranks. Project team IDs fit directly in a
positive byte on this fixture. Compressing each vector with the existing
LZ4 codec when smaller reduced 6,200 bytes to 1,087 in all three cores.
Shuffling rows within tables eliminated the savings in the Go check.
Median paired collection overhead for the three tables was about 1.5% in
Go, 3.4% in Rust and 6.3% in TypeScript. These measurements still exclude
catalog storage and commit.

A Go planner experiment used the collected ranks and the link frequency
list on 450 local ranges (50 organizations × three releases × three labels).
Correcting the label frequency and project–team overlap reduced the median
fold error of the selected plan's estimated cost from 3.68 to 1.89, yet
increased total metered cost by 98%. The corrections raised the cost of
labels-first plans while leaving later work on competing paths underpriced.
On the original query the lookup took about 3 µs. The higher score also
kept more of the competing walk alive, raising search time by about 320 µs.

An offline test supplied coordinated issue samples to the estimator for
two known index-probe orders with a common suffix. It scaled conditional
assignment and link counts from the same sampled keys across tables.
At a quarter sample 75 choices improved, four worsened and 51 lacked a
sample on one side and kept the original plan. Total metered work fell
3.56%. Choosing the cheaper of those two orders for every case would save
3.74%. This comparison excludes discovering the orders, collecting the
sample and consulting it during planning. Defer persistence until other
workloads justify these costs.

Any future groups need aligned facts from one snapshot, verified key
mapping, bounded storage and fallback for stale or incomplete coverage.
Account for access permissions, memory, charge, invalidation and the file
format. A binding that selects a particular join key must distinguish
equal-frequency values in the [prepared plan cache](estimator.md#61-parameter-sensitive-plans).
Coordinated samples need bounds on both keys and rows per key. A sample
miss cannot prove an empty join.
