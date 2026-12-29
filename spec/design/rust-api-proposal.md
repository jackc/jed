# An idiomatic Rust host API — PROPOSAL

> **Unratified proposal** (2026-12-29, against `56ee8e333`). Nothing here is decided or built.
> The current contract is [api.md](api.md). Once accepted, the decisions move into a Rust section
> of api.md, beside the Go one (§11.6–§11.8), and this file is deleted.

## 1. Recommendation

Revise the Rust host API in place, in five steps (§6). The most important changes:

1. Fix four behaviors that can mislead a caller (§3).
2. Have one `execute` and one `query`, each taking SQL or a prepared statement and any parameters
   (§4.1).
3. Make `begin` return a transaction guard that rolls back when dropped (§4.2).
4. Make error details visible and read-only (§4.3).

This changes only the Rust host surface. SQL results, metered cost of a given execution, file bytes
and the conformance corpus are unaffected, and Go and TS do not need to move with it: the host API is
a per-core surface ([api.md §1](api.md)). The Go API has already had the equivalent revision.

The maintainer has five decisions to make (§7).

## 2. How this was assessed

- Read the public surface in `impl/rust/src/lib.rs` and the modules behind it, api.md, and the Rust
  code in `cli/`, `migrate/rust`, `bench/`, the wrappers and `web/examples`.
- Compiled 49 one-line snippets from an external crate, to see what a user can and cannot write.
- Ran the behaviors in §3 from the same kind of crate.
- Compiled and ran a mock of the shapes in §4.1 and §4.2, to check coherence, type inference and
  drop behavior. The mock contains no engine code, so it does not show that the engine changes are
  easy.

**What already works well and should stay:** `Database` is `Send + Sync + Clone`; a dropped session
rolls back; row iteration yields `Result`; `Option<T>` reads NULL; option structs work with
`..Default::default()`; the `Environment` builder; redacted `Debug` for `Credential`.

## 3. Behaviors to fix first

Each is small and independent of the redesign.

| # | Today | Proposed |
|---|---|---|
| 1 | `query_row` reads the whole result, then returns the first row. With `SELECT 1 / (id - 2), v FROM t`, it fails on row 2, while `query(..)?.next()` returns row 1. Its docs say extra rows are ignored. | Stop after the first row. |
| 2 | `Session::commit` returns `Ok(())` when a statement had failed, although the work was rolled back. | Roll back and return `25P02`, as `update` and Go's `Commit` do. SQL `COMMIT` keeps PostgreSQL's behavior. |
| 3 | An unknown `SessionOptions::time_zone` silently becomes UTC. `set_time_zone` rejects the same name with `22023`. | `Database::session` returns `Result<Session>` and rejects it. |
| 4 | `write_session()` cannot report failure. On a read-only database it returns a read-only session. If the writer lock cannot be taken, the error appears at the first statement. | Replace it with `begin(AccessMode::ReadWrite)`, which returns `Result` (§4.2). |

Stopping early in `query_row` lowers the cost a session accrues for that call, and an error in a
later row is no longer reported. A statement that writes still runs completely, because a write
finishes before its first row is delivered.

## 4. Proposed design

### 4.1 One way to run a statement

Three independent choices are currently spelled as separate methods, and most combinations are
missing:

| | `&[Value]` parameters | Native parameters |
|---|---|---|
| SQL text | `execute`, `query` | `run`, `query_row`, `query_rows`, `query_map` |
| Prepared | `execute_prepared`, `query_prepared` | none |
| Cancelable | `execute_cancelable`, `query_cancelable` | none |

There is also no way to stream typed rows: `query` yields `Vec<Value>`, and the typed methods collect
everything first.

Proposed, on `Database`, `Session` and `Transaction` alike:

```rust
fn execute(&mut self, sql: impl Statement, params: impl Params) -> Result<u64>;
fn query(&mut self, sql: impl Statement, params: impl Params) -> Result<Rows>;
fn query_row<T>(&mut self, sql: impl Statement, params: impl Params,
                f: impl FnOnce(&Row) -> Result<T>) -> Result<Option<T>>;
fn query_map<T>(&mut self, sql: impl Statement, params: impl Params,
                f: impl FnMut(&Row) -> Result<T>) -> Result<Vec<T>>;
```

