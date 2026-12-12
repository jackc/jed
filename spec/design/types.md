# Type system — design

> The reasoning behind the type-system data tables. The **data is authoritative**
> ([../types/scalars.toml](../types/scalars.toml),
> [../types/compare.toml](../types/compare.toml),
> [../types/casts.toml](../types/casts.toml)); this doc is the *why*. When a decision here
> changes, change it in the data and here in the same edit, and update
> [CLAUDE.md](../../CLAUDE.md) if it revises a load-bearing commitment.

The type system is **the product** (CLAUDE.md §4): a deliberate, strict, static type
system — "like SQLite, but with a real type system." It is designed as data, before the
executor, so that every implementation tests against one shared contract instead of
discovering semantics in code.

## 1. Scope: the storable scalar set

The storable scalar types are three signed integers (CLAUDE.md §4) plus `text`, `boolean`,
`decimal`, `bytea`, `uuid`, the temporal types `timestamp`/`timestamptz`/`interval`, and the
binary floats `f32`/`f64`:

| Canonical id | Aliases | Bits | Range |
|---|---|---|---|
| `i16` | `smallint` | 16 | −32768 … 32767 |
| `i32` | `int`, `integer` | 32 | −2147483648 … 2147483647 |
| `i64` | `bigint` | 64 | −9223372036854775808 … 9223372036854775807 |
| `text` | `varchar`, `character varying`, `string` | — | variable-width UTF-8 (collation `C`) |
| `boolean` | `bool` | — | `{false, true}`, ordered false `<` true |
| `decimal` | `numeric`, `dec` | — | exact base-10 (`numeric(p,s)`, `1≤p≤1000`, `0≤s≤p`) |
| `bytea` | — | — | variable-width raw bytes (unsigned byte order) |
| `uuid` | — | 128 | fixed 16-byte value, RFC 4122 (unsigned byte order) |
| `timestamp` | `timestamp without time zone` | 64 | zoneless wall clock, i64 microseconds ([timestamp.md](timestamp.md)) |
| `timestamptz` | `timestamp with time zone` | 64 | UTC instant, i64 microseconds ([timestamp.md](timestamp.md)) |
| `interval` | — | — | span of months/days/micros, 128-bit canonical ([interval.md](interval.md)) |
| `f32` | `real` | 32 | IEEE 754 binary32 ([float.md](float.md)) |
| `f64` | `double precision` | 64 | IEEE 754 binary64 ([float.md](float.md)) |
| `bpchar` | `char(n)`, `character(n)`, `nchar(n)` (keywords; bare = length 1) | — | blank-padded UTF-8, trailing spaces insignificant ([bpchar.md](bpchar.md)) |

The integers are signed, two's-complement. **`text`** is the first storable non-integer
scalar — a variable-width UTF-8 string with one defined collation, `C` (byte / code-point
order); see §11 for the collation decision and its deferred features. **`boolean`** (aliases
`bool`) is the second storable non-integer scalar: it is the result type of comparisons and the
logical connectives and the type of the `TRUE`/`FALSE` literals, and is now **storable** as a
column (`storable = true` in [../types/scalars.toml](../types/scalars.toml)) — `CREATE TABLE
t(flag boolean)`, INSERT/store/retrieve, `boolean × boolean` comparison and `ORDER BY` all work
(§9); a boolean **PRIMARY KEY**/index is **supported** — its fixed-width `bool-byte` key encoding
is exercised (§9, [encoding.md §2.9](encoding.md)), making boolean the second non-integer key type
after uuid; `boolean ⇄ i32` casts have since landed (both explicit, the only PG widths — §9, §10).
**`decimal`** (aliases `numeric`, `dec`)
is the third storable non-integer scalar — an exact base-10 numeric (§12,
[decimal.md](decimal.md)); its landing **binds the decimal-rounding decision** of CLAUDE.md §8
(settled: round **half away from zero**) and keeps binary floats out of the compare/text paths
entirely. **`bytea`** (§13) is the fourth storable non-integer scalar — a variable-width binary
string (raw bytes), compared by unsigned byte order. **`uuid`** (§14) is the fifth — a fixed
16-byte value (RFC 4122), compared by unsigned byte order, and the **first non-integer type
usable as a `PRIMARY KEY`** (its fixed-width key encoding is exercised, lifting the key narrowing
the other non-integer types still defer). The temporal types
(`timestamp`/`timestamptz`/`interval`) and the binary floats (`f32`/`f64`) have since
landed, each with its own design doc ([timestamp.md](timestamp.md), [interval.md](interval.md),
[float.md](float.md)), and so has the time of day `time` ([time.md](time.md)); `boolean`,
`timestamp`, `timestamptz`, `date`, `time`, the variable-width
`text`/`bytea` (the `…-terminated-escape` key encoding, encoding.md §2.4/§2.6) and `decimal`
(the `decimal-order-preserving` encoding, encoding.md §2.5), and `interval` (the
`interval-span-i128` 16-byte span encoding, encoding.md §2.10) join `uuid` as non-integer
`PRIMARY KEY` types, leaving `f32`/`f64` as the **only** non-key scalars (the principled
determinism carve-out — encoding.md §2.8). The **`range` container** is keyable too — the
**first container key** (the recursive `range-bounds` encoding, encoding.md §2.11), so a range is a
valid `PRIMARY KEY` / ordered index / `UNIQUE` / FK target. The remaining scalars (`json`/`jsonb`,
and the `composite`/`array` containers as keys) are still **deferred**. The float-formatting and NaN/∞
decisions of CLAUDE.md §8 are now **settled** by the landed floats ([float.md](float.md)): they
keep their own PG total order and the `R` render tag (ledgered in the determinism exceptions),
and stay off the *decimal* compare/text path (decimal is finite and exact, never NaN/∞ — §12).
The **collation** decision (§8) is settled in §11: one collation, `C`. Boolean, text, decimal,
bytea, and uuid each add real divergence-prone behavior (a render form beyond `I`, three-valued
Kleene connectives — §10; UTF-8 vs. UTF-16 ordering — §11; exact base-10 arithmetic +
display-scale — §12; a hex literal/render form — §13; and PG-flexible uuid input + a fixed-width
non-integer key — §14) on the smallest possible surfaces.

## 2. Canonical names vs. aliases

Each type has one **canonical id** (`i16`/`i32`/`i64`) plus accepted SQL aliases. The
canonical id is the single name that appears in error messages, the catalog, and the
conformance corpus's `query` column-type tags. Why one canonical name: determinism
(CLAUDE.md §10). If two implementations could each pick a different spelling — `smallint`
vs `i16` — in output, the conformance corpus would spuriously diverge. Aliases are an
input convenience only; they normalize to the canonical id immediately at parse time.

Every canonical id and alias is **lowercase**, and a type name is matched **byte-exactly on the
folded name** ([grammar.md §3](grammar.md)), as PostgreSQL: a bare `INT4` / `Int4` folds to `int4`
and resolves to `i32`, a quoted `"int4"` resolves too, but a quoted `"INT4"` is an unknown type
(`42704`). Multi-word names (`double precision`, `timestamp with time zone`) are keyword sequences
and accept only bare words. User type names (composite types) follow the same exact-name rule.

We name the canonical types by their width **in bits** under the **`i`/`f` prefix**
(`i16`/`i32`/`i64`, `f32`/`f64`) — the convention common across programming languages
(Rust `i32`, Go/Zig `i64`, `f64`) — rather than PostgreSQL's byte-count spellings
(`int2`/`int4`/`int8`, `float4`/`float8`). Accepted **aliases** are the SQL-standard words
(`smallint`, `integer`/`int`, `bigint`; `real`, `double precision`, `float`) **and**
PostgreSQL's byte-shorthand (`int2`/`int4`/`int8`, `float4`/`float8`), so both ordinary SQL
(`CREATE TABLE t (x smallint)`) and pasted PG DDL (`x int8`) work.

The **`i`/`f` prefix is load-bearing**, not cosmetic. It makes jed's bit-namespace
(`i8`…`i64`) **lexically disjoint** from PostgreSQL's byte-namespace (`int2`…`int8`): the
two `8`s can never collide, because one is spelled `i8` and the other `int8`. That is what
lets jed accept the full PG byte-shorthand *and* keep the door open for a future 8-bit type:

- `int8` → `i64` (PG's bigint shorthand), unambiguously, while
- `i8` stays **free** for a future 8-bit integer.

Had we kept PostgreSQL's own `int`-prefix for the bit-names (`int16`/`int32`/`int64`), the
shared prefix would have forced a choice between accepting `int8` (= 64-bit, foreclosing an
8-bit type) and rejecting it (losing PG compatibility) — the classic `int8` ambiguity. The
prefix dissolves it. This also extends cleanly to future **range types**: PG's `int8range`
becomes an atomic alias for the canonical `i64range` with no collision against a future
`i8range`. The canonical choice is arbitrary-but-fixed; what matters is that it is fixed.

The old jed names `int16`/`int32`/`int64`/`float32`/`float64` are a **clean break** — no
longer accepted (an unknown type, 42704), replaced wholesale by the `i`/`f` prefix.

**The integers are preloaded types** ([host-types.md §2.2](host-types.md),
[layout-classes.md §13.7](layout-classes.md) 7b): the engine holds `i16`, `i32` and `i64` as types
of layout classes `int16`, `int32` and `int64`, with the text input of §5 and the decimal digits
as their input and output, through the same path as a host type of that class. Their names
(aliases included), type directory entries (codes `1`, `2` and `3` through `format_version` 73), arithmetic and overflow trap (§3),
comparison and promotion (§4), casts (§5) and literal typing (§6) are their own and do not change;
their values keep their inline forms.

**The temporal types are preloaded types** too ([layout-classes.md §13.7](layout-classes.md) 7c):
`date` of layout class `int32`, and `time`, `timestamp` and `timestamptz` of class `int64`, with
the literal parsing and canonical rendering of [date.md](date.md), [time.md](time.md) and
[timestamp.md](timestamp.md) as their input and output. Each is its own type, never its class's
integer: `date` is not `i32`, and `timestamp` is not `i64`. Their names (aliases included), type
directory entries (codes `16`, `24`, `9`, `10` through v73), precision typmods (§16), calendar arithmetic, clock-relative
literals, time-zone rules ([timezones.md](timezones.md)), casts and range types are their own and
do not change; their values keep their inline forms.

**`boolean` is a preloaded type** too ([layout-classes.md §13.7](layout-classes.md) 7d): of layout
class `bool`, with the literal forms of §9 (`boolin`) and `t`/`f` (`boolout`) as its input and
output. Its names (`bool` included), type directory entry (code `5` through v73), three-valued logic and connectives
(§9), casts and catalog rows are its own and do not change, and it stays the type every place that
needs a boolean holds; its values keep their inline form. A host type of class `bool`
([host-types.md §2.1](host-types.md)) has its bytes but is not `boolean`.

**The floats are preloaded types** too ([layout-classes.md §13.7](layout-classes.md) 7f): `f32` of
layout class `float32` and `f64` of class `float64`, with the literal spellings of
[float.md](float.md) §4 (`float4in`/`float8in`) and the shortest round trip of §9
(`float4out`/`float8out`) as their input and output. `f32` is never `f64`. Their names (`real`,
`float4`, `double precision`, `float` and `float8` included), type directory entries (codes `13`,
`12` through v73),
arithmetic, casts and promotion ([float.md](float.md)) and catalog rows are their own and do not
change; their values keep their inline forms. No host type claims a float class yet.

**`text` and `bpchar` are preloaded types** too ([layout-classes.md §13.7](layout-classes.md) 7g):
both of layout class `varbytes`, with `textin`/`bpcharin` (valid UTF-8 without NUL, else `22021`,
§11) and `textout`/`bpcharout` (the text itself) as their input and output. `varchar(n)` is `text`
with a length typmod (§15), not a type of its own, and `text` is never `bpchar` or `bytea`, though
all three share the class. Their names (`varchar`, `character varying`, `string`, and the
`char(n)`/`character(n)` spellings of [bpchar.md](bpchar.md) §1 included), type directory entries
(codes `4`, `23` through v73), length typmods, collation (§11, [collation.md](collation.md)), `bpchar`'s padding and
trailing-space-insensitive key (bpchar.md §3–§4), string functions, operators, pattern matching,
casts and catalog rows are their own and do not change; `text` stays the type every untyped string
literal, I/O cast and text rendering holds; their values keep their inline forms. A host type of
class `varbytes` is none of them and is not collatable.

**`decimal` and `interval` are preloaded types** too ([layout-classes.md §13.7](layout-classes.md)
7h): `decimal` of layout class `decimal` (aliases `numeric`, `dec`; code `6` through v73) and `interval` of class
`interval` (code `11` through v73), with `numeric_in`/`numeric_out` ([decimal.md](decimal.md) §6) and
`interval_in`/`interval_out` ([interval.md](interval.md) §3–§4) as their input and output.
`decimal`'s entry carries its rule from typmod to stored width: a `numeric(p,s)` table column's
2-, 4-, 8- or 16-byte slot ([decimal.md](decimal.md) §6a), the class `decimal` at every width.
Their names, typmods (`numeric(p,s)`, the interval qualifiers and precision), arithmetic, result
scales and rounding, promotion, casts, aggregates, functions, `interval`'s span comparison and
catalog rows are their own and do not change; their values keep their inline forms. No host type
claims either class.

**`json`, `jsonb` and `jsonpath` are preloaded types** too ([layout-classes.md §13.7](layout-classes.md)
7j): `json` of layout class `varbytes` (code `18`), `jsonb` of class `jsonb` (code `19`) and
`jsonpath` of class `varbytes` (code `20`), with `json_in`/`json_out` ([json.md](json.md) §4, §6.2),
`jsonb_in`/`jsonb_out` (json.md §2, §6.2) and `jsonpath_in`/`jsonpath_out`
([jsonpath.md](jsonpath.md) §2) as their input and output. `json` and `jsonpath` are not comparable
(their `equality` and `order` are `none`); a `jsonpath` column stores the path's canonical text
(format v75, [jsonpath.md](jsonpath.md) §1). `json` is never `jsonb`, `text` or `bytea`. Their operators, functions, casts, the
jsonpath compiler and evaluator, the GIN `jsonb_ops` terms and catalog rows are their own and do
not change; their values keep their inline forms. No host type claims the class `jsonb`. With them
every built-in scalar type is a preloaded type.

## 3. Integer overflow: trap, never wrap

When an operation would produce a value outside a type's range, the engine **traps** —
raises `22003` (`numeric_value_out_of_range`,
[../errors/registry.toml](../errors/registry.toml)) — rather than wrapping.

CLAUDE.md §8 left this as "defined wrap vs. trap." We choose **trap** because silent
wraparound is exactly the runtime reinterpretation a strict static type system exists to
prevent (CLAUDE.md §4): `i16` holding `32767` plus `1` must not become `−32768`. Trap is
also PostgreSQL's behavior, which §1 lets us borrow where principled. Wrap is the rejected
alternative; if a wrapping operation is ever wanted it will be a *distinct, explicitly
named* operator, not the default `+`.

This applies uniformly to arithmetic, to literals that don't fit their target column, and
to narrowing casts (§5). For arithmetic the trap boundary is the operator's **result type**,
not i64: `i16 + i16` yields `i16`, so `30000 + 30000` traps `22003` at the i16
range even though the sum fits i64 (the type-faithful boundary — see
[functions.md](functions.md) §7 and the promotion tower in §4). Each core computes in 64-bit
and traps both if the 64-bit operation itself overflows and if the in-range 64-bit result
falls outside the declared result type. `division`/`modulo` by zero is a distinct defined
trap, `22012` (`division_by_zero`), not a wrapped or platform-dependent value.

One subtlety at the negative boundary: dividing the most-negative value by `-1`
(`int64_min / -1`) **traps `22003`** — the true quotient is `-int64_min`, which has no
positive counterpart in the type (the same overflow as negating `int64_min`). But the
**modulo** counterpart `x % -1` is **`0` for every `x`** (the remainder is mathematically
zero), so it **never traps** — even at `int64_min % -1`, where a naive 64-bit `IDIV` would
fault. Each core special-cases divisor `-1` in modulo to yield `0`, matching PostgreSQL and
keeping the three integer widths consistent (the `i16`/`i32` cases already compute `0`
cleanly when widened to 64-bit).

## 4. Comparison, promotion, three-valued NULL

See [../types/compare.toml](../types/compare.toml).

**Promotion tower.** The three integer types form one ordered family by `rank`:
`i16 (1) < i32 (2) < i64 (3)`. Every integer type pair has its own operator, as PostgreSQL has
`int24eq`, `int28pl`, …: a mixed pair compares by value, and arithmetic over it yields the
higher-ranked type (`strategy = "max-rank"`, PostgreSQL's `oprresult`) — `i16 + i32` is `i32`,
`i16 + i16` stays `i16` and overflows there ([builtin-registration.md](builtin-registration.md) §8
item 14). Widening is always lossless, so it never loses information or traps.

**Comparability.** Only listed `(family, family)` pairs may be compared; for everything else no
comparison operator exists, PostgreSQL's `42883` "operator does not exist"
([error-fields.md](error-fields.md) §10.2). There are three rules: `integer × integer` (`via = "promote"` —
one operator per type pair, compared by value), `text × text` (`via = "none"` — both are already text,
compare by the `C` collation; §11), and `boolean × boolean` (`via = "none"` — compare by value,
false `<` true; §9). The comparison operators (`= < > <= >=` and `IS [NOT] DISTINCT FROM`) are
**overloaded** across these families (one catalog row per signature —
[../functions/catalog.toml](../functions/catalog.toml)). A **mixed** pair has no operator
(`42883`): `text = int` is not comparable (no such `comparable` pair), exactly as `bool = int` is.
So `(a = b) = (c = d)` (two booleans) now compares fine, but `(a = b) = 1` (boolean vs integer)
is a `42883`. Every operator type mismatch is this `42883`, arithmetic and pattern matching as
well as comparison; a value of the wrong type for its column, a cast with no conversion and a set
of expressions with no common type stay `42804`. This table is where the cross-family rules (integer ↔ decimal, integer/decimal ↔
float through PostgreSQL's implicit cast, text ↔ other) are added deliberately, rather than falling out of implicit coercions.

**Three-valued NULL logic** (CLAUDE.md §4). Any comparison with a NULL operand is
`UNKNOWN`, never TRUE/FALSE. Notably `NULL = NULL` is `UNKNOWN`: equality is **not**
reflexive across NULL. With the `boolean` type, `UNKNOWN` has a concrete carrier — a **NULL
boolean** — so `{true, false, NULL}` *is* the three-valued domain; there is no separate
non-storable "truth" value (functions.md §2). Testing for NULL is done with `IS [NOT]
NULL`; `IS [NOT] DISTINCT FROM` (NULL-safe equality) is **authored** (functions.md §3) —
it treats NULL as a comparable value, so `NULL IS NOT DISTINCT FROM NULL` is TRUE and the
result is always a definite boolean, never UNKNOWN. This is the PG model, borrowed because
it is principled. The Kleene truth tables
for the `AND`/`OR`/`NOT` connectives over this domain are in §10.

**Value ordering & NULL position.** Non-NULL integers use plain signed numeric ascending
order, which is exactly what the key encoding (§7) reproduces in raw bytes. NULL's position
in the physical total order is **ratified** to the PostgreSQL model (it was deferred to the
key-encoding step, first ratified NULL-smallest, then re-ratified here): **NULLs sort last**
(after every present value) in ascending order, via a 1-byte presence tag on a nullable key
slot (`0x00` present `<` `0x01` NULL); descending inverts this (NULLs first). See
[encoding.md §4](encoding.md) and `null_ordering` in
[../types/compare.toml](../types/compare.toml). The SQL-level `ORDER BY ... NULLS
FIRST|LAST` override **layers on top of** this physical order (grammar.md §10): with no
explicit clause a key's default NULL placement *follows the physical order* — `ASC` → NULLs
last, `DESC` → NULLs first — so a plain `ORDER BY col` mirrors index-iteration order. Because
NULL is the largest value, this is the **PostgreSQL** model (PG defaults `ASC` to NULLs last)
and a deliberate **divergence from SQLite** (where NULL is the smallest, so SQLite defaults
`ASC` to NULLs first); an explicit `NULLS FIRST|LAST` overrides the default regardless of
direction.

**Set-operation column unification.** A set operation (`UNION`/`INTERSECT`/`EXCEPT` —
grammar.md §25) must reconcile each output column's type across its operands into one result
type. This is the **result-type** analogue of the comparability matrix above (and of `CASE`'s
arm unification), folded over all operands of a column position: two integer types give the
**max-rank** integer (`promote`); integer with `decimal` gives `decimal` (`promote-to-decimal`,
the integer's values converted scale-0 before row matching); integer or `decimal` with a float
gives the float (`promote-to-float`, PostgreSQL's implicit cast: beside `f64` it is `f64`, beside `f32`
alone `f32`; float.md §6); a `NULL` type takes the other
operand's type; a column that is `NULL`-typed in **every** operand resolves to **`text`** (the
PostgreSQL unknown-literal rule); a same-family non-integer pair (`text`/`boolean`/`bytea`/
`uuid`/`timestamp`/`timestamptz`) gives that type; anything else is `42804`. The *set* of
unifiable pairs is exactly the `comparable` matrix in [../types/compare.toml](../types/compare.toml)
(plus the all-NULL→`text` rule), so unification never admits a pairing the engine could not also
compare. The full contract — value conversion, per-value display scale, NULL-safe row identity —
is in grammar.md §25 and [cost.md](cost.md) §3. When a host type is among the inputs (of a set operation, `CASE`,
`COALESCE`, `GREATEST`/`LEAST`, `VALUES` or `ARRAY[…]`), PostgreSQL's `select_common_type` over
categories and implicit casts decides instead ([host-types.md §5.3](host-types.md)); this rule is
its built-in step. **Two array types** unify by their element types under this rule, the result
being the unified element type's array, each input converted element-wise (`i32[]` beside `i64[]` is
`i64[]`); two array types whose element types do not unify are `42846` *FORM could not convert type
X[] to Y[]* at the input that cannot be converted, as in PostgreSQL, where both are of category `A`
(`COALESCE(ARRAY[1], ARRAY['x'::text])`); an array beside a non-array stays `42804`. The element-wise
conversion charges nothing, as the scalar conversions to a common type charge none
([cost.md](cost.md) §3).

## 5. Coercion / casts

See [../types/casts.toml](../types/casts.toml). The matrix is **strict**: any `(from, to)`
not listed is forbidden. **An explicit cast of a forbidden pair is `42846`** *cannot cast type S to
T*, as PostgreSQL's (the pair has no cast there either), wherever it is refused — a built-in pair,
an array or range pair, an enum, a composite, a json type or a host type
([builtin-registration.md §7](builtin-registration.md) step 6c item 6, 6a; built in Go, Rust and
TypeScript following). A pair PostgreSQL casts and jed has not built yet (`jsonb` → `boolean` or a
number, PostgreSQL 18's `bytea` ⇄ `i16`/`i32`/`i64`, a runtime text to a range) is `0A000` *… is not
supported yet* instead. An assignment or a common-type site that cannot convert keeps `42804`, as
PostgreSQL's do. Identity casts are implicit and always succeed (implied, not
listed). The rows are every scalar cast jed performs, and they are the preloaded entries of each
environment's cast registry ([layout-classes.md §13.9](layout-classes.md)): a host may add an
`explicit` or `assignment` cast for a pair the file does not list, never an `implicit` one and never
one for a listed pair ([host-types.md §5.2](host-types.md)), so the listed pairs mean the same in
every environment.

- **Widening** (`i16→i32`, `i16→i64`, `i32→i64`) is lossless, so it is
  **implicit** — inserted automatically wherever a wider integer is wanted.
- **Into float** (`i16`/`i32`/`i64`/`decimal` → `f32`/`f64`) is **implicit**, as in PostgreSQL
  (builtin-registration.md §8 item 19): the nearest binary32/binary64, `22003` where a decimal
  overflows or underflows the width. It is lossy for an `i64` beyond 2^53 or a long decimal, and
  PostgreSQL makes it implicit anyway; jed follows. A mixed integer/decimal × float comparison or
  arithmetic, a common type, a function argument and an assignment all take it
  ([float.md](float.md) §6). The reverse (float → integer/decimal) stays explicit.
- **Narrowing** (`i64→i32`, `i64→i16`, `i32→i16`) is lossy in general, so it is never
  implicit: it happens through an explicit `CAST(...)` or on **assignment** — storing a value
  into a narrower integer column (`UPDATE t SET i32_col = i64_col`, `INSERT ... SELECT`, an
  `INSERT ... VALUES` expression, `ON CONFLICT DO UPDATE`, an expression `DEFAULT`). Either way it
  **traps** (`22003`) when the value does not fit, so a stored value is always the exact value.
  This is PostgreSQL's assignment mode for `int8→int4`, `int8→int2`, and `int4→int2`. A comparison
  or arithmetic never narrows: the narrower operand widens (§4).
- **Text casts** split by operand. A **string LITERAL** coerces to a named type — the
  `type 'string'` typed literal and `CAST(<string literal> AS T)` ([grammar.md](grammar.md) §36) —
  for every scalar `T`, folded at resolve (`INTEGER '42'`, `NUMERIC '1.5'`, `BOOLEAN 'true'`,
  `CAST('42' AS int)`). The coercion is the type's own parse (the §3 datetime parse, the §13/§14
  bytea/uuid input, PostgreSQL's decimal/integer/boolean input functions — grammar.md §36), trapping
  `22P02` (malformed) / `22003` (out of range) / `42704` (unknown type name). A **runtime** text→`T`
  cast on a *non-literal* text expression (`CAST(text_col AS int)`, `s :: numeric(10,2)`) now runs
  the **same per-type coercion per-row in the evaluator** for the **numeric + boolean** scalars —
  `i16`/`i32`/`i64`, `decimal`/`numeric` (typmod re-scale applied), `f32`/`f64`, and `boolean` —
  reusing the identical parse functions as the literal form (PostgreSQL's input functions, with the
  0x/0o/0b and `_` forms, grammar.md §36; `NaN` traps `22P02` for an integer or decimal target), metered by the
  cast node's `operator_eval`, trapping
  `22P02` / `22003` **per row**. The runtime `text → uuid` cast also landed (the uuid cast slice,
  §14: `uuid_in` at eval), and so did `text → date` (the literal's `parse_date` per row,
  `22007`/`22008` — STABLE and un-indexable, [date.md](date.md) §6), and `text → time` (the
  literal's `parse_time`, the same codes and volatility — [time.md](time.md) §7). The remaining
  **string-native** scalars have landed too, each running its literal's parser per row: `timestamp`
  (an offset validated then ignored), `interval` (the [interval.md](interval.md) §3 subset), and
  `bytea` (the §13 `\x` hex input, `22P02`), with `22007` malformed / `22008` out of range for the
  datetime pair. **`timestamptz` reads an offset-less string in the session zone**, as PostgreSQL's
  `timestamptz_in` does (one `timezone` unit; DST gap/overlap as the `timestamp → timestamptz`
  cast, [timezones.md](timezones.md) §9.3); an explicit offset or `±infinity` fixes the instant. The
  `timestamptz` *string literal* reads it in the session zone too (folded at resolve), so
  `'…'::timestamptz` and `s::timestamptz` agree in every session.
  The three datetime casts are STABLE, like PostgreSQL's `timestamp_in` / `timestamptz_in` /
  `interval_in` (`42P17` in an index expression); `text → bytea` is immutable (`byteain`) and
  indexable. The jed-stricter grammars (`'now'`/`'epoch'` for timestamps, ISO-8601 and SQL-standard
  interval input) are identical to the literal path. `CAST(interval AS
  interval)` is the identity, and every other source to these four targets has no cast (`42846`). The `text → text` identity is implicit, like any identity cast.
- **Casting *to* text** (`CAST(x AS text)`, `x::text`, `x::varchar(n)`) is admitted from **every
  built-in scalar**, each rendered in its **own output form** — exactly the text a result cell of
  that type shows: integers and decimals in base 10 (decimal keeps its display scale), `true` /
  `false` (PostgreSQL's `bool → text` cast, not `boolout`'s `t`/`f`), floats via each core's
  shortest round-trip formatter, `bytea` as `\x` hex, `uuid` canonical lowercase, `timestamp` /
  `date` / `time` / `interval` in the ISO / `postgres` styles, `json` verbatim, `jsonb` / `jsonpath`
  canonical. The one context-dependent render is **`timestamptz`, which renders in the session
  zone** with PostgreSQL's offset spelling (`+HH`, `+HH:MM`, `+HH:MM:SS` for a local-mean-time
  offset — [timezones.md](timezones.md) §9.5); that cast charges one `timezone` unit per finite
  instant and is **STABLE**, so an index expression containing it is `42P17` (as PG's
  `timestamptz_out` is). Every other render is immutable and indexable. A `varchar(n)` target
  truncates the rendered text (§15); `$1::text` types the parameter as text. All pairs are
  **explicit only** — stricter than PostgreSQL, which assignment-casts any type to text — so
  `INSERT INTO text_col VALUES (1)` stays `42804` and `text_col = 1` has no operator (`42883`). A float renders as
  PostgreSQL's `float8out` / `float4out` text, the same in every core ([float.md](float.md) §9),
  so `f::text` is an indexable key. Rendering `bytea` and `jsonb` can expand the value, so
  those two casts are growth kernels charged for their output ([cost.md](cost.md) §8.1).
  A composite source renders `record_out` (the same explicit-only rule — [composite.md](composite.md)
  §8); a range source stays `0A000`.
- **Strictness is preserved.** The string→number/bool coercion fires only when the type is
  **named** (a literal or CAST). A **bare** string in a numeric context does **not** silently
  become a number: `WHERE int_col = '42'` is `42883` (§4: no `int = text` operator), and a bare string adapts *only* to the
  string-native types (bytea/uuid/date/time/timestamp/timestamptz/interval/json/jsonb/jsonpath, where the
  string is the only literal form) and to the array and range containers — never to
  int/decimal/boolean. Beside an array or range operand — a comparison, `IN`, `BETWEEN`, the
  containment/overlap/positional operators, array `||`, range `+`/`*`/`-` — the literal takes that
  operand's type and reads through `array_in` / `range_in` (`x = '{1,2}'`, `r && '[2,6)'`); as the
  array operand of `ANY`/`ALL` or `width_bucket` it is the array of the other operand's type
  (`id = ANY('{1,5}')`). A malformed literal is the input function's `22P02`. Beside a composite a
  bare string is not adapted (PostgreSQL reads it as an anonymous `record`, which it rejects).
  **At a common-type site** — `CASE` results, `COALESCE`, `GREATEST`/`LEAST`, the elements of
  `ARRAY[…]`, a `VALUES` column, a set-operation column and a recursive CTE's column (its recursive
  term beside the non-recursive term's fixed type, [recursive-cte.md](recursive-cte.md) §2) — a
  bare string literal takes no part in choosing the common type, as in PostgreSQL's
  `select_common_type`: the other inputs choose it, and when it is a string-native type (category
  `U`, `D` or `T`: the list above), an enum, an array or a range, the literal is read through that
  type's input (`22P02` / `22007` / `22008` at the literal when malformed; in a set operation as
  [host-types.md](host-types.md) §5.3 step 1 reads one), so `COALESCE(date_col, '2024-01-01')` is a `date` and `ARRAY['…'::uuid, '…']` a `uuid[]`.
  It is read once, when the statement is resolved, and costs and renders (`EXPLAIN`) as that
  literal written with its type does; a set-operation arm's rows take the resolved value as they
  arrive, which costs nothing for a constant and the clock read for `'today'` and its kin (date.md §6).
  When the common type is numeric or boolean the literal stays `text` and the site's `42804`
  stands (`COALESCE(1, '2')`, `ARRAY[1, '2']`: the strictness above), and beside a `text` or
  `bpchar` input the built-in text unification is unchanged; inputs that are all bare literals
  are `text`, as before. A host type among the inputs takes the same step (host-types.md §5.3).
  This reverses the earlier divergence, which unified these sites without the literal
  ([layout-classes.md](layout-classes.md) §13.4: a built-in type answers as a host type does).
  Only a *literal* adapts: a text-typed expression (a
  text column, `||`, a subquery) stored into a string-native column is `42804`, as in PostgreSQL
  ([grammar.md](grammar.md) §24). So `type 'string'` admits the *explicit* spelling of a
  text→scalar cast without weakening the implicit rules.

Cast modes are `implicit` / `assignment` / `explicit`. `assignment` (applied when a value is
stored into a column, but not in comparisons or operators) is the mode of the three integer
narrowings above, of `f64 → f32` (nearest binary32, `22003` out of range — PostgreSQL's
`float84`, [float.md](float.md) §6, [builtin-registration.md](builtin-registration.md) §8 item
16), and of `jsonb → json` ([json.md](json.md) §6.1). The storage gate is the
family-level assignability check ([grammar.md](grammar.md) §24) plus the per-value store
coercion ([constraints.md](constraints.md) §2). Integer/decimal → float is implicit, so it applies
on storage too. The lossy casts out of a wider family — `decimal → int`, float → int, float →
decimal — stay explicit-only on storage, because they can round rather than store the exact value
or trap ([decimal.md](decimal.md) §6, [float.md](float.md) §6); PostgreSQL makes them assignment
casts, a documented divergence.

**Two spellings, one cast.** An explicit cast is written either `CAST(expr AS type)` or, with
PostgreSQL's postfix operator, `expr :: type` ([grammar.md](grammar.md) §37). The two are
identical — the parsers desugar `::` to the same `CAST` node — so the matrix above, the
string-literal coercion, the integer narrowings, and every resolve code apply unchanged to both.
`::` binds tighter than unary minus (so `-5 :: int` is `-(5 :: int)`), and a bind-parameter operand
takes the cast target as its type (`$1 :: int` types `$1` as int — [api.md](api.md) §5).

## 6. Integer-literal typing

A bare integer literal (`1000`, `-32768`) has **PostgreSQL's type in every context**: `i32` if
its value fits, else `i64` if it fits, else `decimal` — PostgreSQL's `int4` / `int8` / `numeric`
constant rule ([builtin-registration.md](builtin-registration.md) §8 item 17). `SELECT 1` is
`i32`, `ARRAY[1, 2]` is `i32[]`, `VALUES (1)` is an `i32` column, `SELECT 5000000000` is `i64`,
and `SELECT 9223372036854775808` is `decimal`. A context changes the literal's type only where
PostgreSQL's implicit or assignment cast of the constant would:

- **Lexing first.** A literal is an unsigned magnitude of digits (the sign is the unary-minus
  operator). A magnitude up to `2^63` lexes as an integer; a larger one is a numeric constant
  (a `decimal` literal at scale 0, [grammar.md](grammar.md) §4), as PostgreSQL's lexer makes it.
  The unary-minus fold makes `-2^63` `i64`'s minimum; a bare `2^63` is the `decimal`
  `9223372036854775808`. The fold applies through any depth of minus and parentheses, as
  PostgreSQL's `doNegate` does: `- -5` is the literal `5`, `-(-2147483648)` is the `i64`
  `2147483648`, and `-(-9223372036854775808)` is the `decimal` `9223372036854775808`.
- **A wider integer context** (an `i64` column compared or assigned, an `i64` parameter slot)
  widens the literal to it — PostgreSQL's implicit `int4 → int8` cast of the constant, folded.
  A **float context** makes an integer or decimal literal a float (float.md §4).
- **A narrower integer context never narrows the literal** in an expression: `small = 100000`
  (where `small` is `i16`) is the ordinary `int2 = int4` comparison, false for every row, never an
  error. Only an **assignment** narrows it — `INSERT … VALUES`, `UPDATE … SET`, `MERGE`, an array
  subscript (PostgreSQL coerces a subscript to `int4` by assignment), an `i16` function argument
  slot the argument-coercion table admits ([arg-coercion.md](arg-coercion.md) §3) — and a value
  that does not fit is `22003` when the statement is resolved, even if no row is stored, as
  PostgreSQL folds the assignment cast of a constant at plan time.
- **Cast context** (`CAST(lit AS T)`): the literal's own type casts to `T` (range-checked, else
  `22003`). `5000000000::boolean` is the `i64 → boolean` pair, which is no cast (`42846`, as
  PostgreSQL's `int8 → boolean`).
- **Operators** (the comparisons, `IS [NOT] DISTINCT FROM`, `+ - * / %`): the operator is the
  type pair's own (§4): `id = 5000000000` is `int4 = int8`, `small + 1` is `i32` arithmetic,
  `1000 + 1` is `i32 + i32`, and `2147483647 + 1` overflows `i32` (`22003`), all as in
  PostgreSQL. A *computed* result outside the result type traps `22003` at run time (`small +
  small` over `i16`). Beside a float operand a numeric literal (integer or decimal) is `f64`
  (float.md §4), as an integer or decimal value is cast to `f64` there (float.md §6). A `NULL`, string literal or parameter operand is PostgreSQL's unknown,
  and the operator is chosen as PostgreSQL's `oper_select_candidate` chooses it
  ([builtin-registration.md](builtin-registration.md) §8 item 18): an operator taking the other
  operand's type for both wins (`i16col + NULL` is `i16 + i16`, `date - NULL` is `date - date`);
  otherwise the implicit-coercion pass over the symbol's operators decides, and candidates that
  span categories are `42725` (`date + NULL`, `time + NULL`; PostgreSQL reaches `time + interval`
  through its implicit `time → interval` cast, which jed keeps explicit, time.md §9). A parameter
  beside an integer literal takes the literal's type, beside a decimal literal `decimal`
  ([api.md](api.md) §5). An arithmetic operator whose every operand is unknown (`NULL + NULL`,
  `-'1'`, `NULL + $1`, `- $1`) is PostgreSQL's `42725` "operator is not unique"
  ([error-fields.md](error-fields.md) §11.7). A **string
  literal** beside a `timestamp`/`timestamptz` operand is resolved against the candidate
  operators as PostgreSQL resolves the unknown-typed literal: under `-` it assumes the sibling's
  type (`ts - '2023-01-01'` is a timestamp difference), and under `+` it is **`interval`** (`ts +
  '1 day'`, `'1 day' + ts`), the only `+` over a timestamp taking an interval
  ([interval.md §5](interval.md)); a non-interval string is then the interval parser's `22007`.
- **Arrays** follow from the element: `ARRAY[1, 2]` is `i32[]`, and arrays compare only over
  equal element types ([array.md](array.md) §5), so `i64col_array = ARRAY[1, 2]` is `42883` as
  in PostgreSQL; an `i32[]` value *assigns* to an `i64[]` column element by element (§5's
  assignment casts, per element).
- **Common types** (`CASE`, `COALESCE`, `UNION`, `VALUES` rows) unify the literal's own type with
  its siblings' as any value's (`COALESCE(1, 5000000000)` is `i64`).

**Why this.** It is PostgreSQL's rule (CLAUDE.md §1), so results, result types and overflow points
match PostgreSQL's everywhere, and a host sees PostgreSQL's types for the same SQL (a column's
reported type is `i32` where it was `i64`; every core still reads an integer value as its one
64-bit integer kind, a TypeScript `bigint`). An assignment or cast surfaces an
impossible literal as a `22003` the moment it is resolved — consistent with the strict cast matrix
(§5: a value-checked coercion, never a silent reinterpret) and trap-on-overflow (§3).

The rule was decided on 2026-12-10 (builtin-registration.md §8 item 17); before it, a literal
with no context defaulted to `i64` and adapted to any integer context, a documented divergence that
is now gone.

**String literals adapt to a `bytea` context (the same principle).** A single-quoted literal
is a `text` value by default (it has the one collation `C`; unlike an integer literal it has no
width to choose among — §11). But once `bytea` exists (§13) a *string* literal has a context it
can adapt to: in a **bytea** context — `INSERT`/`UPDATE` into a bytea
column, or a comparison against a bytea column (`WHERE b = '\xab'`) — the string literal is
read as a **bytea** value via the bytea hex input form (`\x` + an even count of hex digits),
exactly as PostgreSQL applies bytea's input function to a string constant in a bytea context.
An
ill-formed hex literal in a bytea context (no `\x` prefix, odd digit count, a non-hex
character) is a **`22P02`** (`invalid_text_representation`) raised **deterministically at
resolve time, before any row is scanned** — the precise analogue of the `22003` an out-of-range
integer literal raises in an assignment context. A string literal in a *non-bytea* context is
never decoded, so `'\xZZ'` compared with a `text` column is the ordinary 4-character text value
`\xZZ`, never a `22P02`. The decode is a value-checked coercion at resolve time, never a silent
reinterpretation — the same discipline as the integer rule above.

A string literal adapts to a **`uuid`** context the same way (§14): in a uuid context —
`INSERT`/`UPDATE` into a uuid column, or a comparison against one (`WHERE id = '550e8400-…'`)
— the string is read as a **uuid** value via uuid's input function (PostgreSQL-flexible —
optional surrounding `{}`, hyphens optional/at any position, or hyphen-less 32-hex, any case),
trapping `22P02` at resolve time on malformed input. With no uuid context the string stays
`text`. So `bytea` and `uuid` are the two types a single-quoted literal adapts to; the decode is
a value-checked coercion either way.

