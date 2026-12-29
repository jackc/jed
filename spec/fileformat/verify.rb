require "ipaddr"
require "set"
require "zlib"
#!/usr/bin/env ruby
# frozen_string_literal: true

# Independent reference implementation of the on-disk file format (format.md).
# It encodes the golden fixtures from a declarative description and decodes them
# back, so the goldens in fixtures/ are pinned by a THIRD implementation, not just
# self-certified by the two cores that also read/write them (CLAUDE.md S8). Pure
# Ruby, ASCII-only, no gem dependency; test-time only (CLAUDE.md S5).
#
# DO NOT retire this in favor of "let a core author the fixtures" without reading
# spec/design/conformance.md (the `# fixture:` section). Beyond cross-checking the
# goldens (a diminishing-returns 4th voice now that Rust+Go+TS agree), this file has
# a SECOND, irreplaceable role the cores cannot take over: it FORGES on-disk images
# the engine refuses to produce by invariant — e.g. collation_skew_corrupt.jed (a
# bogus 9999.0.0 collation pin + an index keyed in the WRONG collation). A core could
# only author that with invariant-violating, test-only seams (decoupling an index's
# key collation from its column; letting a recorded version diverge from the loaded
# bundle), i.e. polluting the engine to serve a test. So full removal is off the table
# while the negative-path fixtures exist (decision evaluated 2026-06-27).
#
#   ruby spec/fileformat/verify.rb              # verify fixtures/ match the reference
#   ruby spec/fileformat/verify.rb --generate   # (re)write fixtures/ from the reference
#   (or: mise run verify)
#
# Exit 0 = all fixtures conform; nonzero = mismatch (prints the offending case).

MAGIC = "JEDB".b
VERSION = 95 # A GiST node holds as many entries as fit its page.
# v94: A varbytes body in the single-value codec has a varint length.
# v93: GIN posting gaps and term/maximum separators.
# v92: An array or range column may carry an expression default.
# v91: each persisted function dependency records its origin and the roles it filled.
# v90: GiST expression keys use the v26 marker and text. After index_kind, each
# expression contributes its result type, in key order. Host opclasses still use the v86 list.
# v89: a fixed-width slot for a decimal-class host column — a type directory entry's flags
# bit 7 marks a decimal-class host type naming decimal_io, whose typmod is numeric(p,s)'s packing
# (p << 16 | s), and a table column declared with one stores in numeric(p,s)'s 2-, 4-, 8- or 16-byte
# slot, exactly as numeric(p,s) does; bit 7 on another class or a preloaded entry, or such a use's
# typmod that is not a numeric(p,s) packing, is invalid (format.md; ../design/builtin-registration.md
# §7 step 7f). A fixture marks the type `dec_pack: true` and declares the use `money2(8,2)`.
# v88: host GIN opclasses — a GIN index may key a column of a host type that is not an
# array through the type's own GIN opclass (builtin-registration.md §7 step 7e), recorded as a v86
# opclass dependency (index_flags bit6, now legal on GIN); its posting prefix is [column tag] ‖ the
# terminated escape of each term's first 128 bytes, no category byte.
# v87: EXCLUDE with a host operator — an exclusion element's operator code may be 2, an
# operator of the column's host GiST opclass, followed by u16 symbol ‖ the right operand's type
# reference; the backing GiST index (partial or not) records the operator's function in its v31 list
# (format.md; ../design/builtin-registration.md §7 step 7d). A fixture writes the element as
# `[col, { host: symbol, right: htype }]`.
# v86: host GiST opclass dependencies — index_flags bit6 has_opclass_deps (GiST only): after
# the key options, u16 count ‖ per host-opclass key column a type reference ‖ u16 opclass name ‖ u16
# component ‖ u32 version; and a type directory entry of the bool or an integer class may carry flags
# bit6 own_gist (format.md; ../design/builtin-registration.md §7 step 7c). The writer derives the
# list from the index's key columns (HOST_GIST_OPCLASSES).
# v85: generic host functions in persisted expressions — an argument or result of the v31
# host-function dependency list may be code 27 ‖ u16 len ‖ spelling (a generic signature's family,
# polymorphic or container slot, or its result rule), sorted with the type names by spelling
# (format.md; ../design/builtin-registration.md §7 step 7b). A fixture writes one as `{ spelling: }`.
# v84: host functions in stored generated columns and domain checks — a generated column
# (flags bit7), in every column layout, gains a u8 generated_flags after its expression text: bit0
# has_host_deps, then the v31 dependency list (invalid on a virtual column); a domain check's
# check_flags gains bit1 has_host_deps, the v31 list after its text (format.md;
# ../design/builtin-registration.md §7 step 7a). A fixture writes a column's list as
# `generated_host_deps:` and a domain check's as its fourth element.
# v83: host types of every layout class — a type directory entry of a host type may name
# class float32 (5), float64 (6), interval (8), decimal (9) or jsonb (10), its values the built-in type
# of that class for every byte rule (decimal's variable-width codec, never a fixed slot); flags bit 6 is
# invalid on any class but varbytes and bytes(n); no other byte changes (format.md *Type directory
# entry*; ../design/builtin-registration.md §7 step 6c item 6d).
# v82: kernel aggregate definitions — an aggregate entry's flags byte gains bit 7 kernel
# (CREATE AGGREGATE … (KERNEL = 'k')): sfunc, stype and finalfunc empty, no other bit, and a u16
# kernel name after the flags; no other byte changes (format.md *Aggregate entry*;
# ../design/builtin-registration.md §8 item 12 (a)).
# v81: ordered-set aggregate definitions — an aggregate entry's flags byte gains bit 4
# ordered_set (a u16 direct_count follows, after every other part), bit 5 hypothetical (only with
# bit 4) and bit 6 finalfunc_extra; no other byte changes (format.md *Aggregate entry*;
# ../design/builtin-registration.md §3.4 item 4).
# v80: window function definitions — a function entry's returns byte takes 3, RETURNS type
# WINDOW (CREATE FUNCTION … WINDOW; the result field names the type); no other byte changes (format.md
# *Function entry*; ../design/builtin-registration.md §3.4 item 5).
# v79: set-returning function definitions — a function entry (group 11) gains a u8 returns
# byte after its result field: 0 RETURNS type, 1 RETURNS SETOF type (the result field may be record),
# 2 RETURNS TABLE (the result field empty, then u16 column_count ‖ per column u16 name ‖ u16 type);
# no other byte changes (format.md *Function entry*; ../design/builtin-registration.md §3.4 item 1).
# v78: aggregate extras — an aggregate entry's arg_count may be 0 (name(*), keyed name()),
# and its flags byte gains bit 1 (moving implementation: u16 msfunc ‖ u16 minvfunc ‖ u16 mstype ‖ u16
# mfinalfunc, after the INITCOND), bit 2 (u32 minitcond, after them; only with bit 1) and bit 3 (u16
# combinefunc, last); a reader refuses an unknown bit, bit 2 without bit 1, and an empty msfunc,
# minvfunc, mstype or combinefunc; no other byte changes (format.md *Aggregate entry*;
# ../design/builtin-registration.md §3.4 item 3).
# v77: operator, aggregate and cast definitions — catalog group 12 holds one entry per
# CREATE OPERATOR, keyed symbol(left,right) (left empty for a prefix operator), its body u16 symbol ‖ u16 left
# ‖ u16 right ‖ u16 function ‖ u16 commutator ‖ u16 negator ‖ u8 restrict; group 13 one per CREATE
# AGGREGATE, keyed name(type,…), its body u16 name ‖ u16 arg_count ‖ u16 type… ‖ u16 sfunc ‖ u16 stype ‖
# u16 finalfunc ‖ u8 flags (bit 0 INITCOND) ‖ [u32 initcond]; group 14 one per CREATE CAST, keyed
# source,target, its body u16 source ‖ u16 target ‖ u16 function ‖ u8 context; no other byte changes
# (format.md *Operator entry*, *Aggregate entry*, *Cast entry*; ../design/builtin-registration.md D12
# item 7).
# v76: function definitions — catalog group 11 holds one entry per CREATE FUNCTION … LANGUAGE
# internal definition, keyed by name(type,…) (the argument types' stored spellings), its body u16 name ‖
# u16 param_count ‖ per parameter u8 flags (bit 0 VARIADIC, bit 1 named, bit 2 DEFAULT) ‖ [u16 name] ‖
# u16 type ‖ [u16 default text] ‖ then u16 result ‖ u16 kernel ‖ u32 kernel_version; no other byte
# changes (format.md *Function entry*; ../design/builtin-registration.md D12).
# v75: storable jsonpath — a jsonpath column, a jsonpath[] column, a composite field and a domain base
# hold values, each the path's canonical text stored by class varbytes exactly as a json value (0x00 ‖ u16 len ‖
# UTF-8, leaf tag 0x05 inline, overflow + LZ4); no other byte changes (format.md v75; ../design/jsonpath.md §1).
# v74: a per-file type directory — catalog group 10 holds one entry per scalar type the catalog
# references (u16 component_len ‖ component_id ‖ u32 version ‖ u8 class ‖ [u8 n] ‖ u8 flags ‖ [pairs]), and
# every scalar type reference is code 26 ‖ u16 directory index ‖ i32 typmod; the scalar codes and the code-25
# host descriptor are retired; values, leaves, keys and pages are unchanged (format.md *Type directory entry*,
# *Type reference*; ../design/layout-classes.md §13.8).
# v73: a host type descriptor at a use with a typmod (flags bit 5) records the class that use stores
# in, which a type's class rule may make differ from the class of its uses without one — within one lane
# value: an integer class for an integer type, varbytes or bytes(n) for a bytes type. Every byte rule of that
# use follows the recorded class; no byte layout changes (../design/host-types.md §2.5, §8;
# ../design/layout-classes.md §13.7 7i).
# v72: a stored column of class bool (boolean, a bool-class host type) of two or more records is
# region kind 7 — the null bitmap, then a value bitmap of ceil(N/8) bytes, MSB-first, set = true, a NULL's
# bit and the padding bits zero — saving N − ceil(N/8) (format.md "Leaf node"; layout-classes.md §13.7 7e).
# v71: a host type descriptor may name class 1 (bool): its values are a boolean's for every
# byte rule — the one-byte body, the fixed leaf slot, the unframed one-byte key (a primary-key member
# elided), the scalar `=` GiST bound; flags bit 6 on it is invalid (../design/host-types.md §2.1, §8).
# v70: a host type descriptor's flags take bit 5 when that use of the type (a column, composite
# field, array element or domain base) carries a typmod, and the typmod follows the flags byte as a
# big-endian i32, never negative (../design/host-types.md §2.5, §8).
# v69: a host type descriptor's flags take bits 0–4, 0x07 (a custom key) or 0x18 (not comparable), on class varbytes; a custom-key index entry keys by the host's key (host-types.md §2.3). v68: a host type's descriptor gains its layout class — ‖ u8 class ‖ u8 n (class bytes only)
# ‖ u8 flags (bit 6: the type registers its own GiST opclass) — and the class decides every other byte
# rule of a code-25 value, as for the built-in type of that class (../design/host-types.md §8,
# ../design/layout-classes.md §9): varbytes a bytea, int16/32/64 an i16/i32/i64, bytes(n) n raw bytes.
# v67: host types — type code 25 + the descriptor u16 name_len ‖ name ‖ u16
# component_len ‖ component_id ‖ u32 version wherever a type is persisted (a column, a composite field, an
# array element, a domain's base, a host-function dependency type); a host value is a bytea for every
# byte rule; a host GiST bound is u16 len ‖ bytes (../design/host-types.md §8).
# v66: time — type code 24, a timestamp's 8-byte body, u8 precision typmod slot, leaf
# slot and key in every byte rule; a decoded time outside 0..86_400_000_000 is corrupt (../design/time.md §5).
# v65: GiST follow-ons — the v27 has_predicate bit is legal on any GiST index, not only
# one that backs a partial exclusion (a partial GiST index serves reads, ../design/gist.md §5.1).
# v64: GIN follow-ons — every array_ops GIN posting prefix leads with a category byte
# (0x00 ‖ element key for an element term; 0x02 alone, the empty item, for a row whose array has no
# element); 0x01 / 0x03 are reserved (format.md, ../design/gin.md §4/§7).
# v63: materialized views — view flags bit2 materialized, bit3 populated; a
# materialized view entry pairs with a table definition and state of its name (format.md *View entry*,
# ../design/materialized-views.md §5).
# v62: virtual generated columns — column flags bit0 generated_virtual, only with bit7
# is_generated, on a scalar, array or range column entry (format.md, generated-columns.md §9).
# v61: wide and signed-scale numeric(p,s) — a decimal typmod's scale is an i16
# (-1000..1000, independent of the precision) wherever one is persisted, a numeric(p,s) column with
# 19 <= p <= 38 is a 16-byte fixed-width slot (always a plain kind 0 region), and a slot reads at
# display scale max(s, 0) (format.md, ../design/decimal.md §2/§6a).
# v60: bpchar — type code 23, a text-shaped body and typmod slot whose key strips
# trailing spaces (format.md, ../design/bpchar.md §8). v59: array element typmods (format.md, ../design/array.md §13) — after a scalar element
# code that takes one (4 text, 6 decimal, 9/10 timestamp/tz, 11 interval) every array element
# descriptor (an array column, an array-typed composite field, a domain's array base) carries the
# bytes a column of that scalar writes in its typmod slot, its "none" value when unconstrained.
# v58: domains (format.md *Domain entry*, ../design/domain.md §7) — catalog group 9, type
# code 22 + the domain's name wherever a type is persisted (a column, a composite field, an array
# element, a domain's base); a domain adds no value bytes, so its values are its erased base's.
# v57: enum types (format.md *Enum-type entry*, ../design/enum.md §4) — catalog group 8,
# type code 21 + the enum's name wherever a type is persisted (a column, a composite field, an array
# element), and the enum value body `sort_key_len u8 ‖ sort key`; a file with no enum is v56's bytes.
# v56: the catalog is a B+tree (format.md *Catalog*, catalog-tree.md) — one more table-shaped
# tree rooted at the meta's root_page, its records the catalog's entries keyed group ‖ name_key ‖ suffix,
# each body the v55 entry without the fields its key carries; a table's roots and row count live in a
# table state entry of their own; one database entry is always present; page_type 1 and the `continued`
# flag are retired, and a set page_flags bit is XX001 on every page. A from-scratch image builds the
# catalog tree by putting every entry in ascending key order into an empty tree.
# v55: stored generated columns — column flags bit7 is_generated, always with bit3, the
# generation expression in the expr-text slot (format.md, generated-columns.md §9). v54: a base-plus-offsets region may store up to 16 values whole as exceptions (region kind 6,
# format.md "Leaf node"; leaf-write-cost.md §8–§9). v53: deferred interior pages, narrow commit-manifest entries and the page stamp (format.md
# "Version scope", deferred-interior.md §9, manifest-crc32.md). v52: the compact leaf (format.md "Leaf node", leaf-structural.md) — a leaf payload leads with a
# flags byte and every leaf directory entry is a u16; a table column that is a leading key-derivable
# primary-key member has no region; a fixed-key table tree stores its key length once and no key
# directory; an inline text / bytea / json leaf value is the tag 0x05 and its bytes; a leaf may store
# its keys' shared prefix once; a column region may be base plus offsets (kind 1), a dictionary (kind
# 2) or packed integer arrays (kind 4), each exactly when smaller. A leaf's size is then
# Σ record_size + leafOverhead − saving(leaf), which overflow, the split scan and merges measure.
# Only leaf pages change.
# v51: a `numeric(p,s)` table column with p <= 18 is a fixed-width leaf column — a null
# bitmap and 2/4/8-byte slots holding the unscaled integer — instead of the variable-width decimal
# codec; the catalog is unchanged (format.md "Fixed-width column slot", decimal.md §6a).
# v50: index_flags bit5 is_constraint — set on the unique index that backs a UNIQUE
# constraint, clear on a bare CREATE UNIQUE INDEX (legal only with bit0 unique; constraints.md §5.5).
# v49: batched durability — a commit writes the meta slot not holding the newest durable
# meta, and a pending commit's manifest lists every page written since that floor; no byte layout
# change (validated-cow.md §4).
# v48: view column defaults, dependency kinds 2 (sequence) / 3 (composite type), and a
# view flags byte (security_barrier, security_invoker) in the view entry; a catalog entry longer than a
# page spans consecutive catalog pages flagged `continued` in header byte 1 (views.md §3/§6/§16,
# format.md *Catalog*). No other byte layout change.
# v47: multi-column GIN indexes — a GIN index may list several key columns, and each
# term of a multi-column GIN index is prefixed by its column_tag (u8, the 0-based key position,
# gin.md §4.4) — and GIN posting runs: every GIN tree record is a run of one term's storage keys,
# term ‖ last ‖ front-coded body ‖ u16 body length (gin.md §4.5). No catalog byte layout change.
# v46: ordered index keys — index_flags bit4 has_key_options; when set, one option byte
# per key element (bit0 desc, bit1 nulls_first) follows the optional timezone dependencies, and the
# element's entry slots use the encoding.md §2.16 ordered slot (indexes.md §11). No other change.
# v45: exclusion-constraint follow-ons (gist.md §7.1/§7.2) — no byte layout change; the
# v27 has_predicate bit is legal on a GiST index backing an exclusion (EXCLUDE … WHERE (predicate)),
# and an exclusion may name a non-unique ordered (btree) backing index whose operators are all `=`
# (EXCLUDE USING btree). A fixture index's `where:` lambda mirrors its predicate (this reference does
# not evaluate SQL): only rows it admits are indexed.
             # v44: a composite column may carry an expression DEFAULT — column flags bit3 + the
             # expr-text (u16 length + UTF-8) after the type name (composite.md §12). No other byte
             # layout change. v43: timestamp(p) / interval qualifier typmods — a timestamp/timestamptz column or
             # composite field appends u8 precision (0xFF = none), an interval one u8 fields ‖ u8
             # precision (spec/design/timestamp.md §8, interval.md §6.1). v42: GIN term statistics — a statistics summary's flags gain bit2 term_eligible, a
# term-eligible summary appends term_occurrences i64 ‖ untracked_term_rows i64 ‖ term_count u16, and
# stats_kind 3 term items follow (statistics.md §4.5/§7). No other byte layout change.
# v41: a composite-type entry admits a range-typed field — field_type_code 17 + the
# one-byte range element descriptor, before the field flags byte (composite.md §3). No other byte
# layout change.
# v40: bit 6 of a foreign key's actions byte is match_full (MATCH FULL; 0 = MATCH SIMPLE —
# constraints.md §6.3/§6.9); bit 7 stays reserved 0. No other byte layout change.
# v39: a trailing u8 check_option on every view entry (0 none, 1 LOCAL, 2 CASCADED —
# views.md §15.6); no other byte layout change.
# v38: views — entry_kind 5 view entries emitted last, in name byte order (views.md §3);
# no other byte layout change.
# v37: exact (folded) identifier names — no byte layout change; catalog groups sort by
# exact-name bytes and persisted expression text renders bare words folded (grammar.md §3).
# v36: an array column entry's flags gain bit6 has_collation (a text[] column's
# non-C collation, the name after the element descriptor) and a collated text[] key stores each
# element's sort key (collation.md §1, encoding.md §2.14). v35: every CHECK entry gains a trailing check_flags byte (extensibility.md §7.1.3).
# format_version 35: after each check's expression text, a u8 check_flags (bit0 has_host_deps; bits
# 1-7 reserved, written 0) and, only when bit0 is set, the v31 host-function dependency list (same
# bytes as the per-index list below). A fixture writes it as `host_deps:` on the check Hash.
# format_version 34: meta offset 56 carries the exact live page count (memory.md S8.7).
# format_version 32 adds timezone dependencies; v31: host-function index dependencies (extensibility.md §8.1) — the
# per-index index_flags byte gains bit2 has_host_deps, and (only when set) after the v27 predicate a
# u16 dep_count + per dependency name (u16 len + UTF-8) ‖ arg_count u16 ‖ arg type codes (u8 each) ‖
# result type code (u8) ‖ component_id (u16 len + UTF-8) ‖ semantic_version u32, in ascending
# (name, arg-type codes) order. A fixture writes it as `host_deps: [{ name:, arg_types: [codes],
# result:, component_id:, semantic_version: }]`. An index with no host-function key is byte-identical
# to v30, so a file with no such index moves to v31 only by its version byte + meta CRC.
# format_version 30: FK actions use two three-bit fields in the actions byte;
# format_version 29: deterministic per-column statistics use kind-4 catalog entries;
# format_version 28: every table catalog entry appends row_count i64 (big-endian
# two's-complement, restricted to nonnegative values) after root_data_page. The reference derives it
# from the declarative rows and rejects `(root == 0) != (count == 0)` on decode. format_version 27:
# partial-index predicates (indexes.md §9) — the per-index index_flags
# byte gains bit1 has_predicate, and (only when set) a u16 length + canonical predicate text follows
# index_root_page (a fixture writes it as `predicate: "<text>"`). B-tree only. A non-partial index is
# byte-identical to v26, so a file with no partial index moves to v27 only by its version byte + meta CRC.
# format_version 26: expression index keys (indexes.md §1/§6) — a per-index key element
# is a u16 column ordinal OR the 0xFFFF sentinel + u16 length + canonical expression text (a fixture
# writes it as `{ expr: "<text>" }`). Only the index-list changes; a plain column index is byte-identical
# to v6, so a file with no expression index moves to v26 only by its version byte + meta CRC.
# format_version 25: on-disk free-list persistence (format.md; storage.md §6) — meta
# offset 28 becomes free_list_head (0 = empty), and a page_type 7 free-list page persists the
# unconsumed free-list so open reads it directly instead of reconstructing it by walking every leaf.
# A from-scratch image (build_image) has an EMPTY free-list, so free_list_head = 0 and no page_type 7
# page: every golden's only v25 change is its version byte + meta CRC (a non-empty persisted free-list
# arises only from incremental churn, pinned by per-core tests). format_version 24: the B+tree reshape
# (format.md; bplus-reshape.md B1) — records live
# (page_type 2) stores its records COLUMN-MAJOR: key directory (N+1 u32 prefix-sum) | key blob |
# column directory (K+1 u32 region offsets, colStart[K] = payload end) | per column a value directory
# (N+1 u32 prefix-sum) then that column's N value bodies. The per-value codec is byte-unchanged;
# interior pages (page_type 3) stay row-major. The per-record key_len u16 is dropped, so a record's
# split weight is unchanged (2 + key_len + Σ value_size) but a leaf's payload gains
# directoryOverhead(N,K) and RECORD_MAX tightens to (C − (12+16K))/2. No catalog/interior/overflow
# byte change. format_version 22: varchar(n) length limits (spec/design/types.md §15) — a text column
# entry appends a u32 varchar_max_len in the typmod slot (type_code 4): 0 = unbounded, 1…10485760 =
# the varchar(n)/string(n) limit; a composite text field carries the same u32. The value codec is
# unchanged (a value is checked/truncated before encoding). A file whose every text column is unbounded
# still moves to v22 by its version byte + a 0 on each text column/field. format_version 21: EXCLUDE
# constraints (spec/design/gist.md §7/§8, GX3) — a per-table
# exclusion list after the foreign-key list: excl_count(u16), then per exclusion the name, the backing
# GiST index name, and the (column ordinal u16, operator strategy u8) element vector (&& = 0, = 1). The
# backing GiST index is stored like any GiST index — the index list now admits MULTI-COLUMN GiST
# indexes whose leaf/interior bound is the per-column component bounds concatenated (single-column
# GX1/GX2 bytes are unchanged). A table with no exclusion still moves to v21 by its version byte + the
# zero count. format_version 20: GiST indexes (spec/design/gist.md, GX1) — a per-index index_kind = 2
# selects the GiST access method, and the index's on-disk form is a persisted R-tree of bounding-
# predicate nodes (page types 5 = GiST leaf, 6 = GiST interior, §4.1). A leaf entry is
# bound_len(u16) ‖ encode_range_body(bound) ‖ skey_len(u16) ‖ skey; an interior entry is
# bound_len(u16) ‖ encode_range_body(union) ‖ child_page(u32). Entries are ordered canonically
# (range_total_cmp, ties by storage key / subtree-min key); pages allocated post-order. The catalog
# index entry is unchanged (index_root_page points at the R-tree root, 0 for empty). A file with no
# GiST index still moves to v20 only by its version byte. format_version 19: storable json/jsonb (below) — a
# column type can be json (type_code 18) or jsonb (type_code 19), both plain scalar catalog entries
# with NO extra descriptor (like text/uuid). A json value's body is the verbatim text, length-prefixed
# like text (§4); a jsonb value's body is the self-delimiting tagged-node tree (§2 — node tags + LEB128
# varint counts, a number is the decimal body), riding the large-value overflow + LZ4 path. No catalog
# shape change, so a file with no json/jsonb column moves to v19 only by its version byte.
# format_version 18: reference-only collations — the catalog entry_kind 3 collation
# entry is now METADATA ONLY (a flags byte bit0 is_default; then name + unicode_version +
# cldr_version + description, each u16-len + UTF-8), emitted after sequences and before tables. The
# compiled table is NOT in the file — it is vendored into the binary and resolved by name on open
# (spec/design/collation.md §2/§5/§9); the recorded version is the pin. This supersedes v17's baked
# snapshot (the LZ4-compressed `.coll` artifact is gone). The per-column collation is unchanged (the
# column-entry flags byte bit6 has_collation + a trailing name; C leaves it clear). format_version 16
# was range columns — a column type can be a range (type_code 17 + an
# inline element-type descriptor, one scalar code, spec/design/ranges.md §3), and a range value is a
# flags byte (bit0 EMPTY, bit1 LB_INF, bit2 UB_INF, bit3 LB_INC, bit4 UB_INC) followed by the present
# bound bodies (each the element's value-codec body, no presence tag — §4). An empty range is the
# lone flags byte 0x01. Discrete subtypes (i32/i64/date) are stored canonical `[)`. A range owns no
# B-tree and carries no default this slice. format_version 15 was IDENTITY columns — the column-entry
# flags byte gains bit4 is_identity + bit5 identity_always (GENERATED ALWAYS set / GENERATED BY DEFAULT
# clear); an identity column desugars exactly like serial (an owned sequence + a nextval expression
# default + NOT NULL), so the only on-disk change is those two bits, which restore the INSERT/UPDATE
# 428C9 gating after a reopen (spec/design/sequences.md §13). format_version 14 was the serial
# OWNED-sequence link — the sequence-entry flags byte gains bit2 has_owner; when set, the flags byte is
# followed by the owner reference (owner table name u16-len + bytes, then owner column ordinal u16). A
# non-owned sequence writes nothing after the flags byte (the v12 shape). The link records the OWNED BY
# relationship a serial column establishes, so a reopened database still auto-drops the owned sequence
# on DROP TABLE (spec/design/sequences.md §12).
# format_version 13 was GIN inverted indexes — each catalog index entry gains a one-byte
# index_kind (0 = ordered B-tree, 1 = GIN) between index_flags and index_root_page; a GIN index's
# tree holds term‖storage-key entries, empty payload (spec/design/gin.md). format_version 12 was
# SEQUENCES — a third kind-tagged catalog entry (entry_kind u8: 2 = sequence; joining 0 table, 1
# composite-type). A sequence entry is name + six fixed i64 fields (increment, min_value, max_value,
# start, cache, last_value; big-endian two's-complement, no sign-flip) + a flags byte (bit0 cycle,
# bit1 is_called). Emission order: composites (1), sequences (2), tables (0), each name-sorted. A
# sequence owns no B-tree (spec/design/sequences.md §3). format_version 11 was FOREIGN KEY
# constraints — the table catalog entry gains a
# foreign-key list (fk_count + per FK: name, local ordinals, ref table, ref ordinals, actions byte)
# after the index list, before root_data_page (spec/design/constraints.md §6, format.md). An FK owns
# no B-tree (no root page); a file with no FKs still moves to v11 (every table entry gains fk_count=0).
# v10 was array (T[]) columns — a column type can be an array (type_code 15
# + an element-type descriptor in the catalog, spec/design/array.md §3), and a value is the compact
# array body (§4). v9 was composite (row) types — the catalog became a chain of kind-tagged entries
# (entry_kind u8: 0 table, 1 composite-type), composite-type entries first (name order); two-pass
# load (format.md *Version scope*). v8 was the per-column expression-default flag (bit3) + expr-text;
# v7 added a per-page CRC-32 on every body page (header 12→16)
PAGE_HEADER = 16 # v7: the 12-byte v6 header (page_type/item_count/next_page) + a 4-byte per-page crc32 at offset 12
ROOT_PAGE = 2  # the catalog root of a *fresh empty* db; relocatable thereafter (meta.root_page)
TXID = 1
PAGE_CATALOG = 1 # retired in v56 (through v55 a catalog chain page); reading one is XX001
PAGE_LEAF = 2
PAGE_INTERIOR = 3
PAGE_OVERFLOW = 4 # an out-of-line value slab, chained by next_page (large-values.md §12)
PAGE_GIST_LEAF = 5     # v20: a GiST R-tree leaf (spec/design/gist.md §4.1)
PAGE_GIST_INTERIOR = 6 # v20: a GiST R-tree interior (one bound per child, not N separators / N+1 children)

# Value-codec presence tags beyond 0x00 present-inline-plain / 0x01 NULL (large-values.md §12/§13;
# format.md "Large values"): 0x02 external-plain (u32 first_page + u32 payload_len), 0x03
# inline-compressed (u32 raw_len + u16 comp_len + LZ4 block), 0x04 external-compressed
# (u32 first_page + u32 stored_len + u32 raw_len; the chain carries the COMPRESSED block).
# The *_LEN constants are each form's full in-record size (tag included).
TAG_EXTERNAL = 0x02
TAG_INLINE_COMP = 0x03
TAG_EXTERNAL_COMP = 0x04
EXTERNAL_PTR_LEN = 1 + 4 + 4
INLINE_COMP_OVERHEAD = 1 + 4 + 2 # + comp_len bytes
EXTERNAL_COMP_PTR_LEN = 1 + 4 + 4 + 4
S_COMPRESS = 32 # payloads below this are never fed to the encoder (large-values.md §13)

require_relative "lz4"
require_relative "xaes"
require_relative "expr"

# --- the encrypted variant (spec/fileformat/encrypted.md) -------------------------------------
# `$enc` is nil while a plaintext image is built or decoded. For an encrypted one it holds the page
# and meta keys, the nonce stream (encoder), and `tags` — every page's tag, recorded when the page is
# sealed (encoder) or when a pointer naming it is read (decoder), so a pointer binds it and a read
# checks it (§2).
$enc = nil
RESERVE = 40 # 24-byte nonce + 16-byte tag at the end of every sealed page (§1)
TAG_LEN = 16
# v95: a GiST node's capacity is an encrypted page's payload in every file, and an interior entry counts
# its child pointer at the encrypted width (gist.md §4.1).
def gist_node_cap(ps) = ps - PAGE_HEADER - RESERVE
GIST_CHILD_PTR = 4 + TAG_LEN
ZERO_TAG = ("\x00" * 16).b
ENC_FIRST_BODY = 4 # pages 2-3 are the key block
ENC_SEED = 0x4A454442 # the goldens' insecure seeded key-entropy stream (§8)
ENC_KEY = ("\x4A" * 32).b # the goldens' host key (kdf 2)

def tag_len = $enc ? TAG_LEN : 0
def first_body = $enc ? ENC_FIRST_BODY : ROOT_PAGE

# --- v53: the remap list, narrow manifest entries and the page stamp (format.md *Commit manifest*,
# *Remap list*, *Page header*; deferred-interior.md §9, manifest-crc32.md) -----------------------------
# The txid every page the writer seals carries at header offset 2 (format.md *Page header*): the
# txid of the commit writing it. build_image sets it from the image's txid; the hand-built commit
# histories set it for each commit they write.
$stamp_txid = TXID

def with_stamp(txid)
  saved = $stamp_txid
  $stamp_txid = txid
  yield
ensure
  $stamp_txid = saved
end

# The meta's manifest area [lo, hi): after the header (and an encrypted meta's tags), before an
# encrypted meta's reserve.
def manifest_area(ps, encrypted) = encrypted ? [96, ps - RESERVE] : [64, ps]

# A remap entry: parent u32, slot u16, page u32, and an encrypted file's 16-byte tag of page (§9.2).
def remap_entry_size(encrypted) = encrypted ? 10 + TAG_LEN : 10

# The entries a meta carries: one third of the manifest area at every page size (§9.2).
def remap_cap(ps, encrypted)
  lo, hi = manifest_area(ps, encrypted)
  ((hi - lo) / 3) / remap_entry_size(encrypted)
end

def remap_reserve(ps, encrypted) = remap_entry_size(encrypted) * remap_cap(ps, encrypted)

# The meta's remap list (§9.2-§9.3), keyed by [parent, slot] => [page, tag]; nil when the slot is
# structurally invalid.
def decode_remap(m, ps, encrypted, first, page_count)
  count = m.byteslice(60, 4).unpack1("N")
  return nil if count > remap_cap(ps, encrypted)

  size = remap_entry_size(encrypted)
  _, hi = manifest_area(ps, encrypted)
  at = hi - remap_reserve(ps, encrypted)
  list = {}
  targets = Set.new
  prev = nil
  count.times do
    parent, slot, page = m.byteslice(at, 10).unpack("NnN")
    tag = encrypted ? m.byteslice(at + 10, TAG_LEN).b : nil
    key = [parent, slot]
    return nil unless prev.nil? || (key <=> prev).positive?
    return nil unless parent >= first && parent < page_count && page >= first && page < page_count
    return nil if page == parent || !targets.add?(page)

    list[key] = [page, tag]
    prev = key
    at += size
  end
  return nil unless m.byteslice(at, hi - at).bytes.all?(&:zero?)

  list
end

# The stamp window (manifest-crc32.md §2.1): a page listed by a manifest must carry the low 16 bits of
# a txid in (floor, newest]. An empty or inverted window, or one of 2^16 or more, admits every stamp.
def stamp_in_window?(stamp, floor, newest)
  return true unless floor && newest > floor

  span = newest - floor
  return true if span >= 1 << 16

  d = (stamp - (floor & 0xFFFF)) & 0xFFFF
  d >= 1 && d <= span
end

# The stamp a page written by the commit at txid carries.
def stamp_of(txid) = txid & 0xFFFF

# The child pointers of an interior page, resolved through the selected meta's remap list: one lookup
# per slot, never transitive (§9.1). Returns [page, tag] pairs (tag nil in plaintext) so a walker can
# bind each child's tag just before it reads that child -- a pointer the list overrides names a page
# the node has moved off, whose number another pointer may now use with a different tag.
def interior_children(pg, parent)
  n = pg[:item_count]
  pos = 0
  kids = (0..n).map do
    index, pos = take(pg[:payload], pos, 4)
    index = index.unpack1("N")
    tag = nil
    if $enc
      tag, pos = take(pg[:payload], pos, TAG_LEN)
      raise "a pointer to no page carries a tag" if index.zero? && tag != ZERO_TAG

      tag = tag.b
    end
    [index, tag]
  end
  list = $remap || {}
  unless list.empty?
    max = $remap_max[parent]
    raise "remap entry names a slot past its parent's item count" if max && max > n

    kids.each_index do |i|
      entry = list[[parent, i]]
      kids[i] = entry if entry
    end
  end
  kids
end

# Make the selected meta's remap list the one interior reads resolve through.
def install_remap(meta)
  $remap = meta[:remap] || {}
  $remap_max = Hash.new
  $remap.each_key { |parent, slot| $remap_max[parent] = [($remap_max[parent] || 0), slot].max }
end

# Descend to a resolved child: bind its tag for the read (encrypted.md §2), then visit it.
def visit_child(child, walk)
  index, tag = child
  $enc[:tags][index] = tag if $enc && !index.zero?
  walk.call(index)
end

# The tag a pointer to page `index` carries (§2): nothing in a plaintext file, zeros for no page.
def tag_of(index)
  return "".b unless $enc
  return ZERO_TAG if index.zero?

  $enc[:tags].fetch(index)
end

# A page pointer in the variant's layout: u32 index ‖ its tag.
def ptr(index) = u32(index) + tag_of(index)

# Read a pointer, recording the tag it binds for the read of that page (decoder).
def read_ptr(buf, pos)
  ib, pos = take(buf, pos, 4)
  index = ib.unpack1("N")
  return [index, pos] unless $enc

  tag, pos = take(buf, pos, TAG_LEN)
  raise "a pointer to no page carries a tag" if index.zero? && tag != ZERO_TAG

  $enc[:tags][index] = tag.b unless index.zero?
  [index, pos]
end

def ad_prefix(role, position) = "JEDB".b + [1, role].pack("CC") + u32(position)

# Seal body page `index` (§4): the plaintext page of capacity C (header with a zero CRC; a chain
# page's successor tag leads the payload), XAES-256-GCM under the page key with a fresh nonce.
def seal_body(index, type, count, nxt, payload, flags: 0)
  ps = $enc[:ps]
  body = "\x00".b * (ps - RESERVE)
  body.setbyte(0, type)
  body.setbyte(1, flags)
  body[2, 2] = [stamp_of($stamp_txid)].pack("n") # v53: the page stamp, sealed with the page
  body[4, 4] = u32(count)
  body[8, 4] = u32(nxt)
  lead = [PAGE_OVERFLOW, 7].include?(type) ? tag_of(nxt) : "".b
  content = lead + payload
  raise "page payload overflows its page" if content.bytesize > ps - RESERVE - PAGE_HEADER

  body[PAGE_HEADER, content.bytesize] = content
  nonce = $enc[:rng].bytes(24)
  sealed = Xaes.seal($enc[:page_key], nonce, body, ad_prefix(1, index))
  tag = sealed.byteslice(-16, 16)
  $enc[:tags][index] = tag
  sealed.byteslice(0, ps - RESERVE) + nonce + tag
end

# Record a finished body page: sealed now in an encrypted image (its tag is final before any parent
# names it), else kept as fields for write_page.
def put_page(pages, index, type, count, payload, nxt, flags: 0)
  pages[index] = if $enc
                   [:sealed, seal_body(index, type, count, nxt, payload, flags: flags)]
                 else
                   [type, count, payload, nxt]
                 end
end

# The 128-byte key block for the goldens' host key (§5): draws the DEK, KDF salt and wrap nonce.
def new_key_block(rng)
  dek = rng.bytes(32)
  [wrap_key_block(dek, 1, ENC_KEY, rng), dek]
end

# The key block wrapping `dek` for `host_key` at `generation` (§5): draws the KDF salt, then the wrap
# nonce. A credential change is this at the next generation over the same DEK.
def wrap_key_block(dek, generation, host_key, rng)
  salt = rng.bytes(32)
  nonce = rng.bytes(12)
  head = "JEDK".b + u16(1) + [1, 2].pack("CC") + u64(generation) + ("\x00" * 16).b + salt + nonce
  kek = Xaes.host_kek(host_key, salt)
  block = head + Xaes.gcm_seal(kek, nonce, dek, head)
  block + u32(crc32(block))
end

# The host keys an encrypted image may be under: the goldens' (ENC_KEY, 32 bytes of 0x4A) first, then
# the simulation's keys 1–3 (32 bytes of 0x4A + n; simulation-testing.md §14 S12).
DECODE_KEYS = (0..3).map { |n| ([0x4A + n].pack("C") * 32).b }.freeze

# Unwrap a host-key key-block copy with `key` (decoder): the DEK, or nil.
def unwrap_key_block(block, key = ENC_KEY)
  return nil unless block.byteslice(0, 4) == "JEDK".b && block.byteslice(124, 4).unpack1("N") == crc32(block.byteslice(0, 124))
  return nil unless block.byteslice(4, 4) == u16(1) + [1, 2].pack("CC")

  kek = Xaes.host_kek(key, block.byteslice(32, 32))
  Xaes.gcm_open(kek, block.byteslice(64, 12), block.byteslice(76, 48), block.byteslice(0, 76))
end

# One key-block copy (§5) as [block, generation], or nil when it is not a valid host-key copy.
def key_block_copy(page)
  b = page.byteslice(0, 128)
  return nil unless b.byteslice(0, 4) == "JEDK".b && b.byteslice(124, 4).unpack1("N") == crc32(b.byteslice(0, 124))
  return nil unless b.byteslice(4, 4) == u16(1) + [1, 2].pack("CC") && b.byteslice(16, 16) == ("\x00" * 16).b
  return nil unless page.byteslice(128, page.bytesize - 128).bytes.all?(&:zero?)

  generation = b.byteslice(8, 8).unpack1("Q>")
  generation >= 1 ? [b, generation] : nil
end

# Select the key-block copy to unwrap (§5): the valid copy with the greater generation; two valid
# copies of one generation must be identical.
def select_key_block(page2, page3)
  copies = [key_block_copy(page2), key_block_copy(page3)].compact
  raise "no valid key block" if copies.empty?
  raise "key block copies disagree" if copies.size == 2 && copies[0][1] == copies[1][1] && copies[0][0] != copies[1][0]

  copies.max_by { |_, generation| generation }[0]
end

# Seal an encrypted meta page (§6): an empty-plaintext AEAD under the meta key over the slot and the
# page with its CRC and reserve zeroed (no manifest chain in a from-scratch image); CRC last.
def seal_meta(meta, slot)
  ps = meta.bytesize
  meta[32, 4] = u32(0)
  meta[ps - RESERVE, RESERVE] = "\x00".b * RESERVE
  nonce = $enc[:rng].bytes(24)
  tag = Xaes.seal($enc[:meta_key], nonce, "".b, ad_prefix(2, slot) + meta)
  meta[ps - RESERVE, RESERVE] = nonce + tag
  meta[32, 4] = u32(meta_crc(meta))
  meta
end

WIDTH = { "i16" => 2, "i32" => 4, "i64" => 8, "timestamp" => 8, "timestamptz" => 8,
          "date" => 4, "time" => 8 }.freeze
# The text-shaped scalars: `bpchar` (v60) takes every byte rule of `text` — the value codec, the leaf
# tag, large values — except the key (format.md v60).
TEXT_LIKE = %w[text bpchar].freeze

# An array (T[]) column type is the element type's string with a trailing "[]" (spec/design/array.md
# §2 — structural, no catalog object). `array_elem("i32[]")` => "i32"; nil for a non-array type.
def array_elem(type) = type.is_a?(String) && type.end_with?("[]") ? type[0...-2] : nil

# The six built-in range types map to their element (subtype) string (spec/design/ranges.md §1 —
# structural, no catalog object). `range_elem("i32range")` => "i32"; nil for a non-range type. The
# jed canonical names are used (`int4range`/`int8range` are parser-only aliases, never stored).
RANGE_ELEM = { "i32range" => "i32", "i64range" => "i64", "numrange" => "decimal",
               "tsrange" => "timestamp", "tstzrange" => "timestamptz",
               "daterange" => "date" }.freeze
def range_elem(type) = type.is_a?(String) ? RANGE_ELEM[type] : nil

# uuid-raw16 (encoding.md §2.7): the 16 raw bytes of the canonical 8-4-4-4-12 form. Used both
# as the value-codec body (fixed 16 bytes, no length prefix) and as the PRIMARY-KEY bytes
# (uuid is the first non-integer key — no sign-flip, escape, or terminator).
def uuid_to_bytes(s) = [s.delete("-")].pack("H*")

def uuid_from_bytes(bytes)
  h = bytes.unpack1("H*")
  "#{h[0, 8]}-#{h[8, 4]}-#{h[12, 4]}-#{h[16, 4]}-#{h[20, 12]}"
end

# --- declarative fixtures (mirror what the cores build via SQL) --------------

# A column. `precision`/`scale` are the decimal typmod (only meaningful for type "decimal";
# nil = an unconstrained `numeric` column, or a non-decimal column). `not_null` defaults to the
# pk flag (a PRIMARY KEY is implicitly NOT NULL). `default` is the column's CONSTANT DEFAULT value
# as the cores store it (already type-coerced): the sentinel :none = no default (flags bit2 off),
# `nil` = an explicit DEFAULT NULL, any other value = that default. `default_expr` is the column's
# EXPRESSION DEFAULT as persisted text (flags bit3, v8; e.g. "uuidv7 ( )" — the rendered token
# sequence), or nil for none; mutually exclusive with `default`. Always carried so the
# decode-side column hash compares equal (format.md stores the typmod/default only when its bit is
# set).
# `identity` is nil (not an identity column), :always (GENERATED ALWAYS), or :by_default (GENERATED
# BY DEFAULT) — the v15 column flag bits 4 (is_identity) + 5 (identity_always); an identity column
# also carries not_null + an expression default (the nextval, spec/design/sequences.md §13).
def col(name, type, pk: false, not_null: nil, precision: nil, scale: nil, varchar_len: nil,
        default: :none, default_expr: nil, identity: nil, collation: nil, temporal: nil,
        generated: nil, virtual: false)
  { name: name, type: type, pk: pk, not_null: not_null.nil? ? pk : not_null,
    precision: precision, scale: scale, varchar_len: varchar_len, default: default,
    default_expr: default_expr, identity: identity, collation: collation, temporal: temporal }
    .merge(generated ? { generated: generated } : {})
    .merge(virtual ? { virtual: true } : {})
end

# A timestamp / interval typmod (v43, spec/design/timestamp.md §8, interval.md §6.1): `fields` is the
# interval qualifier code (spec/types/datetime_units.toml, 0 = none — always 0 for a timestamp) and
# `precision` 0..6 or nil.
def temporal(fields: 0, precision: nil) = { fields: fields, precision: precision }

# A composite-type field (format.md *Composite-type entry*, v9): a name + type (a scalar string,
# or a composite type NAME for a nested composite) + NOT NULL flag + decimal typmod / varchar(n) len.
def field(name, type, not_null: false, precision: nil, scale: nil, varchar_len: nil, temporal: nil)
  { name: name, type: type, not_null: not_null, precision: precision, scale: scale,
    varchar_len: varchar_len, temporal: temporal }
end

# A composite (row) type definition (`CREATE TYPE name AS (...)`): a name + ordered field list.
def ctype(name, fields) = { name: name, fields: fields }

# A domain (v58, ../design/domain.md): a name, its declared base (a scalar, composite, enum, range,
# array, another domain `d`, or `d[]`) with the base's typmod, the NOT NULL constraint's name, the
# default's text, the collation, and the checks as [name, text, not_valid] in name order.
def dtype(name, base, not_null: nil, default: nil, collation: nil, checks: [], precision: nil,
          scale: nil, varchar_len: nil, temporal: nil)
  { name: name, base: base, domain: true, not_null: not_null, default: default, collation: collation,
    checks: checks.sort_by(&:first), precision: precision, scale: scale, varchar_len: varchar_len,
    temporal: temporal }
end

# The domains in scope (v58), keyed by name.
$dtypes = {}

# The erasure of a declared type string (domain.md §2): [erased type, typmod hash] for a domain `d`
# or `d[]`, else nil.
def erase_domain_decl(type, dtypes = $dtypes)
  element = type.end_with?("[]")
  name = element ? type.delete_suffix("[]") : type
  d = dtypes[name] or return nil
  base, tm = erase_domain_decl(d[:base], dtypes) ||
             [d[:base], { precision: d[:precision], scale: d[:scale], varchar_len: d[:varchar_len],
                          temporal: d[:temporal] }]
  # `d[]` takes the base's typmod as its element typmod (v59, ../design/array.md §13).
  return ["#{base}[]", tm] if element

  [base, tm]
end

# A column or field hash with its domain erased: the erased type and typmods, and `domain:` the
# declared type string; then a host type (v67) erased to bytea. Unchanged when the type is neither.
def erase_domain_member(m, dtypes = $dtypes)
  erased, tm = erase_domain_decl(m[:type], dtypes)
  return erase_host_member(m) unless erased

  erase_host_member(m.merge(tm).merge(type: erased, domain: m[:type]))
end

# The domains of a fixture's type list, keyed by name.
def domain_map(types) = (types || []).select { |t| t[:domain] }.to_h { |t| [t[:name], t] }

# An enum type (../design/enum.md): its labels as [label, sort key bytes] pairs in sort-key order.
# `etype` assigns CREATE TYPE … AS ENUM's keys — [0x80], then after(previous) per label (§3);
# `add:` inserts later labels as ALTER TYPE … ADD VALUE does: [label, :before|:after|nil, neighbor].
# A function definition (v76) and one of its parameters: name nil for an unnamed parameter, default
# the DEFAULT's persisted text.
# `returns:` (v79) is nil for RETURNS type, :setof for RETURNS SETOF result, :window (v80) for RETURNS
# result WINDOW, or RETURNS TABLE's columns as [name, type] pairs (result then "").
def fdef(name, params, result, kernel, version: 0, returns: nil) =
  { name: name, params: params, result: result, kernel: kernel, version: version, returns: returns }
def fparam(name, type, variadic: false, default: nil) =
  { name: name, type: type, variadic: variadic, default: default }

# Operator, aggregate and cast definitions (v77), carried in a fixture's `functions:` list beside the
# function definitions: an operator (left nil for a prefix operator; restrict 0 opaque, 1 match, 2
# matching), an aggregate (finalfunc nil for none, initcond nil for none; args [] for name(*); v78:
# moving a [msfunc, minvfunc, mstype, mfinalfunc-or-nil] list, minitcond and combinefunc nil for none;
# v81: direct the direct-argument count of an ordered-set aggregate, nil for a plain one, hypothetical
# and finalextra booleans; v82: kernel the aggregate kernel's name, with sfunc and stype nil) and a cast (context 0 explicit, 1 assignment, 2 implicit).
def odef(name, left, right, function, commutator: nil, negator: nil, restrict: 0) =
  { kind: :operator, name: name, left: left, right: right, function: function, commutator: commutator,
    negator: negator, restrict: restrict }
def adef(name, args, sfunc, stype, finalfunc: nil, initcond: nil, moving: nil, minitcond: nil, combinefunc: nil,
         direct: nil, hypothetical: false, finalextra: false, kernel: nil) =
  { kind: :aggregate, name: name, args: args, sfunc: sfunc, stype: stype, finalfunc: finalfunc, initcond: initcond,
    moving: moving, minitcond: minitcond, combinefunc: combinefunc, direct: direct, hypothetical: hypothetical,
    finalextra: finalextra, kernel: kernel }
def cdef(source, target, function, context: 0) =
  { kind: :cast, source: source, target: target, function: function, context: context }

def etype(name, labels, add: [])
  pairs = []
  labels.each { |l| pairs << [l, enum_key_between(pairs.last&.last, nil)] }
  add.each do |label, side, neighbor|
    at = side.nil? ? pairs.size : pairs.index { |p| p[0] == neighbor } + (side == :after ? 1 : 0)
    lo = at.zero? ? nil : pairs[at - 1][1]
    hi = pairs[at]&.last
    pairs.insert(at, [label, enum_key_between(lo, hi)])
  end
  { name: name, labels: pairs }
end

# The sort-key assignment pin (../design/enum.md §3): a key strictly between `lo` and `hi` (either
# nil = no neighbor). Keys are binary strings; every byte 01..FF, the last not 01.
def enum_key_between(lo, hi)
  return "\x80".b if lo.nil? && hi.nil?
  return enum_key_after(lo) if hi.nil?
  return enum_key_before(hi) if lo.nil?

  pad = ->(i) { i < lo.bytesize ? lo.getbyte(i) : 0x01 }
  n = 0
  n += 1 while pad.(n) == hi.getbyte(n)
  a = pad.(n)
  b = hi.getbyte(n)
  if b - a >= 2
    hi.byteslice(0, n) + [(a + b) / 2].pack("C")
  elsif hi.bytesize > n + 1
    hi.byteslice(0, n + 1)
  else
    hi.byteslice(0, n) + [a].pack("C") + (n + 1 < lo.bytesize ? enum_key_after(lo.byteslice((n + 1)..)) : "\x80".b)
  end
end

def enum_key_after(k)
  return [k.getbyte(0) + 1].pack("C") if k.getbyte(0) < 0xFF

  "\xFF".b + (k.bytesize > 1 ? enum_key_after(k.byteslice(1..)) : "\x80".b)
end

def enum_key_before(k)
  b = k.getbyte(0)
  return [b - 1].pack("C") if b >= 0x03
  return "\x01\x80".b if b == 0x02

  "\x01".b + enum_key_before(k.byteslice(1..))
end

# --- host types (v67, ../design/host-types.md) ------------------------------------------------
#
# A host type is registered by the host, not stored as a catalog entry: the file records its identity
# (the descriptor) wherever it is used. The goldens are written with the inet and layouts example
# extensions (host-types.md §11), so their types are the host types in scope for every fixture. A
# member (a column or field hash) of a host type, or an array of one, is ERASED to the built-in type
# of its layout class (v68, host_class_type) with `host:` its descriptor hash — type code 25 is that
# type for every byte rule but the descriptor.
#
# `cls` is the class's `code` in ../types/layout_classes.toml (varbytes 0, bool 1 (v71), int16 2, int32 3,
# int64 4, bytes 7; from v83 float32 5, float64 6, interval 8, decimal 9, jsonb 10), `width` the n of bytes(n), `gist` whether the type registers its own GiST opclass, `kind`
# the descriptor's flags bits 0–4 (v69, host-types.md §2.3: 0x07 a custom key, 0x18 not comparable),
# `typmod` a use's type modifier (v70, host-types.md §2.5: flags bit 5 and an i32), nil for none — a
# property of the use, not of the type's identity. `rule` is a type's class rule (v73, host-types.md
# §2.5): typmod → [cls, width], the class a use with that typmod records and stores in; `cls`/`width`
# are then the class of a use without one. A use's hash (host_type_of) carries the use's class and no
# rule.
#
# `dec_pack` (v89) marks a decimal-class type naming decimal_io: its typmod is numeric(p,s)'s packing, and
# a table column declared with one takes numeric(p,s)'s fixed-width slot (directory flags bit 7).
def htype(name, component, version = 0, cls: 0, width: nil, gist: false, kind: 0, typmod: nil, rule: nil, dec_pack: false)
  { name: name, component: component, version: version, cls: cls, width: width, gist: gist, kind: kind,
    typmod: typmod, dec_pack: dec_pack }.merge(rule ? { rule: rule } : {})
end

# The fields of a use's descriptor (htype's, without a rule).
HTYPE_FIELDS = %i[name component version cls width gist kind typmod dec_pack].freeze

HOST_KIND_CUSTOM_KEY = 0x07
HOST_KIND_NOT_COMPARABLE = 0x18

HOST_CLASS_VARBYTES = 0
HOST_CLASS_BOOL = 1
HOST_CLASS_BYTES = 7
HOST_INT_CLASSES = { 2 => "i16", 3 => "i32", 4 => "i64" }.freeze
# v83: the classes whose host values are the built-in value of the class (f32, f64, interval, decimal,
# jsonb) — a host type of one takes every byte rule of that built-in type (decimal's variable-width
# codec; from v89 a table column of a type naming decimal_io declared with a typmod takes numeric(p,s)'s
# fixed slot, `dec_pack`), and none takes a class rule or its own GiST opclass (builtin-registration.md
# §7 step 6c item 6d, step 7f).
HOST_CARRIED_CLASSES = { 5 => "f32", 6 => "f64", 8 => "interval", 9 => "decimal", 10 => "jsonb" }.freeze

HOST_TYPES = { "inet" => htype("inet", "jed.example/inet", gist: true),
               "cidr" => htype("cidr", "jed.example/inet", gist: true),
               "ord16" => htype("ord16", "jed.example/layouts", cls: 2),
               "ord32" => htype("ord32", "jed.example/layouts", cls: 3),
               "ord64" => htype("ord64", "jed.example/layouts", cls: 4),
               "hex3" => htype("hex3", "jed.example/layouts", cls: HOST_CLASS_BYTES, width: 3),
               "hex8" => htype("hex8", "jed.example/layouts", cls: HOST_CLASS_BYTES, width: 8),
               "hex16" => htype("hex16", "jed.example/layouts", cls: HOST_CLASS_BYTES, width: 16),
               "icase" => htype("icase", "jed.example/layouts", kind: HOST_KIND_CUSTOM_KEY),
               "opaque" => htype("opaque", "jed.example/layouts", kind: HOST_KIND_NOT_COMPARABLE),
               "bounded" => htype("bounded", "jed.example/layouts"),
               "step64" => htype("step64", "jed.example/layouts", cls: 4),
               "flag" => htype("flag", "jed.example/layouts", cls: HOST_CLASS_BOOL),
               # v83 (builtin-registration.md §7 step 6c item 6d): a type of each class whose values are
               # the class's built-in value — celsius (float64), kelvin (float32_io), money2 (decimal_io),
               # lapse (interval_io), doc (jsonb_io) — and tod (time_io, int64).
               "celsius" => htype("celsius", "jed.example/layouts", cls: 6),
               "kelvin" => htype("kelvin", "jed.example/layouts", cls: 5),
               "money2" => htype("money2", "jed.example/layouts", cls: 9, dec_pack: true),
               "lapse" => htype("lapse", "jed.example/layouts", cls: 8),
               "doc" => htype("doc", "jed.example/layouts", cls: 10),
               "tod" => htype("tod", "jed.example/layouts", cls: 4),
               # v88 (builtin-registration.md §7 step 7e): wordset (varbytes) with a GIN opclass.
               "wordset" => htype("wordset", "jed.example/layouts"),
               # v73 class rules (host-types.md §11.1): tag(n) stores as bytes(n), scaled(p) as int16 for
               # p ≤ 4, int32 for p ≤ 9, int64 otherwise.
               "tag" => htype("tag", "jed.example/layouts", rule: ->(n) { [HOST_CLASS_BYTES, n] }),
               "scaled" => htype("scaled", "jed.example/layouts", cls: 4,
                                                                  rule: lambda { |p|
                                                                    [p <= 4 ? 2 : (p <= 9 ? 3 : 4), nil]
                                                                  }) }.freeze

# The host type use a declared type string names, with its typmod (v70) and its class (v73): `name` or
# `name(n)` for a type of htypes whose typmod_in reads one modifier n as n (the layouts extension's
# bounded, step64, tag and scaled, host-types.md §11.1); nil for any other string. A use with a typmod
# takes its type's class rule's class (a decoded type's: the class its uses with that typmod record).
def host_type_of(type, htypes = HOST_TYPES)
  if type =~ /\A([a-z_][a-z0-9_]*)\((\d+),(-?\d+)\)\z/
    # A type naming decimal_io (v89): `name(p,s)`, numeric's packing p << 16 | s.
    h = htypes[Regexp.last_match(1)] or return nil
    raise "host type #{h[:name]} takes no (p,s) typmod" unless h[:dec_pack]

    return h.slice(*HTYPE_FIELDS).merge(typmod: (Regexp.last_match(2).to_i << 16) | (Regexp.last_match(3).to_i & 0xFFFF))
  end
  if type =~ /\A([a-z_][a-z0-9_]*)\((\d+)\)\z/
    h = htypes[Regexp.last_match(1)] or return nil
    n = Regexp.last_match(2).to_i
    use = h.slice(*HTYPE_FIELDS).merge(typmod: n)
    if h[:rule]
      cls, width = h[:rule].call(n)
      use = use.merge(cls: cls, width: width)
    elsif h[:uses]&.key?(n)
      cls, width = h[:uses][n]
      use = use.merge(cls: cls, width: width)
    end
    return use
  end
  htypes[type]&.slice(*HTYPE_FIELDS)
end

# A decoded host use's type string: the name, with `(typmod)` when the use carries one (v70).
def host_use_name(h)
  return h[:name] unless h[:typmod]
  return "#{h[:name]}(#{h[:typmod] >> 16},#{[h[:typmod] & 0xFFFF].pack('n').unpack1('s>')})" if h[:dec_pack]

  "#{h[:name]}(#{h[:typmod]})"
end

# A custom-key host type's key (host-types.md §2.3), by name: the layouts extension's icase lowers ASCII
# letters. Its B-tree key image is the key under bytea-terminated-escape.
HOST_KEYS = { "icase" => ->(body) { body.b.tr("A-Z", "a-z") } }.freeze

HOST_FLAG_GIST = 0x40
HOST_FLAG_DEC_PACK = 0x80

# The built-in type a host type's bytes are, by its class (host-types.md §8): bytea for varbytes, the
# integer of an integer class, boolean for bool (v71); for bytes(n), uuid at n = 16, the integer of that width at n = 2, 4 or 8
# (its n bytes are the int-be-signflip body of that integer in every byte rule, base plus offsets
# included — a fixture writes such a value as that integer), else the generic `bytes(n)` below.
def host_class_type(h)
  return "bytea" if h[:cls] == HOST_CLASS_VARBYTES
  return "boolean" if h[:cls] == HOST_CLASS_BOOL
  return HOST_INT_CLASSES.fetch(h[:cls]) if HOST_INT_CLASSES.key?(h[:cls])
  return HOST_CARRIED_CLASSES.fetch(h[:cls]) if HOST_CARRIED_CLASSES.key?(h[:cls])
  raise "host type #{h[:name]}: class #{h[:cls]} is not one a host may claim" unless h[:cls] == HOST_CLASS_BYTES

  { 16 => "uuid", 2 => "i16", 4 => "i32", 8 => "i64" }.fetch(h[:width], "bytes(#{h[:width]})")
end

# The generic bytes(n) type's width, or nil: n raw bytes with no length prefix in the value codec, a
# fixed n-byte leaf slot, the bytes themselves as an unframed key (so a primary-key member is elided).
def bytes_n_width(type) = type.is_a?(String) && type =~ /\Abytes\((\d+)\)\z/ ? Regexp.last_match(1).to_i : nil

# The built-in type names and aliases a host type may not take (host-types.md §2): every scalar and
# range id and alias of spec/types/, and the parser-only names.
def builtin_type_names
  @builtin_type_names ||= begin
    names = %w[record char character bpchar time varchar]
    %w[scalars.toml ranges.toml].each do |f|
      File.read(File.join(__dir__, "../types", f)).each_line do |line|
        names << Regexp.last_match(1) if line =~ /\Aid\s*=\s*"([^"]+)"/
        names.concat(Regexp.last_match(1).scan(/"([^"]+)"/).flatten) if line =~ /\Aaliases\s*=\s*\[(.*)\]/
      end
    end
    names.to_set
  end
end

# The host types the decoder has met, keyed by name: every use of a name must carry one identity (a
# use's typmod is not part of it, v70). From v73 a use with a typmod records the class its type's class
# rule names for it, which may differ from the class of a use without one (host-types.md §2.5, §8): the
# identity's class is then that of the uses without a typmod, `uses` maps each typmod to its recorded
# class — one per typmod — and every class recorded for a name is of one lane value (the integer classes,
# or varbytes and bytes(n)). The reader cannot know the rule itself (it is the host's), but a type the
# goldens register with one (HOST_TYPES) must record its rule's class.
$read_htypes = {}

def host_lane_value(cls)
  return :int if HOST_INT_CLASSES.key?(cls)
  return :bool if cls == HOST_CLASS_BOOL
  return HOST_CARRIED_CLASSES.fetch(cls).to_sym if HOST_CARRIED_CLASSES.key?(cls)

  :bytes
end

def register_read_host_type(h)
  name = h[:name]
  ident = h.slice(:name, :component, :version, :gist, :kind, :dec_pack)
  prev = $read_htypes[name]
  raise "host type #{name} is recorded with two identities" if prev && prev.slice(*ident.keys) != ident
  raise "host type #{name} is recorded with classes of two lane values" if prev && host_lane_value(prev[:cls]) != host_lane_value(h[:cls])

  entry = prev || h.merge(typmod: nil, uses: {}, cls_known: false)
  if h[:typmod]
    use = [h[:cls], h[:width]]
    raise "host type #{name}(#{h[:typmod]}) is recorded with two classes" if entry[:uses].key?(h[:typmod]) && entry[:uses][h[:typmod]] != use
    if (rule = HOST_TYPES.dig(name, :rule)) && rule.call(h[:typmod]) != use
      raise "host type #{name}(#{h[:typmod]}) records class #{use.inspect}, its class rule names #{rule.call(h[:typmod]).inspect}"
    end

    entry = entry.merge(uses: entry[:uses].merge(h[:typmod] => use))
  elsif entry[:cls_known]
    raise "host type #{name} is recorded with two identities" if [entry[:cls], entry[:width]] != [h[:cls], h[:width]]
  else
    entry = entry.merge(cls: h[:cls], width: h[:width], cls_known: true)
  end
  $read_htypes[name] = entry
end

# A member erased to its class's built-in type (host_class_type) when its type is a host type or an
# array of one; else unchanged.
def erase_host_member(m, htypes = HOST_TYPES)
  element = m[:type].end_with?("[]")
  h = host_type_of(element ? m[:type].delete_suffix("[]") : m[:type], htypes) or return m
  t = host_class_type(h)
  m.merge(type: element ? "#{t}[]" : t, host: h)
end

# --- the type directory (v74, format.md *Type directory entry*, *Type reference*; layout-classes.md §13.8)
#
# Catalog group 10 holds one entry per scalar type the catalog's references name, preloaded or host,
# keyed by the type's name. A reference is code 26 ‖ u16 index ‖ i32 typmod, the index the entry's
# 0-based rank in the group's key order. A preloaded type's entry has the empty component id, version 1,
# its class's code and its scalars.toml rules as flags; a host type's is its identity. When flags bit 5
# is set, pairs i32 typmod ‖ u8 class ‖ [u8 n] follow, ascending by typmod: the class each typmod the
# references use stores in where it differs from the entry's class (7i).

TYPE_REF_SCALAR = 26
PRELOADED_TYPE_VERSION = 1
TYPE_DIR_FLAG_PAIRS = 0x20
INTERVAL_NO_PRECISION = 0xFFFF

# The class codes of ../types/layout_classes.toml, by id.
def layout_class_codes
  @layout_class_codes ||= begin
    codes = {}
    id = nil
    File.read(File.join(__dir__, "../types/layout_classes.toml")).each_line do |line|
      id = Regexp.last_match(1) if line =~ /\Aid\s*=\s*"([^"]+)"/
      codes[id] = Regexp.last_match(1).to_i if line =~ /\Acode\s*=\s*(\d+)/ && id
    end
    codes.freeze
  end
end

# The preloaded types (../types/scalars.toml, one [[type]] each) as directory identities, by name: class
# code and n (bytes(n) only), and flags from the type's rules — custom equality, order and key set bits
# 0–2, no equality and no order bits 3–4 (§13.8 item 3).
def preloaded_types
  @preloaded_types ||= begin
    types = {}
    cur = nil
    flush = lambda do
      next unless cur

      cls = cur[:class]
      width = nil
      if cls =~ /\Abytes\((\d+)\)\z/
        width = Regexp.last_match(1).to_i
        cls = "bytes"
      end
      flags = 0
      flags |= 0x01 if cur[:equality] == "custom"
      flags |= 0x02 if cur[:order] == "custom"
      flags |= 0x04 if cur[:key] == "custom"
      flags |= 0x08 if cur[:equality] == "none"
      flags |= 0x10 if cur[:order] == "none"
      types[cur[:id]] = { name: cur[:id], component: "", version: PRELOADED_TYPE_VERSION,
                          cls: layout_class_codes.fetch(cls), width: width, flags: flags }
    end
    File.read(File.join(__dir__, "../types/scalars.toml")).each_line do |line|
      if line.start_with?("[[type]]")
        flush.call
        cur = {}
      elsif cur && line =~ /\A(id|class|equality|order|key)\s*=\s*"([^"]+)"/
        cur[Regexp.last_match(1).to_sym] = Regexp.last_match(2)
      end
    end
    flush.call
    types.freeze
  end
end

# The interval qualifier codes of ../types/datetime_units.toml → the qualifier's least field.
def interval_qualifier_least
  @interval_qualifier_least ||= File.read(File.join(__dir__, "../types/datetime_units.toml"))
                                    .scan(/\{ code = (\d+), name = "[^"]+", least = "([a-z]+)"/)
                                    .to_h { |c, l| [c.to_i, l] }.freeze
end

# A preloaded type's typmod, packed into a reference's i32 from a member's typmod hash (§13.8 item 5);
# −1 for none and for every type that takes none.
def pack_typmod(type, tm)
  tm ||= {}
  case type
  when "text", "bpchar" then tm[:varchar_len] || -1
  when "decimal" then tm[:precision] ? (tm[:precision] << 16) | ((tm[:scale] || 0) & 0xFFFF) : -1
  when "timestamp", "timestamptz", "time" then tm.dig(:temporal, :precision) || -1
  when "interval"
    fields = tm.dig(:temporal, :fields) || 0
    prec = tm.dig(:temporal, :precision)
    fields.zero? && prec.nil? ? -1 : (fields << 16) | (prec || INTERVAL_NO_PRECISION)
  else -1
  end
end

# The typmod hash a preloaded type's packed typmod stands for (inverse of pack_typmod); a value that is
# not one pack_typmod writes for the type is corrupt.
def unpack_typmod(type, v)
  none = { precision: nil, scale: nil, varchar_len: nil, temporal: nil }
  return none if v == -1

  case type
  when "text", "bpchar"
    raise "invalid #{type} typmod #{v}" unless v.between?(1, 10_485_760)

    none.merge(varchar_len: v)
  when "decimal"
    p = v >> 16
    s = [v & 0xFFFF].pack("n").unpack1("s>")
    raise "invalid decimal typmod #{v}" unless p.between?(1, 1000) && s.between?(-1000, 1000)

    none.merge(precision: p, scale: s)
  when "timestamp", "timestamptz", "time"
    raise "invalid #{type} typmod #{v}" unless v.between?(0, 6)

    none.merge(temporal: temporal(precision: v))
  when "interval"
    fields = v >> 16
    prec = v & 0xFFFF
    raise "invalid interval typmod #{v}" if fields.zero? && prec == INTERVAL_NO_PRECISION
    raise "invalid interval typmod #{v}" unless prec == INTERVAL_NO_PRECISION || prec <= 6
    unless fields.zero?
      least = interval_qualifier_least[fields] or raise "invalid interval typmod #{v}"
      raise "invalid interval typmod #{v}" if prec != INTERVAL_NO_PRECISION && least != "second"
    end
    none.merge(temporal: temporal(fields: fields, precision: prec == INTERVAL_NO_PRECISION ? nil : prec))
  else
    raise "type #{type} takes no typmod, the reference has #{v}"
  end
end

# A class code and its n: n only for bytes(n).
def dir_class(cls, width) = [cls, cls == HOST_CLASS_BYTES ? width : nil]

def dir_class_bytes(cls, width)
  out = [cls].pack("C")
  out << [width].pack("C") if cls == HOST_CLASS_BYTES
  out
end

# A host type use's directory identity: the registered type's (HOST_TYPES, whose cls is the class of a
# use without a typmod), with the GiST opclass flag and the kind bits.
def host_ident(h)
  t = HOST_TYPES[h[:name]] || h
  cls, width = dir_class(t[:cls], t[:width])
  { name: h[:name], component: h[:component], version: h[:version], cls: cls, width: width,
    flags: (h[:gist] ? HOST_FLAG_GIST : 0) | (t[:dec_pack] ? HOST_FLAG_DEC_PACK : 0) | h[:kind] }
end

# The directory of a catalog being encoded. A collecting directory records each reference's identity
# and the class of each typmod it uses, and writes index 0; build! turns it into the writing directory,
# which writes each name's rank, and returns its entries as [key, body] records.
class TypeDirectory
  def initialize
    @uses = {}
    @index = nil
  end

  def ref(ident, typmod, use_cls, use_width)
    out = [TYPE_REF_SCALAR].pack("C")
    if @index
      out << u16(@index.fetch(ident[:name])) << [typmod].pack("l>")
      return out
    end
    u = (@uses[ident[:name]] ||= { ident: ident, pairs: {} })
    raise "type #{ident[:name]} is referenced with two identities" unless u[:ident] == ident

    use = dir_class(use_cls, use_width)
    if typmod >= 0 && use != [ident[:cls], ident[:width]]
      raise "type #{ident[:name]}(#{typmod}) is referenced with two classes" if u[:pairs].key?(typmod) && u[:pairs][typmod] != use

      u[:pairs][typmod] = use
    end
    out << u16(0) << [typmod].pack("l>")
  end

  def build!
    names = @uses.keys.sort_by(&:b)
    raise "more than 65535 scalar types" if names.size > 0xFFFF

    @index = names.each_with_index.to_h
    names.map do |n|
      u = @uses[n]
      id = u[:ident]
      body = u16(id[:component].bytesize) + id[:component].b + u32(id[:version]) + dir_class_bytes(id[:cls], id[:width])
      pairs = u[:pairs].sort_by(&:first)
      body << [id[:flags] | (pairs.empty? ? 0 : TYPE_DIR_FLAG_PAIRS)].pack("C")
      unless pairs.empty?
        body << u16(pairs.size)
        pairs.each { |tm, (cls, width)| body << [tm].pack("l>") << dir_class_bytes(cls, width) }
      end
      [cat_key(CAT_TYPEDIR, n), body]
    end
  end
end

$tdir = nil

# The reference of a preloaded type `type` (a scalars.toml id) declared with the typmod hash `tm`.
def scalar_ref(type, tm = {})
  id = preloaded_types.fetch(type) { raise "no preloaded type #{type}" }
  $tdir.ref(id, pack_typmod(type, tm), id[:cls], id[:width])
end

# The reference of a host type use (host_type_of's hash): its typmod, and the class it stores in.
def host_ref(h) = $tdir.ref(host_ident(h), h[:typmod] || -1, h[:cls], h[:width])

# --- reading the directory

# One directory entry's body, validated as a reader must (§13.8): a preloaded entry must be the preloaded
# type exactly (a mismatch is unavailable — a Go/Rust/TS open reports XX002 or a placeholder; the
# reference reader rejects it), a host entry a valid host identity; pairs only on a plain (kind 0,
# no GiST) type, ascending, non-negative, each a class other than the entry's and of its lane value.
def decode_type_dir_entry(name, body)
  component, pos = take_str(body, 0)
  vb, pos = take(body, pos, 4)
  cb, pos = take(body, pos, 1)
  cls = cb.getbyte(0)
  raise "type #{name}: unknown class #{cls}" unless layout_class_codes.value?(cls)

  width = nil
  if cls == HOST_CLASS_BYTES
    wb, pos = take(body, pos, 1)
    width = wb.getbyte(0)
    raise "type #{name}: bytes width 0" if width.zero?
  end
  fb, pos = take(body, pos, 1)
  flags = fb.getbyte(0)
  # Bit 7 (v89): a decimal-class host type naming decimal_io.
  raise "type #{name}: flag bit 7 on a class but decimal or a preloaded type" if
    flags.anybits?(HOST_FLAG_DEC_PACK) && (cls != 9 || component.empty?)

  pairs = {}
  if flags.anybits?(TYPE_DIR_FLAG_PAIRS)
    nb, pos = take(body, pos, 2)
    raise "type #{name}: a pair flag with no pairs" if nb.unpack1("n").zero?

    prev = nil
    nb.unpack1("n").times do
      tb, pos = take(body, pos, 4)
      tm = tb.unpack1("l>")
      raise "type #{name}: a negative pair typmod" if tm.negative?
      raise "type #{name}: pairs are not ascending" if prev && tm <= prev

      prev = tm
      pc, pos = take(body, pos, 1)
      pcls = pc.getbyte(0)
      pw = nil
      if pcls == HOST_CLASS_BYTES
        pwb, pos = take(body, pos, 1)
        pw = pwb.getbyte(0)
        raise "type #{name}: bytes width 0" if pw.zero?
      end
      raise "type #{name}: pair class #{pcls} is not one a class rule may name" unless
        [HOST_CLASS_VARBYTES, HOST_CLASS_BOOL, HOST_CLASS_BYTES, *HOST_INT_CLASSES.keys].include?(pcls)
      raise "type #{name}: a pair names the entry's class" if [pcls, pw] == [cls, width]
      raise "type #{name}: a pair class of another lane value" if host_lane_value(pcls) != host_lane_value(cls)

      pairs[tm] = [pcls, pw]
    end
  end
  raise "trailing bytes in the type directory entry #{name}" unless pos == body.bytesize

  name = name.dup.force_encoding("UTF-8")
  component = component.force_encoding("UTF-8")
  kind = flags & 0x1F
  gist = flags.anybits?(HOST_FLAG_GIST)
  slot = { name: name, component: component, version: vb.unpack1("N"), cls: cls, width: width, flags: flags & ~TYPE_DIR_FLAG_PAIRS,
           pairs: pairs, used: false, typmods: Set.new }
  if component.empty?
    want = preloaded_types[name] or raise "type #{name}: an empty component id on a type that is not preloaded"
    got = slot.slice(:name, :component, :version, :cls, :width, :flags)
    raise "type #{name}: the directory entry differs from the preloaded type" unless got == want
    raise "type #{name}: class-rule pairs on a preloaded type" unless pairs.empty?

    return slot.merge(preloaded: true)
  end
  raise "invalid host type name #{name.inspect}" unless name.b.match?(/\A[a-z_][a-z0-9_]*\z/) && name.bytesize <= 63
  raise "host type name #{name.inspect} is a built-in type name" if builtin_type_names.include?(name)
  raise "host type #{name}: class #{cls} is not one a host may claim" unless
    [HOST_CLASS_VARBYTES, HOST_CLASS_BOOL, HOST_CLASS_BYTES, *HOST_INT_CLASSES.keys, *HOST_CARRIED_CLASSES.keys].include?(cls)
  raise "host type #{name}: kind #{kind}" unless kind.zero? ||
    ([HOST_KIND_CUSTOM_KEY, HOST_KIND_NOT_COMPARABLE].include?(kind) && cls == HOST_CLASS_VARBYTES)
  raise "host type #{name}: a GiST opclass on a class but varbytes, bytes(n), bool and the integers (v86)" if gist &&
    ![HOST_CLASS_VARBYTES, HOST_CLASS_BYTES, HOST_CLASS_BOOL, *HOST_INT_CLASSES.keys].include?(cls)
  raise "host type #{name}: class-rule pairs on a custom-key, non-comparable or GiST type" if !pairs.empty? && (kind != 0 || gist)

  slot.merge(preloaded: false, gist: gist, kind: kind, dec_pack: flags.anybits?(HOST_FLAG_DEC_PACK))
end

# The directory a catalog read is decoding against (decode_catalog reads group 10 first).
$read_dir = []

# Read a reference after its code byte 26 → [type string, typmod hash, host use or nil, pos]. A host use
# is registered (register_read_host_type) and its type string is its use name, erased later.
def read_type_ref(buf, pos)
  ib, pos = take(buf, pos, 2)
  tb, pos = take(buf, pos, 4)
  idx = ib.unpack1("n")
  typmod = tb.unpack1("l>")
  slot = $read_dir[idx] or raise "type reference #{idx} past the directory's #{$read_dir.size} entries"
  raise "type reference typmod #{typmod}" if typmod < -1

  slot[:used] = true
  if slot[:preloaded]
    return [slot[:name], unpack_typmod(slot[:name], typmod), nil, pos]
  end

  slot[:typmods] << typmod if typmod >= 0
  # A use of a type naming decimal_io records numeric(p,s)'s packing (v89).
  unpack_typmod("decimal", typmod) if slot[:dec_pack] && typmod >= 0
  cls, width = slot[:pairs].fetch(typmod, [slot[:cls], slot[:width]])
  h = htype(slot[:name], slot[:component], slot[:version], cls: cls, width: width, gist: slot[:gist], kind: slot[:kind],
                                                           typmod: typmod >= 0 ? typmod : nil, dec_pack: slot[:dec_pack])
  register_read_host_type(h)
  [host_use_name(h), { precision: nil, scale: nil, varchar_len: nil, temporal: nil }, h, pos]
end

# Read a code-26 reference (the code byte included) that carries no typmod: a range element or a
# function signature's type.
def read_plain_type_ref(buf, pos, what)
  cb, pos = take(buf, pos, 1)
  raise "#{what}: type code #{cb.getbyte(0)} is not a type reference" unless cb.getbyte(0) == TYPE_REF_SCALAR

  type, _tm, h, pos2 = read_type_ref(buf, pos)
  raise "#{what}: a type modifier" unless buf.byteslice(pos + 2, 4).unpack1("l>") == -1

  [type, h, pos2]
end

# Read a range's element reference (code 17 already consumed) → [range name, pos].
def read_range_elem(buf, pos)
  type, h, pos = read_plain_type_ref(buf, pos, "range element")
  raise "type #{type} is not a range element subtype" if h

  [RANGE_ELEM.key(type) || raise("type #{type} is not a range element subtype"), pos]
end

# After a whole catalog is read: every entry is used, and every pair's typmod is one a reference uses.
def check_type_directory!
  $read_dir.each do |s|
    raise "type directory entry #{s[:name]} is used by no reference" unless s[:used]

    s[:pairs].each_key do |tm|
      raise "type #{s[:name]}: a pair for typmod #{tm}, which no reference uses" unless s[:typmods].include?(tm)
    end
  end
end

# The inet example extension's body (host-types.md §11): family ‖ network ‖ bits ‖ address, from the
# text `address[/bits]` (bits default to the address width). A cidr's address is its network.
def inet_body(text, cidr: false)
  addr, bits = text.split("/", 2)
  ip = IPAddr.new(addr)
  raw = ip.hton.b
  width = raw.bytesize * 8
  bits = bits ? Integer(bits, 10) : width
  raise "inet mask length out of range" unless bits.between?(0, width)

  network = inet_mask(raw, bits)
  raise "cidr #{text} has bits set right of the mask" if cidr && network != raw

  [ip.ipv4? ? 0x04 : 0x06].pack("C") + network + [bits].pack("C") + raw
end

def cidr_body(text) = inet_body(text, cidr: true)

# `bytes` with every bit after the first `bits` cleared.
def inet_mask(bytes, bits)
  bytes.bytes.each_with_index.map do |b, i|
    keep = (bits - 8 * i).clamp(0, 8)
    b & (0xFF00 >> keep) & 0xFF
  end.pack("C*")
end

# masklen(inet) -> i32: the body's bits byte.
def inet_masklen(body) = body.getbyte(1 + (body.getbyte(0) == 0x04 ? 4 : 16))

# The host functions the goldens' expressions call, evaluated over erased values: name -> the
# argument host types, the result type and the function over the argument values.
HOST_FUNCTIONS = { "masklen" => { args: ["inet"], result: "i32", fn: ->(body) { inet_masklen(body) } } }.freeze

# inet_ops (host-types.md §11): a leaf bound is family ‖ bits ‖ the network's first ceil(bits/8) bytes.
def inet_leaf_bound(body)
  len = body.getbyte(0) == 0x04 ? 4 : 16
  bits = body.getbyte(1 + len)
  [body.getbyte(0), bits].pack("CC") + body.byteslice(1, (bits + 7) / 8)
end

# The leading bits (within the first n) on which two prefixes agree (PostgreSQL's bitncommon).
def inet_bitncommon(l, r, n)
  common = 0
  while common < n
    byte = common / 8
    bit = 0x80 >> (common % 8)
    break unless (l.getbyte(byte) & bit) == (r.getbyte(byte) & bit)

    common += 1
  end
  common
end

# inet_ops union: the prefix two bounds share; family 0 (covering both families) when they differ.
def inet_union(x, y)
  return "\x00\x00".b if x.getbyte(0).zero? || y.getbyte(0).zero? || x.getbyte(0) != y.getbyte(0)

  n = [x.getbyte(1), y.getbyte(1)].min
  pad = ->(p) { p + "\x00".b * [((n + 7) / 8) - p.bytesize, 0].max }
  xp = pad.(x.byteslice(2..))
  n = inet_bitncommon(xp, pad.(y.byteslice(2..)), n)
  [x.getbyte(0), n].pack("CC") + inet_mask(xp.byteslice(0, (n + 7) / 8), n)
end

# The host GIN opclasses (v88), keyed by host type name: extract_value over a stored body (the layouts
# extension's wordset_ops: the comma-separated words, empty ones dropped).
HOST_GIN_OPCLASSES = { "wordset" => { name: "wordset_ops", extract: ->(body) { body.b.split(",".b).reject(&:empty?) } } }.freeze

# The host GiST opclasses, keyed by host type name: leaf key and union over bound bytes.
HOST_GIST_OPCLASSES = { "inet" => { name: "inet_ops", leaf: ->(v) { inet_leaf_bound(v) }, union: ->(a, b) { inet_union(a, b) } },
                        "cidr" => { name: "inet_ops", leaf: ->(v) { inet_leaf_bound(v) }, union: ->(a, b) { inet_union(a, b) } } }.freeze

# A sequence definition (`CREATE SEQUENCE name ...`, spec/design/sequences.md §3). The six i64
# fields + the cycle/is_called flags exactly as the cores persist them; `last_value` defaults to
# `start` (a fresh sequence). `owned_by` is `[table, column_ordinal]` for a `serial` column's OWNED
# sequence (§12, v14), else `nil`. The on-disk entry is fixed-width through the flags byte, with the
# owner reference a conditional tail (format.md *Sequence entry*).
def seq(name, increment:, min_value:, max_value:, start:, cache: 1, cycle: false,
        last_value: nil, is_called: false, owned_by: nil)
  { name: name, increment: increment, min_value: min_value, max_value: max_value,
    start: start, cache: cache, cycle: cycle,
    last_value: last_value.nil? ? start : last_value, is_called: is_called, owned_by: owned_by }
end

# A composite type defined, persisted, AND used by a stored column (S3 — composite.md §4). The
# value codec is pinned: row 1 has both fields present; row 2's `zip` is NULL (the bitmap's bit 1
# is set and the field contributes ZERO body bytes). A composite value is the field-value array;
# `nil` is a NULL field. The composite column's expression DEFAULT (v44) pins its flags bit3 + the
# expr-text after the type name. The cores build this via
#   CREATE TYPE addr AS (street text NOT NULL, zip i32)
#   CREATE TABLE t (id i32 PRIMARY KEY, home addr DEFAULT ROW('Elm', 1))
#   INSERT (1, ROW('Main', 90210)); INSERT (2, ROW('Oak', NULL))
COMPOSITE_TYPE_TABLE = {
  types: [ctype("addr", [field("street", "text", not_null: true), field("zip", "i32")])],
  tables: [{ name: "t", columns: [col("id", "i32", pk: true),
                                  col("home", "addr", default_expr: "row ( 'Elm' , 1 )")],
             rows: [[1, ["Main", 90210]], [2, ["Oak", nil]]] }]
}.freeze

# A table whose PRIMARY KEY is a COMPOSITE-TYPED column (the third container key,
# `composite-field-slots`, ../design/encoding.md §2.15 / composite.md §6) — distinct from the
# multi-column COMPOSITE_PK_TABLE below (a flat tuple of scalar columns). The stored key is the
# concatenation of the per-field §2.2 nullable slots: `0x00`‖text-terminated-escape(street) then
# `0x00`‖int-be-signflip(zip) — a recursive container key, self-delimiting by fixed arity (no
# terminator). Rows are listed in ascending composite-sort-key order (lexicographic — street, then
# zip breaking the 'Main' tie); the cores INSERT in this order (the tree shape is order-sensitive).
# The cores build this via
#   CREATE TYPE addr AS (street text NOT NULL, zip i32 NOT NULL)
#   CREATE TABLE t (id i32, home addr, PRIMARY KEY (home))
#   INSERT (1, ROW('', -1)); (2, ROW('Elm', 100)); (3, ROW('Main', 5)); (4, ROW('Main', 90210))
COMPOSITE_KEY_TABLE = {
  types: [ctype("addr", [field("street", "text", not_null: true), field("zip", "i32", not_null: true)])],
  tables: [{ name: "t", columns: [col("id", "i32"), col("home", "addr", pk: true)],
             rows: [[1, ["", -1]], [2, ["Elm", 100]], [3, ["Main", 5]], [4, ["Main", 90210]]] }]
}.freeze

# Enum types (v57, ../design/enum.md): an enum PRIMARY KEY (enum-sortkey-terminated, encoding.md
# §2.17), an enum[] column (type code 15 + element code 21 + name), a composite with an enum field
# (field code 21 + name), and an enum column with an expression DEFAULT (its text as written). `meh`
# was added BEFORE 'ok', so its sort key is the two-byte midpoint 80 80 — the catalog entry lists the
# labels in sort-key order (sad 80, meh 8080, ok 81, happy 82). Rows are in key order. The cores
# build this via
#   CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy'); ALTER TYPE mood ADD VALUE 'meh' BEFORE 'ok'
#   CREATE TYPE mood_note AS (m mood, n i32)
#   CREATE TABLE t (m mood PRIMARY KEY, ms mood[], note mood_note, d mood DEFAULT 'ok')
#   INSERT ('sad', '{ok,meh}', ROW('happy', 1), 'ok'); ('meh', NULL, ROW(NULL, 2), NULL);
#   ('ok', '{}', NULL, 'sad'); ('happy', '{happy,NULL,sad}', ROW('ok', NULL), 'happy')
ENUM_TABLE = {
  types: [etype("mood", %w[sad ok happy], add: [["meh", :before, "ok"]]),
          ctype("mood_note", [field("m", "mood"), field("n", "i32")])],
  tables: [{ name: "t", columns: [col("m", "mood", pk: true), col("ms", "mood[]"),
                                  col("note", "mood_note"), col("d", "mood", default_expr: "'ok'")],
             rows: [["sad", %w[ok meh], ["happy", 1], "ok"], ["meh", nil, [nil, 2], nil],
                    ["ok", [], nil, "sad"], ["happy", ["happy", nil, "sad"], ["ok", nil], "happy"]] }]
}.freeze

# Domains (v58, ../design/domain.md): a domain PRIMARY KEY over a domain (keys as its base, i32), a
# domain column with an expression DEFAULT, a varchar(5) domain with an explicit "C" collation, an
# array of a domain (15 + 22 + name), a domain over an array of a domain, and a composite with a
# domain field and an array-of-domain field. `small` copies no default (posint has none) and carries
# a NOT VALID check. The cores build this via
#   CREATE DOMAIN posint AS i32 CHECK (VALUE > 0)
#   CREATE DOMAIN small AS posint NOT NULL DEFAULT 1 CONSTRAINT lt100 CHECK (VALUE < 100)
#   ALTER DOMAIN small ADD CONSTRAINT nv CHECK (VALUE <> 50) NOT VALID
#   CREATE DOMAIN code AS varchar(5) COLLATE "C"
#   CREATE DOMAIN posints AS posint[] CHECK (cardinality(VALUE) < 4)
#   CREATE TYPE pt AS (x posint, ys posint[])
#   CREATE TABLE t (id small PRIMARY KEY, n posint DEFAULT 5, c code, ps posint[], arr posints, p pt)
#   INSERT (1, 2, 'ab', '{1,2}', '{3}', ROW(4, '{5}')); (2, NULL, NULL, NULL, NULL, NULL)
DOMAIN_TABLE = {
  types: [dtype("posint", "i32", checks: [["posint_check", "value > 0", false]]),
          dtype("small", "posint", not_null: "small_not_null", default: "1",
                                   checks: [["lt100", "value < 100", false], ["nv", "value <> 50", true]]),
          dtype("code", "text", varchar_len: 5, collation: "C"),
          dtype("posints", "posint[]", checks: [["posints_check", "cardinality ( value ) < 4", false]]),
          ctype("pt", [field("x", "posint"), field("ys", "posint[]")])],
  tables: [{ name: "t", columns: [col("id", "small", pk: true), col("n", "posint", default_expr: "5"),
                                  col("c", "code"), col("ps", "posint[]"), col("arr", "posints"),
                                  col("p", "pt")],
             rows: [[1, 2, "ab", [1, 2], [3], [4, [5]]], [2, nil, nil, nil, nil, nil]] }]
}.freeze

# Function definitions (v76, format.md *Function entry*, ../design/builtin-registration.md D12): a
# definition with unnamed parameters, one with named parameters, a domain-typed parameter and a
# constant DEFAULT, and one with an expression DEFAULT (its text rendered as a CHECK's is). The cores
# build this via
#   CREATE DOMAIN posint AS i32 CHECK (VALUE > 0)
#   CREATE FUNCTION my_add(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'
#   CREATE FUNCTION dbl(a posint, b i32 DEFAULT 1) RETURNS i32 LANGUAGE internal AS 'int32_add'
#   CREATE FUNCTION shout(s text DEFAULT 'x' || 'y') RETURNS text LANGUAGE internal AS 'text_upper' IMMUTABLE
#   CREATE TABLE t (id i32 PRIMARY KEY, n posint)
#   INSERT (1, 2); (2, NULL)
FUNCTION_TABLE = {
  types: [dtype("posint", "i32", checks: [["posint_check", "value > 0", false]])],
  functions: [fdef("my_add", [fparam(nil, "i64"), fparam(nil, "i64")], "i64", "int64_add"),
              fdef("dbl", [fparam("a", "posint"), fparam("b", "i32", default: "1")], "i32", "int32_add"),
              fdef("shout", [fparam("s", "text", default: "'x' || 'y'")], "text", "text_upper")],
  tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("n", "posint")], rows: [[1, 2], [2, nil]] }]
}.freeze

# Operator, aggregate and cast definitions (v77, format.md *Operator entry*, *Aggregate entry*, *Cast
# entry*, ../design/builtin-registration.md D12 item 7): a binary operator with a commutator, a prefix
# operator, an aggregate with neither final function nor initial condition, one with both, (v78) one
# over * and one with a moving implementation, a moving initial condition and a combine function,
# (v81) a hypothetical-set ordered-set aggregate, (v82) a kernel aggregate over the host type, and an
# assignment cast. The cores build this, in an
# environment registering the int64-class host type cents (decimal text) and the host function
# cent_val(cents) → i64 that backs the cast (a cast between two built-in types is 42501, cast
# ownership), via
#   CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'
#   CREATE FUNCTION neg8(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'
#   CREATE FUNCTION sub8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_sub'
#   CREATE OPERATOR ### (FUNCTION = add8, LEFTARG = i64, RIGHTARG = i64, COMMUTATOR = ###)
#   CREATE OPERATOR !! (FUNCTION = neg8, RIGHTARG = i64)
#   CREATE AGGREGATE s1(i64) (SFUNC = add8, STYPE = i64)
#   CREATE AGGREGATE s2(i64) (SFUNC = add8, STYPE = i64, FINALFUNC = neg8, INITCOND = '10')
#   CREATE AGGREGATE s0(*) (SFUNC = neg8, STYPE = i64, INITCOND = '1')
#   CREATE AGGREGATE s3(i64) (SFUNC = add8, STYPE = i64, COMBINEFUNC = add8, MSFUNC = add8, MINVFUNC = sub8,
#     MSTYPE = i64, MFINALFUNC = neg8, MINITCOND = '0')
#   CREATE AGGREGATE s4(i64 ORDER BY i64) (SFUNC = add8, STYPE = i64, FINALFUNC = add8, INITCOND = '0',
#     HYPOTHETICAL)
#   CREATE AGGREGATE s5(cents) (KERNEL = 'int64_sum')
#   CREATE CAST (cents AS i64) WITH FUNCTION cent_val(cents) AS ASSIGNMENT
#   CREATE TABLE t (id i32 PRIMARY KEY, n i64, CONSTRAINT sum_ok CHECK (add8(n, n) = (n ### n)))
#   INSERT (1, 2)
OPERATOR_TABLE = {
  functions: [fdef("add8", [fparam(nil, "i64"), fparam(nil, "i64")], "i64", "int64_add"),
              fdef("neg8", [fparam(nil, "i64")], "i64", "int64_neg"),
              fdef("sub8", [fparam(nil, "i64"), fparam(nil, "i64")], "i64", "int64_sub"),
              odef("###", "i64", "i64", "add8", commutator: "###"),
              odef("!!", nil, "i64", "neg8"),
              adef("s1", ["i64"], "add8", "i64"),
              adef("s2", ["i64"], "add8", "i64", finalfunc: "neg8", initcond: "10"),
              adef("s0", [], "neg8", "i64", initcond: "1"),
              adef("s3", ["i64"], "add8", "i64", moving: ["add8", "sub8", "i64", "neg8"], minitcond: "0",
                    combinefunc: "add8"),
              adef("s4", %w[i64 i64], "add8", "i64", finalfunc: "add8", initcond: "0", direct: 1, hypothetical: true),
              adef("s5", ["cents"], nil, nil, kernel: "int64_sum"),
              cdef("cents", "i64", "cent_val", context: 1)],
  tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("n", "i64")],
             checks: [{ name: "sum_ok", expr: "add8 ( n , n ) = ( n ### n )",
                        host_deps: [{ name: "add8", arg_types: [{ spelling: "i64" }, { spelling: "i64" }],
                                      result: { spelling: "i64" }, component_id: "int64_add",
                                      semantic_version: 0, origin: 1, roles: ["", "###"] }] }],
             rows: [[1, 2]] }]
}.freeze

# Set-returning function definitions (v79, format.md *Function entry*, ../design/builtin-registration.md
# §3.4 item 1): RETURNS SETOF a type, RETURNS TABLE of two columns and RETURNS SETOF record. The cores
# build this, in an environment registering the set-returning kernels jed.test/k.series(i64, i64)
# SETOF i64, jed.test/k.pairs(i64) TABLE(n i64, label text) and jed.test/k.recs(i64) SETOF record, via
#   CREATE FUNCTION nums(a i64, b i64) RETURNS SETOF i64 LANGUAGE internal AS 'jed.test/k.series'
#   CREATE FUNCTION labelled(i64) RETURNS TABLE(n i64, label text) LANGUAGE internal AS 'jed.test/k.pairs'
#   CREATE FUNCTION recs(i64) RETURNS SETOF record LANGUAGE internal AS 'jed.test/k.recs'
#   CREATE TABLE t (id i32 PRIMARY KEY, n i64)
#   INSERT (1, 2)
SET_FUNCTION_TABLE = {
  functions: [fdef("labelled", [fparam(nil, "i64")], "", "jed.test/k.pairs", returns: [%w[n i64], %w[label text]]),
              fdef("nums", [fparam("a", "i64"), fparam("b", "i64")], "i64", "jed.test/k.series", returns: :setof),
              fdef("recs", [fparam(nil, "i64")], "record", "jed.test/k.recs", returns: :setof)],
  tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("n", "i64")], rows: [[1, 2]] }]
}.freeze

# Window function definitions (v80, format.md *Function entry*, ../design/builtin-registration.md §3.4
# item 5): RETURNS type WINDOW. The cores build this, in an environment registering the window kernels
# jed.test/k.rn() → i64 and jed.test/k.lag(anyelement, i64) → anyelement, via
#   CREATE FUNCTION rn() RETURNS i64 WINDOW LANGUAGE internal AS 'jed.test/k.rn'
#   CREATE FUNCTION prev(v anyelement, n i64 DEFAULT 1) RETURNS anyelement WINDOW LANGUAGE internal AS 'jed.test/k.lag'
#   CREATE TABLE t (id i32 PRIMARY KEY, n i64)
#   INSERT (1, 2)
WINDOW_FUNCTION_TABLE = {
  functions: [fdef("prev", [fparam("v", "anyelement"), fparam("n", "i64", default: "1")], "anyelement", "jed.test/k.lag",
                   returns: :window),
              fdef("rn", [], "i64", "jed.test/k.rn", returns: :window)],
  tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("n", "i64")], rows: [[1, 2]] }]
}.freeze

# Array element typmods (v59, ../design/array.md §13): every element descriptor carries its scalar's
# typmod slot — decimal(5,2)[] (a 2-D value with a NULL element), varchar(3)[], the unconstrained
# decimal[] / text[] (their "none" values), timestamp(2)[], timestamptz(0)[], interval day to
# second(1)[]; a composite field decimal(4,1)[] (the typmod in the field's element descriptor); a
# `dn[]` column over a decimal(3,1) domain (no typmod on the column — the domain's base carries it);
# and a domain over varchar(2)[] (the typmod in the domain's base descriptor). Stored values are
# already coerced. The cores build this via
#   CREATE TYPE c AS (xs decimal(4,1)[])
#   CREATE DOMAIN dn AS decimal(3,1)
#   CREATE DOMAIN da AS varchar(2)[]
#   CREATE TABLE t (id i32 PRIMARY KEY, n decimal(5,2)[], v varchar(3)[])
#   CREATE TABLE z (id i32 PRIMARY KEY, p decimal[], s text[])
#   CREATE TABLE u (id i32 PRIMARY KEY, ts timestamp(2)[], tz timestamptz(0)[], iv interval day to second(1)[])
#   CREATE TABLE w (id i32 PRIMARY KEY, x c, a dn[], b da)
#   INSERT INTO t VALUES (1, '{{1.25,NULL},{3,4.5}}', '{ab,"xyz  "}'), (2, NULL, NULL)
#   INSERT INTO z VALUES (1, '{1.5}', '{a}'), (2, NULL, NULL)
#   INSERT INTO u VALUES (1, '{"2024-01-01 12:00:00.125"}', '{"2024-01-01 12:00:00.5+00"}',
#                         '{"1 day 02:03:04.56"}'), (2, NULL, NULL, NULL)
#   INSERT INTO w VALUES (1, ROW('{1.25,NULL}'), '{1.25}', '{"ab  ",cd}'), (2, NULL, NULL, NULL)
# v60 bpchar (format.md, ../design/bpchar.md §8): a char(4) PRIMARY KEY whose stored key strips the
# padding (encoding.md §2.18) while the row keeps it, a char(3) column, an unbounded bpchar column
# (code 23 with varchar_max_len 0), a char(2)[] column (the element typmod in the descriptor), and a
# composite type with a char(3) field. Values are stored padded, exactly as the cores' INSERTs leave
# them: 'b c ' keys before 'zz  ' and after 'a   ' (key "a" < "b c" < "zz").
BPCHAR_TABLE = {
  types: [ctype("pc", [field("f", "bpchar", varchar_len: 3), field("g", "bpchar")])],
  tables: [{ name: "t",
             columns: [col("code", "bpchar", pk: true, varchar_len: 4),
                       col("c", "bpchar", varchar_len: 3),
                       col("b", "bpchar"),
                       col("tags", "bpchar[]", varchar_len: 2),
                       col("p", "pc")],
             rows: [["a   ", "x  ", "free  ", ["a ", "bc"], ["ab ", "y "]],
                    ["b c ", nil, "y", nil, nil],
                    ["zz  ", "abc", nil, [], [nil, nil]]] }]
}.freeze

# v61 wide and signed-scale numeric(p,s) (format.md, ../design/decimal.md §2/§6a): 16-byte slots —
# numeric(38,0) and numeric(38,10) at ±(10^38 − 1), their smallest steps and the 2^63/2^64 edges, a
# numeric(25,-3) (16 bytes, negative scale) — a numeric(3,-2) (2 bytes, negative scale), a
# numeric(2,5) (2 bytes, scale above the precision), and a numeric(39,2) beside them (the
# variable-width codec); a composite type `c` with a numeric(4,-1) field and a numeric(3,-2)[] field
# and a domain `dw` over numeric(20,-1), both used by table `u`: every negative scale is written as a
# two's-complement i16 typmod. Stored values are already coerced. The cores build this via
#   CREATE TYPE c AS (h numeric(4,-1), hs numeric(3,-2)[])
#   CREATE DOMAIN dw AS numeric(20,-1)
#   CREATE TABLE t (id i32 PRIMARY KEY, a numeric(38,0), b numeric(38,10), d numeric(25,-3),
#                   h numeric(3,-2), f numeric(2,5), v numeric(39,2))
#   CREATE TABLE u (id i32 PRIMARY KEY, x c, g dw)
# and INSERT the rows in order (u: (1, ROW(12345, ARRAY[12345, NULL]), 123456789012345678904),
# (2, NULL, NULL)).
DECIMAL_WIDE_TABLE = {
  types: [ctype("c", [field("h", "decimal", precision: 4, scale: -1),
                      field("hs", "decimal[]", precision: 3, scale: -2)]),
          dtype("dw", "decimal", precision: 20, scale: -1)],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true),
                       col("a", "decimal", precision: 38, scale: 0),
                       col("b", "decimal", precision: 38, scale: 10),
                       col("d", "decimal", precision: 25, scale: -3),
                       col("h", "decimal", precision: 3, scale: -2),
                       col("f", "decimal", precision: 2, scale: 5),
                       col("v", "decimal", precision: 39, scale: 2)],
             rows: [[1, "9" * 38, "#{"9" * 28}.#{"9" * 10}", "#{"9" * 25}000", "99900", "0.00099",
                     "#{"9" * 37}.99"],
                    [2, "-#{"9" * 38}", "-#{"9" * 28}.#{"9" * 10}", "-#{"9" * 25}000", "-99900", "-0.00099",
                     "-#{"9" * 37}.99"],
                    [3, "0", "0.0000000000", "0", "0", "0.00000", "0.00"],
                    [4, "1", "0.0000000001", "1000", "100", "0.00001", "0.01"],
                    [5, nil, nil, nil, nil, nil, nil],
                    [6, "18446744073709551616", "-9223372036854775808.5000000000", "-18446744073709551615000",
                     "-100", "-0.00001", "1.50"],
                    [7, "-9223372036854775809", "18446744073709551615.0000000001", "9223372036854775807000",
                     nil, "0.00000", nil]] },
           { name: "u",
             columns: [col("id", "i32", pk: true), col("x", "c"), col("g", "dw")],
             rows: [[1, ["12350", ["12300", nil]], "123456789012345678900"], [2, nil, nil]] }]
}.freeze

ARRAY_TYPMOD_TABLE = {
  types: [ctype("c", [field("xs", "decimal[]", precision: 4, scale: 1)]),
          dtype("dn", "decimal", precision: 3, scale: 1),
          dtype("da", "text[]", varchar_len: 2)],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true),
                       col("n", "decimal[]", precision: 5, scale: 2),
                       col("v", "text[]", varchar_len: 3)],
             rows: [[1, { dims: [2, 2], lbounds: [1, 1], elements: ["1.25", nil, "3.00", "4.50"] },
                     %w[ab xyz]],
                    [2, nil, nil]] },
           { name: "z",
             columns: [col("id", "i32", pk: true), col("p", "decimal[]"), col("s", "text[]")],
             rows: [[1, ["1.5"], ["a"]], [2, nil, nil]] },
           { name: "u",
             columns: [col("id", "i32", pk: true),
                       col("ts", "timestamp[]", temporal: temporal(precision: 2)),
                       col("tz", "timestamptz[]", temporal: temporal(precision: 0)),
                       col("iv", "interval[]", temporal: temporal(fields: 10, precision: 1))],
             rows: [[1, [1_704_110_400_130_000], [1_704_110_401_000_000], [[0, 1, 7_384_600_000]]],
                    [2, nil, nil, nil]] },
           { name: "w",
             columns: [col("id", "i32", pk: true), col("x", "c"), col("a", "dn[]"), col("b", "da")],
             rows: [[1, [["1.3", nil]], ["1.3"], %w[ab cd]], [2, nil, nil, nil]] }]
}.freeze

# Nested composite types (a field whose type is another composite — persisted by NAME) used by a
# stored column. `line` sorts BEFORE `point` but references it, so the two-pass load (collect all,
# then resolve) is exercised: a single name-ordered pass would meet `line`'s reference before
# `point` is read. The row pins the recursive value codec descending through a composite field. The
# cores build this via
#   CREATE TYPE point AS (x i32 NOT NULL, y i32 NOT NULL); CREATE TYPE line AS (a point, b point)
#   CREATE TABLE t (id i32 PRIMARY KEY, ln line); INSERT (1, ROW(ROW(1, 2), ROW(3, 4)))
NESTED_COMPOSITE_TABLE = {
  types: [
    ctype("line", [field("a", "point"), field("b", "point")]),
    ctype("point", [field("x", "i32", not_null: true), field("y", "i32", not_null: true)])
  ],
  tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("ln", "line")],
             rows: [[1, [[1, 2], [3, 4]]]] }]
}.freeze

# A table with a COMPOSITE primary key (constraints.md §3): the stored key is the
# concatenation of the members' encodings in key order (a 4-byte i32 then a
# 2-byte i16 — mixed widths, ../design/encoding.md §2.3), pinning the cross-core
# composite key bytes; the catalog persists the v5 pk ordinal list [0, 1].
# Rows include a negative first component (sign-flip ordering) and
# first-component ties broken by the second. Listed in ascending tuple order — the
# cores build this via `CREATE TABLE t (a i32, b i16, v i16, PRIMARY KEY (a, b))`
# and insert in this order (the tree shape is order-sensitive).
COMPOSITE_PK_TABLE = {
  name: "t",
  columns: [col("a", "i32", pk: true), col("b", "i16", pk: true), col("v", "i16")],
  rows: [[-2, 5, 10], [1, 1, 20], [1, 2, 30], [1, 3, 40],
         [2, 0, 50], [2, 1, 60], [3, 7, 70], [3, 9, 80]]
}.freeze

# A table with CHECK constraints (constraints.md §4): exercises the v4 catalog check list —
# an auto-named single-column check, an explicitly-named multi-column check, and a check
# whose text exercises the token rendering (a doubled-quote string literal, decimal
# literals, >= / <=). Stored in evaluation (name) order: price_range < t_b_check <
# t_note_check. The cores build this via
#   CREATE TABLE t (a int PRIMARY KEY, b int CHECK (b > 0), price numeric(8,2),
#     CONSTRAINT price_range CHECK (price >= 0.50 AND price <= 9999.99), note text,
#     CHECK (note = 'ok' OR note = 'a''b'))
# and insert rows in ascending key order.
CHECK_TABLE = {
  name: "t",
  columns: [col("a", "i32", pk: true), col("b", "i32"),
            col("price", "decimal", precision: 8, scale: 2), col("note", "text")],
  checks: [
    { name: "price_range", expr: "price >= 0.50 and price <= 9999.99" },
    { name: "t_b_check", expr: "b > 0" },
    { name: "t_note_check", expr: "note = 'ok' or note = 'a''b'" }
  ],
  rows: [[1, 5, "1.00", "ok"], [2, nil, "9999.99", "a'b"], [3, 100, "0.50", "ok"]]
}.freeze

PK_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("v", "i16")],
  # 20 rows. Through v51 they overflowed a 256-byte page and forced an interior root over two leaves;
  # a v52 leaf holds them all (key column elided, shared key prefix, narrow offsets), so this is a
  # one-leaf fixture and COMPACT_LEAF_TABLES / TALL_TREE carry the interior-node + split proof.
  # id 3 has a NULL value. Inserted in ascending key order (the tree shape is order-sensitive).
  rows: (1..20).map { |i| [i, i == 3 ? nil : i * 10] }
}.freeze

# `compact_leaf_table`: every v52 leaf form (format.md "Leaf node"). Table t is a fixed-key tree
# whose two leading primary-key columns are elided, with a long shared key prefix, a dictionary
# column (status), base-plus-offsets regions over a fixed-width numeric slot and a timestamp, packed
# integer arrays (with NULLs and empty arrays), a mostly-NULL text column, and an index over status
# that existed before the rows (so its tree is built by inserts in row order, not key order). Table
# u has variable-length text keys with a shared prefix and a key directory, a column of one value
# (offset width 0), and all-NULL columns. The cores build it via
#   CREATE TABLE t (tenant i32, id i64, status text, amount numeric(10,2), ts timestamp,
#                   tags i32[], note text, PRIMARY KEY (tenant, id));
#   CREATE INDEX t_status_idx ON t (status);
#   INSERT INTO t VALUES (7, 1000 + i, …) for i in 0...60, one statement each;
#   CREATE TABLE u (name text PRIMARY KEY, n i16, flag boolean, z i32);
#   INSERT INTO u VALUES ('user/alpha/NN', 5, NULL, NULL) for NN in 00...30.
COMPACT_LEAF_TABLES = [
  { name: "t",
    columns: [col("tenant", "i32", pk: true), col("id", "i64", pk: true), col("status", "text"),
              col("amount", "decimal", precision: 10, scale: 2), col("ts", "timestamp"),
              col("tags", "i32[]"), col("note", "text")],
    indexes: [{ name: "t_status_idx", cols: [2], insert_order: true }],
    rows: (0...60).map do |i|
      tags = case i % 10
             when 0 then nil
             when 1 then []
             else [i % 5, i % 7]
             end
      [7, 1000 + i, %w[open closed void][i % 3], format("%d.%02d", 100 + i, i),
       (1_704_067_200 + 60 * i) * 1_000_000, tags, i % 20 == 3 ? "n" : nil]
    end },
  { name: "u",
    columns: [col("name", "text", pk: true), col("n", "i16"), col("flag", "boolean"), col("z", "i32")],
    rows: (0...30).map { |i| [format("user/alpha/%02d", i), 5, nil, nil] } }
].freeze

# `multiway_split`: the multi-way leaf split (format.md "Multi-way split", v52) — a tree whose shape
# is the result of single-row edits, not of an ascending load. Each `ops` entry is one statement, in
# order; the third element asserts what the edit did to its leaf (build_ops_tree), so this fixture
# cannot silently stop taking the paths it exists for. The cores build it at page size 512 via
#   CREATE TABLE a (id i32 PRIMARY KEY, v i64, x i64);
#   INSERT INTO a VALUES (i, 7, 7)                    for i in 1..600 except 160, ascending, one each,
#     except v = T for rows 2..17, x = T for rows 90..105, v = -T for rows 115..130 and
#     x = -T for rows 175..190 (T = 4000000000000);
#   UPDATE a SET v = 2T, x = 2T WHERE id = 60;        -- replace: leaf 1..110 -> 1..59 | 60..104 | 105..110
#   INSERT INTO a VALUES (160, -2T, -2T);             -- insert:  leaf 111..221 -> 111..159 | 160..192 | 193..221
#   CREATE TABLE b (k text PRIMARY KEY, n i32);
#   INSERT INTO b VALUES ('customer/acct/NNN', 1)     for NNN in 000..305, ascending, one each;
#   INSERT INTO b VALUES ('a', 2);                    -- first leaf loses its 15-byte key prefix: two-way, balanced
#   INSERT INTO b VALUES ('z', 3);                    -- right edge of the full last leaf: [17 rows | z]; the root splits
#   INSERT INTO b VALUES ('customer/b', 5);           -- end of the full leaf 289..305: prefix 14 -> 9, evened out with the z leaf
#   INSERT INTO b VALUES ('customer/a', 4);           -- into the prefix-less first leaf
# In table a nearly every v and x is 7, so the base-plus-offsets regions store no offsets, and a
# column's distant values are stored whole (region kind 6, v54), up to 16 of them, at a few bytes each.
# Each edited leaf holds 16 distant values in v before the edited row and 16 in x after it. The edit
# gives its row distant values in both columns, so any half holding it and either group holds 17 in
# that column: every row of the half takes an 8-byte slot there, and neither half holding the edited
# row fits however the leaf is divided. (Through v53 one distant value did this; v54 needs 17, which a
# 256-byte page cannot hold beside enough rows.) A key that shortens a leaf's shared prefix can only
# arrive at an end of the leaf (a key between two keys shares their common prefix), where the edited
# record alone is a fitting side, so those edits split two-way; table b pins that.
def ops_final_rows(ops)
  ops.each_with_object({}) { |(_, row), h| h[row[0]] = row }.values
end

MULTIWAY_T = 4_000_000_000_000
MULTIWAY_A_DISTANT = [[2..17, [MULTIWAY_T, 7]], [90..105, [7, MULTIWAY_T]], [115..130, [-MULTIWAY_T, 7]],
                      [175..190, [7, -MULTIWAY_T]]].flat_map { |rs, vx| rs.map { |i| [i, vx] } }.to_h.freeze
MULTIWAY_A_OPS = (((1..600).to_a - [160]).map { |i| [:insert, [i, *MULTIWAY_A_DISTANT.fetch(i, [7, 7])]] } +
  [[:update, [60, 2 * MULTIWAY_T, 2 * MULTIWAY_T], { ways: 3 }],
   [:insert, [160, -2 * MULTIWAY_T, -2 * MULTIWAY_T], { ways: 3 }]]).freeze
MULTIWAY_B_OPS = ((0...306).map { |i| [:insert, [format("customer/acct/%03d", i), 1]] } +
  [[:insert, ["a", 2], { ways: 2, prefix_shrinks: true }],
   [:insert, ["z", 3], { ways: 2, prefix_shrinks: true }],
   [:insert, ["customer/b", 5], { ways: 2, prefix_shrinks: true }],
   [:insert, ["customer/a", 4], { ways: 1 }]]).freeze
MULTIWAY_SPLIT_TABLES = [
  { name: "a", columns: [col("id", "i32", pk: true), col("v", "i64"), col("x", "i64")],
    ops: MULTIWAY_A_OPS, rows: ops_final_rows(MULTIWAY_A_OPS) },
  { name: "b", columns: [col("k", "text", pk: true), col("n", "i32")],
    ops: MULTIWAY_B_OPS, rows: ops_final_rows(MULTIWAY_B_OPS) }
].freeze

# Statistics over a fixed-width `numeric(p,s)` column (format.md v51): the leaf holds `amt` as 4-byte
# slots, while the statistics entries — a single-value context — hold each MCV value in the
# self-describing decimal codec. The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, amt numeric(6,2));
#   INSERT INTO t VALUES (1, 1.50), (2, 1.50), (3, 2.25), (4, NULL); ANALYZE t
STATISTICS_DECIMAL_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("amt", "decimal", precision: 6, scale: 2)],
  rows: [[1, "1.50"], [2, "1.50"], [3, "2.25"], [4, nil]],
  statistics: [
    { column: 0, stale: false, analyzed_rows: 4, null_count: 0, width_sum: 16,
      distinct_count: 4, sample_rows: 4, sample_nonnull_rows: 4,
      mcv: [[1, 1], [2, 1], [3, 1], [4, 1]], histogram: [] },
    { column: 1, stale: false, analyzed_rows: 4, null_count: 1, width_sum: 24,
      distinct_count: 2, sample_rows: 4, sample_nonnull_rows: 3,
      mcv: [["1.50", 2], ["2.25", 1]], histogram: [] }
  ]
}.freeze

# The v28 catalog-tail fixture: three rows keep the tree to one small leaf while pinning a nonzero
# `root_data_page` followed by `row_count = 3`. `one_table_empty.jed` pins the zero/zero pair.
ROW_COUNT_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true)],
  rows: [[1], [2], [3]]
}.freeze

# v29 statistics catalog fixture. `fresh` is analyzed at its current four-row state; `stale` was
# analyzed at three rows and then received one insert, so its exact stored facts remain intact with
# the stale bit set. Small complete samples place every distinct non-NULL value in the MCV list.
STATISTICS_TABLES = [
  { name: "fresh",
    columns: [col("id", "i32", pk: true), col("v", "text")],
    rows: [[1, "a"], [2, "a"], [3, "b"], [4, nil]],
    statistics: [
      { column: 0, stale: false, analyzed_rows: 4, null_count: 0, width_sum: 16,
        distinct_count: 4, sample_rows: 4, sample_nonnull_rows: 4,
        mcv: [[1, 1], [2, 1], [3, 1], [4, 1]], histogram: [] },
      { column: 1, stale: false, analyzed_rows: 4, null_count: 1, width_sum: 9,
        distinct_count: 2, sample_rows: 4, sample_nonnull_rows: 3,
        mcv: [["a", 2], ["b", 1]], histogram: [] }
    ] },
  { name: "stale",
    columns: [col("id", "i32", pk: true), col("v", "text")],
    rows: [[1, "x"], [2, "x"], [3, nil], [4, "y"]],
    statistics: [
      { column: 0, stale: true, analyzed_rows: 3, null_count: 0, width_sum: 12,
        distinct_count: 3, sample_rows: 3, sample_nonnull_rows: 3,
        mcv: [[1, 1], [2, 1], [3, 1]], histogram: [] },
      { column: 1, stale: true, analyzed_rows: 3, null_count: 1, width_sum: 6,
        distinct_count: 1, sample_rows: 3, sample_nonnull_rows: 2,
        mcv: [["x", 2]], histogram: [] }
    ] }
].freeze

# v42 GIN term statistics fixture (statistics.md §4.5): `ANALYZE t (tags, doc)` over 105 rows. Every
# row's tags hold its own id and a shared 0, so 106 distinct terms truncate to the 100-term list (0 in
# 105 rows, then ids 1..99 by key bytes) with untracked_term_rows 1 (the 101st term's count). Four rows
# carry a document — nested keys, an array string element (a KEY term), a top-level string — and the
# rest are NULL. The cores build it via
#   CREATE TABLE t (id i32 PRIMARY KEY, tags i32[], doc jsonb)
#   INSERT INTO t SELECT g::i32, ARRAY[g::i32, 0::i32], CASE g WHEN 1 THEN '{"a": 1, "b": [true, "x"]}'
#     WHEN 2 THEN '{"a": 2}' WHEN 3 THEN '[1, "a"]' WHEN 4 THEN '"s"' END  -- each ::jsonb
#     FROM generate_series(1, 105) AS g
#   ANALYZE t (tags, doc)
STATISTICS_TERMS_TABLE = begin
  docs = { 1 => [:obj, [["a", [:num, "1"]], ["b", [:arr, [[:bool, true], [:str, "x"]]]]]],
           2 => [:obj, [["a", [:num, "2"]]]],
           3 => [:arr, [[:num, "1"], [:str, "a"]]],
           4 => [:str, "s"] }
  { name: "t",
    columns: [col("id", "i32", pk: true), col("tags", "i32[]"), col("doc", "jsonb")],
    rows: (1..105).map { |g| [g, [g, 0], docs[g]] },
    term_statistics_columns: [1, 2] }.freeze
end

# A table whose rows force a HEIGHT-2 tree (an interior node whose children are themselves
# interior nodes) at page_size 256. A wide text padding column makes each record ~66 bytes, so a
# leaf holds 3 records and the root interior overflows after ~5 leaves -> a two-level interior.
# 18 rows, ascending i32 PK. Exercises interior-of-interior child pointers + post-order
# page allocation across a deeper tree.
TALL_TREE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("pad", "text")],
  rows: (1..18).map { |i| [i, format("row-%02d-%s", i, "x" * 48)] }
}.freeze

# A table with a text column: exercises the value codec's text branch (varint byte-length +
# UTF-8 bytes), the empty string (a distinct non-NULL value), an embedded quote, a 2-byte
# UTF-8 char (U+00E9), a NULL text value, and a 4-byte astral char (U+1F600). The PK is an
# i32 (text is not allowed in a key this slice). \u escapes keep this source ASCII-only.
TEXT_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("s", "text")],
  rows: [[1, "alice"], [2, ""], [3, "O'Brien"], [4, "caf\u{E9}"], [5, nil], [6, "\u{1F600}"]]
}.freeze

# A table with a bounded varchar(n) column beside an unbounded text column (v22 — the text-column
# u32 varchar_max_len typmod slot, spec/design/types.md §15). The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, code varchar(5), note text)
# Stored values are within the limit (a too-long value is rejected/truncated BEFORE the value codec,
# so it never reaches a golden); the bounded column pins varchar_max_len = 5, the unbounded one 0.
VARCHAR_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("code", "text", varchar_len: 5), col("note", "text")],
  rows: [[1, "alice", "hi"], [2, "ab", nil], [3, "", "long note text"]]
}.freeze

# A table with a boolean column: exercises the value codec's boolean branch (a single
# bool-byte, 0x00 false / 0x01 true) plus a NULL boolean (the tag alone). The PK is an i32
# (boolean as a value column; the boolean PRIMARY KEY case is BOOL_PK_TABLE below).
BOOL_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("flag", "boolean")],
  rows: [[1, true], [2, false], [3, nil]]
}.freeze

# A table with a boolean PRIMARY KEY (the second non-integer stored key after uuid — the
# bool-byte key encoding, encoding.md §2.9). The stored key is the bare 1-byte body (0x00 false /
# 0x01 true — a PK is NOT NULL, so no presence tag), pinning the cross-core boolean key bytes; rows
# are written in key (byte) order: false (0x00) then true (0x01). The nullable boolean value column
# `v` covers a present and a NULL value. The cores build this via
#   CREATE TABLE t (k boolean PRIMARY KEY, v boolean)
#   INSERT (false, true); INSERT (true, NULL)
BOOL_PK_TABLE = {
  name: "t",
  columns: [col("k", "boolean", pk: true), col("v", "boolean")],
  rows: [[false, true], [true, nil]]
}.freeze

# A table with a decimal column: exercises the value codec's decimal branch (flags + u16 scale
# + u16 ndigits + base-10^4 groups), positive/negative/zero, a multi-group coefficient, a NULL,
# AND the catalog typmod (an unconstrained `numeric` column `d` and a constrained numeric(10,2)
# column `m`). The `m` values are already at scale 2, so storing them is a no-op coercion — the
# stored bytes equal what the cores write when they INSERT the same literals. PK is an i32
# (decimal is not allowed in a key this slice).
DECIMAL_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("d", "decimal"), col("m", "decimal", precision: 10, scale: 2)],
  rows: [[1, "1.50", "1.50"], [2, "-12345.6789", "-12.34"], [3, "0.00", "0.00"],
         [4, "100000000.000001", "100.00"], [5, nil, nil]]
}.freeze

# Fixed-width stored `numeric(p,s)` (format.md v51): one column per slot width — numeric(4,2) is a
# 2-byte slot, numeric(9,0) 4 bytes, numeric(18,6) 8 bytes — beside a numeric(19,2) column, which
# keeps the variable-width decimal codec. Rows hold each column's largest and smallest value, zero,
# a value below the declared scale's digits, and a NULL (bitmap bit + zero-filled slot); 12 more
# rows force a second leaf. The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, a numeric(4,2), b numeric(9,0), c numeric(18,6), w numeric(19,2))
# and INSERT the rows in order.
DECIMAL_FIXED_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("a", "decimal", precision: 4, scale: 2),
            col("b", "decimal", precision: 9, scale: 0), col("c", "decimal", precision: 18, scale: 6),
            col("w", "decimal", precision: 19, scale: 2)],
  rows: [[1, "99.99", "999999999", "999999999999.999999", "99999999999999999.99"],
         [2, "-99.99", "-999999999", "-999999999999.999999", "-99999999999999999.99"],
         [3, "0.00", "0", "0.000000", "0.00"],
         [4, "0.01", "1", "0.000001", "0.01"],
         [5, nil, nil, nil, nil],
         [6, "-0.50", "-42", "-1.500000", nil]] +
        (7..18).map { |i| [i, format("%d.25", i), (i * 1000).to_s, format("%d.000%03d", i * 7, i), format("%d.00", i)] }
}.freeze

# A table with a bytea column: exercises the value codec's bytea branch (varint byte-length +
# RAW bytes, no UTF-8 validation). Covers a multi-byte value with a-f hex (\xdeadbeef), the
# empty byte string (a distinct non-NULL value), embedded 0x00 bytes, a high byte (0xFF), a
# NULL bytea, and a lone 0x00 byte. The PK is an i32 (bytea is not allowed in a key this
# slice). All byte values are forced to ASCII-8BIT (.b) so they round-trip verbatim.
BYTEA_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("b", "bytea")],
  rows: [[1, "\xDE\xAD\xBE\xEF".b], [2, "".b], [3, "\x00\x01\x02".b],
         [4, "\xFF".b], [5, nil], [6, "\x00".b]]
}.freeze

# A table with a uuid PRIMARY KEY (the first golden with a NON-integer stored key — the
# load-bearing §8 cross-core key-path proof) plus a nullable uuid column. Exercises the value
# codec's fixed-16-byte uuid branch (no length prefix), the uuid key encoding (bare 16 bytes,
# uuid-raw16), a present and a NULL uuid value, and the nil/max boundary UUIDs. Rows are written
# in key (byte) order. The cores build this via `CREATE TABLE t (id uuid PRIMARY KEY, ref uuid)`.
UUID_TABLE = {
  name: "t",
  columns: [col("id", "uuid", pk: true), col("ref", "uuid")],
  rows: [["00000000-0000-0000-0000-000000000000", "550e8400-e29b-41d4-a716-446655440000"],
         ["550e8400-e29b-41d4-a716-446655440000", nil],
         ["f47ac10b-58cc-4372-a567-0e02b2c3d479", "00000000-0000-0000-0000-000000000000"],
         ["ffffffff-ffff-ffff-ffff-ffffffffffff", "ffffffff-ffff-ffff-ffff-ffffffffffff"]]
}.freeze

# A table with a text PRIMARY KEY (the first VARIABLE-WIDTH non-integer stored key — the
# text-terminated-escape encoding, encoding.md §2.4). The stored key is the bare terminated body
# (a PK is NOT NULL, so no presence tag), pinning the cross-core text key bytes incl. the empty
# string, uppercase-before-lowercase (C collation), and a 2-byte UTF-8 char. Rows are in key
# (code-point / byte) order: "" < "Zeta"(0x5A) < "apple"(0x61) < "banana"(0x62) < "é"(0xC3). The
# value column `v` is a nullable i32 (one NULL). The cores build this via
#   CREATE TABLE t (k text PRIMARY KEY, v i32); INSERT the rows.
TEXT_PK_TABLE = {
  name: "t",
  columns: [col("k", "text", pk: true), col("v", "i32")],
  rows: [["", 4], ["Zeta", nil], ["apple", 2], ["banana", 3], ["é", 5]]
}.freeze

# A table with a bytea PRIMARY KEY (the bytea-terminated-escape encoding, encoding.md §2.6) — like
# text but over raw bytes, so the embedded-0x00 escape (0x00 -> 0x00 0xFF) is exercised on disk.
# Rows are in unsigned-byte (key) order: "" < \x00 < \x61 < \x6100ff62 < \x6161 < \x62. All values
# are forced to ASCII-8BIT (.b). The cores build this via
#   CREATE TABLE t (k bytea PRIMARY KEY, v i32); INSERT the rows.
BYTEA_PK_TABLE = {
  name: "t",
  columns: [col("k", "bytea", pk: true), col("v", "i32")],
  rows: [["".b, 5], ["\x00".b, 6], ["\x61".b, 1], ["\x61\x00\xFF\x62".b, 4],
         ["\x61\x61".b, 2], ["\x62".b, 3]]
}.freeze

# A table with an (unconstrained) decimal PRIMARY KEY (the decimal-order-preserving encoding,
# encoding.md §2.5) — the first variable-width SIGNED key. Rows are in numeric (= key) order:
# -2.5 < -0.5 < 0 < 0.25 < 1.5 < 10 < 100.50, exercising the sign boundary, zero (the single
# class byte), a sub-1 fraction (negative decpt), odd/even decpt, and a trailing-zero value
# ("100.50" stores scale 2 in its VALUE body but normalizes in the KEY). All values are distinct
# (equal decimals would collide on the scale-independent key). The cores build this via
#   CREATE TABLE t (k decimal PRIMARY KEY, v i32); INSERT the rows.
DECIMAL_PK_TABLE = {
  name: "t",
  columns: [col("k", "decimal", pk: true), col("v", "i32")],
  rows: [["-2.5", 6], ["-0.5", 5], ["0", 4], ["0.25", 1], ["1.5", 2], ["10", 3], ["100.50", 7]]
}.freeze

# A table exercising the DEFAULT column constraint on disk (format.md): the catalog flags bit2
# + the column's pre-evaluated default value via the value codec, written AFTER the decimal
# typmod. Covers an int default, a text default, a DEFAULT NULL (the lone 0x01 tag), a NOT NULL
# column with a default (bit1 + bit2), a decimal default coerced to numeric(6,2), and a plain
# no-default column (bit2 off, no extra bytes). The stored defaults and row values are exactly
# what the cores write when they CREATE the table and INSERT (row 1 takes every default; row 2
# provides all values). PK is an i32.
DEFAULT_TABLE = {
  name: "t",
  columns: [
    col("id", "i32", pk: true),
    col("n", "i32", default: 0),
    col("note", "text", default: "none"),
    col("maybe", "i32", default: nil),
    col("req", "i32", not_null: true, default: 7),
    col("amt", "decimal", precision: 6, scale: 2, default: "1.50"),
    col("plain", "i16")
  ],
  rows: [[1, 0, "none", nil, 7, "1.50", nil],
         [2, 42, "hi", 5, 9, "2.00", 100]]
}.freeze

# A table with EXPRESSION column defaults (constraints.md §2, v8): the catalog flags bit3
# (default_is_expr) + the expr-text written AFTER the typmod, via the same token rendering a
# CHECK uses. Covers a `uuid DEFAULT uuidv7()` (text "uuidv7 ( )"), an `i32 DEFAULT 1 + 1`
# (text "1 + 1"), a CONSTANT default beside them (bit2, "k"), and a plain no-default column. An
# EMPTY table — the catalog encoding of expression defaults is the cross-core proof; the per-row
# evaluation (nondeterministic without a seed) is exercised by the conformance corpus instead.
# The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, g uuid DEFAULT uuidv7(), n i32 DEFAULT 1 + 1,
#                   k i32 DEFAULT 7, plain i16)
DEFAULT_EXPR_TABLE = {
  name: "t",
  columns: [
    col("id", "i32", pk: true),
    col("g", "uuid", default_expr: "uuidv7 ( )"),
    col("n", "i32", default_expr: "1 + 1"),
    col("k", "i32", default: 7),
    col("plain", "i16")
  ],
  rows: []
}.freeze

# Stored generated columns (v55, generated-columns.md §9): column flags bit7 is_generated with bit3,
# the generation text in the expr-text slot — a scalar (after the typmod), a NOT NULL text column
# (after the varchar length), an array (after the element descriptor) and a range (likewise). EMPTY
# table: the catalog bytes are the cross-core proof; computation is covered by the corpus.
GENERATED_TABLE = {
  name: "t",
  columns: [
    col("id", "i32", pk: true),
    col("a", "i32"),
    col("g", "i32", generated: "a * 2"),
    col("s", "text", not_null: true, generated: "a :: text || 'x'"),
    col("arr", "i32[]", generated: "array [ a , id ]"),
    col("r", "i32range", generated: "i32range ( a , a + 1 )")
  ],
  rows: []
}.freeze

# Virtual generated columns (v62, generated-columns.md §9): flags bit0 generated_virtual with bit7 and
# bit3 on a scalar (after the typmod), a NOT NULL decimal(6,1) (after its typmod), an array (after
# the element descriptor) and a range (likewise), beside a stored one. Each row stores NULL in every
# virtual slot.
GENERATED_VIRTUAL_TABLE = {
  name: "t",
  columns: [
    col("id", "i32", pk: true),
    col("a", "i32"),
    col("v", "i32", generated: "a * 2", virtual: true),
    col("d", "decimal", precision: 6, scale: 1, not_null: true, generated: "coalesce ( a , 0 ) / 3.0",
        virtual: true),
    col("arr", "i32[]", generated: "array [ a , id ]", virtual: true),
    col("r", "i32range", generated: "i32range ( a , a + 1 )", virtual: true),
    col("s", "i32", generated: "a + 1")
  ],
  rows: [[1, 10, nil, nil, nil, nil, 11], [2, nil, nil, nil, nil, nil, nil]]
}.freeze

# A table with a timestamp column: exercises the value codec's timestamp branch (the i64
# microsecond instant, the same 8-byte int-be-signflip body as i64 — type code 8). Covers a
# positive instant (2024-01-01 12:00:00), a pre-1970 negative one (1969-12-31 23:59:59.5), a
# BC-era one (0001-01-01 00:00:00 BC), the -infinity/+infinity sentinels (i64::MIN/MAX), and a
# NULL. Values are the raw micros the cores compute from the corresponding literals. PK is i32.
TIMESTAMP_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("ts", "timestamp")],
  rows: [[1, 1_704_110_400_000_000], [2, -500_000], [3, -62_167_219_200_000_000],
         [4, -9_223_372_036_854_775_808], [5, 9_223_372_036_854_775_807], [6, nil]]
}.freeze

# A table with a timestamptz column (type code 10): same 8-byte i64 body. The +05 literal
# normalizes to UTC (12:00+05 -> 07:00Z -> 1_704_092_400_000_000).
TIMESTAMPTZ_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("ts", "timestamptz")],
  rows: [[1, 1_704_110_400_000_000], [2, 1_704_092_400_000_000], [3, -500_000],
         [4, -9_223_372_036_854_775_808], [5, 9_223_372_036_854_775_807], [6, nil]]
}.freeze

# A table with an interval column (type code 11): the fixed 16-byte branch (i32 months ‖ i32 days
# ‖ i64 micros, big-endian, no sign-flip). Covers a positive multi-field value
# ('1 mon 2 days 03:04:05'), a negative value ('-1 day'), the zero interval, a months-only value
# ('1 mon') vs a '30 days' value that is SPAN-EQUAL but byte-distinct, and a NULL. Each interval
# value is the [months, days, micros] triple the cores compute from the literal. PK is i32.
INTERVAL_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("d", "interval")],
  rows: [[1, [1, 2, 11_045_000_000]], [2, [0, -1, 0]], [3, [0, 0, 0]],
         [4, [1, 0, 0]], [5, [0, 30, 0]], [6, nil]]
}.freeze

# A table with an (unconstrained) interval PRIMARY KEY (the interval-span-i128 encoding, encoding.md
# §2.10) — the first FIXED-width SIGNED 16-byte key. Rows are in canonical-span (= key) order:
# -1 mon < -1 day < 0 < 1 sec < 1 day < 1 mon < 100 years, exercising the sign boundary, the zero
# interval, and the month/day/time fields. All spans are distinct (span-equal intervals like
# `1 mon`/`30 days` would collide on the span-independent key). The cores build this via
#   CREATE TABLE t (k interval PRIMARY KEY, v i32); INSERT the rows.
# Each k value is the [months, days, micros] triple.
INTERVAL_PK_TABLE = {
  name: "t",
  columns: [col("k", "interval", pk: true), col("v", "i32")],
  rows: [[[-1, 0, 0], 6], [[0, -1, 0], 5], [[0, 0, 0], 4], [[0, 0, 1_000_000], 1],
         [[0, 1, 0], 2], [[1, 0, 0], 3], [[1200, 0, 0], 7]]
}.freeze

# Timestamp precision and interval qualifier typmods (v43, spec/design/timestamp.md §8, interval.md
# §6.1): the temporal typmod slot on timestamp(3) / timestamptz(0) / interval day to second(2) /
# interval year / interval(4) columns and on a composite type's timestamp(1) / interval minute fields,
# each table beside an all-NULL row (three tables so each record fits a 256-byte page). Stored values
# are already rounded/cut. The cores build this via
#   CREATE TYPE stamp AS (at timestamp(1), d interval minute)
#   CREATE TABLE t (id i32 PRIMARY KEY, ts timestamp(3), tz timestamptz(0), iv interval day to second(2))
#   CREATE TABLE u (id i32 PRIMARY KEY, iy interval year, ip interval(4))
#   CREATE TABLE v (id i32 PRIMARY KEY, s stamp)
#   INSERT INTO t (1, '2024-01-01 12:00:00.1234', '2024-01-01 12:00:00.4+00', '1 day 02:03:04.567'),
#                 (2, NULL, NULL, NULL)
#   INSERT INTO u (1, '2 years 5 months', '1.23449'), (2, NULL, NULL)
#   INSERT INTO v (1, ROW('2024-01-01 12:00:00.05', '3 minutes 20 seconds')), (2, NULL)
TEMPORAL_TYPMOD_TABLE = {
  types: [ctype("stamp", [field("at", "timestamp", temporal: temporal(precision: 1)),
                          field("d", "interval", temporal: temporal(fields: 5))])],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true),
                       col("ts", "timestamp", temporal: temporal(precision: 3)),
                       col("tz", "timestamptz", temporal: temporal(precision: 0)),
                       col("iv", "interval", temporal: temporal(fields: 10, precision: 2))],
             rows: [[1, 1_704_110_400_123_000, 1_704_110_400_000_000, [0, 1, 7_384_570_000]],
                    [2, nil, nil, nil]] },
           { name: "u",
             columns: [col("id", "i32", pk: true),
                       col("iy", "interval", temporal: temporal(fields: 1)),
                       col("ip", "interval", temporal: temporal(precision: 4))],
             rows: [[1, [24, 0, 0], [0, 0, 1_234_500]], [2, nil, nil]] },
           { name: "v",
             columns: [col("id", "i32", pk: true), col("s", "stamp")],
             rows: [[1, [1_704_110_400_100_000, [0, 0, 180_000_000]]], [2, nil]] }]
}.freeze

# A table with a date column (type code 16): exercises the value codec's date branch (the i32
# day count, the same 4-byte int-be-signflip body as i32). Covers a positive date (2024-01-15 ->
# day 19737), a pre-1970 negative one (1969-12-31 -> -1), a BC-era one (0044-03-15 BC -> astro -43
# -> day -735160), the -infinity/+infinity sentinels (i32::MIN/MAX), and a NULL. Values are the raw
# day counts the cores compute from the corresponding literals. PK is i32. (spec/design/date.md)
DATE_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("d", "date")],
  rows: [[1, 19_737], [2, -1], [3, -735_160], [4, -2_147_483_648], [5, 2_147_483_647], [6, nil]]
}.freeze

# The v66 time type (format.md, ../design/time.md §5): a time PRIMARY KEY (key-derivable, so elided
# from the leaf — the int-be-signflip width-8 key), a time(3) column (the u8 precision typmod slot), a
# time(2)[] column (the element typmod in the descriptor) and, in a second table, a composite with
# time(0) / time fields. Values are µs since midnight, already rounded as the cores store them:
# 24:00:00 (86_400_000_000) is the largest key. The cores build this via
#   CREATE TYPE span AS (starts time(0), ends time)
#   CREATE TABLE t (k time PRIMARY KEY, a time(3), tags time(2)[])
#   CREATE TABLE v (id i32 PRIMARY KEY, s span)
#   INSERT INTO t VALUES ('00:00', '12:34:56.1234', '{10:00:00.123,NULL}'), ('01:02:03.5', NULL, NULL),
#                        ('24:00', '23:59:59.9996', '{}')
#   INSERT INTO v VALUES (1, ROW('09:00:00.5', '10:30')), (2, NULL)
TIME_TABLE = {
  types: [ctype("span", [field("starts", "time", temporal: temporal(precision: 0)), field("ends", "time")])],
  tables: [{ name: "t",
             columns: [col("k", "time", pk: true),
                       col("a", "time", temporal: temporal(precision: 3)),
                       col("tags", "time[]", temporal: temporal(precision: 2))],
             rows: [[0, 45_296_123_000, [36_000_120_000, nil]],
                    [3_723_500_000, nil, nil],
                    [86_400_000_000, 86_400_000_000, []]] },
           { name: "v",
             columns: [col("id", "i32", pk: true), col("s", "span")],
             rows: [[1, [32_401_000_000, 37_800_000_000]], [2, nil]] }]
}.freeze

# Host types (v67, ../design/host-types.md §8/§11), written with the inet example extension: a host
# column (code 25 + the descriptor in an enum column's layout), a domain over a host type (its base
# 25 + descriptor), a host array (element 25 + descriptor), a composite with a host field, a host
# PRIMARY KEY (keyed and stored as bytea, so never elided from the leaf), a GiST index over the host
# column through the host opclass inet_ops (bound u16 len ‖ family ‖ bits ‖ prefix; six rows split
# the root, so the interior holds host unions), and an expression index on the host function
# masklen(inet) -> i32, whose dependency list carries the host argument type as 25 + descriptor.
# Values are inet/cidr bodies (family ‖ network ‖ bits ‖ address). The cores build this via
#   CREATE TYPE endpoint AS (addr inet, port i32)
#   CREATE DOMAIN subnet AS cidr
#   CREATE TABLE t (id i32 PRIMARY KEY, a inet NOT NULL, n subnet, tags inet[], e endpoint)
#   INSERT INTO t VALUES (1, '192.168.1.5/24', '192.168.1.0/24', '{10.0.0.1,::1}', ROW('10.1.2.3', 80)),
#     (2, '10.1.2.3', '10.0.0.0/8', NULL, NULL), (3, '::1', '::/0', '{}', ROW('2001:db8::1', 443)),
#     (4, '2001:db8::5/64', NULL, '{NULL}', NULL), (5, '10.9.8.7/16', '10.9.0.0/16', NULL, NULL),
#     (6, '172.16.0.1/12', '172.16.0.0/12', NULL, NULL)
#   CREATE INDEX t_a ON t USING gist (a inet_ops)
#   CREATE INDEX t_masklen ON t (masklen(a))
#   CREATE TABLE k (n cidr PRIMARY KEY)
#   INSERT INTO k VALUES ('10.0.0.0/8'), ('10.1.0.0/16'), ('::/0')
HOST_INET_TABLE = {
  types: [ctype("endpoint", [field("addr", "inet"), field("port", "i32")]), dtype("subnet", "cidr")],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true), col("a", "inet", not_null: true), col("n", "subnet"),
                       col("tags", "inet[]"), col("e", "endpoint")],
             indexes: [{ name: "t_a", cols: [1], kind: "gist" },
                       { name: "t_masklen", cols: [{ expr: "masklen ( a )" }],
                         host_deps: [{ name: "masklen", arg_types: [HOST_TYPES["inet"]], result: "i32",
                                       component_id: "jed.example/inet/masklen(inet)", semantic_version: 0,
                                       origin: 0, roles: [""] }] }],
             rows: [[1, inet_body("192.168.1.5/24"), cidr_body("192.168.1.0/24"),
                     [inet_body("10.0.0.1"), inet_body("::1")], [inet_body("10.1.2.3"), 80]],
                    [2, inet_body("10.1.2.3"), cidr_body("10.0.0.0/8"), nil, nil],
                    [3, inet_body("::1"), cidr_body("::/0"), [], [inet_body("2001:db8::1"), 443]],
                    [4, inet_body("2001:db8::5/64"), nil, [nil], nil],
                    [5, inet_body("10.9.8.7/16"), cidr_body("10.9.0.0/16"), nil, nil],
                    [6, inet_body("172.16.0.1/12"), cidr_body("172.16.0.0/12"), nil, nil]] },
           { name: "k", columns: [col("n", "cidr", pk: true)],
             rows: [[cidr_body("10.0.0.0/8")], [cidr_body("10.1.0.0/16")], [cidr_body("::/0")]] }]
}.freeze

# EXCLUDE with a host operator (v87, ../design/builtin-registration.md §7 step 7d): the exclusion
# element names inet_ops' `&&` (code 2 ‖ the symbol ‖ inet's type reference), and the backing GiST
# index, not partial, records the operator's function network_overlap(inet, inet) in its v31 list
# beside its opclass list. Six non-overlapping networks and a NULL (not indexed) make the tree split.
# The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, net inet, EXCLUDE USING gist (net inet_ops WITH &&))
#   INSERT INTO t VALUES (1, '10.0.0.0/16'), (2, '192.168.1.0/24'), (3, '2001:db8::/48'),
#     (4, NULL), (5, '10.1.0.0/16'), (6, '172.16.0.0/12'), (7, '::1')
# A GIN index over a host type that is not an array (v88, ../design/builtin-registration.md §7 step 7e):
# the layouts extension's wordset (varbytes, comma-separated words) through its wordset_ops, recorded
# as an opclass dependency (index_flags bit6: type, "wordset_ops", the type's component, version 0).
# Each posting prefix is the terminated escape of a word; a NULL value and an empty set carry none,
# and row 3's repeated word one entry. The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, s wordset)
#   INSERT INTO t VALUES (1, 'red,green'), (2, 'blue'), (3, 'red,blue,red'), (4, ''), (5, NULL),
#     (6, 'green,,yellow')
#   CREATE INDEX t_s ON t USING gin (s)
# (HOST_GIN_SQL in each core's golden test; page size 1024).
HOST_GIN_TABLE = {
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true), col("s", "wordset")],
             indexes: [{ name: "t_s", cols: [1], kind: "gin" }],
             rows: [[1, "red,green"], [2, "blue"], [3, "red,blue,red"], [4, ""], [5, nil], [6, "green,,yellow"]] }]
}.freeze

HOST_EXCLUDE_TABLE = {
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true), col("net", "inet")],
             indexes: [{ name: "t_net_excl", cols: [1], kind: "gist",
                         host_deps: [{ name: "network_overlap", arg_types: [HOST_TYPES["inet"], HOST_TYPES["inet"]],
                                       result: "boolean", component_id: "jed.example/inet/network_overlap(inet,inet)",
                                       semantic_version: 0, origin: 0, roles: ["&&"] }] }],
             exclusions: [{ name: "t_net_excl", index: "t_net_excl",
                            elements: [[1, { host: "&&", right: HOST_TYPES["inet"] }]] }],
             rows: [[1, inet_body("10.0.0.0/16")], [2, inet_body("192.168.1.0/24")],
                    [3, inet_body("2001:db8::/48")], [4, nil], [5, inet_body("10.1.0.0/16")],
                    [6, inet_body("172.16.0.0/12")], [7, inet_body("::1")]] }]
}.freeze

# Host types of the fixed-width layout classes (v68, ../design/host-types.md §2.1/§8), written with
# the layouts example extension: ord16/ord32/ord64 (int16/int32/int64) and hex3/hex8/hex16 (bytes(3),
# bytes(8), bytes(16)). Each takes every byte rule of the built-in type of its class: an ord64 PRIMARY
# KEY is an i64 key, elided from the leaf; hex16 is byte-for-byte a uuid; hex8 is the i64 whose body its
# eight bytes are (so base plus offsets applies); hex3 is three raw bytes with a 3-byte slot and an
# unframed key (k's elided key). An ord64[] takes the packed element region; a GiST index over hex16
# takes the scalar `=` opclass (hex16 registers no opclass of its own, descriptor flags 0). The cores
# build this via
#   CREATE TYPE pair AS (x ord32, y hex3)
#   CREATE DOMAIN pos AS ord32
#   CREATE TABLE t (id ord64 PRIMARY KEY, a ord16, b ord32, c hex3, d hex8, e hex16, xs ord64[],
#     ys hex3[], p pair, g pos)
#   INSERT INTO t VALUES (1, '#10', '#100', '000001', '0000000000000001',
#       '00000000000000000000000000000001', '{#1,#2}', '{010203}', ROW('#7', 'aabbcc'), '#3'),
#     (2, '#20', '#200', '000002', '0000000000000002', '00000000000000000000000000000002', NULL, NULL,
#       NULL, NULL), ... (8 rows; HOST_LAYOUTS_SQL in each core's golden test)
#   CREATE UNIQUE INDEX t_c ON t (c)
#   CREATE INDEX t_d ON t (d)
#   CREATE INDEX t_e ON t USING gist (e)
#   CREATE TABLE k (k hex3 PRIMARY KEY, v ord16)
#   INSERT INTO k VALUES ('0a0000', '#1'), ('000a00', '#2'), ('00000a', '#3')
#   CREATE TABLE m (id i32 PRIMARY KEY, b bounded(3), s step64(10), bs bounded(2)[])
#   INSERT INTO m VALUES (1, 'abc', '#17', '{ab,c}'), (2, NULL, '#-25', NULL), (3, 'x', NULL, '{NULL,xy}')
def hex_b(hex) = [hex].pack("H*").b

# The i64 whose int-be-signflip body is the eight bytes `hex` (a bytes(8) value, erased to i64).
def hex8_i64(hex)
  u = hex_b(hex).unpack1("Q>") ^ (1 << 63)
  u >= (1 << 63) ? u - (1 << 64) : u
end

def hex16_uuid(hex) = uuid_from_bytes(hex_b(hex))

HOST_LAYOUTS_TABLE = {
  types: [ctype("pair", [field("x", "ord32"), field("y", "hex3")]), dtype("pos", "ord32")],
  tables: [{ name: "t",
             columns: [col("id", "ord64", pk: true), col("a", "ord16"), col("b", "ord32"), col("c", "hex3"),
                       col("d", "hex8"), col("e", "hex16"), col("xs", "ord64[]"), col("ys", "hex3[]"),
                       col("p", "pair"), col("g", "pos")],
             indexes: [{ name: "t_c", cols: [3], unique: true },
                       { name: "t_d", cols: [4] },
                       { name: "t_e", cols: [5], kind: "gist" }],
             rows: [[1, 10, 100, hex_b("000001"), hex8_i64("0000000000000001"),
                     hex16_uuid("00000000000000000000000000000001"), [1, 2], [hex_b("010203")],
                     [7, hex_b("aabbcc")], 3],
                    [2, 20, 200, hex_b("000002"), hex8_i64("0000000000000002"),
                     hex16_uuid("00000000000000000000000000000002"), nil, nil, nil, nil],
                    [3, 30, 300, hex_b("000003"), hex8_i64("0000000000000003"),
                     hex16_uuid("00000000000000000000000000000003"), [], [], nil, -1],
                    [-4, nil, nil, nil, nil, nil, [nil], [nil, hex_b("ffffff")], [nil, nil], nil],
                    [5, -50, -500, hex_b("ffffff"), hex8_i64("ffffffffffffffff"),
                     hex16_uuid("ffffffffffffffffffffffffffffffff"), [5, -6], [hex_b("aabbcc"), hex_b("ddeeff")],
                     [-1, hex_b("000000")], 50],
                    [6, 32_767, 2_147_483_647, hex_b("800000"), hex8_i64("8000000000000000"),
                     hex16_uuid("80000000000000000000000000000000"), [9_223_372_036_854_775_807],
                     [hex_b("800000")], nil, -2_147_483_648],
                    [7, -32_768, -2_147_483_648, hex_b("7fffff"), hex8_i64("7fffffffffffffff"),
                     hex16_uuid("7fffffffffffffffffffffffffffffff"), [-9_223_372_036_854_775_808], nil, nil, 0],
                    [8, 0, 0, hex_b("000000"), hex8_i64("0000000000000000"),
                     hex16_uuid("00000000000000000000000000000000"), [0, 0, 0], [hex_b("000000")],
                     [0, hex_b("000001")], 1]] },
           { name: "k", columns: [col("k", "hex3", pk: true), col("v", "ord16", default: 9),
                                  col("w", "hex8", default: nil), col("x", "hex3", default: hex_b("abcdef"))],
             rows: [[hex_b("0a0000"), 1, nil, hex_b("abcdef")], [hex_b("000a00"), 2, nil, hex_b("abcdef")],
                    [hex_b("00000a"), 3, nil, hex_b("abcdef")]] },
           # icase's unique index is in key order (a < Bb < C), not byte order (v69).
           { name: "s", columns: [col("id", "i32", pk: true), col("v", "icase"), col("w", "opaque")],
             indexes: [{ name: "s_v", cols: [1], unique: true }],
             rows: [[1, "Bb", "x"], [2, "a", nil], [3, "C", "Y"], [4, nil, "z"]] },
           # Uses with a typmod (v70, host-types.md §2.5): each descriptor carries flags bit 5 and the
           # i32. The values are stored as typmod_apply left them (step64(10) rounds toward zero).
           { name: "m", columns: [col("id", "i32", pk: true), col("b", "bounded(3)"), col("s", "step64(10)"),
                                  col("bs", "bounded(2)[]")],
             rows: [[1, "abc", 10, %w[ab c]], [2, nil, -20, nil], [3, "x", nil, [nil, "xy"]]] }]
}.freeze

# A host type of the bool class (v71, ../design/host-types.md §2.1/§8), written with the layouts example
# extension's flag (yes/no): each use erases to boolean, so a flag column is a boolean's bytes for every
# byte rule — the one-byte body in a fixed slot, the bare one-byte key (t's leading flag key member is
# elided from the leaf), a flag[] element, a composite field, a constant default (0x00 present, then the
# byte), and a GiST index taking the scalar `=` opclass's [min, max] key-blob bound (flag registers no
# opclass, descriptor flags 0). The cores build this via
#   CREATE TYPE fpair AS (a flag, b i32)
#   CREATE TABLE t (k flag, id i32, v flag, xs flag[], p fpair, PRIMARY KEY (k, id))
#   INSERT INTO t VALUES ('no', 1, 'yes', '{yes,no}', ROW('yes', 7)), ('no', 2, NULL, NULL, NULL),
#     ('yes', 1, 'no', '{NULL}', ROW(NULL, NULL)), ('yes', 3, 'yes', '{}', ROW('no', -1))
#   CREATE INDEX t_v ON t (v)
#   CREATE INDEX t_vg ON t USING gist (v)
#   CREATE TABLE d (id i32 PRIMARY KEY, f flag DEFAULT 'yes', g flag DEFAULT NULL)
#   INSERT INTO d (id) VALUES (1), (2)
# (HOST_BOOL_SQL in each core's golden test).
HOST_BOOL_TABLE = {
  types: [ctype("fpair", [field("a", "flag"), field("b", "i32")])],
  tables: [{ name: "t",
             columns: [col("k", "flag", pk: true), col("id", "i32", pk: true), col("v", "flag"),
                       col("xs", "flag[]"), col("p", "fpair")],
             indexes: [{ name: "t_v", cols: [2] },
                       { name: "t_vg", cols: [2], kind: "gist" }],
             rows: [[false, 1, true, [true, false], [true, 7]],
                    [false, 2, nil, nil, nil],
                    [true, 1, false, [nil], [nil, nil]],
                    [true, 3, true, [], [false, -1]]] },
           { name: "d", columns: [col("id", "i32", pk: true), col("f", "flag", default: true),
                                  col("g", "flag", default: nil)],
             rows: [[1, true, nil], [2, true, nil]] }]
}.freeze

# One bit per bool value (v72, format.md "Leaf node" kind 7, ../design/layout-classes.md §13.7 7e): 300
# rows over several 256-byte leaves, so the bit regions' saving moves the split points. a is mixed; b is
# true through id 150 (NULL every ninth) and false after it, so leaves come all true and all false;
# f, the layouts extension's flag (a bool-class host type, which erases to boolean), is NULL every
# fourth and true on odd ids. The elided id key is no region. The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, a boolean, b boolean, f flag)
#   INSERT INTO t SELECT g, g % 3 = 0, CASE WHEN g <= 150 AND g % 9 = 0 THEN NULL ELSE g <= 150 END,
#     CASE WHEN g % 4 = 0 THEN NULL ELSE g % 2 = 1 END FROM generate_series(1, 300) AS s(g)
# (BOOL_BITS_SQL in each core's golden test).
BOOL_BITS_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("a", "boolean"), col("b", "boolean"), col("f", "flag")],
  rows: (1..300).map do |g|
    [g, (g % 3).zero?, g <= 150 && (g % 9).zero? ? nil : g <= 150, (g % 4).zero? ? nil : g.odd?]
  end
}.freeze

# The malformed bit-region source (v72): 300 rows of a bool column over several 256-byte leaves under
# an interior root, v NULL every tenth row and true on odd ids. The forge sets, in the second leaf, the
# first padding bit of the value bitmap, and in the third, the value bit of its first NULL row,
# resealing each page; reading either leaf is XX001 while the first still serves.
MALFORMED_BOOL_BITS_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("v", "boolean")],
  rows: (1..300).map { |i| [i, (i % 10).zero? ? nil : i.odd?] }
}.freeze

# Host type uses whose class follows their typmod (v73, ../design/host-types.md §2.5/§8;
# ../design/layout-classes.md §13.7 7i), written with the layouts example extension's tag(n) (a varbytes
# type whose class rule gives bytes(n); typmod_apply pads with spaces to n) and scaled(p) (an int64 type
# whose rule gives int16 for p ≤ 4, int32 for p ≤ 9, int64 otherwise). Each use's descriptor records its
# own class, and every byte rule of that use follows it: t's key members tag(3) and scaled(4) are bytes(3)
# and i16 keys (both elided from the leaf), w an i32 column with an i32 B-tree, v (scaled(12)) the
# registered int64, u (tag, no typmod) the registered varbytes with its B-tree, d a domain over scaled(9)
# (an i32 base), xs a bytes(2) element, ys an i16 element, p a composite of a bytes(2) field and an i16
# field. A non-NULL constant default of a class-rule use (d.t) persists as expression text; a NULL one
# (d.s) and one of a use without a typmod (d.n, the int64 #5) as value bytes. The cores build this via
#   CREATE TYPE tpair AS (a tag(2), b scaled(4))
#   CREATE DOMAIN tdom AS scaled(9)
#   CREATE TABLE t (k tag(3), s scaled(4), w scaled(9), v scaled(12), u tag, d tdom, xs tag(2)[],
#     ys scaled(4)[], p tpair, PRIMARY KEY (k, s))
#   INSERT INTO t VALUES ('ab', '#1', '#100000', '#123456789012', 'free', '#-7', '{a,bc}', '{#1,#-9999}',
#     ROW('x', '#12')), ('ab', '#-2', NULL, NULL, NULL, NULL, NULL, NULL, NULL),
#     ('zzz', '#9999', '#-999999999', '#-1', '', '#0', '{NULL}', '{}', ROW(NULL, NULL))
#   CREATE INDEX t_u ON t (u)
#   CREATE INDEX t_w ON t (w)
#   CREATE TABLE d (id i32 PRIMARY KEY, t tag(3) DEFAULT 'x', s scaled(4) DEFAULT NULL, n scaled DEFAULT '#5')
#   INSERT INTO d (id) VALUES (1), (2)
# (hostClassRuleGoldenSQL in each core's golden test).
# The i16 whose int-be-signflip body is the two bytes of `str` (a bytes(2) value, erased to i16).
def bytes2_i16(str)
  u = str.b.unpack1("n") ^ 0x8000
  u >= 0x8000 ? u - 0x10000 : u
end

# Host types of the float, decimal, interval and jsonb classes (v83, builtin-registration.md §7 step 6c
# item 6d; host-types.md §2.1, §8), through the layouts example extension: celsius (float64) as a leading
# primary-key member (a float key, not elided), kelvin (float32), money2 (decimal: the variable-width
# codec without a typmod; v89, step 7f: money2(8,2) and money2(20,4) take numeric(p,s)'s 4- and 16-byte
# slots, its directory entry flags bit 7), lapse(1) (interval with a precision typmod, recorded in the
# reference's i32), doc (jsonb), tod (time_io: int64), a celsius[] element, composite fields and constant
# defaults, with B-tree indexes on money2, money2(8,2) and lapse. Each value is the built-in value of its class for every byte
# rule. The cores build this via
#   CREATE TYPE lreading AS (t celsius, s lapse)
#   CREATE TABLE t (c celsius PRIMARY KEY, k kelvin, m money2, s lapse(1), d doc, w tod, xs celsius[], r lreading,
#     p money2(8,2), pw money2(20,4))
#   INSERT INTO t VALUES ('21.5', '300.25', '19.99', '1 day 1.26 seconds', '{"a": 1}', '08:00', '{1.5,NULL}',
#     ROW('-3', '2 hours'), '12.345', '1.23456'), ('-40', NULL, '-0.004', NULL, NULL, '24:00:00', '{}', NULL,
#     '-999999.99', NULL)
#   CREATE INDEX t_m ON t (m)
#   CREATE INDEX t_p ON t (p)
#   CREATE INDEX t_s ON t (s)
#   CREATE TABLE d (id i32 PRIMARY KEY, c celsius DEFAULT '1.5', m money2 DEFAULT '2.50',
#     s lapse DEFAULT '1 day', j doc DEFAULT '[]')
#   INSERT INTO d (id) VALUES (1), (2)
# (hostClassLanesGoldenSQL in each core's golden test).
HOST_CLASS_LANES_TABLE = {
  types: [ctype("lreading", [field("t", "celsius"), field("s", "lapse")])],
  tables: [{ name: "t",
             columns: [col("c", "celsius", pk: true), col("k", "kelvin"), col("m", "money2"), col("s", "lapse(1)"),
                       col("d", "doc"), col("w", "tod"), col("xs", "celsius[]"), col("r", "lreading"),
                       col("p", "money2(8,2)"), col("pw", "money2(20,4)")],
             indexes: [{ name: "t_m", cols: [2] }, { name: "t_p", cols: [8] }, { name: "t_s", cols: [3] }],
             rows: [[21.5, 300.25, "19.99", [0, 1, 1_300_000], [:obj, [["a", [:num, "1"]]]], 28_800_000_000,
                     [1.5, nil], [-3.0, [0, 0, 7_200_000_000]], "12.35", "1.2346"],
                    [-40.0, nil, "-0.004", nil, nil, 86_400_000_000, [], nil, "-999999.99", nil]] },
           { name: "d", columns: [col("id", "i32", pk: true), col("c", "celsius", default: 1.5),
                                  col("m", "money2", default: "2.50"), col("s", "lapse", default: [0, 1, 0]),
                                  col("j", "doc", default: [:arr, []])],
             rows: [[1, 1.5, "2.50", [0, 1, 0], [:arr, []]], [2, 1.5, "2.50", [0, 1, 0], [:arr, []]]] }]
}.freeze

HOST_CLASS_RULE_TABLE = {
  types: [ctype("tpair", [field("a", "tag(2)"), field("b", "scaled(4)")]), dtype("tdom", "scaled(9)")],
  tables: [{ name: "t",
             columns: [col("k", "tag(3)", pk: true), col("s", "scaled(4)", pk: true), col("w", "scaled(9)"),
                       col("v", "scaled(12)"), col("u", "tag"), col("d", "tdom"), col("xs", "tag(2)[]"),
                       col("ys", "scaled(4)[]"), col("p", "tpair")],
             indexes: [{ name: "t_u", cols: [4] }, { name: "t_w", cols: [2] }],
             rows: [["ab ", 1, 100_000, 123_456_789_012, "free", -7, [bytes2_i16("a "), bytes2_i16("bc")], [1, -9999],
                     [bytes2_i16("x "), 12]],
                    ["ab ", -2, nil, nil, nil, nil, nil, nil, nil],
                    ["zzz", 9999, -999_999_999, -1, "", 0, [nil], [], [nil, nil]]] },
           { name: "d", columns: [col("id", "i32", pk: true), col("t", "tag(3)", default_expr: "'x'"),
                                  col("s", "scaled(4)", default: nil), col("n", "scaled", default: 5)],
             rows: [[1, "x  ", nil, 5], [2, "x  ", nil, 5]] }]
}.freeze

# The type directory golden (v74, format.md *Type directory entry*; layout-classes.md §13.8): every kind
# of reference in one catalog, so the directory's numbering is pinned across uses — a host type with a
# class-rule pair (tag(3) stores as bytes(3), tag(2) as bytes(2), its entry varbytes) and one without a
# typmod (scaled), varchar(n), numeric(p,s), an interval qualifier with a precision, timestamp(p), an
# array of varchar(n), a range (whose element shares timestamp's entry), a composite's numeric and host
# fields, and a domain over char(n).
TYPE_DIRECTORY_TABLE = {
  types: [ctype("tdpair", [field("q", "decimal", precision: 6, scale: 2), field("h", "tag(2)")]),
          dtype("tdcode", "bpchar", varchar_len: 3)],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true), col("name", "text", varchar_len: 8),
                       col("amt", "decimal", precision: 10, scale: 2),
                       col("iv", "interval", temporal: temporal(fields: 10, precision: 2)),
                       col("ts", "timestamp", temporal: temporal(precision: 3)), col("tz", "timestamptz"),
                       col("tags", "text[]", varchar_len: 4), col("r", "tsrange"), col("p", "tdpair"),
                       col("c", "tdcode"), col("k", "tag(3)"), col("sc", "scaled")],
             rows: [[1, "alpha", "12.50", [0, 1, 7_384_500_000], 1_704_110_400_125_000, nil, %w[ab cd], nil,
                     ["1.50", bytes2_i16("a ")], "xy ", "ab ", nil],
                    [2, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil]] }]
}.freeze

# The malformed-time source (v66): row 2's v is 12:34:56, which the forge overwrites with
# 24:00:00.000001 — one microsecond past the largest time.
# The malformed host-time source (v83): the layouts extension's tod (time_io, an int64-class host
# type) whose row 2 the forge overwrites with 24:00:00.000001 — outside time_io's stored range
# (builtin-registration.md §7 step 6c item 6d, A-3). A semantic lie: the reference decoder reads an
# int64, the stored range being the host type's codec's.
MALFORMED_HOST_TIME_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("v", "tod")],
  rows: [[1, 0], [2, 45_296_000_000], [3, 86_400_000_000]]
}.freeze

# Three text[] rows, each one element; rows 2 and 3 get a bad length (malformed :value_length, v94).
MALFORMED_VALUE_LENGTH_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("tags", "text[]")],
  rows: [[1, ["ok"]], [2, ["abc"]], [3, ["xyz"]]]
}.freeze

MALFORMED_TIME_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("v", "time")],
  rows: [[1, 0], [2, 45_296_000_000], [3, 86_400_000_000]]
}.freeze

# A table with a f64 column (type code 12): exercises the value codec's 8-byte IEEE branch.
# Covers a positive fraction, a negative value, +0 and -0 (the sign bit is preserved on disk —
# distinct bytes 0x0000…/0x8000…), +Infinity, -Infinity, a canonicalized NaN (stored as the single
# quiet pattern 0x7FF8…000 regardless of source — float.md §10), a NULL, and Float::MAX (a full
# mantissa, bits 0x7FEFFFFFFFFFFFFF). The PK is an i32 so this fixture exercises the float VALUE
# codec in a nullable, non-key column (the float PRIMARY KEY form is the separate float64_pk_table.jed
# golden, §2.8). Values are the exact f64 the cores compute from the literals.
FLOAT64_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("d", "f64")],
  rows: [[1, 1.5], [2, -2.5], [3, 0.0], [4, -0.0], [5, Float::INFINITY],
         [6, -Float::INFINITY], [7, Float::NAN], [8, nil], [9, Float::MAX]]
}.freeze

# A table with a f32 column (type code 13): the 4-byte IEEE branch. Same special-value coverage
# as FLOAT64_TABLE (+0/-0 distinct on disk, ±Infinity, a canonicalized NaN → 0x7FC00000, NULL) plus
# 100.25 (exactly representable in binary32, bits 0x42C88000). Values are exactly representable in
# binary32 so the f64 fixture value equals the f32-widened decode. PK is i32 (the float PRIMARY KEY
# form is float32_pk_table.jed).
FLOAT32_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("r", "f32")],
  rows: [[1, 1.5], [2, -2.5], [3, 0.0], [4, -0.0], [5, Float::INFINITY],
         [6, -Float::INFINITY], [7, Float::NAN], [8, nil], [9, 100.25]]
}.freeze

# A table with a f64 PRIMARY KEY (the float-order-preserving key, ../design/encoding.md §2.8): the
# B-tree iterates float keys in the float TOTAL order (-Inf < finite < +Inf < NaN; -0 = +0). Pins
# that the executor encodes a float PK to the §2.8 bytes (canonicalized IEEE bits + the sign/all
# bit-flip), cross-core byte-identical. In-contract LITERAL values only (no transcendentals), so the
# image is deterministic across cores; the rows are listed out of key order to prove the generator
# sorts by the encoded float key. A PK is NOT NULL, so the key is the bare body (no presence tag).
FLOAT64_PK_TABLE = {
  name: "fk",
  columns: [col("k", "f64", pk: true), col("v", "i32")],
  rows: [[1.5, 1], [-Float::INFINITY, 2], [0.0, 3], [Float::NAN, 4],
         [-1.5, 5], [Float::INFINITY, 6]]
}.freeze

# A table with a f32 PRIMARY KEY (the 4-byte float-order-preserving key, §2.8). Same coverage as
# FLOAT64_PK_TABLE at single precision; values exactly representable in binary32.
FLOAT32_PK_TABLE = {
  name: "fk",
  columns: [col("k", "f32", pk: true), col("v", "i32")],
  rows: [[1.5, 1], [-Float::INFINITY, 2], [0.0, 3], [Float::NAN, 4],
         [-1.5, 5], [Float::INFINITY, 6]]
}.freeze

# Incompressible filler (format.md "Fixtures"): xorshift32(seed "JEDB") mapped to a 64-char
# alphabet (text) or raw bytes (bytea). High-entropy output has no 4-byte repeats, so the LZ4
# encoder never wins store-smaller and the value deterministically stays PLAIN. Mirrored in the
# cores' golden/cost tests. Each call restarts at the seed (one fixed stream per length).
ALPHA64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
FILLER_SEED = 0x4A454442

def filler_step(x)
  x ^= (x << 13) & 0xFFFFFFFF
  x ^= x >> 17
  (x ^ ((x << 5) & 0xFFFFFFFF)) & 0xFFFFFFFF
end

def filler_text(n)
  x = FILLER_SEED
  out = +""
  n.times do
    x = filler_step(x)
    out << ALPHA64[x % 64]
  end
  out
end

def filler_bytes(n)
  x = FILLER_SEED
  out = +"".b
  n.times do
    x = filler_step(x)
    out << (x % 256).chr
  end
  out
end

# A table with large INCOMPRESSIBLE text + bytea values that must spill OUT-OF-LINE PLAIN to
# overflow pages (large-values.md §12). At page_size 256 the per-record cap is
# RECORD_MAX = (256-16-12)/2 = 114 (v7), so a value of ~600/300 bytes exceeds it: compression is
# attempted first (Slice B) but rejected by store-smaller (the filler is high-entropy), so the
# record holds a fixed 0x02 pointer (u32 first_page + u32 len) and the raw bytes live in a chain
# of page_type-4 slabs (240 bytes each). Row 1's text (600 B → 3 slabs) and bytea (300 B → 2
# slabs) both spill; row 2's values stay inline; row 3 is NULL/NULL. Exercises multi-page chains,
# multi-column spill, and the inline+external mix in one leaf. The PK stays i32.
OVERFLOW_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("body", "text"), col("blob", "bytea")],
  rows: [[1, filler_text(600), filler_bytes(300)], [2, "small", ["cafe"].pack("H*")], [3, nil, nil]]
}.freeze

# A table with large COMPRESSIBLE values exercising Slice B's forms (large-values.md §13,
# format.md "Large values", lz4.md). At page_size 256 (RECORD_MAX 114, C = 240, v7):
# row 1's 600-char "x" run compresses to a few bytes → 0x03 inline-compressed text — and its
# 200-byte 0xAB bytea run → 0x03 inline-compressed bytea (two compressed values, one record);
# row 2's 400-char half-filler/half-run text compresses to ~200 B — smaller than plain but still
# over RECORD_MAX → 0x04 external-compressed (a chain carrying the COMPRESSED block);
# row 3 stays fully inline-plain; row 4 is NULL/NULL. PK i32.
COMPRESSED_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("body", "text"), col("blob", "bytea")],
  rows: [[1, "x" * 600, (["ab"].pack("H*") * 200)],
         [2, filler_text(200) + ("y" * 200), nil],
         [3, "tiny", ["cafe"].pack("H*")],
         [4, nil, nil]]
}.freeze

# A table with SECONDARY INDEXES (v5 — indexes.md): pins the catalog reshape and the index
# trees. The PK list order (b, a) DIFFERS from declaration order (the lifted composite-PK
# narrowing — pk ordinals [1, 0]); index `i_u` covers a NULLABLE uuid column holding a NULL
# (the encoding.md §2.2 presence tag in stored index order — present values first, NULL
# last), and `t_a_b_idx` is the auto-named two-column index. Index records have EMPTY
# payloads (key only). Indexes listed in ascending lowercased-name order (the catalog
# order). The cores build this via
#   CREATE TABLE t (a i32, b i32, u uuid, PRIMARY KEY (b, a));
#   CREATE INDEX i_u ON t (u);  CREATE INDEX ON t (a, b);
# and insert rows in ascending storage-key order.
INDEX_TABLE = {
  name: "t",
  columns: [col("a", "i32", pk: true), col("b", "i32", pk: true), col("u", "uuid")],
  pk_order: [1, 0], # PRIMARY KEY (b, a)
  indexes: [
    { name: "i_u", cols: [2] },
    { name: "t_a_b_idx", cols: [0, 1] }
  ],
  rows: [[1, 10, "550e8400-e29b-41d4-a716-446655440000"],
         [2, 10, nil],
         [3, 20, "00000000-0000-0000-0000-000000000000"]]
}.freeze

# Degenerate interior fan-out (format.md "Interior node" / "Fan-out"; bplus-reshape.md §4.2): a
# secondary index over near-RECORD_MAX(0) text keys. Each entry key is 112 bytes (nullable-slot
# tag + the terminated 105-char text + the 4-byte i32 storage key ≤ RECORD_MAX(0) = 114), so an
# index leaf holds two entries, and two separators overflow an interior page (8·2 + 4 + 2·112 =
# 244 > C = 240): the second leaf split forces the pinned `N = 2 → m = 1` interior split, leaving
# a legal **N = 0 interior node** on disk under a 1-separator root. The table rows themselves
# externalize their text (the 116-byte inline record exceeds RECORD_MAX(2) = 98; filler64 is
# incompressible, so store-smaller rejects compression → external-plain chains), so the fixture
# also pins long-key index entries over spilled values. Values share the incompressible filler64
# tail behind a distinct leading letter, so keys are distinct and sort by that letter.
MAX_SEP_TABLE = {
  name: "m",
  columns: [col("id", "i32", pk: true), col("s", "text")],
  indexes: [{ name: "i_s", cols: [1] }],
  rows: (0...6).map { |i| [i + 1, ("A".ord + i).chr + filler_text(104)] }
}.freeze

# A table with UNIQUE indexes (v6 — indexes.md §8, constraints.md §5): pins the per-index
# flags byte. `t_v_key` is the UNIQUE constraint's auto-named index over a NULLABLE column
# holding two NULLs (NULLS DISTINCT — both entries stored, side by side after the present
# value); `wv` is a named two-column UNIQUE constraint; `uq` is a CREATE UNIQUE INDEX; `nu`
# is a plain index over the same column as `t_v_key` (flags 0 beside flags 1). The cores
# build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32,
#                   UNIQUE (v), CONSTRAINT wv UNIQUE (w, v));
#   CREATE INDEX nu ON t (v);  CREATE UNIQUE INDEX uq ON t (w);
UNIQUE_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("v", "i32"), col("w", "i32")],
  indexes: [
    { name: "nu", cols: [1] },
    { name: "t_v_key", cols: [1], unique: true, constraint: true },
    { name: "uq", cols: [2], unique: true },
    { name: "wv", cols: [2, 1], unique: true, constraint: true }
  ],
  rows: [[1, 10, 100], [2, nil, 200], [3, nil, 300]]
}.freeze

# A table with EXPRESSION index keys (v26 — indexes.md §1/§6): pins the per-index key-element
# encoding — a plain column ordinal (`t_email_idx`, cols [1]) beside an expression element (the
# 0xFFFF sentinel + the canonical text "lower ( email )" for the UNIQUE `t_lower_idx`). The table
# is EMPTY (no rows), so both index trees are empty (root 0) and no per-row evaluation is needed —
# the fixture isolates the v26 catalog change (the entry bytes are covered by text_pk/collation
# fixtures). Indexes in ascending lowercased-name order. The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, email text);
#   CREATE INDEX ON t (email);  CREATE UNIQUE INDEX ON t (lower(email));
EXPR_INDEX_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("email", "text")],
  indexes: [
    { name: "t_email_idx", cols: [1] },
    { name: "t_lower_idx", cols: [{ expr: "lower ( email )" }], unique: true }
  ],
  rows: []
}.freeze

# A table with PARTIAL index predicates (v27 — indexes.md §9): pins the index_flags bit1 + the
# canonical predicate text after index_root_page. A plain partial index (`t_amt_idx`, cols [2],
# WHERE status = 'active') beside a UNIQUE partial index (`t_uact`, cols [2], unique, same predicate)
# and a NON-partial index (`t_status_idx`, cols [1], bit1 clear — byte-identical to v26). The table is
# EMPTY (no rows), so all three trees are empty (root 0) — the fixture isolates the v27 catalog change.
# Indexes in ascending lowercased-name order (t_amt_idx < t_status_idx < t_uact). The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, status text, amt i32);
#   CREATE INDEX ON t (amt) WHERE status = 'active';
#   CREATE UNIQUE INDEX t_uact ON t (amt) WHERE status = 'active';
#   CREATE INDEX ON t (status);
# A table with ORDERED index keys (v46 — indexes.md §11, encoding.md §2.16): pins index_flags bit4 +
# the per-element option bytes and the ordered entry slots. `t_v_desc` is DESC (NULLS FIRST by
# default: present tag 0xFF + the inverted body, NULL 0xFE) over a variable-width text column — the
# inversion of a terminated body; `t_n_nf` is ASC NULLS FIRST (NULL 0x00, present 0x01 + the body);
# `t_mix` mixes DESC NULLS LAST (present 0xFE + inverted body, NULL 0xFF) on a decimal with a
# default ASC element (the option list still names it); `t_plain` is an ordinary index beside them
# (no option bytes). The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, v text, n i32, d decimal)
#   CREATE INDEX t_v_desc ON t (v DESC);  CREATE INDEX t_n_nf ON t (n NULLS FIRST)
#   CREATE UNIQUE INDEX t_mix ON t (d DESC NULLS LAST, n);  CREATE INDEX t_plain ON t (n)
#   INSERT (1, 'b', 10, 1.5); (2, NULL, NULL, NULL); (3, 'a', 20, -2); (4, 'ab', NULL, 100)
ORDERED_INDEX_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("v", "text"), col("n", "i32"), col("d", "decimal")],
  indexes: [
    { name: "t_mix", cols: [3, 2], unique: true, orders: %i[desc_nulls_last asc] },
    { name: "t_n_nf", cols: [2], orders: [:asc_nulls_first] },
    { name: "t_plain", cols: [2] },
    { name: "t_v_desc", cols: [1], orders: [:desc] }
  ],
  rows: [[1, "b", 10, "1.5"], [2, nil, nil, nil], [3, "a", 20, "-2"], [4, "ab", nil, "100"]]
}.freeze

PARTIAL_INDEX_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("status", "text"), col("amt", "i32")],
  indexes: [
    { name: "t_amt_idx", cols: [2], predicate: "status = 'active'" },
    { name: "t_status_idx", cols: [1] },
    { name: "t_uact", cols: [2], unique: true, predicate: "status = 'active'" }
  ],
  rows: []
}.freeze

# A table with ARRAY (T[]) columns (v10 — spec/design/array.md): pins the catalog array-column
# entry (type_code 15 + the element-type descriptor, §3) and the compact value body (§4). Two
# array columns — an i32[] (fixed-width elements: NO per-element length prefix) and a text[]
# (variable-width). Row 1 is a plain int + text array; row 2 has an EMPTY array (ndim=0) and an
# empty text array; row 3 has a NULL element (the HAS_NULLS bitmap branch) and a whole-value NULL
# array (the lone 0x01 tag — distinct from an array OF a NULL element). Row 4 pins the §12 shapes:
# a 2-D i32[] (ndim=2, dims [2,2]) and a custom-lower-bound text[] ([2:3], so the lb i32 field is
# exercised). The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, xs i32[], tags text[])
#   INSERT (1, ARRAY[10,20,30], ARRAY['a','b']); (2, '{40,50}', '{}'); (3, ARRAY[1,NULL,3], NULL)
#   INSERT (4, ARRAY[ARRAY[10,20],ARRAY[30,40]], '[2:3]={x,y}')
# A table with a HOST-FUNCTION index dependency (v31 — extensibility.md §8.1): pins the index_flags
# bit2 has_host_deps + the persisted dependency list (name + signature + component id + semantic
# version) after index_root_page. The index `t_geo_idx` is on the expression `geo_hash(a)`, where
# geo_hash is a host scalar function (i64 -> i64), component "com.example/geo_hash" at semantic
# version 1. The table is EMPTY, so the tree is empty (root 0) — the fixture isolates the v31 catalog
# change. The cores build this with a registered `geo_hash` host function (Immutable + that component
# id + version) via
#   CREATE TABLE t (id i64 PRIMARY KEY, a i64)
#   CREATE INDEX t_geo_idx ON t (geo_hash(a))
# A v32 expression + partial index pins two exact names, including an alias, in sorted order.
TIMEZONE_INDEX_TABLE = {
  name: "t", columns: [col("id", "i32", pk: true), col("ts", "timestamptz")],
  indexes: [{ name: "t_zone_idx", cols: [{expr: "ts at time zone 'US/Eastern'"}, {expr: "ts at time zone 'America/New_York'"}],
    predicate: "ts is not null", timezone_deps: { dynamic: false,
      zones: %w[America/New_York US/Eastern].map { |name| { name: name, version: "2026a",
        checksum: Zlib.crc32(File.binread(File.join(__dir__, "../tz/2026a/zones/America/New_York"))) } } } }],
  rows: []
}.freeze

# A table with a HOST-FUNCTION check dependency (v35 — extensibility.md §7.1.3): pins the per-check
# check_flags byte both clear (t_a_check, no host call) and set (t_a_check1, which calls the host
# function geo_hash (i64 -> i64), component "com.example/geo_hash" at semantic version 1), and the
# dependency list that follows it. EMPTY table — the fixture isolates the v35 catalog change. The
# cores build this with a registered `geo_hash` host function via
#   CREATE TABLE t (id i64 PRIMARY KEY, a i64 CHECK (a <> 0), CHECK (geo_hash(a) > 0))
HOSTFUNC_CHECK_TABLE = {
  name: "t",
  columns: [col("id", "i64", pk: true), col("a", "i64")],
  checks: [
    { name: "t_a_check", expr: "a <> 0" },
    { name: "t_a_check1", expr: "geo_hash ( a ) > 0",
      host_deps: [{ name: "geo_hash", arg_types: ["i64"], result: "i64",
                    component_id: "com.example/geo_hash", semantic_version: 1, origin: 0, roles: [""] }] }
  ],
  rows: []
}.freeze

# Host functions in a stored generated column and a domain check (v84 — ../design/builtin-registration.md
# §7 step 7a): pins the generated_flags byte with bit0 has_host_deps and the v31 dependency list after
# the generation text (column g), the byte clear on a generated column without a host call (h), and a
# domain check's check_flags bit1 with its list after the text. geo_hash is i64 -> i64 (a * 10),
# component "com.example/geo_hash" at semantic version 1. The cores build this with that function via
#   CREATE DOMAIN small AS i64 CONSTRAINT small_check CHECK (geo_hash(VALUE) < 100)
#   CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED,
#                   h i64 GENERATED ALWAYS AS (a + 1) STORED, b small)
#   INSERT INTO t (id, a, b) VALUES (1, 3, 4)
GEO_HASH_DEP = { name: "geo_hash", arg_types: ["i64"], result: "i64",
                 component_id: "com.example/geo_hash", semantic_version: 1, origin: 0, roles: [""] }.freeze
HOSTFUNC_GENERATED_TABLE = {
  types: [dtype("small", "i64", checks: [["small_check", "geo_hash ( value ) < 100", false, [GEO_HASH_DEP]]])],
  tables: [{ name: "t",
             columns: [col("id", "i64", pk: true), col("a", "i64"),
                       col("g", "i64", generated: "geo_hash ( a )").merge(generated_host_deps: [GEO_HASH_DEP]),
                       col("h", "i64", generated: "a + 1"), col("b", "small")],
             rows: [[1, 3, 30, 4, 4]] }]
}.freeze

# Generic host functions in an index (v85 — ../design/builtin-registration.md §7 step 7b): a dependency
# names a family, polymorphic or container slot, and a result rule, by its spelling (code 27 ‖ u16 len ‖
# spelling) beside a concrete slot's code-26 reference. The cores build this with
#   gen_hash(family:integer) -> same_as_input, gen_first(anyarray) -> anyelement,
#   gen_mix(family:integer, i64) -> i64, each component "com.example/gen" at semantic version 1:
#   CREATE TABLE t (id i64 PRIMARY KEY, a i32, xs i64[])
#   CREATE INDEX t_gen_idx ON t (gen_hash(a), gen_first(xs))
#   CREATE INDEX t_mix_idx ON t (gen_mix(a, id))
# t_gen_idx's list sorts by name (gen_first before gen_hash). Empty, isolating the catalog change.
def gen_dep(name, args, result)
  { name: name, arg_types: args, result: result, component_id: "com.example/gen", semantic_version: 1,
    origin: 0, roles: [""] }
end
HOSTFUNC_GENERIC_INDEX_TABLE = {
  name: "t",
  columns: [col("id", "i64", pk: true), col("a", "i32"), col("xs", "i64[]")],
  indexes: [
    { name: "t_gen_idx", cols: [{ expr: "gen_hash ( a )" }, { expr: "gen_first ( xs )" }],
      host_deps: [gen_dep("gen_first", [{ spelling: "anyarray" }], { spelling: "anyelement" }),
                  gen_dep("gen_hash", [{ spelling: "family:integer" }], { spelling: "same_as_input" })] },
    { name: "t_mix_idx", cols: [{ expr: "gen_mix ( a , id )" }],
      host_deps: [gen_dep("gen_mix", [{ spelling: "family:integer" }, "i64"], "i64")] }
  ],
  rows: []
}.freeze

HOSTFUNC_INDEX_TABLE = {
  name: "t",
  columns: [col("id", "i64", pk: true), col("a", "i64")],
  indexes: [
    { name: "t_geo_idx", cols: [{ expr: "geo_hash ( a )" }],
      host_deps: [{ name: "geo_hash", arg_types: ["i64"], result: "i64",
                    component_id: "com.example/geo_hash", semantic_version: 1, origin: 0, roles: [""] }] }
  ],
  rows: []
}.freeze

ARRAY_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("xs", "i32[]"), col("tags", "text[]")],
  rows: [[1, [10, 20, 30], %w[a b]],
         [2, [40, 50], []],
         [3, [1, nil, 3], nil],
         [4, { dims: [2, 2], lbounds: [1, 1], elements: [10, 20, 30, 40] },
          { dims: [2], lbounds: [2], elements: %w[x y] }]]
}.freeze

# A table with RANGE columns (v15 — spec/design/ranges.md): pins the catalog range-column entry
# (type_code 17 + the one-byte element descriptor, §3) and the compact value body (the flags byte +
# present bound bodies, §4). Two discrete range columns — an i32range (element code 2) and an
# i64range (element code 3) — over fixed-width bounds. The rows exercise every flags bit and the
# canonical-`[)` storage: row 1 a plain finite `[)`; row 2 an inclusive-upper literal that
# canonicalizes (`[1,5]` → `[1,6)`) and a NULL range (the lone 0x01 tag); row 3 the EMPTY range (lone
# 0x01 flags) and an infinite-lower range (LB_INF); row 4 a both-infinite range (LB_INF|UB_INF, no
# bound bodies) and an exclusive-lower literal that canonicalizes with an infinite upper (`(5,)` →
# `[6,)`, LB_INC|UB_INF); row 5 a NULL range and a singleton that canonicalizes (`[1,1]` → `[1,2)`).
# The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, r i32range, br i64range)
#   INSERT (1,'[1,5)','[10,20)'); (2,'[1,5]',NULL); (3,'empty','(,100)')
#   INSERT (4,'(,)','(5,)'); (5,NULL,'[1,1]')
RANGE_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("r", "i32range"), col("br", "i64range")],
  rows: [[1, { lower: 1, upper: 5, lower_inc: true, upper_inc: false },
          { lower: 10, upper: 20, lower_inc: true, upper_inc: false }],
         [2, { lower: 1, upper: 6, lower_inc: true, upper_inc: false }, nil],
         [3, :empty, { lower: nil, upper: 100, lower_inc: false, upper_inc: false }],
         [4, { lower: nil, upper: nil, lower_inc: false, upper_inc: false },
          { lower: 6, upper: nil, lower_inc: true, upper_inc: false }],
         [5, nil, { lower: 1, upper: 2, lower_inc: true, upper_inc: false }]]
}.freeze

# Expression defaults on array and range columns (v92, spec/design/constraints.md §2): flags bit3 and the
# expression's text after the element descriptor, before a text[] column's collation. The cores build
# this via
#   CREATE TABLE t (id i32 PRIMARY KEY, tags text[] NOT NULL DEFAULT '{}',
#                   xs i32[] DEFAULT ARRAY[1, 2], r i32range DEFAULT int4range(1, 5))
#   INSERT INTO t (id) VALUES (1); INSERT INTO t VALUES (2, '{a}', NULL, 'empty')
CONTAINER_DEFAULT_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("tags", "text[]", not_null: true, default_expr: "'{}'"),
            col("xs", "i32[]", default_expr: "array [ 1 , 2 ]"),
            col("r", "i32range", default_expr: "int4range ( 1 , 5 )")],
  rows: [[1, [], [1, 2], { lower: 1, upper: 5, lower_inc: true, upper_inc: false }],
         [2, %w[a], nil, :empty]]
}.freeze

# Varbytes bodies whose length prefix takes one, two and three bytes (v94): text and bytea array
# elements, a composite's text field, and constant text and json defaults, each with a value past the
# 65535 bytes a u16 length could carry. The long values are runs, so the file stays small. The cores
# build this via
#   CREATE TYPE c AS (n i32, s text)
#   CREATE TABLE t (id i32 PRIMARY KEY, tags text[], c c)
#   INSERT INTO t VALUES (1, ARRAY['', '<127 a>', NULL, '<128 b>', '<70000 x>'], ROW(1, '<70000 y>')),
#                        (2, ARRAY['z'], ROW(2, 'short'))
#   CREATE TABLE u (id i32 PRIMARY KEY, bins bytea[], d text DEFAULT '<70000 d>', j json DEFAULT '"<70000 j>"')
#   INSERT INTO u (id, bins) VALUES (1, ARRAY['\x00', '\x<300 01>', '\x<70000 02>'])
VARBYTES_LENGTH_TABLES = {
  types: [ctype("c", [field("n", "i32"), field("s", "text")])],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true), col("tags", "text[]"), col("c", "c")],
             rows: [[1, ["", "a" * 127, nil, "b" * 128, "x" * 70_000], [1, "y" * 70_000]],
                    [2, ["z"], [2, "short"]]] },
           { name: "u",
             columns: [col("id", "i32", pk: true), col("bins", "bytea[]"), col("d", "text", default: "d" * 70_000),
                       col("j", "json", default: "\"#{'j' * 70_000}\"")],
             rows: [[1, ["\x00".b, "\x01".b * 300, "\x02".b * 70_000], "d" * 70_000, "\"#{'j' * 70_000}\""]] }]
}.freeze

# A table with an i32range PRIMARY KEY (the range-PK slice — range is the first CONTAINER key,
# encoding.md §2.11). Pins the recursive range-bounds key in the key slot: the empty range (key
# 0x00), an unbounded-lower range, a fully-unbounded range, and finite-bound ranges — listed in
# ASCENDING range_total_cmp (= byte) order (the builder inserts in key order). The `r` value bodies
# travel through the range value codec too (type_code 17). PK is the range; `v` is an ordinary i32.
RANGE_PK_TABLE = {
  name: "t",
  columns: [col("k", "i32range", pk: true), col("v", "i32")],
  rows: [[:empty, 0],
         [{ lower: nil, upper: 5, lower_inc: false, upper_inc: false }, 1],   # (,5)
         [{ lower: nil, upper: nil, lower_inc: false, upper_inc: false }, 2], # (,)
         [{ lower: 1, upper: 5, lower_inc: true, upper_inc: false }, 3],      # [1,5)
         [{ lower: 2, upper: 4, lower_inc: true, upper_inc: false }, 4],      # [2,4)
         [{ lower: 2, upper: nil, lower_inc: true, upper_inc: false }, 5]]    # [2,)
}.freeze

# A table with an i32[] PRIMARY KEY (the array-PK slice — array is the SECOND container key and the
# first whose key length varies with the element count; encoding.md §2.14, array-elements-terminated).
# Pins the recursive array key in the key slot: the empty array (key 0x00 0x00), shorter-prefix
# arrays, a value with a NULL element (the 0x02 NULL marker, sorting after present elements), all in
# ASCENDING array_total_cmp (= byte) order (the builder inserts in key order). The `key` value bodies
# travel through the array value codec too (type_code 15). PK is the array; `v` is an ordinary i32.
# The cores build this via
#   CREATE TABLE k (key i32[] PRIMARY KEY, v i32)
#   INSERT ('{}',40); ('{1,2}',20); ('{1,2,3}',10); ('{1,NULL}',50); ('{2}',60)
ARRAY_PK_TABLE = {
  name: "k",
  columns: [col("key", "i32[]", pk: true), col("v", "i32")],
  rows: [[[], 40],          # {} (empty array sorts first)
         [[1, 2], 20],      # {1,2}
         [[1, 2, 3], 10],   # {1,2,3} (shorter-prefix before)
         [[1, nil], 50],    # {1,NULL} (NULL element sorts after every present element)
         [[2], 60]]         # {2} (a larger first element sorts last)
}.freeze

# A table with a json column (v19 — spec/design/json.md §4): pins the catalog json-column entry
# (type_code 18, a plain scalar — no extra descriptor) and the VERBATIM text body, length-prefixed
# exactly like text. The stored bytes are the input text exactly (whitespace + key order preserved).
# The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, j json)
#   INSERT (1, '{"a": 1}'); (2, '[1, 2, 3]'); (3, NULL)
JSON_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("j", "json")],
  rows: [[1, '{"a": 1}'],
         [2, "[1, 2, 3]"],
         [3, nil]]
}.freeze

# A table with jsonpath values (v75 — ../design/jsonpath.md §1): a jsonpath column, a jsonpath[] column and a
# composite field of jsonpath, each value the path's canonical text stored exactly as a json value (the
# type directory names jsonpath once for all three uses). The stored text is the compiler's canonical
# rendering, not the input: '$.a' is stored as $."a", 'lax $.a.b[1 to last]' as $."a"."b"[1 to last]
# (lax omitted), '$ ? (@ > 1)' as $?(@ > 1). Row 2 has a NULL path, an empty array and a NULL composite;
# row 3 a NULL array element and a NULL field. The cores build this via
#   CREATE TYPE pathrow AS (label text, path jsonpath)
#   CREATE TABLE t (id i32 PRIMARY KEY, p jsonpath, ps jsonpath[], r pathrow)
#   INSERT (1, '$.a', '{"$.b","strict $.c[*]"}', ROW('x', '$ ? (@ > 1)'));
#          (2, NULL, '{}', NULL); (3, 'lax $.a.b[1 to last]', '{"$.x",NULL}', ROW('y', NULL))
JSONPATH_TABLE = {
  types: [ctype("pathrow", [field("label", "text"), field("path", "jsonpath")])],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true), col("p", "jsonpath"), col("ps", "jsonpath[]"),
                       col("r", "pathrow")],
             rows: [[1, '$."a"', ['$."b"', 'strict $."c"[*]'], ["x", "$?(@ > 1)"]],
                    [2, nil, [], nil],
                    [3, '$."a"."b"[1 to last]', ['$."x"', nil], ["y", nil]]] }]
}.freeze

# A table with a jsonb column (v19 — spec/design/json.md §2): pins the catalog jsonb-column entry
# (type_code 19, a plain scalar — no extra descriptor) and the self-delimiting tagged-node value
# body. The rows exercise every node tag: row 1 an OBJECT (canonical key order a,b) with a NUMBER and
# a nested ARRAY of a boolean TRUE + JSON NULL; row 2 a bare STRING; row 3 a bare NUMBER; row 4 a SQL
# NULL (the lone 0x01 tag, distinct from a JSON null node). The fixture jsonb value is the
# pre-canonicalized tagged node tree. The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, j jsonb)
#   INSERT (1, '{"a": 1, "b": [true, null]}'); (2, '"hello"'); (3, '42'); (4, NULL)
JSONB_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("j", "jsonb")],
  rows: [[1, [:obj, [["a", [:num, "1"]], ["b", [:arr, [[:bool, true], [:null]]]]]]],
         [2, [:str, "hello"]],
         [3, [:num, "42"]],
         [4, nil]]
}.freeze

# The common term spans multiple gap runs. Small pages force several leaf splits.
GIN_GAP_TABLE = {
  name: "t",
  columns: [col("id", "i64", pk: true), col("tags", "i64[]")],
  indexes: [{ name: "i_tags_gin", cols: [1], kind: "gin" }],
  rows: (1..128).map { |g| [g, [0, g % 32]] }
}.freeze

# A table with a GIN inverted index (v13 — spec/design/gin.md): pins the per-index index_kind byte
# (0 = ordered B-tree, 1 = GIN) and a GIN index tree (entries are encode(element)‖storage-key, empty
# payload — §4). `i_nums_gin` is a USING gin index over an i32[] column; `i_n` is an ordinary
# ordered index over a scalar column in the same catalog (kind 0 beside kind 1 — a btree index
# cannot sit on the array column). Rows exercise term DEDUP (row 2's duplicate 20 → one entry), an
# EMPTY array and a NULL whole-value array (rows 3/4 → no GIN entries), and a NULL element (row 5 →
# the null is dropped, terms {10,50}). The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, nums i32[], n i32)
#   INSERT (1,'{10,20,30}',1); (2,'{20,20,40}',2); (3,'{}',3); (4,NULL,4); (5,'{10,NULL,50}',5)
#   CREATE INDEX i_n ON t (n);  CREATE INDEX i_nums_gin ON t USING gin (nums)
GIN_ARRAY_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("nums", "i32[]"), col("n", "i32")],
  indexes: [
    { name: "i_n", cols: [2] },
    { name: "i_nums_gin", cols: [1], kind: "gin" }
  ],
  rows: [[1, [10, 20, 30], 1],
         [2, [20, 20, 40], 2],
         [3, [], 3],
         [4, nil, 4],
         [5, [10, nil, 50], 5]]
}.freeze

# A GIN index over a uuid[] column (the non-integer GIN element-type golden, spec/design/gin.md §3/§4):
# each GIN term is the element's 16-byte uuid-raw16 key encoding, so the index entries are
# encode_uuid(term) ‖ storage_key (empty payload) — pinning that a uuid-element GIN serializes
# byte-identically across cores. The shape mirrors GIN_ARRAY_TABLE (an i_n ordered index beside the
# GIN; term dedup in row 2's duplicate bb; an empty + a NULL whole-value array in rows 3/4; a NULL
# element in row 5), with uuid terms in place of integers. No format_version bump (uuid is a
# fixed-width key encoding already on disk).
GIN_UUID_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("tags", "uuid[]"), col("n", "i32")],
  indexes: [
    { name: "i_n", cols: [2] },
    { name: "i_tags_gin", cols: [1], kind: "gin" }
  ],
  rows: [[1, ["00000000-0000-0000-0000-0000000000aa", "00000000-0000-0000-0000-0000000000bb", "00000000-0000-0000-0000-0000000000cc"], 1],
         [2, ["00000000-0000-0000-0000-0000000000bb", "00000000-0000-0000-0000-0000000000bb", "00000000-0000-0000-0000-0000000000dd"], 2],
         [3, [], 3],
         [4, nil, 4],
         [5, ["00000000-0000-0000-0000-0000000000aa", nil, "00000000-0000-0000-0000-0000000000ee"], 5]]
}.freeze

# A table with a GiST index over an i32range column (v20 — spec/design/gist.md GX1). Pins the
# per-index index_kind = 2 byte AND a persisted R-tree (page types 5 = GiST leaf, 6 = GiST interior):
# 6 bounded canonical [) ranges + one empty range, then 90 more: 97 leaf entries, about ten to a page, so
# the bulk build packs several leaves under two levels of interiors — exercising BOTH page types, the leaf
# entry layout (bound_len ‖ encode_range_body ‖ skey_len ‖ skey), the interior entry layout (union bound
# ‖ child_page), the greedy packing of each level, and post-order page allocation. Row 8's NULL range is
# NOT indexed (no leaf entry). The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, r i32range)
#   INSERT (1,'[1,5)'); (2,'[10,20)'); (3,'[3,8)'); (4,'[100,200)'); (5,'[50,60)'); (6,'[15,25)');
#          (7,'empty'); (8,NULL)
#   INSERT INTO t SELECT g::i32, i32range(g::i32 * 10, g::i32 * 10 + 5) FROM generate_series(101, 190) g
#   CREATE INDEX t_r_gist ON t USING gist (r)
def rng(lo, hi) = { lower: lo, upper: hi, lower_inc: true, upper_inc: false }
GIST_RANGE_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("r", "i32range")],
  indexes: [{ name: "t_r_gist", cols: [1], kind: "gist" }],
  rows: [[1, rng(1, 5)], [2, rng(10, 20)], [3, rng(3, 8)], [4, rng(100, 200)],
         [5, rng(50, 60)], [6, rng(15, 25)], [7, :empty], [8, nil]] +
        (101..190).map { |g| [g, rng(g * 10, g * 10 + 5)] }
}.freeze

# A GiST index over a SCALAR i32 column — the scalar `=` opclass (v20 — spec/design/gist.md GX2).
# Pins the index_kind = 2 byte AND a persisted R-tree whose bounds are `[min,max]` over the
# order-preserving KEY encoding (NOT a range body — distinguished from GIST_RANGE_TABLE only by the
# indexed column's catalog type). 98 rows with duplicate room numbers take several levels, exercising
# both page types + the scalar bound codec, and sibling nodes with equal bounds. Row
# 9's NULL room is not indexed. The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, room i32)
#   INSERT INTO t VALUES (1,10),(2,20),(3,10),(4,30),(5,20),(6,40),(7,10),(8,50),(9,NULL)
#   INSERT INTO t SELECT g::i32, (g % 5)::i32 * 10 FROM generate_series(101, 190) g
#   CREATE INDEX t_room_gist ON t USING gist (room)
GIST_SCALAR_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("room", "i32")],
  indexes: [{ name: "t_room_gist", cols: [1], kind: "gist" }],
  rows: [[1, 10], [2, 20], [3, 10], [4, 30], [5, 20], [6, 40], [7, 10], [8, 50], [9, nil]] +
        (101..190).map { |g| [g, g % 5 * 10] }
}.freeze

# Functional GiST (v90, gist.md §5.3). Only the two expressions carry result types.
# The predicate follows both descriptors, excludes an invalid range and leaves enough
# entries for a split. The three bounds use two different encodings on every page.
GIST_EXPRESSION_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("lo", "i32"), col("hi", "i32")],
  indexes: [{ name: "t_g", kind: "gist", predicate: "id > 1",
              cols: [{ expr: "hi - lo", type: "i32" }, 0, { expr: "i32range ( lo , hi )", type: "i32range" }] }],
  rows: [[1, 9, 1], [2, 10, 17], [3, 3, 5], [4, 1, 8], [5, 6, 8], [6, 11, 14]]
}.freeze

# The only use of inet is in the index. Supply its leaf values without having to
# parse the key, just as where: supplies a fixture's partial predicate.
UNPARSABLE_GIST_EXPRESSION = {
  name: "t", columns: [col("id", "i32", pk: true), col("addr", "text")],
  indexes: [{ name: "addr_g", kind: "gist",
              cols: [{ expr: "addr is future syntax", type: "bytea", host: HOST_TYPES.fetch("inet") }],
              expression_value: ->(row) { inet_body(row[1]) } }],
  rows: [[1, "10.0.0.1"], [2, "192.0.2.1"]]
}.freeze

# An EXCLUDE constraint (v21 — spec/design/gist.md §7/§8, GX3): pins the per-table exclusion catalog
# list (name + backing GiST index name + the (column, operator) element vector) AND a MULTI-COLUMN
# GiST index whose leaf bound is a scalar `[min,max]` room component concatenated with a range during
# component. The backing index `booking_room_during_excl` (cols [1, 2], kind gist) enforces
# `EXCLUDE USING gist (room WITH =, during WITH &&)`. The first INSERT fills the empty index with a bulk
# build and the second edits it row by row (gist_bulk_rows), through several levels of splits,
# exercising both page types with a two-component bound. Row 8's NULL room is exempt (not indexed). The cores build this via
#   CREATE TABLE booking (id i32 PRIMARY KEY, room i32, during i32range,
#     EXCLUDE USING gist (room WITH =, during WITH &&))
#   INSERT INTO booking VALUES (1,101,'[10,20)'),(2,101,'[20,30)'),(3,102,'[10,20)'),
#     (4,102,'[30,40)'),(5,103,'[10,20)'),(6,104,'[50,60)'),(7,105,'[1,5)'),(8,NULL,'[10,20)')
#   INSERT INTO booking SELECT g::i32, 100 + (g * 7 % 4)::i32, i32range((g * 37 % 90)::i32 * 10 + 100,
#     (g * 37 % 90)::i32 * 10 + 105) FROM generate_series(101, 190) g
GIST_EXCLUDE_TABLE = {
  gist_bulk_rows: 7,
  name: "booking",
  columns: [col("id", "i32", pk: true), col("room", "i32"), col("during", "i32range")],
  indexes: [{ name: "booking_room_during_excl", cols: [1, 2], kind: "gist" }],
  exclusions: [{ name: "booking_room_during_excl", index: "booking_room_during_excl",
                 elements: [[1, "="], [2, "&&"]] }],
  rows: [[1, 101, rng(10, 20)], [2, 101, rng(20, 30)], [3, 102, rng(10, 20)],
         [4, 102, rng(30, 40)], [5, 103, rng(10, 20)], [6, 104, rng(50, 60)],
         [7, 105, rng(1, 5)], [8, nil, rng(10, 20)]] +
        (101..190).map { |g| [g, 100 + (g * 7 % 4), rng((g * 37 % 90 * 10) + 100, (g * 37 % 90 * 10) + 105)] }
}.freeze

# The v45 exclusion follow-ons (spec/design/gist.md §7.1/§7.2): an `EXCLUDE USING btree (a WITH =,
# c WITH =)` whose backing index `t_a_c_excl` is an ORDERED, NON-unique two-column B-tree (index_kind
# 0, index_flags 0 — every row has an entry, NULL slots included) beside a partial `EXCLUDE USING gist
# (span WITH &&) WHERE (b > 0)` whose backing GiST index `t_span_excl` carries the v27 predicate bit +
# text and holds only the rows with b > 0 (rows 1 and 4). The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, a i32, c text, span i32range, b i32,
#     EXCLUDE USING btree (a WITH =, c WITH =), EXCLUDE USING gist (span WITH &&) WHERE (b > 0))
#   INSERT INTO t VALUES (1, 1, 'x', '[1,5)', 1), (2, 1, 'y', '[1,5)', 0), (3, 2, 'x', '[3,8)', NULL),
#     (4, NULL, 'x', '[10,20)', 2), (5, 1, NULL, '[2,4)', -1)
EXCLUDE_FOLLOWON_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("a", "i32"), col("c", "text"), col("span", "i32range"),
            col("b", "i32")],
  indexes: [{ name: "t_a_c_excl", cols: [1, 2] },
            { name: "t_span_excl", cols: [3], kind: "gist", predicate: "b > 0",
              where: ->(row) { !row[4].nil? && row[4] > 0 } }],
  exclusions: [{ name: "t_a_c_excl", index: "t_a_c_excl", elements: [[1, "="], [2, "="]] },
               { name: "t_span_excl", index: "t_span_excl", elements: [[3, "&&"]] }],
  rows: [[1, 1, "x", rng(1, 5), 1], [2, 1, "y", rng(1, 5), 0], [3, 2, "x", rng(3, 8), nil],
         [4, nil, "x", rng(10, 20), 2], [5, 1, nil, rng(2, 4), -1]]
}.freeze

# The v65 GiST follow-ons (spec/design/gist.md §5.1): a standalone partial GiST index `t_span_live`
# over a range column (the v27 predicate bit + text on a GiST index that backs no exclusion) holding
# only the rows whose `live` is TRUE (rows 1 and 3), beside a plain scalar GiST index `t_room_gist`.
# The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, room i32, span i32range, live boolean)
#   INSERT INTO t VALUES (1, 7, '[1,5)', true), (2, 7, '[3,8)', false), (3, NULL, '[10,20)', true),
#     (4, 9, NULL, true), (5, 9, '[2,4)', NULL)
#   CREATE INDEX t_room_gist ON t USING gist (room)
#   CREATE INDEX t_span_live ON t USING gist (span) WHERE live
GIST_FOLLOWON_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("room", "i32"), col("span", "i32range"), col("live", "boolean")],
  indexes: [{ name: "t_room_gist", cols: [1], kind: "gist" },
            { name: "t_span_live", cols: [2], kind: "gist", predicate: "live",
              where: ->(row) { row[3] == true } }],
  rows: [[1, 7, rng(1, 5), true], [2, 7, rng(3, 8), false], [3, nil, rng(10, 20), true],
         [4, 9, nil, true], [5, 9, rng(2, 4), nil]]
}.freeze

# GIN indexes over f64[] and f32[] columns (the float GIN element golden, spec/design/gin.md §2/§4):
# each GIN term is the element's canonicalizing float-order-preserving key (encoding.md §2.8), so
# -0 and +0 share a term (row 1's tags), every NaN is ONE term (row 2's two NaNs; row 2's r), and
# the 8-byte (f64) / 4-byte (f32) terms self-delimit before the storage key. The stored VALUES keep
# -0's sign bit (row 1) — only the index terms canonicalize. Rows 3/4 hold an empty and a NULL
# whole-value array (no entries) and row 5 NULL elements + a duplicate. In-contract literals only.
GIN_FLOAT_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("tags", "f64[]"), col("r", "f32[]"), col("n", "i32")],
  indexes: [
    { name: "i_n", cols: [3] },
    { name: "i_r_gin", cols: [2], kind: "gin" },
    { name: "i_tags_gin", cols: [1], kind: "gin" }
  ],
  rows: [[1, [1.5, -0.0, 0.0], [-0.0, 0.5], 1],
         [2, [Float::NAN, Float::INFINITY, Float::NAN], [Float::NAN], 2],
         [3, [], nil, 3],
         [4, nil, [], 4],
         [5, [-Float::INFINITY, nil, -2.5], [100.25, nil, 100.25], 5]]
}.freeze

# A GIN index over a text[] column (the text GIN element golden, spec/design/gin.md §4.2): each term
# is the element's C text key (text-terminated-escape over its UTF-8). Row 1 holds a duplicate (one
# entry); row 2 the empty string, a two-byte character, and a NULL element (no term); rows 3/4 an
# empty and a NULL whole-value array (no entries); row 5 an element with a space beside row 1's
# "red" (one term in two rows). The over-128-byte cut cannot fit this page's record limit; the
# query/gin_text_elements.test costs pin it cross-core. The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, tags text[], n i32)
#   INSERT (1, '{red,blue,red}', 1), (2, '{"",é,NULL}', 2), (3, '{}', 3), (4, NULL, 4),
#          (5, '{"a b",red}', 5)
#   CREATE INDEX i_n ON t (n);  CREATE INDEX i_tags_gin ON t USING gin (tags)
GIN_TEXT_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("tags", "text[]"), col("n", "i32")],
  indexes: [
    { name: "i_n", cols: [2] },
    { name: "i_tags_gin", cols: [1], kind: "gin" }
  ],
  rows: [[1, %w[red blue red], 1],
         [2, ["", "é", nil], 2],
         [3, [], 3],
         [4, nil, 4],
         [5, ["a b", "red"], 5]]
}.freeze

# GIN indexes over a decimal[] and a bytea[] column (the decimal / bytea GIN element golden,
# spec/design/gin.md §4.3): a decimal term is the element's value-based decimal-order-preserving key,
# a bytea term its bytea-terminated-escape key. Row 1 holds 1.5 and 1.50 (ONE entry; the stored values
# keep their scales) and a duplicate bytea (one entry); row 2 a negative, a zero at scale 2, an embedded
# 0x00 byte, the empty bytea, and NULL elements (no term); rows 3/4 empty and NULL whole-value arrays
# (no entries); row 5 shares row 1's 1.5 and has a bytea of two zero bytes. The over-128-byte cut cannot
# fit this page's record limit; the query/gin_decimal_elements.test and query/gin_bytea_elements.test
# costs pin it cross-core. The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, d decimal[], b bytea[], n i32)
#   INSERT (1, '{1.5,2,1.50}', ARRAY['\x61'::bytea, '\x61'::bytea], 1),
#          (2, '{-7,0.00,NULL}', ARRAY['\x00ff'::bytea, '\x'::bytea, NULL], 2),
#          (3, '{}', '{}', 3), (4, NULL, NULL, 4), (5, '{100,1.5}', ARRAY['\x0000'::bytea], 5)
#   CREATE INDEX i_n ON t (n);  CREATE INDEX i_d_gin ON t USING gin (d)
#   CREATE INDEX i_b_gin ON t USING gin (b)
GIN_DECIMAL_BYTEA_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("d", "decimal[]"), col("b", "bytea[]"), col("n", "i32")],
  indexes: [
    { name: "i_b_gin", cols: [2], kind: "gin" },
    { name: "i_d_gin", cols: [1], kind: "gin" },
    { name: "i_n", cols: [3] }
  ],
  rows: [[1, %w[1.5 2 1.50], ["a", "a"], 1],
         [2, ["-7", "0.00", nil], ["\x00\xff".b, "".b, nil], 2],
         [3, [], [], 3],
         [4, nil, nil, 4],
         [5, %w[100 1.5], ["\x00\x00".b], 5]]
}.freeze

# A GIN index over a jsonb column (the jsonb_ops golden, spec/design/gin.md §2.1/§4.1): row 1 holds
# keys at two levels, an array string element (a KEY term) beside a member string value (a STRING
# term), a boolean and a JSON null; row 2 a top-level array whose 1.5 and 1.50 are ONE number term
# and whose "x" duplicates row 1's key term "x" (one entry per row); row 3 a top-level string (a KEY
# term); rows 4/5 `{}` and a SQL NULL (no entries); row 6 a negative number. The truncated-term form
# (over 128 bytes) cannot fit this 256-byte page's record limit; spec/encoding/gin_jsonb_terms.toml
# pins it. The cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, doc jsonb, n i32)
#   CREATE INDEX i_n ON t (n);  CREATE INDEX i_doc_gin ON t USING gin (doc)
#   INSERT (1, '{"a": 1, "b": [true, null, "x"], "c": {"d": "e"}}', 1),
#          (2, '["x", 1.5, 1.50, false, {"a": 2}]', 2), (3, '"x"', 3), (4, '{}', 4), (5, NULL, 5),
#          (6, '-0.001', 6)
# A MULTI-column GIN index (v47, the gin_multi golden, spec/design/gin.md §4.4) over an i32[] and a
# jsonb column: every entry is column_tag ‖ term ‖ storage key, tag 0 for `nums`, 1 for `doc`, so all
# `nums` entries sort before all `doc` entries and the two columns' posting lists never mix. Row 2's
# duplicate element is one entry; a NULL or empty value contributes no entry for its column only. The
# cores build this via
#   CREATE TABLE t (id i32 PRIMARY KEY, nums i32[], doc jsonb)
#   INSERT (1, '{1,2}', '{"a": 1}'), (2, '{2,2}', NULL), (3, NULL, '["x"]'), (4, '{}', '{}')
#   CREATE INDEX i_multi_gin ON t USING gin (nums, doc)
GIN_MULTI_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("nums", "i32[]"), col("doc", "jsonb")],
  indexes: [
    { name: "i_multi_gin", cols: [1, 2], kind: "gin" }
  ],
  rows: [[1, [1, 2], [:obj, [["a", [:num, "1"]]]]],
         [2, [2, 2], nil],
         [3, nil, [:arr, [[:str, "x"]]]],
         [4, [], [:obj, []]]]
}.freeze

GIN_JSONB_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("doc", "jsonb"), col("n", "i32")],
  indexes: [
    { name: "i_doc_gin", cols: [1], kind: "gin" },
    { name: "i_n", cols: [2] }
  ],
  rows: [[1, [:obj, [["a", [:num, "1"]], ["b", [:arr, [[:bool, true], [:null], [:str, "x"]]]],
                     ["c", [:obj, [["d", [:str, "e"]]]]]]], 1],
         [2, [:arr, [[:str, "x"], [:num, "1.5"], [:num, "1.50"], [:bool, false],
                     [:obj, [["a", [:num, "2"]]]]]], 2],
         [3, [:str, "x"], 3],
         [4, [:obj, []], 4],
         [5, nil, 5],
         [6, [:num, "-0.001"], 6]]
}.freeze

# A GIN index over an interval[] column (the interval GIN element golden, spec/design/gin.md §2/§4):
# each GIN term is the element's 16-byte interval-span-i128 key (encoding.md §2.10), so the
# span-equal `1 mon` / `30 days` / `720:00:00` of row 1 are ONE term and row 2's duplicate `-1 day`
# one more, while the stored VALUES keep each interval's own [months, days, micros] fields. Rows 3/4
# hold an empty and a NULL whole-value array (no entries) and row 5 a NULL element. Each element is
# the [months, days, micros] triple.
GIN_INTERVAL_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("v", "interval[]"), col("n", "i32")],
  indexes: [
    { name: "i_n", cols: [2] },
    { name: "i_v_gin", cols: [1], kind: "gin" }
  ],
  rows: [[1, [[1, 0, 0], [0, 30, 0], [0, 0, 2_592_000_000_000]], 1],
         [2, [[0, -1, 0], [0, 0, 1_000_000], [0, -1, 0]], 2],
         [3, [], 3],
         [4, nil, 4],
         [5, [[1200, 0, 0], nil, [-1, 0, 0]], 5]]
}.freeze

# A composite type used as an ARRAY ELEMENT type (v10 — array-of-composite, spec/design/array.md §12
# AC1): pins the catalog array-column entry with a COMPOSITE element descriptor (type_code 15, then
# the element descriptor element_type_code 14 + name "addr", §3) AND the recursive value body — an
# array body (ndim/flags/dims) whose element bodies are composite bodies (null-bitmap + present
# fields, §4). No format_version bump (still 10); the composite-type entry is identical to
# composite_type_table's. Row 1: two full composite elements. Row 2: one element with a NULL `zip`
# FIELD (the composite null-bitmap branch, inside an array element). Row 3: a present composite
# element AND a NULL ELEMENT (the array HAS_NULLS bitmap). Row 4: the empty array (ndim 0). Row 5: a
# whole-value NULL array (the lone 0x01 tag). The cores build this via
#   CREATE TYPE addr AS (street text NOT NULL, zip i32)
#   CREATE TABLE t (id i32 PRIMARY KEY, items addr[])
#   INSERT (1, '{"(Main,90210)","(Side,5)"}'); (2, '{"(Oak,)"}'); (3, '{"(A,1)",NULL}'); (4, '{}'); (5, NULL)
ARRAY_COMPOSITE_TABLE = {
  types: [ctype("addr", [field("street", "text", not_null: true), field("zip", "i32")])],
  tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("items", "addr[]")],
             rows: [[1, [["Main", 90210], ["Side", 5]]],
                    [2, [["Oak", nil]]],
                    [3, [["A", 1], nil]],
                    [4, []],
                    [5, nil]] }]
}.freeze

# A composite type with an ARRAY-typed field (v10 — spec/design/array.md §12, the mirror of
# array-of-composite AC1): pins the catalog composite-type entry with a code-15 array field
# (field_type_code 15 + the inline element descriptor element_type_code 2 = i32, format.md
# *Composite-type entry*) AND the recursive value body — a composite body (null-bitmap + present
# fields, §4) whose `pts` field is an array body (ndim/flags/dims + element bodies). No
# format_version bump (still 10). Row 1: both fields present (a text name + a 3-element i32[]).
# Row 2: an EMPTY array field {} (ndim 0). Row 3: a NULL array field (the composite null-bitmap
# marks field 1 NULL — distinct from an empty array). The cores build this via
#   CREATE TYPE poly AS (name text, pts i32[])
#   CREATE TABLE t (id i32 PRIMARY KEY, p poly)
#   INSERT (1, ROW('a', '{10,20,30}')); (2, ROW('b', '{}')); (3, ROW('c', NULL))
COMPOSITE_ARRAY_FIELD_TABLE = {
  types: [ctype("poly", [field("name", "text"), field("pts", "i32[]")])],
  tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("p", "poly")],
             rows: [[1, ["a", [10, 20, 30]]],
                    [2, ["b", []]],
                    [3, ["c", nil]]] }]
}.freeze

# A composite type with RANGE-typed fields (v41 — spec/design/composite.md §3): pins the catalog
# composite-type entry with code-17 range fields (field_type_code 17 + the one-byte range element
# descriptor — element_type_code 2 = i32 for `span`, 6 = decimal for `amt`, format.md *Composite-type
# entry*) AND the recursive value body — a composite body (null-bitmap + present fields, §4) whose
# range fields are range bodies (flags byte + present bound bodies). Row 1: every field present (a
# discrete [) range + a continuous [] numrange). Row 2: the EMPTY range (the lone 0x01 flags byte)
# and a NULL numrange field (the composite null-bitmap marks field 2). Row 3: a NULL i32range field
# and an unbounded-lower numrange (LB_INF, no lower body). The cores build this via
#   CREATE TYPE booking AS (room text, span i32range, amt numrange)
#   CREATE TABLE t (id i32 PRIMARY KEY, b booking)
#   INSERT (1, ROW('a', '[1,5)', '[1.5,2.25]')); (2, ROW('b', 'empty', NULL)); (3, ROW('c', NULL, '(,10)'))
COMPOSITE_RANGE_FIELD_TABLE = {
  types: [ctype("booking", [field("room", "text"), field("span", "i32range"), field("amt", "numrange")])],
  tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("b", "booking")],
             rows: [[1, ["a", { lower: 1, upper: 5, lower_inc: true, upper_inc: false },
                         { lower: "1.5", upper: "2.25", lower_inc: true, upper_inc: true }]],
                    [2, ["b", :empty, nil]],
                    [3, ["c", nil, { lower: nil, upper: "10", lower_inc: false, upper_inc: false }]]] }]
}.freeze

# FOREIGN KEY constraints (v11 — spec/design/constraints.md §6): pins the catalog foreign-key list
# (fk_count + per FK: name, local ordinals, ref table, ref ordinals, actions byte). Two tables —
# parent `p` (a PK + two UNIQUE constraints, the FK targets) and child `c` carrying four FKs that
# cover every shape: `c_code_fk` (named, references the UNIQUE column code), `c_mgr_fkey` (a
# self-reference to c's own PK), `c_pid_fkey` (auto-named, references the PK), and `c_x_y_fkey`
# (auto-named, COMPOSITE — references the two-column UNIQUE (a,b), MATCH FULL). Together their actions
# bytes pin every v30 action code and the v40 match_full bit. FKs are emitted in ascending lowercased-name order; an FK owns no B-tree.
# The cores build this via
#   CREATE TABLE p (pid i32 PRIMARY KEY, code i32 UNIQUE, a i32, b i32, UNIQUE (a, b))
#   INSERT INTO p VALUES (1, 100, 10, 20), (2, 200, 30, 40)
#   CREATE TABLE c (id i32 PRIMARY KEY, pid i32, pcode i32, x i32, y i32, mgr i32,
#     FOREIGN KEY (pid) REFERENCES p (pid) ON DELETE RESTRICT,
#     CONSTRAINT c_code_fk FOREIGN KEY (pcode) REFERENCES p (code) ON DELETE SET NULL,
#     FOREIGN KEY (x, y) REFERENCES p (a, b) MATCH FULL ON DELETE CASCADE ON UPDATE SET DEFAULT,
#     FOREIGN KEY (mgr) REFERENCES c (id))
#   INSERT INTO c VALUES (10, 1, 100, 10, 20, NULL), (11, 2, 200, 30, 40, 10)
FK_TABLE = {
  tables: [
    { name: "p",
      columns: [col("pid", "i32", pk: true), col("code", "i32"),
                col("a", "i32"), col("b", "i32")],
      indexes: [
        { name: "p_a_b_key", cols: [2, 3], unique: true, constraint: true },
        { name: "p_code_key", cols: [1], unique: true, constraint: true }
      ],
      rows: [[1, 100, 10, 20], [2, 200, 30, 40]] },
    { name: "c",
      columns: [col("id", "i32", pk: true), col("pid", "i32"), col("pcode", "i32"),
                col("x", "i32"), col("y", "i32"), col("mgr", "i32")],
      fks: [
        { name: "c_code_fk", local: [2], ref_table: "p", ref: [1], actions: 3 },
        { name: "c_mgr_fkey", local: [5], ref_table: "c", ref: [0] },
        { name: "c_pid_fkey", local: [1], ref_table: "p", ref: [0], actions: 1 },
        { name: "c_x_y_fkey", local: [3, 4], ref_table: "p", ref: [2, 3], actions: 98 }
      ],
      rows: [[10, 1, 100, 10, 20, nil], [11, 2, 200, 30, 40, 10]] }
  ]
}.freeze

# SEQUENCES (v12 — spec/design/sequences.md §3): pins the sequence catalog entry (entry_kind 2 +
# name + six i64 fields + the flags byte) AND the emission order — sequence entries (kind 2) before
# table entries (kind 0). Two sequences: `s1` is an ASCENDING default sequence advanced three times
# (is_called true, last_value 3, default MAXVALUE i64::MAX — pins a large positive i64) and `s2` is a
# DESCENDING fresh one (is_called false, NEGATIVE increment/min/max/start — pins negative two's-
# complement i64 — plus a non-default CACHE 5 and CYCLE, so both flag bits and the cache field are
# exercised). A one-row table `t` follows, proving sequences and tables coexist in catalog order. The
# cores build this via
#   CREATE SEQUENCE s1; SELECT nextval('s1') [×3];
#   CREATE SEQUENCE s2 INCREMENT BY -2 MINVALUE -100 MAXVALUE -1 CACHE 5 CYCLE;
#   CREATE TABLE t (id i32 PRIMARY KEY, v i32); INSERT INTO t VALUES (1, 10)
SEQUENCE_TABLE = {
  sequences: [
    seq("s1", increment: 1, min_value: 1, max_value: 9_223_372_036_854_775_807, start: 1,
        cache: 1, cycle: false, last_value: 3, is_called: true),
    seq("s2", increment: -2, min_value: -100, max_value: -1, start: -1,
        cache: 5, cycle: true, last_value: -1, is_called: false)
  ],
  tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("v", "i32")],
             rows: [[1, 10]] }]
}.freeze

# SERIAL (v14 — spec/design/sequences.md §12): pins the OWNED-sequence link (the has_owner flag bit
# + the owner table-name/column-ordinal tail). The `serial` column `id` desugars to an i32 column
# that is NOT NULL (via the PK) with an EXPRESSION DEFAULT `nextval ( 't_id_seq' )` (flags bit3), and
# an OWNED sequence `t_id_seq` (owned_by ["t", 0]) created alongside. One INSERT advances the sequence
# once (is_called true, last_value 1). The cores build this via
#   CREATE TABLE t (id serial PRIMARY KEY, v text); INSERT INTO t (v) VALUES ('hello')
SERIAL_TABLE = {
  sequences: [
    # serial → AS integer (S5, §14): max_value is the i32 ceiling 2_147_483_647, not 2^63-1.
    seq("t_id_seq", increment: 1, min_value: 1, max_value: 2_147_483_647, start: 1,
        cache: 1, cycle: false, last_value: 1, is_called: true, owned_by: ["t", 0])
  ],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true, default_expr: "nextval ( 't_id_seq' )"),
                       col("v", "text")],
             rows: [[1, "hello"]] }]
}.freeze

# IDENTITY (v15 — spec/design/sequences.md §13): pins the two new column flag bits (bit4 is_identity,
# bit5 identity_always) for both identity kinds, atop the same serial-shaped OWNED-sequence bytes. The
# ALWAYS column `id` (flags bit1+bit3+bit4+bit5) and the BY DEFAULT column `n` (flags bit1+bit3+bit4)
# each get an owned AS-integer sequence (`t_id_seq` owned by col 0, `t_n_seq` owned by col 1) and an
# EXPRESSION DEFAULT `nextval ( '<seq>' )`. One INSERT advances both sequences once. The cores build
# this via
#   CREATE TABLE t (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
#                   n int GENERATED BY DEFAULT AS IDENTITY, v text);
#   INSERT INTO t (v) VALUES ('hi')
IDENTITY_TABLE = {
  sequences: [
    # int GENERATED … AS IDENTITY → AS integer (S5, §14): max_value is the i32 ceiling 2_147_483_647.
    seq("t_id_seq", increment: 1, min_value: 1, max_value: 2_147_483_647, start: 1,
        cache: 1, cycle: false, last_value: 1, is_called: true, owned_by: ["t", 0]),
    seq("t_n_seq", increment: 1, min_value: 1, max_value: 2_147_483_647, start: 1,
        cache: 1, cycle: false, last_value: 1, is_called: true, owned_by: ["t", 1])
  ],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true, default_expr: "nextval ( 't_id_seq' )",
                           identity: :always),
                       col("n", "i32", not_null: true, default_expr: "nextval ( 't_n_seq' )",
                           identity: :by_default),
                       col("v", "text")],
             rows: [[1, 1, "hi"]] }]
}.freeze

# VIEWS (v38 — spec/design/views.md §3, format.md *View entry*): pins the entry_kind 5 view entry and
# its emission LAST (after the table and statistics entries), in view-name byte order. A table t(a, b)
# with two rows and three views: `v` stores the frozen `*` expansion and depends on t's columns a, b;
# `w` renames its one output column through a column list and depends on the view v (a view dependency
# carries no columns); `n` depends on t with ZERO columns. v39 adds the check options: `v` CASCADED
# (2), `w` LOCAL (1), `n` none (0). The cores build this via
#   CREATE TABLE t (a i32 PRIMARY KEY, b text); INSERT INTO t VALUES (1, 'x'), (2, 'y');
#   CREATE VIEW v AS SELECT * FROM t WHERE a > 0 WITH CHECK OPTION;
#   CREATE VIEW w (x) AS SELECT a FROM v WITH LOCAL CHECK OPTION;
#   CREATE VIEW n AS SELECT count(*) AS c FROM t
VIEW_TABLE = {
  tables: [{ name: "t", columns: [col("a", "i32", pk: true), col("b", "text")],
             rows: [[1, "x"], [2, "y"]] }],
  views: [
    { name: "v", columns: %w[a b], definition: 'select "t" . "a" , "t" . "b" from t where a > 0',
      deps: [{ kind: 0, name: "t", columns: %w[a b] }], check_option: 2 },
    { name: "w", columns: %w[x], definition: "select a from v",
      deps: [{ kind: 1, name: "v", columns: [] }], check_option: 1 },
    { name: "n", columns: %w[c], definition: "select count ( * ) as c from t",
      deps: [{ kind: 0, name: "t", columns: [] }], check_option: 0 }
  ]
}.freeze

# MATERIALIZED VIEWS (v63 — ../design/materialized-views.md §5, format.md *View entry*): a populated
# materialized view `mv` (view flags bits 2 and 3) with a unique index on its table half, whose two
# rows carry synthetic rowids 0 and 1; an unpopulated one `mz` (bit 2 only) over a frozen `*`, with an
# empty table half; and a view `w` over `mv`, whose dependency on it is kind 1 (view) with no columns.
# The cores build this via
#   CREATE TABLE t (a i32 PRIMARY KEY, b text); INSERT INTO t VALUES (1, 'x'), (2, 'y'), (3, NULL);
#   CREATE MATERIALIZED VIEW mv AS SELECT a, b FROM t WHERE a > 1;
#   CREATE UNIQUE INDEX mv_a ON mv (a);
#   CREATE MATERIALIZED VIEW mz AS SELECT * FROM t WITH NO DATA;
#   CREATE VIEW w AS SELECT a FROM mv
MATVIEW_TABLE = {
  tables: [{ name: "t", columns: [col("a", "i32", pk: true), col("b", "text")],
             rows: [[1, "x"], [2, "y"], [3, nil]] },
           { name: "mv", columns: [col("a", "i32"), col("b", "text")],
             indexes: [{ name: "mv_a", cols: [0], unique: true }],
             rows: [[2, "y"], [3, nil]] },
           { name: "mz", columns: [col("a", "i32"), col("b", "text")], rows: [] }],
  views: [
    { name: "mv", columns: %w[a b], definition: "select a , b from t where a > 1",
      deps: [{ kind: 0, name: "t", columns: %w[a b] }], materialized: true, populated: true },
    { name: "mz", columns: %w[a b], definition: 'select "t" . "a" , "t" . "b" from t',
      deps: [{ kind: 0, name: "t", columns: %w[a b] }], materialized: true },
    { name: "w", columns: %w[a], definition: "select a from mv",
      deps: [{ kind: 1, name: "mv", columns: [] }] }
  ]
}.freeze

# VIEW OPTIONS (v48 — spec/design/views.md §6/§16, format.md *View entry* and *Catalog*): pins a
# view column default (the column flags byte + the u32-length text — a folded constant and an
# expression), the view flags byte (security_barrier, security_invoker), the sequence (2) and
# composite-type (3) dependency kinds in (name, kind) order, and a view entry longer than a catalog
# page spanning three chain pages flagged `continued`. The cores build this via
#   CREATE TYPE addr AS (street text, zip i32); CREATE SEQUENCE s;
#   CREATE TABLE t (a i32 PRIMARY KEY, b text);
#   CREATE VIEW d WITH (security_barrier, security_invoker) AS
#     SELECT a, b, nextval(s) AS n, NULL::addr AS x FROM t;
#   ALTER VIEW d ALTER b SET DEFAULT z, ALTER a SET DEFAULT 1 + 1;
#   CREATE VIEW long_v AS SELECT 1 AS c1, 2 AS c2, …, 30 AS c30
VIEW_OPTIONS_TABLE = {
  types: [ctype("addr", [field("street", "text"), field("zip", "i32")])],
  sequences: [seq("s", increment: 1, min_value: 1, max_value: 9_223_372_036_854_775_807, start: 1)],
  tables: [{ name: "t", columns: [col("a", "i32", pk: true), col("b", "text")], rows: [] }],
  views: [
    { name: "d", columns: %w[a b n x], defaults: { "a" => "1 + 1", "b" => "'z'" },
      definition: "select a , b , nextval ( 's' ) as n , null :: addr as x from t",
      deps: [{ kind: 3, name: "addr", columns: [] }, { kind: 2, name: "s", columns: [] },
             { kind: 0, name: "t", columns: %w[a b] }],
      check_option: 0, security_barrier: true, security_invoker: true },
    { name: "long_v", columns: (1..30).map { |i| "c#{i}" },
      definition: "select 1 as c1 , 2 as c2 , 3 as c3 , 4 as c4 , 5 as c5 , 6 as c6 , 7 as c7 , 8 as c8 , 9 as c9 , 10 as c10 , 11 as c11 , 12 as c12 , 13 as c13 , 14 as c14 , 15 as c15 , 16 as c16 , 17 as c17 , 18 as c18 , 19 as c19 , 20 as c20 , 21 as c21 , 22 as c22 , 23 as c23 , 24 as c24 , 25 as c25 , 26 as c26 , 27 as c27 , 28 as c28 , 29 as c29 , 30 as c30", deps: [], check_option: 0 }
  ]
}.freeze

# collation_table (v18): a reference-only COLLATION entry (entry_kind 3) + per-column collations. The
# real `unicode` collation (the version-pinned CLDR-DUCET root, UCA/UCD 17.0.0) is referenced and set
# as the per-database default (the is_default flag); the entry is metadata only — name + version pin +
# description, NO table (the table is vendored into the binary, spec/design/collation.md §2/§5/§9).
# `unicode`'s metadata comes from its @version record: unicode "17.0.0", no cldr record, no
# description. `name` carries an explicit COLLATE "unicode" (flags bit6 + name), `plain` is
# un-annotated and inherits the default (also unicode, frozen), and `byteorder` carries explicit
# COLLATE "C" → no collation (bit6 clear). Must match the cores' collation_table_db.
COLLATION_TABLE = {
  collations: [
    { name: "unicode", default: true, unicode: "17.0.0", cldr: "", desc: "" }
  ],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true),
                       col("name", "text", collation: "unicode"),
                       col("plain", "text", collation: "unicode"),
                       col("byteorder", "text", collation: nil)],
             rows: [[1, "a", "b", "z"], [2, "z", "a", "a"]] }]
}.freeze

# A collated text PRIMARY KEY + a collated secondary index (slice 1e, encoding.md §2.12): both keys
# store the `unicode` UCA SORT KEY, not the raw UTF-8, so the B-tree iterates in COLLATION order. The
# reference-only `unicode` metadata entry travels with the file (entry_kind 3). The key sort-key bytes
# are the pinned spec/collation/vectors/sortkey.toml vectors (collated_sort_key). Must match the cores'
# collation_pk_table_db (spec/design/collation.md §8).
COLLATION_PK_TABLE = {
  collations: [
    { name: "unicode", default: false, unicode: "17.0.0", cldr: "", desc: "" }
  ],
  tables: [{ name: "t",
             columns: [col("name", "text", pk: true, collation: "unicode"),
                       col("tag", "text", collation: "unicode")],
             indexes: [{ name: "t_tag_idx", cols: [1] }],
             rows: [["a", "b"], ["z", "a"]] }]
}.freeze

# collation_array_table (v36): a collated text[] PRIMARY KEY + a collated text[] secondary index
# (collation.md §1, encoding.md §2.14): each present element of both keys is the `unicode` UCA SORT
# KEY (the pinned sortkey.toml vectors), so the B-tree iterates in collation order — {a} < {a,Z} <
# {A} < {b}. Must match the cores' collation_array_table_db.
COLLATION_ARRAY_TABLE = {
  collations: [
    { name: "unicode", default: false, unicode: "17.0.0", cldr: "", desc: "" }
  ],
  tables: [{ name: "t",
             columns: [col("k", "text[]", pk: true, collation: "unicode"),
                       col("tags", "text[]", collation: "unicode")],
             indexes: [{ name: "t_tags_idx", cols: [1] }],
             rows: [[["A"], ["b", nil]], [["a", "Z"], ["a"]], [["b"], ["z"]], [["a"], nil]] }]
}.freeze

# collation_skew_corrupt (v18): a version-SKEWED collated table — the read-safety regression fixture
# for the deferred collated-index pushdown follow-on (spec/design/collation.md §8/§12/§14). The
# `unicode` reference entry is pinned to a BOGUS 9999.0.0 (≠ the loaded 17.0.0 bundle), so on open the
# collation's verdict is Skewed and `t` is READ-ONLY (XX002 on any write — collation.md §12). Its
# secondary index `t_name_idx` over the COLLATE "unicode" column is deliberately authored with C /
# BYTE-ORDER keys (key_collation: "C") — i.e. WRONG for the loaded unicode order. Today every collated
# operation heap-scans + recomputes against the LOADED table (collated keys never push down, §8), so
# the index is never consulted and reads are correct DESPITE the wrong index. The day collated-index
# pushdown lands (§14, "the obvious follow-on"), a query that would use this index MUST bypass/rebuild
# a skewed one or it returns wrong rows — suites/collation/skew.test is the tripwire (green today, red
# the instant a skewed index is trusted). Rows pinned so unicode-order (a < ä < b < … < z < Z) and
# byte-order (Z < a < b < ä) disagree on the SET, not just the order, of `name >= 'b'`.
COLLATION_SKEW_CORRUPT_TABLE = {
  collations: [
    { name: "unicode", default: false, unicode: "9999.0.0", cldr: "", desc: "" }
  ],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true),
                       col("name", "text", collation: "unicode")],
             indexes: [{ name: "t_name_idx", cols: [1], key_collation: "C" }],
             rows: [[1, "a"], [2, "Z"], [3, "ä"], [4, "b"]] }]
}.freeze

# collation_skew_twin (v18): the NON-skewed twin of COLLATION_SKEW_CORRUPT — identical schema + rows,
# but the `unicode` pin MATCHES the loaded bundle (17.0.0 → verdict Full, read-write) and `t_name_idx`
# stores the CORRECT unicode UCA sort keys. The same query is correct today (full scan) AND stays
# correct once collated-index pushdown uses this index. The contrast is the point: a CORRECT collated
# index is safe to push down to; a SKEWED one is not. suites/collation/skew_full.test asserts it.
COLLATION_SKEW_TWIN_TABLE = {
  collations: [
    { name: "unicode", default: false, unicode: "17.0.0", cldr: "", desc: "" }
  ],
  tables: [{ name: "t",
             columns: [col("id", "i32", pk: true),
                       col("name", "text", collation: "unicode")],
             indexes: [{ name: "t_name_idx", cols: [1] }],
             rows: [[1, "a"], [2, "Z"], [3, "ä"], [4, "b"]] }]
}.freeze

# unparsable_definitions: a file a newer jed wrote, holding one stored definition of each kind whose
# text this binary cannot parse (spec/design/unparsable-definitions.md). Every core must open it, read
# around the unparsed objects, refuse with XX003 exactly the statements that need one, and drop each.
# The text uses `is future syntax`, which no jed parser accepts. The expression and partial indexes are
# forged EMPTY over tables that have rows (`forged_empty`), so a planner that trusts either loses rows.
# suites/storage/unparsable_definitions.test asserts the behavior. Tables:
#   t — views over it: `ok` parses, `u` and `r` do not, and `w` reads `u`;
#   c — a parsable CHECK c_ok (v > 0) and an unparsed c_v_check;
#   d — an unparsed expression DEFAULT on v and a parsable one (1 + 1) on k;
#   x — an unparsed expression index x_future_idx beside a plain index x_v_idx on v;
#   p — a UNIQUE partial index p_future_idx on v whose predicate is unparsed;
#   e — a partial exclusion e_r_excl (EXCLUDE USING gist (r WITH &&) WHERE (…), v45) whose predicate
#       is unparsed, its GiST index forged empty over two overlapping rows.
UNPARSABLE_DEFINITIONS = {
  tables: [
    { name: "t", columns: [col("id", "i32", pk: true), col("v", "i32")],
      rows: [[1, 1], [2, 2], [3, -3]] },
    { name: "c", columns: [col("id", "i32", pk: true), col("v", "i32")],
      checks: [{ name: "c_ok", expr: "v > 0" }, { name: "c_v_check", expr: "v is future syntax" }],
      rows: [[1, 10], [2, 20]] },
    { name: "d", columns: [col("id", "i32", pk: true), col("v", "i32", default_expr: "1 is future syntax"),
                           col("k", "i32", default_expr: "1 + 1")],
      rows: [[1, 1, 1]] },
    { name: "x", columns: [col("id", "i32", pk: true), col("v", "i32")],
      indexes: [{ name: "x_future_idx", cols: [{ expr: "v is future syntax" }], forged_empty: true },
                { name: "x_v_idx", cols: [1] }],
      rows: [[1, 1], [2, 2]] },
    { name: "p", columns: [col("id", "i32", pk: true), col("v", "i32")],
      indexes: [{ name: "p_future_idx", cols: [1], unique: true, predicate: "v is future syntax",
                  forged_empty: true }],
      rows: [[1, 1], [2, 2]] },
    { name: "e", columns: [col("id", "i32", pk: true), col("r", "i32range")],
      indexes: [{ name: "e_r_excl", cols: [1], kind: "gist", predicate: "r is future syntax",
                  forged_empty: true }],
      exclusions: [{ name: "e_r_excl", index: "e_r_excl", elements: [[1, "&&"]] }],
      rows: [[1, rng(1, 5)], [2, rng(3, 8)]] }
  ],
  views: [
    { name: "ok", columns: %w[id v], definition: "select id , v from t where v > 0",
      deps: [{ kind: 0, name: "t", columns: %w[id v] }], check_option: 0 },
    { name: "u", columns: %w[id v], definition: "select id , v from t where v is future syntax",
      deps: [{ kind: 0, name: "t", columns: %w[id v] }], check_option: 0 },
    { name: "w", columns: %w[id], definition: "select id from u",
      deps: [{ kind: 1, name: "u", columns: [] }], check_option: 0 },
    { name: "r", columns: %w[id], definition: "select id from t where id is future syntax",
      deps: [{ kind: 0, name: "t", columns: %w[id] }], check_option: 0 }
  ]
}.freeze

COW_OLD_TABLE = { name: "t", columns: [col("id", "i32", pk: true), col("v", "i32")],
                  rows: [[1, 10]] }.freeze
COW_NEW_TABLE = COW_OLD_TABLE.merge(rows: [[1, 20]]).freeze

# These encode commit history, not a from-scratch image. Body pages 2/3 retain the
# preceding root; the new leaf/catalog are at 4/5. Extra *orphan* writes deliberately
# exercise dependencies that a root-reachability walk alone cannot protect.
COW_FIXTURES = [
  ["inline", :valid, 0],
  ["overflow", :valid, 37],
  ["empty_tail", :empty_tail, 15],
  ["torn_body", :torn_body, 0],
  ["stale_body", :stale_body, 0],
  ["stale_orphan", :stale_orphan, 37],
  ["torn_meta", :torn_meta, 0],
  ["torn_manifest", :torn_manifest, 37],
  ["wrong_manifest_txid", :wrong_manifest_txid, 37],
  ["manifest_cycle", :manifest_cycle, 37],
  ["duplicate_entry", :duplicate_entry, 0],
  ["out_of_bounds", :out_of_bounds, 0],
  ["missing_root", :missing_root, 0],
  ["root_manifest", :root_manifest, 37],
  ["free_head_manifest", :free_head_manifest, 37],
  ["invalid_free_list", :invalid_free_list, 0],
  ["bad_padding", :bad_padding, 0]
].map do |name, mutation, orphans|
  # v53: a manifest need not list the catalog root (a commit may keep its chain -- format.md
  # *Deferral*), so a manifest that omits it describes a valid generation.
  accepted = [:valid, :empty_tail, :missing_root].include?(mutation)
  { file: "cow_#{name}.jed", page_size: 256, tables: [accepted ? COW_NEW_TABLE : COW_OLD_TABLE],
    cow: mutation, cow_orphans: orphans, expected_txid: accepted ? 2 : 1,
    expected_open_error: mutation == :invalid_free_list ? "invalid free-list entry" : nil }
end.freeze

# Deferred-interior commit histories (format.md *Remap list*, *Deferral*; ../design/deferred-interior.md
# §9.9), each commit's pages stamped with its txid.
#
# The base is a height-2 tree at page size 256: root I34 over interiors I21 (leaves 2-20, rows 1-57)
# and I33 (leaves 22-32, rows 58-90), catalog at 35. An edited row keeps every leaf boundary, so a
# rewritten leaf or interior is lifted from a from-scratch build of the edited table at the same page
# (deferred_page asserts the shapes agree). Row 40 is slot 13 of I21; row 70 is slot 4 of I33.
DEFERRED_BASE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("pad", "text")],
  rows: (1..90).map { |i| [i, format("row-%02d-%s", i, "x" * 48)] }
}.freeze

def deferred_edit(edits) = DEFERRED_BASE.merge(rows: DEFERRED_BASE[:rows].map { |id, pad| [id, edits.fetch(id, pad)] })

DEFERRED_Y = ->(id) { format("row-%02d-%s", id, "y" * 48) }
DEFERRED_Z = ->(id) { format("row-%02d-%s", id, "z" * 48) }

# file, history, the table the selected generation holds, its txid. Each history is in
# deferred_fixture_image.
DEFERRED_FIXTURES = [
  # (a) txid 2 rewrites row 40's leaf; I21 keeps its page and keys (21, 13), the catalog is kept.
  ["retained", { 40 => DEFERRED_Y[40] }, 2],
  # (b) txid 3 moves the same leaf again: the one entry is overwritten, and the fallback slot (txid 2)
  # still carries the entry it replaced.
  ["overwrite", { 40 => DEFERRED_Z[40] }, 3],
  # (c) txid 3 edits row 41 and folds: I21 and the root are written fresh, the catalog is rewritten,
  # and the list is empty.
  ["fold", { 40 => DEFERRED_Y[40], 41 => DEFERRED_Y[41] }, 3],
  # (d) txid 2 moves a leaf under each of I21 and I33; txid 3 writes I21 fresh, so its entry dies
  # with it while I33's survives, and the retained root keys (34, 0) to the new I21.
  ["retire", { 40 => DEFERRED_Y[40], 70 => DEFERRED_Y[70] }, 3]
].map do |name, edits, txid|
  { file: "cow_deferred_#{name}.jed", page_size: 256, deferred_history: name.to_sym,
    tables: [deferred_edit(edits)], expected_txid: txid }
end.freeze

# Malformed-page fixtures (../design/storage.md §6): images whose pages are CRC-valid, so they
# pass the checksum, but whose structure lies — the shapes a misdirected or stale page presents.
# Each is a clean image plus one forged mutation (malformed_fixture_image), page CRCs resealed so
# the rejection is structural rather than a checksum mismatch. The cores must answer every one with
# XX001 (suites/storage/malformed_*.test), never a crash, hang, or wrong rows; the decoder below
# rejects the ones whose lie it can see (`reject:`). `wrong_tree_leaf` is the simulator's case: a
# child pointer into another table's leaf, whose column layout differs (its column directory has
# five entries where t's has three, so the first no longer points past the directory).
#
# The structural cases need t's tree to be an interior root over several leaves. A v52 leaf holds
# far more of these rows than a v51 one (the id is elided, the keys share a prefix), so the 20-row
# PK_TABLE is a single leaf; this is the same table with 300 rows (ENC_PK_TABLE's content).
MALFORMED_PK_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("v", "i16")],
  rows: (1..300).map { |i| [i, i == 3 ? nil : i * 10] }
}.freeze

MALFORMED_SHAPE_TABLE = {
  name: "u",
  columns: [col("id", "i32", pk: true), col("a", "text"), col("b", "text"), col("c", "boolean")],
  rows: [[1, "x", "y", true], [2, "z", nil, false]]
}.freeze

MALFORMED_FK_TYPE_TABLES = [
  { name: "c", columns: [col("id", "i32", pk: true), col("pid", "text")],
    fks: [{ name: "c_pid_fkey", local: [1], ref_table: "p", ref: [0] }], rows: [] },
  { name: "p", columns: [col("pid", "i32", pk: true)], rows: [] }
].freeze

# Keep the same seven keys but enough heap rows for an indexed probe to win
# over a table scan. A NULL key never enters the R-tree.
GIST_PROBE_TABLE = GIST_RANGE_TABLE.merge(rows: GIST_RANGE_TABLE[:rows] + (1001..1060).map { |id| [id, nil] }).freeze

# Keep just the sum_ok check and the two definitions it uses. Forge one field of its binding.
def malformed_binding(name, **changes)
  table = OPERATOR_TABLE[:tables].first
  check = table[:checks].first
  dep = check[:host_deps].first.merge(changes)
  { file: "malformed_binding_#{name}.jed", page_size: 256, malformed: :catalog, reject: true,
    tables: [table.merge(checks: [check.merge(host_deps: [dep])])],
    functions: OPERATOR_TABLE[:functions].select { |f| ["add8", "###"].include?(f[:name]) } }
end

# No tree pages and no leftover bytes from the missing field. Only the
# catalog can expose the defect. GIN and reserved kinds have no result descriptor.
def malformed_gist_expression(name, **changes)
  ix = UNPARSABLE_GIST_EXPRESSION[:indexes].first.merge(changes)
  table = UNPARSABLE_GIST_EXPRESSION.merge(indexes: [ix], rows: [])
  { file: "malformed_gist_expression_#{name}.jed", page_size: 256, tables: [table], malformed: :catalog, reject: true }
end

MALFORMED_FIXTURES = [
  malformed_binding("origin", origin: 2),
  malformed_binding("signature", arg_types: [{ spelling: "i64" }, "i64"]),
  malformed_binding("empty", roles: []),
  malformed_binding("duplicate", roles: ["", "###", "###"]),
  malformed_binding("order", roles: ["###", ""]),
  malformed_binding("symbol", roles: ["", "*-"]),
  { file: "malformed_leaf_directory.jed", page_size: 256, tables: [MALFORMED_PK_TABLE],
    malformed: :leaf_directory, reject: true },
  { file: "malformed_wrong_tree_leaf.jed", page_size: 256, tables: [MALFORMED_PK_TABLE, MALFORMED_SHAPE_TABLE],
    malformed: :wrong_tree_leaf, reject: true },
  { file: "malformed_interior_cycle.jed", page_size: 256, tables: [MALFORMED_PK_TABLE],
    malformed: :interior_cycle, reject: true },
  { file: "malformed_gist_empty.jed", page_size: 256, tables: [GIST_PROBE_TABLE],
    malformed: :gist_empty, reject: true },
  { file: "malformed_gist_overfull.jed", page_size: 256, tables: [GIST_PROBE_TABLE],
    malformed: :gist_overfull, reject: true },
  { file: "malformed_gist_shared_root.jed", page_size: 512,
    tables: [GIST_RANGE_TABLE.merge(indexes: %w[t_g1 t_g2].map { |name| { name: name, cols: [1], kind: "gist" } })],
    malformed: :gist_shared_root, reject: true },
  # A valid scalar reference in the wrong place. Even an empty tree needs a bound codec.
  { file: "malformed_gist_expression_type.jed", page_size: 256,
    tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("s", "text")],
               indexes: [{ name: "t_g", kind: "gist", cols: [{ expr: "lower ( s )", type: "text" }] }],
               rows: [] }],
    malformed: :catalog, reject: true },
  malformed_gist_expression("unique", unique: true),
  malformed_gist_expression("gin", kind: "btree", forged_kind: 1),
  malformed_gist_expression("kind", kind: "btree", forged_kind: 0xff),
  malformed_gist_expression("missing_class", forged_opclasses: []),
  malformed_gist_expression("wrong_class", forged_opclasses: [
    { type: HOST_TYPES.fetch("cidr"), opclass: "inet_ops", component: "jed.example/inet", version: 0 }
  ]),
  { file: "malformed_decimal_group.jed", page_size: 256, tables: [DECIMAL_TABLE],
    malformed: :decimal_group, reject: true },
  { file: "malformed_value_length.jed", page_size: 256, tables: [MALFORMED_VALUE_LENGTH_TABLE],
    malformed: :value_length, reject: true },
  { file: "malformed_time_value.jed", page_size: 256, tables: [MALFORMED_TIME_TABLE],
    malformed: :time_value, reject: true },
  { file: "malformed_host_time_value.jed", page_size: 256, tables: [MALFORMED_HOST_TIME_TABLE],
    malformed: :time_value },
  { file: "malformed_bool_bits.jed", page_size: 256, tables: [MALFORMED_BOOL_BITS_TABLE],
    malformed: :bool_bits, reject: true },
  { file: "malformed_overflow_cycle.jed", page_size: 256, tables: [OVERFLOW_TABLE],
    malformed: :overflow_cycle, reject: true },
  # The catalog claims 25 rows over a 20-row tree: invisible until a write's count disagrees with it.
  { file: "malformed_row_count.jed", page_size: 256, tables: [PK_TABLE.merge(row_count: 25)],
    malformed: :none, reject: true },
  # Semantic lies the decoder does not model: an FK pairing text with an i32 key, a column whose
  # composite type is not in the catalog.
  { file: "malformed_fk_type.jed", page_size: 256, tables: MALFORMED_FK_TYPE_TABLES, malformed: :none },
  { file: "malformed_missing_type.jed", page_size: 256, types: [ctype("ghost", [field("x", "i32")])],
    tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("home", "ghost")], rows: [] }],
    malformed: :drop_types },
  # A stored generated column that is also an identity column: flags bit7 is_generated with bit4
  # is_identity, which v55 forbids (generated-columns.md §9).
  { file: "malformed_generated_flags.jed", page_size: 256,
    tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("a", "i32"),
                                    col("g", "i32", not_null: true, identity: :always,
                                                    generated: "a * 2")], rows: [] }],
    malformed: :catalog, reject: true },
  # v62: flags bit0 generated_virtual on a column that is not generated (generated-columns.md §9).
  { file: "malformed_virtual_flags.jed", page_size: 256,
    tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("a", "i32", virtual: true)],
               rows: [] }],
    malformed: :catalog, reject: true },
  # v61: a decimal typmod whose i16 scale is 1001, outside -1000..1000 (format.md *Table definition
  # entry*). Open rejects the entry as XX001.
  { file: "malformed_decimal_scale.jed", page_size: 256,
    tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("x", "decimal", precision: 5, scale: 1001)],
               rows: [] }],
    malformed: :catalog, reject: true },
  # v61: a numeric(20,2) column (a 16-byte slot) whose leaf regions are well-formed base-plus-offsets
  # regions (kind 1), which apply only to the 2-, 4- and 8-byte slots. 60 rows make an interior root
  # over several leaves; the first leaf's values (ids 1-16 at i × 10^16) are too far apart for any
  # narrower offset, so it stays plain and intact, and reading any later leaf is XX001.
  { file: "malformed_wide_slot_region.jed", page_size: 256,
    tables: [{ name: "t", columns: [col("id", "i32", pk: true),
                                    col("w", "decimal", precision: 20, scale: 2).merge(forge_offsets: true)],
               rows: (1..60).map { |i| [i, i <= 16 ? "#{i}0000000000000000.00" : format("1.%02d", i)] } }],
    malformed: :none, reject: true }
].freeze

# --- encrypted-variant fixtures (spec/fileformat/encrypted.md), page size 1024 --------------------
# Each is the from-scratch image under the goldens' host key ENC_KEY with the key-entropy stream
# seeded at ENC_SEED: the stream's first draws are the DEK, KDF salt and wrap nonce, then one 24-byte
# nonce per sealed page in seal order (§7, §8). The cores build each via SQL in an encrypted database
# (so the tree splits at the encrypted capacity C = 968) and serialize it the same way.
#
# `encrypted_pk_table`: 300 rows of (id i32 PRIMARY KEY, v i16), id 3's v NULL — an interior root over
# several leaves, so interior child pointers carry tags.
ENC_PK_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("v", "i16")],
  rows: (1..300).map { |i| [i, i == 3 ? nil : i * 10] }
}.freeze

# The encrypted deferred-interior history (cow history (e), DEFERRED_FIXTURES above).
ENC_DEFERRED_FIXTURES = [
  # (e) history (a) in an encrypted file (page size 1024, ENC_PK_TABLE's interior root over leaves):
  # the entry carries the tag of the page it names, while the retained root's on-disk pointer still
  # binds the old leaf's tag -- a reader that took the tag from the pointer would fail authentication.
  # One commit (txid 2, slot 0), so slot 1 keeps the base generation and every core opens it with the
  # goldens' key. The prefix is what the cores' every-golden tests key the credential on.
  { file: "encrypted_cow_deferred_retained.jed", page_size: 1024,
    deferred_history: :encrypted_retained,
    tables: [ENC_PK_TABLE.merge(rows: ENC_PK_TABLE[:rows].map { |id, v| [id, id == 100 ? 1001 : v] })],
    expected_txid: 2 }
].freeze

# `encrypted_overflow_table`: incompressible values that spill into multi-page chains (slab C − 16 =
# 952 bytes after the successor's tag), so external pointers and chain links carry tags.
ENC_OVERFLOW_TABLE = {
  name: "t",
  columns: [col("id", "i32", pk: true), col("body", "text"), col("blob", "bytea")],
  rows: [[1, filler_text(2500), filler_bytes(1200)], [2, "small", ["cafe"].pack("H*")], [3, nil, nil]]
}.freeze

# `encrypted_index_table`: a B-tree index whose tree has an interior root, and a GiST R-tree over
# 150 ranges (several levels), so both kinds of index pointer carry tags. Built via
#   CREATE TABLE t (a i32 PRIMARY KEY, v i64, r i32range)
#   CREATE INDEX t_r ON t USING gist (r);  CREATE INDEX t_v ON t (v)
#   INSERT INTO t VALUES (a, a * 3, i32range(a, a + 5)) for a in 1..150, ascending.
ENC_INDEX_TABLE = {
  gist_insert_order: :ascending,
  name: "t",
  columns: [col("a", "i32", pk: true), col("v", "i64"), col("r", "i32range")],
  indexes: [{ name: "t_r", cols: [2], kind: "gist" }, { name: "t_v", cols: [1] }],
  rows: (1..150).map { |a| [a, a * 3, rng(a, a + 5)] }
}.freeze

# `encrypted_catalog`: 96 empty tables t00 … t95 of (id i32 PRIMARY KEY, a text, bNN i64), the third
# column named after its table (b00 … b95) so that no two definitions are equal — equal bodies would
# share one dictionary entry in a catalog leaf and the whole catalog would fit a page. The catalog
# tree then has an interior root over several leaves (v56): its interior carries bound pointers, and
# it is sealed post-order after the (empty) table trees. Through v55 this fixture was 30 identical
# tables spanning three catalog chain pages, sealed last page first.
ENC_CATALOG_TABLES = (0...96).map do |i|
  { name: format("t%02d", i),
    columns: [col("id", "i32", pk: true), col("a", "text"), col(format("b%02d", i), "i64")], rows: [] }
end.freeze

FIXTURES = ([
  { file: "encrypted_empty_db.jed", page_size: 1024, encrypted: true, tables: [] },
  { file: "encrypted_pk_table.jed", page_size: 1024, encrypted: true, tables: [ENC_PK_TABLE] },
  { file: "encrypted_overflow_table.jed", page_size: 1024, encrypted: true, tables: [ENC_OVERFLOW_TABLE] },
  { file: "encrypted_index_table.jed", page_size: 1024, encrypted: true, tables: [ENC_INDEX_TABLE] },
  { file: "encrypted_catalog.jed", page_size: 1024, encrypted: true, tables: ENC_CATALOG_TABLES },
  # A plaintext file holding ENC_INDEX_TABLE's rows (create, CREATE TABLE, two CREATE INDEX, 150
  # descending inserts, txid 154), encrypted at txid 155. The ordered trees are
  # rebuilt in ascending order. GiST preserves the descending edit history.
  { file: "encrypted_rekey_index_table.jed", page_size: 1024, encrypted: true,
    tables: [ENC_INDEX_TABLE.merge(gist_insert_order: :descending)], txid: 155 },
  { file: "empty_db.jed",        page_size: 256, tables: [] },
  { file: "overflow_table.jed",  page_size: 256, tables: [OVERFLOW_TABLE] },
  { file: "compressed_table.jed", page_size: 256, tables: [COMPRESSED_TABLE] },
  { file: "one_table_empty.jed", page_size: 256,
    tables: [{ name: "t", columns: [col("id", "i32", pk: true), col("v", "i16")], rows: [] }] },
  { file: "row_count_table.jed", page_size: 256, tables: [ROW_COUNT_TABLE] },
  { file: "statistics_table.jed", page_size: 256, tables: STATISTICS_TABLES },
  { file: "statistics_terms_table.jed", page_size: 256, tables: [STATISTICS_TERMS_TABLE] },
  { file: "statistics_decimal_table.jed", page_size: 256, tables: [STATISTICS_DECIMAL_TABLE] },
  { file: "pk_table.jed",        page_size: 256, tables: [PK_TABLE] },
  { file: "text_table.jed",      page_size: 256, tables: [TEXT_TABLE] },
  { file: "varchar_table.jed",   page_size: 256, tables: [VARCHAR_TABLE] },
  { file: "bool_table.jed",      page_size: 256, tables: [BOOL_TABLE] },
  { file: "bool_pk_table.jed",   page_size: 256, tables: [BOOL_PK_TABLE] },
  { file: "decimal_table.jed",   page_size: 256, tables: [DECIMAL_TABLE] },
  { file: "decimal_fixed_table.jed", page_size: 256, tables: [DECIMAL_FIXED_TABLE] },
  { file: "compact_leaf_table.jed", page_size: 256, tables: COMPACT_LEAF_TABLES },
  { file: "multiway_split.jed", page_size: 512, tables: MULTIWAY_SPLIT_TABLES },
  { file: "bytea_table.jed",     page_size: 256, tables: [BYTEA_TABLE] },
  { file: "text_pk_table.jed",   page_size: 256, tables: [TEXT_PK_TABLE] },
  { file: "bytea_pk_table.jed",  page_size: 256, tables: [BYTEA_PK_TABLE] },
  { file: "decimal_pk_table.jed", page_size: 256, tables: [DECIMAL_PK_TABLE] },
  { file: "uuid_table.jed",      page_size: 256, tables: [UUID_TABLE] },
  { file: "default_table.jed",   page_size: 256, tables: [DEFAULT_TABLE] },
  { file: "default_expr_table.jed", page_size: 256, tables: [DEFAULT_EXPR_TABLE] },
  { file: "container_default_table.jed", page_size: 256, tables: [CONTAINER_DEFAULT_TABLE] },
  { file: "varbytes_length_table.jed", page_size: 256, **VARBYTES_LENGTH_TABLES },
  { file: "generated_table.jed", page_size: 256, tables: [GENERATED_TABLE] },
  { file: "generated_virtual_table.jed", page_size: 256, tables: [GENERATED_VIRTUAL_TABLE] },
  { file: "timestamp_table.jed",   page_size: 256, tables: [TIMESTAMP_TABLE] },
  { file: "timestamptz_table.jed", page_size: 256, tables: [TIMESTAMPTZ_TABLE] },
  { file: "interval_table.jed",    page_size: 256, tables: [INTERVAL_TABLE] },
  { file: "interval_pk_table.jed", page_size: 256, tables: [INTERVAL_PK_TABLE] },
  { file: "float64_table.jed",     page_size: 256, tables: [FLOAT64_TABLE] },
  { file: "float32_table.jed",     page_size: 256, tables: [FLOAT32_TABLE] },
  { file: "float64_pk_table.jed",  page_size: 256, tables: [FLOAT64_PK_TABLE] },
  { file: "float32_pk_table.jed",  page_size: 256, tables: [FLOAT32_PK_TABLE] },
  { file: "date_table.jed",        page_size: 256, tables: [DATE_TABLE] },
  { file: "nopk_table.jed",      page_size: 256,
    tables: [{ name: "r", columns: [col("a", "i16"), col("b", "i64")],
               rows: [[7, 70], [8, 80], [9, 90]] }] },
  { file: "composite_pk_table.jed", page_size: 256, tables: [COMPOSITE_PK_TABLE] },
  { file: "check_table.jed", page_size: 256, tables: [CHECK_TABLE] },
  { file: "index_table.jed", page_size: 256, tables: [INDEX_TABLE] },
  { file: "unique_table.jed", page_size: 256, tables: [UNIQUE_TABLE] },
  { file: "expr_index_table.jed", page_size: 256, tables: [EXPR_INDEX_TABLE] },
  { file: "partial_index_table.jed", page_size: 256, tables: [PARTIAL_INDEX_TABLE] },
  { file: "ordered_index_table.jed", page_size: 256, tables: [ORDERED_INDEX_TABLE] },
  { file: "timezone_index_table.jed", page_size: 256, tables: [TIMEZONE_INDEX_TABLE] },
  { file: "hostfunc_index_table.jed", page_size: 256, tables: [HOSTFUNC_INDEX_TABLE] },
  { file: "hostfunc_check_table.jed", page_size: 256, tables: [HOSTFUNC_CHECK_TABLE] },
  { file: "hostfunc_generated_table.jed", page_size: 256, types: HOSTFUNC_GENERATED_TABLE[:types],
    tables: HOSTFUNC_GENERATED_TABLE[:tables] },
  { file: "hostfunc_generic_index_table.jed", page_size: 256, tables: [HOSTFUNC_GENERIC_INDEX_TABLE] },
  { file: "gin_gap_table.jed", page_size: 256, tables: [GIN_GAP_TABLE] },
  { file: "gin_array_table.jed", page_size: 256, tables: [GIN_ARRAY_TABLE] },
  { file: "gin_uuid_table.jed", page_size: 256, tables: [GIN_UUID_TABLE] },
  { file: "gin_float_table.jed", page_size: 256, tables: [GIN_FLOAT_TABLE] },
  { file: "gin_interval_table.jed", page_size: 256, tables: [GIN_INTERVAL_TABLE] },
  { file: "gin_jsonb_table.jed", page_size: 256, tables: [GIN_JSONB_TABLE] },
  { file: "gin_multi_table.jed", page_size: 256, tables: [GIN_MULTI_TABLE] },
  { file: "gin_text_table.jed", page_size: 256, tables: [GIN_TEXT_TABLE] },
  { file: "gin_decimal_bytea_table.jed", page_size: 256, tables: [GIN_DECIMAL_BYTEA_TABLE] },
  { file: "fk_table.jed", page_size: 256, tables: FK_TABLE[:tables] },
  { file: "array_table.jed", page_size: 256, tables: [ARRAY_TABLE] },
  { file: "range_table.jed", page_size: 256, tables: [RANGE_TABLE] },
  { file: "range_pk_table.jed", page_size: 256, tables: [RANGE_PK_TABLE] },
  { file: "array_pk_table.jed", page_size: 256, tables: [ARRAY_PK_TABLE] },
  { file: "gist_range_table.jed", page_size: 256, tables: [GIST_RANGE_TABLE] },
  { file: "gist_scalar_table.jed", page_size: 256, tables: [GIST_SCALAR_TABLE] },
  { file: "gist_expression_table.jed", page_size: 256, tables: [GIST_EXPRESSION_TABLE] },
  { file: "unparsable_gist_expression.jed", page_size: 256, tables: [UNPARSABLE_GIST_EXPRESSION] },
  { file: "gist_exclude_table.jed", page_size: 256, tables: [GIST_EXCLUDE_TABLE] },
  { file: "exclude_followon_table.jed", page_size: 256, tables: [EXCLUDE_FOLLOWON_TABLE] },
  { file: "gist_followon_table.jed", page_size: 256, tables: [GIST_FOLLOWON_TABLE] },
  { file: "json_table.jed", page_size: 256, tables: [JSON_TABLE] },
  { file: "jsonb_table.jed", page_size: 256, tables: [JSONB_TABLE] },
  { file: "jsonpath_table.jed", page_size: 256, types: JSONPATH_TABLE[:types], tables: JSONPATH_TABLE[:tables] },
  { file: "composite_type_table.jed", page_size: 256,
    types: COMPOSITE_TYPE_TABLE[:types], tables: COMPOSITE_TYPE_TABLE[:tables] },
  { file: "temporal_typmod_table.jed", page_size: 256,
    types: TEMPORAL_TYPMOD_TABLE[:types], tables: TEMPORAL_TYPMOD_TABLE[:tables] },
  { file: "composite_key_table.jed", page_size: 256,
    types: COMPOSITE_KEY_TABLE[:types], tables: COMPOSITE_KEY_TABLE[:tables] },
  { file: "enum_table.jed", page_size: 256, types: ENUM_TABLE[:types], tables: ENUM_TABLE[:tables] },
  { file: "domain_table.jed", page_size: 256, types: DOMAIN_TABLE[:types], tables: DOMAIN_TABLE[:tables] },
  { file: "function_table.jed", page_size: 256, types: FUNCTION_TABLE[:types], tables: FUNCTION_TABLE[:tables],
    functions: FUNCTION_TABLE[:functions] },
  { file: "operator_table.jed", page_size: 256, tables: OPERATOR_TABLE[:tables],
    functions: OPERATOR_TABLE[:functions] },
  { file: "set_function_table.jed", page_size: 256, tables: SET_FUNCTION_TABLE[:tables],
    functions: SET_FUNCTION_TABLE[:functions] },
  { file: "window_function_table.jed", page_size: 256, tables: WINDOW_FUNCTION_TABLE[:tables],
    functions: WINDOW_FUNCTION_TABLE[:functions] },
  { file: "array_typmod_table.jed", page_size: 256, types: ARRAY_TYPMOD_TABLE[:types],
    tables: ARRAY_TYPMOD_TABLE[:tables] },
  { file: "bpchar_table.jed", page_size: 256, types: BPCHAR_TABLE[:types], tables: BPCHAR_TABLE[:tables] },
  { file: "time_table.jed", page_size: 256, types: TIME_TABLE[:types], tables: TIME_TABLE[:tables] },
  { file: "host_exclude_table.jed", page_size: 1024, tables: HOST_EXCLUDE_TABLE[:tables] },
  { file: "host_gin_table.jed", page_size: 1024, tables: HOST_GIN_TABLE[:tables] },
  { file: "host_inet_table.jed", page_size: 1024, types: HOST_INET_TABLE[:types],
    tables: HOST_INET_TABLE[:tables] },
  { file: "host_layouts_table.jed", page_size: 1024, types: HOST_LAYOUTS_TABLE[:types],
    tables: HOST_LAYOUTS_TABLE[:tables] },
  { file: "bool_bits_table.jed", page_size: 256, tables: [BOOL_BITS_TABLE] },
  { file: "host_bool_table.jed", page_size: 1024, types: HOST_BOOL_TABLE[:types],
    tables: HOST_BOOL_TABLE[:tables] },
  { file: "host_class_rule_table.jed", page_size: 1024, types: HOST_CLASS_RULE_TABLE[:types],
    tables: HOST_CLASS_RULE_TABLE[:tables] },
  { file: "host_class_lanes_table.jed", page_size: 1024, types: HOST_CLASS_LANES_TABLE[:types],
    tables: HOST_CLASS_LANES_TABLE[:tables] },
  { file: "type_directory_table.jed", page_size: 1024, types: TYPE_DIRECTORY_TABLE[:types],
    tables: TYPE_DIRECTORY_TABLE[:tables] },
  { file: "decimal_wide_table.jed", page_size: 1024, types: DECIMAL_WIDE_TABLE[:types],
    tables: DECIMAL_WIDE_TABLE[:tables] },
  { file: "array_composite_table.jed", page_size: 256,
    types: ARRAY_COMPOSITE_TABLE[:types], tables: ARRAY_COMPOSITE_TABLE[:tables] },
  { file: "composite_array_field_table.jed", page_size: 256,
    types: COMPOSITE_ARRAY_FIELD_TABLE[:types], tables: COMPOSITE_ARRAY_FIELD_TABLE[:tables] },
  { file: "composite_range_field_table.jed", page_size: 256,
    types: COMPOSITE_RANGE_FIELD_TABLE[:types], tables: COMPOSITE_RANGE_FIELD_TABLE[:tables] },
  { file: "nested_composite_table.jed", page_size: 256,
    types: NESTED_COMPOSITE_TABLE[:types], tables: NESTED_COMPOSITE_TABLE[:tables] },
  { file: "sequence_table.jed", page_size: 256,
    sequences: SEQUENCE_TABLE[:sequences], tables: SEQUENCE_TABLE[:tables] },
  { file: "serial_table.jed", page_size: 256,
    sequences: SERIAL_TABLE[:sequences], tables: SERIAL_TABLE[:tables] },
  { file: "identity_table.jed", page_size: 256,
    sequences: IDENTITY_TABLE[:sequences], tables: IDENTITY_TABLE[:tables] },
  { file: "view_table.jed", page_size: 256, tables: VIEW_TABLE[:tables], views: VIEW_TABLE[:views] },
  { file: "matview_table.jed", page_size: 256, tables: MATVIEW_TABLE[:tables],
    views: MATVIEW_TABLE[:views] },
  { file: "view_options_table.jed", page_size: 256, types: VIEW_OPTIONS_TABLE[:types],
    sequences: VIEW_OPTIONS_TABLE[:sequences], tables: VIEW_OPTIONS_TABLE[:tables],
    views: VIEW_OPTIONS_TABLE[:views] },
  { file: "collation_table.jed", page_size: 256,
    collations: COLLATION_TABLE[:collations], tables: COLLATION_TABLE[:tables] },
  { file: "collation_pk_table.jed", page_size: 256,
    collations: COLLATION_PK_TABLE[:collations], tables: COLLATION_PK_TABLE[:tables] },
  { file: "collation_array_table.jed", page_size: 256,
    collations: COLLATION_ARRAY_TABLE[:collations], tables: COLLATION_ARRAY_TABLE[:tables] },
  # Its index is deliberately ordered for another collation version, so an integrity check against
  # the frozen collation finds it (a core with the version loaded skips it as missing_loaded_data).
  { file: "collation_skew_corrupt.jed", page_size: 256,
    collations: COLLATION_SKEW_CORRUPT_TABLE[:collations], tables: COLLATION_SKEW_CORRUPT_TABLE[:tables], integrity_clean: false },
  { file: "unparsable_definitions.jed", page_size: 256,
    tables: UNPARSABLE_DEFINITIONS[:tables], views: UNPARSABLE_DEFINITIONS[:views] },
  { file: "collation_skew_twin.jed", page_size: 256,
    collations: COLLATION_SKEW_TWIN_TABLE[:collations], tables: COLLATION_SKEW_TWIN_TABLE[:tables] },
  { file: "tall_tree.jed",       page_size: 256, tables: [TALL_TREE] },
  { file: "max_sep_table.jed",   page_size: 256, tables: [MAX_SEP_TABLE] },
  # Torn-write fallback: same image as pk_table, with one meta slot's CRC smashed.
  { file: "torn_meta_slot0.jed", page_size: 256, tables: [PK_TABLE], corrupt_slot: 0 },
  { file: "torn_meta_slot1.jed", page_size: 256, tables: [PK_TABLE], corrupt_slot: 1 }
] + COW_FIXTURES + DEFERRED_FIXTURES + ENC_DEFERRED_FIXTURES + MALFORMED_FIXTURES).freeze

# --- primitives -------------------------------------------------------------

def u16(v) = [v].pack("n")
# A two's-complement big-endian i16 (v61: a decimal typmod's scale).
def i16(v) = [v].pack("s>")
def u32(v) = [v].pack("N")
def u64(v) = [v].pack("Q>")

# CRC-32/IEEE (reflected, poly 0xEDB88320). crc32("123456789") == 0xCBF43926.
def crc32(data)
  crc = 0xFFFFFFFF
  data.each_byte do |b|
    crc ^= b
    8.times do
      mask = (crc & 1).zero? ? 0 : 0xFFFFFFFF
      crc = (crc >> 1) ^ (0xEDB88320 & mask)
    end
  end
  crc ^ 0xFFFFFFFF
end

# The per-page checksum (v7, format.md *Page header*): CRC-32/IEEE over a body page's bytes
# EXCLUDING its own 4-byte crc32 field at [12,16) — i.e. [0,12) then [16,ps). crc32 is linear over
# the byte stream, so checksumming the concatenation matches the cores' streaming page_crc exactly.
def page_crc(page)
  crc32(page.byteslice(0, 12) + page.byteslice(PAGE_HEADER, page.bytesize - PAGE_HEADER))
end

def meta_crc(page)
  crc32(page.byteslice(0, 32) + page.byteslice(36, page.bytesize - 36))
end

# CRC-64/ECMA-182: unreflected, init = xorout = 0. Deliberately independent
# bit-at-a-time reference; production cores may use byte tables or acceleration.
def crc64(data, crc = 0)
  data.each_byte do |byte|
    crc ^= byte << 56
    8.times do
      top = crc & 0x8000000000000000
      crc = (crc << 1) & 0xFFFFFFFFFFFFFFFF
      crc ^= 0x42F0E1EBA9EA3693 unless top.zero?
    end
  end
  crc
end

# int-be-signflip: add bias 2^(bits-1), emit unsigned big-endian (encoding.md).
def encode_int(width, value)
  bias = 1 << (width * 8 - 1)
  u = value + bias
  Array.new(width) { |i| (u >> (8 * (width - 1 - i))) & 0xFF }.pack("C*")
end

def decode_int(width, bytes)
  bytes.bytes.reduce(0) { |acc, b| (acc << 8) | b } - (1 << (width * 8 - 1))
end

# text-terminated-escape / bytea-terminated-escape (encoding.md §2.4/§2.6): escape every 0x00 to
# 0x00 0xFF, terminate with 0x00 0x01 — variable-width and self-delimiting. `content` is the value's
# raw bytes (UTF-8 for text, raw for bytea).
def enc_terminated(content)
  out = +"".b
  content.each_byte do |b|
    out << b
    out << 0xFF if b.zero?
  end
  out << 0x00 << 0x01
  out
end

# The BARE order-preserving KEY body for a decimal (decimal-order-preserving, encoding.md §2.5):
# class byte (03 neg / 04 zero / 05 pos), the 4-byte int-be-signflip exponent E, the base-100
# mantissa pairs (pair+1 ∈ [01,64]), and a 00 terminator; negatives complement E+mantissa+
# terminator. Independent of display scale — 1.5 and 1.50 coincide. `s` is the decimal string.
def encode_decimal_key(s)
  d = parse_decimal(s)
  return "\x04".b if d[:coeff].zero? # zero is the single class byte

  digits = d[:coeff].to_s             # significant digits (leading zeros already stripped)
  decpt = digits.length - d[:scale]   # value = 0.<digits> × 10^decpt
  digits = digits.sub(/0+\z/, "")     # drop trailing zero digits (decpt unchanged)
  e = (decpt + 1) / 2                  # Ruby integer / floors = ⌊(decpt+1)/2⌋
  grouped = decpt.odd? ? "0#{digits}" : digits.dup
  grouped << "0" if grouped.length.odd?
  body = +"".b
  body << encode_int(4, e)             # 4-byte order-preserving exponent
  grouped.chars.each_slice(2) { |a, b| body << ((a.to_i * 10 + b.to_i) + 1) }
  body << 0x00
  d[:neg] ? "\x03".b + body.bytes.map { |b| b ^ 0xFF }.pack("C*") : "\x05".b + body
end

# The BARE order-preserving KEY body for an interval (interval-span-i128, encoding.md §2.10): the
# 16-byte canonical span (span = (months·30 + days)·86_400_000_000 + micros), int-be-signflip at
# i128 width. `v` is the [months, days, micros] triple. Span-equal intervals coincide.
def encode_interval_key(v)
  m, d, us = v
  span = (m * 30 + d) * 86_400_000_000 + us
  encode_int(16, span)
end

# The BARE order-preserving KEY body for a range value (range-bounds, encoding.md §2.11) — the first
# container key. empty = 0x00 (the whole key); non-empty = 0x01 ‖ lower bound ‖ upper bound. Each
# bound is an infinity marker (−∞ 0x00 lower / +∞ 0x02 upper) or 0x01 ‖ the element's key_body ‖ an
# inclusivity byte (0x00 when inclusive == is_lower, else 0x01). `val` is :empty or the bound hash;
# `elem_type` names the element subtype (recursing into its key_body).
def encode_range_key(elem_type, val)
  return "\x00".b if val == :empty || (val.is_a?(Hash) && val[:empty])

  out = +"".b
  out << 0x01
  encode_range_key_bound(out, elem_type, val, :lower, true)
  encode_range_key_bound(out, elem_type, val, :upper, false)
  out
end

def encode_range_key_bound(out, elem_type, val, side, is_lower)
  v = val[side]
  if v.nil?
    out << (is_lower ? 0x00 : 0x02)
    return
  end
  out << 0x01
  out << key_body(elem_type, v)
  inc = val[is_lower ? :lower_inc : :upper_inc]
  out << ((inc == is_lower) ? 0x00 : 0x01)
end

# The BARE order-preserving KEY body for one present (non-NULL) value of `type` — no presence
# tag (callers add it for nullable index slots; a PK member is NOT NULL). uuid is the 16 raw
# bytes (uuid-raw16, §2.7), boolean a single bool-byte (0x00 false / 0x01 true, §2.9), text/bytea
# The collated text key body (text-collated-sortkey, encoding.md §2.12): the column collation's UCA
# sort key for `string`, whose memcmp order IS the collation order. Ruby has no collation compiler
# (the artifact is opaque, §collation_entry_bytes), so the reference reads the pinned cross-core
# sort-key bytes from spec/collation/vectors/sortkey.toml rather than recomputing them — the same
# bytes the cores emit (the sort key already appends the §2.4 C-key, so it is self-delimiting and
# total). A golden may only use (collation, string) pairs that vector pins.
def sortkey_vectors
  @sortkey_vectors ||= begin
    path = File.join(__dir__, "..", "collation", "vectors", "sortkey.toml")
    map = {}
    coll = nil
    str = nil
    File.foreach(path) do |line|
      if (m = line.match(/^coll_name\s*=\s*"(.*)"\s*$/))
        coll = m[1]
      elsif (m = line.match(/^string\s*=\s*"(.*)"\s*$/))
        str = m[1]
      elsif (m = line.match(/^sortkey_hex\s*=\s*"([0-9a-fA-F]*)"\s*$/))
        map[[coll, str]] = [m[1]].pack("H*").b
      end
    end
    map
  end
end

def collated_sort_key(coll_name, string)
  sortkey_vectors.fetch([coll_name, string.dup.force_encoding("UTF-8")]) do
    raise "no pinned sort-key vector for collation #{coll_name.inspect} string #{string.inspect}"
  end
end

# The BARE order-preserving KEY body for one keyable value: uuid the raw 16 bytes, text/bytea
# the variable-width …-terminated-escape body (§2.4/§2.6) — or, for a non-C collated text column,
# the UCA sort key (text-collated-sortkey §2.12) — decimal the decimal-order-preserving
# body (§2.5), interval the 16-byte interval-span-i128 span (§2.10), a range the recursive
# range-bounds container key (§2.11), every other keyable type the sign-flipped fixed-width int
# encoding (timestamps reuse the i64 rule). `collation` is the text column's frozen collation name
# (nil ⇒ C / non-text — the fast path).
def key_body(type, v, collation = nil)
  if (relem = range_elem(type))
    return encode_range_key(relem, v)
  end

  if (aelem = array_elem(type))
    return encode_array_key(aelem, v, collation)
  end

  if (cfields = composite_fields(type))
    return encode_composite_key(cfields, v)
  end

  # enum-sortkey-terminated (encoding.md §2.17): the label's sort key, then 0x00.
  return enum_sort_key(type, v) + "\x00".b if enum_labels(type)

  # A bpchar keys its value with the trailing spaces stripped (encoding.md §2.18).
  v = v.sub(/ +\z/, "") if type == "bpchar"
  return collated_sort_key(collation, v) if collation && TEXT_LIKE.include?(type)

  return v.b if bytes_n_width(type) # a host bytes(n): the n bytes, unframed (host-types.md §8)

  case type
  when "uuid" then uuid_to_bytes(v)
  when "boolean" then (v ? "\x01".b : "\x00".b)
  when "text", "bpchar" then enc_terminated(v.b)
  when "bytea" then enc_terminated(v.b)
  when "decimal" then encode_decimal_key(v)
  when "interval" then encode_interval_key(v)
  when "f64", "f32" then encode_float_key(type, v)
  else encode_int(WIDTH.fetch(type), v)
  end
end

# float-order-preserving (encoding.md §2.8): canonicalize the Ruby Float (-0 → +0, every NaN → one
# quiet pattern), take the IEEE bits as a big-endian unsigned integer, then if the sign bit is set
# flip ALL bits else flip just the sign bit — mapping the float TOTAL order onto unsigned byte
# order. f64 = 8 bytes, f32 = 4 (pack("g") rounds the value to binary32 first). This is the KEY
# form; the stored VALUE codec (encode_float64/encode_float32) preserves the bits verbatim (only
# NaN canonicalized) since a value never sorts.
def encode_float_key(type, f)
  if type == "f64"
    bits = f.nan? ? 0x7FF8000000000000 : (f == 0.0 ? 0 : [f].pack("G").unpack1("Q>"))
    bits ^= (bits >> 63) == 1 ? 0xFFFFFFFFFFFFFFFF : 0x8000000000000000
    [bits].pack("Q>")
  else # f32
    bits = f.nan? ? 0x7FC00000 : (f == 0.0 ? 0 : [f].pack("g").unpack1("N"))
    bits ^= (bits >> 31) == 1 ? 0xFFFFFFFF : 0x80000000
    [bits].pack("N")
  end
end

# value codec: presence tag + (when present) the type's body. 0x01 = NULL; 0x00 = present.
# Integers reuse the order-preserving int bytes; text and bytea diverge to a compact u16
# byte-length + bytes (text: UTF-8 collation-C bytes; bytea: raw bytes — byte-identical here,
# only the source encoding / read-side UTF-8 assertion differs); boolean is a single bool-byte
# 0x00 false / 0x01 true (format.md "Value codec").
# The composite types in scope for the codec, keyed by lowercased name → field list. Set per
# image by `build_image` (encode) and `decode_image` (decode) before any value is coded, so the
# recursive composite codec can resolve a column's / field's composite type by name. `{}` when no
# composite types are defined (every existing fixture).
$ctypes = {}

# The field list of the composite type named `type` (case-insensitive), or nil for a scalar type.
def composite_fields(type) = $ctypes[type.to_s]

# The enum types in scope for the value codec, keyed by name → [label, sort key] pairs in sort-key
# order (format v57). Set alongside $ctypes.
$etypes = {}

# The [label, sort key] pairs of the enum type named `type`, or nil.
def enum_labels(type) = $etypes[type.to_s]

# The sort key of `label` in the enum type `type`.
def enum_sort_key(type, label)
  pair = enum_labels(type).find { |l, _| l == label } or raise "#{label.inspect} is no label of enum #{type}"
  pair[1]
end

def encode_value(type, v)
  return "\x01".b if v.nil?

  if (elem = array_elem(type))
    # An array value (spec/design/array.md §4): present tag, then the compact body.
    return "\x00".b + encode_array_body(elem, v)
  end

  if (relem = range_elem(type))
    # A range value (spec/design/ranges.md §4): present tag, then the flags byte + bound bodies.
    return "\x00".b + encode_range_body(relem, v)
  end

  if (fields = composite_fields(type))
    # A composite value (spec/design/composite.md §4): present tag, then the recursive body.
    return "\x00".b + encode_composite_body(fields, v)
  end

  if enum_labels(type)
    # An enum value (v57, ../design/enum.md §4): present tag, sort_key_len u8, the label's sort key.
    key = enum_sort_key(type, v)
    return "\x00".b + [key.bytesize].pack("C") + key
  end

  case type
  when "text", "bpchar", "bytea", "json", "jsonpath"
    # json stores the verbatim text body, length-prefixed exactly like text (spec/design/json.md §4);
    # jsonpath (v75) its canonical text exactly as json's (../design/jsonpath.md §1).
    bytes = v.b
    "\x00".b + write_uvarint(bytes.bytesize) + bytes
  when "jsonb"
    # jsonb stores the present tag then the self-delimiting tagged-node tree (§2). The fixture value
    # is a pre-canonicalized node (tagged Ruby form — see encode_jsonb_body).
    "\x00".b + encode_jsonb_body(v)
  when "boolean"
    "\x00".b + (v ? "\x01".b : "\x00".b)
  when "decimal"
    "\x00".b + encode_decimal(v)
  when "uuid"
    "\x00".b + uuid_to_bytes(v) # fixed 16 bytes, NO length prefix
  when ->(t) { bytes_n_width(t) }
    raise "a bytes(n) value of the wrong width" unless v.bytesize == bytes_n_width(type)

    "\x00".b + v.b # a host bytes(n): n raw bytes, NO length prefix (host-types.md §8)
  when "interval"
    # fixed 16 bytes: i32 months, i32 days, i64 micros — big-endian two's-complement, no
    # sign-flip (a value codec, not a key). v is [months, days, micros].
    m, d, us = v
    "\x00".b + [m].pack("l>") + [d].pack("l>") + [us].pack("q>")
  when "f64"
    "\x00".b + encode_float64(v)
  when "f32"
    "\x00".b + encode_float32(v)
  else
    "\x00".b + encode_int(WIDTH.fetch(type), v)
  end
end

# An array value's BODY (after the 0x00 present tag, spec/design/array.md §4):
#   ndim u8 ‖ flags u8 ‖ per-dim (len u32 BE, lb i32 BE) ‖ [null bitmap if HAS_NULLS] ‖ element bodies
# An empty array is ndim=0 (no dims/bitmap/elements); otherwise ndim is the dimension count and each
# dimension records its length and lower bound (multidim + custom lower bounds — §12). The value is
# either a flat Array (1-D, lower bound 1) or a Hash {dims:, lbounds:, elements:} (a shaped value).
# The bitmap (MSB-first, like composite) is present iff any element is NULL (HAS_NULLS, flag bit 0);
# a NULL element contributes zero body bytes; a present element its value-codec body MINUS the tag.
def encode_array_body(elem_type, val)
  if val.is_a?(Hash)
    dims = val[:dims]
    lbounds = val[:lbounds]
    elems = val[:elements]
  else
    elems = val
    dims = elems.empty? ? [] : [elems.size]
    lbounds = elems.empty? ? [] : [1]
  end
  out = +"".b
  if elems.empty?
    out << [0].pack("C") << [0].pack("C") # ndim = 0 (empty array), flags 0
    return out
  end
  has_nulls = elems.any?(&:nil?)
  out << [dims.size].pack("C") # ndim
  out << [has_nulls ? 1 : 0].pack("C") # flags: bit 0 = HAS_NULLS
  dims.each_with_index { |d, i| out << u32(d) << [lbounds[i]].pack("l>") } # per-dim (len, lb i32 BE)
  if has_nulls
    nbytes = (elems.size + 7) / 8
    bitmap = Array.new(nbytes, 0)
    elems.each_with_index { |e, i| bitmap[i / 8] |= (0x80 >> (i % 8)) if e.nil? }
    out << bitmap.pack("C*")
  end
  elems.each { |e| out << encode_value(elem_type, e).byteslice(1..) unless e.nil? }
  out
end

# The order-preserving array-elements-terminated KEY (encoding.md §2.14 — the second container key,
# the first whose length varies with the element count): per flattened (row-major) element a marker
# (0x01 present ‖ the element's bare key_body, 0x02 NULL), then a 0x00 terminator, then the shape
# suffix (ndim, per-dim u32 BE length + i32 int-be-signflip lower bound). memcmp reproduces
# array_total_cmp (array.md §5). `val` is the array fixture value (a flat Array = 1-D lower bound 1,
# or a Hash {dims:, lbounds:, elements:}). The element is a key-encodable scalar (the DDL gate), so
# key_body encodes each present element — under `collation`, a collated text[] column's (v36), each
# text element's UCA sort key; nil is the C byte order.
def encode_array_key(elem, val, collation = nil)
  if val.is_a?(Hash)
    dims = val[:dims]
    lbounds = val[:lbounds]
    elems = val[:elements]
  else
    elems = val
    dims = elems.empty? ? [] : [elems.size]
    lbounds = elems.empty? ? [] : [1]
  end
  out = +"".b
  elems.each do |e|
    if e.nil?
      out << [0x02].pack("C") # NULL element — sorts after every present element
    else
      out << [0x01].pack("C") # present element marker
      out << key_body(elem, e, collation)
    end
  end
  out << [0x00].pack("C") # terminator — a shorter element list sorts before a longer one
  out << [dims.size].pack("C") # ndim
  dims.each_with_index { |d, i| out << u32(d) << encode_int(4, lbounds[i]) }
  out
end

# The composite-field-slots key for a composite value (encoding.md §2.15, the third container key).
# `fields` is the resolved field list ({name:, type:}), `vals` the per-field values (declaration
# order). Each field rides the ordinary §2.2 nullable slot — `0x00` present ‖ the field's own
# order-preserving key, or `0x01` NULL. A composite is FIXED-arity (field count known from the type),
# so it needs no terminator (unlike the variable-arity array above). Recurses through `key_body` for
# a nested composite / array / range field; a composite field carries no COLLATE, so the C byte order.
def encode_composite_key(fields, vals)
  out = +"".b
  fields.each_with_index do |f, i|
    if vals[i].nil?
      out << [0x01].pack("C") # NULL slot — sorts after every present field
    else
      out << [0x00].pack("C") # present slot
      out << key_body(f[:type], vals[i])
    end
  end
  out
end

# A range value's BODY (after the 0x00 present tag, spec/design/ranges.md §4):
#   flags u8 ‖ [lower bound body if !EMPTY && !LB_INF] ‖ [upper bound body if !EMPTY && !UB_INF]
# flags bits: 0 EMPTY, 1 LB_INF, 2 UB_INF, 3 LB_INC, 4 UB_INC (bits 5-7 reserved 0). An empty range
# is the lone flags byte 0x01 (no bounds). A present bound is the element's value-codec body MINUS
# the presence tag. The value is `:empty`, or a Hash {lower:, upper:, lower_inc:, upper_inc:} where a
# nil lower/upper is an infinite (unbounded) bound. The stored value is CANONICAL (the fixture
# carries the post-canonicalization `[)` form for discrete subtypes — §4).
def encode_range_body(elem_type, val)
  return "\x01".b if val == :empty || (val.is_a?(Hash) && val[:empty])

  flags = 0
  flags |= 0x02 if val[:lower].nil? # LB_INF
  flags |= 0x04 if val[:upper].nil? # UB_INF
  flags |= 0x08 if val[:lower_inc]  # LB_INC
  flags |= 0x10 if val[:upper_inc]  # UB_INC
  out = +"".b
  out << [flags].pack("C")
  out << encode_value(elem_type, val[:lower]).byteslice(1..) unless val[:lower].nil?
  out << encode_value(elem_type, val[:upper]).byteslice(1..) unless val[:upper].nil?
  out
end

# An unsigned LEB128 varint (7 bits/byte, high bit = continuation) — the jsonb count/length codec
# (spec/design/json.md §2.1).
def write_uvarint(v)
  out = +"".b
  loop do
    byte = v & 0x7f
    v >>= 7
    if v.zero?
      out << [byte].pack("C")
      return out
    end
    out << [byte | 0x80].pack("C")
  end
end

# A jsonb value's BODY (after the 0x00 present tag, spec/design/json.md §2.1): a self-delimiting
# depth-first tagged-node tree. The fixture node is a tagged Ruby form: [:null], [:bool, b],
# [:num, "canonical-decimal-string"], [:str, s], [:arr, [node, …]], [:obj, [[key, node], …]]
# (members ALREADY in canonical key order). Node tags (low nibble): 0 null, 1 false, 2 true,
# 3 number (the decimal body), 4 string (varint len ‖ utf8), 6 array (varint count ‖ children),
# 7 object (varint count ‖ members, each a string-node key ‖ value node).
def encode_jsonb_body(node)
  case node[0]
  when :null then "\x00".b
  when :bool then (node[1] ? "\x02".b : "\x01".b)
  when :num then "\x03".b + encode_decimal(node[1])
  when :str
    s = node[1].b
    "\x04".b + write_uvarint(s.bytesize) + s
  when :arr
    out = +"\x06".b
    out << write_uvarint(node[1].size)
    node[1].each { |child| out << encode_jsonb_body(child) }
    out
  when :obj
    out = +"\x07".b
    out << write_uvarint(node[1].size)
    node[1].each do |key, child|
      kb = key.b
      out << "\x04".b << write_uvarint(kb.bytesize) << kb
      out << encode_jsonb_body(child)
    end
    out
  else
    raise "bad jsonb node #{node.inspect}"
  end
end

# An array column's ELEMENT-TYPE descriptor (spec/design/array.md §3): code 21 or 14 and the name for
# an enum or composite element, else the element's type reference (v74, code 26 ‖ u16 index ‖ i32
# typmod) — a preloaded or a host type. Mutates `out`. `tm` is the declaration's typmod hash
# (:precision/:scale, :varchar_len, :temporal, or :host) — for an array, its element's (v59,
# ../design/array.md §13).
def push_array_element_type(out, elem_type, tm = {})
  if (h = tm[:host] || host_type_of(elem_type))
    out << host_ref(h) # a host element (v67)
  elsif enum_labels(elem_type)
    out << [21].pack("C") << u16(elem_type.bytesize) << elem_type.b # an enum element (v57)
  elsif composite_fields(elem_type)
    out << [14].pack("C") << u16(elem_type.bytesize) << elem_type.b
  else
    out << scalar_ref(elem_type, tm)
  end
end

# Decode an array's element-type descriptor (inverse of push_array_element_type) -> the element type
# STRING, its typmod hash (v59; all nil for an unconstrained or non-scalar element), and the cursor.
def read_array_element_type(buf, pos)
  cb, pos = take(buf, pos, 1)
  code = cb.getbyte(0)
  if code == 14 || code == 21
    nl, pos = take(buf, pos, 2)
    name, pos = take(buf, pos, nl.unpack1("n"))
    [name, { precision: nil, scale: nil, varchar_len: nil, temporal: nil }, pos]
  elsif code == TYPE_REF_SCALAR
    type, tm, _h, pos = read_type_ref(buf, pos)
    [type, tm, pos]
  else
    raise "array element type code #{code} is retired or unknown"
  end
end

# A composite value's BODY (after the 0x00 present tag, spec/design/composite.md §4): a null bitmap
# of ceil(field_count/8) bytes (MSB-first — field i is bit 0x80>>(i%8) of byte i/8; a set bit =
# NULL), then each PRESENT field's value-codec body (no per-field tag) in declaration order. A NULL
# field contributes zero body bytes. `vals` is the field-value array (a nested composite is itself
# an array). Recurses for nested composites.
def encode_composite_body(fields, vals)
  nbytes = (fields.size + 7) / 8
  bitmap = Array.new(nbytes, 0)
  bodies = +"".b
  fields.each_with_index do |f, i|
    if vals[i].nil?
      bitmap[i / 8] |= (0x80 >> (i % 8))
    else
      bodies << encode_value(f[:type], vals[i]).byteslice(1..) # body, minus the presence tag
    end
  end
  bitmap.pack("C*").b + bodies
end

# Float value codec body (format.md code 12/13; spec/design/float.md §10): the IEEE bytes,
# big-endian, fixed width, no length prefix. Stored VERBATIM for every value except NaN — a -0.0
# keeps its sign bit (pack preserves it) and ±Inf/finite keep theirs — but a NaN is canonicalized
# to the single quiet pattern (0x7FF8…000 / 0x7FC00000), since a NaN's payload is core-specific and
# a stored NaN must be cross-core byte-identical. The -0→+0 collapse is a comparison/key concern,
# NOT applied here.
def encode_float64(f)
  return [0x7FF8000000000000].pack("Q>") if f.nan?

  [f].pack("G") # IEEE 754 double, big-endian
end

def encode_float32(f)
  return [0x7FC00000].pack("N") if f.nan?

  [f].pack("g") # IEEE 754 single, big-endian
end

# Parse a decimal STRING ("[-]int[.frac]") into (neg, scale, coefficient). The coefficient is a
# Ruby integer (arbitrary precision); scale is the fractional digit count. No negative zero.
def parse_decimal(s)
  neg = s.start_with?("-")
  body = neg ? s[1..] : s
  int, frac = body.split(".", 2)
  frac ||= ""
  coeff = (int + frac).to_i # leading zeros are harmless to_i
  { neg: neg && coeff != 0, scale: frac.length, coeff: coeff }
end

# Render (neg, scale, coefficient) to the canonical decimal string (spec/design/decimal.md §6).
def render_decimal(neg, scale, coeff)
  digits = coeff.to_s # "0" for zero, no leading zeros
  sign = neg ? "-" : ""
  return sign + digits if scale.zero?

  digits = digits.rjust(scale + 1, "0")
  point = digits.length - scale
  "#{sign}#{digits[0...point]}.#{digits[point..]}"
end

# Decimal value codec body (format.md): flags (bit0 sign), u16 scale, u16 ndigits, then that
# many big-endian base-10^4 coefficient groups, most-significant first. Zero carries no groups.
def encode_decimal(s)
  d = parse_decimal(s)
  groups = []
  c = d[:coeff]
  while c.positive?
    groups.unshift(c % 10_000)
    c /= 10_000
  end
  [d[:neg] ? 1 : 0].pack("C") + u16(d[:scale]) + u16(groups.size) + groups.map { |g| u16(g) }.join
end

# --- encoding (reference serializer) ----------------------------------------

# The primary-key member ordinals in KEY order (v5): an explicit pk_order when the fixture
# declares one (key order != declaration order), else the pk-flagged columns in declaration
# order. [] = no PK (synthetic rowid keys).
def pk_order(table)
  table[:pk_order] || table[:columns].each_index.select { |i| table[:columns][i][:pk] }
end

def table_entry_bytes(table, root_data_page, index_roots, row_count)
  out = +"".b
  out << u16(table[:name].bytesize) << table[:name].b
  out << u16(table[:columns].size)
  table[:columns].each do |c|
    out << u16(c[:name].bytesize) << c[:name].b
    if c[:domain]
      out << domain_column_bytes(c)
      next
    end
    # A composite column (v9): type_code 14, flags, then the type NAME in the typmod slot
    # (spec/design/composite.md §3). A composite DEFAULT is always an expression default (v44, flags
    # bit3): its expr-text follows the type name. Bit2 (a constant default) is never set.
    # An enum column (v57) takes the composite column's layout with type_code 21 (enum.md §4).
    if composite_fields(c[:type]) || enum_labels(c[:type])
      out << [enum_labels(c[:type]) ? 21 : 14].pack("C")
      cflags = c[:not_null] ? 0b10 : 0
      cflags |= 0b1000 if c[:default_expr]
      # bit7 is_generated (v55): the generation expression takes the expr-text slot.
      cflags |= 0b1000_1000 if c[:generated]
      out << [cflags].pack("C")
      out << u16(c[:type].bytesize) << c[:type].b
      text = c[:default_expr] || c[:generated]
      out << u16(text.bytesize) << text.b if text
      out << generated_flags_bytes(c)
      next
    end
    # An array column (v10): type_code 15, flags, then the element-type descriptor
    # (spec/design/array.md §3). A DEFAULT is always an expression default (v92, bit3): its text
    # follows the element descriptor, in the slot a generation expression takes. A text[] column with a non-C collation sets bit6 has_collation (v36) and appends the name after the
    # element descriptor.
    if (elem = array_elem(c[:type]))
      out << [15].pack("C")
      aflags = c[:not_null] ? 0b10 : 0
      aflags |= 0b100_0000 if c[:collation]
      # bit7 is_generated + bit3 (v55): the generation text follows the element descriptor. bit0
      # generated_virtual (v62).
      aflags |= 0b1000_1000 if c[:generated]
      aflags |= 0b1000 if c[:default_expr]
      aflags |= 0b1 if c[:virtual]
      out << [aflags].pack("C")
      push_array_element_type(out, elem, c)
      atext = c[:default_expr] || c[:generated]
      out << u16(atext.bytesize) << atext.b if atext
      out << generated_flags_bytes(c)
      out << u16(c[:collation].bytesize) << c[:collation].b if c[:collation]
      next
    end
    # A range column (v15): type_code 17, flags, then the element-type descriptor — one scalar
    # code (spec/design/ranges.md §3), then an expression default's text (v92, bit3).
    if (relem = range_elem(c[:type]))
      out << [17].pack("C")
      rflags = c[:not_null] ? 0b10 : 0
      # bit7 is_generated + bit3 (v55): the generation text follows the element descriptor. bit0
      # generated_virtual (v62).
      rflags |= 0b1000_1000 if c[:generated]
      rflags |= 0b1000 if c[:default_expr]
      rflags |= 0b1 if c[:virtual]
      out << [rflags].pack("C")
      out << scalar_ref(relem) # the element's reference, no typmod (v74)
      rtext = c[:default_expr] || c[:generated]
      out << u16(rtext.bytesize) << rtext.b if rtext
      out << generated_flags_bytes(c)
      next
    end
    # A scalar column (v74): code 26, flags, then the rest of its type reference — u16 directory
    # index ‖ i32 typmod — for a preloaded and a host type alike (format.md *Type reference*). A host
    # column's constant default (v68) is in its class's value codec: c[:type] is the erased class type.
    ref = c[:host] && !array_elem(c[:type]) ? host_ref(c[:host]) : scalar_ref(c[:type], c)
    out << ref.byteslice(0, 1)
    has_default = c[:default] != :none
    has_default_expr = !c[:default_expr].nil?
    # bit0 (primary_key through v4) is RETIRED in v5 — the pk ordinal list below is the
    # single authority; the bit is reserved, written 0 (format.md).
    flags = 0
    flags |= 0b10 if c[:not_null]
    flags |= 0b100 if has_default
    # bit3 default_is_expr (v8) — mutually exclusive with bit2 (format.md).
    flags |= 0b1000 if has_default_expr
    # bit4 is_identity + bit5 identity_always (v15) — an IDENTITY column (sequences.md §13). An
    # identity column also carries not_null (bit1) + the nextval expression default (bit3).
    if c[:identity]
      flags |= 0b1_0000
      flags |= 0b10_0000 if c[:identity] == :always
    end
    # bit6 has_collation (v17) — a text column with a non-C effective collation (collation.md §5);
    # the name is appended last.
    flags |= 0b100_0000 if c[:collation]
    # bit7 is_generated (v55) — a generated column, always with bit3 (generated-columns.md §9); bit0
    # generated_virtual (v62) — a virtual one, only with bit7.
    flags |= 0b1000_1000 if c[:generated]
    flags |= 0b1 if c[:virtual]
    out << [flags].pack("C")
    out << ref.byteslice(1..) # u16 index ‖ i32 typmod
    # A column with a constant DEFAULT (flags bit2) appends its pre-evaluated default value via
    # the same value codec rows use — AFTER the typmod, presence-gated. A DEFAULT NULL is one
    # 0x01. An EXPRESSION default (flags bit3, v8) instead appends its expr-text (u16 length +
    # UTF-8) there, the same token rendering a CHECK uses — bit2/bit3 are exclusive.
    if has_default
      out << encode_value(c[:type], c[:default])
    elsif has_default_expr
      out << u16(c[:default_expr].bytesize) << c[:default_expr].b
    elsif c[:generated]
      out << u16(c[:generated].bytesize) << c[:generated].b
    end
    out << generated_flags_bytes(c)
    # The effective collation name (v17, flags bit6) — last in the per-column entry (collation.md §5).
    out << u16(c[:collation].bytesize) << c[:collation].b if c[:collation]
  end
  # The primary key (v5): count, then the member column ordinals in KEY order.
  pk = pk_order(table)
  out << u16(pk.size)
  pk.each { |i| out << u16(i) }
  # CHECK constraints (v4): count, then (name, expression text) per check, in the catalog's
  # evaluation order — ascending byte order of the lowercased name (constraints.md §4.4/§4.5).
  checks = table[:checks] || []
  out << u16(checks.size)
  checks.each do |ck|
    out << u16(ck[:name].bytesize) << ck[:name].b
    out << u16(ck[:expr].bytesize) << ck[:expr].b
    # v35: check_flags (bit0 has_host_deps), then the dependency list when bit0 is set.
    check_deps = ck[:host_deps] || []
    out << [check_deps.empty? ? 0 : 1].pack("C")
    write_host_deps(out, check_deps) unless check_deps.empty?
  end
  # Secondary indexes (v5): count, then per index the name, key-column ordinals (index-key
  # order), the v6 flags byte (bit0 unique — indexes.md §8), and the index tree's root
  # page — in ascending lowercased-name order (indexes.md).
  indexes = table[:indexes] || []
  out << u16(indexes.size)
  indexes.each_with_index do |ix, k|
    out << u16(ix[:name].bytesize) << ix[:name].b
    out << u16(ix[:cols].size)
    # Each key element is a column ordinal (u16) OR, for an EXPRESSION key (v26 — indexes.md §6),
    # the 0xFFFF sentinel + u16 length + canonical text. A fixture writes an expression element as
    # a Hash `{ expr: "<canonical text>" }`.
    ix[:cols].each do |c|
      if c.is_a?(Hash)
        out << u16(0xFFFF)
        out << u16(c[:expr].bytesize) << c[:expr].b
      else
        out << u16(c)
      end
    end
    # index_flags: bit0 unique (v6), bit1 has_predicate (v27 — a partial index, indexes.md §9),
    # bit2 has_host_deps (v31 — a host-function index dependency, extensibility.md §8.1).
    host_deps = ix[:host_deps] || []
    timezone_deps = ix[:timezone_deps]
    has_timezone_deps = timezone_deps && (timezone_deps[:dynamic] || !timezone_deps[:zones].empty?)
    orders = index_orders(ix)
    has_key_options = orders.any? { |o| o != [false, false] }
    opclass_deps = ix[:forged_opclasses] || index_opclass_deps(table, ix)
    # bit5 is_constraint (v50 — the unique index backs a UNIQUE constraint, constraints.md §5.5).
    out << [(ix[:unique] ? 1 : 0) | (ix[:predicate] ? 2 : 0) | (host_deps.empty? ? 0 : 4) | (has_timezone_deps ? 8 : 0) |
            (has_key_options ? 16 : 0) | (ix[:constraint] ? 32 : 0) | (opclass_deps.empty? ? 0 : 64)].pack("C")

    # v13: index_kind byte (0 = btree, 1 = GIN); v20: 2 = GiST (gist.md §8).
    out << [ix[:forged_kind] || { "gin" => 1, "gist" => 2 }.fetch(ix[:kind], 0)].pack("C")
    # v90: one result descriptor per GiST expression, skipping column keys.
    if ix[:kind] == "gist"
      ix[:cols].each do |key|
        next unless key.is_a?(Hash)

        if (elem = range_elem(key[:type]))
          out << [17].pack("C") << scalar_ref(elem)
        else
          out << (key[:host] ? host_ref(key[:host].merge(typmod: nil)) : scalar_ref(key[:type]))
        end
      end
    end
    out << ptr(index_roots[k]) if index_roots # v56: the roots live in the table state entry
    # v27: a partial index's predicate canonical text (u16 len + UTF-8) after index_kind.
    out << u16(ix[:predicate].bytesize) << ix[:predicate].b if ix[:predicate]
    # v31: the host-function dependency list (extensibility.md §8.1) after the predicate — only when
    # bit2 is set. Already in ascending (name, arg-type codes) order (a fixture writes them sorted).
    write_host_deps(out, host_deps) unless host_deps.empty?
    if has_timezone_deps
      out << [timezone_deps[:dynamic] ? 1 : 0].pack("C") << u16(timezone_deps[:zones].size)
      timezone_deps[:zones].each do |dep|
        out << u16(dep[:name].bytesize) << dep[:name].b
        out << u16(dep[:version].bytesize) << dep[:version].b
        out << u32(dep[:checksum])
      end
    end
    # v46: one key-option byte per element (bit0 desc, bit1 nulls_first) — only when bit4 is set.
    orders.each { |desc, nf| out << [(desc ? 1 : 0) | (nf ? 2 : 0)].pack("C") } if has_key_options
    # v86: the host opclass dependencies (bit6), last.
    unless opclass_deps.empty?
      out << u16(opclass_deps.size)
      opclass_deps.each do |d|
        out << host_ref(d[:type].merge(typmod: nil))
        out << u16(d[:opclass].bytesize) << d[:opclass].b
        out << u16(d[:component].bytesize) << d[:component].b
        out << u32(d[:version])
      end
    end
  end
  # Foreign keys (v11): count, then per FK the name, the local-column ordinals (into THIS table,
  # list order), the referenced table name, the referenced-column ordinals (into the PARENT
  # table, list order), and the actions byte (v30: bits 0-2 on_delete, bits 3-5 on_update; 0 = NO
  # ACTION, 1 = RESTRICT, 2 = CASCADE, 3 = SET NULL, 4 = SET DEFAULT; v40: bit 6 match_full). In
  # ascending name byte order (constraints.md §6.9). An FK owns no B-tree, so no root page.
  fks = table[:fks] || []
  out << u16(fks.size)
  fks.each do |fk|
    out << u16(fk[:name].bytesize) << fk[:name].b
    out << u16(fk[:local].size)
    fk[:local].each { |i| out << u16(i) }
    out << u16(fk[:ref_table].bytesize) << fk[:ref_table].b
    out << u16(fk[:ref].size)
    fk[:ref].each { |i| out << u16(i) }
    out << [fk[:actions] || 0].pack("C")
  end
  # EXCLUDE constraints (v21): count, then per exclusion the name, the backing GiST index name, and
  # the (column ordinal u16, operator strategy u8) element vector (&& = 0, = 1), in ascending
  # lowercased-name order (spec/design/gist.md §7/§8). The backing index is stored like any GiST
  # index (in the index list above); this entry layers the operator vector the probe needs.
  exclusions = table[:exclusions] || []
  out << u16(exclusions.size)
  exclusions.each do |ex|
    out << u16(ex[:name].bytesize) << ex[:name].b
    out << u16(ex[:index].bytesize) << ex[:index].b
    out << u16(ex[:elements].size)
    ex[:elements].each do |col, op|
      if op.is_a?(Hash)
        # v87: a host opclass's operator — code 2 ‖ u16 symbol ‖ the right operand's type reference.
        out << u16(col) << [2].pack("C") << u16(op[:host].bytesize) << op[:host].b << host_ref(op[:right].merge(typmod: nil))
      else
        out << u16(col) << [{ "&&" => 0, "=" => 1 }.fetch(op)].pack("C")
      end
    end
  end
  return out if root_data_page.nil? # v56: a table definition entry carries no state

  out << ptr(root_data_page)
  raise "row_count must fit nonnegative i64" unless row_count.between?(0, (1 << 63) - 1)
  raise "root_data_page/row_count invariant violated" unless root_data_page.zero? == row_count.zero?

  out << [row_count].pack("q>")
  out
end

# --- v56: the catalog tree (format.md *Catalog*) ----------------------------------------------------
#
# The catalog is a table-shaped B+tree: a record's key is the entry's key, used as it is, and its one
# value column is the entry's body (a `bytea`, never NULL). The encoders above still build the v55
# entry (name first); a v56 body is that entry without the fields its key carries.
CAT_DATABASE = 0
CAT_TYPE = 1
CAT_SEQUENCE = 2
CAT_COLLATION = 3
CAT_TABLE = 4
CAT_STATE = 5
CAT_STATS = 6
CAT_VIEW = 7
CAT_ENUM = 8
CAT_DOMAIN = 9
CAT_TYPEDIR = 10
CAT_FUNCTION = 11
CAT_OPERATOR = 12
CAT_AGGREGATE = 13
CAT_CAST = 14
CATALOG_TABLE = { name: "\x00catalog", catalog: true, columns: [{ name: "body", type: "bytea" }] }.freeze

# group ‖ name_key ‖ suffix: name_key is the text-terminated-escape key of the name's bytes
# (encoding.md §2.4); the database entry has neither a name nor a suffix.
def cat_key(group, name = nil, suffix = "".b)
  [group].pack("C") + (name ? enc_terminated(name.b) : "".b) + suffix
end

# A function entry's key name (v76): the name and its argument types' spellings, comma-separated.
def function_key_name(f) = "#{f[:name]}(#{f[:params].map { |p| p[:type] }.join(',')})"

# A function entry's BODY (format.md *Function entry*, v76).
def function_entry_body(f)
  str = ->(t) { u16(t.bytesize) + t.b }
  out = str.(f[:name]) + u16(f[:params].size)
  f[:params].each do |p|
    out << [(p[:variadic] ? 1 : 0) | (p[:name] ? 2 : 0) | (p[:default] ? 4 : 0)].pack("C")
    out << str.(p[:name]) if p[:name]
    out << str.(p[:type])
    out << str.(p[:default]) if p[:default]
  end
  out << str.(f[:result])
  case f[:returns]
  when nil then out << [0].pack("C")
  when :setof then out << [1].pack("C")
  when :window then out << [3].pack("C")
  else
    out << [2].pack("C") << u16(f[:returns].size)
    f[:returns].each { |n, t| out << str.(n) << str.(t) }
  end
  out << str.(f[:kernel]) << u32(f[:version])
end

# Decode a function entry (inverse of function_entry_body), validating it as a reader must: no unknown
# flag bits, no empty parameter name, and a key that is the definition's.
def decode_function_entry(key_name, buf)
  pos = 0
  str = lambda do
    lb, pos = take(buf, pos, 2)
    t, pos = take(buf, pos, lb.unpack1("n"))
    t.dup.force_encoding("UTF-8")
  end
  name = str.()
  cb, pos = take(buf, pos, 2)
  params = Array.new(cb.unpack1("n")) do
    fb, pos = take(buf, pos, 1)
    flags = fb.getbyte(0)
    raise "a function parameter has unknown flag bits" unless (flags & ~7).zero?

    pname = flags & 2 != 0 ? str.() : nil
    raise "a function parameter's name is empty" if pname == ""

    type = str.()
    { name: pname, type: type, variadic: flags & 1 != 0, default: flags & 4 != 0 ? str.() : nil }
  end
  f = { name: name, params: params, result: str.() }
  rb, pos = take(buf, pos, 1)
  case rb.getbyte(0)
  when 0
    raise "a function entry has no result type" if f[:result].empty?

    f[:returns] = nil
  when 1
    raise "a function entry has no result type" if f[:result].empty?

    f[:returns] = :setof
  when 3
    raise "a function entry has no result type" if f[:result].empty?

    f[:returns] = :window
  when 2
    raise "a RETURNS TABLE function entry names a result type" unless f[:result].empty?

    nb, pos = take(buf, pos, 2)
    raise "a RETURNS TABLE function entry has no column" if nb.unpack1("n").zero?

    f[:returns] = Array.new(nb.unpack1("n")) do
      cname = str.()
      raise "a RETURNS TABLE column's name is empty" if cname.empty?

      [cname, str.()]
    end
  else
    raise "a function entry's returns byte is unknown"
  end
  f[:kernel] = str.()
  vb, pos = take(buf, pos, 4)
  f[:version] = vb.unpack1("N")
  raise "trailing bytes in a function entry" unless pos == buf.bytesize
  raise "a function entry's key is not its definition's" unless function_key_name(f).b == key_name.b

  f
end

# A definition's catalog group, key name and body (v76 functions, v77 operators, aggregates and casts).
def def_group(d) = { operator: CAT_OPERATOR, aggregate: CAT_AGGREGATE, cast: CAT_CAST }.fetch(d[:kind], CAT_FUNCTION)

def def_key_name(d)
  case d[:kind]
  when :operator then "#{d[:name]}(#{d[:left]},#{d[:right]})"
  when :aggregate then "#{d[:name]}(#{d[:args].join(',')})"
  when :cast then "#{d[:source]},#{d[:target]}"
  else function_key_name(d)
  end
end

def def_entry_body(d)
  str = ->(t) { u16((t || "").bytesize) + (t || "").b }
  case d[:kind]
  when :operator
    str.(d[:name]) + str.(d[:left]) + str.(d[:right]) + str.(d[:function]) + str.(d[:commutator]) +
      str.(d[:negator]) + [d[:restrict]].pack("C")
  when :aggregate
    out = str.(d[:name]) + u16(d[:args].size)
    d[:args].each { |a| out << str.(a) }
    out << str.(d[:sfunc]) << str.(d[:stype]) << str.(d[:finalfunc])
    return out << [128].pack("C") << str.(d[:kernel]) if d[:kernel]

    flags = (d[:initcond] ? 1 : 0) | (d[:moving] ? 2 : 0) | (d[:minitcond] ? 4 : 0) | (d[:combinefunc] ? 8 : 0) |
            (d[:direct] ? 16 : 0) | (d[:hypothetical] ? 32 : 0) | (d[:finalextra] ? 64 : 0)
    out << [flags].pack("C")
    out << u32(d[:initcond].bytesize) << d[:initcond].b if d[:initcond]
    d[:moving]&.each { |m| out << str.(m) }
    out << u32(d[:minitcond].bytesize) << d[:minitcond].b if d[:minitcond]
    out << str.(d[:combinefunc]) if d[:combinefunc]
    out << u16(d[:direct]) if d[:direct]
    out
  when :cast
    str.(d[:source]) + str.(d[:target]) + str.(d[:function]) + [d[:context]].pack("C")
  else function_entry_body(d)
  end
end

# Decode an operator, aggregate or cast entry (inverse of def_entry_body), validating it as a reader
# must: no unknown flag bits or codes, no empty required field, no trailing bytes, and a key that is
# the definition's.
def decode_def_entry(group, key_name, buf)
  pos = 0
  str = lambda do
    lb, pos = take(buf, pos, 2)
    t, pos = take(buf, pos, lb.unpack1("n"))
    t.dup.force_encoding("UTF-8")
  end
  opt = ->(t) { t.empty? ? nil : t }
  byte = lambda do
    b, pos = take(buf, pos, 1)
    b.getbyte(0)
  end
  d = case group
      when CAT_OPERATOR
        o = odef(str.(), opt.(str.()), str.(), str.(), commutator: opt.(str.()), negator: opt.(str.()))
        o[:restrict] = byte.()
        raise "an operator entry's selectivity class is unknown" if o[:restrict] > 2
        raise "an operator entry has an empty field" if o[:name].empty? || o[:right].empty? || o[:function].empty?

        o
      when CAT_AGGREGATE
        name = str.()
        cb, pos = take(buf, pos, 2)
        args = Array.new(cb.unpack1("n")) { str.() }
        a = adef(name, args, str.(), str.(), finalfunc: opt.(str.()))
        flags = byte.()
        if flags & 128 != 0
          # v82: a kernel aggregate, the kernel's name its only part.
          raise "a kernel aggregate entry has another part" unless flags == 128 && a[:sfunc].empty? &&
                                                                  a[:stype].empty? && a[:finalfunc].nil?

          a[:sfunc] = a[:stype] = nil
          a[:kernel] = str.()
          raise "an aggregate entry has an empty name or kernel" if name.empty? || a[:kernel].empty?
          raise "trailing bytes in a definition entry" unless pos == buf.bytesize
          raise "a definition entry's key is not its definition's" unless def_key_name(a).b == key_name.b

          return a
        end
        raise "an aggregate entry has a moving initial condition without a moving implementation" if flags & 4 != 0 && flags & 2 == 0

        long = lambda do
          lb, pos = take(buf, pos, 4)
          t, pos = take(buf, pos, lb.unpack1("N"))
          t.dup.force_encoding("UTF-8")
        end
        a[:initcond] = long.() if flags & 1 != 0
        if flags & 2 != 0
          m = Array.new(4) { str.() }
          raise "an aggregate entry has an empty moving field" if m[0..2].any?(&:empty?)

          a[:moving] = [m[0], m[1], m[2], opt.(m[3])]
        end
        a[:minitcond] = long.() if flags & 4 != 0
        if flags & 8 != 0
          a[:combinefunc] = str.()
          raise "an aggregate entry has an empty combine function" if a[:combinefunc].empty?
        end
        a[:hypothetical] = flags & 32 != 0
        a[:finalextra] = flags & 64 != 0
        if flags & 16 != 0
          db, pos = take(buf, pos, 2)
          a[:direct] = db.unpack1("n")
          raise "an ordered-set aggregate entry has no aggregated argument" unless a[:direct] < args.size
          raise "an ordered-set aggregate entry has a moving implementation" if a[:moving]
        end
        if a[:hypothetical]
          nagg = args.size - (a[:direct] || 0)
          ok = a[:direct] && a[:direct] >= nagg && args[a[:direct] - nagg, nagg] == args[a[:direct], nagg]
          raise "a hypothetical-set aggregate entry's direct arguments do not match its aggregated arguments" unless ok
        end
        raise "an aggregate entry has an empty field" if name.empty? || a[:sfunc].empty? || a[:stype].empty?

        a
      else
        c = cdef(str.(), str.(), str.())
        c[:context] = byte.()
        raise "a cast entry's context is unknown" if c[:context] > 2

        c
      end
  raise "trailing bytes in a definition entry" unless pos == buf.bytesize
  raise "a definition entry's key is not its definition's" unless def_key_name(d).b == key_name.b

  d
end

# A v55 entry that leads with `u16 name_len ‖ name`, without them.
def strip_entry_name(entry) = entry.byteslice((2 + entry.unpack1("n"))..)

# A table state entry's body: root_data_page, row_count, then one index_root_page per index of the
# definition, in the definition's index order. No count: it is the definition's.
def table_state_body(root_data_page, row_count, index_roots)
  raise "row_count must fit nonnegative i64" unless row_count.between?(0, (1 << 63) - 1)
  raise "root_data_page/row_count invariant violated" unless root_data_page.zero? == row_count.zero?

  ptr(root_data_page) + [row_count].pack("q>") + index_roots.map { |r| ptr(r) }.join.b
end

# One v55 statistics entry (entry_kind 4, stats_kind, table name, column ordinal, then an item's
# ordinal) as a v56 [key, body]: the key carries all of those, item_ordinal 0 for a summary.
def statistics_record(entry)
  kind = entry.getbyte(1)
  nl = entry.byteslice(2, 2).unpack1("n")
  name = entry.byteslice(4, nl)
  pos = 4 + nl
  column = entry.byteslice(pos, 2)
  pos += 2
  ordinal = u16(0)
  unless kind.zero?
    ordinal = entry.byteslice(pos, 2)
    pos += 2
  end
  [cat_key(CAT_STATS, name, column + [kind].pack("C") + ordinal), entry.byteslice(pos..)]
end

# Every entry of a catalog as [key, body], in ascending key order. `tables` are in name order with
# `root_data` / `index_roots` parallel to them. `forge: :drop_types` leaves the composite types out
# (the malformed_missing_type forgery). The type directory (v74, group 10) is the set of scalar types the
# entries reference, so the entries are encoded twice: once collecting the directory, once writing each
# reference's index into it.
def catalog_records(types, sequences, collations, tables, root_data, index_roots, views, forge: nil, functions: [])
  $tdir = TypeDirectory.new
  catalog_entry_records(types, sequences, collations, tables, root_data, index_roots, views, forge: forge)
  dir = $tdir.build!
  recs = catalog_entry_records(types, sequences, collations, tables, root_data, index_roots, views, forge: forge) + dir
  functions.each { |f| recs << [cat_key(def_group(f), def_key_name(f)), def_entry_body(f)] }
  recs.sort_by!(&:first)
  recs.each_cons(2) { |a, b| raise "duplicate catalog key #{a[0].unpack1('H*')}" if a[0] == b[0] }
  recs
ensure
  $tdir = nil
end

def catalog_entry_records(types, sequences, collations, tables, root_data, index_roots, views, forge: nil)
  recs = [[cat_key(CAT_DATABASE), "".b]]
  unless forge == :drop_types
    types.each do |ct|
      recs << if ct[:labels]
                [cat_key(CAT_ENUM, ct[:name]), enum_type_entry_body(ct)]
              elsif ct[:domain]
                [cat_key(CAT_DOMAIN, ct[:name]), domain_entry_body(ct)]
              else
                [cat_key(CAT_TYPE, ct[:name]), strip_entry_name(composite_type_entry_bytes(ct))]
              end
    end
  end
  sequences.each { |sq| recs << [cat_key(CAT_SEQUENCE, sq[:name]), strip_entry_name(sequence_entry_bytes(sq))] }
  collations.each do |c|
    e = collation_entry_bytes(c) # flags, then the name
    recs << [cat_key(CAT_COLLATION, c[:name]), e.byteslice(0, 1) + strip_entry_name(e.byteslice(1..))]
  end
  tables.each_with_index do |t, ti|
    recs << [cat_key(CAT_TABLE, t[:name]), strip_entry_name(table_entry_bytes(t, nil, nil, nil))]
    roots = index_roots[ti]
    roots = [roots.first, roots.first] if forge == :gist_shared_root
    recs << [cat_key(CAT_STATE, t[:name]),
             table_state_body(root_data[ti], t[:row_count] || t[:rows].length, roots)]
    statistics_entries(t).each { |e| recs << statistics_record(e) }
  end
  views.each { |v| recs << [cat_key(CAT_VIEW, v[:name]), strip_entry_name(view_entry_bytes(v))] }
  recs
end

# The catalog tree of a from-scratch image: every entry put in ascending key order into an empty tree
# (format.md *Catalog*, "A from-scratch image"), serialized post-order from `next_index` like any
# table's tree. Returns [root page, next free index].
def serialize_catalog(records, next_index, cap, pages)
  pairs = records.map do |key, body|
    forms, comps, size = plan_record(CATALOG_TABLE, key, [body], cap)
    [key, { key: key, row: [body], table: CATALOG_TABLE, forms: forms, comps: comps, size: size }]
  end
  serialize_tree(build_tree(pairs, cap), next_index, cap, pages)
end

# Serialize one table's v29 kind-4 column-statistics groups. The caller already emits tables in name
# order; columns are sorted here, and each group is summary, MCV ordinals, then histogram ordinals.
def statistics_entries(table)
  table_statistics(table).sort_by { |s| s[:column] }.flat_map do |s|
    col = table[:columns].fetch(s[:column])
    distribution = !s[:distinct_count].nil?
    summary = +"\x04\x00".b
    summary << u16(table[:name].bytesize) << table[:name].b << u16(s[:column])
    terms = s[:terms]
    summary << [(s[:stale] ? 1 : 0) | (distribution ? 2 : 0) | (terms ? 4 : 0)].pack("C")
    summary << [s[:analyzed_rows], s[:null_count], s[:width_sum], s[:distinct_count] || 0].pack("q>q>q>q>")
    summary << u32(s[:sample_rows]) << u32(s[:sample_nonnull_rows])
    summary << u16(s[:mcv].size) << u16(s[:histogram].size)
    summary << [terms[:occurrences], terms[:untracked_rows]].pack("q>q>") << u16(terms[:entries].size) if terms
    out = [summary]
    s[:mcv].each_with_index do |(value, frequency), ordinal|
      encoded = encode_value(col[:type], value)
      item = +"\x04\x01".b
      item << u16(table[:name].bytesize) << table[:name].b << u16(s[:column])
      item << u16(ordinal) << u32(frequency) << u16(encoded.bytesize) << encoded
      out << item
    end
    s[:histogram].each_with_index do |value, ordinal|
      encoded = encode_value(col[:type], value)
      item = +"\x04\x02".b
      item << u16(table[:name].bytesize) << table[:name].b << u16(s[:column])
      item << u16(ordinal) << u16(encoded.bytesize) << encoded
      out << item
    end
    (terms ? terms[:entries] : []).each_with_index do |(term, rows), ordinal|
      item = +"\x04\x03".b
      item << u16(table[:name].bytesize) << table[:name].b << u16(s[:column])
      item << u16(ordinal) << [rows].pack("q>") << u16(term.bytesize) << term.b
      out << item
    end
    out
  end
end

# A table's statistics facts: written out, or (term_statistics_columns) derived from its rows.
def table_statistics(table)
  table[:statistics] || (table[:term_statistics_columns] || []).map { |c| term_column_statistics(table, c) }
end

# The GIN-admitted array element types (gin.md §1, §3): every key scalar, jsonb, an enum, a keyable
# composite, and a host element of any class — which a decoded catalog has erased to its class's type
# (erase_host_member), so a generic bytes(n) is admitted too. With jsonb, the term-eligible column
# types (statistics.md §4.5).
GIN_ELEMENT_TYPES = %w[i16 i32 i64 boolean uuid date time timestamp timestamptz f32 f64 interval text bpchar
                       bytea decimal jsonb].freeze
def gin_element_admitted?(elem)
  return false if elem.nil?
  return true if GIN_ELEMENT_TYPES.include?(elem) || bytes_n_width(elem) || enum_labels(elem)

  (fields = composite_fields(elem)) ? fields.all? { |f| key_member?(f) } : false
end

# Whether a composite field is a key type (composite.md §6, encoding.md §2.15): a key scalar (not json,
# jsonb or jsonpath), a range, an enum, a scalar- or enum-element array, a keyable composite, or a
# comparable host type.
def key_member?(field)
  return field[:host][:kind] != HOST_KIND_NOT_COMPARABLE if field[:host]

  type = field[:type]
  return key_scalar?(array_elem(type)) if array_elem(type)
  return true if range_elem(type)

  (fields = composite_fields(type)) ? fields.all? { |f| key_member?(f) } : key_scalar?(type)
end

# A scalar (or enum) with a key encoding: every one but json, jsonb and jsonpath.
def key_scalar?(type) = !composite_fields(type) && !%w[json jsonb jsonpath].include?(type)

def term_eligible?(type) = type == "jsonb" || gin_element_admitted?(array_elem(type))

# One value's GIN term set (gin.md §4): distinct terms in ascending byte order; NULL has none.
def gin_value_terms(type, value)
  return [] if value.nil?
  return gin_jsonb_terms(value).map(&:b).uniq.sort if type == "jsonb"

  elems = value.is_a?(Hash) ? value[:elements] : value
  elems.compact.map { |e| gin_element_term(array_elem(type), e).b }.uniq.sort
end

TERM_BUCKET_WIDTH = 10_000
TERM_ENTRIES = 100

# A column's GIN term facts (statistics.md §4.5), computed independently of the cores: lossy counting
# over every row's term set, rows in storage-key order, bucket width 10,000; the 100 most common
# terms by descending count then ascending bytes; the untracked-row bound.
def term_statistics(table, column)
  type = table[:columns][column][:type]
  occurrences = 0
  entries = {}
  pruned = false
  oversized = false
  table_entries(table).each do |_key, row|
    gin_value_terms(type, row[column]).each do |term|
      occurrences += 1
      bucket = (occurrences + TERM_BUCKET_WIDTH - 1) / TERM_BUCKET_WIDTH
      if term.bytesize > 128
        oversized = true
      elsif entries.key?(term)
        entries[term][0] += 1
      else
        entries[term] = [1, bucket - 1]
      end
      next unless (occurrences % TERM_BUCKET_WIDTH).zero?

      before = entries.size
      entries.reject! { |_, (count, delta)| count + delta <= bucket }
      pruned ||= entries.size != before
    end
  end
  ranked = entries.map { |term, (count, _)| [term, count] }.sort_by { |term, count| [-count, term] }
  untracked = 0
  untracked = [untracked, ranked[TERM_ENTRIES][1]].max if ranked.size > TERM_ENTRIES
  untracked = [untracked, (occurrences + TERM_BUCKET_WIDTH - 1) / TERM_BUCKET_WIDTH].max if pruned
  untracked = [untracked, 1].max if oversized
  { occurrences: occurrences, untracked_rows: untracked, entries: ranked.first(TERM_ENTRIES) }
end

# A term-eligible column's complete v42 statistics fact, derived from the rows (statistics.md §4):
# every row is sampled (the fixture is under 30,000 rows), the width is the value-body length, and
# array / jsonb columns are distribution-ineligible (no NDV, MCV, or histogram).
def term_column_statistics(table, column)
  type = table[:columns][column][:type]
  values = table_entries(table).map { |_key, row| row[column] }
  nonnull = values.compact
  { column: column, stale: false, analyzed_rows: values.size, null_count: values.size - nonnull.size,
    width_sum: nonnull.sum { |v| encode_value(type, v).bytesize - 1 }, distinct_count: nil,
    sample_rows: values.size, sample_nonnull_rows: nonnull.size, mcv: [], histogram: [],
    terms: term_statistics(table, column) }
end

# Serialize a composite-type catalog entry's BODY (after the entry_kind=1 byte), v9: name, field
# count, then per field — name, type code, [type name when code 14 (nested composite), the element
# descriptor when code 15 (array, v10) or 17 (range, v41)], flags
# (bit0 not_null), [decimal typmod when code 6] (format.md *Composite-type entry*).
def composite_type_entry_bytes(ct)
  out = +"".b
  out << u16(ct[:name].bytesize) << ct[:name].b
  out << u16(ct[:fields].size)
  ct[:fields].each do |f|
    out << u16(f[:name].bytesize) << f[:name].b
    if f[:domain]
      # A domain-typed field (v58): code 22 + name (15 first for an array of a domain), then the
      # flags; the domain carries any typmod.
      out << [15].pack("C") if f[:domain].end_with?("[]")
      dn = f[:domain].delete_suffix("[]")
      out << [22].pack("C") << u16(dn.bytesize) << dn.b
      out << [f[:not_null] ? 1 : 0].pack("C")
      next
    end
    if (elem = array_elem(f[:type]))
      # An array-typed field (spec/design/array.md §12): type_code 15 + the inline element-type
      # descriptor (§3), before the flags byte — mirroring where a nested-composite name sits.
      out << [15].pack("C")
      push_array_element_type(out, elem, f)
    elsif f[:host]
      out << host_ref(f[:host]) # a host field (v67)
    elsif (relem = range_elem(f[:type]))
      # A range-typed field (v41, composite.md §3): code 17 + the element's reference (ranges.md §3),
      # before the flags byte. A range takes no typmod.
      out << [17].pack("C") << scalar_ref(relem)
    elsif preloaded_types.key?(f[:type])
      out << scalar_ref(f[:type], f) # the field's reference carries its typmod (v74)
    elsif enum_labels(f[:type])
      out << [21].pack("C") << u16(f[:type].bytesize) << f[:type].b # an enum field (v57), by name
    else
      out << [14].pack("C") << u16(f[:type].bytesize) << f[:type].b # nested composite, by name
    end
    out << [f[:not_null] ? 1 : 0].pack("C")
  end
  out
end

# An enum-type entry's BODY (format.md *Enum-type entry*, v57): label_count u32, then per label in
# sort-key order label_len u8 ‖ label ‖ sort_key_len u8 ‖ sort key. The name is the key's.
def enum_type_entry_body(et)
  out = +"".b
  out << u32(et[:labels].size)
  et[:labels].each do |label, key|
    out << [label.bytesize].pack("C") << label.b << [key.bytesize].pack("C") << key.b
  end
  out
end

# Decode an enum-type entry (inverse of enum_type_entry_body), validating it as a reader must: each
# label at most 63 bytes of UTF-8 and unique, each key well formed (1..255 bytes, 01..FF, last not 01)
# and the keys strictly ascending.
def decode_enum_type_entry(name, buf, pos)
  cb, pos = take(buf, pos, 4)
  labels = []
  cb.unpack1("N").times do
    lb, pos = take(buf, pos, 1)
    raise "enum label longer than 63 bytes" if lb.getbyte(0) > 63

    label, pos = take(buf, pos, lb.getbyte(0))
    label = label.dup.force_encoding("UTF-8")
    raise "enum label is not valid UTF-8" unless label.valid_encoding?

    kb, pos = take(buf, pos, 1)
    key, pos = take(buf, pos, kb.getbyte(0))
    raise "malformed enum sort key" if key.empty? || key.bytes.include?(0) || key.getbyte(-1) == 0x01
    raise "enum sort keys are not strictly ascending" if labels.any? && (labels.last[1] <=> key) != -1
    raise "duplicate enum label" if labels.any? { |l, _| l == label }

    labels << [label, key.b]
  end
  [{ name: name.dup.force_encoding("UTF-8"), labels: labels }, pos]
end

# Serialize a sequence catalog entry's BODY (after the entry_kind=2 byte): name, then six fixed i64
# fields (big-endian two's-complement, no sign-flip — `q>`) and a flags byte (bit0 cycle, bit1
# is_called, bit2 has_owner — v13). When has_owner, the flags byte is followed by the owner reference
# — owner table name (u16 len + bytes) then owner column ordinal (u16); a non-owned sequence writes
# nothing after the flags byte (spec/design/sequences.md §3/§12, format.md *Sequence entry*).
def sequence_entry_bytes(s)
  out = +"".b
  out << u16(s[:name].bytesize) << s[:name].b
  out << [s[:increment]].pack("q>")
  out << [s[:min_value]].pack("q>")
  out << [s[:max_value]].pack("q>")
  out << [s[:start]].pack("q>")
  out << [s[:cache]].pack("q>")
  out << [s[:last_value]].pack("q>")
  flags = 0
  flags |= 0b1 if s[:cycle]
  flags |= 0b10 if s[:is_called]
  flags |= 0b100 if s[:owned_by]
  out << [flags].pack("C")
  if (o = s[:owned_by])
    out << u16(o[0].bytesize) << o[0].b
    out << u16(o[1])
  end
  out
end

# Serialize a view catalog entry's BODY (after the entry_kind=5 byte, v38 — format.md *View entry*):
# the name; the output columns, each its name then (v48) a flags byte (bit0 has_default) and, when
# set, the default's text (u32 length + canonical text); the definition (u32 length + canonical token
# text); the dependency list in (name, kind) byte order — per dependency a kind byte (0 table, 1 view,
# v48: 2 sequence, 3 composite type), the name, and a table's referenced column names in byte order
# (none for any other kind); (v39) the check_option byte; (v48) the view flags byte (bit0
# security_barrier, bit1 security_invoker).
def view_entry_bytes(v)
  str = ->(x) { u16(x.bytesize) + x.b }
  out = str.(v[:name])
  out << u16(v[:columns].size)
  defaults = v[:defaults] || {}
  v[:columns].each do |c|
    out << str.(c)
    d = defaults[c]
    if d
      out << [1].pack("C") << u32(d.bytesize) << d.b
    else
      out << [0].pack("C")
    end
  end
  out << u32(v[:definition].bytesize) << v[:definition].b
  deps = v[:deps].sort_by { |d| [d[:name].b, d[:kind]] }
  out << u16(deps.size)
  deps.each do |d|
    out << [d[:kind]].pack("C") << str.(d[:name])
    cols = d[:columns].sort
    out << u16(cols.size)
    cols.each { |c| out << str.(c) }
  end
  out << [v[:check_option] || 0].pack("C")
  out << [(v[:security_barrier] ? 1 : 0) | (v[:security_invoker] ? 2 : 0) |
          (v[:materialized] ? 4 : 0) | (v[:populated] ? 8 : 0)].pack("C")
  out.b
end

# Decode a view catalog entry's body (inverse of view_entry_bytes); the caller consumed the
# entry_kind byte.
def decode_view_entry(buf, pos)
  name, pos = take_str(buf, pos)
  ncols, pos = take(buf, pos, 2)
  columns = []
  defaults = {}
  ncols.unpack1("n").times do
    c, pos = take_str(buf, pos)
    columns << c
    fb, pos = take(buf, pos, 1)
    case fb.getbyte(0)
    when 0 then nil
    when 1
      dl, pos = take(buf, pos, 4)
      d, pos = take(buf, pos, dl.unpack1("N"))
      defaults[c] = d.force_encoding("UTF-8")
    else raise "unknown view column flags"
    end
  end
  dl, pos = take(buf, pos, 4)
  definition, pos = take(buf, pos, dl.unpack1("N"))
  nd, pos = take(buf, pos, 2)
  deps = []
  nd.unpack1("n").times do
    kb, pos = take(buf, pos, 1)
    kind = kb.getbyte(0)
    raise "unknown view dependency kind" unless [0, 1, 2, 3].include?(kind)

    dname, pos = take_str(buf, pos)
    nc, pos = take(buf, pos, 2)
    cols = []
    nc.unpack1("n").times do
      c, pos = take_str(buf, pos)
      cols << c
    end
    raise "a non-table view dependency lists columns" if kind != 0 && !cols.empty?

    deps << { kind: kind, name: dname, columns: cols }
  end
  cb, pos = take(buf, pos, 1)
  check_option = cb.getbyte(0)
  raise "unknown view check_option" unless [0, 1, 2].include?(check_option)

  fl, pos = take(buf, pos, 1)
  flags = fl.getbyte(0)
  raise "unknown view flags" unless flags & ~15 == 0
  # v63: bit2 materialized, bit3 populated (only with bit2); a materialized view has no check option,
  # view option, or column default (materialized-views.md §5).
  raise "a populated view that is not materialized" if flags & 12 == 8
  if flags & 4 != 0
    raise "a materialized view with a check option" unless check_option.zero?
    raise "a materialized view with view options" unless flags & 3 == 0
    raise "a materialized view column with a default" unless defaults.empty?
  end

  [{ name: name, columns: columns, defaults: defaults, definition: definition.force_encoding("UTF-8"),
     deps: deps, check_option: check_option, security_barrier: flags & 1 != 0,
     security_invoker: flags & 2 != 0, materialized: flags & 4 != 0, populated: flags & 8 != 0 }, pos]
end

# The view content a fixture should decode to (name-sorted, dependencies and their columns sorted).
def expected_views(fx)
  (fx[:views] || []).sort_by { |v| v[:name] }.map do |v|
    { name: v[:name], columns: v[:columns], defaults: v[:defaults] || {}, definition: v[:definition],
      deps: v[:deps].sort_by { |d| [d[:name].b, d[:kind]] }
                    .map { |d| { kind: d[:kind], name: d[:name], columns: d[:columns].sort } },
      check_option: v[:check_option] || 0, security_barrier: v[:security_barrier] || false,
      security_invoker: v[:security_invoker] || false, materialized: v[:materialized] || false,
      populated: v[:populated] || false }
  end
end

# Serialize a collation reference entry's BODY (after its entry_kind = 3 byte, v18): a flags byte
# (bit0 is_default), then the metadata — name + unicode_version + cldr_version + description, each
# u16-len + UTF-8. NO table: it is vendored into the binary and resolved by name on open
# (spec/design/collation.md §2/§5/§9, format.md *Collation entry*).
def collation_entry_bytes(c)
  out = +"".b
  out << [c[:default] ? 0b1 : 0].pack("C")
  [c[:name], c[:unicode], c[:cldr], c[:desc]].each { |s| out << u16(s.bytesize) << s.b }
  out
end

# Decode a collation reference entry's body (inverse of collation_entry_bytes); the caller has
# consumed the entry_kind byte. Reads the metadata only — the table is not in the file.
def decode_collation_entry(buf, pos)
  fb, pos = take(buf, pos, 1)
  f = fb.getbyte(0)
  raise "reserved collation flag set" if (f & ~0b1) != 0

  name, pos = take_str(buf, pos)
  unicode, pos = take_str(buf, pos)
  cldr, pos = take_str(buf, pos)
  desc, pos = take_str(buf, pos)
  [{ name: name, default: (f & 0b1) != 0, unicode: unicode, cldr: cldr, desc: desc }, pos]
end

# (key, row) pairs in stored (encoded-key) order. PK tables key on the PK member columns —
# the key is the CONCATENATION of the members' encodings in KEY order (a composite
# PRIMARY KEY, ../design/encoding.md §2.3; a single-column key is the one-member case).
# A no-PK table keys on a synthetic i64 rowid = insertion index (executor.rs).
def table_entries(table)
  pk_idxs = pk_order(table)
  pairs = table[:rows].each_with_index.map do |row, i|
    key = if pk_idxs.empty?
            encode_int(8, i)
          else
            pk_idxs.map do |pi|
              key_body(table[:columns][pi][:type], row[pi], table[:columns][pi][:collation])
            end.join.b
          end
    [key, row]
  end
  pairs.sort_by { |key, _| key } # String#<=> is bytewise == memcmp order
end

# A secondary-index entry key (indexes.md §3): each indexed column as the encoding.md §2.2
# NULLABLE SLOT (0x00 + bare order-preserving bytes when present, the lone 0x01 for NULL —
# always tagged, even for a NOT NULL column), then the row's storage key as the suffix.
# An index's per-element [desc, nulls_first] orders (indexes.md §11): a fixture's `orders:` list of
# :asc / :desc / :asc_nulls_first / :desc_nulls_last symbols, default ASC NULLS LAST everywhere.
ORDER_SYMBOLS = { asc: [false, false], asc_nulls_first: [false, true],
                  desc: [true, true], desc_nulls_last: [true, false] }.freeze

def index_orders(ix)
  ix[:cols].each_index.map { |i| ORDER_SYMBOLS.fetch((ix[:orders] || [])[i] || :asc) }
end

# The encoding.md §2.16 ordered slot tags: [present, null] per [desc, nulls_first].
def ordered_slot_tags(desc, nulls_first)
  { [false, false] => [0x00, 0x01], [false, true] => [0x01, 0x00],
    [true, true] => [0xFF, 0xFE], [true, false] => [0xFE, 0xFF] }.fetch([desc, nulls_first])
end

def index_entry_key(table, ix, storage_key, row)
  out = +"".b
  orders = index_orders(ix)
  ix[:cols].each_with_index do |ci, i|
    desc, nulls_first = orders[i]
    present, null = ordered_slot_tags(desc, nulls_first)
    if ci.is_a?(Hash)
      # An expression element (indexes.md §1): its value and type from the stored text.
      type, v = expr_key_value(table, ci[:expr], row)
    else
      type = table[:columns][ci][:type]
      v = row[ci]
    end
    if v.nil?
      out << [null].pack("C")
    else
      out << [present].pack("C")
      # A fixture may force a non-collation ("C" / byte-order) key encoding for an index over a
      # COLLATE-annotated column via `key_collation: "C"`, to author a version-SKEWED index whose
      # stored order is deliberately WRONG for the loaded collation (the skew read-safety regression
      # fixture, spec/design/collation.md §12/§14). Absent the override, the index keys use the
      # column's frozen collation, as every other fixture does.
      coll = ix.key?(:key_collation) ? ix[:key_collation] : (ci.is_a?(Hash) ? nil : table[:columns][ci][:collation])
      coll = nil if coll == "C"
      hkey = !ci.is_a?(Hash) && (h = table[:columns][ci][:host]) && HOST_KEYS[h[:name]]
      body = hkey ? enc_terminated(hkey.call(v)) : key_body(type, v, coll)
      # A DESC element's body is bitwise inverted (§2.16).
      body = body.bytes.map { |b| b ^ 0xFF }.pack("C*") if desc
      out << body
    end
  end
  out << storage_key
  out
end

# An expression key element's [type, value]: a call of a host function the goldens register
# (HOST_FUNCTIONS) over host-typed columns is evaluated here, strictly (a NULL argument gives NULL);
# anything else by expr.rb.
def expr_key_value(table, text, row)
  ast = StoredExpr.parse(text)
  # The functional GiST golden uses the two-argument, bounded i32 range constructor.
  if ast[0] == :call && ast[1] == "i32range" && ast[2].size == 2
    args = ast[2].map { |a| StoredExpr.value_of(a, table[:columns], row) }
    raise StoredExpr::Unsupported, "i32range bounds" unless args.all? { |t, v| t == "i32" && v }

    lo, hi = args.map(&:last)
    raise StoredExpr::EvalError.new("22000", "range bounds reversed") if hi < lo

    return ["i32range", lo == hi ? :empty : rng(lo, hi)]
  end
  hf = ast[0] == :call && HOST_FUNCTIONS[ast[1]]
  return StoredExpr.value_of(ast, table[:columns], row) unless hf

  args = ast[2]
  raise StoredExpr::Unsupported, "#{ast[1]} arity" unless args.size == hf[:args].size
  values = args.each_with_index.map do |a, i|
    c = a[0] == :col && table[:columns].find { |col| col[:name] == a[1] }
    raise StoredExpr::Unsupported, "#{ast[1]} argument" unless c && c[:host] && c[:host][:name] == hf[:args][i] &&
                                                             !array_elem(c[:type])

    row[table[:columns].index(c)]
  end
  [hf[:result], values.any?(&:nil?) ? nil : hf[:fn].call(*values)]
end

# Whether a (partial) index holds `row` (indexes.md §9, gist.md §7.1): a fixture's `where:` lambda
# mirrors the index's SQL predicate, else the predicate text is evaluated (expr.rb); an index without
# one holds every row.
def index_admits?(table, ix, row)
  return ix[:where].call(row) if ix[:where]
  return true unless ix[:predicate]

  StoredExpr.filter?(StoredExpr.parse(ix[:predicate]), table[:columns], row)
end

# An index's (entry_key, record-plan) pairs in entry-key order. An index record has an EMPTY
# payload (key only — format.md "Index trees"), so its plan is trivially inline. `forged_empty: true`
# authors an index whose tree is empty although the table has rows: the stand-in for an index a newer
# jed maintained under text this reference cannot evaluate (unparsable_definitions.jed). A reader that
# wrongly trusts it loses rows.
def index_entries(table, ix)
  return [] if ix[:forged_empty]
  entries = table_entries(table).select { |_k, row| index_admits?(table, ix, row) }.map do |storage_key, row|
    key = index_entry_key(table, ix, storage_key, row)
    [key, { key: key, row: [], table: { columns: [] }, forms: [], comps: [], size: key.bytesize }]
  end
  # `insert_order: true`: the index existed before its table's rows, which arrived in storage-key
  # order, so its tree is the result of inserting the entries in that order (the tree shape is
  # order-sensitive — format.md "Fan-out"). Otherwise the entries arrive in ascending entry-key order.
  ix[:insert_order] ? entries : entries.sort_by { |key, _| key }
end

# A GIN index's (entry_key, record-plan) pairs in entry-key order (spec/design/gin.md §4): one
# entry per DISTINCT non-NULL array element — encode(element) ‖ storage_key, with NO presence tag
# (a term is never NULL) and an EMPTY payload. A NULL whole-value array and an empty array yield no
# entries (they appear in no posting list). Terms dedup by their ENCODED bytes, not Ruby value
# equality: a float term's key canonicalizes -0 → +0 and every NaN (encoding.md §2.8), so {-0,0} and
# {NaN,NaN} are one term each (Ruby's uniq would keep two distinct NaN objects).
#
# A MULTI-column GIN index (v47, gin.md §4.4) prefixes each column's terms with its 0-based key position
# as one byte: column_tag ‖ term ‖ storage_key. A single-column index has no tag.
#
# Since v47 the tree's records are POSTING RUNS (gin.md §4.5): each term's storage keys, ascending,
# packed greedily into run keys of at most GIN_RUN_MAX_BYTES (a run of one key may be longer). A run
# key is term ‖ last ‖ body ‖ u16 BE (codec | len(body)). v93 uses reverse unsigned differences
# for runs of multiple eight-byte keys. Other runs use front coding.
GIN_RUN_MAX_BYTES = 64

# The array_ops category byte (v64, gin.md §4): PostgreSQL's GinNullCategory. 0x01 (NULL key) and 0x03
# (NULL item) are reserved and never written.
GIN_CAT_NORM_KEY = "\x00".b.freeze
GIN_CAT_EMPTY_ITEM = "\x02".b.freeze

def gin_varint(v)
  out = "".b
  loop do
    byte = v & 0x7F
    v >>= 7
    return out << (v.zero? ? byte : byte | 0x80).chr if v.zero?

    out << (byte | 0x80).chr
  end
end

def gin_shared_prefix(a, b)
  n = 0
  n += 1 while n < a.bytesize && n < b.bytesize && a.getbyte(n) == b.getbyte(n)
  n
end

def gin_encode_run(term, keys)
  last = keys.last
  body = "".b
  if keys.size > 1 && keys.all? { |key| key.bytesize == 8 }
    high = last.unpack1("Q>")
    keys[0...-1].reverse_each do |key|
      low = key.unpack1("Q>")
      body << gin_varint(high - low)
      high = low
    end
    return term + last + body + u16(body.bytesize | 0x8000)
  end

  prev = last
  keys[0...-1].each do |k|
    shared = gin_shared_prefix(prev, k)
    body << gin_varint(shared) << gin_varint(k.bytesize - shared) << k.byteslice(shared..)
    prev = k
  end
  (term + last + body + [body.bytesize].pack("n")).b
end

def gin_pack_runs(term, keys)
  runs = []
  start = 0
  while start < keys.size
    stop = start + 1
    stop += 1 while stop < keys.size && gin_encode_run(term, keys[start..stop]).bytesize <= GIN_RUN_MAX_BYTES
    runs << gin_encode_run(term, keys[start...stop])
    start = stop
  end
  runs
end

# One column value's distinct GIN posting prefixes (gin.md §4), before any column tag: a jsonb
# document's flagged terms; for an array, v64's category byte 0x00 ‖ each distinct non-NULL element's
# key, or the empty item 0x02 alone when the array has no element at all. A NULL value, and an array
# of only NULL elements, carry none.
def gin_posting_prefixes(col_type, value, host = nil)
  return [] if value.nil?
  if host && !array_elem(col_type) && (gin_op = HOST_GIN_OPCLASSES[host[:name]])
    # v88: a host opclass's terms, each its first 128 bytes, terminated; no category byte.
    return gin_op[:extract].call(value).map { |t| enc_terminated(t.byteslice(0, GIN_JSONB_MAX_TERM_BYTES)) }.uniq
  end
  return gin_jsonb_terms(value).map(&:b).uniq if col_type == "jsonb"

  elems = value.is_a?(Hash) ? value[:elements] : value
  return [GIN_CAT_EMPTY_ITEM] if elems.empty?

  elems.compact.map { |e| (GIN_CAT_NORM_KEY + gin_element_term(array_elem(col_type), e)).b }.uniq
end

def gin_index_entries(table, ix)
  postings = Hash.new { |h, k| h[k] = [] }
  ix[:cols].each_with_index do |ci, pos|
    col_type = table[:columns][ci][:type]
    elem_type = array_elem(col_type)
    gin_op = (h = table[:columns][ci][:host]) && !elem_type ? HOST_GIN_OPCLASSES[h[:name]] : nil
    raise "a GIN index column must be an array, jsonb or a host type with a GIN opclass" unless elem_type || col_type == "jsonb" || gin_op
    tag = ix[:cols].size > 1 ? [pos].pack("C") : "".b
    table_entries(table).each do |storage_key, row|
      av = row[ci]
      gin_posting_prefixes(col_type, av, table[:columns][ci][:host]).each { |term| postings[(tag + term).b] << storage_key.b }
    end
  end
  postings.keys.sort.flat_map do |term|
    gin_pack_runs(term, postings[term].sort).map do |key|
      stop = key.bytesize - 2 - (key.byteslice(-2, 2).unpack1("n") & 0x7fff)
      [key, { key: key, separator: key.byteslice(0, stop), row: [], table: { columns: [] }, forms: [], comps: [], size: key.bytesize }]
    end
  end.sort_by { |key, _| key }
end

# An array_ops term (spec/design/gin.md §4/§4.2/§4.3): the element's key body, a text or bytea
# element's over its first 128 bytes (the C key — never a collation sort key; the cut is at a byte),
# and a decimal element's value-based key cut to its first 128 bytes.
def gin_element_term(elem_type, e)
  case elem_type
  when "text", "bytea" then enc_terminated(e.b.byteslice(0, GIN_JSONB_MAX_TERM_BYTES))
  when "decimal" then key_body(elem_type, e).byteslice(0, GIN_JSONB_MAX_TERM_BYTES)
  else key_body(elem_type, e)
  end
end

# GIN `jsonb_ops` index terms of a tagged jsonb node (spec/design/gin.md §2.1/§4.1): a KEY term
# (flag 0x01) per object key and per string array element (a top-level string included), a value
# term per other scalar — 0x02 null, 0x03 boolean (+ 0x00/0x01), 0x04 number, 0x05 string member
# value. A key/string body is text-terminated-escape over the UTF-8, a number body the same over its
# decimal-order-preserving key; a source over 128 bytes is cut to 128 and sets flag bit 0x10.
GIN_JSONB_MAX_TERM_BYTES = 128

def gin_jsonb_framed(flag, content)
  content = content.b
  if content.bytesize > GIN_JSONB_MAX_TERM_BYTES
    flag |= 0x10
    content = content.byteslice(0, GIN_JSONB_MAX_TERM_BYTES)
  end
  [flag].pack("C") + enc_terminated(content)
end

def gin_jsonb_scalar_term(node, as_key)
  case node[0]
  when :null then "\x02".b
  when :bool then node[1] ? "\x03\x01".b : "\x03\x00".b
  when :num then gin_jsonb_framed(0x04, encode_decimal_key(node[1]))
  when :str then gin_jsonb_framed(as_key ? 0x01 : 0x05, node[1])
  else raise "not a jsonb scalar #{node.inspect}"
  end
end

def gin_jsonb_container?(node) = %i[obj arr].include?(node[0])

def gin_jsonb_walk(node, out)
  case node[0]
  when :obj
    node[1].each do |k, v|
      out << gin_jsonb_framed(0x01, k)
      gin_jsonb_container?(v) ? gin_jsonb_walk(v, out) : out << gin_jsonb_scalar_term(v, false)
    end
  when :arr
    node[1].each do |e|
      gin_jsonb_container?(e) ? gin_jsonb_walk(e, out) : out << gin_jsonb_scalar_term(e, e[0] == :str)
    end
  end
end

# The document's deduplicated term set, in ascending byte order.
def gin_jsonb_terms(node)
  out = []
  if gin_jsonb_container?(node)
    gin_jsonb_walk(node, out)
  else
    out << gin_jsonb_scalar_term(node, node[0] == :str) # a raw scalar is a one-element array
  end
  out.uniq.sort
end

# --- GiST R-tree (spec/design/gist.md §3/§4.1) -------------------------------
#
# The persisted R-tree uses the canonical bulk order unless the fixture
# specifies single-row edits in storage-key order (ascending or descending).
# The latter preserve existing child slot order on equal interior bounds.
# A node is { leaf: true, entries: [[bound, skey], ...] } or
# { leaf: false, children: [[union_bound, child_node], ...] }; `bound`/`union_bound` are range values
# (:empty or a {lower:,upper:,lower_inc:,upper_inc:} hash) and `skey` is a binary storage key.

# A GiST opclass (gist.md §2/§5/§6): { kind: :range, elem: <subtype> } for `range_ops`, or
# { kind: :scalar, type: <scalar> } for the scalar `=` opclass (GX2). The opclass is the ONLY
# type-specific part; the tree machinery below is opclass-agnostic, dispatching on `op[:kind]`.
# The per-column opclasses of a GiST index (gist.md §7): one per indexed column — `range_ops` for a
# range column, the scalar `=` opclass otherwise. A single-column GX1/GX2 index has one; an EXCLUDE
# backing index one per WITH column.
# A GiST index's host opclass dependencies (v86, ../design/builtin-registration.md §7 step 7c): one
# per key column whose host type registers its own opclass, in key order — the type, the opclass's
# name, and its component and version (the type's unless HOST_GIST_OPCLASSES gives its own).
def index_opclass_deps(table, ix)
  if ix[:kind] == "gin"
    # v88: each key column of a host type with its own GIN opclass, in key order.
    return ix[:cols].filter_map do |ci|
      h = table[:columns][ci][:host]
      next unless h && !array_elem(table[:columns][ci][:type]) && (op = HOST_GIN_OPCLASSES[h[:name]])

      { type: h, opclass: op[:name], component: h[:component], version: h[:version] }
    end
  end
  return [] unless ix[:kind] == "gist"

  ix[:cols].filter_map do |ci|
    h = gist_key_type(table, ci)[:host]
    next unless h && h[:gist]

    op = HOST_GIST_OPCLASSES[h[:name]] or raise "host type #{h[:name]} has no GiST opclass"
    { type: h, opclass: op[:name], component: op[:component] || h[:component], version: op[:version] || h[:version] }
  end
end

def gist_key_type(table, key) = key.is_a?(Hash) ? key : table[:columns].fetch(key)

def gist_opclasses_for(table, ix)
  ix[:cols].map do |ci|
    descriptor = gist_key_type(table, ci)
    ct = descriptor[:type]
    if (h = descriptor[:host]) && h[:gist]
      # A host type's registered opclass (v67, host-types.md §7): the host's leaf key and union over
      # opaque bound bytes, ordered by those bytes.
      op = HOST_GIST_OPCLASSES[h[:name]] or raise "host type #{h[:name]} has no GiST opclass"
      { kind: :host, opclass: op }
    elsif (elem = range_elem(ct))
      { kind: :range, elem: elem }
    else
      { kind: :scalar, type: ct }
    end
  end
end

# One column's leaf component bound for value `v`: the range value itself (range opclass), or `[v, v]`
# over the order-preserving KEY encoding (scalar opclass — a leaf is the degenerate `[v, v]`, the
# bytes `key_body` produces, byte-comparable, gist.md §6).
def gist_comp_leaf(op, v)
  return v if op[:kind] == :range
  return op[:opclass][:leaf].call(v).b if op[:kind] == :host

  k = key_body(op[:type], v).b
  [k, k]
end

# One bound per key. Any NULL omits the row. The caller has tested the predicate first.
def gist_leaf_bound(table, ix, ops, row)
  ix[:cols].each_with_index.map do |key, i|
    v = if !key.is_a?(Hash)
          row[key]
        elsif ix[:expression_value]
          ix[:expression_value].call(row)
        else
          expr_key_value(table, key[:expr], row).last
        end
    return nil if v.nil?

    gist_comp_leaf(ops[i], v)
  end
end

# range_union (range.rs, strict = false) — the convex hull. `empty` contributes nothing; otherwise
# lower = the lesser lower bound, upper = the greater upper bound. GX1's range elements are the six
# discrete/continuous subtypes; this reference's GiST golden uses only FINITE, canonical `[)` i32
# ranges (so the bound comparison reduces to value min/max with the canonical inclusivity), matching
# the cores for that set. An infinite bound is not exercised by the golden (a defensive raise).
def gist_range_union(a, b)
  return b if a == :empty
  return a if b == :empty
  if [a[:lower], a[:upper], b[:lower], b[:upper]].any?(&:nil?) ||
     !(a[:lower_inc] && b[:lower_inc]) || a[:upper_inc] || b[:upper_inc]
    raise "GiST golden expects finite canonical [) ranges"
  end
  { lower: [a[:lower], b[:lower]].min, upper: [a[:upper], b[:upper]].max,
    lower_inc: true, upper_inc: false }
end

# union of two COMPONENT bounds: the convex hull for a range; componentwise [min(min), max(max)]
# (byte-wise, the order-preserving key order) for a scalar.
def gist_comp_union(op, a, b)
  return gist_range_union(a, b) if op[:kind] == :range
  return op[:opclass][:union].call(a, b).b if op[:kind] == :host

  amin, amax = a
  bmin, bmax = b
  [[amin, bmin].min, [amax, bmax].max]
end

# union of two TUPLE bounds — componentwise (one per indexed column).
def gist_union(ops, a, b)
  ops.each_index.map { |k| gist_comp_union(ops[k], a[k], b[k]) }
end

# Serialize a TUPLE bound to its self-delimiting bytes — the per-column components concatenated, each
# the range body (ranges) or `[min, max]` length-prefixed (scalars). For a single-column index this is
# exactly the one component's bytes (gist.md §4.1/§6).
def gist_encode_bound(ops, bound)
  out = +"".b
  ops.each_index do |k|
    op = ops[k]
    if op[:kind] == :range
      out << encode_range_body(op[:elem], bound[k])
    elsif op[:kind] == :host
      out << u16(bound[k].bytesize) << bound[k] # a host bound: u16 len ‖ bytes (host-types.md §7.1)
    else
      min, max = bound[k]
      out << u16(min.bytesize) << min << u16(max.bytesize) << max
    end
  end
  out
end

# The canonical total-order key for a TUPLE bound — the per-column sort keys concatenated, so the
# Array compares lexicographically over components (range_total_cmp = encode_range_key bytes for a
# range; the `[min, max]` key bytes for a scalar). `sort_by` appends the storage-key / subtree-min
# tiebreak uniformly.
def gist_sortkey(ops, bound)
  ops.each_index.flat_map do |k|
    case ops[k][:kind]
    when :range then [encode_range_key(ops[k][:elem], bound[k])]
    when :host then [bound[k]] # a host bound orders by its bytes
    else bound[k]
    end
  end
end

def gist_node_union(ops, node)
  bounds = node[:leaf] ? node[:entries].map { |b, _| b } : node[:children].map { |u, _| u }
  bounds.reduce { |acc, b| gist_union(ops, acc, b) }
end

# Canonical leaf order: (bound_total_cmp(bound), skey).
def gist_sort_leaf!(ops, entries)
  entries.sort_by! { |b, s| gist_sortkey(ops, b) + [s] }
end

# Slots order by bound. Equal bounds keep their order, which Ruby's sort does not promise by itself.
def gist_sort_children!(ops, children)
  ordered = children.each_with_index.sort_by { |(u, _), slot| gist_sortkey(ops, u) + [slot] }
  children.replace(ordered.map(&:first))
end

# A sort key whose order is reversed.
Descending = Struct.new(:key) do
  include Comparable
  def <=>(other) = other.key <=> key
end

# How well a child's cover takes a new entry in one column, the least rank best (gist.md §3): a cover
# that holds the entry already, then the tighter merged cover.
def gist_column_rank(op, cover, entry)
  merged = gist_comp_union(op, cover, entry)
  grows = merged == cover ? 0 : 1
  case op[:kind]
  when :range
    return [grows] if merged == :empty

    [grows, Descending.new(key_body(op[:elem], merged[:lower])), key_body(op[:elem], merged[:upper])]
  when :host then [grows, Descending.new(merged)]
  else [grows, Descending.new(merged[0]), merged[1]]
  end
end

# choose-subtree (penalty): the child whose columns rank best, in key order; ties take the higher slot.
def gist_choose_child(ops, children, bound)
  best = 0
  best_rank = nil
  children.each_with_index do |(u, _), i|
    rank = ops.each_index.map { |k| gist_column_rank(ops[k], u[k], bound[k]) }
    best, best_rank = i, rank if best_rank.nil? || (rank <=> best_rank) <= 0
  end
  best
end

def gist_entry_sizes(ops, node)
  if node[:leaf]
    node[:entries].map { |b, s| 4 + gist_encode_bound(ops, b).bytesize + s.bytesize }
  else
    node[:children].map { |u, _| 2 + gist_encode_bound(ops, u).bytesize + GIST_CHILD_PTR }
  end
end

# Divide an overfull node, in slot order, into nodes that fit (gist.md §4.1 "Split"). A right-edge edit
# and the bulk build fill each left node.
def gist_split(ops, cap, node, right_edge)
  key = node[:leaf] ? :entries : :children
  items = node[key]
  sizes = gist_entry_sizes(ops, node)
  parts = []
  until sizes.sum <= cap
    total = sizes.sum
    left = ->(m) { sizes.first(m).sum }
    cuts = (1...sizes.size)
    m = cuts.select { |c| left.(c) <= cap }.max
    unless right_edge
      m_min = cuts.find { |c| total - left.(c) <= cap } || m
      m_balanced = cuts.find { |c| 2 * left.(c) >= total } || m
      m = [[m_balanced, m_min].max, m].min
    end
    parts << { leaf: node[:leaf], key => items.first(m) }
    items = items.drop(m)
    sizes = sizes.drop(m)
  end
  parts << { leaf: node[:leaf], key => items }
end

def gist_children(ops, nodes) = nodes.map { |n| [gist_node_union(ops, n), n] }

# Put interiors over the nodes of one level until a single root is left.
def gist_root(ops, cap, nodes, bulk)
  while nodes.size > 1
    children = gist_children(ops, nodes)
    gist_sort_children!(ops, children)
    nodes = gist_split(ops, cap, { leaf: false, children: children }, bulk)
  end
  nodes.first
end

# Insert one entry; returns the node followed by any new right siblings. `edge`: the descent has taken
# the last slot of every node above.
def gist_insert_node(ops, cap, node, entry, edge)
  if node[:leaf]
    entries = node[:entries] + [entry]
    gist_sort_leaf!(ops, entries)
    return gist_split(ops, cap, { leaf: true, entries: entries }, edge && entries.last.equal?(entry))
  end
  children = node[:children].dup
  i = gist_choose_child(ops, children, entry.first)
  edge &&= i == children.size - 1
  children[i], *siblings = gist_children(ops, gist_insert_node(ops, cap, children[i][1], entry, edge))
  children.concat(siblings)
  gist_sort_children!(ops, children)
  edge &&= !siblings.empty? && children.last.equal?(siblings.last)
  gist_split(ops, cap, { leaf: false, children: children }, edge)
end

# The canonical bulk build, or a replay of single-entry edits (gist.md §4.1): `order` replays every entry
# in ascending or descending storage key order, `bulk_rows` all but the first that many.
def gist_build(ops, cap, entries, order, bulk_rows)
  entries.sort_by!(&:last)
  entries.reverse! if order == :descending
  bulk = entries.first(order ? 1 : (bulk_rows || entries.size))
  edits = entries.drop(bulk.size)
  gist_sort_leaf!(ops, bulk)
  root = gist_root(ops, cap, gist_split(ops, cap, { leaf: true, entries: bulk }, true), true)
  edits.each { |entry| root = gist_root(ops, cap, gist_insert_node(ops, cap, root, entry, true), false) }
  root
end

# Serialize the R-tree post-order into `pages` (children before parent, root last); returns
# [root_index, next_index]. Leaf entry: bound_len(u16) ‖ bound ‖ skey_len(u16) ‖ skey.
# Interior entry: bound_len(u16) ‖ union_bound ‖ child_page(u32). (gist.md §4.1)
def gist_serialize(ops, node, next_index, pages)
  if node[:leaf]
    payload = +"".b
    node[:entries].each do |bound, skey|
      b = gist_encode_bound(ops, bound)
      payload << u16(b.bytesize) << b << u16(skey.bytesize) << skey
    end
    index = next_index
    next_index += 1
    put_page(pages, index, PAGE_GIST_LEAF, node[:entries].size, payload, 0)
    [index, next_index]
  else
    child_indices = node[:children].map do |_, c|
      ci, next_index = gist_serialize(ops, c, next_index, pages)
      ci
    end
    payload = +"".b
    node[:children].each_with_index do |(u, _), i|
      b = gist_encode_bound(ops, u)
      payload << u16(b.bytesize) << b << ptr(child_indices[i])
    end
    index = next_index
    next_index += 1
    put_page(pages, index, PAGE_GIST_INTERIOR, node[:children].size, payload, 0)
    [index, next_index]
  end
end

# Build + serialize a GiST index's R-tree from a table's rows; returns [root_index, next_index].
# One leaf entry per row with NO NULL indexed column (any NULL → the row is not indexed, gist.md
# §4.1/§7). An empty index serializes nothing and returns root 0 (the empty-index convention).
def serialize_gist_index(table, ix, next_index, pages, ps)
  return [0, next_index] if ix[:forged_empty]

  ops = gist_opclasses_for(table, ix)
  entries = []
  table_entries(table).each do |storage_key, row|
    next unless index_admits?(table, ix, row)

    bound = gist_leaf_bound(table, ix, ops, row)
    entries << [bound, storage_key] if bound
  end
  return [0, next_index] if entries.empty?

  tree = gist_build(ops, gist_node_cap(ps), entries, table[:gist_insert_order], table[:gist_bulk_rows])
  gist_serialize(ops, tree, next_index, pages)
end

# A GiST index's leaf keys (bound ‖ skey), one per fully-non-NULL indexed row, sorted bytewise — the
# SET a round-trip read must reproduce (order-independent: the comparison sorts).
def gist_leaf_keys_sorted(table, ix)
  return [] if ix[:forged_empty]

  ops = gist_opclasses_for(table, ix)
  keys = []
  table_entries(table).each do |storage_key, row|
    next unless index_admits?(table, ix, row)

    bound = gist_leaf_bound(table, ix, ops, row)
    keys << (gist_encode_bound(ops, bound) + storage_key).b if bound
  end
  keys.sort
end

# Walk a persisted GiST R-tree (page types 5/6), returning its leaf keys (bound ‖ skey) — the
# inverse of serialize_gist_index for the round-trip read.
def read_gist_keys(image, ps, root_page, seen)
  keys = []
  walk = lambda do |idx|
    return if idx.zero?

    raise "repeated GiST page" unless seen.add?(idx)
    yield idx if block_given?
    pg = read_page(image, ps, idx)
    raise "a GiST node has no entries" if pg[:item_count].zero?

    case pg[:type]
    when PAGE_GIST_LEAF
      pos = 0
      pg[:item_count].times do
        bl, pos = take(pg[:payload], pos, 2)
        bound, pos = take(pg[:payload], pos, bl.unpack1("n"))
        sl, pos = take(pg[:payload], pos, 2)
        skey, pos = take(pg[:payload], pos, sl.unpack1("n"))
        keys << (bound + skey).b
      end
    when PAGE_GIST_INTERIOR
      children = []
      pos = 0
      pg[:item_count].times do
        bl, pos = take(pg[:payload], pos, 2)
        _bound, pos = take(pg[:payload], pos, bl.unpack1("n"))
        cp, pos = read_ptr(pg[:payload], pos)
        children << cp
      end
      children.each { |cp| walk.call(cp) }
    else
      raise "expected a GiST node page, got type #{pg[:type]}"
    end
  end
  walk.call(root_page)
  keys
end

# --- out-of-line large values (large-values.md §12) -------------------------

# A fixed-width `numeric(p,s)` column (v51) is not spillable: its value is a slot, not a codec body.
def spillable?(col)
  type = col[:type]
  return !fixed_decimal_width(col) if type == "decimal"

  %w[text bpchar bytea json jsonpath jsonb].include?(type) || container_type?(type)
end

# Whether a type's value body is a container's: an array, a range or a composite.
def container_type?(type) = !!(array_elem(type) || range_elem(type) || composite_fields(type))
# RECORD_MAX(K) = (C − max(12, 12+16K))/2 (format.md "Why the record cap"): the value is KEPT from
# v23 (bplus-reshape.md §4.2), re-derived leaf-only — the v52 worst-case two-record leaf overhead
# (all-variable with a key directory, 7+7K) stays under the reserve, and savings only lower a payload.
def record_max(cap, k) = [(cap - [12, 12 + 16 * k].max) / 2, 0].max

# The dense-slot width of a FIXED-WIDTH column's value body (format.md "Record"), or nil for
# a VARIABLE-WIDTH column (text/bytea/json/jsonb/composite/array/range and any decimal column that
# is not `numeric(p,s)` with p <= 18 — the spillable set).
# The class decides the column's plain (kind 0) leaf region shape: fixed regions are kind + null
# bitmap + dense untagged slots; variable regions are kind + a u16 end-offset value directory + the
# values' leaf bytes (NULL = a zero-length span). v52 adds the other region kinds (encode_leaf_region).
STORAGE_WIDTH = { "i16" => 2, "i32" => 4, "i64" => 8, "boolean" => 1, "uuid" => 16,
                  "timestamp" => 8, "timestamptz" => 8, "time" => 8, "date" => 4, "interval" => 16,
                  "f64" => 8, "f32" => 4 }.freeze
def fixed_width(col)
  return nil unless col[:type].is_a?(String)

  STORAGE_WIDTH[col[:type]] || bytes_n_width(col[:type]) || fixed_decimal_width(col)
end

# The slot width of a `numeric(p,s)` column with p <= 38 (format.md v51/v61 "Fixed-width column
# slot"): 2 bytes for p <= 4, 4 for p <= 9, 8 for p <= 18, 16 for p <= 38. nil for every other
# column — an unconstrained `numeric`, or p >= 39, keeps the variable-width decimal codec.
#
# A table column of a host type naming decimal_io (v89, `dec_pack`) declared with a typmod takes the same
# slot by the same rule over the typmod it packs (decimal_typmod).
def fixed_decimal_width(col)
  p, = decimal_typmod(col)
  return nil unless col[:type] == "decimal" && p && p.between?(1, 38)

  if p <= 4 then 2
  elsif p <= 9 then 4
  elsif p <= 18 then 8
  else 16
  end
end

# A decimal column's [precision, scale]: its own, or a decimal_io host use's packed typmod (v89).
def decimal_typmod(col)
  h = col[:host]
  return [col[:precision], col[:scale]] unless h && h[:dec_pack] && h[:typmod]

  [h[:typmod] >> 16, [h[:typmod] & 0xFFFF].pack("n").unpack1("s>")]
end

# A fixed-width decimal slot: the value's unscaled integer `value * 10^s` in the integer body of
# the slot's width (big-endian, sign bit flipped; 16 bytes = a 128-bit integer). The value must
# already be coerced to the column's scale: at most s fractional digits, and for a negative scale an
# integer multiple of 10^-s (a constrained column stores only coerced values).
def encode_fixed_decimal(col, s)
  d = parse_decimal(s)
  scale = decimal_typmod(col)[1] || 0
  raise "decimal #{s} has more than #{[scale, 0].max} fractional digits" if d[:scale] > [scale, 0].max

  u = if scale >= d[:scale]
        d[:coeff] * 10**(scale - d[:scale])
      else
        q, r = d[:coeff].divmod(10**(d[:scale] - scale))
        raise "decimal #{s} is not a multiple of 10^#{-scale}" unless r.zero?

        q
      end
  w = fixed_decimal_width(col)
  # A magnitude of 10^p or more still fits the slot's integer range: a typmod violation, which the
  # integrity fixtures build on purpose, never a different byte form.
  raise "decimal #{s} does not fit a #{w}-byte slot" if u >= (1 << (8 * w - 1))

  u = -u if d[:neg]
  be_bytes(u + (1 << (8 * w - 1)), w)
end

# Inverse of encode_fixed_decimal: the slot's unscaled integer `u` read as `u * 10^-s` at display
# scale max(s, 0) (v61: a negative scale reads the integer u * 10^|s|).
def decode_fixed_decimal(col, bytes)
  w = fixed_decimal_width(col)
  u = be_uint(bytes) - (1 << (8 * w - 1))
  scale = decimal_typmod(col)[1] || 0
  return render_decimal(u.negative?, scale, u.abs) if scale >= 0

  render_decimal(u.negative?, 0, u.abs * 10**-scale)
end

# --- the compact leaf (format.md v52 "Leaf node" / "Fan-out") ---------------
#
# Column types by the leaf forms they admit. A string column's inline value is the bare tag 0x05 and
# its bytes, and its region may be a dictionary (kind 2); a key-derivable primary-key column in the
# leading run of its key is elided; a fixed-key table tree stores its key length once; an offset
# column's region may be base plus offsets (kind 1); an integer-array column's may be packed (kind 4).
STRING_TYPES = %w[text bpchar bytea json jsonpath].freeze
KEY_DERIVABLE_TYPES = %w[i16 i32 i64 date time timestamp timestamptz boolean uuid].freeze
FIXED_KEY_TYPES = (KEY_DERIVABLE_TYPES + %w[f32 f64 interval]).freeze
OFFSET_TYPES = %w[i16 i32 i64 date time timestamp timestamptz].freeze
PACKED_ARRAY_WIDTH = { "i16[]" => 2, "i32[]" => 4, "i64[]" => 8, "date[]" => 4, "time[]" => 8,
                       "timestamp[]" => 8, "timestamptz[]" => 8 }.freeze
TAG_INLINE_BARE = 0x05
LEAF_FIXED_KEY = 1
LEAF_KEY_PREFIX = 2
REGION_PLAIN = 0
REGION_OFFSETS = 1
REGION_OFFSETS_EXC = 6 # base plus offsets with up to 16 values stored whole (format v54)
REGION_DICT = 2
REGION_PACKED = 4
REGION_BITS = 7 # a bool column, one bit per value (format v72)

# A table's columns as its leaves see them: copies, with `key_at` (the column's byte offset in the
# key) on every ELIDED column — the leading run of key-derivable members of the primary key, in key
# order (`pk` is the member ordinals in key order).
def leaf_columns(columns, pk)
  out = columns.map(&:dup)
  at = 0
  pk.each do |ci|
    c = out[ci]
    break unless c && (KEY_DERIVABLE_TYPES.include?(c[:type]) || bytes_n_width(c[:type]))

    c[:key_at] = at
    at += STORAGE_WIDTH[c[:type]] || bytes_n_width(c[:type])
  end
  out
end

LEAF_COLS_MEMO = {}.compare_by_identity
# The leaf columns of a fixture table ([] for an index tree, whose record plans carry no columns).
def leaf_table_cols(table)
  return [] if table[:columns].empty?

  LEAF_COLS_MEMO[table] ||= leaf_columns(table[:columns], pk_order(table))
end

# fixed_key (format.md "Leaf node"): a table tree whose keys all have one length — no primary key
# (the 8-byte rowid) or only fixed-width scalar key members. An index tree never has it.
def tree_fixed_key?(table)
  return false unless table[:name]
  return false if table[:catalog] # the catalog tree's keys are entry keys of many lengths

  pk_order(table).all? { |i| FIXED_KEY_TYPES.include?(table[:columns][i][:type]) || bytes_n_width(table[:columns][i][:type]) }
end

def string_col?(c) = STRING_TYPES.include?(c[:type])
# A fixed-width decimal slot of 2, 4 or 8 bytes is base-plus-offsets eligible; the 16-byte slot (v61)
# is always a plain region (format.md "Leaf node").
# A column hash's `forge_offsets:` (a malformed fixture only, never written to the catalog) makes the
# writer measure a 16-byte slot as if it were eligible, so the reader's refusal can be pinned.
def offset_col?(c) = !c[:key_at] && (OFFSET_TYPES.include?(c[:type]) || [2, 4, 8].include?(fixed_decimal_width(c)) ||
                                      (c[:forge_offsets] && fixed_decimal_width(c) == 16))
def packed_width(c) = c[:type].is_a?(String) ? PACKED_ARRAY_WIDTH[c[:type]] : nil
# A stored column of class bool (a host type of the class reads as `boolean`, erase_host_member; a domain
# over boolean as its base): its region is kind 7 from two records on (format.md "Leaf node").
def bits_col?(c) = !c[:key_at] && c[:type] == "boolean"

def be_uint(bytes) = bytes.each_byte.inject(0) { |a, b| (a << 8) | b }
def be_bytes(v, w) = (0...w).map { |i| (v >> (8 * (w - 1 - i))) & 0xFF }.pack("C*")

# leaf_overhead(N, cols): a leaf's payload beyond Σ record_size before the content-dependent savings
# (format.md "Page model") — the flags byte, the key directory (2N, or the 2-byte key length of a
# fixed-key tree), the column directory (2(K+1)), and per STORED region its kind byte plus the null
# bitmap (fixed-width) or the value directory (variable, 2N). An elided column adds nothing.
def leaf_overhead(n, cols, fixed_key)
  cols.sum(1 + (fixed_key ? 2 : 2 * n) + 2 * (cols.size + 1)) do |c|
    if c[:key_at] then 0
    elsif fixed_width(c) then 1 + (n + 7) / 8
    else 1 + 2 * n
    end
  end
end

# The shared key prefix a leaf stores (format.md "Leaf node" item 3): the longest common prefix of
# its smallest and largest key (its first and last — a forged leaf may hold them out of order),
# capped at 65535, stored exactly when N >= 2 and N·L > L + 2. "" when not stored.
def leaf_key_prefix(keys)
  n = keys.size
  return "".b if n < 2

  lo, hi = keys.minmax
  l = 0
  l += 1 while l < lo.bytesize && l < hi.bytesize && l < 0xFFFF && lo.getbyte(l) == hi.getbyte(l)
  n * l > l + 2 ? lo.byteslice(0, l) : "".b
end

# Kind 1 (base plus offsets) over a fixed-width region's slots (nil = NULL): [saving, base, bw].
def offset_width(d)
  if d.zero? then 0
  elsif d < (1 << 8) then 1
  elsif d < (1 << 16) then 2
  elsif d < (1 << 32) then 4
  else 8
  end
end

# The most values a kind 6 region stores whole (format.md "Leaf node").
PFOR_MAX_EXC = 16

# Kind 1 or kind 6 over a base-plus-offsets column's slots (nil = NULL): [saving, base, bw, exc]. exc
# is nil for kind 1, else the rows kind 6 stores whole, ascending. A kind 6 layout is a width narrower
# than kind 1's and a base among the present values; its exceptions are the present values outside
# [base, base + 2^(8·bw) − 1], at most 16. The least size (E + 1)·(w + 2) + N·bw wins, the narrower
# width and then the lower base on a tie, and kind 6 is taken only when it saves more than kind 1
# (format.md "Leaf node").
def offsets_plan(n, w, slots)
  present = slots.compact.map { |s| be_uint(s) }
  base = present.min || 0
  # Offsets are 0, 1, 2 or 4 bytes: a span needing 8 (only possible beside a forged 16-byte slot) has
  # no narrower width.
  bw = offset_width((present.max || 0) - base)
  bw = w if bw >= [w, 8].min
  saving = bw < w ? n * (w - bw) - (w + 1) : 0
  saving = [saving, 0].max
  sorted = present.sort
  best = nil
  [0, 1, 2, 4].each do |xbw|
    break if xbw >= bw

    r = xbw.zero? ? 0 : (1 << (8 * xbw)) - 1
    sorted.each_with_index do |b, j|
      next if j.positive? && sorted[j - 1] == b
      break if j > PFOR_MAX_EXC

      e = j + (sorted.size - (sorted.bsearch_index { |v| v > b + r } || sorted.size))
      next if e > PFOR_MAX_EXC

      size = (e + 1) * (w + 2) + n * xbw
      best = [size, xbw, b] if best.nil? || size < best[0]
    end
  end
  if best && n * w - best[0] > saving
    _, xbw, xb = best
    r = xbw.zero? ? 0 : (1 << (8 * xbw)) - 1
    rows = slots.each_index.select { |i| slots[i] && !be_uint(slots[i]).between?(xb, xb + r) }
    return [n * w - best[0], xb, xbw, rows]
  end
  [saving, base, bw, nil]
end

# Kind 2 (dictionary) over a string region's spans ("" = NULL): [saving, entries, codes]. Two values
# share an entry only when both are NULL or both inline-plain (0x05) with equal content; entries are
# in order of first use; `dup` is the bytes of the spans that repeat an earlier entry.
def dict_plan(n, spans)
  entries = []
  codes = []
  shared = {}
  null_at = nil
  dup = 0
  spans.each do |s|
    bare = !s.empty? && s.getbyte(0) == TAG_INLINE_BARE
    at = if s.empty? then null_at
         elsif bare then shared[s]
         end
    if at.nil?
      at = entries.size
      entries << s
      null_at = at if s.empty?
      shared[s] = at if bare
    else
      dup += s.bytesize
    end
    codes << at
  end
  d = entries.size
  saving = d <= 256 ? n - 2 - 2 * d + dup : 0
  [[saving, 0].max, entries, codes]
end

# Kind 4 (packed integer arrays) over an integer-array region's spans: [saving, counts, elements,
# base, bit width]. Saving 0 when any value is not NULL, the empty array, or an inline-plain array
# of one dimension, lower bound 1, no NULL element and 1..254 elements.
def packed_plan(n, w, spans)
  counts = []
  elems = []
  e = 0
  a = 0
  spans.each do |s|
    if s.empty?
      counts << 255
    elsif s == "\x00\x00\x00".b
      counts << 0
      e += 1
    else
      return [0] unless s.bytesize >= 11 && s.getbyte(0).zero? && s.getbyte(1) == 1 && s.getbyte(2).zero?

      m = s.byteslice(3, 4).unpack1("N")
      return [0] unless m.between?(1, 254) && s.byteslice(7, 4).unpack1("N") == 1 && s.bytesize == 11 + m * w

      counts << m
      a += 1
      m.times { |j| elems << be_uint(s.byteslice(11 + j * w, w)) }
    end
  end
  base = elems.min || 0
  b = ((elems.max || 0) - base).bit_length
  plain = 2 * n + 3 * e + 11 * a + elems.size * w
  typed = n + w + 1 + (elems.size * b + 7) / 8
  [[plain - typed, 0].max, counts, elems, base, b]
end

# One stored column region's bytes: the kind byte, then the kind's body. `vals[i]` is record i's
# slot (fixed-width) or leaf span (variable), nil for NULL. A region takes kind 1, 2, 4, 6 or 7 exactly
# when that kind applies to the column and its saving is positive.
def encode_leaf_region(c, n, vals, force: nil)
  plain = force == :plain
  if (w = fixed_width(c))
    bitmap = Array.new((n + 7) / 8, 0)
    vals.each_with_index { |v, i| bitmap[i / 8] |= (0x80 >> (i % 8)) if v.nil? }
    bitmap = bitmap.pack("C*")
    plain_bytes = [REGION_PLAIN].pack("C") + bitmap + vals.map { |v| v || ("\x00".b * w) }.join.b
    # Kind 7: the null bitmap, then a value bitmap (MSB-first, set = true; a NULL's bit and the padding
    # zero). saving = N − ceil(N/8), so every bool region of two or more records takes it.
    if bits_col?(c) && !plain && (saving = n - (n + 7) / 8).positive?
      bits = Array.new((n + 7) / 8, 0)
      vals.each_with_index { |v, i| bits[i / 8] |= (0x80 >> (i % 8)) if v && v.getbyte(0) != 0 }
      return [[REGION_BITS].pack("C") + bitmap + bits.pack("C*"), saving]
    end

    saving, base, bw, exc = offset_col?(c) && !plain ? offsets_plan(n, w, vals) : [0]
    if force == :offsets # forged: kind 1 whatever its saving
      present = vals.compact.map { |v| be_uint(v) }
      base = present.min || 0
      bw = offset_width((present.max || 0) - base)
      saving = 1
      exc = nil
    end
    return [plain_bytes, 0] unless saving.positive?

    if exc
      out = [REGION_OFFSETS_EXC].pack("C") + bitmap + be_bytes(base, w) + [bw, exc.size].pack("CC")
      exc.each { |row| out << u16(row) }
      exc.each { |row| out << vals[row] }
      vals.each_with_index { |v, i| out << be_bytes(v.nil? || exc.include?(i) ? 0 : be_uint(v) - base, bw) }
      return [out, saving]
    end

    out = [REGION_OFFSETS].pack("C") + bitmap + be_bytes(base, w) + [bw].pack("C")
    vals.each { |v| out << be_bytes(v.nil? ? 0 : be_uint(v) - base, bw) }
    [out, saving]
  else
    spans = vals.map { |v| v || "".b }
    off = 0
    plain_bytes = [REGION_PLAIN].pack("C") + spans.map { |s| u16(off += s.bytesize) }.join.b + spans.join.b
    return [plain_bytes, 0] if plain

    if string_col?(c)
      saving, entries, codes = dict_plan(n, spans)
      return [plain_bytes, 0] unless saving.positive?

      off = 0
      out = [REGION_DICT].pack("C") + u16(entries.size) + entries.map { |s| u16(off += s.bytesize) }.join.b +
            entries.join.b + codes.pack("C*")
      [out, saving]
    elsif (aw = packed_width(c))
      saving, counts, elems, base, b = packed_plan(n, aw, spans)
      return [plain_bytes, 0] unless saving.positive?

      bits = elems.inject(0) { |acc, x| (acc << b) | (x - base) }
      nbytes = (elems.size * b + 7) / 8
      bits <<= nbytes * 8 - elems.size * b # MSB-first, the last byte zero-padded
      out = [REGION_PACKED].pack("C") + counts.pack("C*") + be_bytes(base, aw) + [b].pack("C") + be_bytes(bits, nbytes)
      [out, saving]
    else
      [plain_bytes, 0]
    end
  end
end

# A v52 leaf payload (format.md "Leaf node") from its keys and per-column values (`vals[c][i]`: the
# slot or leaf span of record i, nil for NULL; ignored for an elided column): leaf flags | key
# length (fixed-key) | prefix length + prefix | key directory (no fixed key) | stored keys | column
# directory (K+1 absolute offsets) | the stored regions. Returns [payload, total saving].
# `forge` builds a leaf the writer never would (integrity fixtures only): `prefix_len:` stores that
# many bytes of the first key as the prefix, `plain:` lists column ordinals written as kind 0 and
# `offsets:` ordinals written as kind 1 (base plus offsets, whatever its saving).
def encode_leaf(cols, keys, vals, fixed_key, forge: nil)
  n = keys.size
  k = cols.size
  prefix = forge&.key?(:prefix_len) ? keys[0].byteslice(0, forge[:prefix_len]) : leaf_key_prefix(keys)
  p = prefix.bytesize
  saving = p.zero? ? 0 : n * p - p - 2
  out = [(fixed_key ? LEAF_FIXED_KEY : 0) | (p.zero? ? 0 : LEAF_KEY_PREFIX)].pack("C")
  if fixed_key
    len = keys[0].bytesize
    raise "a key's length is not its tree's fixed key length" unless len.positive? && keys.all? { |kb| kb.bytesize == len }
    raise "a fixed-key leaf's prefix is the whole key" unless p < len

    out << u16(len)
  end
  out << u16(p) << prefix unless p.zero?
  unless fixed_key
    off = 0
    keys.each { |kb| out << u16(off += kb.bytesize - p) }
  end
  keys.each { |kb| out << kb.byteslice(p..) }
  regions = cols.each_with_index.map do |c, ci|
    next "".b if c[:key_at] # an elided key column: an empty region

    force = (:plain if forge && (forge[:plain] || []).include?(ci)) ||
            (:offsets if forge && (forge[:offsets] || []).include?(ci))
    bytes, s = encode_leaf_region(c, n, vals[ci], force: force)
    saving += s
    bytes
  end
  cur = out.bytesize + 2 * (k + 1)
  starts = regions.map { |r| (cur += r.bytesize) - r.bytesize } << cur
  raise "leaf payload exceeds a u16 offset" if cur > 0xFFFF + 1

  starts.each { |s| out << u16(s) }
  regions.each { |r| out << r }
  [out, saving]
end

# The record_size contribution of one stored value (format.md "Record"): 0 for an elided column, the
# width for a fixed-width one (NULL included), the span's bytes for a variable-width one (0 for NULL).
def leaf_value_size(c, val)
  return 0 if c[:key_at]

  fixed_width(c) || (val.nil? ? 0 : val.bytesize)
end

# A leaf's payload size, measured by encoding it — and checked against the *Fan-out* formula
# `Σ record_size + leafOverhead(N, cols) − saving(leaf)`, so the two statements of the size in
# format.md are held to each other on every leaf this reference measures.
def leaf_payload_size(cols, keys, vals, fixed_key)
  payload, saving = encode_leaf(cols, keys, vals, fixed_key)
  n = keys.size
  records = keys.sum(&:bytesize) + cols.each_with_index.sum { |c, ci| (0...n).sum { |i| leaf_value_size(c, vals[ci][i]) } }
  formula = records + leaf_overhead(n, cols, fixed_key) - saving
  raise "leaf payload #{payload.bytesize} != formula #{formula}" unless payload.bytesize == formula

  payload.bytesize
end

# The leaf columns of a node's records ([] for an index tree).
def leaf_cols(node) = node[:recs].empty? ? [] : leaf_table_cols(node[:recs][0][:table])

# A fixed-width column's slot for a present value: the untagged inline body, or a fixed-width
# decimal's unscaled integer (v51).
def fixed_slot(c, v)
  fixed_decimal_width(c) ? encode_fixed_decimal(c, v) : encode_value(c[:type], v).byteslice(1..)
end

# An inline-plain value's leaf bytes: the bare tag 0x05 and the content for text / bytea / json (the
# value directory gives the length), the tagged value codec for every other variable-width type.
def leaf_inline(c, v)
  string_col?(c) ? [TAG_INLINE_BARE].pack("C") + v.b : encode_value(c[:type], v)
end

# A record plan's values as the size rules see them, per leaf column: the slot or leaf span of each
# stored value (nil for NULL), an external pointer standing in as zero bytes of its size (a
# pointer's bytes never decide a leaf's size — it is always its own dictionary entry).
def rec_measure_vals(rec)
  rec[:mvals] ||= begin
    cols = leaf_table_cols(rec[:table])
    vals = cols.each_with_index.map do |c, ci|
      v = rec[:row][ci]
      if c[:key_at] || v.nil? then nil
      elsif fixed_width(c) then fixed_slot(c, v)
      else
        case rec[:forms][ci]
        when :external then [TAG_EXTERNAL].pack("C") + "\x00".b * (EXTERNAL_PTR_LEN - 1 + tag_len)
        when :external_comp then [TAG_EXTERNAL_COMP].pack("C") + "\x00".b * (EXTERNAL_COMP_PTR_LEN - 1 + tag_len)
        when :inline_comp
          [TAG_INLINE_COMP].pack("C") + u32(value_payload(c[:type], v).bytesize) + u16(rec[:comps][ci].bytesize) + rec[:comps][ci]
        else leaf_inline(c, v)
        end
      end
    end
    size = rec[:key].bytesize + cols.each_with_index.sum { |c, ci| leaf_value_size(c, vals[ci]) }
    raise "record plan size #{rec[:size]} != record_size #{size}" unless size == rec[:size]

    vals
  end
end

# The payload size of a leaf holding these record plans.
def recs_payload_size(recs)
  table = recs[0][:table]
  cols = leaf_table_cols(table)
  mv = recs.map { |r| rec_measure_vals(r) }
  vals = cols.each_index.map { |ci| mv.map { |m| m[ci] } }
  leaf_payload_size(cols, recs.map { |r| r[:key] }, vals, tree_fixed_key?(table))
end

# A value's content payload P(v) — the bytes stored in the overflow chain when externalized: raw
# UTF-8 / raw bytes for text/bytea, the decimal body for decimal (large-values.md §12).
def value_payload(type, v)
  case type
  when "text", "bpchar", "bytea", "json", "jsonpath" then v.b
  when "decimal" then encode_decimal(v) # the body (no presence tag)
  when "jsonb" then encode_jsonb_body(v)
  else
    raise "only spillable values are externalized" unless container_type?(type)

    encode_value(type, v).byteslice(1..) # the body (no presence tag)
  end
end

# Decide each column's disposition for a record of a table (its leaf columns: an elided key column
# weighs nothing, an inline string 1 + len — v52): [forms, comps, on-disk record size], where
# forms[i] is :inline / :inline_comp / :external / :external_comp and comps[i] holds the LZ4
# block for a compressed form. Spill only when forced (record > RECORD_MAX); then COMPRESS the
# largest eligible values first (store-smaller rule), then EXTERNALIZE the largest remaining —
# both passes ties-by-column-index. Deterministic, mirrors the cores' plan_dispositions
# (large-values.md §12/§13; format.md "Large values").
def plan_record(table, key, row, cap)
  cols = leaf_table_cols(table)
  # Each column's inline-plain contribution to record_size (format.md "Record"): an elided key
  # column nothing; a fixed-width column always its width (NULL occupies a zero-filled slot); a
  # variable column 0 when NULL (a zero-length span) else its inline leaf bytes (v52: a text /
  # bytea / json value is the tag 0x05 and its content, 1 + len).
  inline = cols.each_with_index.map do |c, i|
    if c[:key_at]
      0
    elsif (w = fixed_width(c))
      w
    else
      row[i].nil? ? 0 : leaf_inline(c, row[i]).bytesize
    end
  end
  forms = Array.new(cols.size, :inline)
  comps = Array.new(cols.size)
  cur = inline.dup
  size = key.bytesize + inline.sum
  max = record_max(cap, cols.size)
  return [forms, comps, size] if size <= max

  # Pass 1 — compress (lz4.md): payload >= S_COMPRESS, largest inline-plain encoded size first,
  # ties by ascending index; adopt iff the encoded compressed form is strictly smaller.
  cand = (0...cols.size).select do |i|
    spillable?(cols[i]) && !row[i].nil? && value_payload(cols[i][:type], row[i]).bytesize >= S_COMPRESS
  end
  cand.sort_by! { |i| [-inline[i], i] }
  cand.each do |i|
    break if size <= max

    comp = LZ4.compress(value_payload(cols[i][:type], row[i]))
    next unless INLINE_COMP_OVERHEAD + comp.bytesize < inline[i]

    forms[i] = :inline_comp
    comps[i] = comp
    size += INLINE_COMP_OVERHEAD + comp.bytesize - cur[i]
    cur[i] = INLINE_COMP_OVERHEAD + comp.bytesize
  end
  return [forms, comps, size] if size <= max

  # Pass 2 — externalize: anything whose current encoded size beats its pointer, largest first.
  cand = (0...cols.size).select do |i|
    spillable?(cols[i]) &&
      cur[i] > (forms[i] == :inline_comp ? EXTERNAL_COMP_PTR_LEN : EXTERNAL_PTR_LEN) + tag_len
  end
  cand.sort_by! { |i| [-cur[i], i] }
  cand.each do |i|
    break if size <= max

    ptr = (forms[i] == :inline_comp ? EXTERNAL_COMP_PTR_LEN : EXTERNAL_PTR_LEN) + tag_len
    forms[i] = forms[i] == :inline_comp ? :external_comp : :external
    size += ptr - cur[i]
    cur[i] = ptr
  end
  [forms, comps, size]
end

# Write a payload across a chain of overflow pages (cap-byte slabs, in order), allocating each via
# `alloc` and linking with next_page (0 terminates). Returns the first page index for the pointer.
def write_overflow_chain(payload, cap, alloc, pages)
  slab_cap = cap - tag_len # an encrypted chain page leads with its successor's tag (encrypted.md §2)
  n = (payload.bytesize + slab_cap - 1) / slab_cap
  indices = Array.new(n) { alloc.call }
  # Sealed last page first, so each page binds its successor (encrypted.md §7).
  (n - 1).downto(0) do |j|
    slab = payload.byteslice(j * slab_cap, slab_cap)
    nxt = j + 1 < n ? indices[j + 1] : 0
    put_page(pages, indices[j], PAGE_OVERFLOW, slab.bytesize, slab, nxt)
  end
  indices[0]
end

# Emit one record's on-disk bytes (key_len | key | values), spilling external columns to overflow
# pages drawn via `alloc` (large-values.md §12/§13). `rec` is a plan hash
# { key:, row:, table:, forms:, comps: } from plan_record.
# One value's leaf bytes given its disposition: inline-plain is leaf_inline (v52: the bare 0x05 form
# for text / bytea / json, else the value codec); the large-value forms carry a pointer / inline block and allocate
# overflow chains via `alloc` (large-values.md §12/§13). `comp` is the LZ4 block for a compressed form.
def emit_value(c, v, form, comp, cap, alloc, pages)
  case form
  when :external
    payload = value_payload(c[:type], v)
    first = write_overflow_chain(payload, cap, alloc, pages)
    [TAG_EXTERNAL].pack("C") + u32(first) + u32(payload.bytesize) + tag_of(first)
  when :inline_comp
    payload = value_payload(c[:type], v)
    [TAG_INLINE_COMP].pack("C") + u32(payload.bytesize) + u16(comp.bytesize) + comp
  when :external_comp
    payload = value_payload(c[:type], v)
    first = write_overflow_chain(comp, cap, alloc, pages) # the chain carries the COMPRESSED block
    [TAG_EXTERNAL_COMP].pack("C") + u32(first) + u32(comp.bytesize) + u32(payload.bytesize) + tag_of(first)
  else
    leaf_inline(c, v)
  end
end

# Emit a v24 INTERIOR node payload (format.md "Interior node"): N+1 child pointers, an N-entry
# end-offset separator directory, then the separator key blob. Record-free.
def emit_interior(sep_keys, child_pages)
  out = +"".b
  child_pages.each { |cp| out << ptr(cp) }
  off = 0
  sep_keys.each { |k| off += k.bytesize; out << u32(off) }
  sep_keys.each { |k| out << k }
  out
end

# Emit a v52 leaf's payload (format.md "Leaf node"): values are produced in (record, column) order
# (so overflow chains allocate deterministically), then assembled column-major by encode_leaf. An
# elided key column stores nothing; the writer refuses a row whose key bytes differ from the value
# body it is not storing. `recs` are record plans.
def emit_leaf_pax(recs, cap, alloc, pages)
  table = recs[0][:table]
  cols = leaf_table_cols(table)
  vals = Array.new(cols.size) { [] }
  recs.each do |rec|
    cols.each_with_index do |c, ci|
      v = rec[:row][ci]
      vals[ci] <<
        if c[:key_at]
          body = v.nil? ? nil : encode_value(c[:type], v).byteslice(1..)
          unless body && rec[:key].byteslice(c[:key_at], body.bytesize) == body
            raise "a key column's value is not recoverable from its key"
          end

          nil
        elsif v.nil? then nil # a zero-filled slot / a zero-length span
        elsif fixed_width(c) then fixed_slot(c, v)
        else emit_value(c, v, rec[:forms][ci], rec[:comps][ci], cap, alloc, pages)
        end
    end
  end
  payload, = encode_leaf(cols, recs.map { |r| r[:key] }, vals, tree_fixed_key?(table))
  raise "emitted leaf differs in size from its measure" unless payload.bytesize == recs_payload_size(recs)

  payload
end

def pack(sizes, cap)
  groups = []
  cur = []
  used = 0
  sizes.each_with_index do |sz, i|
    raise "item of size #{sz} exceeds page capacity #{cap}" if sz > cap

    if !cur.empty? && used + sz > cap
      groups << cur
      cur = []
      used = 0
    end
    cur << i
    used += sz
  end
  groups << cur
  groups
end

# `live` defaults to every body page: a from-scratch image has no free list and no manifest.
def write_meta(image, ps, slot, page_size, txid, root, page_count, live = page_count - first_body)
  off = slot * ps
  image[off, ps] = "\x00".b * ps
  image[off, 4] = MAGIC
  image[off + 4, 2] = u16(VERSION)
  image[off + 8, 4] = u32(page_size)
  image[off + 12, 8] = u64(txid)
  image[off + 20, 4] = u32(root)
  image[off + 24, 4] = u32(page_count)
  image[off + 56, 4] = u32(live) # v34: the exact live page count
  if $enc
    # The encrypted meta (encrypted.md §6): suite and reserve, the catalog root's tag, then sealed.
    image.setbyte(off + 6, 1)
    image.setbyte(off + 7, RESERVE)
    image[off + 64, 16] = tag_of(root)
    image[off, ps] = seal_meta(image.byteslice(off, ps), slot)
    return
  end
  image[off + 32, 4] = u32(meta_crc(image.byteslice(off, ps)))
end

def write_page(image, ps, index, type, item_count, next_page, payload, flags: 0)
  off = index * ps
  image[off, 1] = [type].pack("C")
  image[off + 1, 1] = [flags].pack("C")
  image[off + 2, 2] = [stamp_of($stamp_txid)].pack("n") # v53: the page stamp, under the checksum
  image[off + 4, 4] = u32(item_count)
  image[off + 8, 4] = u32(next_page)
  image[off + PAGE_HEADER, payload.bytesize] = payload unless payload.empty?
  # The per-page checksum (v7) is computed last, over every byte but its own field at [12,16).
  image[off + 12, 4] = u32(page_crc(image.byteslice(off, ps)))
end

# --- size-driven B-tree (format.md "The per-table data B-tree") -------------
#
# Built the way the cores do: insert each (key, record) in ascending key order, splitting any
# node whose serialized payload exceeds the page capacity C. A node is a Hash
#   { keys: [binary-key, ...], recs: [record-bytes, ...], children: [node, ...] }
# A leaf has children == []; an interior has children.size == keys.size + 1. recs[i] is the full
# record bytes (key_len + key + values) for keys[i] — this B-tree stores a value with every key,
# separators included. Split point and the RECORD_MAX = C/2 cap mirror format.md exactly.

def node_leaf?(node) = node[:children].empty?

# A LEAF's `recs[i]` is the record PLAN for keys[i] — a hash { key:, row:, table:, forms:, comps:,
# size: } whose `size` is the on-disk (post-spill) record size (large-values.md §12). The tree
# splits on the leaf payload those plans give (v52: Σ size + overhead − the leaf's savings, measured
# by recs_payload_size); the actual pointer bytes (with allocated overflow pages) are emitted later by
# serialize_tree. An INTERIOR node has no recs (v24) — its payload is the separators themselves.
def node_payload(node)
  if node_leaf?(node)
    # v52: Σ record_size + leafOverhead − saving(leaf), a function of the leaf's keys and rows.
    recs_payload_size(node[:recs])
  else
    (4 + tag_len) * (node[:keys].size + 1) + 4 * node[:keys].size + node[:keys].sum(&:bytesize)
  end
end

# The kind-shared split-point bounds (format.md "Split point"): over the kind's range, m_max = the
# largest m whose left side fits and m_min = the smallest whose right side fits (nil when none
# does). Both payloads are nondecreasing in the size of their side, so each scan stops at its first
# misfit.
def split_bounds(range, cap, leftp, rightp)
  m_max = nil
  range.each { |m| leftp.call(m) <= cap ? m_max = m : break }
  m_min = nil
  range.reverse_each { |m| rightp.call(m) <= cap ? m_min = m : break }
  [m_max, m_min]
end

# The two-way split point: a right-edge edit takes m_max, anything else
# clamp(min(m_balanced, m_max), m_min, m_max), m_balanced the smallest m with
# 2·leftpayload(m) >= payload. nil when no m keeps both sides fitting.
def pick_split_m(range, payload, cap, right_edge, leftp, rightp)
  m_max, m_min = split_bounds(range, cap, leftp, rightp)
  return nil if m_max.nil? || m_min.nil? || m_min > m_max
  return m_max if right_edge

  m_bal = range.find { |m| 2 * leftp.call(m) >= payload } || m_max
  m_bal.clamp(m_min, m_max)
end

# The reference's stand-in for the 0A000 a core reports when a single entry or separator fits no node.
class Unsplittable < RuntimeError; end

# Split an overflowing node (format.md "Fan-out"): [:whole, node] when it fits, else
# [:split, nodes, seps] — nodes.size == seps.size + 1, seps[i] the separator between nodes[i] and
# nodes[i + 1]. `edited` is the index of the entry whose insert / replace triggered the rebuild (for
# an interior node, the last separator a child split handed up), or nil when there is none (a new
# root). A right-edge edit is `edited == N - 1`.
#
# A LEAF splits COPY-UP — the left leaf keeps records [0, m), the right leaf [m, N), and the
# separator handed up is a COPY of keys[m] (no record leaves the leaf level). An INTERIOR node splits
# PUSH-UP — sep[m] moves up, left keeps [0, m) + children [0, m], right keeps (m, N) + children
# (m, N]; with N == 2 the split is pinned to m = 1, producing the legal N = 0 right interior (the
# degenerate max-separator contract).
#
# The split is two-way wherever some m leaves two fitting nodes. Otherwise it is MULTI-WAY (v52):
# the left node is entries [0, m_max), the separator is key[m_max], and the remainder ([m_max, N)
# of a leaf, the separators after m_max of an interior) is built by this same procedure with the
# edited index carried along. No m_max at all — a single entry or separator that fits no node — is
# the mutation's 0A000.
#
# A table tree and most index trees are built in ascending key order (always a right-edge edit); an
# `insert_order` index (compact_leaf_table) and an `ops` table (multiway_split) edit out of key order.
def split_node(node, cap, edited)
  return [:whole, node] if node_payload(node) <= cap

  nodes = []
  seps = []
  loop do
    payload = node_payload(node)
    if payload <= cap
      nodes << node
      break
    end
    n = node[:keys].size
    right_edge = !edited.nil? && edited == n - 1
    if node_leaf?(node)
      # Each side is measured with its own prefix, bases, widths and dictionaries (v52).
      leftp = ->(m) { recs_payload_size(node[:recs][0, m]) }
      rightp = ->(m) { recs_payload_size(node[:recs][m..]) }
      range = 1..(n - 1)
      m = pick_split_m(range, payload, cap, right_edge, leftp, rightp)
      two_way = !m.nil?
      m ||= split_bounds(range, cap, leftp, rightp)[0]
      raise Unsplittable, "a leaf entry that fits no leaf (0A000)" if m.nil?

      nodes << { keys: node[:keys][0, m], recs: node[:recs][0, m], children: [] }
      seps << node[:recs][m].fetch(:separator, node[:keys][m]).dup
      node = { keys: node[:keys][m..], recs: node[:recs][m..], children: [] }
      edited = edited && edited >= m ? edited - m : nil
    else
      raise Unsplittable, "a separator that fits no interior node (0A000)" if n < 2

      if n == 2
        m = 1 # the degenerate pin: sep[1] moves up, the right side is a legal N = 0 interior
        two_way = true
      else
        prefix = [0]
        node[:keys].each { |k| prefix << prefix.last + k.bytesize }
        pw = 4 + tag_len # a child pointer's width (encrypted.md §2)
        leftp = ->(mm) { (pw + 4) * mm + pw + prefix[mm] }
        rightp = ->(mm) { (pw + 4) * (n - 1 - mm) + pw + (prefix[n] - prefix[mm + 1]) }
        range = 1..(n - 2)
        m = pick_split_m(range, payload, cap, right_edge, leftp, rightp)
        two_way = !m.nil?
        m ||= split_bounds(range, cap, leftp, rightp)[0]
        raise Unsplittable, "a separator that fits no interior node (0A000)" if m.nil?
      end
      left = { keys: node[:keys][0, m], recs: [], children: node[:children][0, m + 1] }
      raise Unsplittable, "a separator that fits no interior node (0A000)" if node_payload(left) > cap

      nodes << left
      seps << node[:keys][m]
      node = { keys: node[:keys][(m + 1)..], recs: [], children: node[:children][(m + 1)..] }
      edited = edited && edited > m ? edited - m - 1 : nil
    end
    next unless two_way

    raise Unsplittable, "a split side that fits no node (0A000)" if node_payload(node) > cap

    nodes << node
    break
  end
  [:split, nodes, seps]
end

# The room a sibling needs to take part in evening out: C / EVEN_ROOM bytes free.
EVEN_ROOM = 8

# Evening out with a sibling (format.md "Evening out with a sibling"): leaf child i of `node`
# overflowed and split two-way into `left` / `right`. Try the right sibling, then the left one (a
# right-edge edit tries the right one only): a sibling with room takes part, the pair's records are
# split in two by the balanced rule, and the candidate fails when no two-way split point keeps both
# halves in a page or the new separator would overflow `node`. Returns [j, left, separator, right]
# replacing children j, j+1 and separator j of `node`, or nil when the leaf must split.
def even_leaves(node, i, left, right, key, cap)
  right_edge = right[:keys].last == key
  own_keys = left[:keys] + right[:keys]
  own_recs = left[:recs] + right[:recs]
  [i + 1, i - 1].each do |s|
    next if s.negative? || s >= node[:children].size || (s < i && right_edge)

    sib = node[:children][s]
    next if node_payload(sib) > cap - cap / EVEN_ROOM

    keys, recs = s < i ? [sib[:keys] + own_keys, sib[:recs] + own_recs] : [own_keys + sib[:keys], own_recs + sib[:recs]]
    n = keys.size
    leftp = ->(m) { recs_payload_size(recs[0, m]) }
    rightp = ->(m) { recs_payload_size(recs[m..]) }
    m = pick_split_m(1..(n - 1), recs_payload_size(recs), cap, false, leftp, rightp)
    next if m.nil?

    j = [i, s].min
    sep = recs[m].fetch(:separator, keys[m])
    next if node_payload(node) - node[:keys][j].bytesize + sep.bytesize > cap

    return [j, { keys: keys[0, m], recs: recs[0, m], children: [] }, sep.dup,
            { keys: keys[m..], recs: recs[m..], children: [] }]
  end
  nil
end

# What the last leaf edit did, for a fixture's assertions (`ops` tables): { ways:, prefix_before:,
# prefix_after: } — the number of leaves the edited leaf became, and the byte length of its stored
# key prefix before the edit and of the edited (pre-split) leaf's key set after it.
$leaf_edit = nil

# Insert (key, rec) into the subtree — or, with `replace`, put rec in place of the record already
# under key — rebuilding (copy-on-write) and splitting up the path. An interior descent routes by
# partition_point(sep <= key) — a key equal to a separator lies RIGHT (format.md "Interior node");
# leaves hold the records. A leaf that overflows and splits two-way is evened out with a sibling
# first (even_leaves). A parent absorbs every separator a child split hands up, in order, and its
# own edited position is the last of them.
def tree_insert(node, key, rec, cap, replace: false)
  if node_leaf?(node)
    i = node[:keys].bsearch_index { |k| k >= key } || node[:keys].size
    present = i < node[:keys].size && node[:keys][i] == key
    raise "duplicate key in fixture" if present && !replace
    raise "replace of a missing key in fixture" if replace && !present

    keys = node[:keys].dup
    recs = node[:recs].dup
    if replace
      recs[i] = rec
    else
      keys.insert(i, key)
      recs.insert(i, rec)
    end
    res = split_node({ keys: keys, recs: recs, children: [] }, cap, i)
    $leaf_edit = { ways: res[0] == :split ? res[1].size : 1,
                   prefix_before: leaf_key_prefix(node[:keys]).bytesize,
                   prefix_after: leaf_key_prefix(keys).bytesize }
    return res
  end
  i = node[:keys].bsearch_index { |k| k > key } || node[:keys].size
  res = tree_insert(node[:children][i], key, rec, cap, replace: replace)
  children = node[:children].dup
  if res[0] == :split
    _, nodes, seps = res
    if nodes.size == 2 && node_leaf?(nodes[0]) &&
       (ev = even_leaves(node, i, nodes[0], nodes[1], key, cap))
      j, even_left, even_sep, even_right = ev
      keys = node[:keys].dup
      keys[j] = even_sep
      children[j] = even_left
      children[j + 1] = even_right
      return [:whole, { keys: keys, recs: [], children: children }]
    end
    children[i, 1] = nodes
    split_node({ keys: node[:keys].dup.insert(i, *seps), recs: [], children: children }, cap,
               i + seps.size - 1)
  else
    children[i] = res[1]
    [:whole, { keys: node[:keys], recs: [], children: children }]
  end
end

# A root split grows the height by one: the new root is an interior node over the split's nodes,
# built with no edited position and split in turn if it overflows (format.md "Insert").
def grow_root(res, cap)
  while res[0] == :split
    _, nodes, seps = res
    res = split_node({ keys: seps, recs: [], children: nodes }, cap, nil)
  end
  res[1]
end

# One edit of a tree: an insert of (key, rec), or a replace of the record under key.
def tree_apply(root, key, rec, cap, replace: false)
  # rec is a record plan; rec[:size] is the post-spill on-disk size. A record still over
  # RECORD_MAX after externalizing every spillable value is genuinely unsupported (0A000).
  max = record_max(cap, rec[:table][:columns].size)
  raise "record of #{rec[:size]}B exceeds RECORD_MAX #{max} after spilling" if rec[:size] > max

  if root.nil?
    raise "replace in an empty tree" if replace

    return { keys: [key], recs: [rec], children: [] }
  end
  grow_root(tree_insert(root, key, rec, cap, replace: replace), cap)
end

# Build a table's B-tree from its (key, record) pairs in key order. nil for an empty table.
def build_tree(pairs, cap)
  pairs.inject(nil) { |root, (key, rec)| tree_apply(root, key, rec, cap) }
end

# Build an `ops` table's tree by its ordered edits (the tree shape is order-sensitive — format.md
# "Fan-out"): each op is [:insert | :update, row, expect], an :update replacing the record under
# the row's (unchanged) primary key. `expect` (optional) asserts what the edit did to its leaf:
# `ways:` the number of leaves it became (3 = the multi-way split), `prefix_shrinks: true` that
# the edit shortened the leaf's shared key prefix.
def build_ops_tree(table, cap)
  pk_idxs = pk_order(table)
  raise "an ops table needs a primary key" if pk_idxs.empty?

  table[:ops].each_with_index.inject(nil) do |root, ((kind, row, expect), oi)|
    key = pk_idxs.map { |pi| key_body(table[:columns][pi][:type], row[pi], table[:columns][pi][:collation]) }.join.b
    forms, comps, size = plan_record(table, key, row, cap)
    rec = { key: key, row: row, table: table, forms: forms, comps: comps, size: size }
    root = tree_apply(root, key, rec, cap, replace: kind == :update)
    if expect
      ev = $leaf_edit
      what = "#{table[:name]} op #{oi} (#{kind} #{row.inspect[0, 40]})"
      raise "#{what}: leaf became #{ev[:ways]} leaves, expected #{expect[:ways]}" if expect[:ways] && ev[:ways] != expect[:ways]
      if expect[:prefix_shrinks] && ev[:prefix_after] >= ev[:prefix_before]
        raise "#{what}: key prefix #{ev[:prefix_before]} -> #{ev[:prefix_after]}, expected it to shrink"
      end
    end
    root
  end
end

# Post-order page allocation: children before their parent (so a parent's child pointers
# reference already-allocated pages). Fills `pages[index] = [page_type, item_count, payload]`.
# Returns [root_page (0 for an empty tree), next free index].
def serialize_tree(root, next_index, cap, pages)
  return [0, next_index] if root.nil?

  child_pages = root[:children].map do |c|
    cp, next_index = serialize_tree(c, next_index, cap, pages)
    cp
  end
  index = next_index
  next_index += 1
  # Emit records, spilling external values to overflow pages allocated AFTER this node's index
  # (post-order traversal + column order → deterministic, golden-pinnable layout — large-values.md §12).
  alloc = lambda do
    i = next_index
    next_index += 1
    i
  end
  n = root[:keys].size
  if node_leaf?(root)
    put_page(pages, index, PAGE_LEAF, n, emit_leaf_pax(root[:recs], cap, alloc, pages), 0) # column-major (v24)
  else
    put_page(pages, index, PAGE_INTERIOR, n, emit_interior(root[:keys], child_pages), 0) # record-free (v24)
  end
  [index, next_index]
end

# A from-scratch image (format.md "Allocation & incremental commit"): the special case where
# every node is dirty — data B-trees post-order (per table, name order) from page 2, then the
# catalog tree built from its entries (v56), then both meta slots at txid 1.
def build_image(types, sequences, tables, page_size, collations = [], start_page: ROOT_PAGE, views: [],
                encrypted: false, txid: TXID, forge: nil, functions: [])
  return build_encrypted_image(types, sequences, tables, page_size, collations, views, txid) if encrypted

  ps = page_size
  cap = ps - PAGE_HEADER - ($enc ? RESERVE : 0)
  # Every page carries the stamp of the txid its metas name (format.md *Page header*).
  $stamp_txid = $enc ? $enc[:txid] : txid
  # Composite types in scope for the recursive value codec, keyed by lowercased name (§4), and the
  # enum types (v57) by name.
  $dtypes = domain_map(types)
  types = types.map { |t| t[:fields] ? t.merge(fields: t[:fields].map { |f| erase_domain_member(f) }) : t }
  tables = tables.map { |t| t.merge(columns: t[:columns].map { |c| erase_domain_member(c) }) }
  $ctypes = types.reject { |t| t[:labels] || t[:domain] }.to_h { |t| [t[:name], t[:fields]] }
  $etypes = types.select { |t| t[:labels] }.to_h { |t| [t[:name], t[:labels]] }
  sorted = tables.sort_by { |t| t[:name] }
  sorted_types = types.sort_by { |t| t[:name] }
  sorted_seqs = sequences.sort_by { |s| s[:name] }
  sorted_colls = collations.sort_by { |c| c[:name] }

  data_pages = {} # index => [page_type, item_count, payload]
  root_data = Array.new(sorted.size, 0)
  index_roots = Array.new(sorted.size) { [] }
  next_index = start_page
  sorted.each_with_index do |t, ti|
    pairs = table_entries(t).map do |key, row|
      forms, comps, size = plan_record(t, key, row, cap)
      [key, { key: key, row: row, table: t, forms: forms, comps: comps, size: size }]
    end
    tree = t[:ops] ? build_ops_tree(t, cap) : build_tree(pairs, cap)
    root_data[ti], next_index = serialize_tree(tree, next_index, cap, data_pages)
    # The table's index trees follow its data tree, in catalog (name) order (format.md
    # "Allocation & incremental commit" / "From-scratch image").
    (t[:indexes] || []).each do |ix|
      r, next_index =
        if ix[:kind] == "gist"
          # The on-disk form is the R-tree (pages 5/6), not the flat leaf B-tree (gist.md §4.1).
          serialize_gist_index(t, ix, next_index, data_pages, ps)
        else
          entries = ix[:kind] == "gin" ? gin_index_entries(t, ix) : index_entries(t, ix)
          serialize_tree(build_tree(entries, cap), next_index, cap, data_pages)
        end
      index_roots[ti] << r
    end
  end

  # The catalog tree (v56) follows every table and index tree: its table state entries carry their
  # roots (and, encrypted, their tags, so those roots are sealed first — encrypted.md §7). It is
  # serialized, and sealed, post-order like any tree.
  records = catalog_records(sorted_types, sorted_seqs, sorted_colls, sorted, root_data, index_roots,
                            views.sort_by { |v| v[:name] }, forge: forge, functions: functions)
  cat_root, page_count = serialize_catalog(records, next_index, cap, data_pages)

  image = "\x00".b * (page_count * ps)
  data_pages.each do |index, page|
    if page[0] == :sealed
      image[index * ps, ps] = page[1]
    else
      type, count, payload, nxt = page
      write_page(image, ps, index, type, count, nxt || 0, payload)
    end
  end
  meta_txid = $enc ? $enc[:txid] : TXID
  write_meta(image, ps, 0, page_size, meta_txid, cat_root, page_count)
  write_meta(image, ps, 1, page_size, meta_txid, cat_root, page_count)
  image
end

# The encrypted variant's from-scratch image (encrypted.md): the key block (its DEK, KDF salt and
# wrap nonce the stream's first draws) at pages 2 and 3, then the image sealed from page 4 in seal
# order — the stream continuing — under the goldens' host key.
def build_encrypted_image(types, sequences, tables, page_size, collations, views, txid = TXID)
  rng = SeededStream.new(ENC_SEED)
  block, dek = new_key_block(rng)
  $enc = { ps: page_size, rng: rng, tags: {}, page_key: Xaes.page_key(dek), meta_key: Xaes.meta_key(dek),
           txid: txid }
  image = build_image(types, sequences, tables, page_size, collations, start_page: ENC_FIRST_BODY, views: views)
  key_page = block + "\x00".b * (page_size - block.bytesize)
  image[2 * page_size, page_size] = key_page
  image[3 * page_size, page_size] = key_page
  image
ensure
  $enc = nil
end

# The bytes a fixture should contain (applying any torn-slot corruption).
def fixture_image(fx)
  return cow_fixture_image(fx) if fx[:cow]
  return deferred_fixture_image(fx) if fx[:deferred_history]
  return malformed_fixture_image(fx) if fx[:malformed]

  image = build_image(fx[:types] || [], fx[:sequences] || [], fx[:tables], fx[:page_size],
                      fx[:collations] || [], views: fx[:views] || [], encrypted: fx[:encrypted],
                      txid: fx[:txid] || TXID, functions: fx[:functions] || [])
  if fx[:corrupt_slot]
    off = fx[:corrupt_slot] * fx[:page_size] + 35 # last CRC byte of that slot
    image.setbyte(off, image.getbyte(off) ^ 0xFF)
  end
  image
end

def refresh_meta_crc(image, ps, slot)
  off = slot * ps
  image[off + 32, 4] = u32(meta_crc(image.byteslice(off, ps)))
end

def refresh_body_crc(image, ps, index)
  off = index * ps
  image[off + 12, 4] = u32(page_crc(image.byteslice(off, ps)))
end

def refresh_manifest_chain_digest(image, ps, chain)
  digest = chain.reduce(0) { |crc, index| Zlib.crc32(u32(index) + image.byteslice(index * ps, ps), crc) }
  image[48, 8] = u64(digest)
  refresh_meta_crc(image, ps, 0)
end

# A listed plaintext page's manifest entry (format.md *Commit manifest*): its index and its own header
# checksum.
def manifest_entry(image, ps, index) = u32(index) + image.byteslice(index * ps + 12, 4)

# The inline manifest capacity of a plaintext meta (format.md *Commit manifest*).
def inline_capacity(ps)
  lo, hi = manifest_area(ps, false)
  (hi - lo - remap_reserve(ps, false)) / 8
end

def cow_fixture_image(fx)
  ps = fx[:page_size]
  old = build_image([], [], [COW_OLD_TABLE], ps)
  old_count = old.bytesize / ps
  # The second commit (txid 2) writes the new leaf and catalog, stamped with its txid.
  fresh = build_image([], [], [COW_NEW_TABLE], ps, [], start_page: old_count, txid: 2)
  root = fresh.byteslice(20, 4).unpack1("N")
  image = old + fresh.byteslice(old.bytesize, fresh.bytesize - old.bytesize)
  dirty = (old_count...(image.bytesize / ps)).to_a
  per = (ps - 32) / 8
  inline_count = 0
  chain = []
  with_stamp(2) do
    fx[:cow_orphans].times do |i|
      index = image.bytesize / ps
      image << "\x00".b * ps
      write_page(image, ps, index, PAGE_OVERFLOW, 1, 0, [i + 1].pack("C"))
      dirty << index
    end
    entries = dirty.map { |index| manifest_entry(image, ps, index) }
    inline_count = [entries.length, inline_capacity(ps)].min
    overflow_count = (entries.length - inline_count + per - 1) / per
    overflow_count += 1 if fx[:cow] == :empty_tail
    chain = Array.new(overflow_count) { |i| image.bytesize / ps + i }
    image << "\x00".b * (overflow_count * ps)
    remaining = entries.drop(inline_count)
    chain.each_with_index do |index, ordinal|
      chunk = remaining.shift(per)
      payload = u64(2) + u32(ordinal) + u32(0) + chunk.join.b
      write_page(image, ps, index, 8, chunk.length, chain[ordinal + 1] || 0, payload)
    end
    # The new state's live pages are exactly its freshly appended leaf + catalog pages; the orphan
    # writes and the manifest chain are not reachable.
    write_meta(image, ps, 0, ps, 2, root, image.bytesize / ps, fresh.bytesize / ps - old_count)
    image[36, 12] = u32(chain.first || 0) + u32(entries.length) + u32(chain.length)
    image[64, inline_count * 8] = entries.first(inline_count).join.b
    refresh_manifest_chain_digest(image, ps, chain)
  end
  entries_count = dirty.length

  # Reseal outer checksums for malformed-but-checksummed structural cases. This
  # prevents a test from passing merely because it rejected an unrelated CRC.
  case fx[:cow]
  when :torn_body
    image.setbyte(old_count * ps + 31, image.getbyte(old_count * ps + 31) ^ 0x40)
  when :stale_body
    image[old_count * ps, ps] = old.byteslice(2 * ps, ps)
  when :stale_orphan
    index = dirty.last
    image.setbyte(index * ps + 16, 0xFE)
    refresh_body_crc(image, ps, index)
  when :torn_meta
    image.setbyte(63, image.getbyte(63) ^ 0x80)
  when :torn_manifest
    index = chain.last
    image.setbyte(index * ps + 32, image.getbyte(index * ps + 32) ^ 0x80)
  when :wrong_manifest_txid
    image[chain.first * ps + 16, 8] = u64(1)
    refresh_body_crc(image, ps, chain.first)
    refresh_manifest_chain_digest(image, ps, chain)
  when :manifest_cycle
    image[chain.last * ps + 8, 4] = u32(chain.first)
    refresh_body_crc(image, ps, chain.last)
    refresh_manifest_chain_digest(image, ps, chain)
  when :duplicate_entry
    image[72, 8] = image.byteslice(64, 8)
    refresh_meta_crc(image, ps, 0)
  when :out_of_bounds
    image[72, 4] = u32(image.bytesize / ps)
    refresh_meta_crc(image, ps, 0)
  when :missing_root
    image[40, 4] = u32(1)
    image[72, 8] = "\x00".b * 8
    refresh_meta_crc(image, ps, 0)
  when :root_manifest
    image[20, 4] = u32(chain.first)
    refresh_meta_crc(image, ps, 0)
  when :free_head_manifest
    image[28, 4] = u32(chain.first)
    refresh_meta_crc(image, ps, 0)
  when :invalid_free_list
    index = image.bytesize / ps
    image << "\x00".b * ps
    with_stamp(2) { write_page(image, ps, index, 7, 1, 0, u32(old_count)) }
    image[24, 4] = u32(index + 1)
    image[28, 4] = u32(index)
    image[40, 4] = u32(entries_count + 1)
    image[64 + entries_count * 8, 8] = manifest_entry(image, ps, index)
    refresh_meta_crc(image, ps, 0)
  when :bad_padding
    image.setbyte(ps - 1, 1)
    refresh_meta_crc(image, ps, 0)
  end
  image
end

# The page shape of t's tree as nested page numbers, resolved through the installed remap list.
def deferred_shape(image, ps)
  walk = lambda do |page|
    pg = read_page(image, ps, page)
    next page unless pg[:type] == PAGE_INTERIOR

    [page, interior_children(pg, page).map { |child, _| walk.call(child) }]
  end
  walk.call(table_root_pages(image, ps)["t"])
end

# Page `index` of a from-scratch build of `table`, which must have the base's page shape: the bytes a
# core writes for that node once the edit is applied (a node's bytes are a function of its content).
def deferred_page(table, index, txid)
  base = build_image([], [], [DEFERRED_BASE], 256)
  image = build_image([], [], [table], 256)
  raise "an edit moved a leaf boundary" unless deferred_shape(image, 256) == deferred_shape(base, 256)

  restamp(image.byteslice(index * 256, 256), txid)
end

# A plaintext page stamped for the commit at txid, its checksum refreshed.
def restamp(page, txid)
  page = page.dup
  page[2, 2] = [stamp_of(txid)].pack("n")
  page[12, 4] = u32(page_crc(page))
  page
end

# Interior page `index` of the edited table with the pointer in `slot` replaced: a node written fresh
# names each child where it now lives.
def deferred_interior(table, index, moves, txid)
  page = deferred_page(table, index, txid).dup
  moves.each { |slot, child| page[PAGE_HEADER + slot * 4, 4] = u32(child) }
  page[12, 4] = u32(page_crc(page))
  page
end

# The catalog tree after a commit that moved t's data root to `root`: the table's state entry is put,
# which rewrites the one catalog leaf that holds it (v56). The history's catalog is a single leaf, so
# that leaf is the whole tree and the commit writes it at `index`.
def deferred_catalog(table, index, root, txid)
  records = catalog_records([], [], [], [table], [root], [[]], [])
  pages = {}
  cat_root, nxt = with_stamp(txid) { serialize_catalog(records, index, 256 - PAGE_HEADER, pages) }
  raise "the history's catalog should be one leaf" unless cat_root == index && nxt == index + 1

  type, count, payload, = pages.fetch(index)
  page = "\x00".b * 256
  with_stamp(txid) { write_page(page, 256, 0, type, count, 0, payload) }
  [index, page]
end

# Publish a deferred-interior commit into `slot`: the manifest listing `listed` (each page's own
# checksum), then the remap list (format.md *Remap list*) -- remap_entries at offset 60, entries
# ascending by (parent, slot) from the start of the region.
def write_deferred_meta(image, ps, slot, txid, root, live, listed, remap)
  write_meta(image, ps, slot, ps, txid, root, image.bytesize / ps, live)
  off = slot * ps
  lo, hi = manifest_area(ps, false)
  inline_hi = hi - remap_reserve(ps, false)
  entries = listed.sort.map { |index| manifest_entry(image, ps, index) }
  raise "manifest does not fit inline" if entries.size * 8 > inline_hi - lo

  image[off + 40, 4] = u32(entries.size)
  image[off + lo, entries.size * 8] = entries.join.b
  image[off + 60, 4] = u32(remap.size)
  at = off + inline_hi
  remap.sort.each do |(parent, child_slot), page|
    image[at, 10] = [parent, child_slot, page].pack("NnN")
    at += 10
  end
  refresh_meta_crc(image, ps, slot)
end

def append_page(image, ps, bytes)
  index = image.bytesize / ps
  image << bytes
  index
end

# A deferred-interior commit history over DEFERRED_BASE (DEFERRED_FIXTURES). Slot 0 holds txid 2 and
# slot 1 txid 3 (the slot is txid & 1), the base's txid-1 bootstrap meta staying in slot 1 until a
# txid-3 commit replaces it. The live count is the base's throughout: every rewrite replaces a page
# one for one, and a retained interior or kept catalog stays live.
def deferred_fixture_image(fx)
  ps = 256
  image = build_image([], [], [DEFERRED_BASE], ps)
  live = image.bytesize / ps - ROOT_PAGE
  # The catalog tree's root. A commit whose table root is retained changes no catalog entry and
  # writes no catalog page (v56), so those histories publish this root unchanged.
  catalog = image.byteslice(20, 4).unpack1("N")
  raise "the history's catalog should be one leaf at page 35" unless catalog == 35 && image.bytesize / ps == 36
  y40 = deferred_edit(40 => DEFERRED_Y[40])
  case fx[:deferred_history]
  when :retained
    leaf = append_page(image, ps, deferred_page(y40, 15, 2))
    write_deferred_meta(image, ps, 0, 2, catalog, live, [leaf], { [21, 13] => leaf })
  when :overwrite
    first = append_page(image, ps, deferred_page(y40, 15, 2))
    write_deferred_meta(image, ps, 0, 2, catalog, live, [first], { [21, 13] => first })
    second = append_page(image, ps, deferred_page(fx[:tables][0], 15, 3))
    write_deferred_meta(image, ps, 1, 3, catalog, live, [second], { [21, 13] => second })
  when :fold
    first = append_page(image, ps, deferred_page(y40, 15, 2))
    write_deferred_meta(image, ps, 0, 2, catalog, live, [first], { [21, 13] => first })
    final = fx[:tables][0]
    leaf = append_page(image, ps, deferred_page(final, 15, 3))
    i21 = append_page(image, ps, deferred_interior(final, 21, { 13 => leaf }, 3))
    root = append_page(image, ps, deferred_interior(final, 34, { 0 => i21 }, 3))
    index, page = deferred_catalog(final, image.bytesize / ps, root, 3)
    append_page(image, ps, page)
    write_deferred_meta(image, ps, 1, 3, index, live, [leaf, i21, root, index], {})
  when :retire
    final = fx[:tables][0]
    a = append_page(image, ps, deferred_page(final, 15, 2))
    b = append_page(image, ps, deferred_page(final, 26, 2))
    write_deferred_meta(image, ps, 0, 2, catalog, live, [a, b], { [21, 13] => a, [33, 4] => b })
    i21 = append_page(image, ps, deferred_interior(final, 21, { 13 => a }, 3))
    write_deferred_meta(image, ps, 1, 3, catalog, live, [i21], { [33, 4] => b, [34, 0] => i21 })
  when :encrypted_retained
    return encrypted_deferred_image(fx)
  else
    raise "unknown deferred history #{fx[:deferred_history]}"
  end
  image
end

# The plaintext body of sealed page `index` of `image` (the page key opens it; no pointer needed).
def opened_body(image, ps, index, page_key)
  stored = image.byteslice(index * ps, ps)
  body = Xaes.open(page_key, stored.byteslice(ps - RESERVE, 24), stored.byteslice(0, ps - RESERVE) +
                   stored.byteslice(ps - TAG_LEN, TAG_LEN), ad_prefix(1, index))
  body or raise "page #{index} does not open"
end

# Cow history (e) (DEFERRED_FIXTURES): the encrypted base, built as build_encrypted_image builds it
# with the seeded stream kept running, then one deferring commit. The edited leaf's plaintext comes
# from an encrypted build of the edited table under the same seeded key, where it is the only leaf
# that differs; it is resealed at its new page, and the meta (sealed whole, the remap region inside
# the seal) lists that page's ciphertext CRC-64 and keys the retained root's slot to it with its tag.
def encrypted_deferred_image(fx)
  ps = fx[:page_size]
  final = fx[:tables][0]
  base_table = ENC_PK_TABLE
  edited = build_encrypted_image([], [], [final], ps, [], [])
  rng = SeededStream.new(ENC_SEED)
  block, dek = new_key_block(rng)
  $enc = { ps: ps, rng: rng, tags: {}, page_key: Xaes.page_key(dek), meta_key: Xaes.meta_key(dek), txid: TXID }
  image = build_image([], [], [base_table], ps, start_page: ENC_FIRST_BODY)
  key_page = block + "\x00".b * (ps - block.bytesize)
  image[2 * ps, ps] = key_page
  image[3 * ps, ps] = key_page
  raise "the edit changed the page count" unless edited.bytesize == image.bytesize

  key = $enc[:page_key]
  bodies = (ENC_FIRST_BODY...(image.bytesize / ps)).to_h do |i|
    [i, [opened_body(image, ps, i, key), opened_body(edited, ps, i, key)]]
  end
  bodies.each do |i, (was, now)|
    raise "the edit moved page #{i}'s type or count" unless was.byteslice(0, 8) == now.byteslice(0, 8)
  end
  # The catalog tree's root leaf differs too, in the edited build only: its state entry carries the
  # tag of the table's root, which that build resealed over the edited leaf's tag. The commit itself
  # retains the root, so it changes no catalog entry.
  cat_root = image.byteslice(20, 4).unpack1("N")
  raise "the catalog should be one leaf" unless bodies.fetch(cat_root)[0].getbyte(0) == PAGE_LEAF

  leaves = bodies.select { |i, (was, now)| i != cat_root && was.getbyte(0) == PAGE_LEAF && was != now }.keys
  raise "the edit should change exactly one leaf, changed #{leaves}" unless leaves.size == 1

  leaf = leaves.first
  interiors = bodies.count { |_, (was, _)| was.getbyte(0) == PAGE_INTERIOR }
  raise "expected one interior root over leaves, found #{interiors} interiors" unless interiors == 1

  root, root_body = bodies.find { |_, (was, _)| was.getbyte(0) == PAGE_INTERIOR }.then { |i, (was, _)| [i, was] }
  slot = (0..root_body.byteslice(4, 4).unpack1("N")).find do |k|
    root_body.byteslice(PAGE_HEADER + k * (4 + TAG_LEN), 4).unpack1("N") == leaf
  end or raise "the root does not name the edited leaf"
  edited_body = bodies[leaf][1]

  index = image.bytesize / ps
  image << with_stamp(2) do
    seal_body(index, PAGE_LEAF, edited_body.byteslice(4, 4).unpack1("N"), 0,
              edited_body.byteslice(PAGE_HEADER, ps - RESERVE - PAGE_HEADER))
  end
  tag = $enc[:tags][index]

  base_meta = image.byteslice(ps, ps) # slot 1: the base generation, left in place
  m = "\x00".b * ps
  m[0, 4] = MAGIC
  m[4, 2] = u16(VERSION)
  m.setbyte(6, 1)
  m.setbyte(7, RESERVE)
  m[8, 4] = u32(ps)
  m[12, 8] = u64(2)
  m[20, 4] = base_meta.byteslice(20, 4) # no catalog entry changed: the catalog tree is not written
  m[24, 4] = u32(image.bytesize / ps)
  m[56, 4] = base_meta.byteslice(56, 4) # the leaf replaced one for one
  m[64, 16] = base_meta.byteslice(64, 16) # the unwritten catalog root's tag
  lo, hi = manifest_area(ps, true)
  m[40, 4] = u32(1)
  m[lo, 8] = u32(index) + u32(Zlib.crc32(image.byteslice(index * ps, ps))) # the ciphertext's CRC-32
  m[60, 4] = u32(1)
  m[hi - remap_reserve(ps, true), 10 + TAG_LEN] = [root, slot, index].pack("NnN") + tag
  image[0, ps] = seal_meta(m, 0)
  image
ensure
  $enc = nil
end

# Each table's root data page, read back from a clean image's catalog.
def table_root_pages(image, ps)
  cat = decode_catalog(read_catalog_entries(image, ps, select_meta(image, ps)[:root_page]))
  cat[:tables].to_h { |t| [t[:name], t[:root_data_page]] }
end

def page_u32(image, ps, index, offset) = image.byteslice(index * ps + offset, 4).unpack1("N")

def set_page_u32(image, ps, index, offset, value)
  image[index * ps + offset, 4] = u32(value)
  refresh_body_crc(image, ps, index)
end

def malformed_fixture_image(fx)
  ps = fx[:page_size]
  # drop_types: the catalog keeps the table but has no composite-type entries (v56: a catalog tree
  # built without them, where the chain's page was patched).
  # gist_shared_root: two indexes claim the first tree. An incremental write
  # cannot retain that root on behalf of both indexes.
  forge = fx[:malformed] if %i[drop_types gist_shared_root].include?(fx[:malformed])
  image = build_image(fx[:types] || [], [], fx[:tables], ps, forge: forge, functions: fx[:functions] || [])
  # A catalog the reference decoder itself rejects has no roots to read back (the forgery is the
  # table model).
  roots = %i[catalog drop_types].include?(fx[:malformed]) ? {} : table_root_pages(image, ps)
  if %i[leaf_directory wrong_tree_leaf interior_cycle].include?(fx[:malformed])
    raise "t's root must be an interior node" unless read_page(image, ps, roots["t"])[:type] == PAGE_INTERIOR
  end
  case fx[:malformed]
  when :leaf_directory
    # t's second leaf: its first directory entry now runs past the page. t is a fixed-key tree
    # (v52), whose leaves have no key directory, so the entry is the column directory's first.
    leaf = page_u32(image, ps, roots["t"], PAGE_HEADER + 4)
    pg = read_page(image, ps, leaf)
    cols = leaf_columns(MALFORMED_PK_TABLE[:columns], pk_order(MALFORMED_PK_TABLE))
    _keys, _regions, info = parse_pax_leaf(pg[:payload], pg[:item_count], cols)
    image[leaf * ps + PAGE_HEADER + info[:col_dir], 2] = u16(0xFFF0)
    refresh_body_crc(image, ps, leaf)
  when :wrong_tree_leaf
    # t's second child pointer now names u's root leaf (two text columns and a boolean, not i16).
    set_page_u32(image, ps, roots["t"], PAGE_HEADER + 4, roots["u"])
  when :interior_cycle
    # t's root interior names itself as its first child.
    set_page_u32(image, ps, roots["t"], PAGE_HEADER, roots["t"])
  when :gist_empty, :gist_overfull
    require_relative "integrity"
    root = integrity_roots(image, ps).fetch("t_r_gist")
    if fx[:malformed] == :gist_empty
      # An empty interior root would silently suppress every hit during a probe.
      set_page_u32(image, ps, root, 4, 0)
    else
      # The first leaf counts more entries than its payload holds.
      set_page_u32(image, ps, integrity_gist_leaves(image, ps, root).first.first, 4, 1000)
    end
  when :decimal_group
    # The first base-10^4 group of row 2's d (-12345.6789) is now 65535.
    leaf = roots["t"]
    pattern = encode_value("decimal", "-12345.6789")
    payload = image.byteslice(leaf * ps, ps)
    at = payload.index(pattern)
    raise "decimal pattern not unique" unless at && payload.index(pattern, at + 1).nil?

    image[leaf * ps + at + 6, 2] = u16(0xFFFF)
    refresh_body_crc(image, ps, leaf)
  when :bool_bits
    # t's leaves are fixed-key leaves: flags, the key length, the prefix, the key blob, then the column
    # directory, whose second entry is v's region (the elided id's is empty): kind 7, the null bitmap,
    # the value bitmap. The second leaf sets its first padding bit, the third its first NULL's value bit.
    root = read_page(image, ps, roots["t"])
    raise "t's root must be an interior node" unless root[:type] == PAGE_INTERIOR

    leaves = (0..root[:item_count]).map { |i| root[:payload].byteslice(i * 4, 4).unpack1("N") }
    raise "t needs at least three leaves" unless leaves.size >= 3

    [[leaves[1], :padding], [leaves[2], :null]].each do |leaf, damage|
      pg = read_page(image, ps, leaf)
      n = pg[:item_count]
      base = leaf * ps + PAGE_HEADER
      flags = image.getbyte(base)
      raise "t's leaves have a fixed key" unless (flags & LEAF_FIXED_KEY) != 0

      key_len = image.byteslice(base + 1, 2).unpack1("n")
      pos = 3
      prefix = 0
      if (flags & LEAF_KEY_PREFIX) != 0
        prefix = image.byteslice(base + pos, 2).unpack1("n")
        pos += 2 + prefix
      end
      pos += n * (key_len - prefix)
      start = image.byteslice(base + pos + 2, 2).unpack1("n")
      raise "the v region is not kind 7" unless image.getbyte(base + start) == REGION_BITS

      nb = (n + 7) / 8
      bit = if damage == :padding
              raise "the second leaf has no padding bit" if (n % 8).zero?

              n
            else
              (0...n).find { |i| (image.getbyte(base + start + 1 + i / 8) & (0x80 >> (i % 8))) != 0 } or
                raise "the third leaf has no NULL"
            end
      at = base + start + 1 + nb + bit / 8
      image.setbyte(at, image.getbyte(at) | (0x80 >> (bit % 8)))
      refresh_body_crc(image, ps, leaf)
    end
  when :value_length
    # Row 2's element 'abc' (03 61 62 63) is now 82 00 62 63 — a two-byte varint for 2, then 'bc',
    # whose shortest length is one byte. Row 3's 'xyz' claims 127 bytes, past the end of its value.
    leaf = roots["t"]
    [["\x03abc", "\x82\x00bc"], ["\x03xyz", "\x7Fxyz"]].each do |from, to|
      payload = image.byteslice(leaf * ps, ps)
      at = payload.index(from.b)
      raise "element pattern not unique" unless at && payload.index(from.b, at + 1).nil?

      image[leaf * ps + at, 4] = to.b
    end
    refresh_body_crc(image, ps, leaf)
  when :time_value
    # Row 2's v (12:34:56) is now 24:00:00.000001, a valid int body but no time (v66).
    leaf = roots["t"]
    pattern = encode_int(8, 45_296_000_000)
    payload = image.byteslice(leaf * ps, ps)
    at = payload.index(pattern)
    raise "time pattern not unique" unless at && payload.index(pattern, at + 1).nil?

    image[leaf * ps + at, 8] = encode_int(8, 86_400_000_001)
    refresh_body_crc(image, ps, leaf)
  when :overflow_cycle
    # The first overflow page of a multi-page chain now links back to itself.
    first = (2...image.bytesize / ps).find do |i|
      image.getbyte(i * ps) == PAGE_OVERFLOW && page_u32(image, ps, i, 8) != 0
    end
    set_page_u32(image, ps, first, 8, first)
  when :none, :catalog, :drop_types, :gist_shared_root
    nil
  else
    raise "unknown malformed mutation #{fx[:malformed]}"
  end
  image
end

# --- decoding (independent reader) ------------------------------------------

# The v31 host-function dependency list (extensibility.md §8.1), shared by an index (v31) and a CHECK
# (v35, §7.1.3): u16 dep_count, then per dependency name ‖ u16 arg_count ‖ arg type codes ‖ result
# type code ‖ component_id ‖ u32 semantic_version, in ascending (name, arg-type codes) order.
# A host-function dependency's argument or result type: its type reference with no typmod (v74). A
# fixture writes a preloaded type as its name, a host type as its htype hash.
# A dependency's argument or result: a slot spelling (code 27, v85), a host type's reference, or a
# preloaded type's.
SLOT_SPELLING_REF = 27

def host_dep_type_bytes(t)
  return [SLOT_SPELLING_REF].pack("C") + u16(t[:spelling].bytesize) + t[:spelling].b if t.is_a?(Hash) && t[:spelling]

  t.is_a?(Hash) ? host_ref(t) : scalar_ref(t)
end

def write_host_deps(out, deps)
  out << u16(deps.size)
  deps.each do |dep|
    out << u16(dep[:name].bytesize) << dep[:name].b
    out << u16(dep[:arg_types].size)
    dep[:arg_types].each { |t| out << host_dep_type_bytes(t) }
    out << host_dep_type_bytes(dep[:result])
    out << u16(dep[:component_id].bytesize) << dep[:component_id].b
    out << u32(dep[:semantic_version])
    out << [dep.fetch(:origin)].pack("C") << u16(dep.fetch(:roles).size)
    dep[:roles].each { |role| out << u16(role.bytesize) << role.b }
  end
end

def read_host_dep_type(buf, pos)
  if buf.getbyte(pos) == SLOT_SPELLING_REF
    spelling, pos = take_str(buf, pos + 1)
    raise "an empty slot spelling in a host-function dependency" if spelling.empty?

    return [{ spelling: spelling.force_encoding("UTF-8") }, pos]
  end
  type, h, pos = read_plain_type_ref(buf, pos, "a host-function dependency")
  [h || type, pos]
end

# A dependency type's name, the key the list sorts by: a slot's spelling, a host type's name, or a
# preloaded type's id.
def dep_type_name(t)
  return t unless t.is_a?(Hash)

  t[:spelling] || t[:name]
end

# A named call, a registered cast or a single operator token (grammar.md §4).
def valid_binding_role?(role)
  return true if role.empty? || role == "::"
  return false unless role.ascii_only? && role.match?(/\A[~!@#^&|`?+*\/%<>=-]{1,63}\z/)
  return false if role == "=>" || role.include?("--") || role.include?("/*")

  role.size == 1 || !role.end_with?("+", "-") || role.match?(/[~!@#^&|`?%]/)
end

def read_host_deps(buf, pos)
  deps = []
  dc, pos = take(buf, pos, 2)
  raise "a host-function dependency flag with an empty dependency list" if dc.unpack1("n").zero?
  prev = nil
  dc.unpack1("n").times do
    dnl, pos = take(buf, pos, 2)
    dname, pos = take(buf, pos, dnl.unpack1("n"))
    ac, pos = take(buf, pos, 2)
    arg_types = []
    ac.unpack1("n").times do
      t, pos = read_host_dep_type(buf, pos)
      arg_types << t
    end
    result, pos = read_host_dep_type(buf, pos)
    cidl, pos = take(buf, pos, 2)
    cid, pos = take(buf, pos, cidl.unpack1("n"))
    svb, pos = take(buf, pos, 4)
    header, pos = take(buf, pos, 3)
    origin, count = header.unpack("Cn")
    raise "invalid function dependency origin" unless [0, 1].include?(origin)
    if origin == 1 && !(arg_types + [result]).all? { |t| t.is_a?(Hash) && t[:spelling] }
      raise "a SQL function dependency must use type spellings"
    end
    raise "empty function dependency role list" if count.zero?

    roles = []
    count.times do
      role, pos = take_str(buf, pos)
      raise "invalid function dependency role" unless valid_binding_role?(role)
      raise "unordered function dependency roles" if roles.last && roles.last.b >= role.b

      roles << role
    end
    order = [dname.b, arg_types.map { |t| dep_type_name(t).b }, origin]
    raise "unordered function dependencies" if prev && (prev <=> order) >= 0

    prev = order
    deps << { name: dname.force_encoding("UTF-8"), arg_types: arg_types,
              result: result, component_id: cid.force_encoding("UTF-8"),
              semantic_version: svb.unpack1("N"), origin: origin, roles: roles }
  end
  [deps, pos]
end

# The v55 is_generated rules for a container column entry (generated-columns.md §9): bit7 requires
# bit3, and bits 2, 4 and 5 are never set on a composite, array or range column.
def check_container_generated_flags(flags)
  raise "invalid container column flags" if (flags & 0b11_0100) != 0
  raise "is_generated set without default_is_expr" if (flags & 0b1000_0000) != 0 && (flags & 0b1000).zero?
end

def take(buf, pos, n)
  raise "unexpected end of page data" if pos + n > buf.bytesize

  [buf.byteslice(pos, n), pos + n]
end

# Read a u16-length-prefixed UTF-8 string (the catalog's name/string encoding).
def take_str(buf, pos)
  nl, pos = take(buf, pos, 2)
  s, pos = take(buf, pos, nl.unpack1("n"))
  [s.force_encoding("UTF-8"), pos]
end

# A meta slot's structural fields, without reading any page it lists: the checks of read_meta before
# the manifest, plus its remap list (deferred-interior.md §9.3), which is the slot's own bytes. The
# stamp window's floor is the other slot read this way, as the Go core reads it (parseMeta).
def read_meta_header(image, ps, slot)
  off = slot * ps
  return nil if off + ps > image.bytesize

  m = image.byteslice(off, ps)
  return nil unless m.byteslice(0, 4) == MAGIC
  return nil unless m.byteslice(4, 2).unpack1("n") == VERSION
  # Offsets 6/7: the encryption suite and its reserve (encrypted.md §6).
  suite = { [0, 0] => 0, [1, RESERVE] => 1 }[[m.getbyte(6), m.getbyte(7)]]
  return nil if suite.nil? || (suite == 1 && ps < 1024)
  return nil unless m.byteslice(8, 4).unpack1("N") == ps
  return nil unless meta_crc(m) == m.byteslice(32, 4).unpack1("N")

  first = suite.zero? ? ROOT_PAGE : ENC_FIRST_BODY
  meta = { txid: m.byteslice(12, 8).unpack1("Q>"), root_page: m.byteslice(20, 4).unpack1("N"),
           page_count: m.byteslice(24, 4).unpack1("N"), free_head: m.byteslice(28, 4).unpack1("N"),
           live: m.byteslice(56, 4).unpack1("N"), suite: suite, slot: slot }
  if suite == 1
    meta[:root_tag] = m.byteslice(64, 16)
    meta[:free_tag] = m.byteslice(80, 16)
    return nil if meta[:free_head].zero? && meta[:free_tag] != ZERO_TAG
  end
  return nil unless meta[:page_count] > first && meta[:page_count] <= image.bytesize / ps
  return nil unless (first...meta[:page_count]).cover?(meta[:root_page])
  return nil unless meta[:live] <= meta[:page_count] - first
  return nil unless meta[:free_head].zero? || (first...meta[:page_count]).cover?(meta[:free_head])

  meta[:remap] = decode_remap(m, ps, suite == 1, first, meta[:page_count])
  return nil if meta[:remap].nil?

  meta[:raw] = m
  meta
end

# A meta slot that recovery may select: structurally valid, and every page its manifest lists is the
# page this commit wrote. floor is the txid of the other slot when it is older (the stamp window's
# floor, manifest-crc32.md §2.1), else nil.
def read_meta(image, ps, slot, floor = nil)
  meta = read_meta_header(image, ps, slot) or return nil
  return nil unless valid_manifest?(image, ps, meta.delete(:raw), meta, floor)

  meta
end

def valid_manifest?(image, ps, m, meta, floor = nil)
  head, count, chain_count = m.byteslice(36, 12).unpack("N3")
  digest = m.byteslice(48, 8).unpack1("Q>")
  encrypted = meta[:suite] == 1
  first = encrypted ? ENC_FIRST_BODY : ROOT_PAGE
  # v53 (format.md *Commit manifest*): 8-byte entries -- the page id and its CRC-32 -- and a CRC-32
  # chain digest in the low half of offset 48.
  esize = 8
  entry_pack = "NN"
  chain_crc = ->(data, crc) { Zlib.crc32(data, crc) }
  # An encrypted meta's inline manifest follows its two tags and stops at its reserve (§6); the remap
  # region takes the area's last third (format.md *Remap list*).
  lo, hi = manifest_area(ps, encrypted)
  hi -= remap_reserve(ps, encrypted)
  return false if count + chain_count > meta[:page_count] - first
  return false unless (chain_count.zero? && head.zero? && digest.zero?) ||
                      (chain_count.positive? && head >= first && head < meta[:page_count])
  return false if count.zero? && (!chain_count.zero? || !head.zero? || !digest.zero?)

  inline = [count, (hi - lo) / esize].min
  refs = m.byteslice(lo, inline * esize).unpack(entry_pack * inline).each_slice(2).to_a
  return false unless m.byteslice(lo + inline * esize, hi - lo - inline * esize).bytes.all?(&:zero?)
  chain = []
  chain_digest = 0
  remaining = count - inline
  page = head
  chain_count.times do |ordinal|
    return false unless page >= first && page < meta[:page_count] && !chain.include?(page)
    block = image.byteslice(page * ps, ps)
    # Header bytes 1-3: flags zero, and the stamp of the commit whose meta names the page, which always
    # wrote it (format.md *Commit manifest*).
    return false unless block.getbyte(0) == 8 && block.getbyte(1).zero? &&
                        block.byteslice(2, 2).unpack1("n") == stamp_of(meta[:txid])
    return false unless page_crc(block) == block.byteslice(12, 4).unpack1("N")
    return false unless block.byteslice(16, 8).unpack1("Q>") == meta[:txid]
    return false unless block.byteslice(24, 4).unpack1("N") == ordinal
    return false unless block.byteslice(28, 4) == "\x00".b * 4
    entries = block.byteslice(4, 4).unpack1("N")
    return false unless entries == [remaining, (ps - 32) / esize].min
    refs.concat(block.byteslice(32, entries * esize).unpack(entry_pack * entries).each_slice(2).to_a)
    return false unless block.byteslice(32 + entries * esize, ps - 32 - entries * esize).bytes.all?(&:zero?)
    chain_digest = chain_crc.call(u32(page) + block, chain_digest)
    chain << page
    page = block.byteslice(8, 4).unpack1("N")
    remaining -= entries
  end
  return false unless page.zero? && remaining.zero? && chain_digest == digest
  ids = refs.map(&:first)
  return false unless ids == ids.sort.uniq && (ids & chain).empty?
  # The catalog root need not be listed -- a commit may keep its chain (format.md *Deferral*) -- but it
  # and the free-list head are never manifest pages.
  return false if chain.include?(meta[:root_page]) || chain.include?(meta[:free_head])
  return false if count.positive? && meta[:free_head].positive? && !ids.include?(meta[:free_head])
  return false unless refs.all? do |index, expected|
    next false unless index >= first && index < meta[:page_count]
    block = image.byteslice(index * ps, ps)
    # A listed encrypted page is ciphertext: its digest is the whole check (§6), and its stamp is
    # sealed. A plaintext page must also pass its own checksum and carry a stamp from the window.
    next crc_of_listed(block, encrypted) == expected if encrypted

    (1..7).cover?(block.getbyte(0)) && page_crc(block) == block.byteslice(12, 4).unpack1("N") &&
      crc_of_listed(block, encrypted) == expected &&
      stamp_in_window?(block.byteslice(2, 2).unpack1("n"), floor, meta[:txid])
  end
  meta[:protected] = ids + chain
  true
end

# The manifest identity of a listed page (format.md *Commit manifest*): a plaintext page's own header
# checksum, an encrypted page's CRC-32 of its ciphertext.
def crc_of_listed(block, encrypted)
  return Zlib.crc32(block) if encrypted

  block.byteslice(12, 4).unpack1("N")
end

# Logical free-list checks follow candidate selection, like catalog decoding. They
# reject the selected database rather than falling back to hide semantic corruption.
def validate_free_list!(image, ps, meta)
  seen = []
  free_pages = []
  page = meta[:free_head]
  until page.zero?
    raise "invalid free-list chain" unless page >= first_body && page < meta[:page_count] && !seen.include?(page)
    if $enc
      # An encrypted free-list page: tag-checked and decrypted; its successor's tag is recorded.
      pg = read_page(image, ps, page)
      raise "invalid free-list page" unless pg[:type] == 7
      raise "invalid free-list count" if pg[:item_count] > pg[:payload].bytesize / 4

      free_pages.concat(pg[:payload].byteslice(0, pg[:item_count] * 4).unpack("N*"))
      seen << page
      page = pg[:next_page]
      next
    end
    block = image.byteslice(page * ps, ps)
    raise "invalid free-list page" unless block.getbyte(0) == 7 && page_crc(block) == block.byteslice(12, 4).unpack1("N")
    entries = block.byteslice(4, 4).unpack1("N")
    raise "invalid free-list count" if entries > (ps - 16) / 4
    free_pages.concat(block.byteslice(16, entries * 4).unpack("N*"))
    seen << page
    page = block.byteslice(8, 4).unpack1("N")
  end
  unless free_pages == free_pages.sort.uniq && free_pages.all? { |id| id >= first_body && id < meta[:page_count] } &&
         (free_pages & (meta[:protected] + seen)).empty?
    raise "invalid free-list entry"
  end
  free_pages
end

def select_meta(image, ps)
  # Each candidate's stamp floor is the other slot's txid when that slot parses and is older.
  ha = read_meta_header(image, ps, 0)
  hb = read_meta_header(image, ps, 1)
  a = read_meta(image, ps, 0, hb && ha && hb[:txid] < ha[:txid] ? hb[:txid] : nil)
  b = read_meta(image, ps, 1, ha && hb && ha[:txid] < hb[:txid] ? ha[:txid] : nil)
  selected = (a && b ? (b[:txid] > a[:txid] ? b : a) : (a || b)) or raise "no valid meta page"
  # The selected generation's remap list is the one every interior read resolves through, so no list
  # survives from an earlier image (deferred-interior.md §9.3).
  install_remap(selected)
  selected
end

def read_page(image, ps, index)
  off = index * ps
  raise "page index out of range" if off + ps > image.bytesize

  return read_sealed_page(image, ps, index) if $enc

  p = image.byteslice(off, ps)
  # Verify the per-page checksum (v7) before trusting any header field (format.md *Page header*).
  raise "page checksum mismatch (corrupted page)" unless page_crc(p) == p.byteslice(12, 4).unpack1("N")
  raise "reserved page flags set" unless p.getbyte(1).zero? # v56: on every page type
  $reached << index if $reached
  { type: p.getbyte(0), flags: p.getbyte(1), item_count: p.byteslice(4, 4).unpack1("N"),
    next_page: p.byteslice(8, 4).unpack1("N"), payload: p.byteslice(PAGE_HEADER, ps - PAGE_HEADER) }
end

# Read an encrypted body page (encrypted.md §4): the stored tag must equal the one the pointer that
# named the page bound, then it decrypts. A chain page's successor tag is recorded for the next read
# and stripped from the payload, so callers see the plaintext layout's fields.
def read_sealed_page(image, ps, index)
  stored = image.byteslice(index * ps, ps)
  expected = $enc[:tags][index] or raise "no pointer named page #{index}"
  nonce = stored.byteslice(ps - RESERVE, 24)
  tag = stored.byteslice(ps - TAG_LEN, TAG_LEN)
  raise "page does not match the pointer that names it" unless tag == expected

  body = Xaes.open($enc[:page_key], nonce, stored.byteslice(0, ps - RESERVE) + tag, ad_prefix(1, index))
  raise "page fails authentication" if body.nil?
  raise "encrypted page carries a CRC" unless body.byteslice(12, 4) == "\x00".b * 4

  $reached << index if $reached
  type = body.getbyte(0)
  nxt = body.byteslice(8, 4).unpack1("N")
  payload = body.byteslice(PAGE_HEADER, ps - RESERVE - PAGE_HEADER)
  raise "reserved page flags set" unless body.getbyte(1).zero? # v56: on every page type
  if [PAGE_OVERFLOW, 7].include?(type)
    succ = payload.byteslice(0, TAG_LEN)
    raise "the last chain page carries a successor tag" if nxt.zero? && succ != ZERO_TAG

    $enc[:tags][nxt] = succ unless nxt.zero?
    payload = payload.byteslice(TAG_LEN, payload.bytesize - TAG_LEN)
  end
  { type: type, flags: body.getbyte(1), item_count: body.byteslice(4, 4).unpack1("N"),
    next_page: nxt, payload: payload }
end

# Unlock an encrypted image for decoding (encrypted.md §5, §6): select the key-block copy, unwrap it
# with whichever known host key opens it, derive the subkeys, authenticate the selected meta over its
# manifest chain, and record the catalog root's tag.
def unlock_image(image, ps, meta)
  block = select_key_block(image.byteslice(2 * ps, ps), image.byteslice(3 * ps, ps))
  dek = DECODE_KEYS.lazy.map { |key| unwrap_key_block(block, key) }.find(&:itself) or raise "the key block does not unwrap"
  $enc = { ps: ps, tags: {}, page_key: Xaes.page_key(dek), meta_key: Xaes.meta_key(dek) }
  m = image.byteslice(meta[:slot] * ps, ps).dup
  nonce = m.byteslice(ps - RESERVE, 24)
  tag = m.byteslice(ps - TAG_LEN, TAG_LEN)
  m[32, 4] = u32(0)
  m[ps - RESERVE, RESERVE] = "\x00".b * RESERVE
  # The manifest-overflow chain the tag also covers: each page's index, then its bytes.
  chain = "".b
  id = m.byteslice(36, 4).unpack1("N")
  m.byteslice(44, 4).unpack1("N").times do
    raise "manifest chain leaves the image" if id.zero? || (id + 1) * ps > image.bytesize

    page = image.byteslice(id * ps, ps)
    chain << u32(id) << page
    id = page.byteslice(8, 4).unpack1("N")
  end
  raise "meta page fails authentication" if Xaes.open($enc[:meta_key], nonce, tag, ad_prefix(2, meta[:slot]) + m + chain).nil?

  $enc[:tags][meta[:root_page]] = meta[:root_tag]
  $enc[:tags][meta[:free_head]] = meta[:free_tag] unless meta[:free_head].zero?
end

# Decode a composite-type catalog entry's body (inverse of composite_type_entry_bytes); the caller
# has consumed the entry_kind byte. A nested-composite field stores the referenced type's NAME.
# A domain column's entry bytes (v58, format.md *Domain entry*): a direct use is type_code 22, flags
# (bit1 not_null, bit3 + text, bit6 + collation, bit7 generated), the name, the expression text and
# the collation; an element use (`d[]`) is an array column whose element descriptor is 22 + name.
def domain_column_bytes(c)
  out = +"".b
  flags = c[:not_null] ? 0b10 : 0
  flags |= 0b100_0000 if c[:collation]
  flags |= 0b1000_1000 if c[:generated]
  dn = c[:domain].delete_suffix("[]")
  flags |= 0b1000 if c[:default_expr]
  if c[:domain].end_with?("[]")
    out << [15, flags, 22].pack("CCC") << u16(dn.bytesize) << dn.b
  else
    out << [22, flags].pack("CC") << u16(dn.bytesize) << dn.b
  end
  text = c[:default_expr] || c[:generated]
  out << u16(text.bytesize) << text.b if text
  out << generated_flags_bytes(c)
  out << u16(c[:collation].bytesize) << c[:collation].b if c[:collation]
  out
end

# A domain entry's BODY (format.md *Domain entry*, v58): the base type descriptor (code 22 + name for
# a domain base, 15 + 22 + name for an array of one, else a column's type code and typmod slot), the
# flags (bit0 not_null, bit1 has_default, bit2 has_collation), the NOT NULL name, default text and
# collation as flagged, then check_count u16 and per check name, flags (bit0 not_valid), text.
def domain_entry_body(d)
  out = +"".b
  base = d[:base]
  bname = base.delete_suffix("[]")
  if $dtypes.key?(bname)
    out << [15].pack("C") if base.end_with?("[]")
    out << [22].pack("C") << u16(bname.bytesize) << bname.b
  elsif (elem = array_elem(base))
    out << [15].pack("C")
    push_array_element_type(out, elem, d)
  elsif (relem = range_elem(base))
    out << [17].pack("C") << scalar_ref(relem)
  elsif enum_labels(base)
    out << [21].pack("C") << u16(base.bytesize) << base.b
  elsif (h = host_type_of(base))
    out << host_ref(h) # a host base (v67)
  elsif composite_fields(base)
    out << [14].pack("C") << u16(base.bytesize) << base.b
  else
    out << scalar_ref(base, d) # the base's reference carries its typmod (v74)
  end
  flags = (d[:not_null] ? 1 : 0) | (d[:default] ? 2 : 0) | (d[:collation] ? 4 : 0)
  out << [flags].pack("C")
  out << u16(d[:not_null].bytesize) << d[:not_null].b if d[:not_null]
  out << u16(d[:default].bytesize) << d[:default].b if d[:default]
  out << u16(d[:collation].bytesize) << d[:collation].b if d[:collation]
  out << u16(d[:checks].size)
  d[:checks].each do |cname, text, not_valid, deps|
    # check_flags: bit0 not_valid, bit1 has_host_deps (v84), the list after the text.
    deps ||= []
    out << u16(cname.bytesize) << cname.b << [(not_valid ? 1 : 0) | (deps.empty? ? 0 : 2)].pack("C")
    out << u16(text.bytesize) << text.b
    write_host_deps(out, deps) unless deps.empty?
  end
  out
end

# A generated column's generated_flags byte (v84, ../design/builtin-registration.md §7 step 7a), after
# its expression text: bit0 has_host_deps, then the v31 list. Nothing for a column that is not
# generated.
def generated_flags_bytes(c)
  return "".b unless c[:generated]

  deps = c[:generated_host_deps] || []
  out = [deps.empty? ? 0 : 1].pack("C")
  write_host_deps(out, deps) unless deps.empty?
  out
end

# Read a generated_flags byte: a reserved bit, or bit0 on a virtual column, is corrupt.
def read_generated_flags(buf, pos, virtual)
  gb, pos = take(buf, pos, 1)
  g = gb.getbyte(0)
  raise "reserved generated_flags bit set" if (g & ~1 & 0xff) != 0
  return [[], pos] if g.zero?
  raise "a virtual generated column with host-function dependencies" if virtual

  read_host_deps(buf, pos)
end

# Decode a domain entry (inverse of domain_entry_body), validating the flags, the check order, and
# that no check takes the NOT NULL constraint's name.
def decode_domain_entry(name, buf, pos)
  str = lambda do |p|
    l, p = take(buf, p, 2)
    v, p = take(buf, p, l.unpack1("n"))
    [v.force_encoding("UTF-8"), p]
  end
  cb, pos = take(buf, pos, 1)
  code = cb.getbyte(0)
  precision = scale = varchar_len = tm = nil
  case code
  when 22, 14, 21
    base, pos = str.call(pos)
  when TYPE_REF_SCALAR
    # A preloaded or host base (v74): its reference; a host base is the host type's use name.
    base, btm, _h, pos = read_type_ref(buf, pos)
    precision, scale, varchar_len, tm = btm.values_at(:precision, :scale, :varchar_len, :temporal)
  when 15
    if buf.getbyte(pos) == 22
      pos += 1
      bn, pos = str.call(pos)
      base = "#{bn}[]"
    else
      elem, etm, pos = read_array_element_type(buf, pos)
      base = "#{elem}[]"
      precision, scale, varchar_len, tm = etm.values_at(:precision, :scale, :varchar_len, :temporal)
    end
  when 17
    base, pos = read_range_elem(buf, pos)
  else
    raise "domain base type code #{code} is retired or unknown"
  end
  fb, pos = take(buf, pos, 1)
  flags = fb.getbyte(0)
  raise "reserved domain flag set" if (flags & ~0b111) != 0

  not_null = default = collation = nil
  not_null, pos = str.call(pos) if (flags & 1) != 0
  default, pos = str.call(pos) if (flags & 2) != 0
  collation, pos = str.call(pos) if (flags & 4) != 0
  nb, pos = take(buf, pos, 2)
  checks = []
  nb.unpack1("n").times do
    cname, pos = str.call(pos)
    cf, pos = take(buf, pos, 1)
    raise "reserved domain check flag set" if (cf.getbyte(0) & ~3 & 0xff) != 0

    text, pos = str.call(pos)
    cdeps = []
    cdeps, pos = read_host_deps(buf, pos) if (cf.getbyte(0) & 2) != 0
    raise "domain check names are not strictly ascending" if checks.any? && checks.last[0].b >= cname.b
    raise "a domain check has the NOT NULL constraint's name" if cname == not_null

    checks << [cname, text, (cf.getbyte(0) & 1) == 1] + (cdeps.empty? ? [] : [cdeps])
  end
  [dtype(name.dup.force_encoding("UTF-8"), base, not_null: not_null, default: default,
         collation: collation, checks: checks, precision: precision, scale: scale,
         varchar_len: varchar_len, temporal: tm), pos]
end

def decode_composite_type_entry(buf, pos)
  nl, pos = take(buf, pos, 2)
  name, pos = take(buf, pos, nl.unpack1("n"))
  fc, pos = take(buf, pos, 2)
  fields = []
  fc.unpack1("n").times do
    fnl, pos = take(buf, pos, 2)
    fname, pos = take(buf, pos, fnl.unpack1("n"))
    tcb, pos = take(buf, pos, 1)
    code = tcb.getbyte(0)
    domain = nil
    precision = nil
    scale = nil
    if code == 14 || code == 21 || code == 22 # a nested composite (v9), enum (v57), or domain (v58)
      tnl, pos = take(buf, pos, 2)
      tname, pos = take(buf, pos, tnl.unpack1("n"))
      type = tname
      domain = tname if code == 22
    elsif code == TYPE_REF_SCALAR
      # A preloaded or host field (v74): its reference; a host field's type is the host type's use
      # name, erased below.
      type, elem_tm, _h, pos = read_type_ref(buf, pos)
    elsif code == 15 && buf.getbyte(pos) == 22
      tnl, pos = take(buf, pos + 1, 2)
      tname, pos = take(buf, pos, tnl.unpack1("n"))
      type = "#{tname}[]"
      domain = type
    elsif code == 15
      # An array-typed field (spec/design/array.md §12): the element-type descriptor (inverse of
      # the code-15 branch above), then (below) the flags byte. The type string carries the "[]".
      elem, elem_tm, pos = read_array_element_type(buf, pos)
      type = "#{elem}[]"
    elsif code == 17
      # A range-typed field (v41): the element's reference, then (below) the flags byte. The type
      # string is the range's canonical name.
      type, pos = read_range_elem(buf, pos)
    else
      raise "composite field type code #{code} is retired or unknown"
    end
    fl, pos = take(buf, pos, 1)
    raise "reserved composite field flag set" if (fl.getbyte(0) & ~0b1) != 0

    not_null = (fl.getbyte(0) & 1) != 0
    varchar_len = tm = nil
    # A field's typmod is its reference's, an array field's its element's (v59, v74).
    precision, scale, varchar_len, tm = elem_tm.values_at(:precision, :scale, :varchar_len, :temporal) if elem_tm
    fields << { name: fname, type: type, not_null: not_null, precision: precision, scale: scale,
                varchar_len: varchar_len, temporal: tm }.merge(domain ? { domain: domain } : {})
  end
  [{ name: name, fields: fields }, pos]
end

def decode_table_entry(buf, pos, state: true)
  name_len, pos = take(buf, pos, 2)
  name, pos = take(buf, pos, name_len.unpack1("n"))
  col_count, pos = take(buf, pos, 2)
  columns = []
  col_count.unpack1("n").times do
    cnl, pos = take(buf, pos, 2)
    cname, pos = take(buf, pos, cnl.unpack1("n"))
    tc, pos = take(buf, pos, 1)
    if tc.getbyte(0) == 22
      # A domain column (v58): flags, the domain's name, the expression text, the collation.
      df, pos = take(buf, pos, 1)
      f = df.getbyte(0)
      raise "invalid domain column flags" if (f & ~0b1100_1010 & 0xff) != 0

      check_container_generated_flags(f)
      dname, pos = take_str(buf, pos)
      text = nil
      text, pos = take_str(buf, pos) if (f & 0b1000) != 0
      gen = (f & 0b1000_0000) != 0 ? text : nil
      gdeps = []
      gdeps, pos = read_generated_flags(buf, pos, false) if gen
      dcoll = nil
      dcoll, pos = take_str(buf, pos) if (f & 0b100_0000) != 0
      columns << { name: cname, type: dname, pk: false, not_null: (f & 0b10) != 0,
                   precision: nil, scale: nil, varchar_len: nil, default: :none,
                   default_expr: gen ? nil : text, identity: nil, collation: dcoll, temporal: nil,
                   domain: dname }.merge(gen ? { generated: gen } : {})
                 .merge(gdeps.empty? ? {} : { generated_host_deps: gdeps })
      next
    end
    # A composite column (v9, type_code 14): flags, then the type NAME in the typmod slot
    # (spec/design/composite.md §3), then (v44, flags bit3) the expression DEFAULT's text. Only
    # bit1 (not_null) and bit3 (default_is_expr) may be set.
    if tc.getbyte(0) == 14 || tc.getbyte(0) == 21 # a composite (v9) or enum (v57) column
      cflags, pos = take(buf, pos, 1)
      cf = cflags.getbyte(0)
      raise "reserved flag bit0 set (retired primary_key bit — v5)" if (cf & 0b01) != 0
      raise "invalid composite column flags (v44)" if (cf & ~0b1000_1010 & 0xff) != 0

      check_container_generated_flags(cf)
      tnl, pos = take(buf, pos, 2)
      tname, pos = take(buf, pos, tnl.unpack1("n"))
      cdefault_expr = nil
      if (cf & 0b1000) != 0
        del, pos = take(buf, pos, 2)
        de, pos = take(buf, pos, del.unpack1("n"))
        cdefault_expr = de.force_encoding("UTF-8")
      end
      cgenerated = nil
      cgenerated, cdefault_expr = cdefault_expr, nil if (cf & 0b1000_0000) != 0
      cdeps = []
      cdeps, pos = read_generated_flags(buf, pos, false) if cgenerated
      columns << { name: cname, type: tname, pk: false, not_null: (cf & 0b10) != 0,
                   precision: nil, scale: nil, varchar_len: nil, default: :none,
                   default_expr: cdefault_expr, identity: nil, collation: nil, temporal: nil }.merge(cgenerated ? { generated: cgenerated } : {})
                 .merge(cdeps.empty? ? {} : { generated_host_deps: cdeps })
      next
    end
    # An array column (v10, type_code 15): flags, then the element-type descriptor
    # (spec/design/array.md §3). The column type is the element type's string + "[]". Bit3 without
    # bit7 is an expression default (v92).
    if tc.getbyte(0) == 15
      aflags, pos = take(buf, pos, 1)
      af = aflags.getbyte(0)
      # bit0 generated_virtual (v62) only with bit7 is_generated.
      raise "generated_virtual set without is_generated" if (af & 0b1000_0001) == 0b1

      check_container_generated_flags(af)
      elem_domain = buf.getbyte(pos) == 22
      pos += 1 if elem_domain
      etm = {}
      if elem_domain
        elem_type, pos = take_str(buf, pos)
      else
        elem_type, etm, pos = read_array_element_type(buf, pos)
      end
      agenerated = nil
      agenerated, pos = take_str(buf, pos) if (af & 0b1000) != 0
      adefault_expr = nil
      agenerated, adefault_expr = nil, agenerated if (af & 0b1000_0000).zero?
      adeps = []
      adeps, pos = read_generated_flags(buf, pos, (af & 0b1) != 0) if agenerated
      # bit6 has_collation (v36): a text[] column's collation name follows the element descriptor.
      collation = nil
      if (af & 0b100_0000) != 0
        raise "has_collation set on a non-text array column (v36)" unless TEXT_LIKE.include?(elem_type) || elem_domain

        cl, pos = take(buf, pos, 2)
        cb, pos = take(buf, pos, cl.unpack1("n"))
        collation = cb.force_encoding("UTF-8")
      end
      columns << { name: cname, type: "#{elem_type}[]", pk: false, not_null: (af & 0b10) != 0,
                   precision: etm[:precision], scale: etm[:scale], varchar_len: etm[:varchar_len],
                   default: :none, default_expr: adefault_expr, identity: nil, collation: collation,
                   temporal: etm[:temporal] }
                 .merge(agenerated ? { generated: agenerated } : {})
                 .merge(adeps.empty? ? {} : { generated_host_deps: adeps })
                 .merge((af & 0b1) != 0 ? { virtual: true } : {})
                 .merge(elem_domain ? { domain: "#{elem_type}[]" } : {})
      next
    end
    # A range column (v15, type_code 17): flags, then the element-type descriptor — one scalar code
    # (spec/design/ranges.md §3). The column type is the element's range name. Bit3
    # without bit7 is an expression default (v92).
    if tc.getbyte(0) == 17
      rflags, pos = take(buf, pos, 1)
      rf = rflags.getbyte(0)
      # bit0 generated_virtual (v62) only with bit7 is_generated.
      raise "generated_virtual set without is_generated" if (rf & 0b1000_0001) == 0b1

      check_container_generated_flags(rf)
      raise "invalid range column flags" if (rf & 0b100_0000) != 0

      rname, pos = read_range_elem(buf, pos)
      rgenerated = nil
      rgenerated, pos = take_str(buf, pos) if (rf & 0b1000) != 0
      rdefault_expr = nil
      rgenerated, rdefault_expr = nil, rgenerated if (rf & 0b1000_0000).zero?
      rdeps = []
      rdeps, pos = read_generated_flags(buf, pos, (rf & 0b1) != 0) if rgenerated
      columns << { name: cname, type: rname, pk: false, not_null: (rf & 0b10) != 0,
                   precision: nil, scale: nil, varchar_len: nil, default: :none,
                   default_expr: rdefault_expr, identity: nil, collation: nil, temporal: nil }
                 .merge(rgenerated ? { generated: rgenerated } : {})
                 .merge(rdeps.empty? ? {} : { generated_host_deps: rdeps })
                 .merge((rf & 0b1) != 0 ? { virtual: true } : {})
      next
    end
    raise "column type code #{tc.getbyte(0)} is retired or unknown" unless tc.getbyte(0) == TYPE_REF_SCALAR

    flags, pos = take(buf, pos, 1)
    f = flags.getbyte(0)
    # bit0 (primary_key through v4) is generated_virtual since v62, only with bit7 is_generated.
    raise "generated_virtual set without is_generated" if (f & 0b1000_0001) == 0b1
    # bit7 is_generated (v55): always with bit3, never with bit2 or bit4 (generated-columns.md §9).
    if (f & 0b1000_0000) != 0 && ((f & 0b1000).zero? || (f & 0b1_0100) != 0)
      raise "invalid is_generated column flags"
    end
    # bit4 is_identity + bit5 identity_always (v15) — identity_always meaningful only with bit4.
    raise "identity_always set without is_identity" if (f & 0b11_0000) == 0b10_0000
    identity = if (f & 0b1_0000) != 0
                 (f & 0b10_0000) != 0 ? :always : :by_default
               end

    # The rest of the column's type reference (v74): u16 directory index ‖ i32 typmod. A host column
    # (v67) takes only bits 1, 2, 3, 7 and 0 (virtual); its constant default is in its class's codec.
    type, ctm, h, pos = read_type_ref(buf, pos)
    precision, scale, varchar_len, tm = ctm.values_at(:precision, :scale, :varchar_len, :temporal)
    raise "invalid host column flags" if h && (f & 0b0111_0000) != 0
    # The default follows the typmod: a CONSTANT default (bit2) is a value via the value codec; an
    # EXPRESSION default (bit3, v8) is the expr-text (u16 length + UTF-8). Mutually exclusive.
    raise "column has both a constant and an expression default" if (f & 0b1100) == 0b1100

    default = :none
    default, pos = decode_value(h ? host_class_type(h) : type, buf, pos) if (f & 0b100) != 0
    default_expr = nil
    if (f & 0b1000) != 0
      el, pos = take(buf, pos, 2)
      de, pos = take(buf, pos, el.unpack1("n"))
      default_expr = de.force_encoding("UTF-8")
    end
    sdeps = []
    sdeps, pos = read_generated_flags(buf, pos, (f & 0b1) != 0) if (f & 0b1000_0000) != 0
    # The effective collation name (v17, flags bit6) — last in the per-column entry (collation.md §5).
    collation = nil
    if (f & 0b100_0000) != 0
      cl, pos = take(buf, pos, 2)
      cb, pos = take(buf, pos, cl.unpack1("n"))
      collation = cb.force_encoding("UTF-8")
    end
    generated = nil
    generated, default_expr = default_expr, nil if (f & 0b1000_0000) != 0
    columns << { name: cname, type: type, pk: false, not_null: (f & 0b10) != 0,
                 precision: precision, scale: scale, varchar_len: varchar_len, default: default,
                 default_expr: default_expr, identity: identity, collation: collation,
                 temporal: tm }.merge(generated ? { generated: generated } : {})
                 .merge(sdeps.empty? ? {} : { generated_host_deps: sdeps })
                 .merge((f & 0b1) != 0 ? { virtual: true } : {})
  end
  # The primary key (v5): member ordinals in KEY order; pk membership marks the columns.
  pk = []
  pkc, pos = take(buf, pos, 2)
  pkc.unpack1("n").times do
    ob, pos = take(buf, pos, 2)
    pk << ob.unpack1("n")
  end
  pk.each { |i| columns[i][:pk] = true }
  # CHECK constraints (v4): (name, expression text) pairs in evaluation order.
  checks = []
  cc, pos = take(buf, pos, 2)
  cc.unpack1("n").times do
    nl, pos = take(buf, pos, 2)
    cname, pos = take(buf, pos, nl.unpack1("n"))
    el, pos = take(buf, pos, 2)
    expr, pos = take(buf, pos, el.unpack1("n"))
    # v35: check_flags (bit0 has_host_deps; reserved bits must be 0), then the optional dep list.
    cfb, pos = take(buf, pos, 1)
    raise "a check_flags reserved bit is set (v35)" if (cfb.getbyte(0) & 0xFE) != 0
    check_deps = []
    check_deps, pos = read_host_deps(buf, pos) if (cfb.getbyte(0) & 1) != 0
    checks << { name: cname, expr: expr, host_deps: check_deps }
  end
  # Secondary indexes (v5): name + key-column ordinals + the v6 flags byte (bit0 unique)
  # + root page, in name order.
  indexes = []
  ic, pos = take(buf, pos, 2)
  ic.unpack1("n").times do
    nl, pos = take(buf, pos, 2)
    iname, pos = take(buf, pos, nl.unpack1("n"))
    kc, pos = take(buf, pos, 2)
    cols = []
    kc.unpack1("n").times do
      ob, pos = take(buf, pos, 2)
      ord = ob.unpack1("n")
      if ord == 0xFFFF
        # An expression key element (v26): the sentinel + u16 length + canonical text.
        el, pos = take(buf, pos, 2)
        et, pos = take(buf, pos, el.unpack1("n"))
        cols << { expr: et }
      else
        cols << ord
      end
    end
    fb, pos = take(buf, pos, 1)
    # bit0 unique (v6), bit1 has_predicate (v27), bit2 has_host_deps (v31 — extensibility.md §8.1).
    raise "reserved index flag set" if (fb.getbyte(0) & ~0b111_1111) != 0
    # v50: bit5 is_constraint — only a unique index backs a UNIQUE constraint.
    raise "a constraint index must be unique (v50)" if (fb.getbyte(0) & 32) != 0 && (fb.getbyte(0) & 1).zero?
    kb, pos = take(buf, pos, 1) # v13: index_kind byte (0 = btree, 1 = GIN); v20: 2 = GiST
    raise "reserved index kind (only 0=btree, 1=gin, 2=gist defined — v20)" if kb.getbyte(0) > 2
    exprs = cols.grep(Hash)
    raise "a GIN index cannot have expression keys" if kb.getbyte(0) == 1 && !exprs.empty?
    if kb.getbyte(0) == 2
      raise "a GiST index cannot be unique" unless (fb.getbyte(0) & 1).zero?

      # v90: use the stored result type even if the expression cannot be resolved.
      exprs.each do |key|
        case buf.getbyte(pos)
        when 17
          key[:type], pos = read_range_elem(buf, pos + 1)
        when TYPE_REF_SCALAR
          type, host, pos = read_plain_type_ref(buf, pos, "GiST expression result")
          key[:type] = host ? host_class_type(host) : type
          key[:host] = host if host
          unless host&.fetch(:gist) || STORAGE_WIDTH[key[:type]] || bytes_n_width(key[:type])
            raise "no GiST operator class for expression type #{type}"
          end
        else
          raise "invalid GiST expression result type code #{buf.getbyte(pos)}"
        end
      end
    end
    raise "a non-GiST, non-GIN index with host opclass dependencies (v86, v88)" if (fb.getbyte(0) & 64) != 0 && kb.getbyte(0).zero?
    has_predicate = (fb.getbyte(0) & 0b10) != 0
    # v45: a GiST index may be partial (the backing index of EXCLUDE … WHERE, gist.md §7.1).
    raise "a gin index cannot be partial (v27)" if has_predicate && kb.getbyte(0) == 1
    has_host_deps = (fb.getbyte(0) & 0b100) != 0
    # v87: a GiST index may record host functions without a predicate — those of the host operators
    # of the exclusion it backs (checked once the exclusions are read).
    raise "a non-btree index cannot have host-function dependencies (v31)" if has_host_deps && kb.getbyte(0) == 1
    index_root = nil
    index_root, pos = read_ptr(buf, pos) if state # v56: a definition entry carries no roots
    # v27: the partial-index predicate canonical text follows index_kind when bit1 is set.
    predicate = nil
    if has_predicate
      pl, pos = take(buf, pos, 2)
      predicate, pos = take(buf, pos, pl.unpack1("n"))
    end
    # v31: the host-function dependency list follows the predicate when bit2 is set (extensibility.md §8.1).
    host_deps = []
    host_deps, pos = read_host_deps(buf, pos) if has_host_deps
    timezone_deps = nil
    if (fb.getbyte(0) & 8) != 0
      if kb.getbyte(0) != 0 && !(kb.getbyte(0) == 2 && (has_predicate || !exprs.empty?))
        raise "timezone dependencies require a predicate or expression key"
      end
      db, pos = take(buf, pos, 1)
      dc, pos = take(buf, pos, 2)
      dynamic, count = db.getbyte(0), dc.unpack1("n")
      raise "invalid timezone dependency header" if dynamic > 1 || (dynamic == 0 && count == 0)
      timezone_deps = { dynamic: dynamic == 1, zones: [] }
      count.times do
        nl, pos = take(buf, pos, 2)
        dep_name, pos = take(buf, pos, nl.unpack1("n"))
        vl, pos = take(buf, pos, 2)
        version, pos = take(buf, pos, vl.unpack1("n"))
        cb, pos = take(buf, pos, 4)
        prev = timezone_deps[:zones].last
        raise "invalid timezone dependency order or name/version" if dep_name.empty? || version.empty? || (prev && prev[:name].b >= dep_name.b)
        timezone_deps[:zones] << { name: dep_name.force_encoding("UTF-8"), version: version.force_encoding("UTF-8"), checksum: cb.unpack1("N") }
      end
    end
    # v46: bit4 has_key_options — one option byte per key element after the timezone dependencies.
    orders = nil
    if (fb.getbyte(0) & 16) != 0
      raise "a non-btree index cannot have key options" if kb.getbyte(0) != 0
      orders = cols.map do
        ob, pos = take(buf, pos, 1)
        o = ob.getbyte(0)
        raise "reserved index key option bit set" if (o & ~0b11) != 0
        ORDER_SYMBOLS.key([(o & 1) != 0, (o & 2) != 0])
      end
      raise "index key options are all default" if orders.all? { |o| o == :asc }
    end
    # v86: bit6 has_opclass_deps — u16 count (1 … key count) ‖ per dependency a host type reference ‖
    # opclass name ‖ component ‖ u32 version.
    opclass_deps = []
    if (fb.getbyte(0) & 64) != 0
      oc, pos = take(buf, pos, 2)
      raise "invalid host opclass dependency count" if oc.unpack1("n").zero? || oc.unpack1("n") > cols.size
      oc.unpack1("n").times do
        _type, h, pos = read_plain_type_ref(buf, pos, "a host opclass dependency")
        # A GiST dependency names a type with its own GiST opclass; a GIN one (v88) a host type of a
        # class an opclass may key (varbytes, bytes(n), bool, the integers).
        raise "a host opclass dependency on a type that is not a host type with an opclass" unless h && (kb.getbyte(0) == 2 ? h[:gist] : [HOST_CLASS_VARBYTES, HOST_CLASS_BOOL, HOST_CLASS_BYTES, *HOST_INT_CLASSES.keys].include?(h[:cls]))

        opclass, pos = take_str(buf, pos)
        component, pos = take_str(buf, pos)
        vb, pos = take(buf, pos, 4)
        raise "an empty host opclass dependency name or component" if opclass.empty? || component.empty?

        opclass_deps << { type: h, opclass: opclass.force_encoding("UTF-8"), component: component.force_encoding("UTF-8"), version: vb.unpack1("N") }
      end
    end
    indexes << { name: iname, cols: cols, unique: (fb.getbyte(0) & 1) != 0, constraint: (fb.getbyte(0) & 32) != 0, orders: orders, opclass_deps: opclass_deps,
                 kind: { 1 => "gin", 2 => "gist" }.fetch(kb.getbyte(0), "btree"),
                 root_page: index_root, predicate: predicate, host_deps: host_deps, timezone_deps: timezone_deps }
  end
  # Foreign keys (v11): name + local ordinals + referenced table + referenced ordinals + the
  # actions byte, in name order. An FK owns no B-tree (no root page).
  fks = []
  fc, pos = take(buf, pos, 2)
  fc.unpack1("n").times do
    nl, pos = take(buf, pos, 2)
    fname, pos = take(buf, pos, nl.unpack1("n"))
    lc, pos = take(buf, pos, 2)
    local = []
    lc.unpack1("n").times do
      ob, pos = take(buf, pos, 2)
      local << ob.unpack1("n")
    end
    rtl, pos = take(buf, pos, 2)
    rtable, pos = take(buf, pos, rtl.unpack1("n"))
    rc, pos = take(buf, pos, 2)
    ref = []
    rc.unpack1("n").times do
      ob, pos = take(buf, pos, 2)
      ref << ob.unpack1("n")
    end
    raise "fk column count mismatch (local != ref)" if local.size != ref.size

    ab, pos = take(buf, pos, 1)
    raise "reserved fk action bits set / unsupported action code" \
      if (ab.getbyte(0) & 0b1000_0000) != 0 || (ab.getbyte(0) & 0b111) > 4 || ((ab.getbyte(0) >> 3) & 0b111) > 4
    fks << { name: fname, local: local, ref_table: rtable, ref: ref, actions: ab.getbyte(0) }
  end
  # EXCLUDE constraints (v21): name + backing GiST index name + the (column ordinal, operator) element
  # vector, in name order (spec/design/gist.md §7/§8).
  exclusions = []
  ec, pos = take(buf, pos, 2)
  ec.unpack1("n").times do
    nl, pos = take(buf, pos, 2)
    ename, pos = take(buf, pos, nl.unpack1("n"))
    il, pos = take(buf, pos, 2)
    iname, pos = take(buf, pos, il.unpack1("n"))
    elc, pos = take(buf, pos, 2)
    elements = []
    elc.unpack1("n").times do
      ob, pos = take(buf, pos, 2)
      opb, pos = take(buf, pos, 1)
      raise "unsupported exclusion operator code (only 0=&&, 1==, 2=host — v87)" if opb.getbyte(0) > 2
      if opb.getbyte(0) == 2
        # v87: u16 symbol ‖ the right operand's type reference (a host type with its own opclass).
        sym, pos = take_str(buf, pos)
        raise "an exclusion host operator with no symbol" if sym.empty?

        _type, h, pos = read_plain_type_ref(buf, pos, "an exclusion host operator's right type")
        raise "an exclusion host operator over a type without its own GiST opclass" unless h && h[:gist]

        elements << [ob.unpack1("n"), { host: sym.force_encoding("UTF-8"), right: h }]
      else
        elements << [ob.unpack1("n"), { 0 => "&&", 1 => "=" }.fetch(opb.getbyte(0))]
      end
    end
    exclusions << { name: ename, index: iname, elements: elements }
  end
  indexes.each do |ix|
    if ix[:cols].any?(Hash)
      raise "an exclusion index cannot have expression keys" if exclusions.any? { |ex| ex[:index] == ix[:name] }

      next
    end
    next unless ix[:kind] == "gist" && ix[:predicate].nil? && !ix[:host_deps].empty?
    next if exclusions.any? { |ex| ex[:index] == ix[:name] && ex[:elements].any? { |_, op| op.is_a?(Hash) } }

    raise "a whole GiST index with host-function dependencies backs no exclusion with a host operator (v87)"
  end
  root = nil
  row_count = nil
  if state
    root, pos = read_ptr(buf, pos)
    count_raw, pos = take(buf, pos, 8)
    row_count = count_raw.unpack1("q>")
    raise "negative table row_count" if row_count.negative?
    raise "root_data_page/row_count invariant violated" unless root.zero? == row_count.zero?
  end

  [{ name: name, columns: columns, pk: pk, checks: checks, indexes: indexes, fks: fks,
     exclusions: exclusions, root_data_page: root, row_count: row_count }, pos]
end

# --- v56: reading the catalog tree (format.md *Catalog*) --------------------------------------------

CATALOG_COLS = leaf_columns(CATALOG_TABLE[:columns], []).freeze

# In-order walk of the catalog tree -> [[key, body], ...] in ascending key order. `visit`, when
# given, is called with every page the walk is about to read: each node, and each overflow page of
# a body stored out of line.
def read_catalog_entries(image, ps, root_page, visit = nil)
  raise "the catalog has no root page" if root_page.zero?

  entries = []
  seen = Set.new
  fetch = lambda do |p|
    visit&.call(p)
    read_page(image, ps, p)
  end
  walk = lambda do |idx|
    raise "catalog tree page reached twice" unless seen.add?(idx)

    visit&.call(idx)
    pg = read_page(image, ps, idx)
    case pg[:type]
    when PAGE_LEAF
      keys, regions = parse_pax_leaf(pg[:payload], pg[:item_count], CATALOG_COLS)
      keys.each_with_index do |key, i|
        body = leaf_value(regions[0], CATALOG_COLS[0], i, fetch)
        raise "a catalog entry has no body" if body.nil?

        entries << [key.b, body.b]
      end
    when PAGE_INTERIOR
      interior_children(pg, idx).each { |child| visit_child(child, walk) }
    else
      raise "expected a B-tree node page, got type #{pg[:type]}"
    end
  end
  walk.call(root_page)
  entries.each_cons(2) { |a, b| raise "catalog keys are not ascending" unless (a[0] <=> b[0]) == -1 }
  entries
end

# A catalog key as [group, name (nil for the database entry), suffix]. The name is recovered by
# undoing the text-terminated-escape encoding; a malformed key is corruption.
def split_catalog_key(key)
  group = key.getbyte(0) or raise "empty catalog key"
  raise "unknown catalog group #{group}" if group > CAT_CAST

  if group == CAT_DATABASE
    raise "the database entry's key is longer than its group byte" unless key.bytesize == 1

    return [group, nil, "".b]
  end
  name = +"".b
  i = 1
  loop do
    b = key.getbyte(i) or raise "unterminated catalog key"
    if b.zero?
      case key.getbyte(i + 1)
      when 0x01
        i += 2
        break
      when 0xFF
        name << 0
        i += 2
      else raise "malformed catalog key"
      end
    else
      name << b
      i += 1
    end
  end
  suffix = key.byteslice(i..)
  raise "catalog key suffix of #{suffix.bytesize} bytes in group #{group}" unless suffix.bytesize == (group == CAT_STATS ? 5 : 0)
  raise "catalog name is not valid UTF-8" unless name.dup.force_encoding("UTF-8").valid_encoding?

  [group, name, suffix]
end

# Decode the catalog's entries (as read_catalog_entries returns them) into its objects. Each v56 body
# is given back the fields its key carries and handed to the entry's decoder, which must consume it
# whole. A table's definition is joined with its state entry: root_data_page, row_count, and each
# index's root_page. Sets $ctypes as it reads the composite types.
def decode_catalog(entries)
  types = []
  sequences = []
  collations = []
  tables = []
  views = []
  statistics = []
  functions = []
  expected = {}
  stats_entries = []
  states = {}
  database = false
  whole = lambda do |what, buf, pos|
    raise "trailing bytes in a #{what} entry" unless pos == buf.bytesize
  end
  $ctypes ||= {}
  $etypes ||= {}
  $read_htypes = {}
  domains = {}
  # The type directory (v74, group 10) sorts last but every reference reads through it: read it first.
  $read_dir = entries.filter_map do |key, body|
    group, name, = split_catalog_key(key)
    decode_type_dir_entry(name, body) if group == CAT_TYPEDIR
  end
  entries.each do |key, body|
    group, name, suffix = split_catalog_key(key)
    named = name && (u16(name.bytesize) + name)
    case group
    when CAT_DATABASE
      raise "the database entry has a body" unless body.empty?

      database = true
    when CAT_TYPE
      buf = named + body
      ct, pos = decode_composite_type_entry(buf, 0)
      whole.call("composite type", buf, pos)
      types << ct
      $ctypes[ct[:name]] = ct[:fields]
    when CAT_SEQUENCE
      buf = named + body
      sq, pos = decode_sequence_entry(buf, 0)
      whole.call("sequence", buf, pos)
      sequences << sq
    when CAT_COLLATION
      raise "empty collation entry" if body.empty?

      buf = body.byteslice(0, 1) + named + body.byteslice(1..)
      c, pos = decode_collation_entry(buf, 0)
      whole.call("collation", buf, pos)
      collations << c
    when CAT_TABLE
      buf = named + body
      entry, pos = decode_table_entry(buf, 0, state: false)
      whole.call("table definition", buf, pos)
      tables << entry
    when CAT_STATE
      states[name] = body
    when CAT_STATS
      column = suffix.byteslice(0, 2)
      kind = suffix.getbyte(2)
      ordinal = suffix.byteslice(3, 2)
      raise "a statistics summary's item_ordinal is not 0" if kind.zero? && ordinal != u16(0)

      # Decoded once every column's type is erased (below): a host or domain column's statistics
      # values are its class's (base type's) values.
      stats_entries << ([kind].pack("C") + named + column + (kind.zero? ? "".b : ordinal) + body)
    when CAT_VIEW
      buf = named + body
      v, pos = decode_view_entry(buf, 0)
      whole.call("view", buf, pos)
      views << v
    when CAT_DOMAIN
      dt, pos = decode_domain_entry(name, body, 0)
      whole.call("domain", body, pos)
      raise "type #{dt[:name]} is both a domain and another type" if $ctypes.key?(dt[:name]) || $etypes.key?(dt[:name])

      types << dt
      domains[dt[:name]] = dt
    when CAT_TYPEDIR
      nil # read above
    when CAT_FUNCTION
      functions << decode_function_entry(name, body)
    when CAT_OPERATOR, CAT_AGGREGATE, CAT_CAST
      functions << decode_def_entry(group, name, body)
    when CAT_ENUM
      et, pos = decode_enum_type_entry(name, body, 0)
      whole.call("enum type", body, pos)
      raise "type #{et[:name]} is both a composite and an enum type" if $ctypes.key?(et[:name])

      types << et
      $etypes[et[:name]] = et[:labels]
    end
  end
  raise "the catalog has no database entry" unless database

  check_type_directory!

  # Erase every domain use (v58): the domains read last (group 9), the tables and fields before.
  $dtypes = domains
  domains.each_key do |dn|
    seen = []
    cur = dn
    while (d = domains[cur])
      raise "a cycle of domain bases" if seen.include?(cur)

      seen << cur
      cur = d[:base].delete_suffix("[]")
    end
  end
  check_domain = lambda do |m|
    erased = erase_domain_decl(m[:domain]) or raise "type code 22 names no domain #{m[:domain]}"
    raise "an array of a domain over an array" if m[:domain].end_with?("[]") && erased[0].end_with?("[][]")

    m.merge(erased[1]).merge(type: erased[0])
  end
  # Then erase every host type use (v67) to bytea with its descriptor. A host type's name is no
  # composite, enum or domain name.
  $read_htypes.each_key do |hn|
    raise "type #{hn} is both a host type and a catalog type" if $ctypes.key?(hn) || $etypes.key?(hn) || domains.key?(hn)
  end
  erase = ->(m) { erase_host_member(m[:domain] ? check_domain.call(m) : m, $read_htypes) }
  types.each do |t|
    next unless t[:fields]

    t[:fields] = t[:fields].map(&erase)
    $ctypes[t[:name]] = t[:fields]
  end
  tables.each do |t|
    t[:columns] = t[:columns].map(&erase)
    # Each host-class key consumes one dependency in key order, even when two
    # keys use the same column. Only the host knows which class names it offers.
    t[:indexes].each do |ix|
      next unless ix[:kind] == "gist"

      types_by_key = ix[:cols].filter_map do |ci|
        host = gist_key_type(t, ci)[:host]
        host[:name] if host && host[:gist]
      end
      unless ix[:opclass_deps].map { |d| d[:type][:name] } == types_by_key
        raise "GiST index #{ix[:name]} has mismatched host opclass dependencies"
      end
    end
  end
  stats_entries.each do |buf|
    pos = decode_statistics_entry(buf, 0, tables, statistics, expected)
    whole.call("statistics", buf, pos)
  end

  # Every table definition has exactly one state entry, and the reverse.
  unless tables.map { |t| t[:name].b }.sort == states.keys.sort
    raise "table definitions and table state entries do not pair"
  end

  tables.each do |t|
    st = states.fetch(t[:name].b)
    root, pos = read_ptr(st, 0)
    count_raw, pos = take(st, pos, 8)
    row_count = count_raw.unpack1("q>")
    raise "negative table row_count" if row_count.negative?
    raise "root_data_page/row_count invariant violated" unless root.zero? == row_count.zero?

    t[:indexes].each do |ix|
      ix[:root_page], pos = read_ptr(st, pos)
    end
    raise "a table state entry has the wrong length" unless pos == st.bytesize

    t[:root_data_page] = root
    t[:row_count] = row_count
  end
  # Materialized views (v63, materialized-views.md §5): each pairs with a table definition of its name
  # whose columns are its output columns and which carries no constraint; an unpopulated one has no
  # rows; a table shares a name only with a materialized view; a dependency on one is kind 1.
  view_by_name = views.to_h { |v| [v[:name].b, v] }
  tables.each do |t|
    v = view_by_name[t[:name].b]
    next unless v
    raise "a table shares its name with a view that is not materialized" unless v[:materialized]
  end
  views.each do |v|
    v[:deps].each do |d|
      next unless d[:kind].zero?

      dv = view_by_name[d[:name].b]
      raise "a table dependency names a materialized view" if dv && dv[:materialized]
    end
    next unless v[:materialized]

    t = tables.find { |tb| tb[:name].b == v[:name].b } or raise "a materialized view with no table"
    raise "a materialized view's columns differ from its table's" unless t[:columns].map { |c| c[:name] } == v[:columns]
    raise "a materialized view's table has constraints" unless t[:checks].to_a.empty? && t[:fks].to_a.empty? &&
                                                              t[:exclusions].to_a.empty? &&
                                                              t[:pk].to_a.empty?
    t[:columns].each do |c|
      raise "a materialized view's column has a constraint" if c[:not_null] || c[:default] != :none ||
                                                               c[:default_expr] || c[:identity] || c[:generated] ||
                                                               c[:virtual]
    end
    raise "an unpopulated materialized view has rows" if !v[:populated] && t[:row_count].positive?
  end
  expected.each do |(table, column), (mcv_count, histogram_count, term_count)|
    item = statistics.find { |s| s[:table] == table && s[:column] == column }
    raise "incomplete statistics group" unless item && item[:mcv].size == mcv_count &&
                                               item[:histogram].size == histogram_count &&
                                               (item[:terms] ? item[:terms][:entries].size : 0) == term_count
  end
  { types: types, sequences: sequences, collations: collations, tables: tables,
    statistics: statistics, views: views, functions: functions }
end

# Read one value via the value codec (inverse of encode_value): a presence tag, then — when
# present — the type's body. 0x01 = NULL. Shared by row records and the catalog default.
# Decode a decimal value's body (flags + u16 scale + u16 ndigits + base-10^4 groups). Shared by the
# inline decimal branch and by external reconstruction (a spilled decimal's payload is this body).
def decode_decimal_body(buf, pos)
  fb, pos = take(buf, pos, 1)
  scb, pos = take(buf, pos, 2)
  ndb, pos = take(buf, pos, 2)
  coeff = 0
  ndb.unpack1("n").times do
    gb, pos = take(buf, pos, 2)
    raise "decimal digit group out of range" if gb.unpack1("n") > 9999

    coeff = coeff * 10_000 + gb.unpack1("n")
  end
  [render_decimal((fb.getbyte(0) & 1) != 0, scb.unpack1("n"), coeff), pos]
end

# Reconstruct a value from the P(v) content gathered from its overflow chain (large-values.md §12).
# An array, range or composite — spillable like the other variable-width types (format.md *Column
# classes*) — has its value body as its payload, which must be wholly consumed.
def value_from_payload(type, payload)
  container = if (elem = array_elem(type))
                ->(buf) { decode_array_body(elem, buf, 0) }
              elsif (relem = range_elem(type))
                ->(buf) { decode_range_body(relem, buf, 0) }
              elsif (fields = composite_fields(type))
                ->(buf) { decode_composite_body(fields, buf, 0) }
              end
  if container
    value, pos = container.call(payload)
    raise "a #{type} payload has #{payload.bytesize - pos} trailing byte(s)" unless pos == payload.bytesize

    return value
  end

  case type
  when "text", "bpchar" then payload.dup.force_encoding("UTF-8")
  when "bytea" then payload.dup.force_encoding("ASCII-8BIT")
  when "json", "jsonpath" then payload.dup.force_encoding("UTF-8")
  when "jsonb" then decode_jsonb_body(payload, 0).first
  when "decimal" then decode_decimal_body(payload, 0).first
  else raise "a non-spillable type was stored external"
  end
end

# The tag ending an encrypted external value's pointer (encrypted.md §2), recorded for its chain.
def read_pointer_tag(first, buf, pos)
  return pos unless $enc

  tag, pos = take(buf, pos, TAG_LEN)
  $enc[:tags][first] = tag.b
  pos
end

# Gather `len` bytes of an external value's payload by following its overflow chain from `first`:
# each page is page_type 4, carries item_count payload bytes, chained via next_page (0 terminates).
def read_overflow_chain(first, len, fetch)
  out = +"".b
  seen = Set.new
  p = first
  while out.bytesize < len
    raise "overflow chain ended before the value length" if p.zero?
    raise "overflow chain revisits a page" unless seen.add?(p)
    # Chain exclusivity (large-values.md §15): a rewritten record may keep an unchanged value's chain,
    # but no two records of one generation share a chain page.
    raise "overflow page #{p} is referenced twice" if $claimed && !$claimed.add?(p)

    pg = fetch.call(p)
    raise "expected an overflow page" unless pg[:type] == PAGE_OVERFLOW

    n = pg[:item_count]
    raise "overflow page slab out of range" if n.zero? || n > pg[:payload].bytesize || out.bytesize + n > len

    out << pg[:payload].byteslice(0, n)
    p = pg[:next_page]
  end
  out
end

# Read one value via the value codec (inverse of encode_value/emit_record): a presence tag, then —
# when present-inline — the type's body, or — when external (0x02) — a pointer whose payload is
# gathered from the overflow chain via `fetch` and reconstructed by type (large-values.md §12).
# `fetch` is nil only where no value can be external (a catalog default). 0x01 = NULL.
def decode_value(type, buf, pos, fetch = nil)
  tag, pos = take(buf, pos, 1)
  t = tag.getbyte(0)
  return [nil, pos] if t == 0x01
  if t == TAG_EXTERNAL
    fpb, pos = take(buf, pos, 4)
    lnb, pos = take(buf, pos, 4)
    pos = read_pointer_tag(fpb.unpack1("N"), buf, pos)
    raise "external value with no overflow reader" if fetch.nil?

    return [value_from_payload(type, read_overflow_chain(fpb.unpack1("N"), lnb.unpack1("N"), fetch)), pos]
  end
  if t == TAG_INLINE_COMP
    rlb, pos = take(buf, pos, 4)
    clb, pos = take(buf, pos, 2)
    comp, pos = take(buf, pos, clb.unpack1("n"))
    return [value_from_payload(type, LZ4.decompress(comp, rlb.unpack1("N"))), pos]
  end
  if t == TAG_EXTERNAL_COMP
    fpb, pos = take(buf, pos, 4)
    slb, pos = take(buf, pos, 4)
    rlb, pos = take(buf, pos, 4)
    pos = read_pointer_tag(fpb.unpack1("N"), buf, pos)
    raise "external value with no overflow reader" if fetch.nil?

    comp = read_overflow_chain(fpb.unpack1("N"), slb.unpack1("N"), fetch)
    return [value_from_payload(type, LZ4.decompress(comp, rlb.unpack1("N"))), pos]
  end
  raise "invalid value presence tag" unless t.zero?

  if (elem = array_elem(type))
    # An array value body (inverse of encode_array_body): ndim/flags/dims, optional bitmap, elements.
    return decode_array_body(elem, buf, pos)
  end

  if (relem = range_elem(type))
    # A range value body (inverse of encode_range_body): flags byte + present bound bodies.
    return decode_range_body(relem, buf, pos)
  end

  if (fields = composite_fields(type))
    # A composite value body (inverse of encode_composite_body): bitmap, then each present field.
    return decode_composite_body(fields, buf, pos)
  end

  if (labels = enum_labels(type))
    # An enum value body (v57): sort_key_len u8, the sort key — a key no label has is corrupt.
    kl, pos = take(buf, pos, 1)
    key, pos = take(buf, pos, kl.getbyte(0))
    pair = labels.find { |_, k| k == key } or raise "a stored value names no label of enum #{type}"
    return [pair[0], pos]
  end

  case type
  when "text", "bpchar"
    sb, pos = take_varbytes(buf, pos)
    [sb.dup.force_encoding("UTF-8"), pos]
  when "boolean"
    bb, pos = take(buf, pos, 1)
    [bb.getbyte(0) == 1, pos]
  when "decimal"
    decode_decimal_body(buf, pos)
  when "bytea"
    bb, pos = take_varbytes(buf, pos)
    [bb.dup.force_encoding("ASCII-8BIT"), pos] # raw bytes, no UTF-8 assertion
  when "uuid"
    ub, pos = take(buf, pos, 16) # fixed 16 bytes, no length prefix
    [uuid_from_bytes(ub), pos]
  when ->(t) { bytes_n_width(t) }
    bb, pos = take(buf, pos, bytes_n_width(type)) # a host bytes(n): n raw bytes
    [bb.dup.force_encoding("ASCII-8BIT"), pos]
  when "json", "jsonpath"
    # verbatim text, length-prefixed like text (spec/design/json.md §4); a jsonpath's canonical text
    # in the same form (v75, ../design/jsonpath.md §1)
    sb, pos = take_varbytes(buf, pos)
    [sb.dup.force_encoding("UTF-8"), pos]
  when "jsonb"
    decode_jsonb_body(buf, pos) # the self-delimiting tagged-node tree (§2)
  when "interval"
    mb, pos = take(buf, pos, 4)
    db, pos = take(buf, pos, 4)
    ub, pos = take(buf, pos, 8)
    [[mb.unpack1("l>"), db.unpack1("l>"), ub.unpack1("q>")], pos]
  when "f64"
    vb, pos = take(buf, pos, 8)
    [vb.unpack1("G"), pos] # a canonical-NaN body unpacks to a Float NaN; content_equal? handles ==
  when "f32"
    vb, pos = take(buf, pos, 4)
    [vb.unpack1("g"), pos]
  else
    vb, pos = take(buf, pos, WIDTH.fetch(type))
    v = decode_int(WIDTH.fetch(type), vb)
    # A time outside 0 ..= 24:00:00 is no time at all (v66, ../design/time.md §5).
    raise "time value out of range: #{v}" if type == "time" && !(0..86_400_000_000).cover?(v)

    [v, pos]
  end
end

# Read an unsigned LEB128 varint (inverse of write_uvarint, spec/design/json.md §2.1) -> [value, pos].
def read_uvarint(buf, pos)
  result = 0
  shift = 0
  loop do
    b, pos = take(buf, pos, 1)
    byte = b.getbyte(0)
    result |= (byte & 0x7f) << shift
    return [result, pos] if (byte & 0x80).zero?

    shift += 7
    raise "jsonb varint overflows u64" if shift >= 64
  end
end

# Read a varbytes body (v94): a varint byte length of at most five bytes, the shortest encoding of a
# u32, then that many bytes -> [bytes, pos].
def take_varbytes(buf, pos)
  start = pos
  len, pos = read_uvarint(buf, pos)
  raise "a value length is not a shortest-form u32 varint" if len > 0xFFFF_FFFF || write_uvarint(len).bytesize != pos - start

  take(buf, pos, len)
end

# Decode a jsonb node body (inverse of encode_jsonb_body, spec/design/json.md §2.1) into the tagged
# Ruby form -> [node, pos]. A nonzero flag nibble or the reserved NTAG_STRING_DICT (0x5) is data
# corruption (XX001 in the cores). Numbers decode to [:num, rendered-decimal-string].
def decode_jsonb_body(buf, pos)
  tb, pos = take(buf, pos, 1)
  tag = tb.getbyte(0)
  raise "jsonb node tag has a reserved flag bit set" if (tag & 0xf0) != 0

  case tag & 0x0f
  when 0x0 then [[:null], pos]
  when 0x1 then [[:bool, false], pos]
  when 0x2 then [[:bool, true], pos]
  when 0x3
    dec, pos = decode_decimal_body(buf, pos)
    [[:num, dec], pos]
  when 0x4
    s, pos = read_jsonb_string(buf, pos)
    [[:str, s], pos]
  when 0x5 then raise "jsonb string-dictionary reference before the dictionary slice"
  when 0x6
    count, pos = read_uvarint(buf, pos)
    elems = []
    count.times do
      node, pos = decode_jsonb_body(buf, pos)
      elems << node
    end
    [[:arr, elems], pos]
  when 0x7
    count, pos = read_uvarint(buf, pos)
    members = []
    count.times do
      ktb, pos = take(buf, pos, 1)
      ktag = ktb.getbyte(0)
      raise "jsonb object key is not a string node" unless (ktag & 0x0f) == 0x4 && (ktag & 0xf0).zero?

      key, pos = read_jsonb_string(buf, pos)
      val, pos = decode_jsonb_body(buf, pos)
      members << [key, val]
    end
    [[:obj, members], pos]
  else raise "unknown jsonb node tag"
  end
end

# Read a NTAG_STRING payload (varint len ‖ utf8) after its tag -> [string, pos].
def read_jsonb_string(buf, pos)
  len, pos = read_uvarint(buf, pos)
  sb, pos = take(buf, pos, len)
  [sb.dup.force_encoding("UTF-8"), pos]
end

# Decode an array value body (inverse of encode_array_body, spec/design/array.md §4): ndim u8 ‖
# flags u8 ‖ per-dim (len u32 ‖ lb i32) ‖ [bitmap if HAS_NULLS] ‖ element bodies. ndim 0 = the empty
# array; ndim through 6 is accepted (multidim + custom lower bounds, §12). A present element has no
# tag, so a 0x00 is synthesized onto the remaining buffer and the real cursor advanced by what
# decode_value consumed past it (npos - 1) — the same trick decode_composite_body uses. Returns a
# flat element Array for a default-lower-bound 1-D value (matching the simple fixture form), else a
# Hash {dims:, lbounds:, elements:} (the shaped form). Returns [value, pos].
def decode_array_body(elem_type, buf, pos)
  nb, pos = take(buf, pos, 1)
  fb, pos = take(buf, pos, 1)
  ndim = nb.getbyte(0)
  flags = fb.getbyte(0)
  raise "array flags has a reserved bit set" if (flags & ~0x01) != 0
  return [[], pos] if ndim.zero? # empty array
  raise "array ndim exceeds the maximum of 6" if ndim > 6

  dims = []
  lbounds = []
  n = 1
  ndim.times do
    lenb, pos = take(buf, pos, 4)
    lbb, pos = take(buf, pos, 4)
    dims << lenb.unpack1("N")
    lbounds << lbb.unpack1("l>") # lower bound (i32 BE)
    n *= dims.last
  end
  has_nulls = (flags & 0x01) != 0
  bitmap = nil
  bitmap, pos = take(buf, pos, (n + 7) / 8) if has_nulls
  elems = []
  n.times do |i|
    if has_nulls && (bitmap.getbyte(i / 8) & (0x80 >> (i % 8))) != 0
      elems << nil
    else
      v, npos = decode_value(elem_type, "\x00".b + buf.byteslice(pos..), 0)
      pos += (npos - 1)
      elems << v
    end
  end
  # A default-lower-bound 1-D value decodes to the simple flat Array; anything shaped to the Hash.
  value = if ndim == 1 && lbounds[0] == 1
            elems
          else
            { dims: dims, lbounds: lbounds, elements: elems }
          end
  [value, pos]
end

# Decode a range value body (inverse of encode_range_body, spec/design/ranges.md §4): the flags byte
# (EMPTY/LB_INF/UB_INF/LB_INC/UB_INC) then the present bound bodies (each the element's value-codec
# body, no tag — synthesized 0x00 prepended like decode_array_body). Returns [:empty, pos] for the
# empty range, else [{lower:, upper:, lower_inc:, upper_inc:}, pos] (a nil bound is infinite).
def decode_range_body(elem_type, buf, pos)
  fb, pos = take(buf, pos, 1)
  flags = fb.getbyte(0)
  raise "range flags has a reserved bit set" if (flags & ~0x1f) != 0
  return [:empty, pos] if (flags & 0x01) != 0

  lb_inf = (flags & 0x02) != 0
  ub_inf = (flags & 0x04) != 0
  lower = nil
  unless lb_inf
    lower, npos = decode_value(elem_type, "\x00".b + buf.byteslice(pos..), 0)
    pos += (npos - 1)
  end
  upper = nil
  unless ub_inf
    upper, npos = decode_value(elem_type, "\x00".b + buf.byteslice(pos..), 0)
    pos += (npos - 1)
  end
  lower_inc = (flags & 0x08) != 0
  upper_inc = (flags & 0x10) != 0
  # A stored range is canonical and non-empty, so finite bounds are ordered (XX001 in the cores).
  unless lower.nil? || upper.nil?
    c = key_body(elem_type, lower) <=> key_body(elem_type, upper)
    raise "range bounds are out of order" if c.positive? || (c.zero? && !(lower_inc && upper_inc))
  end
  [{ lower: lower, upper: upper, lower_inc: lower_inc, upper_inc: upper_inc }, pos]
end

# Decode a composite value body (inverse of encode_composite_body): read the null bitmap
# (ceil(n/8) bytes), then for each field either NULL (bit set, no body) or its value body decoded
# recursively (no per-field presence tag). Returns [field-value array, pos]. Composite fields are
# never external (an over-cap record's WHOLE composite would spill — not handled here, no such
# fixture), so `fetch` is unneeded; the inline body is self-contained.
def decode_composite_body(fields, buf, pos)
  nbytes = (fields.size + 7) / 8
  bitmap, pos = take(buf, pos, nbytes)
  vals = []
  fields.each_with_index do |f, i|
    if (bitmap.getbyte(i / 8) & (0x80 >> (i % 8))) != 0
      vals << nil
    else
      # A present field has no tag; re-prepend a 0x00 present tag onto the remaining buffer so
      # `decode_value` reads the body, then advance the real cursor by the bytes it consumed past
      # that synthetic tag (npos - 1).
      v, npos = decode_value(f[:type], "\x00".b + buf.byteslice(pos..), 0)
      pos += (npos - 1)
      vals << v
    end
  end
  [vals, pos]
end

# Parse a v52 leaf payload (format.md "Leaf node") into [keys, regions, info]: keys[i] the i-th FULL
# key (the stored prefix restored); regions[c] a class-shaped hash in the PLAIN form whatever kind
# the page stores — { width:, bitmap:, body: } for a fixed-width column (bitmap the null-bitmap
# bytes, body the dense slots; an elided key column's slots rebuilt from the keys, `elided: true`)
# or { ends:, body:, spans: } for a variable column (body the values in single-value-codec form —
# an inline 0x05 string re-headed as 0x00 + u16 length — with their end offsets; spans the leaf
# bytes of each value as stored or as the region's kind expands them). `cols` are the table's leaf
# columns (leaf_columns). info = { flags:, key_len:, prefix:, col_dir: } (col_dir the payload offset
# of the column directory). Every directory, code and extent is validated here.
def parse_pax_leaf(payload, n, cols)
  size = payload.bytesize
  rd16 = lambda do |at|
    raise "PAX leaf directory overruns page" if at + 2 > size

    payload.byteslice(at, 2).unpack1("n")
  end
  raise "PAX leaf has no flags byte" if size.zero?

  flags = payload.getbyte(0)
  raise "PAX leaf flags has a reserved bit set" unless (flags & ~(LEAF_FIXED_KEY | LEAF_KEY_PREFIX)).zero?

  pos = 1
  key_len = nil
  if (flags & LEAF_FIXED_KEY) != 0
    key_len = rd16.call(pos)
    pos += 2
    raise "PAX leaf fixed key length is zero" if key_len.zero?
  end
  prefix = "".b
  if (flags & LEAF_KEY_PREFIX) != 0
    p = rd16.call(pos)
    pos += 2
    raise "PAX leaf key prefix is empty" if p.zero?
    raise "PAX leaf key prefix overruns page" if pos + p > size
    raise "PAX leaf key prefix is not shorter than the fixed key" if key_len && p >= key_len

    prefix = payload.byteslice(pos, p)
    pos += p
  end
  if key_len
    stride = key_len - prefix.bytesize
    raise "PAX leaf key blob overruns page" if pos + n * stride > size

    keys = (0...n).map { |i| prefix + payload.byteslice(pos + i * stride, stride) }
    pos += n * stride
  else
    key_end = (0...n).map { |i| rd16.call(pos + 2 * i) }
    pos += 2 * n
    raise "PAX leaf key directory not ascending" unless key_end.each_cons(2).all? { |a, b| a <= b }
    raise "PAX leaf key blob overruns page" if pos + (key_end.last || 0) > size

    keys = (0...n).map do |i|
      lo = i.zero? ? 0 : key_end[i - 1]
      prefix + payload.byteslice(pos + lo, key_end[i] - lo)
    end
    pos += key_end.last || 0
  end
  k = cols.size
  col_dir = pos
  col_start = (0..k).map { |c| rd16.call(pos + 2 * c) }
  pos += 2 * (k + 1)
  raise "PAX leaf column directory start mismatch" unless col_start[0] == pos
  raise "PAX leaf column directory not ascending" unless col_start.each_cons(2).all? { |a, b| a <= b }
  raise "PAX leaf column regions overrun page" if col_start[k] > size

  regions = cols.each_with_index.map do |c, ci|
    region = payload.byteslice(col_start[ci], col_start[ci + 1] - col_start[ci])
    w = fixed_width(c)
    if c[:key_at]
      raise "an elided key column has a region" unless region.empty?
      raise "an elided key column lies outside its key" unless keys.all? { |kb| c[:key_at] + w <= kb.bytesize }

      next { width: w, bitmap: "\x00".b * ((n + 7) / 8), elided: true,
             body: keys.map { |kb| kb.byteslice(c[:key_at], w) }.join.b }
    end
    raise "PAX leaf region has no kind byte" if region.empty?

    kind = region.getbyte(0)
    if w
      bm = (n + 7) / 8
      raise "fixed region extent mismatch" if region.bytesize < 1 + bm

      bitmap = region.byteslice(1, bm)
      rest = region.byteslice((1 + bm)..)
      null = ->(i) { (bitmap.getbyte(i / 8) & (0x80 >> (i % 8))) != 0 }
      case kind
      when REGION_PLAIN
        raise "fixed region extent mismatch" unless rest.bytesize == n * w

        { width: w, bitmap: bitmap, body: rest }
      when REGION_BITS
        raise "bit region on a column it does not apply to" unless bits_col?(c)
        raise "bit region extent mismatch" unless rest.bytesize == bm

        body = (0...n).map do |i|
          bit = (rest.getbyte(i / 8) >> (7 - i % 8)) & 1
          raise "bit region sets a NULL's value bit" if bit == 1 && null.call(i)

          [bit].pack("C")
        end.join.b
        raise "bit region sets a padding bit" if (n % 8).positive? && (rest.getbyte(bm - 1) & (0xFF >> (n % 8))) != 0

        { width: w, bitmap: bitmap, body: body }
      when REGION_OFFSETS
        raise "base-plus-offsets region on a column it does not apply to" unless offset_col?(c)
        raise "base-plus-offsets region extent mismatch" if rest.bytesize < w + 1

        base = be_uint(rest.byteslice(0, w))
        bw = rest.getbyte(w)
        raise "base-plus-offsets offset width is invalid" unless [0, 1, 2, 4].include?(bw) && bw < w
        raise "base-plus-offsets region extent mismatch" unless rest.bytesize == w + 1 + n * bw

        body = (0...n).map do |i|
          next "\x00".b * w if null.call(i)

          v = base + be_uint(rest.byteslice(w + 1 + i * bw, bw))
          raise "base-plus-offsets value overflows its width" if v >= (1 << (8 * w))

          be_bytes(v, w)
        end.join.b
        { width: w, bitmap: bitmap, body: body }
      when REGION_OFFSETS_EXC
        raise "base-plus-offsets region on a column it does not apply to" unless offset_col?(c)
        raise "exception region extent mismatch" if rest.bytesize < w + 2

        base = be_uint(rest.byteslice(0, w))
        bw = rest.getbyte(w)
        e = rest.getbyte(w + 1)
        raise "exception region offset width is invalid" unless [0, 1, 2, 4].include?(bw) && bw < w
        raise "exception region count is invalid" unless e.between?(1, PFOR_MAX_EXC)
        offs = w + 2 + e * (w + 2)
        raise "exception region extent mismatch" unless rest.bytesize == offs + n * bw

        rows = (0...e).map { |k| rest.byteslice(w + 2 + 2 * k, 2).unpack1("n") }
        raise "exception rows are not strictly ascending" unless rows.each_cons(2).all? { |a, b| a < b }

        exc = {}
        rows.each_with_index do |row, k|
          raise "exception row is out of range or NULL" if row >= n || null.call(row)
          raise "exception row's offset is not zero" unless be_uint(rest.byteslice(offs + row * bw, bw)).zero?

          exc[row] = rest.byteslice(w + 2 + 2 * e + k * w, w)
        end
        body = (0...n).map do |i|
          next "\x00".b * w if null.call(i)
          next exc[i] if exc.key?(i)

          v = base + be_uint(rest.byteslice(offs + i * bw, bw))
          raise "base-plus-offsets value overflows its width" if v >= (1 << (8 * w))

          be_bytes(v, w)
        end.join.b
        { width: w, bitmap: bitmap, body: body }
      else
        raise "invalid region kind #{kind} for a fixed-width column"
      end
    else
      spans =
        case kind
        when REGION_PLAIN
          raise "variable region extent mismatch" if region.bytesize < 1 + 2 * n

          ends = (0...n).map { |i| region.byteslice(1 + 2 * i, 2).unpack1("n") }
          raise "variable region value directory not ascending" unless ends.each_cons(2).all? { |a, b| a <= b }
          raise "variable region extent mismatch" unless 1 + 2 * n + (ends.last || 0) == region.bytesize

          (0...n).map { |i| region.byteslice(1 + 2 * n + (i.zero? ? 0 : ends[i - 1]), ends[i] - (i.zero? ? 0 : ends[i - 1])) }
        when REGION_DICT
          raise "dictionary region on a column it does not apply to" unless string_col?(c)
          raise "dictionary region extent mismatch" if region.bytesize < 3

          d = region.byteslice(1, 2).unpack1("n")
          raise "dictionary entry count out of range" unless d.between?(1, 256)
          raise "dictionary region extent mismatch" if region.bytesize < 3 + 2 * d

          ends = (0...d).map { |i| region.byteslice(3 + 2 * i, 2).unpack1("n") }
          raise "dictionary directory not ascending" unless ends.each_cons(2).all? { |a, b| a <= b }
          raise "dictionary region extent mismatch" unless 3 + 2 * d + ends.last + n == region.bytesize

          entries = (0...d).map { |i| region.byteslice(3 + 2 * d + (i.zero? ? 0 : ends[i - 1]), ends[i] - (i.zero? ? 0 : ends[i - 1])) }
          region.byteslice(3 + 2 * d + ends.last, n).each_byte.map do |code|
            raise "dictionary code out of range" unless code < d

            entries[code]
          end
        when REGION_PACKED
          aw = packed_width(c)
          raise "packed-array region on a column it does not apply to" unless aw
          raise "packed-array region extent mismatch" if region.bytesize < 1 + n + aw + 1

          counts = region.byteslice(1, n).unpack("C*")
          base = be_uint(region.byteslice(1 + n, aw))
          b = region.getbyte(1 + n + aw)
          total = counts.sum { |m| m == 255 ? 0 : m }
          raise "packed-array bit width is invalid" if b > 8 * aw
          raise "packed-array region extent mismatch" unless region.bytesize == 1 + n + aw + 1 + (total * b + 7) / 8

          bits = be_uint(region.byteslice((1 + n + aw + 1)..))
          nbits = 8 * ((total * b + 7) / 8)
          taken = 0
          counts.map do |m|
            next "".b if m == 255
            next "\x00\x00\x00".b if m.zero?

            out = "\x00\x01\x00".b + u32(m) + u32(1)
            m.times do
              taken += b
              v = base + ((bits >> (nbits - taken)) & ((1 << b) - 1))
              raise "packed-array element overflows its width" if v >= (1 << (8 * aw))

              out << be_bytes(v, aw)
            end
            out
          end
        else
          raise "invalid region kind #{kind} for a variable-width column"
        end
      body = +"".b
      ends = spans.map do |s|
        unless s.empty?
          tag = s.getbyte(0)
          if string_col?(c)
            raise "a string column holds the tag 0x00" if tag.zero?
          elsif tag == TAG_INLINE_BARE
            raise "the tag 0x05 outside a string column"
          end
          raise "the tag 0x01 inside a leaf region" if tag == 0x01

          body << (tag == TAG_INLINE_BARE ? "\x00".b + write_uvarint(s.bytesize - 1) + s.byteslice(1..) : s)
        end
        body.bytesize
      end
      { ends: ends, body: body, spans: spans }
    end
  end
  [keys, regions, { flags: flags, key_len: key_len, prefix: prefix, col_dir: col_dir }]
end

# The per-column values of a parsed leaf in encode_leaf's form: each record's slot or stored leaf
# span, nil for NULL.
def leaf_region_vals(regions, n)
  regions.map do |r|
    if r[:width]
      (0...n).map { |i| (r[:bitmap].getbyte(i / 8) & (0x80 >> (i % 8))).zero? ? r[:body].byteslice(i * r[:width], r[:width]) : nil }
    else
      r[:spans].map { |s| s.empty? ? nil : s }
    end
  end
end

# Forge support: re-encode leaf `page` of a plaintext image after the block edits its keys and
# per-column values in place (encode_leaf's forms), by the writer's own rules, resealing its
# checksum. `cols` are the tree's leaf columns ([] for an index tree).
def rewrite_leaf(image, ps, page, cols, forge: nil)
  pg = read_page(image, ps, page)
  keys, regions, info = parse_pax_leaf(pg[:payload], pg[:item_count], cols)
  vals = leaf_region_vals(regions, keys.size)
  yield keys, vals if block_given?
  payload, = encode_leaf(cols, keys, vals, (info[:flags] & LEAF_FIXED_KEY) != 0, forge: forge)
  raise "rewritten leaf overflows the page" if payload.bytesize > ps - PAGE_HEADER

  image[page * ps + PAGE_HEADER, ps - PAGE_HEADER] = payload + "\x00".b * (ps - PAGE_HEADER - payload.bytesize)
  write_page(image, ps, page, PAGE_LEAF, keys.size, 0, "".b)
end

# Decode value (record i, column c) from a parsed leaf region (parse_pax_leaf's plain form): nil from the bitmap (fixed) or
# the zero-length span (variable); a fixed slot is the untagged body (re-tagged for decode_value);
# a variable span is the tagged codec bytes as-is.
def leaf_value(region, col, i, fetch)
  type = col[:type]
  if region[:width]
    w = region[:width]
    return nil if (region[:bitmap].getbyte(i / 8) & (0x80 >> (i % 8))) != 0
    return decode_fixed_decimal(col, region[:body].byteslice(i * w, w)) if fixed_decimal_width(col)

    v, = decode_value(type, "\x00".b + region[:body].byteslice(i * w, w), 0, fetch)
    v
  else
    lo = i.zero? ? 0 : region[:ends][i - 1]
    len = region[:ends][i] - lo
    return nil if len.zero?

    v, = decode_value(type, region[:body].byteslice(lo, len), 0, fetch)
    v
  end
end

# In-order walk of a table's B+tree -> rows in ascending key order (format.md v24: interior nodes
# are a record-free routing skeleton; all records live in leaves). Independent of how the tree was
# built. An external value's chain is followed through `fetch` (large-values.md §12).
def read_tree_rows(image, ps, root_page, columns)
  rows = []
  seen = Set.new
  fetch = ->(p) { read_page(image, ps, p) }
  walk = lambda do |idx|
    return if idx.zero?
    raise "B-tree page reached twice" unless seen.add?(idx)

    pg = read_page(image, ps, idx)
    case pg[:type]
    when PAGE_LEAF
      n = pg[:item_count]
      _keys, regions = parse_pax_leaf(pg[:payload], n, columns)
      (0...n).each do |i|
        rows << columns.each_with_index.map { |c, ci| leaf_value(regions[ci], c, i, fetch) }
      end
    when PAGE_INTERIOR
      interior_children(pg, idx).each { |child| visit_child(child, walk) }
    else
      raise "expected a B-tree node page, got type #{pg[:type]}"
    end
  end
  walk.call(root_page)
  rows
end

# In-order walk of an INDEX B+tree -> entry keys in ascending order. An index record is its key
# alone (format.md "Index trees"); interior separators are routing copies, not entries.
def read_tree_keys(image, ps, root_page)
  keys = []
  seen = Set.new
  walk = lambda do |idx|
    return if idx.zero?
    raise "B-tree page reached twice" unless seen.add?(idx)

    pg = read_page(image, ps, idx)
    case pg[:type]
    when PAGE_LEAF
      # An index leaf is a leaf with K=0 value columns: flags, optional prefix, key directory + key
      # blob + a 1-entry column directory. parse_pax_leaf returns the keys.
      leaf_keys, = parse_pax_leaf(pg[:payload], pg[:item_count], [])
      leaf_keys.each { |kk| keys << kk }
    when PAGE_INTERIOR
      interior_children(pg, idx).each { |child| visit_child(child, walk) }
    else
      raise "expected a B-tree node page, got type #{pg[:type]}"
    end
  end
  walk.call(root_page)
  keys
end

def decode_statistics_entry(buf, pos, tables, statistics, expected)
  kb, pos = take(buf, pos, 1)
  kind = kb.getbyte(0)
  name, pos = take_str(buf, pos)
  cb, pos = take(buf, pos, 2)
  column = cb.unpack1("n")
  table = tables.find { |t| t[:name] == name } or raise "statistics reference unknown table"
  raise "statistics reference unknown column" if column >= table[:columns].size

  key = [name, column]
  if kind.zero?
    raise "duplicate statistics summary" if expected.key?(key)
    fb, pos = take(buf, pos, 1)
    flags = fb.getbyte(0)
    raise "reserved statistics flag" unless (flags & ~7).zero?
    raw, pos = take(buf, pos, 32)
    analyzed, null_count, width_sum, distinct = raw.unpack("q>q>q>q>")
    sb, pos = take(buf, pos, 8)
    sample_rows, sample_nonnull = sb.unpack("NN")
    counts, pos = take(buf, pos, 4)
    mcv_count, histogram_count = counts.unpack("nn")
    distribution = (flags & 2) != 0
    terms = nil
    term_count = 0
    if (flags & 4) != 0
      tb, pos = take(buf, pos, 18)
      occurrences, untracked = tb.unpack("q>q>")
      term_count = tb.byteslice(16, 2).unpack1("n")
      raise "invalid statistics term summary" if occurrences.negative? || untracked.negative? ||
                                                 untracked > analyzed - null_count || term_count > 100
      terms = { occurrences: occurrences, untracked_rows: untracked, entries: [] }
    end
    raise "statistics term eligibility mismatch" if terms.nil? == term_eligible?(table[:columns][column][:type])
    raise "invalid statistics summary" if analyzed.negative? || null_count.negative? || null_count > analyzed ||
                                          width_sum.negative? || sample_rows > [analyzed, 30_000].min ||
                                          sample_nonnull > sample_rows || mcv_count > 100 || histogram_count > 101 ||
                                          (!histogram_count.zero? && histogram_count < 2) ||
                                          (distribution ? !distinct.between?(0, analyzed - null_count) : !distinct.zero?)
    item = { table: name, column: column, stale: (flags & 1) != 0, analyzed_rows: analyzed,
             null_count: null_count, width_sum: width_sum,
             distinct_count: distribution ? distinct : nil, sample_rows: sample_rows,
             sample_nonnull_rows: sample_nonnull, mcv: [], histogram: [] }
    item[:terms] = terms if terms
    statistics << item
    expected[key] = [mcv_count, histogram_count, term_count]
    return pos
  end

  item = statistics.find { |s| s[:table] == name && s[:column] == column } or
    raise "statistics item precedes summary"
  counts = expected.fetch(key)
  ob, pos = take(buf, pos, 2)
  ordinal = ob.unpack1("n")
  if kind == 3
    raise "statistics term under a term-ineligible summary" unless item[:terms]

    rb, pos = take(buf, pos, 2 + 8)
    rows = rb.unpack1("q>")
    length = rb.byteslice(8, 2).unpack1("n")
    raise "invalid statistics term length" unless length.between?(1, 128)

    term, pos = take(buf, pos, length)
    entries = item[:terms][:entries]
    raise "invalid statistics term ordinal/rows" unless ordinal == entries.size && ordinal < counts[2] &&
                                                        rows.between?(1, item[:analyzed_rows] - item[:null_count])
    raise "duplicate statistics term" if entries.any? { |t, _| t == term }
    if (last = entries.last) && (rows > last[1] || (rows == last[1] && term < last[0]))
      raise "statistics terms are out of order"
    end

    entries << [term.b, rows]
    return pos
  end
  if kind == 1
    fb, pos = take(buf, pos, 4)
    frequency = fb.unpack1("N")
    raise "invalid statistics MCV ordinal/frequency" unless ordinal == item[:mcv].size &&
                                                              ordinal < counts[0] &&
                                                              frequency.between?(1, item[:sample_nonnull_rows])
  elsif kind != 2
    raise "unknown statistics entry kind"
  elsif ordinal != item[:histogram].size || ordinal >= counts[1]
    raise "invalid statistics histogram ordinal"
  end
  lb, pos = take(buf, pos, 2)
  length = lb.unpack1("n")
  raise "invalid statistics value length" unless length.between?(1, 128)
  encoded, pos = take(buf, pos, length)
  value, value_pos = decode_value(table[:columns][column][:type], encoded, 0)
  raise "noncanonical statistics value" unless value_pos == encoded.bytesize &&
                                               encode_value(table[:columns][column][:type], value) == encoded &&
                                               !value.nil?
  kind == 1 ? item[:mcv] << [value, frequency] : item[:histogram] << value
  pos
end

def decode_image(image, &gist_page)
  ps = image.byteslice(8, 4).unpack1("N")
  meta = select_meta(image, ps)
  unlock_image(image, ps, meta) if meta[:suite] == 1
  decode_unlocked(image, ps, meta, &gist_page)
ensure
  $enc = nil
end

def decode_unlocked(image, ps, meta)
  free_pages = validate_free_list!(image, ps, meta)
  # Every page the decode reads from the catalog root is live (v34): the catalog tree's nodes, each
  # tree and GiST node, and each overflow page (a catalog body's included). The meta's count must equal that reachable set.
  $reached = Set.new
  $claimed = Set.new
  tables = []
  # Composite types in scope for the recursive value codec; populated as the (types-first) catalog
  # is read, so every composite a table row references is registered before its rows are decoded.
  $ctypes = {}
  $etypes = {}
  cat = decode_catalog(read_catalog_entries(image, ps, meta[:root_page]))
  types = cat[:types]
  sequences = cat[:sequences]
  collations = cat[:collations]
  views = cat[:views]
  statistics = cat[:statistics]
  functions = cat[:functions]
  gist_seen = Set.new
  cat[:tables].each do |entry|
    rows = read_tree_rows(image, ps, entry[:root_data_page], leaf_columns(entry[:columns], entry[:pk]))
    raise "persisted row_count does not match decoded rows" unless entry[:row_count] == rows.length

    indexes = entry[:indexes].map do |ix|
      raw = if ix[:kind] == "gist"
              read_gist_keys(image, ps, ix[:root_page], gist_seen) { |id| yield ix[:name], id if block_given? }.sort
            else
              read_tree_keys(image, ps, ix[:root_page])
            end
      { name: ix[:name], cols: ix[:cols], host_deps: ix[:host_deps], timezone_deps: ix[:timezone_deps], orders: ix[:orders],
        entries: raw.map { |k| k.unpack1("H*") } }
    end
    tables << { name: entry[:name], columns: entry[:columns], pk: entry[:pk],
                checks: entry[:checks], indexes: indexes, rows: rows }
  end
  reached = $reached
  $reached = nil
  $claimed = nil
  raise "live page count #{meta[:live]} does not match #{reached.size} reachable pages" unless meta[:live] == reached.size
  raise "a free-list page is reachable" unless (free_pages & reached.to_a).empty?
  { types: types, sequences: sequences, collations: collations, tables: tables,
    statistics: statistics, views: views, functions: functions, meta: meta, free_pages: free_pages }
end

# --check-image FILE… (spec/design/simulation-testing.md §12, slice S6): decode arbitrary database
# images — the crash images the simulation runners dump — as an independent fourth voice. Selects
# the generation recovery must select (meta validation + the full commit manifest), validates the
# free list, decodes every table, index, and overflow chain (no overflow page named by two values —
# large-values.md §15), and checks the live page count against the reachable set and the free list
# against both. Prints one JSON line per image, the fields the runners' transcripts also report, or
# the error that made the image undecodable.
def check_images(paths)
  require "json"
  failed = false
  paths.each do |path|
    image = File.binread(path)
    gist = Hash.new { |h, name| h[name] = [] }
    decoded = decode_image(image) { |name, page| gist[name] << page }
    meta = decoded[:meta]
    puts JSON.generate({ file: path, version: meta[:txid], live: meta[:live], pages: meta[:page_count],
                         free: decoded[:free_pages].size, gist: gist })
  rescue StandardError => e
    failed = true
    puts JSON.generate({ file: path, error: e.message })
  end
  exit(failed ? 1 : 0)
end

# Decode a sequence catalog entry's body (inverse of sequence_entry_bytes); the caller has consumed
# the entry_kind byte. Six i64 fields (`q>`) + the flags byte (spec/design/sequences.md §3).
def decode_sequence_entry(buf, pos)
  nl, pos = take(buf, pos, 2)
  name, pos = take(buf, pos, nl.unpack1("n"))
  fields = {}
  %i[increment min_value max_value start cache last_value].each do |f|
    raw, pos = take(buf, pos, 8)
    fields[f] = raw.unpack1("q>")
  end
  fb, pos = take(buf, pos, 1)
  flags = fb.getbyte(0)
  raise "reserved sequence flag set" if (flags & ~0b111) != 0

  # The OWNED BY tail (v13): present iff bit2 (has_owner) is set.
  owned_by = nil
  if (flags & 0b100) != 0
    tl, pos = take(buf, pos, 2)
    table, pos = take(buf, pos, tl.unpack1("n"))
    col_raw, pos = take(buf, pos, 2)
    owned_by = [table, col_raw.unpack1("n")]
  end

  [{ name: name, increment: fields[:increment], min_value: fields[:min_value],
     max_value: fields[:max_value], start: fields[:start], cache: fields[:cache],
     cycle: (flags & 0b1) != 0, last_value: fields[:last_value],
     is_called: (flags & 0b10) != 0, owned_by: owned_by }, pos]
end

# The sequence content a fixture should decode to (name-sorted).
def expected_sequences(fx)
  (fx[:sequences] || []).sort_by { |s| s[:name] }
end

def expected_collations(fx)
  (fx[:collations] || []).sort_by { |c| c[:name] }
                         .map { |c| { name: c[:name], default: !!c[:default], unicode: c[:unicode], cldr: c[:cldr], desc: c[:desc] } }
end

def expected_statistics(fx)
  fx[:tables].sort_by { |t| t[:name] }.flat_map do |t|
    table_statistics(t).sort_by { |s| s[:column] }.map { |s| { table: t[:name], **s } }
  end
end

# The composite-type content a fixture should decode to (name-sorted, normalized fields).
def expected_types(fx)
  # The composite types (group 1) decode before the enum types (group 8), each group in name order.
  types = fx[:types] || []
  dmap = domain_map(types)
  composites = types.reject { |t| t[:labels] || t[:domain] }.sort_by { |t| t[:name] }
  enums = types.select { |t| t[:labels] }.sort_by { |t| t[:name] }.map { |t| { name: t[:name], labels: t[:labels] } }
  domains = types.select { |t| t[:domain] }.sort_by { |t| t[:name] }
  composites.map do |t|
    { name: t[:name],
      fields: t[:fields].map do |f|
        f = erase_domain_member(f, dmap)
        { name: f[:name], type: f[:type], not_null: f[:not_null] || false,
          precision: f[:precision], scale: f[:scale], varchar_len: f[:varchar_len],
          temporal: f[:temporal] }.merge(f[:domain] ? { domain: f[:domain] } : {})
                                   .merge(f[:host] ? { host: f[:host] } : {})
      end }
  end + enums + domains
end

# The logical content a fixture should decode to (torn fixtures decode to the
# underlying pk_table content via the valid slot).
def expected_tables(fx)
  dmap = domain_map(fx[:types])
  fx[:tables].sort_by { |t| t[:name] }.map do |t|
    t = t.merge(columns: t[:columns].map { |c| erase_domain_member(c, dmap) })
    { name: t[:name],
      columns: t[:columns].map do |c|
        { name: c[:name], type: c[:type], pk: c[:pk], not_null: c[:not_null],
          precision: c[:precision], scale: c[:scale], varchar_len: c[:varchar_len],
          default: c[:default], default_expr: c[:default_expr], identity: c[:identity],
          collation: c[:collation], temporal: c[:temporal] }
          .merge(c[:generated] ? { generated: c[:generated] } : {})
          .merge((c[:generated_host_deps] || []).empty? ? {} : { generated_host_deps: c[:generated_host_deps] })
          .merge(c[:virtual] ? { virtual: true } : {})
          .merge(c[:domain] ? { domain: c[:domain] } : {})
          .merge(c[:host] ? { host: c[:host] } : {})
      end,
      pk: pk_order(t),
      checks: (t[:checks] || []).map { |ck| { name: ck[:name], expr: ck[:expr], host_deps: ck[:host_deps] || [] } },
      indexes: (t[:indexes] || []).map do |ix|
        if ix[:kind] == "gist"
          { name: ix[:name], cols: ix[:cols], host_deps: ix[:host_deps] || [], timezone_deps: ix[:timezone_deps], orders: nil,
            entries: gist_leaf_keys_sorted(t, ix).map { |k| k.unpack1("H*") } }
        else
          ent = ix[:kind] == "gin" ? gin_index_entries(t, ix) : index_entries(t, ix)
          # The decoded key options (nil when the index writes none — every element ASC NULLS LAST).
          orders = index_orders(ix).any? { |o| o != [false, false] } ? index_orders(ix).map { |o| ORDER_SYMBOLS.key(o) } : nil
          { name: ix[:name], cols: ix[:cols], host_deps: ix[:host_deps] || [], timezone_deps: ix[:timezone_deps], orders: orders,
            entries: ent.map { |key, _| key }.sort.map { |key| key.unpack1("H*") } } # a tree walk is in key order
        end
      end,
      rows: table_entries(t).map { |_key, row| row } }
  end
end

# --- LZ4 byte vectors (lz4.md §4) --------------------------------------------
#
# Pins `input -> exact compressed bytes` for the lz4.md §2 encoder. Generated into
# lz4_vectors.toml; every core's codec test must reproduce each `compressed` byte-for-byte
# and decode it back to `input`. Inputs chosen to cover each encoder/format branch.
LZ4_VECTORS = [
  { name: "empty", input: "".b },                                  # -> the lone 0x00 token
  { name: "one_byte", input: "a".b },
  { name: "twelve_below_mflimit", input: "abcdefghijkl".b },       # 12 B: literals only
  { name: "thirteen_run", input: ("a" * 13).b },                   # smallest matchable input
  { name: "run_32", input: ("a" * 32).b },                         # overlapping match (offset 1)
  { name: "pattern_abc", input: ("abc" * 40).b },                  # multi-byte period
  { name: "period_7_partial", input: ("abcdefg" * 3 + "abcd" + "UVWXY").b }, # offset 7, match 18
  { name: "period_8_extended", input: ("abcdefgh" * 3 + "abc" + "UVWXY").b }, # offset 8, match 19
  { name: "short_matches", input: "abcdefghijklmnabcdjklmefghefghijklmnabcde12345678".b },
  { name: "long_literals_then_run", input: (filler_text(40) + ("z" * 60)).b }, # lit-extension + match
  { name: "long_run_extension", input: ("y" * 1000).b },           # match-length 255-extensions
  { name: "incompressible_64", input: filler_bytes(64) },          # high entropy: expands
  { name: "mixed_text", input: ("the quick brown fox jumps over the lazy dog " * 6).b },
  { name: "trailing_tail", input: (("b" * 20) + "QRSTUVWX").b }    # run ending inside the 12-byte tail
].freeze

def lz4_vectors_path = File.join(__dir__, "lz4_vectors.toml")

def lz4_vectors_toml
  out = +"# LZ4 block codec byte vectors — GENERATED by `ruby spec/fileformat/verify.rb --generate`\n"
  out << "# (the reference encoder in lz4.rb; the algorithm is pinned in lz4.md §2). Each core's\n"
  out << "# codec must reproduce `compressed_hex` from `input_hex` byte-for-byte, and decode it\n"
  out << "# back. Do not edit by hand.\n\nschema_version = 1\n"
  LZ4_VECTORS.each do |v|
    comp = LZ4.compress(v[:input])
    out << "\n[[vector]]\n"
    out << "name = \"#{v[:name]}\"\n"
    out << "input_hex = \"#{v[:input].unpack1('H*')}\"\n"
    out << "compressed_hex = \"#{comp.unpack1('H*')}\"\n"
  end
  out
end

# The encrypted variant's shared vectors (spec/fileformat/encrypted.md §3, §5, §8): XAES-256-GCM
# (the two C2SP vectors and one with associated data shaped like a page's), the HKDF subkeys, the
# host-key KEK, the goldens' key block, and the seeded key-entropy stream. The Argon2id vector is
# RFC 9106's reference-implementation output, checked by the cores (this reference has no Argon2id).
def encryption_vectors_path = File.join(__dir__, "encryption_vectors.toml")

def hex(bytes) = bytes.unpack1("H*")

def encryption_vectors_toml
  out = +"# Encrypted-variant vectors — GENERATED by `ruby spec/fileformat/verify.rb --generate` from\n"
  out << "# the reference cryptography in xaes.rb (spec/fileformat/encrypted.md). Every core reproduces\n"
  out << "# each one byte-for-byte. Do not edit by hand.\n\nschema_version = 1\n"
  nonce = "ABCDEFGHIJKLMNOPQRSTUVWX".b
  page_nonce = (0...24).map { |i| (0x60 + i).chr }.join.b
  [["c2sp_1", ("\x01" * 32).b, nonce, "XAES-256-GCM".b, "".b],
   ["c2sp_2", ("\x03" * 32).b, nonce, "XAES-256-GCM".b, "c2sp.org/XAES-256-GCM".b],
   ["page_ad", (0...32).map(&:chr).join.b, page_nonce, ("jed page " * 7).b, ad_prefix(1, 9)]].each do |name, key, n, pt, ad|
    out << "\n[[xaes]]\nname = \"#{name}\"\nkey_hex = \"#{hex(key)}\"\nnonce_hex = \"#{hex(n)}\"\n"
    out << "plaintext_hex = \"#{hex(pt)}\"\naad_hex = \"#{hex(ad)}\"\n"
    out << "sealed_hex = \"#{hex(Xaes.seal(key, n, pt, ad))}\"\n"
  end
  dek = (0...32).map(&:chr).join.b
  out << "\n[subkeys]\ndek_hex = \"#{hex(dek)}\"\npage_key_hex = \"#{hex(Xaes.page_key(dek))}\"\n"
  out << "meta_key_hex = \"#{hex(Xaes.meta_key(dek))}\"\n"
  salt = (0x40...0x60).map(&:chr).join.b
  out << "\n[host_kek]\nkey_hex = \"#{hex(ENC_KEY)}\"\nkdf_salt_hex = \"#{hex(salt)}\"\n"
  out << "kek_hex = \"#{hex(Xaes.host_kek(ENC_KEY, salt))}\"\n"
  block, golden_dek = new_key_block(SeededStream.new(ENC_SEED))
  out << "\n# The goldens' key block: the seeded stream's first draws under the host key above.\n"
  out << "[key_block]\nseed = #{ENC_SEED}\nblock_hex = \"#{hex(block)}\"\ndek_hex = \"#{hex(golden_dek)}\"\n"
  rewrap_key = ("\x5a" * 32).b
  rewrap = wrap_key_block(golden_dek, 2, rewrap_key, SeededStream.new(ENC_SEED + 1))
  out << "\n# A credential change of that block to a second host key: the same DEK at generation 2, the\n"
  out << "# salt and nonce drawn from a stream seeded with seed + 1 (encrypted.md §5).\n"
  out << "[rewrap]\nseed = #{ENC_SEED + 1}\nkey_hex = \"#{hex(rewrap_key)}\"\nblock_hex = \"#{hex(rewrap)}\"\n"
  out << "\n[argon2id]\npassword = \"password\"\nsalt = \"somesalt\"\nmemory_kib = 65536\niterations = 2\n"
  out << "parallelism = 1\nkey_hex = \"09316115d5cf24ed5a15a31a3ba326e5cf32edc24702987c02b6566f61913cf7\"\n"
  out
end

def verify_encryption_vectors
  fail!("encryption_vectors.toml: missing (run `ruby spec/fileformat/verify.rb --generate`)") unless File.exist?(encryption_vectors_path)
  fail!("XAES-256-GCM C2SP vector failed") unless Xaes.seal(("\x01" * 32).b, "ABCDEFGHIJKLMNOPQRSTUVWX".b, "XAES-256-GCM".b, "".b) ==
                                                ["ce546ef63c9cc60765923609b33a9a1974e96e52daf2fcf7075e2271"].pack("H*")
  unless File.read(encryption_vectors_path) == encryption_vectors_toml
    fail!("encryption_vectors.toml: differs from the reference cryptography (regenerate or fix it)")
  end
end

def verify_lz4_vectors
  fail!("lz4_vectors.toml: missing (run `ruby spec/fileformat/verify.rb --generate`)") unless File.exist?(lz4_vectors_path)
  unless File.read(lz4_vectors_path) == lz4_vectors_toml
    fail!("lz4_vectors.toml: differs from the reference encoder (regenerate or fix the codec)")
  end

  LZ4_VECTORS.each do |v|
    comp = LZ4.compress(v[:input])
    round = LZ4.decompress(comp, v[:input].bytesize)
    fail!("lz4 vector #{v[:name]}: decompress(compress(x)) != x") unless round == v[:input]
  end
end

# --- driver -----------------------------------------------------------------

def fail!(msg)
  warn "FAIL: #{msg}"
  exit 1
end

# Deep equality for comparing a decoded fixture's logical content against the expected content.
# Identical to Ruby's `==` EXCEPT it treats two NaNs as equal: a stored NaN decodes to a Float NaN
# (Ruby's NaN == NaN is false), so the float fixtures would otherwise read as a false mismatch even
# though the BYTE check already pinned the on-disk bytes. -0.0 falls through to `==` (the byte check
# distinguishes -0 from +0). Floats are the only values Ruby's structural `==` gets wrong here.
def content_equal?(a, b)
  case a
  when Float
    return false unless b.is_a?(Float)
    return true if a.nan? && b.nan?
    return false if a.nan? || b.nan?

    a == b
  when Array
    b.is_a?(Array) && a.length == b.length && a.each_index.all? { |i| content_equal?(a[i], b[i]) }
  when Hash
    b.is_a?(Hash) && a.length == b.length && a.all? { |k, v| b.key?(k) && content_equal?(v, b[k]) }
  else
    a == b
  end
end

def fixtures_dir = File.join(__dir__, "fixtures")

def generate
  dir = fixtures_dir
  Dir.mkdir(dir) unless Dir.exist?(dir)
  FIXTURES.each do |fx|
    File.binwrite(File.join(dir, fx[:file]), fixture_image(fx))
    puts "wrote #{fx[:file]} (#{fixture_image(fx).bytesize} bytes)"
  end
  File.write(lz4_vectors_path, lz4_vectors_toml)
  File.write(encryption_vectors_path, encryption_vectors_toml)
  require_relative "integrity"
  generate_integrity_fixtures
  puts "wrote encryption_vectors.toml"
  puts "wrote lz4_vectors.toml (#{LZ4_VECTORS.size} vectors)"
  puts "Generated #{FIXTURES.size} fixtures in #{dir}"
end

def verify
  fail!("CRC32 self-test failed") unless crc32("123456789") == 0xCBF43926
  fail!("CRC64 self-test failed") unless crc64("123456789") == 0x6C40DF5F0B497347

  FIXTURES.each do |fx|
    path = File.join(fixtures_dir, fx[:file])
    fail!("#{fx[:file]}: missing (run `ruby spec/fileformat/verify.rb --generate`)") unless File.exist?(path)

    on_disk = File.binread(path)
    reference = fixture_image(fx)
    unless on_disk == reference
      fail!("#{fx[:file]}: bytes differ from the reference encoder " \
            "(disk #{on_disk.bytesize}B vs reference #{reference.bytesize}B)")
    end

    if fx[:reject]
      begin
        decode_image(on_disk)
      rescue RuntimeError
        next
      end
      fail!("#{fx[:file]}: accepted a malformed image")
    end
    next if fx[:malformed] # a semantic lie this decoder does not model: the bytes are the check
    if fx[:expected_open_error]
      # Completeness selects the newer root, then semantic free-list validation
      # rejects it; falling back here would conceal a different corruption class.
      fail!("#{fx[:file]}: manifest did not select new root") unless select_meta(on_disk, fx[:page_size])[:txid] == 2
      begin
        decode_image(on_disk)
      rescue RuntimeError => error
        fail!("#{fx[:file]}: wrong decode error: #{error.message}") unless error.message == fx[:expected_open_error]
      else
        fail!("#{fx[:file]}: accepted malformed logical contents")
      end
      next
    end
    decoded = decode_image(on_disk)
    if fx[:expected_txid] && select_meta(on_disk, fx[:page_size])[:txid] != fx[:expected_txid]
      fail!("#{fx[:file]}: recovery selected the wrong generation")
    end
    want = expected_tables(fx)
    fail!("#{fx[:file]}: decoded #{decoded[:tables].size} tables, expected #{want.size}") unless decoded[:tables].size == want.size
    decoded[:tables].each_with_index do |t, i|
      unless content_equal?(t, want[i])
        fail!("#{fx[:file]}: table #{i} mismatch\n  got:  #{t.inspect}\n  want: #{want[i].inspect}")
      end
    end
    want_types = expected_types(fx)
    fail!("#{fx[:file]}: decoded #{decoded[:types].size} types, expected #{want_types.size}") unless decoded[:types].size == want_types.size
    decoded[:types].each_with_index do |t, i|
      unless content_equal?(t, want_types[i])
        fail!("#{fx[:file]}: type #{i} mismatch\n  got:  #{t.inspect}\n  want: #{want_types[i].inspect}")
      end
    end
    want_seqs = expected_sequences(fx)
    fail!("#{fx[:file]}: decoded #{decoded[:sequences].size} sequences, expected #{want_seqs.size}") unless decoded[:sequences].size == want_seqs.size
    decoded[:sequences].each_with_index do |s, i|
      unless content_equal?(s, want_seqs[i])
        fail!("#{fx[:file]}: sequence #{i} mismatch\n  got:  #{s.inspect}\n  want: #{want_seqs[i].inspect}")
      end
    end
    want_colls = expected_collations(fx)
    fail!("#{fx[:file]}: decoded #{decoded[:collations].size} collations, expected #{want_colls.size}") unless decoded[:collations].size == want_colls.size
    decoded[:collations].each_with_index do |c, i|
      unless content_equal?(c, want_colls[i])
        fail!("#{fx[:file]}: collation #{i} mismatch\n  got:  #{c.inspect}\n  want: #{want_colls[i].inspect}")
      end
    end
    want_functions = (fx[:functions] || []).sort_by { |f| cat_key(def_group(f), def_key_name(f)) }
    unless content_equal?(decoded[:functions], want_functions)
      fail!("#{fx[:file]}: functions mismatch\n  got:  #{decoded[:functions].inspect}\n  want: #{want_functions.inspect}")
    end
    want_views = expected_views(fx)
    unless content_equal?(decoded[:views], want_views)
      fail!("#{fx[:file]}: views mismatch\n  got:  #{decoded[:views].inspect}\n  want: #{want_views.inspect}")
    end
    want_statistics = expected_statistics(fx)
    unless content_equal?(decoded[:statistics], want_statistics)
      fail!("#{fx[:file]}: statistics mismatch\n  got:  #{decoded[:statistics].inspect}\n  want: #{want_statistics.inspect}")
    end
  end

  verify_lz4_vectors
  verify_encryption_vectors
  require_relative "integrity"
  verify_integrity(FIXTURES.reject { |fx| fx[:reject] || fx[:malformed] || fx[:expected_open_error] || fx[:integrity_clean] == false })
  puts "OK: #{FIXTURES.size} file-format fixtures verified (byte-exact + independent decode); " \
       "#{LZ4_VECTORS.size} LZ4 vectors, the encryption vectors, and #{INTEGRITY_FIXTURES.size} integrity fixtures verified"
end

if ARGV.include?("--generate")
  generate
elsif ARGV.first == "--check-image"
  check_images(ARGV.drop(1))
elsif ARGV.first == "--integrity-check"
  require_relative "integrity"
  integrity_check_files(ARGV.drop(1))
else
  verify
end
