# Array function / operator surface — design

> The array **function/operator surface** — `array_length`/`cardinality`/`unnest`/`||`/`@>`/
> `&&`/… — and the **polymorphic `anyarray`/`anyelement` resolution** that the whole surface
> needs. This is the deferred `0A000` follow-on listed in [array.md §12](array.md) and
> [TODO.md](../../TODO.md). The array **type** (`T[]`: codec, comparison, subscript, slices,
> multidim) landed in array.md S0–S5; this doc is the **function layer over that type**. The
> catalog is authoritative ([../functions/catalog.toml](../functions/catalog.toml)); this doc is
> the *why*. PostgreSQL semantics are the default (CLAUDE.md §1), pinned against the live
> `postgres:18` oracle — several array-function NULL/shape rules are subtle (§3) and must be
> oracle-checked, not guessed.
>
> **Status: AF1 + AF2 + AF3 + AF4 + AF5 + AF6 + AF7 landed — the surface is complete, scalar and
> composite element types alike.** AF1 — the
> **polymorphic resolution machinery** (§2) plus the *scalar-function-shaped* surface: introspection
> (`array_ndims`, `array_length`, `array_lower`, `array_upper`, `cardinality`, `array_dims`) and builders
> (`array_append`, `array_prepend`, `array_cat`). AF2 (§8) — the **`||` concatenation operator** and the
> **search/edit functions** (`array_remove`, `array_replace`, `array_position`, `array_positions`). AF3
> (§9) — the **`unnest(anyarray)` set-returning function**, the engine's second FROM-clause SRF: it
> expands an array into one row per element at the bound element type. AF4 (§10) — the
> **containment/overlap operators** `@>` (contains), `<@` (contained by), `&&` (overlaps), three
> polymorphic `anyarray <op> anyarray → boolean` operators. AF5 (§11) — the **`ANY`/`ALL`/`SOME`
> quantified array comparisons** (`x = ANY(arr)`, `x op ALL(arr)`), the array spelling of `IN`/its
> universal dual, three-valued over the array's elements. AF6 (§12) — the **`VARIADIC` call syntax +
> variadic overload resolution**, spent on the engine's first VARIADIC built-ins
> `num_nulls`/`num_nonnulls`. All six are implemented across all three cores, oracle-checked
> (`suites/expr/array_functions.test`, `suites/expr/array_concat_search.test`, `suites/query/unnest.test`,
> `suites/expr/array_containment.test`, `suites/expr/array_quantified.test`, `suites/expr/array_variadic.test`),
> capabilities `func.array` + `func.unnest` + `func.array_containment` + `func.array_quantified` +
> `func.variadic`. AF7 (§13) — the same surface (plus `unnest(composite[])`) over a **composite
> element type**: most of it already worked by construction (the polymorphic resolution unifies a
> composite element, and the comparison kernels route through the composite *total order*); the two
> pieces that needed code are `unnest`'s composite output column and the `ANY`/`ALL` per-element
> compare. Capability `func.array_composite`, oracle-checked
> (`suites/query/unnest_composite.test`, `suites/expr/array_composite_functions.test`). §14 — the
> **`width_bucket(operand, thresholds)`** array-threshold variant, a binary search over a sorted
> thresholds array (`suites/expr/width_bucket_array.test`, oracle-checked). §2.1 — the
> **`anycompatible` widening** of the builders, the search/edit functions, and `||`: their element
> type is the common type of the arguments, not one exact type (`suites/expr/array_compatible.test`,
> capability `func.array_compatible`, oracle-checked). §15 — the **array ↔ text conversions**
> `array_to_string` / `string_to_array` (`suites/expr/array_text_conversion.test`, oracle-checked).

## 1. Why a new layer

The array *type* is a finished structural type — `Type::Array(Box<Type>)`, a compact value
codec, btree-NULL comparison, subscripting and slices ([array.md](array.md)). What it lacks is
the **function surface** every real array workload needs: introspect a value's shape
(`array_length`), grow it (`array_append`, `||`), search it (`@>`, `array_position`), and explode
it into rows (`unnest`). PostgreSQL exposes ~30 array functions plus the `||`/`@>`/`<@`/`&&`
operators and the `= ANY(array)` / `op ALL(array)` quantifiers.

The thing standing between jed and all of that is **polymorphism**. Every one of these functions
is declared in PostgreSQL over the pseudo-types `anyarray`/`anyelement`: `array_append(anyarray,
anyelement) → anyarray`, `unnest(anyarray) → setof anyelement`. jed's catalog resolution
([functions.md §4](functions.md)) is **exact-family-match** — a slot names a concrete `family`
from [../types/scalars.toml](../types/scalars.toml) (`integer`, `text`, …) and an argument matches
iff its family equals the slot. Arrays are not a `family` (they are a *structural* type whose
identity is "array of E"), so the catalog cannot even *name* an array-accepting function, let
alone tie a result type to an argument's element type. **AF1 builds that missing machinery** and
then spends it on the simplest, highest-value functions; the rest reuse it.

## 2. Polymorphic resolution — `anyarray` / `anyelement`

Two new **pseudo-families** are admissible in a `[[operator]]` row's `arg_families`, and two new
reserved `result` codes:

| token | as `arg_families` slot | as `result` |
|---|---|---|
| `anyarray` | matches any **array** argument; binds `ELEM := its element type` | the bound array type `ELEM[]` |
| `anyelement` | matches any argument; binds/checks `ELEM := its type` | the bound element type `ELEM` |

These are **not** real families — they are deliberately **absent from scalars.toml** (they are
not storable types, have no id, no codec). They are *catalog contract tokens* interpreted by the
**hand-written resolver** per core (CLAUDE.md §5 — the dispatch is hand-written, only the registry
data is shared). `verify.rb` admits them in `arg_families`/`result` as a small allowlist and
otherwise leaves them alone.

**The unification algorithm** (one shared shape, hand-written in each core's
`lookup_scalar_overload`). For a candidate overload whose `arg_families` contains a polymorphic
slot, against the call's resolved argument types `arg_tys`:

1. `elem := None` (the type variable `ELEM`).
2. **Pass A — `anyarray` slots.** For each slot `i` that is `anyarray`: if `arg_tys[i]` is an
   array type `E[]`, `unify(elem, E)`; if it is the `NULL` type (a bare untyped `NULL`), defer
   (contributes no binding); otherwise this overload **does not match**.
3. **Pass B — `anyelement` slots.** For each slot `i` that is `anyelement`: if `arg_tys[i]` is
   `NULL`, defer; else `unify(elem, arg_tys[i])`. (Two passes because `anyelement` can appear
   *before* its binding `anyarray` — `array_prepend(anyelement, anyarray)`.)
