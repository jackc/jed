# jed-migrate

A **small, opt-in schema-migration library** for [jed](../CLAUDE.md), modeled on
[tern](https://github.com/jackc/tern). It is **not part of the engine core** — it links a jed
core in and drives it through the public host API. A jed core built without this directory is
complete, and no core depends on it (the `cli/` + `bench/` precedent, CLAUDE.md §14).

The **language-neutral contract** — the file format, the version-table semantics, and the
migrate algorithm — is [`design.md`](design.md). The Go, Rust, and TS packages are three
independent implementations of it, verified against the shared [`testdata/`](testdata) corpus, so
a migrations directory is portable across all three cores.

## Layout

| Path | What |
|---|---|
| [`design.md`](design.md) | The shared contract (the "why" + the algorithm). Read this first. |
| [`go/`](go) | The Go package — `github.com/jackc/jed/migrate/go` (depends on `impl/go`). |
| [`rust/`](rust) | The Rust crate — `jed-migrate` (depends on `impl/rust`; bundled by the CLI). |
| [`ts/`](ts) | The TS package — runs on bare Node via type-stripping (depends on `impl/ts`). |
| [`testdata/`](testdata) | Shared example migrations (well-formed, irreversible, malformed) driven by all three packages' tests. |

## Migration files

A migrations directory is a flat set of `<sequence>_<name>.sql` files. Each holds an up
migration and an optional down migration, split by a magic line:

```sql
create table users (
  id   bigint primary key,
  name text   not null
);

---- create above / drop below ----

drop table users;
```

Sequence numbers are 1-based and contiguous (`1 … N`); the sequence *is* the version. Omit the
separator (and the down half) for an irreversible migration. Schema state is tracked as a
single-integer high-water mark in a version table (default `schema_version`).

## Quick start

**Go**

```go
db, _ := jed.Open("app.jed", jed.OpenOptions{})
migrations, _ := migrate.LoadMigrations("migrations")
m, _ := migrate.NewMigrator(db, migrations, migrate.Options{})
defer m.Close()
m.Migrate() // bring the database up to the latest version
```

**Rust**

```rust
let db = jed::Database::open("app.jed")?;
let migrations = jed_migrate::load_migrations("migrations".as_ref())?;
let mut m = jed_migrate::Migrator::new(&db, migrations, jed_migrate::Options::default())?;
m.migrate()?;
```

**TypeScript**

```ts
const db = createDatabase({ path: "app.jed" });
const m = new Migrator(db, loadMigrations("migrations"));
try { m.migrate(); } finally { m.close(); }
```

## Progress callback

Each package takes tern's `OnStart` progress callback in its options. It fires once before each
migration step runs, with the migration's sequence, name, direction (`"up"`/`"down"`), and the SQL
about to run ([`design.md`](design.md) §6.2):

```go
opts := migrate.Options{OnStart: func(sequence int, name, direction, sql string) {
	log.Printf("migrating %s %s", direction, name)
}}
```

```rust
let opts = jed_migrate::Options {
    on_start: Some(Box::new(|_seq, name, direction, _sql| eprintln!("migrating {direction} {name}"))),
    ..Default::default()
};
```

```ts
const m = new Migrator(db, migrations, {
  onStart: (_seq, name, direction) => console.log(`migrating ${direction} ${name}`),
});
```

## All or nothing

By default each migration step commits on its own, so a failed run stops at the last migration
that succeeded and a re-run resumes from there. The single-transaction option runs the whole run in
one transaction instead: the database reaches the target version, or nothing changes. A down run
through an irreversible migration is refused before anything runs ([`design.md`](design.md) §6.3):

```go
m, _ := migrate.NewMigrator(db, migrations, migrate.Options{SingleTransaction: true})
```

```rust
let opts = jed_migrate::Options { single_transaction: true, ..Default::default() };
```

```ts
const m = new Migrator(db, migrations, { singleTransaction: true });
```

The run holds jed's single writer until it commits, which is why it is not the default.

## CLI

The `jed` CLI bundles the Rust crate as the `jed migrate` subcommand:

```
jed migrate app.jed                 # apply every migration (creates app.jed if absent)
jed migrate --single-transaction app.jed  # ... all or nothing, in one transaction
jed migrate -d 2 app.jed            # migrate up/down to version 2
jed migrate status app.jed          # current version, target, pending count
jed migrate set-version 2 app.jed   # adopt an existing database: record version 2, run nothing
jed migrate new add_posts           # scaffold migrations/NNN_add_posts.sql
```

### Renumbering after a merge

When two branches each add migration `002`, merging them leaves a duplicate sequence. tern's
`renumber` workflow fixes it: on the branch whose migrations should keep their numbers, run
`jed migrate renumber start` (it records the current set in `migrations/.jed-renumber.tmp`); merge or
rebase the other branch; then run `jed migrate renumber finish`, which renumbers every migration not
in the recorded set after it, in order:

```
$ ls migrations                         # main
001_create_users.sql  002_add_last_login_to_users.sql
$ jed migrate renumber start
recorded 2 migrations in migrations/.jed-renumber.tmp; merge the other branch, then run `jed migrate renumber finish`
$ git switch feature && git rebase main
$ ls migrations
001_create_users.sql  002_add_last_login_to_users.sql  002_create_todos.sql
$ jed migrate renumber finish
renamed 002_create_todos.sql -> 003_create_todos.sql
renumbered 1 migration
```

It is CLI-only (as in tern) and needs no database. See [`design.md`](design.md) §9.1.

See [`design.md`](design.md) §9 and [`spec/design/cli.md`](../spec/design/cli.md) §3.1.

## Tests

```
mise run migrate:test # Go + Rust + TS package suites (also part of `mise run test` / `mise run ci`)
```
