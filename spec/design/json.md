# JSON types — design

> The two PostgreSQL document types: **`json`** (validated, stored verbatim as text) and
> **`jsonb`** (parsed, canonicalized, stored in a compact decomposed binary form). Numbers
> are exact (`decimal`, never binary float); strings are UTF-8 `text`; `jsonb` objects keep
> their keys in a canonical sorted order with duplicates resolved last-wins. `json` is
> **not** comparable (matching PG — no btree/hash opclass); `jsonb` has PostgreSQL's total
> btree order and is orderable/groupable. Both ride the existing large-value
> overflow-chain + LZ4 path for big documents. This doc is the contract all three cores
> implement in lockstep (CLAUDE.md §2); the type rows are data in
> [../types/scalars.toml](../types/scalars.toml) and [../types/casts.toml](../types/casts.toml),
> the byte layout in [../fileformat/format.md](../fileformat/format.md), the
> SQL/JSON **path** language in [jsonpath.md](jsonpath.md), the **function/operator**
> surface in [json-sql-functions.md](json-sql-functions.md), and `JSON_TABLE` +
> record-returning functions in [json-table.md](json-table.md). PostgreSQL semantics are the
> default (CLAUDE.md §1), pinned against the live `postgres:18` oracle.

> **Status: landed in all three cores**, with [jsonpath.md](jsonpath.md),
> [json-sql-functions.md](json-sql-functions.md) and [json-table.md](json-table.md) (the slices of
> §12). What remains is `0A000` and listed where it is described.

---

## 1. Surface

```sql
CREATE TABLE docs (id i32 PRIMARY KEY, body jsonb, raw json)
INSERT INTO docs VALUES (1, '{"a": 1, "tags": ["x", "y"]}', '{ "a" : 1 }')
SELECT id, body -> 'a', body ->> 'a', body #> '{tags,0}' FROM docs
SELECT * FROM docs WHERE body @> '{"a": 1}' AND body ? 'tags'
SELECT id, body FROM docs ORDER BY body              -- jsonb is orderable
SELECT jsonb_build_object('id', id, 'doc', body) FROM docs
```

- **Two types.** `json` and `jsonb` (no aliases; PG uses these exact names). Both are
  **storable** column types from their first storage slice (§12: J1 / J1b).
- **`json` preserves the input text.** `'{ "a" : 1 }'::json` validates well-formedness and
  stores the bytes **verbatim** — whitespace, key order, and duplicate keys are all preserved
  (§4). It is the cheap, lossless-round-trip type.
- **`jsonb` canonicalizes.** `'{ "a" : 1 }'::jsonb` parses to a node tree and stores a
  compact binary form (§2): insignificant whitespace dropped, object keys sorted, duplicate
  keys reduced last-wins, numbers held exactly as `decimal`. It is the type you query and
  index.
- **Numbers are exact.** A JSON number maps to jed `decimal` (PG `numeric`) — arbitrary
  precision, scale preserved (`1.50` keeps scale 2). **No binary float is ever introduced**
  on the JSON path (CLAUDE.md §8; the TS-core `f64` hazard avoided by construction).
- **Comparison.** `jsonb` has PostgreSQL's total btree order (§5): `= <> < <= > >=`,
  `ORDER BY`, `DISTINCT`, `GROUP BY` all work. `json` is **not comparable** (PG ships no
  operator class): those uses raise `42883`; only whole-value `IS [NOT] NULL` works.
- **Keys.** A `jsonb` column is **not** a valid `PRIMARY KEY` / index / `UNIQUE` target
  in the first slices (`0A000`, the array/text/decimal staged-key narrowing, §5); the
  order-preserving encoding is pinned and exercised only as the `jsonb[]` GIN element term
  ([encoding.md §2.13](encoding.md), [gin.md §4.6](gin.md)).
  `json` is never keyable (it is not even comparable).
- **The dictionary door.** The `jsonb` value format reserves a per-token mechanism to encode
  a string or object key as a reference into a future column/table **string dictionary**
  (§3), without building the dictionary now. This is a pure reservation — zero bytes today.

---

## 2. The `jsonb` binary value format

`jsonb` is a self-describing **tagged-node tree** serialized depth-first, *not* a copy of
PostgreSQL's JEntry/offset-array layout. The design follows jed's container precedent
(array/composite — [array.md §4](array.md)): every node leads with a one-byte tag, and a
container concatenates its children's **bodies** with no per-child offset table (a reader is
self-delimiting by walking children in order). The whole document is one variable-length
**body** sitting behind the existing value-codec presence tag, so a large `jsonb` value
rides the [large-values.md](large-values.md) spill/compress disposition unchanged (it is
just another variable-length body, externalized/compressed largest-first like `text`/`bytea`).

### 2.1 Node tag byte

The first byte of every node is a tag: **low nibble = node kind**, **high nibble = flags**
(reserved `0` today, claimed by the dictionary door §3 later).

| tag (low nibble) | kind | payload |
|---|---|---|
| `0x0` `NTAG_NULL` | JSON `null` | (none) |
| `0x1` `NTAG_FALSE` | `false` | (none) |
| `0x2` `NTAG_TRUE` | `true` | (none) |
| `0x3` `NTAG_NUMBER` | number | the **decimal value body**, reused verbatim from the value codec ([format.md](../fileformat/format.md), `decimal`) — there is exactly one numeric codec in the engine |
| `0x4` `NTAG_STRING` | string (inline) | `len varint ‖ <len> UTF-8 bytes` (collation-`C` byte order) |
| `0x5` `NTAG_STRING_DICT` | string (dict-ref) | `dict_id varint` — **reserved**; an out-of-dictionary-slice reader rejects it as `data_corrupted` (`XX001`) (§3) |
| `0x6` `NTAG_ARRAY` | array | `count varint ‖ <count> child node bodies` in element order |
| `0x7` `NTAG_OBJECT` | object | `count varint ‖ <count> members`; each member = `key ‖ value`, where `key` is a string node (`0x4`/`0x5`) and `value` is any node, in canonical key order (§2.3) |