## 7. Order-preserving key encoding

See [../encoding/](../encoding/); the per-type rule is the `encoding` field in
[../types/scalars.toml](../types/scalars.toml). Full `(value → bytes)` fixtures are
produced at CLAUDE.md §11 step 4; the **rule** is fixed now because it is a property of the
type.

Stored keys iterate in raw byte order (`memcmp`), so an encoding is correct only if it
sorts byte-for-byte identically to the values' logical order (CLAUDE.md §8). The rule for
integers (`method = "int-be-signflip"`):

1. **Fixed-width big-endian.** Lexicographic byte comparison reads the most-significant
   byte first, so the MSB must be stored first — that is big-endian. Little-endian would
   make `memcmp` decide on low-order bytes first and invert the order (e.g. `1` vs `256`).
   Big-endian is *forced* by "keys sort by raw bytes," not a preference.
2. **Sign-bit inversion.** Two's-complement negatives have the high bit set, so as raw
   unsigned bytes they would sort *above* positives. Inverting the sign bit (XOR `0x80` on
   the leading byte ≡ adding 2^(bits−1)) maps the signed range monotonically onto the
   unsigned range, so negatives sort below positives.

This composes: descending order is bitwise inversion of a component, and composite keys
are concatenation of fixed-width components. CockroachDB's `encoding` package is the
reference design (CLAUDE.md §8). The encoding is emitted big-endian regardless of host CPU
endianness, so the byte fixtures are identical across Rust and Go — that cross-language
byte-identity is the whole point.

