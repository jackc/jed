# Host extensibility — design

> How a host application extends the engine with its own **functions**, **composite types**,
> and (where reasonable) **core scalar types** — and how that is done *without* dissolving the
> commitments that make jed jed: cross-core byte-identity (CLAUDE.md §2/§8), determinism
> (CLAUDE.md §10, [determinism.md](determinism.md)), the deterministic cost bound (CLAUDE.md
> §13, [cost.md](cost.md)), and "boring, explicit code over clever abstraction" (CLAUDE.md §10).
>
> The organizing idea — proposed by the maintainer and adopted here — is a **PostgreSQL-style
> catalog type system**: every type, built-in or host-supplied, is a catalog entry that names
> the functions for its text format, binary format, and sort order. That **blurs the line**
> between system and extension types at the *interface*. This doc's central job is to show that
> the line does not vanish — it **moves**, from "type machinery" (where it can and should
> disappear) to "**who owns the cross-core determinism contract**" (where it is load-bearing and
> must stay). §2 is that argument; everything else follows from it.
>
> **Status: a framework + proposal — with the §5 dispatch foundation built, composite types (and
> composite-as-key, §14 step 2) landed, the host-function injection seam (§14 step 3) shipped,
> host functions in persisted indexes (§14 step 4) landed, and host types (steps 4c–7) landed.** Five pieces are real: (a) resolution
> for the **built-in** named scalar functions and aggregates is data-driven over the generated catalog
> tables (§5, all three cores, behaviour-preserving); (b) **composite (row) types have shipped** as a
> landed feature ([composite.md](composite.md), `format_version` 9 — the *open type* pivot §3 rests
> on); (c) **host scalar functions over existing types have shipped** (§4.2 / §14 step 3, all three
> cores): a host registers scalar functions on the immutable `Environment` passed at open/create (originally a frozen `ExtensionRegistry`) and they
> resolve + evaluate through a registry dispatch arm beside the built-in one — the function *seam* of
> §5.1; (d) **host functions may back a persisted expression / partial index** (§7 Model B, §8.1,
> §14 step 4, `format_version` 31, all three cores): the registry entry carries a `component_id` +
> `semantic_version`, the index catalog persists the resolved dependency, and reopen re-checks it
> (read → skip / heap scan; write → refused). Registration is **registry-only, no SQL DDL** (Model B,
> §7); (e) **host scalar types, casts, operators and GiST opclasses** (§4.2.2, §4.3, §6, §14
> steps 4c–7, `format_version` 67, all three cores) as specified in [host-types.md](host-types.md),
> with PostgreSQL's `inet`/`cidr` as the corpus-tested worked example. **Everything else here remains
> a proposal**: the full `TypeExpr` model (§3), host comparators and GIN opclasses, host-code cost
> metering (§9), the host determinism ledger (§10), and the *general* graded missing-on-reopen
> verdict (§11) beyond indexes and host types. The doc defines
> the target shape, ties it to the existing determinism/cost/conformance contracts, and records the
> open forks (§13) for the maintainer. Its open steps are tracked in [TODO.md](../../TODO.md) (*Host extensions*).
> When a section is ratified, make the downstream edits in §15 in the same change.
>
> **Decided 2026-12-06, not built: [layout-classes.md](layout-classes.md)** supersedes §5's
> verdict on the built-in type method-set and §13 Fork A, and replaces §3.2's ladder with a layout
> class plus optional hooks. The engine is to branch on a closed set of layout classes instead of
> on type names, so that a host type can claim every fast path a built-in type has and a built-in
> type becomes a preloaded registry entry. The sections below are edited as each of its steps
> lands; until then they describe what is built.
>
> **This revision (2026-07-17) reconciles the doc against current reality and an adversarial design
> review.** The material changes from the previous draft: the `TypeExpr` type model (§3) replaces
> the loose "in-memory `Type` gains arms" framing; the capability ladder splits **Equatable from
> Ordered** and drops the host key *decoder* (§3/§4.3); the extension `type_code` is corrected from
> the stale `14` (which collides with the landed composite type) to the **next free code** (`21` then; `25` through `format_version` 73, retired at v74 for the type
> directory, §6);
> **component identity** becomes a five-field version tuple, not one "version" (§6/§7); host function
> collision is **signature-level, not name-level** (§4.2); the index connection gains
> **resolved-dependency persistence** (§8, a soundness fix) and the **opclass registry** (§8.2);
> the blunt `XX002`-brick reopen failure is replaced by the **graded per-object verdict** already
> designed in [compatibility.md](compatibility.md) (§11); and cost is stated as **cooperative
> accounting, not a sandbox** (§9). §5 now separates the dispatch **seam** (add an arm — the host
> prerequisite) from the **dogfood** (remove built-in arms — optional, benchmark-gated) and sequences
> the **function seam before the type seam** (§5.1/§14).

> **Governing principle — the host-extension boundary ([CLAUDE.md](../../CLAUDE.md) §13).** Read
> this whole doc through one lens: jed's fundamental guarantees (cross-core byte-identity, self-describing
> files, single-file storage, transaction boundaries, untrusted-query safety) bind **jed's own engine
> and built-in surface**, not host extensions. A host may relax any of them for its own extension as
> it judges appropriate and **owns the consequences** — the whole point is to *enable* PostGIS-class
> extensibility, not to police it. So wherever this doc reads as jed *enforcing* a guarantee on a host
> — the cost gate (§9), the graded reopen verdict (§11), taint containment (§10), the conformance
> harness (§12) — read it as a **safe default plus an opt-in tool that protects jed's *core*
> guarantees and that the host may relax**, never a mandate jed imposes on what the host builds.
> jed's job is the stable foundation and a clean seam; the freedom above it is the host's. §2 (the
> line that *moves*, not vanishes) is this principle in full.

---

## 1. The frame — jed already has the pg_type vtable, inlined as match-arms

PostgreSQL's catalog matches each type with functions for its text format (`typinput` /
`typoutput`), its binary format (`typreceive` / `typsend`), and its sort order (the default
btree opclass), plus typmod handling for parameterized types. jed has **every one of these
pieces already** — they are just expressed as hand-written `match` arms scattered across each
core rather than named as one interface and reached through indirection:

| pg_type slot | jed's existing piece | Where it lives today |
|---|---|---|
| `typinput` / `typoutput` | literal parser + renderer (the `I`/`B`/`D`/`T`/`R` render tags) | hand-written per core; tag in [conformance.md](conformance.md) §1 |
| `typreceive` / `typsend` | the **value codec** (1-byte presence tag + per-type body) | spec'd in [../fileformat/format.md](../fileformat/format.md) §"Value codec"; hand-written per core |
| btree opclass (sort) | the **comparator** + the order-preserving **key encoding** | `encoding.method` names it in [../types/scalars.toml](../types/scalars.toml); kernel hand-written per core, vectors in [../encoding/](../encoding/) |
| `typmodin` / `typmodout` | the `numeric(p,s)` / `varchar(n)` typmod stored in the catalog column entry | [../fileformat/format.md](../fileformat/format.md) catalog section |
| canonicalize | decimal/interval value-canonicalization, NaN-on-store ([float.md](float.md) §10) | hand-written per core |

So [../types/scalars.toml](../types/scalars.toml) is **already a pg_type-style catalog**: each
`[[type]]` row carries `id`, `aliases`, `family`, `storable`, an `encoding.method` *name*, a
`collation`, a render tag, and parameterization caps. The data-over-code split (CLAUDE.md §5) is
already drawn — the *descriptor* is shared data, the *method bodies* are hand-written per core
(this is the same boundary [codegen.md](codegen.md) draws for the function catalog).

**The one thing missing is the indirection — and today there is none for types.** The method
*name* (`"uuid-raw16"`, `"int-be-signflip"`) resolves to a kernel by a hardcoded `match` on the
in-memory type. Concretely (a code audit of the Rust core, mirrored in Go/TS): `ScalarType` is a
**closed 17-variant enum** and adding a scalar ripples through ~15 exhaustive matches (the value
codec encode/decode, the `type_code` ↔ scalar pair, the `eq3`/`lt3`/`gt3`/`render` comparators,
the order-preserving key encoder, `width_bytes`/`is_fixed_width`/`rank`, the per-family
predicates); there is **no** type registry. Extensibility is the act of routing that resolution
through a **registry** the host can also populate — exactly PG's `pg_type` → `pg_proc`
indirection. Once a type is "a catalog entry whose methods resolve through a registry," a
host-supplied type and a built-in type are the **same kind of thing** to the engine. That is the
blur the maintainer wants; §5 shows it is already the reality for *functions* and a small
conceptual step for *types*.

---

## 2. The line that moves, not vanishes — who owns cross-core determinism

Here is the qualification that governs the whole design. In PostgreSQL there is **one**
implementation, so a type's `typsend` *is* the byte format, definitionally. jed's identity is
the opposite (CLAUDE.md §2): **G2 — `rust == go == ts == ruby`, byte-for-byte** — is the
honesty mechanism, and there is no reference implementation to defer to. The four guarantees
([determinism.md](determinism.md) §1) decide everything below:

- **Built-in type / function.** *jed* owns G2/G3: the spec + the conformance corpus + the byte
  fixtures force every core to agree. This is non-negotiable and unchanged.
- **Host-defined composite type.** G2/G3 are preserved **by construction** — the codec is
  *derived* from fields that are already cross-core-identical (§4.1). The host writes no codec.
- **Host-defined core (scalar) type.** The host supplies the codec **in each core's language** —
  a Go `encode` and a Rust `encode`, possibly by different authors. jed **cannot** enforce that
  they agree. The G2/G3 obligation **transfers to the host**.

So the system/extension line does not disappear; it relocates from the type machinery to the
**ownership of the determinism contract**:

> Built-in: jed owns G2/G3. Host composite: G2/G3 hold by construction. Host scalar: **the host
> owns G2/G3** — jed offers the harness (§12) as an *opt-in tool* to prove it cross-core, and
> containment (§10) as a *safe default* that keeps an undischarged relaxation from silently reaching
> jed's *own* guarantees. Neither is a mandate on the host: a single-core host need not run the
> harness, and a host may relax containment for its own surface and own the result (CLAUDE.md §13,
> the host-extension boundary).

**The mitigation that makes this livable: G2 only bites a host that ships its custom type on
more than one core.** The overwhelmingly common embedder uses *one* language; for them the
cross-core worry evaporates entirely — they need only round-trip and sort sensibly, which is a
single-core G1 property the host controls outright. And a host that *is* multi-core is, by
definition, capable of running jed's conformance harness against its own type.

**This is not a bolt-on — it is the existing float precedent generalized.** A binary float is
class **A** in the ledger ([determinism.md](determinism.md) §6, [../conformance/determinism_exceptions.toml](../conformance/determinism_exceptions.toml)):
its computed values drop G2/G3 but are *contained* (§4 of that doc — taint propagates; a tainted
value may not silently flow through `WHERE` / `ORDER BY … LIMIT` / a narrowing `CAST` and change
the row multiset). A host scalar type or a non-cross-core host function is **exactly that** — a
**host-owned ledger entry**. jed already has the full vocabulary (G1–G4, classes B/A/I/P, taint,
containment, the default-deny posture); host extensibility is its natural extension, not a new
contract.

---

## 3. The type model — `TypeExpr`, and where the container axis stops

Today the in-memory type is `Type = Scalar(ScalarType) | Composite(CompositeRef) | Array(Box<Type>)
| Range(Box<Type>)` — a closed scalar enum, a *nominal* composite (a by-name catalog reference),
and two *structural* containers (element carried inline). To hold host types cleanly, make the
model explicit as three constructors:

```
TypeExpr =
    Builtin(ScalarId)                     -- the closed compiled-in scalar set (i16 … jsonb)
  | Nominal(DatabaseTypeId)               -- a catalog object: a composite OR a host scalar type
  | Apply(BuiltinConstructor, [TypeExpr]) -- a structural container: array<T>, range<T>
```

Three properties are load-bearing:

- **`Nominal` unifies composite and host-scalar at the *representation* level, keyed by a stable
  id, not a SQL name.** A composite and a host scalar type are both "a catalog object with an id
  and a method-set" — the same arm, resolved the same way. Using a **`DatabaseTypeId`** (not the
  current `CompositeRef { name }`) decouples type identity from the SQL-visible name, which §6/§7
  need for dependency pinning. **But the unification is representational, not behavioral**: a
  composite is **self-describing** (its field list is persisted, so any core reopens it with no host
  code — §4.1) while a host scalar is **opaque** (decoding needs the host's registered codec — §4.3).
  Same arm, opposite reopen behavior; §11's manifest is what keeps that distinction legible.

- **`Apply` is a *closed* set of builtin container constructors. Host-defined type *constructors*
  are out of scope (Fork F1, §13).** A host cannot introduce a new container kind (`Foo<T>`) — that
  would require host-supplied recursive codecs, type inference, constructor syntax, subscripting, and
  capability derivation, a far larger surface than a host *scalar* type, for a rare need. The
  container axis stays jed-owned. A host "container-ish" value (a vector, a geometry) is expressed as
  a **host scalar with an opaque body** (§4.3) or a **composite** (§4.1).

- **The structural↔nominal split has a principled boundary: identity-as-a-bijection-on-element.**
  `array<T>` is structural because array type identity **is a bijection on the element type** — there
  is exactly one `int[]` per `int`, with no surface to name or distinguish a second (PG materializes
  a companion `_int4` type, but that identity is a bijection too, so a structural representation
  computes the identical identity — [array.md §10.2](array.md)). **Range identity is *not* a
  bijection on its subtype**: PostgreSQL permits multiple range types over one subtype with different
  `canonicalize`/ordering choices. jed's six built-in ranges are structural only *by coincidence of
  the built-in set* (one per subtype); a **future host-defined range must therefore be `Nominal`,
  not `Apply`** — it carries a canonicalization choice that its subtype does not determine. This is
  the sharp form of "defer host ranges": they are not a structural-container extension at all.

### 3.1 Container capabilities are *derived* from the element (the payoff of structural)

Because `array<T>` is structural, its methods are **derived** from `T`'s, not implemented per
element type — exactly as PostgreSQL's `array_ops` is polymorphic over `anyarray` (one
implementation, not one per `_int4`/`_text`). So the moment a host scalar type `geo_point` supplies
the capabilities below, `geo_point[]` becomes valid **with no additional host code**:

| `geo_point[]` capability | derived when `geo_point` supplies… |
|---|---|
| storable | Storable (text-in/out, bin-in/out) |
| element-wise `=` / DISTINCT / GROUP BY | Equatable |
| element-wise order / `ORDER BY` | Ordered |
| array as a B-tree key | Keyable (order-preserving element bytes) |
| `array_ops` GIN over `geo_point[]` | Equatable + a canonical term encoding (§8.2) |

This is the strongest argument for keeping containers structural: one array implementation,
parameterized by the element's registered method-set, rather than a materialized array type (and a
re-implemented array opclass) per element.

### 3.2 The type-method interface — a capability ladder

