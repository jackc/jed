# Array types — design

> `T[]`: a **structural** array type over any existing element type — constructed with
> `ARRAY[…]` or the `'{…}'` literal, subscripted `a[i]` (1-based), compared element-wise,
> stored compactly, and rendered/parsed as `{…}` text. Arrays are the **second container
> axis** after composite (row) types and reuse ~80% of that foundation (the open `Type`, the
> recursive value codec, element-wise comparison, the large-values spill path). This doc is the
> contract all three cores implement in lockstep (CLAUDE.md §2); the grammar is in
> [../grammar/grammar.ebnf](../grammar/grammar.ebnf) + [grammar.md](grammar.md), the byte layout
> in [../fileformat/format.md](../fileformat/format.md) (`format_version` 10), the key encoding
> in [encoding.md §2.11](encoding.md), the cost contract in [cost.md §3](cost.md), and the
> container framing in [composite.md](composite.md) + [extensibility.md §4.1](extensibility.md).
> PostgreSQL semantics are the default (CLAUDE.md §1) and must be pinned against the live
> `postgres:18` oracle — several array NULL/comparison rules are subtle (§5, §6).
>
> **Status: S0–S5 landed.** Declarable + storable `T[]` columns (scalar elements), the `ARRAY[…]`
> constructor and `'{…}'`/`::` literal, `array_out`, the compact value codec, subscripting `a[i]`,
> and btree-NULL comparison / ordering / DISTINCT / whole-value `IS NULL` are implemented across all
> three cores at **`format_version` 10** with byte-identical goldens (`rust == go == ts == ruby` —
> `array_table.jed`) and oracle-checked conformance suites (`types/array.test`, `types/subscript.test`).
> **S5 added multidimensional values, custom lower bounds, and array slices `a[m:n]`** (`types/array_multidim.test`,
> `types/array_slice.test`): the codec header's `ndim`/`dims`/`lbounds` is now exercised (the golden's
> row 4 pins a 2-D value + a custom-lower-bound value, still `format_version` 10 — a pure unlock, §10.7).
> The decisions in §10 are ratified; the per-slice delivery is §12. Array-of-composite elements,
> arrays in keys, and the function/operator surface ([array-functions.md](array-functions.md)) have
> landed since, and element typmods (`numeric(p,s)[]`, `varchar(n)[]`, `timestamp(p)[]`,
> `interval(p)[]`, §13) at `format_version` 59. Still `0A000`: a composite-element array as a key (§12).

