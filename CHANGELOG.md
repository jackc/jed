# Changelog

All notable changes to jed are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

> **Versioning during 0.x.** jed is in a public-preview phase. While the major
> version is `0`, **any release may change behavior or the on-disk file format**.
> There is no stability or compatibility guarantee until `1.0`. Treat a database
> file as readable only by the jed version that wrote it.

## [Unreleased]

### Upgrading

- **The on-disk format moves from 54 to 95** (format.md lists every step). There is no automatic migration; see the v0.3.0
  upgrade notes. Format 55 adds stored generated columns. Format 56 stores the catalog as a
  copy-on-write tree, so a commit rewrites only the catalog entries it changes: a single-row commit
  in a database with 40 analyzed tables went from about 4 ms and 1.1 MiB written to about 0.13 ms
  and 32 KiB ([catalog-tree.md](spec/design/catalog-tree.md)). Formats 57–60 add enum types,
  domains, array element typmods and `char(n)`. Format 61 stores a `numeric(p,s)` scale as a signed
  value and gives `numeric(p,s)` columns with `19 ≤ p ≤ 38` a 16-byte fixed-width slot. Format 62
  marks virtual generated columns. Format 63 adds materialized views. Format 64 makes GIN array
  indexes record rows holding an empty array, so `<@` and `= '{}'` can use them. Format 65 lets a
  GiST index be partial without backing an `EXCLUDE` constraint. Format 66 adds the `time` type.
  Format 67 adds host types (type code 25). Format 68 records each host type's layout class. Format
  92 lets an array or range column have a default. Format 94 stores the length of a text, `bytea` or
  `json` value inside an array, a composite or a constant default as a varint, which fixes the data
  loss described under Fixed. Format 95 fills a GiST node with as many entries as fit its page, where a
  node held at most four ([gist.md §4.1](spec/design/gist.md)).
- **A GiST index rejects a key too large for two of its covers to share a page** (`54000`), about 2 KB for
  a range end at the default page size, or for its entry to fit one page.
- **`GENERATED ALWAYS AS (expr)` without `STORED` or `VIRTUAL` now creates a virtual generated
  column**, PostgreSQL 18's default. Until this release jed rejected that form (`0A000`), so no
  statement that used to succeed changes meaning; write `STORED` to keep a computed value on disk.
- **The Go core requires Go 1.28 or later.** Packed integer aggregates use the standard
  library's `simd` package by default. Go binds the standard library's `uuid.UUID` as a `uuid`
  parameter and scans a `uuid` column into `*uuid.UUID`.
- **The page-service protocol moves to version 2** (a client commit's table set, commit notices).
  Processes of this release refuse a version-1 peer (`0A000`); the format change already requires
  every process sharing a file to run this release.

### Added

- **Group commit: a commit can wait until it is durable without holding up the next writer**
  ([validated-cow.md §4.2](spec/design/validated-cow.md), [api.md §2.11](spec/design/api.md)). On a
  database opened with `synchronous` off, a session whose commit durability is `local` gets each
  commit back once a flush covers it, and commits that arrive during a flush share the next one. The
  host also gets `durable_version` (the newest commit known durable), `wait_durable` and `flush`.
  Other sessions can read such a commit before it is durable. In TypeScript, which has one engine
  thread, a `local` commit flushes before it returns and costs what `synchronous` on costs. The
  setting has no SQL form. Not available to a process that reaches the file through another
  process's handle.
- **`UPDATE … FROM`, `DELETE … USING` and target aliases** ([grammar.md §64](spec/design/grammar.md)):
  join the target of an `UPDATE` or `DELETE` to tables, subqueries, views or CTEs. A target row that
  several source rows match is changed once, by the first match in source order.
- **`TRUNCATE`** ([grammar.md §65](spec/design/grammar.md)) with table lists, `RESTART IDENTITY` and
  `CASCADE`. It is transactional and needs the `DELETE` privilege.
- **Defaults on array and range columns** ([constraints.md §2](spec/design/constraints.md)):
  `tags text[] DEFAULT '{}'`. Only `DEFAULT NULL` was accepted before.
- **`generate_series` over `timestamp` and `timestamptz`** with an `interval` step, and an optional time
  zone ([functions.md §10](spec/design/functions.md)). A `date` argument needs a cast.
- **More PostgreSQL syntax** ([grammar.md](spec/design/grammar.md)): `IS [NOT] TRUE / FALSE / UNKNOWN`;
  `TRIM(BOTH … FROM …)`; `*` beside other select items (`SELECT *, a + 1`); `FETCH FIRST n ROWS ONLY`,
  `OFFSET n ROWS` and `LIMIT ALL`; `E'…'` escape strings; the integer bitwise operators `&`, `|`, `#`,
  `~`, `<<` and `>>`; and `DROP INDEX IF EXISTS` with a list of names.
- **Host types, casts, operators and GiST operator classes**
  ([host-types.md](spec/design/host-types.md)): a host registers its own scalar types on the
  `Environment` (a text input and output; values compare and sort by their canonical bytes), casts
  between them and other types, overloads of existing binary operators over them (with the new
  `<<=` and `>>=` tokens), and a GiST operator class that lets `CREATE INDEX … USING gist` accelerate
  those operators. `CREATE INDEX` accepts an operator-class name after a key. A file reopened
  without a type it uses opens; statements that need the type fail `XX002`. Each core ships an
  example extension implementing PostgreSQL's `inet` and `cidr` with `inet_ops`.
- **Host types of an integer or fixed-width bytes layout**
  ([layout-classes.md](spec/design/layout-classes.md), [host-types.md §2.1](spec/design/host-types.md)):
  a host type may register class `int16`, `int32`, `int64` or `bytes(n)` instead of variable-length
  bytes. It then stores, keys, plans and costs exactly like `i16`/`i32`/`i64` or a fixed `n`-byte
  value (`bytes(16)` is byte-for-byte a `uuid`), host code sees integers as integers, and without a
  GiST operator class of its own it takes the scalar `=` GiST opclass the built-ins use.
- **The `time` type** ([time.md](spec/design/time.md)): a time of day in microseconds,
  `00:00:00` to `24:00:00`, with `time(p)`, the `TIME '…'` literal, `time − time`,
  `time ± interval`, `date + time`, casts to and from `text`, `timestamp`, `timestamptz` and
  `interval`, `EXTRACT` / `date_part`, `make_time`, keys, indexes, arrays and composites.
  `time with time zone` (`timetz`) is not implemented and is `0A000`.
- **`LOCALTIME`, `LOCALTIMESTAMP` and the clock precision forms** `CURRENT_TIMESTAMP(p)`,
  `LOCALTIMESTAMP(p)` and `LOCALTIME(p)` ([functions.md §12](spec/design/functions.md)).
  `CURRENT_TIME` is `0A000`.
- **The `timestamp(p) with[out] time zone '…'` and `time(p) without time zone '…'` typed literals**
  ([grammar.md §14](spec/design/grammar.md)).
- **Benchmarks: cross-engine concurrent readers, a larger-than-pool lane and a durable-commit
  batch-size sweep** ([benchmarks.md §11](spec/design/benchmarks.md)). The Go PostgreSQL and SQLite
  harnesses gained reader pools; `cache_bytes` opens a lane's jed dataset with a small page cache;
  and a `write_durable` lane with `batch = N` commits N rows per fsync.
- **Pivoted query synthesis in the metamorphic sweep** ([conformance.md §8.1](spec/design/conformance.md)):
  the `pqs` scenario draws random integer, text and boolean expressions, evaluates them in the
  harness (`scripts/pqs.rb`) and checks each rectified predicate's exact rows and each projected value
  on every core. `mise run corpus:norec_sweep` runs it with the other relations;
  `ruby scripts/norec_gen.rb --scenarios pqs` runs it alone.
- **Coverage-guided fuzzing of SQL text** ([conformance.md §9](spec/design/conformance.md)): Go
  `testing.F` targets for the parser and for whole scripts through the executor, checked by the
  integrity check. `mise run fuzz:sql [time]` seeds them from the conformance corpus. Rust and
  TypeScript fuzzers wait on a dependency approval.
- **Change notifications** ([change-notifications.md](spec/design/change-notifications.md)): a
  host-installed commit hook receives, after each commit, the database, its new `txid` and the
  tables the commit changed, in commit order and with no lock held; `data_version(database)` returns
  the newest visible `txid`, for a cheap "has anything committed since" check. Both see commits
  other processes make through the page service, with their tables: a client commit carries its
  table set to the owner, and the owner pushes each commit to clients that installed a hook, so an
  idle client hears of it at once. Rust
  `Database::set_commit_hook` / `data_version`, Go `SetCommitHook` / `DataVersion`, TS
  `setCommitHook` / `dataVersion` on the synchronous core; the TS async runtime does not expose them
  yet.
- **The integrity check re-checks more constraints** ([integrity-check.md §3.4](spec/design/integrity-check.md)):
  the `constraints` pass now reports a NULL in a `NOT NULL` composite field (`not_null_violation`),
  a value its domain's `NOT NULL` or `CHECK` rejects (`domain_violation`, or `domain_check_error`
  when the check raises), and rows an `EXCLUDE` constraint forbids together
  (`exclusion_violation`). On the owner of an encrypted database, the live check reports a key
  block altered at rest (`key_block_mismatch`, §3.1).
