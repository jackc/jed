# Experimental Ruby engine

`JedNative` is an independent, handwritten Ruby implementation. It does not load
the Rust binding, WASM, FFI, or another SQL engine. SQL digest functions use Ruby's
OpenSSL extension, and page CRC32 uses stdlib Zlib, both explicitly approved utility
dependencies; all database algorithms remain Ruby. The existing `impl/ruby` package
remains the Rust binding.

**This frozen experiment is not a supported core.** The
[December 31 refresh](PARITY_UPDATE_2026-12-31.md) targets `3387b062d` and format
v95. It records the current SQL and host verification, the defects that were fixed and the
differences that remain. The [optimization report](OPTIMIZATION_REPORT_2026-12-31.md) of the
same day records what was made faster, what was rejected and what is left. The core runs on
Ruby 4.1.0. The [experiment report](REPORT.md)
records conformance, interoperability, resource limits and benchmark measurements.
The [final benchmark summary](FINAL_BENCHMARKS.md) records the experiment's endpoint.
Raw evidence and run-specific drivers remain on the [original archive branch](../../bench/ruby-native/ARCHIVE.md);
they are excluded from the cleaned history. Rebasing does not update this core
to later features or refresh historical benchmark measurements.
The [integration review](INTEGRATION.md) summarizes the cleaned history and checks.
The [lookup follow-up](LOOKUP_FOLLOWUP.md) records further profiling and measurements
with Ruby 4.1.0-preview1 YJIT and ZJIT. The [second lookup pass](LOOKUP_SECOND_PASS.md)
records the specialized lazy point cursor and repeated comparisons within 10× Go.
The [query-shape follow-up](QUERY_FOLLOWUP.md) records further scan, aggregate,
grouping, sort, and general prepared-execution improvements.
The [scalar follow-up](SCALAR_FOLLOWUP.md) records lightweight scalar cursors,
conditional/text execution, and comparisons across both JITs.
The [binding comparison](BINDING_COMPARISON.md) compares the native and Rust-backed
Ruby APIs, host callbacks, and remaining promotion requirements.
The [API follow-up](API_FOLLOWUP.md) measures ordinary query setup, host-call
planning, and batch execution improvements, including fresh SQL and both JITs.
The [runtime compilation follow-up](COMPILED_FOLLOWUP.md) measures generated Ruby
expression methods inside reusable plans, including direct YJIT/ZJIT evidence.
The [pipeline follow-up](PIPELINE_FOLLOWUP.md) extends that compiler into eligible
single-table scan/filter/projection loops, preserving lazy LIMIT/OFFSET behavior.
It also records lazy-API failures and a multi-page LIMIT cost defect found during
that audit. The [correctness follow-up](CORRECTNESS_FOLLOWUP.md) fixes the metadata,
stack-depth, and cost defects. The later
[cursor conformance correction](CURSOR_CONFORMANCE_FIX.md) fixes memory ownership,
nested spill-preflight results and external collection in the conformance adapter.
The [LIKE follow-up](LIKE_FOLLOWUP.md) records another complete zero-failure audit
after extending compilation to simple literal LIKE predicates.
The [method-sharing follow-up](METHOD_SHARING_FOLLOWUP.md) reuses generated methods
across independent constant pools through a bounded process cache.
The [performance checkpoint](PERFORMANCE_CHECKPOINT.md) compares the resulting
core across query shapes, host callbacks, real file access and spills, including
fresh supported-core and Ruby Rust-binding measurements.
The reports below on join planning, physical plans, query setup and planner work
describe revisions before every statement ran from its selected plan. The code they
measure is gone, and their diagnostics in `bench/ruby-native` need those revisions.
The [join planning follow-up](JOIN_PLAN_FOLLOWUP.md) reuses bounded resolved
expressions and column metadata while retaining per-execution access selection.
The [multiway join follow-up](MULTIWAY_PLAN_FOLLOWUP.md) extends bounded reuse to
three through eight inputs and shares repeated setup within each plan search.
The [physical-plan follow-up](PHYSICAL_PLAN_FOLLOWUP.md) reuses a bounded winning
join plan when selection is independent of non-NULL parameter values.
The [query setup follow-up](QUERY_WALK_FOLLOWUP.md) reduces syntax traversal and
reuses bounded source metadata, and fixes deep flat-`IN` predicate planning.
The [expression traversal follow-up](EXPRESSION_WALK_FOLLOWUP.md) removes
temporary collection and comparison arrays during planning.
The [multiway LEFT-join follow-up](OUTER_JOIN_FOLLOWUP.md) reuses bounded
resolution while retaining fresh physical selection across outer-join boundaries.
The [planner work-estimation investigation](WORK_ESTIMATION_FOLLOWUP.md)
records a rejected candidate with fewer allocations but no clear JIT speedup.
The [JOIN-predicate follow-up](JOIN_PREDICATE_FOLLOWUP.md) applies the existing
scalar compiler at JOIN predicate evaluation sites.
The [JOIN-admission follow-up](JOIN_ADMISSION_FOLLOWUP.md) reduces compilation
setup for cheap predicates over known small inputs.
The [scalar-function JOIN follow-up](JOIN_FUNCTIONS_FOLLOWUP.md) extends bounded
resolution reuse to ordinary scalar built-ins.
The [indexed-JOIN bounds follow-up](JOIN_BOUNDS_FOLLOWUP.md) reuses bounded
comparison structure within one JOIN execution while evaluating fresh bounds.
The [N-way candidate investigation](NWAY_FRONTIER_FOLLOWUP.md) records a rejected
early-dominance optimization: fewer allocations did not yield a consistent speedup.
The [prepared JOIN key follow-up](JOIN_KEY_FOLLOWUP.md) shares immutable column
descriptions across ordered scopes within the existing cache limits, allowing
larger JOINs to retain more resolved expressions.
The [ordering follow-up](ORDERING_FOLLOWUP.md) specializes typed ORDER BY
comparators and measures whole-query gains with interpreter/YJIT/ZJIT controls.
[Runtime instructions](../../bench/ruby-native/RUNTIMES.md)
say how Ruby 4.1.0, the version that `mise.toml` pins, is built with both JITs. They also keep
the instructions for the earlier preview build.
The [December 12 parity update](PARITY_UPDATE_2026-12-12.md) records format v91, and the
[December 8 parity update](PARITY_UPDATE_2026-12-08.md) format v75.
The [December 1 parity update](PARITY_UPDATE_2026-12-01.md) refreshes the experiment
against source revision `637bd3e7a`, including format v56 (the catalog tree), stored
generated columns and plan-time constant folding. The
[November 13 parity update](PARITY_UPDATE_2026-11-13.md) records format v53, deferred
commits and incremental reclamation; the [previous refresh](PARITY_UPDATE_2026-11-12.md)
records format v52 and database serialization.
The [October report](PARITY_UPDATE.md) preserves its earlier baseline and evidence.
Future features do not update this directory unless explicitly requested.

