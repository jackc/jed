# `char(n)` / `bpchar` — the blank-padded character type

> PostgreSQL's `character(n)` (`bpchar`): a string whose **trailing spaces are insignificant**. A
> `char(n)` value is padded with spaces to exactly `n` code points; comparison, equality, hashing,
> grouping and keys ignore trailing spaces. This doc is the contract all three cores implement in
> lockstep (CLAUDE.md §2). The type data is in [../types/scalars.toml](../types/scalars.toml),
> [../types/compare.toml](../types/compare.toml) and [../types/casts.toml](../types/casts.toml); the
> function rows in [../functions/catalog.toml](../functions/catalog.toml); the bytes in
> [../fileformat/format.md](../fileformat/format.md) (`format_version` 60, type code 23 through
> v73; its type directory entry from v74); the key encoding in [encoding.md §2.18](encoding.md) with vectors in
> [../encoding/bpchar.toml](../encoding/bpchar.toml). Every behavior below was pinned against the live
> `postgres:18` oracle (CLAUDE.md §1). Status: **built** in all three cores (capability
> `types.bpchar`, corpus `suites/types/bpchar.test`, `suites/types/bpchar_containers.test`,
> `suites/types/bpchar_keys.test`).

`bpchar` is a **distinct scalar type**, not a typmod on `text` the way `varchar(n)` is
([types.md §15](types.md)): its comparison rule differs from text's, so values of the two must never
meet without a conversion. It reuses text's machinery wherever the two agree — the value codec and
leaf layout, the `C` collation and loaded collations, the length typmod (the same typmod encoding and
the same derivation rules), the string functions.

## 1. Surface and spellings

| Spelling | Type |
|---|---|
| `char(n)`, `character(n)`, `nchar(n)`, `national char(n)`, `national character(n)`, `bpchar(n)` | `bpchar` with length `n` |
| `char`, `character`, `nchar`, `national char`, `national character` | `bpchar` with length **1** |
| `bpchar` | `bpchar` with **no** length (unbounded) |
| `char varying[(n)]`, `nchar varying[(n)]`, `national char[acter] varying[(n)]` | `varchar[(n)]` — `text` ([types.md §15](types.md)) |

- The **canonical id is `bpchar`** — PostgreSQL's own type name, the name `# types:` and error
  messages print, and the name `format_type` gives the unbounded type. **The bare `bpchar` spelling
  is exposed**, as in PostgreSQL: it is the only way to write the unbounded type, which `CREATE TABLE …
  AS`, a view, `COALESCE` over two lengths and every expression that drops the length produce, so a
  name that round-trips through `jed_columns` must exist. `bpchar` is an ordinary identifier type
  name: quoted `"bpchar"` resolves too.
- `char`, `character`, `nchar` and `national` are **keywords** of the type grammar, as in
  PostgreSQL: only the bare words are recognized. A quoted `"char"` or `"character"` is an ordinary
  identifier naming no type (`42704`) — PostgreSQL's quoted `"char"` is its distinct one-byte
  internal type, which jed does not have.
- The bare form means **length 1 in every type position** (a column, a field, a cast, an array
  element `char[]` = `bpchar(1)[]`, a domain base), PostgreSQL's rule. So `'abc'::char` is `'a'`.
  The one exception is the **typed literal** `char 'xyz'` / `character 'xyz'`, which PostgreSQL's
  grammar (`ConstCharacter`) leaves unbounded: it is `'xyz'::bpchar`. With a length, `char(3) 'x'`
  is `'x'::char(3)`.
- **The length typmod** is validated as `varchar`'s: `1 ≤ n ≤ 10485760`, else `22023`
  (*length for type char must be at least 1* / *… cannot exceed 10485760*). A second modifier
  (`char(3, 1)`) is `42601`. A typed literal (`char(3) 'x'`, `character 'x'`, `bpchar 'x'`) is the
  explicit cast of the string (§3).

## 2. Values

A `bpchar` value is a UTF-8 string that **keeps its padding**: `'a'::char(3)` is the three code points
`a␠␠`, and every place a value is *shown* shows them — the result cell, `concat`, `format`, a
composite (`("a  ")`) or array (`{"a  "}`) rendering, `to_json` (`"a  "`), `array_to_string`, the
host API, a constant default in `jed_columns`. A value of a `char(n)` column always holds exactly `n`
code points; an unbounded `bpchar` value holds whatever it was given (`'ab  '::bpchar` keeps its two
spaces). Text's value rules hold: valid UTF-8, no NUL (types.md §11).

