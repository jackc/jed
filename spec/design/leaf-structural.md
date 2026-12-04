# Leaf pages: structural size reductions

**Status: steps 1 to 7 and 9 are format v52**, in all three cores and the Ruby reference; the
normative text is [format.md](../fileformat/format.md) (*Leaf node*, *Record*, *Fan-out*). This
document is the design record: what each step saves and costs, as measured on the Go prototype
before adoption (§3 to §9, §11), and the adoption decision (§13). **Step 8, symbol tables (§10), is
not in v52**: it remains a Go-only prototype behind `JED_LEAF_SYM`, off by default, and its region
kinds (3 and 5) are reserved.

What v52 changed from the prototype described below:

- The layout byte is the **leaf flags byte**: bit 0 fixed key length, bit 1 key prefix. Narrow
  directories and key-column elision are unconditional, so they have no bit, and a v51 leaf does not
  read.
- A fixed-width `numeric(p,s)` slot (format v51) of 2, 4 or 8 bytes is eligible for base plus
  offsets (§8); it was not in the measurements. The 16-byte slot of format v61 (`19 ≤ p ≤ 38`) is
  not: its region is always plain, since the base-plus-offsets measure is 64-bit in every core
  ([decimal.md](decimal.md) §6a).
- The open point of §9 is closed: a stored row's deferred values equal its own plan's output
  ([large-values.md](large-values.md) §15.2), so a record that fits all-inline never holds a large
  form, and a decoded leaf and its page measure the same dictionary.
- The catalog loader's row-count bound is `page_count × C` (a record may store one byte).

The sections below keep the prototype's wording ("switch on", "layout bit 3").

**Correction to §4 to §7.** Until step 6 the prototype's `leafOverhead` charged each elided key
column a value directory (`1 + 2·N` bytes) it does not have, so table leaves filled 1% to 4% short.
The results in §4 to §7 were measured with that error. With it fixed, steps 1 to 5 give a 122.4 MB
file (15,596 leaves), not 126.1 MB; §8 compares against the corrected figure.

## 1. Where the bytes are

A leaf page ([../fileformat/format.md](../fileformat/format.md) *Leaf node*) spends bytes on
structure that carries no information the page does not already hold. Measured on the 188 MB test
database (1.3M rows over five tables and five indexes, 8 KiB pages, compacted; 158.2 MB of leaf
payload):

| component | bytes | share of leaf payload |
|---|---|---|
| primary-key columns stored as values as well as in the key | 14.9 MB | 9.4% |
| key directory, where every key of the tree has one length | 9.6 MB | 6.1% |
| value directories: 4-byte entries where 2 suffice | 5.6 MB | 3.5% |
| `text`/`bytea` u16 length prefix (the directory span gives the length) | 3.4 MB | 2.1% |
| presence tag on variable-width values, in pages with only plain values | 2.6 MB | 1.6% |
| key directory, variable-length keys: 4-byte entries where 2 suffice | 0.8 MB | 0.5% |
| column directory: 4-byte entries where 2 suffice | 0.2 MB | 0.2% |
| **total** | **37.1 MB** | **23.4%** |

For scale: keys are 58.7 MB of the leaf payload (37%). Shrinking the keys themselves (a shared
prefix per page) is an encoding step, outside this document.

## 2. The constraint

The split rules measure a leaf by `Σ record_size + leafOverhead(N, schema)` (format.md *Fan-out*).
A saving shrinks the file only if it lets more records into a page, so it must show up in that
formula; and the formula must stay a function of the records and the schema, or a split could no
longer be planned from record weights. So each step below is admitted only in a form that is fixed
by the schema, never by what one page happens to contain:

- Directory width is fixed by the page-size limit (64 KiB): static.
- A key's length is fixed when the key's column types are all fixed-width: static, from the schema.
- A length prefix is redundant for every inline `text`/`bytea` value: static.
- A primary-key column's value is derivable from the key when the key encoding is invertible for its
  type: static, from the schema.
- The presence tag is the exception. It distinguishes inline, compressed, and external forms, and a
  NULL from an empty string. Dropping it "when a page has only plain values" depends on the page.
  A static form needs a null bitmap for variable columns and a per-region list of the non-plain
  values, each charged to its own record. Its net saving is smaller than the 1.6% above.

## 3. Step 1: 16-bit directories (prototyped)

A narrow leaf starts with a **layout byte** (`1`), then the v50 payload with every directory entry
(key directory, column directory, value directories) a big-endian `u16`. A v50 leaf's first payload
byte is the high byte of a `u32` offset and is always 0, so the layout byte tells the two apart and
both read. `record_size` is unchanged, and

```
leafOverhead(N, cols) = 1 + 2·N + 2·(K+1) + F·(1 + ceil(N/8)) + V·(1 + 2·N)
```

`RECORD_MAX` is unchanged.

**Result** on the test database:

| | v50 | narrow |
|---|---|---|
| compacted file | 187.7 MB | 168.8 MB |
| leaf pages | 23,910 | 21,501 |
| leaf payload | 150.8 MB | 139.9 MB |
| bytes written during the bulk load | 6,444 MB | 6,251 MB |

Query timings did not move outside run-to-run noise (resident and first-touch scans, point lookups,
single-row commits; one run each).

**What was run**, Go core, switch on: the unit tests; the conformance corpus; `mise run sim:sweep 1..60
all go` (1,320 traces), alone and together with the deferred-interior and CRC-32-manifest switches;
the randomized comparison test. With the switch off the unit tests pass.

**What fails with the switch on, as a layout change must:**

- golden byte comparisons (`TestWriteMatchesGoldens`, the encrypted goldens, one round-trip test);
- three unit tests that pin page counts or directory offsets;
- 8 of 752 corpus files in memory mode: seven pin a cost or an `EXPLAIN` estimate that counts pages
  (each is 1 to 3 units lower), and `resource/storage_memory.test` pins a storage-limit trip point to
  the exact page. The disk-mode corpus pass was not reached.

## 4. Step 2: primary-key columns (prototyped)

A table column is **key-derivable** when it is a primary-key member whose value body is, byte for
byte, its key encoding: the integers, `date`, `timestamp`, `timestamptz` (whose value body is already
the order-preserving sign-flipped form), `boolean`, and `uuid`. Floats and `interval` are excluded,
because their keys canonicalize. The leading run of key-derivable members of the primary key is
elided; the run stops at the first member that is not, since key offsets after it are not fixed.

- **Page.** The layout byte becomes a set of flags: bit 0 narrow directories, bit 1 key columns
  elided. An elided column keeps its column-directory entry and has an empty region.
- **Weights.** An elided column contributes 0 to `record_size`, and `leafOverhead` counts it only in
  the column directory. Both remain functions of the schema.
- **Write.** The encoder checks, for every row, that the key bytes equal the value body it is not
  storing, and refuses the page otherwise.
- **Read.** In place (§12 item 3): value `i` is bytes `[key_at, key_at + w)` of key `i`, a view of
  the stored suffix or of the shared prefix (§7). A value that crosses the prefix's end is joined from
  its two parts for the reader, as an integer where the type is one. The parser only checks that every
  key holds the column's bytes.
- A store's column types carry the key offset (`colType.keyAt`), set when the table is registered, so
  every caller of the leaf parser has it. It is set whether or not the switch is on, so any process
  reads an elided page.

