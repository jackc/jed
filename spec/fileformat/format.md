# On-disk file format — byte spec

> The single-file on-disk format (CLAUDE.md §9), specified to the byte. The storage
> *model* (block seam, page model, root-swap commit) is in
> [../design/storage.md](../design/storage.md); **this** doc fixes the concrete bytes that
> realize it, with byte-exact golden fixtures in [fixtures/](fixtures/). When a decision
> here changes, update [../design/storage.md](../design/storage.md) and
> [CLAUDE.md](../../CLAUDE.md) §9 in the same change.

The load-bearing conformance test (CLAUDE.md §8): a file written by one core must be
byte-readable by another. Because this format is **fully deterministic**, that is realized
as golden-file tests — each core must (a) read a checked-in golden into the expected state,
and (b) write the same logical database to bytes that equal the golden *exactly*. Then
`rust-bytes == golden == go-bytes == ts-bytes` by construction, so each core reads the
other's output. Incremental recovery fixtures additionally encode commit history, so their
reader/fallback outcomes and production histories' cross-core byte equality are checked separately.
A fourth independent encoder/decoder (the Ruby reference in
[verify.rb](verify.rb)) pins the goldens so they are not merely self-certified.

## Version scope (`format_version` 95)

> **The encrypted variant** ([encrypted.md](encrypted.md)) is the same `format_version` with a
> nonzero `suite` byte at meta offset 6; it amends this layout only where encrypted.md says (page
> capacity, bound pointers, the key block at pages 2–3, the authenticated meta). A reader that
> predates it rejects that byte as a nonzero reserved field.

`format_version` **95** — **page-sized GiST nodes** ([../design/gist.md §4.1](../design/gist.md)). A GiST
node (`page_type` 5 or 6) holds as many entries as fit `page_size − 56` payload bytes, an interior entry
counted with a 20-byte child pointer whether or not the file is encrypted. Through v94 a node held at most
four entries, so an index took a page for every two to four rows. The entry layouts are unchanged; the
rules that place entries (choose-subtree, split, bulk build) are gist.md §§3 and 4.1. A reader rejects a
node with no entries or whose entries run past its payload (`XX001`), and no longer has an upper limit on
the count. An inserted row whose key is too large for two covers to share a node is `54000`. The GiST
goldens gain rows so that each index has several levels. A file with no GiST index of more than one leaf
changes only in the version and meta checksum. Readers accept only the current format.

`format_version` **94** — **varint value lengths**
([../design/array.md §4](../design/array.md), [../design/composite.md §4](../design/composite.md)). In the
single-value codec, the length ahead of a `text`, `char(n)`, `bytea`, `json` or `jsonpath` body, or a
`varbytes` host value's, is a **`varint`** (*Value codec* below) where it was a `u16`. This reaches an
array element, a composite field and a constant `DEFAULT`, at any nesting depth. A `u16` could not
carry a value over 65535 bytes, which a container or a catalog entry stored out of line can hold: the
cores wrote its low 16 bits, so the value read back short, or the catalog could not be read at all. A
top-level inline string is unchanged, since a leaf stores no length for it (v52). Most lengths now
take one byte, so a record holding such a container is smaller, and page boundaries can move. The
`varbytes_length_table` golden pins lengths of one, two and three bytes in every position, and
`malformed_value_length` a length that is not the shortest form or runs past its value. Readers accept
only the current format.

`format_version` **93** — **GIN posting gaps and routing keys**
([gin.md §4.5](../design/gin.md#45-posting-runs-format_version-47-revised-in-93)).
For multi-key runs of eight-byte storage keys the high bit of the body-length
trailer signals reverse unsigned LEB128 gaps from the maximum. The remaining
15 bits give the body length. All other runs keep front coding. The run limit
remains 64 bytes with the singleton exception. GIN leaf separators now copy
only the term and maximum, omitting both the body and trailer for both codecs.
This reduces page writes and prevents splits caused solely by a changed body
sorting below the old separator.

`format_version` **92** — **array and range column defaults**
([../design/constraints.md §2](../design/constraints.md), [../design/ranges.md §8](../design/ranges.md)). An
array or range column entry's `flags` byte may set bit3 `default_is_expr` without bit7: the
expression default's text (`u16` length + UTF-8, the rendering a scalar expression default uses)
then follows the element descriptor, in the slot a generation expression's text takes and before an
array's collation name. An array of a domain takes the same form. Bit2 `has_default` stays `XX001`
on both, since their default is always an expression default. The `container_default_table` golden
pins all three shapes. A file with no such default changes only in the version and meta checksum.
Readers accept only the current format.

`format_version` **91** — **persisted function and operator bindings**
([extensibility.md §8.0](../design/extensibility.md)). The dependency lists for expression and
partial indexes, exclusion constraints, stored generated columns and table and domain checks
distinguish named calls, registered casts and operator uses. A later overload must not
change the meaning of stored keys, values or constraints. An absent list means the
expression selected no external function. Readers accept only the current format.
A file without bindings changes only in the version and meta checksum.

The v31 list retains its nonzero `u16 dep_count`. Each entry now contains the following fields.

| Field | Encoding |
|---|---|
| Function name | `u16` byte length and UTF-8 bytes |
| Signature | `u16` argument count, the argument references in order, then the result reference |
| Implementation | `u16` byte length and UTF-8 bytes of the component ID, then `u32 semantic_version` |
| Origin | `u8` with 0 for a host registration or 1 for a SQL function definition |
| Roles | Nonzero `u16 role_count` followed by that many strings, each a `u16` byte length and UTF-8 bytes |

Host signatures retain the v74 type references and v85 slot spellings. For a SQL definition
every argument and result uses code 27 with the type spelling in the function entry. The
implementation fields then hold the kernel name and version. Entries are unique and sorted
by function name, argument type names in order (a prefix first), then origin. Strings sort
by their UTF-8 bytes. Each entry gathers the roles in which that signature was used, in
strictly increasing byte order. The empty string denotes a named call. The string `::`
denotes a function invoked by a registered cast, including an implicit conversion or
an element-wise array cast. Every other role must be a single operator symbol
([grammar.md §4](../design/grammar.md)), including a prefix operator or an exclusion
element's `WITH` operator. An unknown origin, SQL signature slot without a spelling,
empty role list, repeated or out-of-order role, or invalid role is `XX001`.
The `operator_table` golden binds `add8` both by name and as `###` in one check.
The `host_exclude_table` golden binds `network_overlap` as `&&`.

`format_version` **90** — **GiST expression keys** ([gist.md §5.3](../design/gist.md)).
An ordinary GiST index (kind 2) accepts the same expression marker and SQL as a B-tree
(`u16 0xFFFF ‖ u16 len ‖ canonical UTF-8 SQL`). Immediately after `index_kind`, before the
optional predicate, store one descriptor per GiST expression in key order with no count.
Each descriptor is its resolved scalar type reference (code 26 with its directory index and typmod −1)
or range type (code 17 followed by its element reference, as for a range column). A
typmod other than −1 is `XX001`. The descriptor selects the bound codec at open,
including for types with no host opclass.
Host-class results consume an entry in the existing v86 dependency list just like columns.
The existing predicate, host-function and timezone dependency fields apply. An invalid
descriptor, mismatched dependency, unique GiST index or expression in a GIN index or an
exclusion backing index is `XX001`. Files without GiST expressions change only in the
version and meta checksum.

`format_version` **89** — **a fixed-width slot for a `decimal`-class host column**
([../design/builtin-registration.md](../design/builtin-registration.md) §7 step 7f;
[../design/host-types.md](../design/host-types.md) §2.1, §8). A *Type directory entry*'s `flags`
take **bit 7 `decimal_typmod`** (through v88 `XX001`): set on the entry of a `decimal`-class (`9`)
host type that names the `decimal_io` codec, whose typmod is then `numeric(p,s)`'s packing (*Type
reference*: `p << 16 | s`, scale as an i16), and on no other entry (bit 7 on another class or on a
preloaded entry is `XX001`). A reference to such a type with a typmod must carry a valid packing
(`1 ≤ p ≤ 1000`, `−1000 ≤ s ≤ 1000`; else `XX001`). A **table column** of such a type declared with a
typmod stores exactly as `numeric(p,s)` does: the *Fixed-width column slot* of `p` (2, 4, 8 or 16
bytes, the unscaled integer at scale `s`; `p ≥ 39` keeps the variable-width codec), with every region
kind a `numeric(p,s)` column takes (a column of a domain over such a use too); a composite field, an
array element and a use without a typmod keep the variable-width codec, as a `numeric(p,s)` one
does. Since the bit is in the file, the slot decodes when the type is unregistered (host-types.md
§9); a registration that differs in the bit (a `decimal`-class type with its own typmod) is a changed
layout. A file with no such column differs from v88 only in that bit, the version byte and the meta
CRC; the golden `host_class_lanes_table.jed` gains `money2(8,2)` (a 4-byte slot, B-tree-indexed) and
`money2(20,4)` (a 16-byte slot) columns, and its `money2` entry sets bit 7.

`format_version` **88** — **host GIN opclasses**
([../design/builtin-registration.md](../design/builtin-registration.md) §7 step 7e;
[../design/host-types.md](../design/host-types.md) §7.4). A GIN index (`index_kind` 1) may key a
column of a host type that is not an array through the type's own GIN opclass. The index records it
in the v86 opclass dependency list (`index_flags` bit6, now legal on a GIN index as on a GiST one):
one dependency per such key column, in key order, naming the column's type (a host type of class
varbytes, bytes(n), bool or an integer class), the opclass name, component and version. A GIN key
column that is neither term-eligible nor matched by a dependency, or a dependency matching no
column, is `XX001`. Each posting prefix of such a column is the column tag (multi-column only) ‖ the
terminated escape (encoding.md §2.6) of one term's first 128 bytes — no category byte; a NULL value
or a value with no terms carries none. A file with no such index is byte-identical to v87 apart from
the version byte and the meta CRC; the new golden `host_gin_table.jed` pins one over the layouts
extension's `wordset` with `wordset_ops` (component `jed.example/layouts`, version 0).