## 8. Determinism checklist (this step)

- ✅ One canonical name per type in all output.
- ✅ Trap (deterministic error `22003`/`22012`) instead of platform-dependent wraparound or
  undefined divide-by-zero.
- ✅ Promotion is total and order-independent (`max-rank`); arithmetic result types and the
  trap boundary are fixed (§3, functions.md §7).
- ✅ Value order == key byte order (no separate, possibly-divergent comparator).
- ✅ NULL's physical total-order position — ratified NULLs-last (ascending, the PostgreSQL
  model), see §4.
- ✅ Boolean renders as a fixed canonical form (`true`/`false`, NULL as `NULL`) — see §10 and
  [conformance.md](conformance.md); no host-dependent boolean spelling may leak.
- ✅ Kleene `AND`/`OR`/`NOT` truth tables are fixed data (§10), identical across cores.
- ✅ Text orders by the `C` collation — `memcmp` over UTF-8 = code-point order — identical
  across cores; the TS UTF-16-vs-UTF-8 ordering trap is avoided by comparing encoded bytes (§11).

## 9. The boolean type, its storage, and three-valued connectives

`boolean` (aliases `bool`) is the truth type: a comparison *produces* a boolean, so
`SELECT a = b` projects one and `WHERE <expr>` consumes one (keeping a row iff the expression
is TRUE; FALSE and NULL/unknown both exclude). The domain is `{false, true}` plus NULL
(= unknown), ordered `false < true`.