(`&self` on `Database`.)

- **`Statement`** is a sealed trait implemented for `&str`, `&String` and `&PreparedStatement`, like
  tokio-postgres's `ToStatement`.
- **`Rows`** yields `Result<Row>`. `row[0]` still gives a `Value`, and `row.get::<i64>(0)` and
  `row.get::<i64>("id")` both work, so `get_by_name` goes away. `Row::into_values()` gives the
  `Vec<Value>`.
- **Cancellation** moves to the session: a `cancel` field in `SessionOptions` and
  `set_cancellation(Option<CancellationToken>)`. Every statement, and any cursor it opens, uses the
  token set when it started.
- **Removed:** `run`, `query_rows`, and the `*_prepared` and `*_cancelable` methods.

```rust
let stmt = db.prepare("SELECT id, title FROM issues WHERE project_id = $1")?;
for row in db.query(&stmt, (project_id,))? {
    let row = row?;
    println!("{}: {}", row.get::<i64>("id")?, row.get::<String>("title")?);
}
```

**Existing calls mostly keep compiling.** api.md §11.5 kept the raw methods separate because the
wrappers and the conformance harness pass `&[Value]`. That turns out not to require separate methods.
If the reference implementations of `Params` are limited to `&[Value]`, `&[Value; N]` and
`&Vec<Value>`, then `&[]`, `&[Value::Int(1)]` and `&values` all still compile, and raw values reach
the engine without being cloned. In exchange, a borrowed slice of another type, such as `&[i64]`, no
longer works directly; arrays and `Vec<T>` by value do. A `params_from_iter` helper would cover the
rest, as in rusqlite.

One difference to document: `query_map` charges the rows it collects to the session's query-memory
limit, but a caller's own `.collect()` does not.

### 4.2 Transactions

`Session::begin(true)` returns `()`. An early `?` therefore leaves the transaction open, which the
runtime check confirmed. The migration tool had to write its own `RollbackGuard`
(`migrate/rust/src/migrator.rs`).

The public `Transaction` type has `commit(self)` and `rollback(self)`, but a caller is only ever
given `&mut Transaction`, so neither can be called. It also lacks `prepare` and `execute_script`.

```rust
pub enum AccessMode { ReadOnly, ReadWrite }

impl Session  { fn begin(&mut self, mode: AccessMode) -> Result<Transaction<'_>>; }
impl Database { fn begin(&self, mode: AccessMode) -> Result<Transaction<'static>>; }

let mut tx = db.begin(AccessMode::ReadWrite)?;
tx.execute("UPDATE issues SET priority = 2 WHERE id = $1", (id,))?;
tx.commit()?;            // any earlier return rolls back
```

- `Database::begin` creates a session that the transaction owns. That makes it usable as a struct
  field, which a guard borrowing a `Session` is not.
- `commit` on a failed transaction rolls back and returns `25P02`.
- `view` and `update` stay. Because they lend `&mut Transaction`, the compiler already prevents
  ending the transaction inside the closure. SQL `COMMIT` or `ROLLBACK` through any `Transaction` is
  `2D000`.
- `Transaction` gains `prepare` and `execute_script`.
- `read_session` and `write_session`, with their `_with` forms, are removed: a pinned read is
  `begin(ReadOnly)` and an eager write is `begin(ReadWrite)`. Go made the same change.
- `Session::commit` and `rollback` stay, for wrappers that cannot hold a Rust guard across calls.
  They end a transaction opened with SQL `BEGIN`.

The main engine-side work is that `Transaction` borrows the internal `Engine` today. It has to hold
the `Session` instead, since the session is what publishes a commit and releases the writer lock.

### 4.3 Errors

