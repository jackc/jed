# An idiomatic TypeScript API

Status — **implemented** (2026-12-29). This covers the application API
that `jed-ts` and `jed-ts/browser` export. The [worker protocol](ts-runtime.md#10-implemented-async-host-contract) carries the additional
operations and commit notifications. SQL behavior, cost and file bytes are unchanged.

## 1. Summary

A worker owns the database. The application uses one set of methods with native parameters,
object rows, and optional cancellation. `queryValues` preserves exact positional results.
Every handle supports `await using`. Sections 2 and 3 record the original motivation and
§4 specifies the public API.

## 2. What it looks like

Before the change:

```ts
import { EngineError, openDatabase } from "jed-ts";

const db = await openDatabase("tracker.jed");
try {
  const row = await db.get("SELECT id, title FROM issues WHERE id = $1", 101);
  const title = row?.title as string; // every column is a union; no signal is possible
  for await (const r of await db.query("SELECT id, title FROM issues")) {
    if (r[0].kind === "int" && r[1].kind === "text") console.log(r[0].int, r[1].text);
  }
  await db.update(async (tx) => {
    await tx.run("INSERT INTO assignments VALUES ($1, $2)", 1, 17);
  });
} catch (e) {
  if (!(e instanceof EngineError) || e.code() !== "23505") throw e;
} finally {
  await db.close();
}
```

Application API:

```ts
import { EngineError, openDatabase } from "jed-ts";

interface Issue { id: bigint; title: string }

await using db = await openDatabase("tracker.jed");
const signal = AbortSignal.timeout(1_000);

const issue = await db.get<Issue>("SELECT id, title FROM issues WHERE id = $1", [101], { signal });
for await (const { id, title } of await db.query<Issue>("SELECT id, title FROM issues")) {
  console.log(id, title);
}
try {
  await db.transaction(async (tx) => {
    await tx.run("INSERT INTO assignments VALUES ($1, $2)", [1, 17]);
  });
} catch (error) {
  if (!(error instanceof EngineError) || error.code !== "23505") throw error;
}
```

## 3. Findings before implementation

Checked on Node 24.16 with TypeScript 5.9, using runtime probes, a strict consumer program and a copy
of the package installed under `node_modules`. The browser entry point was read, not run.

### Defects

| # | Finding | Evidence |
|---|---|---|
| F1 | The package does not load when installed. `exports` names `.ts` files, and Node does not strip types under `node_modules`. | `ERR_UNSUPPORTED_NODE_MODULES_TYPE_STRIPPING`. A strict consumer also reports about 2,000 type errors from jed's own source. |
| F2 | A large `number` cannot be bound. Every integer-valued number is sent as an `i64`. | `1e19` and `1e300` into an `f64` column fail with `PROTOCOL: invalid typed worker value`. `float64Value(1e19)` works. |
| F3 | A decimal does not round-trip. It is read as text, and text does not bind to a decimal. | `get` returns `"1.50"`; binding `"1.50"` is `42804`. |
| F4 | `Decimal` cannot be built from text or printed. | There is no counterpart to Go's `ParseDecimal`. `String(d)` is `[object Object]`, and `JSON.stringify(d)` shows the internal limbs. |
| F5 | A write through `db` inside a `db.update` callback waits forever. | The callback holds the writer and the default lock timeout has no deadline. [ts-runtime.md](ts-runtime.md) §10 documents the rule, but no error reports the mistake. |

### Idiom

| # | Finding |
|---|---|
| F6 | `run`/`get`/`all` take native values. `query`/`execute`/`batch` take only tagged `Value`s, so `query(sql, [1])` is a type error. |
| F7 | `run`/`get`/`all` spread their parameters, so they cannot accept a `signal`. |
| F8 | `get<T>` and `all<T>` do not exist. Casting `all()` to an interface array is also an error. |
| F9 | `query` yields positional tagged values while `get` and `all` yield objects. |
| F10 | `EngineError.code()` is a method; `TransportError.code` is a property. `EngineError` also exposes its mutable fields and internal builder methods. |
| F11 | Arrays and JSON are read as text. A `Date` cannot be bound. A plain object with a `kind` property is mistaken for an engine value. |
| F12 | Classes are named `AsyncDatabase`, `AsyncRows` and so on, though the package offers no synchronous version. |
| F13 | The Node entry point has 107 runtime exports, including `eq3`, `bufferedPayloadLen` and `sentinelTypeRef`. It omits types its own signatures use: `ScriptSummary`, `TxStatus`, `StatementSpan`, `Privilege`, `JsValue`. |
| F14 | `begin(false)` does not say what `false` means. `view`/`update` are names from Go's bbolt. |
| F15 | Limits mix `bigint` and `number`: `workMem: 1024` is valid and `maxCost: 100` is a type error. Privileges need `PrivilegeSet.empty().with("select")`. |
| F16 | Most option comments are `//`, which editors do not show. Two of 17 `SessionOptions` fields and none of 18 `OpenOptions` fields have JSDoc. |
| F17 | A Node extension imports from `jed-ts/browser/worker`. |
| F18 | `all()` failed on 20,000 rows of an integer and a 20-character string because of the 2 MiB default. |
| F19 | The async API has no `attach`/`detach`, commit hook, `dataVersion` or `upgradeCollations`. Only the notification gap is recorded today. |

### Keep

Integers read as `bigint`. `query` stays awaited before iteration, because it starts the statement
and reports errors before the first row. SQL and transport errors stay separate classes. Timestamps,
dates and intervals stay text: a `Date` would drop microseconds, and Node 24 does not enable
`Temporal` by default. `prepare`, `batch`, `executeScript` and `await using` keep their meaning.

## 4. The surface

Database, session and transaction share one interface, so a data-access function can accept any of
them. This is the role `Queryer` has in Go.

```ts
export interface Queryable {
  run(sql: string, params?: readonly Param[], options?: OperationOptions): Promise<RunResult>;
  get<T = Row>(sql: string, params?: readonly Param[], options?: OperationOptions): Promise<T | undefined>;
  all<T = Row>(sql: string, params?: readonly Param[], options?: OperationOptions): Promise<T[]>;
  query<T = Row>(sql: string, params?: readonly Param[], options?: OperationOptions): Promise<Rows<T>>;
  queryValues(sql: string, params?: readonly Param[], options?: OperationOptions): Promise<Rows<Value[]>>;
  prepare(sql: string): Promise<PreparedStatement>;
  batch(statements: readonly StatementInput[], options?: OperationOptions): Promise<RunResult[]>;
  executeScript(sql: string, options?: OperationOptions): Promise<ScriptSummary>;
}
```

A prepared statement has the same five query methods without `sql`. Its `batch` takes one
parameter array per execution.

- **`run` replaces `execute`.** With native parameters they would be the same method. `run`, `get`
  and `all` are the names `node:sqlite` and better-sqlite3 use.
- **`queryValues` is the exact path.** It yields today's tagged `Value[]`. Go made the same split
  with `QueryValues`. Any parameter list may still contain a `Value`.
- **`T` is an unchecked assertion**, as in other JavaScript drivers. The documentation says so.
- **`Rows<T>` has `columns: { name, type }[]`** in place of two parallel arrays.
  `Array.fromAsync(rows)` collects it.

### Values

| SQL type | Read as | Bind from |
|---|---|---|
| integers | `bigint` | `bigint`, safe integer `number` |
| `f32`, `f64` | `number` | `number` |
| `decimal` | `Decimal` | `Decimal`, `bigint`, safe integer `number` |
| `timestamptz` | text | text, `Date` |
| other date and time types, `uuid` | text | text |
| `json`, `jsonb` | JavaScript value | `json(value)`, JSON text |
| arrays | JavaScript array | JavaScript array, text form |
| composite, range, host types | text | text form, `Value` |

- **Large numbers (F2).** A `number` that is a safe integer binds as an integer; any other binds as
  `f64`. A number past 2^53 aimed at an `i64` column becomes `42804`: it may already have been
  rounded, so the caller passes a `bigint`. `-0` still binds as integer zero; `float64Value(-0)`
  keeps the sign.
- **Decimals (F3, F4).** Reading returns `Decimal`, which gains `Decimal.parse`, `toString` and
  `toJSON`. Making text bind to decimals instead would weaken a deliberate rule that a string never
  silently becomes a number ([types.md](types.md) §5) and would change every core.
- **JSON.** `json(value)` marks a parameter as JSON, so `[1, 2]` always means a SQL array. On read, a
  JSON number becomes a `number` when that keeps its value and a `Decimal` otherwise. For example,
  `9007199254740993` is not silently changed. A `json` value's original spacing, key order and
  duplicate keys remain available from `queryValues` or a cast to `text`.
- **Dates.** A `Date` is an instant, so it binds as `timestamptz`. For a `date` or `timestamp` column
  it is `42804`, because choosing a calendar day would need a time zone.
- **Array lower bounds** other than 1 are dropped in a JavaScript array. `queryValues` keeps them.

### Errors

```ts
if (error instanceof EngineError && error.code === "23505") console.log(error.constraintName);
```

`code` becomes a read-only property. Its type is the union of SQLSTATEs, generated from
`spec/errors/registry.toml`, so a misspelled code does not compile. The diagnostic fields become
read-only, and the builder methods leave the public declarations. A cancellation stays `57014` and
sets `cause` to `signal.reason`, matching how Go unwraps to the context's error.

### Transactions and options

- `transaction(fn, { readOnly, signal })` replaces `update` and `view`. `begin({ readOnly })`
  replaces `begin(false)`.
- Limits accept `number | bigint`. A non-integer or unsafe `number` is a `RangeError`.
- `defaultPrivileges` takes `["select"]`. `PrivilegeSet` becomes internal.
- `TxStatus` becomes `"idle" | "open" | "failed"`, like the other string unions.
- `all()` gets its own limit, `maxCollectBytes`, set apart from the streaming budget (D4).
- Every exported option and method gets JSDoc.

### Exports and package

- Classes are `Database`, `Session`, `Transaction`, `PreparedStatement` and `Rows`.
- `export *` of the value module becomes an explicit list. A test pins the names for each entry point.
- `jed-ts/extension` holds what an extension module imports, on Node or in a browser worker.
  `jed-ts/browser/worker` keeps only `startDatabaseWorker`.
- `jed-ts/internal` is not published.
- The package ships JavaScript and `.d.ts` files built by `tsc`. The repository still runs `.ts`
  directly, with no build step for development.

## 5. Installed-package checks

`mise run ts:package` compiles the package, installs the tarball in an isolated project and
checks its entry points. The application and extension compile under `strict`,
`noUncheckedIndexedAccess` and `exactOptionalPropertyTypes`. Negative tests cover misspelled
SQLSTATEs, writable diagnostics, internal error builders, unwrapped objects and unknown columns.

The Node consumer creates and reopens a file with the native lock addon, runs a worker extension
and connects a second worker with `ownership: "never"` to exercise the page-service client.
The browser check builds the installed package and its worker with Vite. The separate Chromium
suite exercises the browser API from source.

## 6. Decisions

| # | Question | Decision | Cost |
|---|---|---|---|
| D1 | Parameters as an array or spread? | **Array**: `get(sql, [id], { signal })`. Options get a fixed place on every method. | Leaves better-sqlite3's shape. A list parameter reads `[[1, 3]]`. |
| D2 | Decimals as `Decimal` or text? | **`Decimal`**. It round-trips and keeps the strict binding rule. | `row.price` is an object. Printing and JSON output still work through `toString` and `toJSON`. |
| D3 | How should F5 end? | **Default the async API's lock timeout to 5 seconds**, the same as `fileLockTimeoutMs`. It then fails `55P03`, with a hint about using `tx`. | Differs from PostgreSQL and the other cores, where the default waits forever. A legitimate wait over 5 seconds needs a setting. |
| D4 | How much may `all()` collect? | **64 MiB by default**, configurable. | More application memory by default. The figure is a judgment, not a measurement. |

## 7. Implementation details

- The async handle sets a default `lockTimeoutMs` of 5000 for both transient and explicit
  sessions. Set it on open or on one session, with zero for unlimited waits. This only changes
  the TypeScript application default. The shared engine and SQL corpus retain their defaults.
- A transaction signal applies to begin, operations through the transaction (including prepared
  statements and cursor fetches), and commit. Rollback and close remain available after abort.
  Cancellation cannot interrupt application code or undo an already published commit.
- `maxCollectBytes` bounds each `all` call. Streaming converts one row at a time within the
  result allowance. Both paths account for expanded values. SQL arrays must be rectangular.
  JSON numbers use a decimal comparison with the number's shortest decimal representation.
  `Decimal.toJSON()` returns text. The explicit `json` binder writes decimals as numeric tokens.
- `db.attach(name, {path, readOnly, ...})` without a path creates a memory attachment.
  File attachments require the Node file host. `detach(name)`, `upgradeCollations()` and
  `dataVersion(name)` use the existing engine operations. Await `setCommitHook(fn)` to register
  one application callback or pass null to remove it. Ordered worker messages deliver events
  separately from replies, so another process's commit can arrive while the handle is idle.
  Listener return values do not delay the worker or affect a commit.
- Development runs source directly. The package test stages an installable tarball with the
  local lock addon. Distribution still needs native prebuilds.

## 8. Risks

- **Row cost.** The Node `bench:ts_async` probe over 4,096 mixed rows on this x86-64 host
  measured a median of 8.18 ms before and 8.56 ms after for tagged results (+4.7%, within the
  benchmark noise threshold). Object rows took 8.54 ms. These are warm in-memory medians over
  35 samples after 20 warmups. The probe checks the checksum, count and cost against the direct
  core on each run.
- **Drift from Rust and Go.** Names will differ more. [api.md](api.md) §11 already intends each core
  to follow its own language, and the conformance corpus does not cover this layer.
- **The native Node package.** The Rust-backed prototype in `impl/node` still needs a full API
  ([TODO.md](../../TODO.md)). If it becomes a product it should adopt this surface, not a second one.
- **Internal callers.** The conformance harness and tools use the synchronous core. Only the
  `EngineError.code` change reaches them; the synchronous API keeps its shape.
