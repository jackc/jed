# String / text scalar functions — design

> The reasoning behind jed's string-processing built-ins (PostgreSQL's "String Functions
> and Operators", PG manual §9.4). The **catalog is authoritative**
> ([../functions/catalog.toml](../functions/catalog.toml)); this doc is the *why* and the
> per-function semantics. When a decision here changes, change it in the catalog and here in
> the same edit. Read [functions.md](functions.md) §9 first — these all reuse the scalar-
> function mold (`[[operator]]`, `kind = "function"`).

## 1. Scope & shape

These are the per-row, pure, side-effect-free text functions (CLAUDE.md §13): each maps
its argument values to one output value and touches nothing else. They are all
**`kind = "function"`** rows resolved through the generic scalar path
([functions.md](functions.md) §9, `resolve_scalar_func` / `resolveScalarFunc`): the overload
is picked by argument families, the result type by the catalog `result` code, the kernel by
name, and **NULL propagates** at eval (`null = "propagates"` — any NULL argument → NULL,
short-circuited before the kernel runs). No new resolved-expression node is needed — they
ride `RExpr::ScalarFunc` / `reScalarFunc` / `scalarFunc` like `abs`/`round`. Each charges one
`operator_eval` (the uniform per-call weight) plus its arguments' own costs; repeat/padding additionally charge input/output UTF-8 byte work (cost.md §8).

PostgreSQL is the behavioral default (CLAUDE.md §1) and every one of these is oracle-pinned
against `postgres:18` — they live on the comparable surface, so the corpus rows are imported
from the live oracle (`mise run corpus:import`) and any deliberate divergence is recorded here.

## 2. The character-unit decision — code points, and the cross-core trap

PostgreSQL's character-oriented string functions count and index by **character**, which
under the server encoding `UTF8` means a **Unicode code point** — *not* a byte and *not* a
UTF-16 code unit. jed's one collation is `C` over UTF-8 ([types.md](types.md) §11), so jed
matches PG by counting **code points**:

- **Character-counting / character-indexing** functions — `length`, `char_length`,
  `character_length`, `substr`, `left`, `right`, `lpad`, `rpad`, `reverse`, `strpos`,
  `split_part`, `position`, `overlay` — operate on the code-point sequence.
- **Byte / bit functions** — `octet_length`, `bit_length` — operate on the **UTF-8 encoded
  bytes** (`bit_length = octet_length × 8`).