`format_version` **87** — **`EXCLUDE` with a host operator**
([../design/builtin-registration.md](../design/builtin-registration.md) §7 step 7d;
[../design/host-types.md](../design/host-types.md) §4, §7). An exclusion element's `excl_op` takes
**`2`**, an operator of the column's host GiST opclass — a registered host operator over (type, type)
that is its own commutator, or the type's own `=` when the opclass lists it — followed by `u16 len ‖
symbol` (non-empty, else `XX001`) and the right operand's type reference (code `26` ‖ directory index
‖ typmod `−1`): the column's own type, whose directory entry carries `flags` bit 6 (`own_gist`), and a
GiST backing index; anything else is `XX001`. The backing index records the operator's function (not
the type's `=`) in its v31 host-function list (`index_flags` bit2), which a GiST index without a
predicate may now carry only when it backs an exclusion with such an element (else `XX001`). A file
with no such exclusion is byte-identical to v86 apart from the version byte and the meta CRC; the new
golden `host_exclude_table.jed` pins one over `inet` with `inet_ops`' `&&` (function
`network_overlap(inet, inet)`, component `jed.example/inet/network_overlap(inet,inet)`, version 0).

`format_version` **86** — **host GiST opclass dependencies**
([../design/builtin-registration.md](../design/builtin-registration.md) §7 step 7c, D5;
[../design/host-types.md](../design/host-types.md) §7). The per-index `index_flags` byte gains
**bit6 `has_opclass_deps`**, legal only on a GiST index (`index_kind` 2, else `XX001`). When set, after
everything else in the index entry (the key options last before it): `u16 count` (`1 …` the key count,
else `XX001`), then per key column whose host type registers its own GiST opclass, in key order, a
type reference (code `26` ‖ directory index ‖ typmod `−1`; the entry must carry `flags` bit 6, else
`XX001`) ‖ `u16 len` opclass name ‖ `u16 len` component identity ‖ `u32` version (the name and
component non-empty, else `XX001`). A writer sets the bit exactly when the index keys such a column.
Each occurrence of a host-class key consumes one entry, even when a column repeats. Native keys
consume none. A count or type mismatch is `XX001`. Each name selects the class for that key,
including when the writer used the default. A reopen resolves the recorded name on that type.
An unavailable name or changed component or version makes the index stale. Reads skip it and
a write that maintains it is `XX002`. `REINDEX` requires the recorded names and refreshes their
components and versions. A type directory entry of class
`bool` or an integer class may now carry `flags` bit 6 (`own_gist`, through v85 `XX001`); its GiST
component bound is then the host's `u16 bound_len ‖ bound bytes`, the host's routines having read the
class's key bytes (the order-preserving key image), not its lane body. A file with no host-opclass
GiST index is byte-identical to v85 apart from the version byte and the meta CRC; the
`host_inet_table` golden's `t_a` gains the list (`inet`, `inet_ops`, `jed.example/inet`, version 0).

`format_version` **85** — **generic host functions in persisted expressions**
([../design/builtin-registration.md](../design/builtin-registration.md) §7 step 7b;
[../design/extensibility.md](../design/extensibility.md) §4.2.6, §8.1). An argument or the result of
a dependency in the v31 host-function dependency list (an index, a `CHECK`, a stored generated column,
a domain check) takes a second form beside the code-`26` type reference: **code `27` ‖ `u16 len` ‖
spelling** (UTF-8, non-empty, else `XX001`), the canonical spelling of a generic signature's family,
polymorphic or container slot — `family:F` for a multi-member family, a pseudo-type name
(`anyelement`, `anyarray`, `anycompatible`, `anycompatiblearray`, `anyrange`, `anyenum`), an array as
its element type's name (a preloaded type's scalars.toml `id`, a host type's name) and `[]` (`i64[]`,
`boolean[]`, `inet[]`; `T[][]` is `T[]`), a range as its ranges.toml `id` (`i64range`, never the alias
`int8range`) — and
of a result that is a rule or a container: `promoted`, `same_as_input` (argument 1),
`same_as_input:N` (argument N > 1), a pseudo-type name, or a container's spelling. A concrete slot or
result of a generic function keeps the code-`26` reference, and a one-member family is its type's. The
list sorts as before by name, then argument by argument by the type's name or the slot's spelling,
compared as bytes. A spelling uses no type directory entry. A reopen matches a dependency against the
registration of that name whose slots spell the same (a concrete slot by its type), at the recorded
component identity and semantic version; the call's bound types are re-resolved from the stored text,
so nothing else is stored. A file whose dependencies name only concrete signatures is byte-identical to
v84 apart from the version byte and the meta CRC. The new golden is `hostfunc_generic_index_table.jed`.

`format_version` **84** — **host functions in stored generated columns and domain checks**
([../design/builtin-registration.md](../design/builtin-registration.md) §7 step 7a;
[../design/generated-columns.md](../design/generated-columns.md) §2.3,
[../design/domain.md](../design/domain.md) §1). Every generated column (`flags` bit7), in each column
layout — scalar, composite, enum, array, range and domain — gains a u8 **`generated_flags`** right
after its generation expression's text (before any collation name): bit0 `has_host_deps`, then (only
when set) the v31 host-function dependency list of the host functions, operators and casts the
expression resolves to; bits 1–7 reserved, written 0 (`XX001`). Bit0 on a virtual column (`flags`
bit0) is `XX001`: a virtual expression calls no host function. A *Domain entry* check's
`check_flags` gains bit1 `has_host_deps`, the v31 list following the check's text. A column that is
not generated writes no byte. A file with a generated column moves from v83 by one `0x00` byte per
such column; a file with none is byte-identical to v83 apart from the version byte and the meta CRC.
The new golden is `hostfunc_generated_table.jed` (a stored column over `geo_hash`, one with the byte
clear, and a domain check over `geo_hash`).

`format_version` **83** — **host types of the float, decimal, interval and jsonb classes**
([../design/builtin-registration.md](../design/builtin-registration.md) §7 step 6c item 6d;
[../design/host-types.md](../design/host-types.md) §2.1, §8). A *Type directory entry* with a
non-empty component may name class `float32` (5), `float64` (6), `interval` (8), `decimal` (9) or
`jsonb` (10), through v82 `XX001`; its values are stored, keyed and indexed exactly as the built-in
type of that class (`f32`, `f64`, `interval`, `decimal` by its variable-width codec — a host
`decimal`-class column takes no fixed slot (from v89, one naming `decimal_io` does) — and `jsonb`), so no other byte rule changes. `flags`
bit 6 (`own_gist`) is valid only on `varbytes` and `bytes` (through v82, invalid on an integer or
`bool` class; from v86 valid on those too). An integer-class host type may carry a stored range (`time_io`'s 0 … 24:00:00, or a
host's own): a decoded value outside it is `XX001`. No other byte changes: a file with no such type
is byte-identical to v82 apart from the version byte and the meta CRC. The new goldens are
`host_class_lanes_table.jed` (the layouts extension's `celsius`, `kelvin`, `money2`, `lapse(1)`,
`doc`, `tod` and `celsius[]` columns, a composite of two, B-tree indexes over `money2` and `lapse`,
and constant defaults) and `malformed_host_time_value.jed` (a `tod` value past 24:00:00, `XX001`
when read).

`format_version` **82** — **kernel aggregate definitions**
([../design/builtin-registration.md](../design/builtin-registration.md) §8 item 12 (a)).
`CREATE AGGREGATE name(args) (KERNEL = 'k')` definitions are stored: an *Aggregate entry*'s `flags`
byte gains bit 7 (a kernel aggregate), set alone, with `sfunc`, `stype` and `finalfunc` empty and the
kernel's name (`u16` length ‖ UTF-8, non-empty) after the flags byte as the entry's only other part.
No other byte changes: a file with no such aggregate is byte-identical to v81 apart from the version
byte and the meta CRC. The `operator_table` golden gains the kernel aggregate `s5` to pin the form.

`format_version` **81** — **ordered-set aggregate definitions**
([../design/builtin-registration.md](../design/builtin-registration.md) §3.4 item 4; step 4).
`CREATE AGGREGATE name (direct ORDER BY aggregated)` definitions are stored: an *Aggregate entry*'s
`flags` byte gains bit 4 (an ordered-set aggregate, whose `u16 direct_count` follows every other
part), bit 5 (`HYPOTHETICAL`, only with bit 4) and bit 6 (`FINALFUNC_EXTRA`, on any aggregate). No
other byte changes: a file with no such aggregate is byte-identical to v80 apart from the version
byte and the meta CRC. The `operator_table` golden gains the hypothetical-set aggregate `s4` to pin
the form.

`format_version` **80** — **window function definitions**
([../design/builtin-registration.md](../design/builtin-registration.md) §3.4 item 5; step 4).
`CREATE FUNCTION … RETURNS type WINDOW` definitions are stored: a *Function entry*'s `returns` byte
takes a fourth value, `3` `RETURNS type WINDOW` (the `result` field the type, non-empty). No other
byte changes: a file with no window definition is byte-identical to v79 apart from the version byte
and the meta CRC. The new `window_function_table` golden pins the form. A window kernel's frame
sensitivity is its own, not stored. Readers accept only the exact current version.

`format_version` **79** — **set-returning function definitions**
([../design/builtin-registration.md](../design/builtin-registration.md) §3.4 item 1; step 4).
`CREATE FUNCTION … RETURNS SETOF t | RETURNS TABLE (…)` definitions are stored: a *Function entry*
(group 11) gains a `u8` **returns** byte after its `result` field — `0` `RETURNS type`, `1` `RETURNS
SETOF type` (the `result` field the type a set is of, `record` for `SETOF record`), `2` `RETURNS TABLE`
(the `result` field empty, then `u16` column count and each column's name and type spelling). No
other byte changes: a file with no definition is byte-identical to v78 apart from the version byte
and the meta CRC; a file with one differs by the returns byte of each entry. The new
`set_function_table` golden pins the three forms. A set definition's row estimate (`ROWS`) is its
kernel's, not stored. Readers accept only the exact current version.

`format_version` **78** — **aggregate extras** ([../design/builtin-registration.md](../design/builtin-registration.md)
§3.4 item 3). The *Aggregate entry* gains three optional parts behind new `flags` bits: bit 1 the
moving-aggregate implementation (`MSFUNC`, `MINVFUNC`, `MSTYPE`, `MFINALFUNC`), bit 2 the `MINITCOND`
text and bit 3 the `COMBINEFUNC` name, each after the `INITCOND` in that order; and `arg_count` may be
0, an aggregate over `*` (keyed `name()`). No other byte changes: a file whose aggregates use none of
these is byte-identical to v77 apart from the version byte and the meta CRC. The `operator_table`
golden adds `s0(*)` and `s3(i64)`, the latter with a moving implementation, a moving initial
condition and a combine function. Readers accept only the exact current version.

`format_version` **77** — **operator, aggregate and cast definitions**
([../design/builtin-registration.md](../design/builtin-registration.md) D12, step D12b). `CREATE
OPERATOR`, `CREATE AGGREGATE` and `CREATE CAST … WITH FUNCTION` definitions are catalog objects: group
**12** holds one *Operator entry* per operator, keyed `symbol(left,right)` (`left` empty for a prefix
operator); group **13** one *Aggregate entry* per aggregate, keyed `name(type,…)`; group **14** one
*Cast entry* per cast, keyed `source,target`. Each names its functions and types by text, so it adds
no *Type directory entry*. No other byte changes: a file with no such definition is byte-identical to
v76 apart from the version byte and the meta CRC, and the new `operator_table` golden pins a binary
operator with a commutator, a prefix operator, two aggregates (one with a final function and an
initial condition) and an assignment cast. A file opens whether or not its environment has the
functions a definition names: such a definition loads inert.

`format_version` **76** — **function definitions** ([../design/builtin-registration.md](../design/builtin-registration.md)
D12, step D12a). A `CREATE FUNCTION … LANGUAGE internal` definition is a catalog object: catalog group
**11** holds one *Function entry* per definition, keyed by the name and its argument types' stored
spellings (`my_add(i64,i64)`), its body the parameters (flags, name, type, `DEFAULT` text), the result
type, the bound kernel's name and the kernel's version. A definition names its types by their stored
spellings, so a function entry adds no *Type directory entry*. No other byte changes: a file with no
definition is byte-identical to v75 apart from the version byte and the meta CRC, and the new
`function_table` golden pins three definitions (unnamed parameters; named parameters with a domain type
and a constant `DEFAULT`; an expression `DEFAULT`). A file opens whether or not its environment
registers the definitions' kernels: a definition whose kernel is absent, or registered at another
version, loads, and a call of it is `XX002`. Readers accept only the exact current version.

`format_version` **75** — **storable `jsonpath`** ([../design/jsonpath.md](../design/jsonpath.md) §1;
[../design/layout-classes.md](../design/layout-classes.md) §13.7 7j item 2). A table column may be of
type `jsonpath` — declared directly, through a domain, by `CREATE TABLE AS`, a materialized view or
`ADD COLUMN` — and a `jsonpath[]` column, a composite field and a domain base of `jsonpath` hold
values, where through v74 a column was `0A000` and the others held only `NULL`. A `jsonpath` value
is the path's **canonical text** (`jsonpath_out`'s output), stored by its class `varbytes` exactly as
a `json` value is (`0x00` present ‖ `u16` byte length ‖ UTF-8; the leaf-only tag `0x05` inline; the
large-value overflow + LZ4 path). A non-UTF-8, malformed or over-depth stored path is `XX001`
([../design/jsonpath.md](../design/jsonpath.md) §1). It is not keyable, so it is never a
key column, a key image, a GIN term or a statistics distribution. No other byte changes: a file with
no `jsonpath` value is byte-identical to v74 apart from the version byte and the meta CRC, and the
new `jsonpath_table` golden pins a `jsonpath` column, a `jsonpath[]` column and a composite field of
`jsonpath`. Readers accept only the exact current version.

`format_version` **74** — **a per-file type directory**
([../design/layout-classes.md](../design/layout-classes.md) §13.8, §14 items 13–14;
[../design/host-types.md](../design/host-types.md) §8, §9). Catalog group `10` holds one
[type directory entry](#type-directory-entry-group-10-v74) per scalar type the catalog references —
a preloaded type (`i64`, `text`, `uuid`, …) and a host type alike — keyed by the type's name, its body
the type's identity (component id, version, class, flags) and the classes its typmods store in. Every
place the catalog names a scalar type is a [type reference](#type-reference-v74): code `26` ‖ `u16`
directory index ‖ `i32` typmod. That replaces the scalar type codes `1`–`13`, `16`, `18`–`20`, `23`
and `24`, each with its own typmod slot (`precision`/`scale`, `varchar_max_len`, `ts_precision`,
`interval_fields`/`interval_precision`), and the code-`25` host type descriptor carried at every use —
in a table definition's columns, a composite type's fields, an array's element, a range's element, a
domain's base, and the v31/v35 host-function dependency lists (whose order is now by argument type
name). Each of those codes is `XX001` at v74; the structural codes `14`, `15`, `17`, `21` and `22`
keep their shapes. Opening a file resolves the directory once, before it builds any table, composite
type or domain, and a preloaded type's entry that does not match the running jed is unavailable as a
host type's is (host-types.md §9). Values, leaves, keys, page layouts and the other catalog entries do
not change: every golden changes in its catalog pages only (and, where its catalog grew past a
page or an entry past the inline threshold, in the pages after them), and the new
`type_directory_table` golden pins a directory that every kind of reference shares. Readers accept
only the exact current version.

The **v31/v35 host-function dependency list** is, at v74: `u16 dep_count`, then per dependency
`u16 name_len ‖ name ‖ u16 arg_count ‖ arg_count` argument type references `‖` the result's type
reference `‖ u16 component_len ‖ component_id ‖ u32 semantic_version`. Each type reference is code
`26` with typmod `−1` (a signature takes no typmod; any other code or typmod is `XX001`). The list is
in ascending order of the name, then of the argument types' **names** compared one by one (byte
order of a preloaded type's `id` or a host type's name), a list before every list it is a prefix
of — not of the encoded references, whose indices depend on the file's directory. Through v73 an
argument or result was a `u8` scalar code or `25` and the descriptor, and the list sorted by the
encoded bytes. **v85** adds a generic signature's slot spelling (code `27`) as a second form of an
argument or result, sorted by the spelling (above). **v91** adds the origin and roles above.

`format_version` **73** — **a host type's class follows its typmod**
([../design/layout-classes.md](../design/layout-classes.md) §13.7 7i;
[../design/host-types.md](../design/host-types.md) §2.5, §8). A host type descriptor at a use with
a typmod (flags bit 5) records the class that use stores in: the class its type's class rule names
for the typmod, which may differ from the class recorded at a use without one. The recorded classes
of one type are of one lane value — integer classes for an integer type, `varbytes` and `bytes(n)`
for a bytes type — and every byte rule of a use (value codec, leaf slot and regions, key image and
elision, large values, GIN terms, statistics) follows its own recorded class, at a column, composite
field, array element and domain base alike. A non-`NULL` constant default of such a use is
expression text (flags bit 3), never value bytes. No byte layout changes: every file is
byte-identical to v72 apart from the version byte and the meta CRC; the new `host_class_rule_table`
golden pins the shape. Readers accept only the exact current version.

`format_version` **72** — **one bit per `bool` value** ([../design/layout-classes.md](../design/layout-classes.md)
§13.7 7e). A leaf column of layout class `bool` — `boolean`, a `bool`-class host type, a domain over
either — that is not an elided key column takes the new **region kind `7`** (*Leaf node*) whenever it
holds two or more records: the kind byte, the null bitmap, then a value bitmap of `ceil(N/8)` bytes,
one bit per record, in place of the `N`-byte slot array. Kind 7 on any other column is `XX001`, as is
a set value bit under a NULL or in the padding. A leaf's size gains the saving `N − ceil(N/8)` per
such column, so split points move: the bytes of a file with a `bool`-class column in a leaf of two or
more records change. The goldens whose leaves moved are `bool_table`, `bool_pk_table`,
`host_bool_table`, `compact_leaf_table` (its `u` table's `flag` column; split points moved),
`gist_followon_table` and `malformed_wrong_tree_leaf`; the new `bool_bits_table` (a multi-leaf table
of `boolean` and `bool`-class host columns, with NULLs) and `malformed_bool_bits` pin the shape, and
the integrity fixture `bool_region_plain` a plain region where kind 7 is canonical. Every other file
is byte-identical to v71 apart from the version byte and the meta CRC. Kinds 3 and 5 stay reserved.
Readers accept only the exact current version.

`format_version` **71** — **the `bool` class for host types**
([../design/layout-classes.md](../design/layout-classes.md) §13.7 7d;
[../design/host-types.md](../design/host-types.md) §2.1, §8). A host type's descriptor may name
class `1` (`bool`, now `host = true` in [../types/layout_classes.toml](../types/layout_classes.toml)),
which was `XX001` before. The class decides every other byte rule of such a code-25 value exactly as
for `boolean` (code 5): the one-byte body `0x00`/`0x01` after the presence tag in the value codec,
a fixed one-byte leaf slot, the byte as its unframed key (so a primary-key member is elided from the
leaf), the scalar `=` GiST opclass's `[min, max]` key-blob bound, a `boolean[]` array element, and a
constant default as a boolean's value-codec bytes. Flags bit 6 on class `bool` is `XX001`, as on an
integer class. A file with no `bool`-class host type is byte-identical to v70 apart from the
version byte and the meta CRC; the new `host_bool_table` golden pins the shape. Readers accept only
the exact current version.

`format_version` **70** — **host type modifiers**
([../design/layout-classes.md](../design/layout-classes.md) §9, §13.5;
[../design/host-types.md](../design/host-types.md) §2.5, §8). A host type's descriptor `flags`
take bit 5 when that use of the type (a column, composite field, array element or domain base)
carries a typmod, and the typmod follows the flags byte as a big-endian `i32`, never negative
(`XX001` otherwise). A file with no host typmod is byte-identical to v69 apart from the version byte
and the meta CRC. Readers accept only the exact current version.

`format_version` **69** — **custom keys and non-comparable host types**
([../design/layout-classes.md](../design/layout-classes.md) §9, step 4 of its §13;
[../design/host-types.md](../design/host-types.md) §2.3, §8). A host type's descriptor `flags`
take bits 0–4: `0x07` (custom equality, order and key) for a type with a custom key, `0x18` (not
equatable, not orderable) for a non-comparable type, none for a class type. Either set is legal
only on class `varbytes`; any other set of bits 0–4 is `XX001`, as are bits 5 (until v70) and 7. A
custom-key column's B-tree key image is the host's key bytes under `bytea-terminated-escape`
([../design/encoding.md §2.6](../design/encoding.md)); its value bytes are `varbytes` as before. A
file with no such type is byte-identical to v68 apart from the version byte and the meta CRC.
Readers accept only the exact current version.

`format_version` **68** — **host layout classes**
([../design/layout-classes.md](../design/layout-classes.md) §9, step 2 of its §13;
[../design/host-types.md](../design/host-types.md) §2.1, §8). A host type's descriptor (type code
25) gains its layout class:

```
u16 name_len ‖ name ‖ u16 component_len ‖ component_id ‖ u32 version
‖ u8 class ‖ u8 n (class bytes only) ‖ u8 flags
```

`class` is the class's `code` in [../types/layout_classes.toml](../types/layout_classes.toml), one
a host may claim (`host = true`: `varbytes` 0, `int16` 2, `int32` 3, `int64` 4, `bytes` 7); `n`,
present only for `bytes`, is `1 … 255`; `flags` bit 6 (`0x40`) marks a type that registers its own
GiST opclass, so a GiST component bound over it is the host's `u16 bound_len ‖ bound bytes` (v67's
form); without it, a GiST index over an `int*` or `bytes(n)` host column takes the scalar `=`
opclass's `[min, max]` key-blob bound, as over the built-in type of its class. Every other bit is
`0`, and bit 6 on an integer class is invalid (through v85; valid from v86, when the host's routines
read the class's key bytes). Anything else is `XX001`. **The class
decides every other byte rule of a code-25 value**, exactly as for the built-in type of that
class: `varbytes` is a `bytea` (code 7) as in v67; `int16`/`int32`/`int64` are `i16`/`i32`/`i64`
(codes 1/2/3) — the `int-be-signflip` body and key, the fixed leaf slot, base plus offsets (kinds 1
and 6), primary-key elision from the leaf, interpolating statistics; `bytes(n)` is `n` raw bytes —
no length prefix in the value codec, a fixed `n`-byte leaf slot, the bytes themselves as the key
(unframed, constant width), primary-key elision, a step-only histogram — and for `n` = 2, 4 or 8
also kinds 1 and 6 over the `i16`/`i32`/`i64` its body would encode. `bytes(16)` is byte-for-byte
`uuid` (code 8). An array of an integer-class host type takes the packed element region (kind 4)
an array of the integer type of that width takes. **Kind 4 also serves `date[]`, `time[]`,
`timestamp[]` and `timestamptz[]`** (their elements' bodies are the same `int-be-signflip` integers,
layout-classes.md §3), so a leaf holding such an array column may differ from v67's
(`array_typmod_table` moves). A file with no host type and no temporal array column is
byte-identical to v67 apart from the version byte and the meta CRC; a `varbytes` host type's descriptor grows by two
bytes (class 0, then flags: `0x40` for `inet` and `cidr`, which register `inet_ops`). A host-type
column entry's `flags` gain bit2 `has_default`: a constant default's value-codec bytes (its class's
codec) follow the descriptor, as a built-in scalar column's follow its typmod; bit2 with bit3 is
`XX001` ([../design/host-types.md §8](../design/host-types.md)). The `host_inet_table` and `host_layouts_table` goldens pin the shapes.
Readers accept only the exact current version.

`format_version` **67** — **host types**, scalar types a host registers
([../design/host-types.md](../design/host-types.md)). The *Stable type codes* gain **`25` = host
type**, legal wherever a type is persisted: a column, a composite field, an array element descriptor,
a domain's base, and a host-function dependency's argument or result type. After the code comes the
type's **descriptor**

```
u16 name_len ‖ name ‖ u16 component_len ‖ component_id ‖ u32 version
```

with `name` a lowercase identifier that is no built-in type name and `component_id` non-empty
(`XX001` otherwise). A host column takes an enum column's layout (`type_code`, the flags byte —
only bit0 `generated_virtual` (with bit7), bit1 `not_null`, bit3 `default_is_expr` and bit7
`is_generated` — the descriptor in the typmod
slot, then the expression text); a composite field, an array element and a domain base put the
descriptor where an enum's name goes. In the v31 host-function dependency list an argument or result
type is its `u8` type code, followed for code 25 by the descriptor, and the list sorts by `(name, the
encoded argument types)`. **Type code 25 is a `bytea` (type code 7) for every other byte rule**: the
value codec, the leaf regions (a dictionary region included), large values, the key encoding (so a
primary-key member is never elided from the leaf), GIN eligibility (none) and the statistics. A
GiST component bound over a host column is `u16 bound_len ‖ bound bytes`, the bytes the host's
opclass produced (host-types.md §7.1). A file with no host type is byte-identical to v66 apart from
the version byte and the meta CRC. The `host_inet_table` golden pins the shape. Readers accept only
the exact current version.

`format_version` **66** — **`time`**, the time-of-day type ([../design/time.md](../design/time.md)).
The *Stable type codes* gain **`24` = `time`**, legal wherever a scalar type code is persisted: a
column, a composite field, an array element descriptor, and a domain's base (not a range element —
there is no `time` range type). **Type code 24 is a `timestamp` (type code
9) for every byte rule of this document** — the 8-byte `int-be-signflip` value body and key (an `i64`
count of microseconds since midnight), the `u8 ts_precision` typmod slot (`0xFF` = none, `0 … 6` =
`time(p)`), the fixed 8-byte leaf slot and base plus offsets (region kinds 1 and 6), primary-key
elision from the leaf, GIN element terms and the statistics (interpolating, like `timestamp`) —
wherever a rule below names `timestamp` or type code `9`, it applies to `24` identically. Only the
**value range** differs: a decoded `time` outside `0 … 86 400 000 000` is `XX001`. A file with no
`time` is byte-identical to v65 apart from the version byte and the meta CRC. The new `time_table`
golden pins the shape and `malformed_time_value` the range check. Readers accept only the exact
current version.

`format_version` **65** — **GiST follow-ons** ([../design/gist.md §5.1](../design/gist.md)). No byte
layout change. The `index_flags` bit1 `has_predicate` (and the v31/v32 dependency lists after it) is
legal on **any** GiST index, not only one an exclusion constraint names: `CREATE INDEX … USING gist …
WHERE predicate` builds a standalone partial GiST index that serves reads. A v64 reader must reject such
a file (it treats a partial GiST index that backs no exclusion as `XX001`; were it to accept the bytes
it would still descend the index, but an older planner never checks the predicate's implication and
would return only the qualifying rows). A partial GIN index remains `XX001`. The new
`gist_followon_table` golden pins the shape; a file without one changes only by its version byte + meta
CRC. Readers accept only the exact current version.

`format_version` **64** — **GIN follow-ons** ([../design/gin.md §4/§7](../design/gin.md)). Every
`array_ops` GIN posting prefix (the term part of a run key, after a multi-column index's column tag)
gains a leading **category byte**, PostgreSQL's `GinNullCategory`: `0x00` then the element key for an
element term, and `0x02` alone for the **empty item**, one posting per row whose array has no element
(previously such a row had no entry). `0x01` and `0x03` are reserved and never written. A `jsonb_ops`
posting prefix is unchanged. No catalog byte layout changes. A file with no array GIN index changes
only by its version byte + meta CRC; every array GIN golden's index tree changes. The same version
admits GIN over enum, keyable-composite, and `jsonb` element arrays, whose element key is the
element's own key cut at 128 bytes ([../design/gin.md §4.6](../design/gin.md); the `jsonb` key bytes
are pinned by [../encoding/jsonb.toml](../encoding/jsonb.toml)); a statistics summary's `term_eligible`
bit follows that wider eligibility. Readers accept only the exact current version.

`format_version` **63** — **materialized views**
([../design/materialized-views.md](../design/materialized-views.md) §5). The *View entry*'s
`view_flags` byte gives **bit 2** a meaning, **`materialized`**, and **bit 3**, **`populated`** (only
with bit 2). A materialized view is a view entry with bit 2 set plus a *Table definition entry* and a
*Table state entry* of the same name, which hold its rows, its secondary indexes, and (group `6`) its
statistics. A dependency on a materialized view is `dep_kind 1` (view). The reader's new `XX001`
rules are listed under *View entry*. No other bytes change; a file with no materialized view is
byte-identical to v62 apart from the version byte and the meta CRC. Readers accept only the exact
current version.

`format_version` **62** — **virtual generated columns**
([../design/generated-columns.md](../design/generated-columns.md) §9). The per-column catalog entry's
`flags` byte gives **bit 0** (the `primary_key` bit through v4, reserved and written 0 since v5) a
meaning again: **`generated_virtual`**, set together with bit 7 `is_generated` (and so bit 3) on a
virtual generated column of a scalar, array or range column entry. Bit 0 without bit 7 is `XX001`, as
is bit 0 on a composite, enum, or domain column entry (a virtual column never has such a type). A
virtual column's slot in every row is NULL, encoded as any NULL is. No other bytes change; a file with
no virtual column is byte-identical to v61 apart from the version byte and the meta CRC. Readers accept
only the exact current version.

`format_version` **61** — **wide and signed-scale `numeric(p,s)`** ([../design/decimal.md](../design/decimal.md)
§2, §6a). **(1)** A decimal typmod's `scale` — wherever one is persisted: a column, a composite field,
an array element descriptor, and a domain's base — is a **two's-complement `i16`** in the same two
bytes, legal from `−1000` to `1000` whatever the precision (PostgreSQL 15+'s negative scale and scale
above the precision); a scale outside that range, a nonzero scale with `precision == 0`, or a
`precision` above 1000 is `XX001`. **(2)** A table column declared `numeric(p,s)` with `19 ≤ p ≤ 38`
is a **fixed-width** column with a **16-byte slot** (*Fixed-width column slot* below), always a plain
kind 0 region — base plus offsets (kinds 1 and 6) stays on the 2-, 4- and 8-byte slots. **(3)** A slot
is read at display scale `max(s, 0)`: a negative-scale slot holds `value × 10^s`. A file with no
`numeric(p,s)` column of `19 ≤ p ≤ 38` and no negative or above-precision scale is byte-identical to
v60 apart from the version byte and the meta CRC. Readers accept only the exact current version.

`format_version` **60** — **`bpchar`**, the blank-padded character type
([../design/bpchar.md](../design/bpchar.md)). The *Stable type codes* gain **`23` = `bpchar`**, legal
wherever a scalar type code is persisted: a column, a composite field, an array element descriptor, and
a domain's base. **Type code 23 is a `text` (type code 4) for every byte rule of this document** — the
`u32` typmod slot (here `bpchar_len`: `0` = unbounded `bpchar`, `1 … 10485760` = `char(n)`, the same
range checks), the column-entry `has_collation` bit (and on a `bpchar[]` column), the value codec, the
inline `0x05` leaf tag, the plain and dictionary leaf regions, large values (overflow, LZ4), the
statistics — wherever a rule below names `text` or type code `4`, it applies to `23` identically. Only
the **key** differs: the text key of the value with its trailing spaces stripped
([../design/encoding.md §2.18](../design/encoding.md)); like a text key, a bpchar primary-key member is
never elided from the leaf. A file with no `bpchar` is byte-identical to v59 apart from the version
byte and the meta CRC. Readers accept only the exact current version.

`format_version` **59** — **array element typmods** ([../design/array.md](../design/array.md) §13).
An **array element type descriptor** — wherever one is persisted: an array column, an array-typed
composite field, and a domain's array base — now carries, after a scalar element code that takes a
typmod, exactly the bytes a column of that scalar type writes in its typmod slot: code `4` (text) a
`u32 varchar_max_len`, `6` (decimal) `u16 precision ‖ u16 scale`, `9`/`10` (timestamp/timestamptz) a
`u8 ts_precision`, and `11` (interval) `u8 interval_fields ‖ u8 interval_precision`, each holding its
"none" value for an unconstrained element (*Table definition entry*). The same range checks apply
(`XX001` otherwise). An array of a domain (`15`, `22` + name) still stores no typmod — the domain's
erased base carries it, and that base may now carry one. A file with no `text[]`, `decimal[]`,
`timestamp[]`, `timestamptz[]` or `interval[]` descriptor is byte-identical to v58 apart from the
version byte and the meta CRC. Readers accept only the exact current version.

`format_version` **58** — **domains** ([../design/domain.md](../design/domain.md) §7). The catalog
gains **group `9`, the domain entry** (*Domain entry* below), and the *Stable type codes* gain
**`22` = domain**, followed by `u16 name_len` + the domain's name wherever a type is persisted: a
column (in the typmod slot), a composite field, an array element descriptor, and a domain's base. A
domain adds no value bytes: a domain column's values, leaf slots and keys are its base type's. A
file with no domain is byte-identical to v57 apart from the version byte and the meta CRC. Readers
accept only the exact current version.

`format_version` **57** — **enum types** ([../design/enum.md](../design/enum.md) §4). The catalog
gains **group `8`, the enum-type entry** (*Enum-type entry* below), and the *Stable type codes*
gain **`21` = enum**, followed by `u16 name_len` + the enum type's name wherever a type is persisted:
a column (in the typmod slot, as a composite column's name), a composite field, and an array element
descriptor. An enum value's body is `sort_key_len u8 ‖ sort key` (*Value codec*). A file with no
enum is byte-identical to v56 apart from the version byte and the meta CRC. Readers accept only the
exact current version.

`format_version` **56** — **the catalog is a B+tree**
([../design/catalog-tree.md](../design/catalog-tree.md)). The chain of `page_type 1` pages is replaced
by one more copy-on-write tree, of the table-tree page formats, whose records are the catalog's
entries keyed by kind and name (*Catalog* below). The meta's `root_page` names that tree's root node.
`page_type 1` and the v48 `continued` page flag retire, and a set `page_flags` bit is now `XX001` on
every page type. An entry's body is its v55 entry without the
fields its key now carries, and a table's mutable state (`root_data_page`, `row_count` and every
`index_root_page`) moves out of its entry into a **table state entry** of its own. One **database
entry** is always present, so the tree is never empty. A commit puts only the entries whose bytes
changed and writes only the catalog nodes those puts dirty, and the catalog tree's interiors join the
remap list's scope (*Deferral*). A commit that changes no entry writes no catalog page, so the
catalog-keep rule of v53 and the writer's memory of the committed chain are gone. Every file changes:
the catalog's pages, and with them page allocation, `live_pages` and the meta. Readers accept only
the exact current version.

`format_version` **55** — **stored generated columns**
([../design/generated-columns.md](../design/generated-columns.md) §9). The per-column catalog entry's
`flags` byte gains **bit 7 `is_generated`** (*Catalog* below, and the composite / array / range
column entries): a stored generated column sets bit 7 together with bit 3 `default_is_expr`, and the
entry's expression-text slot holds the canonical text of the generation expression. A generated
column never sets bit 2 or bit 4 (bit 7 without bit 3, or with bit 2 or bit 4, is `XX001`). An
array or range column, which has no default, uses bit 3 only with bit 7 and places the text right
after its element descriptor (before an array's collation name). No other bytes change; a v54 file
is otherwise a v55 file with bit 7 clear everywhere.

`format_version` **54** — **a base-plus-offsets region with exceptions** (patched base plus offsets,
[../design/leaf-write-cost.md](../design/leaf-write-cost.md) §8–§9). A column that may take base plus
offsets (kind 1) may instead store up to 16 of its present values whole, so that a few outliers no
longer widen every offset of the column: region kind `6` (*Leaf node*), taken when it saves more than
kind 1. A leaf's size gains that saving, so split points, and the bytes of a file with such a column,
change; a column whose outliers do not pay is byte-identical to v53. Every from-scratch image changes by its version byte and its meta CRC. Readers accept only
the exact current version.

`format_version` **53** — **deferred interior pages, the narrow commit manifest, and the page stamp**
([../design/deferred-interior.md](../design/deferred-interior.md) §9,
[../design/manifest-crc32.md](../design/manifest-crc32.md)). Three changes that share the meta's
manifest area and so land as one version:

- **The remap list.** A commit writes only the nodes whose own content changed. An interior whose
  only change is which page a child lives at keeps its page, and the meta carries a
  `(parent page, slot) → page` list in the last third of its manifest area, with its count at meta
  offset 60 (*Remap list* below). Every reader of an interior page's child pointers resolves them
  through it. A commit that cannot fit its list **folds**: it writes every stale interior fresh and
  publishes an empty list (*Deferral* under *Allocation & incremental commit*). A catalog chain whose
  bytes are unchanged is not rewritten.
- **Narrow manifest entries.** An entry is `page_index u32, crc32 u32`: a plaintext page's own header
  checksum, copied, or an encrypted page's CRC-32 of its ciphertext; the overflow chain's digest is a
  CRC-32 (*Commit manifest*).
- **The page stamp.** Page header bytes 2–3, reserved through v52, carry the low 16 bits of the txid
  of the commit that wrote the page, a second and independent detector of a lost page write
  (*Page header*, *Commit manifest*).

Together the inline manifest capacity is unchanged or one larger than v52's at every page size. A
from-scratch image changes in every page (each carries its stamp), its version byte, and its meta CRC;
the remap region of a from-scratch meta is zero. Readers accept only the exact current version.

`format_version` **52** — **the compact leaf** ([../design/leaf-structural.md](../design/leaf-structural.md)).
Only the leaf page (`page_type 2`) of a table or index B+tree changes (*Leaf node*, *Record* and
*Fan-out* below):

- a leaf payload leads with a **leaf flags byte**, and every leaf directory entry is a `u16`;
- a table column that is a leading primary-key member whose value its key reproduces has **no
  region** and no weight;
- a table whose keys all have one length stores that length once and **no key directory**;
- an inline `text` / `bytea` / `json` value in a leaf is the tag `0x05` and its bytes, with no
  length;
- a leaf may store the **prefix its keys share** once;
- a column region may be **base plus offsets** (integer-like fixed-width columns), a **dictionary**
  (string columns), or **bit-packed** (arrays of an integer layout class), each only when that is
  smaller.

The last two make a leaf's size depend on its keys and rows, so the split and merge rules measure
`Σ record_size + leafOverhead − savings` (*Fan-out*). Interior, catalog, overflow, free-list,
manifest and GiST pages, every key encoding, and the single-value codec are unchanged. Every
table or index with a row changes. Readers accept only the exact current version.

`format_version` **51** — **fixed-width stored `numeric(p,s)`** ([../design/decimal.md §6a](../design/decimal.md)).
A table column declared `numeric(p,s)` with `p ≤ 18` joins the **fixed-width** column class (*Record*
below): its leaf region is a null bitmap and dense slots of 2, 4, or 8 bytes holding each value's
unscaled integer, in place of the variable-width decimal codec. The class follows from the type code
and typmod the catalog already stores, so the catalog is unchanged. A wider or unconstrained `numeric`
column, a decimal inside a composite, array, range, or `jsonb` value, a catalog `DEFAULT`, and every
key keep their forms. A file with no such column changes only by its version byte + meta CRC. Readers
accept only the exact current version.

`format_version` **50** — **UNIQUE constraint ownership** ([../design/constraints.md §5.5](../design/constraints.md)).
The per-index `index_flags` byte gains **bit5 `is_constraint`**: set on the unique index that backs a
`UNIQUE` constraint (`CREATE TABLE … UNIQUE`, `ALTER TABLE … ADD UNIQUE`), clear on a bare `CREATE
UNIQUE INDEX`. It is legal only with bit0 `unique` (else `XX001`). A file with no UNIQUE constraint
changes only by its version byte + meta CRC. Readers accept only the exact current version.

`format_version` **49** — **batched durability** ([../design/validated-cow.md §4](../design/validated-cow.md)).
No byte layout changes. A commit's meta goes to the slot that does not hold the newest durable meta
(*Slot alternation* below), which is `txid & 1` under `synchronous = on` but, under `synchronous =
off`, the same slot for every commit pending after a flush; such a commit's manifest also lists every
body page written since that flush. Readers select slots exactly as before. A file changes only by its
version byte + meta CRC. Readers accept only the exact current version, so a v48 writer — which always
writes `txid & 1` — cannot overwrite the only durable fallback of a file written in relaxed mode.

`format_version` **48** — **view column defaults, view options, sequence and type dependencies, and
catalog entries longer than a page** ([../design/views.md](../design/views.md) §3, §6.2, §16). Every
view entry changes (*View entry* below): each output column's name is followed by a `u8 col_flags`
(bit0 `has_default`; bits 1–7 reserved, `XX001`) and, when bit0 is set, the default's canonical text
(`u32` length + UTF-8); `dep_kind` gains `2` = sequence and `3` = composite type (no columns), and the
dependency list sorts by `(dep_name, dep_kind)`; a trailing `u8 view_flags` follows `check_option`
(bit0 `security_barrier`, bit1 `security_invoker`; bits 2–7 reserved, `XX001`). The catalog chain may
hold an entry longer than a catalog page: it starts a fresh page and spans consecutive chain pages,
each flagged `continued` in header byte 1 but the last (*Catalog* below); through v47 such an entry was
`0A000`. A file with no view and no over-long entry changes only by its version byte + meta CRC.
Readers accept only the exact current version.

`format_version` **47** — **multi-column GIN indexes** ([../design/gin.md §4.4/§7](../design/gin.md)).
A GIN index may list 1–32 key columns, each of which must have a GIN operator class (else `XX001`).
Every entry of a multi-column GIN index is `column_tag (u8, the 0-based key position) ‖ term ‖
storage_key`; a single-column GIN's entries carry no tag and are byte-identical to v46. No catalog
byte layout changes. The same version stores every GIN tree's records as **posting runs**
([../design/gin.md §4.5](../design/gin.md)): a record key is `term ‖ last ‖ body ‖ u16 BE
len(body)`, the body front-coding the run's earlier storage keys as `varint(shared) ‖ varint(suffix
length) ‖ suffix`, a run growing to at most 64 bytes, and a from-scratch image packing each term's
storage keys greedily ([../encoding/gin_posting_runs.toml](../encoding/gin_posting_runs.toml)). A file
with no GIN index changes only by its version byte + meta CRC; every GIN golden's index tree changes,
and the new `gin_multi_table` golden pins the tagged runs. Readers accept only the exact current
version.

`format_version` **46** — **ordered index keys** ([../design/indexes.md §11](../design/indexes.md)).
A table entry's per-index `index_flags` byte gains **bit4 `has_key_options`**; when set, one
`key_option` byte per key element follows the index's optional timezone dependencies — bit0 `desc`,
bit1 `nulls_first`, bits 2–7 reserved (written 0, `XX001` when set). The bit is B-tree only and the list
is never all-default (both `XX001`). Element `i`'s entry slots then use the
[../design/encoding.md §2.16](../design/encoding.md) ordered slot. A file with no ordered index changes
only by its version byte + meta CRC; the new `ordered_index_table` golden pins the option bytes and the
ordered entry slots. Readers accept only the exact current version.

`format_version` **45** — **exclusion-constraint follow-ons** ([../design/gist.md §7.1/§7.2/§8](../design/gist.md)).
No byte layout change. The `index_flags` bit1 `has_predicate` (and the v31/v32 dependency lists after
it) is now legal on a **GiST** index that backs an exclusion constraint — the partial `EXCLUDE …
WHERE (predicate)`, whose predicate is its backing index's — and an exclusion entry's `excl_index`
may name an **ordered** (`index_kind = 0`) backing index with `unique` clear, every `excl_op` `=`
(`EXCLUDE USING btree`). A v44 reader must reject such a file: it treats both shapes as `XX001`
corruption, and were it to accept the bytes it would neither honor the predicate nor probe the
btree index for an equal key, so it would enforce the wrong constraint. A partial GiST index that
backs no exclusion, a partial GIN index, and a btree backing index that is unique or carries `&&`
remain `XX001`. The new `exclude_followon_table` golden pins both shapes; a file with neither
changes only by its version byte + meta CRC.

`format_version` **44** — **composite column DEFAULTs** ([../design/composite.md §12](../design/composite.md)).
A composite column entry's `flags` byte may set bit3 `default_is_expr`, and the expression
DEFAULT's text (`u16` length + UTF-8, the same token rendering a scalar expression default uses)
then follows the composite type name (*composite column* below). Every other composite-column flag
but bit1 `not_null` is `XX001`. A file with no composite default changes only by its version byte +
meta CRC; the `composite_type_table` golden now pins a composite default. Readers accept only the
exact current version.

`format_version` **43** — **timestamp precision and interval qualifier typmods**
([../design/timestamp.md §8](../design/timestamp.md), [../design/interval.md §6.1](../design/interval.md)).
A `timestamp` / `timestamptz` column entry (`type_code` 9 / 10) now appends, in its typmod slot, one
**`u8 ts_precision`** — `0xFF` = none (a plain `timestamp`), `0 … 6` = the declared `timestamp(p)`. An
`interval` column entry (`type_code` 11) appends **`u8 interval_fields`** — `0` = no qualifier,
`1 … 13` = the qualifier code of [../types/datetime_units.toml](../types/datetime_units.toml)
`interval_qualifier` — then **`u8 interval_precision`** (`0xFF` = none, `0 … 6`). A composite type's
timestamp / timestamptz / interval **field** carries the same bytes in the same place. A precision
above 6 (other than `0xFF`), a qualifier code above 13, or a precision on a qualifier whose least
field is not `second` is `XX001`. The value codec is unchanged (a value is rounded / cut before it
is encoded). A file with no timestamp/interval column changes only by its version byte + meta CRC;
the new `temporal_typmod_table` golden pins the slot.

`format_version` **42** — **GIN term statistics** ([../design/statistics.md §4.5/§7](../design/statistics.md)).
A column-statistics summary gains flag bit2 `term_eligible`; a term-eligible summary appends
`term_occurrences`, `untracked_term_rows`, and `term_count`, and is followed by `stats_kind = 3` term
entries (*Column-statistics entries* below). A file whose statistics cover no array or `jsonb` column
changes only by its version byte + meta CRC; the new `statistics_terms_table` golden pins the term
records. Readers accept only the exact current version.

`format_version` **41** — **range-typed composite fields** ([../design/composite.md §3](../design/composite.md)).
A composite-type entry's field may now carry `field_type_code = 17` (a range), followed by the
one-byte range element descriptor — the same descriptor a range column uses — before the field
flags byte (*Composite-type entry* below). A file with no range-typed field changes only by its
version byte + meta CRC; the new `composite_range_field_table` golden pins the field descriptor and
the recursive value body. Readers accept only the exact current version.

`format_version` **40** — **foreign-key match type** ([../design/constraints.md §6.3](../design/constraints.md)).
Bit 6 of each foreign key's `fk_actions` byte is now `match_full` (`1` = `MATCH FULL`, `0` = `MATCH
SIMPLE`); bit 7 stays reserved (written 0, `XX001` when set). A file with no `MATCH FULL` foreign key
changes only by its version byte + meta CRC; the `fk_table` golden's composite FK sets the bit.
Readers accept only the exact current version.

`format_version` **39** — **view check options** ([../design/views.md §15.6](../design/views.md)).
Every view entry gains a trailing `u8 check_option` after its dependency list: `0` = none, `1` =
`LOCAL`, `2` = `CASCADED`; any other value is `XX001` (*View entry* below). A file with no view
changes only by its version byte + meta CRC; a view golden gains one byte per view. Readers accept
only the exact current version.

`format_version` **38** — **views** ([../design/views.md](../design/views.md)). The catalog stream
gains `entry_kind = 5` view entries, emitted **last** (after the statistics group) in ascending byte
order of the view name (*View entry* below). A view owns no B-tree and no page of its own. No other
byte layout changes, so a file with no view changes only by its version byte + meta CRC. Readers
accept only the exact current version.

`format_version` **37** — **exact (folded) identifier names**
([../design/grammar.md §3](../design/grammar.md)). No byte layout changes; the *meaning* of every
persisted name changes. Bare identifiers now fold to lowercase in the lexer and quoted identifiers
are exact, so every catalog name (table, column, index, sequence, composite type and field,
constraint, collation reference) is stored and compared **byte-exactly**, and every name-ordered
group below sorts by **ascending byte order of the exact name** (through v36: of the lowercased
name; the two orders agree whenever no name contains an uppercase ASCII letter). Persisted
expression text renders a bare word as its folded (lowercase) spelling — keywords included — and a
name that is not a plain lowercase identifier as a quoted identifier, so it re-lexes to the same
names. A v36 file is refused like any other non-current version: its names were written under
case-insensitive resolution and its expression text in original case, which the v37 rules would
misresolve. A file whose names, keywords, and expression text were all lowercase changes only by
its version byte + meta CRC. Readers accept only the exact current version.

`format_version` **36** — **`text[]` column collations**
([../design/collation.md §1](../design/collation.md)). An array column entry's `flags` byte gains
bit6 `has_collation` — legal only when the element type is `text` (else `XX001`) — and, when set,
the collation name (`u16` length + UTF-8) follows the element type descriptor. A collated `text[]`
key encodes each present element as its UCA sort key ([../design/encoding.md
§2.14](../design/encoding.md)). A file with no collated `text[]` column changes only by its version
byte + meta CRC. Readers accept only the exact current version.

`format_version` **35** — **host-function check dependencies**
([../design/extensibility.md §7.1](../design/extensibility.md)). Every `CHECK` entry in the table
catalog gains a trailing `u8 check_flags` after `check_expr`: bit0 `has_host_deps`; bits 1–7
reserved, written 0 (a set reserved bit is `XX001`). When bit0 is set, the v31 host-function
dependency list follows, byte-for-byte the per-index encoding below (a zero `dep_count` is `XX001`).
A check that calls no host function writes only the zero flags byte, so every golden with a `CHECK`
changes. A column `DEFAULT` persists nothing new. Readers accept only the exact current version.

`format_version` **34** — **the live page count**
([../design/memory.md §8.7](../design/memory.md)). Meta offset 56, reserved zero through v33, is now
`live_pages` (u32): the exact number of pages reachable from `root_page` — the catalog chain, every
B-tree and GiST node, and every live overflow page; never the meta slots, free-list pages, or
manifest pages. Every commit writes the count it computes incrementally; a from-scratch image writes
`page_count − 2`. A candidate whose count exceeds `page_count − 2` is invalid. Bytes 60–63 stay
reserved zero. The file-backed `max_storage_bytes` limit measures `live_pages × page_size`. All
golden meta pages change; readers accept only the exact current version.

`format_version` **33** — **validated copy-on-write commit**
([../design/validated-cow.md](../design/validated-cow.md)). Meta CRC-32 now covers the entire
meta page except its own field. A 64-byte meta header introduces a dirty-page manifest:
sorted `(page u32, CRC64 u64)` entries begin at byte 64, overflowing into ordinary allocated
`page_type = 8` pages when necessary. Recovery validates all listed page identities before
choosing a candidate root. Commit writes body, manifest overflow, and alternate meta, then
executes one durable barrier. The preceding manifest's full dependency set remains protected
from reuse. No WAL or body redo copy is introduced. Fresh whole-file images use zero manifest
fields; all existing golden meta checksums change. Readers accept only the exact current
version; old binaries cannot overlap this format rollout.

`format_version` **32** — **timezone dependencies in persisted indexes**
([../design/index-dependencies.md](../design/index-dependencies.md)). `index_flags` gains bit3
`has_timezone_deps`. After the optional host-function dependency list, write a `u8 dynamic` (0/1),
`u16 count`, and for each dependency: `u16 name_len` + UTF-8 zone name, `u16 version_len` + UTF-8
tzdata version, `u32 TZif CRC-32/IEEE`. Zone names are nonempty, unique, and sorted by UTF-8 bytes;
versions are nonempty. A static list must contain at least one entry; a dynamic list may be empty.
The flag is B-tree only. Invalid flags, headers, or ordering are `XX001`. A valid dependency whose
loaded data is missing or differs is `XX002` at index use. Indexes without timezone dependencies
write no extra bytes. Earlier format versions are not accepted by the current reader.

`format_version` **31** — **host-function index dependencies**
([../design/extensibility.md §8.1](../design/extensibility.md)). An index whose key or partial
predicate expression calls a host scalar function persists the **resolved dependency** so a reopening
binary can detect that the registry now supplies a *different* implementation. The per-index
`index_flags` byte gains **bit2 `has_host_deps`**; when set, immediately after the v27 predicate
(and after `index_root_page`) comes a `u16 dep_count` followed, per distinct host-function signature
in ascending `(name, arg-type codes)` order, by: `name` (`u16` length + UTF-8) ‖ `u16 arg_count` ‖
`arg_count` argument type codes (`u8` each) ‖ result type code (`u8`) ‖ `component_id` (`u16` length +
UTF-8) ‖ `semantic_version` (`u32`). B-tree only (bit2 with a GIN/GiST kind is `XX001`). An index with
no host-function key is byte-identical to v30, so a file with no such index moves to v31 by its
version bytes + meta CRC under the exact-version clean break.

`format_version` **30** — **foreign-key referential actions**
([../design/constraints.md §6](../design/constraints.md)). The existing `fk_actions` byte now
contains two three-bit action codes, enabling `CASCADE`, `SET NULL`, and `SET DEFAULT` without
changing the table-entry shape. Files without foreign keys still move to v30 by the version
bytes/meta CRC under the exact-version clean break.

`format_version` **29** — **persisted deterministic column statistics**
([../design/statistics.md](../design/statistics.md)). The catalog stream gains `entry_kind = 4`
statistics records after the table-entry group. A summary plus bounded one-value MCV/histogram
records represent each analyzed column without changing the meta page, table entries, value codec,
or page types. A later DML statement retains the records and sets their summary's `stale` bit;
ANALYZE replaces selected columns transactionally. Each retained value's ordinary typed codec body
and regenerated comparison key are at most 128 bytes, so a maximum-length table name plus one value
record fits the minimum 256-byte page. Files without statistics still move to v29 by the version
bytes/meta CRC under the exact-version clean break.

`format_version` **28** — **transactional per-table row counts**
([../design/estimator.md §5](../design/estimator.md)). Every table catalog entry appends a fixed
**`row_count i64`** immediately after `root_data_page`. It is an eight-byte big-endian
two's-complement integer, restricted to `0..i64::MAX`; negative encodings are `XX001`. The count is
the exact number of rows in that table for the same committed snapshot as the catalog/root pointer.
It is maintained in working snapshots by insert/remove, so statement failure and transaction
rollback restore it with the B+tree root, and it is available after reopen without visiting a leaf.

The structural invariant is exact and checked at catalog load:

```
(root_data_page == 0) == (row_count == 0)
```

A mismatch is `XX001` without an eager leaf recount; the checksum-protected catalog value is trusted
otherwise. This keeps open O(interior spine). The existing no-primary-key exception remains:
reconstructing the next synthetic rowid reads the rightmost leaf to find the maximum key, independently
of row-count loading. A v27 table entry has no count tail, so v28 is the normal pre-1.0 clean break;
readers accept only the exact current version and all goldens move atomically.

`format_version` **27** — **partial-index predicates** ([../design/indexes.md §9](../design/indexes.md)).
A `CREATE [UNIQUE] INDEX … WHERE predicate` (B-tree only) indexes only the rows whose predicate is
TRUE. The **only** on-disk change is in the per-index catalog entry (*Each table entry* below): the
`index_flags` byte gains **bit1 `has_predicate`**, and — **only when bit1 is set** — a `u16 pred_len` +
`pred_len` UTF-8 bytes of the predicate's canonical text (the *Check-expression text* form) are written
**after `index_root_page`**. On load a partial predicate re-parses with the ordinary expression parser
(text this binary cannot parse is kept, unparsed — [unparsable-definitions.md](../design/unparsable-definitions.md)) and re-resolves against the table's
columns (never persisted).
A non-partial index writes no `bit1` and no predicate bytes, so a file with no partial index moves to
v27 only by its version byte + meta CRC (every existing golden's sole v27 change). No value-codec
change, no new page type.

`format_version` **26** — **expression index keys** ([../design/indexes.md §1/§6](../design/indexes.md)).
An index key element was a `u16` column ordinal; it may now be an **expression** over the table's
columns (`CREATE INDEX ON t (lower(email))`, plain or `UNIQUE`). The **only** on-disk change is in the
per-index **key-element list** (*Each table entry* below): each element is a `u16` that is a column
ordinal (`< col_count`) for a column key, **or** the sentinel **`0xFFFF`** — which can never be a valid
ordinal (`col_count ≤ 65535` ⇒ max ordinal `65534`) — for an **expression key**, immediately followed
by a `u16 expr_len` + `expr_len` UTF-8 bytes of the expression's canonical text (the *Check-expression
text* form, exactly as a `CHECK` / column `DEFAULT` stores). On load an expression element re-parses
that text with the ordinary expression parser (unparsable text is kept, like a stored CHECK); its result
type/collation are re-derived by resolving against the table's columns, never persisted. A plain
column index's bytes are **unchanged** from v6, so a file with no expression index moves to v26 only
by its version byte + meta CRC (every existing golden's sole v26 change). No value-codec change, no
new page type.

`format_version` **25** — **on-disk free-list persistence** ([../design/storage.md §6](../design/storage.md),
CLAUDE.md §9). Through v24 the free-list was **reconstructed on open** — a full walk of the committed
tree marking every reachable page, the complement of which is the free-list (the reserved meta offset
28 stayed `0`). v25 **persists** the free-list so open reads it directly and skips that walk. Two
coupled changes, deliberately one bump:

1. **Meta offset 28 becomes `free_list_head` (u32)** — the first free-list page, or `0` for an empty
   free-list (*Meta page* below). No longer a reserved-zero field: a reader loads the free-list from
   the chain it heads instead of deriving it (*Reclamation* below). A non-zero head must satisfy
   `2 ≤ head < page_count` (else `XX001`).
2. **A new `page_type = 7` — the free-list page** (*Free-list page* below). Its payload is `N`
   big-endian `u32` free page indices; the whole free-list is emitted **ascending**, chunked across
   a `next_page`-linked chain rooted at `free_list_head`. Free-list pages are ordinary body pages
   (16-byte header, per-page `crc32`), rewritten fresh every commit like the catalog chain and drawn
   from the **high-water** (never from the free-list they encode), so they are live-and-reachable at
   the committed snapshot and absent from the list they carry.

A **from-scratch image** (`to_image` — `create` and every golden fixture) has an **empty** free-list,
so `free_list_head = 0` and it writes **no** `page_type 7` page: every existing golden changes **only**
by its version byte + meta CRC. A non-empty persisted free-list arises only from an **incremental
commit** (create + churn), whose bytes depend on commit history, so it is pinned by per-core tests, not
a static golden (*Fixtures* below). Persistence is paired with **continuous within-session reclamation**
for the file/in-memory main domain (orphans returned at each commit under the reader watermark, so the
persisted list stays bounded rather than leaking what reconstruct-on-open used to sweep — storage.md
§6, [../design/transactions.md §8](../design/transactions.md)).

`format_version` **24** was the **B+tree reshape** ([../design/bplus-reshape.md](../design/bplus-reshape.md),
slice B1). Two coupled changes, deliberately one bump:

1. **B-tree → B+tree.** Every ordered tree (table stores, secondary btree indexes, GIN entry
   trees) becomes a **B+tree**: records live **only in leaves**; an **interior** page
   (`page_type = 3`) is a record-free routing skeleton — `N+1` child pointers ‖ a **separator
   directory** ‖ the separator **key blob** (*Interior node* below). A separator is a **copy of a
   boundary key** (never a record), so interior fan-out is governed by `(separator + pointer)` fit —
   far higher than v23's `(record + pointer)` fit, so trees are shallower. The **split/merge byte
   contract is regenerated** for the two node kinds: leaf splits **copy up** the right half's first
   key; interior splits **push up** the median separator; leaf merges concatenate and **remove** the
   parent separator; interior merges **pull it down** (*Fan-out* below). GiST pages (`page_type`
   5/6) are untouched (their own layout); overflow and catalog pages are byte-identical to v23.
2. **Leaf column regions gain a region header; the per-value NULL tag is gone.** Each leaf column
   region now leads with a **flags byte** (reserved `0` — the door a later string dictionary will
   use) and stores its values in one of two class-determined shapes (*Leaf node* below): a
   **fixed-width** column region is a **null bitmap** + a **dense `N × width` slot array** (no
   per-value presence tag, no value directory — the gather/SIMD stride); a **variable-width**
   column region is a **value directory** + the v23 per-value codec bytes with **NULL encoded as a
   zero-length span** (no bitmap, no `0x01` tag byte). The presence tag `0x01` never appears inside
   a v24 leaf; the single-value codec — catalog defaults, overflow chain content, composite/array
   element bodies — is **byte-unchanged** (`0x01` lives on there).

Directories throughout (leaf key directory, variable-region value directories, interior separator
directory) are **end-offset directories**: `N` big-endian `u32`s where `off[i]` is the byte offset
one past item `i` within its blob — item `i` spans `[off[i−1], off[i])` with `off[−1] = 0` (the
redundant leading zero of v23's `N+1`-entry prefix sums is dropped; this is part of what keeps the
two-record fit under the unchanged `RECORD_MAX`, *Why the record cap* below). The record's **split
weight** is restated as its actual attributable bytes — `record_size = key_len + Σ value_size`
with a NULL variable-width value contributing **0** and a fixed-width value always contributing its
**width** (*Record* below); the v23 phantom `2 +` is dropped. `RECORD_MAX` **keeps its v23 value**
`(C − max(12, 12+16·K))/2`, re-derived leaf-only (*Why the record cap*).

`format_version` **23** was the **PAX leaf layout** (superseded in arrangement details by v24; the
column-major *shape* carries forward). A B-tree **leaf** page stored its records **column-major**
(a *Partition Attributes Across* layout — each record still lives wholly on one page, but its
columns are grouped): a key directory (`N+1` `u32` prefix-sum) ‖ key blob ‖ a column directory
(`K+1` `u32`) ‖ per column a value directory (`N+1` `u32` prefix-sum) + the column's value bodies
(the unchanged 1-byte-presence-tag codec, NULL = a `0x01` byte). **Interior** pages stayed
row-major and carried full records (a CLRS-style B-tree). The per-record `key_len u16` was dropped
(directories carry lengths); the split weight stayed `2 + key_len + Σ value_size` and `RECORD_MAX`
tightened to `(C − (12+16·K))/2`. The payoff — a **single-column scan reads one contiguous byte
run**, the columnar/vectorized-execution enabler — carries into v24 unchanged.

`format_version` **22** — **`varchar(n)` length limits** ([../design/types.md §15](../design/types.md)).
A `text` column entry now appends, in the **typmod slot** (where a `decimal` appends precision/scale),
a single **`u32 varchar_max_len`** big-endian — `0` = unbounded (a plain `text` / `varchar` / `string`
column), `1 … 10485760` = the `varchar(n)` / `string(n)` length limit. A composite type's `text`
**field** carries the same `u32` in its typmod slot. The stored **value** codec is unchanged (`text`
is still `0x00` present ‖ `u16` byte length ‖ UTF-8 — an over-length value is rejected `22001`, or
truncated, *before* it reaches the codec). A file whose every `text` column is unbounded still moves
to v22 by its version byte + meta CRC and a `varchar_max_len = 0` on each text column/field.

`format_version` **21** — **`EXCLUDE` constraints** ([../design/gist.md](../design/gist.md) §7/§8,
GX3). The table entry gains a per-table **exclusion list** *after* the foreign-key list (before
`root_data_page`): `excl_count u16`, then per exclusion the constraint **name** (`u16` length +
UTF-8), the backing **GiST index name** (`u16` length + UTF-8), and an **element vector**
(`elem_count u16`, then per element a `column_ordinal u16` + an `operator_strategy u8` — `&&` = 0,
`=` = 1) — in ascending name byte order (*Exclusion list* in the *Catalog* section below). The
backing GiST index is stored like any GiST index, but the **index list now admits multi-column GiST
indexes**: a leaf/interior bound is the per-column component bounds **concatenated** (each `range_ops`
range body or scalar `[min,max]` key blob), so a single-column GX1/GX2 index is byte-unchanged. An
exclusion constraint owns no extra B-tree beyond its backing index. A table with no exclusion still
moves to v21 by its version byte + meta CRC (every table entry gains `excl_count = 0`).

`format_version` **20** — **GiST indexes** ([../design/gist.md](../design/gist.md), GX1). A per-index
`index_kind = 2` selects the GiST access method, and the index's on-disk form is a persisted **R-tree**
of bounding-predicate nodes, in two new `page_type`s — `5` (GiST leaf) / `6` (GiST interior) (see
*Page header* + *Catalog* below). A leaf entry is `bound_len u16 ‖ encode_range_body(bound) ‖
skey_len u16 ‖ skey`; an interior entry is `bound_len u16 ‖ encode_range_body(union) ‖ child_page u32`;
nodes are ordered canonically (`range_total_cmp`, ties by storage key / subtree-min key) and allocated
post-order, so the tree is a pure function of the indexed row set — byte-identical cross-core. The
catalog index entry is otherwise unchanged (`index_root_page` points at the R-tree root, `0` for an
empty index). A file with no GiST index moves to v20 only by its version byte + meta CRC.

`format_version` **19** — **storable `json` / `jsonb` columns**
([../design/json.md](../design/json.md), slices J1/J1b). A column type can now be **`json`**
(`type_code` 18) or **`jsonb`** (`type_code` 19) — both **plain scalar** catalog entries with **no
extra descriptor** (like `text`/`uuid`; the reserved `has_jsonb_dict` door — json.md §3.2 — stays
clear, zero bytes), so a table with no json/jsonb column is byte-unchanged but for the version byte +
meta CRC. A **`json` value** stores the input text **VERBATIM**, length-prefixed exactly like `text`
(`0x00` present ‖ `u16` byte length ‖ UTF-8). A **`jsonb` value** stores the canonical decomposed
binary form: the `0x00` present tag, then a **self-delimiting tagged-node tree** serialized
depth-first (no outer length prefix — it walks itself, like array/range). Every node leads with a
**one-byte tag** (low nibble = kind, high nibble = flags, reserved `0`): `0x0` null, `0x1` false,
`0x2` true, `0x3` number (the **decimal value body** — `flags ‖ u16 scale ‖ u16 ndigits ‖ groups`),
`0x4` string (an **unsigned LEB128 varint** byte-length ‖ UTF-8), `0x5` **`STRING_DICT`**
(*reserved* — the dictionary door §3; a reader before the dictionary slice rejects it `XX001`), `0x6`
array (varint count ‖ child bodies), `0x7` object (varint count ‖ members — each a string-node key
‖ value node, in canonical key order: length-then-bytewise). A nonzero flag nibble or `STRING_DICT`
is `XX001` data_corrupted. Numbers are exact `decimal` (never binary float); object keys are deduped
last-wins then sorted at parse time, so the bytes are a pure function of the value. Both bodies are
variable-length and ride the **large-value overflow + LZ4 path** like `text`/`bytea`. The goldens
`json_table.jed` / `jsonb_table.jed` pin the bytes `rust == go == ts == ruby`. A reader accepts
**only** version 19.

`format_version` 18 was **reference-only collations** (the
reference-only pivot, [../design/collation.md §2/§5/§9](../design/collation.md)). A referenced
collation is a **kind-tagged catalog entry** (`entry_kind` 3 — the *Catalog* section below), emitted
**after sequences and before tables** (*composites → sequences → collations → tables*), and it is now
**metadata only**: a **flags byte** (bit0 `is_default`) followed by the **name**, the
**`(unicode_version, cldr_version)` version pin**, and the **description** — each a `u16` length +
UTF-8. The **compiled table is NOT in the file**: it is **vendored into the binary** and resolved by
name on open; the recorded version is the pin a future graded verdict checks. This **supersedes
v17's baked snapshot** (the LZ4-compressed `.coll` artifact is gone). The **per-database default
collation** is the `is_default`-flagged entry (no separate header/meta field — `C` ⇒ none flagged). A
**per-column collation** rides the column-entry **flags byte bit 6 `has_collation`**; when set, a
trailing name (`u16` length + UTF-8) follows the default. A `C` (byte-order) column leaves the bit
clear and writes nothing, so a non-collated table is byte-unchanged but for the version byte + meta
CRC. A collation entry owns no B-tree. Each version is a **clean break** — older versions are **not read**
(we are pre-1.0 and owe no on-disk compatibility; CLAUDE.md §1, "we own our surface").

`format_version` 16 was **range columns**
([../design/ranges.md](../design/ranges.md)). A column type can be a **range** (`type_code` 17 —
the *Catalog* table below — followed by an **inline element-type descriptor**, one scalar code, the
same self-describing shape an array column uses one level down). A **range value** is a compact body:
a **flags byte** (bit0 `EMPTY`, bit1 `LB_INF`, bit2 `UB_INF`, bit3 `LB_INC`, bit4 `UB_INC`) followed
by the **present bound bodies** (each the element's value-codec body, no presence tag). The empty
range is the lone flags byte `0x01`; discrete subtypes (`i32`/`i64`/`date`) are stored in PostgreSQL
canonical `[)` form. A range owns no B-tree and carries no default this slice.

`format_version` 15 was **IDENTITY columns**
([../design/sequences.md §13](../design/sequences.md)). A `GENERATED { ALWAYS | BY DEFAULT } AS
IDENTITY` column desugars exactly like `serial` (an **owned** sequence — v14 — plus a `DEFAULT
nextval(...)` expression default — v8 — and `NOT NULL`), so the sequence entry, the owner link, and
the column's expression default are **unchanged**. The only on-disk change is in the **column entry's
`flags` byte**: it gains **bit 4 `is_identity`** and **bit 5 `identity_always`** (set only when bit 4
is, for `GENERATED ALWAYS`; clear for `GENERATED BY DEFAULT`) — the *Catalog* table below. An identity
column thus also carries bit 1 (`not_null`) and bit 3 (`default_is_expr`, the `nextval` default). A
non-identity column writes both bits 0, so its bytes are the v14 shape.

`format_version` 14 was the **`serial` owned-sequence link**
([../design/sequences.md §12](../design/sequences.md)). A `serial` / `bigserial` / `smallserial`
column creates a sequence that is **owned by** its column; the owner link must persist so `DROP TABLE`
auto-drops the owned sequence after a reopen. The only on-disk change is in the **sequence entry**: the
`flags` byte gains **bit 2 `has_owner`**, and when set, the entry's six i64 fields + flags are followed
by the owner reference — `owner_table_len u16` + owner table name, then `owner_column u16` (the owning
column's 0-based ordinal) — the *Sequence entry* table in the *Catalog* section below. A non-owned
sequence (a plain `CREATE SEQUENCE`) writes nothing after the flags byte, so its bytes are the v13
shape (only the version byte + meta CRC change). No value-codec, key-encoding, or B-tree change.

`format_version` 13 was **GIN inverted indexes**
([../design/gin.md](../design/gin.md)). A GIN index is a second index *kind* beside the ordered
B-tree; it owns an on-disk B-tree exactly as an ordinary index does, so the only catalog change is
in the **index list** of the table entry: each index entry gains a one-byte **`index_kind`**
discriminator (`0` = ordered B-tree, `1` = GIN) between its `index_flags` byte and its
`index_root_page` (*Catalog* below). An ordinary index writes `index_kind = 0`, so every table
entry with indexes grows by one byte per index; a GIN entry's *key bytes* differ (a term ‖
storage-key, [../design/gin.md §4](../design/gin.md)) but the page/record framing does not. The
per-table data B-tree, the value codec, and the meta page are untouched.

`format_version` 12 was **sequences**
([../design/sequences.md](../design/sequences.md)). A sequence (`CREATE SEQUENCE s`) is a
database-level catalog object — a named, persisted, monotonic i64 generator — that owns no B-tree
and adds no value-codec change, so the only on-disk change is a **third kind of catalog entry**:
`entry_kind = 2` (joining `0` = table, `1` = composite-type). A sequence entry carries the name, six
fixed `i64` fields (`increment`, `min_value`, `max_value`, `start`, `cache`, `last_value`), and a
`flags` byte (bit 0 `cycle`, bit 1 `is_called`) — the *Sequence entry* table in the *Catalog* section
below. Emission order across the catalog is **composite-type entries (kind 1), then sequence
entries (kind 2), then table entries (kind 0)**, each group in ascending name byte order; a
sequence is referenced by nothing at load (a `DEFAULT nextval('s')` is stored expr-text, resolved at
evaluation), so it needs no two-pass.

`format_version` 11 was **`FOREIGN KEY` constraints**
([../design/constraints.md §6](../design/constraints.md)). A foreign key is referential metadata
on the *referencing* table — it owns no B-tree and adds no value-codec change — so the only on-disk
change is in the **table catalog entry**: after the index list and before the trailing root-page
pointer, a new **foreign-key list** (`fk_count`, then per FK: the constraint name, the local-column
ordinal list, the referenced table name, the referenced-column ordinal list into the parent, and a
one-byte `on_delete`/`on_update` action field — *Foreign-key list* in the *Catalog* section below).
The per-table data B-tree, the value codec, and the meta page are untouched. A file with no foreign
keys still moves to v11 (the version byte + meta CRC change, and every table entry gains an
`fk_count = 0`).

`format_version` 10 was **array (`T[]`) columns**
([../design/array.md](../design/array.md)). An array is a **structural** type (no catalog object —
the element type is carried inline), so the only on-disk change is in the **column entry**: a new
**`type_code = 15`** (the *Stable type codes* table) followed by the **element-type descriptor**
(the element's own type code, then — for a composite element — its name; *Array column* below) in
place of a scalar's typmod slot. A value is the compact **array body** (`ndim ‖ flags ‖ per-dim
(len, lb) ‖ optional null bitmap ‖ element bodies` — *Value codec* below); a fixed-width element
carries **no per-element length prefix**. The per-table data B-tree and the meta page are
untouched. A file with no array columns still moved to v10 (only the version byte + meta CRC
change).

`format_version` 9 was **composite (row) types**
([../design/composite.md](../design/composite.md)). A user-defined composite type
(`CREATE TYPE addr AS (street text, zip i32)`) is a database-level object, so the catalog —
through v8 a chain of **table** entries — became a chain of **kind-tagged** entries. Three
coupled changes, all in the catalog (the per-table data B-tree and the meta page untouched):

1. **Every catalog entry gains a leading `entry_kind` u8**: `0` = a table entry (the v8 layout,
   unchanged after this byte), `1` = a composite-type entry. Composite-type entries are emitted
   **first** (ascending name byte order), then table entries (ascending name byte
   order); `item_count` counts all entries, packed greedily exactly as before. The catalog stays
   a uniform "sequence of entries" — no special head page, no separate page chain.
2. **A composite-type entry** carries the type's name and ordered field list (the *Composite-type
   entry* table below). A composite type used as a column type is referenced **by name**, with a
   new **`type_code = 14`** (the *Stable type codes* table) followed by the type name in the
   column entry's typmod slot.
3. **Load is two-pass**: collect every composite-type entry into a name→definition map, validate
   that every referenced composite name exists and the reference graph is **acyclic** (a dangling
   or cyclic reference is `XX001`), then build the tables (resolving each composite column's name).

A file with no composite types still moved to v9 (the version byte changed, and every table entry
gained the leading `entry_kind = 0`).

`format_version` 8 was an **expression column default**.
A column's `DEFAULT` may be a non-constant expression (a function call like `uuidv7()`,
arithmetic like `1 + 1`) rather than only a constant literal
([../design/constraints.md §2](../design/constraints.md)). The per-column flags byte gained
**bit3 `default_is_expr`**: when set, the default's **expression text** — a length-prefixed
UTF-8 string, the parsed token sequence re-rendered by the same closed token table a `CHECK`
uses (*Check-expression text* below) — is written after the typmod **in place of** the
value-codec default that `bit2 has_default` writes. The two bits are **mutually exclusive**.
On load the text re-parses with the ordinary expression parser (unparsable text is kept, like a
stored check); the write paths evaluate it per row. A constant-literal default still takes the
`bit2` value-codec path unchanged.

`format_version` 7 was the **per-page checksum on every body page** (catalog / B-tree node /
overflow), the on-disk-integrity layer that lets the loader **detect silent corruption** of a
live page rather than returning wrong results or panicking
([../design/storage.md §6](../design/storage.md)). Two coupled changes:

1. The **page header grows from 12 to 16 bytes** — a `crc32` (u32) is appended after
   `next_page` (*Page header* below). Through v6 only the meta slots were checksummed; a
   bit flip in any other page went undetected. Now **every** body page carries a
   CRC-32/IEEE over its own bytes, verified the instant the page is parsed (`XX001` on
   mismatch). Corruption is caught the moment the page is read: a catalog or interior
   (routing-spine) page — the pages open reads — is caught at **open**; a leaf or overflow
   page, which open no longer reads (open reads only the interior spine — *Reclamation*
   below), the moment it **faults in**.
2. Because the header is 4 bytes wider, the page payload `C = page_size − 16` shrinks by 4
   and the byte layout of every multi-record page shifts (`RECORD_MAX` falls from 116 to
   114 at the 256-byte fixture size). The **`− 12` inside `RECORD_MAX`** is *unchanged* — it
   reserves three interior child pointers (`4·3`), which is independent of the header width
   (it merely coincided with the old 12-byte header). The meta page (its own 36-byte layout
   and CRC over `[0, 32)`) is **untouched** except for the `format_version` value.

`format_version` 6 was the per-index **flags byte** carrying the `unique` bit
([../design/indexes.md §8](../design/indexes.md),
[../design/constraints.md §5](../design/constraints.md)): each catalog index entry gained
an `index_flags` u8 between its key ordinals and its root page — bit0 `unique`, the rest
reserved (written 0, read-validated).

`format_version` 5 was the **secondary-index catalog reshape**
([../design/indexes.md](../design/indexes.md)). Three changes:

1. The catalog table entry records the **primary key as an explicit ordinal list in key
   order** (`pk_count` + ordinals — *Catalog* below). Column-flag **bit0 is retired**
   (reserved, written 0): the list is the single authority, and an order independent of
   declaration order is now expressible — which lifted the composite-PK order narrowing
   ([../design/constraints.md](../design/constraints.md) §3).
2. The catalog table entry gains the table's **index list** (name + key-column ordinals +
   root page, in ascending name byte order).
3. Each index is an on-disk **B-tree of empty-payload records** — the same node pages,
   split/merge rules, and commit model as a table tree; only the record's value-column
   count (zero) differs (*The per-table data B+tree* below).

`format_version` 4 added **`CHECK` constraints to the catalog table entry** (a per-table
list of `(name, expression-text)` pairs after the column entries — *Catalog* below;
[../design/constraints.md](../design/constraints.md) §4); a catalog-only change.

`format_version` 3 was the **page-backed copy-on-write B-tree** format (Phase 6) plus
**out-of-line overflow pages** and **transparent LZ4 compression** for large values (the
*Large values* section below; [../design/large-values.md](../design/large-values.md)).
Compression (large-values.md Slice B) landed **additively within v3**: the `0x03`/`0x04`
forms were reserved by the overflow slice, so no second version bump.

The P6.1 page-backed B-tree (`format_version` 2) changed exactly two things from the step-5b
whole-image format (`format_version` 1):

1. **Each table's rows live in a per-table on-disk B-tree** (interior + leaf node pages),
   not a flat record chain. The B-tree's node layout and its **size-driven split/merge
   rules** are now a §8 **byte contract** (they were a private in-RAM detail through Phase 5
   — transactions.md §3). Fan-out is governed by **page fit**, not a key count, so a node
   fills its page (the SSD / TB-scale goal — storage.md §1).
2. **Commit is incremental copy-on-write.** A commit writes only the **dirty** pages a
   mutation introduced (the path the copy-on-write B-tree copied, plus the rewritten catalog)
   to fresh appended slots, then publishes the new root by writing the **alternate meta slot**
   — not a whole-image rewrite. The meta page gains a **relocatable** catalog-root pointer and
   real **slot alternation** (storage.md §4).

Through v2 the stable type codes, the catalog table-entry encoding, the CRC, and the
order-preserving keys stayed byte-identical to v1, and the **value codec** did too. **v3 extends the
value codec** — and only it — with the external and compressed value states (three new presence-tag
values + a per-row overflow chain; *Value codec* / *Large values* below); every **inline-plain** and
**NULL** value is still byte-unchanged, and the type codes / catalog / CRC / keys are untouched.

**Reclamation (P6.2 + v25)** — the allocator reuses dead pages from a free-list (see *Reclamation*
below), so a file no longer grows without bound across its lifetime. **v25 persists the free-list**
(meta offset 28 → a `page_type 7` chain), so open reads it directly instead of reconstructing it by
walking every leaf, and pairs it with **continuous within-session reclamation** (orphans returned at
each commit, under the reader watermark) so the persisted list stays bounded. Live overflow chains
(v3) are kept reachable and never freed; a dead chain (from an updated/deleted row) is reclaimed at
the next within-session rebuild. **Open reads only the interior spine**: with the free-list read from
the persisted chain, the *last* reason open touched every leaf — summing the per-table row count from
each leaf header — is replaced in v28 by the exact catalog `row_count`, so `read_skeleton` builds the
interior skeleton without reading the leaf level ([../design/storage.md §6](../design/storage.md)). A
**no-PK** table is the lone exception:
its synthetic rowid is reconstructed as `max key + 1` from the rightmost leaf.

## Conventions

- **All multi-byte integers are big-endian, unsigned** unless stated, consistent with the
  key encoding's MSB-first rule ([encoding.md](../design/encoding.md)).
- **Reserved fields are written as zero and required to be zero on read.** A nonzero
  reserved field, bad magic, unsupported version, or bad checksum is a structured
  `data_corrupted` (SQLSTATE `XX001`) error.
- A page index of **0** means "none"/absent (an absent child pointer, an empty table's root,
  an end-of-chain `next_page`). Pages 0 and 1 are the meta slots, so 0 is an unambiguous
  sentinel — no real body page ever lives at index 0 or 1.
- **Page roles are not positional** (unlike v1). Page 0/1 are the meta slots; every other
  page is a body page (a B-tree node of the catalog or of a table or index, or a chain page) whose role is discovered only
  by following pointers from the meta — never by its index. On-disk, body pages appear in
  **allocation order** (see *Allocation & incremental commit* below).

## Page model

The file is a flat array of fixed-size **pages**; the page size is a format parameter
recorded in the meta page (**default 8192**; the golden fixtures use **256** so the hex stays
reviewable). It must be a **power of two** in **`[256, 65536]`** — i.e. one of the nine values
`{256, 512, 1024, 2048, 4096, 8192, 16384, 32768, 65536}`. `MIN_PAGE_SIZE = 256` is the floor
(comfortably above the structural minimum `PAGE_HEADER + 36 = 52`, below which the 36-byte meta
header would not fit) and `MAX_PAGE_SIZE = 65536` (64 KiB) the ceiling. A core **rejects** any
other page size — `0A000` when serializing (`create`), `XX001` when reading a file's meta
(`open`). The **power-of-two** requirement keeps every page boundary aligned to the device's
logical/physical sector (the SSD target, CLAUDE.md §9) — a non-power-of-two page straddles sector
boundaries and forces read-modify-write amplification — and collapses the legal set to nine
values, shrinking the cross-core test matrix; it also matches SQLite (the identical rule) and
PostgreSQL (`BLCKSZ` is a compile-time power of two). The **maximum** bounds the largest single
page allocation: without it a corrupt or hostile file could record a multi-gigabyte `page_size`
and force that allocation before any content is validated (the untrusted-input concern, CLAUDE.md
§13). `page_count = file_size / page_size`. Every page is zero-filled to exactly `page_size`. Two
page-payload capacities derive from the page size and recur throughout:

```
C             = page_size - 16                    # PAGE_HEADER (v7); the bytes a page body may hold
RECORD_MAX(K) = max(0, floor((C - 12 - 16·K) / 2))  # table disposition target; admission uses page fit
```

The `- 16` in `C` is the **v7 page header** (12-byte v6 header + a 4-byte per-page `crc32`).
The reserve inside `RECORD_MAX` is a separate quantity used by table-record compression and
externalization. Its value is deliberately kept from v23
([../design/bplus-reshape.md §4.2](../design/bplus-reshape.md)). When `C ≥ 12 + 16·K` and
both records reach that target, the overhead bound `leafOverhead(2, cols) ≤ 7 + 7·K`
gives `2·RECORD_MAX(K) + leafOverhead(2, cols) ≤ C`. Such a leaf overflows only at `N ≥ 3`.
The target is not an additional admission limit: irreducible fixed slots, pointers, or key
bytes may leave a larger record. Its complete leaf and every resulting interior must fit.
Key-only index entries do not run the disposition planner: they retain the full encoded entry key,
including the storage-key suffix, and are admitted by the actual leaf and interior page-fit rules
([../design/indexes.md §4](../design/indexes.md)). A one-entry index leaf needs `5 + key_len ≤ C`.
If later mutations require a separator or a split that cannot fit, that mutation fails `0A000`
before storage work. Interior nodes have **no record cap**; the separator is a copy of a boundary
key (the term and maximum for GIN), and every resulting interior must fit, including a new one-separator root. No index key is
truncated or spilled to make it fit (*Fan-out* below).

`leafOverhead(N, cols)` is the bytes a leaf's payload carries **beyond** `Σ record_size`, before
the content-dependent savings of *Fan-out* — the leaf flags byte, the key directory (`2·N`, or the
2-byte key length of a fixed-key tree), the column directory (`2·(K+1)`), and each stored column
region's header: a **fixed-width** column contributes its flags byte + null bitmap
(`1 + ceil(N/8)`), a **variable-width** column its flags byte + value directory (`1 + 2·N`), and an
**elided** key column nothing (*Leaf node* below; `F` and `V` count the table's stored fixed and
variable columns, `E` its elided ones, `F + V + E = K`):

```
leafOverhead(N, cols) = 1 + keyDir(N) + 2·(K+1) + F·(1 + ceil(N/8)) + V·(1 + 2·N)
keyDir(N)             = 2      for a fixed-key tree
                      = 2·N    otherwise
