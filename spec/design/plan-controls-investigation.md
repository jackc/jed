# Plan control and statement reuse

Status — rationale. [Diagnostic plan replay v1](plan-replay.md) implements
the root access and join controls through the host API. The wider options for
storage, preference mode and automatic preparation remain proposals.

## What a benchmark needs to prove

Two questions require different experiments.

* **Did the planner choose well?** Hold the engine, statement, bindings, snapshot
  and limits fixed. Compare its choice against other legal plans. Record both
  estimated and metered cost. Compare elapsed time separately on Go and Rust.
* **Did execution get faster?** Hold the physical choices fixed across builds.
  Time the same execution with plan capture off. Separately check the plan,
  results and operator profile with capture on.

The release query is a useful example. It has ten inputs. We could test a
milestone-first plan, then change just the access on issues, leaving the
rest of the join order alone. The filtered equality benchmark needs a different
control. Keep both scans and their orientation, change hash to ordinary nested
loop, and measure the same 52 matches. A global switch such as “disable hash”
can also change join order and index selection. That makes it hard to attribute
the difference. An expression such as `id + 0` is an unreliable way to request
a plan because the optimizer may prove it equivalent to the original key.

For either experiment report prepare and first execution, steady-state reuse,
and the cost of validating the requested plan. Compare the first execution
of a constrained plan with natural planning separately from execution.
Constraining search can itself save planning time. Vary the bindings and the
size of the data. A plan that wins for a rare value can lose for a common one.

## Options and precedents

| Mechanism | Good use | Limitation for Jed |
|---|---|---|
| Session optimizer switches | Find whether a class of alternatives matters | Affect unrelated statements and joins. Add session state to cache validity. |
| Hints embedded in SQL | Carry advice through a driver with no API change | Change benchmark text, complicate comments and statement identity, and give the SQL author control of the experiment. |
| Per-execution constraints supplied by the host | Replay specific choices and test one alternative | Require stable names, explicit enforcement and validation. |
| Editable executable plans | Direct access to physical operators | Expose internal bindings, access proofs, memory rules and cost checkpoints to callers. |
| Stored plans or advice | Stabilize an operational workaround across restarts | Require ownership, invalidation, upgrades, review and removal. |

