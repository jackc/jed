<script>
	import CodeTabs from '$lib/components/CodeTabs.svelte';
</script>

<svelte:head>
	<title>Session bindings — jed</title>
	<meta name="description" content="Give host functions typed, per-session values. Combine independent extensions and initialize their private state on first use." />
</svelte:head>

# Session bindings

A **session binding** gives [host functions](../host-functions/) a typed value for one session.
For example, a reporting application can supply a project ID and a retention period. Every query
on the session sees the same choices, including queries inside views.

Each extension makes its own **key** and can keep it private. The extension can export a helper
that validates a value and returns a binding. Collect the bindings from whichever extensions
you use and pass them together when opening a session. Two keys with the same value type are
independent. Binding the same key twice fails with `22023`.

## Two sessions on one database

Open [`tracker.jed`](../opening-a-database/) and use `current_project_id()` to choose a row
from `projects`. The function returns SQL `NULL` if the application omits the ID.
The key for `retention_days()` has a lazy initializer. Project 2 gets
the default of 30 days on first use. Project 7 supplies 90 days, so its session skips initialization.
Both functions return `i64`.

<CodeTabs topic="session-bindings" />

The example displays the same instant in both sessions, using the session time zone.

```text
Project 2, keep 30 days at 2024-01-15 07:00:00-05
Project 7, keep 90 days at 2024-01-15 07:00:00-05
```

## Reading a key

The callback passes its [call context](../host-functions/#call-context) to the key.

| Language | Make a key | Supply a value | Read in a callback | Absent |
|---|---|---|---|---|
| Go | `jed.NewSessionKey[T]()` | `key.Bind(value)` | `value, ok, err := key.Get(ctx)` | `ok == false` |
| Rust | `SessionKey::<T>::new()` | `key.bind(value)` | `key.get(ctx)?` | `None` |
| TypeScript worker | `new SessionKey<T>()` | `{ id, data }` on the client | `key.get(ctx)` | `undefined` |

In Rust, the key accepts `T: Send + Sync + 'static` and reads return `Option<Arc<T>>` after
error handling. Cloning the key preserves its identity. Pass the bindings in `db.session(opts)?`, then call
`session.begin(AccessMode::ReadOnly)?` for a pinned snapshot or
`session.begin(AccessMode::ReadWrite)?` to take the writer gate immediately.

Use `stable` for a function that reads fixed session inputs. If the function changes state in a
way that affects its answers, use `volatile`. A read by an `immutable` function fails with `38004`,
even when the key is absent. Prepare hooks and type input callbacks cannot read bindings (`0A000`).

SQL has no built-in way to list, read or change the bindings. Choose what each registered function
reveals and use [authorization](../authorization/) to control which functions and tables a caller
can access. Supplying a project ID alone does not restrict access to rows.

## Lazy initialization and lifetime

Use `jed.NewSessionKeyWithInitializer` in Go, `SessionKey::with_initializer` in Rust, or pass an
initializer to `new SessionKey` in TypeScript. Supply a synchronous function taking no arguments.
It must produce a value without calling back into jed. The first read runs it once for that
session. For a private cache, allocate the cache inside the initializer so every session gets a
fresh one, even when you reuse the session options.

- The executing session supplies the values for a prepared statement. A streaming cursor retains
  the bindings it needs for its lifetime.
- A rollback leaves bindings and initialized values intact. The database file contains neither.
- Bindings stay fixed for the session. Open a fresh session for a different caller. Each query
  issued directly on the database uses a fresh session with no explicit bindings.
- A binding can hold a reference to data you own. Reusing that reference across sessions shares
  the object. Keep any changes to a `stable` function's cache invisible to its answers, errors and
  cost accounting.

## TypeScript workers

The application sends plain data and an extension-defined identifier to the database worker.
In `configure`, use `registerSessionBinding` to associate the identifier with a worker-local
key and a decoder. The worker decodes explicit bindings when the session opens. Unknown
identifiers and invalid payloads fail at that point. Decoders and initializers must return
synchronously and leave `undefined` reserved for absent keys. Calls to the SQL function run
entirely in the worker.

The example uses Node's `extensionModule`. In a browser, put the identifiers and `configure`
in your [worker registration module](../host-functions/#browser-registration) and pass the
same binding data to `db.session`.

## The session time zone

The session [time zone](../../sql/types/#time-zones) has its own option, independent of host
bindings. It defaults to `UTC`. The example uses a fixed offset, `+05:00`, which means UTC−5 by
the POSIX sign convention. You can also use named zones from a loaded time-zone database.
To change the zone, call `set_time_zone` (Rust), `SetTimeZone` (Go), or
`await session.configure({ timeZone: "UTC" })` (TypeScript). An unknown zone passed to a
setter raises `22023`.

To display a `timestamptz` in that zone, use `session.render(&value)` (Rust),
`session.Render(value)` (Go), or a SQL cast to `text` on the TypeScript session. The underlying
value carries just the instant. Rendering it directly in Go or Rust uses UTC.
