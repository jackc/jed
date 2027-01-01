# Ruby experiment refresh, December 31, 2026

This refresh targets `3387b062dd85138cbaa0f6be03ea81fb5683c75d` (format v95).
The [December 12 report](PARITY_UPDATE_2026-12-12.md) describes the earlier
baseline, `d2ba131fb` (format v91). Master has 387 commits between the two. The
experiment now runs on Ruby 4.1.0. It remains opt-in and is not a supported core.

The port was made in two steps, first to `7e5717681` and then to `3387b062d`.
This report describes the branch at `76adf70a6`. The corpus there has 1,278 files:
1,061 at the old baseline, 174 added on master, and 43 added by this work.

The [optimization report](OPTIMIZATION_REPORT_2026-12-31.md) has the speed work,
with its figures. [Runtime instructions](../../bench/ruby-native/RUNTIMES.md)
say how Ruby 4.1.0 was built with both JITs.

## What was ported

**Cost and limits**

- There is one meter (`meter.rb`). It subtracts charges that cannot go below
  zero, and tests the ceilings separately.
- The new units are charged: `row_write`, `state_entry`, `order_work`,
  `nested_pair`, `index_cover`, `value_block`, `cte_scan_row`, and hash work by
  4-byte block.
- Query memory follows [memory.md](../../spec/design/memory.md) for each lane,
  also in statements that spill.

**File format**

- v92 adds defaults for array and range columns. v93 adds gaps in GIN postings
  and routing keys. v94 stores value lengths as varints. v95 sizes GiST nodes by
  the page.
- Trees are edited while a statement runs. A commit writes only the changed paths.

**Storage and host API**

- In-memory databases list the pages that each commit orphans and use them again.
- `db.backup` copies a database that is in use, page for page or compacted.
- Commits may wait for a shared barrier (`commit_durability`, `durable_version`,
  `wait_durable`, `flush`).
- A writer waits at the gate for at most `lock_timeout_ms`.
- A host can set the default collation and list what is loaded.

**SQL**

- Escape strings, `FETCH`, the `TRIM` forms, Boolean tests and bitwise operators.
- `TRUNCATE`, `UPDATE ... FROM`, `DELETE ... USING`, old and new row versions in
  `RETURNING`, lists in `DROP INDEX`, and `GROUPING SETS` inside each other.
- Container and domain defaults are kept as expressions. Type modifiers may be
  lists. `generate_series` has all its overloads.
- Host values bound to a session replace session variables.
- Foreign-key actions run as nested mutations, in the order of their names.
- Each row goes through a whole `ALTER TABLE` before the next one does.
- Errors carry the positions, details and hints that the other cores report.

**Planner**

- One `QueryPlanner` chooses each plan, with the shared estimates, join search,
  grouping before a join, existence joins and inline pipelines.
- A session can capture a plan, its physical paths and its counts, and can request
  a plan.
- Every read, write and `EXPLAIN ANALYZE` runs the selected plan. The older
  executors and their estimators are removed.

**The last part of the span**

- Existence joins that compare more than the key.
- Aggregates with a `FILTER` that hold no input.
- Folds and projections over a range of an index.
- Host functions inside folds.

## What the compiled lanes cover

The [design](../../spec/design/ruby-runtime-compilation.md) is the reference. Before
this refresh, generated methods ran one row at a time over plain integers, Booleans
and C text. They remain for blocks that the new tier does not take.

The new tier runs programs over typed columns, 256 rows at a time. It serves memory
and file databases, with and without a cost ceiling, a query-memory limit or
`work_mem`. It covers:

- filters, projections, whole-table folds and grouped folds over one table;
- sorts, `DISTINCT`, windows, grouping sets and ordered aggregates;
- joins, with their folds, groups, sorts and projections;
- `IN`, `EXISTS` and scalar subqueries in a filter, and most correlated subqueries;
- derived tables, CTEs and set operations;
- ranges of an index.

An expression without a compiled form is evaluated by the evaluator inside the
program. A run that meets an error or a limit is given back, and the row lanes run it.
They decide which error is reported.

Reads by key take neither a Fiber nor the general executor. Kept plans serve other
parameter values and other pages.

## Serious defects that were found and fixed

These were defects of the Ruby core. Some had been there since earlier refreshes,
others came with this work and were found before it ended. Most were found by
comparison with Go, by random queries, or by review. Many passed the corpus as it was.

**Lost or damaged data**

- Compaction, a compacted backup and other rewrites of a file lost large text
  values. They did not copy the overflow pages that a dictionary leaf points to.
  The defect came with the refresh of November 12 (format v52). Four rows and one
  `compact` are enough to show it. `integrity_check` reports such a file, so a file
  that an older Ruby revision has compacted should be checked. (`2f352e063`)
- A commit after a fold of the remap list could store a root page that had been
  freed. (`ee7a6ee87`)
- `ALTER TABLE ... ADD COLUMN IF NOT EXISTS` with a later `DROP ... CASCADE` in the same
  statement could drop another column and its data. (`bbd842032`)
