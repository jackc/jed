# Host types, host casts, host operators and host GiST opclasses — design

> The contract for **extensibility.md §14 steps 4c, 5, 6 and 7**: a host application registers its
> own scalar **types** (§2), **casts** between them and other types (§5), **operators** over them
> (§6, the decided [extensibility.md §4.2.2](extensibility.md)), and a **GiST operator class** that
> lets jed's built-in GiST index accelerate those operators (§7). All of it is registered on the
> immutable `Environment` (Model B, [extensibility.md §7](extensibility.md)); none of it is SQL DDL.
> The worked example, built only on this surface, is PostgreSQL's `inet` and `cidr` (§11) — shipped
> with each core as an example extension and exercised by the corpus. This doc is the contract all
> three cores implement in lockstep (CLAUDE.md §2); the bytes are in
> [../fileformat/format.md](../fileformat/format.md) (`format_version` 68).
>
> Status: **built** in all three cores. Capabilities `host.types`, `host.operators`,
> `host.gist_opclass`, `host.named_gist_opclass`, `host.gist_predicates`. Corpus `suites/types/host_inet.test`, `suites/types/host_inet_jed.test`,
> `suites/query/host_inet_gist.test`, `suites/query/host_inet_gist_jed.test`, the `layouts`
> extension's `suites/types/host_layouts_jed.test` and `suites/types/host_named_gist_opclass_jed.test`.
> The `gist_host` NoREC relation compares containment through `inet_ops` with a full scan
> and probes `band64` before indexing, with `band_eq_ops`, and with both classes.

## 1. The decisions this slice takes

[extensibility.md §3.2](extensibility.md) describes a capability ladder a host type climbs
(Storable → Equatable → Ordered → Keyable → Indexed) with host-supplied `compare` and `key-encode`
methods. This slice collapses the middle rungs into one rule, which removes every host comparator
from the engine:

> **A host type claims a layout class ([layout-classes.md §3](layout-classes.md)), and its values
> compare by the class: two values are equal iff their bodies are equal, and one sorts before
> another iff its body is bytewise smaller.**

The class is `varbytes` unless the type declares another (§2.1): a value is then its canonical
body, a byte string of any length the host's text input produces. A type of class `int16`,
`int32` or `int64` holds an integer of that width, ordered numerically, and a type of class
`bytes(n)` exactly `n` bytes, ordered bytewise. Each of those orders is the order of the class's
stored body, so the rule above holds for every class a host may claim.

So every host type is Storable, Equatable, Ordered and Keyable at once, with no host `compare` or
key encoder, and the compare/key invariant of extensibility.md §3.2 holds by construction (the key
is the class's key image of the body, whose `memcmp` order is the body order). A host whose
type has a natural order designs its body so that bytes sort that way (an order-preserving prefix
followed by whatever else the value needs — §11 does this for `inet`). A host type with no
meaningful order still gets the byte order; its `ORDER BY` is then deterministic but arbitrary,
which is the cost of the simplification. That rule is the default, not the only one: a `varbytes`
type whose equality or order cannot be its bytes registers a custom key, and one with no equality
at all registers as not comparable (§2.3).

The other decisions:

- **Bytes are the class's.** On disk a host value follows its class for every byte rule (value
  codec, leaf regions, large values, key encoding, statistics): a `varbytes` value is a `bytea`, an
  `int64` value an `i64`, a `bytes(16)` value a `uuid`. Only its type's identity is new (§8).
- **Identity is persisted per file.** Each file's type directory records every type its catalog
  references, host-registered or preloaded, with its name, component id, version and class, and every
  persisted reference names its entry (§8, `format_version` 74; through v73 each use carried the
  identity inline). The entry exists exactly while a reference does, so it has no lifecycle of its
  own to manage.
- **One version.** A host type carries `component_id` and one `version`. A file whose recorded
  identity differs from the registration (or whose type is not registered) treats the type as
  unavailable (§9). The five-field tuple of extensibility.md §7 is not needed yet.
- **The type owner registers GiST classes** with one default and optional additional classes.
  Each class supplies `leaf_key`, `union` and `consistent` and has its own recorded identity.
  jed keeps its deterministic `penalty` and `picksplit` (§7).
- **Host operators are built as decided** in [extensibility.md §4.2.2](extensibility.md). `<<=` and
  `>>=`, which have no built-in meaning, are generic operators ([grammar.md §4](grammar.md), §6.1).

## 2. Registering a type

A host type has a name and two functions:

- **input** — text → body, or an error. It is the type's `typinput`: it validates and
  canonicalizes. A host error that is a jed error (one carrying a SQLSTATE) is raised as is; any
  other error is `22P02` *invalid input syntax for type NAME: "TEXT"*.
- **output** — body → text. It is the type's `typoutput`; it cannot fail.

and an identity:

- **`component_id`** — a non-empty string naming the implementation (`"jed.example/inet"`);
  required.
- **`version`** — a `u32`, default 0. Bump it when a change to the body format or its order would
  make stored values or index entries wrong.

Optionally, a **GiST opclass** (§7).

| | Go | Rust | TS |
|---|---|---|---|
| type | `NewHostType(name, componentID, input, output)` → `*HostType`; `.WithVersion(v)` | `HostType::new(name, component_id, input, output)`; `.with_version(v)` | `{ name, componentId, version?, input, output }` |
| input | `func(text string) ([]byte, error)` | `Fn(&str) -> Result<Vec<u8>>` | `(text: string) => Uint8Array` (throw to fail) |
| output | `func(body []byte) string` | `Fn(&[u8]) -> String` | `(body: Uint8Array) => string` |
| register | `EnvironmentBuilder.RegisterType(t)` | `EnvironmentBuilder::register_type(t)` | `EnvironmentBuilder.registerType(t)` |

**Registration errors** (raised by the register call):

| Case | SQLSTATE |
|---|---|
| The name is not a lowercase identifier (`[a-z_][a-z0-9_]*`, at most 63 bytes) | `42602` |
| The name is a built-in type name or alias (`int4`, `text`, `bool`, …), or `record` | `42710` |
| A host type of that name is already registered | `42710` |
| An empty `component_id` | `22023` |
| A type codec that does not exist (below) | `42883` |
| A type codec not offered to a host type (below) | `0A000` |
| A typmod input on a type with no typmod, or in the other lane's form (§2.5) | `22023` |
| A session input on a `bool` class, or in the other lane's form; no input at all (§5.1) | `22023` |
| A replacement input (typmod-aware or session-aware) beside a codec, or two sources of a typmod (below) | `22023` |

**A named type codec instead of the two functions** ([builtin-registration.md §3.6](builtin-registration.md) item 1). A host type may take
its input and output from one of jed's **type codecs**, the named engine kernels
(`spec/functions/kernels.toml` `[[codec]]`) every built-in scalar type registers with: Go
`NewHostCodecType(name, componentID, codec)`, listed by `EngineCodecs()`. Its layout class is the
codec's (`date_io`: `int32`) and its values that class's host form (§2.1), so it is stored, keyed and
ordered as the class is, with the codec's input, output and error texts; it is not the built-in type
whose codec it names (no function, operator or cast but the I/O casts of §5.1). The catalog offers a
codec to a host (`host = true`) only when a host may claim its class, its output is defined for
every value of the class, and its type modifier and session input are expressible by a host's own
fields (§2.5's typmod and typmod input, §5.1's session-reading input; builtin-registration.md §7
step 6c item 6c): `int16_io`, `int32_io`, `int64_io`, `bool_io`, `date_io`, `bytea_io`, `uuid_io`,
`timestamp_io` and `timestamptz_io` (*the last two built 2026-12-11 in every core*), and `float32_io`, `float64_io`, `decimal_io`, `interval_io`, `jsonb_io` and `time_io`
(*`format_version` 83, built 2026-12-11 in every core*; builtin-registration.md
§7 step 6c item 6d). A codec with a typmod supplies all three modifier routines (§2.5).
If the codec supplies none, a host may register its own for the codec's class. Decode with
the codec first, then apply the modifier with the usual explicit or assignment flag. Supplying
both sets of routines or replacing a codec's input is a registration error (`22023`).
A codec with a session input brings that too: a
type naming `timestamptz_io` reads an offset-less text in the session zone (a STABLE input, §5.1)
and renders in the session zone, as `timestamptz` does, so its cast to text is STABLE and its value
renders in the zone at any depth (an array, a record, json). That output is STABLE, as
`timestamptz_out` is: every render of the type (its cast to text, `||`, `format`, an array, a
record, json) is `42P17` where an immutable expression is required, and a value of it is outside
the plan-time fold domain as a `timestamptz` value is (planner.md §3.7), so a constant's render is
never folded into a cached plan but made when the statement runs, in its session's zone. The layouts extension's `isodate`
(`date_io`), `rawbytes` (`bytea_io`), `isots` (`timestamp_io`) and `isotstz` (`timestamptz_io`)
exercise it (§11.1; corpus `types/host_codec_jed.test`, `types/host_codec_timestamp_jed.test`).

**A stored range** (A-3, *built 2026-12-11 in every core*): an integer-class type may register Go
`WithStoredRange(func(v int64) bool)` (Rust `.with_stored_range(|v: i64| -> bool)`, TS `storedRange: (v: bigint) => boolean`), a pure
predicate every value its input and kernels produce satisfies; a value decoded from storage that it
rejects is `XX001` (a corrupt file), never a value. `time_io` brings its own (0 … 24:00:00), so
registering one beside it, or on a class other than an integer one, is `22023`.

Types are registered before the functions, casts and operators that name them; a host function's
argument or result type may then be the host type's name. A host type name is case-folded like any
identifier in SQL (`INET` is `inet`).

