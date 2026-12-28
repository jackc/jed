# GIN inverted indexes — design

> `CREATE INDEX … USING gin (col)`: a **generalized inverted index** — a second index
> *kind* beside the ordered B-tree ([indexes.md](indexes.md)) — that maps the **terms**
> extracted from a value to the rows containing them, so a predicate over a multi-valued
> column narrows its scan to matching rows instead of reading the whole table. Two operator
> classes ship: **`array_ops`**, accelerating the array **containment `@>` / `<@`**, **overlap `&&`**,
> membership, and equality operators ([array-functions.md §10](array-functions.md)) over an array
> column of an admitted key-encodable element type (§1), and **`jsonb_ops`** (§2.1),
> accelerating the `jsonb` containment `@>` and key-existence `?` / `?|` / `?&` operators
> ([json-sql-functions.md §1](json-sql-functions.md)) over a `jsonb` column. This doc is the
> contract all three cores implement in lockstep (CLAUDE.md §2); the grammar is in
> [../grammar/grammar.ebnf](../grammar/grammar.ebnf) + [grammar.md §30](grammar.md), the
> byte layout in [../fileformat/format.md](../fileformat/format.md) (`format_version` 13; the
> `array_ops` category byte and empty item, 64),
> the term encoding in [encoding.md](encoding.md), and the cost contract in
> [cost.md §3](cost.md). PostgreSQL semantics are pinned against the live `postgres:18`
> oracle (CLAUDE.md §1).

## 1. Surface

```sql
CREATE [UNIQUE] INDEX [name] ON table USING gin (col [, col …])
```

- **A GIN index is a new index *kind*.** Everything an ordinary index has — the relation
  namespace, auto-naming (`<table>_<col>_idx` + suffixes), `DROP INDEX`, `DROP TABLE`
  cascade, the catalog slot, the page-backed copy-on-write B-tree — it has unchanged
  ([indexes.md §2/§6](indexes.md)); only **how entries are derived from a row** and **how a
  query uses it** differ. The default kind (no `USING`, or `USING btree`) is the ordered
  B-tree; `USING gin` selects this one.
- **Each key column a `jsonb` column (`jsonb_ops`, §2.1) or an array (`array_ops`).** The operator
  class is implied by the column type — there is no explicit opclass syntax and none is persisted.
  A GIN index may list up to 32 key columns, each with its own operator class (§4.4).
  For an array, a single column whose element type is one of the integers (`i16[]` / `i32[]` /
  `i64[]`), `boolean[]`, `uuid[]`, `date[]`, `timestamp[]`, `timestamptz[]`, the binary floats
  `f32[]` / `f64[]`, `interval[]`, `text[]`, `bpchar[]`, `bytea[]`, or `decimal[]` — every scalar element type
  whose order-preserving key encoding has landed ([encoding.md §2.1](encoding.md), [§2.4](encoding.md)
  for text, [§2.5](encoding.md) for decimal, [§2.6](encoding.md) for bytea, [§2.8](encoding.md) for
  floats, [§2.10](encoding.md) for interval), the keys an ordered-index / `PRIMARY KEY` column
  accepts — a **host type** element of any class, its terms the class's keys as for the built-in type
of its class ([host-types.md §4](host-types.md)), and, since their element terms landed (§4.6), an **enum** element, a **composite** element
  whose type is keyable (every field a key type — [composite.md §6](composite.md)), and a **`jsonb`**
  element. An array of a composite with a `jsonb`, `json`, or array-of-composite field is `0A000` this
  slice (§3, §10). A `json` column has no GIN operator class (`42704`), and a `json[]` column has no
  element comparison (`42883`), as in PostgreSQL.
- **Accelerates `@>`, `<@`, `&&`, `const = ANY(col)` membership, and array `=`.** A `WHERE`
  conjunct `col @> const` (contains, also spelled `const <@ col`), `col <@ const` (contained by,
  also spelled `const @> col` — a broad gather plus the rows holding an empty array, §2), `col &&
  const` (overlaps), `const = ANY(col)` (the
  array spelling of membership — semantically `col @> ARRAY[const]`), or `col = const`
  (exact array equality — a `col @> distinct(const)` bound + the residual `=` filter, §6)
  against a GIN-indexed column bounds the scan to candidate rows (§6). An `IN` list over the column
  (`col IN (Q1, Q2)`, which is `col = Q1 OR col = Q2`) and any `OR` of accelerable conjuncts on the
  column bound it by the union of the arms' gathers (§6.3). On a `jsonb` column the accelerated conjuncts are `col @> const`
  (equivalently `const <@ col`), `col ? const`, `col ?| const`, and `col ?& const` (§2.1), and the
  jsonpath operators `col @? path` and `col @@ path` (§2.2).
- **`UNIQUE` is meaningless for GIN and rejected.** An inverted index has many entries per
  row, so uniqueness is undefined; `CREATE UNIQUE INDEX … USING gin` is `0A000` (§3). A GIN
  index never backs a `UNIQUE` constraint.
- **Indexes maintained on every write, like any index** (§5); the index changes *which
  rows are scanned*, never *which rows or values a query returns* — results are identical
  with or without it (§6).

## 2. The operator class (the type-generic seam)

A GIN index is parameterized by an **operator class** (opclass) — three pure,
deterministic, hand-written-per-core functions that are the *only* type-specific part; the
inverted machinery (the entry B-tree, maintenance, the gather, the cost) is shared:

```
opclass(T):
  extract_index_terms(value: T)            -> Set<Term>           # what to index for a stored value
  extract_query_terms(query, strategy)     -> (Set<Term>, mode)   # what to look up for a predicate
  consistent(found, strategy, query)       -> bool                # does a candidate actually match
```

A `Term` is a canonical, order-preserving byte string (it lives in the entry B-tree, §4);
`mode` is `ALL` (every query term must be present) or `ANY` (≥ 1). This mirrors
PostgreSQL's `extractValue` / `extractQuery` / `consistent` GIN support functions — a
battle-tested decomposition — and it is the seam `jsonb_ops` (§2.1) slots into with **no change
to the inverted core**: the entry tree, the posting-list gather, the ALL/ANY combine, the
storage-key-order candidate fetch, the residual recheck, maintenance, persistence, and the cost
contract are shared. Only term extraction and the accelerated operator shapes differ.

**`array_ops`** (an array column):

- `extract_index_terms(arr)` = the **distinct, non-NULL elements** of `arr`, flattened
  across any dimensionality, each encoded by the element type's key encoding
  ([encoding.md §2.1](encoding.md)). A NULL element and a whole-NULL array produce **no** terms.
  An array with **no element at all** (`'{}'`) carries the **empty item** instead — PostgreSQL's
  `GIN_CAT_EMPTY_ITEM`, one entry per such row under a posting prefix no element term can share
  (§4) — so the rows the containment-by and empty-equality gathers need are enumerable. An array of
  only NULL elements (`'{NULL}'`) carries neither (§4).
- `extract_query_terms(Q, strategy)`:
  - `@>` (`contains`): the distinct elements of `Q`, mode **ALL**. `Q <@ col` is the same strategy
    (`<@` is `@>` with its operands swapped, [array-functions.md §10](array-functions.md)).
  - `<@` (`contained`, `col <@ Q`, equivalently `Q @> col`): the distinct **non-NULL** elements of
    `Q` **plus the empty item**, mode **ANY** — PostgreSQL's `GIN_SEARCH_MODE_INCLUDE_EMPTY`. A row
    where `col <@ Q` is TRUE has only non-NULL elements (a NULL element is contained by nothing), each
    equal to an element of `Q`: with at least one element it carries one of `Q`'s terms, and with
    none it carries the empty item. So the union is a **superset** (it also holds every row sharing
    just one element with `Q`), and the residual `<@` makes it exact — PostgreSQL rechecks `<@`
    too. A NULL `Q` is provably empty; a `Q` with no non-NULL element (`'{}'`, `'{NULL}'`) gathers
    only the empty item.
  - `&&` (`overlaps`): the distinct **non-NULL** elements of `Q`, mode **ANY**.
  - `= ANY` (`member`): `Q` is a **scalar** `const`, not an array — its single term
    `{ encode(const) }`, mode **ALL** (one term). A float `const` of the *other* float width is
    converted to the element width first (§2 *Float terms*). A degenerate single-term `@>`: the
    posting list of `encode(const)` is exactly the rows containing `const`, which is exactly
    where `const = ANY(col)` is TRUE (§6). A NULL `const` yields **no** term (a provably-empty
    bound — §6). `const` is always in the element type's range here: jed resolves
    `const = ANY(col)` by coercing `const` to the element type, so an out-of-range constant is
    rejected at resolve (`22003`) and never reaches the gather (§6); the gather range-checks
    anyway, as a defensive guard against silently truncating an out-of-range value into a wrong
    term.
  - `=` (`equal`): exact array equality `col = const`. The **distinct non-NULL elements** of
    `const`, mode **ALL** — the *same* term set and gather as `@>` of `const`, because
    `col = const` ⟹ `col @> const` (equal arrays have identical element multisets, hence
    identical distinct-non-NULL term sets), so the `@>` posting-intersection is a sound
    **superset** of the equal rows and the residual `=` filter (§6) makes it exact. Two ways
    `=` parts from `@>`, both in the degenerate handling (§6), not the gather: **(a)** a NULL
    *element* of `const` does **not** make the bound empty (unlike `@>`, where `@> {…,NULL}` is
    never TRUE) — `col = ARRAY[1,NULL]` legitimately matches a row `{1,NULL}`, which carries the
    term `1`, so the `@> {1}` bound finds it and the residual `=` confirms; **(b)** when `const`
    has **no** non-NULL element the bound has no element term. The empty array `'{}'` equals exactly
    the rows holding an empty array, so `col = '{}'` gathers **the empty item alone** (PostgreSQL's
    `GIN_SEARCH_MODE_INCLUDE_EMPTY` for `=`). An all-NULL `const` (`'{NULL}'`) matches rows that carry
    no entry at all (`{NULL}`, `{NULL,NULL}`), so the index cannot enumerate them — this **falls
    back to the full scan** (like `@> '{}'`), not a provably-empty bound. A whole-NULL `const`
    (`col = NULL`) is 3VL-NULL for every row → provably empty (§6).
- **Float terms.** A float element's term is its `float-order-preserving` key
  ([encoding.md §2.8](encoding.md)), which canonicalizes `-0 → +0` and every NaN payload to one
  NaN — so term equality is exactly SQL float `=` under PostgreSQL's total float order (`-0 = +0`,
  `NaN = NaN`; [float.md §3](float.md)), and PG's `array_ops` (whose `float4`/`float8` element
  comparison is that order) agrees. A stored `{-0}` and a query `0` share a term; `{0,-0}` and
  `{NaN,NaN}` each extract ONE term (the dedup of §4 is over canonical bytes). jed resolves a
  float comparison across widths at `f64`, the `f32` side widened exactly ([float.md §2](float.md)), so a query
  element of the other width (`f64 = ANY(f32[])`, `f32 = ANY(f64[])`, or the always-FALSE
  cross-width array `=`) is converted to the element width before encoding: an `f32` widens
  exactly; an `f64` narrows only when it **is** an `f32` (`(f32)x == x`, or NaN) — otherwise no
  `f32` element can equal it, so it has no term: `= ANY`, `@>`, and `=` are then provably empty
  (every query element must be present), and `&&` simply drops it. Cross-width `@>`/`&&` do not
  resolve (`42883`), so only `= ANY` and `=` reach this.