`varint` is the engine's existing unsigned varint (the same codec already used for counts/
lengths in container bodies). Booleans and `null` are a single byte total. JSON `null`
(`NTAG_NULL`) is a **node** inside the document and is wholly distinct from a SQL NULL `jsonb`
value (the lone presence-tag `0x01`, no body).

### 2.2 Worked examples (body bytes, after the present `0x00` presence tag)

| value | body |
|---|---|
| `null` | `00` |
| `true` | `02` |
| `123` | `03` ‖ dec(123) |
| `"hi"` | `04 02 68 69` |
| `[1,"a"]` | `06 02` ‖ `03`·dec(1) ‖ `04 01 61` |
| `{"b":1,"aa":2}` | `07 02` ‖ [`04 01 62` ‖ `03`·dec(1)] ‖ [`04 02 61 61` ‖ `03`·dec(2)] — **"b" precedes "aa"** (length 1 < length 2, §2.3) |
| SQL NULL `jsonb` | (no body — value is the lone `0x01` presence tag) |

### 2.3 Object key order and duplicate keys (the canonicalizer)

`jsonb` stores object members in a **canonical order: shorter key first, ties broken
bytewise** (length-then-bytewise — PostgreSQL's jsonb key order). Two reasons, both
load-bearing:

1. **It matches PG observably.** The order is visible through `jsonb_out`,
   `jsonb_object_keys`, `jsonb_each`, and `@>`/`?`. PG's canonical order *is* length-then-
   bytewise; choosing pure bytewise would force a documented divergence on every one of those.
2. **It kills the §8 iteration-order leak.** Keys are sorted at parse/canonicalization time,
   so the stored bytes are a pure function of the *value*, never of hashmap insertion or
   iteration order. The sort *is* the canonicalizer.

**Duplicate keys: last value wins.** When `jsonb_in` sees the same key twice in one object,
it keeps the **last** occurrence's value and drops the earlier (PG `jsonb` semantics).
De-duplication happens **before** sorting, so the stored object has unique keys in canonical
order. (`json` keeps duplicates verbatim — §4 — the deliberate observable difference between
the two types.) Both rules are deterministic: the stored bytes are a pure function of the
input text.

> **Divergence vs PG, ledgered:** none on the bytes-observable surface — the key order,
> dedup rule, and number representation all match PG. The one representational difference
> from PG is *internal* (jed's tagged-node layout ≠ PG's JEntry layout); it is invisible
> because jed owns its on-disk format (CLAUDE.md §1, "we own our surface").

---

## 3. The dictionary door (seam reserved, builder deferred)

The user requirement: leave the door open for a **column-level key (or general string)
dictionary** for `jsonb`, so a repeated key/string can be stored as a small reference
instead of inline bytes — designed now, **built later**. The reservation has three parts and
costs **zero bytes today** (the large-values precedent of reserving the `0x03`/`0x04`
compression forms ahead of the slice that emits them — [large-values.md](large-values.md)).

### 3.1 The inline-vs-reference mechanism (node tags, §2.1)

A string — whether an object **key** or a string **value** — is one node, encoded as either:

- **`NTAG_STRING` (`0x4`)** — inline: `len varint ‖ bytes`; or
- **`NTAG_STRING_DICT` (`0x5`)** — a reference: `dict_id varint` into the column/table
  dictionary.

A reader dispatches on the tag; both forms materialize to the identical
`JsonNode::String`. Because an object member stores its **key as a full string node**
(§2.1), the dictionary covers **keys and string values uniformly** — exactly the user's
"key (or even general string) dictionary." The high-nibble flag bits on every node tag are
reserved `= 0` for future sub-variants (e.g. a per-document local dictionary vs a column
dictionary) without a further format bump.

**Today's behavior (every pre-dictionary slice):** writers emit **only `NTAG_STRING`**;
a reader that encounters `NTAG_STRING_DICT` or any nonzero flag nibble raises
`data_corrupted` (`XX001`). The door is therefore a pure reservation — present in the format
spec, never in emitted bytes — so every file written before the dictionary slice is
byte-identical regardless of whether a later reader supports the dictionary.

### 3.2 Where the dictionary lives (catalog hook)

Reserve a `has_jsonb_dict` flag bit on the `jsonb` column entry, mirroring the v17
`has_collation` text-column flag ([format.md](../fileformat/format.md)) that writes nothing
when clear. When the bit is clear (every pre-dictionary slice), the column entry is
byte-identical to a plain scalar with no extra descriptor. When the dictionary slice lands
and the bit is set, the entry gains a **dictionary descriptor** — a `dict_root_page u32`
(the dictionary is itself a small B-tree / overflow structure allocated from the free-list,
mapping `dict_id → string`) and a `dict_count varint`. The node body only ever stores an
**opaque `dict_id`**; *where* that id resolves — a per-column dictionary, or a per-table
shared one keyed by a catalog-level entry-kind — is a storage-layer decision deferred to the
builder. Both scopes stay reachable because the node format does not encode the choice.

### 3.3 Determinism rules (pinned now so the door cannot diverge later)

A dictionary is shared state, so it must be deterministic or it breaks cross-core byte-
identity (§8). The rules are pinned now, the builder deferred:

1. **Id assignment is a pure function of the string set.** Dictionary ids are assigned by
   **sorting the candidate strings length-then-bytewise** (the §2.3 order) and numbering them
   `0,1,2,…`. So a string's id depends only on *which strings are in the dictionary*,
   identical across cores — never on insertion or scan order.
2. **Membership is a spec-pinned, data-shaped threshold.** *Which* strings enter the
   dictionary follows a deterministic, documented policy (e.g. "keys/strings occurring
   ≥ N times over a deterministic full scan; N is a spec constant"), authored as data — the
   same discipline as the large-values disposition constants — never a per-core heuristic.
3. **Encode choice is a pure function of membership.** A string node is `NTAG_STRING_DICT`
   iff the string is in the dictionary (with, if wanted, a pinned "store-smaller" tiebreak
   matching large-values' rule — adopt the ref iff its encoded size < the inline size).
4. **Goldens.** When the slice lands, ship `(input → bytes)` fixtures for both a
   dictionary-built and a non-dictionary column, byte-pinned `rust == go == ts == ruby`.

Net: the format reserves two node tags + the flag nibble, the catalog reserves a flag bit +
descriptor slot, and the determinism rules are fixed — and **none** of the builder/maintenance
ships. The dictionary lands additively as its own deferred slice (§12) with no format bump.

---

## 4. `json` (textual) storage

`json_in` **validates** that the input is well-formed JSON (RFC 8259) and stores the
**original UTF-8 bytes verbatim** — preserving insignificant whitespace, original key order,
and **duplicate keys** (PG `json` semantics, the deliberate contrast with `jsonb`). The
stored body is shaped exactly like a `text` body (presence tag + length-prefixed UTF-8) and
reuses the **same** large-value overflow + LZ4 disposition ([large-values.md](large-values.md)).
`json_out` returns the stored bytes verbatim (the identity on the stored text).

This makes `json` strictly cheaper than `jsonb` to add and to evaluate: there is no
canonicalization, so no canonicalization-order question arises and the stored bytes are
trivially a pure function of the input. The cost is that two textually-different-but-
semantically-equal `json` values store different bytes (`'{"a":1}'` ≠ `'{ "a":1 }'`) — which
is correct and PG-faithful.

A `json` value reaches the structural node tree (§1) only when an operator needs structure
(e.g. `json_typeof`): it is parsed on demand and dispatched to the same kernel as `jsonb`, except
where PG observably differs (`json_object_keys` preserves duplicate keys and input order — recorded
as data in the catalog, not branchy code; see [json-sql-functions.md](json-sql-functions.md)). The
accessors and SRFs that *return* a sub-document — `-> ->> #> #>>`, `json_array_elements[_text]`,
`json_each[_text]` — never build a tree: they scan the stored text and return the matched value's
**exact sub-text** (whitespace, key order, duplicates, number spelling kept), mirroring PG's
streaming walk, including its last-duplicate-wins and negative-index rules
([json-sql-functions.md §1.1](json-sql-functions.md)).

### 4.1 Storage assignment

Every scalar write path uses the same storage-assignability rule: `INSERT ... SELECT`, constant
and expression defaults, ordinary `UPDATE`, and `ON CONFLICT DO UPDATE`. `json → json` and
`jsonb → jsonb` are identities, so textual `json` keeps its verbatim bytes and `jsonb` keeps its
canonical node tree. `jsonb → json` is the §6.1 **assignment cast**: the storage boundary renders
the node through `jsonb_out` and stores that canonical text as the `json` value. SQL `NULL` assigns
to either nullable type normally.

The reverse `json → jsonb` direction remains **explicit-only** (`value::jsonb`): jed does not
silently discard whitespace, key order, or duplicate keys on assignment. PostgreSQL admits that
direction as an assignment cast; rejecting it with `42804` is jed's deliberate strict-matrix
divergence. A bare string literal still adapts through `json_in` / `jsonb_in`, as described in §6.1.
Composite-column UPDATE and the separately documented container-parameter /
upsert limitations are unaffected by this scalar rule.

### 4.2 `\u` escapes: lexed vs. decoded

Literal Unicode code points in strings and object keys are preserved. In particular, U+FEFF
inside a JSON string is content, even at the start of the string; it must agree with its
`\uFEFF` escape and must not be consumed as a byte-order mark by a UTF-8 decoder.

Text cannot hold the NUL character, and a string is a sequence of code points, so two `\u` escapes
have no text value: `\u0000`, and a UTF-16 surrogate that is not one half of a high-then-low pair.
jed follows PostgreSQL's lexer (`json_lex_string` in `src/common/jsonapi.c`), which checks them only
when it **decodes** string contents (its `need_escapes` mode). Each core's JSON parser carries the
same flag:

- **Decoding** combines `\uD83D\uDE00` into one code point. A high surrogate followed by anything but
  a `\u` low surrogate, a low surrogate with no high one before it, or a string ending on a high
  surrogate is `22P02` `invalid input syntax for type json`. A decoded `\u0000` is `22P05`
  `unsupported Unicode escape sequence`. Both carry PostgreSQL's Detail
  ([error-fields.md](error-fields.md) §9.2): `Unicode low surrogate must follow a high surrogate.`,
  `Unicode high surrogate must not follow a high surrogate.`, or `\u0000 cannot be converted to text.`
- **Lexing only** checks that `\u` has four hex digits (else `22P02` with the Detail
  `"\u" must be followed by four hexadecimal digits.`, in either mode). It accepts `\u0000` and
  unpaired surrogates.

Where each mode applies is PostgreSQL's per-function choice:

| decodes (whole document) | lexes only |
|---|---|
| `jsonb_in` (literal, cast, column), `json → jsonb`, `to_jsonb(json)` | `json_in` (literal, cast, column): the escape is stored verbatim |
| `-> ->> #> #>>` on `json` | `json_typeof`, `json_array_length` |
| `json_each[_text]`, `json_array_elements_text`, `json_object_keys` | `json_array_elements` |
| `json_strip_nulls`, `json_to_record[set]`, `json_populate_record[set]` | `JSON(text)` and `IS JSON` without `UNIQUE KEYS` |
| `JSON_VALUE` / `JSON_QUERY` / `JSON_EXISTS` / `JSON_TABLE` over a `json` context | |
| `JSON(text WITH UNIQUE KEYS)`; `IS JSON WITH UNIQUE KEYS` (an error makes it false) | |

A decoding function checks the **whole** document, not just the matched path:
`'{"a": 1, "b": "\u0000"}'::json -> 'a'` is `22P05`. Errors surface in document order. One rule
follows from PostgreSQL's streaming parse: a function that raises a `22023` kind error on its root
raises it at the root's opening bracket, before lexing anything inside it, but lexes a scalar root
before raising. So `json_each('["\u0000"]')` is `22023` and `json_each('"\u0000"')` is `22P05`.
`json_to_recordset` meets its array elements one at a time: an earlier element's conversion error
comes before a later element's escape error, and a non-object element raises at its bracket (an
array) or after its token (a scalar). Reading a `json` context for the SQL/JSON query functions is
the context's conversion, not path evaluation, so `ON ERROR` does not catch it.

The `json` builders that canonicalize a `json` argument instead of embedding its text (`to_json`,
`array_to_json`, and the json aggregates — an existing documented divergence,
[json-sql-functions.md](json-sql-functions.md) §2) decode it as `jsonb_in` does, so they raise on these
escapes where PostgreSQL embeds them unchanged. jsonpath string literals follow the same two rules
with jsonpath's own escape set ([jsonpath.md](jsonpath.md) §2.1).

---

## 5. Comparison / ordering

- **`json` is NOT comparable.** PostgreSQL ships no btree/hash operator class for `json`;
  jed matches it. `=` / `<>` / `<` / `ORDER BY` / `DISTINCT` / `GROUP BY` on `json` raise
  **`42883`** (no operator) at resolve time; a `json` `PRIMARY KEY` / index / `UNIQUE`
  raises **`0A000`** (no key encoding). Only whole-value `IS [NOT] NULL` works. `json` joins
  `float` as a non-comparable / non-keyable scalar — recorded in its `scalars.toml` row
  (`equality = "none"`, `order = "none"`). The engine answers from that rule, not from the type's
  name, so `jsonpath` and a non-comparable host type answer the same way with their own names
  ([host-types.md §2.3](host-types.md), [layout-classes.md §13.3](layout-classes.md)).

- **`jsonb` IS comparable** — PostgreSQL's total btree order, implemented as a hand-written
  **recursive comparator** in each core's value module (`eq3`/`lt3`/`gt3`), like
  array/range/composite (the catalog cannot express "recurse over a JSON tree"; CLAUDE.md §5
  forbids codegenning it). It yields a **definite boolean** — btree semantics like array/range,
  **not** composite's 3VL — because there are no SQL NULLs *inside* a document (JSON `null`
  is a concrete `NTAG_NULL` node, not SQL NULL). The order (PG's `compareJsonbContainers`,
  quirks included):

  0. **At the document root only — the raw-scalar rule.** PostgreSQL stores a top-level scalar
     as a one-element "raw scalar" pseudo-array, and compares two roots as containers: when one
     is a raw scalar and the other a real array, the raw-scalar flag says "scalar first" but the
     element-count check that follows overrides it, so a **scalar sorts after the empty array and
     before every non-empty array**. The whole order is therefore `[]` < every scalar (by the
     rank below) < non-empty arrays < objects: `'true'::jsonb < '[]'::jsonb` is false,
     `'[]'::jsonb < 'null'::jsonb` is true. The rule applies to the two documents being compared,
     never to nested nodes (`'[null]'::jsonb < '[[]]'::jsonb` is true, by rank).
  1. **Type rank** (the outermost discriminator below the root):
     `Object > Array > Boolean > Number > String > Null`.
  2. Within the same type:
     - **Null:** all equal.
     - **Boolean:** `false < true`.
     - **Number:** by `decimal` numeric value (scale-independent — `1.0` compares equal to
       `1.00`, the existing decimal rule).
     - **String:** by collation-`C` UTF-8 byte order (the existing `text` comparison).
     - **Array:** by **element count first** (fewer elements sort first — PG compares array
       length before contents), then element-wise recursively; the first differing element
       decides.
     - **Object:** by **member count first** (fewer members first — PG), then by comparing
       members pairwise in **stored canonical key order** (§2.3): compare the two keys
       **bytewise** (collation-`C` byte order — *not* the length-first storage order; PostgreSQL
       compares the key strings under the collation while walking the pairs in storage order),
       then values recursively; the first differing key-or-value decides. So
       `'{"b":1}'::jsonb < '{"aa":1}'::jsonb` is **false** ("aa" < "b" bytewise).

  A single comparator drives both `<` and `ORDER BY`, so they agree by construction (the
  §8 consistency requirement; jed sidesteps PG's own abbreviated-key inconsistency by having
  one comparator). Equality is unaffected by the root rule and the key rule (both only reorder
  unequal documents), so the DISTINCT / GROUP BY / set-operation **dedup key** stays the
  structural walk — each number keyed on its value-canonical decimal, so `{"a":1}` and
  `{"a":1.0}` share one bucket — and the GIN `jsonb_ops` terms (containment/existence, never
  order) are untouched.

- **`jsonb`-as-key deferred `0A000` initially.** Comparison/ordering/grouping ship via the
  in-memory comparator — **no key bytes needed** (the array precedent: values are fully
  orderable without an order-preserving key encoding). A `jsonb` `PRIMARY KEY` / index /
  `UNIQUE` raises `0A000` in the first slices. The order-preserving encoding is **authored**
  in [encoding.md §2.13](encoding.md) (a type-rank discriminator byte, then per-kind
  self-delimiting bodies, recursively — mirroring the §2.11 range-key recursion), pinned by
  `spec/encoding/jsonb.toml` and exercised as the `jsonb[]` GIN element term
  ([gin.md §4.6](gin.md)); a follow-on slice (§12) makes it an ordered key. This is the established staged-key
  narrowing (text/decimal/bytea/array all carried it), recorded as a deliberate, time-boxed
  divergence, not a permanent one.

---

## 6. Casts & text I/O

### 6.1 Cast matrix rows ([casts.toml](../types/casts.toml))

| from | to | mode | behavior |
|---|---|---|---|
| `json` | `jsonb` | explicit | re-parse + canonicalize (sort keys, dedup last-wins, numbers→decimal) |
| `jsonb` | `json` | explicit / assignment | render canonical text via `jsonb_out` |
| `json` | `text` | explicit | identity on stored bytes (`json_out`) |
| `jsonb` | `text` | explicit | `jsonb_out` canonical form |
| `text` | `json` | explicit | runtime `json_in` (validate, store verbatim) |
| `text` | `jsonb` | explicit | runtime `jsonb_in` (parse + canonicalize) |

The `jsonb → json` assignment mode applies at every scalar storage boundary (§4.1). The reverse
row stays explicit-only even though PostgreSQL also admits it in assignment context; this is the
strict-matrix divergence recorded in §4.1 and the conformance override ledger.

**Literal vs runtime split** (the established jed convention — [casts.toml](../types/casts.toml)
comment block; [array.md §7](array.md)): a string-**literal** coerced by a named JSON type
(`'{"a":1}'::jsonb`, `jsonb '{"a":1}'`) routes through `jsonb_in`/`json_in` at *resolve*
time and is **not** a matrix row. The matrix rows above are the **runtime** casts on a
non-literal text expression; since the parser already exists, jed admits them (PG admits
them too).

### 6.2 Text I/O

- **`json_in`** — validate RFC-8259 well-formedness; store verbatim UTF-8 (§4). Malformed
  input → `22P02`. It only lexes `\u` escapes, so `\u0000` and unpaired surrogates are stored (§4.2).
- **`json_out`** — return the stored bytes verbatim.
- **`jsonb_in`** — parse to the node tree (numbers→`decimal`, keys deduped last-wins then
  sorted length-then-bytewise §2.3), encode the §2 body. Malformed input → `22P02`; it decodes
  escapes, so an unpaired surrogate is `22P02` and `\u0000` is `22P05` (§4.2).
- **`jsonb_out`** — render the **canonical** PG style: one space after each `:` and `,`
  (`{"a": 1, "b": [1, 2]}`), keys in canonical order, numbers via the `decimal` renderer
  (scale preserved, e.g. `1.50`), strings JSON-escaped, `true`/`false`/`null` lowercase.
  Uses the existing **`T` render tag** (a printable-ASCII string, like bytea/uuid/array —
  [conformance.md §1](conformance.md)); **no new render tag**. Byte-identical to the PG
  oracle, verified by `mise run corpus:check`.

### 6.3 Error surface

| failure | code |
|---|---|
| malformed JSON in `json_in` / `jsonb_in` (incl. literal cast) — message `invalid input syntax for type json`, with PostgreSQL's Detail ([error-fields.md](error-fields.md) §9.9.3) | `22P02` invalid_text_representation |
| an unpaired surrogate `\u` escape, where escapes are decoded (§4.2) | `22P02` invalid_text_representation |
| a `\u0000` escape, where escapes are decoded (§4.2) | `22P05` untranslatable_character |
| `json`/`jsonb` value too large to store after compress + spill | `0A000` (the existing oversized narrowing) |
| `=` / `<` / `ORDER BY` / `DISTINCT` on `json` (non-comparable) | `42883` undefined_function |
| `json`/`jsonb` `PRIMARY KEY` / index / `UNIQUE` (`json` always; `jsonb` until the key slice) | `0A000` feature_not_supported |
| corrupt jsonb body (bad node tag, or reserved `0x5`/flag bits before the dictionary slice) | `XX001` data_corrupted |
| (reserved for the SQL/JSON **path** surface — [jsonpath.md](jsonpath.md)) invalid JSON text | `22032` invalid_json_text |
| a document (or a constructor result) nested deeper than `MAX_JSON_DEPTH` (§6.4) | `54001` statement_too_complex |
| a stored `jsonb` body nested deeper than `MAX_JSON_DEPTH` (§6.4) | `XX001` data_corrupted |

`22P02`, `22P05`, `42883`, `0A000`, `XX001`, `54001` are registered. `22032` (and the rest of the
`2203x` SQL/JSON class) is registered by the path surface — see
[jsonpath.md §error-codes](jsonpath.md) and [json-sql-functions.md](json-sql-functions.md).

### 6.4 Nesting-depth limit — `MAX_JSON_DEPTH = 256` (landed)

A JSON document is a tree, and every core walks it **recursively**: the text parser, the `jsonb`
body codec (encode and decode), the comparator (§5), `jsonb_out`/`jsonb_pretty`, containment
(`@>`), the mutators, `memsize`, and (in Rust) the derived `Clone`/`Drop`/`Hash` of the node
type. Each walk recurses once per nesting level, so an untrusted, deeply nested document —
`rpad(repeat('[', 200000), 400000, ']')::jsonb` is 400 KB, well under every input cap —
**overflows the native call stack** (a Rust `SIGABRT`, an uncoded V8 `RangeError`, and a Go
goroutine stack that grows toward its 1 GB ceiling). The cost ceiling cannot catch it: the parse
happens inside a single `operator_eval`. This is the fourth native-stack gate in the
[cost.md §7](cost.md) family (expressions §7, composite types §7b, regex programs §7c), and it
follows the same rule: **bound the depth where trees are produced**, so every reader is safe
without its own guard.

**Depth.** A document's depth is the largest number of containers (arrays or objects) on any
root-to-leaf path. A scalar is depth 0, `[]` and `{}` are depth 1, and `[[1]]` and `{"a": [1]}`
are depth 2. **A depth of `MAX_JSON_DEPTH = 256` is allowed; 257 is rejected.**

**Invariant.** No `json` or `jsonb` value deeper than 256 is ever produced. Every recursive walk
over a value therefore recurses at most 256 levels.

**The gates (producers):**

1. **Text parse → `54001`.** The one RFC 8259 parser behind `jsonb_in`, `json_in` validation,
   and the on-demand structural parse of a `json` value (§4) counts depth as it reads. It raises
   `54001` at the **opening bracket of level 257**, before it parses anything inside it. This
   covers literals, `text`→`json`/`jsonb` casts, `json`→`jsonb`, `JSON()`, and `to_jsonb(json)`.
   The parser reads left to right and stops at the first error. A syntax error before the
   257th opening bracket is `22P02`, and a syntax error after it is never reached. Every core
   reports the same error for the same input.
2. **Constructors → `54001`.** An operation that places an existing value *inside* a new
   container can return a deeper document than its inputs. Each one checks its result:
   `json[b]_build_array` / `json[b]_build_object`, `to_json[b]` / `array_to_json` / `row_to_json` /
   `JSON_SCALAR` (an
   array or composite with JSON elements or fields), `json[b]_agg[_strict]` and
   `json[b]_object_agg[_unique]`, `jsonb || jsonb` (which wraps a non-array operand in an
   array), `jsonb_set` / `jsonb_set_lax` / `jsonb_insert` (which insert a document at a path inside
   another), `jsonb_path_query_array`, and `JSON_QUERY … WITH [CONDITIONAL] WRAPPER`. A `jsonb`
   result is checked with a depth walk that stops after level 257. A textual `json` result is checked
   with a non-recursive bracket scan of the produced text. Operations that only select or remove
   parts of a document (`->`, `#>`, `-`, `#-`, `jsonb_strip_nulls`, the path-query results,
   `JSON_TABLE`, the record functions) can never return a deeper document, so they need no check.
3. **On-disk `jsonb` decode → `XX001`.** A conformant engine never writes a `jsonb` body deeper
   than 256, so a deeper body means the file was tampered with or corrupted. The decoder carries
   a depth counter in both construct and skip mode ([lazy-record.md](lazy-record.md) §6), and the
   counter stops descent at level 257 **before** recursing. This is the same rule as the
   composite-catalog `XX001` ([cost.md §7b](cost.md)). A `json` body is verbatim text with no
   decode recursion. A crafted deep `json` body is returned as-is by `json_out`, and any
   structural use re-parses it through gate 1 (`54001`).

**The `jsonpath` compiler** has its own nesting, separate from document depth. Filters inside
filters (`@ ? (@ ? (…))`), parenthesized groups, `!(…)`, long `&&` / `||` and arithmetic chains
(which build a left-deep tree), unary operators, and subscripts inside subscripts all recurse when
compiled, rendered, and evaluated. The compiler counts nesting the way the SQL parser does
([cost.md §7](cost.md)): **+1** for each filter `?(`, each parenthesized group, each `!`, each
`&&` / `||` or binary arithmetic step, each unary operator, and each subscript list. It checks the
count against the same `MAX_JSON_DEPTH = 256` and raises `54001`, for the path's canonical text as
well as its source ([jsonpath.md](jsonpath.md) §8). Every `jsonpath` value is canonical text from
the compiler. The decoder parses stored text under the same limit, reporting malformed or
over-depth bodies as `XX001` ([jsonpath.md §1](jsonpath.md)). Evaluating a path walks its steps **iteratively**, not
recursively by document depth, so a deep document needs no extra guard there.

**Why `256`, and why a fixed number.** PostgreSQL bounds JSON nesting only through
`check_stack_depth()`. It raises the same `54001` ("stack depth limit exceeded"), but the point
depends on `max_stack_depth` and frame sizes. On the pinned oracle (2 MB) `jsonb_in` accepts
10 000 levels and rejects 20 000. That threshold is non-deterministic and differs across cores.
jed uses a fixed logical limit that is identical in Rust, Go, and TS (CLAUDE.md §8). It is sized
for the weakest core's stack. Measured on a default Node stack *with nothing else on it*, the
TS core's heaviest document walk (`@>` containment) overflows below ~2 000 levels and object
parsing below ~4 000. A statement already at the expression limit (§7, 256 levels) can use about
half of that stack. 256 JSON levels keeps a better-than-2× margin in that worst case. It is the
same constant as `MAX_EXPR_DEPTH`, twice serde_json's default recursion limit (128), and far
deeper than real documents nest. Rejecting a 257-deep document that PostgreSQL accepts is a
**documented divergence** (the *overriding reason*: cross-core determinism and the weakest
core's stack, CLAUDE.md §1/§8/§13). The jsonpath `54001` likewise diverges from PostgreSQL, which
raises `42601` ("memory exhausted") only after about 10 000 nested parentheses, when its
generated parser's stack runs out.

**Determinism and cost.** The check is a structural bound, not metered work. It charges no cost
units and fires the same way under any `max_cost`. The `54001` message is
`json nesting depth exceeds the maximum of 256` (documents and constructor results) or
`jsonpath nesting depth exceeds the maximum of 256` (path literals). The `XX001` message is
`jsonb nesting depth exceeds the maximum of 256` for a document and `invalid stored jsonpath value`
for a malformed or over-depth path.

**Neighbouring recursive text inputs (checked with this gate).**
- **`array_in`** (`'{{{…}}}'::i32[]`) parses the brace tree recursively *before* checking
  `MAXDIM = 6`. It now rejects the **7th** nested `{` as soon as it reads it, with the same
  `22P02` an over-`MAXDIM` literal already raises ([array.md](array.md) §12). So it never
  recurses more than seven levels, and the observable error is unchanged.
- **`record_in`** recurses only into a *composite-typed* field, so its depth is bounded by
  `MAX_COMPOSITE_DEPTH` (cost.md §7b). Extra parentheses in a scalar field are just a malformed
  token (`22P02`). No change.
- **`JSON_TABLE … NESTED PATH … COLUMNS (…)`** is SQL grammar. Each `NESTED` level adds one to the
  SQL parser's nesting counter (`MAX_EXPR_DEPTH`, cost.md §7), so a 20 000-deep `NESTED` chain
  is `54001` at parse time instead of overflowing the parser and planner.

**Conformance.** [../conformance/suites/resource/json_depth_limit.test](../conformance/suites/resource/json_depth_limit.test)
tests both sides of the limit in every core: 256 levels pass through each walk (parse, store,
compare, render, `@>`, mutate, aggregate), and 257 is `54001` at each gate. It also covers
`jsonpath`, array literals, and `JSON_TABLE`. It is gated by `resource.json_depth_limit`. The
limit is jed-specific, so the suite is **not** oracle-checked. The on-disk `XX001` case can only
be produced with a crafted file, so it is a per-core unit test (CLAUDE.md §10).

---

## 7. `scalars.toml` rows (the type definitions the slices commit)

The three rows the J-/P-series slices add to [../types/scalars.toml](../types/scalars.toml)
(`jsonpath` lives here too, detailed in [jsonpath.md](jsonpath.md)):

| id | family | storable | comparable | keyable | type code (through v73) | notes |
|---|---|---|---|---|---|---|
| `json` | `json` | true | **false** | false | **18** | verbatim text body; not in `compare.toml` |
| `jsonb` | `jsonb` | true | **true** (self only) | deferred `0A000` | **19** | tagged-node body §2; recursive `eq3`/`lt3`/`gt3` |
| `jsonpath` | `jsonpath` | true (from v75, [jsonpath.md](jsonpath.md) §1) | false | false | **20** | canonical path text body; compiled per evaluation — [jsonpath.md](jsonpath.md) |

From `format_version` 74 the type codes are retired: a stored type names its type directory entry
(`json`, `jsonb`) by a type reference ([format.md *Type reference*](../fileformat/format.md)).
`json`/`jsonb`/`jsonpath` take no `bits`/`min`/`max`/`overflow` (those are integer-only
fields). `json` and `jsonpath` carry **no `encoding`** (non-keyable, like `float`); `jsonb`'s
`encoding` is authored as the deferred `jsonb` key (`§2.13`) and marked unexercised. The
`compare.toml` self-comparability entry exists for `jsonb` only; `json` is omitted (a value
that has no comparison family — the resolver maps any comparison attempt to `42883`).

---

## 8. Determinism

Everything on the JSON path is deterministic and cross-core byte-identical:

- **Numbers are `decimal`** — exact, no `f64`, no float formatting in the compare or text
  path (CLAUDE.md §8; [determinism.md](determinism.md)).
- **`jsonb` canonical key order** (length-then-bytewise) makes stored bytes and rendered
  text a pure function of the value — no hashmap-iteration-order leak (§2.3).
- **`json` verbatim storage** makes its bytes a pure function of the input text (§4).
- **Duplicate-key dedup** (`jsonb`, last-wins) and the recursive comparator (§5) are pure
  functions of inputs.
- **The dictionary door** (§3.3) pins deterministic id assignment + membership *before* the
  builder ships, so opening the door cannot introduce divergence.

No part of the JSON surface reads the wall clock or entropy. PostgreSQL's SQL/JSON path datetime
methods and the session-zone use of its `_tz` path-query variants would, but jed does not support
the methods, so its `_tz` variants read no zone ([jsonpath.md §3.1, §5.1](jsonpath.md)).

---

## 9. Conformance & capabilities

New capability ids (added to [../conformance/manifest.toml](../conformance/manifest.toml)
with their slice) and the suite they gate:

| capability | gates |
|---|---|
| `types.jsonb` / `types.json` | declare/store/round-trip a `jsonb` / `json` column |
| `types.jsonb_compare` | `jsonb` `=`/`<`/`ORDER BY`/`DISTINCT`/`GROUP BY` |
| `types.json_casts` | the §6.1 cast rows |
| `func.jsonb_access` | `->` `->>` `#>` `#>>` |
| `func.jsonb_contains` | `@>` `<@` `?` `?|` `?&` |
| `func.jsonb_mutate` | `||` `-` `#-` |

A new `json` **profile** bundles these plus the path/function/table capabilities defined in
the sibling docs. Tests live in a new `spec/conformance/suites/json/` suite, oracle-checked
against live PG (`mise run corpus:check`), with any deliberate divergence recorded in the
override ledger. Per-core unit tests cover only what the corpus cannot express (CLAUDE.md
§10): the on-disk golden round-trip, the `42883`/`0A000` divergences, and catalog
introspection.

---

## 10. Operators (summary; full catalog entries in the sibling docs)

The classic `jsonb` operator surface, sliced in J4–J6 (full `catalog.toml` entries +
kernels in [json-sql-functions.md](json-sql-functions.md)):

| op | meaning | result | slice |
|---|---|---|---|
| `->` | get field (by key) / element (by int index; a top-level scalar is its own element 0 / -1 — the raw-scalar rule, §5) | `json`/`jsonb` | J4 |
| `->>` | get field/element as text | `text` | J4 |
| `#>` | get at path (`text[]`) | `json`/`jsonb` | J4 |
| `#>>` | get at path as text | `text` | J4 |
| `@>` / `<@` | contains / contained-by | `boolean` | J5 |
| `?` / `?|` / `?&` | key exists / any / all | `boolean` | J5 |
| `||` | concatenate / merge | `jsonb` | J6 |
| `-` | delete key / element / each-of-`text[]` | `jsonb` | J6 |
| `#-` | delete at path (`text[]`) | `jsonb` | J6 |
| `@?` / `@@` | jsonpath exists / match | `boolean` | P2 ([jsonpath.md](jsonpath.md)) |

`@>`/`<@`/`?`/`?|`/`?&` are exactly the predicates the GIN `jsonb_ops` opclass accelerates
([gin.md §2.1](gin.md)); without a GIN index they run as sequential predicates.

---

## 11. On-disk format & version

[format.md](../fileformat/format.md) records: the `json` and `jsonb` type directory entries (from
v74; through v73 the stable type codes **18 (`json`)** and **19 (`jsonb`)**, with **20
(`jsonpath`)** for a field, element or domain base); the `jsonb` node-body layout (§2.1); the json
verbatim-text body (§4); and the reserved `has_jsonb_dict` column-entry flag (§3.2). The
`format_version` bumps **once**, at the first storable-JSON slice (the current tip is `v18`
→ `v19`); later JSON slices that add only operators/functions are format-orthogonal. A
`jsonb` column needs no extra catalog descriptor bytes (just its type reference, typmod `−1`) — like
`text`/`bytea`/`uuid`, unlike array/range/composite — until the dictionary slice sets the
reserved flag.

---

## 12. Delivery — vertical slices

Each slice is independently shippable (`mise run ci` green) with its own capability + oracle-
checked conformance entries, mirroring the composite/array/range cadence. Full sequencing
across all four JSON docs is in [TODO.md]. Critical path:
**J0 → {J1, J2, J3} → C0 → P1 → {P2, S2} → {R1, T1}**.

- **J0** — `json`/`jsonb` scalar arms + `json_in`/`json_out`/`jsonb_in`/`jsonb_out` + the
  `'…'::jsonb` literal cast. No columns yet (declaring one is `0A000` until J1, the array
  S0→S2 staging). Reserves the dictionary door (zero bytes). Capability `types.jsonb_literal`.
- **J1 / J1b** — storable `jsonb` column + the §2 body codec + the `format_version` bump +
  spill/compress + golden `jsonb_table.jed`; then storable `json` (verbatim body) + golden
  `json_table.jed`. Capabilities `types.jsonb` / `types.json`.
- **J2** — `jsonb` comparison/ordering (§5); `json` non-comparable (`42883`).
- **J3** — casts (§6).
- **J4 / J5 / J6** — accessor / containment / mutation operators (§10).
- **C0** — the shared FROM-clause column-definition-list facility ([json-table.md §1](json-table.md)),
  the keystone for record functions + `JSON_TABLE`.
- **P/S/B/R/T series** — the path language, SQL/JSON standard functions, builders/SRFs/
  aggregates, record-returning functions, and `JSON_TABLE` — in [jsonpath.md](jsonpath.md),
  [json-sql-functions.md](json-sql-functions.md), [json-table.md](json-table.md).

**Explicitly deferred `0A000` follow-ons:** the key/string **dictionary builder** (opens the
§3 door — its own slice, its own goldens); **`jsonb` as PK/index** (exercise
[encoding.md §2.13](encoding.md)). (The **GIN `jsonb_ops`** opclass for `@>`/`?`/`?|`/`?&` has
since landed — [gin.md §2.1](gin.md).)