4. **Pass C — concrete slots.** Every non-polymorphic slot matches by the existing
   `family_matches` (e.g. `array_length`'s second `integer` slot).
5. `unify(elem, X)`: if `elem` is unbound, set it to `X`; if already bound, require structural
   type equality (`i32 == i32`, `text == text`, composite by catalog ref) — a conflict
   (`array_cat(i32[], text[])`) makes the overload **not match**.

If no overload matches, the call is `42883 undefined_function` (jed is strict — no implicit
inter-family coercion, exactly as elsewhere; PG agrees here, e.g. `array_cat(int[], text[])` is
`42883`). The matched overload's `result` is then computed from the binding: `anyarray →
Array(elem)`, `anyelement → elem`. If `elem` is still unbound at this point — every polymorphic
argument was an untyped `NULL` or `$N` — an `anycompatible` family binds `ELEM := text`, as
PostgreSQL's common-type rule does for all-unknown inputs (`array_append(NULL, NULL)` is a `text[]`
holding one NULL), and a strict `anyarray` family cannot determine its type: **`42804`**
(`array_ndims(NULL)`, `array_length($1, 1)`), PostgreSQL's code and message
([functions.md](functions.md) §9.1).

A bare untyped `NULL` argument, once the overload is chosen, is **coerced to the resolved
polymorphic type** (its `NULL` value carries the bound element/array type forward), so
`array_append(xs, NULL)` appends a typed-NULL element.

**Literal adaptation (two-pass resolution).** An undecorated integer literal has PostgreSQL's
type, `i32` if it fits, else `i64`, else `decimal` ([types.md](types.md) §6). A literal element
still adapts to a wider or float element type, in two passes: pass 1 resolves the arguments with
no hint to discover the array's element type; if that element is a scalar, pass 2
**re-resolves the polymorphic-slot arguments with it as the expected-type hint**, so a bare
literal element (or the elements of an untyped `ARRAY[…]` constructor argument) widens to an
`i64` or float element, as PostgreSQL's implicit cast of the constant would. A literal never
narrows: `array_append(i64[], 40)` lands on `i64`, `array_append(i32[], 40)` on `i32`, and
`array_append(i32[], 5000000000)` unifies `i32[]` with the `i64` literal to `i64[]` (the
`anycompatible` widening, §2.1), as in PostgreSQL. The hint is the element type of the **first**
`anyarray` argument; the concrete `integer` dimension slot of `array_length`/`lower`/`upper` keeps
its pass-1 resolution. (The `ARRAY[…]` constructor threads its `ctx` down to its elements.)

**Result-type plumbing.** `lookup_scalar_overload` now returns the matched descriptor **and the
bound `elem`**; `scalar_result_type` gains the two reserved codes and consults `elem`. This is the
one structural change to the resolution path; everything downstream (the per-row evaluator, the
`# types:` contract, cost) is unchanged.

### 2.1 `anycompatiblearray` / `anycompatible` — the widening slots

PostgreSQL (13+) declares most of this surface not over `anyarray`/`anyelement` but over their
widening spellings `anycompatiblearray`/`anycompatible`: `array_append`, `array_prepend`,
`array_cat`, `array_remove`, `array_replace`, `array_position` (both arities), `array_positions`,
and the three array `||` operators. (The introspectors, `unnest`, and the containment operators
`@>`/`<@`/`&&` stay strict `anyarray`; `width_bucket` is `anycompatible` too, resolved by its own
comparability rule, §14.2.) Their element type is the **common type** of the arguments, so
`i32[] || i64` is an `i64[]` and `i32[] || 2.5` a `numeric[]`, where strict unification finds no
match.

jed mirrors the declarations as data: those catalog rows use the two tokens (and the result code
`anycompatiblearray` = `ELEM[]`), exactly where PostgreSQL does. Resolution is §2 with one change in
step 5: for a compatible slot, `unify(elem, X)` widens `elem` to the **common type** of `elem` and
`X` instead of requiring equality. The common type is jed's one set-operation rule
([grammar.md](grammar.md) §25), the same function `UNION`, `VALUES`, and `CASE` fold:

- integer widths widen to the widest (`i32[] || i64` → `i64[]`);
- an integer meets `decimal` as `decimal` (`i32[] || 2.5` → `decimal[]`);
- `f32` meets `f64` as `f64`;
- an integer or `decimal` meets a float as the float (`i32[] || f64` → `f64[]`; beside `f32` alone,
  `f32`), PostgreSQL's implicit cast ([float.md](float.md) §6);
- two anonymous records of the same arity widen their integer fields
  ([composite.md](composite.md) §13) — `record(i64)[] || ROW(i32_col)`, the shape a recursive
  CTE's path column takes;
- anything else must be identical, so `i32[] || text` stays `42883`.

**Applying the widening.** An argument whose *values* must change to reach the common element type
is cast: an integer element to `decimal`, an integer or `decimal` element to a float, or an `f32`
element to `f64` through the scalar `Cast` node, an integer, `decimal` or `f32` array through the element-wise `ArrayCast` node (array.md §7). Each
charges the cast's usual cost. The other widenings — integer widths and a record's integer fields —
leave every value unchanged (every integer is one `i64`), so no cast is inserted and the cost of a
call whose arguments already agreed is unchanged. The literal-adaptation pass still runs first, so
`i32[] || 40` adapts `40` to `i32` (and `i32[] || 5000000000` is still its `22003`).

**Integers and decimals beside a float.** PostgreSQL's `anycompatible` widens an integer or
`numeric` with a float to `float8`, and so does jed's common-type rule, through the implicit cast
([float.md](float.md) §6): `i32[] || f64` is `{1,2,2.25}` (an `f64[]`, each element cast) and
`array_append(decimal[], f64)` is an `f64[]`, as in PostgreSQL. The array argument converts element
by element and charges the cast's usual cost.

## 3. AF1 functions — the scalar-function-shaped surface

All nine are ordinary `kind = "function"` rows ([functions.md §9](functions.md)): called by name,
evaluated **per row**, valid anywhere an expression is. They need **no grammar change** — the
`function_call` production already parses them — so AF1 is purely (a) the §2 machinery + (b) nine
value kernels. Every rule below is **oracle-pinned** (`postgres:18`).

| function | signature | result | NULL discipline |
|---|---|---|---|
| `array_ndims` | `(anyarray)` | `i32` | `propagates` |
| `array_length` | `(anyarray, integer)` | `i32` | `propagates` |
| `array_lower` | `(anyarray, integer)` | `i32` | `propagates` |
| `array_upper` | `(anyarray, integer)` | `i32` | `propagates` |
| `cardinality` | `(anyarray)` | `i32` | `propagates` |
| `array_dims` | `(anyarray)` | `text` | `propagates` |
| `array_append` | `(anyarray, anyelement)` | `anyarray` | `none` (non-strict) |
| `array_prepend` | `(anyelement, anyarray)` | `anyarray` | `none` (non-strict) |
| `array_cat` | `(anyarray, anyarray)` | `anyarray` | `none` (non-strict) |

### 3.1 Introspection (`array_ndims`/`length`/`lower`/`upper`/`cardinality`/`dims`)

Pure readers of the value's shape header (`ndim`/`dims`/`lbounds` — array.md §4). They
**`propagate` NULL** (a `NULL` array, or a `NULL` dimension argument, yields `NULL`), and beyond
that return `NULL` for an out-of-shape request (PG; oracle-pinned):

- `array_ndims(a)` — the dimension count; **`NULL` for the empty array `{}`** (`ndim 0`).
- `cardinality(a)` — the **total** element count (product of `dims`); **`0` for `{}`** (not
  `NULL` — the one introspector that distinguishes empty from absent).
  A reduction over a stored array may use its validated length without
  materializing the elements ([packed-leaf.md §11](packed-leaf.md)).
  NULL elements count toward the length. A NULL array remains NULL.
- `array_length(a, d)` — the length of dimension `d`; `NULL` if `a` is empty or `d ∉ [1, ndim]`
  (so `array_length('{1,2,3}', 2)` and `array_length('{1,2,3}', 0)` are `NULL`).
- `array_lower(a, d)` / `array_upper(a, d)` — dimension `d`'s lower / upper bound; `NULL` if `a`
  is empty or `d` out of range. (`('[2:4]={7,8,9}')` → `array_lower 2`, `array_upper 4`.)
- `array_dims(a) → text` — the bound spec `[l1:u1][l2:u2]…` (no trailing `=`, unlike `array_out`'s
  prefix); `NULL` for `{}`. `'{10,20,30}'` → `[1:3]`; a 2×3 value → `[1:2][1:3]`.

The dimension argument's family is **`integer`** (jed's integer family — i16/i32/i64). PG's
is strictly `int4`, so jed accepts `array_length(xs, 1::i64)` where PG raises `42883`; a **minor
documented divergence** (§5), invisible to the corpus (integer literals resolve fine). The result
is always **`i32`** (PG's `integer`), regardless of the array's element type.

### 3.2 Builders (`array_append`/`array_prepend`/`array_cat`)

These return a new array (`result = anyarray`) and are **non-strict** — the catalog `null`
discipline `none` means the resolver does **not** short-circuit a `NULL` argument; the kernel
handles `NULL` itself (PG; oracle-pinned). This is the surface's one genuinely new NULL rule:

- `array_append(a, e)`: if `a` is **`NULL` or empty**, the result is the 1-D singleton `{e}`
  (lower bound 1). Otherwise `a` must be **empty or 1-dimensional** — a multidimensional `a` is
  **`22000`** (PG *"argument must be empty or one-dimensional array"*). Otherwise the result is
  `a`'s elements followed by `e`, the lower bound **preserved** and the upper bound grown by one
  (`'[2:4]={7,8,9}'` ∥ `10` → `'[2:5]={7,8,9,10}'`). A `NULL` element `e` is appended as a real
  NULL element (`{1,2}` ∥ `NULL` → `{1,2,NULL}`). The new element's subscript must fit in an i32
  (`lb + len > 2147483647` → **`22003`**, PG's "integer out of range" — jed's "value out of range
  for type i32"), and the grown array must keep `lb + len ≤ 2147483647` (PG `ArrayCheckBounds`,
  array.md §7) — `array_append('[2147483645:2147483646]={1,2}', 3)` is **`54000`** *"array lower
  bound is too large: 2147483645"*.
- `array_prepend(e, a)`: the mirror — `e` is placed first, the lower bound **preserved**, upper
  grown by one (`array_prepend(0, '{1,2,3}')` → `'{0,1,2,3}'` lb 1; `array_prepend(6,
  '[2:4]={7,8,9}')` → `'[2:5]={6,7,8,9}'`). Multidimensional `a` → `22000`. The prepended element's
  provisional subscript `lb − 1` must fit in an i32 (`lb = -2147483648` → **`22003`**) — PG computes
  it before readjusting the lower bound back to the input's — but, as in PG, no `ArrayCheckBounds`
  runs after that readjustment, so a prepend may legitimately produce an upper bound of exactly
  `2147483647` (`array_prepend(0, '[2147483645:2147483646]={1,2}')` → `[2147483645:2147483647]=
  {0,1,2}`, oracle-pinned). Appending to that result raises `22003`. Prepending
  again would move the last subscript outside i32 and raises `54000`.
- `array_cat(a, b)`: identity-aware concatenation. `NULL`/empty acts as the identity (`a` NULL →
  `b`; `b` NULL → `a`; **both NULL → `NULL`**; `a` empty → `b`; `b` empty → `a`). Otherwise it
  concatenates along the **outer** dimension, matching PG `array_cat`'s three cases on
  `(ndims_a, ndims_b)`:
  - **equal** `N == N`: outer length = `a.dim[0] + b.dim[0]`; the **inner** dims `dims[1..]` **and
    inner lower bounds** `lbounds[1..]` must both be equal or it is **`2202E`** (PG *"cannot
    concatenate incompatible arrays"* — PG `array_cat` compares `dims` and `lbs` alike:
    `'[0:0][5:6]={{1,2}}' ∥ '[0:0][1:2]={{3,4}}'` is `2202E`); result lower bounds = `a`'s (the
    outer lower bounds may differ freely).
  - **off-by-one** `N == M+1`: the `(M)`-D operand is one outer slice of the `(N)`-D one; its dims
    **and lower bounds** must equal the other's `dims[1..]` / `lbounds[1..]` (`2202E` otherwise:
    `'[0:0][5:6]={{1,2}}' ∥ '[1:2]={3,4}'` is `2202E`, `∥ '[5:6]={3,4}'` is `[0:1][5:6]={{1,2},{3,4}}`);
    the outer length grows by one; result lower bounds = the **higher-dimensional** operand's.
  - **otherwise** (`|N−M| > 1`): `2202E`.
  - In every case the result must keep `lb + len ≤ 2147483647` on the outer dimension (PG
    `ArrayCheckBounds`, array.md §7) — else **`54000`** *"array lower bound is too large: <lb>"*.

  In every case the flattened element list is simply `a.elements ++ b.elements` (row-major,
  outer-first), so a 2×2 ∥ 1-D-of-2 appends a row.

### 3.3 Cost

No new cost units. Each AF1 call is one interior expression node → one `operator_eval`
([cost.md](cost.md), [functions.md §9](functions.md)); the per-element walk inside a kernel is
unmetered, exactly as the array constructor / subscript / comparator walks are (array.md §9). The
arguments charge their own `operator_eval`s recursively. Deterministic and cross-core-identical
(CLAUDE.md §13), asserted with `# cost:` in the corpus.

## 4. The `null = "none"` discipline

The catalog `null` field gains a fifth value, **`none`**: "the operator/function is **not**
NULL-strict; the kernel inspects NULL-ness itself and the resolver must **not** auto-return NULL
on a NULL argument." It is the data-shaped expression of the non-strict builders (§3.2). At
resolve, a function's row sets a per-node `propagate_null` flag (`true` for every existing
discipline, `false` for `none`); the per-row evaluator skips its blanket NULL short-circuit when
the flag is clear and calls the kernel with the raw (possibly NULL) argument values. `propagates`
is unchanged for the six introspectors. (This is distinct from the comparison-only `null_safe`:
`null_safe` is a *comparison* result rule; `none` says *the resolver does no NULL handling at
all*.)

## 5. Ratified decisions & deliberate PostgreSQL divergences

Default is "match PostgreSQL" (CLAUDE.md §1); each divergence is recorded here and, when its
corpus lands, in [../conformance/oracle_overrides.toml](../conformance/oracle_overrides.toml).

1. **Polymorphic resolution by unification** — jed binds one type variable `ELEM` by structural
   equality for the strict `anyarray`/`anyelement` slots, as PostgreSQL does, and rejects conflicts
   as `42883`. For PostgreSQL's widening `anycompatible*` slots it binds the common type by jed's
   set-operation rule rather than reproducing PG's full `select_common_type` lattice (§2.1); over
   the numeric types the two agree, the integer/decimal → float pair included.
2. **`anyarray`/`anyelement` are catalog tokens, not scalars** — absent from scalars.toml; the
   resolver interprets them. (Contrast a real family, which the generic `family_matches` handles.)