This is a §8 cross-core divergence hotspot. Rust `String` and Go `string` are UTF-8, so
code-point iteration is `chars()` / `for _, r := range s` and byte length is `len(s)` /
`s.len()`. **TypeScript strings are UTF-16**, so a naïve `.length` would count UTF-16 code
units (wrong for astral characters, which are a surrogate pair) and a naïve byte indexing
would be wrong everywhere non-ASCII. The TS core therefore iterates code points
(`[...s]` / `for (const ch of s)`, which the spec's iterator yields per code point) and
computes byte length / bytes through a UTF-8 encoder (`TextEncoder`). The same trap the
collation `ORDER BY` work handled (memory: *Unicode test authoring*) — the corpus exercises
an astral character (e.g. `U+1F600`) so a UTF-16-unit bug is caught.

## 3. Per-function semantics

### `length(text) → int`

The number of **characters** (code points) in the string. `length('héllo') = 5`
(é is one code point), `length('') = 0`, `length('𝄞') = 1` (one astral code point, two UTF-16
units — the TS trap). STRICT: `length(NULL) → NULL`. Result is `int` (i32); a realistic
string never exceeds the i32 range, matching PG's `int4` result. `length(bytea)` is the byte
count (§4); PostgreSQL's encoding-name 2-arg form is not implemented.

### `char_length(text) → int`, `character_length(text) → int`

SQL-standard **aliases** of `length(text)` — the same code-point count, the same kernel.
PostgreSQL exposes all three names; jed routes `char_length`/`character_length` to the
`length` kernel (the resolver aliases the name, like `power`→`pow`). The `CHAR_LENGTH(x)`
keyword-call syntax is not special-cased — they are ordinary function names.

### `octet_length(text) → int`

When the direct argument is stored verbatim, the byte and bit functions
and binary `length` can use the [stored byte count](large-values.md#20-reads-from-stored-metadata).
Character counting, conversions and other computed arguments keep their normal evaluation.

The number of **bytes** in the UTF-8 encoding — `octet_length('héllo') = 6` (é encodes as
two bytes), `octet_length('') = 0`, `octet_length('😀') = 4`. The byte counterpart of
`length`. Rust/Go take the byte length of the UTF-8 string directly (`String::len` /
`len(s)`); TS computes it through the shared UTF-8 encoder (`utf8ByteLength`), since a JS
string is UTF-16 and `.length` would be neither bytes nor code points. `octet_length(bytea)`
is the bytea's length (§4).

### `bit_length(text) → int`

The number of **bits** in the UTF-8 encoding — `octet_length × 8`. `bit_length('héllo') = 48`,
`bit_length('') = 0`. Same code path as `octet_length`, multiplied by eight.

### `substr(text, start [, count]) → text`, `substring(text, start [, count]) → text`

The **function** spelling of `SUBSTRING`; `substring` is the same function under its SQL name
(one kernel), and the special form `SUBSTRING(s FROM start FOR count)` desugars to it (§4).
1-based and **code-point indexed** (`substr('héllo', 2, 3) = 'éll'`). Two overloads:

- `substr(s, start)` — the characters from position `start` to the end of the string.
- `substr(s, start, count)` — the `count` characters starting at `start`: the window
  `[start, start+count)` intersected with the valid range `[1, n]`.

A `start ≤ 0` or past the end **clips** rather than erroring, matching PostgreSQL:
`substr('alphabet', 0, 3) = 'al'` (the window `[0, 3)` keeps positions 1–2),
`substr('alphabet', -2, 5) = 'al'`, `substr('alphabet', 100, 2) = ''`,
`substr('alphabet', 5, 100) = 'abet'`. A **negative `count`** traps **`22011`**
(`substring_error`, *"negative substring length not allowed"*) — PostgreSQL's exact code. Any
NULL argument propagates. Compute the window with saturating addition or exact arithmetic so a
huge `start + count` cannot overflow. On validated UTF-8, a reader can locate the two
boundaries directly and stop at the end of the window. Only the retained result
needs independent storage (see [typed groups](aggregates.md#15-group-by-by-ordinal--output-alias--general-expression)). PostgreSQL's `substr` accepts
`bigint` positions; jed's `integer` family accepts any width, so `substr('x', 1, 2)` (two `i32`
literals) and `substr('x', 1::i64)` both resolve directly.

### `overlay(text, new, start [, count]) → text`

The SQL standard's splice, normally spelled with its special form `OVERLAY(s PLACING new FROM start
[FOR count])` ([grammar.md](grammar.md) §56), which the parser rewrites to `overlay(s, new, start[,
count])`; the comma form is an ordinary call. The `count` characters of `s` starting at the 1-based
`start` are replaced by `new`, and `count` defaults to `length(new)`. PostgreSQL defines it, and jed
computes it, as `substr(s, 1, start − 1) || new || substr(s, start + count)`:
`overlay('abcdef' PLACING 'XY' FROM 2 FOR 3) = 'aXYef'`, `overlay('abcdef' PLACING 'XY' FROM 2) =
'aXYdef'`, `overlay('héllo' PLACING 'E' FROM 2 FOR 1) = 'hEllo'` (code points). Consequences of
that definition, all PostgreSQL's:

- A `start` past the end appends (`overlay('abc' PLACING 'X' FROM 9) = 'abcX'`), and `count = 0`
  inserts.
- A **negative `count`** is not an error: the tail starts `|count|` characters before `start`, so
  part of `s` repeats (`overlay('abc' PLACING 'X' FROM 2 FOR -5) = 'aXabc'`).
- A **`start ≤ 0`** traps **`22011`** (*"negative substring length not allowed"*): the head
  `substr(s, 1, start − 1)` has a negative length.
- A **`start + count` outside the `i32` range** traps **`22003`** (PostgreSQL's int4 overflow
  check). jed's `integer` family also admits `bigint` arguments, which PG's `int4` parameters reject
  (`42883`); the same rule applies to them — the sum, computed exactly, must lie in the `i32` range.

NULL arguments propagate. A **growth kernel** ([cost.md](cost.md) §8.1): the result can be longer
than either operand and a recursive CTE can repeat the splice, so a call with any non-constant
argument charges `scalar_byte` per UTF-8 byte of the result.

### `left(text, n) → text`

The first `n` characters (code points). A **negative** `n` returns all but the last `|n|`
characters: `left('abcde', 2) = 'ab'`, `left('abcde', -2) = 'abc'`, `left('abcde', 0) = ''`,
`left('abcde', 10) = 'abcde'`, `left('abcde', -10) = ''`. The kernel takes `chars[..end]` where
`end = clamp(n < 0 ? len+n : n, 0, len)` (a saturating add so an extreme negative `n` cannot
underflow). NULL args propagate.

### `right(text, n) → text`

The mirror of `left`: the last `n` characters (code points). A **negative** `n` returns all but
the first `|n|`: `right('abcde', 2) = 'de'`, `right('abcde', -2) = 'cde'`, `right('abcde', 0) = ''`,
`right('abcde', -10) = ''`. The kernel takes `chars[start..]` where
`start = clamp(n < 0 ? |n| : len-n, 0, len)` (`checked_neg` guards `i64::MIN` so the magnitude
cannot overflow). NULL args propagate.

### `lpad(text, length [, fill]) → text`

Pad on the **left** to `length` characters (code points) using `fill` (taken cyclically; default a
single space), truncating a longer string to its first `length` characters:
`lpad('hi', 5) = '   hi'`, `lpad('hi', 5, 'xy') = 'xyxhi'`, `lpad('hi', 1) = 'h'`,
`lpad('hi', 0) = ''`, `lpad('hi', 5, '') = 'hi'` (an empty fill cannot pad). NULL args propagate.

**Resource bound (CLAUDE.md §13).** `lpad`/`rpad` (and `repeat`) *amplify* — a small input can
request a huge output — so a `length` above `MAX_RESULT_CHARS` (PostgreSQL's `MaxAllocSize`,
`0x3FFFFFFF`) traps **`54000`** (`program_limit_exceeded`, *"requested length too large"*), exactly
PostgreSQL's requested-character backstop. In addition, the UTF-8 result byte size
is checked against the same cap before construction. Input/output byte work is charged
and guarded, then output bytes are admitted against `max_scalar_bytes` (cost.md §8, memory.md).

### `rpad(text, length [, fill]) → text`

The right-hand mirror of `lpad`: pad/truncate on the **right**. `rpad('hi', 5) = 'hi   '`,
`rpad('hi', 5, 'xy') = 'hixyx'`, `rpad('hello', 3) = 'hel'`. Shares the `pad_chars` kernel
(`left = false`) and the same `54000` length cap. NULL args propagate.

### `btrim(text [, characters]) → text`

The **function** spelling of `TRIM(BOTH characters FROM text)`: remove from **both** ends the
longest run of characters that each appear in the `characters` **set** (a set of code points, *not*
a substring; default a single space). `btrim('xxhixx', 'x') = 'hi'`, `btrim('  hi  ') = 'hi'`,
`btrim('héllo', 'ho') = 'éll'`, `btrim('abc', '') = 'abc'` (an empty set trims nothing). The shared
`trim_chars` kernel builds a code-point set and walks each chosen end; `ltrim`/`rtrim` reuse it with
one side disabled. NULL args propagate.

### `ltrim(text [, characters]) → text`

Like `btrim` but trims only the **leading** (left) run — the function form of
`TRIM(LEADING characters FROM text)`. `ltrim('xxhixx', 'x') = 'hixx'`, `ltrim('  hi  ') = 'hi  '`.
Reuses `trim_chars` with `do_right = false`. NULL args propagate.

### `rtrim(text [, characters]) → text`

Like `btrim` but trims only the **trailing** (right) run — the function form of
`TRIM(TRAILING characters FROM text)`. `rtrim('xxhixx', 'x') = 'xxhi'`, `rtrim('  hi  ') = '  hi'`.
Reuses `trim_chars` with `do_left = false`. NULL args propagate.

### `replace(text, from, to) → text`

Replace every (non-overlapping) occurrence of the **substring** `from` with `to`:
`replace('abcabc', 'bc', 'X') = 'aXaX'`, `replace('aaa', 'a', 'bb') = 'bbbbbb'`. This is plain
substring replacement, so the per-core built-ins (`str::replace` / `strings.ReplaceAll` /
`String.replaceAll`) agree byte-for-byte — **except** for an **empty `from`**: all three would
splice `to` at every character boundary (`'abc' → 'XaXbXcX'`), whereas PostgreSQL replaces nothing
(`replace('abc', '', 'X') = 'abc'`). The kernel therefore special-cases an empty `from` to return the
string unchanged. NULL args propagate.

### `translate(text, from, to) → text`

A per-**character** mapping (unlike `replace`'s per-substring): each character of the string that
occurs in `from` is replaced by the character at the **same position** in `to`, or **deleted** if
`to` is shorter than `from`. A character's *first* occurrence in `from` wins.
`translate('12345', '14', 'ax') = 'a23x5'`, `translate('12345', '143', 'ax') = 'a2x5'` (`3` maps to
the absent third `to` position, so it is deleted), `translate('abc', 'aa', 'xy') = 'xbc'`. The shared
`translate_chars` kernel builds a code-point map (`char → Some(replacement) | None` for delete) and
rewrites the string. NULL args propagate.

### `repeat(text, n) → text`

The string concatenated `n` times; `n ≤ 0` yields `''`. `repeat('ab', 3) = 'ababab'`,
`repeat('héllo', 2) = 'héllohéllo'`. Like `lpad`/`rpad` it **amplifies**, so a result whose **byte**
size (`n · byte_length(s)`) would exceed `MAX_RESULT_CHARS` (PG's `MaxAllocSize`) traps **`54000`**
(`program_limit_exceeded`) — the cap is computed without overflowing (`checked_mul` / a division-form
bound). The byte-size basis (not code points) matches `len(s)` / `s.len()` / `utf8ByteLength(s)`
across cores, so the cap fires identically. NULL args propagate.

### `reverse(text) → text`

The characters (code points) in reverse order: `reverse('abc') = 'cba'`, `reverse('héllo') = 'olléh'`.
Reverses the **code-point** sequence, not the bytes nor the UTF-16 units — so an astral character
stays intact (`reverse('a😀b') = 'b😀a'`; a naïve TS `s.split('').reverse()` would break the
surrogate pair, the §2 trap). NULL args propagate.

### `strpos(text, substring) → int`, `position(text, substring) → int`

The function spelling of `POSITION(substring IN string)`: the 1-based **character** (code-point)
position of the first occurrence of `substring`, or `0` if absent; an empty substring is `1`.
`strpos('high', 'ig') = 2`, `strpos('héllo', 'llo') = 3`, `strpos('abc', 'x') = 0`. Each core finds
the match's **byte** (or UTF-16-unit, in TS) offset with its native search, then converts to a
code-point position by counting the code points in the prefix — so the result is the same character
position cross-core regardless of the encoding the search uses. NULL args propagate.

The special form `POSITION(substring IN string)` ([grammar.md](grammar.md) §56) desugars to
`position(string, substring)` — the operands swap — which shares the `strpos` kernel (so EXPLAIN
prints it as `strpos`). As in PostgreSQL, the unquoted `position(a, b)` is a syntax error (`42601`);
`"position"(string, substring)` is the callable spelling.

### `split_part(text, delimiter, n) → text`

Split the string on the substring `delimiter` and return the `n`-th field (1-based). A **negative**
`n` counts from the end (PostgreSQL 14+): `split_part('a,b,c', ',', 2) = 'b'`,
`split_part('a,b,c', ',', -1) = 'c'`. An out-of-range field is `''`; `n = 0` traps **`22023`**
(*"field position must not be zero"*). An **empty delimiter** treats the whole string as a single
field — `split_part('a,b,c', '', 1) = 'a,b,c'` (the per-core `split("")` built-ins would instead
split into characters, a cross-core trap, so it is special-cased). For a non-empty delimiter the
field boundaries are a literal substring split, identical across cores. NULL args propagate.

### `starts_with(text, prefix) → boolean`

True iff the string begins with `prefix` (an empty prefix is always true):
`starts_with('abcde', 'abc') = true`, `starts_with('abc', 'bc') = false`. A plain prefix check
(`str::starts_with` / `strings.HasPrefix` / `String.startsWith`), encoding-agnostic, so the three
cores agree directly. NULL args propagate. (jed has no `^@` operator spelling; the function is the
only surface.)

### `ascii(text) → int`

The Unicode **code point** of the first character; the empty string is `0`. `ascii('x') = 120`,
`ascii('é') = 233`, `ascii('😀') = 128512` (the full astral code point — TS uses `codePointAt(0)`,
not `charCodeAt`, so it returns `128512` rather than the high surrogate). The inverse of `chr`.
NULL propagates.

### `chr(int) → text`

The one-character string for a Unicode code point: `chr(65) = 'A'`, `chr(233) = 'é'`,
`chr(128512) = '😀'`. The inverse of `ascii`. PostgreSQL's error split is matched exactly (the
corpus pins the SQLSTATE, not the message):

- a **negative** code point traps **`22023`** (*"character number must be positive"*);
- **`0`** traps **`54000`** (*"null character not permitted"*);
- a value **above `U+10FFFF`** traps **`54000`** (*"requested character too large for encoding"*);
- a **UTF-16 surrogate** (`U+D800..U+DFFF`, which has no scalar value — `char::from_u32` returns
  `None`) traps **`54000`** (*"requested character not valid for encoding"*).

jed's `integer` family accepts any width, so `chr` takes an `i64`; the range checks bound it before
constructing the character. NULL propagates.

### `initcap(text) → text`

Uppercase the first character of each **word** and lowercase the rest, where a word is a maximal run
of alphanumeric characters: `initcap('hello world') = 'Hello World'`,
`initcap('hi-THERE_now') = 'Hi-There_Now'`, `initcap("o'brien") = "O'Brien"`,
`initcap('123abc def') = '123abc Def'` (a leading digit is the word's first character, so the `a` is
not uppercased).

**Deliberate divergence — ASCII word classification (§2 trap avoidance).** jed classifies word
boundaries by **ASCII alphanumerics** (`[A-Za-z0-9]`) and folds **ASCII case** only. This is
fully deterministic and cross-core-identical. Full Unicode alphanumeric classification is *not* used
because the three cores' runtimes carry different Unicode versions (`char::is_alphanumeric` in Rust
std vs Go's `unicode` vs Node's `\p{}`), which would reintroduce the cross-core Unicode-version
divergence the collation work fought (CLAUDE.md §8; the ICU trap). The consequence: a **non-ASCII
letter is treated as a word boundary** rather than a word character — it passes through unchanged
and the ASCII letter after it starts a new word — so `initcap('école')` is `'éCole'` (the `é` is
left alone and the `c` is uppercased as a word start) where PostgreSQL gives `'École'`. PostgreSQL
agrees for **ASCII** input, which the oracle corpus exercises; the non-ASCII titlecasing (full
Unicode word classification + a loaded-bundle case fold, like `lower`/`upper`) is a deferred
refinement — `initcap` does **not** consult the loaded property section today, even when one is
loaded, because the bundle carries case mappings only and no alphanumeric classification
([collation.md §16](collation.md)). NULL propagates.

### `to_hex(int) → text`

The hexadecimal representation (lowercase, no leading zeros): `to_hex(255) = 'ff'`, `to_hex(0) = '0'`,
`to_hex(2147483647) = '7fffffff'`. A negative value renders its **64-bit two's-complement** bit
pattern (`to_hex(-1::i64) = 'ffffffffffffffff'`) — each core casts the `i64` to `u64` and formats
(`{:x}` / `FormatUint(…,16)` / `BigInt.asUintN(64,…).toString(16)`), so the rendering is identical
cross-core.

**Width note.** PostgreSQL has `to_hex(int4)` and `to_hex(int8)`; for a negative value they render
the 32- and 64-bit patterns respectively (`to_hex(-1) = 'ffffffff'`, `to_hex(-1::bigint) =
'ffffffffffffffff'`). jed renders at **`i64` width uniformly** (= PG's `to_hex(bigint)`), so
`to_hex(255)` matches PG for any positive value, and a negative test pins against `::bigint` so both
sides use 64 bits; a negative *narrower* value — a column, or a bare literal, which is `i32` as in
PostgreSQL (types.md §6) — renders 64 bits in jed vs PG's 32 (`to_hex(-1)` is `ffffffffffffffff`
in jed, `ffffffff` in PG), a consequence of jed's i64-uniform `to_hex`, documented here.
NULL propagates.

### `encode(bytea, format) → text` and `decode(text, format) → bytea`

The inverse pair that converts between `bytea` and `text` in one of three formats — `hex`, `base64`,
`escape` — matching PostgreSQL. The format name is matched **ASCII-case-insensitively**
(`'BASE64'`, `'Hex'` — PostgreSQL's `pg_strcasecmp`); an **unrecognized format** traps **`22023`**
(*"unrecognized encoding"*, quoting the name as written). NULL args propagate. These are dependency-free, hand-written codecs (§14: base64 is
RFC-4648-standardized so it agrees byte-for-byte across cores; jed hand-writes it rather than taking
three different library deps).

- **`hex`** — two lowercase hex digits per byte. `encode('\x616263'::bytea, 'hex') = '616263'`;
  `decode` reads pairs of hex digits (case-insensitive), skipping a space, tab, newline, or
  carriage return **between** pairs only (PostgreSQL's `hex_decode_safe`, the same decoder as bytea
  hex input — [types.md](types.md) §13), erroring `22023` on an odd digit count (*"invalid
  hexadecimal data: odd number of digits"*) or an invalid digit — whitespace inside a pair or any
  other character (*"invalid hexadecimal digit: "<c>""*).
- **`base64`** — RFC 4648, and on *encode* PostgreSQL's `pg_base64_encode` layout: a `\n` after
  every **76 characters** of full 3-byte groups — **including after the last full line** when the
  full groups end exactly on one (57·k input bytes: `encode(repeat('a', 57)::bytea, 'base64')` is
  77 characters) — and then the padded partial group, which never takes a newline; *decode* is
  PostgreSQL's `pg_base64_decode` state machine over 4-symbol groups: a space, tab, newline, or
  carriage return is skipped anywhere (PostgreSQL's set — a form feed or vertical tab is an
  invalid symbol); an input ending mid-group (`'YQ'`, `'YWJ'`, `'YQ='`) is `22023` *"invalid base64
  end sequence"*; `=` is legal only at position 2 or 3 of the first padded group (`22023`
  *"unexpected "=" while decoding base64 sequence"* otherwise: `'='`, `'YWJj='`, `'YQ==='`), and
  once padding has begun any further symbol — more `=` or even an alphabet character — is
  zero-valued filler (`'YW=j'` → `\x61`, `'YQ==YQ=='` → `\x6161`, as PostgreSQL); a symbol outside
  the alphabet is `22023` *"invalid symbol "<c>" found while decoding base64 sequence"* (the whole
  code point); dangling low bits are dropped (`'AB=='` → `\x00`). `encode('\x616263'::bytea,
  'base64') = 'YWJj'`. (The corpus pins short values directly and the 76-char wrap via `length`,
  since the harness cannot carry an embedded newline in an expected row;
  `suites/expr/bytea_base64_strict.test`.)
- **`escape`** — a printable byte (`0x01`–`0x7f`) is emitted **verbatim** (including control bytes
  like tab/newline), a **backslash** (`0x5c`) is doubled, a **NUL** (`0x00`) becomes `\000`, and a
  **high-bit byte** (`0x80`–`0xff`) becomes `\` + a 3-digit **octal**. `encode('\x00ff41'::bytea,
  'escape') = '\000\377A'`. (This matches PostgreSQL's `bytea_output`-independent escape codec, not
  the `\x…` hex output form.) `decode` reverses it.

### `encode(bytea, format) → text`

The encode half of the pair above.

### `decode(text, format) → bytea`

The decode half — `decode(encode(b, fmt), fmt) = b` for each format. `hex` and `base64` **ignore
a space, tab, newline, or carriage return** (`hex` only between digit pairs; so `decode` round-trips the 76-char-wrapped base64 `encode` produces); a malformed
hex/base64 string traps `22023`. `escape` decodes over the input's UTF-8 bytes (`\\` → backslash,
`\nnn` for exactly three octal digits ≤ 255 → that byte, any other byte verbatim); a malformed escape
(a lone/short backslash, or an octal > 255) traps **`22P02`** — PostgreSQL's distinct code for the
escape codec. The same escape decoder is bytea's text input for any string not beginning with `\x`
([types.md](types.md) §13), as PostgreSQL's `byteain` and `decode(…, 'escape')` agree. The corpus
exercises decode through `encode(decode(…), …)` round-trips (decode returns `bytea`, which jed
renders `\x…`). NULL args propagate.

### `quote_literal(text) → text`, `quote_ident(text) → text`, `quote_nullable(text) → text`

The PostgreSQL quoting helpers for building SQL text.

- **`quote_literal(s)`** wraps `s` as a SQL **string literal**: surrounded by single quotes, each
  internal `'` doubled; if `s` contains a backslash, each `\` is doubled and the literal is
  `E`-prefixed. `quote_literal('abc') = '''abc'''`, `quote_literal("O'Reilly") = '''O''''Reilly'''`,
  `quote_literal('a\b') = 'E''a\\b'''`. STRICT — `quote_literal(NULL) = NULL`.
- **`quote_nullable(s)`** is `quote_literal` except it is **non-strict**: `quote_nullable(NULL)`
  returns the four-character text `NULL` (not a SQL NULL). It is the one string function with the
  `none` NULL discipline — the eval does **not** short-circuit a NULL argument, so the kernel sees it.
- **`quote_ident(s)`** wraps `s` as a SQL **identifier**, exactly as PostgreSQL's `quote_identifier`:
  returned unchanged if it is a safe unquoted identifier (`^[a-z_][a-z0-9_]*$`) **and** not one of
  PostgreSQL's quoted keywords, otherwise double-quoted with each internal `"` doubled.
  `quote_ident('foo') = 'foo'`, `quote_ident('Foo') = '"Foo"'`, `quote_ident('foo bar') = '"foo bar"'`,
  `quote_ident('a"b') = '"a""b"'`, `quote_ident('select') = '"select"'`. STRICT. `format`'s `%I`
  (§6) uses the same rule.

  **The keyword list is PostgreSQL's, not jed's.** PostgreSQL quotes every keyword that is not
  *unreserved*: its reserved, column-name, and type/function-name keywords (`select`, `table`,
  `integer`, `left`, `xmltable`, …), while an unreserved keyword such as `abort` or `name` stays bare.
  jed reserves no keywords of its own ([grammar.md](grammar.md) §3), so the list exists only to give
  `quote_ident` PostgreSQL's output. It is mechanical data copied from PostgreSQL 18's `kwlist.h` into
  [../grammar/pg_keywords.toml](../grammar/pg_keywords.toml) and generated into each core
  (`pg_keywords_gen.{rs,go,ts}`, `scripts/gen_keywords.rb`, [codegen.md](codegen.md) §5); the
  lookup is an exact byte match on the already lowercase-only candidate. Quoting a keyword is never
  wrong in jed either: a quoted identifier is always an identifier.

### `like_escape(pattern, escape) → text`

Rewrites a LIKE pattern written with the escape character `escape` into the equivalent pattern
under LIKE's default `\` escape. It is what `s LIKE p ESCAPE e` desugars to — the parser emits
`s LIKE like_escape(p, e)` ([grammar.md](grammar.md) §22) — and, as in PostgreSQL, it is also
callable directly. PostgreSQL's `MB_do_like_escape`, walked by **code point**:

- **`escape = ''`** — escaping is off: every `\` is doubled, so it matches itself.
  `like_escape('a\b%', '') = 'a\\b%'`.
- **`escape = '\'`** — the pattern is returned unchanged.
- **any other single code point `c`** — left to right, with an "after escape" flag: an unescaped
  `c` becomes `\` and sets the flag; a `\` becomes `\\`, or just `\` when it directly follows an
  escape (the escaped character is then a literal backslash); every other character is copied.
  Each non-escape character clears the flag. `like_escape('a#%b\c##d#', '#') = 'a\%b\\c\#d\'`. A
  trailing `c` becomes a trailing `\`, so the matcher's lazy trailing-escape 22025 still applies.
- **two or more code points** — **22025** *invalid escape string* (PostgreSQL's code and message;
  its hint, "Escape string must be empty or one character.", is not carried — error-fields.md
  §11). Counted in code points, so `like_escape('a😀%', '😀') = 'a\%'` — the TS core must not use
  UTF-16 `.length`. An empty `pattern` is still checked: `like_escape('', 'xy')` is 22025.

STRICT: a NULL `pattern` or `escape` is NULL, with no error. A **growth kernel** ([cost.md](cost.md)
§8.1): the result is at most twice the pattern, but nested calls double again, so a call with any
non-constant argument charges `scalar_byte` per result byte; an all-constant call charges only its
`operator_eval`.

## 4. Binary string (bytea) functions

PostgreSQL's binary-string surface (manual §9.5) over `bytea`. Every function counts and indexes
**bytes**, so the §2 code-point trap does not arise: each core works on its native byte buffer. All
are STRICT and ride the scalar-function mold (§1), except `||`, which has its own resolver route.

- **`length(bytea)`, `octet_length(bytea)` → int** — the byte count. **`bit_length(bytea)` → int**
  — bytes × 8. These are bytea overloads of the §3 names, sharing their kernels (the kernel branches
  on the value). `length(bytea '\x68c3a96c6c6f') = 6`, while `length('héllo') = 5`.
- **`bytea || bytea` → bytea** — the operands' bytes appended (PG's `byteacat`). `||` is resolved
  by hand ([array-functions.md](array-functions.md) §8): after the jsonb route, a **bytea operand
  with no array operand** routes to bytea concatenation, which re-resolves both operands with a
  bytea hint. So a bare string literal decodes as `bytea` input (`b || '\x02'`) and an untyped
  NULL keeps the operator bytea (`b || NULL` is a NULL `bytea`), as in PostgreSQL. A `bytea[]`
  operand stays on the array overloads (`ARRAY[b] || b` is `array_append`). A **typed** `text`
  operand (`b || 'a'::text`) takes the text route instead (§5), rendering the bytea as its `\x`
  hex text, as PG's `anynonarray || text` does. Any other operand is `42883`. It is a **growth kernel** ([cost.md](cost.md) §8.1): it
  charges `scalar_byte` per output byte and is free over constant operands. EXPLAIN renders it as
  `(a || b)`.
- **`substr(bytea, start [, count])`, `substring(bytea, start [, count])` → bytea** — §3's window
  rule over bytes: the window `[start, start+count)` intersected with `[1, n]`. A start ≤ 0 or past
  the end clips, a negative count is `22011`, and `start + count` saturates. The result is a slice
  of the operand, so it charges no output bytes.
- **`SUBSTRING(x FROM start [FOR count])` / `SUBSTRING(x FOR count [FROM start])`** — the SQL
  special form ([grammar.ebnf](../grammar/grammar.ebnf) `substring_expr`). The parser rewrites it to
  `substring(x, start[, count])`, with `start = 1` when only `FOR` is given (PostgreSQL's rewrite),
  so it applies to `text` and `bytea` alike and is labelled `substring`. It is recognized only for
  an unquoted `substring` whose first argument is followed by `FROM` or `FOR`; the comma form is an
  ordinary call. A **text** `FROM` operand is PostgreSQL's regular-expression form
  `substring(text FROM pattern)`: it reaches the regex overload `substring(text, text)` ([regex.md](regex.md)
  §8e), which returns the first match's first capture group, or the whole match when the pattern
  has no group, and NULL on no match. Overload choice follows [functions.md](functions.md) §9.1: an
  untyped second argument (a bare string literal, `NULL`, or `$N`) prefers `text`, so
  `SUBSTRING('hello' FROM '2')` is a regex search (NULL, as in PostgreSQL), while `FROM 2` is the
  position form. Three text operands (`SUBSTRING(s FROM p FOR esc)`, or the standard spelling
  `SUBSTRING(s SIMILAR p ESCAPE esc)`) reach the SQL-standard `SIMILAR` overload `substring(text,
  text, text)` ([regex.md](regex.md) §8f): `p` must match all of `s`, and the result is the text
  between its two `esc"` separators.
- **`get_byte(bytea, n)` → int** — the `n`-th byte, **0-based**, as an unsigned 0–255. An index
  outside `[0, length − 1]` (negative, or any index into an empty value) traps **`2202E`** with
  PostgreSQL's message, `index n out of valid range, 0..length−1` (`0..-1` for an empty value).
  jed's `integer` family also accepts a `bigint` index, which PG's `int4` parameter rejects
  (`42883`); such an index is always out of range.
- **`set_byte(bytea, n, newbyte)` → bytea** — a copy with the `n`-th byte replaced by the **low 8
  bits** of `newbyte`: PostgreSQL stores the `int` into an `unsigned char`, so `256` writes `0` and
  `-1` writes `255`. The index rule and `2202E` message are `get_byte`'s.
- **`get_bit(bytea, n)` → int** — bit `n` as `0` or `1`, numbered **least-significant bit first**
  within each byte: bit `n mod 8` of byte `n / 8`, so `get_bit(bytea '\x0102', 9) = 1`. The index is
  a `bigint` in PostgreSQL too. An index outside `[0, length × 8 − 1]` traps **`2202E`**,
  `index n out of valid range, 0..length×8−1`.
- **`set_bit(bytea, n, newbit)` → bytea** — a copy with bit `n` set to `newbit`. The index is
  checked first (`2202E`, as `get_bit`), then `newbit` must be `0` or `1`, else **`22023`** *new bit
  must be 0 or 1* — PostgreSQL's order and messages.
- **`overlay(bytea, new, start [, count])` → bytea** and its special form `OVERLAY(b PLACING new
  FROM start [FOR count])` — §3's splice over bytes, with `count` defaulting to `length(new)` in
  bytes: `overlay(bytea '\x0102030405' PLACING bytea '\xaabb' FROM 2 FOR 3) = \x01aabb05`. The same
  `22011` / `22003` rules apply. A **growth kernel** charging the result's byte length.
- **`position(bytea, substring)` → int** and its special form `POSITION(substring IN bytea)` — the
  1-based **byte** position of the first occurrence, `0` if absent, `1` for an empty substring
  (PostgreSQL's `byteapos`); the bytea branch of the `strpos` kernel (§3).
- **`btrim(bytea, bytes)`, `ltrim(bytea, bytes)`, `rtrim(bytea, bytes)` → bytea** — remove from
  both ends / the start / the end the longest run of bytes that each occur in the **set** `bytes`
  (`btrim(bytea '\x0001020100', bytea '\x0001') = \x02`). An empty set trims nothing. There is no
  one-argument bytea form (`42883`, as in PostgreSQL). The result is a slice of the operand, so it
  charges no output bytes.

- **`md5(text)`, `md5(bytea)` → text** — the RFC 1321 digest as 32 lowercase hex digits
  (`md5('abc') = 900150983cd24fb0d6963f7d28e17f72`). A text argument is hashed as its **UTF-8
  bytes**, so `md5('héllo') = md5(bytea '\x68c3a96c6c6f')`; the TS core encodes its UTF-16 string
  first. A bare literal or untyped NULL resolves to the text overload (functions.md §9.1), as PG's
  unknown-literal rule picks the string category. The result carries the argument's collation like
  any text-result function.
- **`sha224(bytea)`, `sha256(bytea)`, `sha384(bytea)`, `sha512(bytea)` → bytea** — the FIPS 180-4
  digest as raw bytes: 28, 32, 48, or 64 bytes. There is no text overload: a bare literal is read
  as bytea input (`sha256('abc')`), and a `text` value is `42883`, as in PostgreSQL. Render the
  digest with `encode(…, 'hex')`.

  The digests come from a vetted library in each core, never a hand-rolled algorithm (CLAUDE.md §14
  clause 3): Go's standard library (`crypto/md5`, `crypto/sha256`, `crypto/sha512`), RustCrypto's
  `md-5` and `sha2` crates, and `@noble/hashes` in TS, which is pure JavaScript and synchronous in
  Node and the browser alike (WebCrypto's `digest` is async-only, so it cannot serve a synchronous
  evaluator). Both algorithms are standardized, so the cores agree byte-for-byte without a shared
  fixture beyond the corpus's published test vectors. The output has a constant size, so these
  charge only `operator_eval` ([cost.md](cost.md) §8.1 *Not covered*).

`set_byte` and `set_bit` return a value exactly the size of their operand, so like the slices they
are not growth kernels and charge only their `operator_eval` ([cost.md](cost.md) §8.1 *Not
covered*): applying them again cannot grow a value.

A bare string literal fills a `bytea` slot when no overload takes it as `text` (functions.md
§9.1): `get_byte('\x0102', 1) = 2`, `encode('\x01', 'hex') = '01'`, `sha256('abc')` hashes the three
bytes `abc`, and `position('\x02' IN b)` matches a bytea `b`. A literal is read as bytea input, so
`'\x…'` is hex and anything else the escape format. Where a `text` overload exists the literal stays
text: `md5('\x01')` hashes the four characters `\x01`, and `length('\x01') = 4`. A `text`-typed value
is never converted: `sha256('abc'::text)` is `42883`, as in PostgreSQL. `||` resolves by hand
(above) and adapts a literal through its operand hint.

## 5. Text concatenation (`||`)

PostgreSQL's string concatenation operator (manual §9.4): **`text || text` → text** (`textcat`),
plus its **`anynonarray || text`** and **`text || anynonarray`** (`anytextcat` / `textanycat`), which
render the non-text operand through its output function: `'a' || 1 = 'a1'`, `true || 'x' = 'truex'`.
The catalog row is the single `(text, text) → text` `concat` row; the mixed forms are the resolver's
desugaring, below. STRICT: a NULL operand is a NULL result.

**Routing.** `||` is resolved by hand ([array-functions.md](array-functions.md) §8.1). With no
**typed array** operand, it is text concatenation when **either operand is text-like**: typed `text`
(including `varchar`), a **bare string literal**, or an **untyped NULL / `$N` parameter** — the latter
two are PG's `unknown`, which prefers `text`. Order matters, and each step matches PostgreSQL:

1. A `jsonb` operand routes to jsonb concatenation, and a `bytea` operand (with no array operand) to
   bytea concatenation (§4) — *unless the other operand is typed text*: PG resolves `jsonb || text`
   and `bytea || text` to its `anynonarray || text`, so the jsonb/bytea operand renders as text
   (`'{"a":1}'::jsonb || 'x'::text = '{"a": 1}x'`). A bare literal still adapts to the jsonb / bytea
   operand (`j || '{"b":2}'` merges; `j || 'x'` is `22P02`).
2. A typed array operand keeps the array overloads (`ARRAY['a'] || 'b'::text` appends).
3. Otherwise text concatenation, or `42883` when neither operand is text-like (`1 || 2`,
   `json || json`, `1 || 2 || 'x'` — PG's left-associative `(1 || 2)` fails first).

So a bare NULL with a non-text operand is text, not an array: **`NULL || 1` and `1 || NULL` are a
NULL `text`**, as in PG (before this slice jed resolved them to `array_append` / `array_prepend`).
A bare literal is not text until resolved, so `'{1}' || 1 = '{1}1'`.

**The non-text operand** converts through the explicit `x::text` cast ([types.md](types.md) §5) —
the same rendering a result cell shows (decimal keeps its scale, bytea is `\x` hex, jsonb is
canonical, json verbatim). Its volatility is the cast's: a `timestamptz` operand renders in the
session zone, so `a || ts` is STABLE and an index expression over it is `42P17`; any other built-in
scalar stays immutable (PG reaches the same answer by inlining `anytextcat` into `$1::text || $2`).
A composite or range operand is `0A000`, the deferred cast surface. A NULL or `$N` operand is
re-resolved with a `text` hint, so a parameter is declared `text` (an integer binding is `42804`).

The kernel appends the two operands' characters. It is a **growth kernel** ([cost.md](cost.md)
§8.1): with any non-constant operand it charges `scalar_byte` per output UTF-8 byte, after the
operands (and any text cast's `operator_eval`); over constant operands it is free beyond its own
evaluation. Recursion that doubles a value is therefore bounded by a cost ceiling. EXPLAIN renders
it as `(a || b)`, with a non-text operand under its cast (`('a' || cast(1 as text))`). Collation
derivation is unchanged: `||` combines its operands' derivations (collation.md), so two
conflicting implicit collations are `42P21` where the result is compared or ordered.

## 6. Text-building VARIADIC functions (`concat`, `concat_ws`, `format`)

PostgreSQL's three `VARIADIC "any"` text builders (manual §9.4, §9.4.1). They are catalog rows with
`variadic = true` ([array-functions.md](array-functions.md) §12): a call is either a **spread** of
heterogeneous arguments or a single array passed with the `VARIADIC` keyword. They resolve through the
variadic resolver and evaluate on its `RExpr::Variadic` / `reVariadic` / `variadic` node.

- **`concat(VARIADIC "any") → text`** joins its non-NULL arguments' text. The spread form never
  returns NULL (`concat(NULL)` is `''`); the array form joins the non-NULL elements (row-major, any
  dimensionality), and a NULL array is NULL. `concat()` is `42883`.
- **`concat_ws(sep text, VARIADIC "any") → text`** joins the non-NULL arguments with `sep`. A NULL
  `sep` is NULL; a NULL array is NULL. `concat_ws(',')` is `42883`.
- **`format(formatstr text, VARIADIC "any") → text`** is PostgreSQL's `text_format`. A specifier is
  `%[n$][-][width]type` with `type` one of `s` (the value's text; NULL is `''`), `I` (`quote_ident`'s
  rule, §3; NULL is `22004` "null values cannot be formatted as an SQL identifier"), or `L`
  (`quote_literal`; NULL is the unquoted text `NULL`), and `%%` is one `%`. `width` is a digit run or
  `*` / `*n$`, which takes the width from an argument (NULL is 0; a negative width left-aligns). The
  `-` flag left-aligns. Padding counts characters (code points, §2). `n$` selects an argument, and a
  later unnumbered specifier continues after the last one used. Extra arguments are ignored. A NULL
  format string is NULL; a NULL `VARIADIC` array is no arguments. PostgreSQL's separate one-argument
  `format(text)` row is folded into the variadic row: the spread form's floor is the format string
  alone, as for the json builders.

  Errors, in scan order and with PostgreSQL's text: `22023` "unterminated format() type specifier"
  and "unrecognized format() type specifier "x"" (both with the hint `For a single "%" use "%%".`),
  "too few arguments for format()", "format specifies argument 0, but arguments are numbered from 1",
  and "width argument position must be ended by "$""; `22003` "number is out of range" for a number
  in the format string above `2147483647` or a width of `-2147483648`.

**Argument text.** Each argument the function uses renders through its type's **output text**,
the text PostgreSQL's output function produces — the result-cell rendering (a decimal keeps its
scale, bytea is `\x` hex, jsonb is canonical, a row is `record_out`). The one difference from the
`::text` cast (§5) is a boolean, which is `t`/`f` (PostgreSQL's `boolout`), not `true`/`false`.
A boolean nested in an array or row is `t`/`f` too (`{t,f}`, `(t,1)`), as in PostgreSQL's
`array_out` / `record_out`. A finite `timestamptz` at any depth renders in the session zone and charges one `timezone` unit before
rendering. `format` renders only the arguments its specifiers select. A `*` width argument of an
integer type is read directly (outside i32 is `22003`); any other type goes through the text → i32
cast, so a non-integer is that cast's `22P02` / `22003`. That cast accepts PostgreSQL 16+'s
integer input forms, so a text width of `'0x10'` or `'1_0'` reads 16 or 10, as in PostgreSQL.

**Volatility.** All three are `stable`, as PostgreSQL declares them, so none may appear in an index
expression (`42P17`).

**Cost.** One `operator_eval` per call, plus the arguments' own costs and any `timezone` units.
`concat` is a growth kernel ([cost.md](cost.md) §8.1): its result is at most its rendered
arguments, so it charges `scalar_byte` per output UTF-8 byte after building and is free over
constant operands. `concat_ws` and `format` are amplifiers: a separator repeats once per argument,
and a width or a reused positional argument multiplies its input, under the control of an operand.
`format` charges its format string's UTF-8 bytes as its input scan and guards; both then compute
the exact output size, reject one above `0x3fffffff` bytes with `54000` ("requested length too
large", where PostgreSQL fails its 1 GB allocation), charge it, guard, and reserve it against the
scalar allowance before building the result. A `format` specifier error found during the scan is
reported before the output charge.

## Resource admission for result amplification

`repeat`, `lpad`, and `rpad` charge their input and exact output UTF-8 byte work
and guard before constructing output (cost.md §8). They reserve output bytes from
the statement's finite `max_scalar_bytes` allowance (memory.md), including nested
calls and repeated rows. Padding also checks the UTF-8 output byte cap, so astral
characters cannot multiply the old character cap into a multi-gigabyte allocation.
The byte cap and `54P04` budget are deliberate safety limits; returned values and
character/truncation semantics below the limits continue to match PostgreSQL.
