# Ruby optimization report, December 31, 2026

This report goes with the [December 31 refresh](PARITY_UPDATE_2026-12-31.md). It says what
was made faster, what was tried and given up, and what is left. The
[design](../../spec/design/ruby-runtime-compilation.md) describes how the lanes work.

## How to read the figures

- Unless a section says otherwise, the figures are **the workers' own measurements on a shared
  machine**. Other tests ran at
  the same time. The processor also changed between two speeds, about 1.75 to 1.9 times
  apart. Use the ratios, and distrust differences below about 10%.
- The runtime was Ruby 4.1.0. A cell with three numbers is interpreter / YJIT / ZJIT.
- Tables have 10,000 rows unless the text says otherwise.
- "Before" is the core after the port and before the optimization, unless the text says
  otherwise. "After" is the state when that part landed. Later work has changed some of
  these figures, and nobody has measured all of them again at the end.
- The sections on the JITs, on warm-up and on the supported cores were measured on January 1,
  2027 on a quiet machine, at `76adf70a6`. The final figures for limits are from the commit
  before it.

## What was optimized

### Writes

A write used to cost time in proportion to its table. It now costs the paths that it
edits. Time in microseconds for each statement:

| Statement | Before | After |
|---|---:|---:|
| `UPDATE` by key, memory | 5,976 / 3,081 / 5,566 | 487 / 218 / 201 |
| `INSERT` of one row, memory | 3,600 / 2,480 / 2,265 | 497 / 249 / 235 |
| `UPDATE` by key, file | 14,284 / 15,493 / 16,543 | 1,468 / 910 / 898 |
| `INSERT` of one row, file | 7,462 / 4,988 / 5,720 | 1,666 / 1,227 / 1,094 |

From 2,000 to 50,000 rows an `UPDATE` by key in memory went from 204 to 247 us (YJIT).
Later work brought a transaction of 100 inserts in memory from 23.1 / 11.2 / 10.8 ms to
13.8 / 7.0 / 6.0 ms. With 100 other tables in the database, an
`INSERT` with five parameters went from 2,637 / 1,739 / 1,782 to 901 / 556 / 541 us.

What did it: tree edits while the statement runs, leaf sizes kept up to date, leaves edited
as column arrays, resident rows in shared runs, a catalog tree that stays in memory, and
resolved parts of a write that are kept between runs.

### Scans, folds and groups by column

Typed columns and one generated loop replaced work row by row:

| Query | Before, us | After, us |
|---|---:|---:|
| Filtered count, memory | 8,841 / 5,771 / 7,088 | 529 / 93 / 78 |
| Filtered count, file | 66,371 / 34,371 / 42,439 | 587 / 122 / 139 |
| Sum, minimum and maximum, file | 246,233 / 113,374 / 132,454 | 351 / 140 / 212 |
| Groups by integer, file | 170,335 / 76,243 / 90,234 | 2,821 / 861 / 831 |
| 100 rows by key range, memory | 1,423 / 491 / 678 | 173 / 57 / 55 |
| 100 rows by key range, file | 2,370 / 1,024 / 1,311 | 189 / 66 / 66 |

The goal for files was 20 times. The key range missed it, with 12.5 / 15.5 / 19.8 times.

### Joins and subqueries

| Query | Before, us | After, us |
|---|---:|---:|
| Hash join with a fold, memory | 59,436 / 26,874 / 26,294 | 654 / 393 / 402 |
| `IN` over a subquery, memory | 1,852,741 / 865,260 / 786,177 | 1,096 / 319 / 319 |
| Join of one row by key, memory | 349.3 / 144.6 / 142.3 | 63.9 / 22.1 / 21.7 |

On a file the same hash join went from 120,003 to 491 us with YJIT and from 155,795 to
514 us with ZJIT. A correlated `EXISTS` over a join went from 523 / 233 / 224 ms to
46.1 / 29.5 / 27.3 ms in memory.

An `EXISTS` that compares more than its key was ported last. "Is there another row with the
same key" went from 1,044 to 0.9 ms (YJIT, memory).

### Sorts, windows and grouping sets

| Query, memory | Before, us | After, us |
|---|---:|---:|
| `ORDER BY` with `LIMIT` | 18,364 / 8,748 / 9,952 | 566 / 135 / 133 |
| `ORDER BY` of the whole table | 37,329 / 20,018 / 22,318 | 5,730 / 2,470 / 2,871 |
| `DISTINCT` | 10,259 / 5,186 / 5,769 | 1,083 / 470 / 523 |
| `row_number` over a window | 70,090 / 45,857 / 46,939 | 10,761 / 5,741 / 5,930 |
| Fold over a CTE | 41,599 / 25,605 / 26,661 | 1,141 / 255 / 236 |