**Result**, with both switches on:

| | v50 | narrow | narrow + key columns |
|---|---|---|---|
| compacted file | 187.7 MB | 168.8 MB | 157.3 MB |
| leaf pages | 23,910 | 21,501 | 20,039 |
| leaf payload | 150.8 MB | 139.9 MB | 125.7 MB |

Scans did not move outside noise, first-touch scans (which parse every leaf, and so pay the rebuild)
included. Point lookups looked slower in the first run (primary-key lookup 1.7 → 2.0 µs); that was
noise. A resident lookup does not parse a leaf (0.00 leaf parses per lookup after the first pass,
counted), so the rebuild is not on its path, and two alternating rounds of nine passes each gave
medians of 1.67 against 1.70 µs for the primary-key lookup and 4.77 against 4.69 µs for the index
lookup in the quieter round, with the other round differing by more than that between identical
configurations.

**What was run**, Go core, both switches on: the unit tests (the same layout-pinned failures as step
1, no others); `mise run sim:sweep 1..100 all go` (2,200 traces), and 1,320 more together with the
deferred-interior and CRC-32-manifest switches; the randomized comparison test. The memory-mode corpus
fails 15 of 752 files, all pins: twelve costs or `EXPLAIN` estimates that count pages, and three
resource trip points (`storage_memory`, and two query-memory tests whose limit is no longer reached
because staged records are smaller). No file returned wrong rows. The disk-mode pass was not reached.

## 5. Step 3: no key directory for fixed-length table keys (prototyped)

A table's storage keys all have one length when every primary-key member is a scalar with a
fixed-width key encoding (the integers, `boolean`, `uuid`, the date/time types, floats, `interval`),
and when the table has no primary key (the 8-byte synthetic rowid). Such a table's leaves set layout
bit 2, follow the layout byte with the key length as a `u16`, and carry no key directory: key `i` is
at `i · key_len` in the key blob.

- The page names its own key length, so a reader needs no schema. The writer takes the length from
  the schema and refuses a page holding a key of another length.
- `leafOverhead` replaces the key directory's `2·N` with 2. `record_size` is unchanged.
- **Index trees keep their directory.** An index entry's key is a nullable slot per element, and a
  NULL slot is one byte, so the length is fixed only while every key column is `NOT NULL`, which
  `ALTER TABLE … DROP NOT NULL` can end. Taking this for indexes needs that statement to rebuild the
  index (its leaves were planned with the smaller overhead). On the test database the index trees
  whose keys happen to share one length hold 2.2 MB of key directory.

## 6. Step 4: inline strings without a length (prototyped)

An inline `text`, `bytea` or `json` value in a leaf is `0x00`, a `u16` length, and the bytes. The
value directory already gives the span, so the length is redundant. The new form is the presence
tag `0x05` followed by the bytes; the rest of the span is the payload.

- Each value names its own form, so both read, and no layout bit is needed.
- `record_size` counts such a value as `1 + len` instead of `3 + len`; the disposition plan
  (compress, then externalize) uses the same number. `RECORD_MAX` is unchanged.
- An inline value read from a page stays a view of the page in either form. The reader records which
  form it came from, and the writer emits whichever form the process writes.
- The compressed and external forms are unchanged. The inline-compressed form's `u16` block length
  is redundant in the same way and was left alone.
- The filter that compares stored bytes in place (`col = 'literal'`) reads both forms.

**Result**, all four switches on:

| | v50 | steps 1–2 | steps 1–4 |
|---|---|---|---|
| compacted file | 187.7 MB | 157.3 MB | 151.2 MB |
| leaf pages | 23,910 | 20,039 | 19,259 |
| leaf payload | 150.8 MB | 125.7 MB | 120.0 MB |
| bytes written during the bulk load | 6,444 MB | 6,215 MB | 6,180 MB |

Scans, single-row commits and the bulk load did not move outside noise (two alternating runs of each
configuration). Point lookups: five alternating rounds of nine passes each gave a best-pass
primary-key lookup of 1.37 to 1.55 µs with steps 1–4 against 1.39 to 1.51 µs with steps 1–2. One
round of the new layout ran at half speed on every query, index lookups included, and is excluded as
a whole-process effect.

**What was run**, Go core, all four switches on: the unit tests (the same layout-pinned failures as
steps 1 and 2, no others); `mise run sim:sweep 1..100 all go` (2,200 traces), and 1,320 more together
with the deferred-interior and CRC-32-manifest switches; the randomized comparison test with every
switch on. The memory-mode corpus fails 16 of 752 files, all pins: thirteen costs or `EXPLAIN`
estimates and the three resource trip points. No file returned wrong rows. The disk-mode pass was not
reached. With the switches off the unit tests pass.

## 7. Step 5: shared key prefix (prototyped)

The first step whose saving depends on a page's contents, and so the first to change the split rule.

