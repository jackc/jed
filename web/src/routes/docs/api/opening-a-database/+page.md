<script>
	import CodeTabs from '$lib/components/CodeTabs.svelte';
</script>

<svelte:head>
	<title>Opening a database — jed</title>
	<meta name="description" content="Open or create a single-file jed database from Rust, Go, or TypeScript." />
</svelte:head>

# Opening a database

A jed database is a single file on disk. Create or open one, run SQL against it, and commit when
you're done. Create a durable file at a path, or a transient **in-memory** database for tests and
scratch work.

Opening or creating returns a **`Database`** — the handle you run SQL through. Its `execute`, `query`,
`executeScript`, and the `update` / `view` transaction helpers each run on a **fresh session** and
commit it, so a bare statement autocommits. Create a separate **session** from the same handle for a
transaction spanning several calls or for a caller with its own [session bindings](../session-bindings/),
[authorization](../authorization/) or [resource limits](../resource-limits/).

Download [`issue-tracker.sql` from the sample database page](../../sample-database/) into
your working directory. Run the example once in a directory without a `tracker.jed` file.
It creates that file, runs the script and prints a dashboard of open issues per project.
Project 2 leads with three. The `LEFT JOIN` keeps projects with no open issues in the result.

The API examples that open `tracker.jed` assume this initial data. Some change it. To repeat
an example or try another language, run this setup in a fresh directory with the same SQL
file. Examples that create an in-memory database read the SQL file themselves if needed.

Switch between Rust, Go and Node.js with the **language selector**. In a browser, use
`jed-ts/browser` and load the same SQL text with `fetch` instead of Node's file reader.

<CodeTabs topic="open-database" />

## Three constructors

Each way of getting a database has its own constructor, so the call site says which one you get:

| | Rust | Go | TypeScript |
|---|---|---|---|
| a new file | `Database::create(path, CreateOptions { .. })` | `jed.Create(path, jed.CreateOptions{...})` | `await createDatabase(path, { ... })` |
| a new in-memory database | `Database::create_memory(MemoryOptions { .. })` | `jed.CreateMemory(jed.MemoryOptions{...})` | `await createMemoryDatabase({ ... })` |
| an existing file | `Database::open(path)` / `open_with_options(path, OpenOptions { .. })` | `jed.Open(path, jed.OpenOptions{...})` | `await openDatabase(path, { ... })` |

**Creating a file** fails with `58P02` if something already exists at the path, so `create` never
overwrites a database. It writes an empty database straight away, with its page size fixed. An
empty path fails with `22023`: no path string means "in memory". The options are the page size
and the passphrase `kdf` parameters, which are stored in the file, plus every **open** setting
(cache budget, `work_mem`, durability, locking, the environment, the storage limit, the credential),
which apply to the new handle exactly as they would on `open`. Rust and Go carry those in a nested
field, `CreateOptions { open: OpenOptions { .. }, .. }` and `jed.CreateOptions{Open: jed.OpenOptions{...}}`;
TypeScript takes them in the same object. `read_only` / `ReadOnly` / `readOnly` makes no sense on a
new file and fails with `22023`.

```rust
let db = Database::create("tracker.jed", CreateOptions {
    page_size: 4096,
    open: OpenOptions { cache_bytes: 64 << 20, ..Default::default() },
    ..Default::default()
})?;
```

```go
db, err := jed.Create("tracker.jed", jed.CreateOptions{
	PageSize: 4096,
	Open:     jed.OpenOptions{CacheBytes: 64 << 20},
})
```

```ts
const db = await createDatabase("tracker.jed", { pageSize: 4096, cacheBytes: 64 * 1024 * 1024 });
```

**An in-memory database** never touches the filesystem, and its options are only the ones it uses:
the page size, the environment, and the storage limit (`max_storage_bytes`). The page size must be
a power of two from 256 to 65536 bytes (default 8192) for either kind of create; anything else fails
with `0A000` before anything is created.

**Opening** needs the file to exist (`58P01` otherwise) and adopts the page size it was created
with. If your application reads one setting that is either "memory" or a path, choose the
constructor in your own code; jed has no create-or-open mode.

TypeScript's public entry points are asynchronous: import from `jed-ts` on Node or
`jed-ts/browser` in a browser. Both execute SQL in a dedicated worker and return the same typed
session, prepared-statement, transaction, and async-row interfaces. The `typescript` backend is
currently the only available backend. Browser paths name OPFS files; ordinary browser usage does
not require cross-origin isolation. A handle owns one long-lived worker and `await db.close()`
releases it, rolling back open transactions. You can also declare `await using db` for automatic cleanup.

