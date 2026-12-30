# The `jed` CLI — design

The `jed` binary: a full-screen terminal client (TUI) for interactive use, plus a plain
stdout **script mode** for automation — the role `psql` / `sqlite3` play for their engines,
taken with a deliberately modern interface (an editor pane, a results grid, and a schema
sidebar instead of a 30-year-old meta-command REPL).

## 1. Scope & non-goals

The CLI is a **host program**, not a core (CLAUDE.md §2): it links the **Rust** core
(`impl/rust`) through the public embedding API ([api.md](api.md)) and adds no engine
behavior. It conforms to nothing and votes on nothing — the conformance corpus binds the
*engine* it embeds; the CLI's own output (table layout, footers, prompts) is a product
surface, versioned with the CLI, never with the spec. There is **one** CLI; it is not
reimplemented per language.

Non-goals: no server / wire protocol (jed is embedded, §1); no query cancellation (the
engine supports cooperative cancellation, [api.md](api.md) §11.4, but the CLI does not wire it to a
key — the deterministic **cost ceiling** is its runaway-query defense, §13);
no SQL dialect of its own (statements pass through the statement splitter **verbatim** —
the engine's grammar, including `--` / `/* */` comments since grammar.md §33, is the only
dialect).

## 2. Crate layout & dependencies (the §14 record)

The CLI lives at **`/cli`** — a standalone crate beside `/impl` and `/spec`, deliberately
**not** in a workspace with `impl/rust`, so the engine crate stays hermetic and
zero-dependency. The engine is consumed as a path dependency (`jed = { path =
"../impl/rust" }`).

**Dependencies** (CLAUDE.md §14 — proposed in planning, **explicitly approved by the
maintainer 2026-06-12**, recorded here):

| Crate | Why |
|---|---|
| `ratatui` | the TUI framework (layout, widgets, terminal buffer diffing) |
| `crossterm` | terminal backend (raw mode, events, colors) — ratatui's default backend |
| `tui-textarea` | the multi-line SQL editor widget (cursor movement, selection, undo) |

Containment rules: these dependencies exist **only** in `/cli/Cargo.toml` — never in any
engine core (`git diff impl/rust/Cargo.toml impl/go/go.mod impl/ts/package.json` stays
empty); they sit at a well-defined edge (terminal I/O in a host program), never inside the
parser/planner/executor; and they cannot leak nondeterminism into engine behavior (the
engine never sees them). Flag parsing is hand-rolled over `std::env::args` (~10 flags do
not justify `clap` — §10 boring-and-explicit). `Cargo.lock` is committed (the crate is a
binary).

## 3. Invocation

```
jed [OPTIONS] [DBFILE]
jed pages [--read-only] DBFILE
jed check [--quick] [--constraints] [--max-findings N] [--format text|json] DBFILE   (§3.2)
jed backup [--form page_identical|compacted] SOURCE DESTINATION                       (§3.3)

  (no DBFILE)             transient in-memory database
  ssh://[user@]host[:port]/path
                          a database on another host, over ssh (below)
  --create                create DBFILE instead of opening it (58P02 if it exists)
  --readonly              open DBFILE read-only (api.md §2.1): writes fail with 25006,
                          the file is never touched
  --page-size N           with --create only: the page size locked into the file
  -c SQL                  execute the statements, then exit (repeatable) — script mode
  -f FILE                 execute a SQL file, then exit (repeatable; '-' = stdin) — script mode
  --import-csv TABLE=FILE import an RFC 4180 CSV into TABLE (repeatable) — script mode
  --dump                  write the database as SQL (sequences, types, tables, rows, indexes, views),
                          then exit
  --format FORMAT         script-mode output format:
                          aligned (default) | box | markdown | csv | json
  -o FILE                 script mode: write results to FILE instead of stdout
                          ('-' = stdout); errors still go to stderr
  --max-cost N            cost ceiling: statements abort with 54P01 at cost N (api.md §8)
  --key-file FILE         the 32-byte key of an encrypted DBFILE (or, with --create, encrypt it):
                          32 raw bytes or 64 hex digits
  --passphrase-file FILE  the passphrase of an encrypted DBFILE, from FILE
  --passphrase            prompt for the passphrase on the terminal (echo off)
  --continue-on-error     script mode: keep going after a SQL error (default: stop)
  -q, --quiet             script mode: suppress OK lines (results and errors still print)
  --version, -h, --help
```