**Storage.** boolean is now a **storable** column type (`storable = true`): `CREATE TABLE
t(flag boolean)`, INSERT/store/retrieve of `false`/`true`/`NULL`, `boolean × boolean`
comparison (`= < > <= >=`, `IS [NOT] DISTINCT FROM` — §4), and `ORDER BY` (false `<` true,
NULLs last — the PostgreSQL model) all work. A stored boolean uses the value codec's 1-byte
`bool-byte` body (`0x00` false, `0x01` true) behind the shared presence tag (on disk the `boolean`
type directory entry; type code `5` through v73 — [../fileformat/format.md](../fileformat/format.md));
the same order-preserving `bool-byte` is the key encoding rule (scalars.toml), false sorting below true.

**boolean PRIMARY KEY / index — supported.** boolean is the **second non-integer key type**
(after uuid): a `boolean PRIMARY KEY`, a boolean member of a composite key, and a secondary
index on a boolean column all work. The stored key is the bare `bool-byte` (`0x00` false `<`
`0x01` true — a PK is NOT NULL, so no presence tag; an index slot tags it per
[encoding.md §2.9](encoding.md)/§2.2). Like uuid, boolean is fixed-width (1 byte), so its key is
self-delimiting with no escape/terminator; the executor key path that already generalized to uuid
extends to boolean unchanged, and the bytes are pinned by the `bool_pk_table.jed` golden and the
`encoding/integers.toml` boolean vectors. (A boolean key admits at most two distinct rows, so it is
rarely a *useful* PK, but it is well-defined and supported — strictness over special-casing.) One
narrowing remains, relaxable and mirroring text:

- **boolean⇄i32 casts** — ✅ landed (the boolean cast slice, [../types/casts.toml](../types/casts.toml)).
  PostgreSQL ties the boolean↔integer cast to `int4` **only** and makes both directions **explicit**,
  so jed admits exactly `boolean → i32` (`CAST(true AS int)` → `1`, `false` → `0`) and `i32 → boolean`
  (`0` → `false`, any **nonzero** including negative → `true`); `NULL` → `NULL` either way. There is no
  `bool⇄i16` / `bool⇄i64` cast (PG has none — `true::smallint`, `1::bigint::boolean` error), so those
  pairs have no cast: `42846` (`cannot cast type boolean to i16` / `cannot cast type i64 to
  boolean`), as PostgreSQL. The cast is **explicit-only** (neither implicit nor assignment): `INSERT INTO
  int_col VALUES (true)` stays `42804` and `int_col = true` has no operator (`42883`). A string-literal `'t'::boolean` /
  `BOOLEAN 'true'` is the separate string-literal coercion (§5), unaffected.

**Rendering.** A boolean renders in the conformance corpus as the literal text `true` or
`false`, and a NULL boolean as `NULL`, under a new render tag `B`
([conformance.md](conformance.md)). This is a CLAUDE.md §8 decision: every core must emit the
identical spelling (not `t`/`f`, not `0`/`1`, not host `True`/`true` casing), or the corpus
diverges.

**Three-valued (Kleene) connectives.** `AND`, `OR`, `NOT` operate over `{true, false,
NULL}`. The tables are canonical and identical across cores (functions.md §3 records only
that `and`/`or` are `kleene` and `not` is `propagates`; the tables themselves are here):

| `AND` | true | false | NULL |   | `OR` | true | false | NULL |   | `NOT` |
|---|---|---|---|---|---|---|---|---|---|---|
| **true**  | true  | false | NULL  |   | **true**  | true | true  | true |   | true → false |
| **false** | false | false | false |   | **false** | true | false | NULL |   | false → true |
| **NULL**  | NULL  | false | NULL  |   | **NULL**  | true | NULL  | NULL |   | NULL → NULL |

The non-propagating cells are the point: a *dominant* operand absorbs NULL — `false AND
NULL = false`, `true OR NULL = true` — so `AND`/`OR` are `kleene`, not plain propagation.
`NOT NULL = NULL` is genuine propagation. These follow from `<=`/`>=` being Kleene-OR of
`<` and `=` (functions.md §5) and keep `WHERE`'s "row kept iff TRUE" consistent.

## 10. Open / deferred

- **NULL sort position** — ✅ ratified NULLs-last (ascending, the PostgreSQL model) — see
  the key-encoding spec (§4, [encoding.md §4](encoding.md)). No longer open.
- **Operator result types** — ✅ authored in [../functions/](../functions/): comparisons and
  connectives yield `boolean`, arithmetic yields the promoted operand type (functions.md §7).
- **Storable boolean** — ✅ landed (§9): boolean is a column type with on-disk type code `5`
  (through v73; v74 names it by a type directory entry), the `bool-byte` value codec, a golden round-trip fixture (`bool_table.jed`), and
  `boolean × boolean` comparison + `ORDER BY`. **boolean in a key / PRIMARY KEY** — ✅ has since
  landed (§9): the `bool-byte` key encoding is exercised (the second non-integer key after uuid),
  with boolean key byte-fixtures (`encoding/integers.toml`) and the `bool_pk_table.jed` golden.
  **boolean⇄i32 casts** — ✅ has since landed (§9): `boolean → i32` and `i32 → boolean`, both
  explicit, the only widths PG ships (a `bool⇄i16`/`bool⇄i64` pair has no cast, `42846` as
  PostgreSQL — §5, casts.toml).
- **`IS [NOT] DISTINCT FROM`** — ✅ authored (NULL-safe equality; functions.md §3), now
  overloaded over the integer, text, and boolean families (§4).
- **`boolean × boolean` comparability** — ✅ landed (§4, §9): comparing two booleans
  (`(a = b) = (c = d)`) is now allowed; a boolean vs a non-boolean has no operator (`42883`).
- **`assignment`-mode casts** — ✅ in use: the integer narrowings (§5) and `jsonb → json`.
- **`text`** — ✅ landed as the first storable non-integer scalar, with one collation `C`
  (§11). Its deferred sub-features (`varchar(n)` length limits, text⇄other casts, string
  functions / `||` / `LIKE`, text in keys, and locale/ICU multi-collation) are enumerated in §11.
- **`decimal`** — ✅ landed (§12, [decimal.md](decimal.md)): exact base-10 numeric, the first
  parameterized type (`numeric(p,s)`), rounding half-away (settling the §8 decimal-rounding
  hotspot), comparison + casts + storage + arithmetic. The original 1000-digit absolute cap
  has been **lifted to PostgreSQL's numeric-format limits** (131072 integer / 16383 fractional
  digits — [decimal.md](decimal.md) §2) now that over-page values land via
  [large-values.md](large-values.md), with the size-scaled `decimal_work` cost unit bounding
  big-value arithmetic ([cost.md](cost.md) §3). Scientific `e`-notation literals have since
  landed ([decimal.md](decimal.md) §6). **Decimal in a key / `PRIMARY KEY`** — ✅ **supported:**
  decimal **is** a valid `PRIMARY KEY`, ordered secondary index, and `UNIQUE` key via the
  order-preserving, scale-independent `decimal-order-preserving` encoding ([encoding.md](encoding.md)
  §2.5; `1.5` and `1.50` index as one). Deferred sub-feature: negative/over-precision scale typmods.
