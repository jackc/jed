<script>
	import CodeTabs from '$lib/components/CodeTabs.svelte';
</script>

<svelte:head>
	<title>Host types — jed</title>
	<meta name="description" content="Register your own scalar types, casts, operators and GiST operator classes on the Environment. A type stores like bytea by default, or claims an integer, boolean or fixed-width bytes layout and then stores, indexes and costs exactly like i16/i32/i64, boolean or uuid. Values work in keys, arrays, composites and indexes. Each core ships PostgreSQL's inet and cidr as an example." />
</svelte:head>

# Host types

A host can add its own **scalar types** to jed, alongside [host functions](../host-functions/). A
host type is a name, a text **input** that turns a string into a canonical byte string (the
*body*), and a text **output** that turns a body back into text. jed stores the body, and two
values are equal, and sort, by their bodies' bytes. So a host type works everywhere a built-in type
does: columns, `NOT NULL`, `DEFAULT`, `CHECK`, `PRIMARY KEY`, `UNIQUE`, B-tree indexes, foreign
keys, arrays (`inet[]`), composite fields and domains. A comparison or `IN` list on a host-typed key
seeks the index as it would for a `bytea` key, and a host function or cast registered `immutable`
is evaluated once when its arguments are constants.

For the examples below, save [`issue-tracker.sql`](../../sample-database/) in your working
directory. Each program loads its own in-memory copy, then adds a table that uses the new
type. For example, `team_route` gives each team a network and gateway.

In Node.js, save the registration module under the filename in its first comment.
Put the Node application code in a separate file in the same directory, remove the
leading `//` from each line and run that file.

On the same environment builder, a host also registers:

- **Casts** between its types and other types, as implicit, assignment or explicit casts, each
  computed by a registered host function or directly by one of jed's integer conversion kernels
  (`int16_to_int64`, …). Every host type also casts to and from `text` through its output and
  input. One of the two types must be registered by the same component as the cast
  ([component order](../host-functions/#extensions-component-order)): a cast between two built-in
  types, or over another extension's type, is `42501`, so jed's own types convert the same way in
  every application. An implicit cast declares
  a **coercion cost** (default 10): when a call could reach two overloads through implicit casts,
  the cheaper conversion wins, so a widening chain declared at 1 per step resolves to the nearer
  type instead of being ambiguous. Registering a pair that already has a cast is `42710`.
- **Operators** bind a binary or prefix symbol to a registered host function.
  Each operand and the result can be a scalar or an array with a fixed element
  type. Use the same type names as the function registration, including the
  brackets in `text[]` or `inet[]`. The operator uses the function's conversions,
  NULL handling and result checks. For example, an `i32[]` argument can widen
  to `i64[]`. A polymorphic declaration such as `anyarray` still requires a
  [named function call](../host-functions/#generic-signatures).

  The symbol is one of jed's existing operators (`&&`, `<<`, `+`, `||`, …) or any new one that reads
  as a single operator token (`<<=`, `>>=`, `<->`, `#`, up to 63 characters; see
  the operator tokens section of the Querying page). A new symbol parses at the
  "any other operator" precedence, like `||`. A symbol that is not one operator token is `42601`.
  Comparisons and the pattern symbols `~*`, `!~`, `!~*`, `~~*`, `!~~` and `!~~*` are closed
  to binary overloads (`0A000`).

  You can register **infix `~` and `~~`** for predicates. At least one operand type must be
  host-defined (`0A000` otherwise) and the function must return `boolean` (`42P13` otherwise).
  Use a typed operand in the query, for example `gateway ~ '10.1.0.1'::inet` in the example below.
  Two string literals still use regular-expression matching for `~`. Keyword `LIKE`,
  `SIMILAR TO` and the SQL `CREATE OPERATOR` restrictions stay the same.

  Go `NewHostPrefixOperator(symbol, function, operand)` (Rust
  `HostOperator::prefix`, TypeScript `prefix: true`) registers a **prefix** operator such as PostgreSQL's `~inet`: the symbol is
  `-` or any operator that can stand before its operand (`~`, `!!`, `@-`; not `+` or `*`, `0A000`), it
  may declare a negator and a selectivity class when it returns `boolean`, and it may not declare a
  commutator (`42P13`).

  An operator may also declare PostgreSQL's operator facts. In Go it is built with
  `NewHostOperator(symbol, function, left, right)` and passed to `RegisterOperator`; Rust builds a
  `HostOperator::new(…)` with `.commutator(…)`, `.negator(…)` and `.selectivity(Selectivity::Match)`,
  and TypeScript adds `commutator`, `negator` and `selectivity: "match"` to the `registerOperator`
  object:
  - `.WithCommutator(sym)` names the operator over `(right, left)` that gives the same answer with
    its operands swapped (`<<` and `>>` for `inet`). With it, `'10.0.0.0/8'::inet >> addr` uses a
    GiST index the way `addr << '10.0.0.0/8'` does. The commutator must be registered first (or be
    the operator itself, over one type); registering the second operator of a pair links both.
  - `.WithNegator(sym)` names the boolean operator over `(left, right)` that is its `NOT`.
  - `.WithSelectivity(jed.SelectivityMatch)` (or `SelectivityMatching`) tells the planner the
    condition keeps few rows: 1/200 or 1/100 of a table, against the default 1/3. It changes plan
    choice, never results.

  A contradictory declaration is `42P13` (an operator as its own negator, a negator or selectivity
  class on an operator that does not return boolean, a commutator already paired with another
  operator) and a missing commutator or negator is `42883`. jed trusts what is declared: a wrong
  commutator can make an index scan miss rows.
- **GiST operator classes** that let `CREATE INDEX … USING gist` accelerate some of those
  operators. The host supplies a leaf key, a `union` of two bounds and a `consistent` test; the
  tree, its splits and its pages are jed's. Every candidate row is rechecked with the operator, so
  a lossy `consistent` costs work, never a wrong row. A `varbytes` or `bytes(n)` type's routines
  see its body; an integer- or `bool`-class type's see its key bytes (big-endian with the sign bit
  flipped; one byte `0`/`1`). The opclass carries a component identity and version (by default the
  type's), recorded with each GiST index that uses it: reopen with another one and the index is
  skipped by reads and refuses writes (`XX002`) until `REINDEX` rebuilds it. The opclass may also
  list the type's own `=` (Go `{Symbol: "=", Right: <the type>}`, Rust `HostGistOperator { symbol:
  "=", right: <the type> }`, TypeScript `{ symbol: "=", right: <the type> }`), which then serves
  `col = q` and `EXCLUDE (col WITH =)`.

  To skip unrelated branches during a delete or update, a class can opt in with
  Go `CanonicalUnion`, Rust `canonical_union` or TypeScript `canonicalUnion`.
  Set it to true only when merging a nonempty parent bound with **any leaf
  below it** always reproduces the exact parent bytes. A common prefix has
  this property. Adding an address that already shares the prefix leaves it
  unchanged. The default is false. An incorrect promise can leave an obsolete
  entry in the index.

  A class can also accelerate a **function call**. Register its name, full argument types,
  zero-based indexed positions and a prepare callback in Go `PredicateBounds`, Rust
  `predicate_bounds` or TypeScript `predicateBounds`. The function must belong to the
  type's component and be strict, immutable, non-variadic and boolean. For example, in
  `inet_same_family(gateway, $1)` either argument can be the indexed key. Once per lookup
  the callback gets the indexed position and the remaining arguments, in signature order
  and converted to the declared types. A NULL argument skips the lookup.

  Return a function that accepts any bound that might contain a match or raise an error.
  Return `nil`, `None` or `null` to let every candidate through. jed always rechecks the
  original predicate. A false negative in this test can lose rows.

  In a join, a single GiST key can be probed once per outer row. The probe may use a
  listed operator, its declared commutator or a registered function predicate. The
  other arguments can be bare columns from earlier relations, mixed with constants
  and parameters. Look for `Index-nested-loop GiST bound` in `EXPLAIN`.

  To support **nearest-neighbor queries**, add an entry to Go `Ordering`, Rust
  `ordering` or TypeScript `ordering` with the operator symbol, right argument type
  and a prepare callback. Use a strict, immutable, non-variadic binary operator whose
  function belongs to the type's component and returns `f64`. For each non-NULL
  lookup, the callback receives the converted probe and returns a function that maps
  a leaf or subtree bound to a **lower bound** on every distance it contains.

  jed checks the original operator on candidate rows. An overestimate can hide a
  nearer row. Return negative infinity if the exact operator could raise an error
  or the distance is unknown. Returning `nil`, `None` or `null` from prepare disables
  pruning for the probe.

  Look for `GiST nearest` in `EXPLAIN` on a single-table query with a positive
  `LIMIT`. Order by the distance operator ascending with NULLs last, optionally
  followed by the ascending primary key. Use a nonpartial, single-key GiST index.
  The key can be a column or a matching expression. When the window extends into
  NULL distances, jed scans in storage order to include rows omitted from the index.
- **A GIN operator class** (Go `RegisterGinOpclass`, Rust `register_gin_opclass`, TypeScript
  `registerGinOpclass`) that lets `CREATE INDEX … USING gin` index a type that is not an array:
  `ExtractValue` (Rust `extract_value`, TypeScript `extractValue`) returns a value's terms and
  `ExtractQuery` (Rust `extract_query`, returning `(terms, GinSearchMode)`; TypeScript
  `extractQuery`, returning `{ terms, mode }`) the terms a row must hold for `col SYMBOL query`,
  with a search mode (Rust `GinSearchMode::Any` / `All` / `Everything`; `"any"`, `"all"` or
  `"everything"` in TypeScript) — any of them, all of them, or
  everything (the index cannot narrow the query). jed sorts and deduplicates the terms and rechecks
  every candidate with the operator. The opclass is recorded with the index like a GiST one.

For both GiST and GIN, a scalar key can take an array as a search argument.
For example, a dictionary type might register `?|` to test for any of several
keys. Declare `text[]` as the right operand in both the operator and the
operator class. A `text` entry would select a different overload.

Like functions, types are part of the immutable `Environment`, never written to the file. The file
records each type's name, component identity, version and layout class where it is used.

## Layout classes

By default a host type's body is variable-length bytes, stored, keyed and costed as a `bytea`. A
host may instead register the type with a fixed **layout class**, and the type then takes every
storage rule, plan and cost of the built-in type of that class:

| Class | Stored, keyed and indexed like | Host code sees (Go / Rust / TS) |
|---|---|---|
| `varbytes` (default) | `bytea` | `[]byte` / `Vec<u8>` / `Uint8Array` |
| `int16`, `int32`, `int64` | `i16`, `i32`, `i64` | `int64` / `i64` / `bigint` |
| `bool` | `boolean` | `bool` / `bool` / `boolean` |
| `bytes(n)`, `1 ≤ n ≤ 255` | `n` raw bytes (`bytes(16)` is byte-for-byte a `uuid`) | `[]byte` / `Vec<u8>` / `Uint8Array` |
| `float32`, `float64` | `f32`, `f64` | `float64` / `f64` / `number` |
| `decimal` | `decimal` | `jed.Decimal` / `Decimal` / `Decimal` |
| `interval` | `interval` | `jed.Interval` / `Interval` / `Interval` |
| `jsonb` | `jsonb` | `jed.JSONNode` / `JsonNode` / `JsonNode` |

An integer-class type orders numerically, and a primary-key lookup, range scan or `ORDER BY … LIMIT`
on it plans and costs as it would on an `i64` key. A `bool`-class type orders false before true and
stores one byte per value, as `boolean` does. A type of class `int*`, `bool` or `bytes(n)` without a
GiST operator class of its own (an `int*` or `bool` type may register one) can still be indexed `USING gist` for `=` and used in
`EXCLUDE (col WITH =)`, as the built-in integers, `boolean` and `uuid` can. An array of any host type takes a
GIN index (`array_ops`), as an array of the built-in type of its class does.

The built-in `uuid` is itself a type of class `bytes(16)` that every Environment has preloaded: it
runs on the same path as a host type, so a host type of that class behaves exactly as `uuid` does.
Its name stays reserved (registering a type named `uuid` is `42710`), it keeps its own functions and
its `bytea` casts, and the API still reads and binds it as a uuid, not as a host value.

| | Go | Rust | TypeScript |
|---|---|---|---|
| integer type | `jed.NewHostIntType(name, component, jed.HostInt64, input, output)` | `HostType::new_int(name, component, HostIntClass::Int64, input, output)` | `{ …, class: "int64" }` |
| `bytes(n)` type | `jed.NewHostBytesType(name, component, n, input, output)` | `HostType::new_bytes(name, component, n, input, output)` | `{ …, class: "bytes(16)" }` |
| build an integer value | `t.IntValue(v)`, `jed.HostIntValue(name, v)` | `t.handle().int_value(v)`, `Value::host_int(name, v)` | `hostIntValue(name, v)` |
| read an integer value | `v.HostInt()` | `v.as_host_int()` | `v.int` |
| `bool` type | `jed.NewHostBoolType(name, component, input, output)` | `HostType::new_bool(name, component, input, output)` | `{ …, class: "bool" }` |
| build a `bool` value | `t.BoolValue(v)`, `jed.HostBoolValue(name, v)` | `t.handle().bool_value(v)`, `Value::host_bool(name, v)` | `hostBoolValue(name, v)` |
| read a `bool` value | `v.HostBool()` | `v.as_host_bool()` | `v.bool` |
| input and output from a type codec | `jed.NewHostCodecType(name, component, "date_io")`, `jed.EngineCodecs()` | `HostType::new_codec(name, component, "date_io")`, `jed::engine_codecs()` | `{ name, componentId, codec: "date_io" }`, `engineCodecs()` |

<CodeTabs topic="host-type-classes" />

**Float, decimal, interval and jsonb classes.** A type of one of these classes holds
the built-in value of its class and takes everything that value's storage gives the built-in type:
its bytes, keys, equality and order by value (`1.5 = 1.50`, `-0.0 = 0.0`, `NaN` greatest, an
interval's 30-day months), hashing, statistics and estimates. It is still its own type: no float,
`numeric`, interval or JSON operator, function or cast applies to it, only its I/O casts and what
the host registers. A float or interval class can be indexed `USING gist` for `=`; a `decimal`
class cannot (as `numeric` cannot), and a `jsonb` class takes no key, B-tree or GIN index (`0A000`).
It may take a typmod in its own form, but no class rule, typmod input or session input.

| | Go | Rust | TypeScript |
|---|---|---|---|
| float type | `jed.NewHostFloatType(name, component, jed.HostFloat64, input, output)` (or `jed.HostFloat32`, whose values round to binary32), input `func(string) (float64, error)`, output `func(float64) string` | `HostType::new_float(name, component, HostFloatClass::Float64, input, output)` (or `HostFloatClass::Float32`), input `Fn(&str) -> Result<f64>`, output `Fn(f64) -> String` | `{ …, class: "float64", input, output }` (or `"float32"`), input `(text: string) => number`, output `(v: number) => string` |
| decimal, interval, jsonb type | `jed.NewHostDecimalType(name, component, input, output)` (in `jed.Decimal`), `jed.NewHostIntervalType` (`jed.Interval`), `jed.NewHostJSONBType` (`jed.JSONNode`) | `HostType::new_decimal(name, component, input, output)` (in `Decimal`), `HostType::new_interval` (`Interval`), `HostType::new_jsonb` (`JsonNode`) | `{ …, class: "decimal", input, output }` (in `Decimal`), `class: "interval"` (`Interval`), `class: "jsonb"` (`JsonNode`) |
| a typmod | `t.WithFloatTypmod(in, out, apply)`, `WithDecimalTypmod`, `WithIntervalTypmod`, `WithJSONBTypmod` | `t.with_float_typmod(in, out, apply)`, `with_decimal_typmod`, `with_interval_typmod`, `with_jsonb_typmod` | `typmod: { in, out, apply }`, `apply` over the class's value |
| build a value | `t.FloatValue(f)`, `t.DecimalValue(d)`, `t.IntervalValue(iv)`, `t.JSONBValue(n)`, or `jed.HostFloatValue(name, f)`, … | `t.handle()`'s `float_value(f)`, `decimal_value(d)`, `interval_value(iv)`, `jsonb_value(n)`, or `Value::host_float(name, f)`, … | `hostFloatValue(name, f)`, `hostDecimalValue`, `hostIntervalValue`, `hostJsonbValue` |
| read a value | `v.HostFloat()`, `v.HostDecimal()`, `v.HostInterval()`, `v.HostJSONB()` | `v.as_host_float()`, `as_host_decimal()`, `as_host_interval()`, `as_host_jsonb()` (`None` for another value) | `hostFloat(v)`, `hostDecimal(v)`, `hostInterval(v)`, `hostJsonb(v)` (`null` for another value) |

An integer-class type may also register `t.WithStoredRange(func(v int64) bool)` (Rust
`.with_stored_range(|v: i64| …)`, TypeScript `storedRange: (v: bigint) => boolean`): a value read
from the file that it rejects is a corrupt file (`XX001`), as a `time` past `24:00:00` is.

<CodeTabs topic="host-class-lanes" />

**A type codec instead of input and output.** A type may take its text input and output from one of
the named codecs jed's own types register with — `int16_io`, `int32_io`, `int64_io`, `bool_io`,
`date_io`, `bytea_io`, `uuid_io`, `timestamp_io` and `timestamptz_io` are offered to a host, and also
`time_io`, `float32_io`, `float64_io`, `decimal_io`, `interval_io` and `jsonb_io`. Its class is the codec's (`date_io` is
`int32`), and it reads and writes text exactly as that built-in type does, errors included, but it
is still its own type: no function, operator or cast of `date` applies to it. An unknown codec is
`42883` at registration; a codec not offered (`text_io` or `json_io`, whose output is not defined
for every byte string) is `0A000`. A codec with a typmod brings it: a type naming `timestamp_io`
takes `(p)` as `timestamp` does, one naming `decimal_io` `(p,s)` as `numeric` does (a table column
declared `(p,s)` with `p` up to 38 is then stored in `numeric(p,s)`'s fixed-width slot, taking the
same space and costs, and the file records it, so it still opens without the registration), and one naming
`interval_io` a precision `(p)` (a host type name takes no `DAY TO SECOND` qualifier). A type
naming `time_io` holds `time`'s values up to `24:00:00`, and a stored value past that range is
read as a corrupt file (`XX001`). A
type naming `timestamptz_io` reads text without an offset in the session time zone and shows its
values in it, so, as for `timestamptz`, its input and its cast to text are STABLE.

When the codec has no modifier, the host can provide one. For example, a type based on
`bytea_io` can limit the number of bytes after decoding. A second modifier on a codec that
already provides one, or a replacement input function, fails registration with `22023`.

**A `bool` type is not `boolean`.** It has `boolean`'s bytes, keys, indexes and costs, but `WHERE`,
`HAVING`, `ON`, `CHECK`, `CASE WHEN`, `FILTER` and `AND`/`OR`/`NOT` take only a real `boolean`, and
answer `42804` for it, as they do for any other non-boolean value: compare it (`WHERE taxed = 'yes'`)
or convert it explicitly through a registered cast or a function. A registered cast to `boolean` is
not applied there implicitly. A `bool` type takes no type modifier.

The engine checks every value that enters: an integer outside the class's range is `22003`, a
`bytes(n)` value of another length is `22000`, and a value built in another class's form (an
integer for a `bool` type, a boolean for an integer type) is `22000`. Changing a type's class is a layout change: a file
written with the old class opens, and the type is unavailable until the old class is registered
again (below).

## Custom keys and non-comparable types

Comparing by the body's bytes is the default. A `varbytes` type whose values are equal without
having equal bodies registers a **key**: a function from a body to bytes, and jed compares, groups,
joins and indexes the type by its key, as the built-in `bpchar` compares without its trailing
spaces. Each value still renders from its own body. A type with no meaningful equality at all
registers as **not comparable**, and then answers like `json`: `=`, `<`, `ORDER BY`, `DISTINCT`,
`GROUP BY`, `MIN`/`MAX` and a window's `PARTITION BY` over it are `42883`, and a primary key,
`UNIQUE` or B-tree index over it is `0A000`.

| | Go | Rust | TypeScript |
|---|---|---|---|
| custom key | `t.WithKey(key)` | `.with_key(key)` | `{ …, key }` |
| not comparable | `t.NotComparable()` | `.not_comparable()` | `{ …, comparable: false }` |

A key cannot fail, and the host writes no decoder for it. Changing a type's kind is a layout change,
as changing its class is. Bump the type's version whenever a change to the key would invalidate
stored indexes. This includes [indexes on functions](../host-functions/#backing-an-index)
whose concrete result type supplies the key.

<CodeTabs topic="host-type-keys" />

## The inet example

Each core ships PostgreSQL's `inet` and `cidr` network address types as an example extension, built
only on the public API: Go `hostext/inet`, Rust `jed::hostext::inet`, TypeScript `hostext/inet`.
It registers the two types with PostgreSQL's input and output rules, the network functions
(`masklen`, `network`, `broadcast`, `host`, `netmask`, `set_masklen`, `inet_merge`, `abbrev`, …),
the casts, the operators `<<` `<<=` `>>` `>>=` `&&` and inet arithmetic, and the `inet_ops` GiST
operator class. The example below binds infix `~` to `inet_same_family` so two addresses
match if both are IPv4 or both are IPv6. It also binds `->` to
`gateway_peers(inet, inet[])`. The expression `gateway -> candidates` returns
an `inet[]` of addresses in the gateway's family, skipping NULL elements.

The example adds a second class for gateway addresses. Its illustrative
`<->` operator counts positions where the encoded bytes differ, including missing bytes.
A mismatch in the common prefix of a subtree contributes to every distance below it.
The class uses that count as its lower bound.

Register the default first. The component that owns the type can then register additional
classes with their own operators and bound encodings.

| Class | Go | Rust | TypeScript |
|---|---|---|---|
| Default | `RegisterGistOpclass` | `register_gist_opclass` | `registerGistOpclass` |
| Additional | `RegisterNamedGistOpclass` | `register_named_gist_opclass` | `registerNamedGistOpclass` |

<CodeTabs topic="host-types" />

```sql
CREATE TABLE team_route (id i64 PRIMARY KEY REFERENCES teams(id), net cidr NOT NULL, gateway inet);
CREATE INDEX route_net ON team_route USING gist (net inet_ops);
CREATE INDEX route_gateway ON team_route USING gist (gateway gateway_eq_ops);
CREATE INDEX route_prefix ON team_route USING gist (masklen(net));

-- The routes containing an address, most specific first (the GiST index bounds the scan).
SELECT net, gateway FROM team_route WHERE net >>= '10.1.2.77' ORDER BY masklen(net) DESC;
SELECT id FROM team_route WHERE gateway = '10.1.0.1'::inet;
SELECT id FROM team_route WHERE gateway ~ '10.1.0.1'::inet;
SELECT id FROM team_route ORDER BY gateway <-> '10.1.0.1'::inet, id LIMIT 1;

-- A functional GiST key can use the scalar class of a host function's result.
SELECT id FROM team_route WHERE masklen(net) = 24;
```

Omit the name to use the type's default. A duplicate registration for the same type raises
`42710`. An unknown class raises `42704`. Each key keeps its chosen name when the database
reopens, even if the type has a new default. If a class is missing, restore it before running
`REINDEX`, or recreate the index with a different class.

An `EXCLUDE` constraint may name any operator of the selected GiST class that is its own
commutator:

```sql
CREATE TABLE lease (id i64 PRIMARY KEY REFERENCES teams(id), net inet, EXCLUDE USING gist (net inet_ops WITH &&));
INSERT INTO lease VALUES (1, '10.0.0.0/16');
INSERT INTO lease VALUES (2, '10.0.5.0/24');  -- 23P01: the networks overlap
```

An operator that is not its own commutator (`<<`, whose commutator is `>>`) or that the opclass
does not list is `42809`. The constraint records the operator's function: reopen with another
component or version of it and writes are refused (`XX002`) until `REINDEX` rebuilds the
constraint's index.

## Host values in host code

A host function receives and returns a host value as the pair (type, body):

| | Go | Rust | TypeScript |
|---|---|---|---|
| build by name | `jed.HostValue("inet", body)` | `Value::host("inet", body)` | `hostValue("inet", body)` |
| build from the type | `t.Value(body)` on the registered `*HostType` | `t.handle().value(body)` | — |
| read | `v.HostTypeName()`, `v.HostBody()` | `v.host_type_name()`, `v.host_body()` | `v.type`, `v.body` |

The by-name form looks the type up at every call. A kernel that returns many values should build
them from the type, which looks nothing up per value; the `inet` example does. In TypeScript the
by-name form is already free.

## Literals and resolution

A string literal, `NULL` or an untyped parameter next to a host-typed operand takes that operand's
type, as in PostgreSQL: `addr <<= '10.0.0.0/8'` reads the literal as an `inet`. A typed literal
`inet '10.0.0.1'` and the casts `'…'::inet` and `CAST('…' AS inet)` run the type's input, and an
input error is reported as the host raised it (`22P02` for `inet`).

A host type follows the rules a built-in type follows. Comparing it with a value of another type
is `42883` (no operator), as comparing a `uuid` with an integer is. A cast to it from a type with no registered
or text cast, or from it to such a type, is `42846` (cannot cast type), as in PostgreSQL. A type modifier on a
type that registers none (`inet(3)`) is `0A000`; see [Type modifiers](#type-modifiers). A literal `DEFAULT` is converted when the table is created, so a bad one
fails the `CREATE TABLE`. Storing a value of another type is `42804`, a parameter included.
`EXPLAIN` shows a constant as its quoted text output.

## Categories and unification

A type may declare PostgreSQL's **category** — one character: `S` string, `N` numeric, `I` network,
and so on; `U` (user-defined) by default — and whether it is its category's **preferred** type.
The category matters in two places, both as in PostgreSQL:

- **Choosing between host functions for a literal.** `abbrev('10.0.0.0/8')` matches both
  `abbrev(inet)` and `abbrev(cidr)`. Both types are of category `I` and `inet` is preferred, so the
  call takes `abbrev(inet)`. Calls that only built-in functions can take do not use categories.
- **Combining types.** `CASE`, `COALESCE`, `GREATEST`/`LEAST`, `ARRAY[…]`, a `VALUES` column and
  `UNION`/`INTERSECT`/`EXCEPT` pick one type for their inputs when a host type is among them. Inputs
  of different categories do not combine (`42804`). Within a category the result is the type the
  others reach by an implicit cast, and each input is converted to it: `COALESCE(cidr_col,
  inet_col)` is `inet`.

| | Go | Rust | TypeScript |
|---|---|---|---|
| category | `t.WithCategory('S')` | `.with_category('S')` | `{ …, category: "S" }` |
| preferred | `t.Preferred()` | `.preferred()` | `{ …, preferred: true }` |

In Go a cast is a `*HostCast`: `jed.NewHostCast("slug", "text", "slug_text", jed.CastImplicit)`,
`.WithCost(n)` for its coercion cost, or `jed.NewEngineKernelCast(source, target, kernel, context)`
for a cast computed by a kernel. Rust spells these `HostCast::new(…)`, `.cost(n)` and
`HostCast::engine_kernel(…)`; TypeScript passes `{ source, target, function, context, cost }` or
`{ source, target, engineKernel, context, cost }`.

A registered **implicit** cast from a host type to a built-in type also lets a value of the host
type fill a built-in function's or aggregate's argument of that type, and an operand of a built-in
operator. A type of category `S` with an implicit cast to `text` then behaves like PostgreSQL's
`varchar`: `COALESCE(slug_col, text_col)` is `text`, and `length(slug_col)`,
`string_agg(slug_col, ',')`, `slug_col LIKE 'a%'`, `slug_col ~ '^x'`, `slug_col || slug_col`,
`date_trunc(slug_col, ts)` and `regexp_split_to_table(slug_col, ',')` work, as does the comparison
`slug_col = text_col`. A function with its own argument rules (`date_trunc`, `gcd`, the
set-returning functions) converts its arguments only when it takes them in no other way. An operator
over a host operand ranks the built-in operators reached through the cast against the host operators
of the symbol as function overloads are ranked: an exact host operator wins, otherwise the cheaper
match (the cast's coercion cost included), and a tie goes to the built-in operator.

<CodeTabs topic="host-type-categories" />

<span id="type-modifiers"></span>

## Type modifiers

A **type modifier** lets a type such as `tag(12)` set a length limit or configure other
properties. Supply 1 to 32 arguments in parentheses. Each type decides which counts and
values it accepts. Empty parentheses raise `42601` and a 33rd argument raises `54000`.
The type registers three functions together.

- **`typmod_in`** receives the arguments in order as signed 64-bit integers by default.
  It checks the list and encodes it as one non-negative 32-bit integer, the typmod.
  The engine preserves the SQLSTATE of a jed error and reports other errors as `22023`.
- **`typmod_out`** turns a typmod back into the text after the name, `(12)`. jed uses it wherever it
  names the type: `jed_columns`, `jed_type_fields`, `EXPLAIN`.
- **`typmod_apply`** coerces a value to a typmod. It is told whether the context is explicit.

| | Go | Rust | TypeScript |
|---|---|---|---|
| bytes classes | `t.WithTypmod(in, out, apply)` | `.with_typmod(in, out, apply)` | `{ …, typmod: { in, out, apply } }` |
| integer classes | `t.WithIntTypmod(in, out, apply)` | `.with_int_typmod(in, out, apply)` | the same `typmod`, `apply` on a `bigint` |

`apply` takes and returns the value in its class's form: the bytes, or the integer for an integer
class. Registering the other form for the class, or a typmod on a preloaded type, is `22023`.

A bytes-based type can also accept identifiers in any position. Use
`WithTextTypmod` in Go, `with_text_typmod` in Rust or `typmod.textIn` in place of
`typmod.in` in TypeScript. The reader receives a list of strings. For example,
`shape(Point,-012,"Case",AXIS)` passes `["point", "-12", "Case", "axis"]`. Integers still need to
fit in a signed 64-bit value. The output and apply callbacks stay the same.

A modifier may follow the name wherever a type is written: a column, a composite field, a domain's
base type, an array element (`tag(12)[]`), `CAST`, `::` and a typed literal. `typmod_apply` runs
where PostgreSQL applies `varchar`'s length:

- **Stores** (`explicit` false): `INSERT`, `UPDATE`, `MERGE`, `ON CONFLICT`, a `DEFAULT` and a
  generated column, into a column, composite field, domain or array element declared with the
  typmod. Each element of an array is coerced on its own. A `DEFAULT` is checked when it is used, not
  when the table is created.
- **Explicit casts and typed literals** (`explicit` true): `x::tag(6)`, `CAST(x AS tag(6))`,
  `tag(6) '…'`. A cast to the typmod the value already has does nothing.

Comparison and function matching ignore the typmod. A `UNION` or `VALUES` column keeps a typmod all
its inputs share, so `CREATE TABLE … AS` and a view keep it too. Each call costs one
`operator_eval`; a cast of a constant is computed once, when the statement is planned.

The typmod is stored with each column that uses it. Reopening the database with the type registered
without a typmod makes those columns unavailable (`XX002`).

In this example, `octets` adds up field widths in bytes. It accepts `pair` for
two bytes and `quad` for four. The declaration `octets(pair,1,quad)` stores a limit
of seven bytes, which `jed_columns` displays as `octets(7)`.

<CodeTabs topic="host-type-typmods" />

### Storage that follows the typmod

A type with a typmod may also register a **class rule**: a function from the typmod to the layout
class that a column, composite field, array element or domain declared with it stores in. A `tag` registered as `varbytes` with the rule
`n → bytes(n)` stores `tag(3)` in a fixed 3-byte slot with a 3-byte key, and a `scaled` registered as
`int64` with the rule `p → int16` for `p ≤ 4` stores `scaled(4)` in two bytes. A use without a
typmod keeps the registered class.

| | Go | Rust | TypeScript |
|---|---|---|---|
| class rule | `t.WithClassRule(func(typmod int32) jed.HostClass)` | `.with_class_rule(rule)` returning a `HostClass` | `typmod: { …, classOf: (typmod) => "bytes(3)" }` |
| the class | `jed.HostClassOfInt(jed.HostInt16)`, `jed.HostClassOfBytes(3)`, `jed.HostClassVarbytes()` | `HostClass::Int16`, `HostClass::Bytes(3)`, `HostClass::Varbytes` | `"int16"`, `"bytes(3)"`, `"varbytes"` |

The rule may name only classes with the registered class's value form: `int16`, `int32` or `int64`
for an integer type, `bytes(n)` or `varbytes` for a bytes type. So a value is the same in every use,
and comparing, joining, grouping and sorting values of two typmods works as for one. A rule that names
another class is `22023` where the typmod is written. A rule needs a typmod, and the type cannot also
have a custom key, be not comparable, or have its own GiST operator class (`22023` at registration).

`typmod_apply`'s result must fit the use's class: `22003` for an integer out of its range, `22000`
for bytes of another length. A query on an index of such a column with a value the column cannot
hold, such as `tag(3)` compared with `'ab'::tag`, finds no equal rows and moves a range bound to the
nearest value the column can hold, so the result is the same as without the index. A constant
`DEFAULT` of such a column is stored as its expression. Reopening the database with a rule that names
another class for a stored typmod makes those columns unavailable (`XX002`).

### Reading text under the typmod

A type with a typmod may also register a **typmod input**, PostgreSQL's `typinput(text, typmod)`. jed
calls it in place of the input followed by `typmod_apply` wherever text meets a declared typmod: a
typed or cast literal (`ticks(60) '5'`), a cast of text to `ticks(60)`, and text stored into a
column, composite field, domain or array element declared with the typmod. A value that is not text
still takes `typmod_apply`. A `ticks` whose typmod is a unit can read `'5'` under `ticks(60)` as five
minutes, where the input and `typmod_apply` would read five seconds and cut them to zero.

| | Go | Rust | TypeScript |
|---|---|---|---|
| bytes classes | `t.WithTypmodInput(func(text string, typmod int32) ([]byte, error))` | `.with_typmod_input(f)`, `f: Fn(&str, i32) -> Result<Vec<u8>>` | `typmod: { …, input: (text, typmod) => Uint8Array }` |
| integer classes | `t.WithIntTypmodInput(func(text string, typmod int32) (int64, error))` | `.with_int_typmod_input(f)`, `f: Fn(&str, i32) -> Result<i64>` | `typmod: { …, input: (text, typmod) => bigint }` |

A typmod input on a type without a typmod, or in the other class's form, is `22023`.

### An input that reads the session

A type's input may read the session, as `timestamptz`'s reads the time zone: it then takes the
kernel context, and through it the session time zone (`TimeZoneOffset`), the input collation
(`Collation`, `C` for an input) and the transaction clock (`TransactionTime`); any other read is
`38004`. The input is then STABLE, as `timestamptz`'s is: a literal whose read used the session is
read again when the session changes, even in a prepared statement, and is `42P17` in an index
expression or predicate and in a generated column, while a literal that read nothing stays
constant. A cast of text to the type is STABLE. The output stays pure.

| | Go | Rust | TypeScript |
|---|---|---|---|
| bytes classes | `t.WithSessionInput(func(ctx *jed.HostContext, text string) ([]byte, error))` | `.with_session_input(f)`, `f: Fn(&mut HostContext, &str) -> Result<Vec<u8>>` | `sessionInput: (ctx, text) => Uint8Array` |
| integer classes | `t.WithIntSessionInput(func(ctx *jed.HostContext, text string) (int64, error))` | `.with_int_session_input(f)`, `f: Fn(&mut HostContext, &str) -> Result<i64>` | `sessionInput: (ctx, text) => bigint` |
| a typmod input that reads the session | `t.WithSessionTypmodInput(…)`, `t.WithIntSessionTypmodInput(…)` | `.with_session_typmod_input(…)`, `.with_int_session_typmod_input(…)` | `typmod: { …, sessionInput: (ctx, text, typmod) => … }` |

The input passed to the type's constructor may then be `nil` (in Rust it is never called; in
TypeScript, `input` may be left out). A `bool` type takes no session input, and a type naming a codec takes its input from the codec
(`22023`). In TypeScript a type with both `typmod.input` and `typmod.sessionInput` is `22023`.

<CodeTabs topic="host-input-forms" />

## Reopening without the type

A database opens even when its environment lacks a host type it uses (or registers it with another
component, version or layout class). The type is then **unavailable** for that handle:

- a statement that reads a column of that type, `SELECT *` included, fails `XX002`;
- writes to the table, `CREATE INDEX`, `REINDEX` and `ALTER TABLE` on it fail `XX002`, except
  `ALTER TABLE … DROP COLUMN` of the unavailable columns and `DROP TABLE`;
- everything else works: other tables, `count(*)`, the table's other columns by name;
- the planner skips GiST indexes that depend on the unavailable type.

A GiST index records its key type even when the type appears only as the result of an expression.
Adding a type's first GiST class also changes its stored identity. Register the class
before creating files that use the type.

A full integrity check can succeed while listing skipped indexes. Check `skipped`
alongside the findings. If several dependencies of a functional GiST index are
unavailable, the report gives one reason. A missing or changed function
(`missing_host_function`) takes priority over an unavailable type or operator class
(`missing_host_type`), which takes priority over missing time zone or collation
data (`missing_loaded_data`). Reopen with the original registrations and data to
check those indexes.

The full contract — registration errors, cast contexts, operator matching, the GiST routines'
obligations and the file format — is in the
[host types design](https://github.com/jackc/jed/blob/master/spec/design/host-types.md).