3. **The dimension argument is the `integer` family, not strict `int4`** — `array_length(xs,
   1::i64)` is accepted (PG: `42883`). A minor divergence following jed's existing integer-family
   permissiveness; invisible to the literal-only corpus.
4. **Non-strict builders** (`array_append`/`prepend`/`cat` `null = "none"`) — a NULL array
   argument is the identity / empty, not a propagated NULL. PG; oracle-pinned; the surface's one
   new NULL rule.
5. **`array_append`/`prepend` reject a multidimensional array `22000`**; **`array_cat` dim
   mismatch is `2202E`** — both match PG's codes exactly (PG uses the bare class-22 `22000`
   *data_exception* for the former).
6. **All-unknown polymorphic arguments follow PostgreSQL** — an `anycompatible` family resolves
   as `text` (`array_append(NULL, NULL)` is `{NULL}` of type `text[]`); a strict `anyarray` one is
   `42804` (functions.md §9.1). No longer a divergence.
7. **A bare untyped `NULL` or `$N` in a concrete slot takes the slot's family** —
   `array_length(xs, NULL)` is NULL and `array_length(xs, $1)` types `$1` `i64` (PostgreSQL: `int4`,
   the integer default differing as everywhere). No longer a divergence (functions.md §9.1).
8. **Element unification widens literals to the *first* `anyarray` argument** — the literal-adaptation
   hint (above) comes from the first array argument. The realistic shapes (`array_append(col, lit)`,
   `array_cat(col, ARRAY[…])`, `array_cat(col, col)`, `array_cat(ARRAY[…], ARRAY[…])`) all resolve
   with PostgreSQL's types: `array_cat(ARRAY[1,2], i32[]_col)` is `i32[]`, and
   `array_append(i32[], 5000000000)` widens to `i64[]`. No longer a divergence (builtin-registration.md
   §8 item 17).
9. **`||` takes the array overloads only with a typed array operand** (AF2, §8). Text `||` has since
   landed ([string-functions.md](string-functions.md) §5): with no array operand, `'a' || 'b'` is
   `'ab'` and a bare NULL with an element (`NULL || 1`) is a NULL `text`, as in PG. `1 || 2` is
   `42883`, as in PG.
10. **Search/edit comparison is IS NOT DISTINCT FROM** (AF2, §8) — `array_remove`/`array_replace`/
    `array_position`/`array_positions` match an element with NULL-safe equality (jed reuses its total
    element comparator, `value_cmp == Equal`), so a NULL target finds/removes/replaces NULL elements
    and a non-NULL target never matches a NULL element. This is PG's behavior (oracle-pinned), and
    for jed's element types (int/text/…) the total comparator and PG's per-type btree equality agree.
11. **`array_remove`/`array_position`/`array_positions` are 1-D only** (AF2, §8) — a multidimensional
    array argument is `0A000` (PG *"removing/searching … in multidimensional arrays is not
    supported"*), matching PG's code exactly. `array_replace` works on **any** dimensionality (it
    substitutes element-wise, preserving shape). The `array_position` *subscript* result and the
    optional `start` argument are in the array's own lower-bound space (so `array_position('[5:7]=
    {10,20,30}', 20)` is `6`, not `2`); a NULL `start` is `22004`, not a NULL result.

## 6. Delivery (sub-slices)

The surface lands as ordered, independently-shippable slices, each passing `mise run ci` with
oracle-checked conformance — mirroring array.md S0–S5 and composite S0–S6.

- **AF1 ✅** — the §2 polymorphic machinery + the §3 scalar-function surface (`array_ndims`,
  `array_length`, `array_lower`, `array_upper`, `cardinality`, `array_dims`, `array_append`,
  `array_prepend`, `array_cat`). No grammar change. All three cores + `func.array` capability +
  `suites/expr/array_functions.test`.
- **AF2 ✅** (§8) — the **`||` concatenation operator** (array∥array, element∥array, array∥element —
  a new operator `kind = "concat"` with precedence 37 + polymorphic operator dispatch that reuses
  the AF1 builder kernels) and the search/edit functions `array_remove`, `array_replace`,
  `array_position`, `array_positions`. One grammar change (the `||` token + a `parse_concat`
  precedence rung); all three cores + `suites/expr/array_concat_search.test`.
- **AF3 ✅** (§9) — **`unnest(anyarray)`** the set-returning function: generalizes the
  `generate_series` SRF machinery ([functions.md §10](functions.md)) to a **polymorphic element-type**
  output column and a per-element row generator. All three cores + `func.unnest` +
  `suites/query/unnest.test`. (FROM-clause position only; `LATERAL` since landed —
  [grammar.md §44](grammar.md), so `unnest` is implicitly lateral; the SELECT-list SRF and the
  `WITH ORDINALITY` form remain their own follow-ons.)
- **AF4 ✅** (§10) — the containment/overlap operators **`@>`** (contains), **`<@`** (contained by),
  **`&&`** (overlaps), as polymorphic `boolean`-result operators sharing `||`'s precedence rung.
  One grammar change (the `@>`/`<@`/`&&` tokens + the broadened `concat` rung); all three cores +
  `suites/expr/array_containment.test`.
- **AF5 ✅** (§11) — the **`ANY`/`ALL`/`SOME`** quantified comparisons (`x = ANY(arr)`,
  `x op ALL(arr)`): one grammar change (a quantifier after a `compare_op`, no new tokens — `ANY`/
  `SOME`/`ALL` are keywords), an `Expr::Quantified`/`RExpr::Quantified` node, and a 3VL fold over the
  array's flattened elements that **reuses the `IN`-list membership machinery** (`x = ANY(arr)` ≡
  `x IN (the elements)`), generalized to all five comparison operators and both quantifiers. All
  three cores + `func.array_quantified` + `suites/expr/array_quantified.test`. (Array operand only;
  the `op ANY(SELECT …)` subquery form is a separate deferred `0A000` Phase-4 item.)
- **AF6 ✅** (§12) — the **`VARIADIC` call syntax + variadic overload resolution** (the
  `make_interval`-era follow-on, [functions.md §11](functions.md), unblocked by the array type), spent
  on the engine's first VARIADIC built-ins `num_nulls`/`num_nonnulls`. One grammar change (a `VARIADIC`
  keyword before the final call argument); all three cores + `func.variadic` +
  `suites/expr/array_variadic.test`.
- **AF7 ✅** (§13) — the whole AF1–AF6 surface **over a composite element type**, plus
  **`unnest(composite[])`**. Mostly free (the polymorphic resolution already unifies a composite
  element; the comparison kernels already route through the composite total order via `value_cmp`);
  two pieces needed code — `unnest`'s composite output column and the `ANY`/`ALL` per-element
  compare. All three cores + `func.array_composite` + `suites/query/unnest_composite.test` +
  `suites/expr/array_composite_functions.test`.

## 7. Errors

| Failure | Code |
|---|---|
| No array-function/`\|\|`/`@>`/`<@`/`&&`-overload matches the argument types (incl. element-type conflict `array_cat(i32[], text[])`, a non-array where `anyarray` is required, or text/`int\|\|int` `\|\|`) | `42883` undefined_function |
| `array_append`/`array_prepend` / `array \|\| element` on a multidimensional array | `22000` data_exception |
| `array_cat` / `array \|\| array` of incompatible dimensionalities | `2202E` array_subscript_error |
| `array_remove`/`array_position`/`array_positions` on a multidimensional array (AF2) | `0A000` feature_not_supported |
| `array_position(a, e, start)` with a NULL `start` (AF2) | `22004` null_value_not_allowed |
| `unnest` of a non-array, or with the wrong arity (AF3) | `42883` undefined_function |
| `f(VARIADIC x)` where `x` is not an array (incl. a bare untyped `NULL`) (AF6) | `42804` datatype_mismatch |
| `f(…)` of a variadic built-in with too few args (spread `< arity`, e.g. `num_nulls()`) (AF6) | `42883` undefined_function |
| `x op ANY/ALL(<non-array>)` — a non-array right side (AF5) | `42809` wrong_object_type |
| `x op ANY/ALL(arr)` where `x` and the element type are not comparable (AF5) | `42883` undefined_function |
| `op ANY/ALL(SELECT …)` — the subquery quantifier form (AF5, deferred) | `0A000` feature_not_supported |
| A strict `anyarray` function whose every polymorphic arg is an untyped `NULL` or `$N` (`array_ndims(NULL)`) | `42804` datatype_mismatch |
| Polymorphic type undeterminable in an operator or SRF (a bare `unnest(NULL)`, a bare `x op ANY(NULL)` array operand) | `42P18` indeterminate_datatype |

`22000` (`data_exception`) is registered in [../errors/registry.toml](../errors/registry.toml)
(added with AF1); `22004` (`null_value_not_allowed`) was added with AF2; `0A000`, `2202E`, `42804`,
`42809`, `42883`, `42P18` already existed (`42804` `datatype_mismatch` is reused by AF6).

## 8. AF2 — the `||` operator and the search/edit functions

AF2 spends the §2 machinery on the rest of the *expression-position* array surface: the **`||`
concatenation operator** and four **search/edit functions**. Every rule is oracle-pinned
(`postgres:18`). Like AF1 the functions are ordinary `kind = "function"` rows reached through
`resolve_array_func`; the `||` operator is a new `kind = "concat"` with its own precedence and a
hand-written `resolve_concat`.

### 8.1 The `||` concatenation operator

`||` is the **operator spelling of the AF1 builders** — PostgreSQL defines it as three operator
declarations backed by `array_cat` / `array_append` / `array_prepend`, and jed does the same. It is
the surface's one grammar change:

- **Lexer** — a `||` token, one operator run ([grammar.md §4](grammar.md)); a lone `|` is
  bitwise or ([functions.md](functions.md) §2.1).
- **Precedence** — a new `parse_concat` rung between the comparison level (35) and the additive
  level (40), so `precedence = 37`. This matches PostgreSQL's "any other operator" rung: `||` binds
  **tighter than the comparisons** (`a || b = c` is `(a || b) = c`) and **looser than `+`/`-`**, and
  is **left-associative** (`a || b || c` is `(a || b) || c`). The comparison/`IN`/`BETWEEN`/`LIKE`
  operands all parse at the concat level, so `||` is available inside them.
- **AST + dispatch** — one new `BinaryOp::Concat` node; `resolve_binary` routes it to
  `resolve_concat`.

**`resolve_concat`** first routes a jsonb operand, a bytea operand, and (with no typed array operand)
a text-like operand to their own concatenations ([string-functions.md](string-functions.md) §4/§5).
What remains — a typed array operand — is overload resolution over the three anyarray `concat`
catalog rows, tried **in catalog order — `(anyarray,anyarray)` [cat], `(anyarray,anyelement)` [append], `(anyelement,anyarray)`
[prepend]** — taking the first whose slots unify (§2 `match_poly`). It:

1. resolves both operands with no hint;
2. computes the element hint from the **first operand that is an array** and re-resolves the
   **non-NULL** operands with it (so `col || 40` adapts `40` to the element type, and `col ||
   ARRAY[…]` adapts the constructor) — a **bare untyped `NULL` operand is deliberately left
   un-adapted** (see below);
3. tries the three overloads in order; the first match selects the kernel (`array_cat` /
   `array_append` / `array_prepend`, called with the operands in source order) and the result type
   (`anyarray` → `ELEM[]`). No match is `42883`.

**Cat-first ordering is load-bearing.** `match_poly` *defers* a bare untyped `NULL` in an `anyarray`
slot (it binds nothing), so `arr || NULL` and `NULL || arr` match the **cat** overload first and
become `array_cat(arr, NULL) = arr` (the NULL array is the identity) — exactly PostgreSQL. A
**typed** null element (`arr || NULL::i32`) is a concrete `anyelement`, never defers, so cat
fails and **append** is chosen → `{…,NULL}`. Leaving the bare NULL un-adapted in step 2 is what
preserves this: adapting it to a typed null would wrongly steer `arr || NULL` into append. (This is
the one place `resolve_concat` differs from `resolve_array_func`, whose overload is *fixed*, so it
adapts the bare NULL into the element slot — `array_append(arr, NULL)` is `{…,NULL}`.)

### 8.2 The search/edit functions

| function | signature | result | notes |
|---|---|---|---|
| `array_remove` | `(anyarray, anyelement)` | `anyarray` | drop every element NOT DISTINCT FROM `e`; **1-D/empty only** (multi-D `0A000`); lower bound preserved |
| `array_replace` | `(anyarray, anyelement, anyelement)` | `anyarray` | substitute every element NOT DISTINCT FROM `from` with `to`; **any dimensionality**, shape preserved |
| `array_position` | `(anyarray, anyelement [, integer])` | `i32` | first match's **subscript** (lower-bound space), else `NULL`; **1-D/empty only** (`0A000`); optional `start` subscript, NULL `start` is `22004` |
| `array_positions` | `(anyarray, anyelement)` | `i32[]` | the `i32[]` of **every** match's subscript (empty `{}` if none); **1-D/empty only** (`0A000`) |

All four are **non-strict** (`null = "none"`): a `NULL` array argument yields `NULL` (or, for
`array_position`/`array_positions`, `NULL`), but a `NULL` search/replacement element is a real
comparable value — matched with the NULL-safe comparator (§5 #10), so it finds/removes/replaces
`NULL` elements. The element is adapted to the array's element type by the same literal-adaptation
hint AF1 uses, so `array_remove(i32[]_col, 2)` adapts `2`.

`array_position`/`array_positions` return jed's `i32` / `i32[]` (PostgreSQL's `integer` /
`integer[]`) regardless of the array's element type, matching the §3.1 introspection convention.
`i32[]` is a new concrete-array `result` code (`<scalar>[]`), read by the resolver as
`Array(scalar)` and admitted by `verify.rb` as a fourth `result` form.

## 9. AF3 — the `unnest(anyarray)` set-returning function

AF3 spends the §2 machinery on the array surface's one **set-returning** function — `unnest`, which
**expands** an array into one row per element. Unlike every prior AF function (a per-row scalar
expression), `unnest` produces *rows*, so it is jed's second **SRF** after `generate_series` and
reuses that machinery wholesale ([functions.md §10](functions.md), [grammar.md §35](grammar.md)): a
FROM-clause row source that resolves to a **synthetic one-column relation**, threads through the
planner and nested-loop join unchanged, and **generates** its rows at the materialization step
instead of scanning a store. Every rule is oracle-pinned (`postgres:18`).

**The one new piece is the polymorphic output column.** `generate_series` types its column at the
*promoted integer* of its args (the `set_of_promoted` result); `unnest` types its column at the
**element type of its `anyarray` argument** — a new reserved SRF result code, **`set_of_element`**,
the SRF analogue of the `anyelement` code (§2). Resolution (hand-written per core in
`resolve_srf`/`resolveSRF`, dispatched by name like the `generate_series` branch):

1. arity is **1** — a wrong count is `42883` (the multi-array `unnest(a, b, …)` PG form is deferred).
2. resolve the single argument with **no hint** (the argument *is* the array; there is no element to
   adapt a literal toward, unlike the AF1/AF2 literal-adaptation hint). Its type must be an
   **array** `E[]` → bind `ELEM := E`, the output column type. A **non-array** (`unnest(5)`) is
   `42883` (no `anyarray` overload — exactly PG). A **bare untyped `NULL`** (`unnest(NULL)`) leaves
   `ELEM` undeterminable → **`42P18`** (the SRF keeps the older indeterminate posture — PG instead reports
   "function unnest(unknown) is not unique" because it ships several `unnest` overloads; jed has one,
   so the indeterminate case is the honest answer and is **out of the oracle corpus**). A **typed**
   NULL array (`NULL::i32[]`) resolves and yields zero rows at exec.
3. `unnest`'s `ELEM` may be a **scalar or a composite** element (AF7, §13); the synthetic column
   carries it (`i32[]` → an `i32` column, `text[]` → `text`, `addr[]` → an `addr` composite
   column). A composite output column is first-class — it renders via `record_out`, supports
   `(unnest(…)).field`, and orders/groups by the composite total order — exactly like any composite
   column. (A nested-array element is still unreachable: arrays-of-arrays do not exist, §2.)

**The generator** (`unnest_rows`/`unnestRows`) evaluates the single array argument against
the params/outer environment (implicitly `LATERAL`, exactly like `generate_series`'s args — a `$N`,
a **correlated outer column**, **and a column of an earlier sibling FROM relation**
(`FROM t CROSS JOIN unnest(t.arr) u`) are all legal, the sibling form re-evaluating once per
left-hand row — [grammar.md §44](grammar.md)), then emits one
row per element in the value's **flattened row-major element order**. The semantics fall straight
out of the array value's representation ([array.md §4](array.md)) and are oracle-pinned:

- a **NULL array** argument → **zero rows** (the SRF `empty_on_null` discipline);
- the **empty array** `{}` → **zero rows**;
- a **multidimensional** array → its elements in **row-major order** (`unnest(ARRAY[[1,2],[3,4]])` →
  `1,2,3,4`) — `unnest` flattens, it does not preserve shape;
- a **custom lower bound** is **dropped** (`unnest('[5:7]={10,20,30}')` → `10,20,30`) — `unnest`
  yields *elements*, not subscripts (contrast `array_positions`, §8.2);
- a **NULL element** of a non-NULL array is produced as a **NULL row** (`unnest(ARRAY[1,NULL,3])` →
  `1`, `NULL`, `3`).

Row order without an `ORDER BY` is **unspecified** (CLAUDE.md §8) — the conformance harness compares
the multiset (`rowsort`); PostgreSQL happens to preserve element order, and jed does too, but neither
is contractual. `unnest` composes with `WHERE` / `ORDER BY` / `LIMIT` / cross-join exactly as
`generate_series` does, and the output column follows the same **single-column function-alias rule**
(the alias, else `unnest`), unless an explicit column-alias list supplies the name
(`unnest(xs) AS u(element)` → `u.element`; [grammar.md §35](grammar.md)).

**Streaming lateral aggregation.** A full scan of one base table crossed with
`unnest` of its integer array column can pass the array's flattened values directly
to an ungrouped aggregate. The consumer accepts any combination of `COUNT(*)`,
`COUNT`, `MIN`, `MAX`, `SUM` and `AVG` of the element, with no expression, filter,
DISTINCT, aggregate ordering, window, grouping operation or other join condition.
Other inputs keep the general SRF path. The scan visits rows in storage order.
Each array supplies consecutive batches of at most 64 elements. The accumulator
uses the normal fold order and finalization, including NULL and overflow rules.
The query reserves the empty group and then the single synthetic result.
The current decoded array is transient input. No element or joined row is retained.

Check the budget at each outer row and each element batch. Charge the usual scan
work in one pass, checking overflow and decompression costs before loading
each external array ([cost.md §3](cost.md)). Charge one `generated_row`
and one `nested_pair` per element, plus normal aggregate work.
Profiles retain the scan, lateral function, nested loop and aggregate, with one
function invocation per outer row including empty and NULL arrays. Neither profiling
nor a finite limit changes eligibility. Checkpoints need no replay.

**Cost.** Each produced element charges one **`generated_row`** ([cost.md §3](cost.md)) — the same
unit `generate_series` charges, guarded so a `max_cost` ceiling aborts a runaway `unnest` (`54P01`)
**mid-generation** before the whole array materializes (CLAUDE.md §13). An SRF touches no store, so it
charges **no** `page_read` / `storage_row_read`; the array argument charges its own evaluation cost
(one `operator_eval` per `ARRAY[…]` constructor node, **zero** for a constant-folded `'{…}'::T[]`
literal) **once**, up front.

**Catalog & registry.** `unnest` is a `[[set_returning]]` row (`arg_families = ["anyarray"]`,
`arg_resolution = "none"`, `result = "set_of_element"`, `column = "unnest"`, `null =
"empty_on_null"`); `verify.rb` admits the polymorphic `anyarray` in an SRF `arg_families` slot and
the new `set_of_element` reserved result. The row is shared registry data (CLAUDE.md §5) cross-checked
into each core's `SET_RETURNING` table by `gen_catalog.rb`; the resolve/generate **dispatch** is
hand-written per core. **`unnest` over a composite-element array landed in AF7** (§13) — the
composite-typed output column. **`LATERAL` landed** ([grammar.md §44](grammar.md)): `unnest` is
implicitly lateral, so the natural "explode a column" `FROM t CROSS JOIN unnest(t.xs) u` works.
**Still deferred** (each its own follow-on, §6): the SELECT-list SRF position (`SELECT unnest(…)` is
`42883`, like `generate_series`), `WITH ORDINALITY`, and the multi-array `unnest(a, b, …)` form.

## 10. AF4 — the containment / overlap operators (`@>` / `<@` / `&&`)

AF4 spends the §2 machinery on the array surface's three **containment / overlap** operators —
PostgreSQL's `@>` (contains), `<@` (contained by), and `&&` (overlaps). Each is a polymorphic
`anyarray <op> anyarray → boolean` operator; they are the array-set predicates that pair with the
membership `= ANY(…)` quantifier (AF5). Every rule is oracle-pinned (`postgres:18`). Like `||`
(§8.1) they are a new operator **kind** (`containment`) reached through a hand-written resolver, not
a `kind = "function"` row; unlike `||` there is exactly **one overload per operator**, so there is
no overload-ordering subtlety.

### 10.1 Semantics

All three reduce both operands to their **flattened element multiset** (the array value's row-major
`elements` list — [array.md §4](array.md)) and compare with **strict element equality**:

- **`a @> b` (contains)** — `true` iff **every** element of `b` is present in `a`. The empty array
  is contained by anything (`a @> '{}'` is `true`, even `'{}' @> '{}'`), and `'{}' @> b` is `false`
  for any non-empty `b`.