- **jed-migrate all-or-nothing runs.** An opt-in single-transaction mode runs a whole migrate run in
  one transaction, so the database reaches the target version or is left unchanged
  ([migrate/design.md §6.3](migrate/design.md)): `Options.SingleTransaction` (Go),
  `Options::single_transaction` (Rust), `singleTransaction` (TS), and `jed migrate
  --single-transaction`. A down run through an irreversible migration is refused before anything
  runs. Each step still commits on its own by default.

- **The integrity check finds more damage** ([integrity-check.md](spec/design/integrity-check.md)): a
  new finding, `leaf_not_canonical`, reports a table or index leaf that is not the writer's own
  encoding of its keys and values (a shorter key prefix than the longest shared one, or a column
  region in a larger kind than the smallest that fits); the live check reads each page's commit
  stamp against recovery's window, so a page left over from an older commit reports
  `manifest_page_mismatch`; and a page-service owner refuses (`08P01`) a client commit whose pages
  do not carry that commit's own stamp ([manifest-crc32.md §4](spec/design/manifest-crc32.md)).
- **More GiST indexes, and `EXCLUDE` on temporary tables** ([gist.md](spec/design/gist.md)): a
  partial GiST index (`CREATE INDEX … USING gist (col) WHERE …`) serves a query whose `WHERE`
  implies its predicate, as the backing index of a partial `EXCLUDE … WHERE` now does too; a GiST
  index can have up to 32 columns (`USING gist (room, during)`) and serves a query that constrains
  every one of them, as the backing index of a multi-column `EXCLUDE` now does too; and temporary
  tables take GiST indexes and `EXCLUDE` constraints (previously `0A000`).
- **GIN indexes accelerate more queries** ([gin.md](spec/design/gin.md)): array containment in the
  other direction (`col <@ ARRAY[…]`, and `col = '{}'`); an `OR` of GIN-indexable conditions,
  unioned across indexes; conditions on several columns of one multi-column GIN index, gathered
  together; query operands taken from an outer query (correlated) or from an earlier table in the
  same `FROM`; and arrays of enums, of composite types, of `jsonb`, and of `char(n)`/`bpchar`.
  `jsonb[]` element keys are now pinned bytes shared by every core
  ([encoding.md §2.13](spec/design/encoding.md)).
- **Materialized views:** `CREATE MATERIALIZED VIEW … [WITH [NO] DATA]`, `REFRESH MATERIALIZED VIEW
  [CONCURRENTLY] … [WITH [NO] DATA]`, `ALTER MATERIALIZED VIEW … RENAME`, and `DROP MATERIALIZED
  VIEW`, with indexes, `ANALYZE`, dependency tracking, and the `jed_matviews` catalog. Reading an
  unpopulated one is `55000`. `CONCURRENTLY` checks PostgreSQL's conditions and then refreshes
  normally, since jed's readers never wait for a writer
  ([materialized-views.md](spec/design/materialized-views.md)). The CLI's `--dump` recreates them
  and refreshes the populated ones, as `pg_dump` does.
- **Generated columns:** `GENERATED ALWAYS AS (expr) STORED`, and virtual ones
  (`GENERATED ALWAYS AS (expr) [VIRTUAL]`), which are never stored and read as their expression,
  with PostgreSQL 18's rules: no keys, indexes or foreign keys on a virtual column, and no domain or
  user-defined type in it. `ALTER COLUMN … SET EXPRESSION`, `ALTER COLUMN … TYPE` of a generated
  column, and a generated `ADD COLUMN` over a column the same statement adds. `jed_columns` gains
  `generation_kind` ([generated-columns.md](spec/design/generated-columns.md)).
- **Enum types:** `CREATE TYPE … AS ENUM`, `ALTER TYPE … ADD VALUE`, and `enum_first`, `enum_last`
  and `enum_range` ([enum.md](spec/design/enum.md)).
- **Domains:** `CREATE DOMAIN`, `ALTER DOMAIN` and `DROP DOMAIN`, with `NOT NULL` and `CHECK`
  enforced wherever a value is assigned or cast to the domain ([domain.md](spec/design/domain.md)).