```

| page index | role |
|---|---|
| 0 | meta slot 0 |
| 1 | meta slot 1 |
| ≥ 2 | body pages: the nodes of the catalog tree and of each table and index tree, and their chain pages, allocated dynamically |

## Meta page (pages 0 and 1)

Two slots for torn-write-safe publication, with dirty-page validation since v33
([../design/validated-cow.md](../design/validated-cow.md)). All multibyte fields are big-endian.

| offset | size | field |
|---|---|---|
| 0  | 4 | `magic` = `4A 45 44 42` (ASCII `JEDB`, for the engine `jed`) |
| 4  | 2 | `format_version` (u16) — current = **`95`** |
| 6  | 2 | reserved (0) |
| 8  | 4 | `page_size` (u32) |
| 12 | 8 | `txid` (u64) — commit counter; the highest valid slot wins on open |
| 20 | 4 | `root_page` (u32) — the **root node of the catalog tree** (*Catalog*; relocatable; a body page, so ≥ 2 and never 0) |
| 24 | 4 | `page_count` (u32) — committed logical high-water; physical preallocation may extend beyond it |
| 28 | 4 | `free_list_head` (u32) — **new in v25**: the first free-list page (`page_type 7`), or `0` for an empty free-list. A non-zero head must satisfy `2 ≤ head < page_count` (else `XX001`). Replaces the v24 reserved-zero field; a reader loads the free-list from this chain instead of reconstructing it (*Reclamation* below) |
| 32 | 4 | `crc32` (u32) — CRC-32/IEEE of `[0, 32)` concatenated with `[36, page_size)` |
| 36 | 4 | `manifest_head` (u32) — first manifest overflow page, or 0 |
| 40 | 4 | `manifest_entries` (u32) — total dirty body/free-list entries, including inline entries |
| 44 | 4 | `manifest_pages` (u32) — number of overflow-chain pages |
| 48 | 8 | `manifest_crc32` (u64 field) — **v53**: the CRC-32/IEEE identity of the complete overflow chain in the low 4 bytes, the high 4 bytes zero; the whole field 0 when no chain (through v52 a CRC-64) |
| 56 | 4 | `live_pages` (u32) — **new in v34**: the exact count of pages reachable from `root_page` (*Live page count* below). Must be `≤ page_count − 2` |
| 60 | 4 | `remap_entries` (u32) — **new in v53**: the entries of the remap list (*Remap list* below), at most `cap` |
| 64 | variable | the inline manifest: the first `min(manifest_entries, I)` entries (*Commit manifest*), then zero padding up to the remap region |
| `hi − entry_size·cap` | `entry_size·cap` | the remap region (*Remap list*): `remap_entries` entries, then zero |

`page_size` lives at a fixed offset so a reader can learn it before it knows where page 1
begins (page 1 starts at byte `page_size`).

**Checksum.** CRC-32/IEEE (reflected, polynomial `0xEDB88320`, init `0xFFFFFFFF`, final XOR
`0xFFFFFFFF`) — the standard zlib CRC32. Pinned by the vector
`crc32("123456789") == 0xCBF43926`. The parameters, covered bytes, and resulting `u32` are the
language-neutral contract; cores may use safe table implementations or standard-library/runtime
acceleration as long as they produce byte-identical results. Feeding multiple spans must be
equivalent to checksumming their concatenation; raw versus finalized internal register state is
implementation machinery.

**`root_page` is relocatable.** It names the root node of the catalog tree (`page_type` 2 or 3;
through v55 the head of the catalog chain), which moves whenever a commit writes that node fresh. A
reader **must** follow `root_page`; it may not assume `2`. The catalog tree always has a root
(*Catalog*: the database entry), so a `root_page` of 0 is never valid.

**Slot alternation (writing).** A commit writes its meta to the slot that does **not** hold the
**newest durable meta** (the *floor*, [../design/validated-cow.md](../design/validated-cow.md) §4).
Under `synchronous = on` every commit is durable before the next begins, so this is slot
**`txid & 1`** (even `txid` → slot 0, odd → slot 1): consecutive `txid`s alternate slots, and a commit
overwrites only the **older** slot, leaving the previously-published meta intact throughout the write
— so a torn meta write always falls back to a complete prior snapshot whose body pages are still
present (copy-on-write never overwrote them). `create` seeds **both** slots with the initial
`txid = 1` meta, so two valid slots exist from the first moment (the first even-`txid` commit then
overwrites slot 0). An opener takes the selected candidate's slot as the floor slot, or slot
`txid & 1` when both slots fully validate, including their manifests, and carry the selected `txid`.
A matching header alone never makes an incomplete sibling the floor. **New in v49:** under
`synchronous = off` every commit pending after the floor writes the same non-floor slot, so a valid meta may sit in either
slot whatever its `txid` parity, and its manifest also lists every body page written since the floor.
Slot selection on open is unchanged; the version bump keeps a v48 writer, which always writes
`txid & 1`, from overwriting the only durable fallback of such a file.

**Opening (slot selection).** Validate each candidate's magic, exact current version, fixed page size,
reserved fields, full-page CRC, page-count bounds, root, free-list, and live-count bounds, and
manifest below.
Choose the fully validated candidate with highest `txid`; ties prefer slot 0. A structurally invalid,
torn, or dependency-mismatched candidate permits trying the other slot. Neither valid → `XX001`.
An actual host I/O error propagates rather than silently selecting an older snapshot. Load the chosen
meta's persisted free list after selection. Recovery reads the latest dirty set as well as the usual
catalog/interior skeleton; it does not walk every inherited leaf. Logical catalog and free-list
validation follows candidate selection. A malformed selected free-list (cycle, out-of-range or
non-increasing entries, or entries overlapping its own chain or protected manifest dependencies)
is `XX001`; it does not retry an older candidate. This is the same distinction as a checksum-valid
catalog with invalid logical contents. Manifest validation proves the expected bytes reached
storage; it is not a semantic validation of the entire database.

### Live page count (v34)

`live_pages` is the size of the set of pages a reader reaches from `root_page`: each node page of
the catalog tree, of every table B+tree and of every B-tree, GIN, or GiST index, and each overflow
page of a value an in-tree record externalizes (a catalog entry's body included). Meta slots,
free-list pages (`page_type 7`), manifest pages (`page_type 8`), and dead pages are not counted. A from-scratch image writes
`page_count − 2`, since every body page is live. An incremental commit writes the count it derives
from the previous one ([../design/memory.md §8.7](../design/memory.md)), so open never walks the
file to learn it. A reader bounds the field but cannot cheaply verify it; the Ruby reference checks
every golden's count against the pages its decoder reaches. An in-memory store's meta, which is
never reopened, carries `0`.

### Commit manifest (v33; narrow entries and the page stamp v53)

An entry is `page_index u32` followed by `crc32 u32` (8 bytes; through v52 a 12-byte entry with a
CRC-64). Entries are globally strictly increasing by page index, unique, and within
`[first_body, page_count)`. A nonempty manifest includes any nonzero free-list head; it need **not**
include the catalog root, because a commit that changes no catalog entry writes no catalog page
(*Catalog*). Referenced pages must have type 2–7 and a valid ordinary page CRC-32; a manifest page
cannot be a dirty-body entry.

- **Plaintext page:** the entry's `crc32` is the page's own header `crc32` field. The writer copies it;
  a reader checks the page against its own checksum, as for any read, and additionally requires the
  field to equal the entry. Unlike checking the self-CRC alone, this binds the content this
  transaction wrote and rejects an older but internally checksum-valid page at a reused address, with
  probability 2⁻³² per lost page write.
- **Encrypted page:** the page has no plaintext checksum, so the entry's `crc32` is the CRC-32/IEEE of
  its complete stored ciphertext ([encrypted.md](encrypted.md) §6). This check is keyless; the AEAD tag
  a pointer binds is the authenticating check.

**The stamp window.** A listed plaintext page must also carry a page stamp (*Page header*) from the
txid window `(floor, newest]`, where `newest` is the candidate meta's `txid` and `floor` is the `txid`
of the other meta slot when that slot is structurally valid and older. The page passes when
`(stamp − floor) mod 2¹⁶ ∈ [1, newest − floor]`. Under `synchronous = on` the window is one commit;
under `synchronous = off` a cumulative manifest lists every page written since the durability floor,
each stamped by its own commit, and a batch is far shorter than 2¹⁶ commits, so the check is exact.
When the other slot is not older (torn, or the candidate is itself the fallback), or the window spans
2¹⁶ or more, every stamp passes and the CRC-32 is the only check. A stale page left by a lost write
carries the stamp of the commit that really wrote it, so it fails outright unless it is exactly
65,536·k commits old. An encrypted page's stamp is sealed and is not checked here. The stamp is
checked **only** in manifest validation, never on an ordinary page read: a retained interior, a
catalog node no later commit wrote, and a shared overflow chain keep the older stamp of the commit
that wrote them.

CRC-32/IEEE is the meta checksum's routine (*Checksum* above). Neither checksum is authentication.

The inline manifest fills the manifest area `[lo, hi)` up to the remap region: `lo = 64`, `hi =
page_size` (encrypted: `lo = 96`, `hi = page_size − 40`, [encrypted.md](encrypted.md) §6), and its
capacity is `I = floor((hi − lo − entry_size·cap) / 8)` (*Remap list* gives `entry_size` and `cap`).
It is filled maximally:

| page size | variant | remap `cap` | inline `I` (v53) | v52 |
|---|---|---|---|---|
| 256 | plaintext | 6 | 16 | 16 |
| 4096 | plaintext | 134 | 336 | 336 |
| 8192 | plaintext | 270 | 678 | 677 |
| 1024 | encrypted | 11 | 75 | 74 |
| 8192 | encrypted | 103 | 672 | 671 |

The inline capacity is also the `synchronous = off` batch cap ([../design/validated-cow.md](../design/validated-cow.md) §4).
Remaining entries occupy a `page_type = 8` chain with this layout:

| offset | size | field |
|---|---|---|
| 0 | 16 | ordinary body header: type 8, flags 0, the stamp of the owning meta's `txid` (bytes 2–3), entry count, next page, CRC-32 |
| 16 | 8 | transaction id; must equal the owning meta's `txid` |
| 24 | 4 | zero-based chain ordinal |
| 28 | 4 | reserved (0) |
| 32 | variable | up to `O = floor((page_size - 32) / 8)` entries; zero padding |

A manifest page is always written by the commit whose meta names it, so its stamp must equal that
`txid`'s low 16 bits exactly. Chain page ids are unique, within `[first_body, page_count)`, and
disjoint from all dirty-page entries. Every non-final link points to the next chain page; the final
link is zero, and the visited count is exactly `manifest_pages`. Entries fill each page to
`min(O, remaining)`; monotone allocation can leave empty trailing pages, whose headers and zero tails
remain validated. The owning meta's `manifest_crc32` is the CRC-32 of the concatenated
`page_id u32 || complete_encoded_page` for each chain page in chain order. This binds stale chains,
pointer changes, and every header and padding byte. Counts and bounds are checked before allocation or
dereferencing; cycles and surplus entries fail.

Zero dirty entries denote a **bootstrap** whole-file image and require all manifest descriptor fields
and the inline manifest area to be zero; its remap region is validated as any other (*Remap list*): a
from-scratch image's is empty, and a page-identical backup copies its source generation's list.
Nonzero entries with no overflow require head, page count, and chain digest zero. Nonzero overflow
count requires a nonzero head. All unused bytes are zero. A candidate with a complete manifest is
accepted only after every listed page passes its checks.

### Remap list (v53)

> In the interior page `parent`, the child pointer in slot `slot` names a page the node has since
> moved off; the subtree root is at `page`. The pointer's own on-disk value is ignored.

An entry is:

| offset | size | field |
|---|---|---|
| 0 | 4 | `parent` (u32) — the interior page the pointer lives in |
| 4 | 2 | `slot` (u16) — which child pointer, in `[0, item_count]` |
| 6 | 4 | `page` (u32) — where that subtree root is now |
| 10 | 16 | `tag` — **encrypted files only**: the AEAD tag of `page`, as every bound pointer carries ([encrypted.md](encrypted.md) §2) |

So `entry_size` is 10 plaintext and 26 encrypted, and `cap = floor(floor((hi − lo) / 3) / entry_size)`:
one third of the manifest area at every page size. The region is the last `entry_size·cap` bytes of
the area. Its `remap_entries` entries are written ascending by `(parent, slot)` from the region's
start, and the rest of the region is zero. It lies inside the meta CRC, and inside an encrypted meta's
seal. There is no marker: the version fixes the layout.

**Validation**, with the other header bounds and before any page is read: `remap_entries ≤ cap`;
entries strictly ascending by `(parent, slot)`; `parent` and `page` both in
`[first_body, page_count)`; `page ≠ parent`; `page` values pairwise distinct; the rest of the region
zero. Any failure makes the candidate structurally invalid, and the other slot may be tried.

**Resolution** is per page, one lookup per slot, never transitive: a reader reading the interior page
at index `p` resolves its slot `i` through the entry `(p, i)` when one exists, and reads the resulting
page's own pointers the same way. When a pointer is resolved the parent is necessarily `page_type 3`;
an entry naming a slot greater than the parent's `item_count` is `XX001`. In an encrypted file the
resolved pointer's tag is the entry's, and the target must authenticate under it as any pointer-bound
page does. The list is applied everywhere an interior's pointers are read from disk: the open-time
skeleton, a demand-paged interior read, the integrity check, the free-list rebuild's walk, and a
backup's walk.

**Scope.** Interior pages of the catalog tree (v56), of a table B+tree and of a B-tree or GIN index
only. GiST pages and leaves never use deferred pointers. A
tree root that moves is recorded by a put of its table's state entry (*Table state entry*). The list
is in the meta, so resolving the catalog tree's own interiors needs nothing from the catalog.

Allocation is specified in [validated-cow.md §2](../design/validated-cow.md#2-reuse-proof-and-deterministic-allocation):
reserve manifest pages from safe free pages before high-water, replan free-list pages with those
ids excluded, and monotonically increase reservation until enough capacity exists. The persisted
free list excludes all pages this commit writes (body, free-list, and manifest). This is necessary
even for newly written pages no longer reachable from the live root. Recovery stabilization and
poisoned-handle behavior are part of the durable protocol, not additional on-disk fields.

## Page header (body pages, 16 bytes — v7)

| offset | size | field |
|---|---|---|
| 0 | 1 | `page_type` (u8) — `1` = **retired** (v56; through v55 a catalog chain page, now `XX001`), `2` = B-tree **leaf**, `3` = B-tree **interior**, `4` = overflow; `5` = GiST **leaf**, `6` = GiST **interior**; `7` = **free-list**; `8` = **commit manifest overflow** (v33, above) |
| 1 | 1 | `page_flags` (u8) — `0` on every page; a set bit is `XX001`, **on every page type from v56** (through v55 the check was made on catalog pages only). v48–v55: bit0 `continued` on a catalog chain page whose entry ran on to the next |
| 2 | 2 | `stamp` (u16) — **new in v53**: the low 16 bits of the `txid` of the commit that wrote the page (reserved zero through v52). Checked only in manifest validation (*Commit manifest*); a page an ordinary read reaches is checked by its CRC-32 alone |
| 4 | 4 | `item_count` (u32) — keys `N` (B-tree node) / entries (GiST node, free-list, manifest) on this page. A GiST node has at least one entry, and all of them lie within its payload ([gist.md §4.1](../design/gist.md)), otherwise `XX001`. An empty GiST tree has no root page. |
| 8 | 4 | `next_page` (u32) — overflow / free-list / manifest: next page of the chain, or 0. B-tree nodes write `0` here. |
| 12 | 4 | `crc32` (u32) — **new in v7**: CRC-32/IEEE over the page bytes *excluding this field* — i.e. `[0, 12)` then `[16, page_size)`, covering the header, the payload, and the zero-fill tail |

The payload follows at offset **16** and is zero-filled to `page_size`.

**Per-page checksum (v7).** Every body page (leaf `2`, interior `3`, overflow
`4`, free-list `7`) carries a `crc32` over all its own bytes except the 4-byte field itself. It uses
the **same CRC-32/IEEE** routine and polynomial as the meta slot (below). A reader computes the
checksum the instant it parses a page and rejects a mismatch as `data_corrupted` (`XX001`).
Because *every* page read funnels through one parse — including the demand-paged leaf fault
and the open-time free-list chain walk (v25 — which reads the persisted `page_type 7` pages by
header) — a single-bit flip in any live page is **detected**, not silently served. The
checksum is part of physical page I/O and is **not** a metered cost unit (it is invisible to
the deterministic `page_read` cost, like the buffer pool — [../design/cost.md](../design/cost.md),
CLAUDE.md §13). The zero-fill tail is covered too: a committed page's tail is always zero, so
the CRC is a deterministic function of the page's logical content (a §8 byte contract).

## Catalog (a B+tree rooted at `root_page`, v56)

The catalog is one more copy-on-write B+tree
([../design/catalog-tree.md](../design/catalog-tree.md)). Its records are the catalog's **entries**:
one or more per catalog object, plus the database entry below. Its root node is the page the meta's
`root_page` names. Through v55 the catalog was a chain of `page_type 1` pages, rewritten whole by
every commit that changed a byte of it.

**The tree.** Its pages are table-tree pages (*The per-table data B+tree* below): `page_type 2`
leaves and `page_type 3` interiors under the split and merge contract of *Fan-out*, with a value past
the record target compressed and externalized by the ordinary planner (*Large values*). Its shape is
fixed by the format and stored nowhere:

- a record's **key** is the entry's key (*Keys* below), used as the storage key as it is. It is not
  derived from a column, no column is elided, and the tree is never `fixed_key`;
- a record has **one value column**, `body`, of type `bytea` and never NULL (`K = 1`): the entry's
  body.

No symbol table and no collation applies to it. Every rule below on a body's fields is about the
body's bytes, whatever form the leaf stores them in (inline, compressed, or on an overflow chain).

**Keys.** A key is `group u8 ‖ name_key ‖ suffix`, compared as bytes:

| group | entry | `name_key` | `suffix` | body |
|---|---|---|---|---|
| `0` | database | none | none | empty |
| `1` | composite type | the type's name | none | *Composite-type entry* |
| `2` | sequence | the sequence's name | none | *Sequence entry* |
| `3` | collation reference | the collation's name | none | *Collation reference entry* |
| `4` | table definition | the table's name | none | *Table definition entry* |
| `5` | table state | the table's name | none | *Table state entry* |
| `6` | column statistics | the table's name | `column_ordinal u16 ‖ stats_kind u8 ‖ item_ordinal u16` | *Column-statistics entries* |
| `7` | view | the view's name | none | *View entry* |
| `8` | enum type | the type's name | none | *Enum-type entry* (v57) |
| `9` | domain | the domain's name | none | *Domain entry* (v58) |
| `10` | type directory | the type's name | none | *Type directory entry* (v74) |
| `11` | function definition | `name(type,…)` | none | *Function entry* (v76) |
| `12` | operator definition | `symbol(left,right)` | none | *Operator entry* (v77) |
| `13` | aggregate definition | `name(type,…)` | none | *Aggregate entry* (v77) |
| `14` | cast definition | `source,target` | none | *Cast entry* (v77) |

`name_key` is the `text-terminated-escape` key encoding of the name's exact bytes
([../design/encoding.md §2.4](../design/encoding.md)): each `00` byte is written `00 FF`, and the
terminator `00 01` follows. It is self-delimiting and orders names by their bytes, a name before
every name it is a prefix of. The database entry's key is the single byte `00`. Suffix fields are
big-endian. A reader recovers an entry's name from its key, and **no body repeats a field its key
carries**: a body is the v55 entry without its `entry_kind` and name (and, for statistics, without
the suffix fields). The name keeps its original case, as it did in the entry.

A key whose group is above `14`, whose `name_key` is malformed or unterminated, that has bytes after
the terminator in a group with no suffix, whose group-`6` suffix is not exactly 5 bytes, or whose
name is not valid UTF-8, is `XX001`. Two records cannot share a key, so a name is unique within its
group. A name is an identifier of at most 63 bytes ([../design/api.md](../design/api.md),
`MAX_IDENTIFIER_LENGTH`), so a key is short beside a page of any size; one too long for a node would
be `0A000` by the tree's ordinary rule.

Key order is the catalog's order: the database entry, then composite types, sequences, collation
references, table definitions, table states, statistics, views, enum types, domains, and the type
directory, each group in ascending byte order of the name (statistics by table name, then `column_ordinal`, `stats_kind`, `item_ordinal`).
Apart from the table states, this is the order the chain emitted through v55, so a collated table's
definition is still read after the collation entry it references.

**The database entry** is always present, from the image `create` writes onward. It describes no
object. It is there so that the catalog tree always has a record: the tree is never empty, its root
is always a page, `root_page` is never 0, and the rule that no committed leaf is empty (*Fan-out*)
holds for the catalog's root too. A catalog with no database entry, or whose database entry has a
non-empty body, is `XX001`. A later version may give it a body.

**Commit.** After a commit has allocated every table and index tree, so that their roots are known,
it edits the catalog tree it inherited from the committed generation:

1. it **deletes** each committed key the new catalog lacks, and **puts** each entry of the new
   catalog that is new or whose **body bytes differ** from the committed entry's. The deletes and
   puts are applied together in ascending key order;
2. a commit that must write a page and, after step 1, has no tree page to write (no dirty B-tree
   node, the catalog tree's included, and no GiST page) puts the database entry with its unchanged
   body. Two commits must write a page: one under `synchronous = off`, since a relaxed batch is
   open while its pending set is non-empty
   ([../design/validated-cow.md](../design/validated-cow.md) §4); and one a page client makes, since
   its commit delta lists at least one page ([../pageservice/README.md](../pageservice/README.md)
   §3.5), whatever its owner's `synchronous` setting. This is the only put of an entry whose bytes
   are unchanged, and being a put alone it moves no entry between leaves;
3. it writes the tree's dirty nodes as any tree's (*Allocation & incremental commit*), after the
   catalog steps of *Deferral*.

Which entries a commit puts is a function of the two catalogs, so every core builds the same tree.
How a core finds them is its own business (tracking the objects a transaction changed, or encoding
everything and comparing), provided it puts no entry whose bytes are unchanged outside step 2. A
commit that changes no entry, and takes neither step 2 nor the catalog steps of *Deferral*, writes
no catalog page and publishes the `root_page` it inherited: an `UPDATE` that reaches its leaf under
a retained root interior is one.

**A from-scratch image** (*From-scratch image*, at the end of *Trailing truncation*) does not carry
a catalog tree over. It builds one by putting every entry of the catalog, in ascending key order,
into an empty tree, and writes every node of it. The catalog pages of a from-scratch image are
therefore a function of the catalog alone, not of the history of DDL behind it, which is what lets a
golden pin them. A core that goes on committing after writing such an image (host compaction)
continues from the tree it built.

**Load.** The reader walks the tree in key order, its interiors resolved through the *Remap list*,
and decodes each entry by its group. **The type directory comes first** (v74): its group sorts last,
but every type reference in a table definition, composite type or domain is an index into it, so a
reader collects the group-`10` entries before it decodes any other, and resolves each against the
handle's registry once (*Type directory entry*, "Resolution"). A reader that decodes the typed
entries before it builds anything from them finishes the directory's typmod-dependent checks then
(each used typmod against the registered type), so availability is a property of the entry and is
fixed for the whole open. It is two-pass for composite types (v9): every group-`1` entry
is collected into a name→definition map, every composite **referenced** by a column or a field is
checked to exist and the reference graph to be **acyclic** (a dangling or cyclic reference is
`XX001`), and only then are the tables built, each composite column's type name resolved against the
map. Because of nested composites a single pass cannot guarantee a referenced type is already read
(name order does not imply dependency order). A sequence entry is self-contained and is registered
as it is read. Every table definition must have exactly one table state entry, and every table state
entry a definition (*Table state entry*). Statistics resolve after the tables, and views after
everything they may depend on.

**Field lengths.** The fields inside a body keep their lengths: an expression text stored with a
`u16` length (a column `DEFAULT`, a `CHECK`, an expression index key, a partial-index predicate)
longer than 65535 bytes is `0A000` at commit, before any page is written. A body has no length limit
of its own beyond a stored value's. One too long for a leaf record goes to an overflow chain like
any large value; through v55 an entry longer than a page spanned `continued` chain pages (v48).

### Table definition entry (group `4`)

A table's definition. Its key carries the table's name (original case — it round-trips what the
user typed). Its body (v5 adds the primary-key ordinal list after the columns and the index list
after the checks, and retires column-flag bit0; **v56** drops the name, and moves `root_data_page`,
`row_count` and each index's `index_root_page` to the *Table state entry*):

| field | encoding |
|---|---|
| `col_count` | u16 |
| per column (×`col_count`): | |
| &nbsp;&nbsp;`col_name_len` | u16 |
| &nbsp;&nbsp;`col_name` | UTF-8 (original case) |
| &nbsp;&nbsp;`type_code` | u8 — `26` (a scalar type, **v74**) or a structural code `14` / `15` / `17` / `21` / `22` (*Stable type codes* below; each structural column's layout is described after this table) |
| &nbsp;&nbsp;`flags` | u8 — bit0 `generated_virtual` (**new in v62** — a virtual generated column, [../design/generated-columns.md §9](../design/generated-columns.md); only with bit7, else `XX001`; reserved 0 from v5 through v61, and `primary_key` through v4 — the `pk` list below is the authority), bit1 `not_null`, bit2 `has_default` (constant default), bit3 `default_is_expr` (**new in v8** — expression default; mutually exclusive with bit2, both set is `XX001`), bit4 `is_identity` (**new in v15** — a `GENERATED … AS IDENTITY` column; implies bit1 + bit3 — sequences.md §13), bit5 `identity_always` (**new in v15** — `GENERATED ALWAYS` when set, `GENERATED BY DEFAULT` when clear; meaningful only with bit4, else `XX001`), bit6 `has_collation` (**new in v17** — a text column with a non-`C` effective collation, collation.md §5); bit7 `is_generated` (**new in v55** — a generated column, [../design/generated-columns.md §9](../design/generated-columns.md); requires bit3, whose text is then the generation expression, and excludes bit2 and bit4, else `XX001`) |
| &nbsp;&nbsp;`type_index` | u16 — **only present when `type_code == 26`** (**v74**): the rest of the column's [type reference](#type-reference-v74), the column type's index in the type directory |
| &nbsp;&nbsp;`typmod` | i32 — **only present when `type_code == 26`** (**v74**), after `type_index`: the column's typmod, `−1` for none (*Type reference*). It replaces the per-type `precision`/`scale` (v51/v61), `varchar_max_len` (v22/v60), `ts_precision` (v43/v66) and `interval_fields`/`interval_precision` (v43) slots |
| &nbsp;&nbsp;`default` | value-codec bytes — **only present when `flags` bit2 (`has_default`)**; written *after* the typmod. A host type's constant default is in its class's value codec (host-types.md §8), the class of the reference's typmod (*Type directory entry*, pairs) |
| &nbsp;&nbsp;`default_expr_len` | u16 — **only present when `flags` bit3 (`default_is_expr`)**; written *after* the typmod (in place of `default`) |
| &nbsp;&nbsp;`default_expr` | UTF-8 — the default's expression text (*Check-expression text* below), `default_expr_len` bytes; with `flags` bit7 (**v55**) the generation expression's text instead |
| &nbsp;&nbsp;`generated_flags` | u8 — **only present when `flags` bit7 (`is_generated`)** (**new in v84**), after the generation text: bit0 `has_host_deps` (not with `flags` bit0, else `XX001`); bits 1–7 reserved, written 0 |
| &nbsp;&nbsp;`generated_host_deps` | only when `generated_flags` bit0: the v91 dependency list (Version scope above) of the stored generation expression ([../design/builtin-registration.md](../design/builtin-registration.md) §7 step 7a) |
| &nbsp;&nbsp;`collation_len` | u16 — **only present when `flags` bit6 (`has_collation`)** (**new in v17**); written *after* the default |
| &nbsp;&nbsp;`collation` | UTF-8 — the effective collation name (`collation.md` §5), `collation_len` bytes |
| `pk_count` | u16 — primary-key member count (**new in v5**; `0` = no PK, synthetic rowid keys) |
| `pk_ordinal` ×`pk_count` | u16 each — column ordinals (0-based declaration position) in **key order**; each must be `< col_count` and distinct (else `XX001`) |
| `check_count` | u16 — the table's `CHECK` constraints (v4; `0` for an unchecked table) |
| per check (×`check_count`): | |
| &nbsp;&nbsp;`check_name_len` | u16 |
| &nbsp;&nbsp;`check_name` | UTF-8 (original case) |
| &nbsp;&nbsp;`check_expr_len` | u16 |
| &nbsp;&nbsp;`check_expr` | UTF-8 — the expression text (*Check-expression text* below) |
| &nbsp;&nbsp;`check_flags` | u8 — **new in v35**: bit0 `has_host_deps`; bits 1–7 reserved, written 0 (a set reserved bit is `XX001`) |
| &nbsp;&nbsp;`check_host_deps` | only when `check_flags` bit0 is set: the v91 dependency list (Version scope above), the same bytes an index writes |
| `index_count` | u16 — the table's secondary indexes (**new in v5**; `0` for an unindexed table) |
| per index (×`index_count`): | |
| &nbsp;&nbsp;`index_name_len` | u16 |
| &nbsp;&nbsp;`index_name` | UTF-8 (original case) |
| &nbsp;&nbsp;`key_col_count` | u16 — ≥ 1; per index key **element** (a column or, **v26**, an expression): |
| &nbsp;&nbsp;`key_element` ×`key_col_count` | per element a `u16` in **index-key order**: a **column ordinal** (`< col_count`; duplicates allowed — indexes.md §1; an out-of-range non-sentinel ordinal is `XX001`), **or** the sentinel **`0xFFFF`** (**new in v26**) marking an **expression key**, immediately followed by a `u16 expr_len` + `expr_len` UTF-8 bytes of the expression's canonical text (*Check-expression text* below). An expression element re-parses at load (kept unparsed on failure — [unparsable-definitions.md](../design/unparsable-definitions.md)) and re-resolves against this table's columns to recover its result type; a plain column index writes no `0xFFFF` and is byte-identical to v6 |
| &nbsp;&nbsp;`index_flags` | u8 — bit0 `unique` (**new in v6** — indexes.md §8); **bit1 `has_predicate`** (**new in v27** — a partial index, indexes.md §9; the predicate text follows `index_kind` and any GiST expression types); bit2 `has_host_deps` (v31), bit3 `has_timezone_deps` (v32), **bit4 `has_key_options`** (**new in v46** — indexes.md §11; B-tree only); **bit5 `is_constraint`** (**new in v50** — the index backs a `UNIQUE` constraint, constraints.md §5.5; only with bit0); **bit6 `has_opclass_deps`** (**new in v86** — GiST only); bit7 reserved, written 0 (a set reserved bit is `XX001`) |
| &nbsp;&nbsp;`index_kind` | u8 — **new in v13**: `0` = ordered B-tree, `1` = GIN ([../design/gin.md](../design/gin.md)); `2` = GiST (**new in v20** — a persisted R-tree, `index_root_page` points at its root, pages 5/6 above, [../design/gist.md](../design/gist.md)); `3…` reserved. At v20 a value `> 2` is `XX001`. A GIN/GiST index always has `index_flags` bit0 (`unique`) clear. A partial index (`index_flags` bit1) is B-tree, or (**v45**) the GiST index backing a partial exclusion constraint, or (**v65**) any GiST index — `has_predicate` set on a GIN index is `XX001` |
| &nbsp;&nbsp;`gist_expr_type` × expression count | **v90**, GiST only, in key order, with no count prefix. Scalar reference (26) or range (17 + element reference), typmod −1. The type determines the bound codec. |
| &nbsp;&nbsp;`index_pred_len` | u16 — **only present when `index_flags` bit1 (`has_predicate`)** (**new in v27**); written after `index_kind` and any GiST expression types |
| &nbsp;&nbsp;`index_pred` | UTF-8 — the partial index's predicate text (*Check-expression text* below), `index_pred_len` bytes; re-parses at load (kept unparsed on failure) and re-resolves against this table's columns (indexes.md §9) |
| &nbsp;&nbsp;`host_deps` | only when bit2 is set: the v91 dependency list described in Version scope above, following the optional predicate. A GiST index carries one for its key expressions, predicate functions and (v87) the host operators of the exclusion it backs |
| &nbsp;&nbsp;`timezone_deps` | only when bit3 is set: `u8 dynamic`, `u16 count`, then `(name, version, checksum)` entries as specified for v32 above; follows the optional host list |
| &nbsp;&nbsp;`key_option` ×`key_col_count` | only when bit4 is set (**new in v46**): per key element in index-key order, bit0 `desc`, bit1 `nulls_first`, bits 2–7 reserved; follows the optional timezone dependencies. Never all zero (a writer omits the list then) |
| &nbsp;&nbsp;`opclass_deps` | only when bit6 is set (**new in v86**): `u16 count`, then per host-opclass key a type reference ‖ `u16` opclass name ‖ `u16` component ‖ `u32` version, as specified for v86 above; last |
| `fk_count` | u16 — the table's `FOREIGN KEY` constraints (**new in v11**; `0` for a table with none) |
| per foreign key (×`fk_count`): | |
| &nbsp;&nbsp;`fk_name_len` | u16 |
| &nbsp;&nbsp;`fk_name` | UTF-8 (original case) — the constraint name |
| &nbsp;&nbsp;`fk_local_count` | u16 — ≥ 1, the referencing column count |
| &nbsp;&nbsp;`fk_local_ordinal` ×`fk_local_count` | u16 each — referencing-column ordinals into **this** table, in declaration/list order; each `< col_count` (else `XX001`) |
| &nbsp;&nbsp;`fk_ref_table_len` | u16 |
| &nbsp;&nbsp;`fk_ref_table` | UTF-8 (original case) — the referenced (parent) table name |
| &nbsp;&nbsp;`fk_ref_count` | u16 — the referenced column count; must equal `fk_local_count` (else `XX001`) |
| &nbsp;&nbsp;`fk_ref_ordinal` ×`fk_ref_count` | u16 each — referenced-column ordinals into the **parent** table, in list order |
| &nbsp;&nbsp;`fk_actions` | u8 — **v30:** bits 0–2 `on_delete`, bits 3–5 `on_update` (`0` = NO ACTION, `1` = RESTRICT, `2` = CASCADE, `3` = SET NULL, `4` = SET DEFAULT; `5…7` reserved); **v40:** bit 6 `match_full` (`1` = MATCH FULL, `0` = MATCH SIMPLE — constraints.md §6.3); bit 7 reserved, written 0. A set reserved bit or reserved action code is `XX001` |
| `excl_count` | u16 — the table's `EXCLUDE` constraint count (v21; 0 for a table with none) |
| &nbsp;&nbsp;`excl_name_len` | u16 |
| &nbsp;&nbsp;`excl_name` | UTF-8 (original case) — the constraint name |
| &nbsp;&nbsp;`excl_index_len` | u16 |
| &nbsp;&nbsp;`excl_index` | UTF-8 (original case) — the backing index name (= `excl_name`): a GiST index, or (**v45**, `EXCLUDE USING btree`) a non-unique ordered index whose every `excl_op` is `=` |
| &nbsp;&nbsp;`excl_elem_count` | u16 — the constraint's element count (≥ 1, else `XX001`) |
| &nbsp;&nbsp;&nbsp;&nbsp;`excl_col_ordinal` | u16 — the element's column ordinal into **this** table (per element) |
| &nbsp;&nbsp;&nbsp;&nbsp;`excl_op` | u8 — the element's operator strategy (`0` = `&&`, `1` = `=`, **`2`** = an operator of the column's host GiST opclass (**new in v87**); other values are `XX001`) (per element, immediately after its `excl_col_ordinal`) |
| &nbsp;&nbsp;&nbsp;&nbsp;`excl_host_op` | only when `excl_op` is `2` (**new in v87**): `u16 len ‖ symbol` ‖ the right operand's type reference, as specified for v87 above |

Columns are emitted in declaration order. Checks are emitted in their **evaluation order** —
ascending byte order of the `check_name` ([../design/constraints.md
§4.4](../design/constraints.md)); a reader trusts that order (it never re-sorts). Indexes
are emitted in **ascending byte order of the `index_name`** (the catalog's
in-memory order and the planner's tie-break order — [../design/indexes.md
§5/§6](../design/indexes.md)); a reader trusts that order too. Foreign keys are emitted in
**ascending byte order of the `fk_name`** (the catalog's in-memory order and the
§6.4 child-side evaluation order — [../design/constraints.md §6.9](../design/constraints.md));
the reader trusts that order. A foreign key owns no B-tree, so it stores no root page; the
referenced table/column ordinals are resolved by name against the loaded catalog, and a
reference to a missing table or out-of-range parent column in an otherwise-valid file is
`XX001`. **Exclusion constraints** (v21) are emitted **after** the foreign-key list, in
**ascending byte order of the `excl_name`** (the catalog's in-memory order —
[../design/gist.md §7/§8](../design/gist.md)); the reader trusts that order. An exclusion
constraint owns no extra B-tree (its backing GiST index is in the index list); an out-of-range
`excl_col_ordinal` or an unknown `excl_op` in an otherwise-valid file is `XX001`.

A **scalar column** (`type_code == 26`, **v74**) is one of a preloaded or a host type: the flags byte
sits between the reference's code and the rest of it (`type_index`, `typmod`), as it sat between the
type code and the typmod slot before v74. A column of a host type (a directory entry with a
non-empty component) takes only bits 0, 1, 2, 3 and 7; bits 4, 5 or 6 on it are `XX001`. Its
`type_index` past the directory's last entry, or a `typmod` that is not one the type packs, is
`XX001` (*Type reference*).

A **composite column** (a column whose type is a user-defined composite — `type_code == 14`)
appends, after the flags byte, a
`u16 type_name_len` then that many UTF-8 bytes naming the composite type. The named type must
appear in this catalog's composite-type entries (else `XX001`). The entry's `flags` byte carries
only bit1 `not_null` and (**v44**) bit3 `default_is_expr`: a composite column's DEFAULT is always an
expression default ([../design/composite.md §12](../design/composite.md)), whose expr-text
(`u16` length + UTF-8) follows the type name when bit3 is set. **v55**: bit7 `is_generated` (with
bit3) makes that text the generation expression of a stored generated column, followed (**v84**) by
its `generated_flags` byte and optional dependency list, as on a scalar column. Any other flag bit
(bit0 `generated_virtual` included — a virtual column never has a composite or enum type) is
`XX001`.

An **array column** (a structural `T[]` type — `type_code == 15`, **v10**;
[../design/array.md §3](../design/array.md)) appends, in the typmod slot, an **element type
descriptor**: the element's [type reference](#type-reference-v74) (**v74**: `26 ‖ u16 type_index ‖
i32 typmod` for a scalar element, its typmod the element typmod of `numeric(5,2)[]` or `varchar(8)[]`,
[../design/array.md §13](../design/array.md)), or `14` / `21` / `22` + a `u16 name_len` + name for a
composite / enum / domain element; a nested-array element `15` is not a jed type, and every other code
is `XX001`. A typmod its type does not pack is `XX001`, as on a scalar column.
The element type is carried **inline** (no array-type catalog object — arrays are structural, not
nominal), so an array column is self-describing. The entry's `flags` byte is a scalar column's bit1
`not_null` plus, **new in v36**, bit6 `has_collation` for a `text[]` column with a non-`C`
collation, whose name (`u16` length + UTF-8) then follows the element descriptor; the bit on a
non-`text` element is `XX001`. **New in v55**, bit7 `is_generated` with bit3 marks a stored generated
column: its generation expression's text (`u16` length + UTF-8) follows the element descriptor,
then (**v84**) its `generated_flags` byte and optional dependency list, before any collation name.
**New in v92**, bit3 without bit7 marks an expression default, whose text takes the same slot with no
`generated_flags` after it. Bit7 without bit3, or bit2, bit4 or bit5, is `XX001`.
**New in v62**, bit0 `generated_virtual` with bit7 marks a virtual generated column; bit0 without
bit7 is `XX001`. A **range column** (`type_code == 17`) appends its element's type reference (**v74**
— `26 ‖ u16 type_index ‖ i32 typmod`, the typmod `−1`, the type one of `i32`, `i64`, `decimal`,
`timestamp`, `timestamptz` or `date`; [../design/ranges.md §3](../design/ranges.md)) and takes the
same v55, v62, v84 and v92 rules, the text (and `generated_flags`) following the element reference; bit6 on a range column is
`XX001`. An array column is **not** a key this slice — an
array `PRIMARY KEY` / index / `UNIQUE` is rejected `0A000` at DDL ([../design/array.md §8](../design/array.md)).

An **IDENTITY column** (`flags` bit 4 `is_identity`, **v15**; [../design/sequences.md §13](../design/sequences.md))
adds **no new column-entry field** — it is an i16/i32/i64 column that also carries bit 1 (`not_null`)
and bit 3 (`default_is_expr`, whose persisted text is the `nextval('<table>_<col>_seq')` of its
**owned** sequence), plus bit 5 (`identity_always`) to distinguish `GENERATED ALWAYS` from `GENERATED
BY DEFAULT`. The backing sequence is an ordinary owned sequence entry (v14 `has_owner`), so `DROP
TABLE` auto-drops it and the column's default/owner bytes are exactly a `serial` column's; the
identity bits restore the INSERT/UPDATE gating (`428C9`) after a reopen.

### Table state entry (group `5`, v56)

A table's mutable state, kept apart from its definition so that ordinary DML does not rewrite the
definition. Its key carries the table's name. Its body:

| field | encoding |
|---|---|
| `root_data_page` | u32 — the **root B-tree node** of this table, or 0 if it has no rows |
| `row_count` | i64 — exact nonnegative table cardinality (v28), eight-byte big-endian two's-complement; must be `0..i64::MAX`, and `(root_data_page == 0) == (row_count == 0)` or the file is `XX001`. A loader also rejects (`XX001`) a count above `page_count × C`: every record stores at least one byte in some leaf (v52 — a key-directory entry, or a nonempty stored key in a fixed-key tree), so no table holds more rows than that. Through v51 the bound was `page_count × floor(C / 4)` |
| `index_root_page` ×`index_count` | u32 each — one per index of the table's definition, in the definition's index order (ascending byte order of the index name): the root B-tree node of that index (for a GiST index, the root of its R-tree), or 0 if the table has no rows |

The body carries no count. `index_count` is the definition's, and a body whose length is not
`12 + 4 × index_count` (plaintext; in an encrypted file each pointer is followed by its tag,
[encrypted.md](encrypted.md) §2) is `XX001`. A table definition with no state entry, or a state
entry whose name has no table definition, is `XX001`.

A commit puts a table's state entry exactly when one of its fields changed: a row was inserted or
deleted, or a root moved. A root that stays under a retained interior (*Deferral*) has not moved, so
an `UPDATE` there leaves the catalog alone. All state entries are adjacent in key order and each is
12 bytes, 4 more per index, beside its key, so one leaf holds the state of many tables and a commit
that writes to several of them usually dirties one catalog leaf.

### Column-statistics entries (group `6`, v29; keyed v56)

A statistics entry's key carries its table's name and the suffix
`column_ordinal u16 ‖ stats_kind u8 ‖ item_ordinal u16`. Statistics entries therefore follow every
table state entry and sort by `(table_name bytes, column_ordinal, stats_kind, item_ordinal)`, the
order they were emitted in through v55:

| key field | rule |
|---|---|
| the table's name | must name a table definition entry exactly |
| `column_ordinal` | u16; must be `< col_count` |
| `stats_kind` | u8: `0` summary, `1` MCV, `2` histogram, `3` GIN term (v42); other values `XX001` |
| `item_ordinal` | u16: `0` for a summary (anything else `XX001`); for an item, its position among the column's items of that kind, contiguous from `0` |

The body is the rest of the v55 entry, by `stats_kind`.

A **summary**'s body (`stats_kind = 0`):

| field | encoding |
|---|---|
| `stats_flags` | u8: bit0 `stale`, bit1 `distribution_eligible`, bit2 `term_eligible` (v42: the column has a GIN operator class — `jsonb` or a GIN-admitted array); bits 3–7 zero |
| `analyzed_rows` | non-negative i64 |
| `null_count` | non-negative i64, `<= analyzed_rows` |
| `width_sum` | non-negative i64 (saturated collection sum) |
| `distinct_count` | non-negative i64; zero when bit1 is clear, otherwise `<= analyzed_rows - null_count` |
| `sample_rows` | u32, `<= min(analyzed_rows, 30000)` |
| `sample_nonnull_rows` | u32, `<= sample_rows` |
| `mcv_count` | u16, `<= 100` |
| `histogram_count` | u16, `<= 101`; zero or `>= 2` |
| `term_occurrences` | **only when bit2 is set** (v42): non-negative i64, the saturated sum of the analyzed rows' GIN term-set sizes |
| `untracked_term_rows` | **only when bit2 is set**: non-negative i64, `<= analyzed_rows - null_count`; zero means the term list is complete |
| `term_count` | **only when bit2 is set**: u16, `<= 100` |

An **MCV item**'s body (`stats_kind = 1`; `item_ordinal` is contiguous `0...mcv_count-1`):

| field | encoding |
|---|---|
| `sample_frequency` | u32, in `1..sample_nonnull_rows` |
| `value_len` | u16 in `1..128` |
| `value` | ordinary non-NULL single-value codec bytes for the owning column type (`0x00` + inline body), exactly `value_len` bytes; external/compressed pointer forms are forbidden |

A **histogram item**'s body (`stats_kind = 2`; `item_ordinal` is contiguous
`0...histogram_count-1`):

| field | encoding |
|---|---|
| `value_len` | u16 in `1..128` |
| `value` | the same ordinary non-NULL single-value codec form as MCV |

A **GIN term item**'s body (`stats_kind = 3`, v42; only under a summary with bit2 set;
`item_ordinal` is contiguous `0...term_count-1`):

| field | encoding |
|---|---|
| `row_count` | i64 in `1..=analyzed_rows - null_count` |
| `term_len` | u16 in `1..128` |
| `term` | the term's exact GIN bytes ([../design/gin.md §4](../design/gin.md)), `term_len` bytes |

The loader first registers ordinary tables/types, then resolves statistics. A column has at most
one summary (its key is unique), an item requires its column's summary, and the summary's declared
item counts must exactly match the entries that follow it. The `stale` bit lives in the summary: the
first DML after an `ANALYZE` puts that one entry per analyzed column, and nothing else of the
column's statistics. Every value must decode
fully under the resolved column type, remain non-NULL, re-encode to the same bytes, and regenerate a
comparison key no longer than 128 bytes. Distribution-ineligible summaries have no MCV/histogram
items. MCV values are distinct and ordered by descending frequency then comparison key; histogram
bounds are nondecreasing. Terms are distinct and ordered by descending `row_count` then ascending
bytes; a summary's bit2 must equal the column's term eligibility, and a term-ineligible summary has
no term items. Bad flags/counts/order/references/types/bytes are `XX001`.

### View entry (group `7`, v38; `check_option` v39; v48)

A view entry records a `CREATE VIEW` definition ([../design/views.md](../design/views.md)). It owns
no B-tree. Its key carries the exact view name. Its body:

| field | encoding |
|---|---|
| `col_count` | u16 — ≥ 1 |
| per output column (×`col_count`): | |
| &nbsp;&nbsp;`col_name_len` | u16 — ≥ 1 |
| &nbsp;&nbsp;`col_name` | UTF-8 — the output column name, in output order |
| &nbsp;&nbsp;`col_flags` | u8 (v48) — bit0 `has_default`; bits 1–7 reserved (`XX001`) |
| &nbsp;&nbsp;`default_len` | u32 — only when bit0: the column default's canonical text (views.md §16.1) |
| &nbsp;&nbsp;`default` | `default_len` bytes UTF-8 |
| `def_len` | u32 |
| `def` | `def_len` bytes UTF-8 — the definition: the body's canonical token text (*Check-expression text* below) after `*` expansion and `RENAME` rewrites (views.md §5/§7) |
| `dep_count` | u16 — the tables, views, sequences, and composite types the body uses (≥ 1 is not required: a body over only CTEs, `VALUES`, functions, or `jed_` relations has none) |
| per dependency (×`dep_count`): | |
| &nbsp;&nbsp;`dep_kind` | u8 — `0` = table, `1` = view (a materialized view too, v63), `2` = sequence (v48), `3` = composite type (v48); other values `XX001` |
| &nbsp;&nbsp;`dep_name_len` | u16 |
| &nbsp;&nbsp;`dep_name` | UTF-8 — the exact table or view name, in the same database |
| &nbsp;&nbsp;`dep_col_count` | u16 — `0` for a view, sequence, or type dependency (a non-zero count there is `XX001`); for a table, the number of its referenced columns (may be `0`, e.g. `SELECT count(*) FROM t`) |
| &nbsp;&nbsp;per referenced column (×`dep_col_count`): `u16` length + UTF-8 | the exact column name |
| `check_option` | u8 (v39) — `0` = none, `1` = `WITH LOCAL CHECK OPTION`, `2` = `WITH CASCADED CHECK OPTION` (views.md §15.6); other values `XX001` |
| `view_flags` | u8 (v48) — bit0 `security_barrier`, bit1 `security_invoker` (views.md §16.2); **bit2 `materialized`** and **bit3 `populated`** (**v63** — [../design/materialized-views.md](../design/materialized-views.md) §5; bit3 only with bit2); bits 4–7 reserved (`XX001`) |

Dependencies are emitted in ascending byte order of `dep_name`, then `dep_kind` (v48: a composite
type may share a table's name). Each dependency's columns are emitted in ascending byte order of the column name. Output
columns are emitted in output order. The reader trusts these orders and rejects, as `XX001`:
a dependency naming no table, view, sequence, or composite type of its kind in this catalog, a listed column missing from its
table, a dependency on the view itself or any cycle through view dependencies, an empty or
duplicate output column name, and a duplicate dependency or column. A `def` that does not parse as a
`subquery_expr` is not corruption: the view is kept, unparsed, and every use of it is `XX003`
([unparsable-definitions.md](../design/unparsable-definitions.md)); so is a column `default` that does not parse, whose
application is then `XX003`. The definition is **parsed but not planned** at open (views.md §3). A commit
writes the retained text and lists back verbatim, so the bytes are stable across create → commit →
load → commit.

**A materialized view** (`view_flags` bit 2, **v63**) is this entry plus a *Table definition entry*
and *Table state entry* of the same name — its table half, holding its rows, its secondary indexes, and
its statistics ([../design/materialized-views.md](../design/materialized-views.md) §5). The reader
rejects, as `XX001`: bit 3 (`populated`) without bit 2; on a materialized entry, a nonzero
`check_option`, bit 0 or bit 1 of `view_flags`, or a column with `col_flags` bit 0 (a default); a
materialized entry with no table definition of its name, or whose output column names differ from that
table's column names in count or in any position; a table definition that shares a view entry's name
when that entry is not materialized; a table half with `pk_count`, `check_count`, `fk_count`, or
`excl_count` nonzero, or a column with a `flags` bit other than bit 6 (`has_collation`); an
unpopulated materialized view (bit 3 clear) whose *Table state entry* has a nonzero `row_count`; and
a `dep_kind 0` (table) dependency, in any view entry, that names a materialized view. A view's or
materialized view's dependency on a materialized view is `dep_kind 1` with no columns, and the
view-dependency graph (acyclic, as above) includes these edges.

### Composite-type entry (group `1`, v9)

A composite-type entry records a `CREATE TYPE name AS (field type, …)` definition
([../design/composite.md](../design/composite.md)). Its key carries the type's name (original case).
Its body:

| field | encoding |
|---|---|
| `field_count` | u16 — ≥ 1 |
| per field (×`field_count`): | |
| &nbsp;&nbsp;`field_name_len` | u16 |
| &nbsp;&nbsp;`field_name` | UTF-8 (original case) |
| &nbsp;&nbsp;`field_type_code` | u8 — `26` (a scalar field, **v74**), `14` (a nested composite), `15` (an array-typed field), `17` (a range-typed field — **v41**), `21` (an enum field, v57) or `22` (a domain field, v58); any other code is `XX001` |
| &nbsp;&nbsp;`field_type_index`, `field_typmod` | u16, i32 — **only when `field_type_code == 26`** (**v74**): the rest of the field's [type reference](#type-reference-v74), before the flags byte. It replaces the per-type `precision`/`scale`, `varchar_max_len`, `ts_precision` and `interval_fields`/`interval_precision` that followed the flags byte through v73 |
| &nbsp;&nbsp;`field_type_name_len` | u16 — **only when `field_type_code` is `14`, `21` or `22`** |
| &nbsp;&nbsp;`field_type_name` | UTF-8 — **only when `field_type_code` is `14`, `21` or `22`**: the referenced composite, enum or domain type's name |
| &nbsp;&nbsp;`field_element_descriptor` | **only when `field_type_code == 15`**: the array element-type descriptor — the same descriptor an array *column* uses (*Table definition entry*), one level down (v74: a scalar element is its type reference, its typmod the field's). An array field's typmod is its element's |
| &nbsp;&nbsp;`field_range_element` | **only when `field_type_code == 17`** (**v41**): the range's element type reference, as a range *column*'s (v74: `26 ‖ u16 type_index ‖ i32 −1`, the type one of the six range element types, else `XX001`) |
| &nbsp;&nbsp;`field_flags` | u8 — bit0 `not_null` (declared `NOT NULL`); bits 1–7 reserved, written 0 (a set reserved bit is `XX001`). Last in the field: nothing follows it (v74) |

Fields are emitted in **declaration order** (the order they appear in `CREATE TYPE`). A field
type code of `14` references another composite **by name** (nested composites); a field type code
of `15` is an **array-typed field** (`xs i32[]`, [../design/array.md §12](../design/array.md) —
the mirror of an array-of-composite element), carrying the inline element descriptor **before** the
flags byte (where a nested-composite name sits) so the element type is self-describing. The
loader's two-pass validation rejects a dangling reference or a definition cycle — including a
composite reached **through an array field** — as `XX001` (a v10 additive extension; no
`format_version` bump, since an array element descriptor is already a v10 shape). A field type code
of `17` (**v41**) is a **range-typed field** (`span i32range`, [../design/composite.md
§3](../design/composite.md)), carrying its element's type reference in the same position; a range
element is always a scalar, so a range field references no other type and adds no load-order
dependency.

### Enum-type entry (group `8`, v57)

An enum-type entry records a `CREATE TYPE name AS ENUM (…)` definition and every later `ALTER TYPE …
ADD VALUE` ([../design/enum.md](../design/enum.md)). Its key carries the type's name (original
case). Its body:

| field | encoding |
|---|---|
| `label_count` | u32 — ≥ 0 |
| per label (×`label_count`), in ascending sort-key order: | |
| &nbsp;&nbsp;`label_len` | u8 — ≤ 63 |
| &nbsp;&nbsp;`label` | UTF-8 |
| &nbsp;&nbsp;`sort_key_len` | u8 — 1 … 255 |
| &nbsp;&nbsp;`sort_key` | bytes, each `01 … FF`, the last not `01` ([../design/enum.md §3](../design/enum.md)) |

A reader rejects as `XX001`: a label over 63 bytes or not UTF-8, two equal labels, a malformed sort
key, sort keys not strictly ascending, trailing bytes, and an enum whose name is also a composite
type's (group `1`) name. The declaration order is the sort-key order, so the entry is written in it.

A column, composite field, or array element of an enum type stores code `21` and the enum's
name (`u16 name_len` + UTF-8) where a composite stores code `14` and its name; the name must name an
enum-type entry, else `XX001`. An **enum column**'s `flags` byte follows the composite column's
rules: bit1 `not_null`, bit3 `default_is_expr` with its expression text after the name, bit7
`is_generated` with bit3 (the text followed by the v84 `generated_flags`); any other bit is `XX001`. Enum entries are loaded with the composite types,
before any table or composite field resolves a name.

### Domain entry (group `9`, v58)

A domain entry records a `CREATE DOMAIN` definition and every later `ALTER DOMAIN`
([../design/domain.md](../design/domain.md)). Its key carries the domain's name (original case). Its
body:

| field | encoding |
|---|---|
| `base_type_code` | u8 — the base type: `26` (a scalar base, **v74**), `14`, `15`, `17`, `21` or `22` (another domain); any other code is `XX001` |
| `base_descriptor` | for `26` (**v74**) the rest of the base's [type reference](#type-reference-v74), `u16 type_index ‖ i32 typmod` — the typmod of `CREATE DOMAIN d AS numeric(5,2)` or of a host type's `bounded(4)`; a composite's (`14`), enum's (`21`) or domain's (`22`) `u16 name_len` + name; an array's (`15`) element descriptor (whose element may be `22` + name; v59: a scalar element's reference carries its typmod); a range's (`17`) element reference |
| `flags` | u8 — bit0 `not_null`, bit1 `has_default`, bit2 `has_collation`; bits 3–7 reserved, written 0 |
| `not_null_name_len`, `not_null_name` | u16 + UTF-8 — **only when bit0**: the `NOT NULL` constraint's name |
| `default_len`, `default` | u16 + UTF-8 — **only when bit1**: the default's expression text (*Check-expression text*) |
| `collation_len`, `collation` | u16 + UTF-8 — **only when bit2**: the domain's collation — its own `COLLATE` (`C` included), else its base domain's as of `CREATE DOMAIN` |
| `check_count` | u16 |
| per check (×`check_count`), in ascending byte order of the name: | |
| &nbsp;&nbsp;`check_name_len`, `check_name` | u16 + UTF-8 |
| &nbsp;&nbsp;`check_flags` | u8 — bit0 `not_valid`; bit1 `has_host_deps` (**new in v84**); bits 2–7 reserved, written 0 |
| &nbsp;&nbsp;`check_expr_len`, `check_expr` | u16 + UTF-8 — the expression text (*Check-expression text*; the checked value renders `value`) |
| &nbsp;&nbsp;`check_host_deps` | only when `check_flags` bit1 (**v84**): the v91 dependency list of the check ([../design/builtin-registration.md](../design/builtin-registration.md) §7 step 7a) |

The domain's **erased base** is the innermost non-domain type reached through code-`22` bases, with
its typmod. A reader rejects as `XX001`: a domain whose name is also a composite or enum type's; a
base or element name that names no entry of its kind; a cycle of domain bases; a code-`22` array
element whose domain's erased base is an array (**v59**: a typmod on that base is allowed — it is
the array's element typmod); a collation on a base that is
not `text` or `text[]` (directly or through its domains); a `NOT NULL` name equal to a check's name;
check names not strictly ascending; a set reserved bit; and trailing bytes. A check or default text
that does not parse is kept and written back verbatim
([../design/unparsable-definitions.md](../design/unparsable-definitions.md)).

A column, composite field, or array element of a domain type stores code `22` and the
domain's name (`u16 name_len` + UTF-8) where a composite stores code `14` and its name. It stores no
typmod — the domain's base carries it. A **domain column**'s `flags` byte: bit1 `not_null`, bit3
`default_is_expr` with its expression text after the name (a default on a domain column is always an
expression default), bit6 `has_collation` with the column's effective collation name after the
default text, bit7 `is_generated` with bit3 (the text followed by the v84 `generated_flags` byte and
optional dependency list, before the collation name); any other bit is `XX001`, and bit6 on a column whose
erased base is not `text` or `text[]` is `XX001`. Domain entries are loaded with the composite and enum types,
before any composite field or table resolves a name: the reader first resolves every domain's erased
base, then the composite types, then the tables.

### Sequence entry (group `2`, v12; owner added v13)

A sequence entry records a `CREATE SEQUENCE name [options]` definition
([../design/sequences.md §3](../design/sequences.md)). The six i64 fields + flags are **fixed-width**
(every one always present, no presence tags); the v13 owner reference is a **conditional tail** gated
by the `has_owner` flag bit. Its key carries the sequence's name (original case). Its body:

| field | encoding |
|---|---|
| `increment` | i64 — 8 bytes **big-endian two's-complement, no sign-flip** |
| `min_value` | i64 — same encoding |
| `max_value` | i64 — same encoding |
| `start` | i64 — same encoding |
| `cache` | i64 — same encoding (stored for fidelity; behaves as `1`, sequences.md §7) |
| `last_value` | i64 — same encoding (the mutable counter; `= start` on a fresh sequence) |
| `flags` | u8 — bit0 `cycle`, bit1 `is_called`, bit2 `has_owner` (**new in v13**); bits 3–7 reserved, written 0 (a set reserved bit is `XX001`) |
| `owner_table_len` | u16 — **only present when `flags` bit2 (`has_owner`)** |
| `owner_table` | `owner_table_len` bytes UTF-8 — the owning table name (original case) |
| `owner_column` | u16 — the owning column's **0-based ordinal** in the table |

The six `i64` fields use the **interval-body encoding** (plain big-endian two's-complement) rather
than the order-preserving sign-flip, because a catalog entry is a *value*-codec context, not a sorted
key. `last_value` + `is_called` are the only mutable state; a `nextval` changes them, and the next
commit puts the sequence's entry (*Catalog*, *Commit*). A sequence is one entry, not split into
definition and state as a table is: it is small, and its definition almost never changes. A sequence entry owns
no B-tree (no `root_data_page`), like a foreign key. The owner reference (`has_owner`) records the
`OWNED BY` link a `serial` column establishes ([../design/sequences.md §12](../design/sequences.md)),
so a reopened database still auto-drops the owned sequence on `DROP TABLE`; a plain `CREATE SEQUENCE`
is non-owned (`has_owner = 0`, no tail).

### Collation reference entry (group `3`, v18)

A collation reference entry records that the database **references** a collation, by name + version
pin — it carries **no table** (the reference-only pivot, [../design/collation.md §2/§5/§9](../design/collation.md)).
The compiled table is **vendored into the binary** (`spec/collation/fixtures/*.coll`) and resolved by
name on open; the entry is metadata only. Its key carries the collation name (e.g. `dev-root`). Its
body:

| field | encoding |
|---|---|
| `flags` | u8 — bit0 `is_default` (this collation is the per-database default); bits 1–7 reserved 0 (a set reserved bit is `XX001`) |
| `unicode_version` | u16 length + UTF-8 — the Unicode version pin the keys were built under |
| `cldr_version` | u16 length + UTF-8 — the CLDR version pin (`""` if none) |
| `description` | u16 length + UTF-8 — optional provenance (`""` if none) |

On open the engine reads the metadata, resolves the table from the binary's **vendored** set by name,
and (until the graded verdict of [../design/compatibility.md](../design/compatibility.md) lands) fails
legibly — `42704` — if this build does not vendor that collation. A collation entry owns **no B-tree**
(no `root_data_page`), like a sequence or foreign key. The **per-database default collation** is
whichever entry carries `is_default` (`C` ⇒ none flagged); on load the engine restores it from that
bit. Their keys sort in ascending **case-sensitive name** order, after sequences and before table
definitions, so a collated table's definition is read after the entry it references.
`db.SetDefaultCollation` flips the bit: a put of each collation entry whose flag changed.

### Check-expression text

The persisted `check_expr` is the constraint's parsed **token sequence re-rendered** — the
tokens between the `CHECK` parentheses, each rendered by the closed table below, joined with
single spaces (`0x20`). It is a recursion-free byte contract: every core renders the same
token stream to the same bytes, and a loader re-parses the text with its ordinary expression
parser (re-lexing yields a value-identical token sequence by construction). A commit writes
the retained text back **verbatim**, so the bytes are stable across create → commit → load →
commit. Text that fails to lex/parse in an otherwise-valid file is **not** corruption, since a newer
jed may have written syntax this one does not know: the loader keeps the object, unparsed, with its
text, and writes the text back unchanged at every commit. Only a statement that needs the parsed form
fails, with `XX003` ([unparsable-definitions.md](../design/unparsable-definitions.md)).

| token | rendering |
|---|---|
| bare word (keyword / identifier) | its folded spelling — lowercase, since the lexer folds every bare word (v37; through v36 the original case) |
| quoted identifier | `"` + the name with each `"` doubled + `"` (v37 — a name substituted by a `RENAME` rewrite is always emitted in this form, grammar.md §3) |
| integer literal | the unsigned decimal digits of its magnitude, no sign, no leading zeros |
| decimal literal `(coeff, scale)` | the digit string `coeff` with `.` inserted `scale` digits from the right — `("150", 2)` → `1.50`, `("5", 1)` → `.5`, `("1", 0)` → `1.` (always contains the `.`, so it re-lexes as a decimal) |
| string literal | `'` + content with each `'` doubled + `'` |
| bind parameter | `$N` (unreachable in a *stored* check — rejected at CREATE TABLE, 42P02) |
| punctuation / operators | their one canonical spelling: `,` `.` `(` `)` `[` `]` `:` `::` `*` `+` `-` `/` `%` `=` `<>` (also for `!=`) `<` `>` `<=` `>=` `=>` `\|\|` `@>` `<@` `&&` `@?` `@@` `<<` `>>` `&<` `&>` `-\|-` `->` `->>` `#>` `#>>` `?` `?\|` `?&` `#-` `~` `~*` `!~` `!~*` — every token the lexer produces, so a whole view body (v38) renders by the same table |

Example: `CHECK (a>0 AND b IS NOT NULL)` persists as `a > 0 and b is not null`; `CHECK
(price * qty <= 10000.00)` persists as `price * qty <= 10000.00`; `CHECK ("Qty" > 0)` persists as
`"Qty" > 0`.

**Composite primary key.** A composite `PRIMARY KEY` ([../design/constraints.md
§3](../design/constraints.md)) is persisted as the `pk_count`/`pk_ordinal` list in **key
order** (v5 — through v4 it was `bit0` on each member column, which encoded the member *set*
but no independent order; the list is what lifted the `0A000` list-order narrowing). A stored
record's `key` is the concatenation of the members' encodings in that order
([../design/encoding.md §2.3](../design/encoding.md)).

### Type directory entry (group `10`, v74)

The catalog's **type directory** names every scalar type its entries reference: one entry per type,
preloaded ([../design/host-types.md §2.2](../design/host-types.md): `i16`, `i32`, `i64`, `date`,
`time`, `timestamp`, `timestamptz`, `boolean`, `f32`, `f64`, `text`, `bpchar`, `decimal`,
`interval`, `bytea`, `uuid`, `json`, `jsonb`, `jsonpath`) or registered by the host. Its key carries
the type's name — a preloaded type's [scalars.toml](../types/scalars.toml) `id`, a host type's
registered name. Its body is the type's identity, the code-`25` descriptor of v67–v73 less the name
and the per-use typmod:

| field | encoding |
|---|---|
| `component_len`, `component_id` | u16 + UTF-8 — the host's component id; **empty for a preloaded type** (the reserved component, which no host may register — host-types.md §2) |
| `version` | u32 — the type's version; `1` for a preloaded type |
| `class` | u8 — its layout class's `code` in [layout_classes.toml](../types/layout_classes.toml) (`varbytes` 0, `bool` 1, `int16` 2, `int32` 3, `int64` 4, `float32` 5, `float64` 6, `bytes` 7, `interval` 8, `decimal` 9, `jsonb` 10): a preloaded type's class, or a host type's registered class (the class of its uses without a typmod) |
| `n` | u8 — **only when `class` is `7` (`bytes`)**: the width, `1 … 255` (`0` is `XX001`); `uuid`'s is `16` |
| `flags` | u8 — bits 0–4 the kind: `0`, `0x07` (custom equality, order and key) or `0x18` (no equality, no order), on class `varbytes` only (host-types.md §2.3); bit 5 `has_pairs`; bit 6 `own_gist` (the type registers its own GiST opclass; only on `varbytes` and `bytes`, v83; from v86 also `bool` and the integer classes); bit 7 `decimal_typmod` (v89: a `decimal`-class host type naming `decimal_io`, whose typmod is `numeric(p,s)`'s packing and whose table columns declared with one take `numeric(p,s)`'s fixed-width slot; never on a preloaded entry) |
| `pair_count` | u16 — **only when bit 5**: ≥ 1 |
| per pair (×`pair_count`), ascending by `typmod`: | |
| &nbsp;&nbsp;`typmod` | i32 — ≥ 0, strictly ascending |
| &nbsp;&nbsp;`class`, `n` | u8, u8 (`n` only for class `7`) — the class the type's uses with that typmod store in |

**Preloaded entries.** A preloaded type's entry is a function of the running jed: component `""`,
version `1`, its class's code (and `n` for `uuid`), and as flags its scalars.toml rules — `equality`,
`order`, `key` `custom` set bits 0, 1, 2; `equality`, `order` `none` set bits 3, 4 — so `bpchar` is
`0x07`, `json` and `jsonpath` `0x18`, every other `0`. Bit 6 is clear and no preloaded entry has
pairs. A preloaded type whose byte rules change takes a new version under host-types.md §9, not a
format bump.

**Pairs** record the 7i class rule ([../design/layout-classes.md](../design/layout-classes.md)
§13.7): one pair for each distinct typmod the file's references use with the type whose class is
not the entry's class. A reference with a typmod and no pair stores in the entry's class. A writer
sets bit 5 exactly when it writes at least one pair.

**Order and indices.** Entries are in ascending byte order of the name, like every group. A
reference names a type by its entry's 0-based **rank** in that order (its *index*). The directory is
exactly the set of scalar types the catalog's references name, so it and every index are a function
of the catalog alone: adding the first use of a type, or removing the last, adds or removes its
entry and renumbers the types after it, and a commit puts every entry whose bytes that changes
(*Commit*). A catalog naming more than 65 535 scalar types is `0A000` at commit.

A reader rejects as `XX001`: an unknown class code; `n` of `0`; bit 7 on a class other than `decimal`
or on a preloaded entry, or a reference to a bit-7 type whose typmod is not a valid `numeric(p,s)`
packing; a kind other than `0`,
`0x07` or `0x18`, or a non-zero kind on a class other than `varbytes`; bit 6 on a class other than
`varbytes` and `bytes`; pairs on a type with a non-zero kind or bit 6; bit 5 with a zero count; pair typmods negative
or not strictly ascending; a pair whose class is the entry's class, is not a class a class rule may
name (`varbytes`, `int16`, `int32`, `int64`, `bytes(n)`), or is of another lane value than the
entry's (the integer classes; `varbytes` and `bytes(n)`; `bool`); a pair for a typmod no reference
uses; an entry no reference uses; trailing bytes; and, for a non-empty component, a name that is not
a lowercase identifier of at most 63 bytes or a built-in type name (from v83 a host may claim every
class).

**Resolution.** On open, before any table, composite type or domain is built, each entry resolves
by name against the handle's registry, once ([../design/layout-classes.md](../design/layout-classes.md)
§13.8 item 7). It is **available** when the registry's type of that name has the recorded component
id, version, class (and `n`) and kind and GiST flag, its class rule gives each pair's class for that
typmod and the entry's class for every other typmod a reference uses, and, if any reference has a
typmod, it takes one. A preloaded entry is the same check against the running jed's preloaded type.
Otherwise every use of the entry is **unavailable** (host-types.md §9: a column of it is `XX002` when
read, the file opens). Through v82 an empty-component entry whose class a host could not claim
(`float32`, `float64`, `interval`, `decimal`, `jsonb`) and that did not match made the open
`XX002`; from v83 every class is claimable, so no entry does. A range element (`i32`, `i64`, `decimal`, `timestamp`,
`timestamptz`, `date`) whose entry is unavailable also makes the open `XX002`. Availability is decided
once per entry, per file: a type means the same in every file of a handle, and each attached file
resolves its own directory (§13.8 item 8).

### Function entry (group `11`, v76; returns byte v79, `WINDOW` v80)

One entry per function definition (`CREATE FUNCTION … LANGUAGE internal`,
[../design/builtin-registration.md](../design/builtin-registration.md) D12). The key's name is the
function's name, `(`, its parameters' type spellings joined by `,` (no spaces), and `)`: `my_add(i64,i64)`,
`shout(text)`, `none()`. Two definitions of one name differ in their key, and the entries of one name
sort together. The body:

| field | encoding |
|---|---|
| `name` | `u16` byte length ‖ UTF-8: the function's name (the key's, repeated so the key can be checked) |
| `param_count` | `u16` |
| per parameter: `flags` | `u8`: bit 0 `VARIADIC`, bit 1 named, bit 2 has a `DEFAULT`; other bits `XX001` |
| &nbsp;&nbsp;`param_name` | `u16` length ‖ UTF-8, non-empty — **only when bit 1 is set** |
| &nbsp;&nbsp;`type` | `u16` length ‖ UTF-8: the parameter's type spelling |
| &nbsp;&nbsp;`default` | `u16` length ‖ UTF-8: the `DEFAULT` expression's text, rendered as a `CHECK` expression's is (*Check-expression text*) — **only when bit 2 is set** |
| `result` | `u16` length ‖ UTF-8: the result type's spelling — for `RETURNS SETOF`, the type the set is of (`record` for `SETOF record`); **empty** for `RETURNS TABLE` |
| `returns` | `u8` (v79): `0` `RETURNS type`, `1` `RETURNS SETOF type`, `2` `RETURNS TABLE`, `3` `RETURNS type WINDOW` (v80, a window function); another value `XX001`. `0`, `1` and `3` need a non-empty `result`, `2` an empty one (`XX001`) |
| &nbsp;&nbsp;`column_count` | `u16`, at least 1 (`XX001`) — **only when `returns` is 2** |
| &nbsp;&nbsp;per column: `name`, `type` | `u16` length ‖ UTF-8 each: the column's name (non-empty, `XX001`) and type spelling — **only when `returns` is 2** |
| `kernel` | `u16` length ‖ UTF-8: the bound kernel's name (`int64_add`, `myapp.status_label`) |
| `kernel_version` | `u32`: the kernel's version when the definition was created (jed's engine kernels are 0) |

A **type spelling** is a preloaded or host type's canonical name (`i64`, `text`, `decimal`, `inet`, never
a typmod: `varchar(5)` is `varchar`), a database's enum, composite or domain name as written, or a
pseudo-type (`anyelement`, `anyarray`, …, `any`), with `[]` after an array's element spelling. A reader
recomputes the key from the body and rejects a mismatch (`XX001`), as it does a spelling that names no
type of the file or the environment, trailing bytes, or a body that ends early. A definition's kernel
is **not** checked at load: an entry whose kernel the opening environment lacks, or registers at a
different version, loads, and only a call of the function fails (`XX002`). The function's facts
(volatility, strictness, leakproofness, cost, a set-returning kernel's row estimate, a window
kernel's frame sensitivity) are the kernel's and are not stored.

**Worked example.** `CREATE FUNCTION my_add(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'` is
the key `0B 6D 79 5F 61 64 64 28 69 36 34 2C 69 36 34 29 00 01` (group 11, `my_add(i64,i64)`) and the
body

```
00 06 6D 79 5F 61 64 64        name "my_add"
00 02                          param_count 2
00 00 03 69 36 34              flags 0, type "i64"
00 00 03 69 36 34              flags 0, type "i64"
00 03 69 36 34                 result "i64"
00                             returns 0 (RETURNS i64)
00 09 69 6E 74 36 34 5F 61 64 64   kernel "int64_add"
00 00 00 00                    kernel_version 0
```

`CREATE FUNCTION labelled(i64) RETURNS TABLE(n i64, label text) LANGUAGE internal AS
'jed.test/k.pairs'` (v79) has the body

```
00 08 6C 61 62 65 6C 6C 65 64  name "labelled"
00 01                          param_count 1
00 00 03 69 36 34              flags 0, type "i64"
00 00                          result "" (RETURNS TABLE)
02                             returns 2
00 02                          column_count 2
00 01 6E 00 03 69 36 34        column "n" i64
00 05 6C 61 62 65 6C 00 04 74 65 78 74   column "label" text
00 10 6A 65 64 2E … 72 73      kernel "jed.test/k.pairs"
00 00 00 00                    kernel_version 0
```

`CREATE FUNCTION rn() RETURNS i64 WINDOW LANGUAGE internal AS 'jed.test/k.rn'` (v80) has the body

```
00 02 72 6E                    name "rn"
00 00                          param_count 0
00 03 69 36 34                 result "i64"
03                             returns 3 (WINDOW)
00 0D 6A 65 64 2E … 72 6E      kernel "jed.test/k.rn"
00 00 00 00                    kernel_version 0
```

### Operator entry (group `12`, v77)

One entry per operator definition (`CREATE OPERATOR`,
[../design/builtin-registration.md](../design/builtin-registration.md) D12b). The key's name is the
symbol, `(`, the left operand type's spelling (empty for a prefix operator), `,`, the right operand
type's spelling and `)`: `###(i64,i64)`, `!!(,i64)`. Every text field is `u16` byte length ‖ UTF-8,
and a type is a *Function entry* type spelling. The body:

| field | encoding |
|---|---|
| `symbol` | the operator's symbol, non-empty (the key's, repeated so the key can be checked) |
| `left` | the left operand type; empty for a prefix operator |
| `right` | the right operand type, non-empty |
| `function` | the function's name, non-empty; the function takes exactly the operand types |
| `commutator` | the declared commutator's symbol, or empty |
| `negator` | the declared negator's symbol, or empty |
| `restrict` | `u8`: the selectivity class, `0` opaque, `1` match, `2` matching; another value `XX001` |

A link names a symbol, the partner's operand types following from the operator's (a commutator over
`(right,left)`, a negator over the same types); a link with no such operator is kept and inert.

**Worked example.** `CREATE OPERATOR ### (FUNCTION = add8, LEFTARG = i64, RIGHTARG = i64, COMMUTATOR =
###)` is the key `0C 23 23 23 28 69 36 34 2C 69 36 34 29 00 01` (group 12, `###(i64,i64)`) and the body

```
00 03 23 23 23                 symbol "###"
00 03 69 36 34                 left "i64"
00 03 69 36 34                 right "i64"
00 04 61 64 64 38              function "add8"
00 03 23 23 23                 commutator "###"
00 00                          negator (none)
00                             restrict opaque
```

### Aggregate entry (group `13`, v77; v78 extras; v81 ordered-set; v82 kernel)

One entry per aggregate definition (`CREATE AGGREGATE`). The key's name is the aggregate's name, `(`,
its argument types' spellings joined by `,`, and `)`: `s2(i64)`; an aggregate over `*` has none:
`s0()`. The body:

| field | encoding |
|---|---|
| `name` | `u16` length ‖ UTF-8, non-empty (the key's) |
| `arg_count` | `u16`; 0 for an aggregate over `*` (v78) |
| per argument: `type` | `u16` length ‖ UTF-8 |
| `sfunc` | `u16` length ‖ UTF-8, non-empty: the transition function, over `(stype, args…)` — an ordered-set aggregate's over `(stype, aggregated args…)`; empty for a kernel aggregate (bit 7) |
| `stype` | `u16` length ‖ UTF-8, non-empty: the state type; empty for a kernel aggregate |
| `finalfunc` | `u16` length ‖ UTF-8: the final function over `(stype)` — an ordered-set aggregate's over `(stype, direct args…)`, with bit 6 over `(stype, args…)` — or empty; empty for a kernel aggregate |
| `flags` | `u8`: bit 0 has an initial condition; bit 1 has a moving implementation (v78); bit 2 has a moving initial condition (v78, only with bit 1); bit 3 has a combine function (v78); bit 4 an ordered-set aggregate (v81; not with bit 1); bit 5 `HYPOTHETICAL` (v81, only with bit 4); bit 6 `FINALFUNC_EXTRA` (v81); bit 7 a kernel aggregate (v82: only alone, `flags` = `80`, with `sfunc`, `stype` and `finalfunc` empty); bit 7 with another bit or a non-empty name, bit 2 without bit 1, bit 5 without bit 4, or bits 1 and 4 together, `XX001` |
| `kernel` | `u16` length ‖ UTF-8, non-empty: the engine aggregate kernel's name (v82) — **only when bit 7 is set**, and then the body's last field (no other part follows) |
| `initcond` | `u32` length ‖ UTF-8: the `INITCOND` text — **only when bit 0 is set** |
| `msfunc` | `u16` length ‖ UTF-8, non-empty: the moving transition function over `(mstype, args…)` — **only when bit 1 is set** (with the next three) |
| `minvfunc` | `u16` length ‖ UTF-8, non-empty: the inverse transition function over `(mstype, args…)` |
| `mstype` | `u16` length ‖ UTF-8, non-empty: the moving state type |
| `mfinalfunc` | `u16` length ‖ UTF-8: the moving final function over `(mstype)`, or empty |
| `minitcond` | `u32` length ‖ UTF-8: the `MINITCOND` text — **only when bit 2 is set** |
| `combinefunc` | `u16` length ‖ UTF-8, non-empty: the combine function over `(stype, stype)` — **only when bit 3 is set**; recorded, never called |
| `direct_count` | `u16`: how many of the arguments, first, are direct (v81) — **only when bit 4 is set**; at least one argument is aggregated (`direct_count < arg_count`, else `XX001`); with bit 5 the last `arg_count − direct_count` direct arguments' spellings equal the aggregated ones', one by one (else `XX001`) |

`CREATE AGGREGATE s2(i64) (SFUNC = add8, STYPE = i64, FINALFUNC = neg8, INITCOND = '10')` is the body
`00 02 73 32 | 00 01 | 00 03 69 36 34 | 00 04 61 64 64 38 | 00 03 69 36 34 | 00 04 6E 65 67 38 | 01 | 00
00 00 02 31 30`. `CREATE AGGREGATE s0(*) (SFUNC = neg8, STYPE = i64, INITCOND = '1')` is `00 02 73 30 |
00 00 | 00 04 6E 65 67 38 | 00 03 69 36 34 | 00 00 | 01 | 00 00 00 01 31`, and `CREATE AGGREGATE s3(i64)
(SFUNC = add8, STYPE = i64, COMBINEFUNC = add8, MSFUNC = add8, MINVFUNC = sub8, MSTYPE = i64, MFINALFUNC
= neg8, MINITCOND = '0')` is `00 02 73 33 | 00 01 | 00 03 69 36 34 | 00 04 61 64 64 38 | 00 03 69 36 34
| 00 00 | 0E | 00 04 61 64 64 38 | 00 04 73 75 62 38 | 00 03 69 36 34 | 00 04 6E 65 67 38 | 00 00 00 01
30 | 00 04 61 64 64 38`. The ordered-set `CREATE AGGREGATE s4(i64 ORDER BY i64) (SFUNC = add8, STYPE =
i64, FINALFUNC = add8, INITCOND = '0', HYPOTHETICAL)`, keyed `s4(i64,i64)`, is `00 02 73 34 | 00 02 |
00 03 69 36 34 | 00 03 69 36 34 | 00 04 61 64 64 38 | 00 03 69 36 34 | 00 04 61 64 64 38 | 31 | 00 00 00
01 30 | 00 01`; with `FINALFUNC_EXTRA` and no `HYPOTHETICAL` or `INITCOND` its flags byte would be
`50` and the body would end `50 | 00 01`. The kernel aggregate `CREATE AGGREGATE s5(cents) (KERNEL =
'int64_sum')` (cents a host type), keyed `s5(cents)`, is `00 02 73 35 | 00 01 | 00 05 63 65 6E 74 73 |
00 00 | 00 00 | 00 00 | 80 | 00 09 69 6E 74 36 34 5F 73 75 6D`.

### Cast entry (group `14`, v77)

One entry per cast definition (`CREATE CAST … WITH FUNCTION`). The key's name is the source type's
spelling, `,`, and the target type's: `json,i64`. The body:

| field | encoding |
|---|---|
| `source` | `u16` length ‖ UTF-8, non-empty |
| `target` | `u16` length ‖ UTF-8, non-empty |
| `function` | `u16` length ‖ UTF-8, non-empty: the function over exactly `(source)` returning `target` |
| `context` | `u8`: `0` explicit, `1` assignment, `2` implicit; another value `XX001` |

`CREATE CAST (cents AS i64) WITH FUNCTION cent_val(cents) AS ASSIGNMENT` (cents a host type) is the
body `00 05 63 65 6E 74 73 | 00 03 69 36 34 | 00 08 63 65 6E 74 5F 76 61 6C | 01`.

For all three, a reader recomputes the key from the body and rejects a mismatch, an empty required
field, trailing bytes, a body that ends early, or a type spelling that names no type of the file or
the environment (`XX001`). The functions are **not** checked at load: an entry whose function the
opening environment lacks (or which no longer meets the definition's rules) loads, is listed by
introspection, and is absent from SQL; so does a kernel aggregate whose kernel the reading core does
not have, or whose arguments no longer meet the kernel's contract. Entries are bound after every *Function entry*, in key order.

### Type reference (v74)

Wherever the catalog names a type — a column, a composite field, an array's element, a range's
element, a domain's base, and an argument or result of a persisted host-function signature — it
writes a **type reference**: a `u8` code and what follows it.

| code | followed by | names |
|---|---|---|
| `26` | `u16 type_index ‖ i32 typmod` | a scalar type: the directory entry at `type_index`, with the typmod (`−1` = none) |
| `14` | `u16 name_len ‖ name` | a composite type (group `1`) |
| `15` | the element's type reference | an array (a structural `T[]`; its element is `26`, `14`, `21` or `22`) |
| `17` | the element's type reference | a range (its element `26` with typmod `−1`, the type one of the six range element types) |
| `21` | `u16 name_len ‖ name` | an enum type (group `8`) |
| `22` | `u16 name_len ‖ name` | a domain (group `9`) |

All integers are big-endian; the `i32` is two's complement. In a **column** entry the flags byte sits
between the code and the rest of the reference (*Table definition entry*); everywhere else the
reference is contiguous, and a composite field's and a domain's flags byte follows it. A
`type_index` at or past the directory's entry count, a typmod below `−1`, a code-`26` reference with
a typmod in a range element or a function signature, and any other code are `XX001`.

**Typmods.** A host type's typmod is what its `typmod_in` returned (host-types.md §2.5), any value
`≥ 0`. A preloaded type's packs the declaration's modifiers:

| type | typmod |
|---|---|
| `text` (`varchar(n)`), `bpchar` (`char(n)`) | `n`, `1 … 10 485 760` |
| `decimal` (`numeric(p,s)`) | `p << 16 \| (s & 0xFFFF)`: `p` `1 … 1000` in the high half, `s` `−1000 … 1000` as an `i16` in the low half |
| `timestamp(p)`, `timestamptz(p)`, `time(p)` | `p`, `0 … 6` |
| `interval` | `fields << 16 \| precision`: `fields` `0` (no qualifier) or the [datetime_units.toml](../types/datetime_units.toml) `interval_qualifier` code `1 … 13`; `precision` `0 … 6`, or `0xFFFF` for none, set only with no qualifier or one whose least field is `second`. No qualifier and no precision is `−1` |
| every other preloaded type | `−1` |

A typmod that is not one of these for its preloaded type is `XX001`; `−1` is always "none", so
`numeric` is `−1` and `numeric(5,2)` is `0x00050002`. A composite field, an array element and a domain
base pack exactly as a column does.

**Worked example.** A table `t (id i32 PRIMARY KEY, amt numeric(10,2) NOT NULL)` alone in its catalog
has a directory of two entries, `decimal` (index 0) and `i32` (index 1) — byte order of the names. The
`i32` entry is the key `0A 69 33 32 00 01` (group 10, `i32`, the `00 01` terminator) and the body
`00 00 ‖ 00 00 00 01 ‖ 03 ‖ 00`: an empty component, version 1, class `int32`, flags 0. The column
`amt` in `t`'s definition is

```
00 03 61 6D 74     col_name_len 3, "amt"
1A                 type_code 26 (a scalar type reference)
02                 flags: bit1 not_null
00 00              type_index 0 (decimal)
00 0A 00 02        typmod 10 << 16 | 2
```

and `id` is `00 02 69 64 ‖ 1A ‖ 02 ‖ 00 01 ‖ FF FF FF FF` (`i32`, no typmod; a primary-key member is
`NOT NULL`). Adding a `name varchar(8)` column adds a `text` entry at index 2, after `i32`, and no
index moves; adding a `b boolean` instead adds `boolean` at index 0, and `decimal` and `i32` move to 1
and 2, so `t`'s definition changes in both references. A host type `tag` of the layouts extension
(component `jed.example/layouts`, version 0, class `varbytes`, whose class rule stores `tag(n)` as
`bytes(n)`) used as `tag(3)` has the body

```
00 13 6A 65 64 2E 65 78 61 6D 70 6C 65 2F 6C 61 79 6F 75 74 73     component "jed.example/layouts"
00 00 00 00        version 0
00                 class varbytes
20                 flags: bit5 has_pairs
00 01              pair_count 1
00 00 00 03 07 03  typmod 3 → class bytes, n 3
```

and a column `k tag(3)` is `1A ‖ flags ‖ u16 index ‖ 00 00 00 03`.

### Stable type codes

Independent of any in-memory enum discriminant (which may be reordered). From v74 a scalar type is
named through the type directory, so the type codes are the codes of a type reference:

| `type_code` | type |
|---|---|
| 0 | reserved |
| 14 | composite (a user-defined row type — followed by the type name, **not** a fixed body; v9) |
| 15 | array (a structural `T[]` — followed by the element's type reference, **not** a fixed body; v10) |
| 17 | range (a structural range over a scalar element — followed by the element's type reference, **not** a fixed body; v16 — [../design/ranges.md](../design/ranges.md)) |
| 21 | enum (a user-defined enum type — followed by `u16 name_len` + the type name, **not** a fixed body; v57 — [../design/enum.md](../design/enum.md)) |
| 22 | domain (a user-defined domain — followed by `u16 name_len` + the domain's name; it adds no value body: a value is its base type's; v58 — [../design/domain.md](../design/domain.md)) |
| 26 | scalar (a preloaded or host type — followed by `u16 type_index ‖ i32 typmod` naming its *Type directory entry*; v74) |

**Retired codes.** Through v73 each scalar had its own code and a host type the code-`25`
descriptor: `1` `i16`, `2` `i32`, `3` `i64`, `4` `text`, `5` `boolean`, `6` `decimal`, `7` `bytea`,
`8` `uuid`, `9` `timestamp`, `10` `timestamptz`, `11` `interval`, `12` `f64`, `13` `f32`, `16`
`date`, `18` `json`, `19` `jsonb`, `20` `jsonpath`, `23` `bpchar`, `24` `time`, `25` a
host type's descriptor. At v74 each is `XX001` wherever a type reference is read. Through v74
`jsonpath` was not storable as a column, and a composite field, array element or domain base of it
held only `NULL`; from v75 each holds values ([../design/jsonpath.md](../design/jsonpath.md) §1).

**Each preloaded type below is of one class** ([../design/layout-classes.md](../design/layout-classes.md)):
`i16` `int16`; `i32` and `date` `int32`; `i64`, `timestamp`, `timestamptz` and `time` `int64`;
`boolean` `bool`; `f32` `float32`; `f64` `float64`; `uuid` `bytes(16)`; `decimal` `decimal`;
`interval` `interval`; `text`, `bpchar`, `bytea`, `json` and `jsonpath` `varbytes`; `jsonb` `jsonb`;
and a host type the class its directory entry records for the reference's typmod (a pair's class,
else the entry's: `varbytes`, `bool`, `int16`, `int32`, `int64` or `bytes(n)`). The value layouts
below are stated per type; each is its class's.

A **`f64`** value is the **8 IEEE 754 bytes, big-endian**, and a
**`f32`** value is the **4 IEEE 754 bytes, big-endian** — both behind the
presence tag, fixed-width, no length prefix, the `i64`/`uuid`/`timestamp` shape. The stored bits
are preserved verbatim for every value **except `NaN`**: a stored `-0.0` keeps its sign bit and
`±Infinity`/finite values keep theirs, but a `NaN` is **canonicalized to the single quiet pattern**
`0x7FF8000000000000` (`f64`) / `0x7FC00000` (`f32`) on write. A NaN's payload bits are
core-specific (Go's `math.NaN()` is `0x7FF8…001`, hardware `Inf − Inf` is the negative `0xFFF8…`),
so this NaN-only step is what keeps a stored NaN byte-identical across cores; everything else is
verbatim (the `-0 = +0` collapse is a comparison/key concern only — [../design/float.md](../design/float.md)
§3/§10). The on-disk bytes are byte-identical across cores (the float types are exempt from
cross-core identity only for *computed/rendered values*, not for *storage* — determinism.md §6).

A **text** column's effective collation is stored **only when non-`C`** (**new in v17**,
[../design/collation.md §5](../design/collation.md)): `flags` bit6 `has_collation` set, with the
name (`u16` length + UTF-8) appended after the default. A `C` (byte-order) column — the common case —
leaves the bit clear and writes nothing, so a non-collated column is byte-unchanged. `bytea` and
`uuid` have no collation. A non-integer PRIMARY KEY needs no extra catalog field — the key bytes live
in the data-page record (below), not the catalog.

A **decimal** column's `numeric(p,s)` and a **text** or **bpchar** column's `varchar(n)` / `char(n)`
(**v22**, **v60**; [../design/types.md §15](../design/types.md)) are typmods of the column's type
reference (*Type reference*, v74): `p` `1 … 1000` and `s` `−1000 … 1000` independent of `p`
([../design/decimal.md §2](../design/decimal.md), v61), `n` `1 … 10485760` code points, and `−1`
for an unconstrained `numeric` or an unbounded `text` / `varchar` / `string` / `bpchar`. A length
limit is enforced before a value is encoded, so the value codec is unchanged. Through v73 these were
a `u16 precision ‖ i16 scale` (`0` unconstrained) and a `u32 varchar_max_len` (`0` unbounded)
appended to the column entry after its flags byte.

A column with a **`DEFAULT`** ([../design/constraints.md](../design/constraints.md) §2)
persists in one of two presence-gated forms, after the typmod (so a column without a default is
byte-unchanged). A **constant** default persists its pre-evaluated value when `flags` **bit2**
(`has_default`) is set, via the **same value codec rows use** (presence tag + body): a present
default is `0x00` + the type body, a `DEFAULT NULL` is the lone `0x01`. An **expression** default
(a non-constant `DEFAULT`, e.g. `uuidv7()` or `1 + 1`) persists its **expression text** when
`flags` **bit3** (`default_is_expr`, **new in v8**) is set: a `u16` length then that many UTF-8
bytes, the parsed token sequence re-rendered by the closed token table in *Check-expression text*
below — identical to how a `CHECK` persists, and re-parsed on load (kept unparsed if it fails). bit2 and
bit3 are **mutually exclusive** (both set is `XX001`).

## The per-table data B+tree

Each non-empty table's rows are an **ordered B+tree** keyed by the row's encoded storage key
(memcmp order — [encoding.md](../design/encoding.md)), rooted at the table's `root_data_page`.
It is the on-disk image of the in-memory copy-on-write B+tree (transactions.md §3, pmap):
node ↔ page, one-to-one. **All records live in leaves** (v24 —
[../design/bplus-reshape.md](../design/bplus-reshape.md)); an **interior** node is a record-free
routing skeleton of **separator keys** and child pointers. A separator is a **copy of a boundary
key** from the first record of the right subtree at split time (for GIN, just the term and maximum, *Fan-out* below). It may
go **stale** after later deletes (it keeps routing correctly: every key in the left subtree is
`< sep` and every key in the right is `≥ sep`, forever). Lookups always descend to a leaf; a key
**equal** to a separator lies in the **right** subtree.

### Record (a key and its row)

A **record** is a key and its row value, stored only in leaves, column-major (*Leaf node* below).
The key is **stored, not derived** (a no-PK synthetic rowid is not reconstructable from row data).
There is no per-record payload length — a value's width comes from its type and its region's
directory/stride. The **on-disk size of a record** — the **split weight** the fan-out rules below
measure, and the byte basis of the temp-table budget ([../design/temp-tables.md §7](../design/temp-tables.md)) —
is its actual attributable bytes:

```
record_size = key_len + Σ_columns value_size
value_size  = 0                    for an elided key column (*Leaf node*)
            = width(type)          for any other fixed-width column (NULL included — a NULL occupies a slot)
            = 0                    for a NULL variable-width value (a zero-length span)
            = its stored leaf bytes (presence tag + body, or a pointer form — *Large values*)
                                   for a present variable-width value
```

An inline-plain `text` / `bytea` / `json` value's leaf bytes are `1 + len` (tag `0x05` and the
content, *Leaf node*), not the single-value codec's `3 + len`. `record_size` is the record's weight
in a plain leaf; a leaf's actual payload subtracts the savings of *Fan-out*, which belong to the
leaf, not to a record.

The v23 phantom `2 +` (the long-gone per-record `key_len u16`) is dropped.

**Column classes.** Every column type is either **fixed-width** — `i16` (2), `i32` (4), `i64` (8),
`boolean` (1), `uuid` (16), `timestamp`/`timestamptz` (8), `date` (4), `interval` (16), `f64` (8),
`f32` (4), and (v51) a **`numeric(p,s)` column with `p ≤ 38`** (2 for `p ≤ 4`, 4 for `p ≤ 9`, 8 for
`p ≤ 18`, and — **v61** — 16 for `19 ≤ p ≤ 38`) — or **variable-width**: `text`, `bytea`, any other
`decimal` column (unconstrained, or `p ≥ 39`), `json`, `jsonb`, composite, array, range (exactly the spillable set of *Large values*). The
class decides the column's leaf region shape (*Leaf node* below). `decimal` is the one type whose
class depends on its typmod; the typmod is in the column's catalog entry, so the class is known
before any leaf is read.

The width is the type's **layout class**'s body width
([../design/layout-classes.md §3](../design/layout-classes.md),
[../types/layout_classes.toml](../types/layout_classes.toml)): `bool` 1, `int16` 2, `int32` 4,
`int64` 8, `float32` 4, `float64` 8, `bytes(n)` n, `interval` 16, a `decimal` slot by typmod; the
classes `varbytes` and `jsonb`, and `decimal` without a slot, are variable-width. Each preloaded
type below is of one class: `i16` `int16`; `i32` and `date` `int32`; `i64`,
`timestamp`, `timestamptz` and `time` `int64`; `boolean` `bool`; `f32` `float32`; `f64`
`float64`; `uuid` `bytes(16)`; `interval` `interval`; `decimal` `decimal`; `text`, `bpchar`,
`bytea` and `json` `varbytes`; `jsonb` `jsonb`; and a host type the class its type directory entry
records for the use's typmod (a pair's class, else the entry's: `varbytes`, `bool`, `int16`, `int32`,
`int64` or `bytes(n)`; v74). Every byte rule that this
document states for a set of types — the leaf region shapes, kinds 1, 2, 4, 6 and 7, an elided
primary-key column, `fixed_key` — is a rule over the classes, restated by type for reading; no
byte depends on which type of a class a column has.

**Index trees (v5).** A secondary index ([../design/indexes.md](../design/indexes.md)) is a
B+tree of exactly this shape, rooted at the catalog's `index_root_page`, whose records have
**zero value columns**: a record is its entry key alone (indexes.md §3), `record_size = key_len`.
Every node, split/merge, allocation, commit, and reclamation rule below applies to an index tree
unchanged — a GIN index's entry tree too ([../design/gin.md §4](../design/gin.md)).

**`RECORD_MAX`.** The deterministic compression/externalization planner uses
`RECORD_MAX(K) = max(0, floor((C − 12 − 16·K)/2))`, where `K` is the value-column count,
as its target stored-record weight. Its value is deliberately kept from v23
([../design/bplus-reshape.md §4.2](../design/bplus-reshape.md)) so the thresholds of
[../design/large-values.md](../design/large-values.md) do not change. Since **v3**, a record
over the target first has its large values compressed and/or externalized (*Large values*
below). If those passes cannot reach the target, the remaining record is still admissible
when its complete one-record leaf fits. At the 8192-byte default, the `K = 1` target is
`(8176−28)/2 = 4074`; the 256-byte fixtures use 106 bytes for `K = 1` and 98 for `K = 2`,
causing `overflow_table.jed`'s ~600/300-byte values to spill. A 600-column `i32` table has
target zero, but an 8-byte key plus fixed slots and one-row overhead occupies only 6016
of 8176 payload bytes; [../conformance/suites/ddl/views_long_definition.test](../conformance/suites/ddl/views_long_definition.test)
pins its admission. Two such rows split into two one-record leaves.
Key-only index trees (`K = 0`) retain full entry keys and use actual node page fit without
disposition planning. An index over a spilled table value can retain a key larger than
half a page, as pinned by `dml/index_spilled_key.test`. Every resulting leaf and interior
must fit. A mutation for which the pinned split rules cannot form fitting nodes fails
`feature_not_supported` (**`0A000`**) before storage work; a key that fits one leaf may
fail when later copied to an interior separator.

### Leaf node (`page_type = 2`)

Header (`item_count = N`, `next_page = 0`, `N ≥ 1`) followed by a **column-major (PAX)** payload
(v52). The `N` records' keys are in **ascending key order**. Every directory entry in a leaf is a
big-endian **`u16`**: an offset within one page, and a page is at most 64 KiB. The payload, in order:

1. **leaf flags** — one byte. **Bit 0 `fixed_key`**: every key of this tree has one length. **Bit 1
   `key_prefix`**: this leaf stores its keys' shared prefix once. Bits 2–7 are reserved, written
   `0`, and `XX001` if set.
2. **key length** (only with `fixed_key`) — a `u16`, the length of every key, never `0`.
   `fixed_key` is a property of the **tree**, set on every leaf of it and fixed by the schema:
   - a **table** tree has it when the table has no primary key (the 8-byte synthetic rowid), or
     when every primary-key member is a scalar whose key encoding has a fixed width — `i16`,
     `i32`, `i64`, `boolean`, `uuid`, `date`, `timestamp`, `timestamptz`, `f32`, `f64`, `interval`
     ([encoding.md](../design/encoding.md)) — and the widths sum to at most 65535;
   - an **index** tree (a GIN entry tree too) never has it: an index entry's key holds a nullable
     slot per element, whose length depends on whether the element is NULL.

   A writer refuses a leaf holding a key of another length. The page names its own key length, so
   a reader takes it from the page.
3. **key prefix** (only with `key_prefix`) — a `u16` length `p ≥ 1`, then `p` bytes: the first `p`
   bytes of every key of the leaf. Let `L` be the length of the longest common prefix of the leaf's
   first and last key (which every key between them shares, since keys are sorted), capped at
   65535. The prefix is stored exactly when `N ≥ 2` and `N·L > L + 2`, with `p = L`; otherwise the
   bit is clear. With `fixed_key`, `p < key length`.
4. **key directory** (absent with `fixed_key`) — `N` **end offsets**: `keyOff[i]` is the byte offset
   one past stored key `i` within the key blob; stored key `i` is
   `keyBlob[keyOff[i−1] : keyOff[i]]` with `keyOff[−1] = 0`.
5. **key blob** — the `N` **stored keys** concatenated in ascending order. A stored key is the key
   without its first `p` bytes (`p = 0` without `key_prefix`). With `fixed_key`, stored key `i` is
   at `i·(key length − p)`.
6. **column directory** — `K+1` entries: `colStart[c]` is the **absolute payload offset** of column
   `c`'s region; `colStart[K]` is the payload end (the authoritative content length — the page body
   beyond it is zero-fill). For an index tree (`K = 0`) this is the single value `colStart[0]` =
   payload end, and there are no column regions.
7. **column regions**, `c = 0 … K−1` in declaration order, contiguous.

**Elided key columns.** A table column is **key-derivable** when it is a primary-key member whose
value body is, byte for byte, its key encoding: `i16`, `i32`, `i64`, `date`, `timestamp`,
`timestamptz`, `boolean`, `uuid`. (`f32`, `f64` and `interval` are not: their keys canonicalize.)
The **leading run** of key-derivable members of the primary key, in key order, is **elided**; the
run stops at the first member that is not key-derivable, since key offsets after it are not fixed.
An elided column has an **empty region** (`colStart[c] = colStart[c+1]`, no flags byte): its value in
record `i` is the bytes of key `i` at the column's key offset (the sum of the widths of the elided
members before it), and it is never NULL. A writer refuses a row whose key bytes differ from the
value body it is not storing.

**A stored region** leads with a **region kind** byte. Kind `0` is the plain region of the
column's **class** (*Record* above); the other kinds are admitted only for the column types named,
and a region takes one **exactly when it is smaller than the plain region** (the *saving* below is
positive). Any other kind, or a kind on a column it does not apply to, is `XX001`. Kinds `3` and
`5` are reserved. Of kinds `1` and `6`, which apply to the same columns, a region takes the one with the
larger saving, kind `1` on a tie.

- **Kind 0, fixed-width column** — a **null bitmap** of `ceil(N/8)` bytes (**MSB-first**: record
  `i`'s NULL bit is `0x80 >> (i mod 8)` of byte `i / 8`; a set bit = NULL — the composite/array
  bitmap convention), then a **dense slot array** of `N × width` bytes: slot `i` is record `i`'s
  value body (the type's fixed-width inline body, **no presence tag**) at byte offset `i·width`; a
  NULL's slot is present but **zero-filled** (never read — the bitmap is the sole authority). There
  is **no value directory** — the stride is the width.
- **Kind 0, variable-width column** — a **value directory** of `N` **end offsets** (`valOff[i]` =
  one past value `i`'s bytes within the region's value blob; value `i` spans
  `[valOff[i−1], valOff[i])` with `valOff[−1] = 0`), then the value blob: each **present** value's
  **leaf bytes**. A **NULL is a zero-length span** — no bitmap, no tag byte; a present value's span
  is never empty, so span-emptiness is exact. A present value's leaf bytes are its *Value codec* /
  *Large values* form (**presence tag `0x00`/`0x02`/`0x03`/`0x04` + body**), with one exception: an
  **inline-plain `text`, `bytea` or `json`** value is the tag **`0x05`** followed by its content
  bytes, the rest of the span — the directory gives the length, so the codec's length is not
  stored. In a `text`, `bytea` or `json` column the tag `0x00` is `XX001`; `0x05` is `XX001`
  anywhere else. The tag `0x01` never appears inside a leaf region.
- **Kind 1, base plus offsets** — a fixed-width column whose value body is the sign-flipped
  big-endian integer body: `i16`, `i32`, `i64`, `date`, `timestamp`, `timestamptz`, and a
  fixed-width `numeric(p,s)` slot of 2, 4 or 8 bytes (v51; never the 16-byte slot of v61). After the null bitmap come the **base** — the smallest
  present value body read as an unsigned big-endian integer, at the column's width `w` (zero when
  no value is present) — a `u8` **offset width** `bw`, and `N` offsets of `bw` bytes: record `i`'s
  value body is `base + offset[i]` at width `w`; a NULL's offset is zero. `bw` is the narrowest of
  `0, 1, 2, 4` bytes that holds `largest − smallest` over the present values (`0` when they are
  all equal or none is present), and must be below `w`.

  ```
  saving = N·(w − bw) − (w + 1)        when bw < w and this is positive, else 0
  ```
- **Kind 6, base plus offsets with exceptions** (**new in v54**) — the columns of kind 1, when storing
  up to 16 present values whole lets every other take narrower offsets. After the null bitmap come the
  **base** (`w` bytes), the `u8` **offset width** `bw`, the `u8` **exception count** `E`, `E`
  **exception rows** (`u16` each, strictly ascending), the exceptions' `E` **value bodies** (`w` bytes
  each, in the order of their rows), and `N` offsets of `bw` bytes: exception `k`'s record has the
  `k`-th stored body, every other present record `i` has `base + offset[i]`; the exceptions' offsets
  and the NULLs' are zero. `1 ≤ E ≤ 16`, every exception row is below `N` and present (its NULL bit
  clear), and `bw` is one of `0, 1, 2, 4` and below `w`.

  A **layout** is an offset width `bw` narrower than kind 1's (the narrowest width holding
  `largest − smallest`, or `w`; and below `w`) and a **base** that is one of the present values; its
  exceptions are the present values below the base or above `base + 2^(8·bw) − 1`, and it is
  admissible when there are at most 16 of them (at least one, since the full span does not fit `bw`).
  Region kind 6 takes the admissible layout of least size `(E + 1)·(w + 2) + N·bw`, the narrower `bw`
  first and then the lower base on a tie. Its exceptions are therefore some of the column's 16
  smallest and 16 largest present values (counted as a multiset), so a writer measures a column from
  its 17 smallest and 17 largest present values alone.

  ```
  saving = N·(w − bw) − (E + 1)·(w + 2)       for the chosen layout, when this is positive, else 0
  ```

  A region's size stays nondecreasing as records are added, which *Fan-out* needs (the argument is
  there).
- **Kind 2, dictionary** — a `text`, `bytea` or `json` column. A `u16` **entry count** `D`
  (`1 … 256`), `D` end offsets, the **entries** concatenated, then `N` one-byte **codes**: value
  `i`'s span is entry `code[i]`. An entry is a value's whole kind-0 span, tag included; the empty
  entry is NULL. **Two values share an entry** only when both are NULL, or both are inline-plain
  (`0x05`) with equal content; a compressed or external value (`0x02`–`0x04`) always has its own
  entry, even if its bytes equal another's. Entries are in order of first use. With `dup` the total
  bytes of the spans that repeat an earlier entry:

  ```
  saving = N − 2 − 2·D + dup           when D ≤ 256 and this is positive, else 0
  ```
- **Kind 4, packed integer arrays** — an array column whose element type has an integer layout class
  ([../design/layout-classes.md](../design/layout-classes.md) §3): `i16[]`, `i32[]`, `i64[]`,
  `date[]`, `time[]`, `timestamp[]`, `timestamptz[]` (element width `w` of 2, 4 or 8 bytes; the
  temporal element types since v68), or an integer-class host type's array, when **every** value is NULL, the empty array, or an inline-plain (`0x00`)
  array with one dimension, lower bound 1, no NULL element (`HAS_NULLS` clear) and 1 to 254
  elements. `N` **count** bytes (`255` = NULL, `0` = the empty array, else the element count), the
  **base** — the smallest element body over the whole region as an unsigned big-endian integer at
  width `w` (zero when there is no element) — a `u8` **bit width** `b`, and every element of every
  array in record order as `element − base` in `b` bits, **MSB-first**, the last byte zero-padded.
  `b` is the bit length of `largest − smallest` (`0` when they are equal or there is no element).
  With `e` empty arrays and `a` other arrays holding `M` elements:

  ```
  saving = (2·N + 3·e + 11·a + M·w) − (N + w + 1 + ceil(M·b / 8))     when positive, else 0
  ```
- **Kind 7, bits** (**new in v72**) — a stored column of layout class `bool`
  ([../design/layout-classes.md](../design/layout-classes.md) §3): `boolean`, a `bool`-class host
  type, or a domain over either (never an elided key column, never an array). After the null bitmap
  (as kind 0's: `ceil(N/8)` bytes, MSB-first, a set bit = NULL) comes a **value bitmap** of
  `ceil(N/8)` bytes in the same bit order: record `i`'s bit is `0x80 >> (i mod 8)` of byte `i / 8`,
  set = `true` (the value body `0x01`), clear = `false` (`0x00`). A NULL's value bit is `0`, and so is
  every padding bit past record `N − 1` of the value bitmap's last byte (the null bitmap's padding is
  not read, as in kind 0); any other pattern, or a region whose
  extent is not `1 + 2·ceil(N/8)`, is `XX001`.

  ```
  saving = N − ceil(N/8)        when positive (every N ≥ 2), else 0
  ```

  The saving depends on `N` alone, so a writer takes kind 7 for every such column of a leaf of two or
  more records without looking at its values.

A leaf's payload size is `Σ record_size + leafOverhead(N, cols) − saving(leaf)` (*Fan-out* below).
A single-column scan reads one contiguous run (`colStart[c] … colStart[c+1]`). To parse: read `N`
from the header and the table's column classes and primary key from the catalog, then the flags
and directories in order. A reader may retain the raw directory byte ranges and read individual
entries on demand, and may rebuild a kind 1, 4 or 7 region, an elided column, or the full keys
lazily, but it must still scan and validate every end offset for ascending order and bounds, every
dictionary code for range, and every region's extent against its kind during the page parse/fault;
zero-copy retention does not defer corruption detection. The **choices** above are part of the byte
contract — the prefix is the longest one, stored exactly when it saves bytes; a region has the kind
that is smallest, kind 0 on a tie. A reader does not re-derive them: a leaf that parses but was not
written by these rules reads as the rows it holds. The integrity check re-derives them and reports
such a leaf as `leaf_not_canonical` ([../design/integrity-check.md](../design/integrity-check.md) §3.2).

**Rewriting a leaf from its page.** Each region is a function of its own column's stored values and
`N`, and the key section of the keys alone. A writer that changes some rows of a leaf it read may
therefore take the leaf's size from the page (a column none of whose values changed saves what its
stored region saves) and write the new page by copying the key section and every such region, and
by building the others from the stored value bytes, without decoding the rows. The result is the
page a full encode of the leaf's rows produces, given a page written by the rules above. A leaf that
parses but was not written by them carries its non-canonical regions forward until those columns
change; its rows are unaffected, and no writer produces one.

### Interior node (`page_type = 3`)

Header (`item_count = N`, `next_page = 0`) followed by the **record-free** payload (v24):

1. **`N + 1` child pointers** — each a big-endian `u32` page index, the roots of the `N + 1`
   subtrees, each subject to the selected meta's remap list (v53, *Remap list*). Child `i` holds keys in `[sep[i−1], sep[i])` (with `sep[−1] = −∞`, `sep[N] = +∞`);
   a key equal to `sep[i]` lies in child `i+1`.
2. **separator directory** — `N` big-endian `u32` **end offsets** into the key blob (the same
   end-offset convention as the leaf key directory).
3. **key blob** — the `N` separator keys concatenated, ascending, each the raw order-preserving
   encoded bytes of a boundary key ([encoding.md](../design/encoding.md)) — descent is
   byte-memcmp, no decode.

An interior node's payload size is `4·(N+1) + 4·N + Σ sep_len = 8·N + 4 + Σ sep_len`. To parse:
read `N` from the header, `N+1` child pointers, the `N`-entry directory, then the blob.

**`N = 0` interior nodes are legal** (one child pointer, an empty directory and blob — payload 4):
the degenerate product of splitting a two-separator interior whose separators are so large no
2-way split can keep a separator on each side (*Fan-out* below; only reachable with near-cap keys —
the `max_sep_table.jed` fixture pins the shape). A 0-key interior routes everything to its single
child, is always underfull, and is merged away by the next rebalance that touches it. The
**minimum-fanout invariant for capped table records**: any single separator + two pointers
always fits — `12 + sep_len ≤ 12 + RECORD_MAX(0) = 12 + (C−12)/2 ≤ C` — so every interior split
can leave at least one side with a separator. A key can exceed that target, including in
a key-only index entry. Every resulting interior, including the root, must pass `12 + sep_len ≤ C` for a
single separator (`44 + sep_len ≤ C` with encrypted bound pointers). A mutation that cannot
produce fitting nodes is a write-side `0A000`, not persisted corruption.

An empty table has `root_data_page = 0`, `row_count = 0`, and no node pages. A one-row table has
`row_count = 1` and is a single leaf with `N = 1`. The root may be a leaf (small table) or an interior node (taller tree); it is
distinguished by its `page_type`, never by its index.

### Fan-out: the size-driven split/merge byte contract

Fan-out is governed by **page fit**: a node may hold any number of entries whose serialized form
fits the page payload `C`, and it splits when it would overflow. This makes the node
boundaries — and therefore the on-disk bytes — a deterministic function of the **key set and
the order of mutations** (not of any in-RAM tuning constant). Every core and the Ruby
reference run the identical rules, so the trees are byte-identical. The rules (v24 — restated
for the two node kinds; [../design/bplus-reshape.md §4.2](../design/bplus-reshape.md)):

**Leaf payload (v52).** A leaf's payload is

```
payload(leaf) = Σ record_size + leafOverhead(N, cols) − saving(leaf)
saving(leaf)  = prefix saving + Σ_columns region saving
prefix saving = N·p − p − 2          when the key prefix is stored (*Leaf node*), else 0
region saving = the kind 1, 2, 4, 6 or 7 saving of *Leaf node* for a column of that kind's types, else 0
```

`saving(leaf)` is a function of the leaf's keys and rows alone, and is never negative. Every rule
below that measures a leaf — fit, overflow, the split point, underfull — uses this payload. A
stored value's contribution depends only on its stored form and content, so a leaf measured from
decoded rows and the same leaf measured from its page agree.

**A node "fits"** iff its payload size ≤ `C`. The invariant the writer maintains: every
committed node fits; every committed **leaf** is non-empty (`N ≥ 1`); an **interior** node has
`N ≥ 0` separators and `N+1` children (`N = 0` only in the degenerate case above); and every
non-root node is **at least half full** where it can be (`payload ≥ C/2`) — "where it can be"
because a record near `RECORD_MAX` (or a merge abandoned by the interior guard below) may leave
an underfull node, which is correct, just not compact.

**Insert.** Descend to the target leaf (interior nodes only route — `partition_point(sep ≤ key)`),
insert the record in key order, then walk back up: whenever a node overflows (`payload > C`),
**split it** and hand the separators to the parent (which may then overflow and split, etc.;
a root split grows the height by one, the new root an interior node over the split's nodes, built
with no edited position and split in turn if it overflows). A split is two-way wherever two fitting
halves exist and **multi-way** otherwise (below). For a key-only index, a single entry may not fit
a leaf, or a node may not fit one separator. The mutation then fails `0A000`; it does not invent an
empty leaf or emit an oversized page.

**Evening out with a sibling (leaves).** A leaf that overflows on the insert path is first evened
out with an adjacent leaf under the same parent, and is split only when that fails. Let the
overflowing leaf `L` be `child[i]` of its parent `P`, holding its records with the inserted or
replaced one, and let `L`'s own split be **two-way** (a leaf with no two fitting halves is not
evened; it splits multi-way, below). The candidates are the **right** sibling `child[i+1]`, then the
**left** sibling `child[i−1]`, each when `P` has it; a **right-edge edit** (below) considers the
right sibling only. For a candidate `S`:

1. `S` takes part only when it has room: `payload(S) ≤ C − ⌊C/8⌋`.
2. Let `M` be the two leaves' records in key order. `M` overflows, because `L` alone does. Split it
   **two-way** by the **balanced** rule, with no edited position, exactly as the delete path's
   merge-overflow split does, giving `m`. The candidate fails when no `m` keeps both halves
   fitting — the pair is never split multi-way, which would change `P`'s key count.
3. With `j = min(i, index of S)`, the candidate fails when `payload(P) − sep_len(j) + len(key[m]) >
   C` — the delete path's second abandon rule, tested against `P` as it is before this insert
   changes it.
4. Otherwise the two halves replace `child[j]` and `child[j+1]`, and `key[m]` replaces separator
   `j`. `P` keeps its key count, so nothing propagates further up.

The first candidate that succeeds is taken. When neither does, `L` splits as below. A root leaf has
no sibling, and interior nodes are never evened out. The candidate order, the room threshold and
both failure tests are part of this byte contract.

> Why: a split away from the right edge leaves two half-full leaves, so leaves filled in arrival
> order settle near two-thirds full, and an index is filled that way. Evening out first holds them
> near 84%: on a 1.3M-row, twelve-index load the index trees were a quarter smaller (73 → 56 MB,
> 64% → 84% full), for about 6% more load time and no more tree pages written per commit — fewer, in
> fact, on a bulk load (411 → 386), and within a page of the old count on single-row writes. A
> right-edge edit looks right only, so an append to the tree's last leaf, which has no right sibling,
> splits exactly as before and reads no other leaf. The room threshold keeps a sibling that is itself
> nearly full from being rewritten for a few bytes of slack: at `C/8` a densely packed tree stops
> evening out instead of rewriting two leaves for every insert.

**Split point (shared machinery).** For an overflowing node with entries `e[0 … N)`, define
`leftpayload(m)` / `rightpayload(m)` as the payload of the would-be left / right node under the
kind's split shape (below), and:

```
m_min      = the smallest m in the kind's range with rightpayload(m) ≤ C
m_max      = the largest  m in the kind's range with leftpayload(m)  ≤ C
m_balanced = the smallest m in the kind's range with 2·leftpayload(m) ≥ payload
m          = right-edge edit ? m_max : clamp(min(m_balanced, m_max), m_min, m_max)
```

A **right-edge edit** means the entry whose insert/replace triggered the rebuild is the node's
last (`index N−1`; for an interior node, the separator the child split just handed up landed at
the right edge) — sequential ascending loads land here every time and keep packing left nodes
~full. The delete path's **merge-overflow** split (below) and the insert path's evening-out split
(above) have no edited position and always take the balanced arm. An insertion with no fitting
two-way split (no `m_min ≤ m_max`, including no `m_min` at all) splits multi-way (next). An
interior **merge**-overflow with no fitting split instead **abandons the merge** (below).

**Multi-way split (v52, insert path only).** Through v51 a table leaf's payload was the sum of its
capped records, so a leaf that overflowed by one record always had two fitting halves. A v52 leaf's
saving depends on its content: one inserted or replaced record can widen a column's offsets, or
cost it its dictionary or its packed array form, for every record in the leaf, and the half that
holds that record may not fit however the leaf is divided. (A shortened key prefix cannot do this:
a key that shortens it is the leaf's first or last, and splitting it off alone fits.) A key-only
index leaf with a large entry between two others has the same shape, and through v51 failed
`0A000`. When no `m` in the range gives two fitting nodes:

```
left node  = entries [0, m_max)          (the largest fitting left node)
separator  = leaf: copy-up as below for key[m_max]; interior: sep[m_max], which moves up
remainder  = leaf: entries [m_max, N);   interior: separators (m_max, N) and their children
```

`m_max` is taken over the kind's two-way range (a leaf: `[1, N−1]`; an interior: `[1, N−2]`). The
remainder is built by this same procedure: whole if it fits, a two-way split if one fits
(right-edge iff the edited entry is the remainder's last; an edited entry that is not in the
remainder gives it no edited position, so the balanced arm), an interior remainder of two
separators by the pinned `m = 1` split, otherwise another left node and remainder. The parent
receives every separator, in order, and the edited position it uses for its own split is the last
separator received. If any node this produces does not fit — no `m_max` exists, or a remainder or
pinned side holds a single entry or separator longer than a node — the mutation fails `0A000` and
nothing of the split is kept, at any level including root growth.

For a table leaf this yields **at most three** leaves. Payload is nondecreasing in a leaf's set of
records, so the records before the edited one fit (they were in the leaf before), as do the
records after it and the edited record alone; with no fitting two-way split `m_max` is therefore
the edited index, and the remainder splits two-way by the balanced arm. An interior node's payload
is a sum, so it splits multi-way only when it received separators too long for two nodes to hold.

> Why two rules: largest-left-fit alone is optimal for ascending appends but degenerates to
> a `[N-2 | 1]` splinter for **any other** insert position — under random-order inserts
> (secondary-index maintenance, a future random pk source) leaves converge on a few-percent
> fill (the 2026-06 benchmark finding, [../design/benchmarks.md](../design/benchmarks.md)).
> The position hint keeps the ascending fast path byte-for-byte unchanged while random
> inserts settle at the classic ~66-70% B-tree fill by splitting alone; evening out with a
> sibling first (above) raises that.

**Leaf split (copy-up).** Range `m ∈ [1, N−1]`. The left leaf gets records `[0, m)`, the right
leaf gets `[m, N)` — **no record leaves the leaf level** — and the parent gains a separator that is
a **copy of the right leaf's first routing key**. For a GIN entry tree this is
`key[m][0 .. len(key[m]) − 2 − (trailer & 0x7fff))`, including the whole term
and maximum storage key. For every other B+tree it is the whole `key[m]`.
Apply this rule on every leaf split, including multi-way splits, evening
out with a sibling and re-splitting a merged leaf. Use the resulting separator
length for parent fit. Interior splits and merges use the stored separator
unchanged. Leaf size calculations always use the complete records.

`leftpayload(m)` is the leaf payload of
records `[0, m)` — `Σ_{i<m} record_size(i) + leafOverhead(m, cols) − saving` of those records, each
half with its own prefix, bases, widths and dictionaries; `rightpayload(m)` symmetrically over
`[m, N)`. Both are nondecreasing in the number of records in the half (a record adds at least its
stored bytes, a prefix can only shorten, an offset width only widen, and a region's size is the
smallest of nondecreasing sizes — for kind 6, a layout of the larger set gives one of the smaller set
no larger: keep its width and raise its base to the smaller set's least value at or above it (or its largest), which
excepts only values the larger layout excepted; and when that width is not narrower than kind 1's of
the smaller set, kind 1 there is smaller still), which is what the `m_min` / `m_max` / `m_balanced`
scan relies on.
Both sides are non-empty by the range; both must fit, or the split is multi-way (above). Records
that reach the disposition target have the two-record-fit guarantee below. Every insertion,
including irreducible records above that target, must produce fitting leaves or fail `0A000`
(*Why the record cap*).

**Interior split (push-up).** The median separator **moves up** (it is a pure routing key —
nothing below owns it): the left node gets separators `[0, m)` + children `[0, m]`, separator
`sep[m]` is handed to the parent, the right node gets separators `[m+1, N)` + children
`[m+1, N]`. `leftpayload(m) = 8·m + 4 + Σ_{i<m} sep_len(i)`; `rightpayload(m) = 8·(N−1−m) + 4 +
Σ_{i>m} sep_len(i)`. Range: `m ∈ [1, N−2]` when `N ≥ 3` (both sides keep a separator); when
`N = 2` (only reachable when two separators + pointers overflow `C` — near-cap separators) the
split is **pinned to `m = 1`**: the left node keeps `sep[0]` (fits, by the minimum-fanout
invariant), `sep[1]` moves up, and the right node is the degenerate `N = 0` interior.

**Delete.** Descend to the holding **leaf** (a separator equal to the key just routes right — it
is never deleted or replaced; separators may go stale), remove the record, then walk back up
rebalancing by **merge-then-maybe-split** (no borrow rotation — merge subsumes it):

- **Statement DELETE runs.** In the write phase of a SQL DELETE, consume the already
  selected table keys in their existing order. Then do the same separately for each
  ordinary B-tree index's entry keys, in maintenance order. Starting with a hit,
  use a single edit when the leaf holds fewer than 16 records. On such sparse
  leaves even one wide row can materially change the packing after a merge.
  Otherwise take up to 512 keys while each next key equals the next record in this
  leaf. Stop before any mismatch or leaf boundary. Remove that span in one edit,
  rebalance once on the way up and collapse the root before seeking the next key.
  A miss consumes only the probe. This grouping is independent of residency, row
  encoding and whether limits are set.
- **GIN removal windows.** Use [gin.md §5.2](../design/gin.md) to group
  disappearing or shrinking runs inside one leaf. The group can contain
  gaps. Apply the group before testing underflow, even when every edit
  replaces a run. Unlink an emptied leaf on a multi-record removal as
  above and collapse the root before the next group. Other operations
  retain their existing schedule. The page layout and reader are unchanged.
- A non-root child is **underfull** when its `payload < C/2`.
- **Empty unary subtree.** If deleting a leaf's last record leaves it below one
  or more zero-key interiors, it has no sibling at its immediate parent. Carry
  that empty unary subtree upward. The first parent with another child removes
  the empty child pointer and separator `min(child_index, N−1)`; its own parent
  then applies the ordinary underfull rule. Do not merge the empty interior as an
  ordinary sibling: a subsequent degenerate split could retain its empty leaf.
  For a run of two or more records that empties a leaf with a sibling, remove
  its pointer and the same separator directly. Keep the surviving sibling intact,
  including its page identity. A single-record removal still uses the leaf merge below.
- When a child is underfull, **merge** it with an adjacent sibling — prefer the **right**
  sibling (`child[i+1]`) if it exists, else the **left** (`child[i-1]`):
  - **Leaf merge:** concatenate the two leaves' records into one leaf `M`; the parent **removes**
    the separator between them and the absorbed child (nothing is pulled down — the separator was
    only a routing copy).
  - **Interior merge:** concatenate `left separators ‖ parent separator ‖ right separators` (the
    separator **pulls down** — the merged node's children on either side need a routing key
    between them) and the two children lists into one node `M`; the parent removes that separator
    and the absorbed child.
  - If `M` fits (`payload(M) ≤ C`): `M` replaces the pair; the **parent loses one key**, so
    the parent may itself become underfull — handled when it returns to *its* parent.
  - If `M` overflows: **split `M` 2-way** by the balanced rule above; the two halves and the new
    separator replace the pair, so the **parent's key count is unchanged**. A **leaf** `M` can
    overflow even when both leaves were small, because its key prefix is no longer than either's
    and its offset widths no narrower; it splits by the same rule, and always two-way (dividing `M`
between the two original leaves gives two fitting halves, so a fitting `m` exists). An **interior**
    `M` (which absorbed a pulled-down separator, `payload(M) < 2·C`) can, with near-cap
    separators, admit **no** valid 2-way split (`m_min > m_max`): then the merge is **abandoned** —
    the two children and the parent separator stay exactly as they were (an underfull interior is
    tolerated; correctness is unaffected, only compactness). The abandon rule is deterministic
    and part of this byte contract.
  - **Parent overflow — the second abandon rule.** The parent's key count is unchanged by a
    merge-overflow split, but its **byte size is not**: the new separator (a leaf `M`'s `key[m]`,
    an interior `M`'s pushed-up `sep[m]`) replaces separator `j` and may be longer than it. Nothing
    on the delete path splits an interior node, so a parent that no longer fits would be
    unserializable. Therefore, when `payload(parent) − sep_len(j) + len(new separator) > C`, the
    merge is likewise **abandoned** — the two children and the parent separator stay exactly as
    they were, the underfull child tolerated. The test is made against the parent as it is when
    the merge is attempted, with the separator the split would hand up (the same `m` the split
    rule selects), before any node is replaced; both abandon rules are part of this byte
    contract. (A merge whose `M` fits only removes a separator, so it can never overflow the
    parent.)
- **Root collapse:** a leaf root that drains to `N = 0` empties the table
  (`root_data_page = 0`); an interior root that drains to `N = 0` is replaced by its single
  child (height − 1), repeating through zero-key interior roots until reaching a
  nonempty leaf or an interior with a separator; an empty leaf then empties the
  table. No committed leaf is empty, including below a degenerate interior.

**Why the record cap.** When `C ≥ 12 + 16·K` and each table record reaches the
`RECORD_MAX(K)` disposition target, a two-record leaf never exceeds `C`, for every column
mix: the worst case is all-variable columns (`V = K`) with a key directory, whose overhead is
`1 + 4 + 2·(K+1) + 5·K = 7 + 7·K ≤ 12 + 16·K`, and savings only lower a payload. Therefore
`2·RECORD_MAX(K) + leafOverhead(2, cols) ≤ C`. Such a leaf overflows only at
`N ≥ 3`; the split can leave two nonempty fitting halves. The disposition target keeps its v23
value.

This is a conditional fit guarantee, not a separate row-admission rule. Fixed slots,
external pointers, and keys cannot always be reduced to the target; wide rows can have
a zero target and still fit a page. Those rows and full key-only index entries use the
same split algorithm with explicit page-fit checks. No empty sibling is introduced: an insertion
whose single entry does not fit a node fails `0A000`.
Interiors carry no records and independently check all resulting payloads, including the
new root. The pinned `N = 2` degenerate interior split and both merge-abandon guards remain
unchanged.

### Value codec

A row value is encoded behind a named `encode_value`/`decode_value` seam, by column type. All
forms begin with a 1-byte **presence tag**: `0x00` **present-inline-plain**, `0x01` **NULL** (the
tag alone), `0x02` **present-external-plain** (the body is an overflow pointer), `0x03`
**present-inline-compressed**, `0x04` **present-external-compressed** (the `0x02`–`0x04` bodies
are in *Large values* below). Any other tag is `data_corrupted`. `0x00` and `0x01` are **unchanged
from v1**. **Inside a leaf** the tags are partly elided (*Leaf node* above): a fixed-width
column's region stores bare bodies in dense slots (presence from the region bitmap — no tag at
all), and a variable-width column's region stores the tagged forms for present values but encodes
NULL as a zero-length span — so `0x01` never appears in a leaf — and writes an inline-plain `text`
/ `bytea` / `json` value as the leaf-only tag `0x05` and its content, without the length
(v52). This full tagged codec — including
`0x01` — remains normative for every **single-value context**: a catalog constant `DEFAULT`,
overflow-chain content reconstruction, and the recursive composite/array element bodies below.
The present-**inline-plain** body depends on the type:

- **Integers** (`i16`/`i32`/`i64`) — the **same order-preserving bytes as keys**
  ([encoding.md §2.1](../design/encoding.md)): fixed-width big-endian, sign-bit flipped.

- **`text`** — a **`varint` byte-length** then exactly that many **UTF-8 bytes** (the `C`
  collation's bytes, verbatim — no escaping, no terminator). The empty string is
  `00`(tag)`00`(len). The **`varint`** (**v94**; a `u16` before) is an unsigned LEB128 integer, seven
  bits a byte, least significant first, the high bit set on every byte but the last. It holds a `u32`,
  so it takes at most five bytes, and it must be the **shortest** encoding: equal values then have
  equal bodies, which filters over stored bytes rely on. A longer encoding, a value over a `u32`, or a
  length past the end of the data is `data_corrupted`.

- **`boolean`** — a single **`bool-byte`** body: `00` false, `01` true (any other byte is
  `data_corrupted`).

- **`decimal`** — a compact self-describing codec: a **`u8` `flags`** (bit0 = sign, `1` =
  negative; bits 1–7 reserved `0`); a **`u16` `scale`** (the value's display scale `s`); a
  **`u16` `ndigits`** (number of base-10⁴ groups); then `ndigits` × **`u16`** (big-endian)
  groups, **most-significant first**, each `0 … 9999`. **Canonical zero** is
  `flags=0, scale=s, ndigits=0`.

  **Fixed-width column slot (v51, widened in v61).** A table column declared `numeric(p,s)` with
  `p ≤ 38` — or (**v89**) declared `(p,s)` of a host type whose *Type directory entry* sets bit 7
  (`decimal_io`'s packing) — does not use that codec in its leaf region. Its slot is the value's **unscaled integer**
  `u = value × 10^s` (so `|u| < 10^p`) in the **integer body** of the slot's width — 2 bytes for
  `p ≤ 4`, 4 for `p ≤ 9`, 8 for `p ≤ 18`, 16 for `19 ≤ p ≤ 38` (**v61**) — big-endian, sign-bit
  flipped, exactly the `i16`/`i32`/`i64` bytes and, at 16 bytes, the same body of a 128-bit
  two's-complement integer (`u = −1` is `7F FF … FF`, `u = 0` is `80 00 … 00`). The value read back is
  `u × 10^−s` at display scale `max(s, 0)`: `u` at scale `s` when `s ≥ 0`, and the integer
  `u · 10^|s|` at scale 0 for a negative scale (**v61**). This is lossless because a constrained
  column stores only values already rounded to scale `s` and checked against `p`
  ([../design/decimal.md §2](../design/decimal.md)). Every bit pattern is a valid slot, as for an
  integer column: a magnitude of `10^p` or more is a value outside the column's typmod, which the
  integrity check reports as `typmod_violation`
  ([../design/integrity-check.md §3](../design/integrity-check.md)), not `data_corrupted`. A 16-byte
  slot's region is always kind 0 (*Leaf node*). The form is the **leaf slot only**: the column's MCV
  and histogram values in its statistics entries, the column's constant `DEFAULT` in the catalog, a
  decimal field or element inside a composite, array, range, or `jsonb` value, and a column whose
  `p ≥ 39` all use the self-describing codec above, and keys use `decimal-order-preserving`
  ([encoding.md §2.5](../design/encoding.md)).

- **`bytea`** — a **`varint` byte-length** (as `text`'s) then that many **raw bytes** (no UTF-8
  validation; any byte allowed). The empty value is `00`(tag)`00`(len).

- **`uuid`** — a **fixed 16-byte** body (the raw `uuid-raw16` bytes — encoding.md §2.7), with
  **no length prefix**.

- **`timestamp` / `timestamptz`** — both store an **`i64` microsecond instant** via the
  **same 8-byte order-preserving integer body as `i64`** (the two types differ in
  semantics, not bytes); the `±infinity` sentinels are the extreme `i64` values.

- **`interval`** — a **fixed 16-byte** body: **`i32` months**, **`i32` days**, **`i64` micros**,
  each **big-endian two's-complement** (plain — **no** sign-flip; this is the **value** codec,
  storing the three raw fields). No length prefix; the three fields are independent (PG's
  representation). interval **is** a key (the separate `interval-span-i128` **key** encoding — the
  16-byte canonical span, [../design/encoding.md §2.10](../design/encoding.md)), so its key body and
  value body genuinely differ: comparison / ordering / the stored key go through the canonical
  128-bit span, never these value bytes.

- **composite** (`type_code 14`, v9 — [../design/composite.md §4](../design/composite.md)) — a
  **null bitmap** of `ceil(field_count / 8)` bytes (**MSB-first**: field *i*'s NULL bit is
  `0x80 >> (i mod 8)` of byte `i / 8`; a set bit = that field is NULL and contributes **zero** body
  bytes), then each **present** field's value-codec body **in declaration order**, written
  **without its own presence tag** (the bitmap carries presence). A field that is itself a
  composite **recurses** (its body is another bitmap + field bodies). A **whole-value-NULL**
  composite is the lone `0x01` tag (no bitmap). The field types come from the column's composite
  type in the catalog, so the body is self-delimiting. Worked example,
  `addr AS (street text, zip i32)`: `('Main', 90210)` → `00`(tag) `00`(bitmap) `00 04 4D 61 69 6E`
  (text body) `80 01 60 62` (i32 body) — an 11-byte body; `('Main', NULL)` → `00`(tag) `40`
  (bitmap: field 1 NULL) `00 04 4D 61 69 6E` (the int field omitted) — a 7-byte body.

- **array** (`type_code 15`, **v10** — [../design/array.md §4](../design/array.md)) — `ndim u8`,
  `flags u8` (bit 0 = `HAS_NULLS`; other bits reserved, 0), then per dimension `len u32 BE` +
  `lb i32 BE`, then (only when `HAS_NULLS`) a **null bitmap** of `ceil(N / 8)` bytes (MSB-first, like
  composite; `N` = product of the dim lengths), then each **present** element's value-codec body
  **without its own presence tag** (row-major). `ndim` ranges 0–6 (`MAXDIM`): an **empty array** is
  `ndim = 0` (the two bytes `00 00`, no dims/bitmap/elements); a 1-D value is `ndim = 1`; a multidim
  value records each dimension's `len`/`lb` (the `lb` field carries a value's custom lower bound —
  [../design/array.md §12](../design/array.md)). A **whole-value-NULL** array is the lone `0x01` tag. The element
  type comes from the column's array type in the catalog, so the body is self-delimiting; fixed-width
  elements pay **no** per-element prefix. Worked example, `i32[]`: `{1,2,3}` → `00`(tag) `01`(ndim)
  `00`(flags) `00 00 00 03`(len) `00 00 00 01`(lb) `80 00 00 01 80 00 00 02 80 00 00 03`(three i32
  bodies); `{1,NULL,3}` → `00 01`(HAS_NULLS) `00 00 00 03 00 00 00 01` `40`(bitmap: elem 1 NULL) +
  the bodies for elements 0 and 2.

- **enum** (`type_code 21`, **v57** — [../design/enum.md §4](../design/enum.md)) — `sort_key_len u8`
  then the label's sort key (1 … 255 bytes, each `01 … FF`). The label comes from the column's enum
  type in the catalog; a sort key no label of that type has is `XX001`. In a leaf an enum column is a
  variable-width column in a plain (kind 0) region — never a dictionary, base-plus-offsets, or packed
  region — and its value is always inline-plain (`0x00`): an enum is not a spillable column, so it is
  never compressed or stored out of line, whatever the record's size. An enum primary-key member is
  never elided from the leaf (its key is not its value body). Worked example, `mood AS ENUM ('sad',
  'ok')`: `'ok'` → `00`(tag) `01 81`.

**Rowid reconstruction (no-PK tables).** The synthetic rowid is allocated from a **monotonic
counter** that is never reused. It is **not stored** — on load it is set to `max(rowid) + 1`
over the table's persisted keys (0 for an empty table), exact because a no-PK key is a bare
`i64` rowid. The largest is the rightmost leaf's last key. Follow the last child
at each level and use the ordinary verified leaf and key readers, including
the key prefix. A missing key, a length other than eight or a successor
outside `i64` is `XX001`. No row payload is needed.

### Large values (overflow pages + compression, v3)

When a record would exceed `RECORD_MAX`, the engine **compresses** its largest variable-length
values and, where that is not enough, stores them **out-of-line**, so the record falls back under
the cap (the design rationale and decisions are in
[../design/large-values.md](../design/large-values.md) §12/§13). The mechanism:

- **Disposition decision (deterministic, a §8 contract).** Compute the all-inline-plain record
  size `R = key_len + Σ value_size` (the v24 `record_size` basis — *Record* above: a fixed-width
  column contributes its width, a NULL variable-width value 0, a present variable-width value its
  tagged inline-plain encoding); if `R ≤ RECORD_MAX`, every value stays inline-plain — a record
  that fits is **never** compressed or spilled. Otherwise run two passes over the spillable
  values (the variable-width class; fixed-width types never compress or spill), each
  pass visiting **largest encoded size first, ties broken by ascending column index**:

  1. **Compress pass.** Candidates: spillable values whose content payload is
     ≥ **`S_COMPRESS = 32`** bytes, ordered by their **inline-plain** encoded size. For each, in
     order, while `R > RECORD_MAX`: run the pinned LZ4 encoder ([lz4.md](lz4.md)) over the
     payload; adopt the compressed form **iff its encoded inline size (`7 + comp_len`) is
     strictly smaller than the inline-plain encoded size** (the *store-smaller* rule —
     a non-shrinking value stays plain, so a reader never pays for a useless decompression).
  2. **Externalize pass.** Candidates: spillable values whose **current** encoded size exceeds
     their external-pointer size (9 bytes plain / 13 bytes compressed), ordered by current
     encoded size. For each, in order, while `R > RECORD_MAX`: move the value's stored bytes
     (compressed if pass 1 adopted compression, else plain) into an overflow chain, leaving the
     fixed pointer in the record.

  The same rule computes the B-tree split weight (`record_size`) and drives the serializer, so
  in-memory split points match on-disk pages, and the per-value compression **attempts** of pass 1
  are what the `value_compress` cost unit meters ([../design/cost.md](../design/cost.md) §3).

- **External-plain pointer (`0x02`).** An externalized plain value's body is the presence tag
  `0x02` then **`u32 first_page`** + **`u32 payload_len`** — a fixed **9-byte** in-record footprint
  regardless of the value's size. `payload_len` is the length of the value's **content payload**:
  the raw UTF-8 bytes (`text`), the raw bytes (`bytea`), or the decimal body
  (`flags|scale|ndigits|groups`, `decimal`). No inline length is stored with it.

- **Inline-compressed (`0x03`).** The tag, then **`u32 raw_len`** (the content payload's
  decompressed length) + **`u16 comp_len`** + that many bytes of the [lz4.md](lz4.md) block —
  `7 + comp_len` bytes in the record. `comp_len` fits `u16` because the complete inline
  form must fit a page payload, whose maximum is 65520 bytes. The reader decompresses to
  `raw_len` bytes and reconstructs the value by column type (exactly the external content payload).

- **External-compressed (`0x04`).** The tag, then **`u32 first_page`** + **`u32 stored_len`** +
  **`u32 raw_len`** — a fixed **13-byte** footprint. The overflow chain carries `stored_len` bytes
  of the **compressed** block (the chain page count follows the compressed size); the reader
  gathers them, decompresses to `raw_len`, and reconstructs by type.

- **Overflow page (`page_type = 4`).** The chain's stored bytes — the content payload (`0x02`) or
  the compressed block (`0x04`) — are split into **`C`-byte slabs** (`C = page_size − 16`), one per
  page, written in order. Each overflow page's header carries `item_count` = the bytes on **this**
  page and `next_page` = the continuation (`0` terminates). The reader follows `next_page` from
  `first_page`, gathering `payload_len`/`stored_len` bytes, then reconstructs the value by column
  type (decompressing first for `0x04`). Overflow pages are ordinary pages for allocation,
  copy-on-write commit, and reclamation (the free-list); the reachability walk collects a live
  record's chain so its pages are never reused while referenced.

- **Allocation order (golden-pinned).** In a from-scratch image a node's own page is allocated
  first, then each external value's chain is allocated in **(record, column) order** — records in
  ascending key order, and within a record its columns in declaration order: the writer visits
  values in (record, column) order to encode them (allocating chains as it goes), then assembles
  the leaf payload column-major. Only **leaves** allocate chains in v24 — an interior node carries
  no values, so no overflow page ever hangs off an interior separator. This fixes the byte layout
  the goldens pin (`overflow_table.jed`).

- **Kept chains (incremental commit).** A record rewritten by an incremental commit keeps each
  unchanged external value's chain: it stores the same pointer and allocates nothing for it, so in
  a dirty leaf only the values written fresh allocate chains, still in (record, column) order
  ([../design/large-values.md](../design/large-values.md) §15). A chain stays referenced by exactly
  one record of a snapshot; two snapshots may share it, which reclamation already allows (it unions
  over live records). A from-scratch image copies a kept chain's stored bytes into fresh pages.
  Nothing a reader decodes changes.

A record that still exceeds `RECORD_MAX` after both passes keeps the resulting dispositions.
Its complete one-record leaf and every node formed by insertion must fit `C` under the
pinned split rules. Failure of those actual-fit checks is write-side
`feature_not_supported` (`0A000`) before storage work.

## Allocation & incremental commit

A commit materializes the writer's new committed `Snapshot` (transactions.md §2) by writing
only its **dirty** pages, then publishing the new root. Atomicity uses validated COW
([../design/validated-cow.md](../design/validated-cow.md)), without assuming persistence order:

1. **Allocate** a page index to each dirty page. A page is **dirty** iff it was newly built by
   this transaction's copy-on-write — i.e. it has no on-disk page id yet. Clean nodes (shared
   with the prior committed tree via structural sharing) **keep their existing page** and are
   **not rewritten** — that is the incremental win. Allocation draws from the **free-list**
   first — the **lowest** free page index, deterministically, so the bytes stay cross-core
   identical — and **extends the file** (a fresh index at `page_count`, bumping it) only when
   the free-list is exhausted. A page leaves the free-list **only** by being allocated here, so
   it is immediately part of the new committed version and never of any older one (see
   *Reclamation* below).
2. **Write** the dirty body pages in this **deterministic order**, so the bytes are
   cross-core identical:
   - For each table in **name byte order**, the dirty nodes of its B-tree in
     **post-order** (a node's children before the node — so a parent's child pointers
     reference already-allocated pages), left to right; **then each of its index trees**
     (v5), in the catalog's index order (name byte order ascending), post-order each.
   - Then the **catalog tree**: the commit edits it (*Catalog*, *Commit* — the table state entries
     carry the roots just allocated), then writes its dirty nodes in post-order, like any tree's. A
     commit that leaves it without a dirty node writes none of it.
   - Then the **free-list pages**, allocated from safe remaining free pages before high-water;
     prospective manifest page ids are reserved first by the monotone planner described above.
3. Write **manifest overflow pages**, if the dirty body/free-list identities exceed inline capacity.
4. **Write the meta** to the slot not holding the newest durable meta (`txid & 1` under
   `synchronous = on`; *Slot alternation* above), with new root/high-water/free-list and inline manifest.
5. **`sync()`** — body, manifest, and meta are durable; publish the in-process snapshot. Under
   `synchronous = off` the snapshot is published without this barrier and a later flush executes it
   for the whole batch ([../design/validated-cow.md](../design/validated-cow.md) §4).

Recovery validates the candidate meta, complete manifest, and expected contents of every
new body page. Incomplete/torn/stale dependencies select the preceding valid candidate, whose
pages remain protected by the free-list invariant. The highest valid candidate may have survived
without acknowledgment. Corruption of a latest dependency after acknowledgment is indistinguishable
from incomplete persistence and may likewise select the preceding snapshot. Inherited body pages
retain their ordinary CRC-on-read protection. Fault-device tests must vary persistence order and
tear page writes; a write-through-only test is insufficient (storage.md §7).

### Deferral (v53)

The commit decides, **before allocation**, which interiors keep their page. Let `E0` be the remap list
of the generation being committed against.

1. **The migration page `M`**: the top page of the file (`page_count − 1`) when it is not on the
   committed free list and some lower page is, else 0 (`page_count < 3`: 0).
2. **Retention.** A dirty interior keeps its page iff it **replaces a persisted page one for one**, its
   **separators are still that page's** (so its slot count and every slot index are that page's), and
   that page is not `M`. "Replaces one for one" and "separators still that page's" are tracked through
   the mutation, not compared: a copy of a node inherits the page it replaces and whether its
   separators are unchanged; any edit of its separators (a split absorbed, a leaf evened with a
   sibling, a merge or an empty subtree removed below it) clears the second; the products of a split or
   merge replace no page. Every core implements the same rule at the same mutation steps.
3. **The entry set `E`**: `E0`, minus every entry whose `parent` the commit **retires**, plus
   `(P, i) → C` for every retained interior at page `P` whose slot-`i` child this commit writes at a
   page `C` other than the one that slot resolved to. An add overwrites an existing `(P, i)`. A parent
   is retired when the commit's orphan walk reaches it and does not retain it: the walk over the
   previous snapshot's B-tree nodes that the new snapshot does not share, which the live page count
   already makes (*Live page count*). Written fresh, merged away and dropped with its table all orphan
   a parent; its entries die in the same commit, so a reused page is never read through a surviving
   entry and no page is held off the free list.
4. **The fold test**: if `|E| > cap`, the commit **folds**: every stale interior -- one whose page keys
   an entry of `E0` -- and every ancestor of one is written fresh, nothing is retained, and the meta's
   remap list is empty.

A retained interior is not written; its page is still live, is not an orphan of this commit, and is
counted back by the live page count.

**The catalog tree (v56)** is planned in a second pass, because its edits hold the roots that
allocation assigns. Steps 1–4 run over the table and index trees only. The catalog tree is not yet
edited, so it has no dirty node there; the entries of `E0` that its interiors key stay in `E` and
are counted in the fold test; and a fold writes the catalog tree's stale interiors fresh as it does
any tree's. Then, once the other trees are allocated and the catalog tree is edited (*Catalog*,
*Commit* steps 1–2):

5. **The catalog node at `M`.** Let `a` be the page the allocator would assign next: the lowest free
   page this commit may still reuse, or the high-water when there is none. If `M ≠ 0`, `M` is the
   page of a node of the catalog tree that is not dirty, and `a < M`, that node is written fresh
   with its content unchanged; an interior written this way is not retained. `M` is chosen against
   the committed free list, which a commit may be barred from reusing (*The watermark*, or a relaxed
   batch's allowance), and without `a < M` the node would land at the top of the file again. This
   is the one case where a commit writes a node none of its changes reached. Through v55 a kept
   catalog chain was likewise rewritten when its root was `M`. An overflow page is never moved.
6. **Retention and entries**, for the catalog tree's dirty interiors, by the rules of steps 2 and 3:
   a retained catalog interior adds an entry for each child the commit moves under it, and the
   entries of a catalog parent the commit retires leave `E`. A commit that folded in step 4 retains
   nothing here either.
7. **The catalog's fallback**: if `|E| > cap` after step 6, the catalog tree retains nothing in this
   commit. Each of its dirty interiors is written fresh and the entries it keyed leave `E`; the
   other trees keep their plan and the commit does not fold. `E` was within `cap` before step 6 and
   the fallback only removes entries, so it is within `cap` after.

Like steps 1–4, these are functions of the committed state and the commit's changes, identical in
every core. The catalog-keep rule of v53 is gone, and with it the writer's memory of the committed
chain: a process that loads a generation (open, a page client's reload, an owner adopting a client's
commit) no longer rewrites the catalog on its next commit, because the committed entries are
whatever the tree holds.

### Free-list page (`page_type = 7`, v25)

A free-list page is an ordinary body page — the 16-byte header (`page_type = 7`,
`item_count = N` entries, `next_page` = the next chunk or `0`, per-page `crc32`) — whose payload
is `N` big-endian `u32` free page indices, zero-filled to `page_size` (so the CRC is a pure
function of content). The whole free-list is emitted in **ascending index order**, split into
chunks of `entries_per_page = (page_size − 16) / 4`, one page per chunk, linked head-to-tail by
`next_page`; `free_list_head` (meta offset 28) points at the first chunk. An empty free-list is
`free_list_head = 0` and **no** `page_type 7` page.

### Reclamation (the free-list, v25 — persisted; each commit lists its orphans)

Every commit copy-on-writes a path of pages, **orphaning** the pages the old root referenced but
the new one no longer does. The persisted free-list holds them; through v24 it was rebuilt at every
open, and through format v52's first binaries a file commit left its orphans unlisted until a
periodic rebuild. The list's bytes are unchanged; what a commit puts on it is the rule below.

- **Persisted free-list (v25).** The allocator (step 1) draws dirty pages from the
  free-list (lowest index first) before extending the file, exactly as before; at commit the
  free entries that were **not** consumed are written to `page_type 7` pages and their head
  recorded at meta offset 28 (*Allocation & incremental commit* above). **On open** the free-list
  is read directly from that chain — no reachability walk (through v24 it was
  `[2, page_count)` minus the reachable set, which forced open to touch every leaf). A page leaves
  the list **only** by being allocated, which makes it live in the new committed version, so **a
  free-list page is never reachable from the committed snapshot nor from the immediately-prior
  (fallback) snapshot**, and overwriting it is torn-write-safe (a crash mid-commit falls back to a
  snapshot that does not reference it — *Allocation & incremental commit* above). The **current
  committed** free-list pages *are* reachable from the committed snapshot (via offset 28), so they
  are excluded from the list they carry and never handed back for reuse until the next commit
  orphans them.

- **Each file commit lists its orphans (incremental reclamation).** Commit `N`'s **orphan set** is
  every page reachable from `N−1`'s meta that `N`'s meta does not reach: the B-tree nodes outside the
  subtrees `N` shares with `N−1` and the overflow chains of the orphaned leaves (the same walk that
  maintains `live_pages`, now listing ids; a chain is followed page by page; the catalog tree is one
  of these B-trees, v56), its GiST pages outside retained subtrees, its free-list chain pages, and its
  manifest-overflow pages (validated-cow.md §2). **Commit `N` lists its orphan set in its own
  persisted free list — merged in ascending order with the entries it did not consume — and does not
  reuse any of it.** Every orphan is reachable from `N`'s fallback meta (`N−1`), so it joins the
  list `N` persists but not the *safe* pages `N` draws its tree, catalog, free-list, and manifest
  pages from; from `N+1` on it is an ordinary free page, subject to the watermark below and, under
  `synchronous = off`, to the batch rule (validated-cow.md §4, which also defines the **held** pages:
  orphans written inside the pending batch, listed by the first commit planned with nothing
  pending). Because the orphans are persisted with the commit that created them, a close or a crash
  leaks none of them. For GiST, reuse the root of an untouched tree. For an edited tree,
  keep clean child references and compare each copied node to its original page
  on the same pager. Equal kind, count and encoded entries, including every child
  reference and tag, permit reuse. Allocate the remaining nodes in post-order
  ([gist.md §4.1](../design/gist.md)). Full-image writers allocate every node
  while preserving the tree shape. Editing changes neither the page types nor the
  encoding of a node. The writer gets GiST orphan ids by walking replaced paths
  in the previous snapshot. It retains the manifest chain ids from
  the last commit or reads them at open. See
  [incremental-reclaim.md](../design/incremental-reclaim.md).

- **The backstop rebuild.** The writer can still rebuild the free list as `[2, page_count)` minus
  the pages reachable from the committed root (the catalog tree, every table/index node, live
  overflow chains, **and** the current free-list pages) — a walk of the whole reachable database.
  With every commit listing its orphans it runs only to recover **leaks**: dead pages no list holds
  (held pages lost at a close or crash, a one-entry list kept only in memory, a page client's commit,
  which plans against its owner's list and lists nothing, or a file written by an older binary).
  Their count is exact in the committed state:

      leaked = page_count − first_body_page − |free list| − live_pages
               − free-list chain pages − manifest-overflow pages − held pages

  A commit rebuilds, when it may (no older reader, owner only), when `leaked > compact_min_pages`
  and `leaked × leak_den > live_pages` (`[reclamation]` in `spec/cost/schedule.toml`), measured
  before the commit. The first commit of a handle whose reclamation state is unknown (the
  `liveAtCompaction = 0` sentinel of a fresh file or a page-service handoff) also rebuilds. The
  file therefore holds its live pages, the pages the last commit wrote, and what readers and batches
  legitimately hold back — not up to twice its live size, as the v25 periodic rule
  (`compact_growth × L`) allowed.

- **In-memory stores follow the same rule with an in-memory list.** A pure in-memory database or
  attachment and a session temp domain (no meta, never reopened) write no `page_type 7` page and no
  manifest page, so a commit's orphan set is its B-tree, overflow and GiST orphans alone. The commit
  lists them on the store's in-memory free list and does not reuse any of them: they are pages of the
  still-committed root until the new root is adopted. Nothing is held, nothing leaks, and no rebuild
  runs, so after every commit each body page below the high-water is live or listed
  ([incremental-reclaim.md §10](../design/incremental-reclaim.md#10-in-memory-stores)). Through
  format v95's first binaries these stores rebuilt their list periodically instead, once the pages
  off it passed `compact_growth × L` (the live count at the last rebuild), and held up to twice
  their live pages. A store loaded from an image that carried leaks keeps the backstop above.

**The watermark (transactions.md §8).** A page reachable at a live reader's pinned version must not be
recycled, so **reuse** of the free-list is gated on the reader-liveness watermark. Each storage tracks
`free_gen_txid` — the version the base free-list is "as of" (the last rebuild's `txid`, or the
committed version at open); every page in it is dead at that version. Each later commit's listed
orphans form a **generation** tagged with that commit's `txid`, kept in memory only (file and
in-memory stores alike; a temp domain or an in-memory attachment, whose versions are not the
handle's, merges all of its generations or none, transactions.md §8). Before planning,
every generation whose `txid ≤ oldest_live_txid` merges into the base (`free_gen_txid` rises to the
largest merged `txid`), and a commit reuses only the base, and only when
`oldest_live_txid ≥ free_gen_txid`; otherwise it allocates from the high-water and the list waits
(still persisted). At open every listed page is dead at the committed version and no reader exists,
so the whole list is one generation again. The gate covers **both** the data-page allocator **and**
the free-list **chain** pages (which overwrite in place — torn-write-safe at the fallback snapshot,
but not reader-safe). On an otherwise-idle single writer `oldest_live_txid == committed.txid`, so
every generation merges and the gate always passes: the gate only *defers* reuse under an
older-pinning reader, never changes *which* pages a commit picks. Paired with **atomic pin
registration** (a reader loads the committed root and registers its pin under one lock, and publish
takes the same lock) so the watermark can never miss a reader mid-registration.

### Trailing truncation

A file commit also lowers the high-water when the top of the file is free (the SQLite
`incremental_vacuum` / PostgreSQL plain-`VACUUM` flavor, without a rewrite). After step 1 has
allocated the commit's tree, GiST, and catalog pages, let `H` be the high-water and `S` the
**safe** free pages that remain: the persisted free-list entries the commit did not consume, all
dead at the fallback snapshot. The **trailing run** is the largest `[k, H)` with every page in `S`.
When it is non-empty, the commit plans its free-list and manifest pages (validated-cow.md §2) with
`[k, H)` removed from both the candidate list and `S`, and with the high-water starting at `k`; a
page it then draws from the high-water lands back in `[k, H)`, which is safe, or beyond `H`. The
meta records the resulting high-water, at most `H`, and those pages are no longer free, live, or
written: they are past `page_count`. The run is empty, and the commit unchanged, when:

- reuse is gated off (`oldest_live_txid < free_gen_txid`, *The watermark* above): `S` is then empty,
  because a page dead at the free-list's generation may still be reachable from a live reader's
  version; a page of an unmerged generation is never in `S` either;
- the commit is a page client's planned `CommitDelta`: only the owner lowers the high-water
  ([../design/page-service.md](../design/page-service.md) §6), and an owner rejects a delta whose
  page count shrinks;
- the store is in memory or a session-local temp domain (no file to shorten; `storage_bytes` of an
  in-memory database is its high-water and stays as it was).
- the commit begins inside a relaxed batch: under `synchronous = off` a commit whose pending set is
  non-empty ([../design/validated-cow.md](../design/validated-cow.md) §4) never lowers the
  high-water. Only a commit that begins with nothing pending — the first of a batch, which plans
  against a durable floor exactly as a `synchronous = on` commit does — truncates, and its `S` is the
  floor's own free list, so a truncated page is free at the floor and on no pending page. Later
  commits of the batch draw from the lowered high-water, which hands out only those pages.

Only pages of `S` are truncated, never this commit's own orphans (still reachable from the
fallback), so the top pages a commit orphans (or a rebuild finds dead) are truncated by the **next**
commit, once they are on the persisted list and safe. Every truncated page is dead at the new and the fallback
snapshot and listed in no manifest, so recovery (either slot) never reads it, and a later commit
that grows the file again writes each page before anything references it. The rule is a pure
function of the committed state, identical in every core.

After the commit's final `sync()`, the file is shortened. The host keeps one growth step of
preallocation ([../design/pager.md](../design/pager.md) §7): with `P` the new high-water and
`step(P) = clamp(P, floor, cap)` the step `reserve` would add growing from `P`, a file longer than
`P + step(P)` pages is cut to exactly that by `set_size`, only on a commit that lowered the
high-water. The shrink must follow the barrier: open skips a meta slot whose `page_count` exceeds
the file's length, so the shortened file can retire the fallback slot, and only a durable new
generation may replace it. A crash before the shrink leaves only unreferenced slack.
A failed shrink leaves the file longer and is not an error: the commit is already durable. A file's
bytes past `page_count` (zeros, or stale pages the shrink kept) are never read.

Under `synchronous = off` the shrink waits for the barrier that makes the lowering generation
durable ([../design/validated-cow.md](../design/validated-cow.md) §4). A relaxed commit that lowers
the high-water records it and returns without a barrier, so the file keeps its length while the
batch is pending: the floor, the one generation a crash is sure to recover, may still need pages at
or above the new `page_count`, and cutting them would leave no usable meta slot. The next flush that
covers the newest generation — the batch cap's flush, `close`, detaching the attachment, an
ownership release — shortens the file to `P + step(P)`, with `P` the newest generation's high-water
(the batch's later commits may have grown it again, and under the page service that includes a page
client's commit the owner published since: its high-water, never lower than the owner's, is the
target, so the shrink never cuts pages a client commit grew the file by). The page service's flush before granting a
client's `begin_write` shrinks nothing, in every core: in the Node core it runs on the service
worker, outside the engine's pager. The shrink then waits for the owner's next barrier that covers a
commit of its own; a client's commit never shrinks the file. A crash, a failed flush, or compaction
drops a shrink still waiting, leaving only unreferenced slack.

**From-scratch image (`to_image`).** A clean, garbage-free image of a snapshot — used by
`create`'s initial write, by host compaction (written at the compacted snapshot's `txid + 1`,
[../design/api.md](../design/api.md) §2.6), and by the **golden tests / Ruby reference** — is the special case
where *every* node is dirty: allocate and write the whole tree (post-order per table, in
name order; each table's tree then its index trees in catalog order) starting at page 2,
then the catalog tree, built fresh from the catalog's entries (*Catalog*, *A from-scratch image*)
and written post-order, then both meta slots at `txid = 1`. Its free-list is **empty**, so
`free_list_head = 0` and it writes no `page_type 7` page (v25) — a golden's only v25 change is
its version byte + meta CRC. This is what the fixtures pin. (An incrementally-committed file
additionally contains a persisted free-list and leaked pages from intermediate commits; its
round-trip correctness — including the free-list chain bytes — is verified by per-core tests,
not by a static golden, because it depends on the commit history.)

## Edge cases

- **Empty database** (no tables): one catalog leaf (`page_type 2`, `item_count = 1`) holding the
  database entry; `root_page = 2`, `page_count = 3` (two meta slots + that leaf).
- **Empty table** (no rows): its state entry has `root_data_page = 0`, `row_count = 0` and every
  `index_root_page = 0`; no node pages.
- **Single-row table**: `row_count = 1`; one leaf node, `N = 1`.

## Fixtures

[fixtures/](fixtures/) holds byte-exact goldens at `page_size = 256` (the `encrypted_*` goldens at
1024 — [encrypted.md](encrypted.md)), generated and checked by
the independent Ruby reference in [verify.rb](verify.rb) (run via `mise run verify`). Each fixture
is the **from-scratch image** of its logical content (built by inserting the rows in the
listed order, then serialized clean). Fixtures sized to force a **multi-level tree** exercise
the interior-node format and the split contract.

| fixture | exercises |
|---|---|
| `empty_db.jed` | zero tables; the catalog tree is one leaf at page 2 holding the database entry (key `00`, empty body); `root_page = 2` |
| `overflow_table.jed` | large **incompressible** `text` + `bytea` values that **spill out-of-line plain** (v3) — `page_type 4` overflow chains (3-page + 2-page), the `0x02` external pointer (compression attempted, rejected by *store-smaller*), and an inline+external+NULL mix in one leaf ([../design/large-values.md](../design/large-values.md) §12) |
| `compressed_table.jed` | large **compressible** values (v3, Slice B) — a `0x03` inline-compressed text (a long run that compresses back under `RECORD_MAX`), a `0x04` external-compressed text (compressed block still over the cap → a chain holding **compressed** bytes), an inline-compressed bytea, and an inline-plain + NULL mix ([../design/large-values.md](../design/large-values.md) §13, [lz4.md](lz4.md)) |
| `one_table_empty.jed` | one table, zero rows (`root_data_page = 0`) |
| `row_count_table.jed` | **the row count in isolation** (v28; in the table state entry since v56) — a three-row PK table with `root_data_page != 0` and `row_count = 3`; `one_table_empty.jed` supplies the paired zero/zero encoding |
| `pk_table.jed` | a 20-row int PK table in **one leaf** (since v52; through v51 the same rows forced an interior root over two leaves — `compact_leaf_table.jed` and `tall_tree.jed` now carry the interior-node + copy-up split proof): a fixed-key leaf with its key column elided, a shared key prefix, and a base-plus-offsets `i16` region; includes a NULL value in a row (exercising the fixed-width region's null bitmap + zero-filled slot) |
| `max_sep_table.jed` | **degenerate interior fan-out** ([../design/bplus-reshape.md §4.2](../design/bplus-reshape.md)) — a secondary index over near-`RECORD_MAX(0)` text keys, sized so two separators + pointers overflow `C` and the pinned `N = 2 → m = 1` interior split produces a legal **`N = 0` interior node**; pins the minimum-fanout invariant and the degenerate split shape |
| `text_table.jed` | a text column — the value codec's text branch; empty string, embedded quote, multi-byte + astral chars, a NULL (single leaf) |
| `temporal_typmod_table.jed` | the v43 temporal typmod slot: `timestamp(3)` / `timestamptz(0)` / `interval day to second(2)` columns (table `t`), `interval year` / `interval(4)` columns (table `u`), and a composite type with `timestamp(1)` / `interval minute` fields used by a column (table `v`); stored values already rounded/cut, beside an all-NULL row |
| `array_typmod_table.jed` | **v59** array element typmods: table `t` with `decimal(5,2)[]` (a multidimensional value and a NULL element), `varchar(3)[]`, `timestamp(2)[]`, `timestamptz(0)[]`, `interval day to second(1)[]` and unconstrained `decimal[]` / `text[]` columns — each element descriptor followed by its typmod bytes, the unconstrained ones by their "none" values; a composite type `c` whose `xs decimal(4,1)[]` field carries the typmod in its field element descriptor, used by table `u`; a domain `dn` over `decimal(3,1)` used as a `dn[]` column (no typmod stored on the column) and a domain `da` over `varchar(2)[]` (the typmod in the domain's base descriptor), used by table `w`; stored values already coerced, beside an all-NULL row |
| `varchar_table.jed` | a `varchar(n)` column — the text column's `varchar(n)` typmod (v22; from v74 the typmod `5` of its type reference) (a bounded `varchar(5)` beside an unbounded `text` column, in one catalog); stored values are within-limit text |
| `bool_table.jed` | a boolean column — the `bool-byte` value branch (single leaf; its region is kind 7 since v72) |
| `bool_pk_table.jed` | a **boolean PRIMARY KEY** (the second non-integer stored key — the `bool-byte` key, `00`/`01`, no presence tag) + a nullable boolean column; rows in key order (false then true) |
| `bool_bits_table.jed` | **v72** region kind 7 (bits) over several leaves under an interior root: 300 rows of `t (id i32 PRIMARY KEY, a boolean, b boolean, f flag)` — `flag` a `bool`-class host type — with NULLs in `b` (every ninth of the first 150 rows) and `f` (every fourth); the leaf split points reflect the `N − ceil(N/8)` saving per column |
| `decimal_table.jed` | an unconstrained `decimal` column — the variable-width decimal branch — beside a `numeric(10,2)` column, whose values are 8-byte fixed-width slots (v51); positive/negative/zero/multi-group/NULL |
| `statistics_decimal_table.jed` | **statistics over a fixed-width `numeric(p,s)` column** (v51) — a `numeric(6,2)` column analyzed: its leaf values are 4-byte slots, while its MCV values in the statistics entries use the self-describing decimal codec |
| `decimal_fixed_table.jed` | **fixed-width stored `numeric(p,s)`** (v51) — a `numeric(4,2)` (2-byte slot), `numeric(9,0)` (4-byte), `numeric(18,6)` (8-byte) and — since v61 — `numeric(19,2)` (16-byte) column; each column's largest and smallest value, zero, a NULL (bitmap bit + zero-filled slot), and enough rows for a two-leaf tree |
| `decimal_wide_table.jed` | **v61 wide and signed-scale `numeric(p,s)`** — table `t` with a `numeric(38,0)` and a `numeric(38,10)` column (16-byte slots, each at ±(10^38 − 1) and its smallest steps), a `numeric(25,-3)` (16-byte, negative scale), a `numeric(3,-2)` (2-byte, negative scale), a `numeric(2,5)` (2-byte, scale above the precision), and a `numeric(39,2)` column (the variable-width codec), with zero and NULL rows; a composite type `c` with a `numeric(4,-1)` field and a `numeric(3,-2)[]` field, used by table `u`; and a domain `dw` over `numeric(20,-1)` used as a column of `u` — each negative scale stored as its two's-complement `i16` |
| `compact_leaf_table.jed` | **the compact leaf** (v52) — table `t(tenant i32, id i64, status text, amount numeric(10,2), ts timestamp, tags i32[], note text, PRIMARY KEY (tenant, id))` with an index on `status`, 60 rows inserted in key order (`tenant = 7`, `id = 1000 + i`, `status` cycling `open`/`closed`/`void`, `amount = (100 + i).(i as two digits)`, `ts = 2024-01-01 00:00:00 + i minutes`, `tags` NULL when `i mod 10 = 0`, `'{}'` when `1`, else `ARRAY[i mod 5, i mod 7]`, `note = 'n'` when `i mod 20 = 3` else NULL): a fixed-key tree (`leaf flags` `03`, key length 12, an 11-byte prefix, 10 bytes in the leaf that spans ids 1023–1024), both key columns elided, dictionary regions (`status`, and `note` with its NULL entry), base-plus-offsets regions over a `numeric` slot and a timestamp, and packed integer arrays with NULLs and empty arrays; `t_status_idx` is filled in row order, so its leaves split by the balanced rule with each half measured under its own prefix; then table `u(name text PRIMARY KEY, n i16, flag boolean, z i32)` with 30 rows `('user/alpha/NN', 5, NULL, NULL)`, `NN = 00 … 29`: variable-length keys with a shared prefix and a key directory, a plain variable region (`name`, distinct values), an offset width of 0 over equal values, and all-NULL columns (`z` is base-plus-offsets with base 0; `flag` is plain) |
| `multiway_split.jed` | **the multi-way leaf split** (v52, *Fan-out*) — a tree shaped by single-row edits, one statement each, in this order, at **page size 512** (since v54: an edited leaf must hold 32 values stored whole beside enough rows). Table `a(id i32 PRIMARY KEY, v i64, x i64)` (`T = 4000000000000`): `INSERT (i, 7, 7)` for `i = 1 … 600` except 160, ascending, except that rows 2–17 have `v = T`, rows 90–105 `x = T`, rows 115–130 `v = −T` and rows 175–190 `x = −T` (leaves `1–110`, `111–221`, `222–425`, `426–600`; each group is its leaf's **kind 6** exceptions in that column, and every other value stores no offset); `UPDATE a SET v = 2T, x = 2T WHERE id = 60` — a **replace** in the middle of the first leaf: any half holding row 60 holds 17 distant values in `v` (with rows 2–17) or in `x` (with rows 90–105), more than kind 6 keeps, so every row of it takes an 8-byte slot in that column, no two-way split fits, and the leaf becomes `1–59 \| 60–104 \| 105–110`; `INSERT INTO a VALUES (160, −2T, −2T)` — the same on the **insert** path, `111–221` becoming `111–159 \| 160–192 \| 193–221`. (Through v53 one distant value did this alone.) Table `b(k text PRIMARY KEY, n i32)`: `INSERT ('customer/acct/NNN', 1)` for `NNN = 000 … 305`, ascending (eighteen leaves of seventeen rows); then `('a', 2)` (the first leaf loses its 15-byte key prefix and splits two-way by the balanced arm, `a,000–008 \| 009–016`), `('z', 3)` (right edge of the full last leaf: `289–305 \| z`, and the root interior splits, growing the tree to height 3), `('customer/b', 5)` (the end of leaf `289–305`, whose prefix would fall from 14 bytes to 9: it is evened out with the one-row `z` leaf, `289–301 \| 302–305, customer/b, z`), `('customer/a', 4)` (into the first leaf, no split). A key that shortens a leaf's prefix arrives only at an end of the leaf, so those splits are two-way; the reference asserts each edit's split arity |
| `bytea_table.jed` | a bytea column — the bytea branch; empty value, embedded `0x00`, a high byte, a NULL |
| `uuid_table.jed` | a **uuid PRIMARY KEY** (the first non-integer stored key — the §8 cross-core key-path proof) + a nullable uuid column |
| `default_table.jed` | columns with a **constant** `DEFAULT` — the `has_default` flag (bit2) + default value codec written after the typmod |
| `generated_virtual_table.jed` | **v62** virtual generated columns — `flags` bit0 `generated_virtual` with bit7 and bit3: a scalar `i32` (after the typmod), a `NOT NULL` `decimal(6,1)` (after its typmod), an `i32[]` and an `i32range` (after the element descriptor), beside a stored `i32`; two rows, each storing NULL in every virtual slot |
| `generated_table.jed` | **v55** stored generated columns — `flags` bit7 `is_generated` with bit3 and the generation text in the expr-text slot: a scalar `i32` column (after the typmod), a `NOT NULL` `text` column (after the varchar length), an `i32[]` column and an `i32range` column (after the element descriptor). Empty table — computation is covered by the conformance corpus |
| `default_expr_table.jed` | columns with an **expression** `DEFAULT` (v8) — the `default_is_expr` flag (bit3) + the expr-text after the typmod: a `uuid DEFAULT uuidv7()`, an `i32 DEFAULT 1 + 1`, beside a plain no-default column and a constant-default column (bit2) in the same catalog (empty table — the row eval is covered by the conformance corpus) |
| `timestamp_table.jed` | a timestamp column — the 8-byte i64 branch; epoch, pre-1970, BC-era, `±infinity`, NULL |
| `timestamptz_table.jed` | a timestamptz column — the same 8-byte branch as `timestamp` |
| `time_table.jed` | **v66** `time` — table `t(k time PRIMARY KEY, a time(3), tags time(2)[])` with midnight, `24:00:00` (the largest value, in the key and a typmod column), a fractional key, a NULL and an empty array; table `v(id, s span)` over the composite `span(starts time(0), ends time)` |
| `type_directory_table.jed` | **v74** the type directory — table `t` with an `i32` key, `varchar(8)`, `numeric(10,2)`, `interval day to second(2)`, `timestamp(3)`, `timestamptz`, `varchar(4)[]`, `tsrange` (its element sharing `timestamp`'s entry), a composite `tdpair (q numeric(6,2), h tag(2))`, a domain `tdcode` over `char(3)`, the layouts extension's `tag(3)` and `scaled` (page size 1024): one directory of preloaded and host entries, `tag`'s with two class-rule pairs (`tag(2)` → `bytes(2)`, `tag(3)` → `bytes(3)`), every kind of reference into it, and a NULL row |
| `interval_table.jed` | an interval column — the fixed 16-byte branch (i32 months ‖ i32 days ‖ i64 micros, big-endian); a positive multi-field value, a negative value, the zero interval, a months-only/`'1 mon'` value (vs a `'30 days'` value that is span-equal but byte-distinct), and a NULL (single leaf) |
| `nopk_table.jed` | a no-PK table — the stored synthetic `i64` rowid key |
| `composite_pk_table.jed` | a **composite PRIMARY KEY** (`i32` ‖ `i16`) — the concatenated key encoding (encoding.md §2.3) + the v5 `pk_ordinal` list; negative first component and tie-breaking second |
| `index_table.jed` | **secondary indexes** (v5) — a table whose PK list order differs from declaration order (`PRIMARY KEY (b, a)` — the lifted narrowing), one single-column index over a **nullable** column holding a NULL (the encoding.md §2.2 presence tag in stored index order, NULL last) and one auto-named two-column index; empty-payload index records |
| `unique_table.jed` | **unique indexes** (v6) — the per-index `index_flags` byte: a `UNIQUE` constraint's auto-named `t_v_key` (over a nullable column holding two NULLs — *NULLS DISTINCT* stored side by side), a named two-column constraint, a `CREATE UNIQUE INDEX`, and one plain index (`index_flags` 0) in the same catalog |
| `timezone_index_table.jed` | v32 timezone dependency pins: two named-zone expression keys (including an alias), a partial predicate, and the exact UTF-8 sorted dependency list |
| `partial_index_table.jed` | **partial-index predicates** (v27) — the `index_flags` bit1 + the predicate canonical text after `index_root_page`: a plain partial index `t_amt_idx` (`WHERE status = 'active'`) beside a `UNIQUE` partial index `t_uact` (`WHERE status = 'active'`) and a non-partial index `t_status_idx` (bit1 clear, byte-identical to v26) in one catalog; the table is empty, so all three trees are empty (root 0) and the fixture isolates the v27 catalog change ([../design/indexes.md §9](../design/indexes.md)) |
| `ordered_index_table.jed` | **Ordered index keys** (v46, [../design/indexes.md §11](../design/indexes.md)) — `index_flags` bit4 + the per-element option bytes: a `DESC` text index (present `FF` ‖ the inverted terminated body, NULL `FE`), an `ASC NULLS FIRST` i32 index (NULL `00`, present `01`), a unique `(d DESC NULLS LAST, n)` mixing an ordered decimal element with a default one, and a plain index without options ([../design/encoding.md §2.16](../design/encoding.md)) |
| `gin_gap_table.jed` | **GIN gap runs and separators** (v93) — 128 eight-byte keys share term 0, alongside 31 shorter lists on 256-byte pages. The index spans multiple leaves and copies the term and maximum into its interior. |
| `gin_array_table.jed` | **GIN inverted index** (v13) — the per-index `index_kind` byte: a `USING gin` index over an `i32[]` column (rows with multi-element, duplicate-element, empty, and NULL arrays — exercising term dedup and the zero-entry cases; entries are `encode(elem) ‖ storage-key`, empty payload — [../design/gin.md §4](../design/gin.md)) beside one ordinary ordered index (`index_kind = 0`) in the same catalog |
| `gin_uuid_table.jed` | **GIN over a non-integer element type** (no version bump — `uuid` is a fixed-width key encoding already on disk) — a `USING gin` index over a `uuid[]` column: each GIN term is the element's 16-byte `uuid-raw16` key encoding, so entries are `encode_uuid(elem) ‖ storage-key` (empty payload — [../design/gin.md §3/§4](../design/gin.md)). Same row shape as `gin_array_table` (term dedup, empty/NULL arrays, a NULL element), pinning that a uuid-element GIN serializes byte-identically across cores |
| `gin_float_table.jed` | **GIN over float elements** (no version bump — the `float-order-preserving` key is already on disk) — `USING gin` indexes over an `f64[]` and an `f32[]` column: each term is the element's canonicalized 8-/4-byte float key ([../design/encoding.md §2.8](../design/encoding.md)), so `-0`/`+0` share one entry and every NaN is one entry (dedup over canonical bytes — [../design/gin.md §2/§4](../design/gin.md)), while the stored array values keep `-0`'s sign bit. Empty/NULL arrays and NULL/duplicate elements as in `gin_array_table` |
| `gin_interval_table.jed` | **GIN over interval elements** (no version bump — the `interval-span-i128` key is already on disk) — a `USING gin` index over an `interval[]` column: each term is the element's 16-byte span key ([../design/encoding.md §2.10](../design/encoding.md)), so the span-equal `1 mon` / `30 days` / `720:00:00` of one row are ONE entry (dedup over canonical bytes — [../design/gin.md §2/§4](../design/gin.md)), while the stored array values keep each interval's own months/days/micros fields. Empty/NULL arrays and NULL/duplicate elements as in `gin_array_table` |
| `gin_multi_table.jed` | **Multi-column GIN** (v47) — a `USING gin (nums, doc)` index over an `i32[]` and a `jsonb` column: every entry is `column_tag ‖ term ‖ storage-key` (tag `0` for `nums`, `1` for `doc` — [../design/gin.md §4.4](../design/gin.md)), so all `nums` entries sort before all `doc` entries; a duplicate element is one entry, and a NULL or empty value contributes no entry for its column only |
| `gin_jsonb_table.jed` | **GIN over a `jsonb` column** (no version bump — the opclass follows from the column type) — a `USING gin` index taking `jsonb_ops` ([../design/gin.md §2.1/§4.1](../design/gin.md)): a flag-byte + terminated-body term per object key and string array element (KEY, `0x01`) and per other scalar (`0x02` null, `0x03` boolean, `0x04` number by value — `1.5` and `1.50` one entry, `0x05` member string value), deduplicated per row; `{}` and a SQL NULL have no entry. The over-128-byte cut form cannot fit this page size and is pinned by [../encoding/gin_jsonb_terms.toml](../encoding/gin_jsonb_terms.toml) |
| `gin_text_table.jed` | **GIN over text elements** (no version bump — the text key is already on disk) — a `USING gin` index over a `text[]` column: each term is the element's `C` text key (`text-terminated-escape` over its UTF-8, [../design/encoding.md §2.4](../design/encoding.md); [../design/gin.md §4.2](../design/gin.md)), never a collation sort key; a duplicate element is one entry, the empty string is a term, NULL elements and empty/NULL arrays have none. The over-128-byte cut form cannot fit this page size and is pinned cross-core by `query/gin_text_elements.test` costs |
| `gin_decimal_bytea_table.jed` | **GIN over decimal and bytea elements** (no version bump — both keys are already on disk) — `USING gin` indexes over a `decimal[]` and a `bytea[]` column: a decimal term is the element's value-based `decimal-order-preserving` key ([../design/encoding.md §2.5](../design/encoding.md)), so `1.5` and `1.50` of one row are ONE entry while the stored values keep their scales, and `0.00` is the zero term `04`; a bytea term is its `bytea-terminated-escape` key ([../design/encoding.md §2.6](../design/encoding.md)) — an embedded `0x00` escaped, the empty value a term, a duplicate one entry ([../design/gin.md §4.3](../design/gin.md)). NULL elements and empty/NULL arrays have none. The over-128-byte cut forms cannot fit this page size and are pinned cross-core by the `query/gin_decimal_elements.test` and `query/gin_bytea_elements.test` costs |
| `statistics_terms_table.jed` | **GIN term statistics** (v42) — a table with an `i32[]` column and a `jsonb` column analyzed after small inserts: each summary carries bit2 and its term facts; the array's complete list (`untracked_term_rows = 0`) holds a term shared by two rows ahead of single-row terms, and the `jsonb` list holds key and value terms ([../design/statistics.md §4.5](../design/statistics.md)). An `i32` column beside them has no term facts |
| `gist_expression_table.jed` | **Functional GiST** (v90, 256-byte pages) on `((hi - lo), id, i32range(lo, hi)) WHERE id > 1`. Only the two expression keys have type descriptors. |
| `unparsable_gist_expression.jed` | An unparseable GiST expression with an `inet` result, a matching `inet_ops` dependency and populated leaf. An image rewrite preserves all three. |
| `malformed_gist_expression_*.jed` | Unsupported result type, missing or mismatched host opclass dependency, unique GiST, GIN expression or reserved index kind. Each fails at open with `XX001`. |
| `malformed_binding_*.jed` | Each corrupts one field of the `sum_ok` check dependency (origin, SQL signature, role count, order, uniqueness or operator spelling). Open rejects each with `XX001`. |
| `exclude_followon_table.jed` | **Exclusion follow-ons** (v45) — an `EXCLUDE USING btree (a WITH =, c WITH =)` whose backing index `t_a_c_excl` is an ordered, non-unique two-column index (every row has an entry, NULL slots included) beside a partial `EXCLUDE USING gist (span WITH &&) WHERE (b > 0)` whose GiST index `t_span_excl` carries `has_predicate` + the text `b > 0` and holds only the rows the predicate admits ([../design/gist.md §7.1/§7.2](../design/gist.md)) |
| `view_table.jed` | **views** (v38) — a table `t(a, b)` with two rows and three views: `v` = `SELECT * FROM t WHERE a > 0` (its stored text shows the frozen `"t" . "a" , "t" . "b"` expansion; dependency on `t` columns `a`, `b`), `w (x) AS SELECT a FROM v` (a column-list rename, a view dependency with no column list), and `n AS SELECT count(*) AS c FROM t` (a table dependency with zero columns); entries emitted after the table entry in name order `n`, `v`, `w` ([../design/views.md](../design/views.md)) |
| `check_table.jed` | **`CHECK` constraints** (v4) — the catalog check list: an auto-named single-column check, an explicitly-named multi-column check, and a check whose text exercises the token rendering (string + decimal literals, `<=`); stored in name order |
| `hostfunc_generated_table.jed` | **host functions in stored generated columns and domain checks** (v84) — `g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED` with `generated_flags` 1 + the dependency list (`geo_hash(i64) -> i64`, component `com.example/geo_hash`, semantic version 1), `h` (`a + 1`) with `generated_flags` 0, and a column of the domain `small`, whose check `small_check` (`geo_hash(VALUE) < 100`) carries `check_flags` bit1 + the list; one row |
| `hostfunc_generic_index_table.jed` | **generic host functions in an index** (v85) — `t_gen_idx` on `(gen_hash(a), gen_first(xs))` lists `gen_first` (code 27 `anyarray` → code 27 `anyelement`) then `gen_hash` (code 27 `family:integer` → code 27 `same_as_input`); `t_mix_idx` on `gen_mix(a, id)` lists `gen_mix` (code 27 `family:integer`, code 26 `i64` → code 26 `i64`); each component `com.example/gen`, semantic version 1; `a` is `i32`, `xs` `i64[]` (empty table) |
| `hostfunc_check_table.jed` | **host-function check dependencies** (v35) — `t_a_check` with `check_flags` 0 beside `t_a_check1`, which calls the host function `geo_hash(i64) -> i64` (component `com.example/geo_hash`, semantic version 1) and so carries flags 1 + the dependency list (empty table) |
| `varbytes_length_table.jed` | **lengths in the value codec** (v94) — array elements of 0, 127, 128 and 70,000 bytes, a 70,000-byte composite field, and 70,000-byte `text` and `json` constant defaults: one-, two- and three-byte varint lengths |
| `malformed_value_length.jed` | the same codec, corrupt: row 2's element length is a varint that is not the shortest, and row 3's runs past the value; both are `XX001` |
| `tall_tree.jed` | 18 rows with a distinct 54-byte text each: an **interior root over six leaves** (three rows a leaf) — interior child pointers, copy-up separators, and post-order page allocation |
| `torn_meta_slot0.jed` | slot 0 checksum corrupted → loader falls back to slot 1 |
| `torn_meta_slot1.jed` | slot 1 checksum corrupted → loader falls back to slot 0 |
| `encrypted_empty_db.jed` | the encrypted variant ([encrypted.md](encrypted.md)) with zero tables: the key block at pages 2–3 (host key, seeded stream), a sealed catalog leaf at 4 (the catalog tree's root, holding the database entry), both metas authenticated |
| `encrypted_pk_table.jed` | 300 rows under an interior root: interior child pointers carry tags |
| `encrypted_overflow_table.jed` | incompressible values in multi-page chains of `C − 16`-byte slabs: tag-bound external pointers and chain links, chains sealed last page first |
| `encrypted_index_table.jed` | a B-tree index with an interior root and a multi-level GiST R-tree: index roots and both kinds of index pointer carry tags |
| `encrypted_catalog.jed` | **a catalog tree of two levels, encrypted** (v56) — 96 empty tables `t00`…`t95` of `(id i32 PRIMARY KEY, a text, bNN i64)`, the third column named after its table so that no two definitions are equal (equal bodies would share one dictionary entry and the catalog would fit a page): six catalog leaves at pages 4–9 under an interior root at 10 whose child pointers carry tags, sealed post-order. Through v55: 30 identical tables spanning three catalog chain pages |

**Incompressible filler (`filler64`).** Fixtures (and mirrored core tests) that need a value the
LZ4 encoder cannot shrink generate it with a pinned PRNG, identical in all four implementations:
**xorshift32 with seed `0x4A454442`** (`"JEDB"`), each step `x ^= x << 13; x ^= x >> 17;
x ^= x << 5` (all modulo 2³²), emitting per step the character `ALPHA64[x mod 64]` where
`ALPHA64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"` (for `text`) or the
byte `x mod 256` (for `bytea`). High-entropy output has no 4-byte repeats for the encoder to match,
so compression never wins *store-smaller* and the value stays plain — deterministically.

The `cow_*.jed` fixtures additionally encode incremental commit history. `cow_inline`,
`cow_overflow`, and `cow_empty_tail` select the new `(id, v) = (1, 20)` state; the malformed,
torn, and stale variants select the preceding `(1, 10)` state. The two-page overflow case
includes dirty orphan pages, so validation cannot substitute a live-root walk for the manifest.
Structural mutations have their enclosing checksums recomputed to test the actual invariant.
Shared `suites/storage/cow_*.test` entries read and continue writing from every recovered state. The
separate `cow_invalid_free_list.jed` negative fixture has a complete descriptor but a free-list
entry that would overwrite its own recovery dependency: Ruby and all cores reject it with `XX001`
after selecting the new candidate. The SQL fixture harness cannot express failed open, so each
core's loader test reads this same negative golden.

The "highest `txid` wins" selection (vs. the torn-write fallback), the **slot alternation**
across consecutive commits, and the **incremental dirty-page-only write** are covered by
per-core unit tests that perform real multi-commit sequences against a file (a fresh
whole-image write gives both slots the same `txid`, so these are not expressible as a static
golden).