**Page.** Layout bit 3. After the layout byte (and the fixed key length, when present) come a `u16`
prefix length `p` and the prefix; the key directory and key blob then hold each key without its
first `p` bytes (a fixed-length tree's keys are `key_len − p` bytes each, still with no directory).
The prefix is the common prefix of the leaf's first and last key, which every key between them
shares because keys are sorted. A leaf stores it only when that saves bytes (`N·p > p + 2`);
otherwise the bit is clear and the leaf is as in steps 1 to 4.

**Size.** `record_size` and `leafOverhead` are unchanged. A leaf's payload is

```
Σ record_size + leafOverhead(N, shape) − saving(N, first key, last key)
saving = N·p − p − 2 when the prefix is stored, else 0
```

Every place that measures a leaf uses this: the overflow test, the split-point scan (each candidate
half is measured with its own prefix), and the underfull test that triggers a merge. Consequences:

- The size is a function of the weights and of two keys, so a split is still planned without
  encoding anything. The split-point scan's requirement holds: a half's payload is monotone in the
  split position, since a key added to a half adds at least its suffix and the half's prefix can
  only shorten.
- A two-record leaf still fits (the saving is never negative), so `RECORD_MAX` is unchanged.
- An insert at either end of a leaf can shorten the prefix, growing the page by more than the new
  record. A delete can only shrink it.
- Two underfull leaves can merge into a leaf that overflows, because the merged prefix is shorter
  than either's. The existing merge path already splits an overflowing merge result.
- The choice is deterministic: the prefix is the longest common one, stored exactly when it saves
  bytes.

**Read.** The parser keeps the prefix and the suffixes as views of the page. A leaf search compares
the probe with the prefix once and then with suffixes, a key copied out for a mutation is assembled
from the two parts, and a record's weight adds the two lengths, so point lookups and inserts never
materialize the keys. Any other reader of a key (range bounds, scans that return keys, serialization
of a clean leaf) once rebuilt all of the leaf's keys on first use, and the leaf kept them. Range
bounds are now compared prefix-aware in place too, and a full key is built only as a transient for
the reader that asks for it: a scan that emits keys builds 64 at a time into a buffer it holds, a
range collection builds its window's keys into one buffer it returns (§12 item 3).

**Result**, all five switches on:

| | v50 | steps 1–4 | steps 1–5 |
|---|---|---|---|
| compacted file | 187.7 MB | 151.2 MB | 126.1 MB |
| leaf pages | 23,910 | 19,259 | 16,066 |
| interior pages | | 95 | 69 |
| leaf payload | 150.8 MB | 120.0 MB | 101.5 MB |
| bytes written during the bulk load | 6,444 MB | 6,180 MB | 5,794 MB |
| bytes written per single-row update commit | | 107,151 | 100,765 |

The 18.5 MB of payload saved is less than the 21.7 MB estimated, because index leaves are filled by
random inserts and stay about 60% full: the estimate counted bytes, and the file shrinks only by
whole pages. Index trees gain the most (`orders_status_created` 1,364 → 645 leaves,
`orders_customer` 939 → 540); a table keyed by a random token (`sessions`) gains nothing.

Timings, two alternating runs of each configuration, plus four alternating rounds of the lookup test:

- Scans (resident and first-touch) and single-row commits did not move outside noise.
- Primary-key lookup, best pass over four rounds: 1.39 to 1.54 µs against 1.41 to 1.49 µs. Index
  lookup: 3.47 to 4.06 µs against 3.54 to 4.02 µs.
- **The bulk load is about 12% slower**: 46.9 to 48.7 s against 42.4 to 42.8 s, in every run. The
  cause is the density itself. The load inserts 500 rows per commit, and index inserts land on random
  leaves; a commit decodes, re-encodes and walks for overflow pointers every record of every leaf it
  touches. With the prefix, 6% fewer leaves were encoded during the load (687,580 against 729,373) but
  they held 20% more records (226.1M against 188.9M), and those three per-record passes are about
  19 s of the load's 53 s of CPU time. Materializing keys at parse cost a further 2 s in a first version and was removed
  (see *Read*); removing it did not change the load time measurably. Any change that puts more
  records in a leaf has this cost on a random-insert load, as a larger page size would. Steps 1 to 4 did not show it measurably;
  why not was not investigated.

**What was run**, Go core, all five switches on: the unit tests (the layout-pinned failures of steps 1
to 4, plus three tests that require a tree to span several pages and no longer get one);
`mise run sim:sweep 1..100 all go` (2,200 traces), and 1,320 more together with the deferred-interior
and CRC-32-manifest switches; the randomized comparison test with every switch on. The corpus fails
19 of 752 files in memory mode and 18 in disk mode, all pins: costs, `EXPLAIN` estimates and resource
trip points. Against steps 1 to 4 the new failures are two costs and one `EXPLAIN` estimate. With the
switches off the unit tests pass.

**Not done.** Interior pages keep whole separators. (The integrity check verifies that a stored
prefix is the longest one, and every other content-dependent choice: `leaf_not_canonical`,
[integrity-check.md](integrity-check.md) §3.2.)

## 8. Step 6: narrow integers (prototyped)

A fixed-width column whose value body is the big-endian image of its order (the integers, `date`,
`timestamp`, `timestamptz`; not floats, `boolean`, `uuid` or `interval`, and not an elided key
column) may be written as a base plus narrow offsets.

**Page.** The region's flags byte is `1`. After the null bitmap come the base (the smallest present
value, at the column's width `w`), a `u8` offset width `bw` (0, 1, 2 or 4, below `w`: the narrowest
that holds largest − smallest), and `N` offsets of `bw` bytes; a NULL's offset is 0. `bw = 0` is a
column with one value. The region is written this way only when smaller: `N·(w − bw) > w + 1`.

**Size.** As in §7, with one more term per such column:

```
saving = N·(w − bw) − (w + 1) when positive, else 0
```

- The split-point scan needs each column's smallest and largest present value over every prefix and
  every suffix of the leaf's rows: two passes over the rows per column, done only when a leaf
  overflows. Each candidate half is then measured in O(columns). A half's payload stays monotone in
  the split position: a row added to a half adds at least its offsets, and `bw` can only widen.
- The overflow and underfull tests first compare the size without any content-dependent saving,
  and compute the savings only when that does not decide.
- One insert can widen `bw` for every row of a column, growing the page by up to `N·(w − 1)` bytes.
  The leaf then splits, as for any overflow.

**Read.** In place (§12 item 3): value `i` is `base + offset[i]`, one load of the offset's width, and
an integer-typed value is built straight from it. Not done: comparing a scan's literal against
`literal − base`.

**Result**, all six switches on, against steps 1 to 5 with the overhead correction:

| | steps 1–5 (corrected) | steps 1–6 |
|---|---|---|
| compacted file | 122.4 MB | 114.3 MB |
| leaf pages | 15,596 | 14,562 |
| leaf payload | 101.5 MB | 93.8 MB |
| bytes written during the bulk load | 5,779 MB | 5,753 MB |

The 7.7 MB of payload saved compares with 8.6 MB estimated. Per row: `events.seq` 8.1 → 1.2 bytes,
`events.ts` and `orders.created_at` 8.1 → 4.2, the 4-byte foreign keys 4.1 → 2.2. These widths
reflect the generator's value ranges.

Timings, two alternating runs each, and three alternating rounds of the lookup test:

- Bulk load: 48.2 and 49.5 s against 46.5 and 48.4 s. Not separable from noise.
- Resident scans, single-row commits and point lookups (best pass 1.39 to 1.46 µs against 1.38 to
  1.53 µs for the primary key) did not move.
- One first-touch scan, of `line_items`, took 40 ms in both runs against 25 and 27 ms. Earlier
  baseline runs of the same scan ranged from 25 to 49 ms, so this is not established; if real it is
  the slot rebuild at parse. The other two first-touch scans did not move.

**What was run**, Go core, all six switches on: the unit tests (layout pins only; two more than
step 5, a page-count pin and a corruption test whose table now fits in one leaf); `mise run sim:sweep
1..100 all go` (2,200 traces), and 1,320 more with the deferred-interior and CRC-32-manifest switches;
the randomized comparison test with every switch on. The corpus fails 20 of 752 files in memory mode
and 19 in disk mode, all pins; the one new failure is an `EXPLAIN` estimate. With the switches off the
unit tests pass.

## 9. Step 7: string dictionaries (prototyped)

A `text`, `bytea` or `json` column of a leaf may be written as a dictionary.

**Page.** The region's flags byte is `2`. Then a `u16` entry count `D` (1 to 256), `D` `u16` end
offsets, the entries, and `N` one-byte codes. An entry is a value's whole span, tag included; the
empty span is NULL. Entries are in order of first use.

**Which values share an entry.** Two NULLs, or two inline-plain strings with equal content. A
compressed or external value always has its own entry, even if its bytes equal another's. This keeps
the rule a function of each value's stored form and content, which both a decoded leaf and a page
can supply.

**Size.** One more saving term per such column, where `dup` is the total bytes of the spans that
repeat an earlier one:

```
saving = N − 2 − 2·D + dup when positive and D ≤ 256, else 0
```

- A page supplies each value's form and content from its span. A decoded row supplies them from its
  values and its disposition plan; the plan is computed only when the all-inline record exceeds
  `RECORD_MAX`, since otherwise every value is inline-plain.
- The split-point scan makes one forward and one backward pass per column, each with a set of the
  contents seen, to get `D` and `dup` for every prefix and suffix. A half's payload stays monotone:
  it is the smaller of two nondecreasing sizes, and passing 256 entries only raises it.
- One insert can add the 257th entry and return the whole region to its plain size.