**Mode select.** `-c`/`-f` present, or stdin not a TTY → **script mode** (plain stdout,
no raw terminal). Otherwise → **TUI mode**. `-c` and `-f` compose in command-line order.

**Open vs create is strict.** `jed app.jed` opens (a missing file is `58P01` + a hint to
pass `--create`); `jed --create app.jed` creates (an existing file is `58P02`). No silent
open-or-create: a typo'd path must not durably create an empty database (the engine writes
the initial image at `create` — api.md §2), and implicit creation is the same footgun
sqlite3 is known for. No DBFILE means a **transient in-memory** database (the sqlite3 /
DuckDB convention; ideal for trying SQL), stated by the TUI status bar / script-mode banner.
`--readonly` opens the file via the engine's read-only mode (api.md §2.1 — every transaction
defaults to READ ONLY, writes are `25006`, the file is opened without write access); it
requires a DBFILE and excludes `--create`. The TUI status bar appends `(read-only)` to the
path.

**Encrypted databases (encryption.md §5).** A credential comes from a key file, a passphrase file,
or a terminal prompt, at most one of them — never a flag's value or an environment variable, which
other processes and shell histories can read. With `--create` it encrypts the new database (a
prompted passphrase is asked twice); otherwise it unlocks an encrypted DBFILE. Opening an encrypted
file without one is `28P02` with a `hint:` naming the flags; the wrong one is `28P01`; one for a
plaintext file `28P03`. `jed migrate` takes the same three flags (a new DBFILE it creates is
encrypted). An encrypted database is not reachable over `ssh://` yet (the page service does not
serve one, encrypted.md §10).

**Exit codes.** `0` success · `1` startup/usage error (bad flags; `58P01`/`58P02`/
`XX001`/`58030` on open/create) · `2` a SQL statement failed in script mode.

**Remote databases: `ssh://` (page-service.md §2, §13; spec/pageservice/README.md §5.3).** A DBFILE
of the form `ssh://[user@]host[:port]/path` opens the database at `path` on `host` as a **page
client**: the CLI runs the system `ssh` from `PATH` as `ssh [-p port] -- [user@]host 'jed pages
<path>'` (the path single-quoted for the remote shell; `ssh://host/~/app.jed` is relative to the
remote user's home), and that process's stdin/stdout carry the page-service connection. Everything
else is unchanged: the CLI's own engine runs the SQL, fetching pages over SSH (with read-ahead) and
committing through the remote owner; `--readonly` asks for a read-only connection; `--dump` works.
The remote `jed` must be on the remote user's `PATH`. When the connection ends (the remote owner
handed ownership on, the network dropped), the next statement runs `ssh` again. `--create` is
refused over `ssh://` (create the file on the remote host). Authentication, host keys, and
encryption are SSH's, from the user's ssh configuration; the CLI adds **no options** of its own for
them. **Open question for the maintainer:** how a deployment names a remote binary that is not
`jed` on `PATH`, or an ssh other than `ssh` (an environment variable, a flag, a URL query) — not
decided, so nothing is configurable yet.

**`jed pages [--read-only] DBFILE`** is the remote end, a second reserved first-token word (like
`migrate`, §3.1; a file named `pages` is reached as `jed ./pages`). It serves one page-service
connection on stdin/stdout and writes nothing else to stdout. If the database has a live owner (an
application, another `jed`), it relays the stream to that owner's endpoint; otherwise it opens the
database itself as an `ownership = yield` owner — serving its local endpoint too — and hands
ownership to an application that opens with `prefer`, which ends the stream; the client's
re-election then reaches the application through a fresh `jed pages`. `--read-only` makes the
connection read-only whatever the client asks (and opens the file read-only when it owns), so an
`authorized_keys` entry `command="jed pages --read-only /srv/app.jed"` restricts a key to reads of
one database. An encrypted database needs no key on the server: the client sends the credential it
was given (`--key-file`, `--passphrase-file`, `--passphrase`) in its handshake on the ssh stream, and
`jed pages` uses it only when it opens the database itself. A failure to open (`58P01`, `28P01`, …)
is reported to the client on the stream and to stderr; exit status `0` when the connection ended,
`1` otherwise.