A type is a value of this method-set. For built-ins each method *is* the existing hand-written
kernel; for host types it is registered code; the interface is identical either way (the "catalog
model"). Capabilities are acquired **progressively** — the host supplies only as far up the ladder
as its type needs, and each rung unlocks a class of use. The **split of Equatable from Ordered** is
deliberate: some useful host types are equatable with no sensible total order (PG separates its
hash/equality opclasses from btree ordering), so bundling them (as the previous draft's single
"comparable" tier did) is wrong.

| Rung | Host supplies | Core owns | Enables |
|---|---|---|---|
| **Storable** | text-in (`typinput`, `22P02` on bad input), text-out (`typoutput`), bin-in/out (the value-codec body); optional **canonicalize** | NULL presence tag + length framing of the opaque body | columns, parameters, results |
| **Equatable** | `equals` (or "canonical bytes are equal") | 3VL derivation | `=` `<>`, `DISTINCT`, `GROUP BY`, hash join/agg |
| **Ordered** | a **total** `compare(a,b) → Lt\|Eq\|Gt` | NULL sort position (§2) | `<` `<=` `>` `>=`, `ORDER BY`, `MIN`/`MAX` |
| **Keyable** | an **order-preserving** `key-encode(value) → bytes` — *encoder only* | **self-delimiting framing** of that key (length-prefix / terminator-escape) so index components and the row-key suffix stay parseable — **no host key-decoder** | `PRIMARY KEY`, `UNIQUE`, ordered index |
| **Indexed** | access-method-specific opclass routines (§8.2) | the shared tree machinery | GIN / GiST domain-specific indexes |
| **typmod-in/out** (optional, orthogonal) | parameter parse/format (`numeric(p,s)`, `varchar(n)`) | the catalog typmod slot | parameterized types |

Two refinements over the previous draft, both from the review:

- **No host key *decoder*.** The host produces order-preserving bytes; jed frames them
  self-delimitingly (the same terminator-escape it already uses for variable-width `text`/`bytea`
  keys, [encoding.md §2.4/§2.6](encoding.md)), so the row-storage-key suffix after a host key is
  still recoverable without decoding the host value. Keyable is therefore *encode-only*, halving the
  host's tier-3 burden.
- **The Keyable invariant is a conformance property, not a hope.** A host's `compare` and
  `key-encode` must agree exactly:

  ```
  sign(compare(a, b)) == sign(memcmp(key(a), key(b)))
  compare(a, b) == 0   iff   key(a) == key(b)
  ```

  The §12 harness tests **this joint property**, not merely that each method round-trips
  independently — a host whose comparator and key encoder disagree is the classic silent
  index-corruption bug, and it is exactly what jed's no-reference-implementation stance cannot
  discover any other way.

  **As built** ([layout-classes.md §13.3](layout-classes.md), [host-types.md §2.3](host-types.md)):
  the ladder is a layout class plus hooks. A type compares by its class (Storable through Keyable
  with no host method), or supplies only `key-encode` and jed derives `equals`, hash and `compare`
  from the key, so the invariant above holds by construction; or it declares itself not
  comparable, stopping at Storable as `json` does. Equatable-without-Ordered and a host `compare`
  beside the key are not built yet.

Two cross-cutting declarations the registration also carries (contracts, not methods):

- **cross-core-deterministic?** — does the host assert (and the harness verify, §12) that
  text/bin/compare/key are byte-identical across the cores it ships? Default **no** → the type is
  tainted (§10). Render tag **`X`** (proposed): text-out compared verbatim like `T` when declared
  cross-core-deterministic, and like the float `R` tag (host-supplied tolerant compare) when not.
- **cost contribution** — see §9 ([cost.md](cost.md) §6); required on any handle with a non-zero
  `max_cost` (the untrusted-query surface, CLAUDE.md §13).

---

## 4. The three kinds of extension, ranked by how cleanly they land

### 4.1 Composite types — safest; derived codec; G2 free; **landed** (and the early key win)

`CREATE TYPE addr AS (street text, zip i32)`. The host supplies only the **shape** — a field
list of *existing* types (built-in or previously-defined composite). **No host codec code at all.**
jed derives every method compositionally from fields that are already cross-core-identical:

- **bin-in/out** = a NULL-bitmap over the fields followed by each field's value-codec body, in
  declaration order. One generic codec, parameterized by the field list — not code per type.
- **compare** = lexicographic over fields (PostgreSQL row-comparison semantics); 3VL `=` matches
  PG (`ROW(1,NULL) = ROW(1,2)` is NULL), the *sort* order is total (NULLs per the field rule).
- **key-encode** = compose the per-field key encodings — **this machinery already exists** as the
  composite-PRIMARY-KEY encoding ([encoding.md §2.10](encoding.md), the nullable presence tag §2.2).
- **text-out** = a generic `(a,b,c)` renderer with PG's field-quoting rules; **text-in** parses it.

Because every method is derived from cross-core-identical parts, **G1–G3 hold by construction** —
no ledger entry, no harness obligation. A composite value is **self-describing and portable** — its
field list is persisted in the type catalog (§6), so *any* jed reads a file containing it without
the host's code. This is why composites are both the safest and the most portable extension, and
why the type itself **shipped first** ([composite.md](composite.md), `format_version` 9): the open
`TypeExpr` (§3) is *already real* for composite.

**The one derived-and-cheap indexable custom type — composite-as-key, ✅ landed.** A composite
`PRIMARY KEY` / ordered index / `UNIQUE` over an all-keyable-field type is now supported (the recursive
`composite-field-slots` encoding, [encoding.md §2.15](encoding.md) — the **third** container key after
`range` §2.11 and `array` §2.14). It is the **only indexable custom type with zero host codec and zero
determinism transfer** (derived, G2-free), and it was **independent of the entire host-code registry**,
so — exactly as this delivery order intended — it landed *ahead* of the host-scalar ladder (§14 step 2),
byte-identical across all three cores + Ruby. The lone remaining `0A000` key axis is an
**array-of-composite** element (the array key admits only scalar elements).

### 4.2 Host-defined scalar functions — no type-system change; high value

These operate over **existing** types (or, once §4.3 lands, host types), so they touch the function
catalog, not the type catalog. Reuse the *shape* of a [../functions/catalog.toml](../functions/catalog.toml)
`kind = "function"` entry, but as a **runtime function registry** the resolver consults **after** the
codegen'd static `OPERATORS` table (the structure §5 already built for built-ins). What registration
must carry:

- **A signature over type patterns, and signature-level (not name-level) collision.** Key the
  registry by `(name, [TypePattern…]) → TypePattern`, and reject only an **identical signature**, not
  every reuse of a name. A host must be able to add `abs(geo_point)` while the built-in `abs(decimal)`
  keeps working — PostgreSQL overloads by input types, and blanket name rejection (the previous
  draft's rule) forecloses the common polymorphic case. A built-in wins on an *exact*-signature
  collision (propose `42723 duplicate_function` only for the identical signature). This extends the
  existing family-based overload selection (`family_matches`) the resolver already runs. A call that
  matches no signature exactly — built-in or host — goes to the argument-coercion pass
  ([arg-coercion.md](arg-coercion.md) §4.2): host candidates are scored with the built-ins by
  per-type coercion costs, a built-in wins a tie, and the kernel receives values converted to its
  declared types (an integer for a `decimal` parameter, an `f32` for an `f64` one). A slot may also
  be a family, a polymorphic pseudo-type or an array or range type, and the result a rule over the
  arguments (§4.2.6).
- **Unknown-typed arguments** — a bare `NULL`, an untyped `$N`, and a bare string literal no
  overload takes as text — resolve against host signatures by the generic rule of
  [functions.md](functions.md) §9.1, each declared type standing for a family of one type: an unknown
  argument fits any slot, a `text` slot is preferred among several candidates, a disagreement
  without one is `42725`, and the argument adopts the selected slot's declared type. The built-in
  overloads are tried first, so a host overload never changes how a call that has a built-in
  candidate resolves.
- **Call notation** (§4.2.7): parameter names, constant defaults for trailing parameters and a
  `VARIADIC` last parameter, matched by PostgreSQL's rules.
- **A name a dedicated resolver owns** (`lower`, `upper`, `mod`, `date_trunc`, `timezone`, the
  jsonpath and JSON-image functions — every built-in scalar name whose call a hand-written resolver
  types rather than the catalog's rows) takes host overloads like any name. The resolver runs first,
  over the arguments as written, as jed's registrations precede a host's
  ([builtin-registration.md](builtin-registration.md) D1). When it declines the call — `42883`,
  `42804` or `42725`, the decline set of a built-in operator's step 1 (§4.2.2) — the host functions
  of the name are matched as above (an exact signature, the coercion pass, unknown arguments); when
  none matches, a host argument's implicit-cast retry runs if the name has one
  ([host-types.md §5.2](host-types.md) *A resolver-routed function's argument*), and failing that
  the resolver's own error is raised. This is a built-in operator's order (§4.2.2 steps 1–4), so
  `lower(icase_value)` reaches a host `lower(icase)` and `lower(text_value)` stays the built-in's.
  A host function with a built-in's exact signature is still never called.
- **Function kinds** ([builtin-registration.md](builtin-registration.md) D10). The reserved tier
  fixes the kind of a built-in name. For other names the first registration fixes the kind,
  with one exception. A host scalar and a plain host aggregate can share a name at **disjoint
  argument counts**. For example, `ord_sum(a,b)` adds two values in one row and `ord_sum(a)`
  sums a group. The builder checks all registrations of that name in both directions, including
  defaults and both variadic forms (§4.2.7). Any overlap is `42723`, even for different argument
  types. Window functions, set-returning functions and ordered-set aggregates keep their own
  names. Database definitions retain the one-kind rule (D12).
  The built-in kinds are shared data: catalog.toml's `[[aggregate]]`, `[[window]]`
  and `[[set_returning]]` rows, its `hand_resolved_set_returning` list (the hand-resolved
  set-returning functions), the ordered-set aggregates and the `json[b]_object_agg` family; every
  other name in its function rows, the range constructors and `hand_resolved_functions` is scalar.
  Overloads of the same kind stay open (`lower(icase)`, `json_to_record(…)` — a FROM-only record
  function is a scalar name).
- **The reserved component.** A component identity, when given, must not be empty: the empty
  component is jed's own (builtin-registration.md D5), so `WithComponentID("")` on a host function
  or aggregate is `22023` at registration, as a host type's empty component is.
- **A vectorized / batched signature** — column-in → column-out. This is the single decision
  [cores.md](cores.md) §2.1 says keeps a *wrapped* core viable (it amortizes the per-row FFI upcall
  for Swift/Java/C#). Define the **batch ABI now**, but the executor may call it with a **batch of
  one** initially — batching helps scans and index builds; it **cannot** eliminate the upcall for a
  single-row write, and **error ordering must be identical to scalar** evaluation (a batch that
  raises must raise for the same row, in the same order, a scalar call would).
- **A cost contract** — one of the three [cost.md](cost.md) §6 designs (§9 below). Without one, the
  function is admissible **only** on a handle with `max_cost = 0` — i.e. *not* the untrusted-query
  surface (CLAUDE.md §13).
- **NULL handling** ([builtin-registration.md](builtin-registration.md) §3.1 item 3). A function is
  **strict** by default (PostgreSQL's `STRICT` / `RETURNS NULL ON NULL INPUT`): a NULL argument
  gives NULL without a call. Declared non-strict (`CALLED ON NULL INPUT`; Go
  `WithStrict(false)`), its kernel receives NULL arguments (§4.2.4 *NULL arguments*), and nothing
  in the engine treats the call as strict: a NULL argument does not make it NULL, and a predicate
  over it does not reject NULL. A registered cast is strict whatever its function declares — a
  NULL casts to NULL without a call, as PostgreSQL's casts do — and a host aggregate's step stays
  strict (§4.2.3).
- **A kernel context** (§4.2.4): every kernel's first parameter, through which it charges the
  meter, reserves scalar bytes, checks cancellation and reads the session inputs its volatility
  permits.
- **Volatility** (`immutable` / `stable` / `volatile`, PG's notion) governs planning: only an
  `immutable` function may back an index expression (§8.1) or be constant-folded
  ([planner.md §3.7](planner.md)), and any but a `volatile` one is a plan-time constant over constant
  arguments — a GIN or GiST operand evaluated once at scan open ([gin.md §6](gin.md)) — exactly as a
  non-volatile built-in call is.
- **Planner facts** (`traps`, default true, and `preserves_equality`, default false — the fields a
  built-in's catalog row carries, [functions.md §15](functions.md)): a function declared unable to
  trap, and not `volatile`, is a non-trapping value expression to the safe-conjunct gate, so a
  conjunct over it moves into a relation's scan or a derived body as one over a classified built-in
  does; declared to preserve equality too, it also moves into a grouped, `DISTINCT`, windowed or
  set-operation body ([planner.md §3.2, §3.5](planner.md);
  [builtin-registration.md](builtin-registration.md) §3.3 item 1, D2). A host operator and a
  registered cast take their function's declarations, as they take its volatility. jed trusts them
  as declared: a false `traps = false` can raise an error the query as written avoids, a false
  `preserves_equality` can split rows that should match. Go `WithTraps(false)` /
  `WithPreservesEquality(true)`; neither declaration affects folding, which reads volatility alone.
  A cross-core declaration (whether an `immutable` function is also
  byte-identical on every core, governing G2) is part of §10's design and is **not built**: the
  registration API has no such field, and nothing taints a host result today.
- **A checked result.** jed's strict type system is the engine's own invariant, so it does not take a
  kernel's word for its result (CLAUDE.md §13 — the host owns its consequences, but jed's codecs,
  comparators, and key encodings must never see a type violation). Every non-NULL result is checked
  at the call, on the row that produced it, before anything consumes it:
  - **wrong kind → `22000` `data_exception`**: the value's kind must match the declared result type
    (a kernel declared `-> i64` that returns `text`).
  - **integer out of the declared width → `22003` `numeric_value_out_of_range`**: one integer value
    carries every width (Rust `Value::Int(i64)`, Go `ValInt`, TS `bigint`), so a kernel declared
    `-> i32` returning `2^40` passes the kind check yet would otherwise surface as an "`i32`" holding
    `1099511627776` — comparing as one, widening through `CAST … AS i64` unchanged, and reaching a
    column write only to be caught by that site's own range check. It is trapped exactly like a
    built-in's result boundary (`i16 + i16 → i16`, [functions.md](functions.md) §7): the message is
    `value out of range for type <declared>`. TS's `bigint` carrier is unbounded, so there a declared
    `i64` result is range-checked too; Rust/Go cannot represent one past `i64`.

  - **a `json` or `jsonpath` result is read through its type's input**: a `json` text is checked as
    `json_in` checks it (`22P02` with its texts), and a `jsonpath` text is compiled by `jsonpath_in`
    and replaced by its canonical text (`42601` for a malformed path), so no malformed `json` and no
    non-canonical `jsonpath` reaches an operator, a codec or a column ([jsonpath.md](jsonpath.md) §1).
    A lane kernel's `json` or `jsonpath` result is checked the same way after its UTF-8 check.

  The checks run at replay, so a batched kernel's bad result raises at the same row, in the same
  order against other per-row errors, as a single-row kernel's (§4.2.1).

### 4.2.1 The batched kernel ABI — column-in, column-out (✅ landed, all 3 cores)

Every host function is evaluated through **one** kernel shape: a **batch kernel** over `n ≥ 1` rows.
A host registers either a batch kernel directly or the familiar single-row kernel, which the
registry adapts into a batch kernel (a loop over the rows). Results never depend on the difference;
only whether the executor prefetches does (rule 1 below).

**The call.** `args` is **column-major**: `args[j][i]` is argument `j` of row `i`; every column has
the same length `n ≥ 1`, and no value is NULL when the function is strict (the default — a row with
any NULL argument yields NULL, after all its arguments are evaluated, and is never sent to the
kernel; a non-strict function's rows carry their NULLs, §4.2.4). The kernel **appends** one result per row, in row order,
to an output column it is handed. It returns success, or an error; **on error, the number of results
it appended is the index of the failing row** — rows before it succeeded, and their results stand.
This prefix rule is what keeps error ordering identical to scalar evaluation without a per-row result
envelope, and it is the shape a wrapped core marshals once per crossing.

**Zero arguments.** A kernel learns the row count only from its columns, so a **zero-argument**
function's kernel — handed no columns — always receives exactly **one** row (`n = 1`): it appends one
result per call. The engine guarantees this by never prefetching a zero-argument call (eligibility
rule 2 below); batching buys nothing without argument columns to amortize.

| | Rust | Go | TS |
|---|---|---|---|
| batch kernel | `Box<dyn Fn(&mut HostContext, &[Vec<Value>], &mut Vec<Value>) -> Result<()> + Send + Sync>` | `func(ctx *HostContext, args [][]Value, out []Value) ([]Value, error)` (append to `out`, return it) | `(ctx: HostContext, args: Value[][], out: Value[]) => void` (push to `out`, throw on error) |
| register | `HostFunction::batched(name, args, result, kernel)` | `NewHostBatchFunction(name, args, result, kernel)` | `{ …, batchKernel }` in place of `kernel` |

**What the host promises.** A batch kernel is the row-wise map of a scalar function: result `i`
depends only on row `i`'s arguments (and, for a `stable` function, statement-stable state); it
processes rows in order and stops at the first row that fails, which is the row the scalar form would
have failed on. The engine defends its own invariants against a kernel that breaks the shape (all
`22000`): a successful return with fewer results than rows raises at the first unanswered row; a
return with more results than rows, or an error after answering every row, names no failing row and
raises at the batch's first row. Each result is still checked against the declared type (`22000`
wrong kind, `22003` integer out of the declared width — §4.2, as for a single-row kernel).

**Speculative batch and ordered consumption.** Before an evaluation
site reaches an eligible call, it can gather available arguments from
a bounded chunk, invoke the kernel once, and cache the outcomes through
the first reported failure. When evaluation reaches a call, it takes
that row's outcome, preserving SQL error order and strictness. If the
row is skipped, its outcome has no effect. A row past a reported error
starts a new chunk. A missing argument or a disabled prefetch slot
leaves the call to ordinary evaluation.

Charge the declared work and any size-scaled cost for each reached call,
check the result type, and honor context use as for a single-row call.
Prefetch works with both cost ceilings. The enclosing operator keeps
its deterministic checkpoints ([cost.md §6](cost.md)). Never repeat
work solely to determine which earlier charge crossed a ceiling.

An immutable lane kernel must give the same answer for identical
inputs and bindings. Within a packed fold, several occurrences can
consume a single successful invocation under the
[typed result reuse rules](layout-classes.md#74-host-lane-kernels).
The invocation count of a speculative kernel is an implementation detail.
Charge every logical occurrence. The rule does not extend to stable
or volatile kernels.

The common aggregate consumer can supply a [computed
column](layout-classes.md#common-aggregate-consumer) as a ready argument.
Apply FILTER before evaluating the argument. A consumer may prepare
a bounded prefix of selected inputs in order, retaining a checked
arithmetic error at its position. Dispatch the successful prefix and
surface the error only if execution reaches it. Charge the logical
work of each occurrence. Evaluate fallible operands even if another
argument is NULL. Preserve the first error and observable callback
order, including when handing off or spilling. This does not permit
unmetered arithmetic, conversions or loads by the prefetcher.

A call node is eligible for speculative prefetch when:

1. its function was registered with a **batch kernel** and is **not `volatile`**, and no earlier
   prefetch of the node in this statement used its context (§4.2.4 *Speculation*). A single-row
   kernel is only ever looped per row by the registry, so prefetching it would add engine work and
   speculative calls for no saving: it stays batch-of-one, called exactly on the rows replay
   evaluates. A volatile function's call set stays exactly the scalar one. An `immutable`/`stable`
   batch kernel may be invoked on rows replay never reaches (a later error, an early cursor close, a
   LIMIT window that ends mid-chunk, a row the `WHERE` rejects, an `OFFSET` row); those calls are
   wasted host work, not observable SQL behavior;
2. it has **at least one argument**, and every argument is **trivially evaluable** — a column
   reference, constant, or parameter — so the prefetch can evaluate it without a meter: such an
   argument is free (cost.md §3) and cannot raise, so the prefetch does no unmetered engine work. For
   the same reason a replayed row whose outcome *was* prefetched (its arguments proven non-NULL) may
   skip re-evaluating them: doing so would charge nothing, raise nothing, and not short-circuit, so it
   is unobservable. A column whose stored value is still **unfetched** (a large value the lazy load
   deferred, large-values.md §14) is not read by the prefetch — resolving it is engine I/O that can
   raise — so that row is not prefetched and replay evaluates its arguments and calls the kernel for
   it alone, after resolving it at the usual point;
3. it is evaluated **unconditionally, once per row**, at the site — reached from a root of the
   evaluated expression list (a projection item, an assigned value, an aggregate operand,
   a direct fold's grouping expression, or the `WHERE` predicate at a site that filters)
   only through nodes that evaluate every operand: a cast, unary minus, `NOT`, `IS [NOT] NULL`, an
   arithmetic operator, or a comparison. A call beneath `CASE`/`COALESCE`/`NULLIF`/`AND`/`OR`, another
   function's arguments, or inside a subquery stays batch-of-one. (A failing *earlier* operand ends
   the statement, so "unconditional" needs no exception for it.) The rule is about wasted work, not
   correctness: a conditional call would run the kernel on rows the guard exists to protect.

**Bounding the speculation.** A chunk is at most 1024 rows. On a metered handle the chunk for a node
with declared cost `c > 0` is further capped at `⌊headroom / c⌋ + 1` rows, where `headroom` is the
smaller remaining statement/lifetime budget: every replayed row charges at least `c`, so the kernel
never runs on more rows than the budget could pay for, plus the one that trips it. A batch kernel is
still host code (§9) — this bounds how far *jed* runs ahead, not what the kernel does per call.

**In-hand and pulled sites.** An **in-hand** site already holds its rows (the `Buffer` emitter's
windowed buffer) and prefetches straight from them. A **pulled** site produces rows one at a time
from a source — the streaming scan's B-tree cursor, the streaming sort's (or spool's) pull iterator —
so it first fills a **read-ahead window** from the source and then replays the window row by row
through its unchanged per-row pipeline, prefetching from the window. This is sound because, at every
pulled site, **pulling a row is not itself a metered event and has no other observable effect**:

- **Cost.** The scan's `page_read`/`value_decompress` block is charged up front for the whole
  interval, and its per-row `storage_row_read` is charged by the replay loop, not the pull (cost.md
  §3); the streaming sort charged its input when it sorted, and its `row_produced` is charged on
  emission. So reading a row early moves no charge and no guard.
- **Errors.** A source error met while filling the window — an I/O or checksum failure faulting the
  next leaf or reading a spill run — is **deferred**: the window ends there, and the error is raised
  only after replay has handed out every row read before it, which is exactly where the batch-of-one
  pull would have raised it (before that row's guard). If replay stops first — an earlier row's error
  or cost abort, a filled `LIMIT`, a closed cursor — the deferred error is dropped, because the
  batch-of-one pull would never have read that far.
- **Memory.** The sort's and spool's query-memory charge (memory.md §6.4/§6.6) is returned when the
  emission completes, not per pulled row, so moving a row from the sorter into the window changes no
  reservation. The window itself is bounded scratch (≤ 64 stored rows, each under `RECORD_MAX`
  inline) and, like the prefetch's argument columns, is not charged to the query-memory account: the
  account's trip point stays the batch-of-one one.
- **Lazy values.** Columns the lazy load left unfetched are resolved at replay, at the same point as
  before (after the row's `storage_row_read`); see rule 2.

A read-ahead window is used only when the site has an eligible call — otherwise the site pulls row by
row exactly as before. Its size is the smallest of **64**; on a metered handle, `⌊headroom / u⌋ + 1`,
where `u` is the per-row unit replay charges first (`storage_row_read` for a scan, `row_produced` for
a sort); and the rows the site can still emit: for a scan with a `LIMIT`, `offset + limit − passed`
(every pulled row raises `passed` by at most one, so the window never reaches past the row at which
batch-of-one would stop pulling), and for a sort, its remaining windowed rows. With `LIMIT 1` the
window is one row — batch-of-one. The window is narrower than the 1024-row in-hand chunk because,
unlike a buffer the site already holds, it keeps freshly pulled rows alive only to batch: that
retention is pure overhead in a core whose kernel call is cheap (Rust measured ~25–30 ns per row
above a few rows, about the same from 32 to 1024 rows, until its storage-scan window began decoding
each refill into the spent window's row buffers — benchmarks.md §8.2), so the window is kept small
while still cutting a wrapped binding's boundary crossings 64-fold. Recycling is a per-core
allocation choice, invisible to rows, cost, and errors.

**Sites.** The prefetch runs at:

- the **projection of the buffered blocking path** (the `Buffer` emitter — in hand: plain and
  filtered scans without a streaming order, index-bounded scans, joins, eager sorts, and grouped
  output);
- the **streaming primary-key scan** (pulled: a full or contiguous/interval-set primary-key scan whose
  order is the `ORDER BY` — `SELECT f(x) FROM t ORDER BY pk`, with or without `WHERE`, `DISTINCT`,
  `LIMIT`/`OFFSET`, through both the materialized drive and the lazy cursor) — for its projection
  **and** its `WHERE` predicate, each with its own prefetch over the shared window (the filter's at
  every pulled row, the projection's at each row that reaches it);
- the **streaming sort's** and the **spooled blocking buffer's** projecting emission (pulled);
- the **in-hand mutation sites** ([layout-classes.md §13](layout-classes.md) step 0): `UPDATE … SET`
  over the scanned target rows (from the first row that reaches the assignments, read from the
  stored rows); `MERGE … WHEN MATCHED … UPDATE SET`, for a call that reads only the source row (and
  constants or parameters), over the source rows placed in the `[target | source]` evaluation layout,
  from the first source row whose pair reaches the clause's assignments; and `RETURNING` over the
  `[new | old]` rows a statement wrote — each prefetching in chunks before its per-row evaluation;
- the **`WHERE` over rows in hand**: the blocking path's filter over the relation's rows, or a join's
  combined rows, once they are all read (the residual after pushdown, planner.md §3.2);
- **aggregate operands** on the grouped path: the operand of every aggregate without a `FILTER`,
  over the post-`WHERE` rows, prefetched afresh for each grouping set;
- **aggregate operands in the [common aggregate consumer](layout-classes.md#common-aggregate-consumer)**
  and computed grouping keys in a direct base-table fold
  ([memory.md §5.4](memory.md)). Prefetch eligible calls
  within a bounded window of the current leaf, projected input or
  [join output](layout-classes.md#common-aggregate-consumer),
  at most 256 rows and subject to the same remaining-budget cap.
  A repeated join match contributes a separate argument position.
  A missing side of an outer join supplies NULL. For existence joins
  use only selected outer positions. Preserve the same selection and
  NULL semantics through aliases and owned blocks.
  When a packed predicate can determine membership in advance, use
  the same selection for the scan and the callback arguments. Leading
  rejections can occupy input positions in that window. Only surviving
  rows supply arguments and an empty selection invokes no callback. See
  [layout-classes.md §7.4](layout-classes.md#74-host-lane-kernels).
  For a filtered operand require its own selection before dispatch.
  When unavailable, evaluate the call on demand after that filter passes.
  Otherwise an unfiltered call can start on a surviving row. A later row can still fail `WHERE`.
  A speculative result or error only takes
  effect when evaluation reaches that call. Gather only already available
  arguments, without forcing lazy reads, and retire the window before
  reusing storage or changing scans. Never use a batch outcome to skip
  charging a call, bypass result checks or suppress use of its context.
  Nonvolatile row callbacks may run in this fold on the ordinary
  per-survivor schedule. Volatile calls keep their original execution
  path. Bound scratch independently of the number of input rows;
- the **per-value cast loops**: a registered cast applied to a column of `INSERT … SELECT` rows on
  storing, the element-wise host cast of an array (§5.1 of host-types.md), and the conversion of a
  membership subquery's values (host-types.md §5.2). Each is one function over a run of values in
  hand, so it prefetches the run in chunks exactly as the buffer does — the per-value charge, the
  guard where the loop has one (the membership conversion's summed charge is made after the run, so
  its chunk is not capped by the meter) and the result check are replayed value by value, and a
  kernel error is answered at its value.

Each applies wherever that SELECT runs, including as a derived table, a CTE body, a set-operation arm,
or an `INSERT … SELECT` source. The other row-evaluation sites still call the kernel batch-of-one, as
follow-ons: the index-driven streaming scans (an ordered secondary-index, GIN, or GiST feed charges a
per-row point lookup at pull time, so its window would have to carry those charges to replay),
streaming joins, a join's `ON` condition (its candidate pairs are produced per outer row — by a hash
probe or an index-nested-loop seek, each charged as it runs — and combined one pair at a time, so no
run of pairs is in hand), the `WHERE` the columnar lane and the streaming sort's input evaluate
inside the tree walk (on each record as the walk decodes it into a reused scratch record,
packed-leaf.md §11 A3 — no rows are in hand, so it would need a read-ahead window inside the walk),
an aggregate operand under `FILTER` without a ready selection or on the
bounded-spill lane (its input is pushed to the fold row by row from a spool, memory.md §6.6), a
`MERGE` assignment call that reads the target row (a source row's target rows are found by its probe
inside the matching loop) or sits in a `NOT MATCHED BY SOURCE` clause, `INSERT … VALUES` (whose
constant arguments now fold, planner.md §3.7), and index build/maintenance over a host expression
(§8.1). Which rows a kernel is called with, and how often, is host-observable only; it is not part of
the cross-core contract.

**The call path's floor** ([layout-classes.md §11](layout-classes.md)). A host call costs a fixed
overhead above a built-in kernel; each core keeps it to: the function reached by its registry
index (no name lookup), no lock, no allocation per call beyond the argument and result storage a
batch reuses, and a result bound to its declared type without a lookup (a host value a kernel built
by name is re-tagged with the declared result type's entry, which costs a comparison, not a
search). In TypeScript a call that needs no asynchronous step runs without a generator. These are
per-core properties, invisible to rows, cost and errors; [benchmarks.md §8.2](benchmarks.md)
measures them.

#### Lane kernels ([layout-classes.md §7.4](layout-classes.md), step 6a)

A third kernel shape beside the single-row and the batch kernel. A **lane kernel** receives each
argument as a **lane**: a run of `n ≥ 1` values of the argument's layout class, in a typed column
with no per-value boxing, and writes each row's result into an output lane of the result class. It
exists so that a host function can be written as a loop a compiler (or later a SIMD kernel) can
vectorize; everything else is the batch kernel's contract above, unchanged.

**Lane forms.** A slot's lane form follows its declared type's layout class
([layout-classes.md §3](layout-classes.md)), built-in or host alike:

| Class | Go | Rust | TypeScript |
|---|---|---|---|
| `bool` | `Bool []bool` | `Lane::Bool(&[bool])` | `Uint8Array` of `0`/`1` |
| `int16` / `int32` / `int64` | `Int16 []int16` / `Int32 []int32` / `Int64 []int64` | `Lane::I16(&[i16])` / `I32` / `I64` | `Int16Array` / `Int32Array` / `BigInt64Array` |
| `float32` / `float64` | `Float32 []float32` / `Float64 []float64` | `Lane::F32(&[f32])` / `F64` | `Float32Array` / `Float64Array` |
| `bytes(n)` | `Bytes []byte`, `Stride` = `n` | `Lane::Fixed { bytes, stride }` | `{ bytes: Uint8Array, stride }` |
| `varbytes` | `Bytes []byte` (the blob), `Ends []uint32` | `Lane::Var { blob, ends: &[u32] }` | `{ blob: Uint8Array, ends: Uint32Array }` |

A lane holds each value as its class carries it, not the stored body: an integer class the integer
the class stores (`date` its day count, `timestamp` its microseconds, as
[encoding.md](encoding.md) fixes them; a host integer type its `i64` form), a float its IEEE
value, `bytes(n)` its `n` bytes (`uuid` its 16), and `varbytes` its content (`text` and `bpchar`
UTF-8, `bytea` its bytes, `json` and `jsonpath` their text, a host type its body). Row `i` of a `varbytes` lane is `blob[ends[i-1] : ends[i]]`, with `ends[-1]` read as `0`.
The `interval`, `decimal` and `jsonb` classes have no lane form yet: registering a lane kernel with
a slot or result of one is `22023` *host function F: a lane kernel cannot take type T*.

**The output.** The engine hands the kernel an output lane of the result class with room for `n`
rows: a fixed-width class as a typed column of length `n` (Go a slice, Rust `&mut [T]`, TS a typed
array; `bytes(n)` as `n × stride` zeroed bytes, in TS `{ bytes, stride }` as its input form) the
kernel fills by index; `varbytes` as `n` byte strings (Go `[][]byte`, Rust `Vec<Vec<u8>>`, TS
`Uint8Array[]`). The lane's typing replaces the batch kernel's kind check: an `int32` result lane
cannot hold an `i64`. A host type's results are then checked as a batch kernel's are (its class
check, host-types.md §2). A `text`, `bpchar`, `json` or `jsonpath` result is checked as
`convert_from(…, 'UTF8')` checks its input: an invalid sequence or a NUL byte fails that row with
`22021` *invalid byte sequence for encoding "UTF8": 0x…*, rows before it standing, so every core
answers a misbehaving kernel alike.

**Failure.** A kernel answers every row, or fails at one: Go returns `*jed.LaneError{Row, Err}`,
Rust `Err(LaneError { row, error })`, TypeScript throws `new HostLaneError(row, cause)`. Rows
before `Row` stand and the statement fails at row `Row` with `Err`, exactly as the batch kernel's
prefix rule; rows from `Row` on are discarded. Any other error names no failing row and is raised
as it is at the batch's first row (the prefix rule with no rows answered). A `Row` outside `[0, n)`
(or, in Go, a `LaneError` with no `Err`) is the kernel breaking the shape: `22000` at the batch's
first row, as a batch kernel's shape error is.

| | Rust | Go | TS |
|---|---|---|---|
| lane kernel | `Box<dyn Fn(&mut HostContext, &[Lane], &mut LaneOut) -> Result<(), LaneError> + Send + Sync>` | `func(ctx *HostContext, args []Lane, out *LaneOut) error` | `(ctx: HostContext, args: Lane[], out: LaneOut) => void` |
| register | `HostFunction::lanes(name, args, result, kernel)` | `NewHostLaneFunction(name, args, result, kernel)` | `{ …, laneKernel }` in place of `kernel` |

**How the engine calls it.** The same prefetch rules, charges, guards and
ordered errors apply to batch and lane kernels. A single-row call hands
the kernel lanes of one row. A direct fold may [decode a packed leaf into
lanes](layout-classes.md#74-host-lane-kernels) or gather argument values
first. Either route preserves the same strict NULL compaction, non-strict
NULL indicators, size charges and prefix error handling. No writable
callback buffer may expose page storage. Validate output and apply the
same context and preparation rules on both routes.

The executor may consume a typed result at its aggregate without an
intermediate SQL value. The same declared result type, prefix length,
row mapping, charges and errors apply. An output that needs a per-value
check still goes through that check at the call's evaluation point.
The same rules apply when [arithmetic within the aggregate](layout-classes.md#74-host-lane-kernels)
combines several prefetched results with ordinary columns. A fold may
[combine costs across rows](cost.md#61-the-columnar-lanes-under-a-ceiling)
within a checked window. This does not grant permission to call a kernel
on more inputs or change the host callback interface.

### 4.2.2 Host operators — overloads of the built-in symbols and new symbols (decided 2026-12-05; new symbols decided 2026-12-09, builtin-registration.md D11)

> **Decided:** a host may bind a binary operator symbol to a registered host function for operand
> types the built-in operators do not accept — an existing symbol, or a **new** one. The lexer reads
> operators by PostgreSQL's rule ([grammar.md §4](grammar.md)): any run of operator characters is one
> token whatever is registered, and a symbol the grammar does not rank is a *generic operator* at
> the "any other operator" rung. So a new symbol changes neither lexing nor precedence: the same SQL
> text parses identically under every environment, and only its resolution differs — as it already
> does through host functions. (Until D11 the lexer knew a fixed token set, and a host could bind
> only a symbol it already lexed.)

The motivating use is host types (§4.3): `geo_point && geo_point` reads better than
`geo_overlaps(a, b)`, and a host opclass (§8.2) maps operators to strategies, so it needs operators
over the host type to exist. The mechanism does not wait for host types. It also works over built-in
types the built-in operators reject, such as `bytea && bytea`.

**An operator is a name for a host function.** A host operator is not a separate kind of code. The
host registers a function (§4.2) and then binds a symbol to it:

```
register_operator(symbol, function_name, [left_type, right_type]
                  [, commutator] [, negator] [, selectivity])
```

The named function must already be registered with exactly that two-argument signature. The operator
takes everything else from the function: its kernel (single-row or batch), result type, strictness,
`volatility`, the planner facts `traps` and `preserves_equality` (§4.2), cost, and component
identity. A resolved `a && b` is the call node
`f(a, b)`, so it is evaluated, charged (declared cost, guarded against `max_cost`), batched (§4.2.1),
type-checked (§4.2 checked result), and recorded as a dependency (§7/§7.1/§8.1) exactly as the
call is. The function stays callable by its own name too, as PostgreSQL's operator functions are.

**Fixed arrays.** An environment operator binds a function whose argument and result
slots each name a fixed scalar or array type (§4.2.6). Use the function's declared
slots for both prefix and binary operators. An array of a known element type is
concrete even when the implementation uses the generic function machinery to
evaluate it. Compare the full type, including the element, with the usual array
canonicalization (`T[][]` denotes `T[]`). Preserve the operator's role and symbol
through coercion and evaluation. Existing reserved-operator precedence, duplicate
checks and unknown-operand rules apply. A GIN or GiST strategy over a scalar key
and an array probe requires that exact right-hand type after commutation and
coercion. This does not grant a host operator class on the array itself.
The function dependency representation (§8.0) and SQL `CREATE OPERATOR` are unchanged.

The operator itself may declare PostgreSQL's operator-level planner facts
([builtin-registration.md §3.3 items 5, 6](builtin-registration.md)): a **commutator**, which lets
an index bound serve `const OP col` as `col COM const`; a **negator**; and a **selectivity class**
(`match`, `matching`, default `opaque`) for the estimate. They are validated at registration as
CREATE OPERATOR validates them (a commutator or negator must already be registered, unless the
commutator is the operator itself over one type; the later of a pair links both; a contradiction is
`42P13`) and trusted as declared; [host-types.md §6](host-types.md) has the rule and the per-core
names (Go: `NewHostOperator(...).WithCommutator(s).WithNegator(s).WithSelectivity(c)`).

**Which symbols.** Any symbol that lexes as exactly one operator token ([grammar.md §4](grammar.md)),
subject to the restrictions below.

| Registrable | Symbols |
|---|---|
| arithmetic | `+` `-` `*` `/` `%` |
| concatenation, containment, overlap | `\|\|` `@>` `<@` `&&` |
| range position | `<<` `>>` `&<` `&>` `-\|-` |
| JSON | `->` `->>` `#>` `#>>` `?` `?\|` `?&` `#-` `@?` `@@` |
| ranked, no built-in | `^` (its own rung, tighter than `*`) |
| host predicates | infix `~` and `~~` under the restrictions below |
| generic | any other operator run: `<->`, `<<=`, `>>=`, `#`, `\|/`, `@-`, … (at most 63 bytes) |

The ranked symbols with a built-in meaning that an overload extends are shared data
(`overloadable_operators` in [../functions/catalog.toml](../functions/catalog.toml)); a generic
symbol has no built-in meaning. An operator keeps the precedence and associativity its symbol
already has ([functions.md §6](functions.md), [grammar.ebnf](../grammar/grammar.ebnf)): a ranked
symbol its rung, a generic one the "any other operator" rung. PostgreSQL also fixes precedence by
symbol rather than by operator.

**Infix host predicates** (`host_predicate_operators` in the catalog, D8).
The host registration API alone accepts binary `~` and `~~` with at least one
non-preloaded host operand type and a boolean result. A preloaded type by itself
does not qualify. SQL `CREATE OPERATOR` keeps the closed-symbol rule. Resolving
either infix token considers these overloads only when at least one operand
already has a host-defined type before any implicit cast or unknown-argument
adoption. Thus an environment cannot capture a text expression or two bare
string literals. Resolve plain `~` by the usual binary rule below with the
existing regex operator as its built-in candidate. Symbolic `~~` is a generic
operator, with no built-in candidate. It does not change keyword `LIKE`.
The normal host function costs, dependencies and GiST eligibility apply.

Not overloadable:

- **Comparisons**: `=` `<>` `<` `>` `<=` `>=` and `IS [NOT] DISTINCT FROM`. The planner relies on
  what they mean: index matching, equivalence classes, hash and merge joins, sort elision. A host type
  gets them from its Equatable and Ordered methods (§3.2), never from an operator registration.
- **The remaining pattern symbols** `~*`, `!~`, `!~*`, `~~*`, `!~~` and `!~~*`.
  The parser carries a negation flag for `!~` and translates `SIMILAR TO`
  to a regex. Neither can invoke a plain `~` host predicate.
- **Keyword and structural forms**: `AND` `OR` `NOT`, `IS`, `IN`, `BETWEEN`, `LIKE`/`ILIKE`,
  `AT TIME ZONE`, `::`, `COLLATE`, subscripts, field selection.
- **Prefix forms of the infix-only symbols** (`+`, `*`, `/`, `<`, …): the grammar parses them only
  as infix, so a prefix registration under one is `0A000`.

**Prefix operators** ([builtin-registration.md §3.4 item 2](builtin-registration.md); built
2026-12-09). A host binds a prefix symbol to a registered one-argument function: Go
`NewHostPrefixOperator(symbol, function, operand)`, Rust `HostOperator::prefix(symbol, function,
operand)`, TypeScript `{ symbol, function, right, prefix: true }`, registered with
`RegisterOperator`. The symbol is `-` or any symbol that lexes as one
operator token and parses in prefix position (`~`, `!!`, `@-`, …; PostgreSQL's `~inet`); the
function takes exactly the operand type (`42883`). The facts are a binary operator's where
PostgreSQL allows them: a commutator is `42P13` ("only binary operators can have commutators", as
PostgreSQL's `CREATE OPERATOR` says); a negator and a selectivity class need a `boolean` result
(`42P13`), and the negator is another prefix operator of the same operand type, linked both ways.
A prefix `-` over a type the built-in negation accepts is `42723`, the last row of the table below.
Resolution mirrors the binary steps: the built-in prefix operator first (only `-` and `~` have one), then
the host prefix operators of the symbol by the host function rules, then `-` once more over a
host-typed operand converted through its implicit cast. `EXPLAIN` renders the call `(~ #0)`, a
built-in prefix operator's spelling. `CREATE OPERATOR` without `LEFTARG` follows the same rules
(builtin-registration.md D12b). The `layouts` test extension registers, after its kernels, the
functions `ord_neg(ord64) → ord64` (`22003` for the most negative value), `hex_not(hex8) → hex8`,
`flag_is(flag) → boolean` and `flag_isnt(flag) → boolean`, then the operators `- ord64`
(`ord_neg`), `~ hex8` (`hex_not`), `~ flag` (`flag_isnt`) and `!! flag` (`flag_is`, negator `~`,
selectivity `match`), in that order (corpus `types/host_prefix_operator_jed.test`).

**Resolution: the reserved and host operators ranked by tier** ([builtin-registration.md](builtin-registration.md)
D1 items 2–3, as functions are; built 2026-12-10, §7 step 6c item 3). With both operands
resolved, the symbol's candidates are the reserved (built-in) operators — over an operand of a
host-registered type, reached through the registered implicit cast into its operand's family
([host-types.md §5.2](host-types.md) *A built-in operator's operand*), the cast's coercion cost
added — and the host operators registered for the symbol, matched the way host functions are:

1. **An exact match** takes the call: a reserved operator over the operands as written (or, with one
   unknown operand, assuming the other's type), then a host operator's exact declared types.
2. **The coercion pass** ([arg-coercion.md](arg-coercion.md) §4) scores both tiers' candidates
   together and keeps the cheapest; a tie between the tiers goes to the reserved operator, a tie
   within one tier is `42725`. A host operator therefore takes a call from a reserved operator only
   by a strictly cheaper match — which needs a host operand, since a registration the built-in
   resolution already accepts is refused (`42723`, below).
3. **Unknown-typed operands** (`NULL`, `$N`, a bare string literal; [functions.md §9.1](functions.md))
   run tier by tier, the reserved tier with a candidate deciding before the host one.
4. If nothing matches, the built-in error is raised, so an expression that fails today without a
   host candidate fails with the same error.

**Registration errors** (on the environment builder, like `register_function`):

| Case | SQLSTATE |
|---|---|
| A symbol that does not lex as exactly one operator token (`=>`, `<->-`, a word, a comment start, longer than 63 bytes) | `42601` |
| A closed comparison or pattern symbol, or infix `~` or `~~` with no host-defined operand type | `0A000` |
| An infix `~` or `~~` host predicate whose function does not return boolean | `42P13` |
| No registered function of that name with exactly that two-argument signature (one argument for a prefix operator) | `42883` |
| A second binding of the same `(symbol, left, right)` | `42723` |
| A built-in operator already accepts `(left, right)` for that symbol | `42723` |
| A prefix operator under an infix-only symbol | `0A000` |
| A prefix operator with a commutator; a negator or selectivity on a non-`boolean` result; its own negator | `42P13` |

The last row rejects a registration an exact or cheaper reserved match would always shadow. It is checked by running the
built-in resolution over the two declared types, implicit promotions included.

**What the operator does not carry.** PostgreSQL's `COMMUTATOR`, `NEGATOR`, `RESTRICT`, `JOIN`,
`HASHES` and `MERGES` clauses are not part of a registration. The planner treats a host operator as
the function call it is: it is never index-matched until §8.2 opclasses reference it, folded
and treated as a plan-time constant by its function's volatility, moved by the safe-conjunct gate
by its function's declared `traps` and `preserves_equality` (§4.2), and estimated as the same
call written with the function name would be. Error messages, `EXPLAIN`, and persisted expression
text keep the operator spelling: `EXPLAIN` renders it infix with its symbol, `(a && b)`, as a
built-in operator ([explain.md](explain.md)); a host operator's result of a collatable type carries
its operands' collation, as `||`'s does ([collation.md §1](collation.md)). A `CHECK`,
index expression, or view body is stored as its token sequence, so `a && b` is re-resolved through
the registry on every statement. For checked or indexed data, §8.0 records the selected operator and function identity, so
rebinding the symbol to a different function is a dependency mismatch (§7.1, §11), not a silent
change.

### 4.2.3 Host aggregates ([layout-classes.md §7.5](layout-classes.md), step 6b)

A host may register an **aggregate**: PostgreSQL's `CREATE AGGREGATE`, registered in code, strict
unless declared otherwise. It is called wherever a built-in aggregate may be: a plain or grouped
query, grouping sets, `HAVING`, `FILTER`, `DISTINCT`, an in-aggregate `ORDER BY`, and `OVER` (a
window aggregate). With `WITHIN GROUP`, the ordering keys count as additional arguments.
A matching plain host aggregate or scalar raises `42809`. If no overload matches, the call
raises `42883` (§4.2.11).

**What it declares.**

| Part | PostgreSQL | Meaning |
|---|---|---|
| name and argument types | `name(arg, …)`, `name(*)` | argument types as a host function's: fixed, a family (`family:integer`, every member at no cost), polymorphic or `"any"`; none declares an aggregate called `name(*)` |
| state type | `STYPE` | any type a host function may take or return, or a polymorphic pseudo-type bound by the arguments (`42P13` when none binds it, PostgreSQL's "cannot determine transition data type"); the state is a SQL value of it |
| initial state | `INITCOND` | a non-NULL value of the state type, or none (a NULL state) |
| step | `SFUNC` | `(state, row) → state`; for a strict aggregate a row's arguments are never NULL |
| final | `FINALFUNC` | `state → result`; without one the result is the state, and the state type must be the result type (`22023` at registration) |
| strictness | `STRICT` on the functions | `WithStrict(false)` makes the step and final (and the inverse) non-strict; default strict |
| volatility | `provolatile` of the functions | `WithVolatility(v)`, default immutable: what the step and final may read through their context (§4.2.4) |
| moving implementation | `MSFUNC`, `MINVFUNC`, `MSTYPE`, `MFINALFUNC`, `MINITCOND` | `WithMoving(mstate, step, inverse)`, `WithMovingInitial(v)`, `WithMovingFinal(f)`: a second implementation with an inverse, for a sliding window frame (below) |
| keeps its inputs | — | `KeepsInputs()`: the state retains every added row's arguments (array_agg's kind), charged to query memory (memory.md §6.3) |
| cost | — | charged per row passed to step (and per inverse call), as a host function's declared cost (§9) |
| order-dependent | — | the result depends on the order rows reach step (float `SUM`'s kind, float.md §7); recorded, so no later engine change may reorder such an aggregate's rows |

**Folding** follows PostgreSQL's transition (`nodeAgg.c` `advance_transition_function`). A
non-strict aggregate (`WithStrict(false)`) calls the step for every row, NULL arguments included,
from the initial state or, without one, from a NULL state; its final is called on whatever state
the group ends in, NULL included; and `DISTINCT` keeps one NULL argument row, as PostgreSQL's
does. A strict aggregate:

- A row with any NULL argument is skipped: no step, no charge.
- With no initial state, the group's first passing row's first argument becomes the state,
  without a step and without a charge. This needs a first argument of the state type: an aggregate
  with no initial state and any other first argument type is `22023` at registration, as
  PostgreSQL refuses it at `CREATE AGGREGATE`. Every later row's step replaces the state.
- A step may return NULL. The state then stays NULL for the rest of the group: no further step is
  called or charged (PostgreSQL does not call a strict transition function with a NULL state).
- Each new state is checked against the state type as a host function's result is (§4.2: `22000`
  wrong kind, `22003` out of width, a host type's class check).
- At the end, a NULL state gives NULL without calling final; otherwise the result is final(state),
  checked against the result type, or the state. A group with no rows, or with none passing, ends
  in the initial state: `agg(x)` over no rows is final(initial), or the initial state, or NULL.

**Step kernels**, two shapes, and final:

| | Rust | Go | TS |
|---|---|---|---|
| row step | `Fn(&mut HostContext, &Value, &[Value]) -> Result<Value>` | `func(ctx *HostContext, state Value, args []Value) (Value, error)` | `(ctx: HostContext, state: Value, args: Value[]) => Value` |
| lane step | `Fn(&mut HostContext, &Value, &[Lane]) -> Result<Value, LaneError>` | `func(ctx *HostContext, state Value, args []Lane) (Value, error)` | `(ctx: HostContext, state: Value, args: Lane[]) => Value` |
| final | `Fn(&mut HostContext, &Value) -> Result<Value>` | `func(ctx *HostContext, state Value) (Value, error)` | `(ctx: HostContext, state: Value) => Value` |
| create | `HostAggregate::new(name, args, state, result, step)`, `HostAggregate::lanes(…)` | `NewHostAggregate(…)`, `NewHostLaneAggregate(…)` | `{ name, args, state, result, step \| laneStep, … }` |
| options | `.initial(v)`, `.final_fn(f)`, `.order_dependent()`, `.cost(c)`, `.component_id(id)` | `.WithInitial(v)`, `.WithFinal(f)`, `.OrderDependent()`, `.WithCost(c)`, `.WithComponentID(id)` | `initial`, `final`, `orderDependent`, `cost`, `componentId` |
| extras | `.strict(bool)`, `.volatility(v)`, `.keeps_inputs()`, `.moving(state_type, step, inverse)`, `.moving_initial(v)`, `.moving_final(f)` | `.WithStrict(bool)`, `.WithVolatility(v)`, `.KeepsInputs()`, `.WithMoving(stateType, step, inverse)`, `.WithMovingInitial(v)`, `.WithMovingFinal(f)` | `strict`, `volatility`, `keepsInputs`, `movingState`, `movingStep`, `movingInverse`, `movingInitial`, `movingFinal` |
| register | `EnvironmentBuilder::register_aggregate` | `EnvironmentBuilder.RegisterAggregate` | `registerAggregate` |

A lane step folds `n ≥ 1` rows (lanes as in §4.2.1 *Lane kernels*) into the state in row order and
returns the state after the last. Failing at row `i` (Go `*LaneError`, Rust `LaneError`, TS
`HostLaneError`), the statement fails at that row, the rows before it charged; any other error is
raised at the run's first row. The host promises that folding a run in one call or in several gives
the same state ([layout-classes.md §7.5](layout-classes.md)). Which runs the engine passes is
per-core and host-observable only; in step 6b every site passes one row. (A lane step returning
NULL ends the fold as the row step's NULL does.)

**Registration** errors, at `RegisterAggregate`: an unknown type name `42704`; a negative cost, an
unknown volatility, a family or `"any"` argument, a lane step with no arguments or over a type
without a lane form `22023` (as for a host function and a lane kernel); the two `22023` rules above
(a strict aggregate with no initial state and no first argument of the state type, which includes
`name(*)`); a polymorphic state or result no argument binds `42P13`; an initial value that is NULL
or not of the state type `22023` (no initial state is how a NULL one is declared); for a moving
implementation, a missing step or inverse, a moving state type that is not the result type without
a moving final, the strict first-argument rule against the moving state type, or a moving initial
value NULL or not of it `22023` (an unknown moving state type `42704`); `42723` for a name and argument
types already a host aggregate's or a conflicting kind (§4.2 *Function kinds*). An empty
component identity is `22023` (§4.2 *The reserved component*). The built-in names are shared
data: the catalog's scalar, set-returning and window
functions, the range constructors, and the names [catalog.toml](../functions/catalog.toml) lists in
`hand_resolved_functions` (dedicated resolvers such as `timezone` and `jsonb_set`, the ordered-set
and hypothetical-set aggregates, `grouping`, the FROM-only functions such as `json_to_record`). A
host aggregate whose declared result is collatable carries its arguments' collation
([collation.md §1](collation.md)). A host aggregate may overload a built-in name such as
`sum(ord64)`, and the built-in wins an exact signature, as for functions.

**Classification.** Every context determines aggregate calls before typing arguments. For a
name shared by preloaded scalars and plain aggregates, use the aggregate at its registered
argument counts and resolve other calls as scalars. Count `*` as zero and include any
`WITHIN GROUP` keys. Ordinary `ORDER BY` keys and `FILTER` conditions contribute no arguments.
An `OVER` clause keeps the same classification. Aggregate-only modifiers on a scalar have
their usual errors. A scalar's argument names or variadic declaration never enable named
or `VARIADIC` notation on the aggregate. The same rule applies in stored expressions, so a
scalar remains eligible wherever its volatility and dependencies permit it.

**Resolution** is a host function's (§4.2), with the built-in aggregate's reserved registrations as
the first tier ([builtin-registration.md](builtin-registration.md) §8 item 20 (a), built
2026-12-10): an exact match (reserved, then host), the coercion pass over both tiers (the cheapest,
a tie to the reserved tier), then unknown arguments tier by tier. `count()` (no argument, no `*`)
is `42809` as for a host aggregate. A polymorphic aggregate binds its slots per call as a
polymorphic host function does (§4.2.6), and its state and result types are read from that binding.
`name(*)` resolves only an aggregate of no arguments, and `name()` naming one is `42809`
(PostgreSQL's "name(*) must be used to call a parameterless aggregate function"). A call records
its input collation (§4.2.4 `Collation()`) from its arguments, as a function call does.

**Execution.** A host aggregate is one more accumulator: its packed state (memory.md §6.6) is
`[state or NULL, started]` — the bool tells a group that has taken no row yet (the next row's value
is adopted) from one whose step returned NULL (it stays NULL) — measured as a state map's value
is, so grouped aggregation charges and spills it as it does a built-in's. Like `min`/`max`'s
running value, the state of a resident (non-spilling) accumulator is not charged, except that a
`KeepsInputs()` aggregate charges each added row's arguments (a value's `value_bytes`, a Row of
several its key bytes, nothing for `name(*)`) until the group is finalized, as `array_agg`'s
retained inputs are (memory.md §6.3). `DISTINCT` needs equatable argument types (`42883`, as for a built-in). As a
window aggregate without a moving implementation it is recomputed from the frame's start whenever
the start moves, as `min`/`max` are, each folded row charging `window_frame_step` as well as its
declared cost.

**Moving frames** (PostgreSQL's moving-aggregate implementation, `nodeWindowAgg.c`). A window call
of an aggregate with `WithMoving` folds with the moving implementation — its own state type, step,
inverse, initial state and final — exactly when PostgreSQL's planner would: the frame's start is
not `UNBOUNDED PRECEDING` (so it can advance) and no volatile function or subquery appears in the
arguments or `FILTER`. Otherwise the plain implementation is used. The choice is observable when
the two finals differ, as in PostgreSQL. As the frame's start advances, each leaving row is removed
by calling the inverse with the state and its arguments (a strict inverse skips a row with a NULL
argument, which was never added); the last counted row leaving restarts the state from the moving
initial state instead of calling the inverse, PostgreSQL's `transValueCount`. An inverse that
returns NULL cannot remove the row: the state is refolded from the frame's current rows. A moving
step that returns NULL is `22004` ("moving-aggregate transition function must not return null").
Results are a recompute's whenever the inverse is exact. **Cost** is the sliding `count`'s
(window.md §6): one `window_frame_step` per row added or removed, the declared cost per step and
per inverse call (the one that returned NULL included), and, for a refold, the steps of the frame's
rows. A statement with a host aggregate does not take the columnar aggregate lane
(packed-leaf.md §11). The declared cost is charged before each step, with a guard; final charges
nothing more. `EXPLAIN` renders the call as a built-in aggregate's.

**Not persisted.** No index, `CHECK`, `DEFAULT` or generated column may contain an aggregate, so a
host aggregate is never a persisted dependency; a view that calls one fails when used if the
reopening environment lacks it (`42883`), as with a host function (views.md §6.2).

**The `layouts` test extension's aggregate extras** (builtin-registration.md §3.4 item 3), after its
prefix operators, in this order: the kernel `nn_sum(i64, i64) → i64` (immutable, non-strict: the
sum with NULL as 0, `22003` past `i64`), then the aggregates `win_sum(i64) → i64` (the strict sum,
no initial state; moving state `i64`, the step adds and the inverse subtracts, but returns NULL for
the value 3), `count_rows(*) → i64` (initial 0, step +1; moving state `i64`, initial 0, inverse
−1), `collect(anycompatible) → anycompatiblearray` (non-strict, `KeepsInputs`, order-dependent:
PostgreSQL's `array_append` as a transition), `nn_count(i64) → i64` (non-strict, initial 0, step
+1), `coll_of(text) → text` (stable; the state keeps the first argument and the final returns
`Collation()`), `coll_of_imm(text) → text` (the same, immutable) and `null_moving(i64) → i64` (the
sum, whose moving step returns NULL for a negative value); then the kernels
`array_append(anycompatiblearray, anycompatible) → anycompatiblearray` (immutable, non-strict,
`WithKeepsInputs(true)`: PostgreSQL's `array_append`, a NULL array appending to an empty one) and
`array_first(anycompatiblearray) → anycompatible` (immutable, strict: the first element, NULL for
an empty array), the transition and final function of a polymorphic `CREATE AGGREGATE`. Corpus
`query/host_aggregate_extras_jed.test`, `resource/query_memory_host_aggregate_inputs_jed.test`,
`ddl/create_aggregate_polymorphic_jed.test`, `resource/query_memory_sql_aggregate_inputs_jed.test`.

**Deferred:** `merge` (PostgreSQL's `COMBINEFUNC`) until a site combines partial states (a striped
fold, a parallel plan): jed has none (memory.md §6.6.1), so the host API takes no combine function
and SQL's `COMBINEFUNC` is checked, persisted and never called; multi-row runs at the
aggregate-operand sites; host aggregates in the columnar aggregate lane; family and `"any"`
argument slots; a prepare hook. (Ordered-set and hypothetical-set host aggregates: §4.2.11. A
state or result type may be an array or range type, bound per call as a polymorphic one is.)

### 4.2.4 The kernel context, non-strict calls and size-scaled cost ([builtin-registration.md](builtin-registration.md) §3.2 items 1–2, §3.1 item 3, D4; step 2a, built 2026-12-09)

Every host kernel — a function's row, batch and lane kernels (and so a host operator's and a
registered cast's), a host aggregate's row step, lane step, final, moving step, inverse and moving
final — takes a **context** as its
first parameter. The context reaches what jed's own kernels read and nothing else: the statement's
deterministic meter, its scalar-byte allowance, cancellation, and, gated by the declared
volatility, the session inputs. It offers no catalog access. It is one pointer per call (once per
batch for a batch or lane kernel), held in storage the evaluation already reuses and rebound per
call, so no call allocates for it; it is valid only during the call.

| | Go (`*jed.HostContext`) | Rust (`&mut HostContext`) | TS (`HostContext`) | Readable by |
|---|---|---|---|---|
| charge the meter | `Charge(units int64) error` | `charge(units: i64) -> Result<()>` | `charge(units: bigint): void` | every kernel |
| reserve scalar bytes | `ReserveScalar(bytes int64) error` | `reserve_scalar(bytes: i64) -> Result<()>` | `reserveScalar(bytes: bigint): void` | every kernel |
| cancellation | `CheckCancel() error` | `check_cancel() -> Result<()>` | `checkCancel(): void` | every kernel |
| [typed session binding](session.md#61-typed-host-session-bindings) | `key.Get(ctx) (T, bool, error)` | `key.get(ctx) -> Result<Option<Arc<T>>>` | `key.get(ctx): T \| undefined` | `stable`, `volatile` at execution |
| session zone offset | `TimeZoneOffset(micros int64) (int32, error)` | `time_zone_offset(micros: i64) -> Result<i32>` | `timeZoneOffset(micros: bigint): number` | `stable`, `volatile` |
| input collation | `Collation() (string, error)` | `collation() -> Result<String>` | `collation(): string` | `stable`, `volatile` |
| transaction clock | `TransactionTime() (int64, error)` | `transaction_time() -> Result<i64>` | `transactionTime(): bigint` | `stable`, `volatile` |
| random source | `RandomFill(buf []byte) error` | `random_fill(buf: &mut [u8]) -> Result<()>` | `randomFill(buf: Uint8Array): void` | `volatile` |

- **`Charge(n)`** adds `n` units to the statement's meter and then guards the statement ceiling
  and the lifetime budget, as a built-in kernel charges its work (extensibility.md §9 design (c)):
  past a ceiling it fails with the meter's own error (`54P01` / `54P02`), so a long call stops
  part-way. The units must be a deterministic function of the arguments. A negative count is
  `22023`.
- **`ReserveScalar(n)`** reserves `n` bytes against the statement's scalar allowance
  (`max_scalar_bytes`, cost.md §8.1) as an amplifying built-in reserves its result's size before
  building it: past the allowance it fails with `54P04`. A negative count is `22023`. The context
  offers no query-memory reservation: a kernel's output is a value, which the operator holding it
  accounts (memory.md §2), as for a built-in scalar kernel.
- **`CheckCancel()`** returns the statement's cancellation error (`57014`) once its context is
  canceled.
- **Session keys** belong to the host. Execution reads the current session's value, including
  any lazy default. The normal function charge covers the lookup. A prepare hook or type input
  cannot read bindings (`0A000`). SQL privileges apply to the functions that expose these values.
- **`TimeZoneOffset(µs)`** is the session time zone's offset from UTC, in seconds east, at an
  instant (microseconds since the epoch, a `timestamptz`'s value), as jed reads it to render a
  `timestamptz`; it charges one `timezone` unit, as a built-in's session-zone lookup does
  (cost.md). The zone's name is not offered: a fixed-offset zone has no canonical one.
- **`Collation()`** is the call's input collation, PostgreSQL's `fncollation`: the derivation its
  collatable (text-like) arguments combine to (collation.md §1), `C` when they derive none, `""`
  when no argument is collatable; two different implicit collations are recorded indeterminate and
  fail with `42P22` when read, as PostgreSQL fails when a function uses an indeterminate input
  collation. It is recorded for a call spelled as a call (a function or operator call); a
  registered cast's call reports `""`.
- **`TransactionTime()`** is the transaction clock now() returns, read once per transaction from
  the environment's clock seam (entropy.md).
- **`RandomFill(buf)`** fills `buf` from the environment's random source — the seam `uuidv4` draws
  from — so a seeded environment makes the call reproducible (the corpus's `# seed:`).

**Gating.** Session bindings, the time zone, the input collation and the transaction clock are readable only from a
`stable` or `volatile` registration, the random source only from a `volatile` one. Reading an input
the declaration does not permit is **`38004 reading_sql_data_not_permitted`** at the read —
PostgreSQL's code for a routine reading what its declared data access forbids — with the message
*host function F reads the session time zone, which only a STABLE or VOLATILE registration may
read*. Index admission and folding trust the declared volatility, so they stay correct without
trusting the kernel: an `immutable` function that reads the zone fails, it never returns a
zone-dependent value. (Folding tries an `immutable` call over constants; the read fails, so the call
is left unfolded and fails when it runs.) The time-zone dependency class of builtin-registration.md
§3.3 item 9 would admit an `immutable` registration declaring it; it is unbuilt, so the gate reads
volatility alone. A host aggregate's step and final read under the aggregate's declared volatility
(`WithVolatility`, default immutable; §4.2.3); a `CREATE AGGREGATE`'s under the most volatile of its
functions'. An aggregate call's input collation is its arguments' derivation, as a function call's.

**A failure the kernel ignores.** Every context method that fails returns an error the kernel must
return (a lane kernel as a `LaneError`'s cause at the row). A kernel that drops it and returns a
result still fails: the engine checks the context after the call and raises the method's error.

**Speculation.** The prefetch (§4.2.1) calls a batch or lane kernel ahead of replay. A charge, a
reservation, a zone read (which charges), a lazy session initializer, a first transaction-clock read, a random draw or any
failing method would then happen at a different point than in the one-row evaluation — so in a
speculative call each of these **abandons** the prefetch: the method returns an error, the engine
discards whatever the call returns, and the call node (or per-value cast loop) is called
batch-of-one for the rest of the statement. Rows, cost, abort points and errors therefore stay
those of the one-row evaluation by construction; the abandoned call is wasted host work. A kernel
that only reads the collation, a resolved transaction clock or the cancellation state stays
batchable.

**NULL arguments.** For a non-strict registration (§4.2 *NULL handling*):

| Kernel | How a NULL argument arrives |
|---|---|
| row | the argument is the NULL value (`Value.IsNull()`) |
| batch | the row's value in the argument column is the NULL value; every row is sent, NULLs included |
| lane | the lane's value for the row is its class's zero (`0`, `false`, `0.0`, `n` zero bytes, empty), and the lane's NULL mask marks it: Go `Lane.Nulls` (`nil` when no row is NULL, else one `bool` per row) |

A lane kernel's output has no NULL: a non-strict function that must return NULL registers a row or
batch kernel. Rust and TypeScript carry the NULL mask in their own idiom — Rust
`ctx.lane_nulls(j) -> Option<&[bool]>`, TypeScript a fourth kernel parameter `nulls`, one
`Uint8Array | null` per argument (1 at a NULL row); the meaning — the zero value plus a per-row mask, absent when no row is NULL — is
fixed. Every other rule (cost, checks, errors, the prefetch) is unchanged; a non-strict call is
prefetched with its NULL rows.

**Size-scaled cost** (§9 design (b)). A function may declare a cost of `perByte` units per byte of
its arguments (Go `WithSizeCost(perByte)`, Rust `.size_cost(n)`, TS `sizeCost`; negative is
`22023`): `perByte × Σ payload bytes`, the payload being memory.md §3's measure, which `scalar_byte`
charges (a NULL argument has none), saturating. It is charged after the arguments are evaluated and
guarded before the kernel runs, on top of the declared static cost (charged before the arguments,
§9 design (a)); a strict call with a NULL argument charges no size part. At a prefetched row the
prefetch measures it and replay charges it at the row, where the one-row call would. It applies to a
function, and so to a host operator and a registered cast (a cast loop charges it per value). The
estimator counts the static part only: like a built-in's size extras it is zero without value-size
facts (estimator.md §8.2).

### 4.2.5 Engine kernels — a host function computed by jed's own code ([builtin-registration.md](builtin-registration.md) §2, §3.2 item 5, D2, D3; step 2b, built 2026-12-09)

A host function's kernel is a callback (row, batch or lane, §4.2.1) or the **name of an engine
kernel**: code compiled into jed that the built-in functions and operators run. A host type of a
built-in's layout class can then reuse the built-in's inlined arithmetic or text routine instead of
re-implementing it behind the call path — `money + money` named `int64_add` adds as `i64 + i64`
does.

**The catalog** is shared data, [`spec/functions/kernels.toml`](../functions/kernels.toml),
codegen'd into every core (`scripts/gen_kernels.rb` → `kernels_gen.{go,rs,ts}`) and cross-checked
against the built-in catalog by `spec/functions/verify.rb` (check 22: each kernel's contract admits
the built-in signature it names in `builtin`, and its facts are that row's). Its `[[codec]]`
table is the type codecs, one per built-in scalar type, which a host type may name for its input
and output where the row offers it (Go `NewHostCodecType`; [host-types.md §2](host-types.md),
check 26). Each kernel has a public name, a contract and facts:

| Field | Meaning |
|---|---|
| `name` | the public name a registration names (`int64_add`, `text_upper`) — public API: renaming or retiring one is a compatibility change |
| `args`, `result` | the contract: one **slot** per argument and one for the result, each `{ classes = [...] }` or `{ types = [...] }`, or `{ polymorphic = "anyarray" }` (a PostgreSQL pseudo-type, as §4.2.6 spells it), which only an unoffered operator row's kernel takes (`array_cat`, `range_contains`, `any_is_null`; builtin-registration.md §7 step 6c item 1 (b)) and no registration's type meets |
| `volatility`, `strict`, `traps`, `preserves_equality`, `errors` | the kernel's facts, a registration's defaults |
| `keeps_inputs` | optional (default false): as an aggregate's transition, the state the kernel returns retains the row's arguments, so a `CREATE AGGREGATE` over it charges them to query memory ([builtin-registration.md](builtin-registration.md) §3.4 item 3); `text_concat` declares it |
| `cost`, `result_byte_cost` | what one call charges (a schedule unit), and per byte of a result it builds |
| `builtin` | the built-in signature(s) the kernel computes, for the cross-check: `{ name, args }` for one exact signature, or `{ name, families }` for a whole catalog row (a promoting operator row's at each type with itself, a polymorphic row's at its families); a catalog row's engine arm is the kernel naming it — every operator row's, every scalar function row's no resolver hook types, every aggregate row's (an aggregate kernel per argument type where the result differs by it: `{ name = "sum", args = ["i64"] }` is `int64_sum`, returning `decimal`) and every window row's, a window kernel per call form (`{ name = "lag", families = ["any", "integer"] }` is `lag(value, offset)`; verify.rb check 28, [builtin-registration.md](builtin-registration.md) §7 step 6c item 1) |
| `window`, `frame_sensitive` | optional: a **window kernel** (`window = true`, PostgreSQL's `prokind = 'w'`), called once per partition row by the window stage as a host window kernel is (§4.2.10), and whether its value reads the current row's frame; only the catalog window rows' kernels are one (`window_row_number`, `window_lag_with_offset`, …), none offered yet |
| `aggregate` | optional: an **aggregate kernel** (`aggregate = true`, PostgreSQL's `prokind = 'a'`): the whole aggregate, folding a group's rows into one value over a state the engine keeps outside the contract ([builtin-registration.md](builtin-registration.md) §8 item 12 (a)); its slots are the aggregated arguments and the result, its facts PostgreSQL's (non-strict, its `provolatile`) and its row's errors, its cost `aggregate_accumulate`. Only the catalog aggregate rows' kernels are one (`star_count`, `int64_sum`, `float_var_samp`, `any_array_agg`, …). A host aggregate names one with `NewEngineKernelAggregate(name, args, result, kernel)` (all cores): its slots must meet the kernel's (a type a slot admits, or the pseudo-type a polymorphic slot names, `anyelement`/`"any"`, whose result the call decides), its facts are the kernel's (a declared one must restate it, a declared cost, initial state, final or moving part is 22023), and a host result type is 0A000; a call runs the engine's accumulator, as the built-in does, and a polymorphic result is the kernel's over the call (`any_array_agg` over an array argument stacks it one dimension deeper, as `array_agg` does). The built-in aggregates are such registrations too (Go: `registerReservedAggregates`, [builtin-registration.md](builtin-registration.md) §7 step 6c item 3), their calls still resolved by the catalog rows until §8 item 20 is decided. Every aggregate kernel is offered but the hand-resolved aggregates' (the ordered-set ones and `any_json[b]_object_agg[_unique]`, typed by name). Its SQL spelling, a database definition, is `CREATE AGGREGATE f(t [, …] \| *) (KERNEL = 'k')` (built, format v82; [builtin-registration.md](builtin-registration.md) §7 step 6c item 3): the same checks, codes and messages (the subject `aggregate f`), `"any"` a legal argument type, no `RETURNS` (the result is the kernel's), and every other attribute beside `KERNEL` 42P13 |
| `direct_args`, `hypothetical`, `variadic` | optional, on an aggregate kernel only: an **ordered-set** kernel (PostgreSQL's `aggkind = 'o'` and `aggnumdirectargs`), its first `direct_args` slots the direct arguments and the rest the `WITHIN GROUP` aggregated ones, as §4.2.11's `directArgs` and `aggregatedArgs`; a **hypothetical-set** one (`aggkind = 'h'`, §4.2.11's `Hypothetical()`); and `variadic`, PostgreSQL's `VARIADIC "any"` hypothetical-set aggregates, as many direct arguments as aggregated. Only the hand-resolved built-in aggregates' kernels have them (`any_mode`, `numeric_percentile_cont_multi`, `any_hypothetical_rank`, …), whose `builtin` entry names the function alone (`{ name = "mode" }`): a call binds the kernel of its name whose slots admit its arguments. Their fraction slots name arrays, `{ types = ["f64[]", …] }`, spelled as §4.2.6's container slots |
| `host` | optional (default true): whether a registration may name the kernel. `false` (a catalog row's kernel not yet offered, until its rows register through the public path, or one needing resolve-time state: the sequence kernels, `text_substring_regex`, `text_substring_similar`) leaves it out of `EngineKernels()`, and a host function, cast or `CREATE FUNCTION … LANGUAGE internal` naming it is `0A000` (*… engine kernel text_substring_regex is not offered to a registration*), as for a codec a type does not offer (host-types.md §2) |

The first kernels are the integer arithmetic per width — `int16_*`, `int32_*`, `int64_*` for `add`,
`sub`, `mul`, `div`, `mod`, `neg`, `abs` — and the text functions `text_lower`, `text_upper`,
`text_length`, `text_concat` (`||`), `text_btrim`, `text_ltrim`, `text_rtrim` and `text_substr`.
No comparison kernel is offered (the comparison rows' kernels are `host = false`, and a comparison row stays one a host cannot add to, D8): host comparisons come from the type's order (§4.3).

**The contract.** A `classes` slot admits a host type of any listed layout class
([layout-classes.md](layout-classes.md)) and the built-in types whose values are exactly that class's
range — `int64` admits `i64` but not `date` or `timestamp`, which share its storage but not its
values. A `types` slot admits exactly the built-in types listed and no host type: `text`'s kernels
rely on valid UTF-8, which no host type's class guarantees. Argument count must equal the kernel's.
An integer kernel computes at its class's width and range-checks there, so a host result type gets
its own out-of-range error: `ord16_plus` over `int16_add` raises *value out of range for type ord16*
(`22003`), never the carrier's.

**Registering** (Go `NewEngineKernelFunction(name, argTypes, resultType, kernel)`; the With methods
apply as to any host function). At `RegisterFunction`:

- an unknown kernel name is **`42883`** (*host function F: engine kernel "x" does not exist*);
- an argument count, argument type or result type the contract does not admit is **`22023`**,
  naming the kernel and the failing slot (*host function F: engine kernel int64_add does not accept
  small as argument 2 (it takes a type of class int64)*, *… does not return text (it returns a type
  of class int64)*, *… takes 2 arguments, not 1*);
- the function's facts **are** the kernel's (D2; [builtin-registration.md](builtin-registration.md)
  D12 sub-question (c)): volatility, strictness, `traps`, `preserves_equality` and `keeps_inputs`
  (`HostFunction.WithKeepsInputs`; a host `Kernel` declares it with `WithKeepsInputs`). Each fact the
  function does not declare is the kernel's; a declared one may restate the kernel's and must match
  it. A declared fact that differs, weaker or stronger, is `22023` (*host function F: engine kernel
  int64_add has volatility = immutable; the registration declares volatility = stable*, and likewise
  `traps`, `preserves_equality`, `strict` and `keeps_inputs`, each value as kernels.toml spells it). A weaker fact
  is refused too: it has no real use (an immutable kernel declared `stable` only loses folding and
  index use it is entitled to), and it would make a fact belong to two places;
- a declared cost (`WithCost`, `WithSizeCost`) is `22023`: the kernel charges its own cost, the
  built-in's, which the function cannot change;
- a registered cast may name such a function (its per-value loops run the kernel's node), and a
  cast may name a kernel directly with no function at all (`NewEngineKernelCast`, the integer
  conversion kernels; builtin-registration.md §3.5 item 3, host-types.md §5.2).

**Casts** ([host-types.md §5.2](host-types.md)). `RegisterCast` takes a `HostCast`: `NewHostCast(source,
target, function, context)` or `NewEngineKernelCast(source, target, kernel, context)`, and, for an
`implicit` one, `WithCost(n)`, the **coercion cost** an argument converted through it adds in
matching (default 10; builtin-registration.md D9). Registration enforces **cast ownership** (D1): the
registering component must own the source or the target type, a host type it registered, so a cast
between two built-in types is `42501` in every context, as PostgreSQL's `CREATE CAST` requires owning
one of the types.

**Binding.** A call — spelled as the function or through a host operator bound to it (§4.2.2) — is
resolved as any host call, then bound to **the built-in's own node**: `int64_add` is the node
`i64 + i64` produces, `text_upper` the node of `upper(text)`. It evaluates, charges, folds (planner.md
§3.7, an immutable call over constants), runs in the lanes and estimates exactly as the built-in;
it never takes the callback path. The registration rides on the node: EXPLAIN renders the call as
it is spelled (`ord_plus(#1, #2)`, or `(#1 + #2)` for an operator), a persisted expression treats
it as a host call (an index or `CHECK` records the function as a dependency, §7.1, §8.1; a `DEFAULT`
resolves it by name), and an expression index matches only the same function's call. Its facts
are the built-in node's, since they are the kernel's. A generation
expression calling one is `0A000`, as for any host function.

**Execution eligibility.** Resolve the operation and its argument and result
representations before choosing a kernel. A registration by itself cannot
disqualify an expression from a packed or typed implementation. Two calls
of the same engine operation with the same representations can share that
implementation while each retains its own identity for binding, diagnostics
and persistence. This also applies when one registered operation feeds
another, including an aggregate.

Keep a host value in its native carrier between compatible operations when
the kernel contract permits it. At a boundary that observes the SQL type,
preserve its nominal identity, validation, NULL handling and error behavior,
including the type named on overflow. Layout alone never grants permission
to apply an operation. A consumer that cannot honor those requirements
must use a compatible implementation. The same work charges, memory rules,
cost checkpoints and profiling apply with either spelling. A host callback
has its own execution contract (§4.2.1).

**Enumeration.** `jed.EngineKernels() []EngineKernelInfo` lists every offered kernel in catalog order — its
name, argument and result slots (`EngineKernelSlot{Classes, Types}`), volatility, strictness, traps
and the SQLSTATEs it may raise, preserves-equality, and its cost and result byte cost in units.

### 4.2.6 Generic signatures — family, polymorphic and container slots ([builtin-registration.md](builtin-registration.md) §3.1 items 1–2; step 3a, built 2026-12-09)

A host function's argument and result types are the same strings a concrete signature uses, and a
few more spell what a built-in catalog row can (catalog.toml's vocabulary,
[functions.md](functions.md) §2):

| Spelling | Kind | Admits / yields |
|---|---|---|
| a type name (`i64`, `text`, `inet`) | exact slot | that type (the concrete signature of §4.2) |
| `T[]` (`i64[]`, `text[]`, `inet[]`; `T[][]` is the same type) | container slot | an array of `T`, `T` a built-in or host scalar |
| a range name (`i32range`, `int8range`, `numrange`, …) | container slot | that built-in range type |
| `family:F` (`family:integer`, `family:float`) | family slot | every member of scalars.toml family `F` at no cost; a one-member family (`family:text`) is that type's exact slot. An unknown family is `42704` |
| `anyelement`, `anyarray`, `anycompatible`, `anycompatiblearray`, `anyrange`, `anyenum` | polymorphic slot | PostgreSQL's pseudo-types, bound per call as below |
| result `promoted` | result rule | the common type of the call's family-slot arguments (`gcd`, the arithmetic) |
| result `same_as_input` / `same_as_input:N` | result rule | the type of argument 1 / N (1-based) after conversion |
| result `anyelement`, `anyarray`, … | result rule | read back from the binding: the element type, the array of it (*array of*), the bound range, the anycompatible type or its array; `anyelement` over an `anyarray` argument is *element of* |

The `family:` prefix keeps a family apart from the type it shares a name with (`integer` is `i32`,
`float` is `f64`). A signature using none of these behaves exactly as before. Composite, enum and
domain types are database objects, not environment ones, so a fixed slot cannot name one yet (an
open question, builtin-registration.md §8); `anyelement` and `anyenum` take their values.

**Registration** (`RegisterFunction`) rejects what PostgreSQL's `CREATE FUNCTION` rejects, as
**`42P13` `invalid_function_definition`** (*cannot determine result data type*): a polymorphic
result with no argument of its family (an `anyrange` result needs an `anyrange` argument, an
`anyelement`/`anyarray`/`anyenum` result one of `anyelement`, `anyarray`, `anyenum`, `anyrange`, an
`anycompatible`/`anycompatiblearray` result one of those two), `promoted` with no family slot or
with family slots of two families, `same_as_input:N` naming no argument, and a family as a result.
An unknown type or family name is `42704`. One signature per name: two registrations whose slots
spell the same types after canonicalization (`family:text` is `text`, `T[][]` is `T[]`) are
`42723`. A lane kernel takes concrete scalar types only (`22023`), since its lanes are per type. An engine
kernel takes concrete scalar or family slots and a concrete scalar, `promoted` or `same_as_input`
result (`22023` otherwise): a family slot meets the kernel's contract when the contract admits
every member, the result rule when the contract's result admits every type the rule can give, and
the call binds the kernel at its argument and result types
([builtin-registration.md](builtin-registration.md) §7 step 6c item 3). The six pseudo-type names are reserved: `RegisterType` under one
is `42710`. A registered cast still binds only a concrete scalar function. A host
operator may also bind fixed array slots (§4.2.2). A family, a polymorphic slot
or a result that depends on the call remains ineligible (`42883`).

**Binding** extends the coercion pass of [arg-coercion.md](arg-coercion.md) §4: a generic function is
a candidate beside the built-in rows and the concrete host functions, never matched in the exact
step.

- An exact or family slot is scored as §4.2's concrete slot and a built-in row's family slot are: a
  member type at 0, a widening by its argument-coercion cost, a registered implicit host cast at
  its coercion cost (10 by default). An array slot takes its own type at 0 and an array whose elements widen implicitly at the
  element widening's cost; a range slot only its own type.
- The **anyelement family** (`anyelement`, `anyarray`, `anyrange`, `anyenum`) binds one type
  exactly, PostgreSQL's `check_generic_type_consistency`: an `anyarray` argument binds its element
  type, an `anyrange` its subtype, and every typed argument must agree. A disagreement, a non-array
  in `anyarray`, a non-range in `anyrange` or a non-enum in `anyenum` leaves **no candidate**
  (`42883` when nothing else matches). A bare numeric constant adapts to the type the others bound
  (at its literal cost) or binds its own (`i32` if it fits, else `i64`; `decimal`).
- The **anycompatible family** binds the arguments' common type (an `anycompatiblearray` argument
  by its element type): jed's common-type rule (grammar.md §25), PostgreSQL's `select_common_type`
  over implicit casts when a host type is among them ([host-types.md §5.3](host-types.md)). No common
  type leaves no candidate (`42883`). Each argument costs its conversion to the common type.
- An **unknown argument** (a bare `NULL`, an untyped `$N`, a bare string literal) in a polymorphic
  slot takes the bound type, as in PostgreSQL. With every anyelement-family argument unknown the call
  is **`42804`** (*could not determine polymorphic type because input has type unknown*), an unknown
  `anyrange` likewise; with every anycompatible-family argument unknown the type is `text`.
- **Ties.** Among host candidates of equal cost of which one is generic, the one more of whose
  slots an argument fills with its own type wins (PostgreSQL's `func_select_candidate` first step;
  a polymorphic slot never counts): `f(i64, i64)` beats `f(anyelement, anyelement)` for
  `f(i64_col, NULL)`. Then the unknown-position category rule of host-types.md §6.2, a polymorphic
  slot in PostgreSQL's pseudo-type category `P`; a built-in still wins any tie.

**The kernel** receives each argument converted to the type the call bound: an integer for a
`decimal` slot or common type as `decimal`, an `f32` as `f64`, a family member as itself (an `i16`
stays an `i16` — one integer carrier — and an `f32` an `f32`), an array whose elements widened
converted. **The result is checked** against the type the rule decided for the call, as §4.2's
*checked result* is: recursively through an array's elements and a range's bounds, an enum label
against the bound enum type's labels, an integer against the decided width (`fam_double(i16_col)`
returning 40000 is `22003`).

**Persisted** (builtin-registration.md §7 step 7b, format v85): a generic function backs an index,
a `CHECK`, a stored generated column and a domain check under the rules a concrete one meets (§7.1,
§8.1). Its recorded dependency names each family, polymorphic or container slot, and a result rule,
by its canonical spelling beside the concrete slots' type references, so a reopen matches it only
against a registration whose slots spell the same; the call's bound types are re-resolved from the
stored text, so nothing else is recorded. A `DEFAULT` or view, resolved again by name, may call one. Named parameters, defaults, `VARIADIC`
and a bare literal adapting into a container slot are §4.2.7 (step 3b); typed kernels and prepare
hooks are §4.2.8 (step 3c). Exercised by the `layouts` extension's generic functions
(`types/host_signature_jed.test`; the built-ins they mirror, oracle-checked, in
`types/host_signature_builtin.test`).

### 4.2.7 Call notation — named parameters, defaults, `VARIADIC` ([builtin-registration.md](builtin-registration.md) §3.1 items 4–5; step 3b, built 2026-12-09)

A host function may declare PostgreSQL's call notation, as jed's own `make_interval` (names and
defaults, [functions.md §11](functions.md)), `jsonb_set` (a text default) and `num_nulls` / `concat`
(`VARIADIC`, [array-functions.md §12](array-functions.md)) have it:

- **Parameter names** (Go `WithParamNames("a", "b")`), one per parameter, an empty name leaving its
  parameter positional-only. A call may pass arguments by name, `f(b => 2, a => 1)`, or mix the two,
  positional ones first. A name is matched byte-exactly against the call's case-folded identifier.
- **Defaults** (Go `WithDefaults(v1, v2)`): constants for the *last* parameters, so PostgreSQL's
  "input parameters after one with a default value must also have defaults" holds by construction.
  A default is a `Value` of its parameter's type (a NULL `Value` is that type's NULL); an omitted
  trailing positional argument, or an omitted named one, takes it. PostgreSQL allows an expression;
  a constant is the honest form for a host registration, which is code, not SQL: the host computes
  any expression once, and nothing in a default is evaluated per call or depends on the session. A
  family or polymorphic parameter takes no default, since only a call decides its type.
- **`VARIADIC`** (Go `WithVariadic()`): the last parameter is an array slot (`T[]`, `anyarray`,
  `anycompatiblearray`). A call either spreads one or more trailing arguments, each matched against
  the element slot (`T`, `anyelement`, `anycompatible`), which the engine collects into one array of
  their bound element type, or passes an array with the `VARIADIC` keyword before its last argument.
  A variadic parameter may have a default (an array), which a call omitting it takes. `VARIADIC
  "any"` (a spread passed unconverted, each argument of its own type) is §4.2.8: its kernel reads the
  argument types step 3c's typed kernels give it.

**Registration** (`RegisterFunction`) rejects what PostgreSQL's `CREATE FUNCTION` rejects, as
**`42P13`**: a name count other than the parameter count, a name used twice (*parameter name "a"
used more than once*), more defaults than parameters, a `VARIADIC` parameter that is no array
(*VARIADIC parameter must be an array*) or a variadic function with no parameter. A default that is
no value of its parameter's type is **`42804`** (an integer out of its width `22003`), and a default
for a family or polymorphic parameter **`0A000`**. `VARIADIC` is no part of a signature's identity:
`f(i64[])` and `f(VARIADIC i64[])` are one signature (`42723`), as in PostgreSQL. Names and defaults
do not change identity either, so `f(i64)` and `f(i64, i64 DEFAULT 1)` may both be registered.

**Matching** is PostgreSQL's `FuncnameGetCandidates`. Each function of the call's name becomes a
**call form** for the call — its slots in the call's argument order — or is no candidate:

- **Positional**, without the keyword: a function takes its parameter count; fewer, down to its
  defaults (the form covers the given ones); or, when variadic, its parameter count or more, the
  trailing arguments spreading into copies of the element slot.
- **The `VARIADIC` keyword**: only a variadic function of exactly the call's argument count, its last
  argument matched against the array slot itself. On a name with no variadic function, built-in or
  host, the keyword is `42883` — jed's rule for its built-ins (array-functions.md §12), where
  PostgreSQL ignores the keyword on a non-variadic function.
- **Named notation**: a function with parameter names and no `VARIADIC` (PostgreSQL skips a
  variadic function for a named call without the keyword, and jed's grammar does not combine the
  keyword with a name); each named argument must name a parameter no positional argument filled, and
  every parameter left unfilled must have a default. A positional argument after a named one, or one
  name twice, is **`42601`** before any matching, as PostgreSQL's parser raises it. A call no form
  takes is **`42883`**, with jed's named-notation message *function f has no parameter named "x"*
  when no function of the name has the parameter. A built-in catalog row has no parameter names (the
  built-ins that have them, `make_*` and `jsonb_set`, are dedicated resolvers), so a named call on a
  name whose host functions have none is the same `42883` as before.

Two forms with the same call-order slots are one **ambiguous** form — `f(i64)` and
`f(i64, i64 DEFAULT 1)` called `f(1)`, or `f(a i64, b text)` and `f(b text, a i64)` called by name —
and selecting it is **`42725`**; a form passing the arguments as declared masks a variadic spread of
the same slots (`f(i64)` beside `f(VARIADIC i64[])`: `f(i32_col)` is `f(i64)`'s), PostgreSQL's
preference. The forms are then scored exactly as §4.2's and §4.2.6's host functions are — step 2's
exact match over a concrete form's slots, the coercion pass with the built-in rows and D1's
built-in-first tie, the bare-string-literal retry — so a defaulted or variadic host function is
weighed against the built-ins as any other host function is, and a dedicated resolver's name reaches
the host forms once its resolver declines the call (`make_interval(label => 'x')` reaches a host
`make_interval(label text)`). A spread or reordered form is generic for matching (never step 2's
exact match), a named or defaulted form of a concrete function stays concrete.

**The kernel** receives its parameters in declared order: each given argument converted to its
slot's type as any argument is, an omitted parameter's default, and the spread arguments as one
array, whose elements convert to the bound element type inside the constructor as arguments
convert inside a call (an integer to `decimal`, an `f32` to `f64`, charging nothing). A NULL among
the spread arguments is an element; the array is never NULL, so a strict function is called. The
call node is the declared-order call: `EXPLAIN` prints the defaults as constants and the spread as
its `ARRAY[…]` constructor. **Cost**: a default is a constant argument, and named notation charges
nothing, so a call costs what the same call written positionally in full costs; a spread costs what
the same call with `VARIADIC ARRAY[…]` costs — the constructor's `operator_eval` and its output
charge (cost.md §8.1). A defaulted or named call of a concrete function backs an index or `CHECK`
as the function does (its recorded dependency is the function's own signature); a variadic function
is generic (§4.2.6) and does not.

**Literals into container slots** (builtin-registration.md §3.1 item 5). A bare string literal no
candidate takes as `text` is read, in the bare-string-literal retry, by an array or range slot's
input, as PostgreSQL coerces an unknown literal to its slot's type and as jed's own `jsonb_set`
reads its `text[]` path: `arr_total('{1,2,3}')` over `arr_total(i64[])`, `span_len('[1,5)')` over
`span_len(int8range)`, `total(VARIADIC '{4,5}')`. Malformed input is the type's input error
(`22P02`). A literal in a polymorphic container slot (`anyarray`, `anyrange`) stays undetermined
(`42804`), as in PostgreSQL. A jsonpath literal compiled once at resolve is a prepare hook (§4.2.8).

Exercised by the `layouts` extension's call-notation functions (`types/host_call_notation_jed.test`).

### 4.2.8 Typed kernels, prepare hooks and `VARIADIC "any"` ([builtin-registration.md](builtin-registration.md) §3.2 items 3–4, §3.1 item 4; step 3c, built 2026-12-09)

**Typed kernels.** The kernel context (§4.2.4) describes the call's resolved static types, as
PostgreSQL's `get_fn_expr_argtype` and `get_call_result_type` describe a call's: `NumArgs`,
`ArgType(i)` and `ResultType()` return a read-only `TypeInfo` — its kind (scalar, array, range,
composite, enum), its name as jed spells it (`i64`, `text[]`, `i64range`, an enum's or composite's
name, `record` for an anonymous `ROW(…)`), a scalar's `ComponentID` (a host type's registered
identity, `""` for jed's own), an array's element type or a range's subtype (`Elem`), a
composite's fields (`NumFields`, `FieldName`, `FieldType`) and an enum's labels in declaration order
(`NumLabels`, `Label`). A domain is described as its base type, and a type modifier is no part of a
`TypeInfo`, as it is no part of `get_fn_expr_argtype`'s answer. A concrete parameter's type is its
declared one; a family, polymorphic or `"any"` parameter's is the type the call bound; the result's
is the declared one or the one the result rule decided — the type the kernel's value is checked
against (§4.2.6). `Variadic()` reports whether the call passed its `VARIADIC` parameter as one array
with the keyword (`get_fn_expr_variadic`). The description is built once — a concrete function's
at registration, shared by every call of it; a generic call's, a keyword call's and a prepared
call's at resolve, on the call node — so reading it allocates nothing per call. Row, batch and lane
kernels read the same context; a host aggregate's has no argument types (`NumArgs` is 0).

**Prepare hooks** (`WithPrepare(func(ctx) (any, error))`), PostgreSQL's `fn_extra` made
deterministic: a hook run once for a call, before any row, with the call's types and its constant
arguments, returning a state every kernel call of that call reads (`ctx.Prepared()`) — a pattern
compiled once, a path parsed once.

- **When.** At resolve, once per call node per statement execution. A statement with a prepared call
  is never served from the plan cache, so a prepared statement runs its hooks at each execution and
  no state is shared between statements (as a precompiled regular expression is the statement's,
  [regex.md](regex.md) §5).
- **Constants.** `ConstArg(i)` returns argument `i` when the call passes a constant there — a
  literal, a typed literal, `NULL`, or an omitted parameter's default — converted to its slot's type
  as the kernel receives it; a column, a bind parameter or any other expression is absent. In a
  kernel call `ConstArg` reports absent: the kernel has the values.
- **Context.** The hook may `Charge`, `CheckCancel`, and read the time zone and input collation as
  the function's volatility permits (§4.2.4). Reserving scalar memory, reading session bindings or the transaction
  clock and drawing entropy are refused (`0A000`, *a prepare hook cannot …*): each would happen at
  resolve instead of where evaluation reaches the call.
- **Cost.** The hook's charges are counted while it runs, under the statement's ceiling and
  cancellation, and charged to the statement's meter **once, at the call's first evaluation** (after
  its arguments' size charge, before the kernel), then guarded — the precompiled pattern's rule
  (regex.md §5). A call no row reaches charges nothing; a column argument the hook cannot prepare
  leaves the kernel to do the work per row, charged per row. `EXPLAIN`'s plan and estimate are
  unchanged.
- **Errors.** The hook's error (or a refused context call's) is the call's error, raised where
  execution first reaches the call and at every evaluation of it — **never at resolve**: a raise is
  never folded or hoisted (D7), and PostgreSQL sets `fn_extra` up at a function's first call, so a
  call no row reaches raises nothing (`SELECT f(s, 'bad') FROM t WHERE false` succeeds). This
  differs from jed's built-in regular expressions, which raise a malformed constant pattern at
  resolve (regex.md §5); migrating them onto a hook (step 6) decides which rule they keep.
- **Folding.** An immutable call over constants folds as before (§4.2.4), its prepare charged to the
  fold; a call whose prepare failed is not folded and fails where it runs.
- **Registration.** A function naming an engine kernel takes no hook (`22023`), and a function with
  a hook cannot back a registered cast (`0A000`), which converts one value with no call to prepare.

**`"any"`** (Go `"any"` in the argument types; SQL spells it `"any"`). A slot that takes an argument
of any type **as it is**: no binding, no conversion, no cost, and never an exact match — a
polymorphic slot for matching, defaults (`0A000`) and persisted dependencies (§4.2.6). A typed
argument keeps its type (an `i16` stays an `i16`), a bare string literal or bare `NULL` is `text`
(PostgreSQL passes `unknown`, a type jed's values do not have; jed's own `concat` reads such a
literal as `text`), and an untyped bind parameter stays undetermined (**`42P18`**, as PostgreSQL's
`pg_typeof($1)`). `"any"` is no result type (`42P13`), and no host type may take the name (`42710`).

**`VARIADIC "any"`** (a last `"any"` parameter with `WithVariadic()`), PostgreSQL's form for
`concat`, `format` and `json_build_object`:

- **A spread** passes each trailing argument to the kernel **as its own argument**, of its own type
  and unconverted — no array is built, so the call costs its arguments' evaluation and nothing for a
  constructor. `NumArgs` counts them. As in PostgreSQL, a spread needs at least one variadic
  argument: a call with none takes no form (`42883`) unless the host registers a separate overload
  without it (as PostgreSQL's `format(text)` is).
- **The `VARIADIC` keyword** passes the last argument as one array argument, of its array type, and
  `Variadic()` reports it; the kernel reads the elements (`ArgType(i).Elem()` is their type). The
  argument must be an array — a non-array, a bare `NULL` included, is **`42804`** (*VARIADIC argument
  must be an array*), jed's rule for its own `concat`. An empty array reaches the kernel as one.
- Named notation does not reach a variadic function (§4.2.7), and a `same_as_input` result naming
  the `VARIADIC "any"` parameter is `42P13`. A non-variadic `"any"` parameter, at any position, is
  allowed.

Exercised by the `layouts` extension's typed functions (`types/host_typed_kernels_jed.test`):
`describe(anyelement)`, `zero_of(anyelement)`, `any_type("any")`, `join_any(text, VARIADIC "any")`
and `matches(text, text)` with its prepare hook.

### 4.2.9 Set-returning functions ([builtin-registration.md](builtin-registration.md) §3.4 item 1; step 4, built 2026-12-09)

A host function may return a **set of rows**, PostgreSQL's `RETURNS SETOF` / `RETURNS TABLE`. Its
kernel (Go `HostSetKernel func(ctx, args) (HostRows, error)`) receives the call's context and
arguments as a scalar kernel does and returns a **row stream** (`HostRows`: `Next(ctx) (row, ok,
err)` and `Close()`; `HostRowsFunc` adapts a function). The engine pulls one row at a time and only
as far as the query needs, so a kernel never materializes its result (CLAUDE.md §9); `Close` is
called exactly once — exhausted, stopped early by a `LIMIT` or a consumer that stops reading, or
failed — and `Next` never after it. A nil stream is an empty set.

**Output forms.**

| Registration | PostgreSQL | Columns |
|---|---|---|
| `NewHostSetFunction(name, args, "t", k)` | `RETURNS SETOF t` | one column of `t` (a polymorphic result is the call's binding, §4.2.6), named by the table alias, else the function |
| `NewHostTableFunction(name, args, []HostColumn{{"a","t"},…}, k)` | `RETURNS TABLE(a t, …)` | the named columns, each one concrete type; a one-column `TABLE` keeps its column's name under a table alias, as PostgreSQL's does |
| `NewHostSetFunction(name, args, "record", k)` | `RETURNS SETOF record` | the call's column definition list, `FROM f(…) AS r(a i64, b text)`, which the kernel reads from `ctx.ResultType()` (a composite of the declared columns) |

A `TABLE` column list that is empty or repeats or omits a name is `42P13`, an unknown column type
`42704`, a family or polymorphic column type `0A000`. A row is checked against the columns as a
scalar result is (§4.2.6): the wrong number of values is `22000` (*host function f returned a row
of n values; its result has m columns*), a value of another type `22000`, an integer outside its
column's width `22003`.

**Where it runs.** Exactly where jed's built-in set-returning functions run (functions.md §10):
in `FROM`, implicitly `LATERAL` (its arguments may read earlier `FROM` items), alone or joined, with
a column alias list renaming a prefix of the columns (`42P10` beyond them). A column definition
list on a function that does not return `record`, or none on one that does, is `42601` with
PostgreSQL's messages. A select-list call is `42883` and `WITH ORDINALITY` / `ROWS FROM` are
`42601`, as for a built-in set-returning function (functions.md §10 ledgers the select-list
divergence). A set function is never a scalar call: it resolves only as a `FROM` item, and a call
in an expression finds no function (`42883`). A view may read one; it is not foldable and never
appears in a stored expression.

**One kind per name** (D10): a set function and a scalar function never share a name (`42723` at
registration). A set function may overload a built-in set-returning function's name and is called
when the built-in rows take no match, as a scalar host function overloading a dedicated resolver
is (builtin-registration.md §7 step 0). Among a name's set functions, resolution is a scalar
call's: exact signature, argument coercion, the bare-literal retry, named notation and defaults
(§4.2.6, §4.2.7).

**Semantics.**

- **Strictness** (`empty_on_null`): a strict set function with a `NULL` argument returns no rows
  without a kernel call, as PostgreSQL's does; a non-strict one (`WithStrict(false)`) receives the
  `NULL`.
- **Cost.** Opening the call charges its arguments' evaluation, its size-scaled cost (§4.2.4) and
  its prepare hook's charge (§4.2.8). **Each row** then charges `generated_row` plus the declared
  cost (`WithCost`, default 1) — PostgreSQL's `COST` of a set-returning function is per row — guarded
  as it is charged, and every emitted row its step as any row source's does. A kernel's own
  `Charge` counts too.
- **Cancellation** is checked before each `Next`, so a statement cancelled while a stream runs stops
  at the next row with `57014`.
- **Streaming.** A query whose only relation is the call, with no join, aggregate, window, `ORDER
  BY` or `DISTINCT`, pulls the stream lazily through its `WHERE`, `OFFSET` and `LIMIT`: under `LIMIT
  n` the kernel is asked for no row past the window. Any other plan buffers the call's rows as it
  buffers a built-in set-returning function's, each row admitted to the query's memory account
  (memory.md §5.1, `54P05`).
- **Estimate.** The planner's cardinality for the call is its declared row estimate (`WithRows(n)`,
  PostgreSQL's `ROWS`, default 1000 — `default_srf_rows`, estimator.md §7.2), shown by `EXPLAIN`;
  each estimated row counts `generated_row` and the declared cost. A streamed call under a `LIMIT`
  estimates the rows the window pulls. `WithRows` below 1, or on a function that returns no set, is
  `22023` at registration.

**Named kernels and SQL definitions** (D12). `NewSetKernel(name, args, result, k)` registers a named
set-returning kernel (`WithRows` as above). Its result is a type (`SETOF t`), a `KernelComposite`
(`RETURNS TABLE` with those column names and types) or `KernelType("record")` (`SETOF record`; a
scalar kernel's `record` result is `42P13`). `CREATE FUNCTION … RETURNS SETOF t | RETURNS TABLE(…)
[ROWS n] LANGUAGE internal AS 'kernel'` binds one (grammar.md §62): a scalar kernel never binds a
set definition nor the reverse, and the output must be the kernel's (`22023`); a restated `ROWS`
must equal the kernel's (`22023`).

Exercised by the `layouts` extension's set functions and kernels (`types/host_set_returning_jed.test`,
`types/create_function_set_jed.test`): `series`, `pairs`, `squares`, `rows_of`, `nullable_series`,
`repeat_elem`, `split_on` (a prepare hook) and `bad_rows`.

### 4.2.10 Window functions ([builtin-registration.md](builtin-registration.md) §3.4 item 5; step 4, built 2026-12-09)

A host function may be a **window function**, PostgreSQL's `CREATE FUNCTION … WINDOW`. Its kernel
(Go `HostWindowKernel func(ctx *HostContext, w *HostWindow) (Value, error)`,
`NewHostWindowFunction(name, args, result, k)`) is called **once per row of each window partition**,
partition by partition, each partition's rows in the window's order (its `ORDER BY`, then the
primary key, window.md §3), and returns that row's value. It reads the partition through a **window
accessor**, `HostWindow` — PostgreSQL's `WindowObject` (windowapi.h), with positions 0-based within
the partition:

| Accessor | PostgreSQL | Reads |
|---|---|---|
| `PartitionRowCount()`, `CurrentPosition()` | `WinGetPartitionRowCount`, `WinGetCurrentPosition` | the partition's size and the current row's position |
| `ArgCurrent(arg)` | `WinGetFuncArgCurrent` | argument `arg` at the current row |
| `ArgInPartition(arg, offset, seek)` | `WinGetFuncArgInPartition` | argument `arg` at `offset` rows from `seek` — `WindowSeekCurrent`, `WindowSeekHead` (the first row) or `WindowSeekTail` (the last); a row outside the partition gives `NULL` and `ok = false` (PostgreSQL's `isout`) |
| `ArgInFrame(arg, offset, seek)` | `WinGetFuncArgInFrame` | argument `arg` at `offset` rows from the frame's head (`offset ≥ 0`) or tail (`offset ≤ 0`), counting only the rows the frame's `EXCLUDE` keeps; outside, `NULL` and `ok = false` |
| `FrameBounds()` | — (the frame's `frameheadpos` / `frametailpos`) | the frame as positions `[start, end)`, before `EXCLUDE` |
| `PeerGroup()`, `RowsArePeers(a, b)` | `WinRowsArePeers` | the current row's peer group as `[start, end)`; whether two rows are peers — equal on the window `ORDER BY`, every row of a partition without one |
| `PartitionState()`, `SetPartitionState(v)` | `WinGetPartitionLocalMemory` | a value kept for the kernel's later calls in the partition, `nil` at each partition's first row |

There is no `WinSetMarkPosition`: the window stage holds every partition's rows already
(window.md §5.2), so a mark would free nothing.

**Frame sensitivity.** `WithFrameSensitive(true)` declares that the value depends on the current
row's frame (PostgreSQL's `last_value` against `row_number`). Only a frame-sensitive function reads
its frame: `ArgInFrame` or `FrameBounds` on any other is `0A000`, and its frame clause is ignored, as
PostgreSQL ignores `row_number`'s. A frame's bounds are computed only when a frame-sensitive kernel
first reads them at a row. Declaring frame sensitivity on a function that is not a window function
is `22023` at registration. **No `requires_order` flag**: PostgreSQL calls every window function,
`rank()` included, without an `ORDER BY` (all rows are then peers), so there is nothing for such a
flag to refuse; a kernel that needs an order reads `PeerGroup` and decides.

**Refused reads.** An argument index out of range, `ArgInFrame` seeking the current row (PostgreSQL
does not support it either), an unknown seek and a position outside the partition for
`RowsArePeers` are `22023`. A refused read fails the call even if the kernel ignores the error, as a
`HostContext` misuse does (§4.2.4). Extreme offsets never overflow: anything past either end is out.

**Where it runs.** Only with `OVER` (a window clause or a named window, extended by a frame), in the
select list of a window query, as a built-in window function runs (window.md): without `OVER` — in
an expression or in `FROM` — it is `42809` (*window function f requires an OVER clause*), and the
window clause's own errors are the built-ins' (`42P20` where a window function may not stand, `42803`
inside an aggregate, `0A000` with `FILTER`, `DISTINCT` or an argument `ORDER BY`). A window
function is never a scalar call, and backs no operator, aggregate or cast (`42883`; a cast naming
one is PostgreSQL's `42P17`). Named notation, defaults, `VARIADIC` and polymorphic signatures work
as for a scalar call (§4.2.6, §4.2.7); `f(*)` calls a window function of no arguments.

**One kind per name** (D10): a window function and a scalar, aggregate or set-returning function
never share a name (`42723`). A window function may overload a built-in window function's name
(`row_number(i64)` beside `row_number()`) and is called when the built-in takes no match.

**Semantics.**

- **Strictness** has no effect: the kernel reads `NULL` arguments as values, as PostgreSQL calls a
  window function whatever its `proisstrict` (lag is strict, yet `lag(NULL)` runs).
- **Result.** Checked as a scalar result is (§4.2.6): another type `22000`, an integer outside its
  width `22003`.
- **Cost.** Each row charges `window_result` plus the declared cost (`WithCost`, default 1),
  guarded before the kernel runs; each argument value the kernel reads charges one
  `window_frame_step`, and a value's first read at a row evaluates the argument expression there
  (its `operator_eval` charges). A kernel's own `Charge` counts too. Cancellation is checked after
  each call. The estimate adds the declared cost per row as `operator_eval`, as a host call's cost is
  counted (estimator.md §2). A window function is never top-N eligible (window.md §5.2a).
- **Memory.** Each argument value read is kept for the rest of its partition — read once, however
  often the kernel reads it — and charged to the query's memory as lag's and first_value's operand
  caches are (memory.md §6.8), released when the partition is computed. The accessor never holds
  more of a partition than the window stage already buffers (CLAUDE.md §9).
- **Registration.** A prepare hook or a size-scaled cost on a window function is `0A000` (the
  per-row call has no constant argument plan and no single argument to scale by, as for a host
  aggregate, §4.2.3); `WithRows` is `22023`, as on any function that returns no set.

**Named kernels and SQL definitions** (D12). `NewWindowKernel(name, args, result, k)` registers a
named window kernel (`WithFrameSensitive` as above, its only window fact; no SQL clause restates
it). `CREATE FUNCTION f(…) RETURNS t WINDOW LANGUAGE internal AS 'kernel'` binds one (grammar.md
§62): a window kernel binds only a `WINDOW` definition and `WINDOW` only a window kernel (`22023`).
`WINDOW` twice is `42601`, `RETURNS SETOF … WINDOW` `42P13` (*window functions cannot return sets*
— PostgreSQL raises it at the call, jed at `CREATE`), `ROWS` `22023`, and `OR REPLACE` changing the
kind `42809` (*cannot change routine kind*). `jed_functions` writes `LANGUAGE internal WINDOW`, in
`pg_get_functiondef`'s order. Persisted as the function entry's returns byte 3 (format v80,
format.md *Function entry*).

Exercised by the `layouts` extension's window functions — `win_row_number`, `win_rank` (cost 3),
`win_dense_rank` (partition state), `win_lag(value, offset DEFAULT 1)`, `win_pos`, `win_tail`, and
the frame-sensitive `frame_sum` (cost 2), `frame_last` and `frame_bounds`, `frame_peek` (reads its
frame undeclared) and `bad_window` — and window kernels `row_number`, `frame_sum` and `lag`
(`types/host_window_jed.test`, `types/create_function_window_jed.test`,
`resource/query_memory_host_window_jed.test`).

### 4.2.11 Ordered-set and hypothetical-set aggregates ([builtin-registration.md](builtin-registration.md) §3.4 item 4; step 4, built 2026-12-09)

A host aggregate may be an **ordered-set aggregate**, PostgreSQL's `CREATE AGGREGATE name (direct
ORDER BY aggregated)`: `NewHostOrderedSetAggregate(name, directArgs, aggregatedArgs, state, result,
step)`, called `name(direct…) WITHIN GROUP (ORDER BY aggregated…)` — `name()` or `name(*)` when it
has no direct argument. `aggregatedArgs` is non-empty; `directArgs` may be empty. Its identity (D10's
overloads, `DROP AGGREGATE`) is every argument, direct then aggregated, as PostgreSQL's.

**The fold.** Each group's rows are **sorted by the `WITHIN GROUP` keys** — each key's `ASC` /
`DESC`, `NULLS FIRST` / `LAST` and collation (an explicit `COLLATE` or the key's derived one), ties
in input order — and the step (`HostAggregateStep`, the state and the aggregated arguments, converted
to the declared types) folds them in that order. This is the in-aggregate `ORDER BY` machinery
([aggregates.md §22](aggregates.md)): the sort keys are the aggregated arguments as the call
converted them, and every row's keys and arguments are buffered until the group is finalized,
charged to query memory (memory.md §6.3) and, on a file-backed database, spooled and sorted through
the external sorter when the budget rejects them (memory.md §6.6), exactly as
`array_agg(x ORDER BY x)`'s are. So the kernel sees sorted input as a state fed in order and never
holds more than its state; a `KeepsInputs` aggregate also reserves what each added row retains.
PostgreSQL's executor does not sort an ordered-set aggregate's input — its C finals sort a tuplesort
the transition filled — so the order the step sees refines an order PostgreSQL leaves unspecified.
The step cannot see a key's direction; a kernel that depends on it (a rank) assumes one.

**Direct arguments** are evaluated **once per group**, after the fold, as a percentile fraction is
(aggregates.md §17): any expression over the grouping columns (an ungrouped column is `42803`, as
are an aggregate and a window function inside one). `WithOrderedSetFinal(f)`, `HostOrderedSetFinal
func(ctx, state Value, direct []Value) (Value, error)`, receives them converted to the declared
types, one per direct argument; under a strict aggregate a `NULL` state or direct argument gives
`NULL` without a call (PostgreSQL's `finalize_aggregate`). Without a final the result is the state.

**Hypothetical-set.** `Hypothetical()` is PostgreSQL's `HYPOTHETICAL`: the last direct arguments,
one per aggregated argument, must be of the aggregated arguments' types (`42P13`, *a
hypothetical-set aggregate must have direct arguments matching its aggregated arguments*; on a
plain aggregate `42P13`, *only ordered-set aggregates can be hypothetical*). Like PostgreSQL's it is
a declaration and changes nothing at run time (`unify_hypothetical_args` acts only on `VARIADIC
"any"`): the hypothetical row reaches the final as its direct arguments, not as a row of the sorted
input. A kernel that needs its position (a rank) computes it from the state.

**Resolution** follows PostgreSQL's `ParseFuncOrColumn`: the direct arguments and the keys resolve
as **one argument list** against the aggregates of the name; then an ordered-set aggregate without
`WITHIN GROUP` is `42809` (*WITHIN GROUP is required for ordered-set aggregate f*), a plain
aggregate with it `42809` (*f is not an ordered-set aggregate, so it cannot have WITHIN GROUP*), a
list that matches nothing `42883` either way, a match whose direct-argument count is not the
declaration's `42883`, `OVER` `0A000` and `DISTINCT` `42601`; `FILTER` drops rows before the sort.
Over no rows the final sees the initial state (an empty `GROUP BY` input gives no group). A host
ordered-set aggregate may take a built-in ordered-set aggregate's name (`mode`) and is tried when
the built-in takes no match.

**One kind per name** (D10): an ordered-set aggregate never shares a name with a plain aggregate, a
scalar, window or set-returning function (`42723`) — PostgreSQL lets a plain and an ordered-set
aggregate overload one name (ledgered).

**Registration** (`22023` unless stated): an ordered-set aggregate takes an aggregated argument, a
row step (no lane step), its final through `WithOrderedSetFinal` (not `WithFinal`) and no moving
implementation (it is never a window function); `WithOrderedSetFinal` needs an ordered-set
aggregate; a strict one without an initial state needs its first aggregated argument of the state
type. Polymorphic slots range over every argument. Cost, volatility, `KeepsInputs`,
`OrderDependent` and the component identity are a plain aggregate's (§4.2.3).

**SQL definitions** (D12, grammar.md §63): `CREATE AGGREGATE name ([direct, …] ORDER BY
aggregated, …) (SFUNC, STYPE, FINALFUNC, FINALFUNC_EXTRA, INITCOND, COMBINEFUNC, HYPOTHETICAL)`. The
transition function is looked up over `(stype, aggregated…)`, the final over `(stype, direct…)`;
with `FINALFUNC_EXTRA` over `(stype, every argument…)`, the extra (aggregated) ones passed as NULLs
— also on a plain aggregate, whose final then takes `(stype, args…)`; a `STRICT` final with it is
`42P13`. A strict transition without `INITCOND` needs both the first argument (PostgreSQL's check,
a direct one here) and the first aggregated argument of the state type (`42P13`; jed adds the
second, the value the fold adopts). The moving-aggregate attributes are `0A000` on an ordered-set
aggregate (PostgreSQL records them, never used); `FINALFUNC_MODIFY` stays `0A000`. `DROP AGGREGATE`
takes `name(direct ORDER BY aggregated)`, `name(ORDER BY all…)` or `name(all…)`. `jed_aggregates`'
`arguments` and `definition` spell the list as PostgreSQL's `pg_get_function_arguments` does,
`direct ORDER BY aggregated`. Persisted in the aggregate entry's flags bits 4–6 and a trailing
direct-argument count (format v81, format.md *Aggregate entry*).

Exercised by the `layouts` extension's ordered-set aggregates, registered after the window kernels
in this order: `sorted_first(ORDER BY anyelement) → anyelement` (strict, no initial state: the first
non-NULL value in key order), `pct_disc(f64 ORDER BY i64) → i64` (state `i64[]`, `KeepsInputs`:
percentile_disc), `ordered_join(text ORDER BY text) → text` (state `text[]`, `KeepsInputs`: the values
joined by the direct argument), `key_pairs(ORDER BY i64, text) → text` (non-strict, initial `''`)
and the hypothetical `hypo_rank(i64 ORDER BY i64) → i64` (state `i64[]`: rank's hypothetical row
under an ascending order); then the kernel `sum_mark3(i64, i64, i64) → i64` (non-strict:
`$1 + $2 + coalesce($3, 1000)`), a `FINALFUNC_EXTRA` final (`query/host_ordered_set_jed.test`,
`ddl/create_aggregate_ordered_set_jed.test`, `resource/query_memory_host_ordered_set_jed.test`,
`resource/query_memory_host_ordered_set_spill_jed.test`).

### 4.3 Host-defined core (scalar) types — reasonable; climb the §3 ladder, the host picks how high

The hard case: the host supplies text/bin/compare/key directly; jed derives nothing. Host scalar
types climb the **§3 capability ladder** (Storable → Equatable → Ordered → Keyable → Indexed),
which is the **exact staging jed used for its own types** — jed shipped each non-integer type
storable-first and rejected key use with `0A000` until the order-preserving encoding was ready
(uuid was the first non-integer `PRIMARY KEY`; text/bytea/decimal/interval later joined —
[encoding.md](encoding.md)). The on-disk shape:

| Ladder reached | On-disk | Keys/index | Difficulty |
|---|---|---|---|
| **Storable / Equatable / Ordered** | a type reference to its type directory entry (v74; `type_code = 25` + descriptor through v73) + a **length-framed opaque body** jed round-trips without understanding | `0A000` | easy–medium — "store my domain value, get it back, sort it" is single-core G1 |
| **Keyable** | (as above) | PK/index allowed; the order-preserving key bytes are the cross-core obligation | hard — the full G2/G3 byte contract lands here (multi-core only) |
| **Indexed** | (as above) + opclass routines (§8.2) | GIN/GiST | hardest — deepest determinism surface (GiST tree bytes) |

Rows carry **no per-value type tag** — a column's type comes from the catalog
([../fileformat/format.md](../fileformat/format.md)) — so the opaque body slots in cleanly: jed
frames it (length prefix via the presence-tag machinery) and treats it as opaque bytes. The
cross-core byte obligation (§2) bites **only at Keyable**, and only for a multi-core host — most
host scalar types never leave Storable/Ordered, where an expression B-tree index on an *immutable
host function of the column* (§8.1) already gives acceleration without any key-byte contract.

**Durability caveat (the asymmetry vs composites).** A file using a host scalar type is **not
self-describing**: reopening it requires the host to re-register that type's codec (by component
identity + version, §6/§7). Without it, the column cannot be *decoded* — but that failure is **graded
per object**, not a whole-file brick (the previous draft's blunt `XX002`): §11 specifies exactly
what stays readable. This asymmetry is the real cost of host scalar types and the reason composites
(self-describing) are preferred whenever the value is expressible as a tuple of existing types.

---

## 5. Dispatch — registry the many, inline the few

> **Built (built-ins).** The "registry the many" half of this section is implemented for the
> built-in scalar functions and aggregates, in all three cores. The known-name gate, the result-type
> match, and the name→variant match are gone, replaced by a catalog scan keyed by `(name,
> arg_families)` over the generated `OPERATORS` (kind=`function`) / `AGGREGATES` tables plus small
> shared result-code / plan interpreters; the per-row kernel is still reached **by id** (a compiled
> `ScalarFunc` enum → `match`, hand-written per core, §5). A code audit confirms the shape: metadata
> is data-driven over `OPERATORS`, but the id → kernel path is a **three-site compiled pattern**
> (enum variant + name→id match + eval match) with **no runtime injection seam** — a *host* function
> has no way in today. The built-in type method-set is likewise **not yet dogfooded** through a
> registry (Fork A, §13). Host registration into the same table (§4.2) is the proposal.

"Route everything through a registry" and "keep everything as hand-written `match`" are both wrong
because they treat *dispatch* as one decision. It is **four sites** with sharply different cost
profiles, and the right answer differs per site. The trap to avoid is conflating the
**function-name case statement** (mostly *cold*; its real problem is maintenance) with the
**per-value type method-set** (the genuinely hot, inline-sensitive loop). They earn opposite
verdicts.

| Dispatch site | Fires | Count | Indirection cost | Verdict |
|---|---|---|---|---|
| **Resolution** (name → kernel + result type) | cold, per query | hundreds | none — a table lookup beats a hand-match | **registry** — strictly better, advances §5 |
| **Named-function eval** (`abs`, `lower`, `round`, …) | per row | hundreds | indirect call ≈ **<1%** of a kernel doing real decimal/string/float work | **registry** — PG-cheap, the right move |
| **Core operators** (`+ − * / = < > AND` …) | per row | ~a dozen | replaces an inlined ~1-instruction kernel with a real CALL → loses inlining/vectorization | **keep monomorphized** |
| **Type method-set** (compare / codec) for built-ins | per *value*, in sort/scan inner loops | ~10 methods × ~17 types | same — a fixed-width int compare is one instruction; wrapping it in a call is a 3–10× hit *on that op* | **keep monomorphized** (benchmark-gated) |

**Why this is not a real conflict.** The set that must stay inlined is **small and bounded** (a
dozen operators + a fixed-width type method-set); the set that is "hundreds" is **exactly the set
that is fine — even better — through a registry**. So the recommendation is **registry the many,
inline the few**:

- **Registry-ize resolution and named-function / aggregate evaluation.** Keyed by `(name,
  arg_families)` (extended to type patterns for host overloads, §4.2), populated from the catalog
  descriptor. Host functions register into the same table. The per-row kernel is reached by
  id/fn-pointer; the kernels stay hand-written per core (§5 forbids codegenning them). This is PG's
  `fmgr` model and PG-cheap, and it is the structure that scales to hundreds of functions. **The one
  missing piece for hosts is the injection seam** — today the id→kernel path is a compiled `match`; a
  host kernel needs a registered fn-pointer reachable by id.
- **Keep the dozen core operators and the built-in type method-set monomorphized.** `TypeExpr` gains
  a `Nominal(id)` path that dispatches through the registry; built-in scalar arms stay inlined
  `match`. CLAUDE.md §10 ("resist deep generics / over-interfacing") and the SQLite-footprint
  benchmark bar both argue here, and *only* here.

**On "PostgreSQL routes everything through `fmgr` and is plenty fast" — accurate, with the caveat
that supports the split.** PG's per-tuple overhead (slot deforming, `FunctionCallInfo` packing)
dwarfs the indirect call — and PG nonetheless shipped LLVM JIT precisely because that dispatch
overhead *was* a measurable analytical bottleneck. So PG justifies registry dispatch for
**functions** (the hundreds), and is *not* evidence for indirection in the one-instruction
comparator (the few).

**The type method-set is benchmark-gated, not a principled no.** The "keep inlined" claim is
load-bearing only for **fixed-width** comparators. For **variable-width** types (`text`/`decimal`/
`interval`) `compare` already does real work, so dogfooding *those* through the registry would barely
register. Because the dispatch decision is made at type granularity, keeping built-in integers
inlined costs nothing and forces nothing — so Fork A (§13) is a *measurement*, not a doctrine.

### 5.1 The seam is not the dogfood — start with the function seam

Two moves hide inside "make dispatch a registry," and separating them is what makes host
extensibility incremental instead of a big-bang reshape:

- **The seam** — *add* a registry dispatch path (`TypeExpr::Nominal(id)`, or a host function id → a
  registered fn-pointer) **alongside** the built-in arms. This is the actual prerequisite for host
  types/functions: host-registered code cannot be reached through a compiled `match` on a closed
  enum.
- **The dogfood** — *remove* the built-in arms and route jed's own types/functions through that same
  registry. This is **optional**, **benchmark-gated**, and **not on the host-extension path** at all.

They feel like one decision; they are not. The seam ships with every built-in arm still inlined;
"remove the match arms" is the dogfood (Fork A, §13). Two consequences for *where to start*:

1. **The function seam precedes the type seam.** Function *resolution* is already data-driven (the
   built half above); the remaining work is the id → kernel injection seam (today a compiled
   `ScalarFunc` enum → `match`; a host kernel needs a registered fn-pointer reachable by id). That
   seam delivers **host functions over existing types** (§4.2) — a whole extension category that
   needs **no** type registry and touches **none** of the per-value type-method hot loops. So it is
   the cheapest first move (§14 step 3), ahead of the type-method catalog (§14 step 5, the
   prerequisite for host *types*).
2. **The corpus gates the seam; benchmarks gate the dogfood.** A registry refactor is
   behaviour-preserving — rows/cost stay byte-identical, so the corpus passes unchanged (exactly how
   the resolution restructure was verified). But the hot-loop regression the dogfood risks is
   **wall-clock**, invisible to the corpus — a `mise run bench:diff` fact. So the seam is *corpus*-gated
   (safe, behaviour-preserving) and the dogfood is a separate *benchmark* measurement.

---

## 6. On-disk + catalog representation

**Landed at `format_version` 67; a per-file type directory from v74
([host-types.md §8](host-types.md)).** A host scalar type has a **type directory entry** (catalog
group `10`, [../fileformat/format.md](../fileformat/format.md) *Type directory entry*) keyed by its
name, whose body is its identity — `u16 component_len ‖ component_id ‖ u32 version`, its layout
class, kind flags and class-rule pairs — and each persisted *use* of it — a column, a composite
field, an array element, a domain base, a host-function signature — is a **type reference**,
`26 ‖ u16 type_index ‖ i32 typmod` (format.md *Type reference*), the same as a preloaded type's.
From v67 through v73 a host type instead took the stable type code **25**, and each use carried the
identity inline after the code (`u16 name_len ‖ name ‖ u16 component_len ‖ component_id ‖ u32
version`, later the class and typmod) with no separate catalog entry. The type's layout class
decides every other byte rule (value codec, leaf regions, large values, the key encoding;
host-types.md §8) — a `varbytes` host type is a `bytea`.

- **Host-scalar on-disk body** = the canonical body the host's input produced, stored as a `bytea`.
  Equality and order are the body bytes, so no host comparator is needed (host-types.md §1).
  Decoding to text requires the registered output ⇒ **not self-describing**, gated by §11 (the
  per-object reopen verdict, host-types.md §9).
- **Composite on-disk body** = NULL-bitmap ‖ field bodies (value-codec, declaration order). Fully
  described by the persisted field list ⇒ **self-describing / portable** (§4.1) — *already true*.

---

## 7. Registration — code at open, dependencies persisted on use (Model B, ✅ landed for functions)

> **Decided 2026-07-18: Model B (registry-only), not SQL DDL.** The host declares its extensions
> **entirely through the host-language `Environment` builder**; there is **no** `CREATE FUNCTION …
> LANGUAGE HOST` / `CREATE TYPE … AS HOST` SQL. The realization that settled it: host *code* can
> never live in SQL anyway (it is host-language code passed through the registry), so a `CREATE
> FUNCTION` statement could only *name a binding* to an already-registered component — largely
> redundant with the registry entry. Keeping registration out of SQL also keeps it off the
> untrusted-query surface entirely (the §9 / CLAUDE.md §9 "host configuration is a host-API act, never
> SQL" spine), and it *extends* the landed step-3 ephemeral registry rather than reshaping it. The
> only thing a `CREATE FUNCTION` would have bought over Model B is migration-history legibility of the
> binding — and A's `VERSION` is only as honest as the host regardless, so A buys **no extra reopen
> soundness**. `CREATE FUNCTION`/`CREATE TYPE … AS HOST` can be layered on later if migration
> legibility ever demands it; it is not needed for the soundness goal.
>
> **Superseded (decided 2026-12-09; functions built as D12a, operators, aggregates and casts
> following as D12b):** [builtin-registration.md](builtin-registration.md) D12 reopens this: kernels stay on
> the environment, and functions, operators, aggregates and casts are defined in SQL (`CREATE
> FUNCTION … LANGUAGE internal AS '<kernel>'`, one language for host and jed kernels), with the
> environment's registrations kept as a preloaded tier. A host opts a kernel in to SQL by
> registering it by name (`RegisterKernel`, [api.md](api.md)); a function registered with an inline
> callback (`RegisterFunction`) has no kernel name SQL can use. Binding a host kernel needs the
> envelope's `allow_host_kernels` ([session.md](session.md)). A definition is written to the file
> (format v76, catalog group 11) with its kernel's name and version; the file opens without the
> kernel and a call of the function is `XX002`. Operators, aggregates and casts are defined the same
> way (D12b, format v77: `CREATE OPERATOR`, `CREATE AGGREGATE`, `CREATE CAST … WITH FUNCTION`) over
> built-in, host and the database's own types, bound after the preloaded `RegisterOperator`, `RegisterAggregate` and
> `RegisterCast` entries and held to their rules. Model B survives as the preloaded tier.

The two moving parts, and how they stay separate:

1. **The host registers its extensions on the immutable `Environment` passed in the open/create
   options** ([environment.md](environment.md) §5; originally a separate `ExtensionRegistry`, now
   absorbed) — the function kernels (and, later, codecs / comparators / key-encoders / opclass
   routines) its extensions name, each carrying its **component identity** (below). The environment
   is **immutable**, so the function set is fixed for the database handle's lifetime: late mutation
   would invalidate prepared plans, overload resolution, and index assumptions mid-session. The
   registration *is* the declaration — registering a function makes it resolvable in ad-hoc queries
   (the step-3 behavior).

2. **A persisted schema object records the *resolved dependency* when a host function is baked into
   it** — and only such a use persists anything. When `CREATE INDEX … (host_fn(col))` (or a partial
   predicate) admits a host function, the index catalog entry stores the function's resolved
   dependency (component identity + signature + version — §8.1); on reopen the engine re-checks it
   against the current environment. Merely linking a newer library never silently mutates the schema
   (nothing is persisted by registration alone); a *behavioral* change the host forgot to version is
   the host's own concern, exactly as it would be under a SQL-DDL model.

**Component identity — the lean two-field form landed for functions.** The full future shape is a
five-field tuple (`provider/package id · component id · host-ABI version · storage-format version ·
semantic version`) — the finer split matters for host *types* (§4.3), where a *storage-format* bump
requires value migration while a *semantic* bump leaves values readable but invalidates indexes. A
host *function* computes rather than stores, so storage-format is meaningless for it; the two fields
that bear on sound reopen are what a `HostFunction` carries and what an index dependency persists:

- **`component_id`** — a stable string (e.g. `"com.example.geo/geo_hash"`) identifying the
  *implementation* independently of the SQL name. Two registrations of the same name+signature but
  different `component_id` are different implementations.
- **`semantic_version`** (`u32`) — bump it when a change to the results would invalidate keys/values
  derived from the function. A dependent index persists the version it was built against; a mismatch
  on reopen forces the index unusable (rebuild required), never a silent stale-key read.

Both are what the index dependency list (§8.1) stores and what the reopen check (§11) compares
against. Host *types* (§4.3, later) extend this to the full tuple in the persisted type catalog (§6).

**The component identity is not the extension's component.** Resolution order between extensions
([builtin-registration.md](builtin-registration.md) D1, §8 item 10, decided 2026-12-09, built
2026-12-10) ranks registrations by an **extension-level component**, a second identity a host names
with a builder scope (Go `b.Component("com.example/geo", func(b *EnvironmentBuilder) error { … })`;
registrations outside every scope form the host's default component). The `component_id` above keeps
its one job, naming one implementation for a persisted dependency; it plays no part in resolution,
and the extension's component is never written to the file. A host may use one string for both
(the test extensions use `jed.example/layouts` and `jed.example/inet`), but nothing relates them.

### 7.1 Host functions in table definitions — `DEFAULT` and `CHECK` (designed, §14 step 4b)

> **Status: landed (all three cores, `format_version` 35).** This closes the §14 step-4 deferral.
> The Ruby gem cannot yet declare a `component_id`, so its host functions cannot back a `CHECK` (or
> an index); that is a gem follow-on in [TODO.md](../../TODO.md). Generated columns are **out of
> scope** here: a stored generated column ([generated-columns.md](generated-columns.md) §2.3) takes
> the **index** rule (§8.1), not this one — its stored value is derived from the function the way an
> index key is, so a changed implementation would leave stored values stale. A **domain check**
> ([domain.md](domain.md) §1) takes this section's `CHECK` rule, its dependency list in the domain
> entry, and a domain default the `DEFAULT` rule. Both are
> [builtin-registration.md](builtin-registration.md) §7 step 7a (`format_version` 84).

**The gap this closes.** This is not a missing feature: a host function in a `DEFAULT` or `CHECK` is
**accepted today, unchecked**. The `DEFAULT`/`CHECK` expression is persisted as text and re-resolved
for every write statement ([constraints.md](constraints.md) §2/§4.5), and resolution finds a host
function by name like any other call. Nothing records which implementation the definition was made
against. The consequences were observed in the Go core; Rust and TS share the same per-statement
resolve shape:

- `CREATE TABLE t (b i64 DEFAULT f(5), CHECK (g(a) < 100))` is accepted with a **volatile,
  unversioned** `g`. No dependency is persisted.
- Reopened with `g` **missing**: reads and `DELETE` work; every `INSERT`/`UPDATE` is `42883`. That
  includes an `INSERT` that supplies every column and so never applies the `DEFAULT`, because
  defaults are resolved eagerly for the whole table.
- Reopened with a **changed** `g`: no error. An existing row can now falsify its own `CHECK`, so an
  unrelated `UPDATE t SET b = 1` on it traps `23514`, and new rows are judged by a rule the stored
  rows were never checked against.

This is the same defect class step 4 fixed for indexes (`42P17`): the engine never gated the use and
never noticed the swap.

**Why `DEFAULT` and `CHECK` get different rules.** They have opposite relationships to stored data:

- A `DEFAULT` is evaluated **once, at write time**. The value it produces is ordinary stored data
  with no lasting tie to the function. A changed implementation affects only future rows, and that
  is the intended meaning of replacing a default function. PostgreSQL's `CREATE OR REPLACE
  FUNCTION` behaves the same way.
- A `CHECK` is a **standing claim about every stored row**. A changed implementation silently
  invalidates that claim for rows already written. This is the stale-index problem without the
  index.

#### 7.1.1 `DEFAULT`

- **Admission: unchanged.** Any registered host function, of any volatility, with or without a
  component identity, may appear in a `DEFAULT` (`CREATE TABLE`, `ALTER COLUMN … SET DEFAULT`,
  `ADD COLUMN … DEFAULT`). This matches the built-in rule: `DEFAULT uuidv7()` and `nextval` are
  admitted.
- **Nothing new is persisted.** There is no dependency list and no format change for defaults. A
  version pin would buy no soundness: no stored value goes stale when the function changes. It
  would also cost real friction, because every host upgrade that bumped `semantic_version` would
  make the table unwritable until each default was re-stamped.
- **Resolve a default only where it can be applied.** This narrows today's eager resolution. A write
  statement resolves the default of exactly the columns it can default:
  - `INSERT`: the columns omitted from its target list, the columns of any `DEFAULT` slot, and every
    column of `DEFAULT VALUES`. All are static facts of the statement text.
  - `UPDATE … SET x = DEFAULT`: the assigned columns.
  - The child columns of a foreign-key `ON DELETE`/`ON UPDATE SET DEFAULT` action. The action runs
    as a child `UPDATE` whenever the statement deletes or re-keys a referenced parent row, and that
    `UPDATE` resolves the default even if no child row matches (resolution is per statement, never
    per row).
  - `ALTER TABLE … ADD COLUMN`: the backfill.

  A missing function is therefore `42883` only for statements that would call it. An `INSERT` that
  supplies the column, a `SELECT`, and a `DELETE` with no `SET DEFAULT` action are unaffected. This
  is the §11 graded-verdict principle (contain the blast radius to what actually needs the code),
  applied to the simplest dependent object.
- **Views follow this rule** ([views.md](views.md) §6.2). A view body is re-resolved at every use and
  stores no value derived from a function, so a view persists no host-function dependency and a
  missing function is `42883` only for a statement that reads the view. For SQL definitions,
  `DROP` checks the signature selected by the current view body ([views.md §6.3](views.md)).
  A view column default
  (views.md §16.1) is a `DEFAULT` and is resolved only by a write that applies it.

#### 7.1.2 `CHECK`

- **Admission.** Every host function a `CHECK` calls must declare a **`component_id`** (§7);
  otherwise `42P17`: `host function <f> used in a check constraint must declare a component
  identity`. As for indexes, `semantic_version` defaults to `0`. This applies at `CREATE TABLE`
  (column-level and table-level) and at `ALTER TABLE … ADD CONSTRAINT … CHECK`. A function missing
  at definition time remains `42883`.
- **No volatility gate.** This differs from §8.1, which requires `IMMUTABLE`. jed's built-in rule
  for `CHECK` is PostgreSQL's: `CHECK (ts < now())` is admitted, and nothing in the engine (no
  planner rule, no stored key) relies on a check being immutable. An index's correctness depends on
  immutability; a check's does not. The version pin is what makes the check legible across opens,
  and it is required regardless of volatility. A non-immutable or non-cross-core host check is the
  host's call and the host's consequence (CLAUDE.md §13, the host-extension boundary).
- **Persisted dependency list.** At admission the engine collects one dependency per **distinct host
  signature** reachable anywhere in the expression: `(name, arg types, result, component_id,
  semantic_version)`. It walks through casts, `CASE`, and function arguments, deduplicates, and
  sorts exactly as §8.1 does, then persists the list with the check (format below).
  The v91 list preserves overload selection as specified in §8.0.
- **Verification on use.** Whenever a statement resolves a table's checks **in order to evaluate
  them**, it verifies each check's resolved host calls against that check's persisted list, using
  the same comparison as the index path. A call whose current registration has a different
  `component_id` or `semantic_version`, or that now resolves to a signature not in the list, is
  `XX002`: `check constraint <c> depends on host function <f> whose registered component/version no
  longer matches the file; the constraint must be re-added`. A function absent from the registry is
  `42883` from resolution itself. Both are raised **before any mutation**. Unlike a stale index,
  there is no read-side fallback to take: reads never evaluate a check, so a stale check costs
  reads nothing.
  - **Statements that evaluate checks**, and so are refused:
    - every `INSERT` (including `ON CONFLICT … DO UPDATE`) and `UPDATE` of the table;
    - a foreign-key action that updates a child row of the table (`SET NULL`, `SET DEFAULT`,
      `ON UPDATE CASCADE`);
    - `ALTER COLUMN … TYPE`, the one `ALTER TABLE` form that re-validates the existing checks (see
      the re-collection rule below). `ADD COLUMN` validates only the constraints it adds.
  - **Statements that do not evaluate checks** must not resolve them, so they proceed: `SELECT`,
    `DELETE` (including `ON DELETE CASCADE` deletes of child rows), `DROP CONSTRAINT`, `RENAME`,
    `DROP TABLE`, and an `ADD CONSTRAINT` of some other constraint (which validates only what it
    adds).
- **Rebuilding a stale check.** Use the one-statement, all-or-nothing ALTER frame:

  ```sql
  ALTER TABLE t DROP CONSTRAINT valid_sku, ADD CONSTRAINT valid_sku CHECK (valid_sku(sku));
  ```

  The `DROP` removes the stale check without resolving it. The `ADD` validates **every existing
  row** against the *current* implementation (`23514` names the first row the new rule rejects, in
  which case nothing changes) and persists the current dependency list. This is the index recipe
  ([index-dependencies.md](index-dependencies.md) *Rebuilding*), which `REINDEX` packages for an
  index; a check needs no such convenience. jed has no `NOT VALID` / `VALIDATE CONSTRAINT`; if that surface lands later, its
  `VALIDATE` would re-stamp in place.
- **Re-collection whenever every row is re-validated.** A statement that evaluates a check against
  **every row of the end state** re-collects that check's list from its end-state resolution instead
  of verifying the old one. The two such statements are `ADD CONSTRAINT` (the rebuild above) and
  `ALTER COLUMN … TYPE`, which re-validates every surviving check and can select a different host
  overload for the retyped column. Checks on unrelated columns retain their selected
  signatures (§8.0). This is sound for the same reason the rebuild is: every stored
  row has just been checked with the current implementation. So an `ALTER COLUMN … TYPE` over a
  stale check also re-stamps it, or fails `23514` and changes nothing. `RENAME COLUMN` only
  re-renders the text, so the list carries over unchanged.

#### 7.1.3 Format (`format_version` 35)

Every `CHECK` entry in the table catalog gains a trailing flags byte, after `check_expr`:

| field | encoding |
|---|---|
| `check_flags` | u8: bit0 `has_host_deps`; bits 1–7 reserved and written 0 (a set reserved bit is `XX001`) |
| `host_deps` | present only when bit0 is set: the v31 dependency list, byte-for-byte the per-index encoding in [format.md](../fileformat/format.md) (at v74: `u16 dep_count`, then per dependency `name` ‖ `u16 arg_count` ‖ argument type references ‖ the result's type reference ‖ `component_id` ‖ `u32 semantic_version`, each reference `26 ‖ u16 type_index ‖ i32 −1`, in ascending order of the name, then of the argument types' names; through v73 each type was a `u8` code (or `25` + descriptor) and the list sorted by `(name, arg-type codes)`) |

A flags byte rather than a bare optional list leaves room for later per-check dependencies, such as
the timezone pins of [index-dependencies.md](index-dependencies.md) if a stricter `CHECK` admission
is ever adopted. The byte is written even for a check with no host calls, so every golden with a
`CHECK` changes. Under the exact-version clean break, readers accept only v35, and no file with an
unrecorded host check survives into v35. Column entries are unchanged, since `DEFAULT` persists
nothing new.

#### 7.1.4 Determinism, ordering, cost

- **Error precedence within an `INSERT`** is checks, then defaults, then indexes, and all three cores
  follow it. The column-list analysis (`42703`/`42701`, the `OVERRIDING` adjustment) runs before
  defaults resolve, because it determines which defaults the statement needs. So a statement that both hits
  a stale check (`XX002`) or a missing check function (`42883`) and needs a missing default function
  reports the **check** error. Checks verify in evaluation (name byte) order and defaults in
  column-ordinal order, so the first failure is deterministic.
- **Cost.** Dependency collection and verification are resolution-time work and are unmetered, as
  in §8.1. Evaluation cost is unchanged: a host call charges its declared `cost` per call (§9).
  `CHECK` and `DEFAULT` evaluation stays batch-of-one; batching `INSERT … VALUES` is the separate
  §4.2.1 follow-on.
- **Privileges** are unchanged ([session.md](session.md) §5.3).
- **Temporary tables and attached databases** take the same rules. A temp table's list never
  outlives the handle, but a uniform admission rule is simpler than a scoped exception, and an
  attached file written under another registry is exactly the case the list exists for.
- **Introspection.** `jed_constraints` is unchanged; exposing the dependency list there is a
  follow-on.

#### 7.1.5 Verification

None of this is reachable from the SQL corpus, which registers no host code. It is tested per core,
mirrored one-for-one in Rust/Go/TS, as host-API surface (CLAUDE.md §10). The tests cover:

- `42P17` for an unversioned host function in each `CHECK` position, and admission of a volatile
  versioned one;
- reopen with the function missing, then changed (component and version separately): writes
  `42883`/`XX002` before mutation; `SELECT`, `DELETE`, and `ON DELETE CASCADE` still work;
- the FK `SET NULL`/`SET DEFAULT` child path;
- the one-statement drop/add rebuild, including its `23514` rollback;
- `ALTER COLUMN … TYPE` re-collection;
- lazy default resolution (an `INSERT` supplying the column succeeds with the default's function
  missing; omitting it is `42883`);
- check-before-default error precedence.

Byte coverage adds a `hostfunc_check_table.jed` golden beside `hostfunc_index_table.jed` (all three
cores plus `spec/fileformat/verify.rb`), and the regenerated goldens pick up the `check_flags` byte.
There is no new error code: `42P17`, `42883`, and `XX002` are all registered.

---

## 8. The index connection — two distinct problems

Host functions and host types touch indexing in two very different ways. Keep them separate: the
first is cheap and high-value; the second is the frontier.

### 8.0 Persisted scalar bindings (v91)

An overload added after creation must not change a stored key, its partial predicate, a
constraint, or a stored generated value. PostgreSQL keeps the selected functions in its
parsed expression. jed keeps the expression text and records the *selected overloads*
in its dependency list. This also applies to an expression that used only built-ins.
For example, an index on `sqrt(v)` over an i32 column still calls the numeric square root
after an extension adds `sqrt(i32)`. Fresh SQL chooses the new overload. It can use the
old index only if its resolved expression matches. `REINDEX` rebuilds the **same**
expression. Drop and create a new index to select the newer overload.

The binding unit is an index (all its expression keys, predicate and exclusion operators),
a table or domain check, or a stored generation expression. Before folding, collect the
distinct scalar signatures and the roles in which they were used. Each role names an
operator symbol, is empty for a named call, or is `::` for a registered cast (including
implicit and array element casts). Operator arity follows from the signature. A function
used under several symbols contributes all those roles. Adding a cast through a function
already called by name must not displace a stored I/O conversion. Only recorded cast
functions, built-in conversions and direct engine cast kernels enter cast resolution.
A SQL-defined function has its own origin, declared signature and result, kernel name and
version. For host functions retain the existing component and version rules. See
[format.md](../fileformat/format.md) for the bytes.

For each **concrete host argument and result** in a persisted function signature,
verify the recorded type's component, version, kind and declared layout
([host-types.md §8–9](host-types.md)) before resolving the stored expression.
Check every recorded overload, since a change in the types can affect which
overload the resolver would choose for an untyped literal. An
unchanged function can produce a different index key if its result type changes,
even when no column stores that type. A mismatch has the same effect as a change
to the function's semantic version. This applies to concrete positions in a
generic signature too. Positions recorded only by slot spelling retain the
spelling rule in §8.1. Ordinary overload selection still compares SQL type names.
A rebuild that rechecks every row may refresh these identities for the recorded
overloads. Retyping a generated result while keeping stored values may not.

Reconstruct the overload candidates for the stored expression from the reserved built-ins
and these recorded signatures in their original roles. There is no new candidate for an
empty list. The ordinary resolver still inserts conversions, checks types and binds
parameters, with the same registry IDs used by fresh SQL. A missing binding cannot silently
fall through to another overload. The existing missing-function and version-mismatch
rules apply, including heap fallback and refusal of writes for an unusable index.
A replacement kernel for a SQL definition with the same signature changes the implementation
and requires the same rebuild as a host version change. An explicit rebuild may refresh
the implementation of a selected signature. A column type change that re-admits an
expression over new input types can choose overloads for those types. Retyping only
the generated result does not change the overloads used to compute it. Virtual columns
admit only built-ins and keep that restriction on expansion, including correlated reads.

`DROP FUNCTION` and `DROP OPERATOR` must consider the original binding, even after
a better overload appears. An unrelated overload can be dropped. A parameter default
expanded into a stored call uses the same binding restrictions as the call. Replacing
the default text could silently change stored values with no kernel or version change.
Adding a default, naming an unnamed parameter or changing a `VARIADIC` marker can
make a different overload eligible at an existing call. For example, an index may use
both `f(i64)` and `f(i32,i32)`. Adding a default to the second overload can redirect
`f(v)` on an i32 column, even though the set of signatures is unchanged. Reject such
changes with `2BP01` while a stored expression depends on the changed signature.
The list records signatures, so this also covers calls with all arguments supplied.
The usual definition errors, including `42P13` for removing defaults, take precedence.

The host remains responsible for versioning behavioral changes including changes to its
conversion rules. Views and ordinary defaults follow the separate late-binding contract
in §7.1.1. No per-expression registration numbers or source offsets appear in a file.

### 8.1 Expression & partial indexes over host functions — persist *resolved dependencies* (✅ landed)

> **✅ Landed (all three cores, `format_version` 31, delivery step 4).** An immutable host function
> carrying a `component_id` + `semantic_version` (§7) may back an expression / partial index; the
> per-index catalog entry gains a persisted **host-function dependency list** (`index_flags` bit2
> `has_host_deps` + a `(name, arg types, result, component_id, semantic_version)` tuple per distinct
> signature — [format.md](../fileformat/format.md)). On every per-statement re-resolution the engine
> re-checks each dependency against the current registry: a **read** whose candidate index no longer
> matches silently skips it (a correct heap scan); a **write** that would maintain it is refused
> (`XX002` on a component/version mismatch, `42883` on a missing function) — the table is read-only
> for that index until a rebuild — `REINDEX`, which keeps the selected overloads (§8.0)
> and refreshes their implementation dependencies ([indexes.md](indexes.md) §10) — never a silent stale-key read. This also **closed a latent bug**: a
> host function (even a `volatile` one) previously leaked into an index expression, because the
> immutability gate was a purely syntactic walk that never saw host functions; now a non-immutable or
> unversioned host function in an index is `42P17`. **Generic functions (format v85,
> [builtin-registration.md](builtin-registration.md) §7 step 7b):** a function with a family,
> polymorphic or container slot or a result rule (§4.2.6) is recorded with each such slot, and its
> result, as its canonical spelling (`family:integer`, `anyarray`, `i64[]`, `same_as_input`) where
> a concrete slot records its type; a reopen matches the dependency against a registration whose
> name and slot spellings are the same.

jed already lets an index key or a partial-index predicate be an **immutable** expression
([indexes.md §1](indexes.md)), and pushes down `WHERE f(col) = $1` by **syntactic structural match**
against the stored key expression ([indexes.md §5.1](indexes.md)). So an immutable host function can
back `CREATE INDEX ON t(geo_hash(pt))` and get pushdown. This is the highest-value index connection —
it covers "index a derived value" without any opclass work.

**But the current persistence mechanism is unsound for host functions and must be extended.** jed
persists an index expression as **canonical SQL text** and *re-resolves* it on reopen
([indexes.md §6](indexes.md)). For a built-in that is fine (deterministic, versionless). For a host
function it is **not**: after reopen, the same text `geo_hash(pt)` can re-bind to a **different
implementation** (a different registered component, or a newer semantic version) — silently changing
the stored keys' meaning. The fix: **persist the resolved dependency alongside the text** —

```
function component id · exact signature · semantic version · result type
```

— and admit a host function into an index expression (or predicate) **only** when it is `immutable`
+ persistently-registered + version-pinned + deterministic under the file's declared portability
policy. On reopen, a **semantic-version mismatch** forces a rebuild (or degrades the index per §11),
never a silent stale-key read. (PostgreSQL likewise requires index-expression/predicate functions to
be `IMMUTABLE`; jed adds the cross-core version pin because it has no single reference implementation.)

### 8.2 Operator classes — unify support routines into the extension registry

For GIN/GiST acceleration of a host type, reuse the **existing opclass seam** ([gin.md §2](gin.md),
[gist.md §2](gist.md)) rather than attaching "index methods" to the type. Those AMs already separate
generic tree machinery (shared, opclass-agnostic) from a small set of type-specific routines
(`union`/`consistent`/`penalty`/`picksplit`/`same` for GiST; `extractValue`/`extractQuery`/
`consistent` for GIN). Unify those routines with the §7 extension registry as one more registered
component kind:

```
OpClass { identity, access_method, input_type_pattern, strategies (operator → strategy),
          support_routines, semantic_version, default_for_type }
```

There is **one default opclass per (type, access method)**. Host GiST also accepts additional
classes selected by name per key ([host-types.md §7.3](host-types.md)). An access method defines the
required *support roles*, and an opclass binds a type's routines + operator→strategy map to them.
The operators in that map are host operators (§4.2.2): an opclass names a `(symbol, left, right)`
binding, not a function.

Two firm boundaries:

- **Do not expose host-defined *access methods*.** Host opclasses for jed's **built-in** B-tree /
  GIN / GiST are enough. A host-defined *access method* would expose page layout, recovery, locking,
  cost, and the GiST tree-shape determinism contract — decline it (the container-kind decline of §3,
  applied to indexing).
- **Host GiST/GIN opclasses are the deepest determinism surface in the engine and are deferred**
  (Fork F5, §13). jed's GiST tree *shape* is a cross-core byte contract (operation-deterministic
  `penalty`/`picksplit`, [gist.md §3](gist.md)); a host opclass must honor it byte-for-byte across
  cores to stay untainted — the place a single-core host will most want to relax cross-core identity.
  Ship §8.1 (expression indexes) + Ordered-tier `compare` first; they meet most acceleration needs.

**Capability derivation applies here too** (§3.1): `array<T>`'s `array_ops` GIN is derived from `T`'s
term encoding + Equatable, not implemented per element — so a host element that supplies those gets
`geo_point[]` GIN for free, exactly as `int[]` does.

---

## 9. Cost — cooperative accounting, not a sandbox

A host function (and a host type's `compare` / codec / opclass routine) is **opaque to the meter** by
default — its code does not route through `Meter::charge`. The registration API must therefore carry a
cost contract, one of the [cost.md](cost.md) §6 designs, extended here from functions to type methods:

- **(a) Declared static weight** — a per-call constant (generalizes the live `cost` field in
  [../functions/catalog.toml](../functions/catalog.toml)). Charged once per call like `operator_eval`.
- **(b) Declared cost-as-fn-of-args** — a *pure, deterministic* function of argument values/sizes
  (the `decimal_work` / `value_compress` model), charged **up front and guarded before** the call.
  *Built for host functions (step 2a, Go):* units per argument payload byte (§4.2.4 *Size-scaled
  cost*).
- **(c) A deterministic `charge(n)` callback** — the host charges as it works, enabling a
  chunk-boundary **mid-call abort**. Must be deterministic and cross-core identical (no wall-clock,
  no allocation/iteration-order dependence). *Built (step 2a, Go):* `HostContext.Charge`, guarded at
  each charge, on every host kernel (§4.2.4).

**Type methods need this too:** a host `compare` inside a sort, or a host codec on a large value, or
an opclass routine deep in a tree descent (the hottest position of all), can dominate a query's cost.
A host type/function declaring **none** of (a)/(b)/(c) is admissible **only** on a handle with
`max_cost = 0` (unlimited) — explicitly **not** the untrusted-query surface (CLAUDE.md §13).

**What the cost contract is and is not.** It exists for **cross-core cost identity** (a wrapped core
and a native core must accrue the *same* cost for the same call — G2 on cost, §8) and **admission
policy**. It is **not a sandbox**: metering is *cooperative* — a hostile or buggy host callback can
ignore `charge` and loop forever before returning, and a declared static weight is an accounting
figure, not a CPU governor. This is consistent with CLAUDE.md §13's standing rule that **host code is
outside the built-in untrusted-query guarantee**: a real bound needs OS-level isolation or a trusted
cooperative callback, which jed does not provide. The cost contract makes host cost *honest and
cross-core-identical*, not *safe*.

---

## 10. Determinism — the host-extension ledger and containment

> **Status: design, not built.** No core has the cross-core declaration or the taint below: the
> registration API has no cross-core field (the recorded-only `WithCrossCore` was dropped,
> builtin-registration.md §3.8 item 3), and a host result flows like any value. Building it needs
> the declaration, the harness verification of §12 and the taint propagation together.

Host code is the ultimate nondeterminism risk, so it slots into the default-deny model of
[determinism.md](determinism.md) §1/§4/§9:

1. **Default-deny / tainted-by-default.** A host function or type is assumed **not**
   cross-core-deterministic unless declared so *and* verified by the harness (§12). An untainted host
   extension keeps G1–G3 like any built-in; a tainted one drops G2/G3 on its own results — a
   **class-A or class-I** member, ledgered.
2. **The host owns the ledger entry.** Built-in exceptions live in jed's
   [../conformance/determinism_exceptions.toml](../conformance/determinism_exceptions.toml); a host
   extension is a **host-owned** entry in the host's own extension ledger, stating the same fields.
   jed offers the containment *tooling*; it does not author the host's entry or decide its risk
   appetite.
3. **Containment is the safe default, not a mandate.** By default a tainted host value does not
   silently promote into jed's deterministic surface: jed propagates the weakest-guarantee taint and
   **fails closed and legibly** — declining to silently flow a tainted value into a `PRIMARY
   KEY`/index, an `ORDER BY … LIMIT` boundary, or a narrowing `CAST` that changes the row multiset —
   exactly the discipline floats follow ([determinism.md](determinism.md) §4). This protects **jed's
   own** cross-core guarantee over the rest of the database; it is **not** jed policing the host. A
   host that wants the relaxation (its non-cross-core type *as* a `PRIMARY KEY`, accepting that files
   using it are no longer cross-core-portable) may opt out for its own surface and own it (CLAUDE.md
   §13). A query that touches no host extension stays fully G1–G3.
4. **Single-core hosts are unaffected by G2.** Taint is about *cross-core* identity; a host extension
   that is merely G1 (reproducible on one binary) is fine for everything except multi-core
   distribution, which that host does not do.

---

## 11. Missing on reopen — the graded per-object verdict (not a whole-file brick)

A file using a host scalar type or a host-function-backed index depends on host code that a reopening
binary may not have registered. The previous draft's answer — a hard `XX002` that bricks the file —
is both too blunt and **inconsistent with jed's own** [compatibility.md](compatibility.md), which
already designs the right model: on open, compute a **graded, legible, per-object compatibility
verdict** from a **requirements manifest** carried in the file, and either interpret correctly,
degrade a *dependent object* to a reduced mode, or refuse **naming exactly what is missing** — never
silently misinterpret. (compatibility.md is itself an unratified proposal; its **first instance —
the collation version-skew verdict — has landed**, [collation.md §12/§14](collation.md), so the
pattern is proven. A host extension is another *registrant* into that same manifest, not a separate
mechanism.)

Graded, per object (blast radius contained to the dependent object, never the database):

- **An opaque, length-framed host-scalar *value* stays structurally readable and copyable** — you can
  `SELECT` the row, dump/copy the bytes, even `DELETE` it; you just cannot *interpret* the value
  without the codec.
- **An index whose codec/function/opclass is unavailable is never used for reads** — the planner
  ignores it; queries fall back to a correct heap scan.
- **A table whose indexes or constraints cannot be *maintained* becomes read-only** (writes that
  would need the missing routine are refused, reads continue).
- **A missing function behind an ordinary *expression* index does not brick unrelated tables** — only
  that index/table degrades.
- **A missing function behind `UNIQUE` or `EXCLUDE` must *never* be bypassed** — the constraint is
  load-bearing, so its table is read-only rather than accepting writes the constraint can't check.
- **A host type in the `PRIMARY KEY`** (its key bytes uninterpretable) may force the whole table into
  **read-only heap-scan** mode.
- **A re-established *different* semantic version** (§7) requires an explicit **rebuild/migration**,
  never a silent stale-key read. For an index that rebuild is `REINDEX` ([indexes.md](indexes.md)
  §10).

This dependency machinery is **not optional** once host code can appear in persisted types or index
expressions — and it need not wait for the full compatibility.md manifest: a **small per-object
dependency list** (the §7 component-identity tuples an object references) can land first and grow into
the general manifest.

---

## 12. Conformance — turn jed's own machinery outward

A host extension is "conformant" by the same means a core is: a corpus it passes and a byte-exact
round-trip it survives, except the *host* authors the cases. Extend §7/§8 of
[conformance.md](conformance.md) rather than inventing a new contract:

- **jed ships a host-extension conformance harness** — the same sqllogictest runner each core embeds,
  callable against a database with the host's types/functions registered.
- **The host authors a corpus** (`statement ok`, `query`, `statement error`) — and, for a **Keyable
  (indexable) type**, **byte fixtures** for the order-preserving key codec **and a test of the joint
  `compare`/`key` invariant** (§3.2) — testing that `sign(compare) == sign(memcmp(key))` and
  `compare == 0 iff key ==`, not merely that each round-trips. This is the check that catches the
  silent comparator/key-disagreement corruption jed cannot otherwise discover.
- **The extension is conformant iff it passes on *every core the host ships*** — byte-identical where
  it declared cross-core-determinism, tolerant-compare (the `X`/`R` tag) where it ledgered an
  exception. A single-core host runs it on one core; a multi-core host runs it on all, and *that* run
  discharges the G2/G3 obligation of §2.

jed provides the harness, the byte-fixture format, and containment as a safe default (§10); the host
provides the cases and (for multi-core) runs them everywhere, and may relax what it owns.

---

## 13. Open forks (for the maintainer)

> **Fork A is superseded** by [layout-classes.md](layout-classes.md) (decided 2026-12-06, §14
> item 8). The inlined arms are to be over layout classes, so the choice below between registry
> dispatch and inlining for built-in type methods does not arise. Kept as history.

**Fork A — how far the type-vtable dogfood goes.** The **function** side is no longer a fork —
registry-izing resolution + named-function evaluation is the recommendation outright (§5). The only
thing open is the **built-in type method-set**:
- **(recommended) Registry the variable-width built-ins + host types; inline the fixed-width
  built-ins.** Route `text`/`decimal`/`interval`/`bytea` through the registry **as the anti-rot
  move**: their `compare` already does real work (codepoint walk, limb compare), so the indirect
  call is *noise*, and now the extension path is the same path jed's own hottest non-integer types
  run on — exercised by the whole existing corpus, so it cannot bitrot. `int*`/`bool`/`uuid`/
  `timestamp`/`date` stay monomorphized (one-instruction comparators, where inlining is the whole
  game). This buys the full dogfood's "shared path can't rot" benefit **without** the fixed-width
  regression, and keeps the SQLite-footprint hot path.
- **Full type-vtable dogfood** (fixed-width included) is **benchmark-gated, not principled**: land the
  inlined version, measure the fixed-width regression under the registry, dogfood the rest only if in
  the noise.

**Fork B — cross-core stance for host scalar types.**
- **(recommended) Admit on a single core freely**: usable immediately on one core; the harness (§12)
  is *optional* and only meaningful when the host goes multi-core (matches "G2 only bites multi-core
  hosts", §2).
- **Gate behind the harness**: no host scalar type is blessed until its byte-fixture harness passes,
  even for a single-core host. Safer for the ecosystem, taxes the common single-core embedder.

**Fork F1 — host container *kinds*.** ✅ **Recommended: decline** (§3). The container axis stays
jed-owned; hosts get `Nominal` scalars + composites, and host-container-ish values ride an opaque host
scalar. Recorded here so the closed-`Apply` decision is explicit.

**Fork F5 — host GiST/GIN opclasses.** ✅ **Recommended: defer, define the seam now** (§8.2). Unify
the opclass registration model into the extension registry (one default per type/AM), but ship the
cheap index connections (§8.1 expression indexes + Ordered `compare`) first; decline host access
methods outright.

---

## 14. Delivery order

Front-load the wins that need **no** new machinery; defer the registry/opclass reshape (which the §5
code audit shows touches every dispatch site in every core). In dispatch terms (§5.1): the **function
seam** (step 3) precedes the **type-method catalog** (step 5), and each is an *added* registry arm,
never a removal of built-in arms — the full type-vtable dogfood (Fork A) is a later, benchmark-gated
cleanup, not a prerequisite. A suggested sequence:

1. **Rewrite this doc against current reality** ✅ (this revision) — ratify `TypeExpr`, component
   identity, and the capability vocabulary.
2. **Composite-as-key** (§4.1) ✅ **landed (all three cores + Ruby, byte-identical golden)** — the one
   derived, G2-free, indexable custom type; **independent of the host-code registry**, so it landed
   earliest, via the recursive `composite-field-slots` key ([encoding.md §2.15](encoding.md)). The lone
   remaining `0A000` key axis is an array-of-composite element.
3. **Runtime host scalar *functions* over existing types only** (§4.2), *no persisted use* — the
   function-registry injection seam + signature overloading + volatility/cross-core/cost, batch-of-one.
   ✅ **landed (all three cores)**: an `ExtensionRegistry` (since absorbed into the `Environment`, environment.md) a host builds and passes in
   `MemoryOptions`/`OpenOptions`, frozen for the handle and shared into every session (streaming
   included); a separate `HostFunc`/`hostFunc` resolved node reached **by id** through the registry
   alongside the untouched built-in dispatch; built-ins win an exact-signature collision (and, since the
   argument-coercion pass, a tied coercion — arg-coercion.md §4.2); `cost`
   (design (a) static weight) charged per call + guarded against the ceiling; wrong-typed kernel
   results caught (`22000`), and integer results outside the declared width (`22003`); `42723` for a duplicate registration. **Since landed:** the
   vectorized/batched kernel ABI (§4.2.1). **Deferred to later slices**: non-strict host functions, host
   functions over container args, and the cross-core declaration and its taint (§10, not built; the
   recorded-only field was dropped). `volatility` is acted on since: an immutable host call folds
   and a non-volatile one is a plan-time constant (§4.2).
4. **Versioned functions + resolved-dependency persistence** for expression/partial indexes
   (§7/§8.1) ✅ **landed (all three cores, `format_version` 31)** — the soundness fix that lets an
   immutable host function back a persisted index. **Model B** (§7): the registry gains
   `component_id` + `semantic_version` (no SQL DDL); the index catalog persists a per-index
   host-function dependency list; the per-statement re-resolution re-checks it (read → skip index /
   heap scan; write → `XX002`/`42883`, read-only). Also closed the latent volatile-host-function leak
   (`42P17`). Reused `XX002` for the reopen verdict (the minimal per-object §11 verdict for indexes;
   the full compatibility.md manifest stays step 5).
   - **4b. Host functions in `DEFAULT` / `CHECK`** (§7.1) ✅ **landed (all three cores).** A `CHECK`
     persists a per-check dependency list (`format_version` 35) and refuses writes on mismatch; a
     `DEFAULT` persists nothing and resolves lazily. Generated columns are out of scope: jed has none.
   - **4c. Host operators** (§4.2.2) ✅ **landed (all three cores)** with step 5, as specified in
     [host-types.md §6](host-types.md): `register_operator` binds an existing binary symbol to a
     registered host function; resolution tries the built-in operators first. No format change.
5. **Host scalar *types*** ✅ **landed (all three cores, `format_version` 67)** —
   [host-types.md](host-types.md) is the contract. It collapses steps 5 and 6: a host value is its
   canonical body, equal and ordered by its bytes, so every host type is Storable, Equatable,
   Ordered and Keyable at once (type code 25 through v73, a type directory entry from v74; a `bytea`
   for every byte rule), with arrays,
   composites and domains over it, registered casts, and the per-object reopen verdict (§11).
6. **Keyable** host scalar types — subsumed by step 5 (bytes order). A host *comparator* for a type
   whose order cannot be its bytes is a follow-on ([host-types.md §12](host-types.md)).
7. **Host GiST opclasses** ✅ **landed (all three cores)** — [host-types.md §7](host-types.md):
   leaf key, union and consistent over jed's own tree, with the opclass name accepted in
   `CREATE INDEX`. The worked example is PostgreSQL's `inet`/`cidr` with `inet_ops`, shipped with each
   core and exercised by the corpus (`# load-extension: inet`). Host GIN opclasses are a follow-on.
8. **Non-default opclass SQL syntax** + richer migration/rebuild tooling.

---

## 15. What ratification changes (downstream edits)

When a section here is ratified, update **in the same change** (mirrors [determinism.md](determinism.md) §10):

- **[CLAUDE.md](../../CLAUDE.md)** — §2 (the §2.1 host-function pivot already anticipates this), §8
  (host extensions as a host-owned divergence surface), §13 (host code metered-or-`max_cost = 0`, and
  cost-is-not-a-sandbox). Add a pointer to this doc.
- **[TODO.md](../../TODO.md)** — the host-extension items point here; add the §14 slices (composite-as-key,
  the host-function injection seam, resolved-dependency index persistence, host scalar types tiered
  per §4.3, host opclasses).
- **[api.md](api.md)** — the `Environment` open/create option carrying host functions (§7, §10/§12), the **`component_id` /
  `semantic_version`** builder fields + the index-backing behavior (§14 step 4, ✅ done); the host-type
  DDL surface is **not applicable** under Model B (§7 — registration is registry-only, no
  `CREATE FUNCTION … LANGUAGE HOST` / `CREATE TYPE … AS HOST`).
- **[../fileformat/format.md](../fileformat/format.md)** — the per-index **host-function dependency
  list** (`index_flags` bit2 + the dep tuple) at **`format_version 31`** (✅ done, §14 step 4); the
  per-check dependency list (`check_flags` bit0) at **`format_version 35`** (✅ done, §7.1 — step 4b);
  the `type_code = 25` host-type catalog + opaque-framed body came at `format_version` 67 (§14 step
  5), and the per-file type directory replaced code 25 at v74 ([host-types.md §8](host-types.md)).
- **[functions.md](functions.md)** — when §4.2.2 lands: the host-operator step after built-in
  operator resolution, and the overloadable symbol set (shared data beside the catalog's operators,
  CLAUDE.md §5). **[api.md](api.md)** gains `register_operator` beside `register_function`.
- **[../functions/catalog.toml](../functions/catalog.toml)** — confirm the runtime function registry
  reuses the entry shape; the `cost` field is already live.
- **[../errors/registry.toml](../errors/registry.toml)** — `42723` duplicate_function (identical
  signature only); reuse `XX002` (already registered by collation, [collation.md](collation.md)) for
  the graded reopen refusal; `0A000` for not-yet-keyable rungs; `22P02` for host text-in failures.
- **[compatibility.md](compatibility.md)** — register host code as a manifest capability kind (`host`,
  already sketched there §6) and the per-object graded verdict (§11 here).
- **[indexes.md](indexes.md)** — the resolved-dependency persistence for expression/partial index keys
  (§8.1).
- **[conformance.md](conformance.md)** — the host-extension harness (§12), the `X` render tag, the
  compare/key invariant fixture.
- **[determinism.md](determinism.md)** — host extensions as host-owned ledger entries under the same
  default-deny/containment model (§10 here).
- **[gin.md](gin.md) / [gist.md](gist.md)** — the opclass routines as a registered component kind (§8.2).
- **[README.md](README.md)** — keep this doc in the index.

---

## 16. Status summary

| Section | Subject | Status |
|---|---|---|
| §1 | Catalog frame — jed already has the method-set, inlined | **proposed** (restates existing structure) |
| §2 | Determinism-ownership is the line that moves | **proposed** (the governing principle) |
| §3 | The `TypeExpr` model + the capability ladder + the closed container axis | **proposed** (composite arm is **landed**) |
| §4.1 | Composite types (derived codec, G2 free, self-describing) | **landed as a type**; composite-**as-key** **landed** (§14 step 2, `composite-field-slots` [encoding.md §2.15](encoding.md); array-of-composite element the lone remaining `0A000`) |
| §4.2 | Host scalar functions (registry, signature overloads, vectorized, cost, volatility) | **landed** (all 3 cores): registry + resolve + eval seam, exact-signature overloading, cost charged/gated, strict, wrong-type-caught, 42723 (§14 step 3); **plus** `component_id`/`semantic_version` + index-backing (§14 step 4); **plus** the batched column-in/column-out kernel ABI (§4.2.1), batched at the buffered projection, the streaming primary-key scan (projection + `WHERE`), and the streaming sort/spool emission; **plus** non-strict calls (§4.2.4) and family, polymorphic and array/range slots with result rules (§4.2.6). Composite, enum and domain fixed slots, cross-core *taint enforcement*, and batching at the remaining sites still deferred |
| §4.2.2 | Host operators — overloads of existing binary symbols and new (generic) symbols, bound to host functions | **landed** (all 3 cores, §14 step 4c; [host-types.md §6](host-types.md)) |
| §4.3 | Host scalar types (Storable→Indexed ladder, `type_code 25`, opaque) | **landed** in the byte-order form of [host-types.md](host-types.md) (all 3 cores, `format_version` 67; a type directory entry from v74); a host comparator is a follow-on |
| §5 | Dispatch — registry the many, inline the few (§5.1 splits the **seam** from the **dogfood**; function seam first) | **built** for built-in scalar functions + aggregates *and* the **host function injection seam** (§14 step 3, all 3 cores): a host kernel is reached by id through the frozen registry alongside the inlined built-in arms. Type-vtable depth (Fork A) + the type-method seam (step 5) **proposed** |
| §6 | Persisted host-type catalog + on-disk representation (`type_code 25`) | **landed** at `format_version` 67 as an inline per-use identity (name, component, version — [host-types.md §8](host-types.md)), not a separate catalog; from v74 a per-file type directory (catalog group 10) that each use references by index |
| §7 | Registration — **Model B (registry-only, no SQL DDL)**, superseded by [builtin-registration.md](builtin-registration.md) D12 (decided 2026-12-09, not built: definitions in SQL, Model B kept as the preloaded tier); lean `component_id` + `semantic_version` | **landed for functions** (§14 step 4, all 3 cores); §7.1 host functions in `DEFAULT`/`CHECK` **landed** (step 4b, all 3 cores, `format_version 35`); the full 5-field tuple + host-type catalog **proposed** |
| §8 | The index connection — expression indexes (resolved-dependency persistence) + opclass registry | **§8.1 landed** (all 3 cores, `format_version 31`, §14 step 4); §8.2 **host GiST opclasses landed** (all 3 cores, [host-types.md §7](host-types.md)); host GIN opclasses **proposed** |
| §9 | Cost — cooperative accounting + admission, **not** a sandbox | **proposed** (adopts [cost.md](cost.md) §6) |
| §10 | Determinism ledger + containment for host code | **proposed** (extends [determinism.md](determinism.md)) |
| §11 | Graded per-object missing-on-reopen verdict | **landed for host types** ([host-types.md §9](host-types.md): per column/table `XX002`, index unused, integrity skip `missing_host_type`); **index-only form landed** (§14 step 4: a host-dep index is skipped for reads / refused for writes on a mismatch, `XX002`/`42883`); the *general* per-object manifest **proposed** (collation instance also **landed**) |
| §12 | Conformance — host-authored corpus + byte fixtures + the compare/key invariant | **proposed** |
| §13 | Open forks (type-vtable depth; cross-core stance; host container kinds; host opclasses) | Fork A **superseded** by [layout-classes.md](layout-classes.md) (decided 2026-12-06); the rest **unresolved** — maintainer's call (F1/F5 recommendations given) |
| §14 | Delivery order | **proposed** (steps 1–7 **landed**, 6 subsumed by 5; step 8 next) |