`EngineError` dereferences to `ErrorFields`, which the crate does not export. A user therefore cannot
name the type or find `constraint_name`, `position` or `hint` in the generated docs. `DerefMut` lets
any holder rewrite an error, `Debug` prints internal bookkeeping (`located`, `slot`,
`hint_decided`), and an I/O failure keeps only its message.

- Make the fields private and add accessors: `state()`, `code()`, `message()`, `constraint_name()`,
  `table_name()`, `position()` and so on. Remove `Deref` and `DerefMut` from the public type.
- Print only the public fields in `Debug`.
- Return the original `std::io::Error` from `source()`. Equality ignores it.
- Rename the type to `jed::Error`, matching `jed::Result`.
- Mark `SqlState` `#[non_exhaustive]`, since codes are added regularly. Give it `Display`, `Hash`
  and `FromStr` (it already has `from_code`).

### 4.4 Limits and durations

A limit of `0` currently means different things:

| Setting | `0` or negative means |
|---|---|
| `max_cost`, `lifetime_max_cost`, `max_query_memory_bytes`, `max_storage_bytes` | unlimited |
| `max_scalar_bytes` | the default; it cannot be unlimited |
| `max_sql_length`, `max_temp_storage_bytes` (`0` only) | unlimited, although the default is finite |
| `temp_buffers` (`0` only) | never spill |
| `cache_bytes`, `page_size` (`0` only) | the default |
| `work_mem` (`0` only) | the default in options, but unlimited in `set_work_mem` |

Use one type for every size and count limit, following the rule Go adopted:

```rust
#[derive(Default)]
pub enum Limit { #[default] Default, At(u64), Unlimited }
```

`Default` is the documented default, or the database's setting where a session inherits one.
`At(0)` is `22023`. Setters return `Result`. `page_size` is not a limit and stays an integer.

Timeouts become `Duration`, or `Option<Duration>` where they can be off, and lose the `_ms` suffix.

`PlanNode` and `ExecutionPath` use `Option<u64>` instead of `-1` for "unavailable", and
`rows_affected` becomes `Option<u64>`.

### 4.5 Standard traits

| Type | Add |
|---|---|
| `Decimal` | `FromStr`, `Display`, `Ord`, `From` for integers |
| `Interval` | `FromStr`, `Display`, `ToValue`, `FromValue` |
| `Value` | `From` for the types that convert without failing; `#[non_exhaustive]` |
| `ToValue` | `&T` for any `T: ToValue` (which allows `&dyn ToValue`), `Cow<T>`, `[u8; 16]` as uuid |
| `FromValue` | `[u8; 16]`, `Array<T>` |
| `PrivilegeSet` | `BitOr`, `FromIterator<Privilege>` |
| `Database`, `Session`, `Transaction`, `Rows`, `PreparedStatement` | `Debug` |
| `Row` | `Send` and `Sync`, by sharing column names with `Arc` instead of `Rc` |

`Option<T>` remains the only way to read NULL. Date and time columns still need a jed value type,
since the standard library has no calendar types. Integrating `chrono`, `time` or `uuid` would be a
new dependency ([CLAUDE.md §14](../../CLAUDE.md)) and is not proposed.

### 4.6 Host functions

Registration takes a boxed closure and a `Vec` of types. Accept `impl Fn(..) + Send + Sync + 'static`
and `impl IntoIterator` instead. An existing `Box<dyn Fn>` still fits, so the Ruby wrapper is not
affected.

```rust
HostFunction::new("double", [ScalarType::Int64], ScalarType::Int64, |_ctx, args| {
    Ok(Value::Int(i64::from_value(&args[0])? * 2))
})
```

### 4.7 Hide what is not the API

- Put `tooling`, the six `*_for_testing` methods and `to_image`/`from_image` behind a non-default
  `tooling` feature, as Go does with its `jedtooling` build tag. The CLI and the repo's own binaries
  enable it.
- Move `table`, `composite_type` and `oldest_live_txid` there too. The comments call the first two
  doc-hidden, but they are not marked so.
- Drop `Database::txid` and `version`. They return the same counter as each other, and
  `data_version(name)` gives it for any database after catching up with other processes.