### 3.1 The `migrate` subcommand (a reserved first-token verb)

The CLI bundles the **`jed-migrate` Rust crate** (`/migrate`, spec `/migrate/design.md`) so schema
migrations ship in the CLI with no separate binary — "the command line tool will bundle it in as
well." This introduced the CLI's **first reserved first-token word** (`pages`, §3, is the second): if the first token is
the literal **`migrate`**, everything after it is the migration subcommand; **any other first token
is the DBFILE, exactly as above** (the `jed [OPTIONS] [DBFILE]` grammar is untouched for every
non-`migrate` invocation). The only collision — a database file literally named `migrate` (no
extension, in the cwd) — is reached by qualifying its path (`jed ./migrate`); the example dbfiles here
carry a `.jed` extension, so it is a non-issue in practice.

```
jed migrate [-d TARGET] [-m DIR] [--version-table NAME] [--single-transaction] DBFILE
                                                                 apply migrations up/down to TARGET
jed migrate status       [-m DIR] [--version-table NAME] DBFILE  current version, target, pending count
jed migrate set-version VERSION [-m DIR] [--version-table NAME] DBFILE
                                                                 record VERSION without running migrations
jed migrate new NAME     [-m DIR]                                scaffold NNN_NAME.sql (no database)
jed migrate renumber start|finish [-m DIR]                       renumber merged-branch collisions (no database)

  -d, --destination TARGET   integer | +N | -N | -+N | last   (tern's grammar; default: last)
  -m, --migrations DIR       migrations directory              (default: ./migrations)
      --version-table NAME   override the default `schema_version`
      --single-transaction   apply only: run every step in one transaction (all or nothing)
```