- **Interval terms.** An interval element's term is its 16-byte `interval-span-i128` key
  ([encoding.md §2.10](encoding.md)) — the signed 128-bit span `(months·30 + days)·86_400_000_000 +
  micros`, PG's `interval_cmp_value` — so term equality is exactly SQL interval `=`, and PG's
  `array_ops` (whose `interval` element comparison is that span) agrees: `1 mon`, `30 days`, and
  `720:00:00` are ONE term. A row storing `{30 days}` is in the posting list a query `'1 mon' =
  ANY(col)` gathers, and `{1 mon,30 days}` extracts ONE term (the dedup of §4 is over canonical
  bytes). Only the term canonicalizes: the stored value keeps each interval's own three fields, and
  the residual recheck (§6) compares by span too, so the rows are PG's. Interval compares only with
  interval, so there is no cross-type query value to convert. The interval key width (16) is not
  its value-codec width — the gather recovers each storage key by skipping the *term's* own length
  (§4), never a per-type value width.
- **Numeric terms.** A decimal element's term is its value-based `decimal-order-preserving` key
  ([encoding.md §2.5](encoding.md)), so `1.5`, `1.50`, and `1.500` are one term (§4.3), as
  PostgreSQL's `numeric` equality makes them one value. An integer and a decimal compare by value
  (`2 = 2.0`), and jed resolves `c = ANY(col)` with `c` an integer against a `decimal[]` column, or a
  decimal against an integer array, without converting the operand. So the query value is converted
  to the element type before its term is taken: an integer becomes the decimal of the same value
  exactly; a decimal becomes an integer only when it is integral and within the element's range
  (`2.0` → `2`), and otherwise equals no element, so `= ANY` is provably empty. An integer outside a
  narrower integer element's range (`5000000000` against `i32[]` from a sibling column) likewise
  equals no element. Only `= ANY` reaches this: array `@>`, `&&`, and `=` across integer and decimal
  element types do not resolve (`42883` / `42804`), and an integer or decimal meeting a float is
  the float comparison of [float.md §6](float.md) (the integer or decimal cast to `f64`), not this
  conversion.
- The original predicate rechecks candidate rows. The covering read in
  §6 can prove a complete integer-array predicate from the postings alone.
  Lossy opclasses and superset strategies still require a recheck.

### 2.1 `jsonb_ops` (a `jsonb` column)

PostgreSQL's default `jsonb` GIN operator class, term-for-term (`gin_extract_jsonb` /
`gin_extract_jsonb_query` in `jsonb_gin.c`), with jed's own byte form for each term (§4.1).

- `extract_index_terms(doc)` walks the **whole document** (every nesting level) and emits:
  - a **key** term for every object member's **key**;
  - a **key** term for every **string** that is an **array element** — including a top-level
    scalar string, which PostgreSQL stores as a one-element raw-scalar array (this is why `?`
    matches a string array element and an equal top-level string, and why the index finds them);
  - a **value** term for every other **scalar** — an object member's scalar value (a `null`,
    boolean, number, or **string** value term), and a non-string array element or top-level
    scalar (a `null`, boolean, or number value term).

  Containers (objects, arrays) produce no term of their own; only their keys and scalars do. The
  term set is deduplicated by its bytes (§4). A SQL NULL column value, `{}`, `[]`, and a document of
  only empty containers yield **zero** terms.
- `extract_query_terms(Q, strategy)`:
  - `@>` (`json_contains`, `col @> Q` or `Q <@ col`): `extract_index_terms(Q)`, mode **ALL**. A NULL
    `Q` is provably empty; a `Q` with **no** terms (`{}`, `[]`, `[[]]`, …) **falls back to the full
    scan** (PostgreSQL's `GIN_SEARCH_MODE_ALL`): `{}` is contained by every object, and the index
    cannot enumerate term-less rows.
  - `?` (`json_has_key`, `col ? k`): the single key term of `k`, mode **ALL**. A NULL `k` is
    provably empty.
  - `?|` (`json_has_any_key`, `col ?| K`): the key terms of `K`'s **non-NULL** elements, mode
    **ANY**. A NULL `K`, or a `K` with no non-NULL element, is provably empty.
  - `?&` (`json_has_all_keys`, `col ?& K`): the key terms of `K`'s **non-NULL** elements, mode
    **ALL**. A NULL `K` is provably empty; a `K` with no non-NULL element (`'{}'`, `'{NULL}'`)
    falls back to the full scan (`?& '{}'` is TRUE for every non-NULL document).
- **Soundness.** For every row where the operator is TRUE, every query term is among the row's
  terms, so the ALL/ANY gather is a **superset** of the matching rows and the residual recheck makes
  it exact. For `@>` this rests on PostgreSQL's containment rule ([json-sql-functions.md
  §1.2](json-sql-functions.md)): each contained key must appear in the containing object, each
  contained scalar must *equal* a scalar at the corresponding position — a member value of the same
  kind, or a direct array element — and only the **top level** admits an array containing a bare
  scalar. Every one of those matches lands on an identical term. For `?`/`?|`/`?&`, a top-level key,
  string array element, or equal top-level string is a key term by construction.
- **Lossy, always rechecked.** The gather ignores structure (a key found at another nesting level, a
  value under a different key) and string terms may be truncated (§4.1), so candidates include false
  positives; the residual operator removes them. PostgreSQL marks every `jsonb_ops` strategy
  `recheck = true` as well.
- **Also accelerated:** the jsonpath operators `col @? P` / `col @@ P`, through the term tree of §2.2.
- **Not accelerated:** `=`, the jsonpath *functions* (`jsonb_path_exists`, `jsonb_path_match`, …,
  which PostgreSQL does not index either), and every other `jsonb` operator. `jsonb_path_ops` (hashed
  paths, `@>` only) is not offered.

### 2.2 `jsonb_ops` jsonpath strategies (`@?`, `@@`)

PostgreSQL's `jsonb_ops` serves `col @? P` (strategy 15) and `col @@ P` (strategy 16) by extracting
from the jsonpath an AND/OR **tree** of terms (`extract_jsp_query` in `jsonb_gin.c`); jed extracts the
same tree, with the soundness corrections in §9 and the same §4.1 term bytes. A row is a candidate when the tree is TRUE
with each leaf read as "the row carries this term" (PostgreSQL's `execute_jsp_gin_node`); the
operator always rechecks (PostgreSQL marks both strategies `recheck`).

**What is extracted.** PostgreSQL extracts *statements* of one kind, `accessors == scalar`: a
comparison `==` with a step-less `null` / boolean / number / string literal on either side (the left
side wins when both are literals) and, on the other, a path starting at `$` or `@` whose accessors
are `.key`, `.*`, `.**`, `[*]`, and `[…]` subscripts, possibly with filters. Walking the accessors:

- `$` restarts the path at the root; `@` continues the path of the enclosing filter.
- a filter `? (pred)` extracts `pred` against the path so far and keeps its node, if any;
- any other accessor — an item method, a variable, a literal, `last`, arithmetic, a parenthesized
  predicate — ends the walk, keeping only the filter nodes found so far (no keys, no scalar).

A completed walk with a scalar contributes a **KEY** term per `.key` accessor (in PostgreSQL's
order, last accessor first) and the **scalar's** term: a `null`, boolean, or number value term; a
string is a key term **or** a string value term (an `OR` node), because `jsonb_ops` indexes a string
array element as a key. In `strict` mode the last accessor pins the string: `.key`
or `.*` → the value term; `[*]` or `[…]` → the key term; `.**` or none (the root) → either.
A top-level string carries a key term even in strict mode (§9). The statement's nodes are
AND-ed. `exists (path)` contributes only that path's filter nodes (an `EXISTS` with a scalar-less walk
adds no terms — PostgreSQL deliberately skips them as non-selective).

**Combining.** `p && q` → AND, `p || q` → OR, `!p` flips the operator by De Morgan: under an odd
number of `!`, `&&` is an OR and `||` an AND, and `==` / `exists` extract nothing (`!(a == 1)` holds on
rows without the term). An OR with an unextractable side is unextractable. An AND with an
unextractable side keeps the other side. `!=`, `<`, `<=`, `>`, `>=`, `starts with`, `like_regex`, and
`is unknown` extract nothing.

**The two operators.** `@?` is `EXISTS(P)`: a path body extracts its filters; a predicate body
(`$.a == 1`) extracts nothing. `@@` reads a predicate body; a path body extracts nothing. Nothing
extracted at the top is the **full-scan fallback** (PostgreSQL's `GIN_SEARCH_MODE_ALL`); a NULL `P` is
provably empty. Lax/strict follows the path's mode word.

**Normal form.** The tree is normalized before the gather and the estimate: nested nodes of one kind
are spliced into their parent, each node keeps its leaf terms as a distinct, byte-ordered set and
its non-leaf children in extraction order, and a node with one child is that child. A
multi-column index prefixes each leaf with the column tag (§4.4).

**Evaluation (the gather).** A term reads its whole posting list. An OR unions its leaves' lists (byte
order) and then its children's candidates (in order). An AND runs the ALL-mode skip-scan (§6.2) over
its leaves — or, with no leaf, starts from its first child — and then intersects each following
child's candidates in order, stopping as soon as no candidate survives (the remaining children are not
read and charge nothing). Every other strategy is the one-level special case: mode ALL is an AND of
terms and mode ANY an OR, so their reads and charges are unchanged. Costs are §6's.

**Example.** `doc @@ '$.a.b == "x" && $.n == 1'` in lax mode is
`AND({key a, key b, key n, num 1}, [OR({key x, str x})])`: the skip-scan intersects the four leaves,
then the survivors are intersected with the union of the `x` key and value lists.

## 3. DDL semantics (PG-matched where the surface overlaps; oracle-probed)

`USING` is **not reserved** (CLAUDE.md §3 / [grammar.md §30](grammar.md)): it is recognized
positionally after the table name (before the column list, PostgreSQL order), so a table or
column may still be named `using`. The method name (`gin` / `btree`) is a bare identifier resolved at execution,
like a type name.

**Validation order at `CREATE INDEX … USING gin`** (deterministic, extends
[indexes.md §2](indexes.md)):

1. The table must exist — **42P01**.
2. The access method must be known — `gin` or `btree`; anything else is **42704**
   (`undefined_object`, "access method does not exist: {name}"). PG's code for an unknown
   access method.
3. The key column must exist — **42703** — and satisfy the opclass:
   - a **`jsonb`** column takes `jsonb_ops` (§2.1);
   - a column of a host type that registers a GIN opclass of its own takes it (format v88,
     [host-types.md §7.4](host-types.md));
   - any other **non-array** column (including `json`) has no GIN operator class — **42704**
     (PG's "data type … has no default operator class for access method gin"; jed matches the
     code, house-style message);
   - a **`json[]`** column is **42883** — `json` has no equality, so array containment cannot
     compare its elements (PG's "could not identify a comparison function for type json"; jed
     matches the code, house-style message);
   - an array whose element type is **not admitted** is **0A000** this slice. The admitted
     element types are the integers (`i16`/`i32`/`i64`), `boolean`, `uuid`, `date`, `timestamp`,
     `timestamptz`, `f32`, `f64`, `interval`, `text`, `bpchar`, `bytea`, and `decimal` — the scalar
     keys a `PRIMARY KEY` / ordered-index key column accepts ([indexes.md §1](indexes.md)), because a
     GIN term is that key encoding (§4, §4.2, §4.3) — plus an **enum**, a **keyable composite** (every
     field, recursively, a key type — the gate a composite `PRIMARY KEY` passes,
     [composite.md §6](composite.md)), and **`jsonb`**, each termed by its key (§4.6). A composite
     with a `jsonb`, `json`, or array-of-composite field stays **0A000** (§10; PG builds the first and
     third and raises `42883` for the second — documented divergences recorded in the oracle override
     ledger). A `text[]` column with any collation is admitted; its terms do not depend on the
     collation (§4.2).
