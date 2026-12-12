# Built-ins as registrations — one registry for jed's and a host's types, functions and casts

> **Status: decided (2026-12-09); steps 0, 1a, 1b, 2a, 2b, 3a, 3b and 3c and §3.4 item 8 built (2026-12-09),
> the rest not built; D12 (kernels in the environment, definitions in SQL) was decided 2026-12-09
> and adds steps D12a and D12b after 3c; D12a (the kernel registry, `CREATE` / `DROP` / `ALTER
> FUNCTION … LANGUAGE internal`, format v76) and D12b (`CREATE` / `DROP OPERATOR`, `AGGREGATE` and
> `CAST`, format v77) are built (2026-12-09); step 4's §3.4 items 2 and 3 (prefix operators;
> aggregate extras, format v78), items 1 and 5 (host set-returning functions and `RETURNS
> SETOF` / `RETURNS TABLE` definitions, format v79; host window functions and `WINDOW`
> definitions, format v80) and item 4 (ordered-set and hypothetical-set aggregates and
> ordered-set `CREATE AGGREGATE`, format v81) are built (2026-12-09); step 5a (§3.5 items 2–5 and D9's one
> resolution algorithm, no format change) is built (2026-12-09); step 5b (§3.6 items 1–3:
> built-in types through `RegisterType`, named type codecs, no format change) is built
> (2026-12-09); retiring the non-role `scalarType` members (§3.6 item 5) moves after step 6 (§7);
> step 6a (the catalog rows as the registry's reserved tier, no format change) is built
> (2026-12-09), with D1's host-component order decided as an extension-level identity (§8 item
> 10) and built (2026-12-10); step 6b (every dedicated resolver's names registered with a
> provisional resolver hook, no format change) is built (2026-12-10), the hooks retiring in 6c (§8
> item 11); step 6c is planned (§7), and its item 1 (a) (the scalar function rows name engine
> kernels, no format change) is built (2026-12-10), and item 1 (b) (the operator rows name engine
> kernels, no format change) is built (2026-12-10); item 1 (c) for the window rows (no format
> change; the set-returning rows are all hooked) is built (2026-12-10), and item 1 (c) for the
> aggregate rows and the hand-resolved aggregates (one aggregate kernel per row or PostgreSQL
> aggregate over the engine's state, §8 item 12 (a); no format change) is built (2026-12-10); item 2 (the host registry indexed by name and symbol, no format
> change) is built (2026-12-10); item 3's engine aggregate registrations (`NewEngineKernelAggregate`,
> the plain aggregate kernels offered, no format change) are built (2026-12-10), and so is its SQL
> spelling `CREATE AGGREGATE f(t) (KERNEL = 'k')` (§8 item 12 (a), format v82; 2026-12-10); item 3's function registrations
> (generated `RegisterFunction` calls naming the row kernels, shared reserved entries, a family slot
> meeting a kernel contract, the every-row cross-check, and the switch of scalar function calls to
> the host matcher with the catalog function path deleted, the scalar function kernels offered;
> no format change) are built (2026-12-10); its operator registrations, the operator matcher, the
> every-row operator cross-check and the switch of every built-in operator to the matcher (§8 item
> 18 as decided; the operator kernels offered), host aggregates taking family slots, item 3's
> aggregate registrations, the aggregate matcher and the aggregate switch (§8 item 20 decided (a),
> the catalog aggregate path deleted), the operator matcher's memo and host operators ranked with
> the reserved ones by D1 are built (2026-12-10, all cores); §8 item 19 (integer and `decimal` → float implicit, as
> PostgreSQL; interval scaling as PostgreSQL's single `interval * float8`) is built (2026-12-10,
> all cores); item 4 (the class A hooks retire) is built in every core, the `FROM` hooks through
> set-returning registrations included (2026-12-11; §7 step 6c item 4 lists the hooks retired and
> those kept); item 5 (the non-role `scalarType` members retire, no format change) is built in every
> core for `uuid`, `bytea`, `json`, `jsonb`, `jsonpath`, `time`, `interval`, `date`, `timestamp`
> and `timestamptz` (2026-12-11; §7 step 6c item 5 inventories each member's uses and what replaced them), so it is
> complete in every core, whose only `scalarType` members are the nine role types' and four class carriers; in every core a range's
> element is a type, not a scalar (2026-12-11); item 6 (the 5b exceptions revisited) is decided
> (2026-12-11: every missing cast `42846` (6a), the non-role family binding dissolved (6b), a host
> input with a typmod and with the session (6c), the float, decimal, interval and jsonb classes
> opened to hosts (6d)); 6a–6d are built in every core (6d format v83; 2026-12-11); step 7 (persistence) is planned as sub-steps 7a–7g (§7, 2026-12-11; 7g deferred, decided 2026-12-11, §8 item 21), and 7a (format v84) is built in every core (2026-12-11; the sim's `host_persisted` knob is on in `ddl-churn`), and 7b (format v85) and 7c (format v86) are built in every core (2026-12-11; the sim's `host_persisted_generic` and `host_int_gist` knobs are on in `ddl-churn`), and 7d (format v87) and 7e (format v88) are built in every core (2026-12-11; the sim's `host_gist_exclude` and `host_gin` knobs are on in `ddl-churn`), and 7f (format v89) is built in every core (2026-12-11), so step 7 is complete in every core apart from the deferred 7g.** An audit (§1) and a design (§2–§6). Every decision of §4 was reviewed and decided on
> 2026-12-09; most were refined or revised from the first proposal. §7 step 0 (the consistency
> fixes), step 1a (declared `traps` and `preserves_equality`, D7's fold rule), step 1b (discard
> safety, estimator facts, commutator and negator), step 2a (the kernel context, non-strict
> registration, size-scaled cost), step 2b (the engine-kernel catalog), step 3a (family,
> polymorphic and container slots, result rules), step 3b (named parameters, defaults, `VARIADIC`,
> literals into container slots), step 3c (typed kernels, prepare hooks, `VARIADIC "any"`) and step 4's items 8 (generic operator lexing, D11), 1 (set-returning functions, Go), 4 (ordered-set
> aggregates, Go) and 5 (window functions, Go) are built;
> nothing else is. The contract docs describe what the
> cores do today; §7's steps change them, each in the same change as its code.
>
> The goal, set by the maintainer: the only difference between a built-in and a host-provided
> type, function, operator, aggregate or cast is that the built-in one is registered automatically.
> Ideally, building an environment calls one internal `register built-ins` routine, and that routine
> only calls the public registration functions a host calls. Bootstrapping may force a few
> exceptions; the design names each one (§5) and tries to keep the list short. Arrays, ranges and
> composites keep their engine machinery, but an array or range of a host type must behave as one
> of a built-in type.
>
> This extends [layout-classes.md](layout-classes.md), whose goal covers scalar types only and
> which keeps jed's functions, operators and casts as engine intrinsics (its §11, §12). Its rule
> carries over unchanged: **symmetry is reached by the public API gaining capability, never by
> built-ins losing speed or function.** The perf bar is layout-classes' too: no large losses,
> incidental ones may be fixed later.

## 1. What the audit found

A read-only audit of the three cores (2026-12-09, master `0a4f06dcd`; Go in depth, Rust and TS
spot-checked and matching unless noted) compared what jed's own registrations get with what the
public API (`EnvironmentBuilder.Register*` in Go, the Rust and TS builders) can express. Six
findings shape the design; the full inventory is §3.

**1. Built-ins are not registrations today, even the preloaded types.** The preloaded types of
layout-classes §13.2 are process-global entries with constant ids 1–19, interned at package
initialization (`host_type.go` `preloadedEntry`, `init`). They never pass through `RegisterType`,
and every lookup checks them first (`hostTypeNamed` → `preloadedNamed`). The preloaded cast
entries are casts.toml rows with a context and no function (`cast_registry.go`). jed's functions
and operators are codegen'd catalog rows plus about sixty names that a dedicated resolver types by
hand (`resolveFuncCallDispatch`, `srf.go`, `aggregate_resolve.go`). Host-types.md §2.2's "entered
by the engine through this section's path" overstates what the code does.

**2. The public API can express a fraction of what a built-in is.** A host function is a name,
exact scalar argument types, one result type, a volatility, a static cost and an identity; its
kernel receives its arguments and nothing else (`extension.go:60`, `:171`). A built-in is also:
a family or polymorphic slot (26 catalog names), a result computed from its arguments, a NULL
class other than strict (28 names), named parameters, defaults and `VARIADIC` (9 names), planner
facts (`traps`, `preserves_equality`), a kernel that reads the meter, the memory accounts, the
session and the entropy and clock seam, and whole kinds a host cannot register at all:
set-returning functions, window functions, ordered-set and hypothetical-set aggregates, prefix
operators and the comparison operators.

**3. The guarantee "a host registration never changes what an existing statement means" rests on
origin.** Built-in exact matches are tried first, built-in rows decide a call with unknown
arguments, a built-in wins a coercion-pass tie, built-in operators resolve before host ones, a host
implicit cast is a last-step fallback at cost 10, an implicit cast between two built-in types is
`0A000`, and a casts.toml pair is `42710`. Each rule names the built-in/host distinction. Under one
registry, the guarantee needs another basis: the order of components (§4 D1). It is partial already: a host `sqrt(i32)`
beats `sqrt(decimal)` for an `i32` argument (arg-coercion.md §4.2).

**4. Several rules treat a host registration worse than the same declaration would justify, and
one treats it better.** A non-volatile host call is never a plan-time constant
(`access_path.go:2378`, its comment stale), so `inet_col = $1::cidr` gets no index bound (fixed in
step 0 for GIN and GiST operands; the B-tree half is §8 item 5). A host
call is never safe to discard (`batch.go:1385`), so it never runs in the columnar lanes. A host
text result derives no collation, because collation is looked up by catalog *name*
(`resolve.go:5166`; fixed in step 0). A host's declared cost is invisible to the estimator and to conjunct order
(`estimator.go:1697`). The other way: an immutable host call folds even when it may raise
(`fold.go:195`), while a built-in folds only when the catalog says `traps = false` (`fold.go:229`).
Folding is cost-observable, so registering a built-in as a plain immutable host function would
change existing costs (D7 takes that change on purpose).

**5. Some host registrations are accepted and can never be called.** A host function with a
built-in's exact signature is documented as dead (`environment.go:149`), but so, undocumented, is
any host overload under a name a dedicated resolver owns: `lower(host_type)` reaches
`resolveLowerUpper`, which returns `42883`. The same holds for a host function named after a
built-in aggregate or window function. Operators reject the equivalent case (`42723`), casts too
(`42710`): three rules for one situation. (Fixed in step 0: the resolver-owned overloads are
reachable and the other-kind names are `42723`.)

**6. Persistence already separates the two, and mostly harmlessly.** A persisted expression
(`DEFAULT`, `CHECK`, generated column, view, index key, partial predicate) is SQL text resolved
again on use. A host function in an index or `CHECK` also records a dependency (component id,
version; format v31/v35); a built-in records nothing and is versioned by `format_version`. A host
function, operator or registered cast is `0A000` in a generated column or a domain's `CHECK` or
`DEFAULT` (`generated.go:254`, `domain_ddl.go:100`), even a registered cast between two built-in
types (`boolean → decimal`). A directory entry with the reserved empty component resolves only
against the preloaded set (`type_directory.go:582`), and a host cannot register under it, so
layout-classes §14 item 13's promise (a type moves between preloaded and registered without
changing how a file spells it) does not yet hold.

## 2. The model

**One registry per environment, seeded first.** `NewEnvironmentBuilder` starts by calling
`registerBuiltins(builder)`, which registers every jed type, cast, function, operator and aggregate
through the same `Register*` calls a host uses, in a fixed order, before the host's first call.
The environment stays immutable and shared (environment.md §3); open and create keep taking a built
environment. The places that run with no environment today (a nil environment, the cast lookup's
fallback, a directory load with no registry) take the one process-wide built-in environment, built
once by the same routine.

**Component order is the precedence, not origin.** Every rule of §1 finding 3 is restated in
terms of *earlier* and *later* components (§4 D1): a component's place is its first registration,
and `registerBuiltins`, the reserved component, registers first. Candidates of every component
are scored together and the cheapest wins; a tie goes to the earliest component; a call with
unknown arguments is decided by the earliest component that has a candidate; an identical
signature registered later is `42723` (functions, operators and aggregates alike), a later cast
over a pair that has one is `42710`, and a cast is registered only by the component that owns its
source or target type. So today's guarantee — a host registration does not capture a call that
resolves without it, except by a strictly cheaper match (§1 finding 3) — holds exactly as far as
it holds today, with no notion of origin, and holds between two host components too.

**Kernels: a callback or a named engine kernel, for any registrant.** A registration names its
kernel in one of two ways. A **callback** is code the registrant supplies, as a host's is today.
An **engine kernel** is code compiled into the core, named from a public catalog
(`Intrinsic("int64_add")`, `Intrinsic("text_lower")`, the regex matcher). Either registrant may use
either: `registerBuiltins` registers `+ (i32, i32)` with `int32_add`, and a host registers
`+ (money, money)` for its `int64`-class `money` with `int64_add` and gets the same inlined
addition. The engine binds an engine kernel exactly as it binds a catalog row today — an inlined
arm or a dedicated node kind — so nothing pays the callback path that does not choose it, and
plan-time binding of callbacks stays layout-classes §14 item 2's open question.

Each engine kernel declares the **contract** its compiled code assumes: the layout classes of its
arguments and result (`int64_add`: two values of class `int16`, `int32` or `int64`, widened
exactly, and an `int64`-class result — PostgreSQL's `int28pl` is `int8` arithmetic on an `int2`
argument, §8 item 14), or, for a
kernel that relies on a value invariant no class guarantees, the specific types whose values
satisfy it (`text_lower` reads valid UTF-8, so it takes `text` and the types whose input guarantees
it). A registration whose types do not meet its kernel's contract is `22023` at registration. The
check is not a security boundary — a callback already runs arbitrary host code (CLAUDE.md §13) —
it turns what would otherwise be a wrong result or a panic inside the engine (integer code reading
a byte string) into an error where the mistake is made. A result is checked against its declared
type as any value of that type is (the class's range, the type's own apply step), so `int64_add`
over a narrower host type still raises that type's out-of-range error. The kernel catalog is shared
data (`spec/functions/kernels.toml`, codegen'd per core like catalog.toml), so every core accepts
the same names with the same contracts and the same declared facts (§4 D2, D3).

**Properties are declared, not inferred from origin.** Every fact the planner, the meter, the
estimator or the persistence layer reads about a built-in becomes a registration field with a
conservative default, and every rule reads the field (§3.3). A host may declare the same facts;
when it declares them falsely, it owns the consequence, as CLAUDE.md §13 already says of host
extensions. A registration naming an engine kernel takes the kernel's facts from the kernel
catalog, and a stronger claim is rejected, so for those jed vouches (§4 D2).

**catalog.toml stays the source of jed's registrations.** The data-over-code rule (CLAUDE.md §5)
holds: per-core codegen turns catalog.toml, casts.toml and scalars.toml into the body of
`registerBuiltins` — a list of `Register*` calls naming engine kernels — instead of into lookup
tables the resolver reads. A dedicated resolver retires when the signature language (§3.1) can
state its function; until then its names are registered with a **resolver hook**, an engine
kernel that types the call itself (§3.1 item 7), so even those names are registry entries.

## 3. What the public API must gain

Each item lists what it closes and its size (S, M, L). None needs a format change unless it says
so.

### 3.1 Signatures

1. **Family slots.** A slot that admits every member of a scalars.toml family at no conversion
   cost (`integer`, `text`, `float`), as a catalog row's does. Today a host slot is one exact
   type and widening has a cost (arg-coercion.md §4.2). M. *Built (step 3a;
   [extensibility.md §4.2.6](extensibility.md)):* a slot spelled `family:integer` admits every
   member at 0 and is scored with the built-in rows as a row's family slot is; the kernel receives
   the argument as its own type; a one-member family is that type's exact slot; an unknown family is
   `42704`.
2. **Polymorphic slots and result rules.** `anyelement`, `anyarray`, `anycompatible`,
   `anycompatiblearray`, `anyrange`, `anyenum`, with PostgreSQL's binding rule, and result rules:
   a fixed type, *same as argument n*, *array of*, *element of*, *promoted over the arguments*
   (`gcd`, the arithmetic). Container argument types (arrays, ranges, composites, enums, domains)
   as fixed slots too (extensibility.md §16 defers them). Gates about 60% of the dedicated
   resolvers. L. *Built (step 3a; [extensibility.md §4.2.6](extensibility.md)), except the
   composite, enum and domain fixed slots (§8 item 6):* the six pseudo-types with PostgreSQL's
   binding (the anyelement family exactly — an inconsistent binding leaves no candidate, `42883`;
   the anycompatible family to a common type), an unknown argument adopting the bound type (all
   unknown: `42804`, or `text` for anycompatible), and a tie among host candidates going to the one
   with more exactly-typed arguments. Result rules in catalog.toml's vocabulary: a fixed type
   (arrays and ranges included), `promoted`, `same_as_input[:N]` and the polymorphic results
   (*array of* is `anyarray`, *element of* `anyelement` over an `anyarray` argument); a rule the
   slots cannot decide is `42P13` at registration, as PostgreSQL's `CREATE FUNCTION` rejects it.
   Fixed array (`T[]`) and range slots; an array whose elements widen implicitly fills an array slot.
   The kernel's result is checked against the type the rule decided for the call. A generic
   function cannot yet back an index or `CHECK` (`0A000`, §3.7). `anyenumarray` and
   `array_of_input` are not spelled (`anyarray` over an `anyenum` argument is the former).

   **What the vocabulary now states** among the dedicated resolvers of §1: as signatures *and*
   callback kernels — the array functions (`array_append`, `array_prepend`, `array_cat`,
   `array_remove`, `array_replace`, `array_position`, `array_positions`, `array_length`,
   `array_lower`, `array_upper`, `array_ndims`, `array_dims`, `cardinality`, `array_to_string`,
   `string_to_array`), the range functions (`lower`, `upper`, `isempty`, `lower_inc`, `upper_inc`,
   `lower_inf`, `upper_inf`, `range_merge` and the range operators' functions), the range
   constructors (a fixed range result over concrete or family bound slots), `gcd`, `lcm`, `mod`,
   `div` and both `width_bucket` forms; as signatures whose kernel needs the argument's static type
   (step 3c's typed kernels) — `enum_first`, `enum_last`, `enum_range` (a NULL argument carries only
   its enum type), `to_json`, `to_jsonb`, `array_to_json`, `row_to_json` (a composite's field
   names). Still beyond it: `VARIADIC` (`concat`, `format`, `json_build_*`), named parameters and
   defaults (`make_interval`, `make_timestamp`, `jsonb_set`, `jsonb_insert`, the jsonpath
   functions), prepare hooks (the `regexp_*` family, jsonpath compilation) — step 3b and 3c — and
   the grammar forms and other kinds (`grouping`, `merge_action`, set-returning functions). None
   migrates in step 3a; step 6 moves them. Step 3b's additions are item 4's.
3. **NULL handling.** A non-strict flag (the catalog's `null = none`, `detects`, `kleene`,
   `null_safe`): the kernel then sees NULL arguments. S. *Built (step 2a):*
   `HostFunction.WithStrict(false)`; a row or batch kernel receives the NULL value, a lane kernel
   its class's zero and the lane's NULL mask; a registered cast and a host aggregate's step stay
   strict (extensibility.md §4.2, §4.2.4).
4. **Named parameters, defaults and `VARIADIC`** (`make_interval`, `jsonb_set`, `concat`,
   `format`). S–M; `VARIADIC "any"` needs item 2. *Built (step 3b;
   [extensibility.md §4.2.7](extensibility.md)):* `WithParamNames`, `WithDefaults` (constants for
   the trailing parameters) and `WithVariadic` (the last parameter an array slot: `T[]`, `anyarray`,
   `anycompatiblearray`), validated as PostgreSQL's `CREATE FUNCTION` validates them (`42P13`; a
   default of another type `42804`, of a family or polymorphic parameter `0A000`). A call is matched
   by PostgreSQL's `FuncnameGetCandidates`: each function becomes a call form — its slots in call
   order, a spread variadic parameter as copies of its element slot, the omitted parameters left to
   their defaults — scored with the built-in rows by the coercion pass under D1 exactly as plain host
   functions are; two forms alike are ambiguous (`42725`), a declared-order form masking a variadic
   spread. Named notation follows PostgreSQL's errors (`42601` for a repeated name or a positional
   argument after a named one, `42883` for no candidate, with jed's *has no parameter named*
   message), and reaches no variadic function. The kernel receives its parameters in declared order,
   a spread as one array of the bound element type; a call costs what its fully positional
   (`VARIADIC ARRAY[…]`) twin costs. **Choices:** a default is a constant `Value`, not an expression
   (a host registration is code: an expression would be computed once anyway, and a constant cannot
   read the session); `VARIADIC "any"` moved to 3c — a kernel could not tell an `i16` from an
   `i64`, nor a spread from a `VARIADIC` array, without step 3c's typed kernels; the `VARIADIC` keyword reaches a variadic function only (`42883` otherwise, jed's existing rule for
   its built-ins, where PostgreSQL ignores the keyword on a non-variadic function).

   **What 3a and 3b now state** among the dedicated resolvers, beyond item 2's list: `make_interval`
   (seven named parameters defaulting to 0), `make_timestamp`, `make_timestamptz` (two overloads),
   `make_date` and `make_time` (named, no defaults) — with PostgreSQL's exact `i32` slots, since a
   family slot takes no default (the built-in rows' integer family is wider than PostgreSQL's
   `int4`); `jsonb_set`, `jsonb_set_lax` and `jsonb_insert` (named, a `boolean` or `text` constant
   default, the `text[]` path adapting a bare literal by item 5); `json_object` and `jsonb_object`
   (`text[]` slots adapting a literal); the jsonpath query functions as signatures (named, `vars
   jsonb DEFAULT '{}'`, `silent boolean DEFAULT false`), their resolve-time path compilation being a
   prepare hook (3c). Still beyond it: the `VARIADIC "any"` functions (`concat`, `concat_ws`,
   `format`, `num_nulls`, `num_nonnulls`, `json[b]_build_array`, `json[b]_build_object`) and the
   typed kernels of item 2's list — step 3c. None migrates in step 3b; step 6 moves them.

   `VARIADIC "any"` is *built (step 3c, Go; [extensibility.md §4.2.8](extensibility.md))*: an `"any"`
   slot takes an argument of any type as it is (a bare literal or `NULL` as `text`, an untyped
   parameter `42P18`); a `VARIADIC "any"` last parameter passes each spread argument as its own
   kernel argument of its own type, at least one (`42883` otherwise, PostgreSQL's rule; a zero-argument
   form is its own overload, as `format(text)` is), or with the keyword one array argument that must
   be an array (`42804`), the kernel reading `Variadic()` (`get_fn_expr_variadic`). A non-variadic
   `"any"` slot is allowed.

   **What 3c now states**, with 3a and 3b, among the dedicated resolvers: `concat`, `concat_ws`,
   `format` (with a `format(text)` overload), `num_nulls`, `num_nonnulls`, `json_build_array`,
   `jsonb_build_array`, `json_build_object` and `jsonb_build_object` (`VARIADIC "any"`, their
   kernels rendering or converting by each argument's type); item 2's typed-kernel list —
   `enum_first`, `enum_last`, `enum_range` (an enum's labels), `to_json`, `to_jsonb`,
   `array_to_json`, `row_to_json` (a composite's field names); and with prepare hooks the
   `regexp_*` family and `~`/`~*` (a constant pattern compiled once) and the jsonpath query
   functions (a constant path compiled once). Two rules differ from what the built-ins do today and
   are step 6's to settle as each moves: a hook raises a bad constant where execution first reaches
   the call (the built-in regular expressions raise at resolve, regex.md §5), and a bare string
   literal in an `"any"` slot is `text` (PostgreSQL's `unknown`), as jed's own `concat` already
   reads it. None migrates in step 3c; step 6 moves them. *Settled in step 6b (§7):* the `regexp_*`
   functions raise a bad constant pattern at first evaluation now; the regex operators keep
   resolve-time raising; the `"any"` names already read a literal as `text`.
5. **Adapting literals into non-scalar slots** (a bare `'{a,b}'` as `text[]`, a jsonpath literal
   compiled at resolve). Follows from item 2 plus a resolve-time hook (§3.2 item 4). M. *Built (step
   3b; [extensibility.md §4.2.7](extensibility.md)), the jsonpath compilation excepted:* a bare
   string literal no candidate takes as `text` is read by an array or range slot's input in the
   bare-string-literal retry, as PostgreSQL coerces an unknown literal (`'{1,2}'` into `i64[]`,
   `'[1,5)'` into `int8range`, `VARIADIC '{4,5}'`); a polymorphic container slot leaves it
   undetermined (`42804`), as in PostgreSQL. Compiling a jsonpath literal once at resolve is the
   prepare hook of §3.2 item 4 (step 3c); as a value, a bare literal already adapts to a `jsonpath`
   scalar slot.
6. **Grammar forms stay grammar** (`EXTRACT`, `merge_action()`, `GROUPING`, the SQL/JSON
   constructors, `IS JSON`), but those that PostgreSQL resolves as ordinary overloadable calls
   become calls: `EXTRACT(f FROM x)` → `extract(text, T)`, as `AT TIME ZONE` already desugars to
   `timezone()`. S each.
7. **Resolver hooks.** An engine kernel that receives the call's argument types and returns a
   resolved signature or a decline — the escape hatch for a name the signature language cannot
   state yet. Like every engine kernel it is public and named (a host may register its own
   function with `date_trunc`'s typing), but the catalog marks resolver hooks **provisional**:
   each retires when the signature language covers it, so a host that names one accepts that it may
   go away. A callback resolver hook is not offered: it would let a host replace typing rules
   per call, which the declared signature is there to prevent. It exists so step 6 (§7) can move
   every name into the registry before the signature language is complete. M. *Built (step 6b, Go):*
   kernels.toml's `[[resolver_hook]]` table, 28 hooks over every name a dedicated resolver types
   (§7 step 6b's inventory). A host does not yet name one: each hook binds jed's own evaluation
   node, so a host registration naming it would only alias the built-in, and nothing has needed
   that; it waits for a use.

### 3.2 Kernels

1. **A call context** (D4, decided). A handle passed to every kernel, callback or engine kernel,
   as a new first parameter of the one kernel signature (row, batch and lane forms alike):
   - `charge(n units)` against the deterministic meter, with the guard part-way through
     (extensibility.md §9's design (c), unbuilt), and reservations against the memory accounts and
     the scalar-byte allowance (cost.md §8.1);
   - a cancellation check;
   - the session inputs — the time zone and the call's input collation — offered only to a
     registration that declared the matching volatility or dependency (`stable`, or the time-zone
     dependency class of §3.3 item 9); reading one undeclared is an error, so index admission and
     folding stay correct without trusting the kernel;
   - the transaction-stable clock (to a `stable` or `volatile` registration) and the statement's
     random state (to a `volatile` one), both from the host-injected seams of entropy.md, so a host
     volatile function is as reproducible under simulation as `random()`.

   Catalog access (sequences, enum labels) is not offered: `nextval` and its kin keep their
   statement-level side effects and resolve-time dependency notes as engine kernels, which a host
   may name (D3). Built-in kernels already read all of these. The
   context is one pointer per call (once per batch for batch and lane kernels), reused per
   statement, so no core allocates per call. M–L. *Built (step 2a;
   [extensibility.md §4.2.4](extensibility.md)):* `*HostContext` first in every host kernel —
   `Charge`, `ReserveScalar`, `CheckCancel`, `TimeZoneOffset`, `Collation`, `TransactionTime`,
   `RandomFill`; an undeclared read is `38004 reading_sql_data_not_permitted`, gated by volatility
   alone until item 9's dependency classes exist; a speculative prefetch that charges, reserves or
   draws is abandoned and replayed row by row. No query-memory reservation is offered (a kernel's
   output is accounted by the operator holding it), and a host aggregate, which declares no
   volatility, reads no session input.
2. **A size-scaled cost declaration** for kernels that do not call `charge`: a cost as a function
   of argument byte sizes (extensibility.md §9's design (b)). S–M. *Built (step 2a):*
   `HostFunction.WithSizeCost(perByte)`, `perByte × Σ` argument payload bytes, charged after the
   arguments and guarded before the kernel; the estimator counts the static cost only, as it
   counts a built-in's size extras without value-size facts.
3. **Typed kernels.** A kernel that receives its arguments' resolved static types (`to_json` reads
   a composite's field names). S. *Built (step 3c, Go; [extensibility.md §4.2.8](extensibility.md)):*
   the context's `NumArgs`, `ArgType(i)` and `ResultType()` return a read-only `TypeInfo` (kind,
   name, a scalar's component identity, an array's element or range's subtype, a composite's
   fields, an enum's labels; a domain as its base type, no typmod — `get_fn_expr_argtype`'s
   answer), and `Variadic()` whether the keyword passed the variadic array. A concrete function's
   description is built at registration and shared; a generic, keyword or prepared call's at
   resolve, on the call node; reading it allocates nothing. The same context serves a callback's
   kernel and, under D12, a named kernel bound to several SQL signatures.
4. **Prepare on constant arguments.** A hook run at resolve time on the constant arguments, whose
   result the kernel receives on every call (regex precompilation, jsonpath compilation, a pinned
   time zone) — PostgreSQL's `fn_extra`. M. *Built (step 3c, Go; [extensibility.md
   §4.2.8](extensibility.md)):* `WithPrepare(func(ctx) (any, error))` runs once per call node per
   statement execution (the statement is not plan-cached), reading the call's types and its constant
   arguments (`ConstArg(i)`: a literal, `NULL` or default, converted to its slot's type; a column,
   parameter or expression absent); the kernel reads its state through `Prepared()`. **Choices:**
   the hook is metered — its charges are counted under the statement's ceiling and charged to the
   statement once, at the call's first evaluation, the precompiled pattern's rule (regex.md §5), so
   a call no row reaches charges nothing; its error is raised where execution first reaches the
   call, never at resolve — PostgreSQL sets `fn_extra` up at a function's first call, and a raise is
   never folded (D7); a hook may not reserve memory, read the transaction clock or draw entropy
   (`0A000`); folding and `EXPLAIN` are unchanged (a folded call charges its prepare to the fold, a
   failing one is left to fail where it runs). An engine-kernel function takes no hook (`22023`),
   and a function with one backs no registered cast (`0A000`).
5. **The engine-kernel catalog** (§2): the named kernels and their contracts as shared data, the
   registration-time contract check (`22023`), and a lookup a host can enumerate. Its names are
   public API from then on: renaming or retiring one is a compatibility change, as renaming a
   function is, except for the provisional resolver hooks (§3.1 item 7). M. *Built (step 2b;
   [extensibility.md §4.2.5](extensibility.md)):* `spec/functions/kernels.toml` (29 kernels: the
   integer arithmetic per width, eight text functions), codegen'd per core and cross-checked against
   the built-in catalog by verify.rb; `NewEngineKernelFunction(name, args, result, kernel)`, bound to
   the built-in's own node; a contract slot names layout classes or built-in types; an unknown kernel
   is `42883`, a contract mismatch, a declared fact that differs from the kernel's (weaker or
   stronger: D12 sub-question (c), which removed the first build's honoring of a weaker one) or a
   declared cost `22023`;
   `EngineKernels()` enumerates the catalog. A cast naming one is not built (§3.5 item 3, `0A000`),
   nor is any kernel a `types`-only slot keeps from a host type (the text kernels need valid UTF-8,
   which no layout class guarantees).

### 3.3 Declared properties the planner, meter and estimator read

1. **`traps` and `preserves_equality`** on functions, operators and casts, read by
   `nodeTrapClass`, `conjunctLossy` and `castTrapClass` (planner.md §3.2, §3.5). Default: may trap,
   does not preserve equality. S. *Built 2026-12-09 (step 1a)* on host functions (Go
   `HostFunction.WithTraps(false)`, `WithPreservesEquality(true)`); a host operator and a registered
   cast take their function's declarations, as they take its volatility, since each resolves to a
   call of it (a cast-level field would only restate the function's). The resolver records the
   declared class on the call node, which `nodeTrapClass` and `conjunctLossy` read as they read a
   built-in's catalog class; a `volatile` function never moves, whatever it declares (moving it
   changes how often it runs, and a `traps = false` built-in is immutable by definition). A host
   that declares nothing keeps today's plans exactly. Corpus `types/host_planner_facts_jed.test`.
2. **Plan-time constant.** A non-volatile call of constant arguments is a plan-time constant
   whatever its origin, so index bounds, GIN and GiST operands and estimator literals see through
   it (fixes `inet_col = $1::cidr`). S. *Built 2026-12-09 (step 0)* as the built-in rule: a host
   function, operator or registered cast not declared `volatile` (a `stable` one included, as a
   stable built-in is) is part of a constant, so `addr << network($1)` takes a GiST bound
   ([gin.md §6](gin.md)). The B-tree half is not built: a B-tree bound source is a literal, a
   parameter, an outer or sibling column — never an evaluated call, for a built-in either
   (`dec_col = $1::i32` and `k = abs($1)` take no bound) — so `inet_col = $1::cidr`, whose
   parameter reaches the key through the call `inet($1)`, still takes none, while
   `inet_col = '10.0.0.1'::cidr` folds to a constant and bounds already. Estimator literals do not
   see through a call of any registrant either. §8 item 5.
3. **One fold rule.** A call folds when it is immutable, for every registrant, under the fold's
   existing bounds (§4 D7). `traps` no longer gates folding; it stays the conjunct-order and
   pushdown fact of item 1. S, with corpus cost and `EXPLAIN` churn. *Built 2026-12-09 (step 1a)*:
   a built-in call folds when the overload it resolved to is `immutable` — its catalog row's
   `volatility`, or PostgreSQL's for a hand-resolved name with no row (`div`, `gcd`, `lcm`,
   `width_bucket`, `date_trunc` over a timestamp or interval, the text and bytea `||`) — over the
   scalar functions, the array functions spelled as calls (an array operator stays excluded),
   `num_nulls`/`num_nonnulls`, and the hand-resolved forms; the resolver records it on the call node.
   One bound the design did not name proved necessary: an evaluation that **reserves scalar bytes**
   (an amplifier: `repeat`, the pads, `replace`, `array_replace`, a decimal transcendental) is not
   folded, because the allowance is the session's `max_scalar_bytes` and its `54P04` must still
   surface where execution reaches the call (planner.md §3.7). 103 corpus records moved (costs down,
   `EXPLAIN` printing constants); no result, type or error changed. `array_to_string`, which renders
   a `timestamptz` element in the session zone, is catalog `stable` as in PostgreSQL since step 1b,
   so it neither folds nor enters an index expression (`42P17`, corpus
   `expr/array_text_conversion.test`); step 1a's special case for a `timestamptz[]` argument is gone.
   The other session-zone renderers were checked against PostgreSQL's `provolatile`: `format`,
   `concat` and `concat_ws` are already `stable`; `to_json`, `to_jsonb`, `array_to_json`,
   `row_to_json` and the `json[b]_build_*` builders are `stable` in PostgreSQL but `immutable` in the
   catalog with index-dependencies.md's argument-sensitive rule (not immutable when an argument
   contains `timestamptz`), a deliberate narrowing that is not this bug.
4. **Safe to discard** (layout-classes §4), read by `discardSafe`, admitting the declaring
   function to the columnar lanes. The hand-written `volatileScalarFuncs` list becomes the
   volatility field. S–M. *Built 2026-12-09 (step 1b)*: a built-in call is safe unless the overload
   it resolved to is catalog `volatile` (the resolver records it on the call node, which the
   plan-time-constant test reads too); a host function, operator or registered cast is safe unless
   its function is declared `volatile`, and a subquery body calling one stays attempt-safe
   ([cost.md §6.1](cost.md)). A non-volatile host kernel may thus run on the rows of an attempt
   that is then discarded — wasted host work of the kind the batch prefetch already allows. Lane
   choice is cost-neutral by the lane contract, so no corpus cost or result moved. One exception
   keeps a host call off a lane: an aggregate operand that calls host code keeps the row path,
   where it is a host batching site (extensibility.md §4.2.1) the lane would call one row at a
   time.
5. **Estimator facts.** A selectivity class for an operator (the estimator.md §4 classes: `match`,
   `matching`, `opaque`), a cardinality estimate for a set-returning function, and the declared
   cost counted in the estimate and in conjunct order (estimator.md §2's rule that the estimate
   follows the runtime schedule). S each. *Built 2026-12-09 (step 1b)*; the set-returning
   function's cardinality is built with host set-returning functions (§3.4 item 1, step 4: the
   declared `ROWS`, extensibility.md §4.2.9). As built in 1b: a
   built-in operator's class is its catalog row's `selectivity` field (`like`, `ilike`, `~`, `~*`
   are `match`; the estimator's other built-in classes stay keyed by its access paths); a host
   operator declares one (Go `HostOperator.WithSelectivity`, default opaque) and the estimator
   reads it from the call node; a host call counts its function's declared cost in place of one
   `operator_eval` in the estimate and in the conjunct order (planner.md §3.0). Corpus
   `query/host_operator_facts_jed.test`.
6. **Commutator and negator** on operators, read where `flipCompare`, `negateCompare` and the GIN
   `@>`/`<@` swap are hard-coded today. S–M. *Built 2026-12-09 (step 1b)*: catalog `commutator` and
   `negator` fields (PostgreSQL's pairs; verify.rb checks the pairing), codegen'd and read by the
   comparison flip and negation (key bounds, the implication prover, statistics), the GIN array
   strategies and the GiST range strategies — `Q <@ range_col` now takes `range_col @> Q`'s bound
   (corpus `query/gist_commuted_scan.test`). A host operator declares them (Go
   `HostOperator.WithCommutator`, `WithNegator`), validated at registration as PostgreSQL's CREATE
   OPERATOR validates them, without shell operators: the named commutator must already be
   registered over (right, left), unless it is the operator itself over one type; the named
   negator over (left, right), not the operator itself, both returning boolean; registering the
   later operator links the pair both ways, and a target already linked to another operator is
   `42P13`, as is a negator or selectivity class on a non-boolean operator (a missing operator is
   `42883`). The host GiST bound reads the commutator: `'10.0.0.0/8'::inet >> addr` takes
   `addr << '10.0.0.0/8'`'s bound. No planner path uses a host negator yet (the prover's negation
   covers the built-in comparisons only); it is recorded for one.
7. **An `EXPLAIN` label** (a name, or infix rendering for an operator). A host operator renders
   `&&(a, b)` today. S. *Built 2026-12-09 (step 0)*: an operator renders infix with its symbol,
   `(a && b)`, whoever registered it ([explain.md](explain.md)); a function renders by its name. No
   separate label field is needed until prefix operators (§3.4 item 2) or a call whose SQL name
   differs from its registration.
8. **Collation by result type.** A text result derives its inputs' collation by its resolved type,
   not by catalog name (collation.md §1), for every registrant; `aggResultCollatable` likewise. S.
   *Built 2026-12-09 (step 0)* for host registrations by their declared result type: a call whose
   name and arity (an operator: symbol) have a host function, aggregate or operator declaring a
   collatable result combines its arguments' derivations. Built-ins keep the catalog-name rule
   unchanged; collation is derived over the parse tree, so "resolved" is approximated by the
   declared results of the name's candidates of that arity, which is exact whenever they agree.
9. **Dependency classes.** The argument-sensitive volatility and environment-data dependencies of
   index-dependencies.md (session time zone, a named zone and its tzdata, Unicode version pins), as
   declarable properties. M; a format change only if a host may record a new kind.

### 3.4 Kinds a host cannot register today

1. **Set-returning functions** in `FROM`: a streaming row producer (no full materialization,
   CLAUDE.md §9), declared output columns and their naming source, `empty_on_null`, the
   column-definition-list contract, a per-row cost and a cardinality estimate. L. **Built
   2026-12-09** (extensibility.md §4.2.9): a
   `HostSetKernel` returns a `HostRows` stream pulled one row at a time and closed once; the output
   is `SETOF t`, `TABLE(name t, …)` or `SETOF record` with PostgreSQL's naming and its two
   column-definition-list errors (`42601`); a strict call with a `NULL` argument returns no rows
   without a call; each row charges `generated_row` plus the declared cost, cancellation is checked
   before each row, and a buffered call's rows are charged to the query's memory; the cardinality
   is the declared `ROWS` (default 1000). It runs where the built-in set-returning functions run —
   `FROM`, implicitly `LATERAL`, with a column alias list — and, like them, not in the select list
   (`42883`), under `WITH ORDINALITY` or in `ROWS FROM` (`42601`): those are gaps of the built-ins
   too (functions.md §10), to be closed for both together. Named set kernels (`NewSetKernel`) and
   `CREATE FUNCTION … RETURNS SETOF t | RETURNS TABLE(…) [ROWS n]` bind them under D12 (format v79,
   a function entry's returns byte). `OUT` parameters stay `0A000` (`RETURNS TABLE` declares the
   same columns), as does `RETURNS SETOF` of a composite or table row type (PostgreSQL expands it
   into the type's fields; declare them with `RETURNS TABLE`). jed's own set-returning functions
   (`generate_series`, `unnest`, …) are not yet registrations; that is step 6. Corpus
   `types/host_set_returning_jed.test`, `types/create_function_set_jed.test`; capability
   `host.set_returning`.
2. **Prefix operators** (unary `-`, PostgreSQL's `~inet`). With item 8 a prefix operator may be any
   symbol. S–M. *Built (step 4; [extensibility.md §4.2.2](extensibility.md)):*
   `NewHostPrefixOperator(symbol, function, operand)` registers through `RegisterOperator` under
   `-` or any symbol that lexes as an operator and parses in prefix position (`0A000` for `+`, `*`,
   `<` and the other infix-only symbols); the function takes exactly the operand (`42883`). The
   facts are a binary operator's where PostgreSQL allows them: no commutator (`42P13`, PostgreSQL's
   "only binary operators can have commutators"); a negator and a selectivity class only on a
   `boolean` result, the negator another prefix operator over the same operand. A prefix `-` the
   built-in negation accepts is `42723`, as a binary operator a built-in accepts is. Resolution is
   D12b's prefix resolver: the built-in negation first, then the registry's prefix operators of
   the symbol by the host function rules, then the implicit-cast fallback. `CREATE OPERATOR`'s
   prefix form follows the same rules (a `RESTRICT` on a boolean prefix operator is accepted, as
   PostgreSQL 18 does). Corpus `types/host_prefix_operator_jed.test` (capability
   `host.prefix_operators`) and `ddl/create_operator_jed.test`.
3. **Aggregate extras**: non-strict transition, the `count(*)` form, polymorphic arguments and
   results, collation-aware comparison, an inverse transition for sliding frames, a merge step, and
   a declared "keeps its inputs" for query-memory charging. M. *Built (step 4, format v78;
   [extensibility.md §4.2.3](extensibility.md)):* `WithStrict(false)` (PostgreSQL's non-strict
   fold: the step sees `NULL` arguments and a `NULL` state, the final a `NULL` state, `DISTINCT`
   keeps one `NULL`); an aggregate of no argument types is called `name(*)` (`name()` is `42809`,
   PostgreSQL's); polymorphic argument, state and result types with PostgreSQL's `STYPE` rules
   (`42P13` "cannot determine transition / result data type"), the state and result bound per
   call; `WithVolatility` (default immutable) gates the call context's session reads, so a stable
   aggregate reads the call's input collation (D4) and an immutable one is `38004`;
   `KeepsInputs()` charges each added row's arguments to query memory (memory.md §6.3); and
   `WithMoving` / `WithMovingInitial` / `WithMovingFinal`, PostgreSQL's moving-aggregate
   implementation, used by a window frame whose start can advance (not `UNBOUNDED PRECEDING`)
   when no volatile function or subquery is in the arguments or `FILTER`, as PostgreSQL chooses:
   a leaving row is removed with the inverse, a `NULL` from the inverse refolds the frame, the
   state restarts when its last counted row leaves, and a moving step returning `NULL` is `22004`.
   Results are a recompute's; the cost is the sliding `count`'s (window.md §6): one
   `window_frame_step` per row folded or removed, plus the declared cost per step and inverse
   call. The merge step is not built: jed has no partial aggregation (memory.md §6.6.1), so
   `RegisterAggregate` takes none and SQL's `COMBINEFUNC` is checked (a function over `(STYPE,
   STYPE)` returning `STYPE`) and persisted, never called. `CREATE AGGREGATE` gains `name(*)`,
   non-strict and stable or volatile functions (a prepare hook stays `0A000`), and `MSFUNC`,
   `MINVFUNC`, `MSTYPE`, `MFINALFUNC`, `MINITCOND` with PostgreSQL's checks. Corpus
   `query/host_aggregate_extras_jed.test` (capability `host.aggregate_extras`) and
   `ddl/create_aggregate_extras_jed.test` (`ddl.create_aggregate_extras`).
   - *Keeps its inputs, for a SQL aggregate (built, Go):* a fact of the **transition kernel**, with
     no SQL spelling, as D12 sub-question (c) settled for `preserves_equality` (a definition's facts
     are its kernel's). `Kernel.WithKeepsInputs` and `HostFunction.WithKeepsInputs` declare it
     (a function naming an engine kernel takes the kernel's; a different declared value is
     `22023`), and `kernels.toml`'s optional `keeps_inputs` declares it for jed's own kernels whose
     result retains their arguments: `text_concat` is the one engine kernel that grows its first
     argument by its second (there is no engine `array_append` kernel; the array surface is
     hand-written). A `CREATE AGGREGATE` whose `SFUNC` is bound to such a kernel charges each added
     row's arguments as a `KeepsInputs()` host aggregate does, so an aggregate over the layouts
     extension's `array_append` kernel peaks with `array_agg` (corpus
     `resource/query_memory_sql_aggregate_inputs_jed.test`, `ddl.create_aggregate_keeps_inputs`).
     Without it an uncharged SQL aggregate would be a hole in the §13 guardrails.
   - *Polymorphic SQL aggregates (built, Go):* `CREATE AGGREGATE`'s argument types, `STYPE` and its
     final function's result may be polymorphic pseudo-types (`anyelement`, `anyarray`,
     `anycompatible`, `anycompatiblearray`, `anyrange`, `anyenum`; `"any"` stays `0A000`), with
     PostgreSQL's DefineAggregate rules: a polymorphic state or result needs an argument that
     determines it (`42P13` "cannot determine transition / result data type"); the transition,
     final and combine functions are looked up by the pseudo-type spellings (a definition by its
     parameters', a preloaded polymorphic function by its slots'; `42883` otherwise); the strict
     no-`INITCOND` rule compares spellings; and a polymorphic state's `INITCOND` is read at each
     call as the bound state type (`22P02` at the call, as PostgreSQL reads it at run time). A call
     binds the argument, state and result types as a polymorphic host aggregate's do and builds its
     transition and final calls over them. A polymorphic aggregate has no moving implementation
     (`0A000`; PostgreSQL creates one; ledgered), mirroring the host refusal. An operator's and a
     cast's types stay concrete (D12 item 7): PostgreSQL allows polymorphic operators, but jed's
     operator resolution has no per-call binding for a definition, so that is not cheap. Corpus
     `ddl/create_aggregate_polymorphic_jed.test` (`ddl.create_aggregate_polymorphic`),
     oracle-checked by hand against an `array_append`-based aggregate.
   - *Follow-up (not blocking):* the per-call aggregate accumulator grew with the host-aggregate
     fields (`hostDB`, `hostRng`, `hostCount`, `hostAdded`), measured as about 4% more bytes per
     operation on window queries (8.10 → 8.42 MB/op, `BenchmarkWindowSlidingBuiltinCount`). Moving
     the host-only fields behind one pointer would recover it.
4. **Ordered-set and hypothetical-set aggregates** (`WITHIN GROUP`, direct arguments). L. *Built
   (step 4, format v81; [extensibility.md §4.2.11](extensibility.md)):*
   `NewHostOrderedSetAggregate(name, direct, aggregated, state, result, step)` (Rust
   `HostAggregate::ordered_set`, TypeScript `orderedSet: true` with `directArgs`) with
   `WithOrderedSetFinal` and `Hypothetical`, and ordered-set `CREATE AGGREGATE name (direct ORDER BY
   aggregated)` with `FINALFUNC_EXTRA` and `HYPOTHETICAL`. The kernel sees the sorted input as a
   state fed in order: each group's rows are sorted by the `WITHIN GROUP` keys and folded through
   the in-aggregate `ORDER BY` machinery ([aggregates.md §22](aggregates.md)), so the sort's
   buffer is charged to query memory and spills with the group on a file-backed database exactly as
   `array_agg(x ORDER BY x)`'s; the direct arguments are evaluated once per group, as a percentile
   fraction is, and reach the final function. PostgreSQL's executor does not sort an ordered-set
   aggregate's input (its C finals sort a tuplesort themselves), so feeding the transition in key
   order refines an order PostgreSQL leaves unspecified. Resolution is PostgreSQL's
   (`parse_func.c`): the direct arguments and the keys resolve as one list, then `42809` without
   `WITHIN GROUP` (or with it on a plain aggregate), `42883` for another division, `0A000` for
   `OVER`. `HYPOTHETICAL` is PostgreSQL's: a declaration check (`42P13`) with no run-time effect —
   PostgreSQL's `unify_hypothetical_args` only acts on `VARIADIC "any"`, which an aggregate cannot
   take in jed — so the hypothetical row reaches the final as direct arguments and is not inserted
   into the sorted rows. One kind per name (D10): an ordered-set aggregate never shares a name with
   a plain aggregate (PostgreSQL lets them overload; ledgered). The moving-aggregate attributes on an
   ordered-set `CREATE AGGREGATE` are `0A000` (PostgreSQL records them, never used). A host
   aggregate's state or result may now also be an array or range type (bound per call as a
   polymorphic one's). Corpus `query/host_ordered_set_jed.test`,
   `ddl/create_aggregate_ordered_set_jed.test`, `resource/query_memory_host_ordered_set_jed.test`
   and `resource/query_memory_host_ordered_set_spill_jed.test`.
5. **Window functions**: a partition, peer-group and frame accessor, the `frame_sensitive` and
   `requires_order` flags. L. *Built (step 4, format v80; [extensibility.md
   §4.2.10](extensibility.md)):* `NewHostWindowFunction` and named `NewWindowKernel`s, whose kernel
   is called once per partition row with a `HostWindow` accessor modelled on PostgreSQL's
   `WindowObject` (partition row count, current position, argument values at partition- or
   frame-relative offsets from the current row, head or tail, peer groups, frame bounds, partition
   state), and `CREATE FUNCTION … WINDOW LANGUAGE internal` (lifting D12a's `0A000`). Only
   `frame_sensitive` is built: PostgreSQL calls `rank()` without an `ORDER BY` (every row a peer),
   so a `requires_order` flag would refuse nothing PostgreSQL refuses. Strictness has no effect on a
   window call, as in PostgreSQL. Each row charges `window_result` plus the declared cost, each
   argument read one `window_frame_step`; the values read are an operand cache charged to query
   memory, as lag's is. Built-in window functions are unchanged (not re-registered through this
   API). Corpus `types/host_window_jed.test`, `types/create_function_window_jed.test`,
   `resource/query_memory_host_window_jed.test`.
6. **Comparison and pattern operators** (`=`, `<`, `LIKE`, `~`, `IS DISTINCT FROM`): not a kind a
   host registers (§4 D8). A type's custom equality, order or key defines them; cross-type
   comparison comes from implicit casts.
7. **GIN opclasses** and an `=` strategy for GiST (so `EXCLUDE` takes a host opclass); opclasses for
   the integer and `bool` classes. L; a format change (a persisted opclass identity).
8. **New operator symbols** (D11) — **built**: PostgreSQL's generic operator lexing, so a host
   registers an operator under any symbol PostgreSQL could (`<->` for a vector type), not only the
   `overloadable_operators`. The lexer, grammar.ebnf's operator layer and all three parsers changed
   ([grammar.md §4](grammar.md)); registration validates a symbol by the same lexing rule
   ([extensibility.md §4.2.2](extensibility.md)). Every operator symbol also parses as a prefix
   operator, which item 2 lets a host register.

### 3.5 Casts

1. **Cast properties**: `traps`, `preserves_equality`, overflow behavior (casts.toml's fields on
   `RegisterCast`). S. *Built 2026-12-09 (step 1a)* through the cast's function (§3.3 item 1).
   Overflow behavior needs no field: casts.toml's `on_overflow` and `overflow_error` are read by no
   core (only `traps` and `preserves_equality` are codegen'd); a host cast's kernel raises its own
   error, as its function does.
2. **Implicit-cast grading** (D9). A registered implicit cast's cost is a flat 10, so a host's own
   widening chain ties (`42725`). An implicit cast declares its coercion cost (default 10), and
   compare.toml's value `[[arg_coercion]]` rows become the costs of casts.toml's implicit casts.
   The literal-adaptation rows (an integer literal to `i32`) stay engine rules of the role types
   (D6). M. *Built 2026-12-09 (step 5a)*: casts.toml's implicit
   rows carry `coercion_cost` (the value rows, `text → bpchar` at 3 joining them), compare.toml
   keeps the literal rows, and `spec/functions/arg_coercions.rb` concatenates the two for codegen.
   `RegisterCast` takes a `HostCast` whose `WithCost` declares an implicit cast's cost (default 10,
   `22023` on a non-implicit cast or below 1); the layouts `wide16 → wide32 → wide64` chain at
   1 / 1 / 2 no longer ties (corpus `types/host_cast_grading_jed.test`).
3. **Kernel-less casts.** A preloaded cast has no SQL-callable function (`i32 → i64`);
   `RegisterCast` requires one. A named engine kernel serves as the cast's kernel directly (§2). S.
   *Built 2026-12-09 (step 5a, Go)*: kernels.toml gains the six integer conversion kernels
   (`int16_to_int32` … `int64_to_int16`), each tied to its casts.toml row by `builtin_cast`
   (verify.rb checks the row, the slots, `traps` and `preserves_equality`).
   `NewEngineKernelCast(source, target, kernel, context)` registers a cast with no function (an
   unnamed registry entry no SQL call reaches, on which a persisted expression records no
   dependency), and a function naming an engine kernel may back a cast too (the `0A000` is gone):
   both run as the kernel's built-in node, per value as well.
4. **I/O casts.** A host type's text casts are rules a registration replaces; a preloaded type's
   are casts.toml entries (`42710`). One rule for both, so a type moving between preloaded and
   registered does not change which casts may be replaced. S. *Built 2026-12-09 (step 5a, Go)*: a
   type's I/O casts are rules its owner's registration replaces, and `42710` means only that the
   pair already has a registered cast; with item 5 no host can reach a preloaded type's casts.toml
   I/O entries, which `registerBuiltins` will own (step 5b).
5. **Cast ownership** (D1): `RegisterCast` checks that the registering component owns the source or
   target type, replacing the `0A000` for an implicit cast between two built-in types. A host
   cast between two built-in types, explicit ones included, becomes an error. S. *Built 2026-12-09
   (step 5a, Go)*: `42501` *must be owner of type S or type T* (PostgreSQL's `CREATE CAST` code),
   checked right after the types resolve; until component tiers exist, "owns" means a host type the
   same builder registered. `CREATE CAST` between two of jed's types (scalars, or arrays and ranges
   of them) is `42501` too; a database cast over a host type stays allowed (open question, §8). A
   file's cast between two built-in types is kept and never applied. The layouts extension's
   `boolean → decimal` and `i16 → boolean` casts and `types/host_builtin_cast_jed.test` are gone.

### 3.6 Types

1. **Preloaded types through `RegisterType`.** The fields a preloaded entry carries that
   `HostType` cannot (intrinsic I/O for the float, decimal, interval and jsonb classes, the
   session-aware input of `timestamptz`, typmod packing, the family binding, `inline`) become
   registration fields, a named engine kernel supplying the codec, which a host type of the same
   class may name too. L. *Built 2026-12-09 (step 5b):* the
   **type codecs** are a second table of the kernel catalog, `kernels.toml` `[[codec]]` (codegen'd
   into `kernels_gen`, verify.rb check 26): one per scalars.toml type (`int32_io`, `date_io`,
   `timestamptz_io`, `jsonb_io`, …), each naming its type, its typmod packing (`none`, `length`,
   `decimal` — which also gives a table column's slot width — `precision`, `interval`), its
   session input (`timestamptz_io`: a cast or literal reads the session zone; the type-level input
   takes UTC) and whether a host may name it. `registerBuiltins` builds each built-in as a
   `HostType` from its scalars.toml row naming its codec and calls `RegisterType`, the role types
   first (D6), then the rest, each group in file order; the entry `RegisterType` registers is built
   by the one conversion it applies to a host type. A host type names a codec with Go
   `NewHostCodecType(name, component, codec)` (its class is the codec's, its values that class's
   host form; `EngineCodecs()` lists the offered ones): the catalog offers a codec (`host = true`)
   only when a host may claim its class, it has no typmod and no session input, and its output is
   defined for every value of the class — `int16_io`, `int32_io`, `int64_io`, `bool_io`, `date_io`,
   `bytea_io`, `uuid_io`; an unknown codec is `42883`, one not offered `0A000`. The float, decimal,
   interval and jsonb codecs therefore stay the built-ins' until §8 item 3 lets a host claim those
   classes (decided 2026-12-11; §7 step 6c item 6 widens the offer rule in 6c and opens the
   classes in 6d). **Choice:** the family binding and the inline value form are fields of a built-in's
   registration (its scalars.toml row) that a host type does not set: a family's catalog rows run
   the engine's arms over the family's own inline values, which a host type's class host form is
   not, so they stay §5's bootstrap exceptions; GiST opclasses on a built-in are `42501` (D1's
   ownership). Corpus `types/host_codec_jed.test` (capability `host.type_codecs`; the layouts
   extension's `isodate` over `date_io` and `rawbytes` over `bytea_io`).
2. **Process-wide identity.** Value constructors (`UUIDValue`, `ByteaValue`), decoders and memory
   sizing hard-code preloaded ids. `registerBuiltins` must return the same entry every time it runs,
   so preloaded ids stay constant and interning stays process-wide. M. *Built 2026-12-09 (step 5b,
   Go):* each built-in's entry is built and interned once per process, in the fixed order its
   constant id names (`uuid` 1 … `jsonpath` 19); `RegisterType` registers that same entry in every
   builder, `Build` and `ToBuilder` keep it uncopied (the frozen registry's `builtins`), and a host
   type's entry is still copied per environment.
3. **The reserved component.** Only `registerBuiltins` may register under the empty component, so a
   built-in's identity on disk stays what format.md already writes. The empty component is
   rejected for host functions now (`WithComponentID("")` is accepted today). S. *Built 2026-12-09
   (step 0)*: `WithComponentID("")` on a host function or aggregate is `22023` at registration, as
   on a host type (operators and casts take their function's identity). *Built for types (step 5b,
   Go):* the builder admits the empty component only while `registerBuiltins` runs; a built-in's
   entry now carries it in memory too (it carried `jed` there, `""` on disk).
4. **Collatable host types** (a `citext`): a `collatable` property of the `varbytes` class with its
   key image. Under D8 a case-insensitive `LIKE` for such a type comes from its collation, not an
   operator overload; whether jed's `LIKE` honors a collation's case rules is to be checked here.
   M, possibly a format change.
5. **Retire the non-role `scalarType` members** (D6). About 22 members today (`types.go`); only the
   role types keep one. Each switch on the enum for `uuid`, `date`, `json`, `jsonb`, `jsonpath`,
   `bytea`, `time`, `timestamp`, `timestamptz`, `interval`, `float4` and the rest dispatches on the
   layout class or the entry's named kernels instead, as `inet` does; where a member doubles as a
   class's storage carrier (`uuid`'s for `bytes(n)`), the class takes that job. On-disk type
   codes are unchanged: they belong to the registered entry, not the enum. Mechanical but wide:
   every core. The role types' hot paths are untouched; the json, jsonb and datetime paths are what the
   benches watch. L. *Built (every core) for `uuid`, `bytea`, `json`, `jsonb` and `jsonpath`*
   (2026-12-11): each type is its entry alone, and the `bytes(n)`, `varbytes` and
   `jsonb` classes' carriers are carrier constants that name no type; `json`'s, `jsonb`'s and
   `jsonpath`'s values keep their inline kinds, which their codecs name, and `jsonpath`'s cast rules
   are its codec's; *built in every core for `time`* (2026-12-11), its values its codec's kind over an
   `i64` column; *built in every core for `interval`* (2026-12-11), its values `ValInterval` over its class's
   carrier constant, read under a declared qualifier by its codec's typmod input; *built in every core for `date`,
   `timestamp` and `timestamptz`* (2026-12-11), `date`'s `ValDate` over an `i32` column, its
   transaction-clock literals (`'today'`) its codec's property, `timestamp`'s `ValTimestamp` over an
   `i64` column, `timestamp(p)` its codec's rounding, and `timestamptz`'s `ValTimestamptz` over an
   `i64` column, read under the session's time zone by its codec's zone input (§7 step 6c item 5).
   Item 5 is complete in every core: only the nine role types keep a member, beside the four class
   carriers.

### 3.7 Persistence

1. **Generated columns and domains** record host dependencies as index and `CHECK` expressions do,
   lifting today's `0A000`. M, a format change.
2. **`EXCLUDE` with a host operator** persists the operator's identity instead of a built-in
   strategy byte. M, a format change.
3. **Built-in functions stay unrecorded** (§4 D5, decided): no dependency is recorded under the
   reserved component. No format change.
4. **Generic host functions in an index or `CHECK`.** A recorded dependency names the function's
   exact signature by type codes (format v31), which a family, polymorphic or container slot has
   none of, so step 3a makes such a call `0A000` there. Recording the slot spellings lifts it. S–M,
   a format change. *§7 step 7b, format v85; built in every core.*

### 3.8 Consistency fixes, independent of everything else

1. A host function under a built-in aggregate's or window function's name, and a host aggregate or
   window function under a built-in scalar or set-returning function's name, is `42723` at registration
   (D10). A host overload of the same kind under a name a dedicated resolver owns (`lower(host_type)`)
   is reachable: when the resolver declines, resolution falls through to the registry's later
   overloads, as for any name (D1). A resolver-owned name tries the resolver as written,
   then the host functions, then the resolver over host arguments converted by their implicit casts
   — a built-in operator's order (extensibility.md §4.2.2), which leaves every existing call as it
   resolved.
2. `hand_resolved_functions` lists every FROM-only name (`json_to_record`, `jsonb_to_record`,
   `json[b]_populate_record`, `jsonb_path_query_tz`); `isSetReturningName` is read from data.
   *Built 2026-12-09*: catalog.toml also gains `hand_resolved_set_returning` (the hand-resolved
   names that return a set), from which with the `[[set_returning]]` names every core reads its
   set-returning names; `jsonb_path_query_tz` in a generation expression is now PostgreSQL's
   `0A000`.
3. `WithCrossCore` is recorded and never read; extensibility.md §10's taint is unbuilt. Either
   build it or drop the field from the docs' promises. *Dropped 2026-12-09*: the field is gone from
   every core's API and the docs; §10 stays as design, marked not built.

## 4. Decisions

Each is a guarantee that exists today *because* origin is distinguished. D1–D11 were decided on
2026-12-09; each entry states the decision, its reason and the alternatives rejected. D12, which
grew out of §8 item 6, was decided later the same day, with its sub-questions settled one by one.

- **D1. Precedence — decided 2026-12-09: component order.** Precedence is ordered by component,
  not by single registration: unknown-argument resolution needs a group of candidates to decide
  alone, or a later `f(text)` would capture `f($1)` from an earlier `f(integer)` through
  PostgreSQL's preference for the string category (D9), and a later type preferred in `S` would
  turn `length($1)` into a `42725` tie.
  1. **Components.** Each component is a tier, placed by its first registration. `registerBuiltins`
     registers the reserved component first (D5); a host's registrations without a component id
     form the host's default component. A component is an **extension-level identity**, not a
     function's own component identity (§8 item 10): the host names it with a builder scope (Go
     `b.Component("com.example/geo", func(b *EnvironmentBuilder) error { … })`), and every
     registration made inside it (types, kernels, functions, aggregates, operators, casts, GiST
     opclasses) belongs to it.
  2. **Scoring.** Candidates of every component are scored together by D9's algorithm and the
     cheapest wins; an exact match is cost 0, so a host's exact `sqrt(i32)` still beats
     `sqrt(decimal)` for an `i32` argument, as today. A tie goes to the earliest component; a tie
     within one component is `42725`.
  3. **Unknown arguments.** The earliest component with a candidate decides the call alone,
     `42725` included: today's "built-in rows decide", stated by component.
  4. **Duplicates.** A later identical signature is `42723`, as is a later registration of another
     kind under a name outside D10's disjoint-arity exception. A later cast over a pair that has
     one is `42710`.
  5. **Cast ownership**, PostgreSQL's rule (`CREATE CAST` requires owning the source or target
     type): a cast is registered only by the component that owns its source or target type. It
     replaces today's `0A000` for an implicit cast between two built-in types and is stricter: a host
     registers no cast between two built-in types, explicit ones included (today `boolean → decimal`
     is accepted), so no environment can open `int = float` for every statement. A breaking change
     to the host API, taken in place (CLAUDE.md §10).
  6. **The guarantee.** A later component never changes how a statement resolves under the earlier
     ones, except by a strictly cheaper match, as today; it protects one host extension from another
     registered after it as it protects the built-ins.
  7. **As built** (2026-12-10; no format change; corpus
     `types/host_component_order_jed.test` over the `tiers` test extension, host-types.md §11.2,
     capability `host.component_order`):
     - **The scope.** `Component(name, register)` runs `register` with the builder's registrations
       in component `name` and returns its error. An empty name is `22023` (the reserved
       component's, D5). A nested call scopes its own registrations and restores the outer
       component; a component entered again keeps the place of its first registration, and a scope
       that registers nothing is not placed. `ToBuilder` keeps every component's place. Every
       registration kind places its component, so an extension's types registered first place it.
       A kernel's component-qualified name (D12) and a function's or type's component identity
       (extensibility.md §7) are independent of it; neither is checked against the scope.
     - **Ranking.** The tiers are the reserved component, then the host components in placement
       order, then the database's definitions (D12 item 4). The argument-coercion pass scores the
       candidates of every tier together and keeps the cheapest; among several, the earliest
       tier's, and a tie left within that tier is `42725` (item 2). The unknown-argument pass runs
       tier by tier, the first tier with a candidate deciding (item 3). Call-form masking (§3.1
       item 4) prefers the earlier tier's form when two forms of different tiers cannot be told
       apart. Functions, set-returning and window functions, aggregates and operators are ranked
       alike; an **operator's** tier is the component that registered the operator, not its
       function's.
     - **Bare string literals.** A bare string literal is `text` first (functions.md §9.1), so a
       later component's `f(text)` takes `f('5')` from an earlier `f(i64)` as an exact match, as a
       host `f(text)` does beside a built-in `f(integer)`; only `NULL` and an untyped `$N` reach the
       unknown-argument pass.
     - **Ownership** (item 5): a cast or a GiST opclass over a host type is registered in the
       component that registered the type (`42501` otherwise, before the duplicate check), so one
       extension cannot add a cast over another's type.
  Rejected: PostgreSQL's best match with no tiers (a host overload can capture or break existing
  calls, persisted views and `CHECK`s included; PostgreSQL protects only identical signatures, by
  searching `pg_catalog` first), and ordering single registrations (fails the `f(text)` capture
  above).
- **D2. Who vouches — decided 2026-12-09: the registrant, except where jed can.** The declared
  facts of §3.3 (`traps`, `preserves_equality`, volatility and the discard safety it implies, a
  selectivity class, a cardinality estimate, the declared cost) are trusted by the planner, the
  estimator and the meter whoever declares them.
  - **A callback's facts** are the registrant's to vouch for, with the conservative defaults: may
    trap, does not preserve equality, `volatile` unless declared otherwise, an opaque selectivity.
    A false claim is the registrant's bug (CLAUDE.md §13 binds jed's own surface only;
    extensibility.md §2), and its damage stays in the statements that call the registration: a
    false `traps = false` can raise an error ahead of a guard the query as written evaluates first;
    a false `preserves_equality` can push a conjunct into a grouped, `DISTINCT`, windowed or
    set-operation body and split rows that should match (planner.md §3.5), a wrong result; a false
    volatility runs a call speculatively or once; a false estimate picks a worse plan; a false cost
    mis-charges the host's own work. None is memory-unsafe, since a callback is arbitrary code
    already, and none makes the cores diverge, since declarations are data read alike. Hosts are
    trusted this way today with volatility, cost, a custom equality, order or key, and a GiST
    `consistent`.
  - **An engine kernel's facts** are jed's. The kernel catalog (`kernels.toml`, D3) records each
    kernel's own facts; a registration naming the kernel takes them as its defaults, and a claim
    stronger than the kernel's (`traps = false` on `int64_add`, which overflows) is `22023` at
    registration, part of D3's contract check. So a built-in, and a host registration that names an
    engine kernel, carries facts jed vouches for.
  Rejected: reserving planner-moving facts for jed's own registrations (a permanent built-in-only
  capability: a host `inet` function could never push down or estimate as a built-in does), and
  run-time checks of claims (only `traps` is observable, after the reordering it licensed; a
  possible later diagnostic, not a guarantee).
- **D3. Kernels — decided 2026-12-09: a public catalog of named engine kernels** (§2, §3.2 item 5). A
  registration's kernel is a callback or the name of an engine kernel, for jed's routine and a host
  alike, checked against the kernel's declared contract at registration (`22023`). `registerBuiltins`
  and a host make the same call, and a host type of a built-in's layout class can reuse its inlined
  kernels. Plan-time binding of callbacks stays layout-classes §14 item 2's question. The cost: the
  catalog's names and contracts become public API that changes only as a compatibility change.
  Two alternatives were weighed and are not recommended. **Engine kernels private to the core**
  (a handle only jed's code can construct) keeps a built-in-only capability for no safety gain,
  since a callback already runs arbitrary host code. **Every kernel a callback** needs plan-time
  binding first and risks the large losses the perf bar rules out (an indirect call costs 5–155 ns
  per row, benchmarks.md §8.2).
- **D4. Kernel context — decided 2026-12-09.** Every kernel takes a context (§3.2 item 1): the meter
  and memory accounts, cancellation, the session inputs gated on the registration's declared
  volatility or dependency, and the clock and entropy only through the seams; no catalog access. It
  widens what a host kernel can reach, but only to inputs jed's own kernels already read, and makes
  host kernels meterable. PostgreSQL passes the collation and `fn_extra` in `fcinfo` and leaves the
  rest to globals no declaration gates; jed's gating is stricter. **The kernel signature changes in
  place**, a breaking change to the host API in all three cores, rather than gaining a second form
  beside the old one: jed is in development and does not yet keep backward compatibility of its
  host API (CLAUDE.md §10).
- **D5. Built-in versioning — decided 2026-12-09: unversioned.** The rule is stated by component,
  not by origin: a dependency is recorded for every registration outside the reserved empty
  component, and the reserved component's version is the format version. Built-ins register under
  it, so they record no dependency entries and change only with `format_version`'s exact-version
  policy; preloaded types keep the directory entry format.md already writes (component `""`,
  version 1). No format change. Per-built-in semantic versions (compatibility.md's proposal) are
  revisited only together with its requirements manifest and graded verdict
  ([compatibility.md §6–§7](compatibility.md)), the only policy under which they would
  let a file outlive a built-in's change; they would also need versions for the engine kernels of
  D3.
- **D6. Role types — decided 2026-12-09: a narrow role set.** A *role type* is one the engine's
  own semantics picks, not a catalog row: `boolean` for `WHERE`, `CHECK`, the connectives and `CASE`
  conditions; the integers integer literals take, and those of `LIMIT`, `OFFSET` and subscripts;
  `numeric` for decimal literals; `text` and the `unknown` resolution of a string literal (its
  `bpchar` case included). Whether `float8` or a datetime type is one turns on whether a literal or
  grammar form produces it directly (the `INTERVAL '1' DAY` field syntax); the list is settled in
  shared data (`spec/types/scalars.toml` gains a `role` field), not in prose. A catalog row naming a
  type (`count` → `int8`, `now()` → `timestamptz`) does not make it a role, nor does a multi-word
  grammar spelling (`DOUBLE PRECISION`), which is an alias resolved to a registered name.
  `registerBuiltins` registers the role types first, through `RegisterType`, and the engine binds
  each role to that entry's fixed id; no host registration can rebind a role (layout-classes §12
  item 1), and a host type reusing a role type's name is `42710` like any duplicate. Every other
  built-in type is an ordinary registration, as `inet` and `cidr` already are: its `scalarType`
  member is retired and its codec becomes a named engine kernel (§3.6 items 1 and 5). Rejected: roles
  a host may bind (literal typing and plans would differ per environment; PostgreSQL fixes the same
  handful), and keeping the whole `scalarType` enum as the bootstrap core (about a dozen non-role
  types would keep a built-in-only shape for good).
- **D7. One fold rule — decided 2026-12-09: immutable.** A call of constant arguments in the fold
  domain folds when its registration is `immutable`, built-in or host, under the bounds
  planner.md §3.7 already applies to host calls: a fresh fold meter of 10000 units, the 1024-byte
  output bound, and an evaluation that raises left as written so its error surfaces only where
  execution reaches it. This is today's host rule extended to built-ins. `traps = false` stops
  gating folding (it gates only the 31 built-in function names folding today) and stays a planner
  fact for conjunct order and pushdown (§3.3 item 1), so a host never has to declare it, possibly
  falsely, to be folded. PostgreSQL's `eval_const_expressions` likewise folds every immutable
  function of constant arguments (it raises at plan time; jed keeps its no-raise rule). The cost:
  about 117 immutable built-in functions that may trap start folding (`abs`, `floor`, `round`,
  `exp`, the trigonometric functions, `chr`, `encode`, the array accessors, …), so corpus costs and
  `EXPLAIN` output move wherever one is called on constants; folding's costs are pins
  (spec-tiers.md), so they move in all three cores in one step, and no result changes. A constant
  call that raises spends up to the fold meter's ceiling of planning before it is given up. Rejected:
  immutable and `traps = false` for every registrant (it couples folding to the reordering fact,
  inviting a false `traps = false`, and takes folding away from host calls for no safety gain, since
  a raise is never folded), and keeping two rules.
- **D8. Comparison and pattern operators — decided 2026-12-09, amended 2026-12-12.** The
  comparison forms (`=` `<>` `<` `<=` `>` `>=`, `IS [NOT] DISTINCT FROM`, and `IN`, `BETWEEN`, the
  simple `CASE` and quantified comparisons built on them) and the pattern operators (`LIKE`,
  `ILIKE`, `~` and kin) are closed except for the two infix symbols below.
  Within one type the comparisons follow the type's layout
  class or its custom equality, order or key (layout-classes §4), one definition shared by the
  B-tree key, stored-bytes equality, `GROUP BY` and `DISTINCT`, the prover and the estimator, as
  PostgreSQL's default B-tree opclass is. Two different types compare when D9's unification brings
  them to one type through implicit casts, for built-in and host types alike; a host gets a
  cross-type comparison by registering an implicit cast, as `inet = cidr` does today (host-types.md
  §5.2). compare.toml's `[[comparable]]` rows stop being an independent rule: the eleven same-family
  rows are the types' own comparisons, and the cross-family ones (integer widening, integer to
  `decimal`, `f32` to `f64`, `bpchar` and `text`) are exactly casts.toml's nine implicit casts, so
  every pair without one has no operator, `42883` (`int = float`, `timestamp = timestamptz`; item 13). Comparing
  `bpchar` with `text` as `text` needs D9's preferred-type rule, since both directions are
  implicit; if D9 cannot reproduce it, that row is D9's recorded exception. A host type reaches
  text patterns through a cast to `text`. A case-insensitive `LIKE` for a `citext`-like
  type is a matter for the type's collation (§3.6 item 4).

  **Infix predicate exception.** Extensions use the same symbols as pattern tests for
  unrelated predicates such as geometric containment. Casting an operand to text cannot
  express this operation or identify its GiST strategy. A host may register a boolean
  binary `~` or `~~` over a signature containing a host-defined type. The operands as
  written must include a host-typed operand to consider the overload. The comparison
  and text rules, pattern keywords, negated and case-insensitive forms and SQL
  `CREATE OPERATOR` keep their previous meaning. See [extensibility.md §4.2.2](extensibility.md).

  Rejected: a separate
  registrable comparable pair (a second mechanism beside implicit casts that could disagree with
  them), and PostgreSQL's open comparison operators tied to operator families (the planner trusts
  `=` and `<` to match the key image, so an overload that disagreed would give wrong index results;
  making it safe needs strategy and cross-type consistency declarations a custom key already
  supplies).
- **D9. Unknown-argument and unification rules — decided 2026-12-09: one algorithm, PostgreSQL's,
  driven by registration data.** Today the rules split by origin in four places: an unknown argument
  among built-in candidates takes functions.md §9.1's family rule and among host candidates
  PostgreSQL's category and preferred-type rule (host-types.md §6.2); an unknown operand of a host
  operator assumes the other operand's type, of a built-in one adapts by compare.toml promotion; a
  common type (`CASE`, `UNION`, `COALESCE`, `ARRAY`, and comparison under D8) comes from compare.toml's
  `[[promotion]]` strategies for built-ins and from `select_common_type` over implicit casts for
  host types (`host_unify.go`); and an argument conversion costs `[[arg_coercion]]`'s 1–5 for
  built-ins and a flat 10 for a host implicit cast. Under one algorithm every type registration
  carries its category and preferred flag (it already may, host-types.md §2.4), every implicit
  cast carries a coercion cost (a host's defaults to 10), unknown arguments are narrowed by
  `func_select_candidate`, common types come from `select_common_type`, and an operator's unknown
  operand assumes the other operand's type whoever registered the operator: the rule turns on the
  kind (operator or function), not the origin. The built-in values are chosen so the corpus does not
  move. The cross-type promotions are all one-way implicit casts (i16 → i32 → i64, integer →
  `decimal`, `f32` → `f64`), which `select_common_type` follows, and `int` with `float` stays
  `42804` for want of a cast either way. `text` stays preferred in `S`, which resolves `bpchar` with
  `text` as `text` (D8) and reproduces the family rule's preference for `text`. `boolean` and
  `interval` keep PostgreSQL's preferred flag, alone in their categories. `f64` (`N`) and
  `timestamptz` (`D`) lose it, a recorded divergence from PostgreSQL's `typispreferred` in line with
  arg-coercion.md §6 (an integer argument never drifts to binary float), so `abs($1)` and
  `date_trunc('day', $1)` stay `42725`; the flag change also reaches host-involved unification, which
  reads these pairs today. With those values the category rule matches the family rule except for a
  candidate set with a `bpchar` slot and no `text` slot, which the category rule would select and
  the family rule calls `42725`. compare.toml's `[[promotion]]`, `[[comparable]]` and value
  `[[arg_coercion]]` rows become derived data, and verify.rb runs every built-in type pair and every
  catalog overload set with unknown arguments through both the old tables and the new algorithm;
  each mismatch is kept as the built-in rule and recorded here as an exception. The literal
  adaptations (a numeric literal into an `f64` or `i32` slot) stay engine rules of the role types
  (D6), not registrations. Which candidate wins a tie, and whether earlier registrations decide an
  unknown-argument call first, is D1's. Rejected: keeping two algorithms (a host overload set could
  never behave as a built-in one), and taking PostgreSQL's preferred types for every category now
  (a behavior change of its own; §8 item 4).
- **D10. Aggregate and function names — amended 2026-12-12.** The reserved tier fixes the
  kind of each built-in name. Otherwise the first registration fixes it, with one exception.
  A preloaded host scalar and a preloaded plain aggregate may share a name if their callable
  argument counts are disjoint. This supports a binary operation over two values and the unary
  fold of that operation over a group. The count is available before argument typing, when
  grouping and the places that forbid aggregates already need to know the kind.
  - Check every opposite-kind pair, in either registration order and across components.
    Count all forms the scalar accepts, including defaults, expanded variadics and the explicit
    `VARIADIC` form. Overlap is `42723` even for distinct types. Ordered-set, window and
    set-returning functions retain one kind per name, as do SQL definitions (D12).
  - For a shared name, a call is an aggregate at a preloaded aggregate's argument count and
    follows scalar resolution otherwise. Count `*` as zero, include `WITHIN GROUP` keys in
    the argument list and exclude ordinary aggregate `ORDER BY`, `DISTINCT`, `FILTER` and
    `OVER`. Each kind keeps its own call syntax. In particular, named arguments and
    `VARIADIC` cannot reach a shared-name aggregate, even with `OVER` (`42883`). At such a
    name an aggregate stored in the file cannot change the preloaded arity decision on reopen.
  - Same-kind overloads retain their type matching and component ranking. PostgreSQL also
    resolves kinds by argument type. jed keeps this restriction to preserve syntactic aggregate
    detection in every expression context ([extensibility.md §4.2.3](extensibility.md)).
- **D11. New operator symbols — decided 2026-12-09: PostgreSQL's generic operator lexing.** Today
  the lexer knows a fixed set of operator tokens, so a host may overload only a symbol jed already
  has; a new one (`<<=` and `>>=` for `inet`, host-types.md §6.1) is an engine release, and a
  symbol jed lacks (`<->`, `#`, `|/`) is out of reach, while every built-in symbol is in the
  grammar. Under PostgreSQL's rule (`scan.l`) any run of the operator characters
  `+ - * / < > = ~ ! @ # % ^ & | ` ?` is one operator token, cut before `--` or `/*`, and a trailing
  `+` or `-` is split off unless the run holds one of `~ ! @ # % ^ & | ` ?` (so `a*-1` is `*` then
  `-`). The symbols the grammar places keep their precedence (the comparisons, `+ - * / %`, `::`,
  and those jed's grammar ranks today); every other symbol is an operator at the "any other
  operator" rung, infix or prefix (§3.4 item 2), resolved against the registry and `42883` when
  nothing is registered. Lexing never reads the registry, so a statement parses the same in every
  environment and only its resolution differs, as today. The `<<=`/`>>=` special case retires into
  the rule. Some SQL that parsed before changes, toward PostgreSQL: `a->>='x'` (was `->>` then `=`)
  and `'a'||-1` (was `||` then `-1`) lex as the single operators `->>=` and `||-`, `42883` as in
  PostgreSQL, so they need a space; backward compatibility is not a constraint (CLAUDE.md §10), and
  the lexing edge cases (trailing `+`/`-`, a comment start inside a run, `!=` still `<>`) are corpus
  entries oracle-checked against PostgreSQL. No runtime cost. Rejected: grammar-owned symbols (a
  permanent built-in-only capability that blocks real host types such as a vector's `<->`).

### D12 — decided 2026-12-09: kernels in the environment, definitions in SQL

This decision reopens extensibility.md §7's Model B (decided 2026-07-18: a host function is
registered whole on the environment, and there is no `CREATE FUNCTION … LANGUAGE HOST`). Model B
rested on three premises: host code can never live in SQL, so a `CREATE FUNCTION` could only name
a binding, which is redundant with the registry entry; keeping registration out of SQL keeps it off
the untrusted surface; and migration legibility was the only gain. What steps 1 through 3 built
weakens the first and third.

**Why reopen it.**
1. **The binding is not redundant once a function names a database type.** Enum, composite
   (every table's row type) and domain types are catalog objects created by SQL, while a Model B
   function is fixed on an environment before any database opens. So a host function cannot name
   `order_status` or `users` (§8 item 6). A migration that creates a type cannot add a function over
   it, and the only remedies inside Model B bind the name late, at each call. The definition is
   where a signature meets the database's types, and that belongs with the types.
2. **It is PostgreSQL's design for its own built-ins, which is this document's goal.** Every
   PostgreSQL built-in is a `pg_proc` row with `prolang = internal` whose `prosrc` names a compiled
   routine: `abs(int8)` is `int8abs` and `+ (int8, int8)` is `int8pl`. `CREATE FUNCTION my_add(int8,
   int8) RETURNS int8 LANGUAGE internal AS 'int8pl'` defines one more, and a host library's
   functions are the same rows with `LANGUAGE c` (checked against PostgreSQL 18.7). D3's
   engine-kernel catalog (step 2b) is the kernel half of exactly this design.
3. **The host API is growing a second spelling of `CREATE FUNCTION`.** Steps 1a through 3b added
   volatility, strictness, cost, commutator, negator, selectivity, named parameters, defaults and
   `VARIADIC` as builder calls in three languages. PostgreSQL has one syntax for all of them, and
   that syntax is the surface jed promises to track (CLAUDE.md §1).

**The proposal.**
1. **The environment registers kernels; a kernel is code with a contract.** A host kernel is a
   callback registered under a component-qualified name (`myapp.status_label`). It carries D3's
   **contract** (each slot's layout classes or listed types; 3a's polymorphic slots; and, for
   database types, a declared **shape** — an enum with these labels, a composite with these fields
   by name and type, a domain over this base type) and its **facts** (volatility, strictness,
   `traps`, `preserves_equality`, cost or size cost, D4's context use). The registrant vouches
   for them, as D2 says of a callback. jed's engine kernels (`kernels.toml`) are the same catalog
   under the reserved component. Kernels are code, so they stay on the environment and are never
   written to the file.
2. **SQL defines functions, operators, aggregates and casts, with PostgreSQL's DDL.**
   `CREATE FUNCTION status_label(order_status) RETURNS text LANGUAGE internal AS
   'myapp.status_label' IMMUTABLE STRICT` binds a host kernel, and `AS 'int64_add'` binds one of
   jed's. **There is one language.** Every difference between a host kernel and one of jed's
   (who vouches for its facts, whether jed's untrusted-query guarantees hold, whether every
   environment has it, whether it binds inline or as a callback) is a property of the kernel, and
   the kernel's name already says which by its component. PostgreSQL needs `LANGUAGE c` beside
   `internal` only because `c` loads a library file (`AS 'lib', 'symbol'`), and jed loads nothing.
   `internal` keeps PostgreSQL's meaning, compiled into the running process, which a host kernel is
   too. Kernel names are jed's own (`int64_add`, not PostgreSQL's `int8pl`): this is jed surface,
   not a match for PostgreSQL's C routines, so definition DDL is covered by jed-only corpus files.
   `CREATE OPERATOR` (`FUNCTION`, `LEFTARG`, `RIGHTARG`, `COMMUTATOR`, `NEGATOR`, `RESTRICT`),
   `CREATE AGGREGATE` (`SFUNC`, `STYPE`, `FINALFUNC`, `INITCOND`) and `CREATE CAST … WITH FUNCTION`
   follow PostgreSQL. Named parameters, `DEFAULT` and `VARIADIC` are `CREATE FUNCTION`'s own
   syntax. A `DEFAULT` is any expression, as in PostgreSQL: it is evaluated per call, where the
   argument is omitted (so `DEFAULT now()` reads the transaction clock), and stored with its
   dependencies as a column default is. The definition is checked when it is created, which is the check PostgreSQL does not do
   (it lets `enum_out` be bound to any enum):
   - every named type exists (`42704`);
   - the signature meets the kernel's contract, including a database type against the declared
     shape (`22023`, as D3);
   - a definition's facts **are** its kernel's: volatility, strictness, `traps`,
     `preserves_equality` and cost come from the kernel and cannot be changed in either direction.
     A clause may restate one (`IMMUTABLE`, `STABLE`, `VOLATILE`; `STRICT` or `CALLED ON NULL
     INPUT`; `LEAKPROOF` or `NOT LEAKPROOF`; `COST n`) and must match the kernel, otherwise
     `22023`; an omitted clause takes the kernel's fact. So `IMMUTABLE STRICT` in a migration is
     a check, failing at `CREATE` if the kernel is not. D2 then holds for every kernel: the
     registrant of the code vouches, and SQL neither strengthens nor weakens. Weakening was
     rejected: it has no real use (an immutable kernel declared `STABLE` only loses folding and
     index use it is entitled to), it would make facts belong to two places, and it would hand SQL
     a capability by accident, since D4's context gates the session inputs on the declared
     volatility.
   - `LEAKPROOF` spells `traps = false`: PostgreSQL defines a function that raises for some inputs
     as not leakproof (its `int8pl` and `int8abs` are not), and uses the flag for jed's purpose,
     deciding whether a condition may run earlier than written. `preserves_equality` has no SQL
     spelling; it is stated only where the kernel is registered. An omitted clause meaning the
     kernel's fact, not PostgreSQL's `VOLATILE`, `CALLED ON NULL INPUT`, `NOT LEAKPROOF` and
     `COST 1`, is a recorded divergence: a kernel's facts are part of its contract.
   - `CREATE OPERATOR`'s facts are the operator's, not its kernel's, so the definition declares
     them and its author owns them, as in PostgreSQL: `COMMUTATOR` and `NEGATOR` as PostgreSQL
     spells them, and `RESTRICT = match | matching | opaque` naming jed's selectivity class rather
     than an estimator function. `JOIN`, `HASHES` and `MERGES` are `0A000`, since they describe
     equality operators' join strategies and D8 keeps comparisons closed.
3. **A definition is a catalog object in the file, with PostgreSQL's dependencies.**
   - A function depends on its argument and result types and on its kernel's name and component
     version. A v91 dependency also records the implementation used to compute stored data
     ([extensibility.md §8.0](extensibility.md)).
   - An index, `CHECK`, view, generated column, operator, cast or aggregate depends on the
     functions it uses.
   - `DROP TYPE`, or an `ALTER` that breaks a kernel's declared shape, is refused while a function
     depends on the type (`2BP01`), with `CASCADE` as in PostgreSQL.
   - A file opens without its kernels. Calling a function whose kernel the environment lacks fails
     at the call, so the CLI or another host can open the file and use everything else. A
     persisted use of such a function keeps host-types.md §9's reopen verdict.
4. **Two tiers of definitions, PostgreSQL's `pg_catalog` and the user's schemas.**
   - The environment still **preloads** definitions. `registerBuiltins` preloads jed's, and a host may preload an extension's (`inet`) so that it is
     present in every database without a migration. Preloaded definitions are never written to the
     file (D5).
   - SQL-created definitions live in the database's schemas.
   - Resolution searches the preloaded tier first, ordered by component as D1 says, then the file's
     definitions, as PostgreSQL searches `pg_catalog` first. D1's guarantee extends unchanged: a
     database's own definitions never change how a call resolves under the preloaded ones, except
     by a strictly cheaper match.
   - So today's `RegisterFunction` stays, as "preload a definition with its kernel". Steps 0 through
     3a's registry is the preloaded tier.
5. **Untrusted SQL (CLAUDE.md §13).**
   - `CREATE FUNCTION` and its kin are DDL and need `allow_ddl` (session.md).
   - A definition naming a kernel outside the reserved component additionally needs the envelope
     capability **`allow_host_kernels`** (session.md bucket A), which defaults to `allow_ddl`'s
     value as `allow_temp_ddl` does, and is `42501` when off. One naming one of jed's own kernels
     needs `allow_ddl` alone: those keep jed's guarantees (pure, metered, identical across cores).
     The gate reads the kernel's component, not a language.
   - Only a kernel the host registers **by name** (`RegisterKernel`) is visible to SQL. A
     preloaded definition registered with an inline callback, as `RegisterFunction` does today,
     has no kernel name SQL can use, so registering a named kernel is the host's opt-in, kernel by
     kernel, and the envelope needs no allow-list.
   - Calling a function needs `EXECUTE`, as it does today.
   - The contract check makes every binding type-safe, and a definition cannot make the planner
     trust a fact the kernel's registrant did not declare.
   - functions.md §13's tripwire narrows: every language but `internal` (`sql`, `c`, `plpgsql`),
     `DO`, `LOAD` and `CREATE EXTENSION` stay `42601`.
6. **What becomes of the work already done.**
   - Steps 0, 1, 2 and 3a stand.
   - 1a and 1b's facts become definition clauses (`IMMUTABLE`, `STRICT`, `COST`, `COMMUTATOR`,
     `NEGATOR`, `RESTRICT`) as well as kernel facts.
   - 2a and 2b are the kernel side and do not change.
   - 3a's polymorphic slots are PostgreSQL's pseudo-types in SQL. Its family slots and the
     `promoted` / `same_as_input` result rules have no PostgreSQL syntax; they stay in the
     preloaded tier's API and in kernel contracts, where one kernel over `integer` can be defined
     once per exact SQL signature.
   - 3b's resolution core (call forms, named and defaulted calls, `VARIADIC` spreading, literal
     adaptation) serves SQL definitions, with expression defaults evaluated where 3b inserts a
     constant. Its builder API, constant defaults included, serves the preloaded tier.
   - §8 item 6 is answered: a SQL definition names the database type, and the kernel's declared
     shape is checked at `CREATE` and on every `ALTER` of that type.
7. **Delivery.**
   - **3c, typed kernels and prepare hooks**, first: a kernel bound to several SQL signatures needs
     to know its bound types.
   - **D12a**: the kernel registry; `CREATE`, `DROP` and `ALTER FUNCTION … LANGUAGE internal`;
     definitions and their dependencies in the file (a format change); the envelope
     capability. *Built 2026-12-09*: corpus
     `ddl/create_function_jed.test`, `ddl/create_function_tx_jed.test` and
     `types/create_function_kernels_jed.test`, capability `ddl.create_function`, format v76
     (catalog group 11, format.md *Function entry*). As built:
     - **Kernels.** `RegisterKernel` takes a `Kernel` built by `NewKernel` / `NewBatchKernel` /
       `NewLaneKernel` with slots `KernelType` (a type spelling, a `family:` or polymorphic slot,
       `"any"`), `KernelClass`, and the shapes `KernelEnum(labels…)`, `KernelComposite(fields…)` and
       `KernelDomain(base)`; facts default as `RegisterFunction`'s (volatile, strict, traps, cost
       1) and a `WithVersion` is the kernel's version. A name is component-qualified (`22023`
       otherwise) and unique (`42710`). jed's engine kernels answer to their bare names at version
       0. A domain meets a slot through its base; a shape slot is met only by a type of that kind
       with exactly those labels or fields.
     - **CREATE.** The checks run in PostgreSQL's order where it has them: `allow_host_kernels`
       (`42501`), the name's kind (`42723`, D10), the types (`42704`), the signature's uniqueness
       (`42723`) or `OR REPLACE`'s rules (`42P13`: the result type, input names and defaults
       stay), the result and parameter list (`42P13`), the kernel (`42883`), the contract
       (`22023`), the restated facts (`22023`) and the defaults (`42804` not convertible, `0A000` a
       column reference, `42803` an aggregate).
     - **Types in a signature.** A **table's name is its row type** (item 1): a composite of its
       columns by name and type, met by a whole-row reference of the table (an anonymous record,
       composite.md §10.4, matched by its field types) and checked against a `KernelComposite`
       shape by field name and type; an array of it is `0A000`. A type or domain of the same name
       shadows the table. A **domain-typed parameter** coerces its argument as PostgreSQL does:
       to the domain's base (with its typmod), then the domain's `NOT NULL` and `CHECK`s (`23514`),
       whether the argument is a literal, a column or the parameter's `DEFAULT`; an array of a
       domain checks each element. A **domain-typed result is not checked**, as PostgreSQL does not
       check what an `internal` or C function returns (its function-call step has no domain
       coercion; checked against PostgreSQL 18: `int4um` declared `RETURNS posint` returns `-5`).
     - **Persisted uses.** Indexes, checks and generated expressions depend on the selected
       signature ([extensibility.md §8.0](extensibility.md)). At `DROP`, a view body depends on
       the overload it currently selects ([views.md §6.3](views.md)). Defaults conservatively
       match the name across overloads. A `CHECK`, index, column default or generated column
       using the function makes `DROP FUNCTION` `2BP01` and its `CASCADE` `0A000` (DROP TYPE's precedent, composite.md §7: a
       stored expression is not dropped); a view or another definition's default makes it
       `2BP01`, and `CASCADE` drops them. `ALTER FUNCTION … RENAME TO` is `0A000` while any use
       names the function (persisted uses name it by text). A virtual generated column may not
       call a definition (`0A000`). `DROP TYPE` / `DROP DOMAIN` of a type a signature names is
       `2BP01`, `CASCADE` dropping the functions; `ALTER TYPE … ADD VALUE` on an enum a kernel
       declares by shape is `2BP01`. `DROP TABLE` of a table whose row type a signature names is
       `2BP01` ("function f(users) depends on type users", as PostgreSQL 18), `CASCADE` dropping the
       functions; an `ALTER TABLE` (`ADD` / `DROP` / `RENAME COLUMN`, `ALTER COLUMN … TYPE`) that
       leaves the row type outside a naming definition's kernel contract (a `KernelComposite`
       shape) is `2BP01`, and one a kernel over `anyelement` takes is allowed.
     - **Divergences from PostgreSQL** (ledgered in `oracle_overrides.toml`). Persisted uses and
       signatures name a function or a table **by text**, not by an object id, so jed refuses what
       would leave that text stale: (1) `DROP FUNCTION … CASCADE` is `0A000` when a `CHECK`,
       index, column default or generated column calls the function, where PostgreSQL drops them
       (DROP TYPE's precedent, composite.md §7); (2) `ALTER FUNCTION … RENAME TO` is `0A000` while
       any use names the function, where PostgreSQL renames it under its uses; (3) `ALTER TABLE …
       RENAME TO` is `0A000` while a signature names the table's row type, where PostgreSQL's
       signature follows the rename. A table row type is also matched by its field types, so a
       whole-row reference of another table with the same column types is accepted where
       PostgreSQL's distinct row types would not be.
     - **Tiers.** The file's definitions follow the preloaded functions in the registry; a tie
       between a preloaded candidate and a file one goes to the preloaded one (D1), and a file
       definition with a preloaded call form's exact slots is masked by it.
     - **Missing kernels.** A definition whose kernel is absent, or registered at another version,
       loads; its calls are `XX002` at execution (never at `CREATE` time, nor at open).
     - **Not built here.** Temporary (`pg_temp`) definitions; `SET SCHEMA` (`0A000`); a
       definition's `SECURITY`, `SET`, `PARALLEL` and `SUPPORT` options and `OUT` parameters
       (`0A000`). `ROWS` and `SETOF` / `TABLE` results came with step 4's item 1, `WINDOW` with
       item 5 (§3.4).
   - **D12b**: `CREATE OPERATOR`, `CREATE AGGREGATE` and `CREATE CAST`. *Built 2026-12-09*: corpus `ddl/create_operator_jed.test`,
     `ddl/create_operator_facts_jed.test`, `ddl/create_operator_tx_jed.test`,
     `ddl/create_aggregate_jed.test`, `ddl/create_aggregate_host_jed.test` and
     `ddl/create_cast_jed.test`, `ddl/create_definition_types_jed.test`; capabilities `ddl.create_operator`, `ddl.create_aggregate` and
     `ddl.create_cast`; format v77 (catalog groups 12, 13 and 14, format.md *Operator entry*,
     *Aggregate entry*, *Cast entry*); grammar.md §63. As built:
     - **The registry view.** A database's operators, aggregates and casts are bound into its view
       of the registry after the preloaded ones, once per catalog generation, and resolve as the
       preloaded tier's do (`RegisterOperator`, `RegisterAggregate`, `RegisterCast`). A preloaded
       entry with the same key masks the file's (D1). Each names its functions by name and exact
       argument types, found among the preloaded functions and then the file's definitions (a
       definition by its parameters' spellings), and its types by their spellings.
     - **Signature types.** An operand, argument, state, source or target type is any type D12a's
       `CREATE FUNCTION` takes as a concrete parameter: a built-in scalar, a host type, an enum, a
       composite, a domain, a table's row type, or an array of any of these. A pseudo-type is
       `0A000` for an operator or cast (an aggregate's may be polymorphic since step 4, §3.4
       item 3). An operator or aggregate over a database type binds
       its function's catalog slots as a call does: a domain operand or argument is coerced to the
       domain, its checks included, and an aggregate keeps its catalog argument, state and result
       types (a domain state's `INITCOND` is checked at `CREATE`, `23514`). A cast between two
       signature types joins the registered casts; one over a database type is kept in a list of
       catalog casts matched by type, consulted before the registered ones in an explicit cast, an
       assignment (a column of the target type, a container's element) and an implicit conversion
       of a host function's or operator's argument. A cast to or from a domain is created and never
       applied, PostgreSQL's effective behaviour (it warns "cast will be ignored because the source
       data type is a domain"; jed has no warnings). Implicit catalog casts do not reach a built-in
       function's or operator's arguments or a comparison, which resolve without the registry.
     - **`CREATE OPERATOR`.** `FUNCTION` (or `PROCEDURE`) names a function over exactly the operand
       types (`42883`); omitting `LEFTARG` makes a prefix operator, and omitting `RIGHTARG` is
       `42P13` (PostgreSQL 14 removed postfix operators). A symbol that is not an operator is
       `42601`, a closed comparison or pattern symbol (D8) is `0A000`, and a prefix form of a symbol
       the grammar parses only as infix (`+`, `*`, `<`, …) is `0A000`. An existing operator of the
       symbol and types, or a built-in operator that accepts them, is `42723`, as
       `RegisterOperator`'s rule is. The facts are checked as `RegisterOperator` checks them
       (extensibility.md §4.2.2): `NEGATOR` and `RESTRICT` need a `boolean` result, `COMMUTATOR` a
       binary operator, and an operator is not its own negator (`42P13`); `RESTRICT` names a class
       (`match`, `matching`, `opaque`; another name is `22023`). An unknown attribute is `42601`, and
       `JOIN`, `HASHES`, `MERGES` and `CREATE OPERATOR CLASS` / `FAMILY` are `0A000`.
     - **Shells.** PostgreSQL creates a shell operator for a `COMMUTATOR` or `NEGATOR` that does not
       exist yet and fills it in when the operator is created. jed stores the partner's name on the
       declaring operator (a link with no operator behind it is inert) and, when an operator of
       that symbol and the matching types is created, links the two both ways, rewriting the
       earlier operator's stored definition. A partner already linked to another operator is
       `42P13`. `DROP OPERATOR` clears its partners' links, as PostgreSQL's does.
     - **`CREATE AGGREGATE`.** `SFUNC` names a function over `(STYPE, args…)` (`42883`) returning
       `STYPE` (`42804`); `FINALFUNC` one over `(STYPE)`, whose result is the aggregate's. A
       function with a prepare hook is `0A000`; an engine kernel's function is allowed, evaluated as
       its built-in node is. *As built in step 4 (§3.4 item 3, format v78):* each function's own
       strictness and volatility apply (a non-strict transition sees `NULL` arguments and a `NULL`
       state, PostgreSQL's fold), `name(*)` declares an aggregate over no arguments, the
       moving-aggregate attributes and `COMBINEFUNC` are accepted, and the rest of this paragraph
       describes the strict case. The semantics are PostgreSQL's strict transition: a `NULL`
       argument row is skipped; without `INITCOND` the first non-null argument becomes the state,
       so the first argument type must be `STYPE` (`42P13`, PostgreSQL's rule); a group with no
       state is `NULL` and the final function is not called on it. `INITCOND` is read as a string literal of `STYPE` (a host
       type's input), at `CREATE` time and when the definition is bound; a zone-less `timestamptz`
       reads as UTC, where PostgreSQL reads it in the session's zone. **Cost**: each step charges
       the transition function's declared cost as a host aggregate's step charges its own (an
       engine kernel's node charges what it charges), and a final function's call charges its
       declared cost once per group. One kind per name (D10): a function's name is `42723`, and a
       built-in aggregate's name may take new argument types, as `RegisterAggregate`'s may. `OR
       REPLACE`, the old `BASETYPE` syntax, `VARIADIC`, ordered-set (`ORDER BY` in the argument
       list), serial, `SORTOP` and `PARALLEL` options are `0A000` (`*`, the moving-aggregate options
       and `COMBINEFUNC` are built in step 4, §3.4 item 3).
     - **`CREATE CAST … WITH FUNCTION f[(type)]`** in the three contexts (default explicit, `AS
       ASSIGNMENT`, `AS IMPLICIT`). The function takes the source exactly (a domain source: its
       base) and returns the target (`42P17`, also for a cast of a type to itself); a bare name with
       several overloads is `42725`.
       `RegisterCast`'s rules hold: an engine kernel's function or a prepare hook is `0A000`, a pair
       that already has a cast (preloaded, built-in or the database's) is `42710`, and an implicit
       cast between two built-in types is `0A000`. `WITHOUT FUNCTION` and `WITH INOUT` are `0A000`. A
       file cast applies wherever a registered cast of its context does (arg-coercion.md §4.2).
     - **Dependencies.** A persisted use (a `CHECK`, default or generated expression, index key
       or predicate, domain check, function `DEFAULT` or view) is stored text. On use,
       v91 restricts scalar resolution for indexes, checks and generated expressions to the
       overloads selected at admission ([extensibility.md §8.0](extensibility.md)). Views stay
       late-bound. Their resolution includes the selected operator and aggregate signatures
       ([views.md §6.3](views.md)), even when their rendered plans are identical.
       `DROP` of an operator, aggregate or cast
       re-resolves every persisted use without the dropped definitions; one whose resolution
       changes (an error, another operator, or a fallback such as the I/O cast) is a dependent:
       `2BP01`, with `CASCADE` dropping the views and `0A000` for a stored expression, as D12a's
       `DROP FUNCTION`. `DROP FUNCTION` of a function an operator, aggregate or cast names is
       `2BP01`, `CASCADE` dropping them; `ALTER FUNCTION … RENAME TO` is `0A000` while one names it.
       `DROP TYPE`, `DROP DOMAIN` and `DROP TABLE` of a type an operator's, aggregate's or cast's
       signature names is `2BP01`, listing it as PostgreSQL does, and `CASCADE` drops it; `ALTER
       TABLE … RENAME TO` is `0A000` while one names the table's row type, as for D12a's functions;
       `CREATE OR REPLACE FUNCTION` re-checks the aggregate and cast requirements (`0A000`). A
       preloaded operator, aggregate or cast is the system's (`2BP01` on `DROP`); `DROP AGGREGATE` of
       a function is `42809`, and `DROP FUNCTION` of an aggregate is `42809`.
     - **Gates.** Each statement is DDL under `allow_ddl` (`42501`). `allow_host_kernels` is **not**
       transitive: it gates binding a host kernel in `CREATE FUNCTION`, and an operator, aggregate
       or cast over a function (preloaded or defined) needs `allow_ddl` alone, since the function's
       binding was already permitted.
     - **Loading.** A malformed entry, or one naming a type no catalog or environment has, is
       `XX001`. An entry whose function the environment lacks loads inert: it is listed by
       introspection, and SQL finds no such operator, aggregate or cast.
     - **Introspection.** `jed_operators`, `jed_aggregates` and `jed_casts` (introspection.md
       §5.7–§5.9), each with a `definition` that recreates the row. A dump writes types, then
       functions, operators, aggregates and casts.
     - **Divergences from PostgreSQL** (ledgered in `oracle_overrides.toml`): a pseudo-type
       operator or cast type, and a polymorphic aggregate's moving implementation; `RESTRICT` as a
       class; an unknown attribute `42601` (PostgreSQL warns); a built-in
       operator that accepts the types `42723`; `DROP CAST` with dependents `2BP01` (PostgreSQL's
       uses reference the function, so its `DROP CAST` has none); `CASCADE` not dropping stored
       expressions; `INITCOND`'s UTC reading. EXPLAIN renders a prefix operator `(!! #0)`.
   - Step 6 then registers the built-ins as preloaded definitions, as planned.
     Step 7's dependency items are largely subsumed by definitions carrying their own.
   - `LANGUAGE sql` stays deferred (functions.md §13), but becomes a small step on top.

**The cost.**
- A new persisted catalog object and its format bump, and the DDL around it: `OR REPLACE`
  against existing dependents, `RENAME`, `DROP … CASCADE`.
- A second tier in resolution, and dependency checks on `DROP TYPE` and `ALTER TYPE`.
- A new envelope capability, and jed-only corpus coverage of the definition DDL (the calls a
  definition serves stay oracle-checkable where a built-in does the same).
- A host that only wants Model B's shape keeps it unchanged through the preloaded tier.

**Sub-questions, all settled 2026-12-09.**
- (a) *Settled 2026-12-09: preloaded only.* An extension's definitions reach a database by being
  preloaded on the environment, as `RegisterFunction` does today. An application that wants
  definitions in one database writes them in its own migrations (`CREATE FUNCTION … AS
  'myapp.x'`), so no extension machinery is needed for that. `CREATE EXTENSION` stays `42601`.
  Installable, versioned extension scripts (`CREATE EXTENSION`, `ALTER EXTENSION UPDATE`) are not
  built; they can be added later without changing this, since an installed definition would be a
  file definition with a version tag.
- (b) *Settled 2026-12-09:* one boolean, `allow_host_kernels`, defaulting to `allow_ddl`'s value;
  no allow-list, since only a kernel registered by name is visible to SQL (item 5).
- (c) *Settled 2026-12-09:* a definition's facts are its kernel's, restated or omitted, never
  changed (`22023`); `LEAKPROOF` spells `traps = false`; `preserves_equality` has no SQL spelling;
  `CREATE OPERATOR` declares its own `COMMUTATOR`, `NEGATOR` and `RESTRICT` class (item 2). The
  same rule reaches the preloaded tier: a preloaded definition naming an engine kernel no longer
  weakens its facts, so step 2b's "weaker facts are honored" path is removed in all three cores
  (*built 2026-12-09*).
- (d) *Settled 2026-12-09:* kernels keep jed's names; they do not also answer to PostgreSQL's
  `prosrc` names. Definition DDL is jed surface.
- (e) *Settled 2026-12-09:* a SQL `DEFAULT` is any expression, as in PostgreSQL.
- (f) *Settled 2026-12-09:* one language, `internal`, for jed's kernels and a host's alike (item 2).
  Open only if a jed-specific name (`LANGUAGE kernel`) is preferred to PostgreSQL's.

**Alternatives.**
- **Model B unchanged, with name-plus-shape slots** (§8 item 6): one tier and no new DDL. But a
  migration still cannot add a function, and database types bind only at each call.
- **Registering after the database opens**: the environment becomes per-file and mutable, and a
  database created and migrated in one session must be reopened. Rejected in discussion.
- **PostgreSQL's model in full, with no preloaded tier**: every database would carry the built-ins
  and every extension in its file, contrary to D5, and an extension would need a script in every
  database.

**Decided 2026-12-09**, with sub-questions (a)–(f) as settled above. Model B survives as the
preloaded tier (item 4).

**Later decisions (2026-12-11), from §7 step 6c item 6** (the 5b exceptions revisited):
- **C1.** A host type may claim the `float32`, `float64`, `decimal`, `interval` and `jsonb` classes
  now and name their codecs, with host value forms in all three host APIs (§8 item 3; layout-classes
  §14 item 5). Built as sub-step 6d.
- **C2.** A host type's input may read the session (time zone, casing table, transaction clock)
  through D4's context, declared `stable` and treated exactly as `timestamptz`'s literals and casts
  are: no plan-cache folding of a literal that consulted it, `42P17` in an index expression or
  predicate, the `nonimmutable` flags. Every declared volatility stays honest: jed does not copy
  PostgreSQL's few deliberate mis-statements (an IMMUTABLE declaration on what reads the session),
  and each found is recorded for the user's decision (6c). Built as sub-step 6c. host-types §5.1's
  pure-input rule changes to allow it.
- **C3.** Every missing cast is `42846` *cannot cast type S to T*, as PostgreSQL: the strict-matrix
  `42804`, the `0A000` deferral of a cast PostgreSQL lacks too, and the `castRefusal` pin retire in
  every core. Built as sub-step 6a.
- The analysis's set A is taken: A-1 dissolves the family binding for non-role types (6b), A-2 adds a
  host typmod-aware input (6c), A-3 a stored-range check, with `time_io`'s offer (6d).

## 5. What stays different by nature

1. **The bootstrap core** (D6): the role types, listed in shared data and bound by role to fixed
   ids. They are registered through the public API, first, but no registration may rebind them.
   The rest of today's `scalarType` enum is not part of it. Two fields of a built-in type's
   registration are its scalars.toml row's and no host type's (§3.6 item 1, step 5b): its family
   binding and its inline value form. *Revisited 2026-12-11 (§7 step 6c item 6, decided):* the
   family binding stays only for the role groups (`integer`, `float`, `numeric`), the one-member
   families dissolving into exact slots (6b); the inline value form stays, since a core's value
   representation is unspecified and a host class form already meets the bar; every other
   built-in-only codec property (typmod input, session and clock inputs, the stored-range check, the
   float, decimal, interval and jsonb classes' I/O) is opened to hosts (6c, 6d), and the cast-refusal
   pin retires (6a).
2. **Grammar forms** (§3.1 item 6) and the parameterized-type machinery of arrays, ranges and
   composites, as the maintainer's goal allows. The precedence of the operator symbols the grammar
   places is a grammar form too; any other symbol, built-in or host, takes the "any other operator"
   rung (D11), as in PostgreSQL.
3. **Where kernels come from**, not who may use them (D3): engine kernels are compiled into the
   core, and jed vouches for them being pure, metered and byte-identical across cores
   (layout-classes §12 item 3); a callback is the registrant's code and the registrant's
   responsibility. Either registrant may name either kind.
4. **Catalog rows register by an internal call** (step 6a, until 6c). *Retired for the function
   rows an engine kernel implements (6c item 3, all cores):* they register
   through `RegisterFunction` and their calls resolve through the host matcher; their catalog rows
   stay data that the resolver hooks, collation derivation and a host argument's slot conversion
   read. *Retired for the operator and aggregate rows (all cores):* they register through
   `RegisterOperator` and `RegisterAggregate`, and every built-in operator and aggregate call
   resolves through the operator or aggregate matcher (§8 item 20 (a)); the window rows and the
   hand-resolved aggregates still register by the internal call. `registerBuiltins` registers
   each catalog.toml row into the reserved component's tier through an internal registration, not
   `RegisterFunction`, `RegisterOperator` or `RegisterAggregate`. A row names no kernel: its
   evaluation arm is the engine code its name and slots select, which no public registration can
   name until kernels.toml names every row's arm (6c). The row is still a registration that every
   reader reaches through the registry. Only its registration call and its kernel binding differ.
5. **Names registered with a resolver hook** (step 6b, each until it retires). A name the
   signature language does not yet state for a catalog row (§7 step 6b's inventory) is registered
   with a provisional resolver hook (§3.1 item 7), an engine kernel that types the call itself. The
   registry owns the call; the hook's typing rules are the dedicated resolver's, which no host
   registration can name or reproduce until the signature language covers it (§8 item 11).

## 6. Determinism, cost and safety

- **Cost.** Registering a built-in through the public API changes no charge: an engine kernel charges
  what it charges today. The one deliberate cost change is D7's fold rule, a pin change made in all
  three cores in §7 step 1; any other step that would move a corpus cost is wrong by construction
  (D9).
- **Determinism.** Registration order is fixed by `registerBuiltins` and by the host's call order;
  resolution reads no map iteration order (CLAUDE.md §8). `registerBuiltins` is generated from
  shared data, so every core registers the same entries in the same order.
- **Untrusted SQL (CLAUDE.md §13).** jed's own registrations keep their guarantees because their
  engine kernels are jed's code, held by the corpus, and keep them when a host names the same
  kernel. A callback gains the means to be metered (§3.2) but the guarantees still bind jed's
  surface only.

## 7. Delivery order

Each step is independently testable, lands in all three cores, and changes no corpus result or
cost unless it says so. Benchmarks per layout-classes' bar.

0. **Consistency fixes** (§3.8, §3.3 items 2, 7, 8): unreachable host overloads and one kind per
   name (D10), the reserved function component, the FROM-only names, plan-time constants,
   collation by result type, the `EXPLAIN` label. No new API beyond the label. *Built 2026-12-09*
   (corpus `types/host_consistency_jed.test`); `WithCrossCore` removed; the B-tree half of
   plan-time constants left open (§8 item 5).
1. **Declared properties** (§3.3 items 1, 3–6; §3.5 item 1), with D2 and D7. The built-ins' values
   come from the catalog fields they already have. D7 changes planner.md §3.7's admitted kinds to
   every immutable call and re-pins the corpus costs and `EXPLAIN` output that folding moves, the
   one step here that changes corpus costs. Split in two: **1a** (§3.3 items 1 and 3, §3.5 item 1:
   declared `traps` and `preserves_equality`, D7's fold rule) is *built 2026-12-09*; **1b** (§3.3
   items 4–6: discard safety and the lanes, estimator facts, commutator and negator) is *built
   2026-12-09*, with the set-returning function's cardinality deferred to step 4.
2. **Kernel context, NULL handling and the engine-kernel catalog** (§3.2 items 1–2 and 5; §3.1
   item 3), with D3 and D4. The first named kernels are the ones a host type of an existing layout
   class can reuse (the integer arithmetic, the text functions). Split in two: **2a** (§3.2 items
   1–2, §3.1 item 3, D4: the kernel context, non-strict registration, size-scaled cost) is *built
   2026-12-09* (corpus `types/host_context_jed.test`, capability
   `host.kernel_context`); **2b** (§3.2 item 5, D3: the engine-kernel catalog) is *built
   2026-12-09* (corpus `types/host_engine_kernels_jed.test`, capability
   `host.engine_kernels`).
3. **Signature language** (§3.1 items 1–5; §3.2 items 3–4), in three parts:
   - **3a** (§3.1 items 1–2): family, polymorphic and container slots and result rules. *Built
     2026-12-09* (corpus `types/host_signature_jed.test` and the oracle-checked
     `types/host_signature_builtin.test`, capability `host.generic_signatures`); the composite,
     enum and domain fixed slots wait on §8 item 6. No built-in resolver migrates.
   - **3b** (§3.1 items 4–5): named parameters, defaults, `VARIADIC`, and adapting a bare literal
     into a non-scalar slot. *Built 2026-12-09* (corpus
     `types/host_call_notation_jed.test`, capability `host.call_notation`); `VARIADIC "any"` moved to
     3c with the typed kernels it needs. No built-in resolver migrates.
   - **3c** (§3.2 items 3–4): typed kernels and prepare hooks, and `VARIADIC "any"` (§3.1 item 4),
     which needs the typed kernels. *Built 2026-12-09* (corpus
     `types/host_typed_kernels_jed.test`, capability `host.typed_kernels`). No built-in resolver
     migrates.
   Under D12 (decided) 3a and 3b's resolution serves SQL definitions and their builder API serves
   the preloaded tier; 2b's weaker-facts path is removed (D12 sub-question c; *built 2026-12-09*
   in all three cores: a differing declared fact is `22023`); D12a and D12b follow
   3c (§4 D12 item 7).
4. **Kinds** (§3.4 items 1–5 and 8), each its own sub-step. Item 8, generic operator lexing (D11),
   depends on no other step and landed first (**built**, all three cores): it changes which SQL
   lexes, with its corpus entries oracle-checked (`expr/operator_lexing.test`) and a host operator
   under a new symbol in the `layouts` test extension (`types/host_generic_operator_jed.test`).
   Items 2 (prefix operators) and 3 (aggregate extras, format v78) are **built** (2026-12-09);
   their `layouts` additions are listed in
   extensibility.md §4.2.2 and §4.2.3.
   Item 1, set-returning functions, is **built** (2026-12-09): host set functions, named set kernels and `RETURNS SETOF` / `RETURNS TABLE`
   definitions with `ROWS` (format v79), as §3.4 item 1 describes; corpus
   `types/host_set_returning_jed.test` and `types/create_function_set_jed.test`.
   Item 5, window functions, is **built** (2026-12-09): host window functions, named window kernels and `CREATE FUNCTION … WINDOW`
   definitions (format v80), as §3.4 item 5 describes; corpus `types/host_window_jed.test`,
   `types/create_function_window_jed.test` and `resource/query_memory_host_window_jed.test`.
   Item 4, ordered-set and hypothetical-set aggregates, is **built** (2026-12-09): host ordered-set aggregates and ordered-set `CREATE AGGREGATE`
   (format v81), as §3.4 item 4 describes; corpus `query/host_ordered_set_jed.test`,
   `ddl/create_aggregate_ordered_set_jed.test` and the two `resource/query_memory_host_ordered_set*`
   files.
5. **Casts and types** (§3.5, with item 5's cast ownership; §3.6 items 1–3 and 5): the role list
   in `scalars.toml` (D6); preloaded types and casts through `RegisterType` and `RegisterCast` naming engine kernels, role
   types first; one registry seeded by `registerBuiltins`; the non-role `scalarType` members
   retired one type at a time; D9's one algorithm (categories and preferred flags on every type,
   coercion costs on implicit casts, `func_select_candidate` and `select_common_type`), with
   compare.toml's `[[promotion]]`, `[[comparable]]` and value `[[arg_coercion]]` rows derived and the
   pairwise verify.rb cross-check proving the corpus unchanged (D8, D9). functions.md §9.1,
   arg-coercion.md and host-types.md §2.4 and §6.2 change with it.
   **5a built** (2026-12-09; no format change): the role
   list and `role` field in scalars.toml (D6; `f32` included), `f64` and `timestamptz` not
   preferred; coercion costs on casts.toml's implicit casts; compare.toml's `[[promotion]]` and
   `[[comparable]]` rows cross-checked as derived (verify.rb check 24: per ordered type pair, the
   comparison type is the cheapest implicit cast's target and `select_common_type` over the casts
   and categories is defined exactly where the rows say comparable; the `jsonb` rows the engine
   already honoured were added); the unknown-argument rule is `func_select_candidate` over slot
   categories for built-in and host candidates alike (check 25 proves it equal to the old family
   rule over the catalog); built-in common types come from `select_common_type` over the cast data
   (Go `commonBuiltinScalar`); §3.5 items 2–5 as built above. The derivation needed no special
   case; the corpus moved only where cast ownership and the new host-cast cases change it.
   **5b built** (2026-12-09; no format change): §3.6 items
   1–3 as built above — `registerBuiltins` registers every built-in scalar type through
   `RegisterType`, the role types first, each naming its type codec from kernels.toml's
   `[[codec]]` table; each built-in's entry is one process-wide object with its constant id; the
   empty component is reserved to that routine; a host type may name an offered codec. No corpus
   result moved. §3.6 item 5 moves to step 6 (§8 item 9).
   Two bootstrap exceptions (§5) remain from 5b: a type's family binding and its inline value form
   are a built-in's own fields, never a host's, since a family's catalog rows run the engine's code
   over that family's inline values; step 6, which registers those rows, revisits both.
6. **Functions and operators through the registry**: catalog.toml codegen emits `registerBuiltins`
   calls instead of resolver tables; resolution reads only the registry, tiered by component
   (D1); dedicated resolvers become resolver hooks (§3.1 item 7), then retire one by one as step
   3's language covers them. Then §3.6 item 5: each non-role `scalarType` member retires in one
   move once no catalog row names it as a type token (§8 item 9). In three parts, each changing no
   corpus result, cost, `EXPLAIN`, estimate or error, and no format:
   - **6a, one registry.** catalog.toml's Go codegen emits the body of a registration routine — one
     call per `[[operator]]`, `[[aggregate]]`, `[[set_returning]]` and `[[window]]` row and per
     hand-resolved name — in place of the package-level tables the resolvers scanned.
     `registerBuiltins` registers the rows, as the reserved component's tier, after the built-in
     types. Like the types' entries (§3.6 item 2), the tier is built once per process and the same
     tier is registered into every builder, so building an environment does not grow with the
     catalog. Every reader asks the statement's registry: overload lookup, the coercion pass,
     the name questions (a name's kind under D10, aggregate and window detection, `VARIADIC`, the
     hand-resolved and set-returning names) and the operator facts. A place with no environment
     asks the process-wide built-in registry (§2). The tier is indexed by name and symbol, so a
     lookup is a map probe and no longer a scan of every catalog row. Resolution is stated by
     tier: the reserved component first, then the host registrations, then the database's
     definitions (D12 item 4). Ordering the host registrations among themselves by component
     (D1 items 2 and 3) is not part of 6a. Built, it moved two corpus results, so it waits on
     §8 item 10; until then the host registrations are one tier and a tie between two of them
     stays `42725`. A registered row still binds the evaluation arm or node it bound
     before, so nothing pays for the move. **Bootstrap exception (§5 item 4):** a catalog row is
     registered by an internal call, not a public `Register*`, because its kernel is the engine arm
     its name and slots select, not a named kernel. 6c retires the exception.
     *Built 2026-12-09.* The generated file holds
     the rows as static data and `registerCatalogRows`, which registers them into the tier
     (`reserved_tier.go`); `builtinTier` builds the tier once per process. No reader outside the
     registration touches the generated arrays, and a unit test enforces that. No corpus result,
     cost, `EXPLAIN`, estimate or error moved. Planning a statement of about 50 built-in calls got
     22% faster; building an environment and creating a database did not measurably change.
   - **6b, resolver hooks.** Each name a dedicated resolver owns (§1 finding 1: `lower`/`upper`,
     `date_trunc`, the array, range, regex, JSON and `make_*` functions, …) is registered under the
     reserved component with a named, provisional resolver hook (§3.1 item 7) in place of the
     resolver's place in the dispatch chain, so the registry alone answers what owns a call. Each
     hook then retires once steps 3a–3c's language states its function and the name's rows register
     as plain signatures. The two differences step 3c left to this step (a bad constant regular
     expression raises at resolve, a bare literal in an `"any"` slot) are settled per name as each
     moves.
     *Built 2026-12-10; no format change.* kernels.toml gains
     a `[[resolver_hook]]` table of 28 hooks — 20 for a call in an expression, 8 for a
     set-returning call in `FROM` — each naming the reserved component's function names it is
     registered with (the range-constructor hook serves every range type's name and alias, read from
     ranges.toml) and what retires it. Codegen emits the rows (`resolverHookRows`); building the
     reserved tier registers each name to its hook, and resolution asks the statement's registry for
     the call's hook in place of the dedicated resolvers' name chain (`resolveFuncCallByName`) and
     name switch (`resolveSRF`). The binding of a hook name to the resolver it runs is hand-written,
     as a kernel's binding is, and checked at start-up in both directions. verify.rb check 27 holds
     the table: every VARIADIC or polymorphic catalog row, every `[[set_returning]]` row and every
     `hand_resolved_functions` name has a hook, except the names below. A hook keeps its resolver's
     prologue (named notation `42883`, `*` `42601`, a column-definition list `42601`) and may decline
     an arity it does not take (`div`, `gcd`, `lcm`, `mod`, `width_bucket`), which leaves the call to
     the generic catalog path as before; the hand-routed host-argument retry (§3.8 item 1) is
     unchanged. A hook runs by a switch on its id, a direct call, so its arguments escape no further
     than before. No corpus result, cost, `EXPLAIN`, estimate or error moved. Planning a statement of
     34 hooked calls, planning seven hooked set-returning functions and executing hooked calls over
     2000 rows each changed by under 1.5% with identical allocations (Go micro-benchmarks
     `BenchmarkPlanResolverHookCalls`, `BenchmarkPlanResolverHookSRF`,
     `BenchmarkExecResolverHookCalls`, base and after alternating).

     **Not hooked.** The grammar forms `merge_action()` and `GROUPING(…)` (§3.1 item 6, §5 item 2);
     `generate_subscripts` and `string_to_table`, names reserved for set-returning functions no core
     resolves yet (functions.md §10); and the aggregates the aggregate resolver types by name — the
     ordered-set `mode`, `percentile_cont`, `percentile_disc`, the hypothetical-set `rank`,
     `dense_rank`, `percent_rank`, `cume_dist` and the object aggregates `json[b]_object_agg[_unique]`
     — whose kind the registry already answers (D10) and whose typing step 4's host aggregates state
     (§3.4 items 3 and 4), so they move with the aggregate rows in 6c (done in 6c item 1 (c): each
     binds an aggregate kernel, its resolver kept for its typing). The operator resolvers (`||`,
     the JSON, range, regex and containment operators) type catalog operator rows, not names.

     **Inventory.** Each hook's class: **A**, the signature language of steps 3a–3c states its
     names' function as a host registration; **B**, it needs a capability that language lacks.
     - **A:** `resolve_variadic_any`'s `concat`, `concat_ws`, `format`, `num_nulls`, `num_nonnulls`
       (`VARIADIC "any"`, typed kernels); `resolve_make_datetime`'s `make_date`, `make_time`,
       `make_timestamp` (named parameters); `resolve_lower_upper`; `resolve_jsonb_set`;
       `resolve_json_object`; `resolve_jsonpath` (named parameters, constant defaults, a jsonpath
       literal adapting as a value); `resolve_enum_support` (`anyenum`, typed kernels);
       `resolve_array_text`; `resolve_array`; `resolve_range`; `resolve_range_constructor`;
       `resolve_regexp` (prepare hooks); `resolve_div`, `resolve_gcd_lcm`, `resolve_width_bucket`,
       `resolve_mod` (family and fixed slots, a `promoted` result); and in `FROM`
       `resolve_regexp_set`, `resolve_json_each`, `resolve_json_elements` and `resolve_jsonpath_set`
       (§3.4 item 1's set functions with 3b's and 3c's features). Step 6c item 4 retires them
       (item 4 lists those retired in Go so far) or keeps one whose conversion would move an
       observable or that needs a capability the signature language lacks yet, with the reasons
       item 4 gives.
     - **B, argument-sensitive volatility and dependency classes (§3.3 item 9):** the json builders
       of `resolve_variadic_any` and `resolve_json_image`'s `to_json`, `to_jsonb`, `array_to_json`,
       `row_to_json` (not immutable over a `timestamptz`, index-dependencies.md); `make_timestamptz`;
       `resolve_timezone` and `resolve_date_trunc` (an index records the zone argument); and
       `generate_series`'s `timestamptz` forms. `json_scalar` is also the `JSON_SCALAR(expr)` grammar
       form.
     - **B, a default on a family slot** (step 3b refuses one, `0A000`): `resolve_make_interval`.
       PostgreSQL types its parameters `int4` and the built-in row the integer family; exact `i32`
       slots would turn an `i64` argument into `42883`.
     - **B, a set function's cardinality computed from its constant arguments** (a declared `ROWS`
       is a constant): `resolve_generate_series`.
     - **B, a set function returning a composite's fields** (`SETOF anyelement` over a composite is
       `0A000` for a host, §3.4 item 1) **or typed by its column-definition list:**
       `resolve_json_populate`, `resolve_unnest`, `resolve_json_to_record`.

     **No hook retired — stopped for a decision (§8 item 11).** Steps 3a–3c state the class A
     functions as *host* registrations, which the host signature matcher resolves (call forms,
     generic binding, `VARIADIC "any"`, typed kernels, prepare hooks). A catalog row is not one: it
     is registered by §5 item 4's internal call and resolved by the catalog path, which matches
     family slots exactly and then runs the coercion pass, and knows none of those features — the
     dedicated resolvers exist for exactly them. Retiring a class A hook therefore needs the catalog
     rows resolved by the signature matcher, which the design places in 6c (rows registered through
     `RegisterFunction` naming kernels) and 6b's text assumes earlier.

     **The two step 3c differences, settled per name.**
     1. *A bad constant regular expression* raises where execution first reaches the call for
        `resolve_regexp`'s and `resolve_regexp_set`'s names and `substring`'s regex form — §3.2 item
        4's rule, built in this step (Go) on the hooks, so their later move to a prepare hook changes
        nothing. PostgreSQL compiles a `regexp_*` pattern at the function's first call: over an
        empty table `SELECT regexp_replace(x, '(', 'y') FROM t` returns no rows and `EXPLAIN` of it
        succeeds, a `NULL` argument gives `NULL`, and a `CHECK` over such a call is accepted until a
        row reaches it. An all-constant call PostgreSQL folds and raises while planning, which D7
        leaves to execution. A constant pattern that does not compile is left to the per-row compile,
        whose first row raises the same error (regex.md §5; corpus
        `expr/regexp_constant_pattern_timing.test`, oracle-checked; no existing record moved).
        Unchanged: the `~`, `~*`, `!~`, `!~*` and `SIMILAR TO` operators and `SIMILAR` `substring`
        still raise at resolve. They are operators, not 6b's names, and PostgreSQL raises for them
        while planning in a restriction clause (its selectivity estimator compiles the constant
        pattern: `EXPLAIN … WHERE x ~ '('` raises over an empty table) and at the first call
        elsewhere. A jsonpath function's bad constant path stays a resolve-time error: it is a
        literal's input as `jsonpath`, which PostgreSQL raises in parse analysis
        (`jsonb_path_exists(x, '$$bad')` over an empty table raises).
     2. *A bare string literal in an `"any"` slot* is `text` for every built-in `"any"` name
        (`concat`, `concat_ws`, `format`, `num_nulls`, `num_nonnulls`, `json[b]_build_*`), as they
        already read it. PostgreSQL passes it as `unknown`, which each renders and counts as text
        (`json_build_object('a', 'b')` is `{"a" : "b"}`, `num_nulls('a')` is 0); only `pg_typeof`,
        which jed lacks, observes the type. No result moves.
   - **6c, rows name kernels; types by entry.** kernels.toml grows to name each catalog row's arm,
     and `registerBuiltins` registers the rows through `RegisterFunction`, `RegisterOperator` and
     `RegisterAggregate` naming those kernels, which retires 6a's bootstrap exception. A row's
     types then resolve to registered entries rather than `scalarType` tokens (§8 item 9 (a)),
     which lets §3.6 item 5 retire the non-role `scalarType` members. The two step 5b bootstrap
     exceptions (family binding, inline value form) are revisited here. Each sub-step below lands
     alone, Go first with Rust and TypeScript following, and changes no corpus result, cost,
     `EXPLAIN`, estimate, error or format; each that touches resolution or evaluation is measured
     against the resolve and execution benchmarks, base and after alternating.
     1. **Row kernels (data).** kernels.toml names the engine arm of every catalog row no resolver
        hook types, kind by kind: (a) the scalar function rows, (b) the operator rows (arithmetic,
        comparison, logical, null tests, `||`, containment), (c) the aggregate, set-returning and
        window rows. A kernel's `builtin` list names the rows it implements, by exact argument
        types (`abs(i16)` is `int16_abs`) or as a whole row by its argument families (`sqrt(float)`
        is `float_sqrt`); verify.rb checks that every such row's argument-type tuples are each
        implemented by exactly one kernel whose contract and facts are the row's. Each core binds a
        row by its kernel, so the hand-written name switches that chose a row's arm
        (`scalarFuncID`, the operator node choice, `aggregatePlan`) retire into the kernel binders.
        A new row kernel is **not yet offered** to a host (kernels.toml `host = false`, as an
        unoffered codec is, §3.6 item 1): some read state a host registration's path does not set
        up (a sequence function's view dependency, a regular expression's resolve-time compile), and
        a row kernel is offered once item 3 routes its row through the public path, where the corpus
        exercises that path for it.
        *(a) built (2026-12-10).* 157 new kernels name the
        arms of the 175 scalar function rows no hook types (verify.rb check 28); each row's kernels
        attach to it when the reserved tier is built (`operatorDesc.kernels`), `scalarFuncID` is
        deleted, and a row's call binds the kernel at its argument types through the binder a
        registration would use (the `substring` regex and `SIMILAR` overloads included). An
        unoffered kernel is `0A000` from `NewEngineKernelFunction`, `NewEngineKernelCast` and
        `CREATE FUNCTION … LANGUAGE internal`, and `EngineKernels` lists only offered kernels. No
        corpus entry moved; the plan benchmark moved within noise (about +1.5%, one allocation per
        statement).
        *(b) built (2026-12-10).* 151 new kernels name the arms
        of the 158 operator rows (the integer arithmetic and text `||` kernels already named theirs):
        the connectives, the comparisons per family, `LIKE` / `ILIKE` and the regular-expression
        matches, the null tests, arithmetic per family and each mixed temporal pair, `||` and the
        array and range containment, positional and set operators. An operator row over a family
        pair runs its kernel at every pair of member types (§8 item 14), so check 28 counts those
        tuples; a polymorphic row's kernel takes **polymorphic slots** (`{
        polymorphic = "anyarray" }`, the pseudo-types a host signature spells, §3.1 item 2), which no
        registration's type meets. Each core binds an operator's node through its row's kernel at the
        types the row runs at (a bare `NULL` operand taking the row its sibling and the result
        select); a comparison or `IS [NOT] DISTINCT FROM` over a type no row names (`date`, `time`, an
        enum, `jsonb`, an array, a composite, a range, a host type, `bpchar`) keeps comparing by the
        type's order (D8), and PostgreSQL's `anynonarray || text` forms and `SIMILAR TO`, which have
        no row, build their nodes directly. The negated forms with no row of their own (`NOT LIKE`,
        `!~`) negate the bound node. No corpus entry moved; the operator-dense plan benchmark
        (about fifty operators) is about 3–4% slower, roughly 120 ns an operator for the kernel lookup
        and the binder call, with no added allocation; execution is unchanged.
        *(c) built for the window rows (2026-12-10); the aggregate rows' kernel is decided
        (§8 item 12 (a)) and being built.* 15 **window kernels** (kernels.toml
        `window = true`, PostgreSQL's `prokind = 'w'`, a host window kernel's shape,
        extensibility.md §4.2.10) name the arms of the 11 `[[window]]` rows, one per call form as
        PostgreSQL's `pg_proc` has one internal function per form (`lag(value)` is `window_lag`,
        `lag(value, offset)` `window_lag_with_offset`, `lag(value, offset, default)`
        `window_lag_with_offset_and_default`, PostgreSQL's `prosrc` names). A kernel's builtin entry
        names its row and the form's families (the row's `arg_families` with its `args` shape's
        integer offset or position and default); the row's `any` value and `same_as_input` result
        are the `anyelement` slot; its facts are the row's errors and `frame_sensitive`, immutable
        and strict as PostgreSQL declares them (strictness has no effect on a window call), and its
        cost `window_result`. Check 28 now also holds that every call form of every window row has
        exactly one window kernel. Each core binds a window call by the kernel of its form, which
        gives the window plan and the result type (a fixed one, or the value's); the hand-written
        choice of the plan by name is gone, the arguments are still typed by the row's shape with
        the same errors, and the window stage is unchanged (D3). The `[[set_returning]]` rows are
        all typed by `FROM` resolver hooks (6b), so they name kernels when their hooks retire
        (item 4). The aggregate rows' kernel waited on a decision (§8 item 12). No corpus entry
        moved; planning twenty window calls and executing six over 2000 rows changed within noise
        (planning slightly faster, identical allocations).
        *(c) built for the aggregate rows (2026-12-10), as §8 item 12 (a)
        decided.* 56 **aggregate kernels** (kernels.toml `aggregate = true`,
        PostgreSQL's `prokind = 'a'`) name the arms of the 53 `[[aggregate]]` rows, each the whole
        aggregate over a state the engine keeps outside the contract: its slots are the aggregated
        arguments and the result, its facts PostgreSQL's `pg_proc` row for the aggregate
        (non-strict, as every aggregate's is — a row's NULL handling is its `null = "aggregate"`
        discipline — and its `provolatile`: `json_agg` and `json_agg_strict` stable, the rest
        immutable) with the row's errors, and its cost `aggregate_accumulate`. A row names one
        kernel, by its `arg_families`, except where its result differs by argument type, where it
        has one per type as PostgreSQL has one aggregate per type: `sum(integer)` is `int16_sum`
        and `int32_sum` (`i64`) and `int64_sum` (`decimal`), the float `sum` and `avg` rows
        `float32_*` and `float64_*`, the `bit_*` rows one per width. A kernel may implement several
        rows (`boolean_bool_and` is `bool_and` and `every`; `integer_var_samp` is `var_samp` and
        `variance` over the integer family). The `"any"` family is PostgreSQL's pseudo-type:
        `"any"` for `count`, `anyelement` where the result or the accumulation reads the type
        (`min`, `max`, `array_agg` with an `anyarray` result, the JSON aggregates); count(*) is
        `star_count` over no argument. Check 28 now also holds that every argument type tuple of
        every aggregate row (the `numeric` pseudo-family's tuples its integer, decimal and float
        members') has exactly one aggregate kernel, whose contract admits it and its result
        (`sum_widen` is `i64` over `i16` and `i32`, `decimal` over `i64`). Each core binds an
        aggregate call — in a grouped query or as a window aggregate — by the kernel of its row at
        its argument's type, which gives the accumulator plan and the result type (a fixed one, the
        argument's, or `array_agg`'s array of it, an array argument stacking one dimension deeper);
        the hand-written choice of the plan by name and result code (`aggregatePlan`) is gone, the
        overload selection, argument typing and errors are unchanged, and execution is the engine's
        own accumulators (D3). The **hand-resolved aggregates**, which have no `[[aggregate]]` row
        (the ordered-set `mode`, `percentile_disc`, `percentile_cont`, the hypothetical-set `rank`,
        `dense_rank`, `percent_rank`, `cume_dist`, and `json[b]_object_agg[_unique]`), take the same
        shape: 15 aggregate kernels, one per PostgreSQL aggregate (`percentile_disc(float8)` is
        `any_percentile_disc`, `percentile_disc(float8[])` `any_percentile_disc_multi`;
        `percentile_cont` has a numeric and an interval kernel, each with its array form), whose
        builtin entry names the function alone (`{ name = "mode" }`), so the call forms are the
        kernels' contracts. Three aggregate-only fields spell what PostgreSQL's `pg_aggregate` and
        `pg_proc` say and a host aggregate already declares (extensibility.md §4.2.11):
        `direct_args` (`aggnumdirectargs`; an ordered-set kernel's leading direct slots before its
        `WITHIN GROUP` slots), `hypothetical` (`aggkind = 'h'`) and `variadic` (the hypothetical-set
        aggregates' `VARIADIC "any"`: as many direct arguments as aggregated). A fraction slot
        takes every numeric type and its array, which a `types` slot spells `"f64[]"` as a host
        signature's container slot does (§3.1 item 2). Check 28 holds that each hand-resolved
        aggregate has a kernel of its kind and no two of one name share a contract. Each core's
        resolver still types the arguments by name, with every error and its order unchanged, and
        then binds the kernel of the name whose slots admit them — a numeric or interval key picks
        `percentile_cont`'s kernel and an array fraction its array form, and a key no kernel takes
        is the same `42883` — in place of its name switch (`objectAggClassify` and the ordered-set
        and hypothetical-set plan switches are gone). No resolver hook is kept for any of them. No
        corpus entry moved.
     2. **The registry at catalog scale.** The host registry's functions, operators and aggregates
        are indexed by name and symbol (today a lookup scans every registration), and the reserved
        tier's registrations become registry entries built once per process and shared by every
        environment, as the built-in types' entries are (§3.6 item 2), so registering about 500
        rows costs neither environment construction nor a per-call scan. No resolution change.
        *Index built (2026-12-10).* A frozen registry indexes
        its functions and aggregates by name and its operators by symbol (each list in registration
        order), built when the builder is frozen and again for a database's view with its
        definitions, whose operator, aggregate and cast bindings find their functions through it;
        every lookup a call's resolution makes (the routing gates, the call forms, the aggregate
        overloads, a symbol's operators) and the DDL's duplicate and kind checks probe it rather
        than scanning every registration. A builder's registration-time duplicate checks still scan
        the builder's own lists, once per registration. The reserved tier was already built once
        per process and shared by every environment (6a); its rows become shared registry entries
        when item 3 registers them. No corpus entry moved; building an environment, creating a
        database and planning the function-, operator- and aggregate-dense statements changed
        within noise (Go, base and after alternating), with identical allocations.
     3. **Rows through the public path.** registerCatalogRows becomes generated `RegisterFunction`,
        `RegisterOperator` and `RegisterAggregate` calls naming the row kernels, under the reserved
        component — retiring §5 item 4 — and a built-in call resolves through the host signature
        matcher (family slots, result rules, D9's unknown-argument rule, the coercion pass, the
        bare-string-literal retry) instead of the catalog path. A kernel contract slot meets a
        family slot when it admits every member. A cross-check over every row proves the two paths
        choose the same row with the same argument conversions and errors before the catalog path
        is deleted (5a's verify.rb check 25 already proves the unknown-argument rules equal).
        Operators keep their grammar precedence (§5 item 2) and D8's closed comparisons: a
        comparison row is a registration a host cannot add to, not a host operator.
        *Engine aggregate registrations built (2026-12-10).* §8 item 12 (a)'s registration is public:
        `NewEngineKernelAggregate(name, args, result, kernel)` is a host aggregate whose
        implementation is an aggregate kernel. Its slots must meet the kernel's contract — a type a
        slot admits (an integer class's host type folds as its carrier), or exactly the pseudo-type
        a polymorphic slot names (`anyelement`, `"any"`), the call deciding the result as the
        built-in's does (`any_array_agg`'s `anyarray`) — its facts are the kernel's (a declared
        fact must restate it; a declared cost, initial state, final, moving or ordered-set part is
        `22023`), and a host result type is `0A000` (the accumulator returns the class's carrier,
        which no retag binds yet; a kernel whose result slot names a class, `int16_bit_and`).
        Unknown, unoffered and non-aggregate kernels are `42883`, `0A000` and `22023` as for
        `NewEngineKernelFunction`; a function, a kernel cast or a `LANGUAGE internal` definition
        naming an aggregate kernel is refused (`22023`, `42883`: PostgreSQL has no internal
        function of an aggregate's name). A call binds the kernel's accumulator, as the built-in
        aggregate's call does — grouped, `DISTINCT`, `FILTER`, `ORDER BY` and as a window
        aggregate, with the built-in's cost and errors (`min` over a type with no order is
        `42883`) and no lane-attempt barrier, since no host code runs. The 56 plain aggregate
        kernels are offered (`host = true`); the 15 hand-resolved aggregates' are not (verify.rb
        holds it): their calls are typed by name (two independently typed arguments, a key's
        uniqueness, direct arguments), which no registration's signature states yet. No aggregate
        kernel needs resolve-time state. The scalar row kernels stay unoffered until their rows
        register through this path; when they are offered, the sequence kernels
        (`sequence_nextval`, `sequence_setval`, …: a call resolves its sequence) and
        `text_substring_regex` / `text_substring_similar` (a compiled pattern) stay unoffered, since
        they need resolve-time state no registration supplies.
        Exercised by the `layouts` extension's `ksum`, `kspread`, `kcount`, `kmin`, `kgather` and
        `kglue` (`types/host_engine_aggregates_jed.test`, capability
        `host.engine_aggregates`). *The SQL spelling built (2026-12-10, format v82):*
        `CREATE AGGREGATE f(t [, …] | *) (KERNEL = 'k')` (a string or a bare word) is the SQL form
        of `NewEngineKernelAggregate(f, args, the kernel's result, k)`, checked as it is with the
        same codes and messages, the subject `aggregate f` for `host aggregate f`: an unknown
        kernel `42883`, an unoffered one `0A000`, a non-aggregate kernel or arguments the contract
        does not admit `22023` (a domain, enum, composite or array argument meets no slot), an
        unknown type `42704`. `"any"` is a legal argument type here, as a polymorphic slot may name
        it (`any_count`). There is no `RETURNS`: the result is the kernel's (its fixed type, or the
        type its polymorphic slot binds per call), so the registration's host-result `0A000` cannot
        arise. `KERNEL` is the whole aggregate: any other attribute beside it is `42P13`
        (`aggregate sfunc must not be specified with kernel`, PostgreSQL's `DefineAggregate`
        wording), as is an ordered-set argument list; `f()` is `42601` as for every
        `CREATE AGGREGATE`; `OR REPLACE` stays `0A000`, as for every aggregate. The name rules
        (`42723` for another kind's name or an existing signature), `DROP AGGREGATE`, dependencies
        (`2BP01` / `CASCADE`) and `jed_aggregates` (a new `kernel` column; `transition_function`
        and `state_type` NULL for a kernel aggregate; `definition` the `KERNEL` form) are
        `CREATE AGGREGATE`'s. The definition persists as an *Aggregate entry* with flags bit 7 and
        the kernel's name (format.md, v82) and binds at open as the registration does; a kernel the
        reading core lacks leaves the entry listed and the aggregate absent from SQL. A call is the
        registration's: the built-in accumulator, its rows and its cost
        (`ddl/create_aggregate_kernel_jed.test`, capability `ddl.create_aggregate_kernel`).
        *Function registrations built (2026-12-10).* Every
        `kind = "function"` catalog row an engine kernel implements is a generated
        `NewEngineKernelFunction` registered through `RegisterFunction` under the reserved
        component (`registerReservedFunctions` in `kernels_gen`, 182 registrations): a kernel
        implementing a whole row by its argument families takes the row's family slots (a
        one-member family is its member) and the row's result (`promoted` its family), and a row
        whose kernels name exact types registers once per type tuple — `abs(i16)`, `abs(i32)` and
        `abs(i64)` naming `int16_abs`, `int32_abs` and `int64_abs` — as PostgreSQL has `abs(int2)`,
        `abs(int4)` and `abs(int8)` (only `abs` and `to_char` over the integers split). A kernel
        contract slot meets a family slot when it admits every member, and its result rule
        (`promoted`, `same_as_input`) when the contract's result admits every type the rule can
        give; such a registration's call binds the kernel at the call's argument and result types,
        as a row's does. The registrations are made once per process into the reserved tier, on
        first use (`reservedTier.registerFunctions`, through the builder's own validation, with
        their call forms by name and arity), and shared by every environment, which copies
        nothing, so building an environment does not grow. (Built eagerly with the tier they cost
        creating a database about 5% in Go, all of it the collector marking their 115 KB on every
        cycle of a small heap; a process that never resolves through them should not carry them.) A call's
        reserved candidates are the registrations of its name and arity, the earliest tier (D1):
        one matching exactly (each argument its slot's type, a family slot's member) wins before
        the host functions' exact step; otherwise they join the coercion pass and the
        bare-string-literal retry beside the host forms, and the chosen registration adopts its
        unknown arguments by its slot's family and binds its kernel's node, as a row's call does
        (`matchScalarCall`, `bindReservedCall`). The every-row cross-check
        (`TestReservedFunctionCrossCheck`) resolves 37,728 calls in the default environment and
        44,733 with host types reaching the integer and text families through implicit casts —
        every row's argument tuple, each position replaced by a column of every type, a bare
        `NULL`, a `$N`, bare string literals and numeric constants, every one- and two-argument
        combination — through both paths and compares the node, type, parameter types, statement
        flags and error: they agree everywhere except one case, and the corpus passes with either
        path. One error moved, decided (2026-12-10) for PostgreSQL's outcome: a host type with
        implicit casts to two integer types (`i32` and `i64`) as the argument of `abs` or
        `to_char` was `42883` by the catalog path, whose one integer-family row admitted neither
        cast, and is `42725` by the per-type registrations, each reached by one cast at the same
        cost, as PostgreSQL's `abs(int4)` and `abs(int8)` are. arg-coercion.md §4's "admit neither"
        is a family slot's rule; a row registered per type (and `sum` and `avg` when the aggregate
        rows register) resolves as PostgreSQL's per-type overloads do. Pinned by the `layouts`
        extension's `twin16` (`types/host_cast_grading_jed.test`). *Switch built
        (2026-12-10).* A scalar function call resolves through
        `matchScalarCall` alone; `selectScalarOverload`, `lookupScalarOverload`,
        `selectUnknownOverload`, the built-in candidates of the coercion pass (`scoreBuiltin`, the
        built-in-first tie, `pickByUnknownPositions`) and `adoptScalarOverload` are deleted, as
        is the cross-check, which had nothing left to compare. No corpus result, cost, `EXPLAIN` or
        estimate moved. Planning the function-dense statement costs about 4% more (Go,
        `PlanBuiltinCalls` 258 → 267 µs median, 1292 → 1300 allocations), all of it the
        matcher's passes (2.7% of the profile); building an environment and creating a database
        are unchanged. TypeScript measures about 2–3% (its cross-check also found a TypeScript-only
        bug: a preloaded host type such as `bytea` failed to meet a built-in slot in the coercion
        pass), Rust within noise (−1%). **Not built:** the operator rows' `RegisterOperator` calls (a reserved operator
        binds a function by registry id, so the reserved tier's functions need ids the operator
        registry can name; the grammar's precedence and D8's closed comparisons kept); the
        aggregate rows' `RegisterAggregate` calls (`sum` and `avg` name per-type kernels and split
        as `abs` does); and offering the operator row kernels, which waits for the operator rows'
        public path. The window rows stay on their kernel path: no registration names a window
        kernel. *Scalar function kernels offered (2026-12-10).* The 150 kernels whose rows are all function rows are offered (`host = true`):
        their rows now resolve through the public path the corpus exercises. The sequence kernels
        (`sequence_nextval`, `sequence_setval`, …: a call traces the sequence a view depends on, by
        the function's name) and `text_substring_regex` / `text_substring_similar` (a pattern
        compiled at resolve) stay unoffered, since they need resolve-time state no registration
        supplies (verify.rb holds it). Exercised by the `layouts` extension's
        `magnitude(family:float)`, naming `float_abs` with a promoted result.
        *Operator registrations and the operator cross-check built, Go (2026-12-10); the switch
        stopped (§8 item 18).* Every operator row with a symbol registers once per type tuple it
        runs at (`reservedOperatorRows` in `kernels_gen`, 267 registrations, generated from the
        kernels' `builtin` entries: an exact-type entry at its types, a family entry at every tuple
        of its families' members, a polymorphic row once at its pseudo-types; a `promoted` result is
        the tuple's higher-ranked member). Each is a function of its kernel's name at the tuple's
        types (`NewEngineKernelFunction`) and an operator naming it (`RegisterOperator`,
        `NewHostPrefixOperator` for unary minus), registered once per process on first use into the
        reserved tier through the public registrations' validation and shared by every environment.
        An operator names its function by a two-level id: a reserved operator's `fn` indexes the
        reserved tier's operator functions, a host operator's the host registry's
        (`hostOperatorEntry.reserved`). The operator functions are not callable by name (PostgreSQL's
        `int4pl` is; jed's kernel names are not SQL surface). While the reserved tier seeds, an
        engine-kernel function may take a polymorphic slot, meeting only the contract slot of the
        same pseudo-type (`array_cat`, `range_union`, …; a host's may not yet), an operator may name
        a polymorphic function, and the comparison and pattern operators (`= <> < > <= >= ~ ~*`, 128
        registrations) register **closed** (D8). Only the host predicate exception of D8
        allows another signature under a closed symbol. The keyword forms without a symbol (`AND`, `OR`, `NOT`, `IS [NOT] NULL`,
        `IS [NOT] DISTINCT FROM`, `LIKE`, `ILIKE`) are not operators and keep their kernel path. The
        **operator matcher** (`matchBinaryOperator`) chooses among a symbol's registered operators
        as PostgreSQL's `oper_select_candidate` does: exact operand types; one unknown operand
        assuming the other's type (`binary_oper_exact`); the implicit-coercion pass over
        arg-coercion.md §3's costs, cheapest first, then most operands taken as written, a tie
        `42725`. Behind a test toggle it replaces the hand-written arithmetic family dispatch
        (time, date, interval scaling, temporal, float, decimal, integer, range set operations),
        the comparison kernel choice (a pair of one type no operator takes as written still
        compares by its type's order, D8), the `text || text` and `bytea || bytea` kernel lookups,
        the array `||` overload loop (the polymorphic `||` operators in registration order) and the
        array and range containment and positional kernel lookups, and unary minus; operand typing
        (types.md §6's literal rules, the parameter and element hints, the `jsonb` and
        `anynonarray || text` axes, `timestamp + 'literal'`) stays the resolver's. The every-row
        cross-check (`TestReservedOperatorCrossCheck`) resolves 44,595 operator calls in the
        default environment and 50,736 with host types reaching the built-in types through implicit
        casts — every registered symbol over every pair of 38–41 operand kinds (a column of each
        type, each range and two array widths, a bare `NULL`, a `$N`, bare string literals, numeric
        constants, typed NULLs, `ARRAY[…]`) and unary minus over each — through both paths and
        compares node, type, parameter types, statement flags and error. They agree everywhere
        except 24 calls, each an unknown-typed operand (a bare `NULL`, an untyped `$N`) beside a
        symbol with several operators, pinned in the test and stopped for a decision (§8 item 18);
        §8 item 19's single `interval * f64` removed the three interval pins (21 remain), and the
        matcher casts an integer or `decimal` operand into a float slot as the hand path does.
        The corpus passed on the matcher path except `expr/interval_scale.test`'s
        `INTERVAL '1 day' * NULL`, which item 19 resolves.
        *Operator switch built, Go (2026-12-10); Rust and TypeScript a89c0045e.* Re-run before the switch (extended to
        `IS [NOT] DISTINCT FROM` over every operand pair: 48,645 calls by default, 55,344 with host
        types), the cross-check differed only on the 21 pinned unknown-operand calls, whose matcher
        outcome §8 item 18 decided. Every operator the matcher covered resolves through it alone:
        the hand-written arithmetic family dispatch (time, date, interval scaling, temporal, float,
        decimal, integer and the range set operations), the comparison kernel choice, the `text ||
        text` and `bytea || bytea` lookups, the array `||` overload loop, the array and range
        containment and positional kernels, and unary minus are deleted, with `binaryOpKernel`,
        `polyKernel`, `operatorKernel`, the reserved tier's per-pair operator kernel index, the
        test toggle and the cross-check. `IS [NOT] DISTINCT FROM` takes the `=` operator the
        matcher chooses for its operands, as PostgreSQL resolves it through `=`, and binds its own
        row's kernel at the types that operator runs at (a pair of one type no `=` takes as
        written compares by its type's order, D8). The operator row kernels are offered to a
        registration (`host = true`, 132 kernels), except `text_regex_match` /
        `text_regex_imatch` (a constant pattern compiled at resolve) and the range containment,
        positional and adjacency kernels (their node carries the range's element type, which the
        operator's resolver supplies), which verify.rb holds unoffered with the sequence and
        regex substring kernels. No existing corpus record moved; `expr/unknown_operator_operand.test`
        records the newly PostgreSQL outcomes (oracle-checked).
        *Operator memo, Go (2026-12-10); Rust and TypeScript ported (a89c0045e), each with its own memo shape.* The matcher's answer for two built-in scalar operand
        types is a pure function of (symbol, left type, right type) over the immutable reserved
        operators, so the reserved tier memoizes it process-wide (a lazily filled `sync.Map`,
        never iterated); an unknown, host, enum, array, range or composite operand bypasses it,
        and host operators are ranked outside it (below), so one memo serves every environment.
        PlanOperators fell from +15% to +3.8% of the pre-switch base (`TestOperatorMemoAgrees`
        checks every symbol over every scalar pair against the uncached matcher). A built-in type
        whose scalar member retired (step 6c item 5) keys the memo by its entry's name, which is
        all the matcher reads of a host-path operand; a host-registered type still bypasses it
        (Go, 2026-12-11: until then every planned `uuid = uuid` re-ran the matcher).
        *Host operators ranked with the reserved ones, all cores (2026-12-10; D1 items 2–3).* A
        symbol's reserved operators — over a host operand, through its implicit cast
        (extensibility.md §4.2.2 step 3), the cast's cost added — and its host operators are
        ranked together: an exact match first (reserved, then host); then the coercion pass's
        cheapest, a tie going to the reserved tier; then the unknown-argument pass tier by tier.
        The matcher reports its choice's coercion cost (`operatorChoice.cost`); a host operator's
        is its coercion pass score. Every path choosing an operator sets the cost once its operands
        are resolved — jsonb `-` (the delete operator, chosen by its operand type without the
        matcher) to 0, and the conversion cost to 0 when the operands as written are taken — so a
        nested operator's cost never ranks the enclosing one (`TestJSONbDeleteRanksAtNoCost`). Since a host operator the built-in resolution accepts is
        refused (`42723`), only a host operand reaches both tiers; before, a host operator matched
        by coercion always beat the converted reserved one. `TestHostOperatorRankedWithReserved`
        covers a host type converting to `i64` beside a host `+(dual, f64)`: `d + 2.5` is the
        reserved `i64 + decimal` on a tie (cast 1 + 3 = 4) and the host operator when the cast
        costs 2; `d + CAST(2 AS i32)` is reserved; `d + 2.5::f64` is the exact host match.
        *Host aggregates take family slots, all cores (2026-12-10).* A host aggregate's argument may be a
        family (`family:integer`), as a host function's may: every member at no cost, a type that
        converts into the family at its coercion cost; an aggregate naming an engine kernel meets the
        kernel's slot when the kernel admits every member (`integer_avg` over `family:integer`).
        *Aggregate registrations and the aggregate matcher built, Go (2026-12-10); switch stopped on
        §8 item 20.* gen_kernels.rb emits `registerReservedAggregates`: 83 `NewEngineKernelAggregate`
        registrations, one per argument type tuple of every catalog aggregate row a plain kernel
        implements — `sum`, `avg`, `bit_and`/`bit_or`/`bit_xor` and `var_*`/`stddev*`/`variance`
        per member type (PostgreSQL's per-type signatures: `avg(i16)`, `avg(i32)`, `avg(i64)`,
        `var_pop(f32)` → `f64`), `count(*)` over none, `count` on `"any"`, `min`, `max`,
        `array_agg` and the four JSON aggregates on `anyelement`, `bool_and`/`every`/`bool_or`,
        both `string_agg`s, and the 12 statistics aggregates `(f64, f64)` (item 15 (c)); the 15
        hand-resolved aggregates and the window rows keep their paths. They register once per
        process, on first use, into the reserved tier (`aggregateEntries`). The **aggregate
        matcher** (`resolveAggregateCall`, which the host aggregate path now shares) is
        `matchScalarCall`'s order over the reserved registrations of a name and arity then the host
        aggregates': a reserved registration matching exactly (a polymorphic one takes its argument
        as resolved, an unknown too, as the catalog's `any` family did: `min(NULL)`,
        `json_agg('a')`; `array_agg` over an untyped NULL stays `42725`, PostgreSQL's
        `anynonarray`/`anyarray` pair), a host signature matching exactly, the coercion pass over
        every candidate (a tie to the earliest tier), then the bare string literals as unknown; a
        host argument converted by its implicit cast marks the statement lane-unsafe, as the
        catalog's conversion did. An engine aggregate kernel's polymorphic result is now the
        kernel's over the call (`genericResult`), so a host registration naming `any_array_agg`
        stacks an array argument as `array_agg` does (it was `42704`). The every-row cross-check
        (`TestReservedAggregateCrossCheck`, behind a test toggle) resolves 20,663 calls by default
        and 23,903 with host types — every built-in aggregate name over `name(*)`, `name()`, one
        argument of each of 36–39 kinds plain, `DISTINCT` and as `OVER ()` window aggregates over
        a row of NULLs, and the two-argument names over every pair — comparing the aggregate spec,
        type, parameter types, statement flags and error. Differences by class: decided —
        `unknown-ambiguous` (110: an unknown argument of a per-type aggregate is `42725`, as
        `abs($1)`), `unknown-boolean` (30: `bool_and(NULL)` takes its one registration), and
        `float-literal` (2,760: a numeric constant into a statistics aggregate is resolved again as
        an `f64` constant rather than cast per row, same values, lower cost); stopped — §8 item 20's
        `count-empty` (2), `host-two-step` (722) and `host-ambiguous` (33). On the matcher path the
        whole corpus passes unchanged (memory 972, disk 859) and one unit test moves
        (`TestHostOperandConversion`'s `sum(twin)`, `42883` → `42725`).
        *The aggregate switch, all cores (2026-12-10; §8 item 20 (a); Rust and TypeScript a013abe8c).* Every built-in aggregate, plain
        and as a window aggregate, resolves through `resolveAggregateCall`; the catalog aggregate
        path (`lookupAggregateOverload`, `selectAggregateOverload`, `resolveAggArgs`,
        `convertAggregateArgs`, `convertedAggArgs`, `convertedAggOverload`, `adoptAggUnknowns`,
        `checkPolymorphicAggOperand`, `starAggregate`/`aggregateHasStar`), `numericSlotsToFloat`,
        the test toggle and the cross-check are deleted (`TestSpecConstants` checks every
        aggregate row registers). `aggregates/unknown_argument.test` records `sum(NULL)`,
        `avg(NULL)`, `bit_and(NULL)`, `sum($1)` (`42725`), `bool_and(NULL)`/`every(NULL)` and
        `count()` (`42809`), oracle-checked; `variance(NULL)` is ledgered (PostgreSQL's
        preferred-type step picks `float8`, §8 item 4). `TestHostOperandConversion` covers the host
        classes: `sum(twin)` `42725`, `corr(amt, 1.5)` `42883`, `string_agg(bpchar, dual)`.
     4. **Class A hooks retire**, name by name, each name's rows registering as signatures with
        steps 3a–3c's features and keeping every error, unknown-argument outcome and implicit-cast
        node its resolver gives: first the family and `promoted` names (`resolve_div`,
        `resolve_gcd_lcm`, `resolve_mod`, `resolve_width_bucket`), then `resolve_lower_upper`,
        `resolve_enum_support`, the array and range hooks, `resolve_jsonb_set`,
        `resolve_json_object`, `resolve_jsonpath`, `resolve_make_datetime` without
        `make_timestamptz`, `resolve_variadic_any` without the json builders, `resolve_regexp` (a
        prepare hook), and in `FROM` `resolve_regexp_set`, `resolve_json_each`,
        `resolve_json_elements` and `resolve_jsonpath_set`. A conversion that would change an
        observable keeps its hook and is listed here. The class B hooks stay, each retiring with
        the capability §7 step 6b's inventory names.
        *Being built, Go first (2026-12-10).* **Go-first data.** A retirement changes shared data
        (a new catalog row and kernel, a hook row gone) that Rust and TypeScript bind by hand, so
        while it lands in Go alone the entries carry a transitional `cores` field (kernels.toml
        `[[kernel]]` and `[[resolver_hook]]`, catalog.toml rows): the new rows and kernels list
        `["go"]`, the retired hook the cores that still run it, and each core's generated files are
        its view (gen_kernels.rb, gen_catalog.rb; verify.rb checks 27 and 28 hold in every core's
        view). The port deletes the field: the Rust and TypeScript ports of the retirements below
        (2026-12-10, no corpus record moving) deleted every `cores` value they had; planning a
        statement of retired names is about 2–3% slower in Go, 5% in TypeScript and 5–8% in Rust
        (0.2–0.4 µs a call through the shared coercion pass, accepted; TODO.md lists the
        follow-up). A function row may share an operator row's internal
        name (`div` is `/`'s): a kernel's `builtin` entry naming it says `kind = "function"`. A row
        may narrow to exact argument types (`arg_types`) beside a sibling of the same families, as
        PostgreSQL's `mod(int2, int2)` and `mod(int4, int4)` are two signatures (verify.rb's
        uniqueness and kernel checks read it). A name whose hook has retired in a core is not
        hand-routed there (§3.8 item 1's host-argument retry): its rows' registrations take a host
        argument as any function's do. **The cross-check** (`TestHookCrossCheck`, run with
        `JED_HOOK_CROSSCHECK=<names>` while a hook and its rows' registrations coexist) resolves
        every call of the names — at one to four arguments, every argument kind at each position
        (a column of each of 27 types including arrays, ranges, an enum and `jsonpath`, a bare
        `NULL`, `$N`, string literals of each input shape, numeric constants, `ARRAY[…]`), every
        one- and two-argument combination and each row's tuple varied position by position, in
        the default environment and with host types reaching the built-in types through implicit
        casts — through the hook and through the registrations, and groups the differences by
        class.
        - **`resolve_div` retired (Go).** `div(decimal, decimal)` is a function row naming the
          kernel `decimal_div_trunc` (PostgreSQL's `numeric_div_trunc`); an integer argument
          converts inside the call, so the node is the hook's. 2,162 calls (2,450 with host types)
          differ only in classes that take PostgreSQL's outcome, no corpus record moving: a string
          literal beside a non-numeric argument is `42883` (PostgreSQL's `div(uuid, unknown)` does
          not exist) where the hook read it as the sibling's type and raised its input error
          (`22P02`, `22007`, `42601`; 640 calls); a `$N` beside an integer is `decimal`, the slot's
          type, where the hook gave it the integer's (15); and a host argument whose implicit cast
          reaches an integer, not `decimal`, is `42883`, one cast or none as for every function
          (§8 item 20's host two-step, `TestHostOperandConversion`), where the hand-routed retry
          converted it twice (21).
        - **`resolve_gcd_lcm` keeps its hook.** The corpus pins the hook's `gcd(12::i16, NULL)`
          as `i16` and `gcd(NULL, NULL)` / `lcm(NULL, NULL)` as `i64`
          (`expr/numeric_resolver_coercion.test`). As signatures they move either way:
          registered per type pair, as the integer operators are (§8 item 14), an integer beside
          an unknown is `42725` (PostgreSQL's outcome for `int2` but not for `int4`, whose
          `gcd(int4, int4)` matches the known argument exactly); registered as PostgreSQL's
          `gcd(int4, int4)`, `gcd(int8, int8)`, `gcd(numeric, numeric)`, `gcd(i16, i16)` becomes
          `i32` and `gcd(i16, NULL)` `i32`.
        - **`resolve_mod` keeps its hook.** Registered as PostgreSQL's `mod(int2, int2)`,
          `mod(int4, int4)`, `mod(int8, int8)`, `mod(numeric, numeric)` plus jed's float
          extension, each naming its `%` kernel, typed pairs keep the hook's node, but two classes
          move away from PostgreSQL: `mod(NULL, '1')` is `42883` (the bare-string-literal retry
          finds no candidate) where the hook's `%` gives PostgreSQL's `42725`; and a host argument
          with implicit casts to two integer types beside an integer (`mod(i16_col, twin_col)`)
          resolves by the coercion pass's cheaper cast where PostgreSQL's `func_select_candidate`
          finds it ambiguous (`42725`) and the hook's `%` finds no operator (`42883`).
        - **`resolve_width_bucket` keeps its hook.** Registered as PostgreSQL's
          `width_bucket(numeric, numeric, numeric, int4)` and `width_bucket(float8, float8, float8,
          int4)` (jed's integer count of any width), the four-argument form differs from the hook
          only in a `$N` beside a typed bound taking the slot's type (8 of 2,524 calls), but
          `width_bucket(NULL, NULL, NULL, NULL)` ties the two rows (`42725`) where the corpus
          (`expr/numeric_resolver_coercion.test`) and PostgreSQL (`float8`, the numeric category's
          preferred type) resolve it; and the array-threshold form's element comparison and
          collation are resolve-time state.
        - **`resolve_lower_upper` retired (Go).** `lower(anyrange)` / `upper(anyrange)` → the
          element type register beside `lower(text)` through the new kernels `range_lower` and
          `range_upper`; the reserved function path now takes a polymorphic slot and result (an
          exact match binds the slots' type variable as `matchPoly` does, the result is the bound
          `anyelement` / `anyarray` / `anyrange`). The cross-check finds no difference in 4,324
          calls (4,900 with host types).
        - **`resolve_range` retired (Go).** `isempty`, `lower_inc`, `upper_inc`, `lower_inf`,
          `upper_inf` (`anyrange` → `boolean`) and `range_merge(anyrange, anyrange)` register
          through new `range_<name>` kernels. A reserved call with a polymorphic slot settles its
          unknown arguments as the polymorphic built-ins always have (functions.md §9.1): the typed
          arguments bind the type variable, a bare `NULL` or `$N` adopts the bound type, and with
          none bound the call is `42804`; a bare string literal a polymorphic slot does not take as
          text (an `anyrange` or `anyarray` slot) is unknown too, adopting the bound range or array
          type through its input function. 17,296 calls (19,600 with host types, `lower` and
          `upper` included) differ only where PostgreSQL's outcome is taken, no corpus record
          moving: `isempty('abc')` is PostgreSQL's `42804` (the hook's `42883`, 136 calls), and a
          string literal beside a typed range in `range_merge` is read as that range type
          (`range_merge(r, '[1,5)')` resolves; a malformed one is `22P02` / `22007`; 32 calls)
          where the hook gave `42883`.
          PostgreSQL itself (oracle) says `isempty('abc')` and `isempty(NULL)` are `42725`, not
          unique against its `isempty(anymultirange)`; jed has no multiranges, so `42804` is the
          outcome without them.
        - **`resolve_enum_support` retired (Go).** `enum_first`, `enum_last` and both `enum_range`
          forms register through `enum_first_label`, `enum_last_label`, `enum_range_all` and
          `enum_range_between` (stable, non-strict; the node reads the bound enum's labels).
          `enum_range`'s result is spelled PostgreSQL's way, `anyarray` (catalog.toml had
          `anyenumarray`). An `anyenum` slot binds like `anyelement` to an enum only; a label
          literal beside an enum reads as it (`22P02` for a bad label); with no enum argument the
          call is `42883`, as PostgreSQL's `enum_first(unknown)` (oracle). 6,486 calls (7,350 with
          host types) differ only in a `$N` beside an enum taking the enum type (2 calls).
        - **`resolve_array` retired (Go).** `array_ndims`, `array_length`, `array_lower`, `array_upper`, `cardinality`,
          `array_dims`, `array_remove`, `array_replace` and `array_position` (both forms) register
          through new kernels; `array_append`, `array_prepend` and `array_cat` through the `||`
          kernels (a `builtin` entry may carry its own `cores`), whose node is an immutable call when
          a function call binds it. The reserved path now also adapts the constants in element and
          array slots to the first array argument's element type (`array_append(f64[], 2)` appends
          a float), converts an `anycompatible` argument to the common type (`int[]` → `decimal[]`
          beside a decimal) and binds the polymorphic slots apart from a family slot, whose unknown
          argument adopts its family (`array_length(xs, NULL)`). 26,216 calls (29,690 with host
          types) differ only where PostgreSQL's outcome is taken (oracle), no corpus record moving:
          a string literal in an array slot is read as the bound array type —
          `array_append('{1}', 2::int2)` is `{1,2}`, `array_position('{1}', 1::int2)` is `1`, a
          malformed one `22P02` / `22007` — and a lone one is `42804` (`array_dims('abc')`), where
          the hook gave `42883` (1,608 calls).
        - **`resolve_array_text` retired (Go).** `array_to_string`'s two forms register through `array_to_string` and
          `array_to_string_null`. 2,298 calls (2,595 with host types) differ only where an untyped
          `NULL` array beside a non-text delimiter is PostgreSQL's `42883` (oracle:
          `array_to_string(unknown, smallint)` does not exist) where the hook gave `42804` (330).
        - **A fixed container result** (Go): a reserved registration may now return a fixed
          array type, meeting the kernel contract result naming it (`types = ["text[]"]`;
          `engineKernelSignature`, `resolveEngineKernel`, `bindReservedCall`; verify.rb accepts an
          array of a scalar id as a builtin entry's result). `array_positions` (`i32[]`),
          `string_to_array` (both forms), `regexp_match` and `regexp_split_to_array` (both forms,
          `text[]`) register through it, and the narrowed hook rows that kept them
          (`resolve_array_positions`, `resolve_string_to_array`, `resolve_regexp_array`) are gone.
          Their cross-checks differ only in the classes the rest of their hooks' names did:
          `array_positions` 288 of 4,460 calls (a string literal read as the bound array type,
          PostgreSQL's outcome), `string_to_array` none, the regexp pair 4,092 of 4,596 (a non-text
          argument `42883`, PostgreSQL's).
        - **`resolve_make_datetime` retired (Go)** but for `make_timestamptz` (dependency
          classes: the `resolve_make_datetime` row now lists `make_timestamptz` alone). `make_date`, `make_time` and
          `make_timestamp` register through kernels of the same names, their registrations
          declaring the catalog rows' parameter names (`gen_kernels.rb` emits `WithParamNames`); a
          call in named notation of a reserved function whose registration declares names is
          placed by name and resolved positionally, with the errors `normalizeNamedArgs` gave
          (`42883` for an unknown name or a parameter left out, `42601` for a positional argument
          after a named one). 7,029 calls (7,929 with host types) differ only where an integer
          value in the float `sec` slot takes its implicit cast to `f64`, as PostgreSQL's
          `make_time(int, int, float8)` does, where the hook gave `42883` (8 calls).
        - **`resolve_regexp` retired (Go).** `regexp_replace`, `regexp_like`, `regexp_count`, `regexp_substr` and `regexp_instr`
          register one kernel per catalog row (`host = false`), whose binder builds the hook's node:
          a constant pattern compiles once at resolve, a bad one left to the first row (the step 3c
          rule unchanged). 13,524 calls (15,144 with host types) differ only where a non-text
          argument in a text slot is PostgreSQL's `42883` (oracle: `regexp_replace(smallint,
          unknown, unknown)` does not exist) where the hook gave `42804` (9,009).
        - **Call forms in the reserved tier** (Go, TypeScript, Rust): a reserved registration now takes a call beyond
          its parameter count as written, as a host function does (extensibility.md §4.2.7):
          `reservedTier.callForms` expands a VARIADIC registration's spread and VARIADIC-keyword
          forms, a registration's defaults and its named notation into call forms (positional ones
          memoized per name, argument count and keyword), each carrying a call-order copy of its
          registration, and `bindReservedCall` lays a form's arguments back out in declared order
          for the kernel (`layoutReservedArgs`: a named argument at its parameter, an omitted one's
          default as a constant; a VARIADIC `"any"` spread passes each argument as its own, and the
          keyword's operand must be an array, `42804`). An `"any"` slot binds no type variable.
        - **`resolve_variadic_any` retired (Go, TypeScript, Rust)** but for the json builders (a hook
          row of their own, `resolve_json_build`: class B, their node reads the arguments' types and a timestamptz
          argument makes the call stable). `concat(VARIADIC "any")`, `concat_ws(text, VARIADIC
          "any")`, `format(text, VARIADIC "any")`, `num_nulls` and `num_nonnulls` register through
          the `any_*` kernels (`gen_kernels.rb` emits `WithVariadic`), and PostgreSQL's one-argument
          `format(text)` is a row of its own (`text_format`) in place of the hook's zero-spread floor.
          The cross-check, which now also passes each call's last argument with the VARIADIC
          keyword, finds no difference in 21,620 calls; with host types 196 of 24,500 differ, where
          a host argument whose implicit cast reaches `text` fills the separator or format string
          (`concat_ws(dual_col, 1)` resolves, as PostgreSQL's implicit cast does) where the hook gave
          `42883`.
        - **Typed defaults and fixed container slots** (Go, TypeScript, Rust): a catalog row's `arg_defaults` entry
          is a literal read by its parameter's type (an integer, `true` / `false`, or a quoted
          string: `'{}'` for a jsonb, `'use_json_null'` for a text), emitted as
          `WithDefaults(reservedDefault(type, literal))`; and a scalar function row's
          `arg_families` entry may name a fixed container (`"text[]"`), meeting the kernel contract
          slot naming that type. A reserved registration's container slot admits its own type
          exactly; a bare `$N` or string literal there adopts it through the container's input
          (`'{a,b}'`, a malformed one `22P02` at its position), a bare NULL is a NULL of it. A
          built-in type with no scalar (`jsonb`, `jsonpath`) fills its own generic slot exactly. A
          named call leaving a defaulted parameter out matches the registration's named form.
        - **`resolve_jsonb_set`, `resolve_json_object` and `resolve_jsonpath` retired (Go,
          TypeScript, Rust).**
          `jsonb_set`, `jsonb_set_lax`, `jsonb_insert`, `json_object` / `jsonb_object` (one and two
          `text[]`) and the eight scalar jsonpath functions are catalog rows with PostgreSQL's
          parameter names and defaults, each over a kernel whose binder builds the hook's node. The
          cross-check (default environment; host types in parentheses) differs only toward
          PostgreSQL: a call with an argument no slot takes is `42883` before a literal elsewhere
          is parsed, where the hook gave the literal's `22P02` or `42601` (json_object 476 (518),
          jsonb_set 6 (6), jsonpath 2,112 (2,280); oracle: `jsonb_path_exists(unknown, boolean)`,
          `json_object(unknown, integer)`, `jsonb_set(text[], …)` do not exist), and `42883`'s
          message is the matcher's rather than the hook's "right argument must be text[]" (3,536
          (4,070) and 102 (111)). `jsonb_set(*)` is `42883`, as PostgreSQL and every other
          function, where the hook gave `42601`.
        - **`resolve_range_constructor` retired (Go, TypeScript, Rust) but for `i32range` /
          `int4range`.** The range
          constructors' rows register over the `*_ctor` / `*_ctor_flags` kernels (a fixed range
          result, which verify.rb now admits as a kernel result), PostgreSQL's `int4range` /
          `int8range` as rows of their own. The bounds' family slots take what the hook
          took with no cast node (an integer bound of any width into `numrange` included, the
          kernel coercing it), so no node, cost or EXPLAIN moves. The cross-check over
          `i64range`, `int8range`, `numrange`, `tsrange`, `tstzrange` and `daterange` differs only
          toward PostgreSQL: a typed `text` bound into a temporal range is `42883` (oracle:
          `tsrange(text, unknown)` does not exist) where the hook read it as the element (72); a
          call with an argument no slot takes is `42883` before a literal elsewhere is parsed,
          where the hook gave its `22007` (939; 1,011 with host types); a `char(n)` bounds-flags
          argument takes its implicit cast to `text` (6; oracle: `int8range(1, 5, '[]'::char(3))`
          is `[1,6)`) where the hook gave `42883`; and `tsrange(*)` is `42883`. **`i32range` /
          `int4range` keep it** (a hook row of their own, `resolve_i32range`): the row's integer
          family slot types a bare `$N` bound `i64` where PostgreSQL's `int4range(int4, int4)` and
          the hook type it `i32`, and an exact `i32` slot needs the shared rows narrowed (their
          `arg_types`) and turns an `i64` bound's value (or `22003`) into `42883`.
        - **Ported (2026-12-11):** TypeScript and Rust have retired every hook above (TypeScript's
          reserved tier's `callForms` memoized per name and argument count, one table for the
          VARIADIC keyword; Rust's `ReservedTier::call_forms` memoized per name, argument count and
          keyword up to 32 arguments, built per call past that, a form reaching its registration in
          call order through `ReservedView`; each core reads the generated rows' `variadic` and
          `defaults`). Planning a statement of only this batch's names is about +4% in TypeScript
          and +13% in Rust, almost all in calls whose string literals fail the coercion pass and
          then take the literal retry (`jsonb_set(j, '{a}', '1')`, about 0.5–0.7 µs a call);
          accepted, TODO.md's follow-up names it.
        - **Set-returning registrations** (Go): a kernel may return a set (`set_returning = true`,
          PostgreSQL's `proretset`), of its `result` or, returning `TABLE(...)`, of its `columns`
          (the OUT parameters, in place of `result`). `gen_kernels.rb` generates one reserved
          set registration per `[[set_returning]]` row no `FROM` hook types × its set kernels
          (`registerReservedSetFunctions`: `newEngineKernelSetFunction` /
          `newEngineKernelTableFunction`, unexported, since no set kernel is offered), with the
          row's `arg_names`, `arg_defaults` and `volatility`. They live apart from the scalar
          registrations (`reservedTier.sets`), so an expression never resolves a set name.
          `resolveSRF` resolves such a call through the matcher (`resolveSetCall`: the reserved
          and host set forms, exact, then the coercion pass, then the bare-literal retry, as
          `matchScalarCall`), and the kernel's set binder (`setKernelBinders`) builds the engine's
          own row source (`srfPlan` of the built-in producer kind), so a call's execution, cost,
          EXPLAIN and estimate are the hook's. `jsonb_path_query` and `jsonb_path_query_tz` are
          one 4-argument row each with PostgreSQL's names and defaults (`vars => '{}'`,
          `silent => false`; `_tz` stable) in place of the 2-argument row (Rust, TypeScript). A
          host set function whose parameters include no collatable type returns its type's
          default collation, as PostgreSQL's does, in place of none (`jsonb_array_elements_text`'s
          column). verify.rb: a `[[set_returning]]` row's optional fields, each set kernel against
          the row it names (errors, volatility, strict, cost `generated_row`, result or last
          column), and (27, 28) every set row of a core's view has a `FROM` hook or exactly one
          set kernel at each of its families' member type tuples.
        - **`resolve_regexp_set`, `resolve_json_each`, `resolve_json_elements` and
          `resolve_jsonpath_set` retired (Go).** Their sixteen names register through sixteen set
          kernels (`regexp_matches[_flags]`, `regexp_split_to_table[_flags]`, the json and jsonb
          `array_elements[_text]`, `object_keys` and `each[_text]`, `jsonb_path_query[_tz]`). The
          `FROM` cross-check (`TestHookSetCrossCheck`, run with `JED_HOOK_CROSSCHECK`: each name's
          calls at zero to five arguments, every row tuple varied by position, named and mixed
          notation, `name(*)`, without an alias, with one and with a column-definition list,
          comparing relation, row source, parameter types, flags and error, then each constant
          call's rows, column types, cost and EXPLAIN) resolves 159,018 calls (177,090 with host
          types) and differs only toward PostgreSQL, no corpus record moving: a column-definition
          list on a function not returning `record` is checked once the call resolves, with
          PostgreSQL's message (`a column definition list is only allowed for functions returning
          "record"`), so an argument's error comes first (52,992 calls; oracle:
          `jsonb_array_elements(1) AS a(x text)` is `42883`, `jsonb_array_elements('abc') AS a(x
          text)` `22P02`); a non-text argument of the regexp pair is `42883` where the hook gave
          `42804` (10,032; oracle: `regexp_matches(smallint, smallint)` does not exist); and an
          argument no slot takes is `42883` before a literal elsewhere is read (4,988, `ARRAY['a']`
          a `text[]` among them; oracle: `jsonb_path_query(unknown, smallint)`,
          `json_each(text[])` do not exist). The coercion cost a coercion pass records differs
          for a `char(n)` or host argument (no operator reads it in `FROM`). **The other `FROM`
          hooks are class B** (`resolve_generate_series`, `resolve_unnest`,
          `resolve_json_to_record`, `resolve_json_populate`; §7 step 6b) and stay.
        - The set-returning registrations and the four retired `FROM` hooks are built in every
          core (TypeScript: `RESERVED_SET_FUNCTION_ROWS`, `reserved_set_functions.ts`
          `SET_KERNEL_BINDERS`, `executor.ts` `resolveSetCall`; Rust: `RESERVED_SET_FUNCTION_ROWS`,
          `ReservedTier::set_registrations`, `executor/reserved_set_functions.rs`
          `SET_KERNEL_BINDERS` and `resolve_set_call`; neither has a cross-check harness of its
          own: Go's counts stand).
        - **As built (Go): a bare literal resolves once in the matcher.** A bare string or integer
          literal argument of a scalar or set call is held unresolved, typed `unknown` or by its
          integer width, until a step takes it: the exact step, the coercion pass (only for a
          candidate that converts it), the literal retry and the reserved binding each build it
          where they use it, so a rejected candidate builds nothing. A rejected generic candidate
          allocates nothing (its positions bind into fixed arrays, copied into one allocation on
          success), the coercion and literal steps keep their scratch on the stack, and the
          coercion table reads each target type once. Nothing observable moves:
          `TestMatcherShortcutsAgree` resolves every reserved scalar and set name (about 1.4M
          calls, literal-bearing argument tuples, named and VARIADIC forms, both environments)
          with the hold on and off, comparing error, type, parameter types, flags, operator cost
          and node, and runs each constant `FROM` call and its EXPLAIN in both modes. Go medians
          of five alternating rounds, against 18b456c36 / a3c65db8e (pre-item 4) / 7ad1b9f76
          (pre-set registrations): PlanResolverHookSRF −5.2% / +0.9% / +4.4% (462 allocations a
          statement against 493 / 461 / 461, bytes below all three), PlanResolverHookCalls −2.5%
          / +3.4% / −1.5% (1,401 allocations against 1,504 / 1,337 / 1,504), PlanBuiltinCalls,
          PlanOperators, PlanAggregateCalls and CreateMemory within ±1% of 18b456c36 with fewer
          or equal allocations. What remains of the SRF lane is the registration path itself:
          `generate_series`, `unnest` and `regexp_matches` plan at 7ad1b9f76's time, while a
          jsonb set call with a literal document (`jsonb_each('{"a":1}')`) is about 10% slower
          (0.8 µs) — form lookup, the coercion pass a text literal cannot pass, the literal retry
          and the general reserved binding, where the hook read the literal directly. As built
          (TS): the same holding points (`resolveMatchedArgs`, `materializeLiterals`), `scoreHost`
          and the literal retry allocating per-position conversions and slot categories only for a
          candidate that needs them, and `bindGeneric` binding over scratch arrays, checked by
          `tests/matcher_shortcuts.test.ts` (about 1.46M calls and 96k runs); TS medians of five
          alternating rounds against 67463cd73 stay within the machine's noise (SRF −2.6%, hook
          calls −2.8%, builtin calls, operators, aggregates and CreateMemory within ±1%), and
          against a3c65db8e are SRF +8.1%, hook calls +10.6% — a JS allocation costs too little
          for the hold to buy what it buys Go. As built (Rust): the same holding points
          (`resolve_matched_args`, `materialize_literals`; a held literal's node is a
          `RExpr::ConstNull` placeholder), `score_host` allocating its conversions only once a
          position converts, the literal retry reading slot categories only to choose among
          several, `bind_generic` binding over a stack buffer (allocating only on success) and the
          coercion table's targets read once, checked by `matcher_shortcuts_agree` (about 1.46M
          calls and 96k runs); Rust medians of five alternating rounds against 67463cd73 are SRF
          −2.1%, hook calls −2.9%, builtin calls, operators, aggregates and CreateMemory within
          ±1%, and against a3c65db8e SRF +5.2%, hook calls +4.5% (from +7.9% and +8.1%).
     5. **Non-role `scalarType` members retire** (§3.6 item 5), one type at a time once no row
        names it as a token: `uuid` and `bytea` first (their `bytes(n)` and `varbytes` carrier jobs
        move to the class), then `json`, `jsonb`, `jsonpath`, `date`, `time`, `timestamp`,
        `timestamptz` and `interval`, the json and datetime paths benched as each moves.

        *Inventory (Go, 2026-12-11).* A member does three jobs: (a) a **type token**, naming the
        type where a name resolves, a slot or result is declared, or a resolver passes a context
        hint; (b) a **value kind**; (c) a **storage carrier**, the scalar a column of the class
        stores through. `uuid` and `bytea` already lost (b) in layout-classes.md §13.7 (their values
        are the entry's host values; the API's `ValUUID`/`ValBytea` are names, never stored kinds).

        `uuid`:
        - (a) type name lookups (a column, a cast target, a domain base, a function or column
          definition list, a registration's declared types): read the entry, which a type name
          resolves to by the built-in type directory; a type modifier on it is `0A000` as before.
        - (a) the `uuid` family's parameter type (an unknown argument in a family slot): the entry.
        - (a) the resolver's context hint for a literal or `$N` beside a `uuid` (a sibling, a
          `RETURNING` type, a family slot): the host path's literal adoption, which reads the
          entry's input, with the same `22P02` and position.
        - (a) a fixed result (`gen_random_uuid`, `uuidv4`, `uuidv7`): the declared signature's type.
        - (a) `JSON_VALUE … RETURNING uuid` and a `JSON_TABLE` `uuid` column: the declared type
          carries the entry, and the item is read by its input.
        - other: the `bytea → uuid` cast, which checked the width under the member: a cast to the
          entry checks the `bytes(n)` width the entry records (`22P02`, the same text).
        - other: the B-tree class `uuid_ops`, named by the type over its column's class.
        - (c) the `bytes(n)` carrier (column, leaf slot, key encoding, the class rule's key
          probe): `carrierBytes`, a carrier constant of the class that names no type, its width
          from the use.

        `bytea`:
        - (a) type name lookups, the `bytea` family's parameter type and the kernels.toml slots
          and by-type kernel entries naming `bytea`: the entry (a kernel entry's types are
          signature types).
        - (a) the hints a `bytea` context passed: `||` over a `bytea` operand and a cast target's
          `$N` adopt the entry through the host path; an array column's element hint is not
          needed, the host element path reading a literal element by the entry's input.
        - (a) the casts to `bytea`: `text → bytea` is the entry's I/O cast and `uuid ⇄ bytea` a
          preloaded registry cast between the `bytes(n)` and `varbytes` classes (the raw bytes,
          the `bytes(n)` width checked); a `bytea[] → text[]` element cast keeps the scalar
          element path, which a source with no scalar takes to `text` and `bpchar` only.
        - other: the GiST deferral (`0A000`) reads the class's carrier, as for a scalar.
        - dead once the type is its entry: the scalar store's literal decode and identity, and
          the scalar `bytea` cases of the literal coercion and the cast evaluator.
        - (c) the `varbytes` carrier (column, leaf and key codecs, the catalog tree's own column,
          the span filter's element length test, a key bound's seek scalar): `carrierVarbytes`,
          a carrier constant of the class, as for `bytes(n)`.

        *Built (every core) for `uuid` and `bytea`* (2026-12-11, no format change). `scalarUuid` and
        `scalarBytea` are gone; each type is its entry everywhere (`builtinTypeNamed` resolves a
        built-in name to a scalar or a scalarless entry), and every corpus record, cost, EXPLAIN
        text, parameter type and file byte is unchanged. The lanes are `BenchmarkCarrier*` (insert, scan, filtered scan and index
        probe over a `uuid` and a `bytea` column, `carrier_lanes_bench_test.go`). In TS the
        `ScalarType` union drops `"uuid"` and `"bytea"` and gains the carriers `"bytes"` and
        `"varbytes"`; a signature type names the entry itself, so Go's `isHost` (a host type that
        is no built-in) is `sigIsRegistered` beside the plain `sigIsHost` guard, and a SQL/JSON
        `RETURNING` or `JSON_TABLE` column type is a `Type` rather than a scalar. In Rust the
        `ScalarType` enum drops `Uuid` and `Bytea` for the hidden carriers `CarrierBytes` and
        `CarrierVarbytes`; a preloaded `SigType::Host` marks itself `preloaded`, so
        `SigType::is_host` is Go's `isHost` and a kernel node over a `uuid` or `bytea` result
        carries the class carrier. The reserved operator memo, keyed by built-in scalar before,
        gives each scalarless built-in a row of its own: without it a `uuid` comparison re-ran
        the matcher on every plan, an 11% loss on the index-probe lane.

        `json` keeps (b): its values stay `ValJSON`, the value kind its codec (`json_io`) names,
        and an entry whose codec names one is inline with no scalar member. Its resolved kind
        `rtJson` retires with the member: `json` is `rtHost` over its entry.
        - (a) type name lookups, the `json` family's parameter type and every catalog or
          kernels.toml slot and result naming `json` (the builders, `json_agg`, `to_json`, the
          SQL/JSON constructors): the entry, as for `bytea`.
        - (a) the hints a `json` context passed (an assignment, `json_to_record`'s argument, a
          cast's `$N`): the host path adopts the literal or parameter by the entry's input.
        - (a) the access operators, the SQL/JSON context check, `IS JSON`, `JSON()`, a
          `JSON_TABLE` context and `FORMAT JSON`: the entry's resolved type.
        - (a) the casts to `json`: casts.toml's `text`, `bpchar` and `jsonb → json` are I/O casts
          to the entry (the source's text read by its input), resolved by the host cast's branch
          for an inline entry; the identity cast keeps its node (its cost); any other source is
          `42804` with the same text, and a cast from `json` keeps its deferral text. A `json`
          array element cast keeps the scalar element path (`0A000` or `42804` as before).
        - (a) assignment: `jsonb → json` (an assignment cast) passes at resolve and converts at
          the store, unmetered as before; `INSERT … SELECT` the same.
        - other: not comparable, by the entry's kind, so ordering, grouping, `DISTINCT`, the
          index gates and the GiST deferral answer as before; no B-tree class; a lane result's
          UTF-8 check reads the codec.
        - dead: the scalar store's `json` arms, the cast evaluator's `json` targets, the inline
          scalar reader's and the statistics key's `json` cases.
        - (c) the `varbytes` carrier, as `bytea`'s; a stored body is UTF-8 checked on read
          (`XX001`), as the scalar codec checked it.

        *Built (every core) for `json`* (2026-12-11, no format change): `scalarJson` and
        `rtJson` are gone, and every corpus record, cost, EXPLAIN text, parameter type, error and
        file byte is unchanged (a probe of about 230 statements, rows, types, costs and errors, and
        the bytes of the file it builds, against 67a8b5de2). The lanes are `BenchmarkJSON*` (scan,
        operators, path queries, builders, store; `json_bench_test.go`). TypeScript as built: `"json"` leaves `ScalarType` and the resolved
        `{kind: "json"}` becomes `{kind: "host"}` over the entry; the reserved-operator memo keys a
        scalarless built-in by its entry's name, so `json` operands stay memoized; the
        `jsonb → json` cast and store take `jsonb_out`'s text without re-checking it (it is
        well-formed json); a probe of about 290 statements and its file is unchanged against
        0efba215d. Rust as built: `ScalarType::Json` and `ResolvedType::Json` are gone; the entry
        carries its `InlineKind`, a cast into it is a `Cast` node naming the entry, and the
        reserved-operator memo gives it a row as it does `uuid` and `bytea`; a json element admits
        no GIN term and a json key no btree class (`json_ops`), as before; a probe of about 260
        statements (ANALYZE over `json` and `json[]`, json-result expression indexes among them) and
        its files are unchanged against 0efba215d.

        Two parameter contexts the retired scalars' hints supplied were lost by the `uuid`,
        `bytea` and `json` retirements and are restored (every core, 2026-12-11; Rust with its
        `jsonb` retirement): a `VALUES` column typed
        by a built-in row types its `$N` rows by the entry, and a bare `$N` element of the
        `ARRAY[…]` operand beside a built-in (`u = ANY(ARRAY[$1])`) takes the entry, as a
        string-literal element does (array-functions.md §11.3); a host-registered type's `$N`
        stays unknown in both, as before (`params/builtin_contexts.test`). The `json` retirement
        also gave an `ANALYZE` over a `json` column and an expression index of a `json` result
        `XX001`; both answer as before (no distribution; `0A000`).

        `jsonb`. It keeps (b), `ValJSONB`, which `jsonb_io` already names.
        Its resolved kind `rtJsonb` retires to `rtHost` over the entry, as `rtJson` did.
        - (a) as `json`: name lookups, catalog and kernels.toml slots and results (the `jsonb_*`
          functions and operators, `to_jsonb`, the builders), the hints (an assignment, a cast's
          `$N`, a jsonpath function's document), the SQL/JSON context, `JSON_TABLE` columns and
          `RETURNING jsonb`: the entry.
        - (a) the casts: `text → jsonb` and `json → jsonb` are casts.toml I/O casts into the entry
          (`jsonb_in` canonicalizes), so the inline-entry branch of the host cast takes them; the
          deferral text for a cast from `jsonb` keeps its wording by its family.
        - other: comparable, unlike `json`. `classifyComparable`'s jsonb arm (only with another
          `jsonb` or a bare `NULL`, else `42804`) becomes the entry's rule; the order and hash read
          the value kind, unchanged. The GIN admission (`jsonb_ops`) and the GIN bound's
          `jsonb` flag read the entry; the key deferral (not key-encodable, `0A000`) and the
          statistics and `optimize.go` exclusions read the `jsonb` class (`layoutJsonb`), not the
          type, as no host may claim that class.
        - (c) the `jsonb` class's carrier (column, leaf codec, the statistics key): a carrier
          constant `carrierJsonb` naming no type, as `carrierVarbytes`.
        - dead: the scalar store's and cast evaluator's `jsonb` targets (the store takes
          `ValJSONB` by the entry's kind), `coerceStringLiteral`'s `jsonb` case.

        *Built (every core) for `jsonb`* (2026-12-11, no format change). Go as built:
        `scalarJsonb` and `rtJsonb` are gone. The class rules are stated on the class (`layoutJsonb`): a host type's key,
        expression-index result, hash-join key and distribution all refuse it, which no host type
        can reach (the class is closed) and so is the `jsonb` type's rule alone. The deferral
        text for a cast from an inline entry reads its value kind (`ValJSON`, `ValJSONB`,
        `ValJSONPath` share "casting a json value"), not its family. Every corpus record, cost,
        EXPLAIN text, parameter type, error and file byte is unchanged (probes of about 400
        statements over `jsonb`, `jsonb[]`, a domain, a composite field, spilled values, GIN and
        expression indexes, parameters and the file they build, against 7a739dc43).

        TypeScript as built (2026-12-11): as in Go, the `jsonb` member of
        `ScalarType` and the `{kind: "jsonb"}` resolved type are gone; `JSONB_HOST` is the type,
        `JSONB_RT` its resolved type and `jsonbcarrier` the class carrier. The class rules read the
        class (`HostTypeEntry.keyable`, `layoutKeyable`, `layoutInClass`, `rtInClass`). One fix fell
        out: a column-definition list of `unnest(record[])` now matches a field of a type with no
        scalar member by its entry, so a `uuid`, `bytea` or `json` field fits its own type (TS
        reported `42804` "Returned type uuid …, but query expects uuid"; Go and Rust accepted
        it). Otherwise every corpus record, cost, EXPLAIN text, parameter type, error and file
        byte is unchanged (probes of about 1,100 statements, their reopened files and bytes,
        against 4bb8901b3).

        Rust as built (2026-12-11): `ScalarType::Jsonb` and `ResolvedType::Jsonb` are gone;
        `ScalarType::CarrierJsonb` is the class carrier and `ResolvedType::jsonb()` the entry's
        resolved type. The class rules read the class (`HostLayout::keyable`,
        `HostTypeEntry::keyable`, `ResolvedType::in_class`), and `JSON(…)` and `RETURNING jsonb`
        cast through a `Cast` node naming the entry. Rust took 7a739dc43's parameter contexts in
        the same change. Every corpus record, cost, EXPLAIN text, error and file byte is unchanged
        (probes of about 740 statements and their files, against 4bb8901b3), except the
        parameter-context records (`params/builtin_contexts.test`), which now type their `$N` as
        Go's and TypeScript's do. The json lanes, a `jsonb` hash join and the planning lanes
        bench within 3% of 4bb8901b3.

        `jsonpath` (inventory; not built). It keeps (b), `ValJSONPath`, which `jsonpath_io` names;
        its class is `varbytes` and it is not comparable, so it follows `json` nearly line for
        line (`rtJsonPath` → `rtHost`, the store and reader through `carrierVarbytes`, the
        literal and cast arms of the resolver). One job does not: a jsonpath **literal** compiles
        under the session's property table (its `like_regex` flags, jsonpath.md §2.3), while the
        codec's input reads the ASCII table. The literal adoption beside a `jsonpath` slot (the
        path argument of the `jsonb_path_*` functions and the SQL/JSON functions, a cast's
        literal, an assignment) must keep the session compile, so the host path's literal
        adoption for this entry calls the session-aware compile rather than the codec's input
        (an entry-level input that reads the session, not a type-name test).

        Its casts do not follow `json`'s either (found building `jsonb`, 2026-12-11). A cast into
        `jsonpath` is its own branch of the resolver: a `NULL` or `jsonpath` operand is returned
        with **no** cast node (so no cast cost, where the inline-entry identity keeps a node); a
        `text` or `bpchar` operand is a per-row compile through the session's property table,
        metered as `jsonpath_compile` per byte (jsonpath.md §7), not `castIntoEntry`'s unmetered
        I/O read; `$N::jsonpath` types the parameter; any other source is `42846` ("cannot cast
        type … to jsonpath"), where the host cast's branch reports `42804`. Retiring it therefore
        needs either those three rules as properties the host cast branch reads from the entry
        (a node-free identity, a metered compile as the cast's evaluation, the refusal code), or a
        decided change of cost and error code; neither is a type-name test.

        *Built (every core) for `jsonpath`* (2026-12-11, no format change): `scalarJsonPath` and
        `rtJsonPath` are gone (Rust: `ScalarType::JsonPath` and `ResolvedType::JsonPath`; TS: the
        `"jsonpath"` scalar and resolved kind), taking the first route. The three cast rules are properties of the
        entry, which its codec (`jsonpath_io`) binds and the host cast branch reads: a
        **session input** (the input a cast or a literal reads under the session: `jsonpath_in`
        compiling with the session's property table, and charging `jsonpath_compile` per byte
        plus the regex compile when a per-row cast passes its meter), a **bare identity** (a cast
        of the type into itself, or of `NULL`, is its operand with no node) and a **cast refusal**
        (the SQLSTATE of a cast from a source with no cast, `42846`, with the same text). Every
        literal read of an inline entry — a typed literal, a literal adopted beside a slot or a
        sibling, a store, an array element or composite field, a set-operation arm, a
        `JSON_TABLE` column — reads the session input where the entry has one. The `@?`/`@@`
        right operand, the SQL/JSON path argument and the `JSON_TABLE` root path resolve under the
        entry's resolved type. Every corpus record, cost, EXPLAIN text, parameter type, error and
        file byte is unchanged (probes of about 400 statements over `jsonpath`, `jsonpath[]`, a
        domain, a composite field, casts, `like_regex` flags, `CASE`/`COALESCE`/`ARRAY[…]`/
        `VALUES` with literals and `$N`, expression indexes, set operations, `JSON_TABLE` and the
        file they build, against dbd44be78; now pinned in `json/jsonpath_column.test`). Rust
        matches (probes of about 1,150 statements per mode — memory, memory with the Unicode
        casing table, and file — against 693839fc2: only the records below move), and so does TS
        (probes of about 1,250 statements — memory, file, reopen and the file's bytes, the
        `jsonpath` probe also with the Unicode casing table — against 693839fc2: byte-identical;
        only the corpus records below move).

        Two answers the `json` and `jsonb` retirements had moved, unpinned, answer as before every
        retirement (every core, 2026-12-11), each read from the entry: a bare string literal in an
        `INSERT … SELECT` list into a `json`, `jsonb` or `jsonpath` column is `text` and `42804`,
        not stored (grammar.md §24: an inline entry takes no select-list literal; PostgreSQL stores
        it, ledgered, `dml/text_storage_assign.test`), and `ANALYZE` over an array of `json` or
        `jsonpath` has no element terms where it gave `XX001` (an inline entry with no equality is
        no GIN element, `query/statistics_p9.test`). A third: an `ON CONFLICT` element decorated
        `json_ops` or `jsonpath_ops` is `42704` (no B-tree class, as PostgreSQL), where the `json`
        retirement made it `42P10` — a scalarless entry names a B-tree class only when it has an
        equality (`dml/insert_on_conflict_decorations.test`). A `uuid` or `bytea` column in a
        `json_to_record` definition list is read by its input, as before and as in PostgreSQL
        (`json/json_record.test`). A fourth, found by review: an `unnest(record[])` column
        definition list compared a field with its declared column by scalar alone, which every
        scalarless entry shares, so a `uuid` field declared `bytea` (or `json` declared `jsonb`)
        was accepted; a host-path field now matches only the same entry (`42804` otherwise, as
        PostgreSQL; `types/record_unnest_coldef.test`).

        *The datetime members (inventory, Go, 2026-12-11).* `date`, `time`, `timestamp`,
        `timestamptz` and `interval` keep (b): their values stay `ValDate`, `ValTime`,
        `ValTimestamp`, `ValTimestamptz` and `ValInterval`, the kinds their codecs name, so each is
        an inline entry with no scalar member as `json` is. Unlike `json`, each is an **integer
        class** (date `int32`; time, timestamp, timestamptz `int64`) or its own (`interval`), so
        (c) is the class's carrier (`scalarInt32`/`scalarInt64`), which an `i32`/`i64` column also
        uses: every path that reads a stored integer must make the entry's value
        (`hostIntValueOf` by the codec's kind), never `ValInt`, and any test of the carrier
        scalar alone must also test that the type has no entry. Shared machinery, in the order it
        moves:
        - (a) name lookups, a family's parameter type and the catalog and kernels.toml slots
          (`familyMembers` lists scalarless entries after the scalars), as for `json`.
        - (a) the literal hints: `coerceStringLiteral`'s arms and the select-list literal rule
          (`stringLiteralAdaptsTo`, a list of these five names) become a codec property,
          `selectLiteral` (a bare select-list literal is stored, grammar.md §24).
        - (a) the casts into each: one resolver block per target (the `reDateConvert` node, keyed
          on its `result` scalar), the session-zone `nonimmutable` flags, and the literal fold.
          They stay the target's own rules, reached from the host cast by the entry; the node's
          target becomes its value kind and EXPLAIN names the entry.
        - (a) typmods: `time(p)`, `timestamp(p)`, `timestamptz(p)` and the interval qualifier.
          A scalarless entry took none (`0A000`); the codec's typmod rule (`precision`,
          `interval`) now validates a declared one, packs it into the type reference as before,
          and applies it to an inline value (`inlineTypmod`).
        - other: `classifyComparable`'s cross-family arms (each family's own message), `extract`'s
          source kinds, `AT TIME ZONE`, `date_trunc`, `make_*` results, `generate_series` and the
          window `RANGE` offsets read the resolved kind (`rtTimestamp` …), which becomes the entry test.
        - other: the stored-range check (`time` outside 0..24:00 is `XX001`) moves from the scalar
          reader to the codec (`storedValid`), read wherever an integer class value is decoded.
        - (c) **ranges**: `daterange`, `tsrange` and `tstzrange` name their element by its scalar
          (`ranges.toml`, `rangeForElement`, `elementScalar`, `RangeElem`, about 140 sites); `time`
          and `interval` have no range, so they move first and the three others need the range
          element to become an entry (a range over a host type's element is the same move).

        *Built (Go) for `time`* (2026-12-11, no format change): `scalarTime` and `rtTime` are gone;
        `time` is `rtHost` over its entry, its values `ValTime` through the codec's kind, its
        column a `scalarInt64` carrier with the entry. Its codec (`time_io`) binds four entry
        properties: `selectLiteral`, `storedValid` (`isValidTime`), a declared-typmod rule (the
        `precision` rule: `0..6`, `22023`) and `inlineTypmod` (rounding, time.md §4). A cast into
        `time` keeps its resolver block, now reached from the host cast by the entry; the type
        directory writes a scalarless entry's typmod, as the scalar's; the `CREATE TABLE AS`,
        column default and `ALTER … TYPE` paths carry it. The Go layout rows gain the types'
        `aliases` (Go only for now), from which a scalarless entry resolves `time without time
        zone`. Every corpus record, cost, EXPLAIN text, parameter type, error and file byte is
        unchanged (probes of about 12,000 corpus statements, a 230-statement datetime file probe
        and a 180-statement `time` file probe — keys, `time[]`, `time(p)[]`, a domain, a composite
        field, a generated column, GIN and expression indexes, `ANALYZE`, `VALUES`/`ARRAY[$N]`/
        `CASE` parameters, casts and the file reopened — against 3f2ffa85b). The lanes are
        `BenchmarkDatetime*` (`datetime_bench_test.go`).

        *Built (TS) for `time`* (2026-12-11, no format change): `"time"` leaves `ScalarType` and
        `ResolvedType`; `time` is `{kind: "host"}` over its entry (`TIME_RT`), its values
        `{kind: "time"}` through the codec's kind, its column the `i64` carrier with the entry. The
        same four codec-bound properties, the cast block (`resolveCastToTime`, reached from
        `resolveHostCast`, a host type's registered cast into `time` included), the type directory's
        typmod, and the `CREATE TABLE AS`, default, integrity-check and `jed_columns` paths; a
        `dateConvert` node names its target's value kind, `time` included. The TS layout rows carry
        the `aliases` too. A scalarless inline entry's expression key (`encodeTypedKey`, `ANALYZE`'s
        statistics) keys by its carrier. Every corpus record, cost, EXPLAIN text, parameter type,
        error and file byte is unchanged against 1e3ecac04's TS sources (the same corpus, datetime,
        `time` and record probes, a typmod and integrity-check probe and a 50-statement
        operator/aggregate probe, memory and file, the file reopened).

        *Built (Rust) for `time`* (2026-12-11, no format change; the last core): `ScalarType::Time`
        and `ResolvedType::Time` are gone; `time` is `Type::Host` over its entry, its values
        `Value::Time` through the codec's kind, its column `ColType::Host` over the `i64` carrier.
        The same four codec-bound entry properties (`select_literal`, `stored_valid` — a range, read
        wherever an integer-class body is decoded — `inline_typmod`, `decl_typmod`); the cast block
        (`resolve_cast_to_time`, reached from `resolve_host_cast`, a host type's registered cast
        into `time` included); `RExpr::DateConvert` names a `DateTarget` rather than a scalar; the
        type directory's typmod; the `CREATE TABLE AS`, default, integrity-check, JSON-record and
        `jed_columns` paths. A scalarless inline entry keys (primary, index and `ANALYZE`
        statistics keys) and GIN-fits by its carrier. The Rust layout rows carry the `aliases`, and
        `preloaded_named` resolves a scalarless built-in from them. Every corpus record, cost,
        EXPLAIN text, parameter type, error and file byte is unchanged against 1e3ecac04's Rust
        sources (about 12,500 corpus statements, and a `time` file probe — keys, `time[]`,
        `time(p)[]`, a domain, a composite field, a generated column, GIN, expression and partial
        indexes, `ANALYZE` over each, parameters, casts both ways, `CREATE TABLE AS`, views, `MERGE`,
        `ALTER … TYPE`, defaults, a host cast into `time` and the file reopened).

        *Built (Go) for `interval`* (2026-12-11, no format change): `scalarInterval` and
        `rtInterval` are gone; `interval` is `rtHost` over its entry, its values `ValInterval`
        through the codec's kind, and its class (`interval`, 16-byte span) stores through a carrier
        constant naming no type, `carrierInterval`, as `carrierJsonb`. Its codec (`interval_io`)
        binds `selectLiteral`, the declared-typmod rule (the qualifier and `(p)`, packed as before),
        `inlineTypmod` (the qualifier's and precision's adjustment of a value) and one property new
        here, a **typmod input**: the text read under a declared qualifier, where a bare field
        reads as the qualifier's last field (`'5'` under `HOUR` is five hours, interval.md §6.1),
        which the codec's plain input cannot do. Every read of a text under a declared typmod —
        a store, a composite field (a literal, a record text, `json_populate_record`), a
        definition-list column of `json_to_record` and a `JSON_VALUE`/`JSON_TABLE` item — reads
        it. A cast into `interval` is its own resolver block reached from the host cast by the
        entry (as `time`'s), and a cast from it keeps its deferral text (`0A000`), read from its
        value kind. A kernel node over an `interval` result computes at the class carrier
        (`hostSigType.nodeScalar`), so the evaluator's interval arms are unchanged; a string
        literal beside an `interval` operand of an arithmetic operator reads by the entry's input
        (`'10:00' + INTERVAL '1 hour'` is an `interval`, as before). The cross-family comparison
        arms keep each family's message. Every corpus record, cost, EXPLAIN text, parameter type,
        error and file byte is unchanged (probes of about 24,800 corpus statements over the
        datetime and range files, the 230-statement datetime file probe and a 180-statement
        `interval` file probe — qualifiers on columns, a domain, composite fields, arrays and a
        generated column, keys, B-tree, GiST, GIN and expression indexes, `EXCLUDE`, `ANALYZE`,
        aggregates, window `RANGE` offsets, casts and `$N` contexts — against 1e3ecac04).

        *Built (TS) for `interval`* (2026-12-11, no format change): `"interval"` leaves
        `ScalarType` and `ResolvedType`; `interval` is `{kind: "host"}` over its entry
        (`INTERVAL_RT`), its values `{kind: "interval"}` through the codec's kind, and its class
        stores through the carrier constant `"intervalcarrier"` (as `"jsonbcarrier"`). The same
        four codec-bound properties, the typmod input (`typmodInput`, read through the entry's
        `readUnderTypmod` at a store, a composite field from a literal or a record text, and the
        JSON record and `JSON_VALUE`/`JSON_TABLE` paths), the cast block (`resolveCastToInterval`,
        reached from `resolveHostCast`) and the `0A000` cast-from refusal, a kernel node computing
        at the carrier (`sigNodeScalar`, in `bindReservedOperator` and `engineKernelNode`), the
        literal pre-resolve beside an `interval` operand, and `classifyComparable`'s order. The
        inline-scalar reader admits the carrier. Every corpus record, cost, EXPLAIN text,
        parameter type, error and file byte is unchanged against 1e3ecac04's TS sources (the
        24,000-statement corpus probe, the 217-statement datetime and 143-statement `interval`
        probes, memory and file, the file reopened).

        *Built (Go): a range's element is a type, not a scalar* (2026-12-11, no format change),
        the move `date`, `timestamp` and `timestamptz` wait on. A range's element is named by its
        range — `rangeElem`, the index of its descriptor in `ranges` — and is the built-in type
        the descriptor names, resolved once by name to its type, column type and resolved type (a
        scalar today for all six, an entry once its member retires). Every lookup that keyed a
        descriptor by the element's scalar (`rangeForElement`, `elementScalar`,
        `rangeNameForElement`, `resolvedRangeElementScalar`) keys it by the element type's name;
        a reRangeCtor/reRangeOp node, a kernel call and a bound operator carry the `rangeElem`.
        The value paths read the element's column type: a bound or element operand is coerced
        through it (`coerceForStore` for an entry, `storeValue` for a scalar), a bound text read
        by its input, a key bound encoded at its carrier's width; canonicalization reads the
        bound's value kind (a date's infinity sentinels and finite maximum), not the element
        scalar. A range read from a file names its element by the slot's entry. The resolver's
        context hints for a bound or element operand (`resolveRangeCtor`'s argument hint, the
        `@>`/`<@` element operand, now `reResolveUnder` the element's resolved type) and
        `rangeBoundAssignable` (by resolved kind) are each member's (a) jobs, which its own
        retirement moves. Every corpus record, cost, EXPLAIN text, parameter type, error and file
        byte is unchanged (the 24,800-statement corpus probe and a 150-statement file probe over
        all six range types — literals, constructors, operators and functions, B-tree, GiST and
        multicolumn GiST indexes, a range primary key and a three-range one, `EXCLUDE`,
        `ANALYZE`, casts, domains, composite fields, `json_populate_record`, hash joins, the
        file reopened — against 1e3ecac04). The lanes are `BenchmarkRange*`
        (`range_bench_test.go`).

        *Built (TS): a range's element is a type, not a scalar* (2026-12-11, no format change):
        `RangeElem`, the descriptor's index in `RANGES`, resolved once by name to its `Type`,
        `ColType` and `ResolvedType` (`rangeElemType`, `rangeElemCol`, `rangeElemResolved`);
        `rangeElemOfType` / `rangeElemOfCol` / `rangeElemOfResolved` replace the scalar-keyed
        lookups. The `rangeCtor` and `rangeOp` nodes, a kernel call and a bound operator carry it;
        a bound or element operand is coerced through the element's column type
        (`rangeElemCoerce`), a bound text read by its input, a key bound encoded at its carrier's
        width; canonicalization reads the bound's value kind. The type directory names a range's
        element by its slot's entry (both corrupt-file messages kept), the GiST opclass and the
        hash-join gate read the element, the integer `GROUP BY` lane has its own
        `integerLaneResult`, and the `@>`/`<@` element operand is `reResolveUnder` the element's
        resolved type. Every corpus record, cost, EXPLAIN text, parameter type, error and file
        byte is unchanged against 1e3ecac04's TS sources (the corpus probe and a 132-statement
        probe over all six range types, memory and file, the file reopened).

        *Built (Rust) for `interval`* (2026-12-11, no format change; the last core):
        `ScalarType::Interval` and `ResolvedType::Interval` are gone; `interval` is `Type::Host`
        over its entry (`ResolvedType::interval()`), its values `Value::Interval` through the
        codec's kind (`InlineKind::Interval`), and its class stores through the carrier constant
        `ScalarType::CarrierInterval` (as `CarrierJsonb`): its body is fixed-width (16 bytes) in a
        leaf, its key the class's lossy span, never derived back into a body. The same four
        codec-bound properties, the typmod input (`typmod_input`, read through
        `read_under_typmod` at a store, a composite field from a literal or a record text, and
        the JSON record and `JSON_VALUE`/`JSON_TABLE` paths), the cast block
        (`resolve_cast_to_interval`, reached from `resolve_host_cast`) and the `0A000` cast-from
        refusal by value kind, a kernel node computing at the carrier (`SigType::scalar`), the
        literal pre-resolve beside an `interval` operand, and `classify_comparable`'s order. The
        inline-value reader admits the carrier. Every corpus record, cost, EXPLAIN text,
        parameter type, error and file byte is unchanged against 15c220b9c's Rust sources (the
        24,800-statement corpus probe, the 221-statement datetime probe, the 144-statement
        `interval` probe and a 32-statement typmod-input probe, memory and file, the file
        reopened).

        *Built (Rust): a range's element is a type, not a scalar* (2026-12-11, no format change;
        the last core): `range::RangeElem`, the descriptor's index in `RANGES`, resolved once by
        name to its `Type`, `ColType` and `ResolvedType` (`ty`, `col`, `resolved`), with
        `of_type` / `of_col` / `of_resolved` replacing `range_for_element`, `element_scalar`,
        `range_name_for_element` and `resolved_range_element_scalar` (a scalar member's element is
        a table lookup, built once from the names, as the key paths ask it per value). The
        `RangeCtor` and `RangeOp` nodes, a kernel call and a bound operator carry it; a bound or
        element operand is coerced through the element's column type (`RangeElem::coerce`), a
        bound text read by its input (`read_text`), a key bound encoded at its carrier's width;
        canonicalization reads the bound's value kind. The type directory names a range's element
        by its slot's entry (both corrupt-file messages kept) and writes an entry element's
        reference; the GiST opclass and the hash-join gate read the element, the integer
        `GROUP BY` lane has its own `integer_lane_result`, and the `@>`/`<@` element operand is
        `re_resolve_under` the element's resolved type. Every corpus record, cost, EXPLAIN text,
        parameter type, error and file byte is unchanged against 15c220b9c's Rust sources (the
        corpus probe, a 133-statement probe over all six range types and a 33-statement
        canonicalization, hash-join and `GROUP BY` probe, memory and file, the file reopened).

        *Built (Go) for `date`* (2026-12-11, no format change): `scalarDate` and `rtDate` are gone;
        `date` is `rtHost` over its entry, its values `ValDate` through the codec's kind, its column
        a `scalarInt32` carrier with the entry, and `daterange`'s element is the entry. Its codec
        (`date_io`) binds `selectLiteral` and one property new here, a **clock literal**: the
        literals naming the transaction clock (`'today'`, `'now'`, `'tomorrow'`, `'yesterday'`,
        STABLE) and its constant `'epoch'` (date.md §6). Every place a scalarless entry adopts a
        string literal reads it first (`hostClockLiteral`: a bare literal beside a `date`
        operand, a typed literal, a cast literal, a `CASE`/`VALUES`/`ARRAY`/set-operation sibling,
        a function or range-constructor argument, a column default, which stays an expression
        default for a clock-relative literal), so a clock literal is the same STABLE node as
        before. A cast into `date` is its own resolver block (`resolveCastToDate`) reached from the
        host cast by the entry, as `time`'s and `interval`'s; its node (`reDateConvert`) names its
        target by entry, and a cast from `date` to a type it has none to keeps its deferral text,
        read from its value kind. `make_date`'s result, `extract`'s source kind, the JSON `PASSING`
        kinds, the comparison arms (`date`'s own message beside an unrelated family) and the date
        arithmetic read the entry. A range constructor's and `@>`/`<@`'s element operand resolves
        under the element type (`resolveArgAdopting`: a scalar's hint, else the entry's literal
        rule and parameter type), and `rangeBoundAssignable` tests an entry element by identity.
        A domain default over an inline built-in converts a bare literal now, as a column default
        does, so its error is the store's (`cannot store an integer value in date column …`), and
        an element cast from an array of `date`, `time` or `interval` to `text[]`, `varchar[]` or
        `bpchar[]` is the element cast every type takes. Both had moved for `time` and `interval`
        at their retirements, unpinned, and answer again as before them (`cast/scalar_to_text.test`
        now pins the array casts; a json-family element stays `0A000`, as it always was). Every
        other corpus record, cost, EXPLAIN text, parameter type, error and file byte is unchanged
        (the 24,800-statement corpus probe, the datetime, range, `time` and `interval` file
        probes, and a 150-statement `date` file probe — clock literals in every adoption context
        and as column and domain defaults, keys, B-tree and GiST indexes, `daterange`
        constructors and element operators, casts both ways and element-wise, `extract`,
        arithmetic, aggregates, `$N` contexts, `ALTER … TYPE`, generated columns, the file
        reopened — against 467b8e4a7).
        *Built (Go) for `timestamp`* (2026-12-11, no format change): `scalarTimestamp` and
        `rtTimestamp` are gone; `timestamp` is `rtHost` over its entry, its values `ValTimestamp`
        through the codec's kind, its column a `scalarInt64` carrier with the entry, and
        `tsrange`'s element is the entry. Its codec (`timestamp_io`) binds `selectLiteral` and
        `inlineTypmod` (`timestamp(p)` rounding, timestamp.md §8), as `time_io` does; the declared
        typmod is the `precision` rule it already named. A cast into `timestamp` is its own
        resolver block (`resolveCastToTimestamp`) reached from the host cast by the entry — a
        string literal read by the input and rounded by the target's typmod, runtime text and
        `timestamptz` STABLE, `date` immutable — and a cast from it to a type it has none to keeps
        its deferral, read from its value kind. The evaluator's `timestamp ± interval` and
        `date ± interval` arms dispatch on the operands' value kinds, not the node's result
        scalar (a timestamptz operand still shifts in the session zone, charged per consult);
        `make_timestamp`'s result, `AT TIME ZONE`'s, `date_trunc`, `extract` and the JSON
        `PASSING` kinds read the entry; `timestamp` keeps its own comparison message beside every
        other family (`ownCompareMessage`) and a timestamp × timestamptz pair stays `42804`. A
        built-in's field or token read from text under a declared typmod
        (`readUnderTypmod`: record text, `json_populate_record`, `json_to_record`) applies its
        codec's `inlineTypmod` after its input, so a `timestamp(0)` field read from record text
        rounds as its scalar did; a `time(p)` field had stopped rounding there at `time`'s
        retirement, unpinned, and rounds again as before it (`types/time_precision.test` now pins
        it; oracle unreachable). Every other corpus record, cost, EXPLAIN text, parameter type,
        error and file byte is unchanged (the 24,800-statement corpus probe; the datetime, range,
        `time`, `interval` and `date` file probes; a 200-statement `timestamp` file probe —
        `timestamp(p)` columns, arrays, defaults, domains and composite fields, keys, B-tree,
        GiST, GIN and expression indexes, `ANALYZE`, `tsrange` constructors and element operators,
        casts both ways and element-wise, arithmetic, `AT TIME ZONE`, `date_trunc`, `extract`,
        views and `CREATE TABLE AS`, the file reopened; and a parameter and session-zone probe
        under UTC, America/New_York and Asia/Kolkata — against 467b8e4a7). A range element of a
        built-in's own inline value is the element as it stands (`rangeElem.coerce`), which
        `BenchmarkRangeOperators` (+5% without it) needed.

        *Built (Go) for `timestamptz`* (2026-12-11, no format change): `scalarTimestamptz` and
        `rtTimestamptz` are gone; `timestamptz` is `rtHost` over its entry, its values
        `ValTimestamptz` through the codec's kind, its column a `scalarInt64` carrier with the
        entry, and `tstzrange`'s element is the entry. Its codec (`timestamptz_io`) binds
        `selectLiteral`, `inlineTypmod` (`timestamptz(p)` rounding) and one property new here, a
        **zone input**: the input a literal, a store, a cast from text, a bound parameter and a
        text read under a declared typmod take, which reads an offset-less wall clock in the
        session's time zone and records the consult (`inputZone.parseTimestamptz`, timezones.md
        §9.3), where the type-level input (`timestamptz_in` with no environment) reads UTC. It is
        the row's `session_input` (kernels.toml), which `TestEngineCodecsBound` now checks against
        the binding. Every text-input point of an entry takes the session input context, not a
        casing table: `parseHostIn`, `readUnderTypmod`, `storeInline` and the array, record and
        range text readers pass the `inputZone`, from which jsonpath's session input reads the
        casing table it read before. The zone input takes the zone by value and returns whether it
        consulted it (`parseTimestamptzIn`), which `parseHostIn` records: passing the `inputZone`
        through the codec's function value would move it to the heap at every stored cell (+6
        allocations a row in `BenchmarkDatetimeStore`, +8.5%). A resolve-time read of an offset-less literal (a literal
        beside a `timestamptz` operand or slot, a typed literal, a cast literal, a set-operation or
        `VALUES` sibling) notes the consult, so the plan stays uncacheable and non-immutable
        (`42P17` in an index expression or predicate) exactly as before. A cast into `timestamptz` is
        its own resolver block (`resolveCastToTimestamptz`) reached from the host cast by the entry —
        a string literal read by the zone input and rounded by the target's typmod; runtime text,
        `date` and `timestamp` STABLE per-row conversions (`reDateConvert` naming the entry) — and a
        cast from it to a type it has none to keeps its deferral text (`0A000`), read from its value
        kind. `timestamptz → text` stays STABLE with no trap class; `AT TIME ZONE`, `date_trunc` (its
        three-argument form only over `timestamptz`), `extract`, `make_timestamptz`, the
        `timestamptz ± interval` zone flag, the comparison arms (the timestamp family's own message)
        and the JSON `PASSING` kinds read the entry. One fast path widened: an `= ANY`/`@>`/`&&`
        array constant over an array column of any built-in's inline element (a `date[]`, a
        `timestamptz[]`) is a span-filter atom again (an element of the column's own kind always
        has a body), which the `date`, `time` and `timestamp` retirements had dropped to the generic
        path at the same cost. Every corpus record, cost, EXPLAIN text, parameter type, error and
        file byte is unchanged (all of the corpus, about 37,900 statements; the datetime, range,
        `time`, `interval`, `date` and `timestamp` file probes; and a 280-statement `timestamptz`
        probe — offset-less and offset literals in every adoption context, DST gaps and overlaps,
        `timestamptz(p)` columns, arrays, defaults (`now()`, `'now'`), domains and composite fields,
        keys, B-tree, GIN and expression indexes and zone-dependent partial and expression indexes
        (`42P17`), `ANALYZE`, `tstzrange`, casts both ways and element-wise, arithmetic across DST,
        `AT TIME ZONE`, `date_trunc`, `extract`, `to_char`, `JSON_VALUE`/`JSON_TABLE`/
        `json_to_record`/`json_populate_record`, `$N` in every context — run in memory under UTC,
        America/New_York, Asia/Kolkata, Australia/Lord_Howe and Europe/London, and in a file under
        America/New_York, reopened under Asia/Kolkata — against 9da84e8be).

        *Built (TS) for `date`, `timestamp` and `timestamptz`* (2026-12-11, no format change):
        `"date"`, `"timestamp"` and `"timestamptz"` leave `ScalarType` and `ResolvedType`; each is
        `{kind: "host"}` over its entry (`DATE_RT`, `TIMESTAMP_RT`, `TIMESTAMPTZ_RT`), its values
        its codec's kind (`{kind: "date"}`, `{kind: "timestamp"}`, `{kind: "timestamptz"}`), its
        column the `i32` or `i64` carrier with the entry, and `daterange`'s, `tsrange`'s and
        `tstzrange`'s elements the entries. As in Go: the codec properties (`date_io`'s clock
        literal, read by `hostClockLiteral` wherever a scalarless entry adopts a literal;
        `timestamp_io`'s and `timestamptz_io`'s `inlineTypmod`; `timestamptz_io`'s zone input,
        `parseTimestamptzIn`, taking the zone by value and returning the consult, which
        `parseTypeInputIn` records on the `InputZone` every text-input point now passes); the cast
        blocks (`resolveCastToDate`, `resolveCastToTimestamp`, `resolveCastToTimestamptz`, reached
        from `resolveHostCast`) and the `0A000` cast-from refusals by value kind; a range
        constructor's argument resolved under the element type (`resolveArgAdopting`); the
        operand-kind evaluator arms; `make_timestamp`'s and `make_timestamptz`'s entry results;
        `ownCompareMessage`; and the span-filter atom over any built-in's inline element. The same
        three moved behaviors answer again as before `time`'s and `interval`'s retirements (the
        `time[]` and `interval[]` → `text[]` element casts, a `time(p)` field read from
        record text rounding through `readUnderTypmod`, and a domain default over an inline
        built-in converting a bare literal at DDL time), now matching the corpus. One TS-only fix:
        a string literal beside `= ANY`/`<> ALL` over an array of a scalarless built-in's elements
        (`'2024-01-01' = ANY(date_arr)`, and likewise over `uuid[]`, `time[]` and `interval[]`)
        adopts the element type, as Go and Rust do; TS answered `42883` (unpinned by the
        corpus). `engine_codec.test.ts` checks each codec row's `session_input` against its bound
        zone input. Every other corpus record, cost, EXPLAIN text, parameter type, error and file byte is unchanged against
        5358df037's TS sources (the 37,900-statement corpus probe, memory and file; the datetime,
        range, `time`, `interval`, `date` and `timestamp` probes; and a 280-statement
        `timestamptz` probe in memory under UTC, America/New_York, Asia/Kolkata,
        Australia/Lord_Howe and Europe/Paris, and in a file under America/New_York, reopened
        under Asia/Kolkata). TS's `ScalarType` members are now the nine role types and the four
        class carriers (`bytes`, `varbytes`, `jsonbcarrier`, `intervalcarrier`).

        *Built (Rust) for `date`, `timestamp` and `timestamptz`* (2026-12-11, no format change; the
        last core): `ScalarType::{Date, Timestamp, Timestamptz}` and the matching `ResolvedType`
        variants are gone; each type is `Type::Host` over its entry (`ResolvedType::date()`,
        `timestamp()`, `timestamptz()`), its values `Value::Date`, `Value::Timestamp` and
        `Value::Timestamptz` through the codec's kind (`InlineKind`), its column the `i32` or `i64`
        carrier with the entry, and the three ranges' elements the entries. As in Go and TS: the
        codec properties (`date_io`'s `clock_literal`, read by `host_clock_literal` wherever a
        scalarless entry adopts a literal; `timestamp_io`'s and `timestamptz_io`'s
        `inline_typmod`; `timestamptz_io`'s `zone_input`, `parse_timestamptz_in`, taking the zone by
        reference and returning the consult, which `parse_host_in` records on the `InputZone` that
        `parse_host_in`, `read_under_typmod` and `store_host` now take at every text-input point,
        the resolve-time literal reads noting it through `session_zone` / `note_session_zone`); the
        cast blocks (`resolve_cast_to_date`, `resolve_cast_to_timestamp`,
        `resolve_cast_to_timestamptz`, reached from `resolve_host_cast`) and the `0A000` cast-from
        refusals by value kind; a range constructor's argument resolved under the element type
        (`resolve_arg_adopting`); the operand-kind evaluator arms for `date`/`timestamp` ±
        `interval`; the `make_*` entry results; `classify_comparable`'s family arms as guards
        (`own_compare_message` was unused and is gone); and the span-filter atom over any
        built-in's inline element. Two Rust-only fixes keep the observables: a slot of a built-in
        with no scalar member takes no numeric coercion through its class's carrier (otherwise
        `tsrange(1, 2)` would bind an `i64` into the `timestamp` slot instead of answering `42883`),
        and the estimator's constant probe reads the column's type to tell a `timestamptz`
        constant from a `timestamp`'s, both now seeking the `i64` carrier. A stored `date`,
        `timestamp` or `timestamptz` body decodes straight to its codec's inline kind ahead of the
        integer-class host path (without it, scanning a `timestamp` or `timestamptz` column was
        about 7% slower than its scalar's; with it the datetime and range lanes are within noise of
        5358df037, `XdContains` −6%). The same three moved
        behaviors answer again as before `time`'s and `interval`'s retirements (the `time[]` and
        `interval[]` → `text[]` element casts, a `time(p)` field read from record text rounding,
        and a domain default over an inline built-in converting a bare literal at DDL time, with
        the store's error and no position), now matching the corpus and Go.
        `every_codec_is_bound` checks each codec row's `session_input` against its bound zone
        input. Every other corpus record, cost, EXPLAIN text, parameter type, error and file byte
        is unchanged against 5358df037's Rust sources (the 24,800-statement corpus probe, memory
        and file, and in memory under America/New_York, Asia/Kolkata, Australia/Lord_Howe and
        Europe/Paris — the fixture tz data has no Europe/London; the datetime, range, `time`,
        `interval`, `date`, `timestamp` and `timestamptz` probes, the last under UTC,
        America/New_York, Asia/Kolkata, Australia/Lord_Howe and Europe/Paris and in a file under
        America/New_York reopened under Asia/Kolkata).

        *Item 5 is complete in every core (2026-12-11).* The scalar members are the nine role
        types' (`i16`, `i32`, `i64`, `text`, `bpchar`, `boolean`, `decimal`, `f32`, `f64`), beside
        four carrier constants that name no type (Go's `carrierBytes`, `carrierVarbytes`,
        `carrierJsonb`, `carrierInterval`; TS's `"bytes"`, `"varbytes"`, `"jsonbcarrier"`,
        `"intervalcarrier"`; Rust's `ScalarType::CarrierBytes`, `CarrierVarbytes`, `CarrierJsonb`,
        `CarrierInterval`); the `int32` and `int64` classes' carriers are the role integers' own
        members. Every other built-in is its preloaded entry alone.
     6. **The 5b exceptions revisited** (§5 item 1). *Decided 2026-12-11.* Each field a built-in
        type's registration carries that a host type's cannot (`HostType.newEntry`'s built-in-only
        fields) is classified below as opened to hosts, dissolved, or kept the built-ins' with a
        stated reason; four sub-steps build what is opened, each alone, Go first with Rust and
        TypeScript following.

        | Exception | Verdict |
        |---|---|
        | the family binding of the role types (`integer`, `float`, the `numeric` pseudo-family) | **kept** (D6's role core): a host member would change promotion and literal typing in statements that never name it (layout-classes §13.7 7b item 5, D1, layout-classes §14 item 12) |
        | the family binding of every other type (`bytea`, `uuid`, `date`, `time`, `timestamp`, `timestamptz`, `interval`, `json`, `jsonb`, `jsonpath`; each family has one member) | **dissolved** (6b): a slot naming the family is an exact slot of its one entry, so nothing is left for a host to set |
        | the inline value form (`valueKind`, `inline`, `scalar`) | **kept**: how a core holds a value is unspecified (spec-tiers §1, layout-classes §6); a host type of a fixed-width class is already held unboxed in its class's host form; an inline kind carries no type reference, so a host naming one would alias the built-in's identity (host-types §2.2) |
        | the inline I/O of the `float32`, `float64`, `decimal`, `interval` and `jsonb` classes | **opened** (6d, decision C1) |
        | typmod packing, `inlineTypmod`, `widthOfTypmod` | already a host's: `typmod_in`/`typmod_out`/`typmod_apply` and the class rule (host-types §2.5) |
        | `typmodInput` (text read under a declared typmod: interval's `'5'` under `HOUR`) | **opened** (6c, A-2): PostgreSQL's `typinput(text, typioparam, typmod)` |
        | the session and clock inputs (`timestamptz`'s zone input, `jsonpath`'s casing table, `date`'s clock literal) | **opened** (6c, decision C2) |
        | `storedValid` (`time`'s 0 … 24:00 check on decode) | **opened** with `time_io`'s offer (6d, A-3) |
        | `selectLiteral`, `castIdentityBare` | **kept** as per-type compatibility pins: a host type already has PostgreSQL's behavior (a select-list literal adapts, an identity cast is its operand) |
        | `castRefusal` (`jsonpath`'s `42846` beside every other type's `42804`) | **retired** (6a, decision C3): every missing cast is `42846`, as PostgreSQL |
        | `role`, `aliases` | out of scope: D6 settles the role, §5 item 2 the grammar forms |

        After 6a–6d, §5 item 1's bootstrap exceptions are D6's role core (the role types' ids and
        family groups) and the inline value form. No sub-step changes what a statement over
        built-in types computes; 6a changes SQLSTATEs only.

        **6a. Every missing cast is `42846` (C3).** An explicit cast (`CAST(x AS T)`, `x::T`) whose
        source has no cast to its target is `42846` *cannot cast type S to T* (PostgreSQL's
        `coerce_type` refusal; jed names the types its own way, `i32`), raised at resolve as every
        resolve-time error is. "No cast" means none in PostgreSQL either: no casts.toml row, no
        registered cast, no I/O cast to or from a string type, and no `pg_cast` row. It replaces
        jed's two other answers for such a pair: the strict-matrix `42804` (types.md §5: `boolean` ⇄
        `i16`/`i64`/`decimal`/float, `date` ⇄ `time`, an integer to `interval`, `time`, `uuid`,
        `json`, `jsonb` or a host type, `X[]` → `Y[]` over an element pair with no cast, a non-array
        to an array) and the `0A000` *casting from T is not supported yet* deferral where
        PostgreSQL has no cast either (a `date`, `time`, `timestamp`, `timestamptz`, `interval`,
        `uuid`, `json`, `jsonpath`, array or host source to a numeric or boolean target; a range to
        a range of another element type). `castRefusal` and its codec field retire: the inline
        built-ins (`json`, `jsonb`, `jsonpath`) and host types refuse through the one rule. Enums
        and composites already answer `42846`.
        - **Kept:** a cast PostgreSQL has and jed has not built stays `0A000` *… is not supported
          yet*: `jsonb` → `boolean`/`decimal`/`i16`/`i32`/`i64`/`f32`/`f64`, `bytea` ⇄
          `i16`/`i32`/`i64` (PostgreSQL 18's `pg_cast.dat`; so `1::bytea` moves from `42804` to
          `0A000`), a runtime text to a range, a composite-element array cast, the deferred casts
          to text. jed's deliberate extra casts (`uuid` ⇄ `bytea`) stay. Assignment and
          unification keep `42804`, as PostgreSQL's do (*column … is of type T but expression is of
          type S*, *UNION types … cannot be matched*); the ledgered unification pairs PostgreSQL
          reports as `42846` *could not convert type* are another path and stay ledgered.
        - **Corpus and tests.** Every record that pinned the old code moves to `42846`; the
          ledger entries for `cast/time_casts.test`'s four forbidden pairs and
          `params/binding.test`'s `5::interval` are removed; a new `cast/missing_cast.test`
          (PostgreSQL-comparable) covers the built-in pairs per-core unit tests held as a
          divergence, and the unit tests that pinned `42804` for a cast drop or move to it
          (CLAUDE.md §7).
        - No format, cost, plan or estimate change (a refused cast never plans), and no host API
          change. Docs: types.md, casts.toml's comments, host-types §5.1, layout-classes §13.9 item
          6, array.md, interval.md, time.md, error-fields.md, grammar.md and the web docs that name
          the code.

        *6a built (Go, 2026-12-11).* One refusal, `castMissingError` (the former
        `enumCastError`), serves every cast site: the boolean target and source, the numeric
        target from an enum, composite, array, range or host source (`castFromRefusal`'s per-kind
        deferrals are gone), the host and inline-built-in targets (`castRefusal` retired from
        `engineCodec` and `hostTypeEntry`), the `date`/`time`/`timestamp`/`timestamptz`/`interval`
        targets, the array cast (a non-array source; an element pair with no cast, including the
        host element path) and the range cast (any source but runtime text). `pgCastUnbuilt` names
        the pairs PostgreSQL casts that jed has not built — to or from a string type, PostgreSQL
        18's `bytea` ⇄ `i16`/`i32`/`i64`, `jsonb` → `boolean`/`decimal`/an integer/a float, one
        array level down too — which stay `0A000`, as does an element pair whose casts.toml row
        the element-wise cast does not run (`date[]` → `timestamp[]`, `42804` before). A
        boolean target no longer gives an integer literal beyond `i32` an `i32` context, so
        `5000000000::boolean` is the `i64` pair's `42846` (it was `42804`). A `42846` at a cast
        node is positioned at the `::` or `CAST` as `42804` was (`spec/errors/position_cases.txt`'s
        three no-conversion cases now `42846`). Corpus: 21 records moved to `42846`
        (`cast/time_casts.test` 4, `params/binding.test` 1, `ddl/create_cast_jed.test` 3,
        `ddl/create_operator_tx_jed.test` 1, `types/host_cast_grading_jed.test` 1,
        `types/host_codec_jed.test` 1, `types/host_conventions_jed.test` 10); 5 ledger entries
        removed; `cast/missing_cast.test` adds 40; the Go unit tests that pinned the old codes
        moved there (`TestBoolToNonI32Forbidden`, `TestNonI32ToBoolForbidden`,
        `TestLiteralBeyondI32ToBoolIsI64`, `TestInvalidJSONCastSourceIs42804`,
        `TestNonDatetimeSourceToDatetimeIsForbidden`, the element pair of
        `TestArrayForbiddenElementPairs`), and `TestUnbuiltPostgreSQLCastIs0A000` holds the
        deferrals. Oracle not reachable when built: the changed and added records are unchecked.
        Rust and TypeScript follow.

        *6a built (TypeScript, 2026-12-11).* As Go's: `castMissingError` (the former
        `enumCastError`, resolve.ts) and `pgCastUnbuilt` serve every site above, `castFromRefusal`
        and `castRefusal` (`EngineCodec`, `HostTypeEntry`, `Preload`) are gone, the boolean target
        skips the `i32` context for an integer literal beyond `i32` (`intLiteralBeyondInt32`), and a
        `cannot_coerce` at a cast node is located at the `::` or `CAST`. The TS unit tests that
        pinned the old codes moved to the corpus (cast_bool_int's three, json's invalid source,
        datetime_conversions' forbidden source, cast_array_runtime's element pair);
        cast_text_string_native's forbidden-source test became the `0A000` deferral test;
        host_types and the golden's definition-without-its-function read `42846`. Probe: every source (typed column and
        literal of each built-in, arrays, ranges, enum, composite, bare literals, `NULL`, `$1`,
        constants) cast to every target, 7,893 statements: 5,228 change against the parent
        commit, and every outcome (SQLSTATE, message, position) equals Go's.

        *6a built (Rust, 2026-12-11; the last core).* As Go's: `cast_missing_error` (the former
        `enum_cast_error`, resolve_func.rs) and `pg_cast_unbuilt` serve every site above;
        `cast_from_refusal` and the codec's `cast_refusal` are gone; the boolean target skips the
        `i32` context for an integer literal beyond `i32` (`int_literal_beyond_i32`); a
        `CannotCoerce` at a cast node is located at the `::` or `CAST`; and the element-wise array
        cast looks up the element pair's casts.toml row for a built-in entry target too, so an
        unrun row (`date[]` → `timestamp[]`) is `0A000`. The Rust tests that pinned the old codes
        moved to the corpus (cast_bool_int's three, json's invalid source, datetime_conversions'
        forbidden source, cast_array_runtime's element pair); cast_text_string_native's
        forbidden-source test became the `0A000` deferral test (`unbuilt_postgresql_cast_is_0a000`);
        host_types and the golden's definition-without-its-function read `42846`. Probe: every
        source (typed column and literal of each built-in, arrays, ranges, enum, composite, bare
        literals, `NULL`, `$1`) cast to every target, 10,631 statements in memory and file mode:
        7,090 change against the parent commit, and every outcome (SQLSTATE, message, position)
        equals Go's; the 36,787-statement corpus extract changes only in records the corpus now
        expects. One message moves with the code: a JSON_VALUE/JSON_QUERY behavior expression of a
        type with no cast reads `cannot cast type i32 to jsonb`, as Go's.

        **6b. The family binding dissolves for non-role types (A-1).** A family other than the
        role groups has one member (verify.rb checks it over catalog.toml `arg_families` and
        kernels.toml `families`); a slot naming it is an exact slot of that member's entry
        (`familyEntries`' mapping becomes the definition), and `argFamily`, `familyMatches` and
        `familyParamType` serve the role groups only. `literalAdapts`' type-name list becomes the
        rule host slots already follow (host-types §6.2): a string literal adapts into a slot of
        any non-role entry, and of the role types into `text`'s. No corpus result, cost, plan,
        error, host API or format change; resolve benchmarks, base and after alternating. Nothing
        becomes settable by a host: joining a one-member family would claim to be that built-in
        type (its rows' engine arms read the built-in's inline kind, and `$1` in the slot would
        name two types).

        *6b built (Go, 2026-12-11).* The `family` field of a type's entry is gone. A catalog slot
        naming a non-role type is that type's exact slot, spelled by its name (`typeSlotEntries`,
        the former `familyEntries`, keyed by name over the non-role built-ins): `slotMatches`
        matches a catalog slot (`arg_families`, a kernel's `families`) — a non-role built-in by its
        name, any other by `familyMatches` — and `slotParamType` and `catalogSlotOf` are its
        unknown-argument type and its inverse (`slotCatalogName`, the former `slotFamilyName`,
        reads a reserved registration's slot through it). `argFamily`, `familyMatches`,
        `familyParamType` and `familyMembers` serve the role groups and the `numeric`
        pseudo-family only, and `slotAdmitsBound`'s family slot is a role group's. A host
        signature's `family:date` is the date entry's exact slot directly (`typeSlotEntries`), as
        `family:text` is text's through its one member. trap_class names a non-role built-in by its
        name and tells a host-registered type by `preloaded()`. verify.rb check 29: a family with a
        non-role member is that one type, named for it, a family of several members holds role
        types only, and every catalog and kernel slot names a family, a pseudo-family or a
        container. `literalAdapts` is the rule. **One observable change:** the list it replaced
        omitted `time` (it predates the type), so a bare string literal into an exact `time` slot
        of a host function or a database definition was `42883` and is now read by time's input,
        as PostgreSQL coerces an unknown literal to the parameter type (`time_diff('03:04:05',
        '01:00:00')` over `time_sub` is `02:04:05`; malformed text `22007`); no built-in row
        reaches it (every built-in `time` slot is an operator's, or `date_part`'s beside four other
        overloads). Corpus: `ddl/create_function_jed.test` adds 3 records. Probes against the
        parent commit are byte-identical otherwise: the whole corpus extract (memory and file mode,
        with every query's EXPLAIN), every catalog row over typed columns, typed literals, bare
        literals, `NULL`, `$1` (parameter types read at resolve), mismatched unknowns and integer
        constants (7,748 calls), and host functions over every `family:` slot, overloaded,
        mixed and promoted. Rust and TypeScript follow; their `literal_adapts` lists omit `time`
        too.

        *6b built (TypeScript, 2026-12-11).* As Go's: `Preload.family` and the entry's `family` are
        gone, `typeSlotEntry` (host_type.ts, the former `familyEntryOf`) maps a non-role built-in's
        name to its entry, `slotMatches`, `slotParamType` and `catalogSlotOf` (executor.ts) read
        catalog slots and `slotCatalogName` (reserved_functions.ts) a reserved registration's, and
        every catalog-slot caller goes through them (the row and aggregate kernels' attach, the
        reserved functions' exact admission, polymorphic matching, variadic and fixed slots, host
        slot casts, host unification, `IS DISTINCT FROM`'s row, a slot's category);
        `LITERAL_FAMILIES` is the rule. The observable change is the same three records: TS already
        read a bare literal into a host function's `time` slot (its `literalFits` admitted every
        preloaded entry), so only a database definition's `time` slot moves. Probes against the
        parent commit: every catalog row's calls (8,796 statements, with each call's EXPLAIN
        VERBOSE) identical but for `uuidv7`'s entropy, host functions over every `family:` slot
        (891) identical, both in memory and file mode, the database files byte-identical; each
        statement's outcome equals Go's.

        *6b built (Rust, 2026-12-11; the last core).* As Go's: `scalarless_builtin_of_family` is
        `type_slot_entry` (host_type.rs: a non-role built-in by its name), `slot_matches`,
        `slot_param_type`, `catalog_slot_of` and `sig_catalog_slot` (resolve_agg.rs) read catalog
        slots and `slot_catalog_name` (reserved_functions.rs, the former `slot_family_name`) a
        reserved registration's; every catalog-slot caller goes through them (the row and aggregate
        kernels' attach, polymorphic matching, variadic and fixed slots, host slot casts, host
        unification, unknown-argument adoption, a slot's category); `arg_family`, `family_matches`,
        `family_param_type` and `family_members` serve the role groups and `numeric` only;
        `parse_host_slot` reads `family:<non-role>` as that entry's exact slot; `literal_adapts`
        and `literal_fits` follow the rule (a family slot reads no literal). Rust's `IS DISTINCT
        FROM` row reads the kernel's exact types, no family. The same three `time` records move.
        Two Rust-only fixes found on the way: `slot_catalog_name` read a generic registration's
        placeholder `arg_types` entry for an exact slot, so `concat_ws($1, …)` and `format($1, …)`
        typed `$1` `i64` (`42804` on a text value; `params/inference.test` adds 2 records); and an
        engine-kernel registration's arithmetic node over non-integer operands (a database
        function naming `time_sub`, `date_sub_interval`, `decimal_add`, …) took the integer
        kernel's arm and panicked, now the built-in dispatch. Probes against the parent commit:
        every catalog row's calls (8,796 statements) identical but for those two `$1` forms and
        `uuidv7`'s entropy, host functions over every `family:` slot (891) identical but for the
        three bare literals into a `time` slot, every arithmetic kernel named by a database
        function (222) equal to Go's, both in memory and file mode, the database files
        byte-identical. Resolve benchmarks (five alternating rounds against the parent commit):
        PlanBuiltinCalls, PlanOperators, CreateMemory and DatetimeCasts within the machine's noise.

        **6c. Host input with a typmod and with the session (A-2, C2).** Two optional registration
        fields on a host type, each in its class's lane form (host-types §2.1):
        - **A typmod-aware input** (A-2), PostgreSQL's `typinput(…, typmod)`: Go
          `WithTypmodInput(func(text string, typmod int32) ([]byte, error))` and
          `WithIntTypmodInput(func(string, int32) (int64, error))`, Rust `with_typmod_input` /
          `with_int_typmod_input`, TS `typmod.input?: (text, typmod) => …`. It reads text under a
          declared typmod — a typed or cast literal `H(3) '…'`, a cast of runtime text to `H(3)`,
          a store of text into an `H(3)` use, the record, array and range text readers under a
          typmod (`readUnderTypmod`) — in place of the input followed by `typmod_apply`; a value
          that is not text still takes `typmod_apply`. Registering it on a type with no typmod is
          `22023` *host type NAME: a typmod input needs a type modifier*. Its errors are the
          input's (`22P02` and the host error mapping, §2). It is pure, as the input is.
        - **A session-reading input** (C2): the input takes the kernel context (D4's
          `*HostContext`) and the type declares its input `stable`: Go `WithSessionInput(func(ctx
          *HostContext, text string) ([]byte, error))` (with the integer and typmod forms), Rust
          `with_session_input` (with the integer and typmod forms), TS `sessionInput: (ctx, text)
          => …` and `typmod.sessionInput`
          (built names; the context first).
          Through the context it may read the time zone, the casing table (`Collation`) and the
          transaction clock (`TransactionTime`), the reads `timestamptz`'s, `jsonpath`'s and
          `date`'s inputs make; an undeclared read stays `38004`. Each read is recorded: a literal
          whose read consulted the session leaves its plan uncacheable and non-immutable exactly as
          an offset-less `timestamptz` literal does (no plan-cache folding, `42P17` in an index
          expression or predicate and a generated column, the `nonimmutable` flags), and a
          literal that consulted nothing stays immutable; the I/O cast text → `H` is STABLE
          (host-types §5.1). The output stays pure: a host's own output takes no context (only a
          named codec's session output, `timestamptz_out`, renders in the zone, which makes
          `H` → text STABLE as it is for `timestamptz`). That session output is STABLE wherever
          it renders (a cast to text, `||`, `format`, an array, a record, json): a value of `H`
          is outside the plan-time fold domain as a `timestamptz` value is (planner.md §3.7), so a
          constant's render is never folded into a prepared statement's cached plan, and every
          render is `42P17` where an immutable expression is required (fixed 2026-12-11 in every
          core: the three cores had folded a constant's cast to text and `||`; corpus
          `types/host_codec_timestamp_jed.test`'s `# cost:` and two-zone records, unit tests
          `host_input_forms` for the prepared statement).
        - **Codecs offered.** §3.6 item 1's offer rule widens: a codec is offered when its class is
          host-claimable, its output is total over the class, and its typmod rules and session
          input are expressible by these fields. 6c offers `timestamp_io` (`precision`) and
          `timestamptz_io` (`precision`, zone input); `interval_io` waits for 6d's class, and
          `json_io` and `jsonpath_io` stay unoffered (their output is not total over `varbytes`).
        - **Volatility stays honest.** jed declares every cast, function and type input with its
          true volatility and never marks IMMUTABLE what reads the session so that it can be
          indexed. Where PostgreSQL does, and C2's stable inputs make a statement `42P17` that
          PostgreSQL accepts, the PostgreSQL object and its declared volatility are recorded here
          as a decision for the user, not copied. Known so far: `jsonpath_in` is IMMUTABLE in
          PostgreSQL (`pg_proc.dat` gives no `provolatile`), while jed's `jsonpath` input reads
          the session's casing table; a host input reading the casing table to parse a
          `jsonpath`-like text is STABLE in jed. `date_in`, `timestamp_in` and `timestamptz_in` are
          STABLE in both.
        - **Persistence and determinism.** No format change: a use already persists its typmod,
          and a host type's input is not on disk; changing either field is a host-version bump
          (host-types §9). The host owns its cross-core identity (host-types §10). CLAUDE.md §13:
          the zone, casing table and clock come from the session and the host-injected seams,
          never the process.
        - **Tests.** `layouts` extension types with a typmod input and with a session input
          (corpus capabilities `host.typmod_input`, `host.session_input`: literals under several
          `timezone` settings, `42P17` in an index expression, a plan re-read after `SET
          timezone`); `host_codec_jed.test` grows a `timestamptz_io` type; registration errors are
          per-core host-API tests; the web host-API docs and examples.

        *Built (Go)* (2026-12-11, no format change). The six registration forms are Go
        `WithTypmodInput` / `WithIntTypmodInput`, `WithSessionInput` / `WithIntSessionInput` (the
        constructor's input then nil) and `WithSessionTypmodInput` / `WithIntSessionTypmodInput`
        (a typmod input that reads the session), each checked against the class's lane at
        `RegisterType`, with host-types §2's `22023` errors. One reader serves every site:
        `readUnderTypmod` (the record and array readers) and the store, cast and literal paths read
        text under a declared typmod through the typmod input, and a runtime cast of text to `H(n)`
        is one `reHostTypmod` node over the text (charged two `operator_eval`, the I/O cast and the
        typmod call it replaces). The session input runs with a `HostContext` bound to the input
        (`hostReadsStable`; a disallowed read `38004`, the transaction clock `0A000` where no
        transaction runs) whose reads set the `inputZone`'s `consulted` flag, the flag an
        offset-less `timestamptz` literal sets: `noteInputZone` / `noteSessionZone` then make the
        plan uncacheable and `nonimmutable` unchanged, so no tracking was added beside it.
        `timestamptz`'s own literal path is unchanged (the design names no move onto the host
        form). The two codecs are offered through kernels.toml's `host` flag with a per-core
        `host_cores` gate (Go only until Rust and TypeScript port; the field goes when they do): a
        codec type takes the codec's precision typmod, and `timestamptz_io`'s zone input and
        session output, rendering in the zone wherever `timestamptz` does (`rendersInZone`).
        Decisions settled building it: the type's input is one STABLE function, as PostgreSQL's one
        `typinput` has one volatility, so a cast of runtime text to `H` is STABLE with or without a
        typmod when either form reads the session; the input's `Collation` is `C`; a `DEFAULT`
        literal of a session-reading type is read once at `CREATE TABLE` and a `CHECK` constraint's
        under each statement's session, as `timestamptz`'s are; a parameter bound as `H` takes
        `typmod_apply`, as PostgreSQL's does. Corpus (`host.typmod_input`, `host.session_input`):
        `types/host_typmod_input_jed.test` (`ticks`), `types/host_session_input_jed.test` (`zstamp`),
        and `types/host_codec_timestamp_jed.test` (`isots`, `isotstz`) — a file of its own rather
        than `host_codec_jed.test`'s growth, so that file keeps running in Rust and TypeScript until
        they offer the codecs. The `json_to_record` family's column-definition lists take no host
        type, so the JSON record readers are not reached. Go unit tests
        (`host_input_forms_test.go`) cover the registration errors and the context's seams. Probes
        against be4b0519c are byte-identical for the built-ins.

        *Built (ts)* (2026-12-11, no format change). The forms are registration fields rather than
        methods: `typmod.input` (`HostTypmodInput` / `HostIntTypmodInput`, `(text, typmod)`),
        a top-level `sessionInput` (`HostSessionInput` / `HostIntSessionInput`, `(ctx, text)`; the
        spec's `input` then optional) and `typmod.sessionInput` (`HostSessionTypmodInput` /
        `HostIntSessionTypmodInput`, `(ctx, text, typmod)`); both typmod forms on one type is
        `22023`. The design's `inputVolatility: "stable"` beside `input` was not taken: an optional
        discriminant leaves an absent one undiscriminated, so `input`'s parameters lost their
        contextual types (`noImplicitAny`). The sites mirror Go's: `readTypmodInput` for the store,
        the array and record readers, the composite-literal field, `DEFAULT` and the `UPDATE`
        literal (read at resolve for its error, stored as text); a runtime cast to `H(n)` is one
        `hostTypmod` node charged two `operator_eval`, folded only when the typmod input reads no
        session; the input's `HostContext` (`bindInput`) gets the zone copied in and reports its
        read back to the `InputZone`'s `consulted` flag. A codec type takes `timestamp_io`'s and
        `timestamptz_io`'s precision typmod from the `EngineCodec` (`hostTypmod`), and
        `timestamptz_io`'s zone input and output (`zoneOutput`) render in the zone in a cast, an
        array, a record and `to_json`. Unit tests: `tests/host_input_forms.test.ts`. Probes against
        99d9f42ec are byte-identical for the built-ins.

        *Built (rust)* (2026-12-11, no format change). The builders mirror Go's: `with_typmod_input`
        / `with_int_typmod_input`, `with_session_input` / `with_int_session_input` and
        `with_session_typmod_input` / `with_int_session_typmod_input` (the `Host*Input` closure
        types); a session input replaces the constructor's input, which is then never called (a Rust
        constructor takes no `None`). The input's `HostContext` (`for_input`) borrows the
        `InputZone`, reads its zone, records a read for the zone's `consulted` flag, and charges its
        meter or, without one, the zone's pending charges the store drains (`charge_host_applies`).
        The sites mirror Go's: `read_typmod_input` for the store, `coerce_string_to_array_under`,
        the record reader, `DEFAULT` (`host_const_default`) and the `UPDATE` literal
        (`typmod_input_use`, read at resolve and stored as text); a runtime cast to `H(n)` is one
        `RExpr::HostTypmod` over text charged two `operator_eval`. `timestamptz_io`'s zone output
        is the entry's `zone_output`: `scalar_to_text`, `render_zoned`, `row_json` and the array
        output cast render it in the zone, and `ResolvedType::renders_in_zone` makes its text cast
        STABLE. Unit tests: `tests/host_input_forms.rs`. Probes against 99d9f42ec are
        byte-identical for the built-ins. kernels.toml's `host_cores` gate is gone. Rust also
        dropped its own panic on a database aggregate whose transition or final function names a
        non-integer kernel: the call now binds the kernel's node over column references and
        evaluates it under the statement's session, as Go does (corpus
        `ddl/create_aggregate_kernel_functions_jed.test`).

        **6d. Host types of the `float32`, `float64`, `decimal`, `interval` and `jsonb` classes
        (C1, with A-3).** layout_classes.toml marks these classes `host = true`, and their codecs
        (`float32_io`, `float64_io`, `decimal_io`, `interval_io`, `jsonb_io`) and `time_io` are
        offered.
        - **Lane forms**, each the core's public value type: Go `float64` (a `float32` type's
          values round to `float32` on entry), `Decimal`, `Interval`, `JSONNode`; Rust `f32`/`f64`,
          `Decimal`, `Interval`, `JsonNode`; TS `number`, `Decimal`, `Interval`, `JsonNode`.
          Constructors per class (Go `NewHostFloatType`, `NewHostDecimalType`,
          `NewHostIntervalType`, `NewHostJSONBType`, input and output in the lane form; Rust
          `HostType::new_float`, …; TS `class: "float64"`, …), value builders and readers
          (`HostFloatValue` / `HostFloat()`, …), checked where a value enters as host-types §2.1's
          other classes are (`22000` for another class's form).
        - **Class behavior** is the class's, as for every host class: the value codec, the key
          image, equality and order (by value), hashing, memory and comparison charges, leaf
          regions and statistics are those of the built-in type of that class. GIN over a
          `jsonb`-class type is not offered (`jsonb`'s opclass strategies are the built-in's
          operator rows): `0A000`, a follow-on.
        - **Typmod.** A host type of these classes may register a typmod as any class does
          (host-types §2.5, the apply in the lane form); the class rule stays the integer and bytes
          lanes'. Naming `decimal_io` or `interval_io` brings the codec's typmod rules
          (`numeric(p,s)` packing and slot width, interval's qualifier and typmod input).
        - **A-3, a stored-range check** for integer classes: Go `WithStoredRange(func(int64) bool)`,
          Rust `with_stored_range`, TS `storedRange`; a decoded value outside it is `XX001`, which
          `time_io` names (0 … 24:00). Per-core byte-level unit tests (it is observable only on a
          corrupt file, CLAUDE.md §7).
        - **Format.** A host directory entry of these classes is `XX001` today (host-types §8):
          accepting them is a format change, `format_version` bumped with format.md, the goldens
          and every core. §9's `XX002` for a preloaded entry of a class no host could claim then
          covers no class.
        - **Tests.** A `layouts` type per class (`celsius` over `float64`, `money2` over `decimal`
          with a typmod, `span` over `interval`, `doc` over `jsonb`) in a corpus file: columns,
          keys, indexes, `ORDER BY`, casts, arrays, composite fields, `ANALYZE`, a reopened file
          and §9's verdicts; the web host-API docs and examples.

        *Built (Go)* (2026-12-11, format v83). layout_classes.toml marks the five classes `host`
        and kernels.toml the six codecs, each with a `host_cores = ["go"]` gate (as 6c's codecs;
        the field goes when Rust and TypeScript port), so their generated tables are unchanged. A
        value of these classes is a `ValHost` holding its class's built-in value beside its type —
        a float's bits (a `float32` class's binary32 bits, so a lane kernel reads them as `f32`'s)
        with the entry, or the interned type id with the `*Decimal`, `Interval` or `*JSONNode` —
        so it allocates nothing the built-in value does not; one accessor (`hostCarried`) gives
        the built-in value every byte rule reads: the codec, the key, comparison and `DISTINCT` /
        grouping keys, hashing, memory, spill, statistics (a `decimal` class interpolates within
        a histogram bucket as `decimal` does) and the plan memo. The host API is Go
        `NewHostFloatType(name, componentID, HostFloat64|HostFloat32, input, output)`,
        `NewHostDecimalType`, `NewHostIntervalType`, `NewHostJSONBType`, the builders
        `HostType.FloatValue` / `DecimalValue` / `IntervalValue` / `JSONBValue` and
        `HostFloatValue` / … by name, the readers `Value.HostFloat` / `HostDecimal` /
        `HostInterval` / `HostJSONB`, the typmods `WithFloatTypmod` / `WithDecimalTypmod` /
        `WithIntervalTypmod` / `WithJSONBTypmod` (a typmod registered in another lane's form is
        `22023` *a decimal class takes its typmod with WithDecimalTypmod*) and
        `WithStoredRange(func(int64) bool)` (`22023` on a class but an integer one, or beside a
        codec's own range). These classes take no session or typmod-aware input of a host's own
        and no class rule (`22023`), and no GiST opclass of their own (`0A000`, as the integer and
        bool classes): the float and interval classes take the scalar `=` opclass, a `decimal`
        class is `0A000` as `decimal` is. Decisions settled building it:
          - **No fixed-width slot for a `decimal`-class column** (*superseded by step 7f*, format
            v89: the directory now records `decimal_io`'s packing, so such a column takes the slot). A `numeric(p,s)` table column's
            2/4/8/16-byte slot (format v51) is not taken by a host type naming `decimal_io`: its
            column stores by the `decimal` class's variable-width codec. The bytes of a column
            must follow from its directory entry (class, width, class-rule pairs) and its typmod
            alone, so that a file opened without the host's registration still decodes
            (host-types §9's placeholder), while which typmod packing a host type uses is its
            host's choice (`decimal_io`'s, or its own). A slot would need the directory to record
            it — a follow-on, with a format change of its own. `decimal_io`'s typmod packing,
            `typmod_out` (`(p,s)`) and rounding apply unchanged.
          - **`interval_io`'s typmod is its precision.** A host type name takes no field
            qualifier (`DAY TO SECOND` is grammar of the `interval` keyword), so a type naming
            `interval_io` takes `lapse(p)` and the codec's typmod input reads text under it.
          - **A `jsonb`-class type in a JSON document** (`to_json`, a record's JSON) is a JSON
            string of its output, as every host value is (host-types §3), not an embedded document:
            it is not `jsonb`.
          - **`time_io`'s stored range is the codec's.** A host type naming `time_io` takes its
            0 … 24:00:00 range; `WithStoredRange` beside it is `22023`.
          - **A value built by name** (`HostFloatValue`) holds a binary64 until it is bound, then
            its class's form; a `decimal` built for a type is checked against the class's limits
            (`22003`) as it is bound.

        Corpus (`host.class_lanes`): `types/host_class_lanes_jed.test` (the `layouts` extension's
        `celsius` (its own float64 input and output), `kelvin` (`float32_io`), `money2`
        (`decimal_io`), `lapse` (`interval_io`; renamed from `span`, which the time golden's
        composite type takes), `doc` (`jsonb_io`) and `tod` (`time_io`): input, output, typmods,
        not the built-in type of the class (`42883`, `42846`), class equality and order, keys,
        B-tree and GiST indexes, `0A000` for a `jsonb`-class key or GIN index and a `decimal`-class
        GiST index, grouping, `DISTINCT`, `UPDATE`, arrays, composite fields, domains and
        `ANALYZE`'s estimates equal to the built-in's) and `storage/malformed_host_time_value_jed.test`
        (a Ruby-forged `tod` of 24:00:00.000001 is `XX001`). Goldens `host_class_lanes_table.jed`
        and `malformed_host_time_value.jed`. Go unit tests (`host_class_lanes_test.go`) cover the
        registration errors, the builders and readers, parameter binding and a host function's
        checked result. The simulation generator's `host_class_lanes` knob (off in every profile
        until Rust and TypeScript port) adds these columns in `main`. Probes against `92fc0bba1`
        are byte-identical for the built-ins (29 376 corpus records, 879 of them EXPLAIN; datetime,
        range and json files differ only in the version byte and the meta CRCs).

        *Built (TypeScript)* (2026-12-11, format v83). A value of these classes is a host value
        whose `carried` field holds its class's built-in value (`{kind: "f32" | "f64", value}`, a
        `Decimal`, an `Interval` or a `JsonNode`; a `float32` class's number rounded by
        `Math.fround`, so a lane kernel reads it as `f32`'s), and `carrierOf` gives it to every byte
        rule, as Go's `hostCarried`: the codec, the key, comparison, `DISTINCT` / grouping keys,
        hashing, memory, spill (tag 28), statistics and the plan memo, and the async transports
        (the wire datum's and the packed form's carried variant). The lane's comparison, key and
        decimal-typmod rules reach host_type.ts through registered hooks (value.ts, executor.ts,
        kernels.ts), so no import cycle forms. The host API is the registration's `class` field
        (`"float32"`, `"float64"`, `"decimal"`, `"interval"`, `"jsonb"`) with `input` / `output` over
        `number`, `Decimal`, `Interval` and `JsonNode` (`HostFloatTypeSpec` …), a `typmod: { in, out,
        apply }` whose `apply` takes the lane value, `storedRange: (v: bigint) => boolean` on an
        integer-class or codec registration, the builders `hostFloatValue` / `hostDecimalValue` /
        `hostIntervalValue` / `hostJsonbValue(typeName, v)` and the readers `hostFloat` /
        `hostDecimal` / `hostInterval` / `hostJsonb(v)` (`null` for another value), exported from
        the Node, browser-worker and internal entries; the registration errors are Go's. The
        `layouts` extension registers the six corpus types. Unit tests mirror Go's
        (`host_class_lanes.test.ts`, `host_class_lanes_golden.test.ts`: the golden written
        byte-identically and read back, `XX002` without the extension). Probes against
        `1defa1e84` (its `FORMAT_VERSION` set to 83) are identical for the built-ins: 25 825
        corpus records (751 EXPLAIN) in memory and on file, every file byte-identical but the two
        holding random `uuidv4` / `uuidv7` values, and the datetime, range, json, interval and
        array probe files identical in output and bytes, reopened included. Six simulation
        `ddl-churn` traces with the knob on replayed identically in Go and TypeScript.

        *Built (Rust)* (2026-12-11, format v83). The last core: the `host_cores` gates go from
        layout_classes.toml and kernels.toml (and gen_layout.rb's support for them), and the
        simulation's `host_class_lanes` knob is on in `ddl-churn` (40 seeds with it replay
        identically in Go and Rust, 16 in all three cores). A value of these classes is a
        `Value::Host` whose representation (`HostRepr`) holds its class's built-in value: `F32` /
        `F64` and `Interval` inline, a `decimal` or `jsonb` boxed (`Boxed(Box<Value>)`), so
        `Value` keeps its size and a carrier is borrowed (`HostValue::carried`, a `Cow`) without
        cloning a tree; `HostRepr`'s equality and hash are the carrier's, so `DISTINCT`, grouping
        and set operations need no change. The carrier reaches every byte rule as Go's
        `hostCarried` does: the codec (`encode_host`, `read_host_inline`, the spilled-payload
        path), the key (`key_in` through `encode_key_value`), comparison (`value_cmp`), the GIN
        element term, memory, spill (tag 28), statistics (a `decimal` class interpolates within a
        bucket) and the decimal comparison charge; the plan memo's `Debug` key renders it. On the
        storage read path the one added test is `HostTypeEntry::carries_class` (two field loads
        and a class match) before a carried read. The engine codecs bind the class I/O
        (`EngineCodec::host_class_input` / `host_class_output`, a `float32_io` value rounded by
        `as f32`), `decimal_io`'s typmod (`validate_decimal_typmod`, the `DECIMAL_TYPMOD` packing,
        `coerce_decimal`; more than two modifiers `42601`), `interval_io`'s precision (and its
        typmod input, `parse_interval_typmod`) and `time_io`'s precision with `adjust_time_typmod`.
        The host API, exported from the crate root with `Interval` and `JsonNode`, is
        `HostType::new_float(name, component_id, HostFloatClass::Float64 | Float32, input,
        output)`, `new_decimal`, `new_interval`, `new_jsonb`, the builders
        `HostTypeHandle::float_value` / `decimal_value` / `interval_value` / `jsonb_value` and
        `Value::host_float` / … by name, the readers `Value::as_host_float` / `as_host_decimal` /
        `as_host_interval` / `as_host_jsonb`, the typmods `with_float_typmod` /
        `with_decimal_typmod` / `with_interval_typmod` / `with_jsonb_typmod` (the wrong-lane
        message names the Rust method) and `with_stored_range`; the registration errors are Go's.
        Unit tests mirror Go's (`tests/host_class_lanes.rs`; `host_class_lanes_golden_write` /
        `_read` in `tests/fileformat_golden.rs`: the golden written byte-identically, read back
        through its keys and indexes, checked clean, `XX002` without the extension). Probes
        against `1defa1e84` (its `FORMAT_VERSION` set to 83) are identical for the built-ins: a
        fresh extract of every extension-free, non-resource corpus file (35 863 statements, 10 789
        of them EXPLAIN) in memory and on file differs only in random `uuidv4` / `uuidv7` values,
        its file byte-identical; the datetime, range, interval, time-zone, json and
        float/decimal/interval probe files are identical in output and bytes, reopened included.
        Five alternating runs (JSON, datetime, range, float/decimal/interval, planning and
        `CreateMemory` lanes) are all within ±2.1% of the base, none a loss above noise.
7. **Persistence** (§3.7 items 1–2, §3.4 item 7, §3.6 item 4): the format changes, each with its
   format bump. *Planned 2026-12-11* as the sub-steps below, in order, each alone and each a
   format version of its own, Go first, then Rust and TypeScript. §3.7 item 4 (generic host
   functions in a persisted expression, step 3a's `0A000`) joins them: it is the remaining
   persisted-dependency format change in this step. §3.7 item 3 needs nothing (D5).
   D12's definitions carry the kernel name and version. The following steps cover the
   **preloaded** tier's dependencies. Format v91 extends this to scalar bindings across
   tiers ([extensibility.md §8.0](extensibility.md)).

   **7a. Host functions in stored generated columns and domains** (§3.7 item 1; format v84).
   - **Admission.** A **stored** generated column may call a preloaded host function (directly,
     or through a host operator or cast) under the index rule extensibility.md §8.1 named for it:
     immutable (§2.3 step 4's existing `42P17` *generation expression is not immutable*) and with a
     component identity (`42P17` *host function f used in a column generation expression must
     declare a component identity*); a family, polymorphic or container signature stays `0A000`
     until 7b. A **virtual** column keeps PostgreSQL's `0A000` *generation expression uses
     user-defined function* (PostgreSQL's `check_virtual_generated_security` refuses an
     extension's functions too). A **domain check** takes the table `CHECK` rule
     (extensibility.md §7.1.2): a component identity (`42P17`), no volatility gate. A **domain
     default** takes the `DEFAULT` rule (§7.1.1): admitted, nothing recorded, resolved only by a
     write that applies it (already so). The narrowing `0A000`s retire.
   - **Recorded.** One dependency per distinct host signature (the v31 list, sorted as an index's),
     on the column and on each domain check.
   - **Verified** wherever the expression is resolved to be evaluated, before any mutation: a
     write computing the column (`INSERT`, an `UPDATE` assigning a column it reads, `MERGE`, an
     `ON CONFLICT` update) and every application of the domain (an assignment, a cast, a
     definition's domain parameter, `integrityCheck`). A component or version mismatch is `XX002`
     (*generated column g of table t depends on host function f whose registered component/version
     no longer matches the file; the column must be recomputed* / *check constraint c of domain d
     depends on …; the constraint must be re-added*); a missing function is resolution's `42883`.
     Reads never resolve either, so a stale column or check costs reads nothing.
   - **Re-collected** by a statement that recomputes or rechecks every row: `SET EXPRESSION` (the
     rebuild), `ADD COLUMN`, `ALTER COLUMN … TYPE` of the generated column; `ALTER DOMAIN … ADD
     CONSTRAINT` (with `NOT VALID`, recorded at admission) and `VALIDATE CONSTRAINT`. A stale
     domain check is rebuilt by `DROP CONSTRAINT` then `ADD CONSTRAINT` in one transaction.
   - **Format v84.** A generated column (flags bit7), in every column layout, gains `u8
     generated_flags` right after its expression text: bit0 `has_host_deps` (then the v31 list;
     `XX001` on a virtual column), bits 1–7 reserved. A domain entry's `check_flags` gains bit1
     `has_host_deps`, the v31 list after `check_expr`. Goldens: every golden with a generated
     column changes by that byte; new `hostfunc_generated_table.jed` (a stored generated column
     and a domain check over `geo_hash`).
   - **Tests.** Corpus `types/host_persisted_deps_jed.test` (capability `host.persisted_deps`,
     the layouts extension): stored columns over host functions, operators and casts (insert,
     update recompute, `ADD COLUMN` backfill, `SET EXPRESSION`, indexes and keys over them),
     the virtual `0A000`, domain checks (`23514`, casts, `NOT VALID`, `VALIDATE`) and domain
     defaults. Per-core unit tests (the corpus cannot reopen under another registry): the
     identity `42P17`s; reopen with the function missing or changed (writes `42883` / `XX002`
     before mutation, `SELECT` and `DELETE` unaffected), the two rebuilds, `integrityCheck`'s
     skip. Sim: a `host_persisted` knob (a stored generated column and a domain over layouts
     functions in `main`), on in `ddl-churn` since every core ported.
   - **Port** (Rust, TypeScript): the admission, verification and re-collection sites, v84, the
     golden, the corpus capability, the sim knob on in `ddl-churn`.
   - **Built in Go (2026-12-11).** As planned. `ALTER COLUMN … TYPE` of the generated column
     converts the stored values rather than recomputing them, so it is `XX002` while a recorded
     dependency is stale (no laundering of stale values) and re-records the new resolution's
     dependencies otherwise. `integrityCheck` reports a domain column whose check calls a missing or
     stale host function as a `missing_host_function` skip of the column.
   - **Built (TypeScript) (2026-12-11).** As Go. The dependencies ride `DefaultExpr.hostDeps`
     (a generated column's expression) and `DomainCheck.hostDeps`; `staleHostCall` is the shared
     verification walk of a table check, a generated column and a domain check, `staleHostDep` the
     retype's registry check. A table with no generated column or domain check pays nothing new; one
     with them pays one walk of each resolved expression per statement, not per row: Go's eight
     persisted-deps lanes (a scratch Node harness; TypeScript has no micro-bench harness), an
     `INSERT` lane and `CreateMemory` are within noise of `0e0468fef` over five alternating rounds
     (the one-row generated `UPDATE`, +7% in the first sweep, is ±1% over six isolated rounds), and
     ddl-churn seeds 1–40 with `host_persisted` on agree between Go and TypeScript. Probes against
     `0e0468fef`'s TypeScript core (format version set to 84) give identical results, and identical
     table and domain entries but for one `0x00` `generated_flags` byte after each generation text;
     a file without a generated column is byte-identical.
   - **Built (Rust) (2026-12-11; the last core).** As Go. The dependencies ride
     `DefaultExpr::host_deps` and `DomainCheck::host_deps`; `stale_host_call` is the shared
     verification walk of a table check, a generated column and a domain check
     (`compile_domain_check` verifies, `resolve_domain_check` does not, for the re-recording
     `validate_domain_check_rows`), `stale_host_dep` the retype's and the integrity check's registry
     check. The walk runs once per statement over each resolved generation expression and domain
     check plan, never per row; the persisted-deps lanes (Go's eight, a 200-row and a one-row
     `UPDATE`) and `CreateMemory` are within ±1% of `0e0468fef` over five alternating rounds.
     Probes against `0e0468fef`'s Rust core (format version set to 84), every layout of stored and
     virtual generated column and domain over DML, `SET EXPRESSION`, `ADD COLUMN`, `ALTER … TYPE`
     and `ALTER DOMAIN`, and the extension-free corpus, give identical results (but for unseeded
     `uuid` values); files differ only in the catalog-tree leaves holding table entries (one `0x00`
     `generated_flags` per generated column) and the meta pages' checksums, data pages identical;
     a file without a generated column is byte-identical. The sim's `host_persisted` knob is on in
     `ddl-churn` (seeds 1–16 agree across the three cores).

   **7b. Generic host functions in persisted expressions** (§3.7 item 4; format v85). A
   dependency names a family, polymorphic or container slot by its signature spelling
   (`family:integer`, `anyelement`, `anycompatiblearray`, an array of a host type): the v31 list's
   argument and result references take a second form, code `27 ‖ u16 len ‖ spelling`, sorted with
   the type names by spelling. Verification matches name and slots against the registration, so a
   generic host function may back an index, a `CHECK` and 7a's sites. Its bound types are the call's
   own, re-resolved from the stored text, so nothing else is stored. Unit tests per core, corpus
   records indexing a layouts generic function, golden `hostfunc_generic_index_table.jed`; port.
   - **Built in Go (2026-12-11).** As planned. The spellings are the canonical slot names the
     duplicate-signature check compares (`T[][]` is `T[]`, `int8range` is `i64range`, a one-member
     family its type's code-26 reference); a result rule spells `promoted`, `same_as_input` (argument
     1) or `same_as_input:N`, a pseudo-type or a container; a concrete slot or result of a generic
     function keeps code 26 (format.md v85). A registration matches a dependency by name and its
     slots' spellings, so the same name re-registered with other slots (`gen_hash(i64)` for
     `gen_hash(family:integer)`) is stale (`XX002`), as another version is. Corpus
     `types/host_persisted_generic_jed.test` under its own capability `host.persisted_generic_deps`
     (index keys, a partial and a `UNIQUE` index, table checks, stored generated columns, domain
     checks over the layouts generic functions); `types/host_signature_jed.test` drops its two
     `0A000` records, so Rust and TypeScript, which lack the capability, skip the new file and pass
     the old one until they port. Unit tests `host_generic_deps_test.go` (reopen matching, stale by
     version, component and slots, missing, the rebuilds, `integrityCheck`) and the golden's
     integrity skips. The sim's `host_persisted_generic` knob (off until Rust and TypeScript port).
   - **Built (TypeScript) (2026-12-11).** As Go. `HostFuncDep` gains `argSpellings` and
     `resultSpelling`; `depSpellings`, `depArgName` and `depSigMatches` (host_signature.ts) are Go's,
     and every dependency check — `hostDepMatches`, `staleHostDep`, `integrityCheck`'s
     `hostDepsMissing` — matches a registration by them. The golden is byte-identical to Go's v85
     bytes on write and reads back; unit tests `host_generic_deps.test.ts` mirror Go's, and the
     golden's integrity skips are listed.
     Bench (TypeScript harness, ×5 alternating against the prior tree): the generated-column, domain
     and index-key lanes and `createMemory` are within ±3.5%, noise.
   - **Built (Rust) (2026-12-11; the last core).** As Go. `HostFuncDep` gains `arg_spellings` and
     `result_spelling`; `GenericSig::dep_spellings`, `dep_arg_name` and `dep_sig_matches`
     (host_signature.rs) are Go's, and every dependency check — `host_dep_matches`, `stale_host_dep`
     (through `Registry::resolve_dep`), `integrity_check`'s — matches a registration by them. The
     golden is byte-identical to Go's v85 bytes on write and reads back; unit tests
     `tests/host_generic_deps.rs` mirror Go's, and the golden's integrity skips are listed. Bench
     (×5 alternating against the prior tree): the generated-column and index-key lanes and
     `create_memory` are within ±2.2%, noise. The sim's `host_persisted_generic` knob is on in
     `ddl-churn`.

   **7c. Opclass dependencies; integer- and `bool`-class GiST opclasses** (§3.4 item 7, first part;
   format v86). A host GiST opclass is a registration outside the reserved component, so by D5 an
   index over it records it: `HostGistOpclass` gains a component identity and a version (default
   the type's), and a GiST index keying a host opclass records `(type, opclass name, component,
   version)` per keyed column behind `index_flags` bit6 `has_opclass_deps`. A mismatch on reopen
   takes the index rule (reads skip the index, writes `XX002`, `REINDEX` re-records), where today
   a changed `union` or `consistent` leaves a stale tree. An integer- or `bool`-class host type may
   register a GiST opclass (the routines see the class's key bytes), lifting host-types §7's
   `0A000`; the type directory's `own_gist` bit becomes valid on those classes. Tests: per-core
   reopen tests, corpus over a layouts integer-class opclass, the `inet` golden's index bytes;
   port.
   - **Built in Go (2026-12-11).** As planned. The key bytes an integer- or `bool`-class opclass
     sees are the class's order-preserving key image (big-endian with the sign bit flipped; one byte
     `0`/`1`). The type directory already records `own_gist` in a type's layout, so a type that gains
     or loses an opclass is unavailable on reopen (host-types.md §9); the recorded list catches what
     the layout does not, another opclass name, component or version. The list is one entry per key
     column of a host type with its own opclass, in key order, written last in the index entry
     (format.md v86); a stale index is skipped by reads, refuses maintaining writes (`XX002`), is an
     `integrityCheck` `missing_host_type` skip, and is rebuilt and re-recorded by `REINDEX`. A host
     GiST query may be of a built-in right type (`band64 ~= i64`), which the gather had wrongly
     treated as NULL. The layouts extension gains `band64` (int64 class) with `band_ops` for its
     `~=` (in band `q`, `floor(v / 10) = q`). Corpus `types/host_int_gist_opclass_jed.test` under
     its own capability `host.int_gist_opclass`; `host_type_api_test.go`'s two `0A000`
     registrations now succeed; unit tests `host_opclass_deps_test.go` (reopen matching; stale by
     version, component and name; `REINDEX`; a `bool`-class opclass's key byte). The sim is unchanged:
     `host_inet`'s `inet_ops` indexes carry the list under faults.
   - **Built (TypeScript) (2026-12-11).** As Go. `HostGistOpclassSpec` gains `componentId?` and
     `version?`, `IndexDef.opclassDeps` is the list (`gistOpclassDeps` collects it at `CREATE INDEX`,
     an `EXCLUDE`'s backing index and `REINDEX`; `verifyOpclassDeps` checks it in `resolveIndex`, the
     GiST bound planner and `integrityCheck`), and `hostGistBody` hands an integer- or `bool`-class
     value's key bytes to `leafKey`. TypeScript had the same gather bug (a non-host query treated as
     NULL), fixed alike. `host_inet_table.jed` is byte-identical on write; unit tests
     `host_opclass_deps.test.ts` mirror Go's, and `host_types.test.ts`'s two `0A000` registrations
     now succeed (a `bool` type-directory entry with `own_gist` now decodes).
     Bench (×5 alternating): `inet_ops` select +0.9%, `inet` write −2.7%, `range_ops` select +0.3%,
     noise.
   - **Built (Rust) (2026-12-11; the last core).** As Go. `HostGistOpclass` gains `component_id`
     and `version`, `IndexDef::opclass_deps` is the list (`gist_opclass_deps` collects it at
     `CREATE INDEX`, an `EXCLUDE`'s backing index and `REINDEX`; `verify_opclass_deps` checks it in
     index resolution, the GiST bound planner and `integrity_check`), and `gist_entries` hands an
     integer- or `bool`-class value's key bytes (`encode_key_value`) to `leaf_key`. Rust had the same
     gather bug (a non-host query treated as NULL), fixed alike. `host_inet_table.jed` is
     byte-identical on write; unit tests `tests/host_opclass_deps.rs` mirror Go's, and
     `tests/host_types.rs`'s two `0A000` registrations now succeed. Probes against the prior tree
     (its version set to 86): identical results and plans; the files differ only in the catalog leaf
     holding a table whose `inet_ops` indexes now record their opclass, and the checksums over it.
     Bench (×5 alternating): `inet_ops` select 0.0%, `inet` write −2.0%, `range_ops` select −0.7%,
     noise. The sim's `host_int_gist` knob is on in `ddl-churn`.

   **7d. `EXCLUDE` with a host operator; `=` in a host GiST opclass** (§3.7 item 2, §3.4 item 7;
   format v87). An exclusion element over a column whose type has its own GiST opclass may name
   any operator the opclass lists that is its own commutator, as PostgreSQL requires (`42809`
   *operator is not commutative*; an operator outside the opclass `42809`, PostgreSQL's codes). A
   host opclass may list `=`: the type's equality (D8, not an overload), passed to `consistent`
   as any listed symbol, so `EXCLUDE (addr WITH =)` and `WHERE addr = q` take the opclass. Format:
   `excl_op` takes `2`, a host operator, followed by `u16 symbol ‖ symbol ‖` the right operand's
   type reference; the backing index records the operator's function as a v31 dependency (a stale
   one refuses writes). The exclusion probe is the GiST read's `consistent` descent with the
   always-recheck of the operator. Corpus over `inet` (`EXCLUDE USING gist (net inet_ops WITH
   &&)`, oracle-checkable), golden `host_exclude_table.jed`; port.
   - **Built in Go (2026-12-11).** As planned. An exclusion element takes the CREATE INDEX opclass
     name (`net inet_ops WITH &&`; another name `42704`). The operator resolves over (type, type) in
     PostgreSQL's order: none `42883` *operator does not exist*; not its own commutator `42809`
     *operator SYM(T,T) is not commutative*; not in the opclass `42809` *operator SYM(T,T) is not a
     member of operator family "name"*. Its function is recorded under the `CHECK` rule (a component
     identity, `42P17`; no volatility gate); the type's `=` records nothing. A host opclass lists `=`
     as `{Symbol: "=", Right: <the type>}` on a type with equality (else `42883` at registration),
     and a `col = q` conjunct then reads the index. Each write resolves the element's operator as
     `col SYM col` and compares its function with the recorded one (`XX002` while stale, refused
     before any mutation; `integrityCheck` skips the constraint and its backing index as
     `missing_host_function`; `REINDEX` of the backing index re-records it). The probe's candidates
     are rechecked in storage-key order, so the least confirmed one is the Detail's conflict. A whole
     GiST index may carry the v31 list only when it backs such an exclusion (format.md v87). `ALTER
     COLUMN … TYPE` of an element column re-resolves the element under the new type and re-records
     the backing index's functions; it also re-records the opclass list of any GiST index keying the
     column, which 7c had left stale. Corpus `query/host_inet_exclude.test` (oracle-comparable over
     `inet_ops`' `&&`) and `types/host_gist_exclude_jed.test` (the omitted opclass name, a host
     element beside a built-in one, `REINDEX`, `jed_constraints`, layouts' `band_ops` gaining
     band64's `=`), both under the capability `host.gist_exclude`; `query/host_inet_gist_jed.test`
     drops its `0A000` record. Unit tests `host_exclude_test.go` (a lossy Consistent rechecked, the
     registration and resolution errors, reopen stale by version, `REINDEX`, the retype) and the
     golden's write and read tests. The sim's `host_gist_exclude` knob (off until Rust and TypeScript
     port) adds `EXCLUDE USING gist (id WITH =, col WITH &&)` (or `=` over `band64`). The inet
     extension's `inet_ops` does not list `=` (PostgreSQL's does), unchanged.
   - **Built (TypeScript) (2026-12-11).** As Go. An `EXCLUDE` element parses an opclass name before
     `WITH`; `ExclusionElement` gains op `"host"` with `symbol` and `right` (`exclusionElementSymbol`
     renders every element's symbol), resolved in PostgreSQL's order by `hostExclusionOperator`;
     `exclusionHostDeps` records the function under the `CHECK` rule at `CREATE TABLE`, `ADD
     CONSTRAINT` and `REINDEX`. A write's `newExclusionCheck` resolves `col SYM col`, compares it with
     the recorded function (`XX002`) and rechecks the probe's candidates in storage-key order;
     `integrityCheck` builds its probes the same way. `registerGistOpclass` takes `{ symbol: "=",
     right: <the type> }` (`42883` on a type without equality), the GiST matcher takes `col = q`, and
     layouts' `band_ops` lists `=`. `ALTER COLUMN … TYPE` re-resolves the elements and refreshes GiST
     opclass lists (`retypeGistDefinitions`; TypeScript had 7c's gap too). `host_exclude_table.jed`
     is byte-identical on write and checks clean on read; unit tests `host_exclude.test.ts` mirror
     Go's. Probes and bench: 7e's TypeScript entry.
   - **Built (Rust) (2026-12-11; the last core).** As Go. `ExclusionOp` gains `Host { symbol, right }`
     and an exclusion element its parsed opclass name (`ExcludeElementDef`); `host_exclusion_op`
     resolves it in PostgreSQL's order and `exclusion_host_deps` records the function under the
     `CHECK` rule at `CREATE TABLE`, `ADD CONSTRAINT` and `REINDEX`. `new_exclusion_check` resolves
     `col SYM "right"` against the table plus a synthetic column, compares it with the recorded
     function (`XX002`) and rechecks the probe's candidates in storage-key order; `integrity_check`
     builds its probes the same way and, as Go's agreement check does, treats a stale recorded
     function of any index as `missing_host_function`. `register_gist_opclass` takes `=` over the
     type itself, `gist_host_match` takes `col = q`, layouts' `band_ops` lists `=`, and `ALTER
     COLUMN … TYPE` re-resolves the elements and refreshes GiST and GIN opclass lists
     (`retype_gist_definitions`; Rust had 7c's gap too). `host_exclude_table.jed` is byte-identical
     on write and checks clean on read; unit tests `tests/host_exclude.rs` mirror Go's. Probes and
     bench: 7e's Rust entry.

   **7e. Host GIN opclasses** (§3.4 item 7; format v88). `RegisterGinOpclass(type,
   HostGinOpclass{Name, ComponentID, Version, Operators, ExtractValue, ExtractQuery})`,
   PostgreSQL's support roles: `extract_value(body) → terms`, `extract_query(symbol, query) →
   (terms, mode)` with mode any, all or everything; jed sorts and deduplicates the terms (bytes)
   and always rechecks, so no `consistent` is needed (gin.md's posture). A GIN index over a
   non-array host type takes the type's opclass and records it as 7c does; a conjunct `col SYM q`
   with `q` a constant or parameter reads it; `array_ops` over a host element is unchanged. The
   `jsonb_ops` of a `jsonb`-class type stays `0A000` (its strategies are the built-in's operator
   rows). Tests: a layouts opclass in the corpus, per-core reopen tests, golden
   `host_gin_table.jed`, the sim `gin` knob growing a host column; port.
   - **Built in Go (2026-12-11).** As planned ([host-types.md §7.4](host-types.md)). The API:
     `RegisterGinOpclass(type, *HostGinOpclass{Name, Operators []HostGistOperator, ExtractValue,
     ExtractQuery, ComponentID, Version})`, `GinSearchMode` `GinSearchAny` / `GinSearchAll` /
     `GinSearchEverything`; the type must be of a bytes, integer or `bool` class (`0A000`), as for a
     GiST opclass, and each listed operator a registered host operator (`42883`). A term is framed as
     its first 128 bytes under the terminated escape, with no category byte; `any` with no terms
     matches no row, `all` with none and `everything` read every row. A strategy is the operator's
     position in the opclass (planner-internal). The opclass is recorded as 7c's dependency on the
     GIN index (format.md v88), and a stale one is skipped by reads, `XX002` for writes,
     `missing_host_type` for `integrityCheck`, until `REINDEX`. No GIN term statistics for such a
     column (the access class prices it). The layouts extension gains `wordset` (varbytes,
     comma-separated words) with `@>`, `&&` and `wordset_ops`. Corpus
     `types/host_gin_opclass_jed.test` under `host.gin_opclass`; unit tests `host_gin_test.go`
     (registration errors, a parameter query, the everything mode, a cut term, reopen stale and
     without the opclass, `REINDEX`) and the golden's write and read tests; the sim's `host_gin` knob
     (off until Rust and TypeScript port) adds `wordset` columns to main, GIN-indexed by the `gin`
     knob's path.
   - **Built (TypeScript) (2026-12-11).** As Go. `registerGinOpclass(typeName,
     HostGinOpclassSpec { name, operators?, extractValue, extractQuery, componentId?, version? })`,
     `extractQuery` returning `{ terms, mode }` with `GinSearchMode` `"any"` / `"all"` /
     `"everything"`; the type entry holds a `HostGinEntry`. A strategy is `host<i>`, the operator's
     position; `GinBound` and `GinArm` carry the opclass; `ginHostTerms` frames, sorts and
     deduplicates the terms; `opclassDepsCurrent` skips a stale index in every GIN planner path (one
     bound, OR arms, nested-loop inner). The corpus passes in memory and on disk;
     `host_gin_table.jed` is byte-identical on write and reads and checks clean under layouts (the
     integrity golden walk, which loads no layouts, skips its index as `missing_host_type`); unit
     tests `host_gin.test.ts` mirror Go's. Probes against the prior tree (its version set to 88):
     built-in exclusions (GiST and B-tree), GiST over `inet` and ranges, GIN over arrays and `jsonb`
     (multi-column, OR arms), writes, `REINDEX` and a reopen give identical results and plans and
     byte-identical files (v87 and v88 change only host exclusions and host GIN indexes). Bench (×5
     alternating, medians): range `EXCLUDE` insert +0.3%, GIN array insert −0.8%, GIN `@>` −1.7%, GiST
     `inet` select −0.6%, `CreateMemory` −1.4%, noise; an `inet_ops` `EXCLUDE` insert (new) costs
     half the range one.
   - **Built (Rust) (2026-12-11; the last core).** As Go. `EnvironmentBuilder::register_gin_opclass(
     type_name, HostGinOpclass { name, operators, extract_value, extract_query, component_id, version
     })`, `extract_query` returning `(Vec<Vec<u8>>, GinSearchMode)` with `GinSearchMode::Any` /
     `All` / `Everything`; the type entry holds a `HostGinEntry`. `GinOpclass` gains
     `Host(Arc<HostGinEntry>)` (no longer `Copy`) and `GinStrategy` `Host(i)`, the operator's
     position (access class `gin_equal`, never `any`); `gin_host_terms` frames, sorts and
     deduplicates the terms and `host_opclass_body` hands the routines a bytes-class body or an
     integer/`bool` key. `gist_opclass_deps` collects a GIN index's host opclasses too, and
     `opclass_deps_current` skips a stale index in every GIN planner path (one bound, OR arms,
     nested-loop inner). The corpus passes in memory and on disk; `host_gin_table.jed` is
     byte-identical on write and reads and checks clean under layouts; unit tests `tests/host_gin.rs`
     mirror Go's. Probes against the prior tree (its version set to 88): built-in exclusions (GiST
     and B-tree, `ADD CONSTRAINT`, a retype), GiST over `inet` and ranges, GIN over arrays and
     `jsonb` (multi-column, OR arms, a nested-loop inner), writes, `REINDEX`, `integrity_check` and a
     reopen give identical results and plans and byte-identical files (v87 and v88 change only host
     exclusions and host GIN indexes). Bench (×5 alternating, medians): range `EXCLUDE` insert
     −3.5%, GIN array insert +3.6% (both trees bimodal at the same two levels; seven more pairs
     alike), GIN `@>` −2.8%, GiST `inet` select −1.5%, `CreateMemory` −3.6%, noise; an `inet_ops`
     `EXCLUDE` insert (new) costs what the range one does. The sim's `host_gist_exclude` and
     `host_gin` knobs are on in `ddl-churn` (sweep 1..60 agrees across Go, Rust and TypeScript).

   **7f. A fixed-width slot for a `decimal`-class host column** (TODO.md's follow-on of 6d; format
   v89). The type directory records that a host type names `decimal_io`'s typmod packing (flags bit
   7), so its `numeric(p,s)`-shaped uses take the 2/4/8/16-byte slot and a file opened without the
   registration still decodes. Golden `host_class_lanes_table.jed` changes; port.
   - **Built in Go (2026-12-11).** As planned ([host-types.md §2.1, §8](host-types.md); format.md
     v89). Bit 7 (`decimal_typmod`) is set on exactly the entry of a `decimal`-class host type naming
     `decimal_io`; a type with a typmod of its own (`WithDecimalTypmod`) keeps the variable-width
     codec, and a registration that differs from the file in the bit is a changed layout (*… written
     with layout decimal with numeric(p,s) slots, but layout decimal is registered*). Bit 7 on another
     class or a preloaded entry, or a reference to a bit-7 type whose typmod is not a `numeric(p,s)`
     packing, is `XX001`. A table column (a column of a domain over such a use included) declared
     `(p,s)` takes the slot `numeric(p,s)` takes, by `decimal_io`'s width rule; a composite field, an
     array element and a use without a typmod do not, as for `numeric`. The values stay host values:
     every slot encoder reads the carried decimal (a host decimal value holds the `*Decimal` a
     `decimal` value does, so base-plus-offsets images and `storedSame` need no change), and the three
     slot decoders (a slot body, a base-plus-offsets value, an inline body) wrap the decimal in the
     column's type. Results, errors, plans and estimates are those of the `numeric(p,s)` column
     beside it; only the bytes and the `page_read` cost of a scan change. The golden gains
     `money2(8,2)` (indexed) and `money2(20,4)` columns; corpus `types/host_class_lanes_jed.test`
     gains a section whose scan cost matches a `numeric(p,s)` table's (2-, 4-, 8- and 16-byte slots
     and a negative scale); unit tests `host_decimal_slot_test.go` (the column class against
     `numeric(p,s)`'s, the flag and its `XX001`s, reopen with, without and under a changed
     registration). The sim's `host_class_lanes` knob already declares `money2(8,2)` columns, which
     now take the slot.
   - **Built (TypeScript) (2026-12-11).** As Go. `HostLayout` gains `decPack` (absent is false) and
     `HostTypeEntry.decPack` is set by registration from the codec (a type naming `decimal_io`, never
     a built-in's own entry) or from a placeholder's recorded flags; it is part of the layout an
     identity check and a placeholder key compare, and of the message name. `storeColType` gives a
     `decPack` host column with a packed typmod `numeric(p,s)`'s `fixedDec` beside its `host`, and
     `singleValueColType` keeps the host when it drops the slot. `writeFixedDecimal`, `forSlotValue`
     and `forSlotNum` read the carried decimal; `readInlineBody` and `paxForValue` (the
     `fixedDec` check now ahead of the host branch) wrap the slot's decimal through `slotDecimal`. The
     span compiler's `decCmp` atom and the decimal `SUM`/`AVG` fold already decline a host column, so
     a `money2(p,s)` predicate or aggregate takes the general path. The corpus passes in memory and
     on disk; `host_class_lanes_table.jed` is byte-identical on write and reads back; unit tests
     `host_decimal_slot.test.ts` mirror Go's (plus a `REINDEX` after reopen). Probes: `money2(p,s)`
     beside `numeric(p,s)` for (8,2), (20,4), (3,−2), (4,2), (12,3) and (30,2) over 3000 rows
     (scans, filters, B-tree and primary key, `ORDER BY`, `GROUP BY`, `DISTINCT`, joins, windows,
     `ANALYZE`/`EXPLAIN`, updates and deletes, a reopen under a 16 KiB `work_mem`, a domain, array and composite, a
     typmod `DEFAULT`, `ALTER … TYPE`, `REINDEX`, integrity, reopen without the registration) give
     the numeric twin's output in every row; against the prior tree (its version set to 89) the same
     probes differ only in a `money2(p,s)` scan's `page_read` cost and the file bytes v89 changes
     (a file whose `money2` uses take no slot differs only in the directory flag and its checksums).
     Bench (×5 alternating, medians, `numeric(12,2)` lanes): `SUM` +0.2%, `AVG` +0.3%, filter +2.2%,
     `GROUP BY` −1.8% (high-cardinality −2.2%, ordered −1.6%), top-N −2.9%, `CreateMemory` +1.3%,
     noise. A `money2(p,s)` `SUM` is `42883` as before (the type has no aggregate of its own).
   - **Built (Rust) (2026-12-11).** As Go. `HostLayout` gains `dec_pack` (set by registration from
     a codec whose typmod is `decimal`'s, never on a built-in's entry, or from a placeholder's
     recorded flags; `HostLayout::of_dir` and `dir_flags` read and write the descriptor's bits), so
     the identity check, a placeholder and the message name carry it. `store_col_type` gives a
     `dec_pack` host column with a packed typmod a `HostUse::slot` (`DecSlot { width, scale }`), and
     `ColType::value_type` (now a `Cow`) drops it. `encode_fixed_decimal` and `for_slot` read the
     carried decimal; `read_inline_body`'s decimal-class host arm reads the slot and wraps it
     (`host_class_value_of`); `fixed_value_width`, `is_spillable` and `for_eligible` answer the
     slot's. The probes found that an ordered B-tree walk past a range bound over a decimal-class
     host index (`WHERE v > … ORDER BY v LIMIT n`) failed `XX001` in Rust with or without the slot:
     `key_body_len` skipped a host key with no constant width as a bytea's; it now takes the class
     carrier's slot form, as Go's `colKeySlot` and TS's `keyTypeBodyLen` do, and the corpus slot
     section gains three such reads (one over a variable-width `money2` index). Unit tests
     `tests/host_decimal_slot.rs` (the column class against `numeric(p,s)`'s, reopen with, without
     and under a changed registration, `REINDEX`), `type_dir_dec_pack_flag` (the flag and its
     `XX001`s) and `host_decimal_slot_is_numerics` (the slot bytes). Probes: as TypeScript's, over
     4000 rows, plus windows, a typmod `DEFAULT`, `DESC` and unique indexes; every `money2(p,s)` row
     equals its `numeric(p,s)` twin. Against the prior tree (its version set to 89) the `numeric`
     probes and their file are identical, the `money2` ones differ only in a scan's `page_read` cost
     and the formerly failing reads, and a file of unmodified `money2` uses differs only in bit 7 and
     its checksums. Bench (alternating ×5, the `decimal_*` lanes and `create_memory`): within noise,
     −4.7 % to +3.6 % per lane with mixed signs; `create_memory` +0.2 %.

   **7g. Collatable host types** (§3.6 item 4). **Deferred (decided 2026-12-11**, §8 item 21, option
   (a)): nothing here is built until collation.md's nondeterministic collations and collation-aware
   `LIKE` land; the host property is designed with them then. No format change now.

## 8. Open questions

1. Whether a registration should be able to *replace* a built-in (PostgreSQL allows
   `CREATE OR REPLACE` of nothing built in; D1 forbids it) — recommended no.
2. Whether the web function reference, generated from catalog.toml, should also list an
   environment's host registrations (the CLI's `\df` equivalent).
3. Whether a host may claim the `float*`, `decimal` and `interval` layout classes before §3.6 item 1
   gives them registrable codecs (layout-classes §14 item 5 defers them). *Decided 2026-12-11
   (C1): yes, now, with `jsonb`* — a host type may claim the `float32`, `float64`, `decimal`,
   `interval` and `jsonb` classes and name their codecs, with host value forms in all three host
   APIs (§7 step 6c item 6, sub-step 6d; a format change).
4. Whether to take PostgreSQL's preferred types in more categories after D9 (`timestamptz` in `D`,
   and `decimal` rather than `f64` in `N`, keeping arg-coercion.md §6's stance), so `abs(NULL)` and
   `date_trunc('day', $1)` resolve instead of `42725`. A behavior change, decided on its own.
5. Whether a B-tree key bound takes a plan-time-constant *expression* as its source, evaluated once
   at scan open (PostgreSQL's runtime index keys), for every registrant. Today a bound source is a
   literal, a parameter, an outer or a sibling column, so `inet_col = $1::cidr` (the key compared
   to `inet($1)`), `dec_col = $1::i32` and `k = abs($1)` scan in full. Taking it moves built-in plans
   and costs too, so it is decided on its own, not as step 0's host-symmetry fix (§3.3 item 2).
6. How a host function names a **composite, enum or domain** type as a fixed slot (§3.1 item 2).
   Those types are database catalog objects, created by SQL, while a host function is registered
   on an environment before any database opens, so the name cannot be checked at registration
   (`42704`) the way a host or built-in type's is. The options are a slot bound by name when a
   call is resolved (an unknown name then fails at the call, and the same function means different
   types in different databases), a host-registered composite or enum type (a new kind of
   registration), or polymorphic slots only (`anyelement`, `anyenum`, as built in step 3a). A
   domain argument is its base type to every resolver today, so a domain slot also needs domain
   types to survive resolution. *Resolved 2026-12-09 by D12:* a SQL definition names the database
   type, and the kernel declares the shape it needs, checked at `CREATE` and on every `ALTER` of
   the type (built as D12a; a table's row type is one such type).
7. Whether a host hypothetical-set aggregate should see its **hypothetical row in sorted
   position** and the `WITHIN GROUP` sort direction (§3.4 item 4). As built, `HYPOTHETICAL` is
   PostgreSQL's declaration check only and the hypothetical row reaches the final as direct
   arguments, so a kernel computing a rank compares it against the sorted rows itself and must
   assume an ascending order (`layouts`' `hypo_rank` does). Results match PostgreSQL's for the
   built-in shapes. The options, each keeping memory bounded: the engine inserts the row into the
   sorted input and marks it on the context; a streaming accessor over the sorted group in the
   final; or the direct arguments made visible to the step. The direction would be a context
   read in each. Raised by the step 4 item 4 build (2026-12-09); not blocking.
8. Whether `CREATE CAST` must own one of its types strictly (step 5a). Cast ownership (D1) makes a
   cast between two of jed's types `42501`; a database cast between a **host** type and a built-in
   one (`CREATE CAST (ord32 AS i64)`) stays allowed, though the database owns neither type, as
   PostgreSQL's rule would refuse it. Options: keep it (a database extends what its environment
   offers; the host's own casts are already fixed per pair by `42710`), or refuse every cast whose
   types are not the database's own (enum, composite, domain, row type). Recommended: keep it, since
   the guarantee D1 protects — jed's own types resolve the same in every environment — holds
   either way.
9. **Whether §3.6 item 5 waits for step 6** (found building step 5b). Retiring a non-role
   `scalarType` member means taking away every job it does, and only its class-dispatched jobs
   (storage, keys, comparison) are step 5's. Each member is also (a) the **type token of the
   built-in catalog**: catalog.toml's `arg_families` and results, casts.toml and compare.toml name
   it, and a resolved built-in call carries its result and literal hints as a `scalarType`
   (`familyParamType`, the resolver's `*scalarType` context, `rExpr.result`), so `md5(bytea)`,
   `gen_random_uuid()` and `date + i32` reach their kernels through the member; (b) for the inline
   types (`date` … `jsonpath`), the **value kind** (`ValDate`, `ValJSONB`, …) every kernel arm
   switches on; and (c) for `uuid` and `bytea`, the `bytes(n)` and `varbytes` **class carriers**
   of a host column's use (`colType.Scalar`, `hostClassCarrier`), whose widths come from the
   member's layout row. (c) alone is step 5's job and does not shrink the enum; (a) is what step 6
   replaces when the catalog rows register through the registry and resolve by entry; (b) follows
   from (a). Options: run item 5 after step 6 (recommended: each member then retires in one move,
   once nothing names it as a token), or widen the resolver's hint and result type to a type entry
   now, ahead of step 6, and retire `uuid` and `bytea` first. *Resolved 2026-12-09: item 5 runs
   after step 6 (§7 step 6)* — an ordering choice with no observable consequence.
10. **What a component is for D1's order** (found building step 6a). D1 treats "a component" as
    a group of registrations: a host's extension, or its default component when the
    registrations carry no id. The only component identity the host API has is
    extensibility.md §7's. That identity names one function's *implementation*, for a persisted
    index's dependency, and a host gives each function its own (the corpus's layouts extension
    uses `layouts/<name>(<args>)`). Ranking by that identity puts every overload in a tier of its
    own. Two overloads of one extension then resolve by registration order instead of being
    ambiguous: `dflt(1)` over `dflt(i64)` and `dflt(i64, i64 DEFAULT 10)`, and `rung(a, a)` over
    two equally graded rungs, both now `42725`, would resolve
    (`types/host_call_notation_jed.test`, `types/host_cast_grading_jed.test`). Options:
    - (a) Rank by the existing identity and change those two corpus entries. This is simple, but
      an extension's own overloads lose PostgreSQL's ambiguity error.
    - (b) Rank by an extension-level identity: a new field of every registration, or a builder
      scope such as `b.Component("layouts", func(b) { … })`. The function's own identity stays
      per-implementation.
    - (c) Rank by the identity's prefix before `/`.

    *Decided 2026-12-09: (b)*, an extension-level identity, so an extension's own overloads stay
    ambiguous (`42725`) as in PostgreSQL, and the function's identity keeps its one job (index
    dependencies). An unscoped registration falls into the host's default component. *Built
    2026-12-10* as D1 item 7 describes. The form is the builder
    scope, `b.Component(name, func(b) error { … })`, chosen over a field on every registration: an
    extension names its component once rather than on each of its registrations, a registration
    cannot be left out of its extension's component by omission, and every core has the idiom (a
    Rust closure over `&mut EnvironmentBuilder`, a TypeScript callback). The `layouts` and `inet`
    test extensions each register under one component, so `dflt(1)` and `rung(a, a)` stay `42725`.
    Introspection shows no component: `jed_functions` and its kin list only a database's
    definitions, never the environment's preloaded registrations (introspection.md §5.6).
11. **How a class A resolver hook retires** (found building step 6b, open). Step 6b registered every
    dedicated resolver's names with a provisional hook (§7 step 6b) and found that none can retire
    yet, though steps 3a–3c state about two thirds of their functions: those steps built the
    signature language for *host* registrations, resolved by the host signature matcher, while a
    catalog row is registered by §5 item 4's internal call and resolved by the catalog path (family
    slots matched exactly, then the coercion pass), which has no polymorphic binding, call forms,
    `VARIADIC "any"`, typed kernels or prepare hooks. Options:
    - (a) **Resolve the catalog rows by the signature matcher now.** The reserved tier builds a
      signature entry from each converted row (`arg_families` as 3a's slots, `arg_names`,
      `arg_defaults` and `variadic` as 3b's, its result rule) and the host matcher resolves it in
      the reserved tier with the host registrations; the chosen entry binds the row's evaluation
      node through an internal per-row binder (§5 item 4's exception, extended). Each hook then
      retires name by name, provided the matcher reproduces every error, unknown-argument outcome
      and implicit-cast node its resolver gives, or the corpus moves. The binders are temporary:
      6c replaces them with named kernels.
    - (b) **Retire the class A hooks in 6c.** When the rows register through `RegisterFunction`
      naming kernels, they resolve by the host matcher anyway, so each name moves once, with its
      kernel, and 6b ends with the registry owning every call (as built).
    - (c) **Register each name as a host-style function with a callback kernel** — not
      recommended: every such call would pay the callback path per row, which D3 keeps built-ins
      off.

    *Resolved 2026-12-10: (b)* — the class A hooks retire in 6c, each name moving once with its
    kernel; an ordering choice with no observable consequence.

    Recommended: (b), since (a)'s binders and its parity work are what 6c does with kernels, and the
    class B hooks need §3.3 item 9 or the set-function capabilities first in either case. The
    maintainer decides; 6b stops here.
12. **What an aggregate row's kernel is** (found building step 6c item 1 (c); decided (a)). Item 1 names
    each catalog row's engine arm in kernels.toml, and item 3 registers the rows through
    `RegisterAggregate` naming those kernels, but neither this document nor the host aggregates'
    precedent says what an aggregate's kernel *is*. A host aggregate (extensibility.md §4.2.3,
    D12b's `CREATE AGGREGATE`) is PostgreSQL's shape: a SQL state type (`STYPE`), a transition
    function and an optional final function, each a scalar kernel or callback, and an initial
    state. jed's built-in aggregates are the engine's accumulators (`aggregatePlan` chooses one),
    whose states are mostly no SQL type: `avg` keeps a sum and a count, `sum(i64)` widens into a
    decimal, the statistical aggregates keep moments, `string_agg`, `array_agg` and the JSON
    aggregates a charged buffer of their inputs. PostgreSQL gives those the pseudo-type `internal`
    (`avg(int8)` is `int8_avg_accum` over `internal` with final `numeric_poly_avg`; `count(*)` is
    `int8inc` over `int8`, `min(int4)` `int4smaller` over `int4`), which jed's contract slots and
    `STYPE` do not have. The window and set-returning kinds raised no such question: a host window or
    set kernel is already one kernel for the whole function over state it keeps itself
    (`NewWindowKernel`, `NewSetKernel`), which is what the window rows' kernels are (item 1 (c)).
    Options, each keeping execution the engine's own accumulators (D3) and changing no observable:
    - (a) **One aggregate kernel per row, its state the engine's.** kernels.toml gains aggregate
      kernels (`aggregate = true`: argument and result slots, the row's facts, `aggregate_accumulate`
      per row; `integer_sum`, `any_count`, `float_var_pop`, `any_array_agg`, …), as the window rows
      have window kernels; binding gives the accumulator plan as a window kernel gives the window
      plan. The state is not part of the contract, as a window kernel's partition state is not.
      Item 3 then needs a registration that names one — `NewEngineKernelAggregate(name, args,
      result, kernel)`, and for SQL a jed spelling, since PostgreSQL's `CREATE AGGREGATE` always
      names `SFUNC` and `STYPE` (for example `CREATE AGGREGATE f(t) (KERNEL = 'integer_sum')`) —
      and a host could reuse a built-in aggregate only whole (`sum` over its `int64`-class `money`).
    - (b) **PostgreSQL's shape: transition and final kernels over a declared state.** Each row names
      a state type, a transition kernel, an optional final kernel and an initial state, as
      `CREATE AGGREGATE` does. Where the state is a SQL type (`count`, `bool_and`, `bool_or`,
      `every`, the `bit_*` aggregates, `min`, `max`) this is the host contract as it stands, and a
      host could name `count`'s step in its own aggregate. The rest need a new contract slot,
      PostgreSQL's `internal` (`{ polymorphic = "internal" }`, met by no registration's type, as
      PostgreSQL lets only C functions take it), and the binder recognises a (transition, final)
      pair as one accumulator. About twice the kernels, and a pseudo-type jed does not yet have.
    - (c) **(a) now, (b)'s split later where the state is a SQL type**, so the plain aggregates can
      be offered as steps when item 3 routes them through the public path.

    The hand-resolved aggregates that move with the aggregate rows (§7 step 6b, *Not hooked*: the
    ordered-set and hypothetical-set aggregates and `json[b]_object_agg[_unique]`) follow whichever
    is chosen; their host precedent (`NewHostOrderedSetAggregate`) is (b)'s shape too.
    Recommended: (a), since it is the shape the window and set kernels already have, binds each row
    as the engine binds it today, and keeps the contract to what a registration can observe; (b) is
    PostgreSQL's catalog shape and buys step reuse at the cost of an `internal` pseudo-type.

    *Decided 2026-12-10: (a).* An aggregate row names one aggregate kernel (`aggregate = true`)
    whose state the engine keeps outside the contract, as a window or set kernel's is; binding gives
    the accumulator plan. jed gains no `internal` pseudo-type. Item 3 adds
    `NewEngineKernelAggregate(name, args, result, kernel)` and the jed spelling
    `CREATE AGGREGATE f(t) (KERNEL = 'k')`, a host reusing a built-in aggregate whole. (c)'s
    step/final split for the aggregates whose state is a SQL type stays open as a later addition
    that breaks nothing. The hand-resolved aggregates follow the same shape.
    *Built 2026-12-10:* the 53 rows' 56 kernels and the
    hand-resolved aggregates' 15, as §7 step 6c item 1 (c) describes; `aggregatePlan` is gone.
    `NewEngineKernelAggregate` and its SQL spelling `CREATE AGGREGATE f(t) (KERNEL = 'k')` (format
    v82) are built, as §7 step 6c item 3 describes.
13. **An operator type mismatch's error** (found building step 6c item 3). jed's built-in operator
    resolution reports most operator type mismatches as `42804` (error-fields.md §10.2), on
    purpose, with 7 `oracle_overrides.toml` entries ledgering the divergence; the host signature
    matcher reports `42883` when no candidate matches, as PostgreSQL's operator lookup does. Routing
    the built-in operators through the matcher moves every such error. Options:
    - (a) **Take PostgreSQL's `42883`**: close the ledger entries and update the corpus entries,
      the error-position fixture's `# jed:` markers and error-fields.md §10.2. Both reject; only the
      error class changes.
    - (b) **Keep `42804`**: a reserved operator's no-match gives today's per-operator
      classification, which is ad hoc (a range set operation is already `42883`).
    - (c) **Register the operator rows for ids and introspection only**, keeping built-in operator
      resolution on the hand-written path.

    *Decided 2026-12-10: (a).* The built-in operators resolve through the matcher, and an operator
    with no candidate for its operand types is `42883` as in PostgreSQL; the `42804` divergence and
    its ledger entries are retired.
    *Built 2026-12-10 (all cores).* On today's hand-written operator paths, ahead of the matcher:
    every arithmetic, comparison, pattern-match and prefix-minus mismatch, and the forms built on
    comparison (`IN`, `BETWEEN`, `IS DISTINCT FROM`, `NULLIF`, a simple `CASE`, `IN` / row-valued
    subqueries, `JOIN … USING`), is `42883` "operator does not exist: L op R" with PostgreSQL's
    operator hint at the operator token (error-fields.md §10.2). 32 ledger entries closed; the 17
    left are the pairs PostgreSQL accepts through an implicit cast or answers with another code
    (`22P02`, `42725`), now recorded against jed's `42883`. A row comparison of unequal sizes stays
    `42804` (PostgreSQL's `42601`).
14. **The `promote` operator rows** (found building step 6c item 3). 32 operator rows take
    `arg_resolution = "promote"`: the operand pair is brought to its common type, and an integer
    literal takes its sibling's width (`i16col + 1` is `i16`, where PostgreSQL's is `int4`). No
    signature rule states "the operand pair's common type". Options:
    - (a) **A pair-promotion rule** in the signature language (a design addition).
    - (b) **Split per type pair as PostgreSQL does** (`int2 + int2`, `int2 + int4`, …, each with
      PostgreSQL's result type, `pg_operator.oprresult`), so an integer literal is `i32` as
      PostgreSQL types it and results, result types, overflow points and casts move to
      PostgreSQL's.
    - (c) **Keep these rows on the hand-written path.**

    *Decided 2026-12-10: (b).* The rows split per type pair with PostgreSQL's result types, and the
    sibling-width literal adaptation is gone for operators; every moved corpus row is
    oracle-checked. The other special adaptations (`timestamp + '1 day'` reading the literal as an
    interval, jsonb `-` as delete) are expressed as PostgreSQL resolves them, an unknown literal
    resolved against the candidate set.
    *Built 2026-12-10 (all cores).* The count was 30 `promote` rows, not 32: 26 operator rows and
    the 4 `generate_series` set-returning rows. The 26 operator rows are now `arg_resolution =
    "none"`, each registering per member type pair: over `integer` the comparisons `= <> < > <= >=`
    and `IS [NOT] DISTINCT FROM` (8 rows) and `+ - * / %` (5 rows) at 9 pairs each, and over
    `float` the same 13 rows at 4 pairs each (`%` over floats a jed extension PostgreSQL lacks;
    PostgreSQL's integer `%` is same-type only, reached through the free widening, so jed's mixed
    `%` pairs are observably the same). Arithmetic results are PostgreSQL's `oprresult`, the pair's
    higher-ranked type, so `i16 + i16` overflows at `i16` (`22003`). A mixed float pair runs at
    `f64` in one node, with no `f32 → f64` cast node (cost.md "Mixed-width floats"). Kernels stay
    one per family and width: the `int32_*` slots take classes `int16`/`int32` and the `int64_*`
    slots `int16`/`int32`/`int64`, bound at each pair's types, as PostgreSQL's `int24pl` is `int4`
    arithmetic on an `int2` argument; per-pair kernels would add 45 integer and 20 float kernels
    computing the same values. An operator's integer literal is `i32` if it fits, else `i64`, and a
    numeric literal beside a float is `f64` (an `f64` constant that is exactly an `f32` narrows
    beside an `f32` operand); an unknown operand assumes the other operand's type, and a parameter
    beside an integer literal takes the literal's type (types.md §6). `x = ANY(arr)` pairs a numeric
    literal `x` the same way. A float key is bounded by a value of the other width converted
    exactly. An arithmetic operator over only bare string literals or `NULL` is PostgreSQL's `42725`
    (error-fields.md §11.7). The 4 `generate_series` rows keep `promote`: they are a set-returning
    function typed by its `FROM` hook, not operators. 11 ledger entries closed (the out-of-range
    literal `22003`s, `real_col = 0.1` and its `ANY` twin, and one parameter-width entry). Corpus
    moves: `types/literals`, `expr/not_equal`, `between`, `in_list`, `is_distinct_from`,
    `params/binding` (a parameter beside `1` is `i32`), `query/scalar_foundations` (`6 * 7` is
    `i32`), `types/float_literal_adaptation`, the `types/float_mixed_width` costs and access paths,
    and new `expr/arithmetic` records, all oracle-checked. The context-free literal default (`SELECT
    1`, a bare `ARRAY[3]`) stayed `i64` until item 17.
15. **The `numeric` pseudo-family of the two-argument statistics aggregates** (found building step
    6c item 3). `covar_pop`, `covar_samp`, `corr` and the `regr_*` aggregates (11 rows) take a
    `numeric` pseudo-family (the integer, decimal and float members), which is no signature family.
    Options:
    - (a) **Split per member pair** (36 tuples each, 396 registrations).
    - (b) **A `family:numeric`** in the signature language.
    - (c) **`(f64, f64)` only, as PostgreSQL registers them**, integer and decimal arguments
      reaching it through their implicit casts (cast nodes may move `EXPLAIN` and cost).

    *Decided 2026-12-10: (c).* Each registers `(f64, f64)`; results stay PostgreSQL's, and any
    moved `EXPLAIN` or cost line is updated and oracle-checked.

    *Stopped before building (2026-12-10).* (c) rests on an implicit integer/decimal → `f64` cast,
    which PostgreSQL has and jed does not (arg-coercion.md §3: an integer or `decimal` reaches `f64` only
    explicitly; the implicit casts are integer widening, integer → `decimal`, `f32 → f64` and
    `bpchar ↔ text`). Registered `(f64, f64)` only, every integer and `decimal` call in the corpus
    (`aggregates/corr.test`, `covar_pop.test`, `covar_samp.test`, `regr_slope.test`: `corr(y, x)`
    over `i32`, `corr(dy, dx)` over `decimal`, the mixed pairs) becomes `42883`. Options:
    - (c1) **Make integer and `decimal` → `f64` implicit**, as PostgreSQL's `int4 → float8` and
      `numeric → float8` are — a wide change (every call site with an `f64` slot gains candidates,
      which may make some calls `42725` or pick other overloads), its own decision in arg-coercion.md.
    - (c2) **(a) or (b) after all**: keep today's results with a `family:numeric` slot or the 396
      per-pair registrations.
    - (c3) **(f64, f64) plus one engine rule** admitting an integer or `decimal` argument to these
      11 names only.

    Recommended: (b), a `family:numeric` signature family (the integer, decimal and float members,
    the kernel converting to `f64` itself, as today), now that host aggregates take family slots
    (§7 step 6c item 3) — no new implicit cast and no per-name rule; (c1) is worth deciding on its
    own merits later.

    *Superseded by item 19 (2026-12-10).* (c1) was decided there: integer and `decimal` → `f64`
    are implicit, so (c) stands with no extra rule. Until item 3's aggregate registrations are
    built, the 11 rows keep their `numeric` pseudo-family registration and resolve as `(f64, f64)`
    would: an integer or `decimal` argument takes a cast node to `f64` (same results; each corpus
    cost line rises by the per-row cast, `aggregates/corr.test` 20 → 32). Registering them
    `(f64, f64)` is then item 3's mechanical step.
16. **`f64 → f32` under assignment** (found after item 14). Item 14 made `f32col * 0.5` an `f64`
    (`float48mul`), so `UPDATE t SET f = f * 0.5` on an `f32` column became `42804`: jed kept
    `f64 → f32` explicit-only (a ledgered divergence), where PostgreSQL's `float84` is an
    assignment cast. Options:
    - (a) **Take PostgreSQL's assignment cast**: `f64 → f32` becomes `mode = "assignment"` in
      casts.toml (nearest binary32, the `22003` overflow and underflow traps unchanged); only
      storage contexts change, comparisons and arithmetic never narrow.
    - (b) **Keep it explicit-only**, and write `(f * 0.5)::f32`.

    *Decided 2026-12-10: (a).*
    *Built 2026-12-10 (all cores).* `f64 → f32` is an assignment cast (float.md §2, §6; types.md
    §5; grammar.md §24): an `f64` value stored into an `f32` column — `INSERT … VALUES` / `…
    SELECT`, `UPDATE`, `ON CONFLICT DO UPDATE`, `MERGE`, a `DEFAULT`, a generated column, a domain
    over `f32`, a composite field — rounds to the nearest binary32, `22003` beyond the range or
    on underflow, through the same store coercion as the integer narrowings (no cast node, no
    charge). An `f64[]` into an `f32[]` column stayed `42804` here, as an `i64[]` into an `i32[]`
    column did; item 17 made numeric arrays assign element by element, so both now store (`22003`
    per element out of range), as in PostgreSQL. The ledger entry for `UPDATE scalar_assignment SET r = d` is closed;
    `mutation/update_scalar_assignment.test` gains the moved and new records, oracle-checked. Not
    covered here: `int → f32`/`f64` and `decimal → f32`/`f64`, implicit casts in PostgreSQL, were
    made implicit by item 19.
17. **Integer literals everywhere** (found after item 14). Item 14 typed an operator's integer
    literal as PostgreSQL does, but a literal with no context (`SELECT 1`, `ARRAY[3]`, `VALUES (1)`,
    a `CASE` arm, an untyped function argument) kept jed's `i64` default and adapted to any integer
    context, so `ARRAY[3] @> ARRAY[1 + 2]` was `i64[] @> i32[]` (`42883`) and `SELECT 1` an `i64`.
    Options:
    - (a) **PostgreSQL's rule in every context**: a bare integer literal is `i32` if it fits, else
      `i64`, else `decimal`; a context widens it as PostgreSQL's implicit cast of the constant
      would, never narrows it outside an assignment. Host-visible: result column types change
      (`SELECT 1` reports `i32`; values still read as each core's 64-bit integer).
    - (b) **Keep the `i64` default** outside operators, and the recorded divergences.

    *Decided 2026-12-10: (a).*
    *Built 2026-12-10 (all cores).* The rule is types.md §6. In each core: the resolver types an
    integer literal `i32`/`i64` by value, taking only a wider integer or a float context; a digit
    run past `2^63` lexes as a `decimal` (grammar.md §4, no longer `42601`), a bare `2^63` is the
    `decimal` `9223372036854775808`, and the unary-minus fold reaches through nested minus and
    parentheses as PostgreSQL's `doNegate` does. Assignments narrow a constant when the statement is
    resolved (`INSERT … VALUES`, `UPDATE`, `MERGE`, an array subscript, an `i16` argument slot),
    `22003` if it does not fit. Arrays compare only over equal element types (`i32[] = i64[]` is
    `42883`, array.md §5, closing the integer-width exception) and numeric arrays assign element by
    element (`INSERT … SELECT ARRAY[1]` into an `i64[]` column stores). `@>`/`<@`/`&&` take no
    integer or decimal element hint, so both operand orders agree with PostgreSQL
    (array-functions.md §10.2). Argument coercion takes a literal's own type (arg-coercion.md §3;
    compare.toml's `integer_literal → i32` row is gone), a host function's literal retry admits a
    numeric constant's coercions, a `json`/`jsonb`/`jsonpath` argument fills its own host slot
    exactly, and a host operand beside an integer converts through its one implicit cast into the
    integer family (host-types.md §5.2). `generate_series(1, 3)` is `i32`. Planner effects: a
    same-type literal join now meets rule 3's hash join (`subquery/values_body`, `cte/search_cycle`,
    `query/derived_on_pushdown_explain` costs), and an `i64` key is bounded by an `i32[]` interval
    set (`query/composite_key_set` cost 2803 → 81). Ledger entries closed: the unary-minus pair, the
    to_char `125` int8-path block, the four `array_containment_literal_side` entries, the
    `array_element_compare` typed-width entry, the `types/array` `INSERT … SELECT` entry, and the
    recursive CTE `i32` anchor entry; the record column-definition leniency (composite.md §13) and
    the `common_type_literal` recursive entry were reworded. Open, not covered by the decision:
    (1) composite.md §13's interchangeable integer widths in a column-definition list, whose
    original reason is gone; (2) `INSERT … SELECT 100000 WHERE false` into an `i16` column stores
    nothing where PostgreSQL's planner raises `22003`, and a `DEFAULT 100000` on an `i16` column is
    `22003` at `CREATE` where PostgreSQL raises it at insert; (3) `5000000000::boolean` was `42804`
    where PostgreSQL says `42846` (closed by step 6c item 6, 6a: `42846`); (4) an integer literal beside
    an `f64` in a common-type site (`COALESCE`, `CASE`, `UNION`) stayed `42804`, the float island
    (closed by item 19: the common type is `f64`, as in PostgreSQL);
    (5) `to_hex` renders a negative `i32` at 64 bits (string-functions.md); (6) a range's element
    slot admits any integer width (`i64range @> 2` is TRUE), where PostgreSQL's `anyelement` needs
    the exact subtype and an `int4` constant is `42883`.
18. **An unknown operand beside a symbol with several operators** (found building step 6c item 3's
    operator cross-check). The hand-written operator dispatch types a bare `NULL` operand as its
    sibling's type (or, beside interval scaling and `time +`, as the one row it picks), and an
    arithmetic operator whose operands are all unknown with a `$N` among them as `i64`; the operator
    matcher is PostgreSQL's `oper_select_candidate` over the registered operators. They differ on
    24 calls, no other: `timestamp[tz] + NULL` (hand `42883`, matcher the `+ interval` operator, as
    PostgreSQL), `date - NULL` (hand `42883`, matcher `date - date`, as PostgreSQL), `date + NULL`
    and `time + NULL` (hand `42883` and success, matcher `42725` as PostgreSQL: the candidates span
    categories), `interval * NULL` and `interval / NULL` (hand success, matcher `42725`: jed has an
    `interval * i16`, `* i32`, `* i64` and `* decimal` and no preferred numeric type, where
    PostgreSQL has only `interval * float8` and answers NULL — the one corpus entry that moves,
    `expr/interval_scale.test`), and `NULL op $1`, `$1 op NULL`, `- $1` (hand the `i64` default,
    matcher `42725`, as PostgreSQL). Options:
    - (a) **Take the matcher's outcome** for all of them, and for `interval * NULL` change the corpus
      entry to `42725`, ledgered against PostgreSQL's NULL (jed registers no `interval * float8`).
    - (b) **Take the matcher's outcome except interval scaling**, which resolves an unknown factor as
      `i64` (or `decimal`) by a recorded jed rule, keeping the corpus entry.
    - (c) **Keep the hand-written outcomes** as engine rules ahead of the matcher (a bare `NULL`
      operand assumes its sibling's type first; the all-unknown `i64` default), which the matcher
      then never sees.

    Recommended: (b) — every other difference moves toward PostgreSQL, and an `interval * NULL`
    that stops working is a regression a user would notice.

    *Decided 2026-12-10: the matcher, with interval scaling following PostgreSQL's single
    `interval * float8` so no rule is needed.* Item 19 registered interval scaling at `(interval,
    f64)`, `(f64, interval)` and `(interval, f64)` only, so the matcher answers `interval * NULL`,
    `NULL * interval` and `interval / NULL` through the single candidate (NULL), as PostgreSQL and
    the hand-written path do; those three pins left the cross-check, 21 remain.
    *Built, all cores (2026-12-10):* the switch (§7 step 6c item 3) takes the matcher's outcome for all 21.
    No corpus record moved; `expr/unknown_operator_operand.test` records them, oracle-checked. One
    differs from PostgreSQL after all, which the list above got wrong: `time + NULL` (and
    `NULL + time`) returns a `time` NULL in PostgreSQL, whose last `oper_select_candidate` step
    assumes the unknown is a `time` and keeps the one candidate that accepts a `time` there through
    an implicit cast — `time + interval`, by its implicit `time → interval` cast. jed keeps that
    cast explicit (time.md §9), so no candidate accepts a `time` there and the call is `42725`,
    ledgered in `oracle_overrides.toml` with the cast divergence as its cause. (Making `time →
    interval` implicit, as PostgreSQL, would also need that last step in the matcher; neither is
    taken here.) Built (all cores).
19. **Integer and `decimal` into float** (found stopping item 15). jed's float was a strict island:
    an integer or `decimal` value reached `f32`/`f64` only by an explicit cast, a numeric literal
    adapting to a float operand being the one exception, where PostgreSQL's `int2`/`int4`/`int8`/
    `numeric` → `float4`/`float8` are implicit casts. Item 15's `(f64, f64)` statistics aggregates,
    item 17's open (4) and item 18's `interval * NULL` all rest on it. Options:
    - (a) **Implicit, as PostgreSQL**: the four sources → `f32`/`f64` become `mode = "implicit"`,
      with PostgreSQL's conversion (the nearest binary64 / binary32, a `decimal` rounded as
      `numeric_float8`, `22003` where PostgreSQL overflows), and everything implicit coercion
      reaches moves to PostgreSQL's behavior.
    - (b) **Keep strict, with a `family:numeric`** signature family for item 15 and the island
      ledgered as before.

    *Decided 2026-12-10: implicit, as PostgreSQL (a).* Interval scaling becomes PostgreSQL's single
    `interval * float8`, `float8 * interval` and `interval / float8` (the integer and `decimal`
    scaling operators removed), with PostgreSQL's results, rounding included.
    *Built 2026-12-10 (all cores).* casts.toml makes `i16`/`i32`/`i64`/`decimal` → `f64` implicit at
    coercion cost 4 and → `f32` at 5, above every other implicit row, so an integer still prefers a
    `decimal` overload (arg-coercion.md §6.3); compare.toml's literal-only float rows are gone and
    integer/`decimal` × float compare by `promote-to-float`. The resolver casts at resolve time, a
    `reCast` node charged one `operator_eval` that folds for a constant (cost.md, float.md §6):
    - a mixed comparison or arithmetic pair, `IS [NOT] DISTINCT FROM`, `NULLIF` and `BETWEEN`
      resolve to the float operator with the integer or `decimal` operand cast to `f64`, beside an
      `f32` too (PostgreSQL's `float84eq`, `float84pl`), so mixed arithmetic is `f64`; jed's float
      `%` (a jed extension) takes the same pair;
    - `CASE`, `COALESCE`, `GREATEST`/`LEAST` and `ARRAY[…]` take select_common_type's answer (an
      integer or `decimal` beside `f64` is `f64`, beside `f32` is `f32`); `UNION`/`INTERSECT`/
      `EXCEPT`, `VALUES` and a recursive CTE's columns convert inside their node, uncharged, as the
      integer widenings do; two array types unify element-wise the same way;
    - a function argument takes a float slot by its implicit cast (`sin(int_col)`, `power(f, i)`,
      both `width_bucket` forms, a host `g(f64)`), `x = ANY(array)` and `x IN (subquery)` convert the
      element side, and `INSERT … SELECT` stores an integer or `decimal` into a float column;
    - a row or record field pair compares through the same conversion at run time.
    Indexes: an integer or `decimal` constant beside an indexed float column folds to a float
    constant and bounds the index (`f64col = 5::i32`, `IN`, `= ANY(ARRAY[7, 8])`, `BETWEEN`), the
    bound the converted value so no matching row is dropped; an integer column beside a float has
    the cast on the column, so no integer index applies, as in PostgreSQL's plan. No optimization
    was added, so no NoREC relation. Interval scaling (interval.md §5): catalog.toml's new
    `arg_types` narrows the three rows to `(interval, f64)`, `(f64, interval)` and `(interval, f64)`,
    registered at those types only; the kernels `interval_mul`, `mul_d_interval` and `interval_div`
    port `interval_mul` / `interval_div` step for step in IEEE double (`TSROUND`, `rint` ties to
    even, the `(int32)` truncations, the 24 h carry), replacing the exact rational cascade and its
    factor digit caps; an integer, `decimal` or `f32` factor is cast to `f64`, and `INTERVAL '1 day'
    * NULL` resolves through the single candidate. A zero divisor is `22012`; a NaN factor, an
    infinite multiplier, a field beyond `i32`/`i64` and PostgreSQL's `-infinity` result are `22008`.
    The statistics aggregates keep their `numeric` pseudo-family registration (item 15) and resolve
    as `(f64, f64)` would: an integer or `decimal` argument takes a cast node to `f64` (same results;
    the twelve `aggregates/corr`, `covar_*` and `regr_*` corpus files' cost lines rise by the
    per-row cast). The operator matcher path (§7 step 6c item 3, off) casts an integer or `decimal`
    operand into its operator's float slot the same way, and the every-row cross-check agrees;
    its three interval pins are gone. Corpus: 16 records that were `42883`/`42804`/`42846` now
    return PostgreSQL's rows (`types/float`, `float_mixed_width`, `array_unify`,
    `expr/arg_coercion`, `array_compatible`, `greatest_least`, `mixed_numeric_args`,
    `width_bucket_array`, `cte/recursive_errors`), and `types/float_implicit_cast`,
    `expr/interval_scale_float` and `query/float_implicit_cast_index` are new, all oracle-checked
    (`query/float_implicit_cast_index_explain` is jed-owned EXPLAIN). Ledger: 15 island entries
    closed, the integer → `decimal` preference entries reworded, the two float foreign-key entries
    reworded (an integer or `decimal` → float FK stays `42804`: jed pairs FK columns only by an
    exact equality, constraints.md §6.7), and one entry added (an infinite multiplier is `22008`,
    jed having no infinite interval). Still different from PostgreSQL: `f64` is not a preferred
    type (scalars.toml), so an unknown beside several numeric candidates stays `42725`
    (`abs($1)`); an integer argument prefers a `decimal` overload (`sqrt(int_col)` is `decimal`,
    arg-coercion.md §6.3); float → integer and float → `decimal` stay explicit where PostgreSQL has
    assignment casts; and a row or record `decimal` field beyond the `f64` range compares as ±∞
    instead of raising `22003`.
20. **What the aggregate matcher changes beyond the decided moves** (found building step 6c item
    3's aggregate cross-check, §7). Over the reserved aggregate registrations, the matcher agrees
    with the catalog aggregate path except the decided moves (an unknown argument of a per-type
    aggregate is `42725`, as `abs($1)`; `bool_and(NULL)` takes its one registration; a numeric
    constant into a statistics aggregate is an `f64` constant, not a per-row cast) and three
    classes no decision covers:
    - **`count()`** is PostgreSQL's `42809` ("count(*) must be used to call a parameterless
      aggregate function", the host aggregates' rule), not today's `42883` "no aggregate function
      matches the given argument count".
    - **Host two-step:** a statistics aggregate over a host type whose implicit cast reaches an
      integer or `decimal` (`corr(i64_col, amt_col)`, `amt → i64`) is `42883` — one implicit cast
      to `(f64, f64)`, as the scalar `sin(amt_col)` is and as PostgreSQL's `can_coerce_type` is —
      where today it converts twice (`amt → i64` by the host cast into the `numeric`
      pseudo-family, then `→ f64`); and `string_agg(bpchar_col, dual_col)` (each argument one
      implicit cast to `text`) now resolves, where today it is `42883`. 722 calls.
    - **Host ambiguous:** a per-type aggregate over a host type with implicit casts to two of its
      types (`sum(twin_col)`, `twin → i32` and `twin → i64`) is `42725`, as `abs(twin_col)` is,
      not today's `42883` (the catalog converted only by the one cast reaching the row's family).
      33 calls; `TestHostOperandConversion` pins today's `42883`.
    Options:
    - (a) **Take the matcher's outcome for all three**, the host aggregates' and scalar functions'
      rules (and PostgreSQL's for `count()`): one resolution algorithm for every call; the corpus
      does not move; `TestHostOperandConversion` moves to `42725`; host-types.md §5.2's
      aggregate paragraph is reworded to the function rule.
    - (b) **Keep today's outcomes** with shims in the aggregate matcher: the `count()` message,
      a retry converting a host argument into a statistics slot's integer/`decimal` family, and
      the host coercion pass excluded from a per-type aggregate.
    - (c) (a) for `count()` (PostgreSQL's), (b) for the host classes.

    Recommended: (a). The host classes only reach hosts that register implicit casts to built-in
    types, and (a) is what a built-in registered as a host's would do (the goal of this doc);
    the shims of (b) would be a second aggregate-only coercion rule.

    *Decided 2026-12-10 (a), by the lead agent under the maintainer's standing brief; consistent
    with the abs rule and scalar host conversion.* *Built (all cores), 2026-12-10:* the aggregate switch
    (§7 step 6c item 3) — no corpus record moved; `aggregates/unknown_argument.test` adds
    `count()` `42809` and the unknown-argument outcomes, and host-types.md §5.2's aggregate
    paragraph states the function rule.
21. **What a collatable host type is, and whether to build it now** (§3.6 item 4, §7 step 7g; found
    planning step 7). *Decided 2026-12-11: (a), defer* — 7g waits for collation.md's
    nondeterministic collations and collation-aware `LIKE` and is designed with them; no format
    change now. The options are kept for the record. §3.6 item 4 proposes a `collatable` property of the `varbytes` class so a
    `citext`-like type gets its case-insensitivity from a collation (D8), and leaves open "whether
    jed's `LIKE` honors a collation's case rules". Planning step 7 found the premise does not hold
    today: every jed collation is **deterministic** (collation.md §6: equality is byte identity;
    nondeterministic collations are deferred, §14), and `LIKE` and the pattern operators run by
    byte semantics under any collation (collation.md §7). So a collation can reorder a host type's
    values but cannot make `'a' = 'A'`; that case-insensitivity is already expressible as a
    custom equality, order and key (layout-classes §4; the layouts extension's `icase`). Options:
    - (a) **Defer 7g** until collation.md's nondeterministic collations and collation-aware `LIKE`
      land, then design the host property with them (no format change now).
    - (b) **Build the ordering half now**: a `collatable` `varbytes`-class host type whose input
      guarantees UTF-8 takes `COLLATE`, a column collation and a collated key (its sort key as
      `text`'s), a format change (the directory entry's flag and the column's `has_collation` on a
      host type); equality stays byte identity, `LIKE` byte semantics.
    - (c) **Drop §3.6 item 4**: a host type that wants linguistic order converts to `text`.

    Recommended: (a). (b) is a format change that buys order only, and the property's real use —
    a case-insensitive text type — needs the nondeterministic collations it would have to be
    redesigned around. Not blocking: 7a–7f do not depend on it.