Arrays are the **second user-facing container type** and the axis the composite (row) type
already cleared the way for. Where composite added a *nominal* arm to the open type system
(a `CREATE TYPE`-named, catalog-resident `Composite(ref)`), an array is a **structural** type
constructor — `i32[]` exists for every element type with no DDL, derived on demand, the
element type carried inline. The cross-core contract is the same one composite established: not
"the data table is byte-identical" (scalars) but "the **recursive** codec / comparator /
NULL-rule / text-I/O is byte-identical," hand-written per core (CLAUDE.md §5 forbids
codegenning it), policed by golden fixtures + corpus entries (CLAUDE.md §8). Because every
method is **derived** from an element type that is already cross-core-identical, that
byte-identity holds *by construction*, and an array value is **self-describing and portable**
(its element type lives in the column's catalog type, so any jed can read a file containing it).

## 1. Surface

```sql
CREATE TABLE t (id i32 PRIMARY KEY, xs i32[], tags text[])
INSERT INTO t VALUES (1, ARRAY[10, 20, 30], ARRAY['a', 'b'])
INSERT INTO t VALUES (2, '{40,50}', '{}')
SELECT id, xs, xs[1], tags FROM t ORDER BY xs
SELECT * FROM t WHERE xs = ARRAY[40, 50]
```

- **Structural type, dimension-agnostic.** `i32[]` is "array of `i32`" — there is no DDL to
  create it and no catalog entry for it; it exists the moment its element type does (§2). Matching
  PostgreSQL exactly (CLAUDE.md §1), **array shape (number of dimensions, per-dimension lengths,
  lower bounds) is a property of the *value*, not the type**: the same `i32[]` column may hold a
  3-element array in one row and a 2×2 array in another, and a declared size like
  `i32[3]` enforces nothing. This is the one place arrays relax "strict static" (CLAUDE.md §4) —
  but only on *shape*; the **element type stays static and strictly enforced** (an `i32[]` never
  holds a `text` element), which is the part of §4 that matters. See §10.1.
- **Element type** is any *existing* type — a built-in scalar or a previously-defined composite —
  **except another array** (PG-faithful: multidimensionality is a value property, *not*
  array-of-array; §2). An unknown element type is `42704`.
- **Type-name spellings.** The canonical spelling is **`T[]`** (the element's canonical name +
  `[]`). `T[][]` (a multidim declaration — same type) normalizes to it, as in PostgreSQL.
  Each bracket pair can contain an unsigned integer through 2147483647, as in `T[2][][3]`.
  The SQL-standard spellings `T ARRAY` and `T ARRAY[n]` allow at most one size and require
  the number if brackets are present. All sizes are documentation only. The resolved
  type always **renders** and reports (`# types:`) as `T[]` regardless of any value's
  dimensionality — one canonical name per type (determinism, [types.md §2](types.md)).
- **Expression constructor and text literal.** `ARRAY[e1, e2, …]` (the expression constructor — elements are
  arbitrary expressions, unified to one element type by the rule every common-type site uses,
  `COALESCE`'s included ([types.md §4](types.md)): integers promote to the widest, an integer beside a
  `decimal` gives `decimal` (`ARRAY[1, 1.5]` is a `decimal[]`, each integer converted scale-0), `f32`
  beside `f64` gives `f64`, an integer or `decimal` beside a float gives the float (each converted by
  its implicit cast, [float.md §6](float.md): `ARRAY[1.5::f64, 2]` is `{1.5,2}`), and a pair that
  rule rejects — `i32` beside `text` — is `42804`; in the nested form `ARRAY[ARRAY[…], …]` the
  sub-arrays unify as two array types do at any common-type site, [types.md §4](types.md), so
  `ARRAY[ARRAY[1::i32], ARRAY[2::i64]]` is an `i64[]` and `ARRAY[ARRAY[1], ARRAY['a'::text]]` is
  `42846` *ARRAY could not convert type text[] to i64[]*) and the `'{…}'` text literal coerced by a
  named type (`'{1,2,3}'::i32[]`, `i32[] '{1,2,3}'`). `ARRAY[]::i32[]` is the empty array;
  `'{}'` is the empty array (zero elements, `ndim = 0` — §4).
- **Subquery constructor.** `ARRAY(query_expr)` takes exactly one column (`42601` otherwise),
  keeps its element type, typmod and collation, and collects its rows in query order, including
  duplicates and SQL NULLs. Specify `ORDER BY` inside the query to fix the order. Zero rows give
  the typed empty array `{}`. Scalar elements get a one-based dimension. Array inputs stack
  under one new one-based outer dimension, following [aggregates.md §23](aggregates.md)
  including its checks for NULL (`22004`), empty or mismatched shapes and lower bounds (`2202E`),
  and a seventh dimension (`54000`). The ordinary subquery rules apply to correlation, first
  use, cost and the memory charged for the inner rows ([grammar.md §26](grammar.md)).
- **Subscripting** `a[i]` reads the *i*-th element, **1-based**, returning the element type;
  an out-of-bounds or NULL subscript yields **NULL**, never an error (PG; §6).
- **NULL at three levels, all distinct** (PG): a **NULL array** (the whole value is SQL-NULL), an
  **empty array** `{}` (a non-NULL array of zero elements), and an array with **NULL elements**
  (`{1,NULL,3}` — a non-NULL array; `IS NULL` is FALSE).
- **Comparison** `= <> < <= > >=` is element-wise (PG `array_cmp` / `array_eq`), with **btree
  semantics for NULL elements — NOT the 3VL rule composite uses** (§5). `IS NULL` / `IS NOT NULL`
  test only the whole value, **not** element-wise (the contrast with composite's all-fields rule;
  §5).
- **Arrays are declarable and storable from S2; never keyable this slice.** An array `PRIMARY
  KEY` / index / `UNIQUE` column is rejected `0A000` (§8) — the order-preserving key encoding is
  authored ([encoding.md §2.11](encoding.md)) but not exercised, the same staged narrowing
  text/decimal/bytea/composite keys carry.

## 2. The open type system — `Type { Scalar | Composite | Array }`

Composite opened the type system; arrays add the **third arm**, and a **structural** one:

- `Type = Scalar(ScalarType) | Composite(CompositeRef) | Array(Box<Type>)`.
- `Array` carries its **element `Type` inline** (a boxed/owned recursive `Type`), *not* a catalog
  reference. This is the structural↔nominal split decided in design: composite is nominal (two
  same-shaped composites are distinct types, identified by catalog id+name), arrays are structural
  (two `i32[]` are the same type because their element types are equal). It matches PostgreSQL
  observably — PG materializes a companion array type per element (`typarray`/`_int4`), but array
  type identity in PG is a **bijection on the element type** (exactly one array type per element,
  no surface to name or distinguish a second), so a structural representation computes the
  identical identity; the materialization is an implementation detail jed need not mirror (§10.2).
  (Rust `enum Type` gains `Array(Box<Type>)`; Go a tagged `Type` with an `Elem *Type`; TS a
  `{kind:"array", elem:Type}` union arm.)
- The element type is constrained to **`Scalar | Composite`** — *not* `Array` — because
  multidimensionality is a value property (§4), not array-of-array. `i32[][]` parses to
  `Array(Scalar(i32))` with a *value* `ndim` of 2, never `Array(Array(i32))`. (A future
  array-of-array, if ever wanted, would be a deliberate divergence from PG and is **not** this
  axis.) The composite may be an anonymous record — `ARRAY[ROW(…)]`, PostgreSQL's `record[]` — which
  is a query value and a derived relation's column but never a stored type
  ([composite.md](composite.md) §13).
- An array **value** is `Value::Array { ndim, dims, lbounds, elements }` (Rust) / a `ValArray`
  kind holding a pointer so the flat Go `Value` struct stays `==`-comparable — array equality and
  hashing forced through the structural path, never raw `==` (the rule `Decimal`/`Composite`
  already follow) / a `{kind:"array", …}` TS arm. `elements` is the flattened row-major element
  list (length = product of `dims`); NULL elements are real `Value` NULLs of the element type.

The element `Type` resolved for a column lives in the column's catalog entry (§3); the integer-only
`ScalarType` accessors never receive an array.

## 3. Catalog & on-disk format (`format_version` 10)

Arrays need **no new catalog section** (the structural payoff — contrast composite's type-definition
chain): an array column encodes its element type **inline** in its catalog column entry, recursively.
The on-disk shape (full byte layout in [../fileformat/format.md](../fileformat/format.md)):

- **A new `type_code = 15` ("array").** Codes 1–13 were then the scalars, 14 composite-by-name
  ([composite.md §3](composite.md)); **15** was the next free. An array column stores `type_code =
  15` followed by an **element type descriptor**, recursively — since `format_version` 74 the
  element's **type reference** ([../fileformat/format.md](../fileformat/format.md) *Type reference*):
  - `26 ‖ u16 type_index ‖ i32 typmod` for a scalar element (a preloaded or host type, named by its
    *Type directory entry*), `14` + `name_len u16` + name for a composite element, `21`/`22` + name
    for an enum or domain element, `15` for a nested-array element (**deferred `0A000` this slice** —
    never emitted in v1).
  This reuses the per-type catalog framing exactly — the same reference a column of the element type
  carries, one level down.
  - **`format_version` 59** — the element **typmod** (§13): every descriptor carries the element's
    typmod — an array column's, an array-typed composite field's, and a domain base's. Through v73 it
    was the scalar code's own typmod slot (text's `u32` length, decimal's `u16 precision ‖ u16
    scale`, …), so `text[]` and `numeric[]` descriptors grew at v59; from v74 it is the reference's
    `i32` typmod, packed as a column's is (`−1` for an unconstrained element).
- **No persisted array-type entry, no array-type id.** Because the type is structural and the
  element descriptor is inline, an array file is self-describing with no extra catalog object —
  *more* portable than composite (which persists a field list) and far simpler than PG (no
  `typarray` id stability across the byte-exact cores).
- **The column collation (`format_version` 36).** A `text[]` column with a non-`C` collation
  ([collation.md §1](collation.md)) sets the array entry's `flags` bit6 `has_collation` and appends
  the name (`u16` length + UTF-8) after the element descriptor — a text column's bit and name, one
  level down. The bit on any other array is `XX001`.
- **`format_version` 10** was a clean break (the v10 reader rejects v9 and earlier, as v5/v6/v9 did).
  All existing `.jed` goldens regenerate at the bump (the version byte; array columns appear only in
  new goldens).

## 4. Value codec — the compact body

**Shape validation.** A checked host constructor ([api.md §5](api.md)) and
the SQL builders use the same shape rules. Check the number of dimensions
first (at most six, `54000`). Each dimension needs one lower bound and a
positive integer length. The product must equal the flat row-major element
count, including NULL elements. The sole empty shape has zero dimensions,
zero lower bounds and zero elements. A mismatch is `2202E`. Check the product
without overflow or allocation based on unverified lengths. At most
134217727 elements are allowed (`54000`). Lower bounds are signed 32-bit
integers and a newly specified lower bound plus its length must fit in i32
(`54000`). Reject fractional or non-finite shape components with `2202E`.

When stacking arrays, check the new rank, size and bounds before flattening. Preserve
the inner bounds and the operation's own rules for NULL, empty and
mismatched inputs. A raw array parameter or host result must have a valid
shape too. Existing values can include the last i32 subscript produced by
`array_prepend` ([array-functions.md §3.2](array-functions.md)). Preserve
that subscript on round-trip. Stacking creates a new shape, so it checks
the exclusive upper bound on every dimension, including inner ones (§7).
Shape validation needs only the dimension metadata and element count.
Element type checking stays with the receiving parameter or result type.

The design target is **compact**: an array of fixed-width elements pays **zero per-element
overhead** (no length prefix, no per-element presence tag, no inline element-type tag). This falls
out of reusing composite's "split the per-type codec into `tag-byte + body`, recurse on the body"
refactor ([composite.md §4](composite.md)): an array body is a small header + a shared null bitmap
+ concatenated element **bodies**. Because the element type comes from the **schema** (§3), the
value stores no element-type tag (unlike PG's per-array `elemtype` Oid), and fixed-width element
bodies are self-delimiting by width.

An array **value body** (after the shared `0x00` present / `0x01` whole-value-NULL presence tag) is:

```
ndim   u8        dimension count; 0 = empty array; ≤ 6 (PostgreSQL MAXDIM)
flags  u8        bit 0 = HAS_NULLS; bits 1–7 reserved, must be 0
per dimension d in [0, ndim):
   len_d  u32 BE    element count along dimension d (≥ 1)
   lb_d   i32 BE    lower bound of dimension d (default 1), two's-complement
null_bitmap        ceil(N/8) bytes, present ONLY if HAS_NULLS; N = product(len_d)
element bodies     each PRESENT element's value-codec BODY, no presence tag, row-major
```

- The **null bitmap** is `ceil(N/8)` bytes, **MSB-first** (element *i*'s NULL bit is `0x80 >> (i %
  8)` of byte `i / 8`) — the same bit order composite pins. A set bit = that element is NULL and
  contributes **zero** body bytes. Unlike composite (whose field bitmap is *always* present), the
  array bitmap is **gated behind `HAS_NULLS`**: the common all-non-null array pays no bitmap bytes —
  justified because array element counts are unbounded, so the no-null fast path matters (composite
  field counts are tiny and schema-bounded).
- A **present** element is written **without its own presence tag** (the bitmap carries presence) —
  the same `tag-byte + body` split composite uses, recursing on the body half. A **fixed-width**
  element (`int*`/`uuid`/`timestamp*`/`float*`/`bool`) is its raw fixed-width body — **no prefix**.
  A **variable-width** element (`text`/`bytea`/`decimal`) carries only its *own* intrinsic length
  framing (text/bytea's varint length, decimal's internal structure) — the element type's framing,
  not array overhead. A composite element body is its recursive composite body ([composite.md
  §4](composite.md)).
- An **empty array** (`{}`) is `ndim = 0`, `flags = 0` → the two bytes `00 00`, no dims, no bitmap,
  no elements.
- A **whole-value-NULL** array is the lone `0x01` presence tag, no body.

Worked examples, `i32[]` (element body = the `i32` value-codec body, 4 bytes BE):

| value | bytes (body, after the present tag) |
|---|---|
| `{}` | `00`(ndim 0) `00`(flags) |
| `{1,2,3}` | `01`(ndim 1) `00`(flags) `00000003`(len) `00000001`(lb) ‖ `<b(1)><b(2)><b(3)>` |
| `{1,NULL,3}` | `01` `01`(HAS_NULLS) `00000003` `00000001` `40`(bitmap: elem 1 NULL) ‖ `<b(1)><b(3)>` |
| whole-value NULL | (no body; the value is the lone `0x01` tag) |

An `i32[]` of 3 non-null elements is **22 bytes** (vs PG's ~32+); an `i32[]` of N elements is
`10 + 4N` bytes. An array is one opaque inline body that **spills via the existing large-values
overflow + LZ4 path** ([large-values.md](large-values.md)) when it exceeds `RECORD_MAX` — and a
repetitive numeric array compresses very well. Element-*internal* per-element spill is deferred; an
over-cap array uses the existing over-`RECORD_MAX` handling.

This is the **value** codec (a stored value never needs to sort), which is *why* it can use compact,
non-order-preserving fixed-width bodies. The separate order-preserving **key** encoding (§8) is what
needs self-delimiting + terminator framing.

**Updating an array column** (`UPDATE t SET xs = …`) reuses this exact store coercion — the same
`store_array` path INSERT uses — so the stored value round-trips identically (capability
`dml.update_container`). The RHS adapts like INSERT's: a bare `ARRAY[…]` constructor widens its
literal elements to a wider or float element type (the resolver is given the element scalar as the
hint), a bare `'{…}'` string literal is read via `array_in`, and a bare `NULL` becomes the typed NULL.
Any other expression must resolve to the **same** array type, or to an array of a **numeric element
that assigns** to the column's element (PostgreSQL's array assignment cast, element by element: an
`i32[]` into an `i64[]` column, an `i64[]` into an `i32[]` or `i16[]` column with `22003` for an
element out of range, an `f64[]` into an `f32[]` column — so `ARRAY[1,2]`, an `i32[]` by
[types.md](types.md) §6, stores into an `i16[]` column). A different element family, or a scalar
RHS, is `42804`. A GIN index over the column is maintained over the new value (the same per-term entry
move as INSERT/DELETE). The `ON CONFLICT DO UPDATE` conflict-action path assigns the same way, and a
`$N` parameter there takes the column's type and binds an array value ([api.md](api.md) §5,
`suites/params/containers.test`).

**`INSERT … SELECT` into an array column** follows the same rule: a projection of the column's array
type, of a numeric array whose elements assign, or an untyped `NULL`, is stored through `store_array`
(each element converted and range-checked); any other type is `42804` ([grammar.md](grammar.md) §24).
`INSERT INTO t (i64s) SELECT ARRAY[1]` stores, as in PostgreSQL.

## 5. Comparison, ordering, and NULL — PG btree semantics, NOT composite 3VL

Array comparison is **recursive / structural**, so — like composite — it is a hand-written special
case in the value module's `eq3` / `lt3` / `gt3`, not a [../functions/catalog.toml](../functions/catalog.toml)
operator row (the catalog cannot express "recurse over N elements"; CLAUDE.md §5 forbids
codegenning it). [compare.toml](../types/compare.toml) stays scalar-only. Two array values are
comparable iff they share the **same element type**; any other pair has no operator, `42883`, at
resolve time, for every comparison form (`= <> < <= > >=`, `IS [NOT] DISTINCT FROM`, `IN`, `CASE`,
`BETWEEN`). `i32[]` vs `text[]` is not comparable, exactly as `i32` vs `text` is not — and neither is
`i32[]` vs `i64[]`, `f32[]` vs `f64[]` nor `i32[]` vs `decimal[]`, **even though the scalar pairs
compare** (`i32` widens to `i64`, `f32` to `f64`, `i32` promotes to `decimal`): PostgreSQL has no
cross-element-type array operator (`integer[] = bigint[]` is its `42883`), so jed does not invent an
element-wise widening (unification at a common-type site does convert each element —
[types.md](types.md) §4, [grammar.md](grammar.md) §25). A bare `ARRAY[1,2]` is `i32[]`
([types.md](types.md) §6), so it compares with an `i32[]` column (`xs = ARRAY[1,2]`) and, as in
PostgreSQL, not with an `i64[]` one (`ys = ARRAY[1,2]::i64[]` does;
`suites/types/array_element_compare.test`).

**The load-bearing difference from composite: arrays do NOT use 3VL for NULL elements.** PostgreSQL
array comparison (`array_eq` / `array_cmp`) is built on the element type's **btree** comparison, in
which **NULL is a comparable value** (NULLs are mutually equal and sort after non-NULLs — exactly
`IS NOT DISTINCT FROM` semantics), so an array comparison **always yields a definite boolean, never
UNKNOWN**. This is the opposite of composite/row comparison ([composite.md §5](composite.md)), which
*does* propagate UNKNOWN. Implementers must **not** reuse the composite 3VL path. Pin against the
oracle (the composite `IS NULL` rule was oracle-corrected — expect the same scrutiny):

- **Equality (`=`, `<>`):** TRUE iff same dimensionality **and** lower bounds *and* every element
  pair is equal-or-both-NULL; else FALSE (oracle-pinned): `ARRAY[1,NULL] = ARRAY[1,NULL]` → **TRUE**,
  `ARRAY[1,NULL] = ARRAY[1,2]` → **FALSE**, `ARRAY[1,2] = ARRAY[1,2,3]` → **FALSE** (length differs),
  and **`'[2:4]={1,2,3}'::i32[] = '{1,2,3}'::i32[]` → FALSE** (same elements, but lower bound 2 vs
  1 — `array_eq` considers lower bounds, §10.3). `<>` is the boolean negation (not a 3VL negation).
- **Ordering (`< <= > >=`, and the ORDER BY / DISTINCT / GROUP BY sort key):** the PG `array_cmp`
  total order — element-wise over the **flattened** element order (the first element pair that is not
  "equal" decides; NULL sorts after every non-NULL, NULLs mutually equal); then **fewer total
  elements** sorts first; then smaller `ndim`; then, per dimension, smaller length, then smaller
  lower bound. This is a **total** order, so DISTINCT/GROUP BY/ORDER BY over array columns are
  well-defined, and equal-including-NULLs-and-shape arrays group together. The recursion bottoms out
  in the per-element scalar comparators (so the TS UTF-8 text-ordering trap recurses correctly for
  `text[]`) — **or, for a composite element type, in the composite *total-order* comparator** (see the
  composite-element rule below). A `text[]` compares its text elements under the comparison's
  derived collation ([collation.md §1](collation.md) — a column's frozen collation, a `COLLATE`, …),
  `C` byte order when it has none; only the order of unequal elements changes, never which arrays
  are equal. (Caveat: PostgreSQL's *single-array-column* `ORDER BY` can disagree with its own `<`
  operator on the lower-bound tiebreak — an abbreviated-key artifact; jed implements the consistent
  `array_cmp` order, so it matches PG's `=`/`<` operators and avoids that inconsistency.)
- **`IS NULL` / `IS NOT NULL` — whole-value only, NOT element-wise** (the contrast with composite's
  all-fields rule): `arr IS NULL` is TRUE iff the array value is SQL-NULL; a non-NULL array
  containing NULL elements (`{1,NULL}`) is `IS NULL` → **FALSE**, `IS NOT NULL` → **TRUE**. An empty
  array is non-NULL → `IS NULL` FALSE. (PG; oracle-pinned.)

**Composite element types — the btree rule recurses through the composite *total order*, NOT the
composite 3VL** (oracle-pinned; the load-bearing subtlety of array-of-composite). When the element
type is a composite ([composite.md](composite.md)), the array's btree comparison bottoms out in the
composite **sort-key total order** (lexicographic over fields, NULLs-last per field, NULLs mutually
equal — composite.md §5), **never** the composite row-comparison 3VL (which would make an element
pair UNKNOWN and break the "always a definite boolean" guarantee). So a NULL *field* inside a
composite element is comparable exactly like a NULL *element* is: two composite elements with equal
non-NULL fields and matching NULL fields are **equal**, and a NULL field sorts after any non-NULL
field. This keeps `=` / `array_cmp` / `ORDER BY` / `DISTINCT` / `GROUP BY` mutually consistent for
`addr[]`. Oracle-pinned (`addr AS (street text, zip i32)`):

- `ARRAY[ROW(1,NULL)::addr] = ARRAY[ROW(1,NULL)::addr]` → **TRUE** (the NULL field is comparable —
  contrast the bare `ROW(1,NULL) = ROW(1,NULL)`, which is UNKNOWN under composite 3VL).
- `ARRAY[ROW('a',NULL)::addr] = ARRAY[ROW('a',2)::addr]` → **FALSE** (a NULL field ≠ a present field,
  definite).
- `ORDER BY` over `addr[]`: `{(a,1)} < {(a,2)} < {(a,)}` — the NULL `zip` sorts last.
- `SELECT DISTINCT` collapses two `ARRAY[ROW(1,NULL)::addr]` to one row.

Implementers must route the per-element compare through the *same* total order `ORDER BY` over a bare
composite column uses (the composite sort key), not the boolean `=`/`<` operators — these paths must
agree (a `<` operator that disagreed with `ORDER BY` is exactly the divergence CLAUDE.md §8 forbids).

## 6. Subscripting and element access

A subscript access is **one or more** bracketed specs applied to a base (`a[i]`, `a[i][j]`, `a[m:n]`,
`a[m:n][p:q]`, …) — the parser collects consecutive `[…]` postfixes into a single node, so `a[1][2]`
is **one** multidim element read, **not** nested subscripting (PG grammar). Each spec is an **index**
`[i]` or a **slice** `[m:n]` (either bound may be omitted: `[:n]`, `[m:]`, `[:]`). If any spec is a
slice the whole access is a **slice** (result = the array type); otherwise it is **element access**
(result = the element type). PostgreSQL exactly:

- **1-based, with custom lower bounds.** `a[i]` reads element *i* using the value's lower bounds — the
  index domain is `lb..ub` per dimension (`('[2:4]={7,8,9}')[2]` is `7`). Element access yields the
  element **iff** the number of subscripts equals the value's `ndim` and every index is in range —
  fewer or more subscripts yield NULL (`a[i]` on a 2-D value is NULL; `a[i][j]` reads the element).
- **Out-of-bounds or NULL subscript → NULL, never an error** (PG; a documented divergence from the
  SQL standard, which mandates a data exception — §10.4). `a[100]` is NULL; `a[NULL]` is NULL. A
  subscript of a NULL array is NULL. The result type is the element type. Every subscript is
  evaluated before a NULL one yields NULL, so `a[NULL][1 / 0]` is `22012`; only a NULL array skips its
  subscripts (both as PostgreSQL; [functions.md](functions.md) §3).
- **Subscripting a non-array base is `42804`** (`cannot subscript a non-array`), at resolve time.
- **Slices `a[m:n]`** return a sub-array, **renumbered to lower bound 1 on every dimension** (PG
  `array_get_slice`). The requested range is clamped to each dimension's `[lb,ub]`; an empty (or
  fully out-of-range, or reversed `m>n`) result is the **empty array `{}`** (NOT NULL); a NULL bound,
  or a slice of a NULL array, yields NULL. An omitted lower/upper bound defaults to the value's own
  lower/upper bound. In a multidimensional access a scalar index `i` mixed with a slice means `1:i`
  (PG: "from 1 to the number"); too many subscripts → `{}`, fewer leave the trailing dimensions at
  full range.

## 7. Text I/O — `array_out` / `array_in`

The determinism/oracle surface (like composite's `record_out`/`record_in`, [composite.md
§8](composite.md)); equals PG byte-for-byte (CLAUDE.md §8), verified by `mise run corpus:check`. Reuses
the **`T`** render tag (a *rendering* tag — an array prints as a printable-ASCII string, like
bytea/uuid/composite; [conformance.md §1](conformance.md)) — **no new tag**.

- **`array_out`** renders `{e1,e2,…}` with PG's element quoting: an element is double-quoted iff it
  is the empty string, the literal token `NULL` (case-insensitive), or contains a comma, brace,
  double-quote, backslash, or whitespace. Inside quotes, `"`→`\"` and `\`→`\\` (PG `array_out`
  *backslash-escapes* — the contrast with `record_out`, which *doubles*; pin against the oracle). A
  **NULL element** renders as the unquoted token `NULL` (the contrast with `record_out`, where a
  NULL field is the empty string). Each element renders by its element type's **output function**
  — for a **boolean**, PG's `boolout` spelling `t`/`f` (`ARRAY[true,false]` → `{t,f}`), *not* the
  conformance result cell's canonical `true`/`false` ([conformance.md §1](conformance.md)) nor the
  `bool → text` cast's `true`/`false` (PG `booltext`, which the element-wise `bool[] → text[]` cast
  uses: `ARRAY[true]::text[]` → `{true}`). The empty array renders `{}`. A **multidimensional** value renders
  with **nested braces** (`{{1,2},{3,4}}`), and a value with **any lower bound ≠ 1** is prefixed with
  a `[l1:u1][l2:u2]…=` bound spec (`[2:4]={1,2,3}`) — PG emits the prefix only then. **Recurses for
  composite elements** — and the two quoting layers nest exactly as PG does (oracle-pinned): the
  element's own `record_out` runs first (PG-*doubling* `"`→`""`, `\`→`\\`), then `array_out`'s quoting
  wraps the result (PG-*backslash-escaping*), so a composite element is double-quoted by `array_out`
  (it contains parens/commas) and any `"`/`\` `record_out` already emitted is backslash-escaped again.
  `ARRAY[ROW('Main',90210)::addr, ROW('Other, Ln',12)::addr]` → `{"(Main,90210)","(\"Other, Ln\",12)"}`;
  `ARRAY[ROW('',5)::addr, ROW('a"b\c',6)::addr]` → `{"(\"\",5)","(\"a\"\"b\\\\c\",6)"}`; a whole-element
  `NULL::addr` is the unquoted `NULL` and a NULL *field* is the empty inter-delimiter string
  (`ROW('Main',NULL)::addr` → `"(Main,)"`).
- **`array_in`** is PostgreSQL 18's `array_in`, step for step ([error-fields.md](error-fields.md)
  §9.9.2): an optional dimension prefix `[l1:u1][l2:u2]…=` (or `[u]`, lower bound 1; signs and
  whitespace between items and before `=` allowed), then a (possibly nested) brace structure `{…}`
  read as tokens, each element coerced to the element type **as it is read** (so an element's own
  error precedes a later structural one) — an **unquoted** `NULL` (any case, with no backslash) is
  a NULL element, `"NULL"` and `N\ULL` are the 4-char text string, `\x`→`x` un-escapes, and an
  unquoted element's trailing whitespace is dropped unless escaped. Empty braces at any depth with
  no element are the empty array (`{{}}` is `{}`). It is the inverse of `array_out` (values
  round-trip). A multidim literal must be **rectangular**, and a declared prefix's dimensions must
  match the contents (else `22P02`); a prefix with `u < l` is `2202E`. A malformed literal is
  `22P02` `malformed array literal: "…"` with PostgreSQL's Detail naming where the scan stopped. The declared bounds follow PG
  `ReadArrayDimensions`: a bound outside the i32 domain is **`54000`** *"array bound is out of
  integer range"*, an upper bound of exactly `2147483647` is **`54000`** *"array upper bound is too
  large: 2147483647"* (so `lb + len` stays computable — PG `ArrayCheckBounds`, which `array_in`,
  `array_append` and `array_cat` apply, so their results keep `lb + len ≤ 2³¹−1`, i.e. a last
  subscript of at most `2147483646`; `array_prepend` is PG's one exception, array-functions.md
  §3.2 — every subscript is computed in 64 bits either way), and a dimension length `u − l + 1` that overflows an i32 is **`54000`** *"array
  size exceeds the maximum allowed (134217727)"*. A malformed literal is
  `22P02`; a bad element value surfaces that element's own parse error.
- An array literal is `'{1,2,3}'::i32[]` or `i32[] '{1,2,3}'` — the cast / typed-literal
  machinery routes the **string-literal → array** coercion through `array_in`, the same
  out-of-matrix path string-literal → scalar/composite coercions use (so
  [../types/casts.toml](../types/casts.toml) stays scalar-only). A bare `NULL` casts to the array; a
  same-element-type array operand is the identity cast.
- **The three runtime array casts have landed** (the array cast follow-ons; capability `cast.array`),
  reusing the same out-of-matrix path (so [../types/casts.toml](../types/casts.toml) stays
  scalar-only):
  - **runtime (non-literal) text → `T[]`** (`CAST(text_col AS i32[])`, `s::i32[]`) — coerces the
    per-row string through `array_in` against the column's element type, exactly as the
    `'{…}'::T[]` literal does but per row in the evaluator (a malformed literal traps `22P02`, an
    inverted `[l:u]` bound `2202E`, a bad element its own parse error — all *per row*);
  - **`array → text`** (`xs::text`) — `array_out` renders `{…}` per row (multidim nested braces, the
    `[l:u]=` bound prefix). **Explicit only** — stricter than PG's assignment-cast-to-text, the same
    strict-matrix convention as the scalar → text casts (so `INSERT INTO text_col VALUES (arr)`
    stays `42804` and `text_col = arr` has no operator, `42883`; §10.11);
  - **element-wise `array → other-element-array`** (`xs::i64[]`, `numeric[]::i32[]`) — each non-null
    element through the **scalar** cast to the target element (the shape — dims/lbounds — is
    preserved, a NULL element stays NULL), for the [casts.toml](../types/casts.toml)-admitted element
    pairs (numeric↔numeric, `text`→numeric/boolean/uuid, boolean⇄`i32`, any scalar→`text`,
    `uuid`⇄`bytea`); an array of the **same** element type is the identity. A `→ text[]` cast renders
    each element exactly as the scalar `→ text` cast does (a `timestamptz` element in the session zone,
    making the cast STABLE — [types.md](types.md) §5). An element pair with no cast is `42846`, as
    PostgreSQL (a pair PostgreSQL casts that jed has not built — `jsonb[]` → `i32[]`, `date[]` →
    `timestamp[]` — is `0A000`); a composite-element array cast is `0A000` (the container cast
    surface stays deferred). A non-array source is `42846`. Overflow traps `22003` per element.

  A bind parameter cast to an array type (`$1::i32[]`) takes that type ([api.md](api.md) §5).
  No on-disk format change. The numeric/text element pairs agree with PostgreSQL and are oracle-checked
  (`suites/cast/array_casts.test`); the jed-only `uuid`⇄`bytea` element casts and the forbidden-pair /
  explicit-only divergences are per-core unit tests (`cast_array_runtime`).

## 8. Key encoding — EXERCISED (`array-elements-terminated`, the second container key)

An array of a **key-encodable scalar element** is a valid `PRIMARY KEY` / ordered secondary index /
`UNIQUE` key / FK target — the engine's **second container key** after `range`, and the first whose
key length varies with the element count. The order-preserving `array-elements-terminated` rule is
authored with byte vectors in [encoding.md §2.14](encoding.md) and pinned cross-core by the
`array_pk_table.jed` golden (`rust == go == ts == ruby`). The layout reproduces the in-memory
`array_total_cmp` total order (§5) under `memcmp`: **per flattened (row-major) element a marker** —
`0x01` present ‖ the element's own order-preserving key, `0x02` NULL (no body) — so present sorts
before NULL; then a `0x00` **terminator** so a shorter element list sorts before a longer one (the
variable-length, self-delimiting composition `text`/`bytea` already use — §2.4/§2.6 — since an
array, unlike a fixed-arity composite, has a variable element count); then a **shape suffix** (`ndim`,
then per dimension a `u32` BE length and the `i32` `int-be-signflip` lower bound) that breaks ties
among equal-element-prefix, equal-count arrays exactly as `array_total_cmp` ranks them (smaller `ndim`,
then per-dimension smaller length, then smaller lower bound).

- **Collated `text[]` keys.** A `text[]` key column with a non-`C` collation encodes each present
  element as its UCA sort key ([encoding.md §2.14](encoding.md)), so the tree stores the collation
  order; skew and the upgrade migration treat it like a collated text key
  ([collation.md §12](collation.md)).
- **Element gate.** The element must be a **key-encodable scalar** (the same set a scalar key uses —
  integers, `bool`, `text`, `bytea`, `decimal`, `uuid`, `timestamp`/`timestamptz`/`date`, `interval`,
  and now `float`, the §2.8 carve-out lifted). A **composite-element** array is still rejected `0A000`
  at the DDL resolver — even though the bare `composite` container is now itself keyable
  ([encoding.md §2.15](encoding.md)): the array key encoder admits **only scalar elements**, so an
  `array`-of-`composite` key is a deferred follow-on. This relaxes the previous blanket array-key `0A000`.
- **Divergence from PG's `ORDER BY`, by design.** The key reproduces jed's *consistent* `array_cmp`
  order (the one its `=`/`<` operators use), which can differ from PostgreSQL's single-column `ORDER BY`
  on the multidim / lower-bound tiebreak — an abbreviated-key artifact jed deliberately avoids (§5). So
  the 1-D surface is oracle-checked (`types/array_key.test`) while the multidim/lower-bound tiebreak is
  pinned against jed's own comparator in the per-core `array_key` tests.
- **Point-lookup pushdown** stays deferred (an array PK/index `WHERE k = …` full-scans + residual-
  filters — the container-key precedent), and an array is not a GIN *key* (the separate GIN element
  index is unrelated). No `format_version` bump (an array PK is an existing array column marked as a
  key; the key bytes are computed, not a stored format field). Array **values** remain fully storable,
  orderable, and groupable via the in-memory structural comparator (§5).

## 9. Cost

No new cost units this slice. `ARRAY[…]` construction and `a[i]` subscript are interior expression
nodes — each rides one `operator_eval` (like every constructor/access-shaped node). An array `=` in
`WHERE`/`ON` is one compare node → one `operator_eval`, the per-element walk internal. Sort/dedup
comparisons follow the existing unmetered-sort boundary ([cost.md §3](cost.md)). A large array
spilling through the overflow path is metered by the existing
`value_compress`/`value_decompress`/`page_read` units ([large-values.md](large-values.md),
[cost.md](cost.md)) — no array-specific unit. (The `unnest` set-returning function — landed,
[array-functions.md §9](array-functions.md) — charges one **`generated_row`** per produced element,
the same unit `generate_series` uses, [functions.md §10](functions.md).)

## 10. Ratified decisions and deliberate PostgreSQL divergences

Default is "match PostgreSQL" (CLAUDE.md §1); each divergence below has an overriding reason and is
recorded in [../conformance/oracle_overrides.toml](../conformance/oracle_overrides.toml) when its
corpus lands.

1. **Match PG semantics; array shape is a *value* property** — dimensionality, per-dimension
   lengths, and lower bounds live in the value, declared sizes (`i32[3]`) enforce nothing, a column
   holds arrays of mixed dimensionality. This relaxes "strict static" (CLAUDE.md §4) **only on
   shape**; the **element type stays static and strictly enforced**. Matching PG *is* the §1 default,
   so this is the baseline, not a ledgered divergence.
2. **Structural typing (divergence from PG's *internal* model, invisible at the SQL level)** — `T[]`
   is a derived structural type (`Array(Box<Type>)`), with no catalog object and no array-type id,
   not a materialized nominal `pg_type` row. Observably identical because array type identity is a
   bijection on the element type (§2). The cost is `pg_catalog` introspection fidelity (`_int4`
   rows), which CLAUDE.md §1 explicitly disclaims; if catalog introspection ever becomes a product
   surface, array-type rows can be **synthesized** from the bijection without changing the type
   representation. (Contrast composite, which is nominal — correctly, since same-shaped composites
   are distinct types.)
3. **1-based subscripting, custom lower bounds honored** — match the SQL standard / PG indexing base
   (no overriding reason to diverge to 0-based — "preference" is excluded by §1, and the corpus
   oracle is PG). A value's lower bounds (PG-faithful, §4) shift the per-dimension index domain to
   `lb..ub`; the `ARRAY[…]` constructor always produces lower bound 1, while the `'[l:u]={…}'` literal
   sets a custom one. `array_eq`/`array_cmp` consider lower bounds (so `[2:4]={1,2,3} ≠ {1,2,3}`).
4. **Out-of-bounds subscript → NULL (match PG; a divergence from the SQL standard)** — PG returns
   NULL where the standard mandates a data exception. Matched for oracle alignment and PG
   least-surprise; the type stays sound (`a[100]` is well-typed, it just yields NULL), so this is not
   a type-system violation.
5. **Array comparison uses btree NULL semantics, NOT 3VL** (§5) — NULL elements are comparable and
   mutually equal; an array comparison is always a definite boolean. This is PG's `array_eq`/
   `array_cmp` and a deliberate contrast with composite row-comparison 3VL. Oracle-pinned.
6. **`IS NULL` tests the whole value only, not element-wise** (§5) — the contrast with composite's
   all-fields rule. PG; oracle-pinned.
7. **Multidimensionality is a value property, not array-of-array** (§2) — `i32[][]` is
   `Array(Scalar(i32))` with value `ndim` 2, never `Array(Array(i32))`. Multidim construction
   (`ARRAY[ARRAY[…],…]` stacking — rectangular or `2202E`; `'{{…},{…}}'` literal) landed in S5; the
   codec header already carried `ndim`/`dims`/`lbounds`, so it was a pure unlock (no format bump —
   still `format_version` 10). The resolved type renders as `T[]` regardless of a value's `ndim`.
8. **`array_out` matches PG byte-for-byte; `array_in` accepts ≥ what `array_out` emits** (§7),
   including PG's backslash-escaping (vs `record_out`'s doubling) and the unquoted `NULL` element
   token.
9. **Array-as-key deferred `0A000`** — encoding authored, not exercised (§8); the
   text/decimal/bytea/composite-PK precedent.
10. **Composite element types are supported; their array comparison recurses through the composite
    *total order*, not 3VL** (§5) — `addr[]` is a first-class column/value type (declare, construct,
    store, render, compare, `ORDER BY`/`DISTINCT`/`GROUP BY`, subscript→`addr`, slice→`addr[]`, field
    access `(a[i]).f`). A composite element keeps array btree NULL-comparable semantics (decision 5)
    by bottoming the per-element compare out in the composite sort key, so an array comparison stays a
    definite boolean even when a composite element has a NULL field. Oracle-pinned. The mirror nesting
    — a composite type with an **array-typed field** (`CREATE TYPE t AS (xs i32[])`) — landed
    (composite.md §12), and `unnest(composite[])` + the polymorphic array **function/operator** surface
    over composite elements landed (AF7, [array-functions.md §13](array-functions.md)).
11. **`array → text` is EXPLICIT-only** (§7) — the explicit `CAST`/`::` spelling renders via
    `array_out`, but an **assignment** context (`INSERT INTO text_col VALUES (arr)`) or an **implicit**
    one (`text_col = arr`) stays `42804`, *stricter* than PG (which assignment-casts any type to text
    via I/O). This is the strict-matrix convention `uuid`/`json`/`jsonb` → text already follow (the
    overriding reason is the strict type system, CLAUDE.md §4): jed admits only the named, explicit
    coercion. The element-wise `array → array` cast follows the scalar matrix exactly — an element
    pair with no cast is `42846`, as PostgreSQL (`suites/cast/missing_cast.test`), and the jed-only
    `uuid`⇄`bytea` element casts succeed where PG errors (the divergence the scalar `uuid`/`bytea`
    casts carry). These cannot live in the PG-clean corpus, so they are per-core unit tests (`cast_array_runtime`);
    the agreeing numeric/text pairs are oracle-clean (`suites/cast/array_casts.test`), no override
    needed.

## 11. Errors

| Failure | Code |
|---|---|
| Unknown element type in a `T[]` declaration | `42704` undefined_object |
| Non-unifiable elements in `ARRAY[…]` / comparing an array with an array of a different element type (other than an integer-width difference, §5) | `42804` datatype_mismatch |
| Two array types whose element types do not unify at a common-type site — the nested `ARRAY[ARRAY[…], …]`, `CASE`, `COALESCE`, `GREATEST`/`LEAST`, `VALUES`, a set operation ([types.md](types.md) §4) | `42846` cannot_coerce |
| Subscripting a non-array base | `42804` datatype_mismatch |
| Element value out of range (via element coercion) | `22003` numeric_value_out_of_range |
| Malformed array text literal (`array_in`), incl. non-rectangular `'{{…},{…}}'` / declared-dims mismatch | `22P02` invalid_text_representation |
| Bad element value inside a literal | that element's own parse error (e.g. `22P02`) |
| Non-rectangular multidim construction `ARRAY[…]` (mismatched sub-array dims, incl. a NULL sub-array); a `'[l:u]'` literal bound with `u < l` | `2202E` array_subscript_error |
| Constructing a seventh dimension or exceeding the element count or bounds limits (§4) | `54000` program_limit_exceeded |
| Malformed string / out-of-range element on the runtime `text → T[]` cast (§7) | `22P02` / `22003` (per row) |
| Element-wise `array → array` cast (§7) between element types with no cast between them; a non-array source cast to an array | `42846` cannot_coerce |
| A **composite-element** array `PRIMARY KEY`/index/`UNIQUE`/FK (a key-encodable-*scalar*-element array — `float` included — IS a valid key, §8; the array key admits only scalar elements, so array-of-composite stays deferred even though the bare `composite` container is keyable, encoding.md §2.15); nested array (array-of-array); a composite-element `array → array` cast (the composite cast surface stays deferred, §7) | `0A000` feature_not_supported |
| An element outside the array's typmod (§13): `numeric(p,s)` overflow / `varchar(n)` too long on assignment | `22003` / `22001` |
| An invalid element typmod (`numeric(0)[]`, `varchar(0)[]`, scale > precision) | `22023` invalid_parameter_value |
| A typmod on an array whose element type takes none (`i32(5)[]`, a composite or enum element) | `0A000` feature_not_supported |
| Corrupt array body (bad `ndim`/length/element); an element descriptor whose typmod is out of range (a precision above 1000 or 6, a qualifier code above 13) | `XX001` data_corrupted |

`2202E` is registered in [../errors/registry.toml](../errors/registry.toml) (added with the S5
multidim/slice follow-on); all other codes above already existed.

## 12. Delivery (sub-slices)

Arrays are **not a single vertical slice** — they land as ordered, independently-shippable sub-slices,
each passing `mise run ci`, mirroring composite's S0–S6:

- **S0 ✅** — this doc + the CLAUDE.md §4 array-axis touch (shape is a value property; structural;
  second container axis) + the TODO.md array slices + the §10 decisions + the §11 error surface.
- **S1 ✅** — the open-`Type` `Array(Box<Type>)` arm threaded through parser/resolver/evaluator as a
  behavior-preserving extension (composite already opened `Type`, so this is additive, *smaller* than
  composite's S1 refactor).
- **S2 ✅** — a declarable + storable array **column** (scalar elements) + `type_code = 15` + the value
  codec (§4) + `format_version` 10 + new goldens (`array_table.jed`, `rust == go == ts == ruby`); the
  `ARRAY[…]` constructor and the `'{…}'`/`::` literal (`array_in`) in expression + INSERT position;
  INSERT/SELECT round-trip; `array_out` rendering — all three cores + the Ruby reference byte-identical.
  (1-D values only.)
- **S3 ✅** — subscripting `a[i]` (1-based, OOB/NULL → NULL; non-array base `42804`) — parsed as a
  postfix `[…]` on any base, resolved to the element type, evaluated 1-based with the OOB/NULL→NULL
  rule. All three cores + `types/subscript.test`.
- **S4 ✅** — comparison / ordering / `IS NULL`: the resolver gate (same-element-type arrays
  comparable; `42804` otherwise), the **btree-NULL** element-wise `eq3`/`lt3`/`gt3` (§5 — *not* the
  composite 3VL path), the `ORDER BY` total-order arm, DISTINCT/GROUP BY array keys, the
  whole-value-only `IS NULL`. Oracle-pinned via `mise run corpus:check`. (Landed with S1/S2.)
- **S5 ✅** — multidimensional values, custom lower bounds, and array slices `a[m:n]`. The value
  representation gained `dims`/`lbounds` (the codec header already carried them — a pure unlock, no
  format bump); `ARRAY[ARRAY[…],…]` stacks (rectangular or `2202E`; scalar/array mix `42804`); the
  `'{{…},{…}}'` and `'[l:u]={…}'` literals parse nested braces + a bound prefix (`array_in`); `array_out`
  renders nested braces + a `[l:u]=` prefix; the subscript node became a list (`a[i][j]` multidim
  element access, scalar domain `lb..ub`); slices `a[m:n]` (renumber-to-1, clamp, empty→`{}`,
  NULL-bound→NULL, scalar-in-slice→`1:i`); `array_eq`/`array_cmp` extended with the count→ndim→dims→
  lbounds tiebreak; `2202E` registered. All three cores + the Ruby reference (golden row 4 pins a 2-D
  + custom-lb value, `rust == go == ts == ruby`); oracle-checked `types/array_multidim.test` +
  `types/array_slice.test`; capabilities `types.array_multidim` + `expr.array_slice`.

**The array function/operator surface is landing in slices** in [array-functions.md](array-functions.md):
**AF1** (the polymorphic `anyarray`/`anyelement` resolution + the scalar-function-shaped surface —
`array_ndims`/`array_length`/`array_lower`/`array_upper`/`cardinality`/`array_dims` and
`array_append`/`array_prepend`/`array_cat`), **AF2** (the `||` concatenation operator + the
search/edit functions `array_remove`/`array_replace`/`array_position`/`array_positions`), **AF3**
(the `unnest(anyarray)` set-returning function, §9), **AF4** (the containment/overlap operators
`@>`/`<@`/`&&`), **AF5** (the `ANY`/`ALL`/`SOME` quantified comparisons `x = ANY(arr)` /
`x op ALL(arr)`, §11), and **AF6** (the `VARIADIC` call syntax + variadic resolution — the
`num_nulls`/`num_nonnulls` built-ins, §12) are implemented across all three cores, oracle-checked
(`suites/expr/array_functions.test`, `suites/expr/array_concat_search.test`, `suites/query/unnest.test`,
`suites/expr/array_containment.test`, `suites/expr/array_quantified.test`, `suites/expr/array_variadic.test`,
capabilities `func.array` + `func.unnest` + `func.array_containment` + `func.array_quantified` +
`func.variadic`). The array function/operator surface is **complete**.

- **AC1 ✅** — **array-of-composite elements**: a composite type is now a first-class array element
  type (`CREATE TABLE t (id i32 PRIMARY KEY, items addr[])`). The catalog already framed it
  (`element_type_code = 14` + name, §3) and the value codec/comparison/text-I/O already recursed, so
  **no `format_version` bump** (still 10) — this slice **lifts the three `0A000` gates** (the `addr[]`
  column declaration, the `'{…}'::addr[]` literal cast, and `array_in`'s composite-element coercion)
  and **fixes the comparison subtlety** (§5: the per-element compare for a composite element routes
  through the composite *total order*, NULLs-last, not the composite 3VL — the bug array-of-composite
  exposes, since a scalar element never reaches that path). Construct via `ARRAY[ROW(…)::addr,…]` or
  `'{…}'::addr[]`; store/load round-trip; `array_out`/`array_in` nest the two quoting layers (§7);
  `=`/`<>`/`< <= > >=`/`ORDER BY`/`DISTINCT`/`GROUP BY`; subscript `items[i]`→`addr`, slice
  `items[m:n]`→`addr[]`, field access `(items[i]).zip`; multidimensional `addr[]` values. A **new
  golden** (`array_composite_table.jed`, `rust == go == ts == ruby`) pins the on-disk bytes; all three
  cores + the Ruby reference; oracle-checked `types/array_composite.test`; capability
  `types.array_composite`.

**The mirror nesting landed (`CMP-ARR-FIELD`)** — a composite type with an **array-typed field**
(`CREATE TYPE poly AS (name text, pts i32[])`; capability `types.composite_array_field`). It
touches the composite-type *catalog* serialization (a `field_type_code = 15` array field carrying
the inline element descriptor, §3 — before the field flags byte, no `format_version` bump, still
10), not the array-column path; the value codec / comparison / `record_out` / `record_in` recurse
for free (an array field's `record_in` token is an array text literal coerced through `array_in`,
one level down). The element may itself be a composite (the doubly-nested `addr[]` field). Build via
`ROW(name, '{…}')` / `ROW(name, ARRAY[…])` (the array field as a text literal or `ARRAY[…]` — the
forms a composite column already takes); the PG-portable `'(name,"{…}")'::poly` cast parses it
through `record_in`/`array_in`. `DROP TYPE addr` is `2BP01` while an `addr[]` field (or column)
references it — the dependency check + two-pass-load validation look through one array level. New
golden `composite_array_field_table.jed` (`rust == go == ts == ruby`); oracle-checked
`types/composite_array_field.test`. See [composite.md §12](composite.md).

**`unnest(composite[])` and the polymorphic array function/operator surface over composite elements
landed (AF7, [array-functions.md §13](array-functions.md)):** every AF1–AF6 function/operator
(`array_append`/`array_cat`/`||`, `@>`/`<@`/`&&`, `ANY`/`ALL`, the introspectors, the search/edit
functions, `num_nulls` VARIADIC) is oracle-checked over a composite element type, and
`unnest('{…}'::addr[])` expands a composite array into composite rows. Most of it was already correct
by construction (the polymorphic resolution unifies a composite element by catalog ref; the comparison
kernels route through the composite total order — §5); the only code was `unnest`'s composite output
column and the `ANY`/`ALL` per-element compare (which, like `array_eq`, uses the composite total order,
NOT the bare-`ROW` 3VL — §5).

**The three runtime array casts landed (capability `cast.array`, §7):** runtime text → `T[]`
(`array_in` per row), `array → text` (`array_out`, explicit-only — §10.11), and element-wise
`array → other-element-array` (each element through the scalar cast, for the casts.toml-admitted
element pairs). No `format_version` bump. The numeric/text element pairs are oracle-checked
(`suites/cast/array_casts.test`); the jed-only `uuid`⇄`bytea` element casts + the forbidden-pair /
explicit-only divergences are per-core (`cast_array_runtime`).

**Arrays-in-keys landed (the `array-elements-terminated` key, §8):** an array of a key-encodable
scalar element is a valid `PRIMARY KEY` / ordered secondary index / `UNIQUE` key / FK target — the
engine's **second container key**. Byte vectors in [encoding.md §2.14](encoding.md), pinned cross-core
by `array_pk_table.jed` (`rust == go == ts == ruby`); the 1-D surface is oracle-checked
(`types/array_key.test`) and the multidim/lower-bound tiebreak (divergent from PG's `ORDER BY`) is
per-core (`array_key`). A composite-element array key stays `0A000` (`float`-element landed). **No `format_version`
bump** (an array PK is an existing array column marked as a key). With this, **every array follow-on
has landed**; the remaining arms (nested array-of-array, GIN as a *key*, point-lookup pushdown for a
container key) are out-of-scope / shared deferrals, not array-specific.

**Six dimensions.** `ARRAY[…]`, `ARRAY(query)` and `array_agg` reject a
seventh dimension with `54000`, so constructing a value from valid inputs
cannot exceed the rank permitted by §4. The text parser rejects the seventh
nested brace immediately with `22P02` ([json.md §6.4](json.md)). That
existing difference from PostgreSQL's `54000` is ledgered and pinned in
`types/array_multidim.test` alongside the constructor cases.

## 13. Element typmods — `numeric(p,s)[]`, `varchar(n)[]`, `timestamp(p)[]`, `interval(p)[]`

An array type may carry its element's **type modifier** — every typmod a scalar column takes
([decimal.md](decimal.md) §2, [types.md](types.md) §15, [timestamp.md](timestamp.md) §8,
[interval.md](interval.md) §6.1): `numeric(5,2)[]`, `varchar(3)[]`, `timestamp(2)[]`,
`timestamptz(0)[]`, `interval(1)[]`, `interval day to second(3)[]` (and every spelling those
types accept: `numeric(5,2)[]`, `character varying(3)[]`). As in PostgreSQL,
whose array `atttypmod` *is* the element's, the typmod belongs to the declaration, not the value: it
is applied to **every element** wherever a value is assigned to or cast to the type, and it is
validated exactly as the scalar typmod is (`22023` for `numeric(0)[]`, `varchar(0)[]`, `scale >
precision`; a `timestamp(7)[]` precision reduces to 6). A typmod on an element type that takes none
(`i32(5)[]`, a composite or enum element) is `0A000`, as for the scalar.

**Representation.** A column's, composite field's, or domain's typmod fields (`decimal`,
`varchar_len`, `temporal`) hold the element's typmod when its type is an array — one typmod per
declaration, as in PostgreSQL. On disk it rides the element descriptor (§3, `format_version` 59).

**Per-element coercion.** Each non-NULL element goes through the scalar typmod coercion, NULL
elements stay NULL, and the value's shape (dimensions, lower bounds) is unchanged:

| Context | `numeric(p,s)` | `varchar(n)` | `timestamp(p)` / `timestamptz(p)` | `interval` qualifier / `(p)` |
|---|---|---|---|---|
| **Assignment** — INSERT (`VALUES`, `SELECT`, a bound parameter), UPDATE, `ON CONFLICT DO UPDATE`, MERGE, a generated column, a domain default, `ALTER COLUMN … TYPE` without `USING`, a field read by `record_in` | round to `s`, `22003` past `p` | `22001` unless every excess code point is a space (then cut to `n`) | round to `p` | cut to the qualifier, round to `p` |
| **Explicit cast** — `'{…}'::T(m)[]`, `expr::T(m)[]`, `CAST(… AS T(m)[])`, the typed literal `T(m)[] '{…}'`, `ALTER COLUMN … TYPE … USING` ([alter.md §3.3](alter.md)) | as above | silently cut to `n` | as above | as above |

The cast forms are the existing array casts (§7) with the typmod applied after each element's
conversion: a string literal folds at resolve (an overflow is that statement's error, as for the
scalar literal), a runtime `text` operand coerces per row through `array_in`, an array of another
element type converts element-wise, and an array of the **same** element type — the identity cast
without a typmod — becomes a per-element typmod coercion (`'{1.25}'::decimal[]::decimal(2,1)[]`).

**Where the typmod comes from** (PostgreSQL's `exprTypmod`, the rule [create-table-as.md](create-table-as.md)
§2 gives for scalars, extended to arrays): a column reference keeps its column's; a cast to `T(m)[]`
has `m`; an element `a[i]` and a slice `a[m:n]` keep `a`'s (so `a[1]` over a `decimal(5,2)[]` is a
`decimal(5,2)`); `ARRAY[e1, …]` has the typmod every element has (a `varchar(5)` column's `ARRAY[v]`
is `varchar(5)[]`; nested `ARRAY[ARRAY[…]]` likewise); `CASE`,
`COALESCE`, `GREATEST`, `LEAST`, `NULLIF`, a scalar subquery, a set operation or `VALUES` column keep
it by the scalar rules; an operator or function (`||`, `array_append`, `array_agg`) has none, and
`unnest(a)`'s column has none. So `CREATE TABLE … AS`, a view's columns, a derived table's columns, and
the recursive-CTE typmod check ([create-table-as.md](create-table-as.md) §2.1) all see array typmods.

**Rendering.** `jed_columns.type` (and `jed_type_fields`, a view column's type) renders the element's
typmod before the `[]`: `decimal(5,2)[]`, `varchar(3)[]`, `timestamp(2)[]`, `interval day to
second(3)[]` ([introspection.md](introspection.md) §5) — PostgreSQL's `format_type` placement with
jed's canonical names.

**Domains.** An array of a domain whose base carries a typmod (`CREATE DOMAIN d AS numeric(3,1)`;
`d[]`) erases to the base's array with that typmod, so each element is coerced, then checked
([domain.md](domain.md) §2). A domain over a typmod'd array (`CREATE DOMAIN da AS numeric(3,1)[]`)
carries it as its base typmod. An array of a domain whose base is itself an array stays `0A000`.

**Composite fields.** An array-typed composite field takes a typmod (`CREATE TYPE c AS (xs
numeric(4,1)[])`), applied when a value is stored into the field (a composite column's INSERT/UPDATE,
`ROW(…)` or `'(…)'` cast to the type), as a scalar field's is ([composite.md](composite.md) §4).

**The integrity check** reports an element outside its array's typmod, and a composite field value
outside its field's (an array field's elements included), as `typmod_violation`
([integrity-check.md](integrity-check.md) §3.4).

Errors: `22003` (an element overflows `numeric(p,s)`), `22001` (an element longer than `varchar(n)`
on assignment), `22008` (an element `timestamp` out of range after rounding), `22023` (an invalid
typmod), `0A000` (a typmod on an element type that takes none). Corpus: `types/array_typmod.test`
(oracle-checked) and `introspection/array_typmod.test` (the catalog text, cross-core); capability
`types.array_typmod`.