4. **`UNIQUE` with `USING gin`** is **0A000** (uniqueness is undefined for an inverted
   index — §1; PG raises `0A000` too: "access method gin does not support unique indexes").
5. **More than 32 key columns** is **54011** ("cannot use more than 32 columns in an index",
   PostgreSQL's `INDEX_MAX_KEYS`). Each key column passes step 3 in key order; a column may repeat
   (PostgreSQL allows it). An expression key is `0A000` for GIN, as before.
6. The explicit name, if any, is checked against the relation namespace — **42P07** (§
   [indexes.md §2](indexes.md), unchanged).

**`ALTER COLUMN … TYPE`** re-applies step 3 to every surviving index that keys the column
([alter.md §3.3](alter.md)): retyping a GIN-indexed column to a type with no GIN operator class is
**42704**, to a deferred array element type **0A000** — PostgreSQL likewise rebuilds the index under
the new type and fails the same way. (The same gate applies per index kind: an ordered index's
column must stay key-encodable, `0A000`; a GiST column must keep a GiST operator class, `42704`/
`0A000`.)

**Auto-naming** is unchanged from the ordered index — `<table>_<col>_idx` with the smallest
free suffix (the access method does not change the name; PG agrees). **`DROP INDEX`** /
**`DROP TABLE`** treat a GIN index exactly as any index ([indexes.md §2](indexes.md)). DDL
cost: `CREATE INDEX … USING gin` charges its build **scan** (§6, identical to the ordered
build — the table scan, not the unmetered entry writes); `DROP INDEX` charges 0.

## 4. The index entry: terms, no payload

A GIN index is a B-tree of **entries** ([indexes.md §3](indexes.md) — same empty-payload
records, same pages, same splits), but with **many entries per row**: one per term the
opclass extracts. An entry key is:

```
entry_key = posting_prefix ‖ row_storage_key
posting_prefix = 0x00 ‖ element_key      (array_ops: an element term — format_version 64)
               │ 0x02                    (array_ops: the empty item — format_version 64)
               │ term                    (jsonb_ops: the flagged term of §4.1)
```

- **The `array_ops` category byte** (`format_version` 64) is PostgreSQL's `GinNullCategory`:
  `0x00` (`GIN_CAT_NORM_KEY`) leads every element term, and `0x02` (`GIN_CAT_EMPTY_ITEM`) alone is the
  posting prefix of the rows whose array has no element (§2). An element key may be any byte string
  of its width — every 4-byte string is some `i32` key — so only a leading byte can keep the empty
  item's postings out of every element's prefix range. `0x01` (`GIN_CAT_NULL_KEY`, a NULL element)
  and `0x03` (`GIN_CAT_NULL_ITEM`, a NULL array) are **reserved, never written**: no accelerated
  operator can be TRUE on a NULL array or because of a NULL element, so jed records neither (a record
  under them is an entry no row derives, which the integrity check reports). The category frames the
  term like the column tag of §4.4: the opclass's term (what §2 extracts and ANALYZE counts,
  [statistics.md §4.5](statistics.md)) is the bare `element_key`. A `jsonb_ops` term needs no
  category, because its flag byte (§4.1) already starts every term and it has no empty item.
- For `array_ops`, `element_key` is the element type's order-preserving key encoding
  ([encoding.md §2.1](encoding.md)) — fixed-width for every admitted element type but `text`,
  `bytea`, and `decimal`, whose keys self-delimit too, also after the 128-byte cut (§4.2, §4.3), so
  the term needs **no presence tag and no further framing** (a GIN term is never NULL — §2). It is the *same* per-type key encoder a `PRIMARY KEY` /
  ordered-index key column uses, so a `uuid[]` term is the 16 raw bytes, a `date[]` term the
  i32 sign-flipped day count, a `timestamp[]` term the i64 sign-flipped microseconds, an
  `f64[]`/`f32[]` term the canonicalized `float-order-preserving` bits (§2 *Float terms*), an
  `interval[]` term the 16-byte `interval-span-i128` span (§2 *Interval terms*) — each
  already byte-pinned by that type's key-encoding vectors and PK goldens; a `text[]` term is the
  `C` text key of the element's first 128 bytes (§4.2); a `bytea[]` term the bytea key of its first
  128 bytes and a `decimal[]` term the first 128 bytes of its value-based key (§4.3); an enum,
  composite, or `jsonb` element's term is the first 128 bytes of its key (§4.6).
- The **row storage key** (the encoded PK, or the synthetic-rowid key) is the **suffix**,
  exactly as in an ordered index: it makes every entry unique, names the row, and — since
  every posting prefix self-delimits — is recovered by skipping the prefix. So all rows
  carrying a term `t` are the **contiguous entry range** `[p, byte-successor(p))` of its posting
  prefix `p` — the term's *posting list*, read by one prefix range scan. (In the rest of this doc a
  gathered "term" means its posting prefix.) No separate posting-tree structure exists; the inverted index *is* the ordered
  entry B-tree.

### 4.1 `jsonb_ops` term bytes

A `jsonb_ops` term is a flag byte then a body:

```
term  = flag (u8) ‖ body
flag  = 0x01 key │ 0x02 null │ 0x03 boolean │ 0x04 number │ 0x05 string value
        (│ 0x10 on a key / number / string whose body was truncated)
body  = null:    (empty)
        boolean: 0x00 false │ 0x01 true
        key, string value: text-terminated-escape (encoding.md §2.4) of the first
                           min(n, 128) bytes of the string's UTF-8 encoding
        number:  text-terminated-escape of the first min(n, 128) bytes of the value's
                 decimal-order-preserving key (encoding.md §2.5)
```

The flag values are PostgreSQL's `JGINFLAG_KEY`/`NULL`/`BOOL`/`NUM`/`STR` and its `JGINFLAG_HASHED`
bit. A **number** term encodes the *value*, not the display scale, so `1.5` and `1.50` share a term
(numeric `=`), as PostgreSQL's normalized numeric text does. A string body is the exact UTF-8 (the
`C` collation, json.md's string equality).

**Truncation (128 bytes).** A body source longer than 128 bytes keeps only its first 128 bytes and
sets `0x10` in the flag. Equal values truncate identically, so the term stays sound (a superset;
the recheck removes the collisions), and every term is at most `1 + 2·128 + 2` bytes, so a GIN entry
always fits a node: a huge string or number in a document never makes its row unindexable.
PostgreSQL hashes over-long strings (`JGIN_MAXLENGTH`); jed truncates because a prefix needs no
cross-core hash function and is byte-identical by construction. The cut is at a byte, not a
character boundary — a term is bytes, never decoded.

**Self-delimiting.** A `null` term is one byte, a `boolean` term two, and every other body ends in
the `0x00 0x01` terminator that never occurs inside an escaped body, so no term is a proper prefix of
another. The posting list of a term `t` is therefore the entry range `[t, byte-successor(t))`, and
the storage key is the entry's suffix after `t` — exactly the `array_ops` gather (§6), now with
variable-width terms.

### 4.2 `text[]` element terms

A `text` element's term is its `C` text key — `text-terminated-escape` over the UTF-8 bytes
([encoding.md §2.4](encoding.md)) — taken over at most its **first 128 bytes**:

```
term = text-terminated-escape(utf8(element)[0 .. min(n, 128)])
```

- **Not the collation's sort key.** A collated `text[]` column (`COLLATE "unicode"`) still keys its
  terms by raw bytes. Every collation jed ships is deterministic, so text `=` — and therefore `@>`,
  `&&`, `= ANY`, and array `=` element matching — is byte identity under any collation
  ([collation.md §6/§7](collation.md)), and byte terms are exact for it. A GIN index therefore never
  depends on a collation table: a collation upgrade leaves its entries unchanged, and the skew
  guard has nothing to check. (A future non-deterministic collation would need a different term,
  [collation.md §14](collation.md).)
- **The 128-byte cut.** For an element of at most 128 bytes the term is exactly its text key. A
  longer element keeps its first 128 bytes, cut at a byte, never a character boundary. Every element
  sharing those bytes shares the term, including the 128-byte string that equals them. The gather
  is then a superset that the residual operator rechecks, and an entry always fits a node, so a
  long string never makes its row unindexable. Unlike `jsonb_ops` (§4.1) there is no truncation
  flag: a cut term and the term of the identical 128-byte prefix are the same, and the recheck
  separates them. PostgreSQL's `array_ops` stores whole elements and has no cut.
- **Self-delimiting.** The `0x00 0x01` terminator never occurs inside an escaped body, so no term is
  a proper prefix of another; the posting list and storage-key suffix rules are the ones above.

- **`bpchar[]`.** A `bpchar` element's term is the text term of the element with its trailing
  U+0020 spaces stripped — its `bpchar-trimmed-terminated-escape` key ([encoding.md §2.18](encoding.md))
  cut like text's:

  ```
  term = text-terminated-escape(utf8(rtrim_spaces(element))[0 .. min(n, 128)])
  ```

  `bpchar` `=` ignores trailing spaces ([bpchar.md §4](bpchar.md)), so `'a'` and `'a  '` share a term,
  and the strip comes before the cut. A query value is stripped the same way whether it arrives as
  `bpchar` or `text`: two values equal under either comparison have equal stripped prefixes, so the
  gather stays a superset and the residual decides. A collated `bpchar[]` column keys raw bytes, as
  `text[]` does.

### 4.3 `bytea[]` and `decimal[]` element terms

Both are variable-width keys cut, like text, so an entry always fits a node:

```
bytea term   = bytea-terminated-escape(element[0 .. min(n, 128)])
decimal term = decimal-order-preserving(element)[0 .. min(k, 128)]
```

- **`bytea`** ([encoding.md §2.6](encoding.md)) is text's rule over raw bytes: the first 128 bytes of
  the value, each `0x00` escaped to `0x00 0xFF`, then the `0x00 0x01` terminator. bytea `=` is byte
  identity, so the term is exact up to the cut. An embedded or trailing `0x00` byte is part of the
  term, never its end, and the empty value `\x` is a term (`00 01`). A term is at most `2·128 + 2`
  bytes.
- **`decimal`** ([encoding.md §2.5](encoding.md)) keeps the first 128 bytes of the element's whole
  key, with no re-escaping. The key encodes the value, not the display scale, so `1.5`, `1.50`, and
  `1.500` share a term and `0` at any scale is the one byte `04`. A key is 5 header bytes, one byte per
  base-100 digit pair, and a terminator, so a value with up to 244 significant digits keeps its whole
  key; a longer one keeps its first 123 pairs (246 digits) and loses its terminator. Values that agree
  on sign, exponent, and those digits share the term, and the recheck separates them.
- **Self-delimiting after the cut.** A bytea term ends in its terminator, as text's does. A decimal
  term is either a whole key, which ends in its terminator (`00`, or `FF` for a negative), or exactly
  128 bytes. A whole key cannot be a prefix of a cut one, because the cut key's byte at that position
  is a digit pair, never the terminator (pairs are `01`–`64`, `9B`–`FE` complemented). A cut key
  cannot be a prefix of a whole key, which is at most 128 bytes. So no term is a proper prefix of
  another, and the posting-list and storage-key rules of §4 hold.
- **No flag**, as for text: a cut term and a whole key with the same 128 bytes cannot both occur for
  decimal (a whole key of exactly 128 bytes ends in its terminator), and for bytea the recheck
  separates the 128-byte value from its longer extensions. PostgreSQL's `array_ops` stores whole
  elements and has no cut.

### 4.4 Multi-column indexes: the column tag

