# The `time` type — design

> The reasoning behind the `time` time-of-day type. The **data is authoritative**
> ([../types/scalars.toml](../types/scalars.toml) — the type, family, encoding method;
> [../types/compare.toml](../types/compare.toml) — comparability/ordering;
> [../types/casts.toml](../types/casts.toml) — casts;
> [../functions/catalog.toml](../functions/catalog.toml) — operators and functions;
> [../fileformat/format.md](../fileformat/format.md) — the on-disk value codec + type directory entry;
> [../encoding/times.toml](../encoding/times.toml) — the parse/render byte vectors).
> This doc is the *why* and the precise parse/render/arithmetic the three cores must reproduce
> **byte-identically** (CLAUDE.md §2, §8). It is the sibling of [timestamp.md](timestamp.md) and
> [date.md](date.md), and reuses their field readers verbatim.

`time` (`time without time zone`) is a **time of day** — hours, minutes, seconds and microseconds,
with **no date and no zone**. It is PostgreSQL's `time`: the time-of-day member of the datetime
family, the companion of `date` (`date + time` is a `timestamp`). The non-goal is wire/`pg_catalog`
fidelity (CLAUDE.md §1); the goal is PostgreSQL's *observable* `time` behavior on the surface we
implement.

**`time with time zone` (`timetz`) is not implemented — a maintainer decision.** PostgreSQL itself
discourages it (a zone offset without a date cannot follow daylight-saving rules), and the type
would carry a stored offset, the one datetime value jed would not normalize to a zone-free form
([timezones.md](timezones.md) §2). The spellings `time with time zone`, `time(p) with time zone` and
`timetz` are `0A000` (*feature not supported*) wherever a type is named, and so is the bare
`CURRENT_TIME` / `CURRENT_TIME(p)`, which PostgreSQL types `timetz` (§8). This is a decision, not a
deferral; it has no `TODO.md` entry.

## 1. Representation — i64 microseconds since midnight

A value is an **`i64` count of microseconds since midnight**, `0 ..= 86 400 000 000`. The top value
is **`24:00:00`**, which PostgreSQL admits as a distinct end-of-day time (`'24:00:00'::time >
'23:59:59.999999'`); it is a real value, ordered last, not an alias of `00:00:00`. Microsecond
resolution matches PostgreSQL (`TimeADT` is the same `int64`). There are **no infinity sentinels**
(PostgreSQL has none for `time`; `'infinity'::time` is `22007`) and so no special values to skip in
comparison, keys or storage.

`time` is **its own family**. It does not compare with `timestamp`, `date`, `interval` or text
(no operator, `42883`): PostgreSQL's implicit `time → interval` cast, which would make `time < interval`
well-typed, is not adopted (§9).

## 2. Parsing — a text literal adapting in a time context

A `'…'` literal adapts in a time context (a `time` column or sibling operand, the `TIME '…'` typed
literal, `CAST('…' AS time)`), parsed at resolve time like `date`/`timestamp` — a bad literal in a
`WHERE` traps before any scan. The grammar is the time portion of the timestamp grammar
([timestamp.md](timestamp.md) §3), optionally behind a date that is validated then dropped:

```
input    := special | [ date ' ' ] time [ offset ] [ ' ' era ]
special  := 'allballs'                               # case-insensitive → 00:00:00
date     := year '-' month '-' day                   # validated as timestamp's, then discarded
time     := hour ':' minute [ ':' second [ '.' frac ] ]
offset   := 'Z' | ('+'|'-') HH [ ':' MM [ ':' SS ] ]   # validated, then ignored
era      := 'BC' | 'AD'                              # accepted and unused
```

Rules (the field readers are timestamp's, so the digit/whitespace rules cannot drift):

- **Hours, minutes and seconds.** `hour` `0–23`, plus `24` when the minute, the second and the
  rounded fraction are all zero (`24:00`, `24:00:00`, `24:00:00.0000001`); `minute` `0–59`;
  `second` `0–59`. Digit counts are free (`1:2:3` is `01:02:03`). Surrounding whitespace is
  trimmed; interior spacing is strict.
- **Fraction.** 0–6 digits are exact; 7+ round to the microsecond **half away from zero**
  (timestamp.md §3). A carry may reach exactly `24:00:00` (`23:59:59.9999995` is `24:00:00`,
  PostgreSQL agrees) and no further, because a 24-hour time admits no fraction.
- **Date prefix.** `'2024-01-15 12:34:56'::time` is `12:34:56`: the date fields are checked exactly
  as a timestamp's (`22008` for month 13, Feb 30, …) and dropped. The separator is a single space —
  PostgreSQL's `time_in` rejects the ISO `T` form (`'2024-01-15T12:34:56'`), and so does jed
  (`22007`). A trailing era is accepted and has no effect, as in PostgreSQL.
- **Offset.** A numeric offset is parsed and range-checked as timestamp's (`±15:59:59`, else
  `22008`, where PostgreSQL reports `22009`) and **ignored** — PostgreSQL's `time_in` drops it too.
