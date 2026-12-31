# Layout classes — one scalar type model for built-in and host types

> **Status: approved by the maintainer 2026-12-06; §13 steps 0–2 built.** This is the decided
> direction.
> The contract docs (the format, cost, memory, the type data) still describe what the cores do
> today; each step of §13 changes them in the same change as its code, as §15 lists. §14 records
> the decisions taken with the approval and the two questions still open.
>
> The goal, set by the maintainer: a built-in scalar type should be no different from a
> host-provided one except that it is preloaded. That covers behavior and every performance
> optimization. Symmetry is reached by host types gaining what built-ins have, never by built-ins
> losing speed or function. Arrays, ranges and composites are out of scope, except where they
> consume a capability of their element type.
>
> This doc is the design. It supersedes [extensibility.md](extensibility.md) §5's verdict on
> built-in type methods and its §13 Fork A, and generalizes [host-types.md](host-types.md) §1. It
> is written so that a core may later evaluate
> columns with SIMD instructions without a format change or a contract change (§7).

## 1. What the audit found

A code audit of the three cores (2026-12-06, against master `fe14f9de5`) compared what a built-in
scalar type gets with what a host type gets. Four findings shape the design.

**1. A host type today is a named `bytea`.** Its registration is a name, an identity, a text input
and a text output ([host-types.md §2](host-types.md)). Every byte rule, and every execution path,
treats its value as a `bytea`. So it has `bytea`'s speed and none of what a fixed-width or integer
type has. The appendix lists every gap.

**2. The fast paths test type names but ask layout questions.** No core has a per-type expression
specialization in production; the integer-kernel and expression-program experiments were measured
and not adopted ([query-compilation-investigation.md](query-compilation-investigation.md)). What
exists is a short list of storage and scan paths, each guarded by a hard-coded list of types:

| Path | Types listed today | What the path needs |
|---|---|---|
| Fixed leaf slot, eager decode, flat memory size | the fixed-width scalars | a constant body width |
| `fixed_key` trees, unframed index keys, index-order walk over the table key, top-k heap | scalars with a fixed-width key | a constant key width |
| Elided primary-key column | `i16` `i32` `i64` `date` `time` `timestamp` `timestamptz` `boolean` `uuid` | key bytes equal body bytes |
| Base-plus-offset regions (kinds 1 and 6) | the integer-bodied types, small `numeric(p,s)` | a body that is an integer of at most 8 bytes |
| Integer `GROUP BY` lane | the integer types | a value that maps one-to-one to an integer |
| Histogram interpolation | the integer-bodied types, `decimal` | the same, or a numeric distance |
| Predicate on stored bytes (`=`, `<>`) | `text`, `bytea` | equality that is byte identity of the body |

A type's name answers none of these. Its layout answers all of them.

**3. The cores already separate layout from type, informally.** Rust's `Value::Int(i64)` carries
`i16`, `i32` and `i64`. Go's inline word holds every integer, boolean, timestamp, date, time and
float. `timestamp`, `timestamptz` and `time` differ from `i64` only in text form and in which
operators exist.

**4. The comparison-dispatch cost that extensibility.md §5 feared is not on this path.** That
section kept built-in type methods inlined because routing a fixed-width comparison through a
registry call was estimated at 3–10× on that operation (an estimate, never measured). This design
never makes that call: the engine keeps its inlined arms, and they branch on a small closed set of
layouts instead of on type names.

## 2. The model

A **scalar type** is a registry entry:

```
type {
  name, component_id, version        -- identity (host-types.md §2)
  class                              -- a layout class (§3), with its parameter if any
  input, output                      -- text ↔ value
  properties                         -- declared data (§4)
  methods                            -- optional code hooks (§5)
}
```

A **layout class** is one of a closed set the engine owns. It fixes how a value of the type is
stored, what a column of such values looks like in memory, and how values of the class compare
when the type does not say otherwise.

**The rule:**

> No engine code branches on which scalar type a value has. It branches on the type's layout class
> and on its declared properties. A built-in type is a registry entry that ships with the engine.

The set of types is open. The set of layout classes is closed, as PostgreSQL's
`typlen`/`typbyval`/`typstorage` are and as DuckDB's physical types are. A host picks a class for
its type; it cannot add a class (§12).

Built-in types are described by rows of [../types/scalars.toml](../types/scalars.toml), which gain
a `class` field and the properties of §4. That file is already a type catalog
([extensibility.md §1](extensibility.md)); this makes it the same catalog a host registers into,
as shared data (CLAUDE.md §5).

### 2.1 Two levels, and which one this doc commits to

- **Capability parity.** Everything a built-in type can do or get, a host type can do or get
  through registration. Built-in code paths are unchanged, so built-in speed cannot regress. This
  is the target of §3–§10.
- **One mechanism.** A built-in type is implemented only through its registry entry, and the
  engine's per-type arms are gone. This is reached type by type and is gated on benchmarks (§13,
  §14 item 1). It needs capability parity first.

## 3. Layout classes

| Class | Body width | Stored body | Class order | Key image | Built-in types |
|---|---|---|---|---|---|
| `bool` | 1 | `0x00` / `0x01` | false < true | the body | `boolean` |
| `int16` `int32` `int64` | 2 / 4 / 8 | big-endian, sign bit flipped | numeric | the body | `i16`; `i32`, `date`; `i64`, `timestamp`, `timestamptz`, `time` |
| `float32` `float64` | 4 / 8 | IEEE bits, big-endian | PostgreSQL's total order ([float.md §3](float.md)) | canonicalized, not the body ([encoding.md §2.8](encoding.md)) | `f32`; `f64` |
| `bytes(n)` | `n` | `n` raw bytes | bytewise | the body | `uuid` = `bytes(16)` |
| `interval` | 16 | months, days, microseconds | span | 128-bit span, not the body | `interval` |
| `decimal` | 2 / 4 / 8 / 16 by typmod, else variable | [decimal.md](decimal.md) | by value | [encoding.md §2.5](encoding.md) | `decimal` |
| `varbytes` | variable | tag and content | bytewise | terminated-escape | `text`, `varchar`, `bpchar`, `bytea`, `json`; every host type today |
| `jsonb` | variable | node tree | [json.md §5](json.md) | jsonb key | `jsonb` |

Every row restates bytes that [../fileformat/format.md](../fileformat/format.md) and
[encoding.md](encoding.md) already fix. The table names them; it changes none.

A class fixes, for every type that claims it:

- **the stored body** — the value codec body and the leaf column region shape;
- **the lane** — the form a run of values takes when a core evaluates them as a column (§7);
- **class equality, order and hash** — used unless the type supplies its own (§5);
- **the key image** — the order-preserving key bytes;
- **the logical size** the memory accounts charge ([memory.md §3](memory.md)).

`varbytes` is the default class, and it is exactly what a host type has today: a host type that
declares nothing keeps its current bytes and behavior.

**What a class gives, derived, not listed per type.** Each row below replaces one hard-coded type
list in each core with a test on the class. The last column says whether the class rule gives a
built-in type anything it does not get today.

| Capability | Classes | Change for built-in types |
|---|---|---|
| Fixed leaf slot (kind 0 fixed), eager decode, flat logical size | every class with a constant body width | none |
| `fixed_key`, unframed index key slot | every class with a constant key width | none |
| Fixed-width table-key peel (index-order walk, foreign-key reverse tail), adjacency merge of key intervals, the estimator's key width | every class with a constant key width | adds `interval` (landed) |
| The scalar `=` GiST opclass | every class with a constant key width | adds `float32` and `float64` (were `42704`) and `interval` (was `0A000`) (landed) — [gist.md §6](gist.md) |
| Elided primary-key column | `bool`, `int*`, `bytes(n)` | none |
| Base-plus-offset regions (kinds 1, 6) | `int*`, `decimal` slots of 2/4/8; `bytes(n)` for `n` ∈ {2, 4, 8} (§14 item 6) | none (no built-in is `bytes(2\|4\|8)`) |
| Dictionary region (kind 2), large-value compression and overflow | `varbytes` (and the other variable classes for large values) | none |
| Top-k heap admission | every class with a constant body width | adds `interval` (landed) |
| Integer `GROUP BY` lane | `int*` | adds `date`, `time`, `timestamp`, `timestamptz` (landed) |
| Histogram interpolation | `int*`, `decimal` | none |
| Equality predicate on stored bytes | `bool`, `int*`, `bytes(n)`, `varbytes`, when the type uses class equality | adds the fixed-width classes; today only `text` and `bytea` |
| Order predicate on stored bytes | the same classes, when the type uses class order | new for every type |
| Packed element region of an array (kind 4) | arrays of `int*` | adds `date[]`, `time[]`, `timestamp[]`, `timestamptz[]` (landed, in format v68) |
| Array containment on stored bytes (span atom over an array) | elements of `int*`, `varbytes` with class equality | adds the temporal element types (landed) |

Where a row changes nothing for built-in types, replacing the list is behavior-preserving and the
corpus does not move. Where it adds something, the lane a statement takes can change, and with it
the statement's query-memory thresholds ([memory.md §5.4](memory.md)), which are pinned. Those
rows are pin changes: they land in all three cores at once with the corpus values they move, or
the class test keeps today's exception explicitly. Step 1 of §13 takes only the rows marked
"none"; every other row is a class test with its exception named by class (`interval` excluded
from the table-key peel, the integer lane taking the integer types only), each a separate pin
change. Those rows — the key peel, merge and estimator width, the GiST `=` opclass, top-k, the
integer lane, the packed element region and array containment — landed together after step 2
(2026-12-06). No existing corpus value moved, which is what the rows anticipated: the widened paths
were not exercised for the newly admitted types before. The `array_typmod_table` golden moved (its
`timestamp[]` and `timestamptz[]` columns now pack), folded into the unreleased v68. New coverage
pins each widened path against the old one (`query/layout_class_widening.test`,
`query/gist_scalar_float_interval.test`, `resource/query_memory_lane_temporal.test`, the
`gist_scalar_wide` NoREC relation). The two stored-bytes predicate rows (equality beyond `text` and
`bytea`, and order) are not yet built. The table is the result of step 1's line-by-line check of every list (2026-12-06): the
key-width row, the GiST row and the two array rows were found then, as were two lists that
duplicate another (a second key-width list in Rust, the string-payload list in Rust and
TypeScript), which step 1 folds into the class test. Two type lists stay by name after step 1:
the keyable-scalar list that admits an array's element as a key (it follows a type's key and
equality rules, so it becomes a rule test in step 4, where a missing key rule is decided — today it
refuses `json[]`, `jsonpath[]` and `jsonb[]` keys), and the list of types a string literal adapts
to (a property of input parsing, not of layout; it becomes the category rule of step 5). The
hash-join key and statistics-distribution gates exclude the json types by name (`json`, `jsonpath`
have no equality; `jsonb` has one but no hash or distribution form yet); they become rule tests
with step 4. (7j item 3 converts `json`'s and `jsonpath`'s arms of these three lists; `jsonb`'s
stay by name — of its class, `jsonb`, once its scalar member retires, builtin-registration.md §7
step 6c item 5; from builtin-registration.md §7 step 6c item 6d a host type of class `jsonb`
takes the same tests by its class.)

The class set and each class's properties are shared data,
[../types/layout_classes.toml](../types/layout_classes.toml), and each built-in type's class is a
field of [../types/scalars.toml](../types/scalars.toml), generated per core by
`scripts/gen_layout.rb` ([codegen.md](codegen.md)).

A type that supplies its own equality or order (§5) keeps the storage rows above and loses the
rows that depend on byte identity or byte order.

## 4. Declared properties

Data on the registry entry. None is code.

| Property | Values | Effect |
|---|---|---|
| `equality` | `class` (default) · `custom` · `none` | `none`: `=`, `DISTINCT`, `GROUP BY` and keys are `42883`, as for `json` |
| `order` | `class` (default) · `custom` · `none` | `none`: `<`, `ORDER BY`, `MIN`/`MAX` and ordered keys are `42883` |
| `key` | `class` (default) · `custom` | `custom`: the type supplies a key encoder (§5) |
| `typmod` | absent (default) · present | the type accepts `name(a, b, …)` (§5) |
| `category`, `preferred` | PostgreSQL's `typcategory` / `typispreferred` | unknown-literal resolution and overload tie-breaks ([arg-coercion.md](arg-coercion.md)); removes the `42725` divergence of [host-types.md §6.2](host-types.md) |
| `collatable` | false (default) · true | `COLLATE` applies; `varbytes` only |
| `cost` | a per-method cost rule (§10) | metering of the type's methods |

Three further declarations belong to functions, operators and casts rather than to the type, and
are part of parity:

- **Volatility is enforced.** An `immutable` host function, cast or operator with constant
  arguments is folded, and host values join the fold domain
  ([planner.md §3.7](planner.md)).
- **Trap class.** A host function or cast may declare that it cannot raise and preserves equality,
  as catalog rows do (`traps`, `preserves_equality`, [functions.md §15](functions.md)), so the
  planner may move it.