A GIN index over several key columns holds every column's entries in one entry tree, each prefixed
by its **column tag** — the column's 0-based key position as one byte, PostgreSQL's per-entry
attribute number (`gin_index_getattr`):

```
entry_key = column_tag (u8) ‖ posting_prefix ‖ row_storage_key   (a multi-column index)
entry_key = posting_prefix ‖ row_storage_key                       (a single-column index)
```

The posting prefix is the column's own opclass prefix (§4, §4.1–§4.3: an `array_ops` column's
category byte and element key, or its empty item; a `jsonb_ops` column's flagged term), so a
multi-column index may mix an array and a `jsonb` column. The tag keeps the columns' posting lists apart — `tag ‖ term` is the
posting prefix, self-delimiting because the tag is one byte and the term self-delimits — and a
repeated column (`USING gin (a, a)`) stores the same terms under two tags. Entries ascend by tag,
then term, then storage key, so the build's sort (§5) and the from-scratch tree shape stay a function
of the entry set. A single-column index has no tag, as in PostgreSQL, so its bytes are unchanged.

**Queries.** A query on any key column can use the index (PostgreSQL's multicolumn GIN). For each
key column, in key order, the bound looks for that column's first accelerable conjunct of the
`WHERE` AND-chain (the single-bound matcher, §6). With one such column, its query terms are prefixed
with that column's tag and gathered exactly as for a single-column index (the skip-scan's spans and
leaf groups read the tagged ranges). With **two or more** (capability `query.gin_multi_column_and`)
the bound is **combined**: one gather of the AND of the columns' term trees, PostgreSQL's single
Bitmap Index Scan with one `Index Cond` per key column (`a @> '{1}' AND b && '{2,3}'`). Each column's
operand is evaluated and its terms extracted in key order (unmetered); a column whose query is
provably empty (§6 step 1) makes the whole bound read nothing; a column whose matches the index
cannot enumerate (the full-scan fallbacks) contributes no tree and is left to the residual filter,
and only when every column falls back is the bound a full scan. The remaining trees are tagged and
joined under one AND, normalized as a term tree (§2.2), so ALL-mode terms from every column merge
into one skip-scan (§6.2) and each mode ANY column (`&&`, `<@` with its empty item, `?|`) is an OR
child intersected after it. The whole `WHERE` stays the residual filter. Failing any single conjunct,
the first key column with an accelerable disjunction (§6.3) bounds the scan, and an `OR` across key
columns is a multi-arm bound (§6.3). The sibling index-nested-loop bound (§6.1) tries each key column
alone, in key order.

**Estimates.** Term statistics are per column ([statistics.md §4.5](statistics.md)), so a multi-column
bound's rows and `gin_entry` come from its column's facts unchanged; only its page estimate scales
against the index's total entries, the sum of every key column's estimated term occurrences (a column
without term facts contributes none). A combined bound's structural selectivity is the AND fold of its
columns' access-method classes in key order ([estimator.md §7.1](estimator.md)); with term statistics
on every combined column it folds the columns' estimates in key order like a term tree's AND node
([statistics.md §6.1](statistics.md)) — the first column's rows and entries, then each later column
adds its entries and scales the rows by its `rows / N` — and any column without a term estimate keeps
the structural default for the whole bound.

### 4.5 Posting runs (`format_version` 47, revised in 93)

A term's ascending list of distinct storage keys is cut into **runs**. Each run is
one key in the entry tree with empty payload.

```
run_key = term ‖ last ‖ body ‖ u16 BE (flags | len(body))
```

`term` is the posting prefix including any column tag (§4/§4.4). `last` is the
largest storage key in the run. The high bit of the trailer selects the codec.
The low 15 bits give the body length in bytes. All varints use minimal unsigned
LEB128. The choice depends entirely on the current keys' encoded bytes.

- **Gaps** (`flags = 0x8000`). Use exactly when there are at least two keys
  and every key is eight bytes long. Interpret the ordered bytes as unsigned
  big-endian integers. For ascending keys `k[0..n)`, append
  `varint(k[i] − k[i−1])` for `i = n−1, …, 1`, in that order. Decode from
  `last` by subtraction, then return keys in ascending order. Each gap is
  positive and fits in 64 bits, so a tenth byte must be 1. Reject underflow.
  This works across a signed key's zero boundary and requires no type test.
- **Front coding** (`flags = 0`). For every other run, encode each key except
  the last in ascending order as
  `varint(shared) ‖ varint(len(key) − shared) ‖ key[shared..]`. The base is
  the previous key, or `last` for the first key. `shared` is their longest
  common prefix in bytes. If the suffix and the remaining base both
  have a byte at the split, those bytes must differ. Both lengths fit
  in a single byte under the run limit. A singleton has an empty body
  and a zero trailer.

A decoder given the term length rejects a bad length, wrong codec, truncated
or overflowing varint, nonminimal varint, invalid shared prefix, empty key,
or failure of strict ascending order as `XX001`. Consume the entire body.
Reject a multi-key run over **64 bytes** (`GIN_RUN_MAX_BYTES`, including
the term and trailer). A singleton may exceed that limit. A bounded decoder
must allow one posting per body byte plus the maximum, at most 55 keys even
with an empty term. Scratch space stays bounded independently of the posting
list. Cost checkpoints remain per run with one `gin_entry` per decoded
posting (§6), under both ceilings.

**Routing.** The runs of a term occupy `[term, successor(term))` and have
disjoint ordered storage-key ranges. The term and storage-key encodings are
prefix-free within the index, so `term ‖ last` decides their order. A lookup
for `k` seeks the first record at or after `term ‖ k`. Every GIN leaf
separator copies just `term ‖ last` from the first run on the right. This
keeps the boundary stable when an edit changes only the compressed body.
The same copy-up rule applies during splits and redistribution (§5.2 and
[format.md](../fileformat/format.md), *Fan-out*). Interior promotions
carry that separator unchanged.

**Build.** `CREATE INDEX` (and every rebuild — `ALTER TABLE … TYPE`, a re-keying `ALTER`, the
collation realign) packs each term's sorted storage keys **greedily**: a run takes the next key while
its encoded key stays within 64 bytes. Evaluate the codec of the entire
candidate on each append, including switches to mixed widths. Runs are inserted in key order, so the from-scratch tree is a function
of the posting set, and that is the image the golden fixtures pin.

**Maintenance.** An individual insert or removal edits one run. Section 5
specifies how bulk statements combine these edits.

- **Insert `(term, k)`.** The run at or after `term ‖ k` takes `k` (its `last` is larger, so `k` lands
  inside it); if the run now exceeds 64 bytes it is split into its first `⌈n/2⌉` keys and the rest,
  each split again the same way until it fits or holds one key. With no such run, `k` is above every
  run of the term: it joins the term's **last** run (the last record before `term ‖ k`) when that run
  stays within 64 bytes, and otherwise starts a new run `{k}`. Appending ascending keys therefore packs
  exactly as the build does.
- **Remove `(term, k)`.** The run at or after `term ‖ k` loses `k`; an emptied run is deleted, and a
  run whose recoding grew past the limit (a removed middle key can lengthen the next key's suffix) is
  split as above. Runs are never merged.

A removal may reuse bounded scratch while decoding and recoding one run.
Validate the entire run before mutating, including the tail after a match.
Choose the codec again for the survivors. In gap coding, dropping
an interior key joins its two adjacent gaps. In front coding, the first
key uses the surviving maximum as its base and the successor of a removed
key uses its new predecessor. The output must be the
canonical encoding of the survivors. Keep the ordinary split and empty-run
rules. A replacement for a valid run has a unique key by construction,
so an insertion may omit a separate existence probe. Use §5.2 for
one-for-one replacements. A split still removes the old run before
inserting the new runs in order.

Each edit costs one run (at most 64 bytes plus one key) regardless of the posting list's length, so
maintenance stays bounded per posting. The layout depends on the statement history, as a B-tree's
shape does; the same history produces the same records in every core.
`spec/encoding/gin_posting_runs.toml` pins the codec, the greedy build, and maintenance histories,
verified by an independent Ruby reference and checked by every core.

**Readers.** A posting read decodes every run of its range and charges one `gin_entry` per storage
key decoded (§6). Term statistics ([statistics.md §4.5](statistics.md)) count postings from the table
rows, never from the index, so they are unchanged.

**Term extraction is a SET (dedup is mandatory, not an optimization).** A row
`{1, 1, 2}` yields the terms `{1, 2}` — one entry each. Two `1` entries for one row would
be the identical key `encode(1) ‖ storage_key` and collide on insert (the index's
uniqueness invariant — [indexes.md §3](indexes.md)); deduping the elements is what keeps
each `(term, row)` pair unique. A NULL array **column value** and an array of only NULL
elements yield **zero** entries — so they are absent from every posting list, which is exactly
correct for `@>`/`<@`/`&&`/`= ANY` (a NULL array matches nothing, and a NULL element is contained by,
contains, and overlaps nothing). An empty array `{}` yields exactly **one** entry, the empty item
(§4, `format_version` 64), which only the `<@` and `= '{}'` gathers read. For `jsonb_ops` a
document's terms are deduplicated by bytes, and a NULL, `{}`, or `[]` document has no entry.

### 4.6 Enum, composite, and `jsonb` element terms

Each is the first 128 bytes of the element's own key, with no re-escaping:

```
enum term      = enum-sortkey-terminated(element)[0 .. min(k, 128)]   (encoding.md §2.17)
composite term = composite-field-slots(element)[0 .. min(k, 128)]     (encoding.md §2.15)
jsonb term     = jsonb-order-preserving(element)[0 .. min(k, 128)]    (encoding.md §2.13)
```

- **Equal elements, equal terms.** Array containment, overlap, membership, and equality compare
  elements with the element type's btree equality — PostgreSQL's `array_contain_compare` through the
  type cache — and each key is canonical under it. A **composite** compares field by field with two
  NULL fields equal (PostgreSQL's `record_eq`, so `ARRAY[ROW(2,NULL)::t] <@ ARRAY[ROW(2,NULL)::t]` is
  TRUE), and its key gives a NULL field the one byte `0x01` and keys every present field by value
  (`1.5`/`1.50`, `-0`/`0`, `'a'`/`'a  '` for a `bpchar` field, span-equal intervals). A **`jsonb`**
  key keys numbers by value and strings by bytes, over the canonical member order. An **enum** keys
  its label's sort key, one per label. So the gather finds every row an exact comparison would.
- **The 128-byte cut.** A longer key keeps its first 128 bytes; elements sharing them share the
  term, and the residual operator rechecks, as for `text` (§4.2). A key of at most 128 bytes is
  whole.
- **Self-delimiting after the cut.** Each key is self-delimiting, so no whole key is a proper prefix
  of another. A whole key (at most 128 bytes) cannot be a proper prefix of a cut one, since it would
  then be a prefix of the longer key that was cut. A cut key (exactly 128 bytes) cannot be a proper
  prefix of any term, which is at most 128 bytes. So no term is a proper prefix of another, and the
  posting-list and storage-key rules of §4 hold.
- **Query values.** An array operand `Q` has the column's array type (resolution coerces it —
  [array-functions.md §10](array-functions.md)), so its elements key by the column's field types. A
  `c = ANY(col)` scalar may instead be an anonymous record (`ROW(2, 'x'::text) = ANY(col)`), which jed
  compares with each composite element field by field. The fields must have matching types,
  including integer widths, before the planner selects a bound (`42804` on a mismatch,
  [composite.md §5](composite.md)). An enum or `jsonb` operand always has the column's element type.
- PostgreSQL's `array_ops` stores whole elements and has no cut.

## 5. Maintenance (every write path, phase 2)

GIN maintenance is the ordinary index two-phase write ([indexes.md §4](indexes.md))
generalized from **one** entry per row to **a set**:

- **INSERT**: after a row is stored, insert the opclass's extracted entries (zero or more)
  into the index.
- **DELETE**: after a row is removed, remove its entries.
- **UPDATE**: compute the old and new **entry sets** (`term ‖ storage_key`) and apply
  the set difference — shared entries stay untouched (the same byte-identical-dirty-set
  rule as an ordered index). Changing only the indexed array moves entries for terms that
  enter or leave its element set; assigning a primary-key member re-keys the row and moves
  every entry because every storage-key suffix changes (CLAUDE.md §11 step 6).
- **CREATE INDEX on a non-empty table** scans the table once (cost: §6), extracts every
  row's term entries, and inserts them **sorted by entry key** — ascending inserts pack the
  built tree's leaves the same way the ordered build does. The sort over the full
  `(term ‖ storage_key)` entry set is part of the byte contract: it fixes the built GIN
  tree's shape, and therefore the committed pages, across cores (CLAUDE.md §8).

### 5.1 Bounded posting edits

The phase-two order below is a compatibility pin. It improves locality
and avoids repeatedly rewriting and staging the same run. Reordering can
change the tree shape and subsequent scan costs. It does not change the
record format. Apply it identically in memory and on disk, with or without
resource limits and instrumentation.

- Use the prepared entry list of each GIN index separately for DELETE and
  ordinary batch INSERT. For UPDATE with **at least 64 removals or at
  least 64 additions** on an index, apply all its removals before its
  additions, even when the primary key is unchanged. Use the batched
  order for both lists. Keep the existing edit order for smaller updates,
  for INSERT and DELETE lists below 64 entries, and for
  mixed actions (MERGE and conflict handling), index builds and rewrites.