- **Storable `jsonpath`** ([jsonpath.md §1](spec/design/jsonpath.md)), as in PostgreSQL: a
  `jsonpath` column, a `jsonpath[]` column, a composite field and a domain over `jsonpath` hold
  paths, each stored as its canonical text (`'$.a'` reads back `$."a"`; format 75). A stored path
  works wherever a path does and is compiled each time it is evaluated; like `json` it is neither a
  key nor comparable. A `jsonpath` bind parameter now accepts text as well as a path value, and a
  host function's `json` or `jsonpath` result is read through the type's input (`22P02` / `42601`)
  instead of being trusted.
- **Array element typmods:** `numeric(p,s)[]`, `varchar(n)[]`, `timestamp(p)[]`,
  `timestamptz(p)[]` and `interval(p)[]` apply the modifier to every element
  ([array.md §13](spec/design/array.md)).
- **`char(n)` / `character(n)`** (`bpchar`), the blank-padded character type
  ([bpchar.md](spec/design/bpchar.md)).
- **Negative and above-precision `numeric` scales**, as in PostgreSQL 15+: `numeric(5,-2)` rounds to
  hundreds and `numeric(2,5)` holds values below 0.001; the scale ranges from −1000 to 1000 whatever
  the precision ([decimal.md §2](spec/design/decimal.md)).
- `generate_series(numeric, numeric[, numeric])`.
- Typed literals with a type modifier, such as `INTERVAL(2) '1.2345'`.
- **`DROP INDEX db.name`:** a database qualifier (`main.`, `temp.`, or an attached database), resolved
  as `REINDEX INDEX`'s is ([indexes.md §2](spec/design/indexes.md)).

### Changed

- **A bare string literal takes its type from its neighbours in `CASE`, `COALESCE`,
  `GREATEST`/`LEAST`, `ARRAY[…]`, `VALUES` and `UNION`/`INTERSECT`/`EXCEPT`**
  ([types.md §5](spec/design/types.md)), as in PostgreSQL, when that type is a date/time type,
  `interval`, `uuid`, `bytea`, a JSON type, an enum, an array or a range:
  `COALESCE(due_date, '2025-01-01')` is a `date` and `ARRAY['…'::uuid, '…']` a `uuid[]`, where both
  used to be `42804`. A malformed literal raises its type's input error. Beside a number or a
  boolean the literal stays text and the statement is still `42804`. Separately, a word PostgreSQL
  reserves no longer reads as the type of a typed literal, so `CASE 'x' WHEN 'x' THEN 1 END` is a
  simple `CASE` instead of a syntax error ([grammar.md §36](spec/design/grammar.md)).
- **Host types are planned and metered like `bytea`** (step 0 of
  [layout-classes.md](spec/design/layout-classes.md)). A comparison, `IN` list, `= ANY` or join on a
  host-typed primary key or B-tree index key now seeks the index instead of scanning the table, and
  `host_col = constant` is evaluated on the stored bytes. A host function, operator or cast
  registered `immutable` is folded when its arguments are constants, so it no longer charges its
  declared cost on every row. Comparing two host values charges `varlen_compare` as a `bytea`
  comparison does, so long host values cost more units than before. A registered implicit cast now
  reconciles `IS [NOT] DISTINCT FROM`, `NULLIF`, `IN (subquery)` and `op ANY/ALL` as it already did
  `=`, and a registered cast to `numeric(p,s)` or `timestamp(p)` applies the modifier.
- **`INSERT … ON CONFLICT DO UPDATE` through a view updates only a row the view shows**
  ([views.md §15.7](spec/design/views.md)), matching PostgreSQL 18.7. A conflicting existing row
  that fails the `WHERE` of any view in the chain now raises `55000` *conflicting row is not
  visible through view*, before `SET` or `DO UPDATE WHERE` runs; earlier releases updated it.
  `DO NOTHING` still skips such a row.
- **Unknown-typed arguments reach more functions** ([functions.md §9.1](spec/design/functions.md)). A
  bare `NULL` or untyped `$N` now resolves against host-registered functions and takes the parameter's
  declared type; built-in overloads still decide first. It also resolves against the array and range
  functions, the range constructors' flags, and `jsonb_set` / `jsonb_set_lax` / `jsonb_insert` /
  `json_object`. A placeholder typed earlier in the statement keeps that type in a later function
  argument: `SELECT $1::i64, abs($1)` now works. `array_append($1, $2)` is a `text[]`, and
  `array_ndims(NULL)` is now `42804`, as in PostgreSQL.
- **An in-memory attachment's commits advance its version**, as a file attachment's do, so its
  serialized image carries the advanced txid and the integrity check sees a racing commit
  ([integrity-check.md §2](spec/design/integrity-check.md)).
- `DROP SEQUENCE` of an identity column's sequence now raises PostgreSQL's error, *cannot drop
  sequence s because column c of table t requires it*, with the hint *You can drop column c of table
  t instead.* This also applies with `CASCADE`, which used to be `0A000`. A `DROP SEQUENCE` list now
  resolves every name before checking dependencies, so a missing name is `42P01` even when listed
  after a sequence the drop refuses ([error-fields.md §11.9](spec/design/error-fields.md)).

- **`MIN` and `MAX` over `text`, `char(n)` and `bytea` are metered.** Each comparison of an
  aggregate fold now charges what the same comparison costs in `GREATEST`/`LEAST`: `varlen_compare`
  by the shorter operand's length, or `collate` by both operands' code points under a collation.
  A query folding long strings costs more units and can now reach `max_cost`; other types' folds
  are unchanged ([cost.md §3](spec/design/cost.md)).
- **More writes keep a large value's stored chain instead of reading and rewriting it.** An
  `ON CONFLICT DO UPDATE` that leaves a large column alone, a table rewrite (`ALTER TABLE … ADD
  COLUMN … DEFAULT`, `DROP COLUMN`, a type change of another column), and later statements on a
  small table whose single leaf stays in memory after its commit now carry the existing overflow
  chain over unread, as an ordinary `UPDATE` already did. Results and file bytes are unchanged
  ([large-values.md §15.2](spec/design/large-values.md)).
- **An index is walked backward to serve the reverse of its order.** `ORDER BY a DESC` (NULLs first)
  now reads an `ASC` index on `a` without sorting, and `ORDER BY … DESC LIMIT n` stops after `n`
  entries; rows with equal keys still come in primary-key order. The `ORDER BY` may also continue
  past the index keys with a leading primary-key prefix. EXPLAIN shows `index order: <index>
  (reverse)` ([indexes.md §11.1](spec/design/indexes.md)).