```ruby
require_relative 'lib/jed_native'

JedNative.memory do |db|
  db.execute('CREATE TABLE items (id i32 PRIMARY KEY, label text)')
  db.execute('INSERT INTO items VALUES ($1, $2)', 1, 'one')
  statement = db.prepare('SELECT label FROM items WHERE id = $1')
  db.query_prepared(statement, 1).each { |row| puts row[:label] }
end
```

`JedNative.create(path)` and `JedNative.open(path)` use the shared file format
and a pure Ruby `flock` host. The default `locking: :auto` uses protocol-v2
page-service ownership: one process owns the file and other processes run their
own Ruby engine as page clients. Use `locking: :exclusive` to require sole access.
Commits persist changed tree paths with
validated content manifests, reuse eligible pages, and publish changed attachment
domains independently. File reads use lazy rows and a bounded page cache; ordinary
DML stages changed rows over immutable pages. `locking: :none` is only for hosts that
already exclude every other opener.

`synchronous: :off` batches durable barriers with cumulative validated manifests;
closing the database flushes the pending batch. `db.durable_version('main')` is the
newest commit known durable (0 after an open until this handle's first barrier),
`db.flush('main')` makes every commit durable now, and
`db.wait_durable('main', txid, timeout_ms: nil)` waits for one and answers whether it
was reached. A session of `db.session(commit_durability: :local)` returns from each
commit once it is durable; threads that commit at once share one barrier. An error
`58030` from such a commit says that the commit was published and may not survive.
A page client cannot see its owner's floor, so these calls answer `0A000` there.

`db.compact('main')` rewrites a file without changing its tree shape and refuses
active readers or writers. `db.backup(path, form: :page_identical)` copies the
committed main database, with the page numbers and version of its source, while other
sessions read and write. `form: :compacted` writes the smallest file, and is the only
form of a memory database. Every call names the form.

`db.integrity_check('main', level: :full, constraints: false, max_findings: 100)`
walks the pinned generation of `main` or an attachment and returns an
`IntegrityReport` (`findings`, `truncated`, `skipped`, `pages`, `rows`, `ok?`),
matching the shared integrity fixtures. Its memory does not grow with the rows: a
later pass reads a tree again a leaf at a time and probes an index for a bounded
group of entries.

`Database#query` and `#execute` accept positional `$N` parameters; `#prepare` creates
a reusable parsed statement. Each database convenience call uses a fresh session.
Use `db.session` for session settings, temporary objects, or SQL transactions;
`db.read_session` pins a committed snapshot. Sessions expose `#transaction` and
`#execute_script` for atomic block/script execution. Errors carry a five-character
`sqlstate`.

Ordinary SQL calls reuse a bounded database-owned cache of parsed statements
(64 entries, 64 KiB of SQL, at most 16 KiB per statement). Bindings, privileges,
session settings, and catalog state are checked for each execution; results are
never cached. `EXPLAIN` and larger statements bypass this cache. Public `prepare`
still returns an independently owned statement. Reusing an explicit session also
retains its resolved plans; database convenience methods still use fresh sessions.

Plans compile into bounded Ruby methods when they run a second time. This also applies to
ordinary repeated SQL in a session. Where a scan, a join or the rows in hand come to 128 rows
or more, a column program is made already in the first run. No SQL text or literal is evaluated
as Ruby source. Enable YJIT or ZJIT on the Ruby command line to let the runtime optimize these
methods; the library does not change JIT settings. Short-lived queries may not amortize
compilation. See the [design](../../spec/design/ruby-runtime-compilation.md) for admission,
cache limits, and semantic boundaries.

Most queries run as programs over typed columns, 256 rows at a time, in memory and on files,
with and without limits. That covers filters, folds, groups, sorts, DISTINCT, windows, joins,
most subqueries, derived tables and set operations. An expression without a compiled form is
evaluated inside the program. A run that meets an error or a limit is given back, and the row
lanes run it, so results, errors and costs do not depend on compilation. `EXPLAIN ANALYZE`
keeps the row lanes. A program calls host functions only in a fold, and only those that are not
volatile.

The methods described next work row by row. They serve the blocks that no column program takes.
Eligible single-table queries fuse the row loop, predicate, and projections into one generated
method. Ordered scans can retain streaming OFFSET/LIMIT and cursor pull behavior.
Exact-point/scalar paths, DISTINCT, blocking sorts, profiling, and finite query-memory
accounting do not use this fused loop. Pipeline methods share the plan's 64 KiB source
allowance with expression kernels.

Blocking single-table sorts can also compile comparisons of integer and boolean
keys, including direction, NULL placement, and stable ties. Key evaluation and
the existing heap, full-sort, and spill algorithms keep their original execution
and resource checkpoints. Other key types use the existing comparator. Ordering
methods share the same plan source limit and compile only after reuse.

On memory hosts, reused integer and boolean aggregates over a held group can compile to one
loop. Each row is reduced before the next is read, as in the evaluator, so an overflow over the
first rows comes before the error of a later one. DISTINCT, ordered aggregates, other types and
file hosts use the evaluator's fold here. See the [aggregate follow-up](AGGREGATE_FOLLOWUP.md)
for measurements.

The general memory executor also compiles reused materialized WHERE filters and
complete integer/boolean grouping-key vectors. It preserves the separate filter
and key-evaluation phases, rejected-row memory release, and ordinary grouping
and HAVING behavior. See the [relation follow-up](RELATION_FOLLOWUP.md).

The scalar compiler also admits C-text comparisons, leaves, and identity casts,
preserving collation metadata and exact comparison-work charges. This extends
the existing eligible expression and row loops; general string functions and
linguistic comparisons keep their ordinary execution. See the
[text follow-up](TEXT_FOLLOWUP.md).
Comparisons of two statically C-labeled text leaves use cheaper private string
snapshots while retaining wrapper metadata on escaping text and fallback values.
See the [snapshot optimization](TEXT_ELISION_FOLLOWUP.md).
Literal `LIKE`/`NOT LIKE` patterns can compile to guarded equality, prefix, suffix,
substring, fixed-position `_`, or ordered literal-segment checks. Mixed wildcard
patterns requiring retry, ILIKE and dynamic patterns keep the ordinary matcher.
Exact costs, NULL behavior and deferred errors remain unchanged; see the
[initial LIKE follow-up](LIKE_FOLLOWUP.md) and
[broader literal patterns](LITERAL_LIKE_FOLLOWUP.md).

Database settings and grants become defaults for future sessions, including the
fresh sessions used by convenience calls. Existing sessions retain their settings;
explicit options to `db.session` override the defaults. Sessions expose
`max_cost=`, `lifetime_max_cost=`, `lifetime_cost`, `max_scalar_bytes=`,
`max_query_memory_bytes=`, `work_mem=`, `lock_timeout_ms=` (how long a write waits for
the writer gate, then `55P03`; 0 is no limit) and `commit_durability=`. Closing an exhausted writer rolls back
its transaction and releases its lock without refunding the accrued cost.

`set_default_collation(name)` of a database or a session is a write: it commits by
itself, or with the open transaction. `default_collation` and `collations` read the
state (`collations` gives each name the schema uses with its recorded version and
whether the loaded data still has it), and `environment.loaded_collations` and
`environment.loaded_time_zones` list the loaded data.

These parts of the host API of the supported cores ([api.md](../../spec/design/api.md))
are missing here: canceling a statement or a check (`57014`), the `temp_buffers`
setting (temporary tables stay in memory, bounded by `max_temp_storage_bytes`),
opening a database over a stream or serving one, reading back the privileges that a
session holds, and listing the engine kernels and codecs that a host type or function
may name. A single row is `db.query(sql).rows.first`.

`path`, `page_size`, `read_only?`, and `resident_leaves` describe the storage host.
`storage_bytes(name = 'main')` measures committed main or attachment storage.
`to_image(page_size: ..., txid: 0)` exports committed main to a Ruby byte string;
a session inside a transaction or pinned read exports its committed snapshot.
Pending changes, temporary objects, and attachments are excluded from that image.
Use `JedNative.from_image(bytes)` to open the image in memory.

`db.serialize(name = 'main')` exports the named database's committed snapshot at
its own page size and version, including from an open file. Pending writes and
session temporary objects are excluded. `JedNative.deserialize(bytes, **options)`
(or `JedNative::Database.deserialize`) copies a valid image into a new in-memory
database and preserves its page size/version. The caller retains ownership of the
input buffer. Export rejects encrypted databases (`0A000`); import rejects
encrypted images (`55000`). Unknown export names and `temp` are `42704`.

Inside `session.update`/`view`/`transaction`, SQL COMMIT/ROLLBACK returns `2D000`
and aborts the block; direct `commit`/`rollback` refuses without aborting it. A
closure that swallows a statement error still returns `25P02` unless it recovers
through a savepoint. `db.close` refuses an open writer with `55006`.

`#query` and `#query_prepared` return a lazy `Rows` enumerable for reads. Rows have
numeric and name access; `row.to_a` and `row.to_h` are what Marshal can take. Exhausting enumeration or calling `#close` releases the
snapshot; `#rows` drains and collects the result. `columns` and `column_types` are
available before iteration, while `cost` advances as the cursor runs. `#execute`
and `#execute_prepared` eagerly collect the result and expose its final cost and
`rows_affected`. The shared corpus checks values, types, names, errors and costs;
separate host tests cover settings, callbacks, cursor lifetimes and file operations.

`Rows#stats` is a snapshot of the cursor: `actual_rows`, `actual_cost` and
`complete`. A session opened with `capture_plan: true` adds `plan` (the operators
with their estimates) and `plan_choices`, a request that
`session.prepare_with_plan(sql, request)` accepts
([plan-replay.md](../../spec/design/plan-replay.md)). A malformed, unsupported or
unavailable request is refused as the specification says. The statement runs the
requested plan, and at the end of the rows each `plan` node has the actual cost
and counts that `EXPLAIN ANALYZE` reports. A captured read of one table does not
use the loop that fuses its scan, filter and projection. A session opened with
`capture_paths: true` adds `paths`, the physical paths the read took
([api.md](../../spec/design/api.md)): a `path` label, `calls`, `rows`,
`materialized_rows` and `decoded_bytes`. This core works on one row at a time, so its
filters, projections and aggregates report only `row` labels, and `decoded_bytes`
is always unknown (−1).

An immutable `Environment` can register Ruby scalar or batch functions with
`register_function(name:, args:, returns:, ...)`. Pass it as `environment:` when
opening a database. Host functions are an explicit escape from built-in purity;
persisted expressions pin eligible functions by component identity and version.

```ruby
environment = JedNative::Environment.new.register_function(
  name: 'twice', args: ['i32'], returns: 'i32', cost: 1,
  volatility: :immutable, component_id: 'example.twice', semantic_version: 1
) { |value| value * 2 }

JedNative.memory(environment: environment) do |db|
  puts db.execute('SELECT twice(21::i32)').rows.first.first # 42
end
```

Functions are strict: a NULL argument returns NULL without calling Ruby. Overloads
match their declared argument types. For a batch kernel, pass
`batch_kernel: ->(columns, output) { columns.first.each { |v| output << v * 2 } }`
instead of a block. Each input column contains only non-NULL values. The kernel
appends one result per row; on failure, it leaves the successful prefix and raises
at the first unanswered row. Stable and immutable kernels can receive bounded
batches; volatile kernels run one row at a time. Cost, errors, and result validation
remain attached to the row's normal evaluation point.

Only explicitly selected tasks run this experiment:

```sh
mise run ruby-native:test
mise run ruby-native:page-service-test
mise run ruby-native:process
mise run ruby-native:conformance expr/arithmetic
JED_NATIVE_REPORT=/tmp/ruby-audit.json mise run ruby-native:conformance
mise run ruby-native:compare:build
mise run ruby-native:compare:verify
mise run ruby-native:compare
RUBY_NATIVE_PHASE=optimized mise run ruby-native:compare
# The TypeScript file lane needs its existing OS-lock artifact:
mise run ts:lock_build
mise run ruby-native:file-compare -- --run
# Investigate allocation/call counts separately from canonical timing:
JED_NATIVE_TIMEOUT=180 JED_NATIVE_ADDRESS_SPACE_BYTES=2147483648 \
  mise run ruby-native:bounded -- ruby --yjit bench/ruby-native/lookup_profile.rb --report /tmp/lookup.json
# General query shapes through lazy and eager prepared APIs:
JED_NATIVE_TIMEOUT=180 JED_NATIVE_ADDRESS_SPACE_BYTES=2147483648 \
  mise run ruby-native:bounded -- ruby --yjit bench/ruby-native/query_profile.rb --report /tmp/queries.json
# Expanded scalar comparison (the default benchmark plan remains unchanged):
RUBY_NATIVE_COMPARE_PLAN=bench/ruby-native/compare/scalar-plan.json \
  RUBY_NATIVE_PHASE=scalar-local mise run ruby-native:compare
# Exercise the lazy API against every corpus record, including memory limits:
JED_NATIVE_QUERY_API=query mise run ruby-native:conformance
# Force generated expression admission in one-shot conformance statements:
JED_NATIVE_COMPILATION=immediate mise run ruby-native:conformance
# Expanded runtime-compilation comparison (explicit opt-in):
RUBY_NATIVE_COMPARE_PLAN=bench/ruby-native/compare/compiled-plan.json \
  RUBY_NATIVE_PHASE=compiled-local mise run ruby-native:compare
# Fused scan comparisons, including LIMIT/OFFSET (explicit opt-in):
RUBY_NATIVE_COMPARE_PLAN=bench/ruby-native/compare/pipeline-plan.json \
  RUBY_NATIVE_PHASE=pipeline-local mise run ruby-native:compare
# Disk SQL audit; default locking is auto (page service):
JED_NATIVE_STORAGE=disk JED_NATIVE_LOCKING=exclusive mise run ruby-native:conformance
# Full benchmark adapter, using the separately prepared standard databases:
mise run ruby-native:bench bench/corpus bench/data /tmp/ruby-native.jsonl
```

The full conformance audit fails on mismatches and reports unsupported harness
files separately. It does not declare capability parity or hide missing features.
It uses eager `execute` by default. `JED_NATIVE_QUERY_API=query` explicitly selects
lazy cursors, drains within the error boundary, and records how many statements
use the scalar cursor. The runner collects rows externally through `each`, matching
the supported cores' conformance adapters. Every record uses the selected API;
mixed query-memory routing is rejected. `Rows#rows` remains an engine-owned,
budgeted collector with separate host tests. The
[cursor conformance correction](CURSOR_CONFORMANCE_FIX.md) records the adapter
fix and the buffered-result and gathered-column accounting defects it exposed.
Each corpus file runs in a separate child with a 1 GiB sampled
process-group RSS ceiling (512 MiB until the December 1 refresh, raised because
`query/statistics_estimates_p9.test` builds a 100,000-row table and peaks near
700 MB), a hard address-space ceiling of twice that, and a 10-second deadline. The task takes
one file after another. `ruby impl/ruby-native/tools/run_parallel.rb conformance [filter]` and
`run_parallel.rb tests` divide the corpus or the host tests among `JED_JOBS` workers, by default
up to eight. With several workers some files need a longer deadline, such as
`JED_NATIVE_FILE_TIMEOUT=120`. The larger address-space ceiling accommodates Ruby's unused virtual
reservations. `JED_NATIVE_MEMORY_BYTES`, `JED_NATIVE_ADDRESS_SPACE_BYTES`, and
`JED_NATIVE_FILE_TIMEOUT` explicitly override those positive limits;
`RUBY_NATIVE_ADDRESS_SPACE_BYTES` is also accepted for benchmark tooling. Timeouts,
allocation failures, and interruptions terminate the worker process group; reports
record the active SQL and peak sampled resident memory. A watchdog also stops a
worker if its supervisor dies. These harness limits are separate from SQL resource
settings and prevent a failed audit from continuing in a damaged or growing heap.
Worker output files are limited to 8 MiB. Reports retain at most 64 KiB per SQL or
error diagnostic and 4 MiB of failure details; original sizes and omitted-detail
counts make truncation explicit, while pass/failure totals remain exact.
The standard benchmark adapter isolates each workload in a capped child too. It
records failures and exits nonzero if any selected workload fails. Its explicit
limits are `RUBY_NATIVE_MEMORY_BYTES`, `RUBY_NATIVE_ADDRESS_SPACE_BYTES`, and
`RUBY_NATIVE_BENCH_TIMEOUT` (60 seconds for smoke checks, 1,800 for measurements).
`RUBY_NATIVE_WORK_MEM` explicitly changes the logical operator budget; it does not
change the worker's heap limit. `RUBY_NATIVE_BENCH_NAMES` selects exact workload names
separated by commas. Both settings are recorded in benchmark metadata. Smoke checks
execute the original setup and one measured operation; they validate answers and
are not throughput measurements. The file comparison runs canonical warmups and
iterations for primary-key reads, cold handle opens, and durable commits, sequentially
on private copies of the standard datasets.
The separate comparison uses a shared 1,000-row plan,
records raw timings and checksums, and distinguishes interpreter/YJIT/ZJIT; an
unavailable JIT is reported, never silently measured as interpreter Ruby.

The approved OpenSSL and Zlib extensions are required for digests and CRC32.

**Encryption at rest** (spec/fileformat/encrypted.md) uses the same OpenSSL binding
for AES-256, AES-256-GCM and HKDF-SHA-256 and `SecureRandom` for key material; only
XAES-256-GCM's derivation glue is written here, checked against the C2SP vectors.
Passphrase credentials stretch with Argon2id from the approved `argon2-kdf` gem
(`gem install argon2-kdf`), loaded only when a passphrase is used, so plaintext and
host-key databases need nothing beyond the standard library. A credential is passed
as `credential: JedNative::Credential.key(bytes)` or `.passphrase(text)` to
`create`, `open` and file `attach`; `change_credential(name, credential, kdf)`,
`rekey(name, credential, kdf)` and `scratch_encryption: :auto | :on` follow
spec/design/api.md. The corpus's encrypted mode is
`JED_NATIVE_STORAGE=disk JED_NATIVE_ENCRYPTED=1` (or `JED_CONFORMANCE_ENCRYPTED=1`),
writing its cost transcript to `JED_CONFORMANCE_TRANSCRIPT`. A rekey reads
each table twice, first to find the bounds of the new leaves and then to write them, so
it holds one leaf of records at a time and needs no scratch domain.

`tools/generate_catalog.rb` snapshots only
mechanical function metadata from shared spec data using the existing development
TOML parser; normal codegen never runs it. Parser, resolver, executor, codecs, and
recursive type behavior are handwritten. The file codec adapts the independent
Ruby fixture verifier's handwritten algorithms; the verifier remains unchanged.

After this experiment is persisted, future feature work must leave it frozen unless
explicitly requested. It is absent from default tests, benchmarks, and CI. See
[the experiment policy](../../spec/design/ruby-native-experiment.md).
