# Regular expressions — design

> Status: **landed in all three cores.** Slice 1 — the engine + the four match operators
> `~ ~* !~ !~*`. **Slice 2** — the scalar functions `regexp_replace` / `regexp_match`. **Slice 3** — the
> Oracle-compat scalar functions `regexp_count` / `regexp_instr` / `regexp_substr` /
> `regexp_like` (§8b). **Slice 4** — the set-returning `regexp_matches` /
> `regexp_split_to_table` and the scalar `regexp_split_to_array` (§8c). That completes PG's
> `regexp_*` family. **`SIMILAR TO`** and the `SIMILAR` substring followed (§8f); §10 lists what
> stays deferred. Stores nothing on disk → **no
> `format_version` bump**.

jed adds POSIX-style regular-expression matching with PostgreSQL's core operators (`~ ~* !~ !~*`)
and a small function set. **The flavor deliberately does NOT track PostgreSQL** (CLAUDE.md §1):
we own a clean, **RE2-able** subset chosen so the engine is **linear-time and immune to
catastrophic backtracking** — backreferences, lookaround, and named groups (the features that
force backtracking) are excluded. The SQL-standard `SIMILAR TO` is PostgreSQL's translation onto
this engine (§8f). This is the
*overriding reason* for the divergence: **determinism (§8/§10) + untrusted-query safety (§13)**.

A plain infix `~` with a host-typed operand may instead resolve to a host
predicate ([extensibility.md §4.2.2](extensibility.md)). The rules here
describe a call that resolves to the regex engine. Negated, case-insensitive
and translated `SIMILAR TO` patterns always use this engine.

The engine is **hand-written in each core** (Rust/Go/TS) like the parser and executor — never
delegated to a language's native regex library. Native libraries would break the project's
core invariant three ways: different flavors (leftmost-first vs leftmost-longest), different
Unicode versions, and no meterable internal step count; JS's `RegExp` is moreover a backtracker
(ReDoS). See CLAUDE.md §2/§8/§14.

This document is the **cross-core compile-determinism contract**: it fixes the surface grammar,
the *exact* AST→bytecode lowering, and the Pike-VM execution model so that all three cores
compile a pattern to a byte-identical program and accrue byte-identical cost. It is as binding as
the key-encoding byte vectors ([encoding.md](encoding.md)); the fixtures in
[`spec/regex/`](../regex/) (`program_vectors.toml`, `match_vectors.toml`) pin it.

---

## 1. Surface — operators and semantics

Four binary operators, `text × text → boolean`, at the **comparison level** (precedence 35,
beside `LIKE`/`ILIKE` — [grammar.md](grammar.md) §22b):

| operator | meaning |
|---|---|
| `s ~ p`   | TRUE iff pattern `p` matches somewhere in subject `s` (case-sensitive) |
| `s ~* p`  | as `~`, case-insensitive |
| `s !~ p`  | `NOT (s ~ p)` |
| `s !~* p` | `NOT (s ~* p)` |

- **Match-anywhere (unanchored).** Like PG and unlike `LIKE`, `~` matches if the pattern matches
  any *substring* of the subject — `'abc' ~ 'b'` is TRUE. Anchor with `^`/`$` for whole-string.
- **NULL propagates.** A NULL operand yields NULL *before* the matcher runs (`null = "propagates"`,
  the LIKE rule) — never the pattern error.
- **Type.** `text × text`; a non-text operand has no operator, **42883** (`compare.toml` lists only text×text).
- **Invalid pattern → `2201B`** (`invalid_regular_expression`), raised when the pattern is
  compiled (§7). A *valid but too-large* compiled program is **`54001`** (`statement_too_complex`,
  §6) — the same structural-complexity gate as deep expression nesting.
- **Negation** (`!~`, `!~*`) is carried on the AST node (a `negated` flag), not a separate
  operator — the `NOT LIKE` precedent. There is no `NOT ~` keyword spelling (PG has none either).
- **Case-insensitive `~*`** simple-lowercases (1:1) *both* operands before compiling/matching —
  the `ILIKE` mechanism ([collation.md](collation.md) §16): ASCII baseline when no Unicode
  property bundle is loaded, full simple Unicode mappings when one is. So `'FOO' ~* 'f.o'` is TRUE.
  The subject is folded whole. The pattern folds only its **literal characters and class members**:
  the code point after each backslash is kept as written. Every escape is a backslash plus one code
  point (§2), and no escape denotes a letter, so this folds exactly what can match a letter while
  leaving the escape letters intact. Folding the raw pattern text would turn `\D \W \S` into
  `\d \w \s` (inverting them), `\A` into the invalid `\a`, and the invalid `\Z` into the valid
  `\z`. So `'a' ~* '\D'` is TRUE and `' ' ~* '\S'` is FALSE, as in PostgreSQL.
- **Match unit = Unicode code point** (not byte, not UTF-16 unit) — a §8 determinism surface, the
  `LIKE` precedent. Cores iterate Rust `chars()`, Go `[]rune`, TS `Array.from`.

---

## 2. Pattern grammar (the RE2 subset)

A pattern is a sequence of branches separated by `|` (alternation). Operator precedence, loosest
to tightest: **alternation** `|` → **concatenation** → **quantifier** (`* + ? {…}`) → **atom**.

**Atoms:**