- **`a <@ b` (contained by)** — exactly `b @> a` (the operands swapped).
- **`a && b` (overlaps)** — `true` iff `a` and `b` share **at least one** element. The empty array
  overlaps nothing (`a && '{}'` is `false`).

Three properties distinguish AF4 from the rest of the surface and **must** be oracle-pinned, not
guessed:

1. **Strict element equality — a NULL element matches NOTHING.** Element comparison treats a NULL as
   unequal to everything, **including another NULL** — the *opposite* of the search/edit functions'
   NOT DISTINCT FROM (§5 #10, where a NULL target finds NULL elements). So `ARRAY[1,2,NULL] @>
   ARRAY[2]` is `true` (2 is found, the NULL is irrelevant) but `ARRAY[1,2,NULL] @> ARRAY[NULL]` is
   **`false`** (the NULL in `b` is not "found" in `a`), `ARRAY[1,2,3] @> ARRAY[NULL]` is `false`, and
   `ARRAY[1,NULL] && ARRAY[NULL]` is `false`. This matches PostgreSQL's `array_contain_compare`,
   which documents the strict-comparison assumption (*"a NULL can't match anything"*) and is the one
   surprising rule here. The result is still a **definite boolean** — a NULL *element* never makes
   the operator return NULL.
2. **Any dimensionality, set semantics.** The comparison is over the flattened element list, so the
   operators work on **multidimensional** arrays (`ARRAY[[1,2],[3,4]] @> ARRAY[3]` is `true`) — there
   is **no** 1-D-only `0A000` restriction (contrast `array_remove`/`array_position`, §5 #11). Element
   **duplicates** and **custom lower bounds** are irrelevant (`ARRAY[1,2,2] @> ARRAY[2,2,2]` is
   `true`).
3. **Strict on a NULL whole-array operand.** `null = "propagates"`: a NULL array operand (the whole
   value, e.g. `NULL::i32[] @> ARRAY[1]`) yields **NULL**, the ordinary strict short-circuit. This
   is the standard evaluator behavior and needs no kernel handling — but the kernels also guard it so
   a folded NULL constant is handled uniformly.

### 10.2 Resolution

Both slots are `anyarray`, so resolution is the §2 unification specialized to a fixed shape, in a
hand-written `resolve_containment` (the AF4 analogue of `resolve_concat`):

1. resolve both operands with no hint;
2. compute the element hint from the **first operand that is an array** and re-resolve the **non-NULL**
   operands with it, so a bare `ARRAY[…]` constructor of float or text literals adapts to the
   column's element type. Both slots are strict `anyarray` (PostgreSQL's), so an **integer or decimal
   element takes no hint**: a bare `ARRAY[1]` is `i32[]` (types.md §6) whatever it faces, so
   `i32[]_col @> ARRAY[20]` and `ARRAY[20] <@ i32[]_col` resolve, and `i64[]_col @> ARRAY[20]` is
   `i64[] @> i32[]`, `42883`, as in PostgreSQL. A bare untyped `NULL` operand is left un-adapted (it
   `defer`s in the `anyarray` slot, and the result is boolean regardless);
3. the single `(anyarray, anyarray)` overload must unify the two element types: a **non-array** operand
   (`5 @> ARRAY[1]`) or an **element-type mismatch** (`i32[] @> text[]`) matches no overload and is
   **`42883`** — exactly PostgreSQL (*"operator does not exist: integer[] @> text[]"*).

The two operand orders agree (`expr/array_containment_literal_side.test`, oracle-checked): over an
`int4[]` column a bare integer constructor matches on either side, over `int2[]` or `int8[]` it
matches on neither, and `ARRAY[3] @> ARRAY[1 + 2]` is `i32[] @> i32[]`, TRUE — all as in
PostgreSQL. (Before integer literals took PostgreSQL's types, builtin-registration.md §8 item 17,
the hint made the left operand decide and a bare constructor was `i64[]`; both divergences are
gone.)

The result is **`boolean`** independent of the bound `ELEM`, so — unlike the builders (§5 #6) — an
all-untyped-`NULL` pair (`NULL @> NULL`) is **not** `42P18`: the result type is determinable, and the
operator evaluates to NULL at runtime (a degenerate case, out of the oracle corpus).

### 10.3 Cost & node

No new cost units. Each `@>`/`<@`/`&&` is one interior node → one `operator_eval`
([cost.md](cost.md)); the per-element membership walk is unmetered, exactly as the array comparator /
builder walks are (§3.3). The three operators reuse the array-function node machinery — they resolve
to the same per-row `ArrayFunc`-style node carrying a boolean kernel (`contains` / `contained_by` /
`overlaps`), so no new evaluator shape is introduced; the result type is carried out of resolve as
`boolean`.

### 10.4 Ratified divergences

12. **Containment/overlap element matching is STRICT equality, not NOT DISTINCT FROM** — a NULL
    element matches nothing (including another NULL), so `@>`/`<@`/`&&` never "find" a NULL. This is
    PostgreSQL's behavior (`array_contain_compare`), and the deliberate inverse of the search/edit
    functions' NULL-safe matching (§5 #10) — the two array surfaces match NULLs by **opposite** rules,
    both oracle-pinned.
13. **No dimensionality restriction** — `@>`/`<@`/`&&` operate on the flattened element multiset of
    **any** dimensionality (a multidimensional operand is fine), unlike `array_remove`/`array_position`/
    `array_positions` which are 1-D-only `0A000` (§5 #11). Matches PostgreSQL.

## 11. AF5 — the `ANY` / `ALL` / `SOME` quantified array comparisons

AF5 spends nothing of the §2 *polymorphic* machinery — it is a **grammar + resolver + evaluator**
slice, the array spelling of `IN`. `x = ANY(arr)` asks "does `x` equal **some** element of `arr`?"
and `x op ALL(arr)` "does `x op e` hold for **every** element?". Every rule is oracle-pinned
(`postgres:18`). Unlike the operator slices (`||`, `@>`) it adds **no token and no catalog row** —
`ANY`/`ALL`/`SOME` are plain keywords, and the construct is recognized in the parser as a quantifier
*after* a comparison operator (grammar.md §41). PostgreSQL also defines the **subquery** quantifier
(`x = ANY(SELECT …)`); that form has since landed — see §11.6 (the *array* operand is §11.1–§11.5).

### 11.1 Grammar & AST

The comparison production (grammar.ebnf `comparison`) lets a `compare_op` (`= < > <= >=`) be
followed by *either* a quantifier-over-array *or* the ordinary right operand. After taking the
operator the parser peeks `ANY`/`SOME`/`ALL`; on a match it consumes `( expr )` and builds an
`Expr::Quantified { op, all, lhs, array }` (`all = true` for `ALL`, `false` for `ANY`/`SOME` —
**`SOME` folds to `ANY`** at parse time, the SQL-standard synonym). The operand is a **full `expr`**
(an `ARRAY[…]` constructor, a `'{…}'::T[]` literal, a column, or a `||`/subscript expression all
fit). The construct is **non-associative**, inheriting the comparison level it extends; jed has no
`<>`, so the operator set is exactly `= < > <= >=` (PG's `<> ALL` = `NOT IN` is unreachable here, an
existing documented gap). A leading `SELECT` after the quantifier's `(` is the **subquery** form
(§11.6), the §26 leading-`SELECT` lookahead; any other operand is the array form here.

### 11.2 Semantics — three-valued, exactly `IN`'s membership generalized

`x = ANY(arr)` is `x IN (the elements of arr)`; the rest generalize the same 3VL fold to all five
operators and to the universal quantifier. Over the array's **flattened** elements (row-major, any
dimensionality — multidim flattens, custom lower bounds are irrelevant, matching `@>`):

- **`ANY`/`SOME` — the OR-fold:** **TRUE** if `x op e` is TRUE for some element; else **NULL** if any
  comparison is NULL (either `x` is NULL or that element is NULL); else **FALSE**. An **empty array →
  FALSE** (no element can satisfy it).
- **`ALL` — the AND-fold:** **FALSE** if `x op e` is FALSE for some element; else **NULL** if any is
  NULL; else **TRUE**. An **empty array → TRUE** (vacuously). So `NULL = ALL('{}')` is **TRUE** — the
  empty short-circuit beats the NULL `x`.
- A **NULL array operand** (the whole value, e.g. `NULL::i32[]`) → **NULL** (the standard strict
  short-circuit; the array is never iterated).

This is the same fold `IN`'s `in_membership` computes (`any_match` → TRUE, else `any_null` → NULL,
else FALSE; ALL is its dual), so the per-element comparison reuses the value module's `eq3`/`lt3`/
`gt3` 3VL kernels — the same ones `RExpr::Compare` and `in_membership` use. `x` is evaluated **once**
(not once per element, the one efficiency difference from the `IN`-list OR-chain desugar). The node
is `RExpr::Quantified { op: CmpOp, all: bool, lhs, array }`; no new evaluator shape beyond the fold.

### 11.3 Resolution

`x` (`lhs`) and the array operand are resolved as the comparison operators pair their operands
(resolve both with no hint; then a bare numeric-literal `x` beside an integer or float element type
keeps PostgreSQL's type exactly as beside an `=` operand — `100000 = ANY(i16[])` is `int4 = int2`,
`0.1 = ANY(f32[])` is `f64 = f32`, FALSE as in PostgreSQL ([builtin-registration.md](builtin-registration.md)
§8 item 14) — any other bare literal or parameter `x` adapts to the array's element type, and a bare
`ARRAY[…]` operand adapts its elements to `x`'s type — the §5 #8 first-array-operand hint,
specialized to a scalar-vs-array pair). Then:

1. the array operand must resolve to an **array** type `E[]`. A **non-array** right side (`1 = ANY(5)`)
   is **`42809`** (`op ANY/ALL (array) requires array on right side`, PG's exact code + message). A
   **bare untyped `NULL`** operand (`1 = ANY(NULL)`) leaves the array type undeterminable → **`42P18`**
   (the `unnest(NULL)` precedent; PG instead defaults
   it, a documented degenerate divergence, out of corpus). A **typed** NULL array (`NULL::i32[]`)
   resolves and yields NULL at exec.
2. `x`'s type and the element type `E` must be **comparable** (jed's `classify_comparable`). An
   incomparable pair (`int = ANY(text[])`) is **`42883`** (`operator does not exist`, matching PG's
   message + code) — the same posture AF4 takes for an element mismatch (§10.2), and the code a
   plain `int = text` raises.
3. the result is always **`boolean`**.

### 11.4 Cost

Mirrors **`IN`** exactly (`RExpr::InValues`, cost.md §3): the node charges one `operator_eval`, and
each element comparison charges one `operator_eval` (plus the size-scaled `decimal_work` for a
decimal pair) — the per-element membership walk **is** metered, so a `x = ANY(huge_array)` over an
untrusted query is bounded by `max_cost` and aborts deterministically (`54P01`, CLAUDE.md §13). This
is the one place AF5 differs from the containment operators (§10.3, one `operator_eval` per node): it
follows its `IN`-list lineage rather than the array-comparator lineage. The `lhs` and array operand
charge their own evaluation cost once, up front. Deterministic and cross-core-identical, asserted
with `# cost:` in the corpus.

As a **WHERE access path**, `key = ANY(array)` over a single-column PK or leading B-tree index key
lowers like the IN-list it spells: a point per element of a constant array whose element type is
the key's, or an integer/decimal type (or the other float width) whose elements convert exactly to it ([cost.md §3](cost.md)
"OR / IN-list"). The node above is still the residual filter,
so this per-row cost is unchanged; only the scanned rows shrink.

### 11.5 Ratified divergences

14. **A non-array right side is `42809`; an incomparable element type is `42883`; a bare untyped
    `NULL` operand is `42P18`** — the first two match PostgreSQL's codes and messages exactly; the
    third is jed's untyped-`NULL` strictness (PG defaults the array's element type), a degenerate case
    out of the oracle corpus, consistent with `unnest(NULL)` (§5 #6).
15. **A bare `ARRAY[…]` of string literals adapts to `x`'s type** (§11.3): `d = ANY(ARRAY['2024-01-01'])`
    over a `date`, or `u = ANY(ARRAY['…'])` over a `uuid` or any host type, compares as `date[]` /
    `uuid[]` / `T[]` (host types follow the built-in conventions,
    [layout-classes.md §13.1](layout-classes.md)). PostgreSQL types the constructor `text[]` and
    reports `42883` (*operator does not exist: date = text*). Ledgered in `oracle_overrides.toml`
    (`types/uuid.test`).

### 11.6 The subquery form — `x op ANY/ALL(SELECT …)`

PostgreSQL's other quantifier operand is a **subquery**: `x = ANY(SELECT k FROM t)` (the subquery
spelling of `IN`), `x op ALL(SELECT …)` (its universal dual). jed supports it as the **FROM-position
bridge of §11 and the §26 subquery machinery** — the parser, after the quantifier's `(`, takes the
§26 leading-`SELECT` lookahead: a `SELECT` is this form, anything else the array form above.