**Name resolution.** A host type is found by name wherever SQL names a type: a column, a composite
field, a domain's base, an array element (`inet[]`), `CAST(x AS inet)`, `x::inet`, a typed literal
`inet '…'`, and a column-definition list. Host types are looked up after the built-in types and
before the database's own types (composite, enum, domain), the way PostgreSQL finds `pg_catalog`
first. `CREATE TYPE` or `CREATE DOMAIN` of a registered host type's name is `42710`; `DROP TYPE` of
it is `2BP01` *cannot drop type inet because it is registered by the host* (with or without
`IF EXISTS`, PostgreSQL's answer for a system type), and `ALTER TYPE` / `DROP DOMAIN` of it are
`42809`. A type
modifier on a host type that registers no typmod (`inet(3)`, §2.5) is `0A000` *a type modifier is
not supported for type inet*, as on every built-in type that takes none (a recorded divergence from
PostgreSQL's `42601`, [layout-classes.md §13.1](layout-classes.md)). There
is no range over a host type.

### 2.1 The layout class

A type registered as above has class `varbytes`. A host may instead register a type of class
`int16`, `int32`, `int64`, `bool` or `bytes(n)` with `1 ≤ n ≤ 255`, or (`format_version` 83,
*built 2026-12-11 in every core*) `float32`, `float64`, `decimal`, `interval`
or `jsonb` ([layout-classes.md §14](layout-classes.md) items 5 and 6, §13.7 7d;
[builtin-registration.md §7](builtin-registration.md) step 6c item 6d; the classes a host may claim
are the `host = true` rows of [../types/layout_classes.toml](../types/layout_classes.toml)). The class
fixes the type's bytes (§8) and what its input, output and kernels see: a **lane value**
([layout-classes.md §6](layout-classes.md)), so host code never handles a byte order.

| Class | Lane value: Go | Rust | TS |
|---|---|---|---|
| `varbytes`, `bytes(n)` | `[]byte` | `Vec<u8>` / `&[u8]` | `Uint8Array` |
| `int16`, `int32`, `int64` | `int64` | `i64` | `bigint` |
| `bool` | `bool` | `bool` | `boolean` |
| `float32`, `float64` | `float64` (a `float32` type's values round to binary32 on entry) | `f64` (likewise) | `number` (likewise) |
| `decimal` | `Decimal` | `Decimal` | `Decimal` |
| `interval` | `Interval` | `Interval` | `Interval` |
| `jsonb` | `JSONNode` | `JsonNode` | `JsonNode` |

| | Go | Rust | TS |
|---|---|---|---|
| `bytes(n)` type | `NewHostBytesType(name, componentID, n, input, output)` | `HostType::new_bytes(name, component_id, n, input, output)` | `{ …, class: "bytes(n)" }` |
| integer type | `NewHostIntType(name, componentID, class, input, output)`, `class` one of `HostInt16`, `HostInt32`, `HostInt64` | `HostType::new_int(name, component_id, class, input, output)`, `class` one of `HostIntClass::{Int16, Int32, Int64}` | `{ …, class: "int16" \| "int32" \| "int64" }` |
| integer input | `func(text string) (int64, error)` | `Fn(&str) -> Result<i64>` | `(text: string) => bigint` |
| integer output | `func(v int64) string` | `Fn(i64) -> String` | `(v: bigint) => string` |
| bool type | `NewHostBoolType(name, componentID, input, output)` | `HostType::new_bool(name, component_id, input, output)` | `{ …, class: "bool" }` |
| bool input | `func(text string) (bool, error)` | `Fn(&str) -> Result<bool>` | `(text: string) => boolean` |
| bool output | `func(v bool) string` | `Fn(bool) -> String` | `(v: boolean) => string` |
| float type | `NewHostFloatType(name, componentID, class, input, output)`, `class` one of `HostFloat64`, `HostFloat32`; input `func(string) (float64, error)`, output `func(float64) string` | `HostType::new_float(name, component_id, class, input, output)`, `class` one of `HostFloatClass::{Float64, Float32}`; input `Fn(&str) -> Result<f64>`, output `Fn(f64) -> String` | `{ …, class: "float32" \| "float64", input, output }`, input `(text: string) => number`, output `(v: number) => string` |
| decimal, interval, jsonb type | `NewHostDecimalType` / `NewHostIntervalType` / `NewHostJSONBType(name, componentID, input, output)`, input `func(string) (Decimal, error)` (… `Interval`, `JSONNode`), output `func(Decimal) string` (…) | `HostType::new_decimal` / `new_interval` / `new_jsonb(name, component_id, input, output)`, input `Fn(&str) -> Result<Decimal>` (… `Interval`, `JsonNode`), output `Fn(&Decimal) -> String` (…) | `{ …, class: "decimal" \| "interval" \| "jsonb", input, output }`, input `(text: string) => Decimal` (… `Interval`, `JsonNode`), output `(v: Decimal) => string` (…) |
| values and readers | `t.FloatValue(f)`, `DecimalValue(d)`, `IntervalValue(iv)`, `JSONBValue(n)`, or `HostFloatValue(typeName, f)`, … by name; `v.HostFloat()`, `HostDecimal()`, `HostInterval()`, `HostJSONB()` | `t.handle()`'s `float_value(f)`, `decimal_value(d)`, `interval_value(iv)`, `jsonb_value(n)`, or `Value::host_float(type_name, f)`, … by name; `v.as_host_float()`, `as_host_decimal()`, `as_host_interval()`, `as_host_jsonb()` (`None` for any other value) | `hostFloatValue(typeName, v)`, `hostDecimalValue`, `hostIntervalValue`, `hostJsonbValue` by name; `hostFloat(v)`, `hostDecimal(v)`, `hostInterval(v)`, `hostJsonb(v)` (`null` for any other value) |

A `bytes(n)` type's input and output are those of a `varbytes` type. The TS `class` field is
optional and `"varbytes"` by default.

**Values the class cannot hold** are checked wherever a value enters the engine: the input's
result, a kernel's result, a cast function's result, and a bound parameter.

| Case | SQLSTATE |
|---|---|
| An integer outside the class's range (`int16`: −32768 … 32767; `int32`: −2³¹ … 2³¹−1) | `22003` *value out of range for type NAME* |
| A float beyond a `float32` class's range, or a decimal beyond the `decimal` class's limits | `22003`, the built-in class's error (*value out of range for type f32*, *value overflows numeric format*) |
| A `bytes(n)` value that is not exactly `n` bytes | `22000` *a value of host type NAME must be N bytes, not M* |
| A value built in another class's form: bytes or a boolean for an integer type, an integer or a boolean for a bytes type, bytes or an integer for a `bool` type, any other form for a float, decimal, interval or jsonb type | `22000` *a value of host type NAME must be built from an integer* / *… from bytes* / *… from a boolean* / *… from a float* (*a decimal*, *an interval*, *a jsonb value*), naming the type's own form |

**Registration errors**, beside §2's: a `bytes(n)` width outside 1 … 255 is `22023`; a `bool`
type with a type modifier (§2.5) is `22023` *host type NAME: a bool class takes no type modifier*;
in TS, a `class` that is not one of the forms above is `22023`.

The class registered here is the class of every use of the type, except a use declared with a typmod
of a type that registers a **class rule** (§2.5): that use stores in the class its typmod names, of
the same lane value as the registered class.

**A `bool` type is not `boolean`** ([layout-classes.md §13.7](layout-classes.md) 7d item 3). Its
class gives it what `boolean`'s bytes have — the one-byte body, false before true, the body as its
key, the fixed leaf slot, the elided primary-key column, the scalar `=` GiST opclass and
`EXCLUDE … WITH =` (§4), equality on stored bytes, the `bool` lane — but `WHERE`, `HAVING`, `ON`,
`CHECK`, `CASE WHEN`, `FILTER`, `AND`/`OR`/`NOT` and every other place that needs a boolean refuse
it with their existing `42804`; no registered cast applies there (§5.2, §12). Against `boolean` it
is any other host type (§2.2's last item).

**A float, decimal, interval or jsonb class type** (*built 2026-12-11, Go*) holds its class's
built-in value, and its class gives it everything that value's bytes give the built-in type of the
class: the value codec, the key image (a `jsonb` class is not keyable, `0A000`, as `jsonb` is not),
equality and order by value (`-0.0` = `0.0`, `NaN` greatest; `1.5` = `1.50`; interval's 30-day
months; json.md §5's order), hashing, memory and comparison charges, leaf regions and statistics
(a `decimal` class interpolates within a histogram bucket). The float classes and `interval` take
the scalar `=` GiST opclass; a `decimal` class GiST index is `0A000` as `decimal`'s is, and a GIN
index over a `jsonb` class is `0A000` (`jsonb_ops`'s strategies are the built-in's operator rows;
a follow-on). Such a type takes a typmod (§2.5) in its lane form (`WithFloatTypmod`,
`WithDecimalTypmod`, `WithIntervalTypmod`, `WithJSONBTypmod`; Rust `with_float_typmod`,
`with_decimal_typmod`, `with_interval_typmod`, `with_jsonb_typmod`; TS the registration's `typmod`, its
`apply` over the lane form), but no class rule, typmod input or
session input of its own, and no GiST opclass of its own (`22023`, `22023`, `22023`, `0A000`). A
type naming `decimal_io` or `interval_io` (§2) takes the codec's typmod: `numeric`'s `(p,s)` with
its rounding and `22003`, interval's precision `(p)` (a host type name takes no field qualifier).
A `decimal`-class column stores by the class's variable-width codec, except that a type naming
`decimal_io` — whose typmod is `numeric(p,s)`'s packing — takes `numeric(p,s)`'s fixed-width slot
(decimal.md §6a) for a table column declared `(p,s)` with `p ≤ 38`, by `numeric(p,s)`'s rule
(`format_version` 89, [builtin-registration.md §7](builtin-registration.md) step 7f). The type
directory records which packing a type uses (§8, `flags` bit 7), so a column's bytes still follow from
its directory entry and its typmod alone, and a file opened without the registration decodes them
(§9); a type with a typmod of its own (Go `WithDecimalTypmod`, Rust `with_decimal_typmod`, TS the
registration's `typmod`) keeps the variable-width codec. It is not the built-in type of its class
(§2.2's last item).

### 2.2 Preloaded types

Every environment starts with jed's **preloaded types**, entered by the engine through this
section's path before any host registration ([layout-classes.md §13.2](layout-classes.md)).
*Registered through `RegisterType` (built 2026-12-09;
[builtin-registration.md §3.6](builtin-registration.md) items 1–3):* `NewEnvironmentBuilder` calls
`registerBuiltins`, which registers each built-in type as a `HostType` built from its scalars.toml
row and naming its type codec (§2), the role types first (D6), under the reserved empty component
only that routine may use; each built-in's entry is one process-wide object with a constant id,
which every environment registers and none copies. Today
there are nineteen, interned in this order: **`uuid`**, class `bytes(16)`, whose input and output are
there are nineteen, entered in this order: **`uuid`**, class `bytes(16)`, whose input and output are
`uuid_in` and `uuid_out` ([types.md §14](types.md)); **`bytea`**, class `varbytes`, whose input
and output are `byteain` and `byteaout` ([types.md §13](types.md),
[layout-classes.md §13.7](layout-classes.md)); the integers **`i16`**, **`i32`** and **`i64`**,
classes `int16`, `int32` and `int64`, whose input and output are `int2in`/`int4in`/`int8in`
([types.md §5](types.md)) and `int2out`/`int4out`/`int8out` (7b of layout-classes.md §13.7); and
the temporal types **`date`**, class `int32`, and **`time`**, **`timestamp`** and
**`timestamptz`**, class `int64`, whose input and output are the existing literal parsing and
canonical rendering ([date.md](date.md) §2–§3, [time.md](time.md) §2–§3,
[timestamp.md](timestamp.md) §3–§4; 7c of layout-classes.md §13.7); **`boolean`**, class
`bool`, whose input and output are `boolin` (the literal forms, [grammar.md §36](grammar.md)) and
`boolout` (`t`, `f`; 7d of layout-classes.md §13.7); the floats **`f32`**, class `float32`,
and **`f64`**, class `float64`, whose input and output are `float4in`/`float8in` (the literal
spellings, [float.md](float.md) §4) and `float4out`/`float8out` (the shortest round trip,
[float.md](float.md) §9; 7f of layout-classes.md §13.7); and the string types **`text`** and
**`bpchar`**, both class `varbytes`, whose input and output are `textin`/`bpcharin` (valid UTF-8
without NUL, else `22021`, [types.md §11](types.md); `bpchar`'s padding is its length typmod's,
[bpchar.md](bpchar.md) §3) and `textout`/`bpcharout` (the text itself; 7g of layout-classes.md
§13.7); and **`decimal`**, class `decimal`, and **`interval`**, class `interval`, whose input and
output are `numeric_in`/`numeric_out` (the literal spellings with their `22P02` texts, and the value
at its display scale, [decimal.md](decimal.md) §6) and `interval_in`/`interval_out` (the PostgreSQL
input subset with its `22007`/`22008` texts, and `IntervalStyle = postgres`,
[interval.md](interval.md) §3–§4; 7h of layout-classes.md §13.7); and the json types **`json`**,
class `varbytes`, **`jsonb`**, class `jsonb`, and **`jsonpath`**, class `varbytes`, whose input and
output are `json_in`/`json_out` (well-formedness checked with its `22P02` and `54001` texts, the
text kept verbatim, [json.md](json.md) §4, §6.2–§6.4), `jsonb_in`/`jsonb_out` (the canonicalized
node tree with its `22P02`, `22P05` and `54001` texts, and its canonical rendering, json.md §2,
§6.2–§6.4) and `jsonpath_in`/`jsonpath_out` (the compiler with its `42601`, `22P02` and `0A000`
texts, and the canonical path text, [jsonpath.md](jsonpath.md) §2, §2.3, §8; 7j of
layout-classes.md §13.7). `json` and `jsonpath` are not
comparable (§2.3: their `equality` and `order` are `none`). Every preloaded type is storable, as
every host type is: the staged limitation 7j item 2 recorded for `jsonpath` went at format v75
([jsonpath.md](jsonpath.md) §1). With 7j every built-in scalar type is a preloaded type, so a host function may
declare any of them as a parameter or result type, the json types included: a column, cast or
expression of the type matches its slot, and a string literal adapts through the type's input, as
for any slot (§6.2; `json_size`, `jsonb_count` and `path_size` of §11.1). `varchar(n)` is `text` with a
length typmod ([types.md §15](types.md)), not a type of its own; `numeric(p,s)` is `decimal` with a
precision typmod, and an interval qualifier or precision is `interval`'s typmod. A preloaded type
is a jed
type, not host code: it is held to the corpus, pure and metered, and it differs from a
host-registered type in exactly these ways:

- **Its name is a built-in name**, its aliases included (`int`, `integer`, `bigint`, `smallint`,
  `int2`, `int4`, `int8`, `time without time zone`, `timestamp without time zone`, `timestamp with
  time zone`, `bool`, `real`, `float4`, `double precision`, `float`, `float8`, `varchar`,
  `character varying`, `string`, `char`, `character`, `numeric`, `dec`). Registering a host
  type of that name is `42710`, a host cast between it and another built-in type is `0A000`, and
  `CREATE TYPE`, `DROP TYPE` and `ALTER TYPE` of it answer as for any built-in type (§2's host-type
  answers do not apply).
- **It is persisted as a directory entry with the reserved empty component id** and version `1`,
  its class's code and its rules as flags, like a host type's (§8, [layout-classes.md](layout-classes.md)
  §13.8 item 3); a reference to it is code `26`, the entry's index and its typmod packed into an `i32`
  where it has one (`time(p)`, `timestamp(p)`, `timestamptz(p)`, `varchar(n)`, `char(n)`,
  `numeric(p,s)`, an interval qualifier or precision — [format.md](../fileformat/format.md) *Type
  reference*), and its collation where it carries one. Through v73 it had a stable type code of its
  own (`uuid` = `8`, `bytea` = `7`, `i16` = `1`, `i32` = `2`, `i64` = `3`, `date` = `16`, `time` =
  `24`, `timestamp` = `9`, `timestamptz` = `10`, `boolean` = `5`, `f32` = `13`, `f64` = `12`, `text`
  = `4`, `bpchar` = `23`, `decimal` = `6`, `interval` = `11`, `json` = `18`, `jsonb` = `19`, and `20`
  reserved for `jsonpath`) with a typmod slot per type. `decimal`'s entry
  carries its rule from typmod to stored width, the slot a `numeric(p,s)` table column takes
  ([decimal.md](decimal.md) §6a; 7h item 2 of layout-classes.md §13.7): the class stays `decimal` at
  every width.
- **It is available whenever the file's entry matches the running jed** (§9 applies to it as to a
  host type, layout-classes.md §13.8 item 7), and, like a host type, it is admitted on an attached
  database's table.
- **Its functions, operators and casts are catalog rows**, engine intrinsics bound to the type: the
  comparison operators are its class's; `bytea`'s binary-string functions and operators stay as
  they are; `bytea ⇄ uuid` stay jed's intrinsic casts beside the `text ⇄ uuid` and
  `text ⇄ bytea` I/O casts (§5.1); the integers keep their arithmetic, overflow trap,
  promotion, literal typing and every cast they take ([types.md §3–§6](types.md)); and the
  temporal types keep their calendar arithmetic, precision typmods ([types.md §16](types.md)),
  clock-relative literals and functions, time-zone rules ([timezones.md](timezones.md), including
  `timestamptz`'s session-zone rendering), casts and range types; and `boolean` keeps three-valued
  logic, the connectives, every cast it takes and every catalog row over it, and is the type every
  place that needs a boolean holds by role; and the floats keep their correctly-rounded arithmetic,
  strict casts, promotion tower with the integers and `decimal`, scan-order `SUM`/`AVG` fold,
  function sets and renderings ([float.md](float.md)), and their classes give what they gave:
  PostgreSQL's total order, `-0 = +0`, one NaN and the canonicalized key; and `text` and `bpchar`
  keep their collation (a comparison orders by the column's or expression's collation,
  [types.md §11](types.md), [collation.md](collation.md), the class's byte order only under `C`),
  `bpchar`'s trailing-space-stripping key and its padding and cutting length typmod
  ([bpchar.md](bpchar.md) §3–§4), the `varchar(n)` length check, `LIKE`, `ILIKE`, `SIMILAR TO`, the
  regular expressions, every string function and operator, the string-literal resolution rules
  ([functions.md §9.1](functions.md)) and every catalog row over them, and `text` is the type every
  untyped string literal, I/O cast (§5.1), `||`, `concat`, `format`, `to_char` and text rendering
  holds by role; and `decimal` keeps its exact arithmetic and PostgreSQL's result scales, rounding,
  the `numeric(p,s)` typmod (its packing, coercion and `22003`), the transcendentals, the promotion
  tower with the integers and the floats, every cast, `in_range`, `SUM`/`AVG` and the
  `decimal_work` charges ([decimal.md](decimal.md)), and `interval` its field qualifiers and
  precision typmod ([interval.md](interval.md) §6.1), arithmetic with the temporal types and the
  numbers, `justify_*`, `EXTRACT`/`date_part` and the span comparison (`'1 day'` equals
  `'24 hours'`), with every catalog row over either; their classes give what they gave: for
  `decimal` the order-preserving key, histogram interpolation and the 2-, 4- and 8-byte slots'
  base-plus-offset regions, for `interval` the 16-byte fixed slot, the 128-bit span key, top-k
  admission, the fixed-width key peel and the scalar `=` GiST opclass; and the json types keep
  their operators (`->`, `->>`, `#>`, `#>>`, `@>`, `<@`, `?`, `?|`, `?&`, `||`, `-`, `#-`, `@?`,
  `@@`), the json and SQL/JSON functions, constructors and aggregates, `JSON_TABLE` and the record
  functions, `to_json` and `to_jsonb` over every type, the jsonpath compiler and evaluator, every
  cast to and from them, the GIN `jsonb_ops` terms and jsonpath extraction ([gin.md](gin.md) §2)
  and every catalog row over the three families; their classes give what they gave: for `json` the
  inline-plain tag, the dictionary region, large values and the UTF-8 check on a lane result, for
  `jsonb` the node-tree codec and its nesting gate (`XX001`), the comparator of json.md §5, the
  authored key (still `0A000` as a key) and large values.
- **The host API keeps its native forms** (Go `ValUUID`, `UUIDValue` and `uuid.UUID`, `ValBytea`,
  `ByteaValue` and `[]byte`, `ValInt` and `IntValue`, `ValDate`, `ValTime`, `ValTimestamp`,
  `ValTimestamptz` and their constructors, `ValBool` and `BoolValue`, `ValFloat32`,
  `ValFloat64`, `Float32Value` and `Float64Value`, `ValText`, `ValBpchar`, `TextValue` and
  `string`, `ValDecimal`, `DecimalValue`, `ValInterval` and `IntervalValue`, and `ValJSON`,
  `ValJSONB`, `ValJSONPath`, `JSONValue`, `JSONBValue` and `JSONPathValue`; Rust's and
  TypeScript's `uuid`, `bytea`, integer, temporal, boolean, float, string, decimal, interval and
  json value forms): the API layer maps them to and from the type, and a preloaded value is never
  reported as a host value (`HostTypeName` is empty for it). Every preloaded value but a `uuid`'s
  and a `bytea`'s (an integer's, a temporal type's, a boolean's, a float's, a string type's, a
  decimal's, an interval's, a json type's) is never a host value inside the engine either: it
  keeps its inline form, and only the type-level machinery (the catalog binding, the registry's
  names) is the host path. Such a type's identity is its own, never its class's: `date` is not
  `i32`, `time`, `timestamp`, `timestamptz` and `i64` are four types of class `int64`, `f32` is not
  `f64`, `text`, `bpchar`, `bytea`, `json` and `jsonpath` are distinct types of class `varbytes`,
  `json` is never `jsonb`, and `decimal` is never `interval` nor an integer.
- **It is not a host type of its class.** A host type of the same class compared with it, stored
  into its column or referencing it is `42804` unless a registered cast reconciles them (§3, §5.2);
  a host integer-class type takes no part in the integers' promotion or literal rules, and a host
  float, decimal, interval or jsonb class type none in the floats' or `decimal`'s promotion tower,
  their arithmetic, or the temporal or JSON functions and operators (`42883` for an operator, a
  cast to the built-in `42846`, §5.1's I/O casts aside). A host `varbytes` type is not `json` or `jsonpath`: compared with either it is `42883`,
  as any comparison with a type that is not comparable is (§2.3), and stored into a `json` column
  it is `42804`. A host `varbytes` type is not `text` (nor `bpchar` or `bytea`): it is not
  collatable, compared with or stored into a `text` column it is `42804`, and it reaches `text` only
  through a cast (its explicit I/O cast, §5.1, or a registered one), whatever its category.

### 2.3 Equality, order and key

A type compares by its class (§1) unless it declares otherwise
([layout-classes.md §4, §5](layout-classes.md), step 4 of its §13). A `varbytes` type may
register as one of:

| Kind | Properties (`equality`, `order`, `key`) | Built-in precedent |
|---|---|---|
| **class** (the default) | `class`, `class`, `class` | `text`, `bytea` |
| **custom key** | `custom`, `custom`, `custom` | `bpchar` |
| **not comparable** | `none`, `none`, — | `json`, `jsonpath` |

| | Go | Rust | TS |
|---|---|---|---|
| custom key | `.WithKey(key)`, `key func(body []byte) []byte` | `.with_key(key)`, `Fn(&[u8]) -> Vec<u8>` | `{ …, key: (body: Uint8Array) => Uint8Array }` |
| not comparable | `.NotComparable()` | `.not_comparable()` | `{ …, comparable: false }` |

**A custom key** is a total function of the body; it cannot fail. Two values are equal iff their
keys are equal, and one sorts before another iff its key is bytewise smaller. jed derives every
equality, hash and order of the type from the key, so the invariant of
[layout-classes.md §5](layout-classes.md) holds by construction and the host writes no separate
`equal`, `hash` or `compare`. Wherever jed compares two values of the type — the comparison
operators, `IN`, `CASE`, `NULLIF`, `IS DISTINCT FROM`, `ORDER BY`, `MIN`/`MAX`, `DISTINCT`,
`GROUP BY`, the set operations, window partitions and orders, joins, an array or composite that
holds it — it compares keys. The type's B-tree key image (a primary key, `UNIQUE`, an ordered
index, a foreign key, `ON CONFLICT`, statistics) is the key under the `bytea` framing
(`bytea-terminated-escape`, [encoding.md §2.6](encoding.md)), so the host writes no key decoder
and none is needed: a key column is never read back from its key, since a `varbytes` key member is
not elided from the leaf. Values that are equal and differ in their bodies are distinct values:
each renders by `output` from its own body, and a group, a `DISTINCT` row or a set-operation row
shows one of its equal values, unspecified which (as for `decimal`'s `1.5` and `1.50`).

Nothing that reads a custom-key type's **stored bytes as its order** applies to it: the
stored-bytes predicates and span atoms of [layout-classes.md §13](layout-classes.md) step 0, and
the prover's and estimator's byte comparisons. The type takes the evaluated path a `bpchar` takes.
A GiST opclass the type registers (§7) is host code over bodies, as for any host type.

**A non-comparable type** answers wherever `json` answers, with the same code and message and its
own name ([json.md §5](json.md)): a comparison (`=`, `<`, …, `IN`, `CASE`, a quantified
comparison) is `42883`; `DISTINCT`, `GROUP BY`, a set operation other than `UNION ALL`, `ORDER BY`,
`MIN` and `MAX` are `42883` (*could not identify an equality operator for type NAME* or *… an
ordering operator …*); a `PRIMARY KEY`, `UNIQUE` or ordered index over it is `0A000`; a GIN index
over an array of it is `42883`. A composite or array that holds it is not comparable either, as
one holding `json` is not: comparing two is `42883` and none is a key. (As built, `ORDER BY`,
`GROUP BY` and `DISTINCT` over such a container still read its bytes, a gap shared with `json[]`
and listed in TODO.md.) `IS [NOT] NULL`, casts, functions and storage work as for any host
type.

**Registration errors** (beside §2's and §2.1's): a custom key or `not comparable` on a class
other than `varbytes`, or both on one type, is `22023`. The other combinations of
[layout-classes.md §4](layout-classes.md) (equality without order, a custom order over class
equality) have no built-in precedent and are follow-ons (§12).

**Cost.** A comparison, hash or key of a custom-key value charges what the class's would over the
same bodies (`varlen_compare` by body length, as for `bytea`, §10); the key call itself is host
code, not metered separately. A declared per-method cost rule ([extensibility.md §9](extensibility.md))
is a follow-on.

### 2.4 Category and preferred type

A type may declare PostgreSQL's **category** (`typcategory`) and whether it is the **preferred**
type of that category (`typispreferred`) ([layout-classes.md §13.4](layout-classes.md)):

| | Go | Rust | TS |
|---|---|---|---|
| category | `.WithCategory(c byte)` | `.with_category(c: char)` | `category?: string` (one character) |
| preferred | `.Preferred()` | `.preferred()` | `preferred?: boolean` |

The category is one printable ASCII character (`0x20`–`0x7E`), `U` (user-defined) by default; any
other value is `22023`. PostgreSQL reserves the upper-case letters for its own categories, and a
host may claim one to join it (`inet` and `cidr` are `I`, §11). A type is not preferred by default.
Several types of one category may be preferred, as in PostgreSQL. Each built-in type carries
PostgreSQL's category ([../types/scalars.toml](../types/scalars.toml): `text` is `S` and preferred,
`i16`–`i64`, `decimal`, `f32` and `f64` are `N`, `uuid`, `bytea` and the JSON types are `U`, …)
and its preferred flag, except that `f64` and `timestamptz` are not preferred (D9's divergence,
which keeps jed's resolution unchanged); a preloaded type takes its built-in's pair.

The pair is not recorded in the file (§8). It steers choosing among candidates for an unknown
argument (§6.2, [functions.md §9.1](functions.md)) and unifying types (§5.3), for built-in and host
types alike: D9's one algorithm ([builtin-registration.md](builtin-registration.md)).

### 2.5 Type modifiers

A type may take PostgreSQL's **type modifier** (typmod) — `bounded(3)`, as `varchar(3)` — by
registering three functions together ([layout-classes.md §13.5](layout-classes.md)):

- **`typmod_in`** — the modifiers → a typmod: a non-negative `i32`, or an error. By default,
  these are the integer constants written in parentheses after the name, passed in order
  as signed `i64`s. All types share the same list syntax ([grammar.md §6](grammar.md)).
  The list holds 1 through 32 arguments, so a type can describe several independent
  parameters and pack them into one stored modifier. A 33rd argument is `54000`. It is
  the host's to reject a count or value it does not take (as PostgreSQL's `varchar(-1)` is the
  type's own `22023`); its jed error is raised as is, any other error (a Go `error` that is not a
  jed error, a TS throw of a non-jed value; Rust's signature returns only jed errors) as `22023`
  *invalid type modifier for type NAME*, and a negative result is `22023` *typmod_in for type NAME returned a
  negative typmod*. It runs when the statement is resolved, so a constant's cast reports it even
  where no row is read.
- **`typmod_out`** — a typmod → the text that follows the name wherever jed names the type with
  its modifier (`(3)`). It cannot fail.
- **`typmod_apply`** — a value, a typmod and whether the context is explicit → the value coerced to
  the typmod, or an error. It takes and returns the value in its class's host form: the body for
  `varbytes` and `bytes(n)`, an `i64` for an integer class (§2.1). Its error is raised as a host
  function's is (§4); a result its class cannot hold is the class's error, as for a host function's
  result (`22003` outside an integer class's range, `22000` for a `bytes(n)` body of another width).

| | Go | Rust | TS |
|---|---|---|---|
| bytes classes | `.WithTypmod(in, out, apply)`, apply `func(body []byte, typmod int32, explicit bool) ([]byte, error)` | `.with_typmod(in, out, apply)`, apply `Fn(&[u8], i32, bool) -> Result<Vec<u8>>` | `typmod?: { in, out, apply }`, apply `(body: Uint8Array, typmod: number, explicit: boolean) => Uint8Array` |
| integer classes | `.WithIntTypmod(in, out, apply)`, apply `func(v int64, typmod int32, explicit bool) (int64, error)` | `.with_int_typmod(in, out, apply)`, apply `Fn(i64, i32, bool) -> Result<i64>` | the same `typmod` field, apply `(v: bigint, typmod: number, explicit: boolean) => bigint` |
| `typmod_in` / `typmod_out` | `func(mods []int64) (int32, error)` / `func(typmod int32) string` | `Fn(&[i64]) -> Result<i32>` / `Fn(i32) -> String` | `(mods: bigint[]) => number` (throw to fail) / `(typmod: number) => string` |

**Identifier modifiers** (`host.text_typmods`). A bytes-class type can opt into a text
reader in place of the integer reader. Go uses `WithTextTypmod(in, out, apply)` with
`in func([]string) (int32, error)`, Rust uses `with_text_typmod` with
`Fn(&[String]) -> Result<i32>`, and TypeScript uses `typmod.textIn(mods: string[]): number`
in place of `typmod.in`. The output and apply routines, class rules and stored non-negative
`i32` are unchanged. A codec without a modifier can supply the type's I/O as above.

In a declaration, cast or typed literal, each argument may then be a
bare identifier (folded as usual), a quoted identifier (case preserved), or an integer
with optional minus (canonical decimal text). A host modifier integer must fit a
signed 64-bit value. The token magnitude 2⁶³ is valid with a minus, and raises
`22003` without one before the host reader runs. String literals and expressions
fail with `42601`. The host validates the sequence, including the meaning of each
name. Preserve identifier quoting when rendering parsed SQL for later resolution.
A modifier identifier is never a column reference, including during a column rename. Built-ins
and integer readers still reject identifier arguments with `42601`. A type without a modifier
raises `0A000` and an unknown type raises `42704` at resolution.

**Class rule** ([layout-classes.md §13.7](layout-classes.md) 7i, `format_version` 73). A type with
a typmod may also register a pure function from a typmod to a layout class. A use declared with a
typmod — a column, composite field, array element or domain base written `H(3)` — then stores,
keys and indexes its values in `rule(3)`'s class (§8), and a use without one in the registered
class. Values keep the registered class's lane value, equality, order, hash, memory and compare
charges everywhere else, so nothing converts a value between uses.

| | Go | Rust | TS |
|---|---|---|---|
| registration | `.WithClassRule(rule)`, rule `func(typmod int32) HostClass` | `.with_class_rule(rule)`, rule `Fn(i32) -> HostClass` | `typmod.classOf?: (typmod: number) => string`, a `class` string of §2.1 |
| the class | `HostClassOfInt(HostInt16)`, `HostClassOfBytes(n)`, `HostClassVarbytes()`, `HostClassBool()` | `HostClass::{Int16, Int32, Int64, Bytes(n), Varbytes, Bool}` | `"int16"`, `"bytes(3)"`, `"varbytes"`, … |

A class rule on a type with no typmod, with a custom key or not comparable (§2.3), or with its own
GiST opclass (§7, whose registration comes after the type's) is `22023` at
registration: *host type NAME: a class rule needs a type modifier* / *… needs the class's own
equality, order and key* / *… a type with a class rule takes no GiST operator class*. The rule may
name only a class of the registered class's lane value: `int16`, `int32` or `int64` for an integer
type, `bytes(n)` (`1 ≤ n ≤ 255`) or `varbytes` for a bytes type. Any other result (`bool`, a float,
`bytes(0)`, no class) is `22023` *class rule for type NAME returned class C* where `typmod_in`'s
errors are raised, when the typmod is resolved. `typmod_apply`'s result is then checked against the
use's class, not the registered one: `22003` *value out of range for type NAME* outside an integer
class's range, `22000` *a value of host type NAME must be N bytes, not M* for a `bytes(n)` body of
another width.

A `bool`-class type takes no typmod (`22023` at registration, §2.1). The apply form must match the
type's class: the other one, or a typmod on a preloaded type, is
`22023` at registration in Go and Rust, whose two registration calls name the form. TS has one
`typmod.apply` and reads it by the class, so a function of the wrong form fails when called, with
the class's own error (`22000` *must be built from bytes* / *from an integer*). Go and TS also
reject a typmod missing one of its three functions; Rust's signatures make that impossible. All three must be pure (§10).

*Built 2026-12-11 in every core* ([builtin-registration.md
§7](builtin-registration.md) step 6c item 6, sub-step 6c, A-2): a type with a typmod may also
register a **typmod-aware input**, PostgreSQL's `typinput(text, typioparam, typmod)`, which reads
text under a declared typmod in place of the input followed by `typmod_apply` (Go `WithTypmodInput`
/ `WithIntTypmodInput`, Rust `with_typmod_input` / `with_int_typmod_input`, TS `typmod.input`; the
form must match the class's lane, as the apply's does). One registered on a type with no typmod is
`22023` *host type NAME: a typmod input needs a type modifier*. It is read wherever text meets a
declared typmod: a typed or cast literal `H(3) '…'`, a cast of runtime text to `H(3)` (one node,
charged two `operator_eval` per row, the I/O cast and the typmod call it replaces), a text value or
literal stored into an `H(3)` column, domain or array element (`INSERT`, `UPDATE`, `MERGE`, `ON
CONFLICT`, a `DEFAULT` literal), and the record and array text readers under a typmod; without a
typmod the plain input reads the text. A value that is not text (an `H` value, a parameter bound as
`H`, a generated column's result) still takes `typmod_apply`. It is pure unless registered in its
session-reading form (Go `WithSessionTypmodInput` / `WithIntSessionTypmodInput`, Rust
`with_session_typmod_input` / `with_int_session_typmod_input`, TS `typmod.sessionInput`), which makes the
type's input STABLE (§5.1). The `json_to_record` family's column-definition lists do not take host
types, so the JSON record readers do not reach it. Corpus: `types/host_typmod_input_jed.test`
(the layouts extension's `ticks`, §11.1).

**Where it applies**, as PostgreSQL applies a length coercion:

| Context | `explicit` |
|---|---|
| a value stored into a column, composite field, domain base or array element declared with a typmod (`INSERT`, `UPDATE`, `MERGE`, `ON CONFLICT`, a `DEFAULT`, a generated column) | false |
| `CAST(x AS H(3))`, `x::H(3)`, a typed literal `H(3) '…'` | true |
| a registered cast whose target is written with a typmod (§5.2; only an explicit cast names one) | true |
| `ALTER TABLE … ALTER COLUMN … TYPE H(3)` without `USING` | true for a host typmod. The assignment rule for character lengths ([alter.md §3.3](alter.md)) leaves host callbacks unchanged. |

An array value applies it to each non-NULL element; NULL is never passed. A cast that names the
typmod its operand already has (`x::H(3)` of a column declared `H(3)`, or of an `H(3)` cast) is not
applied again, as PostgreSQL skips a length coercion to the typmod an expression has. A store
calls it for every non-NULL value it writes to a declared typmod, whatever expression the value came
from — a compatibility pin ([spec-tiers.md](spec-tiers.md)): the store coerces a value, not an
expression, so `INSERT … SELECT` from an `H(3)` column into an `H(3)` column calls it again, where
PostgreSQL would not (the result is the same for an apply that is idempotent, as a length coercion
is). An `UPDATE` calls it only for the columns it sets. A `DEFAULT` is checked when it is applied,
not when the table is created, as PostgreSQL's `varchar(n) DEFAULT '…'` is; a stored generated column
is coerced as it is stored, a virtual one where it is read.

Comparison, unification, function matching and the I/O casts ignore the typmod, as in PostgreSQL;
a set-operation or `VALUES` column keeps a typmod its inputs agree on ([create-table-as.md
§2](create-table-as.md)), so `CREATE TABLE … AS` and a view's column take it. A function result
has none.

**Cost.** Each call charges one `operator_eval` — a cast's or typed literal's as its node's, a
store's at the store — so an untrusted statement cannot buy host work for free. That is one more
than a built-in store pays, whose length check is not an expression node. A cast over constants
folds at plan time ([planner.md §3.7](planner.md): it is host code under the §10 purity rule) and charges
nothing at run time.

**Rendering.** jed names the type `name` + `typmod_out` wherever it names a built-in type with its
modifier: `jed_columns.type`, `jed_type_fields.type`, a view's columns, and EXPLAIN, which renders
the explicit coercion as `cast(x as H(3))` (`cast(x as H(3)[])` over an array). The host API's
result column types carry no typmod, as for a built-in type. The integrity check
([integrity-check.md](integrity-check.md)) reports a stored value that `typmod_apply` with
`explicit` false would reject or change as a `typmod_violation`.

## 3. Values

A host value is the pair (type, body). In the host API:

| | Go | Rust | TS |
|---|---|---|---|
| kind | `ValHost` | `Value::Host` | `{ kind: "host", type, body }` |
| build | `HostValue(typeName, body)` | `Value::host(type_name, body)` | `hostValue(typeName, body)` |
| build from the type | `t.Value(body)` on the `*HostType` | `t.handle()` → `HostTypeHandle` (cheap to clone, `Send + Sync`); `h.value(body)` | — (`hostValue` takes no lock and the engine binds its result in place) |
| build an integer-class value | `HostIntValue(typeName, v)`; `t.IntValue(v)` | `Value::host_int(type_name, v)`; `h.int_value(v)` | `hostIntValue(typeName, v)` |
| read | `v.HostTypeName()`, `v.HostBody()`; `v.String()` is the output text | `host_type_name()`, `host_body()`; `Display` is the output text | `.type`, `.body`; `renderValue` is the output text |
| read an integer-class value | `v.HostInt()` → `(int64, bool)`; `HostBody()` is `nil` | `as_host_int()` → `Option<i64>`; `host_body()` is `None` | `.int` (a `bigint`); `.body` is absent |
| build a `bool`-class value | `HostBoolValue(typeName, v)`; `t.BoolValue(v)` | `Value::host_bool(type_name, v)`; `h.bool_value(v)` | `hostBoolValue(typeName, v)` |
| read a `bool`-class value | `v.HostBool()` → `(bool, bool)`; `HostInt()` answers false and `HostBody()` is `nil` | `as_host_bool()` → `Option<bool>`; `as_host_int()` and `host_body()` are `None` | `.bool` (a `boolean`); `.int` and `.body` are absent |

- **Building a value.** The by-name constructors resolve the name at each call (Go and Rust
  through a process-wide table under a lock). A kernel that returns many values builds them from
  the type instead, which resolves nothing per value ([layout-classes.md §11](layout-classes.md):
  the host call path has no name lookup or global lock per value). Both build the same value; the
  example extensions (§11) use the type form.
- **Output to the client.** A result value of a host type is a host value. Its text form (the CLI,
  `Value.String()`, `Scan` into a string) is the type's output.
- **Parameters.** A bind parameter in a host-type context accepts a host value of that type, or a
  text value, which the type's input parses (`22P02` on failure, as for any input). A value of any
  other type, another host type's included, is `42804` *cannot store a T value in NAME column c*,
  as a built-in column's mismatch is ([layout-classes.md §13.1](layout-classes.md)). An untyped `$N` whose only context is a host-type slot takes that type.
- **Kernel arguments and results.** A host function whose argument is a host type receives host
  values; a host function whose declared result is a host type returns one, built with the type's
  name. The checked-result rule ([extensibility.md §4.2](extensibility.md)) extends: a host value
  of another type, or any non-host value, is `22000`. The body a kernel returns is taken as
  canonical — jed does not run it back through the input.
- **Equality and order** compare bodies (§1): `=` `<>` `<` `<=` `>` `>=`, `IS [NOT] DISTINCT FROM`,
  `IN` (a list or a subquery), `BETWEEN`, `NULLIF`, `op ANY`/`op ALL` (an array or a subquery),
  `ORDER BY`, `MIN`/`MAX`, `DISTINCT`, `GROUP BY`, the set operations, joins and hash joins. Both
  sides must be the same host type, unless an implicit cast reconciles them (§5.2) — in every one of
  those comparison forms, not only the binary operators. Otherwise the comparison has no operator,
  `42883` *operator does not exist: NAME = T*, jed's cross-family rule for the built-in
  types ([types.md](types.md) §4; PostgreSQL says `42883`). A comparison of two host values charges as
  a comparison of the built-in type of its class does (§10): a `varbytes` one as `bytea`, an
  `int64` one as `i64`, a `bytes(16)` one as `uuid`. PostgreSQL's built-in `inet` order agrees with the bytes because §11
  designs the body that way.
- **Text in containers.** In an array (`array_out`) or composite (`record_out`) a host value is
  rendered by its output and quoted by the text rules, as an enum label is. `to_json`/`to_jsonb`
  render it as a JSON string of its output. `||` with text renders it by its output (PostgreSQL's
  `anynonarray || text`), as do `concat` and `format`.
- **`pg_typeof`**, `jed_columns.data_type`, `EXPLAIN` and error messages name the type by its name.
  A constant renders in `EXPLAIN` as its quoted output, as a built-in `uuid` or enum constant does.

## 4. Where a host type may be used

| Use | Allowed |
|---|---|
| table column, `NOT NULL`, `DEFAULT`, `CHECK`, generated column (stored or virtual; a host type is not a user-defined type for the virtual-column rule) | yes |
| `PRIMARY KEY`, `UNIQUE`, an ordered B-tree index, `FOREIGN KEY` between equal types | yes — keys are the class's key image of the body (a `varbytes` type's the `bytea` key, an `int64` type's the `i64` key, a `bytes(n)` type's the `n` bytes, unframed), and a comparison, `IN` list or join on the key seeks it as it seeks a key of the built-in type of its class ([indexes.md §5.1](indexes.md)), a primary key included. A foreign key between two different host types, or a host type and `bytea`, is `42804` (PostgreSQL accepts `inet` referencing `cidr` through `cidr`'s binary coercion; host types have none) |
| expression or partial index over a host-typed expression | yes, as for any keyable type |
| `USING gist` index | yes when the type registers a GiST opclass (§7); otherwise, for a column whose use's class (§8) has a constant key width (`int*`, `bool`, `bytes(n)`), the scalar `=` opclass as for the built-in type of its class ([gist.md §6](gist.md)); otherwise `42704` |
| `USING gin` (over a host type with its own GIN opclass) | yes (format v88, §7.4): the type's opclass; another type that is not an array has none, `42704` |
| `USING gin` (over `host[]`) | yes — `array_ops`, its element terms the class's keys, as for the built-in type of its class ([gin.md](gin.md)); a host GIN opclass is a follow-on |
| `EXCLUDE … WITH =` over a host-type column | yes for a type without a GiST opclass of its own and a use's class (§8) with a constant key width: the scalar `=` opclass, as for the built-in type of its class ([gist.md §7](gist.md)) |
| `EXCLUDE … WITH op` over a type with its own GiST opclass | yes (format v87, [builtin-registration.md](builtin-registration.md) §7 step 7d): any operator the opclass lists over (type, type) that is its own commutator, or the type's `=` when the opclass lists it (§7.2); the opclass name may be written (`net inet_ops WITH &&`). An operator with no (type, type) form is `42883`, one that is not its own commutator or not in the opclass `42809`, PostgreSQL's codes. Not over a type without one: a host operator there is `0A000` |
| array element (`inet[]`), composite field, domain base | yes |
| range subtype | no such type (`42704`) |
| attached database table | yes (`format_version` 74, [layout-classes.md](layout-classes.md) §13.8 item 8): each file's type directory resolves against the handle's one registry, so the type means the same in every file, and §9 applies per file. A composite, enum or domain column there stays `0A000` |

## 5. Casts

A cast's operand, and an operand of an operator symbol a host overloads, is first checked for a
host type. When it has none, the built-in resolution runs as if no host type were registered:
whatever the check collected (an aggregate, a window function, a `GROUPING` call) is dropped, so
a built-in statement's plan, `EXPLAIN` and cost never depend on which host types the environment
registers ([layout-classes.md §2](layout-classes.md); `types/host_env_aggregates_jed.test`).

When a cast to a built-in type falls through to built-in resolution,
remember the operand's type for later probes of the same node in this scope.
Nested casts otherwise repeat the same work at every ancestor. Rebuild
the actual expression each time to collect its dependencies, parameter
bindings and aggregates.

### 5.1 The I/O casts every host type has

| Cast | Context | Runs |
|---|---|---|
| `text`/`varchar`/`bpchar` → `H` | explicit | input |
| `H` → `text`/`varchar(n)`/`bpchar` | explicit | output (truncated to `n` by the varchar rule) |
| `H` → `H` | identity | nothing |
| an untyped string literal in an `H` context | implicit | input |

The I/O casts are **immutable** (the host's input and output must be pure, §10). As for every
cast to text in jed, `H → text` is explicit only ([types.md §5](types.md)). One level down,
`text[] → H[]` and `H[] → text[]` cast element-wise. Any other cast to or from `H` is `42846`
*cannot cast type X to H* / *… H to T*, as PostgreSQL, unless one is registered (§5.2) — the
answer for a built-in pair with no cast too (*built in Go 2026-12-11, Rust and TypeScript
following*; through then a cast to `H` was `42804` and one from `H` `0A000`).

*Decided 2026-12-11* ([builtin-registration.md §7](builtin-registration.md) step 6c item 6):
**C3** — every missing cast is `42846`, as PostgreSQL, in both directions and for the built-in
types alike (sub-step 6a, above). **C2** (*built 2026-12-11 in every core*) —
the I/O casts' purity rule relaxes for a type that registers a **session-reading input** (sub-step
6c; Go `WithSessionInput` / `WithIntSessionInput`, the constructor's input then nil, Rust
`with_session_input` / `with_int_session_input`, the constructor's input then never called, TS
`sessionInput` with `input` left out, and the typmod forms of §2.5, TS `typmod.sessionInput`; not
on a `bool` class, `22023`): its input takes the kernel context and reads the time zone
(`TimeZoneOffset`), casing table (`Collation`, the input's being `C`) or transaction clock
(`TransactionTime`; `0A000` where no transaction runs, as an aggregate's `INITCOND`) through it; any
other read is `38004`, as is a read whose error the input drops. The type's input is then STABLE:
text → `H` (and an array of `H`) is STABLE, and a literal of `H` whose read consulted the session is
STABLE exactly as an offset-less `timestamptz` literal is (no plan-cache folding, so a prepared
statement reads it again under a new `timezone`; `42P17` in an index expression or predicate and a
generated column; the `nonimmutable` flags), while a literal that consulted nothing stays immutable.
A `DEFAULT` literal is read once, at `CREATE TABLE`, and a `CHECK` constraint's under each
statement's session, as `timestamptz`'s are. A bound parameter is read in the session that binds it.
The output stays pure (only a named codec's session output, `timestamptz_io`'s, renders in the zone,
§2). Corpus: `types/host_session_input_jed.test` (the layouts extension's `zstamp`, §11.1). PostgreSQL also allows a stable
`typinput`; jed keeps every declared volatility honest and does not copy PostgreSQL's few IMMUTABLE
declarations of session-reading code (`jsonpath_in`), each recorded for a decision instead.

### 5.2 Registered casts

A host registers a cast from one type to another, backed by a registered host function of
exactly that one-argument signature, or computed directly by a named engine kernel
([builtin-registration.md](builtin-registration.md) §3.5 item 3):

```
register_cast(source, target, function_name, context [, cost])   -- context: explicit | assignment | implicit
register_kernel_cast(source, target, kernel_name, context [, cost])
```

An `implicit` cast carries a **coercion cost** (default 10, any positive integer; only an implicit
cast declares one, `22023` otherwise): what an argument converted through it adds to a candidate's
cost in matching (§6.2, [arg-coercion.md §3](arg-coercion.md)), as jed's own implicit casts carry
theirs in casts.toml (builtin-registration.md D9). A widening chain declares rising costs —
`wide16 → wide32` 1, `wide32 → wide64` 1, `wide16 → wide64` 2 in the §11.1 extension, as jed's
`i16 → i32 → i64` — so a call reaching two overloads through it takes the nearer one instead of
tying.

A **kernel cast** names one of kernels.toml's one-argument kernels whose contract admits the pair
(an integer conversion kernel, `int16_to_int64` …, between integer-class types); no SQL-callable
function backs it, a persisted expression records no dependency on it (the kernel is public API),
and it runs as the kernel's built-in node, rendered by the kernel's name. A function naming an
engine kernel ([extensibility.md §4.2.5](extensibility.md)) may back an ordinary cast too.

`source` and `target` are scalar types, one of which the registering component owns: a host type
it registered (**cast ownership**, [builtin-registration.md](builtin-registration.md) D1,
PostgreSQL's `CREATE CAST` rule). A cast between two **built-in** types — a preloaded type is one,
§2.2 — is `42501` in every context, so no environment can change how a statement over jed's own
types resolves; the pairs of [casts.toml](../types/casts.toml) stay fixed. A registered cast is an
entry of the same cast registry as jed's own casts. A registered cast **replaces** the I/O
cast of the same pair (so a host can make `inet::text` render differently from the output, as
PostgreSQL's `text(inet)` cast does). The cast takes the function's volatility, cost and identity;
a persisted expression containing it records the function as a dependency
([extensibility.md §7.1/§8.1](extensibility.md)), exactly as a call would. This holds wherever the
cast's function runs, on one value or on each element of an array (§5.1): an element-wise array cast
through it is a call of that function to every rule that reads calls — the dependency it records,
the `IMMUTABLE` requirement of an index expression (`42P17`), and the statement's eligibility for
the columnar lanes' attempt ([cost.md §6.1](cost.md): it is a host function, in a subquery body
too).

| Context | Applies in |
|---|---|
| explicit | `CAST(x AS T)`, `x::T` |
| assignment | the above, and storing into a column, a composite field, or a domain of type `T` (`INSERT`, `UPDATE`, `MERGE`, `ON CONFLICT`, a `DEFAULT`), whether `T` is a host or a built-in type; a generated column's expression may call no host function, the cast's included (`0A000`, [generated-columns.md §2.3](generated-columns.md)) |
| implicit | the above, and reconciling operands: a comparison between `S` and `T` (§3), and the argument matching of host functions and host operators (§6.2) |

A non-string literal in an `INSERT … VALUES` slot of a host-type column that some registered
assignment or implicit cast stores into is typed as in any expression (an integer literal is `i32`
if it fits, else `i64`, [types.md](types.md) §6), so it stores through that cast exactly as the same
value from `INSERT … SELECT` does, and is `42804` without one: casts do not chain, so `76` into a
type with only an `i64 → T` cast is `42804`, as PostgreSQL finds no `int4 → T` pathway (`76::i64`
stores). Into a type no such cast reaches, the literal stays a literal and fails as a built-in
column's does (`42804` *cannot store an integer value in NAME column c*). A string literal is read by
the type's input instead (§3), in an `INSERT … SELECT` list too, when the statement is analyzed, so a
malformed one is `22P02` even over no rows, as for a built-in string-native column
([grammar.md §24](grammar.md)). A type mismatch reports a built-in column's message in the same
place: *cannot assign a value to column c of type NAME* in `UPDATE`, `ON CONFLICT DO UPDATE` and
`MERGE … UPDATE`; *column c is of type NAME but default expression is of type T*, unlocated, for a
`DEFAULT` or generation expression ([layout-classes.md §13.1](layout-classes.md)).

Implicit casts are used in exactly those two places. "A comparison" is every form §3 lists:
`= <> < <= > >=`, `IS [NOT] DISTINCT FROM`, `NULLIF`, `IN` over a list or a subquery, and
`op ANY`/`op ALL` over an array (its element type) or a subquery, each reconciled by the rule below.
When the side to convert is the left operand, the cast wraps it, as for `=`. When it is the array or
the subquery's column, its values are converted to the left operand's type: an array by the
element-wise cast (§5.1; each element charged and guarded before its call, as a cast is), a
subquery's values each time its body runs: every non-NULL value is converted, then the cast
function's declared cost times the number converted is charged once, before any comparison; a
conversion that raises ends the statement with its error and charges nothing for the conversion. A reconciling cast makes the
statement ineligible for the columnar lanes' attempt (a host function, [cost.md §6.1](cost.md)).
`NULLIF(a, b)` keeps PostgreSQL's type rule: its result has the type the implied `a = b` gives `a`,
so a `cidr` first argument reconciled to `inet` returns `inet`.

**A target with a type modifier.** A registered cast whose target is a built-in type written with a
modifier (`CAST(x AS numeric(6,2))`, `x::timestamp(0)`, `x::varchar(3)`) runs the cast function and
then coerces its result to the modifier, exactly as the built-in cast to that modifier would
(`numeric(p,s)` rounds and checks precision, `22003`; a temporal precision rounds; `varchar(n)`
truncates on an explicit cast), PostgreSQL's length-coercion step after a cast function. The same
holds in an assignment to a column declared with a modifier. Unifying a host type with another type
(`CASE`, `COALESCE`, `VALUES`, …) is §5.3.
A comparison between `S` and `T` applies the implicit cast `S → T` when one is registered and
`T → S` is not, and the reverse when only `T → S` is. With neither, a host operand beside a built-in
**integer** operand converts through its one implicit cast into the integer family (the same rule as
a built-in function's slot, below), and the two integer widths then compare by §4's per-pair
operator: `amt_col = 5`, with `amt → i64` implicit, is `i64 = i32`, as PostgreSQL resolves
`int8`-castable `amt = 5` through `int84eq`. Otherwise it is §3's `42804`.

**A built-in function's slot.** An argument of a host type `S` fits a slot of a built-in function
when an implicit cast `S → B` is registered for a type `B` of the slot's family, at the cast's
coercion cost (as §6.2's conversion into a host slot), and converts through that cast before the kernel runs
([arg-coercion.md §4.2](arg-coercion.md)). When the registered implicit casts from `S` reach more
than one type of the family, the slot does not admit `S`. A **built-in aggregate** resolves as a
function does ([builtin-registration.md](builtin-registration.md) §8 item 20 (a)): its reserved
registrations and the host aggregates of its name are matched together — an exact match first, then
the coercion pass over both, where an argument of `S` reaches a registration's type `B` through one
implicit cast `S → B` at its coercion cost (`string_agg(label_col, ',')`, `string_agg(t, label_col)`,
`string_agg(bpchar_col, label_col)`), a tie between the tiers going to the reserved one. So a
per-type aggregate over an `S` whose casts reach two of its types is `42725` (`sum(twin_col)` with
`twin → i32` and `twin → i64`, as `abs(twin_col)`), and a statistics aggregate's `(f64, f64)` takes
no `S` whose only cast reaches an integer (`corr(i64_col, amt_col)` is `42883`, as `sin(amt_col)`).
A host aggregate's exact signature keeps its precedence. The cast is evaluated on each row the
aggregate consumes, a NULL one included, and charged as a call there.

**A built-in operator's operand.** An operand of a host type `S` of a built-in operator (`||`, the
arithmetic operators and unary minus, the JSON operators, `LIKE`/`ILIKE`/`SIMILAR TO` with
an `ESCAPE` too, and `~`/`~*`/`!~`/`!~*`) converts through a registered implicit cast `S → B` for the
one type `B` of the operand's family the casts from `S` reach, as PostgreSQL resolves
`varchar_col ~~ 'L%'` through `varchar → text`; the operator then resolves over the converted
operands as over `B`'s. The operand's family is the families of the operator's rows in the function
catalog at its position (`||`: `text` and `bytea`; `LIKE` and `~`: `text`), a polymorphic slot
(`anyarray`, `anyrange`, `anycompatible`, …) taking no conversion, so the array and range operators
convert none; an operator the catalog has no row
for (the JSON operators `->`, `->>`, `#>`, `#>>`, `?`, `?|`, `?&`, `#-`, `@?`, `@@`) takes the one
built-in type the casts from `S` reach. An `ESCAPE` operand is `like_escape`'s (`similar_to_escape`'s)
argument, a built-in function's slot (above). A bare string literal beside a host operand is read
as the host type as written, and as `B` once the operand converts, as PostgreSQL reads an unknown
literal as the operator's chosen type: a literal the host type's input rejects (`22P02`) declines
the operands as written like a type mismatch. An operand that fails to resolve, or none that
converts, leaves the step-1 error. The converted operands are the reserved tier's candidate in
[extensibility.md §4.2.2](extensibility.md)'s ranking: the cast's coercion cost added, they compete
with the host operators of the symbol in the coercion pass, a host operator winning only an exact
match or a strictly cheaper one. A built-in operator never needs it over built-in operands, so no
expression that resolves without it changes (`label_col || 'x'` keeps `||`'s text rendering of the
other operand); with it, `label_col || label_col`, `label_col LIKE 'L%'` and `t ~ label_col` are
`text` operations. The cast is charged as a call where it is evaluated. A comparison (§3, above)
keeps its own rule.

**A resolver-routed function's argument.** A built-in function typed by a dedicated resolver
instead of a catalog row (the names [catalog.toml](../functions/catalog.toml) lists in
`hand_resolved_functions` that are not aggregates or window functions: `gcd`, `lcm`, `div`
(until its resolver retires: `div(decimal, decimal)` is a signature and takes a host argument
as any function does, [builtin-registration.md](builtin-registration.md) §7 step 6c item 4),
`width_bucket`, `date_trunc`, `timezone`, `jsonb_set` and the jsonpath functions, and the
set-returning functions in `FROM`) takes a host argument as a built-in operator takes a host
operand. When the resolution of the arguments as written declines them (`42883`, `42804`, `42725`,
or `22P02` from a bare string literal argument), each argument of a host type `S` converts through
a registered implicit cast `S → B` and the resolver runs again over the converted arguments. `B` is
the one type of the argument's family the casts from `S` reach: the family is that of the name's
`[[set_returning]]` rows at the argument's position when it has some (`regexp_split_to_table`:
`text`; `jsonb_each`: `jsonb`), a polymorphic slot (`unnest`'s `anyarray`) taking no conversion,
and otherwise every built-in type (`gcd(amt_col, 6)` through `amt → i64`,
`date_trunc(label_col, ts)` through `label → text`). An argument that fails to resolve, no argument
that converts, or a second resolution that fails too leaves the first error. The cast is charged as
a call where it is evaluated. `mod(a, b)` is the `%` operator's resolution, so it converts as an
operand does. When the name has host functions, they are tried between the two resolutions, as a
built-in operator's host operators are (extensibility.md §4.2 *A name a dedicated resolver owns*):
a host `date_trunc(label, timestamp)` would take `date_trunc(label_col, ts)` before the conversion.
The same order holds for a name whose dedicated resolver has catalog rows (`lower`, `upper` until
their resolver retires — they are signatures, [builtin-registration.md](builtin-registration.md)
§7 step 6c item 4 — the array functions, the range functions until theirs retires as
`lower`'s has, and the regex functions): with no host function of the call's name and arity, a host
argument converts into the rows' slots before the resolver runs (*A built-in function's slot*,
above); with one, the resolver runs over the arguments as written, then the host functions, then
the resolver over the converted arguments, so a host `lower(icase)` leaves `lower(label_col)` the
built-in `lower(text)`.

**Registration errors**, checked in this order:

| Case | SQLSTATE |
|---|---|
| An unknown type name | `42704` |
| Neither type is a host type the registering component registered (two built-in types) | `42501` *must be owner of type S or type T* |
| `source` equals `target` | `42P17` |
| A coercion cost on a cast that is not `implicit`, or one below 1 | `22023` |
| No registered function of that name taking exactly (`source`) and returning `target`; no engine kernel of that name | `42883` |
| The kernel's contract does not admit the pair (arity, argument or result slot) | `22023` |
| The function has a prepare hook | `0A000` |
| The pair already has a registered cast (the one I/O-cast rule: a type's I/O casts, preloaded or registered, are replaced, never duplicated) | `42710` *cast from type S to type T already exists* |

### 5.3 Unifying a host type with other types

`CASE` results, `COALESCE`, `GREATEST`/`LEAST`, the elements of an `ARRAY[…]` constructor, a
`VALUES` column and a set-operation column unify their input types into one. When a host type is
among the inputs and they are not all one type, the common type is PostgreSQL's
`select_common_type`, read over the implicit casts:

1. Inputs typed only by a bare `NULL` take no part, nor does a bare string literal, which is then
   read as the type chosen (its input, `22P02` at the literal when malformed): in a set operation
   a literal output column of a plain `SELECT` arm, read when the arm's rows arrive and checked
   when the statement is resolved.
2. The candidate is the first remaining input's type. For each later input of another type `T`:
   if `T`'s category (§2.4) differs from the candidate's, the inputs do not unify; otherwise, when
   the candidate is not preferred, an implicit cast reaches `T` from it, and none reaches it from
   `T`, `T` becomes the candidate.
3. Every input must then be of the candidate type or reach it by an implicit cast. The first that
   does not, in scan order, cannot be converted.

"An implicit cast reaches `Y` from `X`" means a registered implicit cast `X → Y` (§5.2) or, for two
built-in types, jed's built-in unification of `X` and `Y` (in either order) giving `Y`
([types.md](types.md)); the `ARRAY[…]` constructor's built-in rule is its element rule. Inputs of
different categories (step 2) are each form's existing `42804` and message; an input that cannot be
converted (step 3) is PostgreSQL's `42846` *FORM could not convert type X to Y*
(`coerce_to_common_type`, FORM being `CASE/WHEN`, `COALESCE`, `GREATEST`, `LEAST`, `ARRAY`,
`VALUES`, `UNION`, `INTERSECT` or `EXCEPT`): `COALESCE(label_col, bpchar_col)` (§11.1), both of
category `S` with no implicit cast either way. Each is located at the input PostgreSQL names. A set
operation unifies its two arms pairwise, the left arm's column first, and a recursive CTE its two
terms exactly so, the result then having to equal the non-recursive term's type
([recursive-cte.md](recursive-cte.md) §2). With no host-registered type
among the inputs (a preloaded type is a built-in one, §2.2), the built-in rule decides, and step 1
holds for it too, for a common type of category `U`, `D` or `T`, an enum, an array or a range
([types.md](types.md) §5): `ARRAY['…'::uuid, '…']` is a `uuid[]` as `ARRAY['10.0.0.1'::inet,
'10.0.0.2']` is an `inet[]`.

So `COALESCE(cidr_col, inet_col)`, `CASE … THEN cidr … ELSE inet … END`, `GREATEST`, `ARRAY[…]`,
`VALUES` and `UNION` over `cidr` and `inet` are `inet`, and `COALESCE(inet_col, text_col)` is
`42804`, as in PostgreSQL.

**Arrays of host types.** An array whose element type is host-registered counts as a host type
among the inputs, of category `A` (§2.4), and the steps above read "an implicit cast reaches `Y[]`
from `X[]`" as an implicit cast reaching `Y` from `X` — PostgreSQL's array coercion. So
`COALESCE(cidr_arr, inet_arr)`, `CASE`, `GREATEST`/`LEAST`, `ARRAY[…]` over the two arrays (a
2-D `inet[]`), `VALUES` and a set operation over `cidr[]` and `inet[]` are `inet[]`, a typed
`NULL::cidr[]` included, and a recursive CTE's `inet[]` anchor takes a `cidr[]` recursive term (a
`cidr[]` anchor beside an `inet[]` term is `42804`, as for the scalar types); an `inet[]` beside a
`text[]` is `42846` *COALESCE could not convert type text[] to inet[]* (both of category `A`, no
implicit cast either way), at the `text[]` input. The array converts by the element-wise cast, which
is a call of the cast's function (§5.2): each non-NULL element is charged the cast's declared cost
before its call where the array is evaluated, as a set-operation column's values are, and nothing
else is charged — a NULL array or element is free; the array's dimensions and bounds are kept.

**Conversion.** An input not of the common type converts through its implicit cast: a `CASE` arm,
`COALESCE`/`GREATEST`/`LEAST` argument, array element or `VALUES` value is wrapped in the cast,
charged as a cast call where it is evaluated. A set-operation column converts each value a branch
produces, left branch first, in the order each branch produces its rows; each non-NULL value is
charged the cast's declared cost before its call, as an element of an array cast is (§5.2). A
conversion that raises ends the statement with its error. A unifying cast makes the statement
ineligible for the columnar lanes' attempt, as a reconciling cast does.

## 6. Host operators

Built as decided in [extensibility.md §4.2.2](extensibility.md): `register_operator` binds an existing binary symbol to a registered host
function of exactly that two-argument signature, for operand types the built-in operators reject.
Both prefix and binary registrations can use the same fixed array slots as a
named function, including its result. For example, `text[]` and `i64[]` select
different overloads. Array rank and lower bounds belong to the value. A probe
matches a GIN or GiST strategy by the declared operand type after coercion.
The registration errors, symbol restrictions and resolution rule are as written there.
The ranked overloads and restricted infix host predicates are shared data
(`overloadable_operators` and `host_predicate_operators` in [../functions/catalog.toml](../functions/catalog.toml)).

| | Go | Rust | TS |
|---|---|---|---|
| register | `EnvironmentBuilder.RegisterOperator(NewHostOperator(symbol, function, left, right))` | `register_operator(HostOperator::new(symbol, function, left, right))` | `registerOperator({ symbol, function, left, right })` |
| commutator | `HostOperator.WithCommutator(symbol)` | `HostOperator::commutator(symbol)` | `commutator?: string` |
| negator | `HostOperator.WithNegator(symbol)` | `HostOperator::negator(symbol)` | `negator?: string` |
| selectivity class | `HostOperator.WithSelectivity(SelectivityMatch \| SelectivityMatching \| SelectivityOpaque)` | `HostOperator::selectivity(Selectivity::Match \| Matching \| Opaque)` | `selectivity?: "match" \| "matching" \| "opaque"` |

An operator may declare PostgreSQL's planner facts ([builtin-registration.md §3.3 items 5, 6](builtin-registration.md)):
a **commutator** (the operator over (right, left) with `a OP b = b COM a`), read so a GiST bound
serves `q SYMBOL col` as `col COM q` (§7.2); a **negator** (the boolean operator over (left, right)
with `NOT (a OP b) = a NEG b`), recorded for the planner; and a **selectivity class** for the
estimate of `a OP b` (default `opaque`). They are validated at registration as CREATE OPERATOR
validates them, without shell operators: a named commutator must already be registered over
(right, left), unless it is the operator itself over one type, and a named negator over (left,
right), not the operator itself, both boolean; registering the later of a pair links both, so only
the later declares it. A missing operator is `42883`; an operator as its own negator, a negator or
non-opaque class on a non-boolean operator, and a target already linked to another operator are
`42P13`; an unknown class is `22023`. jed trusts a declaration: a false commutator can make a GiST
scan miss rows, as a wrong opclass can.

### 6.1 Symbols with no built-in meaning: `<<=`, `>>=` and the rest

`<<=` and `>>=` — PostgreSQL's `inet` *is contained by or equals* and *contains or equals* — have no
built-in operator in jed. They are **generic operators** ([grammar.md §4](grammar.md),
builtin-registration.md D11): any run of the operator characters is one token by PostgreSQL's
lexing rule, and a symbol the grammar does not rank sits at the "any other operator" rung (the
rung of `<<` and `&&`, left-associative), where it resolves against the host operators registered
for it. So a host may bind `<<=`, `>>=`, or any other symbol that lexes as one operator token
(`<->` for a vector type, `#`, `|/`) subject to the restrictions on comparison and pattern symbols
([extensibility.md §4.2.2](extensibility.md)). Lexing never depends on the environment: the run
is one token whatever is registered, and only its resolution differs. With no host overload that
matches, `a <<= b` is `42883` *operator does not exist*. Unspaced SQL lexes as PostgreSQL lexes it:
`a->>='x'` is the one operator `->>=` (`42883`), not `->>` then `=`.

### 6.2 Implicit casts in matching

Host function and host operator matching ([arg-coercion.md §4](arg-coercion.md)) gains one
coercion: an argument of type `S` admits a host slot of type `T` when an **implicit** cast `S → T`
is registered, at the cast's **coercion cost** per such argument (§5.2; 10 by default, above every
built-in band, so a built-in conversion is preferred unless the host declares less). The cheapest
candidate wins, so a widening chain graded 1 / 1 / 2 resolves as jed's integers do. The argument is converted by the cast function before the kernel
runs, on the row and batch paths alike. A tie is `42725`.

An **unknown** operand — a bare string literal, `NULL` or an untyped `$N` — of a host operator first
assumes the other operand's type, PostgreSQL's rule: when `(T, T)` is registered for the other
operand's type `T`, it is chosen outright (so `addr <<= '10.0.0.0/8'` is `inet <<= inet` although
`(inet, cidr)` is registered too). Otherwise every registration whose slot the literal can fill is a
candidate.

**Several host candidates with unknown arguments** (a host operator's, and a host function's when
every remaining candidate is a host function, [functions.md §9.1](functions.md)) are narrowed by
PostgreSQL's `func_select_candidate` rule over the categories of §2.4. At each unknown position:

1. the category is `S` (string) if any candidate's slot there is of category `S`; otherwise the one
   category every candidate's slot there shares; otherwise the call is `42725`;
2. the candidates whose slot there is not of that category are dropped;
3. if any remaining candidate's slot there is a preferred type, those whose slot is not are dropped.

Exactly one remaining candidate is selected; anything else is `42725`. So `abbrev('10.0.0.0/8')`
selects `abbrev(inet)` (both slots are `I`, and `inet` is preferred), as PostgreSQL does. When every
operand of a host operator is unknown, the built-in operators of its symbol are candidates too, as
in PostgreSQL's candidate set: a slot of a built-in family has the category of the family's
default type, and a polymorphic slot (`anyrange`, `anyarray`, …) PostgreSQL's pseudo-type category
`P`. A built-in candidate left is `42725`, since the built-in resolution has already declined the
call. So `'10.0.0.0/8' >>= '10.1.0.0/16'` is `inet >>= inet`, while `'10.0.0.0/8' >> '10.1.0.0/16'`
is `42725` (`>>` is also the range operator), both as in PostgreSQL.

## 7. Host GiST operator classes

A host type may carry a default GiST operator class and additional named classes. The type
owner registers its operators first, then the default, then any additional classes. Each
class has its own operator set, bound encoding and routines.

```
gist_opclass {
  name                                   -- e.g. "inet_ops"; accepted in CREATE INDEX (§7.3)
  operators: [(symbol, right_type)]      -- each a registered host operator (symbol, this type, right_type),
                                         -- or ("=", this type): the type's own equality (format v87)
  predicate_bounds: [(name, args, indexed_args, prepare)]   -- optional (§7.2.1)
  ordering: [(symbol, right_type, prepare)]  -- optional (§7.2.2)
  leaf_key(body)            -> bytes     -- optional; the identity by default
  union(a: bytes, b: bytes) -> bytes     -- a bound covering both
  canonical_union: bool                  -- optional containment guarantee (§7.1), default false
  consistent(bound: bytes, symbol, query: Value) -> bool
  component_id, version                  -- the routines' identity; default the type's (format v86)
}
```

| | Go | Rust | TS |
|---|---|---|---|
| opclass | `HostGistOpclass{Name, Operators, PredicateBounds, Ordering, LeafKey, Union, CanonicalUnion, Consistent, ComponentID, Version}` | `HostGistOpclass { name, operators, predicate_bounds, ordering, leaf_key, union, canonical_union, consistent, component_id, version }` | `{ name, operators, predicateBounds?, ordering?, leafKey?, union, canonicalUnion?, consistent, componentId?, version? }` |
| default | `EnvironmentBuilder.RegisterGistOpclass(typeName, op)` | `register_gist_opclass(type_name, op)` | `registerGistOpclass(typeName, op)` |
| additional | `EnvironmentBuilder.RegisterNamedGistOpclass(typeName, op)` | `register_named_gist_opclass(type_name, op)` | `registerNamedGistOpclass(typeName, op)` |

- **`consistent(bound, symbol, query)`** answers *could a row whose value lies under `bound`
  satisfy `value SYMBOL query`?* It is called on interior bounds (descend iff true) and on leaf
  bounds (a candidate iff true). It may be lossy: every candidate row is **always rechecked** by
  evaluating the operator ([gist.md §5](gist.md), the GIN always-recheck posture), so a `true` that
  should have been `false` costs work, never a wrong row. A `false` that should have been `true`
  loses rows — the host's soundness obligation. `query` is the operator's right operand, already
  of `right_type` (never NULL: a NULL query matches nothing and the gather is skipped).
- **`union(a, b)`** must cover both: every value whose leaf key is under `a` or `b` must be under
  the result, in the sense `consistent` uses.
- **The tree is jed's.** The bound order is the bound's **bytes** (the scalar `=` opclass rule,
  [gist.md §4](gist.md)); `penalty` is jed's merged-bytes rule and `picksplit` its even split by bytes
  ([gist.md §3/§4.1](gist.md)), both computed through the host `union`. The same index edit history and host routines yield the
  same tree across cores. During removal, host covers are opaque unless the selected
  class declares the stronger guarantee below.
- **The routines see bodies or key bytes.** `leaf_key`'s argument is the value's lane bytes (§2.1)
  for a `varbytes` or `bytes(n)` type, and the value's **key bytes** — its class's order-preserving
  key image, the bytes a B-tree keys it by ([encoding.md](encoding.md)): big-endian with the sign
  bit flipped for an integer class, one byte `0`/`1` for `bool` — for an integer- or `bool`-class
  type ([builtin-registration.md](builtin-registration.md) §7 step 7c). Such a type without an
  opclass of its own keeps the scalar `=` opclass (§4); with one, its own is the default and the
  scalar `=` opclass no longer serves it. On a type of any other class an opclass is `0A000` (a
  follow-on, §12); a float- or `interval`-class type has the scalar `=` opclass instead.
- **The opclass is a recorded dependency** (format v86, builtin-registration.md §7 step 7c, D5): a
  GiST index keying it records, per such key column, the type, the opclass name and its
  `component_id` and `version` (by default the type's). A reopen whose registry lacks that name
  or gives it a different identity or version makes the index unusable as a stale host-function index is
  (extensibility.md §8.1): reads skip it, a write that maintains it is `XX002`, `integrityCheck`
  skips it (`missing_host_type`), and `REINDEX` requires the named class (§7.3).
- **`=` may be listed** ([builtin-registration.md](builtin-registration.md) §7 step 7d, D8): as
  `("=", this type)`, the type's own equality, not an overload — no host operator is registered for
  it. `consistent` receives it as any listed symbol, its query a value of the type. A `col = q`
  conjunct then reads the index (§7.2), and `EXCLUDE … (col WITH =)` takes the opclass.
- **Registration errors:** an unknown type or registering an additional class before the
  default is `42704`. A second default or a repeated name for the same type is `42710`.
  Names are local to the type and access method. Both registration paths reject an empty
  name (`42602`) or missing `union` (`22023`). A missing `consistent` is `22023`
  except for a class with no search operators and at least one predicate or ordering. An unregistered host operator
  `(symbol, type, right)` is `42883`, as is `=` over another right type or on a type without equality.

### 7.1 Bound bytes

A host component bound is `u16 len ‖ bytes` — self-delimiting, so it composes in a multi-column
bound ([gist.md §5.2](gist.md)) like any component. A row whose leaf bound is too long for a node to
hold two covers is `54000` *index row size N exceeds maximum M for index* at the write
([gist.md §4.1](gist.md): 4044 bytes for a one-column index at the default page size). A `union` must
return a bound no longer than the longer of its inputs — the
host's obligation, which inet_ops meets (a union is a common prefix).

**Canonical union.** A class may promise that for every nonempty subtree cover
`P` and **every leaf bound** `L` below it, `union(P, L)` has exactly the bytes of
`P`. This must hold at every depth, even for a child reduced to one entry by a
deletion. Idempotence on equal inputs alone is insufficient. For example, adding
a contained point to a canonical min/max interval leaves both endpoints unchanged.

This promise lets [incremental removal](gist.md) reject a subtree before visiting
it. Only the visited nodes incur traversal charges. An equal result is inconclusive,
so removal still checks both the exact leaf bound and storage key. The host owns
this guarantee. A false promise can leave an obsolete index entry after a write.
Keep it disabled for unions with noncanonical encodings. The option applies per
class, including named classes. It affects neither query consistency nor structural
integrity checks, and changes no index bytes, recorded dependencies or build order.

### 7.2 Reads

A conjunct `col SYMBOL q` of a `WHERE` (an AND-chain conjunct, as for range_ops) is a **host GiST
bound** when `col` matches a GiST column or expression key ([gist.md §5.3](gist.md))
whose selected opclass lists
`(SYMBOL, right_type)`, the conjunct resolved to that host operator with `col` as its left operand
uncast, and `q` is a constant or parameter as [gin.md §6](gin.md) defines one. The operator
invoked by the query must be **strict and non-volatile**, including when a commutator supplies
the strategy. GiST omits NULL keys, skips NULL probes and may discard rows without evaluating
the operator. Other registered operators remain callable in SQL. The gather descends
the resident tree with `consistent`, fetches candidates in storage-key order, and rechecks the full
`WHERE`. It serves `SELECT` and GiST-bounded `UPDATE`/`DELETE`, partial GiST indexes (§5.1 of
gist.md), and a multi-column GiST index whose every column is constrained (gist.md §5.2, a host
component counting as accelerable). The commuted form `q SYMBOL col` takes the bound when the
operator declares a commutator `COM` (§6) that the opclass lists for `q`'s type, read as `col COM q`
(`'10.0.0.0/8'::inet >> addr` is `addr << '10.0.0.0/8'`). A comparison `col = q` (either side)
takes the bound when the opclass lists `=` (§7). A single-key GiST index can also take its probe from earlier relations
([gist.md §6.1](gist.md)). A predicate can mix constants with those columns.
The same safety, NULL handling and residual evaluation apply to each probe.

Pruning a row can suppress an error in another conjunct, even on the right of a strict
operator when a NULL key would have produced UNKNOWN. Require every other `WHERE` conjunct
and every join `ON` expression to pass the [safe-conjunct gate](planner.md) (§3.5).
For a sibling range-against-range `&&`, `@>` or `<@`, non-trapping operands suffice.
A literal range constructor qualifies if its bounds need no text conversion and evaluating
the constructor succeeds. A failed proof leaves the expression for normal execution.

**`EXCLUDE`** (format v87, [builtin-registration.md](builtin-registration.md) §7 step 7d) takes the
opclass for an element whose operator it lists (§4). The probe for a written row descends the
backing index with `consistent(bound, symbol, value)` per host element, conjoined with the other
elements' strategies, and rechecks every candidate by evaluating the operator between the stored
and the written value, in storage-key order; the first confirmed is the conflict (`23P01`). Rows a
statement writes are compared pairwise by the operator. The element persists the operator's symbol
and right type, and the backing index records the operator's function as a dependency (a function
of another component or version refuses writes, `XX002`, until `REINDEX`). A GiST bound ranks as range_ops does
([cost.md §3](cost.md)); the scan charges the descent's `page_read` and `gist_descent`, and nothing
for the host routines (§10). The estimator gives a host GiST bound the `matching` access class
([estimator.md §7](estimator.md)) — the class it gives a range `&&`.

### 7.2.1 Function predicates

An opclass can also supply **predicate bounds** (`host.gist_predicates`). Each entry
names one concrete scalar overload and the zero-based positions allowed to match the
indexed key. Supply the complete argument types in declaration order. A name alone never
matches another overload. Match by registration even if the engine lowers the
call to a kernel node. In particular, a registered comparison function is distinct
from the type's own equality strategy. The entry belongs to the selected class, including on a
functional key. This is a read strategy over existing bound bytes. It adds no operator,
exclusion strategy or catalog dependency.

| Go | Rust | TypeScript |
|---|---|---|
| `PredicateBounds []HostGistPredicate` | `predicate_bounds: Vec<HostGistPredicate>` | `predicateBounds?: HostGistPredicate[]` |
| `Name, Args, IndexedArgs, Prepare` | `name, args, indexed_args, prepare` | `name, args, indexedArgs, prepare` |

Resolve the exact registered function when registering the class (missing overload
`42883`). Its component must be the indexed type's (`42501`). Require a strict,
immutable, non-variadic boolean function, a prepare routine and at least one indexed
position. Each position must have the indexed type, in range and unique for that
overload across the class. Invalid definitions fail with `22023`. The ordinary union and
consistent routines remain required.

Consider direct calls in the same safe conjunctions as operators. Inspect the arguments
in declaration order. The selected position must match the key without a cast. The other
arguments must be literal or parameter operands, including folded constants. Neither an
unrelated row expression nor a potentially failing expression can become a probe.
For each lookup evaluate those operands once and convert them to the exact resolved
argument types, as for the scalar call. This includes widening, such as `f32` to `f64`,
and applies to operator queries too. A NULL skips the lookup entirely.

Call `prepare(indexed_position, values)` once per non-NULL probe. The values are in
declaration order with the indexed argument omitted. It returns a pure bound test
(`bytes → boolean`), or no test to admit all candidates. The test can reject an
interior or leaf only if no row beneath it could match or raise an error. An empty
interior cover never prunes. Apply the ordinary GiST visit charges and recheck the
complete expression, including the exact scalar call and its cost, on every candidate.
Keep prepared state local to the probe, never in a cached plan.

### 7.2.2 Distance ordering

Each optional ordering entry names a binary operator by symbol and right type.
Resolve it on the indexed type and that right type (`42883` if absent). Require
a function owned by the indexed type's component (`42501`) that is strict, immutable and nonvariadic.
It must return f64. Require a prepare callback. Reject an invalid declaration or duplicate
(symbol, resolved function) with `22023`. The callback gets the converted
non-NULL probe once per scan. Its result maps a leaf or union bound to an f64
lower bound for **every** non-NULL exact distance below it. A missing returned
function or NaN means unknown (negative infinity). Any bound that might hide
an error must also return negative infinity so the executor visits it. The
host owns this guarantee. An overestimate can silently omit a nearer row or
a required error. See [gist.md §6.2](gist.md) for traversal and exact rechecks.

Go uses `Ordering []HostGistOrder` with `Symbol`, `Right` and
`Prepare func(Value) func([]byte) float64`. Rust uses `ordering: Vec<HostGistOrder>`
with `symbol`, `right` and `prepare` returning an optional bound function.
TypeScript uses `ordering?: HostGistOrder[]` with `symbol`, `right` and
`prepare` returning a bound function or null. The registration belongs to
the existing class dependency and adds no stored fields.

### 7.3 The opclass name in `CREATE INDEX`

`index_element` gains an optional operator-class name after the key, PostgreSQL's
`index_elem opt_qualified_name`:

```sql
CREATE INDEX ON hosts USING gist (addr inet_ops)
```

Each GiST key uses its column or expression result type to select the default when the name is omitted, or the registered
class of that name. This includes the backing keys of `EXCLUDE USING gist (col class WITH op)`,
where the selected class must list the operator (§7.2). An unknown name, including a built-in
opclass name, is `42704`. For `gin` only the type's single registered class (§7.4) is accepted.
PostgreSQL's `inet` requires the GiST class name. jed's example makes `inet_ops` the default.

The selection belongs to the **key position**. Even two uses of the same column in an index
can select different classes. Leaf encoding, union, search, maintenance, integrity checks and
rebuilds use that key's routines. The existing v86 dependency list records the selected name
for every host-class key, including defaults, in key order. It skips native keys. No additional
catalog field is stored. `jed_indexes.columns` continues to report column names.

On reopen resolve each recorded name on the key's column or stored expression result type,
even if the current default has changed. The index can be the only use of that type in the
file. A full [integrity check](integrity-check.md#35-skips) reports `missing_host_function`
if the projection is missing or stale, including when its result type is missing too. With a
matching projection, an unavailable result type or class gives `missing_host_type`,
even when the predicate depends on time zone data that is also unavailable. The
[shared reopen cases](../conformance/storage/gist_dependencies.tsv) pin these outcomes
and the corresponding write errors.

An unavailable or stale class disables the index as in §7. `REINDEX` may refresh
component identities and versions, but requires every recorded name to be available (`42704`
even for an empty index). For `ALTER COLUMN TYPE`, a class that is the source type's default
follows the new type's default. A nondefault class requires the same name on the new type
(`42704` if absent). Check all keys before replacing a dependency list. For an exclusion,
recheck every host operator even when only a sibling key changed type. A replacement class
that no longer lists the exclusion operator fails with `42809`.

### 7.4 GIN operator classes

Format v88, [builtin-registration.md](builtin-registration.md) §7 step 7e. A type that is
not an array, of a bytes, integer or `bool` class, may register one GIN opclass:

```
gin_opclass {
  name                                   -- e.g. "wordset_ops"; accepted in CREATE INDEX (§7.3)
  operators: [(symbol, right_type)]      -- each a registered host operator (symbol, this type, right_type)
  extract_value(body) -> [term]          -- a stored value's terms
  extract_query(symbol, query) -> ([term], mode)   -- mode: any, all or everything
  component_id, version                  -- default the type's; recorded with each index
}
```

The routines see what a GiST opclass's do (a bytes-class body, an integer or `bool` class's key
bytes). jed takes each term's first 128 bytes under the terminated escape (encoding.md §2.6), sorts
and deduplicates them; the posting prefix is that framed term (after a multi-column index's column
tag), with no category byte. There is no `consistent`: every candidate is rechecked with the
operator. A query's terms combine by `any` (union; none matches no row), `all` (intersection; none
reads every row) or `everything` (every row). A GIN index over a column of the type takes the
opclass (named or not), alone or beside other key columns, and records it as a GiST index does (7c:
the type, opclass name, component and version; another on reopen makes the index skipped by reads,
refused by writes with `XX002`, and skipped by `integrityCheck`, until `REINDEX`). A `col SYM q`
conjunct, or `q SYM' col` for the commutator `SYM'` of a listed operator, with `q` a constant or
parameter, reads the index only for a **strict, non-volatile** operator. Check the actual call
before commuting it. A NULL key has no terms, a NULL query gathers no candidates and a rejected
row can skip the operator call. The `layouts` fixture's `wordset` overlap variants `&#` (also
accepts NULLs) and `&%` (volatile) exercise these restrictions in
`query/host_gin_operator_safety_jed.test`. Such a column has no GIN term statistics (statistics.md §4.5), so the
estimate is the access class's. `jsonb_ops` over a `jsonb`-class type stays `0A000`; `array_ops`
over an array of a host type is unchanged. Registration errors: as a GiST opclass's (§7), a missing
routine `22023`, a second GIN opclass `42710`, a class other than bytes, integer or `bool` `0A000`.

| | Go | Rust | TS |
|---|---|---|---|
| opclass | `HostGinOpclass{Name, Operators, ExtractValue, ExtractQuery, ComponentID, Version}` | `HostGinOpclass { name, operators, extract_value, extract_query, component_id, version }` | `HostGinOpclassSpec { name, operators?, extractValue, extractQuery, componentId?, version? }` |
| `extract_query` result | `([][]byte, GinSearchMode)`, `GinSearchAny` / `GinSearchAll` / `GinSearchEverything` | `(Vec<Vec<u8>>, GinSearchMode)`, `GinSearchMode::Any` / `All` / `Everything` | `{ terms: Uint8Array[], mode: GinSearchMode }`, `"any"` / `"all"` / `"everything"` |
| register | `EnvironmentBuilder.RegisterGinOpclass(typeName, op)` | `EnvironmentBuilder::register_gin_opclass(type_name, op)` | `registerGinOpclass(typeName, op)` |

## 8. Format (`format_version` 74)

A file names every scalar type its catalog references in its **type directory**, catalog group `10`
([format.md](../fileformat/format.md) *Type directory entry*; [layout-classes.md §13.8](layout-classes.md)):
one entry per type, keyed by its name, whose body is the type's identity

```
u16 component_len ‖ component_id ‖ u32 version ‖ u8 class ‖ u8 n (class bytes only) ‖ u8 flags
‖ (bit 5 only) u16 pair_count ‖ pair_count × (i32 typmod ‖ u8 class ‖ u8 n (class bytes only))
```

and every place a type is persisted — a column, a composite field, an array element, a domain's
base, and an argument or result of a host-function signature — is a **type reference**, code `26 ‖
u16 index ‖ i32 typmod`: the entry's rank in the directory and the use's typmod (`−1` for none).
Through v73 each of those places carried code `25` and the whole descriptor, the name and (bit 5) the
typmod included.

`name` is a valid host type name (§2) and `component_id` non-empty (an empty one is a preloaded
type's, §2.2). `class` is the class's `code`
in [../types/layout_classes.toml](../types/layout_classes.toml) (`varbytes` 0, `bool` 1
(`format_version` 71), `int16` 2, `int32` 3, `int64` 4, `bytes` 7, and from `format_version` 83
`float32` 5, `float64` 6, `interval` 8, `decimal` 9, `jsonb` 10) — the registered class, that of a
use without a typmod; `n` follows only for `bytes`, `1 … 255`. `flags` bit 6 (`0x40`)
is set when the type registers its own GiST opclass (§7), which fixes the bound bytes of a GiST
index over it (the host's `u16 len ‖ bytes`, or the scalar `=` opclass's `[min, max]` key pair,
[gist.md §6](gist.md)). Bits 0–4 record §2.3's kind (`format_version` 69): a custom key is
bits 0, 1 and 2 (`0x07`: custom equality, order and key), a non-comparable type bits 3 and 4
(`0x18`: not equatable, not orderable); a class type sets none of them. Bit 5 is set when pairs follow:
the class of each typmod the file's references use whose class differs from the entry's (the class
rule, §2.5 and below). A reference's typmod is what `typmod_in` returned (§2.5), never below `−1`.
Bit 7 (`format_version` 89) is set when a `decimal`-class type names `decimal_io`: its typmod is
`numeric(p,s)`'s packing, and a table column declared with one stores in `numeric(p,s)`'s fixed-width
slot (§2.1); a registration that differs in it is a different layout (§9). A class a host may not
claim, a width outside `1 … 255`, a set of bits 0–4 other than those three, either kind on a class
other than `varbytes`, bit 7 on a class other than `decimal` (or a reference to such a type whose
typmod is not a `numeric(p,s)` packing), bit 6 on a class other than `varbytes` and `bytes` (through v82, on an integer or `bool`
class), pairs on a custom-key,
non-comparable or GiST type, a negative typmod, or a bad name or component is `XX001`.

**The class decides every other byte rule**, the same as for the built-in type of that class: the
value codec, the leaf regions, large values, the key encoding (and whether a primary-key member is
elided from the leaf), the GIN element terms and the statistics. A `varbytes` host type is a
`bytea`; `int16`, `int32` and `int64` are `i16`, `i32` and `i64`,
base-plus-offset regions included; `bool` is `boolean`: the one-byte body `0x00`/`0x01`,
a fixed one-byte leaf slot, the byte as its unframed key (so a primary-key member is elided), and
from `format_version` 72 the bit region (kind 7) in a leaf of two or more records; `bytes(n)` is `n` raw bytes with no length prefix in the value
codec, a fixed `n`-byte leaf slot, and the `n` bytes as its key with no framing, so it is elided
from the leaf as a `uuid` key is (`bytes(16)` is exactly `uuid`). `bytes(2)`, `bytes(4)`
and `bytes(8)` also take the base-plus-offset regions (kinds 1 and 6), reading the body as the
`i16`, `i32` or `i64` it would encode. `float32`, `float64`, `decimal`, `interval` and `jsonb`
(`format_version` 83) are `f32`, `f64`, `decimal` (its variable-width codec, or from `format_version`
89 `numeric(p,s)`'s slot for a bit-7 type's table column declared `(p,s)`), `interval` and `jsonb`; a decoded value outside a stored range (a type
naming `time_io`, or registered `WithStoredRange`, §2) is `XX001`. A GiST component bound over a host column is §7.1's when
the type registers an opclass, and the scalar `=` opclass's bound of its class otherwise. The
`host_inet_table`, `host_layouts_table`, `host_bool_table`, `bool_bits_table`,
`host_class_rule_table` and `type_directory_table` goldens pin the shapes. Readers accept only the exact
current version.

**A use's class** (`format_version` 73, [layout-classes.md §13.7](layout-classes.md) 7i; recorded in
the directory from `format_version` 74). The class of *a use* is `rule(typmod)` at a use with a typmod
of a type with a class rule (§2.5), the registered class otherwise. The directory records it once per
typmod: the pair for the use's typmod, else the entry's class. Every byte rule above follows
it, at a column, a composite field, an array element and a domain base alike; a value read back
from any use is a value of the type in its registered lane form. A probe of an index over such a
use by a value the use's class cannot hold (a constant, parameter or outer row of another use or of
none) matches nothing when it is an equality — a B-tree or primary-key point, an `IN` element, a GIN
element, the scalar `=` GiST opclass, a foreign-key check — and moves to the nearest key the class
holds when it is a range bound, keeping exactly the rows the comparison keeps (layout-classes.md
§13.7 7i item 6). An emptied probe reads nothing, as a `NULL` probe does; the plan and its estimate
are the column's as for a value that fits. Whether a use takes the scalar `=` GiST opclass is its
class's question: `tag(3)` (`bytes(3)`) takes it, `tag` (`varbytes`) does not.

**A host column's constant default** ([layout-classes.md §13.1](layout-classes.md) item 5): a
host-type column entry's `flags` take bit2 `has_default`, as a built-in scalar column's do, and
the default's value-codec bytes (its class's codec) follow the type reference. Bit2 and bit3
(`default_is_expr`) stay mutually exclusive. A `DEFAULT` that is a bare literal (`NULL` included)
converts when the DDL runs, by the column's store rule (its input's error is the DDL's), and is
stored this way, exactly when a built-in scalar column's would be; any other default is expression
text, as before. A `bytes(n)` default is `0x00` and its `n` bytes, and `NULL` is `0x01`. A
non-`NULL` constant default of a use whose class follows its typmod (§2.5) is stored as expression
text instead: the value is converted when the DDL runs but applied to the typmod per row (§2.5),
so it need not fit the use's class, and the reader of an unavailable type could not decode it in the
registered class, which the file does not record.

## 9. A host type that is missing or changed on reopen

A file records each type's identity once, in its type directory (§8). When a database is opened, each
directory entry resolves against the handle's registry once, before any table is built
([layout-classes.md §13.8](layout-classes.md) item 7). An entry whose name is not registered, or
whose registered `component_id`, `version`, layout class (with its width), kind (§2.3) or
GiST-opclass flag (§8) differs, or one with a reference that carries a typmod (§2.5) of a type now
registered without one, is **unavailable** for that handle, and so is **every** use of it — the
verdict is per entry, per file, not per use (`format_version` 74; through v73 it was per use).
Adding a type's first GiST class changes that flag even for a `varbytes` or `bytes(n)`
column on a table with no indexes over the type.

The classes compared are the uses' (§8): for every typmod a reference uses, `rule(typmod)` of the
registered class rule must be the pair's class, or the entry's class where there is no pair; the
entry's class must be the registered class. So a rule that now names another class for a recorded
typmod (or none of the type's lane value), or a rule added or removed where a use records a class
other than the one it now gets, makes the type unavailable, as a changed class does. A preloaded
type's entry that does not match the running jed is unavailable the same way (through v82, one of
a class no host type could claim — `float32`, `float64`, `decimal`, `interval`, `jsonb` — made the
open `XX002`; from v83 a host may claim every class, so no entry does); an unavailable range element
makes the open `XX002`. Each attached file resolves its own directory. The database opens; the
verdict is per object ([extensibility.md §11](extensibility.md)):

- A changed concrete argument or result type in a persisted host-function
  signature makes the owning expression's implementation stale
  ([extensibility.md §8.0](extensibility.md)). This check also covers types
  used only in the signature. A stale B-tree expression index alone leaves its
  base columns readable. `REINDEX` can record the new identity if no other
  object still requires the old one.
- A statement that **references a column** whose type is or contains an unavailable host type
  (`SELECT *` included) is `XX002` *type "inet" is not available: …* naming the reason (not
  registered / registered with a different component or version / registered with a different
  layout / *the database was written with a type modifier, but the registered type takes none*).
  A type registered with a typmod reads a use recorded without one as it was: an unmodified use.
- A **write** to a table with such a column (`INSERT`, `UPDATE`, `DELETE`, `MERGE`) is `XX002`, as
  are `CREATE INDEX` on the table, `REINDEX` of it, and every `ALTER TABLE` of it except one whose
  every action is `DROP COLUMN` of an unavailable column.
- Copying a GiST tree preserves opaque bounds without invoking unavailable routines.
  The integrity check skips agreement with reason `missing_host_type`
  ([integrity-check.md](integrity-check.md)). An empty interior host bound cannot prune
  a subtree, including on a later handle with the type registered.
- Statements that touch neither — other tables, `SELECT count(*)`, other columns by name — work.
- `DROP TABLE` and `ALTER TABLE … DROP COLUMN` of the unavailable column work.
- A GiST index over the column remains unavailable to the planner.
- A view, composite or domain over the type fails the same way when used.
- Persisted `ANALYZE` facts over a custom-key column are read without their keys: the open does
  not derive or order-check them, and the estimator ignores them, as it does a skewed collation's
  ([collation.md §12](collation.md)). A later handle with the type registered derives them again.

The rule is conservative on purpose: jed cannot interpret the bytes without the host, so it neither
renders, compares, nor rewrites them. For a class type, whose order is its bytes, an index that is
merely *read* would be sound, but no read reaches one without referencing the column; a custom-key
type's index needs its key code even to be read.

## 10. Cost and determinism

- **Cost.** An I/O cast charges what any cast charges (`operator_eval`). A registered cast, a host
  function and a host operator charge the function's declared cost. GiST routines charge nothing of
  their own; the scan charges `page_read`/`gist_descent` as for any GiST index. Comparison,
  hashing and key encoding of a host value are jed's operations on its class, metered as for the
  built-in type of that class ([layout-classes.md §10](layout-classes.md)): a `varbytes` value as
  `bytea` (a comparison charges `varlen_compare` wherever a `bytea` comparison does,
  [cost.md](cost.md) §3), an integer or `bytes(n)` value as a fixed-width scalar (no
  `varlen_compare`). The query-memory size of a value is its class's
  ([memory.md](memory.md) §3). A
  host input or output is host code ([extensibility.md §9](extensibility.md)): it is not a sandbox.
- **Determinism.** The host owns cross-core identity of its input, output and opclass routines
  ([extensibility.md §2](extensibility.md)). Given identical host code, every jed operation over a
  host type is byte-identical across cores, because equality, order, keys and the GiST tree shape
  are functions of the bytes the host produced. The inet example is held to this by the corpus.

## 11. The worked example: `inet` and `cidr`

Each core ships an **inet extension**, written only against §2–§7 (Go
`impl/go/hostext/inet`, Rust `jed::hostext::inet`, TS `impl/ts/src/hostext/inet.ts`), that
registers PostgreSQL's `inet` and `cidr` ([network types](https://www.postgresql.org/docs/18/datatype-net-types.html)).
The corpus loads it with the directive `# load-extension: inet`. Its behavior tracks PostgreSQL 18
(`network.c`, `inet_net_pton.c`, `inet_cidr_ntop.c`), oracle-checked.

**Body.** `family ‖ network ‖ bits ‖ address`: `family` is `0x04` (IPv4) or `0x06` (IPv6),
`network` the address masked to `bits` (4 or 16 bytes), `bits` the mask length, `address` the full
address. Byte order is PostgreSQL's `network_cmp` order: family, then the common network prefix,
then the mask length, then the whole address. `inet` and `cidr` share the layout; a `cidr`'s
address equals its network.

**Input/output.** `inet` accepts `address[/bits]` (IPv4 dotted quad, IPv6 in any RFC 4291 form
including an embedded IPv4 tail); `cidr` also accepts PostgreSQL's abbreviated IPv4 forms (`10/8`,
`10.1`, the classful default mask) and rejects bits set right of the mask (`22P02` *invalid cidr
value*, detail *Value has bits set to right of mask.*). Output follows PostgreSQL: `inet` omits
`/32` (`/128`) on a host, `cidr` always shows the mask, IPv6 is compressed by
`inet_cidr_ntop`'s rules.

**Category.** Both types are of category `I` (network), and `inet` is preferred, as in
PostgreSQL (§2.4).

Callbacks that modify an address work on an owned copy of its four or
sixteen address bytes. They may write the masked prefix directly into
the result body. Never mutate the input body's address or network bytes.

**Casts.** `cidr → inet` implicit, `inet → cidr` assignment (both via functions, as PostgreSQL's
`inet(cidr)`/`cidr(inet)`), and `inet → text`/`cidr → text` explicit via `text(inet)` (always with
the mask, as PostgreSQL's cast does).

**Functions** (all immutable, cross-core): `abbrev`, `broadcast`, `family`, `host`, `hostmask`,
`inet_merge`, `inet_same_family`, `masklen`, `netmask`, `network`, `set_masklen`, `text`,
`cidr`, `inet`.

**Operators:** `<<` `<<=` `>>` `>>=` `&&` over `(inet, inet)`; `+ (inet, i64)`, `+ (i64, inet)`,
`- (inet, i64)` and `- (inet, inet) → i64`. A `cidr` operand reaches them through the implicit cast,
except the four opclass operators also registered over `(cidr, inet)`, `(inet, cidr)` and
`(cidr, cidr)` so a `cidr` column is indexable without a cast. PostgreSQL's `~`, `&` and `|` are
not available: this host type registers no `&` or `|` rows, and no prefix operator is overloadable
(extensibility.md §4.2.2).

**GiST opclass `inet_ops`** on both types, accelerating `&&`, `<<`, `<<=`, `>>`, `>>=`. A bound is
`family ‖ bits ‖ prefix` (the common prefix of every network under it, `bits` its length; family
`0x00` covers both families). `union` keeps the common prefix; `consistent` descends iff the bound's
prefix and the query's network agree on their first `min(bits, query bits)` bits (and the family
matches) — necessary for all five operators, so it is sound; the recheck makes it exact.
Both classes declare canonical union. Each descendant shares the masked prefix,
and a mixed-family cover stays mixed when merged with either family.

### 11.1 The test extension: `layouts`

A second extension, `layouts` (Go `impl/go/hostext/layouts`, Rust `jed::hostext::layouts`, TS
`impl/ts/src/hostext/layouts.ts`, component `jed.example/layouts`), registers one type of each
class §2.1 adds, so the corpus can exercise every class's bytes, keys and plans. It has no
PostgreSQL counterpart; its corpus files are jed-only and cross-core-checked. Everything it
registers is in the one extension-level component `jed.example/layouts`
([builtin-registration.md](builtin-registration.md) D1), so its overloads rank together and a tie
among them is `42725`; `inet` registers likewise under `jed.example/inet`.

| Type | Class | Text form |
|---|---|---|
| `ord16`, `ord32`, `ord64` | `int16`, `int32`, `int64` | `#` then an optional `-` and one or more ASCII digits, read as an `i64` (`#-42`); output the same, without leading zeros |
| `wide16`, `wide32`, `wide64` | `int16`, `int32`, `int64` | as the `ord` types |
| `twin16` | `int16` | as the `ord` types |
| `isodate` | `int32` | `date`'s, through the `date_io` type codec (§2) |
| `shape` | `varbytes` | Test of text modifiers over `bytea_io`. The sequences `["point","-12"]`, `["point","-9223372036854775808"]`, `["123"]`, `["1","Case"]` and `["point","-12","Case","axis"]` map to 2. Other counts than 1, 2 or 4 raise `42601`, other values raise `22023`. Render as `(point,-12)` and apply the same byte limit as `rawbytes(2)`. |
| `widths` | `varbytes` | Like `bounded`, with a list of signed adjustments. Each argument must be in −1000 … 1000 and their sum must be in 1 … 1000 (otherwise `22023`). The sum is the character limit, rendered as a single argument. |
| `rawbytes` | `varbytes` | `bytea_io` (§2), with an optional host byte limit `(n)`, 1 … 1000. Explicit casts truncate the decoded body. Oversize stores raise `22001`. |
| `hex3`, `hex8`, `hex16` | `bytes(3)`, `bytes(8)`, `bytes(16)` | exactly `2n` hex digits, either case; output in lowercase |
| `flag` | `bool` | exactly `yes` (true) or `no` (false); output the same |

Any other text, or an `ord` text beyond the `i64` range, is the input's error (`22P02`). The
input does not check an `ord16` or `ord32` value's range: that is the engine's check (`22003`).

**Functions** (all immutable, cross-core):

| Function | Result |
|---|---|
| `ord16(i64)`, `ord32(i64)`, `ord64(i64)` | the argument as the type's value, unchecked, so the engine's range check applies |
| `ord_value(ord16)`, `ord_value(ord32)`, `ord_value(ord64)` → `i64` | the value |
| `ord_add(ord64, i64)` → `ord64` | the sum; on overflow the kernel raises `22003` *ord64 out of range* |
| `ord_distance(ord64, ord64)` → `i64` | the absolute difference; on overflow the kernel raises `22003` *ord_distance out of range* |
| `hex3(bytea)`, `hex8(bytea)`, `hex16(bytea)` | the bytes as the type's value, unchecked, so the engine's length check applies |
| `hex_bytes(hex3)`, `hex_bytes(hex8)`, `hex_bytes(hex16)` → `bytea` | the value's bytes |
| `flag(bool)` | the boolean as a `flag` |
| `flag_value(flag)` → `bool` | the value |
| `flag_from_int(i64)` → `flag` | the integer built as an integer-class value of `flag` (Go `HostIntValue("flag", n)`), so the engine's `22000` applies |
| `ord_from_bool(bool)` → `ord64` | the boolean built as a `bool`-class value of `ord64` (Go `HostBoolValue("ord64", b)`), so the engine's `22000` applies |
| `widest(wide32)`, `widest(wide64)` → `text` | the overload's slot type's name (`wide32`, `wide64`) |
| `rung(wide32, wide64)`, `rung(wide64, wide32)` → `text` | the overload's slot types, comma-separated |
| `json_size(json)` → `i64` | the length in bytes of the value's text, as stored (whitespace and key order kept) |
| `jsonb_count(jsonb)` → `i64` | the number of an object's members or an array's elements; `0` for a scalar |
| `path_size(jsonpath)` → `i64` | the length in bytes of the path's canonical text |
| `mod(ord64, ord64)` → `ord64` | the remainder, its sign the dividend's (`22012` *division by zero* for `#0`); a host overload of a name a dedicated resolver owns (extensibility.md §4.2; corpus `types/host_consistency_jed.test`) |
| `twice(text)` → `text` | the text repeated twice: a host function of a collatable result (collation.md §1) |

**Declared planner facts** ([builtin-registration.md](builtin-registration.md) §3.3 item 1):
`ord_value` declares `traps = false` and `preserves_equality = true`, and `flag_value` declares
`traps = false` only (it preserves equality too; the under-claim lets the corpus show both); every
other function keeps the defaults, so `step_value`, as total as `ord_value`, never moves (corpus
`types/host_planner_facts_jed.test`).

**Casts:** `i64 → ord64` assignment (via `ord64`), `ord64 → i64` explicit (via `ord_value`);
`bool → flag` assignment (via `flag`), `flag → bool` explicit (via `flag_value`), so no implicit
cast reconciles a `flag` with a `boolean` and `flag` stays refused where a boolean is needed.
The `wide` chain's kernel casts (§5.2, corpus `types/host_cast_grading_jed.test`): `wide16 → wide32`
implicit via `int16_to_int32` at cost 1, `wide32 → wide64` via `int32_to_int64` at 1, `wide16 →
wide64` via `int16_to_int64` at 2, and `wide64 → wide16` assignment via `int64_to_int16`, registered
after the `flag` casts; then `twin16 → i32` implicit via `int16_to_int32` and `twin16 → i64` implicit
via `int16_to_int64`, both at the default cost, so a call with one overload per integer type (`abs`)
ties (`42725`) while a family slot admits neither cast (`42883`; arg-coercion.md §4).
**Operators:** `+ (ord64, i64)` via `ord_add`, then the generic operator `<-> (ord64, ord64)` and
`^ (ord64, ord64)` (a ranked symbol with no built-in meaning), both via `ord_distance` — a symbol jed has no built-in for ([grammar.md §4](grammar.md);
corpus `types/host_generic_operator_jed.test`).

**Integer-class GiST opclasses** ([builtin-registration.md](builtin-registration.md) §7 step 7c),
registered last, after the ordered-set aggregates: the type `band64` (class `int64`, `ord64`'s text
form), the function `band64(i64)` → `band64`, `band_has(band64, i64)` → `boolean` (`floor(v / 10) =
q`), the assignment cast `i64 → band64` (via `band64`), the operator `~= (band64, i64)` via
`band_has`, and the GiST opclass `band_ops` listing `(~=, i64)`: a leaf bound is the value's 8 key
bytes twice (`[v, v]`), `union` the bytewise least first half and greatest second half, and
`consistent(bound, ~=, q)` holds when `floor(min / 10) ≤ q ≤ floor(max / 10)` (corpus
`types/host_int_gist_opclass_jed.test`). The same opclass lists `~# (band64, i64)` via
`band_or_null`, which also accepts either operand being NULL. The volatile operator
`~% (i64, band64)` via `band_volatile` commutes to `~=`. Neither qualifies for a probe
(`query/host_gist_operator_safety_jed.test`).

`band_ops` accelerates the strict immutable non-trapping function
`band_near(a band64, b band64, r f64)` on either of its first two arguments.
Compare the absolute difference after converting each integer to `f64` with `r` (inclusive).
The bound deliberately admits an extra unit on each side, testing
`min - q <= r + 1 AND q - max <= r + 1` in `f64`. The residual removes false positives.
The same class also supports position zero of
`band_lt(band64, band64)`, registered with the engine kernel `integer_lt`.
Its bound test accepts exactly when the minimum value is below the probe.
See `query/host_gist_predicate_jed.test`.

The test extension also registers `~` and `~~` as infix aliases of
`band_has(band64, i64)` with the same GiST strategy as `~=` in `band_ops`.

**Array operators** ([extensibility.md §4.2.2](extensibility.md)). The `layouts`
fixture overloads `band_has` and `~=` with an `i64[]` right operand. A value
matches any non-NULL band in the array. The GiST strategy admits a bound if
any such band lies between its endpoint bands. The `wordset` GIN class adds
`?| (wordset, text[])` via `wordset_any`, with commutator `|? (text[], wordset)`
via `wordset_any_rev`. It searches for any nonempty, non-NULL word. The prefix
`%% wordset` calls `wordset_words`, returning the nonempty words as `text[]` in
input order, duplicates included. The function `wordset_matrix(wordset)`
exercises checked construction of a two-dimensional `text[]`. Each row holds
a word and its successor, with SQL NULL after the last word. Row and column
lower bounds are 0 and −1. An empty input produces the empty array.
All five functions are strict and immutable.
See `types/host_array_operators_jed.test` for the shared cases.

The strict, immutable, nontrapping `band_distance(band64, band64)` function implements
the self-commuting `<^>` operator. It returns the absolute difference after conversion
of each argument to f64. For `band_ops` the lower bound is the distance to its
[min,max] interval, converting endpoints in the same way. For `band_eq_ops`
prepare returns no bound function, exercising exhaustive recheck.
The self-commuting `<#>` operator calls `band_nullable_distance(band64, band64)`,
which gives NULL if either value is zero and otherwise gives the same distance.
Only `band_ops` lists it, using the same lower bound.

The default `band_ops` declares canonical union for its min/max encoding and
also supports equality. The additional `band_eq_ops` supports only
equality. Its leaf is `0x01` followed by the eight key bytes, and its union is always `0x00`.
The consistent test admits every interior bound and tests the exact key at a leaf.
It leaves canonical union disabled because union changes even a singleton cover.
The distinct encodings exercise per-key selection in `types/host_named_gist_opclass_jed.test`.

Two `varbytes` types exercise §2.3's kinds:

| Type | Kind | Text form |
|---|---|---|
| `icase` | custom key: the body with ASCII `A`–`Z` lowered, so `'Abc' = 'aBC'` and `'a' < 'B'` | any text, kept as written (the body is its UTF-8) |
| `opaque` | not comparable | any text, kept as written |

`lower(icase)` → `icase` (immutable) lowers the body's ASCII letters: a host overload of the
built-in `lower`, reached when its resolver declines (extensibility.md §4.2).

Two types exercise §2.5's class rules, one per lane value (layout-classes.md §13.7 7i item 8):

| Type | Class | Typmod and class rule | Text form |
|---|---|---|---|
| `tag` | `varbytes` | one modifier `n`, `1 … 255` (else `22023` *length for type tag must be between 1 and 255*); output `(n)`; class `bytes(n)`; apply: a shorter value is padded with spaces to `n` bytes, a longer one cut to `n` when explicit or when every byte past `n` is a space, else `22001` *value too long for type tag(n)*, as `char(n)` | printable ASCII (`0x20` … `0x7E`), kept as written (`22P02` otherwise) |
| `scaled` | `int64` | one modifier `p`, `1 … 18` (else `22023` *precision for type scaled must be between 1 and 18*); output `(p)`; class `int16` for `p ≤ 4`, `int32` for `p ≤ 9`, `int64` otherwise; apply: `22003` *value out of range for type scaled(p)* when the absolute value is `10^p` or more, the value unchanged otherwise, in every context | as `ord64` |

A `tag` or `scaled` without a typmod is the registered class's. Neither has functions or casts of
its own: the I/O casts reach them.

Two types exercise §2.5's typmods, one per apply form:

| Type | Class | Typmod | Text form |
|---|---|---|---|
| `bounded` | `varbytes` | one modifier `n`, `1 … 1000` (else `22023` *length for type bounded must be between 1 and 1000*); output `(n)`; apply: a value longer than `n` characters is truncated to `n` when explicit, else `22001` *value too long for type bounded(n)* | any text, kept as written |
| `step64` | `int64` | one modifier `n`, `1 … 1000000` (else `22023` *step for type step64 must be between 1 and 1000000*); output `(n)`; apply: the value rounded toward zero to a multiple of `n` (`v - v % n`, the remainder taking `v`'s sign) in every context, which cannot overflow | as `ord64` |

with the functions `step64(i64)` and `step_value(step64)` → `i64`, and the casts `i64 → step64`
assignment and `step64 → i64` explicit, as `ord64`'s.

Two `int64` types exercise §2.5's typmod input and §5.1's session-reading input:

| Type | Class | Input | Text form |
|---|---|---|---|
| `ticks` | `int64` | a count of seconds; one modifier `u`, `1 … 86400` (else `22023` *unit for type ticks must be between 1 and 86400*), output `(u)`; apply: cut toward zero to a multiple of `u`; **typmod input**: the text is a count of units, `N` read as `N × u` (`22003` *value out of range for type ticks* past `i64`) | an optional `-` and ASCII digits (`22P02` otherwise, `22003` past `i64`); output `Ns` |
| `zstamp` | `int64` | seconds since 1970-01-01 00:00:00 UTC; **session-reading input**: `N` that instant (reads nothing), `N local` the instant whose wall clock in the session zone is `N` (two `TimeZoneOffset` reads), `now` the transaction clock floored to the second, `N coll` `N` after a `Collation` read | as `ticks`, then optionally ` local` or ` coll`, or exactly `now` (`22P02` otherwise); output `@N` |

and two `int64` types name the precision codecs (§2): `isots` (`timestamp_io`) and `isotstz`
(`timestamptz_io`).

One type per class §2.1 opens in `format_version` 83 (corpus `types/host_class_lanes_jed.test`,
capability `host.class_lanes`; *every core*):

| Type | Class | Text form |
|---|---|---|
| `celsius` | `float64` | its own input and output: a float literal (`f64`'s spellings) then an optional `C`; output the shortest round trip then `C` (`21.5C`) |
| `kelvin` | `float32` | `f32`'s, through `float32_io` |
| `money2` | `decimal` | `decimal`'s, through `decimal_io`, with its `(p,s)` typmod |
| `lapse` | `interval` | `interval`'s, through `interval_io`, with its precision typmod `(p)` |
| `doc` | `jsonb` | `jsonb`'s, through `jsonb_io` |
| `tod` | `int64` | `time`'s, through `time_io`, with its precision typmod and stored range (0 … 24:00:00; a stored value outside it `XX001`, corpus `storage/malformed_host_time_value_jed.test`) |

One more `varbytes` type exercises §2.4, §5.2 and §5.3 beside a built-in type:

| Type | Category | Text form |
|---|---|---|
| `label` | `S` (string), not preferred | any text, kept as written |

with the function `label_text(label)` → `text` (the text as written) and the **implicit** cast
`label → text` via `label_text`, so a `label` unifies with `text` as `varchar` does in PostgreSQL
(`COALESCE(label_col, text_col)` is `text`) and fills a built-in `text` slot (`length(label_col)`).

Six functions are registered with **lane kernels** ([extensibility.md §4.2.1](extensibility.md)
*Lane kernels*) and no other kernel, one or more per lane form, so the corpus drives every form
through the prefetch sites:

| Function | Lanes | Result |
|---|---|---|
| `lane_scale(i64, i32)` → `i64` | `int64`, `int32` | the product; on overflow the kernel fails at that row with `22003` *lane_scale out of range* |
| `lane_ord(ord16)` → `i16` | `int16` | the value negated (`-32768` is `22003` *lane_ord out of range*) |
| `lane_flip(hex8)` → `hex8` | `bytes(8)` | the bytes in reverse order |
| `lane_tag(label, bool)` → `label` | `varbytes`, `bool` | the text with ASCII letters raised when the flag is true, lowered when false |
| `lane_flag_not(flag)` → `flag` | `bool` (a `bool`-class host type) | the value negated |
| `lane_ratio(f32, f64)` → `f64` | `float32`, `float64` | the first divided by the second, in `f64`; a zero divisor fails at that row with `22012` *division by zero* |

All six are immutable and cross-core, as the extension's other functions are, so they prefetch.

Six **aggregates** ([extensibility.md §4.2.3](extensibility.md)) cover the folding rules, each
with the default cost of 1:

| Aggregate | Step | State, initial | Result |
|---|---|---|---|
| `ord_sum(ord64)` → `ord64` | row: the sum; on overflow `22003` *ord64 out of range* | `ord64`, none (the first value) | the state |
| `sum(ord32)` → `ord64` | row: the sum, as `ord_sum` | `ord64`, `#0` | the state (a built-in name, overloaded) |
| `lane_sumsq(i64)` → `i64` | lane: the sum of squares; on overflow `22003` *lane_sumsq out of range* at that row | `i64`, `0` | the state |
| `hex_xor(hex8)` → `hex8` | lane: the bytewise XOR | `hex8`, none | the state |
| `label_join(label)` → `text` | row: the state, then `,` when the state is not empty, then the value | `label`, `''` | `[` the state `]`, as `text`; order-dependent |
| `sum_until_neg(i64)` → `i64` | row: NULL for a negative value, else the sum; on overflow `22003` *sum_until_neg out of range* | `i64`, `0` | the state |

They are registered after the lane functions, each with the component id of the extension's
functions (`jed.example/layouts/<name>(<argument types>)`, e.g. `jed.example/layouts/sum(ord32)`).

Nine **context functions** ([extensibility.md §4.2.4](extensibility.md); corpus
`types/host_context_jed.test`) exercise the kernel context, a non-strict registration and a
size-scaled cost. They are registered after the aggregates, in this order, each with the
extension's component id and the default static cost of 1:

| Function | Kernel | Declared | Result |
|---|---|---|---|
| `ord_or_zero(ord64)` → `ord64` | lane | immutable, **non-strict** | the value; `#0` for NULL (read from the lane's NULL mask) |
| `ctx_burn(i64)` → `i64` | batch | immutable | `n`, after charging the meter one unit `n` times, each charge guarded (`54P01` part-way) |
| `ctx_reserve(i64)` → `i64` | row | immutable | `n`, after reserving `n` scalar bytes (`54P04` past `max_scalar_bytes`) |
| `zone_offset(timestamptz)` → `i64` | batch | **stable** | the session zone's UTC offset at the instant, in seconds east (one `timezone` unit) |
| `random_i64()` → `i64` | row | **volatile** | eight bytes of the random source, read big-endian as an `i64` |
| `zone_offset_immutable(timestamptz)` → `i64` | batch | immutable | `zone_offset`'s kernel; its read of the zone fails with `38004` |
| `sized_len(text)` → `i64` | batch | immutable, **size cost 1** | the text's length in bytes |
| `ctx_session_count()` → `i64` | row | volatile | increments a lazy session counter, starting at 1 |
| `ctx_session_immutable()` → `i64` | row | immutable | reading that same key fails with `38004` |

Fourteen **engine-kernel functions** ([extensibility.md §4.2.5](extensibility.md); corpus
`types/host_engine_kernels_jed.test` and `types/host_aggregate_overloads_jed.test`) name an engine kernel instead of supplying a callback. They are
registered after the context functions, in this order, each with the extension's component id and
no declared fact except where the table says so (each takes its kernel's facts):

| Function | Engine kernel | Declared |
|---|---|---|
| `ord_plus(ord64, ord64)` → `ord64` | `int64_add` | |
| `ord_minus(ord64, ord64)` → `ord64` | `int64_sub` | |
| `ord_quot(ord64, ord64)` → `ord64` | `int64_div` | |
| `ord_negate(ord64)` → `ord64` | `int64_neg` | |
| `ord_magnitude(ord64)` → `ord64` | `int64_abs` | |
| `ord16_plus(ord16, ord16)` → `ord16` | `int16_add` | |
| `i64_plus(i64, i64)` → `i64` | `int64_add` | |
| `ord_from_sum(i64, i64)` → `ord64` | `int64_add` | |
| `shout(text)` → `text` | `text_upper` | |
| `glue(text, text)` → `text` | `text_concat` | |
| `clip(text)` → `text` | `text_btrim` | |
| `ord_plus_restated(ord64, ord64)` → `ord64` | `int64_add` | restates the kernel's facts: immutable, traps, strict, no equality preservation (a registration may restate a fact, never change it) |
| `magnitude(family:float)` → `promoted` | `float_abs` | (a family slot: an `f32` argument computes at `f32`, any other float-family argument at `f64`) |
| `ord_sum(ord64, ord64)` → `ord64` | `int64_add` | shares its name with the unary aggregate ([D10](builtin-registration.md), `types/host_aggregate_overloads_jed.test`) |

Then seven **engine-kernel aggregates** ([builtin-registration.md](builtin-registration.md) §8 item
12 (a); corpus `types/host_engine_aggregates_jed.test`), `NewEngineKernelAggregate` registrations in
this order, each with the extension's component id and its kernel's facts:

| Aggregate | Engine kernel |
|---|---|
| `ksum(ord64)` → `decimal` | `int64_sum` |
| `kspread(ord64)` → `decimal` | `integer_var_pop` |
| `kcount(*)` → `i64` | `star_count` |
| `kcount("any")` → `i64` | `any_count` |
| `kmin(anyelement)` → `anyelement` | `any_min` |
| `kgather(anyelement)` → `anyarray` | `any_array_agg` |
| `kglue(text, text)` → `text` | `text_string_agg` |

Then four operators over them, in this order: `+ (ord64, ord64)` → `ord_plus` (its own commutator),
`- (ord64, ord64)` → `ord_minus`, `/ (ord64, ord64)` → `ord_quot`, and `+ (ord16, ord16)` →
`ord16_plus` (its own commutator).

Last, thirteen **generic-signature functions** ([extensibility.md §4.2.6](extensibility.md); corpus
`types/host_signature_jed.test`), row kernels registered in this order, each immutable with the
extension's component id:

| Function | Kernel |
|---|---|
| `fam_double(family:integer)` → `same_as_input` | `2n`; past `i64` `22003` *bigint out of range* (a narrower width's overflow is the result check's) |
| `fam_double(i32)` → `text` | `exact n` |
| `fam_max(family:integer, family:integer)` → `promoted` | the larger |
| `same(anyelement)` → `anyelement` | the argument |
| `first_elem(anyarray)` → `anyelement` | the first element in storage order; NULL for an empty array |
| `pick(anycompatible, anycompatible)` → `anycompatible` | the first argument |
| `append_to(anycompatiblearray, anycompatible)` → `anycompatiblearray` | a one-dimensional array of the elements then the second argument |
| `range_lo(anyrange)` → `anyelement` | the lower bound; NULL when unbounded below or empty |
| `enum_text(anyenum)` → `text` | the label |
| `enum_first(anyenum, anyenum)` → `anyenum` | the first argument |
| `arr_total(i64[])` → `i64` | the sum of the non-NULL elements (wrapping, never reached by the corpus) |
| `span_len(int8range)` → `i64` | upper minus lower; NULL when either is unbounded or the range empty |
| `words(text)` → `text[]` | the text split on runs of white space (Go `strings.Fields`: ASCII space, tab, newline, CR, VT, FF and the Unicode spaces), as a one-dimensional array; `{}` for none |

Last, nine **call-notation functions** ([extensibility.md §4.2.7](extensibility.md); corpus
`types/host_call_notation_jed.test`), row kernels registered in this order, each immutable with the
extension's component id (`componentOf(name, argument types)`):

| Function | Notation | Kernel |
|---|---|---|
| `greet(text, text, text)` → `text` | names `name`, `greeting`, `punct`; defaults `'hello'`, `'!'` | `greeting ‖ ', ' ‖ name ‖ punct` |
| `span_days(i32, i32)` → `i64` | names `weeks`, `days`; defaults `0`, `0` | `7 × weeks + days` |
| `dflt(i64)` → `text` | — | `one` |
| `dflt(i64, i64)` → `text` | default `10` | `two ` and the second argument |
| `total(i64[])` → `i64` | `VARIADIC` | the sum of the non-NULL elements |
| `joined(text, anyarray)` → `text` | names `sep`, `items`; `VARIADIC` | the non-NULL elements' output texts joined by `sep` |
| `first_of(anycompatiblearray)` → `anycompatible` | `VARIADIC` | the first element; NULL for an empty array |
| `one_or_many(i64)` → `text` | — | `one` |
| `one_or_many(i64[])` → `text` | `VARIADIC` | `many ` and the element count |

### 11.2 The test extension: `tiers`

A third extension, `tiers` (Go `impl/go/hostext/tiers`, Rust `jed::hostext::tiers`, TS
`impl/ts/src/hostext/tiers.ts`), exercises component order ([builtin-registration.md](builtin-registration.md)
D1, §8 item 10; corpus `types/host_component_order_jed.test`, capability `host.component_order`). It
registers two extension-level components, `jed.example/tiers-early` and then
`jed.example/tiers-late`, which overload the same names. It registers no types and sets no
function component identity. Every function is a row kernel, immutable, **non-strict** (so a NULL
argument still shows which overload ran) and of cost 1, returning a fixed `text` tag whatever its
arguments.

| Component | Function | Tag |
|---|---|---|
| `jed.example/tiers-early` | `tier_pick(i64)` | `early i64` |
| | `tier_exact(i64)` | `early i64` |
| | `tier_amb(i32)` | `early i32` |
| | `tier_amb(i64)` | `early i64` |
| | `tier_tie(i32, i64)` | `early i32,i64` |
| | `tier_lr(i32, i64)` | `early i32,i64` |
| | operator `<~> (i32, i64)` via `tier_lr` | |
| `jed.example/tiers-late` | `tier_pick(text)` | `late text` |
| | `tier_exact(i32)` | `late i32` |
| | `tier_amb(text)` | `late text` |
| | `tier_tie(i64, i32)` | `late i64,i32` |
| | `tier_rl(i64, i32)` | `late i64,i32` |
| | operator `<~> (i64, i32)` via `tier_rl` | |

Each component's registrations are made in the order listed.

## 12. Follow-ons

[layout-classes.md](layout-classes.md) (decided 2026-12-06) absorbs several of these. Its step 2
is built (§2.1: host types of class `int*` and `bytes(n)`), and its step 7d (class `bool`); it makes §1's byte equality the
default instead of the rule and sets the goal that a built-in scalar type is a preloaded host
type. This doc describes what is built and is edited as each step of that design lands.

- A float-, decimal-, interval- or jsonb-class type with a GiST opclass of its own; GIN
  (`jsonb_ops`) over a `jsonb`-class type; a `decimal`-class column in `numeric(p,s)`'s fixed slot,
  its typmod packing recorded in the type directory (§2.1, a format change).
- A registered cast to `boolean` where a boolean is needed (`WHERE`, `HAVING`, `ON`, `CHECK`,
  `CASE WHEN`, `FILTER`, the connectives): PostgreSQL's `coerce_to_boolean` applies an assignment
  or implicit cast there, jed applies none (§2.1, [layout-classes.md §13.7](layout-classes.md) 7d
  item 3), so such a host value is `42804` until converted explicitly.
- The other equality/order combinations of layout-classes.md §4 (equality without order; custom
  order over class equality), custom keys and non-comparable types on the fixed-width classes, and
  host `equal`/`hash`/`compare` methods as fast paths beside a custom key (§2.3), each when a type
  needs one.
- §5.3's unification of two different composite or range types containing host types keeps the
  built-in rule (PostgreSQL has no implicit cast between two composite or range types either).
- An unknown argument beside a typed argument that needs a coercion into a host function's slot:
  `set_masklen('10.0.0.0/8', 16)` (an `i64` constant for the `i32` slot) is `42883`, where
  PostgreSQL selects `set_masklen(inet, integer)`.
- Built-in opclass names in `CREATE INDEX`.
- A declared per-type cost for input/output; the §9 cost-admission gate for host types.
- Separate storage and semantic versions, so a semantic bump invalidates indexes but not values.
- Prefix host operators (PostgreSQL's `~inet`).
