//! On-disk single-file format: serialize / load (spec/fileformat/format.md).
//!
//! `format_version` 8 — the page-backed copy-on-write B-tree (Phase 6, P6.1; v3 added large-value
//! overflow/compression, v4 the catalog CHECK-constraint list, v5 the secondary-index catalog
//! reshape, v6 the per-index unique flags byte, v7 a per-page CRC-32 on every body page — the
//! header grows 12→16 bytes, v8 the per-column expression-default flag bit3 + expr-text,
//! spec/fileformat/format.md *Version scope*): each table's rows are
//! an on-disk B-tree (leaf + interior node pages), the catalog is one more such tree (v56), and
//! `to_image` lays the whole tree out post-order (the from-scratch image the goldens pin; the
//! incremental dirty-page commit reuses the same node codec — storage.md §4). The byte layout is the
//! canonical contract (spec/fileformat/format.md), verified byte-for-byte against shared goldens so a
//! file written by this core is byte-identical to the Go, TS, and Ruby reference output (CLAUDE.md
//! §8). All multi-byte integers are big-endian.

use std::collections::{HashMap, HashSet};
use std::sync::atomic::Ordering;
use std::sync::{Arc, OnceLock};

use crate::catalog::{
    CheckConstraint, ColField, ColType, Column, CompositeField, CompositeType, DefaultExpr,
    ExclusionConstraint, ExclusionElement, ExclusionOp, FkAction, ForeignKeyConstraint,
    HostFuncDep, IdentityKind, IndexDef, IndexKey, IndexKeyExpr, IndexKind, SequenceDef, Table,
    TimeZoneDep, TimeZoneDeps,
};
use crate::collation::Collation;
use crate::compress_memo::CompressMemo;
use crate::decimal::Decimal;
use crate::encoding::{decode_int, encode_nullable};
use crate::error::{EngineError, Result, SqlState};
use crate::executor::{ColumnStatistics, Engine, Snapshot, StatisticsValue};
use std::borrow::Cow;

use crate::interval::Interval;
use crate::json::{self, JsonNode};
use crate::pager::Pager;
use crate::paging::SharedPaging;
use crate::pmap::{Child, Node};
use crate::storage::{Row, TableStore};
use crate::types::{DecimalTypmod, ScalarType, TemporalTypmod, Type};
use crate::value::{ArrayVal, RangeVal, Unfetched, Value};

/// File magic — ASCII "JEDB" (the engine is named `jed`).
const MAGIC: [u8; 4] = *b"JEDB";
/// On-disk format version — 21 = **`EXCLUDE` constraints** (spec/design/gist.md §7/§8, GX3): a
/// per-table exclusion list after the foreign-key list — each entry the constraint name, its backing
/// GiST index name, and a `(column ordinal, operator strategy)` element vector (`&&` = 0, `=` = 1).
/// The backing GiST index is stored like any GiST index (the index list now admits **multi-column**
/// GiST indexes, whose leaf/interior bound is the per-column components concatenated — single-column
/// GX1/GX2 bytes are unchanged). A table with no exclusion still moves to v21 by its version byte +
/// the zero count. 20 = GiST indexes (GX1). 18 = reference-only collations (the reference-only pivot,
/// spec/design/collation.md §2/§3/§5): the `entry_kind = 3` collation entry is now **metadata only**
/// — a flags byte (`is_default`) + name + `(unicode_version, cldr_version)` version pin + description,
/// with **no compiled table**. The table is vendored into the binary (§9) and resolved by name on
/// open; the recorded version is the pin a future graded verdict checks (compatibility.md §7). The
/// per-column collation (flags-byte bit 6 `has_collation` + a trailing name) is unchanged. This
/// supersedes v17's baked snapshot (the LZ4-compressed `.coll` artifact is gone). v16 = range columns
/// (type_code 17 + an inline element-type descriptor in
/// the catalog, spec/design/ranges.md §3, and the compact range value body — a flags byte
/// EMPTY/LB_INF/UB_INF/LB_INC/UB_INC followed by the present bound bodies, §4). v15 = IDENTITY columns
/// (the column-entry flags byte gains bit4 `is_identity` + bit5 `identity_always`; an identity column
/// desugars like `serial` plus those two bits, spec/design/sequences.md §13). v14 = the `serial`
/// owned-sequence link (the sequence-entry flags byte gains a `has_owner` bit + a trailing owner
/// table-name/column-ordinal, spec/design/sequences.md §12). v13 = GIN indexes (a per-index
/// `index_kind` byte after `index_flags`, spec/design/gin.md §7). v12 = sequences (a kind-tagged
/// sequence catalog section) + the `date` scalar. v11 = FOREIGN KEY constraints (a per-table catalog
/// foreign-key list after the index list, spec/design/constraints.md §6). v10 = array (`T[]`) columns
/// (type_code 15 + an element-type descriptor in the catalog, spec/design/array.md §3, and the compact
/// array value body, §4); v9 = composite (row) types (kind-tagged catalog entries); v8 = a per-column
/// expression-default flag; v7 added a per-page CRC-32 (header grew 12→16 bytes). Each bump is atomic
/// across the Rust/Go/TS cores + the Ruby golden reference (every `.jed` golden's version byte + CRC
/// changed together).
///
/// v19 = **storable `json` / `jsonb` columns** (spec/design/json.md, slice J1/J1b): a column type
/// can be `json` (type_code 18) or `jsonb` (type_code 19) — plain scalar catalog entries with no
/// extra descriptor (the `has_jsonb_dict` door §3.2 stays clear, zero bytes). A `json` value's body
/// is the verbatim text, length-prefixed like `text` (§4); a `jsonb` value's body is the
/// self-delimiting tagged-node tree (§2 — node tags + LEB128 varint counts, numbers as the decimal
/// body), riding the large-value overflow + LZ4 path. No catalog-shape change, so a file with no
/// json/jsonb column still moves to v19 only by its version byte.
///
/// v20 = **GiST indexes** (spec/design/gist.md, slice GX1): a per-index `index_kind = 2` selects the
/// GiST access method, and the index's on-disk form is a persisted **R-tree** of bounding-predicate
/// nodes — two new `page_type`s `5` (GiST leaf) / `6` (GiST interior) (§4.1). A leaf entry is
/// `bound_len u16 ‖ encode_range_body(bound) ‖ skey_len u16 ‖ skey`; an interior entry is
/// `bound_len u16 ‖ encode_range_body(union) ‖ child_page u32`. The catalog index entry is unchanged
/// (the `index_root_page` slot points at the R-tree root, `0` for an empty index); only the node
/// pages it reaches differ. A file with no GiST index still moves to v20 only by its version byte.
///
/// v26 = **expression index keys** (spec/design/indexes.md §1/§6): a per-index key element is a `u16`
/// column ordinal OR the `0xFFFF` sentinel + a `u16` length + the canonical expression text.
///
/// v27 = **partial-index predicates** (spec/design/indexes.md §9): the per-index `index_flags` byte
/// gains bit1 `has_predicate`, and — only when set — a `u16 pred_len` + `pred_len` UTF-8 bytes of the
/// predicate's canonical text follow `index_root_page`. B-tree only. A non-partial index is
/// byte-identical to v26, so a file with no partial index moves to v27 only by its version byte + CRC.
///
/// v28 = **transactional table row counts** (spec/design/estimator.md §5): every table catalog entry
/// appends an exact nonnegative big-endian `i64` count after `root_data_page`; root zero iff count
/// zero. The count is installed beside the demand-paged skeleton, keeping open off the leaf level.
/// v30 = three-bit FOREIGN KEY action codes: CASCADE / SET NULL / SET DEFAULT are persisted.
///
/// v31 = **host-function index dependencies** (spec/design/extensibility.md §8.1, delivery step 4):
/// the per-index `index_flags` byte gains bit2 `has_host_deps`, and — only when set — after the v27
/// predicate a `u16 dep_count` + per dependency `name (u16 len + UTF-8) ‖ arg_count u16 ‖ arg type
/// codes (u8 each) ‖ result type code (u8) ‖ component_id (u16 len + UTF-8) ‖ semantic_version u32`,
/// in ascending `(name, arg-type codes)` order. An index with no host-function key is byte-identical
/// to v30, so a file with no such index moves to v31 only by its version byte + meta CRC.
// v32: persisted timezone dependencies (spec/design/index-dependencies.md).
// v33: full-page meta CRC and inline/overflow validated-COW manifest.
// v34: meta offset 56 carries the exact live page count (spec/design/memory.md §8.7).
// v35: every CHECK catalog entry gains a trailing `check_flags` byte (bit0 `has_host_deps`; bits 1-7
// reserved 0) followed, when bit0 is set, by the v31 host-function dependency list
// (spec/design/extensibility.md §7.1.3).
// v36: an array column entry's flags byte gains bit6 `has_collation` (legal only for a text
// element), the collation name (u16 len + UTF-8) following the element descriptor; a collated
// text[] key encodes each present element as its UCA sort key (spec/design/collation.md §1,
// encoding.md §2.14).
// v37: exact (folded) identifier names — no byte layout change; every catalog name is stored and
// compared byte-exactly, every name-ordered group sorts by ascending byte order of the exact name,
// and persisted expression text renders bare words folded and quoted identifiers as `"…"`
// (spec/design/grammar.md §3).
// v38: views — `entry_kind = 5` view catalog entries (name, output columns, canonical definition
// text, dependency list) emitted last in view-name byte order (spec/design/views.md §3); no other
// byte layout change.
// v39: every view entry gains a trailing `u8 check_option` (0 none, 1 LOCAL, 2 CASCADED —
// spec/design/views.md §15.6); no other byte layout change.
// v40: a foreign key's actions byte gains bit 6 `match_full` (MATCH FULL; 0 = MATCH SIMPLE — spec/
// design/constraints.md §6.3/§6.9); bit 7 stays reserved 0. No other byte layout change.
// v41: a composite-type entry admits a range-typed field — `field_type_code 17` followed by the
// one-byte range element descriptor, before the field flags byte (spec/design/composite.md §3);
// no other byte layout change.
// v42: GIN term statistics (spec/design/statistics.md §4.5).
// v43: timestamp(p) / interval qualifier typmods — a timestamp / timestamptz column or composite
// field appends `u8 precision` (0xFF = none, else 0..6), an interval one `u8 interval_fields ‖ u8
// precision` (fields 0 = no qualifier, else the datetime_units.toml qualifier code) in the typmod
// slot (spec/design/timestamp.md §8, interval.md §6.1); no other byte layout change.
// v44: a composite column may carry an expression DEFAULT — column flags bit3 (default_is_expr),
// with the expr-text (u16 length + UTF-8) after the type name (spec/design/composite.md §12); any
// other composite column flag but not_null is corrupt. No other byte layout change.
// v45: exclusion-constraint follow-ons (spec/design/gist.md §7.1/§7.2) — no byte layout change; the
// v27 `has_predicate` bit is now legal on a GiST index that backs an exclusion constraint (the
// partial `EXCLUDE … WHERE (predicate)`), and an exclusion constraint may name an ordered (btree,
// `index_kind 0`, non-unique) backing index whose every element operator is `=` (`EXCLUDE USING
// btree`). A v44 reader rejected both shapes as corrupt, hence the version break.
// v46: ordered index keys — the per-index `index_flags` byte gains bit4 `has_key_options`, and — only
// when set — one option byte per key element (bit0 `desc`, bit1 `nulls_first`) after the optional
// timezone dependencies; a DESC / NULLS FIRST key's entry slots use the encoding.md §2.16 ordered
// slot. An index with only default (ASC NULLS LAST) keys is byte-identical to v45
// (spec/design/indexes.md §11).
// v47: multi-column GIN indexes + GIN posting runs (spec/design/gin.md §4.4/§4.5).
// v48: view column defaults, view dependency kinds 2 (sequence) / 3 (composite type), a view flags
// byte (security_barrier, security_invoker), and catalog entries longer than a page spanning
// consecutive catalog pages flagged `continued` (spec/design/views.md §3/§6/§16, format.md *Catalog*).
// v49: batched durability (spec/design/validated-cow.md §4): a commit writes the meta slot that does
// not hold the newest durable meta (`txid & 1` under synchronous = on, one slot for a whole relaxed
// batch), and a pending commit's manifest also lists every body page written since that floor; no
// byte layout change.
// v50: the per-index `index_flags` byte gains bit5 `is_constraint`: set on the unique index that
// backs a UNIQUE constraint, clear on a bare CREATE UNIQUE INDEX (legal only with bit0 unique;
// spec/design/constraints.md §5.5).
// v51: a `numeric(p,s)` table column with `p ≤ 18` is a fixed-width leaf column — a null bitmap and
// 2/4/8-byte slots holding the value's unscaled integer — instead of the variable-width decimal
// codec ([`ColType::FixedDecimal`]; spec/design/decimal.md §6a). The catalog is unchanged.
// v52: the compact leaf (spec/design/leaf-structural.md). A leaf payload leads with a flags byte
// and every leaf directory entry is a u16; a fixed-key table tree stores its key length once and no
// key directory; a leaf stores its keys' shared prefix once when that is smaller; the leading
// key-derivable primary-key columns have no region; an inline text / bytea / json value is the tag
// 0x05 and its bytes; and a region may be base plus offsets (kind 1), a dictionary (kind 2) or
// packed integer arrays (kind 4), each exactly when smaller. A leaf's payload is therefore
// `Σ record_size + leaf_overhead − saving`, which the split and merge rules measure. Only B+tree
// leaf pages change; kinds 3 and 5 are reserved.
// v53: narrow commit manifests, the page stamp, and deferred interior pages
// (spec/design/manifest-crc32.md, spec/design/deferred-interior.md §9). A manifest entry is `page_index
// u32, crc32 u32` (a plaintext page's own header checksum, an encrypted page's CRC-32 of its
// ciphertext) and the chain digest at meta offset 48 is a CRC-32; page header offset 2 is the low 16
// bits of the writing commit's txid, checked against the commit window during manifest validation;
// and meta offset 60 counts a (parent, slot) remap list in the manifest area's last third, which lets
// a commit keep an interior whose only change is a child's page, and its catalog chain. v54: a
// base-plus-offsets region may store up to 16 values whole as exceptions (region kind 6), taken when
// it saves more than kind 1 (format.md "Leaf node"; spec/design/leaf-write-cost.md §8–§9). v55:
// stored generated columns — column flags bit7 `is_generated`, always with bit3, and the
// expression-text slot holds the generation expression (spec/design/generated-columns.md §9).
// v56: the catalog is a copy-on-write B+tree of entries rooted at the meta's `root_page`
// (format.md *Catalog*; spec/design/catalog-tree.md): `page_type 1` and the `continued` page flag
// are retired, a table's roots and row count move to a table state entry, and a set `page_flags`
// bit is corruption on every page type.
// v57: enum types — catalog group 8 (the enum-type entry), type code 21 wherever a type is
// persisted, and the enum value body `sort_key_len u8 ‖ sort key` (spec/design/enum.md §4).
// v60: `bpchar` — type code 23 wherever a type is persisted, with text's `u32` typmod slot and every
// text byte rule (spec/design/bpchar.md §8).
// v61: wide and signed-scale `numeric(p,s)` — a decimal typmod's scale is an `i16` (-1000..=1000,
// independent of the precision) wherever one is persisted, a `numeric(p,s)` column with
// `19 <= p <= 38` is a 16-byte fixed-width slot (always a plain kind 0 region), and a slot reads at
// display scale `max(s, 0)` (spec/design/decimal.md §2, §6a).
// v62: virtual generated columns — column flags bit0 `generated_virtual`, only with bit7, on a
// scalar, array or range column entry (spec/design/generated-columns.md §9).
// v63: materialized views — view flags bit2 `materialized`, bit3 `populated` (spec/design/materialized-views.md §5).
// v64: GIN follow-ons — an `array_ops` GIN posting prefix leads with a category byte: `0x00` ‖ the
// element key, or `0x02` alone, the empty item an element-less array carries (spec/design/gin.md §4).
// v65: GiST follow-ons — the v27 `has_predicate` bit is legal on any GiST index, not only one that
// backs a partial exclusion (a partial GiST index serves reads, spec/design/gist.md §5.1).
// v66: time — type code 24 with a timestamp's body, typmod slot, leaf slot and key; a decoded
// time outside 0..=24:00:00 is corrupt (spec/design/time.md §5).
// v67: host types — type code 25 + the type's descriptor (`u16 name_len ‖ name ‖ u16 component_len ‖
// component_id ‖ u32 version`) wherever a type is persisted (a column, a composite field, an array
// element, a domain's base, a host-function dependency type); a host value is a `bytea` for every
// byte rule, and a host GiST bound is `u16 len ‖ bytes` (spec/design/host-types.md §8).
// v68: host layout classes — a host type descriptor gains `u8 class` (layout_classes.toml `code`) ‖
// `u8 n` (bytes only) ‖ `u8 flags` (bit 6: the type registers its own GiST opclass), and every other
// byte rule of a host value is the built-in type of its class (spec/design/host-types.md §8).
// v69: custom keys and non-comparable host types — a host type descriptor's flags take bits 0–4,
// `0x07` (custom equality, order and key) or `0x18` (not equatable, not orderable), on class
// `varbytes` only; a custom-key column's key image is the host's key bytes under
// `bytea-terminated-escape` (spec/design/host-types.md §2.3, §8).
// v70: host type modifiers — a host type descriptor's flags take bit 5 when that use of the type (a
// column, composite field, array element or domain base) carries a typmod, and the typmod follows
// the flags byte as a big-endian i32, never negative (spec/design/host-types.md §2.5, §8).
// v71: the bool class for host types — a host type descriptor may name class 1 (`bool`), whose values
// take every byte rule of `boolean` (the one-byte body, the fixed leaf slot, the body as an unframed
// key, the scalar `=` GiST opclass); descriptor flags bit 6 on it is invalid
// (spec/design/host-types.md §2.1, §8; layout-classes.md §13.7 7d).
// v72: one bit per `bool` value — a stored column of class `bool` (`boolean`, a `bool`-class host
// type) of two or more records is region kind 7: the null bitmap, then a value bitmap of ⌈N/8⌉
// bytes, MSB-first, set = true, a NULL's bit and the padding bits zero — saving N − ⌈N/8⌉ bytes,
// which the leaf's size takes from its record count alone (spec/fileformat/format.md "Leaf node";
// layout-classes.md §13.7 7e).
// v73: a host type's class follows its typmod — a host type descriptor at a use with a typmod
// (flags bit 5) records the class its type's class rule names for that typmod (an integer class
// for an integer type, `varbytes` or `bytes(n)` for a bytes type), which may differ from the class
// of a use without one, and every byte rule of that use follows the recorded class; no byte layout
// change (spec/design/host-types.md §2.5, §8; layout-classes.md §13.7 7i).
// v74: a per-file type directory — catalog group 10 holds one entry per scalar type the catalog's
// references name (preloaded or registered: name, component, version, class, flags, class-rule
// pairs), and every scalar type reference is code 26 ‖ u16 directory index ‖ i32 typmod; the scalar
// type codes 1–13, 16, 18–20, 23–25 and the per-use host descriptor are retired, and a dependency
// list's signature types are references too (format.md *Type directory entry*, *Type reference*;
// layout-classes.md §13.8).
// v75: storable jsonpath — a jsonpath column, a jsonpath[] column, a composite field and a domain
// base hold values, each the path's canonical text stored by class varbytes exactly as a json value
// (0x00 ‖ u16 len ‖ UTF-8, leaf tag 0x05 inline, overflow + LZ4); a non-UTF-8 text is XX001; no
// other byte changes (spec/fileformat/format.md v75; jsonpath.md §1).
// v76: function definitions — catalog group 11 holds one entry per CREATE FUNCTION … LANGUAGE
// internal definition, keyed by name(identity), its body u16 name ‖ u16 param_count ‖ per parameter
// u8 flags (bit0 variadic, bit1 named, bit2 has_default) ‖ [u16 name] ‖ u16 type ‖ [u16 default
// text] ‖ u16 result ‖ u16 kernel ‖ u32 kernel_version; no other byte changes
// (spec/fileformat/format.md v76; builtin-registration.md D12).
// v77: operator, aggregate and cast definitions — catalog group 12 holds one entry per CREATE
// OPERATOR, keyed symbol(left,right) (left empty for a prefix operator), its body u16 symbol ‖ u16
// left ‖ u16 right ‖ u16 function ‖ u16 commutator ‖ u16 negator ‖ u8 restrict (0 opaque, 1 match,
// 2 matching); group 13 one per CREATE AGGREGATE, keyed name(arguments), its body u16 name ‖ u16
// arg_count ‖ arg types ‖ u16 sfunc ‖ u16 stype ‖ u16 finalfunc ‖ u8 flags (bit0 has_initcond) ‖
// [u32 initcond]; group 14 one per CREATE CAST, keyed source,target, its body u16 source ‖ u16
// target ‖ u16 function ‖ u8 context (0 explicit, 1 assignment, 2 implicit); no other byte changes
// (spec/fileformat/format.md v77; builtin-registration.md D12 item 7).
// v78: aggregate extras — an aggregate entry may have no arguments (name(*)) and its flags byte
// gains bit1 has_moving (msfunc, minvfunc, mstype, mfinalfunc strings after the initial condition),
// bit2 has_minitcond (u32 text, needs bit1) and bit3 has_combinefunc (a string, last)
// (spec/fileformat/format.md v78; builtin-registration.md §3.4 item 3).
// v79: set-returning function definitions — a function entry (group 11) gains a u8 returns byte
// after its result field — 0 RETURNS type, 1 RETURNS SETOF type (the result field may be record), 2
// RETURNS TABLE (the result field empty, then u16 column_count ‖ per column u16 name ‖ u16 type) —
// before its kernel; no other byte changes (spec/fileformat/format.md v79; builtin-registration.md
// §3.4 item 1).
// v80: window function definitions — the function entry's returns byte takes 3, RETURNS type
// WINDOW (the result field non-empty); no other byte changes (spec/fileformat/format.md v80;
// builtin-registration.md §3.4 item 5).
// v81: ordered-set aggregate definitions — an aggregate entry's (group 13) flags byte gains bit4
// ordered_set (a u16 direct_count follows, after every other part), bit5 hypothetical (needs bit4)
// and bit6 finalfunc_extra; no other byte changes (spec/fileformat/format.md v81;
// builtin-registration.md §3.4 item 4).
// v82: kernel aggregate definitions — an aggregate entry's (group 13) flags byte gains bit7 kernel
// (CREATE AGGREGATE … (KERNEL = 'k')): sfunc, stype and finalfunc empty, no other bit, and a u16
// kernel name after the flags; no other byte changes (spec/fileformat/format.md v82;
// builtin-registration.md §8 item 12 (a)).
// v83: host types of every layout class — a type directory entry (group 10) of a host type (a
// non-empty component id) may name class float32 (5), float64 (6), interval (8), decimal (9) or
// jsonb (10), whose values take every byte rule of the built-in type of the class (a decimal-class
// column the variable-width decimal codec, no numeric(p,s) slot); the flags bit 6 (own GiST
// opclass) is valid only on varbytes and bytes(n); an integer-class type may carry a stored range
// (time_io's), a decoded value outside it XX001; no other byte changes (spec/fileformat/format.md
// v83; builtin-registration.md §7 step 6c item 6d).
// v84: host functions in stored generated columns and domain checks — a generated column (flags
// bit7), in every column layout, gains a u8 generated_flags right after its expression text: bit0
// has_host_deps, then the v31 dependency list (XX001 on a virtual column), bits 1–7 reserved; a
// domain check's check_flags gains bit1 has_host_deps, the v31 list after its expression text
// (spec/fileformat/format.md v84; builtin-registration.md §7 step 7a).
// v85: generic host functions in persisted expressions — an argument or result of the v31
// host-function dependency list may be code 27 ‖ u16 len ‖ spelling, a generic signature's family,
// polymorphic or container slot or result rule (family:integer, anyelement, i64[], same_as_input),
// sorted with the type names by spelling (spec/fileformat/format.md v85; builtin-registration.md §7
// step 7b).
// v86: host GiST opclass dependencies — index_flags bit6 has_opclass_deps (GiST only): written last
// in the index entry, u16 count, then per host-opclass key column a type reference (typmod −1), the
// opclass name, the component and a u32 version; the type directory's own-GiST flag is valid on the
// integer and bool classes too (spec/fileformat/format.md v86; builtin-registration.md §7 step 7c).
// v87: EXCLUDE with a host operator — an exclusion element's excl_op takes 2, an operator of the
// column's host GiST opclass, followed by u16 symbol ‖ the right operand's type reference; the
// backing GiST index records the operator's function in its v31 host-function list
// (spec/fileformat/format.md v87; builtin-registration.md §7 step 7d).
// v88: host GIN opclasses — a GIN index may key a column of a host type that is not an array
// through the type's own GIN opclass, recorded as a v86 opclass dependency (index_flags bit6 now
// legal on GIN); its posting prefix is [column tag] ‖ the terminated escape of a term's first 128
// bytes, with no category byte (spec/fileformat/format.md v88; builtin-registration.md §7 step 7e).
// v89: a fixed-width slot for a decimal-class host column — a type directory entry's flags bit 7
// (decimal_typmod) marks a decimal-class host type naming decimal_io, whose typmod is numeric(p,s)'s
// packing; a table column of it declared (p,s) with p ≤ 38 stores in numeric(p,s)'s 2/4/8/16-byte
// slot (spec/fileformat/format.md v89; builtin-registration.md §7 step 7f).
// v90: GiST expressions record the result type used by each component bound.
// v91: pin persisted callable signatures to their source and the roles in which they resolved.
// v92: an array or range column may carry an expression DEFAULT — column flags bit3
// (default_is_expr) without bit7, its text (u16 len ‖ UTF-8) after the element descriptor, in the
// slot a generation expression's text takes and before an array's collation name; an array of a
// domain takes the same form. Bit2 stays XX001 (spec/fileformat/format.md v92).
// v93: reverse gaps for eight-byte GIN postings, and term ‖ maximum
// separators for all GIN leaves (spec/design/gin.md §4.5).
// v94: a text / bytea / json / jsonpath body in the single-value codec (an array element, a composite
// field, a constant DEFAULT) is prefixed by a varint length, not a u16.
// v95: a GiST node holds as many entries as fit its page (spec/design/gist.md §4.1), not four.
pub(crate) const FORMAT_VERSION: u16 = 95;
#[path = "commit_manifest.rs"]
mod commit_manifest;
#[path = "remap.rs"]
pub(crate) mod remap;
pub(crate) use remap::RemapState;
#[path = "catalog_tree.rs"]
mod catalog_tree;
pub(crate) use catalog_tree::{
    CAT_STORE_KEY, CatEntry, CatSync, CatTableState, CatalogCheck, cat_shape, integrity_catalog,
    load_catalog_tree,
};
use catalog_tree::{cat_migrate, cat_migrate_target, cat_touch, new_cat_store};
#[path = "type_directory.rs"]
pub(crate) mod type_directory;
use type_directory::{DirWriter, TYPE_REF_SCALAR, TypeDirIndex, TypeDirLoad};
#[path = "leaf_compact.rs"]
mod leaf_compact;
#[path = "leaf_lazy.rs"]
mod leaf_lazy;
#[path = "leaf_pfor.rs"]
mod leaf_pfor;
// Used outside this module only by the page service's delta validation, which is unix-only.
#[cfg(unix)]
pub(crate) use commit_manifest::stamp_of;
#[cfg(test)]
use leaf_compact::leaf_saving;
use leaf_compact::{
    ArrAcc, DictAcc, ForFacts, Item, LEAF_FLAG_FIXED_KEY, LEAF_FLAG_PREFIX, REGION_ARR,
    REGION_BITS, REGION_DICT, REGION_FOR, TAG_INLINE_BARE, arr_bits, arr_elem_width, arr_elems,
    arr_saving, bit_eligible, bits_saving, dict_saving, for_kind1_saving, for_width, get_bits,
    leaf_prefix_len, put_be_uint, span_item,
};
pub(crate) use leaf_compact::{
    DistinctGroup, LeafScan, LeafShape, LeafSizes, SplitFacts, be_uint, index_shape, leaf_base,
    leaf_prefix_saving, string_payload,
};
#[cfg(test)]
pub(crate) use leaf_lazy::leaf_patch_check;
pub(crate) use leaf_lazy::{ArrayFit, LazyView, replaced_columns, row_all_inline};
#[cfg(test)]
pub(crate) use leaf_pfor::pfor_test;
use leaf_pfor::{PFOR_MAX_K, REGION_PFOR, encode_pfor};
/// Bytes of the page header on catalog / B-tree / overflow pages (v7): the 12-byte v6 header
/// (`page_type`, `item_count`, `next_page`) plus a 4-byte per-page `crc32` (offset 12).
pub(crate) const PAGE_HEADER: usize = 16;
/// The page payload capacity `C = page_size − PAGE_HEADER` — the bytes a single page has for body
/// content (the B-tree split threshold and the overflow-chain slab size). This is the **one**
/// source of the value: the in-memory store, the whole-image serializer, and the cost meter must
/// all use it, or the split decision diverges from the serialized layout (the `− 12` drift that
/// `PAGE_HEADER`'s v7 growth to 16 silently introduced — format.md §7).
pub(crate) fn page_payload(page_size: u32) -> usize {
    page_size as usize - PAGE_HEADER
}

/// A database's page capacities — what the size rules read (format.md *Page model*; encrypted.md
/// §1–§2). `c` is the payload capacity `C` every split, record-cap and fit rule uses; `tag` is the
/// bytes a bound pointer adds to a page index: `0` in a plaintext file, 16 in an encrypted one, whose
/// `C` also excludes the 40-byte reserve. Every pointer width and chain capacity derives from these.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct Cap {
    pub(crate) c: usize,
    pub(crate) tag: usize,
}

impl Cap {
    /// A plaintext file's (or an in-memory database's) capacities at `page_size`.
    pub(crate) fn plain(page_size: u32) -> Cap {
        Cap {
            c: page_payload(page_size),
            tag: 0,
        }
    }

    /// An encrypted file's capacities at `page_size` (encrypted.md §1).
    pub(crate) fn encrypted(page_size: u32) -> Cap {
        Cap {
            c: page_payload(page_size) - crate::crypto::RESERVE,
            tag: crate::crypto::TAG_LEN,
        }
    }

    pub(crate) fn of(page_size: u32, encrypted: bool) -> Cap {
        if encrypted {
            Cap::encrypted(page_size)
        } else {
            Cap::plain(page_size)
        }
    }

    pub(crate) fn encrypted_variant(self) -> bool {
        self.tag != 0
    }

    /// The bytes one page pointer takes: a `u32` index, plus its tag when bound.
    pub(crate) fn ptr(self) -> usize {
        4 + self.tag
    }

    /// The content one chain page (overflow, free-list) holds after its successor's tag.
    pub(crate) fn chain(self) -> usize {
        self.c - self.tag
    }

    /// The first body page: 2, or 4 past an encrypted file's key block.
    pub(crate) fn first_body(self) -> u32 {
        if self.encrypted_variant() {
            crate::crypto::FIRST_BODY_PAGE
        } else {
            ROOT_PAGE
        }
    }
}

/// A bound page pointer (encrypted.md §2): a page index and the tag of the stored bytes it names —
/// [`NO_TAG`](crate::crypto::NO_TAG) in a plaintext file, and in a pointer to no page (`page == 0`).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Default)]
pub struct PageRef {
    pub(crate) page: u32,
    pub(crate) tag: crate::crypto::Tag,
}

impl PageRef {
    pub(crate) const NONE: PageRef = PageRef {
        page: 0,
        tag: crate::crypto::NO_TAG,
    };

    /// An unbound reference (a plaintext file's pointers carry no tag).
    pub(crate) fn plain(page: u32) -> PageRef {
        PageRef {
            page,
            tag: crate::crypto::NO_TAG,
        }
    }

    /// Append this pointer in `cap`'s layout: the `u32` index, then the tag when bound.
    pub(crate) fn push(self, out: &mut Vec<u8>, cap: Cap) {
        out.extend_from_slice(&self.page.to_be_bytes());
        out.extend_from_slice(&self.tag[..cap.tag]);
    }

    /// Read a pointer in `cap`'s layout at `*pos`.
    fn read(buf: &[u8], pos: &mut usize, cap: Cap) -> Result<PageRef> {
        let page = read_u32(buf, pos)?;
        let mut tag = crate::crypto::NO_TAG;
        tag[..cap.tag].copy_from_slice(take(buf, pos, cap.tag)?);
        if page == 0 && tag != crate::crypto::NO_TAG {
            return Err(corrupt("a pointer to no page carries a tag"));
        }
        Ok(PageRef { page, tag })
    }
}

/// Builds a body page's stored bytes — the one place they are made (format.md *Page header*;
/// encrypted.md §4). A plaintext page is the header + payload with its CRC; an encrypted page is the
/// same plaintext over capacity `C`, with a zero CRC field and, on a chain page, its successor's tag
/// leading the payload, sealed under the database's page key. Returns the bytes and the tag a pointer
/// to the page binds.
#[derive(Clone, Copy)]
pub(crate) struct Sealer<'a> {
    pub(crate) ps: usize,
    pub(crate) cap: Cap,
    pub(crate) codec: Option<&'a crate::crypto::PageCodec>,
    /// The txid16 every page this sealer builds carries at header offset 2 (manifest-crc32.md §2.1;
    /// 0 when unstamped).
    pub(crate) stamp: u16,
}

impl<'a> Sealer<'a> {
    pub(crate) fn plain(ps: usize) -> Sealer<'static> {
        Sealer {
            ps,
            cap: Cap::plain(ps as u32),
            codec: None,
            stamp: 0,
        }
    }

    /// This sealer for a commit at `txid`: every page it builds carries that commit's stamp.
    pub(crate) fn stamped(mut self, txid: u64) -> Self {
        self.stamp = commit_manifest::stamp_of(txid);
        self
    }

    /// The sealer for a database whose paging context is `paging` (`None`: an in-memory or temp
    /// store, always plaintext).
    pub(crate) fn of(ps: usize, paging: Option<&'a SharedPaging>) -> Sealer<'a> {
        let codec = paging.and_then(SharedPaging::codec).map(|c| &**c);
        Sealer {
            ps,
            cap: Cap::of(ps as u32, codec.is_some()),
            codec,
            stamp: 0,
        }
    }

    /// A body page. `next` is the successor of a chain page (catalog, overflow, free-list), else
    /// [`PageRef::NONE`].
    pub(crate) fn page(
        &self,
        index: u32,
        page_type: u8,
        flags: u8,
        item_count: u32,
        next: PageRef,
        payload: &[u8],
    ) -> Result<(Vec<u8>, crate::crypto::Tag)> {
        let Some(codec) = self.codec else {
            let mut page = make_stamped_page(
                self.ps, page_type, item_count, next.page, payload, self.stamp,
            );
            if flags != 0 {
                page[1] = flags;
                let crc = page_crc(&page);
                page[12..16].copy_from_slice(&crc.to_be_bytes());
            }
            return Ok((page, crate::crypto::NO_TAG));
        };
        let chain = matches!(page_type, PAGE_OVERFLOW | PAGE_FREELIST);
        let lead = if chain { self.cap.tag } else { 0 };
        if lead + payload.len() > self.cap.c {
            return Err(corrupt("page payload overflows its page"));
        }
        let mut page = vec![0u8; self.ps];
        page[0] = page_type;
        page[1] = flags;
        page[2..4].copy_from_slice(&self.stamp.to_be_bytes()); // sealed with the page
        page[4..8].copy_from_slice(&item_count.to_be_bytes());
        page[8..12].copy_from_slice(&next.page.to_be_bytes());
        if chain {
            page[PAGE_HEADER..PAGE_HEADER + lead].copy_from_slice(&next.tag);
        }
        page[PAGE_HEADER + lead..PAGE_HEADER + lead + payload.len()].copy_from_slice(payload);
        let tag = codec.seal_body(index, &mut page)?;
        Ok((page, tag))
    }
}

/// The content of a parsed chain page (overflow, free-list) in `cap`'s layout: its
/// successor pointer and the bytes after the successor's tag (encrypted.md §2).
fn chain_content<'p>(page: &Page<'p>, cap: Cap) -> Result<(PageRef, &'p [u8])> {
    if page.payload.len() < cap.tag {
        return Err(corrupt("chain page too short"));
    }
    let mut tag = crate::crypto::NO_TAG;
    tag[..cap.tag].copy_from_slice(&page.payload[..cap.tag]);
    if page.next_page == 0 && tag != crate::crypto::NO_TAG {
        return Err(corrupt("the last chain page carries a successor tag"));
    }
    Ok((
        PageRef {
            page: page.next_page,
            tag,
        },
        &page.payload[cap.tag..],
    ))
}
/// Whether `paging`'s key authenticates the meta in slot 0 under either slot index — a page client's
/// test that a rekey has not left its held key stale (encrypted.md §14). `Ok(true)` in plaintext.
pub(crate) fn meta_authenticates(paging: &SharedPaging) -> Result<bool> {
    let Some(codec) = paging.codec() else {
        return Ok(true);
    };
    let mut pager = paging.pager();
    let meta = pager.read_block(0)?;
    let chain = commit_manifest::chain_pages(&meta, |id| pager.read_block(id))?;
    Ok(codec.verify_meta(0, &meta, &chain).is_ok() || codec.verify_meta(1, &meta, &chain).is_ok())
}

/// Whether `paging`'s held key authenticates neither meta slot that parses — each under its own
/// slot index, with its manifest chain: the promoting client's test that the owner rekeyed the file
/// before it left (encrypted.md §14). `false` when no slot parses (damage stays `XX001`) and in
/// plaintext.
pub(crate) fn held_key_stale(paging: &SharedPaging) -> bool {
    let Some(codec) = paging.codec() else {
        return false;
    };
    let mut pager = paging.pager();
    let mut parsed = false;
    for slot in 0..2u32 {
        let Ok(raw) = pager.read_block(slot) else {
            continue;
        };
        if parse_meta(&raw).is_none() {
            continue;
        }
        let Ok(chain) = commit_manifest::chain_pages(&raw, |id| pager.read_block(id)) else {
            continue;
        };
        parsed = true;
        if codec.verify_meta(slot, &raw, &chain).is_ok() {
            return false;
        }
    }
    parsed
}

/// A commit's resolution digest (spec/pageservice/README.md §3.5 `commit_status`): the CRC-64 of
/// its meta page, with the CRC field and the reserve zeroed in the encrypted variant, so the digest
/// of the meta a client sent equals that of the meta the owner resealed for its slot
/// (spec/fileformat/encrypted.md §14).
pub(crate) fn resolution_digest(meta: &[u8]) -> u64 {
    if meta.get(6).copied() != Some(crate::crypto::SUITE_XAES)
        || meta.len() < crate::crypto::MIN_PAGE_SIZE
    {
        return commit_crc64(0, meta);
    }
    let mut m = meta.to_vec();
    let ps = m.len();
    m[32..36].fill(0);
    m[ps - crate::crypto::RESERVE..].fill(0);
    commit_crc64(0, &m)
}

/// One step along a chain (catalog, overflow, free-list) of a page read through its pointer: the
/// page's type and its bound successor pointer (encrypted.md §2; the tag is zero in plaintext).
pub(crate) fn chain_step(block: &[u8], cap: Cap) -> Result<(u8, PageRef)> {
    let page = parse_page(block)?;
    let (next, _) = chain_content(&page, cap)?;
    Ok((page.page_type, next))
}

/// Bytes reserved inside `RECORD_MAX` beyond the per-column term — **independent of
/// `PAGE_HEADER`** (spec/fileformat/format.md "Why the record cap"). Historically the two-key
/// interior node's three child pointers (`4·3`); since v24 the value is kept as the `K = 0` floor
/// of the leaf-only re-derivation (a two-record index leaf is exactly `2·(C−12)/2 + 4·2 + 4 = C`).
const RECORD_MAX_RESERVE: usize = 12;
/// Smallest valid page size (spec/fileformat/format.md *Page model*). A chosen floor of 256,
/// comfortably above the structural minimum `PAGE_HEADER + 36 = 52` (below which the 36-byte meta
/// header would not fit); sub-256 sizes have only ever served tiny test fixtures.
const MIN_PAGE_SIZE: usize = 256;
/// Largest valid page size — 64 KiB (`MAX_PAGE_SIZE`, format.md *Page model*). The cap bounds the
/// largest single page allocation: without it a corrupt or hostile file could record a
/// multi-gigabyte `page_size` and force that allocation before its content is validated (CLAUDE.md
/// §13).
const MAX_PAGE_SIZE: usize = 65536;

/// Whether `ps` is a legal page size: a **power of two** within `[MIN_PAGE_SIZE, MAX_PAGE_SIZE]`
/// (format.md *Page model* — the nine values `{256, 512, … 65536}`). Power-of-two keeps every page
/// boundary sector-aligned (the SSD target, CLAUDE.md §9) and shrinks the legal set; `is_power_of_two()`
/// also excludes `0`, so the pager's `page_size` divisor is never zero.
pub(crate) fn page_size_valid(ps: usize) -> bool {
    ps.is_power_of_two() && (MIN_PAGE_SIZE..=MAX_PAGE_SIZE).contains(&ps)
}

/// The `0A000` check on a page size an image is built at: a power of two in
/// `[MIN_PAGE_SIZE, MAX_PAGE_SIZE]` (format.md *Page model*), and at least the encrypted minimum
/// when the image is encrypted. [`crate::Database::create`] runs it before choosing a backing, so
/// an in-memory database refuses the same sizes a file does (api.md §2.1).
pub(crate) fn check_page_size(ps: usize, encrypted: bool) -> Result<()> {
    if ps < MIN_PAGE_SIZE || (encrypted && ps < crate::crypto::MIN_PAGE_SIZE) {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "page size too small for the format",
        ));
    }
    if ps > MAX_PAGE_SIZE {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "page size too large for the format",
        ));
    }
    if !ps.is_power_of_two() {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "page size must be a power of two",
        ));
    }
    Ok(())
}
// `page_type` 1 was the catalog chain's page through v55; v56 retires it (the catalog is a tree).
/// `page_type` for a B-tree leaf node.
const PAGE_LEAF: u8 = 2;
/// `page_type` for a B-tree interior node.
const PAGE_INTERIOR: u8 = 3;
/// `page_type` for an overflow page — a slab of an out-of-line (external) value's payload, chained
/// by `next_page` (spec/design/large-values.md §4/§12). Large values spill here so their record
/// stays ≤ `RECORD_MAX`.
const PAGE_OVERFLOW: u8 = 4;
/// `page_type` for a **free-list** page (v25 — spec/fileformat/format.md *Free-list page*): an
/// ordinary body page whose payload is `item_count` big-endian `u32` free page indices, chained by
/// `next_page`. Persists the free-list so open reads it directly (meta offset 28 → the chain head)
/// instead of reconstructing it by walking every leaf.
pub(crate) const PAGE_FREELIST: u8 = 7;

/// Value-codec presence tags beyond `0x00` present-inline-plain / `0x01` NULL
/// (spec/design/large-values.md §12/§13; spec/fileformat/format.md "Large values"):
/// `0x02` external-plain — the body is a fixed pointer (`u32 first_page` + `u32 payload_len`)
/// into an overflow chain; `0x03` inline-compressed — `u32 raw_len` + `u16 comp_len` + the
/// LZ4 block (lz4.md); `0x04` external-compressed — `u32 first_page` + `u32 stored_len` +
/// `u32 raw_len`, the chain carrying the COMPRESSED block.
const TAG_EXTERNAL: u8 = 0x02;
const TAG_INLINE_COMP: u8 = 0x03;
const TAG_EXTERNAL_COMP: u8 = 0x04;
/// On-disk size of an external-plain pointer in a record: `tag(1) + first_page(u32) + len(u32)`.
const EXTERNAL_PTR_LEN: usize = 1 + 4 + 4;
/// In-record overhead of the inline-compressed form: `tag(1) + raw_len(u32) + comp_len(u16)`.
const INLINE_COMP_OVERHEAD: usize = 1 + 4 + 2;
/// On-disk size of an external-compressed pointer: `tag + first_page + stored_len + raw_len`.
const EXTERNAL_COMP_PTR_LEN: usize = 1 + 4 + 4 + 4;
/// Content payloads below this many bytes are never fed to the LZ4 encoder (header overhead
/// dominates; PostgreSQL pglz's default min_input_size — large-values.md §13).
const S_COMPRESS: usize = 32;
/// Catalog root page index of a *fresh empty* database (pages 0,1 are the meta slots). The catalog
/// root is **relocatable** thereafter — a reader follows `meta.root_page`, never assumes `2`.
pub(crate) const ROOT_PAGE: u32 = 2;

/// A scalar typmod's three catalog parts — the `numeric(p,s)`, the `varchar(n)` length, and the
/// temporal precision / qualifier — as a column, field, or domain carries them. For an array type
/// they are its element's (spec/design/array.md §13). A type reference packs them into one `i32`
/// (format.md *Type reference*, v74).
pub(crate) type TypmodParts = (Option<DecimalTypmod>, Option<u32>, Option<TemporalTypmod>);

/// Append an array's **element type reference** (spec/design/array.md §3, format.md *Type
/// reference*): a composite's (14) or enum's (21) name, else the element's scalar reference (26)
/// with its typmod — `tm` for a preloaded element (array.md §13), a host element's own (its
/// reference's). A nested array element is rejected (multidimensionality is a value property, not
/// array-of-array — §2).
fn push_array_element_type(out: &mut Vec<u8>, w: DirWriter<'_>, elem: &Type, tm: TypmodParts) {
    match elem {
        Type::Scalar(_) | Type::Host(_) => w.type_ref(out, elem, tm),
        Type::Composite(r) => push_named_type(out, 14, &r.name),
        // An enum element (v57): type code 21 + the enum type's name (enum.md §4).
        Type::Enum(r) => push_named_type(out, 21, &r.name),
        Type::Array(_) => {
            unreachable!("nested array element (array-of-array) is not a jed type — §2")
        }
        Type::Range(_) => {
            unreachable!("array-of-range is not storable yet (range columns land in R2)")
        }
        Type::Record(_) => unreachable!("an anonymous record is never stored (composite.md §1)"),
    }
}

/// Append `code ‖ u16 name_len ‖ name` — a by-name type reference (composite 14, enum 21, domain 22).
fn push_named_type(out: &mut Vec<u8>, code: u8, name: &str) {
    out.push(code);
    out.extend_from_slice(&(name.len() as u16).to_be_bytes());
    out.extend_from_slice(name.as_bytes());
}

/// Decode an array element reference that may name a **domain** (code 22, v58 — domain.md §7):
/// `Ok((placeholder, Some(name), none))` for a domain element, whose erased type (and typmod) the
/// loader fills in.
fn read_array_element_decl(
    buf: &[u8],
    pos: &mut usize,
    ld: &mut TypeDirLoad,
) -> Result<(Type, Option<String>, TypmodParts)> {
    if buf.get(*pos) == Some(&22) {
        *pos += 1;
        let name = read_string(buf, pos)?;
        return Ok((
            Type::Scalar(ScalarType::Int32),
            Some(name),
            (None, None, None),
        ));
    }
    let (elem, tm) = read_array_element_type(buf, pos, ld)?;
    Ok((elem, None, tm))
}

/// Decode an array's element type reference and its element typmod (inverse of
/// [`push_array_element_type`]).
fn read_array_element_type(
    buf: &[u8],
    pos: &mut usize,
    ld: &mut TypeDirLoad,
) -> Result<(Type, TypmodParts)> {
    match read_u8(buf, pos)? {
        14 => Ok((
            Type::Composite(crate::types::CompositeRef {
                name: read_string(buf, pos)?,
            }),
            (None, None, None),
        )),
        21 => Ok((
            Type::Enum(crate::types::EnumRef {
                name: read_string(buf, pos)?,
            }),
            (None, None, None),
        )),
        TYPE_REF_SCALAR => ld.read_type(buf, pos),
        _ => Err(corrupt("invalid array element type reference")),
    }
}

/// Append a range's **element type reference** (spec/design/ranges.md §3): the scalar reference of
/// one of the six range subtypes (`i32`/`i64`/`decimal`/`timestamp`/`timestamptz`/`date`), with no
/// typmod — `numrange`'s element is the *unconstrained* `decimal`. The reference identifies which of
/// the six ranges the column is.
fn push_range_element_type(out: &mut Vec<u8>, w: DirWriter<'_>, elem: &Type) {
    match elem {
        // A range subtype: a scalar, or a built-in's entry (builtin-registration.md §7 step 6c
        // item 5).
        Type::Scalar(_) | Type::Host(_) => w.type_ref(out, elem, (None, None, None)),
        _ => unreachable!("a range element is always a range subtype (ranges.md §2)"),
    }
}

/// Decode a range's element type reference (inverse of [`push_range_element_type`]): one of the
/// six range subtypes with no typmod (else `XX001`).
fn read_range_element_type(buf: &[u8], pos: &mut usize, ld: &mut TypeDirLoad) -> Result<Type> {
    if read_u8(buf, pos)? != TYPE_REF_SCALAR {
        return Err(corrupt("invalid range element type reference"));
    }
    ld.read_range_element(buf, pos)
}

const CRC32_IEEE_POLYNOMIAL: u32 = 0xEDB8_8320;

/// Derive the eight slicing tables from the format's reflected CRC-32/IEEE polynomial. These are
/// implementation machinery, not duplicated format data: the polynomial and checksum parameters
/// remain canonical in `spec/fileformat/format.md`.
const fn crc32_tables() -> [[u32; 256]; 8] {
    let mut tables = [[0u32; 256]; 8];
    let mut i = 0;
    while i < 256 {
        let mut crc = i as u32;
        let mut bit = 0;
        while bit < 8 {
            let mask = (crc & 1).wrapping_neg();
            crc = (crc >> 1) ^ (CRC32_IEEE_POLYNOMIAL & mask);
            bit += 1;
        }
        tables[0][i] = crc;
        i += 1;
    }

    let mut slice = 1;
    while slice < 8 {
        i = 0;
        while i < 256 {
            let crc = tables[slice - 1][i];
            tables[slice][i] = (crc >> 8) ^ tables[0][(crc & 0xFF) as usize];
            i += 1;
        }
        slice += 1;
    }
    tables
}

const CRC32_TABLES: [[u32; 256]; 8] = crc32_tables();

/// Fold `data` into a running, unfinalized CRC-32/IEEE register with safe slicing-by-8. The
/// eight-byte word is little-endian because this is the reflected form of the polynomial; explicit
/// byte assembly keeps the result independent of host byte order.
fn crc32_update(mut crc: u32, data: &[u8]) -> u32 {
    let mut offset = 0;
    while data.len() - offset >= 8 {
        let first = crc
            ^ u32::from_le_bytes([
                data[offset],
                data[offset + 1],
                data[offset + 2],
                data[offset + 3],
            ]);
        let second = u32::from_le_bytes([
            data[offset + 4],
            data[offset + 5],
            data[offset + 6],
            data[offset + 7],
        ]);
        crc = CRC32_TABLES[7][(first & 0xFF) as usize]
            ^ CRC32_TABLES[6][((first >> 8) & 0xFF) as usize]
            ^ CRC32_TABLES[5][((first >> 16) & 0xFF) as usize]
            ^ CRC32_TABLES[4][(first >> 24) as usize]
            ^ CRC32_TABLES[3][(second & 0xFF) as usize]
            ^ CRC32_TABLES[2][((second >> 8) & 0xFF) as usize]
            ^ CRC32_TABLES[1][((second >> 16) & 0xFF) as usize]
            ^ CRC32_TABLES[0][(second >> 24) as usize];
        offset += 8;
    }
    for &byte in &data[offset..] {
        crc = (crc >> 8) ^ CRC32_TABLES[0][((crc ^ u32::from(byte)) & 0xFF) as usize];
    }
    crc
}

// A 128-bit block is a polynomial in reflected bit order. If T advances
// the CRC by one zero bit, bit i contributes T^(-i) of the low bit.
// To fold a block forward D bits, multiply its low and high words by
// T^D(1) and T^(D-64)(1), respectively, without carries. XOR the products
// into the destination block. Final reduction uses the portable code.
#[cfg(target_arch = "x86_64")]
mod crc_fold {
    use std::arch::x86_64::*;

    const fn advance(bits: usize) -> i64 {
        let mut v = 1u32;
        let mut i = 0;
        while i < bits {
            v = (v >> 1) ^ (super::CRC32_IEEE_POLYNOMIAL & (v & 1).wrapping_neg());
            i += 1;
        }
        v as i64
    }

    #[target_feature(enable = "pclmulqdq")]
    fn load(bytes: &[u8]) -> __m128i {
        let lo = i64::from_le_bytes(bytes[..8].try_into().unwrap());
        let hi = i64::from_le_bytes(bytes[8..16].try_into().unwrap());
        _mm_set_epi64x(hi, lo)
    }

    #[target_feature(enable = "pclmulqdq")]
    fn fold(a: __m128i, k: __m128i, b: __m128i) -> __m128i {
        let lo = _mm_clmulepi64_si128::<0x00>(a, k);
        let hi = _mm_clmulepi64_si128::<0x11>(a, k);
        _mm_xor_si128(b, _mm_xor_si128(lo, hi))
    }

    #[target_feature(enable = "pclmulqdq")]
    pub(super) fn update(crc: u32, data: &[u8]) -> u32 {
        const STRIDE_LO: i64 = advance(512);
        const STRIDE_HI: i64 = advance(448);
        const NEXT_LO: i64 = advance(128);
        const NEXT_HI: i64 = advance(64);

        let stride = _mm_set_epi64x(STRIDE_HI, STRIDE_LO);
        let next = _mm_set_epi64x(NEXT_HI, NEXT_LO);
        let mut blocks = data.chunks_exact(64);
        let first = blocks.next().unwrap();
        let mut a = _mm_xor_si128(load(first), _mm_cvtsi32_si128(crc as i32));
        let mut b = load(&first[16..]);
        let mut c = load(&first[32..]);
        let mut d = load(&first[48..]);
        for block in blocks.by_ref() {
            a = fold(a, stride, load(block));
            b = fold(b, stride, load(&block[16..]));
            c = fold(c, stride, load(&block[32..]));
            d = fold(d, stride, load(&block[48..]));
        }
        let mut last = fold(fold(fold(a, next, b), next, c), next, d);
        let mut tail = blocks.remainder();
        while tail.len() >= 16 {
            last = fold(last, next, load(tail));
            tail = &tail[16..];
        }
        let lo = _mm_cvtsi128_si64(last).to_le_bytes();
        let hi = _mm_cvtsi128_si64(_mm_srli_si128::<8>(last)).to_le_bytes();
        let crc = super::crc32_update(super::crc32_update(0, &lo), &hi);
        super::crc32_update(crc, tail)
    }
}

/// Extend a finalized standard CRC-32/IEEE checksum. `crc32_extend(crc32_extend(0, a), b)` equals
/// the checksum of `a ‖ b`, matching the public composition convention used by Go and Node.
pub(crate) fn crc32_extend(crc: u32, data: &[u8]) -> u32 {
    #[cfg(target_arch = "x86_64")]
    if data.len() >= 128 && std::is_x86_feature_detected!("pclmulqdq") {
        // SAFETY: the only extra CPU feature required is checked above.
        // No pointer operations or alignment requirements (pager.md §2).
        return !unsafe { crc_fold::update(!crc, data) };
    }
    !crc32_update(!crc, data)
}

/// CRC-32/IEEE (reflected, poly 0xEDB88320, init/final 0xFFFFFFFF) — the standard zlib CRC32.
/// Pinned by the vector `crc32("123456789") == 0xCBF43926`. Also the collation `.coll` artifact's
/// `content_hash` (spec/collation/README.md §3), hence `pub`.
pub fn crc32_ieee(data: &[u8]) -> u32 {
    crc32_extend(0, data)
}

pub(crate) fn meta_crc(page: &[u8]) -> u32 {
    crc32_extend(crc32_extend(0, &page[..32]), &page[36..])
}

/// The per-page checksum (v7, spec/fileformat/format.md *Page header*): CRC-32/IEEE over a body
/// page's bytes **excluding its own 4-byte `crc32` field** at `[12, 16)` — i.e. `[0, 12)` then
/// `[16, page_size)`, covering the header, payload, and zero-fill tail. `make_page` writes it;
/// `parse_page` re-verifies it (mismatch → `XX001`). `page` is one full page (`page_size` bytes).
pub(crate) fn page_crc(page: &[u8]) -> u32 {
    crc32_extend(crc32_extend(0, &page[0..12]), &page[PAGE_HEADER..])
}

/// The value codec (spec/fileformat/format.md): a 1-byte presence tag (`0x01` = NULL),
/// then the type's present-value body. Integers reuse the order-preserving key encoding;
/// `text` is where the seam diverges — a stored text value needs no ordering, so it is a
/// varint byte-length + UTF-8 bytes (collation `C`, verbatim; [`encode_varbytes`]). `boolean`
/// is a single `bool-byte` body — `0x00` false, `0x01` true (types.md §9).
/// A **composite** value (spec/design/composite.md §4) is the shared presence tag then a body of
/// `null-bitmap ‖ each present field's value-codec body` (no per-field tag — the bitmap carries
/// presence): see [`encode_composite_body`]. Recurses for nested composites.
/// The present encoding of a varbytes value — text, bpchar, bytea, json, jsonpath, or a varbytes host
/// value: the tag, then its varbytes body.
fn encode_varbytes(b: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(1 + MAX_VARBYTES_LEN + b.len());
    out.push(0x00); // present
    push_varbytes(&mut out, b);
    out
}

/// Append a varbytes body: its byte length as a varint, then the bytes (format.md *Value codec*, v94).
pub(crate) fn push_varbytes(out: &mut Vec<u8>, b: &[u8]) {
    write_uvarint(out, b.len() as u64);
    out.extend_from_slice(b);
}

/// The longest length prefix of a varbytes body: a `u32` in LEB128.
const MAX_VARBYTES_LEN: usize = 5;

/// The payload range of the varbytes body at `buf[pos..]`. `None` for a truncated body, or a length
/// that is over a `u32` or not the shortest encoding: equal values have equal bodies, which the
/// encoded-span filters rely on.
pub(crate) fn varbytes_span(buf: &[u8], pos: usize) -> Option<std::ops::Range<usize>> {
    let rest = buf.get(pos..)?;
    let mut n = 0u64;
    for (i, &b) in rest.iter().take(MAX_VARBYTES_LEN).enumerate() {
        n |= u64::from(b & 0x7f) << (7 * i);
        if b & 0x80 != 0 {
            continue;
        }
        let start = pos + i + 1;
        if (b == 0 && i > 0) || n > (buf.len() - start) as u64 || n > u64::from(u32::MAX) {
            return None;
        }
        return Some(start..start + n as usize);
    }
    None
}

/// Read the varbytes body at `pos`: its payload, or `XX001` when it is malformed.
fn take_varbytes<'a>(buf: &'a [u8], pos: &mut usize) -> Result<&'a [u8]> {
    let span =
        varbytes_span(buf, *pos).ok_or_else(|| corrupt("malformed or truncated value length"))?;
    *pos = span.end;
    Ok(&buf[span])
}

/// The content payload of an inline-deferred value's body: a string's without its length, which only
/// one read back from a spill file carries (`bare` is false), and any other body whole.
pub(crate) fn inline_payload<'a>(ty: &ColType, body: &'a [u8], bare: bool) -> &'a [u8] {
    if bare || !string_payload(ty) {
        return body;
    }
    varbytes_span(body, 0)
        .filter(|s| s.end == body.len())
        .map_or(&[], |s| &body[s])
}

/// A buffer for a fixed-width slot of width `w` ([`PaxDirs::slot`]): the caller's 16 bytes, or `wide`
/// grown to `w` for a wider column (a `bytes(n)` host column with `n > 16`, host-types.md §8).
pub(crate) fn slot_buf<'a>(
    small: &'a mut [u8; 16],
    wide: &'a mut Vec<u8>,
    w: usize,
) -> &'a mut [u8] {
    if w <= small.len() {
        small
    } else {
        wide.resize(w, 0);
        wide
    }
}

/// A host value's value-codec encoding: the built-in value of its class (host-types.md §8) — an
/// integer class's as the integer of its width, a `bool` value as a `boolean`, a `bytes(n)` body as
/// its `n` bytes with no length prefix (as a `uuid`'s 16 are), a `varbytes` body as a `bytea`.
fn encode_host(e: &crate::host_type::HostUse, v: &Value) -> Vec<u8> {
    match v {
        // A float, decimal, interval or jsonb class's value: the built-in value of its class
        // (builtin-registration.md §7 step 6c item 6d).
        Value::Host(h) if let Some(c) = h.carried() => encode_scalar(e.carrier(), &c),
        Value::Host(h) => match h.as_int() {
            Some(n) => encode_scalar(e.carrier(), &Value::Int(n)),
            None if h.as_bool().is_some() => {
                encode_scalar(ScalarType::Bool, &Value::Bool(h.as_bool() == Some(true)))
            }
            None if e.bytes_width().is_some() => {
                let mut out = Vec::with_capacity(1 + h.body().len());
                out.push(0x00); // present
                out.extend_from_slice(h.body());
                out
            }
            None => encode_scalar(ScalarType::CarrierVarbytes, v),
        },
        _ => encode_scalar(e.carrier(), v),
    }
}

/// A host column's constant default as the table entry stores it (host-types.md §8, v68): the
/// value codec of the column's class, as [`encode_host`] writes a row's value — read from the
/// recorded layout, so an unbound type encodes the same bytes.
fn encode_host_default(layout: crate::host_type::HostLayout, v: &Value) -> Vec<u8> {
    match v {
        Value::Host(h) if let Some(c) = h.carried() => encode_scalar(layout.carrier(), &c),
        Value::Host(h) => match h.as_int() {
            Some(n) => encode_scalar(layout.carrier(), &Value::Int(n)),
            None if h.as_bool().is_some() => {
                encode_scalar(ScalarType::Bool, &Value::Bool(h.as_bool() == Some(true)))
            }
            None if layout.bytes_width().is_some() => {
                let mut out = Vec::with_capacity(1 + h.body().len());
                out.push(0x00); // present
                out.extend_from_slice(h.body());
                out
            }
            None => encode_scalar(
                ScalarType::CarrierVarbytes,
                &Value::Bytea(h.body().to_vec()),
            ),
        },
        Value::Bytea(b) if layout.bytes_width().is_some() => {
            // A default read back while its type was unbound keeps the class's carrier value.
            let mut out = Vec::with_capacity(1 + b.len());
            out.push(0x00); // present
            out.extend_from_slice(b);
            out
        }
        Value::Bytea(_) => encode_scalar(ScalarType::CarrierVarbytes, v),
        _ => encode_scalar(layout.carrier(), v),
    }
}

pub(crate) fn encode_value(ty: &ColType, v: &Value) -> Vec<u8> {
    match ty {
        ColType::Scalar(s) => encode_scalar(*s, v),
        ColType::Host(e) => match e.slot {
            // A decimal_io host column's numeric(p,s) slot (v89).
            Some(s) => encode_fixed_decimal(s.width, s.scale, v),
            None => encode_host(e, v),
        },
        ColType::FixedDecimal { width, scale } => encode_fixed_decimal(*width, *scale, v),
        ColType::Composite { fields, .. } => match v {
            Value::Null => vec![0x01],
            Value::Composite(vals) => {
                let mut out = vec![0x00]; // present
                out.extend_from_slice(&encode_composite_body(fields, vals));
                out
            }
            _ => panic!("BUG: a non-composite value in a composite column"),
        },
        ColType::Array(elem) => match v {
            Value::Null => vec![0x01],
            Value::Array(arr) => {
                let mut out = vec![0x00]; // present
                out.extend_from_slice(&encode_array_body(elem, arr));
                out
            }
            _ => panic!("BUG: a non-array value in an array column"),
        },
        ColType::Range(elem) => match v {
            Value::Null => vec![0x01],
            Value::Range(rv) => {
                let mut out = vec![0x00]; // present
                out.extend_from_slice(&encode_range_body(elem, rv));
                out
            }
            _ => panic!("BUG: a non-range value in a range column"),
        },
        // An enum value (format.md v57): `sort_key_len u8 ‖ sort key` behind the presence tag.
        ColType::Enum(_) => match v {
            Value::Null => vec![0x01],
            Value::Enum(e) => {
                let mut out = Vec::with_capacity(2 + e.sort_key.len());
                out.push(0x00); // present
                out.push(e.sort_key.len() as u8);
                out.extend_from_slice(&e.sort_key);
                out
            }
            _ => panic!("BUG: a non-enum value in an enum column"),
        },
    }
}

/// A range value's **body** (after the `0x00` present tag, spec/design/ranges.md §4): a single
/// `flags u8` then the present bound bodies. The flags bits are `EMPTY` (0), `LB_INF` (1),
/// `UB_INF` (2), `LB_INC` (3), `UB_INC` (4); bits 5–7 are reserved 0. An empty range is the lone
/// flags byte `0x01` (no bounds follow). Otherwise a finite lower bound (`!LB_INF`) then a finite
/// upper bound (`!UB_INF`) each contribute the element's value-codec body **minus the presence
/// tag** (the same tag-byte+body split array/composite use). The stored value is canonical (§4) —
/// canonicalization happens at parse/cast, not here.
pub(crate) fn encode_range_body(elem: &ColType, rv: &RangeVal) -> Vec<u8> {
    if rv.empty {
        return vec![0x01]; // RANGE_EMPTY
    }
    let mut flags = 0u8;
    if rv.lower.is_none() {
        flags |= 0x02; // LB_INF
    }
    if rv.upper.is_none() {
        flags |= 0x04; // UB_INF
    }
    if rv.lower_inc {
        flags |= 0x08; // LB_INC
    }
    if rv.upper_inc {
        flags |= 0x10; // UB_INC
    }
    let mut out = vec![flags];
    if let Some(lo) = &rv.lower {
        out.extend_from_slice(&encode_value(elem, lo)[1..]); // body only (no presence tag)
    }
    if let Some(hi) = &rv.upper {
        out.extend_from_slice(&encode_value(elem, hi)[1..]);
    }
    out
}

/// An array value's **body** (after the `0x00` present tag, spec/design/array.md §4):
/// `ndim u8 ‖ flags u8 ‖ per-dim (len u32 BE, lb i32 BE) ‖ [null_bitmap if HAS_NULLS] ‖ element
/// bodies`. An empty array is `ndim = 0` (no dims/bitmap/elements); otherwise `ndim` is the
/// dimension count and each dimension records its length and lower bound (multidim + custom lower
/// bounds — spec/design/array.md §12). The bitmap (MSB-first, like composite) is present iff any
/// element is NULL (the `HAS_NULLS` flag bit); a NULL element contributes zero body bytes, a
/// present element its value-codec body minus the presence tag (row-major).
fn encode_array_body(elem: &ColType, arr: &ArrayVal) -> Vec<u8> {
    let mut out = Vec::new();
    if arr.elements.is_empty() {
        out.push(0); // ndim = 0 (empty array)
        out.push(0); // flags
        return out;
    }
    let has_nulls = arr.elements.iter().any(|e| matches!(e, Value::Null));
    out.push(arr.ndim() as u8);
    out.push(if has_nulls { 0x01 } else { 0x00 }); // flags: bit 0 = HAS_NULLS
    for d in 0..arr.ndim() {
        out.extend_from_slice(&(arr.dims[d] as u32).to_be_bytes()); // dim length
        out.extend_from_slice(&arr.lbounds[d].to_be_bytes()); // lower bound (i32 BE)
    }
    if has_nulls {
        let nbytes = arr.elements.len().div_ceil(8);
        let mut bitmap = vec![0u8; nbytes];
        for (i, e) in arr.elements.iter().enumerate() {
            if matches!(e, Value::Null) {
                bitmap[i / 8] |= 0x80 >> (i % 8);
            }
        }
        out.extend_from_slice(&bitmap);
    }
    for e in &arr.elements {
        if !matches!(e, Value::Null) {
            out.extend_from_slice(&encode_value(elem, e)[1..]); // body only (no presence tag)
        }
    }
    out
}

/// A composite value's **body** (after the `0x00` present tag, spec/design/composite.md §4): a null
/// bitmap of `ceil(field_count/8)` bytes (MSB-first — field *i* is bit `0x80 >> (i%8)` of byte
/// `i/8`; a set bit = NULL) followed by each **present** field's value-codec body in declaration
/// order. A NULL field contributes zero body bytes; a present field's body is its `encode_value`
/// minus the leading presence tag (a nested composite recurses).
fn encode_composite_body(fields: &[ColField], vals: &[Value]) -> Vec<u8> {
    let nbytes = fields.len().div_ceil(8);
    let mut bitmap = vec![0u8; nbytes];
    let mut bodies = Vec::new();
    for (i, (f, val)) in fields.iter().zip(vals.iter()).enumerate() {
        if matches!(val, Value::Null) {
            bitmap[i / 8] |= 0x80 >> (i % 8);
        } else {
            bodies.extend_from_slice(&encode_value(&f.ty, val)[1..]);
        }
    }
    bitmap.extend_from_slice(&bodies);
    bitmap
}

// --- jsonb value codec (the tagged-node tree, spec/design/json.md §2) -------------------------
//
// A `jsonb` value's BODY (after the `0x00` present tag) is a self-delimiting depth-first
// serialization of the canonical node tree: every node leads with a one-byte tag (low nibble =
// kind, high nibble = flags, reserved 0). Like array/range, there is NO outer length prefix — the
// tree walks itself, so a large `jsonb` body rides the large-value overflow + LZ4 path opaquely
// (§2). The node tags are NTAG_* below; counts/string lengths are an unsigned LEB128 varint
// (§2.2's single-byte examples). A `json` value's body is the text VERBATIM, length-prefixed
// exactly like `text` (§4).

const NTAG_NULL: u8 = 0x0;
const NTAG_FALSE: u8 = 0x1;
const NTAG_TRUE: u8 = 0x2;
const NTAG_NUMBER: u8 = 0x3;
const NTAG_STRING: u8 = 0x4;
const NTAG_STRING_DICT: u8 = 0x5; // reserved — the dictionary door (§3); a reader rejects it XX001
const NTAG_ARRAY: u8 = 0x6;
const NTAG_OBJECT: u8 = 0x7;

/// Append an unsigned LEB128 varint (7 bits/byte, high bit = continuation) — the count/length codec
/// for the `jsonb` node bodies (spec/design/json.md §2.1).
fn write_uvarint(out: &mut Vec<u8>, mut v: u64) {
    loop {
        let byte = (v & 0x7f) as u8;
        v >>= 7;
        if v == 0 {
            out.push(byte);
            return;
        }
        out.push(byte | 0x80);
    }
}

/// Read an unsigned LEB128 varint (inverse of [`write_uvarint`]). `XX001` on a truncated or
/// over-64-bit value.
fn read_uvarint(buf: &[u8], pos: &mut usize) -> Result<u64> {
    let mut result: u64 = 0;
    let mut shift = 0u32;
    loop {
        let byte = read_u8(buf, pos)?;
        if shift >= 64 || (shift == 63 && byte > 1) {
            return Err(corrupt("jsonb varint overflows u64"));
        }
        result |= ((byte & 0x7f) as u64) << shift;
        if byte & 0x80 == 0 {
            return Ok(result);
        }
        shift += 7;
    }
}

/// A decimal value's BODY (no presence tag): `flags(sign) ‖ u16 scale ‖ u16 ndigits ‖ groups`
/// (base-10⁴, MS-first) — the `NTAG_NUMBER` payload and the inverse of [`decode_decimal_body`].
fn encode_decimal_body(d: &Decimal, out: &mut Vec<u8>) {
    let (neg, scale, groups) = d.to_codec();
    out.push(if neg { 1 } else { 0 });
    out.extend_from_slice(&(scale as u16).to_be_bytes());
    out.extend_from_slice(&(groups.len() as u16).to_be_bytes());
    for g in groups {
        out.extend_from_slice(&g.to_be_bytes());
    }
}

/// Serialize a `jsonb` node tree into `out` (the body bytes — spec/design/json.md §2.1). Object
/// members are already in canonical key order (the canonicalizer's invariant); each member's key is
/// itself a string node (`NTAG_STRING`), so the dictionary door covers keys and values uniformly.
fn encode_jsonb_body(node: &JsonNode, out: &mut Vec<u8>) {
    match node {
        JsonNode::Null => out.push(NTAG_NULL),
        JsonNode::Bool(false) => out.push(NTAG_FALSE),
        JsonNode::Bool(true) => out.push(NTAG_TRUE),
        JsonNode::Number(d) => {
            out.push(NTAG_NUMBER);
            encode_decimal_body(d, out);
        }
        JsonNode::String(s) => {
            out.push(NTAG_STRING);
            write_uvarint(out, s.len() as u64);
            out.extend_from_slice(s.as_bytes());
        }
        JsonNode::Array(elems) => {
            out.push(NTAG_ARRAY);
            write_uvarint(out, elems.len() as u64);
            for e in elems {
                encode_jsonb_body(e, out);
            }
        }
        JsonNode::Object(members) => {
            out.push(NTAG_OBJECT);
            write_uvarint(out, members.len() as u64);
            for (k, v) in members {
                out.push(NTAG_STRING);
                write_uvarint(out, k.len() as u64);
                out.extend_from_slice(k.as_bytes());
                encode_jsonb_body(v, out);
            }
        }
    }
}

/// A `jsonb` value from its stored content payload, the tagged-node tree body (spec/design/json.md
/// §2; large-values.md §12).
pub(crate) fn jsonb_from_payload(payload: &[u8]) -> Result<Value> {
    let mut pos = 0usize;
    Ok(Value::Jsonb(decode_jsonb_body(
        payload,
        &mut pos,
        DecodeMode::Construct,
    )?))
}

/// Deserialize a `jsonb` node from `buf` at `pos` (inverse of [`encode_jsonb_body`]). A nonzero
/// flag nibble, the reserved `NTAG_STRING_DICT` (no dictionary slice yet), or an unknown kind is
/// `XX001` data_corrupted (spec/design/json.md §3.1/§6.3). In [`DecodeMode::Skip`] the tree is
/// walked identically (every tag / varint / recursion) but no [`JsonNode`] is built — the
/// returned node is an unobserved placeholder, discarded by the caller (lazy-record.md §6).
fn decode_jsonb_body(buf: &[u8], pos: &mut usize, mode: DecodeMode) -> Result<JsonNode> {
    decode_jsonb_node(buf, pos, mode, 0)
}

/// [`decode_jsonb_body`] at container nesting `depth`. A conformant engine never writes a body
/// deeper than [`json::MAX_JSON_DEPTH`], so entering a deeper container is `XX001` — checked
/// BEFORE recursing, which bounds this decoder's own native recursion (spec/design/json.md §6.4).
fn decode_jsonb_node(
    buf: &[u8],
    pos: &mut usize,
    mode: DecodeMode,
    depth: usize,
) -> Result<JsonNode> {
    let tag = read_u8(buf, pos)?;
    if tag & 0xf0 != 0 {
        return Err(corrupt("jsonb node tag has a reserved flag bit set"));
    }
    match tag & 0x0f {
        x if x == NTAG_NULL => Ok(JsonNode::Null),
        x if x == NTAG_FALSE => Ok(JsonNode::Bool(false)),
        x if x == NTAG_TRUE => Ok(JsonNode::Bool(true)),
        x if x == NTAG_NUMBER => match decode_decimal_body(buf, pos, mode)? {
            Value::Decimal(d) => Ok(JsonNode::Number(d)),
            // Skip mode advanced the decimal body without building it; the placeholder node is
            // discarded by the caller (lazy-record.md §6).
            _ => Ok(JsonNode::Null),
        },
        x if x == NTAG_STRING => Ok(match decode_jsonb_string(buf, pos, mode)? {
            Some(s) => JsonNode::String(s),
            None => JsonNode::Null, // skip-mode placeholder
        }),
        x if x == NTAG_STRING_DICT => Err(corrupt(
            "jsonb string-dictionary reference before the dictionary slice",
        )),
        x if x == NTAG_ARRAY => {
            let depth = jsonb_descend(depth)?;
            let count = read_uvarint(buf, pos)? as usize;
            let mut elems = if mode.constructs() {
                Vec::with_capacity(count.min(1024))
            } else {
                Vec::new()
            };
            for _ in 0..count {
                let e = decode_jsonb_node(buf, pos, mode, depth)?;
                if mode.constructs() {
                    elems.push(e);
                }
            }
            Ok(JsonNode::Array(elems))
        }
        x if x == NTAG_OBJECT => {
            let depth = jsonb_descend(depth)?;
            let count = read_uvarint(buf, pos)? as usize;
            let mut members = if mode.constructs() {
                Vec::with_capacity(count.min(1024))
            } else {
                Vec::new()
            };
            for _ in 0..count {
                // Each member's key is a string node (NTAG_STRING / reserved NTAG_STRING_DICT).
                let ktag = read_u8(buf, pos)?;
                if ktag & 0xf0 != 0 {
                    return Err(corrupt("jsonb object key tag has a reserved flag bit set"));
                }
                let key = match ktag & 0x0f {
                    x if x == NTAG_STRING => decode_jsonb_string(buf, pos, mode)?,
                    x if x == NTAG_STRING_DICT => {
                        return Err(corrupt(
                            "jsonb string-dictionary reference before the dictionary slice",
                        ));
                    }
                    _ => return Err(corrupt("jsonb object key is not a string node")),
                };
                let val = decode_jsonb_node(buf, pos, mode, depth)?;
                if mode.constructs() {
                    // Construct mode always yields a key (skip returns None and is never here).
                    members.push((key.expect("construct mode yields a jsonb key"), val));
                }
            }
            Ok(JsonNode::Object(members))
        }
        _ => Err(corrupt("unknown jsonb node tag")),
    }
}

/// Enter one `jsonb` container level while decoding: the new depth, or `XX001` past
/// [`json::MAX_JSON_DEPTH`] (spec/design/json.md §6.4 gate 3).
fn jsonb_descend(depth: usize) -> Result<usize> {
    if depth >= json::MAX_JSON_DEPTH {
        return Err(corrupt(&format!(
            "jsonb nesting depth exceeds the maximum of {}",
            json::MAX_JSON_DEPTH
        )));
    }
    Ok(depth + 1)
}

/// Read a `NTAG_STRING` payload (`varint len ‖ UTF-8 bytes`) after its tag has been consumed.
/// [`DecodeMode::Skip`] advances past the bytes and returns `None` (no `String` built, no UTF-8
/// validation — lazy-record.md §6); `Construct` returns `Some(string)`.
fn decode_jsonb_string(buf: &[u8], pos: &mut usize, mode: DecodeMode) -> Result<Option<String>> {
    let len = read_uvarint(buf, pos)? as usize;
    let bytes = take(buf, pos, len)?;
    if !mode.constructs() {
        return Ok(None);
    }
    let s = String::from_utf8(bytes.to_vec()).map_err(|_| corrupt("non-UTF-8 jsonb string"))?;
    Ok(Some(s))
}

/// The integer type whose body a 2-, 4- or 8-byte fixed-width decimal slot shares (format.md v51).
fn fixed_decimal_int(width: u8) -> ScalarType {
    match width {
        2 => ScalarType::Int16,
        4 => ScalarType::Int32,
        _ => ScalarType::Int64,
    }
}

/// A `width`-byte fixed-width decimal slot's body for unscaled integer `u` (format.md v51/v61):
/// the integer body of that width — big-endian with the sign bit flipped, the `i16`/`i32`/`i64`
/// bytes and at 16 bytes those of an `i128`. `None` when `u` is outside the width's range.
pub(crate) fn fixed_decimal_body(width: u8, u: i128) -> Option<Vec<u8>> {
    let w = width as usize;
    let bits = 8 * w as u32;
    if bits < 128 && !(-(1i128 << (bits - 1))..(1i128 << (bits - 1))).contains(&u) {
        return None;
    }
    let flipped = (u as u128) ^ (1u128 << (bits - 1));
    Some(flipped.to_be_bytes()[16 - w..].to_vec())
}

/// The unscaled integer a `width`-byte fixed-width decimal slot body holds — the inverse of
/// [`fixed_decimal_body`]. Every bit pattern is a value.
pub(crate) fn fixed_decimal_unscaled(body: &[u8]) -> i128 {
    let bits = 8 * body.len() as u32;
    let raw = body.iter().fold(0u128, |a, &b| a << 8 | u128::from(b));
    if bits == 128 {
        (raw ^ (1u128 << 127)) as i128
    } else {
        raw as i128 - (1i128 << (bits - 1))
    }
}

/// A 16-byte or negative-scale decimal slot's value (format v61), kept out of line so the 2-, 4- and
/// 8-byte read in [`read_inline_body`] stays small.
#[cold]
#[inline(never)]
fn read_wide_or_signed_slot(body: &[u8], scale: i16) -> Decimal {
    Decimal::from_unscaled_i128(fixed_decimal_unscaled(body), i32::from(scale))
}

/// A fixed-width `numeric(p,s)` column's value (spec/fileformat/format.md "Fixed-width column
/// slot"): the presence tag, then the value's unscaled integer at the column's scale in the integer
/// body of the slot's width. The leaf writes the body alone; the tag keeps the [`encode_value`]
/// shape. Store-coercion has already rounded the value to the scale and checked it against the
/// precision, so it always fits — a value that does not reached the codec uncoerced.
///
/// A `decimal`-class host column naming `decimal_io` (v89) holds host values carrying the decimal;
/// the slot is the carried decimal's.
fn encode_fixed_decimal(width: u8, scale: i16, v: &Value) -> Vec<u8> {
    match v {
        Value::Null => vec![0x01],
        Value::Host(h) => match h.carried() {
            Some(d) => encode_fixed_decimal(width, scale, &d),
            None => {
                panic!("BUG: a host value with no decimal stored in a fixed-width decimal slot")
            }
        },
        // The 2-, 4- and 8-byte slots at a non-negative scale (every pre-v61 slot) keep the integer
        // codec's own path.
        Value::Decimal(d) if width <= 8 && scale >= 0 => {
            let int = fixed_decimal_int(width);
            let u = d
                .unscaled_i64(scale as u32)
                .filter(|&u| int.in_range(u))
                .expect("BUG: a decimal outside its column's typmod reached the leaf codec");
            encode_nullable(int, Some(u))
        }
        Value::Decimal(d) => {
            let body = d
                .unscaled_i128(i32::from(scale))
                .and_then(|u| fixed_decimal_body(width, u))
                .expect("BUG: a decimal outside its column's typmod reached the leaf codec");
            let mut out = Vec::with_capacity(1 + body.len());
            out.push(0x00);
            out.extend_from_slice(&body);
            out
        }
        Value::Unfetched(_) => panic!("BUG: unfetched large value in a fixed-width decimal column"),
        other => panic!("BUG: {other:?} stored in a fixed-width decimal column"),
    }
}

/// The scalar value codec (the body of [`encode_value`] for a `ColType::Scalar`).
fn encode_scalar(ty: ScalarType, v: &Value) -> Vec<u8> {
    match v {
        Value::Null => encode_nullable(ty, None),
        Value::Int(n) => encode_nullable(ty, Some(*n)),
        // Timestamps store their i64 microsecond instant via the same fixed-width codec as
        // i64 (the sentinels are ordinary extreme values; spec/design/timestamp.md).
        Value::Timestamp(m) | Value::Timestamptz(m) => encode_nullable(ty, Some(*m)),
        // A date stores its i32 day count via the same fixed-width (4-byte) order-preserving
        // codec as i32 (the sentinels are ordinary extreme values; spec/design/date.md).
        Value::Date(d) => encode_nullable(ty, Some(*d as i64)),
        // A time stores its i64 µs since midnight as a timestamp does (spec/design/time.md §5).
        Value::Time(t) => encode_nullable(ty, Some(*t)),
        Value::Text(s) | Value::Bpchar(s) => encode_varbytes(s.as_bytes()),
        // Bytea: same compact length-prefixed body as text, but the raw bytes verbatim
        // (no UTF-8) — spec/fileformat/format.md.
        Value::Bytea(b) => encode_varbytes(b),
        Value::Host(h) => encode_varbytes(h.body()),
        // Uuid: a fixed 16-byte body, NO length prefix (the first fixed-width non-integer
        // value) — spec/fileformat/format.md.
        Value::Uuid(u) => {
            let mut out = Vec::with_capacity(1 + 16);
            out.push(0x00); // present
            out.extend_from_slice(u);
            out
        }
        // Interval: a fixed 16-byte body — i32 months, i32 days, i64 micros, all big-endian
        // two's-complement (NO sign-flip; this is a value codec, not an order-preserving key)
        // — spec/fileformat/format.md.
        Value::Interval(iv) => {
            let mut out = Vec::with_capacity(1 + 16);
            out.push(0x00); // present
            out.extend_from_slice(&iv.months.to_be_bytes());
            out.extend_from_slice(&iv.days.to_be_bytes());
            out.extend_from_slice(&iv.micros.to_be_bytes());
            out
        }
        Value::Bool(b) => vec![0x00, u8::from(*b)], // present tag + bool-byte (0x00 false, 0x01 true)
        // Float value codec (spec/fileformat/format.md, spec/design/float.md §10): present tag,
        // then the IEEE bytes big-endian (f64 = 8, f32 = 4), no length prefix. The stored
        // bits are VERBATIM for every value EXCEPT NaN: a -0.0 keeps its sign bit and ±Inf/finite
        // keep theirs, but a NaN is canonicalized to the single quiet pattern (0x7FF8…000 /
        // 0x7FC00000). A NaN's payload is core-specific (hardware Inf-Inf is the negative 0xFFF8…),
        // so the codec re-canonicalizes it to keep a stored NaN cross-core byte-identical and stop
        // an exempt/computed NaN contaminating in-contract storage (determinism.md §4). The -0→+0
        // collapse is a comparison/key concern (§3), NOT applied here.
        Value::Float64(f) => {
            let bits = if f.is_nan() {
                0x7ff8_0000_0000_0000_u64
            } else {
                f.to_bits()
            };
            let mut out = Vec::with_capacity(1 + 8);
            out.push(0x00); // present
            out.extend_from_slice(&bits.to_be_bytes());
            out
        }
        Value::Float32(f) => {
            let bits = if f.is_nan() {
                0x7fc0_0000_u32
            } else {
                f.to_bits()
            };
            let mut out = Vec::with_capacity(1 + 4);
            out.push(0x00); // present
            out.extend_from_slice(&bits.to_be_bytes());
            out
        }
        // Decimal value codec (spec/fileformat/format.md): tag, flags (sign), u16 scale,
        // u16 ndigits, then that many big-endian base-10^4 coefficient groups (MS-first).
        Value::Decimal(d) => {
            let (neg, scale, groups) = d.to_codec();
            let mut out = Vec::with_capacity(6 + groups.len() * 2);
            out.push(0x00); // present
            out.push(if neg { 1 } else { 0 }); // flags: bit0 = sign
            out.extend_from_slice(&(scale as u16).to_be_bytes());
            out.extend_from_slice(&(groups.len() as u16).to_be_bytes());
            for g in groups {
                out.extend_from_slice(&g.to_be_bytes());
            }
            out
        }
        // An unfetched reference is resolved before any encode/plan (the scan layer for reads,
        // the commit encoder writes a deferred value from its stored bytes — large-values.md §15).
        Value::Unfetched(_) => panic!("BUG: encoding an unfetched large value"),
        // A composite value is encoded by `encode_value`'s composite arm, never here.
        Value::Composite(_) => panic!("BUG: a composite value reached the scalar codec"),
        // An array value is encoded by `encode_value`'s array arm, never here.
        Value::Array(_) => panic!("BUG: an array value reached the scalar codec"),
        // A range value is not storable yet (R2 adds the range codec); it never reaches here.
        Value::Range(_) => panic!("BUG: a range value reached the scalar codec (R2)"),
        Value::Enum(_) => panic!("BUG: an enum value reached the scalar codec"),
        // json: the verbatim text body, length-prefixed exactly like `text` (spec/design/json.md §4);
        // jsonpath: its canonical text, stored exactly as json's (jsonpath.md §1, format v75).
        Value::Json(s) | Value::JsonPath(s) => encode_varbytes(s.as_bytes()),
        // jsonb: present tag, then the self-delimiting tagged-node tree (spec/design/json.md §2).
        Value::Jsonb(n) => {
            let mut out = vec![0x00]; // present
            encode_jsonb_body(n, &mut out);
            out
        }
    }
}

/// Whether a value of this type can spill out-of-line (a variable-length type). Fixed-width scalars
/// (`int*`/`boolean`/`uuid`/`timestamp*`) are tiny and always stay inline
/// (spec/design/large-values.md §12). A **composite** is treated as spillable — its opaque inline
/// body spills via the same overflow + LZ4 path when a record exceeds `RECORD_MAX`
/// (spec/design/composite.md §4); a small composite is never actually chosen by the plan.
pub(crate) fn is_spillable(ty: &ColType) -> bool {
    match ty {
        // A variable-width layout class (layout-classes.md §3): varbytes (text, bpchar, bytea,
        // json), jsonb, and decimal — json/jsonb document bodies ride the same overflow + LZ4 path
        // as text/bytea when a record exceeds RECORD_MAX (spec/design/json.md §2/§4).
        ColType::Scalar(s) => s.class_variable(),
        // A fixed-width decimal slot never leaves its leaf (format.md v51).
        ColType::FixedDecimal { .. } => false,
        ColType::Composite { .. } => true,
        // An array's opaque inline body spills via the same overflow + LZ4 path
        // (spec/design/array.md §4); a small array is never actually chosen by the plan.
        ColType::Array(_) => true,
        // A range's body is its flags byte + bound bodies; a `numrange` over huge decimals could
        // exceed RECORD_MAX, so it rides the same overflow + LZ4 path. A discrete range (tiny,
        // fixed-width bounds) is never actually chosen by the plan (spec/design/ranges.md §4).
        ColType::Range(_) => true,
        // An enum body is at most 256 bytes: it always stays inline (enum.md §4).
        ColType::Enum(_) => false,
        // A varbytes host body is a bytea's, and the jsonb class's tree (jsonb's) rides the same
        // path; the fixed-width classes never leave the leaf (host-types.md §8), nor does a
        // decimal_io column's numeric(p,s) slot (v89).
        ColType::Host(e) => {
            e.slot.is_none()
                && matches!(
                    e.class(),
                    crate::layout_gen::LayoutClass::Varbytes
                        | crate::layout_gen::LayoutClass::Jsonb
                        | crate::layout_gen::LayoutClass::Decimal
                )
        }
    }
}

/// Whether any column of this row shape can ever spill — the cheap gate that keeps the
/// overflow-page cost walk (`overflow_page_count`) off tables that cannot have chains.
pub(crate) fn any_spillable(col_types: &[ColType]) -> bool {
    col_types.iter().any(is_spillable)
}

/// Like [`any_spillable`], but only over the columns a query's touched set selects — the gate for
/// the masked scan-units walk (cost.md §3 "The touched set"): if no *touched* column can spill,
/// the whole walk yields zero and is skipped.
pub(crate) fn any_spillable_masked(col_types: &[ColType], mask: &[bool]) -> bool {
    col_types
        .iter()
        .zip(mask.iter())
        .any(|(ty, &m)| m && is_spillable(ty))
}

/// The largest a single **leaf** record may serialize to and still satisfy the B+tree split
/// contract — `RECORD_MAX(K) = (C − max(12, 12+16·K))/2` where `C = cap` is the page payload and
/// `K` the value-column count (spec/fileformat/format.md "Why the record cap"). The value is
/// deliberately **kept from v23** (bplus-reshape.md §4.2), re-derived leaf-only: the worst-case
/// (all-variable) two-record leaf overhead is `12 + 13·K ≤ 12 + 16·K`, so a two-record leaf never
/// overflows. The spill planner reduces a record to ≤ this by externalizing values.
fn record_max(cap: usize, k: usize) -> usize {
    cap.saturating_sub(RECORD_MAX_RESERVE + 16 * k) / 2
}

/// The storage width of a **fixed-width** column's value body (the dense leaf slot stride —
/// spec/fileformat/format.md v24 "Leaf node"), or `None` for a **variable-width** column (text /
/// bytea / json / jsonb / composite / array / range, and a decimal column that is not
/// `numeric(p,s)` with `p ≤ 18` — exactly the spillable set). The
/// class decides the column's leaf region shape: fixed-width regions are bitmap + dense untagged
/// slots; variable regions are a value directory + tagged codec bytes (NULL = a zero-length span).
pub(crate) fn fixed_value_width(ty: &ColType) -> Option<usize> {
    match ty {
        // Every type whose layout class has a constant body width (layout-classes.md §3); a
        // varbytes, decimal (without a slot) or jsonb body is variable.
        ColType::Scalar(s) => match s.class_body_width() {
            0 => None,
            w => Some(w),
        },
        ColType::FixedDecimal { width, .. } => Some(*width as usize),
        // A host column is the built-in type of its class (host-types.md §8): an integer class's
        // width, `bool`'s one byte, a `bytes(n)` class's `n`; a varbytes body is variable. A
        // decimal_io column declared `(p,s)` takes numeric(p,s)'s slot (v89).
        ColType::Host(e) => match e.slot {
            Some(s) => Some(s.width as usize),
            None => e.layout.fixed_width(),
        },
        // An enum is a variable-length (kind 0) column (format.md v57).
        ColType::Composite { .. } | ColType::Array(_) | ColType::Range(_) | ColType::Enum(_) => {
            None
        }
    }
}

/// A value's planned on-disk disposition (spec/design/large-values.md §2/§12/§13). The compressed
/// variants carry the LZ4 block the plan produced, so the serializer never re-compresses.
enum Disp {
    Inline,
    InlineComp(CompBlock),
    External,
    ExternalComp(CompBlock),
}

/// The LZ4 block a compressed disposition stores (large-values.md §13). A deferred value whose
/// stored form is already compressed supplies its block without a fresh compression attempt
/// (large-values.md §15): an inline-compressed reference carries it, and an external-compressed
/// one names it by length — its bytes stay on the chain the rewritten record shares.
enum CompBlock {
    Owned(Vec<u8>),
    /// A block this transaction's compression memo keeps ([`CompressMemo`]), shared with it.
    Memo(Arc<Vec<u8>>),
    OnChain(usize),
}

impl CompBlock {
    fn len(&self) -> usize {
        match self {
            CompBlock::Owned(c) => c.len(),
            CompBlock::Memo(c) => c.len(),
            CompBlock::OnChain(n) => *n,
        }
    }
}

/// A record's resolved disposition plan: per-column form, the on-disk record size (the B-tree
/// split weight), and the `value_compress` slabs the plan's pass-1 attempts cost (cost.md §3).
struct RecordPlan {
    disp: Vec<Disp>,
    size: usize,
    compress_units: usize,
    /// The bytes externalized values occupy on their overflow chains — the raw payload of an
    /// external-plain value, the compressed block of an external-compressed one.
    external: usize,
    /// Each spillable, non-NULL value's content-payload length `|P(v)|` (`0` otherwise) — the raw
    /// length a compressed form records.
    payload_len: Vec<usize>,
}

/// The planning facts of one variable-width value: its inline-plain encoded size and its
/// content-payload length. A deferred value supplies both from its stored fields, without reading
/// its chain or decompressing its block (large-values.md §15).
fn value_facts(ty: &ColType, v: &Value) -> (usize, usize) {
    match v {
        Value::Null => (0, 0),
        Value::Unfetched(u) => {
            let payload = match u {
                Unfetched::Inline {
                    block,
                    off,
                    len,
                    bare,
                    ..
                } => {
                    let body = &block[*off as usize..*off as usize + *len as usize];
                    inline_payload(ty, body, *bare).len()
                }
                Unfetched::External { len, .. } => *len as usize,
                Unfetched::InlineComp { raw_len, .. } | Unfetched::ExternalComp { raw_len, .. } => {
                    *raw_len as usize
                }
            };
            (1 + payload, payload)
        }
        // A leaf stores an inline text / bytea / json value as a tag and its bytes (format.md
        // "Leaf node"); the payload is the bytes: no encoding is needed to size them.
        Value::Text(s) | Value::Bpchar(s) | Value::Json(s) | Value::JsonPath(s)
            if string_payload(ty) =>
        {
            (1 + s.len(), s.len())
        }
        Value::Bytea(b) if string_payload(ty) => (1 + b.len(), b.len()),
        Value::Host(h) if string_payload(ty) => (1 + h.body().len(), h.body().len()),
        v => {
            let inline = encode_value(ty, v).len();
            let payload = if is_spillable(ty) {
                value_payload(ty, v).len()
            } else {
                0
            };
            (inline, payload)
        }
    }
}

/// Decide each column's on-disk disposition for a record (spec/design/large-values.md §3/§12/§13;
/// spec/fileformat/format.md "Large values"). **Spill only when forced:** if the all-inline-plain
/// record already fits `RECORD_MAX`, nothing is compressed or spilled. Otherwise two passes, each
/// visiting largest encoded size first, ties by ascending column index — deterministic, a §8
/// contract: (1) **compress** eligible values (payload ≥ `S_COMPRESS`), adopting iff the encoded
/// compressed form is strictly smaller (store-smaller); (2) **externalize** values whose current
/// encoded size still beats their pointer, moving the bytes pass 1 chose (compressed → a `0x04`
/// chain of the compressed block) until the record fits. The size is the **weight** the
/// page-backed B-tree splits on, shared by the serializer and `record_size`: in-memory node
/// boundaries must match the serialized pages.
///
/// The plan is a function of the row's logical values alone. A deferred value (large-values.md
/// §15) contributes its sizes from its stored fields, and the outcome of a compression attempt on
/// it is already known from its stored form: an external-plain value was attempted and rejected
/// (pass 2 ran, so pass 1 visited every candidate first), and an inline- or external-compressed
/// one was adopted with the block it stores. Only an inline-deferred value, whose stored form
/// records no outcome, is compressed when an attempt reaches it — from the bytes it holds.
/// The record's size with every value inline and uncompressed, when that fits `RECORD_MAX` — the
/// common case, in which [`plan_dispositions`] changes nothing: every disposition is inline, the
/// record size is this, and nothing is compressed or externalized.
fn all_inline_size(shape: &LeafShape, key: &[u8], row: &[Value], cap: Cap) -> Option<usize> {
    let col_types = &shape.col_types;
    let mut size = key.len() + shape.fixed_bytes;
    for (ty, v) in col_types.iter().zip(row.iter()) {
        if fixed_value_width(ty).is_none() {
            size += value_facts(ty, v).0;
        }
    }
    (size <= record_max(cap.c, col_types.len())).then_some(size)
}

/// Whether [`plan_dispositions`] is certain to move column `c`'s value out of its inline-plain
/// form, decided without running the plan: a spillable value whose inline-plain size alone
/// exceeds `RECORD_MAX` (and its pointer). While such a value stays inline-plain the record size
/// exceeds `RECORD_MAX`, so neither pass returns or stops early: pass 1 adopts its compressed
/// form, or pass 2 — where it is a candidate — reaches and externalizes it.
fn never_inline(shape: &LeafShape, row: &[Value], cap: Cap, c: usize) -> bool {
    let ty = &shape.col_types[c];
    if !is_spillable(ty) || fixed_value_width(ty).is_some() {
        return false;
    }
    let inline = value_facts(ty, &row[c]).0;
    inline > record_max(cap.c, shape.col_types.len()) && inline > EXTERNAL_PTR_LEN + cap.tag
}

/// `memo` is the writing transaction's compression memo, when the caller plans on its behalf: an
/// attempt then takes the block an earlier plan of the same payload produced, verified exactly, so
/// the plan is the one a fresh compression gives ([`crate::compress_memo`]).
fn plan_dispositions(
    shape: &LeafShape,
    key: &[u8],
    row: &[Value],
    cap: Cap,
    memo: Option<&CompressMemo>,
) -> RecordPlan {
    let col_types: &[ColType] = &shape.col_types;
    // Each column's inline-plain contribution to `record_size` (the v24 basis — format.md
    // "Record"): a fixed-width column always its width (a NULL occupies a zero-filled slot); a
    // variable-width column 0 when NULL (a zero-length span) else its tagged inline encoding.
    // An elided key column is rebuilt from the key and weighs nothing.
    let facts: Vec<(usize, usize)> = col_types
        .iter()
        .zip(row.iter())
        .enumerate()
        .map(|(c, (ty, v))| match fixed_value_width(ty) {
            Some(_) if !shape.stored(c) => (0, 0),
            Some(w) => (w, 0),
            None => value_facts(ty, v),
        })
        .collect();
    let inline: Vec<usize> = facts.iter().map(|f| f.0).collect();
    // Each spillable, non-NULL value's raw payload length (0 otherwise) — the compress threshold's
    // input, and an external-plain value's chain payload in pass 2.
    let payload_len: Vec<usize> = (0..row.len())
        .map(|i| {
            if is_spillable(&col_types[i]) && !matches!(row[i], Value::Null) {
                facts[i].1
            } else {
                0
            }
        })
        .collect();
    let mut disp: Vec<Disp> = (0..row.len()).map(|_| Disp::Inline).collect();
    let mut cur = inline.clone();
    let mut size = key.len() + inline.iter().sum::<usize>();
    let max = record_max(cap.c, col_types.len());
    let mut compress_units = 0usize;
    if size <= max {
        return RecordPlan {
            disp,
            size,
            compress_units,
            external: 0,
            payload_len,
        };
    }
    // Pass 1 — compress (lz4.md): spillable, non-NULL, payload ≥ S_COMPRESS; largest
    // inline-plain encoded size first, ties by ascending index. Every attempt is metered
    // (ceil(raw/cap) value_compress slabs) whether or not store-smaller adopts it — including an
    // attempt whose outcome a deferred value's stored form already records (cost.md §3: the unit
    // counts the logical attempt).
    let mut cand: Vec<usize> = (0..row.len())
        .filter(|&i| payload_len[i] >= S_COMPRESS)
        .collect();
    cand.sort_by(|&a, &b| inline[b].cmp(&inline[a]).then(a.cmp(&b)));
    for i in cand {
        if size <= max {
            break;
        }
        compress_units += payload_len[i].div_ceil(cap.c);
        let comp = match &row[i] {
            // Stored external-plain: the attempt was made and rejected.
            Value::Unfetched(Unfetched::External { .. }) => None,
            Value::Unfetched(Unfetched::InlineComp { comp, .. }) => {
                Some(CompBlock::Owned(comp.clone()))
            }
            Value::Unfetched(Unfetched::ExternalComp { stored_len, .. }) => {
                Some(CompBlock::OnChain(*stored_len as usize))
            }
            v => {
                let payload = planning_payload(&col_types[i], v);
                Some(match memo {
                    Some(memo) => CompBlock::Memo(memo.compress(&payload)),
                    None => CompBlock::Owned(crate::lz4::compress(&payload)),
                })
            }
        };
        if let Some(comp) = comp
            && INLINE_COMP_OVERHEAD + comp.len() < inline[i]
        {
            size = size - cur[i] + INLINE_COMP_OVERHEAD + comp.len();
            cur[i] = INLINE_COMP_OVERHEAD + comp.len();
            disp[i] = Disp::InlineComp(comp);
        }
    }
    if size <= max {
        return RecordPlan {
            disp,
            size,
            compress_units,
            external: 0,
            payload_len,
        };
    }
    // Pass 2 — externalize: anything whose current encoded size beats its pointer, largest
    // current size first, ties by ascending index. (A NULL is 1 byte and never qualifies.)
    let mut cand: Vec<usize> = (0..row.len())
        .filter(|&i| {
            is_spillable(&col_types[i])
                && cur[i]
                    > match disp[i] {
                        Disp::InlineComp(_) => EXTERNAL_COMP_PTR_LEN + cap.tag,
                        _ => EXTERNAL_PTR_LEN + cap.tag,
                    }
        })
        .collect();
    cand.sort_by(|&a, &b| cur[b].cmp(&cur[a]).then(a.cmp(&b)));
    let mut external = 0usize;
    for i in cand {
        if size <= max {
            break;
        }
        let (ptr, next) = match std::mem::replace(&mut disp[i], Disp::Inline) {
            Disp::InlineComp(c) => {
                external += c.len();
                (EXTERNAL_COMP_PTR_LEN + cap.tag, Disp::ExternalComp(c))
            }
            _ => {
                external += payload_len[i];
                (EXTERNAL_PTR_LEN + cap.tag, Disp::External)
            }
        };
        disp[i] = next;
        size = size - cur[i] + ptr;
        cur[i] = ptr;
    }
    RecordPlan {
        disp,
        size,
        compress_units,
        external,
        payload_len,
    }
}

/// For each column, whether the value is deferred **and** the record's plan stores it in exactly
/// its stored form (large-values.md §15) — the deferred values a rewritten record may keep, written
/// from their stored bytes with their chains kept.
pub(crate) fn deferred_in_stored_form(
    shape: &LeafShape,
    key: &[u8],
    row: &[Value],
    cap: Cap,
    memo: Option<&CompressMemo>,
) -> Vec<bool> {
    let plan = plan_dispositions(shape, key, row, cap, memo);
    row.iter()
        .zip(plan.disp.iter())
        .map(|(v, d)| {
            matches!(
                (v, d),
                (Value::Unfetched(Unfetched::Inline { .. }), Disp::Inline)
                    | (
                        Value::Unfetched(Unfetched::InlineComp { .. }),
                        Disp::InlineComp(_)
                    )
                    | (Value::Unfetched(Unfetched::External { .. }), Disp::External)
                    | (
                        Value::Unfetched(Unfetched::ExternalComp { .. }),
                        Disp::ExternalComp(_)
                    )
            )
        })
        .collect()
}

/// The content payload `P(v)` of a value the planner compresses: a resident value's, or an
/// inline-deferred value's, read straight from the inline body it holds — the body after a
/// `text`/`bytea`/`json` value's `u16` length, every other spillable body whole (format.md "Value
/// codec"). No decode, so a corrupt span cannot fail planning; resolving it later reports it.
/// Borrowed wherever the bytes already exist — a span of the inline body, a resident string body —
/// so a compression attempt reads them in place rather than from a copy.
fn planning_payload<'v>(ty: &ColType, v: &'v Value) -> Cow<'v, [u8]> {
    match v {
        Value::Unfetched(Unfetched::Inline {
            block,
            off,
            len,
            bare,
            ..
        }) => {
            let body = &block[*off as usize..*off as usize + *len as usize];
            Cow::Borrowed(inline_payload(ty, body, *bare))
        }
        Value::Unfetched(_) => unreachable!("a stored large form's compression outcome is known"),
        v => payload_bytes(ty, v),
    }
}

/// The on-disk size of a record — the **weight** the page-backed B-tree splits on
/// (spec/fileformat/format.md). Accounts for compression and out-of-line spill: a compressed
/// value contributes its compressed inline form, an externalized one its fixed pointer size
/// (spec/design/large-values.md §12/§13). Must equal the length the serializer produces, so
/// in-memory node boundaries match the serialized pages.
pub(crate) fn record_size(shape: &LeafShape, key: &[u8], row: &Row, cap: Cap) -> usize {
    plan_dispositions(shape, key, row, cap, None).size
}

/// A record's on-disk record size (the split weight) and its **stored bytes** — that size plus the
/// overflow-chain payload of its externalized values (memory.md §7, the pending-write measure).
pub(crate) fn record_footprint(
    shape: &LeafShape,
    key: &[u8],
    row: &Row,
    cap: Cap,
    memo: Option<&CompressMemo>,
) -> (usize, usize) {
    if let Some(size) = all_inline_size(shape, key, row, cap) {
        return (size, size);
    }
    let plan = plan_dispositions(shape, key, row, cap, memo);
    (plan.size, plan.size + plan.external)
}

/// The per-record units a scan's up-front cost block charges for this record beyond the B-tree
/// nodes (cost.md §3; spec/design/large-values.md §8/§12/§14): for every column in the query's
/// **touched set** (`mask`), `pages` = one `page_read` per overflow chain page (the chain carries
/// the payload for external-plain, the COMPRESSED block for external-compressed) and
/// `decompress` = `ceil(raw_len / cap)` `value_decompress` slabs per compressed stored value
/// (inline- or external-). Zero/zero for a fully-inline-plain record or an untouched column.
pub(crate) struct ScanUnits {
    pub pages: usize,
    pub decompress: usize,
}

pub(crate) fn record_scan_units(
    shape: &LeafShape,
    key: &[u8],
    row: &Row,
    cap: Cap,
    mask: &[bool],
) -> ScanUnits {
    let col_types: &[ColType] = &shape.col_types;
    let mut units = ScanUnits {
        pages: 0,
        decompress: 0,
    };
    // A lazily-loaded row carries its on-disk forms as unfetched references (large-values.md
    // §14): read the units straight off them — no disposition re-plan. The numbers equal the
    // plan below by construction (the references ARE that plan's stored output, and a rewritten
    // row keeps a deferred value only where its plan stores it in its stored form — §15), so a
    // paged and an in-memory database charge identically (cost.md §3, logical cost). A row that
    // also holds a resident variable-width value (an UPDATE's new row) takes the plan.
    let deferred = row.iter().any(|v| matches!(v, Value::Unfetched(_)));
    let resident_var = col_types.iter().zip(row.iter()).any(|(ty, v)| {
        fixed_value_width(ty).is_none() && !matches!(v, Value::Null | Value::Unfetched(_))
    });
    if deferred && !resident_var {
        for (i, v) in row.iter().enumerate() {
            if !mask[i] {
                continue;
            }
            if let Value::Unfetched(u) = v {
                match u {
                    // Inline-deferred values live in the record — no chain page, no decompress slab
                    // (lazy-record.md §8: cost is invariant; a deferred inline value costs nothing,
                    // matching the resident plan's `Disp::Inline`).
                    Unfetched::Inline { .. } => {}
                    Unfetched::External { len, .. } => {
                        units.pages += (*len as usize).div_ceil(cap.chain());
                    }
                    Unfetched::InlineComp { raw_len, .. } => {
                        units.decompress += (*raw_len as usize).div_ceil(cap.c);
                    }
                    Unfetched::ExternalComp {
                        stored_len,
                        raw_len,
                        ..
                    } => {
                        units.pages += (*stored_len as usize).div_ceil(cap.chain());
                        units.decompress += (*raw_len as usize).div_ceil(cap.c);
                    }
                }
            }
        }
        return units;
    }
    let plan = plan_dispositions(shape, key, row, cap, None);
    for (i, d) in plan.disp.iter().enumerate() {
        if !mask[i] {
            continue; // an untouched column's chain/slabs are never read (cost.md §3)
        }
        match d {
            Disp::Inline => {}
            Disp::External => {
                units.pages += plan.payload_len[i].div_ceil(cap.chain());
            }
            Disp::InlineComp(_) => {
                units.decompress += plan.payload_len[i].div_ceil(cap.c);
            }
            Disp::ExternalComp(c) => {
                units.pages += c.len().div_ceil(cap.chain());
                units.decompress += plan.payload_len[i].div_ceil(cap.c);
            }
        }
    }
    units
}

/// The large-value units one stored variable-column span adds to a scan's cost block (cost.md §3) —
/// read straight off its presence tag and pointer fields, the same numbers [`record_scan_units`]
/// reads off the unfetched reference [`read_value_lazy`] would build from these bytes: one
/// `page_read` per overflow-chain page and `ceil(raw_len / cap)` `value_decompress` slabs per
/// compressed value; nothing for an inline-plain value. A malformed span adds nothing (resolving
/// it reports the corruption). Packed-leaf.md §11 Track A4.
pub(crate) fn span_scan_units(span: &[u8], cap: Cap, units: &mut ScanUnits) {
    let field = |at: usize| -> Option<usize> {
        let b = span.get(at..at + 4)?;
        Some(u32::from_be_bytes([b[0], b[1], b[2], b[3]]) as usize)
    };
    match span.first() {
        Some(&TAG_EXTERNAL) => {
            if let Some(len) = field(5) {
                units.pages += len.div_ceil(cap.chain());
            }
        }
        Some(&TAG_INLINE_COMP) => {
            if let Some(raw_len) = field(1) {
                units.decompress += raw_len.div_ceil(cap.c);
            }
        }
        Some(&TAG_EXTERNAL_COMP) => {
            if let (Some(stored_len), Some(raw_len)) = (field(5), field(9)) {
                units.pages += stored_len.div_ceil(cap.chain());
                units.decompress += raw_len.div_ceil(cap.c);
            }
        }
        _ => {}
    }
}

/// The inline-plain body of a stored variable-column span — the bytes after a `0x00` presence tag —
/// or `None` when the value is stored out of line or compressed (packed-leaf.md §11 Track A4).
pub(crate) fn inline_plain_body(span: &[u8]) -> Option<&[u8]> {
    match span.split_first() {
        Some((0x00, body)) => Some(body),
        _ => None,
    }
}

/// The content of an inline-plain `text` / `bytea` / `json` value's stored span — the bytes after
/// its `0x05` tag (format.md "Leaf node") — or `None` when the value is stored out of line or
/// compressed.
pub(crate) fn inline_string_payload(span: &[u8]) -> Option<&[u8]> {
    match span.split_first() {
        Some((&TAG_INLINE_BARE, body)) => Some(body),
        _ => None,
    }
}

/// The `value_compress` slabs storing this record costs — one `ceil(raw_len / cap)` block per
/// pass-1 compression attempt, adopted or not (cost.md §3; large-values.md §13). Charged once
/// per stored row version at the statement's write site, never for B-tree re-encodes.
pub(crate) fn record_compress_units(
    shape: &LeafShape,
    key: &[u8],
    row: &Row,
    cap: Cap,
    memo: Option<&CompressMemo>,
) -> usize {
    plan_dispositions(shape, key, row, cap, memo).compress_units
}

/// A value's **content payload** `P(v)` — the bytes stored in the overflow chain when the value is
/// externalized (spec/design/large-values.md §12): raw UTF-8 for `text`, raw bytes for `bytea`, the
/// decimal body (`flags | scale | ndigits | groups`) for `decimal`. Only spillable types reach here.
fn value_payload(ty: &ColType, v: &Value) -> Vec<u8> {
    match (ty, v) {
        (ColType::Scalar(_), Value::Text(s) | Value::Bpchar(s)) => s.as_bytes().to_vec(),
        // bytea (the preloaded type, and the catalog tree's internal carrier column).
        (ColType::Host(_) | ColType::Scalar(_), Value::Bytea(b)) => b.clone(),
        // A decimal or jsonb class's value: its built-in value's payload (§7 step 6c item 6d).
        (ColType::Host(u), Value::Host(h)) if let Some(c) = h.carried() => {
            value_payload(&ColType::Scalar(u.carrier()), &c)
        }
        (ColType::Host(_), Value::Host(h)) => h.body().to_vec(),
        // json's payload is the verbatim UTF-8 (no length prefix — the chain tracks its own length,
        // exactly like text), jsonpath's its canonical text; jsonb's payload is the tagged-node tree body
        // (spec/design/json.md §4/§2, jsonpath.md §1).
        (ColType::Scalar(_) | ColType::Host(_), Value::Json(s) | Value::JsonPath(s)) => {
            s.as_bytes().to_vec()
        }
        (ColType::Scalar(_) | ColType::Host(_), Value::Jsonb(n)) => {
            let mut out = Vec::new();
            encode_jsonb_body(n, &mut out);
            out
        }
        // The decimal inline body is the encoding minus its leading presence tag.
        (ColType::Scalar(s), Value::Decimal(_)) => encode_scalar(*s, v)[1..].to_vec(),
        // A composite's payload is its body — the encoding minus the leading presence tag, i.e.
        // the null bitmap + present-field bodies (spec/design/composite.md §4).
        (ColType::Composite { fields, .. }, Value::Composite(vals)) => {
            encode_composite_body(fields, vals)
        }
        // An array's payload is its body (the ndim/flags/dims header + bitmap + element bodies);
        // a large array spills through the same overflow + LZ4 path (spec/design/array.md §4).
        (ColType::Array(elem), Value::Array(arr)) => encode_array_body(elem, arr),
        // A range's payload is its body (the flags byte + present bound bodies, spec/design/ranges.md §4).
        (ColType::Range(elem), Value::Range(rv)) => encode_range_body(elem, rv),
        _ => unreachable!("only spillable values are externalized"),
    }
}

/// [`value_payload`] borrowed where `P(v)` is the value's own bytes — a resident `text` / `bytea` /
/// `json` body — and built otherwise, so a large string is read in place rather than copied.
fn payload_bytes<'v>(ty: &ColType, v: &'v Value) -> Cow<'v, [u8]> {
    match (ty, v) {
        (
            ColType::Scalar(_),
            Value::Text(s) | Value::Bpchar(s) | Value::Json(s) | Value::JsonPath(s),
        ) => Cow::Borrowed(s.as_bytes()),
        // A json value's body (the preloaded type with no scalar member, builtin-registration.md
        // §3.6 item 5).
        (ColType::Host(_), Value::Json(s)) => Cow::Borrowed(s.as_bytes()),
        (ColType::Host(_) | ColType::Scalar(_), Value::Bytea(b)) => Cow::Borrowed(b),
        (ColType::Host(_), Value::Host(h)) if h.bytes().is_some() => Cow::Borrowed(h.body()),
        _ => Cow::Owned(value_payload(ty, v)),
    }
}

/// Reconstruct a value from the `P(v)` content payload gathered from its overflow chain or
/// decompressed from its block (inverse of [`value_payload`]) — spec/design/large-values.md §12. A
/// `text` / `bytea` / `json` value takes the buffer itself rather than a copy of it.
fn value_from_payload(ty: &ColType, payload: Vec<u8>) -> Result<Value> {
    match ty {
        ColType::Scalar(s) if s.is_text() => {
            let str = String::from_utf8(payload).map_err(|_| corrupt("non-UTF-8 text value"))?;
            Ok(Value::Text(str))
        }
        ColType::Scalar(s) if s.is_bpchar() => {
            let str = String::from_utf8(payload).map_err(|_| corrupt("non-UTF-8 text value"))?;
            Ok(Value::Bpchar(str))
        }
        // The catalog tree's internal varbytes carrier column.
        ColType::Scalar(s) if s.is_varbytes_carrier() => Ok(Value::Bytea(payload)),
        // A host value's body is a bytea's (host-types.md §8); bytea's own is held inline, and
        // json's is its inline value, UTF-8 checked.
        // A decimal or jsonb class's host value: its class's built-in value, carrying the type
        // (§7 step 6c item 6d).
        ColType::Host(u) if u.entry.carries_class() => {
            Ok(crate::host_class_lanes::host_class_value_of(
                &u.entry,
                value_from_payload(&ColType::Scalar(u.carrier()), payload)?,
            ))
        }
        ColType::Host(e) => crate::host_type::stored_host_value(&e.entry, payload),
        ColType::Scalar(s) if s.is_jsonb_carrier() => jsonb_from_payload(&payload),
        ColType::Scalar(s) if s.is_decimal() => {
            let mut pos = 0usize;
            decode_decimal_body(&payload, &mut pos, DecodeMode::Construct)
        }
        // A composite's payload is its body (bitmap + present-field bodies); decode it with a
        // fresh cursor (spec/design/composite.md §4).
        ColType::Composite { .. } => {
            let mut pos = 0usize;
            read_composite_body(ty, &payload, &mut pos, DecodeMode::Construct)
        }
        // An array's payload is its body; decode it with a fresh cursor (spec/design/array.md §4).
        ColType::Array(elem) => {
            let mut pos = 0usize;
            read_array_body(elem, &payload, &mut pos, DecodeMode::Construct)
        }
        // A range's payload is its body; decode it with a fresh cursor (spec/design/ranges.md §4).
        ColType::Range(elem) => {
            let mut pos = 0usize;
            read_range_body(elem, &payload, &mut pos, DecodeMode::Construct)
        }
        _ => Err(corrupt("a non-spillable type was stored external")),
    }
}

/// Parses a stored expression's canonical text. Text this binary's parser rejects is not corruption
/// (spec/design/unparsable-definitions.md §2): it yields a placeholder and `true`, and the object is
/// kept, unparsed.
pub(crate) fn parse_stored_expression(text: &str) -> (crate::ast::Expr, bool) {
    match crate::parser::parse_expression(text) {
        Ok(expr) => (expr, false),
        Err(_) => (
            crate::ast::Expr::Literal(crate::ast::Literal::Null, crate::ast::SrcPos::default()),
            true,
        ),
    }
}

fn corrupt(msg: &str) -> EngineError {
    EngineError::new(SqlState::DataCorrupted, msg)
}

impl Snapshot {
    /// Serialize this snapshot's whole state to a single, clean **from-scratch** on-disk image
    /// (spec/fileformat/format.md, *Allocation & incremental commit*): every table's B-tree is
    /// laid out post-order from page 2, then the catalog tree, then both meta slots at `txid`.
    /// This is the special case where every node is dirty — the golden fixtures pin it, and it
    /// backs `create`'s initial image and (this slice) whole-image commit. (Incremental dirty-page
    /// commit reuses `serialize_node` but writes only the dirty path; storage.md §4.)
    pub fn to_image(&self, page_size: u32, txid: u64) -> Result<Vec<u8>> {
        self.to_image_sealed(page_size, txid, None)
    }

    /// [`to_image`](Snapshot::to_image) of an encrypted database when `codec` is set: its key block
    /// copy at pages 2 and 3, every body page sealed (spec/fileformat/encrypted.md §4–§7).
    pub(crate) fn to_image_sealed(
        &self,
        page_size: u32,
        txid: u64,
        codec: Option<&crate::crypto::PageCodec>,
    ) -> Result<Vec<u8>> {
        let ps = page_size as usize;
        let mut image: Vec<u8> = Vec::new();
        self.write_image(page_size, txid, codec, &mut |index, page| {
            let off = index as usize * ps;
            if image.len() < off + ps {
                image.resize(off + ps, 0);
            }
            image[off..off + ps].copy_from_slice(page);
            Ok(())
        })?;
        Ok(image)
    }

    /// Stream this snapshot's from-scratch image (the bytes [`to_image`](Snapshot::to_image)
    /// returns) to `sink` one full page at a time, as `(page index, page bytes)`, and return the
    /// image's page count. Pages arrive in no particular index order; both meta slots arrive last.
    /// The sink sees each page exactly once, so a file sink writes the image in bounded memory —
    /// host compaction ([`crate::Database::compact`], spec/design/api.md §2.6) relies on this to
    /// rewrite a larger-than-RAM file without a whole-image buffer. With `codec` the image is the
    /// encrypted variant (encrypted.md): the codec's key block at pages 2 and 3, body pages from 4,
    /// sealed in seal order (§7).
    pub(crate) fn write_image(
        &self,
        page_size: u32,
        txid: u64,
        codec: Option<&crate::crypto::PageCodec>,
        sink: &mut dyn FnMut(u32, &[u8]) -> Result<()>,
    ) -> Result<u32> {
        let ps = page_size as usize;
        check_page_size(ps, codec.is_some())?;
        let seal = Sealer {
            ps,
            cap: Cap::of(page_size, codec.is_some()),
            codec,
            stamp: commit_manifest::stamp_of(txid),
        };
        let cap = seal.cap;
        check_catalog_text_lengths(self)?;

        // An encrypted image's key block: the same copy at pages 2 and 3 (encrypted.md §5).
        if let Some(codec) = codec {
            let block = codec.key_block_page(ps);
            sink(2, &block)?;
            sink(3, &block)?;
        }

        // Tables in ascending name byte order (no hash-map order leak).
        let mut tables = self.catalog_and_stores();
        tables.sort_by(|a, b| a.0.cmp(b.0));

        // Serialize each table's B-tree post-order, body pages allocated from the first body page.
        // Each page is emitted to the sink as soon as its bytes are final; children precede their
        // parent so parent child-pointers reference already-allocated (and sealed) pages (format.md).
        let mut body = PageSink { seal, sink };
        let mut root_data_page = vec![PageRef::NONE; tables.len()];
        let mut index_roots: Vec<Vec<PageRef>> = vec![Vec::new(); tables.len()];
        let mut next_index = cap.first_body();
        for (ti, (_, table, store)) in tables.iter().enumerate() {
            if let Some(root) = store.tree_root() {
                root_data_page[ti] = serialize_node(root, store, &mut next_index, &mut body)?;
            }
            // The table's index trees follow its data tree, in catalog (name) order
            // (spec/fileformat/format.md "From-scratch image"). Index records are the key alone —
            // no value columns, so they encode against an empty `col_types`.
            for idx in &table.indexes {
                let r = if idx.kind == IndexKind::Gist {
                    // Preserve the GiST shape, allocating from the same counter (gist.md §4.1).
                    // Each node page streams to the sink as it is encoded, so the image never holds
                    // an index's pages at once (host compaction's bounded memory, api.md §2.6).
                    let mut alloc = || {
                        let p = next_index;
                        next_index += 1;
                        p
                    };
                    serialize_gist_index(self, table, idx, cap, None, &mut alloc, &mut |p| {
                        if p.payload.len() > cap.c {
                            return Err(corrupt("GiST node overflows its page"));
                        }
                        body.page(
                            p.page_no,
                            p.page_type,
                            p.item_count,
                            PageRef::NONE,
                            &p.payload,
                        )
                    })?
                } else {
                    let istore = self.index_store(&idx.name);
                    match istore.tree_root() {
                        Some(root) => serialize_node(root, istore, &mut next_index, &mut body)?,
                        None => PageRef::NONE,
                    }
                };
                index_roots[ti].push(r);
            }
        }

        // The catalog tree follows the data; its root is the relocatable `root_page` (format.md
        // *Catalog*). A from-scratch image does not carry the snapshot's catalog tree over. It
        // builds one by putting every entry, in ascending key order, into an empty tree, so the
        // image's catalog pages are a function of the catalog alone.
        let keys: Vec<String> = tables.iter().map(|(k, _, _)| k.to_string()).collect();
        let facts = table_facts(&tables, &root_data_page, &index_roots);
        let mut cat = new_cat_store(cap, None);
        self.sync_catalog(&mut cat, None, &keys, &facts, cap)?;
        let next = match cat.tree_root() {
            Some(root) => serialize_node(root, &cat, &mut next_index, &mut body)?,
            None => PageRef::NONE,
        };
        let page_count = next_index;

        // Meta last: both slots hold the current meta (a fresh from-scratch image has no distinct
        // prior version; slot alternation is the live incremental-commit path — format.md).
        // Every body page of a from-scratch image is live (no free list, no manifest).
        let meta = meta_page(
            cap,
            page_size,
            txid,
            next,
            page_count,
            PageRef::NONE,
            page_count - cap.first_body(),
        );
        for slot in 0..2u32 {
            let mut m = meta.clone();
            if let Some(codec) = codec {
                codec.seal_meta(slot, &mut m, &[])?;
            }
            (body.sink)(slot, &m)?;
        }
        Ok(page_count)
    }
}

/// Each table's state (format.md *Table state entry*), parallel to `tables`: its data tree's root,
/// its exact row count, and its index trees' roots.
fn table_facts(
    tables: &[(&str, &Table, &TableStore)],
    root_data_page: &[PageRef],
    index_roots: &[Vec<PageRef>],
) -> Vec<CatTableState> {
    tables
        .iter()
        .enumerate()
        .map(|(ti, (_, _, store))| CatTableState {
            root: root_data_page[ti],
            row_count: store
                .count()
                .expect("table stores always carry an exact row count"),
            index_roots: index_roots[ti].clone(),
        })
        .collect()
}

/// The from-scratch serializer's page output: builds each page's stored bytes through the sealer
/// and hands them to the caller's sink.
struct PageSink<'a, 's> {
    seal: Sealer<'s>,
    sink: &'a mut dyn FnMut(u32, &[u8]) -> Result<()>,
}

impl PageSink<'_, '_> {
    fn page(
        &mut self,
        index: u32,
        page_type: u8,
        item_count: u32,
        next: PageRef,
        payload: &[u8],
    ) -> Result<crate::crypto::Tag> {
        let (bytes, tag) = self
            .seal
            .page(index, page_type, 0, item_count, next, payload)?;
        (self.sink)(index, &bytes)?;
        Ok(tag)
    }
}

/// Serialize one B-tree node and its subtree post-order, handing each finished page to `body` and
/// returning the pointer to this node's page. A leaf's payload is its records (their overflow chains
/// written and sealed first); an interior's payload is its `N+1` child pointers then its separators
/// (format.md). A node whose payload would exceed the page is an oversized record (one over
/// `RECORD_MAX`) — `feature_not_supported` (`0A000`), matching the v1 oversized-item rule.
fn serialize_node(
    node: &Arc<Node>,
    store: &TableStore,
    next_index: &mut u32,
    body: &mut PageSink<'_, '_>,
) -> Result<PageRef> {
    let shape = store.shape();
    let cap = body.seal.cap;
    let mut child_pages = Vec::with_capacity(node.children.len());
    for child in &node.children {
        // Whole-image serialize renumbers pages from scratch. Under B3 (bplus-reshape.md) every
        // database — in-memory included — is demand-paged, so a clean leaf may be an `OnDisk`
        // reference into the source store: fault it through the store's pool for the duration of
        // its own serialization (whole-image serialize is not a hot path).
        let cp = match child {
            Child::Resident(n) => serialize_node(n, store, next_index, body)?,
            Child::OnDisk(p) => {
                let n = store.fault_leaf(*p)?;
                serialize_node(&n, store, next_index, body)?
            }
        };
        child_pages.push(cp);
    }
    let index = *next_index;
    *next_index += 1;

    let n = node.len() as u32;
    // Encode records, spilling over-large values to overflow pages allocated after this node's index
    // (post-order traversal + record-then-column order → deterministic, golden-pinnable). A LEAF is
    // column-major (PAX v23 — encode_leaf_pax); an INTERIOR node stays row-major.
    let mut ovf = Vec::new();
    let mut take = || {
        let i = *next_index;
        *next_index += 1;
        i
    };
    let (page_type, payload) = if node.children.is_empty() {
        // A leaf may be **Packed** here: a demand-paged load keeps leaves as page blocks and
        // `to_image` re-serializes them. Materialize through the accessor seam (`decoded_rows`
        // reconstructs a Packed leaf, clones a Decoded one). A deferred large value is written
        // from its stored bytes, its chain copied into the renumbered image (large-values.md
        // §15). Whole-image serialize is not a hot path (create's empty image / golden generator /
        // `to_image` canonical / compaction), so the clones are acceptable (packed-leaf.md §7).
        let leaf_rows = node.decoded_rows()?;
        let rows: Vec<&[Value]> = leaf_rows.iter().map(Vec::as_slice).collect();
        let owned: Vec<Cow<'_, [u8]>> = (0..node.len()).map(|i| node.key_at(i)).collect();
        let keys: Vec<&[u8]> = owned.iter().map(|k| &**k).collect();
        let mut src = ChainSource {
            paging: store.paging(),
            share: false,
            shared: Vec::new(),
        };
        let seal = body.seal;
        (
            PAGE_LEAF,
            encode_leaf_pax(
                shape, &keys, &rows, seal, &mut take, &mut ovf, &mut src, None,
            )?,
        )
    } else {
        (
            PAGE_INTERIOR,
            encode_interior(&node.keys, &child_pages, cap),
        )
    };
    if payload.len() > cap.c {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "a record larger than the per-row limit is not supported",
        ));
    }
    // The leaf's chains were sealed while its values were encoded (their tags are in the payload).
    for (index, bytes) in ovf {
        (body.sink)(index, &bytes)?;
    }
    let tag = body.page(index, page_type, n, PageRef::NONE, &payload)?;
    Ok(PageRef { page: index, tag })
}

/// The pages an incremental commit must write durably, plus the new catalog root and high-water for
/// the meta slot (spec/fileformat/format.md, P6.1 part B). Each `pages` entry is a full `page_size`
/// image keyed by its page index; `file.rs` pwrites them, then publishes `root_page`/`page_count` in
/// the alternate meta slot.
pub(crate) struct IncrementalWrite {
    pub(crate) pages: Vec<(u32, Vec<u8>)>,
    /// The catalog tree's root (with its tag in an encrypted file).
    pub(crate) root: PageRef,
    pub(crate) page_count: u32,
    /// The free-list entries this commit did **not** consume by its tree/catalog pages — all pages
    /// dead at the fallback (prior) snapshot, so **safe** to overwrite this commit. The durable path
    /// draws its persisted `page_type 7` free-list pages from these (never the high-water, so
    /// persisting the free-list never grows the file), and reclaims this commit's fresh orphans into
    /// the persisted list too (shared.rs / file.rs — spec/fileformat/format.md *Reclamation*).
    pub(crate) free_remaining: Vec<u32>,
    /// The committed B-tree and GiST pages the new snapshot still references at the boundary of its dirty
    /// region: every clean node or `OnDisk` leaf a dirty node points at, and every clean tree root.
    /// Their subtrees are shared with the previous snapshot, so the live-page delta skips them
    /// ([`LiveCount::after`], spec/design/memory.md §8.7).
    pub(crate) kept: HashSet<u32>,
    /// The first page of every overflow chain a rewritten record kept (large-values.md §15): the
    /// chain is shared with the previous snapshot, so the live-page delta does not count it as
    /// orphaned with the leaf that held it before.
    pub(crate) shared_chains: HashSet<u32>,
    /// The future roots for full reachability while planning, published
    /// into the snapshot only after the commit succeeds.
    pub(crate) gist_roots: crate::gist::disk::GistRoots,
    /// The commit adds a catalog entry or lengthens one: the catalog clause of the storage limit's
    /// repair exemption (memory.md §8.3).
    pub(crate) cat_grew: bool,
    /// Deferral (deferred-interior.md §9): the retained interiors -- pages that kept their place
    /// though the live-page delta counts them as replaced -- and their pages, which the orphan walk
    /// reaches but which stay live.
    pub(crate) retained: u32,
    pub(crate) retained_ids: Vec<u32>,
    /// The remap list this commit publishes (`None`: none -- the layout is off).
    pub(crate) remap: Option<Arc<RemapState>>,
}

/// The live-page accounting of one committed file state (spec/design/memory.md §8.7): `live` is the
/// number of pages reachable from the catalog root — every B-tree node (the catalog tree's among
/// them) and GiST node, and every live overflow page; never the meta slots, free-list pages, or
/// manifest pages. The count is persisted at meta offset 56 (v34).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(crate) struct LiveCount {
    pub(crate) live: u32,
}

impl LiveCount {
    /// The accounting after `write` replaces `prev` (the committed snapshot this count describes):
    /// every written page is reachable from the new root. Subtract all the old
    /// orphaned pages, counting GiST pages by walking the old authenticated roots.
    pub(crate) fn after(
        self,
        write: &IncrementalWrite,
        prev: &Snapshot,
        paging: &SharedPaging,
    ) -> Result<LiveCount> {
        let orphaned = orphaned_tree_pages(
            prev,
            &write.kept,
            &write.shared_chains,
            paging,
            paging.cap(),
        )?;
        let live = i64::from(self.live) + write.pages.len() as i64 + i64::from(write.retained)
            - orphaned as i64;
        let live = u32::try_from(live).map_err(|_| corrupt("live page count out of range"))?;
        Ok(LiveCount { live })
    }

    /// [`after`](Self::after) that also returns the orphaned B-tree and overflow page ids
    /// (incremental-reclaim.md §2): an incremental commit lists them in its own free list.
    pub(crate) fn after_ids(
        self,
        write: &IncrementalWrite,
        prev: &Snapshot,
        paging: &SharedPaging,
    ) -> Result<(LiveCount, Vec<u32>)> {
        let ids = orphaned_tree_page_ids(
            prev,
            &write.kept,
            &write.shared_chains,
            paging,
            paging.cap(),
        )?;
        let live = i64::from(self.live) + write.pages.len() as i64 + i64::from(write.retained)
            - ids.len() as i64;
        let live = u32::try_from(live).map_err(|_| corrupt("live page count out of range"))?;
        Ok((LiveCount { live }, ids))
    }
}

/// [`orphaned_tree_pages`] listing the pages instead of counting them (incremental-reclaim.md §2). An
/// orphaned leaf's overflow chains are followed page by page ([`chain_pages`] reads each page's
/// header).
pub(crate) fn orphaned_tree_page_ids(
    prev: &Snapshot,
    kept: &HashSet<u32>,
    shared: &HashSet<u32>,
    paging: &SharedPaging,
    cap: Cap,
) -> Result<Vec<u32>> {
    let mut out = Vec::new();
    for st in prev.stores_iter() {
        if let Some(root) = st.tree_root() {
            let shape = any_spillable(st.col_types()).then(|| st.shape());
            orphaned_node_ids(root, kept, shared, paging, shape, cap, &mut out)?;
        }
    }
    let mut seen_gist = HashSet::new();
    for st in prev.index_stores_iter() {
        if let Some(tree) = &st.disk_gist {
            tree.pages(&mut seen_gist, Some(kept), |page| out.push(page))?;
        }
        if let Some(root) = st.tree_root() {
            orphaned_node_ids(root, kept, shared, paging, None, cap, &mut out)?;
        }
    }
    Ok(out)
}

fn orphaned_node_ids(
    node: &Node,
    kept: &HashSet<u32>,
    shared: &HashSet<u32>,
    paging: &SharedPaging,
    shape: Option<&Arc<LeafShape>>,
    cap: Cap,
    out: &mut Vec<u32>,
) -> Result<()> {
    let page = node.page_ref();
    if page.page == 0 || kept.contains(&page.page) {
        return Ok(());
    }
    if node.children.is_empty() {
        return orphaned_leaf_ids(page, shared, paging, shape, cap, out);
    }
    out.push(page.page);
    for child in &node.children {
        match child {
            Child::Resident(n) => orphaned_node_ids(n, kept, shared, paging, shape, cap, out)?,
            Child::OnDisk(p) if kept.contains(&p.page) => {}
            Child::OnDisk(p) => orphaned_leaf_ids(*p, shared, paging, shape, cap, out)?,
        }
    }
    Ok(())
}

/// One orphaned leaf page plus the overflow pages its external values own, by id.
fn orphaned_leaf_ids(
    page_idx: PageRef,
    kept_chains: &HashSet<u32>,
    paging: &SharedPaging,
    shape: Option<&Arc<LeafShape>>,
    cap: Cap,
    out: &mut Vec<u32>,
) -> Result<()> {
    out.push(page_idx.page);
    let Some(shape) = shape else {
        return Ok(());
    };
    let block = paging.read_body(page_idx)?;
    let page = parse_page(&block)?;
    if page.page_type != PAGE_LEAF {
        return Err(corrupt("expected a B-tree leaf page"));
    }
    let n = page.item_count as usize;
    let fetch = |p: PageRef| paging.read_body(p);
    for_each_chain_value(&block, n, shape, cap, &mut |v| {
        let (first, stored) = match v {
            Value::Unfetched(Unfetched::External { first, len, .. })
                if !kept_chains.contains(&first.page) =>
            {
                (first, len as usize)
            }
            Value::Unfetched(Unfetched::ExternalComp {
                first, stored_len, ..
            }) if !kept_chains.contains(&first.page) => (first, stored_len as usize),
            _ => return Ok(()),
        };
        out.extend(chain_pages(first, stored, &fetch, cap)?);
        Ok(())
    })
}

/// The pages of `prev` (table data trees and B-tree/GIN/GiST index trees) that the new snapshot no
/// longer references, plus the overflow pages their leaves own (spec/design/memory.md §8.7). A
/// subtree whose root page is in `kept` is shared and skipped whole: a persisted node is immutable,
/// so everything under it is shared too. An orphaned leaf orphans every chain it points at except the
/// ones a rewritten record kept (`shared`, large-values.md §15) — a chain is referenced by exactly one
/// record of a snapshot, so a kept chain's only old referrer is in an orphaned leaf — and each chain's
/// page count follows from its external pointer's stored length. The walk reads orphaned GiST nodes and
/// orphaned leaves of tables with spillable columns.
pub(crate) fn orphaned_tree_pages(
    prev: &Snapshot,
    kept: &HashSet<u32>,
    shared: &HashSet<u32>,
    paging: &SharedPaging,
    cap: Cap,
) -> Result<u64> {
    let mut count = 0u64;
    for st in prev.stores_iter() {
        if let Some(root) = st.tree_root() {
            let shape = any_spillable(st.col_types()).then(|| st.shape());
            count += orphaned_node_pages(root, kept, shared, paging, shape, cap)?;
        }
    }
    let mut seen_gist = HashSet::new();
    for st in prev.index_stores_iter() {
        if let Some(tree) = &st.disk_gist {
            tree.pages(&mut seen_gist, Some(kept), |_| count += 1)?;
        }
        if let Some(root) = st.tree_root() {
            count += orphaned_node_pages(root, kept, shared, paging, None, cap)?;
        }
    }
    Ok(count)
}

fn orphaned_node_pages(
    node: &Node,
    kept: &HashSet<u32>,
    shared: &HashSet<u32>,
    paging: &SharedPaging,
    shape: Option<&Arc<LeafShape>>,
    cap: Cap,
) -> Result<u64> {
    let page = node.page_ref();
    if page.page == 0 || kept.contains(&page.page) {
        return Ok(0);
    }
    if node.children.is_empty() {
        return orphaned_leaf_pages(page, shared, paging, shape, cap);
    }
    let mut count = 1;
    for child in &node.children {
        count += match child {
            Child::Resident(n) => orphaned_node_pages(n, kept, shared, paging, shape, cap)?,
            Child::OnDisk(p) if kept.contains(&p.page) => 0,
            Child::OnDisk(p) => orphaned_leaf_pages(*p, shared, paging, shape, cap)?,
        };
    }
    Ok(count)
}

/// Read every variable-width value of the leaf `block` that may own an overflow chain, lazily, and
/// hand each to `visit`: the walks that look for chains (reachability, the orphan count). A value
/// of a packed-array region is inline-plain and is skipped unread. The values are discarded by the
/// caller — only an external pointer matters — so their resolution handles are deliberately dead,
/// and an inline-deferred body's block offset is not meaningful.
fn for_each_chain_value(
    block: &[u8],
    n: usize,
    shape: &Arc<LeafShape>,
    cap: Cap,
    visit: &mut dyn FnMut(Value) -> Result<()>,
) -> Result<()> {
    let shared = Arc::new(block.to_vec());
    let payload = &shared[PAGE_HEADER..];
    let dirs = parse_pax_leaf(payload, n, shape)?;
    for (c, ty) in shape.col_types.iter().enumerate() {
        if fixed_value_width(ty).is_some() {
            continue;
        }
        for i in 0..n {
            let Some(span) = dirs.chain_span(payload, c, i) else {
                continue;
            };
            visit(read_value_lazy(
                &shape.col_types,
                c,
                &shared,
                0,
                span,
                cap,
                &std::sync::Weak::new(),
            )?)?;
        }
    }
    Ok(())
}

/// One orphaned leaf page plus the overflow pages its external values own.
fn orphaned_leaf_pages(
    page_idx: PageRef,
    kept_chains: &HashSet<u32>,
    paging: &SharedPaging,
    shape: Option<&Arc<LeafShape>>,
    cap: Cap,
) -> Result<u64> {
    let Some(shape) = shape else {
        return Ok(1);
    };
    let block = paging.read_body(page_idx)?;
    let page = parse_page(&block)?;
    if page.page_type != PAGE_LEAF {
        return Err(corrupt("expected a B-tree leaf page"));
    }
    let n = page.item_count as usize;
    let mut count = 1u64;
    for_each_chain_value(&block, n, shape, cap, &mut |v| {
        let stored = match v {
            Value::Unfetched(Unfetched::External { first, len, .. })
                if !kept_chains.contains(&first.page) =>
            {
                len as usize
            }
            Value::Unfetched(Unfetched::ExternalComp {
                first, stored_len, ..
            }) if !kept_chains.contains(&first.page) => stored_len as usize,
            _ => return Ok(()),
        };
        count += stored.div_ceil(cap.chain()) as u64;
        Ok(())
    })?;
    Ok(count)
}

/// When set, every file commit recounts its live pages by a reachability walk and panics if the
/// incremental count differs (test tooling: the conformance harness's disk pass and per-core tests).
pub static VERIFY_LIVE_PAGES: std::sync::atomic::AtomicBool =
    std::sync::atomic::AtomicBool::new(false);

/// Recount `live` by reachability and compare it with the incremental count ([`VERIFY_LIVE_PAGES`]). Runs after the commit's body pages are written, so the
/// walk reads the new catalog and traces both retained and newly written GiST nodes.
pub(crate) fn verify_live_count(
    snap: &Snapshot,
    paging: &SharedPaging,
    write: &IncrementalWrite,
    live: LiveCount,
) -> Result<()> {
    if !VERIFY_LIVE_PAGES.load(Ordering::Relaxed) {
        return Ok(());
    }
    let walked = reachable_pages(snap, paging, Some(write))?.len() as u64;
    assert_eq!(
        walked,
        u64::from(live.live),
        "incremental live page count diverged from the reachability walk"
    );
    Ok(())
}

/// Allocates page indices for an incremental commit: the **free-list** first (lowest index, the
/// pages a prior root abandoned — spec/fileformat/format.md *Reclamation*), then fresh indices at
/// the high-water once the free-list is exhausted. The free-list is pre-sorted ascending, so
/// lowest-first allocation is deterministic and the bytes stay cross-core identical. Reusing a free
/// page is torn-write-safe: it left the free-list only here, becoming part of the new committed
/// version, so it is reachable from no fallback snapshot.
struct PageAlloc<'a> {
    exhausted: bool,
    free: &'a [u32],
    cursor: usize,
    next: u32,
    /// Whether this commit draws from the free-list. `false` ⇒ allocate high-water only, leaving the
    /// whole free-list unconsumed (`cursor` stays 0, so `free_remaining` carries it all through for
    /// persistence): the reader-liveness watermark defers reusing a page a still-open reader on an older
    /// snapshot could observe (transactions.md §8 — the free-list generation gate). Reconstruct-on-open
    /// and the single-handle case leave it `true` (oldest_live == committed ⇒ no page is still observed),
    /// so the on-disk byte layout is unchanged whenever no reader pins an older version.
    reuse: bool,
    /// When set, restricts reuse to these free pages — while a relaxed batch is pending, only the
    /// pages already free at the floor (spec/design/validated-cow.md §4 rule 3). A free page it
    /// passes over stays on the list (`skipped`). `None` allows every free page.
    allowed: Option<&'a HashSet<u32>>,
    skipped: Vec<u32>,
}

impl PageAlloc<'_> {
    fn take(&mut self) -> u32 {
        while self.reuse && self.cursor < self.free.len() {
            let p = self.free[self.cursor];
            self.cursor += 1;
            if self.allowed.is_none_or(|allowed| allowed.contains(&p)) {
                return p;
            }
            self.skipped.push(p);
        }
        let p = self.next;
        if let Some(next) = self.next.checked_add(1) {
            self.next = next;
        } else {
            self.exhausted = true;
        }
        p
    }
}

impl Snapshot {
    /// Assemble the dirty body pages for an **incremental** commit,
    /// appending page allocation from `start_page` (the on-disk high-water) — the write path's
    /// counterpart to the whole-image `to_image` (spec/fileformat/format.md, *Allocation & incremental
    /// commit*). Only **dirty** nodes are emitted (clean subtrees keep their pages — the incremental
    /// win); the catalog tree is edited for the entries that changed (a moved root is its table's
    /// state entry) and its dirty nodes are written like any tree's. The
    /// dirty nodes' set-once page ids are assigned here. The page size was validated at file
    /// creation, so no size check is repeated.
    /// Assembles only the dirty trees (v25: the persisted `page_type 7` free-list
    /// pages are serialized separately by the durable path *after* an in-commit reachability walk, so
    /// this-commit's fresh orphans are reclaimed into the persisted list — [`serialize_free_list`]).
    pub(crate) fn incremental_image(
        &mut self,
        page_size: u32,
        start_page: u32,
        free: &[u32],
        reuse: bool,
        paging: Option<&Arc<SharedPaging>>,
    ) -> Result<IncrementalWrite> {
        self.incremental_image_allowed(page_size, start_page, free, reuse, None, paging)
    }

    /// [`incremental_image`](Self::incremental_image) with reuse restricted to `allowed` (`None`:
    /// every free page — validated-cow.md §4 rule 3).
    /// Deferral (deferred-interior.md §9.4): the root of every tree a commit serializes, in
    /// serialization order -- each table's data tree, then its non-GiST index trees (GiST uses
    /// its own page types and keeps no B-tree pages).
    pub(crate) fn each_committed_tree(&self, f: &mut dyn FnMut(&Arc<Node>)) {
        let mut tables = self.catalog_and_stores();
        tables.sort_by(|a, b| a.0.cmp(b.0));
        for (_, table, store) in &tables {
            if let Some(root) = store.tree_root() {
                f(root);
            }
            for idx in &table.indexes {
                if idx.kind == IndexKind::Gist {
                    continue;
                }
                if let Some(root) = self.index_store(&idx.name).tree_root() {
                    f(root);
                }
            }
        }
    }

    pub(crate) fn incremental_image_allowed(
        &mut self,
        page_size: u32,
        start_page: u32,
        free: &[u32],
        reuse: bool,
        allowed: Option<&HashSet<u32>>,
        paging: Option<&Arc<SharedPaging>>,
    ) -> Result<IncrementalWrite> {
        self.incremental_image_deferred(
            page_size,
            start_page,
            free,
            reuse,
            allowed,
            paging,
            None,
            CatPlan::default(),
        )
    }

    /// [`incremental_image_allowed`](Self::incremental_image_allowed) under the deferred-interior
    /// prototype (deferred-interior.md §9): with `d`, the interiors the plan retains keep their page.
    /// `cat` is the catalog steps of the plan ([`CatPlan`]).
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn incremental_image_deferred(
        &mut self,
        page_size: u32,
        start_page: u32,
        free: &[u32],
        reuse: bool,
        allowed: Option<&HashSet<u32>>,
        paging: Option<&Arc<SharedPaging>>,
        mut d: Option<&mut remap::DeferCtx>,
        cat: CatPlan,
    ) -> Result<IncrementalWrite> {
        let target = paging;
        let paging = target.map(Arc::as_ref);
        let ps = page_size as usize;
        let seal = Sealer::of(ps, paging).stamped(self.txid); // self.txid is the txid this commit publishes
        let cap = seal.cap;
        // Every check that can refuse the commit runs before the first page is sealed, so a refusal
        // draws no nonce (encrypted.md §8).
        check_catalog_text_lengths(self)?;

        let mut tables = self.catalog_and_stores();
        tables.sort_by(|a, b| a.0.cmp(b.0));

        // Allocate from the free-list first (reclaiming dead pages), then extend the file — unless the
        // watermark defers reuse (`reuse` false), in which case only the high-water is drawn and the whole
        // free-list carries through unconsumed for persistence (`PageAlloc::reuse`, transactions.md §8).
        let mut alloc = PageAlloc {
            exhausted: false,
            free,
            cursor: 0,
            next: start_page,
            reuse,
            allowed,
            skipped: Vec::new(),
        };

        let mut pages: Vec<(u32, Vec<u8>)> = Vec::new();
        let mut kept: HashSet<u32> = HashSet::new();
        let mut shared: HashSet<u32> = HashSet::new();
        let mut gist_roots = Vec::new();
        let mut root_data_page = vec![PageRef::NONE; tables.len()];
        let mut index_roots: Vec<Vec<PageRef>> = vec![Vec::new(); tables.len()];
        for (ti, (_, table, store)) in tables.iter().enumerate() {
            if let Some(root) = store.tree_root() {
                // The store's writer lends it its compression memo while the transaction lives,
                // so the leaves it wrote encode without compressing their values again.
                let memo = store.compress_memo();
                root_data_page[ti] = serialize_dirty(
                    root,
                    store.shape(),
                    memo.as_deref(),
                    seal,
                    &mut alloc,
                    &mut pages,
                    &mut kept,
                    &mut shared,
                    paging,
                    &mut d,
                )?;
            }
            // The table's index trees follow its data tree, in catalog (name) order — only
            // their dirty nodes are written, like any tree (spec/fileformat/format.md
            // "Allocation & incremental commit"). Index records carry no value columns (empty
            // `col_types`).
            for idx in &table.indexes {
                let r = if idx.kind == IndexKind::Gist {
                    let store = self.index_store(&idx.name);
                    if let Some(tree) = &store.disk_gist
                        && target.is_some_and(|p| tree.on_pager(p))
                    {
                        // Immutable subtree: the root alone protects every child.
                        if !kept.insert(tree.root.page) {
                            return Err(corrupt("GiST page retained twice"));
                        }
                        index_roots[ti].push(tree.root);
                        gist_roots.push((idx.name.clone(), Some(tree.clone())));
                        continue;
                    }
                    let reuse = target.map(|p| (p, &mut kept));
                    let mut a = || alloc.take();
                    serialize_gist_index(self, table, idx, cap, reuse, &mut a, &mut |p| {
                        // A tree rebuilt from valid leaf keys always fits; an oversized node means
                        // the loaded keys were corrupt.
                        if p.payload.len() > cap.c {
                            return Err(corrupt("GiST node overflows its page"));
                        }
                        let (bytes, tag) = seal.page(
                            p.page_no,
                            p.page_type,
                            0,
                            p.item_count,
                            PageRef::NONE,
                            &p.payload,
                        )?;
                        pages.push((p.page_no, bytes));
                        Ok(tag)
                    })?
                } else {
                    let istore = self.index_store(&idx.name);
                    match istore.tree_root() {
                        Some(root) => serialize_dirty(
                            root,
                            istore.shape(),
                            None,
                            seal,
                            &mut alloc,
                            &mut pages,
                            &mut kept,
                            &mut shared,
                            paging,
                            &mut d,
                        )?,
                        None => PageRef::NONE,
                    }
                };
                if idx.kind == IndexKind::Gist
                    && let Some(paging) = target
                {
                    let tree = (r.page != 0).then(|| {
                        crate::gist::disk::DiskGist::new(
                            paging.clone(),
                            r,
                            alloc.next,
                            crate::gist::disk::gist_ops(table, idx),
                        )
                    });
                    gist_roots.push((idx.name.clone(), tree));
                }
                index_roots[ti].push(r);
            }
        }

        // The catalog tree (format.md *Catalog*, *Commit*): edit it now that the other trees' roots
        // are known, then write its dirty nodes like any tree's.
        let keys: Vec<String> = tables.iter().map(|(k, _, _)| k.to_string()).collect();
        let facts = table_facts(&tables, &root_data_page, &index_roots);
        let mut store = match self.cat_store() {
            Some(store) => store.clone(),
            None => new_cat_store(cap, self.store_paging()),
        };
        let mut sync =
            self.sync_catalog(&mut store, self.cat_sync.as_deref(), &keys, &facts, cap)?;
        if cat.must_write
            && pages.is_empty()
            && store.tree_root().is_none_or(|r| r.page_ref().page != 0)
        {
            // A relaxed commit writes at least one page: put the database entry
            // (catalog-tree.md §3.3).
            cat_touch(&mut store)?;
        }
        cat_migrate(&mut store, cat_migrate_target(cat.migrate, &alloc))?;
        if let Some(d) = d.as_deref_mut() {
            d.plan_catalog(store.tree_root());
        }
        let root = match store.tree_root() {
            Some(r) => serialize_dirty(
                r,
                cat_shape(),
                None,
                seal,
                &mut alloc,
                &mut pages,
                &mut kept,
                &mut shared,
                paging,
                &mut d,
            )?,
            None => PageRef::NONE,
        };
        // The tree's content is named by the page its root was just written to.
        sync.root = root.page;
        let cat_grew = self.cat_grew || sync.grew;
        if alloc.exhausted {
            return Err(EngineError::new(
                SqlState::ProgramLimitExceeded,
                "database page limit exceeded",
            ));
        }
        let (retained, retained_ids, remap) = match d {
            Some(d) => (
                d.retained,
                std::mem::take(&mut d.retained_ids),
                Some(Arc::new(d.remap.clone())),
            ),
            None => (0, Vec::new(), None),
        };
        let write = IncrementalWrite {
            pages,
            root,
            page_count: alloc.next,
            // Both ascending, skipped first.
            free_remaining: {
                let mut rest = std::mem::take(&mut alloc.skipped);
                rest.extend_from_slice(&alloc.free[alloc.cursor..]);
                rest
            },
            kept,
            shared_chains: shared,
            gist_roots,
            cat_grew,
            retained,
            retained_ids,
            remap,
        };
        self.set_cat_store(store);
        self.cat_sync = Some(Arc::new(sync));
        self.cat_grew = cat_grew;
        Ok(write)
    }
}

/// The catalog steps of an incremental commit's plan (format.md *Catalog*, *Commit* step 2;
/// *Deferral* step 5).
#[derive(Clone, Copy, Default)]
pub(crate) struct CatPlan {
    /// The plan must write at least one page (a relaxed commit, validated-cow.md §4, or a page
    /// client's, spec/pageservice/README.md §3.5), so one that would write none rewrites a catalog
    /// tree leaf.
    pub(crate) must_write: bool,
    /// The page that blocks trailing truncation ([`remap::migrate_hint`]), which the plan moves when
    /// it is a node of the catalog tree (0: none).
    pub(crate) migrate: u32,
}

/// Serialize the full free-list `persist` (ascending — the pages dead at the new committed snapshot,
/// including this commit's fresh orphans) into a `page_type 7` chain (v25 — spec/fileformat/format.md
/// *Free-list page*), and return the chain pages, its head (`0` when empty), the list actually
/// persisted (`persist` minus the pages the chain itself occupies), and the new high-water.
///
/// The chain's own pages are drawn from `safe` — the subset of the free-list that is dead at the
/// **fallback** (prior) snapshot too (`free_remaining`), so overwriting them this commit is
/// torn-write-safe — **not** from the high-water, so persisting the free-list does not grow the file.
/// The high-water is extended only if `safe` is exhausted (rare: a large delete on an otherwise-tight
/// file). A free-list page is consumed here, so it never appears in the list it carries; this
/// commit's fresh orphans (in `persist`, not in `safe`) are persisted but not reused until the next
/// commit (the watermark — they are still reachable from the fallback). The chain is sealed last
/// page first (encrypted.md §7).
fn serialize_free_list(
    persist: &[u32],
    safe: &[u32],
    seal: Sealer<'_>,
    next: u32,
) -> Result<(Vec<(u32, Vec<u8>)>, PageRef, Vec<u32>, u32)> {
    // Nothing worth persisting when it would take the whole list to hold itself (empty, or a lone
    // page): leave the residue in RAM, reclaimed at the next compaction (a bounded transient leak).
    if persist.len() < 2 {
        return Ok((Vec::new(), PageRef::NONE, persist.to_vec(), next));
    }
    let per = (seal.cap.chain() / 4).max(1);
    // Draw free-list pages (from `safe`, then the high-water) until they hold every entry that then
    // remains. Each page drawn from `safe` also *removes* itself from what must be held (it is in
    // `persist`), so the loop converges; a high-water page adds a slot without shrinking the content.
    let mut fl_ids: Vec<u32> = Vec::new();
    let mut si = 0usize;
    let mut hw = next;
    let mut safe_drawn = 0usize;
    loop {
        let content = persist.len() - safe_drawn;
        if content.div_ceil(per) <= fl_ids.len() {
            break;
        }
        if si < safe.len() {
            fl_ids.push(safe[si]);
            si += 1;
            safe_drawn += 1;
        } else {
            fl_ids.push(hw);
            hw = hw.checked_add(1).ok_or_else(|| {
                EngineError::new(
                    SqlState::ProgramLimitExceeded,
                    "database page limit exceeded",
                )
            })?;
        }
    }
    // The persisted list is `persist` minus the pages drawn from it (the first `safe_drawn` fl_ids).
    let drawn: HashSet<u32> = fl_ids[..safe_drawn].iter().copied().collect();
    let persisted: Vec<u32> = persist
        .iter()
        .copied()
        .filter(|p| !drawn.contains(p))
        .collect();
    let mut pages = Vec::with_capacity(fl_ids.len());
    let mut next_page = PageRef::NONE;
    for (ci, &page_no) in fl_ids.iter().enumerate().rev() {
        let lo = (ci * per).min(persisted.len());
        let chunk = &persisted[lo..((ci + 1) * per).min(persisted.len())];
        let mut payload = Vec::with_capacity(chunk.len() * 4);
        for &e in chunk {
            payload.extend_from_slice(&e.to_be_bytes());
        }
        let (bytes, tag) = seal.page(
            page_no,
            PAGE_FREELIST,
            0,
            chunk.len() as u32,
            next_page,
            &payload,
        )?;
        pages.push((page_no, bytes));
        next_page = PageRef { page: page_no, tag };
    }
    pages.reverse();
    Ok((pages, next_page, persisted, hw))
}

/// Read a persisted free-list (v25) by following the `page_type 7` chain from `head` (meta offset
/// 28) through the pager, collecting every free page index. `head == 0` is an empty free-list. The
/// inverse of the free-list serialization in [`Snapshot::incremental_image`]; replaces the v24
/// reconstruct-on-open reachability walk (spec/fileformat/format.md *Reclamation*).
pub(crate) fn read_free_list(
    paging: &SharedPaging,
    head: PageRef,
    page_count: u32,
    protected: &HashSet<u32>,
) -> Result<Vec<u32>> {
    Ok(read_free_list_chain(paging, head, page_count, protected)?.0)
}

/// [`read_free_list`] that also returns the chain's own pages, in chain order: the next commit
/// orphans them (incremental-reclaim.md §3.1).
pub(crate) fn read_free_list_chain(
    paging: &SharedPaging,
    head: PageRef,
    page_count: u32,
    protected: &HashSet<u32>,
) -> Result<(Vec<u32>, Vec<u32>)> {
    let cap = paging.cap();
    let first = cap.first_body();
    let mut chain = HashSet::new();
    let mut chain_ids = Vec::new();
    let mut free = Vec::new();
    let mut p = head;
    while p.page != 0 {
        if p.page < first || p.page >= page_count || !chain.insert(p.page) {
            return Err(corrupt("invalid free-list chain"));
        }
        chain_ids.push(p.page);
        let block = paging.read_body(p)?;
        let page = parse_page(&block)?;
        if page.page_type != PAGE_FREELIST {
            return Err(corrupt("expected a free-list page"));
        }
        let (next, content) = chain_content(&page, cap)?;
        let mut pos = 0usize;
        for _ in 0..page.item_count {
            let id = read_u32(content, &mut pos)?;
            if id < first
                || id >= page_count
                || free.last().is_some_and(|last| id <= *last)
                || protected.contains(&id)
            {
                return Err(corrupt("invalid free-list entry"));
            }
            free.push(id);
        }
        p = next;
    }
    if free.iter().any(|p| chain.contains(p)) {
        return Err(corrupt("free list contains its own chain"));
    }
    Ok((free, chain_ids))
}

/// Assign a page to one **dirty** node (and its dirty descendants) post-order, appending each as a
/// full `page_size` page to `pages`, and return the pointer to this node's page. A **clean** node
/// (already persisted, `page != 0`) short-circuits: its whole subtree is on disk unchanged
/// (copy-on-write only rebuilds the modified path), so nothing is written and its existing page (and
/// tag) is returned. The node's set-once page id and tag are stored here — safe on the shared tree,
/// since a node is otherwise immutable (P5.3b). Mirrors `serialize_node` for the byte layout; a
/// leaf's fresh overflow chains are sealed before the leaf (encrypted.md §7).
#[allow(clippy::too_many_arguments)]
fn serialize_dirty(
    node: &Arc<Node>,
    shape: &LeafShape,
    memo: Option<&CompressMemo>,
    seal: Sealer<'_>,
    alloc: &mut PageAlloc,
    pages: &mut Vec<(u32, Vec<u8>)>,
    kept: &mut HashSet<u32>,
    shared: &mut HashSet<u32>,
    paging: Option<&SharedPaging>,
    d: &mut Option<&mut remap::DeferCtx>,
) -> Result<PageRef> {
    let existing = node.page_ref();
    if existing.page != 0 {
        kept.insert(existing.page);
        return Ok(existing);
    }
    let mut child_pages = Vec::with_capacity(node.children.len());
    let mut moved = Vec::new();
    for (i, child) in node.children.iter().enumerate() {
        // A `Resident` child recurses (dirty descendants get pages); an `OnDisk` child is a clean
        // leaf already durable at its page — keep it, write nothing (the incremental-commit win).
        let cp = match child {
            Child::Resident(n) => {
                if n.page_ref().page == 0 {
                    moved.push(i);
                }
                serialize_dirty(n, shape, memo, seal, alloc, pages, kept, shared, paging, d)?
            }
            Child::OnDisk(p) => {
                kept.insert(p.page);
                *p
            }
        };
        child_pages.push(cp);
    }
    // Deferral (deferred-interior.md §9.4): an interior the plan retains keeps its page; each child
    // that moved off the page its slot resolved to takes an entry keyed by this page and that slot,
    // overwriting any earlier one.
    if let Some(d) = d.as_deref_mut()
        && !node.children.is_empty()
        && node.origin.page != 0
        && d.retain.contains(&node.origin.page)
    {
        for &i in &moved {
            let Child::Resident(c) = &node.children[i] else {
                unreachable!("a moved child is resident")
            };
            if child_pages[i].page != c.origin.page {
                d.remap.set(node.origin.page, i as u16, child_pages[i]);
            }
        }
        // plan_deferral counted exactly the entries this adds, so this is a logic error.
        assert!(
            d.remap.len() <= d.capacity,
            "deferral plan overran the remap list"
        );
        node.set_page_ref(node.origin); // its page and, in an encrypted file, that page's tag
        d.retained += 1;
        d.retained_ids.push(node.origin.page);
        return Ok(node.origin);
    }
    let n = node.len() as u32;
    // Encode a leaf's records, spilling over-large values to overflow pages drawn from the same
    // allocator (free-list first, then high-water — large-values.md §12). A dirty leaf may carry
    // rows the lazy load left deferred (a sibling row's mutation dirtied them), and an UPDATE's new
    // row carries its unassigned large values deferred: each is written from its stored bytes, and
    // a deferred external value keeps its existing chain (large-values.md §15) — no chain read, no
    // decompression, no chain write. An INTERIOR node is the record-free keys+children skeleton
    // (v24) — no values, no chains. Scoped so the `&mut alloc` borrow ends before this node's own
    // page is allocated.
    let (page_type, payload) = {
        let mut take = || alloc.take();
        if node.children.is_empty() {
            let mut src = ChainSource {
                paging,
                share: true,
                shared: Vec::new(),
            };
            let payload = if node.lazy.is_some() {
                // A leaf that keeps rows of its page undecoded (leaf_lazy.rs).
                leaf_lazy::encode_lazy_leaf(node, shape, seal, &mut take, pages, &mut src, memo)?
            } else {
                let rows: Vec<&[Value]> = node.vals.iter().map(Vec::as_slice).collect();
                encode_leaf_pax(
                    shape, &node.keys, &rows, seal, &mut take, pages, &mut src, memo,
                )?
            };
            shared.extend(src.shared);
            (PAGE_LEAF, payload)
        } else {
            (
                PAGE_INTERIOR,
                encode_interior(&node.keys, &child_pages, seal.cap),
            )
        }
    };
    if payload.len() > seal.cap.c {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            "a record larger than the per-row limit is not supported",
        ));
    }
    let index = alloc.take();
    let (bytes, tag) = seal.page(index, page_type, 0, n, PageRef::NONE, &payload)?;
    let page = PageRef { page: index, tag };
    node.set_page_ref(page);
    pages.push((index, bytes));
    Ok(page)
}

impl Engine {
    /// Serialize the whole committed state to a single on-disk image (spec/fileformat/format.md).
    /// A thin wrapper over [`Snapshot::to_image`] for the committed snapshot — `txid` is written
    /// into both meta slots. (The writer's working snapshot is serialized directly via
    /// `Snapshot::to_image` at commit; this serves callers/tests holding a `Engine`.)
    pub fn to_image(&self, page_size: u32, txid: u64) -> Result<Vec<u8>> {
        self.committed().to_image(page_size, txid)
    }

    /// [`to_image`](Engine::to_image) in the encrypted variant under this database's own keys (the
    /// tests' and compaction's from-scratch image of an encrypted file); plaintext when the database
    /// is not encrypted.
    pub(crate) fn to_image_own(&self, page_size: u32, txid: u64) -> Result<Vec<u8>> {
        let codec = self.paging.as_ref().and_then(|p| p.codec().cloned());
        self.committed()
            .to_image_sealed(page_size, txid, codec.as_deref())
    }

    /// Reconstruct a database from an on-disk image (inverse of `to_image`) over a fresh empty
    /// environment. Returns a structured `data_corrupted` (XX001) error for any malformed input.
    pub fn from_image(image: &[u8]) -> Result<Engine> {
        Engine::from_image_in(image, &crate::environment::Environment::default())
    }

    /// [`from_image`](Engine::from_image) over the environment `env` (spec/design/environment.md):
    /// the image's collation references resolve against it.
    pub(crate) fn from_image_in(
        image: &[u8],
        env: &crate::environment::Environment,
    ) -> Result<Engine> {
        // B3 (bplus-reshape.md): the image becomes the engine's byte store — a `MemoryBlockStore`
        // read through the SAME demand-paged loader, pager, and Packed leaf path as a file (one
        // read path; the eager whole-image `read_tree` loader is gone). The pool is pinned
        // (unbounded): an in-memory database is resident by definition (§5), so `cache_bytes`
        // bounds only file-backed eviction and the observable default is unchanged.
        if image.len() < 12 {
            return Err(corrupt("image smaller than a meta header"));
        }
        let page_size = read_u32_at(image, 8)? as usize;
        if !page_size_valid(page_size) || image.len() < page_size * 2 {
            return Err(corrupt("invalid page size"));
        }
        let store = crate::blockstore::MemoryBlockStore::new(image.to_vec());
        let pager = Pager::from_store(Box::new(store))?;
        Engine::open_paged(pager, usize::MAX, env, None)
    }

    /// Open a file-backed database **demand-paged** (spec/design/pager.md, P6.4b): load only the
    /// interior B-tree **skeleton** resident, leaving each leaf an `OnDisk` page faulted through the
    /// bounded buffer pool on access — so the resident set is bounded by the pool, not the file size.
    /// The inverse of an incremental commit, reading pages through `pager` instead of a whole image.
    ///
    /// This slice reads every leaf page once (to count its rows for `len` and mark it reachable for
    /// the free-list), then discards it — memory stays bounded (only the skeleton is retained), but
    /// open is O(pages). Making open O(skeleton) needs a per-subtree row count in the format (a
    /// deferred follow-on, pager.md §6); the residency win — a bounded *resident* set — already holds.
    ///
    /// The file's collation references resolve against `env`, which becomes the handle's environment
    /// (spec/design/environment.md).
    pub(crate) fn open_paged(
        mut pager: Pager,
        capacity: usize,
        env: &crate::environment::Environment,
        credential: Option<&crate::crypto::Credential>,
    ) -> Result<Engine> {
        let page_size = pager.page_size() as usize;
        if !page_size_valid(page_size) {
            return Err(corrupt("invalid page size"));
        }
        let codec = unlock_pager(&mut pager, credential, env)?;
        let paging = SharedPaging::with_codec(pager, capacity, codec);
        Self::open_shared_paging(paging, env)
    }

    /// Reload the newest committed snapshot through an existing pager/pool: a page-service owner
    /// adopting its clients' commits, or a client adopting the owner's. The caller invalidates any
    /// rewritten page first, so the buffer pool stays valid and only the catalog/interior skeleton
    /// changes.
    /// Collation references resolve against `env`.
    pub(crate) fn open_shared_paging(
        paging: Arc<SharedPaging>,
        env: &crate::environment::Environment,
    ) -> Result<Engine> {
        Self::open_shared_paging_at(paging, env, LoadAt::default())
    }

    /// [`open_shared_paging`](Engine::open_shared_paging) adjusted by `at` for a backup's walk
    /// (spec/design/page-service.md §9): `at.meta` names the version to load instead of the one
    /// recovery selects, and `at.gist` sees every GiST R-tree page the load reads. A load at a given
    /// meta leaves the engine's free list empty: an older version's free list may name pages a newer
    /// commit reused, which the pager's current recovery dependencies would misreport as corrupt.
    pub(crate) fn open_shared_paging_at(
        paging: Arc<SharedPaging>,
        env: &crate::environment::Environment,
        at: LoadAt<'_>,
    ) -> Result<Engine> {
        let page_size = paging.pager().page_size() as usize;
        if !page_size_valid(page_size) {
            return Err(corrupt("invalid page size"));
        }

        let given = at.meta.is_some();
        let meta = if let Some(m) = at.meta {
            m.clone()
        } else {
            let mut pg = paging.pager();
            let blocks = [pg.read_block(0)?, pg.read_block(1)?];
            let mut candidates: Vec<_> = blocks
                .iter()
                .enumerate()
                .filter_map(|(slot, b)| parse_meta(b).map(|m| (m, b, slot as u32)))
                .collect();
            candidates.sort_by_key(|c| std::cmp::Reverse(c.0.txid));
            let mut selected = None;
            let encrypted = paging.codec().is_some();
            for (mut m, bytes, slot) in candidates {
                // A slot of the other variant is not a candidate of this file (encrypted.md §6;
                // the unlock already refused files whose valid slots disagree).
                if (m.suite != 0) != encrypted {
                    continue;
                }
                let physical = pg.allocated_pages();
                let protected = if pg.trusts_meta() {
                    // A page client adopts the owner's meta as served (page-service.md §5.3).
                    Some(Arc::new(HashSet::new()))
                } else if let Some(pages) = pg.cached_validation(bytes) {
                    Some(pages)
                } else {
                    // The stamp window's floor is the other slot when it is older (manifest-crc32.md
                    // §2.1); otherwise it is unknown and the CRC is the only check.
                    let window = match parse_meta(&blocks[(slot ^ 1) as usize]) {
                        Some(other) if other.txid < m.txid => commit_manifest::StampWindow {
                            floor: other.txid,
                            newest: m.txid,
                        },
                        _ => commit_manifest::StampWindow::NONE,
                    };
                    commit_manifest::validate(bytes, physical, window, |id, buf| {
                        pg.read_block_into(id, buf)
                    })?
                    .map(Arc::new)
                };
                if let Some(protected) = protected {
                    // An encrypted meta is authenticated after keyless selection; a CRC-valid meta
                    // that fails its tag was tampered with — `XX001`, never a fallback.
                    if let Some(codec) = paging.codec() {
                        let chain = commit_manifest::chain_pages(bytes, |id| pg.read_block(id))?;
                        let verified = codec.verify_meta(slot, bytes, &chain);
                        if verified.is_err() && pg.trusts_meta() {
                            // A page client is served the meta without its slot; it authenticates
                            // under either slot index (encrypted.md §14).
                            codec.verify_meta(slot ^ 1, bytes, &chain)?;
                        } else {
                            verified?;
                        }
                    }
                    let mut floor_slot = slot;
                    let other_bytes = &blocks[(slot ^ 1) as usize];
                    if let Some(other) = parse_meta(other_bytes) {
                        // Parity is safe only when the sibling's manifest also validates.
                        // Keep the selected generation's protected set unchanged.
                        if other.txid == m.txid
                            && other.suite == m.suite
                            && other.page_count <= physical
                            && (pg.trusts_meta()
                                || pg.cached_validation(other_bytes).is_some()
                                || commit_manifest::validate(
                                    other_bytes,
                                    physical,
                                    commit_manifest::StampWindow::NONE,
                                    |id, buf| pg.read_block_into(id, buf),
                                )?
                                .is_some())
                        {
                            floor_slot = (m.txid & 1) as u32;
                        }
                    }
                    pg.cache_validation(bytes, Arc::clone(&protected));
                    m.protected = protected;
                    pg.adopt_generation(
                        m.txid,
                        u32::from_be_bytes(bytes[32..36].try_into().unwrap()),
                        u32::from_be_bytes(bytes[40..44].try_into().unwrap()) != 0,
                        floor_slot,
                    );
                    selected = Some(m);
                    break;
                }
            }
            selected.ok_or_else(|| corrupt("no complete valid meta page"))?
        };
        // Deferral (deferred-interior.md §9): the loaded generation's remap list redirects child
        // pointers as the skeleton is read. A selected generation becomes the committed one. A load
        // at a given meta (a backup's walk) reads through that meta's list and leaves the committed
        // state alone.
        let remap = Arc::clone(&meta.remap);
        if !given {
            paging.set_remap(Arc::clone(&remap));
        }

        let cap = paging.cap();
        let mut snap = Snapshot::with_environment(env.clone());
        snap.txid = meta.txid;
        // Bound before any store is registered, so every store takes this file's capacities.
        snap.set_store_paging(paging.clone());
        // v25: the free-list is read from the persisted chain (below), not reconstructed by a
        // reachability walk — so the catalog + skeleton load no longer tracks a `reached` set.
        let cat_page = PageRef {
            page: meta.root_page,
            tag: meta.root_tag,
        };
        let mut statistics_expected: std::collections::HashMap<
            (String, usize),
            (usize, usize, usize),
        > = std::collections::HashMap::new();
        let mut loaded_views: Vec<crate::catalog::ViewDef> = Vec::new();
        let live = LiveCount {
            live: meta.live_pages,
        };
        let mut seen_gist = HashSet::new();
        // Index stores are keyed by index name alone, so a repeated name would share one tree.
        let mut index_names: HashSet<String> = HashSet::new();
        // Whether every composite type registered so far has passed `validate_composite_types`. A
        // table resolves its column types as it is registered, so the types it reaches must be
        // known-present and acyclic first (composite.md §3).
        let mut types_checked = true;
        // The domain entries (v58) read so far, erased together before the first entry after them.
        let mut pending_domains: Vec<crate::catalog::DomainType> = Vec::new();
        // The catalog tree is read whole and handed to the entry loop below as one run of entries,
        // each body given back the fields its key carries (`load_catalog_tree`); a table's roots and
        // row count come from its state entry.
        let tree_cat = load_catalog_tree(&paging, cat_page, &remap)?;
        let payload: &[u8] = &tree_cat.payload;
        // The type directory (group 10) is resolved against the registry first: it sorts last, but
        // every table definition, composite type and domain references it (format.md *Load*).
        // Those entries are decoded before any is built, so the availability their references
        // decide (a typmod, a class rule's class) is final when the first table takes its column
        // types.
        let mut ld = TypeDirLoad::load(&tree_cat.directory, &env.functions().hosts)?;
        let mut predecoded: Vec<Option<Predecoded>> = Vec::with_capacity(tree_cat.items);
        let mut start = 0usize;
        for i in 0..tree_cat.items {
            let mut p = start;
            start = tree_cat.ends[i];
            let obj = match payload.get(p) {
                Some(0) => {
                    p += 1;
                    Predecoded::Table(decode_table_entry(payload, &mut p, &mut ld)?)
                }
                Some(1) => {
                    p += 1;
                    Predecoded::Composite(decode_composite_type_entry(payload, &mut p, &mut ld)?)
                }
                Some(7) => {
                    p += 1;
                    Predecoded::Domain(decode_domain_entry(payload, &mut p, &mut ld)?)
                }
                _ => {
                    predecoded.push(None);
                    continue;
                }
            };
            if p != start {
                return Err(corrupt(
                    "a catalog entry's body is not the length its fields give",
                ));
            }
            predecoded.push(Some(obj));
        }
        ld.finish()?;
        let mut pos = 0usize;
        for i in 0..tree_cat.items {
            if i > 0 && pos != tree_cat.ends[i - 1] {
                // Each body is consumed whole by its entry's decoder (format.md *Catalog*).
                return Err(corrupt(
                    "a catalog entry's body is not the length its fields give",
                ));
            }
            // Each catalog entry is kind-tagged (v9): 1 = a composite-type entry (registered
            // now; its nested refs are validated after the full walk), 0 = a table entry.
            let kind = read_u8(payload, &mut pos)?;
            if kind == 7 {
                // A domain entry (v58): collected, then erased together once every domain is read
                // (they lead the stream after the enums, before any type or table names one).
                let Some(Predecoded::Domain(mut d)) = predecoded[i].take() else {
                    unreachable!("a domain entry is predecoded");
                };
                pos = tree_cat.ends[i];
                ld.bind_data_type(&mut d.ty);
                pending_domains.push(d);
                continue;
            }
            if kind != 6 && !pending_domains.is_empty() {
                resolve_loaded_domains(&mut snap, std::mem::take(&mut pending_domains))?;
            }
            if kind == 6 {
                // An enum-type entry (v57): self-contained; loaded before every other entry, so
                // each table and composite field that names one resolves it.
                let et = decode_enum_type_entry(payload, &mut pos)?;
                snap.put_enum(et);
                continue;
            }
            if kind == 1 {
                let Some(Predecoded::Composite(mut ct)) = predecoded[i].take() else {
                    unreachable!("a composite-type entry is predecoded");
                };
                pos = tree_cat.ends[i];
                for f in &mut ct.fields {
                    ld.bind_data_type(&mut f.ty);
                }
                if snap.domain(&ct.name).is_some() {
                    return Err(corrupt(&format!(
                        "type {} is both a composite and a domain",
                        ct.name
                    )));
                }
                erase_loaded_fields(&snap, &mut ct)?;
                if snap.enum_type(&ct.name).is_some() {
                    return Err(corrupt(&format!(
                        "type {} is both a composite and an enum type",
                        ct.name
                    )));
                }
                snap.put_type(ct);
                types_checked = false;
                continue;
            }
            if kind == 2 {
                // A sequence entry (v12): self-contained, registered directly (no two-pass).
                let s = decode_sequence_entry(payload, &mut pos)?;
                snap.put_sequence(s);
                continue;
            }
            if kind == 3 {
                // A collation snapshot (v17): the baked `.coll` artifact + an `is_default` flag
                // (spec/design/collation.md §5). Registered directly; the default restores the
                // per-database default collation.
                let (coll, is_default) = decode_collation_entry(payload, &mut pos, env)?;
                if is_default {
                    snap.set_default_collation(Some(coll.name.clone()));
                }
                snap.put_collation(std::sync::Arc::new(coll));
                continue;
            }
            if kind == 4 {
                decode_statistics_entry(payload, &mut pos, &mut snap, &mut statistics_expected)?;
                continue;
            }
            if kind == 5 {
                // A view entry (v38): parsed now, validated once every table and view is
                // registered (its dependencies may name later entries).
                loaded_views.push(decode_view_entry(payload, &mut pos)?);
                continue;
            }
            if kind != 0 {
                return Err(corrupt("unknown catalog entry kind"));
            }
            let Some(Predecoded::Table(mut table)) = predecoded[i].take() else {
                unreachable!("a table entry is predecoded");
            };
            pos = tree_cat.ends[i];
            for c in &mut table.columns {
                ld.bind_data_type(&mut c.ty);
                if let (Type::Host(h), Some(d)) = (&c.ty, &mut c.default)
                    && let Some(e) = &h.entry
                {
                    *d = bind_host_default(e, std::mem::replace(d, Value::Null))?;
                }
            }
            erase_loaded_columns(&snap, &mut table)?;
            for idx in &mut table.indexes {
                for key in &mut idx.keys {
                    if let IndexKey::Expr(e) = key
                        && let Some(ty) = &mut e.gist_type
                    {
                        ld.bind_data_type(ty);
                    }
                }
            }
            // The table's roots and row count are its state entry's (format.md *Table state
            // entry*).
            let st = tree_cat
                .state
                .get(&catalog_tree::cat_key(
                    catalog_tree::CAT_GROUP_STATE,
                    &table.name,
                ))
                .filter(|st| st.index_roots.len() == table.indexes.len())
                .ok_or_else(|| {
                    corrupt(&format!("table {} has no matching state entry", table.name))
                })?;
            let (root_data_page, row_count) = (st.root, st.row_count);
            let index_roots = &st.index_roots;
            // Every record stores at least one byte in some leaf — a key-directory entry, or a
            // nonempty stored key in a fixed-key tree (format.md "Leaf node") — so no table
            // holds more rows than the file has room for. Checking keeps a corrupt count from
            // sizing allocations later.
            if row_count as u64 > meta.page_count as u64 * cap.c as u64 {
                return Err(corrupt("table row count exceeds the file"));
            }
            if !types_checked {
                snap.validate_composite_types()?;
                types_checked = true;
            }
            for c in &table.columns {
                if let Some(r) = c.ty.composite_ref()
                    && snap.composite_type(&r.name).is_none()
                {
                    return Err(corrupt(&format!(
                        "table {} references unknown type {}",
                        table.name, r.name
                    )));
                }
                if let Some(r) = c.ty.enum_ref()
                    && snap.enum_type(&r.name).is_none()
                {
                    return Err(corrupt(&format!(
                        "table {} references unknown enum type {}",
                        table.name, r.name
                    )));
                }
            }
            if snap.table(&table.name).is_some() {
                return Err(corrupt(&format!("duplicate table name {}", table.name)));
            }
            for idx in &table.indexes {
                if !index_names.insert(idx.name.clone()) {
                    return Err(corrupt(&format!("duplicate index name {}", idx.name)));
                }
            }
            let name = table.name.clone();
            let has_pk = !table.pk_indices().is_empty();
            let indexes = table.indexes.clone();
            snap.put_table(table, page_size as u32);
            snap.store_mut(&name).attach_paging(paging.clone());
            // The store resolved each column's `ColType` from the (types-first) catalog at
            // `put_table` (spec/design/composite.md §3).
            let shape = snap.store(&name).shape().clone();
            if root_data_page.page != 0 {
                // Reads only the interior spine — leaves stay `OnDisk`; the exact row count was
                // restored from the v28 catalog entry (spec/design/storage.md §6).
                let root = read_skeleton(&paging, root_data_page, &shape, &remap)?;
                let store = snap.store_mut(&name);
                if !has_pk {
                    // Rowids increase in key order. Deletes can leave gaps,
                    // so read the last key instead of using the row count.
                    let mut leaf = Arc::clone(&root);
                    while let Some(child) = leaf.children.last() {
                        leaf = match child {
                            Child::Resident(n) => Arc::clone(n),
                            Child::OnDisk(page) => store.fault_leaf(*page)?,
                        };
                    }
                    let last = leaf
                        .len()
                        .checked_sub(1)
                        .ok_or_else(|| corrupt("non-empty table tree holds no rows"))?;
                    let k = leaf.key_at(last);
                    // A rowid key is the 8-byte i64 encoding; the next rowid must not overflow.
                    let next = (k.len() == 8)
                        .then(|| decode_int(ScalarType::Int64, &k).checked_add(1))
                        .flatten()
                        .ok_or_else(|| corrupt("table rowid key out of range"))?;
                    store.bump_rowid_to(next);
                }
                store.set_skeleton(Some(root), Some(row_count));
            }
            // The table's index trees (v5): zero-column demand-paged stores of entry
            // keys (spec/design/indexes.md §3); no spillable columns, so no overflow
            // collection is ever needed.
            for (idx, &iroot) in indexes.iter().zip(index_roots) {
                let mut istore = TableStore::new_index(cap, idx.kind);
                if iroot.page != 0 {
                    if idx.kind == IndexKind::Gist {
                        let tree = crate::gist::disk::DiskGist::new(
                            paging.clone(),
                            iroot,
                            meta.page_count,
                            crate::gist::disk::gist_ops(
                                snap.table_by_key(&name).expect("table just loaded"),
                                idx,
                            ),
                        );
                        // Only an explicit backup/simulation walk inventories pages.
                        if let Some(hook) = at.gist {
                            tree.pages(&mut seen_gist, None, hook)?;
                        }
                        istore.publish_gist(tree);
                    } else {
                        istore.attach_paging(paging.clone());
                        // An index tree has zero value columns (empty-payload records); its
                        // Packed leaves reconstruct empty rows from a shared empty col-type list.
                        let root = read_skeleton(&paging, iroot, istore.shape(), &remap)?;
                        istore.set_skeleton(Some(root), None);
                    }
                } else {
                    istore.attach_paging(paging.clone());
                }
                snap.put_index_store(idx.name.to_string(), istore);
            }
        }
        if pos != payload.len() {
            return Err(corrupt("trailing bytes in the catalog tree's entries"));
        }
        if tree_cat.state.len() != snap.table_count() {
            return Err(corrupt("a table state entry names no table"));
        }

        for ((table, column), (mcv_count, histogram_count, term_count)) in statistics_expected {
            let statistics = snap
                .column_statistics(&table, column)
                .ok_or_else(|| corrupt("missing statistics summary"))?;
            if statistics.mcv.len() != mcv_count
                || statistics.histogram.len() != histogram_count
                || statistics.terms.as_ref().map_or(0, |t| t.entries.len()) != term_count
            {
                return Err(corrupt("incomplete statistics entry group"));
            }
        }

        // Two-pass: validate the composite-type catalog (existence + acyclicity) — XX001 on a bad
        // reference (spec/design/composite.md §3).
        if !pending_domains.is_empty() {
            resolve_loaded_domains(&mut snap, std::mem::take(&mut pending_domains))?;
        }
        snap.validate_composite_types()?;
        // Function definitions (v76), once every type a signature may name is in place and before
        // any stored expression that may call one is resolved.
        install_loaded_functions(&mut snap, &tree_cat.functions)?;
        // Operator, aggregate and cast definitions (v77), after the functions they name.
        install_loaded_definitions(&mut snap, &tree_cat.definitions)?;
        validate_loaded_references(&snap)?;
        // Every domain's erased base names an existing composite / enum (domain.md §7).
        for d in snap.domains_sorted() {
            if let Some(r) = d.ty.composite_ref()
                && snap.composite_type(&r.name).is_none()
            {
                return Err(corrupt(&format!(
                    "domain {} names unknown type {}",
                    d.name, r.name
                )));
            }
            if let Some(r) = d.ty.enum_ref()
                && snap.enum_type(&r.name).is_none()
            {
                return Err(corrupt(&format!(
                    "domain {} names unknown enum {}",
                    d.name, r.name
                )));
            }
        }
        // Views (v38): structural checks only — the bodies are parsed, never planned (views.md §3).
        install_views(&mut snap, loaded_views)?;
        // Register the statement-visible GiST roots without descending into them.
        snap.refresh_gist_trees()?;
        snap.adopt_catalog_tree(tree_cat);
        let mut db = Engine::new();
        db.set_environment(env.clone());
        db.page_size = page_size as u32;
        db.page_count = meta.page_count;
        // v25: load the free-list directly from the persisted chain (meta offset 28) — no
        // reachability walk (spec/fileformat/format.md *Reclamation*).
        if !given {
            (db.free_pages, db.free_chain) = read_free_list_chain(
                &paging,
                PageRef {
                    page: meta.free_list_head,
                    tag: meta.free_list_tag,
                },
                meta.page_count,
                &meta.protected,
            )?;
        }
        // Every persisted free page is dead at the committed version (the free-list is "as of" meta.txid),
        // so its reuse generation is meta.txid: at open oldest_live == committed and any later reader pins
        // ≥ the committed version, so reuse is safe (transactions.md §8, the free-list generation gate).
        db.free_gen_txid = meta.txid;
        // Seed the within-session compaction trigger with the live estimate (`page_count` minus the
        // free-list), so the first commit after open does not compact spuriously (format.rs
        // `compacted_free_list`).
        db.live_at_compaction = meta.page_count.saturating_sub(db.free_pages.len() as u32);
        db.live = live;
        if !given {
            // Record the committed manifest overflow chain for reclamation.
            let mut incr = crate::incr_reclaim::IncrState {
                known: true,
                manifest_count: meta.manifest_pages,
                ..Default::default()
            };
            let mut id = meta.manifest_head;
            for _ in 0..meta.manifest_pages {
                let block = paging.pager().read_block(id)?;
                incr.manifest.push(id);
                id = u32::from_be_bytes(block[8..12].try_into().unwrap());
            }
            incr.tolerated = (i64::from(meta.page_count)
                - i64::from(cap.first_body())
                - db.free_pages.len() as i64
                - i64::from(meta.live_pages)
                - db.free_chain.len() as i64
                - i64::from(meta.manifest_pages))
            .max(0);
            db.incr = Some(incr);
        }
        db.committed = snap;
        // Stores created in a LATER session bind this same pager at creation (Snapshot::store_paging),
        // so they join the post-commit residency flip like the loaded stores attached above.
        db.committed.set_store_paging(paging.clone());
        db.paging = Some(paging);
        Ok(db)
    }
}

/// Learn from the meta slots whether the file is encrypted and, if it is, unlock it with
/// `credential` (spec/fileformat/encrypted.md §5, §9): the codec its paging context seals and opens
/// pages with. A plaintext file opened with a credential is `28P03`, an encrypted one without
/// `28P02`, a credential that does not unwrap the data key `28P01`.
pub(crate) fn unlock_pager(
    pager: &mut Pager,
    credential: Option<&crate::crypto::Credential>,
    env: &crate::environment::Environment,
) -> Result<Option<Arc<crate::crypto::PageCodec>>> {
    if pager.allocated_pages() < 2 {
        // Too short for two meta slots: slot selection reports the corruption.
        return match credential {
            None => Ok(None),
            Some(_) => Err(corrupt("no complete valid meta page")),
        };
    }
    let slot0 = pager.read_block(0)?;
    let slot1 = pager.read_block(1)?;
    let suite = match crate::crypto::file_suite(&slot0, &slot1)? {
        Some(suite) => suite,
        // Neither slot is CRC-valid: the file declares no variant, so the credential is neither
        // applicable nor inapplicable. Slot selection reports the corruption (XX001).
        None => return Ok(None),
    };
    match (suite, credential) {
        (0, None) => Ok(None),
        (0, Some(_)) => Err(EngineError::new(
            SqlState::CredentialNotApplicable,
            "a credential was given for a database that is not encrypted",
        )),
        (_, None) => Err(EngineError::new(
            SqlState::CredentialRequired,
            "the database is encrypted; a credential is required",
        )),
        (_, Some(credential)) => {
            if (pager.page_size() as usize) < crate::crypto::MIN_PAGE_SIZE
                || pager.allocated_pages() < crate::crypto::FIRST_BODY_PAGE
            {
                return Err(corrupt("encrypted file too small for its key block"));
            }
            let page2 = pager.read_block(2)?;
            let page3 = pager.read_block(3)?;
            let codec = crate::crypto::unlock(&page2, &page3, credential, env.key_stream())?;
            pager.set_encrypted();
            Ok(Some(codec))
        }
    }
}

/// Prepare `pager` to open with a page client's held codec (spec/design/encryption.md §8): the file
/// must be encrypted, and the codec adopts its selected key-block copy, so a later credential
/// change or backup starts from the file's current generation. The load then authenticates the meta
/// under the held key (`XX001` when it does not).
pub(crate) fn adopt_held_codec(pager: &mut Pager, codec: &crate::crypto::PageCodec) -> Result<()> {
    // The variant first: a file decrypted since may be smaller than an encrypted one can be.
    if pager.allocated_pages() < 2 {
        return Err(corrupt("encrypted file too small for its key block"));
    }
    let slot0 = pager.read_block(0)?;
    let slot1 = pager.read_block(1)?;
    match crate::crypto::file_suite(&slot0, &slot1)? {
        None => return Err(corrupt("no complete valid meta page")),
        Some(0) => {
            return Err(EngineError::new(
                SqlState::StaleKey,
                "the database is no longer encrypted; reopen it",
            ));
        }
        Some(_) => {}
    }
    if pager.allocated_pages() < crate::crypto::FIRST_BODY_PAGE {
        return Err(corrupt("encrypted file too small for its key block"));
    }
    let page2 = pager.read_block(2)?;
    let page3 = pager.read_block(3)?;
    let selected = crate::crypto::selected_key_page(&page2, &page3)?;
    codec.set_key_block(selected[..crate::crypto::KEY_BLOCK_LEN].to_vec());
    pager.set_encrypted();
    Ok(())
}

/// How [`Engine::open_shared_paging_at`] differs from an ordinary load: a backup's walk
/// (spec/design/page-service.md §9) loads the version `meta` names and sees every GiST R-tree page
/// the load reads through `gist`.
#[derive(Default)]
pub(crate) struct LoadAt<'a> {
    pub(crate) meta: Option<&'a Meta>,
    pub(crate) gist: Option<&'a dyn Fn(u32)>,
}

/// Walk a table's on-disk B-tree, reading each **leaf** and adding the overflow chain pages its
/// records reference to `reached` (spec/design/large-values.md §12). Interior separators are
/// skipped here — `read_skeleton_node` already collected their chains. Used only for tables with
/// spillable columns during the paged-open free-list reconstruction; it decodes each leaf lazily
/// and follows its chains **by headers only** (`chain_pages` — large-values.md §14), so opening a
/// file never materializes or decompresses a large value.
fn collect_leaf_overflow(
    paging: &SharedPaging,
    page_idx: PageRef,
    shape: &Arc<LeafShape>,
    reached: &mut HashSet<u32>,
    seen: &mut HashSet<u32>,
    depth: usize,
) -> Result<()> {
    collect_leaf_overflow_with(
        &|p| paging.read_body(p),
        paging.cap(),
        page_idx,
        shape,
        reached,
        seen,
        depth,
        &paging.remap(), // the committed generation's list (deferred-interior.md §9.3)
    )
}

/// [`collect_leaf_overflow`] over a page reader: the commit path's reads go to the pager it already
/// holds, a backup's take the pager lock per page.
pub(crate) fn collect_leaf_overflow_with(
    read: &dyn Fn(PageRef) -> Result<Vec<u8>>,
    cap: Cap,
    page_idx: PageRef,
    shape: &Arc<LeafShape>,
    reached: &mut HashSet<u32>,
    seen: &mut HashSet<u32>,
    depth: usize,
    remap: &RemapState,
) -> Result<()> {
    if !seen.insert(page_idx.page) {
        return Err(corrupt("B-tree page reached twice"));
    }
    if depth > MAX_TREE_DEPTH {
        return Err(corrupt("B-tree deeper than any valid tree"));
    }
    let block = read(page_idx)?;
    let page = parse_page(&block)?;
    match page.page_type {
        PAGE_LEAF => {
            let fetch = |p: PageRef| read(p);
            let n = page.item_count as usize;
            // Only variable-width (spillable) columns can own a chain; only an external chain
            // matters here, never an inline-deferred body.
            for_each_chain_value(&block, n, shape, cap, &mut |v| {
                mark_chains(&[v], &fetch, cap, reached)
            })?;
            Ok(())
        }
        PAGE_INTERIOR => {
            let n = page.item_count as usize;
            if (cap.ptr() + 4) * n + cap.ptr() > page.payload.len() {
                return Err(corrupt("B-tree interior item count overruns page"));
            }
            let mut pos = 0usize;
            let mut cps = Vec::with_capacity(n + 1);
            for _ in 0..=n {
                cps.push(PageRef::read(page.payload, &mut pos, cap)?);
            }
            remap.resolve(page_idx.page, &mut cps)?; // Deferral (deferred-interior.md §9.3)
            for cp in cps {
                collect_leaf_overflow_with(read, cap, cp, shape, reached, seen, depth + 1, remap)?;
            }
            Ok(())
        }
        _ => Err(corrupt("expected a B-tree node page")),
    }
}

/// Collect every page reachable from the committed or pending snapshot, including every
/// node of the catalog tree and of each table/index B+tree, and (for spillable columns) the live
/// overflow chains. During an in-commit walk the new GiST roots belong to
/// the pending write. Later walks take their roots from the published stores.
/// A full walk always follows every GiST pointer, including shared subtrees.
pub(crate) fn reachable_pages(
    snap: &Snapshot,
    paging: &SharedPaging,
    pending: Option<&IncrementalWrite>,
) -> Result<HashSet<u32>> {
    let mut reached: HashSet<u32> = HashSet::new();
    // The catalog tree is one of the snapshot's stores, so the walk below covers its nodes and its
    // entries' overflow chains.
    // Table data trees + their live overflow chains.
    for st in snap.stores_iter() {
        if let Some(root) = st.tree_root() {
            collect_tree_pages(root, &mut reached);
            let root_page = root.page_ref();
            if root_page.page != 0 {
                if any_spillable(st.col_types()) {
                    collect_leaf_overflow(
                        paging,
                        root_page,
                        st.shape(),
                        &mut reached,
                        &mut HashSet::new(),
                        1,
                    )?;
                }
            }
        }
    }
    // Secondary/unique index trees (empty-payload, never spillable).
    let mut seen = HashSet::new();
    if let Some(write) = pending {
        for (_, root) in &write.gist_roots {
            if let Some(tree) = root {
                tree.pages(&mut seen, None, |page| {
                    reached.insert(page);
                })?;
            }
        }
    }
    for st in snap.index_stores_iter() {
        if pending.is_none()
            && let Some(tree) = &st.disk_gist
        {
            tree.pages(&mut seen, None, |page| {
                reached.insert(page);
            })?;
        }
        if let Some(root) = st.tree_root() {
            collect_tree_pages(root, &mut reached);
        }
    }
    Ok(reached)
}

/// The v25 durable-commit free-list plan, shared by the file commit paths (`shared.rs::commit_durable`
/// and `file.rs::Engine::persist`). It runs **in-commit** (after the tree + catalog are written to the
/// pager, before the meta), so the list it persists includes **this commit's fresh orphans** — without
/// that, a short open→commit→close session would leak them forever (open no longer reconstructs the
/// free-list, v25). Two modes:
///
/// - **Compact** (periodic — the pages off the free list have grown past ~2× the live count at the
///   last compaction, [`reclaim_due`], and no reader pins an older version): the persisted list is the full reachable-complement
///   `[2, page_count) − reached`, reclaiming every dead page. The catalog, overflow and GiST
///   pages are covered by reading the just-written pages back (`reachable_pages`). The
///   O(live) walk is amortized to O(height)/commit by the ~2× trigger.
/// - **Carry** (otherwise): the persisted list is `free_remaining` (the pages already free minus what
///   this commit consumed) — this commit's orphans wait for the next compaction (the file stays
///   within ~2× live).
///
/// Either way the chain's own pages are drawn from `free_remaining` (safe to overwrite — dead at the
/// fallback snapshot too), so persisting never grows the file (`serialize_free_list`). Returns the
/// chain pages, its head, the list to keep as the new free-list, the new high-water, and the live
/// count to remember (unchanged when not compacting). The caller has gated on the reader watermark.
/// The periodic reclamation trigger (format.md *Reclamation*; the constants are shared data,
/// memory.md §8.4): the pages below the high-water that are not on the free list — live pages plus
/// dead ones no list holds yet — exceed `compact_min_pages` and `compact_growth` × the live count at
/// the last reclamation. The high-water alone never shrinks, so it cannot be the measure: once a file
/// crossed 2× live it would stay there and every later commit would walk.
pub(crate) fn reclaim_due(page_count: u32, free: usize, live_at_compaction: u32) -> bool {
    use crate::costs::{COMPACT_GROWTH, COMPACT_MIN_PAGES};
    let unlisted = (page_count as u64).saturating_sub(free as u64);
    unlisted > COMPACT_MIN_PAGES as u64 && unlisted > COMPACT_GROWTH * live_at_compaction as u64
}

/// What a commit may do with dead pages (format.md *Reclamation*, *Trailing truncation*).
#[derive(Clone, Copy)]
pub(crate) struct FreeListPolicy {
    /// Rebuild the reclaimable set this commit (no reader pins an older version).
    pub(crate) reclaim: bool,
    /// Reuse pages already on the free list.
    pub(crate) reuse: bool,
    /// Cut free pages off the top of the file. Only the file's owner does, and only against a
    /// durable floor.
    pub(crate) truncate: bool,
}

#[allow(clippy::too_many_arguments)]
pub(crate) fn plan_free_list(
    snap: &Snapshot,
    paging: &SharedPaging,
    write: &IncrementalWrite,
    live_at_compaction: u32,
    gen_txid: u64,
    ps: usize,
    policy: FreeListPolicy,
    live_pages: u32,
    pending: &[(u32, u64)],
    allowed: Option<&HashSet<u32>>,
    incr: Option<&crate::incr_reclaim::IncrPlan>,
) -> Result<CommitPlan> {
    let cat_root = write.root;
    let written = &write.pages;
    let free_remaining = write.free_remaining.as_slice();
    let page_count = write.page_count;
    let remap = write.remap.as_deref();
    // `live_at_compaction == 0` marks a store whose reclaimable set is unknown, so a commit that may
    // reclaim reconstructs it immediately even for a small file. Ordinary stores retain the amortized
    // periodic trigger; an incremental commit (incremental-reclaim.md §3.5) uses the leak trigger
    // instead.
    let due = match incr {
        Some(incr) => incr.due,
        None => reclaim_due(page_count, free_remaining.len(), live_at_compaction),
    };
    let compact = policy.reclaim && (live_at_compaction == 0 || due);
    let (mut persist_list, new_live, new_gen) = if compact {
        RECLAIM_WALKS.with(|w| w.set(w.get() + 1));
        let mut reached = reachable_pages(snap, paging, Some(write))?;
        for (index, _) in written {
            reached.insert(*index);
        }
        let live = reached.len() as u32;
        // A relaxed batch's pending pages are manifest dependencies the rebuilt list must exclude,
        // though they are not live (validated-cow.md §4).
        for (index, _) in pending {
            reached.insert(*index);
        }
        let free: Vec<u32> = (paging.cap().first_body()..page_count)
            .filter(|p| !reached.contains(p))
            .collect();
        // The recomputed list is proven dead at snap.txid — its reuse generation (the §8 gate).
        (free, live, snap.txid)
    } else if let Some(incr) = incr {
        // The commit lists its orphans in its own free list but does not reuse them: they are not in
        // `safe` (incremental-reclaim.md §3.2).
        (
            crate::incr_reclaim::merge_sorted(free_remaining.to_vec(), incr.listed.clone()),
            live_at_compaction,
            gen_txid,
        )
    } else {
        (free_remaining.to_vec(), live_at_compaction, gen_txid)
    };
    // The free-list CHAIN pages overwrite in place, so they may only land on pages no live reader can
    // observe. `free_remaining` is dead at the FALLBACK snapshot (torn-write-safe), but a reader pinned
    // OLDER than the free-list generation may still reference one of those pages (transactions.md §8) —
    // the same hazard as data-page reuse. When the watermark defers reuse the chain must grow the
    // high-water instead (empty `safe`), exactly as the data allocator does.
    let filtered: Vec<u32>;
    let mut safe: &[u32] = match (policy.reuse, allowed) {
        (false, _) => &[],
        (true, None) => free_remaining,
        // A pending batch reuses only pages free at its floor (validated-cow.md §4 rule 3).
        (true, Some(allowed)) => {
            filtered = free_remaining
                .iter()
                .copied()
                .filter(|id| allowed.contains(id))
                .collect();
            &filtered
        }
    };
    // Trailing truncation (format.md *Trailing truncation*): the safe pages that run up to the
    // high-water leave both lists, and the high-water starts below them. Only the file's owner (or an
    // alone process) truncates, and only against a durable floor (nothing pending, validated-cow.md
    // §4); a page client's delta never shrinks the high-water.
    let mut base = page_count;
    if policy.truncate {
        let (below, k) = trailing_run(safe, page_count);
        if k < page_count {
            safe = below;
            base = k;
            persist_list.retain(|&p| p < k);
        }
    }
    let mut n = 0;
    loop {
        let mut next = base;
        let mut ids = Vec::with_capacity(n);
        for i in 0..n {
            ids.push(if let Some(id) = safe.get(i) {
                *id
            } else {
                let id = next;
                next = next.checked_add(1).ok_or_else(|| {
                    EngineError::new(
                        SqlState::ProgramLimitExceeded,
                        "database page limit exceeded",
                    )
                })?;
                id
            });
        }
        let reserved: HashSet<_> = ids.iter().copied().collect();
        let persist: Vec<_> = persist_list
            .iter()
            .copied()
            .filter(|id| !reserved.contains(id))
            .collect();
        let remaining: Vec<_> = safe
            .iter()
            .copied()
            .filter(|id| !reserved.contains(id))
            .collect();
        let seal = Sealer::of(ps, Some(paging)).stamped(snap.txid);
        let cap = seal.cap;
        let (pages, head, persisted, new_pc) =
            serialize_free_list(&persist, &remaining, seal, next)?;
        let needed =
            commit_manifest::overflow_needed(ps, cap, pending.len() + written.len() + pages.len());
        if needed > n {
            n = needed;
            continue;
        }
        let mut base = meta_page(
            cap, ps as u32, snap.txid, cat_root, new_pc, head, live_pages,
        );
        // Deferral (deferred-interior.md §9.2): the list rides in the meta's last third, written
        // before the manifest checksums the page.
        if let Some(remap) = remap {
            remap.encode(&mut base);
        }
        let mut dirty = commit_manifest::entries_of(written, cap.encrypted_variant());
        dirty.extend(commit_manifest::entries_of(&pages, cap.encrypted_variant()));
        let mut entries = Vec::with_capacity(pending.len() + dirty.len());
        entries.extend_from_slice(pending);
        entries.extend_from_slice(&dirty);
        let (meta, overflow) = commit_manifest::encode(base, cap, entries, &ids);
        let chain = pages.iter().map(|(index, _)| *index).collect();
        let mut auxiliary = pages;
        auxiliary.extend(overflow.iter().cloned());
        return Ok(CommitPlan {
            auxiliary,
            manifest: overflow,
            meta,
            persisted,
            chain,
            page_count: new_pc,
            live: new_live,
            generation: new_gen,
            dirty,
            rebuilt: compact,
        });
    }
}

/// Complete a commit's meta for `slot` (encrypted.md §6): an encrypted database seals it over its
/// manifest chain; a plaintext meta is final as planned.
pub(crate) fn seal_meta(
    paging: &SharedPaging,
    slot: u32,
    meta: &[u8],
    manifest: &[(u32, Vec<u8>)],
) -> Result<Vec<u8>> {
    let mut meta = meta.to_vec();
    if let Some(codec) = paging.codec() {
        codec.seal_meta(slot, &mut meta, manifest)?;
    }
    Ok(meta)
}

/// Split the sorted safe free pages at the start `k` of their trailing run below the high-water: every
/// page in `[k, high)` is in `safe` (format.md *Trailing truncation*). Returns the pages below `k` and
/// `k`; `k == high` when page `high − 1` is not safe.
pub(crate) fn trailing_run(safe: &[u32], high: u32) -> (&[u32], u32) {
    let mut k = high;
    let mut n = safe.len();
    while n > 0 && safe[n - 1] == k - 1 {
        n -= 1;
        k -= 1;
    }
    (&safe[..n], k)
}

pub(crate) struct CommitPlan {
    pub auxiliary: Vec<(u32, Vec<u8>)>,
    /// The manifest-overflow pages among `auxiliary`, in chain order — what an encrypted meta's tag
    /// authenticates ([`seal_meta`]).
    pub manifest: Vec<(u32, Vec<u8>)>,
    /// The meta page, unsealed: [`seal_meta`] completes it for the slot it is written to.
    pub meta: Vec<u8>,
    pub persisted: Vec<u32>,
    /// The free-list chain pages written (in chain order), which the next commit orphans
    /// (incremental-reclaim.md §3.1).
    pub chain: Vec<u32>,
    pub page_count: u32,
    pub live: u32,
    pub generation: u64,
    /// The commit's own manifest entries (its body and free-list pages), which a relaxed commit
    /// adds to the pending set (validated-cow.md §4).
    pub dirty: Vec<(u32, u64)>,
    /// Whether the commit rebuilt the free list by a reachability walk.
    pub rebuilt: bool,
}

thread_local! {
    /// How many reachability rebuilds file commits ran on this thread (test observability; per
    /// thread, so parallel tests do not see each other's commits).
    pub(crate) static RECLAIM_WALKS: std::cell::Cell<u64> = const { std::cell::Cell::new(0) };
}

/// Add every node page of a resident B+tree to `reached`: an interior/leaf node's own set-once page,
/// and each `OnDisk` child leaf's page (walked without faulting it — the page id is on the child). A
/// page-0 node is a dirty node not yet persisted (never on a committed tree at compaction time); it is
/// skipped so page 0 (a meta slot) is never marked.
/// Clear the page ids a discarded incremental plan assigned (memory.md §8.3): a node whose id is in
/// `assigned` was dirty before the plan, so it returns to page 0 and its resident children are
/// visited; a node with any other id is clean and its subtree untouched.
fn unassign_tree_pages(node: &Node, assigned: &HashSet<u32>) {
    let page = node.page.load(std::sync::atomic::Ordering::Acquire);
    if page == 0 || !assigned.contains(&page) {
        return;
    }
    node.set_page_ref(PageRef::NONE);
    for child in &node.children {
        if let Child::Resident(n) = child {
            unassign_tree_pages(n, assigned);
        }
    }
}

impl Snapshot {
    /// Undo [`Snapshot::incremental_image`]'s page assignment for a plan that will not be written,
    /// so the snapshot can be planned again (memory.md §8.3). `pages` is the discarded plan's writes.
    pub(crate) fn unassign_pages(&self, pages: &[(u32, Vec<u8>)]) {
        let assigned: HashSet<u32> = pages.iter().map(|(index, _)| *index).collect();
        for st in self.stores_iter().chain(self.index_stores_iter()) {
            if let Some(root) = st.tree_root() {
                unassign_tree_pages(root, &assigned);
            }
        }
    }
}

pub(crate) fn collect_tree_pages(node: &Node, reached: &mut HashSet<u32>) {
    let page = node.page.load(std::sync::atomic::Ordering::Acquire);
    if page != 0 {
        reached.insert(page);
    }
    for child in &node.children {
        match child {
            Child::Resident(n) => collect_tree_pages(n, reached),
            Child::OnDisk(p) => {
                reached.insert(p.page);
            }
        }
    }
}

/// Read a table's on-disk B-tree (rooted at `root_page`) into a demand-paged **skeleton**: interior
/// nodes resident, every leaf left `OnDisk` (faulted on first access). Returns the root node only —
/// it does not compute a row count because the caller installs the exact v28 catalog count alongside
/// the skeleton (spec/design/storage.md §6). A table whose root is itself a single leaf has no
/// interior parent to hold an `OnDisk` reference, so the root leaf is faulted resident
/// (spec/design/pager.md §1/§4).
fn read_skeleton(
    paging: &Arc<SharedPaging>,
    root_page: PageRef,
    shape: &Arc<LeafShape>,
    remap: &RemapState,
) -> Result<Arc<Node>> {
    match read_skeleton_node(
        paging,
        root_page,
        &shape.col_types,
        &mut HashSet::new(),
        1,
        remap,
    )?
    .0
    {
        Child::Resident(node) => Ok(node),
        Child::OnDisk(page) => paging.fault_leaf(page, shape),
    }
}

/// Resolve one B-tree node into a [`Child`] **without reading the leaf level**. A leaf page yields
/// `Child::OnDisk(page_idx)` — its bytes are not read here at all; the parent hands down the page id
/// and the leaf faults on first access. An interior page yields `Child::Resident` with its children
/// resolved.
///
/// The open-speed trick (spec/design/storage.md §6, v28 catalog count): an interior's children
/// are **homogeneous** — a B+tree keeps every leaf at one depth, so an interior's children are either
/// all leaves or all interiors. We resolve only the **first** child to learn which; if it came back
/// `OnDisk` (a leaf), every sibling is a leaf too and becomes an `OnDisk` reference **without a
/// block read**. Only interior pages are read, so open is O(interior spine) rather than O(leaves) —
/// the second and last reason open used to touch every leaf (after v25 dropped the free-list
/// reachability walk) is gone. The cost: the first child of each bottom-level interior is still read
/// (to classify the level), i.e. ~`leaves / fanout` leaf reads, negligible beside the former per-leaf
/// walk. A corrupt leaf is now surfaced at fault rather than at open (still `XX001`, never wrong
/// rows — spec/design/storage.md §7); the interior spine is still CRC-validated here at open.
/// `seen` holds the interior pages already read: a tree is acyclic and no interior has two parents,
/// so a repeat is a misdirected pointer (`data_corrupted`) rather than a reason to recurse without
/// bound. The returned height (1 for a leaf) lets each interior check that its resolved children sit
/// at one depth, the invariant the scan and rebalance code relies on.
fn read_skeleton_node(
    paging: &SharedPaging,
    page_idx: PageRef,
    col_types: &[ColType],
    seen: &mut HashSet<u32>,
    depth: usize,
    remap: &RemapState,
) -> Result<(Child, usize)> {
    if depth > MAX_TREE_DEPTH {
        return Err(corrupt("B-tree deeper than any valid tree"));
    }
    let cap = paging.cap();
    let block = paging.read_body(page_idx)?;
    let page = parse_page(&block)?;
    match page.page_type {
        PAGE_LEAF => Ok((Child::OnDisk(page_idx), 1)),
        PAGE_INTERIOR => {
            if !seen.insert(page_idx.page) {
                return Err(corrupt("B-tree interior page reached twice"));
            }
            let n = page.item_count as usize;
            let payload = page.payload;
            // n+1 child pointers plus an n-entry separator directory must fit the payload; checking
            // first keeps a corrupt count from sizing the allocations below.
            if (cap.ptr() + 4) * n + cap.ptr() > payload.len() {
                return Err(corrupt("B-tree interior item count overruns page"));
            }
            let mut pos = 0usize;
            // Child pointers precede the separator directory (format.md "Interior node").
            let mut child_ptrs = Vec::with_capacity(n + 1);
            for _ in 0..=n {
                child_ptrs.push(PageRef::read(payload, &mut pos, cap)?);
            }
            // Deferral (deferred-interior.md §9.3): this page's remap entries redirect its slots.
            remap.resolve(page_idx.page, &mut child_ptrs)?;
            // v24: the record-free routing skeleton — an end-offset separator directory + key
            // blob. Separators carry no values, so no lazy decode and no chains to mark.
            let keys = read_separators(payload, &mut pos, n)?;
            // Resolve the first child to classify the level, then avoid reading leaf siblings. A
            // leaf sibling that is not a leaf is caught when it faults (`decode_leaf_node`).
            let mut children = Vec::with_capacity(n + 1);
            let (first, height) =
                read_skeleton_node(paging, child_ptrs[0], col_types, seen, depth + 1, remap)?;
            let children_are_leaves = matches!(first, Child::OnDisk(_));
            children.push(first);
            for &cp in &child_ptrs[1..] {
                children.push(if children_are_leaves {
                    Child::OnDisk(cp) // a leaf sibling — not read at open
                } else {
                    let (child, h) =
                        read_skeleton_node(paging, cp, col_types, seen, depth + 1, remap)?;
                    if h != height {
                        return Err(corrupt("B-tree leaves at unequal depths"));
                    }
                    child
                });
            }
            Ok((
                Child::Resident(Node::loaded_interior(keys, children, page_idx)),
                height + 1,
            ))
        }
        _ => Err(corrupt("expected a B-tree node page")),
    }
}

/// Read a v24 interior node's separator keys: the `N`-entry end-offset directory then the key
/// blob, `pos` at the directory's first byte (spec/fileformat/format.md "Interior node").
fn read_separators(payload: &[u8], pos: &mut usize, n: usize) -> Result<Vec<Vec<u8>>> {
    let mut ends = Vec::with_capacity(n);
    for _ in 0..n {
        ends.push(read_u32(payload, pos)?);
    }
    let blob = *pos;
    let mut keys = Vec::with_capacity(n);
    let mut prev = 0u32;
    for &e in &ends {
        if e < prev || blob + e as usize > payload.len() {
            return Err(corrupt("interior separator directory out of range"));
        }
        keys.push(payload[blob + prev as usize..blob + e as usize].to_vec());
        prev = e;
    }
    *pos = blob + prev as usize;
    Ok(keys)
}

/// Stream an unchanged disk tree, a writer's path copies or a first fill.
/// Each emits children before the parent.
fn serialize_gist_index<A, E>(
    snap: &Snapshot,
    table: &Table,
    idx: &IndexDef,
    cap: Cap,
    reuse: Option<(&Arc<SharedPaging>, &mut HashSet<u32>)>,
    alloc: &mut A,
    emit: &mut E,
) -> Result<PageRef>
where
    A: FnMut() -> u32,
    E: FnMut(crate::gist::GistPage) -> Result<crate::crypto::Tag>,
{
    let istore = snap.index_store(&idx.name);
    if let Some(tree) = &istore.disk_gist {
        return tree.copy_to(cap, alloc, emit);
    }
    let ops = crate::gist::disk::gist_ops(table, idx);
    let tree = istore.writer_gist(&ops)?;
    if tree.is_empty() {
        return Ok(PageRef::NONE);
    }
    let (page, tag) = crate::gist::serialize_tree_to(&tree, &ops, cap.tag, reuse, alloc, emit)?;
    Ok(PageRef { page, tag })
}

/// Build a v24 **interior** node payload (spec/fileformat/format.md "Interior node"): `N+1` child
/// pointers ‖ an `N`-entry end-offset separator directory ‖ the separator key blob. Record-free —
/// no value codec, no overflow chains; a separator is raw order-preserving key bytes.
fn encode_interior(seps: &[Vec<u8>], child_pages: &[PageRef], cap: Cap) -> Vec<u8> {
    let mut out = Vec::new();
    for &cp in child_pages {
        cp.push(&mut out, cap);
    }
    let mut off = 0u32;
    for s in seps {
        off += s.len() as u32;
        out.extend_from_slice(&off.to_be_bytes());
    }
    for s in seps {
        out.extend_from_slice(s);
    }
    out
}

/// Where the leaf encoder finds a deferred value's stored bytes, and what it does with a deferred
/// external value's existing overflow chain (spec/design/large-values.md §15). An **incremental**
/// commit (`share`) keeps the chain: the rewritten record stores the same pointer and no chain page
/// is written, because a chain page is immutable and the chain stays reachable from exactly one
/// record of the new snapshot. A **from-scratch** image renumbers every page, so it copies the
/// chain's stored bytes — the raw payload or the compressed block, never decompressed — into a fresh
/// chain. `paging` is the database the pointers name.
pub(crate) struct ChainSource<'a> {
    pub(crate) paging: Option<&'a SharedPaging>,
    pub(crate) share: bool,
    /// The first page of every chain the encoder kept (`share`), so the live-page count does not
    /// count the chain as orphaned with the old leaf (memory.md §8.7).
    pub(crate) shared: Vec<u32>,
}

impl ChainSource<'_> {
    /// A source that never shares and has no database to read (resident rows only — tests).
    pub(crate) fn resident() -> ChainSource<'static> {
        ChainSource {
            paging: None,
            share: false,
            shared: Vec::new(),
        }
    }

    fn read_chain(&self, first: PageRef, len: usize) -> Result<Vec<u8>> {
        let paging = self
            .paging
            .ok_or_else(|| corrupt("deferred large value with no pager at encode"))?;
        let fetch = |p: PageRef| paging.read_body(p);
        read_overflow_chain(first, len, &fetch, paging.cap(), &mut Vec::new())
    }

    /// `v` materialized: a deferred value resolved through the database's pager (unmetered, like
    /// all commit work), a resident value borrowed.
    fn resident_value<'v>(&self, ty: &ColType, v: &'v Value) -> Result<Cow<'v, Value>> {
        match v {
            Value::Unfetched(u) => {
                let paging = self
                    .paging
                    .ok_or_else(|| corrupt("deferred large value with no pager at encode"))?;
                let fetch = |p: PageRef| paging.read_body(p);
                Ok(Cow::Owned(resolve_unfetched(ty, u, &fetch, paging.cap())?))
            }
            v => Ok(Cow::Borrowed(v)),
        }
    }

    /// The LZ4 block a compressed disposition stores: the plan's own block, or the one already on
    /// the deferred value's chain.
    fn comp_bytes<'c>(&self, c: &'c CompBlock, v: &Value) -> Result<Cow<'c, [u8]>> {
        match (c, v) {
            (CompBlock::Owned(b), _) => Ok(Cow::Borrowed(b)),
            (CompBlock::Memo(b), _) => Ok(Cow::Borrowed(b.as_slice())),
            (
                CompBlock::OnChain(_),
                Value::Unfetched(Unfetched::ExternalComp {
                    first, stored_len, ..
                }),
            ) => Ok(Cow::Owned(self.read_chain(*first, *stored_len as usize)?)),
            (CompBlock::OnChain(_), _) => Err(corrupt("a chained LZ4 block with no chain")),
        }
    }

    /// The first page of the chain carrying a deferred value's `stored` bytes in the image being
    /// written: the existing chain itself (shared), or a fresh copy.
    fn keep_chain(
        &mut self,
        first: PageRef,
        stored: usize,
        seal: Sealer<'_>,
        take: &mut dyn FnMut() -> u32,
        ovf: &mut Vec<(u32, Vec<u8>)>,
    ) -> Result<PageRef> {
        if self.share {
            self.shared.push(first.page);
            return Ok(first);
        }
        let bytes = self.read_chain(first, stored)?;
        write_overflow_chain(&bytes, seal, take, ovf)
    }
}

/// Encode one value's on-disk body given its planned disposition — the value codec, unchanged
/// across the row-major and PAX leaf layouts (large-values.md §12/§13). An inline-plain value is
/// `encode_value`; the large-value forms carry a pointer / inline block and allocate overflow chains
/// via `take`. A deferred value planned in its own stored form is written from its stored bytes —
/// an inline body or block verbatim, an external pointer to its kept chain (§15) — so a rewritten
/// record never re-reads, decompresses, or recompresses an unchanged value.
#[allow(clippy::too_many_arguments)]
fn encode_disposed_value(
    ty: &ColType,
    val: &Value,
    disp: &Disp,
    raw_len: usize,
    seal: Sealer<'_>,
    take: &mut dyn FnMut() -> u32,
    ovf: &mut Vec<(u32, Vec<u8>)>,
    src: &mut ChainSource<'_>,
) -> Result<Vec<u8>> {
    let cap = seal.cap;
    let mut out = Vec::new();
    match (disp, val) {
        (
            Disp::Inline,
            Value::Unfetched(Unfetched::Inline {
                block, off, len, ..
            }),
        ) => {
            // A string's stored form is the tag 0x05 and its content (format.md "Leaf node").
            let body = &block[*off as usize..*off as usize + *len as usize];
            if string_payload(ty) {
                out.push(TAG_INLINE_BARE);
                out.extend_from_slice(planning_payload(ty, val).as_ref());
            } else {
                out.push(0x00);
                out.extend_from_slice(body);
            }
        }
        (Disp::Inline, v) => {
            let resident = src.resident_value(ty, v)?;
            if string_payload(ty) {
                out.push(TAG_INLINE_BARE);
                out.extend_from_slice(&payload_bytes(ty, &resident));
            } else {
                out.extend_from_slice(&encode_value(ty, &resident));
            }
        }
        (Disp::External, Value::Unfetched(Unfetched::External { first, len, .. })) => {
            let first = src.keep_chain(*first, *len as usize, seal, take, ovf)?;
            out.push(TAG_EXTERNAL);
            out.extend_from_slice(&first.page.to_be_bytes());
            out.extend_from_slice(&len.to_be_bytes());
            out.extend_from_slice(&first.tag[..cap.tag]);
        }
        (Disp::External, v) => {
            // A resident text / bytea / json body is written to its chain from the value itself.
            let resident = src.resident_value(ty, v)?;
            let payload = payload_bytes(ty, &resident);
            let first = write_overflow_chain(&payload, seal, take, ovf)?;
            out.push(TAG_EXTERNAL);
            out.extend_from_slice(&first.page.to_be_bytes());
            out.extend_from_slice(&(payload.len() as u32).to_be_bytes());
            out.extend_from_slice(&first.tag[..cap.tag]);
        }
        (Disp::InlineComp(c), v) => {
            let comp = src.comp_bytes(c, v)?;
            out.push(TAG_INLINE_COMP);
            out.extend_from_slice(&(raw_len as u32).to_be_bytes());
            out.extend_from_slice(&(comp.len() as u16).to_be_bytes());
            out.extend_from_slice(&comp);
        }
        (
            Disp::ExternalComp(_),
            Value::Unfetched(Unfetched::ExternalComp {
                first,
                stored_len,
                raw_len,
                ..
            }),
        ) => {
            let first = src.keep_chain(*first, *stored_len as usize, seal, take, ovf)?;
            out.push(TAG_EXTERNAL_COMP);
            out.extend_from_slice(&first.page.to_be_bytes());
            out.extend_from_slice(&stored_len.to_be_bytes());
            out.extend_from_slice(&raw_len.to_be_bytes());
            out.extend_from_slice(&first.tag[..cap.tag]);
        }
        (Disp::ExternalComp(c), v) => {
            // The chain carries the COMPRESSED block (its page count follows comp size).
            let comp = src.comp_bytes(c, v)?;
            let first = write_overflow_chain(&comp, seal, take, ovf)?;
            out.push(TAG_EXTERNAL_COMP);
            out.extend_from_slice(&first.page.to_be_bytes());
            out.extend_from_slice(&(comp.len() as u32).to_be_bytes());
            out.extend_from_slice(&(raw_len as u32).to_be_bytes());
            out.extend_from_slice(&first.tag[..cap.tag]);
        }
    }
    Ok(out)
}

/// Build a PAX (column-major) leaf payload from records in ascending key order (format.md "Leaf
/// node", v52). Values are encoded in (record, column) order — so each external value's overflow
/// chain is allocated via `take` in exactly that order, keeping overflow page indices
/// golden-pinned — then assembled column-major: the leaf flags byte ‖ the key length (a fixed-key
/// tree) ‖ the shared key prefix (when stored) ‖ the key directory (`N` u16 end offsets; absent
/// with a fixed key) ‖ the stored keys ‖ the column directory (`K+1` u16 absolute offsets,
/// `col_start[K]` = payload end) ‖ per stored column a region, led by its kind byte: the plain
/// region of the column's class (kind 0), or base plus offsets (1), a dictionary (2) or packed
/// integer arrays (4), each taken exactly when it is smaller. An elided key column has no region.
/// A kept chain (`src`, large-values.md §15) allocates nothing. `memo` is the committing
/// transaction's compression memo, when it wrote these records ([`crate::compress_memo`]).
#[allow(clippy::too_many_arguments)]
fn encode_leaf_pax<K: AsRef<[u8]>>(
    shape: &LeafShape,
    keys: &[K],
    rows: &[&[Value]],
    seal: Sealer<'_>,
    take: &mut dyn FnMut() -> u32,
    ovf: &mut Vec<(u32, Vec<u8>)>,
    src: &mut ChainSource<'_>,
    memo: Option<&CompressMemo>,
) -> Result<Vec<u8>> {
    let cap = seal.cap;
    let col_types: &[ColType] = &shape.col_types;
    let n = keys.len();
    let k = col_types.len();
    // Encode each value in (record, column) order; overflow chains allocate here. A fixed-width
    // column's slot is the untagged inline body (`encode_value` minus its 0x00 tag; zeros for
    // NULL); a variable column's bytes are the tagged disposed form (empty for NULL).
    // Each column's bodies are laid end to end in one buffer; a variable column also records each
    // value's end offset, which is its value directory.
    let mut bodies: Vec<Vec<u8>> = (0..k).map(|_| Vec::new()).collect();
    let mut ends: Vec<Vec<u32>> = (0..k).map(|_| Vec::new()).collect();
    let mut nulls: Vec<Vec<bool>> = (0..k).map(|_| vec![false; n]).collect();
    for (i, &row) in rows.iter().enumerate() {
        let key = keys[i].as_ref();
        // A record that fits inline needs no plan: every disposition is inline.
        let plan = match all_inline_size(shape, key, row, cap) {
            Some(_) => None,
            None => Some(plan_dispositions(shape, key, row, cap, memo)),
        };
        for (c, (ty, val)) in col_types.iter().zip(row.iter()).enumerate() {
            let is_null = matches!(val, Value::Null);
            nulls[c][i] = is_null;
            if let Some(at) = shape.key_at[c] {
                // Not stored. The key must reproduce the value exactly, or readers would see
                // another.
                let w = fixed_value_width(ty).expect("an elided column is fixed-width");
                if is_null || key.get(at..at + w) != Some(&encode_value(ty, val)[1..]) {
                    return Err(corrupt(
                        "a key column's value is not recoverable from its key",
                    ));
                }
                continue;
            }
            match (fixed_value_width(ty), is_null) {
                (Some(w), true) => bodies[c].extend(std::iter::repeat_n(0u8, w)),
                (Some(_), false) => bodies[c].extend_from_slice(&encode_value(ty, val)[1..]),
                (None, true) => ends[c].push(bodies[c].len() as u32),
                (None, false) => {
                    let (disp, payload_len) = match &plan {
                        Some(plan) => (&plan.disp[c], plan.payload_len[c]),
                        None => (&Disp::Inline, 0),
                    };
                    let bytes =
                        encode_disposed_value(ty, val, disp, payload_len, seal, take, ovf, src)?;
                    bodies[c].extend_from_slice(&bytes);
                    ends[c].push(bodies[c].len() as u32);
                }
            }
        }
    }
    let mut out = Vec::new();
    encode_leaf_keys(shape, keys, &mut out)?;
    // The column directory, filled in as each region is written, then the regions.
    let dir = out.len();
    out.resize(dir + 2 * (k + 1), 0);
    for c in 0..k {
        let end = out.len();
        put16(&mut out, dir + 2 * c, end);
        if shape.stored(c) {
            encode_region(shape, c, n, &bodies[c], &ends[c], &nulls[c], &mut out);
        }
    }
    let end = out.len();
    put16(&mut out, dir + 2 * k, end); // payload end
    Ok(out)
}

/// Write `v` as a big-endian `u16` at `at`.
fn put16(out: &mut [u8], at: usize, v: usize) {
    out[at..at + 2].copy_from_slice(&(v as u16).to_be_bytes());
}

/// Append the head of a leaf payload (format.md "Leaf node"): the flags byte, the fixed key length
/// and the shared key prefix when the leaf has them, the key directory, and the key blob.
fn encode_leaf_keys<K: AsRef<[u8]>>(
    shape: &LeafShape,
    keys: &[K],
    out: &mut Vec<u8>,
) -> Result<()> {
    encode_leaf_keys_len(shape.key_len, keys, out)
}

/// The full encoder and lazy patcher use the same header before the key directory or blob.
fn encode_leaf_key_header(key_len: usize, prefix: &[u8], out: &mut Vec<u8>) {
    let mut flags = if key_len != 0 { LEAF_FLAG_FIXED_KEY } else { 0 };
    if !prefix.is_empty() {
        flags |= LEAF_FLAG_PREFIX;
    }
    out.push(flags);
    if key_len != 0 {
        out.extend_from_slice(&(key_len as u16).to_be_bytes());
    }
    if !prefix.is_empty() {
        out.extend_from_slice(&(prefix.len() as u16).to_be_bytes());
        out.extend_from_slice(prefix);
    }
}

/// [`encode_leaf_keys`] for a fixed key length `key_len` (0: the page has a key directory).
fn encode_leaf_keys_len<K: AsRef<[u8]>>(
    key_len: usize,
    keys: &[K],
    out: &mut Vec<u8>,
) -> Result<()> {
    let n = keys.len();
    let fixed_key = key_len > 0;
    let prefix = if n >= 2 {
        let first = keys[0].as_ref();
        &first[..leaf_prefix_len(n, first, keys[n - 1].as_ref())]
    } else {
        &[]
    };
    if fixed_key && keys.iter().any(|key| key.as_ref().len() != key_len) {
        return Err(corrupt("a key's length is not its tree's fixed key length"));
    }
    if !prefix.is_empty() && keys.iter().any(|key| !key.as_ref().starts_with(prefix)) {
        return Err(corrupt("a leaf key does not share its leaf's key prefix"));
    }
    encode_leaf_key_header(key_len, prefix, out);
    // key directory (N end offsets) + key blob; with a shared prefix both hold suffixes.
    if !fixed_key {
        let mut off = 0usize;
        for key in keys {
            off += key.as_ref().len() - prefix.len();
            out.extend_from_slice(&(off as u16).to_be_bytes());
        }
    }
    for key in keys {
        out.extend_from_slice(&key.as_ref()[prefix.len()..]);
    }
    Ok(())
}

/// Append stored column `c`'s region for `n` values (format.md "Leaf node"), led by its kind byte:
/// the plain region of the column's class (kind 0), or base plus offsets (1), a dictionary (2),
/// packed integer arrays (4), base plus offsets with exceptions (6) or bits (7, a `bool` column),
/// each taken exactly when the size rule says it is smaller.
///
/// A fixed-width column gives `body` as `n` dense slots (zeros for NULL) and no `ends`; a
/// variable-width column gives its tagged spans laid end to end in `body` (nothing for NULL) and
/// each value's end offset in `ends`. The region is a function of these bytes and `nulls` alone,
/// so the patch encoder (leaf_lazy.rs) can also write it through here or
/// compact a packed array directly from stored runs and private slots.
fn encode_region(
    shape: &LeafShape,
    c: usize,
    n: usize,
    body: &[u8],
    ends: &[u32],
    nulls: &[bool],
    out: &mut Vec<u8>,
) {
    let ty = &shape.col_types[c];
    let start = out.len();
    let push16 = |out: &mut Vec<u8>, v: usize| out.extend_from_slice(&(v as u16).to_be_bytes());
    if bit_eligible(ty) && bits_saving(n) > 0 {
        // A `bool` column as bits (format v72): the null bitmap, then the value bitmap. A NULL's
        // slot is zero, so its value bit stays clear.
        let nb = n.div_ceil(8);
        out.push(REGION_BITS);
        let bitmap = out.len();
        out.resize(bitmap + 2 * nb, 0);
        for i in 0..n {
            let mask = 0x80u8 >> (i % 8);
            if nulls[i] {
                out[bitmap + i / 8] |= mask;
            } else if body[i] != 0 {
                out[bitmap + nb + i / 8] |= mask;
            }
        }
        debug_assert_eq!(
            out.len() - start,
            1 + nb + n - bits_saving(n),
            "a region's measured size"
        );
        return;
    }
    if let Some(w) = fixed_value_width(ty) {
        let plain = 1 + n.div_ceil(8) + body.len();
        let mut narrow = None;
        let mut saving = 0;
        if shape.for_cols.iter().any(|fc| fc.col == c) {
            let mut f = ForFacts::default();
            for i in (0..n).filter(|&i| !nulls[i]) {
                f.add(be_uint(&body[i * w..(i + 1) * w]));
            }
            let kind1 = for_kind1_saving(n, w, f.r);
            let plan = f.pf.plan(n, w);
            let kind6 = plan.map_or(0, |(_, size)| (n * w).saturating_sub(size));
            saving = kind1.max(kind6);
            if saving > 0 {
                narrow = Some((f.r.lo, for_width(w, f.r)));
            }
            // Values stored whole (kind 6) when that saves more than kind 1; kind 1 on a tie.
            if let Some((p, _)) = plan.filter(|_| kind6 > kind1) {
                encode_pfor(w, n, body, nulls, p, out);
                debug_assert_eq!(
                    out.len() - start,
                    plain - saving,
                    "a region's measured size"
                );
                return;
            }
        }
        out.push(if narrow.is_some() { REGION_FOR } else { 0 });
        let bitmap = out.len();
        out.resize(bitmap + n.div_ceil(8), 0);
        for (i, &is_null) in nulls.iter().enumerate() {
            if is_null {
                out[bitmap + i / 8] |= 0x80 >> (i % 8);
            }
        }
        match narrow {
            None => out.extend_from_slice(body),
            Some((base, bw)) => {
                let at = out.len();
                out.resize(at + w + 1 + n * bw, 0);
                put_be_uint(&mut out[at..at + w], base);
                out[at + w] = bw as u8;
                let at = at + w + 1;
                for i in (0..n).filter(|&i| !nulls[i]) {
                    let v = be_uint(&body[i * w..(i + 1) * w]);
                    put_be_uint(&mut out[at + i * bw..at + (i + 1) * bw], v - base);
                }
            }
        }
        debug_assert_eq!(
            out.len() - start,
            plain - saving,
            "a region's measured size"
        );
        return;
    }
    let plain = 1 + 2 * n + body.len();
    let bounds = |i: usize| -> (usize, usize) {
        let lo = if i == 0 { 0 } else { ends[i - 1] as usize };
        (lo, ends[i] as usize)
    };
    let span = |i: usize| -> &[u8] {
        let (lo, hi) = bounds(i);
        &body[lo..hi]
    };
    if string_payload(ty) {
        // A dictionary: entries in order of first use. Two values share an entry only when both
        // are NULL or both are inline-plain with equal content.
        let items: Vec<Item<'_>> = (0..n).map(|i| span_item(ty, span(i))).collect();
        let mut acc = DictAcc::default();
        let mut index: HashMap<&[u8], usize> = HashMap::new();
        let mut null_at = None;
        let mut entries: Vec<(usize, usize)> = Vec::new();
        let mut codes = vec![0u8; n];
        for (i, it) in items.iter().enumerate() {
            if entries.len() > 256 {
                break;
            }
            acc.add(it, |_| match it {
                Item::Shared(p) => Cow::Borrowed(p.as_ref()),
                _ => unreachable!(),
            });
            let found = match it {
                Item::Null => null_at,
                Item::Shared(p) => index.get(p.as_ref()).copied(),
                Item::Own => None,
            };
            let at = found.unwrap_or_else(|| {
                let at = entries.len();
                entries.push(bounds(i));
                match it {
                    Item::Null => null_at = Some(at),
                    Item::Shared(p) => {
                        index.insert(p.as_ref(), at);
                    }
                    Item::Own => {}
                }
                at
            });
            codes[i] = at as u8;
        }
        let saving = dict_saving(n, acc.d, acc.dup);
        if saving > 0 && entries.len() <= 256 {
            out.push(REGION_DICT);
            push16(out, entries.len());
            let mut off = 0usize;
            for (lo, hi) in &entries {
                off += hi - lo;
                push16(out, off);
            }
            for &(lo, hi) in &entries {
                out.extend_from_slice(&body[lo..hi]);
            }
            out.extend_from_slice(&codes);
            debug_assert_eq!(
                out.len() - start,
                plain - saving,
                "a region's measured size"
            );
            return;
        }
    } else if arr_elem_width(ty) != 0 {
        let w = arr_elem_width(ty);
        let mut acc = ArrAcc::default();
        for i in 0..n {
            acc.add(&span_item(ty, span(i)), w);
        }
        let saving = arr_saving(n, w, &acc);
        if saving > 0 {
            out.push(REGION_ARR);
            let elems_of = |i: usize| -> Option<&[u8]> {
                match span(i).split_first() {
                    None => None,
                    Some((_, body)) => Some(arr_elems(body, w).expect("measured as packable")),
                }
            };
            for i in 0..n {
                out.push(match elems_of(i) {
                    None => 255,
                    Some(elems) => (elems.len() / w) as u8,
                });
            }
            let bits = arr_bits(acc.r);
            let mut writer = acc.offset_writer(out, w);
            if bits != 0 {
                for i in 0..n {
                    for e in elems_of(i).unwrap_or(&[]).chunks_exact(w) {
                        writer.push(bits, be_uint(e) - acc.r.lo);
                    }
                }
            }
            writer.finish();
            debug_assert_eq!(
                out.len() - start,
                plain - saving,
                "a region's measured size"
            );
            return;
        }
    }
    out.push(0u8);
    for &end in ends {
        push16(out, end as usize);
    }
    out.extend_from_slice(body);
}

/// Write `payload` across a chain of overflow pages (`C − tag`-byte slabs, in order), allocating
/// each page via `take` and linking it with `next_page` (`0` terminates), then seal the pages last
/// first so each binds its successor (encrypted.md §7) and append them to `ovf`. Returns the pointer
/// to the first page for the record. `payload` is always non-empty (only values larger than the
/// pointer spill — `plan_dispositions`).
fn write_overflow_chain(
    payload: &[u8],
    seal: Sealer<'_>,
    take: &mut dyn FnMut() -> u32,
    ovf: &mut Vec<(u32, Vec<u8>)>,
) -> Result<PageRef> {
    let slab = seal.cap.chain();
    let n = payload.len().div_ceil(slab);
    let indices: Vec<u32> = (0..n).map(|_| take()).collect();
    let mut next = PageRef::NONE;
    for (j, chunk) in payload.chunks(slab).enumerate().rev() {
        let (bytes, tag) = seal.page(
            indices[j],
            PAGE_OVERFLOW,
            0,
            chunk.len() as u32,
            next,
            chunk,
        )?;
        ovf.push((indices[j], bytes));
        next = PageRef {
            page: indices[j],
            tag,
        };
    }
    Ok(next)
}

/// Test: the body of `table`'s column-`column` statistics summary entry as this core encodes it.
#[cfg(test)]
pub(crate) fn statistics_summary_body(snapshot: &Snapshot, table: &str, column: usize) -> Vec<u8> {
    let statistics = snapshot
        .column_statistics(table, column)
        .expect("the column has statistics");
    let entries = statistics_column_entries(snapshot, table, column, statistics);
    catalog_tree::cat_stats_body(&entries[0]).to_vec()
}

/// One column's statistics entries in the chain layout (kind 4, `stats_kind`, table, column, an
/// item's ordinal, then the fields): its summary, then its MCV, histogram and term items. The
/// catalog tree's key carries the leading fields (`catalog_tree::cat_stats_key`).
fn statistics_column_entries(
    snapshot: &Snapshot,
    table_key: &str,
    column: usize,
    statistics: &ColumnStatistics,
) -> Vec<Vec<u8>> {
    let mut entries = Vec::new();
    {
        let table = snapshot
            .table(table_key)
            .expect("statistics reference a live table");
        let mut summary = vec![4u8, 0u8];
        push_string(&mut summary, &table.name);
        summary.extend_from_slice(&(column as u16).to_be_bytes());
        let mut flags = 0u8;
        if statistics.stale {
            flags |= 0b1;
        }
        if statistics.distinct_count.is_some() {
            flags |= 0b10;
        }
        if statistics.terms.is_some() {
            flags |= 0b100;
        }
        summary.push(flags);
        summary.extend_from_slice(&statistics.analyzed_rows.to_be_bytes());
        summary.extend_from_slice(&statistics.null_count.to_be_bytes());
        summary.extend_from_slice(&statistics.width_sum.to_be_bytes());
        summary.extend_from_slice(&statistics.distinct_count.unwrap_or(0).to_be_bytes());
        summary.extend_from_slice(&statistics.sample_rows.to_be_bytes());
        summary.extend_from_slice(&statistics.sample_nonnull_rows.to_be_bytes());
        summary.extend_from_slice(&(statistics.mcv.len() as u16).to_be_bytes());
        summary.extend_from_slice(&(statistics.histogram.len() as u16).to_be_bytes());
        if let Some(terms) = &statistics.terms {
            summary.extend_from_slice(&terms.occurrences.to_be_bytes());
            summary.extend_from_slice(&terms.untracked_rows.to_be_bytes());
            summary.extend_from_slice(&(terms.entries.len() as u16).to_be_bytes());
        }
        entries.push(summary);

        // A statistics value is a single value, not a leaf slot: the self-describing codec.
        let value_type = snapshot.store(table_key).column_type(column).value_type();
        let col_type = &*value_type;
        for (ordinal, mcv) in statistics.mcv.iter().enumerate() {
            let mut entry = vec![4u8, 1u8];
            push_string(&mut entry, &table.name);
            entry.extend_from_slice(&(column as u16).to_be_bytes());
            entry.extend_from_slice(&(ordinal as u16).to_be_bytes());
            entry.extend_from_slice(&mcv.frequency.to_be_bytes());
            let encoded = encode_value(col_type, &mcv.value.value);
            entry.extend_from_slice(&(encoded.len() as u16).to_be_bytes());
            entry.extend_from_slice(&encoded);
            entries.push(entry);
        }
        for (ordinal, bound) in statistics.histogram.iter().enumerate() {
            let mut entry = vec![4u8, 2u8];
            push_string(&mut entry, &table.name);
            entry.extend_from_slice(&(column as u16).to_be_bytes());
            entry.extend_from_slice(&(ordinal as u16).to_be_bytes());
            let encoded = encode_value(col_type, &bound.value);
            entry.extend_from_slice(&(encoded.len() as u16).to_be_bytes());
            entry.extend_from_slice(&encoded);
            entries.push(entry);
        }
        // v42 GIN term items (statistics.md §4.5/§7).
        for (ordinal, (term, rows)) in statistics.terms.iter().flat_map(|t| &t.entries).enumerate()
        {
            let mut entry = vec![4u8, 3u8];
            push_string(&mut entry, &table.name);
            entry.extend_from_slice(&(column as u16).to_be_bytes());
            entry.extend_from_slice(&(ordinal as u16).to_be_bytes());
            entry.extend_from_slice(&rows.to_be_bytes());
            entry.extend_from_slice(&(term.len() as u16).to_be_bytes());
            entry.extend_from_slice(term);
            entries.push(entry);
        }
    }
    entries
}

fn decode_statistics_value(
    buf: &[u8],
    pos: &mut usize,
    snapshot: &Snapshot,
    table_key: &str,
    column: usize,
) -> Result<StatisticsValue> {
    let table = snapshot
        .table(table_key)
        .ok_or_else(|| corrupt("statistics reference an unknown table"))?;
    let declared = table
        .columns
        .get(column)
        .ok_or_else(|| corrupt("statistics reference an unknown column"))?;
    // A custom-key type without its host code (host-types.md §9) has no key at all: its values are
    // kept unkeyed and unchecked for order, as a skewed collation's are, so the database still opens.
    let collation_skewed = declared
        .collation
        .as_deref()
        .is_some_and(|name| snapshot.collation_skew(name).is_some())
        || declared.ty.custom_key_unavailable();
    let ty = snapshot.store(table_key).column_type(column).value_type();
    let coll = declared
        .collation
        .as_deref()
        .and_then(|name| snapshot.resolve_collation(name));
    let value_len = read_u16(buf, pos)? as usize;
    if value_len == 0
        || value_len > crate::estimator_constants::STATISTICS_MAX_VALUE_BYTES
        || *pos + value_len > buf.len()
    {
        return Err(corrupt("invalid statistics value length"));
    }
    let encoded = &buf[*pos..*pos + value_len];
    *pos += value_len;
    let mut value_pos = 0usize;
    let mut sink = Vec::new();
    let value = read_value(&ty, encoded, &mut value_pos, None, &mut sink)?;
    if value_pos != encoded.len() || encode_value(&ty, &value) != encoded {
        return Err(corrupt("noncanonical statistics value"));
    }
    if matches!(value, Value::Null) {
        return Err(corrupt("statistics values may not be NULL"));
    }
    // A skewed collation's persisted values were ordered with the file-pinned bundle, not the
    // currently loaded bundle. The values remain byte-canonical, but rebuilding and validating
    // their comparison keys here could reject a healthy old file. Skewed facts are unavailable to
    // the estimator and are cleared by `upgrade_collations`, so retain an inert key until then.
    let key = if collation_skewed {
        Vec::new()
    } else {
        crate::executor::encode_typed_key(&declared.ty, &value, coll.as_deref())
            .map_err(|_| corrupt("invalid statistics comparison value"))?
    };
    // The length-bounded encoded bytes already matched the canonical form.
    if key.len() > crate::estimator_constants::STATISTICS_MAX_VALUE_BYTES {
        return Err(corrupt("oversized persisted statistics value"));
    }
    Ok(StatisticsValue { value, key })
}

fn decode_statistics_entry(
    buf: &[u8],
    pos: &mut usize,
    snapshot: &mut Snapshot,
    expected: &mut std::collections::HashMap<(String, usize), (usize, usize, usize)>,
) -> Result<()> {
    let subkind = read_u8(buf, pos)?;
    let group_key = (read_string(buf, pos)?, read_u16(buf, pos)? as usize);
    let (ref table_key, column) = group_key;
    let table = snapshot
        .table(table_key)
        .ok_or_else(|| corrupt("statistics reference an unknown table"))?;
    if column >= table.columns.len() {
        return Err(corrupt("statistics reference an unknown column"));
    }
    // An unavailable custom-key column's values carry no key (decode_statistics_value): skip the
    // key-order checks as for a skewed collation.
    let collation_skewed = table.columns[column]
        .collation
        .as_deref()
        .is_some_and(|name| snapshot.collation_skew(name).is_some())
        || table.columns[column].ty.custom_key_unavailable();
    match subkind {
        0 => {
            if expected.contains_key(&group_key) {
                return Err(corrupt("duplicate statistics summary"));
            }
            let flags = read_u8(buf, pos)?;
            if flags & !0b111 != 0 {
                return Err(corrupt("reserved statistics flag set"));
            }
            let analyzed_rows = read_i64(buf, pos)?;
            let null_count = read_i64(buf, pos)?;
            let width_sum = read_i64(buf, pos)?;
            let distinct_raw = read_i64(buf, pos)?;
            let sample_rows = read_u32(buf, pos)?;
            let sample_nonnull_rows = read_u32(buf, pos)?;
            let mcv_count = read_u16(buf, pos)? as usize;
            let histogram_count = read_u16(buf, pos)? as usize;
            let distribution = flags & 0b10 != 0;
            let term_flag = flags & 0b100 != 0;
            let (term_occurrences, untracked_rows, term_count) = if term_flag {
                (
                    read_i64(buf, pos)?,
                    read_i64(buf, pos)?,
                    read_u16(buf, pos)? as usize,
                )
            } else {
                (0, 0, 0)
            };
            if analyzed_rows < 0
                || null_count < 0
                || null_count > analyzed_rows
                || width_sum < 0
                || sample_rows as i64 > analyzed_rows
                || sample_rows as usize > crate::estimator_constants::STATISTICS_SAMPLE_ROWS
                || sample_nonnull_rows > sample_rows
                || mcv_count > crate::estimator_constants::STATISTICS_MCV_ENTRIES
                || histogram_count > crate::estimator_constants::STATISTICS_HISTOGRAM_BOUNDS
                || (distribution && distinct_raw < 0)
                || (!distribution && distinct_raw != 0)
                || (distribution && distinct_raw > analyzed_rows - null_count)
                || (histogram_count != 0 && histogram_count < 2)
                || distribution != crate::executor::distribution_eligible(&table.columns[column].ty)
                || term_flag
                    != crate::executor::term_eligible(snapshot.store(table_key).column_type(column))
                || term_occurrences < 0
                || untracked_rows < 0
                || untracked_rows > analyzed_rows - null_count
                || term_count > crate::estimator_constants::STATISTICS_TERM_ENTRIES
            {
                return Err(corrupt("invalid statistics summary"));
            }
            snapshot.put_column_statistics(
                table_key,
                column,
                ColumnStatistics {
                    analyzed_rows,
                    stale: flags & 0b1 != 0,
                    null_count,
                    width_sum,
                    distinct_count: distribution.then_some(distinct_raw),
                    sample_rows,
                    sample_nonnull_rows,
                    mcv: Vec::new(),
                    histogram: Vec::new(),
                    terms: term_flag.then(|| crate::executor::TermStatistics {
                        occurrences: term_occurrences,
                        untracked_rows,
                        entries: Vec::new(),
                    }),
                },
            );
            expected.insert(group_key, (mcv_count, histogram_count, term_count));
        }
        1 => {
            let (mcv_count, _, _) = *expected
                .get(&group_key)
                .ok_or_else(|| corrupt("statistics MCV precedes its summary"))?;
            let ordinal = read_u16(buf, pos)? as usize;
            let frequency = read_u32(buf, pos)?;
            let value = decode_statistics_value(buf, pos, snapshot, table_key, column)?;
            let statistics = snapshot
                .column_statistics_mut(table_key, column)
                .expect("summary was installed");
            if ordinal != statistics.mcv.len()
                || ordinal >= mcv_count
                || frequency == 0
                || frequency > statistics.sample_nonnull_rows
            {
                return Err(corrupt("invalid statistics MCV ordinal or frequency"));
            }
            if !collation_skewed
                && statistics
                    .mcv
                    .iter()
                    .any(|existing| existing.value.key == value.key)
            {
                return Err(corrupt("duplicate statistics MCV value"));
            }
            if !collation_skewed
                && let Some(previous) = statistics.mcv.last()
                && (frequency > previous.frequency
                    || (frequency == previous.frequency && value.key < previous.value.key))
            {
                return Err(corrupt("statistics MCV values are out of order"));
            }
            statistics
                .mcv
                .push(crate::executor::StatisticsMcv { value, frequency });
        }
        2 => {
            let (_, histogram_count, _) = *expected
                .get(&group_key)
                .ok_or_else(|| corrupt("statistics histogram precedes its summary"))?;
            let ordinal = read_u16(buf, pos)? as usize;
            let value = decode_statistics_value(buf, pos, snapshot, table_key, column)?;
            let statistics = snapshot
                .column_statistics_mut(table_key, column)
                .expect("summary was installed");
            if ordinal != statistics.histogram.len() || ordinal >= histogram_count {
                return Err(corrupt("invalid statistics histogram ordinal"));
            }
            if !collation_skewed
                && statistics
                    .histogram
                    .last()
                    .is_some_and(|previous| previous.key > value.key)
            {
                return Err(corrupt("statistics histogram is out of order"));
            }
            statistics.histogram.push(value);
        }
        3 => {
            let (_, _, term_count) = *expected
                .get(&group_key)
                .ok_or_else(|| corrupt("statistics term precedes its summary"))?;
            let ordinal = read_u16(buf, pos)? as usize;
            let rows = read_i64(buf, pos)?;
            let term_len = read_u16(buf, pos)? as usize;
            if term_len == 0
                || term_len > crate::estimator_constants::STATISTICS_MAX_VALUE_BYTES
                || *pos + term_len > buf.len()
            {
                return Err(corrupt("invalid statistics term length"));
            }
            let term = buf[*pos..*pos + term_len].to_vec();
            *pos += term_len;
            let statistics = snapshot
                .column_statistics_mut(table_key, column)
                .expect("summary was installed");
            let nonnull = statistics.analyzed_rows - statistics.null_count;
            let Some(terms) = statistics.terms.as_mut() else {
                return Err(corrupt("statistics term under a term-ineligible summary"));
            };
            if ordinal != terms.entries.len() || ordinal >= term_count || rows < 1 || rows > nonnull
            {
                return Err(corrupt("invalid statistics term ordinal or row count"));
            }
            if terms.entries.iter().any(|(existing, _)| *existing == term) {
                return Err(corrupt("duplicate statistics term"));
            }
            if let Some((previous, previous_rows)) = terms.entries.last()
                && (rows > *previous_rows || (rows == *previous_rows && term < *previous))
            {
                return Err(corrupt("statistics terms are out of order"));
            }
            terms.entries.push((term, rows));
        }
        _ => return Err(corrupt("unknown statistics entry subkind")),
    }
    Ok(())
}

/// Reject a row count that disagrees with its tree before `table_entry_bytes` asserts it. The engine
/// maintains the count exactly, so a disagreement here means the count restored from the catalog did
/// not match the leaves it described: a corrupt or misdirected page (storage.md §7).
fn check_table_row_count(root_data_page: u32, row_count: i64) -> Result<()> {
    if row_count < 0 || (root_data_page == 0) != (row_count == 0) {
        return Err(corrupt("table row count disagrees with its tree"));
    }
    Ok(())
}

/// The built-in scalar of a column of type `ty` whose values take a built-in scalar's codec: a
/// scalar's own, or a preloaded host type's family scalar (host-types.md §2.2); `None` for a
/// host-registered type or a placeholder, whose values take its class's codec.
fn stored_scalar(ty: &Type) -> Option<ScalarType> {
    match ty {
        Type::Scalar(s) => Some(*s),
        Type::Host(h) => h
            .entry
            .as_ref()
            .filter(|e| e.preloaded())
            .and_then(|e| e.family_scalar()),
        _ => None,
    }
}

/// Append a scalar column's entry after its name (format.md *Table definition entry*, v74): code
/// 26, the flags, the rest of its type reference (`u16` directory index ‖ `i32` typmod, *Type
/// reference*), then the default and collation — for a preloaded and a host type alike.
fn push_scalar_column(out: &mut Vec<u8>, w: DirWriter<'_>, col: &Column) {
    let mut type_ref = Vec::with_capacity(7);
    w.type_ref(
        &mut type_ref,
        &col.ty,
        (col.decimal, col.varchar_len, col.temporal),
    );
    out.push(type_ref[0]);
    let mut flags = 0u8;
    if col.not_null {
        flags |= 0b10;
    }
    if col.default.is_some() {
        flags |= 0b100;
    }
    if col.default_expr.is_some() {
        // bit3 default_is_expr (v8) — mutually exclusive with bit2 (a column has at
        // most one of a constant or an expression default — spec/fileformat/format.md).
        flags |= 0b1000;
    }
    // bit4 is_identity + bit5 identity_always (v15) — an IDENTITY column also carries
    // not_null (bit1) + the nextval expression default (bit3) — spec/design/sequences.md §13.
    match col.identity {
        Some(IdentityKind::Always) => flags |= 0b11_0000,
        Some(IdentityKind::ByDefault) => flags |= 0b1_0000,
        None => {}
    }
    // bit6 has_collation (v17) — a text column with a non-`C` effective collation
    // (spec/design/collation.md §5); the name is appended after the default.
    if col.collation.is_some() {
        flags |= 0b100_0000;
    }
    // bit7 is_generated (v55) — a stored generated column, always with bit3: its
    // generation expression takes the expr-text slot (generated-columns.md §9). bit0
    // generated_virtual (v62) — a virtual generated column, only with bit7.
    if col.generated.is_some() {
        flags |= 0b1000_1000;
        if col.generated_virtual {
            flags |= 0b1;
        }
    }
    out.push(flags);
    out.extend_from_slice(&type_ref[1..]);
    // A column with a constant DEFAULT (flags bit2) appends its pre-evaluated default value via the
    // value codec rows use — AFTER the type reference, presence-gated. A `DEFAULT NULL` is one 0x01.
    // An EXPRESSION default (flags bit3, v8) instead appends its expr-text (u16 length + UTF-8)
    // there — bit2/bit3 are exclusive.
    if let Some(d) = &col.default {
        match (stored_scalar(&col.ty), &col.ty) {
            (Some(s), _) => out.extend_from_slice(&encode_scalar(s, d)),
            // A host column's default is in its use's class codec (host-types.md §8).
            (None, Type::Host(h)) => out.extend_from_slice(&encode_host_default(h.layout, d)),
            _ => unreachable!("a scalar column of no scalar or host type"),
        }
    } else if let Some(de) = col.default_expr.as_ref().or(col.generated.as_ref()) {
        let et = de.expr_text.as_bytes();
        out.extend_from_slice(&(et.len() as u16).to_be_bytes());
        out.extend_from_slice(et);
    }
    push_generated_flags(out, w, col);
    // The effective collation name (v17, flags bit6) — last in the per-column entry, so
    // a non-collated column is byte-unchanged (spec/design/collation.md §5).
    if let Some(coll) = &col.collation {
        let cb = coll.as_bytes();
        out.extend_from_slice(&(cb.len() as u16).to_be_bytes());
        out.extend_from_slice(cb);
    }
}

/// One table's definition: its name (`u16` length, then the bytes), then the body of its table
/// definition entry (format.md *Table definition entry*), whose key carries the name. The table's
/// roots and row count are not here: they are its table state entry's
/// (`catalog_tree::cat_state_body`). `w` writes the type references (a collecting writer gathers the
/// type directory).
fn table_entry_bytes(table: &Table, w: DirWriter<'_>) -> Vec<u8> {
    let mut out = Vec::new();
    let name = table.name.as_bytes();
    out.extend_from_slice(&(name.len() as u16).to_be_bytes());
    out.extend_from_slice(name);
    out.extend_from_slice(&(table.columns.len() as u16).to_be_bytes());
    for col in &table.columns {
        let cn = col.name.as_bytes();
        out.extend_from_slice(&(cn.len() as u16).to_be_bytes());
        out.extend_from_slice(cn);
        // bit0 (primary_key through v4) is RETIRED in v5 — the pk ordinal list below is the
        // single authority; the bit is reserved, written 0 (spec/fileformat/format.md).
        if let Some(du) = &col.domain {
            push_domain_column(&mut out, w, col, du);
            continue;
        }
        match &col.ty {
            Type::Composite(_) | Type::Enum(_) => {
                // A composite column (v9): type_code 14, then flags, then the type name
                // (spec/fileformat/format.md). A composite DEFAULT is always an EXPRESSION default
                // (v44, flags bit3): its expr-text follows the type name. Bit2 (a constant default)
                // is never set. An enum column (v57) is the same with type_code 21
                // (spec/design/enum.md §4).
                let (code, tname) = match &col.ty {
                    Type::Composite(r) => (14u8, &r.name),
                    Type::Enum(r) => (21u8, &r.name),
                    _ => unreachable!(),
                };
                out.push(code);
                let mut flags = if col.not_null { 0b10u8 } else { 0 };
                if col.default_expr.is_some() {
                    flags |= 0b1000;
                }
                // bit7 is_generated (v55): the generation expression takes the expr-text slot.
                if col.generated.is_some() {
                    flags |= 0b1000_1000;
                }
                out.push(flags);
                let tn = tname.as_bytes();
                out.extend_from_slice(&(tn.len() as u16).to_be_bytes());
                out.extend_from_slice(tn);
                if let Some(de) = col.default_expr.as_ref().or(col.generated.as_ref()) {
                    let et = de.expr_text.as_bytes();
                    out.extend_from_slice(&(et.len() as u16).to_be_bytes());
                    out.extend_from_slice(et);
                }
                push_generated_flags(&mut out, w, col);
            }
            Type::Array(elem) => {
                // An array column (v10): type_code 15, flags, then the element type descriptor
                // (spec/design/array.md §3), then (v92, flags bit3) an expression DEFAULT's text, then
                // (v36, flags bit6) a text[] column's collation name. Bit2 is never set.
                out.push(15);
                let mut flags = if col.not_null { 0b10u8 } else { 0 };
                // bit6 has_collation (v36) — a text[] column with a non-`C` effective collation;
                // the name follows the element descriptor (spec/design/array.md §3).
                if col.collation.is_some() {
                    flags |= 0b100_0000;
                }
                if col.default_expr.is_some() {
                    flags |= 0b1000;
                }
                // bit7 is_generated + bit3 (v55): the generation expression text follows the
                // element descriptor, before the collation name. bit0 generated_virtual (v62).
                if col.generated.is_some() {
                    flags |= 0b1000_1000;
                    if col.generated_virtual {
                        flags |= 0b1;
                    }
                }
                out.push(flags);
                push_array_element_type(
                    &mut out,
                    w,
                    elem,
                    (col.decimal, col.varchar_len, col.temporal),
                );
                push_default_or_generated_text(&mut out, col);
                push_generated_flags(&mut out, w, col);
                if let Some(coll) = &col.collation {
                    let cb = coll.as_bytes();
                    out.extend_from_slice(&(cb.len() as u16).to_be_bytes());
                    out.extend_from_slice(cb);
                }
            }
            Type::Range(elem) => {
                // A range column (v16): type_code 17, flags, then the element type descriptor — one
                // scalar code (spec/design/ranges.md §3), then (v92, flags bit3) an expression
                // DEFAULT's text. Bit2 is never set.
                out.push(17);
                let mut flags = if col.not_null { 0b10u8 } else { 0 };
                if col.default_expr.is_some() {
                    flags |= 0b1000;
                }
                // bit7 is_generated + bit3 (v55): the generation expression text follows the
                // element descriptor. bit0 generated_virtual (v62).
                if col.generated.is_some() {
                    flags |= 0b1000_1000;
                    if col.generated_virtual {
                        flags |= 0b1;
                    }
                }
                out.push(flags);
                push_range_element_type(&mut out, w, elem);
                push_default_or_generated_text(&mut out, col);
                push_generated_flags(&mut out, w, col);
            }
            Type::Record(_) => {
                unreachable!("an anonymous record is never stored (composite.md §1)")
            }
            // A scalar column (v74): a preloaded or a host type, its type reference code 26.
            Type::Scalar(_) | Type::Host(_) => push_scalar_column(&mut out, w, col),
        }
    }
    // The primary key (v5): count, then the member column ordinals in KEY order
    // (constraints.md §3 — the list persists an order independent of declaration order).
    out.extend_from_slice(&(table.pk.len() as u16).to_be_bytes());
    for &i in &table.pk {
        out.extend_from_slice(&(i as u16).to_be_bytes());
    }
    // CHECK constraints (v4): count, then (name, expression text) per check, in the
    // catalog's evaluation order — the text is written back VERBATIM, so the bytes are
    // stable across create → commit → load → commit (spec/fileformat/format.md
    // "Check-expression text").
    out.extend_from_slice(&(table.checks.len() as u16).to_be_bytes());
    for check in &table.checks {
        let cn = check.name.as_bytes();
        out.extend_from_slice(&(cn.len() as u16).to_be_bytes());
        out.extend_from_slice(cn);
        let ce = check.expr_text.as_bytes();
        out.extend_from_slice(&(ce.len() as u16).to_be_bytes());
        out.extend_from_slice(ce);
        // v35: check_flags (bit0 has_host_deps — extensibility.md §7.1.3), then the dependency list.
        if check.host_deps.is_empty() {
            out.push(0);
        } else {
            out.push(1);
            push_host_deps(&mut out, w, &check.host_deps);
        }
    }
    // Secondary indexes (v5): count, then per index the name, key-column ordinals
    // (index-key order, duplicates allowed) and the v6 flags byte (bit0 unique —
    // spec/design/indexes.md §8) — in the catalog's ascending name byte order
    // (spec/design/indexes.md §6). Each index tree's root is in the table's state entry (v56).
    out.extend_from_slice(&(table.indexes.len() as u16).to_be_bytes());
    for idx in &table.indexes {
        let inm = idx.name.as_bytes();
        out.extend_from_slice(&(inm.len() as u16).to_be_bytes());
        out.extend_from_slice(inm);
        out.extend_from_slice(&(idx.keys.len() as u16).to_be_bytes());
        for k in &idx.keys {
            match k {
                // A column key: its ordinal (< col_count, so never 0xFFFF).
                IndexKey::Column(c) => out.extend_from_slice(&(*c as u16).to_be_bytes()),
                // An expression key (v26): the 0xFFFF sentinel, then the canonical text
                // (u16 len + UTF-8) — spec/design/indexes.md §6, format.md.
                IndexKey::Expr(e) => {
                    out.extend_from_slice(&0xFFFFu16.to_be_bytes());
                    let t = e.expr_text.as_bytes();
                    out.extend_from_slice(&(t.len() as u16).to_be_bytes());
                    out.extend_from_slice(t);
                }
            }
        }
        // index_flags: bit0 unique (v6), bit1 has_predicate (v27 — a partial index, indexes.md §9),
        // bit2 has_host_deps (v31 — a host-function index dependency, extensibility.md §8.1).
        out.push(
            (if idx.unique { 1 } else { 0 })
                | (if idx.predicate.is_some() { 2 } else { 0 })
                | (if idx.host_deps.is_empty() { 0 } else { 4 })
                | (if idx.timezone_deps.is_empty() { 0 } else { 8 })
                | (if idx.orders.is_empty() { 0 } else { 16 })
                | (if idx.constraint { 32 } else { 0 })
                | (if idx.opclass_deps.is_empty() { 0 } else { 64 }),
        );
        // v13: index_kind byte (0 = ordered B-tree, 1 = GIN — spec/design/gin.md §7).
        out.push(idx.kind as u8);
        // v90: a descriptor per GiST expression in key order, before the predicate.
        if idx.kind == IndexKind::Gist {
            for key in &idx.keys {
                if matches!(key, IndexKey::Expr(_)) {
                    match key.gist_type(&table.columns) {
                        Type::Range(elem) => {
                            out.push(17);
                            push_range_element_type(&mut out, w, elem);
                        }
                        ty => w.type_ref(&mut out, ty, (None, None, None)),
                    }
                }
            }
        }
        // v27: a partial index's predicate canonical text (u16 len + UTF-8), after index_kind —
        // only when bit1 is set (indexes.md §9, format.md).
        if let Some(p) = &idx.predicate {
            let t = p.expr_text.as_bytes();
            out.extend_from_slice(&(t.len() as u16).to_be_bytes());
            out.extend_from_slice(t);
        }
        // v31: the host-function dependency list (extensibility.md §8.1), after the predicate — only
        // when bit2 is set. Already sorted by (name, arg-type codes) at CREATE INDEX (a stable order,
        // CLAUDE.md §8).
        if !idx.host_deps.is_empty() {
            push_host_deps(&mut out, w, &idx.host_deps);
        }
        if !idx.timezone_deps.is_empty() {
            out.push(u8::from(idx.timezone_deps.dynamic));
            out.extend_from_slice(&(idx.timezone_deps.zones.len() as u16).to_be_bytes());
            for dep in &idx.timezone_deps.zones {
                for text in [&dep.name, &dep.version] {
                    out.extend_from_slice(&(text.len() as u16).to_be_bytes());
                    out.extend_from_slice(text.as_bytes());
                }
                out.extend_from_slice(&dep.checksum.to_be_bytes());
            }
        }
        // v46: the per-element key options (bit0 desc, bit1 nulls_first — indexes.md §11), one byte
        // per key element after every other optional section — only when bit4 is set (some element
        // is not the default ASC NULLS LAST).
        for o in &idx.orders {
            out.push(o.to_byte());
        }
        // v86: a GiST index's host opclass dependencies (builtin-registration.md §7 step 7c), last —
        // only when bit6 is set.
        if !idx.opclass_deps.is_empty() {
            out.extend_from_slice(&(idx.opclass_deps.len() as u16).to_be_bytes());
            for dep in &idx.opclass_deps {
                w.sig_ref(&mut out, &dep.ty);
                push_string(&mut out, &dep.opclass);
                push_string(&mut out, &dep.component_id);
                out.extend_from_slice(&dep.version.to_be_bytes());
            }
        }
    }
    // Foreign keys (v11): count, then per FK the name, the local-column ordinals (into THIS
    // table, list order), the referenced table name, the referenced-column ordinals (into the
    // PARENT, list order), and the v30 actions byte (bits 0-2 on_delete, bits 3-5 on_update; v40
    // bit 6 MATCH FULL) — in the catalog's ascending name byte order
    // (spec/design/constraints.md §6.9). An FK owns no B-tree (no root page).
    out.extend_from_slice(&(table.foreign_keys.len() as u16).to_be_bytes());
    for fk in &table.foreign_keys {
        let fnm = fk.name.as_bytes();
        out.extend_from_slice(&(fnm.len() as u16).to_be_bytes());
        out.extend_from_slice(fnm);
        out.extend_from_slice(&(fk.columns.len() as u16).to_be_bytes());
        for &c in &fk.columns {
            out.extend_from_slice(&(c as u16).to_be_bytes());
        }
        let rt = fk.ref_table.as_bytes();
        out.extend_from_slice(&(rt.len() as u16).to_be_bytes());
        out.extend_from_slice(rt);
        out.extend_from_slice(&(fk.ref_columns.len() as u16).to_be_bytes());
        for &c in &fk.ref_columns {
            out.extend_from_slice(&(c as u16).to_be_bytes());
        }
        out.push(
            fk_action_code(fk.on_delete)
                | (fk_action_code(fk.on_update) << 3)
                | (u8::from(fk.match_full) << 6),
        );
    }
    // EXCLUDE constraints (v21): count, then per exclusion the name, the backing GiST index name,
    // and the `(column ordinal, operator strategy)` element vector — in the catalog's ascending
    // name byte order (spec/design/gist.md §7/§8). The backing index is stored like any GiST
    // index (in the index list above); this entry layers the operator vector the §7 probe needs.
    out.extend_from_slice(&(table.exclusions.len() as u16).to_be_bytes());
    for exc in &table.exclusions {
        let en = exc.name.as_bytes();
        out.extend_from_slice(&(en.len() as u16).to_be_bytes());
        out.extend_from_slice(en);
        let ei = exc.index.as_bytes();
        out.extend_from_slice(&(ei.len() as u16).to_be_bytes());
        out.extend_from_slice(ei);
        out.extend_from_slice(&(exc.elements.len() as u16).to_be_bytes());
        for el in &exc.elements {
            out.extend_from_slice(&(el.column as u16).to_be_bytes());
            out.push(exclusion_op_code(&el.op));
            if let ExclusionOp::Host { symbol, right } = &el.op {
                // v87: a host operator's symbol and right operand type (builtin-registration.md §7
                // step 7d).
                push_string(&mut out, symbol);
                w.sig_ref(&mut out, right);
            }
        }
    }
    out
}

/// The 1-byte on-disk code for an `EXCLUDE` element operator (format.md): `&&` = 0, `=` = 1, a host
/// opclass's operator = 2 (v87).
fn exclusion_op_code(op: &ExclusionOp) -> u8 {
    match op {
        ExclusionOp::Overlaps => 0,
        ExclusionOp::Equal => 1,
        ExclusionOp::Host { .. } => 2,
    }
}

/// Decode an `EXCLUDE` element operator (its code, and for code 2 (v87) u16 symbol ‖ the right
/// operand's type reference); an unsupported code in an otherwise-valid file is `XX001`.
fn read_exclusion_op(buf: &[u8], pos: &mut usize, ld: &mut TypeDirLoad) -> Result<ExclusionOp> {
    match read_u8(buf, pos)? {
        0 => Ok(ExclusionOp::Overlaps),
        1 => Ok(ExclusionOp::Equal),
        2 => {
            let symbol = read_string(buf, pos)?;
            if symbol.is_empty() {
                return Err(corrupt(
                    "an exclusion-constraint host operator with no symbol",
                ));
            }
            let right = ld.read_sig(buf, pos)?;
            Ok(ExclusionOp::Host { symbol, right })
        }
        _ => Err(corrupt("unsupported exclusion-constraint operator code")),
    }
}

/// The v30 three-bit on-disk code for a referential action (format.md).
fn fk_action_code(a: FkAction) -> u8 {
    match a {
        FkAction::NoAction => 0,
        FkAction::Restrict => 1,
        FkAction::Cascade => 2,
        FkAction::SetNull => 3,
        FkAction::SetDefault => 4,
    }
}

/// Decode a v30 three-bit referential-action code; reserved codes are `XX001`.
fn fk_action_from_code(c: u8) -> Result<FkAction> {
    match c {
        0 => Ok(FkAction::NoAction),
        1 => Ok(FkAction::Restrict),
        2 => Ok(FkAction::Cascade),
        3 => Ok(FkAction::SetNull),
        4 => Ok(FkAction::SetDefault),
        _ => Err(corrupt("unsupported foreign-key action code")),
    }
}

/// Greedily pack item sizes into pages of capacity `cap`, returning groups of item
/// indices. An empty input yields one empty group (an empty page still exists). A
/// single item larger than `cap` is unsupported (no overflow pages in step-5b).
fn pack(sizes: &[usize], cap: usize) -> Result<Vec<Vec<usize>>> {
    let mut groups = Vec::new();
    let mut cur = Vec::new();
    let mut used = 0usize;
    for (i, &sz) in sizes.iter().enumerate() {
        if sz > cap {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "a record or table entry larger than a page is not supported",
            ));
        }
        if !cur.is_empty() && used + sz > cap {
            groups.push(std::mem::take(&mut cur));
            used = 0;
        }
        cur.push(i);
        used += sz;
    }
    groups.push(cur);
    Ok(groups)
}

/// One bootstrap meta slot's full `page_size` bytes (v33 fixed 64-byte header, zero descriptor). `to_image` copies it into both slots; an incremental commit pwrites it to the alternate
/// slot (`file.rs`). Single-sources the meta byte layout (spec/fileformat/format.md).
pub(crate) fn meta_page(
    cap: Cap,
    page_size: u32,
    txid: u64,
    root: PageRef,
    page_count: u32,
    free_list: PageRef,
    live_pages: u32,
) -> Vec<u8> {
    let mut p = vec![0u8; page_size as usize];
    p[0..4].copy_from_slice(&MAGIC);
    p[4..6].copy_from_slice(&FORMAT_VERSION.to_be_bytes());
    if cap.encrypted_variant() {
        // The encrypted variant (encrypted.md §6): the suite and its reserve, then the tags of the
        // catalog root and the free-list head at 64 and 80.
        p[6] = crate::crypto::SUITE_XAES;
        p[7] = crate::crypto::RESERVE as u8;
        p[64..80].copy_from_slice(&root.tag);
        p[80..96].copy_from_slice(&free_list.tag);
    }
    p[8..12].copy_from_slice(&page_size.to_be_bytes());
    p[12..20].copy_from_slice(&txid.to_be_bytes());
    p[20..24].copy_from_slice(&root.page.to_be_bytes());
    p[24..28].copy_from_slice(&page_count.to_be_bytes());
    // v25: offset 28 is the persisted free-list head (0 = empty); through v24 it was reserved 0.
    p[28..32].copy_from_slice(&free_list.page.to_be_bytes());
    // v34: offset 56 is the exact live page count (spec/design/memory.md §8.7).
    p[56..60].copy_from_slice(&live_pages.to_be_bytes());
    let crc = meta_crc(&p);
    p[32..36].copy_from_slice(&crc.to_be_bytes());
    p
}

/// The table catalog entry stores each expression text — a column DEFAULT, a CHECK, an expression
/// index key, a partial-index predicate — with a `u16` length (format.md *Catalog*), so a longer one
/// cannot be written: `0A000`, before any page is (views.md §3; a catalog entry itself may span
/// pages since v48).
fn check_catalog_text_lengths(snap: &Snapshot) -> Result<()> {
    let too_long = |t: &str| t.len() > u16::MAX as usize;
    for table in snap.tables_sorted() {
        let long = table
            .columns
            .iter()
            .filter_map(|c| c.default_expr.as_ref())
            .any(|d| too_long(&d.expr_text))
            || table.checks.iter().any(|c| too_long(&c.expr_text))
            || table.indexes.iter().any(|ix| {
                ix.keys
                    .iter()
                    .any(|k| matches!(k, IndexKey::Expr(e) if too_long(&e.expr_text)))
                    || ix
                        .predicate
                        .as_ref()
                        .is_some_and(|p| too_long(&p.expr_text))
            });
        if long {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "a stored expression of table {} is longer than 65535 bytes",
                    table.name
                ),
            ));
        }
    }
    Ok(())
}

/// A body page's full `page_size` bytes (header + payload, zero-padded). `to_image`
/// copies it into the image; an incremental commit pwrites it directly (`file.rs`). Single-sources
/// the page byte layout.
fn make_page(ps: usize, page_type: u8, item_count: u32, next_page: u32, payload: &[u8]) -> Vec<u8> {
    make_stamped_page(ps, page_type, item_count, next_page, payload, 0)
}

/// `make_page` carrying a txid16 stamp at header offset 2 (manifest-crc32.md §2.1), written before the
/// checksum so the page's own CRC-32 covers it.
fn make_stamped_page(
    ps: usize,
    page_type: u8,
    item_count: u32,
    next_page: u32,
    payload: &[u8],
    stamp: u16,
) -> Vec<u8> {
    let mut p = vec![0u8; ps];
    p[0] = page_type;
    p[2..4].copy_from_slice(&stamp.to_be_bytes());
    p[4..8].copy_from_slice(&item_count.to_be_bytes());
    p[8..12].copy_from_slice(&next_page.to_be_bytes());
    p[PAGE_HEADER..PAGE_HEADER + payload.len()].copy_from_slice(payload);
    // The per-page checksum (v7) is computed last, over every byte but its own field at [12,16).
    let crc = page_crc(&p);
    p[12..16].copy_from_slice(&crc.to_be_bytes());
    p
}

/// Write a meta slot into `image` (the whole-image path; `meta_page` is the single source). A
/// from-scratch image has an empty free-list, so `free_list_head = 0` (v25).
#[cfg(test)]
fn write_meta(
    image: &mut [u8],
    ps: usize,
    slot: usize,
    page_size: u32,
    txid: u64,
    root_page: u32,
    page_count: u32,
) {
    let off = slot * ps;
    image[off..off + ps].copy_from_slice(&meta_page(
        Cap::plain(page_size),
        page_size,
        txid,
        PageRef::plain(root_page),
        page_count,
        PageRef::NONE,
        page_count - ROOT_PAGE,
    ));
}

/// A validated meta slot's salient fields.
#[derive(Clone)]
pub(crate) struct Meta {
    protected: Arc<HashSet<u32>>,
    /// The suite byte (meta offset 6): `0` plaintext, [`crate::crypto::SUITE_XAES`] encrypted.
    pub(crate) suite: u8,
    pub(crate) txid: u64,
    pub(crate) root_page: u32,
    /// The catalog root's and the free-list head's tags (encrypted.md §6; zero in plaintext).
    pub(crate) root_tag: crate::crypto::Tag,
    pub(crate) free_list_tag: crate::crypto::Tag,
    /// On-disk page high-water — the next free page an incremental commit appends at (P6.1 part B).
    pub(crate) page_count: u32,
    /// The persisted free-list head (v25 — meta offset 28): the first `page_type 7` page, or `0`
    /// for an empty free-list. Open follows this chain instead of reconstructing the free-list.
    pub(crate) free_list_head: u32,
    /// The exact live page count (v34 — meta offset 56, spec/design/memory.md §8.7).
    pub(crate) live_pages: u32,
    /// The manifest-overflow chain's head and length (meta offsets 36 and 44, validated-cow.md §2):
    /// pages the next commit orphans (incremental-reclaim.md §3.1).
    pub(crate) manifest_head: u32,
    pub(crate) manifest_pages: u32,
    /// Deferral (deferred-interior.md §9): the slot's remap list, validated with the slot (§9.3).
    pub(crate) remap: Arc<RemapState>,
}

/// The meta page a demand-paged open selected (deterministic-simulation integrity checker,
/// spec/design/simulation-testing.md §8.3): its version, catalog root, page high-water, live page
/// count, and the generation's manifest dependencies.
#[cfg(feature = "sim")]
pub(crate) struct SimMeta {
    pub(crate) txid: u64,
    pub(crate) root_page: u32,
    pub(crate) root_tag: crate::crypto::Tag,
    pub(crate) page_count: u32,
    pub(crate) live_pages: u32,
    pub(crate) protected: Arc<HashSet<u32>>,
    pub(crate) free_list_head: u32,
    pub(crate) free_list_tag: crate::crypto::Tag,
    pub(crate) manifest_head: u32,
    pub(crate) manifest_pages: u32,
}

/// The meta [`Engine::open_shared_paging`] selected through `paging`: the newest valid candidate
/// whose validation the open cached (it caches exactly the generation it adopts). Reads only.
#[cfg(feature = "sim")]
pub(crate) fn sim_selected_meta(paging: &SharedPaging) -> Result<SimMeta> {
    let mut pg = paging.pager();
    let blocks = [pg.read_block(0)?, pg.read_block(1)?];
    let mut candidates: Vec<_> = blocks
        .iter()
        .filter_map(|b| parse_meta(b).map(|m| (m, b)))
        .collect();
    candidates.sort_by_key(|c| std::cmp::Reverse(c.0.txid));
    for (m, bytes) in candidates {
        if let Some(protected) = pg.cached_validation(bytes) {
            let u32_at = |at: usize| u32::from_be_bytes(bytes[at..at + 4].try_into().unwrap());
            return Ok(SimMeta {
                txid: m.txid,
                root_page: m.root_page,
                root_tag: m.root_tag,
                page_count: m.page_count,
                live_pages: m.live_pages,
                protected,
                free_list_head: m.free_list_head,
                free_list_tag: m.free_list_tag,
                manifest_head: u32_at(36),
                manifest_pages: u32_at(44),
            });
        }
    }
    Err(corrupt("no meta page was selected by the open"))
}

/// Open `image` the way a new process would, with `credential`, and list the GiST R-tree pages the
/// simulation explicitly enumerates (gist.md §4.1).
#[cfg(feature = "sim")]
pub(crate) fn sim_open_with_gist(
    image: &[u8],
    credential: Option<&crate::crypto::Credential>,
) -> Result<(Engine, Arc<SharedPaging>, Vec<u32>)> {
    let mut pager = Pager::from_store(Box::new(crate::blockstore::MemoryBlockStore::new(
        image.to_vec(),
    )))?;
    let env = crate::environment::Environment::default();
    let codec = unlock_pager(&mut pager, credential, &env)?;
    let capacity = crate::paging::cache_budget(crate::paging::DEFAULT_CACHE_BYTES);
    let paging = SharedPaging::with_codec(pager, capacity, codec);
    let gist = std::cell::RefCell::new(Vec::new());
    let hook = |p: u32| gist.borrow_mut().push(p);
    let engine = Engine::open_shared_paging_at(
        Arc::clone(&paging),
        &env,
        LoadAt {
            meta: None,
            gist: Some(&hook),
        },
    )?;
    Ok((engine, paging, gist.into_inner()))
}

/// [`sim_pointer_kinds`]'s result: each pointer kind's pages, and the manifest's dependencies.
#[cfg(feature = "sim")]
pub(crate) type SimPointerKinds = (std::collections::BTreeMap<String, Vec<u32>>, HashSet<u32>);

/// The page replay classifier (spec/design/simulation-testing.md §8.3 *Replays*, slice S13): the
/// pages of `image`'s selected generation by the kind of bound pointer that names each
/// (encrypted.md §2), each kind's pages ascending, and the pages that generation's manifest depends
/// on (its listed pages and its manifest-overflow pages). A chain's head is `free` or an
/// overflow kind and every later page its `_next` kind; a tree's root is `root` and every other node
/// `child` (`gist_child` in a GiST R-tree).
#[cfg(feature = "sim")]
pub(crate) fn sim_pointer_kinds(
    image: &[u8],
    credential: Option<&crate::crypto::Credential>,
) -> Result<SimPointerKinds> {
    use std::collections::{BTreeMap, BTreeSet};
    let (engine, paging, gist) = sim_open_with_gist(image, credential)?;
    let mt = sim_selected_meta(&paging)?;
    let deps: HashSet<u32> = mt.protected.iter().copied().collect();
    let mut sets: BTreeMap<String, BTreeSet<u32>> = BTreeMap::new();
    let mut add = |kind: &str, pg: u32| {
        sets.entry(kind.to_string()).or_default().insert(pg);
    };
    let cap = paging.cap();
    let mut chain = |head: PageRef, first: &str, next: &str| -> Result<()> {
        let mut kind = first;
        let mut p = head;
        while p.page != 0 {
            add(kind, p.page);
            let block = paging.read_body(p)?;
            let page = parse_page(&block)?;
            p = chain_content(&page, cap)?.0;
            kind = next;
        }
        Ok(())
    };
    // The catalog tree's root is the page the meta names, so it is `catalog` (below, with the other
    // stores); its other nodes are `child`, and no page is `catalog_next`.
    chain(
        PageRef {
            page: mt.free_list_head,
            tag: mt.free_list_tag,
        },
        "free",
        "free_next",
    )?;
    // Manifest-overflow pages are plaintext; the meta's tag binds them through its associated data.
    let mut id = mt.manifest_head;
    let mut n = 0;
    while id != 0 && n < mt.manifest_pages {
        add("manifest", id);
        let block = paging.pager().read_block(id)?;
        id = parse_page(&block)?.next_page;
        n += 1;
    }
    fn walk(node: &Node, kind: &str, add: &mut dyn FnMut(&str, u32)) {
        let page = node.page.load(Ordering::Acquire);
        if page != 0 {
            add(kind, page);
        }
        for child in &node.children {
            match child {
                Child::Resident(n) => walk(n, "child", add),
                Child::OnDisk(p) => add("child", p.page),
            }
        }
    }
    let snap = &engine.committed;
    let cat_root = snap.cat_store().and_then(|st| st.tree_root());
    for st in snap.stores_iter() {
        if let Some(root) = st.tree_root() {
            let catalog = cat_root.is_some_and(|c| Arc::ptr_eq(c, root));
            walk(root, if catalog { "catalog" } else { "root" }, &mut add);
        }
        for (_, row) in st.iter_entries()? {
            for v in &row {
                let (first, len, head) = match v {
                    Value::Unfetched(Unfetched::External { first, len, .. }) => {
                        (*first, *len, "overflow")
                    }
                    Value::Unfetched(Unfetched::ExternalComp {
                        first, stored_len, ..
                    }) => (*first, *stored_len, "overflow_lz4"),
                    _ => continue,
                };
                let fetch = |p: PageRef| paging.read_body(p);
                for (k, pg) in chain_pages(first, len as usize, &fetch, cap)?
                    .into_iter()
                    .enumerate()
                {
                    add(if k == 0 { head } else { "overflow_next" }, pg);
                }
            }
        }
    }
    for st in snap.index_stores_iter() {
        if let Some(root) = st.tree_root()
            && root.page.load(Ordering::Acquire) != 0
        {
            walk(root, "root", &mut add);
        }
    }
    // The explicit simulation walk inventoried the GiST pages. Distinguish
    // roots from children using the root references bound to the snapshot.
    let gist_roots: HashSet<u32> = snap
        .index_stores_iter()
        .filter_map(|store| store.disk_gist.as_ref().map(|tree| tree.root.page))
        .collect();
    for &pg in &gist {
        add(
            if !gist_roots.contains(&pg) {
                "gist_child"
            } else {
                "root"
            },
            pg,
        );
    }
    Ok((
        sets.into_iter()
            .map(|(k, v)| (k, v.into_iter().collect()))
            .collect(),
        deps,
    ))
}

/// The free list the meta slot of `image` holding version `v` persists (the simulator's commit-role
/// rule, spec/design/simulation-testing.md §14 S8); `None` when no slot holds it or the chain is
/// unreadable.
#[cfg(feature = "sim")]
pub(crate) fn sim_free_list(image: &[u8], ps: u32, v: u64) -> Option<Vec<u32>> {
    let m = (0..2)
        .filter_map(|slot| read_meta(image, ps as usize, slot))
        .find(|m| m.txid == v)?;
    let pager = Pager::from_store(Box::new(crate::blockstore::MemoryBlockStore::new(
        image.to_vec(),
    )))
    .ok()?;
    let paging = SharedPaging::new(pager, 1);
    read_free_list(
        &paging,
        PageRef {
            page: m.free_list_head,
            tag: m.free_list_tag,
        },
        m.page_count,
        &HashSet::new(),
    )
    .ok()
}

/// The page high-water and live page count of the meta slot of `image` holding version `v`
/// (the simulator's bounded-growth check, spec/design/simulation-testing.md §8.3).
#[cfg(feature = "sim")]
pub(crate) fn sim_meta_of(image: &[u8], ps: u32, v: u64) -> Option<(u32, u32)> {
    (0..2)
        .filter_map(|slot| read_meta(image, ps as usize, slot))
        .find(|m| m.txid == v)
        .map(|m| (m.page_count, m.live_pages))
}

/// The `(txid, page_count)` of a standalone meta block, or `None` if it is not a valid meta — the
/// page service's view of a meta page (spec/pageservice/README.md §3.2–§3.3).
pub(crate) fn meta_txid_and_page_count(m: &[u8]) -> Option<(u64, u32)> {
    parse_meta(m).map(|meta| (meta.txid, meta.page_count))
}

/// The page service's view of a meta page (spec/pageservice/README.md §3.5): the fields an owner
/// checks a page client's commit delta against. `None` when `m` is not a valid meta page.
pub(crate) struct MetaFields {
    /// The meta names the encrypted variant (a nonzero suite, encrypted.md §6).
    pub(crate) encrypted: bool,
    pub(crate) txid: u64,
    pub(crate) root_page: u32,
    pub(crate) page_count: u32,
    pub(crate) free_list_head: u32,
    pub(crate) manifest_head: u32,
    /// The number of pages the commit manifest lists (meta offset 40).
    pub(crate) dirty_count: u32,
    /// The length of the manifest overflow chain (meta offset 44).
    pub(crate) manifest_pages: u32,
    /// The CRC-32 over the manifest chain (meta offset 48, its high 4 bytes zero).
    pub(crate) manifest_crc: u64,
}

pub(crate) fn meta_fields(m: &[u8]) -> Option<MetaFields> {
    let meta = parse_meta(m)?;
    let u32_at = |at: usize| u32::from_be_bytes(m[at..at + 4].try_into().unwrap());
    Some(MetaFields {
        encrypted: meta.suite != 0,
        txid: meta.txid,
        root_page: meta.root_page,
        page_count: meta.page_count,
        free_list_head: meta.free_list_head,
        manifest_head: u32_at(36),
        dirty_count: u32_at(40),
        manifest_pages: u32_at(44),
        manifest_crc: u64::from_be_bytes(m[48..56].try_into().unwrap()),
    })
}

/// CRC-64/ECMA-182 continuing from `crc`: the page service's commit-resolution digest of a meta page
/// (through v52 also the validated-COW page identity and manifest-chain digest).
pub(crate) fn commit_crc64(crc: u64, bytes: &[u8]) -> u64 {
    commit_manifest::extend(crc, bytes)
}

/// The bytes of one commit-manifest entry (v53: page id and CRC-32).
pub(crate) const MANIFEST_ENTRY: usize = commit_manifest::ENTRY;

/// A listed page's manifest identity and the chain digest's step (manifest-crc32.md §2): the page
/// service checks a client's delta with these.
pub(crate) fn manifest_page_digest(page: &[u8], encrypted: bool) -> u64 {
    commit_manifest::page_digest(page, encrypted)
}

pub(crate) fn manifest_chain_extend(crc: u64, bytes: &[u8]) -> u64 {
    commit_manifest::chain_extend(crc, bytes)
}

pub(crate) fn manifest_page_header_ok(page: &[u8], txid: u64) -> bool {
    commit_manifest::manifest_page_header_ok(page, txid)
}

/// How many manifest entries a meta page of `ps` bytes holds inline, and how many one manifest
/// overflow page holds (spec/fileformat/format.md).
pub(crate) fn manifest_capacities(ps: usize, cap: Cap) -> (usize, usize) {
    commit_manifest::capacities(ps, cap)
}

/// `page_type` for a manifest overflow page.
pub(crate) const PAGE_MANIFEST_TYPE: u8 = commit_manifest::PAGE_MANIFEST;

/// A body page's header fields, after its CRC-32 is checked (`XX001` otherwise).
pub(crate) struct PageHeaderFields {
    pub(crate) page_type: u8,
    pub(crate) item_count: u32,
    pub(crate) next_page: u32,
}

pub(crate) fn page_header(block: &[u8]) -> Result<PageHeaderFields> {
    let page = parse_page(block)?;
    Ok(PageHeaderFields {
        page_type: page.page_type,
        item_count: page.item_count,
        next_page: page.next_page,
    })
}

/// Encode a commit manifest into `meta` for the pages `written` on overflow pages `ids` (tests
/// that build a commit delta by hand).
#[cfg(test)]
pub(crate) fn encode_manifest(
    meta: Vec<u8>,
    written: &[(u32, Vec<u8>)],
    ids: &[u32],
) -> (Vec<u8>, Vec<(u32, Vec<u8>)>) {
    let cap = Cap::plain(meta.len() as u32);
    commit_manifest::encode(meta, cap, commit_manifest::entries_of(written, false), ids)
}

/// A body page of type `page_type` (tests that build a commit delta by hand).
#[cfg(test)]
pub(crate) fn test_page(ps: usize, page_type: u8, payload: &[u8]) -> Vec<u8> {
    make_page(ps, page_type, 1, 0, payload)
}

/// [`test_page`] carrying a txid16 stamp (manifest-crc32.md §2.1).
#[cfg(test)]
pub(crate) fn test_stamped_page(ps: usize, page_type: u8, payload: &[u8], stamp: u16) -> Vec<u8> {
    make_stamped_page(ps, page_type, 1, 0, payload, stamp)
}

/// Validate a standalone meta block; None if it is not a valid meta. Shared by `read_meta` (whole
/// image) and the demand-paged loader (which reads meta slots 0/1 as individual blocks).
pub(crate) fn parse_meta(m: &[u8]) -> Option<Meta> {
    if m.len() < 64 || u32::from_be_bytes(m[8..12].try_into().unwrap()) as usize != m.len() {
        return None;
    }
    if m[0..4] != MAGIC {
        return None;
    }
    if u16::from_be_bytes([m[4], m[5]]) != FORMAT_VERSION {
        return None;
    }
    // Offsets 6/7: the encryption suite and its reserve (encrypted.md §6) — `0, 0` in plaintext.
    let suite = match (m[6], m[7] as usize) {
        (0, 0) => 0,
        (crate::crypto::SUITE_XAES, crate::crypto::RESERVE)
            if m.len() >= crate::crypto::MIN_PAGE_SIZE =>
        {
            crate::crypto::SUITE_XAES
        }
        _ => return None,
    };
    let stored = u32::from_be_bytes([m[32], m[33], m[34], m[35]]);
    if meta_crc(m) != stored {
        return None;
    }
    let first_body = if suite == 0 {
        ROOT_PAGE
    } else {
        crate::crypto::FIRST_BODY_PAGE
    };
    let page_count = u32::from_be_bytes(m[24..28].try_into().unwrap());
    // v25: offset 28 is the free-list head — 0 (empty) or a real body page in [2, page_count).
    let free_list_head = u32::from_be_bytes(m[28..32].try_into().unwrap());
    if free_list_head != 0 && (free_list_head < first_body || free_list_head >= page_count) {
        return None;
    }
    let root_page = u32::from_be_bytes(m[20..24].try_into().unwrap());
    if root_page < first_body || root_page >= page_count {
        return None;
    }
    // Bytes 60–63 are reserved zero (format.md *Meta page*) unless the deferred-interior layout gives
    // them to remap_entries; slot selection validates them either way (deferred-interior.md §9.3), as
    // all four implementations must, or they recover different generations from one damaged file.
    let remap = RemapState::decode(m, first_body, page_count)?;
    // v34: the live pages are a subset of the body pages.
    let live_pages = u32::from_be_bytes(m[56..60].try_into().unwrap());
    if live_pages > page_count - first_body {
        return None;
    }
    let tag_at = |at: usize| -> crate::crypto::Tag {
        if suite == 0 {
            crate::crypto::NO_TAG
        } else {
            m[at..at + 16].try_into().unwrap()
        }
    };
    let free_list_tag = tag_at(80);
    if free_list_head == 0 && free_list_tag != crate::crypto::NO_TAG {
        return None;
    }
    Some(Meta {
        protected: Arc::new(HashSet::new()),
        suite,
        txid: u64::from_be_bytes(m[12..20].try_into().unwrap()),
        root_page,
        root_tag: tag_at(64),
        free_list_tag,
        page_count,
        free_list_head,
        live_pages,
        manifest_head: u32::from_be_bytes(m[36..40].try_into().unwrap()),
        manifest_pages: u32::from_be_bytes(m[44..48].try_into().unwrap()),
        remap: Arc::new(remap),
    })
}

/// Validate one meta slot of a whole image; None if it is not a valid meta.
fn read_meta(image: &[u8], ps: usize, slot: usize) -> Option<Meta> {
    let off = slot * ps;
    if off + ps > image.len() {
        return None;
    }
    parse_meta(&image[off..off + ps])
}

/// Pick the valid meta slot with the highest txid (tie → slot 0); the lone valid
/// slot on a torn write; error if neither is valid (spec/fileformat/format.md).
fn select_meta(image: &[u8], ps: usize) -> Result<Meta> {
    let mut candidates: Vec<_> = (0..2)
        .filter_map(|slot| read_meta(image, ps, slot).map(|m| (m, slot)))
        .collect();
    candidates.sort_by_key(|c| std::cmp::Reverse(c.0.txid));
    for (mut meta, slot) in candidates {
        let window = match parse_meta(&image[(slot ^ 1) * ps..((slot ^ 1) + 1) * ps]) {
            Some(other) if other.txid < meta.txid => commit_manifest::StampWindow {
                floor: other.txid,
                newest: meta.txid,
            },
            _ => commit_manifest::StampWindow::NONE,
        };
        if let Some(protected) = commit_manifest::validate(
            &image[slot * ps..(slot + 1) * ps],
            (image.len() / ps) as u32,
            window,
            |id, buf| {
                buf.clear();
                buf.extend_from_slice(&image[id as usize * ps..(id as usize + 1) * ps]);
                Ok(())
            },
        )? {
            meta.protected = Arc::new(protected);
            return Ok(meta);
        }
    }
    Err(corrupt("no complete valid meta page"))
}

/// A parsed page: header fields + a borrowed payload slice.
struct Page<'a> {
    page_type: u8,
    /// Header byte 1: on a catalog page, bit0 `continued` (v48); 0 elsewhere.
    flags: u8,
    item_count: u32,
    next_page: u32,
    payload: &'a [u8],
}

/// Parse one standalone page block (header + borrowed payload). The single-block reader the demand-
/// paged loader and fault path use (a page read through the pager is exactly one block); `read_page`
/// slices it out of a whole image.
fn parse_page(block: &[u8]) -> Result<Page<'_>> {
    if block.len() < PAGE_HEADER {
        return Err(corrupt("page shorter than its header"));
    }
    // Verify the per-page checksum (v7) before trusting any header field — a mismatch is silent
    // at-rest corruption (spec/fileformat/format.md *Page header*; storage.md §6).
    let stored = u32::from_be_bytes([block[12], block[13], block[14], block[15]]);
    if page_crc(block) != stored {
        return Err(corrupt("page checksum mismatch (corrupted page)"));
    }
    if block[1] != 0 {
        // `page_flags` is reserved on every page type (format.md *Page header*, v56).
        return Err(corrupt("reserved page flags set"));
    }
    Ok(Page {
        page_type: block[0],
        flags: block[1],
        item_count: u32::from_be_bytes([block[4], block[5], block[6], block[7]]),
        next_page: u32::from_be_bytes([block[8], block[9], block[10], block[11]]),
        payload: &block[PAGE_HEADER..],
    })
}

fn read_page(image: &[u8], ps: usize, index: u32) -> Result<Page<'_>> {
    let off = index as usize * ps;
    if off + ps > image.len() {
        return Err(corrupt("page index out of range"));
    }
    parse_page(&image[off..off + ps])
}

/// One page's full block, copied out of a whole image — the overflow-chain `fetch` for the
/// in-memory load path (`read_tree`, large-values.md §12).
fn page_block(image: &[u8], ps: usize, index: u32) -> Result<Vec<u8>> {
    let off = index as usize * ps;
    if off + ps > image.len() {
        return Err(corrupt("page index out of range"));
    }
    Ok(image[off..off + ps].to_vec())
}

/// The shift that puts each of `n` rows in one of 64 buckets of a kind 6 region's exception mask
/// (`RegionDir::For`): every row `i < n` has `i >> shift < 64`.
fn exc_bucket_shift(n: usize) -> u8 {
    let mut shift = 0u8;
    while n.saturating_sub(1) >> shift >= 64 {
        shift += 1;
    }
    shift
}

/// One leaf column region's parsed shape (spec/fileformat/format.md "Leaf node"), by its kind. A
/// plain fixed-width region is a null bitmap + dense untagged slots; a plain variable region is an
/// end-offset value directory + tagged codec bytes (NULL = zero-length span).
enum RegionDir {
    /// A key column the page does not store: record `i`'s slot is `width` bytes of key `i` at `at`.
    Elided { width: usize, at: usize },
    Fixed {
        width: usize,
        /// Payload offset of the region's null bitmap (`ceil(N/8)` bytes, MSB-first, set = NULL).
        bitmap: usize,
        /// Payload offset of slot 0; slot `i` is `width` bytes at `body + i·width`.
        body: usize,
    },
    /// Base plus offsets (kind 1, or kind 6 with exceptions): record `i`'s slot is
    /// `base + offset[i]` at `width`, or for an exception row its stored body, read in place
    /// ([`PaxDirs::for_value`]); nothing is rebuilt.
    For {
        width: usize,
        bitmap: usize,
        base: u64,
        /// The offset width, and the payload offset of offset 0.
        bw: usize,
        offs: usize,
        /// Kind 6: the payload offset of the `exc_n` exception rows (`u16`, ascending), whose
        /// bodies follow them. `exc_mask` has bit `b` set when some exception row `r` has
        /// `r >> exc_shift == b`, so a row in a clear bucket is no exception
        /// ([`exc_bucket_shift`]). Kind 1: no exceptions, a zero mask.
        exc: usize,
        exc_n: u8,
        exc_shift: u8,
        exc_mask: u64,
    },
    Var {
        /// Payload offset of the `N` big-endian `u16` end offsets into the value blob. The
        /// directory is validated once at fault time and retained zero-copy in the page block.
        ends: usize,
        /// Payload offset of the value blob.
        body: usize,
    },
    /// A dictionary (kind 2): `ends` and `body` are the entries' directory and blob, and value `i`
    /// is entry `payload[codes + i]`.
    Dict {
        ends: usize,
        body: usize,
        codes: usize,
    },
    /// A `bool` column as bits (kind 7): record `i`'s value is bit `i` of the value bitmap at
    /// `bits`, MSB-first ([`PaxDirs::bit`]), read in place.
    Bits {
        /// Payload offsets of the null bitmap and of the value bitmap, each `ceil(N/8)` bytes.
        bitmap: usize,
        bits: usize,
    },
    /// Packed integer arrays (kind 4): `N` count bytes at `counts`, and the elements as
    /// `element − base` in `bits` bits each from `data`. A value is decoded alone when read
    /// ([`PaxDirs::arr_value`]); `starts[k]` is the element index at which row
    /// `ARR_INDEX_ROWS·k`'s elements start, built at the parse, so finding a row's elements sums at
    /// most `ARR_INDEX_ROWS − 1` counts.
    Arr {
        width: usize,
        counts: usize,
        base: u64,
        bits: usize,
        data: usize,
        starts: Box<[u32]>,
        elements: u32,
    },
}

/// How many rows one entry of a packed-array region's row index covers.
const ARR_INDEX_ROWS: usize = 16;

/// Where a variable-width value's stored span lives.
enum VarSpan<'a> {
    /// In the page payload, at this offset.
    Page(usize, &'a [u8]),
    /// A packed array value decoded alone into its plain tagged form, owned by the reader.
    Owned(Vec<u8>),
}

/// The string payload, with its original size if compressed. A byte
/// count only needs framing. A character count must examine the body.
enum StringSpan<'a> {
    Inline(&'a [u8], Option<usize>),
    External(PageRef, usize, Option<usize>),
}

#[derive(Clone, Copy, Debug)]
pub(crate) struct TextLengths {
    pub bytes: usize,
    pub chars: usize,
}

impl TextLengths {
    pub(crate) fn from_str(text: &str) -> Self {
        Self {
            bytes: text.len(),
            chars: text.chars().count(),
        }
    }

    fn from_payload(stored: &[u8], raw_len: Option<usize>) -> Result<Self> {
        if let Some(raw) = raw_len {
            let chars = if crate::lz4::decodes_ascii(stored, raw) {
                raw
            } else {
                crate::lz4::decoded_char_count(stored, raw)?
            };
            return Ok(Self { bytes: raw, chars });
        }
        if stored.is_ascii() {
            return Ok(Self {
                bytes: stored.len(),
                chars: stored.len(),
            });
        }
        let text = std::str::from_utf8(stored).map_err(|_| corrupt("non-UTF-8 text value"))?;
        Ok(Self::from_str(text))
    }
}

impl VarSpan<'_> {
    fn bytes(&self) -> &[u8] {
        match self {
            VarSpan::Page(_, b) => b,
            VarSpan::Owned(b) => b,
        }
    }
}

/// A validated PAX (column-major) leaf's page-backed directories (spec/fileformat/format.md "Leaf
/// node"). All offsets index into the page payload; value bytes are read in place wherever the page
/// holds them, so the lazy decoder's zero-copy form still references the shared page block.
struct PaxDirs {
    n: usize,
    /// The one length of every key, or 0 when the page has a key directory.
    key_len: usize,
    /// The shared key prefix's payload offset and length (length 0: none stored).
    prefix: usize,
    prefix_len: usize,
    key_dir: usize, // payload offset of the N-entry key end-offset directory (absent: fixed key)
    key_blob: usize, // payload offset where the stored keys (suffixes, under a prefix) start
    /// Payload offset of the column directory: the bytes before it are the leaf's key section.
    col_dir: usize,
    /// The payload's content length, `colStart[K]`: the leaf's size.
    end: usize,
    regions: Vec<RegionDir>, // K regions, in declaration order
}

impl PaxDirs {
    /// Read entry `i` from a validated big-endian `u16` end-offset directory retained in `payload`.
    #[inline]
    fn end_offset(payload: &[u8], directory: usize, i: usize) -> usize {
        let at = directory + i * 2;
        u16::from_be_bytes([payload[at], payload[at + 1]]) as usize
    }

    /// The span `[start, end)` of entry `i` of a validated end-offset directory.
    #[inline]
    fn dir_span(payload: &[u8], directory: usize, i: usize) -> (usize, usize) {
        let lo = if i == 0 {
            0
        } else {
            Self::end_offset(payload, directory, i - 1)
        };
        (lo, Self::end_offset(payload, directory, i))
    }

    /// Stored key `i`'s span within the key blob: the key without the leaf's shared prefix.
    #[inline]
    fn suffix_span(&self, payload: &[u8], i: usize) -> (usize, usize) {
        if self.key_len > 0 {
            let w = self.key_len - self.prefix_len;
            (i * w, (i + 1) * w)
        } else {
            Self::dir_span(payload, self.key_dir, i)
        }
    }

    fn suffix<'a>(&self, payload: &'a [u8], i: usize) -> &'a [u8] {
        let (lo, hi) = self.suffix_span(payload, i);
        &payload[self.key_blob + lo..self.key_blob + hi]
    }

    fn prefix<'a>(&self, payload: &'a [u8]) -> &'a [u8] {
        &payload[self.prefix..self.prefix + self.prefix_len]
    }

    /// Key `i`'s length.
    fn key_len_at(&self, payload: &[u8], i: usize) -> usize {
        let (lo, hi) = self.suffix_span(payload, i);
        self.prefix_len + hi - lo
    }

    /// Key `i`: a view of the page, or — when the page stores a shared prefix — a key built for the
    /// caller (the leaf keeps no rebuilt keys).
    fn key<'a>(&self, payload: &'a [u8], i: usize) -> Cow<'a, [u8]> {
        if self.prefix_len == 0 {
            return Cow::Borrowed(self.suffix(payload, i));
        }
        Cow::Owned(self.key_owned(payload, i))
    }

    /// Key `i` as a span: of the page, or — under a shared prefix — built into `buf`.
    fn key_into<'a>(&self, payload: &'a [u8], i: usize, buf: &'a mut Vec<u8>) -> &'a [u8] {
        if self.prefix_len == 0 {
            return self.suffix(payload, i);
        }
        buf.clear();
        buf.extend_from_slice(self.prefix(payload));
        buf.extend_from_slice(self.suffix(payload, i));
        buf
    }

    /// `key(i).cmp(probe)`, without building key `i`: the probe is compared with the shared prefix,
    /// then with the stored suffix.
    fn cmp_key(&self, payload: &[u8], i: usize, probe: &[u8]) -> std::cmp::Ordering {
        let prefix = self.prefix(payload);
        if probe.len() < prefix.len() {
            return prefix[..probe.len()]
                .cmp(probe)
                .then(std::cmp::Ordering::Greater);
        }
        let (head, rest) = probe.split_at(prefix.len());
        prefix
            .cmp(head)
            .then_with(|| self.suffix(payload, i).cmp(rest))
    }

    /// An owned copy of key `i`, without rebuilding the leaf's other keys.
    fn key_owned(&self, payload: &[u8], i: usize) -> Vec<u8> {
        let suffix = self.suffix(payload, i);
        let mut key = Vec::with_capacity(self.prefix_len + suffix.len());
        key.extend_from_slice(self.prefix(payload));
        key.extend_from_slice(suffix);
        key
    }

    /// Binary-search the keys for `key`: `Ok(i)` when it is key `i`, else `Err(i)` for its slot.
    /// The probe is compared with the shared prefix once and then with the stored suffixes, so a
    /// lookup does not rebuild the keys.
    fn search(&self, payload: &[u8], key: &[u8]) -> std::result::Result<usize, usize> {
        let prefix = self.prefix(payload);
        let Some(rest) = key.strip_prefix(prefix) else {
            // The probe differs from every key within the prefix: it sorts before all or after all.
            return Err(if key < prefix { 0 } else { self.n });
        };
        // Consecutive fixed keys give a direct slot. An exact suffix
        // match is required, since sparse keys can have arbitrary gaps.
        if self.n >= 8 && self.key_len == key.len() && (1..=4).contains(&rest.len()) {
            let first = self.suffix(payload, 0);
            let delta = rest
                .iter()
                .zip(first)
                .fold(0i64, |d, (&a, &b)| d * 256 + i64::from(a) - i64::from(b));
            if (0..self.n as i64).contains(&delta) && self.suffix(payload, delta as usize) == rest {
                return Ok(delta as usize);
            }
        }
        let (mut lo, mut hi) = (0usize, self.n);
        while lo < hi {
            let mid = (lo + hi) / 2;
            match self.suffix(payload, mid).cmp(rest) {
                std::cmp::Ordering::Less => lo = mid + 1,
                std::cmp::Ordering::Greater => hi = mid,
                std::cmp::Ordering::Equal => return Ok(mid),
            }
        }
        Err(lo)
    }

    /// A packed-array region's value `i`, from its count byte: `None` for NULL, else the element
    /// count.
    #[inline]
    fn arr_count(payload: &[u8], counts: usize, i: usize) -> Option<usize> {
        match payload[counts + i] {
            255 => None,
            m => Some(m as usize),
        }
    }

    /// Whether value `(record i, column c)` is NULL — the region bitmap (fixed-width) or the
    /// zero-length span (variable), with **no value decode**.
    fn is_null(&self, payload: &[u8], c: usize, i: usize) -> bool {
        match &self.regions[c] {
            RegionDir::Elided { .. } => false,
            RegionDir::Fixed { bitmap, .. }
            | RegionDir::For { bitmap, .. }
            | RegionDir::Bits { bitmap, .. } => payload[bitmap + i / 8] & (0x80 >> (i % 8)) != 0,
            RegionDir::Var { ends, .. } => {
                let (lo, hi) = Self::dir_span(payload, *ends, i);
                lo == hi
            }
            RegionDir::Dict { ends, codes, .. } => {
                let (lo, hi) = Self::dir_span(payload, *ends, payload[codes + i] as usize);
                lo == hi
            }
            RegionDir::Arr { counts, .. } => Self::arr_count(payload, *counts, i).is_none(),
        }
    }

    /// The untagged value body of `(record i, column c)` of a fixed-width column: a view of the
    /// page, or built into `buf` from a base and offset or from the key. A NULL's slot is never
    /// read (the bitmap is the sole authority).
    /// `buf` holds at least the column's width ([`slot_buf`]).
    fn slot<'a>(&self, payload: &'a [u8], c: usize, i: usize, buf: &'a mut [u8]) -> &'a [u8] {
        match &self.regions[c] {
            RegionDir::Elided { width, at } => {
                // The bytes of the key at the column's key offset: of the shared prefix, of the
                // stored suffix, or — straddling the two — the two parts joined in `buf`.
                let (at, w, kp) = (*at, *width, self.prefix_len);
                if at + w <= kp {
                    &payload[self.prefix + at..self.prefix + at + w]
                } else if at >= kp {
                    &self.suffix(payload, i)[at - kp..at - kp + w]
                } else {
                    let head = kp - at;
                    buf[..head].copy_from_slice(&payload[self.prefix + at..self.prefix + kp]);
                    buf[head..w].copy_from_slice(&self.suffix(payload, i)[..w - head]);
                    &buf[..w]
                }
            }
            RegionDir::Fixed { width, body, .. } => {
                &payload[body + i * width..body + (i + 1) * width]
            }
            RegionDir::For { width, .. } => {
                // One 8-byte store, so the decoder's load of the low `w` bytes forwards from it.
                let w = *width;
                buf[..8].copy_from_slice(&self.for_value(payload, c, i).to_be_bytes());
                &buf[8 - w..8]
            }
            RegionDir::Bits { bits, .. } => {
                buf[0] = Self::bit(payload, *bits, i);
                &buf[..1]
            }
            RegionDir::Var { .. } | RegionDir::Dict { .. } | RegionDir::Arr { .. } => {
                unreachable!("a variable-width region has no slots")
            }
        }
    }

    /// Bit `i` of the value bitmap at `bits` (MSB-first): a bit region's present value `i`, 1 for
    /// true and 0 for false — its one-byte slot.
    #[inline]
    fn bit(payload: &[u8], bits: usize, i: usize) -> u8 {
        (payload[bits + i / 8] >> (7 - i % 8)) & 1
    }

    /// A base-plus-offsets value `(record i, column c)`: the base plus offset `i`, one load of the
    /// offset's width.
    #[inline]
    fn for_value(&self, payload: &[u8], c: usize, i: usize) -> u64 {
        let RegionDir::For {
            width,
            base,
            bw,
            offs,
            exc,
            exc_n,
            exc_shift,
            exc_mask,
            ..
        } = &self.regions[c]
        else {
            unreachable!("not a base-plus-offsets region")
        };
        if (exc_mask >> (i >> exc_shift)) & 1 != 0
            && let Some(at) = Self::pfor_exc(payload, *exc, *exc_n as usize, *width, i)
        {
            return be_uint(&payload[at..at + width]);
        }
        let at = offs + i * bw;
        let off = match bw {
            0 => 0,
            1 => payload[at] as u64,
            2 => u16::from_be_bytes([payload[at], payload[at + 1]]) as u64,
            _ => u32::from_be_bytes([
                payload[at],
                payload[at + 1],
                payload[at + 2],
                payload[at + 3],
            ]) as u64,
        };
        base.wrapping_add(off)
    }

    /// The payload offset of row `i`'s exception body in a kind 6 region whose `e` exception rows
    /// are at `rows` (bodies of width `w` after them); `None` when row `i` is not an exception.
    fn pfor_exc(payload: &[u8], rows: usize, e: usize, w: usize, i: usize) -> Option<usize> {
        let row = |k: usize| u16::from_be_bytes([payload[rows + 2 * k], payload[rows + 2 * k + 1]]);
        let (mut lo, mut hi) = (0, e);
        while lo < hi {
            let m = (lo + hi) / 2;
            if (row(m) as usize) < i {
                lo = m + 1;
            } else {
                hi = m;
            }
        }
        (lo < e && row(lo) as usize == i).then(|| rows + 2 * e + lo * w)
    }

    /// A present stored fixed-width value of width at most 8 read as a big-endian unsigned integer,
    /// without building its body.
    fn fixed_u64(&self, payload: &[u8], c: usize, i: usize) -> u64 {
        match &self.regions[c] {
            RegionDir::For { .. } => self.for_value(payload, c, i),
            RegionDir::Bits { bits, .. } => Self::bit(payload, *bits, i) as u64,
            _ => {
                let mut buf = [0u8; 16];
                be_uint(self.slot(payload, c, i, &mut buf))
            }
        }
    }

    /// Element indices also locate runs when the source bit width is zero.
    fn arr_first_element(&self, payload: &[u8], c: usize, i: usize) -> usize {
        let RegionDir::Arr {
            counts,
            starts,
            elements,
            ..
        } = &self.regions[c]
        else {
            unreachable!("not a packed-array region")
        };
        if i == self.n {
            return *elements as usize;
        }
        let k = i / ARR_INDEX_ROWS;
        starts[k] as usize
            + payload[counts + k * ARR_INDEX_ROWS..counts + i]
                .iter()
                .filter(|&&m| m != 255)
                .map(|&m| m as usize)
                .sum::<usize>()
    }

    /// Present value `(record i, column c)` of a packed-array region, decoded alone straight from
    /// its packed elements: the value its plain span ([`arr_span`](Self::arr_span)) decodes to.
    /// `ty` is the column's type: an array of an integer-class host type wraps each element in a
    /// value of that type (host-types.md §8). A `time` element outside 0..=24:00:00 is corrupt, as
    /// the scalar time value codec rejects it (time.md §5).
    fn arr_value(&self, payload: &[u8], c: usize, i: usize, ty: &ColType) -> Result<Value> {
        let RegionDir::Arr {
            width,
            counts,
            base,
            bits,
            data,
            ..
        } = &self.regions[c]
        else {
            unreachable!("not a packed-array region")
        };
        let m = payload[counts + i] as usize;
        if m == 0 {
            return Ok(Value::Array(ArrayVal::empty()));
        }
        let (w, bits) = (*width, *bits);
        let data = &payload[*data..];
        let mut bit = self.arr_first_element(payload, c, i) * bits;
        let half = 1u64 << (8 * w - 1);
        let ColType::Array(elem) = ty else {
            unreachable!("a packed-array region's column is an array")
        };
        let mut elements = Vec::with_capacity(m);
        for _ in 0..m {
            let u = base.wrapping_add(get_bits(data, bit, bits));
            let n = u.wrapping_sub(half) as i64;
            elements.push(match &**elem {
                ColType::Host(h) => crate::host_type::stored_int_value_of(&h.entry, n)?,
                // An integer's value is the integer itself (layout-classes.md §3).
                ColType::Scalar(_) => Value::Int(n),
                _ => unreachable!("a packed-array element is of an integer class"),
            });
            bit += bits;
        }
        Ok(Value::Array(ArrayVal::one_dim(elements)))
    }

    /// Value `(record i, column c)` of a packed-array region in its plain tagged form (format.md
    /// "Leaf node", kind 4), decoded alone for the caller: nothing for NULL, the empty array, or the
    /// one-dimensional array of its elements.
    fn arr_span(&self, payload: &[u8], c: usize, i: usize) -> Vec<u8> {
        let RegionDir::Arr {
            width,
            counts,
            base,
            bits,
            data,
            ..
        } = &self.regions[c]
        else {
            unreachable!("not a packed-array region")
        };
        let (w, bits) = (*width, *bits);
        match Self::arr_count(payload, *counts, i) {
            None => Vec::new(),
            Some(0) => vec![0x00, 0, 0],
            Some(m) => {
                let mut body = Vec::with_capacity(11 + m * w);
                body.extend_from_slice(&[0x00, 1, 0]);
                body.extend_from_slice(&(m as u32).to_be_bytes());
                body.extend_from_slice(&1u32.to_be_bytes());
                let data = &payload[*data..];
                let mut bit = self.arr_first_element(payload, c, i) * bits;
                for _ in 0..m {
                    let at = body.len();
                    body.resize(at + w, 0);
                    put_be_uint(
                        &mut body[at..],
                        base.wrapping_add(get_bits(data, bit, bits)),
                    );
                    bit += bits;
                }
                body
            }
        }
    }

    /// The stored span of value `(record i, column c)` of a variable-width column: its tagged
    /// codec bytes (empty for NULL).
    fn var_span<'a>(&'a self, payload: &'a [u8], c: usize, i: usize) -> VarSpan<'a> {
        match &self.regions[c] {
            RegionDir::Var { ends, body } => {
                let (lo, hi) = Self::dir_span(payload, *ends, i);
                VarSpan::Page(body + lo, &payload[body + lo..body + hi])
            }
            RegionDir::Dict { ends, body, codes } => {
                let (lo, hi) = Self::dir_span(payload, *ends, payload[codes + i] as usize);
                VarSpan::Page(body + lo, &payload[body + lo..body + hi])
            }
            RegionDir::Arr { .. } => VarSpan::Owned(self.arr_span(payload, c, i)),
            RegionDir::Elided { .. }
            | RegionDir::Fixed { .. }
            | RegionDir::For { .. }
            | RegionDir::Bits { .. } => {
                unreachable!("a fixed-width region has no spans")
            }
        }
    }

    /// The stored span of a variable-width value that may own an overflow chain, for a walk that
    /// looks for chains: `None` for a NULL and for a value of a packed-array region, which is
    /// inline-plain (and which the walk then never rebuilds).
    fn chain_span<'a>(&'a self, payload: &'a [u8], c: usize, i: usize) -> Option<&'a [u8]> {
        if matches!(self.regions[c], RegionDir::Arr { .. }) || self.is_null(payload, c, i) {
            return None;
        }
        match self.var_span(payload, c, i) {
            VarSpan::Page(_, b) => Some(b),
            VarSpan::Owned(_) => None,
        }
    }

    /// The bytes value `(record i, column c)` contributes to `record_size` — nothing for an elided
    /// key column, the slot width (fixed-width, NULL included), or the plain span length (variable;
    /// 0 for NULL). Derivable from the directories alone, with **no value decode**.
    fn value_len(&self, payload: &[u8], c: usize, i: usize) -> usize {
        match &self.regions[c] {
            RegionDir::Elided { .. } => 0,
            RegionDir::Fixed { width, .. } | RegionDir::For { width, .. } => *width,
            RegionDir::Bits { .. } => 1,
            RegionDir::Var { ends, .. } => {
                let (lo, hi) = Self::dir_span(payload, *ends, i);
                hi - lo
            }
            RegionDir::Dict { ends, codes, .. } => {
                let (lo, hi) = Self::dir_span(payload, *ends, payload[codes + i] as usize);
                hi - lo
            }
            // A plain array span: the tag, `ndim` and `flags`, and for a non-empty array its one
            // dimension's length and lower bound, then the elements.
            RegionDir::Arr { width, counts, .. } => match Self::arr_count(payload, *counts, i) {
                None => 0,
                Some(0) => 3,
                Some(m) => 11 + m * width,
            },
        }
    }
}

/// A faulted leaf's **packed** resident form (packed-leaf.md §5): the whole page block plus the PAX
/// validated directory ranges `parse_pax_leaf` already produces, retained instead of discarded. Holds **no** decoded
/// row vector — [`row`](PackedLeaf::row) / [`value`](PackedLeaf::value) reconstruct on demand via the
/// same [`read_value_lazy`] the eager fault ran, over the O(1) column spans PAX writes on disk. The
/// `block` `Arc` is the buffer-pool pin (§7): a reconstructed `Unfetched::Inline` value clones it, so
/// its bytes outlive pool eviction. Resident cost is `≈ page_size` (§9) — the page block, thin
/// per-column descriptors with page offsets, a packed-array region's small row index, and a shared
/// `Arc` to the table's leaf shape. Nothing is rebuilt on use (format.md "Leaf node"): keys under a
/// shared prefix, base-plus-offsets and elided key columns, and packed arrays are read in place.
pub(crate) struct PackedLeaf {
    /// Verified block or detached payload. Shared across every reconstructed inline value.
    block: Arc<Vec<u8>>,
    /// Payload offset in `block`: zero for a detached payload, `PAGE_HEADER` otherwise.
    /// Directories are payload-relative and `Unfetched::Inline` offsets are block-relative.
    payload_off: usize,
    /// Validated page offsets for the PAX directories plus the per-column region descriptors.
    dirs: PaxDirs,
    /// The tree's leaf shape — shared (`Arc`) across all this table's leaves, so a resident leaf
    /// adds no per-leaf column-type copy (§9).
    shape: Arc<LeafShape>,
    /// The database's pager, weakly held (a strong ref would cycle pool → node → paging) — stamped
    /// into each deferred external value so it can self-resolve at the evaluator's column access
    /// (the B4 demand-fault backstop, bplus-reshape.md §5).
    paging: std::sync::Weak<SharedPaging>,
    /// The database's capacities: an external value's pointer carries a tag in an encrypted file.
    cap: Cap,
    /// Record count (`= keys.len()`), for the value-directory index arithmetic.
    n: usize,
    /// Whether every variable-width value is NULL or inline-plain, found on first use
    /// (leaf_lazy.rs `inline_only`).
    inline: OnceLock<bool>,
    /// The heap this resident leaf holds, which the buffer pool charges (pager.md §3): its page
    /// buffer and its descriptors. Nothing is built on a read, so it does not grow.
    held: usize,
}

/// Validated fixed-width IEEE slots, indexed by leaf row. NULL is
/// always out of band, including when the bits look like a sentinel.
pub(crate) struct FloatColumn<'a> {
    nulls: &'a [u8],
    values: FloatBytes<'a>,
}

enum FloatBytes<'a> {
    Single(&'a [[u8; 4]]),
    Double(&'a [[u8; 8]]),
}

impl FloatColumn<'_> {
    #[inline]
    pub(crate) fn bits(&self, i: usize) -> Option<i64> {
        if self.nulls[i / 8] & (0x80 >> (i % 8)) != 0 {
            return None;
        }
        Some(self.present_bits(i))
    }

    /// The caller has already intersected the column's presence mask.
    #[inline]
    pub(crate) fn present_bits(&self, i: usize) -> i64 {
        debug_assert_eq!(self.nulls[i / 8] & (0x80 >> (i % 8)), 0);
        match self.values {
            FloatBytes::Single(xs) => i64::from(u32::from_be_bytes(xs[i])),
            FloatBytes::Double(xs) => i64::from_be_bytes(xs[i]),
        }
    }
}

/// Borrowed slots of an integer column in one leaf window.
/// Offsets into this view are relative to the start of the window.
pub(crate) struct IntegerRun<'a> {
    base: i64,
    width: usize,
    bytes: &'a [u8],
    nulls: &'a [u8],
    first_bit: usize,
}

impl<'a> IntegerRun<'a> {
    pub(crate) fn dense(&self) -> Option<(i64, usize, &'a [u8])> {
        self.nulls
            .iter()
            .all(|&b| b == 0)
            .then_some((self.base, self.width, self.bytes))
    }

    /// Widen a whole window with one width dispatch. Narrow slots have
    /// a spare NULL marker. Full-width readers must check the bitmap
    /// when a decoded slot equals the marker.
    pub(crate) fn decode(&self, out: &mut [i64]) {
        let base = self.base;
        match self.width {
            0 => out.fill(base),
            1 => {
                for (v, &x) in out.iter_mut().zip(self.bytes) {
                    *v = base + i64::from(x);
                }
            }
            2 => {
                for (v, b) in out.iter_mut().zip(self.bytes.chunks_exact(2)) {
                    *v = base + i64::from(u16::from_be_bytes([b[0], b[1]]));
                }
            }
            4 => {
                for (v, b) in out.iter_mut().zip(self.bytes.chunks_exact(4)) {
                    *v = base + i64::from(u32::from_be_bytes([b[0], b[1], b[2], b[3]]));
                }
            }
            8 => {
                for (v, b) in out.iter_mut().zip(self.bytes.as_chunks::<8>().0) {
                    *v = i64::from_be_bytes(*b) ^ i64::MIN;
                }
            }
            _ => unreachable!("integer width"),
        }
        for (i, &byte) in self.nulls.iter().enumerate() {
            let mut bits = byte;
            while bits != 0 {
                let j = 8 * i + 7 - bits.trailing_zeros() as usize;
                if let Some(v) = out.get_mut(j.wrapping_sub(self.first_bit)) {
                    *v = i64::MAX;
                }
                bits &= bits - 1;
            }
        }
    }

    #[inline]
    pub(crate) fn get(&self, i: usize) -> Option<i64> {
        let bit = self.first_bit + i;
        if self.nulls[bit / 8] & (0x80 >> (bit % 8)) != 0 {
            return None;
        }
        let offset = match self.width {
            0 => 0,
            1 => u32::from(self.bytes[i]),
            2 => u32::from(u16::from_be_bytes(
                self.bytes[2 * i..2 * i + 2].try_into().unwrap(),
            )),
            4 => u32::from_be_bytes(self.bytes[4 * i..4 * i + 4].try_into().unwrap()),
            _ => unreachable!("narrow integer offset"),
        };
        Some(self.base + i64::from(offset))
    }
}

impl PackedLeaf {
    pub(crate) fn len(&self) -> usize {
        self.n
    }

    /// What this leaf holds on the heap: the node and leaf themselves, the page buffer (its `Vec`
    /// and `Arc` headers and capacity — a buffer shared with a store is still counted, since the pool
    /// holds it), one region descriptor per column, and each packed-array region's row index.
    fn measure_held(&self) -> usize {
        let arc_header = 2 * std::mem::size_of::<usize>();
        let mut held = std::mem::size_of::<crate::pmap::Node>()
            + arc_header
            + std::mem::size_of::<Vec<u8>>()
            + self.block.capacity()
            + self.dirs.regions.capacity() * std::mem::size_of::<RegionDir>();
        for r in &self.dirs.regions {
            if let RegionDir::Arr { starts, .. } = r {
                held += starts.len() * std::mem::size_of::<u32>();
            }
        }
        held
    }

    /// The bytes [`measure_held`](Self::measure_held) found when the leaf was faulted.
    pub(crate) fn held(&self) -> usize {
        self.held
    }

    #[inline]
    fn payload(&self) -> &[u8] {
        &self.block[self.payload_off..]
    }

    /// Key `i`: a view of the retained page block, or — when the page stores a shared prefix — a
    /// key built for the caller. Directory bounds were validated when the leaf faulted, so this
    /// accessor is infallible for a resident Packed leaf.
    pub(crate) fn key(&self, i: usize) -> Cow<'_, [u8]> {
        self.dirs.key(self.payload(), i)
    }

    /// Key `i` as a span: of the page, or — under a shared prefix — built into `buf`.
    pub(crate) fn key_into<'a>(&'a self, i: usize, buf: &'a mut Vec<u8>) -> &'a [u8] {
        self.dirs.key_into(self.payload(), i, buf)
    }

    /// Borrow the two contiguous parts of a key without joining them.
    #[inline]
    pub(crate) fn key_parts(&self, i: usize) -> (&[u8], &[u8]) {
        let payload = self.payload();
        (self.dirs.prefix(payload), self.dirs.suffix(payload, i))
    }

    /// Borrow the fixed-width storage key from the tail of an index
    /// entry when even its first byte is outside the shared prefix.
    pub(crate) fn index_suffix(&self, i: usize, width: usize, minimum: usize) -> Option<&[u8]> {
        let tail = self.dirs.suffix(self.payload(), i);
        if width == 0 || tail.len() + self.dirs.prefix_len < minimum {
            return None;
        }
        tail.get(tail.len().checked_sub(width)?..)
    }

    /// `key(i).cmp(probe)` without building key `i`.
    pub(crate) fn cmp_key(&self, i: usize, probe: &[u8]) -> std::cmp::Ordering {
        self.dirs.cmp_key(self.payload(), i, probe)
    }

    /// Whether the page stores a shared key prefix (so [`key`](Self::key) builds its result).
    pub(crate) fn has_prefix(&self) -> bool {
        self.dirs.prefix_len != 0
    }

    /// An owned copy of key `i`, without rebuilding the leaf's other keys.
    pub(crate) fn key_owned(&self, i: usize) -> Vec<u8> {
        self.dirs.key_owned(self.payload(), i)
    }

    /// Binary-search the leaf's keys without rebuilding them.
    pub(crate) fn search(&self, key: &[u8]) -> std::result::Result<usize, usize> {
        self.dirs.search(self.payload(), key)
    }

    /// The exact serialized record size, derived only when size-driven mutation/rebalance needs it.
    pub(crate) fn record_weight(&self, i: usize) -> u32 {
        let payload = self.payload();
        let mut size = self.dirs.key_len_at(payload, i);
        for c in 0..self.shape.col_types.len() {
            size += self.dirs.value_len(payload, c, i);
        }
        size as u32
    }

    /// The leaf's payload size: the content length its page records (format.md "Leaf payload").
    pub(crate) fn payload_len(&self) -> usize {
        self.dirs.end
    }

    /// The same slot as value(), including elided keys and base-plus-offsets.
    // Keep the packed read inside Node::integer_at in the per-value loop.
    #[inline(always)]
    pub(crate) fn integer_slot(&self, c: usize, i: usize, ty: ScalarType) -> Option<i64> {
        if self.dirs.is_null(self.payload(), c, i) {
            return None;
        }
        Some(self.present_integer(c, i, ty))
    }

    /// The caller has already intersected the column's presence mask.
    #[inline(always)]
    pub(crate) fn present_integer(&self, c: usize, i: usize, ty: ScalarType) -> i64 {
        debug_assert!(!self.is_null(c, i));
        // Keep the offset decoder's word in a register. Truncate to the
        // declared width before unbiasing and sign extending, as slot does.
        let word = self.dirs.fixed_u64(self.payload(), c, i);
        let shift = 64 - ty.width_bytes() * 8;
        (((word << shift) as i64) ^ i64::MIN) >> shift
    }

    /// The column's storage carrier, including any typmod-dependent change
    /// of width. Keep stored range checks and special inline codecs on
    /// the ordinary value path. The lane reader checks UTF-8 and bool bytes.
    pub(crate) fn lane_carrier(&self, c: usize) -> Option<ScalarType> {
        match &self.shape.col_types[c] {
            ColType::Scalar(s) => Some(*s),
            ColType::Host(h)
                if h.entry.stored_valid.is_none()
                    && h.entry.stored_range.is_none()
                    && h.entry.inline_scalarless().is_none() =>
            {
                Some(h.carrier())
            }
            _ => None,
        }
    }

    /// Float keys are not body-equivalent and floats are never offset
    /// encoded. parse_pax_leaf has checked the extent and bitmap length.
    #[inline]
    pub(crate) fn float_column(&self, c: usize) -> Option<FloatColumn<'_>> {
        let RegionDir::Fixed {
            width,
            bitmap,
            body,
        } = self.dirs.regions[c]
        else {
            return None;
        };
        let ty = self.lane_carrier(c)?;
        let p = self.payload();
        let bytes = &p[body..body + width * self.n];
        let values = match width {
            4 if ty.is_float32() => FloatBytes::Single(bytes.as_chunks::<4>().0),
            8 if ty.is_float64() => FloatBytes::Double(bytes.as_chunks::<8>().0),
            _ => return None,
        };
        Some(FloatColumn {
            nulls: &p[bitmap..body],
            values,
        })
    }

    /// Validated kind-4 count bytes (255 is NULL). Decline when decoding
    /// must also check an element range, e.g. a stored time.
    pub(crate) fn integer_array_counts(&self, c: usize) -> Option<&[u8]> {
        let RegionDir::Arr { counts, .. } = self.dirs.regions[c] else {
            return None;
        };
        let ColType::Array(elem) = &self.shape.col_types[c] else {
            return None;
        };
        if let ColType::Host(h) = elem.as_ref()
            && (h.entry.stored_valid.is_some() || h.entry.stored_range.is_some())
        {
            return None;
        }
        Some(&self.payload()[counts..counts + self.n])
    }

    /// Encoded elements without rebuilding a kind-4 body. NULL stays on
    /// the normal nullness path, which has no traversal charge.
    pub(crate) fn integer_array(
        &self,
        c: usize,
        i: usize,
    ) -> Option<impl ExactSizeIterator<Item = u64> + Clone + '_> {
        let n = self.integer_array_counts(c)?[i];
        let RegionDir::Arr {
            width,
            base,
            bits,
            data,
            ..
        } = self.dirs.regions[c]
        else {
            return None;
        };
        if n == u8::MAX {
            return None;
        }
        // arr_span writes only the low 'width' bytes of base + offset.
        let mask = u64::MAX >> (64 - 8 * width);
        let payload = self.payload();
        let first = self.dirs.arr_first_element(payload, c, i) * bits;
        let offsets = &payload[data..];
        Some(
            (0..n as usize)
                .map(move |j| base.wrapping_add(get_bits(offsets, first + j * bits, bits)) & mask),
        )
    }

    /// Count only bits in the requested span. The first and last byte
    /// may include another batch, another key range, or padding.
    pub(crate) fn fixed_null_count(&self, c: usize, r: std::ops::Range<usize>) -> usize {
        let bitmap = match self.dirs.regions[c] {
            RegionDir::Elided { .. } => return 0,
            RegionDir::Fixed { bitmap, .. }
            | RegionDir::For { bitmap, .. }
            | RegionDir::Bits { bitmap, .. } => bitmap,
            _ => unreachable!("bound fixed column"),
        };
        let bytes = &self.payload()[bitmap..];
        let mut nulls = 0;
        for i in r.start / 8..r.end.div_ceil(8) {
            let left = r.start.saturating_sub(i * 8);
            let right = (i * 8 + 8).saturating_sub(r.end);
            nulls += (bytes[i] & (0xff >> left) & (0xff << right)).count_ones() as usize;
        }
        nulls
    }

    /// Transpose the stored MSB-first bitmap to selection order, aligned
    /// to the first row of this window. The caller masks off any bits
    /// past the window. Variable-width regions have no such bitmap.
    pub(crate) fn fixed_nulls(&self, c: usize, r: std::ops::Range<usize>) -> Option<[u64; 4]> {
        debug_assert!(r.len() <= 256);
        let mut out = [0; 4];
        let bitmap = match self.dirs.regions[c] {
            RegionDir::Elided { .. } => return Some(out),
            RegionDir::Fixed { bitmap, .. }
            | RegionDir::For { bitmap, .. }
            | RegionDir::Bits { bitmap, .. } => bitmap,
            _ => return None,
        };
        let first = r.start / 8;
        let bytes = &self.payload()[bitmap + first..bitmap + r.end.div_ceil(8)];
        let shift = r.start % 8;
        for (word, chunk) in out.iter_mut().zip(bytes.chunks(8)) {
            let mut buf = [0; 8];
            buf[..chunk.len()].copy_from_slice(chunk);
            *word = u64::from_be_bytes(buf).reverse_bits() >> shift;
        }
        if shift != 0 {
            for (word, &carry) in out.iter_mut().zip(bytes.iter().skip(8).step_by(8)) {
                *word |= u64::from(carry.reverse_bits()) << (64 - shift);
            }
        }
        Some(out)
    }

    /// A 16/32-bit integer run as a signed origin and unsigned
    /// offsets. Leave exceptional and key-backed layouts to integer_slot.
    pub(crate) fn integer_run(
        &self,
        c: usize,
        r: std::ops::Range<usize>,
    ) -> Option<IntegerRun<'_>> {
        self.integer_window(c, r, false)
    }

    /// Group keys and operands use the full signed domain. Patch the
    /// validated, sorted exception list once per window, not once per row.
    /// A decoded i64::MAX in an eight-byte column still needs is_null().
    /// Return the encoded bytes for this window, including its exceptions.
    pub(crate) fn decode_group_integers(
        &self,
        c: usize,
        r: std::ops::Range<usize>,
        out: &mut [i64],
    ) -> Option<usize> {
        let run = self.integer_window(c, r.clone(), true)?;
        let mut payload = run.bytes.len();
        debug_assert_eq!(r.len(), out.len());
        run.decode(out);
        if let RegionDir::For {
            width, exc, exc_n, ..
        } = self.dirs.regions[c]
            && exc_n != 0
        {
            let p = self.payload();
            let bodies = exc + 2 * usize::from(exc_n);
            for (k, row) in p[exc..bodies].as_chunks::<2>().0.iter().enumerate() {
                let i = usize::from(u16::from_be_bytes(*row));
                if i >= r.end {
                    break;
                }
                if i >= r.start {
                    payload += 2 + width;
                    let at = bodies + k * width;
                    out[i - r.start] =
                        be_uint(&p[at..at + width]).wrapping_sub(1 << (8 * width - 1)) as i64;
                }
            }
        }
        Some(payload)
    }

    fn integer_window(
        &self,
        c: usize,
        r: std::ops::Range<usize>,
        grouped: bool,
    ) -> Option<IntegerRun<'_>> {
        let (width, bitmap, base, bw, offs) = match self.dirs.regions[c] {
            RegionDir::Fixed {
                width,
                bitmap,
                body,
            } => (width, bitmap, 0, width, body),
            RegionDir::For {
                width,
                bitmap,
                base,
                bw,
                offs,
                exc_n,
                ..
            } if grouped || exc_n == 0 => (width, bitmap, base, bw, offs),
            _ => return None,
        };
        let p = self.payload();
        if !(matches!(width, 2 | 4) || grouped && width == 8) {
            return None;
        }
        let bias = 1u64 << (8 * width - 1);
        // Leave a possible wrapped offset to the slot decoder.
        if bw < width && base > (u64::MAX >> (64 - width * 8)) - ((1u64 << (8 * bw)) - 1) {
            return None;
        }
        Some(IntegerRun {
            base: base.wrapping_sub(bias) as i64,
            width: bw,
            bytes: &p[offs + bw * r.start..offs + bw * r.end],
            nulls: &p[bitmap + r.start / 8..bitmap + r.end.div_ceil(8)],
            first_bit: r.start % 8,
        })
    }

    /// Reconstruct value `(record i, column c)` — the O(1) PAX column span decoded by the **same**
    /// [`read_value_lazy`] the eager fault ran (packed-leaf.md §4). A spillable body becomes an
    /// `Unfetched::Inline` block-slice (zero-copy, pinned by `block`); a fixed-width scalar decodes
    /// eagerly. Byte-identical to the value the eager decode produced — moved from fault-time to
    /// touch-time (§8). A corrupt *touched* inline body surfaces `XX001` here.
    pub(crate) fn value(&self, c: usize, i: usize) -> Result<Value> {
        let payload = self.payload();
        if self.dirs.is_null(payload, c, i) {
            return Ok(Value::Null);
        }
        let ty = &self.shape.col_types[c];
        match fixed_value_width(ty) {
            // A fixed-width slot is the untagged inline body — decoded eagerly (deferring a
            // fixed-width scalar buys nothing, lazy-record.md §6).
            Some(w) => read_inline_body(
                ty,
                self.dirs
                    .slot(payload, c, i, slot_buf(&mut [0u8; 16], &mut Vec::new(), w)),
                &mut 0,
                DecodeMode::Construct,
            ),
            // A variable value's span is its tagged codec bytes — the lazy tag path. A deferred
            // inline body shares the page block; a packed array's plain span, decoded alone, is a
            // small buffer of its own (the degenerate form (a), as for a value read back from a
            // spill run), so an untouched array costs no element values.
            None => match self.dirs.var_span(payload, c, i) {
                VarSpan::Page(at, span) => read_value_lazy(
                    &self.shape.col_types,
                    c,
                    &self.block,
                    self.payload_off + at,
                    span,
                    self.cap,
                    &self.paging,
                ),
                VarSpan::Owned(span) => {
                    let own = Arc::new(span);
                    read_value_lazy(
                        &self.shape.col_types,
                        c,
                        &own,
                        0,
                        &own,
                        self.cap,
                        &self.paging,
                    )
                }
            },
        }
    }

    /// [`value`](Self::value) with a deferred value resolved — for a reader that uses the value
    /// now. An inline-plain variable-width body decodes straight from the page: the same
    /// [`read_inline_body`] a deferred handle runs when it resolves, without building and dropping
    /// the handle, which costs three `Arc` bumps each way (the block, and the column types twice).
    /// Any other stored form (out of line, compressed) takes the deferred route.
    pub(crate) fn value_resolved(&self, c: usize, i: usize) -> Result<Value> {
        let payload = self.payload();
        if self.dirs.is_null(payload, c, i) {
            return Ok(Value::Null);
        }
        let ty = &self.shape.col_types[c];
        if let Some(w) = fixed_value_width(ty) {
            return read_inline_body(
                ty,
                self.dirs
                    .slot(payload, c, i, slot_buf(&mut [0u8; 16], &mut Vec::new(), w)),
                &mut 0,
                DecodeMode::Construct,
            );
        }
        if matches!(self.dirs.regions[c], RegionDir::Arr { .. }) {
            return self.dirs.arr_value(payload, c, i, ty);
        }
        let span = self.dirs.var_span(payload, c, i);
        let span = span.bytes();
        match span.split_first() {
            // The present-inline-plain tag, then the body.
            Some((0x00, body)) if !string_payload(ty) => {
                read_inline_body(ty, body, &mut 0, DecodeMode::Construct)
            }
            // An inline string: the tag, then its content.
            Some((&TAG_INLINE_BARE, body)) if string_payload(ty) => {
                value_from_payload(ty, body.to_vec())
            }
            _ => match self.value(c, i)? {
                Value::Unfetched(u) => resolve_unfetched_self(&u),
                v => Ok(v),
            },
        }
    }

    /// Reconstruct the whole value row `i` (every column). The `row_at` whole-record path.
    pub(crate) fn row(&self, i: usize) -> Result<Vec<Value>> {
        // A fallible iterator loses the exact length of this hot gather.
        let width = self.shape.col_types.len();
        let mut row = Vec::with_capacity(width);
        for c in 0..width {
            row.push(self.value(c, i)?);
        }
        Ok(row)
    }

    /// Row `i` with only the columns `mask` touches read; every other column is NULL — the form the
    /// masked scans hold (the touched set is every column the query reads, cost.md §3). A column
    /// past the mask's end is read.
    pub(crate) fn row_masked(&self, i: usize, mask: &[bool]) -> Result<Vec<Value>> {
        (0..self.shape.col_types.len())
            .map(|c| {
                if mask.get(c).copied().unwrap_or(true) {
                    self.value(c, i)
                } else {
                    Ok(Value::Null)
                }
            })
            .collect()
    }

    /// Whether value `(record i, column c)` is NULL — read from the region bitmap or zero-length span,
    /// with no value decode (packed-leaf.md §11 Track A4).
    pub(crate) fn is_null(&self, c: usize, i: usize) -> bool {
        self.dirs.is_null(self.payload(), c, i)
    }

    /// Equal codes within one dictionary refer to the same stored span.
    /// The codes stay borrowed for the duration of the leaf visit.
    pub(crate) fn dictionary_codes(&self, c: usize) -> Option<&[u8]> {
        let RegionDir::Dict { codes, .. } = self.dirs.regions[c] else {
            return None;
        };
        Some(&self.payload()[codes..codes + self.n])
    }

    /// The stored bytes of a non-NULL value `(record i, column c)`, borrowed from the leaf: a
    /// variable column's tagged codec bytes (presence tag + inline body or out-of-line pointer), a
    /// fixed-width column's untagged slot. `None` for NULL. A region the page stores in another
    /// kind answers with its plain form, built for the caller where the page does not hold it: the
    /// slot of an elided or base-plus-offsets column, the entry of a dictionary, the plain body of
    /// a packed array.
    pub(crate) fn value_span(&self, c: usize, i: usize) -> Option<Cow<'_, [u8]>> {
        let payload = self.payload();
        if self.dirs.is_null(payload, c, i) {
            return None;
        }
        Some(match fixed_value_width(&self.shape.col_types[c]) {
            Some(w) => match &self.dirs.regions[c] {
                RegionDir::Fixed { width, body, .. } => {
                    Cow::Borrowed(&payload[body + i * width..body + (i + 1) * width])
                }
                // A bit's one-byte slot is one of two constants: nothing is built.
                RegionDir::Bits { bits, .. } => {
                    Cow::Borrowed(match PaxDirs::bit(payload, *bits, i) {
                        0 => &[0u8][..],
                        _ => &[1u8][..],
                    })
                }
                _ => Cow::Owned(
                    self.dirs
                        .slot(payload, c, i, slot_buf(&mut [0; 16], &mut Vec::new(), w))
                        .to_vec(),
                ),
            },
            None => match self.dirs.var_span(payload, c, i) {
                VarSpan::Page(_, b) => Cow::Borrowed(b),
                VarSpan::Owned(b) => Cow::Owned(b),
            },
        })
    }

    /// The stored span of a variable-width value for a walk that only looks for overflow chains:
    /// `None` when the value cannot own one ([`PaxDirs::chain_span`]).
    pub(crate) fn chain_span(&self, c: usize, i: usize) -> Option<&[u8]> {
        self.dirs.chain_span(self.payload(), c, i)
    }

    // Fold the span into each reader. Metadata-only scans must not build
    // a StringSpan or move a page tag just to consume the length.
    #[inline(always)]
    fn string_span(&self, c: usize, i: usize) -> Result<Option<StringSpan<'_>>> {
        let VarSpan::Page(_, span) = self.dirs.var_span(self.payload(), c, i) else {
            unreachable!("string column in a packed array region")
        };
        let mut pos = 1;
        let body = match span.first() {
            None | Some(0x01) => return Ok(None),
            Some(&TAG_INLINE_BARE) => StringSpan::Inline(&span[1..], None),
            Some(&TAG_INLINE_COMP) => {
                let raw = read_u32(span, &mut pos)? as usize;
                let len = read_u16(span, &mut pos)?;
                StringSpan::Inline(take(span, &mut pos, len as usize)?, Some(raw))
            }
            Some(&TAG_EXTERNAL | &TAG_EXTERNAL_COMP) => {
                let page = read_u32(span, &mut pos)?;
                let stored = read_u32(span, &mut pos)? as usize;
                let raw = if span[0] == TAG_EXTERNAL_COMP {
                    Some(read_u32(span, &mut pos)? as usize)
                } else {
                    None
                };
                let first = read_pointer_tag(span, &mut pos, page, self.cap)?;
                StringSpan::External(first, stored, raw)
            }
            Some(0x00) => {
                return Err(corrupt(
                    "length-prefixed inline form on a string column of a leaf",
                ));
            }
            _ => return Err(corrupt("invalid value presence tag")),
        };
        Ok(Some(body))
    }

    /// A bound byte/bit length reads only a string's framing. A reduction
    /// over this column alone can collect its scan units in the same pass.
    #[inline(always)]
    pub(crate) fn string_octets(
        &self,
        c: usize,
        i: usize,
        units: Option<&mut ScanUnits>,
    ) -> Result<Option<i64>> {
        let (stored, raw, external) = match self.string_span(c, i)? {
            None => return Ok(None),
            Some(StringSpan::Inline(bytes, raw)) => (bytes.len(), raw, false),
            Some(StringSpan::External(_, len, raw)) => (len, raw, true),
        };
        if let Some(u) = units {
            if external {
                u.pages += stored.div_ceil(self.cap.chain());
            }
            if let Some(raw) = raw {
                u.decompress += raw.div_ceil(self.cap.c);
            }
        }
        Ok(Some(raw.unwrap_or(stored) as i64))
    }

    pub(crate) fn text_lengths(&self, c: usize, i: usize) -> Result<Option<TextLengths>> {
        match self.string_span(c, i)? {
            None => Ok(None),
            Some(StringSpan::Inline(bytes, raw)) => TextLengths::from_payload(bytes, raw).map(Some),
            Some(StringSpan::External(first, len, raw)) => {
                let paging = self
                    .paging
                    .upgrade()
                    .expect("a packed leaf outlives its scan");
                paging
                    .read_overflow(first, len, |bytes| TextLengths::from_payload(&bytes, raw))
                    .map(Some)
            }
        }
    }

    /// [`row`](Self::row) into a caller-owned buffer, reusing its allocation. On error `out` holds a
    /// partial row the caller must discard.
    pub(crate) fn row_into(&self, i: usize, out: &mut Vec<Value>) -> Result<()> {
        out.clear();
        for c in 0..self.shape.col_types.len() {
            out.push(self.value(c, i)?);
        }
        Ok(())
    }

    /// The leaf shape this leaf was decoded (and its directories validated) against.
    pub(crate) fn shape(&self) -> &Arc<LeafShape> {
        &self.shape
    }

    /// The shared page block — the buffer-pool pin (§7). Exposed for the fault-path invariant tests.
    #[cfg(test)]
    pub(crate) fn block(&self) -> &Arc<Vec<u8>> {
        &self.block
    }
}

/// Parse a PAX leaf payload's directories (spec/fileformat/format.md "Leaf node", v52). Column
/// regions are validated contiguous, in order, and within the payload; a malformed directory, a
/// reserved flag or region kind, a kind on a column it does not apply to, a dictionary code out of
/// range, or a region whose extent disagrees with its kind is `data_corrupted`. The page body is
/// zero-padded to the page size, so the authoritative content end is `colStart[K]`, not
/// `payload.len()`. Nothing is rebuilt here: keys, elided columns, base-plus-offsets slots and
/// packed arrays are read (or rebuilt) on first use, over extents this parse has checked.
fn parse_pax_leaf(payload: &[u8], n: usize, shape: &LeafShape) -> Result<PaxDirs> {
    let col_types: &[ColType] = &shape.col_types;
    let k = col_types.len();
    let mut pos = 0usize;
    let flags = read_u8(payload, &mut pos)?;
    if flags & !(LEAF_FLAG_FIXED_KEY | LEAF_FLAG_PREFIX) != 0 {
        return Err(corrupt("PAX leaf flags has a reserved bit set"));
    }
    let mut key_len = 0usize;
    if flags & LEAF_FLAG_FIXED_KEY != 0 {
        key_len = read_u16(payload, &mut pos)? as usize;
        if key_len == 0 {
            return Err(corrupt("PAX leaf fixed key length is zero"));
        }
    }
    let (mut prefix, mut prefix_len) = (0usize, 0usize);
    if flags & LEAF_FLAG_PREFIX != 0 {
        prefix_len = read_u16(payload, &mut pos)? as usize;
        if prefix_len == 0
            || pos + prefix_len > payload.len()
            || (key_len > 0 && prefix_len >= key_len)
        {
            return Err(corrupt("PAX leaf key prefix length is invalid"));
        }
        prefix = pos;
        pos += prefix_len;
    }
    // The shortest key must hold every elided column's bytes.
    let key_need = shape.key_need;
    let key_dir = pos;
    let blob_len = if key_len > 0 {
        if key_len < key_need {
            return Err(corrupt("PAX leaf key too short for its key column"));
        }
        n.checked_mul(key_len - prefix_len)
            .ok_or_else(|| corrupt("PAX leaf key blob overruns page"))?
    } else {
        let mut prev = 0usize;
        for _ in 0..n {
            let e = read_u16(payload, &mut pos)? as usize;
            if e < prev {
                return Err(corrupt("PAX leaf key directory not ascending"));
            }
            if prefix_len + e - prev < key_need {
                return Err(corrupt("PAX leaf key too short for its key column"));
            }
            prev = e;
        }
        prev
    };
    let key_blob = pos;
    pos = key_blob
        .checked_add(blob_len)
        .filter(|&p| p <= payload.len())
        .ok_or_else(|| corrupt("PAX leaf key blob overruns page"))?;
    let col_dir = pos;
    let col_regions = col_dir + (k + 1) * 2;
    let mut col_pos = col_dir;
    let mut start = read_u16(payload, &mut col_pos)? as usize;
    if start != col_regions {
        return Err(corrupt("PAX leaf column directory start mismatch"));
    }
    let mut regions = Vec::with_capacity(k);
    for (c, ty) in col_types.iter().enumerate() {
        let end = read_u16(payload, &mut col_pos)? as usize;
        if start > end || end > payload.len() {
            return Err(corrupt("PAX leaf column region out of range"));
        }
        let fixed = shape.widths[c];
        if let (Some(at), Some(width)) = (shape.key_at[c], fixed) {
            if start != end {
                return Err(corrupt("PAX leaf key column has a stored region"));
            }
            regions.push(RegionDir::Elided { width, at });
            continue;
        }
        let mut p = start;
        let kind = read_u8(payload, &mut p)?;
        // A directory of `count` ascending end offsets at `p`: its last entry.
        let read_dir = |p: &mut usize, count: usize, what: &str| -> Result<usize> {
            let mut prev = 0usize;
            let dir = take(payload, p, count.saturating_mul(2))?;
            for pair in dir.chunks_exact(2) {
                let e = u16::from_be_bytes([pair[0], pair[1]]) as usize;
                if e < prev {
                    return Err(corrupt(what));
                }
                prev = e;
            }
            Ok(prev)
        };
        match (kind, fixed) {
            (0, Some(width)) => {
                let bitmap = p;
                let body = bitmap + n.div_ceil(8);
                if body + n * width != end {
                    return Err(corrupt("PAX leaf fixed region extent mismatch"));
                }
                regions.push(RegionDir::Fixed {
                    width,
                    bitmap,
                    body,
                });
            }
            (0, None) => {
                let ends = p;
                let last = read_dir(&mut p, n, "PAX leaf value directory not ascending")?;
                if p + last != end {
                    return Err(corrupt("PAX leaf variable region extent mismatch"));
                }
                regions.push(RegionDir::Var { ends, body: p });
            }
            (REGION_FOR, Some(width)) if shape.can_offset[c] => {
                let bitmap = p;
                p += n.div_ceil(8);
                if p + width + 1 > end {
                    return Err(corrupt("PAX leaf narrow region overruns its extent"));
                }
                let base = be_uint(&payload[p..p + width]);
                let bw = payload[p + width] as usize;
                p += width + 1;
                if !matches!(bw, 0 | 1 | 2 | 4) || bw >= width || p + n * bw != end {
                    return Err(corrupt("PAX leaf narrow region extent mismatch"));
                }
                regions.push(RegionDir::For {
                    width,
                    bitmap,
                    base,
                    bw,
                    offs: p,
                    exc: p,
                    exc_n: 0,
                    exc_shift: exc_bucket_shift(n),
                    exc_mask: 0,
                });
            }
            (REGION_PFOR, Some(width)) if shape.can_offset[c] => {
                // Base plus offsets with exceptions: the bitmap, the base, the offset width, the
                // exception count, the exceptions' rows and bodies, then N offsets (the
                // exceptions' zero). Nothing is rebuilt but the bucket mask.
                let bad = || corrupt("PAX leaf narrow region with exceptions is malformed");
                let bitmap = p;
                p += n.div_ceil(8);
                if p + width + 2 > end {
                    return Err(bad());
                }
                let base = be_uint(&payload[p..p + width]);
                let bw = payload[p + width] as usize;
                let e = payload[p + width + 1] as usize;
                p += width + 2;
                if !matches!(bw, 0 | 1 | 2 | 4)
                    || bw >= width
                    || !(1..=PFOR_MAX_K).contains(&e)
                    || p + e * (width + 2) + n * bw != end
                {
                    return Err(bad());
                }
                let (rows, offs) = (p, p + e * (width + 2));
                let shift = exc_bucket_shift(n);
                let mut mask = 0u64;
                let mut prev = None;
                for k in 0..e {
                    let i = u16::from_be_bytes([payload[rows + 2 * k], payload[rows + 2 * k + 1]])
                        as usize;
                    if prev.is_some_and(|q| i <= q)
                        || i >= n
                        || payload[bitmap + i / 8] & (0x80 >> (i % 8)) != 0
                        || payload[offs + i * bw..offs + (i + 1) * bw]
                            .iter()
                            .any(|&b| b != 0)
                    {
                        return Err(bad());
                    }
                    prev = Some(i);
                    mask |= 1 << (i >> shift);
                }
                regions.push(RegionDir::For {
                    width,
                    bitmap,
                    base,
                    bw,
                    offs,
                    exc: rows,
                    exc_n: e as u8,
                    exc_shift: shift,
                    exc_mask: mask,
                });
            }
            (REGION_BITS, Some(1)) if bit_eligible(ty) => {
                // A `bool` column as bits: two bitmaps exactly, no NULL with its value bit set,
                // and the value bitmap's padding bits past record N−1 clear (the null bitmap's
                // padding is not read, as in kind 0 — format.md *Leaf node*).
                let nb = n.div_ceil(8);
                if p + 2 * nb != end {
                    return Err(corrupt("PAX leaf bit region extent mismatch"));
                }
                let (bitmap, bits) = (p, p + nb);
                if (0..nb).any(|j| payload[bits + j] & payload[bitmap + j] != 0) {
                    return Err(corrupt("PAX leaf bit region sets a NULL's value bit"));
                }
                if !n.is_multiple_of(8) && payload[bits + nb - 1] & (0xFF >> (n % 8)) != 0 {
                    return Err(corrupt("PAX leaf bit region sets a padding bit"));
                }
                regions.push(RegionDir::Bits { bitmap, bits });
            }
            (REGION_DICT, None) if string_payload(ty) => {
                let d = read_u16(payload, &mut p)? as usize;
                let ends = p;
                let last = read_dir(&mut p, d, "PAX leaf dictionary directory not ascending")?;
                let codes = p + last;
                if d == 0 || d > 256 || codes + n != end {
                    return Err(corrupt("PAX leaf dictionary region extent mismatch"));
                }
                if payload[codes..end].iter().any(|&code| code as usize >= d) {
                    return Err(corrupt("PAX leaf dictionary code out of range"));
                }
                regions.push(RegionDir::Dict {
                    ends,
                    body: p,
                    codes,
                });
            }
            (REGION_ARR, None) if arr_elem_width(ty) != 0 => {
                let width = arr_elem_width(ty);
                let bad = || corrupt("PAX leaf packed-array region is malformed");
                if p + n + width + 1 > end {
                    return Err(bad());
                }
                let counts = p;
                let total: usize = payload[counts..counts + n]
                    .iter()
                    .filter(|&&m| m != 255)
                    .map(|&m| m as usize)
                    .sum();
                let base = be_uint(&payload[p + n..p + n + width]);
                let bits = payload[p + n + width] as usize;
                let data = p + n + width + 1;
                if bits > 8 * width || data + (total * bits).div_ceil(8) != end {
                    return Err(bad());
                }
                let mut starts = Vec::with_capacity(n.div_ceil(ARR_INDEX_ROWS));
                let mut seen = 0u32;
                for (j, &m) in payload[counts..counts + n].iter().enumerate() {
                    if j % ARR_INDEX_ROWS == 0 {
                        starts.push(seen);
                    }
                    if m != 255 {
                        seen += m as u32;
                    }
                }
                regions.push(RegionDir::Arr {
                    width,
                    counts,
                    base,
                    bits,
                    data,
                    starts: starts.into_boxed_slice(),
                    elements: seen,
                });
            }
            // Kinds 3 and 5 are reserved; any other kind, or a kind on a column it does not apply
            // to, is corrupt.
            _ => return Err(corrupt("PAX leaf region kind is invalid for its column")),
        }
        start = end;
    }
    Ok(PaxDirs {
        n,
        key_len,
        prefix,
        prefix_len,
        key_dir,
        key_blob,
        col_dir,
        end: start,
        regions,
    })
}

/// Whether a leaf decoded for columns `a` serves a tree of columns `b`: the same column count, and
/// each column the same value codec. The same fixed width or variable class keeps every region and
/// slot access in bounds; the same codec also keeps a value of one type from reaching code that
/// expects another (the comparator, the commit-time encoder). Composite names are not compared, so
/// a renamed type still matches.
pub(crate) fn same_leaf_shape(a: &Arc<LeafShape>, b: &Arc<LeafShape>) -> bool {
    // The key facts decide the page layout too: the key directory and the elided columns.
    Arc::ptr_eq(a, b)
        || (a.key_len == b.key_len
            && a.key_at == b.key_at
            && same_leaf_codecs(&a.col_types, &b.col_types))
}

fn same_leaf_codecs(a: &Arc<Vec<ColType>>, b: &Arc<Vec<ColType>>) -> bool {
    fn same_codec(x: &ColType, y: &ColType) -> bool {
        match (x, y) {
            (ColType::Scalar(s), ColType::Scalar(t)) => s == t,
            // The slot's width and the scale it is read at are both part of the codec.
            (ColType::FixedDecimal { .. }, ColType::FixedDecimal { .. }) => x == y,
            (ColType::Array(e), ColType::Array(f)) | (ColType::Range(e), ColType::Range(f)) => {
                same_codec(e, f)
            }
            (ColType::Composite { fields: f, .. }, ColType::Composite { fields: g, .. }) => {
                f.len() == g.len() && f.iter().zip(g).all(|(p, q)| same_codec(&p.ty, &q.ty))
            }
            // One enum type before and after `ADD VALUE`: a leaf written before holds only labels
            // both tables have, and an enum value's bytes are its sort key either way.
            (ColType::Enum(a), ColType::Enum(b)) => a.name == b.name,
            (ColType::Host(a), ColType::Host(b)) => a == b,
            _ => false,
        }
    }
    Arc::ptr_eq(a, b)
        || (a.len() == b.len() && a.iter().zip(b.iter()).all(|(x, y)| same_codec(x, y)))
}

/// A page may be retained directly, or borrowed only until the next read-ahead.
pub(crate) enum LeafBlock<'a> {
    Shared(Arc<Vec<u8>>),
    Window(&'a [u8]),
}

/// Decode a single **leaf** page block into a resident node, for the demand-paging fault path
/// (spec/design/pager.md §4; paging.rs `fault_leaf`). `block` is one page; `page` is its page id,
/// stamped on the node so a later incremental commit keeps it clean. Decoding is **lazy**
/// (large-values.md §14): an external/compressed value becomes an [`Unfetched`] reference — no
/// chain read, no decompression — resolved later only for the columns a query touches. Each
/// weight is the bytes the record occupies on the page (exactly the writer's `record_size`).
pub(crate) fn decode_leaf_node(
    block: LeafBlock<'_>,
    page: PageRef,
    shape: Arc<LeafShape>,
    paging: std::sync::Weak<SharedPaging>,
    cap: Cap,
) -> Result<Node> {
    let parsed = parse_page(match &block {
        LeafBlock::Shared(bytes) => bytes,
        LeafBlock::Window(bytes) => bytes,
    })?;
    if parsed.page_type != PAGE_LEAF {
        return Err(corrupt("demand-paged a non-leaf page"));
    }
    let n = parsed.item_count as usize;
    // Packed form (packed-leaf.md §5): retain the page block + the PAX directories, decode **no**
    // values. `parse_pax_leaf` validates + parses the directories in one pass with no value decode,
    // so a malformed *directory* still surfaces `data_corrupted` here; a malformed value *body*
    // surfaces `XX001` only when the column is touched (§8). Keys and weights are derivable from the
    // directories alone (§3) — the weight is `key_len + Σ_c value_len(c, i)` (the v24 record_size),
    // exactly what the writer split on — so the resident leaf is `≈ page_size` (§9), never an
    // inflated row vector.
    let dirs = parse_pax_leaf(parsed.payload, n, &shape)?;
    let (block, payload_off) = match block {
        // Copy only validated payload. Sharing a read-ahead run would
        // keep many pages alive for the lifetime of one deferred value.
        LeafBlock::Window(bytes) => (
            Arc::new(bytes[PAGE_HEADER..PAGE_HEADER + dirs.end].to_vec()),
            0,
        ),
        LeafBlock::Shared(mut shared) => {
            // Retain dense blocks. Shrink sparse private reads only.
            let used = PAGE_HEADER + dirs.end;
            if let Some(block) = Arc::get_mut(&mut shared) {
                block.truncate(used);
                if used <= block.capacity() * 7 / 8 {
                    block.shrink_to_fit();
                }
            }
            (shared, PAGE_HEADER)
        }
    };
    let mut packed = PackedLeaf {
        block,
        payload_off,
        dirs,
        shape,
        paging,
        cap,
        n,
        inline: OnceLock::new(),
        held: 0,
    };
    packed.held = packed.measure_held();
    Ok(Node::leaf_loaded_packed(packed, page))
}

/// Serialize a composite-type catalog entry's BODY (after its `entry_kind = 1` byte): name, field
/// count, then per field — name, its type reference (a nested composite's (14) or enum's (21) name,
/// an array's (15) or range's (17) element reference, a domain's (22) name, a scalar's (26)
/// directory index and typmod), then flags (bit0 `not_null`) (spec/fileformat/format.md
/// *Composite-type entry*).
fn composite_type_entry_bytes(ct: &CompositeType, w: DirWriter<'_>) -> Vec<u8> {
    let mut out = Vec::new();
    let name = ct.name.as_bytes();
    out.extend_from_slice(&(name.len() as u16).to_be_bytes());
    out.extend_from_slice(name);
    out.extend_from_slice(&(ct.fields.len() as u16).to_be_bytes());
    for f in &ct.fields {
        let fname = f.name.as_bytes();
        out.extend_from_slice(&(fname.len() as u16).to_be_bytes());
        out.extend_from_slice(fname);
        let tm = (f.decimal, f.varchar_len, f.temporal);
        if let Some(du) = &f.domain {
            // A domain-typed field (v58): code 22 + name, or an array of a domain (15, 22 + name);
            // the domain carries the typmod.
            if du.element {
                out.push(15);
            }
            push_named_type(&mut out, 22, &du.name);
        } else {
            match &f.ty {
                Type::Composite(r) => push_named_type(&mut out, 14, &r.name),
                // An enum-typed field (v57): type code 21 + the enum's name, like a nested composite.
                Type::Enum(r) => push_named_type(&mut out, 21, &r.name),
                Type::Scalar(_) | Type::Host(_) => w.type_ref(&mut out, &f.ty, tm),
                // An array-typed field (spec/design/array.md §12): code 15, then the same element
                // reference an array column uses (§3), its element typmod included.
                Type::Array(elem) => {
                    out.push(15);
                    push_array_element_type(&mut out, w, elem, tm);
                }
                // A range-typed field (v41): code 17, then the same element reference a range
                // column uses (spec/design/ranges.md §3).
                Type::Range(elem) => {
                    out.push(17);
                    push_range_element_type(&mut out, w, elem);
                }
                Type::Record(_) => {
                    unreachable!("an anonymous record is never stored (composite.md §1)")
                }
            }
        }
        out.push(if f.not_null { 0b1 } else { 0 });
    }
    out
}

/// Decode a composite-type catalog entry's body (inverse of `composite_type_entry_bytes`); the
/// caller has already consumed the `entry_kind` byte. Nested composite fields hold the referenced
/// type's NAME (resolved/validated after the whole catalog is read — the two-pass load).
fn decode_composite_type_entry(
    buf: &[u8],
    pos: &mut usize,
    ld: &mut TypeDirLoad,
) -> Result<CompositeType> {
    let name = read_string(buf, pos)?;
    let field_count = read_u16(buf, pos)? as usize;
    // CREATE TYPE requires a field. A zero-field body is zero bytes, so an array of them would decode
    // any stored element count without consuming input.
    if field_count == 0 {
        return Err(corrupt("composite type has no fields"));
    }
    let mut fields = Vec::with_capacity(field_count);
    for _ in 0..field_count {
        let fname = read_string(buf, pos)?;
        let tc = read_u8(buf, pos)?;
        let mut domain: Option<crate::catalog::DomainUse> = None;
        let mut tm: TypmodParts = (None, None, None);
        let ty = if tc == 22 {
            // A domain-typed field (v58): the loader fills in the erased type (domain.md §7).
            domain = Some(crate::catalog::DomainUse {
                name: read_string(buf, pos)?,
                element: false,
            });
            Type::Scalar(ScalarType::Int32)
        } else if tc == 15 && buf.get(*pos) == Some(&22) {
            let (_, name, _) = read_array_element_decl(buf, pos, ld)?;
            domain = Some(crate::catalog::DomainUse {
                name: name.expect("a code-22 element names a domain"),
                element: true,
            });
            Type::Scalar(ScalarType::Int32)
        } else if tc == 14 {
            Type::Composite(crate::types::CompositeRef {
                name: read_string(buf, pos)?,
            })
        } else if tc == 21 {
            Type::Enum(crate::types::EnumRef {
                name: read_string(buf, pos)?,
            })
        } else if tc == 15 {
            // An array-typed field (spec/design/array.md §12): the element reference and its typmod.
            let (elem, etm) = read_array_element_type(buf, pos, ld)?;
            tm = etm;
            Type::Array(Box::new(elem))
        } else if tc == 17 {
            // A range-typed field (v41): the range element reference.
            Type::Range(Box::new(read_range_element_type(buf, pos, ld)?))
        } else if tc == TYPE_REF_SCALAR {
            let (ty, stm) = ld.read_type(buf, pos)?;
            tm = stm;
            ty
        } else {
            return Err(corrupt("unknown field type code"));
        };
        let flags = read_u8(buf, pos)?;
        if flags & !0b1 != 0 {
            return Err(corrupt("reserved composite field flag set"));
        }
        let (decimal, varchar_len, temporal) = tm;
        fields.push(CompositeField {
            name: fname,
            ty,
            decimal,
            varchar_len,
            temporal,
            not_null: flags & 0b1 != 0,
            domain,
        });
    }
    Ok(CompositeType { name, fields })
}

/// An enum-type entry's body (format.md *Enum-type entry*, v57): `label_count u32`, then per label
/// in sort-key order `label_len u8 ‖ label ‖ sort_key_len u8 ‖ sort key`. The name is the key's.
pub(crate) fn enum_type_entry_body(e: &crate::catalog::EnumType) -> Vec<u8> {
    let mut out = Vec::new();
    out.extend_from_slice(&(e.labels().len() as u32).to_be_bytes());
    for l in e.labels() {
        out.push(l.label.len() as u8);
        out.extend_from_slice(l.label.as_bytes());
        out.push(l.sort_key.len() as u8);
        out.extend_from_slice(&l.sort_key);
    }
    out
}

/// Decode an enum-type entry (the loader's kind-6 stream entry: the name, then the body). Rejects
/// (`XX001`) a label over 63 bytes or not UTF-8, a duplicate label, a malformed sort key, and sort
/// keys not strictly ascending.
fn decode_enum_type_entry(buf: &[u8], pos: &mut usize) -> Result<crate::catalog::EnumType> {
    let name = read_string(buf, pos)?;
    let count = read_u32(buf, pos)? as usize;
    // Each label takes at least 3 bytes, so a count the entry cannot hold is corrupt before any
    // allocation sized by it.
    if count > buf.len().saturating_sub(*pos) / 3 {
        return Err(corrupt("enum label count exceeds the entry"));
    }
    let mut labels: Vec<crate::catalog::EnumLabel> = Vec::with_capacity(count);
    let mut seen: HashSet<String> = HashSet::with_capacity(count);
    for _ in 0..count {
        let n = read_u8(buf, pos)? as usize;
        if n > crate::enum_type::MAX_LABEL_BYTES {
            return Err(corrupt("enum label longer than 63 bytes"));
        }
        let label = String::from_utf8(take(buf, pos, n)?.to_vec())
            .map_err(|_| corrupt("enum label is not valid UTF-8"))?;
        let k = read_u8(buf, pos)? as usize;
        let sort_key = take(buf, pos, k)?.to_vec();
        if !crate::enum_type::valid_sort_key(&sort_key) {
            return Err(corrupt("malformed enum sort key"));
        }
        if labels.last().is_some_and(|p| p.sort_key >= sort_key) {
            return Err(corrupt("enum sort keys are not strictly ascending"));
        }
        if !seen.insert(label.clone()) {
            return Err(corrupt("duplicate enum label"));
        }
        labels.push(crate::catalog::EnumLabel { label, sort_key });
    }
    Ok(crate::catalog::EnumType::from_sorted(name, labels))
}

/// Serialize a view catalog entry's BODY (after its `entry_kind = 5` byte) — format.md *View
/// entry*: the name; the output columns, each its name, a flags byte (bit0 `has_default`, v48), and
/// the default's text when set; the definition (`u32` length); the dependency list (in `(name,
/// kind)` byte order, each table's columns in name byte order); the check option; and the view
/// flags byte (v48: bit0 `security_barrier`, bit1 `security_invoker`).
pub(crate) fn view_entry_bytes(v: &crate::catalog::ViewDef) -> Vec<u8> {
    let mut out = Vec::new();
    let put_str = |out: &mut Vec<u8>, s: &str| {
        out.extend_from_slice(&(s.len() as u16).to_be_bytes());
        out.extend_from_slice(s.as_bytes());
    };
    put_str(&mut out, &v.name);
    out.extend_from_slice(&(v.columns.len() as u16).to_be_bytes());
    for (i, c) in v.columns.iter().enumerate() {
        put_str(&mut out, c);
        match v.defaults.get(i).and_then(Option::as_ref) {
            Some(d) => {
                out.push(1);
                out.extend_from_slice(&(d.expr_text.len() as u32).to_be_bytes());
                out.extend_from_slice(d.expr_text.as_bytes());
            }
            None => out.push(0),
        }
    }
    out.extend_from_slice(&(v.definition.len() as u32).to_be_bytes());
    out.extend_from_slice(v.definition.as_bytes());
    out.extend_from_slice(&(v.deps.len() as u16).to_be_bytes());
    for d in &v.deps {
        out.push(view_dep_kind_code(d.kind));
        put_str(&mut out, &d.name);
        out.extend_from_slice(&(d.columns.len() as u16).to_be_bytes());
        for c in &d.columns {
            put_str(&mut out, c);
        }
    }
    out.push(match v.check_option {
        None => 0,
        Some(crate::ast::CheckOption::Local) => 1,
        Some(crate::ast::CheckOption::Cascaded) => 2,
    });
    out.push(
        u8::from(v.security_barrier)
            | (u8::from(v.security_invoker) << 1)
            | (u8::from(v.materialized) << 2)
            | (u8::from(v.populated) << 3),
    );
    out
}

/// A view dependency's `dep_kind` byte (format.md *View entry*).
pub(crate) fn view_dep_kind_code(kind: crate::catalog::ViewDepKind) -> u8 {
    use crate::catalog::ViewDepKind;
    match kind {
        ViewDepKind::Table => 0,
        ViewDepKind::View => 1,
        ViewDepKind::Sequence => 2,
        ViewDepKind::Type => 3,
    }
}

/// Decode a view catalog entry's body (inverse of `view_entry_bytes`); the caller has consumed the
/// `entry_kind` byte. The definition and each column default are parsed (kept unparsed if they do
/// not parse) but never planned (views.md §3).
fn decode_view_entry(buf: &[u8], pos: &mut usize) -> Result<crate::catalog::ViewDef> {
    use crate::catalog::{ViewDep, ViewDepKind};
    let name = read_string(buf, pos)?;
    let col_count = read_u16(buf, pos)?;
    let mut columns = Vec::with_capacity(col_count as usize);
    let mut defaults = Vec::with_capacity(col_count as usize);
    for _ in 0..col_count {
        columns.push(read_string(buf, pos)?);
        let default = match read_u8(buf, pos)? {
            0 => None,
            1 => {
                let expr_text = read_long_string(buf, pos, "view column default")?;
                let (expr, unparsed) = parse_stored_expression(&expr_text);
                Some(crate::catalog::DefaultExpr {
                    expr_text,
                    expr,
                    unparsed,
                    host_deps: Vec::new(),
                })
            }
            _ => return Err(corrupt("unknown view column flags")),
        };
        defaults.push(default);
    }
    let definition = read_long_string(buf, pos, "view definition")?;
    let dep_count = read_u16(buf, pos)?;
    let mut deps = Vec::with_capacity(dep_count as usize);
    for _ in 0..dep_count {
        let kind = match read_u8(buf, pos)? {
            0 => ViewDepKind::Table,
            1 => ViewDepKind::View,
            2 => ViewDepKind::Sequence,
            3 => ViewDepKind::Type,
            _ => return Err(corrupt("unknown view dependency kind")),
        };
        let dep_name = read_string(buf, pos)?;
        let n = read_u16(buf, pos)?;
        if kind != ViewDepKind::Table && n != 0 {
            return Err(corrupt("a non-table view dependency lists columns"));
        }
        let mut cols = Vec::with_capacity(n as usize);
        for _ in 0..n {
            cols.push(read_string(buf, pos)?);
        }
        deps.push(ViewDep {
            kind,
            name: dep_name,
            columns: cols,
        });
    }
    let check_option = match read_u8(buf, pos)? {
        0 => None,
        1 => Some(crate::ast::CheckOption::Local),
        2 => Some(crate::ast::CheckOption::Cascaded),
        _ => return Err(corrupt("unknown view check option")),
    };
    let flags = read_u8(buf, pos)?;
    if flags & !0b1111 != 0 {
        return Err(corrupt("unknown view flags"));
    }
    // A materialized view (v63, materialized-views.md §5): `populated` only with `materialized`,
    // and no view option, check option, or column default.
    let materialized = flags & 4 != 0;
    if flags & 8 != 0 && !materialized {
        return Err(corrupt("a populated view that is not materialized"));
    }
    if materialized
        && (flags & 3 != 0 || check_option.is_some() || defaults.iter().any(Option::is_some))
    {
        return Err(corrupt("a materialized view with a view option or default"));
    }
    // A definition this binary cannot parse — typically newer syntax — is kept, unparsed, rather than
    // failing the load (spec/design/unparsable-definitions.md): every use of the view is XX003.
    let (body, depth) = match crate::parser::parse_view_definition(&definition) {
        Ok((body, depth)) => (Some(Arc::new(body)), depth),
        Err(_) => (None, 0),
    };
    Ok(crate::catalog::ViewDef {
        name,
        columns,
        definition,
        deps,
        body,
        depth,
        check_option,
        defaults,
        security_barrier: flags & 1 != 0,
        security_invoker: flags & 2 != 0,
        materialized,
        populated: flags & 8 != 0,
    })
}

/// The table half of a materialized view (format.md *A materialized view*, v63): it exists, its
/// columns match the view's output names, it carries no constraint, key, or column flag other than
/// a collation, and an unpopulated view's table holds no row. Any violation is XX001.
fn check_matview_table(snap: &Snapshot, v: &crate::catalog::ViewDef) -> Result<()> {
    let table = snap
        .table(&v.name)
        .ok_or_else(|| corrupt("a materialized view has no table"))?;
    if table.columns.len() != v.columns.len()
        || table
            .columns
            .iter()
            .zip(&v.columns)
            .any(|(c, n)| &c.name != n)
    {
        return Err(corrupt(
            "a materialized view's columns differ from its table's",
        ));
    }
    let flagged = table.columns.iter().any(|c| {
        c.primary_key
            || c.not_null
            || c.default.is_some()
            || c.identity.is_some()
            || c.generated.is_some()
            || c.generated_virtual
            || c.domain.is_some()
    });
    if flagged
        || !table.pk.is_empty()
        || !table.checks.is_empty()
        || !table.foreign_keys.is_empty()
        || !table.exclusions.is_empty()
    {
        return Err(corrupt("a materialized view's table has a constraint"));
    }
    if !v.populated && snap.store(&v.name).count().is_some_and(|n| n != 0) {
        return Err(corrupt("an unpopulated materialized view holds rows"));
    }
    Ok(())
}

/// A `u32`-length-prefixed UTF-8 string (a view definition or column default).
fn read_long_string(buf: &[u8], pos: &mut usize, what: &str) -> Result<String> {
    let len = read_u32(buf, pos)? as usize;
    let end = pos
        .checked_add(len)
        .filter(|&e| e <= buf.len())
        .ok_or_else(|| corrupt(&format!("truncated {what}")))?;
    let text = std::str::from_utf8(&buf[*pos..end])
        .map_err(|_| corrupt(&format!("{what} is not UTF-8")))?
        .to_string();
    *pos = end;
    Ok(text)
}

/// Validate the loaded views against the catalog and register them (format.md *View entry*): each
/// dependency names an existing table / view / sequence / composite type of its kind, each listed
/// column exists in its table, the dependencies are in `(name, kind)` order without repeats, the
/// view-dependency graph is acyclic, and output names are non-empty and unique. Any violation is
/// XX001.
fn install_views(snap: &mut Snapshot, views: Vec<crate::catalog::ViewDef>) -> Result<()> {
    use crate::catalog::ViewDepKind;
    let names: HashSet<String> = views.iter().map(|v| v.name.clone()).collect();
    if names.len() != views.len() {
        return Err(corrupt("duplicate view name"));
    }
    for v in &views {
        if v.columns.is_empty() {
            return Err(corrupt("a view has no column"));
        }
        for (i, c) in v.columns.iter().enumerate() {
            if c.is_empty() || v.columns[..i].contains(c) {
                return Err(corrupt("empty or duplicate view column name"));
            }
        }
        if (snap.table(&v.name).is_some() && !v.materialized) || snap.sequence(&v.name).is_some() {
            return Err(corrupt("a view name collides with another relation"));
        }
        if v.materialized {
            check_matview_table(snap, v)?;
        }
        for (i, d) in v.deps.iter().enumerate() {
            if i > 0 {
                let prev = &v.deps[i - 1];
                if (prev.name.as_bytes(), view_dep_kind_code(prev.kind))
                    >= (d.name.as_bytes(), view_dep_kind_code(d.kind))
                {
                    return Err(corrupt("view dependencies out of order or repeated"));
                }
            }
            match d.kind {
                ViewDepKind::Table => {
                    if views.iter().any(|w| w.materialized && w.name == d.name) {
                        return Err(corrupt(
                            "a view records a table dependency on a materialized view",
                        ));
                    }
                    let table = snap
                        .table(&d.name)
                        .ok_or_else(|| corrupt("a view depends on a missing table"))?;
                    for (k, c) in d.columns.iter().enumerate() {
                        if d.columns[..k].contains(c) {
                            return Err(corrupt("duplicate view dependency column"));
                        }
                        if !table.columns.iter().any(|col| &col.name == c) {
                            return Err(corrupt("a view depends on a missing column"));
                        }
                    }
                }
                ViewDepKind::View => {
                    if !names.contains(&d.name) {
                        return Err(corrupt("a view depends on a missing view"));
                    }
                }
                ViewDepKind::Sequence => {
                    if snap.sequence(&d.name).is_none() {
                        return Err(corrupt("a view depends on a missing sequence"));
                    }
                }
                ViewDepKind::Type => {
                    if !snap.type_name_taken(&d.name) {
                        return Err(corrupt("a view depends on a missing type"));
                    }
                }
            }
        }
    }
    // Acyclicity: repeatedly settle a view whose view dependencies are all settled.
    let mut settled: HashSet<&str> = HashSet::new();
    while settled.len() < views.len() {
        let before = settled.len();
        for v in &views {
            if settled.contains(v.name.as_str()) {
                continue;
            }
            if v.deps
                .iter()
                .filter(|d| d.kind == ViewDepKind::View)
                .all(|d| settled.contains(d.name.as_str()))
            {
                settled.insert(v.name.as_str());
            }
        }
        if settled.len() == before {
            return Err(corrupt("a cycle through view dependencies"));
        }
    }
    for v in views {
        snap.put_view(v);
    }
    Ok(())
}

/// Serialize a sequence catalog entry's BODY (after its `entry_kind = 2` byte): name, then the six
/// fixed i64 fields (big-endian two's-complement, no sign-flip) and a flags byte — spec/fileformat/
/// format.md *Sequence entry*. Fixed-width, every field present (no presence tags).
fn sequence_entry_bytes(s: &SequenceDef) -> Vec<u8> {
    let mut out = Vec::new();
    let name = s.name.as_bytes();
    out.extend_from_slice(&(name.len() as u16).to_be_bytes());
    out.extend_from_slice(name);
    out.extend_from_slice(&s.increment.to_be_bytes());
    out.extend_from_slice(&s.min_value.to_be_bytes());
    out.extend_from_slice(&s.max_value.to_be_bytes());
    out.extend_from_slice(&s.start.to_be_bytes());
    out.extend_from_slice(&s.cache.to_be_bytes());
    out.extend_from_slice(&s.last_value.to_be_bytes());
    let mut flags = 0u8;
    if s.cycle {
        flags |= 0b1;
    }
    if s.is_called {
        flags |= 0b10;
    }
    if s.owned_by.is_some() {
        flags |= 0b100; // bit2 has_owner (v13)
    }
    out.push(flags);
    // The OWNED BY tail (v13): only present when has_owner — owner table name + column ordinal
    // (spec/design/sequences.md §12, format.md *Sequence entry*).
    if let Some(owner) = &s.owned_by {
        let ot = owner.table.as_bytes();
        out.extend_from_slice(&(ot.len() as u16).to_be_bytes());
        out.extend_from_slice(ot);
        out.extend_from_slice(&owner.column.to_be_bytes());
    }
    out
}

/// Decode a sequence catalog entry's body (inverse of `sequence_entry_bytes`); the caller has
/// already consumed the `entry_kind` byte.
fn decode_sequence_entry(buf: &[u8], pos: &mut usize) -> Result<SequenceDef> {
    let name = read_string(buf, pos)?;
    let increment = read_i64(buf, pos)?;
    let min_value = read_i64(buf, pos)?;
    let max_value = read_i64(buf, pos)?;
    let start = read_i64(buf, pos)?;
    let cache = read_i64(buf, pos)?;
    let last_value = read_i64(buf, pos)?;
    let flags = read_u8(buf, pos)?;
    if flags & !0b111 != 0 {
        return Err(corrupt("reserved sequence flag set"));
    }
    // The OWNED BY tail (v13): present iff bit2 (has_owner) is set.
    let owned_by = if flags & 0b100 != 0 {
        let table = read_string(buf, pos)?;
        let column = read_u16(buf, pos)?;
        Some(crate::catalog::SeqOwner { table, column })
    } else {
        None
    };
    Ok(SequenceDef {
        name,
        increment,
        min_value,
        max_value,
        start,
        cache,
        cycle: flags & 0b1 != 0,
        last_value,
        is_called: flags & 0b10 != 0,
        owned_by,
    })
}

/// Serialize a collation-snapshot catalog entry's BODY (after its `entry_kind = 3` byte, v17): a
/// flags byte (bit0 `is_default`, bit1 `reference` — deferred, always 0/baked this slice), then the
/// baked `.coll` artifact (u32 length + LZ4-compressed bytes) — spec/design/collation.md §5,
/// spec/fileformat/format.md *Collation snapshot entry*. The artifact is byte-identical to
/// `db.save_collation`, so a golden doubles as an artifact fixture.
fn collation_entry_bytes(coll: &Collation, is_default: bool) -> Vec<u8> {
    // Reference-only (format_version 18, collation.md §5): metadata ONLY — the `is_default` flag, the
    // name, the `(unicode, cldr)` version pin, and the description. The compiled table is NOT stored;
    // it is vendored into the binary (§2/§9) and resolved by name on open.
    let mut out = Vec::new();
    out.push(if is_default { 0b1u8 } else { 0 });
    push_string(&mut out, &coll.name);
    push_string(&mut out, &coll.unicode_version);
    push_string(&mut out, &coll.cldr_version);
    push_string(&mut out, &coll.description);
    out
}

/// Decode a collation reference entry's body (inverse of `collation_entry_bytes`); the caller has
/// consumed the `entry_kind` byte. Reads the metadata, then resolves the compiled table by name from
/// the environment `env` the file is opened with (§2/§9) — the table is not in the file. Returns
/// the resolved collation and whether it is the per-database default (the `is_default` flag bit).
fn decode_collation_entry(
    buf: &[u8],
    pos: &mut usize,
    env: &crate::environment::Environment,
) -> Result<(Collation, bool)> {
    let flags = read_u8(buf, pos)?;
    if flags & !0b1 != 0 {
        return Err(corrupt("reserved collation flag set"));
    }
    let is_default = flags & 0b1 != 0;
    let name = read_string(buf, pos)?;
    let unicode_version = read_string(buf, pos)?;
    let cldr_version = read_string(buf, pos)?;
    let description = read_string(buf, pos)?;
    // The file records only the version PIN; the table comes from a loaded bundle (the environment the
    // host opens the file with must provide this collation — collation.md §4/§9, environment.md). A name no loaded
    // bundle provides at all is the graded verdict's **legible refusal** (slice 2d, collation.md §12 /
    // compatibility.md §7): the open is refused with XX002 naming the collation + version, rather than
    // degrading the rest of the database (the conservative resolution of compatibility.md §12 open #3 —
    // a *version-skewed* collation, by contrast, opens and is enforced read-only at write time §14).
    let loaded = env.collation(&name).ok_or_else(|| {
        EngineError::new(
            SqlState::CollationVersionMismatch,
            format!(
                "collation \"{name}\" (@ {unicode_version}/{cldr_version}) is not provided by any loaded bundle"
            ),
        )
    })?;
    let coll = Collation {
        name,
        unicode_version,
        cldr_version,
        description,
        singles: loaded.singles.clone(),
        contractions: loaded.contractions.clone(),
    };
    Ok((coll, is_default))
}

/// Check the catalog facts that need resolved types or other entries, which `decode_table_entry`
/// cannot see one entry at a time: primary-key and plain B-tree index columns are keyable, a GIN
/// index covers one column whose type has an operator class, a GiST index's columns have a GiST
/// operator class, a foreign key names a loaded parent's PK or UNIQUE column set with same-typed
/// columns (constraints.md §6.2), and an exclusion constraint names a GiST index of its own table.
/// The engine never writes a file that breaks these, and the executor relies on them, so a
/// violation is `data_corrupted` (storage.md §7). Tables are visited in name order so the reported
/// violation is deterministic.
fn validate_loaded_references(snap: &Snapshot) -> Result<()> {
    fn sorted_unique(v: &[usize]) -> Vec<usize> {
        let mut s = v.to_vec();
        s.sort_unstable();
        s.dedup();
        s
    }
    for t in snap.tables_sorted() {
        let col_types = snap.store(&t.name).col_types();
        for &o in &t.pk {
            if !col_types[o].keyable() {
                return Err(corrupt(&format!(
                    "primary key column of table {} is not keyable",
                    t.name
                )));
            }
        }
        for idx in &t.indexes {
            match idx.kind {
                IndexKind::Btree => {
                    for key in &idx.keys {
                        if let IndexKey::Column(c) = key
                            && !col_types[*c].keyable()
                        {
                            return Err(corrupt(&format!(
                                "index {} column is not keyable",
                                idx.name
                            )));
                        }
                    }
                }
                IndexKind::Gin => {
                    if idx.keys.is_empty() || idx.keys.len() > crate::executor::GIN_MAX_KEY_COLUMNS
                    {
                        return Err(corrupt(&format!(
                            "GIN index {} has {} key columns",
                            idx.name,
                            idx.keys.len()
                        )));
                    }
                    let mut host_cols = 0;
                    for key in &idx.keys {
                        let IndexKey::Column(c) = *key else {
                            return Err(corrupt("a non-btree index cannot have an expression key"));
                        };
                        if let Type::Host(h) = &t.columns[c].ty
                            && !t.columns[c].ty.is_jsonb()
                        {
                            // A host type's own GIN opclass (v88): recorded as an opclass
                            // dependency, which names the column's type; the class must be one an
                            // opclass may key.
                            if !crate::host_type::host_gist_class(h.layout.class()) {
                                return Err(corrupt(&format!(
                                    "GIN index {} column has no operator class",
                                    idx.name
                                )));
                            }
                            if idx
                                .opclass_deps
                                .get(host_cols)
                                .is_none_or(|d| d.ty.host_name() != Some(h.name.as_str()))
                            {
                                return Err(corrupt(&format!(
                                    "GIN index {} host column has no opclass dependency",
                                    idx.name
                                )));
                            }
                            host_cols += 1;
                            continue;
                        }
                        if !crate::executor::term_eligible(&col_types[c]) {
                            return Err(corrupt(&format!(
                                "GIN index {} column has no operator class",
                                idx.name
                            )));
                        }
                    }
                    if host_cols != idx.opclass_deps.len() {
                        return Err(corrupt(&format!(
                            "GIN index {} has an opclass dependency for no column",
                            idx.name
                        )));
                    }
                }
                IndexKind::Gist => {
                    let mut deps = idx.opclass_deps.iter();
                    for key in &idx.keys {
                        let ty = key.gist_type(&t.columns);
                        if let Type::Host(h) = ty
                            && h.layout.gist
                            && deps.next().and_then(|d| d.ty.host_name()) != Some(h.name.as_str())
                        {
                            return Err(corrupt(
                                "GiST key has no matching host opclass dependency",
                            ));
                        }
                        if !ty.is_range()
                            && !crate::executor::is_gist_scalar_type(ty)
                            && !matches!(ty, Type::Host(h) if h.layout.gist)
                        {
                            return Err(corrupt(&format!(
                                "GiST index {} column has no operator class",
                                idx.name
                            )));
                        }
                    }
                    if deps.next().is_some() {
                        return Err(corrupt("GiST opclass dependency has no corresponding key"));
                    }
                }
            }
        }
        for fk in &t.foreign_keys {
            let parent = snap.table(&fk.ref_table).ok_or_else(|| {
                corrupt(&format!(
                    "foreign key {} references a missing table",
                    fk.name
                ))
            })?;
            for (&local, &o) in fk.columns.iter().zip(&fk.ref_columns) {
                if o >= parent.columns.len() {
                    return Err(corrupt("invalid foreign-key referenced column ordinal"));
                }
                if !crate::executor::fk_types_comparable(
                    &t.columns[local].ty,
                    &parent.columns[o].ty,
                ) {
                    return Err(corrupt(&format!(
                        "foreign key {} pairs columns of incomparable types",
                        fk.name
                    )));
                }
            }
            let ref_set = sorted_unique(&fk.ref_columns);
            let matches = (!parent.pk.is_empty() && sorted_unique(&parent.pk) == ref_set)
                || parent.indexes.iter().any(|i| {
                    i.unique
                        && i.column_ordinals()
                            .is_some_and(|c| sorted_unique(&c) == ref_set)
                });
            if !matches {
                return Err(corrupt(&format!(
                    "foreign key {} does not reference a unique key",
                    fk.name
                )));
            }
        }
        // A whole, column-only GiST index records host functions only for its exclusion.
        for idx in &t.indexes {
            if idx.kind != IndexKind::Gist
                || idx.predicate.is_some()
                || idx.host_deps.is_empty()
                || idx.keys.iter().any(|k| matches!(k, IndexKey::Expr(_)))
            {
                continue;
            }
            if !t
                .exclusions
                .iter()
                .any(|ex| ex.index == idx.name && ex.elements.iter().any(|el| el.is_host()))
            {
                return Err(corrupt(
                    "a non-btree index cannot have host-function dependencies",
                ));
            }
        }
        for ex in &t.exclusions {
            // The backing index is a GiST index (gist.md §7) or, for `EXCLUDE USING btree`
            // (v45, §7.2), a NON-unique ordered index whose every operator is `=`.
            let Some(index) = t.indexes.iter().find(|i| {
                i.name == ex.index
                    && (i.kind == IndexKind::Gist || (i.kind == IndexKind::Btree && !i.unique))
            }) else {
                return Err(corrupt(&format!(
                    "exclusion constraint {} has no backing GiST or btree index",
                    ex.name
                )));
            };
            // The probe pairs element i with index column i and builds its query from the
            // operator, so the two lists must agree and each operator must fit its column.
            let element_columns: Vec<usize> = ex.elements.iter().map(|e| e.column).collect();
            let btree = index.kind == IndexKind::Btree;
            let fits = |e: &ExclusionElement| match &e.op {
                ExclusionOp::Overlaps => !btree && t.columns[e.column].ty.is_range(),
                ExclusionOp::Equal => {
                    btree || crate::executor::is_gist_scalar_type(&t.columns[e.column].ty)
                }
                // v87: a host operator needs a column whose type keys its own GiST opclass, over
                // (type, type).
                ExclusionOp::Host { right, .. } => match &t.columns[e.column].ty {
                    Type::Host(h) => {
                        !btree && h.layout.gist && right.host_name() == Some(h.name.as_str())
                    }
                    _ => false,
                },
            };
            if index.column_ordinals() != Some(element_columns) || !ex.elements.iter().all(fits) {
                return Err(corrupt(&format!(
                    "exclusion constraint {} does not match its backing GiST index",
                    ex.name
                )));
            }
        }
    }
    Ok(())
}

/// A container column's expression-default text (v92, flags bit3) or generation-expression text (v55,
/// flags bit3 + bit7), which take one slot: u16 length + UTF-8.
fn push_default_or_generated_text(out: &mut Vec<u8>, col: &Column) {
    if let Some(de) = col.default_expr.as_ref().or(col.generated.as_ref()) {
        let et = de.expr_text.as_bytes();
        out.extend_from_slice(&(et.len() as u16).to_be_bytes());
        out.extend_from_slice(et);
    }
}

/// A generated column's `generated_flags` byte (v84, builtin-registration.md §7 step 7a), after its
/// expression text in every column layout: bit0 `has_host_deps`, then the v31 dependency list; bits
/// 1–7 reserved. Nothing for a column that is not generated.
fn push_generated_flags(out: &mut Vec<u8>, w: DirWriter<'_>, col: &Column) {
    let Some(g) = &col.generated else {
        return;
    };
    if g.host_deps.is_empty() {
        out.push(0);
    } else {
        out.push(1);
        push_host_deps(out, w, &g.host_deps);
    }
}

/// Read what [`push_generated_flags`] wrote. A reserved bit, or bit0 on a virtual column (which
/// calls no host function), is `XX001`.
fn read_generated_flags(
    buf: &[u8],
    pos: &mut usize,
    ld: &mut TypeDirLoad,
    is_virtual: bool,
) -> Result<Vec<HostFuncDep>> {
    let gflags = read_u8(buf, pos)?;
    if gflags & !0b1 != 0 {
        return Err(corrupt("reserved generated_flags bit set"));
    }
    if gflags == 0 {
        return Ok(Vec::new());
    }
    if is_virtual {
        return Err(corrupt(
            "a virtual generated column with host-function dependencies",
        ));
    }
    read_host_deps(buf, pos, ld)
}

/// Read a stored expression's text and parse it, keeping text this binary cannot parse
/// (spec/design/unparsable-definitions.md).
/// A domain column's entry (v58, format.md *Domain entry*): a `Direct` use is type code 22, the
/// flags, the domain's name, then the expression default (or generation expression) text and the
/// collation name; an element use is an array column (15) whose element descriptor is 22 + name.
fn push_domain_column(
    out: &mut Vec<u8>,
    w: DirWriter<'_>,
    col: &Column,
    du: &crate::catalog::DomainUse,
) {
    let mut flags = if col.not_null { 0b10u8 } else { 0 };
    if col.default_expr.is_some() {
        flags |= 0b1000;
    }
    if col.collation.is_some() {
        flags |= 0b100_0000;
    }
    if col.generated.is_some() {
        flags |= 0b1000_1000;
    }
    if du.element {
        out.push(15);
        out.push(flags);
        push_named_type(out, 22, &du.name);
    } else {
        out.push(22);
        out.push(flags);
        let n = du.name.as_bytes();
        out.extend_from_slice(&(n.len() as u16).to_be_bytes());
        out.extend_from_slice(n);
    }
    push_default_or_generated_text(out, col);
    push_generated_flags(out, w, col);
    if let Some(coll) = &col.collation {
        let cb = coll.as_bytes();
        out.extend_from_slice(&(cb.len() as u16).to_be_bytes());
        out.extend_from_slice(cb);
    }
}

/// Decode a code-22 domain column (inverse of [`push_domain_column`]'s `Direct` form). Its type is a
/// placeholder until the loader erases the domain (domain.md §7). Flags: bit1, bit3 (+ text), bit6
/// (+ collation), bit7 with bit3; any other bit is `XX001`.
fn decode_domain_column(
    buf: &[u8],
    pos: &mut usize,
    ld: &mut TypeDirLoad,
    cname: String,
) -> Result<Column> {
    let flags = read_u8(buf, pos)?;
    if flags & !0b1100_1010 != 0 {
        return Err(corrupt("invalid domain column flags"));
    }
    let is_generated = container_generated_flag(flags)?;
    let name = read_string(buf, pos)?;
    let mut default_expr = if flags & 0b1000 != 0 {
        Some(read_stored_expr(buf, pos)?)
    } else {
        None
    };
    let generated = if is_generated {
        let mut g = default_expr.take();
        if let Some(g) = &mut g {
            g.host_deps = read_generated_flags(buf, pos, ld, false)?;
        }
        g
    } else {
        None
    };
    let collation = if flags & 0b100_0000 != 0 {
        Some(read_string(buf, pos)?)
    } else {
        None
    };
    Ok(Column {
        name: cname,
        ty: Type::Scalar(ScalarType::Int32),
        decimal: None,
        varchar_len: None,
        temporal: None,
        primary_key: false,
        not_null: flags & 0b10 != 0,
        default: None,
        default_expr,
        identity: None,
        collation,
        no_collation: false,
        collation_conflict: false,
        domain: Some(crate::catalog::DomainUse {
            name,
            element: false,
        }),
        generated,
        generated_virtual: false,
    })
}

/// A domain entry's body (format.md *Domain entry*, v58): the base type descriptor, the flags, the
/// NOT NULL name, default text and collation as flagged, then the checks in name order.
pub(crate) fn domain_entry_body(d: &crate::catalog::DomainType, w: DirWriter<'_>) -> Vec<u8> {
    let mut out = Vec::new();
    let put_str = |out: &mut Vec<u8>, s: &str| {
        out.extend_from_slice(&(s.len() as u16).to_be_bytes());
        out.extend_from_slice(s.as_bytes());
    };
    match &d.base_domain {
        Some(u) if u.element => {
            out.push(15);
            push_named_type(&mut out, 22, &u.name);
        }
        Some(u) => push_named_type(&mut out, 22, &u.name),
        None => match &d.ty {
            Type::Scalar(_) | Type::Host(_) => {
                w.type_ref(&mut out, &d.ty, (d.decimal, d.varchar_len, d.temporal))
            }
            Type::Composite(r) => push_named_type(&mut out, 14, &r.name),
            Type::Enum(r) => push_named_type(&mut out, 21, &r.name),
            Type::Array(elem) => {
                out.push(15);
                push_array_element_type(&mut out, w, elem, (d.decimal, d.varchar_len, d.temporal));
            }
            Type::Range(elem) => {
                out.push(17);
                push_range_element_type(&mut out, w, elem);
            }
            Type::Record(_) => unreachable!("a domain is never over an anonymous record"),
        },
    }
    let mut flags = 0u8;
    if d.not_null.is_some() {
        flags |= 0b1;
    }
    if d.default.is_some() {
        flags |= 0b10;
    }
    if d.collation.is_some() {
        flags |= 0b100;
    }
    out.push(flags);
    if let Some(n) = &d.not_null {
        put_str(&mut out, n);
    }
    if let Some(de) = &d.default {
        put_str(&mut out, &de.expr_text);
    }
    if let Some(c) = &d.collation {
        put_str(&mut out, c);
    }
    out.extend_from_slice(&(d.checks.len() as u16).to_be_bytes());
    for c in &d.checks {
        put_str(&mut out, &c.name);
        // check_flags: bit0 not_valid, bit1 has_host_deps (v84, builtin-registration.md §7 step
        // 7a), the dependency list after the expression text.
        let has_deps = !c.host_deps.is_empty();
        out.push(u8::from(c.not_valid) | (u8::from(has_deps) << 1));
        put_str(&mut out, &c.expr_text);
        if has_deps {
            push_host_deps(&mut out, w, &c.host_deps);
        }
    }
    out
}

/// Decode a domain entry (the loader's kind-7 stream entry: the name, then the body). The erased
/// base of a domain over a domain is a placeholder until [`resolve_loaded_domains`] fills it in.
fn decode_domain_entry(
    buf: &[u8],
    pos: &mut usize,
    ld: &mut TypeDirLoad,
) -> Result<crate::catalog::DomainType> {
    let name = read_string(buf, pos)?;
    let code = read_u8(buf, pos)?;
    let mut base_domain = None;
    let mut decimal = None;
    let mut varchar_len = None;
    let mut temporal = None;
    let ty = match code {
        22 => {
            base_domain = Some(crate::catalog::DomainUse {
                name: read_string(buf, pos)?,
                element: false,
            });
            Type::Scalar(ScalarType::Int32)
        }
        14 => Type::Composite(crate::types::CompositeRef {
            name: read_string(buf, pos)?,
        }),
        21 => Type::Enum(crate::types::EnumRef {
            name: read_string(buf, pos)?,
        }),
        15 => match read_array_element_decl(buf, pos, ld)? {
            (_, Some(n), _) => {
                base_domain = Some(crate::catalog::DomainUse {
                    name: n,
                    element: true,
                });
                Type::Scalar(ScalarType::Int32)
            }
            (elem, None, tm) => {
                (decimal, varchar_len, temporal) = tm;
                Type::Array(Box::new(elem))
            }
        },
        17 => Type::Range(Box::new(read_range_element_type(buf, pos, ld)?)),
        TYPE_REF_SCALAR => {
            let (ty, tm) = ld.read_type(buf, pos)?;
            (decimal, varchar_len, temporal) = tm;
            ty
        }
        _ => return Err(corrupt("unknown domain base type code")),
    };
    let flags = read_u8(buf, pos)?;
    if flags & !0b111 != 0 {
        return Err(corrupt("reserved domain flag set"));
    }
    let not_null = if flags & 0b1 != 0 {
        Some(read_string(buf, pos)?)
    } else {
        None
    };
    let default = if flags & 0b10 != 0 {
        Some(read_stored_expr(buf, pos)?)
    } else {
        None
    };
    let collation = if flags & 0b100 != 0 {
        Some(read_string(buf, pos)?)
    } else {
        None
    };
    let count = read_u16(buf, pos)? as usize;
    let mut checks: Vec<crate::catalog::DomainCheck> = Vec::with_capacity(count.min(1024));
    for _ in 0..count {
        let cname = read_string(buf, pos)?;
        let cflags = read_u8(buf, pos)?;
        if cflags & !0b11 != 0 {
            return Err(corrupt("reserved domain check flag set"));
        }
        let e = read_stored_expr(buf, pos)?;
        let host_deps = if cflags & 0b10 != 0 {
            read_host_deps(buf, pos, ld)?
        } else {
            Vec::new()
        };
        if checks
            .last()
            .is_some_and(|p| p.name.as_bytes() >= cname.as_bytes())
        {
            return Err(corrupt("domain check names are not strictly ascending"));
        }
        if not_null.as_deref() == Some(cname.as_str()) {
            return Err(corrupt("a domain check has the NOT NULL constraint's name"));
        }
        checks.push(crate::catalog::DomainCheck {
            name: cname,
            expr_text: e.expr_text,
            expr: e.expr,
            unparsed: e.unparsed,
            not_valid: cflags & 0b1 != 0,
            host_deps,
        });
    }
    Ok(crate::catalog::DomainType {
        name,
        ty,
        decimal,
        varchar_len,
        temporal,
        base_domain,
        collation,
        not_null,
        default,
        checks,
    })
}

/// Erase every loaded domain's base (domain.md §7): follow each chain of domain bases to its
/// innermost non-domain type, in dependency order. A dangling base name, a cycle, an element use of
/// a domain over an array, a collation on a non-collatable base, or a name shared
/// with an enum is `XX001`. The resolved domains are registered in `snap`.
fn resolve_loaded_domains(
    snap: &mut Snapshot,
    pending: Vec<crate::catalog::DomainType>,
) -> Result<()> {
    let mut raw: HashMap<String, crate::catalog::DomainType> = HashMap::new();
    for d in pending {
        if snap.enum_type(&d.name).is_some() {
            return Err(corrupt(&format!(
                "type {} is both an enum and a domain",
                d.name
            )));
        }
        raw.insert(d.name.clone(), d);
    }
    let mut names: Vec<String> = raw.keys().cloned().collect();
    names.sort();
    let mut done: HashMap<String, crate::catalog::DomainType> = HashMap::new();
    fn erase(
        name: &str,
        raw: &HashMap<String, crate::catalog::DomainType>,
        done: &mut HashMap<String, crate::catalog::DomainType>,
        depth: usize,
    ) -> Result<()> {
        if done.contains_key(name) {
            return Ok(());
        }
        if depth > raw.len() {
            return Err(corrupt("a cycle of domain bases"));
        }
        let mut d = raw
            .get(name)
            .cloned()
            .ok_or_else(|| corrupt(&format!("domain base {name} names no domain")))?;
        if let Some(u) = d.base_domain.clone() {
            erase(&u.name, raw, done, depth + 1)?;
            let b = &done[&u.name];
            if u.element {
                // An array of a domain takes the base's typmod as its element typmod (v59).
                if b.ty.is_array() {
                    return Err(corrupt("an array of a domain over an array"));
                }
                d.ty = Type::Array(Box::new(b.ty.clone()));
            } else {
                d.ty = b.ty.clone();
            }
            d.decimal = b.decimal;
            d.varchar_len = b.varchar_len;
            d.temporal = b.temporal;
        }
        if d.collation.is_some() && !d.ty.is_collatable() {
            return Err(corrupt(
                "a collation on a domain whose base is not collatable",
            ));
        }
        done.insert(name.to_string(), d);
        Ok(())
    }
    for n in &names {
        erase(n, &raw, &mut done, 0)?;
    }
    for n in names {
        let d = done.remove(&n).expect("every domain was erased");
        snap.put_domain(d);
    }
    Ok(())
}

/// Erase a loaded declaration's domain use (domain.md §7): a column's or field's placeholder type
/// becomes the domain's erased base and typmods. A name that is no domain, or an element use of a
/// domain over an array, is `XX001`.
fn erase_loaded_decl(
    snap: &Snapshot,
    du: &crate::catalog::DomainUse,
) -> Result<(
    Type,
    Option<DecimalTypmod>,
    Option<u32>,
    Option<TemporalTypmod>,
)> {
    let d = snap
        .domain(&du.name)
        .ok_or_else(|| corrupt(&format!("type code 22 names no domain {}", du.name)))?;
    if du.element {
        // The base's typmod is the array's element typmod (v59, array.md §13).
        if d.ty.is_array() {
            return Err(corrupt("an array of a domain over an array"));
        }
        return Ok((
            Type::Array(Box::new(d.ty.clone())),
            d.decimal,
            d.varchar_len,
            d.temporal,
        ));
    }
    Ok((d.ty.clone(), d.decimal, d.varchar_len, d.temporal))
}

/// Erase the domain uses of a loaded composite type's fields.
fn erase_loaded_fields(snap: &Snapshot, ct: &mut CompositeType) -> Result<()> {
    for f in &mut ct.fields {
        if let Some(du) = &f.domain {
            let (ty, dec, vl, tm) = erase_loaded_decl(snap, du)?;
            f.ty = ty;
            f.decimal = dec;
            f.varchar_len = vl;
            f.temporal = tm;
        }
    }
    Ok(())
}

/// Erase the domain uses of a loaded table's columns; a column collation on a base that is not
/// collatable is `XX001`.
fn erase_loaded_columns(snap: &Snapshot, t: &mut Table) -> Result<()> {
    for c in &mut t.columns {
        if let Some(du) = &c.domain {
            let (ty, dec, vl, tm) = erase_loaded_decl(snap, du)?;
            if c.collation.is_some() && !ty.is_collatable() {
                return Err(corrupt(
                    "has_collation set on a domain column whose base is not text",
                ));
            }
            c.ty = ty;
            c.decimal = dec;
            c.varchar_len = vl;
            c.temporal = tm;
        }
    }
    Ok(())
}

fn read_stored_expr(buf: &[u8], pos: &mut usize) -> Result<DefaultExpr> {
    let expr_text = read_string(buf, pos)?;
    let (expr, unparsed) = parse_stored_expression(&expr_text);
    Ok(DefaultExpr {
        expr_text,
        expr,
        unparsed,
        host_deps: Vec::new(),
    })
}

/// The v55 `is_generated` flag rules for a container column (generated-columns.md §9): bit7
/// requires bit3, and bits 2, 4 and 5 are never set on such a column; returns whether it is set.
/// A host column's constant default (host-types.md §8, v68): its class's value codec, decoded to
/// the class's built-in carrier value (an integer, a boolean, or the body as a `bytea`) until
/// [`bind_host_default`] tags it with the bound type. A `bytes(n)` body is `n` bytes, never
/// compressed.
fn read_host_default(
    layout: crate::host_type::HostLayout,
    buf: &[u8],
    pos: &mut usize,
) -> Result<Value> {
    let Some(width) = layout.bytes_width() else {
        let mut sink = Vec::new();
        return read_value(
            &ColType::Scalar(layout.carrier()),
            buf,
            pos,
            None,
            &mut sink,
        );
    };
    match read_u8(buf, pos)? {
        0x01 => Ok(Value::Null),
        0x00 => Ok(Value::Bytea(take(buf, pos, width)?.to_vec())),
        _ => Err(corrupt("invalid host column default tag")),
    }
}

/// [`read_host_default`]'s carrier value tagged with the column's bound host type.
/// A built-in's integer must hold its codec's stored range (`time`'s, `XX001`).
fn bind_host_default(e: &crate::host_type::HostEntry, v: Value) -> Result<Value> {
    Ok(match v {
        // A float, decimal, interval or jsonb class's value, carrying a host type (§7 step 6c item
        // 6d).
        v @ (Value::Float32(_)
        | Value::Float64(_)
        | Value::Decimal(_)
        | Value::Interval(_)
        | Value::Jsonb(_))
            if e.carries_class() =>
        {
            crate::host_class_lanes::host_class_value_of(e, v)
        }
        Value::Int(n) => crate::host_type::stored_int_value_of(e, n)?,
        Value::Bool(b) => crate::host_type::host_bool_value_of(e, b),
        Value::Bytea(b) => crate::host_type::host_value_of(e, b),
        v => v,
    })
}

fn container_generated_flag(flags: u8) -> Result<bool> {
    if flags & 0b11_0100 != 0 {
        return Err(corrupt("invalid container column flags"));
    }
    match (flags & 0b1000_0000 != 0, flags & 0b1000 != 0) {
        (true, false) => Err(corrupt("is_generated set without default_is_expr")),
        (g, _) => Ok(g),
    }
}

/// An array or range column's expression text, after its element descriptor (flags bit3): its
/// expression default (v92), or with bit7 its generation expression, followed by its
/// `generated_flags` byte (v84).
fn read_default_or_generated(
    buf: &[u8],
    pos: &mut usize,
    ld: &mut TypeDirLoad,
    flags: u8,
    is_generated: bool,
) -> Result<(Option<DefaultExpr>, Option<DefaultExpr>)> {
    if flags & 0b1000 == 0 {
        return Ok((None, None));
    }
    // Text this binary cannot parse is kept, unparsed (unparsable-definitions.md).
    let mut e = read_stored_expr(buf, pos)?;
    if !is_generated {
        return Ok((Some(e), None));
    }
    e.host_deps = read_generated_flags(buf, pos, ld, flags & 0b1 != 0)?;
    Ok((None, Some(e)))
}

/// Decode one table definition as [`table_entry_bytes`] writes it: the name, then the definition
/// entry's body, giving the `Table` with its pk list, checks and index definitions. The roots and
/// the row count come from the table's state entry (`catalog_tree::decode_cat_state`).
fn decode_table_entry(buf: &[u8], pos: &mut usize, ld: &mut TypeDirLoad) -> Result<Table> {
    let name = read_string(buf, pos)?;
    let col_count = read_u16(buf, pos)? as usize;
    let mut columns = Vec::with_capacity(col_count);
    for _ in 0..col_count {
        let cname = read_string(buf, pos)?;
        let tc = read_u8(buf, pos)?;
        if tc == 22 {
            columns.push(decode_domain_column(buf, pos, ld, cname)?);
            continue;
        }
        if tc == 14 || tc == 21 {
            // A composite column (v9): flags, then the type name (spec/fileformat/format.md), then
            // (v44, flags bit3) the expression DEFAULT's text. Only bit1 (not_null), bit3
            // (default_is_expr) and bit7 (is_generated, with bit3) may be set — a composite never
            // has a constant default, an identity, a collation or a virtual generation.
            let flags = read_u8(buf, pos)?;
            if flags & 0b01 != 0 {
                return Err(corrupt("reserved column flag bit0 set"));
            }
            if flags & !0b1000_1011 != 0 {
                return Err(corrupt("invalid composite column flags"));
            }
            let is_generated = container_generated_flag(flags)?;
            let tname = read_string(buf, pos)?;
            // Text this binary cannot parse is kept, unparsed (unparsable-definitions.md).
            let mut default_expr = if flags & 0b1000 != 0 {
                Some(read_stored_expr(buf, pos)?)
            } else {
                None
            };
            let generated = if is_generated {
                let mut g = default_expr.take();
                if let Some(g) = &mut g {
                    g.host_deps = read_generated_flags(buf, pos, ld, false)?;
                }
                g
            } else {
                None
            };
            // An enum column (v57, type code 21) takes the composite column's layout and flag
            // rules (spec/design/enum.md §4).
            let ty = if tc == 21 {
                Type::Enum(crate::types::EnumRef { name: tname })
            } else {
                Type::Composite(crate::types::CompositeRef { name: tname })
            };
            columns.push(Column {
                name: cname,
                ty,
                decimal: None,
                varchar_len: None,
                temporal: None,
                primary_key: false,
                not_null: flags & 0b10 != 0,
                default: None,
                default_expr,
                identity: None,
                collation: None,
                no_collation: false,
                collation_conflict: false,
                domain: None,
                generated,
                generated_virtual: false,
            });
            continue;
        }
        if tc == 15 {
            // An array column (v10): flags, then the element type descriptor
            // (spec/design/array.md §3), then (v92, flags bit3) an expression DEFAULT's text.
            let flags = read_u8(buf, pos)?;
            // bit0 generated_virtual (v62) only with bit7 is_generated.
            if flags & 0b1000_0001 == 0b1 {
                return Err(corrupt("generated_virtual set without is_generated"));
            }
            let is_generated = container_generated_flag(flags)?;
            let (elem, elem_domain, (decimal, varchar_len, temporal)) =
                read_array_element_decl(buf, pos, ld)?;
            let (default_expr, generated) =
                read_default_or_generated(buf, pos, ld, flags, is_generated)?;
            // bit6 has_collation (v36): a text[] column's non-`C` collation name follows the
            // element descriptor; the bit on any other element type is corrupt (array.md §3). An
            // array of a domain is checked when the loader erases it (domain.md §7).
            let collation = if flags & 0b100_0000 != 0 {
                if elem_domain.is_none() && !elem.is_text_like() {
                    return Err(corrupt("has_collation set on a non-text array column"));
                }
                Some(read_string(buf, pos)?)
            } else {
                None
            };
            columns.push(Column {
                name: cname,
                ty: Type::Array(Box::new(elem)),
                decimal,
                varchar_len,
                temporal,
                primary_key: false,
                not_null: flags & 0b10 != 0,
                default: None,
                default_expr,
                identity: None,
                collation,
                no_collation: false,
                collation_conflict: false,
                domain: elem_domain.map(|name| crate::catalog::DomainUse {
                    name,
                    element: true,
                }),
                generated,
                generated_virtual: flags & 0b1 != 0,
            });
            continue;
        }
        if tc == 17 {
            // A range column (v16): flags, then the element type descriptor — one scalar code
            // (spec/design/ranges.md §3), then (v92, flags bit3) an expression DEFAULT's text. A
            // range is never an identity.
            let flags = read_u8(buf, pos)?;
            // bit0 generated_virtual (v62) only with bit7 is_generated.
            if flags & 0b1000_0001 == 0b1 {
                return Err(corrupt("generated_virtual set without is_generated"));
            }
            if flags & 0b100_0000 != 0 {
                return Err(corrupt("invalid range column flags"));
            }
            let is_generated = container_generated_flag(flags)?;
            let elem = read_range_element_type(buf, pos, ld)?;
            let (default_expr, generated) =
                read_default_or_generated(buf, pos, ld, flags, is_generated)?;
            columns.push(Column {
                name: cname,
                ty: Type::Range(Box::new(elem)),
                decimal: None,
                varchar_len: None,
                temporal: None,
                primary_key: false,
                not_null: flags & 0b10 != 0,
                default: None,
                default_expr,
                identity: None,
                collation: None,
                no_collation: false,
                collation_conflict: false,
                domain: None,
                generated,
                generated_virtual: flags & 0b1 != 0,
            });
            continue;
        }
        if tc != TYPE_REF_SCALAR {
            return Err(corrupt("unknown type code"));
        }
        // A scalar column (v74): flags, then the rest of its type reference — u16 directory index ‖
        // i32 typmod (format.md *Type reference*).
        let flags = read_u8(buf, pos)?;
        let (ty, (decimal, varchar_len, temporal)) = ld.read_type(buf, pos)?;
        // A host column's use of a registered type (a non-empty component): no identity and no
        // collation (host-types.md §8).
        if let Type::Host(h) = &ty
            && !h.component_id.is_empty()
            && flags & 0b111_0000 != 0
        {
            return Err(corrupt("invalid host column flags"));
        }
        // bit0 was the primary_key flag through v4; v5 retired it (the pk list below is the
        // authority) and reserves it as must-be-zero. bit6 is has_collation (v17); bit7 is
        // is_generated (v55): always with bit3, never with bit2 or bit4 (generated-columns.md §9).
        // v62 gives bit0 back as generated_virtual, valid only with bit7.
        if flags & 0b1000_0001 == 0b1 {
            return Err(corrupt("generated_virtual set without is_generated"));
        }
        let is_generated = flags & 0b1000_0000 != 0;
        if is_generated && (flags & 0b1000 == 0 || flags & 0b1_0100 != 0) {
            return Err(corrupt("invalid is_generated column flags"));
        }
        // bit4 is_identity + bit5 identity_always (v15) — identity_always is meaningful only with
        // is_identity (spec/design/sequences.md §13).
        if flags & 0b11_0000 == 0b10_0000 {
            return Err(corrupt("identity_always set without is_identity"));
        }
        let identity = if flags & 0b1_0000 != 0 {
            Some(if flags & 0b10_0000 != 0 {
                IdentityKind::Always
            } else {
                IdentityKind::ByDefault
            })
        } else {
            None
        };
        // The default follows the type reference (spec/fileformat/format.md): a CONSTANT default
        // (flags bit2) is a value via the same value codec rows use — never externalized, so no
        // overflow reader is needed (a `0x02` tag here would be a corrupt catalog). An
        // EXPRESSION default (flags bit3, v8) is instead the expr-text (u16 length + UTF-8),
        // re-parsed with the ordinary expression parser (XX001 if it fails, like a stored
        // check). The two bits are mutually exclusive — both set is a corrupt catalog.
        if flags & 0b1100 == 0b1100 {
            return Err(corrupt(
                "column has both a constant and an expression default",
            ));
        }
        let default = if flags & 0b100 != 0 {
            match (stored_scalar(&ty), &ty) {
                (Some(s), _) => {
                    let mut sink = Vec::new();
                    Some(read_value(&ColType::Scalar(s), buf, pos, None, &mut sink)?)
                }
                // A host column's default is in its use's class codec (host-types.md §8).
                (None, Type::Host(h)) => Some(read_host_default(h.layout, buf, pos)?),
                _ => unreachable!("a scalar reference reads a scalar or host type"),
            }
        } else {
            None
        };
        // Text this binary cannot parse is kept, unparsed (spec/design/unparsable-definitions.md).
        let mut default_expr = if flags & 0b1000 != 0 {
            Some(read_stored_expr(buf, pos)?)
        } else {
            None
        };
        let generated = if is_generated {
            let mut g = default_expr.take();
            if let Some(g) = &mut g {
                g.host_deps = read_generated_flags(buf, pos, ld, flags & 0b1 != 0)?;
            }
            g
        } else {
            None
        };
        // The effective collation (v17, flags bit6) — appended last; a non-collated column has the
        // bit clear and reads nothing (spec/design/collation.md §5).
        let collation = if flags & 0b100_0000 != 0 {
            Some(read_string(buf, pos)?)
        } else {
            None
        };
        columns.push(Column {
            name: cname,
            ty,
            decimal,
            varchar_len,
            temporal,
            primary_key: false, // set from the pk list below
            not_null: flags & 0b10 != 0,
            default,
            default_expr,
            identity,
            collation,
            no_collation: false,
            collation_conflict: false,
            domain: None,
            generated,
            generated_virtual: flags & 0b1 != 0,
        });
    }
    // The primary key (v5): member ordinals in KEY order. Each must name a real column,
    // once; membership sets the per-column convenience flag.
    let pk_count = read_u16(buf, pos)? as usize;
    let mut pk = Vec::with_capacity(pk_count);
    for _ in 0..pk_count {
        let ord = read_u16(buf, pos)? as usize;
        if ord >= columns.len() || pk.contains(&ord) {
            return Err(corrupt("invalid primary key ordinal"));
        }
        columns[ord].primary_key = true;
        pk.push(ord);
    }
    // CHECK constraints (v4): the stored expression text re-parses with the ordinary
    // expression parser. Text this binary cannot parse (a newer jed's syntax) is kept, unparsed
    // (spec/design/unparsable-definitions.md §3.2).
    let check_count = read_u16(buf, pos)? as usize;
    let mut checks = Vec::with_capacity(check_count);
    for _ in 0..check_count {
        let check_name = read_string(buf, pos)?;
        let expr_text = read_string(buf, pos)?;
        let (expr, unparsed) = parse_stored_expression(&expr_text);
        // v35: check_flags (bit0 has_host_deps; reserved bits are XX001), then the dependency list.
        let cflags = read_u8(buf, pos)?;
        if cflags & !1 != 0 {
            return Err(corrupt("a check_flags reserved bit is set"));
        }
        let host_deps = if cflags & 1 != 0 {
            read_host_deps(buf, pos, ld)?
        } else {
            Vec::new()
        };
        checks.push(CheckConstraint {
            name: check_name,
            expr_text,
            expr,
            unparsed,
            host_deps,
        });
    }
    // Secondary indexes (v5): name + key-column ordinals + the v6 flags byte (bit0
    // unique; the rest reserved-zero) + root page, in the catalog's (name byte
    // ascending) order — a reader trusts the order. Duplicate ordinals within one index
    // are legal (indexes.md §1).
    let index_count = read_u16(buf, pos)? as usize;
    let mut indexes = Vec::with_capacity(index_count);
    for _ in 0..index_count {
        let iname = read_string(buf, pos)?;
        let kc = read_u16(buf, pos)? as usize;
        if kc == 0 {
            return Err(corrupt("index with no key columns"));
        }
        let mut keys = Vec::with_capacity(kc);
        for _ in 0..kc {
            let ord = read_u16(buf, pos)?;
            if ord == 0xFFFF {
                // An expression key (v26): the sentinel, then the canonical text; re-parse it. Text
                // this binary cannot parse is kept, unparsed (spec/design/unparsable-definitions.md).
                let text = read_string(buf, pos)?;
                let (expr, unparsed) = parse_stored_expression(&text);
                keys.push(IndexKey::Expr(IndexKeyExpr {
                    expr_text: text,
                    expr,
                    gist_type: None,
                    unparsed,
                }));
            } else {
                let ord = ord as usize;
                if ord >= columns.len() {
                    return Err(corrupt("invalid index column ordinal"));
                }
                keys.push(IndexKey::Column(ord));
            }
        }
        let iflags = read_u8(buf, pos)?;
        // bit0 unique (v6), bit1 has_predicate (v27 — a partial index, indexes.md §9), bit2
        // has_host_deps (v31 — a host-function index dependency, extensibility.md §8.1); the rest reserved.
        if iflags & !0b111_1111 != 0 {
            return Err(corrupt("reserved index flag set"));
        }
        // bit5 is_constraint (v50): only a unique index backs a UNIQUE constraint.
        if iflags & 0b10_0000 != 0 && iflags & 0b01 == 0 {
            return Err(corrupt("a constraint index must be unique"));
        }
        // v13: index_kind byte (0 = ordered B-tree, 1 = GIN — spec/design/gin.md §7);
        // v20: 2 = GiST (spec/design/gist.md §8).
        let kind = match read_u8(buf, pos)? {
            0 => IndexKind::Btree,
            1 => IndexKind::Gin,
            2 => IndexKind::Gist,
            _ => return Err(corrupt("unsupported index kind")),
        };
        // bit6 has_opclass_deps (v86): only a GiST index (v88: or a GIN index) keys a host opclass.
        if iflags & 0b100_0000 != 0 && !matches!(kind, IndexKind::Gist | IndexKind::Gin) {
            return Err(corrupt("a non-GiST index with host opclass dependencies"));
        }
        let has_expr = keys.iter().any(|k| matches!(k, IndexKey::Expr(_)));
        if kind == IndexKind::Gin && has_expr {
            return Err(corrupt("a GIN index cannot have an expression key"));
        }
        if kind == IndexKind::Gist {
            if iflags & 1 != 0 {
                return Err(corrupt("a GiST index cannot be unique"));
            }
            for key in &mut keys {
                let IndexKey::Expr(e) = key else { continue };
                e.gist_type = Some(Box::new(match read_u8(buf, pos)? {
                    17 => Type::Range(Box::new(read_range_element_type(buf, pos, ld)?)),
                    TYPE_REF_SCALAR => {
                        let (ty, tm) = ld.read_type(buf, pos)?;
                        if tm != (None, None, None)
                            || matches!(&ty, Type::Host(h) if h.typmod.is_some())
                        {
                            return Err(corrupt("unexpected GiST expression type modifier"));
                        }
                        ty
                    }
                    _ => return Err(corrupt("invalid GiST expression result type")),
                }));
            }
        }
        let has_predicate = iflags & 0b10 != 0;
        // A partial index is B-tree (indexes.md §9) or GiST (v45 for a partial exclusion's backing
        // index, v65 for any — gist.md §5.1): bit1 with a GIN kind is corrupt.
        if has_predicate && kind == IndexKind::Gin {
            return Err(corrupt("a gin index cannot be partial"));
        }
        // v27: the partial-index predicate canonical text follows index_kind (bit1 set) — re-parse
        // it; text this binary cannot parse is kept, unparsed (spec/design/unparsable-definitions.md).
        let predicate = if has_predicate {
            let text = read_string(buf, pos)?;
            let (expr, unparsed) = parse_stored_expression(&text);
            Some(IndexKeyExpr {
                expr_text: text,
                expr,
                gist_type: None,
                unparsed,
            })
        } else {
            None
        };
        // v31: the host-function dependency list follows the predicate (bit2 set) —
        // extensibility.md §8.1. Only a btree index or a GiST index carries one: a partial one's
        // predicate, or (v87) the host operators of the exclusion it backs, checked with the table.
        let has_host_deps = iflags & 0b100 != 0;
        if has_host_deps && kind == IndexKind::Gin {
            return Err(corrupt(
                "a non-btree index cannot have host-function dependencies",
            ));
        }
        let host_deps = if has_host_deps {
            read_host_deps(buf, pos, ld)?
        } else {
            Vec::new()
        };
        let mut timezone_deps = TimeZoneDeps::default();
        if iflags & 8 != 0 {
            if kind != IndexKind::Btree && !(kind == IndexKind::Gist && (has_predicate || has_expr))
            {
                return Err(corrupt(
                    "a non-btree index cannot have timezone dependencies",
                ));
            }
            let dynamic = read_u8(buf, pos)?;
            let count = read_u16(buf, pos)?;
            if dynamic > 1 || (dynamic == 0 && count == 0) {
                return Err(corrupt("invalid timezone dependency header"));
            }
            timezone_deps.dynamic = dynamic == 1;
            for _ in 0..count {
                let name = read_string(buf, pos)?;
                let version = read_string(buf, pos)?;
                let checksum = read_u32(buf, pos)?;
                if name.is_empty()
                    || version.is_empty()
                    || timezone_deps
                        .zones
                        .last()
                        .is_some_and(|prev| prev.name >= name)
                {
                    return Err(corrupt("invalid timezone dependency order or name/version"));
                }
                timezone_deps.zones.push(TimeZoneDep {
                    name,
                    version,
                    checksum,
                });
            }
        }
        // v46: bit4 has_key_options — one option byte per key element (bit0 desc, bit1 nulls_first;
        // the rest reserved), B-tree only, and never all-default (the writer omits that list).
        let orders = if iflags & 0b1_0000 != 0 {
            if kind != IndexKind::Btree {
                return Err(corrupt("a non-btree index cannot have key options"));
            }
            let mut orders = Vec::with_capacity(keys.len());
            for _ in 0..keys.len() {
                orders.push(
                    crate::encoding::KeyOrder::from_byte(read_u8(buf, pos)?)
                        .ok_or_else(|| corrupt("reserved index key option bit set"))?,
                );
            }
            if orders.iter().all(|o| o.is_default()) {
                return Err(corrupt("index key options are all default"));
            }
            orders
        } else {
            Vec::new()
        };
        // v86: bit6 has_opclass_deps — u16 count (≥ 1, ≤ the key count) ‖ per dependency a type
        // reference (no typmod) ‖ u16 opclass name ‖ u16 component ‖ u32 version.
        let mut opclass_deps = Vec::new();
        if iflags & 0b100_0000 != 0 {
            let n = read_u16(buf, pos)? as usize;
            if n == 0 || n > keys.len() {
                return Err(corrupt("invalid host opclass dependency count"));
            }
            for _ in 0..n {
                let ty = ld.read_sig(buf, pos)?;
                let opclass = read_string(buf, pos)?;
                let component_id = read_string(buf, pos)?;
                let version = read_u32(buf, pos)?;
                if !ty.is_host() || opclass.is_empty() || component_id.is_empty() {
                    return Err(corrupt("invalid host opclass dependency"));
                }
                opclass_deps.push(crate::catalog::HostOpclassDep {
                    ty,
                    opclass,
                    component_id,
                    version,
                });
            }
        }
        indexes.push(IndexDef {
            name: iname,
            keys,
            unique: iflags & 0b01 != 0,
            constraint: iflags & 0b10_0000 != 0,
            kind,
            predicate,
            host_deps,
            timezone_deps,
            opclass_deps,
            orders,
        });
    }
    // Foreign keys (v11): name + local ordinals + referenced table + referenced ordinals + the
    // actions byte, in the catalog's (name byte order ascending) order — a reader trusts the
    // order. The local ordinals index THIS table; the referenced ordinals index the PARENT (whose
    // entry may be decoded later, so they are not cross-checked here — the writer keeps them
    // valid; a structurally impossible FK is rejected below).
    let fk_count = read_u16(buf, pos)? as usize;
    let mut foreign_keys = Vec::with_capacity(fk_count);
    for _ in 0..fk_count {
        let fname = read_string(buf, pos)?;
        let lc = read_u16(buf, pos)? as usize;
        if lc == 0 {
            return Err(corrupt("foreign key with no columns"));
        }
        let mut cols = Vec::with_capacity(lc);
        for _ in 0..lc {
            let ord = read_u16(buf, pos)? as usize;
            if ord >= columns.len() {
                return Err(corrupt("invalid foreign-key column ordinal"));
            }
            cols.push(ord);
        }
        let ref_table = read_string(buf, pos)?;
        let rc = read_u16(buf, pos)? as usize;
        if rc != lc {
            return Err(corrupt(
                "foreign-key referencing/referenced column count mismatch",
            ));
        }
        let mut ref_cols = Vec::with_capacity(rc);
        for _ in 0..rc {
            ref_cols.push(read_u16(buf, pos)? as usize);
        }
        let actions = read_u8(buf, pos)?;
        if actions & 0b1000_0000 != 0 {
            return Err(corrupt("reserved foreign-key action bit set"));
        }
        foreign_keys.push(ForeignKeyConstraint {
            name: fname,
            columns: cols,
            ref_table,
            ref_columns: ref_cols,
            match_full: actions & 0b100_0000 != 0,
            on_delete: fk_action_from_code(actions & 0b111)?,
            on_update: fk_action_from_code((actions >> 3) & 0b111)?,
        });
    }
    // EXCLUDE constraints (v21): name + backing index name + the `(column ordinal, operator)`
    // element vector, in the catalog's (name byte order ascending) order — a reader trusts the
    // order. The column ordinals index THIS table (spec/design/gist.md §7/§8).
    let exc_count = read_u16(buf, pos)? as usize;
    let mut exclusions = Vec::with_capacity(exc_count);
    for _ in 0..exc_count {
        let ename = read_string(buf, pos)?;
        let eindex = read_string(buf, pos)?;
        let ec = read_u16(buf, pos)? as usize;
        if ec == 0 {
            return Err(corrupt("exclusion constraint with no elements"));
        }
        let mut elements = Vec::with_capacity(ec);
        for _ in 0..ec {
            let ord = read_u16(buf, pos)? as usize;
            if ord >= columns.len() {
                return Err(corrupt("invalid exclusion-constraint column ordinal"));
            }
            let op = read_exclusion_op(buf, pos, ld)?;
            elements.push(ExclusionElement { column: ord, op });
        }
        exclusions.push(ExclusionConstraint {
            name: ename,
            index: eindex,
            elements,
        });
    }
    Ok(Table {
        name,
        columns,
        pk,
        checks,
        indexes,
        foreign_keys,
        exclusions,
        on_commit: crate::catalog::OnCommit::PreserveRows,
        scalar_func: false,
    })
}

/// Whether the value decoder **constructs** each leaf [`Value`] or merely **advances the cursor**
/// past its body (spec/design/lazy-record.md §6). Both modes run the identical cursor-advancing
/// reads — the same length / tag / count reads and the same recursion — so a `Skip` walk finds
/// every column boundary identically to a `Construct` decode *by construction*: the zero-drift
/// property the lazy-record reshape rests on. `Skip` omits only the expensive leaf construction
/// (`String::from_utf8`, `Decimal::from_codec`, the `JsonNode` / `Vec<Value>` tree) and the
/// content validation bundled with it; fixed-width scalars are cheap and stay eager either way
/// (§6). A `Skip`-mode return is an unobserved placeholder — callers use only the advanced cursor
/// (see [`inline_body_span`]).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub(crate) enum DecodeMode {
    /// Build the `Value` — the eager path, byte-identical to before this seam.
    Construct,
    /// Advance the cursor past the body without building the `Value`.
    Skip,
}

impl DecodeMode {
    /// Whether this mode constructs the `Value` (`Construct`) rather than only advancing (`Skip`).
    fn constructs(self) -> bool {
        matches!(self, DecodeMode::Construct)
    }
}

/// Read one value via the value codec (inverse of `encode_value`). The presence tag is read first:
/// `0x00` an inline body, `0x01` NULL, `0x02` an external pointer (`u32 first_page` + `u32 len`)
/// whose payload is gathered from the overflow chain via `fetch` and reconstructed by type
/// (spec/design/large-values.md §12). Pages visited while following a chain are pushed to `ovf_out`
/// for the free-list reachability walk.
fn read_value(
    ty: &ColType,
    buf: &[u8],
    pos: &mut usize,
    fetch: Option<&dyn Fn(PageRef) -> Result<Vec<u8>>>,
    ovf_out: &mut Vec<u32>,
) -> Result<Value> {
    // A single-value context (a catalog constant, a test) is plaintext: its pointers carry no tag.
    let plain = Cap { c: 0, tag: 0 };
    match read_u8(buf, pos)? {
        0x00 => read_inline_body(ty, buf, pos, DecodeMode::Construct),
        0x01 => Ok(Value::Null),
        TAG_EXTERNAL => {
            let first = PageRef::plain(read_u32(buf, pos)?);
            let len = read_u32(buf, pos)? as usize;
            let fetch = fetch.ok_or_else(|| corrupt("external value with no overflow reader"))?;
            let payload = read_overflow_chain(first, len, fetch, plain, ovf_out)?;
            value_from_payload(ty, payload)
        }
        TAG_INLINE_COMP => {
            let raw_len = read_u32(buf, pos)? as usize;
            let comp_len = read_u16(buf, pos)? as usize;
            let comp = take(buf, pos, comp_len)?;
            let payload = crate::lz4::decompress(comp, raw_len)?;
            value_from_payload(ty, payload)
        }
        TAG_EXTERNAL_COMP => {
            let first = PageRef::plain(read_u32(buf, pos)?);
            let stored = read_u32(buf, pos)? as usize;
            let raw_len = read_u32(buf, pos)? as usize;
            let fetch = fetch.ok_or_else(|| corrupt("external value with no overflow reader"))?;
            let comp = read_overflow_chain(first, stored, fetch, plain, ovf_out)?;
            let payload = crate::lz4::decompress(&comp, raw_len)?;
            value_from_payload(ty, payload)
        }
        _ => Err(corrupt("invalid value presence tag")),
    }
}

/// The present-value body (after a `0x00` tag) for any [`ColType`]: a scalar via
/// [`read_inline_scalar`], or a composite via [`read_composite_body`] (spec/design/composite.md §4).
/// `mode` selects construct vs. skip ([`DecodeMode`]).
fn read_inline_body(ty: &ColType, buf: &[u8], pos: &mut usize, mode: DecodeMode) -> Result<Value> {
    match ty {
        ColType::Scalar(s) => read_inline_scalar(*s, buf, pos, mode),
        // A fixed-width decimal slot: the unscaled integer, read at the column's scale
        // (format.md v51). Every bit pattern is a value, as for an integer column.
        ColType::FixedDecimal { width, scale } => {
            let body = take(buf, pos, *width as usize)?;
            if *width > 8 || *scale < 0 {
                return Ok(Value::Decimal(read_wide_or_signed_slot(body, *scale)));
            }
            let u = decode_int(fixed_decimal_int(*width), body);
            Ok(Value::Decimal(Decimal::from_unscaled_i64(u, *scale as u32)))
        }
        ColType::Composite { .. } => read_composite_body(ty, buf, pos, mode),
        ColType::Array(elem) => read_array_body(elem, buf, pos, mode),
        ColType::Range(elem) => read_range_body(elem, buf, pos, mode),
        ColType::Enum(t) => read_enum_body(t, buf, pos, mode),
        ColType::Host(u) => {
            // A datetime built-in's body, its codec's inline kind over its class's integer (date,
            // timestamp, timestamptz: builtin-registration.md §3.6 item 5) — the hot scan path,
            // read straight to the value as the scalar members' were.
            match u.entry.value_kind {
                Some(crate::host_type::InlineKind::Timestamp) => {
                    let n = decode_int(ScalarType::Int64, take(buf, pos, 8)?);
                    return Ok(Value::Timestamp(n));
                }
                Some(crate::host_type::InlineKind::Timestamptz) => {
                    let n = decode_int(ScalarType::Int64, take(buf, pos, 8)?);
                    return Ok(Value::Timestamptz(n));
                }
                Some(crate::host_type::InlineKind::Date) => {
                    let n = decode_int(ScalarType::Int32, take(buf, pos, 4)?);
                    return Ok(Value::Date(n as i32));
                }
                _ => {}
            }
            // An integer class's body is read here, before the other classes' out-of-line reader:
            // the integer of the use's width, as the type's value (a built-in's stored range checked:
            // time's, XX001). It is asked per stored value, so each arm names its width.
            let n = match u.class() {
                crate::layout_gen::LayoutClass::Int16 => {
                    decode_int(ScalarType::Int16, take(buf, pos, 2)?)
                }
                crate::layout_gen::LayoutClass::Int32 => {
                    decode_int(ScalarType::Int32, take(buf, pos, 4)?)
                }
                crate::layout_gen::LayoutClass::Int64 => {
                    decode_int(ScalarType::Int64, take(buf, pos, 8)?)
                }
                // A decimal_io column's numeric(p,s) slot (v89): the decimal, wrapped in the
                // column's type.
                crate::layout_gen::LayoutClass::Decimal if let Some(s) = u.slot => {
                    let d = read_fixed_decimal(s.width, s.scale, buf, pos)?;
                    return Ok(crate::host_class_lanes::host_class_value_of(
                        &u.entry,
                        Value::Decimal(d),
                    ));
                }
                _ => return read_host_inline(u, buf, pos, mode),
            };
            crate::host_type::stored_int_value_of(&u.entry, n)
        }
    }
}

/// A fixed-width decimal slot's value: the unscaled integer, read at the column's scale (format.md
/// v51). Every bit pattern is a value, as for an integer column. A decimal_io host column's slot
/// (v89) reads here, kept out of [`read_inline_body`]'s `numeric(p,s)` arm.
#[inline(never)]
fn read_fixed_decimal(width: u8, scale: i16, buf: &[u8], pos: &mut usize) -> Result<Decimal> {
    let body = take(buf, pos, width as usize)?;
    if width > 8 || scale < 0 {
        return Ok(read_wide_or_signed_slot(body, scale));
    }
    let u = decode_int(fixed_decimal_int(width), body);
    Ok(Decimal::from_unscaled_i64(u, scale as u32))
}

/// A host value's present inline body, by its type's class (host-types.md §8): a `bool` class's as a
/// `boolean`'s byte, a `bytes(n)` class's as its `n` raw bytes, a `varbytes` class's as a `bytea`
/// body; each carrying the type. An integer class's is read by [`read_inline_body`].
fn read_host_inline(
    u: &crate::host_type::HostUse,
    buf: &[u8],
    pos: &mut usize,
    mode: DecodeMode,
) -> Result<Value> {
    // The body is read in the class the use stores in, and the value built in the type's registered
    // form (layout-classes.md §13.7 7i): an integer read via the use's carrier, a bytes(n) body as
    // the use's n bytes.
    let e = &u.entry;
    if e.is_uuid() {
        // The preloaded uuid, the most-read host value: its 16 bytes held inline (host-types.md
        // §2.2), fixed 16 raw bytes, no length prefix.
        let b: [u8; 16] = take(buf, pos, 16)?
            .try_into()
            .map_err(|_| corrupt("invalid uuid length"))?;
        return Ok(Value::Uuid(b));
    }
    if e.is_bytea() {
        // The preloaded bytea: its length-prefixed body held inline (layout-classes.md §13.7), the
        // varbytes carrier's raw form.
        return read_inline_scalar(ScalarType::CarrierVarbytes, buf, pos, mode);
    }
    if e.carries_class() {
        // A float's bits, a decimal's body, the interval class's three fields or the jsonb class's
        // tagged-node tree: the built-in's inline value, as the class's carrier reads it, carrying
        // the type (builtin-registration.md §7 step 6c item 6d).
        let v = read_inline_scalar(u.carrier(), buf, pos, mode)?;
        if !mode.constructs() {
            return Ok(v);
        }
        return Ok(crate::host_class_lanes::host_class_value_of(e, v));
    }
    if let Some(k) = e.inline_scalarless() {
        if k == crate::host_type::InlineKind::Jsonb {
            // The jsonb class's tagged-node tree: its inline value (Value::Jsonb), as the class's
            // carrier reads it (builtin-registration.md §3.6 item 5).
            return read_inline_scalar(ScalarType::CarrierJsonb, buf, pos, mode);
        }
        if k == crate::host_type::InlineKind::Interval {
            // The interval class's three fields: its inline value (Value::Interval), as the class's
            // carrier reads it (builtin-registration.md §3.6 item 5).
            return read_inline_scalar(ScalarType::CarrierInterval, buf, pos, mode);
        }
        // A string-valued inline type's body (json's: verbatim text, length-prefixed exactly like
        // text, spec/design/json.md §4): its inline value, UTF-8 checked (builtin-registration.md
        // §3.6 item 5).
        let bytes = take_varbytes(buf, pos)?;
        if !mode.constructs() {
            return Ok(Value::Null); // skip: no alloc, no UTF-8 validation
        }
        let s = String::from_utf8(bytes.to_vec())
            .map_err(|_| corrupt(&format!("non-UTF-8 {} value", e.name)))?;
        return Ok(k.string_value(s));
    }
    if u.is_bool() {
        return match read_inline_scalar(ScalarType::Bool, buf, pos, mode)? {
            Value::Bool(b) => Ok(crate::host_type::host_bool_value_of(e, b)),
            v => Ok(v),
        };
    }
    if let Some(n) = u.bytes_width() {
        let b = take(buf, pos, n)?;
        if !matches!(mode, DecodeMode::Construct) {
            return Ok(Value::Null);
        }
        return Ok(crate::host_type::host_value_of(e, b.to_vec()));
    }
    match read_inline_scalar(ScalarType::CarrierVarbytes, buf, pos, mode)? {
        Value::Bytea(b) => Ok(crate::host_type::host_value_of(e, b)),
        v => Ok(v),
    }
}

/// An enum value's present body (format.md v57): `sort_key_len u8 ‖ sort key`, mapped to the
/// type's shared label entry. A key no label of the type has is `XX001`.
fn read_enum_body(
    t: &crate::catalog::EnumType,
    buf: &[u8],
    pos: &mut usize,
    mode: DecodeMode,
) -> Result<Value> {
    let n = read_u8(buf, pos)? as usize;
    let key = take(buf, pos, n)?;
    let entry = t
        .by_key(key)
        .ok_or_else(|| corrupt(&format!("a stored value names no label of enum {}", t.name)))?;
    Ok(if mode.constructs() {
        Value::Enum(Arc::clone(entry))
    } else {
        Value::Null
    })
}

/// Walk a present inline value body in [`DecodeMode::Skip`] and return its byte span **without
/// constructing the value** (spec/design/lazy-record.md §6). The caller has already consumed the
/// `0x00` present tag; this advances `pos` past the body exactly as [`read_inline_body`] in
/// `Construct` mode would — the same length reads, tag dispatch, and recursion — so the returned
/// span equals the bytes a construct decode consumes, *by construction* (the zero-drift property).
/// L2 uses this to defer an inline value as its compact on-disk bytes ([`read_value_lazy`]); it is
/// also exercised directly by the cross-check test `inline_body_span_matches_decode`.
pub(crate) fn inline_body_span<'a>(
    ty: &ColType,
    buf: &'a [u8],
    pos: &mut usize,
) -> Result<&'a [u8]> {
    let start = *pos;
    read_inline_body(ty, buf, pos, DecodeMode::Skip)?;
    Ok(&buf[start..*pos])
}

/// A range value's present **body** (after the `0x00` tag): inverse of [`encode_range_body`]
/// (spec/design/ranges.md §4). Reads the `flags` byte; an `EMPTY` range stops there. Otherwise the
/// finite lower bound (`!LB_INF`) then the finite upper bound (`!UB_INF`) are each read as the
/// element's value-codec body (no presence tag). A reserved flag bit set is `XX001`. Note: an
/// infinite bound's inclusivity bit is canonically 0, but the body that produced the bytes already
/// enforced that — read whatever bits are present and rebuild the `RangeVal` faithfully.
pub(crate) fn read_range_body(
    elem: &ColType,
    buf: &[u8],
    pos: &mut usize,
    mode: DecodeMode,
) -> Result<Value> {
    let flags = read_u8(buf, pos)?;
    if flags & !0x1f != 0 {
        return Err(corrupt("range flags has a reserved bit set"));
    }
    if flags & 0x01 != 0 {
        return Ok(if mode.constructs() {
            Value::Range(RangeVal::empty())
        } else {
            Value::Null // skip-mode placeholder (no bounds follow)
        });
    }
    let lb_inf = flags & 0x02 != 0;
    let ub_inf = flags & 0x04 != 0;
    // Each present bound is advanced past in both modes (the recursion is the cursor advance);
    // only construct mode boxes it into the `RangeVal`.
    let lower = if lb_inf {
        None
    } else {
        let v = read_inline_body(elem, buf, pos, mode)?;
        mode.constructs().then(|| Box::new(v))
    };
    let upper = if ub_inf {
        None
    } else {
        let v = read_inline_body(elem, buf, pos, mode)?;
        mode.constructs().then(|| Box::new(v))
    };
    if !mode.constructs() {
        return Ok(Value::Null);
    }
    let (lower_inc, upper_inc) = (flags & 0x08 != 0, flags & 0x10 != 0);
    // A writer stores only finalized ranges, whose finite bounds are ordered and, when equal, both
    // inclusive (anything else is the empty range). The range operators rely on that order.
    if let (Some(lo), Some(hi)) = (&lower, &upper) {
        let c = crate::range::elem_cmp(lo, hi);
        if c.is_gt() || (c.is_eq() && !(lower_inc && upper_inc)) {
            return Err(corrupt("range bounds are out of order"));
        }
    }
    Ok(Value::Range(RangeVal {
        empty: false,
        lower,
        upper,
        lower_inc,
        upper_inc,
    }))
}

/// An array value's present **body** (after the `0x00` tag): inverse of [`encode_array_body`]
/// (spec/design/array.md §4). Reads `ndim`/`flags`/per-dim `(len, lb)`, then the optional null
/// bitmap and the present element bodies (row-major). Accepts `ndim` 0 (empty) through 6 (`MAXDIM`);
/// a higher `ndim` or an element-count overflow is `XX001`.
fn read_array_body(elem: &ColType, buf: &[u8], pos: &mut usize, mode: DecodeMode) -> Result<Value> {
    let ndim = read_u8(buf, pos)? as usize;
    let flags = read_u8(buf, pos)?;
    if flags & !0x01 != 0 {
        return Err(corrupt("array flags has a reserved bit set"));
    }
    if ndim == 0 {
        return Ok(if mode.constructs() {
            Value::Array(ArrayVal::empty()) // empty array
        } else {
            Value::Null // skip-mode placeholder
        });
    }
    if ndim > 6 {
        return Err(corrupt("array ndim exceeds the maximum of 6"));
    }
    // `dims`/`lbounds`/`bitmap` are small and structural — `n` drives the element loop and the
    // bitmap drives null handling — so they are read in both modes (not the expensive leaf
    // construction §6 skips).
    let mut dims = Vec::with_capacity(ndim);
    let mut lbounds = Vec::with_capacity(ndim);
    let mut n: usize = 1;
    for _ in 0..ndim {
        let len = read_u32(buf, pos)? as usize;
        let lb = read_u32(buf, pos)? as i32; // lower bound (i32 two's-complement)
        // The upper bound `lb + len - 1` must fit an i32; the engine never stores an array whose
        // bound does not.
        let ub = lb as i64 + len as i64 - 1;
        if ub > i32::MAX as i64 || ub < i32::MIN as i64 {
            return Err(corrupt("array dimension bounds out of range"));
        }
        n = n
            .checked_mul(len)
            .ok_or_else(|| corrupt("array element count overflow"))?;
        dims.push(len);
        lbounds.push(lb);
    }
    let has_nulls = flags & 0x01 != 0;
    let bitmap = if has_nulls {
        take(buf, pos, n.div_ceil(8))?.to_vec()
    } else {
        Vec::new()
    };
    let mut elements = if mode.constructs() {
        Vec::with_capacity(n.min(DECODE_PREALLOC_CAP))
    } else {
        Vec::new()
    };
    for i in 0..n {
        let is_null = has_nulls && (bitmap[i / 8] & (0x80 >> (i % 8)) != 0);
        if is_null {
            if mode.constructs() {
                elements.push(Value::Null);
            }
        } else {
            let v = read_inline_body(elem, buf, pos, mode)?; // advance in both modes
            if mode.constructs() {
                elements.push(v);
            }
        }
    }
    if !mode.constructs() {
        return Ok(Value::Null);
    }
    Ok(Value::Array(ArrayVal {
        dims,
        lbounds,
        elements,
    }))
}

/// A composite value's present **body** (after the `0x00` tag): the null bitmap then each present
/// field's body in declaration order (inverse of [`encode_composite_body`], spec/design/composite.md
/// §4). A field whose bitmap bit is set is `Value::Null` and consumes no body bytes; otherwise its
/// body is read recursively (no per-field presence tag).
fn read_composite_body(
    ty: &ColType,
    buf: &[u8],
    pos: &mut usize,
    mode: DecodeMode,
) -> Result<Value> {
    let ColType::Composite { fields, .. } = ty else {
        return Err(corrupt("read_composite_body on a non-composite type"));
    };
    let nbytes = fields.len().div_ceil(8);
    let bitmap = take(buf, pos, nbytes)?.to_vec(); // structural — drives null handling
    let mut vals = if mode.constructs() {
        Vec::with_capacity(fields.len())
    } else {
        Vec::new()
    };
    for (i, f) in fields.iter().enumerate() {
        let is_null = bitmap[i / 8] & (0x80 >> (i % 8)) != 0;
        if is_null {
            if mode.constructs() {
                vals.push(Value::Null);
            }
        } else {
            let v = read_inline_body(&f.ty, buf, pos, mode)?; // advance in both modes
            if mode.constructs() {
                vals.push(v);
            }
        }
    }
    if !mode.constructs() {
        return Ok(Value::Null);
    }
    Ok(Value::Composite(vals))
}

/// The present-value body of a **scalar** (after a `0x00` tag): a fixed-width integer, a varint
/// length + UTF-8 bytes for `text`, a single `bool-byte`, the decimal body, etc.
/// (spec/fileformat/format.md *Value codec*).
fn read_inline_scalar(
    ty: ScalarType,
    buf: &[u8],
    pos: &mut usize,
    mode: DecodeMode,
) -> Result<Value> {
    match ty {
        ScalarType::Text | ScalarType::Bpchar => {
            let bytes = take_varbytes(buf, pos)?;
            if !mode.constructs() {
                return Ok(Value::Null); // skip: no alloc, no UTF-8 validation (lazy-record.md §6)
            }
            let s =
                String::from_utf8(bytes.to_vec()).map_err(|_| corrupt("non-UTF-8 text value"))?;
            Ok(if ty.is_bpchar() {
                Value::Bpchar(s)
            } else {
                Value::Text(s)
            })
        }
        ScalarType::Bool => {
            // Fixed-width (1 byte) — decoded eagerly even on the lazy path (§6); the validity check is
            // cheap and harmless in either mode.
            match read_u8(buf, pos)? {
                0x00 => Ok(Value::Bool(false)),
                0x01 => Ok(Value::Bool(true)),
                _ => Err(corrupt("invalid boolean value byte")),
            }
        }
        ScalarType::Decimal => decode_decimal_body(buf, pos, mode),
        ScalarType::CarrierVarbytes => {
            let bytes = take_varbytes(buf, pos)?;
            if !mode.constructs() {
                return Ok(Value::Null); // skip: no alloc
            }
            Ok(Value::Bytea(bytes.to_vec()))
        }
        ScalarType::CarrierJsonb => {
            // jsonb: the self-delimiting tagged-node tree (spec/design/json.md §2).
            let node = decode_jsonb_body(buf, pos, mode)?;
            if !mode.constructs() {
                return Ok(Value::Null); // skip: tree walked, not built
            }
            Ok(Value::Jsonb(node))
        }
        // A bytes(n) use decodes through read_host_inline (its entry and width are the use's).
        ScalarType::CarrierBytes => unreachable!("a bytes(n) use decodes through read_host_inline"),
        ScalarType::Float64 => {
            // 8 IEEE bytes, big-endian; the stored bits are preserved verbatim (spec/design/float.md
            // §10).
            let b: [u8; 8] = take(buf, pos, 8)?
                .try_into()
                .map_err(|_| corrupt("invalid f64 length"))?;
            Ok(Value::Float64(f64::from_bits(u64::from_be_bytes(b))))
        }
        ScalarType::Float32 => {
            // 4 IEEE bytes, big-endian.
            let b: [u8; 4] = take(buf, pos, 4)?
                .try_into()
                .map_err(|_| corrupt("invalid f32 length"))?;
            Ok(Value::Float32(f32::from_bits(u32::from_be_bytes(b))))
        }
        ScalarType::CarrierInterval => {
            // The interval class's fixed 16-byte body: i32 months + i32 days + i64 micros,
            // big-endian (no sign-flip).
            let months = i32::from_be_bytes(
                take(buf, pos, 4)?
                    .try_into()
                    .map_err(|_| corrupt("invalid interval months"))?,
            );
            let days = i32::from_be_bytes(
                take(buf, pos, 4)?
                    .try_into()
                    .map_err(|_| corrupt("invalid interval days"))?,
            );
            let micros = i64::from_be_bytes(
                take(buf, pos, 8)?
                    .try_into()
                    .map_err(|_| corrupt("invalid interval micros"))?,
            );
            Ok(Value::Interval(Interval {
                months,
                days,
                micros,
            }))
        }
        ScalarType::Int16 | ScalarType::Int32 | ScalarType::Int64 => {
            let w = ty.width_bytes();
            let vb = take(buf, pos, w)?;
            Ok(Value::Int(decode_int(ty, vb)))
        }
    }
}

/// Decode a decimal value's body — `flags` (sign), `u16` scale, `u16` ndigits, then that many
/// base-10⁴ groups (spec/fileformat/format.md). Shared by the inline path and by external
/// reconstruction (a spilled decimal's chain payload is exactly this body — large-values.md §12).
fn decode_decimal_body(buf: &[u8], pos: &mut usize, mode: DecodeMode) -> Result<Value> {
    let flags = read_u8(buf, pos)?;
    let neg = flags & 1 != 0;
    let scale = read_u16(buf, pos)? as u32;
    let ndigits = read_u16(buf, pos)? as usize;
    if ndigits <= crate::decimal::SMALL_CODEC_GROUPS {
        // The usual case: fold the groups straight into the inline magnitude, with no list.
        let mut m: u128 = 0;
        for _ in 0..ndigits {
            let g = read_u16(buf, pos)?;
            if g > 9999 {
                return Err(corrupt("decimal digit group out of range"));
            }
            m = m * 10_000 + g as u128;
        }
        if !mode.constructs() {
            return Ok(Value::Null); // skip-mode placeholder (no Decimal built)
        }
        return Ok(Value::Decimal(Decimal::from_codec_small(neg, scale, m)));
    }
    let mut groups = if mode.constructs() {
        Vec::with_capacity(ndigits)
    } else {
        Vec::new()
    };
    for _ in 0..ndigits {
        let g = read_u16(buf, pos)?; // advance in both modes
        if g > 9999 {
            return Err(corrupt("decimal digit group out of range"));
        }
        if mode.constructs() {
            groups.push(g);
        }
    }
    if !mode.constructs() {
        return Ok(Value::Null); // skip-mode placeholder (no Decimal built)
    }
    Ok(Value::Decimal(Decimal::from_codec(neg, scale, &groups)))
}

/// Gather `len` bytes of an external value's payload by following its overflow chain from
/// `first` (spec/design/large-values.md §12): each page is `page_type 4`, carries `item_count`
/// payload bytes, and chains via `next_page` (`0` terminates). Every visited page is pushed to
/// `visited` (the free-list reachability walk). `fetch` returns a page's full block by index.
fn read_overflow_chain(
    first: PageRef,
    len: usize,
    fetch: &dyn Fn(PageRef) -> Result<Vec<u8>>,
    cap: Cap,
    visited: &mut Vec<u32>,
) -> Result<Vec<u8>> {
    read_overflow_payload(
        first,
        len,
        cap,
        Some(visited),
        &mut Vec::new(),
        |page, dst| {
            *dst = fetch(page)?;
            Ok(())
        },
        |bytes| Ok(bytes.into_owned()),
    )
}

/// Consume a single slab directly from the validated page.
/// For a longer chain gather each slab before the next read overwrites
/// the buffer. Only the reachability walk needs a list of page numbers.
pub(crate) fn read_overflow_payload<T>(
    first: PageRef,
    len: usize,
    cap: Cap,
    mut visited: Option<&mut Vec<u32>>,
    block: &mut Vec<u8>,
    mut fetch: impl FnMut(PageRef, &mut Vec<u8>) -> Result<()>,
    consume: impl FnOnce(Cow<'_, [u8]>) -> Result<T>,
) -> Result<T> {
    let mut out = Vec::new();
    let mut seen = HashSet::new();
    let mut p = first;
    while out.len() < len {
        if p.page == 0 {
            return Err(corrupt("overflow chain ended before the value length"));
        }
        // The first page id is already available without a hash table.
        if !out.is_empty() && (p.page == first.page || !seen.insert(p.page)) {
            return Err(corrupt("overflow chain revisits a page"));
        }
        if let Some(ids) = &mut visited {
            ids.push(p.page);
        }
        fetch(p, block)?;
        let page = parse_page(block)?;
        if page.page_type != PAGE_OVERFLOW {
            return Err(corrupt("expected an overflow page"));
        }
        let (next, slab) = chain_content(&page, cap)?;
        let take = page.item_count as usize;
        if take == 0 || take > slab.len() || take > len - out.len() {
            return Err(corrupt("overflow page slab out of range"));
        }
        if out.is_empty() {
            if take == len {
                return consume(Cow::Borrowed(&slab[..take]));
            }
            out.reserve_exact(len.min(DECODE_PREALLOC_CAP));
        }
        out.extend_from_slice(&slab[..take]);
        p = next;
    }
    consume(Cow::Owned(out))
}

fn decode_payload(bytes: Cow<'_, [u8]>, raw_len: Option<usize>) -> Result<Vec<u8>> {
    match raw_len {
        Some(raw) => crate::lz4::decompress(&bytes, raw),
        None => Ok(bytes.into_owned()),
    }
}

/// Read one value **lazily** (spec/design/large-values.md §14): inline-plain and NULL decode as
/// today, but an external/compressed form becomes an [`Unfetched`] reference holding exactly the
/// record's pointer fields — no chain read, no decompression. The scan layer resolves the
/// references for the columns a query touches ([`resolve_unfetched`]); a commit writes the rest from
/// their stored bytes, keeping their chains (large-values.md §15).
fn read_value_lazy(
    cols: &Arc<Vec<ColType>>,
    idx: usize,
    block: &Arc<Vec<u8>>,
    span_off: usize,
    buf: &[u8],
    cap: Cap,
    paging: &std::sync::Weak<SharedPaging>,
) -> Result<Value> {
    let ty = &cols[idx];
    let pos = &mut 0usize;
    // The deferred value's type handle, built only by an arm that defers: one `Arc` bump per
    // deferred value, none for a value that decodes here.
    let tyref = || crate::value::TypeRef::new(Arc::clone(cols), idx);
    match read_u8(buf, pos)? {
        // A present inline value (lazy-record.md §12, L3): a variable-length / structured body
        // (the `is_spillable` set — §6) is **deferred** as an `Unfetched::Inline` referencing the
        // shared block by `(off, len)` — **form (a), zero-copy** (§5a): the span is found by
        // walking its byte extent without constructing it (`inline_body_span`), then captured as an
        // `Arc` clone of `block` (a refcount bump, no copy). A fixed-width scalar is decoded eagerly
        // (deferring it buys nothing — §6). `resolve_unfetched` reconstructs a touched one from the
        // span, byte-identically (`read_inline_body` in `Construct` mode). `buf` is the value's
        // stored span, at `span_off` within `block` (the page, or a rebuilt packed-array region).
        0x00 => {
            if string_payload(ty) {
                // A leaf stores an inline string as the tag 0x05 and its bytes.
                return Err(corrupt(
                    "length-prefixed inline form on a string column of a leaf",
                ));
            }
            if is_spillable(ty) {
                let body_start = *pos;
                inline_body_span(ty, buf, pos)?; // advance the cursor past the body, no construction
                Ok(Value::Unfetched(Unfetched::Inline {
                    block: Arc::clone(block),
                    off: (span_off + body_start) as u32,
                    len: (*pos - body_start) as u32,
                    ty: tyref(),
                    bare: false,
                }))
            } else {
                read_inline_body(ty, buf, pos, DecodeMode::Construct)
            }
        }
        // An inline string stored without its length: the rest of the span is its content
        // (format.md "Leaf node"). Deferred like the 0x00 form, as a view of the page.
        TAG_INLINE_BARE => {
            if !string_payload(ty) {
                return Err(corrupt("bare inline form on a non-string column"));
            }
            Ok(Value::Unfetched(Unfetched::Inline {
                block: Arc::clone(block),
                off: (span_off + 1) as u32,
                len: (buf.len() - 1) as u32,
                ty: tyref(),
                bare: true,
            }))
        }
        0x01 => Ok(Value::Null),
        TAG_EXTERNAL => {
            let page = read_u32(buf, pos)?;
            let len = read_u32(buf, pos)?;
            let first = read_pointer_tag(buf, pos, page, cap)?;
            Ok(Value::Unfetched(Unfetched::External {
                first,
                len,
                ty: tyref(),
                paging: crate::value::PagerRef(paging.clone()),
                buffered: false,
            }))
        }
        TAG_INLINE_COMP => {
            let raw_len = read_u32(buf, pos)?;
            let comp_len = read_u16(buf, pos)? as usize;
            let comp = take(buf, pos, comp_len)?.to_vec();
            Ok(Value::Unfetched(Unfetched::InlineComp {
                comp,
                raw_len,
                ty: tyref(),
                buffered: false,
            }))
        }
        TAG_EXTERNAL_COMP => {
            let page = read_u32(buf, pos)?;
            let stored_len = read_u32(buf, pos)?;
            let raw_len = read_u32(buf, pos)?;
            let first = read_pointer_tag(buf, pos, page, cap)?;
            Ok(Value::Unfetched(Unfetched::ExternalComp {
                first,
                stored_len,
                raw_len,
                ty: tyref(),
                paging: crate::value::PagerRef(paging.clone()),
                buffered: false,
            }))
        }
        _ => Err(corrupt("invalid value presence tag")),
    }
}

/// Materialize an unfetched reference into its plain [`Value`] (spec/design/large-values.md
/// §14): gather the overflow chain through `fetch` for an external form, decompress a
/// compressed one, and reconstruct by column type. Decompression errors are `data_corrupted`,
/// surfaced only when the value is actually touched.
pub(crate) fn resolve_unfetched(
    ty: &ColType,
    u: &Unfetched,
    fetch: &dyn Fn(PageRef) -> Result<Vec<u8>>,
    cap: Cap,
) -> Result<Value> {
    resolve_with(ty, u, |first, len, raw| {
        read_overflow_payload(
            first,
            len,
            cap,
            None,
            &mut Vec::new(),
            |page, dst| {
                *dst = fetch(page)?;
                Ok(())
            },
            |bytes| decode_payload(bytes, raw),
        )
    })
}

pub(crate) fn resolve_paged(ty: &ColType, u: &Unfetched, paging: &SharedPaging) -> Result<Value> {
    resolve_with(ty, u, |first, len, raw| {
        paging.read_overflow(first, len, |bytes| decode_payload(bytes, raw))
    })
}

fn resolve_with(
    ty: &ColType,
    u: &Unfetched,
    read: impl FnOnce(PageRef, usize, Option<usize>) -> Result<Vec<u8>>,
) -> Result<Value> {
    match u {
        // Inline-deferred (lazy-record.md §5a, L3): the bytes are resident in the shared page block —
        // no chain read, no decompression. Re-run the decoder over the captured span
        // `block[off .. off + len]` in `Construct` mode; it must consume exactly the span (the
        // zero-drift invariant of §6, debug-checked here).
        Unfetched::Inline {
            block,
            off,
            len,
            bare,
            ..
        } => {
            let body = &block[*off as usize..*off as usize + *len as usize];
            if *bare {
                // A string read from a leaf: the body is its content.
                return value_from_payload(ty, body.to_vec());
            }
            let mut p = 0;
            let v = read_inline_body(ty, body, &mut p, DecodeMode::Construct)?;
            debug_assert_eq!(p, body.len(), "inline deferral span over/under-consumed");
            Ok(v)
        }
        Unfetched::External { first, len, .. } => {
            let payload = read(*first, *len as usize, None)?;
            value_from_payload(ty, payload)
        }
        Unfetched::InlineComp { comp, raw_len, .. } => {
            let payload = crate::lz4::decompress(comp, *raw_len as usize)?;
            value_from_payload(ty, payload)
        }
        Unfetched::ExternalComp {
            first,
            stored_len,
            raw_len,
            ..
        } => {
            let payload = read(*first, *stored_len as usize, Some(*raw_len as usize))?;
            value_from_payload(ty, payload)
        }
    }
}

/// Resolve a deferred value **from its own carried handles** — the B4 demand-fault backstop
/// (bplus-reshape.md §5/§6): the evaluator's column access calls this when the static touched set
/// missed a value, so a prediction miss is a deterministic on-demand fetch — never a NULL-fold,
/// never wrong rows. The fetch is deliberately **unmetered** (metering it would make cost depend
/// on prediction quality rather than the spec'd static set — §6); the touched set stays the cost
/// basis + prefetch hint. A spill-run-file reload carries sentinel handles (`spill.rs` — it rides
/// the sort output unread by contract), so touching one stays the loud pre-B4 poison.
pub(crate) fn resolve_unfetched_self(u: &Unfetched) -> Result<Value> {
    let (tyref, paging) = match u {
        Unfetched::Inline { ty, .. } | Unfetched::InlineComp { ty, .. } => (ty, None),
        Unfetched::External { ty, paging, .. } | Unfetched::ExternalComp { ty, paging, .. } => {
            (ty, Some(paging))
        }
    };
    if tyref.is_sentinel() {
        panic!("BUG: unfetched large value escaped the storage layer (spill pass-through)");
    }
    let ty = tyref.ty();
    match paging {
        // Inline forms own their bytes — no pager involved.
        None => {
            let fetch = |_p: PageRef| -> Result<Vec<u8>> {
                unreachable!("an inline deferred value reads no overflow pages")
            };
            resolve_unfetched(ty, u, &fetch, Cap { c: 0, tag: 0 })
        }
        Some(w) => {
            // A deferred external value is reachable only through a snapshot whose stores hold the
            // paging `Arc`, so the upgrade cannot fail while the value is observable.
            let paging =
                w.0.upgrade()
                    .expect("a deferred value's database outlives it");
            resolve_paged(ty, u, &paging)
        }
    }
}

/// The page indices of the overflow chain carrying `len` payload bytes from `first`, following
/// `next_page` hops and reading **headers only** — no payload assembly, no decompression
/// (spec/design/large-values.md §14). The open-time reachability walk marks live chains with
/// this, so opening a file never materializes its large values.
pub(crate) fn chain_pages(
    first: PageRef,
    len: usize,
    fetch: &dyn Fn(PageRef) -> Result<Vec<u8>>,
    cap: Cap,
) -> Result<Vec<u32>> {
    let mut out = Vec::new();
    let mut seen = HashSet::new();
    let mut gathered = 0usize;
    let mut p = first;
    while gathered < len {
        if p.page == 0 {
            return Err(corrupt("overflow chain ended before the value length"));
        }
        if !seen.insert(p.page) {
            return Err(corrupt("overflow chain revisits a page"));
        }
        out.push(p.page);
        let block = fetch(p)?;
        let page = parse_page(&block)?;
        if page.page_type != PAGE_OVERFLOW {
            return Err(corrupt("expected an overflow page"));
        }
        let (next, slab) = chain_content(&page, cap)?;
        let take = page.item_count as usize;
        if take == 0 || take > slab.len() || gathered + take > len {
            return Err(corrupt("overflow page slab out of range"));
        }
        gathered += take;
        p = next;
    }
    Ok(out)
}

/// Add the overflow chain pages a lazily-decoded row references to `reached` (the free-list
/// reachability walk), via the header-only [`chain_pages`] hop.
fn mark_chains(
    row: &[Value],
    fetch: &dyn Fn(PageRef) -> Result<Vec<u8>>,
    cap: Cap,
    reached: &mut HashSet<u32>,
) -> Result<()> {
    for v in row {
        if let Value::Unfetched(u) = v {
            match u {
                Unfetched::External { first, len, .. } => {
                    reached.extend(chain_pages(*first, *len as usize, fetch, cap)?);
                }
                Unfetched::ExternalComp {
                    first, stored_len, ..
                } => {
                    reached.extend(chain_pages(*first, *stored_len as usize, fetch, cap)?);
                }
                Unfetched::InlineComp { .. } => {}
                // Inline-deferred values are resident in the record — no chain to mark.
                Unfetched::Inline { .. } => {}
            }
        }
    }
    Ok(())
}

/// The tag that ends an external value's pointer in `cap`'s layout (encrypted.md §2), after its
/// `u32` fields: a bound reference to the chain's first page.
fn read_pointer_tag(buf: &[u8], pos: &mut usize, page: u32, cap: Cap) -> Result<PageRef> {
    let mut tag = crate::crypto::NO_TAG;
    tag[..cap.tag].copy_from_slice(take(buf, pos, cap.tag)?);
    Ok(PageRef { page, tag })
}

/// Bounds the recursion of the on-disk tree walks (the root is depth 1). A tree only grows a level
/// when its root splits, so a tree the engine writes stays far shallower than this; a deeper chain
/// is misdirected pointers, and following it could overflow the native stack before a seen set
/// caught a repeat.
pub(crate) const MAX_TREE_DEPTH: usize = 256;

/// Bounds a capacity hint taken from a stored length or count. The stored value is only validated
/// as the bytes behind it are read, so trusting it up front would let one corrupt field size an
/// allocation of gigabytes (an abort, not an error); past the cap, buffers grow as the data arrives.
pub(crate) const DECODE_PREALLOC_CAP: usize = 1 << 16;

// --- bounds-checked big-endian readers over a payload cursor ---

fn take<'a>(buf: &'a [u8], pos: &mut usize, n: usize) -> Result<&'a [u8]> {
    // `n` may be a stored length up to u64::MAX (a jsonb varint), so the bound must not overflow.
    if n > buf.len().saturating_sub(*pos) {
        return Err(corrupt("unexpected end of page data"));
    }
    let s = &buf[*pos..*pos + n];
    *pos += n;
    Ok(s)
}

fn read_u8(buf: &[u8], pos: &mut usize) -> Result<u8> {
    Ok(take(buf, pos, 1)?[0])
}

fn read_u16(buf: &[u8], pos: &mut usize) -> Result<u16> {
    let s = take(buf, pos, 2)?;
    Ok(u16::from_be_bytes([s[0], s[1]]))
}

fn read_u32(buf: &[u8], pos: &mut usize) -> Result<u32> {
    let s = take(buf, pos, 4)?;
    Ok(u32::from_be_bytes([s[0], s[1], s[2], s[3]]))
}

fn read_u32_at(buf: &[u8], at: usize) -> Result<u32> {
    if at + 4 > buf.len() {
        return Err(corrupt("truncated header"));
    }
    Ok(u32::from_be_bytes([
        buf[at],
        buf[at + 1],
        buf[at + 2],
        buf[at + 3],
    ]))
}

fn read_string(buf: &[u8], pos: &mut usize) -> Result<String> {
    let len = read_u16(buf, pos)? as usize;
    let bytes = take(buf, pos, len)?.to_vec();
    String::from_utf8(bytes).map_err(|_| corrupt("non-UTF-8 name"))
}

/// A function parameter's flags (format.md *Function entry*, v76).
const FUNC_PARAM_VARIADIC: u8 = 1 << 0;
const FUNC_PARAM_NAMED: u8 = 1 << 1;
const FUNC_PARAM_HAS_DEFAULT: u8 = 1 << 2;

/// The returns byte of a function entry (format.md *Function entry*, v79, v80): what the result
/// field names — RETURNS type, RETURNS SETOF type (the result may be `record`), RETURNS TABLE (the
/// result empty, the columns follow) or RETURNS type WINDOW.
const FUNC_RETURNS_VALUE: u8 = 0;
const FUNC_RETURNS_SETOF: u8 = 1;
const FUNC_RETURNS_TABLE: u8 = 2;
const FUNC_RETURNS_WINDOW: u8 = 3;

/// A function entry's body (format.md *Function entry*, v76, v79, v80): the name, the parameter
/// count, each parameter (a flags byte, its name when named, its type, its DEFAULT text when it has
/// one), the result type, the returns byte and, for RETURNS TABLE, the column count and each
/// column's name and type, the kernel's name and the kernel's version.
pub(crate) fn func_entry_body(d: &crate::executor::FuncDef) -> Vec<u8> {
    let mut out = Vec::new();
    push_string(&mut out, &d.name);
    out.extend_from_slice(&(d.params.len() as u16).to_be_bytes());
    for p in &d.params {
        let mut flags = 0u8;
        if p.variadic {
            flags |= FUNC_PARAM_VARIADIC;
        }
        if !p.name.is_empty() {
            flags |= FUNC_PARAM_NAMED;
        }
        if p.default.is_some() {
            flags |= FUNC_PARAM_HAS_DEFAULT;
        }
        out.push(flags);
        if !p.name.is_empty() {
            push_string(&mut out, &p.name);
        }
        push_string(&mut out, &p.ty);
        if let Some(def) = &p.default {
            push_string(&mut out, &def.text);
        }
    }
    push_string(&mut out, &d.result);
    match &d.columns {
        Some(cols) => {
            out.push(FUNC_RETURNS_TABLE);
            out.extend_from_slice(&(cols.len() as u16).to_be_bytes());
            for c in cols {
                push_string(&mut out, &c.name);
                push_string(&mut out, &c.ty);
            }
        }
        None if d.set => out.push(FUNC_RETURNS_SETOF),
        None if d.window => out.push(FUNC_RETURNS_WINDOW),
        None => out.push(FUNC_RETURNS_VALUE),
    }
    push_string(&mut out, &d.kernel);
    out.extend_from_slice(&d.version.to_be_bytes());
    out
}

/// Decode the function entry keyed `key` (XX001 for a body that does not decode, unknown flag
/// bits, an empty parameter name, a default that does not parse, or a key that is not the
/// definition's).
pub(crate) fn decode_func_entry(key: &str, body: &[u8]) -> Result<crate::executor::FuncDef> {
    let mut pos = 0usize;
    let name = read_string(body, &mut pos)?;
    let n = read_u16(body, &mut pos)?;
    let mut params = Vec::with_capacity(n as usize);
    for _ in 0..n {
        let flags = read_u8(body, &mut pos)?;
        if flags & !(FUNC_PARAM_VARIADIC | FUNC_PARAM_NAMED | FUNC_PARAM_HAS_DEFAULT) != 0 {
            return Err(corrupt("a function parameter has unknown flag bits"));
        }
        let mut pname = String::new();
        if flags & FUNC_PARAM_NAMED != 0 {
            pname = read_string(body, &mut pos)?;
            if pname.is_empty() {
                return Err(corrupt("a function parameter's name is empty"));
            }
        }
        let ty = read_string(body, &mut pos)?;
        let mut default = None;
        if flags & FUNC_PARAM_HAS_DEFAULT != 0 {
            let text = read_string(body, &mut pos)?;
            let expr = crate::parser::parse_expression(&text)
                .map_err(|_| corrupt("a function parameter's default does not parse"))?;
            default = Some(crate::ast::DefaultDef { expr, text });
        }
        params.push(crate::executor::FuncParam {
            name: pname,
            ty,
            variadic: flags & FUNC_PARAM_VARIADIC != 0,
            default,
        });
    }
    let result = read_string(body, &mut pos)?;
    let returns = read_u8(body, &mut pos)?;
    let (set, window, columns) = match returns {
        FUNC_RETURNS_VALUE | FUNC_RETURNS_SETOF | FUNC_RETURNS_WINDOW => {
            if result.is_empty() {
                return Err(corrupt("a function entry has no result type"));
            }
            (
                returns == FUNC_RETURNS_SETOF,
                returns == FUNC_RETURNS_WINDOW,
                None,
            )
        }
        FUNC_RETURNS_TABLE => {
            if !result.is_empty() {
                return Err(corrupt(
                    "a RETURNS TABLE function entry names a result type",
                ));
            }
            let nc = read_u16(body, &mut pos)?;
            if nc == 0 {
                return Err(corrupt("a RETURNS TABLE function entry has no column"));
            }
            let mut cols = Vec::with_capacity(nc as usize);
            for _ in 0..nc {
                let cname = read_string(body, &mut pos)?;
                let ty = read_string(body, &mut pos)?;
                if cname.is_empty() {
                    return Err(corrupt("a RETURNS TABLE column's name is empty"));
                }
                cols.push(crate::executor::FuncParam {
                    name: cname,
                    ty,
                    variadic: false,
                    default: None,
                });
            }
            (true, false, Some(cols))
        }
        _ => return Err(corrupt("a function entry's returns byte is unknown")),
    };
    let kernel = read_string(body, &mut pos)?;
    let version = read_u32(body, &mut pos)?;
    if pos != body.len() {
        return Err(corrupt(
            "a function entry's body is not the length its fields give",
        ));
    }
    let d = crate::executor::FuncDef {
        name,
        params,
        result,
        set,
        columns,
        window,
        kernel,
        version,
    };
    if d.key() != key {
        return Err(corrupt(
            "a function entry's key is not its definition's name and argument types",
        ));
    }
    Ok(d)
}

/// Add the function definitions a load read, once every type is: each type a signature names must
/// exist (XX001 otherwise). The kernel is not looked for — a file opens without its kernels
/// (builtin-registration.md D12 item 3).
fn install_loaded_functions(snap: &mut Snapshot, entries: &[CatEntry]) -> Result<()> {
    for e in entries {
        let (_, key, _) = catalog_tree::cat_split_key(&e.key)?;
        let body = e.body.as_deref().unwrap_or(&[]);
        let d = decode_func_entry(&key, body)?;
        if snap.bound_signature(&d).is_err() {
            return Err(corrupt(&format!(
                "function {} names a type the file does not hold",
                d.display()
            )));
        }
        snap.put_function(d);
    }
    Ok(())
}

/// An aggregate entry's flag bits (format.md *Aggregate entry*, v77–v78): the initial condition
/// follows; the moving implementation (msfunc, minvfunc, mstype, mfinalfunc) follows; the moving
/// initial condition follows (only with the moving bit); the combine function follows.
const AGG_HAS_INITCOND: u8 = 1 << 0;
const AGG_HAS_MOVING: u8 = 1 << 1;
const AGG_HAS_MINITCOND: u8 = 1 << 2;
const AGG_HAS_COMBINE: u8 = 1 << 3;
/// An ordered-set aggregate: a u16 direct_count follows, last (v81).
const AGG_ORDERED_SET: u8 = 1 << 4;
/// HYPOTHETICAL (needs `AGG_ORDERED_SET`, v81).
const AGG_HYPOTHETICAL: u8 = 1 << 5;
/// FINALFUNC_EXTRA (v81).
const AGG_FINAL_EXTRA: u8 = 1 << 6;
/// KERNEL (v82): the kernel's name follows the flags, the entry's only part (sfunc, stype and
/// finalfunc empty, no other bit).
const AGG_KERNEL: u8 = 1 << 7;

/// An operator entry's body (format.md *Operator entry*, v77): the symbol, the left operand type
/// (empty for a prefix operator), the right operand type, the function's name, the commutator and
/// negator symbols (empty for none) and the restriction selectivity class (u8: 0 opaque, 1 match, 2
/// matching).
pub(crate) fn oper_entry_body(d: &crate::executor::OperDef) -> Vec<u8> {
    let mut out = Vec::new();
    push_string(&mut out, &d.name);
    push_string(&mut out, &d.left);
    push_string(&mut out, &d.right);
    push_string(&mut out, &d.function);
    push_string(&mut out, &d.commutator);
    push_string(&mut out, &d.negator);
    out.push(match d.restrict {
        crate::host_type::Selectivity::Opaque => 0,
        crate::host_type::Selectivity::Match => 1,
        crate::host_type::Selectivity::Matching => 2,
    });
    out
}

/// An aggregate entry's body (format.md *Aggregate entry*, v77–v78, v81–v82): the name, the argument
/// count (0 for name(*)) and types, the transition function's name, the state type, the final
/// function's name (empty for none), a flags byte (bit0 has_initcond, bit1 has_moving, bit2
/// has_minitcond, bit3 has_combinefunc, bit4 ordered_set, bit5 hypothetical, bit6 finalfunc_extra)
/// and, in this order, each part its bit announces: the initial condition's text (u32 length); the
/// moving transition, inverse transition, moving state type and moving final function (empty for
/// none); the moving initial condition's text (u32 length); the combine function's name; an
/// ordered-set aggregate's direct argument count (u16). A kernel aggregate (v82) has empty sfunc,
/// stype and finalfunc, flags bit 7 alone, and the kernel's name after the flags.
pub(crate) fn agg_entry_body(d: &crate::executor::AggDef) -> Vec<u8> {
    let mut out = Vec::new();
    push_string(&mut out, &d.name);
    out.extend_from_slice(&(d.args.len() as u16).to_be_bytes());
    for a in &d.args {
        push_string(&mut out, a);
    }
    if !d.kernel.is_empty() {
        push_string(&mut out, "");
        push_string(&mut out, "");
        push_string(&mut out, "");
        out.push(AGG_KERNEL);
        push_string(&mut out, &d.kernel);
        return out;
    }
    push_string(&mut out, &d.sfunc);
    push_string(&mut out, &d.stype);
    push_string(&mut out, &d.finalfunc);
    let mut flags = 0u8;
    if d.initcond.is_some() {
        flags |= AGG_HAS_INITCOND;
    }
    if !d.msfunc.is_empty() {
        flags |= AGG_HAS_MOVING;
    }
    if d.minitcond.is_some() {
        flags |= AGG_HAS_MINITCOND;
    }
    if !d.combinefunc.is_empty() {
        flags |= AGG_HAS_COMBINE;
    }
    if d.ordered_set {
        flags |= AGG_ORDERED_SET;
    }
    if d.hypothetical {
        flags |= AGG_HYPOTHETICAL;
    }
    if d.final_extra {
        flags |= AGG_FINAL_EXTRA;
    }
    out.push(flags);
    if let Some(ic) = &d.initcond {
        out.extend_from_slice(&(ic.len() as u32).to_be_bytes());
        out.extend_from_slice(ic.as_bytes());
    }
    if !d.msfunc.is_empty() {
        for s in [&d.msfunc, &d.minvfunc, &d.mstype, &d.mfinalfunc] {
            push_string(&mut out, s);
        }
    }
    if let Some(ic) = &d.minitcond {
        out.extend_from_slice(&(ic.len() as u32).to_be_bytes());
        out.extend_from_slice(ic.as_bytes());
    }
    if !d.combinefunc.is_empty() {
        push_string(&mut out, &d.combinefunc);
    }
    if d.ordered_set {
        out.extend_from_slice(&(d.num_direct as u16).to_be_bytes());
    }
    out
}

/// A cast entry's body (format.md *Cast entry*, v77): the source and target types, the function's
/// name and the context (u8: 0 explicit, 1 assignment, 2 implicit).
pub(crate) fn cast_entry_body(d: &crate::executor::CastDef) -> Vec<u8> {
    let mut out = Vec::new();
    push_string(&mut out, &d.source);
    push_string(&mut out, &d.target);
    push_string(&mut out, &d.function);
    out.push(match d.context {
        crate::host_type::CastContext::Explicit => 0,
        crate::host_type::CastContext::Assignment => 1,
        crate::host_type::CastContext::Implicit => 2,
    });
    out
}

/// XX001 unless a definition entry's body was read to its end and its key is the definition's.
fn def_entry_end(what: &str, body: &[u8], pos: usize, key: &str, want: &str) -> Result<()> {
    if pos != body.len() {
        return Err(corrupt(&format!(
            "a {what} entry's body is not the length its fields give"
        )));
    }
    if key != want {
        return Err(corrupt(&format!(
            "a {what} entry's key is not its definition's"
        )));
    }
    Ok(())
}

/// Decode the operator entry keyed `key` (XX001 for a body that does not decode, an empty symbol,
/// right type or function, a selectivity class past 2, or a key that is not the definition's).
pub(crate) fn decode_oper_entry(key: &str, body: &[u8]) -> Result<crate::executor::OperDef> {
    let mut pos = 0usize;
    let mut f = Vec::with_capacity(6);
    for _ in 0..6 {
        f.push(read_string(body, &mut pos)?);
    }
    let restrict = read_u8(body, &mut pos)?;
    let mut f = f.into_iter();
    let mut next = || f.next().expect("six fields");
    let d = crate::executor::OperDef {
        name: next(),
        left: next(),
        right: next(),
        function: next(),
        commutator: next(),
        negator: next(),
        restrict: match restrict {
            0 => crate::host_type::Selectivity::Opaque,
            1 => crate::host_type::Selectivity::Match,
            2 => crate::host_type::Selectivity::Matching,
            _ => crate::host_type::Selectivity::Opaque,
        },
    };
    if d.name.is_empty() || d.right.is_empty() || d.function.is_empty() {
        return Err(corrupt(
            "an operator entry has an empty symbol, operand type or function",
        ));
    }
    if restrict > 2 {
        return Err(corrupt("an operator entry's selectivity class is unknown"));
    }
    def_entry_end("operator", body, pos, key, &d.key())?;
    Ok(d)
}

/// Decode the aggregate entry keyed `key` (XX001 for a body that does not decode, an empty name,
/// transition function or state type, unknown flag bits, a moving initial condition without a moving
/// implementation, an empty moving transition, inverse transition, moving state type or combine
/// function, or a key that is not the definition's; v82: a kernel aggregate with another part or an
/// empty kernel).
pub(crate) fn decode_agg_entry(key: &str, body: &[u8]) -> Result<crate::executor::AggDef> {
    let mut pos = 0usize;
    let name = read_string(body, &mut pos)?;
    let n = read_u16(body, &mut pos)?;
    let mut args = Vec::with_capacity(usize::from(n).min(64));
    for _ in 0..n {
        args.push(read_string(body, &mut pos)?);
    }
    let sfunc = read_string(body, &mut pos)?;
    let stype = read_string(body, &mut pos)?;
    let finalfunc = read_string(body, &mut pos)?;
    let flags = read_u8(body, &mut pos)?;
    if flags & AGG_KERNEL != 0 {
        // A kernel aggregate (v82): the kernel's name is its only part.
        if flags != AGG_KERNEL || !sfunc.is_empty() || !stype.is_empty() || !finalfunc.is_empty() {
            return Err(corrupt("a kernel aggregate entry has another part"));
        }
        let kernel = read_string(body, &mut pos)?;
        if name.is_empty() || kernel.is_empty() {
            return Err(corrupt("an aggregate entry has an empty name or kernel"));
        }
        let d = crate::executor::AggDef {
            name,
            args,
            kernel,
            ..crate::executor::AggDef::default()
        };
        def_entry_end("aggregate", body, pos, key, &d.key())?;
        return Ok(d);
    }
    if flags & AGG_HAS_MINITCOND != 0 && flags & AGG_HAS_MOVING == 0 {
        return Err(corrupt(
            "an aggregate entry has a moving initial condition without a moving implementation",
        ));
    }
    let initcond = if flags & AGG_HAS_INITCOND != 0 {
        Some(read_long_string(
            body,
            &mut pos,
            "aggregate initial condition",
        )?)
    } else {
        None
    };
    let mut d = crate::executor::AggDef {
        name,
        args,
        sfunc,
        stype,
        finalfunc,
        initcond,
        msfunc: String::new(),
        minvfunc: String::new(),
        mstype: String::new(),
        mfinalfunc: String::new(),
        minitcond: None,
        combinefunc: String::new(),
        ordered_set: false,
        num_direct: 0,
        hypothetical: flags & AGG_HYPOTHETICAL != 0,
        final_extra: flags & AGG_FINAL_EXTRA != 0,
        kernel: String::new(),
    };
    if flags & AGG_HAS_MOVING != 0 {
        d.msfunc = read_string(body, &mut pos)?;
        d.minvfunc = read_string(body, &mut pos)?;
        d.mstype = read_string(body, &mut pos)?;
        d.mfinalfunc = read_string(body, &mut pos)?;
        if d.msfunc.is_empty() || d.minvfunc.is_empty() || d.mstype.is_empty() {
            return Err(corrupt(
                "an aggregate entry has an empty moving transition, inverse transition or moving state type",
            ));
        }
    }
    if flags & AGG_HAS_MINITCOND != 0 {
        d.minitcond = Some(read_long_string(
            body,
            &mut pos,
            "aggregate moving initial condition",
        )?);
    }
    if flags & AGG_HAS_COMBINE != 0 {
        d.combinefunc = read_string(body, &mut pos)?;
        if d.combinefunc.is_empty() {
            return Err(corrupt("an aggregate entry has an empty combine function"));
        }
    }
    if flags & AGG_ORDERED_SET != 0 {
        d.ordered_set = true;
        d.num_direct = usize::from(read_u16(body, &mut pos)?);
        if d.num_direct >= d.args.len() {
            return Err(corrupt(
                "an ordered-set aggregate entry has no aggregated argument",
            ));
        }
        if flags & AGG_HAS_MOVING != 0 {
            return Err(corrupt(
                "an ordered-set aggregate entry has a moving implementation",
            ));
        }
    }
    if d.hypothetical {
        let nd = d.num_direct;
        let nagg = d.args.len() - nd;
        let ok = d.ordered_set
            && nd >= nagg
            && (0..nagg).all(|i| d.args[nd - nagg + i] == d.args[nd + i]);
        if !ok {
            return Err(corrupt(
                "a hypothetical-set aggregate entry's direct arguments do not match its aggregated arguments",
            ));
        }
    }
    if d.name.is_empty() || d.sfunc.is_empty() || d.stype.is_empty() {
        return Err(corrupt(
            "an aggregate entry has an empty name, transition function or state type",
        ));
    }
    def_entry_end("aggregate", body, pos, key, &d.key())?;
    Ok(d)
}

/// Decode the cast entry keyed `key` (XX001 for a body that does not decode, an empty type or
/// function, a context past 2, or a key that is not the definition's).
pub(crate) fn decode_cast_entry(key: &str, body: &[u8]) -> Result<crate::executor::CastDef> {
    let mut pos = 0usize;
    let source = read_string(body, &mut pos)?;
    let target = read_string(body, &mut pos)?;
    let function = read_string(body, &mut pos)?;
    let ctx = read_u8(body, &mut pos)?;
    let d = crate::executor::CastDef {
        source,
        target,
        function,
        context: match ctx {
            1 => crate::host_type::CastContext::Assignment,
            2 => crate::host_type::CastContext::Implicit,
            _ => crate::host_type::CastContext::Explicit,
        },
    };
    if d.source.is_empty() || d.target.is_empty() || d.function.is_empty() {
        return Err(corrupt("a cast entry has an empty type or function"));
    }
    if ctx > 2 {
        return Err(corrupt("a cast entry's context is unknown"));
    }
    def_entry_end("cast", body, pos, key, &d.key())?;
    Ok(d)
}

/// Add the operator, aggregate and cast definitions a load read, after the function definitions:
/// each type a definition names must exist in the file or the environment (XX001 otherwise). The
/// functions are not looked for — a definition whose function the environment lacks is left out
/// of the database's registry view, as a function whose kernel is missing is unavailable
/// (builtin-registration.md D12 item 7).
fn install_loaded_definitions(snap: &mut Snapshot, entries: &[CatEntry]) -> Result<()> {
    let known = |snap: &Snapshot, what: &str, types: &[&str]| -> Result<()> {
        for t in types {
            if t.is_empty() {
                continue;
            }
            if snap.func_type(t).is_err() {
                return Err(corrupt(&format!(
                    "{what} names a type the file does not hold: {t}"
                )));
            }
        }
        Ok(())
    };
    for e in entries {
        let (group, key, _) = catalog_tree::cat_split_key(&e.key)?;
        let body = e.body.as_deref().unwrap_or(&[]);
        match group {
            catalog_tree::CAT_GROUP_OPERATOR => {
                let d = decode_oper_entry(&key, body)?;
                known(
                    snap,
                    &format!("operator {}", d.display()),
                    &[&d.left, &d.right],
                )?;
                snap.install_operator(key, d);
            }
            catalog_tree::CAT_GROUP_AGGREGATE => {
                let d = decode_agg_entry(&key, body)?;
                let mut types: Vec<&str> = vec![&d.stype];
                types.extend(d.args.iter().map(String::as_str));
                known(snap, &format!("aggregate {}", d.display()), &types)?;
                snap.install_aggregate(key, d);
            }
            catalog_tree::CAT_GROUP_CAST => {
                let d = decode_cast_entry(&key, body)?;
                known(snap, &d.display(), &[&d.source, &d.target])?;
                snap.install_cast(key, d);
            }
            _ => {}
        }
    }
    snap.bump_cat_gen();
    Ok(())
}

/// A catalog entry the load decodes before building anything, so its type references are resolved
/// against the whole type directory first (format.md *Load*).
enum Predecoded {
    Table(Table),
    Composite(crate::catalog::CompositeType),
    Domain(crate::catalog::DomainType),
}

/// Write the v31 host-function dependency list (spec/design/extensibility.md §8.1), shared by an index
/// (v31) and a CHECK (v35, §7.1.3): `u16 dep_count`, then per dependency `name ‖ u16 arg_count ‖ arg
/// type references ‖ result type reference ‖ component_id ‖ u32 semantic_version`; each reference is
/// a v74 *Type reference* with typmod −1. The caller has already sorted `deps` by `(name, arg-type
/// names)` (layout-classes.md §13.8 item 11 (f)).
fn push_host_deps(out: &mut Vec<u8>, w: DirWriter, deps: &[HostFuncDep]) {
    out.extend_from_slice(&(deps.len() as u16).to_be_bytes());
    for dep in deps {
        push_string(out, &dep.name);
        out.extend_from_slice(&(dep.arg_types.len() as u16).to_be_bytes());
        for (i, a) in dep.arg_types.iter().enumerate() {
            match dep.arg_spellings.get(i).filter(|sp| !sp.is_empty()) {
                Some(sp) => push_slot_spelling(out, sp),
                None => w.sig_ref(out, a),
            }
        }
        if dep.result_spelling.is_empty() {
            w.sig_ref(out, &dep.result);
        } else {
            push_slot_spelling(out, &dep.result_spelling);
        }
        push_string(out, &dep.component_id);
        out.extend_from_slice(&dep.semantic_version.to_be_bytes());
        out.push(u8::from(dep.file));
        out.extend_from_slice(&(dep.roles.len() as u16).to_be_bytes());
        for role in &dep.roles {
            push_string(out, role);
        }
    }
}

/// Read a list [`push_host_deps`] wrote. An empty list is `XX001`: a flag bit announces it, so a
/// writer never emits a zero count.
fn read_host_deps(buf: &[u8], pos: &mut usize, ld: &mut TypeDirLoad) -> Result<Vec<HostFuncDep>> {
    let dep_count = read_u16(buf, pos)? as usize;
    if dep_count == 0 {
        return Err(corrupt(
            "a host-function dependency flag with an empty dependency list",
        ));
    }
    let mut deps = Vec::with_capacity(dep_count);
    for _ in 0..dep_count {
        let name = read_string(buf, pos)?;
        let ac = read_u16(buf, pos)? as usize;
        let mut arg_types = Vec::with_capacity(ac.min(64));
        let mut arg_spellings: Vec<String> = Vec::new();
        for m in 0..ac {
            let (st, spelling) = read_dep_type(buf, pos, ld)?;
            if !spelling.is_empty() && arg_spellings.is_empty() {
                arg_spellings = vec![String::new(); ac];
            }
            if !arg_spellings.is_empty() {
                arg_spellings[m] = spelling;
            }
            arg_types.push(st);
        }
        let (result, result_spelling) = read_dep_type(buf, pos, ld)?;
        let component_id = read_string(buf, pos)?;
        let semantic_version = read_u32(buf, pos)?;
        let file = match read_u8(buf, pos)? {
            0 => false,
            1 if !result_spelling.is_empty()
                && arg_spellings.len() == ac
                && arg_spellings.iter().all(|s| !s.is_empty()) =>
            {
                true
            }
            _ => {
                return Err(corrupt(
                    "invalid function dependency origin or SQL signature",
                ));
            }
        };
        let count = read_u16(buf, pos)?;
        if count == 0 {
            return Err(corrupt("empty function dependency roles"));
        }
        let mut roles = Vec::new();
        for _ in 0..count {
            let role = read_string(buf, pos)?;
            if (!role.is_empty()
                && role != crate::catalog::CAST_ROLE
                && !crate::lexer::is_operator_symbol(&role))
                || roles.last().is_some_and(|prev| prev >= &role)
            {
                return Err(corrupt("invalid or unordered function dependency roles"));
            }
            roles.push(role);
        }
        deps.push(HostFuncDep {
            file,
            roles,
            name,
            arg_types,
            arg_spellings,
            result,
            result_spelling,
            component_id,
            semantic_version,
        });
    }
    Ok(deps)
}

/// The code of a dependency's argument or result written as a generic signature's slot spelling,
/// `u16 len ‖ UTF-8` (format v85, builtin-registration.md §7 step 7b), beside code 26's type
/// reference.
const SLOT_SPELLING_REF: u8 = 27;

/// Write a code-27 slot spelling.
fn push_slot_spelling(out: &mut Vec<u8>, spelling: &str) {
    out.push(SLOT_SPELLING_REF);
    push_string(out, spelling);
}

/// Read one argument or result of a persisted dependency: a code-26 type reference (spelling `""`)
/// or a code-27 slot spelling (the type the placeholder). An empty spelling is `XX001`.
fn read_dep_type(
    buf: &[u8],
    pos: &mut usize,
    ld: &mut TypeDirLoad,
) -> Result<(crate::host_type::SigType, String)> {
    if buf.get(*pos) == Some(&SLOT_SPELLING_REF) {
        *pos += 1;
        let spelling = read_string(buf, pos)?;
        if spelling.is_empty() {
            return Err(corrupt(
                "an empty slot spelling in a host-function dependency",
            ));
        }
        return Ok((crate::executor::no_sig(), spelling));
    }
    Ok((ld.read_sig(buf, pos)?, String::new()))
}

/// Write a `u16`-length-prefixed UTF-8 string (the catalog's name/string encoding — the inverse of
/// `read_string`).
fn push_string(out: &mut Vec<u8>, s: &str) {
    out.extend_from_slice(&(s.len() as u16).to_be_bytes());
    out.extend_from_slice(s.as_bytes());
}

/// Read an 8-byte big-endian two's-complement i64 (the sequence-entry field encoding).
fn read_i64(buf: &[u8], pos: &mut usize) -> Result<i64> {
    let s = take(buf, pos, 8)?;
    Ok(i64::from_be_bytes([
        s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7],
    ]))
}

// --- the integrity check's page readers (spec/design/integrity-check.md §3) ------------------------

/// One B-tree page as the integrity walk reads it (integrity-check.md §3.2).
pub(crate) enum TreeRead {
    /// An interior node: its `N + 1` child pointers and `N` separators.
    Interior {
        children: Vec<PageRef>,
        seps: Vec<Vec<u8>>,
    },
    /// A leaf decoded for the tree's columns (served from the pool when resident).
    Leaf(Arc<Node>),
    /// A leaf page whose node structure does not decode for the tree's columns.
    LeafCorrupt(String),
    /// A verified page of another type.
    Other(u8),
}

/// Read the B-tree page `page` names for the integrity walk. With `pooled`, a leaf already resident
/// in the pool is served from it (it was verified when it was faulted); any other page is read
/// through the pager, and a leaf is decoded and admitted to the pool as a scan's fault would. The
/// catalog tree's walk passes `pooled` unset: its pages are re-read on every check
/// (integrity-check.md §3.1, §5.1). A page that fails its checksum or tag, or an interior that does
/// not decode, is `XX001`.
pub(crate) fn integrity_read_tree_page(
    paging: &Arc<SharedPaging>,
    page: PageRef,
    shape: &Arc<LeafShape>,
    pooled: bool,
) -> Result<TreeRead> {
    let leaf = |r: Result<Arc<Node>>| match r {
        Ok(node) => Ok(TreeRead::Leaf(node)),
        Err(e) if e.state() == SqlState::DataCorrupted => {
            Ok(TreeRead::LeafCorrupt(e.message().to_owned()))
        }
        Err(e) => Err(e),
    };
    if pooled && paging.leaf_resident(page.page) {
        return leaf(paging.fault_leaf(page, shape));
    }
    let block = paging.read_body(page)?;
    let page_type = parse_page(&block)?.page_type;
    match page_type {
        PAGE_INTERIOR => {
            let parsed = parse_page(&block)?;
            let n = parsed.item_count as usize;
            let payload = parsed.payload;
            let cap = paging.cap();
            if (cap.ptr() + 4) * n + cap.ptr() > payload.len() {
                return Err(corrupt("B-tree interior item count overruns page"));
            }
            let mut pos = 0usize;
            let mut children = Vec::with_capacity(n + 1);
            for _ in 0..=n {
                children.push(PageRef::read(payload, &mut pos, cap)?);
            }
            let seps = read_separators(payload, &mut pos, n)?;
            Ok(TreeRead::Interior { children, seps })
        }
        PAGE_LEAF if pooled => leaf(paging.fault_leaf_block(page, shape, block)),
        // Decoded from the bytes just read, and left out of the pool.
        PAGE_LEAF => leaf(
            decode_leaf_node(
                LeafBlock::Shared(Arc::new(block)),
                page,
                Arc::clone(shape),
                Arc::downgrade(paging),
                paging.cap(),
            )
            .map(Arc::new),
        ),
        t => Ok(TreeRead::Other(t)),
    }
}

/// A verified body page as the integrity check reads it: its header, its successor (a chain page's
/// bound successor, else the plain `next_page`), and its content — a chain page's bytes after the
/// successor tag, any other page's payload, within the page capacity `C`.
pub(crate) struct RawPage {
    pub(crate) page_type: u8,
    pub(crate) flags: u8,
    pub(crate) item_count: u32,
    pub(crate) next: PageRef,
    pub(crate) content: Vec<u8>,
}

/// Read and verify the body page `page` names (checksum or tag; `XX001` otherwise).
pub(crate) fn integrity_read_page(paging: &SharedPaging, page: PageRef) -> Result<RawPage> {
    let block = paging.read_body(page)?;
    let p = parse_page(&block)?;
    let cap = paging.cap();
    let (next, content) = if matches!(p.page_type, PAGE_OVERFLOW | PAGE_FREELIST) {
        let (next, content) = chain_content(&p, cap)?;
        (next, &content[..content.len().min(cap.chain())])
    } else {
        (
            PageRef::plain(p.next_page),
            &p.payload[..p.payload.len().min(cap.c)],
        )
    };
    Ok(RawPage {
        page_type: p.page_type,
        flags: p.flags,
        item_count: p.item_count,
        next,
        content: content.to_vec(),
    })
}

/// Read a bound page pointer in `cap`'s layout at `*pos` (the integrity check's GiST walk).
pub(crate) fn integrity_read_ptr(buf: &[u8], pos: &mut usize, cap: Cap) -> Result<PageRef> {
    PageRef::read(buf, pos, cap)
}

/// Where the integrity check finds a generation's free list (integrity-check.md §3.3).
pub(crate) enum IntegrityFree {
    /// The persisted chain (meta offset 28).
    Chain(PageRef),
    /// The handle's in-memory list (an in-memory database's commits persist none).
    List(Vec<u32>),
    /// Not known: the generation's meta no longer verifies.
    Unknown,
}

/// The generation an integrity check examines (integrity-check.md §3.1, §5.1): what its meta
/// records, and the findings about the meta and manifest themselves.
pub(crate) struct IntegrityGeneration {
    pub(crate) root: PageRef,
    pub(crate) page_count: u32,
    /// The live page count to check (meta offset 56), or `None` when there is none to check.
    pub(crate) live_pages: Option<u32>,
    pub(crate) free: IntegrityFree,
    /// The generation's manifest dependencies.
    pub(crate) protected: HashSet<u32>,
    /// `meta_invalid` / `manifest_page_mismatch` findings, each with its page.
    pub(crate) findings: Vec<(&'static str, u32)>,
    /// Deferral (deferred-interior.md §9.3): the generation's remap list, which its interior reads
    /// resolve through (empty for a slot that no longer verifies).
    pub(crate) remap: Arc<RemapState>,
}

/// The generation `txid` as its meta slot records it, re-verified: the slot's checksum (and in an
/// encrypted file its tag) and every page its manifest lists. `None` when neither slot holds `txid`
/// any more (later commits overwrote it); a slot that still claims `txid` but no longer verifies is a
/// `meta_invalid` finding, its fields read as stored, with no free list or live count to check.
pub(crate) fn integrity_generation(
    paging: &SharedPaging,
    txid: u64,
) -> Result<Option<IntegrityGeneration>> {
    use crate::integrity_kinds::{MANIFEST_PAGE_MISMATCH, META_INVALID};
    let (blocks, physical, trusts) = {
        let mut pg = paging.pager();
        (
            [pg.read_block(0)?, pg.read_block(1)?],
            pg.allocated_pages(),
            pg.trusts_meta(),
        )
    };
    let encrypted = paging.codec().is_some();
    let first = paging.cap().first_body();
    let claims =
        |b: &[u8]| b.len() >= 64 && u64::from_be_bytes(b[12..20].try_into().unwrap()) == txid;
    let mut claimed = None;
    for (slot, b) in blocks.iter().enumerate() {
        if !claims(b) {
            continue;
        }
        let Some(m) = parse_meta(b).filter(|m| (m.suite != 0) == encrypted) else {
            claimed.get_or_insert(slot);
            continue;
        };
        let mut findings = Vec::new();
        if let Some(codec) = paging.codec()
            && !trusts
        {
            let verified = match commit_manifest::chain_pages(b, |id| paging.pager().read_block(id))
            {
                Ok(chain) => codec.verify_meta(slot as u32, b, &chain).is_ok(),
                Err(e) if e.state() == SqlState::DataCorrupted => false,
                Err(e) => return Err(e),
            };
            if !verified {
                findings.push((META_INVALID, slot as u32));
            }
        }
        let protected = if trusts {
            HashSet::new()
        } else {
            // The stamp window, as recovery takes it (manifest-crc32.md §2.1): the other slot holds
            // the generation's durability floor when it is older. A later commit only ever writes a
            // newer txid there, so an older one is still the floor; a newer one (or a slot that does
            // not parse) leaves the floor unknown, and the CRC-32 is the only check.
            let window = match parse_meta(&blocks[slot ^ 1]) {
                Some(other) if other.txid < m.txid => commit_manifest::StampWindow {
                    floor: other.txid,
                    newest: m.txid,
                },
                _ => commit_manifest::StampWindow::NONE,
            };
            let (protected, bad) =
                commit_manifest::audit(b, physical, window, |id| paging.pager().read_block(id))?;
            findings.extend(bad.into_iter().map(|id| (MANIFEST_PAGE_MISMATCH, id)));
            protected
        };
        return Ok(Some(IntegrityGeneration {
            root: PageRef {
                page: m.root_page,
                tag: m.root_tag,
            },
            page_count: m.page_count,
            live_pages: Some(m.live_pages),
            free: IntegrityFree::Chain(PageRef {
                page: m.free_list_head,
                tag: m.free_list_tag,
            }),
            protected,
            findings,
            remap: Arc::clone(&m.remap),
        }));
    }
    let Some(slot) = claimed else {
        return Ok(None);
    };
    let b = &blocks[slot];
    let u32_at = |at: usize| u32::from_be_bytes(b[at..at + 4].try_into().unwrap());
    let mut tag = crate::crypto::NO_TAG;
    if encrypted && b.len() >= 80 {
        tag.copy_from_slice(&b[64..80]);
    }
    let pc = u32_at(24);
    Ok(Some(IntegrityGeneration {
        root: PageRef {
            page: u32_at(20),
            tag,
        },
        page_count: if pc > first && pc <= physical {
            pc
        } else {
            physical
        },
        live_pages: None,
        free: IntegrityFree::Unknown,
        protected: HashSet::new(),
        findings: vec![(META_INVALID, slot as u32)],
        remap: Arc::default(),
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{Outcome, execute};

    #[test]
    fn crc32_known_vector() {
        assert_eq!(crc32_ieee(b"123456789"), 0xCBF4_3926);
    }

    #[test]
    fn rowid_loads_only_last_leaf() {
        let mut db = Engine::new();
        execute(&mut db, "CREATE TABLE r (v i64)").unwrap();
        execute(
            &mut db,
            "INSERT INTO r SELECT g FROM generate_series(1,4096) g",
        )
        .unwrap();
        execute(&mut db, "DELETE FROM r WHERE v=1").unwrap();
        let mut loaded = Engine::from_image(&db.to_image(8192, 1).unwrap()).unwrap();
        assert_eq!(loaded.resident_leaves(), 1);
        // The maximum key equals the count after the delete.
        execute(&mut loaded, "INSERT INTO r VALUES (4097)").unwrap();
        assert_eq!(loaded.rows_in_key_order("r").unwrap().len(), 4096);
    }

    fn crc32_slow_update(mut crc: u32, data: &[u8]) -> u32 {
        for &byte in data {
            crc ^= u32::from(byte);
            for _ in 0..8 {
                let mask = (crc & 1).wrapping_neg();
                crc = (crc >> 1) ^ (CRC32_IEEE_POLYNOMIAL & mask);
            }
        }
        crc
    }

    fn crc32_slow(data: &[u8]) -> u32 {
        !crc32_slow_update(0xFFFF_FFFF, data)
    }

    #[test]
    fn crc32_backends_match_slow_oracle_and_compose() {
        let mut backing = vec![0u8; 16 + 65536];
        for (i, byte) in backing.iter_mut().enumerate() {
            *byte = ((i * 37 + i / 7 + 11) & 0xFF) as u8;
        }

        let mut lengths: Vec<usize> = (0..=257).collect();
        lengths.extend([1023, 4096, 8192, 65520, 65536]);
        for offset in 0..16 {
            for &len in &lengths {
                if offset + len > backing.len() {
                    continue;
                }
                let data = &backing[offset..offset + len];
                assert_eq!(!crc32_update(!0, data), crc32_ieee(data));
                assert_eq!(
                    crc32_ieee(data),
                    crc32_slow(data),
                    "offset={offset} len={len}"
                );
            }
        }

        let data = &backing[3..3 + 8192];
        let expected = crc32_ieee(data);
        for split in 0..=data.len() {
            let checksum = crc32_extend(crc32_extend(0, &data[..split]), &data[split..]);
            assert_eq!(checksum, expected, "split={split}");
        }
    }

    #[test]
    fn private_leaf_retains_dense_allocations_and_trims_sparse_ones() {
        // Fixed one-byte keys and the single directory offset of a key-only leaf.
        for n in [10u8, 228] {
            let mut payload = vec![LEAF_FLAG_FIXED_KEY, 0, 1];
            payload.extend(0..n);
            payload.extend_from_slice(&[0, n + 5]);
            let block = make_page(256, PAGE_LEAF, n.into(), 0, &payload);
            let detached = decode_leaf_node(
                LeafBlock::Window(&block),
                PageRef::plain(2),
                Arc::new(LeafShape::plain(vec![])),
                std::sync::Weak::new(),
                Cap::plain(256),
            )
            .unwrap();
            let detached = detached.packed.as_ref().unwrap();
            assert_eq!(detached.payload(), payload);
            assert_eq!(detached.block.capacity(), payload.len());
            assert_eq!(detached.held, detached.measure_held());
            let capacity = block.capacity();
            let node = decode_leaf_node(
                LeafBlock::Shared(Arc::new(block)),
                PageRef::plain(2),
                Arc::new(LeafShape::plain(vec![])),
                std::sync::Weak::new(),
                Cap::plain(256),
            )
            .unwrap();
            let leaf = node.packed.as_ref().unwrap();
            assert_eq!(leaf.block.capacity() == capacity, n == 228);
            assert_eq!(leaf.payload(), payload);
            assert_eq!(leaf.held, leaf.measure_held());
        }
    }

    #[test]
    fn page_crc_covers_both_spans_and_excludes_its_field() {
        let mut page = vec![0u8; 256];
        for (i, byte) in page.iter_mut().enumerate() {
            *byte = ((i * 29 + 7) & 0xFF) as u8;
        }
        let mut covered = Vec::with_capacity(page.len() - 4);
        covered.extend_from_slice(&page[..12]);
        covered.extend_from_slice(&page[PAGE_HEADER..]);
        let expected = crc32_ieee(&covered);
        assert_eq!(page_crc(&page), expected);

        let original = page_crc(&page);
        for byte in &mut page[12..PAGE_HEADER] {
            *byte ^= 0xFF;
        }
        assert_eq!(
            page_crc(&page),
            original,
            "stored checksum field must be excluded"
        );

        for offset in [0, 11, PAGE_HEADER, page.len() - 1] {
            let before = page_crc(&page);
            page[offset] ^= 0x80;
            assert_ne!(page_crc(&page), before, "protected offset {offset}");
            page[offset] ^= 0x80;
        }
    }

    #[test]
    fn collation_open_refuses_absent_reference() {
        // A file that references a collation NO loaded bundle provides is the graded verdict's
        // legible refusal (spec/design/collation.md §12, slice 2d): decoding the reference entry
        // fails with XX002 (collation_version_mismatch) naming it + its version, rather than the old
        // bare 42704. "zz-absent-collation" is never in any bundle, so the empty environment serves
        // (no bundle load needed). A *version-skewed* collation, by
        // contrast, decodes fine and is enforced read-only at write time (executor skew_tests).
        let coll = Collation {
            name: "zz-absent-collation".to_string(),
            unicode_version: "17.0.0".to_string(),
            cldr_version: "48".to_string(),
            description: String::new(),
            singles: Vec::new(),
            contractions: Vec::new(),
        };
        let bytes = collation_entry_bytes(&coll, false);
        let mut pos = 0;
        let err = decode_collation_entry(&bytes, &mut pos, &crate::Environment::default())
            .expect_err("absent reference must refuse");
        assert_eq!(err.code(), "XX002");
        assert!(err.message().contains("zz-absent-collation"));
        assert!(err.message().contains("17.0.0/48"));
    }

    /// The 16-byte slot (format.md v61) is the 128-bit integer body — big-endian, sign bit flipped
    /// — and a negative scale's slot holds `value × 10^s`, read back at display scale 0.
    #[test]
    fn wide_and_negative_scale_decimal_slots() {
        let n38 = "9".repeat(38);
        for (digits, scale, neg, width, col_scale, u, render) in [
            (
                n38.as_str(),
                0u32,
                false,
                16u8,
                0i16,
                10i128.pow(38) - 1,
                n38.clone(),
            ),
            (
                n38.as_str(),
                10,
                true,
                16,
                10,
                -(10i128.pow(38) - 1),
                format!("-{}.{}", &n38[..28], &n38[28..]),
            ),
            (
                "18446744073709551616",
                0,
                true,
                16,
                0,
                -(1i128 << 64),
                "-18446744073709551616".to_string(),
            ),
            ("12300", 0, false, 2, -2, 123, "12300".to_string()),
            ("12", 5, true, 2, 5, -12, "-0.00012".to_string()),
            (
                "9999999999999999999999999000",
                0,
                true,
                16,
                -3,
                -(10i128.pow(25) - 1),
                "-9999999999999999999999999000".to_string(),
            ),
            ("0", 0, false, 16, -1000, 0, "0".to_string()),
        ] {
            let ct = ColType::FixedDecimal {
                width,
                scale: col_scale,
            };
            assert_eq!(fixed_value_width(&ct), Some(width as usize));
            let v = Value::Decimal(Decimal::from_digits_scale(neg, digits, scale));
            let enc = encode_value(&ct, &v);
            assert_eq!(enc[0], 0x00);
            assert_eq!(enc[1..], fixed_decimal_body(width, u).unwrap()[..]);
            assert_eq!(fixed_decimal_unscaled(&enc[1..]), u);
            let mut pos = 1;
            let back = read_inline_body(&ct, &enc, &mut pos, DecodeMode::Construct).unwrap();
            match back {
                Value::Decimal(d) => {
                    assert_eq!(d.render(), render);
                    assert_eq!(d.scale(), col_scale.max(0) as u32);
                }
                other => panic!("{other:?}"),
            }
        }
        // The 16-byte body: u = -1 is 7F FF … FF, u = 0 is 80 00 … 00.
        let minus_one = fixed_decimal_body(16, -1).unwrap();
        assert_eq!(minus_one[0], 0x7F);
        assert!(minus_one[1..].iter().all(|&b| b == 0xFF));
        let zero = fixed_decimal_body(16, 0).unwrap();
        assert_eq!(zero[0], 0x80);
        assert!(zero[1..].iter().all(|&b| b == 0));
        assert_eq!(
            fixed_decimal_unscaled(&fixed_decimal_body(16, i128::MIN).unwrap()),
            i128::MIN
        );
        assert_eq!(fixed_decimal_body(2, 1 << 15), None);
        assert_eq!(
            fixed_decimal_body(8, i128::from(i64::MIN)).map(|b| b.len()),
            Some(8)
        );
        // A 16-byte slot is never base plus offsets.
        assert!(!leaf_compact::for_eligible(&ColType::FixedDecimal {
            width: 16,
            scale: 2
        }));
        assert!(leaf_compact::for_eligible(&ColType::FixedDecimal {
            width: 8,
            scale: -2
        }));
    }

    /// A decimal_io host column's slot (format v89, builtin-registration.md §7 step 7f) is
    /// `numeric(p,s)`'s byte for byte — fixed-width, never spilled, base plus offsets at 2/4/8 bytes
    /// — and decodes to a host value of the column's type, an unregistered one's included.
    #[test]
    fn host_decimal_slot_is_numerics() {
        let layout = crate::host_type::HostLayout {
            dec_pack: true,
            ..crate::host_type::HostLayout::of_class(crate::layout_gen::LayoutClass::Decimal, 0)
        };
        let entry = crate::host_type::HostTypeEntry::placeholder(
            "money2",
            "test/dec",
            1,
            layout,
            "it is not registered",
        );
        for (width, scale, digits, dscale, neg) in [
            (2u8, 2i16, "1234", 2u32, true),
            (4, 3, "12345", 3, false),
            (8, 0, "999999999999999999", 0, true),
            (8, -2, "99800", 0, false),
            (16, 4, "99999999999999999999999999", 4, false),
        ] {
            let ht = ColType::Host(crate::host_type::HostUse {
                entry: entry.clone(),
                layout,
                slot: Some(crate::host_type::DecSlot { width, scale }),
            });
            let nt = ColType::FixedDecimal { width, scale };
            assert_eq!(fixed_value_width(&ht), fixed_value_width(&nt));
            assert!(!is_spillable(&ht));
            assert_eq!(
                leaf_compact::for_eligible(&ht),
                leaf_compact::for_eligible(&nt)
            );
            let d = Value::Decimal(Decimal::from_digits_scale(neg, digits, dscale));
            let h = crate::host_class_lanes::host_class_value_of(&entry, d.clone());
            let enc = encode_value(&ht, &h);
            assert_eq!(enc, encode_value(&nt, &d), "{width} {scale}");
            if leaf_compact::for_eligible(&nt) {
                assert_eq!(
                    leaf_compact::for_slot(&ht, width as usize, &h),
                    leaf_compact::for_slot(&nt, width as usize, &d)
                );
            }
            let back = read_inline_body(&ht, &enc, &mut 1, DecodeMode::Construct).unwrap();
            let want = read_inline_body(&nt, &enc, &mut 1, DecodeMode::Construct).unwrap();
            match &back {
                Value::Host(v) => {
                    assert_eq!(v.ty.name, "money2");
                    assert_eq!(v.carried().as_deref(), Some(&want));
                }
                other => panic!("{other:?}"),
            }
            // A value persisted outside a leaf takes the type's variable-width codec.
            assert_eq!(
                *ht.value_type(),
                ColType::Host(crate::host_type::HostUse::of(entry.clone()))
            );
        }
    }

    /// A fixed-width `numeric(p,s)` slot (format.md v51) is the unscaled integer's own integer
    /// body, read back at the column's scale; the column is fixed-width and never spills.
    #[test]
    fn fixed_decimal_slot_is_the_unscaled_integer_body() {
        let dec = |digits: &str, scale: u32, neg: bool| {
            Value::Decimal(Decimal::from_digits_scale(neg, digits, scale))
        };
        // The slot width is the decimal entry's rule from typmod to width (layout-classes.md
        // §13.7 7h item 2).
        let width_of = |precision: u16| {
            let rule = crate::host_type::decimal_entry().width_of_typmod.unwrap();
            rule(crate::executor::Typmod {
                decimal: Some(crate::types::DecimalTypmod {
                    precision,
                    scale: 0,
                }),
                ..crate::executor::Typmod::NONE
            })
        };
        for (precision, scale, int, digits, neg, u) in [
            (4u16, 2i16, ScalarType::Int16, "9999", false, 9999i64),
            (4, 2, ScalarType::Int16, "9999", true, -9999),
            (9, 0, ScalarType::Int32, "999999999", true, -999_999_999),
            (
                18,
                6,
                ScalarType::Int64,
                "999999999999999999",
                false,
                999_999_999_999_999_999,
            ),
            (10, 2, ScalarType::Int64, "0", false, 0),
        ] {
            let width = width_of(precision);
            let ct = ColType::FixedDecimal { width, scale };
            assert_eq!(fixed_value_width(&ct), Some(int.width_bytes()));
            assert!(!is_spillable(&ct));
            let v = dec(digits, scale as u32, neg);
            let enc = encode_value(&ct, &v);
            assert_eq!(
                enc[1..],
                fixed_decimal_body(width, i128::from(u)).unwrap()[..]
            );
            assert_eq!(enc, encode_value(&ColType::Scalar(int), &Value::Int(u)));
            let mut pos = 1;
            let back = read_inline_body(&ct, &enc, &mut pos, DecodeMode::Construct).unwrap();
            assert_eq!(pos, enc.len());
            match (&back, &v) {
                (Value::Decimal(a), Value::Decimal(b)) => {
                    assert_eq!(a.scale(), scale as u32);
                    assert_eq!(a.render(), b.render());
                }
                other => panic!("{other:?}"),
            }
        }
        // A value at a lower scale is the same slot: 1.5 in numeric(4,2) is 150.
        let ct = ColType::FixedDecimal { width: 2, scale: 2 };
        assert_eq!(
            encode_value(&ct, &dec("15", 1, false)),
            encode_value(&ColType::Scalar(ScalarType::Int16), &Value::Int(150))
        );
        assert_eq!(width_of(19), 16);
        assert_eq!(width_of(38), 16);
        assert_eq!(width_of(39), 0);
        assert_eq!(width_of(0), 0);
        // The codec is the slot's width and scale, so a leaf of one does not serve another.
        let shape = |ty: ColType| Arc::new(LeafShape::plain(vec![ty]));
        let a = shape(ColType::FixedDecimal { width: 8, scale: 2 });
        let b = shape(ColType::FixedDecimal { width: 8, scale: 4 });
        let c = shape(ColType::Scalar(ScalarType::Decimal));
        assert!(same_leaf_shape(
            &a,
            &shape(ColType::FixedDecimal { width: 8, scale: 2 })
        ));
        assert!(!same_leaf_shape(&a, &b));
        assert!(!same_leaf_shape(&a, &c));
    }

    /// The float value codec preserves the IEEE BITS verbatim for every value EXCEPT NaN — the sign
    /// bit of `-0.0`, ±Inf, and finite values all round-trip bit-for-bit — while a NaN is
    /// canonicalized to the single quiet pattern (`0x7FF8…000` / `0x7FC00000`) so a stored NaN is
    /// cross-core byte-identical (spec/design/float.md §10). Big-endian, fixed-width. The `-0 → +0`
    /// collapse is a comparison/key concern and is NOT applied by the codec.
    #[test]
    fn float_value_codec_round_trips_bits() {
        let mut sink = Vec::new();
        // f64 cases, compared by RAW BITS so -0 vs +0 and NaN payloads are distinguished.
        let f64s = [
            0.0f64,
            -0.0f64,
            1.5,
            -2.5,
            f64::INFINITY,
            f64::NEG_INFINITY,
            f64::NAN,
            f64::from_bits(0x7ff8_0000_0000_0001), // a NaN with a payload
            f64::MIN_POSITIVE,
            std::f64::consts::PI,
        ];
        for &x in &f64s {
            let enc = encode_value(&ColType::Scalar(ScalarType::Float64), &Value::Float64(x));
            // present tag + 8 IEEE bytes, big-endian, no length prefix. A NaN canonicalizes to the
            // single quiet pattern; every other value is verbatim.
            let want_bits = if x.is_nan() {
                0x7ff8_0000_0000_0000_u64
            } else {
                x.to_bits()
            };
            assert_eq!(
                enc.len(),
                1 + 8,
                "f64 body is 8 bytes behind the presence tag"
            );
            assert_eq!(enc[0], 0x00, "present tag");
            assert_eq!(
                &enc[1..],
                &want_bits.to_be_bytes(),
                "big-endian IEEE bytes (NaN canonicalized)"
            );
            let mut pos = 0usize;
            let got = read_value(
                &ColType::Scalar(ScalarType::Float64),
                &enc,
                &mut pos,
                None,
                &mut sink,
            )
            .unwrap();
            match got {
                Value::Float64(y) => assert_eq!(y.to_bits(), want_bits, "bits round-trip"),
                other => panic!("expected Float64, got {other:?}"),
            }
        }
        // f32 cases (4-byte body).
        let f32s = [
            0.0f32,
            -0.0f32,
            1.5,
            -2.5,
            f32::INFINITY,
            f32::NEG_INFINITY,
            f32::NAN,
            f32::from_bits(0x7fc0_0001),
        ];
        for &x in &f32s {
            let enc = encode_value(&ColType::Scalar(ScalarType::Float32), &Value::Float32(x));
            let want_bits = if x.is_nan() {
                0x7fc0_0000_u32
            } else {
                x.to_bits()
            };
            assert_eq!(
                enc.len(),
                1 + 4,
                "f32 body is 4 bytes behind the presence tag"
            );
            assert_eq!(&enc[1..], &want_bits.to_be_bytes());
            let mut pos = 0usize;
            let got = read_value(
                &ColType::Scalar(ScalarType::Float32),
                &enc,
                &mut pos,
                None,
                &mut sink,
            )
            .unwrap();
            match got {
                Value::Float32(y) => assert_eq!(y.to_bits(), want_bits),
                other => panic!("expected Float32, got {other:?}"),
            }
        }
        // NULL round-trips for both float widths (presence tag only).
        for ty in [ScalarType::Float32, ScalarType::Float64] {
            let ct = ColType::Scalar(ty);
            let enc = encode_value(&ct, &Value::Null);
            let mut pos = 0usize;
            assert!(matches!(
                read_value(&ct, &enc, &mut pos, None, &mut sink).unwrap(),
                Value::Null
            ));
        }
    }

    /// A float column written and re-read through the whole on-disk image (the cross-core
    /// round-trip path) preserves both finite and special values.
    #[test]
    fn float_table_in_memory_round_trip() {
        let mut db = Engine::new();
        for s in [
            "CREATE TABLE t (id i32 PRIMARY KEY, f f64, g f32)",
            "INSERT INTO t VALUES (1, 1.5, 2.5)",
            "INSERT INTO t VALUES (2, 0.0, 0.0)",
            "INSERT INTO t VALUES (3, 0.0, 0.0)",
            // INSERT VALUES takes only plain literals; the specials enter via an UPDATE whose RHS
            // is a typed-literal expression (the resolver path that admits `float '…'`).
            "UPDATE t SET f = float 'Infinity', g = real '-Infinity' WHERE id = 2",
            "UPDATE t SET f = float 'NaN' WHERE id = 3",
        ] {
            execute(&mut db, s).expect("setup");
        }
        let image = db.to_image(8192, 1).unwrap();
        let mut db2 = Engine::from_image(&image).expect("re-open");
        let out = execute(&mut db2, "SELECT id, f, g FROM t ORDER BY id").expect("query");
        let rows = match out {
            Outcome::Query { rows, .. } => rows,
            _ => panic!("expected query"),
        };
        assert_eq!(rows.len(), 3);
        // id=2 carries ±Infinity, id=3 carries NaN — they survive the image round trip.
        assert_eq!(rows[1][1].render(), "Infinity");
        assert_eq!(rows[1][2].render(), "-Infinity");
        assert_eq!(rows[2][1].render(), "NaN");
    }

    fn sample_db() -> Engine {
        let mut db = Engine::new();
        for s in [
            "CREATE TABLE t (id i32 PRIMARY KEY, v i16)",
            "INSERT INTO t VALUES (1, 10)",
            "INSERT INTO t VALUES (2, NULL)",
            "INSERT INTO t VALUES (3, 30)",
            "CREATE TABLE r (a i16, b i64)",
            "INSERT INTO r VALUES (7, 70)",
        ] {
            execute(&mut db, s).expect("setup");
        }
        db
    }

    #[test]
    fn serialize_is_deterministic() {
        let db = sample_db();
        assert_eq!(db.to_image(8192, 1).unwrap(), db.to_image(8192, 1).unwrap());
    }

    #[test]
    fn in_memory_round_trip() {
        let db = sample_db();
        let image = db.to_image(8192, 1).unwrap();
        let loaded = Engine::from_image(&image).unwrap();
        assert_eq!(loaded.to_image(8192, 1).unwrap(), image);
        assert_eq!(
            loaded.rows_in_key_order("t"),
            db.rows_in_key_order("t"),
            "PK table rows survive the round trip"
        );
        assert_eq!(loaded.rows_in_key_order("r"), db.rows_in_key_order("r"));
    }

    #[test]
    fn persisted_row_count_tracks_dml_and_rollback() {
        let image = sample_db().to_image(8192, 1).unwrap();
        let mut db = Engine::from_image(&image).expect("re-open");
        let count = |db: &Engine| db.store_scoped(Some("main"), "t").count().unwrap();

        assert_eq!(count(&db), 3, "v28 catalog count restored on open");
        execute(&mut db, "INSERT INTO t VALUES (4, 40)").unwrap();
        assert_eq!(count(&db), 4);
        execute(&mut db, "UPDATE t SET id = 40 WHERE id = 4").unwrap();
        assert_eq!(count(&db), 4, "primary-key rewrite is count-neutral");
        assert!(execute(&mut db, "INSERT INTO t VALUES (40, 99)").is_err());
        assert_eq!(count(&db), 4, "failed statement restores the count");
        execute(&mut db, "DELETE FROM t WHERE id = 40").unwrap();
        assert_eq!(count(&db), 3);

        execute(&mut db, "BEGIN READ WRITE").unwrap();
        execute(&mut db, "INSERT INTO t VALUES (5, 50)").unwrap();
        assert_eq!(count(&db), 4, "working snapshot carries its own count");
        execute(&mut db, "ROLLBACK").unwrap();
        assert_eq!(count(&db), 3, "rollback restores root and count together");

        execute(&mut db, "CREATE TEMP TABLE tt (id i32 PRIMARY KEY)").unwrap();
        execute(&mut db, "INSERT INTO tt VALUES (1), (2)").unwrap();
        assert_eq!(
            db.store_scoped(Some("temp"), "tt").count(),
            Some(2),
            "temp stores use the same exact-count map"
        );
        execute(&mut db, "BEGIN READ WRITE").unwrap();
        execute(&mut db, "INSERT INTO tt VALUES (3)").unwrap();
        assert_eq!(db.store_scoped(Some("temp"), "tt").count(), Some(3));
        execute(&mut db, "ROLLBACK").unwrap();
        assert_eq!(db.store_scoped(Some("temp"), "tt").count(), Some(2));

        let image = db.to_image(8192, 2).unwrap();
        let mut reopened = Engine::from_image(&image).unwrap();
        assert_eq!(count(&reopened), 3, "mutated count survives another reopen");
        execute(&mut reopened, "DELETE FROM t").unwrap();
        assert_eq!(count(&reopened), 0);
        let zero_image = reopened.to_image(8192, 3).unwrap();
        let zero = Engine::from_image(&zero_image).unwrap();
        assert_eq!(count(&zero), 0, "zero count and zero root survive reopen");
    }

    #[test]
    fn table_row_count_invariants_are_rejected() {
        // A table state entry's body: root_data_page u32, then row_count i64 (format.md *Table
        // state entry*).
        let cap = Cap::plain(8192);
        let state = CatTableState {
            root: PageRef::plain(2),
            row_count: 3,
            index_roots: Vec::new(),
        };
        let valid = catalog_tree::cat_state_body(&state, cap);
        assert_eq!(catalog_tree::decode_cat_state(&valid, cap).unwrap(), state);

        let mut root_with_zero_count = valid.clone();
        root_with_zero_count[4..].copy_from_slice(&0i64.to_be_bytes());
        let err = catalog_tree::decode_cat_state(&root_with_zero_count, cap).unwrap_err();
        assert_eq!(err.state(), SqlState::DataCorrupted);

        let mut negative_count = valid.clone();
        negative_count[4..].copy_from_slice(&(-1i64).to_be_bytes());
        let err = catalog_tree::decode_cat_state(&negative_count, cap).unwrap_err();
        assert_eq!(err.state(), SqlState::DataCorrupted);

        // A body that ends inside an index root has the wrong length.
        let mut long = valid;
        long.extend_from_slice(&[0, 0]);
        let err = catalog_tree::decode_cat_state(&long, cap).unwrap_err();
        assert_eq!(err.state(), SqlState::DataCorrupted);
    }

    #[test]
    fn selects_highest_txid_and_falls_back() {
        let db = sample_db();
        let ps = 8192usize;
        let mut image = db.to_image(ps as u32, 1).unwrap();
        let pc = (image.len() / ps) as u32;
        // Two valid slots, differing txid: slot 1 (txid 7) must win over slot 0 (2).
        write_meta(&mut image, ps, 0, ps as u32, 2, ROOT_PAGE, pc);
        write_meta(&mut image, ps, 1, ps as u32, 7, ROOT_PAGE, pc);
        assert_eq!(select_meta(&image, ps).unwrap().txid, 7);
        // Corrupt slot 1's CRC: selection falls back to the valid slot 0.
        image[ps + 35] ^= 0xFF;
        assert_eq!(select_meta(&image, ps).unwrap().txid, 2);
    }

    #[test]
    fn corrupt_image_is_rejected() {
        let db = sample_db();
        let mut image = db.to_image(8192, 1).unwrap();
        // Smash both meta magics.
        image[0] ^= 0xFF;
        image[8192] ^= 0xFF;
        // (Engine has no Debug impl, so match the error rather than unwrap_err.)
        match Engine::from_image(&image) {
            Err(e) => assert_eq!(e.code(), "XX001"),
            Ok(_) => panic!("expected a data_corrupted error"),
        }
    }

    // --- large values / overflow pages (spec/design/large-values.md §12) ---

    #[test]
    fn text_length_checks_the_entire_payload() {
        for text in ["", "ASCII\0", "naïve", "e\u{301}🦏"] {
            let text = text.repeat(300);
            let packed = crate::lz4::compress(text.as_bytes());
            for result in [
                TextLengths::from_payload(text.as_bytes(), None),
                TextLengths::from_payload(&packed, Some(text.len())),
            ] {
                let lengths = result.unwrap();
                assert_eq!(lengths.chars, text.chars().count());
                assert_eq!(lengths.bytes, text.len());
            }
        }
        let bad = [b'a', 0xf0, 0x9f, 0x9f];
        let packed = crate::lz4::compress(&bad);
        for result in [
            TextLengths::from_payload(&bad, None),
            TextLengths::from_payload(&packed, Some(bad.len())),
            TextLengths::from_payload(&[0x10, b'x', 0, 0, 0], Some(5)),
            TextLengths::from_payload(&[0x10, b'x', 1, 0], Some(5)),
        ] {
            assert_eq!(result.unwrap_err().code(), "XX001");
        }
    }

    /// Count the body pages of a given `page_type` in an image (meta slots start with the magic, so
    /// they never collide with a small `page_type` byte).
    fn count_page_type(image: &[u8], ps: usize, ty: u8) -> usize {
        (0..image.len() / ps)
            .filter(|&i| image[i * ps] == ty)
            .count()
    }

    /// Incompressible filler (spec/fileformat/format.md "Fixtures"): xorshift32("JEDB") over a
    /// 64-char alphabet, so Slice B's compress pass never wins store-smaller and the value
    /// deterministically stays PLAIN (this test exercises the out-of-line chain, which a
    /// compressible run would dodge by compressing inline).
    fn filler_text(n: usize) -> String {
        const ALPHA64: &[u8] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
        let mut x: u32 = 0x4A45_4442;
        let mut out = String::with_capacity(n);
        for _ in 0..n {
            x ^= x << 13;
            x ^= x >> 17;
            x ^= x << 5;
            out.push(ALPHA64[(x % 64) as usize] as char);
        }
        out
    }

    /// A table with a large incompressible `text` value that must spill out-of-line at a small
    /// page size, plus a small inline value. The big value (1250 bytes) far exceeds `RECORD_MAX`
    /// at `ps=256` (`= (256-16-12)/2 = 114`) and `cap` (`= 240`), so it spans **several**
    /// overflow pages.
    fn big_value_db() -> Engine {
        let mut db = Engine::new();
        let big = filler_text(1250);
        for s in [
            "CREATE TABLE t (id i32 PRIMARY KEY, body text)".to_string(),
            format!("INSERT INTO t VALUES (1, '{big}')"),
            "INSERT INTO t VALUES (2, 'tiny')".to_string(),
        ] {
            execute(&mut db, &s).expect("setup");
        }
        db
    }

    #[test]
    fn external_value_spans_overflow_chain_and_round_trips() {
        let db = big_value_db();
        let ps = 256u32;
        let image = db.to_image(ps, 1).unwrap();
        // The 1250-byte value spilled across a multi-page chain (cap 240 ⇒ ≥ 6 pages).
        assert!(
            count_page_type(&image, ps as usize, PAGE_OVERFLOW) >= 2,
            "a large value spans several overflow pages"
        );
        // It reconstructs exactly, and re-serialization is byte-identical (deterministic spill +
        // chain allocation).
        let loaded = Engine::from_image(&image).unwrap();
        assert_eq!(
            loaded.rows_in_key_order("t"),
            db.rows_in_key_order("t"),
            "the external value survives the round trip"
        );
        assert_eq!(loaded.to_image(ps, 1).unwrap(), image);
    }

    #[test]
    fn small_values_never_spill() {
        // The all-integer sample table fits inline at the same small page size — "spill only when
        // forced": no overflow page is written.
        let image = sample_db().to_image(256, 1).unwrap();
        assert_eq!(
            count_page_type(&image, 256, PAGE_OVERFLOW),
            0,
            "inline-fitting values are never externalized"
        );
    }

    #[test]
    fn from_image_reclaims_only_dead_overflow_pages() {
        // The live external value's chain pages must be in the reachable set, so they are NOT on the
        // reconstructed free-list (else a later commit would reuse a still-referenced page).
        let db = big_value_db();
        let ps = 256u32;
        let loaded = Engine::from_image(&db.to_image(ps, 1).unwrap()).unwrap();
        let ovf_pages =
            count_page_type(&loaded.to_image(ps, 1).unwrap(), ps as usize, PAGE_OVERFLOW);
        assert!(ovf_pages >= 2);
        assert!(
            loaded.free_pages.len() < ovf_pages,
            "live overflow pages ({ovf_pages}) are reachable, not free ({} free)",
            loaded.free_pages.len()
        );
    }

    // --- L1: the no-construct decode seam (spec/design/lazy-record.md §6/§12) ---

    /// The skip walk advances the cursor identically to the eager construct decode, for **every**
    /// value type (scalars incl. text/bytea/decimal/json/jsonb, and the array/composite/range
    /// containers). `inline_body_span` must land `pos` at exactly the position
    /// `read_inline_body(Construct)` reaches and return precisely the body bytes — the zero-drift
    /// property the lazy-record reshape rests on (§6). A construct decode of those same bytes must
    /// also still round-trip to the original value (the eager path is unchanged).
    #[test]
    fn inline_body_span_matches_decode() {
        let i32c = || ColType::Scalar(ScalarType::Int32);
        let textc = ColType::Scalar(ScalarType::Text);
        let field = |name: &str, ty: ColType| ColField {
            name: name.to_string(),
            ty,
            typmod: None,
            varchar_len: None,
            temporal: None,
            host_typmod: None,
            not_null: false,
        };

        // A jsonb document touching every node kind: object, nested array, number, string, bool,
        // null, and an empty string.
        let doc = JsonNode::Object(vec![
            (
                "a".to_string(),
                JsonNode::Number(Decimal::from_digits_scale(false, "1234", 2)),
            ),
            (
                "b".to_string(),
                JsonNode::Array(vec![
                    JsonNode::Bool(true),
                    JsonNode::Null,
                    JsonNode::String("x".to_string()),
                ]),
            ),
            ("c".to_string(), JsonNode::String(String::new())),
        ]);

        let comp_ty = ColType::Composite {
            name: "pair".to_string(),
            fields: vec![field("a", i32c()), field("b", textc.clone())],
        };

        let cases: Vec<(ColType, Value)> = vec![
            (ColType::Scalar(ScalarType::Int16), Value::Int(-12345)),
            (i32c(), Value::Int(70000)),
            (ColType::Scalar(ScalarType::Int64), Value::Int(i64::MIN)),
            (textc.clone(), Value::Text("hello, jed".to_string())),
            (textc.clone(), Value::Text(String::new())), // empty text
            (ColType::Scalar(ScalarType::Bool), Value::Bool(true)),
            (ColType::Scalar(ScalarType::Bool), Value::Bool(false)),
            (
                ColType::Scalar(ScalarType::Decimal),
                Value::Decimal(Decimal::from_digits_scale(true, "9876543210", 4)),
            ),
            (
                ColType::Scalar(ScalarType::CarrierVarbytes),
                Value::Bytea(vec![0, 1, 2, 255, 254]),
            ),
            (
                ColType::Host(crate::host_type::HostUse::of(
                    crate::host_type::uuid_entry().clone(),
                )),
                Value::Uuid([7u8; 16]),
            ),
            (
                ColType::Host(crate::host_type::HostUse::of(
                    crate::host_type::timestamp_entry().clone(),
                )),
                Value::Timestamp(1_700_000_000_000_000),
            ),
            (
                ColType::Host(crate::host_type::HostUse::of(
                    crate::host_type::timestamptz_entry().clone(),
                )),
                Value::Timestamptz(-42),
            ),
            (
                ColType::Host(crate::host_type::HostUse::of(
                    crate::host_type::date_entry().clone(),
                )),
                Value::Date(-19000),
            ),
            (
                ColType::Host(crate::host_type::HostUse::of(
                    crate::host_type::interval_entry().clone(),
                )),
                Value::Interval(Interval {
                    months: 14,
                    days: -3,
                    micros: 123456,
                }),
            ),
            (
                ColType::Scalar(ScalarType::Float64),
                Value::Float64(std::f64::consts::PI),
            ),
            (ColType::Scalar(ScalarType::Float32), Value::Float32(-2.5)),
            (
                ColType::Host(crate::host_type::HostUse::of(
                    crate::host_type::json_entry().clone(),
                )),
                Value::Json("{\"k\": 1}".to_string()),
            ),
            (
                ColType::Host(crate::host_type::HostUse::of(
                    crate::host_type::jsonb_entry().clone(),
                )),
                Value::Jsonb(doc),
            ),
            // Array of i32 with a NULL element (exercises the has-nulls bitmap branch).
            (
                ColType::Array(Box::new(i32c())),
                Value::Array(ArrayVal::one_dim(vec![
                    Value::Int(1),
                    Value::Null,
                    Value::Int(3),
                ])),
            ),
            // Array of text (variable-length elements recurse through read_inline_body).
            (
                ColType::Array(Box::new(textc.clone())),
                Value::Array(ArrayVal::one_dim(vec![
                    Value::Text("a".to_string()),
                    Value::Text("bb".to_string()),
                ])),
            ),
            // Empty array (ndim = 0 short-circuit).
            (
                ColType::Array(Box::new(i32c())),
                Value::Array(ArrayVal::empty()),
            ),
            // Composite with a present field and (next) a NULL field.
            (
                comp_ty.clone(),
                Value::Composite(vec![Value::Int(5), Value::Text("hi".to_string())]),
            ),
            (
                comp_ty.clone(),
                Value::Composite(vec![Value::Null, Value::Text("only b".to_string())]),
            ),
            // Range: bounded [1,5), the empty range, and unbounded-below (-inf,9).
            (
                ColType::Range(Box::new(i32c())),
                Value::Range(RangeVal {
                    empty: false,
                    lower: Some(Box::new(Value::Int(1))),
                    upper: Some(Box::new(Value::Int(5))),
                    lower_inc: true,
                    upper_inc: false,
                }),
            ),
            (
                ColType::Range(Box::new(i32c())),
                Value::Range(RangeVal::empty()),
            ),
            (
                ColType::Range(Box::new(i32c())),
                Value::Range(RangeVal {
                    empty: false,
                    lower: None,
                    upper: Some(Box::new(Value::Int(9))),
                    lower_inc: false,
                    upper_inc: false,
                }),
            ),
        ];

        for (ty, v) in &cases {
            let enc = encode_value(ty, v);
            assert_eq!(enc[0], 0x00, "present values carry the 0x00 tag: {v:?}");

            // Construct decode: consumes the whole body and round-trips to the original value.
            let mut pc = 1usize;
            let got = read_inline_body(ty, &enc, &mut pc, DecodeMode::Construct)
                .expect("construct decode");
            assert_eq!(
                pc,
                enc.len(),
                "construct decode consumes the whole body: {v:?}"
            );
            assert_eq!(&got, v, "construct decode round-trips: {v:?}");

            // Skip walk: lands at the identical cursor and returns exactly the body bytes — with no
            // value constructed.
            let mut ps = 1usize;
            let span = inline_body_span(ty, &enc, &mut ps).expect("skip walk");
            assert_eq!(ps, pc, "skip advance equals construct advance: {v:?}");
            assert_eq!(span, &enc[1..], "the span is exactly the body bytes: {v:?}");
        }
    }

    // --- L3: zero-copy block-shared deferral (spec/design/lazy-record.md §5a/§12) ---

    /// A faulted leaf holds its page block **once** as a shared `Arc<Vec<u8>>`; every deferred inline
    /// value in the leaf references that one block by `(off, len)` — **form (a)** — rather than
    /// owning a private copy of its body (form (b), L2). This is the resident-memory dividend (§9):
    /// resident leaf bytes track `≈ page_size`, not the sum of the decoded values. The property is
    /// invisible to results and cost (§8), so it can only be asserted white-box — proven here
    /// structurally: all the leaf's `Unfetched::Inline` values share **one** allocation
    /// (`Arc::ptr_eq`), and that allocation is the whole page.
    #[test]
    fn faulted_leaf_shares_one_block_across_deferred_values() {
        // Variable-length / structured columns so every present value defers (§6); the i32 column
        // stays eagerly decoded (deferring a fixed-width scalar buys nothing).
        let col_types = vec![
            ColType::Scalar(ScalarType::Int32),
            ColType::Scalar(ScalarType::Text),
            ColType::Scalar(ScalarType::CarrierVarbytes),
            ColType::Scalar(ScalarType::Decimal),
            ColType::Array(Box::new(ColType::Scalar(ScalarType::Int32))),
        ];
        let ps = 8192usize; // large page → every value stays inline-plain (no spill)

        let rows: Vec<Vec<Value>> = (0..3i64)
            .map(|i| {
                vec![
                    Value::Int(i),
                    Value::Text(format!("name-{i}-padding-padding")),
                    Value::Bytea(vec![i as u8; 16]),
                    Value::Decimal(Decimal::from_digits_scale(false, "12345", 2)),
                    // A NULL element keeps the column's region plain (a packed-array region is rebuilt
                    // off the page, format.md "Leaf node" kind 4).
                    Value::Array(ArrayVal::one_dim(vec![Value::Int(i), Value::Null])),
                ]
            })
            .collect();

        // Encode the records into one PAX leaf page payload (everything inline at this page size).
        let mut take_seq = 100u32;
        let mut take = || {
            let v = take_seq;
            take_seq += 1;
            v
        };
        let mut ovf = Vec::new();
        let keys: Vec<Vec<u8>> = (0..rows.len())
            .map(|i| (i as u32).to_be_bytes().to_vec())
            .collect();
        let row_refs: Vec<&[Value]> = rows.iter().map(Vec::as_slice).collect();
        let shape = Arc::new(LeafShape::plain(col_types.clone()));
        let payload = encode_leaf_pax(
            &shape,
            &keys,
            &row_refs,
            Sealer::plain(ps),
            &mut take,
            &mut ovf,
            &mut ChainSource::resident(),
            None,
        )
        .unwrap();
        assert!(
            ovf.is_empty(),
            "values must stay inline (no overflow) for the form-(a) case"
        );
        let block = make_page(ps, PAGE_LEAF, rows.len() as u32, 0, &payload);

        // Fault the leaf → Packed form (packed-leaf.md §5): the block + PAX directories are retained
        // and NO value is decoded, so the decoded row vector is empty and rows are reconstructed on
        // demand by `row_at`. Reconstruction produces the same Unfetched::Inline block-slices the
        // eager fault used to, so the form-(a) sharing property still holds.
        let node = decode_leaf_node(
            LeafBlock::Shared(Arc::new(block)),
            PageRef::plain(2),
            shape.clone(),
            std::sync::Weak::new(),
            Cap::plain(8192),
        )
        .expect("decode leaf");
        assert!(node.packed.is_some(), "a faulted leaf is Packed");
        assert!(
            node.keys.is_empty() && node.weights.is_empty(),
            "a Packed leaf keeps no per-record key or weight objects"
        );
        assert_eq!(node.len(), keys.len());
        let dirs = &node.packed.as_ref().unwrap().dirs;
        // The leaf flags byte, then the keys' 3-byte shared prefix behind its u16 length.
        assert_eq!(
            dirs.key_dir, 6,
            "the key directory is retained by page offset, not decoded"
        );
        assert!(
            matches!(dirs.regions[1], RegionDir::Var { ends, .. } if ends > dirs.key_blob),
            "variable directories are retained by page offset, not decoded"
        );
        for i in 0..keys.len() {
            assert_eq!(node.key_at(i), keys[i]);
            assert_eq!(
                node.packed.as_ref().unwrap().record_weight(i) as usize,
                record_size(&shape, &keys[i], &rows[i], Cap::plain(ps as u32))
            );
        }
        assert!(
            node.vals.is_empty(),
            "a Packed leaf holds no decoded row vector (resident bytes ≈ page_size, §9)"
        );

        // Reconstruct every row on demand and gather the deferred inline values' backing blocks.
        let recon: Vec<Vec<Value>> = (0..rows.len())
            .map(|i| node.row_at(i).expect("reconstruct row"))
            .collect();
        let blocks: Vec<&std::sync::Arc<Vec<u8>>> = recon
            .iter()
            .flatten()
            .filter_map(|v| match v {
                Value::Unfetched(Unfetched::Inline { block, .. }) => Some(block),
                _ => None,
            })
            .collect();
        // 3 rows × 4 deferrable columns (text/bytea/decimal/array) = 12 deferred values; the i32
        // column stays eager (§6).
        assert_eq!(
            blocks.len(),
            12,
            "every deferrable present value defers (form (a))"
        );
        // They all reference ONE allocation — the Packed leaf's own page block (§5a/§7): a
        // reconstructed inline value clones the leaf's block `Arc`, so eviction cannot free it.
        let leaf_block = node.packed.as_ref().unwrap().block();
        for b in &blocks {
            assert!(
                std::sync::Arc::ptr_eq(leaf_block, b),
                "all reconstructed inline values share the Packed leaf's one page block"
            );
        }
        // The shared block is the page — its header and used payload, the unused tail trimmed
        // (pager.md §3) — not a per-value copy.
        let packed = node.packed.as_ref().unwrap();
        assert_eq!(
            leaf_block.len(),
            PAGE_HEADER + packed.payload_len(),
            "the shared block is the page up to its content end"
        );
        assert!(leaf_block.len() <= ps);

        // The reconstructed values still resolve to exactly the originals (reconstruction is
        // decode-neutral — the byte-identical result the eager path produced, moved to touch-time §8).
        let fetch =
            |_p: PageRef| -> Result<Vec<u8>> { unreachable!("inline values read no overflow") };
        for (row_idx, row) in recon.iter().enumerate() {
            for (col_idx, v) in row.iter().enumerate() {
                let resolved = match v {
                    Value::Unfetched(u) => {
                        resolve_unfetched(&col_types[col_idx], u, &fetch, Cap::plain(8192))
                            .expect("resolve")
                    }
                    other => other.clone(),
                };
                assert_eq!(
                    resolved, rows[row_idx][col_idx],
                    "reconstruction resolves to the eager value"
                );
            }
        }
    }

    /// Every v52 leaf form in one leaf (format.md "Leaf node"): a fixed-key tree with a shared key
    /// prefix, two elided key columns, a dictionary, base plus offsets, packed integer arrays and a
    /// plain variable region. The encoded size is the measured size, the packed leaf reads back
    /// every key, value and weight, a search needs no rebuilt keys, and a reserved flag or region
    /// kind is corrupt.
    #[test]
    fn compact_leaf_forms_round_trip() {
        let int = |ty: ScalarType, n: i64| encode_value(&ColType::Scalar(ty), &Value::Int(n));
        let col_types = vec![
            ColType::Scalar(ScalarType::Int32),
            ColType::Scalar(ScalarType::Int64),
            ColType::Scalar(ScalarType::Text),
            ColType::Scalar(ScalarType::Int32),
            ColType::Array(Box::new(ColType::Scalar(ScalarType::Int64))),
            ColType::Scalar(ScalarType::Text),
        ];
        let shape = Arc::new(LeafShape::table(col_types.clone(), &[0, 1]));
        assert_eq!((shape.key_len, shape.fixed, shape.var), (12, 1, 3));
        let key = |id: i64| {
            let mut k = int(ScalarType::Int32, 7)[1..].to_vec();
            k.extend_from_slice(&int(ScalarType::Int64, id)[1..]);
            k
        };
        let rows: Vec<Vec<Value>> = (0..40i64)
            .map(|i| {
                vec![
                    Value::Int(7),
                    Value::Int(1000 + i),
                    Value::Text(["open", "closed", "void"][i as usize % 3].into()),
                    if i % 9 == 0 {
                        Value::Null
                    } else {
                        Value::Int(50_000 + i)
                    },
                    match i % 10 {
                        0 => Value::Null,
                        1 => Value::Array(ArrayVal::one_dim(Vec::new())),
                        _ => Value::Array(ArrayVal::one_dim(vec![Value::Int(i), Value::Int(-i)])),
                    },
                    Value::Text(format!("note {i}")),
                ]
            })
            .collect();
        let keys: Vec<Vec<u8>> = (0..40).map(|i| key(1000 + i)).collect();
        let row_refs: Vec<&[Value]> = rows.iter().map(Vec::as_slice).collect();
        let ps = 8192usize;
        let cap = Cap::plain(ps as u32);
        let encode = || {
            encode_leaf_pax(
                &shape,
                &keys,
                &row_refs,
                Sealer::plain(ps),
                &mut || unreachable!("no value spills"),
                &mut Vec::new(),
                &mut ChainSource::resident(),
                None,
            )
            .unwrap()
        };
        let payload = encode();
        assert_eq!(payload[0], LEAF_FLAG_FIXED_KEY | LEAF_FLAG_PREFIX);
        let weights: usize = (0..rows.len())
            .map(|i| record_size(&shape, &keys[i], &rows[i], cap))
            .sum();
        let saving = leaf_saving(&shape, cap, rows.len(), &|i| &keys[i], &|i| &rows[i]);
        assert!(saving > 0);
        assert_eq!(
            payload.len(),
            leaf_base(weights, rows.len(), &shape) - saving,
            "the encoded leaf is the size the split rules measure"
        );

        let decode = |payload: &[u8]| {
            decode_leaf_node(
                LeafBlock::Shared(Arc::new(make_page(
                    ps,
                    PAGE_LEAF,
                    rows.len() as u32,
                    0,
                    payload,
                ))),
                PageRef::plain(2),
                shape.clone(),
                std::sync::Weak::new(),
                cap,
            )
        };
        let node = decode(&payload).expect("decode leaf");
        let packed = node.packed.as_ref().unwrap();
        assert_eq!(packed.payload_len(), payload.len());
        let kinds: Vec<u8> = packed
            .dirs
            .regions
            .iter()
            .map(|r| match r {
                RegionDir::Elided { .. } => b'e',
                RegionDir::Fixed { .. } => b'f',
                RegionDir::For { .. } => b'o',
                RegionDir::Bits { .. } => b'b',
                RegionDir::Var { .. } => b'v',
                RegionDir::Dict { .. } => b'd',
                RegionDir::Arr { .. } => b'a',
            })
            .collect();
        assert_eq!(kinds, b"eedoav");
        // Compare direct compaction with a fresh region. Negative slots
        // identify private values in arbitrary replacement order.
        let check_arrays = |source: &PackedLeaf, slots: &[i32], private: &[Value]| {
            let (mut body, mut ends, mut nulls) = (Vec::new(), Vec::new(), Vec::new());
            let replacement = |i: usize| &private[!slots[i] as usize];
            for (i, &slot) in slots.iter().enumerate() {
                let span = if slot >= 0 {
                    source.dirs.arr_span(source.payload(), 4, slot as usize)
                } else if matches!(replacement(i), Value::Null) {
                    Vec::new()
                } else {
                    encode_value(&col_types[4], replacement(i))
                };
                nulls.push(span.is_empty());
                body.extend_from_slice(&span);
                ends.push(body.len() as u32);
            }
            let mut expected = Vec::new();
            encode_region(&shape, 4, slots.len(), &body, &ends, &nulls, &mut expected);
            let mut compact = Vec::new();
            let used = source.compact_arrays(4, slots, replacement, &mut compact);
            assert_eq!(used, expected[0] == REGION_ARR);
            if used {
                assert_eq!(compact, expected);
            } else {
                assert!(compact.is_empty());
            }
        };
        // Delete holes (unaligned copy), the minimum (rebase), both
        // extremes (narrow), all elements and enough empties to go plain.
        for slots in [
            (0..40).filter(|i| i % 7 != 2).collect::<Vec<i32>>(),
            (0..38).collect(),
            (0..16).collect(),
            vec![0, 1, 10, 11, 20, 21, 30, 31],
            vec![0, 1],
        ] {
            check_arrays(packed, &slots, &[]);
        }
        let array = |v| Value::Array(ArrayVal::one_dim(vec![Value::Int(v)]));
        let empty = Value::Array(ArrayVal::empty());
        check_arrays(
            packed,
            &[2, 3, -3, 6, -1, 17, 18, -2, 39],
            &[array(3), Value::Null, empty.clone()],
        );
        check_arrays(packed, &[0, -2, 10, 11, -1, 31], &[empty, Value::Null]);
        // The first original gives a seven-bit offset (2 - -125).
        // Only the next original proves that the new encoding needs eight.
        check_arrays(packed, &[2, 3, -1, 38], &[array(-125)]);
        check_arrays(packed, &[2, -1, 4, -2], &[array(i64::MIN), array(i64::MAX)]);
        check_arrays(packed, &[0, -1, 1, -2], &[array(5), array(5)]);
        check_arrays(
            packed,
            &[2, -1, 4],
            &[Value::Array(ArrayVal::one_dim(vec![Value::Null]))],
        );
        assert!(!packed.compact_arrays(4, &[4, 2], |_| unreachable!(), &mut Vec::new()));
        // A re-sealed page can have a base so high that some actual
        // offsets wrap. Even a private range spanning all 64 bits must
        // not let the witness shortcut skip the offending stored value.
        let RegionDir::Arr { counts, .. } = packed.dirs.regions[4] else {
            unreachable!()
        };
        let mut high = payload.clone();
        let at = counts + rows.len();
        high[at..at + 8].copy_from_slice(&(u64::MAX - 45).to_be_bytes());
        let high = decode(&high).unwrap();
        let high = high.packed.as_ref().unwrap();
        check_arrays(high, &[2, -1, 3], &[array(i64::MIN)]);
        let extremes = [array(i64::MIN), array(i64::MAX)];
        let mut sentinel = vec![23];
        assert!(!high.compact_arrays(4, &[-1, -2, 2, 39], |i| &extremes[i], &mut sentinel));
        assert_eq!(sentinel, [23]);
        // A search compares the shared prefix once, then suffixes; nothing is rebuilt for it.
        for i in 0..rows.len() {
            assert_eq!(packed.search(&keys[i]), Ok(i));
        }
        // Range bounds compare in place: the prefix-aware comparison agrees with the full keys'.
        assert!(packed.has_prefix());
        for i in 0..rows.len() {
            for probe in [
                &keys[0][..],
                &keys[i][..],
                &keys[rows.len() - 1][..],
                &[0u8][..],
                &[0xffu8; 3][..],
            ] {
                assert_eq!(packed.cmp_key(i, probe), keys[i].as_slice().cmp(probe));
            }
        }
        for i in 0..rows.len() {
            assert_eq!(
                packed.record_weight(i) as usize,
                record_size(&shape, &keys[i], &rows[i], cap)
            );
            assert_eq!(packed.key_owned(i), keys[i]);
            for c in 0..col_types.len() {
                assert_eq!(
                    node.col_at_resolved(i, c).unwrap(),
                    rows[i][c],
                    "row {i} col {c}"
                );
                let lazy = match node.col_at(i, c).unwrap() {
                    Value::Unfetched(u) => resolve_unfetched_self(&u).unwrap(),
                    v => v,
                };
                assert_eq!(lazy, rows[i][c], "row {i} col {c} (deferred)");
                assert_eq!(node.col_is_null(i, c), matches!(rows[i][c], Value::Null));
            }
            assert_eq!(node.key_at(i), keys[i]);
        }
        assert_eq!(packed.search(&key(999)), Err(0));
        assert_eq!(packed.search(&key(2000)), Err(rows.len()));
        assert_eq!(packed.search(&[0]), Err(0)); // sorts before the shared prefix
        assert_eq!(packed.search(&[0xFF]), Err(rows.len())); // and after it
        // Re-encoding the decoded rows (deferred values and all) reproduces the page.
        let dkeys: Vec<Vec<u8>> = (0..node.len()).map(|i| node.key_at(i).to_vec()).collect();
        let drows = node.decoded_rows().unwrap();
        let drow_refs: Vec<&[Value]> = drows.iter().map(Vec::as_slice).collect();
        let again = encode_leaf_pax(
            &shape,
            &dkeys,
            &drow_refs,
            Sealer::plain(ps),
            &mut || unreachable!("no value spills"),
            &mut Vec::new(),
            &mut ChainSource::resident(),
            None,
        )
        .unwrap();
        assert_eq!(again, payload);

        // A reserved leaf flag, and region kinds 3 and 5 (reserved) or a kind on the wrong column.
        let corrupt = |payload: Vec<u8>| match decode(&payload) {
            Err(e) => assert_eq!(e.state(), SqlState::DataCorrupted),
            Ok(_) => panic!("a malformed leaf must fail at fault"),
        };
        let mut bad = payload.clone();
        bad[0] |= 4;
        corrupt(bad);
        let RegionDir::Dict { ends, .. } = packed.dirs.regions[2] else {
            unreachable!()
        };
        let dict_kind = ends - 3; // the kind byte, then the u16 entry count
        assert_eq!(payload[dict_kind], REGION_DICT);
        for kind in [3, 5, REGION_FOR, REGION_ARR, 6] {
            let mut bad = payload.clone();
            bad[dict_kind] = kind;
            corrupt(bad);
        }
    }

    /// The packed element region (kind 4) serves an array of any integer layout class
    /// (layout-classes.md §3): a `time[]` column packs, its elements decode straight from the region
    /// as `time` values, and a packed `time` element outside 0..=24:00:00 is corrupt exactly as the
    /// scalar time value codec rejects it (time.md §5).
    #[test]
    fn packed_time_array_region_checks_time_range() {
        use crate::time::MICROS_PER_DAY;
        let col_types = vec![
            ColType::Scalar(ScalarType::Int32),
            ColType::Array(Box::new(ColType::Host(crate::host_type::HostUse::of(
                crate::host_type::time_entry().clone(),
            )))),
        ];
        let shape = Arc::new(LeafShape::table(col_types.clone(), &[0]));
        let hour = 3_600_000_000i64;
        let rows: Vec<Vec<Value>> = (0..40i64)
            .map(|i| {
                vec![
                    Value::Int(i),
                    Value::Array(ArrayVal::one_dim(vec![
                        Value::Time(hour * (i % 24)),
                        Value::Time(hour * (i % 24) + 1),
                        Value::Time(MICROS_PER_DAY - i),
                    ])),
                ]
            })
            .collect();
        let keys: Vec<Vec<u8>> = (0..40i64)
            .map(|i| {
                encode_value(&ColType::Scalar(ScalarType::Int32), &Value::Int(i))[1..].to_vec()
            })
            .collect();
        let row_refs: Vec<&[Value]> = rows.iter().map(Vec::as_slice).collect();
        let ps = 8192usize;
        let cap = Cap::plain(ps as u32);
        let payload = encode_leaf_pax(
            &shape,
            &keys,
            &row_refs,
            Sealer::plain(ps),
            &mut || unreachable!("no value spills"),
            &mut Vec::new(),
            &mut ChainSource::resident(),
            None,
        )
        .unwrap();
        let decode = |payload: &[u8]| {
            decode_leaf_node(
                LeafBlock::Shared(Arc::new(make_page(
                    ps,
                    PAGE_LEAF,
                    rows.len() as u32,
                    0,
                    payload,
                ))),
                PageRef::plain(2),
                shape.clone(),
                std::sync::Weak::new(),
                cap,
            )
            .expect("decode leaf")
        };
        let node = decode(&payload);
        let packed = node.packed.as_ref().unwrap();
        let RegionDir::Arr { width, counts, .. } = packed.dirs.regions[1] else {
            panic!("a time[] column takes the packed element region");
        };
        assert_eq!(width, 8);
        for (i, row) in rows.iter().enumerate() {
            assert_eq!(node.col_at_resolved(i, 1).unwrap(), row[1], "row {i}");
        }
        // Raise the region's base so every element decodes past 24:00:00.
        let base_at = counts + rows.len();
        let half = 1u64 << 63;
        let mut bad = payload.clone();
        bad[base_at..base_at + 8]
            .copy_from_slice(&(half + MICROS_PER_DAY as u64 + 1).to_be_bytes());
        let node = decode(&bad);
        let err = node.col_at_resolved(0, 1).unwrap_err();
        assert_eq!(err.state(), SqlState::DataCorrupted);
        assert_eq!(err.message(), "time value out of range");
    }

    /// P1 keeps PAX end-offset directories as page-backed byte ranges, but validation remains an
    /// eager fault-time contract. Checksum-valid descending key/value directories must still fail
    /// before a Packed leaf can enter the pool.
    #[test]
    fn packed_leaf_validates_page_backed_directories_at_fault() {
        let col_types = vec![ColType::Scalar(ScalarType::Text)];
        let rows = [
            vec![Value::Text("alpha".into())],
            vec![Value::Text("bravo".into())],
            vec![Value::Text("charlie".into())],
        ];
        let keys: Vec<Vec<u8>> = (0..rows.len())
            .map(|i| (i as u32).to_be_bytes().to_vec())
            .collect();
        let row_refs: Vec<&[Value]> = rows.iter().map(Vec::as_slice).collect();
        let mut take_seq = 100u32;
        let mut take = || {
            let page = take_seq;
            take_seq += 1;
            page
        };
        let mut overflow = Vec::new();
        let shape = Arc::new(LeafShape::plain(col_types.clone()));
        let payload = encode_leaf_pax(
            &shape,
            &keys,
            &row_refs,
            Sealer::plain(8192),
            &mut take,
            &mut overflow,
            &mut ChainSource::resident(),
            None,
        )
        .unwrap();
        assert!(overflow.is_empty());

        let assert_fault_corrupt = |payload: Vec<u8>| {
            let block = make_page(8192, PAGE_LEAF, rows.len() as u32, 0, &payload);
            let err = match decode_leaf_node(
                LeafBlock::Shared(Arc::new(block)),
                PageRef::plain(2),
                shape.clone(),
                std::sync::Weak::new(),
                Cap::plain(8192),
            ) {
                Err(err) => err,
                Ok(_) => panic!("descending PAX directory must fail at leaf fault"),
            };
            assert_eq!(err.state(), SqlState::DataCorrupted);
        };

        // The leaf flags byte and the keys' shared 3-byte prefix (behind its u16 length) lead the
        // payload; every directory entry is a u16 (format.md "Leaf node").
        let u16_at = |b: &[u8], at: usize| u16::from_be_bytes([b[at], b[at + 1]]);
        let key_dir = 1 + 2 + 3;
        let mut bad_keys = payload.clone();
        let first_key_end = u16_at(&bad_keys, key_dir);
        bad_keys[key_dir + 2..key_dir + 4].copy_from_slice(&(first_key_end - 1).to_be_bytes());
        assert_fault_corrupt(bad_keys);

        let mut bad_values = payload;
        let last_key_end = u16_at(&bad_values, key_dir + (rows.len() - 1) * 2) as usize;
        let col_dir = key_dir + rows.len() * 2 + last_key_end;
        let first_region = u16_at(&bad_values, col_dir) as usize;
        let value_dir = first_region + 1; // region kind byte
        let first_value_end = u16_at(&bad_values, value_dir);
        bad_values[value_dir + 2..value_dir + 4]
            .copy_from_slice(&(first_value_end - 1).to_be_bytes());
        assert_fault_corrupt(bad_values);
    }

    /// The touched-column path (packed-leaf.md §4/§6, the PAX dividend): `col_at`/`row_at_masked`
    /// reconstruct **only** the requested columns of a Packed leaf, byte-identically to the whole-row
    /// reconstruction, and leave the untouched columns unread. Proven by comparing each masked/single
    /// reconstruction against the full `row_at`.
    #[test]
    fn packed_leaf_reconstructs_only_touched_columns() {
        let col_types = vec![
            ColType::Scalar(ScalarType::Int32),
            ColType::Scalar(ScalarType::Text),
            ColType::Scalar(ScalarType::Int64),
        ];
        let ps = 8192usize;
        let rows: Vec<Vec<Value>> = (0..4i64)
            .map(|i| {
                vec![
                    Value::Int(i),
                    Value::Text(format!("row-{i}")),
                    Value::Int(i * 1000),
                ]
            })
            .collect();
        let mut take_seq = 100u32;
        let mut take = || {
            let v = take_seq;
            take_seq += 1;
            v
        };
        let mut ovf = Vec::new();
        let keys: Vec<Vec<u8>> = (0..rows.len())
            .map(|i| (i as u32).to_be_bytes().to_vec())
            .collect();
        let row_refs: Vec<&[Value]> = rows.iter().map(Vec::as_slice).collect();
        let shape = Arc::new(LeafShape::plain(col_types.clone()));
        let payload = encode_leaf_pax(
            &shape,
            &keys,
            &row_refs,
            Sealer::plain(ps),
            &mut take,
            &mut ovf,
            &mut ChainSource::resident(),
            None,
        )
        .unwrap();
        assert!(ovf.is_empty());
        let block = make_page(ps, PAGE_LEAF, rows.len() as u32, 0, &payload);
        let node = decode_leaf_node(
            LeafBlock::Shared(Arc::new(block)),
            PageRef::plain(2),
            shape.clone(),
            std::sync::Weak::new(),
            Cap::plain(8192),
        )
        .expect("decode leaf");

        let fetch =
            |_p: PageRef| -> Result<Vec<u8>> { unreachable!("inline values read no overflow") };
        let resolve = |v: &Value, c: usize| -> Value {
            match v {
                Value::Unfetched(u) => {
                    resolve_unfetched(&col_types[c], u, &fetch, Cap::plain(8192)).expect("resolve")
                }
                other => other.clone(),
            }
        };
        for i in 0..rows.len() {
            let whole = node.row_at(i).expect("row_at");
            // `col_at(c)` equals the whole row's column `c`.
            for c in 0..col_types.len() {
                let one = node.col_at(i, c).expect("col_at");
                assert_eq!(resolve(&one, c), resolve(&whole[c], c));
            }
            // The B4 demand-fault backstop: a deferred value carries its own resolution handles,
            // so `resolve_unfetched_self` reconstructs it with NO caller-supplied type or pager —
            // the path the evaluator's column access takes when the static touched set missed.
            for c in 0..col_types.len() {
                if let Value::Unfetched(u) = &whole[c] {
                    assert_eq!(
                        resolve_unfetched_self(u).expect("self-resolve"),
                        resolve(&whole[c], c),
                        "self-resolution equals context resolution"
                    );
                }
            }
        }
    }

    /// A stored `jsonb` body deeper than `MAX_JSON_DEPTH` can only come from a crafted or corrupt
    /// file — every producer rejects one (spec/design/json.md §6.4). The decoder rejects it `XX001`
    /// before recursing, in both decode modes (a 200 000-deep body would otherwise overflow the
    /// stack), and still decodes a body exactly at the limit.
    #[test]
    fn jsonb_decode_rejects_over_deep_body() {
        // `depth` nested one-element arrays around a JSON null: `06 01` per level, then `00`.
        let body = |depth: usize| {
            let mut b = [NTAG_ARRAY, 1].repeat(depth);
            b.push(NTAG_NULL);
            b
        };
        for mode in [DecodeMode::Construct, DecodeMode::Skip] {
            let ok = body(json::MAX_JSON_DEPTH);
            let mut pos = 0;
            decode_jsonb_body(&ok, &mut pos, mode).expect("a body at the limit decodes");
            assert_eq!(pos, ok.len());
            for depth in [json::MAX_JSON_DEPTH + 1, 200_000] {
                let err = decode_jsonb_body(&body(depth), &mut 0, mode).unwrap_err();
                assert_eq!(err.code(), "XX001", "depth {depth}");
                assert_eq!(
                    err.message(),
                    "jsonb nesting depth exceeds the maximum of 256"
                );
            }
        }
    }

    /// A `bool` column's region (format.md "Leaf node" kind 7): one record stays plain (no saving),
    /// two or more take kind 7 — the null bitmap, then the value bitmap, MSB-first, a NULL's bit and
    /// the padding zero — and the size is the plain size less `N − ⌈N/8⌉`, which the leaf's base
    /// takes from the shape. A parse reads the bits in place and refuses every other pattern
    /// (`XX001`): a set padding bit, a NULL's value bit, a wrong extent, kind 7 on another column.
    /// The goldens and integrity fixtures pin the same bytes across cores.
    #[test]
    fn bit_region_bytes_and_parse() {
        let bool_ty = || ColType::Scalar(ScalarType::Bool);
        let region = |vals: &[Option<bool>]| {
            let shape = LeafShape::plain(vec![bool_ty()]);
            let body: Vec<u8> = vals.iter().map(|v| u8::from(*v == Some(true))).collect();
            let nulls: Vec<bool> = vals.iter().map(Option::is_none).collect();
            let mut out = Vec::new();
            encode_region(&shape, 0, vals.len(), &body, &[], &nulls, &mut out);
            out
        };
        let (t, f) = (Some(true), Some(false));
        assert_eq!(region(&[t]), [0, 0, 1], "one record stays plain");
        assert_eq!(region(&[None]), [0, 0x80, 0], "one NULL stays plain");
        assert_eq!(region(&[t, None]), [REGION_BITS, 0x40, 0x80]);
        let vals = [t, f, t, None, f, t, t, t, None, t];
        let n = vals.len();
        let bits = region(&vals);
        assert_eq!(bits, [REGION_BITS, 0x10, 0x80, 0xA7, 0x40]);
        assert_eq!(1 + n.div_ceil(8) + n - bits.len(), bits_saving(n));
        assert_eq!((bits_saving(0), bits_saving(1), bits_saving(2)), (0, 0, 1));

        // The shape counts the stored bool columns (not an elided key, not an array), and the
        // leaf's base takes their saving.
        let shape = LeafShape::table(
            vec![
                ColType::Scalar(ScalarType::Bool),
                bool_ty(),
                ColType::Array(Box::new(bool_ty())),
                bool_ty(),
            ],
            &[0],
        );
        assert_eq!(shape.bits, 2);
        assert_eq!(
            100 + leaf_compact::leaf_overhead(10, &shape) - leaf_base(100, 10, &shape),
            2 * bits_saving(10)
        );

        // A whole leaf: flags fixed_key, a 1-byte key length, the keys, the column directory, the
        // region.
        let leaf = |region: &[u8]| {
            let mut payload = vec![LEAF_FLAG_FIXED_KEY, 0, 1];
            payload.extend((0..n).map(|i| i as u8));
            let start = payload.len() + 4;
            payload.extend_from_slice(&(start as u16).to_be_bytes());
            payload.extend_from_slice(&((start + region.len()) as u16).to_be_bytes());
            payload.extend_from_slice(region);
            payload
        };
        let bool_shape = LeafShape::plain(vec![bool_ty()]);
        let payload = leaf(&bits);
        let dirs = parse_pax_leaf(&payload, n, &bool_shape).expect("a bool leaf parses");
        for (i, v) in vals.iter().enumerate() {
            assert_eq!(dirs.is_null(&payload, 0, i), v.is_none(), "row {i}");
            if let Some(v) = v {
                let mut buf = [0u8; 16];
                assert_eq!(
                    dirs.slot(&payload, 0, i, &mut buf),
                    [u8::from(*v)],
                    "row {i}"
                );
                assert_eq!(dirs.fixed_u64(&payload, 0, i), u64::from(*v), "row {i}");
            }
            assert_eq!(dirs.value_len(&payload, 0, i), 1);
        }
        let i16_shape = LeafShape::plain(vec![ColType::Scalar(ScalarType::Int16)]);
        let corrupt =
            |payload: &[u8], shape: &LeafShape, what: &str| match parse_pax_leaf(payload, n, shape)
            {
                Err(e) => assert_eq!(e.state(), SqlState::DataCorrupted, "{what}"),
                Ok(_) => panic!("{what}: parsed"),
            };
        corrupt(&payload, &i16_shape, "kind 7 on an i16 column");
        for (what, at, bit) in [
            ("a value padding bit", 4, 0x20),
            ("a NULL's value bit", 3, 0x10),
        ] {
            let mut bad = bits.clone();
            bad[at] |= bit;
            corrupt(&leaf(&bad), &bool_shape, what);
        }
        corrupt(
            &leaf(&bits[..bits.len() - 1]),
            &bool_shape,
            "a short extent",
        );
        let mut long = bits.clone();
        long.push(0);
        corrupt(&leaf(&long), &bool_shape, "a long extent");
    }

    fn packed_numeric_leaf(rows: &[[Value; 2]], types: [ScalarType; 2]) -> Node {
        let keys: Vec<_> = (0..rows.len() as u32).map(u32::to_be_bytes).collect();
        let refs: Vec<_> = rows.iter().map(|row| row.as_slice()).collect();
        let shape = Arc::new(LeafShape::plain(types.map(ColType::Scalar).to_vec()));
        let payload = encode_leaf_pax(
            &shape,
            &keys,
            &refs,
            Sealer::plain(8192),
            &mut || unreachable!("fixed numbers never spill"),
            &mut Vec::new(),
            &mut ChainSource::resident(),
            None,
        )
        .unwrap();
        let block = make_page(8192, PAGE_LEAF, rows.len() as u32, 0, &payload);
        decode_leaf_node(
            LeafBlock::Shared(Arc::new(block)),
            PageRef::plain(2),
            shape,
            std::sync::Weak::new(),
            Cap::plain(8192),
        )
        .unwrap()
    }

    #[test]
    fn packed_float_bits_match_stored_width_and_nulls() {
        let rows: Vec<[Value; 2]> = (0..264)
            .map(|i| {
                let x = [
                    0.0,
                    -0.0,
                    f64::INFINITY,
                    f64::NEG_INFINITY,
                    f64::NAN,
                    -17.25,
                ][i % 6];
                [
                    if i % 9 == 3 {
                        Value::Null
                    } else {
                        Value::Float32(x as f32)
                    },
                    if i % 11 == 8 {
                        Value::Null
                    } else {
                        Value::Float64(x)
                    },
                ]
            })
            .collect();
        let node = packed_numeric_leaf(&rows, [ScalarType::Float32, ScalarType::Float64]);
        for c in 0..2 {
            let col = node.packed.as_ref().unwrap().float_column(c).unwrap();
            for i in 0..rows.len() {
                let expected = match node.col_at(i, c).unwrap() {
                    Value::Float32(v) => Some(i64::from(v.to_bits())),
                    Value::Float64(v) => Some(v.to_bits() as i64),
                    Value::Null => None,
                    _ => unreachable!(),
                };
                assert_eq!(col.bits(i), expected);
                assert_eq!(node.float_bits_at(i, c), Ok(expected));
            }
        }
    }

    #[test]
    fn packed_integer_nulls_follow_unaligned_windows() {
        // The two columns have different NULL patterns. One spans the
        // entire signed domain, the other has a single large exception.
        let rows: Vec<[Value; 2]> = (0..264)
            .map(|i| {
                let a = match i % 11 {
                    0 | 3 => Value::Null,
                    1 | 7 => Value::Int(i64::MAX),
                    _ => Value::Int(i64::MIN),
                };
                let b = match i {
                    129 => Value::Int(i64::MAX),
                    _ if i % 64 < 6 => Value::Null,
                    _ => Value::Int(i),
                };
                [a, b]
            })
            .collect();
        let node = packed_numeric_leaf(&rows, [ScalarType::Int64; 2]);
        let packed = node.packed.as_ref().unwrap();
        assert!(packed.float_column(0).is_none());

        for c in 0..2 {
            for start in 0..8 {
                for len in [1, 63, 64, 65, 129, 191, 255, 256] {
                    let span = start..start + len;
                    let bits = packed.fixed_nulls(c, span.clone()).unwrap();
                    let mut xs = [0; 256];
                    assert!(
                        packed
                            .decode_group_integers(c, span.clone(), &mut xs[..len])
                            .is_some()
                    );
                    // MAX and NULL decode to the same word. Only the
                    // separate bitmap can distinguish them reliably.
                    for (j, row) in rows[span].iter().enumerate() {
                        let missing = bits[j / 64] & (1 << (j % 64)) != 0;
                        let actual = if missing {
                            Value::Null
                        } else {
                            Value::Int(xs[j])
                        };
                        assert_eq!(
                            actual, row[c],
                            "column {c} start {start} len {len} lane {j}"
                        );
                    }
                }
            }
        }
    }
}