- **Safe to discard.** A host function that is not `volatile` joins the lane allowlist of
  [cost.md §6.1](cost.md). [extensibility.md §4.2.1](extensibility.md) already runs such kernels
  speculatively. Built ([builtin-registration.md §3.3 item 4](builtin-registration.md)); an
  aggregate operand that calls host code may use bounded prefetch in the
  [common aggregate consumer](#common-aggregate-consumer) ([memory.md §5.4](memory.md)).

## 5. Methods

Code the type may supply. Only `input` and `output` are required, as today.

| Method | Signature (informally) | Needed when | Built-in types that need it |
|---|---|---|---|
| `input` / `output` | text ↔ value | always | all |
| `equal`, `hash` | value, value → bool; value → hash | `equality = custom` | `decimal`, `interval`, floats, `bpchar` |
| `compare` | value, value → ordering | `order = custom` | `decimal`, `interval`, floats, `bpchar`, collated text, `jsonb` |
| `key_encode` | value → order-preserving bytes | `key = custom` | `decimal`, `interval`, floats, `bpchar`, `jsonb` |
| `typmod_in` / `typmod_out` / `typmod_apply` | parse, render, coerce a value to a typmod | `typmod` present | `decimal`, `varchar`, `bpchar`, the temporal types |
| `validate` | stored body → ok or `XX001` | optional | `boolean`, `time`, `text`, `json` |
| `to_json` | value → JSON | optional; default is a JSON string of `output` | integers, floats, `boolean`, `json`, `jsonb` |
| `in_range` | value, offset → value | `RANGE` frames with an offset | integers, `decimal`, floats |

**This reverses one decision of host-types.md §1.** That section defines a host value as its
canonical body, equal iff the bytes are equal. Under that rule `decimal`, `interval`, the floats
and `bpchar` cannot be host types at all, because each has values that are equal and render
differently (`1.5` and `1.50`; `'1 mon'` and `'30 days'`; `-0` and `+0`; padded and unpadded).
This design keeps byte equality and byte order as the default and adds the hooks for types that
need more. The joint invariant of [extensibility.md §3.2](extensibility.md) then applies to a
type with `custom` order and key:

```
sign(compare(a, b)) == sign(memcmp(key(a), key(b)))
equal(a, b)  iff  key(a) == key(b)  iff  hash agrees
```

jed frames a custom key so it stays self-delimiting; the host writes no key decoder.

A method on a built-in type is engine code compiled into the core, reached by the class arm that
already reaches it (`decimal` comparison is the `decimal` class arm). A method on a host type is
an indirect call. That difference is real only for classes whose hooks do no work to speak of,
and those classes need no hook: `int*`, `bool` and `bytes(n)` compare by class.

## 6. Values and the host API

A value of a type is the **lane value** of its class, not the encoded body:

| Class | Rust | Go | TypeScript |
|---|---|---|---|
| `int16` `int32` `int64` | `i64` | `int64` | `bigint` |
| `bool` | `bool` | `bool` | `boolean` |
| `float32` `float64` | `f32` / `f64` | `float32` / `float64` | `number` |
| `bytes(n)` | `[u8; n]` or `&[u8]` | `[]byte` | `Uint8Array` |
| `varbytes` | `Vec<u8>` | `[]byte` | `Uint8Array` |

The engine owns the encoding between a lane value and the stored body (the sign flip, the byte
order). A host's `input`, `output`, functions and operators see lane values, so host code never
handles byte order, and the same code works whether it is called on one value or on a column.

How a core holds a value in memory stays unspecified ([spec-tiers.md §1](spec-tiers.md)). The
requirement is on capability: a host type of a fixed-width class must be held without a heap
allocation per value wherever a built-in type of that class is. In Go the inline word and the
kind word already have room for the lane value and a type reference. Rust needs a variant that
carries both. In TypeScript every value is a heap object today, built-in or host, so there is
nothing to match.

A host type may also name a **native binding type** for the language's ergonomic API
([api.md](api.md)), as `uuid` binds Go's `uuid.UUID`, so that scanning into and binding from that
type works without the caller writing a conversion.

## 7. Column kernels and SIMD

Leaf pages are column-major ([../fileformat/format.md](../fileformat/format.md) *Leaf node*), and
the columnar lanes of [packed-leaf.md §11](packed-leaf.md) already gather touched columns from
them. This section sets down what must hold so that a core can evaluate those columns with SIMD
instructions later. **No core is asked to use SIMD, and using it must change nothing a statement
can observe.** The section is a set of constraints on the rest of the design, plus the one API
addition (§7.4) that lets a host type benefit.

### 7.1 Lanes

A **lane** is a run of values of one layout class with a constant stride and no per-value
framing, together with a validity bitmap (which positions are NULL) and optionally a selection
(which positions a filter kept). A lane is at most one leaf's records or one batch; nothing here
needs a whole column in memory (CLAUDE.md §9).

Classes with a constant body width are **lane classes**. Variable classes have no lane; their
columns are a directory of end offsets over a blob, and kernels over them work on spans
(packed-leaf.md §11, Track A4).

How a core holds a lane is unspecified: a slice of the page, a decoded typed array, or individual
values are all conforming.

### 7.2 What the page format already gives

No format change is needed for SIMD over lane classes. The current bytes are already suitable:

| Stored form | Why it suits a vector kernel |
|---|---|
| Kind 0 fixed-width region | a dense slot array, stride = width, NULLs in a separate bitmap, a NULL's slot zero-filled, so every slot is safe to load |
| Big-endian sign-flipped bodies | unsigned byte order is value order, so a comparison against a constant can run on the stored bytes after a byte swap, without decoding to integers |
| Kinds 1 and 6 (base plus offsets) | offsets are 0, 1, 2 or 4 whole bytes at a constant stride; `col < k` can be evaluated on the offsets against `k − base`, at up to eight times as many values per vector; kind 6's at most 16 exceptions are patched afterwards |
| Kind 2 (dictionary) | one code byte per record; a predicate is evaluated once per entry (at most 256) and the codes are then mapped |
| Variable-width directory | `u16` end offsets at a constant stride; lengths and NULLs (empty spans) come from the directory alone |
| Elided key column | with `fixed_key`, the column is a constant-stride run inside the key blob |

Three properties are worth knowing and are not blockers:

- **The null bitmap is MSB-first.** Vector mask instructions produce LSB-first masks; the
  conversion is a per-byte bit reversal.
- **Regions are not aligned.** They start at arbitrary payload offsets. Unaligned vector loads are
  the norm on current hardware. A TypeScript typed-array view needs alignment and native byte
  order, so that core reads through a `DataView` or copies.
- **A vector load may run past a region's end.** A core that vectorizes handles the tail itself
  (a scalar tail, a masked load, or slack after the page buffer). This is per-core and
  unobservable.

**Rule for new formats:** a new leaf region kind for a lane class keeps a constant stride and
whole-byte offsets, or states why it gives that up. Bit-packed forms (kind 4, for arrays) are the
example of giving it up for size.

### 7.3 The kernel contract

A **column kernel** is the engine's or a host's implementation of an operation over lanes: a
comparison against a constant, arithmetic, a fold for an aggregate, a hash. Its meaning is fixed
by the row-at-a-time definition:

> A column kernel's result for row `i` is the scalar operation's result for row `i`. If the scalar
> evaluation of the rows in order would raise, the kernel reports an error and the engine obtains
> the outcome the row-at-a-time evaluation defines. How many values the kernel processes per
> instruction is unspecified.

Five consequences keep SIMD unobservable.

1. **Errors.** A vector kernel cannot cheaply say which row failed first. It does not need to.
   The columnar lanes run as an attempt that is discarded on any error and replaced by the row
   path ([cost.md §6.1](cost.md)), so a kernel there needs only a per-batch "something trapped"
   flag. At the batched host-call sites the kernel reports the failing row's index
   ([extensibility.md §4.2.1](extensibility.md), the prefix rule); a vector kernel that sees a
   trap rescans that batch one row at a time to find it.
2. **Integer overflow traps, never wraps** ([types.md §3](types.md)). A vector kernel detects
   overflow (a wider accumulator, or an overflow test per vector) and takes the path of point 1.
3. **Cost.** A kernel over `n` rows charges exactly `n` times the per-row charge, and size-scaled
   units (`varlen_compare`, `decimal_work`) are summed over the same per-value sizes. Guards stay
   at batch boundaries, where cost.md §6.1 already puts them.
4. **Reductions.** Integer and decimal `SUM`/`AVG`, `COUNT`, `MIN`/`MAX` and the boolean and bit
   aggregates are order-independent ([float.md §1](float.md),
   [determinism.md §7](determinism.md)), so a kernel may fold in any lane order. **Float
   `SUM`/`AVG` is the exception:** it is a running total in scan order (float.md §7). A kernel
   must reproduce that order (§14 item 3). Float kernels also keep the
   existing discipline of float.md §5: no fused multiply-add, round-to-nearest-even.
5. **NULLs and unselected rows.** A kernel must not raise for, and its result is ignored at, a
   position that is NULL or not selected. A kernel may compute on such positions (their slots are
   zero-filled) as long as nothing escapes.

**Which operations come with a class.** For a type that uses class equality and order, the engine
supplies these kernels over the lane and a host writes nothing: `IS [NOT] NULL`, `=` `<>` `<` `<=`
`>` `>=` against a constant or another lane, `IN` over constants, `MIN`/`MAX`, `COUNT`, hashing
for grouping and joins, and the decode of kinds 1, 2 and 6. A host type over `int64` therefore
gets a vectorized range filter the day a core has one for `i64`, with no host code. This is the
main way a host type gains a fast path under this design.

### 7.4 Host lane kernels

Today's batch kernel receives `args[j][i]` as an array of boxed values
(extensibility.md §4.2.1), which no core can vectorize. A host function may instead register a
**lane kernel**, which receives each argument of a lane class as a contiguous typed column:

| | Argument column of class `int64` | of `float64` | of `bytes(n)` |
|---|---|---|---|
| Rust | `&[i64]` | `&[f64]` | `&[u8]` with stride `n` |
| Go | `[]int64` | `[]float64` | `[]byte` with stride `n` |
| TypeScript | `BigInt64Array` | `Float64Array` | `Uint8Array` with stride `n` |

The kernel writes its results into an output column of the result class and
returns success or the index of the first failing row. The batch contract
applies, including strictness, context use, ordered errors and result checks
([extensibility.md §4.2.1](extensibility.md)). A non-strict argument lane
also carries nullness. A variable-width input uses a blob and end offsets.

**From a packed leaf.** A direct fold can decode the requested columns
into the callback's typed input lanes. Use the bound argument's value
class and the column's actual storage layout. Preserve the whole integer
range, floating-point values, Boolean bits, complete byte bodies and
variable-width boundaries. Compact selected positions in input order
across all arguments together. The row map still locates NULLs, missed
arguments and the first failing row. A constant or parameter may supply
a repeated argument alongside the decoded columns.

Use the fold's existing bounded window, checks and cost limits. Reuse
scratch across windows, keeping writable callback inputs independent
of database storage and other calls. Before invoking host code, fall
back to ordinary argument gathering wherever the decoder cannot prove
the representation or perform required validation. Avoid eager reads of
deferred bodies. Changing the gather method must never invoke a callback
twice or change logical sizes, metering or result types.

**Shared callback inputs.** Within one packed fold window the engine may
gather a compatible set of arguments once for several call sites. Match
the bound sources in argument order, their resolved representations and
the compact positions each call receives. The leaf, row range, selection,
strictness and argument NULLs must agree. Do not infer compatibility from
function identity or layout alone. Keep a separate map from input rows to
answers for each consumer. A different window, an incomplete gather or
an unavailable source cannot supply the next call's arguments.

Share only engine-owned input data. Immutable lanes may be borrowed.
Give every writable argument its own contents before calling the host,
including its NULL mask. Never copy from a buffer after a callback could
have modified it. Except for the successful result reuse below, keep each
call's invocation, result validation, failure prefix and context independent.
A failed call must neither truncate another call's input nor cause an
answered call to run twice.
Bound the scratch by the existing window and its bound arguments.

**Overlapping nullable arguments.** Strict calls can share an input
column even when the other arguments exclude different rows. For each
call, intersect the selected positions with the present positions of
its own arguments. Enumerate the survivors in input order. Reusing a
source's validity bits or decoded values requires the same stored
column, representation and row range in this window. Read shared
values by source position before compacting them for each call.
Equal survivor counts alone prove nothing about positions.

Only inspect packed data whose validity can be determined safely.
Keep deferred reads, coercions and errors at their ordinary evaluation
points. Preserve non-strict inputs and NULL masks, writable isolation,
charges per occurrence, cancellation and the normal spill handoff.
Bound temporary masks and decoded values independently of table size.

**Repeated immutable results.** A packed aggregate window may evaluate
an identical immutable floating-point lane call once for several consumers.
In addition to the input checks above, require the same bound function,
resolved argument and result types, collation and call options. Exclude
site-specific preparation, dynamic charges and abandoned speculation.
Only reuse a complete successful checked lane over the same selected
positions. A partial answer, error, disabled site or mismatched range
keeps ordinary independent execution. Keep any shared output read-only,
out of writable host storage and confined to this window.

The physical saving changes no logical work. Each reached occurrence
pays its own declared cost, including on strict NULLs. Preserve independent
consumption through fallback and spill, error order, cancellation checks,
and the scan's normal budget checkpoints. Never merge accumulator histories
on the strength of one window of equal values.

**Filtering a fold window.** A bounded, side-effect-free predicate over
available inputs can produce a selection before dispatch. Share it with
the scan. Submit only positions where `WHERE` is TRUE to both batch and
lane callbacks, including calls inside larger expressions and in grouping
keys. Intersect that selection with strict argument presence. A non-strict
kernel sees NULL masks in the resulting compact order. Keep the original
positions for size charges, the answered prefix and the failing row.
Rejected rows still count toward scan and predicate work. Preserve the
filter's usual charges and attribution as the scan reaches each row.
Do not speculate through lazy I/O, host calls or possible errors in the
predicate. If selection is unavailable, keep the ordinary filter schedule.

#### Common aggregate consumer

An aggregate's capabilities follow the available columns and the
expressions it consumes. Bind the aggregate list against its immediate
input slots. A direct scan, a derived SELECT, an inline CTE, a chain
of projections and an owned CTE reader supply the same logical inputs
to this consumer. Each supplies a bounded range of positions, the
positions surviving its own predicates and windows, and access to
resolved columns with their types and NULLs. A producer can supply
packed, forwarded, computed or buffered columns. It owns their lifetime.
Do not construct an intermediate relation just to change representations.

Share the implementation of aggregate selection, operand dispatch and
transition work across compatible sources within each core. A source
adapter can map positions or gather a column for a bounded window.
Fused reductions can still specialize cases with stronger guarantees.
Whether the input came from a base table is insufficient reason to
reject an eligible filter or callback. Apply the same rule to whole
and grouped aggregation. The minimum coverage across layouts
is the [combined benchmark matrix](benchmarks.md#aggregate-combinations).

**Column binding.** Resolve each demanded input independently by its
ordinal in the immediate producer, carrying the resolved SQL type,
layout capabilities, validity and mapping back to source positions.
Follow aliases and permutations at each projection boundary. A group
key, predicate, COUNT argument or callback can require different views
of the same slot. A validity-only consumer needs no numeric conversion.
Trace demand backwards through inline projections. Include predicates
and every computed projection, even one with no downstream user. An
unrelated bare slot that can be forwarded without accessing its value
does not require a reader. Keep required storage validation, deferred
reads, error order and logical charges. Stop at a materialization
boundary. The producer still owes the complete owned result, including
payloads a particular reader ignores.

Allow exact integers, floating-point inputs, text, fixed decimals and
host-defined layouts in the same window, including when the source is
an [owned result](go-typed-execution.md#owned-host-columns).
Bind by capability, including for narrow signed
host inputs. Preserve the declared width and semantics at each operation.
Do not pass an exact integer through a floating-point representation
or reassociate floating-point transitions. Bind each component of a
grouping tuple independently and use normal grouping equality, including
NULLs. Keep column views and gather buffers bounded by the window, with
the same ownership and memory handover as a single-layout input.

**Computed columns and gathered positions.** Bind each required
expression over the immediate input's positions. Its result can feed
a function argument, a grouping key, a predicate or a transition just
as a stored column can. A view may borrow immutable values, gather
selected positions, or fill a bounded scratch column. Expose the SQL
type, NULLs and the mapping to the original input positions in every
case. Keep the checked width of each arithmetic operation. Sharing a
buffer never merges logical charges. Share a computed value only when
its evaluation and selection permit reuse. Release scratch when the
last consumer of this window finishes.

Bind keys, conditions and transitions independently. A consumer of a
bare value can still run when a sibling needs a computed value, a
decimal coefficient or a text comparison. An operation requiring
ordered evaluation may fill a bounded column in that order if the
remaining consumers can safely proceed. A stage that cannot preserve
error order, callback effects, spill or resource limits hands off at
the ordinary safe boundary. Never repeat a completed host call to
change representation. Preserve the existing specialized reductions
when their stronger preconditions hold.

A secondary B-tree range supplies positions in index order. Decode
required values from the key if covered, or gather the requested
table slots on a fetch. Keep the original snapshot, index bounds,
page and lookup charges and logical scan and spool admission. Check
residual predicates before making positions available to the fold.
Each source supplies the same column operations to the consumer.
An index adapter must not contain an alternative implementation of
the aggregate list. Keep bounded windows and the existing handover
to spill or ordinary execution. Preserve the dedicated exact index
reduction where applicable.

With path capture, count every visited index hit once, including
residual rejections. Report any reconstruction of complete or masked
rows, even if immediately consumed by a batched operator. Count the
aggregate input separately from visits, filter survivors and output
groups. Keep effective statement and session ceilings, cancellation,
profiling and memory limits on the same execution path.

**Join output.** Treat the positions selected by a join as another
source of the same column views. An ordinary match supplies positions
on both sides. Preserve duplicates and the physical probe and candidate
order. For a left join, evaluate the residual ON condition before
deciding whether a probe matched. Supply one missing right position if
no candidate qualified, including when the left key was NULL. All its
right slots read as NULL. A semi or anti join supplies only the selected
outer positions, once each, with the ordinary first-match behavior.

Bind by logical slot even if the physical sides are reversed. Resolve
aliases in the immediate projection before tracing slots to either
input. The same matches can feed a direct consumer, projected columns,
or the writer for an owned CTE. Use the existing expression, grouping
and transition operations, including checked arithmetic, selection
before strict callbacks and independent aggregate filters. The producer
must not need to know which aggregate list will consume its output.
Joined positions have already passed the producer's predicates. When
an outer WHERE has been pushed through a derived projection into that
producer, apply and charge it there once. Only remaining predicates
belong to the consuming stage.
Decide integer eligibility by layout, equality and key capabilities,
including for registered types.

Keep the selected physical join, candidate checks, logical accounting,
memory reservations and spill handover. Bound temporary columns by
the window. Admit any retained positions or owned columns under the
[join's memory rules](memory.md#resident-hash-aggregation-and-indexed-join-chains).
Decline or hand over before any work that cannot safely be resumed,
including host effects. Preserve existing dedicated reductions and
early exit. Exercise these boundaries in the
[join matrix](benchmarks.md#join-output-and-aggregate-inputs).

**Composing join inputs.** Apply the same binding rules on both sides
of a join. A bounded scan, an indexed lookup and a projected or owned
input supply the selected positions and the slots needed at that step.
Apply a pushed lookup predicate once to the hits before testing ON and
before deciding whether to supply a missing right position. Count all
visits, including rejected hits. Keep a post-join filter after NULL
extension. A computed projection may gather its operands from different
sides of a join. Keep its checked arithmetic, NULLs, charges and place
in expression evaluation. Carrying a slot for a validity test alone
does not require a comparison or arithmetic kernel for its layout.
A retained match vector is subject to the same admission and spill
rules as its join even if no complete rows are reconstructed.

**Multiway join output.** A prefix of the chosen physical join order
is itself an input to the next join. Bind each demanded slot by its
original relation and column, independently of its physical position.
This includes keys or ON operands from any earlier relation, repeated
aliases of one table and values used only by a later consumer. Keep a
missing position through subsequent steps. Its columns read as NULL
for later probes, predicates and projection. Another edge can still
match a different, preserved relation. Retain multiplicity and the
planner's ON ownership and candidate order at every step.

For eligible resident integer layouts use positions or typed columns
through every prefix, including mixed join strategies and registered
keys. An accepted match can feed the next step immediately or enter a
charged column buffer. Preserve the depth-first order and live probe
lifetimes of indexed chains. Gather the final bindings through the
same projection, CTE and aggregate interfaces as binary matches.
Account separately for probes, prefix outputs and final aggregate
inputs. An intermediate row reconstructed to evaluate an ON condition
or a bound still counts as reconstruction.

**Last use of a join column.** Separate the slots a scan must provide
from the slots that survive a physical join step. Start with the
post-join filter, grouping, reduction inputs (including filters and
distinct arguments), projection and any later ordering or window work.
Walk the physical steps backwards. Include every later ON operand,
hash component and sibling source of a lookup, including additional
equalities and range terms. Respect logical offsets through reordering,
aliases and NULL extension. Keep a conservative superset when a reader
or spill handover needs the original values.

Carry positions or gather just the surviving slots. A step can preserve
multiplicity with no value columns. A subsequent key, filter or callback
must still see every input it reads. A borrowed position lasts only as
long as its source. Before reusing a dynamic probe, transfer surviving
values to an owner with the required lifetime. Keep the [logical size
of each position](memory.md#resident-hash-aggregation-and-indexed-join-chains)
independent of the chosen representation. Apply the same rule with
both cost ceilings, cancellation and operator profiling enabled.

**Repeated indexed probes.** A bound join edge can reuse encoding
scratch and a bounded hint into the same immutable tree for the
duration of that execution. Verify a point against its complete
encoded key. Reuse a range only when the tree's separators or the
leaf's own keys prove containment of the entire interval, including
both endpoints and their inclusivity. An exact repeated interval can
reuse its slot limits, including a verified empty range. An unproven
miss or a range crossing a leaf boundary needs the ordinary search.
Never keep a mutable endpoint as a saved key.

This reuse is physical. Each bound still considers every sibling
constraint and NULL. Each probe owes its ordinary logical descent,
fetches, visits, payload work and memory admissions. Check residuals
against the current outer row, even for identical keys. Preserve
cancellation, errors, probe order, independent pending siblings and
NULL extension. Keep no unbounded list of keys, hits or pinned pages.

**Variable-width join payloads.** The equality and lookup capabilities
of a join key constrain that key. Bind non-key columns independently.
An integer probe can carry text and arbitrary byte bodies from either
input, including registered layouts, through every physical prefix.
Preserve the type, original bytes and validity for each slot. An empty
body is present. A missing right position makes all its slots NULL.
Never use an offset, encoded key or hash as the value of a payload.

Borrow an immutable span while its source is live, or transfer it to
an admitted owner before releasing the source. This applies equally
to a reused index probe, the next join, an alias and a materialized
reader. Preserve the [logical payload charges](memory.md#resident-hash-aggregation-and-indexed-join-chains)
for each retained position. Count validity directly. Bind each grouping
component by its equality semantics, comparing contents across blocks
and owners. Keep ordinary arithmetic, filters and typed callbacks in
the common consumer when a sibling reads variable-width data. Preserve
deferred reads and validation order. Charge the logical overflow reads
and decompression of a touched payload even when a lookup finds its
decoded value in memory. A reader that cannot do this can hand over
before callbacks begin. A representation change must never replay a
callback or silently turn a byte sequence into text.

**Variable-width join keys.** Bind each comparison and probe to the
capabilities of its input slots. A text or binary column can both supply
a key and remain a payload for a later step, a projection or a group.
Support the same bytewise layouts for built-in and registered types.
Use the existing canonical encoding, component boundaries, equality
and NULL semantics for the chosen physical operator. A nonempty hash
bucket alone never establishes equality. Compare the complete framed
key or its exact components. Empty is present, NULL cannot match an
ordinary equality, and a NULL extension can become a later probe.
Combine fixed and variable components without changing their order.
Use the appropriate index encoding for point and secondary probes.
Keep the ordinary reader for comparisons that need an unavailable
collation, validation or comparison capability.

Keep the column representation across hash, nested-loop, indexed,
semi and anti execution and across multiway prefixes. Preserve
candidate and predicate order, actual operator work, frame lengths,
key and comparison charges, admission and spill rules. Reuse the
admitted column bodies. Charge retained frames under the existing
hash table or existence set rules, including keys used only in ON.
Do not allocate an unaccounted copy of every probe key, reconstruct a
row for a key or run callbacks again on handover.

**Filters and expressions over joined positions.** Apply the same
predicate rules to a bounded driver and to an indexed probe. A predicate
belonging to the complete join can compare slots from any earlier
prefix, including another edge of a cycle. Evaluate it on completed
positions after ON and NULL extension. Carry just its survivors to the
projection or reductions. Retain SQL three-valued logic, argument order
and short circuiting for OR and IN, including the NULL result of an
unmatched search with a NULL alternative. A parameter belongs to its
current execution. Compose exact arithmetic, comparisons and CASE over
selected slots through the same binding interface as an inline projection.
Evaluate only the chosen arm, preserving intermediate widths and errors.
Keep uncollated text extrema in the ordinary ordering and retain an
owned winner if the input can expire.

**Distinct transitions.** A COUNT over a distinct integer slot can
consume the same selected positions as other aggregates. Apply its
own filter and ignore NULL before looking up membership. Use the
resolved equality and scope each set to its group and aggregate. A
duplicate suppresses only that transition. Preserve all other counts
and sums, including repeats introduced by a join. Preserve the usual
state charges, [admission and spill](memory.md#resident-hash-aggregation-and-indexed-join-chains)
under both limits. Do not infer uniqueness from a source key that
can repeat among the selected positions.

**Independent aggregate inputs.** Resolve each surviving row's group once,
including when no aggregate accepts it. A whole-table fold uses its
single accumulator set even on empty input. Within that window each
aggregate uses its own selection, the intersection of the scan selection
and the positions where its [FILTER](aggregates.md#11-filter-where-cond--restricting-an-aggregates-input-rows)
is TRUE. Use Boolean value semantics, including three-valued AND.
An unfiltered sibling keeps the scan selection. COUNT(*) needs only
the selected positions. Ordinary columns, arithmetic and callback results
can feed different accumulators in the same pass.

Apply a callback's strict argument checks after the aggregate selection.
Only precompute selections over ready inputs with safe evaluation and
known charges. Otherwise evaluate that condition in order before its
operand. A rejected position must never reach that operand, including
its callbacks. Preserve input positions through compaction. Share
answers or transitions only for matching selections and compatible
consumers. Keep the order of errors and the memory handover, including
the current row when switching to spill. Account for the complete scan
range in path capture, even for an empty selection. Keep selections and
callback scratch private to the reader. A consumer cannot mutate a
shared column or retain a borrowed position beyond its input window.
An ordered selection already identifies the original position and the
number of surviving rows through a failing operand. Use that information
for a single filter. Across several filtering stages, retain enough
information within the window to recover the intermediate counts. Only
consumers that can expose a partial producer charge need this bookkeeping.
The existing rules for barriers, unsafe expressions, unavailable inputs
and spill still apply. Before dispatching a callback, establish that
its result can be consumed in order or carried through a handover.

**Consuming results.** A compatible accumulator can read the typed
result lane in place for the answered prefix. Use the existing type
and aggregate rules, including exact integer width, floating-point input
order, overflow, NULL handling, logical memory and spill. Validate shape
before use and settle each call only when reached. Keep the lane alive
until its last consumer in the window. Values retained beyond that point
need independent storage. Other consumers may materialize a checked
value. A failed or abandoned batch cannot leave a stale result behind.

**Reducing a whole window.** For an ungrouped direct aggregate, a
consumer may reduce a compact typed output lane without dispatching
the record visitor for each input. A range ends at the current leaf,
the next scan checkpoint or the end of the available results, whichever
comes first. Track input positions, selected positions and calls with
answers separately. A rejected input still owes scan and predicate work.
A selected strict NULL still owes the declared fixed cost and counts
for aggregate input, but skips the kernel. A non-strict lane receives
selected NULL arguments and returns a value for each. Do not treat an
unavailable argument as a known NULL.

Use the [bounded cost check](cost.md#61-the-columnar-lanes-under-a-ceiling)
and keep the same logical operator attribution and cancellation checks.
Count an answered run directly only when all counted results are known
present. Preserve the order of transitions wherever intermediate errors,
rounding or work units depend on it. Multiple operands must still report
the first error in row and expression order. If the proof fails, continue
with the first unconsumed row and reuse any ready answers. Never repeat
host work to switch consumers.

When [capture_paths](api.md#native-execution-paths) is enabled, report
these input ranges as `aggregate/typed` with zero materialized rows.
Include rejected inputs and strict NULLs. Only the unconsumed remainder
belongs to the ordinary consumer.

When grouping still needs a record visitor, an integer sum may read
the checked integer carrier and null bit directly. Keep the ordered
overflow check and the usual representation for spilled records.

**Composition inside a fold.** Bind a bounded tree of checked integer
arithmetic once per aggregate operand. A leaf may be a column, a bound
constant or parameter, or the result of an eligible prefetched call.
An engine arithmetic kernel has the same opportunity as its SQL spelling.
Consume typed outputs in place and validate boxed outputs before using
their integers. A shared layout alone never authorizes an operation.
Use the resolved operation, result type and width at **each** node.

Evaluate a selected row in expression order. Count the operator on
entry, evaluate both children from left to right even when the first
is NULL, and apply the operation only to present operands. Preserve
intermediate overflow and division errors, including under `COUNT`.
Account for each callback at its own leaf. A single
[bounded debit](cost.md#61-the-columnar-lanes-under-a-ceiling) may
cover the fixed costs of the tree across several rows. Settle consumed
results before a refill uses the shared budget. Keep the first visible error in
row and expression order across independent output lanes.
Do not reassociate arithmetic or invoke a callback again after consuming
its result. An unavailable leaf may use ordinary evaluation, or the
whole expression can decline before its first charge or consumption.
Use the same rules for whole-table and resident grouped accumulators.
Keep checked materialization where required for spill.

**Ordinary aggregate expressions.** Eligibility for a bounded numeric
window depends on the resolved operations and the inputs they require.
An expression with only columns and constants can use the same
selection and accumulator machinery as one containing typed calls.
A [registered engine kernel](builtin-registration.md) and its SQL
spelling keep the same opportunities. A core can retain a more direct
packed reduction where it already applies.

An implementation may bind constants and safe integer casts once per execution.
Retain the charge of each cast and operation on every active input,
including repeated subexpressions. Check each intermediate width
before its parent, including under COUNT and before division or
remainder. Apply [integer division and remainder](types.md#3-integer-overflow-trap)
with the resolved sign and width. A checked multiplication by a fixed
factor may test a precomputed interval of legal inputs. Never narrow
a wide operand through a rounded representation.

For a widening float cast, read the source at its stored width and
convert the value before the enclosing operation. A mixed-width
operator already widens its input. Only an explicit cast node carries
the additional charge ([float.md §2](float.md)). Keep the widened
result separate from any use of the original bits.

**Floating-point consumers.** A stored operand, a checked arithmetic
result and a typed callback result can all feed the same aggregate
state directly. Preserve the active rows, null bits and operand width
at each step. Use the operator's resolved precision and check each
operation for errors, even under COUNT. Do not contract multiply and
add, reassociate the expression or turn division into multiplication
by a reciprocal. A batch may share pure computations across consumers
while charging each occurrence. Apply the immutable result reuse
rules above to callbacks. Fold each group's finite inputs in scan order and
retain the special-value flags, rounding and total order specified in
[float.md §§3,7](float.md). Separate partial sums change the answer.
On a checked expression fault, only switch to ordered evaluation
before applying a window's updates, or continue at the first
unconsumed input. Keep the same budget checkpoints and spill handover.

For eager arithmetic, evaluate both branches even if the first gives
NULL. Evaluate a conditional alternative only on the positions reaching
it. A constant whose evaluation could fail cannot raise an error at
binding time. Preserve the error order of the selected inputs, the
[scan checkpoints and attribution](cost.md#61-the-columnar-lanes-under-a-ceiling),
and the ordinary admission and spill decisions. Keep the tree and
scratch bounded as in [memory.md](memory.md). Record the input range
under the typed or packed consumer that actually ran it.

**Grouped and composed windows.** A bounded consumer may combine the
selection, typed calls, integer arithmetic and accumulator transitions
without visiting the general expression evaluator. Bind the operator
and width once. A compact result belongs to its original input position,
even when two operands omit different strict NULLs. Keep the input
order of transitions within each group, including decimal work on
intermediate sums. If a calculation can fail, preserve row and operand
order and charge the reached prefix as above.

For a stored integer key with ordinary integer equality, use its exact
carrier and a distinct NULL state to find resident groups. Preserve
first-seen order, representatives, group admission, memory accounting
and the spill decision. A bounded lookup cache may accelerate repeated
keys. A miss must still find or create the same group. Check the full
key on a hit, including when keys differ only in high bits. An ordinal
may be reused across a row's outputs or across rows with the same key
while the group remains resident. Keep any scratch bounded by the
window, independent of key range and total number of groups.

Bind transition operations once per output when possible. Independent
transitions can run by column over known resident groups when they
cannot change error order, admission or spill. Combining work must
preserve each output's actual inputs, NULL positions, state and charges.
Calls that only share arguments still own separate results. A common
argument or a matching value in one window does not establish that
their accumulators have identical histories.

**Compact grouped inputs.** A grouped transition may read a checked
callback lane directly. Match compact positions to resident groups
through the original selected rows. Use consecutive positions only
when every row in that range has a result. Honor each call's own
strict NULLs. Admit a selected row's group even when every operand
is NULL. Reuse a position map or traversal only for proven matching
inputs. A successful immutable result can supply several transitions.
Keep call and transition charges per occurrence, including strict
NULL charges, at the same bounded checkpoints.

Resolve group membership in input order. If admission stops the window,
consume only the admitted prefix, leaving the original answers and
positions available for the rest. A spill, error or incomplete batch
must neither lose nor double-count an input. Keep scratch bounded by
the window and the number of bound operands.

For a single grouping column the type is fixed. An in-memory lookup
may use its canonical decimal string or exact fixed-width byte body
without tuple framing. Apply the same rule to a registered carrier.
Keep NULL distinct, retain the original representative for output
and spill, and charge the ordinary logical key.

Stop a window before switching consumers, keeping any prefetched
answers available to the remaining input. Never reevaluate an already
consumed operand.
Record completed windows as `group/typed` or `aggregate/typed` with
zero input rows materialized. Count each input once, including rejects.

### 7.5 Aggregates

A host aggregate ([extensibility.md §4.2.3](extensibility.md), step 6b) needs a typed accumulator
for parity with `sum(i64)`. The shape that leaves room for
SIMD: `init → state`, `step(state, lanes)`, `merge(state, state)`, `final(state) → value`, where
`step` takes argument lanes as in §7.4 and may be called with any batch split. An aggregate
declares whether its result depends on fold order; one that does is ledgered as float `SUM` is.
`merge` is what a striped vector fold and a future parallel plan both need. The full design is in
extensibility.md §4.2.3; this section records only the constraint (step 6b defers `merge`, §13.6).

### 7.6 How a core may vectorize, and what each route costs

Still open (§14 item 4). The routes differ in what they need from the project's standing
rules:

| Core | Route | Standing rule it meets |
|---|---|---|
| Rust | loops written so the compiler vectorizes them | none; safe code, no dependency; results depend on the compiler |
| Rust | `core::arch` intrinsics | checked CPU dispatch, with a safety justification under CLAUDE.md §13 |
| Rust | a SIMD crate | a new dependency; CLAUDE.md §14 clause 2, with confirmation |
| Go | portable standard library `simd` package (below) | pure Go, no dependency |
| Go | hand-written assembly | not cgo, but outside "pure Go" in spirit; needs a decision |
| TypeScript | none in JavaScript | typed arrays help the JIT but there are no vector instructions; WebAssembly SIMD is reachable only through the Rust→WASM build ([cores.md §5](cores.md)) |

Because results, cost and errors are fixed by §7.3, cores may differ here freely, and a core with
no SIMD is fully conforming.

**TypeScript integer windows.** A base-plus-offset region without
exceptions may use the compact number decoder when the signed base
and the largest possible base plus offset both fit exactly. Respect
the physical slot width and JavaScript's safe integer range. A failed
proof leaves the usual checked readers available. Use the same rule
for compatible host and built-in slots. Preserve the NULL bitmap and
the original positions of selected inputs.

**Rust integer selection.** For the [bounded integer windows](packed-leaf.md)
the Rust core may use AVX2 on x86-64 to build comparison and NULL masks.
The low bit corresponds to the first row. Intersect with the active rows
before exposing either truth set, including on the last partial word.
UNKNOWN belongs to neither set for an ordinary comparison. IS NULL and
IS NOT NULL classify every active position. CPU features affect only how
the masks are computed. The expression tree owns short-circuiting, charges,
checkpoint placement and row order on every CPU.

The portable build retains scalar evaluation. The only unsafe operation
needed here is calling the target-feature function after the standard
library's runtime AVX2 check. Use initialized, bounds-checked arrays for
all lanes, including padding. No raw pointers, alignment assumptions or
reads beyond a borrowed region are needed. Test both routes against the
same scalar predicates and active masks (§7.7).

**Go numeric kernels.** Go 1.28's `simd` package selects the vector width and
provides software emulation when hardware instructions are unavailable. The same
leaf kernels run in both cases. Short runs and incomplete vectors can use the
scalar tail loops. Sparse selections can visit just the selected slots.

**Go floating-point kernels.** For plain float32 and float64 slots with
class comparison rules, widen float32 exactly and map both widths to the
unsigned float64 key order ([float.md](float.md) §3). Collapse signed zeros
and NaNs for comparisons only. This lets WHERE, top-k cutoffs and extrema
share the 64-bit integer comparisons without rounding a wider constant.
Extrema retain the first selected value on ties, including its zero sign.
SUM and AVG consume selected values in scan order with the existing
per-add rounding and special-value rules (§7). Groups keep those running
totals through promotion to direct or hash lookup.

**Go float grouping.** For a bare float key admitted by [memory.md](memory.md)
§5.4, form the same float64 order words once per selected batch. Use them
for group bitmaps, direct slots and SIMD hash probes. Rebuild indexes
from the same canonical words when groups move between representations.
Read the original slot at each group's first selected row for output.
An unselected zero or NULL placeholder cannot determine the sign of a
group's key. This uses the same group ordinals, accumulators and bounded
handover as integer grouping.

**Go integer slot widths.** Use the same selection, projection, sort
and group machinery for class-ordered int16, int32 and int64 columns in any
combination. Check class equality for comparisons and grouping and
retain the ordinary decoder for per-value validation. Form intervals
modulo the comparison width, including the sign flip and wrapped exclusions.
Restore plain words or zero-extend offsets of 0, 1, 2 or 4 bytes, add
the base and replace exceptions with full words in a batch of at most
256 slots. Compare keys and reduce extrema at full width. Column counts
can use the presence bits alone.

The int32 kernels read a plain int16 slot as a two-byte offset from
−32,768. Adding 2³¹ − 2¹⁵ to its unsigned word gives the sign-flipped
int32 word for the same value. Apply that adjustment to the base of
a compressed region and to each full exception, after checking the
physical two-byte bounds. Keep comparison constants in the wider
domain, including constants just outside the int16 range. Use the
same ordering for binary search on elided keys and top-k cutoffs.
`SUM(i16)` shares the checked int64 accumulator and conservative
prefix bound of `SUM(i32)`. Indexed grouping can keep the original
16-bit keys and extrema and widen each summand before adding.

For `SUM(i64)`, visit each present selected value in scan order within
its group. Apply [decimal addition](aggregates.md) and its work charge
to every prefix, including prefixes outside the int64 range. Use the
ordinary fold when a cost or cancellation checkpoint could interrupt
these additions, or when a bounded group table has a query memory
limit. Use indexed groups even for few keys when a decimal sum needs
the actual running accumulator.
For a bounded table, account for its changing size and decline before
a batch if the maximum growth could force hand-over. At most 2⁶³
terms of magnitude at most 2⁶³ need at most 38 decimal digits, or
ten four-digit groups, at any prefix.

**Go mixed integer aggregates.** An ungrouped fold over one eligible
int16 or int32 column can combine COUNT, SUM, MIN and MAX, including COUNT(*).
Check the SUM prefix bound and comparison cost before advancing any
accumulator. Load the value slots once per run. Use the same selected
lanes for the column count, sum and both extrema. A comparison on that
column uses the loaded values directly, including offsets translated
by the run base. A second predicate column can supply a vector mask or
one run bitmap shared by all aggregates. Preserve the WHERE survivor
count separately for COUNT(*) and aggregate charges. A batch with no
present matches contributes no sum or extrema, even if rows survived.

**Go aggregates across columns.** Group the accumulators by input
column for the duration of one ungrouped scan. Validate every region
and check every running sum before changing any accumulator in a batch.
Evaluate a shared comparison once. If its column also supplies values,
produce the selection bitmap while reducing those values. Keep this
bitmap unchanged while each other column intersects it with its own
presence bits. Split compressed runs at their own exceptions and align
each slice of the selection by physical row position. Count and charge
WHERE survivors once regardless of how many columns have NULLs. The
working storage depends on the query and the fixed batch size.

**Go internal typed batches.** The resolved schema supplies SQL identity,
operator and comparison rules. Choose the physical column once from its
layout class. The initial owned columns hold native signed integers at
16, 32 or 64 bits and native binary32 or binary64 floats. This is
execution scratch, independent of page encoding and the public host API.
Class membership alone never authorizes a built-in operator on a host type.

A batch covers up to 256 consecutive input positions. It has one selection
bitmap and a separate NULL bitmap per column, all relative to position
zero of the batch, high bit first. Bitmap positions follow physical order
even when the cursor consumes them in reverse. A consumer can
restrict the selection further (for example to a group). Only selected
positions have defined NULL status, and only selected, present positions
have defined values. A producer may reuse the buffers as soon as all
consumers finish. No result, group or spill state may retain a view
across that boundary. Storage-backed inputs keep their existing page
lifetime and offsets. A reduction may read either source, with no need
to encode an intermediate column as a page or expand it into a row.

Computed aggregate operands, predicates and streaming projections
share this representation. Keep the same admission, reservation and
replay boundaries as the existing columnar attempt
([memory.md §5.4](memory.md#54-lanes)). This changes no SQL type, cost,
file byte or cross-core eligibility rule.

**Go numeric expression evaluation.** Bind a bounded tree of resolved
numeric operations to scratch columns. Bind parameters anew on every
execution. Limit each tree or set of trees bound together to 64 shared
scratch columns and the streaming projection to 64 outputs. Larger
expressions can still use ordinary evaluation. Share numeric inputs
across computed predicates and outputs in a streaming scan.
Each arithmetic node writes a result at its resolved width.
Use the ordinary checked integer and
floating-point operators, including division, remainder and negation.
An integer layout alone does not authorize arithmetic on a date or a
host value. Numeric comparisons and NULL tests can consume computed
columns within the ordinary three-valued selection tree. Evaluate both
arithmetic arguments on the positions reaching the node, even where
one argument is NULL. Apply strictness to the operator itself.

Only speculate within the current packed leaf and checkpoint window.
On a trap, discard speculative results before advancing the cursor,
charging the meter or exposing a row. Resume ordinary evaluation at the
original position, which decides whether the error is reached and which
error comes first.

For streaming projections, exclude OFFSET matches
from projection and stop at the LIMIT in scan direction. Keep the cost of
each reached predicate branch with its input position. A pull advances
and charges only through the row delivered, including skipped input,
and converts native slots to SQL values only for the output. A partial
drain leaves the unused suffix uncharged. When materializing a stream,
admit each output row individually. A buffered bare projection into an
owned relation can use the final blocks as gather storage. Reserve the
gather once per distinct source column after the scan, then admit each
result row in order, counting repeated outputs separately. Hold the gather
charge through emission and discard provisional blocks on a rejected
cost-limited attempt.

An integer comparison bound made from parameters, literals and built-in
integer arithmetic can be evaluated once per execution. Keep the original
per-reached-row charge. If evaluation traps, leave the expression to
normal evaluation so a skipped comparison still raises no error.

**Go Boolean slots.** Represent a scalar Boolean column with independent
truth and NULL bits. Keep the selection separate. A projected predicate
preserves UNKNOWN as NULL, whereas a filter keeps only TRUE. Use the
same three-valued evaluation and reached-row charges in packed scans,
owned results and pipeline links. Copy both bits on a gather or reorder.
Grouping uses the existing ordinal and tuple indexes, with NULL forming
a distinct group. See [memory.md §5.4](memory.md) for the shared grouping
eligibility and hand-over schedule.

**Go conditional expressions.** Bind numeric and Boolean CASE, COALESCE
and NULLIF, and numeric casts, to the same scratch slots as arithmetic.
A CASE condition has three-valued expression semantics. Only TRUE
consumes the row. COALESCE
removes a row after its first present argument. NULLIF reaches both
arguments even if its first is NULL. The operator charges once per input
row and child work accrues only on its active positions. Bound speculative
windows by all possible branches, retaining exact per-position charges for
lazy delivery. Reuse the checked conversion rules for narrowing, integer
range, float rounding and NaN. A failed probe leaves the original ordered
evaluation to decide the first observable error.

**Typed results between operators.** At an existing materialization
boundary a derived table, expression subquery or CTE may deliver owned
batches in result order. Compact the surviving positions into these
batches, copying NULL bits and native values before the producer reuses
its scratch. Keep the resolved output widths. A materialized CTE owns
one immutable result. Each reference has its own selection and cursor.
An inline reference still executes its own body in the declaring frame.

In Go, retain only the row count and column slice in each block header.
Selection bits and conditional expression charges belong to the current
evaluation. A filter may compare present pairs directly in its bitmap
loop using the same ordering as a key comparison. Widen signed integers
exactly, use the SQL total order for floats and compare uncollated UTF-8
bytewise with the usual character-based charge.

For buffered results preserve the blocking phases. Finish the producer, then the consumer's
filter, before evaluating a windowed projection or reducing aggregates.
Charge the same logical rows, including the copy at each materialized
CTE reference, and release them at the same points as the row buffers
([memory.md §5](memory.md#5-q1-rows)). For the native numeric
classes, NULL, touched and untouched slots all cost one fixed value.
An expression subquery still checks scalar cardinality after execution
and converts membership results in order. A consumer requiring rows can
read them from the same result without rerunning the producer.

A materialized block also owns its UTF-8 and
[variable-width host payloads](go-typed-execution.md#owned-host-columns).
Charge each projected alias by its byte length while the result overlaps
the input. Transfer only the payloads touched by the next reader. A
borrowed span can be retained only after copying it or establishing
immutable ownership. Missing and empty spans remain distinct.

A reader of an already buffered input can order private row ordinals.
Use the same comparison, NULL placement and sort-key charges as the
ordinary sorter. Original position breaks ties. When the planner chose
top-k, retain the best k positions in a heap. Apply OFFSET and LIMIT
before projection and gather at most one output block at a time.
Collated and computed order keys keep their existing sorters.

An ordered reader may keep its typed filter and sort when only some
outputs bind to native slots. Slice the sorted positions first. For each
requested row, expose the inputs needed by the remaining expressions to
the ordinary evaluator in private scratch. Consume results and charge
each expression in select-list order, including conditional work, so a
failure leaves later expressions uncharged. A speculative native trap
replays the block on demand in this same order. Retained results must
outlive the scratch. Projections with batchable host calls keep their
existing prefetch path.

Consumers include single-input filters, projections and reductions. For a spillable
aggregate, keep the batches only while the logical spool fits both
budgets. When the representation cannot accommodate the next input,
use ordinary admission and spill in order. Preserve the logical peak of
each filtered spool even when a reader borrows an immutable block.
Both cost ceilings allow typed readers. Use the bounded checkpoints of
[cost.md §6](cost.md#61-the-columnar-lanes-under-a-ceiling) and propagate exhaustion and cancellation.
Point lookups and windows of at most one row can skip batch allocation.

A resident grouped reader can reuse the inline group index and
accumulators for a single ordinary grouping set. Complete WHERE first.
Bind computed keys and aggregate operands to the reader's resolved input
slots, including aliases projected by a derived table. A reader can append
a private projection for those expressions after its filter. Keep only
selected positions, preserve NULLs, checked arithmetic and operand order,
and keep the first representative of each distinct key. Do not change
the shared CTE schema or another reader's position. A producer with an
order provided by its scan must still apply its own OFFSET and LIMIT in
that order before exposing the result. An explicit materialization remains
a barrier, including when all the consumers can read typed blocks.

Use ordinary logical row, group and spool reservations under a query-memory
ceiling, including variable payloads. On a representation or SQL trap
that needs the ordinary fold, restore private state before reading the
sealed input in order. Never rerun a materialized producer for a reader
or replay work to reconstruct a cost crossing. The aggregate and sort
output can be retained in owned blocks for the next reader. Physical path
capture reports the grouping route that completed the work. Native plan
capture and EXPLAIN ANALYZE preserve eligibility and logical charges.

**Exact reductions over projected integers.** Bind a consumer to the
resolved layout of its immediate input, including a renamed, reordered
or duplicated slot. A projected integer can feed a key, COUNT or extremum
in its original representation and an exact SUM or AVG as a scale-zero
integer. Keep both uses available. This widening is private to the
reduction. Preserve the SQL result type, checked intermediate widths,
NULLs, exact prefix charges and the ordinary AVG finalization rules.
An outer result cast still runs at emission. Use the same rules for
whole and grouped folds over inline chains and owned CTE readers.

Forward a slot only for its producer's lifetime. Apply each stage's
selection and window before its expressions. Keep every logical
projection, predicate and transition charge, including repeated uses
of a shared input. Account for changing exact totals and finalized
payloads in the appropriate group and result phases. Each reader of
a sealed block retains its own positions and reservations. Use the
ordinary ordered path on an unsupported layout, arithmetic trap or
spill boundary, preserving error precedence and both cost ceilings.

**Go resident hash joins.** For eligible two-table inner and left hash
joins in the bounded executor, load the touched base columns into owned
blocks. A build entry retains canonical framed key bytes and its row
ordinal. Use the existing key codecs, hash and full collision checks.
Charge every component even when another is NULL. Visit matches in
build order within each probe. Recheck the complete residual ON before
NULL extension. The same indirect gather as ordering can supply a native
predicate batch and a downstream aggregate. On a failed predicate
probe, resume at the first uncommitted candidate. Preserve the original
logical sizes for driver placement, hash entries and result spools.
Switch to ordinary spill before exceeding the corresponding budget.
Active query-memory or cost ceilings keep per-row operation.

A resident hash input may also borrow an immutable typed CTE result.
Charge the full materialized reference before its scan-pushed filter.
An eligible inline reference executes its planned body once in its
declaring frame. Each reader keeps private selection bits and treats
untouched columns as NULL, including for hash-entry and spool sizing.
Hash only selected positions in producer order. If a budget declines,
replay that same masked selection through ordinary spool admission
without repeating the body, CTE scan or predicate. Independently
correlated inputs retain the ordinary materialization path.

Per-session diagnostics record materialization, path choices, declines
and replay for implementation tests. They affect neither EXPLAIN nor the
public API. See the [review and control suite](go-typed-execution.md).

**Inline consumers.** For a [pipelined LIMIT](cost.md#limit-across-one-inline-relation), the
producer can use the streaming typed scan. It hands one projected row
to the parent and may reuse that row after the parent has filtered and
projected it. No owned intermediate batches are required. Recheck cost
headroom after each pull because the parent shares the meter. A failed
speculative batch replays in scan order only as far as demanded.

An eligible [whole-table aggregate](cost.md#whole-table-aggregation-across-one-inline-relation)
can borrow the producer's slots and selection for one scan batch.
Apply the residual WHERE to the inner window, evaluate aggregate operands
only on its survivors, then reduce directly into the running accumulators.
Preserve scan order for floating-point sums and tied extrema. Only commit
the scan position and charges after all speculative expressions succeed.
A row pull at the same position handles unsupported layouts and traps.

For [pipelined GROUP BY](cost.md#group-by-across-one-inline-relation),
evaluate keys and operands on the same selection. The group index assigns
one ordinal per survivor. Feed the slots directly to the grouped reductions.
Only new keys and running statistics outlive a batch. Flush compact statistics
into the ordinary group table before switching to ordered pulls or spilling.

Across a [chain](cost.md#chains-of-inline-relations), bind each typed
reader to its immediate producer's output slots. Keep the original row
positions through every filter and projection. Put a descending batch
in scan order once. Narrow the selection at each stage's WHERE and
window before computing that stage's projections. A declined batch must
leave all earlier selections and window counters available for ordered
replay. The final reader still feeds the same grouped or whole-table fold.

**Shared projection windows.** A chain over integer slots can use one
bounded window of positions from a packed leaf or a sealed block. Decode
a requested source once per window and forward bare aliases by ordinal,
including duplicate and reordered columns. Rebind borrowed slots at the
next block. Apply each stage's predicate, OFFSET and LIMIT in input order
before evaluating its computed outputs. Retain the resolved integer
width at every arithmetic step. Never use a predicate from a later stage
to suppress an earlier evaluation. Keep the original charges and native
observations at each stage even when it forwards only aliases.

Feed selected positions and their group ordinals to the reductions, with
the same checks for exact prefixes, NULLs, first representatives and
memory growth as for the ordinary consumer. A temporary direct-address
group index must preserve ordinals on collision or growth. When the
output must be owned, a run of selected positions may copy together
within the remaining block capacity. Retain an explicit materialization
boundary and each reader's independent position. Unsupported inputs,
traps and spill keep the existing ordered handover. Both ceilings and
path capture admit these windows.

**Reading sealed CTEs.** Keep the producer's result immutable until the
last reference finishes. Fixed-width projections and immutable host bodies
may share owned backing storage across repeated output columns. Copy
only the selected positions in producer order. A block's visible extent
must exclude unused capacity. Neither a page borrow nor temporary
evaluation storage may escape into a sealed result.

A consumer may bind directly to these columns and carry its own
selection through a filter, permutation or duplicate alias into a
reduction. Preserve each logical column, including its type, NULLs and
reservation, even when aliases share bytes. Keep computed outputs and
mutable group state private to the reader. Check memory at the logical
peaks, including a variable accumulator prefix that later shrinks.
Physical packing must preserve the blocking phases, bounded checkpoints,
per-reference scan charges, operator counts and ordered handover above.
An empty selection in one reader leaves every other reader unchanged.

**Go text in typed pipelines.** For a scalar text column with class
equality, a scratch slot may borrow validated UTF-8 payloads from plain
or dictionary-encoded inline spans. Resolve codes within their leaf.
Keep NULL distinct from a present empty span. Projections and aliases
forward those views, including through reverse scans. Convert to owned
text only when exposing a value, keeping a group representative or
retaining an extremum.
Materialized relations keep their existing ownership and charge rules.
An external, compressed or otherwise unsupported span returns the
uncommitted window to ordered pulls.

Use the same selection, three-valued logic and reached-branch charges
for text comparisons, NULL tests and literal or bound prefix LIKE.
Count present text from its NULL bitmap. For single or composite keys,
compare exact bytes, charge hash work by payload bytes per survivor and
reserve payload space once per new group. Probe before committing the
batch so a spill replays from the same position as a numeric fold.
Text expressions that construct new strings can use ordered evaluation.
See `subquery/pipeline_chain.test` and the
`leaf_pipeline_chain` NoREC comparison with materialized stages.

**Go text MIN and MAX.** A direct packed scan and a typed pipeline can
use the same reduction for text with class order and C collation.
Visit selected positions in scan order within each group. Ignore NULL,
keep the first winner on ties and charge each comparison against the
winner at that point using the shorter code-point length
([cost.md §3](cost.md)). Only the final replacement for each group
and aggregate needs an owned copy at the batch boundary.

For a bounded grouped fold, track payload changes in bytes, including
temporary winners. Include new groups at their first row, check query
memory at each reservation and work memory after each complete row.
Keep the peak for each check and the net change separately. If the
batch could cross either limit, discard its provisional winners and
resume ordered folding before the batch. Preserve all earlier winners
on spill. Other collations retain ordinary comparison and metering.

**Go computed aggregate operands.** Reuse the WHERE selection for
numeric expressions that are safe to evaluate speculatively. A batch
holds at most 256 positions per operand. Keep result slots
and NULL bits aligned to the selection, even when a compressed input
splits into shorter runs. The same grouped and ungrouped reductions
can consume these slots alongside stored columns. Equivalent operands
may share values, while each aggregate owes its own evaluation charges
including reached branches and NULL inputs. Check arithmetic only for
selected, present arguments. For integer column pairs with a 32-bit
result, unpack each source once for addition, subtraction and
multiplication. Use SIMD even when another operand in the batch needs
scalar evaluation. Check possible overflow in wider arithmetic before
committing the batch. If a result, cost or reservation cannot be
admitted, leave the accumulators untouched and resume record evaluation.
The whole scan remains an attempt under [cost.md](cost.md) §6.1.

**Go floating-point operands.** Compute independent `+`, `-`, `*` and
`/` results at the resolved width for pairs of floating-point columns
or a column and a floating-point constant. Widen mixed pairs before
the operation. Store each rounded result before reduction. Only selected,
non-NULL positions can raise an error. Recheck possible exceptions with
the [scalar arithmetic rules](float.md#5-arithmetic--the-correctly-rounded-kernel)
and decline the batch on a trap. SUM and AVG continue the original
accumulator in physical scan order within each group, including across
batches and spill. Never combine partial sums by SIMD lane.

**Go selection bitmaps.** Integer and float comparisons, stored byte comparisons
and scalar NULL tests produce the same batch of truth values for
projections, blocking sorts and grouped or ungrouped numeric aggregates.
For AND, OR and NOT, follow
the planned expression tree
and [the filter short-circuit rules](cost.md#3-accrual-rules-the-cross-core-determinism-contract).
Each node receives the positions that reach it and charges only those
rows. Track true and false positions separately. A reached row in
neither set is unknown. The top-level AND chain continues only on true,
an AND in a value context continues on true or unknown, and OR continues
on false or unknown. NOT swaps the true and false sets. Only the final
true positions reach the consumer. Reuse that selection for every
column, including columns also read by the predicate. Check for enough
cost headroom for the whole batch before folding, or resume record
evaluation without modifying the meter or accumulators. An unsupported
operand keeps the entire predicate on the ordinary path.

For eligible varbytes equality tests (`=`, `<>`), text ordering under
`C` and text `LIKE` or `NOT LIKE` prefixes, reuse the [stored-span rules](packed-leaf.md)
for constants, matches and charges. A plain region supplies
the spans directly. A dictionary can compare each entry once per test
and leaf, then look up the result and its length charge by row code.
Charge each reached row, including repeated codes. An empty span is
NULL and a tagged empty payload is present. Before skipping the record
callback, prove that every touched variable column has only inline,
uncompressed spans, including rows skipped by short circuiting. Otherwise
leave the leaf to the callback for exact storage charges and error order.

For buffered bare projections, consume the bitmap within the existing 256-row
checkpoint window. Gather in increasing physical row order, preserving
the order of column reads within a row. A typed destination may load
validated packed slots directly, copying inline text before leaving the
page. Otherwise use ordinary column decoders, including NULL handling,
and write each resolved value into its destination. The emitter still
charges each row on delivery.

For [streaming windows](streaming.md#4-architecture-the-cursor-a-rows-drives),
read the bitmap in scan direction. Count only true bits toward OFFSET.
When using the bitmap solely to skip rows, require a predicate that cannot
raise an error. Skip a whole batch when all matches still belong to the
offset. Otherwise stop before the first match due to the caller.
Recompute short-circuit and length charges
over just the skipped part of a split batch. Bound each advance by the
next cancellation poll and remaining statement and session budgets.
Leave the boundary row to the ordinary scan in this case. A typed
projection can consume and charge that row itself as described above.
DISTINCT and host read-ahead keep their existing walks.

For a [blocking sort](spill.md#41-bounded-top-k-before-spill), consume
the entire bound, including under LIMIT 0. Visit the true positions in
input order. Every survivor still contributes its sort-key charge. A
full top-k heap can narrow the bitmap again when every order key has
zero payload charge and the leading key has class-ordered integer or float slots.
Compare against the worst retained first key at the start of the batch.
That threshold can only improve. Discard strictly worse keys, respecting
NULL placement, and leave ties to the full stable comparator. Count all
WHERE survivors before narrowing, including those that cannot enter
the heap. Keep the same heap admissions and memory reservations.

An integer comparison on the leading primary-key member can use the
leaf's sorted key bytes when the column has no separate region. Find
the matching interval by binary search, or the excluded interval for
`<>`. Intersect with the positions reaching the comparison and charge
them as usual, even when the scan bound already restricts the key.
Later key members need not be sorted across the leaf.

**Go grouping by expressions.** For a supported pure expression tree,
bind the referenced columns once. Use the shared WHERE selection, unpack
numeric inputs in batches and evaluate only selected positions in scan
order. Read inline text through the leaf's own dictionary or spans.
For a lone expression with one dictionary input, reuse the result and
replay its evaluation cost by code within that leaf.
Computed keys use the same tuple lookup and reductions as stored keys,
with float equality normalized separately from the retained value.
Account for operators and text hash work on every survivor. Publish
those charges with the batch. On a failed preflight, resume with the
ordinary record reader at the first uncommitted row. Expressions with
effects beyond these charges use the record reader directly. The whole
attempt follows [cost.md](cost.md) §6.1.

**Go grouping by multiple columns.** Bind the same fixed-width and
inline text regions as for single keys. Unpack numeric columns in
batches and build a lookup key only at selected positions. Distinguish
NULL at each position, delimit text by byte length and normalize floats
as for single keys. Retain original values for the first occurrence of
each tuple. A dictionary code is local to one column of one leaf.
Use the resulting group ordinals for all measures, including COUNT
of a text component, which contributes only when that component is
present. The complete tuple follows the same reservation and hand-over
rules as a single key ([memory.md](memory.md) §5.4).

**Grouping on registered carriers.** For direct folds, class equality
allows an ordinary class key to index a host value. This includes Boolean
values, floats with canonical zero and NaN equality, and numeric equality
across decimal scales. Use the value's class for comparison, hashing and
logical size. Preserve the original typed value for each new group.
Raw host identifiers or stored bytes need not implement that equality.

**Grouping on byte bodies.**

For the [direct grouping lane](memory.md#54-lanes) the proof is byte
identity of the ordinary body under class equality. This applies to a
stored column and to a computed value, including a callback result. Group using
the resolved type and its layout, independently of its SQL name. Keep
NULL distinct from every byte sequence, including the empty one. Include
all bytes, even embedded zeros and invalid UTF-8. Compare complete bodies
on hash collisions and keep tuple boundaries. Retain the first typed
representative of each group in scan order.

Implementations can probe from a borrowed span while its leaf is pinned,
copying only on admission. A dictionary ordinal has meaning only within
its own region. An owned representative must survive leaf eviction,
finalization and spill. Use the regular decoder for unsupported encodings,
including overflow, and preserve page and decompression charges. Bound
temporary storage and collision work. Use the existing group reservations,
spill transition and cost checkpoints with both ceilings active. Report
the physical grouping path that executed, including during plan capture.

**Go text grouping.** Validate the whole key region for inline text before
skipping the record callback, including positions rejected by WHERE.
Walk the selection in scan order. Look up exact UTF-8 bytes in one
statement-local index, copying only new keys. A page dictionary can
cache the ordinal and byte length for each reached code. Reset that
cache on every leaf since codes are local. Preserve one separate NULL
ordinal. Feed the ordinals to the same grouped reductions as indexed
integer and float keys, including the ordered sums. COUNT of the key
uses the group count except for the NULL group.

Compute the hash charge on all survivors and the new key bytes on
first occurrences. Check the batch before committing accumulators.
If the batch cannot fit or the leaf requires storage accounting,
materialize committed groups and resume at the first unprocessed row
under [memory.md](memory.md) §6.6.1.

**Go grouping on a low-cardinality key.** For one bare integer or float
key with class equality and eligible numeric accumulators, partition
the WHERE survivors of each batch into disjoint bitmaps. Take the first
remaining row as the next key and compare the packed key slots for
equality. Keep NULL keys in one group independently of the value columns'
NULLs. Each group shares its selection across COUNT, SUM, MIN, MAX and float AVG.
Merge into the ordinary group table in order of first appearance.

**Go grouping on dense keys.** When a scan exceeds 16 group
bitmaps, a direct index maps each selected key to its group ordinal.
Use the low 12 bits of the restored key and verify the full key on
every hit. Any interval of 4,096 consecutive integer keys fits, including
one across zero. NULL has its own slot. Unpack each batch with SIMD and
assign ordinals in row order. Update each selected slot individually
so repeated ordinals within a vector accumulate every contribution.
Each value column reuses the ordinals and excludes its own NULLs.

**Go hash grouping.** When two distinct keys map to
the same direct slot, build a hash index in ordinal order from both
committed groups and provisional keys in the current batch. Retain
the selection and all assigned ordinals. Use SIMD to compare a bucket of
full keys at the stored integer width or the normalized float width. Check occupancy independently
so every key word is usable. A full bucket sends additional keys to an
overflow map.
Keep NULL separate. Grow the bucket array only between batches, up to
65,536 key slots. Further groups still use the compact fold.
Index layout, vector width and map iteration order have no effect on
group order, memory charges or the point of spill.

For either key type, new groups with fixed-size integer reductions
use compact counts, sums and extrema in place of ordinary hash entries
and accumulators, with the same memory charges. Merge
these contributions with any earlier group state at finalization or
before returning to the record callback, which can spill. Groups with
float reductions retain live accumulators so promotion preserves
the exact sum prefix and the first winner of an extrema tie.

Before advancing any grouped fold, check the running sums, comparison
cost and space for all new entries. For int16 and int32 inputs the first 2³²
rows of a scan cannot overflow an int64 sum, even at an intermediate
prefix. Beyond that bound an indexed fold with SUM defers to record
evaluation. If a batch could spill or fail, resume the ordinary fold
at its first row.
This preserves [the hand-over point](memory.md#661-the-bounded-group-table),
group order, checkpoints and the cost of a failed statement.

**Go integer extrema.**
The kernel covers ungrouped MIN and/or MAX of one bare int16- or int32-class
column with class order and no stored-value validation. It reads a packed, plain region
without NULLs once for both extrema. Unsigned order of the big-endian sign-flipped
words is value order. Decode only the extrema, then merge through the ordinary accumulators.
Other leaves in the same walk can use the per-record fold. Split at the existing 256-row
checkpoints, retaining the same page visits, row and aggregate charges, and cancellation
prefix. No plan, SQL or format change.

For a single comparison against an integer literal or bound parameter, use
the same interval and comparison charges as filtered COUNT and SUM. The
predicate may read the aggregate column or another eligible int16 or int32 column.
On plain non-NULL int32 runs, count matching lanes and mask the extrema in the
same pass. Otherwise reduce the present values selected by the run bitmap.
Charge each aggregate for every matching row, including a NULL operand.
A run with no selected values leaves both extrema unchanged.

**Go filtered count and sum.** On the same dense int16 and int32 regions,
compare a bare column to one integer literal or bound parameter in either order.
Use the selected positions for ungrouped `COUNT(*)`, `COUNT(column)` and
`SUM(column)` on that column. Count every comparison for cost and charge each
aggregate only for matches. A batch with no matches leaves the SUM state unchanged.
Sum the unsigned words and subtract the sign bias per match (2¹⁵ or 2³¹)
when forming the int64 total. Before changing state, require enough
room in each running sum for *every prefix* of the batch even at the extremes
of int32. Otherwise resume per-record execution at the start of that batch,
preserving the first overflow even if later rows would cancel it. Unrecognized
comparisons keep the per-record path.

**Go unfiltered count and sum.** Without a predicate, the
number of rows in each batch is already known. For `COUNT(*)` alone, add
that length without touching any columns. Keep the tree walk and split at
the same global checkpoints. For `COUNT(column)` or `SUM(column)` over one
dense int16 or int32 region without NULLs, use the same length for the count and
the sum's bias correction. Skip the comparison and mask entirely. Keep the
filtered fold's prefix overflow check and per-record fallback.

**Go base plus offsets.** Apply the same int32 folds to
regions of [kinds 1 and 6](../fileformat/format.md#leaf-node-page_type--2).
The base is common to a run, so find extrema among the unsigned offsets,
subtract the base from a comparison's lower bound modulo 2³², and add
the signed base once per match when forming the sum. A zero-width run
is constant. Split at each kind 6 exception and consume its stored value
in order, ignoring its placeholder offset. These splits leave the global
256-row checkpoints unchanged. Keep the same prefix overflow guard and
decline regions whose base plus offset could exceed the column width.

**Go nullable integer columns.** For each run in a nullable
region, use the MSB-first null bitmap to select present slots in scan order.
Keep offsets at their stored width. One 32-byte bitmap covers a run of
up to 256 slots. Counting a column without a predicate needs only the bitmap,
as does counting repetitions of a constant. Runs with no present values
leave SUM and extrema unchanged. Without a predicate, every row contributes
to `COUNT(*)` and each aggregate's cost. With a comparison, every row pays
for the comparison, but only matching present rows reach the aggregates.
Even a comparison covering the entire integer range rejects NULLs. Keep the
original row positions for cancellation, exception handling and fallback.

For MIN and MAX, visit the set bits of a sparse selection or mask lanes
directly. A missing lane contributes the largest unsigned
word to MIN and zero to MAX. Check for an empty selection separately, since
both endpoints are valid stored words. Restore the base only after reducing
offsets. A constant run needs only a check for at least one present value.

For single-column COUNT and SUM, read the present positions from the
NULL bitmap in run-relative words. Count the set bits and reuse the
bitmap reduction below for SUM. A comparison can intersect its matching
positions with the present positions, visit only present values, or
subtract the contribution of NULL slots from the batch result (§7.3).
Unfiltered `COUNT(*)` still uses the physical row count. A comparison
covering the full value range can skip the value test but still pays
the comparison charge and excludes NULL rows from `COUNT(*)`.

**Go filtering on a different column.** An ungrouped comparison
on one int16 or int32 column can select rows for any combination of `COUNT(*)`,
`COUNT(v)`, `SUM(v)`, `MIN(v)` and `MAX(v)`
on a second int16 or int32 column. Require both columns to meet the same decoding
and validation rules as the single-column folds. A NULL predicate input
rejects the row. A NULL in `v` leaves the row in the aggregate input and
only excludes its value from the column count, sum and extrema. Use the number of
matching rows for all aggregate charges. Keep the columns aligned by leaf
position until the predicate has been applied, including at exceptions
stored separately in either region. On plain non-NULL int32 runs, use the
predicate's vector mask directly on the second column. Otherwise combine
the rejected positions with the second column's NULLs before selecting
values. Preserve the same checkpoints and running-sum overflow guard.

For a plain int32 predicate that needs a bitmap, assign a distinct bit to
each lane and sum the bit weights of matching lanes. For a plain int16
or compressed predicate, compare offsets at their stored width after
intersecting the comparison interval with the offset domain. Preserve
wraparound for `<>`. Pack matches into a run-relative MSB-first bitmap.
Replace each exception bit using its full stored word and clear predicate
NULLs before counting matches. Only then exclude NULL aggregate inputs.
Neither a placeholder nor a NULL offset can contribute to a result.

For either form of SUM, apply the final bitmap directly to the value
run. Sparse selections can visit only the set bits. A vector reduction
can mask out unselected lanes before widening or adding (§7.3). Add the
signed base once per selected value for offsets and constants, or undo
the sign flip once per selected plain word. Dense selections can take
the unfiltered sum and subtract rejected slots within the batch. All
intermediate totals fit in int64 and only the selected total reaches
the running sum. No intermediate copy of the selected slots is needed.

### 7.7 Verification

- Check every vector kernel against scalar evaluation. A per-core battery runs each
  lane-eligible statement with vector evaluation on and off and compares rows and cost,
  as the `varwidth_lanes` and `masked_scan` batteries do. Go uses the ordinary row
  executor for this comparison and repeats the packed integer tests with SIMD
  emulation forced. This is an internal invariant the corpus cannot express
  (CLAUDE.md §7). The corpus still exercises the statements.
- Kernel edge cases go in shared data so every core runs the same ones: overflow at each width,
  NULL in every position of a vector, lengths that are not a multiple of the vector width,
  regions of every kind, the float special values.
- A vectorized path is a performance change and reports before and after numbers
  ([benchmarks.md](benchmarks.md)).

## 8. The type system surface

What registration must be able to say for a host type to behave as a built-in does. Each item is
a gap today (appendix).

- **Typmods** (§5). The type reference of a column, field, element or domain base carries the typmod
  the type's `typmod_in` produced (the descriptor through `format_version` 73; §13.8).
- **Category and preferred type** (§4).
- **Casts.** A registered cast already has a context. Parity adds: implicit host casts in
  `CASE`/`COALESCE`/`GREATEST`/`LEAST`/`VALUES`/set-operation unification, and coercion of a host
  value into a built-in function's slot through a registered implicit cast.
- **Comparison between two types** by registration, as `i32 = i64` and `bpchar = text` are
  declared in [../types/compare.toml](../types/compare.toml).
- **Operators.** Prefix operators. Commutator and negator declarations, so the planner can match
  `q OP col` and use a host operator in a GiST bound either way round. `=` as a strategy of a
  host GiST opclass, which `EXCLUDE` needs.
- **Function signatures.** Polymorphic, variadic and non-strict functions, and container
  arguments and results.
- **New kinds of extension.** Aggregates (§7.5), window functions, set-returning functions, GIN
  opclasses. Each needs its own design in extensibility.md.
- **Syntax the grammar reserves for one type** stays with that type: `TIMESTAMP '…'`,
  `INTERVAL '…' DAY`, `EXTRACT`, `AT TIME ZONE`. The generic forms (`name '…'`, `CAST`, a function
  call) are the host's (§12).

## 9. Format

> **Step 8 replaced the per-use descriptor** (`format_version` 74, §13.8). A file now names every
> scalar type its catalog references — preloaded and host alike — once, in a per-file **type
> directory** (catalog group `10`), and every reference is `26 ‖ u16 index ‖ i32 typmod`
> ([../fileformat/format.md](../fileformat/format.md) *Type directory entry*, *Type reference*). The
> built-in type codes `1`–`24` and the code-`25` descriptor below are retired. The rest of this
> section is the history of the descriptor (steps 2, 4, 5b, 7i), whose fields the directory entry
> carries less the name and the per-use typmod.

Through `format_version` 73, built-in type codes 0–24 were unchanged. Each was shorthand for a
preloaded registry entry, so no existing byte moved for a file that used only built-in types.

A host type's descriptor (type code 25, [host-types.md §8](host-types.md)) gained its layout, so
that a file stays structurally readable when the host type is not registered:

```
u16 name_len ‖ name ‖ u16 component_len ‖ component_id ‖ u32 version
‖ u8 class ‖ class parameter (u8 n for bytes(n); absent otherwise)
‖ u8 flags (bit 0 custom equality · bit 1 custom order · bit 2 custom key · bit 3 not equatable
            · bit 4 not orderable · bit 5 has typmod · bit 6 own GiST opclass)
‖ i32 typmod when bit 5 is set (big-endian, ≥ 0; §13.5)
```

The class byte is the class's `code` in [../types/layout_classes.toml](../types/layout_classes.toml).
Step 2 landed the class byte (`format_version` 68, [host-types.md §8](host-types.md)) and bit 6,
which says the type registers its own GiST opclass: a `bytes(n)` type without one takes the scalar
`=` opclass, whose bounds differ from a host opclass's, so a file must say which one its GiST
indexes use even when the type is not registered. Step 4 landed bits 0–4 (`format_version` 69,
§13.3): `0x07` for a custom key, `0x18` for a non-comparable type. Step 5b landed bit 5 and the
typmod (`format_version` 70, §13.5). In the directory (step 8) bit 5 instead marks the class-rule
pairs, and the typmod is the reference's.

- Every byte rule then follows the class: a host type of class `bytes(16)` has `uuid`'s value
  codec body, leaf slot, key and elision; one of class `int64` has `i64`'s, including kinds 1
  and 6.
- A registered type whose class or flags differ from the recorded ones is **unavailable** for
  that handle (host-types.md §9), as a differing version is. From step 8 this is decided per
  directory entry, for preloaded types too (§13.8 item 7).
- A type with a custom key whose host code is missing keeps the existing rule: its values can be
  carried and its indexes cannot be maintained, so writes are refused.

This is a format change: it bumps `format_version` and updates format.md, the goldens and every
core in one change (CLAUDE.md §9). It can land in two steps, the class byte first and typmods
with their own slice.

## 10. Determinism, cost and memory

- **Ownership is unchanged.** jed owns cross-core identity for the types it ships; a host owns it
  for the types it registers ([extensibility.md §2](extensibility.md)). A layout class narrows
  what a host must get right: for `int*`, `bool` and `bytes(n)` with class equality and order,
  only `input` and `output` are host code, and every stored byte, key, comparison and kernel is
  jed's.
- **Cost.** A class operation charges what it charges for the built-in type of that class. A
  host comparison over `varbytes` charges `varlen_compare` as `bytea` does; today it does not
  (appendix, defects). A custom method charges by a declared rule: a static weight, or a pure
  function of value sizes charged before the call ([extensibility.md §9](extensibility.md)).
  Metering of host code stays cooperative, not a sandbox.
- **Memory.** The logical size of a value is its class's
  ([../cost/memory_sizes.toml](../cost/memory_sizes.toml)): a fixed-width class counts as a
  fixed scalar, `varbytes` by body length.

## 11. Operator and function kernels for built-in types

A built-in operator (`i32 + i32`) is today a compiled arm chosen while evaluating; a host
operator is an indirect call that costs more per row (measured: about 16–47 ns in Rust, 5–15 in
Go, 100–155 in TypeScript, [benchmarks.md §8.2](benchmarks.md)). Capability parity does not require
these to be one mechanism, and this design does not make them one:

- A built-in kernel stays an engine intrinsic, selected through its row in
  [../functions/catalog.toml](../functions/catalog.toml), as resolution already is.
- The host call path is brought down to its floor: no name lookup or global lock per value, a
  result already bound to its type, no per-call allocation, and in TypeScript no generator per
  call ([ts-runtime.md](ts-runtime.md)).
- Whether built-in kernels should be bound at plan time, the way host kernels are, is the
  execution-specialization question
  ([execution-specialization-experiments.md](execution-specialization-experiments.md)). Its
  results so far are mixed, and it is decided there (§14 item 2).

## 12. What stays different

Three differences remain by nature. The spec should state them, not hide them.

1. **Types the grammar and the engine refer to.** The parser produces integers, decimals, floats,
   booleans and strings. `WHERE` needs a boolean, `LIMIT` and subscripts an integer, text casts a
   string. These types can be registry entries the engine holds by role, and are under this
   design, but a host cannot supply a substitute for one. PostgreSQL fixes the same handful.
2. **The set of layout classes is closed.** A host type can claim any class and inherits all it
   gives, so a host `money` over `decimal` would get decimal's fast paths. A host cannot define a
   new unboxed layout; a 128-bit integer is `bytes(16)` with a custom order, or waits for a new
   class, which is an engine and format change.
3. **Who vouches for the code.** jed's types are written once per core and held to byte identity
   by the corpus, are pure, and are metered. Host code is none of these unless the host makes it
   so (CLAUDE.md §13). A host type can be unavailable on reopen; a built-in cannot. In a wrapped
   core a host method is a call back across the language boundary ([cores.md §2.1](cores.md)),
   which no API design removes; column kernels (§7.4) cut the crossings, not the boundary.

## 13. Delivery order

Each step is independently testable and makes the §15 edits for what it builds in the same
change. A step that changes behavior, cost or bytes lands in all three cores at once
(CLAUDE.md §2); a behavior-preserving one (steps 1, 3 and 7) may land one core at a time. Steps 2,
5 and 8, and `bool`'s bit region in step 7, change the format.

0. **Engine plumbing; no new host capability, no format change.**
   - Primary-key and B-tree bounds, `IN` lists and index nested-loop joins over a host-typed key.
   - Stored-bytes equality predicates for host columns.
   - Folding of immutable host functions.
   - The call-path floor of §11, and batching at the remaining sites.
   - The defects listed at the end of the appendix.
1. **Layout classes in the engine.** Each core's per-type lists become tests on the class, for
   the rows of §3 that change nothing for built-in types. Behavior-preserving; the corpus and
   goldens do not move. The rows that widen a path are separate pin changes.
2. **Host types of class `bytes(n)` and `int*`** (§6, §9: a format bump).
3. **Proof: `uuid` as a preloaded host type.** Remove `uuid`'s arms from one core at a time and
   register it through the host API with its existing type code. Pass when the goldens are
   byte-identical, the corpus and its costs are unchanged, and `mise run bench:diff` shows no
   regression. `uuid` is the built-in nearest to a host type, and is named on about 160 lines of
   the Rust core, 360 of Go and 330 of TypeScript. If it cannot be done cleanly, the model is
   wrong and this doc changes.
4. **Custom equality, order and key; non-comparable types** (§5).
5. **Typmods, categories, unification and coercion** (§8), in two parts: 5a categories,
   unification and coercion (no format change, §13.4); 5b typmods (a format bump).
6. **Lane kernels and host aggregates** (§7.4, §7.5).
7. **Further built-in types through the registry**, in order of distance: `bytea`; the integers
   and temporal types; `bool` (the class claimable by a host first, §14 item 5, then its bit
   region, §14 item 9); floats; `text`/`varchar`/`bpchar`; `decimal` (with the class chosen by
   typmod, §14 item 11) and `interval`; `json`, `jsonb` and `jsonpath`. Each is its own
   benchmark-gated change.
8. **Names are type identity: a per-file type directory** (§14 item 13; a format bump). After
   step 7, so every built-in scalar type is preloaded and the directory holds one kind of entry.
   Host types become admitted on an attached database's table in the same change (§14 item 14).
9. **Casts through the registry** (§14 item 12; no format change). May land any time after step
   7a; it does not depend on step 8.

SIMD kernels are per-core performance work that can start any time after step 1 and block
nothing.

### 13.1 Step 3a: host types follow the built-in conventions

An inventory for step 3 (2026-12-06) found that a host type of class `bytes(16)` and `uuid`
differed observably in about a dozen places. Step 3 would have had to keep `uuid` on its own arms
there, so the host path is unified with the built-in conventions first, in all three cores (a
decision change for host types; the built-in corpus does not move, the host-type corpus does).
Each rule is the one jed's built-in types already follow, most of them recorded divergences from
PostgreSQL in the corpus ledger:

1. **A comparison with another type** (every comparison form host-types.md §3 lists, after any
   implicit cast) has no operator, PostgreSQL's `42883` *operator does not exist*, jed's
   cross-family comparison rule ([types.md](types.md) §4; [error-fields.md](error-fields.md)
   §10.2), at the place in the check order where the island families (`bytea`, `uuid`) report
   theirs.
2. **Casts.** A cast to a host type from a type with neither an I/O cast nor a registered one is
   `42804` *cannot cast X to NAME*, and a cast from a host type to such a type is `0A000`
   *casting from NAME is not supported yet*, as for `bytea` and `uuid`. Both were `42846`.
3. **A type modifier** on a host type is `0A000` *a type modifier is not supported for type
   NAME*, as on every built-in type without one. It was `42601`.
4. **A constant** renders in `EXPLAIN` as its quoted output, as an enum, `bytea` or `uuid`
   constant does. It rendered as `'OUTPUT'::name`.
5. **A constant `DEFAULT`** on a host column is a constant default, stored as the value's bytes in
   the column entry as a built-in scalar's is, and costs what a built-in constant default costs. It
   was stored and evaluated as expression text. A format change, folded into the unreleased v68.
6. **Storing a value of another type** into a host column is `42804` *cannot store a T value in
   NAME column c*, the built-in wording.
7. **A host-to-text cast cannot raise** (the output cannot fail, host-types.md §2), so it is
   trap-free for the planner's safe-conjunct rules, as `uuid → text` is.
8. **Partial-index implication** proves over host constants as over built-in ones: equality, and
   order by the class's order.
9. **Hypothetical-set aggregates** (`rank(…) WITHIN GROUP`) take host-typed arguments.
10. **`EXCLUDE … WITH =`** over a host column without its own GiST opclass takes the scalar `=`
    opclass of its class, as over the built-in type of that class. `EXCLUDE` with a host operator
    stays `0A000`.
11. **GIN over a host-typed array** (`array_ops`): the element terms are the class's keys, as for
    the built-in type of the class.

What stays host-only: a host-registered type was still refused on an attached database's table,
because it can be missing on reopen (§12 item 3) — until step 8 (§13.8 item 8) — and its input error, when the input returns no
jed error, is `22P02` *invalid input syntax for type NAME: "TEXT"*.

### 13.2 Step 3: preloaded host types

Step 3 decides what "preloaded" means; step 7 reuses it for every further type.

1. **Registration.** Every environment starts with jed's preloaded types, registered by the
   engine through the same host-type path a host uses, before any host registration: today
   `uuid`, class `bytes(16)`. Its input and output are the existing `uuid_in`/`uuid_out` rules;
   its input returns its own jed errors (`22P02`, the existing text). A preloaded type is not host
   code: it is held to the corpus like any jed type and is pure and metered (§12 item 3).
   *Since builtin-registration.md step 5b (2026-12-09)* the
   path is literally `RegisterType`: each preloaded type names its type codec, its input, output
   and typmod packing (`spec/functions/kernels.toml` `[[codec]]`, host-types.md §2).
2. **It is still a built-in name.** Registering a host type or a host cast over `uuid` answers as
   for any built-in type (`42501`; a cast between two built-in types, builtin-registration.md D1), and `CREATE TYPE`,
   `DROP TYPE` and `ALTER TYPE` of it answer as for a built-in type, not as for a
   host-registered one (host-types.md §2).
3. **Persistence.** A preloaded type keeps its stable type code (`uuid` = 8) wherever a type is
   persisted, with no code-25 descriptor; the code implies the class and width. No format change:
   the goldens stay byte-identical. (Step 8 replaced the code with a type directory entry, §13.8.)
4. **Availability.** A preloaded type cannot be missing on reopen, so it is admitted on an
   attached database's table, as a built-in type is. (From step 8 a file's preloaded entry that does
   not match the running jed is unavailable as a host type's is, §13.8 item 7.)
5. **Functions, operators and casts.** The catalog rows over the `uuid` family (the comparisons,
   `uuid_extract_version`, `uuid_extract_timestamp`, `uuidv4`/`gen_random_uuid`, `uuidv7`) stay
   engine intrinsics, bound to the preloaded type (§11). Comparisons, hashing and keys are the
   `bytes(16)` class's. `text ⇄ uuid` are the type's I/O casts; `bytea ⇄ uuid` (jed's documented
   divergence) stay intrinsic casts.
6. **The host API keeps its `uuid` forms** as the type's native binding (§6): Go's `ValUUID`
   kind, `UUIDValue` and `uuid.UUID` scan and bind; Rust's and TypeScript's existing `uuid`
   value forms. They are the API layer's mapping to and from the preloaded type, not engine arms.
7. **Pass bar** (§13 step 3): goldens byte-identical, the corpus and its costs unchanged, no
   `bench:diff` regression. Each core may land on its own, Go first.

### 13.3 Step 4: custom keys and non-comparable types

Step 4 decides how much of §4 and §5 a host needs now, taking the combinations a built-in type
already has ([host-types.md §2.3](host-types.md)):

1. **Three kinds, not a free product of properties.** `class` (every property `class`), **custom
   key** (`equality`, `order` and `key` all `custom`: `bpchar`'s shape) and **not comparable**
   (`equality` and `order` `none`: `json`'s). Equality without order, and a custom order over class
   equality, have no built-in precedent and wait for a type that needs them.
2. **The key is the one method.** A custom-key type supplies only `key_encode`; jed derives
   `equal`, `hash` and `compare` from it (`equal` iff keys equal, `compare` is `memcmp` of keys),
   so §5's invariant holds by construction. `equal`, `hash` and `compare` as host methods are a
   later fast path, needed only if deriving them from the key proves slow.
3. **`varbytes` only.** §5's table: the fixed-width classes compare by class and need no hook.
4. **Non-comparability is a type property, one path for every type.** The engine's `json` checks
   become checks of the `equality`/`order` rule (`none`), so `json`, `jsonpath` and a
   non-comparable host type answer through the same code, each with its own name. `json`'s codes
   and messages do not move.
5. **Cost and format.** A custom comparison charges the class's comparison over the bodies; the
   key call is host code (§10's declared per-method rule is a follow-on). The descriptor's bits 0–4
   record the kind (§9, `format_version` 69), and a differing kind makes the type unavailable.

### 13.4 Step 5a: categories, unification and coercion

Step 5 takes the §8 items its title names. The other §8 items are separate designs and stay in
[host-types.md §12](host-types.md): comparison between two types by registration, operators
(prefix symbols, commutators, `=` as a GiST strategy), function signatures and new kinds of
extension. Typmods change the format, so they land on their own as 5b. 5a decides:

1. **Category and preferred are registration data, not stored.** A host type declares PostgreSQL's
   `typcategory` (one printable ASCII character, default `U`) and `typispreferred` (default false)
   ([host-types.md §2.4](host-types.md)). Each built-in type carries PostgreSQL's pair in
   [../types/scalars.toml](../types/scalars.toml). Neither is in the file: they steer resolution,
   and a persisted expression's resolved host signature is checked on reopen as before
   ([extensibility.md §8.1](extensibility.md)).
2. **Built-in resolution does not read them.** [functions.md §9.1](functions.md) declined
   PostgreSQL's preferred-type heuristic for built-in overloads, and that stands, so no built-in
   plan, result or error moves. Categories decide only where a host type takes part: matching
   among host candidates, and unification with a host type among the inputs.
3. **Unknown arguments among host candidates** follow PostgreSQL's `func_select_candidate`: the
   string category wins a position, else the category every candidate shares there, then a
   preferred type ([host-types.md §6.2](host-types.md)). `abbrev('10.0.0.0/8')` selects
   `abbrev(inet)`, as in PostgreSQL. The `42725` divergence step 2 pinned is gone.
4. **Unification is PostgreSQL's `select_common_type`** over the implicit casts, when a host type
   is among the inputs of `CASE`, `COALESCE`, `GREATEST`/`LEAST`, an `ARRAY[…]` constructor, a
   `VALUES` column or a set-operation column ([host-types.md §5.3](host-types.md)). Inputs of
   different categories do not unify. With no host type among them, jed's built-in rule
   ([types.md](types.md)) is unchanged — except for a bare string literal, decided as a
   follow-on (2026-12-08): it takes no part in choosing the common type at any of these sites and
   is read as that type when the type is string-native (category `U`, `D`, `T`), an enum, an array
   or a range, as step 1 of host-types.md §5.3 reads it for a host type, so `ARRAY['…'::uuid, '…']`
   answers as `ARRAY['…'::inet, '…']` does. Numbers and `boolean` stay strict (types.md §5).
5. **A host value reaches a built-in function's slot** through a registered implicit cast, at
   cost 10, the cost §6.2 gives the same conversion into a host slot
   ([arg-coercion.md §4.2](arg-coercion.md)). Built-in operators do not take it: operators are
   their own design (above).

### 13.5 Step 5b: typmods

Step 5b gives a host type PostgreSQL's type modifier ([host-types.md §2.5](host-types.md)):

1. **A typmod is PostgreSQL's `int32`, not a byte string.** §9 first sketched `u16 len ‖ bytes`.
   PostgreSQL's `typmod_in` returns a non-negative `int32` (`-1` is "none"), every built-in
   modifier fits one (`numeric(p,s)` packs both), and an integer keeps typmod equality and
   PostgreSQL's `select_common_typmod` trivial. The descriptor carries it as a big-endian `i32`
   after the flags byte, when bit 5 is set.
2. **Three methods, registered together.** `typmod_in` (the modifier list → typmod), `typmod_out`
   (typmod → the text after the name, `(3)`) and `typmod_apply` (value, typmod, explicit → value or
   error). PostgreSQL splits the last into a self-cast (the length-coercion function); jed takes it
   with the other two, because a typmod a type cannot apply is never useful.
3. **Modifiers are integer constants**, as every built-in type's are, passed to `typmod_in` as
   64-bit integers; the host validates them.
4. **Applied where PostgreSQL applies its length coercion**: an assignment to a column, composite
   field, domain base or array element declared with a typmod (`explicit` false), and an explicit
   cast or typed literal naming one (`explicit` true). Comparison, unification and function
   matching ignore typmods, as in PostgreSQL.
5. **Every class may take a typmod.** `typmod_apply` takes and returns the value in its class's host
   form (the body, or an `i64` for an integer class), as `input` does.

### 13.6 Step 6: lane kernels and host aggregates

Step 6 is in two parts, as step 5 was: 6a lane kernels (§7.4), 6b host aggregates (§7.5).

Step 6a takes these decisions ([extensibility.md §4.2.1](extensibility.md) *Lane kernels*):

1. **A lane kernel is a batch kernel with typed columns.** It takes no new eligibility, prefetch or
   replay rule, so rows, cost and errors are identical to the other shapes by the argument §4.2.1
   already makes. Which sites hand it more than one row is §4.2.1's list.
2. **Lanes carry the class's value, not the stored body.** An `int64` lane is the integers, not the
   sign-flipped big-endian bodies; a core that later views stored regions directly does the byte
   swap itself (§7.2).
3. **Every class with a constant width, and `varbytes`.** `bool`, the integer and float classes,
   `bytes(n)` and `varbytes` have lane forms. `interval`, `decimal` and `jsonb` have none yet:
   registration refuses a lane kernel over one (`22023`), and a host keeps the batch kernel for it.
4. **Failure names its row.** The batch kernel's prefix is the count of results it appended; a lane
   kernel fills a preallocated output, so its error carries the row instead. The meaning is the
   same.
5. **The output lane types the result.** The kind check a boxed result needs is moot for a typed
   lane; a host type's results still take its class check.

Step 6b takes these ([extensibility.md §4.2.3](extensibility.md)):

1. **PostgreSQL's `CREATE AGGREGATE` with a strict transition function.** A state type, an optional
   initial state, a step and an optional final, folded by PostgreSQL's NULL rules. Non-strict steps
   and polymorphic arguments wait for a host that needs them.
2. **The state is a SQL value.** A host-language object would be faster to fold but cannot be
   measured or spilled: grouped aggregation packs every accumulator into a state tuple
   ([memory.md §6.6](memory.md)), and a SQL value takes that path unchanged.
3. **`merge` is deferred.** §7.5's shape needs it for a striped fold or a parallel plan; neither
   exists, so a registered `merge` would be untested. The step's split-invariance promise is what
   keeps room for both.
4. **One row per step call in this step.** The lane step is the API §7.5 asks for; the engine
   passes runs of one row everywhere, as the batch kernel did when it landed. Multi-row runs at
   the aggregate-operand sites are a follow-on and change nothing observable.
5. **Aggregate names do not overlap other functions'.** Every core decides whether a call is an
   aggregate from its name before resolving it; keeping that syntactic costs the host API the
   overlap PostgreSQL allows, and costs SQL nothing. A host aggregate may take only a fresh name or
   a built-in plain aggregate's.

### 13.7 Step 7: further built-in types through the registry

Each type in step 7 becomes a preloaded type under §13.2's rules. This section records only what
is particular to each one. Each type is its own change and may land one core at a time, Go first.
Its pass bar is §13.2 item 7 (byte-identical goldens, an unchanged corpus and costs) plus the
speed bar of 2026-12-06: no large loss on the type's own benchmark lanes or on the built-in suite.
A smaller incidental cost is recorded with the step's numbers and fixed later.

**7a. `bytea`** (decided 2026-12-07).

1. **Registration.** `bytea` is the second preloaded type, class `varbytes`, entered after `uuid`.
   Its input and output are `byteain` and `byteaout` ([types.md §13](types.md)): hex or escape
   input with the existing `22P02` texts, and lowercase hex output. It persists as stable type
   code `7`.
2. **The class is already `bytea`'s bytes.** A `varbytes` host type already stores, keys and
   charges as `bytea` (host-types.md §1, §8, §10). The value codec, the dictionary region, large
   values, the `bytea-terminated-escape` key, the GIN element terms, statistics and the
   `varlen_compare` charges are therefore the class's, and none of them changes. There is no format
   change.
3. **What stays intrinsic** (§13.2 item 5). Every catalog row over the `bytea` family stays an
   engine intrinsic bound to the type: the comparisons; the binary-string functions and operators
   (`||`, `length`, `substr`, `overlay`, `position`, the trims, `get_byte`/`set_byte`, the bit
   functions and the digests, [string-functions.md §4](string-functions.md)); `encode`, `decode`,
   `convert_to` and `convert_from`; `string_agg(bytea, bytea)`; and every other row that takes or
   returns `bytea`. Two pairs of casts stay as they are. `text ⇄ bytea` are the type's I/O casts.
   `uuid ⇄ bytea` stay intrinsic casts between two preloaded types. The rule that a bare string
   literal argument is read as `bytea` input where no text overload applies
   ([functions.md §9.1](functions.md)) is a resolution rule and does not change.
4. **`bytea` is still not a host type of its class.** A host `varbytes` type compared with or
   referencing `bytea` stays `42804` (host-types.md §3, §4), as two built-in types of one class
   (`text`, `bytea`) do. The rules §13.1 gives host types apply to host-registered types only, so
   none of them moves `bytea`. In particular, a `bytea` constant is still not a prover constant
   (indexes.md §9.1 lists the families, and `bytea` is not one; §13.1 item 8 is for registered
   types). An operator with a `bytea` (or `uuid`) operand resolves built-in first, as any built-in
   type's does ([extensibility.md §4.2.2](extensibility.md)).
5. **The UTF-8 check on a lane result is a property of the result type.** The check applies to
   the types whose output is text that must be UTF-8: `text`, `varchar`, `bpchar`, `json` and
   `jsonpath` ([extensibility.md §4.2.1](extensibility.md)). A test that reads "varbytes, but not
   `bytea` and not a host type" becomes that test.
6. **The host API keeps its `bytea` forms** as the type's native binding (§13.2 item 6): Go's
   `ValBytea` kind, `ByteaValue` and `[]byte`, Rust's `Value::Bytea`, and TypeScript's
   `Uint8Array`. A core may keep an inline value form for the type, as Rust keeps `uuid`'s, as long
   as the type-level machinery is the host path.
7. **A bare string literal beside a `bytea` takes the `bytea` type** in `COALESCE`, `GREATEST`,
   `LEAST` and `CASE`, as step 3 decided for `uuid` and as PostgreSQL does (it was `42804` *types
   must be compatible*). A `CASE` whose first typed arm is `bytea` and that also has a `uuid` arm and a
   literal is then `42804` at type resolution, as in PostgreSQL, before the literal is read (it was
   the literal's `22P02`). With the `uuid` arm first, the literal is still read as a `uuid` first
   (`22P02`), as before; PostgreSQL resolves the types first in either order (`42846`), a gap shared
   with `uuid` and enums, not this step's. A GiST index or `EXCLUDE … WITH =` over `bytea` stays
   `0A000` *not supported yet* (gist.md §6), as for the built-in type it was. An
   `ARRAY[…]` mixing `uuid` and `bytea` stays `42804`; `ARRAY['\x01'::bytea, '\xff']` assigned to a
   `bytea[]` column stays a `bytea[]`; and an equijoin on `bytea[]` keys stays a hash join.
   `types/bytea_preloaded.test` pins these, oracle-checked. (A standalone `ARRAY['\x01'::bytea,
   '\xff']` with no column to type it is `42804`, as before and as for `uuid`: a known gap from
   PostgreSQL, not this step's.)
8. **Benchmarks.** The `bytea_*` lanes of [benchmarks.md](benchmarks.md) (point lookup and range
   on a `bytea` primary key, top-k, `GROUP BY`, hash join, the binary-string functions and hex
   output) join `varscan_bytea_eq` and `gin_bytea_contains`.

**7b. The integers: `i16`, `i32`, `i64`** (decided 2026-12-07). The temporal types of the same
classes follow as 7c, a separate change, so each is measured alone.

1. **Registration.** `i16`, `i32` and `i64` are the third to fifth preloaded types, entered in
   that order after `bytea`, of classes `int16`, `int32` and `int64`. Their input and output are
   `int2in`/`int4in`/`int8in` and `int2out`/`int4out`/`int8out`: the existing text input, with its
   `22P02` and `22003` texts ([types.md §5](types.md)), and the decimal digits. They persist as
   stable type codes `1`, `2` and `3`; their category is `N`, not preferred (host-types.md §2.4).
2. **The class is already the integers' bytes.** An integer-class host type already stores, keys,
   charges and takes the base-plus-offset regions, the packed array region, the integer `GROUP BY`
   lane, histogram interpolation and the elided primary-key column as the built-in integer of its
   width (step 2, §3). None of them changes, and there is no format change.
3. **The engine holds them by role** (§12 item 1). The untyped integer constant and its context
   rules ([types.md §6](types.md)), `LIMIT` and `OFFSET`, array subscripts and bounds, the results
   of `count`, `row_number`, `rank`, `array_length` and the other built-ins that return an integer,
   and `generate_series` over integers name the preloaded entries; no host type can stand in for
   one.
4. **What stays intrinsic** (§13.2 item 5). The arithmetic with its overflow trap
   ([types.md §3](types.md)); comparison and promotion across the three widths and with `decimal`
   and the floats (§4), the numeric unification that rests on them, and the literal adaptation of
   §6; every cast among the integers, `decimal`, the floats, `boolean`, `text` and the other types
   it reaches today; and every catalog row that takes or returns an integer, the aggregates
   included. Comparisons, hashing and keys are the class's.
5. **An integer is still not a host type of its class.** An `int64`-class host type compared with
   `i64`, stored into an `i64` column, or referencing one stays as today (`42804`, unless a
   registered cast reconciles them, host-types.md §3 and §5.2). A host integer-class type takes
   no part in the integer promotion or the literal rules of [types.md §6](types.md).
6. **Values keep their inline forms in every core**, and the host API keeps its integer forms
   (§13.2 item 6): Go's `ValInt` and `IntValue`, Rust's `Value::I16`/`I32`/`I64`, TypeScript's
   `number` and `bigint`. The type-level machinery (resolved type, catalog binding, class tests) is
   the host path; a value never becomes a host value and is never boxed per row. A test that reads
   a preloaded type's identity reads the entry's own type, never its class's carrier (`date` and
   `i32` share `int32`; `i64`, `time`, `timestamp` and `timestamptz` share `int64`). The integers'
   entries are therefore type-level only, the one exception to item 1 of §13.2: they answer the
   registry's name, class, category and persistence questions, and no engine path calls their input
   or output, which stay the intrinsic integer casts. No observable changes; what the step buys is that
   every built-in name is a registry entry, ready for the type directory of step 8.
7. **Benchmarks.** Integers are on nearly every lane, so the gate is the whole built-in suite,
   not a set of new lanes.

**7c. The temporal types: `date`, `time`, `timestamp`, `timestamptz`** (decided 2026-12-07). The
same kind of change as 7b, and every rule of 7b applies with these particulars:

1. **Registration.** The sixth to ninth preloaded types, entered in this order after `i64`:
   `date` (class `int32`, code `16`), `time` (`int64`, code `24`), `timestamp` (`int64`, code `9`)
   and `timestamptz` (`int64`, code `10`), each with its scalars.toml category and preferred flag
   (`D`; `timestamptz` the preferred one). Their input and output are `date_in`/`date_out`,
   `time_in`/`time_out`, `timestamp_in`/`timestamp_out` and `timestamptz_in`/`timestamptz_out`:
   the existing literal parsing and canonical rendering ([date.md](date.md) §2–§3,
   [time.md](time.md) §2–§3, [timestamp.md](timestamp.md) §3–§4), with their `22007` and `22008`
   texts (no temporal input answers `22P02`). Their names include the aliases (`time without time zone`, `timestamp without time
   zone`, `timestamp with time zone`). As the entries are type-level only (item 4), the I/O they
   record is the zone-free and clock-free one: `timestamptz_in` reads an offset-less input as UTC
   and `timestamptz_out` renders the canonical `+00` form (timestamp.md §4), and none of the four
   reads `now`, `today` or the other clock-relative specials. The session-zone input and rendering
   ([timezones.md](timezones.md) §9.3, §9.5) and the specials stay the intrinsic casts (item 3).
2. **Identity is the type's, never the class carrier's.** `date` is not `i32`, and `time`,
   `timestamp`, `timestamptz` and `i64` are four types of one class (7b item 6). A test that reads
   which temporal type a value or column is reads the entry's own type.
3. **What stays intrinsic.** The calendar arithmetic and its range traps
   ([timestamp.md §2](timestamp.md)); the precision typmods `time(p)`, `timestamp(p)` and
   `timestamptz(p)` (types.md §16) and their rounding; the clock-relative literals and functions
   (`now()`, `CURRENT_DATE`, `'today'`, …), which read the host-injected clock; every cast among
   the temporal types and with `text`, the integers and `interval`; the time-zone rules
   ([timezones.md](timezones.md)), including the rendering of `timestamptz`, which follows the
   session zone (§9.5) and so stays a stable intrinsic, not an immutable output; the range types
   `daterange`, `tsrange` and `tstzrange`; and every catalog row over the family.
4. **Values keep their inline forms** (Go `ValDate`, `ValTimestamp` and their kinds, Rust's and
   TypeScript's temporal value forms) and the host API keeps its native bindings. As for the
   integers, the entries are type-level only.
5. **Not a host type of its class.** An `int64`-class host type compared with `timestamp`, stored
   into a `date` column or referencing one stays `42804`, as against `i64`.
6. **Benchmarks.** The `time_*`, `date_*` and `timestamp*` lanes and the whole reduced suite.

**7d. `boolean`, and the `bool` class for host types** (decided 2026-12-07; format v71).

1. **A host may claim `bool`.** `layout_classes.toml`'s `bool` row becomes `host = true`, so a
   descriptor naming class `1` is admitted from v71 (it is `XX001` before). The class gives what it
   gives `boolean` (§3): the one-byte body `0x00`/`0x01` with no presence-tag change, false <
   true, the body as its key, the fixed leaf slot, the elided primary-key column, the scalar `=`
   GiST opclass and `EXCLUDE … WITH =` (a constant key width), equality on stored bytes, and the
   `bool` lane (§7.1).
2. **Registration and values**, as for an integer class (host-types.md §2.1, §3): the input takes
   text to a boolean and the output a boolean to text; the lane value is Go `bool`, Rust `bool`,
   TypeScript `boolean`; a value is built from a boolean (Go `HostBoolValue(name, v)` and
   `t.BoolValue(v)`, read with `v.HostBool()`; Rust `Value::host_bool`, `h.bool_value(v)`,
   `as_host_bool()`; TS `hostBoolValue(name, v)`, `.bool`). A value built as bytes or as an integer
   for a `bool` type, or as a boolean for any other class, is `22000` *a value of host type NAME
   must be built from a boolean* (and the existing texts the other way). A `bool` type takes no
   typmod: registering one with a typmod hook is `22023`. It takes no custom equality, order or
   key (§13.3: `varbytes` only).
3. **It is not `boolean`.** `WHERE`, `HAVING`, `ON`, `CHECK`, `CASE WHEN`, `FILTER`,
   `AND`/`OR`/`NOT` and the other places that need a boolean hold the built-in type by role (§12
   item 1): a `bool`-class host value there answers as any non-boolean operand does there today
   (`42804`, the existing text). No registered cast applies there, for this class or any other:
   host-types.md §5.2's implicit casts reconcile comparisons and function and operator arguments
   only, so a type with a cast to `boolean` is converted explicitly (`f::boolean`) or by a
   function. PostgreSQL's `coerce_to_boolean` would apply an assignment or implicit cast there; that
   is a follow-on for every host type (host-types.md §12). Compared with `boolean` it is `42883`
   unless a registered implicit cast reconciles them (§5.2), as an integer-class type is against
   `i64`; stored into a `boolean` column or referencing one it is `42804` unless an assignment cast
   stores it (§5.2), and a foreign key between them is `42804`.
4. **`boolean` is the tenth preloaded type**, after `timestamptz`: class `bool`, code `5`, category
   `B` preferred (scalars.toml), input `boolin` and output `boolout` (the existing literal forms
   and `t`/`f` rendering, [types.md §9](types.md)); type-level only, like the integers (7b item 6).
   Three-valued logic, the connectives and every cast and catalog row stay intrinsic.
5. **The test extension** (host-types.md §11.1) gains a `bool`-class type and a function over it,
   so the corpus drives the class end to end on every core.

**7e. One bit per `bool` value: the bit region** (decided 2026-12-07, §14 item 9; format v72).

1. **Region kind 7** for a column of class `bool` (`boolean`, every `bool`-class host type, and a
   domain over either; never an array): the null bitmap of kind 0, then a **value bitmap** of
   `ceil(N/8)` bytes, **MSB-first** as the null bitmap is (record `i`'s bit is `0x80 >> (i mod 8)`
   of byte `i / 8`; a set bit is `true`); a NULL's value bit is zero, and the padding bits of the
   value bitmap's last byte are zero (the null bitmap's are not read, as in kind 0). Any other bit pattern
   is `XX001`.
2. **When it is taken.** Kind 0 for a `bool` column is `ceil(N/8) + N` bytes after the kind byte;
   kind 7 is `2·ceil(N/8)`. As for every kind, a region takes kind 7 exactly when it is smaller:
   ```
   saving = N − ceil(N/8)          when positive, else 0
   ```
   so every `bool` region of two or more records is kind 7. The region's size is nondecreasing as
   records are added (*Fan-out*). An elided `bool` key column stays an empty region.
3. **The leaf's size gains the saving**, so split points move: every file with a `bool` column of
   two or more rows per leaf changes bytes. Goldens are regenerated in all cores at once, and the
   integrity check re-derives the choice (`leaf_not_canonical`).
4. **Readers decode a bit** where they read a byte today (`row_at`, the column scan, the
   stored-bytes equality predicate, rewriting a leaf from its page). A `bool` lane may be built
   from the bitmap; a bitmap form of the lane in the host API stays a later change (§14 item 9).
   `bool[]` keeps its plain array region (a packed bool array is a follow-on).

**7f. The floats: `f32`, `f64`** (decided 2026-12-07; no format change). The same kind of change
as 7b, and every rule of 7b applies with these particulars:

1. **Registration.** The eleventh and twelfth preloaded types, after `boolean`: `f32` (class
   `float32`, code `13`, aliases `real`, `float4`) and `f64` (class `float64`, code `12`, aliases
   `double precision`, `float`, `float8`), category `N`, `f64` the preferred one (scalars.toml).
   Their input and output are `float4in`/`float4out` and `float8in`/`float8out`: the existing
   literal parsing and shortest round-trip rendering ([float.md](float.md) §4, §9), with their
   existing error texts.
2. **What stays intrinsic.** The correctly-rounded arithmetic (§5), the strict casts and the
   promotion tower with the integers and `decimal` (§2, §6), the scan-order `SUM`/`AVG` fold (§7,
   §14 item 3 here), the exact and transcendental function sets (§8), the `R` rendering tag and the
   JSON and `to_char` renderings (§9), and every catalog row over the family. The class gives what
   it gives today: PostgreSQL's total order, `-0 = +0`, one NaN, and the canonicalized key
   (encoding.md §2.8).
3. **Values keep their inline forms** and the host API its native bindings; the entries are
   type-level only (7b item 6). `f32` is never `f64`'s carrier, nor the other way.
4. **Not yet a host class.** `float32` and `float64` stay `host = false` (§14 item 5: they open
   when a host type needs one). A host type compared with or stored into a float stays `42804`.
   *Superseded 2026-12-11 (§14 item 5, builtin-registration.md §7 step 6c item 6d, built in every core):*
   both classes are `host = true`; a host type of either is still not `f32` or `f64`.
5. **Benchmarks.** `json_float_render` and the two `any_array_f32_on_f64_pk` lanes join the reduced
   suite, with the whole suite as the gate.

**7g. The string types: `text` (with `varchar`) and `bpchar`** (decided 2026-12-07; no format
change). The same kind of change as 7b; every rule of 7b applies, with these particulars:

1. **Registration.** The thirteenth and fourteenth preloaded types, after `f64`: `text` (class
   `varbytes`, code `4`, aliases `varchar`, `character varying`, `string`; category `S`, preferred)
   and `bpchar` (class `varbytes`, code `23`, the `char(n)`/`character(n)` spellings of
   [bpchar.md §1](bpchar.md); category `S`, not preferred). `varchar(n)` is `text` with a length
   typmod ([types.md §15](types.md)), not a type of its own, so it has no entry. Their input and
   output are `textin`/`textout` and `bpcharin`/`bpcharout`: the UTF-8 check (`22021`) and the text
   itself. `bpchar`'s padding rules belong to its length typmod (item 3), so the type-level input
   of an unbounded `bpchar` keeps the text as written, as PostgreSQL's `bpcharin` does at typmod
   `-1`.
2. **Held by role** (§12 item 1). An untyped string literal, the I/O casts every host type has
   (host-types.md §5.1, `text ⇄ H`), `||` with text, `concat`, `format`, `to_char`, the text
   rendering of every value, and every built-in that returns text name the `text` entry; no host
   type can stand in for it. A host type of category `S` (the test extension's `label`) is still
   not `text`: comparing it with a string type is `42883` (no operator), storing it into one
   `42804`, and it reaches text
   only through a cast (its explicit I/O cast or a registered one) or as the non-text operand of
   `||`, which renders it by its output as for any non-array type.
3. **What stays intrinsic.** Collation: a `text` comparison orders by the column's or the
   expression's collation ([types.md §11](types.md), [collation.md](collation.md)), not by the
   class's byte order, which it equals only under `C`. `bpchar`'s key strips trailing spaces
   (bpchar.md §4) and its typmod pads on assignment and cuts on an explicit cast (§3). Both would be
   a custom order or key if these were host types (§13.3); for the preloaded entries they stay the
   engine's. The `varchar(n)` length check; `LIKE`, `ILIKE`, `SIMILAR TO` and the regular
   expressions; every string function and operator; the string-literal resolution rules of
   [functions.md §9.1](functions.md); and every catalog row over the families stay as they are.
4. **What the class already gives** is unchanged: the inline-plain tag `0x05`, the dictionary
   region, large values (compression, overflow), the terminated-escape key, statistics and the
   `varlen_compare` charges.
5. **Values keep their inline forms** (Go `ValText`, Rust `Value::Text`, TypeScript `string`) and
   the host API its native bindings; the entries are type-level only. `text` is never `bpchar`,
   `bytea` or `json`, all of class `varbytes`.
6. **Benchmarks.** The `text_*`, `varscan_text_max` and `regex_group_predicate` lanes already in the
   reduced suite, and the whole suite as the gate.

**7h. `decimal` and `interval`** (decided 2026-12-07; no format change). The same kind of change as
7b; every rule of 7b applies, with these particulars:

1. **Registration.** The fifteenth and sixteenth preloaded types, after `bpchar`: `decimal` (class
   `decimal`, code `6`, aliases `numeric`, `dec`; category `N`, not preferred) and `interval` (class
   `interval`, code `11`; category `T`, preferred). Their input and output are
   `numeric_in`/`numeric_out` ([decimal.md](decimal.md) §6: the existing literal parsing with its
   `22P02` texts, and rendering at the value's display scale) and `interval_in`/`interval_out`
   ([interval.md](interval.md) §3, §4: the PostgreSQL input subset with its `22007`/`22008` texts,
   `22008` standing for PostgreSQL's `22015` as interval.md §3.4 ledgers, and
   `IntervalStyle = postgres`). The type-level input takes no typmod: a qualifier or a
   precision is the typmod's (item 3).
2. **`decimal`'s stored width follows its typmod** (§14 item 11, its first user). The entry
   carries its rule from typmod to stored width, and the cores read it where they choose a column's
   slot today: a table column of `numeric(p,s)` takes a 2-byte slot for `p ≤ 4`, 4 for `p ≤ 9`, 8
   for `p ≤ 18` and 16 for `p ≤ 38`; a wider precision, an unconstrained `numeric`, and every use
   [decimal.md](decimal.md) §6a lists outside a table column keep the variable-width codec. The rule
   is the existing one: the class stays `decimal` at every width (§14 item 10), and no byte, key,
   cost or statistic changes. Opening the rule to host types is 7i.
3. **What stays intrinsic.** For `decimal`: exact arithmetic and PostgreSQL's result scales,
   rounding, the `numeric(p,s)` typmod (its packing, coercion and `22003`), the transcendentals, the
   promotion tower with the integers and the floats, every cast, `in_range`, `SUM`/`AVG`, and the
   `decimal_work` charges ([decimal.md](decimal.md)). For `interval`: the field qualifiers and
   precision typmod (interval.md §6.1), arithmetic with the temporal types and the numbers,
   `justify_*`, `EXTRACT`/`date_part`, and the span comparison, under which `'1 day'` equals
   `'24 hours'` (§2). Every catalog row over either family stays as it is.
4. **What the class already gives** is unchanged: for `decimal`, the `decimal-order-preserving`
   key, histogram interpolation and the base-plus-offset regions for the 2-, 4- and 8-byte slots;
   for `interval`, the 16-byte fixed leaf slot, the 128-bit span key, top-k heap admission, the
   fixed-width key peel and the scalar `=` GiST opclass (§3).
5. **Values keep their inline forms** (Go `ValDecimal` and `ValInterval`, Rust `Value::Decimal` and
   `Value::Interval`, TypeScript's decimal and interval values) and the host API its native
   bindings; the entries are type-level only. `decimal` and `interval` stay `host = false` (§14
   item 5): a host type compared with or stored into either stays `42804`. *Superseded 2026-12-11
   (§14 item 5, built in every core):* both classes are `host = true`; a host type of either is still not
   `decimal` or `interval`.
6. **Benchmarks.** The five `decimal_*` lanes already in the reduced suite; `decimal_sum_scan`,
   `decimal_filter_scan`, `decimal_wide_sum_scan` and `interval_set_pk` join it. The whole suite is
   the gate.

**7i. A host type's class follows its typmod** (decided 2026-12-07, §14 item 11; format v73). 7h put
`decimal`'s rule on its entry; 7i opens the rule to host types, within one value form.

1. **Registration.** A type that registers a typmod (host-types.md §2.5) may also register a
   **class rule**: a pure function from a typmod to a class (Go `.WithClassRule(rule)`, Rust
   `.with_class_rule(rule)`, TS `typmod.classOf`). The registered class is the class of every use
   without a typmod. A class rule without a typmod, on a type with a custom key or that is not
   comparable (host-types.md §2.3), or on a type with its own GiST opclass (§7) is `22023` at
   registration.
2. **One value form.** The rule may name only classes whose host form is the registered class's
   (host-types.md §2.1): `int16`, `int32` or `int64` for an integer type (an `i64`), and
   `bytes(n)` or `varbytes` for a bytes type (the body). A rule that returns another class (`bool`,
   a class no host may claim, `bytes(n)` outside `1 … 255`) is `22023` *class rule for type NAME
   returned class C* when the typmod is resolved, as `typmod_in`'s errors are. Every use of the type
   therefore holds one form in memory, and nothing converts a value between uses.
3. **Each persisted use takes its typmod's class.** A column, composite field, array element and
   domain base declared `H(3)` take `rule(3)` for every byte rule of host-types.md §8: the value codec
   body, the leaf slot and regions, the key image (and so the elided primary-key column), large
   values, the GIN element terms and the statistics. The descriptor's existing class byte records it,
   so there is no new field. Unlike `decimal`'s rule (7h item 2), the rule applies to every persisted
   use, not only to table columns: a host type has no self-describing codec to fall back on. A
   column's non-`NULL` constant default is the one exception to §13.1 item 5: it persists as
   expression text, because the converted value is applied to the typmod only per row (host-types.md
   §2.5) and so need not fit the use's class.
4. **Values stay the type's.** Equality, order and hash in memory, every comparison, join, sort,
   `GROUP BY`, `DISTINCT` and set operation, the lane form, the memory charge and the comparison
   charges are the **registered** class's, so a value means the same in every use. This holds
   because one form family has one order: the integers' numeric order at every width, and bytewise
   order for `bytes(n)` and `varbytes`.
5. **A value must fit its use's class.** `typmod_apply`'s result is checked against the use's class
   with host-types.md §2.1's errors (`22003` outside an integer class's range, `22000` for a
   `bytes(n)` body of another width), as for any class. A store into a use with a typmod always
   calls `typmod_apply` first (§2.5), so a value of another typmod reaches the class check only
   after the host has coerced it.
6. **An index probe from another use.** A probe value (a constant, a parameter, an outer row) is
   encoded into the indexed use's key class. If that class cannot hold it, an equality probe matches
   nothing and a range bound moves to the nearest bound the class can hold. For an integer class, a
   lower bound below the class's range or an upper bound above it is dropped, and a lower bound above
   it or an upper bound below it matches nothing. For `bytes(n)`, a bound `b` of another length moves
   whether it was inclusive or not: a lower bound shorter than `n` becomes `b ‖ 0x00…` inclusive and a
   longer one `b[:n]` exclusive; an upper bound shorter than `n` becomes `b ‖ 0x00…` exclusive and a
   longer one `b[:n]` inclusive. Each moved bound keeps exactly the rows the value comparison keeps.
   The rule covers every probe that keys a value into the use's class: a primary-key or B-tree
   bound, an `IN` list's points, a GIN element, the scalar `=` GiST opclass and a foreign-key check.
   The plan, its estimate and its planned cost are those of an index probe of that column, as for a
   value that fits; at run time a probe that matches nothing reads nothing, as a `NULL` probe does.
7. **Format v73.** A host type's descriptor may record, at a use with a typmod, the class its rule
   names, which may differ from the registered class. On reopen the type is available when, for every
   use, the recorded class is `rule(typmod)` (or the registered class at a use without one);
   otherwise it is unavailable (host-types.md §9), as a changed class is today. No byte layout
   changes: v73 changes only what a valid descriptor may say, so every golden changes by its version
   byte and the meta CRC, and one new golden pins a class-rule column.
8. **The test extension.** `layouts` gains two types with class rules:
   - `tag(n)`, a bytes type of class `varbytes` whose rule gives `bytes(n)`. Its `typmod_apply`
     pads with spaces to `n`, and cuts when explicit or else raises `22001`, as `char(n)`.
   - `scaled(p)`, an integer type of class `int64` whose rule gives `int16` for `p ≤ 4`, `int32`
     for `p ≤ 9` and `int64` otherwise. Its `typmod_apply` raises `22003` when `|v| ≥ 10^p`.

   The corpus file `types/host_class_rule.test` pins their storage (`jed_columns`, a primary key of
   each, indexes probed with values that do not fit), errors and costs.
9. **Benchmarks.** None of the built-in types moves: the reduced suite is the gate, as for every
   step 7 change.

**7j. `json`, `jsonb` and `jsonpath`** (decided 2026-12-07; no format change). The same kind of
change as 7b; every rule of 7b applies, with these particulars. `jsonpath` is not named in §13's
list, but it is the last built-in scalar type, and step 8 needs every one preloaded, so it lands here
with the two document types.

1. **Registration.** The seventeenth to nineteenth preloaded types, after `interval`: `json` (class
   `varbytes`, code `18`, not comparable), `jsonb` (class `jsonb`, code `19`) and `jsonpath` (class
   `varbytes`, code `20`, not comparable), each of category `U`, not preferred. Their input and
   output are `json_in`/`json_out` (well-formedness checked, the text kept verbatim,
   [json.md](json.md) §4, §6.2), `jsonb_in`/`jsonb_out` (the canonicalized node tree and its
   canonical rendering, json.md §2, §6.2) and `jsonpath_in`/`jsonpath_out` (the compiler and the
   canonical render, [jsonpath.md](jsonpath.md) §2, §2.3), with their existing codes and texts
   (json.md §6.3, §6.4; jsonpath.md §8).
2. **`jsonpath` stays not storable, exactly as today.** A table column of type `jsonpath`, however it
   is declared (directly, through a domain over `jsonpath`, by `CREATE TABLE AS`, a materialized
   view or `ADD COLUMN`), stays `0A000` *a jsonpath column is not supported yet*. A `jsonpath`
   composite field, array element or domain base is admitted by its DDL, as today, and persisted by
   code `20` (a type reference from step 8, §13.8); it holds only `NULL`, since assigning a `jsonpath` value to it answers today's error
   (`42804` for an array column, `42846` for a composite field), so no `jsonpath` value reaches the
   value codec. This is a staged limitation the entry records for the one type that has it, not a
   property a host can register: every host type is storable, and the limitation goes when the
   storable `jsonpath` column lands ([TODO.md](../../TODO.md)). **It went at format v75**
   ([jsonpath.md](jsonpath.md) §1): a `jsonpath` column, array, composite field and domain base hold
   values, stored as the path's canonical text, so no preloaded type is unstorable.
3. **Non-comparability is the entry's rule.** `json` and `jsonpath` answer every comparison, key and
   grouping question through the `none` rule of step 4 (§13.3 item 4), as a non-comparable host
   type does, with their own names and today's codes. A gate that still excludes the json types by
   name (the hash-join key, the statistics distribution, the keyable array element, §3) becomes a
   test of the entry's rule or class where that test answers exactly what the name list answers
   today; a gate where it would answer differently keeps the name list and is recorded here.
   Converted: `json`'s and `jsonpath`'s arms of the hash-join key and statistics-distribution gates
   and of the keyable-scalar list (the test of an `equality` of `none`), and the GIN element
   admission, which becomes "the element has an equality". Kept, recorded here: `jsonb`'s arm of
   the same three gates, since `jsonb` has an equality but no hash form, no distribution form and no
   exercised key yet (json.md §5, §6.3); each goes when its form lands. The intrinsic surfaces of
   item 4 (the string-literal and typed-literal inputs, the casts, the GIN `jsonb_ops` gates, the
   value forms and the type codes) still name the json types; they are not gates of this item.
4. **What stays intrinsic** (§13.2 item 5). The operators over the json types (`->`, `->>`, `#>`,
   `#>>`, `@>`, `<@`, `?`, `?|`, `?&`, `||`, `-`, `#-`, `@?`, `@@`), the json and SQL/JSON functions,
   constructors and aggregates, `JSON_TABLE` and the record functions, `to_json` and `to_jsonb` over
   every type, the jsonpath compiler and evaluator, every cast to and from the json types, and the
   GIN `jsonb_ops` terms and jsonpath extraction ([gin.md](gin.md) §2). Every catalog row over the
   three families stays as it is.
5. **What the class already gives** is unchanged. For `json`, class `varbytes`: the inline-plain
   tag, the dictionary region, large values, and the UTF-8 check on a lane result (7a item 5). For
   `jsonb`, its own class: the node-tree codec and the decoder's nesting gate (`XX001`, json.md
   §6.4), the comparator of json.md §5, the authored key ([encoding.md §2.13](encoding.md)), still
   `0A000` as a key, large values, and no lane form (§13.6 item 3). No host may claim `jsonb`
   (host-types.md §2.1).
6. **Values keep their inline forms** in every core and the host API its native bindings (§13.2
   item 6); the entries are type-level only, never on the host path (no value of them is a host
   value), and the class `jsonb` stays `host = false`. `json` and `jsonpath` share `varbytes`, which
   a host may claim, but a host type is not either of them: a host type compared with, stored into
   or referencing one of the three answers as today (`42883` compared with `json` or `jsonpath`,
   which are not comparable; `42804` compared with `jsonb` or stored into a `json` or `jsonb` column).
7. **Benchmarks.** `json_float_render`, `gin_jsonb_contains`, `gin_jsonb_path_match` and
   `gin_jsonb_exists` join the reduced suite; the whole suite is the gate.

After 7j every built-in scalar type is a preloaded entry; the containers (arrays, ranges,
composites), enums and domains are not scalar types and are not entries.

### 13.8 Step 8: a per-file type directory

Step 8 takes §14 items 13 and 14 (decided 2026-12-08; `format_version` 74). These are the details
item 13 leaves open:

1. **The directory is a catalog group.** Group `10` of the catalog tree
   ([../fileformat/format.md](../fileformat/format.md) *Catalog*) holds one **type directory entry**
   per scalar type the catalog references, preloaded or registered. Its key's `name_key` is the
   type's name (a preloaded type's is its `scalars.toml` id: `i64`, `boolean`, `text`, …). Its body
   is the identity the code-25 descriptor carried (§9), less the name and the per-use typmod:
   `u16 component_len ‖ component_id ‖ u32 version ‖ u8 class ‖ class parameter ‖ u8 flags`, then
   the class-rule pairs of item 5 when flags bit 5 is set.
2. **A type's index is its rank.** A reference names a scalar type by its entry's 0-based position
   in the group's key order (ascending bytes of the name). The directory is exactly the set of
   scalar types the catalog's references name, so it, and every index, is a function of the catalog
   alone: an entry no reference uses, or a reference past the last entry, is `XX001`. Adding or
   removing the last use of a type renumbers the types after it, and the entries whose references
   change are rewritten by the ordinary commit rule (*Catalog*, *Commit*: bodies whose bytes
   differ). DDL that brings a new type into a file is rare beside the statements it serves, and a
   stable numbering would need allocation state that a from-scratch image (compaction) must then
   reproduce.
3. **Preloaded types take the reserved component id, the empty string**, which no host may register
   (host-types.md §2: an empty `component_id` is `22023`), and version `1`. Their class byte is
   their class's `code` and their flags are their `scalars.toml` rules, bits 0–4 as for a host type
   (§9: `equality`/`order`/`key` `custom` set bits 0–2, `equality`/`order` `none` set bits 3–4), bit
   6 clear. A preloaded type's encoding change is a new version under host-types.md §9's rules
   (§14 item 13), not a file format bump.
4. **A type reference** is `u8 code` and what follows it, wherever the catalog names a type: a
   column, a composite field, an array element, a range element, a domain base, and an argument or
   result of a persisted host-function signature (the v31 dependency lists). Code **`26`**
   (*scalar*) is followed by `u16 index ‖ i32 typmod`, big-endian; the structural codes `14`
   (composite), `15` (array), `17` (range), `21` (enum) and `22` (domain) keep their shapes, their
   element descriptors now type references. The scalar codes `1`–`13`, `16`, `18`–`20` and `23`–`25`
   are retired: each is `XX001` at v74.
5. **One typmod form.** A reference's typmod is an `i32`, `−1` for none, else `≥ 0`: a host type's
   is what its `typmod_in` returned (§13.5), and a preloaded type's packs today's fields:
   `text`/`varchar` and `bpchar` the length `n`; `decimal` `p << 16 | (s & 0xFFFF)` (`s` as an
   `i16`); `timestamp`, `timestamptz` and `time` the precision; `interval` `fields << 16 |
   precision`, with `0xFFFF` for no precision and `0` for no qualifier (both absent is `−1`). A
   typmod that is not one of those values for its preloaded type, a non-`−1` typmod on a type that
   takes none, a typmod on a range element or a function signature's type, is `XX001`. The typmod
   bytes the column entry, composite field and array descriptor carried per type (`precision`,
   `scale`, `varchar_max_len`, `ts_precision`, `interval_fields`, `interval_precision`) go.
6. **Class-rule pairs** (7i). A use's class follows its typmod: the descriptor recorded it at each
   use; the directory records it once per typmod. When flags bit 5 is set, `u16 count` pairs
   `i32 typmod ‖ u8 class ‖ class parameter` follow, ascending by typmod, one for each distinct
   typmod the file's references use with the type whose class is not the entry's class. A reference
   with a typmod and no pair stores in the entry's class. Bit 5 set with a zero count, a pair
   for a typmod no reference uses, or a pair class outside the entry class's lane value is `XX001`.
   The availability check of host-types.md §9 compares the registered rule against each reference's
   recorded class, as before.
7. **Resolution on open.** Each entry resolves by name against the handle's registry once, before
   any table, composite or domain is built. An entry is available when the registry's type of that
   name has the recorded component id, version, class and flags, its class rule gives each recorded
   pair, and, if any reference has a typmod, it registers one; otherwise every use of it is
   unavailable under host-types.md §9, for preloaded and registered types alike. A core's interned
   ids are unchanged, and no value carries a type tag.
8. **Attached databases** (§14 item 14). A host type on an attached database's table is no longer
   `0A000` (host-types.md §4, [attached-databases.md](attached-databases.md)): each file's directory
   resolves against the one registry the handle shares, so a type means the same in every file of
   the handle, and §9's rules apply per file. Composite, enum and domain types on an attached table
   keep their `0A000`; they are catalog objects of one database.
9. **What does not change.** Every value, leaf, key and page byte; costs, plans and results; the
   in-memory types. Every golden changes in its catalog pages only, and the simulation's generator
   adds and drops columns whose types enter and leave the directory, checking each reopen.
10. **Benchmarks.** Opening a file resolves the directory once, and DDL that adds a type rewrites
    the entries it renumbers. Neither is on a query path; the reduced suite is the gate, plus the
    open and DDL lanes it already has.
11. **Settled while building it** (decided 2026-12-08, [../fileformat/format.md](../fileformat/format.md)
    *Type directory entry*, *Type reference* states each as bytes):
    - **Where the reference sits.** In a column entry the flags byte stays between the code and the
      rest of the reference (`26 ‖ flags ‖ u16 index ‖ i32 typmod`), where it sat between the type
      code and the typmod slot. Everywhere else the reference is contiguous: a composite field is its
      reference then `field_flags`, a domain's base its reference then the domain's flags, an array or
      range element its reference after code `15` or `17`.
    - **One packing everywhere.** A composite field, an array element and a domain base pack a
      preloaded type's typmod exactly as a column does, and a host type's typmod is its `typmod_in`
      result at every one of them.
    - **The packings** (item 5, made exact): `text`/`bpchar` `n` in `1 … 10485760`; `decimal`
      `p << 16 | (s & 0xFFFF)` with `p` `1 … 1000` and `s` `−1000 … 1000`; `timestamp`, `timestamptz`,
      `time` `0 … 6`; `interval` `fields << 16 | precision`, where `fields` is the
      [datetime_units.toml](../types/datetime_units.toml) `interval_qualifier` code (`1 … 13`, `0` none),
      `precision` `0 … 6` or `0xFFFF` for none, a precision allowed only with no qualifier or one whose
      least field is `second`, and neither present is `−1`. Every other value is `XX001`.
    - **A range element** is a type reference with typmod `−1` whose entry is one of the six range
      element types; an unavailable one makes the open `XX002`, since no range can be built over it.
    - **A preloaded entry that cannot be stood in for.** An empty-component entry that does not match
      the running jed (or names a type it does not know) is unavailable, as item 7 says. When its class
      is one no host may claim (`float32`, `float64`, `decimal`, `interval`, `jsonb`), no placeholder can
      carry its values, so the open is `XX002` naming the type.
    - **The dependency-list order.** A persisted host-function signature's list sorts by function
      name, then by its argument types' names compared one by one (a list before every list it is a
      prefix of) — names, not encoded references, so the order does not depend on a file's numbering.
    - **Validation** (all `XX001`): a pair whose class is the entry's, is not host-claimable, or is of
      another lane value; pairs on a custom-key, non-comparable or own-GiST type; bit 5 with a zero
      count; pair typmods negative or not ascending; an unknown class code; bit 7; a typmod below `−1`;
      a non-empty component with a built-in type name or a class a host may not claim; a host-typed
      column's flags bit 4, 5 or 6.
    - **Availability is final at open.** It is a property of the entry: a reader decodes every typed
      entry (tables, composite types, domains) before it builds any, then checks each used typmod
      against the registered class rule and marks the entry unavailable if one differs. A file whose
      directory holds an unavailable entry keeps it while any reference does; a statement that would
      write a second identity for that name (a new use of the now-registered type) is `XX002` at
      commit, since one file records one identity per name.
    - **Commit.** The directory is recomputed when a commit changes the catalog's tables, composite
      types or domains; when it differs from the committed one the commit compares every entry's
      bytes, so exactly the entries whose references were renumbered are put (catalog-tree.md §13.1's
      rule, unchanged).

### 13.9 Step 9: casts through the registry

Step 9 takes §14 item 12 (decided 2026-12-08; no format change). These are the details item 12
leaves open:

1. **The cast registry holds both kinds.** Each environment's cast registry holds one entry per
   `(source, target)` pair of scalar types (preloaded or registered), with the cast's context,
   function and cost. Its **preloaded entries** are the rows of
   [../types/casts.toml](../types/casts.toml), entered before any host registration as preloaded
   types are. A preloaded entry's function is jed's intrinsic for the pair, its context the row's
   `mode` and its cost the cast's existing charge ([cost.md](cost.md)). A registered entry is
   host-types.md §5.2's.
2. **One resolution path.** Every explicit and assignment lookup of a cast between two scalar types
   (`CAST`, `::`, a store, an array's element pair) asks the registry for the pair and its context;
   the implicit sites read data that item 3's test holds equal to the implicit entries (below). What a preloaded entry runs, and every rule around it, is unchanged: literal
   adaptation and the string-literal coercion, the typmod step after a cast, the storage gate, the
   planner's trap classification, the element-wise array casts (which take each element pair from
   the registry: a preloaded pair casts element-wise when [array.md §7](array.md) admits it — the
   pairs listed there, a subset of the preloaded entries — and a registered pair by its function),
   and the casts that are not scalar pairs (to and from arrays, composites, domains and enums, and a
   host type's I/O casts, host-types.md §5.1, which stay rules and are not entries). The implicit
   sites (a comparison's reconciliation, a built-in function's slot, unification) keep reading
   compare.toml's promotion and argument-coercion rows, which agree with the implicit entries
   (item 3's test, and verify.rb's check that every argument-coercion value row is an implicit
   entry); a registered cast between two built-in types is never implicit (item 4), so it reaches
   none of them.
3. **`casts.toml` is every scalar cast.** A pair the engine casts today and the file does not list
   gains its row, and a row the engine does not honour is fixed, so that "the pair has a cast" means
   exactly "the registry has an entry". Each core pins this with a unit test over every ordered pair
   of the 19 built-in scalar types: the engine's answer in each context matches the registry's —
   explicit is `CAST` of a non-literal operand, assignment a store (`INSERT … SELECT` and `UPDATE`,
   which must agree; a `jsonpath` target has none), and implicit is unification (a `CASE` whose
   result is the target with the arms in either order). The rows this added are the six json rows
   [json.md §6.1](json.md) already listed and the engine already ran: `text` and `bpchar` → `json`
   and → `jsonb` explicit, `json → jsonb` explicit, and `jsonb → json` assignment. No row was wrong.
4. **A registered cast between two built-in types** (host-types.md §5.2). *Superseded 2026-12-09 by
   cast ownership ([builtin-registration.md](builtin-registration.md) D1, step 5a, built): a host registers no cast between two built-in types, in
   any context (`42501`), and items 4–5 describe the rule it replaced.* Registering one was
   accepted when the pair has no entry and the context is `explicit` or `assignment`. It is
   `42710` *cast from type S to type T already exists* when the pair has an entry, preloaded or
   registered, in any context; and `0A000` *an implicit cast between two built-in types is not
   supported* in the `implicit` context on a pair without one. The registration checks run in this
   order: `42704`, `42P17`, `42883`, `42710`, then the `0A000`. A preloaded type is a built-in type
   here (§2.2).
5. **Such a cast behaves as every registered cast does** (host-types.md §5.2): it takes the
   function's volatility, cost and identity, is recorded as a dependency of a persisted expression
   that contains it, applies in its context and those §5.2 lists for it, runs the typmod step on a
   modified built-in target, and casts element-wise between arrays of the pair as any registered
   cast does. It reconciles no comparison and widens no function slot, since those take implicit
   casts only. Its operand is typed as the built-in cast types it: an untyped literal or parameter
   keeps the built-in path (`5::boolean` is the `i32` literal's cast, whatever casts from `i64` are
   registered). A bare literal in a store is typed as that store types it today: in an
   `INSERT … VALUES` slot or a column `DEFAULT` of a built-in column it adapts to the column as a
   literal (`42804` for an integer into a `boolean` column, whatever casts are registered), while in
   `UPDATE … SET`, `ON CONFLICT DO UPDATE`, `MERGE … UPDATE` and an `INSERT … SELECT` list it is an
   expression (an integer literal is `i32` if it fits, else `i64`, [types.md](types.md) §6), so it
   stores through a registered cast from its type as a typed value of that type does. On reopen without the cast, an index expression containing it no longer resolves:
   a read that would use the index skips it, and a write that would maintain it is the cast's `42846`
   (the function at another version or component is `XX002`, as for a call). One gap is shared
   with every registered cast: an element-wise array cast's function is neither recorded nor
   volatility-checked in an index expression or `CHECK` (the walk sees only call nodes), a
   follow-on in [TODO.md](../../TODO.md).
6. **What does not change.** Every statement that ran before registration means what it meant:
   results, errors, plans, `EXPLAIN` and cost are those of today for every statement over built-in
   types, with or without host casts registered, apart from the statements a new cast makes
   succeed. A built-in pair with no entry stays the error it is today until a host registers one:
   `42846`, as PostgreSQL (`0A000` for a pair PostgreSQL casts and jed has not built,
   [types.md](types.md) §5; builtin-registration.md §7 step 6c item 6, 6a).
7. **Coverage.** A corpus file over the test extension's casts between built-in types (an
   `explicit` one and an `assignment` one: `CAST`, `::`, `INSERT`/`UPDATE` stores, an array of the
   pair, a typmod'd target, an index expression that persists the dependency, and the statements
   that stay `42804`); the registration errors are per-core host-API tests.
8. **Benchmarks.** Cast resolution runs once per statement; the reduced suite is the gate.

## 14. Decisions and open questions

Taken with the approval of 2026-12-06. Items 2 and 4 are still open.

1. **How far to go — decided.** Capability parity (§2.1) and step 3 of §13 as its proof are
   committed. "One mechanism" is taken type by type (step 7), each change gated on benchmarks.
   Committing to one mechanism for every scalar type at once was declined: it would make the
   value-representation change of §6 and item 2 prerequisites instead of options.
2. **Binding built-in kernels at plan time — open.** Left to the execution-specialization
   experiments. This question, not type comparison, is where built-in speed is actually at
   stake.
3. **Float `SUM`/`AVG` under SIMD — decided for now.** Keep the scan-order fold; float sums are
   not vectorized. The two ways to change that later, each needing its own decision:
   - pin a striped fold: `k` running totals by row ordinal, combined in a fixed order, in every
     core including those without SIMD. Keeps cross-core identity; changes today's values within
     the `R` tolerance; `k` and the ordinal rule become pins;
   - use the latitude the `float-sum-order` ledger entry already withholds, and let cores differ
     in the low bits. Gives up the cross-core identity that holds in practice today.
4. **SIMD routes per core — partly open** (§7.6). Go uses the standard library's
   portable SIMD package by default. Rust uses runtime AVX2 dispatch for
   integer selection with a portable fallback and no extra dependency.
   Other kernels still require their own safety and performance review.
5. **Which classes a host may claim first — decided.** `varbytes`, `bytes(n)`, `int*`, `bool`.
   `float*`, `decimal` and `interval` follow when a host type needs one. *Revised 2026-12-11 (C1,
   [builtin-registration.md §7](builtin-registration.md) step 6c item 6, sub-step 6d; built in every
   core 2026-12-11, format v83):* they open now, with `jsonb`, each with
   its host value form in all three host APIs (Go `float64`, `Decimal`, `Interval`, `JSONNode`) and
   its codec offered; a format change. A host value of these classes carries the class's built-in
   value, so every byte rule, comparison and estimate is the built-in's
   ([host-types.md §2.1](host-types.md)); a `decimal`-class column takes the variable-width codec,
   except that one of a type naming `decimal_io` declared `(p,s)` takes `numeric(p,s)`'s fixed slot
   (builtin-registration.md §7 step 7f, format v89, built in every core 2026-12-11; the type directory
   records the packing).
6. **`bytes(n)` details — decided.** `1 ≤ n ≤ 255`, and `bytes(2|4|8)` takes the
   base-plus-offset regions. No built-in type is affected by either.
7. **On-disk byte order of lane classes — decided.** Big-endian sign-flipped bodies stay: they
   are what makes a key-derivable column elidable and a stored-bytes comparison order correct,
   and the byte swap a vector kernel pays is one shuffle. A little-endian body would allow
   zero-copy integer lanes at the price of both.
8. **The earlier Fork A** (extensibility.md §13) is superseded: its choice between registry
   dispatch and inlining for built-in type methods does not arise when the inlined arms are over
   classes.

Items 9–14 were decided on 2026-12-07, while step 7a landed. Item 9 is being built (step 7e,
format v72); §13 says when each of the others lands.

9. **One bit per `bool` value — decided.** Not a new class: a class fixes a type's logical body,
   key image and lane, and how a column of bodies is packed in a leaf is already a choice of region
   (base-plus-offset integers, the `text` dictionary). The `bool` class gains a **bit region**: the
   null bitmap plus a value bitmap, `ceil(N/8)` bytes each, in place of one byte per value. The value
   codec and the key image stay one byte (keys need whole bytes). A format bump in every core; a host
   type of class `bool` takes the region with no work of its own. A bitmap form of the `bool` lane in
   the host API (§7.1) is a later, separate API change.
10. **No 128-bit class — decided.** `uuid` stays `bytes(16)`: its order is bytewise, which is
    already unsigned 128-bit big-endian order, and comparing it as two 64-bit words is a kernel
    choice `bytes(16)` permits. `decimal`'s 16-byte slot (format v61) stays inside the `decimal`
    class. A signed `int128` class waits until a host type needs one.
11. **The class may follow the typmod — decided.** A type may register a rule from typmod to
    class (and width), with a default class for a use without a typmod, so one type can store as
    `int64` when small, a 16-byte slot when medium and variable width when large. Each persisted
    use already records its own class beside its own typmod (§9; host-types.md §8), so this needs
    no new descriptor field. `decimal`, whose slot already follows its typmod (v51, v61), is the
    first user (§13.7 7h); the hook opens to host types right after it (7i), within one value form
    (decided 2026-12-07): a rule names only classes of the registered class's host form.
12. **Casts are not special — decided.** Built-in casts (`spec/types/casts.toml`) become preloaded
    entries of the registry of host-types.md §5.2, of the same shape (function, context, cost) and
    resolved by one path, as built-in types become preloaded types. The rule that a registered
    cast needs at least one host type becomes:
    - a cast between two built-in types for a pair that has **no** cast is accepted in the
      `explicit` and `assignment` contexts. It is purely additive: statements that worked keep
      their meaning, and only statements that failed gain one;
    - in the `implicit` context it is `0A000`: it could change which overload an existing
      statement resolves to;
    - over a pair that already has a cast (built-in or registered) it is `42710` *cast from type
      S to type T already exists*, as in PostgreSQL. A registered cast still replaces the I/O cast
      of a pair with a host type (host-types.md §5.1), which is not a registry entry.

    PostgreSQL lets a superuser do all three. The last two are where jed's guarantee that a
    statement means the same thing in every environment would break (§2). *Tightened 2026-12-09*
    by cast ownership (builtin-registration.md D1): the first is refused too (`42501`), so the
    built-in pairs are exactly casts.toml's.
13. **A type's identity is its name — decided.** Built-in scalar types do not keep global type
    codes once they are preloaded types. Each file holds a **type directory**: one entry per
    scalar type it uses, preloaded or registered, carrying the name, component id (a reserved one
    for jed's preloaded types), version, class and flags — what the code-25 descriptor repeated at
    every use through `format_version` 73 (§9). Landed in step 8 (§13.8, `format_version` 74). A column, composite field, array element, domain base and persisted
    function signature store a file-local directory index and their own typmod. On open the
    directory resolves against the registry by name, once, so two files may number one type
    differently (PostgreSQL's `hstore` with a different OID per database, made harmless); a core's
    in-memory ids are interned as today, and no value carries a type tag. What this buys:
    - a type moves between preloaded and registered (a host type preloaded later, a built-in moved
      to a package) without changing how any file spells it;
    - a built-in type's encoding change becomes a version of that type under host-types.md §9's
      rules instead of a whole-file format bump;
    - one persistence path and one set of missing-type rules for every scalar type.

    The names of preloaded types stay reserved (`42710` to register one). Arrays, ranges,
    composites, enums and domains are type constructors, not registry entries, and keep their
    structural codes; enums, composites and domains are already referenced by name.
14. **Host types on an attached database — decided.** The `0A000` for a host type on an attached
    database's table (host-types.md §4) goes. That rule exists for enums and composites because
    they live in one database's catalog; a host type has no catalog entry and comes from the one
    registry the handle shares. Each attached file's types resolve by name as item 13 says, and
    host-types.md §9's missing or changed type rules apply per file.

## 15. Downstream edits

**Made with the approval:** the status notes in [extensibility.md](extensibility.md) and
[host-types.md](host-types.md), the pointer in [CLAUDE.md](../../CLAUDE.md) and
[AGENTS.md](../../AGENTS.md) §4, the design index, and the steps in [TODO.md](../../TODO.md).

**Made by each step of §13, in the same change as its code** (the contract docs describe what
the cores do, so they move when the cores do):

- **[extensibility.md](extensibility.md)** — §3.2 (the ladder becomes class plus hooks), §5 (the
  type method-set row), §9 (method cost rules), §14 (delivery order).
- **[host-types.md](host-types.md)** — §1 (byte equality becomes the default, not the rule), §2
  (registration), §3 (values), §8 (the descriptor), §12 (follow-ons this absorbs).
- **[../types/scalars.toml](../types/scalars.toml)** and [../types/README.md](../types/README.md)
  — `class` and the §4 properties; [codegen.md](codegen.md) for the per-core tables.
- **[../fileformat/format.md](../fileformat/format.md)** — *Column classes*, *Leaf node* and
  *Stable type codes* restated over classes; the descriptor of §9; a version bump at step 2.
- **[encoding.md](encoding.md)** — key images per class; framing of a custom key.
- **[cost.md](cost.md)** — §6.1 (non-volatile host functions on the allowlist), `varlen_compare`
  for host values, method cost rules. **[memory.md](memory.md)** — the size schedule by class.
- **[packed-leaf.md](packed-leaf.md)** — lanes and kernels by class (§7).
- **[planner.md](planner.md)**, **[statistics.md](statistics.md)**, **[gist.md](gist.md)**,
  **[gin.md](gin.md)** — bounds, interpolation and opclass admission by class.
- **[arg-coercion.md](arg-coercion.md)**, **[functions.md](functions.md)**,
  **[types.md](types.md)** — categories, unification, folding of host functions.
- **[api.md](api.md)** — registration, lane kernels, native binding types; the matching
  `web/src/routes/docs/` pages and examples (CLAUDE.md §10).

## Appendix: what a host type lacks today

From the 2026-12-06 audit. "Plumbing" means the gap needs engine work only; "class", "property",
"method" and "kind" name the section that closes it (§3, §4, §5, §8).

| Area | Gap | Closed by |
|---|---|---|
| Value in memory | a heap body and a type reference per value; a built-in of fixed width is unboxed | §6 |
| Leaf storage | variable region: a 16-byte value costs 19 bytes, `uuid` 16 | class |
| Primary key | key is escaped and the value stored again: about 39 bytes a record for a 16-byte key, `uuid` 16 | class |
| Leaf regions | no base-plus-offset regions | class |
| Index plans | no index-order walk, top-k heap or foreign-key reverse match when the table key is a host type | class |
| Key bounds | `WHERE k = c`, ranges, `IN`, index nested-loop joins full-scan | plumbing |
| Scan predicates | `host_col = k` is not evaluated on stored bytes although the bytes are `bytea`'s | plumbing |
| Grouping | no integer `GROUP BY` lane | class |
| Statistics | step histogram only, no interpolation | class |
| Equality and order | bytes only; no custom comparator; cannot be non-comparable | property, method |
| Typmods | `42601` | property, method |
| Literal resolution | no category; ambiguous overloads are `42725` | property |
| Unification | `CASE`/`COALESCE`/`VALUES`/set operations do not apply implicit host casts | §8 |
| Built-in slots | a host value never coerces into a built-in function's argument | §8 |
| Operators | no comparison or prefix overloads; no commutator; `=` cannot be a GiST strategy | §8 |
| Signatures | no polymorphic, variadic or non-strict functions; no container arguments | §8 |
| Extension kinds | no aggregates, window functions, set-returning functions, GIN opclasses | kind |
| Folding | host functions and casts are never folded and always treated as able to raise | property |
| Lanes | a host function in an expression keeps the row path, and disables the streaming scan | property |
| Call path | per-row overhead above a built-in; a boxed batch kernel only | §11, §7.4 |
| JSON | always a JSON string; not accepted by `JSON_TABLE` or `json_populate_record` | method, plumbing |
| Host API | no native binding type | §6 |
| Domains and generated columns | a host function, operator or registered cast is `0A000` there | plumbing |
| Lifecycle | unavailable when not registered (per file, from step 8); allowed in attached databases from step 8 (§13.8 item 8) | §12 |
| CLI | the CLI registers no host types, so such columns cannot be read or dumped | plumbing |

**Defects found by the audit**, fixed in step 0 of §13:

- Confirmed: a comparison of two host values charges a flat `operator_eval`; host-types.md §10
  says it is metered as `bytea`, which charges `varlen_compare`.
- Suspected, read from source and not reproduced: `IS [NOT] DISTINCT FROM` and `= ANY` between
  two host types skip the implicit-cast reconciliation that `=` applies; a registered host cast
  to `numeric(p,s)` or `timestamp(p)` does not apply the typmod.
- host-types.md §3 names merge joins; no core has a merge-join operator.