`status`, `set-version`, `new`, and `renumber` are the fixed, small set of `migrate` sub-verbs; a first argument after `migrate`
that is not one of them is the DBFILE for the default apply action. Bare `jed migrate DBFILE` applies
to `last` (the tern-parity default), **creating DBFILE if it does not exist** (the migration-bootstrap
workflow — the one place the CLI opens-or-creates, since a migrate run is expected to bring a fresh
project's database into being); `-d`'s relative grammar is resolved to an absolute target before the
library runs (design.md §6/§9). Each step commits on its own unless **`--single-transaction`**
(apply only, no short form — design.md §6.3/§9) runs the whole walk in one transaction: the
database reaches TARGET or is left at the version it started at. It refuses a redo destination
(`-+N`, two runs) as a usage error, and prints the per-step lines only once the run has committed.
`migrate set-version VERSION` is the baseline that adopts an
existing database (design.md §6.1): VERSION is an absolute integer in `0 … N` (out of range exits
`1`), DBFILE must already exist, and no migration runs. `migrate new` needs no database, nor does
`migrate renumber` (design.md §9.1, tern's workflow): `start` records the well-numbered migration set
in `.jed-renumber.tmp` in the migrations directory, and after a merge `finish` renumbers every
unrecorded migration after it, never overwriting a file. Migration progress prints one line per
applied migration; errors carry the migration name, direction, failing statement, and SQLSTATE.
Exit codes extend §3's: `0` success · `1` usage/open/load error · **`2` a migration failed** (a
statement error, or a down through an irreversible migration). The interactive TUI is out of scope
for migrations in v1. Full contract: [`/migrate/design.md`](../../migrate/design.md) §9.

### 3.2 The `check` subcommand

`jed check` is the third reserved first-token word: the integrity check
([integrity-check.md](integrity-check.md)) as a command, SQLite's `PRAGMA integrity_check` for a file
on disk. A database file literally named `check` is reached as `jed ./check`.

```
jed check [--quick] [--constraints] [--max-findings N] [--format text|json] [credential flags] DBFILE

  --quick              skip index ↔ table agreement (SQLite's quick_check)
  --constraints        also re-check NOT NULL, typmods, domains, CHECK, UNIQUE, FK, EXCLUDE
  --max-findings N     stop after N findings (default 100; 0 = no limit)
  --format FORMAT      text (default) | json
```

It opens DBFILE **read-only** (the §3 credential flags open an encrypted file) and checks `main`; an
attachment is a file of its own, checked by naming it. A fresh open reads every page from the file,
which is what a check of a file on disk wants. `text` prints one line per finding — its kind, then
the object, `page N`, and `key HEX` when the finding has them, then `: ` and the detail — then one
`skipped OBJECT: REASON` line per skip, then a summary: `ok: P pages, R rows checked`, or the finding
count in place of `ok` (with a note when `--max-findings` stopped the check). `json` prints the report
of integrity-check.md §2 as one object, each `key` in lowercase hex. Exit codes follow §3's: `0`
nothing found · `1` usage or open error · **`2` findings**. A file too damaged to open (`XX001` at
open) is the answer to "is it sound?", not an open error: it prints `open_failed: XX001 MESSAGE`
(`json`: `{"open_failed":{"code":"XX001","message":…}}`) and exits `2`.

**`--import-csv TABLE=FILE` imports a CSV** — the read half of the CSV story (`--format
csv` + `-o` is the export half). It parses the RFC 4180 dialect the exporter writes
(header row required; quoted fields, `""` escaping, CRLF or LF; quoted fields may span
lines), maps the header's names to TABLE's columns (columns the CSV omits take their
DEFAULT/NULL), and synthesizes **one multi-row `INSERT`**. TABLE is read as SQL identifier text
([grammar.md §3](grammar.md) — `Orders` names `orders`, `'"Orders"'` names `Orders`). A header name
maps to the column of exactly that name; failing that, to the **one** column equal to it ignoring
ASCII case (CSV headers are not SQL, and `Name` should find `name`); zero or several such columns is
an error. The synthesized statement writes every table and column name in the identifier quoting form
(bare when `[a-z_][a-z0-9_]*`, else double-quoted). Being one statement, an import
is **atomic** (the engine's per-statement all-or-nothing: one bad row imports nothing) and
reports through the ordinary `OK, N rows (cost C)` footer. Values are built as typed SQL
literals from each column's declared type — numerics and booleans are validated with their
row/column position (booleans also accept PG `COPY`'s `t`/`f`), everything else passes
through the engine's own coercion (`22P02` etc.). A bare empty field imports as **NULL**,
a quoted `""` as the empty string (the PG `COPY ... CSV` convention — the inverse of the
§5 export policy). Imports are sources like `-c`/`-f` and run in command-line order, so
`-c 'CREATE TABLE ...' --import-csv t=data.csv` works in one invocation.

**`--dump` writes the database as SQL** (the sqlite3 `.dump` role). First every standalone
sequence, in name byte order, as pg_dump writes them before the tables a default may name them
from: `CREATE SEQUENCE s INCREMENT BY … MINVALUE … MAXVALUE … START WITH … CACHE … [NO] CYCLE`
with every option spelled out ([sequences.md](sequences.md) §1), then, unless the counter is
untouched, `SELECT setval('s', last_value, is_called)`.

Next come all user-defined types, including unused ones. Each `CREATE TYPE` or `CREATE DOMAIN`
follows the declarations of its field or base types, including array element types. Among ready definitions
the first name in byte order wins. An [enum](enum.md) lists its labels in current sort order. A
[composite](composite.md) lists its fields in declaration order with their type modifiers and
`NOT NULL`. A [domain](domain.md) keeps its declared base, collation and named `NOT NULL`.
References to a declared type use [`quote_ident`](string-functions.md) so a name like `"char"`
keeps its meaning in a type position. An array suffix follows the closing quote. Collation
names always use double quotes, including a column's override of its domain's collation.

The dump writes each function definition
([builtin-registration.md](builtin-registration.md) D12a) in `jed_functions` order as its
round-tripping `CREATE FUNCTION`, ahead of the tables whose defaults, checks or generated columns
may call it — except one whose signature names a table's row type, which follows that table's
`CREATE TABLE`. Operator, aggregate and cast definitions (D12b) follow the functions in that
order, each kind in catalog key order, and one naming a table's row type is likewise held back
until after that table, keeping the kind order. Type names in signatures use SQL identifier
quoting. A user-defined type shadows a table of the same name, so a signature using that type
does not wait for the table.

Before the tables, `ALTER DOMAIN` restores each domain's stored default and validated checks in
domain name order, checks in constraint name order. Their expressions can now use the other types
and functions. Setting defaults after all domains exist also prevents a derived domain from
inheriting a default its base acquired later ([domain.md §1](domain.md)). A check marked
`NOT VALID` is added with that flag **after** the table rows, so historical values that predate it
still load.

Then, per table — in the catalog's standing order — a `CREATE TABLE` (columns with typmods, NOT NULL, DEFAULT;
table-level `PRIMARY KEY` in key order; named `CHECK`s from their persisted text), one
`INSERT` per row in primary-key order (a no-PK table dumps in storage order, which replays
into the same rowids), then `CREATE [UNIQUE] INDEX` statements (after the rows, so a
replay builds each index once — a UNIQUE *constraint* dumps as its backing unique index,
which recreates the same state). An identity column is written as a plain NOT NULL column; after
its table's rows it becomes an identity column again through `ALTER TABLE … ALTER COLUMN … ADD
GENERATED { ALWAYS | BY DEFAULT } AS IDENTITY (SEQUENCE NAME s START WITH … INCREMENT BY … MINVALUE
… MAXVALUE … CACHE … [NO] CYCLE)` — pg_dump's form ([alter.md](alter.md) §2.8) — followed, unless
the counter is untouched, by `SELECT setval('s', last_value, is_called)`, so a GENERATED ALWAYS column
takes its dumped values and the sequence keeps its name and position. A `serial` column — one
that owns a sequence and is not an identity column — is written as its pseudo-type (`smallserial`,
`serial` or `bigserial`, by the column type), so the replay recreates the owned sequence, its
`OWNED BY` link and its `nextval` default ([sequences.md](sequences.md) §12.2): `OWNED BY` has no
statement of its own in jed. Right after the `CREATE TABLE`, before the rows, the dump puts that
sequence back as it is: `ALTER SEQUENCE replayed RENAME TO s` when the replay would name it otherwise
(a renamed sequence, or one suffixed past a relation that no longer exists — through scratch names
when two of the table's sequences trade names); `ALTER SEQUENCE s … RESTART WITH last_value` with
every option when the options differ from what `serial` creates, then the counter by `setval`; and a
column changed since — `ALTER COLUMN … TYPE` for a type other than `i16`/`i32`/`i64`, `DROP NOT
NULL`, and `SET DEFAULT` / `DROP DEFAULT` for a default that is no longer the `nextval`. The dump
learns the name the replay chooses by replaying its own DDL, without rows, into a scratch in-memory
database as it writes: the engine's naming rule decides, not a copy of it. A generated column
is written with its `GENERATED ALWAYS AS (…) STORED` or `… VIRTUAL` clause from the persisted text,
and its table's `INSERT`s name the other columns (`INSERT INTO t (a, c) VALUES …`), so the replay
recomputes a stored one ([generated-columns.md](generated-columns.md) §7). After every table, each view follows as `CREATE VIEW name
(columns) AS definition;` — its stored canonical text, followed by ` WITH LOCAL CHECK OPTION` or ` WITH
CASCADED CHECK OPTION` when it has a check option, in dependency order (a view after every view it
reads; ties in name byte order — [views.md](views.md) §11). A materialized view is not dumped as a
table: it takes its place among the views as `CREATE MATERIALIZED VIEW name (columns) AS definition
WITH NO DATA;` followed by its indexes, and after every view each populated one is refreshed
(`REFRESH MATERIALIZED VIEW name;`), so a replay recomputes its rows as `pg_dump`'s restore does
([materialized-views.md](materialized-views.md) §10). The script is wrapped in one
`BEGIN`/`COMMIT` so a
file-backed replay commits durably once. Round-trip contract: dump → replay into a fresh
database → dump is **byte-identical**. `--dump` requires a DBFILE, excludes `-c`/`-f`/
`--import-csv`, and composes with `--readonly` (the natural pairing) and `-o`.

**`-o FILE` redirects script-mode results** (OK lines, tables — everything that would hit
stdout) to FILE; errors stay on stderr, so a failing script still reports on the terminal.
`-o -` keeps stdout, letting scripts parameterize the destination uniformly. `-o` is
script-mode only (a usage error in TUI mode). There is deliberately **no built-in pager**:
the TUI grid is the interactive pager, and script output composes with `less` by pipe.

**Stop-on-error is the script-mode default** (psql's `ON_ERROR_STOP`-off default is a
classic half-applied-migration footgun). It is safe by construction: under autocommit a
failed statement already rolled back atomically, and `close()` rolls back any open
explicit transaction — a failed script never half-commits a block. `--continue-on-error`
restores the classic behavior and exits `2` if any statement failed.

### 3.3 The `backup` subcommand

`jed backup` is the fourth reserved first-token word: the online backup
([page-service.md](page-service.md) §9, [api.md](api.md) §2.10) as a command. A database file
literally named `backup` is reached as `jed ./backup`.

```
jed backup [--form page_identical|compacted] [credential flags] SOURCE DESTINATION

  --form FORM          page_identical (default) | compacted
```

It copies the committed state of SOURCE's `main` into the new file DESTINATION while SOURCE stays in
use: applications keep reading and writing, and the copy holds what was committed when the backup
began.

- **SOURCE** is a database file or an `ssh://[user@]host[:port]/path` URL (§3). A file is opened
  **read-only** with `ownership = yield` (page-service.md §8.2): when an application has it open the
  CLI is a page client of that application, and otherwise it owns the file for the length of the
  backup and hands it to an application that asks. An `ssh://` source is a read-only page client
  over `jed pages`, so the pages cross the connection and the copy is written on this host. The
  backup never writes to SOURCE.
- **DESTINATION** is a local path that must not exist (`58P02`); an `ssh://` destination is a usage
  error. It is written through `<DESTINATION>.jedtmp` and renamed into place, so a failed backup
  leaves nothing there.
- **`--form`** chooses what is written. `page_identical`, the default (decided 2026-12-29,
  [operational-durability.md](operational-durability.md) §8), keeps the source's page numbering and
  `txid`; it is the form that can seed a replica. `compacted` writes the smallest file, the one
  compaction would leave. The default is one constant in `cli/src/backup.rs`.
- The §3 credential flags unlock an encrypted SOURCE; the copy is encrypted under the same
  credential.

On success it prints `backup written: DESTINATION (FORM, N bytes)` to stdout and exits `0`. Every
failure exits `1`: a usage error, a SOURCE that does not open (`58P01`, `28P02`, …), and a backup that
fails (`58P02`, `XX001`, …), each reported on stderr as `ERROR CODE: MESSAGE`. If an application takes
ownership of a file the CLI owns and the backup outlasts the yield grace period, the backup fails
`08006` and leaves no file; run it again and it copies through the application.

## 4. The statement splitter

The engine parses **exactly one statement per call, with no terminator** (grammar.md §1).
The CLI owns statement splitting — a character state machine shared by script mode and the
TUI editor's run action:

- States: `normal` / `in-string` / `in-quoted-identifier` / `in-line-comment` /
  `in-block-comment(depth)`, mirroring the engine lexer's rules exactly (grammar.md §3/§33;
  `'...'` with `''` escaping and `"..."` with `""` escaping are the two quoted forms — no
  dollar-quoting).
- `;` **outside** strings, quoted identifiers, and comments terminates a statement. The semicolon is
  **stripped**; everything else — including comments, which the engine accepts — passes
  through **verbatim**.
- Whitespace-/comment-only statements are skipped (so `;;`, trailing `;`, and comment-only
  lines are not errors — the engine's "no statement" `42601` is never provoked by framing).
- At end of input (EOF / the run key), a non-empty remainder runs as a final statement —
  `echo 'SELECT 1' | jed` needs no semicolon.
- An unterminated string, quoted identifier, or block comment at end of input is a CLI-reported error (script
  mode: exit `2`).
- The splitter tracks each statement's starting line for `file:line:` error prefixes.

## 5. Output formats (script mode)

Every cell renders through the engine's canonical `Value::render()` — byte-identical to
the conformance corpus' rendering, in every format. The CLI has no time-zone setting, so its
sessions run in `UTC`, where the canonical render equals the session render the corpus uses
([timezones.md](timezones.md) §9.5).

- **`aligned`** (default): psql-flavored ASCII — ` | ` separators, `-+-` header rule;
  int/decimal columns right-aligned, everything else left-aligned; **NULL renders as
  `NULL`** (the engine's canonical rendering — a deliberate divergence from psql's blank
  cell, which is ambiguous against the empty string). Footers: query → `(N rows, cost C)`;
  DML without RETURNING → `OK, N rows (cost C)` (the engine's affected-row count, api.md
  §4); other non-query statements → `OK (cost C)`; `BEGIN`/`COMMIT`/`ROLLBACK` (`ROLLBACK TO`
  included)/`SAVEPOINT`/`RELEASE` → the bare tag. **Cost is shown by default**: it is deterministic, reproducible, and a headline
  feature (§13) — wall-clock time is not printed at all in script mode (nondeterministic
  output breaks golden tests and diffs).
- **`box`**: the `aligned` layout framed in Unicode box-drawing rules (`┌─┬─┐` / `├─┼─┤` /
  `└─┴─┘`), same alignment policy, NULL rendering, and footers — a second human format.
- **`markdown`**: a GitHub-flavored table, padded like `aligned`, with `---:` alignment
  hints on numeric columns. Pipes are escaped (`\|`) and embedded newlines become `<br>`
  so a cell cannot break the table. Pure data — no footers (it is meant to be pasted into
  a document).
- **`csv`**: RFC 4180 — header row, `,` separator, `"` quoting/escaping; **NULL → empty
  field** (the PG `COPY ... CSV` convention; the NULL-vs-empty-text ambiguity is accepted,
  v1). No footers, ever.
- **`json`**: one JSON array of row objects, keys in column order. Scalar mapping:
  int → JSON number (exact — JSON's grammar has arbitrary-precision integers), boolean →
  `true`/`false`, NULL → `null`, **decimal → string** (a JSON number would round-trip
  through f64 in most readers and betray the exact-decimal contract), text/bytea/uuid/
  timestamp/timestamptz → their `render()` strings. No footers.

**Errors** print to **stderr** as one line — `ERROR 23505: duplicate key value violates
unique constraint: t_pkey` — the SQLSTATE inline (errors are structured data, §5/§10),
prefixed `FILE:LINE: ` in script mode. When the error carries a structured `Detail`
([error-fields.md](error-fields.md) §9), a psql-style second line follows, `DETAIL:  Key (id)=(1)
already exists.` (two spaces after the colon, as psql prints it). When the error carries a
`Position` ([error-fields.md](error-fields.md) §10), psql's error cursor comes first: `LINE n: <the
statement line holding it>` (`n` counts lines within the statement) and a `^` under the character. An
engine `Hint` (§11) follows any DETAIL as `HINT:  Perhaps you meant to reference the column "t.name".`.
When the error's table is in a database other than `main` (`DatabaseName`, [error-fields.md](error-fields.md)
§12 — a host attachment or `temp`), a `DATABASE:  reports` line follows; `main`, the common case, is
not printed (psql likewise prints `SCHEMA NAME` only in verbose mode). The TUI's one-line message log
appends Detail, Hint, and a non-`main` database inline (`…  DETAIL: Key (id)=(1) already exists.`,
`…  HINT: …`, `…  DATABASE: reports`). CLI-generated hints (a second `hint: ...` line):
missing file → `pass --create`; `54P01` → `raise the ceiling with --max-cost`; `28P02` → `pass
--key-file, --passphrase-file or --passphrase`.

## 6. TUI mode

Layout: **schema sidebar** (left, toggleable) · **query editor** (top right,
tui-textarea) · **results grid** (bottom right) · **status bar** (bottom) · a one-line
**message log** between editor and grid for per-statement tags and errors.

- **Editor**: multi-line SQL; `Ctrl+Enter` (or `F5` — not every terminal can report
  Ctrl+Enter) runs the buffer through the splitter; statements execute sequentially,
  stopping at the first error. The message line carries the last statement's tag
  (`OK (cost C)` / `N rows (cost C)`) or the error that stopped the batch; the grid
  shows the **last** query result. **`Tab` autocompletes** the word at the cursor from
  the live catalog (table names, column names — completed in canonical spelling) plus
  the grammar's keywords/type/function names (case-styled after the typed prefix): one
  match completes inline, several open a popup at the cursor (`↑`/`↓` select,
  `Enter`/`Tab` accept, `Esc` closes, any other key closes and types). At a non-word
  position `Tab` stays an ordinary tab. The buffer is **syntax-highlighted** by a small
  line-spanning tokenizer mirroring the engine's lexical rules (grammar.md §33 — strings
  and nested block comments carry across lines): keywords cyan, strings green, numbers
  magenta, comments dim. The editor view is rendered from the highlighter's spans
  (tui-textarea offers no per-token styling; it still owns all editing state), with the
  real terminal cursor when focused.
- **Results grid**: scrollable on both axes when focused (arrows / PgUp / PgDn / Home /
  End); header row pinned; cells via `Value::render()`, NULL dimmed. Footer:
  `N rows · cost C` (wall time may appear here, clearly cosmetic — it never appears in
  script output).
- **Schema sidebar**: built from the `#[doc(hidden)]` `tooling` catalog accessors
  `db.table_names()` + `db.table(name)` (api.md §6 — the CLI is a privileged in-repo consumer, not a
  host: it reads the full catalog `Table` the SQL `jed_` relations don't yet expose, e.g. column
  DEFAULTs) — table → columns (`name type`, PK / NOT NULL markers), indexes (UNIQUE flag), CHECK
  names. Refreshed after any successful statement batch. Enter on a table name inserts it
  into the editor.
- **Status bar**: db file path or `memory` · transaction state from the session's
  `status()` — `autocommit` / `TX` / `TX FAILED` (the engine's own Idle/Open/Failed, so a
  `ROLLBACK TO` a savepoint shows the block recovered; the engine's `25P02` then explains a
  failed block itself) · `max_cost` when set.
- **History**: session statements persisted to `~/.jed_history` (override:
  `JED_HISTFILE`); `Ctrl+R` opens a pick-list, Enter loads the entry into the editor.
- **Keys**: `Tab`/`Shift+Tab` cycle pane focus · `Esc` leaves the editor · `F1` (or `?`
  outside the editor) help overlay · `Ctrl+Q` (or `q` outside the editor) quits. Quitting
  with an open transaction rolls it back (`close()` semantics, api.md §2.3) — the status
  bar made the state visible.

## 7. Determinism & testing

Script mode is **golden-testable**: the engine is deterministic, cost footers are exact,
wall-clock never prints, and there is no banner on piped stdin. End-to-end tests pipe
`testdata/*.sql` through the built binary and byte-compare stdout (queries in goldens use
`ORDER BY` — unordered row order is spec-unspecified, §8). The splitter and formatters are
unit-tested; the TUI layer is kept logic-free (session state, splitting, and rendering
live in shared modules exercised by the script-mode tests).

## 8. Future (not v1)

The original post-v1 list has fully landed: affected-row counts in `Outcome` (the
`OK, N rows` footer of §5) · editor autocomplete from the catalog (§6) · SQL syntax
highlighting (§6) · CSV import/export (`--import-csv` in, `--format csv` + `-o` out — §3)
· the `--dump` SQL export (§3) · `--readonly` (§3) · the `box`/`markdown` formats (§5) ·
`-o` output redirection (§3 — a built-in pager is deliberately out: the TUI grid pages
interactively, scripts pipe). Nothing further is currently scheduled.
