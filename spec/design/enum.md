# Enum types — design

> `CREATE TYPE name AS ENUM ('label', …)`, `ALTER TYPE name ADD VALUE`, `DROP TYPE`: named,
> user-defined **enum types** (PostgreSQL's `pg_enum` types) — a static, ordered set of text labels,
> usable as a column type, a composite field, an array element, and a key. This doc is the contract
> all three cores implement in lockstep (CLAUDE.md §2). The grammar is in
> [../grammar/grammar.ebnf](../grammar/grammar.ebnf) + [grammar.md](grammar.md), the catalog and value
> bytes in [../fileformat/format.md](../fileformat/format.md) (`format_version` 57), the key encoding
> in [encoding.md §2.17](encoding.md), its vectors in [../encoding/enum.toml](../encoding/enum.toml),
> the function rows in [../functions/catalog.toml](../functions/catalog.toml). PostgreSQL semantics
> were pinned against the live `postgres:18` oracle (CLAUDE.md §1). Status: **built** in all three
> cores (capability `types.enum`, corpus `suites/types/enum.test`, `suites/ddl/enum_ddl.test`).

An enum is the second user-defined type after the composite ([composite.md](composite.md)), and it
reuses that machinery: the open `Type` (a new `Enum` arm beside `Composite`, carrying the type's
name), the database's type namespace, by-name references from columns and fields, `DROP TYPE`
dependency tracking, and the typed-literal / cast path. What is new is a type whose definition can
**change after values of it are stored**: `ALTER TYPE … ADD VALUE` inserts a label anywhere in the
order. The whole design follows from making that change free — no stored row and no index key is
ever rewritten (§3).

## 1. Surface

```sql
CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')
CREATE TYPE empty_e AS ENUM ()                          -- zero labels is legal
ALTER TYPE mood ADD VALUE 'meh' BEFORE 'ok'
ALTER TYPE mood ADD VALUE IF NOT EXISTS 'ecstatic'      -- appended last
ALTER TYPE mood ADD VALUE 'great' AFTER 'happy'
DROP TYPE [IF EXISTS] mood [, …] [CASCADE | RESTRICT]   -- composite.md §7, shared

CREATE TABLE person (name text PRIMARY KEY, m mood NOT NULL DEFAULT 'ok')
INSERT INTO person VALUES ('ann', 'happy')
SELECT * FROM person WHERE m > 'sad' ORDER BY m
SELECT enum_range(NULL::mood), enum_first(NULL::mood), enum_last(NULL::mood)
```

- **Labels.** A label is any text of **at most 63 bytes** (UTF-8; PostgreSQL's `NAMEDATALEN − 1`),
  the empty string included. A longer label is `42602` *invalid enum label "…"* (detail *Labels must
  be 63 bytes or less.*), at `CREATE TYPE` and `ADD VALUE` alike. Labels are compared byte-exactly:
  case and whitespace are significant (`'OK'` is not `'ok'`). `CREATE TYPE … AS ENUM` checks its
  labels one by one in declaration order — a label's length, then whether it repeats an earlier one
  — so the first offending label decides the error.
- **The type namespace is shared** with composite types: `CREATE TYPE` of a name any type already
  has is `42710` *type "…" already exists*. A type name is folded like every identifier
  ([grammar.md §3](grammar.md)).
- **Declaration order is the order.** `'sad' < 'ok' < 'happy'`; `ADD VALUE` places the new label
  last, or immediately `BEFORE` / `AFTER` the named one.
- An enum type is usable wherever a type name is: a column, a composite field (`CREATE TYPE r AS
  (m mood)`), an array element (`mood[]`, a column or a field), a cast target (`'ok'::mood`,
  `CAST(x AS mood)`), a typed literal (`mood 'ok'`), a column-definition list (composite.md §13),
  and `CREATE TABLE … AS` / view output columns. A type modifier on an enum (`mood(3)`) is `0A000`, as
  on a composite. Like a composite, an enum lives in main's catalog, so a table of an attached
  database cannot have an enum column (`0A000`, attached-databases.md §8); nor can a `JSON_TABLE` or
  `json[b]_to_record` column-definition list name one, or `json[b]_populate_record` fill a composite's
  enum field (`0A000`, follow-ons).

### 1.1 `ALTER TYPE … ADD VALUE`

`ALTER TYPE name ADD VALUE [IF NOT EXISTS] 'new' [BEFORE 'existing' | AFTER 'existing']`, checked
in PostgreSQL's order:

1. a name that is no user-defined type is `42704` *type "x" does not exist* — a built-in type
   name included, since `ALTER TYPE` names a catalog type (PostgreSQL agrees for a grammar alias
   such as `integer`, and says `42809` only for a built-in's catalog name such as `int4`); a
   composite type is `42809` *"c" is not an enum*.
2. a `new` label over 63 bytes is `42602`;
3. if `new` already exists: with `IF NOT EXISTS` the statement succeeds and changes nothing (PG's
   `NOTICE … skipping` is not reported — jed has no notice channel, the `CREATE TABLE IF NOT
   EXISTS` precedent); without it, `42710` *enum label "new" already exists*. This check precedes
   the neighbor check, so `ADD VALUE IF NOT EXISTS 'ok' BEFORE 'nosuch'` succeeds when `'ok'`
   exists;
4. a `BEFORE`/`AFTER` label that does not exist is `22023` *"x" is not an existing enum label*.

`ALTER TYPE` is DDL: it runs in the writer's pending catalog and commits or rolls back with its
transaction. **Deliberate divergence:** PostgreSQL forbids *using* a label added in the same
uncommitted transaction (`55P04`), an artifact of its catalog visibility rules; jed's single
writer sees its own pending catalog (CLAUDE.md §3), so the label is usable at once. Ledgered.

The other `ALTER TYPE` forms — `RENAME VALUE`, `RENAME TO`, `OWNER TO`, `SET SCHEMA`, and the
composite attribute forms — stay `0A000`. `RENAME VALUE` is a follow-on and is deliberately not
here: jed persists expressions as canonical text, so a stored `'old'::mood` (a `DEFAULT`, `CHECK`,
partial-index predicate, view body, generated column) would stop resolving after a rename; it needs
a rewrite of every persisted text first.

### 1.2 `DROP TYPE`

Shared with composite types ([composite.md §7](composite.md)): `RESTRICT` by default, `2BP01` while
a table column, a composite field, an array column or field of `mood[]`, a stored expression that
names the type in a cast or typed literal (a `DEFAULT`, `CHECK`, generation expression, index key or
predicate, or a domain's default or check), or a view depends on the type; `CASCADE` drops dependent
views, and is `0A000` while a column, field, or stored expression uses the type;
`IF EXISTS` on a missing type is a no-op; a missing type is `42704`.

## 2. Values, input and output

- **Output** (`enum_out`) is the label. In an array (`array_out`) or a composite (`record_out`) a
  label is quoted by the text rules ([array.md §7](array.md), [composite.md §8](composite.md)), as in
  PostgreSQL. `to_json` / `to_jsonb` / `row_to_json` render a label as a JSON string, and the
  text concatenation `||` (PostgreSQL's `anynonarray || text`) renders an enum operand as its
  label, like `concat` and `format`.
- **Input** (`enum_in`) accepts exactly an existing label (no trimming, no case folding); anything
  else is **`22P02`** *invalid input value for enum mood: "nope"*.
- **An untyped string literal adapts** to an enum context through `enum_in`, as it adapts to every
  other type: an `INSERT`/`UPDATE`/`MERGE`/`ON CONFLICT` value, a `DEFAULT`, a comparison or `IN` /
  `BETWEEN` / `= ANY` operand against an enum, and a `CASE` / `COALESCE` / `GREATEST` / `LEAST` /
  `VALUES` / set-operation column unified with an enum. A bare `NULL` adapts to the enum's NULL.
- **Casts.** `text → enum` and `varchar → enum` are explicit casts that run `enum_in` per row;
  `enum → text` and `enum → varchar(n)` are explicit casts that render the label (truncated to `n`
  by the varchar rule). Like every cast to `text` in jed, `enum → text` is explicit only
  ([types.md §5](types.md)). Both directions are **stable**, as PostgreSQL's `enum_in` / `enum_out`
  are, so `(m::text)` in an index expression is `42P17`. Every other cast to or from an enum — an
  integer, another enum type, a composite — is **`42846`** *cannot cast type mood to color*, as in
  PostgreSQL. A cast of an enum to its own type is the identity. One level down, `text[] → mood[]`
  (`enum_in` per element, so `ARRAY['ok', 'sad']::mood[]` works) and `mood[] → text[]` (each label)
  are the element-wise array casts; they are stable too. Any other array cast with an enum element is
  `42846`.
- **Parameters.** A bind parameter in an enum context takes a text argument, parsed by `enum_in`
  (`22P02` for a string that is no label): a comparison operand or an assignment slot, and a `CASE`
  result arm or a `COALESCE` / `GREATEST` / `LEAST` argument whose expression unifies to the enum
  (`COALESCE($1, 'sad'::mood)`), as PostgreSQL infers it ([api.md](api.md) §5; corpus
  `suites/params/enum_params.test`).

## 3. Representation: the stable sort key

PostgreSQL stores an enum value as the label's OID and orders through a per-label `float4`
`enumsortorder` that it renumbers when an insertion runs out of precision; its B-tree compares
through a catalog lookup, so renumbering moves no key. jed's keys are compared by `memcmp`
([encoding.md §1](encoding.md)), so an order that could be renumbered would force every enum key to
be rewritten. Instead each label is given, once, an immutable **sort key**: a byte string whose
unsigned byte order is the declaration order, and a new label is given a key strictly between its
neighbors' keys. Such a key always exists, so `ADD VALUE` never touches existing labels, rows, or
keys.

**The sort key.** A byte string of **1 to 255 bytes**, every byte in `0x01 … 0xFF`, whose **last
byte is not `0x01`**. Keys compare by unsigned bytes, a proper prefix first. (Reading byte `b` as
the base-255 digit `b − 1`, a key is a fraction in (0, 1) with no trailing zero digit; the no-`0x01`
rule is what makes a key between any two keys always exist.)

The sort key is internal: it never reaches SQL, but it is the stored value (§4) and the key
(§5), so the algorithm that assigns it is a **compatibility pin** ([spec-tiers.md](spec-tiers.md)):
every core assigns byte-identical keys. `key_between(lo, hi)` gives the key of a label placed after
`lo` and before `hi` (either may be absent):

```
key_between(none, none) = [0x80]
key_between(lo,   none) = after(lo)                 -- append
key_between(none, hi  ) = before(hi)                -- prepend
key_between(lo,   hi  ) = midpoint(lo, hi)          -- lo < hi

after(k):    k[0] < 0xFF  →  [k[0] + 1]
             k[0] = 0xFF  →  [0xFF] ‖ (k.len > 1 ? after(k[1..]) : [0x80])

before(k):   k[0] ≥ 0x03  →  [k[0] − 1]
             k[0] = 0x02  →  [0x01, 0x80]
             k[0] = 0x01  →  [0x01] ‖ before(k[1..])        -- k[1..] is a valid key

midpoint(lo, hi):
    pad(i) = i < lo.len ? lo[i] : 0x01                       -- lo read with trailing zero digits
    n      = the least i with pad(i) ≠ hi[i]                 -- exists, and n < hi.len
    a, b   = pad(n), hi[n]                                    -- a < b
    b − a ≥ 2          →  hi[0..n] ‖ [⌊(a + b) / 2⌋]
    hi.len > n + 1     →  hi[0..n+1]                          -- b = a + 1
    otherwise          →  hi[0..n] ‖ [a] ‖ (n + 1 < lo.len ? after(lo[n+1..]) : [0x80])
```

`CREATE TYPE … AS ENUM (l₀, …, lₙ₋₁)` assigns `k₀ = [0x80]` and `kᵢ₊₁ = after(kᵢ)` — the same keys
appending the labels one at a time gives. `ADD VALUE 'x'` with no position appends after the last
label (or takes `[0x80]` in an empty enum); `BEFORE 'y'` takes `key_between(predecessor of y, y)`
and `AFTER 'y'` takes `key_between(y, successor of y)`, an absent neighbor passed as `none`.

Appends cost one key byte per 128 labels (`80`, `81`, …, `FF`, `FF 80`, …), so an enum of tens of
thousands of appended labels keeps keys short; insertions at one spot cost about one byte per seven.
A label whose key would exceed 255 bytes is **`54000`** *enum "mood" has no room for a new label
here* — reachable only after well over a thousand insertions at the same position. PostgreSQL never
fails there (it renumbers); this bound is the price of never rewriting a key, and is ledgered.
Worked vectors are in [../encoding/enum.toml](../encoding/enum.toml) (`key_between` table).

**In memory**, an enum value is the pair *(label, sort key)*, shared from the type's label table, so
decoding a stored value allocates nothing. Equality, hashing (`DISTINCT`, `GROUP BY`, hash joins)
and ordering use the sort key alone; rendering uses the label. Only values of one enum type are
ever compared (§6), so two types' keys never meet.

## 4. Catalog and value bytes (`format_version` 57)

Full byte layout in [../fileformat/format.md](../fileformat/format.md); the shape:

- **Enum-type entry — catalog group `8`**, keyed by the type's name like a composite (group `1`).
  Its body is `label_count u32`, then per label **in sort-key order**: `label_len u8` + the label's
  UTF-8, `sort_key_len u8` + the sort key. A reader rejects (`XX001`) a label over 63 bytes or not
  UTF-8, a duplicate label, a malformed sort key (§3), keys not strictly ascending, and an enum whose
  name is also a composite type's name.
- **Type code `21` = enum**, followed by `u16 name_len` + the enum type's name, wherever a type is
  persisted: a column (after the flags byte, as composite code `14`), a composite field, and an array
  element descriptor (`mood[]`) — the structural codes of a type reference
  ([format.md *Type reference*](../fileformat/format.md), v74). The name must name an enum-type entry (else `XX001`). An enum column
  takes the composite column's flag rules: `not_null`, and `default_is_expr` (with `is_generated`)
  followed by the expression text after the name. A default on an enum column is always an expression
  default (never a stored constant value), and its text is the default's canonical token text as
  written, exactly as for a composite column: `DEFAULT 'ok'` stores `'ok'`, which reads as the column's
  enum each time the default is applied (an untyped literal adapting to its column, §2).
  `ALTER COLUMN … TYPE mood` over a column with a constant default converts that value and stores it
  as the expression default of its label's literal (`'ok'`; a NULL result leaves no default).
- **Value codec body**: `sort_key_len u8 ‖ sort key` behind the shared presence tag. A stored key
  that names no label of the column's type is `XX001`. In a leaf, an enum column is a variable-length
  column like `bytea` (format.md *Leaf node*).
- **View dependencies** record an enum the body names or outputs exactly as a composite
  (`dep_kind 3`, [views.md §6.2](views.md)).

`ADD VALUE` rewrites only the enum's own catalog entry (catalog-tree.md §3.3: one put). A reader
loads every enum-type entry **before** the other catalog entries (group `8` sorts after the table definitions in key order, but
a table definition and a composite field name an enum), so an enum is known before anything resolves
it. In memory, a table whose columns use the enum — directly, as an array element, or through a
composite field — re-resolves its column types when `ADD VALUE` changes the label table, so its value
codec knows the new label; nothing stored changes, and a leaf written before the change still decodes
(it holds only labels both tables have).

## 5. Key encoding — `enum-sortkey-terminated`

An enum is a keyable scalar: a `PRIMARY KEY`, `UNIQUE`, ordered secondary index, foreign-key, or
composite/array key member. Its key is the sort key followed by a `0x00` terminator
([encoding.md §2.17](encoding.md)). The key bytes are `0x01 … 0xFF`, so the terminator needs no escape
and a key that is a prefix of another sorts first, as the sort key does. A nullable slot, `DESC`, and
`NULLS FIRST` compose by the ordinary §2.2/§2.16 rules.

**Access paths.** In this slice the planner treats an enum key as it treats a composite key
([composite.md §6](composite.md)): a `WHERE m = 'ok'` over an enum `PRIMARY KEY` or index scans and
filters (correct, unindexed) — no point-lookup or range pushdown, no key-set bound. A follow-on.
Uniqueness (`23505`) and foreign keys (`23503`) are enforced through the key bytes as for every key.
Likewise an equi-join on enum columns is not a hash-join key (it stays a nested loop, as a composite
join key does), and an `ON CONFLICT (m <opclass>)` inference names an enum column's B-tree operator
class as `enum_ops` (PostgreSQL's name). An index **expression** of an enum result keys like an enum
column; `(m::text)` is `42P17` (§2, the cast is stable).

## 6. Comparison, ordering, functions

- `=`, `<>`, `<`, `<=`, `>`, `>=`, `IS [NOT] DISTINCT FROM`, `BETWEEN`, `IN`, `= ANY` / `ALL`
  compare two values of the **same** enum type by sort key. An enum against another enum type or a
  typed non-enum operand (`m = 'ok'::text`) is **`42883`** *operator does not exist: mood = text*.
  Comparing row constructors adapts each bare string literal against its opposite enum field,
  in either direction. Thus `(m, n) = ('ok', 'sad')` reads both labels by their own enum types,
  and a label outside its enum is `22P02`.
- `ORDER BY`, `DISTINCT`, `GROUP BY`, window partitions and orders, `min` / `max`, and `array_agg`
  follow the sort key; NULL is the largest value ([encoding.md §4](encoding.md)).
- **The enum support functions** — each takes its arguments for their type only, so `NULL::mood`
  is the usual argument; an argument that is not an enum (an untyped literal included) is `42883`:
  - `enum_first(anyenum) → anyenum`, `enum_last(anyenum) → anyenum` — the first / last label, or
    **`55000`** *enum mood contains no values* for an empty enum;
  - `enum_range(anyenum) → anyenum[]` — every label in order (`{}` for an empty enum);
  - `enum_range(anyenum, anyenum) → anyenum[]` — the labels from the first argument to the second,
    inclusive; a NULL argument leaves that end open; a lower bound above the upper gives `{}`. The two
    arguments must be the same enum type (`42883` otherwise).

  They are **stable** (they read the catalog of the statement's snapshot), not strict (a NULL
  argument is the normal call), and never folded at plan time.

**Plan text and folding.** `EXPLAIN` renders an enum constant as its quoted label (`'ok'`), like every
other typed constant, and an enum cast as `cast(x as mood)` (or `cast(x as text)` for the label
render). An enum constant is outside the fold value domain ([planner.md §3.7](planner.md)), so a
comparison of two enum constants is evaluated, not folded. The support functions render as calls
(`enum_range(NULL)`).

**Literal adaptation, in detail.** Beside an enum operand, a bare string literal or a bind parameter
takes the enum type (`m = 'ok'`, `'sad' = ANY(moods)`, `m = $1`). In a unified expression list — the
results of a `CASE`, the arguments of `COALESCE` / `GREATEST` / `LEAST` — every bare string literal
reads as the enum when any member is of an enum type. A `VALUES` column does so in either row order (a
literal after an enum row, or literal-only rows before one). A set operation's string-literal output
column facing an enum column of the other operand takes the enum, its text read by `enum_in` when the
rows are combined. An enum compared with an untyped `NULL` is the ordinary unknown.

**Statistics.** An enum column is distribution-eligible ([statistics.md §4.1](statistics.md)): its
NDV, MCV and histogram facts key by sort key, and its histogram is a step function (no
within-bucket interpolation, like `text`).

## 7. Cost and memory

No new cost unit. A cast node, comparison, or support-function call is one `operator_eval`
([cost.md §3](cost.md)). An `enum → text` render is bounded (63 bytes) and an `enum_range` array is
bounded by the type's definition, which only DDL grows — the [cost.md](cost.md) growth-kernel table
lists neither, as it lists neither fixed-width renders nor `ROW(…)`. Memory accounting sizes an enum
value as `VALUE` plus its label's UTF-8 length ([memory.md §3](memory.md)), the size of the text it
renders.

## 8. Deliberate PostgreSQL divergences

Recorded in [../conformance/oracle_overrides.toml](../conformance/oracle_overrides.toml) where the
corpus exercises them:

1. **A duplicate label in `CREATE TYPE … AS ENUM`** is `42710` *enum label "a" already exists*,
   the code `ADD VALUE` uses. PostgreSQL reports the `pg_enum` catalog's unique index (`23505`,
   *duplicate key value violates unique constraint "pg_enum_typid_label_index"*), which names a
   catalog jed does not have.
2. **A label added in an open transaction is usable at once** (§1.1); PostgreSQL's `55P04`.
3. **The 255-byte sort-key bound** (§3): `54000` after over a thousand insertions at one position.
4. **No `NOTICE`** for `ADD VALUE IF NOT EXISTS` of an existing label (§1.1).
5. **`ALTER TYPE … RENAME VALUE` is `0A000`** (§1.1).
6. **No key pushdown** over an enum key (§5) — plan shape only; results are PostgreSQL's.

7. **Recursive CTE literal adaptation** (a follow-on). A recursive-term literal facing an enum
   anchor column needs an explicit cast (`'ok'::mood`). Without one,
   `SELECT 'sad'::mood UNION SELECT 'ok' FROM r` is `42804`.

## 9. Errors

| Failure | Code |
|---|---|
| `CREATE TYPE` of an existing type name | `42710` duplicate_object |
| A duplicate label in `CREATE TYPE … AS ENUM`; `ADD VALUE` of an existing label (no `IF NOT EXISTS`) | `42710` duplicate_object |
| A label over 63 bytes | `42602` invalid_name |
| `ALTER TYPE` / `DROP TYPE` of a missing type | `42704` undefined_object |
| `ADD VALUE` on a type that is not an enum | `42809` wrong_object_type |
| `BEFORE` / `AFTER` a label that does not exist | `22023` invalid_parameter_value |
| A string that is no label of the enum | `22P02` invalid_text_representation |
| A cast between an enum and any type but text / varchar / itself | `42846` cannot_coerce |
| Comparing an enum with another enum type or a non-enum typed value; an enum support function on a non-enum | `42883` undefined_function |
| `enum_first` / `enum_last` of an empty enum | `55000` object_not_in_prerequisite_state |
| A new label's sort key would exceed 255 bytes | `54000` program_limit_exceeded |
| `DROP TYPE` with dependents | `2BP01` dependent_objects_still_exist |
| `ALTER TYPE … RENAME VALUE` and every other `ALTER TYPE` form | `0A000` feature_not_supported |
| A corrupt enum entry or enum value in a file | `XX001` data_corrupted |