With YJIT in memory, percentiles of 50 groups went from 98 to 8.6 ms, and a `ROLLUP` from 102
to 11.6 ms.

### Expressions and text

- A query of text functions in memory went from 170 / 57 / 82 ms to 7.7 / 4.3 / 3.9 ms.
  Each built-in function has its own method now. Before, a JIT tested up to some 150
  names one after another: branch 150 took 699 ns, a table of methods takes about 30 ns.
- A regular expression test on a file went from 58.9 / 29.2 / 39.9 ms to 12.0 / 3.5 /
  3.2 ms. The matcher remembers its steps.
- The text of floats went from 258 / 205 / 206 ms to 12 / 6.9 / 6.8 ms.

### Plans and reads by key

- A kept plan now serves other values, other `IN` lists and other pages. A new page of a
  `LIMIT`/`OFFSET` query took 35 us instead of 169 (YJIT, memory, 5,000 rows). `id IN ($1,
  ...)` took 100 instead of 516.
- Rows by a uuid key took 19.3 instead of 41.4 us, by a unique index 16.4 instead of 33.7.
- New SQL text that reads one row by key went from 264 / 101 / 94 to 200 / 69 / 66 us.

### Queries under limits

Limits used to switch the fast lanes off. Most of them now stay on. The table has the time
with both ceilings set, as a multiple of the time without limits (YJIT, memory):

| Query | Before | After |
|---|---:|---:|
| One row by key | 6.37 | 1.06 |
| `DISTINCT` | 5.9 | 1.1 |
| Percentiles by group | 24.6 | 1.0 |
| `IN` over a subquery | 27 | below 1.3 |

Over 166 read queries on a quiet machine, the median with YJIT is 1.00 in memory and 1.03 on files
with a cost ceiling, 1.05 and 1.07 with a memory limit, and 1.08 and 1.11 with both. Before this
part of the work the median with both was 1.52 in memory. There 39 queries took more than three
times as long. Now the worst takes 1.64 times in memory and 2.1 times on files.

### First runs and memory

- A column program is made in the first run already where a scan has 128 rows or more.
- OpenSSL, sockets and scratch files are loaded when a database needs them.
- With 9,000 writes to a file, the peak of the process went from 1,444 to 142 MB, since a
  handle no longer keeps old versions of its tables.
- Decoded leaves and their columns have a byte limit of their own.

### The last part of the port

- Aggregates with a `FILTER` became 4 to 26 times as fast in memory and 2 to 40 times on
  files.
- Folds over an index range of 3,100 rows went from 1.8-2.0 ms to 0.27 ms (YJIT, memory).
- A sum over a host function went from 40 to 19 ms, and in a later run from 22 to 10 ms.

## YJIT, ZJIT and the interpreter

Both JITs make this library two to three times as fast, and neither is clearly better. **ZJIT is
about 6% ahead in memory and YJIT about 6% ahead on files.** YJIT also gets past the interpreter a
little sooner. ZJIT takes less memory.

How many times as fast as the interpreter, as a geometric mean over 29 reads and 7 writes:

| | YJIT | ZJIT | ZJIT against YJIT |
|---|---:|---:|---:|
| Reads, memory | 3.08 | 3.28 | 1.07 |
| Writes, memory | 2.16 | 2.24 | 1.04 |
| Reads, file | 2.94 | 2.76 | 0.94 |
| Writes, file | 1.61 | 1.58 | 0.98 |

Microseconds for each statement, interpreter / YJIT / ZJIT, over a table of 10,000 rows:

| Query | Memory | File |
|---|---:|---:|
| One row by key | 17.1 / 5.7 / 5.9 | 38.6 / 10.8 / 12.0 |
| 100 rows by key range | 122 / 33.7 / 30.7 | 134 / 38.2 / 37.1 |
| New SQL text, one row by key | 145 / 50.7 / 49.5 | 166 / 58.1 / 58.1 |
| Filtered count | 479 / 78.4 / 57.0 | 615 / 102 / 108 |
| Sum, minimum and maximum | 162 / 44.2 / 38.5 | 279 / 105 / 163 |
| Sum of an expression, filtered | 927 / 121 / 107 | 1,002 / 161 / 182 |
| Groups by integer | 1,938 / 621 / 534 | 2,646 / 798 / 716 |
| Hash join with a fold | 616 / 406 / 389 | 757 / 470 / 492 |
| Join of one row by key | 41.6 / 13.9 / 13.7 | 74.5 / 22.6 / 22.7 |
| Scalar subquery by key, 1,000 rows | 13,303 / 4,651 / 4,254 | 24,664 / 8,168 / 8,002 |
| `ORDER BY` with `LIMIT` | 516 / 137 / 124 | 639 / 202 / 246 |
| `ORDER BY` of the whole table | 4,212 / 2,090 / 2,491 | 3,843 / 2,101 / 2,254 |
| `row_number` over a window | 7,894 / 4,315 / 4,641 | 8,405 / 4,793 / 4,888 |
| Fold over a CTE | 950 / 143 / 119 | 1,032 / 187 / 201 |
| `jsonb` paths | 6,681 / 2,487 / 2,730 | 7,065 / 2,575 / 2,808 |
| `INSERT` of one row | 277 / 133 / 120 | 1,372 / 1,054 / 1,023 |
| `UPDATE` by key | 383 / 174 / 159 | 1,327 / 816 / 823 |
| Transaction of 100 `INSERT`s | 15,942 / 6,713 / 7,008 | 19,821 / 9,709 / 10,012 |

- **ZJIT is ahead** in folds over columns that are in memory: 1.38 times for the filtered count,
  1.07 to 1.20 times for other folds and groups.
- **YJIT is ahead** in folds over a file, by 1.56 times for sum, minimum and maximum, and in sorts
  and windows, by 1.05 to 1.19 times in memory.
- Reads by key, joins of one row and planning of new SQL are about even.
- A JIT helps least where Ruby's own C code or the disk does the work: hash joins, and writes of
  one row to a file.