- **`bytea`** — ✅ landed as the fourth storable non-integer scalar — variable-width raw bytes,
  unsigned byte-order comparison, hex and escape input (§13). Its deferred sub-features are
  enumerated in §13.
- **`uuid`** — ✅ landed as the fifth storable non-integer scalar (§14) — a fixed 16-byte value,
  unsigned byte-order comparison, PostgreSQL-flexible input + canonical `8-4-4-4-12` lowercase
  output, and the **first non-integer type usable as a `PRIMARY KEY`** (its `uuid-raw16` key
  encoding is exercised, [encoding.md §2.7](encoding.md)). Deferred sub-features (uuid⇄other casts,
  uuid functions like `gen_random_uuid()`) are enumerated in §14.
- **`timestamp` / `timestamptz`** — ✅ landed ([timestamp.md](timestamp.md)): the instant
  model (i64 microseconds), no time-zone database, infinity sentinels, and usable as a
  `PRIMARY KEY` (key encoding = the i64 rule).
- **`interval`** — ✅ landed ([interval.md](interval.md)): a months/days/micros span with
  PostgreSQL arithmetic; non-key only (`0A000`).
- **`f32` / `f64`** — ✅ landed ([float.md](float.md)): IEEE 754 binary32/binary64,
  the PostgreSQL total order, a trapping arithmetic kernel, and the `R` render tag exempting
  computed/rendered values from cross-core byte-identity (settling the CLAUDE.md §8 float
  hotspots); non-key only (`0A000`).
- **Everything else non-integer** — the rest of the scalar set, per CLAUDE.md §4
  (`json`/`jsonb`).
- **Composite `array` type** — a *container* over the scalar set, a separate later type
  axis rather than another scalar (CLAUDE.md §4): its own value codec, order-preserving key
  encoding, element-type and `NULL`-element rules, and equality/ordering. Deferred; match
  PostgreSQL array semantics by default (§1).

## 11. The text type and its collation

`text` (aliases `varchar`, `character varying`, `string`) is a **variable-width UTF-8 string**
and the first storable non-integer scalar. The empty string `''` is a distinct, non-NULL value
(a zero-length string), separate from `NULL`.

