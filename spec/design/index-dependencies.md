# Persisted expression dependencies

This is the admission and lifetime contract for B-tree expression keys and partial-index
predicates. It replaces the blanket rejection of expressions mentioning `timestamptz`.

## Admission

Resolution accumulates the dependencies of every operation, including operations nested in
casts, CASE, COALESCE, containers, and function arguments. Column reads and constants are
immutable regardless of their type. An operation's resolved overload, rather than the types
mentioned anywhere in the expression, determines its own dependencies. The shared function
catalog's volatility is authoritative for ordinary scalar calls: `array_to_string`, for one, is
`stable` as in PostgreSQL (it renders a `timestamptz` element in the session zone), so an index
over it is `42P17` whatever its element type. Specialized datetime syntax and overloads apply these
argument-sensitive rules:

| Operation | Dependency |
|---|---|
| NULL tests, same-type comparisons, instant subtraction | arguments only |
| EXTRACT / date_part from timestamptz, constant field `epoch` | arguments only |
| Other EXTRACT / date_part from timestamptz | session timezone |
| timestamp/date conversion crossing the timestamptz boundary | session timezone |
| timestamptz → text, or array → text whose element type contains timestamptz (timezones.md §9.5) | session timezone |
| to_json / to_jsonb / array_to_json / row_to_json / JSON_SCALAR / json[b]_build_array / json[b]_build_object whose argument type contains timestamptz ([json-sql-functions.md](json-sql-functions.md) §2.2) | session timezone |
| timestamptz ± interval (either order) | session timezone (the months/days steps run on the session zone's wall clock, interval.md §5) — unless the interval operand is a constant with zero months and days, a pure microsecond shift: arguments only |
| Two-argument date_trunc on timestamptz; six-argument make_timestamptz; age(timestamptz, timestamptz) | session timezone |
| AT TIME ZONE, explicit-zone date_trunc / make_timestamptz | arguments plus the explicit zone |
| UTC or a fixed numeric zone offset | no timezone-data dependency |
| Named zone | loaded zone's name, tzdata version, and TZif CRC-32 |
| Nonconstant zone expression | the complete loaded named-zone set |
| Clock, entropy, sequences, host session bindings, runtime text-to-date / relative date inputs | nonimmutable |
| A `timestamptz` string (literal, or inside array/range/record text) with no explicit offset | nonimmutable — folded in the session zone ([timezones.md](timezones.md) §9.3); an explicit offset or `±infinity` is a constant |

Session/clock/entropy/state dependencies reject CREATE INDEX with `42P17`, even under a
null test or an unselected CASE arm. This is compositional analysis, not a theorem prover.
The ordinary structural restrictions (no parameters, aggregates, windows, or subqueries)
remain. Errors and dependencies of children are not erased by a parent operation. Host
functions retain their immutable declaration and persisted component/version contract.

An explicitly named zone must be available when the index is created, including on an empty
table (`22023` otherwise). Dynamic zone expressions pin the entire currently loaded named
set, including aliases; UTC and fixed offsets remain available without a bundle. Pinning the
whole set makes arbitrary row-computed zones sound without predicting future row values.
Catalog size limits apply to this dependency list just as to other schema metadata. An empty
loaded version label is unpinnable (`42P17`); dependency counts and individual UTF-8 strings must
fit their u16 representation (`54000` otherwise).

## Persistence and use

Format **32** adds index_flags bit3 `has_timezone_deps`. When set, after the optional host
dependency list, write `u8 dynamic` (0 or 1), `u16 count`, then count entries:
`u16 name_len`, UTF-8 name, `u16 version_len`, UTF-8 tzdata version, `u32 tzif_crc32`.
Names are exact and case-sensitive, sorted by UTF-8 bytes, unique, and nonempty. A static
list must be nonempty; a dynamic list may be empty. Only B-tree indexes admit the flag.
An index with no timezone dependencies writes no extra bytes. The CRC identifies the loaded
TZif content in addition to its release label; it is an integrity stamp, not authentication.

At index resolution, compare its persisted dependencies with the loaded data. Static lists
require every named entry to match. Dynamic lists require exact equality with the loaded set.
A missing or different dependency is `XX002`: read planning excludes that index and uses other
valid access paths; writes to its table fail before mutation. Opening and reading stored rows
does not require timezone data. A query that itself calls an unavailable zone still reports
the normal evaluation error. Dynamic-dependent index plans are not cached across statements,
so a different environment's loaded zone set cannot leave a stale admissibility decision.

## Rebuilding

After reopening the database with an environment that loads the desired bundle (loading is additive,
first definition wins; [environment.md](environment.md)), rebuild each affected index — this is the
explicit atomic rebuild the pin waits for:

```sql
REINDEX INDEX active_accounts;      -- or REINDEX TABLE accounts, or REINDEX DATABASE
```

`REINDEX` ([indexes.md](indexes.md) §10) re-resolves the key and predicate against the loaded data,
pins the zones it now reads, and rebuilds the tree, verifying uniqueness, in one all-or-nothing
statement. A zone the expression names that is still missing is `22023`. `REINDEX` retains
selected overloads ([extensibility.md §8.0](extensibility.md)). For this timezone example
with no overload changes it has the effect of a transactional drop and create.

```sql
BEGIN;
DROP INDEX active_accounts;
CREATE UNIQUE INDEX active_accounts ON accounts (email)
  WHERE (deleted_at AT TIME ZONE 'America/New_York')::date >= DATE '2026-01-01';
COMMIT;
```

Either way the existing DDL transaction machinery makes replacement, dependency adoption, and
uniqueness validation atomic. A failed build leaves the old committed index and its pins intact
after rollback. DROP INDEX remains possible with missing or mismatched dependencies.

`ALTER COLUMN … TYPE` rebuilds all surviving indexes ([alter.md §3.3](alter.md)). It also
rechecks expression keys and predicates against the final column types and records the host
function and timezone dependencies of the overloads they now use, even on an empty table.
The new dependencies become visible only if the entire statement succeeds.

## Verification

Shared SQL conformance covers positive compositions, unsafe casts and constructors, partial
uniqueness and membership transitions, and matching indexed/full-scan results. PostgreSQL is
the oracle except for documented stronger argument-sensitive admission (epoch extraction and
explicit-zone make_timestamptz) and dependency lifecycle. Per-core host tests cover differing
session zones, missing/skewed bundles, dynamic zone sets, transaction rollback on failed rebuild,
the `REINDEX` re-pin (including a rolled-back one), and prepared-plan invalidation. Byte fixtures and cross-core round trips cover the new flags,
dependency ordering and encoding, and corruption checks.