- **`allballs`** is PostgreSQL's constant `00:00:00`. **`now`** (the current time of day) is **not**
  accepted — `22007` — matching the timestamp family, whose clock-relative literals are deferred
  ([timestamp.md](timestamp.md) §3); `localtime` (§8) is the clock reader.

**Errors.** Malformed syntax is `22007`; a syntactically valid field out of range (`25:00`, `10:60`,
`:60` seconds, `24:00:01`, a bad date prefix, an offset past `±15:59:59`) is `22008`.

**Documented PG divergences** (oracle-checked, ledgered in `oracle_overrides.toml`), each the same
strict-ISO posture as timestamp's ([timestamp.md](timestamp.md) §3):

- `:60` seconds: PostgreSQL rolls it into the next minute (`12:00:60` → `12:01:00`); jed rejects it
  (`22008`).
- Non-ISO spellings PostgreSQL accepts — `AM`/`PM` (`'1:00 pm'`), ISO-8601 basic (`'040506'`), a
  leading `T` with no date, zone names and abbreviations (`'12:34:56 PST'`) — are `22007` in jed.
- An exact sub-microsecond tie rounds half away from zero; PostgreSQL rounds it half to even.

## 3. Rendering — byte-identical canonical text

`HH:MM:SS`, each field zero-padded to two digits (`hour` may be `24`), then the fraction **only when
the microsecond part is nonzero**, trailing zeros trimmed: `00:00:00`, `10:00:00.5`,
`00:00:00.0001`, `24:00:00`. Pure integer formatting, no locale — PostgreSQL's `ISO` `time_out`. The
JSON conversions emit the same text as a JSON string (`to_json(time '10:00:00.5')` is
`"10:00:00.5"`, [json-sql-functions.md](json-sql-functions.md) §2.2).

## 4. Precision typmod — `time(p)`

A `time` column, composite field, array element, domain base or cast target may declare a precision
`p`, `0 ≤ p ≤ 6` (a larger `p` is reduced to 6, PostgreSQL warns; a negative `p` or a second
modifier is `42601`) — the same modifier rules, catalog text and tracking as `timestamp(p)`
([timestamp.md](timestamp.md) §8). The value is rounded **half up** to `10^(6−p)` µs —
PostgreSQL's `AdjustTimeForTypmod`, `(t + half) / scale * scale`; time is never negative, so this is
the engine's half-away-from-zero rule measured from midnight (no 2000-01-01 shift, unlike
timestamp). A rounding may reach `24:00:00` (`'23:59:59.5'::time(0)` is `24:00:00`) and never past
it. It applies wherever a timestamp typmod does: literal adaptation, casts (of a literal, a runtime
`time`, `timestamp`, `timestamptz`, `interval` or `text`), assignment, a constant `DEFAULT`,
composite fields, and arrays (`time(2)[]` rounds each element). `jed_columns` shows `time(3)` — jed's
canonical name with PostgreSQL's modifier, as for `timestamp(3)`
([introspection.md](introspection.md) §5).

## 5. Comparison, keys, storage

- **Comparison.** `time × time` compares the `i64` (signed numeric order, so `24:00:00` is the
  largest value). NULL sorts last ascending; `IS [NOT] DISTINCT FROM` is the null-safe form. One
  `operator_eval` per compare, like every scalar compare ([cost.md](cost.md)).
- **Key encoding.** The `i64` `int-be-signflip` rule, width 8 ([encoding.md](encoding.md) §2.1),
  verbatim — the timestamp key. A `time` primary key, secondary index, `UNIQUE`, foreign key, ordered
  index slot, GIN element (`time[]`), composite field and array element key all follow from it, and
  the point/range/key-set pushdown that serves a timestamp key serves a time key.
- **On disk** (its own type directory entry from `format_version` 74, type code **24** from v66
  through v73 — [format.md](../fileformat/format.md)): a `time` is a `timestamp` for **every byte
  rule** — the 8-byte value body, the precision typmod `p` (`−1` for none) of its type reference
  (column, composite field, array element descriptor, domain base), the
  fixed-width 8-byte leaf slot and its base-plus-offsets regions, the elided primary-key column (the
  body *is* the key), and the statistics. A reader additionally rejects (`XX001`) a decoded `time`
  value outside `0 ..= 86 400 000 000` wherever it decodes one (the forged
  `malformed_time_value.jed` fixture pins it, `suites/storage/malformed_time_value.test`); the
  integrity check reports such a row as `value_undecodable`, and a `time(p)` value not already
  rounded to `p` digits as `typmod_violation` ([integrity-check.md](integrity-check.md) §3).