**Read.** In place, with no rebuild: the region's directory and blob are the entries', and value `i`
is entry `codes[i]`. The three accessors that read a variable region (null test, span, span length)
take that one indirection; nothing above them changed, and an inline value is still a view of the
page.

**Result**, all seven switches on:

| | steps 1–6 | steps 1–7 |
|---|---|---|
| compacted file | 114.3 MB | 95.8 MB |
| leaf pages | 14,562 | 12,202 |
| leaf payload | 93.8 MB | 80.0 MB |
| bytes written during the bulk load | 5,753 MB | 5,568 MB |

Per row: `sessions.user_agent` 115.8 → 27.5 bytes, `orders.status` 11.1 → 1.3, `orders.currency`
6.0 → 1.1, `users.country` 5.0 → 2.0. Columns of distinct values (`email`, `sku`, `ip`) do not
change. Over half the saving is `user_agent`, which the generator draws from a short list; real
data decides this number more than any other in this document.

Timings, two alternating runs each, and three alternating rounds of the lookup test:

- **The bulk load is about 8% slower**: 52.7 to 54.5 s against 47.3 to 50.5 s. A first version was
  25% slower (61.4 and 61.8 s): it recomputed a whole leaf's dictionary saving on every insert once
  the leaf was past its plain capacity, 8.7 s of the load's CPU. A dirty decoded leaf now keeps its
  size facts (each dictionary column's entry set, each narrow-integer column's value span) and an
  insert adds one row to them; a replaced row drops them. The file is byte-for-byte the same size
  with the same leaf counts either way. What remains, by profile: about 2 s of dictionary sizing
  (the first change to a clean leaf in each commit still measures it whole), about 2 s building
  dictionaries in the encoder, and the denser leaves of §7.
- Scans and single-row commits did not move outside noise.
- Point lookups: best pass 1.36 µs in two rounds against 1.38 to 1.50 µs. In one round the
  dictionary configuration ran at 2.9 µs for the primary-key lookup with the index lookup near
  normal; not reproduced in the other two rounds and not explained.

**What was run**, Go core, all seven switches on: `mise run sim:sweep 1..100 all go` (2,200 traces),
and 1,320 more with the deferred-interior and CRC-32-manifest switches; the randomized comparison
test with every switch on; the corpus, which fails 21 of 752 files in memory mode and 19 in disk mode,
all pins (against step 6: one storage-limit test more, and another whose trip point moved the other
way). The unit tests fail 29 layout-pinned tests, against 14 at step 6. The 15 new ones read as pins from their
messages: tests that pad rows with a repeated string to fill pages and then assert a page count, a
storage limit, a manifest overflow or a file size. They were not examined beyond their messages.
With the switches off the unit tests pass.

**Open points.**

- A value stored in a large form whose record now fits inline is counted as its own entry by a
  decoded leaf, because its content is not at hand, but would share an entry once written inline and
  read back. The two sizes then differ for the same leaf. Whether such a value is in fact rewritten
  inline was not checked.
- Only strings are eligible. `decimal` and the other variable-width types are not.
- A scan comparing a column with a literal could compare entries once instead of every value.

## 10. Step 8: symbol-table regions (prototyped)

A variable-width column of a leaf may be written with a symbol table: `text`, `bytea`, `json`,
`jsonb`, `decimal`, and arrays, ranges and composites other than the integer arrays of §11. The
measurements that led here are in [leaf-encodings-experiment.md](leaf-encodings-experiment.md) §8.

**Page.** The region's flags byte is `3`. Then:

```
esc u8, K u8, K × (code u8, length u8), the K symbols
raw bitmap, ceil(N/8) bytes, MSB-first
N u16 end offsets of the stored bodies
the stored bodies
```

- A symbol is 2 to 8 bytes and stands for one code byte. `K` is at most 255. Codes and `esc` are
  distinct byte values.
- A value whose raw bit is clear is inline-plain. Its body is its content payload in codes: a code
  byte is its symbol, `esc` is followed by one literal byte, and any other byte is itself. A literal
  equal to `esc` or to a code is written escaped. A reader rebuilds the value's header (the tag and,
  without step 4, the `u16` length) from the column type.
- A value whose raw bit is set stores its span unchanged: a compressed or external form, or nothing
  for NULL.

**Training.** Five passes over the column's inline payloads. Each pass parses them with the current
table, counts symbols and adjacent pairs, and keeps the candidates that save the most bytes after
paying for their table entry; ties break by the symbol's bytes. Codes are the byte values the
payloads use least, unused ones first, at least 16; the first is `esc`. The table is a function of
the payloads in key order.

**Size, and why the table travels with the leaf.** A table's size is known only by building it, and
a split needs the size of every prefix and suffix of a leaf. Under a fixed table the size is a sum
over the values, so the table is fixed per leaf:

```
saving = Σ over inline values (header + payload − coded length) − table bytes − ceil(N/8)
```

- A leaf that fits the page as plain regions is written without tables, and measured without them.
- When a decoded leaf first does not fit, tables are trained from its rows and stay with the node.
  Later inserts are measured, and the leaf written, under those tables.
- When the leaf overflows under its tables it splits, both halves measured under them. A half keeps
  them only if it does not fit without them, so the small right half of an append trains its own
  when it fills.
- A leaf read from a page and then changed keeps the page's tables while it fits under them, and
  trains again when it overflows (a page does not record how much its table was trained from).
- A string column takes the larger of the dictionary saving (§9) and this one.

A leaf's bytes therefore depend on when its tables were trained, not only on its rows. Two cores
agree only if they train at the same points, which this rule states in terms of the implementation's
insert path. That has to become a rule about rows and pages before adoption (open point).

**Read.** The region is kept as its page bytes and rebuilt into the plain form (end offsets and
spans) the first time a value of the column is read; the rebuilt form stays with the resident leaf.
The walk for overflow chains reads the raw bitmap and never rebuilds. An inline value of such a
region is handed to the executor as a deferred value naming its region and index, with no bytes; the
region is rebuilt when a deferred value of it is first resolved, measured or written. A scan
therefore rebuilds only the columns the query uses. A value stored raw is read from the page.
Reading one value in place, without rebuilding its region, is possible in this format and not built.

**Result.** The database of the earlier steps plus the two tables of
[leaf-encodings-experiment.md](leaf-encodings-experiment.md) §8.1 (prose, varied-key `jsonb`, arrays),
8 KiB pages (`TestRegionEngineExperiment`). The first and last columns are two alternating runs
each; the middle two are one run each of the first version of this step, before the training changes
below.

| | steps 1–7 | + step 8, first version | + step 9 only | + both |
|---|---|---|---|---|
| compacted file | 177.0 MB | 134.2 MB | 160.4 MB | 126.9 MB |
| file after the load | 191.6 MB | 147.0 MB | 191.6 MB | 152.1 MB |
| bulk load, earlier tables | 52.7, 55.3 s | 60.1 s | 54.1 s | 54.5, 55.3 s |
| bulk load, the two new tables | 5.7, 5.7 s | 26.5 s | 7.6 s | 10.6, 10.8 s |
| one-row update commit (`activity.title`) | 229, 231 µs | 425 µs | 227 µs | 375, 384 µs |
| one-row append commit (`activity`) | 328, 339 µs | 476 µs | 316 µs | 504, 510 µs |
| first scan of `activity` after open, `count(*), sum(id)` | 159, 178 ms | | | 158, 161 ms |
| the same scan, resident | 135, 138 ms | | | 95, 96 ms |
| resident `sum(length(message))` over `activity` | 183, 193 ms | | | 106, 110 ms |
| resident `sum(cardinality(tags))` over `samples` | 315, 336 ms | | | 131, 154 ms |

