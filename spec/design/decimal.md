# The `decimal` / `numeric` type — design

> The reasoning behind the exact-decimal type. The **data is authoritative**
> ([../types/scalars.toml](../types/scalars.toml) — the type, limits, encoding method;
> [../types/compare.toml](../types/compare.toml) — comparability/promotion;
> [../types/casts.toml](../types/casts.toml) — casts;
> [../functions/catalog.toml](../functions/catalog.toml) — operators;
> [../fileformat/format.md](../fileformat/format.md) — the on-disk value codec;
> [../grammar/grammar.ebnf](../grammar/grammar.ebnf) — literals + the typmod). This doc is
> the *why* and the precise arithmetic the three cores must reproduce **byte/digit-exactly**
> (CLAUDE.md §2, §8). When a decision here changes, change the data and here in the same
> edit, and update [CLAUDE.md](../../CLAUDE.md) §4/§8 if it revises a commitment.

`decimal` is the headline of the type system (CLAUDE.md §4): an **exact** base-10 numeric for
money and any computation that must not lose a cent to binary floating point. It keeps binary
floats out of the comparison and text-output paths entirely (CLAUDE.md §8) — there is no
`f64` anywhere in this type. PostgreSQL `numeric` (`numeric.c`) is the behavioral reference;
where jed diverges it is noted and justified.

## 1. Representation — sign + base-10⁹ coefficient + scale