## 6. Arithmetic

PostgreSQL's operators over `time` (`pg_operator`), each one `operator_eval`:

| Operator | Result | Rule |
|---|---|---|
| `time − time` | `interval` | `micros = a − b`, months/days 0 (so `00:00 − 24:00` is `-24:00:00`) |
| `time + interval`, `interval + time` | `time` | `(t + i.micros) mod 86 400 000 000`, floor modulo; the interval's months and days are **ignored** |
| `time − interval` | `time` | `(t − i.micros) mod 86 400 000 000`, floor modulo |
| `date + time`, `time + date` | `timestamp` | the date at midnight (the `date → timestamp` cast) plus `t`; a `±infinity` date stays that infinity; a result past jed's timestamp range (or onto a sentinel) is `22008` |

The wrap is `time_pl_interval`'s: `result = (t + m) − ⌊(t + m) / day⌋·day`, then `+ day` if negative —
exactly the floor modulo, so the result lies in `0 ..= day − 1` and arithmetic never produces
`24:00:00` (`time '24:00' + interval '0'` is `00:00:00`, as in PostgreSQL). jed reduces `m` modulo a
day first so `t + m` cannot overflow `i64`; for every interval PostgreSQL can represent without
overflow the answer is identical. A NULL operand propagates. Any other combination — `time + time`,
`time * 2`, `interval − time`, `timestamp ± time`, `date − time` — has no operator, `42883` (§9).

## 7. Casts

| Cast | Rule | Volatility |
|---|---|---|
| `text`/`varchar`/`bpchar` → `time` | §2's parse, per row (`22007`/`22008`) | **stable** (PostgreSQL's `time_in` admits `now`) — `42P17` in an index expression |
| `time` → `text`/`varchar(n)`/`bpchar` | §3's render | immutable |
| `timestamp` → `time` | the wall clock's time of day (floor modulo a day); `±infinity` → **NULL** (PostgreSQL's `timestamp_time`) | immutable |
| `timestamptz` → `time` | the session-zone wall clock's time of day ([timezones.md](timezones.md) §9.3), one `timezone` unit; `±infinity` → NULL | stable |
| `interval` → `time` | `micros mod 86 400 000 000`, floor modulo; months and days ignored (`interval '-1 hour'` is `23:00:00`) | immutable |
| `time` → `interval` | `micros = t`, months/days 0 (`24:00:00` stays `24:00:00`) | immutable |
| `time` → `time(p)` | §4's rounding | immutable |

All are **explicit** (PostgreSQL makes `timestamp → time` assignment and `time → interval` implicit;
jed keeps cross-family datetime casts explicit, [date.md](date.md) §4, so `INSERT INTO time_col
SELECT ts` is `42804`). Every other source or target (`date ↔ time`, numbers, `boolean`) is a
forbidden pair (`42804`; PostgreSQL `42846`). NULL casts to NULL. The cast of a string literal
folds at resolve; the runtime casts charge the cast node's `operator_eval` (plus the `timezone`
unit above).

## 8. Functions

- **`EXTRACT(field FROM time)`** → `numeric` and **`date_part(text, time)`** → `f64` — PostgreSQL's
  `time_part_common`, through the shared extract kernel and unit-alias lookup
  ([timezones.md](timezones.md) §9.2/§9.6). Fields: `microseconds` (`sec·10⁶ + µs`, scale 0),
  `milliseconds` (scale 3), `second` (scale 6), `minute`, `hour` (`24` at `24:00:00`), `epoch`
  (`t / 10⁶`, scale 6). Every other recognized unit is `0A000` ("unit X not supported for type time
  without time zone"), a reserved word other than `epoch` and an unknown unit `22023` (PostgreSQL's
  `time_part_common` reports both as *not recognized*). Both immutable.
- **`make_time(hour i32, min i32, sec f64)`** → `time` — PostgreSQL's `make_time` with its
  `float_time_overflows` checks: `hour 0–24`, `min 0–59`, `sec` rounded to microseconds within
  `0 ..= 60 000 000`, and the total not past `24:00:00`, else `22008`
  ("time field value out of range"). So `make_time(10, 11, 60)` is `10:12:00` and
  `make_time(24, 0, 0)` is `24:00:00`. `sec` folds to µs as `make_timestamp`'s does (one
  correctly-rounded multiply, half away from zero — [functions.md](functions.md) §11; PostgreSQL's
  `rint` differs only at an exact half-microsecond tie). Integer arguments of any width; named
  notation with PostgreSQL's names (`hour`, `min`, `sec`). Immutable.