- Form consecutive windows of 1,024 entries in the existing input order
  (statement row order, then that row's ordered entry set or difference).
  Process a window of fewer than 64 entries as individual edits in source
  order. Otherwise sort the window by unsigned bytes of the complete entry
  key, including the column tag if present. The posting prefix and storage
  key are self-delimiting. Never reorder the base rows, other indexes,
  validation or RETURNING. No sorting or grouping crosses a window.
- For removals, seek the first run at or after the next entry. Combine all
  adjacent requests of that term through the run maximum. Validate the
  entire run, subtract the requested keys and replace it once using §4.5,
  including promotion of a new maximum, splitting if necessary and deletion
  if empty. Ignore absent postings, leaving a wholly unchanged run alone.
- For additions, preserve §4.5 insertion and split order within the sorted
  window. When the remaining keys of a term append beyond its last posting,
  fill the existing tail greedily and pack the rest greedily, writing each
  finished run once. Leave an unchanged tail in place. An earlier run is
  never reopened. Keep duplicate detection and error handling.
- Reuse the existing prepared keys. Scratch references and sort work are
  bounded by one window plus one run. Check cancellation and the meter
  at the start of each window (including a short final window) and during
  long edit loops. Stage only runs actually written, using the normal
  pending-write accounting ([memory.md §7](memory.md)).
  A statement error discards the entire working change.

Ordinary GIN maintenance is included in the logical `row_write` charge
([cost.md §3](cost.md)). This includes reading the elements of large,
compressed or external arrays, which may require following an overflow
chain. Physical run rewrites carry no separate cost.

Implementations can build the final entry directly from its column
tag, category, distinct term and storage key. Deduplicate before copying
potentially long storage keys. Small arrays can sort and compact their
encoded terms in bounded scratch. Preserve the same term order, NULL
and empty-item rules, and error order.

For short runs with uniformly eight-byte storage keys, unsigned
big-endian comparisons and leading equal bytes give exactly the byte
order and shared prefixes of §4.5. A specialized subtraction must
validate the whole run, including the final maximum, and emit the
canonical survivor encoding. Use the general codec wherever the
width, framing or size assumptions fail. Width refers to encoded
bytes, independent of the declared type.

Greedy packing can track the sum of adjacent encoded lengths for each
codec. Count the term, the candidate maximum in full and the two-byte
trailer. For gaps include every adjacent gap, including the gap into
the maximum. For front coding exclude the delta into the maximum and
count the first key relative to that maximum. Preserve the oversized
singleton rule.
These shortcuts change neither the 64-byte boundary nor the work
charged under either ceiling.

### 5.2 Apply removals by index leaf

Within each **sorted removal window** in §5.1, prepare edits in old
run-key order, across terms. An edit may join the batch if its old
run is at most 64 bytes and it either disappears or has one replacement
no longer than the old run. Flush before any other changed run, then
apply that run individually as described below. Flush
at the window end. Never buffer a whole statement. At most one old and
one new bounded run per request can be pending. Sorted subtraction
cannot revisit a replacement because its maximum cannot increase.

Starting at the first pending old key, consume the longest prefix in
the same **current** leaf for which each replacement lies between the
leaf's original first and last keys, inclusive. Deletions need only the
old key. Unchanged records can separate edits. If the first replacement
fails this test, apply that one edit with the ordinary remove and insert
operations and seek again. Otherwise apply the group in place in key
order, then rebalance once as for a deletion. Unlink an empty leaf as
for a bulk delete when the group removed more than one record.
Collapse the root before seeking again. The original extrema keep the
new keys inside the routing fences and preserve at least the old shared
prefix. Disjoint runs stay ordered, so a group cannot overflow a leaf.

A group changes the index record count only for actual deletions.
Release each old staged version and stage its replacement in edit order
under the ordinary pending-write rules. Preserve saved versions and
copy-on-write isolation. Check the meter between groups, including the
ordinary operations. The logical write charges, rollback and run codec
are unchanged. This grouping is a compatibility pin for the tree shape,
independent of residency and resource limits.

Sorted requests can share a cursor while preparing a window. Advance
from the previous lower bound, including across terms. Advance past a
run only after consuming all requests through its maximum. A lower
bound that returned a different term may still match the next request.
At a gap or leaf end retain the ordinary successor search. Discard
the cursor before mutating the tree.

An edit can carry the slot where its old key was found. A slot is a
hint in the **current** routed leaf. Validate the complete old key
before using it, or prove that the original leaf and position have
not changed. Search normally on a miss. A preceding edit can move
records between leaves, so a slot miss alone never ends a group. The
ordered and disjoint posting ranges prove that a shrinking replacement
at an interior slot stays inside the fences. At an endpoint, retain
the original extrema test wherever the replacement could cross it.
No cursor or hint changes the group boundaries or the validation of a run.

When a group only replaces runs, the index leaf can keep its original
record numbers and store the changed keys in private slots
([leaf-write-cost.md §10](leaf-write-cost.md#10-proving-a-lazy-leaf-fits-or-stays-above-half-full)).
The record count is unchanged but the keys **have changed**. Use the
current keys for comparisons, prefix sizing, subsequent edits and
serialization. Never copy the original key section at commit. Each
replacement still updates its weight and pending bytes. A later insert,
delete or rebalance must carry all earlier replacements forward.

**Individual replacements.** Removing a run and immediately reinserting
its successor copies and shifts slots twice and can rebalance a leaf
based on a transient deletion. For one old run and one replacement, both
at most 64 bytes, use the same single-group edit above, including the
extrema test and rebalance on the final contents. This applies to scalar
edits, interior insertions and growth of the existing tail during batch
append. It also applies after flushing a removal window for a growing
replacement. Never mix a growth with another edit in the group.

For growth require the original leaf payload plus the increase in key
length to fit the leaf capacity. Take no credit for any possible gain in
the common prefix. The extrema test ensures the prefix cannot shrink.
On a failed fit or extrema test, or for oversized records, do the
ordinary removal then insertion. Keep existing pending-write accounting
and cancellation checkpoints. This is a tree-shape pin, independent of
whether a leaf has already been unpacked.

## 6. The planner: GIN-bounded scans (SELECT, UPDATE, DELETE)

The per-relation pushdown seam ([indexes.md §5](indexes.md), [cost.md §3](cost.md)) gains a
**third bound kind**, after the PK bound and the ordered-index equality bound. For a base
relation scanned by a **`SELECT`, `UPDATE`, or `DELETE`**, if the `WHERE` AND-chain has a conjunct
`col @> Q` / `Q <@ col` (contains), `col <@ Q` / `Q @> col` (contained by), `col && Q` (overlaps),
`c = ANY(col)` (membership), or `col = Q` (exact array equality) where `col` is a GIN-indexed array
column — or `col @> Q` / `Q <@ col` /
`col ? k` / `col ?| K` / `col ?& K` / `col @? P` / `col @@ P` where `col` is a GIN-indexed `jsonb`
column (§2.1, §2.2) — and **the
query operand is a constant** — the plan bounds the scan through the GIN index. A constant is
built from literals and `$N` parameters by operators, casts, constructors, subscripts and built-in
function calls (`Q` an array literal, `ARRAY['a', $1]`, `ARRAY[abs(-1)]`, `(ARRAY[1, 2])[1:1]`, or a
literal/`$N`-param `jsonb`; `c`/`k` a scalar or key; `K` a `text[]`). It contains no column of the
query's own relations, subquery, clock read, or call declared `volatile`: a built-in the catalog
marks `volatile` (`nextval`, `uuidv4`, `clock_timestamp`, …), or a host function, operator or
registered cast registered `volatile` ([extensibility.md](extensibility.md) §4.2). A non-volatile
host call is part of a constant as a non-volatile built-in call is (`addr << network($1)` takes a
GiST bound, [gist.md](gist.md)). It **may** read **outer columns** of an enclosing query
(capability `query.gin_correlated`): inside a correlated subquery an outer column is fixed for one
execution, so the operand is evaluated once each time the subquery's scan opens — PostgreSQL's
parameterized Bitmap Index Scan in a SubPlan (`… WHERE d.tags @> o.q`, `… WHERE o.k = ANY(d.tags)`,
`… WHERE d.tags && ARRAY[o.k, 1]`). An operand reading an outer column estimates as an unknown value
(the structural `matching` default, like an unbound parameter).
**Decision.** A volatile call is excluded because the bound evaluates its operand once while the
residual filter evaluates it per row: the two would disagree, and the result and the sequence or
entropy draws would depend on whether an index exists. With a volatile operand the predicate is a
filter over the full scan, evaluated per row as PostgreSQL does (`query/index_volatile_operand.test`).
B-tree bounds already take no such operand. A bound array parameter can supply the entire operand
(`col @> $1`, `col ?| $1`) under the container parameter rules in [api.md](api.md) §5.
**`UPDATE`/`DELETE` apply the identical bound to their target-row scan** (the gather +
residual filter that finds the rows to rewrite/remove), so the same conjunct that bounds a
`SELECT` bounds the mutation, chosen against the other candidates by the same estimate and
canonical tie order ([estimator.md §9.3](estimator.md)). The bound is over the
**pre-mutation** index
state (the `WHERE` evaluates against the old row), so the candidate set is exactly the rows the
full scan would have matched; phase 2 then rewrites/removes them and maintains every index
(the GIN entries among them) as before — the result and end state are identical to the full
scan ([indexes.md §4](indexes.md)). The array column is in the `WHERE`, hence in the touched
set, hence resolved, so GIN-entry maintenance over it stays correct. (`= ANY` is the only quantified form accelerated: the membership `c = ANY(col)` —
*not* `c = ALL(col)` or any `<>`/`<`/… quantifier, which are not a single-term posting gather;
and the indexed column must be `ANY`'s **array** operand, with `c` the scalar. Array `=` is
**commutative** — both `col = Q` and `Q = col` are recognized; the terms come from the constant
`Q` either way. `<>` is *not* accelerated.) Among several eligible GIN indexes the **lowest
name** (byte order) wins (deterministic; cost-based selection is later). Otherwise the existing
PK/ordered/full choice stands.

**Execution** — the classic inverted gather + residual filter:

1. The opclass extracts the query terms and mode (§2; `jsonb_ops`' own provably-empty and
   full-scan-fallback shapes are listed in §2.1). Several `array_ops` **provably-empty** shapes
   read nothing (like an ordered equality against NULL): `Q` is the NULL array (`@>`/`<@`/`&&`/`=`
   all → NULL for every row); `Q` contains a NULL element under `@>` (a NULL is found in no
   row → never TRUE — but **not** under `=`, see below); `&&` whose `Q` has no non-NULL element;
   and **`= ANY` whose `c` is NULL** (`NULL = ANY(col)` is NULL/FALSE for every row → never TRUE
   — reachable as a typed `NULL::i32`, since a bare untyped `NULL` operand is `42P18`); and a
   cross-width float query element **no element can equal** — an `f64` that is not exactly an
   `f32`, against an `f32[]` index (§2 *Float terms*) — under `= ANY`, `@>`, or `=` (under `&&`
   that element is merely dropped from the term set). (An
   out-of-element-range `c` cannot reach the gather: jed coerces `c` to the element type at
   resolve, rejecting it `22003` — a documented divergence from PG, which promotes the elements to
   `c`'s wider type and returns no rows; the gather range-checks `c` defensively regardless, §2.)
   Two shapes **fall back to the full scan** (rows the index cannot enumerate, because they carry
   no entry): `@> '{}'` (the empty array is contained by every non-NULL array, including the
   all-NULL-element rows); and **array `=` whose `Q` is non-empty with no non-NULL element** —
   `col = ARRAY[NULL,…]` (matches whole-NULL-element rows, which have zero index entries). Two
   shapes gather **the empty item** (§4): `col = '{}'` alone, and `<@` beside `Q`'s element terms
   (alone when `Q` has no non-NULL element).
   Array `=` with a NULL *element* but ≥ 1 non-NULL element does **not** fall back and is **not**
   empty — it gathers the non-NULL terms and lets the residual `=` confirm (`col = ARRAY[1,NULL]`
   gathers `@> {1}`, finds `{1,NULL}`, confirms). These are degenerate constant queries; the common
   case proceeds.
2. **Mode ANY** (`&&`, `<@`, `?|`): each query term's posting list is read whole by a **prefix range
   scan** of the entry B-tree (§4), and the lists are **unioned** — for `<@`, Q's element terms in
   byte order and then the empty item, whose prefix `0x02` sorts after every element's. **Mode ALL** with one term (`=
   ANY`, `?`, a one-term `@>`) reads that term's list whole. **Mode ALL with two or more terms** is
   the **skip-scan intersection** (§6.2), which reads only the shortest list whole and probes the
   others at the surviving candidates.
3. The result is the **candidate** storage-key set, in ascending storage-key order.
4. Normally fetch each candidate by point lookup and apply the original
   WHERE, preserving storage-key order. A posting key can also answer
   the following exact read without fetching a table row.

**Covering integer-array reads.** In the single-table streaming SELECT,
require a single built-in integer primary key and exactly one projection,
that bare key. No DISTINCT. The whole filter must be one built-in
`array_ops` match on a built-in integer array, using contains
(`col @> Q`, including its commutator), overlaps (either direction), or
integer membership (`c = ANY(col)`). Accept a folded integer or array
constant, a parameter, a plain integer cast of an integer binding or a
flat ARRAY of integer literals, NULLs, integer bindings and such casts.
Use only a single bound without disjunction or combined columns.
Keep the ordinary path for all other expressions, including additional
conjuncts and comparisons that require a residual check.

Apply §6 step 1 first. In particular `@> '{}'` is a full scan and still
requires its filter. When it is the only predicate on a single table
and the empty operand is known, prefer the direct table scan to the
GIN fallback ([estimator.md §9.1](estimator.md)). For actual postings the integer term encoding is
injective. The intersection, union or membership exactly identifies
true rows, including in the presence of duplicate or NULL elements.
Decode the untagged signed integer storage key, rejecting a malformed
width with XX001. Retain the requested direction, OFFSET, LIMIT, result
memory admission and row accounting. Record `scan/covering` with zero
materialized input rows. Price this work during access selection and in
EXPLAIN ([estimator.md §8.1](estimator.md)). It preserves the logical
Scan and Filter nodes and can change which access path wins.

**Ordered posting operations.** A pair of ordered posting lists can be
unioned by advancing the smaller key and advancing both on a tie. For
ALL, the same-leaf test is monotone in the last candidate. Search for
its endpoint in larger steps, then narrow to the first miss. Merge the
ordered probes with the run keys within each group. Preserve the same
group boundaries, run past the final probe, charges, and run validation
as §6.2, including variable-width storage keys.

**Fetching non-covering candidates.** Storage-key order lets a reader
hold one table leaf between pulls. Reuse a slot only after checking the
complete storage key on the same snapshot. On a miss use the ordinary
tree lookup. This also works in reverse and with variable-width keys.
Do not read ahead of a streaming LIMIT. Preserve the logical point cost
on every fetch, including a leaf hit, and compute overflow and compressed
units from the original touched columns. A mutation needs the full row.

For a streaming read, recheck on the located slot using the same
stored-column predicates as a table scan ([packed-leaf.md §11](packed-leaf.md)).
Read projection columns only for survivors, including the ability to
read cardinality from a stored count. A packed integer array can compare
its offsets directly with several query elements, including for contained-by.
Retain ordinary SQL handling for duplicates, NULLs and empty arrays.
Retain the recheck and its charges even when the operator class is exact.
Only the covering proof above removes that work. Fall back to the row
evaluator for unsupported expressions or encodings. An invariant operand
may be prepared once if it is pure and its original expression charges
and guards are preserved. Never pre-evaluate a volatile or host call.
Count a non-covering posting read under `scan/index` with profiling on.

### 6.2 The ALL-mode skip-scan intersection

An intersection needs only the rows every term carries, so it never needs the whole of a long
posting list — the common jsonb key under `doc @> '{"n": 7}'`, or a frequent array element. The
gather is, for distinct query terms `t₁ … t_k` (`k ≥ 2`):

1. **Order the terms.** Each term's **span** is the number of entry-tree nodes its posting range
   `[t, byte-successor(t))` overlaps — the overlap-node count a full read of that list would charge as
   `page_read`, computed from the resident tree skeleton without reading a leaf (the estimator's
   count, [estimator.md §8.1](estimator.md)). Computing spans is **unmetered** planning work bounded by
   `k ×` the tree height. Because runs (§4.5) put many postings in one leaf, many terms share the
   minimum span, so a term whose range lies in **one leaf** (span = height) is **peeked**: its range is
   read, charging that path as `page_read` (no `gin_entry`), and its run-record count and total run
   bytes become its finer measure. Terms are ordered by ascending span, then run count, then run bytes
   and then term bytes.

   When the first two terms both have span **height + 1**, peek just
   those two ranges, in term byte order. A range can straddle a leaf
   boundary even with few postings. Choosing by term bytes alone can then
   materialize a far larger list after a bulk write. Swap the first two
   if the second has fewer runs, breaking equal counts by fewer run bytes.
   Keep the rest in place. Each extra peek covers at most two leaves.
   Charge both paths as above and reuse the winning runs for the driver.
2. **Read the driver.** The first term's posting list is read whole, as a prefix range scan, charging
   its overlap nodes as `page_read` and each decoded posting as `gin_entry`; a peeked driver's runs are
   already read and charge only their postings. Its storage keys, ascending, are the candidates `C`.
3. **Probe each following term in order**, while `C` is non-empty. Walk `C` ascending, cutting it
   into **leaf groups**: a group starts at the next unprocessed candidate `c_i` and extends to
   `c_{i+1}, c_{i+2}, …` while the inclusive range `[t ‖ c_i, t ‖ c_j]` still overlaps a single leaf —
   its overlap-node count equals the entry tree's height (again skeleton-only and unmetered). A
   candidate's posting lives in the first run at or after `t ‖ c` (§4.5), so a group reads the runs
   from `t ‖ c_i` through the first run past `t ‖ c_j` (or to the term's end), and charges the nodes
   the range `[t ‖ c_i, E]` overlaps as `page_read`, `E` being that last run's key (or `t ‖ c_j` when
   the term ends first) — the root-to-leaf path when the run is in the same leaf. It then probes each
   candidate in its run, charging one `gin_entry` per candidate of the group. A candidate survives when
   its posting exists. The survivors become `C`. (How a core finds the runs — a lookup per candidate
   for a small group, one scan of the group's runs for a large one — is an implementation choice that
   changes neither the answer nor the charges.)
4. **Stop early.** Once `C` is empty the remaining terms are not read and charge nothing.

The result is exactly the intersection of the posting lists, in storage-key order, so rows and
emission order are unchanged; only `page_read` and `gin_entry` change. Every input — the skeleton,
the height, the run records, the term bytes, the storage keys — is cross-core identical, so the
order, the peeks, the groups, and the charges are a byte contract like the rest of the gather (§8). A probed term costs one
`gin_entry` per candidate rather than one per posting entry, plus about one root-to-leaf path per leaf
its candidates land in. The candidates are a subset of the driver's list, so a common term costs no
more than the driver does. This is PostgreSQL's GIN "fast scan" idea,
advancing long lists by the short one's keys, expressed as leaf-local probes of the entry tree.

**Narrowings this slice** (documented, relaxable, each a follow-on with its own NoREC
obligation — [conformance.md §8](conformance.md)): ordinary single-relation/mutation bounds require
a **constant** query operand; join INL additionally admits the bare earlier-sibling operand in §6.1,
but not an expression, the indexed relation's own column, a later sibling, or a correlated outer
operand. The accelerated array operators are **`@>`, `<@`, `&&`, `= ANY`, and array `=`**; `IN`
lists and `OR`s of them are §6.3. With a non-blocking `LIMIT`, posting-list gather/combine remains complete
and fully charged, then storage-key-ordered table point-lookups and residual work stop at the window
(mutations have no `LIMIT`).

### 6.3 Disjunctions (`IN` lists and `OR` of GIN arms)

When no single conjunct of the `WHERE` AND-chain is accelerable on an index's column, the planner
looks for a **disjunctive** conjunct: the first `OR` in the AND-chain whose every disjunct — the `OR`
tree flattened left to right — holds a constant accelerable conjunct on that column (the same
matcher as a single bound, so a disjunct may be an `AND` that contains one). `col IN (Q1, …, Qn)`
desugars to `col = Q1 OR … OR col = Qn` ([grammar.md §20](grammar.md)), so an `IN` list over a
GIN-indexed array column is the common case. This is PostgreSQL's `BitmapOr` of GIN index scans
(oracle-checked with `EXPLAIN`). Arms may mix strategies (`@>`, `<@`, `&&`, `= ANY`, `=`, and on a `jsonb`
column `@>`, `?`, `?|`, `?&`). A single accelerable conjunct, when present, is preferred and the `OR`
stays a residual filter. An `OR` with any arm the index cannot serve is not a GIN candidate.

**Execution.** Every arm's operand is evaluated and its terms extracted first, in source order
(unmetered, as for one bound). A provably-empty arm (§6 step 1) contributes nothing. An arm whose
matches the index cannot enumerate (`col = '{NULL}'`, `@> '{}'`, a term-less jsonb `@>`, a key-less `?&`)
makes the **whole** bound fall back to the full scan. Otherwise each remaining arm gathers as its own
strategy — mode ANY a union of whole lists, mode ALL the skip-scan of §6.2 — in source order, charging
its `page_read` and `gin_entry` exactly as a single bound would; arms whose term sets overlap are
gathered independently. The candidate set is the union of the arms' storage keys, point-looked-up
once each in storage-key order, and the complete `WHERE` remains the residual filter, so rows are the
full scan's.

**Estimate.** The structural access selectivity is the OR fold ([estimator.md §7.1](estimator.md)) of
each arm's access-method class in source order. With GIN term statistics, each arm takes its term
estimate (statistics.md §6.1) and the bound's rows, `gin_entry`, and pages use their sums (rows capped
at the column's non-NULL rows); one arm without a term estimate keeps the structural default for the
whole bound.

**Across indexes and columns** (capability `query.gin_bitmap_or`). An `OR` whose arms no single
(index, column) serves — `a @> Q1 OR b && Q2` over two GIN-indexed columns, or `a @> Q1 OR b @> Q2`
over two key columns of one multi-column GIN index — is PostgreSQL's general `BitmapOr`, one Bitmap
Index Scan per arm (oracle-checked with `EXPLAIN`). Each disjunct, flattened left to right, is
**resolved** to the first (index, key column) that accepts it under the single-bound matcher: the
relation's GIN indexes in name byte order, each one's key columns in key order. When **the relation
has no other GIN candidate** (no single accelerable conjunct and no single-column disjunction on any
GIN index), the first `OR` conjunct of the AND-chain whose every disjunct resolves is a **multi-arm
GIN bound**. (Its arms then use at least two (index, column) pairs, or the per-index rule above would
have found it.) Each arm gathers exactly as an arm of the single-column form, through its own index
and under its own column tag — same order, same charges, same provably-empty and full-scan-fallback
rules (one arm that cannot enumerate its rows makes the whole bound a full scan) — and the candidate
set is the union of every arm's storage keys, point-looked-up once each in storage-key order, with
the complete `WHERE` as the residual filter. Its candidate identity and `EXPLAIN` name are the
distinct index names in first-arm order, joined by `, ` (`GIN bound: using t_a_gin, t_b_gin`).

Its estimate follows the single-column form: the structural selectivity is the OR fold of the arms'
access-method classes in source order, and the structural index pages are, for each distinct index
in first-arm order, the selectivity applied to that index's `node_count` and clamped to
`[height, node_count]` (estimator.md §8.1), summed with saturation. With term statistics on every
arm's column, each arm takes its own column's term estimate; rows and `gin_entry` are summed (rows
capped at the sum of the distinct arm columns' non-NULL rows, then at the table's rows), and each
index's pages scale its own arms' summed entries over its own total term occurrences, summed across
the indexes. An arm without a term estimate keeps the structural default for the whole bound.

Narrowings: constant operands only — a sibling index-nested-loop (§6.1) still uses only a single
conjunct; every arm must be a GIN arm (an `OR` mixing a GIN arm with an ordered-index or GiST arm,
which PostgreSQL also serves with `BitmapOr`, is not combined); and a multi-arm bound is inventoried
only when the relation has no other GIN candidate, so it is never weighed against one.

### 6.1 Join sibling query operands

For an INNER/CROSS/LEFT join's right base relation, the same GIN strategies (the five `array_ops` and
four `jsonb_ops` shapes) may take their query
operand from a **bare column of an earlier sibling relation**. This is the opclass form of the
index-nested-loop rule: evaluate the sibling value once for the current combined left row, perform
the ordinary posting gather, fetch candidates in storage-key order, and reapply the complete ON and
WHERE predicates. NULL, empty, NULL-containing, and duplicate-term values take exactly the
provably-empty/full-scan-fallback paths above **per outer row**. A fallback scans the inner for that
outer row; it never turns an unsupported runtime value into an unsound prune. An empty/miss candidate
set on a LEFT join produces the normal NULL extension.

Detection reads ON before WHERE. The query operand is the bare earlier column or, with capability
`query.gin_sibling_expression`, any **expression** over earlier-sibling columns — reading at least one
of them, and otherwise only outer columns, literals, `$N` parameters and pure operations, under the
§6 constant rules (`d.tags @> ARRAY[p.k]`, `d.tags && p.q || p.r`, `p.k + 1 = ANY(d.tags)`,
`d.doc ? p.key`). It is evaluated once per outer row, before the inner's posting reads, unmetered like
a constant operand's extraction. An expression reading the inner relation's own column, a later
sibling, or a subquery remains a full-scan shape. PK and ordered
B-tree INL have precedence; then GiST precedes GIN, matching SELECT bound precedence. A usable GIN
sibling bound overrides an ordinary once-materialized constant bound because it must be rebuilt for
each outer row. Capability `query.gin_index_nested_loop` and
`suites/joins/gin_index_nested_loop.test` pin rows, cost, rejection gates, precedence, EXPLAIN, and
the join top-N composition.

### Cost (the cross-core contract — [cost.md §3](cost.md))

A GIN-bounded scan accrues, in place of the full-scan block:

- **`page_read` × the entry-tree nodes** each posting read overlaps — the same overlap-node rule
  as the ordered index, applied to every whole-list read (mode ANY, a single-term gather, the
  ALL-mode driver), plus each peek and the nodes each leaf group of the ALL-mode skip-scan overlaps
  (§6.2) (a logical count, never faulted).
- **`gin_entry` × the postings decoded** across those reads, plus one per candidate the
  skip-scan probes — the per-posting gather/combine work (intersection/union), which `page_read`
  alone (a per-*node* count)
  under-bounds when a term's posting list is long. This is the unit that makes a
  many-term or high-posting `@>`/`&&` cost proportional to its real work, so a `max_cost`
  ceiling bounds it (§13). The skip-scan's ordering spans and leaf grouping are skeleton-only and
  unmetered.
- **Per candidate row** (post-combine): `page_read` × the table-tree nodes on its point
  lookup + that row's touched-column `value_decompress` slabs + one **`index_fetch`** +
  **`storage_row_read`** — i.e. each candidate fetch costs a PK point lookup of that row plus
  `index_fetch` ([cost.md §3](cost.md) "`index_fetch`").
- **The residual filter** (`operator_eval` for the `@>`/`&&` recheck per candidate) and
  **`row_produced`**, unchanged.

Check pending `gin_entry` work after decoding each posting run and
before probing each leaf group. If the new total would exhaust a
ceiling, debit that total and stop without constructing the rest of
the candidate set. Otherwise settle once at the end of the gather.
This bounds additional decoding even when there are no survivors.

The exact covering read in §6 instead pays the posting gather, one
`storage_row_read` per candidate pulled and output work. No table fetch
or residual evaluation occurs ([cost.md §3](cost.md)).

A provably-empty bound charges nothing; the `@> '{}'` fallback charges the full scan it
falls back to. A **GIN-bounded `UPDATE`/`DELETE`** accrues this **same scan block** (the gather
+ per-candidate point lookup + residual `operator_eval`), in place of its full-scan block — so
a `DELETE … WHERE col @> Q` costs the same scan as a matching non-covering `SELECT … WHERE col @> Q`,
minus the `row_produced` a bare mutation does not emit (a `RETURNING` clause restores it, plus
its projection's units); phase two charges row_write per affected row including ordinary index maintenance ([cost.md §3](cost.md)). `CREATE INDEX … USING gin` charges its
build scan — `page_read` × the
table's full node count + `storage_row_read` per row (the build's touched set is the array
column, which **can** be large, so its overflow-chain `page_read` and `value_decompress`
terms are *not* structurally zero, unlike the fixed-width ordered build); an empty table
charges 0. `DROP INDEX` charges 0.

## 7. Persistence (`format_version` 13)

The catalog index entry ([../fileformat/format.md](../fileformat/format.md)) gains a one-byte
**`index_kind`** discriminator between the `index_flags` byte and the `index_root_page`:

```
… key_ordinal × key_col_count ‖ index_flags (u8) ‖ index_kind (u8) ‖ index_root_page (u32)
```

`index_kind`: `0` = ordered B-tree (the v6 behavior), `1` = GIN; `2…` reserved (a set value
> 1 is `XX001`). An ordered index writes `index_kind = 0`, so every table entry grows by one
byte. A GIN index's `index_flags` always has bit0 (`unique`) clear (§1). Everything else —
the index is an on-disk B-tree of empty-payload records, allocated/split/committed/reclaimed
exactly as a table tree — is unchanged ([indexes.md §6](indexes.md)); a GIN entry's *key
bytes* differ (term ‖ storage-key, §4), but the page/record framing does not. Each version
is a clean break (CLAUDE.md §1); a reader accepts only version 13.

**Multi-column GIN (`format_version` 47).** The catalog entry is unchanged — its key ordinal list
already holds several columns — but a reader now admits a GIN index with 1–32 key columns (each with
a GIN operator class; anything else is `XX001`), and a multi-column index's entries carry the column
tag of §4.4. Older readers would misread such an index, hence the version bump; every single-column
GIN is byte-identical to v46 in its terms. The same version stores every GIN tree's records as the
posting runs of §4.5, so every GIN golden's tree changed; `fixtures/gin_multi_table.jed` pins the
tagged runs of a GIN over an `i32[]` and a `jsonb` column.

**The `array_ops` category byte (`format_version` 64).** Every `array_ops` posting prefix gains the
leading category byte of §4 — `0x00` before an element key, and `0x02` alone for the empty item
that an element-less array now carries — so `<@` and `= '{}'` can gather the empty-array rows
(§2). The catalog bytes are unchanged; every array GIN golden's tree changes (each run record grows
by one byte, and `gin_array_table.jed`'s empty-array row gains its posting), while a `jsonb_ops`
index is byte-identical to v63. Older readers would answer `<@` from a tree with no empty item,
hence the bump. The integrity check derives the empty item like any entry, so a missing or extra one
is a dropped or extra posting (`integrity/gin_empty_item_dropped.jed`).

`jsonb_ops` needs no format change: the operator class follows from the indexed column's catalog
type (`jsonb` → `jsonb_ops`, an array → `array_ops`), so a reader recovers it without a new byte.
`fixtures/gin_jsonb_table.jed` pins its entry bytes: a GIN index over a `jsonb` column whose rows
hold nested keys, string array elements (key terms), a boolean, a JSON null, `1.5`/`1.50` (one
number term), a top-level string, a negative number, a term shared by two rows, `{}`, and a SQL NULL.
A cut (over-128-byte) term's entry exceeds the 256-byte fixture page's record limit, so the cut form
is pinned by [../encoding/gin_jsonb_terms.toml](../encoding/gin_jsonb_terms.toml) instead, which every
core checks.

**Golden fixture.** `fixtures/gin_array_table.jed` ([../fileformat/format.md](../fileformat/format.md)
*Fixtures*): a table with an `i32[]` column and a `USING gin` index over it, rows holding
multi-element / duplicate-element / empty / NULL arrays (exercising term dedup and the
zero-entry cases), beside one ordinary ordered index (`index_kind = 0`) in the same catalog
(the per-index kind byte). Byte-identical across Rust, Go, TS, and the Ruby reference (the §8
cross-core round-trip). `fixtures/gin_uuid_table.jed`, `fixtures/gin_float_table.jed`, and
`fixtures/gin_interval_table.jed` (and `fixtures/gin_text_table.jed` — empty, multibyte, duplicate, and NULL elements, §4.2; the cut form cannot fit the 256-byte page's
record limit and is pinned cross-core by the `query/gin_text_elements.test` costs; and
`fixtures/gin_decimal_bytea_table.jed` — `1.5`/`1.50` as one decimal term, a zero at scale 2, an
embedded `0x00`, the empty bytea, and a duplicate, §4.3, whose cut forms are pinned by the
`query/gin_decimal_elements.test` and `query/gin_bytea_elements.test` costs) pin the
non-integer element terms the same way — the float one
the canonicalizing float key (§2 *Float terms*): `{1.5,-0,0}` stores three values but two entries,
`{NaN,Infinity,NaN}` two; the interval one the span key (§2 *Interval terms*): `{1 mon,30
days,720:00:00}` stores three distinct values but ONE entry.

## 8. Determinism (the byte contract)

A GIN index is byte-identical across cores by construction: the **term set** is a pure
deterministic function of the row (the opclass extracts the same distinct elements
everywhere), the **term encoding** is the shared order-preserving element key encoding, and
the **entry B-tree** inherits the ordered index's content-deterministic split contract — so
the same mutation sequence produces the same entries and the same tree. The build's
sort-before-insert (§5) fixes the from-scratch shape. No new determinism-ledger entry is
needed ([determinism.md](determinism.md)): every input to a GIN index (array elements, their
key bytes, storage keys) is already in-contract — including every `jsonb_ops` term, which is a
pure function of the canonical document (exact decimal numbers, canonical key order). That includes a float element: a float **at
rest** — its stored bits, total order, and canonicalizing key bytes — is cross-core byte-identical
([encoding.md §2.8](encoding.md) "Why lifting the narrowing is sound"); only a *tainted* float (a
transcendental result) stored into the column carries the existing `float-transcendental` ledger
entry into the index, exactly as it does into a float `PRIMARY KEY`. The gather's
intersection/union is over storage-key **sets**, so its result is order-insensitive and the
final row order is governed by `ORDER BY` exactly as any scan (CLAUDE.md §8).

**Estimates.** Without statistics a GIN candidate takes the `matching` default selectivity
([estimator.md §7](estimator.md)). `ANALYZE` collects each term-eligible column's most common GIN
terms ([statistics.md §4.5](statistics.md)), after which a literal query's terms give the candidate's
rows, `gin_entry` reads, and index pages, and the predicate's logical selectivity
([statistics.md §6.1](statistics.md)).

## 9. Divergences from PostgreSQL (documented per CLAUDE.md §1)

- **No system-catalog surface** — PG exposes GIN indexes via `pg_indexes` / `pg_am`; jed has
  none (auto-names are observable via `DROP INDEX`/collisions and the host catalog in
  per-core tests), as for the ordered index ([indexes.md §7](indexes.md)).
- **Element-type subset** — PG's `array_ops` GIN indexes an array of any element type with a
  btree operator class; jed covers every scalar key type: the integers, `boolean`, `uuid`, `date`,
  `timestamp`, `timestamptz`, `f32`, `f64`, `interval`, `text`, `bpchar`, `bytea`, and `decimal`
  (§3), plus enum, keyable-composite, and `jsonb` elements (§4.6). An array of a composite with a
  `jsonb` or array-of-composite field is `0A000` (PG builds), and one with a `json` field is `0A000`
  where PG raises `42883`; both oracle-override-ledgered.
- **`text[]`, `bpchar[]`, `bytea[]`, `decimal[]`, enum, composite, and `jsonb` element terms are cut at 128
  bytes** (§4.2, §4.3, §4.6) — PG keeps the whole element. Lossy and rechecked; unobservable in
  results.
- **Multi-column GIN** matches PostgreSQL's surface (§4.4): conjuncts on several columns of one index
  are one combined gather, and an `OR` across its columns is a bound (§6.3), as PG's one index scan
  and `BitmapOr` are. A combined bound takes one conjunct per column. Same rows either way.
- **Posting storage** — PostgreSQL keeps a short posting list inline in its entry tuple and a long
  one in a separate posting tree, varbyte-coding item pointers; jed keeps every posting list as 64-byte
  gap- or front-coded runs in the one entry tree (§4.5). Storage only; unobservable in results.
- **`<@` IS accelerated as PostgreSQL does** — the union of `Q`'s element postings and the empty
  item, rechecked (§2), PostgreSQL's `GIN_SEARCH_MODE_INCLUDE_EMPTY`. PostgreSQL also records a
  NULL element (`GIN_CAT_NULL_KEY`) and a NULL array (`GIN_CAT_NULL_ITEM`) so a full-index scan can
  enumerate every row; jed records neither, and keeps its full-table-scan fallback for the shapes
  that need them (`@> '{}'`, `= '{NULL}'`, §6). Storage only; same rows. `IN` lists and `OR`s of GIN arms on one index are accelerated as PG's
  `BitmapOr` does (§6.3); a `BitmapOr` across different indexes is not. **Array `=` IS accelerated** (§1/§6) — a
  `col @> distinct(Q)` bound + the residual `=` filter; PG's `array_ops` GIN opclass includes
  the `=` strategy (`GinEqualStrategy`, strategy 4), so this **matches** PG (both can use the
  index; same rows either way). PG's `ginarrayconsistent` *also* marks the `=` strategy
  **lossy → recheck** (its comment: `array_eq` and `array_contain_compare` handle NULLs
  differently), so jed's recheck for this strategy (§2) aligns with PG here exactly — unlike
  `@>`/`&&`, which PG marks non-lossy.
- **`const = ANY(col)` membership IS accelerated** (§1/§6) — a single-term `@>` gather; PostgreSQL
  full-scans it (oracle-verified: a sequential scan even with `enable_seqscan = off`). A jed
  *acceleration* divergence — same rows, lower cost — not a result difference. **Why PG cannot:** its
  planner matches a clause to an index only as `indexed_column OP value` with `OP` in the index's
  operator class. `c = ANY(col)` is a scalar `=` with the indexed column as `ANY`'s array argument,
  and `array_ops` holds only the whole-array `@>`/`<@`/`&&`/`=`. Nothing rewrites it to
  `col @> ARRAY[c]`, the spelling PostgreSQL users are told to write. **Why a rewrite would be
  wrong, and jed's bound is not:** the two differ under NULL (`42 = ANY('{1,NULL}')` is NULL,
  `'{1,NULL}' @> '{42}'` is false), so swapping one for the other changes `NOT (…)` or a
  select-list value. jed rewrites nothing. It applies the bound only to a `WHERE` conjunct, where
  NULL and FALSE both drop the row, and keeps `c = ANY(col)` as the residual recheck unless the exact
  covering proof in §6 applies. The gather
  is a superset because a TRUE row has an element equal to `c` and so is in `c`'s posting list.
  Exactness rests on two jed facts: `c` is converted to the element type before its term is taken
  (§2 *Float terms*), and every collation is deterministic, so text `=` is byte identity (§4.2).
  PostgreSQL's non-deterministic ICU collations would break a byte-term gather, and jed would have
  to revisit this when it adds one.
- **Rechecks.** Even for non-lossy terms, keep a uniform residual
  evaluation outside the covering shape in §6. This keeps expression
  evaluation and error handling shared with lossy strategies.
- **Error code on a non-indexable column** matches PG's code (42704 for a type with no GIN
  operator class, 0A000 for the deferred element types), house-style messages.
- **`jsonb_ops` over-long terms** — PostgreSQL hashes a key/string longer than 125 bytes into its
  term; jed keeps the first 128 bytes (§4.1). Both are lossy and rechecked; unobservable in results.
- **`jsonb_ops` jsonpath extraction** follows PostgreSQL's (§2.2) with three deliberate soundness
  corrections: (a) under `!`, an `&&` whose one side is unextractable is unextractable when De
  Morgan makes it an OR — PostgreSQL keeps the other side whenever the operator is written `&&`, so
  its index scan of `doc @@ '!(!($.a == 1) && $.b == 2)'` drops rows its sequential scan returns
  (oracle-verified); jed returns the sequential-scan rows; (b) a scalar side must be a step-less
  literal — PostgreSQL's `jspIsScalar` ignores accessors after a literal (`"x".type()`), extracting a
  term the comparison does not need; jed extracts nothing there; (c) a strict root string equality
  extracts the OR of key and string-value terms. PostgreSQL 18 extracts only a string-value term,
  although a top-level string is indexed as a key. With a row `doc = '"x"'::jsonb`, the predicate
  `doc @@ 'strict $ == "x"'` is true and a sequential scan returns the row, but a forced GIN bitmap
  scan drops it (verified against the pinned PG18 oracle on 2026-11-05). The same issue applies to
  `doc @? 'strict $ ? (@ == "x")'`. Jed preserves the direct predicate/sequential-scan answer:
  using an index must not remove a matching row. `query/gin_jsonb_root_string.test` checks both
  operators before and after creating an index. This corrects the original §2.2 rule; existing
  on-disk terms and pages require no migration.

## 10. Narrowings this slice (deferred follow-ons)

Each is `0A000`-free (simply not built) or `0A000` (rejected at DDL), relaxable as its own
vertical slice with a NoREC obligation ([conformance.md §8](conformance.md)):

- **More opclasses** — `jsonb_ops` has **landed** (§2.1); a future object/document type would be a
  new opclass behind the §2 seam. `jsonb_path_ops` (path hashes; `@>`, `@?`, `@@` only) is
  well-defined by PostgreSQL but waits on SQL to choose a **non-default** opclass: today the opclass
  follows from the column type and is not persisted (§1), so it needs opclass names in index key
  elements, a persisted per-column opclass (a format bump), and a decision on the syntax and catalog
  shape that belongs with the opclass registry ([extensibility.md §8.2](extensibility.md), §14
  steps 7–8).
- **More array element types** — the **fixed-width key-encodable** elements (`uuid`, `date`,
  `timestamp`, `timestamptz`, `boolean`, alongside the integers) have **landed** (§3): the GIN
  term is their existing key encoding, so the inverted core was unchanged — only the DDL gate
  and the per-element encoder generalized. The binary floats `f32[]`/`f64[]` have landed the same
  way, plus the cross-width query-value conversion (§2 *Float terms*), and `interval[]` over its
  span key (§2 *Interval terms*), `text[]` over its cut `C` key and `bpchar[]` over its stripped
  one (§4.2), and `bytea[]` and
  `decimal[]` over their cut keys (§4.3), with integer↔decimal query-value conversion (§2 *Numeric
  terms*). Every scalar key type is now admitted, and enum, keyable-composite, and `jsonb` elements
  over their cut keys (§4.6). A composite with a `jsonb`, `json`, or array-of-composite field remains
  `0A000`: its key would need a `jsonb` field key and an array-of-composite key, neither of which an
  ordered key has yet ([encoding.md §2.13–§2.15](encoding.md)).
- **More operators** — (`<@`, `const = ANY(col)` membership, array `=`, and `IN` lists / `OR`s of
  GIN arms have landed — §1/§2/§6/§6.3, including an `OR` whose arms use different GIN indexes or
  columns.) An `OR` mixing GIN arms with ordered-index or GiST arms is not combined.
- **Multi-column combined scans** — one gather over conjuncts on several key columns of one
  multi-column index, and an `OR` across its columns, have landed (§4.4, §6.3); a combined bound does
  not also take a second conjunct on the same column, and the sibling index-nested-loop bound uses one
  column.
- Same-relation and later-sibling query operands (a per-row operand no gather can serve), and a
  correlated operand feeding a sibling index-nested-loop's statistics (it keeps the structural
  default). (Correlated outer-column operands, earlier-sibling expressions, GIN and ordered-index
  bounds for `UPDATE`/`DELETE` scans, and bounded LIMIT streaming have landed — §6/§6.1 and
  [indexes.md §5.1](indexes.md).)
- **Posting runs** have landed (§4.5). Runs are never merged after deletes, and a posting list
  stays inside the one entry tree (no separate posting tree, PostgreSQL's layout for a very long list).
- **Further covering reads** — extend the proof in §6 to additional
  lossless element types and primary-key layouts.
