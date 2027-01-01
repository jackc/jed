# Runtime compilation in the Ruby experiment

The maintainer explicitly requested investigating Ruby `eval` as a way to compile
prepared query plans and let Ruby's JIT optimize query-specific code. This is a
narrow exception to the prohibition on generated engine implementations: the
compiler and its semantics are handwritten Ruby, operating on already resolved
expressions, eligible single-table scan/filter/projection plans, typed ORDER BY
comparators, primitive aggregate input/reduction loops, materialized WHERE
and grouping-key loops, complete JOIN predicates, and programs over typed columns. The Ruby core
remains frozen, experimental, and explicitly selected for every test, benchmark,
and feature update.

## Execution boundary

Six tiers generate code. The first five work row by row. The sixth runs over typed columns, and has a
[section of its own](#column-programs). A block asks it first, and the row tiers run what it does not take.

The expression tier specializes kernels inside existing query plans. A second
tier fuses eligible single-table scan/filter/projection loops, including streaming
OFFSET/LIMIT. A third tier specializes comparisons of precomputed ORDER BY keys.
A fourth tier specializes primitive aggregate input collection and reduction.
A fifth tier specializes materialized relation filtering and grouping-key evaluation.
Complete JOIN ON predicates and the tests of one relation's rows reuse the expression tier
where the row lanes evaluate them, in statements that may spill as well.
The planner, access paths, row sources, grouping and spill algorithms,
storage, and host API are the handwritten engine. A resolved expression can emit a
Ruby method containing straight-line locals and branches instead of recursively
dispatching through expression objects. Ruby's JIT may compile this method after
its normal warmup; the library does not enable or configure a JIT.

Only fixed, compiler-owned templates, validated operators, and numeric local/pool
ordinals enter the source. SQL text, identifiers, literals, error messages, types,
and fallback expression objects stay in a separate data pool. No SQL string is
passed to `eval`, and no SQL value becomes a method name or interpolated Ruby
literal. Each kernel is an instance of a collectible anonymous class with one
generated `call(engine, row, params)` method. A pipeline instead receives the current
engine, input, parameters, output sink, OFFSET and LIMIT. An ordering kernel receives
two sort entries containing precomputed keys and their input ordinals. A relation
kernel receives the materialized row array and, when needed, the current memory
owner, columns, and mask. None captures an engine,
session, row source, output sink, or parameter binding. `class_eval` defines the
method once, outside the row loop.

What follows up to [Column programs](#column-programs) is about the row tiers.

Admission starts with plain integers and booleans: arithmetic and comparisons,
integer casts, unary operations, three-valued boolean control flow, searched CASE,
and selected integer functions. The explicitly requested text extension admits
plain text leaves, identity text casts, and ordinary comparisons under the fixed
`C` collation. A subsequent extension admits simple literal LIKE/NOT LIKE
operators under statically known C labels. It preserves text collation labels,
eager operand evaluation, NULL propagation, and variable-width comparison charges. Linguistic collations,
nominal/open types, host calls,
subqueries, windows, and unsupported expression forms use the existing evaluator.
A fused projection may delegate an unsupported complete root to that evaluator,
in its original position. There is no fallback after execution has started: a
compiled error is returned immediately, never retried.

The evaluator picks the method for a node once. `Expression#form` names it, from
the node's kind, operator, and types (`evaluation.rb`), so a row costs one
dispatch for each node however many modules define types and functions. A copied
or changed node chooses again, and nothing is kept while the node is still being
compiled, because compilation changes the types and values of nodes that it has
already evaluated. A node whose value also owes a growth charge or a collation
label runs `evaluate_finished`, which adds both in that order. A module that adds
an expression kind adds one method and one entry of the table, and never wraps
`evaluate`.

YJIT and ZJIT test the branches of a `case` over strings one after another, so a
large set of names is a table of methods instead (`BuiltinFunctions::BUILTINS`).

A collation label travels on values only when another collation is loaded, because
only then can a value meet a different one. The label of a node stays, for the
checks and the host calls that read it.

Pipeline admission requires complete supported expression trees, including trivial column/literal
projections. It has no expression fallback inside its generated loop. Specialized point and scalar
paths retain their existing execution. DISTINCT, blocking ordering, profiling, and finite
query-memory accounting do not use this tier. Most of them have column programs instead. A streaming
plan may consume an index-ordered input without generating a sort. Host callbacks and unsupported
types select the existing operator and expression tier. Array execution preserves its indexed
`while`; streaming uses the existing source's internal `each` so it introduces no Enumerator Fiber
per row.

Ordering admission requires a complete key vector of plain integers, booleans, or proven NULL
literals. Validated direction and NULL placement select fixed branches at compilation. Non-NULL
integers compare directly; booleans retain FALSE-before-TRUE ordering. Complete ties compare the
original input ordinals. Unsupported, nominal, and collatable keys retain the original comparator.
The kernel's cached method Proc retains only the kernel itself. The row lane that sorts one base
table by its columns uses it, with the bounded heap, the full sort or the external sorter. Other
operators keep their own comparisons.

Aggregate admission specializes one aggregate over the rows of a group that a memory host holds. One
loop tests FILTER, pays, evaluates the argument and reduces the value, row by row. It supports
count, i16/i32 sum widened to i64, integer/boolean min/max, boolean folds, and integer bit folds.
Arguments and FILTER must be complete supported expression trees. DISTINCT, aggregate ordering,
ordered sets, windows, host calls, named/collatable types, decimal, and float reductions retain the
ordinary executor, and so do file hosts. There only the arguments of an aggregate are compiled, in
the expression tier.

Materialized-relation admission specializes, on a memory host, the WHERE filter over rows that a
stage holds and the complete grouping-key matrix. The matrix has a method only without a
query-memory limit. It requires fully supported expression trees, including the admitted C-text
surface. Filtering returns the original accepted row objects in input order. Key evaluation remains
row-major and left-to-right within each key vector; grouping-set construction and hash grouping stay
in the ordinary executor. File hosts, unsupported predicates, and unsupported complete key vectors
retain their existing loops. Non-array row sequences also retain their original iterators. Neither
path captures a resolved expression or silently delegates an unsupported subtree.

JOIN admission requires a complete supported predicate. Separate ON trees retain their own
evaluation and short-circuit positions; compilation does not combine them or add an AND charge.
Candidate generation, row construction, matching, NULL extension, memory accounting and spill replay
retain their existing loops and order.

## Semantic obligations

Resolution and contextual typing finish before emission. Filter conjunction
marking is preserved: a filter AND stops on FALSE or NULL, while a value AND
stops only on FALSE. Ordinary binary arguments remain eager even when the first
is NULL; CASE and COALESCE preserve lazy branch access. Integer division truncates
toward zero, remainder follows the dividend, and overflow retains the original
SQLSTATE and message.

Every interior expression node charges in its original preorder. Compilation
must not combine charges, move a row access before its charge, remove a zero-work
checkpoint, or reorder a host callback. This preserves statement/lifetime budget
failures, lazy storage failures, cursor pulls, and host batch accounting. Existing
output, query-memory, spill, and storage charges remain at their original sites.
Grouping substitutions keep the original evaluator path.

Text comparison operands remain eager, including the right operand when the
left is NULL. Comparison work is charged after both reads and before comparison,
using the ordinary Unicode-character-length rule. Text results preserve their
exact transient collation labels through fixed, frozen compiler-owned C-label
constants; no resolved label or loaded table enters the pool. A direct C-string
comparison requires static C provenance and guards on each runtime value's exact
class. Unproven collation provenance or unexpected classes use the fallback
helper's original dynamic-label and comparison semantics. This guard is not
permission to compile a statically linguistic, conflicting, indeterminate, or
nominal expression. Explicit COLLATE
nodes, text functions/concatenation, text-returning CASE, text aggregate reductions,
and text sort comparators remain unsupported by this extension.

When a comparison and both immediate text leaves have admitted static C labels,
the leaves may use private plain strings inside that comparison. A canonical
frozen literal already owned by the pool needs no temporary wrapper. An exact
String or CollatedText column or parameter is copied with `String.new` at the
original wrapping point, before reading the next operand. This preserves the byte snapshot and
removes singleton methods just as the transient C wrapper did. An existing
CollatedText label would have been replaced by the child's static C label too.
Other runtime classes retain ordinary wrapping. If an unexpected value needs the comparison
helper, each private plain string is relabeled with its own child's original
C-label constants first, without rereading either operand. NULL decisions and
charges retain their original order. Mixed/unlabeled operands, cast boundaries,
and all escaping text values keep the previous wrapping path; in particular an
unlabeled host String's custom comparison cannot observe a changed operand class.
This substitutes cheaper snapshots for column wrappers; it does not eliminate
all string allocation or alter the retained pool/cache limits.

Literal LIKE specialization admits an exact literal, a literal prefix followed
by `%`, a literal suffix preceded by `%`, or a literal contained between `%`
wildcards. Repeated boundary `%` characters are equivalent. The default
backslash escape is decoded during bounded admission; escaped wildcards remain
literal characters. A further extension admits fixed-position `_` characters,
optionally followed by a final `%`, and ordered literal segments separated by
`%` when there is no unescaped `_`. Mixed patterns requiring wildcard retry,
a trailing escape, ILIKE, nonliteral patterns and explicit ESCAPE expressions
retain the evaluator.
Only plain text with static C labels is admitted, including a valid UTF-8
String literal pattern. Unlabeled parameters and linguistic or nominal types
retain the existing path.

Generated LIKE code charges the operator before evaluating its operands, takes
the subject snapshot at the original wrapping point, and preserves NULL
propagation. LIKE has no comparison-length surcharge. Exact normalized runtime
strings with valid UTF-8 use fixed equality/prefix/suffix/substring operations,
a forward fixed-position matcher, or ordered literal searches;
unexpected runtime values restore the subject's label and call the unchanged
matcher without rereading an operand. No SQL pattern enters generated source or
a Ruby regexp. The original pattern and decoded data both count against the
existing string-pool limit, checked before admission allocates their copies.
Trailing-escape errors keep their original data-dependent evaluation in the
matcher; admission never raises them early.

The fixed-position matcher stores an immutable binary program of literal-byte
runs and one-code-point runs, with an optional final-any marker. Its generated
loop compares literal bytes and advances each `_` by one validated UTF-8 code
point, without token arrays, character arrays or substring allocation per row.
Interior `%` with no `_` uses monotonic byte-index searches and explicit start/end
anchors; consumed segments cannot overlap. The earliest match leaves the most
room for subsequent segments. Arbitrary pattern data never enters emitted code.

Admission limits decoded patterns to 64 runs (coalescing adjacent `%` and `_`
runs) and preserves the existing source, node and pool limits. The original
pattern plus packed program or decoded literal bytes count toward the cumulative
32 KiB string pool budget; packed-program overhead is checked before allocating
the program. SQL values, errors, costs, collation labels and runtime fallback
remain those of the unchanged handwritten matcher.

Array pipelines preserve the existing bulk scan charge before the loop and bulk output charge after
successful completion. Streaming pipelines preserve source pull, scan-row charge, predicate,
accepted-row OFFSET, output charge, projection, sink append/suspension, then LIMIT termination in
that order. OFFSET rows do not evaluate projections. LIMIT 0 does not enter the source iterator,
while scan preparation remains at its original site. Closing a suspended cursor unwinds the same
scanner and engine cleanup scopes. Charges are never summed or hoisted across these boundaries,
including when statement/lifetime budgets are enabled.

Plain integer/boolean ordering comparisons accrue no cost and invoke no host
callbacks. Specializing them does not move key evaluation, projection, errors,
memory reservations, or spill decisions. The sort algorithm and tie-break stay
unchanged, including the external sorter's run/merge ordering. Finite cost,
query-memory budgets, and profiling therefore do not require disabling this
comparator tier. Admission never interprets SQL text as a comparator expression.

Aggregate input visits retain FILTER-before-charge-before-argument ordering. Each row is reduced
before the next one is read, as in the evaluator: a sum that overflows over the first rows comes
before the argument error of a later row. NULL omission and removing one-element argument wrappers
do not alter the fixed aggregates' logical memory charges. Integer sum checks each addition at i64
width with the existing error. Boolean reductions still evaluate every input even after their result
is known. Grouping substitutions, result caching, projection, and output charges stay in the
ordinary engine. Finite statement/lifetime limits retain the same prefixes.

Materialized filtering starts only after relation materialization, access-path
selection, and scan charging. With query-memory accounting, a rejected row's
existing logical bytes are released immediately after its predicate finishes;
ownership transfer remains unchanged. Every WHERE evaluation finishes before
any grouping key is evaluated, so a later predicate error still precedes an
earlier survivor's invalid key expression. The complete key matrix finishes
before grouping, aggregate reduction, or HAVING. These loops do not move
profiling checkpoints or compile grouped projections/HAVING, where grouping-set
substitutions can replace a whole expression with NULL.

A regular expression is no compiled code either. The Pike VM runs it, except that a test or a search
(`regex_automaton.rb`) remembers each list of threads the VM reaches as a state, and for each state and
character the next state with the thread-steps it took. It so pays the same `regex_step`s without running
the threads. A step also remembers which thread each of its threads came from and what it saved, and a search
that has found its match goes back over its steps for the captures. A program keeps at most 1024 such steps, starts over when they are used up, and goes back to the
VM after 16 times. Patterns that look at lines, searches between given places (SIMILAR's substring) and searches by programs with
more than seven groups stay with the VM.

## Column programs

The sixth tier began with a filter and a projection, a whole-table fold or a grouped fold over one base table.
It now also runs sorts, windows, grouping sets, joins and most subqueries, as the parts below say. It runs
ahead of the row tiers above and serves both stores, with and without a cost ceiling, a query-memory limit or
work_mem. `EXPLAIN ANALYZE` keeps the row lanes. So does a block over text while the host has loaded
a collation, since a typed column does not hold the collation of its text.

**Typed columns** (`column_batch.rb`). A batch is one leaf of a paged table or one run of a
resident one. `column(ordinal)` answers a `BatchColumn`, or nil where the type has no typed form:

| form | types | values |
|---|---|---|
| `:integer` | i16, i32, i64, date, time, timestamp, timestamptz | the storage integer |
| `:decimal` | numeric(p, s) with p at most 38 | the coefficient at scale s |
| `:boolean`, `:float`, `:text`, `:uuid` | boolean, f64 and f32, text, uuid | the value |

`dense` says that no value is NULL and none is left in storage. A large text value stays a
`StoredReference` until something reads it. A dictionary region also answers its `codes` and `entries`,
and `widest` bounds the bytes of a text value. A leaf decodes a column in bulk and checks it once. The
page cache holds the result with the leaf, under a byte limit of its own equal to the size of the pages it
may hold; past that the columns decoded first go, before any leaf. A run of a resident table
keeps up to 16 columns, and the versions of the table share them until a write touches the run. `ColumnSource` answers the batches of a scan's key ranges in key order.

A jsonb that stands whole in its leaf is read from its bytes straight to the engine's value
(`stored_jsonb.rb`). A damaged, compressed or external one is left to the page codec. A json is kept as its text,
which was checked when it was written, and parsed only where something asks for its value.

json, jsonb, interval, bytea and bpchar columns, and arrays and ranges of built-in types, have no typed form
either. Their columns hold the engine's values, each read from the leaf when a program first asks for it
(`ValuesOnDemand`), and the page cache counts them by the bytes they come from. A leaf in which such a value is
compressed or external has no column for it, and its rows go one by one. The values of an enum, a composite or a
host type depend on the catalog, so a batch reads them for one scan and the leaf does not keep them. A table keeps the
few values of an enum by their bytes.

A numeric column without a precision may have a scale for each value, so its values are the engine's decimals. They
are decoded in bulk and kept with the leaf in the same way. A program compares, adds and multiplies them as they are,
and works out the digit groups of each pair, which it knows beforehand only for a column of one scale. Join keys and
grouping keys leave such a column to the row operators.

A program that groups by a float gives up at NaN and at negative zero, which a Ruby `Hash` does not group as
SQL does. The row operators then run the block from the start, and only their work is charged.

**Programs** (`column_program.rb`). A generated method takes the columns and at most 256 slots, and runs
filter and output or folds in one `while` loop over integer locals. Neither Ruby JIT replaces a running
loop, so one call per run is also what lets a method warm up. Each plan has two programs: one for dense
columns without a NULL test, one for the rest. Both are given the inputs of the second, so where the first
would read others, as when a COALESCE of a dense column drops a parameter, the second runs for all. A node costs the same whatever its value, so each branch
counts the rows that reach it and the counts are multiplied at the end of the run. Only work that depends
on the size of a value is added up row by row. A program supports integer, decimal and f64 arithmetic, integer
and decimal casts, comparisons of one type, IN lists, BETWEEN, three-valued logic, CASE, COALESCE, NULLIF, ROUND
to a fixed scale, LIKE with a simple pattern, the common text functions, and dates and timestamps with whole days
or intervals without months (`column_datetimes.rb`). It asks the engine for the wall time of a timestamptz, by
the session's zone or by a constant one of AT TIME ZONE, so a program holds no session zone. It also computes the f64 functions that Ruby has, and
casts numbers, Booleans, dates and timestamps to text. Text leaves a program with the collation label that the
evaluator would give it. Branches whose decimals differ in scale assign the engine's `Decimal`, which a
whole-table sum takes too.

**Parts left to the evaluator.** An expression without a form of its own becomes one evaluator call inside the
loop, over the engine's values of the columns it reads. `evaluate_apart` measures what the call charges and
takes it back, so the program owes it with the rest. This needs a block whose expressions are all pure (`FoldLane#pure_node?`) and that runs no query and no host code.
The program of an aggregate may also call host functions that are not volatile, in its filter, its keys and its operands: a fold that is given back is an
attempt whose rows may be read again (cost.md §6.1). What such a function raises ends the attempt, and the row lanes report it.
The safe-to-discard list of cost.md §6.1 is shorter, because the pass it is for does not give back what values allocate. A run that raises an error, or
that a ceiling cuts short, also gives back the scalar bytes it allocated and the patterns it was the first to pay for. The result of such a call can leave
the program or be counted; a program works on it further only if it is an integer, a Boolean, text, an f64, a
date or a timestamp. Any other unsupported part declines the block.

The `FILTER` of an aggregate is a value of the loop like any other, computed for each row that the block keeps.
Only the rows it accepts owe the accumulate and the operand, so those are counted in the branch that folds them,
where an aggregate without one owes for every kept row (`FoldLane#fold_width`).

A fold of bare columns without filters or groups needs no program. Each batch keeps the count, sum,
least and greatest value of a column, and the fold adds those up. The size work of a decimal sum is
computed for a whole batch where no prefix of it changes its number of digit groups, and otherwise by value.

**Charges.** The scan owes its rows and pages when it ends, and a fold also what each kept row owes. Under a
ceiling that debt is tested before every 256th row, as in the row lanes (cost.md §6.1). A program returns
nil at a row whose value would raise a SQL error. The lane then takes back what the block has charged and
the row lanes run it, so they alone decide which error is reported and what had accrued. Where a projection
already delivered rows, or a run of it would pass a ceiling, the row lane takes only the rows that are
left. A grouped fold tests before each run whether its groups would still fit the query-memory limit and
work_mem if every row opened one. If not, its groups and the rows left go to the row lane, which tests each
group as it opens and hands groups over to scratch. In a statement that may spill, the account also measures the
running values, which can become shorter again: a variant of the program (`ColumnPlan#variant`) follows what the
groups hold with each row, and keeps the most.

**Limits within a run.** A run of 256 rows is short only while each row is: one parameter can make every value
a megabyte, and nested derived tables can double a text at each level. So a program also looks at the ceiling
right after work whose cost grows with a value, and ends the run there. The values that it builds for later
stages may take up no more than the query-memory room that is left (`values_room`). The run is then discarded,
and the row lanes meet the limit row by row. Values built for a cursor are in no account until their row
leaves, so a run may hold at most 4 MiB of them (`RUN_VALUES`), whether there is a limit or not. The rows of a
joined projection may hold that and 64 bytes for each row. Past it the row lanes take over, which build one
row at a time. The same bound holds for large values that a run would read from their own pages, for its
output, its sort keys or the rows of a later stage. The row lanes read such a value as its row leaves. Rows
that come back from scratch 256 at a time are a run of the same kind, which ends after 4 MiB of records.

**Rows for later stages** (`column_scans.rb`). A sort, window, DISTINCT, join or other stage that needs
rows gets them from the same columns. A program answers the slots that pass the conditions of a WHERE, and
only those rows are built, with only the values the block reads. Conditions without a program are left to
the evaluator on the surviving rows, provided that they come after the compiled ones. Each batch of rows is
reserved, or goes to the stage's spool, before the next is read, and its size comes from its columns. Where the row lanes hold a relation whole and
then narrow it, the bytes of every row are reserved from its columns, and those of the rejected rows are given
back at the end. A refused reservation, or a ceiling that would stop the scan, leaves it to the row lanes.
A grouped pass for DISTINCT, for a DISTINCT aggregate or for a later window builds no input rows. Under a
query-memory limit it adds up what the row operators would hold of them (`InputFootprint`), and reserves that
beside its groups when it ends. Where the columns it reads have a payload, another variant of the program also
tells which rows pass the filter.

**Ranges of an index** (`IndexSource`). A fold or a projection of bare columns over one range of an ordered index
runs the same programs over the rows that the index finds, about 1,024 at a time, and adds up what finding them
costs as it goes. Under a query-memory limit the row operators hold all of them, so there they are found first,
and the lane declines once they are more than the room left or a ceiling allows. A sum that reads nothing but
its range holds no rows in the row operators either, and none here. A pass that stops early is discarded whole.

**Streamed blocks** (`column_stream.rb`). A computed projection or a LIMIT owes for each row as it leaves.
Its program also records what was owed at each output row, so a cursor pays for exactly the rows it has
passed. A run is prepared ahead and committed only if all of it fits: at a trap or a ceiling the rows of
that run are processed one by one. So are the first rows under a limit till the subqueries among the
projections have run. With a LIMIT the first run is as long as the LIMIT, and later runs double
up to 256 rows. A scan from the end takes its runs from the end of each batch, with their values turned
round. An OFFSET qualifies only when every output is a bare column, since the rows it drops are not projected.

**Rows in hand** (`row_programs.rb`). The last expressions of a block that sorted, joined, grouped or
windowed its rows run in a priced program, 256 rows at a time, over typed columns made from those rows. So
do the computed keys and arguments of a grouping or window over rows. The columns are those that the
expressions name. A decimal column takes the scale that its values share. The program is made again when they come with
another one, at most four times for a plan. A column with several scales, or of a type
without a typed form, is handed over as the evaluator reads it: a program copies such a value to an output
or passes it to a call into the engine. A run that would raise an error or pass a ceiling
is given back, and the evaluator projects its rows one by one. The rows that OFFSET and LIMIT leave of a
spool, an ANALYZE, host calls and labeled collations stay with the evaluator.

A decimal quotient has a scale that depends on its operands, so it is a call into the engine that also
answers what the division owes. `round` of it to a constant scale is a typed decimal again.

**Order by Integer** (`key_order.rb`, `column_sort.rb`, `column_distinct.rb`). A sort turns its key
columns into Integers that compare as the values do, and packs the keys of a row and the row's number into
one Integer, which stays immediate where 62 bits are enough. Sorting those without a block gives the order,
with ties in order of arrival. Text and decimals of several scales go by their rank among the values
present. A numeric key without a precision has no typed form for a program, so its values are read beside the
slots the program lets through, and such a sort holds every row. Text with a collation of its own and types without such a form stay with the comparator. A sort
over one base table takes slots and keys from a scan program. With a LIMIT it holds a few times the rows it
keeps and then drops the rest, and the program skips rows whose first key comes after the last row kept so
far. DISTINCT is a grouped fold without aggregates, and DISTINCT ON keeps the first row of each run of
equal keys in the sorted order. A block with one DISTINCT aggregate groups by the aggregate's argument as
well: the groups are the values each group has seen, and counts, sums of integers and extremes beside it
are put together from their parts. A sort pays for its keys and reserves its rows as the row operators do. One
that would spill, or that query memory or a ceiling would stop, goes to them. Under a query-memory limit rows
of different sizes are measured as they are held (`SortFootprint`). With a LIMIT the heap of the row operators
is then replayed over the ranks of the held rows, which tells which of them entered and what was held beside
them. The program only skips rows that would not have entered. A sort by computed keys reads all of its input
first: its peak is the larger of the whole scan and the kept rows with their keys (`StagedFootprint`). DISTINCT
ON in a statement that may spill copies the rows that pass and holds them twice with their keys
(`SpooledFootprint`).

**Windows by pass** (`typed_windows.rb`). Each definition sorts the rows once, by partition, order and arrival
packed as above, and marks where partitions and groups of peers start. A function is then one pass over that
order. A frame that moves with the row is a pair of places in the order: sums and counts are differences of
running totals, and the pass charges for the rows that the engine's frames fold again. An operator computes
what it owes and holds before it changes anything. If that would reach a limit, or a value has no typed form,
the window entries do the work and report the error. An operand or FILTER that is an expression is evaluated
once for each row. Where frames start anew at each row, how many rows they fold is counted from their bounds
before the pass runs, since that can be far more work than a ceiling allows. A FILTER with a frame clause is
left to the entries, which evaluate it again for each row that reads it. RANGE distances between integer keys
move both ends of the frame forward with the key. A sum of floats adds in window order, again for each frame
whose start moves, and leaves infinity, NaN and an overflow to the entries. Decimals of several scales are
added in that order as well, at the largest scale so far, where the frame starts with the partition.

**Groups by column** (`grouped_columns.rb`). The fold programs leave several grouping sets, and aggregates
that order or collect their inputs, to rows. When those rows are in memory, each key and argument is
taken as one column and evaluated once for all sets. A `Hash` numbers the values of a key as they appear, the
numbers of a set's keys together give each row the number of its group, and an aggregate is one pass over its
values beside those numbers. The ORDER BY of an aggregate sorts all rows once by Integer, and that order
serves each group. Counts, sums, extremes, `string_agg`, `array_agg`, percentiles and `mode` have a pass of
their own; the rest feed the row operators' fold state one group after another. Decimals of several scales are
added at the largest scale a group has met, as the row operators do. What is owed is computed beside the
results and paid at the end. An error, or a sum that would reach a ceiling, puts the meter back and leaves the
block to the row operators, and so do volatile expressions, subqueries and host code. DISTINCT over
projections that no fold program has numbers its rows in the same way. Under a query-memory limit
(`group_footprint.rb`) the entries of the groups, their DISTINCT values and their rows are added up set by
set, in a statement that may spill with the running values as well, and the most that the row operators would
have held is reserved at the end. What an aggregate keeps of its inputs is added to the group of each, and
what it holds once more to finish a group, after a sort, counts when that group leaves. What would not fit or
would move to scratch stays with the row operators, and in a statement that may spill so do `json_object_agg`
and aggregates over arrays. In a statement that may spill, or under a limit, a fold over one table that no
program has takes the rows its scan leaves in this way too, provided that all of them fit within work_mem and
what is left of the memory limit. The account then gives the rows back and holds only the groups, since the
row lanes fold each row as they read it. Otherwise the groups go to scratch as they grow. A running text or
decimal can become shorter: a sum by a value of the other sign, the least or greatest value by one with fewer
digits or characters. A pass over the rows then finds the most that the groups held. Over a scan each fold
settles its own change, over rows in memory the folds of a row do so together (memory.md §6.6). A CUBE can
stand for thousands of sets, so what is owed and held is compared with the limits after each set and before
each aggregate.

A filter over such rows without a program of its own block, as over the rows of a CTE or a join, tests them in
a program of its own. The subqueries that its first row asks for run before it.

**Fused blocks** (`column_pipelines.rb`). A block over derived tables, views or CTEs that are read once,
down to one base table, compiles with the blocks below it into one program: the filter and the projections
of each block in turn, then the folds or output of the outermost one. A fold also takes a chain with one LIMIT
and one OFFSET, or one that reads its table backwards. The program counts the rows that the block with the LIMIT hands
on, and a run never reads more rows than that block may still hand on, so the pass ends with the row that fills it. Under a query-memory limit that output is
fused with one body only, whose rows the program measures: all of them are held before the outer filter runs. A block that folds a relation which
has to be computed first, such as a materialized CTE or a set operation, runs a program over those rows as
a resident table's runs, and charges only what the fold owes. It needs each decimal column that it reads to
have one scale. Under a query-memory limit a filtered fold reserves the rows that pass, which the block would
copy, beside all of them. A set operation whose arms have the types of its result uses Ruby's `Array` operations on
rows or lone values, which keep the first of several equal rows. Under a query-memory limit it reserves the
rows of both arms and the entries that the row lanes would remember, or leaves them to those lanes if that
does not fit.

**Joins by column** (`join_columns.rb`, `join_steps.rb`, `join_frames.rb`). A join keeps the plan's order,
keys and probes. A scan yields frames of up to 256 rows, and each frame goes through every step before the
next one is read. A frame holds positions in its relations, and gathers a column only when a program or a
later step reads it. A step finds the rows of its relation for a whole frame:

- A hash step keeps the first position of each key in a `Hash` of raw Integers or Strings, and chains the
  positions of equal keys in the order they were read. Without equal keys one `Hash#values_at` probes a frame.
- A lookup by a whole primary key that is an integer or a uuid starts at the leaf or run that held the last row, where integers
  without a gap are found by subtraction.
- A lookup of a range of the primary key reads the columns of that range, and keeps the last 1024 ranges by
  the values they depend on.
- A probe of a secondary index goes through the tree one left row after another, and keeps the leaf and slot
  of each row it finds (`index_reader.rb`). A relation that an index finds as a whole is read in the same way. An index that holds all the columns that are read gives the rows
  itself. Other accesses read their rows as the row lanes do.
- A nested loop pairs a few left rows at a time with the whole of its right side.
- An ON clause that begins with an equality for which the plan has no hash join, such as `lower(a.x) = lower(b.x)`
  or an integer beside a decimal, evaluates each side once for each row of its input (`loop_keys.rb`). A `Hash`
  finds the pairs that agree, and the other conditions run over those. All pairs are paid for as the loop
  pays for them. A side that raises an error leaves the join to the row lanes.

The body of a correlated subquery joins the same tables for each row around it. From the second run on
(`kept_joins.rb`) a scan that does not depend on that row is kept, with the key table of its hash step, and
each run pays for it again. A kept relation has at most 2^16 rows, and none is kept in a write. Under a
query-memory limit it is an extra that the account does not have, and is kept only while there would be room
for its rows and as much again. Where the first relation is one of those kept, and the next has few rows, these are looked up
among the keys of the first.

ON clauses and the WHERE that is left run as filter programs over a frame. An ON clause that only repeats
the integer equalities of the lookup is charged without being run. LEFT, RIGHT and FULL joins add their
unmatched rows beside NULLs. The joined rows then fold or group, are projected, are sorted, or become rows for
a window or DISTINCT. A LIMIT without an order projects only the rows it leaves, and one with an order uses the
sort program of a scan, which holds only the rows that may be among the first. Up to 64 of them are kept by their place in a frame and
made at the end. Every charge is a product of counts, except for the bytes of text keys. Relations that
are not read by column, such as derived tables, come from the row lanes as rows.

The row lanes keep joins with a LATERAL relation or a hash key that is a decimal or float. In a
file database a right side past work_mem goes to them as well, which hold it in scratch, and so do groups
that would not fit. A WHERE that no program can test, such as one with a correlated subquery, is evaluated
over the finished joined rows. Under a limit one with an uncorrelated subquery waits as well, since that subquery
has the whole join before it. The frames of the join are then kept by position until it is complete and has been paid
for. The WHERE is evaluated for the first joined row, with all of them held, and once its subqueries have run the
frames are tested and handed on by column. If the first row does not ask for the subqueries, or a condition of the
WHERE can fail, or a relation is not read from a table, the joined rows are tested as rows. Joined rows for a
window, or for a sort without a LIMIT, stay in memory while the most they could measure is within work_mem, and
move to scratch from there. A join that meets a ceiling, like one with a row that fails, starts over in the row
lanes. They do the work in another order, so either may come first there, and a statement whose last charge reaches
the ceiling still answers. After two runs in a row that came to nothing for another reason a join stays with the row
lanes.

Under a query-memory limit (`join_footprint.rb`) the peak of the account is specified, although no joined row
exists here until the end. So each step adds up what the row lanes would hold: the rows of each relation, the
entries of a hash table, the joined rows, and the rows found for one row on the left till that is joined. All
of these only grow within a stage, so the peak of the join follows from the totals and from the order in which
stages release their input. It is reserved once the join is complete. A join that would not fit, or reaches a
cost ceiling, starts over in the row lanes, which find the limit that is reached first. Inputs that are not
base tables are read first, beside the rows of the scans that come before them, and their rows count with what
is reserved for them. The joins fold where the block would hold its joined rows
anyway, after a WHERE that is left has picked the rows of a frame, sort by columns of the joined rows with what `sort_rows` or `sort_spooled` would
hold, project rows beside which the joined rows are held till the block ends, and hand rows to the next stage otherwise.
What the texts and decimals of a leaf or run hold is kept with its columns, at 8 bytes for a value, and gathered by
position like the values. The rows that one left row finds count for the peak only near the end of a stage: before that,
rows that were joined later hold more. Only the last frame is therefore gone through row by row, from its end until
no row before can have been at more. A sort with a small LIMIT measures the rows that stay once they are known.
Computed sort keys count beside every joined row, by what the keys owe. Where the running values of a fold in a
statement that may spill can have shrunk by more than the row of a group takes up, the variant of the program that
follows them runs.
In a statement that may spill, the notes of the rows that a RIGHT
or FULL join has matched count as well, and chains of lookups stay with the row lanes. Counts and sums over
lookups by primary key have a join of their own there, which holds no joined rows (memory.md §6.6). The fold by
column accounts for its tables, waiting keys and kept matches instead (`grouped_join_footprint.rb`), as long as
all of them find room and no running value has shrunk, since how many matches were kept at that time is not known.

**Subqueries by lookup** (`column_lookups.rb`). A program over one table can test subqueries by
looking a value up, and adds up what the row lanes would charge:

- `IN` and `NOT IN` over the one column of an uncorrelated subquery. The `Hash` holds the first position of each
  value, since each member up to the first match is charged. It belongs to the rows of the subquery and is
  an extra that no limit accounts for, for at most 2^18 rows. Under a query-memory limit it is made only while there
  would be room for 96 bytes a row. Otherwise the rows themselves are searched, as in the supported cores
  (memory.md §5.4).
- An EXISTS or NOT EXISTS that the plan answers from a hash of the inner keys. That hash is built from columns
  by the hash step of a join. Under a query-memory limit its entries are reserved, and a hash that does not fit
  is built by the row lanes. Groups that were folded meanwhile are tested against the limit once more.
- An EXISTS that compares more than the key (planner.md §3.3). The `Hash` then leads to the first inner row with a
  key, and each row to the next. The program tests those rows in a loop that ends at the first match, and
  pays for each that it visits. The loop tests the ceiling every 256 rows as well, since one bucket can hold the
  whole table. Under a limit the entries are reserved with their rows, as the spillable hash join holds them.
- An uncorrelated scalar subquery hands over its one value. A number is compared with a decimal one by an
  Integer made from it once, since its scale is known only when the subquery has run.

**EXISTS by an index** (`existence_probes.rb`). The first row that the index finds is tested by the evaluator,
since it mostly decides. After one in vain the next 16 and then ever more, up to 256, go through a program together.
It tells the first that passes and what was owed by then, so the rows after that are not paid for. Where an error
or a ceiling lies among them, they are tested one after another.

**Lists of values** (`value_lists.rb`). `x IN (a, b, …)` resolves to a run of ORs, one node for each value
deep. A run of eight or more is evaluated in a loop, so it needs no further stack. Where `x` is an integer or
uuid column and the values are constants or parameters, a `Hash` holds the first position of each value. One
lookup then answers the run, and what it owes follows from that position. The evaluator and the column
programs both use it, and so does `x = ANY (array)` for a constant or a parameter. The table of constants is
kept with the plan, and that of parameters for one statement.

The lookups of subqueries are made when the first row reaches the test. A subquery that fails there leaves the block to the row
lanes.

What a subquery may spend and hold under a limit depends on what the block has spent and holds when the first
row asks for it. So the filter of a block over one table is evaluated row by row, for up to 1024 of them, till each
subquery has run, and only what the subqueries spent stays paid. Rows that fail leave nothing behind but the bytes
they give back. Under a memory limit the block runs by row if one passes before that. Where the rows wait in a buffer,
those that fail are given up for good instead, and the program takes the rest. The bytes held for the first
row are known for a fold, a projection and a
sort, and for a block that reads all its rows before it tests one (`input_footprint.rb`).

A fold whose filter has a subquery is not among those that the supported cores fold from the scan under a ceiling. The
row lanes then hold every row of the table, give back each one that fails, and group the rest. The program folds from
the columns all the same. Under a query-memory limit the peak follows from totals: all rows, or the table of an EXISTS
beside the rows that are left when the first of them asks for it, or the groups beside the rows that passed. In a
statement that may spill these are copies beside the others. A filter that hides the EXISTS in an OR runs by row there.
What stops such a fold is left to the row lanes, since they do the work in another order.

The same holds for a projection of bare columns with such a filter. Under a memory limit it runs here if the texts and
decimals that it reads are all projected, so that the finished rows show what those that pass hold.

**Correlated subqueries** (`correlated_bodies.rb`). The body of a scalar subquery, EXISTS, `IN`, ARRAY or
LATERAL that reads the row around it runs once for each of those rows. A body over one base table that
filters, projects or folds without groups does so without the setup of a block. Its rows are found by the
primary key, by the index reader above or by reading the table, and one column program runs over them. An
`ORDER BY` with or without `LIMIT` sorts them as a block would. For other bodies, such as `json_agg` with an
order, groups, `HAVING` or `DISTINCT`, the program finds up to 1024 rows and the later
stages of the block take them from memory. What a run owes is added up and paid at once. A
run that would reach a ceiling, or meets an error, pays nothing, and the block runs instead. So do bodies that
read an index in its order. Under a query-memory limit three kinds of bodies run here: those that fold
without groups, those that project rows, also sorted by columns, and those of several stages or with computed sort
keys over the rows of an index. For the first two, the most that the block would hold follows from the number and
size of the rows it would gather, and is reserved for a moment. A body that filters its table gathers rows there
only where a ceiling applies as well, or for a fold with computed arguments or a FILTER. Where only its bounds are known, the body
runs if the peak covers them. If they keep being too wide, it goes on as a body of several stages.
For the last, the rows found are reserved for a moment as the block would hold them, those that pass stay
reserved, and the stages reserve the rest as they do in a block. The program is made once eight rows
have asked for it. Within a statement up to 1024 small answers are kept by the values that the body read from
the rows around it. An equal row pays what the first one did. This ends when, past the first 1024
misses, too few rows find an answer.

A recursive term that reads only its working table runs in the same way over the rows added last, also under a
query-memory limit, where it reserves what the block would copy of them.

**Cursors.** Rows that a run finishes together wait in the cursor while the host takes them one at a time,
so the executor's Fiber resumes once per run. Only a full scan or one range of the primary key hands over
rows before its block has ended: an index, a set of intervals or a walk in index order finishes the block for
the first row, as in the supported cores, with or without a memory limit. A projection of bare columns settles its scan before the
first row leaves. A row that is priced by delivery is owed once the host has taken it. A run holds only rows that fit the
ceiling, so those taken are paid for when it ends, when the cursor closes, or before anyone reads the meter of
the cursor or its session. Under a lifetime ceiling, which other statements draw on, each is paid for at once.
A finished result is handed over in the same runs. What the rows taken were reserved with is given up when
they are paid for: the executor waits meanwhile, so nothing is reserved in between. Under a query-memory limit
a host that keeps the rows has a run reserved whole if it fits, and otherwise row by row. A cursor whose
types are all immutable hands out the engine's values without copying them. The class of a `Row` holds its
column names, since Ruby keeps an instance variable of an Array outside the object at several times the cost
of the row; at most 256 such classes are kept.

**Reads by key.** A kept plan that can find only one row, a table read by its whole integer key and up to seven
more joined by theirs, runs without the general cursor or executor once the statement has run: no Fiber, and an
engine copy that shares the catalogs (`keyed_rows.rb`). It evaluates its expressions with the evaluator, takes
the steps of the general lanes in their order, and so pays the same under every ceiling. Under a query-memory
limit it reserves the bytes that those lanes would hold for its one row, stage by stage (`keyed_footprint.rb`).
A captured plan and a subquery take the general cursor, and under a memory limit so does a join whose result is
sorted from a spool or by its driver's key. New SQL that reads columns of one row by its integer key, or has no
FROM, has cursors of its own that keep both limits as well. In a transaction all three read the version of the
table that is pending when they open. What a read of one table resolves is kept over writes to the table, which
only replace its rows.

**Plans over writes.** A plan of base tables also outlives a write that leaves every number the planner reads as
it was: the rows, height and nodes of the table and of its indexes, and its statistics (`plan_renewal.rb`). That
is mostly so after an UPDATE of a few rows and never after an INSERT. Between the write and its statement's next
run such a plan holds no version of the table.

The tier compiles for the second run of a plan, as the policy below has it, and already for the first where the
scan, the join or the rows in hand come to 128 rows or more. Making a program takes 0.15 to 0.3 ms, which row lanes
need for about 100 to 200 rows, and it spares a JIT the compilation of the row lanes for a statement that runs once.
A LIMIT below that number keeps a streaming block with the row lanes. The generated classes share the
process-wide cache.
A statement planned again for other parameters keeps its programs while its expression trees stay the same.
A plan keeps at most two column programs of 32 KiB source each beside its other kernels, two more for each of the
at most five variants that memory limits ask for, and a join two for each of at most 16 conditions. The internal columns-disable switch leaves every other tier active.

## Lifetime and bounds

Resolved plan caches retain at most 64 entries each and already validate table
publication, parameter types, type registry, environment, timezone, and collation.
Generated kernels attached to those plans inherit their invalidation. The first
execution uses the evaluator, except for column programs over 128 rows or more; the second use may compile. Unsupported shapes
record a negative admission to avoid repeated emitter work. Internal diagnostic
switches can force first-use admission or disable compilation for differential
testing; neither changes public SQL or embedding APIs.

Materializing any of the six kernel families uses a process-wide 64-entry LRU
of generated classes, keyed by concrete kernel superclass and exact source.
Each materialization still constructs a fresh frozen kernel referencing its
Program's immutable pool and node metadata. The cache retains only immutable
source and a frozen generated class: no kernel, pool, AST, engine, row, parameter
binding, or execution owner.
This allows different literal pools to reuse the same Ruby method and JIT work
without changing plan admission or invalidation. Ordering Procs remain bound to
their individual kernel instances.

A mutex serializes cache lookup, compilation and publication, never execution.
The process ID is checked before acquiring the mutex; a forked child replaces
the inherited cache and lock before new materialization. Already-live inherited
kernels remain valid. Concurrent first admissions in a child may duplicate an
initial compilation before converging on the replacement cache; this cannot mix
pools or execution state. Compiler source bounds apply to cache admission; oversized
direct internal Program construction bypasses sharing. At most 64 × 32 KiB of
source is retained by this cache, in addition to existing per-plan limits. Eviction
does not promise reclamation of VM/JIT code, and live kernels can retain evicted
classes. Code churn must therefore be measured separately.

An expression, fused projection, or pipeline is limited to 192 emitted nodes,
depth 32, 256 pool entries, 32 KiB of copied string pool data, and 32 KiB source.
The string budget is checked before duplication and restored when partial root
emission is rejected. Oversized text literals retain ordinary evaluation.
An ordering kernel permits at most
192 keys and 32 KiB source, and has no value pool. Beside its column programs, whose bounds are given above,
a plan retains at most five kernels
(predicate, projection, sort keys, pipeline, and ordering) and 64 KiB total source. A pipeline
is attempted before separate expression kernels on eligible execution; fallback
operators may later request those kernels under the same total cap. Rejection is
cached. The internal pipeline-disable diagnostic keeps the expression tier active
for differential comparisons; the ordering-disable diagnostic likewise leaves
the expression and pipeline tiers active. Neither is a public API.
Aggregate arguments use a separate 64-entry
LRU cache, in memory and in groups that may spill. Those expressions are resolved afresh, so the exact emitted source and
immutable scalar pool form the cache key. Emission happens before lookup;
`class_eval` happens only after reuse. Unsupported argument vectors have no
compiled program, and an admitted kernel is reused within all groups of the same
resolved expression. This avoids retaining stale folded subquery values or using
an AST object ID as a persistent execution key. Primitive aggregate kernels use
their own 64-entry source-and-pool cache with the same reuse policy and per-kernel
source/node/depth/pool limits. Lazy cursors share this bounded cache with the
session; execution context is passed on each call. The internal aggregate-disable
control leaves all earlier compiler tiers enabled. Unsupported aggregates retain
their existing argument compilation and folding. Grouping substitutions remain
unchanged.
Materialized-relation methods use another 64-entry source-and-immutable-pool
cache, shared by lazy cursors with their session. The same second-use policy and
per-method limits apply. Filter memory-accounting mode is encoded in fixed
source, while the current owner, columns, mask, rows, and parameters are passed
at invocation. The internal relation-disable switch leaves earlier tiers active.
JOIN predicates use a separate 64-entry source-and-immutable-pool LRU, also
shared with lazy cursors. Every eligible acquisition emits the current resolved expression
before lookup, observing mutable arguments, metadata and type context. Unsupported
trees have no negative memo, and expression identity is never an execution key.
The first encounter records admission; the second can materialize a kernel.
The row lane of a join avoids setup for fewer than sixteen
outer rows on an indexed join, or a product below sixteen on a nonindexed join.
When this input-size heuristic is below 128, a plain integer comparison of two
immediate literal, column or parameter leaves also declines before emission.
The indexed quantity is the outer-input size, not a count of all matching
candidates. Larger or unknown inputs retain ordinary admission. Immediate-compilation diagnostics bypass both
size heuristics; global and JOIN-specific disable controls still win.
A selected plan keeps the kernels its own join and scan predicates were given, whose trees no longer change,
so a repeated plan does not emit their source again. A switch that disables a tier goes past them.
Only immutable source, scalar pool data and kernels survive in this cache;
selected plans and execution owners remain with the caller. Kernels receive
the current engine, row and bindings at invocation.
The internal text-disable switch rejects text admission across emitting tiers
while retaining integer/boolean compilation. Its separate plan/expression memo
slots prevent a warmed text method from bypassing the switch. Shared source-and-pool
LRUs keep their existing limits in both modes. Ordinary operation has one 64 KiB
source state per resolved plan; toggling this internal diagnostic may retain two
independent states, up to 128 KiB per plan.
Exceeding a limit selects the evaluator. These bound retained source and compiler
work, not total VM/JIT memory; active cursors can retain their own old plans and
Ruby controls machine-code reclamation. Validation and benchmarks therefore also
run with process memory/time limits and measure generated-code churn.

## Evidence required

Keep `Engine#evaluate` as the independent within-core control. Compare values,
types, errors/messages, exact costs, and failure prefixes, including lazy faults,
parameters, host boundaries, and invalidated plans. Run the shared corpus as well
as host/internal tests; force admission in a dedicated corpus lane because most
corpus statements execute only once. Record whole-query before/after timings for
interpreter, YJIT, and ZJIT, plus cross-core controls, compile/first-call latency,
warmup, allocation and code churn. Direct VM evidence must distinguish JITed
generated methods from a JITed surrounding engine. Expression-only speedups are
not evidence of equivalent whole-query speedups or universal Go/Rust parity.