The last column's size and load rows are from the runs before the deferred rebuild (which changes
neither) and its commit and scan rows from the runs after it; commits were the same in both.

- **Size:** both steps take 28% off the file; the symbol table alone 24%, typed arrays alone 9%.
- **Loading text is about twice as slow:** the two new tables load in 10.7 s against 5.7 s. The
  earlier tables did not move. Training is 3.9 s of the difference: 34,511 tables over 86 MB of
  payload, about 45 ns a byte.
- **A one-row commit is 40% to 65% slower.** By profile the coding itself (measuring the leaf under
  its tables, then coding it when written, and rebuilding its regions) is about 15% of the commit;
  the rest is that the leaf holds more rows to decode and encode (§12, item 4).
- **Scans are as fast on first visit and faster once resident,** 20% to 55% on the two new tables.
  A deferred value of these regions is made without reading its span, a column the query does not
  use is never rebuilt, and there are fewer leaves. Before the rebuild was deferred, the first scan
  of `activity` took 294 and 298 ms: it rebuilt every region of every leaf.
- Point lookups ran 1.2 to 2.5 µs in both configurations. The ten aggregate queries return the same
  values in all runs.

**Training cost.** The first version took 26.5 s to load the two new tables. Three changes:

- **The trainer** keeps candidates as integers and reuses its working memory; it sorted strings and
  allocated per candidate. Same tables, 2.2 times faster.
- **No retraining at overflow.** The first version trained a leaf's tables again every time it
  overflowed under them, about two trainings per column per leaf. Keeping the first table for the
  leaf's life halves the trainings, and the file came out 0.5% smaller, not larger
  (`JED_LEAF_SYM_RETRAIN` sets a growth percentage at which to train again; 25 and 50 were no
  smaller).
- **Rows are classified once per rebuild**, not once for sizing and again for the split scan.

Fewer passes were tried and rejected: three passes in place of five made the file 4% larger for 0.3 s
of the load at 0.3 scale (`JED_LEAF_SYM_PASSES`).

**What was run**, Go core, all nine switches on: `mise run sim:sweep 1..100 all go` (2,200 traces
pass). The corpus in memory mode fails 22 of 752 files against 21 at step 7; the new one is an
`EXPLAIN` estimate. The unit tests fail 33 against 30. Two of the new ones assert a leaf or page count. The third,
`TestEncryptedTamperingAndReplayAreDetected`, replays onto every seventh page and requires one to be
live; with this layout none of the sampled pages is, and replaying onto every page is detected at
each of the 6 live ones.
With the switches off the unit tests fail one, `TestConcatThreeForms`, which also fails at the
commit before this step. The disk-mode corpus and the randomized comparison test were not run.

**Open points.**

- The training points above are stated in terms of the insert path. Bytes must be a function of
  rows and pages for two cores to agree.
- A deferred value of a malformed region reports the corruption when it is resolved or written.
  The paths that only measure or copy its bytes (planning a record's size, spilling a sort run) see
  an empty body first.
- The commit path codes a touched leaf twice, once to measure it and once to write it.
- The table is per leaf. §10.1 prototypes one table per column.
- A rebuilt region is extra resident memory outside the page-cache budget.
- A decoded leaf measures a value as inline-plain from the process's own header form. A page written
  under other switches is read correctly but could be measured differently.

### 10.1 One table per column (prototyped)

`JED_LEAF_SYM=column` keeps one symbol table per column of a table in place of one per leaf, after
the measurement of [leaf-encodings-experiment.md](leaf-encodings-experiment.md) §8.8.

**Page.** The region's flags byte is `5`: the layout of §10 without the table (raw bitmap, end
offsets, stored bodies). The coding is the same.

**Where the tables live.** In an overflow chain of their own, one per table: a `u16` count and, per
column that has a table, its `u16` ordinal and the table in the §10 layout (an empty table is two
bytes). The table's catalog entry ends with a pointer to the chain's first page and a `u32` payload
length (zero for no chain). The chain is written once, by the first commit after training; later
commits keep it. At run time a table hangs on the store's column type, beside the key-column mark
of §4, so the encoder, the decoder and the size arithmetic find it without new parameters.

The chain is a kind of page the catalog reaches that is neither a tree node nor a record's
overflow chain, so each walk that enumerates live pages learned it: the reachability walk behind
the free list and the live-count check, the live-page count's orphan rule (a chain the new snapshot
does not keep, as after `DROP TABLE`), the from-scratch image (which renumbers it), backup, and the
integrity check. A commit plan that is discarded forgets the chain it assigned.

**Training.** Once per table, when an insert leaves its tree with 32 leaves (or a third level):
from its rows in key order, up to 512 KiB of payload over the eligible columns. Tables are never
replaced. A column where training finds no symbol gets an empty table, so training is not repeated.
Leaves written before training stay plain until they are next written. A training in a transaction
that rolls back leaves nothing: the tables belong to the writer's copy of the store, like its rows.

**Size.** The saving is a sum over the leaf's inline values with no table term:

```
saving = Σ (header + payload − coded length) − ceil(N/8)
```

It is a function of the leaf's rows and the column's table, so the per-leaf rule's dependence on
when a table was trained (§10, open points) does not arise. As with per-leaf tables, a leaf that
fits as plain regions is written plain and measured plain. A string column still takes the larger
of this and the dictionary saving.

**Matcher.** A per-column table has about 200 symbols where a per-leaf one has a few dozen, and the
matcher that scanned every symbol sharing a first byte made coding 2.5 times slower. It now finds
the symbols sharing the first two bytes through a small hash table. The output is the same.

**Two kinds of table, one format.** A column's table is trained both ways and the one that codes
the sample smaller is kept (the first on a tie):

- **Literals stand for themselves** (§10): symbols are two bytes or more and take the byte values
  the data uses least as codes.
- **FSST-style:** up to 255 symbols, one-byte symbols included, ranked by the bytes they cover; a
  byte no symbol covers is escaped. Binary values such as `jsonb` use most byte values, which
  leaves the first kind few codes.

The page format does not distinguish them. An FSST-style table is a table whose codes take every
byte value and whose symbols include single bytes; the coder and decoder are the same. In the test
database 10 of the 17 columns keep an FSST-style table.

**Result**, same database and method as §10, two alternating runs each; the baseline is steps 1–7
plus typed arrays (step 9), one run. The "per column" column is the literal-preserving table alone,
from the runs before the FSST-style table was added:

| | steps 1–7, 9 | per leaf | per column | per column, either kind |
|---|---|---|---|---|
| compacted file | 160.4 MB | 126.9 MB | 116.3 MB | 109.3 MB |
| file after the load | 191.6 MB | 152.1 MB | 139.2 MB | 138.8 MB |
| tables trained | | 34,523 (4.2 s) | 17 (under 0.1 s) | 34 (0.1 s) |
| bulk load, earlier tables | 55.2 s | 56.0, 56.0 s | 53.9, 55.5 s | 54.7, 58.5 s |
| bulk load, the two new tables | 7.3 s | 10.4, 10.4 s | 7.6, 7.8 s | 7.9, 8.0 s |
| one-row update commit | 221 µs | 381 to 399 µs | 381, 401 µs | 450, 462 µs |
| bytes written per update commit | 74,037 | 74,033 | 71,653 | 69,849 |
| one-row append commit | 343 µs | 504 to 533 µs | 575, 593 µs | 547, 555 µs |
| the same, coding skipped where the dictionary wins | | 503, 526 µs | | 436, 446 µs |

The per-leaf commit times are the range over this session's four runs; one further run was three
times slower in every timing and is left out as machine noise.

- **With either kind of table the file is 14% smaller than with per-leaf tables** and 32% smaller
  than without symbol tables: 51 MB saved, against 48.6 MB the offline measurement predicted for an
  FSST-style table (§8.8). The literal-preserving table alone saves 44 MB.
- **The FSST-style table costs commits about 60 µs on this table** (450 to 462 µs against 381 to
  401 µs for an update): `activity` holds a 184-byte `jsonb` column that is now coded with 255
  symbols.
- **Loading text costs about 0.4 s over the baseline** where per-leaf tables cost 3.1 s.
- **Update commits cost the same as with per-leaf tables and write less** (denser leaves, and the
  chain is not rewritten). **Append commits were about 12% slower than per-leaf, and are now faster** (next paragraph).
- Scans and point lookups were within noise of the per-leaf runs. The ten aggregate queries return
  the same values in all three configurations.
- **The sample hardly matters:** training at 8, 32 and 128 leaves gave 116.3, 116.2 and 117.9 MB
  (the last leaves more leaves plain); at 512 leaves 124.7 MB.

**Why appends were slower.** The test appends short, identical rows, so the dictionary wins their
three string columns. A per-column table exists for every column, and both the size measurement and
the encoder coded every inline value of every column before comparing with the dictionary: 24.6 KB
coded to measure and 24.6 KB to write per commit, against 5.5 KB with per-leaf tables (whose
training finds little in a leaf of identical strings). A value of `n` payload bytes keeps at least
`ceil(n/8)` bytes coded, which bounds a region's gain without coding it; when the bound cannot beat
the dictionary's saving, coding is skipped (`symCanBeat`). That leaves 3.9 KB coded per commit and
takes the append from about 550 µs to about 440 µs. The encoder's output is unchanged: it skips only
where the dictionary would have been chosen.

The same measurement shows drift at small scale. The appended rows are unlike the rows the tables
were trained from, and a tail leaf holds 292 of them with per-column tables against 416 with
per-leaf tables, which train on the leaf itself.

**With the tables in the catalog entry** (the first version) every commit rewrote them with the
catalog: 88,078 bytes per update commit and 458 to 477 µs. Moving them to their own chain is what
the rows above show.

**What was run**, Go core, steps 1–7 and 9 on with `JED_LEAF_SYM=column`:
`mise run sim:sweep 1..100 all go` (2,200 traces pass; also in per-leaf mode after the matcher
change); `TestColumnSymbolTablesSurviveChange`, which runs with the live-page recount on at every
commit (a rolled-back training, deletes, updates, `ADD COLUMN`, two renames, an index, a second
trained table dropped, compaction and reopen, with an integrity check after each stage). The corpus
in memory mode fails 24 of 752 files against 21: one `EXPLAIN` estimate, and two that open fixture
files written without the catalog trailer. The unit tests fail 36 against 30, all six reading or
patching goldens and fixtures without the trailer. With the switches off only
`TestConcatThreeForms` fails, as before. The per-leaf mode's unit failures are unchanged. The
disk-mode corpus was not run, and nothing checks that the simulation's tables grow large enough to
train.

**Open points.**

- **Drift.** A table is trained once from the first rows and never replaced. On rows unlike those
  it can save nothing; §10.2 measures this and adds a per-leaf fallback. Replacing a table would
  mean versions (old pages keep the old table) or a rewrite, and is not tried.
- **A reader of the working store holding column types from before the training** cannot decode a
  leaf written after it. A committed snapshot never reaches such a leaf; a cursor opened in the
  training transaction before the training and read after a commit could. Not constructed or
  tested.
- The choice between the two kinds of table is made on the training sample. An intermediate table
  (more codes than the unused byte values, fewer than all) is not tried.
- **Tables are the first rows' in key order.** Compaction and rekey keep them; they do not retrain.
- The trigger is stated as a leaf count, which a core reaches at the same insert only if the trees
  are identical; they are, by the split rule, but the sample bound should be restated in rows.
- The Ruby reference and `verify.rb` do not know the chain. The simulation's image checks passed,
  which may only mean its tables did not train.
- A chain is one more read at open per trained table.

### 10.2 Per-leaf fallback for rows the column table does not fit (prototyped)

`JED_LEAF_SYM=hybrid` is §10.1 with one addition. A leaf that does not fit as plain regions is
coded with the column tables, as before. When it does not fit under those either, each
symbol-table column whose column table saves less than 30% of the column's payload in that leaf
(`JED_LEAF_SYM_FALLBACK_PCT`) trains a table from the leaf's own rows, and keeps it where it saves
more than the column table does, its own bytes included. That column is then a §10 region
(`regionSym`, table in the leaf); the leaf's other columns stay `regionSymCol`. Both region kinds
already existed, so the page format is unchanged. A split hands the leaf's tables to the halves,
and a leaf that loses a row keeps them. Before the column tables exist every column falls back,
which is per-leaf mode.

**Drift, measured** (`TestSymDriftExperiment`): one table with one `text` column. 120,000 lines of
design-document prose are appended first, which trains the column table; then 120,000 lines of Go
source; then 120,000 synthetic access-log lines; then 12,000 random prose rows are rewritten as log
lines, one per commit. Compacted file growth per phase, 8 KiB pages, steps 1–7 and 9 on:

| phase (text added) | no symbol tables | per leaf | per column | hybrid |
|---|---|---|---|---|
| prose (9.8 MB) | 10.41 MB | 7.04 MB | 6.47 MB | 6.38 MB |
| Go source (5.5 MB) | 6.10 MB | 4.27 MB | 4.90 MB | 4.25 MB |
| access log (15.0 MB) | 15.71 MB | 6.68 MB | 15.71 MB | 6.68 MB |
| 10% of prose rewritten as log (1.5 MB) | 10.45 MB | 7.07 MB | 6.24 MB | 6.44 MB |
| file at the end | 42.68 MB | 25.06 MB | 33.32 MB | 23.75 MB |
| time: prose / source / log / rewrite | 0.5 / 0.4 / 0.5 / 2.5 s | 1.5 / 1.1 / 1.4 / 4.3 s | 0.8 / 0.6 / 0.9 / 2.7 s | 0.9 / 1.3 / 1.6 / 2.6 s |
| tables trained | | 4,751 | 2 (one of each kind) | 1,866 |

- **A column table trained on prose saves nothing on the log lines** (15.71 MB, the same as with no
  symbol tables) and a fifth on Go source, where a per-leaf table saves 30%. This is the drift
  cost: 8.3 MB of the 33.3 MB file.
- **The fallback recovers all of it**: each phase is as small as the better of the two pure modes,
  and the file is 5% smaller than per-leaf and 29% smaller than per-column.