- **A range, array, composite or enum index key after the equality prefix no longer blocks a
  lookup.** An index on `(a, span)` now serves `WHERE a = 1`, `a > 47`, `a IN (…)` and an
  index-nested-loop on `a`, stepping over the container key ([indexes.md §5.1](spec/design/indexes.md)).
- **The partial-index prover handles `NOT`, booleans, mixed integer/decimal constants and bound
  parameters.** A predicate `NOT q` is implied when the `WHERE` makes `q` false (PostgreSQL's
  refutation rules, so `deleted = false` implies `NOT deleted` and `status = 'a'` implies
  `NOT (status IN ('c', 'z'))`); a bare boolean column means `= true`; `price > 2.5` implies
  `price > 0`; and a `$N` counts as its bound value, which makes such a statement plan per value
  ([indexes.md §9.1](spec/design/indexes.md), [estimator.md §6.1](spec/design/estimator.md)). On an
  integer column, `ON CONFLICT … WHERE amt > 0.5` now infers a partial arbiter `WHERE amt > 0` where
  PostgreSQL raises `42P10`.
- **`x IN (…)` lists are no longer capped at 1000 elements.** An `IN` list now plans as one flat
  node rather than a chain of `OR`s, with the same costs, EXPLAIN text and index lookups. The limit
  is now an expansion bound: the list length times the tokens of `x` may not exceed 1 048 576
  (`54001`); over a bare column the default 1 MiB `max_sql_length` binds first. Planning stays linear,
  and a 200 000-element list runs within each core's stack budget
  ([cost.md §7f](spec/design/cost.md)). The partial-index prover now checks an `IN` list against an
  `IN` or `OR` predicate element by element. Its answers are unchanged except when its step budget
  runs out ([indexes.md §9.1](spec/design/indexes.md)).
- **`DISTINCT ON` can skip its sort and stop early.** When the primary-key order, or the walk of an
  index the `WHERE` bounds, already yields the sort order, duplicates are dropped as rows stream, so
  `LIMIT` stops the scan once it has its rows ([planner.md §4](spec/design/planner.md)).
- **An outer `WHERE` moves into a `DISTINCT ON` subquery, CTE or view** when it reads only the
  `DISTINCT ON` key columns, as in PostgreSQL. It then filters before the duplicates are dropped and
  can bound the body's scan ([planner.md §3.2](spec/design/planner.md)).
- **More errors carry PostgreSQL's `detail` and `position`** ([error-fields.md](spec/design/error-fields.md)):
  - malformed array, range, and JSON input (`22P02`) and `numeric field overflow` (`22003`) carry
    PostgreSQL's Detail sentence;
  - a `DROP` refused with `2BP01` lists every dependent object in its Detail
    (`view v depends on table t`), one per line;
  - a column of a table hidden behind a join alias gets PostgreSQL's
    *cannot be referenced from this part of the query* Detail;
  - collation conflicts (`42P21`) and a `CAST` of a non-literal are positioned where PostgreSQL puts
    them.
- **Array, range, and JSON input follow PostgreSQL's parsers** (messages and acceptance):
  - a bad array literal reports `malformed array literal: "…"` with the input, and the dimension
    decoration accepts `[u]`, signed bounds, and whitespace before `=`;
  - `{{}}` is the empty array, `N\ULL` is the string `NULL`, an escaped trailing space is kept,
    and `{a"b"}` is now rejected;
  - a range bound is passed to the element input as written, so quotes may appear anywhere in it;
  - a JSON or JSONB syntax error is `invalid input syntax for type json`;
  - a `numeric(p,s)` overflow is `numeric field overflow`.
- **`ON CONFLICT` inference follows PostgreSQL further:** a target element may be an expression
  matched against a unique expression index (`ON CONFLICT (lower(email))`, `((a + b))`), every
  inferable unique index is an arbiter (so several partial unique indexes implied by one `WHERE`
  arbitrate together, where jed used to take only the first), and through an updatable view the
  elements and the `WHERE index_predicate` are written in the view's columns — a computed view
  column now infers a unique index on its expression, and the `WHERE` no longer raises `0A000`
  ([upsert.md §2](spec/design/upsert.md)).
- **`WITH RECURSIVE` accepts PostgreSQL's wider recursive terms:** a set operation
  (`anchor UNION (SELECT … FROM c UNION SELECT …)`, `INTERSECT`, and `EXCEPT` with the reference on
  its left), and a self-reference inside a `FROM` derived table or a nested `WITH`, with
  PostgreSQL's `42P19` rules for where the reference may sit. A `RECURSIVE` list is ordered by its
  dependencies, so a CTE may read one declared after it; a cycle between CTEs is now PostgreSQL's
  `0A000` (*mutual recursion between WITH items is not implemented*) instead of `42P01`
  ([recursive-cte.md](spec/design/recursive-cte.md)).
- **`DROP TYPE` and `DROP DOMAIN` refuse (`2BP01`) while a stored expression names the type** in a
  cast or typed literal: a column `DEFAULT`, a `CHECK`, a stored generation expression, an
  expression index key or partial-index predicate, or another domain's default or check, as in
  PostgreSQL. Before this change the drop succeeded and left the expression failing (`42704`) when
  next used. `CASCADE` of such a type is `0A000`. `ALTER DOMAIN … RENAME TO` is now refused only
  when a stored expression names the domain as a type, not when a column merely shares its name
  ([composite.md §7](spec/design/composite.md)).
- **`numeric(p,s)` columns with `19 ≤ p ≤ 38` use a 16-byte fixed-width slot** instead of the
  variable-length form: scans of such columns run up to about 20% faster in the Rust and Go cores, and a
  table of typical values is about 15% larger on disk ([decimal.md §6a](spec/design/decimal.md)).
- **Plan-time constant folding.** Constant subexpressions are evaluated once while planning and
  charge no cost; folded constants can also bound an index scan ([planner.md §3.7](spec/design/planner.md)).
  Folding covers:
  - every clause that evaluates an expression per row: `UPDATE`, `ON CONFLICT … DO UPDATE` and
    `MERGE` assignments, `INSERT … VALUES` slots, `RETURNING`, `CHECK`, column `DEFAULT`s, and
    `ORDER BY`, `GROUP BY` and window keys (`INSERT INTO c VALUES (2, 10 + 1)` now costs what
    `VALUES (2, 11)` costs);
  - `CASE` and `COALESCE` arms: a constant `FALSE`/`NULL` condition or `NULL` argument is dropped
    and a constant `TRUE` condition or non-`NULL` argument ends the expression, so
    `WHERE COALESCE(NULL, id) = 2` uses the primary key;
  - calls of built-in functions that cannot raise (`length`, `lower`, `upper`, `left`, `strpos`,
    `md5`, `sha256`, `sign`, …) with a result of at most 1 KiB, and `LIKE` / `ILIKE`;
  - `date`, `timestamp` and `interval` arithmetic, comparisons and casts to text.

  Statements with such constant parts report a lower cost.