**Trailing-space stripping** means removing trailing **U+0020 spaces only** — not tabs, newlines or
other white space (`E'a\n'::char(3) = 'a'` is false). Leading spaces are significant
(`' a'::char(3) = 'a'` is false).

Each core gives the value its own variant (`Value::Bpchar` / `ValBpchar` / `{kind: "bpchar"}`) beside
text's, holding the padded string. Its equality, hash and ordering are the **stripped** string's, so
every generic path — `DISTINCT`, `GROUP BY`, hash join, set operations, `IN`, window partitions,
`min`/`max`, sorting, array and composite comparison — gets the bpchar rule without a special case.

## 3. The length typmod: assignment pads, an explicit cast cuts

Two rules, as PostgreSQL's `bpchar(bpchar, int4, bool)` length coercion:

- **Assignment** — a value stored into a `char(n)` column, composite field, array element, or domain
  over one (INSERT, UPDATE, `ON CONFLICT DO UPDATE`, MERGE, a default, a generated column, `ADD
  COLUMN`): a value **shorter** than `n` code points is **padded** with spaces to `n`; a value
  **longer** than `n` traps **`22001`** (*value too long for type character(n)*) unless every code
  point past `n` is a space, in which case it is cut to `n`.
- **Explicit cast** — `x::char(n)`, `CAST(x AS char(n))`, the typed literal: a shorter value is
  padded, a longer one is **cut** to `n` code points, never `22001`.

The source of an assignment may be a `bpchar` or a `text` value (text → bpchar is an implicit cast,
§5). An **unbounded** `bpchar` target applies neither rule: the value is stored as it is, padding
and all. `varchar(n)`'s own rules (types.md §15) are unchanged.