- Hide `Value::Unfetched`, the carrier variants of `ScalarType`, and `Decimal`'s key encoding, codec
  and `*_metered` methods.

### 4.8 Documentation

`missing_docs` reports 145 public items. The crate header still describes "step-1", and
api.md §6 lists `Database` methods that do not exist (`begin`, `commit`, `rollback`,
`set_max_cost`). The first line of `set_max_scalar_bytes`'s docs belongs to `set_work_mem`.

Write a crate-level guide with compiled examples, and have public docs explain behavior directly
rather than through repo-relative spec paths, which a crate user cannot open.

## 5. Keeping it this way

The Rust tests are compiled inside the crate, so they can reach private items and do not notice when
the public API is awkward or leaks. Two additions need no new dependency:

- **An external test target** that uses jed as a user would: the examples in this document, plus the
  auto traits (`Database: Send + Sync`, `Error: Send + Sync + 'static`).
- **Lints** for `missing_docs` and `missing_debug_implementations`, as errors.

A full API snapshot like Go's `testdata/api.txt` would need either a third-party tool, which requires
approval, or a small in-repo script. It can wait.

## 6. Steps

Each step leaves the tree green and can land alone. Every step updates api.md, the affected `/web`
pages and the Rust examples in the same change.

| Step | Content | Size |
|---|---|---|
| 1 | §3 items 1–3, and the documentation errors in §4.8 | Small |
| 2 | `begin` guards; remove `read_session` and `write_session`; fixes §3 item 4; the migrator drops its own guard | Medium |
| 3 | One `execute` and `query`; `Rows` of `Row`; session cancellation; the traits in §4.5 | Large |
| 4 | Errors, limits, durations and statistics | Medium, mostly mechanical |
| 5 | Host-function signatures, the `tooling` feature, docs, lints and the external test target | Medium |

What the steps touch, by a text count of the Rust sources:

- **Transactions:** 70 `read_session`/`write_session` calls, 60 of them in the core and its tests.
- **Prepared calls:** 126 `*_prepared` calls, 102 of them in the core and its tests.
- **Empty parameters:** 539 calls pass `&[]`. These should keep compiling (§4.1).
- **Error type:** `EngineError` appears about 2,200 times, 43 of them outside the core. The rename
  is mechanical, but it will conflict with other branches, so land it when few are open.
- **Web docs:** at least six pages under `web/src/routes/docs/api/` name an affected item.

Steps 3 and 4 touch hot paths: parameter binding and row delivery. Report before and after numbers
with `mise run bench:diff` for step 3.

## 7. Decisions needed

| # | Question | Recommendation |
|---|---|---|
| 1 | Merge the raw and typed methods? This reverses the "additive" choice in api.md §11.5. | Yes. The reason for the split no longer holds, and the split is the main source of confusion. |
| 2 | Remove `read_session` and `write_session`? | Yes. `begin` covers both and can report failure. |
| 3 | Rename `EngineError` to `Error`? | Yes, as the last part of step 4. It is the least valuable item for the churn, so it is the first to drop. |
| 4 | Use a `Limit` enum rather than `Option<u64>`? | Yes. Some limits need three states: default or inherited, a value, and unlimited. |
| 5 | Put tooling behind a Cargo feature rather than `#[doc(hidden)]`? | Yes. Hidden items can still be called, and some inject faults. |

## 8. Alternatives and non-goals

- **Only fix §3 and add traits.** Worth doing if the redesign is declined, but the missing guard and
  the split methods would remain.
- **Per-statement builder** (`db.statement(sql).bind(x).cancel(&t).query()`). It handles every
  combination, but makes the common call longer and is less familiar than rusqlite's shape.
- **A `Send` session or prepared statement.** Both hold `Rc` state by design, and api.md §2.4 records
  the reason. `Database` is the handle that crosses threads.
- **An async API.** The engine is synchronous. An async host can use its runtime's blocking pool with
  a cloned `Database`.
- **Derive macros for row mapping.** They would add a dependency or a macro crate. Closures over
  `Row` are enough for now.