- **More predicates move toward the tables they filter** ([planner.md §3.5](spec/design/planner.md)):
  integer `/` and `%` by a literal or bound divisor other than `0` and `-1`; regular-expression
  matches whose pattern compiles at plan time; `left`, `right`, `to_hex`, `sign`, `scale`,
  `min_scale`, `trim_scale`, `uuid_extract_version`, `uuid_extract_timestamp`, the SHA-2 digests and
  `pi`; and `date`, `timestamp` and `interval` casts to text. A cost-chosen hash join may now check
  any such condition as part of its `ON` on matched pairs, not only column comparisons.
- **Uncorrelated subqueries run at most once, on first use**, in every clause of a query (inside a
  derived-table, view or CTE body they still run with the body). One that no row reaches no longer
  raises an error or charges cost, as in PostgreSQL.
- **Strict function calls evaluate every argument** before a NULL argument yields NULL, as in
  PostgreSQL: `n || (1 / z)::text` with `n` NULL and `z` zero now raises `22012`.
- **Range estimates interpolate within histogram buckets** for integer, decimal, date and timestamp
  columns, so plans over analyzed tables may change ([statistics.md §6.2](spec/design/statistics.md)).
- **Go API (breaking).** The Go package follows Go conventions ([api.md §11.8](spec/design/api.md)):
  - `Open(path, OpenOptions)` replaces `OpenDatabase` and `OpenDatabaseWithOptions`;
    `Create` and `Deserialize` replace `CreateDatabase` and `DeserializeDatabase`.
  - `Begin(ctx, TxOptions) (*Transaction, error)` and `BeginFunc(ctx, TxOptions, fn)` on
    `Database` and `Session` replace `View`, `Update`, `ReadSession`, `WriteSession` and
    `Session.Begin(ctx, writable)`. `Transaction.Commit` and `Rollback` take a context, and
    `Session.Close` returns an error.
  - Size and count limits share one rule: `0` is the default and `jed.Unlimited` removes the
    limit. Session setters return an error; `IntegrityUnlimited` is now `Unlimited`.
  - `Attach`, `Compact`, `Rekey`, `ChangeCredential`, `Serialize`, `UpgradeCollations` and
    `SetDefaultCollation` take a context; `Attach` takes `AttachOptions`.
  - Initialisms are spelled in one case (`SQLState`, `JSONNode`, `UUIDValue`, …).
  - `Value` hides its fields: use `Kind()`, `Scan` and `String` (was `Render`). `Decimal`,
    `Interval` and `Value` no longer export engine internals.
- **Cost of secondary-index lookups.** A new cost unit, `index_fetch` (weight 32,
  [cost.md §3](spec/design/cost.md)), is charged for each table row fetched after a secondary
  B-tree, GIN or GiST index finds it. Queries that fetch rows this way report a higher cost and
  reach a `max_cost` ceiling sooner. The planner now prefers a full scan unless an index admits a
  small share of the table: before this change it chose a secondary-index range up to about 50%
  selectivity, 2–20× slower than the full scan.
- **Cost of primary-key point lookups.** A whole-key primary-key lookup (`WHERE id = 5`, each
  point of an `IN` list or `= ANY`, each probe of an index nested loop or correlated subquery into
  a primary key) now charges one `index_fetch` too, hit or miss, when the table's B-tree has more
  than one leaf ([cost.md §3](spec/design/cost.md)). A lookup into a table that fits one leaf page
  charges none: it reads the page a full scan would, so small tables keep their point lookups. A
  primary-key range, a composite-key prefix and adjacent points merged into one range charge none.
  On larger tables, big `IN` lists and index-nested-loop joins now compete with full scans and
  hash joins on the same terms as secondary-index lookups.
- **Planning reads more values** ([estimator.md](spec/design/estimator.md)):
  - an uncorrelated subquery inside a derived table, view, `LATERAL` or CTE body runs once when the
    body is set up, so a key-bound `IN (SELECT …)` there probes the key instead of scanning
    ([cost.md §3](spec/design/cost.md) "Subqueries");
  - a subquery in an `INSERT … VALUES` slot is planned with the bound parameter values, as a
    `SELECT` is (estimator.md §6.1);
  - an analyzed partial index's scan estimates its rows from the predicate columns' statistics
    rather than a fixed fraction ([indexes.md §9.2](spec/design/indexes.md));
  - `f64key = ANY('{…}'::f32[])`, and an `f64[]` against an `f32` key, now bound the key: each
    element converts exactly to the key's type, and one no `f32` holds contributes no point;
  - an `IN` list or `= ANY` of constants estimates its primary-key lookups after merging adjacent
    keys, as execution does: `id IN (1, 2, 3)` is one range, not three lookups;
  - `ORDER BY … LIMIT n` over a filtered scan expects to read up to the `n`-th of its estimated
    survivors, spread evenly through its input, and all of it when fewer than `n` are expected, close
    to PostgreSQL's LIMIT costing; a primary-key point set is no longer beaten by an ordered scan
    that reads hundreds of rows; an `IN (SELECT …)` not yet run estimates as a list of
    `default_array_elements` values in the WHERE too, matching its point lookups;
  - when two access paths tie on estimated cost, one that provably reads nothing wins;
  - a comparison of an `i16` or `i32` column with an integer outside its range is no longer
    estimated from a wrapped value, and an index or primary-key range reads nothing when the value
    excludes every row: `count(*)` over `k < 3000000000` on a 600-row indexed `i32` column costs 40
    instead of 21602 ([statistics.md §6](spec/design/statistics.md),
    [indexes.md §5.1](spec/design/indexes.md)).

### Fixed

- **TypeScript: a serving owner's idle flusher could flush without the writer gate.** A process
  that opened a file as its page-service owner (the common case) ran its timed flush beside the
  service thread's own flushes and client commits; only an owner promoted later took the gate.
- **Rust, Go: `lock_timeout_ms` now bounds the wait for the writer gate inside one process.** A writer
  waiting behind another session of the same handle waited without limit, whatever the setting; it
  now fails `55P03` at the timeout, as it already did when waiting on another process
  ([locking.md §7.1](spec/design/locking.md)).
- **A text, `bytea` or `json` value over 65535 bytes inside an array or a composite was stored with
  the wrong length**, and read back short with no error (a 70,000-byte element came back as 4,464
  bytes). A constant column default that long made the file unopenable. Format 94 stores these lengths
  as varints.
- **Go: a virtual column of an unmatched `LEFT JOIN` row keeps its type.** On a database file its values
  could be cut to 16 bits, or the query could panic ([generated-columns.md §5.3](spec/design/generated-columns.md)).