**Where the typmod is kept** follows the existing length-typmod derivation exactly as `varchar(n)`'s
does ([create-table-as.md §2](create-table-as.md), PostgreSQL's `exprTypmod`): a column reference, a
`::char(n)` cast, a scalar subquery, a composite field, `COALESCE` / `CASE` / `GREATEST` / `LEAST` and
set-operation / `VALUES` columns whose inputs all agree; anything else (an aggregate, a function, a
literal adapted to bpchar) has none and reads `bpchar`. So `CREATE TABLE … AS SELECT c` from a
`char(3)` column creates `bpchar(3)`, and `SELECT coalesce(c3, c5)` creates `bpchar`. Arrays keep
the element typmod by the rules of [array.md §13](array.md) (`bpchar(3)[]`).

## 4. Comparison, keys, and collation

**`bpchar × bpchar`** compares the two stripped strings — byte order under `C`, the collation's order
under a loaded collation, exactly text's rule applied to the stripped values
([collation.md §7](collation.md)). Equality is byte equality of the stripped strings under every
deterministic collation. So `'a'::char(3) = 'a     '::bpchar`, and `'a'::char(3) < E'a\t'::char(3)`
(stripped `'a'` is a prefix of `a\t`) even though the padded bytes `a␠␠` sort after `a\t␠`.

**A key** (`PRIMARY KEY`, ordered index, `UNIQUE`, an FK, a key-ordered scan) encodes the stripped
string — `bpchar-trimmed-terminated-escape`, [encoding.md §2.18](encoding.md): the text key of the
stripped value, so `'a'` and `'a  '` are one key (`23505` for the second) and the B-tree order is the
bpchar order. Under a non-`C` collation the key is the collation's sort key of the stripped value
([encoding.md §2.12](encoding.md)). The stored row keeps the unstripped value, which a key alone
cannot recover, so a bpchar primary-key column is **never elided** from the leaf (format.md, *Elided
key columns*) and a key scan reads the value from the row. A point lookup or range bound against a
bpchar key encodes its probe the same way.

**Collation.** `bpchar` is collatable exactly like `text`: a `COLLATE` clause on a column or an
expression, the per-database default, the derivation rules and the `42P21`/`42P22` conflicts all
apply ([collation.md §1](collation.md)); a `bpchar[]` is collatable like `text[]`. `has_collation` in
the column entry is legal on a `bpchar` / `bpchar[]` column as on `text`.

## 5. Mixed types and the string-literal rule

| Expression | Resolves as | PostgreSQL |
|---|---|---|
| `bpchar op bpchar` | bpchar comparison | `bpchareq`, … |
| `bpchar op 'literal'` (either side) | the literal adapts to `bpchar` (unbounded) | the unknown literal becomes `bpchar` |
| `bpchar op $1` | `$1` is `bpchar` | same |
| `bpchar op text` (a non-literal text, `varchar` included) | text comparison, the bpchar side stripped | `texteq` for `text` |
| `bpchar op anything else` | `42804` | an error, or an I/O cast |

- **bpchar → text is implicit** (strip trailing spaces, PostgreSQL's `rtrim1` `text(bpchar)` cast),
  and **text → bpchar is implicit too** (no change to the value; a typmod then applies by §3).
  `bpchar` is its own family in `compare.toml`; a `bpchar × text` pair compares `via =
  "promote-to-text"` (the integer × decimal shape), and the argument-coercion table carries `bpchar →
  text` for function calls (§7).
- **The common type** of a `bpchar` and a `text` input to `COALESCE`, `CASE`, `GREATEST`/`LEAST`, a
  set operation, a `VALUES` column or `ARRAY[…]` is **the first non-literal input's type**, PostgreSQL's
  `select_common_type` (the two cast implicitly both ways, so it never switches): `coalesce(c, t)` is
  `bpchar`, `coalesce(t, c)` is `text`. **`CASE` considers its `ELSE` result first**, as PostgreSQL's
  `transformCaseExpr` does, so `CASE WHEN … THEN t ELSE c END` is `bpchar`. A bare string literal
  adapts to the result, as everywhere. An input converted to a `text` result is stripped; one
  converted to a `bpchar` result keeps its value.
- **`x IN (…)`** resolves by the common type of `x` and the list, as PostgreSQL does, with `x`
  first: a bpchar `x` reads a text element as bpchar (`'a'::char(3) IN ('a  '::text)` is true, though
  `'a'::char(3) = 'a  '::text` is false); a text `x` compares each bpchar element as text.
  `x = ANY (array)` and the subquery forms are the `=` operator per element (a text array against a
  bpchar `x` compares as text).
- **Divergence — `varchar` operands.** PostgreSQL's `varchar` is its own type, and `bpchar =
  varchar` resolves to the **bpchar** comparison (`'a'::char(3) = 'a '::varchar` is true there). jed's
  `varchar` is `text` with a typmod (types.md §15), so the same comparison is a text comparison and is
  false. Ledgered in [../conformance/oracle_overrides.toml](../conformance/oracle_overrides.toml); the
  per-core `bpchar_varchar_divergence` tests pin it. Only a varchar value with trailing spaces sees the
  difference.

## 6. Casts

| From → to | Context | Rule |
|---|---|---|
| `bpchar` → `text` / `varchar(n)` | implicit | strip trailing spaces (then `varchar(n)`'s explicit or assignment rule) |
| `text` → `bpchar[(n)]` | implicit | the value unchanged, then §3 by context |
| `bpchar` → `bpchar(n)` | implicit (length coercion) | §3 by context |
| any `T` with a `T → text` cast → `bpchar[(n)]` | explicit | the text rendering, then §3's explicit rule (`1.5::char(5)` = `1.5␠␠`) |
| `bpchar` → any `T` with a runtime `text → T` cast | explicit | `T`'s text input over the **padded** string — PostgreSQL's I/O cast (`'12'::char(5)::int` = 12; a uuid in a `char(40)` is `22P02`; `'ab'::char(4)::bytea` = `\x61622020`) |
| `bpchar[]` ↔ `text[]`, `T[]` → `bpchar[]`, `bpchar[]` → `T[]` | as the element cast | element-wise ([array.md §7](array.md)) |

A string *literal* cast to `bpchar(n)` folds at resolve. The scalar → bpchar casts are explicit only,
as jed's scalar → text casts are (casts.toml): `INSERT INTO char_col VALUES (1)` is `42804`, where
PostgreSQL's assignment I/O cast accepts it — the existing text divergence, ledgered with it.

## 7. Functions and operators

PostgreSQL gives `bpchar` its own rows for only a few functions; every other string function takes
`text`, so a bpchar argument is **stripped** by the implicit bpchar → text cast before the call. jed
models this with catalog rows whose `arg_families` name `bpchar`, plus an
[argument-coercion](arg-coercion.md) row `bpchar → text` (cost 1): a `bpchar` row matches exactly,
any other call takes the coercion.

| Function / operator | On a `bpchar` operand | Result |
|---|---|---|
| `length`, `char_length`, `character_length` | stripped (`length('ab'::char(5))` = 2) | `i32` |
| `octet_length` | **padded** (`octet_length('a'::char(3))` = 3) | `i32` |
| `bit_length`, `upper`, `lower`, `substr`, `trim`, `lpad`, `replace`, `position`, `md5`, `starts_with`, … | stripped (the text row) | as the text row |
| `x \|\| y` with a bpchar side | stripped (`'a'::char(3) \|\| 'x'` = `ax`) | `text` |
| `LIKE`, `ILIKE`, `SIMILAR TO`, `~`, `~*` (bpchar subject) | **padded** — PostgreSQL's `bpcharlike` / `bpcharregexeq` (`'a'::char(3) LIKE 'a__'` is true) | `boolean` |
| `concat`, `concat_ws`, `format`, `to_json`, `to_jsonb`, `json_build_*`, `array_to_string` | **padded** (the value's text form) | as before |
| `min`, `max` | the bpchar order | `bpchar` |
| `string_agg` | stripped (a text argument) | `text` |
| `array_agg` | unchanged | `bpchar[]` |

**Planner classification** ([functions.md §15](functions.md), [planner.md §3.2](planner.md)). Two
equal bpchar values can differ in their padding (`'a'::bpchar = 'a  '::bpchar`), so a node that reads
the padding separates an equality class: `octet_length` (every row of the name is
`preserves_equality = false`), the bpchar → `T` I/O casts, and `LIKE` / `ILIKE` / `SIMILAR TO` / the
regex matches over a `bpchar` subject. A conjunct containing one is pushed only into a non-matching
body, as a `decimal → text` cast is. The `bpchar → text` cast and the stripping string functions
preserve equality.

## 8. Storage

- **Its own type directory entry** (format.md *Type directory entry*, `format_version` 74), named by
  a type reference in every place a type is persisted: a column, a composite field, an array element
  descriptor, a domain base. `format_version` **60** gave it type code 23, which v74 retired.
- **The typmod** is text's: the reference's `i32` typmod (format.md *Type reference*), `−1` =
  unbounded `bpchar`, `1 … 10485760` = `char(n)`. Through v73 it was a `u32 bpchar_len` slot after
  the type code (column entry, composite field, array element descriptor — the v59 rule), `0` =
  unbounded.
- **Every value and leaf rule of `text` applies unchanged**: the value codec, the inline tag `0x05`,
  dictionary and plain regions, large values (overflow, LZ4), statistics. A `bpchar` column is a
  `text` column for every byte rule except the key (§4).
- **Integrity** ([integrity-check.md](integrity-check.md)): a stored value of a `char(n)` column or
  field (or element of a `char(n)[]`) that is not exactly `n` code points is reported, as a
  `varchar(n)` value over its limit is.

## 9. Introspection and output names

- `jed_columns.type` / `jed_type_fields` / `jed_domains` render **`bpchar(n)`** for a bounded column
  and **`bpchar`** for an unbounded one, the canonical id with the typmod at the leaf
  ([introspection.md §5](introspection.md)); `bpchar(3)[]` for an array. (PostgreSQL's `format_type`
  spells the bounded type `character(3)`; jed keeps one canonical id, as `varchar(10)` does for text.)
- `# types:` prints `bpchar` (no typmod), as it prints `text` for `varchar(n)`.

## 10. Divergences from PostgreSQL

1. **`bpchar` vs `varchar` compares as text** (§5) — jed's `varchar` is `text`.
2. **No assignment I/O cast** into `bpchar` from a non-string type (§6), as for `text`.
3. **`ALTER COLUMN … TYPE char(n)` without `USING`** converts by the explicit cast (cuts), where
   PostgreSQL converts by assignment (`22001`) — the open `varchar(n)` follow-on in TODO.md covers both.
4. **The composite text literal** (`'(abcd)'::t` with a `char(3)` field) cuts by the explicit rule,
   where PostgreSQL's `record_in` raises `22001` — the open `varchar(n)` follow-on covers both.
5. **`jed_columns` spells `bpchar(3)`** where `format_type` spells `character(3)` (§9).
6. **A GiST scalar index over `bpchar`** is `0A000` like one over `text` ([gist.md §6](gist.md)). (A
   GIN index over `bpchar[]` is built as PostgreSQL builds one: each element's term is its stripped
   text key, [gin.md §4.2](gin.md).)

## 11. Cost and memory

The implicit conversions are ordinary cast nodes, each charged as a cast (`operator_eval`): the
bpchar → text strip on a `bpchar × text` comparison, on a bpchar argument to a text slot (a
function, `||`, a LIKE pattern) and on a converted CASE / COALESCE / GREATEST / LEAST arm; the text →
bpchar cast on an arm converted the other way and on a text IN-list element; and the identity
bpchar cast that marks a LIKE / regex bpchar subject lossy (§7). A string literal adapted to bpchar
is a constant and costs nothing. A bpchar value is metered and charged exactly as a text value of the same bytes
([cost.md](cost.md), [memory.md](memory.md)): the same `varlen_compare` units per compared byte (of
the stripped strings), `collate` units per code point under a collation, the same value sizes. Padding
on assignment and stripping are covered by the existing per-row assignment and cast charges; the
padded value's bytes count wherever text's do.