- **The cost is one training per overflowing leaf whose rows the column table fits badly**, about
  1 ms each: 0.6 to 0.7 s over column mode on each drifted phase, and nothing on the prose phase
  (778 of 817 overflows skipped by the 30% rule, 39 trained before the column table existed).
  Without the rule every overflow trains, which doubled the prose phase for the same file.
- The rewrite phase grows the file by several times the text added in every configuration: the
  rewritten rows are longer, so full leaves split, and compaction keeps tree nodes as they are.

**On the load experiment** (§10.1's data, where rows match the tables) hybrid changes little:

| | per column | hybrid |
|---|---|---|
| compacted file | 109.3 MB | 109.3 MB |
| tables trained | 34 | 627 (0.1 to 0.2 s) |
| bulk load | 53.8 + 7.9, 54.8 + 7.8 s | 53.7 + 8.0, 54.2 + 8.0 s |
| one-row update commit | 448, 453 µs | 426, 466 µs |
| one-row append commit | 476, 471 µs | 464, 416 µs |

The ten aggregate queries return the same values. The runs alternate column, hybrid.

**The 30% rule misses one case.** The append test's tail leaf still holds 295 rows against 415
with the rule off (and 406 in per-leaf mode): its identical rows are coded tolerably by the column
table and far better by a table of their own. With the rule off that append costs 516 µs against
431 µs, because the denser leaf re-encodes more rows per commit. The rule trades that density for
not training where the column table is adequate; a rule that estimates a leaf table's gain without
training it is not tried.

**A bug found on the way.** A delete from a leaf read from a page built a new node without the
leaf's own tables. Per-leaf mode trains again when it measures such a leaf; hybrid trains only at an
overflow, so the leaf was measured as fitting and then failed to serialize (`0A000`). A leaf that
shrinks now keeps its tables (in hybrid mode only, so per-leaf mode is unchanged).

**What was run**, Go core, steps 1–7 and 9 on with `JED_LEAF_SYM=hybrid`: the unit tests, which fail
39, every one also failing in per-leaf mode (33) or per-column mode (36), all shape, cost or golden
pins; `TestColumnSymbolTablesSurviveChange`; `mise run sim:sweep 1..100 all go` (2,200 traces pass); the
corpus in memory mode, which fails 24 of 752 files, the count in per-column mode (the file lists
were not compared). The disk-mode corpus was not reached.

**Open points.**

- The threshold is a fixed share, chosen from one sweep (15% leaves Go source to the column table;
  45% trains everywhere).
- A leaf's own table is never retrained by default, as in §10, and a merge of two leaves drops
  them: the merged leaf trains again only if it overflows.
- A column that falls back in most leaves is a sign the column table should be replaced; nothing
  counts that.
- Everything open in §10 and §10.1 still applies.

### 10.3 Table scope (measured 2026-11-14)

The scope of a symbol table is one leaf, a group of neighbouring leaves (a small table the leaves
reference, most naturally held by their lowest interior node; never a group of pages a read must
fetch whole), or the column. On a generated, stationary 145 MB database (`TestSuperBlockExperiment`,
`impl/go/zz_superblock_test.go`), the saving as a share of all leaf bytes, with a symbol table plus
dictionary of each scope, was:

| scope | one leaf | 8 leaves | 64 leaves | the column |
|---|---|---|---|---|
| saving | 17.0% | 28.7% | 31.8% | 35.5% |

With a symbol table alone, 8 leaves reach about 90% of the column's gain and 64 leaves about 99%. A
wider scope helps only text and `jsonb`: with v52's encodings a 64 KiB page file is 1.6% larger than
the 8 KiB one. Still open: column scope against group scope on data that drifts (a column table saved
nothing there until the per-leaf fallback of §10.2; a group table adapts locally but has no rule yet
for splits and merges, and no engine found does it), and table generations for a column table.

## 11. Step 9: typed integer arrays (prototyped)

A column of `i16[]`, `i32[]` or `i64[]` may be written as counts and bit-packed offsets.

**Page.** The region's flags byte is `4`. Then `N` count bytes (255 is NULL, 0 the empty array), the
smallest element at the element width, a `u8` bit width `b` (0 to the element's bits), and every
element of every array in order as `element − smallest` in `b` bits, MSB-first, padded to a byte.

**When.** Every value is NULL, the empty array, or an inline-plain array with one dimension, lower
bound 1, no NULL element and at most 254 elements; and the region is smaller this way. One other
value returns the whole region to its plain form.

**Size.** With `e` empty arrays, `a` other arrays holding `M` elements of width `w`:

```
saving = (2·N + 3·e + 11·a + M·w) − (N + w + 1 + ceil(M·b/8)) when positive, else 0
```

These are sums and a value span, kept per leaf like the narrow-integer facts of §8 and recorded at
every boundary by the split scan. No table is involved, so the size is a function of the rows.

**Read.** Value by value (§12 item 3): row `i`'s elements start at the sum of the counts before it,
which a row index built at the parse (one `u32` per 16 rows, 0.25 byte a row) cuts to at most 15
counts; the row's elements are then decoded alone, and nothing is kept.

**Result.** In the table above. Per value in the measurement of
[leaf-encodings-experiment.md](leaf-encodings-experiment.md) §8.2: small values 63.0 → 12.1 bytes,
sorted ids 73.0 → 23.8, full-range values 93.0 → 81.2. Load and commit times did not move.

**Open points.** Delta coding within an array (sorted ids), a per-array minimum, a wider count, and a
per-value fallback in place of abandoning the region were not tried. `text[]` takes the symbol table.

## 12. Remaining steps

Structural:

1. **Key directory of index trees.** See §5. Worth less after step 5, which already removed the
   shared bytes of those keys.
2. **Presence tag (under 1%).** See §2.
3. **Resident size — done (2026-11-14, no format change).** Every region is read in place: a
   base-plus-offsets column (§8) as base plus offset, an elided key column (§4) from the key, keys
   under a shared prefix (§7) compared prefix-aware and built only as transients, and packed arrays
   (§11) a value at a time. No reader builds anything a leaf keeps, and a leaf faulted from a fresh
   read keeps only its used payload. On the 145 MB database of `TestSuperBlockExperiment` a read leaf
   held 2.06× its page in Go, 1.91× in Rust and 2.11× in TypeScript before, 1.16×, 1.04× and 1.30×
   after; the buffer pool now charges each leaf what it holds, in bytes ([pager.md](pager.md) §3).
   Measured against the base (`a83368a75`) on the bench datasets, alternating runs pinned to one CPU,
   medians of p50 (v54 code with one exception; the bench datasets have no outliers worth storing whole, so kind 6
   does not appear in them):
   - **Go:** scans and aggregates 7–18% faster (`full_scan_agg` −18%, `group_by_agg` −17%,
     `order_by_limit` −12%), point and index lookups within noise (`index_range` −11%,
     `secondary_lookup` −7%), packed arrays at parity. Index scans that emit keys under a shared
     prefix now build them as transients: `index_nested_loop_join` +5%, `bounded_index_limit` +3%,
     `index_desc_range` +13% on p50 and +7% on the mean, its minimum unchanged (the extra allocation
     moves GC pauses into the measured runs).
   - **Rust:** within ±5% except `order_by_limit` +6% and the packed-array cardinality scan +11%
     (spread 1.14); `gin_member` −12%.
   - **TypeScript** (noisier, spreads to 1.2): scans and aggregates 0–13% faster
     (`decimal_sum_scan` −13%, `full_scan_minmax` at parity), packed arrays and `gin_member` at
     parity, `index_desc_range` +6%.
   Three implementation lessons: a read buffer that escapes to the heap, or a struct copied by value
   on the hot path (Go), cost more than the copy saved; reading a value back from bytes just written
   one at a time stalls on store forwarding, so a base-plus-offsets value is built from its integer;
   and Go's scan loop is sensitive to code layout, so a change is measured in two link layouts.
4. **Commit cost per touched leaf.** A commit re-encodes every record of a leaf it changes, so denser
   leaves make random-insert loads slower (§7). Each further density gain adds to this.

Decimals as scaled integers (estimated 6.5 MB of the 120.0 MB payload before step 5) are being
done separately and do not depend on this proposal.

## 13. Adoption summary

Every number is from the sections above: Go core, 8 KiB pages, compacted file. Steps 1 to 7 were
measured on the five-table database (187.7 MB in v50); steps 8 and 9 on that database plus a prose
table and an arrays table (177.0 MB with steps 1 to 7).

| step | file after | saved by the step | measured cost | size is a function of |
|---|---|---|---|---|
| 1. 16-bit directories (§3) | 168.8 MB | 18.9 MB | none | schema |
| 2. primary-key columns not stored twice (§4) | 157.3 MB | 11.5 MB | none; a resident leaf is larger than its page | schema |
| 3. no key directory for fixed-length keys (§5) | | | none | schema |
| 4. inline strings without a length (§6) | 151.2 MB | 6.1 MB with step 3 | none | schema |
| 5. shared key prefix (§7) | 122.4 MB | about 25 MB | bulk load 12% slower | rows |
| 6. narrow integers (§8) | 114.3 MB | 8.1 MB | none separable from noise | rows |
| 7. string dictionaries (§9) | 95.8 MB | 18.5 MB | bulk load 8% slower | rows |
| *second database, steps 1 to 7* | *177.0 MB* | | | |
| 9. typed integer arrays (§11) | 160.4 MB | 16.6 MB | none | rows |
| 8. symbol tables, per leaf (§10) | 126.9 MB | 33.5 MB | one-row commits 40% to 65% slower; text loads 3 s slower | rows and when each table was trained |
| 8. symbol tables, per column (§10.1) | 109.3 MB | 51.1 MB | one-row commits about twice as slow; text loads 0.4 s slower | rows and the column's table |
| 8. per column with per-leaf fallback (§10.2) | 109.3 MB | 51.1 MB | as per column, plus 1 ms per fallback training | as per column; a fallback table as per leaf |

Steps 1 to 7 together halve the first database (187.7 to 95.8 MB). Steps 8 and 9 take a further
38% off the second.

**The steps fall into three groups by what adopting them asks of the specification.**

- **Steps 1 to 4: layout only.** A leaf's size stays a function of its records and the schema, so
  the split rule, `RECORD_MAX` and every size argument in `format.md` keep their form with new
  constants. 36.5 MB (19%) for no measured cost. The one debt was resident size, an elided key
  column rebuilt at parse; it is now read in place (§12 item 3).
- **Steps 5, 6, 7 and 9: content-dependent regions.** A leaf's size gains saving terms computed
  from its rows, and the split scan measures each candidate half. Each rule is a closed formula
  over the rows (a common prefix, a value span, a count of distinct strings, element counts), so
  two cores that hold the same rows write the same bytes. The cost is in writes: denser leaves
  mean more records re-encoded per touched leaf (§12 item 4), about a quarter on the bulk load across
  steps 5 and 7 (42.6 to about 53 s). The dictionary's saving depends on the data more than any other number here.
- **Step 8: symbol tables.** The largest saving on text, `jsonb` and other variable-width values,
  and the only step that needs more than a formula:
  - **A trainer every core must reproduce exactly.** Tables are the output of a five-pass greedy
    algorithm with tie rules. It would be pinned as LZ4 is (`lz4.md` and vectors), in three cores
    and the Ruby reference.
  - **Training points must become a rule about rows and pages.** A per-leaf table's bytes depend
    on when the leaf first overflowed, which is stated today in terms of the Go insert path (§10
    open points). Per-column tables avoid this for the column table; the fallback of §10.2 brings
    it back for the leaves that use it, and the column trigger is a leaf count (§10.1).
  - **A new kind of page** (the table chain) that every live-page walk, backup, the integrity
    check, the Ruby reference and `verify.rb` must know.
  - **Commit cost.** A one-row commit on a table with coded columns takes about 450 µs against
    230 µs. Most of that is density, not coding.
  - **Decoding is not cost-metered** (decided earlier in this work); it is real CPU on first use of
    a column in a leaf.
  - **Drift** is answered by the fallback (§10.2), at the price of the training-point problem
    above.

**Recommendation.**

1. **Adopt steps 1 to 7 and 9 as one format version.** They are closed rules, verified by the
   simulation sweep at every step, and take the first database from 187.7 to 95.8 MB. Step 3 could
   be dropped without loss of much (it shares 6.1 MB with step 4), but it is also the simplest.
2. **Hold step 8 for a later version**, and decide it after the training points are restated over
   rows and pages. If adopted, take per-column tables with the per-leaf fallback: per-column alone
   saves nothing on rows unlike its training sample, and per-leaf alone is 14% larger.
3. **Before either**, close the verification gaps below.

**Decision (maintainer, 2026-11-11).** Points 1 and 2 are accepted: steps 1 to 7 and 9 go forward as
one format version, and step 8 is held.

**Run after the decision**, Go core, the switches for steps 1 to 7 and 9 on: the randomized
comparison test passes, plaintext and encrypted. The disk-mode corpus fails 20 of 754 files (648
pass, 86 are skipped in disk mode). Nineteen of the 20 also fail in memory mode with the same
switches; the other is `resource/storage_file.test`, whose `54P06` trip point moves because the
file is smaller. It is the disk-mode counterpart of `resource/storage_memory.test`, which fails in
memory mode.

**Not yet verified.**

- The disk-mode corpus and the randomized comparison test were not run with step 8 on, in any table
  mode.
- Nothing confirms that the simulation's tables grow large enough to train a column table.
- Every failing unit test and corpus file was classified as a pin (a cost, an `EXPLAIN` estimate,
  a page count, a golden, a storage trip point) from its message; the 15 that appeared with step 7
  were not examined further (§9).
- Timings are single-machine, two alternating runs each, and several had unexplained outliers,
  noted where they occur.
- ~~The integrity check does not verify that a stored key prefix is the longest one (§7).~~ It now
  verifies every leaf is the writer's encoding of its keys and values (`leaf_not_canonical`).
- Open points listed under §9, §10, §10.1, §10.2 and §11.

## 14. Work if adopted

`format.md` (*Leaf node*, *Record*, *Value codec*, `leafOverhead`), `bplus-reshape.md` §4, `packed-leaf.md`,
`lazy-record.md`; every golden; the cost and storage-limit pins above; the Ruby reference and
`verify.rb`; the three cores; the bench dataset `generator_version`.
