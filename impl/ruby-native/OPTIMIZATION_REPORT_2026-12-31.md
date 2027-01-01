# Ruby optimization report, December 31, 2026

This report goes with the [December 31 refresh](PARITY_UPDATE_2026-12-31.md). It says what
was made faster, what was tried and given up, and what is left. The
[design](../../spec/design/ruby-runtime-compilation.md) describes how the lanes work.

## How to read the figures

- All figures are **the workers' own measurements on a shared machine**. Other tests ran at
  the same time. The processor also changed between two speeds, about 1.75 to 1.9 times
  apart. Use the ratios, and distrust differences below about 10%.
- The runtime was Ruby 4.1.0. A cell with three numbers is interpreter / YJIT / ZJIT.
- Tables have 10,000 rows unless the text says otherwise.
- "Before" is the core after the port and before the optimization, unless the text says
  otherwise. "After" is the state when that part landed. Later work has changed some of
  these figures, and nobody has measured all of them again at the end.
- The three sections marked `PLACEHOLDER` are for measurements on a quiet machine.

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

In one worker's last run of 20 queries the median was 1.02 with a cost ceiling, 1.16 with a
memory limit and 1.15 with both (YJIT, memory).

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

PLACEHOLDER

## Warm-up and memory

PLACEHOLDER

## Beside the supported cores

PLACEHOLDER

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
- Percentiles over a whole table were 11 to 24% slower in one run.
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