A value is `(neg, coefficient, scale)` with logical value
**`(−1)^neg · coefficient · 10^(−scale)`**. The coefficient is a non-negative integer held as
a hand-rolled **limb array** whose base and order are internal implementation details, *not* a
cross-core contract (only the rendered value and the on-disk bytes are): Rust and Go use
base-10⁹ least-significant-limb-first (a `u64` accumulator holds the limb products); TS uses
**base-10⁴** so a limb product stays within JS's safe-integer range (2⁵³) without `bigint` on
the value path. `scale ≥ 0` is the number of fractional digits the value *displays* (its
"dscale", PG's term). Examples: `1.50` is
`(neg=false, coeff=150, scale=2)`; `1.5` is `(false, 15, 1)` — **equal in value, distinct in
display**; `−0.013` is `(true, 13, 3)`.

It is **hand-rolled identically in all three cores** (Rust `Vec<u32>`, Go `[]uint32`, TS
`Uint32Array`) — *not* a bignum library. Rust has no bignum and zero runtime deps (it
hand-rolls CRC32 and the int codec for the same reason); using Go `math/big` and TS `bigint`
while Rust hand-rolls would be **three** different implementations of multiply/divide/round,
and division rounding is exactly where two correct-but-different bignums silently diverge —
the CLAUDE.md §2/§5 "no reference implementation, code drifts N ways" hazard at its sharpest.
So the limb algorithm is the spec, pinned by the shared conformance corpus
([../conformance/suites/expr/decimal_arithmetic.test](../conformance/suites/expr/decimal_arithmetic.test),
[../conformance/suites/types/decimal.test](../conformance/suites/types/decimal.test)) and the
byte-exact golden [../fileformat/fixtures/decimal_table.jed](../fileformat/fixtures/) — all
three cores must produce identical results; `math/big`/`bigint` are permitted only as a
per-core *test oracle*, never on the value path.

**Inline small coefficients (an internal representation).** A core may hold a coefficient
below a fixed bound as a machine integer instead of limbs and compute on it directly, taking
the limb path whenever an operand, an aligned operand, or a result would not fit. The Rust core
does this below 2¹²⁸ (`Mag::Small`, two `u64`s; a `Decimal` stays 32 bytes and a small value
allocates nothing); Go and TS hold limbs only. It changes no result, byte, or cost: each inline
operation is exact integer arithmetic with one correct answer, rounding is the same `2·r ≥ D`
test (§3, §4), and both `decimal_work` (§6) and the memory payload
([memory.md](memory.md) §3) are functions of the logical digit count, never of how the
coefficient is held. The representation is canonical — a coefficient below the bound is always
inline — so equal coefficients compare and hash alike. The limb algorithm stays the
definition: the core's unit tests run every inline path against the limb path on operands at
each power of ten, its half (the rounding tie), and the 64- and 128-bit edges, and require the
identical value in the identical representation.

**Normalization invariants** (a single `normalize` step every constructor ends with):

- No leading-zero limbs; the empty coefficient is the integer zero.
- **No negative zero**: `neg` is forced `false` whenever the coefficient is zero. A stray
  negative zero would produce different value/key bytes in one core — a determinism break.
- Scale is **carried**, never derived from the coefficient: `+ − *` preserve/compute it
  exactly (§4), so `1.50` round-trips as `1.50`.

Base 10⁹ (not 10⁴) in-core because a `u32` limb holds 9 decimal digits with a `u64`
accumulator; the **on-disk** codec regroups to base-10⁴ to match PG's digit size and keep the
golden fixtures reviewable ([format.md](../fileformat/format.md)). The regroup is a pure
power-of-ten split, authored once with fixtures.

## 2. Precision model — `numeric`, `numeric(p)`, `numeric(p,s)`

Three forms, matching PostgreSQL:

- **`numeric`** (no typmod) — *unconstrained*: a value carries whatever precision/scale an
  operation produces, bounded only by the format caps below. Required: division and decimal
  literals naturally produce unconstrained values.
- **`numeric(p)`** ≡ `numeric(p, 0)`.
- **`numeric(p, s)`** — `p` = total significant digits (**precision**), `s` = the power of ten the
  value is rounded to (**scale**: digits after the point when positive). Constraint
  **`1 ≤ p ≤ max_precision`** and **`−max_precision ≤ s ≤ max_precision`**
  (`max_precision = 1000`, [../types/scalars.toml](../types/scalars.toml)) — PostgreSQL 15+'s
  `NUMERIC_MIN_SCALE`/`NUMERIC_MAX_SCALE`. The scale is independent of the precision: a
  **negative scale** rounds to the left of the point (`numeric(3,-2)` holds multiples of 100 up to
  99900) and a **scale above the precision** holds only fractions with leading fractional zeros
  (`numeric(2,5)` holds `−0.00099 … 0.00099`). A malformed typmod traps **`22023`**
  (`invalid_parameter_value`) with PostgreSQL's message: `numeric(0)` / `numeric(1001)` /
  `numeric(-1)` — `NUMERIC precision 0 must be between 1 and 1000`; `numeric(5,1001)` /
  `numeric(5,-1001)` — `NUMERIC scale 1001 must be between -1000 and 1000`. A scale written with a
  leading `-` is the only signed typmod form ([grammar.md](grammar.md) §14).

**Storing a value into `numeric(p,s)`** (assignment on INSERT/UPDATE, or `CAST(x AS
numeric(p,s))`): **(1)** round the value to scale `s` (§3; for `s < 0` the round drops `|s|`
integer digits too, `round(x, s)`); **(2)** check that the rounded value's unscaled integer
**`u = value × 10^s` has `|u| < 10^p`** — equivalently, that its integer-part digit count is at
most `p − s` (a negative bound when `s > p`: `numeric(2,5)` requires `|value| < 10^−3`); if not,
trap **`22003`** ("numeric field overflow", with PostgreSQL's Detail `A field with precision p,
scale s must round to an absolute value less than 10^(p−s).` — [error-fields.md](error-fields.md)
§9.10). Zero always fits. The stored value's display scale
becomes exactly **`max(s, 0)`** — trailing zeros are materialized, so `1.5::numeric(10,2)` is
`1.50`, and a negative scale displays as an integer, so `12345.678::numeric(5,-2)` is `12300`
(PostgreSQL `apply_typmod`: `round_var` to `s`, then a negative dscale is raised to 0). This is the
same check as PostgreSQL's digit count of the rounded value against `maxdigits = p − s`.

**Value-format caps — PostgreSQL's numeric format limits.** An unconstrained value is bounded
by the same two limits PG's storage format imposes (`numeric.c`): at most
**`max_int_digits = 131072` integer-part digits** (PG: `(NUMERIC_WEIGHT_MAX + 1) · DEC_DIGITS`,
the i16 base-10⁴ weight) and at most **`max_scale = 16383` fractional digits** (PG:
`NUMERIC_DSCALE_MAX`, the 14-bit dscale). Both live in
[scalars.toml](../types/scalars.toml). Exceeding either traps **`22003`** — at literal/input
resolve (PG `numeric_in`) and at every operation result (PG `make_result`) — with **one**
exception, faithful to PG `numeric_mul`: a multiplication whose exact product has more than
`max_scale` fractional digits **rounds** the product to scale 16383 (half away, §3) instead of
trapping, then applies the integer-digit check (oracle-confirmed: `1e-10000 * 1e-10000 = 0` at
dscale 16383). A value at both caps is ~147 455 digits ≈ 74 KB encoded — far over a page;
storable because large values spill to overflow chains and compress transparently
([large-values.md](large-values.md)), the mechanism the **original 1000/1000 cap was waiting
on** (this cap was lifted to PG's limits when that landed). The `SUM`/`AVG` accumulator
**checks the cap only on the *final* result, never an intermediate**.
A running sum may exceed the cap and return to range. A final sum
over the cap traps `22003`, as in PostgreSQL. For `AVG`, jed divides the
uncapped total first so a representable mean succeeds regardless of how
many identical inputs were averaged. PostgreSQL 18 instead raises
`22003` when averaging two copies of `9e131071`. The
[oracle ledger](../conformance/oracle_overrides.toml) records this
deliberate difference. This is the **`add_uncapped` accumulator path**
([determinism.md](determinism.md) §7): folding through ordinary cap-checking `add` instead would
trap at *whichever* intermediate first crossed the cap, making the trap depend on summation
order — an order-dependent error this avoids (the in-fold `decimal_work` cost still meters each
add, charged before it, so a cost ceiling aborts an unbounded accumulation — §6, cost.md §6).
The [Go fold](go-typed-execution.md#exact-numeric-sum) can keep a signed
magnitude in an inline 128-bit coefficient. The sign, maximum input scale,
and exact digit count of every prefix determine the same result and charges.
If alignment or addition exceeds that representation, repeat the addition
from the unchanged prefix using uncapped limbs. Saved group rows and window
snapshots must remain independent of later additions.
The [Go expression reader](go-typed-execution.md#fixed-decimal-arithmetic)
can supply an exact computed coefficient to the same fold, replaying
the uncommitted batch if an operator exceeds its temporary width.
The TS fold can hold a fixed-scale running coefficient in two signed safe integers, with
the low part carrying twelve decimal digits. A carry, a borrow, or cancellation across zero
must preserve the exact unscaled value and its logical group count for cost and memory. A
change of scale or an unsafe addition continues in the uncapped limb representation.
For a whole-table `SUM` or `AVG` of two fixed-scale decimal columns, the TS columnar fold
can also add, subtract or multiply their unscaled integers directly. Both operands and the
result must be exact safe integers. Addition and subtraction require equal scales, and
multiplication adds the scales. Charge the operator even on NULL, and the same logical
operand groups and running-sum groups as the ordinary expression and fold.
The [inline chain](go-typed-execution.md#fixed-decimals-in-rust-and-typescript-inline-chains)
can instead use bounded bigint coefficients for mixed scales and products
beyond the safe integer range, with the same charges.
Declarability is unchanged: `numeric(p,s)` still requires
`p ≤ max_precision = 1000` and `|s| ≤ 1000` (also PG's rule), so a *constrained* column never
approaches the format caps — only unconstrained `numeric` values can.

**Finite only — no NaN, no ±Infinity** (a deliberate, documented PG divergence). PG `numeric`
has `'NaN'` and `±'Infinity'`; jed's does not. There is **no source** for a non-finite value:
no float type exists, and `x / 0` / `x % 0` trap `22012` rather than producing ∞/NaN. Excluding
them keeps comparison, ordering, the codecs, and rendering free of special cases and fully
deterministic (CLAUDE.md §8). If ever needed they are an additive later feature.

## 3. Rounding — half away from zero

When a value is coerced to a target scale `t` (storing into `numeric(p,s)`, `CAST`, the
division result §4), it is **rounded half away from zero** — PG `numeric`'s mode, confirmed:
`0.125 → 0.13`, `−0.125 → −0.13`, `2.5 → 3`, `−2.5 → −3`. This is the **one** rounding mode in
the engine. (Banker's / half-to-even was considered for monetary bias but rejected: PG is the
behavioral default and the differential oracle, and one mode is simpler to keep byte-identical
across three hand-rolled cores — if half-to-even is ever wanted it is a separately-named
function, never the implicit mode.)

**Algorithm** (rounding magnitude coefficient `C` at scale `s` down to scale `t`, `t < s`):
let `d = s − t`, split `C = q·10^d + r` with `0 ≤ r < 10^d` (operate on the magnitude; the
sign is untouched — "away from zero" means *increase magnitude*). Then

```
if 2·r ≥ 10^d:  q += 1      // at or past halfway → round up in magnitude
else:           q stays      // below halfway → truncate
```

`10^d` is even for `d ≥ 1`, so the exact integer test `2·r ≥ 10^d` decides the exactly-half
case (`2r == 10^d`) as "up", with **no float and no division**. A carry may grow the
coefficient (`9.5 → 10`); re-normalize after. Rounding up to scale `t < s` then materializes
exactly `t` fractional digits (pad with zeros conceptually: the coefficient becomes `q`, scale
`t`). Coercing to a *larger* scale only appends zeros (exact).

## 4. Arithmetic — exact computation, PG-faithful result scale

Operands are aligned/combined in limbs **exactly**; the result's *display scale* follows these
rules (all confirmed against PG). Let operand scales be `s1, s2`. A mixed `integer ⊕ decimal`
pair promotes the integer to decimal (scale 0) first ([compare.toml](../types/compare.toml)),
so every case below is decimal ⊕ decimal. `neg`-result = `neg1 XOR neg2` unless noted.

| op | result scale | rule |
|---|---|---|
| `+` `−` | **`max(s1, s2)`** | align both to `s = max(s1,s2)` (multiply the lower-scale coefficient up — exact), add/subtract magnitudes by sign. `1.50 + 1.5 = 3.00`; `1.234 − 1.2 = 0.034`. |
| `*` | **`s1 + s2`** | `coeff = C1·C2`, exact, no rounding — unless `s1 + s2 > max_scale` (16383), where the exact product **rounds** to scale 16383 (§2, PG `numeric_mul`). `1.50 * 1.5 = 2.250`; `2.0 * 3.000 = 6.0000`. |
| `/` | **`select_div_scale`** (below) | long-divide to that scale, **rounded half away** (§3). `1/3 = 0.33333333333333333333`; `10.0/4.0 = 2.5000000000000000`. |
| `%` | **`max(s1, s2)`** | truncated-division remainder; sign of the **dividend**. `5.5 % 2 = 1.5`; `−5.5 % 2 = −1.5`. |
| unary `−` | scale unchanged | flip `neg` (forced false if zero). Never overflows. |

**`select_div_scale` — reproduce PG's rule exactly** (so the differential oracle needs no
overrides). For each operand compute, from its normalized `(coefficient C, scale s)`: the
**leading decimal exponent** `e = digits(C) − 1 − s` (the power of ten of the most-significant
digit; e.g. `123.45` → `e = 2`, `0.0034` → `e = −3`); the **base-10⁴ weight** `w = ⌊e / 4⌋`
(floor toward −∞); and the **leading base-10⁴ digit** `f = ⌊C / 10^(4w + s)⌋` (the top group of
1–4 decimal digits, `0 ≤ f ≤ 9999`). For a zero operand use `w = 0, f = 0`. Then

```
qweight = w1 − w2
if f1 ≤ f2:  qweight −= 1                  // quotient < 1 (or unsure) ⇒ one more weight
rscale = 16 − 4·qweight                     // 16 = NUMERIC_MIN_SIG_DIGITS, 4 = DEC_DIGITS
rscale = max(rscale, s1, s2, 0)
rscale = min(rscale, max_precision)         // 1000 — PG NUMERIC_MAX_DISPLAY_SCALE (= NUMERIC_MAX_PRECISION)
```

The final clamp is PG's **display-scale** limit (1000 = `max_precision`), deliberately *not*
the §2 `max_scale` value cap (16383): division never produces more than 1000 fractional
digits, even from max-scale operands (oracle-confirmed: `1e-16383 / 1` is `0` at scale 1000 —
the `max(…, s1, s2)` step is applied *before* the clamp). PG's `round(x, n)` likewise clamps
its scale argument, but at `max_scale` = 16383 (`numeric_round`); jed matches.

The `4·` granularity and the `f1 ≤ f2` adjustment are PG's (`numeric.c select_div_scale`); they
make `1/3 → rscale 20` (f1=1 ≤ f2=3 ⇒ qweight −1 ⇒ 16+4) and `10.0/4.0 → rscale 16`
(f1=10 > f2=4 ⇒ qweight 0, then max with s=1). This is the single hardest function to keep
byte-identical — it is pinned with division fixtures (`1/3, 2/3, 1/7, 10/4, 1/8, 100/7`).

**Division itself** (`value1 / value2`, value2 ≠ 0): with `E = rscale + s2 − s1`, form the
integer pair `N`, `D`: when `E ≥ 0` (the usual case, `rscale ≥ s1`) `N = |C1| · 10^E` and
`D = |C2|`; when `E < 0` — only possible when `s1` exceeds the 1000-digit clamp above, so the
quotient has *fewer* fractional digits than the dividend — `N = |C1|` and `D = |C2| · 10^−E`
(the shift moves to the divisor; it is never a wrapped unsigned shift). Then `q = N div D`,
`r = N mod D`, and **`if 2·r ≥ D: q += 1`** (half away, §3) — so `5e-1001 / 1` rounds up to
`1e-1000` and `4e-1001 / 1` to `0`, as PostgreSQL. Result = `(neg1 XOR neg2, q, rscale)`,
normalized.
The [Go short division path](go-typed-execution.md#exact-decimal-avg-finalization)
can compute each quotient limb directly when the scaled divisor fits
in 64 bits. It retains the same exact remainder for rounding.
The TypeScript core can use short division for one or two base-10⁴
divisor limbs. Each partial dividend is below 10¹² and the quotient
digit is below 10⁴. A nonintegral quotient is at least 10⁻⁸ from an
integer, enough to take its floor exactly in binary64. The leading
group for scale selection can be taken directly from the top two limbs,
padding missing digits with zero.
Division/modulo by zero traps **`22012`** (the integer trap, reused).

**Overflow.** A constrained result (a `numeric(p,s)` column/CAST target) traps `22003` by the
§2 store check. An unconstrained result traps `22003` only at the §2 format caps — too many
integer digits for any operation; too large a scale for input (multiplication instead rounds,
§2). So `+ − * /` carry `errors = [22003]` and `div`/`mod` also `22012`; unary `neg` cannot
overflow (`errors = []`). `round(x, n)`'s carry can push a value at the integer-digit cap over
it (`round` of a 131072-nines integer), trapping `22003` like PG. The trap boundary is the
*result*, mirroring the integer rule ([functions.md](functions.md) §7).

## 5. Comparison and ordering

`decimal × decimal` compares by **exact value** ([compare.toml](../types/compare.toml),
`via = "none"`): align scales (multiply the lower-scale coefficient up — exact, no rounding),
then compare by sign then magnitude. So **`1.5 = 1.50` is true**, and order is numeric
(`−10 < −1 < 0 < 0.5 < 1 < 10`), NULLs last (the PG model — [types.md](types.md) §4). Equality
is **not** structural: two values equal in value but different in display scale are equal,
which is why dedup/`DISTINCT`/`GROUP BY` must key on a **value-canonical** form (strip trailing
*fractional* zeros, reducing scale: `1.50 → 1.5`, `100 → 100` unchanged), never the stored
`(coeff, scale)`. `integer × decimal` promotes the integer to decimal first
(`via = "promote-to-decimal"`), so `int_col = 1.5` is well-typed and simply never matches; a
`decimal × text` pair is a `42804` type error. `IS [NOT] DISTINCT FROM` is the same value
comparison with NULL treated as a comparable value (always definite).

## 6. Literals, casts, rendering, keys, cost

- **Literals** ([grammar.md](grammar.md) §14): a `.`-bearing numeric literal — or any
  significand carrying a scientific `e`-notation exponent (`5e2`, `1.5e3`, `1.5e-3`; an exponent
  makes even a point-free literal a decimal) — is an *untyped decimal constant* with its written
  scale, adapting to context like an integer literal ([types.md](types.md) §6). For an exponent
  the scale is `max(0, frac_digits − exponent)` and the value shifts by `10^exponent` (PG
  `numeric.c`). Into a `numeric(p,s)` target it rounds to `s` + precision-checks; with no decimal
  context it keeps its scale; a literal over the §2 format caps (integer part over
  `max_int_digits` digits, or scale over `max_scale`) traps `22003` at resolve (PG `numeric_in`).
- **Casts** ([casts.toml](../types/casts.toml)): `int → decimal` **implicit** (lossless, scale
  0); `decimal → int` **explicit** only (round to scale 0 half-away, then range-check, `22003`)
  — **stricter than PG**, which assignment-casts numeric→int. Unlike the integer narrowings
  (assignment casts that store the exact value or trap, [types.md](types.md) §5), decimal→int
  rounds, so jed will not do it silently on storage.
  Re-scaling to a target typmod (`CAST(x AS numeric(p,s))`) is the §2 store coercion.
- **Rendering** (conformance tag **`D`**, [conformance.md](conformance.md) §1): the canonical
  text is an optional `-`, the integer digits (no leading zeros beyond a single `0`), and —
  iff `scale > 0` — a `.` and **exactly `scale`** fractional digits (zero-padded). So `1.50`
  renders `1.50`, `0.00` renders `0.00`, `-0.013` renders `-0.013`, scale-0 `123` renders
  `123` (no point). Matches PG's display; a determinism surface every core must reproduce.
- **Key encoding** ([encoding.md](encoding.md) §2.5, `decimal-order-preserving`): authored but
  **unexercised** this slice — a decimal `PRIMARY KEY`/index key is rejected `0A000` (the
  text-PK precedent). The on-disk **value** codec (type code 6 through v73, the
  `decimal` class and type directory entry from v74, [format.md](../fileformat/format.md)) is what
  lands now.
- **Cost** ([cost.md](cost.md) §3 "`decimal_work`"): a decimal compare/arith node charges its
  uniform `operator_eval` **plus `decimal_work` × (W − 1)**, W being the operation's work in
  base-10⁴ digit groups (add/sub/compare/mod scale with the larger aligned operand; mul/div
  with the *product* of the operands' group counts). Small values (≤ 4 aligned digits) have
  W = 1 and charge nothing extra — pre-existing `# cost:` assertions are unchanged — while
  the quadratic big-value operations the §2 caps now allow accrue cost proportional to their
  real limb work, charged *before* the work runs so a cost ceiling (cost.md §6) aborts ahead
  of it (CLAUDE.md §13).

## 6a. The fixed-width stored form for `numeric(p,s)`

The self-describing decimal codec is a variable-width value: `flags ‖ scale ‖ ndigits ‖ base-10⁴
groups` behind a directory entry and a tag ([../fileformat/format.md](../fileformat/format.md) *Value
codec*). For a column declared `numeric(p,s)` most of that is redundant — every stored value already
has scale `s` and at most `p` digits (§2) — and the variable region costs a directory lookup per
read.

**The rule (format v51, widened in v61).** A table column declared `numeric(p,s)` with `p ≤ 38`
stores each value as its **unscaled integer** `u = value × 10^s` in a fixed-width slot of the leaf's
fixed-width region — 2 bytes for `p ≤ 4`, 4 for `p ≤ 9`, 8 for `p ≤ 18`, and (v61) **16 for
`19 ≤ p ≤ 38`** — with NULL in the column's null bitmap, exactly as an integer column. The value read
back is `u × 10^−s` at display scale `max(s, 0)` (§2): for `s ≥ 0` the coefficient `u` at scale `s`;
for a negative scale the integer `u · 10^|s|` at scale 0. The slot rule holds for any scale, so a
negative scale or one above the precision (§2, v61) takes the slot its precision names. The byte
contract is [../fileformat/format.md](../fileformat/format.md) *Fixed-width column slot*. This slot
rule is the preloaded `decimal` entry's rule from typmod to stored width, which the cores read
where they choose a column's slot ([layout-classes.md](layout-classes.md) §13.7 7h item 2, §14
item 11). A host type naming the `decimal_io` codec takes the same slot by the same rule for a table
column declared `(p,s)` (format v89, [host-types.md §2.1](host-types.md),
[builtin-registration.md §7](builtin-registration.md) step 7f).

- *Lossless:* a constrained column coerces every stored value to `(p,s)` before it is written (§2),
  so the unscaled integer and the declared scale are the whole value. `|u| < 10^p ≤ 10^38 < 2^127`
  fits the slot.
- *Invisible to SQL:* the column is a `decimal` everywhere — comparison, arithmetic, result scales,
  rendering, casts, and errors are unchanged, and [`types/decimal_fixed_width.test`](../conformance/suites/types/decimal_fixed_width.test)
  is PostgreSQL-oracle-clean. Only the bytes, the file size, and the `page_read` count of a scan
  over such a table change.
- *Every bit pattern is a value.* A reader does not range-check a slot, as it does not range-check
  an integer column. A slot whose magnitude is `10^p` or more is a value outside the column's
  typmod — the integrity check's `typmod_violation`
  ([integrity-check.md](integrity-check.md) §3), not `XX001`. A fixed slot cannot hold a value at
  another scale, so that half of the decimal typmod check applies only to a variable-width column.

**The 16-byte slot (v61).** The slot body is the 128-bit two's-complement unscaled integer,
big-endian with the sign bit flipped — the `i16`/`i32`/`i64` integer body at width 16. Each core
converts between it and a decimal by hand: Rust through `i128`, Go through a two-word (`hi`, `lo`
`uint64`) magnitude, TS through four 32-bit words — the 8-byte slot's two-word path widened, still
with no `bigint` on the value path (§7 trap 5). Writing splits the coefficient's magnitude into the
words exactly. Reading can use short division to build decimal digits or
keep the signed words through [typed execution](go-typed-execution.md#fixed-width-decimal-inputs)
until a logical decimal is needed. No bignum library is
involved and no value path changes: comparison, arithmetic, `decimal_work`
and the memory payload are the logical value's. A 16-byte slot region is always the plain **kind 0**
fixed-width region: base plus offsets (kinds 1 and 6), which the 2-, 4- and 8-byte slots take, does
not apply to it (a kind 1 or 6 region on a 16-byte slot column is `XX001`). Their measure and
offsets are 64-bit throughout every core, and taking them to 128 bits is a follow-on
([TODO.md](../../TODO.md)); the plain region already reads with no directory entry, tag, or group
fold.

**What keeps the self-describing codec.** A column declared `numeric(p,s)` with `p ≥ 39`, and an
unconstrained `numeric` column (which has no fixed scale); a decimal field of a composite, an array
element, a range bound, and a `jsonb` number, whatever their typmod; a column's constant `DEFAULT`
in the catalog; the MCV and histogram values of a column's statistics entries; and an overflow
chain's payload. Keys are unchanged (§6): a `numeric(p,s)` primary
key or index entry is still the value-based `decimal-order-preserving` body, so `1.5` and `1.50`
remain one key.

**`ALTER COLUMN … TYPE`.** A column's stored class follows its precision, so a type change can move
it between slot widths or between the fixed and variable classes. [alter.md](alter.md) §3.3 already
re-encodes every value and re-packs every leaf for any type change, so no further rule is needed.

**What it does not change.** Key encoding, statistics (their widths are key-encoding widths), the
estimator's inputs other than a table's actual page count, the spill scratch codec, the query-memory
size schedule, and `decimal_work`: all are defined on the logical value, not on the stored column
form. No corpus `# cost:` moved when the format landed, nor when v61 added the 16-byte slot.

**Measured** (200,000 rows, two `numeric(12,2)` columns beside two `bigint` and two `integer`,
file-backed): the two decimal columns went from about 13 bytes per value to 8, and the file from
13.1 MB to 11.0 MB, byte-identical in the three cores. A fixed slot is read with no directory entry,
tag, or group fold, so the decimal benchmark lanes got faster in every core
([benchmarks.md](benchmarks.md) §11 has the table): in Rust by 9–26% on every lane (`SUM` 9.6 → 7.5
ms, top-N 9.7 → 7.2), in TS by 20–40% on most (`SUM` 30 → 20, `AVG` 31 → 18), and in Go clearly on
`SUM` and `AVG` (6.9 → 5.3) with the other lanes inside that machine's noise.

**Measured, v61** (the `decimal_wide_*` lanes: 200,000 rows, two `numeric(24,4)` columns with amounts
up to about 1.2e12, file-backed; alternating base and v61 runs, p50 in ms, [benchmarks.md](benchmarks.md)
§11 has the table): the 16-byte slot reads faster than the variable-width form in Rust (`SUM` 9.1 →
8.4, `AVG` 9.0 → 7.6, top-N 9.9 → 9.2) and in Go on the filter, arithmetic and top-N lanes (18.4 →
16.3, 30.7 → 25.0, 18.0–18.9 → 15.3; `SUM` and `AVG` unchanged), and is unchanged in TS within noise,
where the slot builds its coefficient by short division. The file grows: the ledger went from 6.8 MB
to 7.9 MB, since a plain 16-byte slot is wider than the 10–12 bytes those values take in the
variable-width form. Base plus offsets for the 16-byte slot would recover the size; it is the
follow-on recorded in [TODO.md](../../TODO.md).

## 7. Determinism traps (the cross-core checklist)

1. **Display-scale preservation** — `1.50 ≠ 1.5` in display; carry scale in the value, render
   exactly `scale` fractional digits. A core that "normalizes away" trailing zeros diverges.
2. **Division scale + rounding** — the #1 risk; reproduce `select_div_scale` (§4) and the
   `2·r ≥ |C2|` half-away test identically; pin with fixtures.
3. **Negative zero** — force `neg = false` on any zero coefficient in *every* constructor
   (literal, `1.0 − 1.0`, `−0.4` rounded to `0`, `×0`).
4. **Half-away edge** — `2·r == 10^d` rounds up in magnitude for both signs (`±0.125 → ±0.13`);
   use the exact-integer test, never a float compare.
5. **TS** — use `Uint32Array` limbs, never `bigint`, on the value path (bigint only as a test
   oracle), so all three cores run the same steps.
6. **Limb ⇄ base-10⁴ regroup** — exact and identical for the on-disk codec.
7. **Literal parse** — `1.50`, `1.`, `.5`, leading/trailing zeros, the digit cap → identical
   `(neg, coeff, scale)` in all three lexers; cap overflow → `22003`.
8. **Value vs structural equality** — `WHERE`/`DISTINCT`/`GROUP BY` use value equality (§5),
   never the stored `(coeff, scale)`; the value-canonical key gives `1.5` and `1.50` one bucket.
9. **Mixed int/decimal promotion** — `int ⊕ decimal` promotes identically and is
   order-independent for the result scale.
10. **`%` sign & truncation** — remainder takes the dividend's sign with a toward-zero
    quotient, matching the integer `%` convention (one mental model).
11. **`decimal_work` group counts** — W is computed from the *logical* significant-digit
    counts in base-10⁴ groups ([cost.md](cost.md) §3), never from a core's internal limb
    count (Rust/Go hold base-10⁹ limbs, TS base-10⁴ — limb counts differ, group counts do
    not); division's W uses the same `select_div_scale` as its result.

## 8. Transcendentals — `sqrt` / `ln` / `exp` / `log` / `power` (exact, in-contract)

The exact-numeric transcendentals over `decimal`/`numeric` — `sqrt(x)`, `ln(x)`, `exp(x)`,
`log(x)` / `log10(x)` (base 10), `log(base, x)` (arbitrary base), and `power(base, exp)` /
`pow(base, exp)` (`pow` is PG's alias) — are the deferred follow-on named in
[float.md §8](float.md). They are the **opposite** of the *float* transcendentals: the float
ones (`exp`/`ln`/`pow`/…) ride the `R`-tag ULP exemption (each core's libm differs by an ULP),
but `decimal` is **in-contract** — it cannot ride that exemption (CLAUDE.md §8). So these are a
**hand-rolled, byte-exact port of PostgreSQL `numeric.c`** (`sqrt_var` / `ln_var` / `exp_var` /
`log_var` / `power_var` / `power_var_int`), computed entirely in the §1 limb arithmetic, and the
three cores agree **byte-for-byte** by construction (`expr.numeric_transcendental`,
[../conformance/suites/expr/numeric_transcendental.test](../conformance/suites/expr/numeric_transcendental.test)).
The function/operator rows are in [../functions/catalog.toml](../functions/catalog.toml);
the kernels are the irreducibly-per-language code §5 forbids codegenning, so they live hand-written
in each core's decimal module.

**Algorithms (PG-faithful).** `sqrt_var` is an exact big-integer square root (a hand-rolled
Newton `isqrt` over the limb magnitude — jed's own routine, not PG's Karatsuba, since only the
*result* (`floor(√n)` to the chosen guard) is a contract, not the path) then a half-away round.
`exp_var` is the range-reduced Taylor series `1 + x + x²/2! + …` (halve `x` into ≈[−0.01, 0.01],
sum, then re-square). `ln_var` reduces `x` into (0.9, 1.1) by repeated `sqrt`, then sums the
`atanh` series `2·(z + z³/3 + z⁵/5 + …)` with `z = (x−1)/(x+1)`. `log_var(base, num)` is
`ln(num)/ln(base)`; one-arg `log`/`log10` is `log(10, x)`. `power_var` routes an integer exponent
that fits `int32` to `power_var_int` (binary exponentiation) and everything else to
`exp(exp·ln(base))` — a **negative base** there insists on an exponent that is integral *by
value* (the integers past the `int32` gate still arrive here: `power(-1.0, 2147483649)` is
`-1.0000000000000000`, never the complex-result error), computes over `|base|`, and takes the
sign from the exponent's parity (odd → negative; a zero result stays positive), exactly PG's
`power_var` (`suites/expr/decimal_power_negative_base.test`).

**Result scale.** As in PG, the result targets at least **`NUMERIC_MIN_SIG_DIGITS` = 16**
significant digits and never falls below the input's display scale, clamped to
`NUMERIC_MAX_DISPLAY_SCALE` = 1000 (`max_precision`). So `sqrt(2.0)` → `1.414213562373095`
(15 fractional digits), `ln(2.0)` → `0.6931471805599453` (16), `power(2, 10)` →
`1024.0000000000000` (13). The intermediate computations carry guard digits (PG's `local_rscale`
formulas, reproduced exactly) and the final result is rounded half-away (§3) to the chosen scale,
then cap-checked (§2).

**Determinism — no libm on the value path (the load-bearing decision).** PG's `numeric.c` uses
floating-point `log`/`log10` *inside its scale estimates* (`estimate_ln_dweight`,
`power_var_int`). Those libm calls are **not** cross-core deterministic (Rust's, Go's, and V8's
`ln`/`log10` differ in the last ULP), and an `(int)`-truncated estimate near a boundary could pick
a *different result scale* in different cores — a cross-core divergence in an in-contract type. So
jed **removes every libm transcendental from the estimates**:

- The `dweight` estimate (`estimate_ln_dweight`) is computed **exactly** — branch 1 (0.9 ≤ x ≤ 1.1)
  is the decimal weight of `x − 1`; branch 2 is the decimal weight of a low-precision **exact** `ln`,
  adjusted from floor to PG's trunc-toward-zero (`dweight + 1` when negative). `power_var_int`'s
  `log10(base)` weight estimate is computed as `ln(base)/ln(10)` in exact decimal.
- The estimates PG derives from a *plain* `decimal → double` conversion
  (`numericvar_to_double_no_overflow`) are **kept** as f64, because that conversion is
  `strtod`(canonical-decimal-string), which is **correctly rounded** — and therefore identical in
  every core (Rust `parse::<f64>`, Go `strconv.ParseFloat`, JS `Number`). One correctly-rounded
  multiply (`× log10(e)`) and the `(int)` truncation are deterministic too.

The payoff: jed's chosen scale **matches PG** in the overwhelming majority of inputs *and* is
cross-core byte-identical **always**. A rare boundary where the *true* floor differs from PG's f64
estimate is a documented divergence (handled by an override, never a cross-core break); the
conformance corpus avoids such boundaries, and a broad randomized oracle sweep (sqrt/ln/log near
`e^k` and near 1, exp/power across magnitudes, negative bases) finds **zero** divergences.

**Domain errors (PG-exact).** `sqrt` of a negative, `0 ^ (negative)`, and a negative base to a
non-integer power trap **`2201F`** (`invalid_argument_for_power_function`); `ln`/`log` of zero or a
negative trap **`2201E`** (`invalid_argument_for_log`); an `exp`/`power` result outside the numeric
format traps **`22003`**. Like `decimal` generally (§2), these are **finite-only** — there is no NaN
or ±Infinity to produce.

**Argument resolution — an integer takes the numeric kernel (a documented divergence from PG).**
An integer argument, constant or value, resolves to these rows through the argument-coercion pass
([arg-coercion.md](arg-coercion.md)): `sqrt(2)` → `1.414213562373095`, `power(2, 10)` →
`1024.0000000000000`. PostgreSQL instead casts `int → double precision` and returns a float8 value
(ledgered in `oracle_overrides.toml`; arg-coercion.md §6 weighs the choice). A *decimal* literal
resolves to the numeric kernel directly (`sqrt(4.0)` → `2.0000000000000000`, matching PG), and a
mixed integer/decimal pair takes it too (`power(2.0, 3)`, `log(2, 8.0)`, as in PG).

**Cost and allocation.** Each SQL call charges one `operator_eval` plus the guarded
`decimal_transcend` work in cost.md §8. The exact step sites are:

| Site | rscale | Current operands |
|---|---|---|
| Each public numeric entry (`sqrt`, `exp`, `ln`, `log10`, binary log/power) | 0 | its arguments |
| Nonzero, nonnegative square-root kernel before scaling/isqrt | requested rscale | input |
| Exponential kernel before range reduction and initial Taylor terms | requested rscale | input |
| Each nonzero exponential Taylor term, before accumulation/multiply/divide | local rscale | result, term, reduced input |
| Each compensating exponential square | requested rscale | result |
| Logarithm kernel entry | requested rscale | input |
| Each logarithm range-reduction root | local root rscale | current input (square-root rule) |
| Each logarithm series iteration, including the final zero term | local rscale | result, running power, squared ratio |
| Each integer-power loop after shifting a nonzero mask | result rscale | current base product, result |

Only the square-root-kernel step uses the extra bit-length multiplier. Single-arg
`log` routes to `log10`, which calls binary log with base 10; both entry steps
charge. Preliminary ln/log10 estimates and the integer-exponent guard call the
same metered kernels. Checks and successful steps charge before doing work and
reserve `8 * D` bytes from the shared scalar allowance ([memory.md](memory.md)).
Cost or allocation errors propagate through all recursive helpers; no numerical
fallback swallows a resource failure. Direct value-only Decimal methods retain
their existing API; SQL uses the metered entry points.
