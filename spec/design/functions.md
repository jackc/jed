# Function / operator catalog — design

> The reasoning behind the function / operator catalog. The **catalog is authoritative**
> ([../functions/catalog.toml](../functions/catalog.toml)); this doc is the *why*. When a
> decision here changes, change it in the catalog and here in the same edit, and update
> [CLAUDE.md](../../CLAUDE.md) if it revises a load-bearing commitment.

The catalog is canonical shared data (CLAUDE.md §5): each entry names an operator, its
operand contract, result type, and NULL behavior. It is the single place the operator
semantics are stated, so the per-language cores — and the future codegen "middle path"
that emits their stubs — descend from one contract instead of N hand-written ones.

Each catalog row is a **registration** of the reserved component, jed's own
([builtin-registration.md](builtin-registration.md) §7 step 6a). The generated code registers the rows into the registry's reserved tier
once per process, and every environment registers that tier. The resolver, the name questions
(a name's kind, aggregate and window detection, `VARIADIC`) and the operator facts read the rows
through a registry, never the generated arrays. Where this doc says a core's descriptor table,
read the reserved tier's rows in a core that has taken step 6a.

## 1. Role & scope

The comparison and null-test operators were **backfilled**: the three cores
([impl/rust](../../impl/rust), [impl/go](../../impl/go), [impl/ts](../../impl/ts))
hand-wrote that logic in lockstep first, and an authored catalog followed. The
arithmetic and logical operators went the other way — **spec-first** (CLAUDE.md §10/§11),
added to the catalog ahead of the parser/executor code in the general-expression slice.
The catalog now lists:

| Kind | Operators | Result |
|---|---|---|
| `logical` | `AND` `OR` `NOT` | `boolean` |
| `comparison` | `=` `<>` (`!=`) `<` `>` `<=` `>=` | `boolean` |
| `comparison` (NULL-safe) | `IS DISTINCT FROM`, `IS NOT DISTINCT FROM` | `boolean` |
| `null_test` | `IS NULL`, `IS NOT NULL` | `boolean` |
| `arithmetic` | `+` `-` `*` `/` `%`, unary `-` | `promoted` |
| `function` (scalar) | `abs` `round` (§9), `make_interval`/`make_timestamp`/`make_timestamptz` (§11), `uuid_extract_version`/`uuid_extract_timestamp`, `uuidv4` (alias `gen_random_uuid`)/`uuidv7`, `now`/`clock_timestamp` (§12), `num_nulls`/`num_nonnulls` (VARIADIC, array-functions.md §12) | per-function |
| `aggregate` | `COUNT` `SUM` `MIN` `MAX` `AVG` | `i64` / `decimal` / widened (§8) |
| `set_returning` | `generate_series`, `unnest` (§10, array-functions.md §9) | a row **set** (§10) |

The **aggregates** are not operators — they collapse a set of rows into one value, have no
infix symbol or precedence, and widen their result type by the operand type — so they live
in a **separate `[[aggregate]]` array** with their own field set, not as `[[operator]]`
rows (§8, [aggregates.md](aggregates.md)). The not-equal operator `<>` (name `ne`) is the
3VL negation of `=`: it propagates NULL exactly as `=` does (`NULL <> NULL` is unknown), one
catalog row per operand family like the other comparisons. `<>` is its canonical symbol; the
PostgreSQL spelling `!=` is a **lexer-level alias** that folds to the same operator, so it gets
no catalog row of its own (see [grammar.md](grammar.md) §4). The catalog must stay descriptive:
it must not list an
operator no core implements, nor omit one a core has — and a new operator is added here
**first**, in the same change that adds its parser/executor code and conformance entries.

The catalog defines what operators *do*; it does **not** restate how scalars compare or
promote. That division is load-bearing and is the subject of §4.

## 2. Result types: `boolean` and `promoted`

The `boolean` scalar type now exists ([types.md](types.md) §1) as the first non-integer
type. Comparisons, null tests, and the logical connectives all produce a real
`boolean` — projectable in the SELECT list (`SELECT a = b`), consumable in `WHERE`, and
ordered `false < true`. Three-valued logic rides on the same type: `unknown` is simply a
**NULL boolean**, so `{true, false, NULL}` *is* Kleene's three states with no separate
non-storable value. The reserved id `truth` that earlier slices used for comparison
results is therefore **retired** — once `boolean` is a scalar id there is exactly one
three-valued domain, and `result = "boolean"` resolves like any other scalar.

The `result` field is one field that holds *either* a scalar id from
[../types/scalars.toml](../types/scalars.toml) *or* a reserved non-scalar id. The one
remaining reserved id is:

- `promoted` — the common operand type of an arithmetic operator: `i16 + i16 → i16`,
  `i16 + i64 → i64` (the higher-`rank` operand wins, per the promotion tower in
  [../types/compare.toml](../types/compare.toml); PostgreSQL's `oprresult` for each pair). It is reserved rather than a
  concrete scalar because the actual result type is computed per call from the operands.

One unified field means every consumer (and the coherence checker) validates the result
the same way — "a known scalar id, or a known reserved id" — whether `boolean` or
`promoted`.

The comparisons and the null tests both carry `result = "boolean"`. Their difference is
not in the result *type* but in NULL handling (§3): a null test always lands on a definite
`true`/`false`, expressed by its `null` field, not by a second result id.

### 2.1 Bitwise operators

`&`, `|`, `#` (exclusive or), prefix `~` (complement), `<<` and `>>` are PostgreSQL's integer bitwise
operators, at the *any other operator* rung ([grammar.md](grammar.md) §4), on two's-complement values.

- `&`, `|`, `#` on a mixed pair compute at the wider width (`promoted`); PostgreSQL has only the
  same-width rows and reaches the same result by an implicit cast. `~` keeps its operand's type.
- `<<` and `>>` keep the **left** operand's type and take an `i32` count; an `i64` count is `42883`, as
  in PostgreSQL. Only the count's low bits matter: `n & 31` for `i16` and `i32`, `n & 63` for `i64`, so
  `1 << 32` is `1`, `1 << -1` is `-2147483648`, and `1::i16 << 16` is `0` (the shift is done at 32 bits,
  then truncated to 16). `>>` copies the sign.
- None raises. Bits shifted out are dropped, never `22003`. NULL propagates; one `operator_eval`.
- Untyped operands follow `+`: two of them (`NULL & NULL`, `'1' << '2'`, `~'1'`) are `42725`, except that
  `$1 & $2` is `i64` as `$1 + $2` is, and a string literal beside an integer is text, so `1 & '3'` and
  `'1' << 2` are `42883` where PostgreSQL reads an integer. A NULL or `$N` count is `i32`, and a NULL or
  `$N` beside an `i32` count is `i32`. An untyped left operand beside an `i16` count is `42725`, beside an
  `i64` one `42883`. A string literal is never read as a non-integer operand's type: `'1' << ARRAY[1]` is
  `42883`. A range operand still reads it as a range. An unmatched `<<` / `>>` names the operand types as written, an untyped
  one `unknown`: `operator does not exist: decimal << unknown`; `&`, `|` and `#` also name them unconverted.
- `EXPLAIN` renders them as operators, `(a & b)` and `(~a)` ([explain.md](explain.md) §5).
- The symbols stay overloadable: a host type's `&`, `|`, `#`, `~`, `<<`, `>>` and the range `<<` / `>>`
  resolve beside these rows. The catalog names (`bitand`, `shl`, …) are not callable functions, and
  `bit_and` / `bit_or` / `bit_xor` are the aggregates ([aggregates.md](aggregates.md)).
- `^` is power, not exclusive or, and jed has no integer row for it (`42883`). Capability `expr.bitwise`.

## 3. NULL: propagation vs detection

The three-valued NULL logic itself lives in [../types/compare.toml](../types/compare.toml)
`[null]`. The catalog records, per operator, *which side of it the operator falls on*, in
the `null` field:

- `propagates` — any NULL operand makes the result `unknown` (a NULL boolean). The
  comparisons are here: `NULL = NULL` is `unknown`, equality is not reflexive across NULL,
  and a row whose predicate is `unknown` is excluded just like `false`. The arithmetic
  operators and unary `NOT` are also `propagates` (`NULL + 1` is `NULL`, `NOT NULL` is
  `NULL`).
- `detects` — the operator inspects NULL-ness and **always** returns a definite boolean,
  never `unknown`. The null tests are here: `IS NULL` / `IS NOT NULL` are the sanctioned
  way to observe a NULL.
- `kleene` — the three-valued connective truth table, used by binary `AND` / `OR`. NULL
  does **not** simply propagate: a *dominant* operand absorbs it — `FALSE AND NULL` is
  `FALSE`, `TRUE OR NULL` is `TRUE` — and only when no operand dominates does the result
  go `unknown` (`TRUE AND NULL` is `unknown`, `FALSE OR NULL` is `unknown`). This is why
  `AND`/`OR` cannot be `propagates`. (`NOT` is the one logical operator that genuinely
  propagates, so it carries `propagates`, not `kleene`.) The truth tables themselves live
  in [types.md](types.md), not as catalog data — the catalog records only which discipline
  each operator falls under.

- `none` — the **non-strict** discipline (the array builders `array_append`/`array_prepend`/
  `array_cat`, [array-functions.md §4](array-functions.md)): the resolver does **not**
  short-circuit a NULL argument — the kernel inspects NULL-ness itself (a NULL array argument is
  the identity/empty, not a propagated NULL). Distinct from `null_safe` (a *comparison* result
  rule); `none` says the resolver does no NULL handling at all.

- `null_safe` — NULL is a **comparable value**, not a poison: the result is **always** a
  definite boolean, never `unknown`. `IS NOT DISTINCT FROM` is NULL-safe `=` — `NULL IS
  NOT DISTINCT FROM NULL` is TRUE, `1 IS NOT DISTINCT FROM NULL` is FALSE, and two present
  integers compare exactly as `=` would. `IS DISTINCT FROM` is its negation. This is the
  one discipline that separates these two operators from the propagating comparisons:
  their operand contract (`integer × integer`, one operator per type pair) and `boolean` result are
  identical to `=`; only the NULL handling differs. The cores implement it by short-
  circuiting the two NULL cases (both-NULL → "same", one-NULL → "distinct") and otherwise
  deferring to three-valued `=`, which is definite when neither side is NULL.

**Decision — a strict call evaluates every argument.** A `propagates` operator or strict function
evaluates all of its arguments, left to right, and only then yields NULL if any of them is NULL. A
NULL argument never skips a later one, so the later argument's errors are raised and its cost is
charged ([cost.md](cost.md) §3): `lpad(n, 1 / z)` with `n` NULL and `z` zero is `22012`, the same
as with the arguments swapped. This matches PostgreSQL whenever the NULL comes from a row. It covers
built-in and host scalar functions ([extensibility.md](extensibility.md) §4.2), `width_bucket`, the
regex functions and array subscripts ([array.md](array.md) §6). The only skipping forms are the ones
[cost.md](cost.md) §3 sanctions (`AND`/`OR`, `CASE`, `COALESCE`), plus a NULL array base, which skips
its subscripts as in PostgreSQL. The non-strict functions (`none`) see every argument anyway.

*PG divergence:* PostgreSQL's planner folds a strict call with a constant NULL argument to NULL
without evaluating the other arguments, so `NULL::i32 + 1 / z` is NULL there and `22012` in jed.
jed has no such fold (`expr/strict_call_evaluates_all_arguments.test`, override ledger).

## 4. Operand resolution by reference, not duplication

A single comparison operator accepts many operand pairs: `i16 = i64`, `i32 < i16`,
and so on. The catalog expresses this with **operand families**, one row per operator and
family pair, not an enumerated row per type pair:

```
arg_families   = ["integer", "integer"]
arg_resolution = "none"
```

The row registers once per **member type pair** — PostgreSQL's per-pair operators (`int2 =
int4` is `int24eq`, `int2 + int4` is `int24pl`) — each running its kernel (kernels.toml) at the
pair's own types, with no promotion first ([builtin-registration.md](builtin-registration.md) §8
item 14). An arithmetic row's `result = "promoted"` is the pair's higher-`rank` type
([../types/compare.toml](../types/compare.toml) `max-rank`), PostgreSQL's `oprresult`: `i16 +
i32` is `i32`, `i16 + i16` is `i16` and overflows there. An operator's integer literal is `i32`
or `i64` as PostgreSQL types it ([types.md](types.md) §6), so `i16col + 1` is `int2 + int4`.

The catalog keeps the family form rather than enumerating ~45 rows for five operators over the
nine integer pairs: the pairs are the product of the families' members, so enumerating them
would restate scalars.toml and grow quadratically as families arrive. `arg_resolution =
"promote"` (widen the arguments to their common type first) survives only on the
`generate_series` set-returning rows.

The coherence checker ([../functions/verify.rb](../functions/verify.rb)) enforces the
division: every `arg_families` entry must be a real `family` in `scalars.toml`, every operator
row's `arg_resolution` is `"none"`, and a `promote` resolution (a set-returning row) must name
an operand pair that `compare.toml` actually lists as comparable with a promotion rule for the
family.

## 5. `<=` and `>=` are primitive, definable as Kleene-OR

The cores implement `<=` and `>=` directly, and the catalog lists them as primitive
`comparison` operators with the same family signature as `<` and `=`. They are *equal to*
`(< OR =)` and `(> OR =)` under three-valued (Kleene) OR — which is why a NULL operand
makes them `unknown` exactly as `<` and `=` do: `or(unknown, unknown)` is `unknown`, never
`false`. That equivalence is genuine reasoning, recorded here, but it is **not a data
field**: the catalog describes what the cores do (evaluate a primitive), and a
`derived_from` edge would be the catalog's only derivation, premature machinery for one
case, and would imply a rewrite the cores do not perform.

## 6. Precedence is authored data

`precedence` is an integer on every operator (higher binds tighter) and is the **single
source of truth** for the expression precedence tower. The hand-written parsers
([grammar.ebnf](../grammar/grammar.ebnf) `expr`) descend in exactly this order — a parser
whose precedence disagrees with the catalog is non-conformant. The tower:

| Level | Operators | precedence |
|---|---|---|
| OR | `or` | 10 |
| AND | `and` | 20 |
| NOT | `not` | 30 |
| comparison + null test | `eq` `lt` `gt` `le` `ge`, `is_null` `is_not_null` | 35 |
| additive | `add` `sub` | 40 |
| multiplicative | `mul` `div` `mod` | 50 |
| exponent | `^` — no built-in operator, host-registrable ([grammar.md §4](grammar.md)) | (between 50 and 60; no catalog row) |
| unary minus | `neg` | 60 |

Comparison and the null tests are **non-associative** at their level (`a = b = c` is a
syntax error, `42601`); every other binary level is left-associative; the prefix operators
(`not`, `neg`) are right-associative. The codegen emits `precedence` into each core's
operator descriptor table so the value is one authored number, not three hand-copied ones.

## 7. Arithmetic result type and overflow boundary

An arithmetic operator's `result = "promoted"` is the higher-`rank` operand type of its type
pair (the same promotion tower comparisons use, §4; `i16 + i32` is `i32`, PostgreSQL's
`int24pl`). The computed value is range-checked against **that**
type, so `i16 + i16` overflows at the `i16` boundary (`30000 + 30000` traps `22003`),
not at `i64`'s — the type-faithful behavior, matching PostgreSQL's `smallint + smallint`.
This is a deterministic, cross-core-identical decision (CLAUDE.md §8): every core computes
in 64-bit, traps `22003` if the 64-bit op itself overflows, *and* traps `22003` if the
in-range 64-bit result falls outside the declared result type. `div`/`mod` additionally
trap `22012` on a zero divisor (a defined, deterministic abort, not a wrapped value).

## 8. Deferred fields and the growth rule

One optional field rounds out the operator schema — recently moved from reserved to **live**, the
model for additive, data-only growth:

- `cost` — a **per-operator** evaluation cost base, now **live**. The cost-accounting seam landed
  first (CLAUDE.md §13): the unit schedule is data in [../cost/schedule.toml](../cost/schedule.toml)
  with a single **uniform `operator_eval`** weight, the *why* in [../design/cost.md](../design/cost.md).
  This optional `cost` field is now codegen'd into `OperatorDesc` and **read by the evaluator**: an
  operator node charges `operator_cost(name)` — the operator's own `cost` if authored, else the
  uniform `operator_eval` (cost.md §3). It is a **name-level static base** (overloads sharing a name
  must agree — verify.rb) and **size-independent**: argument-size-dependent cost lives in the
  size-scaled units (`decimal_work` / `varlen_compare` / `collate` / `regex_step` / …), never here.
  **No built-in sets a non-default `cost` today** — every weight is the uniform default, so cost is
  unchanged — but tuning a built-in's base, or giving a host-defined function a static weight
  (cost.md §6), is now a **pure data-only change**: add the integer in catalog.toml, regenerate, done.
  (The evaluator reads it at the arithmetic / comparison / logical operator arms; extending it to the
  remaining operator-bearing nodes — null-test, `IS DISTINCT FROM`, `||`, the scalar functions,
  json/array/range operators — is the identical one-line pattern per arm, an additive follow-on.)
  The seam was designed as one coherent schedule, not a per-operator constant bolted on — which is
  why the field could be made live later with no reshape.

Reserved values and kinds still to be authored spec-first with their own executor slices
([../../TODO.md](../../TODO.md)):

- The `function` kind is now **substantially authored**: `abs`/`round` (§9), `make_interval`
  with named + `DEFAULT` arguments (+ the un-defaulted siblings `make_timestamp`/`make_timestamptz`,
  §11), the uuid extractors/generators + clock functions
  (§12), and the text casing functions **`lower(text)`/`upper(text)`** (collation Slice 3e) all
  landed as `[[operator]]` rows with `kind = "function"`, plus `generate_series` as a
  `set_returning` row (§10). `lower`/`upper` are **overloaded** — the same names are the range
  accessors (range → element); the resolver branches on the argument type. They **fold ASCII only**
  by default and consult the **loaded Unicode property tables** for full Unicode casing — the
  SQLite-style baseline, with no casing table built into the engine ([collation.md §16](collation.md));
  `ILIKE` (case-insensitive `LIKE`) folds the same way. Further scalar functions — `ceil`, `floor`,
  `mod`, `sign`, the text `length`, `initcap`, and the like — are follow-on slices that reuse the mold.

**The polymorphic array functions are authored (`kind = "function"`, over `anyarray`/`anyelement`).**
AF1 — `array_ndims`/`array_length`/`array_lower`/`array_upper`/`cardinality`/`array_dims` and the
non-strict builders `array_append`/`array_prepend`/`array_cat` — reuses the scalar-function mold but
adds the **`anyarray`/`anyelement` pseudo-families** (admissible in `arg_families`) and the reserved
result codes `anyarray`/`anyelement` (a type variable `ELEM`, bound by structural unification and
read back into the result). The dispatch (the unification + the kernels) is hand-written per core;
`verify.rb` admits the tokens as a small allowlist. The full design — the resolution algorithm,
the literal-adaptation rule, and the per-function semantics — lives in
[array-functions.md](array-functions.md). That surface is now **complete**: `||`/`unnest`/`@>`/`&&`/
`ANY`/`ALL` and finally **`VARIADIC`** (AF6, §12 — the `num_nulls`/`num_nonnulls` built-ins) all landed.
The enum support functions (`enum_first`/`enum_last`/`enum_range`, [enum.md §6](enum.md)) add the
**`anyenum`** pseudo-family (an argument of any enum type, binding `ENUM`) and the result codes
`anyenum` (= `ENUM`) and `anyenumarray` (= `ENUM[]`), resolved by hand like the array functions.

**Aggregates are authored (`kind = "aggregate"`).** `COUNT`/`SUM`/`MIN`/`MAX`/`AVG` landed
in a **separate `[[aggregate]]` array**, not as `[[operator]]` rows, because they do not fit
the operator mold on three counts: (1) the **result widens by the operand type** —
`SUM(i16/i32) → i64`, `SUM(i64) → decimal`, `MIN/MAX → the input type` — expressed
by two reserved result ids, `sum_widen` and `same_as_input`, alongside the concrete `i64`
/`decimal` (`COUNT → i64`, `AVG → decimal`); (2) a fifth **NULL discipline**, `aggregate`
— NULL inputs are *skipped* (except `COUNT(*)`, which counts every row), and an empty or
all-NULL group yields `NULL` for `SUM/AVG/MIN/MAX` but `0` for `COUNT`; (3) **`COUNT(*)`
takes no expression** (`arg = "star"`), and there is no infix symbol, precedence, or
`arg_resolution`. The coherence checker validates aggregates on a separate branch
([../functions/verify.rb](../functions/verify.rb)), and the codegen emits a separate
`AGGREGATES` descriptor table. The full semantics — the widening table, the empty-set
rules, the `GROUP BY` / `HAVING` rules, the cost accrual — live in
[aggregates.md](aggregates.md). DISTINCT inside an aggregate (`COUNT(DISTINCT x)`) folds only the
distinct argument values ([aggregates.md](aggregates.md) §5); `FILTER (WHERE cond)` folds only the
rows for which `cond` is TRUE ([aggregates.md](aggregates.md) §11).

The `null_safe` discipline is now **authored**: `IS [NOT] DISTINCT FROM` (`kind =
"comparison"`, `null = "null_safe"`) landed once the `boolean` type gave the result a
home (§3). Like the null tests it is a keyword operator with no punctuation `symbol`, so
the catalog checker exempts a `null_safe` comparison from the "comparison must carry a
symbol" rule ([../functions/verify.rb](../functions/verify.rb)).

## 9. Scalar functions (`abs`, `round`)

Scalar functions are named `f(args)` calls evaluated **per row** — the first being `abs`
and `round`. As §8 reserved, they **reuse the operator mold**: they are `[[operator]]` rows
with `kind = "function"`, sharing the operator field set (`name`, `arity`, `arg_families`,
`arg_resolution`, `result`, `null`, `errors`) and the same overload model — one row per
`(name, arg_families)` signature. Two operator fields are simply **absent**: a function has
no infix `symbol` and no `precedence` (it is called by name, not parsed in the precedence
tower). The coherence checker already accepts this — `function` is in `KNOWN_KINDS`, and the
symbol/precedence requirements are not imposed on it — and the codegen emits the rows into
the generated `OPERATORS` table unchanged (no `gen_catalog.rb`/`verify.rb` change).

**Not operators, not aggregates — a third shape.** A scalar function differs from an
operator only syntactically (call form vs. infix), but differs from an **aggregate**
*semantically*: an aggregate folds a *set* of rows into one value and is legal only in a
projection/`HAVING` over a group (§8, [aggregates.md](aggregates.md)); a scalar function
maps its argument values to one value **per row** and is therefore legal **anywhere an
expression is** — projection, `WHERE`, `JOIN ON`. The shared `function_call` grammar
([grammar.md](grammar.md) §17) is disambiguated at resolve time. For a shared host name,
the argument count selects the kind ([extensibility.md §4.2.3](extensibility.md)). An aggregate
call collects into the aggregate context and a scalar call resolves to a per-row expression
node in the current context. An unknown name is `42883` (`undefined_function`).
Built-in function names are lowercase and match the **folded** name byte-exactly
([grammar.md §3](grammar.md)): `LOWER(x)` and `"lower"(x)` resolve, `"LOWER"(x)` is `42883`, as
PostgreSQL.
A scalar function may still *contain* an aggregate (`abs(sum(x))`) — its argument resolves
in the same context the call sits in, so `sum` inside it is collected in a projection and
rejected `42803` in a `WHERE`.

**`arg_resolution = "none"`.** Like a binary arithmetic/comparison operator, a scalar
function does **not** reconcile its arguments to one common type: `round(numeric, integer)`
keeps a decimal value and an integer count side by side. Each argument is matched to its
declared family directly; there is no promotion *between* arguments. A call that matches no row
as written goes to the **argument-coercion pass** ([arg-coercion.md](arg-coercion.md)), which
selects the overload with the cheapest admissible argument conversions from compare.toml's
`[[arg_coercion]]` table: an integer takes a `decimal` row (`round(5)`, `sqrt(2)`), and a numeric
constant may enter the float family (`sin(1)`).

**`abs`** carries `result = "promoted"` — for a one-argument function the promoted operand
type is just the operand's own type, so `abs(i16) → i16`, `abs(i64) → i64`,
`abs(numeric) → numeric` (exactly as unary `neg`, §7). Over the integer family the magnitude
is **range-checked at the result type's boundary**: `abs(i16 -32768)` has no positive
`i16` and traps `22003` — the same overflow discipline as `-(i16 -32768)` — so `abs`
carries `errors = ["22003"]`. Over `decimal` it clears the sign and cannot overflow
(`errors = []`).

**`round`** carries `result = "decimal"` and rounds **half away from zero** — the one
engine-wide decimal rounding mode ([decimal.md](decimal.md) §3) — reusing the existing
decimal scale-coercion routine. `round(numeric)` rounds to **scale 0**; `round(numeric, n)`
rounds to **`n` fractional places** (PG parity includes a negative `n`, rounding to the left
of the point: `round(150, -2) → 200`). An integer argument has no row of its own: the
argument-coercion pass selects the `decimal` row, so `round(5)` is `numeric` 5 where PostgreSQL
returns `float8` ([arg-coercion.md](arg-coercion.md) §6). All of `round`'s forms `propagate` NULL
(any NULL argument → NULL), as does `abs`. The **decimal** overloads carry `errors = ["22003"]`:
a round-up carry can push a value at the integer-digit format cap over it
([decimal.md](decimal.md) §2/§4 — exactly PG); an integer argument cannot reach it (an i64 is at
most 19 digits). `round`'s scale argument clamps to `max_scale`
(16383) like PG `numeric_round`.

**Cost.** A scalar-function call charges one `operator_eval` ([cost.md](cost.md)) — the same
uniform per-evaluation weight every operator charges — with its arguments charging their own
costs recursively. The cost is deterministic and cross-core-identical (CLAUDE.md §13), and
is asserted in the conformance corpus alongside the rows.

### 9.1 Unknown-typed arguments — a bare `NULL` or `$N` adopts its slot's family

An argument is **unknown-typed** when nothing in it fixes a type: a bare `NULL` literal, or a bind
parameter with no context of its own ([api.md](api.md) §5). PostgreSQL resolves such an argument
from the function's signatures (`translate($1, 'a', 'b')` types `$1` text; `translate(NULL, 'a',
'b')` is NULL). jed does the same for every call resolved through the generic catalog path (the
`kind = "function"` rows matched by `arg_families`), by this deterministic rule:

1. **Candidates.** The catalog rows with the call's name and arity whose family matches every
   *typed* argument. An unknown argument matches any slot. No candidate is `42883`, as before.
2. **One candidate** is selected.
3. **Several candidates.** PostgreSQL's `func_select_candidate` narrowing over each slot family's
   category and preferred flag ([scalars.toml](../types/scalars.toml); a family's category is its
   member types' shared one, preferred when a member is): at each unknown position the category is
   `S` if any candidate's slot there is `S`, else the one category every candidate's slot shares,
   else the call is **`42725`** (`ambiguous_function`); the candidates of another category there are
   dropped, then, if any remaining candidate's slot there is preferred, those whose slot is not.
   Exactly one candidate must remain; anything else is `42725`. The rule depends only on the set of
   candidates, never on catalog order. It is the one rule host candidates take too
   ([host-types.md §6.2](host-types.md); builtin-registration.md D9, built
   2026-12-09). Over the catalog it selects exactly what the
   earlier family rule (`text` if any candidate accepts it, else the family every candidate agrees
   on) did: `text` is `S` and preferred, and no family besides `text`'s is preferred — `f64` and
   `timestamptz` carry no preferred flag (D9's divergence from PostgreSQL) — so a disagreement
   without `text` stays `42725`. verify.rb check 25 simulates both rules over every name, arity
   and unknown-position set and proves them equal.
4. **Adoption.** An unknown parameter takes the concrete type of its selected slot's family:
   `integer` → `i64` (the engine's default integer, as for `$1 = 5`), `float` → `f64`, each
   other role family its own type (`decimal`, `text`, `boolean`), and a slot naming a non-role
   type (`bytea`, `uuid`, `date`, `time`, `timestamp`, `timestamptz`, `interval`, `json`, `jsonb`,
   `jsonpath`) that type: its family is the type alone ([builtin-registration.md](builtin-registration.md)
   §7 step 6c item 6b). An `any` slot fixes no type, so a
   parameter there stays `42P18` (PostgreSQL raises `42804` for its polymorphic `anyelement`); a
   bare `NULL` there resolves as it always has. A bare `NULL` evaluates as the NULL of its slot's
   family, so a strict function returns NULL.

So `length($1)` and `substr(NULL, 1)` pick the `text` overloads over `bytea`, `json_typeof($1)`
types `$1` json, `uuidv7($1)` types it interval, and `date_part('year', NULL)` is `42725`, as in
PostgreSQL. The same rule chooses between `substring(text, integer)` and the regex
`substring(text, text)` ([regex.md](regex.md) §8e): `substring(s, $1)`, `substring(s, NULL)`, and
`SUBSTRING(s FROM '2')` (a bare string literal resolves as `text`) all take the regex form, as
PostgreSQL does; only an integer argument selects the position form.

When every remaining candidate is a **host** function, step 3 is the same rule over the host
slots' declared categories ([host-types.md §6.2](host-types.md)).

**Two PostgreSQL heuristics are deliberately left out** of the built-in rows. PostgreSQL prefers a
category's *preferred* type (`float8` among the numeric types) — jed keeps the step but marks no
numeric type preferred — and, failing that, assumes an unknown argument
has the type shared by the known ones. Neither carries over to jed's catalog, which is
family-based and holds jed-only overloads (`round(float, integer)`). Applied here
they would pick overloads PostgreSQL does not have: `round($1, 2)` would type `$1` as `f64` or
`i64`, where PostgreSQL types it numeric. Silently choosing binary float over exact `decimal` is
also against the strict type system (CLAUDE.md §4, §8). So jed stops at `42725`, and the caller
writes the cast: `abs(NULL)`, `abs($1)`, `sqrt(NULL)`, `round($1, 2)` and `pow(NULL, NULL)` are
`42725` in jed, where PostgreSQL resolves them (`abs(NULL)` is a `float8` NULL). The catalogs also
differ the other way: `to_hex($1)` types `$1` as `i64` because jed has one `to_hex(integer)` row,
where PostgreSQL's `int4`/`int8` pair is `42725`.

**A bare string literal is unknown-typed too, as a fallback.** PostgreSQL types `'abc'` as
`unknown`, so `sha256('abc')` reads it as bytea input. jed types a string literal `text`, and keeps
doing so whenever that resolves the call. When it does not, a bare string literal (`'…'`, not
`text '…'` or `'…'::text`) becomes unknown-typed and resolution runs again in this order:

1. The call resolves as before, each literal typed `text`: against the built-in overloads, then
   the host-registered functions. A call that resolved before this rule existed resolves the same
   way now.
2. If that finds nothing, the built-in overloads are matched again with every bare string literal
   unknown. The rule above applies, with one difference: a literal fits only a slot whose family
   it can be read as. Those families are the ones a literal already adapts to beside a column or
   operand: `bytea`, `uuid`, `date`, `timestamp`, `timestamptz`, `interval`, `json`, `jsonb`,
   `jsonpath`, plus `text` and `any`. The numeric and boolean families are not among them. If
   nothing matches, the call is still `42883`.
3. **Adoption.** A literal in the selected overload is resolved again with its slot's type, and so
   becomes that type's input. A malformed literal raises that type's input error, as a cast
   would: `sha256('a\9')` is `22P02`.

So `sha256('abc')`, `get_byte('\x0102', 1)`, `uuid_extract_version('a0ee…')`, and
`json_typeof('[1]')` resolve. `md5('abc')` and `length('\x01')` still take their `text` overloads,
and `date_part('year', '2024-03-15')` is `42725`, all as in PostgreSQL. jed reads a literal only
as the families above, so `chr('65')` stays `42883` where PostgreSQL reads `'65'` as `int4`.
PostgreSQL also has `bit` overloads of `get_bit`/`set_bit`/`length`/`overlay`/`position`, which
jed lacks: there `set_bit('\x00', 0, 1)` reads the literal as a `bit` string and fails, while jed
reads it as bytea.

**Host-registered functions.** The same rule resolves an unknown argument against the host functions
([extensibility.md](extensibility.md) §4.2), with each declared parameter type standing for a family
of one type. The built-in overloads are tried first. When any built-in row of the call's name and
arity is a candidate, the built-in rows decide the call, `42725` included, and no host function is
consulted. Only when no built-in row is a candidate do the host functions take part. They are scored
by the argument-coercion pass ([arg-coercion.md](arg-coercion.md) §4), where an unknown argument fits
any host slot at no cost. If that finds nothing, the bare-string-literal retry above runs over the
built-in rows and then over the host functions, a literal fitting a host slot whose type's family it
can be read as. Among tied host candidates, step 3 applies to the declared types: a `text` slot is
preferred, else every candidate must declare the same type at that position, else the call is
`42725`. Adoption follows the declared type exactly. An unknown `$N` takes the slot's type (`i32` for
an `i32` slot, not the `i64` default), a bare `NULL` is that type's NULL (host functions are strict,
so the call is NULL), and a bare string literal is that type's input. With host overloads `g(i64, i64)`
and `g(text, text)`, `g(NULL, 3)` calls `g(i64, i64)` and `g($1, $2)` binds text. With `f(i32)` and
`f(i64)`, `f(NULL)` is `42725`.

Trying the built-in rows first keeps a built-in name's resolution independent of what a host
registers, as the exact-signature rule already does (a built-in wins an identical signature). A host
`abs(text)` does not turn `abs(NULL)` from `42725` into a call to itself. PostgreSQL ranks every
visible function together. jed keeps the built-in catalog first, the order it uses for typed calls.

**Functions with their own resolvers.** The polymorphic array and range functions, the range
constructors, `jsonb_set` / `jsonb_set_lax` / `jsonb_insert`, and `json_object` resolve outside the
generic path. They type an unknown argument as PostgreSQL does:

- A **concrete slot** of a polymorphic function takes its family, as above. `array_length(xs, NULL)`
  is NULL, and `array_length(xs, $1)` and `array_position(xs, x, $1)` type `$1` `i64`. A NULL start
  for `array_position` is `22004` at execution, as in PostgreSQL.
- A **polymorphic slot** (`anyarray`, `anyelement`, `anycompatible`, `anycompatiblearray`,
  `anyrange`) takes the type the other arguments fix: an unknown element takes the element type, an
  unknown array the array of it, and an unknown range the range of it. So `array_append($1, 3::i32)`
  types `$1` `i32[]`, `array_cat($1, xs)` types it as `xs`'s type, and `range_merge($1, r)` as `r`'s.
- When **every** polymorphic argument is unknown, an `anycompatible` family resolves as `text`, as
  PostgreSQL's common-type rule does for all-unknown inputs. `array_append(NULL, NULL)` is a `text[]`
  holding one NULL, and `array_append($1, $2)` types `$1` `text[]` and `$2` `text`. A strict
  `anyarray` or `anyrange` family cannot determine its type, so `array_ndims(NULL)`, `cardinality($1)`,
  `array_length(NULL, 1)`, `range_merge(NULL, NULL)`, and `isempty($1)` are `42804`, PostgreSQL's
  code. PostgreSQL reports `isempty`, `lower_inc`, and the other range accessors as `42725` instead,
  because its multirange overloads make them ambiguous; jed has no multiranges.
- A range constructor's bounds take its element type and its flags argument `text`
  (`int4range(1, 5, $1)`). The `jsonb_set` / `jsonb_insert` path is `text[]`, the target and new value
  `jsonb`, the flag `boolean`, and `jsonb_set_lax`'s treatment `text`. `json_object`'s arguments are
  `text[]`.

The other dedicated resolvers (`make_interval`/`make_timestamp`/`make_date`, the regex, JSON-image,
and VARIADIC functions, aggregates) keep their own argument typing. Each name a dedicated resolver
types is registered with a provisional **resolver hook** (kernels.toml `[[resolver_hook]]`,
[builtin-registration.md §7](builtin-registration.md) step 6b), which the registry returns for the name; the hook runs the resolver, so the typing rules
above are unchanged. Step 6c item 4 retires the hooks whose names the signature language states,
their rows registering as signatures (so far `div`, `lower`/`upper`, the range functions, the
enum support functions, the array functions, `array_to_string`/`string_to_array`, `make_date`/
`make_time`/`make_timestamp` and the `regexp_*` scalar functions; a polymorphic slot settles its
unknown arguments as §9.1 does, and a registration declaring parameter names takes named notation).

**A parameter an earlier occurrence typed.** A `$N` is unknown-typed only until an occurrence fixes
its type. Resolution meets a statement's occurrences in a fixed order (below). Once one has typed
`$N`, a later `$N` function argument has that type: it selects the overload as a typed argument
would, and a slot's literal hint does not retype it. So `SELECT $1::i64, abs($1)` calls `abs(i64)`,
`SELECT $1::int4range, lower($1)` reads the range's lower bound, and `SELECT $1 = 5, length($1)` is
`42883` because `length` has no integer overload, all as in PostgreSQL. A later occurrence never
reaches back: `SELECT abs($1) FROM t WHERE n = $1` is still `42725`, because the select list
resolves before `WHERE`. Where every occurrence only constrains the parameter, the order does not
matter, because the constraints unify ([api.md](api.md) §5).

The order is the same in every core. Within an expression, operands and arguments resolve left to
right, except that a literal or `$N` operand of a binary operator resolves after its sibling, whose
type it takes. A `SELECT` resolves its `FROM` clause first (each join's `ON` condition with its join),
then `GROUP BY`, the select list, `HAVING`, `WHERE`, and `ORDER BY`. After `FROM`, PostgreSQL
resolves the select list, `WHERE`, `HAVING`, `ORDER BY`, and then `GROUP BY`. The orders differ only
in where `GROUP BY` and `HAVING` fall, so they can type a parameter differently only when it appears
in one of those clauses and as a function argument in another.

### 9.2 Mixed numeric pairs — the argument-coercion pass

PostgreSQL resolves `power(2.0, 3)` to `power(numeric, numeric)`: the `int4` argument casts
implicitly to `numeric`. jed reaches the same overload through the argument-coercion pass
([arg-coercion.md](arg-coercion.md)), which replaced the per-row `arg_resolution = "promote"` this
section used to describe. An integer facing a decimal takes the `decimal × decimal` row (`power(2.0,
3)`, `power(int_col, 0.5)`, `log(2, 8.0)` → `numeric`); an integer or decimal *constant* facing a
float takes the float row (`pow(f, 3)`, `atan2(1.0::f64, 1)` → `f64`). An integer or decimal
*value* facing a float value takes the float row through its implicit cast to `f64`, a cast node
(`power(f, i)` → `f64`, as PostgreSQL casts `i` to `float8`; [float.md](float.md) §6). Two
integers take the `decimal` row too (`power(2, 10)` → `numeric`; PostgreSQL returns `float8`,
arg-coercion.md §6).

An integer bound for a `decimal` slot is converted at scale 0 inside the call, as the arithmetic
promotions do, and nothing is charged (a value bound for a float slot is the charged cast above): `power(2.0, 3)` costs one less than the spelling with an explicit `::numeric`. The
resolver-routed functions with numeric pairs reconcile by the same rules in their own resolvers:
`mod`/`div`/`gcd`/`lcm` promote an integer beside a decimal (`div` is the signature
`div(decimal, decimal)`, its integer argument converting inside the call; builtin-registration.md
§7 step 6c item 4), and `width_bucket`'s float form adapts
its literal operands to `f64` and casts an integer or decimal value to `f64`, so
`width_bucket(f, 0, 10, 5)` and `width_bucket(f, i, 10, 5)` resolve as in PostgreSQL.

Numeric `width_bucket` keeps its internal differences and scaled numerator exact without
applying the numeric value-format cap to them. Valid operands near the digit limit can still
produce a small bucket index; only the resulting index is checked against `i32`.
The interior quotient is found by bisection on `[0, count)`, comparing exact products with the
numerator, so the calculation takes at most 63 comparisons even at the numeric digit limit.

## 10. Set-returning functions (`generate_series`) — the fourth function mold

A **set-returning function (SRF)** is the fourth function shape, distinct from the three
above:

- an **operator** maps infix operands to one value;
- a **scalar function** (§9) maps named arguments to one value **per row**;
- an **aggregate** ([aggregates.md](aggregates.md)) folds a **set** of rows into one value;
- an **SRF** *expands* its arguments into a **row set** — zero or more rows per call.

Because it produces rows, an SRF fits neither the operator/scalar result mold nor the
aggregate fold. It lives in its own catalog array
([catalog.toml](../functions/catalog.toml) `[[set_returning]]`, `kind = "set_returning"`)
with its own field set — `arity`, `arg_families`, `arg_resolution`, a reserved `result`, a
fixed output `column` name with its `column_source`, and `null = "empty_on_null"`. Two reserved SRF result codes exist:
`set_of_promoted` ("a row set of one column at the promoted integer type of the args" —
`generate_series`) and `set_of_element` ("a row set of one column at the element type bound from
the `anyarray` argument" — `unnest`, the polymorphic SRF, [array-functions.md §9](array-functions.md)).
A row a `FROM` resolver hook types (`resolve_generate_series`, `resolve_unnest`; kernels.toml
`[[resolver_hook]]`, [builtin-registration.md §7](builtin-registration.md) step 6b) resolves by
hand per core; every other row registers in the reserved tier as a set-returning
registration over a set kernel (kernels.toml `set_returning = true`; `columns` for a
`TABLE(...)` result such as `jsonb_each`'s `key`, `value`) and resolves through the host
signature matcher, its kernel building the engine's own row producer (step 6c item 4). The
catalog row is the shared registry data
(CLAUDE.md §5); a row may declare PostgreSQL's `arg_names`, `arg_defaults` and `volatility`
(`jsonb_path_query(target, path, vars DEFAULT '{}', silent DEFAULT false)`, its stable `_tz`
twin). The set-returning functions resolved by hand with no row of their own
(`json[b]_to_recordset`, `json[b]_populate_recordset`, `string_to_table`, …) are listed in
catalog.toml's `hand_resolved_set_returning`; with the `[[set_returning]]` names they are every
built-in set-returning name, read from data wherever a core asks (a generation expression's
`0A000`, the one-kind-per-name rule of [extensibility.md §4.2](extensibility.md)). The codegen
emits a `SET_RETURNING` descriptor table per core (a §8 drift
test cross-checks it), and `verify.rb` validates the array on its own branch (`promote`
there requires each operand family to have a promotion rule — an SRF widens its *own* args
among themselves, it never compares two families, the one divergence from the operator
`promote` check; it also admits the polymorphic `anyarray`/`anyelement` pseudo-families in an
SRF `arg_families` slot, interpreted by the hand-written resolver exactly as for the array
functions).

**Scalar calls in FROM.** A scalar call such as `lower('A')` or `pi()` resolves as an ordinary
expression and supplies a single column of its result type and collation. The executor evaluates the
call once per invocation (per left row when correlated), then charges one `generated_row` and admits
one row to the relation buffer even for a NULL result. The same rule covers a host scalar function.
Column names and implicit lateral references follow [grammar.md §35](grammar.md).

**`generate_series` (FROM-clause only, integer and numeric).** The first SRF is a row source in the
`FROM` clause ([grammar.md](grammar.md) §35): `generate_series(start, stop)` and
`generate_series(start, stop, step)` over the integer family. It resolves to a **synthetic
one-column relation** — a `Table` built at plan time with a single column whose type is the
**promoted integer type** of the arguments (`generate_series(i16, i32)` ⇒ `i32`; an integer
literal has its own type, so `generate_series(1, 3)` is `i32` as in PostgreSQL, types.md §6; a bare
parameter is `i64`). The relation threads through the planner and the
nested-loop join unchanged; the executor, instead of scanning a store, **generates** the
rows in the materialization step. The synthetic table is the only new structure: a §8
borrow-checker note for Rust — it is owned in a `Vec<Box<Table>>` local to the planner so a
`ScopeRel`'s `&Table` reference stays valid (Go/TS are GC-managed).

**PostgreSQL semantics** (oracle-verified): the series runs from `start` toward `stop`
inclusive, stepping by `step` (default `1`); **any NULL argument yields zero rows**;
`start` past `stop` for the step's direction yields zero rows; a **step of zero** is
`22023` (`invalid_parameter_value`, *"step size cannot be equal to zero"*); and an **i64
overflow** while stepping **stops the series cleanly** (no trap — the last representable
element is emitted, then the loop ends). The output column name follows PG's single-column
function-alias rule (§35, below). The arguments are **implicitly `LATERAL`** (§44): a `$N`, a correlated
outer column, **and** a column of an earlier sibling FROM relation (`FROM t CROSS JOIN
generate_series(1, t.n) g`) are all legal — a sibling reference re-evaluates the SRF once per
left-hand row. Its fixed output columns accept PostgreSQL's column-alias-list form
`AS g(c1, …)` (§35): rename left-to-right, allow a partial list, reject too many names with
`42P10`. Deferred: the SELECT-list SRF position (§35).

**The numeric overload — `generate_series(numeric, numeric[, numeric])`.** When **any** argument
resolves to `decimal`, the call is PostgreSQL's numeric series: integer arguments promote to
decimal (the integer↔decimal `promote-to-decimal` rule) and the one column is typed `decimal`, with
no typmod (`generate_series(1, 3.5)` ⇒ `1, 2, 3`). A float argument has no overload (`42883` — no
implicit float → numeric, as in PostgreSQL); untyped NULL and `$N` arguments keep their integer
default, so only a typed decimal selects this form. The semantics are PostgreSQL's
`generate_series_step_numeric` (oracle-verified): the first element is `start` **at its own scale**,
and each later element is the previous one plus `step` by exact decimal addition, whose scale is
`max(s1, s2)` — so `generate_series(3, 1, -0.75)` is `3, 2.25, 1.50` and `generate_series(1.0, 3)`
is `1.0, 2.0, 3.0`. The series is inclusive of `stop` (exactly — no float drift); any NULL argument
yields zero rows; `start` past `stop` for the step's direction yields zero rows; a zero step is
`22023` with PostgreSQL's numeric message (*"step size cannot equal zero"*). There is no NaN or
infinity to reject (jed's decimal is always finite, [decimal.md](decimal.md) §2). An addition past
the decimal cap ends the series cleanly, like the i64 overflow stop: such a value would already lie
past `stop`, so the rows are PostgreSQL's. The catalog carries the overload as its own
`[[set_returning]]` rows (`arg_families = ["decimal", …]`, `result = "decimal"`), unique on
`(name, arity, arg_families)`. **Cost:** each element charges one `generated_row`, and — because a
decimal can reach ~147k digits — the bound compare before each element and the step add after it
each charge `decimal_work × (W − 1)` ([cost.md](cost.md) §3), in that order: compare charge, guard,
`generated_row`, the row, add charge. For values of at most four aligned digits W = 1, so a small
numeric series costs exactly what the integer series does. The EXPLAIN estimate is exact for
literal arguments whose unscaled integers at their common scale fit `i64` ([estimator.md](estimator.md)
§7.2), else `default_srf_rows`, so planning never divides big decimals.

**The second SRF — `unnest(anyarray)`** ([array-functions.md §9](array-functions.md)) reuses this
exact machinery: a FROM-clause synthetic relation, the same implicitly-lateral arg scope, the same
single-column function-alias / explicit-column-list rules, the same `generated_row` cost and
`max_cost` ceiling. It differs
only in (a) its column type — the **bound element type** of its `anyarray` argument (the
`set_of_element` result, the polymorphic analogue of `generate_series`'s `set_of_promoted`), and (b)
its generator — one row per element in the value's flattened row-major order (a NULL array or empty
array → zero rows; a NULL element → a NULL row), rather than a counted series.

**Timestamps.** `generate_series(start, stop, step interval)` over `timestamp` or `timestamptz`, and
`generate_series(start timestamptz, stop timestamptz, step interval, zone text)`, are PostgreSQL's.
There is no two-argument form (`42883`). Each element is the previous element plus the step, by the
`timestamp[tz] + interval` operator, so `'1 month'` from January 31 gives February 29, then March 29;
a `timestamptz` steps on the calendar of the session zone, or of `zone` (`22023` if unknown). The step's
sign, by interval comparison, sets the direction, and the series stops past `stop`, inclusive. A NULL
argument gives no rows. An unknown zone, then a zero step (*step size cannot equal zero*), is `22023`. jed
has no infinite interval ([interval.md](interval.md) §1). The element after each returned one is computed at
once, so one past the type's range is `22008` even when `stop` would have excluded it. A `timestamptz`
step charges the `timezone` units its operator does ([timezones.md](timezones.md) §10), beside one
`generated_row` per element. An infinite `start` or a
step whose effect is zero repeats until the cost ceiling stops it, as an unbounded integer series does.
A bare literal or `$N` adapts to the typed arguments; with neither bound typed the series is
`timestamptz`, PostgreSQL's preferred type. A `date` argument, or a `timestamp` beside a
`timestamptz`, is `42883`, where PostgreSQL casts to `timestamptz` implicitly: jed has no such implicit cast
([date.md](date.md)); write `d::timestamp`. The rows estimate is the default. Capability `func.generate_series_timestamp`.

**The regexp SRFs — `regexp_matches` and `regexp_split_to_table`** ([regex.md](regex.md) §8c) use the
same machinery. Their single resolved argument is the regexp call node itself: it does the whole
match and charges `regexp_match`'s cost, and the producer emits one `generated_row` per match
(`text[]`) or per split piece (`text`).

**Host set-returning functions** ([extensibility.md §4.2.9](extensibility.md); builtin-registration.md
§3.4 item 1) use the same machinery from the registry: a set function a host registers, or a
`RETURNS SETOF` / `RETURNS TABLE` definition over a named set kernel, is a `FROM` item resolved
after the built-in set-returning rows (a host function may overload a built-in SRF's name), implicitly
`LATERAL`, with the same alias rules. Its columns come from its declaration — `SETOF t` names its one
column by the alias or the function (`column_source = "function"`), `TABLE(a t, …)` by the declared
names (a one-column `TABLE` keeps its name under an alias, `"out_param"`), `SETOF record` by the
call's column-definition list. Its rows come from the kernel's stream rather than a generator, each
charging `generated_row` plus the function's declared cost; a strict call with a `NULL` argument is
`empty_on_null`. Its estimate is the declared `ROWS` (default `default_srf_rows`). A query whose only
relation is the call, with no join, aggregate, window, `ORDER BY` or `DISTINCT`, pulls the stream
lazily through `WHERE`, `OFFSET` and `LIMIT` — the streaming short-circuit, with its NoREC relation
(`host_srf_stream`, conformance.md §8); every other plan buffers the rows as for a built-in SRF.
Like the built-ins, a host set function is not called in the select list (`42883`) or under `WITH
ORDINALITY` (`42601`).

**Host window functions** ([extensibility.md §4.2.10](extensibility.md); builtin-registration.md
§3.4 item 5) are not set-returning and not scalar: a window function a host registers, or a
`CREATE FUNCTION … WINDOW` definition over a named window kernel, is called only with `OVER`, as a
built-in window function is ([window.md](window.md)); in `FROM` or without `OVER` it is `42809`.

**Host ordered-set aggregates** ([extensibility.md §4.2.11](extensibility.md); builtin-registration.md
§3.4 item 4) — a host's `NewHostOrderedSetAggregate`, or a `CREATE AGGREGATE name (direct ORDER BY
aggregated)` definition — are called as the built-in ordered-set aggregates are, `name(direct…)
WITHIN GROUP (ORDER BY aggregated…)` ([aggregates.md §13](aggregates.md)). The call resolves on its
direct arguments and keys as one argument list, PostgreSQL's rule; without `WITHIN GROUP` it is
`42809`, and `OVER` on an ordered-set aggregate is `0A000`. A host may overload a built-in ordered-set
name (`mode`). If the combined list matches a plain aggregate or scalar function, `WITHIN GROUP`
gives `42809`. A missing overload gives `42883` ([aggregates.md §5](aggregates.md)).

**Output column names (PostgreSQL's `chooseScalarFunctionAlias`).** A one-column SRF's column is
named by catalog data, the same in every core: `column` is the name with no table alias, and
`column_source` says where it comes from. `"out_param"` means the function declares a named OUT
parameter in PostgreSQL (`pg_proc.proargnames`), and that name wins even under a table alias;
`"function"` means it does not, so a table alias replaces the function name. Each core reads the
generated `SET_RETURNING` table when it builds the synthetic relation; an explicit column-alias list
`AS e(x)` renames either afterwards ([grammar.md](grammar.md) §35). The rows, oracle-checked against
PostgreSQL 18 (`query/srf_column_names.test`):

| function | `SELECT *` column | `… AS e` column |
|---|---|---|
| `json[b]_array_elements`, `json[b]_array_elements_text` | `value` | `value` |
| `generate_series`, `unnest`, `json[b]_object_keys`, `jsonb_path_query`, `regexp_matches`, `regexp_split_to_table` | the function name | `e` |
| `json[b]_each`, `json[b]_each_text` (two columns) | `key`, `value` | `key`, `value` |

The record-returning functions (`json[b]_to_record[set]`, `json[b]_populate_record[set]`) and
`JSON_TABLE` take their column names from the column-definition list, the composite type, or the
`COLUMNS` clause, so they carry no catalog column name. A one-column relation is also marked as a
scalar function's, so its label works as a whole-row reference to its one column
([grammar.md](grammar.md) §35).

**Cost.** Each generated element charges one **`generated_row`** ([cost.md](cost.md) §3),
guarded so a `max_cost` ceiling aborts a runaway `generate_series(1, 10^18)` (or an over-cap
`unnest`) with `54P01` **mid-generation**, before the whole series materializes (CLAUDE.md §13). An
SRF touches no store, so it charges **no** `page_read` / `storage_row_read`. `generated_row` is
distinct from `row_produced` (the result-emission unit): a generated row filtered by a `WHERE` or
dropped by a join still charges `generated_row` but not `row_produced`, so the two diverge
under `WHERE`/`LIMIT`. The arguments charge their own `operator_eval`s once, up front.

**Growth obligation discharged (no NoREC relation).** `generate_series` is a new **row
source**, not an optimization — there is no optimized-vs-unoptimized rewrite pair to
disagree, so the NoREC sweep ([conformance.md](conformance.md) §8) gains no scenario. The
differential cores plus the new conformance file (exact rows, oracle-verified against
PostgreSQL, plus the exact cross-core `# cost:`) are the coverage. Should the planner later
gain an SRF-specific optimization (e.g. a streaming `LIMIT` short-circuit over a generated
series), *that* would owe a NoREC relation.

## 11. Named + optional (DEFAULT) arguments — `make_interval` / `make_timestamp` / `make_timestamptz`

PostgreSQL lets a call use **named notation** (`f(b => 2, a => 1)`) and lets a function
declare **DEFAULT** values so trailing arguments may be omitted. jed had neither at the call
site (it already expresses "optional" the way PG implements most built-ins — by **overloading
on arity**, e.g. `round/1` + `round/2`, `generate_series/2` + `generate_series/3` — which is
separate catalog rows, not a default). Named notation and DEFAULTs landed together, driven by
the first function that needs both: **`make_interval`**.

**The driver — `make_interval(years, months, weeks, days, hours, mins, secs)`.** A scalar
function (one row, `kind = "function"`) whose every parameter is **named** and **DEFAULTs to
0**, returning `interval`. It is the natural first consumer because it is unusable without the
two features: `make_interval(days => 3)` needs named notation to name `days` and DEFAULTs to
omit the other six. PG's `make_interval` is also genuinely named (`pg_proc.proargnames` is
set) and defaulted, so the slice is **oracle-checkable from day one** (postgres:18) rather than
a jed-only divergence — the reason it was chosen over naming an existing built-in like `round`,
whose PG parameters are nameless (naming them would have been a documented §1/§7 divergence).

**`secs` is `f64` (`double precision`), its true PG type** — available since the float
slice ([float.md](float.md)). `years…mins` are the `integer` family; `secs` is `float`. The
value folds into the interval **exactly**: `years/months → months` field (×12), `weeks/days →
days` field (×7), `hours/mins/secs → micros`, grouped `(((hours*60)+mins)*60)*10⁶ +
round(secs*10⁶)` as PG does. The one float step — `secs*10⁶` then a half-away-from-zero round
to an integer — is a single correctly-rounded multiply plus a deterministic round, so the
result is **in-contract** (byte-identical cross-core, compared exactly — *not* an `R`-exempt
float render; the float appears only as an input deterministically folded into an exact
interval). The float→int micro-rounding is jed's one engine-wide mode (half away from zero,
[float.md](float.md) §6) where PG uses `rint` (half-to-even); they can differ only at an exact
half-microsecond tie, which realistic `secs` never hit (the corpus uses exactly-representable
values, so it stays oracle-positive). An `i32` month/day or `i64` micros overflow traps
**`22008`** (`datetime_field_overflow`, *"interval out of range"*), exactly PG — the constructor
uses the same checked arithmetic in every core (Rust `checked_*`, Go `mulAdd`/`mul64`, TS
bigint with per-step i64 checks).

