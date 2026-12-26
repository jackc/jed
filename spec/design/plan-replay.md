# Diagnostic plan capture and replay

Status — v1. See [the investigation](plan-controls-investigation.md) for rationale.
This host diagnostic controls the root SELECT's physical accesses and left-deep
joins. SQL syntax, persistent storage, execution kernels and default plan
selection stay unchanged. It is intentionally possible to request a slow plan.

## API and scope

With native plan capture enabled, `Rows` execution statistics include
`plan_choices` (Go `PlanChoices`, TypeScript `planChoices`). This immutable
snapshot or caller-owned copy is empty when capture is off or the shape is
unsupported. Otherwise it is a complete v1 request. It describes the selected
physical decisions even before the cursor is drained. Native operator profiles
still describe the rest of the plan including sort, aggregation and nested
queries. These decisions, spill and vectorization remain outside v1.

On a session, `prepare_with_plan(sql, request)` (Go `PrepareWithPlan`, TypeScript
`prepareStatementWithPlan` in the synchronous core) returns a regular standalone
prepared statement. The public TypeScript worker API offers `session.prepareWithPlan`
with the usual worker-scoped handle and transport limits. When a reply
cannot fit both profile and choices, omit choices first.
Parse SQL as usual. Require a single top-level read SELECT, rejecting writes
(including sequence mutation), WITH, EXPLAIN, set operations and VALUES at
prepare. Snapshot the request, independent of later caller edits, and give
each prepared statement its own cache. No session switch or ambient request
may affect another query or a nested SELECT.

After resolution support one through 64 non-lateral base-table occurrences
and only INNER/CROSS join edges in the root. A self-join counts each occurrence.
Reject FROM-less scans, derived inputs (including expanded views), SRFs, CTE
inputs, outer joins, GiST nearest-neighbor and single MIN/MAX endpoint
shortcuts. Nested scalar subqueries plan normally. The limits below apply
symmetrically to capture and requests.

An automatic [grouping before joins](planner.md#costed-grouping-before-primary-key-joins)
plan introduces a derived source and therefore has no v1 capture. An explicit
request on the original base tables bypasses that alternative and still
enforces the requested access paths and join order.

## Format

An array of NUL-free UTF-8 strings totaling at most 16,384 bytes. First element
`v1`, then one to 64 decisions, in physical order. Split each decision on
the **first two** ASCII spaces. Preserve all remaining bytes, including
spaces in quoted index names. No trimming, locale conversion or SQL parsing.

    ["v1", "2 scan full", "1 inl btree:customer_by_region"]
    ["v1", "1 * *", "3 hash full"]

* First field is a distinct authored FROM ordinal, one-based canonical ASCII
  decimal 1 through 64. The first decision chooses the driver. Ending early
  leaves the suffix to normal planning.
* Second field is the method. The driver uses `scan` or `reverse` (reverse
  storage or secondary index walk for single-table order). Subsequent entries use `nested`,
  `hash` (build the appended input) or `inl` (index nested loop).
  Two inputs use the joint ON and WHERE inventory. With three or more,
  capture the specific probe inventory as `inl@1` through `inl@63`
  (one-based authored JOIN ordinal) or `inl@where`. In a request bare
  `inl` accepts any such probe.
* Third field is the exact canonical access identity from the candidate
  inventory. Use `full`, `pk`, `pk_interval`, or `btree:`, `gin:`, `gist:`,
  `index_interval:` followed by the nonempty exact catalog index name.
  Order-only B-tree walks use the B-tree identity. A constraint selects
  the legal candidate in today's inventory. All ranges and proofs are
  derived again from the statement and current catalog.
* Either method or access may independently be `*`, leaving that choice
  to the optimizer. Captures contain no wildcards.

## Enforcement

Use SQLSTATE 22023 with message `invalid plan request` for malformed
requests at prepare (version, encoding, limits, field syntax, duplicates).
Validate method and access vocabulary there. Position, combination, order
length relative to the query and availability are checked at physical
planning. Unsupported statements or resolved shapes fail with 0A000,
`plan replay requires a supported base-table SELECT`. For an unavailable
choice fail with 22023, `plan request unavailable at step N` (one-based
physical position of first unsatisfied decision). Preserve ordinary SQL
errors and transaction failure rules. No fallback, retry or query execution
on rejection.

Constrain ordinary legal candidates *before* cost pruning. In a single-table
pipeline or two-table competition score the matching candidates using normal
tie rules. For N-way search restrict the driver and each requested extension
before DP frontier insertion or greedy selection. A requested step can be
disconnected even when another relation is connected. Keep normal ON
ownership, index implication, filtering and hash safety gates. Use the
normal DP or greedy threshold for the original island and resume normal
search for omitted steps. Check the final selection against every requested
field before execution, including with capture off. Never execute scratch
state left by an empty search. Revalidate on replanning under the ordinary
prepared statement invalidation and parameter sensitivity rules. For a parameterized request, use the first typing probe only for metadata.
Choose physical accesses after binding and use the ordinary custom-plan
memo. A provisional generic inventory can lack an eligible access.

Use the ordinary executor, authorization, cancellation, memory accounting,
statement and session cost limits. Each alternative incurs its own metered
work. Identical inputs including the request must produce identical decisions
and charges across cores. Different requests can change unordered results,
tie order, error visitation and when a budget stops work. A capture does
not identify the SQL, bindings, schema or data. For comparisons hold these
fixed and verify the resulting profile and answers separately.