| syntax | meaning |
|---|---|
| literal char | matches that one code point |
| `.` | any code point **except** newline `\n` (U+000A) — single-line; no `s`/dotall flag |
| `[...]` | character class (below) |
| `[^...]` | negated character class |
| `\d \w \s` | ASCII digit `[0-9]` / word `[0-9A-Za-z_]` / whitespace `[\t\n\v\f\r ]` |
| `\D \W \S` | their negations |
| `\n \t \r \f \v` | the control characters |
| `\<metachar>` | a literal metacharacter — `\. \* \+ \? \( \) \[ \] \{ \} \| \^ \$ \\` |
| `\c` | for any other `c` that is not an ASCII letter or digit, the literal `c` (`\%`, `\-`, `\é`), at the top level and in a class — PostgreSQL's and PCRE's rule; `SIMILAR`'s translation relies on it (§8f) |
| `(...)` | capturing group (group index = its `(` order, 1-based) |
| `(?:...)` | non-capturing group |
| `^` `$` | zero-width anchors: start / end of the whole subject (no multiline for the SQL operators; jsonpath `like_regex`'s `m` flag makes them line anchors, §8d) |
| `\A` `\z` | zero-width string-boundary anchors: start / **absolute** end of the whole subject — identical to `^`/`$` outside the line-anchor mode, and string-anchored in it (§8d). `\z` is jed's RE2/PCRE spelling (PostgreSQL uses `\Z` for it) |

**Quantifiers** apply to the immediately preceding atom; each has a **greedy** and a **lazy**
(`?`-suffixed) form:

| greedy | lazy | meaning |
|---|---|---|
| `*` | `*?` | zero or more |
| `+` | `+?` | one or more |
| `?` | `??` | zero or one |
| `{n}` | `{n}?` | exactly `n` |
| `{n,}` | `{n,}?` | at least `n` |
| `{n,m}` | `{n,m}?` | between `n` and `m` (n ≤ m) |

**Character class `[...]`** contents: literal chars, ranges `a-z` (by code point), the predefined
escapes `\d \w \s \D \W \S`, and the control/`\<metachar>` escapes. `^` negates **only** as the
first char. `]` ends the class unless escaped `\]`. `-` is a literal at the first/last position or
escaped `\-`, else a range. Ranges are normalized to **sorted, merged, non-overlapping** code-point
intervals + a `negated` flag (the canonical form the fixtures pin).

**Deliberately excluded** (each `2201B` if used as the corresponding metasyntax, or a literal where
PCRE would also read it literally): backreferences `\1`, lookaround `(?=)`/`(?!)`/`(?<=)`/`(?<!)`,
named groups `(?<name>)`, inline flag groups `(?i)`, the `s`/`m`/`x` flags, `\b` word boundary,
POSIX bracket syntax (`[[:alpha:]]` classes, `[[.a.]]` collating elements, `[[=a=]]` equivalence
classes — an unescaped `[` followed by `:`, `.` or `=` inside a class, which PostgreSQL always reads
as one of them, so it is never taken literally), `\xHH`/`\x{…}`/`\uHHHH` numeric escapes, Unicode property escapes
`\p{…}`, and **`\Z`** (the PCRE end-anchor that also matches *before a trailing newline*). `\Z` is
excluded on purpose: its **only** behavior distinct from `\z` is that trailing-newline leniency,
which jed does nowhere — `$` itself is strict end-of-subject — so admitting `\Z` would either
duplicate `\z` under a false-friend name or import a newline special-case jed rejects. (PostgreSQL
accepts `\Z`, as end-of-string only, so `s ~ 'p\Z'` is an oracle divergence recorded in the ledger.)
These are §10 follow-ons or permanently out (backtracking-forcing).

**Lenient `{`** (the PCRE rule, for ergonomics + determinism): a `{` begins a quantifier **only**
when it matches `{\d+}`, `{\d+,}`, or `{\d+,\d+}`; otherwise it is a **literal `{`**. So `'a{b}'`
matches the literal text `a{b}`. A well-formed interval with `m < n` is **`2201B`**.

**Error cases (all `2201B`):** a quantifier with no preceding atom (`*ab`, `a**`), an unbalanced
`(`/`[`, a trailing `\`, an unknown escape of an ASCII letter or digit (`\q`, `\1`), a `{n,m}`
with `m < n`.

---

## 3. Compilation — pattern → bytecode program (the exact lowering)

Compilation parses the pattern to a regex AST, then **emits a flat instruction array** in the
order specified here. All three cores MUST emit the identical sequence (pinned by
`program_vectors.toml`). Instruction operands that are jump targets are absolute instruction
indices.

### 3.1 Instruction set

| opcode | operands | execution |
|---|---|---|
| `Char` | `c` (code point) | if `sp < len` and `input[sp] == c`: thread → `pc+1` at `sp+1`; else die |
| `Any`  | — | if `sp < len` and `input[sp] != '\n'`: thread → `pc+1` at `sp+1`; else die |
| `AnyChar` | — | if `sp < len`: thread → `pc+1` at `sp+1`; else die (any code point, `\n` included — only the §3.2 prefix emits it) |
| `Class`| `k` (class-table index) | if `sp < len` and `class[k]` admits `input[sp]`: thread → `pc+1` at `sp+1`; else die |
| `Split`| `x, y` | fork: add thread at `x` (**higher priority**), then at `y` |
| `Jmp`  | `x` | thread → `x` |
| `Save` | `n` (slot) | set capture slot `n` = `sp`; thread → `pc+1` |
| `AssertStart` | — | if `sp == 0`: thread → `pc+1`; else die |
| `AssertEnd`   | — | if `sp == len`: thread → `pc+1`; else die |
| `AssertLineStart` | — | if `sp == 0` or `input[sp-1] == '\n'`: thread → `pc+1`; else die (line-anchor mode, §8d) |
| `AssertLineEnd`   | — | if `sp == len` or `input[sp] == '\n'`: thread → `pc+1`; else die (line-anchor mode, §8d) |
| `Gate` | — | if `sp` is in the run's gate set: thread → `pc+1`; else die (only the gated wrappers of §8f emit it) |
| `Match`| — | accept; record capture slots |

`Char`/`Any`/`AnyChar`/`Class` are **consuming** (advance `sp`); the rest are zero-width (epsilon). A class
table is an array of `{negated, ranges:[(lo,hi)…]}` referenced by index; identical classes are
**not** deduplicated (a fresh index per class occurrence — keeps emission a pure function of
position; the fixtures pin the indices).

### 3.2 Program wrapper — unanchored match-anywhere + group 0

The whole program is, in order:

```
0: Split  3, 1        # implicit LAZY .*? prefix → match may start at any position, leftmost preferred
1: AnyChar            #   consume one code point (a newline too, so a match may start after one) …
2: Jmp    0           #   … and retry the prefix
3: Save   0           # group 0 (whole match) opens
   <emit(root)>       # the pattern body (§3.3)
   Save   1           # group 0 closes
   Match
```

The prefix's `Split 3, 1` is **lazy** (the body arm `3` is higher priority than the consume arm
`1`), which makes the match **leftmost** — the engine prefers to begin matching as early as
possible. Group `k`'s capture occupies slots `2k` and `2k+1`; group 0 is the whole match. (For the
boolean operators the captures are ignored — the operator is TRUE iff a `Match` is reached — but
the program is built capture-capable from Slice 1 so Slice 2 reuses it unchanged.) A pattern that
begins with `^` keeps the prefix; `AssertStart` simply kills every non-zero start — correct, no
special case.

### 3.3 `emit(node)` — per-node emission order

Let `pc` be the next free index. Targets written `→Lk` are resolved by the order below.

- **Literal `c`:** `Char c`.
- **Any (`.`):** `Any`.
- **Class:** `Class k` (append the normalized class to the class table, `k` = its append index).
- **Concat `[a, b, …]`:** `emit(a)`, `emit(b)`, … in source order.
- **Alternation** — **right-associative binary fold**: `a|b|c` ≡ `a|(b|c)`. For `X|Y`:
  ```
      Split  →LX, →LY
  LX: emit(X)
      Jmp    →LEND
  LY: emit(Y)
  LEND:
  ```
- **Group, capturing (index `i`):** `Save 2i`, `emit(sub)`, `Save 2i+1`.
- **Group, non-capturing:** `emit(sub)`.
- **`^`:** `AssertStart`.   **`$`:** `AssertEnd`.
- **Star `sub*` (greedy):**
  ```
  L1: Split  →L2, →L3      # greedy: enter-body arm first
  L2: emit(sub)
      Jmp    →L1
  L3:
  ```
  **lazy `sub*?`:** swap the `Split` arms → `Split →L3, →L2`.
  **Nullable body — `sub*` where `sub` can match the empty string** (RE2's rule, `Compiler::Star`):
  emit **`Quest(Plus(sub))`** instead, i.e. `emit((sub+)?)` with the same greediness on both. The
  plain loop's `Jmp →L1` re-enters a pc the epsilon closure has already visited, so the thread that
  took the body's *empty* iteration dies and a capture inside it stays unset — `(a*)*` on `''` would
  give `{NULL}`; `(sub+)?` enters the body first and loops from its end, so the empty iteration is
  recorded: `regexp_match('', '(a*)*')` = `{""}`, as PostgreSQL, RE2, and PCRE all answer. The
  instruction count is unchanged (`|sub| + 2` either way), so `regex_compile` is unaffected; the
  listing and `regex_step` differ, and both are pinned per core like every other lowering.
  *Nullable* is RE2's flag: `Empty`, the anchors, `Star`, `Quest` are nullable; `Char`/`Any`/`Class`
  are not; `Concat` iff every child, `Alt` iff either arm, `Group`/`Plus` iff the body, `{n,m}` iff
  `n = 0` or the body. (The `{n,}` unroll's trailing `Star` takes the same rule.) Two neighbours
  stay RE2-flavored where PostgreSQL's own engine differs, both ledgered in `oracle_overrides.toml`
  and pinned in `expr/regexp_template_subexpr.test`: the **lazy** `(a*)*?` is `(sub+?)??`, whose
  exit arm has priority, so on `''` the group is unset (`{NULL}`; PG `{""}`); and a **plus** over a
  nullable body, `(a*)+b` on `ab`, keeps the last non-empty iteration (`{a}`; PG `{""}`) because
  the loop's empty re-entry at the same position is a duplicate thread in the Pike VM (§4.2).
- **Plus `sub+` (greedy):**
  ```
  L1: emit(sub)
      Split  →L1, →L3       # greedy: loop arm first
  L3:
  ```
  **lazy `sub+?`:** `Split →L3, →L1`.
- **Quest `sub?` (greedy):**
  ```
      Split  →L1, →L2       # greedy: take-it arm first
  L1: emit(sub)
  L2:
  ```
  **lazy `sub??`:** `Split →L2, →L1`.
- **Bounded `sub{n,m}` — UNROLL** (so `regex_compile` cost = instruction count and the program-size
  cap bounds it):
  - `{n}` → `emit(sub)` **n** times.
  - `{n,}` → `emit(sub)` **n** times, then `Star(greedy, sub)` (§Star) — i.e. n mandatory copies
    then a star of one more copy. (`{0,}` = `Star`.)
  - `{n,m}` (n ≤ m) → `emit(sub)` **n** times, then `Quest(greedy, sub)` **(m − n)** times. (`{0,0}`
    emits nothing.) The lazy form uses the lazy `Star`/`Quest` arm order for the optional tail.
  - **Size pre-check:** before unrolling, if `n·|sub|` (or `(m)·|sub|`) would push the program past
    `MAX_REGEX_PROGRAM`, raise **`54001`** without allocating — the cap is enforced *projectively*,
    not by overrunning memory (§6).

### 3.4 Determinism notes (the contract)

- Emission is a **pure function of the AST**, and parsing is a pure function of the pattern text,
  so `pattern → program` is total and identical across cores.
- The `Split` arm **order** is the whole of greedy-vs-lazy and leftmost-first — getting it wrong
  flips semantics *and* the `regex_step` count, so it is pinned per node above and in the fixtures.
- Class normalization (sort by `lo`, merge touching/overlapping ranges, then apply `negated` at
  match time — never by complementing the range list) is fixed so the class tables match byte-for-byte.
  Binary search bounds membership work for wide classes to at most 20 bisections over disjoint
  Unicode ranges. Small classes can be scanned directly.

---

## 4. Execution — the Pike VM (leftmost-first, capture-tracking)

The VM simulates all NFA threads in lockstep over the input, one code point at a time. It is
**O(program × input)** — linear in input, with no backtracking — and tracks capture slots.

State: two thread lists `clist` (current position) and `nlist` (next), each a **priority-ordered**
list of threads `{pc, saves[]}` with a **per-list `visited` set of pcs** (the dedup that bounds work
to ≤ |program| threads per position). A `matched: saves | null` holds the best match so far.

```
matched := null
add_thread(clist, {pc:0, saves: [⊥;2·(ngroups+1)]}, sp:0)
for sp := 0 .. len (inclusive):
    nlist := empty
    i := 0
    while i < clist.len:
        t := clist[i]                           # NO charge here — the consume loop is unmetered
        switch prog[t.pc]:                       # (the state was already charged when add_thread explored it)
            Char c:  if sp < len and input[sp] == c:        add_thread(nlist, {t.pc+1, t.saves}, sp+1)
            Any:     if sp < len and input[sp] != '\n':     add_thread(nlist, {t.pc+1, t.saves}, sp+1)
            AnyChar: if sp < len:                          add_thread(nlist, {t.pc+1, t.saves}, sp+1)
            Class k: if sp < len and class_admits(k, input[sp]): add_thread(nlist, {t.pc+1, t.saves}, sp+1)
            Match:   matched := t.saves
                     break                       # CUT lower-priority threads in clist (leftmost-first)
        i := i + 1
    clist := nlist
    guard()                                      # §6 ceiling check, once per input position
    if clist.len == 0: break
return matched                                   # boolean operators: TRUE iff matched != null
```

`add_thread(list, t, sp)` performs the **epsilon-closure** and appends consuming/Match threads,
deduping by pc. **`regex_step` is charged here — exactly once per instruction visited (after the
dedup check)** — so the unit counts the distinct `(instruction, input-position)` states the VM
explores (`≤ |program| × (|input|+1)`), and the consume loop above never re-charges a state:

```
add_thread(list, t, sp):
    if t.pc ∈ list.visited: return               # dedup — first (highest-priority) wins, no charge
    list.visited.add(t.pc)
    charge regex_step                            # ONE step per instruction visited (the only charge site)
    switch prog[t.pc]:
        Jmp x:        add_thread(list, {x, t.saves}, sp)
        Split x, y:   add_thread(list, {x, t.saves}, sp); add_thread(list, {y, t.saves}, sp)   # x first (priority)
        Save n:       s2 := t.saves.with(n, sp); add_thread(list, {t.pc+1, s2}, sp)          # a new version (§4.1)
        AssertStart:  if sp == 0:   add_thread(list, {t.pc+1, t.saves}, sp)
        AssertEnd:    if sp == len: add_thread(list, {t.pc+1, t.saves}, sp)
        AssertLineStart: if sp == 0 or input[sp-1] == '\n':   add_thread(list, {t.pc+1, t.saves}, sp)
        AssertLineEnd:   if sp == len or input[sp] == '\n':   add_thread(list, {t.pc+1, t.saves}, sp)
        _:            list.append(t)             # Char / Any / AnyChar / Class / Match — parked for the consume loop
```

A real implementation makes `add_thread` **iterative** (an explicit work stack, pushing the `y`
arm of a `Split` before `x` so `x` is processed first = higher priority) so a long Jmp/Split chain
in a large program cannot overflow the native stack — the same native-stack discipline as the
parser's depth limit.

**Leftmost-first acceptance.** Threads are processed in priority order. When a thread reaches
`Match`, it records `matched` and the inner loop **breaks**, discarding the lower-priority threads
*at the current position* — they cannot yield a more-preferred match. Higher-priority threads
already advanced into `nlist` keep running; if one reaches `Match` at a later position it
**overwrites** `matched` (it is more preferred). When all threads die, the last recorded `matched`
is the answer, with its capture slots. This is exactly Perl/PCRE leftmost-first greedy semantics
(Russ Cox, *Regular Expression Matching: the Virtual Machine Approach*).

**Capture slots** are code-point offsets into the (possibly case-folded, §1) subject; `⊥` (unset)
prints as NULL in `regexp_match` (Slice 2). A new version of the slots on `Save` is what the
priority discipline costs; for the boolean operators it is dead weight but kept for engine
uniformity.

For the ordinary unanchored wrapper, a run of initial `Save` instructions followed by a
literal `Char` admits a shortcut. Suppose the only parked threads are that `Char` at pc
`k` and the wrapper's `AnyChar` at pc 1, in that order. Consuming a nonmatching code point
recreates the same two threads: `Jmp` at 2, `Split` at 0, the saves at 3 through `k−1`,
`Char` at `k`, and `AnyChar` at 1. That is exactly `k+1` explored states. At the new
position the literal thread carries only the initial saves, all set to that position.
A core may scan a consecutive run of such misses and charge their combined steps. A batch
must stop before any due cancellation poll or cost ceiling, leaving the boundary position
to the ordinary VM. A core that polls cancellation at every position can still specialize
the transition by charging the single position's full cost and running its normal checkpoint
before examining the next code point. This also preserves the first crossed ceiling and the
partial cost reported on abort.

The same two-thread state can also skip **failed literal starts**. Suppose a candidate
advances through `a` consecutive `Char` instructions, then fails at the next `Char`.
If the first literal never occurs again in that span (including the mismatching code point),
the wrapper starts no competing candidate. After the mismatch only the fresh literal and
wrapper threads remain. Each of the `a+1` input positions costs `k+1` wrapper states;
each of the `a` advances explores one additional literal state. For example, matching
`needle[0-9]+` against `nxxxxx` costs 31 steps after the initial closure: six positions
at five steps each, plus one advance to the first `e`.

A scan can combine completed failures and ordinary misses. It bounds lookahead by at most
`k+2` states per position when computing checkpoint headroom. If it encounters an
overlapping start, a nonliteral instruction, or the scan boundary before proving a failure,
the ordinary VM resumes at that candidate's start with its capture history intact.
Only the final candidate in a batch may be inspected without being consumed. Its inspected
interior contains no other start, so the additional lookahead is linear in the input length.
Rust and TypeScript resume ordinary candidate execution when a cancellation poll is due
at every position. This keeps speculative reads within the current polling interval.

The overlap shortcut applies when `w` consecutive copies of the same literal start at pc `k`,
followed by a different literal at `k+w`. Suppose the parked pcs are exactly `k+w, …, k, 1`
in priority order. On another copy of the repeated character the oldest start dies, the next
`w` threads each advance one instruction, and the wrapper seeds a fresh start. This reproduces
the same ordered pcs at a cost of `w+k+1` explored states. A batch of `n` such characters
keeps the captures of the surviving threads and installs the initial saves for each new start
at its own code-point offset. The same cost and cancellation boundaries apply. The ordinary
VM handles the position that breaks the run, including a match of the following literal,
and the end-of-input checkpoint.

For a boolean search whose entire body is a nonempty fixed literal interleaved with
capture saves, the active starts can be represented by the longest literal prefix ending
at the current position. Every other advanced start is a nonempty proper suffix of that
prefix that is itself a prefix (a border). A Knuth–Morris–Pratt failure table enumerates
these borders and finds the next longest prefix in amortized linear time over the input.

For a prefix of length `i`, advancing its last character visits the subsequent saves and
the next parked instruction (a `Char` or the final `Match`). Their count is the distance
between the two instruction addresses. Precompute the sum of this distance and the sum
for the longest proper border, with sum zero for the empty prefix. The instruction ranges
for the advanced starts are disjoint. Seed the search at cost `k` and charge each consumed
position `k+1` wrapper states plus the precomputed sum for its new longest prefix.
A full match has the earliest surviving start because every match has the same length.
Both a full match and exhaustion still perform the VM's final zero-charge checkpoint.
Rust and TypeScript guard each position individually when cancellation is armed.
Otherwise they may sum at most 4,096 positions at a time, stopping at the first complete
match. Each position visits at most the program size in states. After charging the seed,
bound each window so even this upper bound costs strictly less than the smaller remaining
statement and lifetime budget. If one position could reach a ceiling, charge its actual
states and guard it individually. This also covers a ceiling already reached by the seed.

### 4.1 Capture slots — a persistent array

`regex_step` is the meter's only measure of match work, so each step must stand for a bounded
amount of it. A `Save` that copied the thread's whole slot array did `2·(ngroups+1)` work for one
step, and `MAX_REGEX_PROGRAM` allows about 16k groups. With 4000 groups, a pattern did thousands of
times the work its cost showed: a search took about 8 s to reach a ceiling of 10⁶.

So a thread's slots are a **persistent array**. A `Save` does work bounded by a constant,
independent of `ngroups`, and leaves the previous version intact for the other threads that hold
it. Every core uses the same shape: a tree whose leaves hold 16 slots and whose interior nodes hold
16 subtrees, with depth the smallest `d` such that `16^d ≥ 2·(ngroups+1)` (1 to 4 under
`MAX_REGEX_PROGRAM`). A missing subtree means every slot under it is unset, so a search starts from
an empty tree. `with(n, sp)` copies the nodes on the path from the root to slot `n`, at most four
nodes of 16 entries, and shares every other node.

A one-level tree is a single leaf of exactly `2·(ngroups+1)` slots, and a pattern of up to 7 groups
keeps it as a plain flat array, copied whole on a `Save` (at most 16 slots) as before the tree
existed. That case is nearly every real pattern, and the per-row cost of a regex filter is mostly
its `Save` copies, so it must stay as cheap as a flat copy. A tree node adds a pointer and an object
header per version, and costs a garbage-collected core more than a pointer-free array. Each core
therefore compiles its VM once per representation (Go and Rust generics; a branch in TS), so a
small pattern's thread is a pc and its flat array. Against the flat-copy engine, per-row filter and
capture workloads run at the same speed or faster in every core.

A boolean search or a gated ends run can discard capture writes. It still visits and charges
every `Save` and follows the normal thread priority through the same per-position cost checks.

The representation is not observable. Matches, capture spans, `regex_step` counts, and abort points
are those of the copying description above; the fixtures (§9) pin them, and
`expr/regexp_many_groups.test` exercises three-level trees. Consumers read only the slots they need,
`O(depth)` each. Only `regexp_match` and `regexp_matches` read every group of a match, and they pay
for each through `scalar_byte` (§8).

### 4.2 The dedup set

The `visited` set is an array over the program's instructions, stamped with a generation number:
`marks[pc] == generation` means `pc` was visited at the current position. Moving to the next
position increments the generation instead of clearing the array. When the counter wraps, the
array is cleared once.

A compiled program keeps its set and reuses it for every search, both the searches of one call
(the global loops of §8–§8c) and the calls of later rows. So a search does no setup work in
proportion to the program, only the states it explores, which `regex_step` meters. Before, a
30000-instruction program whose searches each explored a few states spent most of its time
clearing a fresh array per search. Concurrent users of one program each get their own set.

---

## 5. Constant-pattern precompilation

The common case `col ~ 'literal'` must compile **once**, not per row. At **resolve** time, if the
pattern operand is a constant text literal, the pattern is compiled and the program stored on the
resolved node (`RExpr::Regex.program = Some(prog)`); a non-constant pattern stores `None` and
compiles per row at eval. (Precedent: jed already mutates a resolved node at plan time —
`fold_uncorrelated_in_rexpr`.)

**A constant pattern that does not compile** raises where it is first compiled at run time, for the
`regexp_*` functions and `substring`'s regex form: the node is built as for a non-constant pattern,
so the first row that reaches the call raises the error (`2201B`, or `54001` for an oversized
program) and a call no row reaches, a `NULL` argument, a `CHECK` no row evaluates and `EXPLAIN`
raise nothing. This is PostgreSQL's timing — it compiles a function's pattern at the first call —
except that PostgreSQL folds an all-constant call and raises while planning, which jed never does
([builtin-registration.md](builtin-registration.md) D7, §7 step 6b; corpus
`expr/regexp_constant_pattern_timing.test`). It is a prepare hook's rule (§3.2 item 4 there), so the
functions keep it when they register as signatures. The `~`, `~*`, `!~`, `!~*` and `SIMILAR TO`
operators and `SIMILAR` `substring` still raise at resolve; PostgreSQL raises for an operator while
planning when it is a restriction (its selectivity estimator compiles the constant pattern), at the
first call elsewhere. (Not built in Rust and TypeScript yet: they raise at resolve.)

**Charging compile cost deterministically** (the cross-core contract):

- **Constant (precompiled):** charge `regex_compile × |program|` **once per statement execution**,
  on the node's **first evaluation** (tracked by a one-shot flag on the resolved node), then
  `guard()`. Never per row. A node short-circuited away and never evaluated charges no compile (no
  work, no cost). Every core compiles the identical program (the fixtures guarantee it), so the
  count is identical.
- **Non-constant:** charge `regex_compile × |program|` **each time** the pattern is compiled (each
  row whose pattern value is evaluated) — genuinely repeated work, correctly metered.

For `~*` the pattern is folded *before* compilation — `fold_lower_simple` over its literal
characters and class members, never the letter after a backslash (§1) — so the precompiled program
is that of the folded pattern, and each subject is folded whole before matching (the ILIKE
precedent). A non-constant pattern gets the same fold before its per-row compile.

---

## 6. Resource bounds (untrusted-query safety, §13)

Two independent gates, mirroring the §13 two-gate model (a structural cap *and* the cost ceiling):

1. **Linear time by construction.** The Pike VM is O(program × input) with no backtracking, so the
   classic ReDoS patterns (`(a+)+$`, `(a|a)*b`) run in linear time rather than exploding. This holds
   *independent of* the cost meter — it is why the engine is an NFA simulation, not a backtracker.

2. **Deterministic cost meter** — two units in [`schedule.toml`](../cost/schedule.toml), accrued and
   guarded exactly like `decimal_work` (charge, then guard; [cost.md](cost.md) §3):
   - **`regex_compile`** — one unit per NFA instruction *emitted* while compiling a pattern. Bounds
     pattern-compile + `{n,m}` unroll work. Charged `|program|`× per compile (§5).
   - **`regex_step`** — one unit per Pike-VM thread-step (each instruction dispatched in the main
     loop or the epsilon-closure). Bounds the match work; total ≤ `|program| × (|input| + 1)`.
     Guarded once per input position, so a runaway match aborts **`54P01`** deterministically.

3. **`MAX_REGEX_PROGRAM`** — a fixed cross-core constant (**32768** instructions), checked
   *projectively* during emission (§3.3): a pattern whose compiled program would exceed it raises
   **`54001`** (`statement_too_complex`) at compile, before any large allocation. This guards the
   *unlimited* handle (`max_cost = 0`, the trusted path), where the cost ceiling cannot — exactly
   analogous to `MAX_EXPR_DEPTH` (parser nesting) and `MAX_COMPOSITE_DEPTH` (catalog depth), the
   other two structural-complexity triggers of `54001` (cost.md §7/§7b). The constant is pinned in
   `impl/go/spec_constants_test.go` and a `resource/regex_program_limit.test` corpus entry.

`2201B` is for a *malformed* pattern; `54001` for a *well-formed but too-large* one. Both surface at
compile (resolve for a constant pattern, eval for a per-row pattern).

---

## 7. Errors

| code | when |
|---|---|
| `2201B` `invalid_regular_expression` | malformed pattern: unbalanced `(`/`[`, trailing `\`, unknown escape of an ASCII letter or digit, quantifier with no atom, `{n,m}` with `m<n` (§2) |
| `22025` `invalid_escape_sequence` | a `SIMILAR` escape string of two or more code points (§8f) |
| `2200C` `invalid_use_of_escape_character` | a `SIMILAR` pattern with more than two `e"` separators (§8f) |
| `54001` `statement_too_complex` | a well-formed pattern whose compiled program exceeds `MAX_REGEX_PROGRAM` (§6) |
| `54P01` `cost_limit_exceeded` | accrued `regex_compile`/`regex_step` (plus the statement's other cost) reaches the handle's `max_cost` (§6) |
| `42883` | a non-text operand to `~ ~* !~ !~*` (operator does not exist) |
| `22023` `invalid_parameter_value` | the `g` flag on a function that does not take it — all but `regexp_replace` / `regexp_matches` (§8c) — and the §8b numeric-argument checks |

`2201B` borrows PostgreSQL's SQLSTATE for the same condition (the LIKE/`22025` precedent of reusing
PG codes for the analogous condition). Its message is `invalid regular expression: {detail}` with a
short, **deterministic** detail (e.g. `"unbalanced parenthesis"`, `"quantifier operand missing"`) —
the message is part of the cross-core contract, so the detail strings are enumerated in this doc and
the corpus, not free-form.

**Detail strings (canonical):** `"unbalanced parenthesis"`, `"unbalanced bracket expression"`,
`"quantifier operand missing"`, `"trailing backslash"`, `"invalid escape \X"` (with the offending
char), `"invalid repetition count"` (`{n,m}`, `m<n` or non-numeric).

---

## 8. Slice 2 — `regexp_replace` / `regexp_match`

Two scalar functions over the same engine (the boolean operators ignore captures; these consume
them):

- **`regexp_replace(source, pattern, replacement [, flags])` → text.** Replace the **first** match
  (or **all** with the `g` flag) of `pattern` in `source` by `replacement`. The replacement is a
  *template*: `\1`…`\9` splice in capture group 1…9, `\&` the whole match, `\\` a literal backslash.
  Those are the **only** special sequences (PostgreSQL `appendStringInfoRegexpSubstr`): any other
  `\<c>` — `\0` included — keeps **both** characters literally (the backslash is copied and `<c>` is
  read again as plain template text), and a trailing lone `\` is a literal backslash:
  `regexp_replace('abc', '(b)', '\0')` = `a\0c`, `regexp_replace('abc', 'b', '\x')` = `a\xc`. A
  reference to a group the pattern does not have, or one that did not participate, expands to
  nothing. (These are template back-references *into the replacement string* — NOT regex
  backreferences, so they do not compromise the RE2 linearity.) No match → `source` unchanged. A NULL
  arg → NULL.
- **`regexp_match(source, pattern [, flags])` → text[].** The capture array of the **first** match:
  element `i` is group `i`'s captured substring (group 0 omitted when there is ≥1 group, matching
  PG: the array is groups 1..n; a pattern with no group returns a 1-element array of the whole
  match). An unset (`⊥`) group element is **NULL**. **No match → NULL** (the whole result, not an
  empty array).

`flags` is a short text: `'i'` (case-insensitive, = the `~*` fold of §1: the subject whole, the
pattern's literals only), `'g'` (global, `regexp_replace`
and the set-returning `regexp_matches` only). Unknown flag → `2201B`; `'g'` on `regexp_match` is
PostgreSQL's `22023` (§8c). These are jed's first **text-returning** and **text[]-returning**
functions; they resolve through a dedicated `RExpr::RegexFunc` node carrying the result in the
surrounding `ResolvedType` (the array/range-function precedent), not the scalar-`result` `ScalarFunc`
path. Cost: `operator_eval` (the call node) + `regex_compile` (once, constant pattern) + `regex_step`
(the match), plus, for a global replace, the match is re-run from the end of each match (each run
metered). Both are amplifiers ([cost.md](cost.md) §8.1): `regexp_replace`'s template can repeat
the captures, and nested groups make `regexp_match`'s array repeat the subject once per group. Each
sizes its exact output from the recorded capture slots, then charges `scalar_byte` for it and
reserves it against the scalar allowance ([memory.md](memory.md) §1) before building it.
`regexp_replace` expands its template once per match, and a reference to an unset or absent group
expands to nothing, so the output alone does not pay for that walk. It also charges `scalar_byte`
for the template's UTF-8 bytes once per match, before it sizes the output. `regexp_match` charges
each match's array as it sizes it, so sizing stops at the ceiling (§8c).

---

## 8b. Slice 3 — `regexp_count` / `regexp_instr` / `regexp_substr` / `regexp_like`

PostgreSQL's four **Oracle-compatibility** scalar functions (PG 15+), over the same Pike VM and the
same `RExpr::RegexFunc` node. Each is STRICT (a NULL argument → NULL). Unlike Slice 2 these take
**integer** positional arguments alongside the text ones; the BASIC subset **agrees with PostgreSQL**
(it is the RE2 subset that overlaps PG), so the corpus rows oracle-check.

The shared kernel is **non-overlapping match iteration** from a code-point start position — the same
advance rule the global `regexp_replace` already uses (after a match `[s,e)`, continue at `e`; an
**empty** match `s==e` advances at `e+1` so a nullable pattern can't loop). `regexp_count` runs it to
exhaustion; `regexp_substr`/`regexp_instr` stop at the **N-th** match.

- **`regexp_like(string, pattern [, flags])` → boolean.** TRUE iff `pattern` matches somewhere in
  `string` — exactly `string ~ pattern` (or `~*` with `'i'`). The simplest of the four; reuses the
  boolean `is_match` directly (no start parameter).
- **`regexp_count(string, pattern [, start [, flags]])` → integer.** The number of non-overlapping
  matches at or after the 1-based `start` (default 1). An empty-capable pattern matches the empty
  string at each gap (`regexp_count('abc', 'x*')` = 4: before `a`, `b`, `c`, and at end). `start`
  past the end → 0. **Note** the 3-argument overload's 3rd argument is `start` (an integer), **not**
  `flags`; `flags` appears only in the 4-argument form (the PG overload set).
- **`regexp_substr(string, pattern [, start [, N [, flags [, subexpr]]]])` → text.** The substring
  matched by the **N-th** match (1-based `N`, default 1) at or after `start`. `subexpr` (default 0)
  selects a parenthesized capture group within that match — 0 = the whole match, *k* = group *k*.
  A pattern with **no** capture group has one "subexpression", the whole match, so `subexpr = 1`
  selects it there (`regexp_substr('abc', 'b', 1, 1, '', 1)` = `b`; PostgreSQL's
  `setup_regexp_matches` falls back to `npatterns = 1`) — `subexpr = 2` on it is still out of range.
  No N-th match, an out-of-range `subexpr` (> the pattern's group count, or > 1 for a group-less
  pattern), or a group that did not participate → **NULL**.
- **`regexp_instr(string, pattern [, start [, N [, endoption [, flags [, subexpr]]]]])` → integer.**
  The 1-based position of the **N-th** match's `subexpr` span. `endoption` (default 0) picks **0** =
  the position of the first character of the span, **1** = the position *following* the last
  character. No N-th match, out-of-range `subexpr`, or a non-participating group → **0**.

**Argument validation** (before the pattern compiles, matching PG's order — a bad `start` beats a bad
pattern): `start` < 1, `N` < 1, `subexpr` < 0, and `endoption` ∉ {0, 1} each raise **`22023`**
(`invalid_parameter_value`) with the offending parameter named (`invalid value for parameter
"start": 0`). *Caveat:* a **constant** pattern is precompiled at resolve (§5), so a malformed
constant pattern surfaces its `2201B` before any per-row argument check — a deliberate, narrow
ordering divergence from PG for the (pattern-invalid **and** argument-invalid) case only; every
single-error case agrees.

**Flags.** Only `'i'` (case-insensitive) is meaningful here. `'g'` is rejected with PostgreSQL's
`22023` (§8c); any other flag is `2201B` (jed's RE2 flavor owns a smaller flag set than PG, §1 — PG
accepts `c/m/n/p/q/s/t/w/x` and rejects an unknown one with `22023`, a documented flavor
divergence). The numeric arguments are **strictly typed** integers: a non-integer
in a numeric slot is `42883` (no matching overload), jed's strict-typing stance rather than PG's
implicit text→int cast. Cost is unchanged from Slice 2: `operator_eval` + `regex_compile` (once for a
constant pattern) + `regex_step` per match step explored across the iteration.

---

## 8c. Slice 4 — `regexp_matches` / `regexp_split_to_table` / `regexp_split_to_array`

PostgreSQL's remaining `regexp_*` functions, over the same Pike VM and the same `RExpr::RegexFunc`
node. Two are **set-returning** (FROM-clause row sources on the SRF machinery of
[functions.md](functions.md) §10); the third is their scalar array sibling. All three are STRICT and
take `(string, pattern [, flags])`. The behavior is PostgreSQL 18's (`setup_regexp_matches` and
`build_regexp_split_result` in PG's `regexp.c`), and every corpus row is oracle-checked.

- **`regexp_matches(string, pattern [, flags])` → setof `text[]`.** One row per match. Each row is
  shaped like `regexp_match`'s result (§8): groups 1..n, or a one-element array of the whole match
  when the pattern has no group, with an unset group element NULL. Without `'g'` the function
  returns at most one row, the first match. With `'g'` it returns every non-overlapping match, using
  `regexp_replace`'s global advance: after a match `[s,e)` the next search starts at `e`, or at
  `e+1` when the match was empty. So an empty match can follow a non-empty one at its end:
  `regexp_matches('abc', 'b*', 'g')` yields `{""}`, `{b}`, `{""}`, `{""}`. No match means zero rows,
  where `regexp_match` returns NULL.
- **`regexp_split_to_array(string, pattern [, flags])` → `text[]`.** The pieces of `string`
  between the matches of `pattern`, found with the same global advance, then the text after the
  last match. Capture groups do not matter. PostgreSQL ignores **degenerate** matches, and so does
  jed. A match is degenerate when it starts at the end of the subject (`s = len`), or when it ends
  no later than the previous match, degenerate or not (`e ≤ previous e`, taking the previous end as
  0 before the first match). Such a match splits nothing. So an empty match at the start, at the
  end, or right after another match splits nothing: `''` splits `'abc'` into `{a,b,c}`, `'b*'`
  splits it into `{a,c}`, and the empty string is `{""}` (one empty piece).
- **`regexp_split_to_table(string, pattern [, flags])` → setof `text`.** One row per piece of
  `regexp_split_to_array`.

**Flags.** `'i'` works as everywhere else: the matching folds both sides, and the returned text is
the original-case substring. `'g'` is meaningful only to `regexp_matches` (and `regexp_replace`).
Every other function rejects it with PostgreSQL's `22023`, `<name>() does not support the "global"
option`. This includes `regexp_match`, the split functions, which find every match anyway, and the
Oracle-compat functions of §8b. The check runs after the unknown-flag check (`2201B`, §1), which is
PG's order. An earlier slice had folded `'g'` into the unknown-flag `2201B`; that divergence had no
overriding reason, so it is gone.

**NULLs.** A NULL argument makes `regexp_split_to_array` NULL and makes the two SRFs produce zero
rows (`null = "empty_on_null"`).

**Plan shape.** An SRF call resolves through the same `resolve_regex_func` as the scalars, with the
same text slots and the same constant-pattern precompilation (§5), into one `RegexFunc` node with
the internal kind `Matches` / `SplitToTable`. That node is the relation's single argument. Its eval
runs the whole match and returns an internal one-dimensional array of the row values: each match's
`text[]`, or each split piece. The SRF producer unpacks that array into rows. The array is a
transport between the call node and the producer and never reaches SQL. The produced column is
named after the function, or after the alias or `AS m(c)`, by the single-column function-alias
rule. It is typed `text[]` / `text` and takes the combined collation of the arguments, like any
function with a collatable result. The arguments are implicitly lateral, so
`FROM t CROSS JOIN regexp_matches(t.s, …)` runs once per row of `t`. A constant pattern still
compiles once per statement. The SELECT-list position stays deferred for every SRF, so
`SELECT regexp_matches(…)` is `42883` (ledgered).

**Cost.** The call node charges what `regexp_match` charges: one `operator_eval`, `regex_compile`
(once per statement for a constant pattern with constant flags, else per call), and `regex_step`
for every search, and, like `regexp_match`, `regexp_matches` is an amplifier ([cost.md](cost.md)
§8.1): after the search it sizes every match's capture array from the recorded slots, charging
`scalar_byte` for each array as it sizes it and guarding after each, then reserves the total against
the scalar allowance before building any row. Sizing reads every group of every match, so a pattern
with thousands of groups and many matches would otherwise do that work before any guard.
Each produced row then charges one `generated_row` ([cost.md](cost.md) §3 "`generated_row`").
`regexp_split_to_array` is a scalar, so it charges no `generated_row`. The split functions charge
no `scalar_byte`: their pieces partition the subject, so their text never exceeds it.

---

## 8d. Compile modes for jsonpath `like_regex`

The jsonpath `like_regex` predicate ([jsonpath.md](jsonpath.md) §4.3) compiles its pattern with
PostgreSQL's XQuery flag translation, which needs four compile modes the SQL operators do not use.
Each is a transform at parse time; the costs are unchanged, and only the line-anchor mode needs
instructions of its own.

- **Newline-sensitive** (the default for `like_regex`, PostgreSQL's `REG_NLSTOP`). A negated
  bracket class `[^…]` does not match `\n`: the parser adds `\n` to its range list before
  normalizing. `.` already excludes `\n`, and the predefined escapes (`\D \W \S` included) are
  unchanged, as in PostgreSQL.
- **Dot-all** (the `s` flag). `.` matches every code point, `\n` included: it compiles to a `Class`
  instruction over an empty negated class instead of `Any` (one instruction either way). A negated
  bracket class matches `\n`, the SQL operators' behavior.
- **Line-anchor** (the `m` flag, PostgreSQL's `REG_NLANCH`). `^` compiles to `AssertLineStart` and
  `$` to `AssertLineEnd` (§3.1): each also matches just after / just before a `\n`, so `^b$` matches
  `"a\nb"`. Only `\n` breaks a line (`$` does not match before a `\r`). `\A` and `\z` keep the string
  anchors. It combines with either of the modes above: `m` without `s` keeps `.` and `[^…]` off
  `\n`, as PostgreSQL's flag translation sets `REG_NLSTOP` and `REG_NLANCH` independently.
- **Quote** (the `q` flag). The whole pattern is a literal: every metacharacter of §2 is escaped
  with `\` before parsing, so the program is a sequence of `Char` instructions.

Case-insensitive matching (`i`) is the `~*` fold of §1, applied before the quote transform. A quoted
pattern is all literal, so with `q` the fold covers every character; without it, the letter after a
backslash is kept, so `\D \W \S \A` keep their meaning.

---

## 8e. The regex `substring(text, text)` / `SUBSTRING(text FROM pattern)`

PostgreSQL's POSIX-regex substring: `substring(string, pattern)`, and the special form
`SUBSTRING(string FROM pattern)`, which the parser rewrites to that call
([string-functions.md](string-functions.md) §4). It returns the text of the **first** match of
`pattern`: when the pattern has at least one capture group, the text the **first** group captured
(a non-capturing `(?:…)` group does not count); otherwise the whole match. No match, or a first
group that did not take part in the match (`'o(x)?b'`), is **NULL**. STRICT: a NULL argument is
NULL. There are no flags.

It is exactly `regexp_substr(string, pattern, 1, 1, '', k)` with `k = 1` if the pattern has a group,
else `0`: the same `RegexFunc` node (the internal kind `Substring`), the same constant-pattern
precompilation (§5), and the same cost — one `operator_eval`, `regex_compile`, and `regex_step` per
step explored. Like `regexp_substr` its result is a slice of the subject, so it charges no
`scalar_byte` ([cost.md](cost.md) §8.1).

**Overload choice.** `substring(text, text)` is a catalog row beside the position forms
`substring(text, integer [, integer])`, chosen by the generic overload rule. A text second argument
selects it, and so does an untyped one (a bare string literal, `NULL`, or `$N`), because `text` wins
among the candidates ([functions.md](functions.md) §9.1), as in PostgreSQL. So
`SUBSTRING('hello' FROM '2')` searches for the pattern `2` and returns NULL, and a `$1` there is typed
`text`; `SUBSTRING('hello' FROM 2)` is the position form. Before this overload landed such calls were
`42883`. A `bytea` subject has no regex form (`42883`).

**Match choice.** The match is jed's leftmost-first match (§4), so where PostgreSQL's ARE engine
would prefer a longer match the results differ: `SUBSTRING('xabcd' FROM 'ab|abc')` is `ab` in jed and
`abc` in PostgreSQL. This is the flavor divergence of §1, ledgered in `oracle_overrides.toml` for the
corpus rows that show it. The three-argument SQL-standard form `SUBSTRING(s FROM pattern FOR escape)`
is PostgreSQL's `SIMILAR` substring (§8f).

---

## 8f. `SIMILAR TO`, `similar_to_escape`, and the `SIMILAR` substring

The SQL-standard pattern surface, over the same engine. PostgreSQL implements it by translating the
SQL pattern into a regular expression; jed takes the same translation, so the patterns, their
results, and the translated text agree with PostgreSQL 18. `SIMILAR TO`'s operators are all regular,
so nothing here compromises the linear-time guarantee (§6).

```sql
s [NOT] SIMILAR TO p [ESCAPE e]              -- boolean; NOT SIMILAR TO is the negation
similar_to_escape(p [, e])                   -- the translation, → text
SUBSTRING(s SIMILAR p ESCAPE e)              -- ≡ substring(s, p, e), → text
SUBSTRING(s FROM p FOR e)                    -- the same call (an untyped FROM/FOR prefers text)
```

### 8f.1 The translation `similar_to_escape(p [, e])`

`similar_to_escape` returns PostgreSQL's translation (`similar_escape_internal`) byte for byte. The
escape character is `e`, or `\` when `e` is omitted; an empty `e` means no escape character; an `e`
of two or more code points is **`22025`** (`invalid escape string`). STRICT (a NULL argument is
NULL). The pattern is read one code point at a time, with three pieces of state: *after escape*,
*in class*, and the class start counter `k`:

| read (in order of precedence) | emitted |
|---|---|
| after escape, `"`, not in class | a part separator (below); a third separator is **`2200C`** |
| after escape, any other `c` | `\c` (in a class this also sets `k = 3`) |
| the escape character | nothing; *after escape* is set |
| in class, `c` | `c`, with a `\` doubled to `\\`; `]` closes the class when `k > 2`; else `^` adds 1 to `k`; else `k = 3` |
| `[` | `[`, enters a class with `k = 1` |
| `%` | `.*` |
| `_` | `.` |
| `(` | `(?:` |
| `\ . ^ $` | `\` then the character |
| any other `c` | `c` |

So `]` is literal right after `[` or `[^`, and closes the class anywhere later, as in PostgreSQL.
`| * + ? { } )` pass through as regex syntax, and a class's contents are regex class syntax. A
trailing lone escape character emits nothing. The whole is wrapped as `^(?:` … `)$`. The first
separator emits `){1,1}?(` and the second `){1,1}(?:`, so a pattern of three parts `p1 #" p2 #" p3`
becomes `^(?:p1){1,1}?(p2){1,1}(?:p3)$`, and one of two parts becomes `^(?:p1){1,1}?(p2)$`. The
**part texts** `t1`, `t2`, `t3` are what the parts emit between these separators.

Two engine rules make the translation compile as PostgreSQL's does. Every escape `\c` for a `c` that
is not an ASCII letter or digit is the literal `c` (§2), so `\%` is a percent sign. And `SIMILAR`
compiles in the dot-all mode (§8d), where `.` matches a newline: PostgreSQL's `.` does, and `%` and
`_` must match any character. An unknown escaped letter is still `2201B` (`\b` is a backspace in
PostgreSQL), and so is a class item the engine lacks (`[[:alpha:]]`, §2).

**Cost.** A growth kernel ([cost.md](cost.md) §8.1), like `like_escape`: one `operator_eval`, plus
`scalar_byte` per output byte when an argument is not constant.

### 8f.2 `SIMILAR TO`

`s [NOT] SIMILAR TO p [ESCAPE e]` binds at the comparison level (precedence 35), like `LIKE`. The
parser desugars it as PostgreSQL does: to `s ~ similar_to_escape(p [, e])` (`!~` for `NOT`), on the
`Regex` node with its *similar* flag set, so the pattern compiles in the dot-all mode. (A `~` written
over an explicit `similar_to_escape(…)` call is an ordinary `~`, where `.` does not match a newline.)
The operands are text, as for `~`: a non-text operand is `42883`. The pattern operand is evaluated
before the NULL check, so a NULL subject does not hide a bad escape (`22025`), as in PostgreSQL.

When `p` and `e` are constant text, the resolver translates them and precompiles the result (§5);
a translation error then surfaces at resolve, even over no rows. The cost per row is then one
`operator_eval` and the `regex_step`s of the match, plus `regex_compile` once per execution. A
non-constant pattern adds `similar_to_escape`'s cost and a compile per row.

### 8f.3 The `SIMILAR` substring `substring(s, p, e)`

The SQL standard's `SUBSTRING(s SIMILAR p ESCAPE e)`: `p` must match the whole of `s`, and the
result is the text matched by the part between the two `e"` separators. PostgreSQL's rule, which jed
follows: **the first part matches as little as possible, then the middle part as much as possible**,
and the third part the rest. With one separator there is no third part. With none, the result is
all of `s` when `p` matches it. No match is NULL. STRICT, as PostgreSQL's inlined definition is: a
NULL constant argument makes the call NULL; otherwise every argument is evaluated, then any NULL is
NULL, so a NULL subject value does not hide a bad escape. It is the `substring(text, text, text)`
catalog row; `ESCAPE` is required in the `SIMILAR` form, as in PostgreSQL.

jed's leftmost-first search (§4) cannot choose that split by itself, so a pattern with separators
runs four searches over the part texts, each linear. Each part compiles alone (dot-all), so a part
must be a well-formed pattern: a `(` closed in a later part is `2201B` (PostgreSQL accepts it, a
ledgered divergence). Two wrappers replace §3.2's, both gated:

```
leftmost:  0: Split 3, 1        rightmost:  0: Split 1, 3      # rightmost: the prefix is greedy
           1: AnyChar                       1: AnyChar
           2: Jmp 0                         2: Jmp 0
           3: Gate                          3: Gate
           4: Save 0  <body>  Save 1  Match
```

`Gate` (listing `gate`) is zero-width: a thread passes it only at a position in the run's *gate set*.
Under the lazy prefix the match starts at the leftmost gated position that leads to one; under the
greedy prefix, at the rightmost (a later start has the higher priority, and dedup keeps it). An
*ends run* is the VM of §4 except that a thread reaching `Match` records its position in an *end
set* and does not stop the run. With `n` the subject length:

| program | body | run | gate set | result |
|---|---|---|---|---|
| A | `(?:t1)` | ends run | `{0}` | `E1` = where the first part can end |
| B | `(?:t2)(?:t3)$` (`(?:t2)$` for two parts) | leftmost search | `E1` | no match → NULL; else its start `i` |
| C | `(?:t2)` | ends run | `{i}` | `E2` = where the middle part can end |
| D | `(?:t3)$` | rightmost search | `E2` | its start `j` |

The result is `s[i..j]` (two parts: `s[i..n]`, with no C or D). Without separators the program is
the §3.2 program of `^(?:t1)$`, and a match returns `s`.

**Cost.** One `operator_eval`, then `regex_compile` for every instruction of every program (once per
execution when `p` and `e` are constant, else per row, plus the translation's `scalar_byte`s), and
the `regex_step`s of each run. The result is a slice of `s`, so it charges no `scalar_byte` itself.

**Divergences** (ledgered where the corpus shows them): the cross-part parenthesis above; a `~`
over an explicit `similar_to_escape(…)` keeps jed's `.` (no newline); and the two-argument
`substring(s, similar_to_escape(p, e))`, PostgreSQL's definition of the three-argument form, is the
leftmost-first §8e search in jed, so it can split the parts differently.

---

## 9. Cross-core fixtures

Three TOML fixture families in [`spec/regex/`](../regex/) (the `spec/encoding/` precedent), the
binding determinism contract:

- **`program_vectors.toml`** — `(pattern, flags) → (instruction listing, instruction count)`. Each
  core compiles the pattern and asserts the emitted program and `|program|` (= `regex_compile` cost)
  match the listing exactly. This is THE compile-determinism check.
- **`match_vectors.toml`** — `(pattern, flags, input) → (matched?, capture spans, regex_step cost)`.
  Each core runs the VM and asserts identical result, capture offsets (code-point), and step count.
- **`similar_vectors.toml`** — `(pattern, escape, input) → (translation, SIMILAR TO result,
  SIMILAR substring, regex_compile and regex_step cost of each)` (§8f).

Per CLAUDE.md §10 these are verified by **per-core unit tests** (cross-core compile/cost identity is
structurally outside the SQL corpus's reach); the SQL-observable behavior lives in the conformance
corpus (§11).

---

## 10. Deferred / excluded

**Deferred follow-ons** (each a later slice; `0A000` if attempted before then):
- The SELECT-list position of `regexp_matches` / `regexp_split_to_table` (deferred for every SRF,
  [functions.md](functions.md) §10). The functions themselves **landed in Slice 4** (§8c), and the
  Oracle-compat functions in Slice 3 (§8b).
- `\b` word boundary, POSIX `[[:class:]]`, numeric escapes `\xHH`/`\x{…}`, the `m`/`x` flags and
  inline `(?i)` on the SQL operators. (The `s` and `m` flags exist only for jsonpath `like_regex`, §8d.)
- A lazy-DFA fast path (perf only — same semantics); regex-driven index acceleration (anchored
  `~ '^literal'` → a PK/index bound, the point-lookup precedent).

**Not planned:** Unicode-property classes `\p{…}` (they would need the collation bundle's
property tables); `\p` stays an invalid escape.

**Permanently excluded** (would force backtracking, defeating the linear-time guarantee):
backreferences `\1`, lookaround `(?=)`/`(?!)`/`(?<=)`/`(?<!)`, named groups.

---

## 11. Conformance

- Capabilities ([manifest.toml](../conformance/manifest.toml)): `expr.regex_match` (`~`/`!~`),
  `expr.regex_imatch` (`~*`/`!~*`, builds on `expr.regex_match`), `resource.regex_program_limit`;
  Slice 2 adds `func.regexp_replace`, `func.regexp_match`; Slice 3 adds `func.regexp_count`,
  `func.regexp_instr`, `func.regexp_substr`, `func.regexp_like`; Slice 4 adds
  `func.regexp_matches`, `func.regexp_split_to_table`, `func.regexp_split_to_array`; §8e adds
  `func.substring_regex`; §8f adds `expr.similar_to` and `func.substring_similar`.
- Corpus: `suites/expr/regex.test` (operators, NULL/42883/2201B, code-point/astral, `# cost:` pins),
  `suites/resource/regex_program_limit.test` (`54001` boundary, jed-specific — not oracle-checked),
  `suites/expr/regexp_functions.test` (Slice 2), `suites/expr/regexp_oracle_functions.test` (Slice 3),
  `suites/query/regexp_srf.test` (Slice 4), `suites/expr/regex_case_insensitive_escapes.test` (the
  §1 pattern fold keeps escape letters: `\D \W \S \A` under `~*` and `'i'`), `suites/expr/substring_regex.test`
  (§8e), `suites/expr/similar_to.test` and `suites/expr/substring_similar.test` (§8f).
- **Oracle divergence** (§7 conformance): jed's flavor is the RE2 subset, so only the **PG-agreeing
  subset** is oracle-checkable (`mise run corpus:check`); flavor-divergent cases (a pattern PG accepts
  via a backref, greedy-edge differences) get **hand-authored expected output + an
  `oracle_overrides.toml` entry**. Cost is never oracle-checked (jed-specific).
- A NoREC metamorphic relation (`col ~ p` ≡ `NOT (col !~ p)`) and a `bench/` regex workload, per the
  §10 growth obligations.