- **`ORDER BY` a position counts the columns a qualified star produces.** `SELECT v.*, x … ORDER BY 2`
  sorted by the wrong column or raised `42601` ([grammar.md §8](spec/design/grammar.md)).
- **`lag`, `lead` and `nth_value` read their offset for each row.** An offset or `n` that is a column was
  read once, from the partition's first row ([window.md §4](spec/design/window.md)).
- **The JSON record functions no longer cut a long string to fit.** `jsonb_to_record(…) AS x(a varchar(3))`
  and the `populate` forms raise `22001`, as a stored value does ([json-table.md](spec/design/json-table.md)).
- **A `DROP` list needs permission for everything it names.** With only `allow_temp_ddl`, listing a
  temporary object beside a persistent one dropped both ([temp-tables.md §5](spec/design/temp-tables.md)).
- **`(t).name` over a table is the column `t.name`.** It uses indexes, groups and sorts as the column does,
  and builds no record ([grammar.md §15](spec/design/grammar.md)).
- **`ALTER COLUMN … TYPE` keeps defaults that load again**, and applies the length of a domain over
  `varchar(n)` instead of cutting values to fit ([alter.md §3.3](spec/design/alter.md)). A default under a
  quoted type name could stop working after the file was reopened.
- **`RETURNING old.…` / `new.…` is NULL for a row version that does not exist**, a view's computed columns
  and a `MERGE`'s virtual generated columns included ([generated-columns.md §5.3](spec/design/generated-columns.md)).
- **TS: `rekey` to an encrypted layout no longer fails `XX001` on a database with a GiST index**
  ([encrypted.md §12](spec/fileformat/encrypted.md)). A rekey rebuilds the database in a scratch
  domain that reclaims its own dead pages, and TypeScript's reclaimed list included pages 2 and 3,
  which an encrypted layout reserves for its key block. A GiST node written to one was refused as an
  invalid page reference. The rekey failed before replacing the file, so the database was untouched
  and stayed usable under its old key; rekeys that succeeded wrote correct files. Go and Rust were
  not affected (`sim/regress/encryption-rekey-gist-key-block-pages.sim`).
- **A join of three or more relations applies every `ON` condition** ([estimator.md §10.1](spec/design/estimator.md)).
  Three planner faults could give wrong rows:
  - An `ON` that reads only its own relation, such as `a JOIN b ON b.v * 2 > 3 JOIN c ON c.id = b.id`,
    was dropped in every core when the search started from that relation.
  - In Rust and Go, an `ON` that reads a relation only inside a correlated subquery
    (`p JOIN q x ON (SELECT p.a > 3) JOIN q z ON true`) could run before that relation was joined.
  - In Go, a column read only in an array subscript (`x.r[p.a]`) was invisible to the planner. Such an
    `ON` could run too early, a subquery correlated only through a subscript panicked, and a subquery
    inside a subscript was run again for every row.
- **An equality ANDed with an OR on the same key column no longer loses rows** ([cost.md §3](spec/design/cost.md)).
  When the OR held a range, as in `k = 5 AND (k = 1 OR k > 0)`, a lookup through a secondary index, a
  composite primary key or an index-nested-loop join probed the range's lower bound as if it were an
  equality. `SELECT` returned too few rows, `UPDATE` and `DELETE` missed rows, and the Go core could
  fail with `XX001`.
- **Two bounds on the same side of an analyzed key now estimate alike in every core**
  ([statistics.md §6](spec/design/statistics.md)). For `k > 5 AND k > 9`, Go priced the index scan
  from the last bound and Rust and TypeScript from the first, so plans, estimates and costs could
  differ. All three now use the tightest bound, which also stops a redundant loose bound from
  turning an index scan into a full scan.
- **An environment with host types no longer changes a built-in statement's plan or cost.** When
  a host type was registered, an aggregate under a cast to a built-in type (`sum(x)::text`) or
  under an operator symbol a host overloads (`sum(x) + 1` with `inet` loaded) was collected twice,
  so the statement folded each such aggregate twice and charged for it
  ([host-types.md §5](spec/design/host-types.md)).
- **A table whose composite column nests the full 32 levels accepts rows again.** Inserting into it,
  or checking its integrity, failed with `54001` "domain check plans nest more than 32 levels deep",
  because the domain-check depth guard counted every composite level as a domain plan. The guard now
  counts only nested domain checks, the case it exists for ([domain.md §3](spec/design/domain.md)).
  The new SQL fuzzer found it.
- **`jed --dump` writes sequences** ([cli.md §3](spec/design/cli.md)): every standalone sequence
  with its options and current value, and a `serial` column as its pseudo-type with its owned
  sequence's name, options and counter restored. A replayed `serial` default used to name a
  sequence the dump never created.
- **`ALTER COLUMN … TYPE` stores a converted default in canonical form**, `cast ( old as type )`,
  as the same `DEFAULT` written by hand stores it, instead of `CAST ( old AS type )`.
- **TS: opening and closing a file database in a loop no longer piles up resident memory**
  ([page-service.md §14](spec/design/page-service.md)). Each open with the default `locking: "auto"`
  shares ~1.2 MiB of state with the page-service worker, and V8 frees a closed owner's copy only
  after both threads collect it, which shared memory never prompts. That memory is now committed
  only as it is touched, so a closed owner holds a few KiB until it is collected. The TS disk-mode
  conformance walk, which reopens before every record, went from 6.6 GB to 1.7 GB peak RSS.