- **Grammar/AST.** The operand alternation becomes `( query_expr | expr )` (grammar.ebnf
  `comparison`). A leading `SELECT` builds an `Expr::QuantifiedSubquery { op, all, lhs, query }`
  (parallel to `InSubquery`); the array form's `Expr::Quantified` is untouched.
- **Semantics — identical fold, over result rows.** The subquery must yield **exactly one column**
  (else **`42601`**, "subquery has too many columns", as `IN`). Its single column over **all** rows
  is the value list, and `x op ANY/ALL(list)` is the **same 3VL fold as §11.2** — `ANY` the OR-fold
  (empty → FALSE), `ALL` the AND-fold (empty → TRUE), a NULL `x` or NULL row → the UNKNOWN element.
  There is **no `21000` cardinality limit** (unlike a scalar subquery — any row count is a list, not
  an over-determined scalar). `x = ANY(SELECT …)` ≡ `x IN (SELECT …)`; the other operators
  generalize it, exactly as for the array operand.
- **Resolution & comparability.** `x` and the subquery's column type must be **comparable**; an
  incomparable pair is **`42883`** (`operator does not exist`), the §11.3 posture, as for a
  plain comparison, like PG. Result is always `boolean`.
- **Uncorrelated vs correlated** reuse §26's machinery exactly: an **uncorrelated** subquery is
  planned once and **folded** — its rows become a constant array and the node collapses to the array
  `RExpr::Quantified`, so a per-row context re-uses the §11.2 evaluator with zero re-execution; a
  **correlated** one is **re-executed per outer row**, its rows gathered into an array and run through
  the same `quantified_membership` fold. Bind parameters inside follow §26 (`42P18` only when a `$N`
  is typed solely by the enclosing query). Cost is §26's (subquery cost, once or per-row) plus §11.4's
  per-element fold. Count the prefix through the first true comparison for ANY or the first
  false comparison for ALL, even when a reusable set answers the probe (cost.md §3).
- **Row-valued.** A row constructor `x` (`ROW(a, b) op ANY (SELECT c, d …)`) takes an N-column body
  instead ([grammar.md §26 "Row-valued subqueries"](grammar.md)): each row folds as an anonymous
  composite, and the per-element comparison is the **row-constructor 3VL** (`eq3`/`lt3`/`gt3`), not
  the composite total order §13 uses for composite array elements — the folded `Quantified` carries
  a `row_wise` flag that selects it.

`SOME` folds to `ANY`; and jed's lack of `<>` keeps `<> ALL` (≡ `NOT IN`) unreachable, the §11.1 gap,
here too.

## 12. AF6 — the `VARIADIC` call syntax + variadic resolution

AF6 closes the array surface with the feature the array *type* unblocked: **`VARIADIC`**. A variadic
parameter is, at bottom, **an array** — PostgreSQL collects a call's trailing arguments into an array
of the parameter's element type and passes that one array to the function, and the `VARIADIC` keyword
lets a caller pass the array *directly* instead. So `VARIADIC` could not land until the array type and
value existed (array.md); now it can. This is the `make_interval`-era follow-on
([functions.md §11](functions.md)): a **resolution + one grammar token** slice — the executor's value
model is untouched beyond the two new kernels.

jed has **no UDFs**, so the driver must be a built-in, and it must be oracle-checkable
(CLAUDE.md §1/§7). PostgreSQL's core variadic built-ins are almost all `VARIADIC "any"` (the rest are
`text`/`json`-typed, which jed has no surface for yet — `concat`/`format` need text I/O, §5 #9). The two
that need **nothing** jed lacks are **`num_nulls`** and **`num_nonnulls`** — they count the NULL /
non-NULL arguments, so they are pure, deterministic, type-agnostic, and exercise *both* call forms.
They are the AF6 driver. Every rule below is oracle-pinned (`postgres:18`).

### 12.1 The two call forms

`num_nulls(VARIADIC "any") → int4` and `num_nonnulls(VARIADIC "any") → int4` each declare **one**
parameter, the variadic one (the catalog row carries `variadic = true`, `arity = 1`,
`arg_families = ["any"]`, `result = "i32"`, `null = "none"`). A call takes one of two shapes:

- **Spread form** `num_nulls(a, b, c)` — the trailing arguments (here all of them, since the only
  parameter is variadic) are the values to count. They are **heterogeneous** — each matches the
  variadic element family `"any"`, so `num_nulls(1, 'x', true, NULL)` is legal and counts `1` (the one
  NULL). **At least one** argument is required: `num_nulls()` is `42883` (PG agrees — a `VARIADIC`
  function's spread form needs ≥ `arity` args, and `arity` counts the variadic slot as one). The result
  is **never** NULL — `num_nulls(NULL)` is `1`, not NULL (the `null = "none"` non-strict discipline,
  §4: the kernel counts, it does not short-circuit).
- **VARIADIC-array form** `num_nulls(VARIADIC arr)` — `arr` must be an **array**; its **flattened
  elements** (row-major, any dimensionality — `num_nulls(VARIADIC ARRAY[[1,2],[NULL,4]])` is `1`) are
  the values to count. A **NULL whole-array** argument (`num_nulls(VARIADIC NULL::i32[])`) yields
  **NULL** (both functions), and the **empty** array yields `0`. A bare untyped `NULL`
  (`num_nulls(VARIADIC NULL)`) or any **non-array** (`num_nulls(VARIADIC 5)`) is **`42804`**
  (*"VARIADIC argument must be an array"*, PG's exact code + message) — *not* `42P18`, because the
  failure is "the VARIADIC operand is not an array", settled before any polymorphic binding.

The two forms are observably the same function: `num_nulls(VARIADIC ARRAY[1,NULL,3])` and
`num_nulls(1, NULL, 3)` both return `1`. A **single non-VARIADIC array** argument is just one value:
`num_nulls(ARRAY[1,NULL,3])` is `0` (the array itself is non-NULL) and `num_nonnulls(ARRAY[1,NULL,3])`
is `1`.

### 12.2 Grammar & AST

One grammar change: a function argument may be prefixed with the **`VARIADIC` keyword**, and only the
**last** argument may be (`grammar.ebnf` `function_arg`). `VARIADIC` is a plain keyword (no new token,
no reserved word — a column may still be named `variadic`); the parser recognizes it at the start of
the final argument. It does **not** combine with named notation (`VARIADIC name => v` is rejected at
parse) and a `VARIADIC`-marked argument may **not** be followed by another argument (`f(VARIADIC a, b)`
is a `42601` syntax error, matching PG). The `FuncCall` AST node gains a `variadic: bool` flag (`false`
for every existing call — the all-positional fast path is byte-identical); the flag travels to the
resolver, which alone knows whether the called function is actually variadic.

### 12.3 Resolution

A variadic built-in is intercepted **before** the generic scalar path (like the array functions, §2 /
[functions.md §9](functions.md)) — `is_variadic_func_name` is data-driven over the catalog
(`kind = "function"` ∧ `variadic`). `resolve_variadic_func` then, for the lone catalog row of that name:

1. **rejects named notation** (`num_nulls` has no `arg_names`, so `name => v` is `42883`, PG's
   behavior) and **`*`** (`42601`, like every non-aggregate);
2. lets `k = arity` (the declared parameter count; `1` here) and `f = k − 1` (the fixed-parameter
   count; `0` here — `num_nulls` is all-variadic);
3. **VARIADIC-array form** (`variadic` flag set): the call must have exactly `k` arguments; the fixed
   `0..f` resolve against their concrete families; the **last** argument resolves with no hint and must
   be an **array** type `E[]` — a non-array or bare untyped `NULL` is **`42804`**. (The variadic
   element family `"any"` accepts any `E`; a *concrete* variadic family would additionally require
   `E`'s family to match — not exercised by `num_nulls`.)
4. **Spread form** (flag clear): the call must have **≥ `k`** arguments (`< k` → `42883`, so
   `num_nulls()` fails); the fixed `0..f` resolve against their concrete families; every argument from
   `f` onward resolves with no hint and must match the variadic element family (`"any"` ⇒ everything,
   arrays included).
5. the **result** is the catalog `result` code (`i32`), independent of the arguments.

The resolved node is `RExpr::Variadic { func, args, array_form }` — `func` ∈ {`NumNulls`,
`NumNonnulls`} (the kernel id by name, §5 / extensibility.md), `args` the resolved argument vector, and
`array_form` recording which shape was used (the eval needs it: the array form flattens one operand, the
spread form counts the operands). Like `RExpr::ArrayFunc` (the `none` discipline, §4) it carries **no
blanket NULL short-circuit** — the kernel sees raw (possibly NULL) values.

### 12.4 Evaluation, cost & the node

The kernel charges **one** `operator_eval` for the call (the arguments charge their own evaluation cost
recursively); the per-argument / per-element count walk is **unmetered**, exactly as the array
introspectors' shape walks are (§3.3, AF4 §10.3). This bounds an untrusted query: the spread form's
arg count is syntactic, and the VARIADIC array was already materialized (its construction metered), so
`max_cost` already bounds the work that produced the operand. Deterministic and cross-core-identical
(CLAUDE.md §13), asserted with `# cost:` in the corpus.

The two kernels:

- **spread form** (`array_form` clear): count the arguments whose value is NULL (`num_nulls`) / non-NULL
  (`num_nonnulls`); return `i32`. Never NULL.
- **VARIADIC-array form** (`array_form` set): evaluate the single operand; if it is NULL return NULL;
  otherwise count its **flattened elements'** null-ness; return `i32`.

### 12.5 Ratified decisions & deliberate divergences

16. **`num_nulls`/`num_nonnulls` are the AF6 driver, over `VARIADIC "any"`** — the only core PG
    variadic built-ins that need nothing jed lacks (every other is `text`/`json`-typed, §5 #9). The
    `"any"` variadic is heterogeneous (each spread argument keeps its own type; the VARIADIC array may
    have any element type), modeled with jed's existing `"any"` family token — no element-type
    unification (contrast the `anyarray` builders, §2).
17. **A `VARIADIC` keyword on a non-array (or bare untyped `NULL`) operand is `42804`** — *"VARIADIC
    argument must be an array"*, PG's exact code + message, settled at resolve before any type binding.
    This is **not** the `42P18` of the indeterminate-polymorphic cases (§5 #6) — the operand's family
    *is* determinable (it is simply not an array). The minimum-one-argument spread rule
    (`num_nulls()` → `42883`) likewise matches PG.
18. **`null = "none"` (non-strict), and the asymmetry between the forms** — the spread form **never**
    returns NULL (it counts NULL arguments, so `num_nulls(NULL)` is `1`), while the VARIADIC-array form
    returns NULL on a **NULL whole-array** operand. Both are oracle-pinned PG behavior, and both fall
    out of the `none` discipline (the kernel inspects null-ness itself) plus the array form's
    "evaluate-the-array-first" short-circuit.
19. **Fixed parameters.** The json builders, then `concat_ws` and `format`
    ([string-functions.md](string-functions.md) §6), are variadic rows with a leading fixed `text`
    parameter. A fixed parameter resolves with its family's literal hint, so `format($1, 1)` types `$1`
    text, and admits an untyped `NULL` (the NULL of its family, [functions.md](functions.md) §9.1), so
    `concat_ws(NULL, 1)` resolves and returns NULL. `format`, like the json builders, allows a spread of
    zero variadic arguments (`format('x')`, PostgreSQL's separate one-argument row). The variadic
    resolver applies the row's catalog `volatility` as index admission data, so the STABLE `concat`,
    `concat_ws`, and `format` are `42P17` in an index expression.

## 13. AF7 — the surface over composite element types (+ `unnest(composite[])`)

AF7 is the array function/operator surface over a **composite element type** — `addr[]`, the array
whose element is a `CREATE TYPE`-named row type (array-of-composite the *type* landed in
[array.md §12](array.md) AC1). It closes the array surface: every AF1–AF6 function/operator now works
over composite elements, and `unnest(composite[])` expands a composite array into composite rows.
Every rule is oracle-pinned (`postgres:18`). The headline is **how little of it needed code** — the
two foundations the slice rests on (polymorphic resolution by *catalog ref*, and the composite
*total-order* element compare) were already built for AC1, so most of AF7 is *verification* (the
conformance corpus) over machinery that was already correct by construction.

### 13.1 What was already free

- **Resolution.** The §2 unification binds `ELEM` by **structural type equality**, which for a
  composite is its catalog ref (`unify_elem(addr, addr)` holds; `array_cat(addr[], other[])` is
  `42883`). So the builders (`array_append`/`array_prepend`/`array_cat`/`||`), the introspectors, the
  containment operators (`@>`/`<@`/`&&`), the quantifiers, and the search/edit functions all *resolve*
  over composite elements with no change. The literal-adaptation hint (`elem_scalar_hint`) is `None`
  for a composite element — correct, because a composite element is never a bare adaptable literal; it
  arrives already typed (a `'(…)'::addr` cast, an `ARRAY[ROW(…)]` under column context, or an array
  element). 
- **Builders / introspectors / `num_nulls`.** These manipulate **shape** and the **element list** and
  never compare elements, so they are element-type-agnostic and correct over composites by
  construction (`array_append(addr[], addr)` appends; `array_length`/`cardinality`/`array_dims` read
  the header; `num_nulls(VARIADIC addr[])` counts whole-element NULLs).
- **Containment + search/edit.** Their element comparison already bottoms out in **`value_cmp` (the
  composite total order)** — `strict_elem_eq` for `@>`/`<@`/`&&` (a whole-element NULL matches nothing,
  but two non-NULL composites compare via the total order, NULL *fields* comparable) and the NULL-safe
  `value_cmp == Equal` for `array_remove`/`array_replace`/`array_position`/`array_positions`. Both are
  exactly PG's record semantics, so `'{"(a,)"}'::addr[] @> '{"(a,)"}'::addr[]` is **TRUE** (the NULL
  `zip` field is comparable) yet `'{NULL}'::addr[]` is contained by nothing (the whole-element NULL is
  strict), and `array_remove(arr, '(a,)'::addr)` removes the NULL-field element. The 1-D-only `0A000`
  of `array_remove`/`array_position`/`array_positions` (§5 #11) and the `2202E`/`22000` shape rules of
  the builders are unchanged — they are element-type-independent.

### 13.2 What needed code

Two pieces, one per core (Rust/Go/TS), each tiny:

1. **`unnest(composite[])` — the composite output column.** `resolve_unnest` (§9) bound `ELEM` to a
   *scalar* and built the synthetic one-column relation at `Type::Scalar(elem)`, panicking/`0A000`-ing
   on a composite element. AF7 types the column at the **bound element type directly** (`Type::Scalar`
   *or* `Type::Composite(ref)`) — the same `set_of_element` result, now generalized past scalars. The
   generator is unchanged (it pushes each element as a one-column row), so a composite array yields one
   **single composite column** whose values are the elements: a `NULL` element is a `NULL` composite
   row, the empty array and a `NULL` array each yield zero rows, a multidimensional array flattens
   row-major. The composite output column is **first-class downstream, exactly like any composite
   column** — `SELECT u FROM unnest('{…}'::addr[]) AS u` renders each value via `record_out`,
   `(u).zip` reads a field, and `ORDER BY`/`DISTINCT`/aggregation use the composite total order. (An
   *anonymous* composite element — a `record[]` with no catalog name — makes `unnest` a function
   returning `record`, which takes PostgreSQL's column-definition list `AS u(a i32, …)` and expands
   into those columns; without one it is `42601` — [composite.md §13](composite.md).) **This is a
   single-composite-column model, a documented divergence from PostgreSQL** (decisions 23/24): jed
   treats the SRF output like a composite column rather than reproducing PG's "a composite-returning
   function in FROM expands into a relation of its fields" rule.
2. **`x op ANY/ALL(composite[])` — the per-element compare.** AF5's per-element 3VL kernel
   (`quantified_cmp3`) dispatched composites to `eq3`/`lt3`/`gt3`, which for a composite are the
   **bare-`ROW` 3VL** (a NULL field propagates to UNKNOWN — [composite.md §5](composite.md)). But
   PostgreSQL's `= ANY(addr[])` uses the composite type's `=` **operator** = `record_eq`, which is
   **definite with NULL fields comparable** (the inverse of bare-`ROW` 3VL — the same dichotomy
   array.md §5 records: `ARRAY[ROW(1,NULL)] = ARRAY[ROW(1,NULL)]` is TRUE while bare `ROW(1,NULL) =
   ROW(1,NULL)` is UNKNOWN). So AF7 routes a **composite** operand pair through the composite
   **total order** (`value_cmp`), exactly as containment and the array comparator already do:

   - if either whole operand is `NULL` → **UNKNOWN** (the operator stays strict at the value level, so
     `x = ANY(ARRAY[NULL::addr])` is still NULL and `'(a,1)'::addr = ANY('{NULL}'::addr[])` folds to
     NULL);
   - otherwise map `value_cmp(x, e)` to the operator (`=` → Equal, `<` → Less, `<=` → not Greater, …),
     a **definite** boolean.

   So `ROW('a',NULL)::addr = ANY(ARRAY[ROW('a',NULL)::addr])` is **TRUE** (the NULL `zip` is
   comparable) and `'(a,1)'::addr < ANY('{"(a,)"}'::addr[])` is **TRUE** (the NULL field sorts last).
   The **scalar** path is untouched (for two non-NULL scalars `value_cmp` and `eq3`/`lt3`/`gt3` agree,
   but routing by element type keeps the existing oracle-pinned scalar corpus byte-identical). The OR-/
   AND-fold, the cost (one `operator_eval` per element), and the `42809`/`42883`/`42P18` resolver
   postures are all unchanged from AF5.

### 13.3 Ratified decisions & deliberate divergences

19. **The composite-element surface is supported wholesale; most of it was already correct.** The only
    code is `unnest`'s composite column and the `ANY`/`ALL` per-element compare; the rest passes the
    oracle by construction. No `format_version` bump, no new catalog row, no grammar change.
20. **`x op ANY/ALL(composite[])` uses the composite *total order* (definite, NULL fields comparable),
    NOT the bare-`ROW` 3VL** — matching PostgreSQL's `record_eq`/`record_cmp` operator (the operator
    `ANY`/`ALL` dispatch on), and the deliberate inverse of the bare `ROW(…) op ROW(…)` row-comparison
    3VL (composite.md §5). A **whole-element NULL** is still UNKNOWN (3VL at the value level). This is
    the same total-order routing AC1 gave `array_eq`/`array_cmp` and `@>`/search-edit; AF7 extends it
    to the quantifiers. Oracle-pinned.
21. **Containment matches a NULL-field composite element but never a whole-element NULL** — `@>`/`<@`/
    `&&` use strict equality at the value level (a whole-element `NULL` matches nothing, §10 #12) but
    the composite total order at the field level (NULL fields comparable), so `'{"(a,)"}'::addr[] @>
    '{"(a,)"}'::addr[]` is TRUE and `'{NULL}'::addr[]` is contained by nothing. PG; oracle-pinned.
22. **The construction path in the oracle corpus is the PG-portable text literal** — `'{…}'::addr[]`
    and `'(…)'::addr` (which round-trip through `array_in`/`record_in`), so the corpus runs unmodified
    on `postgres:18`. The `ARRAY[ROW(…)]` constructor under a composite column context (a jed extension
    PG rejects without a cast, and `ROW(…)::addr` itself is the deferred composite-cast `0A000`) is
    covered by the per-core unit tests, exactly as AC1 did (array.md §12).
23. **`unnest(composite[])` yields a SINGLE composite column, NOT PG's expanded-fields relation**
    (deliberate divergence). PostgreSQL treats a composite-returning function in FROM as a relation
    whose columns are the composite's *fields*, so `SELECT * FROM unnest('{"(Main,90210)"}'::addr[])`
    returns two columns (`street`, `zip`). jed instead produces **one composite column** (named after
    the alias, else `unnest`), consistent with how composite columns behave everywhere else in jed (a
    composite column is never field-expanded by `*`; PG agrees for *stored* composite columns — it is
    only the function-in-FROM case PG special-cases). The **overriding reason** is scope and
    consistency: PG's expansion would require a multi-column synthetic SRF relation **and whole-row
    references** (`SELECT u` reconstructing the row from its columns), neither of which jed has — a far
    larger slice than this follow-on, and at odds with jed's uniform composite-column model. The
    explicit forms agree with PG and are what the oracle corpus uses: `SELECT u FROM unnest(…) AS u`
    (the whole composite — PG reads the alias as a whole-row reference), `(u).street`/`(u).zip` (field
    access), `count(*)`, and `ORDER BY u`. Only `SELECT *` / `u.*` / `u.street` differ; those are
    covered by the per-core unit tests, not the corpus.
24. **A NULL composite element unnests to a whole-`NULL` composite row, NOT PG's all-NULL-fields row**
    (a corollary of 23). Because PG expands the SRF into field columns, a `NULL` array element becomes
    a row of NULL columns, and reconstructing it (`SELECT u`) yields `(,)` (a `ROW(NULL,NULL)` value,
    distinct from SQL-NULL though `IS NULL` is TRUE for both under the all-fields rule). jed's
    single-column model keeps the element a **whole-`NULL` composite** (`SELECT u` renders `NULL`),
    matching PG's *SELECT-list* `unnest` (where a NULL element IS NULL) rather than its FROM-expansion
    quirk. Both are *rows* (the element count / `count(*)` agree, and the NULL sorts last under `ORDER
    BY` in both), so the oracle corpus pins the count and the non-NULL renders; the NULL-element render
    is a per-core unit-test assertion.

## 14. `width_bucket(operand, thresholds)` — the array-threshold variant

PostgreSQL's `width_bucket(anycompatible, anycompatiblearray) → integer` (`width_bucket_array` in
`arrayfuncs.c`), the array sibling of the equi-width `width_bucket(op, low, high, count)`
([../functions/catalog.toml](../functions/catalog.toml)). It returns the **bucket number** of
`operand` in a list of bucket lower bounds: the number of thresholds `<=` operand — `0` below the
first, the element count at or above the last. Like the four-argument form it is **resolver-routed**
(no catalog row): `width_bucket` with two arguments is intercepted before the generic scalar path and
resolves to a dedicated `WidthBucketArray` node carrying the comparison collation.

### 14.1 Semantics — ported from `width_bucket_array`

1. **Strict.** A NULL operand or a NULL array yields NULL. Like every jed scalar function, both are
   evaluated first, operand then thresholds ([functions.md](functions.md) §3), and if either is NULL
   the result is NULL before the element checks below.
2. **Shape and NULL checks, in PG's order, before any search.** A multidimensional thresholds array is
   **`2202E`** (*"thresholds must be one-dimensional array"*); then a NULL element is **`22004`**
   (*"thresholds array must not contain NULLs"*). The empty array (`ndim 0`) is fine and yields `0`.
   The array's lower bound is irrelevant — the result counts elements, not subscripts.
3. **The binary search, step for step.** `left = 0`, `right = n`; while `left < right`: `mid =
   (left + right) / 2`; if `operand < thresholds[mid]` then `right = mid`, else `left = mid + 1`; the
   result is `left`. The thresholds are **assumed sorted ascending and never checked** — an unsorted
   array yields whatever the search lands on, exactly PG's answer (`width_bucket(2, ARRAY[10, 1, 5,
   3, 8])` is `2`). Among equal thresholds the search finds the rightmost.
4. **Ordering.** The comparison is the element type's total order — the order `ORDER BY` uses:
   integers/decimals by value (an integer and a decimal compare by value, the `promote-to-decimal`
   rule), floats by PG's total `float8` order (`NaN` above every number and equal to `NaN`, `-0 = +0`,
   [float.md §3](float.md)), text by the derived collation (`C` byte order unless a column, `COLLATE`,
   or the array carries another — the operand's and the array's derivations combine, a conflict is
   `42P22`, [collation.md §1](collation.md)), and every other orderable type (date, timestamp(tz),
   interval, uuid, bytea, boolean, range, jsonb, composite) by its btree order. A **NaN float
   operand** returns `n` without searching — PG's `float8` shortcut; the search would land there
   anyway.
5. **Result** `i32` (PG `integer`); an array cannot exceed `i32` elements, so it never overflows.

### 14.2 Resolution — jed's spelling of `anycompatible`

The two arguments resolve exactly as a quantified comparison's operands do (§11.3, the shared
`resolve_scalar_array_operands`): a bare literal operand adapts to the array's element type
(`width_bucket(5, ARRAY[1.5, 2.5]::f64[])` lands `5` on `f64`), and a bare `ARRAY[…]` thresholds
argument adapts its elements to a concrete operand's type (`width_bucket(i32_col, ARRAY[1, 2])`
builds an `i32[]`). Then:

- the second argument must be an array, else **`42883`** (PG: `function width_bucket(integer,
  integer) does not exist`); a bare untyped `NULL` array takes its element type from the operand and
  yields NULL;
- the operand must be **comparable** with the element type under jed's comparison matrix
  (`classify_comparable`), else **`42883`** — PG's anycompatible unification finding no common type.
  An array operand is `42883` too;
- two bare untyped `NULL`s are **`42P18`** (jed's polymorphic posture, §5 #6; PG defaults them to
  `text` and returns NULL — a degenerate case, never oracle-checked).

### 14.3 Cost

One `operator_eval` for the node, then each **search step** charges one `operator_eval` plus the
comparison's size-scaled work — `collate` per code point of both strings for a collated text pair,
else `decimal_work` and `varlen_compare` — guarded before the comparison runs: the same metering an
explicit `<` charges, as GREATEST/LEAST does ([cost.md §3](cost.md)). A search makes at most
`⌈log₂(n + 1)⌉` steps, so the per-row charge is logarithmic in the array, unlike `= ANY`'s
per-element walk (§11.4). The arguments charge their own evaluation. Deterministic and
cross-core-identical, asserted with `# cost:` in the corpus.

### 14.4 Ratified divergences

25. **The operand/element pairing is jed's comparison matrix, not PG's coercion lattice.** Where PG
    finds a common type by implicit casts, jed requires the two to be comparable: an integer and a
    decimal pair (by value, as PG's numeric cast would), and an integer or decimal beside a float
    meets it at `f64` by the implicit cast ([float.md §6](float.md)), so
    `width_bucket(5::i64, ARRAY[1.5]::f64[])` returns PG's bucket. `date` stays a strict island
    ([date.md §4](date.md)): a `date` operand against `timestamp[]` thresholds is `42883`.
26. **`json` thresholds are a resolve-time `42883`.** PG raises the same code at execution (*"could
    not identify a comparison function for type json"*), so jed differs only when the operand is NULL
    (PG then returns NULL without looking for a comparator).

## 15. `array_to_string` / `string_to_array` — the array ↔ text conversions

PostgreSQL's two array/text converters, oracle-checked (`suites/expr/array_text_conversion.test`,
capabilities `func.array_to_string` + `func.string_to_array`). Both resolve through a dedicated
resolver ahead of the polymorphic path (§2): `array_to_string`'s `anyarray` slot binds no result
type, and `string_to_array` has no polymorphic slot but a `text[]` result the scalar path cannot
carry. Their text slots take a `text` hint, so a bare string literal, an untyped `NULL`, or a bare
`$N` adapts to `text`; any other type is `42883`.

### 15.1 Semantics

- **`array_to_string(a, sep [, null_string])` → `text`.** Every element of `a`, flattened in
  row-major order (so a multidimensional array joins all its elements), rendered as its type's
  **output text** — PostgreSQL's element output function, not `array_out`'s quoting: a text
  element is its characters (`a b`, `"q"`, `NULL` unquoted), a boolean `t`/`f` (`boolout`, not the
  `bool → text` cast's `true`/`false`), a decimal keeps its scale, a `bytea` is `\x` hex, a
  composite its record text, a `timestamptz` the session-zone render. The items are joined by
  `sep`. A NULL element is skipped, or written as `null_string` when that is given and non-NULL
  (an empty `null_string` still counts as an item, so its separators appear: `a,,c`). An empty
  array is `''`. A NULL array or a NULL `sep` is NULL; a NULL `null_string` is the two-argument
  form. Non-strict (`null = "none"`), as in PostgreSQL's three-argument form.
- **`string_to_array(s, sep [, null_string])` → `text[]`.** `s` split at each non-overlapping
  occurrence of `sep`, scanning left to right, as a one-dimensional `text[]` with lower bound 1
  (`'a,b,,c'` → `{a,b,"",c}`, `'xx'` on `'x'` → `{"","",""}`). A NULL `sep` splits `s` into its
  characters (code points); an empty `sep` keeps `s` as one element; an empty `s` is the empty
  array `{}` whatever the separator. A piece equal to a non-NULL `null_string` becomes a NULL
  element. A NULL `s` is NULL. Matching is exact code-point comparison (jed's `C` collation, so
  no collation-sensitive matching arises).

### 15.2 Errors

An untyped `array_to_string` array operand (a bare `NULL`, string literal, or `$N`) cannot bind
the polymorphic type: **`42804`**, PostgreSQL's code for it ("could not determine polymorphic type
because input has type unknown"). A non-array first argument is `42883`. A result above
`MAX_RESULT_CHARS` is `54000`.

### 15.3 Cost

One `operator_eval` for the node. `array_to_string` is `stable`, as in PostgreSQL (a `timestamptz`
element renders in the session zone), so it never folds and is not admitted to an index expression
(`42P17`, [index-dependencies.md](index-dependencies.md)); `string_to_array` is `immutable`.
`array_to_string` is an **amplifier** ([cost.md](cost.md) §8.1):
the separator and the null string are repeated once per element, so an operand controls the
output's multiple of the input. It charges `scalar_byte × payload(a)` for its input and guards,
charges one `timezone` unit per finite `timestamptz` element it renders, renders each item (each is
bounded by its element), computes the exact UTF-8 size of the joined result, rejects a size above
`MAX_RESULT_CHARS` with `54000`, then charges `scalar_byte × size`, guards, and reserves `size`
against the scalar allowance before joining. A NULL result charges nothing. `string_to_array`
charges nothing beyond its `operator_eval`: its pieces partition the input, and turning the array
back into text needs a covered renderer such as `array_to_string` (the "parsing text into an array"
case of cost.md §8.1).