Use `await db.attach("scratch")` for an empty memory database. On Node, pass
`{ path: "archive.jed", readOnly: true }` as the second argument for an existing read-only file.
Refer to its tables by the attachment name and release it with `await db.detach("scratch")`
after closing readers. Use `await db.upgradeCollations()` to rebuild affected indexes after
a collation version change.

Browser applications that register [host functions](../host-functions/)
can supply `workerFactory: () => new Worker(new URL('./database-worker.ts', import.meta.url),
{ type: 'module' })` to either constructor. That worker calls `startDatabaseWorker({ configure })`
from `jed-ts/browser/worker`. The factory must return a fresh dedicated worker for each handle;
jed owns termination on close or initialization failure. Register the same functions when
reopening a file that uses them.

The `runtime` open option bounds queued requests and bytes, result batches, total retained result
bytes, sessions, prepared statements, cursors, and workers. Those physical transport budgets are
separate from SQL cost and query-memory limits. An oversized row or full queue rejects with a
`TransportError`; SQL errors retain their `EngineError` SQLSTATE and diagnostic fields. Worker
failure invalidates all handles and reports an unknown outcome: never retry a write automatically.

Result fetches default to at most 512 rows and 256 KiB, with a 2 MiB allowance for held results.
Both batch limits apply, so wide rows fill a batch sooner. Larger batches reduce worker messages
when consuming many rows. They also evaluate more rows before delivering the first one, so a
later SQL error may arrive earlier in iteration and an early close may discard more work.
Set `runtime: { maxBatchRows: 128 }` (or `1`) when a smaller evaluation prefix matters.
Increasing `maxBatchBytes` reserves more of the held-result allowance per fetch; it can reduce
how many result batches fit concurrently. Result iteration remains demand-driven.

Pass an `AbortSignal` to `query` or `execute` in the third argument, `{ signal }`. Node and isolated
browsers use atomic cancellation checkpoints during resident CPU work. Every host also yields at
page boundaries and common execution loops, including warm scans, so ordinary browsers can
process cancellation during a query. Cancellation is best effort: sorting, parsing/planning, and
long scalar functions may delay it. Execution runs in a dedicated worker. Blocking operators
retain their existing memory limits and may materialize rows before a batch becomes available.


<span id="durability"></span>

## Durability

With the default `synchronous = on`, a bare `execute` **autocommits durably**: it runs on a fresh session that commits before the call
returns, so the new state is on disk (an in-memory database has nothing to flush). To apply several
statements **atomically**, run them in one `update` closure — or on a single session's explicit
`begin` / `commit` block, where a `rollback` (or dropping the session) discards the uncommitted work.

jed keeps durable data in one file without a WAL. Commits write changed pages once, record their
checksums with the new root, and finish with one durable flush in the steady state. Opening validates
the latest commit before adopting it; file growth and resuming writes after recovery can require
additional flushes. All processes sharing a file must use a jed that reads the same format version.
After a storage write or flush error, close and reopen the handle before writing again so recovery
can determine the committed outcome. An encoding or size error before storage writes does not
require reopening; discard the failed transaction and continue using the handle.

### Relaxed durability