[PostgreSQL 19’s pg_plan_advice module](https://www.postgresql.org/docs/19/pgplanadvice.html)
can describe planner decisions, accept edited advice and report individual
matches. Partial matches are possible. [SQLite’s INDEXED BY](https://www.sqlite.org/lang_indexedby.html)
shows the value of a hard requirement that fails when unavailable.
[SQL Server Query Store](https://learn.microsoft.com/en-us/sql/relational-databases/system-stored-procedures/sp-query-store-force-plan-transact-sql?view=sql-server-ver17)
demonstrates operational fallback when forcing fails and the need to monitor
whether a reproduced plan still performs well.

## Suggested first experiment

Add a shared, versioned **plan request** to the diagnostic runners. Use the
same representation for recording a selected plan and for requesting one.
Keep it outside the SQL and scoped to one statement. Begin with read-only
base-table SELECTs. Test both two-way and left-deep multiway joins.

1. Capture the planner’s decisions structurally. Identify a source by query
   block and original FROM occurrence, with an alias for display. Distinguish
   self-joins and opaque subqueries. Use source identities, never offsets in
   an EXPLAIN string or positions in the winning tree.
2. Allow a driver, an ordered prefix or the whole order. For each addition
   allow the method, including the build side for hashing and the inner access
   for an index probe. Identify scan and index choices, including direction
   and which predicates supply bounds when an index admits several choices.
   Distinguish an omitted decision from an explicit full scan.
3. Resolve SQL and bindings normally. Enumerate the requested choices **before**
   cost and heuristic pruning. A valid forced order may lose at the first greedy
   step or disappear from the DP frontier. For a complete order walk just the
   specified steps. For a prefix let the normal search finish from it.
4. Keep all correctness checks in the planner. A proof of partial-index
   eligibility, key types and collation, legal correlations, null preservation,
   ordering, predicate safety and the dependency of a probe on earlier inputs
   must still hold. Recompute estimates and charges. A request cannot supply
   expressions, memory addresses, index bounds, row counts, costs or executable
   code. Bound request size and validation effort independently of execution
   limits.
5. In strict mode, check the final choices before executing. Fail with the
   unsatisfied decision and reason. A replay with a missing index or unsupported
   choice must never produce a mislabeled timing. Return the resulting
   choices alongside the native profile. A full replay must cover every
   **supported** decision, and report any uncovered operator. Join choices
   alone cannot pin a sort, aggregate, spill, SIMD kernel or physical I/O.
6. Run the normal executor with both cost limits, memory accounting and
   cancellation. Never disable optimized kernels for capture or replay. Treat
   the request as a deterministic input. Identical requests and planning
   inputs must give identical decisions and charges on every core. An
   alternative may change the observed cost, the order of ties, error
   visitation or the point where a limit stops work.

A benchmark can save its baseline request as a small fixture. Include a
format version, statement identity, parameter types, expected source and index
definitions, bindings or generator seed, and dataset fingerprint. Record
the resulting plan and costs separately. Reject incompatible fixtures.
Test round trips, edits, impossible combinations, changed catalogs, duplicate
aliases in different blocks, parameter changes and guardrail failures across
cores. Use ordered comparisons with total tie breaks, or compare multisets
where order is unspecified. Keep cold planning and warm execution separate.

## Application use and storage

If diagnostics prove reliable, expose an immutable description and a way
to derive a new request from it. A host could inspect a plan with bindings
under the current snapshot, adjust one choice and execute it on the same
snapshot. Prepared statements in Jed can outlive a session. Binding a mutable
physical plan at parse time would lose that property.

For an application, make strict enforcement explicit. A separate preference
mode could discard the whole request and choose normally when it cannot be
honored, reporting the reason before any effects. Never retry a statement
after it starts. Cache entries for normal, strict and preferred execution
must stay distinct. A plan that succeeded once needs revalidation after
schema or binding changes. Stale advice and slow but valid advice need
different handling.

Store advice in application configuration or benchmark manifests first.
There is no universally optimal plan to save. Persisting executable plans
inside a database would couple file compatibility to the optimizer. Automatically
recording the fastest observed plan would also make future plan choice and
resource accounting depend on host timings. A later database-managed registry
would need explicit opt-in, stable statement and schema identity, parameter
scope, evolution rules and a way to inspect and remove entries. Ordinary reads
should never need a writer just to learn plans.

## Automatic preparation is independent

[pgx](https://pkg.go.dev/github.com/jackc/pgx/v5#QueryExecMode) makes automatic
statement reuse the default. Jed already has the machinery for explicit
prepared statements, including parameter-sensitive plans and invalidation.
See [the API](api.md) and [estimator §6](estimator.md#6-parameters-literals-and-prepared-plan-caching).

Test a small, byte- and entry-bounded session cache for repeated exact SQL,
reusing the existing prepared-statement machinery. Avoid retaining large
one-off literals or bound results. Keep explicit preparation for known hot
statements, predictable retention and diagnostics. A hit must behave exactly
like fresh planning for the current values, relation revisions, temp names,
session context, authorization and request. Eviction can change elapsed time
only. Measure one-shot churn, repeated text, varying parameters, invalidation
after writes and total retained memory before choosing a default.

### Bounded reuse pilot

`mise run bench:reuse` runs six traces through the public APIs with cost
limits. A per-session LRU holds up to 16 prepared statements and 4 KiB of
SQL keys. Prepare on the first call, bypass retention for oversized text,
and rely on ordinary prepared execution to revalidate. The same statement
is reused across an UPDATE, index creation, ANALYZE and index removal.
Every answer and statement cost matched the direct call across three passes
on all three cores.

On the initial run, the ratio of median direct time to cached time for
1,024 calls was as follows. These are observations, not acceptance thresholds.

| Trace | Go | Rust | TypeScript |
| --- | ---: | ---: | ---: |
| Parameterized point lookup | 6.44× | 3.30× | 3.26× |
| Parameterized four-table join | 13.77× | 9.65× | 4.60× |
| Three joins per unique lookup | 7.39× | 6.90× | 2.54× |
| Unique SQL on every call | 1.02× | 0.97× | 0.97× |

The short byte-pressure trace had no hits and took 2–10% longer. These
measurements support pursuing bounded reuse for repeated calls. Keep it
experimental until the byte budget includes parsed and planned state,
and test how admitting only repeated text affects hot entries amid churn.
The pilot holds the trace in memory in both modes. It measures key bytes
and entry counts, so it cannot establish a production heap bound. Keep
explicit preparation and the ordinary session defaults unchanged.