**A text value is valid UTF-8 and never holds the NUL character** (PostgreSQL's rule: `chr(0)` is
`54000` *"null character not permitted"*, string-functions.md §4; a JSON `\u0000` has no text
value, json.md §4.2). The engine enforces this where text enters from outside, as PostgreSQL's
`pg_verifymbstr` does: the whole SQL text is checked before it is lexed (a string literal, a quoted
identifier, even a comment), and every host-supplied text parameter at bind ([api.md §5](api.md)),
including text nested in array elements, composite fields, and range bounds before coercion.
An invalid sequence or a NUL byte is **`22021` `character_not_in_repertoire`** with PostgreSQL's
exact message naming the first bad sequence's bytes, up to its expected length — `invalid byte
sequence for encoding "UTF8": 0xe2 0x82 0x27` — and no position. So a stored text value is valid
UTF-8 by construction, and a file's text that is not is corruption (`XX001`), never input.

**One collation: `C` (byte / code-point order over UTF-8).** A *collation* is the rule for
ordering and equating text, layered on the *encoding* (which maps characters to bytes — the
engine commits to UTF-8 everywhere). CLAUDE.md §8 calls for **one** defined collation to start,
"byte/codepoint order is simplest," with ICU/locale collation an explicit later feature. We
adopt **`C`**: compare the raw UTF-8 bytes lexicographically (`memcmp`). This is the one place
where the PostgreSQL-default rule (§1/CLAUDE.md §1) and the determinism rule (CLAUDE.md §8/§10)
point the same way:

- It **is** PostgreSQL's `C`/`POSIX` collation (and SQLite's default `BINARY`), so "match PG"
  is satisfied with no tension.
- It needs **zero data tables** and is a fixed algorithm — identical on every platform, every
  core, every version, forever. Nothing must be embedded in the database file for ordering to
  be stable. (This is *why* `C` is the right starting collation for a no-reference-implementation,
  byte-exact, multi-core engine — CLAUDE.md §2/§8.)
- For UTF-8, byte order **equals Unicode code-point order** (a UTF-8 design property), so the
  comparator and the order-preserving key encoding (encoding.md §2.4) are order-preserving for
  free.

The price is that `C` is not "human": `'B' < 'a'` (`0x42 < 0x61`), digits sort before letters,
and accented/non-ASCII characters sort by code point, after all ASCII — exactly PostgreSQL `C`'s
behavior, and documented as such.

**Cross-core determinism trap (load-bearing).** Comparing text is *not* as trivially identical
across cores as comparing integers. Rust (`str` `Ord`) and Go (`string` `<`) compare by **bytes**
— correct. But JavaScript/TypeScript `<` and `localeCompare` compare by **UTF-16 code units**,
which **disagrees with UTF-8 / code-point order for any character above U+FFFF** (e.g. `😀`
U+1F600 sorts before U+E000–U+FFFF in UTF-16 but after them by code point). So the TS core MUST
compare encoded UTF-8 bytes (or iterate code points) — never the raw JS string. This is pinned
by a conformance case containing an astral character (CLAUDE.md §8).

**Why not locale/linguistic collation (ICU/CLDR) now.** Locale collations (`en_US`, `de_DE`,
case/accent folding, language tailoring) are linguistically correct but (a) require large data
tables and (b) **vary by library version** — an ICU or glibc upgrade can reorder the same
strings, the well-known cause of silent index corruption in PostgreSQL after an OS upgrade. For
this engine that is doubly disqualifying: relying on each host's ICU/glibc would make the
several cores (Rust, Go, TS, …) disagree byte-for-byte, violating cross-core identity (CLAUDE.md
§8). A linguistic collation here would therefore have to **vendor and version-pin** the UCA/CLDR
tables as shared spec data (CLAUDE.md §5) — a large, deliberate later feature, exactly as §8
files it.

**Text in a key / `PRIMARY KEY`** — ✅ **supported.** text **is** a valid `PRIMARY KEY`, ordered
secondary index, and `UNIQUE` key — the first *variable-width* non-integer key. Its
order-preserving `text-terminated-escape` key encoding (encoding.md §2.4) is exercised, with
byte fixtures ([../encoding/text.toml](../encoding/text.toml)) and the `text_pk_table.jed`
golden. A text value too large to fit a node (its key cannot spill to overflow) is rejected
`0A000` at insert — the same node-fit limit PostgreSQL's btree keys take.

**Deferred text sub-features** (relaxable narrowings, each its own follow-up):

- **`varchar(n)` length limits** — ✅ **landed** (§15): a single-word `varchar(n)` / `string(n)`
  carries a max-length **type modifier** (the second parameterized type after `decimal`), counted
  in **code points**; an over-length assignment traps `22001` (`string_data_right_truncation`),
  while an explicit `::varchar(n)` cast silently truncates (the PostgreSQL split). The two-word
  `character varying(n)` spelling is accepted everywhere a type name is (grammar.md §14).
- **Text ⇄ other casts** (§5), **string functions** (`length`, `lower`/`upper`, `substring`),
  **concatenation `||`** ([string-functions.md](string-functions.md) §5), and **`LIKE`** —
  separate slices, all since landed; this slice is comparison + storage only (`= < > <= >=`,
  `IS [NOT] DISTINCT FROM`).
- **Multi-collation / ICU** — a second collation, a per-column collation field in the catalog
  (the on-disk format reserves room for it — format.md), a per-database default collation, and
  `COLLATE` clauses. **Design ratified** in [collation.md](collation.md): a jed-owned UCA
  executor + compiler with **no tables vendored in the binary** — collations are explicitly
  loaded from the host or a definition and **baked into the database file** by default (so a
  collated index can never drift/corrupt across machines or jed versions), with a name+hash
  **reference mode** opt-out; deterministic collations first.

**Practical size note.** A text value is unbounded by type, but a single stored value (or row)
larger than one page trips the existing whole-image `feature_not_supported` (`0A000`) narrowing
(format.md "Oversized item") — with integers that was unreachable; with text it becomes a real,
documented limit until overflow pages land ([large-values.md](large-values.md)).

## 12. The decimal type

`decimal` (aliases `numeric`, `dec`) is the exact base-10 numeric and the headline of the type
system (CLAUDE.md §4) — the full reasoning and the precise arithmetic are in
[decimal.md](decimal.md); this section records the type-system-level facts and the §8 decisions
it settles.

- **Exact, base-10, finite.** A value is `(sign, base-10⁹ coefficient, scale)` =
  `(−1)^sign · coefficient · 10^(−scale)`; no binary float touches it (CLAUDE.md §8). It is
  **always finite** — no NaN/±Infinity (a documented PG divergence: no float source exists and
  `x/0` traps `22012`).
- **The first parameterized type.** `numeric` (unconstrained), `numeric(p)`, and
  `numeric(p,s)` — `1 ≤ p ≤ 1000`, `−1000 ≤ s ≤ 1000` (a negative scale rounds left of the point; a
  scale may exceed the precision — PostgreSQL 15+, decimal.md §2); a bad typmod traps `22023`. This adds an
  optional type modifier to the grammar's `type_name` ([grammar.md](grammar.md) §6, §14).
- **Rounding (settles CLAUDE.md §8).** Coercing to a scale rounds **half away from zero** (PG
  `numeric`): `0.125 → 0.13`, `2.5 → 3`. One rounding mode engine-wide (decimal.md §3).
- **Comparison/promotion.** `decimal × decimal` compares by exact value (scale-aligned, so
  `1.5 = 1.50`); `integer × decimal` is the first **cross-family** comparable pair, resolved by
  promoting the integer to decimal ([../types/compare.toml](../types/compare.toml)). Decimal
  forms no integer-style promotion tower (one type; a value carries its scale).
- **Casts (stricter than PG).** `int → decimal` is implicit (lossless); `decimal → int` is
  **explicit CAST only** (rounds half-away, traps `22003`) — jed forbids the silent decimal→int
  narrowing PG allows, consistent with the strict matrix (§5, [../types/casts.toml](../types/casts.toml)).
- **Storage.** On-disk value codec, type code 6 through v73, the `decimal` type directory entry from
  v74 ([../fileformat/format.md](../fileformat/format.md));
  rendered under the new **`D`** conformance tag. A decimal **key** (`PRIMARY KEY`/index) is
  rejected `0A000` this slice — the order-preserving rule is authored in
  [encoding.md](encoding.md) §2.5 but unexercised, the text-PK precedent.

## 13. The bytea type

`bytea` (no aliases) is a **variable-width binary string** — a sequence of raw bytes — and the
fourth storable non-integer scalar. It is *not* text: it carries no collation and no character
encoding, and a value may contain any byte, including embedded `0x00`. The empty byte string is
a distinct, non-NULL value (a zero-length string), separate from `NULL`. This is PostgreSQL's
`bytea`, borrowed because §1 makes PG the default and binary data is a common storable need that
the strict type system should model explicitly rather than smuggle through `text`.

**`bytea` is a preloaded type** ([host-types.md §2.2](host-types.md),
[layout-classes.md §13.7](layout-classes.md)): the engine holds it as a type of layout class
`varbytes` with `byteain`/`byteaout` (the input and rendering below) as its input and output,
through the same path as a host type of that class. Everything below is what that class and those
functions give; what is `bytea`'s own is its name, its type directory entry (code `7` through v73), its binary-string
functions and its casts.

**Comparison and ordering: unsigned byte order (`memcmp`).** Two bytea values compare by their
raw bytes, lexicographically, as **unsigned** bytes — exactly PostgreSQL's `bytea` comparison.
A shorter byte string that is a prefix of a longer one sorts first (`\x61 < \x6161 < \x62`).
`bytea` is its own comparison family: `bytea` vs `text` and `bytea` vs an integer are **not**
comparable — no operator exists, `42883` (compare.toml lists only `bytea × bytea`), exactly as
`text` is not comparable with an integer. The ordering operators (`= < > <= >=`) and the
NULL-safe `IS [NOT] DISTINCT FROM` are another of the catalog's comparison operator overloads,
alongside integer, text, boolean, and decimal (catalog.toml).

**Cross-core determinism — simpler than text.** The text type's load-bearing trap is that
JavaScript compares strings by UTF-16 code units, which disagrees with UTF-8 byte order above
U+FFFF (§11), so the TS core must compare encoded bytes. `bytea` has no such trap: it **is** raw
bytes in every core (Rust `Vec<u8>`, Go `[]byte`, TS `Uint8Array`), and a byte-wise unsigned
`memcmp` is natively identical across all three. There are no code points and no encoding to get
wrong.

**Literals: a string in a bytea context, hex or escape input.** There is no distinct bytea literal
token; a bytea value is written as a single-quoted string literal that **adapts to a bytea
context** (§6) — `INSERT INTO t VALUES (1, '\xdeadbeef')`, `UPDATE t SET b = '\xff'`, and
`WHERE b = '\xab'`. The string is decoded exactly as PostgreSQL's `byteain` decodes it, in one of
two formats chosen by its first two characters:

- **Hex** — a string beginning with `\x` (lowercase `x`): pairs of hexadecimal digits
  (case-insensitive) follow, each pair one byte; `'\x'` alone is the empty byte string. This is
  the same form as the render output (below), so it round-trips exactly. Exactly as PostgreSQL's
  `hex_decode_safe`, a space, tab, newline, or carriage return is skipped **between** pairs (and
  before the first or after the last: `'\x de ad '` is `\xdead`), but not inside one — there it
  is an invalid digit, like a form feed, a vertical tab, or any other non-hex character. The scan is
  left to right and the first failure wins: an invalid digit traps with PostgreSQL's message
  *invalid hexadecimal digit: "<c>"* (the whole character), and a final lone digit with
  *invalid hexadecimal data: odd number of digits*. jed's code for both is **`22P02`**
  (`invalid_text_representation`) — PostgreSQL reports `22023`, a ledgered code divergence. The
  decoder is the one `decode(s, 'hex')` uses (string-functions.md §4), which reports `22023` as
  PostgreSQL does.
- **Escape** — any other string, PostgreSQL's traditional escape format: `\\` is one backslash
  byte, `\nnn` (exactly three octal digits, the first `0`–`3`, so `\000`–`\377`) is the one byte
  of that value, and every other character stands for its own UTF-8 bytes (`'abc'` is
  `\x616263`, `'é'` is `\xc3a9`, `''` is the empty byte string). Any other backslash — followed
  by fewer than three octal digits, a digit above `3` first, a non-octal character, or nothing —
  traps **`22P02`** with PostgreSQL's message `invalid input syntax for type bytea`. The decoder
  is the one `decode(s, 'escape')` uses (string-functions.md §4), which PostgreSQL defines
  identically. (With standard conforming strings, the SQL literal `'\101'` is the four characters
  `\`, `1`, `0`, `1` — one escape, the byte `0x41`.)

The trap is deterministic and fires at resolve time, before any row is scanned (§6). The same
decoding applies everywhere bytea text input is read: a typed literal (`bytea '…'`), a literal
cast (`'…'::bytea`), the per-row `text → bytea` cast (§5), and each element of an array's text
form (`'{abc,"\\101"}'::bytea[]`). An integer or boolean literal in a bytea context, and a
string literal into a non-bytea column, are `42804` type errors, as for text.

**Rendering: lowercase hex.** A bytea value renders in the conformance corpus as `\x` followed
by the **lowercase** hex of its bytes (the empty value renders as exactly `\x`) — PostgreSQL's
default `bytea_output = hex`. This reuses the `T` render tag (the tag is a *rendering* tag, not a
type assertion — conformance.md §1; a bytea renders as a printable ASCII hex string). Every core
must emit the identical lowercase spelling, or the corpus diverges (a CLAUDE.md §8 decision, like
the boolean `true`/`false` spelling).

**On-disk.** The `bytea` type directory entry (format.md; type code `7` through v73). The stored
value uses the same compact value codec as text — a presence tag, then a `u16` big-endian byte-length followed by that many **raw**
bytes (no UTF-8 validation, the one difference from text's branch) — because a stored value never
needs to sort. The empty value is the tag plus a zero length. A value longer than `0xFFFF` bytes,
like an oversized text value, trips the whole-image oversized-item `0A000` narrowing.

**bytea in a key / `PRIMARY KEY`** — ✅ **supported**, exactly like text (§11): a valid
`PRIMARY KEY` / ordered index / `UNIQUE` key via the order-preserving `bytea-terminated-escape`
encoding (encoding.md §2.6), with byte fixtures ([../encoding/bytea.toml](../encoding/bytea.toml))
and the `bytea_pk_table.jed` golden; the embedded-`0x00` escape is routinely exercised. An
over-`RECORD_MAX` bytea key is rejected `0A000` (the same node-fit limit as text).

**bytea functions.** PostgreSQL's whole binary-string surface has landed:
`length` / `octet_length` / `bit_length`, `||`, `substr` / `substring`, `get_byte` / `set_byte`,
`get_bit` / `set_bit`, `overlay`, `position`, `btrim` / `ltrim` / `rtrim`, and the digests `md5`
/ `sha224` / `sha256` / `sha384` / `sha512` ([string-functions.md](string-functions.md) §4). A bare
string literal argument is read as bytea input where no text overload applies
([functions.md](functions.md) §9.1). (The `text ⇄ bytea` casts and `uuid ⇄ bytea` have landed — §5,
§14; every other bytea cast has no cast, `42846`, except PostgreSQL 18's `bytea` ⇄ integer casts,
which are not built yet, `0A000`.)

**Practical size note.** As for text (§11), a single stored bytea value (or row) larger than one
page trips the whole-image `0A000` oversized-item narrowing until overflow pages land.

## 14. The uuid type

`uuid` (no aliases) is a **fixed 16-byte value** (RFC 4122) and the fifth storable non-integer
scalar. It is *not* text and *not* bytea: it is its own type and family, with a fixed width and a
canonical textual spelling. Like bytea it carries no collation; unlike bytea it is fixed-width
(always exactly 16 bytes). This is PostgreSQL's `uuid`, borrowed because §1 makes PG the default
and a UUID is an extremely common key/identifier the strict type system should model explicitly
(a fixed 16-byte value) rather than smuggle through `text` or `bytea`.

**`uuid` is a preloaded type** ([host-types.md §2.2](host-types.md),
[layout-classes.md §13.2](layout-classes.md)): the engine holds it as a type of layout class
`bytes(16)` with `uuid_in`/`uuid_out` as its input and output, through the same path as a host type
of that class. Everything below is what that class and those functions give; what is `uuid`'s own
is its name, its type directory entry (code `8` through v73), its catalog functions and its `bytea` casts.

**Comparison and ordering: unsigned byte order (`memcmp`) over the 16 bytes** — exactly
PostgreSQL's `uuid` comparison. Because every value is the same width there is no prefix/length
case. `uuid` is its own comparison family: `uuid` vs `text`, `bytea`, or an integer are **not**
comparable — no operator exists, `42883` (compare.toml lists only `uuid × uuid`); a uuid is not
a bytea even when the 16 bytes coincide. The ordering operators (`= < > <= >=`) and the NULL-safe
`IS [NOT] DISTINCT FROM` are another of the catalog's comparison operator overloads, alongside
integer, text, boolean, decimal, and bytea (catalog.toml).

**Cross-core determinism — like bytea, no UTF-16 trap.** A uuid **is** 16 raw bytes in every core
(Rust `[u8; 16]`, Go a 16-byte string, TS `Uint8Array`), and unsigned `memcmp` is natively
identical across all three. The one determinism surface is the **input parser** and the **output
spelling**, both pinned below and in the corpus.

**Literals: a string in a uuid context, PostgreSQL-flexible input.** There is no distinct uuid
literal token; a uuid value is written as a single-quoted string literal that **adapts to a uuid
context** (§6) — `INSERT INTO t VALUES ('550e8400-e29b-41d4-a716-446655440000', NULL)`,
`UPDATE t SET ref = '…'`, and `WHERE id = '…'`. Input replicates **PostgreSQL's `uuid_in`**: an
optional surrounding `{ }`, then the 16 bytes as two hex digits each in **any case**, with an
**optional hyphen permitted after each whole pair of bytes** (every 4 hex digits). So the canonical
`8-4-4-4-12` form, a fully hyphen-less 32-hex run, the every-4-digit grouping
(`550e-8400-…-0000`), and any `{}`-wrapped variant all normalize to the same 16 bytes — but a
hyphen at a *non*-group position (e.g. `5-50e…`) is **rejected**, exactly as PG rejects it (this is
PG's algorithm, not a looser strip-all). (This is a deliberate contrast with bytea, whose
alternative input format we deferred: for uuid, matching PG's lenient `uuid_in` is the §1 default
and the spellings are common in practice.) Malformed input (wrong digit count, a non-hex
character, a misplaced hyphen, an unbalanced brace) traps **`22P02`**
(`invalid_text_representation`) deterministically at resolve time, before any row is scanned (§6).
An integer/boolean literal in a uuid context, and a string literal into a non-uuid column, are
`42804` type errors. A string literal in a *non-uuid* context is never decoded.

**Rendering: canonical lowercase `8-4-4-4-12`.** A uuid renders in the conformance corpus as the
canonical RFC 4122 spelling — five lowercase-hex groups of 8-4-4-4-12 digits joined by hyphens
(e.g. `550e8400-e29b-41d4-a716-446655440000`) — PostgreSQL's `uuid_out`. Input is flexible but
**output is always this one form**, so the corpus is deterministic. This reuses the `T` render tag
(a *rendering* tag, not a type assertion — conformance.md §1; a uuid renders as a printable ASCII
string). Every core must emit the identical spelling (a CLAUDE.md §8 decision, like bytea's hex
and boolean's `true`/`false`).

**uuid IS a valid `PRIMARY KEY` — the first non-integer key.** It led the lift that boolean (§9),
text (§11), bytea (§13), and decimal (§12) have since joined (only `interval`/`f32`/`f64` still
reject a PK `0A000` and leave their key encoding authored-but-unexercised). Its order-preserving
key encoding (`uuid-raw16`, encoding.md §2.7) is the bare 16 bytes: fixed-width, unsigned, no
escape/terminator/sign-flip, so unsigned `memcmp` over the stored key bytes *is* the logical order
and the sorted store iterates uuid PKs correctly with no comparator. This made uuid the proof that
the executor key path generalizes beyond integers (the narrowing lift those other types followed).
A uuid PK is NOT NULL (every PK is), so its key carries no nullable presence tag.

**On-disk.** The `uuid` type directory entry (format.md; type code `8` through v73). The stored
value uses a **fixed 16-byte** body behind the presence tag — **no `u16` length prefix** (the width is implied by the type), the first
fixed-width non-integer value. For uuid the stored value body and the key body coincide (both the
raw 16 bytes), so reusing one codec is exact. A uuid is always 16 bytes, far below the page limit,
so the oversized-item narrowing never applies.

**uuid ⇄ other casts** (§5) — the four **explicit** cast pairs `text ⇄ uuid` and `bytea ⇄ uuid`
([../types/casts.toml](../types/casts.toml)), the uuid cast slice (lifting the `0A000`/`42804`
narrowing the deferred note below originally recorded):

- **`text → uuid`** runs the same PG-flexible `uuid_in` parser as a literal in a uuid context
  (above) — braces / hyphens-after-each-pair / 32-hex / any case all normalize, and a malformed
  string traps **`22P02`** at eval. **Explicit** — this matches PostgreSQL exactly: PG's `text →
  uuid` is an explicit I/O cast (no `pg_cast` row, so never implicit/assignment), so `id = '…'::text`
  and an unqualified `INSERT … VALUES (text_expr)` into a uuid column are *not* auto-coerced there
  either. The literal form `'…'::uuid` is still the §6 resolve-time adaptation, not this runtime cast.
- **`uuid → text`** emits the canonical lowercase `8-4-4-4-12` spelling (`uuid_out`, the same as
  rendering). **Explicit**, which is **stricter than PostgreSQL** (PG assignment-casts any type to
  `text` through its I/O coercion): jed admits only the explicit `CAST` / `::` spelling, never the
  silent assignment/implicit form — the same strict-matrix convention as `decimal → int` (§12) and
  jed's `json`/`jsonb → text` casts. So `INSERT INTO text_col VALUES (uuid_expr)` stays `42804`
  and `text_col = uuid_expr` has no operator, `42883` (a documented divergence).
- **`uuid ⇄ bytea`** are the 16 raw bytes in both directions. This is a cast PostgreSQL **lacks**
  (`bytea::uuid` / `uuid::bytea` is `42846` `cannot_coerce` in PG) — a deliberate, documented
  divergence, justified because a uuid *is* exactly 16 bytes, so the conversion is natural and
  lossless. **Explicit**; `bytea → uuid` requires exactly 16 bytes and traps **`22P02`** on any other
  length (the wrong-width body reuses `invalid_text_representation` — there is no PG code to match).
  Because these two pairs **succeed where PG errors**, they cannot live in the PG-clean oracle corpus
  and are covered by **per-core unit tests** (jed's standing convention for a cast that succeeds
  where PostgreSQL errors).

`text → uuid` / `uuid → text` agree with PostgreSQL and are oracle-checked in the conformance corpus.
The runtime `text → bytea` cast (the `\x` hex input per row, §5) and `bytea → text` have since landed;
every other bytea cast has no cast (`42846`; PostgreSQL 18's `bytea` ⇄ integer casts are not built
yet, `0A000`).

**Deferred uuid sub-features** (relaxable narrowings, each its own follow-up):

- **uuid functions** — `gen_random_uuid()` (generation), `uuid_generate_v*`, and any uuid
  accessor functions are deferred; this slice is comparison + storage only (`= < > <= >=`,
  `IS [NOT] DISTINCT FROM`), with values supplied as literals.

## 15. The `varchar(n)` length limit

`varchar(n)` (also PostgreSQL's two-word `character varying(n)` — grammar.md §14 — and the jed
alias `string(n)`) is a `text` column/field/cast-target that carries a
**maximum length** — the **second parameterized type** after `decimal(p,s)` (§12), reusing the same
`type_name "(" integer ")"` grammar (grammar.md §6/§14). The type is still `text` (canonical name
`text`, the `text` type directory entry, the `C` collation, the same value codec, comparison, and key encoding — §11);
the length is a per-column **type modifier**, not a distinct type. A bare `varchar` / `string` / `text`
with no `(n)` is **unbounded**, exactly as before.

**Length is counted in code points, not bytes.** `n` bounds the number of Unicode code points (the
same unit `length`/`char_length` and `substring` use — §11, string-functions.md), so `'café'`
(4 code points, 5 UTF-8 bytes) fits `varchar(4)`. This matches PostgreSQL, where `character
varying(n)` is measured in characters.

**Typmod validation (`22023`).** At resolve, `1 ≤ n ≤ 10485760` (PostgreSQL's `varchar` ceiling);
`varchar(0)` and `varchar(10485761)` each trap `22023` (`invalid_parameter_value`), matching PG. A
length modifier on a type that takes none stays `0A000` (`i32(5)` etc. — §5, unchanged); the third
and fourth parameterized types are `timestamp(p)` / `timestamptz(p)` and the interval qualifier /
precision (§16).

**Two over-length behaviors, split exactly as PostgreSQL does (the §1 default):**

- **Assignment** — storing into a `varchar(n)` column/field (INSERT, UPDATE, `ALTER COLUMN … TYPE`
  without `USING`, a composite field including `record_in`):
  if the value is longer than `n`, it traps **`22001`** (`string_data_right_truncation`) — *unless*
  every code point beyond position `n` is a space (U+0020), in which case the value is **silently
  truncated to `n`** and stored (the SQL-standard trailing-space exception PG implements). So
  `'ab   '` into `varchar(3)` stores `'ab '`; `'abcd'` into `varchar(3)` is `22001`.
- **Explicit cast** — `expr::varchar(n)` / `CAST(expr AS varchar(n))` / the `varchar(n) 'literal'`
  typed literal: the string is **silently truncated** to `n` code points, **never** raising
  `22001`, even when non-space characters are dropped (`'abcd'::varchar(3)` → `'abc'`). This is
  PostgreSQL's explicit-cast rule (truncate, don't error). The truncation applies to both a string
  literal (folded at resolve) and a runtime `text` expression (per row in the evaluator).

**On-disk.** A `text` column's type reference carries `n` as its `i32` typmod, `−1` = unbounded
([../fileformat/format.md](../fileformat/format.md) *Type reference*, `format_version` 74); a
composite type's `text` field, an array element and a domain base carry it the same way. The change
behind `format_version` **22** appended a `u32 max_len` in the typmod slot (`0` = unbounded), which
v74 replaced; the stored *value* codec is unchanged (the value is already truncated/checked
before it reaches the codec).

**Deferred sub-features** (relaxable, each its own follow-on):

- **`char(n)` / `character(n)`** ✅ — the blank-padded type is its own scalar, `bpchar`
  ([bpchar.md](bpchar.md)): its trailing spaces are insignificant to comparison, so it cannot be a
  typmod on `text`. It reuses this section's length typmod (the same validation and slot) with its own
  assignment rule (pad to `n`).
- **`varchar(n)[]`** ✅ — an array of length-limited text applies both rules above to every element
  ([array.md](array.md) §13), as `numeric(p,s)[]`, `timestamp(p)[]` and `interval(p)[]` do theirs.

## 16. The temporal typmods — `timestamp(p)` and interval qualifiers

The **third and fourth parameterized types**: a `timestamp` / `timestamptz` column, field, or cast
target may carry a fractional-second **precision** `p` (`timestamp(3)`), and an `interval` one a
**field qualifier** and/or a precision (`interval DAY TO SECOND(3)`, `interval(2)`). As with §12/§15
the type is unchanged — a modifier, not a type: the value codec, comparison, and key encoding are
the plain type's. The semantics are PostgreSQL's and are specified with the types:
[timestamp.md](timestamp.md) §8 (rounding half away from zero, measured from 2000-01-01) and
[interval.md](interval.md) §6.1 (qualifier-steered input, cutting below the least field, precision
rounding). `0 ≤ p ≤ 6`, a larger `p` reduced to 6 (PostgreSQL warns; jed has no warning channel). The
thirteen qualifiers are shared data ([datetime_units.toml](../types/datetime_units.toml)
`interval_qualifier`, generated into each core). On disk the column/field type reference
carries the modifier in its `i32` typmod ([format.md](../fileformat/format.md) *Type reference*: `p`,
or `fields << 16 | precision`; a typmod slot from `format_version` 43 through 73); the typmod is
tracked through query outputs like the others ([create-table-as.md](create-table-as.md) §2). A typmod
on an array type stays `0A000` (§15's narrowing).