Each figure is the median over about 2 seconds of a query, and the better of two such runs, which
differed by less than 5% for nearly all queries. The three modes ran at the same time on a
processor with six cores (Intel Core i5-12400). Use YJIT for databases on files and where memory is no concern, and try both for a
database in memory. Every record of the corpus passes under both (see the
[refresh report](PARITY_UPDATE_2026-12-31.md#verification)).

## Warm-up and memory

Processor time in milliseconds for the first runs of a query in a new process, in memory, median
of three processes:

| Query | Mode | 1 run | 10 runs | 100 runs | 1,000 runs | Overtakes the interpreter at run |
|---|---|---:|---:|---:|---:|---:|
| Seven queries together | Interpreter | 36 | 197 | 1,672 | 15,463 | |
| | YJIT | 145 | 303 | 1,343 | 7,689 | 65 |
| | ZJIT | 118 | 297 | 1,493 | 8,104 | 80 |
| One row by key | Interpreter | 0.8 | 1.0 | 2.5 | 17.3 | |
| | YJIT | 13.3 | 14.6 | 32.8 | 38.1 | after 1,000 |
| | ZJIT | 10.7 | 12.8 | 37.7 | 43.4 | after 1,000 |
| Window | Interpreter | 10.6 | 92.9 | 855 | 7,895 | |
| | YJIT | 18.0 | 79.3 | 551 | 4,450 | 6 |
| | ZJIT | 20.7 | 93.2 | 615 | 4,812 | 36 |

A short script that runs a few small queries is better off without a JIT. A server or a long job
is better off with one. Loading the library takes 209 to 219 ms of processor time in each mode.

Peak memory of a process in MB:

| Process | Interpreter | YJIT | ZJIT |
|---|---:|---:|---:|
| 18 prepared reads over 10,000 rows | 136 | 176 | 127 |
| 36 queries with many writes, memory | 257 | 408 | 339 |
| 36 queries with many writes, file | 307 | 410 | 373 |

## Beside the supported cores

These figures are **not a comparison of the cores in general**. The 18 queries were chosen to run
in the compiled lanes of the Ruby core, over one table of 10,000 rows in memory, prepared and warm.
They leave out writes, files, limits, new SQL text, larger data and threads, and they do not
favor what the other cores do best. Their purpose is to show where the Ruby lanes still have a gap.

Microseconds for each run, the median of 7 samples. All lanes gave the same answers.

| Query | Ruby | YJIT | ZJIT | Go | Rust | TypeScript |
|---|---:|---:|---:|---:|---:|---:|
| `scalar` | 20.0 | 5.9 | 6.7 | 1.3 | 3.0 | 7.3 |
| `pk_hit` | 16.7 | 5.6 | 6.1 | 3.6 | 3.6 | 12.9 |
| `pk_range` | 123 | 34.8 | 35.5 | 61.7 | 30.1 | 133 |
| `filtered_scan` | 772 | 263 | 236 | 165 | 1,654 | 4,337 |
| `text_filter` | 491 | 189 | 149 | 56.6 | 194 | 328 |
| `count_filter` | 445 | 73.4 | 58.1 | 7.1 | 11.0 | 114 |
| `aggregate` | 93.8 | 32.1 | 26.9 | 10.0 | 13.3 | 112 |
| `expression_sum` | 857 | 116 | 102 | 119 | 246 | 550 |
| `group_few` | 1,035 | 328 | 208 | 63.0 | 40.8 | 221 |
| `group_many` | 1,971 | 818 | 747 | 570 | 300 | 1,195 |
| `join_aggregate` | 1,804 | 1,367 | 1,095 | 12,876 | 1,173 | 36,692 |
| `join_point` | 42.0 | 15.4 | 14.6 | 3.2 | 4.3 | 11.1 |
| `sort_limit` | 652 | 191 | 187 | 241 | 172 | 550 |
| `sort_full` | 4,645 | 2,269 | 2,326 | 4,602 | 1,797 | 6,165 |
| `distinct` | 1,791 | 893 | 829 | 10,174 | 4,085 | 14,310 |
| `cte_aggregate` | 567 | 102 | 86.5 | 52.4 | 44.7 | 7,105 |
| `window` | 7,233 | 3,965 | 4,260 | 12,156 | 3,667 | 12,587 |
| `text_functions` | 540 | 222 | 202 | 1,041 | 570 | 2,501 |

- **Simple folds and reads by key** are where Go and Rust are ahead, by up to ten times.
  `count_filter` takes 7.1 us in Go and 58 with ZJIT. Ruby runs its loop over Ruby integers
  one at a time.
- **Sorts, windows, `DISTINCT` and joins of two large inputs** are where the Ruby lanes come out
  level or ahead. They hand the heavy work to methods that Ruby has in C, such as `Array#sort`.
- In this run `distinct` and `join_aggregate` in Go and `cte_aggregate` and `join_aggregate` in
  TypeScript stand out as slow beside the other cores. That may be worth a look there.

The plan is `bench/ruby-native/compare/tier-plan.json`, run by `mise run ruby-native:compare`.

## What was tried and rejected

**No gain, or too little**

| Attempt | Measured | Why it was given up |
|---|---|---|
| Keep the column arrays of a written leaf in the leaf cache | `INSERT` on a file 1.31 to 1.24 ms | Within the noise, and it takes memory. A later form keeps them with the page that the commit wrote. |
| A shortcut in the cost meter while no limit is set | 14.8 to 8.2 ns for a charge, 2 to 9% for a query | A second path through the code that enforces limits |
| The same instance variables on every copy of the engine | 1,287 us with it, 1,002 without | No gain that could be repeated |
| Create all 196 or so instance variables at the start | Others within 9%, one join at 0.13 times its speed | It broke the setup of caches |
| A galloping search for short index ranges | 0.93 to 1.06 times | No gain |
| Window rows built with fewer steps | None beyond the noise | Kept only since it is simpler |
| `translate` with a prepared mapping | 2.8 to 2.9-3.5 us for a row | No gain |
| Release the sizes of rejected rows together | 1,681 us against 1,706 | No gain once the filter ran by column |
| Cheaper checks for each table of a statement | 355 / 345 / 336 to 338 / 350 / 348 us | No gain |
| Remember which columns a plan touches | 4 to 5% at most | Not worth the state |
| Load the library's own modules when needed | About 10 ms at most | Most of them extend the engine at load |
| Correlated bodies under a memory limit by loose bounds | 24.8 against 26.2 ms | No gain. An exact account replaced it. |

**Slower**

| Attempt | Measured |
|---|---|
| Programs in the first run also for few rows | `LIMIT 10` took 807 us instead of 584. The two are even at 100 to 200 rows, hence the limit of 128. |
| Read covering index entries with `unpack1` | Slower under YJIT than a loop over pairs of bytes |
| Split a common key prefix off with one `unpack` | 29 to 31 us instead of 16 to 18 for 500 keys |
| The first rule for reusing estimates | Up to 35% slower where values never repeat. Keeping one row count replaced it, at 0.9 to 1.1 times. |
| The first program that follows shrinking groups | 11% slower. Measuring once instead of twice made it a gain. |

**Wrong**

| Attempt | What went wrong |
|---|---|
| Return a whole leaf's column without a copy | About 5% faster (2,214 against 2,321 us), but it gave wrong rows in joins |
| Joins under a memory limit by an upper bound | The reported peak differed for 14 of 70 queries. Exact accounts replaced it. |
| Joins before a subquery in `WHERE`, where the statement may spill | The peak differed in 18 to 51 of 360 records. They stay with the row lanes. |
| Reserve only the rows that pass a filter | Some queries succeeded where they must fail with `54P05` |
| Remember whether a public statement writes | A host may change the statement's tree |
| Give up all reservations of a held result when its cursor starts | Rows that are not taken yet must stay reserved |
| Keep the engine's value for every operand that is cast to text | It failed for timestamps. Only decimals keep it. |

**Not built after a look**

- Ownership of leaves over the statements of a transaction: at most about 1.15 times, and
  savepoints would need an undo.
- Copying text when a row is inserted: the copies did not lie together in memory. Copying
  them as a column is read does that.
- No second array for each resident row: about 80 bytes for a row, or 10%.
- Averages and decimal sums beside a `DISTINCT` aggregate from parts: the cost would not be
  exact.
- A scale for each decimal inside programs: the engine's decimals did it with less code, at
  3 to 5 times the speed in memory and 9 to 15 times on files.

Sharing a barrier between commits is a saving of barriers and not of time. Three thousand two
hundred commits took 1,270 barriers, at 263 commits a second. `synchronous: :on` reached 698.

## What remains

**Writes.** A write of one row to a file takes about 0.9 to 1.1 ms with a JIT. About three
quarters of that is the commit. Each table of the database adds about 2.4 us to a write in
memory and 5 us on a file.

**Windows.** They take 5.7 to 14 ms, mostly for building rows. The profiles have no single
large part.

**Functions.** JSON text is mostly the time of the parser. `regexp_replace` takes 3 to 4 us
for a row, `to_char` about 9, and `unnest` or `jsonb_each` in `FROM` 4 to 14. The last might
gain more than 1.3 times. That is an estimate.

**Planning.** For new SQL over a join, about half of the time is the join search. An estimate
for the gain there is 1.1 to 1.3 times. Pages of set operations and of joins over more than
eight tables are planned again. So are ranges over analyzed columns, for each value.

**Subqueries.** An `EXISTS` under `ORDER BY` with `LIMIT` runs once for each row, about 0.3 s
in one benchmark. The plan is the shared one.

**Index ranges.** With a `LIMIT` or a computed projection they go row by row. The gain was not
measured.

**Host functions.** A kernel for batches took 94 ns for a row, and single calls 532 ns. A
fold could gain up to 1.7 times by calling batches. That is an estimate.

**Limits.** Small groups of a correlated body on a file under a memory limit take 1.5 to 2.2
times the time without one. An exact account would need much special code. Filters over
`jsonb` take 1.2 to 1.6 times.

**Loading.** Loading the library took 357 / 362 / 368 ms after the work and 385 / 401 / 404
before. Most of it is Ruby parsing some 306 files. A cache of compiled instructions, such as
bootsnap, would load them in about 37 ms. That is a choice of the host and adds a dependency,
so it is not part of this core.

**Slower than before, not explained.**

- An `EXISTS` by index for one outer row takes 2 to 8 us more, or 10 to 32%.
- One correlated query was at 0.91 times its speed with ZJIT in memory, and at 0.97 to 1.02
  in its five other variants.
- Percentiles over a whole table in memory are about 10% slower, since `e89d1fba6`. On files the
  same query became faster, by 1.06 times with YJIT and 1.5 without a JIT.
- Loading the tables of the benchmark takes about 5% longer.
- `GREATEST` over decimals is about 8% slower in the evaluator.

## An abort inside Ruby

A Ruby worker ended three times with `[BUG] cannot create a new page after GC` and signal
`SIGABRT`. This is a message of the Ruby VM.

- Twice the statement was `INSERT INTO ix SELECT g, g % 700, g FROM generate_series(1, 2000)`.
  The files were `query/inl_key_set.test` and `query/inl_key_set_explain.test`. One run used
  a file database with immediate compilation. The other was a landing test on a file.
- Once it was `params/partial_index_params.test`, in a run with a small `work_mem`.

All three were large runs with several workers. The worker of the first two cases peaks near
380 MB of address space under a limit of 2 GiB, so its own limit does not explain them. It did
not come back in 120 runs of the same files, nor in 80 runs of parts of the corpus. The third
file passed three times alone. The last runs of the whole corpus did not show it.

No cause is proven. Code written in Ruby should not be able to cause such an abort, so a defect
of Ruby 4.1.0 is likely. Nobody has shown whether the allocation pattern of this library makes
it more likely.