- **`min(time)` / `max(time)`**, and `GREATEST`/`LEAST`/`COALESCE`/`CASE`/`DISTINCT`/`GROUP BY`/
  `ORDER BY`/window ordering over `time` follow from the comparison.
- **`LOCALTIME` / `LOCALTIME(p)`** → `time` — the transaction clock ([entropy.md](entropy.md) §1) as a
  wall clock in the session zone, its time of day, rounded to `p` (§4) when given. STABLE, one
  `timezone` unit; `42P17` in an index expression. Parser sugar: `LOCALTIME` desugars to the
  `localtime()` catalog function and `LOCALTIME(p)` to `CAST(localtime() AS time(p))`, so the default
  column label is `localtime` (PostgreSQL's). Its siblings land in the same slice
  ([functions.md](functions.md) §12): `LOCALTIMESTAMP` / `LOCALTIMESTAMP(p)` → `timestamp` (the same
  clock read as a session-zone wall clock), and `CURRENT_TIMESTAMP(p)` → `timestamptz` (`now()`
  rounded to `p`). `p` is an unsigned integer literal (`42601` otherwise); `p > 6` is reduced to 6.
  **`CURRENT_TIME` / `CURRENT_TIME(p)`** is `0A000`: PostgreSQL types it `timetz` (the decision
  above).
- **Not provided.** `date_trunc`, `to_char`, `age`, `generate_series`, `OVERLAPS`, and a `time` range
  type do not exist for `time` in PostgreSQL either — the `date_trunc(text, time)` and
  `to_char(time, text)` calls PostgreSQL accepts resolve through its implicit `time → interval`
  cast and return an `interval`/text of the interval (§9). A `RANGE` window frame with a value offset
  over a `time` key is `0A000`, as for every datetime key ([window.md](window.md) D4).

## 9. Implicit-cast divergences

PostgreSQL's catalog makes `time → interval` an **implicit** cast, so a `time` operand silently
becomes an `interval` wherever no `time` overload exists: `time '10:00' * 2` is `20:00:00` (an
interval), `interval '1 hour' − time '10:00'` is `-09:00:00`, `timestamp '…' + time '01:00'` adds an
hour, `date_trunc('hour', time '…')` and `to_char(time '…', …)` take the interval overloads. jed has
no implicit datetime casts ([timezones.md](timezones.md) §9.1), so each of these is `42883` (no
such operator or function): write `t::interval`. Ledgered in `oracle_overrides.toml` where the
corpus shows one.

## 10. Containers and the rest of the surface

- **Arrays** — `time[]` and `time(p)[]` columns, `ARRAY[…]`, `'{…}'::time[]` (`array_in` with §2's
  parse), `array → text`, GIN `array_ops` over a `time[]` column ([gin.md](gin.md)).
- **Composite fields** and **domains** over `time` / `time(p)`, with the typmod in the field / base
  descriptor ([composite.md](composite.md), [domain.md](domain.md)).
- **Ranges** — PostgreSQL ships no `time` range type; `time` is not a range subtype.
- **JSON** — the conversions render §3's text; a JSON record / `JSON_TABLE` column of type `time`
  reads a JSON string through §2's parse.
- **Host API** — the engine value is µs since midnight: Rust `Value::Time(i64)`, Go the `ValTime`
  kind built by `TimeValue(int64)` (`Scan` into a `*time.Duration`, which `Values()` returns), TS
  `{ kind: "time", micros: bigint }` (the ergonomic layer returns the canonical text, as for `date`);
  a parameter typed `time` binds a value of that kind or reads a text value through §2. A Go
  `time.Duration` is not bound as a `time` (it is not a time of day).
- **Statistics and the estimator** treat a `time` column as a fixed-width 8-byte integer-ordered
  column, like `timestamp` ([statistics.md](statistics.md)).

## 11. Determinism checklist

1. **Floor modulo** for every wrap (`time ± interval`, `interval → time`, `timestamp → time`): Rust
   `rem_euclid`, Go a floor-mod helper, TS `bigint` with a floor helper. A truncating `%` corrupts
   negative intervals and pre-1970 timestamps.
2. **TS µs math in `bigint`** (the value exceeds 2⁵³ only past the day, but the interval operand
   does not).
3. **`24:00:00`** — accepted only with zero minutes, seconds and rounded fraction; renders as `24`;
   orders last; arithmetic never produces it, rounding may.
4. **Typmod** — half up from midnight, no epoch shift, may land on `24:00:00`.
5. **Strict island** — no implicit `time → interval`; `time × interval` has no operator, `42883`.
6. **Distinct on-disk type** (its own directory entry; code 24 through v73) and `Value` variant; never collapse to `i64` or `timestamp` (the
   render needs the type).
7. **Reader range check** — a stored value outside `0 ..= 86 400 000 000` is `XX001` in every core.