- With `synchronous: :off`, the commit after a compaction or a rekey could put a
  live page on the free list. The file then did not open. (`ed5ddb93e`)
- A page-identical backup of an encrypted file could hold old page tags and not
  open. (`071b32262`)
- An index whose function was replaced could be stored without its entries.
  (`083d25352`, `597b0fb97`)

**Files that differed from the other cores**

- A new type for a virtual column rebuilt every index of its table. (`ba89652f2`)
- Indexes on text expressions such as `s || 'x'` or `c COLLATE "unicode"` were
  stored in byte order, and a partial index took its members by the collation of a
  query. (`118a14a7a`, `b831ec795`)
- `ALTER TABLE t DROP v CASCADE, ADD v i32 UNIQUE` named the new index `t_v_key1`.
  Using the name of a dropped index again raised a false `42P07`. (`e5b580163`)

**Wrong rows**

- In a file database with long text, a join under `SELECT *` with a condition left for
  `WHERE` could return no rows. (`f90eb9b27`)
- A prepared `'today'` in `COALESCE`, `CASE` and similar sites kept the day of the first
  plan. (`052b6fde3`)
- A write after the `WITH` of a subquery ran from inside a `SELECT`. It is `42601` now.
  (`6b70da9e7`)
- Joins of three or more tables left out an `ON` condition in some orders.
  (`d6141f8d3`)
- A join whose matches were as many as the rows of a leaf returned that leaf's rows.
  (`83ab3e1db`, `c142501be`)
- A join that probed past the end of a table used the last batch again.
  (`49a6940ef`)
- A kept plan over a partial index was used for values that the index does not hold.
  (`32a35c94e`)
- The two programs of a block could take different inputs. (`e8071e1ef`)
- A parenthesized join with an outer join in it was joined wrongly. (`d26b64534`)
- Names in `LATERAL` items and parenthesized joins were looked up in the wrong
  scope. (`782bb2084`)
- Composite values with NULL fields compared wrongly. (`3cdec4904`)
- Sibling `NESTED PATH`s of a `JSON_TABLE` gave too many rows when none found one. (`61dad571f`)
- `CREATE TABLE AS` stored a wide parameter in a narrow column. (`64f719029`)
- `MERGE` could delete a key that another row still referenced. (`6de60b6e8`)

**Limits that were tested too late**

- A compiled program ran 256 rows, or a whole join, before it looked at a limit.
  With parameters of 1 MB a statement with `max_cost` 5,000,000 took 250 to 1,200 MB.
  A cursor closed after three rows had read 300 rows of 1 MB each. Programs now end
  a run as soon as large values reach a limit. (`a0dec1411`)
- Grouping sets were all computed before a limit was tested. A `CUBE` of ten keys
  under a ceiling of 1,000,000 took 83.9 s and 3,546 MB. The row lanes stop it after
  0.84 s. (`ef7bf9b30`)
- After a subquery had used up a ceiling, some statements went on. (`d895e7713`,
  `5cb91e7ba`)
- A session that had spent its lifetime budget could not end its transaction, and so
  kept the writer lock. (`f26d62564`)

**Memory and threads**

- A file handle kept every committed version of a table. After 9,000 writes it held
  1,214 MB, now about 8 MB. (`bff7c89f4`)
- `rekey` and `integrity_check` held whole tables. They now read a leaf or a group of
  entries at a time. The integrity check needs about twice the processor time for
  it. (`afb8e2f3e`, `373a87f8a`)
- Two threads that loaded the library's parts at the same time could block each
  other. (`280b07028`)

The figures in this section are the workers' own measurements on a loaded machine.

## Known differences from the supported cores

Rows, types, costs and files agree in all that was checked, except for these points.

**Errors and limits**

- A statement with two or three errors may report another one of them first.
- The cost spent by some failing statements differs. `INSERT ... SELECT` with a wrong
  column type is refused before its source runs, as
  [grammar.md §24](../../spec/design/grammar.md) says, and spends nothing.
- When both ceilings are passed at the same point under very small limits, Ruby can
  report `54P05` where Go reports `54P01`, and the recorded memory peak can differ.
- An index key that is too long is refused at its statement, not at the commit.
- Lowering `max_query_memory_bytes` inside a transaction below what is held already
  does not stop statements that reserve nothing.
- `Session#query` reports an ambiguous `ORDER BY` name when the rows are first read.

**Costs and plans**

- `width_bucket` over a text array costs one unit more for each row.
- A cursor that is opened and closed unread costs nothing.
- `x IN (...)` with an aggregate or window call in `x` costs less.
- Some conversions of array elements differ by 1 to 15 units.
- `EXPLAIN ANALYZE` gives the cost of an `IN` subquery in a nested join to the owner
  that [explain.md](../../spec/design/explain.md) names.
- `EXPLAIN` of `GROUP BY s::text, s` shows one key.
- Planning deeply nested `LATERAL` items grows with about the fourth power of the
  depth.

**Values and types**

- The last digits of `ln`, `log10`, `exp`, `cbrt`, `power` and some trigonometric
  functions can differ, since they come from the C math library.
- The integrity reports for a damaged file can differ. They did for 8 of 200 damaged
  copies.