- **Commit-path races around the resident remap list** ([deferred-interior.md §9.11](spec/design/deferred-interior.md)).
  A page client's commit that its owner refused after the commit had planned (a revoked write,
  `25P03`) left that commit's remap list installed in every core, so the client's next commit could
  publish an interior naming a leaf of another tree (`XX001` at the next read). A failed commit now
  always restores the list it replaced (`sim/regress/service-revoked-commit-remap.sim`). In Go, a
  page client's integrity check read the live list instead of the one pinned with its snapshot,
  and could report `row_count_mismatch` when the owner committed during the check. In Rust, a page
  client adopting a newer generation while a local commit was finishing could have that commit put
  back the older list. And in every core, a revocation that reached a page client at a page read
  inside its commit (rather than at the commit's send) left the handle failing every later commit
  with `58030` until it was reopened; that commit is now known not committed, and the handle stays
  usable.

- **Go: a lookup on a `date` key compared with a `date` literal found no rows.** A primary-key or
  secondary-index bound such as `WHERE d = DATE '2011-08-13'` (or `d = '2011-08-13'`, or a range on
  `d`) encoded no key in the Go core, so an equality returned nothing. Rust and TypeScript were
  correct (`query/date_key_lookup.test`).
- **A page client resolving a lost commit acknowledgement resumes at a deterministic version**
  ([pageservice/README.md §3.1](spec/pageservice/README.md)). When the connection dropped before the
  owner acknowledged a client's commit, the Go and Rust owners could admit the reconnecting client
  while the commit's follow-up maintenance commit was still pending. The client then reported the
  older version, and its pin could stop the maintenance commit from running at all. An owner now
  answers a new connection's `hello` only after any client commit's finish, maintenance commit
  included, in every core. No data was at risk: the commit itself was always resolved correctly.

### Security

- **The encryption-at-rest review is complete** ([encryption.md §9](spec/design/encryption.md)). It
  found no flaw in page confidentiality or tamper detection, and fixed four things in every core:
  an owner uses the key block it holds, never the bytes at rest, for backups and client reads; the
  seeded test entropy source is unreachable from the embedding APIs; a rewrite's temp file is
  created exclusively with the database's permissions; and a page-service owner refuses a client
  commit naming the other file variant (`08P01`).

## [0.3.0] — 2026-11-14

Third public preview, covering the changes since July's v0.2.0. This release breaks
embedding APIs and changes the on-disk format from **25 to 54**. The supported
Rust, Go, and TypeScript cores continue to share the same SQL, cost, and storage
contracts. jed remains a preview, without production or compatibility guarantees.

### Upgrading

- **Do not open a v0.2.0 database with v0.3.0.** There is no automatic file-format
  migration. Preserve the old file and matching binary, export schema/data using
  that version, recreate the database with v0.3.0, and validate the result before
  switching. Test any dump/reload path: the CLI dump is not a complete migration
  tool, including for standalone and serial-owned sequences.
- The browser playground uses the new format too. Export older OPFS files before
  switching versions; an export preserves their bytes, not an upgraded format.
- **Go requires Go 1.26 or later.** Use `CreateDatabase` / `OpenDatabase`,
  context-first `Exec` / `Query`, `Update(ctx, fn)` / `View(ctx, fn)`,
  `Begin(ctx, writable)`, and context-first script APIs. Configured session creation
  returns an error; duration options use `time.Duration`. Normal library builds
  exclude repository hooks; tools use the `jedtooling` build tag. `MapRows` provides
  lazy row mapping. Callback transactions clean up on panic, and cancellation
  retains SQLSTATE `57014` while unwrapping to the context error.
- **TypeScript's public Node and browser APIs are async-only**, with a dedicated
  execution worker, bounded binary result batches, prepared statements, sessions,
  cancellation, and worker-local host-function registration. Synchronous core APIs
  remain internal tooling interfaces. Node file locking needs the first-party
  native lock helper; the browser build does not.
- **Rust row cursors yield `Result` per row**, and database methods take `&self`.
  Check errors while consuming rows, not only when opening the cursor.
- Shared-file access now uses the `protocol-v2` page-service lock bundle. Stop all
  older processes before changing binaries; do not mix incompatible file formats
  or locking protocols on the same database.

### Added — SQL and embedding

- **Schema evolution:** `ALTER TABLE` column/constraint/key changes, identity
  columns, `CREATE TABLE AS`, richer sequence operations, foreign-key referential
  actions and `MATCH FULL`, expression/partial indexes, composite keys, expanded
  GIN indexing, and `REINDEX`.
- **Views:** read-only and automatically updatable views, check options, replacement
  and renames, column defaults, temporary and recursive views, security options,
  and dependency-aware schema changes.
- **Queries and DML:** `MERGE`, `DISTINCT ON`, named windows, broader subquery and CTE
  handling, `RETURNING` row-version aliases, parameter type inference, and
  parameterized `LIMIT` / `OFFSET`.
- **Expressions and types:** `COALESCE`, `GREATEST` / `LEAST`, named/default function
  arguments, PostgreSQL identifier folding and quoted identifiers, Unicode escapes,
  `SIMILAR TO`, richer regex, text, binary, array, JSON and date/time functions,
  datetime formatting/parsing, digests, casts, and temporal precision controls.
- **Host scalar functions**, including batched kernels and persisted index,
  `DEFAULT`, and `CHECK` dependencies, with explicit cost and determinism contracts.
- **Structured diagnostics** with constraint/table/column/type fields, detail,
  position, and hint; expanded SQL catalog introspection.
- **Maintenance APIs:** compaction, integrity checks (also
  `jed check`), and serialization/deserialization of plaintext databases.
- **Multi-process page service** across Rust, Go, and Node, including attachments,
  owner handoff, and remote access over SSH through the source-built CLI.
- **Encryption at rest:** XAES-256-GCM pages, key or Argon2id-passphrase credentials,
  credential changes, key rotation, encrypted scratch files, and browser
  WebCrypto/OPFS support. The security review remains outstanding.
- **Migration tooling:** baseline/set-version, progress callbacks, and migration
  renumbering support.
- **Online backup:** `backup(destination, form)` in the Rust, Go and TypeScript APIs and
  `jed backup <source> <destination>` in the CLI copy a database that stays in use, as a
  page-identical or a compacted file. Encrypted and remote (`ssh://`) databases are covered.

### Changed — planning, resources, and storage

- A **deterministic cost-based planner** selects access paths and bounded join
  orders using exact row counts and explicit `ANALYZE` statistics. `EXPLAIN`
  includes estimates and execution attribution. Prepared plans use current schema,
  statistics, and bindings; predicate pushdown and contradiction detection avoid
  unnecessary work.
- **Resource budgets** now cover scalar amplification (`54P04`), retained query
  rows/operator state/pending writes (`54P05`), and committed storage (`54P06`).
  Native file hosts spill sort, hash join, aggregation, DISTINCT, and temporary
  tables. These remain logical guardrails, not whole-process memory caps; OPFS and
  in-memory hosts do not spill to disk.
- **Validated copy-on-write commits** use one steady-state durable barrier without
  a WAL. `synchronous = off` safely batches durability separately from commit
  visibility. Unchanged transactions avoid persistence, free trailing pages can
  be truncated, and reader-aware reclamation is incremental.
- **Compact storage and reads:** fixed-width stored decimals, compressed leaf
  regions and keys, front-coded GIN postings, deferred interior writes, smaller
  commit manifests, and patched base-plus-offset regions for outliers (format 54).
  Resident leaves are read in place and the cache charges their resident bytes.
- Streaming, columnar aggregates, prepared lookups, regex, JSON processing, and
  large-value handling have substantially less copying and allocation. Gains
  depend on query shape and host; no universal performance comparison is implied.

### Fixed and verified

- Numerous cross-core fixes for numeric/temporal boundaries, coercion, collation,
  Unicode, correlation, constraints, memory accounting, snapshot lifetime, crash
  recovery, and encrypted-page replay.
- Broader shared process, fault-simulation, metamorphic, and real-browser coverage.
- Rust/CLI database creation now accepts a bare relative filename such as `app.jed`.
- Website limitations, durability and memory descriptions, and the Go quickstart
  now reflect the current surface. Project-path links work on GitHub Pages, and
  the playground splits scripts correctly around quoted identifiers. Search links no
  longer duplicate the project prefix. Go/Rust documentation examples compile in CI;
  Rust snippets handle per-row errors and Go snippets release their cursors.

### Distribution

The **Go module** (`github.com/jackc/jed/impl/go`, tag `impl/go/v0.3.0`) and the
**website/playground** remain the shipped artifacts. The repository release tag is
`v0.3.0`. Rust, CLI, npm, Ruby and WASM artifacts remain source builds; this release
does not publish new registry packages. Frozen native-language experiments remain
opt-in and are not promoted to supported cores.

## [0.2.0] — 2026-07-07

Second public preview. Still 0.x, still no compatibility guarantee — and this release
**changes the on-disk file format** (`format_version` 21 → 25), so a database written by
v0.2.0 cannot be opened by v0.1.0, and vice versa. The three cores (Rust, Go, TypeScript)
remain in lockstep: byte-identical on-disk format and identical results, types, errors, and
execution cost.

### Added

- **`varchar(n)` / `string(n)` length limits** — parameterized `text` typmod; over-length
  input errors (`22001`), trailing spaces are truncated to fit.
- **Schema introspection** — the `jed_`-prefixed catalog relations `jed_tables`,
  `jed_columns`, `jed_indexes`, and `jed_constraints`, queryable as ordinary read-only tables.
- **`EXPLAIN` / `EXPLAIN ANALYZE`** — a deterministic plan dump; `ANALYZE` reports real
  execution cost.
- **Attached databases** — a host may `attach` other jed databases (on disk or in-memory)
  under a name and query across them by database-qualified name (`reports.sales`) in one
  consistent snapshot. Attaching is a host-API act, never SQL.
- **`jed-migrate`** — an opt-in, tern-modeled schema-migration library for all three cores,
  bundled by the CLI as the `jed migrate` subcommand.
- **Query planner** — index-nested-loop join; `OR` / `IN`-list merged point lookups;
  secondary-index range scans with multi-column prefix bounds.
- **`fsync = off`** — a create/open handle setting for development and testing.

### Changed — storage (`format_version` 21 → 25)

- PAX column-major leaf layout; a B+tree reshape (records live only in leaves, record-free
  routing interiors); on-disk free-list persistence with continuous within-session page
  reclamation (open no longer walks the whole file). Temporary tables now live on an
  in-memory block store, and in-memory databases are served through the same pager and
  packed-leaf read path as file-backed ones. **Files written by v0.2.0 are not readable by
  v0.1.0.**

### Changed — host / embedding API (breaking for embedders)

- Unified database constructors `create(...)` / `open`; the `exec` and `query` paths are
  unified onto a single `query → Rows` streaming seam; `SharedDb` was renamed to `Database`
  and the session handle unified; `NoFsync` was renamed to `SkipFsync`; the `table_names`
  convenience and the `SHARED` temporary-table surface were removed; the internal `Engine`
  and modules are now private behind a curated public API. Adds ergonomic per-language
  bindings, cross-core statement cancellation (`57014`), and a prepared-statement plan cache
  with streaming.

### Performance

- Packed (block-backed) PAX leaves with touched-column-only decode; a vectorized
  aggregate/filter executor; a true streaming result cursor with lazy record decode; open
  reads only the interior spine (the eager per-table row-count leaf walk is gone); geometric
  file preallocation; a smaller Go `Value`.

### Distribution

- Unchanged from v0.1.0: the **Go module** (`github.com/jackc/jed/impl/go`, pure Go) and the
  **website & playground** are the shipped artifacts. The Rust crate, the `jed` CLI, the npm
  package, and the Ruby gem are built in-repo but are **not yet published** to their registries.

## [0.1.0] — 2026-06-27

First public preview. The engine is implemented natively and in lockstep across
three cores — **Rust**, **Go**, and **TypeScript** — with **no reference
implementation**; a language-neutral spec and conformance corpus is the source of
truth (see [CLAUDE.md](CLAUDE.md) §2). All three cores agree byte-for-byte on the
on-disk format and on every query result, value, type, error, and execution cost.

### Engine

- **Strict, static type system** — `i16`/`i32`/`i64`, exact `decimal`/`numeric`,
  `f32`/`f64`, `text` (with linguistic collation), `boolean`, `bytea`, `uuid`,
  `date`, `timestamp`/`timestamptz`, `interval`, `json`/`jsonb`/`jsonpath`, plus the
  `array`, `range`, and composite (row) type containers. A value is never silently
  reinterpreted at runtime.
- **PostgreSQL behavior by default** — three-valued NULL logic, exact numerics,
  comparison/ordering semantics, and error conditions track PostgreSQL; deliberate
  divergences are documented in the spec.
- **Query surface** — joins, `GROUP BY`/`HAVING`, aggregates (incl. `DISTINCT`,
  `FILTER`, `WITHIN GROUP`, `GROUPING SETS`), window functions, set operations,
  subqueries (correlated, `LATERAL`), CTEs (`WITH RECURSIVE`, writable), set-returning
  functions, `LIKE`/`ILIKE` + linear-time regex, and a broad scalar/SQL-JSON function
  surface.
- **Schema & DML** — `CHECK`/`UNIQUE`/`NOT NULL`/`DEFAULT` (constant + expression)/
  composite `PRIMARY KEY`/`FOREIGN KEY`, secondary B-tree, GIN, and GiST indexes,
  `EXCLUDE` constraints, sequences (`serial`), `RETURNING`, `ON CONFLICT` upsert, and
  temporary tables.
- **Storage** — a single-file, page-backed copy-on-write B-tree with incremental
  commit, free-list page reclamation, a bounded buffer pool, large-value overflow
  chains with transparent LZ4 compression, per-page checksums, and an external
  merge sort that spills to disk (`format_version` 21).
- **Safe to run untrusted SQL** — every core is memory-safe, the built-in function
  surface is pure (no I/O, no host reach), and execution is bounded by a deterministic
  cost meter + ceiling (`54P01`), a per-session lifetime cost budget (`54P02`), a
  parser nesting-depth limit (`54001`), and a per-session capability envelope
  (per-table privileges, `42501`).

### Distribution

- **Go module** — importable as `github.com/jackc/jed/impl/go` (pure Go, no cgo).
- **Website & playground** — docs and a live in-browser SQL playground (the engine
  compiled to run client-side in a Web Worker).

The Rust crate, the `jed` CLI, the npm package, and the Ruby gem are built in-repo
but are **not yet published** to their registries.