**The data — `arg_names` + `arg_defaults` (catalog).** Two **optional** fields were added to
the scalar-function (`[[operator]]`) mold ([../functions/catalog.toml](../functions/catalog.toml)):

- `arg_names` — one parameter name per position (length == arity). **Absent ⇒ the function has
  no parameter names ⇒ named notation on it is `42883`** (PG's behavior for `abs`/`round`/the
  aggregates, which simply omit the field — so every pre-existing row is unchanged and
  positional-only).
- `arg_defaults` — default literals for the **trailing** parameters (length ≤ arity; a default
  may occupy only a trailing slot, like PG): an integer, `true` / `false`, or a quoted string
  (`'{}'`, `'use_json_null'`), read by its parameter's type. An omitted trailing argument is
  filled with its default at resolve, and the default literal **adapts to its slot's family**
  (so `make_interval`'s `"0"` becomes `f64 0.0` for `secs`, `i64 0` elsewhere).

Both are codegen'd into the per-core descriptor table (`OperatorDesc`) as data (CLAUDE.md §5) —
the resolver **reads** the names/defaults rather than re-hardcoding them. `verify.rb` checks the
shapes (length, no duplicate names, trailing-only defaults, the default literal forms) and a
**cross-overload consistency** rule: a parameter name maps to one position across all overloads
of a function, so named→slot resolution is well-defined independent of which arity overload
matches (`make_interval` is single-signature, so this is trivially satisfied today; the rule
guards future named overloads).

**Resolution — normalize-then-dispatch.** A shared per-core `normalize_named_args` step runs
*before* the ordinary family dispatch. Given the call's positional + named arguments and the
catalog row, it builds the positional argument vector of length `arity`: positional args fill
their index in order; each named arg is placed at its `arg_names` index (matched byte-exactly on the folded name;
unknown name `42883`,
duplicate / collision `42601`); every still-empty trailing slot is filled from `arg_defaults`,
and a still-empty *non*-defaulted slot means no overload matches (`42883`). Each resolved
argument is then resolved **with its declared family as the expected-type hint** — this is what
lets a bare numeric literal adapt to the `f64` `secs` slot (reusing the existing float
literal-adaptation path, [float.md](float.md) §4), so `make_interval(secs => 1.5)`
and `make_interval(secs => 2)` work like PG instead of erroring as a family mismatch. Fully
positional calls take a fast path identical to before (no names, no behavior change). The
feature is **resolution-only**: the executor, the type system, and the **cost** are untouched —
a named call charges exactly what its positional twin does (one `operator_eval` + the
arguments' own costs), asserted in the corpus (`# cost:`).

**The siblings — `make_timestamp` / `make_timestamptz` (landed).** The timestamp constructors
reuse this exact mold — every parameter **named** (`year`, `month`, `mday`, `hour`, `min`, `sec`),
the `sec` slot `f64` (the float family, folded to micros by the same correctly-rounded multiply +
half-away round, in-contract) — but **none defaulted**: all fields are required (a missing one is
`42883`, no overload), unlike `make_interval`'s all-defaulted seven. They are catalog rows with
`arg_names` but no `arg_defaults`, resolved by the shared `normalize_named_args` + a dedicated
`make_timestamp` resolver (the `make_interval` precedent). A negative `year` is **BC**; field
validation traps `22008` (year magnitude `1..999999` — no year zero, matching the timestamp
parser; `month` 1..12; `day` valid for the month; and the assembled time of day not past 24:00:00,
so `hour = 24` / `sec = 60` are accepted within a day, exactly PG's `make_timestamp_internal`).
`make_timestamptz` is **overloaded on arity**: the 6-arg form interprets the assembled wall clock in
the **session** zone, the 7-arg form in an explicit `timezone` text (an unrecognized zone is
`22023`); both charge one `timezone` unit beyond the call's `operator_eval`, like `AT TIME ZONE`.
The explicit `timezone` text is read as PostgreSQL's `parse_sane_timezone` reads it — **not** as
`AT TIME ZONE` reads its zone: a sign-led string is first an ISO numeric offset with the
**timestamp-literal sign** (`'+05:30'` is UTC+5:30, east-positive — the opposite of `AT TIME ZONE
'+05:30'`'s POSIX west-positive reading), in the forms `±HH`, `±HH:MM[:SS]` and the run-together
`±HHMM`, bounded by PG's `MAX_TZDISP_HOUR` (`±15:59:59`; beyond is `22023` "numeric time zone … out
of range"); a leading digit is `22023` "invalid input syntax for type numeric time zone"; anything
else resolves as a zone name (case-insensitively, [timezones.md §3.2](timezones.md)), `22023` when
unknown. So `make_timestamptz(2024, 1, 1, 0, 0, 0, '+05:30')` is `2023-12-31 18:30:00+00`.
The 6-arg form's session-zone dependence makes it `stable` (PG's class); `make_timestamp` is
`immutable`. (`make_timestamptz`'s overload-on-arity is the first time `normalize_named_args` runs
against an arity-selected catalog row — the 7th positional argument or a named `timezone` selects
the 7-arg overload.)

**`make_date` (landed).** The date constructor completes the family: three **named** integer
parameters (PG's exact `year`/`month`/`day`), none defaulted, the same shared resolver. A negative
`year` is BC; year zero / a bad month / a bad day-for-month / a day count beyond the finite i32
window traps `22008`. Built on the same `days_from_civil` core as the date literal
([date.md §6](date.md)); `immutable` — legal in an index expression.

**`make_time` (landed).** The time-of-day constructor takes PostgreSQL's named `hour`/`min`
(integers) and `sec` (`f64`), none defaulted, through the same shared resolver. `sec` folds to
microseconds exactly as `make_timestamp`'s does; an hour outside `0 … 24`, a minute outside `0 … 59`,
a second outside `0 … 60`, or a total past `24:00:00` traps `22008` ([time.md §8](time.md));
`immutable`.

**The jsonb path mutators.** In Go, TypeScript and Rust, `jsonb_set`, `jsonb_set_lax` and `jsonb_insert` are catalog
rows: a `"text[]"` container slot, PostgreSQL's parameter names and typed defaults (`true`, `false`,
`'use_json_null'`), as are `json_object` / `jsonb_object` and the scalar jsonpath functions (`'{}'`,
`false`) ([builtin-registration.md §7](builtin-registration.md) step 6c item 4). Every other
hand-resolved function still rejects named notation (`42883`).

**Deferred (sequenced follow-ons).** General DEFAULT values for *arbitrary* (non-integer)
literals and user-defined functions are not built (jed has no UDFs; built-ins use overloads or
`make_interval`-style 0-defaults). A host function may declare parameter names, constant defaults of
any type for its trailing parameters, and a `VARIADIC` parameter, matched by the same rules
([extensibility.md §4.2.7](extensibility.md)). **`VARIADIC`** was blocked
on the `array` type; that has since landed (array.md), so `VARIADIC` **landed** as **AF6** in the
array function surface ([array-functions.md §12](array-functions.md)) — a `VARIADIC` keyword before a
call's final argument plus variadic overload resolution, spent on the engine's first VARIADIC
built-ins `num_nulls`/`num_nonnulls` (a parameter marked `variadic` accepts either a spread of trailing
arguments or a single array via the keyword).

## 12. UUID functions — extractors now, generators on the entropy+clock seam

PostgreSQL's UUID functions split cleanly along jed's determinism contract
([determinism.md](determinism.md) §1), and that split is the build order:

- **Pure extractors (landed):** `uuid_extract_version(uuid) → i16` and
  `uuid_extract_timestamp(uuid) → timestamptz` are deterministic functions of their input
  bits — immutable, fully in-contract, oracle-checked against PostgreSQL 18. They reuse the §9
  scalar-function mold (`[[operator]]`, `kind = "function"`), one row each.
- **Generators (the seam slice):** `uuidv4()` (random; PostgreSQL's `gen_random_uuid()` is an alias) and `uuidv7([shift interval])`
  (wall-clock + random) are **volatile** — they read entropy and the clock, the class-**B**
  case (determinism.md §5). They land on a host-injected **random + clock seam** — two functions
  the host supplies ([entropy.md](entropy.md)) — so they stay *deterministic given the seam
  functions*: tests inject the engine's provided deterministic source + a fixed clock for exact
  cross-core assertions; production's default draws from the OS CSPRNG **per value** (unpredictable)
  + the wall clock.

**The extractors' semantics** (byte 0 is the most-significant of the 16 raw bytes):

- Both **gate on the RFC 4122 variant** — the value is RFC 4122 iff `(byte8 & 0xC0) == 0x80`.
  A non-RFC variant (Microsoft GUIDs `11`, the legacy NCS variant `0`, the all-zero nil UUID)
  makes **both** functions return NULL. NULL input propagates (the `null = "propagates"` rule).
- `uuid_extract_version` returns the version nibble — the high nibble of byte 6, `0..15` — as
  `i16`, for an RFC value.
- `uuid_extract_timestamp` returns the embedded instant as `timestamptz`, for **version 1 and
  7 only**, NULL for every other version. This matches PG 18, which extracts from v1/v7 only —
  **v6 returns NULL there**, a deliberate match to the pinned oracle, not a divergence (a later
  PG may extend the set; jed tracks `REL_18`). v7 reads the first 6 bytes as a 48-bit big-endian
  Unix-millisecond count (`micros = ms * 1000`). v1 reassembles the 60-bit Gregorian 100-ns
  count from time_low/time_mid/time_hi (the version nibble masked off), subtracts the 1582→1970
  epoch offset (`122192928000000000` 100-ns ticks), and **truncates** to microseconds (`/10`,
  toward zero — PG drops the sub-microsecond remainder).

The bit work lives in a small per-core `uuid` module (`uuid.rs`/`uuid.go`/`uuid.ts`), kept
separate from value.rs's text rendering/parsing; the resolver/eval wire it like any scalar
function. Cost is the uniform one `operator_eval` per call.

**The `volatility` field** (catalog schema_version 2) is required on every operator/function row:
`immutable | stable | volatile`. The resolved ordinary scalar overload uses it for persisted-index
admission. Specialized datetime syntax refines effects using resolved types and explicit arguments;
[index-dependencies.md](index-dependencies.md) defines these compositional rules. Future folding/CSE
must respect the same effects. Adding a catalog row without volatility fails verification.

Three niladic `timestamptz` functions on the host-injected **clock seam**
([entropy.md](entropy.md) §5; the seam's micros are exactly timestamptz's internal representation,
so the value passes straight through). They are oracle-*incompatible* by nature (PG's wall clock
differs), so they are NOT oracle-imported; the corpus pins them under an injected clock
(`suites/expr/clock_functions.test`).

- **`now()`** — **STABLE**. Reads the **transaction clock** ([entropy.md](entropy.md) §1, §5): the
  seam is read **once per transaction**, on the transaction's first clock read, and reused for every
  row and statement, so a transaction's time cannot vary between rows, blocks, subqueries,
  set-operation arms or statements. This is PG's `now()` = `transaction_timestamp()`
  (`suites/expr/transaction_clock.test`; `suites/expr/statement_clock.test` for one statement). Rendered UTC with
  the `+00` suffix (jed's timestamptz rendering — a documented PG divergence vs. session-tz display).
- **`current_timestamp`** — the SQL-standard **bare keyword** (no parens), reserved like the
  `true`/`false`/`null` value literals. Pure **parser sugar**: it desugars to a `now()` call node, so
  resolution / execution / cost / volatility / the default `now` column label are all shared. (No
  catalog entry, resolver branch, or executor path of its own.) The precision form
  `current_timestamp(p)` desugars to `CAST(now() AS timestamptz(p))` — the cast's rounding, with
  its default label `current_timestamp`, as PostgreSQL's.
- **`clock_timestamp()`** — **VOLATILE**. Reads the seam on **every** call (`StmtRng.clock_now_micros`,
  a fresh read that never uses a cache, though it resolves the transaction clock when that is still
  unresolved — entropy.md §1), so it may advance within a statement.
  The reads follow expression-evaluation order. Tested with an injected **advancing** clock
  (the `# clock_advance: start,step` directive, [entropy.md](entropy.md) §6) so the per-call advance
  is deterministic and distinguishable from `now()` cross-core.
- **`current_date`** — the fourth clock reader, returning **`date`**: the transaction clock's day in
  the **session zone** — the `'today'` clock-relative literal as a function ([date.md §6](date.md)).
  **STABLE**, sharing `now()`'s once-per-transaction clock read, plus one `timezone` unit for the
  zone decomposition. Unlike `current_timestamp` it desugars to its **own** catalog function
  (`current_date()`, default label `current_date`), so the explicit call spelling also resolves —
  where PG rejects it as a syntax error (a documented jed-lenient divergence). Un-indexable
  (`42P17`), like every clock reader.
- **`localtimestamp`** / **`localtime`** — the SQL-standard bare keywords returning the transaction clock
  read in the **session zone** as a **`timestamp`** / **`time`** ([time.md §8](time.md)). Like
  `current_date` each desugars to its own catalog function (`localtimestamp()` / `localtime()`, the
  explicit call spellings also resolving), **STABLE**, sharing `now()`'s once-per-transaction clock
  read plus one `timezone` unit. The precision forms `localtimestamp(p)` / `localtime(p)` are a cast to
  `timestamp(p)` / `time(p)` around the call. `current_time` (any form) is `0A000`: it returns the
  unsupported `time with time zone`.

Each charges the uniform one `operator_eval` per call (independent of the clock value; the
session-zone decomposers add their `timezone` unit). The clock reads are class-**B**
determinism-ledger entries (`now-clock`, `clock-timestamp-clock`, `date-clock-literal`); the
session-zone readers `current_date` / `localtimestamp` / `localtime` read the same transaction clock.

## 13. Purity — the built-in surface is safe for untrusted queries

Untrusted SQL is safe to run (CLAUDE.md §13), and this catalog is one of the three pillars
that guarantee it: **the engine provides no built-in that can do bad things.** Every entry
here is **pure and side-effect-free** — it is a total (or NULL-/error-returning) mapping from
input values to an output value, and it touches **nothing else**:

- **No host reach.** No built-in reads or writes the filesystem (no `pg_read_file` /
  `lo_import` / `COPY … TO/FROM` analogue), opens a socket, spawns a process, reads the
  environment, or otherwise escapes the engine. The query surface is curated; an escape hatch
  is **never added**, not merely gated.
- **No hidden state, with one curated exception.** A built-in does not mutate engine state
  outside the value it returns — so evaluation order among side-effect-free nodes is unobservable
  (which is also what lets the planner reorder freely). The **lone exception** is the sequence
  generators `nextval`/`setval` (§14, [sequences.md](sequences.md)), which mutate **in-database
  sequence state** — never host state. They remain untrusted-safe by the §13 criteria: the mutation
  is deterministic (transactional, no seam — sequences.md §5), cost-bounded (the `sequence_advance`
  unit + `max_cost`), and gated to the write path (`25006` on a read-only handle), exactly like the
  `INSERT`/`UPDATE` mutations a query surface already exposes. A query that calls `nextval` advances a
  counter inside the database it is querying; it cannot reach outside it. So "side-effect-free" is
  the rule for *value* functions; the sequence generators are *mutation* functions, curated and
  bounded, not an escape hatch.
- **No unsanctioned nondeterminism.** The **only** window onto the outside world is the
  host-injected **entropy/clock seam** (§12, [entropy.md](entropy.md)): `uuidv4`/`uuidv7` read
  entropy, `now()`/`clock_timestamp()` read the clock, and **nothing else** does. These are
  deterministic-given-the-seam (class-A/B determinism-ledger entries,
  [determinism.md](determinism.md)) and read *only* entropy + the clock — never arbitrary host
  state. There is no general clock/random/locale/PID/host-info built-in beyond them.

This makes purity a **standing rule on catalog growth**, alongside the §8 growth rule and the
§1 "stay descriptive" rule: a proposed function that performs I/O, reaches the host, or
introduces nondeterminism outside the seam **does not belong in the built-in set**. The rule
binds *built-ins only*. **Host/application-supplied functions are explicitly out of scope** —
the engine cannot know what host code does, so a host that registers a function and exposes it
to untrusted queries owns that risk (CLAUDE.md §13); the meter's only structural defense is
the host-function cost contract ([cost.md](cost.md) §6).

This guarantee is pinned as a **conformance regression gate** —
[../conformance/suites/resource/no_escape_hatch.test](../conformance/suites/resource/no_escape_hatch.test),
gated by the `resource.pure_builtins` capability — asserting that the classic PostgreSQL escape
hatches stay absent: a host-reaching function call (`pg_read_file`, `lo_import`, `pg_sleep`,
`current_setting`, `dblink`, `random`, …) is `42883` (undefined_function) and a host-reaching
statement (`COPY … TO/FROM`, `CREATE FUNCTION`, `DO`, `LOAD`, `CREATE EXTENSION`, `SET`, …) is
`42601` (syntax_error). Because the surface is curated (an escape hatch is *never added*), the test
is a tripwire: introducing any of them flips exactly one line from error to ok. It is jed-specific
(PG provides these), so it is not oracle-checked.

**SQL-bodied routines — deferred (decided 2026-10-24).** Two features whose bodies would be plain
SQL are deliberately not planned: `CREATE FUNCTION … LANGUAGE sql` (PostgreSQL's SQL-language
functions) and triggers (`CREATE TRIGGER`, whether SQLite-style with a SQL statement body or
PostgreSQL-style calling a trigger function). Neither is excluded on purity grounds — a SQL body
can only use this pure surface, so neither would break the guarantee above — but neither has a
user asking for it, and each is a large surface: a new persisted catalog object (the
[views.md](views.md) machinery of stored text, dependencies, rename rewriting, and `XX003`),
definer/invoker authorization in the session envelope ([session.md](session.md)), a bounded
recursion depth, and cost identity across cores. Triggers additionally need a specified firing
order and interact with foreign-key actions, `ON CONFLICT`, writable `WITH`, and `RETURNING`, and
SQLite-style triggers have no PostgreSQL counterpart for the oracle to check. So `CREATE FUNCTION`
and `CREATE TRIGGER` stay syntax errors (`42601`), and what depends on triggers stays out too:
`ALTER TABLE … {ENABLE|DISABLE} TRIGGER` ([alter.md](alter.md) §6), `INSTEAD OF` writes through a
view that is not automatically updatable ([views.md](views.md) §12), and the `TRIGGER` privilege.
Reopening either feature is a new decision, which would narrow the tripwire above to reject only
non-SQL languages. [builtin-registration.md](builtin-registration.md) D12 (decided 2026-12-09;
step D12a built 2026-12-09) narrows it for one language:
`CREATE FUNCTION … LANGUAGE internal AS '<kernel>'`, which binds one of jed's engine kernels
(`int64_add`; one kernels.toml does not offer, `host = false`, is `0A000`, extensibility.md
§4.2.5) or a kernel the host registered by name, is legal DDL under `allow_ddl` (and
`allow_host_kernels` for a host kernel; corpus `ddl/create_function_jed.test`), as are `CREATE
OPERATOR`, `CREATE AGGREGATE` and `CREATE CAST … WITH FUNCTION` over such functions (step D12b,
`allow_ddl` alone; corpus `ddl/create_operator_jed.test` and its siblings; builtin-registration.md
§3.4 items 2–3 add prefix operators over any prefix symbol and `CREATE AGGREGATE`'s `name(*)`,
non-strict and stable functions, moving-aggregate attributes and `COMBINEFUNC`, format v78,
`ddl/create_aggregate_extras_jed.test`; its §7 step 6c item 3 adds jed's
`CREATE AGGREGATE f(t) (KERNEL = 'k')`, an aggregate one of jed's aggregate kernels computes whole —
`sum` over a host `int64`-class type, `count` under another name — format v82,
`ddl/create_aggregate_kernel_jed.test`). Every other
language (`sql`, `c`, `plpgsql`), a SQL-standard body (`RETURN` / `BEGIN ATOMIC`), `DO`, `LOAD` and
`CREATE EXTENSION` stay `42601`. Host-registered functions are separate and unaffected
([extensibility.md](extensibility.md) §7).

## 14. Sequence value functions (`nextval` / `currval` / `setval` / `lastval`) — the stateful built-ins

`nextval('s')` / `currval('s')` / `setval('s', n[, b])` / `lastval()` ([sequences.md](sequences.md))
are the built-ins that (a) resolve a **text argument to a catalog object** (all but `lastval`) and
(b) reach beyond a pure value→value map — `nextval`/`setval` **mutate** the sequence counter (§13's
curated exception). All are `kind = "function"`, `result = "i64"`, `null = "propagates"`,
`volatility = "volatile"`.

- **`nextval('s')`** advances sequence `s` and returns the new i64 value (PG-exact: the first call
  returns `START`, subsequent calls add `INCREMENT`, bounded by `MIN/MAXVALUE` → `2200H` or `CYCLE`
  wrap). Because it mutates, a statement containing it runs on the **write path** (so `SELECT
  nextval('s')` commits a new snapshot) and is `25006` in a read-only transaction. The advance is
  **transactional** — it rolls back with its transaction, jed's documented divergence from PG's
  non-transactional sequences (sequences.md §5, mandated by [determinism.md §5](determinism.md)).
- **`currval('s')`** returns the value `nextval('s')`/`setval('s', n)` last produced **in this
  session** (a per-handle state read, not a snapshot read), `55000` before the first such call this
  session. It is pure-read (no write path).
- **`setval('s', n)`** sets `s`'s counter so the next `nextval` returns `n + INCREMENT`, returns `n`,
  and (like `nextval`) updates `currval`; **`setval('s', n, is_called)`** with `is_called = false`
  makes the next `nextval` return `n` and leaves `currval` untouched. A value outside `[MINVALUE,
  MAXVALUE]` is `22003`. `setval` is a write (transactional, `25006` in a read-only txn) but, unlike
  `nextval`, does **not** update `lastval` (PG; §6). Two overloads (arity 2 / arity 3), like `round`.
- **`lastval()`** returns the value the most recent `nextval` (of **any** sequence) produced in this
  session, `55000` before the first `nextval`; a pure session read (no name argument, no write path),
  unaffected by `setval`. It is the first 0-arg sequence function (the `now()` precedent).
- A missing sequence is `42P01`; a NULL argument propagates NULL. The name argument is the bare
  sequence name (the PG `'s'::regclass` form, regclass implicit).

These stay within the §13 untrusted-query guarantee: no host reach, deterministic, and cost-bounded
(`nextval`/`setval` each charge one `sequence_advance` unit, [cost.md](cost.md)).

## 15. Trap classification (`traps`, `preserves_equality`) — what the planner may move

The planner moves a predicate to where fewer or other rows reach it — into a relation's scan, into a
derived body, below a grouping or a window, into each arm of a set operation
([planner.md](planner.md) §3.2–§3.6). There it runs on rows the written plan would never have
evaluated it on, so it must not be able to raise an error there. Whether a node can raise is a fact
about its kernel, so it is catalog data, not planner code:

- **`traps`** (optional boolean, absent ⇒ `true`). `traps = false` asserts that the kernel raises no
  error for **any** argument values of **any** overload: it is a total function of its arguments
  (or NULL), it is `immutable`, and it reads nothing but its arguments and the handle's immutable
  Environment data (the casing tables `lower`/`upper` consult). The cost meter's aborts (`54P01`,
  `54P02`) and the query-memory account's are not traps: they are guardrails whose firing point the
  selected plan defines (planner.md §3). A kernel that reserves against the scalar allowance (an
  amplifier, [cost.md](cost.md) §8.1, `54P04`) does trap. Absent is the conservative default; a row
  is marked only after its kernel has been read in every core.
- **`preserves_equality`** (required boolean when `traps = false`). `true` asserts that equal
  arguments give equal results, so a predicate over the result gives one answer for every row in an
  equality class — what moving below `DISTINCT`, a grouping, a window partition, or a set
  operation's row match needs (planner.md §3.2). `false` marks a kernel that can separate equal
  values; `decimal` and the floats have them (`1.5 = 1.50`, `-0 = 0`).

Both fields are **name-level**, like `cost` (§8): every overload sharing a function name must agree,
because the planner looks them up by the call's name. `verify.rb` also requires `traps = false` rows
to declare no `errors` and to be `immutable`. The classified functions are the text functions whose
kernels cannot fail — `length`, `char_length`, `character_length`, `octet_length`, `bit_length`,
`lower`, `upper`, `btrim`, `ltrim`, `rtrim`, `reverse`, `strpos`, `position`, `starts_with`, `ascii`,
`initcap`, `md5` — all `preserves_equality = true` (text and bytea equality is byte identity, and
equal ranges have equal bounds) except `octet_length`, whose `bpchar` row counts the padding that
`bpchar` equality ignores (`'a'::bpchar = 'a  '::bpchar`, [bpchar.md](bpchar.md) §7) — and the
remaining total kernels: `left`, `right`, `to_hex`, `sha224`, `sha256`, `sha384`, `sha512`, `sign`,
`min_scale`, `trim_scale`, `uuid_extract_version`, `uuid_extract_timestamp`, and `pi` (all
`preserves_equality = true`: `sign` and `trim_scale` of equal decimals agree), and `scale`
(`preserves_equality = false`: `scale(1.5) = 1`, `scale(1.50) = 2`). Still unclassified, on purpose:
the transcendental float functions (native libm, a determinism exemption) and `trunc`, the json
functions (a json argument is parsed on demand), and the array and range functions (other node
kinds). The amplifiers (`replace`, `repeat`, the pads), the growth kernels,
and everything that can raise stay unclassified.

Operator rows carry three more planner facts, PostgreSQL's `pg_operator` columns
([builtin-registration.md §3.3 items 5, 6](builtin-registration.md)): **`commutator`** (the symbol
of the operator over the reversed families with `a OP b = b COM a`), **`negator`** (the symbol of
the boolean operator over the same families with `NOT (a OP b) = a NEG b` for non-NULL operands)
and **`selectivity`** (`match`, `matching` or the default `opaque`, the estimator.md §4 class of a
predicate `a OP b`). The comparison flip and negation, the GIN array strategies and the GiST range
strategies read the first two; the estimator reads the third. `verify.rb` checks that each
commutator row exists over the reversed families and names the row back, that a negator is boolean,
not the operator itself, and names it back, that only a boolean operator has a class, and that the
facts agree across a symbol's rows. The comparison operators, `@>`/`<@`, `&&`, `<<`/`>>` and `-|-`
declare PostgreSQL's pairs; `LIKE`, `ILIKE`, `~` and `~*` are `match`.

Casts carry the same two fields in [../types/casts.toml](../types/casts.toml), per `(from, to)` row:
the integer widenings, integer → `decimal` / `f32` / `f64`, `f32` → `f64`, `boolean` ↔ `i32`, and
integer / `boolean` / `uuid` / `timestamp` / `date` → `text` are `traps = false, preserves_equality =
true`; `decimal` / `f32` / `f64` / `interval` → `text` are `traps = false, preserves_equality = false`
(`'1 day' = '24 hours'` as intervals, but they render differently). A cast row with an
`on_overflow` trap is never `traps = false`. The codegen emits the classified functions and casts
into each core's descriptor tables (`operators.*`). Unclassified casts (narrowing, text parsing, the
other datetime casts, `timestamptz` → `text` in the session zone) keep their traps.

`traps` is a conjunct-movement fact only. Constant folding reads `volatility` instead: an
`immutable` call of constants folds whether or not it may trap, and one whose evaluation raises is
left as written ([planner.md](planner.md) §3.7, [builtin-registration.md](builtin-registration.md)
D7). A host function, operator or registered cast declares the same two facts on its function
(extensibility.md §4.2), with the same defaults, and the planner reads them as it reads these rows.
An engine kernel ([../functions/kernels.toml](../functions/kernels.toml), extensibility.md §4.2.5)
records the facts of the built-in row it computes — verify.rb checks they agree — and a host
function naming it has exactly those facts (a declared fact that differs is `22023`).

Beyond the classification, one predicate is proven safe at plan time from a literal operand: a LIKE
whose pattern has no unpaired trailing escape (planner.md §3.5), read through the custom-plan frame
when the pattern is a parameter.