- Casts of `uuid[]` to an array of composites, and casts between JSON arrays, are
  refused with `0A000`.
- `t.*` or a whole row `t` of a relation without columns is `42P01` or `42703`, where Go
  answers.
- A view with an alias list on a parenthesized join accepts an `ADD COLUMN` that shifts the
  list. Go reports `0A000`.
- `x = ANY(ARRAY['a', s])` over columns of two collations is `42P22`, as in
  PostgreSQL.

**Missing parts of the host API**

- Canceling a statement or a check, the `temp_buffers` setting, databases over a
  stream, reading back the privileges of a session, and listing the engine's kernels
  and codecs.

Two more points are open, although they are no difference between the cores:

- `ORDER BY name COLLATE "x"` takes the output column. PostgreSQL takes the input
  column. No document records this, so a decision is needed. The record for it was kept
  out of the shared corpus.
- In the Ruby core `max_cost` applies to each operand of a top-level set operation on its
  own. `lifetime_max_cost` does bound the whole statement. A host that runs untrusted SQL
  should set both.

## Changes outside `impl/ruby-native`

- 43 corpus files were added, and records were added to others. Small corrections were
  made to `aggregates.md`, `api.md`, `collation.md`, `estimator.md` and `indexes.md`.
- `spec/errors/position_cases.txt` has new cases.
- `mise.toml` pins Ruby 4.1.0. This is the version of all Ruby tools of the repository.
- `bd7fe4dd3` changes the Rust core (`impl/rust/src/ast.rs`), so that it tells decimal
  constants of different scale apart. It is the only change to a supported core on the
  branch. It needs its own review before the branch is merged.

## Verification

The runs below are from one workstation with Linux x86-64, at `76adf70a6`, with
Ruby 4.1.0. Every record that was run passed. There were no timeouts and no memory failures.

| Mode | Files run | Excluded | Records |
|---|---:|---:|---:|
| Memory, `execute` | 1,275 | 3 | 35,604 |
| Memory, `query` | 1,275 | 3 | 35,604 |
| Memory, compilation `immediate` | 1,275 | 3 | 35,604 |
| Memory, compilation `disabled` | 1,275 | 3 | 35,604 |
| File, `execute` | 1,121 | 157 | 32,390 |
| File, `query` | 1,121 | 157 | 32,390 |
| File, compilation `immediate` | 1,121 | 157 | 32,390 |
| File, `work_mem` of 256 bytes | 1,121 | 157 | 32,390 |
| Encrypted file, `execute` | 1,120 | 158 | 32,355 |

The excluded files are those that the corpus marks for another storage mode, and the
schedules that need a database in memory.

The corpus also passed as a whole under each JIT, in memory and on files, with the same counts.
So it did on Go, Rust and TypeScript, in memory and on disk, with the corpus of this branch.

Also at `76adf70a6`:

- All 113 host test files passed.
- `go_byte_parity.rb` compared the files of Ruby and Go after every statement. All nine
  scenarios were identical. So were the last random histories (20 seeds, and 799 of 800 of
  `ALTER TABLE`, where the other one differs by an error code only) and 196 corpus files of
  schema changes and writes, at `f3c0a8669`. All 968 corpus files that it can run were
  identical at `4506e7fd0`. It loads no collations. Indexes under a collation are covered by
  `storage_test.rb`, and by a separate comparison of 27 index shapes that was made before
  the last commits.
- The process corpus passed for Ruby with Go and Rust.

At earlier commits of the branch:

- Ruby was compared with Go on random statements: rows, types, errors, cost, estimates,
  `EXPLAIN` and peak memory, in memory and on files, with limits at, above and below the
  exact figure. The last whole round had 108 seeds. 107 had no difference. The other one is the
  reservation of nothing that is listed above. Smaller rounds followed the later commits.
- The encrypted transcript of costs and plans was the same as Go's, with 4,522 events in
  601 files. It was not repeated at the end.
- New rows that PostgreSQL can run were compared with PostgreSQL 18.

Not run: `mise run ci` as a whole, the browser suites and the simulation suites. The
simulation has no Ruby actor.

In three earlier large runs a worker ended with Ruby's own message
`[BUG] cannot create a new page after GC`. The
[optimization report](OPTIMIZATION_REPORT_2026-12-31.md#an-abort-inside-ruby) says what is
known about it.

### Commands

The default runner takes one file after another, with 10 seconds for each. The runs above
used several workers and 120 seconds:

```sh
JED_JOBS=3 JED_NATIVE_FILE_TIMEOUT=120 ruby impl/ruby-native/tools/run_parallel.rb conformance
JED_JOBS=3 ruby impl/ruby-native/tools/run_parallel.rb tests
```

The modes are chosen by these variables:

- `JED_NATIVE_QUERY_API=query`
- `JED_NATIVE_COMPILATION=immediate` or `disabled`
- `JED_NATIVE_STORAGE=disk` with `JED_NATIVE_LOCKING=exclusive`
- `JED_NATIVE_ENCRYPTED=1` and `JED_NATIVE_WORK_MEM=256`, each with the disk storage