If losing the last few commits in a power failure is acceptable but a damaged file is not, open or
create the database with `synchronous` off (on a create it is one of the open settings): `synchronous: Synchronous::Off` (Rust),
`Synchronous: jed.SynchronousOff` (Go), or `{ synchronous: "off" }` (TypeScript, including the
browser's OPFS `create` / `open`). A commit then returns as soon as its pages are written, and a single
flush later makes a whole run of commits durable together — when the run fills its batch, once it has
been pending for the flush interval (one second by default), and when you close the database. A power loss or OS crash can lose the commits made since the last flush, but
the file always reopens to one complete committed state, never a mix; a crash of your process alone
loses nothing it committed. Query results and costs are the same in both modes.

When several processes share a file, each process's own setting decides its commits: a process
opened with `synchronous` off adds its commits to the owning process's batch, while one opened with it
on makes each of its commits durable before it returns, whatever the other processes chose.

`close` reports a flush that failed. After any failed flush the handle refuses further reads and
writes until you reopen it. Set the interval with `flush_interval_ms` (Rust), `FlushInterval` (Go),
or `flushIntervalMs` (TypeScript); `0` turns the timed flush off, so an idle database stays unflushed
until its next batch fills or it closes. The interval is measured on the database's clock source, so
a test that installs a manual clock controls exactly when it fires. This is different from `skip_fsync`, which skips
the flushes entirely and can leave a corrupted file after an OS crash: use it only for scratch data.

### Waiting for a commit to be durable

A server that handles many requests at once usually wants both: no acknowledged write lost, and
more than one commit per flush. Open the database with `synchronous` off and give the sessions that
must not lose a commit the commit durability `local`: `commit_durability: CommitDurability::Local`
(Rust), `CommitDurability: jed.CommitLocal` (Go), or `{ commitDurability: "local" }` (TypeScript).
Such a session's commit is written and published like any other, lets the next writer in, and
returns once a flush covers it. Commits that arrive while a flush is running share the next one, so
the busier the database, the more commits each flush carries. With one writer at a time it costs
the same as `synchronous` on.

<CodeTabs topic="durable-commits" />

- **Other sessions can read the commit before it is durable.** A request that also writes and waits
  is safe, because commits become durable in order. A request that only reads, and must not show
  a user something a power loss could take back, waits for what it read: take `data_version` and
  pass it to `wait_durable`.
- **`durable_version`** is the newest commit known durable, at most `data_version`. After an open it
  is `0` until the first flush, because jed cannot tell whether the last process to write the file
  closed it cleanly.
- **`flush`** makes every commit durable now.
- **A failed flush** is reported as `58030` to every commit and call waiting for it, and the handle
  then refuses reads and writes until you reopen it. A commit that fails this way was already
  visible to other sessions and may not have survived, unlike any other failed commit.
- These calls are not available in a process that reaches the file through another process's
  handle (`0A000`); see [sharing a file](#sharing-a-file-between-processes).

The setting belongs to the host: no SQL statement reads or changes it.

## Opening a file from a newer jed

Different file-format versions cannot be opened this way: v0.3.0 uses format 54 and cannot open
v0.2.0’s format 25. See [the upgrade notes](../../releases/#upgrading-from-v020).

When two builds use the **same file-format version**, a newer jed can store SQL that an older one cannot parse: a view, a `CHECK`, an expression
`DEFAULT`, or an expression or partial index written with syntax added since. The older jed still
opens the file and runs everything else. Only a statement that needs such an object fails, with
`XX003`: reading the view (and `jed_columns`, which plans every view), a write that would evaluate
the check or apply the default, a write to a table with such an index, and `ALTER TABLE` actions
that would rewrite the stored text. Reads skip the index and return the same rows. Each object can
still be dropped, along with its table, and a view can be redefined with `CREATE OR REPLACE VIEW`.
The stored text is never changed, so the newer jed reads the original definition back.

<span id="sharing-a-file-between-processes"></span>

## Sharing a file between processes

Several Rust, Go, or Node processes may open the same local file at once. The first to open it
becomes its **owner**: only the owner reads and writes the file, and it serves the database to every
later opener over a local socket. Each of those processes is a **page client** that runs its own
engine, reading pages from the owner and sending its commits to the owner. Results, plans, and query
costs are the same either way, readers keep stable snapshots, and one writer at a time commits. The
owner's own queries and commits add no lock calls or extra metadata reads. When the owner closes or
exits, a client takes over as owner and the others carry on.

The open/create `locking` option chooses this. `auto` (the default) uses the page service on hosts
that support it (Unix local files) and behaves like `exclusive` elsewhere (Windows, for now).
`exclusive` owns the file without serving it, so another process's open waits and then fails with
`55006`. `none` skips coordination and is only for when an external coordinator provides the same
safety. `file_lock_timeout_ms` / `FileLockTimeout` / `fileLockTimeoutMs` bounds how long an open
waits to own the file or reach its owner (default 5 seconds); the separate session
`lock_timeout_ms` / `LockTimeout` / `lockTimeoutMs` bounds writer waiting and reports `55P03`. The TypeScript worker defaults to five seconds. Set `lockTimeoutMs: 0` to wait indefinitely.
An attached file uses the page service too: the first process to attach (or open) it owns and serves
it, and any other process that attaches it reads and commits through that owner, taking over when it
leaves. A write transaction takes the writer lock of the main database and of every read-write
attached file, in the same order in every process, so writers in processes that share several files
wait in line rather than deadlock; each wait is bounded by `lock_timeout_ms` (`55P03`). One
transaction still writes at most one file-backed database.

Node uses a small first-party native helper solely for OS file locks because Node has no standard
`flock`/`LockFileEx` API. SQL and storage still run in the independent TypeScript engine; browser/OPFS
builds do not load the helper. A missing platform artifact fails closed instead of using PID or mtime
leases.

<span id="opening-a-database-on-another-machine"></span>

## Opening a database on another machine

The same page service runs over SSH, with no server to install and no port to open. The `jed` CLI
opens `ssh://[user@]host[:port]/path`:

```sh
jed ssh://app@db1/srv/tracker.jed -c "SELECT count(*) FROM issues"
jed --readonly ssh://db1/~/tracker.jed --dump > tracker.sql
```

It runs your `ssh` as `ssh app@db1 jed pages /srv/tracker.jed`, so the remote host needs `jed` on its
`PATH`. Your engine runs the queries, fetching pages over SSH (a scan fetches up to 64 pages per
round trip), and commits go to whichever process owns the file there. If an application on that
host has the file open, `jed pages` passes the connection to it. If nothing does, `jed pages` opens
the file itself and hands it over when an application opens it. `--readonly` asks for a read-only
connection. On the server, `command="jed pages --read-only /srv/tracker.jed"` in `authorized_keys`
limits a key to reading that one database. SSH handles authentication and encryption, using your ssh
configuration.

A program opens a remote database the same way, through any command whose stdin and stdout carry
the connection (`["ssh", "--", "db1", "jed pages '/srv/tracker.jed'"]`): `Database::open_remote(command,
name, options)` in Rust, `jed.OpenRemote(command, name, opts)` in Go, and
`await openRemoteDatabase(command, name, options)` in Node. `name` identifies the database in your
process. The handle runs its own engine and never owns the file, and a `credential` in the options
unlocks an encrypted database. That credential is sent to the remote host over the ssh connection,
as given (the passphrase or key itself), because the process there may have to open the file with
it. Encryption does not protect a database from the host it lives on, so give a remote database a
credential you use nowhere else. The serving side is `jed pages` (Rust's
`Database::serve_page_stream`), so the remote host needs the `jed` binary whichever language your
program is written in.

## Copying and exporting a database

To export the example above as SQL and replay it into a fresh file, run

```sh
jed --readonly tracker.jed --dump -o tracker.sql
jed --create restored.jed -f tracker.sql
```

The CLI writes enums, domains and composite types in dependency order before the tables that use
them. A domain check added with `NOT VALID` goes after the rows so existing values can still
load.

Do not copy a database file with `cp` while it is open. Copying a file while commits are in flight
is not a snapshot, and the copy can be unusable. Use a backup (next), which copies a live database
safely. For a live **plaintext** database, `serialize` exports a consistent committed snapshot as
bytes ([below](#a-database-as-bytes)).

<span id="backing-up-a-live-database"></span>

## Backing up a live database

A backup copies a database into a new file while applications keep reading and writing it. The copy
holds exactly what was committed when the backup began: later commits are not in it, and neither is
anything from a transaction that was still open. A backup reads the way a read-only transaction
does. It never waits for a writer, and writers do not wait for it.

From the command line:

```sh
jed backup tracker.jed tracker-backup.jed
jed backup --form compacted ssh://app@db1/srv/tracker.jed tracker-small.jed
```

The source is a database file or an `ssh://` URL
([above](#opening-a-database-on-another-machine)). The destination is a path on the machine running
the command. If an application has the file open, `jed backup` reads through it. Otherwise it opens
the file itself, read-only, and hands it over if an application starts meanwhile. It never writes to
the source. `--key-file`, `--passphrase-file` or `--passphrase` unlocks an encrypted source.

From a program, call `backup` on an open handle with the destination and the form:

<CodeTabs topic="backup" />

There are two forms, and every call names one:

- **Page-identical** (`jed backup`'s default) keeps every page at its original position and keeps
  the database's version. Free pages inside the file are written as zeros, so the copy is about as
  large as the source. Choose it when in doubt. It is the form a replica will be started from when
  replication lands.
- **Compacted** rewrites the data without free pages, as
  [compaction](#reclaiming-space-compaction) would, so it is the smallest file. Its version is one
  higher than the source's. It is the only form an in-memory database has.

Either way the result is an ordinary database file: open it like any other. Rules that apply to both
forms:

- The destination must not exist yet (`58P02`). The backup is written to `<destination>.jedtmp`,
  synced, and renamed into place, so a backup that fails or is interrupted leaves no file at the
  destination.
- Only the main database is copied. Attached databases are not; back up each attached file on its
  own.
- An encrypted database's backup is encrypted with the same credential.
- While a backup runs, pages freed by later commits cannot be reused, so the source file can grow,
  and [compaction](#reclaiming-space-compaction) fails with `55006` until the backup finishes.
- Any handle can take a backup: read-only handles, handles on a database another process has open,
  and handles opened on another machine. A page-identical backup of an in-memory database fails with
  `0A000`.
- The backup is checked as it is read: a damaged page stops it with `XX001`.
- `backup` is a host call. SQL cannot reach it, and it is not charged to any cost limit.

In TypeScript, `backup` is available in Node. The browser has no file system to write to, so there
it fails with `0A000`; use [`serialize`](#a-database-as-bytes) instead. In Node the backup runs in
the database's worker, and other calls on that database wait until it finishes.

A backup is not an archive format. Like any jed file, it opens only with a jed version that reads
its file format. To move data across versions, use `--dump`.

<span id="reclaiming-space-compaction"></span>

## Reclaiming space (compaction)


jed reuses the pages that deletes and updates free. When the free pages are at the end of a file, a
later commit cuts them off and the file gets shorter by itself, but free pages in the middle of the
file stay there, so after a big delete the file can stay close to its peak size. To give all of that
space back, compact the database:
`db.compact("main")` (Rust), `db.Compact(ctx, "main")` (Go) or `await db.compact("main")` (TypeScript).
Pass an attachment's name to compact that database instead. The name is matched exactly, as given
when the database was attached.

Compaction rewrites the committed data as a fresh, contiguous file next to the original
(`<path>.jedtmp`), syncs it, and atomically renames it into place, so a crash at any point leaves
either the old file or the new one, never a mix. The temporary file has the database's permission
bits from the moment it is created, and if a crash leaves it behind, the next writable open removes
it. Afterwards the file is exactly as large as its live
data. The database version advances by one; rows, query results, query costs, and prepared
statements are unchanged. An in-memory database compacts too, which lowers its `storage_bytes`.

Compaction is an explicit maintenance step and never waits. It fails with `55006` while anything
else is using the database — an open write transaction, a read session or open cursor on the
handle, or a read in progress on a page client — so close those and retry. Only the owner can
compact; a page client's `compact` also fails with `55006`. A read-only database is
`25006`. The rewrite needs free disk space for a second copy of the live data, and keeps the
file's permission bits but not its owner. In the browser (OPFS), which cannot rename a file over
another, the compacted copy is written to a `<name>.jedcompact` file beside the database and then
copied over it; if the page closes part way, the next open finishes the copy, so the database is
never left half-compacted.

## Checking a database (integrity check)

jed verifies every page it reads. A damaged page can raise `XX001` when a query reads it.
Some queries can skip the data pages of large values. For example, `octet_length(body)` can
use the stored byte count without reading the text. A successful length query therefore
doesn't establish that the whole value is readable.

To check the whole database after a crash, a copy or a restore, or before shipping a prebuilt
file, run an integrity check, jed's version of SQLite's `PRAGMA integrity_check`.
Use
`db.integrity_check("main", &IntegrityCheckOptions::default())` (Rust),
`db.IntegrityCheck(ctx, "main", jed.IntegrityCheckOptions{})` (Go) or
`await db.integrityCheck("main")` (TypeScript). Pass an attachment's name to check that database.
From a shell, `jed check tracker.jed` runs the same check on a file and exits `0` when it finds nothing
and `2` when it does (`--quick`, `--constraints`, `--max-findings N`, `--format json`).

It walks every page reachable from the catalog: page checksums (or authentication tags), B-tree
shape and key order, each row's values and large-value chains, that each row is stored under its
primary key, row counts, GiST bounding boxes, the free list, and the live page count. The default
`full` level also checks that each index — B-tree, expression, partial, GIN and GiST alike — holds
exactly the entries its table's rows produce; `quick` skips that. An index the check cannot evaluate
(its definition names a host function this environment does not register, or time-zone or collation
data that is not loaded) is listed under `skipped` rather than reported as damage. Set `constraints`
(`constraints: true` / `Constraints: true` / `{ constraints: true }`) to also re-check the stored rows against `NOT NULL` (including composite fields
declared `NOT NULL`), column typmods (`varchar(n)`, `decimal(p,s)`, timestamp precision), domain
`NOT NULL` and `CHECK` constraints, `CHECK`, `UNIQUE`, foreign keys and `EXCLUDE` constraints, which
a file jed wrote always satisfies. On an encrypted file, the process that owns it also reports a
key block replaced on disk while it runs (`key_block_mismatch`).
The check reads the committed schema and rows together. You can check a newly created domain
as soon as you commit it, even while another session is changing the schema. The check never
blocks writers and never writes.

It returns a report rather than failing: a list of findings, each with a stable `kind` (such as
`page_corrupt`, `row_count_mismatch` or `index_entry_missing`), the table or index it concerns, and
the page or row key where there is one. An empty list means nothing was found. The check stops after
100 findings by default (`max_findings` / `MaxFindings` / `maxFindings`) and marks the report
truncated. It fails only for an unknown database name (`42704`), cancellation (`57014`), or an I/O
error.

## Encrypting a database

A file database can be created **encrypted**. Every page except the small header pages is sealed
with XAES-256-GCM under a random data key, and only your credential can unwrap that key. Pointers
between pages carry each page's authentication tag, so a tampered or swapped-in page fails with
`XX001` instead of returning wrong rows. Pass a credential when you create the file, and the same
credential every time you open or attach it:

```rust
let key: [u8; 32] = load_key_from_your_secret_store();
let db = Database::create("secret.jed", CreateOptions {
    open: OpenOptions {
        credential: Some(Credential::Key(key)), // or Credential::Passphrase(...)
        ..Default::default()
    },
    ..Default::default()
})?;
let db = Database::open_with_options("secret.jed", OpenOptions { credential: Some(Credential::Key(key)), ..Default::default() })?;
```

In Go, set `OpenOptions.Credential` (on a create, `CreateOptions.Open.Credential`) to
`jed.KeyCredential(key)` or `jed.PassphraseCredential(s)`, and attach with
`jed.AttachFile(path).WithCredential(c)`. In TypeScript (Node), pass `credential: { key }` (a 32-byte
`Uint8Array`) or `credential: { passphrase }` to `createDatabase` / `openDatabase`, and to
`attachFile(path, { credential })`. The browser
(`jed-ts/browser`) takes the same `credential` and `kdf` options; its worker seals and opens every
page through WebCrypto, so an encrypted database works on OPFS too.

A credential is either a **32-byte key** your application keeps elsewhere (a key management service,
the OS keychain) or a **passphrase**, which jed stretches with Argon2id (64 MiB, 3 passes, 4 lanes by
default; Rust `kdf`, Go `KDF`, TypeScript `kdf` on create change it). jed never stores the credential,
and it never appears in a setting, a query, or an error message. An encrypted file needs a page size
of at least 1024 bytes.

| Error | When |
|---|---|
| `28P01` | the credential does not unlock the file |
| `28P02` | an encrypted file was opened without a credential |
| `28P03` | a credential was given for a file that is not encrypted |
| `0A000` | the page size is below 1024 |
| `28P04` | another process rotated the key while this one was connected; reopen |

The encryption design and implementation were reviewed in November 2026. jed is still a preview,
and the review was the project's own, not an outside audit. Within its documented threat
model, encryption protects the file's contents at rest: backups, snapshots and copies of the file, and
anyone who can read the disk. It does not hide the file's size, how many commits it has had, or
which pages each commit wrote. Since compressible and repetitive data takes fewer pages, someone who
can store chosen values next to a secret and watch the file grow can learn about that secret; keep
such data in separate tables. It cannot protect a process that is already running with the key, and
it does not stop someone replacing the file with an older copy of itself.

### Changing the credential

`db.change_credential("main", new_credential, kdf)` (Rust), `db.ChangeCredential(ctx, "main", cred, kdf)`
(Go) or `await db.changeCredential("main", credential, kdf)` (TypeScript, Node and the browser) rewraps the data key for a new credential. Only the small key block is rewritten, so it is quick
apart from Argon2id for a new passphrase. When it returns, only the new credential opens the file; if
the process dies partway, exactly one of the two does, and the next writable open finishes the job.
Pass an attachment's name to change that file's credential instead.

### Rotating the key, encrypting, decrypting

`db.rekey("main", Some(credential), kdf)` (Rust), `db.Rekey(ctx, "main", cred, kdf)` (Go) or
`await db.rekey("main", credential, kdf)` (TypeScript) rewrites the
file under a **new data key**: it rotates an encrypted file's key, or encrypts a plaintext file. Pass
no credential (`None` / `nil` / `null`) to decrypt. Every page is rebuilt, so it takes about as long as
compaction (above) and has the same rules: it never waits, and fails with
`55006` while a reader or another transaction is open. In the browser it goes through the same
`.jedcompact` copy as compaction. A row that fits a plaintext page but not an
encrypted one (which holds 40 bytes less) fails before the file is touched. Copies of the file made
before still open with their old credential: rotation protects the file from now on, not old copies.
Encrypting a file that was stored in plaintext does not erase the plaintext from the disk: the old
file's blocks are freed, not overwritten. Start encrypted when that matters.

### Temporary files

Large sorts, joins and temporary tables can spill to scratch files. An encrypted database seals them
with a throwaway random key, so nothing spills in plaintext. A plaintext database's handle spills in
plaintext unless you open it with `scratch_encryption: ScratchEncryption::On` (Rust),
`ScratchEncryption: jed.ScratchEncryptionOn` (Go) or `scratchEncryption: "on"` (TypeScript). That
setting is needed to attach an encrypted database to a plaintext one, or to encrypt it with `rekey`.

### Several processes

Encrypted files work with the page service (above) like plaintext ones:
every process passes its own credential, and a process that joins reads the key block from the owner
and unlocks it locally. Only the owner can change the credential or rotate the key. A credential
change does not disturb connected processes: each keeps the data key it unlocked, including when it
reconnects or takes over ownership. A process that was connected across a rotation gets `28P04` and
must reopen with the new credential.

The `jed` command line takes `--key-file FILE` (32 raw bytes or 64 hex digits),
`--passphrase-file FILE` or `--passphrase` (a terminal prompt), never a credential on the command
line itself. Over `ssh://` the credential is needed only on your side: `jed` sends it to `jed pages`
inside the SSH connection, which uses it only if it has to open the file itself, so the server keeps
no key.

## In-memory databases

Every example on the **SQL** pages of these docs runs against an in-memory database, right in your
browser — the same engine, no file. Create one with
`Database::create_memory(MemoryOptions::default())` (Rust), `jed.CreateMemory(jed.MemoryOptions{})`
(Go), or `await createMemoryDatabase()` (TypeScript). An in-memory database cannot be encrypted, so
its options have no credential.

<span id="a-database-as-bytes"></span>

## A database as bytes

A database can be exported to a byte buffer and loaded back from one, jed's version of SQLite's
`sqlite3_serialize` / `sqlite3_deserialize`. Use it to ship a prebuilt database inside an app or a
web page, to save a browser's in-memory database somewhere of your choosing, or to give each test
its own copy of a fixture.

`db.serialize("main")` (Rust), `await db.serialize("main")` (TypeScript), or `db.Serialize(ctx, "main")` (Go) returns the committed state
as the bytes of a clean database file: it holds no free pages, and the same committed data gives the
same bytes in every language. Write them to disk and you have a file `open` accepts. Pass an
attachment's name to export that database instead. The export reads a snapshot like any reader, so it
never waits for or blocks a writer, and it never includes uncommitted changes.

`Database::deserialize(&bytes, DeserializeOptions::default())` (Rust),
`jed.Deserialize(data, jed.DeserializeOptions{})` (Go), `Database.deserialize(bytes)` (the
TypeScript core) or `await deserializeDatabase(bytes)` (`jed-ts` and `jed-ts/browser`) builds a new
**in-memory** database from the bytes of a database file or an export. The bytes are copied, so your
buffer is never changed, and later commits change only the in-memory copy; serialize again to get
them back. The options take an environment and `max_storage_bytes`. In TypeScript, an image crosses
the worker boundary in one message, so `runtime.maxQueuedBytes` bounds what `deserializeDatabase`
accepts (8 MiB by default) and `runtime.maxResultBytes` bounds what `serialize` returns (2 MiB by
default; larger images fail with a `RESULT_TOO_LARGE` `TransportError`). Raise them for bigger
databases.

Bytes that are not a jed database fail with `XX001`. Encrypted databases are not supported yet:
exporting one fails with `0A000` (the export would be plaintext), and loading an encrypted file's
bytes fails with `55000`, since an in-memory database cannot be encrypted.

## The environment

Everything a database takes from outside the engine, except its storage, arrives in one immutable
**`Environment`** passed in the open/create options: the Unicode collation and casing data, the
time-zone data, [host functions](../host-functions/), and the random and clock sources behind
`uuidv4` (and its alias `gen_random_uuid`)/`uuidv7` and `now()`. Build it once with a builder and pass the same environment to every
database that should share those inputs; omit it and the database gets a fresh, empty one (`C`
collation and ASCII casing, `UTC` and fixed offsets, no host functions, OS randomness, the wall
clock).

TypeScript's application API builds this environment inside the database worker. Pass Unicode
and time-zone bundles as the `unicodeData` and `timeZoneData` byte options, and use a
[worker-local `configure(builder)` function](../host-functions/) for code registrations:
`extensionModule` on Node, or a custom browser worker supplied by `workerFactory`. The function
runs once before storage opens and may return a promise. Built environments are not transferred
from the application thread.

```rust
let env = jed::Environment::builder()
    .load_unicode_data(&std::fs::read("unicode.jucd")?)?
    .load_time_zone_data(&std::fs::read("tzdata.jtz")?)?
    .build();
let db = Database::open_with_options(path, OpenOptions { environment: env.clone(), ..Default::default() })?;
```

An environment cannot change once built, so a database's inputs never shift while it is open, and two
libraries or tests in one process cannot interfere through it. In Rust or Go, derive a new
environment with `env.to_builder()` or `env.ToBuilder()`, which shares everything you don't replace.
For reproducible tests, install a seeded random source and a manual clock, keep a reference to them,
and reseed or set them between cases. In TypeScript, configure these sources inside the worker's
`configure(builder)` function; the application does not hold the worker's environment or its sources.

## Running untrusted queries

jed's built-in surface is pure: SQL cannot access the filesystem, network, processes, or
clock beyond the sanctioned host seam. Configure the session's work and input limits before
serving untrusted SQL. The scalar allocation budget below covers specific expanding kernels;
[resource limits](../resource-limits/) explains the remaining memory coverage.

- **Cost ceiling — `set_max_cost(limit)`** / `SetMaxCost` /
  `await session.configure({ maxCost: limit })`. Bounds the deterministic
  *execution* cost; a query that reaches the ceiling aborts with `54P01`. `0` (the default) is
  unlimited.
- **Scalar allocation — `set_max_scalar_bytes(bytes)`** / `SetMaxScalarBytes` /
  `await session.configure({ maxScalarBytes: bytes })`.
  Limits cumulative repeat/padding output and decimal-transcendental scratch reservations per
  statement; default **64 MiB**, non-positive restores the default, over-budget fails `54P04`.
- **Query memory — `set_max_query_memory_bytes(bytes)`** / `SetMaxQueryMemoryBytes` /
  `await session.configure({ maxQueryMemoryBytes: bytes })`. Bounds the logical bytes of rows and
  operator state a statement holds at once; **unlimited** by default, non-positive restores unlimited,
  over-budget fails `54P05`.
- **Input size — `set_max_sql_length(bytes)`** / `SetMaxSQLLength` /
  `await session.configure({ maxSqlLength: bytes })`. Bounds the
  *input SQL length* (in bytes), rejecting an over-long statement with `54000` before it is parsed —
  so a giant query can't exhaust parse memory. The default is **1 MiB**; `0` is unlimited. Because
  jed parses one statement per call, this also bounds the parse tree's size (a million-column
  `SELECT` is just bytes).

Six further limits are fixed engine constants (no configuration): a statement may not nest
expressions/subqueries more than **256** deep (`54001`; a view's query counts as if it were written
as a subquery where the view is read), a single identifier may not exceed
**63 bytes** (`42622`), a composite type may not nest more than **32** composites deep
(`54001` at `CREATE TYPE` — a chain of small `CREATE TYPE`s that the input-size cap can't see),
and a `json`/`jsonb` document or `jsonpath` may not nest more than **256** levels deep (`54001`
when it is parsed or built — a short string such as `repeat('[', 100000)` can't overflow the
stack), one view reference may not expand to more than **1024** views (`54001` — views that
each read the previous view twice would otherwise double at every level), and an `x IN (…)` list may
not expand to more than **1 048 576** tokens, counted as its length times the tokens of `x`
(`54001` — over a bare column the default input-size cap binds first). Each limit is
deterministic and identical across the Rust, Go, and TypeScript cores.

## Go duration options

Go uses `time.Duration` for timeouts and intervals. For example:

```go
db, err := jed.Open("tracker.jed", jed.OpenOptions{
    FileLockTimeout: new(5 * time.Second),
    Synchronous:     jed.SynchronousOff,
    FlushInterval:   new(250 * time.Millisecond),
})
if err != nil {
    return err
}
defer db.Close()
```

The duration pointers distinguish an omitted option (`nil`, use its default) from an explicit
zero. A zero `FileLockTimeout` tries acquisition once; a zero `FlushInterval` disables timed
flushes. `IdleInTransactionTimeout`, `IdleSessionTimeout`, `YieldGrace`, and `ShutdownGrace`
also use duration pointers. Negative durations return `22023`, including for modes that ignore
the option. File-lock waits and flush intervals round positive fractions of a millisecond up.

Creating a configured Go session returns an error:

```go
session, err := db.Session(jed.SessionOptions{
    LockTimeout: 2 * time.Second,
    TimeZone: "UTC",
})
if err != nil {
    return err
}
defer session.Close()
```

`LockTimeout` defaults to zero (unlimited), rejects negative values, and rounds positive fractions
of a millisecond up. `session.SetLockTimeout(duration)` returns an error for invalid values.
An empty `TimeZone` selects UTC. An invalid zone, including a named zone not loaded into the
database's environment, returns `22023` from `Session` rather than silently selecting UTC.
